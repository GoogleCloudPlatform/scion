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
	"testing"
)

func suppressedHarness(t *testing.T) *receiptFallbackHarness {
	t.Helper()
	return newReceiptFallbackHarness(t, ToolOutcomeAccepted, spokenOK, fmt.Errorf("%w: invariant_suppressed", ErrSpeechUnavailable))
}

// receiptPlaybackFrames counts non-cue playback frames the session emitted.
func receiptPlaybackFrames(h *receiptFallbackHarness) int {
	n := 0
	for _, f := range h.sess.OutboundFrames() {
		if f.Flags&FrameFlagCue == 0 && f.Kind == FrameKindPlayback {
			n++
		}
	}
	return n
}

// A suppressed or failed accepted confirmation is never replaced by other
// speech: the truthful accepted caption and the display-only status appear
// once, with no playback, no frames, no cue and no resend.
func TestReceiptFallback_AcceptedSuppressedShowsCaptionAndStatusOnly(t *testing.T) {
	h := suppressedHarness(t)
	_ = h.turn(t, "u1", 1, "req_fb")
	msgs := h.sess.OutboundMessages()

	c := countFallback(msgs)
	if c.receipts != 0 || c.cues != 0 || c.fallbackCaptions != 1 || c.unavailable != 1 || c.errors != 0 {
		t.Fatalf("counts = %+v, want 0 receipts, 0 cues, 1 caption, 1 status", c)
	}
	if n := receiptPlaybackFrames(h); n != 0 {
		t.Fatalf("playback frames = %d, want 0 (no bundled or substitute speech)", n)
	}
	for _, m := range msgs {
		if cm, ok := m.(CaptionUpdateMessage); ok && (cm.Text == ReceiptFallbackCaption || cm.Text == AudioUnavailableText) && cm.PlaybackID != "" {
			t.Fatalf("caption %q must not be bound to a playback", cm.Text)
		}
	}
	if h.disp.calls != 1 || h.planCalls != 1 || h.receiptCalls != 1 {
		t.Fatalf("dispatch/plan/receipt calls = %d/%d/%d, want 1/1/1", h.disp.calls, h.planCalls, h.receiptCalls)
	}
	if h.synthCalls != 1 {
		t.Fatalf("synth calls = %d, want 1 (the failed provider attempt only)", h.synthCalls)
	}
}

func TestReceiptFallback_RabbitSequenceOneCaptionThenOneStory(t *testing.T) {
	h := suppressedHarness(t)
	_ = h.turn(t, "u1", 1, "req_fb")
	if err := h.sess.DeliverDelayedReply(context.Background(), IncomingReply{
		MessageID: "reply_1", Sender: "build-red", Project: "red", Summary: "Done.", FrameCount: 4,
	}); err != nil {
		t.Fatalf("DeliverDelayedReply: %v", err)
	}
	c := countFallback(h.sess.OutboundMessages())
	// The queued reply plays as its own story behind its normal single arrival cue.
	if c.fallbackCaptions != 1 || c.unavailable != 1 || c.receipts != 0 || c.replies != 1 || c.cues != 1 || c.errors != 0 {
		t.Fatalf("counts = %+v, want 1 caption, 1 status, 1 story, 1 arrival cue", c)
	}
	if h.disp.calls != 1 || h.planCalls != 1 || h.receiptCalls != 1 {
		t.Fatalf("dispatch/plan/receipt = %d/%d/%d, want 1/1/1 (no resend)", h.disp.calls, h.planCalls, h.receiptCalls)
	}
}

func TestReceiptFallback_NonAcceptedNeverSaysAccepted(t *testing.T) {
	transport := errors.New("provider down")
	for _, outcome := range []ToolOutcome{ToolOutcomeDenied, ToolOutcomeUnknown, ToolOutcomeAmbiguous} {
		for name, mk := range map[string]func(*receiptFallbackHarness) receiptFn{
			"unexpected_tool": failReceipt(ErrUnexpectedToolCall),
			"empty": func(*receiptFallbackHarness) receiptFn {
				return func(context.Context, string, ToolResultMessage) (SpokenResponse, error) { return SpokenResponse{}, nil }
			},
			"speech_unavailable": spokenOK,
			"transport":          failReceipt(transport),
		} {
			t.Run(string(outcome)+"/"+name, func(t *testing.T) {
				var synthErr error
				if name == "speech_unavailable" {
					synthErr = ErrSpeechUnavailable
				}
				h := newReceiptFallbackHarness(t, outcome, mk, synthErr)
				_ = h.turn(t, "u1", 1, "req_fb")
				for _, m := range h.sess.OutboundMessages() {
					if cm, ok := m.(CaptionUpdateMessage); ok && cm.Text == ReceiptFallbackCaption {
						t.Fatalf("%s/%s showed accepted caption %q", outcome, name, cm.Text)
					}
				}
				if n := receiptPlaybackFrames(h); n != 0 {
					t.Fatalf("%s/%s emitted %d playback frames, want 0", outcome, name, n)
				}
			})
		}
	}
}
