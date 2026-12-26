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

func TestNonAcceptedReceiptFallback_SuppressedPlaysDistinctCanonicalLines(t *testing.T) {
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
	seenFirstFrames := map[ToolOutcome]string{}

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
				pbStart      *PlaybackStartMessage
				caption      *CaptionUpdateMessage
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
					case tc.wantKind:
						cp := msg
						pbStart = &cp
					}
				case CaptionUpdateMessage:
					if msg.Text == ReceiptFallbackSpokenText || msg.Text == ReceiptFallbackCaption {
						acceptedText = true
					}
					cp := msg
					caption = &cp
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
			if pbStart == nil {
				t.Fatalf("missing playback.start with kind %q", tc.wantKind)
			}
			if caption == nil || caption.Text != tc.wantCaption || caption.PlaybackID != pbStart.PlaybackID {
				t.Fatalf("caption = %+v, want text=%q bound to playback %q", caption, tc.wantCaption, pbStart.PlaybackID)
			}
			lower := strings.ToLower(caption.Text)
			if strings.Contains(lower, "i sent") || strings.Contains(lower, "message sent") {
				t.Fatalf("non-accepted caption %q must not imply a send", caption.Text)
			}

			var frames [][]byte
			for _, f := range h.sess.OutboundFrames() {
				if f.StreamID == pbStart.StreamID {
					frames = append(frames, f.Payload)
				}
			}
			if len(frames) == 0 {
				t.Fatalf("expected non-empty fallback PCM frames for %s", tc.outcome)
			}
			acceptedFrames := receiptFallbackFrames(DefaultAudioFormat())
			if len(acceptedFrames) > 0 && string(frames[0]) == string(acceptedFrames[0]) {
				t.Fatalf("%s played accepted fallback audio", tc.outcome)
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
				seenFirstFrames[tc.outcome] = string(frames[0])
			}
		})
	}

	// Denied, ambiguous, and unknown must all have distinct canonical lines and audio.
	outcomes := []ToolOutcome{ToolOutcomeDenied, ToolOutcomeAmbiguous, ToolOutcomeUnknown}
	for i := 0; i < len(outcomes); i++ {
		for j := i + 1; j < len(outcomes); j++ {
			a, b := outcomes[i], outcomes[j]
			if seenCaptions[a] == seenCaptions[b] {
				t.Fatalf("outcomes %s and %s share identical caption %q", a, b, seenCaptions[a])
			}
			if seenFirstFrames[a] == seenFirstFrames[b] {
				t.Fatalf("outcomes %s and %s share identical audio", a, b)
			}
		}
	}
}

func TestNonAcceptedReceiptFallback_AssetsAreIntelligibleAndResample(t *testing.T) {
	format := DefaultAudioFormat()
	for _, outcome := range []ToolOutcome{ToolOutcomeDenied, ToolOutcomeAmbiguous, ToolOutcomeUnknown} {
		t.Run(string(outcome), func(t *testing.T) {
			text, frames, ok := nonAcceptedReceiptFallback(outcome, format)
			if !ok || text == "" || len(frames) == 0 {
				t.Fatalf("nonAcceptedReceiptFallback(%s) = (%q, %d frames, %v)", outcome, text, len(frames), ok)
			}
			ms := len(frames) * format.FrameDurationMs
			if ms < 700 || ms > 3500 {
				t.Fatalf("duration %d ms outside speech-like range", ms)
			}
			var nonzero bool
			for _, f := range frames {
				if len(f) != format.BytesPerFrame() {
					t.Fatalf("frame len %d, want %d", len(f), format.BytesPerFrame())
				}
				for _, b := range f {
					if b != 0 {
						nonzero = true
					}
				}
			}
			if !nonzero {
				t.Fatal("asset is silent")
			}
			for _, rate := range []int{16000, 48000} {
				alt := AudioFormat{Encoding: AudioEncodingPCM16, SampleRateHz: rate, Channels: 1, FrameDurationMs: 20}
				_, altFrames, ok := nonAcceptedReceiptFallback(outcome, alt)
				if !ok || len(altFrames) == 0 {
					t.Fatalf("rate %d: empty resampled frames", rate)
				}
				for _, fr := range altFrames {
					if len(fr) != alt.BytesPerFrame() {
						t.Fatalf("rate %d: frame len %d, want %d", rate, len(fr), alt.BytesPerFrame())
					}
				}
			}
		})
	}
}

func TestNonAcceptedReceiptFallback_TextOnlyWhenAudioUnavailable(t *testing.T) {
	invErr := &ReceiptInvariantError{Reason: InvariantReasonDeniedNonCanonical}
	h := newReceiptFallbackHarness(t, ToolOutcomeDenied, spokenOK, invErr)
	// Switch to an audio format that cannot carry the mono PCM16 asset so
	// finishNonAcceptedReceiptFallbackLocked takes the text-only caption path.
	h.sess.mu.Lock()
	h.sess.audioFormat.Channels = 2
	h.sess.mu.Unlock()
	err := h.turn(t, "u1", 1, "req_fb")
	var stageErr *ProviderStageError
	if !errors.As(err, &stageErr) || !stageErr.Handled || !errors.Is(err, ErrReceiptInvariantSuppressed) {
		t.Fatalf("err = %v, want Handled ErrReceiptInvariantSuppressed", err)
	}
	var sawCaption bool
	for _, m := range h.sess.OutboundMessages() {
		switch msg := m.(type) {
		case SessionErrorMessage:
			t.Fatalf("unexpected session.error %+v", msg)
		case PlaybackStartMessage:
			t.Fatalf("unexpected playback when audio format cannot carry asset: %+v", msg)
		case CaptionUpdateMessage:
			if msg.Text == "I didn't send that." {
				sawCaption = true
			}
		}
	}
	if !sawCaption {
		t.Fatal("expected text-only canonical denial caption when audio cannot be emitted")
	}
}
