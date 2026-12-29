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
	"strings"
	"sync/atomic"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/catalog"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

type helpFeedbackProvider struct {
	planCalls  atomic.Int32
	synthCalls atomic.Int32
	planFn     func(req UtteranceRequest) (ProviderPlan, error)
	synthFn    func(ctx context.Context, refID, text string, format AudioFormat, frameCount int) ([][]byte, error)
}

func (p *helpFeedbackProvider) PlanUtterance(_ context.Context, req UtteranceRequest) (ProviderPlan, error) {
	p.planCalls.Add(1)
	if p.planFn != nil {
		return p.planFn(req)
	}
	return ProviderPlan{}, nil
}

func (p *helpFeedbackProvider) RespondToReceipt(_ context.Context, _ string, _ ToolResultMessage) (SpokenResponse, error) {
	return SpokenResponse{Text: "Done.", FrameCount: 2}, nil
}

func (p *helpFeedbackProvider) RespondToRead(_ context.Context, _ string, _ recall.Facts) (SpokenResponse, error) {
	return SpokenResponse{Text: "Checked.", FrameCount: 2}, nil
}

func (p *helpFeedbackProvider) SynthesizeSpeech(ctx context.Context, refID, text string, format AudioFormat, frameCount int) ([][]byte, error) {
	p.synthCalls.Add(1)
	if p.synthFn != nil {
		return p.synthFn(ctx, refID, text, format, frameCount)
	}
	if frameCount <= 0 {
		frameCount = 2
	}
	out := make([][]byte, frameCount)
	for i := range out {
		out[i] = make([]byte, format.BytesPerFrame())
	}
	return out, nil
}

func newHelpFeedbackSession(t *testing.T, prov Provider) (*Session, *SimDispatcher, SessionReadyMessage) {
	t.Helper()
	disp := NewSimDispatcher([]DirectoryAgent{
		{AgentID: "designer", Project: "alpha", DisplayName: "Designer", Allowed: true},
	})
	facts := catalog.SessionFacts{
		Revision:                       1,
		Provider:                       "gemini",
		ProviderHasVerifiedSpeechInput: false,
		RecallEnabled:                  true,
		ProjectCountReadAvailable:      true,
		AuthorizedAgentCount:           1,
		ProviderSupportsRecall:         true,
		ClientSupportsDraft:            true,
		ClientSupportsRecall:           true,
		ClientSupportsDirect:           true,
		ClientSupportsHelpCatalog:      true,
	}
	sess := NewSession(prov, disp, SessionConfig{
		SessionID:     "vs_help_feedback",
		RecallAllowed: true,
		CatalogFacts:  &facts,
	})
	sess.SetRecall(&catalogStubRecaller{checkOK: true}, true)
	ready := helloForCatalogTest(sess, []string{
		CapabilityDirectAnswers,
		CapabilityHelpCatalogV1,
		CapabilityDraft,
		CapabilityRecall,
	}, true)
	return sess, disp, ready
}

func runHelpFeedbackTurn(t *testing.T, sess *Session, epoch uint64, uid, transcript string) ([]Message, []AudioFrame) {
	t.Helper()
	if err := sess.HandleInputStart(InputStartMessage{
		V:           ProtocolVersion,
		Type:        TypeInputStart,
		Epoch:       epoch,
		UtteranceID: uid,
		StreamID:    1,
		Trigger:     TriggerPTT,
		Audio:       DefaultAudioFormat(),
	}, "req_"+uid, transcript); err != nil {
		t.Fatalf("HandleInputStart: %v", err)
	}
	if err := sess.HandleInputEnd(context.Background(), InputEndMessage{
		V:           ProtocolVersion,
		Type:        TypeInputEnd,
		Epoch:       epoch,
		UtteranceID: uid,
		StreamID:    1,
		Disposition: InputDispositionCommit,
		Reason:      InputEndRelease,
	}); err != nil {
		t.Fatalf("HandleInputEnd: %v", err)
	}
	return sess.DrainOutbound()
}

func assertNoAudioUnavailableOrSpeechFailure(t *testing.T, sess *Session, msgs []Message) {
	t.Helper()
	for _, c := range assistantCaptions(msgs) {
		if c == AudioUnavailableText {
			t.Fatalf("unexpected %q in captions: %q", AudioUnavailableText, assistantCaptions(msgs))
		}
	}
	for _, ev := range sess.Timeline() {
		if ev.Kind == TimelineSpeechFailed {
			t.Fatalf("unexpected TimelineSpeechFailed event: %+v", ev)
		}
	}
}

func assertSingleHelpFailureStatus(t *testing.T, sess *Session, disp *SimDispatcher, msgs []Message, frames []AudioFrame) {
	t.Helper()
	if len(disp.SentDMs()) != 0 {
		t.Fatalf("dispatched %d DMs, want 0", len(disp.SentDMs()))
	}
	if len(playbackStarts(msgs)) != 0 || len(frames) != 0 {
		t.Fatalf("expected 0 playbacks and 0 frames on failure, got starts=%d frames=%d", len(playbackStarts(msgs)), len(frames))
	}
	for _, m := range msgs {
		if _, ok := m.(SessionErrorMessage); ok {
			t.Fatalf("unexpected session.error: %+v", m)
		}
		if c, ok := m.(CaptionUpdateMessage); ok && c.PlaybackID != "" {
			t.Fatalf("display-only caption must have empty PlaybackID: %+v", c)
		}
	}
	caps := assistantCaptions(msgs)
	if len(caps) != 2 || !strings.Contains(caps[0], "send a message to an agent") || caps[1] != AudioUnavailableText {
		t.Fatalf("captions = %q, want [truthful help caption, %q] (no duplicate status)", caps, AudioUnavailableText)
	}
	for _, va := range sess.VisibleAnswers() {
		if va.Text == AudioUnavailableText || va.PlaybackID != "" {
			t.Fatalf("AudioUnavailableText or PlaybackID leaked into VisibleAnswers: %+v", va)
		}
	}
	var speechFailedCount int
	for _, ev := range sess.Timeline() {
		if ev.Kind == TimelineSpeechFailed && ev.Detail == "local_direct_synthesis_failed" {
			speechFailedCount++
		}
	}
	if speechFailedCount != 1 {
		t.Fatalf("TimelineSpeechFailed(local_direct_synthesis_failed) count = %d, want 1; timeline=%+v", speechFailedCount, sess.Timeline())
	}
}

func TestHelpFeedback_SynthesisFailureEmitsSingleStatusAndTimeline(t *testing.T) {
	cases := []struct {
		name       string
		transcript string
		planFn     func(req UtteranceRequest) (ProviderPlan, error)
		synthFn    func(ctx context.Context, refID, text string, format AudioFormat, frameCount int) ([][]byte, error)
	}{
		{
			name:       "transport_error_trusted_text",
			transcript: "What can you help me with?",
			synthFn: func(context.Context, string, string, AudioFormat, int) ([][]byte, error) {
				return nil, errors.New("synthetic transport error")
			},
		},
		{
			name:       "empty_audio_frames_model_help_tool",
			transcript: "",
			planFn: func(UtteranceRequest) (ProviderPlan, error) {
				return ProviderPlan{
					RequestHelpCall: &RequestHelpCall{ProviderToolCallID: "tc_help_1"},
				}, nil
			},
			synthFn: func(context.Context, string, string, AudioFormat, int) ([][]byte, error) {
				return [][]byte{}, nil
			},
		},
		{
			name:       "turn_budget_exhausted",
			transcript: "What can you help me with?",
			synthFn: func(context.Context, string, string, AudioFormat, int) ([][]byte, error) {
				return nil, ErrTurnBudgetExhausted
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prov := &helpFeedbackProvider{
				planFn:  tc.planFn,
				synthFn: tc.synthFn,
			}
			sess, disp, ready := newHelpFeedbackSession(t, prov)

			msgs, frames := runHelpFeedbackTurn(t, sess, ready.Epoch, "u_synth_fail", tc.transcript)
			assertSingleHelpFailureStatus(t, sess, disp, msgs, frames)
			if got := prov.synthCalls.Load(); got != 1 {
				t.Fatalf("synth calls = %d, want 1 (no retry)", got)
			}
		})
	}
}

func TestHelpFeedback_LeaseDenialEmitsSingleStatusZeroSynthAndRecovers(t *testing.T) {
	prov := &helpFeedbackProvider{}
	sess, disp, ready := newHelpFeedbackSession(t, prov)

	gate := newGate(false)
	sess.SetPlaybackGate(gate.fn)

	msgs, frames := runHelpFeedbackTurn(t, sess, ready.Epoch, "u_lease_denied", "What can you help me with?")
	assertSingleHelpFailureStatus(t, sess, disp, msgs, frames)
	if got := gate.calls.Load(); got != 1 {
		t.Fatalf("playback gate calls = %d, want 1", got)
	}
	if got := prov.synthCalls.Load(); got != 0 {
		t.Fatalf("provider synth calls after lease denial = %d, want 0", got)
	}

	// Restore lease: next Help turn plays audio cleanly with no AudioUnavailableText.
	gate.allow.Store(true)
	msgsOK, framesOK := runHelpFeedbackTurn(t, sess, ready.Epoch, "u_lease_ok", "What can you help me with?")
	if len(playbackStarts(msgsOK)) != 1 || len(framesOK) == 0 {
		t.Fatalf("recovered Help turn must play audio once: starts=%d frames=%d", len(playbackStarts(msgsOK)), len(framesOK))
	}
	for _, c := range assistantCaptions(msgsOK) {
		if c == AudioUnavailableText {
			t.Fatalf("unexpected %q on recovered Help turn", AudioUnavailableText)
		}
	}
}

func TestHelpFeedback_IntentionalSuppressionEmitsNoFalseFailure(t *testing.T) {
	t.Run("away_before_synthesis", func(t *testing.T) {
		prov := &helpFeedbackProvider{
			synthFn: func(context.Context, string, string, AudioFormat, int) ([][]byte, error) {
				return nil, errors.New("should not be called while away")
			},
		}
		sess, disp, ready := newHelpFeedbackSession(t, prov)

		if err := sess.HandleInputStart(InputStartMessage{
			V:           ProtocolVersion,
			Type:        TypeInputStart,
			Epoch:       ready.Epoch,
			UtteranceID: "u_away",
			StreamID:    1,
			Trigger:     TriggerPTT,
			Audio:       DefaultAudioFormat(),
		}, "req_away", "What can you help me with?"); err != nil {
			t.Fatalf("HandleInputStart: %v", err)
		}
		if err := sess.HandleActivityUpdate(context.Background(), ActivityUpdateMessage{
			V:        ProtocolVersion,
			Type:     TypeActivityUpdate,
			Epoch:    ready.Epoch,
			Presence: PresenceAway,
		}); err != nil {
			t.Fatalf("HandleActivityUpdate: %v", err)
		}
		sess.DrainOutbound()
		if err := sess.HandleInputEnd(context.Background(), InputEndMessage{
			V:           ProtocolVersion,
			Type:        TypeInputEnd,
			Epoch:       ready.Epoch,
			UtteranceID: "u_away",
			StreamID:    1,
			Disposition: InputDispositionCommit,
			Reason:      InputEndRelease,
		}); err != nil {
			t.Fatalf("HandleInputEnd: %v", err)
		}

		msgs, frames := sess.DrainOutbound()
		if len(disp.SentDMs()) != 0 || prov.synthCalls.Load() != 0 || len(frames) != 0 || len(playbackStarts(msgs)) != 0 {
			t.Fatalf("away turn must suppress audio: dms=%d synth=%d frames=%d starts=%d",
				len(disp.SentDMs()), prov.synthCalls.Load(), len(frames), len(playbackStarts(msgs)))
		}
		caps := assistantCaptions(msgs)
		if len(caps) != 1 || !strings.Contains(caps[0], "send a message to an agent") {
			t.Fatalf("away captions = %q, want 1 truthful help caption without %q", caps, AudioUnavailableText)
		}
		assertNoAudioUnavailableOrSpeechFailure(t, sess, msgs)
	})

	t.Run("superseded_mid_synthesis_by_away", func(t *testing.T) {
		var sess *Session
		var ready SessionReadyMessage
		prov := &helpFeedbackProvider{
			synthFn: func(context.Context, string, string, AudioFormat, int) ([][]byte, error) {
				if err := sess.HandleActivityUpdate(context.Background(), ActivityUpdateMessage{
					V:        ProtocolVersion,
					Type:     TypeActivityUpdate,
					Epoch:    ready.Epoch,
					Presence: PresenceAway,
				}); err != nil {
					t.Errorf("HandleActivityUpdate mid-synthesis: %v", err)
				}
				return nil, errors.New("late provider error after away")
			},
		}
		var disp *SimDispatcher
		sess, disp, ready = newHelpFeedbackSession(t, prov)

		msgs, frames := runHelpFeedbackTurn(t, sess, ready.Epoch, "u_superseded_away", "What can you help me with?")
		if len(disp.SentDMs()) != 0 || len(frames) != 0 || len(playbackStarts(msgs)) != 0 {
			t.Fatalf("superseded turn must emit no audio: dms=%d frames=%d starts=%d",
				len(disp.SentDMs()), len(frames), len(playbackStarts(msgs)))
		}
		caps := assistantCaptions(msgs)
		if len(caps) != 1 || !strings.Contains(caps[0], "send a message to an agent") {
			t.Fatalf("superseded captions = %q, want 1 truthful help caption without %q", caps, AudioUnavailableText)
		}
		assertNoAudioUnavailableOrSpeechFailure(t, sess, msgs)
	})

	t.Run("barge_in_mid_synthesis", func(t *testing.T) {
		var sess *Session
		var ready SessionReadyMessage
		prov := &helpFeedbackProvider{
			synthFn: func(ctx context.Context, _ string, _ string, _ AudioFormat, _ int) ([][]byte, error) {
				if err := sess.HandleInputStart(InputStartMessage{
					V:           ProtocolVersion,
					Type:        TypeInputStart,
					Epoch:       ready.Epoch,
					UtteranceID: "u_barge_next",
					StreamID:    2,
					Trigger:     TriggerPTT,
					Audio:       DefaultAudioFormat(),
				}, "req_barge_next", "never mind"); err != nil {
					t.Errorf("HandleInputStart mid-synthesis: %v", err)
				}
				return nil, ctx.Err()
			},
		}
		var disp *SimDispatcher
		sess, disp, ready = newHelpFeedbackSession(t, prov)

		msgs, frames := runHelpFeedbackTurn(t, sess, ready.Epoch, "u_barge_in", "What can you help me with?")
		if len(disp.SentDMs()) != 0 || len(frames) != 0 || len(playbackStarts(msgs)) != 0 {
			t.Fatalf("barge-in turn must emit no audio: dms=%d frames=%d starts=%d",
				len(disp.SentDMs()), len(frames), len(playbackStarts(msgs)))
		}
		assertNoAudioUnavailableOrSpeechFailure(t, sess, msgs)
	})

	t.Run("context_cancelled_mid_synthesis", func(t *testing.T) {
		turnCtx, cancelTurn := context.WithCancel(context.Background())
		defer cancelTurn()
		prov := &helpFeedbackProvider{
			synthFn: func(ctx context.Context, _ string, _ string, _ AudioFormat, _ int) ([][]byte, error) {
				cancelTurn()
				return nil, ctx.Err()
			},
		}
		sess, disp, ready := newHelpFeedbackSession(t, prov)

		if err := sess.HandleInputStart(InputStartMessage{
			V:           ProtocolVersion,
			Type:        TypeInputStart,
			Epoch:       ready.Epoch,
			UtteranceID: "u_ctx_cancel",
			StreamID:    1,
			Trigger:     TriggerPTT,
			Audio:       DefaultAudioFormat(),
		}, "req_ctx_cancel", "What can you help me with?"); err != nil {
			t.Fatalf("HandleInputStart: %v", err)
		}
		if err := sess.HandleInputEnd(turnCtx, InputEndMessage{
			V:           ProtocolVersion,
			Type:        TypeInputEnd,
			Epoch:       ready.Epoch,
			UtteranceID: "u_ctx_cancel",
			StreamID:    1,
			Disposition: InputDispositionCommit,
			Reason:      InputEndRelease,
		}); err != nil {
			t.Fatalf("HandleInputEnd: %v", err)
		}

		msgs, frames := sess.DrainOutbound()
		if len(disp.SentDMs()) != 0 || len(frames) != 0 || len(playbackStarts(msgs)) != 0 {
			t.Fatalf("cancelled turn must emit no audio: dms=%d frames=%d starts=%d",
				len(disp.SentDMs()), len(frames), len(playbackStarts(msgs)))
		}
		assertNoAudioUnavailableOrSpeechFailure(t, sess, msgs)
	})
}

func TestHelpFeedback_FaithfulPositiveControlPlaysAudioWithoutUnavailableStatus(t *testing.T) {
	prov := &helpFeedbackProvider{}
	sess, disp, ready := newHelpFeedbackSession(t, prov)

	msgs, frames := runHelpFeedbackTurn(t, sess, ready.Epoch, "u_help_ok", "What can you help me with?")
	if len(disp.SentDMs()) != 0 {
		t.Fatalf("dispatched %d DMs, want 0", len(disp.SentDMs()))
	}
	if got := prov.planCalls.Load(); got != 0 {
		t.Fatalf("trusted-text Help invoked PlanUtterance %d times, want 0", got)
	}
	if got := prov.synthCalls.Load(); got != 1 {
		t.Fatalf("synth calls = %d, want 1", got)
	}
	starts := playbackStarts(msgs)
	if len(starts) != 1 || starts[0].Kind != PlaybackKindReceipt || len(frames) == 0 {
		t.Fatalf("expected 1 receipt playback with frames, got starts=%+v frames=%d", starts, len(frames))
	}
	caps := assistantCaptions(msgs)
	if len(caps) != 1 || !strings.Contains(caps[0], "send a message to an agent") {
		t.Fatalf("captions = %q, want 1 truthful help caption", caps)
	}
	assertNoAudioUnavailableOrSpeechFailure(t, sess, msgs)
}
