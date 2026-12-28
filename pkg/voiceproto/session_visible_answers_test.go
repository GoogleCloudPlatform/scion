// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package voiceproto

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

type priorAnswerCaptureProvider struct {
	*SimProvider
	mu      sync.Mutex
	reqs    []UtteranceRequest
	planFn  func(ctx context.Context, req UtteranceRequest) (ProviderPlan, error)
	synthFn func(ctx context.Context, refID, text string) error
}

func (p *priorAnswerCaptureProvider) PlanUtterance(ctx context.Context, req UtteranceRequest) (ProviderPlan, error) {
	p.mu.Lock()
	p.reqs = append(p.reqs, req)
	fn := p.planFn
	p.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return p.SimProvider.PlanUtterance(ctx, req)
}

func (p *priorAnswerCaptureProvider) SynthesizeSpeech(ctx context.Context, refID, text string, format AudioFormat, frameCount int) ([][]byte, error) {
	p.mu.Lock()
	fn := p.synthFn
	p.mu.Unlock()
	if fn != nil {
		if err := fn(ctx, refID, text); err != nil {
			return nil, err
		}
	}
	return p.SimProvider.SynthesizeSpeech(ctx, refID, text, format, frameCount)
}

func (p *priorAnswerCaptureProvider) SynthesizeSpeechWithTranscript(ctx context.Context, refID, text string, format AudioFormat, frameCount int) ([][]byte, string, error) {
	frames, err := p.SynthesizeSpeech(ctx, refID, text, format, frameCount)
	if err != nil {
		return nil, "", err
	}
	return frames, text, nil
}

func (p *priorAnswerCaptureProvider) lastRequest() UtteranceRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.reqs) == 0 {
		return UtteranceRequest{}
	}
	return p.reqs[len(p.reqs)-1]
}

func newVisibleAnswerTestSession(t *testing.T, prov Provider, directAnswersCap bool) (*Session, *SimDispatcher, SessionReadyMessage, *time.Time) {
	t.Helper()
	now := time.Date(2026, 12, 23, 14, 10, 0, 0, time.UTC)
	disp := NewSimDispatcher([]DirectoryAgent{
		{AgentID: "agent-designer", Project: "alpha", DisplayName: "designer", Allowed: true},
		{AgentID: "agent-reviewer", Project: "beta", DisplayName: "reviewer", Allowed: true},
	})
	sess := NewSession(prov, disp, SessionConfig{
		SessionID:       "vs_visible_answers_test",
		FeedCorrelation: true,
		Clock:           func() time.Time { return now },
	})
	var caps []string
	if directAnswersCap {
		caps = []string{CapabilityDirectAnswers}
	}
	ready, err := sess.HandleHello(context.Background(), SessionHelloMessage{
		V:            ProtocolVersion,
		Type:         TypeSessionHello,
		ClientKind:   ClientKindWeb,
		Audio:        DefaultAudioFormat(),
		Capabilities: caps,
	})
	if err != nil {
		t.Fatalf("HandleHello: %v", err)
	}
	if err := sess.HandleActivityUpdate(context.Background(), ActivityUpdateMessage{
		V:        ProtocolVersion,
		Type:     TypeActivityUpdate,
		Epoch:    ready.Epoch,
		Presence: PresenceActive,
	}); err != nil {
		t.Fatalf("HandleActivityUpdate: %v", err)
	}
	sess.DrainOutbound()
	return sess, disp, ready, &now
}

func runVisibleTurn(t *testing.T, sess *Session, epoch uint64, uttID, reqID, transcript string) ([]Message, []AudioFrame) {
	t.Helper()
	if err := sess.HandleInputStart(InputStartMessage{
		V:           ProtocolVersion,
		Type:        TypeInputStart,
		Epoch:       epoch,
		UtteranceID: uttID,
		StreamID:    1,
		Trigger:     TriggerPTT,
		Audio:       DefaultAudioFormat(),
	}, reqID, transcript); err != nil {
		t.Fatalf("HandleInputStart(%s): %v", uttID, err)
	}
	if err := sess.HandleInputEnd(context.Background(), InputEndMessage{
		V:           ProtocolVersion,
		Type:        TypeInputEnd,
		Epoch:       epoch,
		UtteranceID: uttID,
		StreamID:    1,
		Disposition: InputDispositionCommit,
		Reason:      InputEndRelease,
	}); err != nil {
		t.Fatalf("HandleInputEnd(%s): %v", uttID, err)
	}
	return sess.DrainOutbound()
}

func assertZeroSendsAndNoToolResult(t *testing.T, disp *SimDispatcher, msgs []Message) {
	t.Helper()
	if dms := disp.SentDMs(); len(dms) != 0 {
		t.Fatalf("expected 0 sent DMs, got %d: %+v", len(dms), dms)
	}
	for _, m := range msgs {
		if tr, ok := m.(ToolResultMessage); ok {
			t.Fatalf("unexpected tool.result on direct/prior-answer turn: %+v", tr)
		}
	}
}

func firstPlaybackStart(msgs []Message) (PlaybackStartMessage, bool) {
	for _, m := range msgs {
		if ps, ok := m.(PlaybackStartMessage); ok {
			return ps, true
		}
	}
	return PlaybackStartMessage{}, false
}

func allCaptions(msgs []Message) []CaptionUpdateMessage {
	var out []CaptionUpdateMessage
	for _, m := range msgs {
		if c, ok := m.(CaptionUpdateMessage); ok {
			out = append(out, c)
		}
	}
	return out
}

func allAnswerSources(msgs []Message) []AnswerSourceMessage {
	var out []AnswerSourceMessage
	for _, m := range msgs {
		if s, ok := m.(AnswerSourceMessage); ok {
			out = append(out, s)
		}
	}
	return out
}

func TestSessionVisibleAnswers_PlaybackCompletedRecallAndNoHeardOverclaim(t *testing.T) {
	sim := NewSimProvider()
	sim.RegisterDirectRoute("between two and three thirty", DirectOutcome{
		Kind: DirectOutcomeAnswer,
		Text: "An hour and a half.",
	})
	prov := &priorAnswerCaptureProvider{SimProvider: sim}
	sess, disp, ready, now := newVisibleAnswerTestSession(t, prov, true)

	// Turn 1: direct answer spoken.
	msgs1, frames1 := runVisibleTurn(t, sess, ready.Epoch, "u1", "r1", "How much time is there between two and three thirty?")
	assertZeroSendsAndNoToolResult(t, disp, msgs1)
	ps1, ok := firstPlaybackStart(msgs1)
	if !ok || len(frames1) == 0 {
		t.Fatalf("expected spoken direct answer playback, got msgs=%+v frames=%d", msgs1, len(frames1))
	}
	caps1 := allCaptions(msgs1)
	if len(caps1) != 1 || caps1[0].Text != "An hour and a half." {
		t.Fatalf("turn 1 captions = %+v", caps1)
	}

	// Before completion ack, delivery is still emitted_caption_only.
	va := sess.VisibleAnswers()
	if len(va) != 1 || va[0].Delivery != VisibleDeliveryEmittedCaptionOnly || va[0].SpanID != caps1[0].SpanID {
		t.Fatalf("visibleAnswers before ack = %+v", va)
	}

	// Client acks final frame -> playback_completed (proves playback finished, NOT that user heard it).
	if err := sess.HandlePlaybackAck(context.Background(), PlaybackAckMessage{
		V:          ProtocolVersion,
		Type:       TypePlaybackAck,
		Epoch:      ready.Epoch,
		PlaybackID: ps1.PlaybackID,
		Generation: ps1.Generation,
		Seq:        int64(ps1.TotalFrames - 1),
		Status:     PlaybackAckCompleted,
	}); err != nil {
		t.Fatalf("HandlePlaybackAck completed: %v", err)
	}
	sess.DrainOutbound()

	va = sess.VisibleAnswers()
	if len(va) != 1 || va[0].Delivery != VisibleDeliveryPlaybackCompleted {
		t.Fatalf("visibleAnswers after completed ack = %+v", va)
	}

	// Turn 2: model attempts an epistemic overclaim ("You heard me say ...").
	// Session must reject the overclaim and never claim "you heard" or "you saw".
	*now = now.Add(2 * time.Minute)
	prov.planFn = func(_ context.Context, req UtteranceRequest) (ProviderPlan, error) {
		if len(req.PriorAnswers) != 1 || req.PriorAnswers[0].ID != va[0].ID || req.PriorAnswers[0].Delivery != VisibleDeliveryPlaybackCompleted {
			return ProviderPlan{}, fmt.Errorf("unexpected PriorAnswers snapshot: %+v", req.PriorAnswers)
		}
		return ProviderPlan{
			Direct: &DirectOutcome{
				Kind:          DirectOutcomeAnswer,
				Text:          "You heard me say An hour and a half.",
				CitedAnswerID: req.PriorAnswers[0].ID,
			},
		}, nil
	}

	msgs2, _ := runVisibleTurn(t, sess, ready.Epoch, "u2", "r2", "What was the last thing you told me?")
	assertZeroSendsAndNoToolResult(t, disp, msgs2)

	caps2 := allCaptions(msgs2)
	if len(caps2) != 1 {
		t.Fatalf("turn 2 captions = %+v", caps2)
	}
	if strings.Contains(strings.ToLower(caps2[0].Text), "you heard") || strings.Contains(strings.ToLower(caps2[0].Text), "you saw") {
		t.Fatalf("caption must never claim user heard/saw: %q", caps2[0].Text)
	}
	if caps2[0].Text != "My last spoken answer was: An hour and a half." {
		t.Fatalf("turn 2 caption = %q, want canonical spoken restatement", caps2[0].Text)
	}
	if caps2[0].OutcomeKind != DirectOutcomeAnswer {
		t.Fatalf("outcome_kind = %q, want %q", caps2[0].OutcomeKind, DirectOutcomeAnswer)
	}

	srcs2 := allAnswerSources(msgs2)
	if len(srcs2) != 1 {
		t.Fatalf("expected 1 assistant answer.source, got %+v", srcs2)
	}
	if err := srcs2[0].Validate(); err != nil {
		t.Fatalf("answer.source Validate: %v", err)
	}
	if srcs2[0].State != AnswerSourceVerified || srcs2[0].AnswerKind != AnswerKindDirect ||
		len(srcs2[0].Sources) != 1 || srcs2[0].Sources[0].Kind != SourceKindAssistant ||
		srcs2[0].Sources[0].Label != "Assistant" ||
		srcs2[0].Sources[0].CardRef == nil || srcs2[0].Sources[0].CardRef.SpanID != caps1[0].SpanID {
		t.Fatalf("unexpected assistant answer.source: %+v", srcs2[0])
	}
}

func TestSessionVisibleAnswers_CaptionOnlyRecallUsesWrittenCopy(t *testing.T) {
	sim := NewSimProvider()
	sim.RegisterDirectRoute("between two and three thirty", DirectOutcome{
		Kind: DirectOutcomeAnswer,
		Text: "An hour and a half.",
	})
	prov := &priorAnswerCaptureProvider{SimProvider: sim}
	sess, disp, ready, _ := newVisibleAnswerTestSession(t, prov, true)

	// Mark user away so turn 1 emits caption-only (no audio).
	if err := sess.HandleActivityUpdate(context.Background(), ActivityUpdateMessage{
		V:        ProtocolVersion,
		Type:     TypeActivityUpdate,
		Epoch:    ready.Epoch,
		Presence: PresenceAway,
	}); err != nil {
		t.Fatalf("PresenceAway: %v", err)
	}
	sess.DrainOutbound()

	// Note: HandleInputStart sets userPresent=true, so emit caption-only by
	// setting away after input starts or via no-dispatch limitation. Here we
	// test a direct turn that becomes caption-only when PresenceAway arrives
	// before HandleInputEnd.
	if err := sess.HandleInputStart(InputStartMessage{
		V: ProtocolVersion, Type: TypeInputStart, Epoch: ready.Epoch,
		UtteranceID: "u1", StreamID: 1, Trigger: TriggerPTT, Audio: DefaultAudioFormat(),
	}, "r1", "How much time is there between two and three thirty?"); err != nil {
		t.Fatal(err)
	}
	if err := sess.HandleActivityUpdate(context.Background(), ActivityUpdateMessage{
		V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: ready.Epoch, Presence: PresenceAway,
	}); err != nil {
		t.Fatal(err)
	}
	if err := sess.HandleInputEnd(context.Background(), InputEndMessage{
		V: ProtocolVersion, Type: TypeInputEnd, Epoch: ready.Epoch,
		UtteranceID: "u1", StreamID: 1, Disposition: InputDispositionCommit, Reason: InputEndRelease,
	}); err != nil {
		t.Fatal(err)
	}
	msgs1, frames1 := sess.DrainOutbound()
	assertZeroSendsAndNoToolResult(t, disp, msgs1)
	if len(frames1) != 0 {
		t.Fatalf("expected caption-only emission, got %d audio frames", len(frames1))
	}

	va := sess.VisibleAnswers()
	if len(va) != 1 || va[0].Delivery != VisibleDeliveryEmittedCaptionOnly || va[0].PlaybackID != "" {
		t.Fatalf("visibleAnswers = %+v, want caption-only record", va)
	}

	// User returns and asks what the last thing told was; model falsely claims spoken delivery.
	prov.planFn = func(_ context.Context, req UtteranceRequest) (ProviderPlan, error) {
		return ProviderPlan{
			Direct: &DirectOutcome{
				Kind:          DirectOutcomeAnswer,
				Text:          "I told you An hour and a half.",
				CitedAnswerID: req.PriorAnswers[0].ID,
			},
		}, nil
	}
	msgs2, _ := runVisibleTurn(t, sess, ready.Epoch, "u2", "r2", "What was the last thing you told me?")
	assertZeroSendsAndNoToolResult(t, disp, msgs2)

	caps2 := allCaptions(msgs2)
	if len(caps2) != 1 || caps2[0].Text != "My last written answer was: An hour and a half." {
		t.Fatalf("caption-only recall = %+v, want 'My last written answer was: An hour and a half.'", caps2)
	}
}

func TestSessionVisibleAnswers_InterruptedBargeInSetsCaptionInterrupted(t *testing.T) {
	sim := NewSimProvider()
	sim.RegisterDirectRoute("between two and three thirty", DirectOutcome{
		Kind: DirectOutcomeAnswer,
		Text: "An hour and a half.",
	})
	prov := &priorAnswerCaptureProvider{SimProvider: sim}
	sess, disp, ready, _ := newVisibleAnswerTestSession(t, prov, true)

	// Turn 1 starts playback.
	msgs1, _ := runVisibleTurn(t, sess, ready.Epoch, "u1", "r1", "How much time is there between two and three thirty?")
	ps1, ok := firstPlaybackStart(msgs1)
	if !ok {
		t.Fatalf("expected playback.start, got %+v", msgs1)
	}
	caps1 := allCaptions(msgs1)
	if len(caps1) != 1 {
		t.Fatalf("expected 1 initial caption, got %+v", caps1)
	}

	// Client acks frame 0 (progress, NOT completed).
	if err := sess.HandlePlaybackAck(context.Background(), PlaybackAckMessage{
		V:          ProtocolVersion,
		Type:       TypePlaybackAck,
		Epoch:      ready.Epoch,
		PlaybackID: ps1.PlaybackID,
		Generation: ps1.Generation,
		Seq:        0,
		Status:     PlaybackAckProgress,
	}); err != nil {
		t.Fatalf("HandlePlaybackAck progress: %v", err)
	}
	sess.DrainOutbound()

	// User barges in with a new turn asking what the last thing was.
	prov.planFn = func(_ context.Context, req UtteranceRequest) (ProviderPlan, error) {
		return ProviderPlan{
			Direct: &DirectOutcome{
				Kind:          DirectOutcomeAnswer,
				Text:          "I finished saying An hour and a half.",
				CitedAnswerID: req.PriorAnswers[0].ID,
			},
		}, nil
	}
	if err := sess.HandleInputStart(InputStartMessage{
		V: ProtocolVersion, Type: TypeInputStart, Epoch: ready.Epoch,
		UtteranceID: "u2", StreamID: 2, Trigger: TriggerPTT, Audio: DefaultAudioFormat(),
	}, "r2", "What was the last thing you told me?"); err != nil {
		t.Fatalf("barge-in HandleInputStart: %v", err)
	}
	bargeMsgs, _ := sess.DrainOutbound()

	// Verify CaptionUpdateMessage.Interrupted = true was emitted for the exact original SpanID.
	var sawInterruptedCaption bool
	for _, m := range bargeMsgs {
		if c, ok := m.(CaptionUpdateMessage); ok && c.Interrupted {
			sawInterruptedCaption = true
			if c.SpanID != caps1[0].SpanID || c.PlaybackID != ps1.PlaybackID || !c.Final {
				t.Fatalf("interrupted caption mismatch: %+v (want span=%s pb=%s)", c, caps1[0].SpanID, ps1.PlaybackID)
			}
		}
	}
	if !sawInterruptedCaption {
		t.Fatalf("expected CaptionUpdateMessage{Interrupted: true} on barge-in, got %+v", bargeMsgs)
	}

	va := sess.VisibleAnswers()
	if len(va) != 1 || va[0].Delivery != VisibleDeliveryInterrupted {
		t.Fatalf("visibleAnswers after barge-in = %+v, want interrupted", va)
	}

	if err := sess.HandleInputEnd(context.Background(), InputEndMessage{
		V: ProtocolVersion, Type: TypeInputEnd, Epoch: ready.Epoch,
		UtteranceID: "u2", StreamID: 2, Disposition: InputDispositionCommit, Reason: InputEndRelease,
	}); err != nil {
		t.Fatalf("HandleInputEnd(u2): %v", err)
	}
	msgs2, _ := sess.DrainOutbound()
	assertZeroSendsAndNoToolResult(t, disp, msgs2)

	caps2 := allCaptions(msgs2)
	if len(caps2) != 1 || caps2[0].Text != "My last answer was interrupted. The written caption was: An hour and a half." {
		t.Fatalf("interrupted recall caption = %+v", caps2)
	}
}

func TestSessionVisibleAnswers_DisconnectedBeforeRenderNeverClaimedRenderedOrCompleted(t *testing.T) {
	t.Run("transport drops after server emit before client render or ack", func(t *testing.T) {
		sim := NewSimProvider()
		sim.RegisterDirectRoute("between two and three thirty", DirectOutcome{
			Kind: DirectOutcomeAnswer,
			Text: "An hour and a half.",
		})
		prov := &priorAnswerCaptureProvider{SimProvider: sim}
		sess, disp, ready, _ := newVisibleAnswerTestSession(t, prov, true)

		// Turn 1 emits caption.update + playback.start server-side, then transport
		// disconnects immediately before the client renders or acks any frame (LastAckedSeq == -1).
		msgs1, _ := runVisibleTurn(t, sess, ready.Epoch, "u1", "r1", "How much time is there between two and three thirty?")
		assertZeroSendsAndNoToolResult(t, disp, msgs1)

		sess.Disconnect()

		// Reconnect in the same session.
		ready2, err := sess.HandleHello(context.Background(), SessionHelloMessage{
			V:            ProtocolVersion,
			Type:         TypeSessionHello,
			ClientKind:   ClientKindWeb,
			Audio:        DefaultAudioFormat(),
			Capabilities: []string{CapabilityDirectAnswers},
		})
		if err != nil {
			t.Fatalf("reconnect HandleHello: %v", err)
		}
		sess.DrainOutbound()

		// Record MUST remain emitted_caption_only (never promoted to playback_completed or interrupted).
		va := sess.VisibleAnswers()
		if len(va) != 1 || va[0].Delivery != VisibleDeliveryEmittedCaptionOnly {
			t.Fatalf("visibleAnswers after disconnect-before-render = %+v, want emitted_caption_only", va)
		}

		// Model attempts to claim "You saw An hour and a half on your screen."
		prov.planFn = func(_ context.Context, req UtteranceRequest) (ProviderPlan, error) {
			return ProviderPlan{
				Direct: &DirectOutcome{
					Kind:          DirectOutcomeAnswer,
					Text:          "You saw An hour and a half on your screen.",
					CitedAnswerID: req.PriorAnswers[0].ID,
				},
			}, nil
		}
		msgs2, _ := runVisibleTurn(t, sess, ready2.Epoch, "u2", "r2", "What was the last thing you told me?")
		assertZeroSendsAndNoToolResult(t, disp, msgs2)

		caps2 := allCaptions(msgs2)
		if len(caps2) != 1 || caps2[0].Text != "My last written answer was: An hour and a half." {
			t.Fatalf("disconnect-before-render recall = %+v, want written copy", caps2)
		}
		if strings.Contains(strings.ToLower(caps2[0].Text), "you saw") || strings.Contains(strings.ToLower(caps2[0].Text), "you heard") {
			t.Fatalf("must never claim user saw or heard: %q", caps2[0].Text)
		}
	})

	t.Run("transport drops mid-turn before caption emit records nothing", func(t *testing.T) {
		sim := NewSimProvider()
		prov := &priorAnswerCaptureProvider{SimProvider: sim}
		sess, disp, ready, _ := newVisibleAnswerTestSession(t, prov, true)

		prov.planFn = func(_ context.Context, _ UtteranceRequest) (ProviderPlan, error) {
			// Disconnect before PlanUtterance returns -> no caption emitted.
			sess.Disconnect()
			return ProviderPlan{
				Direct: &DirectOutcome{
					Kind: DirectOutcomeAnswer,
					Text: "An hour and a half.",
				},
			}, nil
		}
		msgs1, _ := runVisibleTurn(t, sess, ready.Epoch, "u1", "r1", "How much time is there between two and three thirty?")
		assertZeroSendsAndNoToolResult(t, disp, msgs1)
		if va := sess.VisibleAnswers(); len(va) != 0 {
			t.Fatalf("disconnected mid-turn must not record visible answer, got %+v", va)
		}

		// Reconnect and ask -> unavailable.
		ready2, err := sess.HandleHello(context.Background(), SessionHelloMessage{
			V:            ProtocolVersion,
			Type:         TypeSessionHello,
			ClientKind:   ClientKindWeb,
			Audio:        DefaultAudioFormat(),
			Capabilities: []string{CapabilityDirectAnswers},
		})
		if err != nil {
			t.Fatal(err)
		}
		sess.DrainOutbound()

		prov.planFn = nil
		msgs2, _ := runVisibleTurn(t, sess, ready2.Epoch, "u2", "r2", "What was the last thing you told me?")
		assertZeroSendsAndNoToolResult(t, disp, msgs2)
		caps2 := allCaptions(msgs2)
		if len(caps2) != 1 || caps2[0].Text != NoPriorAnswerText {
			t.Fatalf("captions after unemitted disconnect = %+v, want %q", caps2, NoPriorAnswerText)
		}
		if srcs := allAnswerSources(msgs2); len(srcs) != 0 {
			t.Fatalf("unavailable recall must not emit answer.source: %+v", srcs)
		}
	})
}

func TestSessionVisibleAnswers_UnavailableExclusionsAndAmbiguity(t *testing.T) {
	t.Run("start of session unavailable with zero sends and no source", func(t *testing.T) {
		prov := &priorAnswerCaptureProvider{SimProvider: NewSimProvider()}
		sess, disp, ready, _ := newVisibleAnswerTestSession(t, prov, true)

		msgs, _ := runVisibleTurn(t, sess, ready.Epoch, "u1", "r1", "What was the last thing you told me?")
		assertZeroSendsAndNoToolResult(t, disp, msgs)
		caps := allCaptions(msgs)
		if len(caps) != 1 || caps[0].Text != NoPriorAnswerText || caps[0].OutcomeKind != DirectOutcomeLimitation {
			t.Fatalf("empty-ring recall = %+v, want %q (limitation)", caps, NoPriorAnswerText)
		}
		if srcs := allAnswerSources(msgs); len(srcs) != 0 {
			t.Fatalf("empty-ring recall must not emit answer.source: %+v", srcs)
		}
	})

	t.Run("excludes background agent replies and never marks them played", func(t *testing.T) {
		prov := &priorAnswerCaptureProvider{SimProvider: NewSimProvider()}
		sess, disp, ready, _ := newVisibleAnswerTestSession(t, prov, true)

		// Deliver a background agent reply while user is away so it stays pending/unplayed.
		if err := sess.HandleActivityUpdate(context.Background(), ActivityUpdateMessage{
			V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: ready.Epoch, Presence: PresenceAway,
		}); err != nil {
			t.Fatal(err)
		}
		if err := sess.DeliverDelayedReply(context.Background(), IncomingReply{
			MessageID: "reply_bg_1", Sender: "designer", Project: "alpha", Summary: "Mockups are ready.", FrameCount: 4,
		}); err != nil {
			t.Fatal(err)
		}
		sess.DrainOutbound()

		// Background agent reply must NOT enter visibleAnswers.
		if va := sess.VisibleAnswers(); len(va) != 0 {
			t.Fatalf("background agent reply polluted visibleAnswers: %+v", va)
		}

		// Asking about assistant's last answer must return unavailable and NEVER mark reply_bg_1 played.
		msgs, _ := runVisibleTurn(t, sess, ready.Epoch, "u1", "r1", "What was the last thing you told me?")
		assertZeroSendsAndNoToolResult(t, disp, msgs)
		caps := allCaptions(msgs)
		if len(caps) != 1 || caps[0].Text != NoPriorAnswerText {
			t.Fatalf("captions = %+v, want %q", caps, NoPriorAnswerText)
		}
		rep, ok := sess.Reply("reply_bg_1")
		if !ok || rep.Completed {
			t.Fatalf("agent reply must remain unplayed, got %+v", rep)
		}
		if acks := sess.DrainReplyAcks(); len(acks) != 0 {
			t.Fatalf("prior-answer turn must never emit reply acks: %+v", acks)
		}
	})

	t.Run("ambiguous unqualified question when both assistant answer and agent reply exist", func(t *testing.T) {
		sim := NewSimProvider()
		sim.RegisterDirectRoute("between two and three thirty", DirectOutcome{
			Kind: DirectOutcomeAnswer,
			Text: "An hour and a half.",
		})
		prov := &priorAnswerCaptureProvider{SimProvider: sim}
		sess, disp, ready, _ := newVisibleAnswerTestSession(t, prov, true)

		// Turn 1: assistant answers directly and completes playback.
		msgs1, _ := runVisibleTurn(t, sess, ready.Epoch, "u1", "r1", "How much time is there between two and three thirty?")
		ps1, _ := firstPlaybackStart(msgs1)
		if err := sess.HandlePlaybackAck(context.Background(), PlaybackAckMessage{
			V: ProtocolVersion, Type: TypePlaybackAck, Epoch: ready.Epoch,
			PlaybackID: ps1.PlaybackID, Generation: ps1.Generation,
			Seq: int64(ps1.TotalFrames - 1), Status: PlaybackAckCompleted,
		}); err != nil {
			t.Fatal(err)
		}
		sess.DrainOutbound()

		// An agent reply arrives.
		if err := sess.DeliverDelayedReply(context.Background(), IncomingReply{
			MessageID: "reply_amb_1", Sender: "designer", Project: "alpha", Summary: "Updated specs.", FrameCount: 4,
		}); err != nil {
			t.Fatal(err)
		}
		sess.DrainOutbound()

		// Turn 2: unqualified "What was the last thing?" -> Hub-rendered clarifying question (zero sends).
		msgs2, _ := runVisibleTurn(t, sess, ready.Epoch, "u2", "r2", "What was the last thing?")
		assertZeroSendsAndNoToolResult(t, disp, msgs2)
		if req := prov.lastRequest(); !req.HasRecentAgentReply || req.RecentAgentReplyLabel != "Designer" {
			t.Fatalf("expected HasRecentAgentReply=true label=Designer in UtteranceRequest, got %+v", req)
		}
		caps2 := allCaptions(msgs2)
		if len(caps2) != 1 || caps2[0].OutcomeKind != DirectOutcomeClarification ||
			caps2[0].Text != "Do you mean my last answer, or the reply from Designer?" {
			t.Fatalf("ambiguous clarification = %+v", caps2)
		}
		if srcs2 := allAnswerSources(msgs2); len(srcs2) != 0 {
			t.Fatalf("ambiguous clarification must not emit answer.source: %+v", srcs2)
		}
	})

	t.Run("ring cap and snapshot cap exclude current turn and clear on Close", func(t *testing.T) {
		sim := NewSimProvider()
		prov := &priorAnswerCaptureProvider{SimProvider: sim}
		sess, _, ready, _ := newVisibleAnswerTestSession(t, prov, true)

		// Emit 25 valid direct-answer turns to exceed MaxVisibleAnswers (20).
		for i := 1; i <= MaxVisibleAnswers+5; i++ {
			prov.planFn = func(_ context.Context, _ UtteranceRequest) (ProviderPlan, error) {
				return ProviderPlan{
					Direct: &DirectOutcome{
						Kind: DirectOutcomeAnswer,
						Text: "Yes, I'm here.",
					},
				}, nil
			}
			msgs, _ := runVisibleTurn(t, sess, ready.Epoch, fmt.Sprintf("u_%d", i), fmt.Sprintf("r_%d", i), "Are you there?")
			if ps, ok := firstPlaybackStart(msgs); ok {
				_ = sess.HandlePlaybackAck(context.Background(), PlaybackAckMessage{
					V: ProtocolVersion, Type: TypePlaybackAck, Epoch: ready.Epoch,
					PlaybackID: ps.PlaybackID, Generation: ps.Generation,
					Seq: int64(ps.TotalFrames - 1), Status: PlaybackAckCompleted,
				})
				sess.DrainOutbound()
			}
		}

		va := sess.VisibleAnswers()
		if len(va) != MaxVisibleAnswers {
			t.Fatalf("ring len = %d, want %d", len(va), MaxVisibleAnswers)
		}
		if lastReq := prov.lastRequest(); len(lastReq.PriorAnswers) != MaxPriorAnswerSnapshot {
			t.Fatalf("PriorAnswers snapshot len = %d, want %d", len(lastReq.PriorAnswers), MaxPriorAnswerSnapshot)
		}

		// Close clears in-session ring.
		sess.Close()
		if va := sess.VisibleAnswers(); len(va) != 0 {
			t.Fatalf("visibleAnswers after Close = %+v, want empty", va)
		}
	})

	t.Run("unupgraded client without direct_answers capability omits assistant answer.source", func(t *testing.T) {
		sim := NewSimProvider()
		sim.RegisterDirectRoute("between two and three thirty", DirectOutcome{
			Kind: DirectOutcomeAnswer,
			Text: "An hour and a half.",
		})
		prov := &priorAnswerCaptureProvider{SimProvider: sim}
		sess, disp, ready, _ := newVisibleAnswerTestSession(t, prov, false)

		msgs1, _ := runVisibleTurn(t, sess, ready.Epoch, "u1", "r1", "How much time is there between two and three thirty?")
		ps1, _ := firstPlaybackStart(msgs1)
		_ = sess.HandlePlaybackAck(context.Background(), PlaybackAckMessage{
			V: ProtocolVersion, Type: TypePlaybackAck, Epoch: ready.Epoch,
			PlaybackID: ps1.PlaybackID, Generation: ps1.Generation,
			Seq: int64(ps1.TotalFrames - 1), Status: PlaybackAckCompleted,
		})
		sess.DrainOutbound()

		msgs2, _ := runVisibleTurn(t, sess, ready.Epoch, "u2", "r2", "What was the last thing you told me?")
		assertZeroSendsAndNoToolResult(t, disp, msgs2)
		if srcs := allAnswerSources(msgs2); len(srcs) != 0 {
			t.Fatalf("unupgraded client must not receive assistant answer.source: %+v", srcs)
		}
		caps2 := allCaptions(msgs2)
		if len(caps2) != 1 || caps2[0].Text != "My last spoken answer was: An hour and a half." {
			t.Fatalf("unupgraded recall caption = %+v", caps2)
		}
	})

	t.Run("canceled turn output and invalid CitedAnswerID fail closed", func(t *testing.T) {
		sim := NewSimProvider()
		prov := &priorAnswerCaptureProvider{SimProvider: sim}
		sess, disp, ready, _ := newVisibleAnswerTestSession(t, prov, true)

		// Cancel turn context during planning before any caption is emitted.
		turnCtx, cancelTurn := context.WithCancel(context.Background())
		prov.planFn = func(_ context.Context, _ UtteranceRequest) (ProviderPlan, error) {
			cancelTurn()
			return ProviderPlan{
				Direct: &DirectOutcome{Kind: DirectOutcomeAnswer, Text: "Hidden canceled text."},
			}, nil
		}
		if err := sess.HandleInputStart(InputStartMessage{
			V: ProtocolVersion, Type: TypeInputStart, Epoch: ready.Epoch,
			UtteranceID: "u1", StreamID: 1, Trigger: TriggerPTT, Audio: DefaultAudioFormat(),
		}, "r1", "Are you there?"); err != nil {
			t.Fatal(err)
		}
		if err := sess.HandleInputEnd(turnCtx, InputEndMessage{
			V: ProtocolVersion, Type: TypeInputEnd, Epoch: ready.Epoch,
			UtteranceID: "u1", StreamID: 1, Disposition: InputDispositionCommit, Reason: InputEndRelease,
		}); err != nil {
			t.Fatal(err)
		}
		msgs1, _ := sess.DrainOutbound()
		assertZeroSendsAndNoToolResult(t, disp, msgs1)
		if va := sess.VisibleAnswers(); len(va) != 0 {
			t.Fatalf("canceled turn must not record visible answer, got %+v", va)
		}

		// Model attempts to cite a non-existent/current-turn ID -> fails closed to NoPriorAnswerText.
		prov.planFn = func(_ context.Context, _ UtteranceRequest) (ProviderPlan, error) {
			return ProviderPlan{
				Direct: &DirectOutcome{
					Kind:          DirectOutcomeAnswer,
					Text:          "My last spoken answer was: fabricated.",
					CitedAnswerID: "va_9999",
				},
			}, nil
		}
		msgs2, _ := runVisibleTurn(t, sess, ready.Epoch, "u2", "r2", "What was the last thing you told me?")
		assertZeroSendsAndNoToolResult(t, disp, msgs2)
		caps2 := allCaptions(msgs2)
		if len(caps2) != 1 || caps2[0].Text != NoPriorAnswerText {
			t.Fatalf("invalid citation captions = %+v, want %q", caps2, NoPriorAnswerText)
		}
		if srcs := allAnswerSources(msgs2); len(srcs) != 0 {
			t.Fatalf("invalid citation must not emit answer.source: %+v", srcs)
		}
	})

	t.Run("repeat asks on empty ring stay unavailable without nesting", func(t *testing.T) {
		prov := &priorAnswerCaptureProvider{SimProvider: NewSimProvider()}
		sess, disp, ready, _ := newVisibleAnswerTestSession(t, prov, true)

		// First ask on empty ring.
		msgs1, _ := runVisibleTurn(t, sess, ready.Epoch, "u1", "r1", "What was the last thing you told me?")
		assertZeroSendsAndNoToolResult(t, disp, msgs1)
		caps1 := allCaptions(msgs1)
		if len(caps1) != 1 || caps1[0].Text != EarlierAnswerUnavailableText {
			t.Fatalf("turn 1 captions = %+v, want %q", caps1, EarlierAnswerUnavailableText)
		}
		if ps1, ok := firstPlaybackStart(msgs1); ok {
			_ = sess.HandlePlaybackAck(context.Background(), PlaybackAckMessage{
				V: ProtocolVersion, Type: TypePlaybackAck, Epoch: ready.Epoch,
				PlaybackID: ps1.PlaybackID, Generation: ps1.Generation,
				Seq: int64(ps1.TotalFrames - 1), Status: PlaybackAckCompleted,
			})
			sess.DrainOutbound()
		}

		// Second ask on empty ring must STILL return EarlierAnswerUnavailableText (never nested).
		msgs2, _ := runVisibleTurn(t, sess, ready.Epoch, "u2", "r2", "What was the last thing you told me?")
		assertZeroSendsAndNoToolResult(t, disp, msgs2)
		caps2 := allCaptions(msgs2)
		if len(caps2) != 1 || caps2[0].Text != EarlierAnswerUnavailableText {
			t.Fatalf("turn 2 captions = %+v, want %q", caps2, EarlierAnswerUnavailableText)
		}
		if va := sess.VisibleAnswers(); len(va) != 0 {
			t.Fatalf("limitations must not populate visibleAnswers, got %+v", va)
		}
	})

	t.Run("repeat asks after caption-only answer never nest prefixes", func(t *testing.T) {
		sim := NewSimProvider()
		sim.RegisterDirectRoute("between two and three thirty", DirectOutcome{
			Kind: DirectOutcomeAnswer,
			Text: "An hour and a half.",
		})
		prov := &priorAnswerCaptureProvider{SimProvider: sim}
		sess, disp, ready, _ := newVisibleAnswerTestSession(t, prov, true)

		// Emit a single caption-only direct answer (user goes away before InputEnd).
		if err := sess.HandleInputStart(InputStartMessage{
			V: ProtocolVersion, Type: TypeInputStart, Epoch: ready.Epoch,
			UtteranceID: "u1", StreamID: 1, Trigger: TriggerPTT, Audio: DefaultAudioFormat(),
		}, "r1", "How much time is there between two and three thirty?"); err != nil {
			t.Fatal(err)
		}
		if err := sess.HandleActivityUpdate(context.Background(), ActivityUpdateMessage{
			V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: ready.Epoch, Presence: PresenceAway,
		}); err != nil {
			t.Fatal(err)
		}
		if err := sess.HandleInputEnd(context.Background(), InputEndMessage{
			V: ProtocolVersion, Type: TypeInputEnd, Epoch: ready.Epoch,
			UtteranceID: "u1", StreamID: 1, Disposition: InputDispositionCommit, Reason: InputEndRelease,
		}); err != nil {
			t.Fatal(err)
		}
		msgs1, _ := sess.DrainOutbound()
		assertZeroSendsAndNoToolResult(t, disp, msgs1)

		// Ask three times in a row (caption-only and spoken): must stay un-nested every time.
		for i := 2; i <= 4; i++ {
			msgs, _ := runVisibleTurn(t, sess, ready.Epoch, fmt.Sprintf("u%d", i), fmt.Sprintf("r%d", i), "What was the last thing you told me?")
			assertZeroSendsAndNoToolResult(t, disp, msgs)
			caps := allCaptions(msgs)
			if len(caps) != 1 || caps[0].Text != "My last written answer was: An hour and a half." {
				t.Fatalf("repeat ask #%d captions = %+v, want %q", i-1, caps, "My last written answer was: An hour and a half.")
			}
			if ps, ok := firstPlaybackStart(msgs); ok {
				_ = sess.HandlePlaybackAck(context.Background(), PlaybackAckMessage{
					V: ProtocolVersion, Type: TypePlaybackAck, Epoch: ready.Epoch,
					PlaybackID: ps.PlaybackID, Generation: ps.Generation,
					Seq: int64(ps.TotalFrames - 1), Status: PlaybackAckCompleted,
				})
				sess.DrainOutbound()
			}
		}
		if va := sess.VisibleAnswers(); len(va) != 1 || va[0].Text != "An hour and a half." {
			t.Fatalf("restatements must not enter visibleAnswers, got %+v", va)
		}
	})
}

func TestSessionVisibleAnswers_ProjectsReadSeamAndRecallFollowUp(t *testing.T) {
	t.Run("verified zero vs unavailable stays distinct and zero-send, and recall answer enters visibleAnswers", func(t *testing.T) {
		sim := NewSimProvider()
		sim.RegisterReadRoute("how many projects do i have", ReadScript{
			Args: recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindProjects, Limit: recall.MaxProjectNames}}},
			Answer: func(f recall.Facts) (SpokenResponse, error) {
				if f.Projects != nil {
					return SpokenResponse{Text: fmt.Sprintf("You have %d projects.", f.Projects.TotalCount), FrameCount: 4}, nil
				}
				return SpokenResponse{Text: "You have 0 projects.", FrameCount: 4}, nil
			},
		})
		prov := &priorAnswerCaptureProvider{SimProvider: sim}
		sess, disp, ready, now := newVisibleAnswerTestSession(t, prov, true)

		rec := &fakeRecaller{
			facts: recall.Facts{
				Status:   recall.StatusOK,
				AsOf:     *now,
				Projects: &recall.ProjectSummary{TotalCount: 0, Names: []string{}},
			},
			allow: true,
		}
		sess.SetRecall(rec, true)
		sess.SetRecallTuning(0, time.Hour, 0)

		// Turn 1: verified zero projects via #7785 read_context kind:"projects".
		msgs1, frames1 := runVisibleTurn(t, sess, ready.Epoch, "u_proj_0", "r_proj_0", "how many projects do i have")
		assertZeroSendsAndNoToolResult(t, disp, msgs1)
		if len(frames1) == 0 {
			t.Fatal("verified zero project count should be spoken")
		}
		ps1, ok := firstPlaybackStart(msgs1)
		if !ok {
			t.Fatal("expected playback.start for verified zero project count")
		}
		if err := sess.HandlePlaybackAck(context.Background(), PlaybackAckMessage{
			V: ProtocolVersion, Type: TypePlaybackAck, Epoch: ready.Epoch,
			PlaybackID: ps1.PlaybackID, Generation: ps1.Generation,
			Seq: int64(ps1.TotalFrames - 1), Status: PlaybackAckCompleted,
		}); err != nil {
			t.Fatal(err)
		}
		sess.DrainOutbound()

		// Verified recall answer is tracked as VisibleAnswerRecall in visibleAnswers.
		va := sess.VisibleAnswers()
		if len(va) != 1 || va[0].Kind != VisibleAnswerRecall || va[0].Delivery != VisibleDeliveryPlaybackCompleted || va[0].Text != "You have 0 projects." {
			t.Fatalf("visibleAnswers after verified project count = %+v", va)
		}

		// Turn 2: follow-up "What was the last thing you told me?" recalls the verified project count.
		msgs2, _ := runVisibleTurn(t, sess, ready.Epoch, "u_last", "r_last", "What was the last thing you told me?")
		assertZeroSendsAndNoToolResult(t, disp, msgs2)
		caps2 := allCaptions(msgs2)
		if len(caps2) != 1 || caps2[0].Text != "My last spoken answer was: You have 0 projects." {
			t.Fatalf("follow-up recall of project count = %+v", caps2)
		}

		// Turn 3: read error reports unavailable (never 0) with zero sends.
		rec.readErr = errors.New("store unavailable")
		msgs3, frames3 := runVisibleTurn(t, sess, ready.Epoch, "u_proj_err", "r_proj_err", "how many projects do i have")
		assertZeroSendsAndNoToolResult(t, disp, msgs3)
		if len(frames3) != 0 {
			t.Fatalf("failed read must not speak audio, got %d frames", len(frames3))
		}
		caps3 := allCaptions(msgs3)
		if len(caps3) != 1 || caps3[0].Text != RecallUnavailableText {
			t.Fatalf("failed read caption = %+v, want %q", caps3, RecallUnavailableText)
		}
		srcs3 := allAnswerSources(msgs3)
		if len(srcs3) != 1 || srcs3[0].State != AnswerSourceUnavailable {
			t.Fatalf("failed read answer.source = %+v, want unavailable", srcs3)
		}
	})
}
