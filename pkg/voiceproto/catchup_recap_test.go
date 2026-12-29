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
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/replyrender"
)

type fakeRecapProvider struct {
	*SimProvider

	mu                 sync.Mutex
	realtimeRecapCalls int
	recapCalls         int
	renderCalls        int
	lastRecapReq       CatchupRecapRequest
	recapTranscript    string
	recapErr           error
	recapFrames        int
	recapHook          func(ctx context.Context, req CatchupRecapRequest)
	renderHook         func(ctx context.Context, req CatchupRecapRequest)
}

func newFakeRecapProvider(transcript string) *fakeRecapProvider {
	return &fakeRecapProvider{
		SimProvider:     NewSimProvider(),
		recapTranscript: transcript,
		recapFrames:     4,
	}
}

type fakeRecapProviderGen struct {
	p *fakeRecapProvider
}

func (g *fakeRecapProviderGen) ProviderName() string { return "fake" }
func (g *fakeRecapProviderGen) ModelName() string    { return "fake-recap" }

func (g *fakeRecapProviderGen) Generate(ctx context.Context, _ string, userContent string, _ int) (string, replyrender.Usage, error) {
	var parsed CatchupRecapRequest
	_ = json.Unmarshal([]byte(userContent), &parsed)

	g.p.mu.Lock()
	g.p.renderCalls++
	g.p.lastRecapReq = parsed
	tr := g.p.recapTranscript
	err := g.p.recapErr
	hook := g.p.renderHook
	g.p.mu.Unlock()

	if hook != nil {
		hook(ctx, parsed)
	}
	if err != nil {
		return "", replyrender.Usage{Provider: "fake", Model: "fake-recap"}, err
	}
	return tr, replyrender.Usage{Provider: "fake", Model: "fake-recap", PromptTokens: 60, OutputTokens: 20, TotalTokens: 80}, nil
}

func (p *fakeRecapProvider) renderer() *replyrender.Renderer {
	return replyrender.NewRenderer(replyrender.Config{
		Generator:    &fakeRecapProviderGen{p: p},
		BudgetTokens: 100000,
	})
}

func (p *fakeRecapProvider) SynthesizeSpeechWithTranscript(ctx context.Context, refID, text string, format AudioFormat, frameCount int) ([][]byte, string, error) {
	if SynthesisPurposeFromContext(ctx) == SynthesisPurposeCatchupRecap {
		p.mu.Lock()
		p.recapCalls++
		n := p.recapFrames
		hook := p.recapHook
		req := p.lastRecapReq
		p.mu.Unlock()

		if hook != nil {
			hook(ctx, req)
		}
		if n <= 0 {
			n = 4
		}
		bpf := format.BytesPerFrame()
		if bpf <= 0 {
			bpf = DefaultAudioFormat().BytesPerFrame()
		}
		frames := make([][]byte, n)
		for i := range n {
			frames[i] = make([]byte, bpf)
		}
		return frames, text, nil
	}
	frames, err := p.SynthesizeSpeech(ctx, refID, text, format, frameCount)
	if err != nil {
		return nil, "", err
	}
	return frames, text, nil
}

func (p *fakeRecapProvider) SynthesizeCatchupRecap(_ context.Context, _ CatchupRecapRequest, _ AudioFormat) ([][]byte, string, error) {
	p.mu.Lock()
	p.realtimeRecapCalls++
	p.mu.Unlock()
	return nil, "", errors.New("FORBIDDEN: Realtime SynthesizeCatchupRecap must never be called")
}

func newRecapTestSession(t *testing.T, prov Provider) *Session {
	t.Helper()
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	s := NewSession(prov, NewSimDispatcher(nil), SessionConfig{
		SessionID:       "vs_recap_test",
		IdleTimeout:     time.Minute,
		Clock:           func() time.Time { return now },
		FeedCorrelation: true,
	})
	if fp, ok := prov.(*fakeRecapProvider); ok {
		s.SetReplyRenderer(fp.renderer(), "recap-test-user", true)
	}
	s.BeginTransportConnect()
	ready, err := s.HandleHello(context.Background(), SessionHelloMessage{
		V:            ProtocolVersion,
		Type:         TypeSessionHello,
		ClientKind:   ClientKindWeb,
		Audio:        DefaultAudioFormat(),
		Capabilities: []string{CapabilityOfferStatusV1, CapabilityCatchupRecapV1},
	})
	if err != nil {
		t.Fatalf("HandleHello: %v", err)
	}
	if !ready.CatchupRecapV1 {
		t.Fatalf("expected CatchupRecapV1 negotiated in session.ready")
	}
	_ = s.DrainOutboundOrdered()
	return s
}

func gardenBacklogReplies(base time.Time) []IncomingReply {
	return []IncomingReply{
		{
			MessageID:          "msg_window",
			SourceKey:          "message:msg_window",
			ReplyToMessageID:   "req_window",
			Sender:             "garden-planner",
			SenderAgentID:      "agent_gp",
			Project:            "yard",
			ProjectID:          "proj_yard",
			Summary:            "Basil for the window.",
			ParentVerified:     true,
			ParentLabel:        "window",
			SensitivityChecked: true,
			CreatedAt:          base.Add(-3 * time.Minute),
		},
		{
			MessageID:          "msg_patio",
			SourceKey:          "message:msg_patio",
			ReplyToMessageID:   "req_patio",
			Sender:             "garden-planner",
			SenderAgentID:      "agent_gp",
			Project:            "yard",
			ProjectID:          "proj_yard",
			Summary:            "Mint for the patio.",
			ParentVerified:     true,
			ParentLabel:        "patio",
			SensitivityChecked: true,
			CreatedAt:          base.Add(-2 * time.Minute),
		},
		{
			MessageID:          "msg_border",
			SourceKey:          "message:msg_border",
			ReplyToMessageID:   "req_border",
			Sender:             "garden-planner",
			SenderAgentID:      "agent_gp",
			Project:            "yard",
			ProjectID:          "proj_yard",
			Summary:            "Thyme for the border.",
			ParentVerified:     true,
			ParentLabel:        "border",
			SensitivityChecked: true,
			CreatedAt:          base.Add(-1 * time.Minute),
		},
	}
}

func TestGroupedCatchup_FirstProof_SingleRecapZeroCuesAndDurableSeparation(t *testing.T) {
	transcript := "The garden planner picked basil for the window, mint for the patio, and thyme for the border."
	prov := newFakeRecapProvider(transcript)
	s := newRecapTestSession(t, prov)

	ctx := context.Background()
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	if err := s.DeliverInitialBacklog(ctx, gardenBacklogReplies(now)); err != nil {
		t.Fatalf("DeliverInitialBacklog: %v", err)
	}

	items := s.DrainOutboundOrdered()
	var (
		cardIDs    []string
		recapStart *PlaybackStartMessage
		cueCount   int
		audioCount int
		playingCap *CaptionUpdateMessage
	)
	for _, it := range items {
		if it.Frame != nil {
			audioCount++
			continue
		}
		switch m := it.Message.(type) {
		case ReplyCardMessage:
			cardIDs = append(cardIDs, m.MessageID)
			if m.RecapOutcome != "" {
				t.Fatalf("source card %s must not carry recap_outcome before completion, got %q", m.MessageID, m.RecapOutcome)
			}
		case PlaybackStartMessage:
			if m.Kind == PlaybackKindCue {
				cueCount++
			}
			if m.Kind == PlaybackKindCatchupRecap {
				cp := m
				recapStart = &cp
			}
		case CaptionUpdateMessage:
			if m.RecapStatus == RecapStatusPlaying {
				cp := m
				playingCap = &cp
			}
		}
	}

	if len(cardIDs) != 3 {
		t.Fatalf("expected 3 source cards, got %d (%v)", len(cardIDs), cardIDs)
	}
	if cueCount != 0 {
		t.Fatalf("expected 0 per-card cues, got %d", cueCount)
	}
	if recapStart == nil {
		t.Fatalf("expected 1 playback.start(kind=catchup_recap)")
	}
	if len(recapStart.MessageIDs) != 3 {
		t.Fatalf("expected recap playback.start to reference 3 message_ids, got %v", recapStart.MessageIDs)
	}
	if audioCount != 4 {
		t.Fatalf("expected 4 audio frames, got %d", audioCount)
	}
	if playingCap == nil || playingCap.Text != transcript || playingCap.RecapID == "" {
		t.Fatalf("expected playing recap caption matching verified transcript, got %+v", playingCap)
	}

	// Before playback.ack(completed): zero recap acks, all 3 replies unplayed.
	if acks := s.DrainReplyRecapAcks(); len(acks) != 0 {
		t.Fatalf("expected 0 recap acks before completion, got %d", len(acks))
	}
	if replyAcks := s.DrainReplyAcks(); len(replyAcks) != 0 {
		t.Fatalf("expected 0 reply acks before completion, got %d", len(replyAcks))
	}

	// Complete the recap stream.
	err := s.HandlePlaybackAck(ctx, PlaybackAckMessage{
		V:          ProtocolVersion,
		Type:       TypePlaybackAck,
		Epoch:      s.Epoch(),
		PlaybackID: recapStart.PlaybackID,
		Generation: recapStart.Generation,
		Seq:        3,
		Status:     PlaybackAckCompleted,
	})
	if err != nil {
		t.Fatalf("HandlePlaybackAck: %v", err)
	}

	// Recap completion must emit ReplyRecapAckEvent(completed) and NEVER mark full replies completed.
	recapAcks := s.DrainReplyRecapAcks()
	if len(recapAcks) != 1 || recapAcks[0].Outcome != RecapOutcomeCompleted || len(recapAcks[0].MessageIDs) != 3 {
		t.Fatalf("expected 1 completed recap ack for 3 IDs, got %+v", recapAcks)
	}
	if replyAcks := s.DrainReplyAcks(); len(replyAcks) != 0 {
		t.Fatalf("hearing a recap must NEVER emit terminal ReplyAckCompleted, got %+v", replyAcks)
	}
	for _, id := range []string{"msg_window", "msg_patio", "msg_border"} {
		rec, ok := s.Reply(id)
		if !ok {
			t.Fatalf("missing reply %s", id)
		}
		if rec.Completed {
			t.Fatalf("reply %s must remain unplayed (Completed == false) after recap", id)
		}
		if !rec.Recapped || rec.RecapOutcome != RecapOutcomeCompleted {
			t.Fatalf("reply %s expected Recapped=true, Outcome=completed, got %+v", id, rec)
		}
	}

	// Reconnecting to a fresh session with already-recapped rows must NOT repeat the recap.
	prov2 := newFakeRecapProvider(transcript)
	s2 := newRecapTestSession(t, prov2)
	recappedBacklog := gardenBacklogReplies(now)
	for i := range recappedBacklog {
		recappedBacklog[i].Recapped = true
		recappedBacklog[i].RecapOutcome = RecapOutcomeCompleted
	}
	if err := s2.DeliverInitialBacklog(ctx, recappedBacklog); err != nil {
		t.Fatalf("DeliverInitialBacklog reconnect: %v", err)
	}
	if prov2.recapCalls != 0 {
		t.Fatalf("expected 0 recap synthesis calls on reconnect for already-recapped items, got %d", prov2.recapCalls)
	}
	for _, it := range s2.DrainOutboundOrdered() {
		if it.Frame != nil {
			t.Fatalf("expected 0 audio frames on reconnect for already-recapped items")
		}
		if pb, ok := it.Message.(PlaybackStartMessage); ok {
			t.Fatalf("expected 0 playback.start on reconnect, got %+v", pb)
		}
	}
}

func TestGroupedCatchup_FailClosedSwappedFactsAndFallbackPhrase(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name       string
		transcript string
		err        error
	}{
		{
			name:       "swapped garden herbs",
			transcript: "The garden planner picked mint for the window, basil for the patio, and thyme for the border.",
		},
		{
			name:       "injected fallback wording",
			transcript: "You have 3 replies. Select a reply to hear the details.",
		},
		{
			name: "provider error",
			err:  errors.New("upstream unavailable"),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prov := newFakeRecapProvider(tc.transcript)
			prov.recapErr = tc.err
			s := newRecapTestSession(t, prov)
			if err := s.DeliverInitialBacklog(context.Background(), gardenBacklogReplies(now)); err != nil {
				t.Fatalf("DeliverInitialBacklog: %v", err)
			}
			var countOnlyCap *CaptionUpdateMessage
			for _, it := range s.DrainOutboundOrdered() {
				if it.Frame != nil {
					t.Fatalf("fail-closed recap must release 0 provider audio frames")
				}
				if pb, ok := it.Message.(PlaybackStartMessage); ok {
					t.Fatalf("fail-closed recap must emit 0 playback.start, got %+v", pb)
				}
				if capMsg, ok := it.Message.(CaptionUpdateMessage); ok && capMsg.RecapStatus == RecapStatusCountOnly {
					cp := capMsg
					countOnlyCap = &cp
				}
			}
			if countOnlyCap == nil {
				t.Fatalf("expected Hub count_only fallback caption")
			}
			if acks := s.DrainReplyRecapAcks(); len(acks) != 0 {
				t.Fatalf("count_only fallback must never set recapped_at, got %+v", acks)
			}
		})
	}
}

func TestGroupedCatchup_ExplicitStopVsTransportDisconnect(t *testing.T) {
	transcript := "The garden planner picked basil for the window, mint for the patio, and thyme for the border."
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)

	t.Run("explicit stop persists stopped outcome and keeps replies unplayed", func(t *testing.T) {
		prov := newFakeRecapProvider(transcript)
		s := newRecapTestSession(t, prov)
		if err := s.DeliverInitialBacklog(context.Background(), gardenBacklogReplies(now)); err != nil {
			t.Fatalf("DeliverInitialBacklog: %v", err)
		}
		var recapStart PlaybackStartMessage
		for _, it := range s.DrainOutboundOrdered() {
			if pb, ok := it.Message.(PlaybackStartMessage); ok && pb.Kind == PlaybackKindCatchupRecap {
				recapStart = pb
			}
		}
		if recapStart.PlaybackID == "" {
			t.Fatalf("expected active catchup_recap playback")
		}

		if err := s.HandleSessionCancel(SessionCancelMessage{
			V:          ProtocolVersion,
			Type:       TypeSessionCancel,
			Epoch:      s.Epoch(),
			Generation: recapStart.Generation,
			PlaybackID: recapStart.PlaybackID,
			Reason:     "user_stop",
		}); err != nil {
			t.Fatalf("HandleSessionCancel: %v", err)
		}

		recapAcks := s.DrainReplyRecapAcks()
		if len(recapAcks) != 1 || recapAcks[0].Outcome != RecapOutcomeStopped || len(recapAcks[0].MessageIDs) != 3 {
			t.Fatalf("expected stopped recap ack for 3 IDs, got %+v", recapAcks)
		}
		var sawStoppedCaption bool
		for _, it := range s.DrainOutboundOrdered() {
			if capMsg, ok := it.Message.(CaptionUpdateMessage); ok && capMsg.RecapStatus == RecapStatusStopped {
				sawStoppedCaption = true
			}
		}
		if !sawStoppedCaption {
			t.Fatalf("expected caption.update with recap_status=stopped")
		}
		for _, id := range []string{"msg_window", "msg_patio", "msg_border"} {
			rec, _ := s.Reply(id)
			if rec.Completed {
				t.Fatalf("reply %s must remain unplayed after explicit Stop", id)
			}
			if rec.RecapOutcome != RecapOutcomeStopped {
				t.Fatalf("reply %s expected RecapOutcome=stopped, got %q", id, rec.RecapOutcome)
			}
		}
	})

	t.Run("transport disconnect leaves recapped_at nil", func(t *testing.T) {
		prov := newFakeRecapProvider(transcript)
		s := newRecapTestSession(t, prov)
		if err := s.DeliverInitialBacklog(context.Background(), gardenBacklogReplies(now)); err != nil {
			t.Fatalf("DeliverInitialBacklog: %v", err)
		}
		_ = s.DrainOutboundOrdered()

		s.Disconnect()
		if acks := s.DrainReplyRecapAcks(); len(acks) != 0 {
			t.Fatalf("transport disconnect must not persist recapped_at, got %+v", acks)
		}
		for _, id := range []string{"msg_window", "msg_patio", "msg_border"} {
			rec, _ := s.Reply(id)
			if rec.Recapped || rec.RecapOutcome != "" {
				t.Fatalf("reply %s must remain un-recapped after involuntary disconnect, got %+v", id, rec)
			}
		}
	})
}

func TestGroupedCatchup_MidPlaybackDismissalAndAccessLoss(t *testing.T) {
	transcript := "The garden planner picked basil for the window, mint for the patio, and thyme for the border."
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)

	t.Run("mid-playback dismissal stops recap and clears stale text", func(t *testing.T) {
		prov := newFakeRecapProvider(transcript)
		s := newRecapTestSession(t, prov)
		if err := s.DeliverInitialBacklog(context.Background(), gardenBacklogReplies(now)); err != nil {
			t.Fatalf("DeliverInitialBacklog: %v", err)
		}
		_ = s.DrainOutboundOrdered()

		if err := s.HandleCardAction(context.Background(), CardActionMessage{
			V:         ProtocolVersion,
			Type:      TypeCardAction,
			Epoch:     s.Epoch(),
			MessageID: "msg_window",
			Action:    CardActionDismissed,
		}); err != nil {
			t.Fatalf("HandleCardAction dismiss: %v", err)
		}

		var sawCancel, sawClearedCaption bool
		for _, it := range s.DrainOutboundOrdered() {
			if it.Frame != nil {
				t.Fatalf("expected 0 audio frames after dismissing included recap item")
			}
			if end, ok := it.Message.(PlaybackEndMessage); ok && end.Reason == PlaybackEndCancelled {
				sawCancel = true
			}
			if capMsg, ok := it.Message.(CaptionUpdateMessage); ok && capMsg.RecapStatus == RecapStatusInterrupted && capMsg.Text == "" {
				sawClearedCaption = true
			}
		}
		if !sawCancel || !sawClearedCaption {
			t.Fatalf("expected playback cancel (%v) and cleared stale recap caption (%v)", sawCancel, sawClearedCaption)
		}
		if acks := s.DrainReplyRecapAcks(); len(acks) != 0 {
			t.Fatalf("dismissal interruption must not persist recapped_at, got %+v", acks)
		}
	})

	t.Run("post-synthesis access loss drops all buffered frames fail-closed", func(t *testing.T) {
		allowed := true
		prov := newFakeRecapProvider(transcript)
		prov.recapHook = func(_ context.Context, _ CatchupRecapRequest) {
			// Revoke access mid-synthesis!
			allowed = false
		}
		s := newRecapTestSession(t, prov)
		s.SetAccessChecker(func(_ context.Context, _ string) bool {
			return allowed
		})

		if err := s.DeliverInitialBacklog(context.Background(), gardenBacklogReplies(now)); err != nil {
			t.Fatalf("DeliverInitialBacklog: %v", err)
		}
		for _, it := range s.DrainOutboundOrdered() {
			if it.Frame != nil {
				t.Fatalf("post-synthesis access loss must release 0 audio frames")
			}
			if pb, ok := it.Message.(PlaybackStartMessage); ok {
				t.Fatalf("post-synthesis access loss must emit 0 playback.start, got %+v", pb)
			}
		}
	})
}

func TestGroupedCatchup_FreshArrivalPriorityAndSelectOneDetail(t *testing.T) {
	transcript := "The garden planner picked basil for the window, mint for the patio, and thyme for the border."
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)

	t.Run("fresh arrival arriving during recap plays after recap completes", func(t *testing.T) {
		prov := newFakeRecapProvider(transcript)
		s := newRecapTestSession(t, prov)
		ctx := context.Background()
		if err := s.DeliverInitialBacklog(ctx, gardenBacklogReplies(now)); err != nil {
			t.Fatalf("DeliverInitialBacklog: %v", err)
		}
		var recapStart PlaybackStartMessage
		for _, it := range s.DrainOutboundOrdered() {
			if pb, ok := it.Message.(PlaybackStartMessage); ok && pb.Kind == PlaybackKindCatchupRecap {
				recapStart = pb
			}
		}

		// Fresh reply arrives while recap is playing.
		if err := s.DeliverDelayedReply(ctx, IncomingReply{
			MessageID:        "msg_fresh",
			ReplyToMessageID: "req_fresh",
			Sender:           "build-bot",
			SenderAgentID:    "agent_bb",
			Project:          "core",
			ProjectID:        "proj_core",
			Summary:          "Build succeeded.",
			ParentVerified:   true,
			CreatedAt:        now.Add(1 * time.Second),
		}); err != nil {
			t.Fatalf("DeliverDelayedReply fresh: %v", err)
		}
		_ = s.DrainOutboundOrdered()

		// Completing the recap must automatically play the queued fresh reply.
		if err := s.HandlePlaybackAck(ctx, PlaybackAckMessage{
			V:          ProtocolVersion,
			Type:       TypePlaybackAck,
			Epoch:      s.Epoch(),
			PlaybackID: recapStart.PlaybackID,
			Generation: recapStart.Generation,
			Seq:        3,
			Status:     PlaybackAckCompleted,
		}); err != nil {
			t.Fatalf("HandlePlaybackAck recap: %v", err)
		}

		var freshStarted bool
		for _, it := range s.DrainOutboundOrdered() {
			if pb, ok := it.Message.(PlaybackStartMessage); ok && pb.Kind == PlaybackKindReply && len(pb.MessageIDs) == 1 && pb.MessageIDs[0] == "msg_fresh" {
				freshStarted = true
			}
		}
		if !freshStarted {
			t.Fatalf("expected queued fresh reply to auto-play after recap completion")
		}
	})

	t.Run("selecting one card plays only that card with zero cue and completes only that card", func(t *testing.T) {
		prov := newFakeRecapProvider(transcript)
		s := newRecapTestSession(t, prov)
		ctx := context.Background()
		if err := s.DeliverInitialBacklog(ctx, gardenBacklogReplies(now)); err != nil {
			t.Fatalf("DeliverInitialBacklog: %v", err)
		}
		_ = s.DrainOutboundOrdered()

		if err := s.HandleCardAction(ctx, CardActionMessage{
			V:         ProtocolVersion,
			Type:      TypeCardAction,
			Epoch:     s.Epoch(),
			MessageID: "msg_patio",
			Action:    CardActionSelected,
		}); err != nil {
			t.Fatalf("HandleCardAction selected: %v", err)
		}

		var (
			selectedPB PlaybackStartMessage
			cueCount   int
		)
		for _, it := range s.DrainOutboundOrdered() {
			if pb, ok := it.Message.(PlaybackStartMessage); ok {
				if pb.Kind == PlaybackKindCue {
					cueCount++
				}
				if pb.Kind == PlaybackKindReply {
					selectedPB = pb
				}
			}
		}
		if cueCount != 0 {
			t.Fatalf("expected 0 cue on CardActionSelected, got %d", cueCount)
		}
		if len(selectedPB.MessageIDs) != 1 || selectedPB.MessageIDs[0] != "msg_patio" {
			t.Fatalf("expected selected reply playback for msg_patio, got %+v", selectedPB)
		}

		if err := s.HandlePlaybackAck(ctx, PlaybackAckMessage{
			V:          ProtocolVersion,
			Type:       TypePlaybackAck,
			Epoch:      s.Epoch(),
			PlaybackID: selectedPB.PlaybackID,
			Generation: selectedPB.Generation,
			Seq:        11,
			Status:     PlaybackAckProgress,
		}); err != nil {
			t.Fatalf("HandlePlaybackAck progress: %v", err)
		}
		if err := s.HandlePlaybackAck(ctx, PlaybackAckMessage{
			V:          ProtocolVersion,
			Type:       TypePlaybackAck,
			Epoch:      s.Epoch(),
			PlaybackID: selectedPB.PlaybackID,
			Generation: selectedPB.Generation,
			Seq:        int64(selectedPB.TotalFrames - 1),
			Status:     PlaybackAckCompleted,
		}); err != nil {
			t.Fatalf("HandlePlaybackAck selected: %v", err)
		}

		rWindow, _ := s.Reply("msg_window")
		rPatio, _ := s.Reply("msg_patio")
		rBorder, _ := s.Reply("msg_border")
		if rWindow.Completed || !rPatio.Completed || rBorder.Completed {
			t.Fatalf("only msg_patio should be completed; got window=%v patio=%v border=%v", rWindow.Completed, rPatio.Completed, rBorder.Completed)
		}
	})
}

func TestGroupedCatchup_UnlinkedExcludedAndSameNameCollision(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)

	t.Run("unlinked replies excluded from grouped catch-up", func(t *testing.T) {
		prov := newFakeRecapProvider("should not be called")
		s := newRecapTestSession(t, prov)
		unlinked := []IncomingReply{
			{MessageID: "u1", Sender: "bot", Project: "yard", Summary: "Unlinked one.", ParentVerified: false, CreatedAt: now.Add(-2 * time.Minute)},
			{MessageID: "u2", Sender: "bot", Project: "yard", Summary: "Unlinked two.", ParentVerified: false, CreatedAt: now.Add(-1 * time.Minute)},
		}
		if err := s.DeliverInitialBacklog(context.Background(), unlinked); err != nil {
			t.Fatalf("DeliverInitialBacklog: %v", err)
		}
		if prov.recapCalls != 0 {
			t.Fatalf("unlinked replies must never trigger grouped catch-up, got %d calls", prov.recapCalls)
		}
	})

	t.Run("same-name sender across distinct projects sets ProjectRequired", func(t *testing.T) {
		tr := "Planner in the garden project picked basil for the window. Planner in the kitchen project picked oregano for the shelf."
		prov := newFakeRecapProvider(tr)
		s := newRecapTestSession(t, prov)
		collided := []IncomingReply{
			{MessageID: "c1", SourceKey: "message:c1", ReplyToMessageID: "r1", Sender: "planner", SenderAgentID: "ag1", Project: "garden", ProjectID: "p1", Summary: "Basil for the window.", ParentVerified: true, ParentLabel: "window", SensitivityChecked: true, CreatedAt: now.Add(-2 * time.Minute)},
			{MessageID: "c2", SourceKey: "message:c2", ReplyToMessageID: "r2", Sender: "planner", SenderAgentID: "ag2", Project: "kitchen", ProjectID: "p2", Summary: "Oregano for the shelf.", ParentVerified: true, ParentLabel: "shelf", SensitivityChecked: true, CreatedAt: now.Add(-1 * time.Minute)},
		}
		if err := s.DeliverInitialBacklog(context.Background(), collided); err != nil {
			t.Fatalf("DeliverInitialBacklog: %v", err)
		}
		if prov.recapCalls != 1 {
			t.Fatalf("expected 1 recap call, got %d", prov.recapCalls)
		}
		if len(prov.lastRecapReq.Groups) != 2 || !prov.lastRecapReq.Groups[0].ProjectRequired || !prov.lastRecapReq.Groups[1].ProjectRequired {
			t.Fatalf("expected 2 groups both with ProjectRequired=true, got %+v", prov.lastRecapReq.Groups)
		}
	})

	t.Run("emitted recap caption strips private-use and control runes", func(t *testing.T) {
		rawWithControls := "\uE000\x1bThe garden planner picked basil for the window, mint for the patio, and thyme for the border.\uE001\x00"
		prov := newFakeRecapProvider(rawWithControls)
		s := newRecapTestSession(t, prov)
		if err := s.DeliverInitialBacklog(context.Background(), gardenBacklogReplies(now)); err != nil {
			t.Fatalf("DeliverInitialBacklog: %v", err)
		}
		var capText string
		for _, it := range s.DrainOutboundOrdered() {
			if c, ok := it.Message.(CaptionUpdateMessage); ok && c.RecapStatus == RecapStatusPlaying {
				capText = c.Text
			}
		}
		want := "The garden planner picked basil for the window, mint for the patio, and thyme for the border."
		if capText != want {
			t.Fatalf("expected stripped caption %q, got %q", want, capText)
		}
	})

	t.Run("empty SenderAgentID fails closed when AccessChecker is configured", func(t *testing.T) {
		prov := newFakeRecapProvider("The garden planner picked basil for the window and mint for the patio.")
		s := newRecapTestSession(t, prov)
		s.SetAccessChecker(func(_ context.Context, _ string) bool { return true })
		replies := []IncomingReply{
			{MessageID: "e1", SourceKey: "message:e1", ReplyToMessageID: "r1", Sender: "garden-planner", SenderAgentID: "", Project: "yard", ProjectID: "p1", Summary: "Basil for the window.", ParentVerified: true, ParentLabel: "window", SensitivityChecked: true, CreatedAt: now.Add(-2 * time.Minute)},
			{MessageID: "e2", SourceKey: "message:e2", ReplyToMessageID: "r2", Sender: "garden-planner", SenderAgentID: "", Project: "yard", ProjectID: "p1", Summary: "Mint for the patio.", ParentVerified: true, ParentLabel: "patio", SensitivityChecked: true, CreatedAt: now.Add(-1 * time.Minute)},
		}
		if err := s.DeliverInitialBacklog(context.Background(), replies); err != nil {
			t.Fatalf("DeliverInitialBacklog: %v", err)
		}
		if prov.recapCalls != 0 {
			t.Fatalf("empty SenderAgentID must fail closed when AccessChecker is configured, got %d recap calls", prov.recapCalls)
		}
	})
}
