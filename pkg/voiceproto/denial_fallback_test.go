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
	"testing"
)

func TestNonAcceptedReceiptFallback_SuppressedShowsDistinctCanonicalCaptions(t *testing.T) {
	cases := []struct {
		name         string
		outcome      ToolOutcome
		candidates   []RecipientCandidate
		reason       InvariantReason
		wantCaption  string
		wantKind     PlaybackKind
		wantDispatch TurnDispatchOutcome
	}{
		{
			name:         "denied",
			outcome:      ToolOutcomeDenied,
			reason:       InvariantReasonDeniedNonCanonical,
			wantCaption:  "I didn't send that.",
			wantKind:     PlaybackKindReceipt,
			wantDispatch: TurnDispatchDenied,
		},
		{
			name:    "ambiguous",
			outcome: ToolOutcomeAmbiguous,
			candidates: []RecipientCandidate{
				{AgentID: "build-red", Project: "red"},
				{AgentID: "build-blue", Project: "blue"},
			},
			reason:       InvariantReasonAmbiguousNonCanonical,
			wantCaption:  "Which agent or project did you mean?",
			wantKind:     PlaybackKindClarification,
			wantDispatch: TurnDispatchClarify,
		},
		{
			name:    "ambiguous_same_name_different_projects",
			outcome: ToolOutcomeAmbiguous,
			candidates: []RecipientCandidate{
				{AgentID: "reporter", DisplayName: "Reporter", Project: "alpha"},
				{AgentID: "reporter", DisplayName: "Reporter", Project: "beta"},
			},
			reason:       InvariantReasonAmbiguousNonCanonical,
			wantCaption:  "Which agent or project did you mean?",
			wantKind:     PlaybackKindClarification,
			wantDispatch: TurnDispatchClarify,
		},
		{
			name:         "unknown",
			outcome:      ToolOutcomeUnknown,
			reason:       InvariantReasonUnknownNonCanonical,
			wantCaption:  "Delivery status is unconfirmed.",
			wantKind:     PlaybackKindReceipt,
			wantDispatch: TurnDispatchError,
		},
		{
			name:         "denied_legacy_non_canonical_reason",
			outcome:      ToolOutcomeDenied,
			reason:       InvariantReasonNonCanonicalText,
			wantCaption:  "I didn't send that.",
			wantKind:     PlaybackKindReceipt,
			wantDispatch: TurnDispatchDenied,
		},
	}

	seenCaptions := map[ToolOutcome]string{}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			invErr := &ReceiptInvariantError{Reason: tc.reason}
			h := newReceiptFallbackHarness(t, tc.outcome, spokenOK, invErr)
			if tc.outcome == ToolOutcomeAmbiguous {
				cands := tc.candidates
				h.disp.dispatchFn = func(_ context.Context, req DispatchRequest) (DispatchReceipt, error) {
					return DispatchReceipt{
						RequestID:  req.RequestID,
						Outcome:    ToolOutcomeAmbiguous,
						Reason:     "multiple matches",
						Candidates: cands,
					}, nil
				}
			}

			var diagEvents []TurnDiagEvent
			h.sess.SetOnTurnDiag(func(ev TurnDiagEvent) {
				diagEvents = append(diagEvents, ev)
			})

			err := h.turn(t, "u1", 1, "req_fb")

			var stageErr *ProviderStageError
			if !errors.As(err, &stageErr) || !stageErr.Handled || stageErr.Stage != ErrorStageSpeechSynthesis {
				t.Fatalf("err = %v, want Handled ProviderStageError at speech_synthesis", err)
			}
			var gotInv *ReceiptInvariantError
			if !errors.As(err, &gotInv) || gotInv.Reason != tc.reason {
				t.Fatalf("err = %v, want ReceiptInvariantError reason=%q", err, tc.reason)
			}
			if !errors.Is(err, ErrReceiptInvariantSuppressed) {
				t.Fatalf("err = %v, must unwrap to ErrReceiptInvariantSuppressed", err)
			}

			var (
				errCount     int
				cueCount     int
				playbacks    int
				captions     []CaptionUpdateMessage
				status       int
				acceptedText bool
			)
			for _, m := range h.sess.OutboundMessages() {
				switch msg := m.(type) {
				case SessionErrorMessage:
					errCount++
				case PlaybackStartMessage:
					switch msg.Kind {
					case PlaybackKindCue:
						cueCount++
					default:
						playbacks++
					}
				case CaptionUpdateMessage:
					switch msg.Text {
					case ReceiptFallbackCaption:
						acceptedText = true
					case AudioUnavailableText:
						status++
					default:
						captions = append(captions, msg)
					}
				}
			}
			if errCount != 0 {
				t.Fatalf("session.error count = %d, want 0 (must not emit recoverable error warning)", errCount)
			}
			if cueCount != 0 {
				t.Fatalf("cue count = %d, want 0", cueCount)
			}
			if acceptedText {
				t.Fatalf("non-accepted outcome %s emitted accepted fallback text", tc.outcome)
			}
			if playbacks != 0 || len(h.sess.OutboundFrames()) != 0 {
				t.Fatalf("playbacks=%d frames=%d, want no audio for %s", playbacks, len(h.sess.OutboundFrames()), tc.outcome)
			}
			if len(captions) != 1 || captions[0].Text != tc.wantCaption || captions[0].PlaybackID != "" {
				t.Fatalf("captions = %+v, want exactly one %q with no playback ID", captions, tc.wantCaption)
			}
			if status != 1 {
				t.Fatalf("Audio unavailable status count = %d, want 1", status)
			}
			caption := captions[0]
			lower := strings.ToLower(caption.Text)
			if strings.Contains(lower, "i sent") || strings.Contains(lower, "message sent") {
				t.Fatalf("non-accepted caption %q must not imply a send", caption.Text)
			}

			// Verify turn_diag preserved dispatch outcome and completion stage.
			var sawDispatch, sawComplete bool
			for _, ev := range diagEvents {
				if ev.Stage == TurnDiagStageDispatch && ev.DispatchOutcome == tc.wantDispatch {
					sawDispatch = true
				}
				if ev.Stage == TurnDiagStageComplete {
					sawComplete = true
				}
			}
			if !sawDispatch || !sawComplete {
				t.Fatalf("turn_diag missing expected stages: dispatch=%v complete=%v events=%+v", sawDispatch, sawComplete, diagEvents)
			}

			if tc.name == string(tc.outcome) {
				seenCaptions[tc.outcome] = caption.Text
			}
		})
	}

	// Denied, ambiguous, and unknown must all have distinct canonical captions.
	outcomes := []ToolOutcome{ToolOutcomeDenied, ToolOutcomeAmbiguous, ToolOutcomeUnknown}
	for i := 0; i < len(outcomes); i++ {
		for j := i + 1; j < len(outcomes); j++ {
			a, b := outcomes[i], outcomes[j]
			if seenCaptions[a] == seenCaptions[b] {
				t.Fatalf("outcomes %s and %s share identical caption %q", a, b, seenCaptions[a])
			}
		}
	}
}

func TestNonAcceptedReceiptFallback_CaptionsAreDistinctAndAcceptedHasNone(t *testing.T) {
	seen := map[string]ToolOutcome{}
	for _, outcome := range []ToolOutcome{ToolOutcomeDenied, ToolOutcomeAmbiguous, ToolOutcomeUnknown} {
		text, ok := nonAcceptedReceiptFallback(outcome)
		if !ok || text == "" {
			t.Fatalf("nonAcceptedReceiptFallback(%s) = (%q, %v)", outcome, text, ok)
		}
		if prev, dup := seen[text]; dup {
			t.Fatalf("outcomes %s and %s share caption %q", prev, outcome, text)
		}
		seen[text] = outcome
	}
	if text, ok := nonAcceptedReceiptFallback(ToolOutcomeAccepted); ok || text != "" {
		t.Fatalf("accepted must not use the non-accepted fallback, got (%q, %v)", text, ok)
	}
}

func TestNonAcceptedReceiptFallback_AwayShowsCaptionWithoutStatus(t *testing.T) {
	invErr := &ReceiptInvariantError{Reason: InvariantReasonDeniedNonCanonical}
	h := newReceiptFallbackHarness(t, ToolOutcomeDenied, func(h *receiptFallbackHarness) receiptFn {
		return func(ctx context.Context, _ string, _ ToolResultMessage) (SpokenResponse, error) {
			_ = h.sess.HandleActivityUpdate(ctx, ActivityUpdateMessage{
				V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: h.epoch, Presence: PresenceAway,
			})
			return SpokenResponse{Text: "Not allowed.", FrameCount: 2}, nil
		}
	}, invErr)
	err := h.turn(t, "u1", 1, "req_fb")
	var stageErr *ProviderStageError
	if err != nil && (!errors.As(err, &stageErr) || !stageErr.Handled) {
		t.Fatalf("err = %v, want nil or handled", err)
	}
	c := countFallback(h.sess.OutboundMessages())
	if c.unavailable != 0 || c.receipts != 0 || c.cues != 0 || c.errors != 0 {
		t.Fatalf("counts = %+v, want deliberate silence with no status", c)
	}
}
