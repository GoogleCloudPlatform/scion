// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
package voiceproto

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/spoken"
)

const (
	sayTellScout = "Tell Scout in Atlas the build passed"
	wantReadback = "To Scout in Atlas. Message — the build passed. " + SpokenInstructionsText
)

func requestAndReadback(t *testing.T, h *spokenHarness) {
	t.Helper()
	h.say(spokenSendPlan(sayTellScout, true, "scout", "atlas", "the build passed"))
	if h.sent() != 0 {
		t.Fatalf("dispatched before confirmation: %d", h.sent())
	}
	if !h.sess.SpokenPending() {
		t.Fatal("no pending request after a verified request")
	}
	if got := h.playOut(); got != wantReadback {
		t.Fatalf("readback = %q, want %q", got, wantReadback)
	}
	if h.sent() != 0 {
		t.Fatalf("dispatched during readback: %d", h.sent())
	}
}

func TestSpokenConfirm_On_ConfirmPhrasesSendOnce(t *testing.T) {
	for _, phrase := range []string{"send it", "Confirm send."} {
		t.Run(phrase, func(t *testing.T) {
			h := newSpokenHarness(t, true, spoken.ModeOn)
			requestAndReadback(t, h)
			h.afterEchoGuard()
			h.say(spokenEvidencePlan(phrase, true))
			if h.sent() != 1 {
				t.Fatalf("dispatches = %d, want 1", h.sent())
			}
			dm := h.disp.SentDMs()[0]
			if dm.Body != "the build passed" {
				t.Fatalf("body = %q", dm.Body)
			}
			if got := h.lastCaption(); !strings.HasPrefix(got, "Sent to Scout in Atlas") {
				t.Fatalf("receipt = %q", got)
			}
			if h.sess.SpokenPending() {
				t.Fatal("pending must be consumed")
			}
			// A duplicate confirmation sends nothing more.
			h.say(spokenEvidencePlan(phrase, true))
			if h.sent() != 1 {
				t.Fatalf("duplicate confirmation dispatched: %d", h.sent())
			}
		})
	}
}

func TestSpokenConfirm_On_CancelAndStopSendNothing(t *testing.T) {
	for _, word := range []string{"cancel", "Stop."} {
		t.Run(word, func(t *testing.T) {
			h := newSpokenHarness(t, true, spoken.ModeOn)
			requestAndReadback(t, h)
			h.afterEchoGuard()
			h.say(spokenEvidencePlan(word, true))
			if h.sent() != 0 {
				t.Fatalf("dispatches = %d", h.sent())
			}
			if got := h.lastCaption(); got != SpokenCancelledText {
				t.Fatalf("caption = %q", got)
			}
			// A stale confirmation after cancellation never revives authority.
			h.say(spokenEvidencePlan("send it", true))
			if h.sent() != 0 || h.sess.SpokenPending() {
				t.Fatalf("stale confirmation: sent=%d pending=%v", h.sent(), h.sess.SpokenPending())
			}
		})
	}
}

func TestSpokenConfirm_On_NonConfirmingAnswersNeverSend(t *testing.T) {
	answers := []string{
		"yes", "yeah send it", "send it but change the date", `"send it"`,
		"he said send it", "don't send it", "send it?", "send it please", "ok",
	}
	for _, a := range answers {
		t.Run(a, func(t *testing.T) {
			h := newSpokenHarness(t, true, spoken.ModeOn)
			requestAndReadback(t, h)
			h.afterEchoGuard()
			h.say(spokenEvidencePlan(a, true))
			if h.sent() != 0 {
				t.Fatalf("answer %q dispatched %d", a, h.sent())
			}
			if h.sess.SpokenPending() {
				t.Fatal("any evaluated answer consumes the pending request")
			}
			h.say(spokenEvidencePlan("send it", true))
			if h.sent() != 0 {
				t.Fatalf("stale confirmation revived %q: %d", a, h.sent())
			}
		})
	}
}

func TestSpokenConfirm_On_UnverifiedOrUnqualifiedEvidenceNeverSends(t *testing.T) {
	cases := map[string]func(h *spokenHarness){
		"no final evidence": func(h *spokenHarness) {
			h.afterEchoGuard()
			h.say(spokenEvidencePlan("send it", false))
		},
		"unavailable evidence": func(h *spokenHarness) {
			h.afterEchoGuard()
			h.say(func() ProviderPlan {
				return ProviderPlan{Evidence: &InputEvidence{Unavailable: true, Source: "scripted"}}
			})
		},
		"model-only proposal without evidence": func(h *spokenHarness) {
			h.afterEchoGuard()
			h.say(func() ProviderPlan {
				return ProviderPlan{ToolCall: &ProviderToolCall{TargetHint: "scout", ProjectHint: "atlas", Body: "the build passed"}}
			})
		},
		"overlaps the echo tail": func(h *spokenHarness) {
			// Capture starts right after playback completes, inside the echo guard.
			h.say(spokenEvidencePlan("send it", true))
		},
		"assistant echo of the instructions": func(h *spokenHarness) {
			h.afterEchoGuard()
			h.say(spokenEvidencePlan("Say send it or confirm send to send, or cancel or stop to cancel.", true))
		},
	}
	for name, run := range cases {
		t.Run(name, func(t *testing.T) {
			h := newSpokenHarness(t, true, spoken.ModeOn)
			requestAndReadback(t, h)
			run(h)
			if h.sent() != 0 {
				t.Fatalf("dispatches = %d", h.sent())
			}
			if h.sess.SpokenPending() {
				t.Fatal("pending must be invalidated")
			}
		})
	}
}

func TestSpokenConfirm_On_PrematureAnswerDuringPlaybackNeverSends(t *testing.T) {
	h := newSpokenHarness(t, true, spoken.ModeOn)
	h.say(spokenSendPlan(sayTellScout, true, "scout", "atlas", "the build passed"))
	// Playback has been emitted but not acknowledged: the user's answer is a
	// barge-in that interrupts the readback and invalidates the request.
	h.say(spokenEvidencePlan("send it", true))
	if h.sent() != 0 || h.sess.SpokenPending() {
		t.Fatalf("premature answer: sent=%d pending=%v", h.sent(), h.sess.SpokenPending())
	}
}

func TestSpokenConfirm_On_InterruptedOrPartialPlaybackNeverOpensWindow(t *testing.T) {
	h := newSpokenHarness(t, true, spoken.ModeOn)
	h.say(spokenSendPlan(sayTellScout, true, "scout", "atlas", "the build passed"))
	msgs := h.sess.OutboundMessages()
	var start PlaybackStartMessage
	for _, m := range msgs {
		if s, ok := m.(PlaybackStartMessage); ok {
			start = s
		}
	}
	h.sess.DrainOutbound()
	// Only the first frame is acknowledged, then the client reports an interruption.
	h.clk.Advance(30 * time.Millisecond)
	_ = h.sess.HandlePlaybackAck(context.Background(), PlaybackAckMessage{V: ProtocolVersion, Type: TypePlaybackAck, Epoch: h.epoch,
		PlaybackID: start.PlaybackID, Generation: start.Generation, Seq: 0, Status: PlaybackAckProgress})
	_ = h.sess.HandlePlaybackAck(context.Background(), PlaybackAckMessage{V: ProtocolVersion, Type: TypePlaybackAck, Epoch: h.epoch,
		PlaybackID: start.PlaybackID, Generation: start.Generation, Seq: 0, Status: PlaybackAckInterrupted})
	h.afterEchoGuard()
	h.say(spokenEvidencePlan("send it", true))
	if h.sent() != 0 || h.sess.SpokenPending() {
		t.Fatalf("interrupted readback: sent=%d pending=%v", h.sent(), h.sess.SpokenPending())
	}
	if c := h.sess.SpokenCounters(); c.WindowsOpened != 0 {
		t.Fatalf("windows opened = %d", c.WindowsOpened)
	}
}

func TestSpokenConfirm_On_PrematureCompletionAckKeepsFenceClosed(t *testing.T) {
	h := newSpokenHarness(t, true, spoken.ModeOn)
	h.say(spokenSendPlan(sayTellScout, true, "scout", "atlas", "the build passed"))
	var start PlaybackStartMessage
	for _, m := range h.sess.OutboundMessages() {
		if s, ok := m.(PlaybackStartMessage); ok {
			start = s
		}
	}
	h.sess.DrainOutbound()
	// A bare completion with no elapsed time claims 80ms of audio played instantly.
	err := h.sess.HandlePlaybackAck(context.Background(), PlaybackAckMessage{V: ProtocolVersion, Type: TypePlaybackAck, Epoch: h.epoch,
		PlaybackID: start.PlaybackID, Generation: start.Generation, Seq: int64(start.TotalFrames - 1), Status: PlaybackAckCompleted})
	_ = err
	h.afterEchoGuard()
	h.say(spokenEvidencePlan("send it", true))
	if h.sent() != 0 {
		t.Fatalf("bare completion opened the window: sent=%d", h.sent())
	}
}

func TestSpokenConfirm_On_ExpiryAndDisconnectInvalidate(t *testing.T) {
	t.Run("expiry", func(t *testing.T) {
		h := newSpokenHarness(t, true, spoken.ModeOn)
		requestAndReadback(t, h)
		h.clk.Advance(DefaultDraftTTL + time.Second)
		h.say(spokenEvidencePlan("send it", true))
		if h.sent() != 0 {
			t.Fatalf("expired request dispatched %d", h.sent())
		}
	})
	t.Run("disconnect", func(t *testing.T) {
		h := newSpokenHarness(t, true, spoken.ModeOn)
		requestAndReadback(t, h)
		h.sess.mu.Lock()
		h.sess.clearActiveDraftsOnReconnectLocked()
		h.sess.mu.Unlock()
		h.afterEchoGuard()
		h.say(spokenEvidencePlan("send it", true))
		if h.sent() != 0 || h.sess.SpokenPending() {
			t.Fatalf("restored approval across reconnect: sent=%d", h.sent())
		}
	})
}

func TestSpokenConfirm_On_CorrectionRequiresFreshReadbackAndConfirmation(t *testing.T) {
	h := newSpokenHarness(t, true, spoken.ModeOn)
	requestAndReadback(t, h)
	h.afterEchoGuard()
	// The correction is a fresh complete request: it supersedes, never sends.
	h.say(spokenSendPlan("Tell Scout in Atlas the build failed", true, "scout", "atlas", "the build failed"))
	if h.sent() != 0 {
		t.Fatalf("correction dispatched %d", h.sent())
	}
	if got := h.playOut(); got != "To Scout in Atlas. Message — the build failed. "+SpokenInstructionsText {
		t.Fatalf("correction readback = %q", got)
	}
	h.afterEchoGuard()
	h.say(spokenEvidencePlan("send it", true))
	if h.sent() != 1 {
		t.Fatalf("dispatches = %d", h.sent())
	}
	if body := h.disp.SentDMs()[0].Body; body != "the build failed" {
		t.Fatalf("sent body = %q, want the corrected message only", body)
	}
}

func TestSpokenConfirm_On_ConfirmationPhraseAloneNeverStartsARequest(t *testing.T) {
	h := newSpokenHarness(t, true, spoken.ModeOn)
	h.say(spokenSendPlan("send it", true, "scout", "atlas", "the build passed"))
	if h.sent() != 0 || h.sess.SpokenPending() {
		t.Fatalf("confirmation phrase started a request: sent=%d", h.sent())
	}
	if got := h.lastCaption(); got != SpokenNothingPendingText {
		t.Fatalf("caption = %q", got)
	}
}

func TestSpokenConfirm_ObsoleteDraftFramesRejected(t *testing.T) {
	h := newSpokenHarness(t, true, spoken.ModeOn)
	requestAndReadback(t, h)
	for _, act := range []DraftActionKind{DraftActionSend, DraftActionEdit, DraftActionCompose, DraftActionCancel} {
		err := h.sess.HandleDraftAction(context.Background(), DraftActionMessage{
			V: ProtocolVersion, Type: TypeDraftAction, Epoch: h.epoch, Action: act, DraftID: "drf_x", ActionID: "act_1",
			Revision: 1, Token: "tok", Body: "hi",
		})
		if err == nil {
			t.Fatalf("draft action %q was accepted", act)
		}
	}
	if h.sent() != 0 {
		t.Fatalf("dispatches = %d", h.sent())
	}
}
