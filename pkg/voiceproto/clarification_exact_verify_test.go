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
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/catalog"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/memory"
)

// TestDirectOutcome_ExactVerification_ClarificationAndLimitation verifies that
// the shared direct-outcome path in session.go enforces exact transcript
// verification for clarification and limitation lines while never releasing
// unverified frames, never retrying, and showing one display-only
// AudioUnavailableText status on eligible failure.
func TestDirectOutcome_ExactVerification_ClarificationAndLimitation(t *testing.T) {
	candidates := []RecipientCandidate{
		{AgentID: "a-alpha", Project: "alpha", DisplayName: "reporter"},
		{AgentID: "a-beta", Project: "beta", DisplayName: "reporter"},
	}
	cases := []struct {
		name     string
		utter    string
		plan     ProviderPlan
		wantText string
		wantKind DirectOutcomeKind
		wantPB   PlaybackKind
	}{
		{
			name:  "clarification",
			utter: "Ask the reporter",
			plan: ProviderPlan{
				Direct: &DirectOutcome{
					Kind:       DirectOutcomeClarification,
					Text:       "Which one?",
					Candidates: candidates,
				},
			},
			wantText: "Which reporter did you mean: alpha or beta?",
			wantKind: DirectOutcomeClarification,
			wantPB:   PlaybackKindClarification,
		},
		{
			name:  "limitation",
			utter: "How many projects do I have?",
			plan: ProviderPlan{
				Direct: &DirectOutcome{
					Kind: DirectOutcomeLimitation,
					Text: ProjectCountUnavailableText,
				},
			},
			wantText: ProjectCountUnavailableText,
			wantKind: DirectOutcomeLimitation,
			wantPB:   PlaybackKindReceipt,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name+"/matching_transcript_plays_once", func(t *testing.T) {
			vp := &verifiedSpeechProvider{
				Provider: &fixedPlanProvider{plan: tc.plan},
				marker:   0x42,
			}
			sess, disp, ready := newDirectAnswersTestSession(t, vp, true)
			commitDirectTurn(t, sess, ready.Epoch, "utt_match", "req_match", tc.utter)

			msgs, frames := sess.DrainOutbound()
			if len(disp.SentDMs()) != 0 {
				t.Fatalf("dms = %d, want 0", len(disp.SentDMs()))
			}
			if len(vp.asked) != 1 || vp.asked[0] != tc.wantText {
				t.Fatalf("synth asked = %q, want [%q]", vp.asked, tc.wantText)
			}
			starts := playbackStarts(msgs)
			if len(starts) != 1 || starts[0].Kind != tc.wantPB || len(frames) == 0 {
				t.Fatalf("starts=%+v frames=%d, want 1 (%s) with frames", starts, len(frames), tc.wantPB)
			}
			caps := assistantCaptions(msgs)
			if len(caps) != 1 || caps[0] != tc.wantText {
				t.Fatalf("captions = %q, want [%q]", caps, tc.wantText)
			}
		})

		for mode, trFn := range map[string]func(string) string{
			"empty_transcript":      func(string) string { return "" },
			"mismatched_transcript": func(string) string { return "I sent your message to build-red." },
		} {
			t.Run(tc.name+"/"+mode+"_withholds_frames", func(t *testing.T) {
				vp := &verifiedSpeechProvider{
					Provider:   &fixedPlanProvider{plan: tc.plan},
					transcript: trFn,
				}
				sess, disp, ready := newDirectAnswersTestSession(t, vp, true)
				commitDirectTurn(t, sess, ready.Epoch, "utt_bad", "req_bad", tc.utter)

				msgs, frames := sess.DrainOutbound()
				if len(disp.SentDMs()) != 0 {
					t.Fatalf("dms = %d, want 0", len(disp.SentDMs()))
				}
				if len(vp.asked) != 1 {
					t.Fatalf("synth attempts = %d, want 1 (no retry)", len(vp.asked))
				}
				if len(playbackStarts(msgs)) != 0 || len(frames) != 0 {
					t.Fatalf("unverified audio leaked: starts=%d frames=%d", len(playbackStarts(msgs)), len(frames))
				}
				for _, m := range msgs {
					if _, ok := m.(SessionErrorMessage); ok {
						t.Fatalf("unexpected session.error: %+v", m)
					}
				}
				caps := assistantCaptions(msgs)
				if len(caps) != 2 || caps[0] != tc.wantText || caps[1] != AudioUnavailableText {
					t.Fatalf("captions = %q, want [%q %q]", caps, tc.wantText, AudioUnavailableText)
				}
				for _, m := range msgs {
					if c, ok := m.(CaptionUpdateMessage); ok && c.PlaybackID != "" {
						t.Fatalf("unverified caption must have empty PlaybackID: %+v", c)
					}
				}
				for _, va := range sess.VisibleAnswers() {
					if va.Text == AudioUnavailableText || va.PlaybackID != "" {
						t.Fatalf("AudioUnavailableText or playback ID leaked into VisibleAnswers: %+v", va)
					}
				}
				var sawFailed bool
				for _, ev := range sess.Timeline() {
					if ev.Kind == TimelineSpeechFailed && ev.Detail == "direct_speech_unverified" {
						sawFailed = true
					}
				}
				if !sawFailed {
					t.Fatalf("expected TimelineSpeechFailed(direct_speech_unverified), got %+v", sess.Timeline())
				}
			})
		}

		t.Run(tc.name+"/provider_without_transcript_synthesizer_fails_closed", func(t *testing.T) {
			raw := &fixedPlanProvider{plan: tc.plan}
			agents := []DirectoryAgent{
				{AgentID: "a-alpha", Project: "alpha", DisplayName: "reporter", Allowed: true},
				{AgentID: "a-beta", Project: "beta", DisplayName: "reporter", Allowed: true},
			}
			disp := NewSimDispatcher(agents)
			sess := NewSession(raw, disp, SessionConfig{
				SessionID:       "vs_direct_no_ts",
				FeedCorrelation: true,
				Directory:       agents,
			})
			ready, err := sess.HandleHello(context.Background(), SessionHelloMessage{
				V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb,
				Audio: DefaultAudioFormat(), Capabilities: []string{CapabilityDirectAnswers},
			})
			if err != nil {
				t.Fatalf("HandleHello: %v", err)
			}
			sess.DrainOutbound()
			commitDirectTurn(t, sess, ready.Epoch, "utt_nots", "req_nots", tc.utter)

			msgs, frames := sess.DrainOutbound()
			if len(playbackStarts(msgs)) != 0 || len(frames) != 0 {
				t.Fatalf("unchecked audio leaked: starts=%d frames=%d", len(playbackStarts(msgs)), len(frames))
			}
			caps := assistantCaptions(msgs)
			if len(caps) != 2 || caps[0] != tc.wantText || caps[1] != AudioUnavailableText {
				t.Fatalf("captions = %q, want [%q %q]", caps, tc.wantText, AudioUnavailableText)
			}
		})

		t.Run(tc.name+"/away_suppresses_audio_and_status", func(t *testing.T) {
			vp := &verifiedSpeechProvider{
				Provider:   &fixedPlanProvider{plan: tc.plan},
				transcript: func(string) string { return "" },
			}
			sess, _, ready := newDirectAnswersTestSession(t, vp, true)
			if err := sess.HandleInputStart(InputStartMessage{
				V: ProtocolVersion, Type: TypeInputStart, Epoch: ready.Epoch, UtteranceID: "utt_away",
				StreamID: 1, Trigger: TriggerPTT, Audio: DefaultAudioFormat(),
			}, "req_away", tc.utter); err != nil {
				t.Fatalf("HandleInputStart: %v", err)
			}
			if err := sess.HandleActivityUpdate(context.Background(), ActivityUpdateMessage{
				V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: ready.Epoch, Presence: PresenceAway,
			}); err != nil {
				t.Fatalf("HandleActivityUpdate: %v", err)
			}
			sess.DrainOutbound()
			if err := sess.HandleInputEnd(context.Background(), InputEndMessage{
				V: ProtocolVersion, Type: TypeInputEnd, Epoch: ready.Epoch, UtteranceID: "utt_away",
				StreamID: 1, Disposition: InputDispositionCommit, Reason: InputEndRelease,
			}); err != nil {
				t.Fatalf("HandleInputEnd: %v", err)
			}

			msgs, frames := sess.DrainOutbound()
			if len(vp.asked) != 0 || len(frames) != 0 || len(playbackStarts(msgs)) != 0 {
				t.Fatalf("away turn must not synthesize or play: asked=%d frames=%d", len(vp.asked), len(frames))
			}
			caps := assistantCaptions(msgs)
			if len(caps) != 1 || caps[0] != tc.wantText {
				t.Fatalf("away captions = %q, want [%q] with no AudioUnavailableText", caps, tc.wantText)
			}
		})
	}
}

// TestDirectOutcomeAnswer_PreservedWithoutExactOverVerification is an explicit
// regression control proving that ordinary DirectOutcomeAnswer speech (and
// cached/unverified audio) is NOT broken or over-verified by AC-2.
func TestDirectOutcomeAnswer_PreservedWithoutExactOverVerification(t *testing.T) {
	const (
		question   = "How much time is there between two and three thirty?"
		answerText = "An hour and a half."
	)

	t.Run("plain_provider_without_TranscriptSynthesizer_plays_once", func(t *testing.T) {
		raw := &fixedPlanProvider{plan: ProviderPlan{
			Direct: &DirectOutcome{Kind: DirectOutcomeAnswer, Text: answerText},
		}}
		disp := NewSimDispatcher(nil)
		sess := NewSession(raw, disp, SessionConfig{SessionID: "vs_direct_ans_plain"})
		ready, err := sess.HandleHello(context.Background(), SessionHelloMessage{
			V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb,
			Audio: DefaultAudioFormat(), Capabilities: []string{CapabilityDirectAnswers},
		})
		if err != nil {
			t.Fatalf("HandleHello: %v", err)
		}
		sess.DrainOutbound()
		commitDirectTurn(t, sess, ready.Epoch, "utt_ans_1", "req_ans_1", question)

		msgs, frames := sess.DrainOutbound()
		starts := playbackStarts(msgs)
		if len(starts) != 1 || starts[0].Kind != PlaybackKindReceipt || len(frames) == 0 {
			t.Fatalf("ordinary DirectOutcomeAnswer must still play once: starts=%+v frames=%d", starts, len(frames))
		}
		caps := assistantCaptions(msgs)
		if len(caps) != 1 || caps[0] != answerText {
			t.Fatalf("captions = %q, want [%q]", caps, answerText)
		}
	})

	t.Run("TranscriptSynthesizer_with_empty_or_paraphrased_transcript_still_plays", func(t *testing.T) {
		vp := &verifiedSpeechProvider{
			Provider: &fixedPlanProvider{plan: ProviderPlan{
				Direct: &DirectOutcome{Kind: DirectOutcomeAnswer, Text: answerText},
			}},
			transcript: func(string) string { return "The answer is 4." },
		}
		sess, _, ready := newDirectAnswersTestSession(t, vp, true)
		commitDirectTurn(t, sess, ready.Epoch, "utt_ans_2", "req_ans_2", question)

		msgs, frames := sess.DrainOutbound()
		starts := playbackStarts(msgs)
		if len(starts) != 1 || len(frames) == 0 {
			t.Fatalf("ordinary DirectOutcomeAnswer must not be over-verified: starts=%+v frames=%d", starts, len(frames))
		}
		// verify=false and debug capture off: SynthesizeSpeech is called directly.
		if len(vp.asked) != 0 {
			t.Fatalf("SynthesizeSpeechWithTranscript calls = %d, want 0 for ordinary DirectOutcomeAnswer", len(vp.asked))
		}
		caps := assistantCaptions(msgs)
		if len(caps) != 1 || caps[0] != answerText {
			t.Fatalf("captions = %q, want [%q]", caps, answerText)
		}
	})
}

// TestLocalDirectOutcome_ExactVerification_CatalogAndHelpControl verifies
// session_catalog.go:emitLocalDirectOutcomeLocked enforces exact transcript
// verification on refusal/unavailable/clarification lines while keeping
// ordinary DirectOutcomeAnswer help replies unblocked.
func TestLocalDirectOutcome_ExactVerification_CatalogAndHelpControl(t *testing.T) {
	disallowedMemoryPlan := ProviderPlan{
		ProposeMemoryCall: &memory.ProposeMemoryCall{
			ProviderToolCallID: "call_mem_1",
			Key:                "build",
			Value:              "build-red",
		},
	}
	const wantMemUnavailable = "I can’t save memories from here."

	for mode, trFn := range map[string]func(string) string{
		"empty_transcript":      func(string) string { return "" },
		"mismatched_transcript": func(string) string { return "Saved to your memory." },
	} {
		t.Run("unavailable_memory_propose/"+mode+"_withholds_frames", func(t *testing.T) {
			vp := &verifiedSpeechProvider{
				Provider:   &fixedPlanProvider{plan: disallowedMemoryPlan},
				transcript: trFn,
			}
			disp := NewSimDispatcher(nil)
			facts := &catalog.SessionFacts{
				Revision:                      1,
				MemoryEnabled:                 false,
				ProviderSupportsProposeMemory: false,
				ClientSupportsDirect:          true,
			}
			sess := NewSession(vp, disp, SessionConfig{
				SessionID:    "vs_cat_verify",
				CatalogFacts: facts,
			})
			ready, err := sess.HandleHello(context.Background(), SessionHelloMessage{
				V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb,
				Audio: DefaultAudioFormat(), Capabilities: []string{CapabilityDirectAnswers},
			})
			if err != nil {
				t.Fatalf("HandleHello: %v", err)
			}
			sess.DrainOutbound()
			commitDirectTurn(t, sess, ready.Epoch, "utt_mem", "req_mem", "Remember build means build-red")

			msgs, frames := sess.DrainOutbound()
			if len(disp.SentDMs()) != 0 {
				t.Fatalf("dms = %d, want 0", len(disp.SentDMs()))
			}
			if len(vp.asked) != 1 || vp.asked[0] != wantMemUnavailable {
				t.Fatalf("synth asked = %q, want [%q]", vp.asked, wantMemUnavailable)
			}
			if len(playbackStarts(msgs)) != 0 || len(frames) != 0 {
				t.Fatalf("unverified local refusal leaked audio: starts=%d frames=%d", len(playbackStarts(msgs)), len(frames))
			}
			caps := assistantCaptions(msgs)
			if len(caps) != 2 || caps[0] != wantMemUnavailable || caps[1] != AudioUnavailableText {
				t.Fatalf("captions = %q, want [%q %q]", caps, wantMemUnavailable, AudioUnavailableText)
			}
		})
	}

	t.Run("help_DirectOutcomeAnswer_preserved_without_TranscriptSynthesizer", func(t *testing.T) {
		raw := &fixedPlanProvider{plan: ProviderPlan{
			RequestHelpCall: &RequestHelpCall{ProviderToolCallID: "call_help_1"},
		}}
		disp := NewSimDispatcher(nil)
		sess := NewSession(raw, disp, SessionConfig{SessionID: "vs_cat_help_ctrl"})
		ready, err := sess.HandleHello(context.Background(), SessionHelloMessage{
			V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb,
			Audio: DefaultAudioFormat(), Capabilities: []string{CapabilityDirectAnswers},
		})
		if err != nil {
			t.Fatalf("HandleHello: %v", err)
		}
		sess.DrainOutbound()
		commitDirectTurn(t, sess, ready.Epoch, "utt_help", "req_help", "What can you do?")

		msgs, frames := sess.DrainOutbound()
		if len(playbackStarts(msgs)) != 1 || len(frames) == 0 {
			t.Fatalf("help DirectOutcomeAnswer must still play once: starts=%d frames=%d", len(playbackStarts(msgs)), len(frames))
		}
		for _, c := range assistantCaptions(msgs) {
			if c == AudioUnavailableText {
				t.Fatalf("unexpected AudioUnavailableText on ordinary help answer")
			}
		}
	})
}

// TestInboxConfirm_ExactVerification_ClarificationAndLimitation verifies
// session_inbox_confirm.go:emitInboxConfirmSpeechLocked enforces exact
// transcript verification on InboxConfirmPromptText, InboxUnverifiedRequestText,
// and InboxConfirmUnverifiableText while preserving pending confirmation state.
func TestInboxConfirm_ExactVerification_ClarificationAndLimitation(t *testing.T) {
	for mode, trFn := range map[string]func(string) string{
		"empty_transcript":      func(string) string { return "" },
		"mismatched_transcript": func(string) string { return "Reading your Scion Inbox now." },
	} {
		t.Run("confirm_prompt/"+mode+"_withholds_frames_and_keeps_pending", func(t *testing.T) {
			rig := newInboxConfirmRig(t, inboxPlan("fc_1", nil))
			rig.prov.synthTranscript = trFn

			msgs1, frames1 := rig.turn(t, "")
			if rig.rec.reads != 0 || len(rig.disp.SentDMs()) != 0 {
				t.Fatalf("turn 1 side effects: reads=%d dms=%d", rig.rec.reads, len(rig.disp.SentDMs()))
			}
			if len(rig.prov.synthAsked) != 1 || rig.prov.synthAsked[0] != InboxConfirmPromptText {
				t.Fatalf("synth asked = %q, want [%q]", rig.prov.synthAsked, InboxConfirmPromptText)
			}
			if len(playbackStarts(msgs1)) != 0 || len(frames1) != 0 {
				t.Fatalf("unverified inbox prompt leaked audio: starts=%d frames=%d", len(playbackStarts(msgs1)), len(frames1))
			}
			caps1 := assistantCaptions(msgs1)
			if len(caps1) != 2 || caps1[0] != InboxConfirmPromptText || caps1[1] != AudioUnavailableText {
				t.Fatalf("turn 1 captions = %q, want [%q %q]", caps1, InboxConfirmPromptText, AudioUnavailableText)
			}

			// Pending Inbox confirmation remains active so an explicit "Yes" still works.
			_, _ = rig.turn(t, "Yes")
			if rig.rec.reads != 1 || len(rig.disp.SentDMs()) != 0 {
				t.Fatalf("turn 2 after unverified prompt: reads=%d dms=%d, want 1/0", rig.rec.reads, len(rig.disp.SentDMs()))
			}
		})

		t.Run("unverified_request_limitation/"+mode+"_withholds_frames", func(t *testing.T) {
			rig := newInboxConfirmRigWithConfig(t, nil, inboxCatalogFacts(false), inboxPlan("fc_1", nil))
			rig.prov.synthTranscript = trFn

			msgs, frames := rig.turn(t, "")
			if rig.rec.reads != 0 || len(rig.disp.SentDMs()) != 0 {
				t.Fatalf("side effects: reads=%d dms=%d", rig.rec.reads, len(rig.disp.SentDMs()))
			}
			if len(rig.prov.synthAsked) != 1 || rig.prov.synthAsked[0] != InboxUnverifiedRequestText {
				t.Fatalf("synth asked = %q, want [%q]", rig.prov.synthAsked, InboxUnverifiedRequestText)
			}
			if len(playbackStarts(msgs)) != 0 || len(frames) != 0 {
				t.Fatalf("unverified inbox limitation leaked audio: starts=%d frames=%d", len(playbackStarts(msgs)), len(frames))
			}
			caps := assistantCaptions(msgs)
			if len(caps) != 2 || caps[0] != InboxUnverifiedRequestText || caps[1] != AudioUnavailableText {
				t.Fatalf("captions = %q, want [%q %q]", caps, InboxUnverifiedRequestText, AudioUnavailableText)
			}
			var sawFailed bool
			for _, ev := range rig.sess.Timeline() {
				if ev.Kind == TimelineSpeechFailed && strings.Contains(ev.Detail, "inbox_confirm_speech_unverified") {
					sawFailed = true
				}
			}
			if !sawFailed {
				t.Fatalf("expected TimelineSpeechFailed(inbox_confirm_speech_unverified), got %+v", rig.sess.Timeline())
			}
		})
	}
}

type emptyFramesSynthProvider struct {
	Provider
	asked []string
}

func (p *emptyFramesSynthProvider) SynthesizeSpeechWithTranscript(_ context.Context, _, text string, _ AudioFormat, _ int) ([][]byte, string, error) {
	p.asked = append(p.asked, text)
	return [][]byte{}, text, nil
}

// TestDirectOutcome_ExactVerification_GateDenialAndProviderFailure verifies
// that on eligible verifyExact direct clarification/limitation turns, both a
// playback-gate denial and an ordinary provider/transport or empty-frame
// synthesis failure preserve the canonical caption + one display-only
// AudioUnavailableText with zero frames, zero playback starts, zero
// session.error, zero sends, zero retries, and sanitized Handled diagnostics
// on provider errors, while budget exhaustion keeps finishBudgetSynthesisRefusalLocked.
func TestDirectOutcome_ExactVerification_GateDenialAndProviderFailure(t *testing.T) {
	candidates := []RecipientCandidate{
		{AgentID: "a-alpha", Project: "alpha", DisplayName: "reporter"},
		{AgentID: "a-beta", Project: "beta", DisplayName: "reporter"},
	}
	plan := ProviderPlan{
		Direct: &DirectOutcome{
			Kind:       DirectOutcomeClarification,
			Text:       "Which one?",
			Candidates: candidates,
		},
	}
	const wantCaption = "Which reporter did you mean: alpha or beta?"

	commitErr := func(t *testing.T, sess *Session, epoch uint64, uttID, reqID string) error {
		t.Helper()
		if err := sess.HandleInputStart(InputStartMessage{
			V: ProtocolVersion, Type: TypeInputStart, Epoch: epoch, UtteranceID: uttID,
			StreamID: 1, Trigger: TriggerPTT, Audio: DefaultAudioFormat(),
		}, reqID, "Ask the reporter"); err != nil {
			t.Fatalf("HandleInputStart: %v", err)
		}
		return sess.HandleInputEnd(context.Background(), InputEndMessage{
			V: ProtocolVersion, Type: TypeInputEnd, Epoch: epoch, UtteranceID: uttID,
			StreamID: 1, Disposition: InputDispositionCommit, Reason: InputEndRelease,
		})
	}

	assertCaptionAndStatus := func(t *testing.T, msgs []Message, frames []AudioFrame, wantTimeline string, sess *Session) {
		t.Helper()
		if len(playbackStarts(msgs)) != 0 || len(frames) != 0 {
			t.Fatalf("must release 0 playbacks and 0 frames, got starts=%d frames=%d", len(playbackStarts(msgs)), len(frames))
		}
		for _, m := range msgs {
			if _, ok := m.(SessionErrorMessage); ok {
				t.Fatalf("unexpected session.error: %+v", m)
			}
			if c, ok := m.(CaptionUpdateMessage); ok && c.PlaybackID != "" {
				t.Fatalf("caption must have empty PlaybackID: %+v", c)
			}
		}
		caps := assistantCaptions(msgs)
		if len(caps) != 2 || caps[0] != wantCaption || caps[1] != AudioUnavailableText {
			t.Fatalf("captions = %q, want [%q %q]", caps, wantCaption, AudioUnavailableText)
		}
		for _, va := range sess.VisibleAnswers() {
			if va.Text == AudioUnavailableText || va.PlaybackID != "" {
				t.Fatalf("AudioUnavailableText or PlaybackID leaked into VisibleAnswers: %+v", va)
			}
		}
		var saw bool
		for _, ev := range sess.Timeline() {
			if ev.Kind == TimelineSpeechFailed && ev.Detail == wantTimeline {
				saw = true
			}
		}
		if !saw {
			t.Fatalf("expected TimelineSpeechFailed(%s), got %+v", wantTimeline, sess.Timeline())
		}
	}

	t.Run("playback_gate_denied", func(t *testing.T) {
		vp := &verifiedSpeechProvider{Provider: &fixedPlanProvider{plan: plan}}
		sess, disp, ready := newDirectAnswersTestSession(t, vp, true)
		sess.SetPlaybackGate(func(context.Context) bool { return false })

		if err := commitErr(t, sess, ready.Epoch, "utt_gate", "req_gate"); err != nil {
			t.Fatalf("HandleInputEnd: %v, want nil", err)
		}
		if len(vp.asked) != 0 || len(disp.SentDMs()) != 0 {
			t.Fatalf("synth=%d dms=%d, want 0/0", len(vp.asked), len(disp.SentDMs()))
		}
		msgs, frames := sess.DrainOutbound()
		assertCaptionAndStatus(t, msgs, frames, "direct_playback_gate", sess)
	})

	t.Run("transport_failure_handled_no_session_error", func(t *testing.T) {
		cause := errors.New("offline failure")
		vp := &verifiedSpeechProvider{Provider: &fixedPlanProvider{plan: plan}, err: cause}
		sess, disp, ready := newDirectAnswersTestSession(t, vp, true)

		err := commitErr(t, sess, ready.Epoch, "utt_tx", "req_tx")
		var stageErr *ProviderStageError
		if !errors.As(err, &stageErr) || !stageErr.Handled || stageErr.Stage != ErrorStageSpeechSynthesis || !errors.Is(err, cause) {
			t.Fatalf("err = %v, want Handled ProviderStageError(speech_synthesis, offline failure)", err)
		}
		if len(vp.asked) != 1 || len(disp.SentDMs()) != 0 {
			t.Fatalf("synth=%d dms=%d, want 1/0 (no retry)", len(vp.asked), len(disp.SentDMs()))
		}
		msgs, frames := sess.DrainOutbound()
		assertCaptionAndStatus(t, msgs, frames, "direct_synthesis_failed", sess)
	})

	t.Run("empty_frames_handled_no_session_error", func(t *testing.T) {
		ep := &emptyFramesSynthProvider{Provider: &fixedPlanProvider{plan: plan}}
		agents := []DirectoryAgent{
			{AgentID: "a-alpha", Project: "alpha", DisplayName: "reporter", Allowed: true},
			{AgentID: "a-beta", Project: "beta", DisplayName: "reporter", Allowed: true},
		}
		disp := NewSimDispatcher(agents)
		sess := NewSession(ep, disp, SessionConfig{
			SessionID:       "vs_direct_empty_frames",
			FeedCorrelation: true,
			Directory:       agents,
		})
		ready, herr := sess.HandleHello(context.Background(), SessionHelloMessage{
			V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb,
			Audio: DefaultAudioFormat(), Capabilities: []string{CapabilityDirectAnswers},
		})
		if herr != nil {
			t.Fatalf("HandleHello: %v", herr)
		}
		sess.DrainOutbound()

		err := commitErr(t, sess, ready.Epoch, "utt_empty", "req_empty")
		var stageErr *ProviderStageError
		if !errors.As(err, &stageErr) || !stageErr.Handled || stageErr.Stage != ErrorStageSpeechSynthesis {
			t.Fatalf("err = %v, want Handled ProviderStageError(speech_synthesis)", err)
		}
		if len(ep.asked) != 1 || len(disp.SentDMs()) != 0 {
			t.Fatalf("synth=%d dms=%d, want 1/0 (no retry)", len(ep.asked), len(disp.SentDMs()))
		}
		msgs, frames := sess.DrainOutbound()
		assertCaptionAndStatus(t, msgs, frames, "direct_synthesis_failed", sess)
	})

	t.Run("budget_exhausted_preserved", func(t *testing.T) {
		vp := &verifiedSpeechProvider{Provider: &fixedPlanProvider{plan: plan}, err: ErrTurnBudgetExhausted}
		sess, disp, ready := newDirectAnswersTestSession(t, vp, true)

		err := commitErr(t, sess, ready.Epoch, "utt_budget", "req_budget")
		var stageErr *ProviderStageError
		if !errors.As(err, &stageErr) || !stageErr.Handled || !errors.Is(err, ErrTurnBudgetExhausted) {
			t.Fatalf("err = %v, want Handled ProviderStageError(ErrTurnBudgetExhausted)", err)
		}
		if len(disp.SentDMs()) != 0 {
			t.Fatalf("dms = %d, want 0", len(disp.SentDMs()))
		}
		msgs, frames := sess.DrainOutbound()
		if len(playbackStarts(msgs)) != 0 || len(frames) != 0 {
			t.Fatalf("starts=%d frames=%d, want 0/0", len(playbackStarts(msgs)), len(frames))
		}
		caps := assistantCaptions(msgs)
		if len(caps) != 3 || caps[0] != BudgetSpeechRefusedText || caps[1] != wantCaption || caps[2] != AudioUnavailableText {
			t.Fatalf("captions = %q, want [%q %q %q]", caps, BudgetSpeechRefusedText, wantCaption, AudioUnavailableText)
		}
	})
}

// TestDirectOutcome_ClarificationAnswered_PreservesPendingReplies verifies that
// when a provider answers a DirectOutcomeClarification question instead of
// reading it aloud, exact verification withholds all frames and leaves
// pre-existing queued pendingReplies completely unchanged (count, IDs, unread).
func TestDirectOutcome_ClarificationAnswered_PreservesPendingReplies(t *testing.T) {
	candidates := []RecipientCandidate{
		{AgentID: "a-alpha", Project: "alpha", DisplayName: "reporter"},
		{AgentID: "a-beta", Project: "beta", DisplayName: "reporter"},
	}
	plan := ProviderPlan{
		Direct: &DirectOutcome{
			Kind:       DirectOutcomeClarification,
			Text:       "Which one?",
			Candidates: candidates,
		},
	}
	const wantCaption = "Which reporter did you mean: alpha or beta?"

	vp := &verifiedSpeechProvider{
		Provider:   &fixedPlanProvider{plan: plan},
		transcript: func(string) string { return "Yes, alpha." },
	}
	sess, disp, ready := newDirectAnswersTestSession(t, vp, true)

	base := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	backlog := []IncomingReply{
		{
			MessageID:        "msg_pending_1",
			ReplyToMessageID: "req_prev_1",
			Sender:           "reporter",
			SenderAgentID:    "a-alpha",
			Project:          "alpha",
			ProjectID:        "proj_alpha",
			Summary:          "Alpha build is green.",
			CreatedAt:        base.Add(-2 * time.Minute),
		},
		{
			MessageID:        "msg_pending_2",
			ReplyToMessageID: "req_prev_2",
			Sender:           "reporter",
			SenderAgentID:    "a-beta",
			Project:          "beta",
			ProjectID:        "proj_beta",
			Summary:          "Beta deploy finished.",
			CreatedAt:        base.Add(-time.Minute),
		},
	}
	if err := sess.DeliverInitialBacklog(context.Background(), backlog); err != nil {
		t.Fatalf("DeliverInitialBacklog: %v", err)
	}
	sess.DrainOutbound()
	sess.DrainReplyAcks()

	wantIDs := []string{"msg_pending_1", "msg_pending_2"}
	if got := sess.PendingReplyIDs(); !slices.Equal(got, wantIDs) {
		t.Fatalf("setup PendingReplyIDs = %q, want %q", got, wantIDs)
	}

	commitDirectTurn(t, sess, ready.Epoch, "utt_clar_pending", "req_clar_pending", "Ask the reporter")

	msgs, frames := sess.DrainOutbound()
	if len(disp.SentDMs()) != 0 {
		t.Fatalf("dms = %d, want 0", len(disp.SentDMs()))
	}
	if len(vp.asked) != 1 || vp.asked[0] != wantCaption {
		t.Fatalf("synth asked = %q, want [%q] (no retry)", vp.asked, wantCaption)
	}
	if len(playbackStarts(msgs)) != 0 || len(frames) != 0 {
		t.Fatalf("unverified clarification audio leaked: starts=%d frames=%d", len(playbackStarts(msgs)), len(frames))
	}
	for _, m := range msgs {
		if _, ok := m.(SessionErrorMessage); ok {
			t.Fatalf("unexpected session.error: %+v", m)
		}
		if c, ok := m.(CaptionUpdateMessage); ok && c.PlaybackID != "" {
			t.Fatalf("unverified caption must have empty PlaybackID: %+v", c)
		}
	}
	caps := assistantCaptions(msgs)
	if len(caps) != 2 || caps[0] != wantCaption || caps[1] != AudioUnavailableText {
		t.Fatalf("captions = %q, want [%q %q]", caps, wantCaption, AudioUnavailableText)
	}

	if got := sess.PendingReplyIDs(); !slices.Equal(got, wantIDs) {
		t.Fatalf("PendingReplyIDs after failed clarification = %q, want unchanged %q", got, wantIDs)
	}
	for _, id := range wantIDs {
		rec, ok := sess.Reply(id)
		if !ok {
			t.Fatalf("pending reply %q missing after failed clarification", id)
		}
		if rec.Completed || rec.Dismissed || rec.PlaybackState != CardPlaybackPending {
			t.Fatalf("pending reply %q mutated: completed=%v dismissed=%v state=%q, want unread %q",
				id, rec.Completed, rec.Dismissed, rec.PlaybackState, CardPlaybackPending)
		}
	}
	if acks := sess.DrainReplyAcks(); len(acks) != 0 {
		t.Fatalf("unexpected reply acks after failed clarification: %+v", acks)
	}
}
