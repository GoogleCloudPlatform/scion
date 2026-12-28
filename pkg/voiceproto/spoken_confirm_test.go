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
	"errors"
	"fmt"
	"strings"
	"sync"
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

func TestSpokenConfirm_Off_VerifiedSingleTurnSendsOnceWithoutSecondPrompt(t *testing.T) {
	h := newSpokenHarness(t, true, spoken.ModeOff)
	h.say(spokenSendPlan(sayTellScout, true, "scout", "atlas", "the build passed"))
	if h.sent() != 1 {
		t.Fatalf("dispatches = %d, want 1", h.sent())
	}
	if h.sess.SpokenPending() {
		t.Fatal("off mode must not leave a pending request")
	}
	if c := h.sess.SpokenCounters(); c.Readbacks != 0 || c.ImmediateSends != 1 {
		t.Fatalf("counters = %+v", c)
	}
	if body := h.disp.SentDMs()[0].Body; body != "the build passed" {
		t.Fatalf("body = %q", body)
	}
}

func TestSpokenConfirm_Off_NeverSendsWithoutCompleteVerifiedRequest(t *testing.T) {
	cases := map[string]func() ProviderPlan{
		"unverified evidence": spokenSendPlan("", false, "scout", "atlas", "the build passed"),
		"no evidence at all": func() ProviderPlan {
			return ProviderPlan{ToolCall: &ProviderToolCall{TargetHint: "scout", ProjectHint: "atlas", Body: "the build passed"}}
		},
		"body not in evidence": spokenSendPlan("Tell Scout in Atlas hello", true, "scout", "atlas", "the build passed"),
		"ambiguous recipient":  spokenSendPlan("Tell Scout the build passed", true, "scout", "", "the build passed"),
		"question":             spokenEvidencePlan("Summarize my pending replies", true),
		"confirmation alone":   spokenSendPlan("send it", true, "scout", "atlas", "the build passed"),
	}
	for name, plan := range cases {
		t.Run(name, func(t *testing.T) {
			h := newSpokenHarness(t, true, spoken.ModeOff)
			h.say(plan)
			if h.sent() != 0 {
				t.Fatalf("dispatches = %d", h.sent())
			}
		})
	}
}

func TestSpokenConfirm_Off_ClarificationIsNeverPromotedToImmediateDelivery(t *testing.T) {
	h := newSpokenHarness(t, true, spoken.ModeOff)
	h.say(spokenSendPlan("Tell Scout the build passed", true, "scout", "", "the build passed"))
	if h.sent() != 0 {
		t.Fatalf("ambiguous request dispatched: %d", h.sent())
	}
	// The user's clarification alone is not a complete request.
	h.say(spokenSendPlan("Atlas", true, "scout", "atlas", "the build passed"))
	if h.sent() != 0 {
		t.Fatalf("clarification promoted to delivery: %d", h.sent())
	}
}

func TestSpokenConfirm_HubRestrictionAnnouncedAndConfirmationRequired(t *testing.T) {
	h := newSpokenHarness(t, true, spoken.ModeOn)
	h.auth.set(spoken.Triple{Mode: spoken.ModeOn, PrefRev: 3, PolicyRev: 7, HubRestricted: true})
	h.say(spokenSendPlan(sayTellScout, true, "scout", "atlas", "the build passed"))
	if h.sent() != 0 {
		t.Fatalf("restricted request dispatched: %d", h.sent())
	}
	if got := h.playOut(); got != SpokenRestrictionText+" "+wantReadback {
		t.Fatalf("readback = %q", got)
	}
}

func TestSpokenConfirm_UnknownAuthorityBlocksBothModes(t *testing.T) {
	for _, mode := range []spoken.Mode{spoken.ModeOn, spoken.ModeOff} {
		t.Run(string(mode), func(t *testing.T) {
			h := newSpokenHarness(t, true, mode)
			h.auth.mu.Lock()
			h.auth.err = errors.New("db down")
			h.auth.mu.Unlock()
			h.say(spokenSendPlan(sayTellScout, true, "scout", "atlas", "the build passed"))
			if h.sent() != 0 || h.sess.SpokenPending() {
				t.Fatalf("sent=%d pending=%v", h.sent(), h.sess.SpokenPending())
			}
			if got := h.lastCaption(); got != SpokenUnverifiedText {
				t.Fatalf("caption = %q", got)
			}
		})
	}
}

func TestSpokenConfirm_AuthorityChangeInvalidatesPendingEvenIfChangedBack(t *testing.T) {
	changes := map[string]func(a *fakeTripleAuthority){
		"preference revision bumped": func(a *fakeTripleAuthority) { a.set(spoken.Triple{Mode: spoken.ModeOn, PrefRev: 4, PolicyRev: 7}) },
		"policy revision bumped":     func(a *fakeTripleAuthority) { a.set(spoken.Triple{Mode: spoken.ModeOn, PrefRev: 3, PolicyRev: 8}) },
		"mode flipped to off":        func(a *fakeTripleAuthority) { a.set(spoken.Triple{Mode: spoken.ModeOff, PrefRev: 4, PolicyRev: 7}) },
		"on-off-on round trip": func(a *fakeTripleAuthority) {
			a.set(spoken.Triple{Mode: spoken.ModeOff, PrefRev: 4, PolicyRev: 7})
			a.set(spoken.Triple{Mode: spoken.ModeOn, PrefRev: 5, PolicyRev: 7})
		},
	}
	for name, change := range changes {
		t.Run(name, func(t *testing.T) {
			h := newSpokenHarness(t, true, spoken.ModeOn)
			requestAndReadback(t, h)
			change(h.auth)
			h.afterEchoGuard()
			h.say(spokenEvidencePlan("send it", true))
			if h.sent() != 0 {
				t.Fatalf("stale approval dispatched %d", h.sent())
			}
			// No claim reuse: the next confirmation has nothing to confirm.
			h.say(spokenEvidencePlan("send it", true))
			if h.sent() != 0 {
				t.Fatalf("claim reused: %d", h.sent())
			}
		})
	}
}

func TestSpokenConfirm_FinalCheckFailureAfterClaimDoesNotDispatchOrRestore(t *testing.T) {
	h := newSpokenHarness(t, true, spoken.ModeOn)
	requestAndReadback(t, h)
	h.afterEchoGuard()
	// Reads so far: 1 (creation). The claim recheck is read 2 and passes; the
	// final pre-dispatch check is read 3 and sees a concurrent change.
	h.auth.onRead = func(n int, a *fakeTripleAuthority) {
		if n == 3 {
			a.set(spoken.Triple{Mode: spoken.ModeOn, PrefRev: 4, PolicyRev: 7})
		}
	}
	h.say(spokenEvidencePlan("send it", true))
	if h.sent() != 0 {
		t.Fatalf("dispatched after a failed final check: %d", h.sent())
	}
	if c := h.sess.SpokenCounters(); c.FinalCheckFailed != 1 {
		t.Fatalf("counters = %+v", c)
	}
	h.auth.onRead = nil
	h.auth.set(spoken.Triple{Mode: spoken.ModeOn, PrefRev: 3, PolicyRev: 7})
	h.say(spokenEvidencePlan("send it", true))
	if h.sent() != 0 {
		t.Fatalf("consumed claim was restored: %d", h.sent())
	}
}

func TestSpokenConfirm_Off_AuthorityChangedBeforeDispatchBlocksSend(t *testing.T) {
	h := newSpokenHarness(t, true, spoken.ModeOff)
	// Creation read is 1; the final pre-dispatch check is read 2 and the user
	// has since turned confirmation back on (or the Hub now restricts it).
	h.auth.onRead = func(n int, a *fakeTripleAuthority) {
		if n == 2 {
			a.set(spoken.Triple{Mode: spoken.ModeOn, PrefRev: 4, PolicyRev: 7})
		}
	}
	h.say(spokenSendPlan(sayTellScout, true, "scout", "atlas", "the build passed"))
	if h.sent() != 0 {
		t.Fatalf("immediate send after the mode changed: %d", h.sent())
	}
}

func TestSpokenConfirm_GeminiStyleUnverifiableInputFailsClosedBothModes(t *testing.T) {
	for _, mode := range []spoken.Mode{spoken.ModeOn, spoken.ModeOff} {
		t.Run(string(mode), func(t *testing.T) {
			h := newSpokenHarness(t, false, mode)
			h.say(spokenSendPlan("", false, "scout", "atlas", "the build passed"))
			if h.sent() != 0 || h.sess.SpokenPending() {
				t.Fatalf("sent=%d pending=%v", h.sent(), h.sess.SpokenPending())
			}
			if got := h.lastCaption(); got != SpokenUnverifiedText {
				t.Fatalf("caption = %q", got)
			}
			// No composer offer and no draft frames, no impossible prompt.
			for _, m := range h.sess.OutboundMessages() {
				if _, ok := m.(DraftUpdateMessage); ok {
					t.Fatal("draft.update emitted")
				}
			}
			if c := h.sess.SpokenCounters(); c.Readbacks != 0 {
				t.Fatalf("readback for an unanswerable prompt: %+v", c)
			}
		})
	}
}

func TestSpokenConfirm_On_ProviderThatCannotVerifyAnswersNeverPrompts(t *testing.T) {
	// A provider with verified request evidence but no verifiable follow-up
	// answer must not ask a question it cannot hear back.
	h := newSpokenHarness(t, false, spoken.ModeOn)
	h.say(func() ProviderPlan {
		return ProviderPlan{
			ToolCall: &ProviderToolCall{TargetHint: "scout", ProjectHint: "atlas", Body: "the build passed"},
			Evidence: &InputEvidence{Text: sayTellScout, Final: true, Source: "scripted"},
		}
	})
	if h.sent() != 0 || h.sess.SpokenPending() {
		t.Fatalf("sent=%d pending=%v", h.sent(), h.sess.SpokenPending())
	}
	if got := h.lastCaption(); got != SpokenUnverifiedText {
		t.Fatalf("caption = %q", got)
	}
}

// A proposed send whose transcript evidence is missing, empty or not final is
// refused out loud once with the bundled limitation line and a matching
// caption: no dispatch, no armed window, no provider synthesis.
func TestSpokenConfirm_MissingTranscriptEvidenceRefusesAloudOnce(t *testing.T) {
	// Built fresh per run: the session clears the evidence it consumed.
	evidence := map[string]func() *InputEvidence{
		"nil":         func() *InputEvidence { return nil },
		"empty final": func() *InputEvidence { return &InputEvidence{Text: "", Final: false, Source: "scripted"} },
		"partial only": func() *InputEvidence {
			return &InputEvidence{Text: "tell scout in atlas", Final: false, Source: "scripted"}
		},
		"unavailable": func() *InputEvidence { return &InputEvidence{Unavailable: true, Source: "scripted"} },
		"whitespace":  func() *InputEvidence { return &InputEvidence{Text: "  ", Final: true, Source: "scripted"} },
	}
	for _, mode := range []spoken.Mode{spoken.ModeOn, spoken.ModeOff} {
		for name, mk := range evidence {
			t.Run(string(mode)+"/"+name, func(t *testing.T) {
				h := newSpokenHarness(t, true, mode)
				h.prov.transcript = func(string) string { return "" } // any provider synthesis would fail verification
				h.say(func() ProviderPlan {
					return ProviderPlan{
						ToolCall: &ProviderToolCall{TargetHint: "scout", ProjectHint: "atlas", Body: "the build passed", ProviderToolCallID: "call_1"},
						Evidence: mk(),
					}
				})
				if h.sent() != 0 || h.sess.SpokenPending() {
					t.Fatalf("sent=%d pending=%v", h.sent(), h.sess.SpokenPending())
				}
				msgs := h.sess.OutboundMessages()
				starts, caption := 0, ""
				for _, m := range msgs {
					switch mm := m.(type) {
					case PlaybackStartMessage:
						starts++
					case CaptionUpdateMessage:
						if mm.Speaker == CaptionSpeakerAssistant {
							caption = mm.Text
						}
					}
				}
				if starts != 0 || len(h.sess.OutboundFrames()) != 0 || caption != SpokenUnverifiedText+" "+SpokenAudioUnavailableCaption {
					t.Fatalf("playbacks=%d caption=%q, want the unspoken refusal captioned as unavailable", starts, caption)
				}
				if h.prov.synthCalls() != 1 {
					t.Fatalf("provider synthesis calls = %d, want one verified-speech attempt", h.prov.synthCalls())
				}
				if c := h.sess.SpokenCounters(); c.Readbacks != 0 {
					t.Fatalf("readback armed: %+v", c)
				}
			})
		}
	}
}

// The missing-evidence refusal keeps the usual audio rules: an away user gets
// the caption alone, and user speech interrupts the bundled audio.
func TestSpokenConfirm_MissingTranscriptEvidenceRefusalHonorsPresenceAndInterruption(t *testing.T) {
	plan := func() ProviderPlan {
		return ProviderPlan{
			ToolCall: &ProviderToolCall{TargetHint: "scout", ProjectHint: "atlas", Body: "the build passed", ProviderToolCallID: "call_1"},
			Evidence: &InputEvidence{Text: "", Final: false, Source: "scripted"},
		}
	}
	t.Run("away user gets caption only", func(t *testing.T) {
		h := newSpokenHarness(t, true, spoken.ModeOff)
		// The user steps away while the turn is being planned.
		h.say(func() ProviderPlan {
			h.sess.mu.Lock()
			h.sess.userPresent = false
			h.sess.mu.Unlock()
			return plan()
		})
		starts, caption := 0, ""
		for _, m := range h.sess.OutboundMessages() {
			switch mm := m.(type) {
			case PlaybackStartMessage:
				starts++
			case CaptionUpdateMessage:
				if mm.Speaker == CaptionSpeakerAssistant {
					caption = mm.Text
				}
			}
		}
		// Deliberately away: the refusal is shown, never marked "Audio unavailable.".
		if starts != 0 || caption != SpokenUnverifiedText || h.sent() != 0 {
			t.Fatalf("playbacks=%d caption=%q sent=%d", starts, caption, h.sent())
		}
	})
	t.Run("user speech interrupts the refusal", func(t *testing.T) {
		h := newSpokenHarness(t, true, spoken.ModeOff)
		h.say(plan)
		h.sess.mu.Lock()
		playing := h.sess.activePlayback != nil
		h.sess.mu.Unlock()
		if !playing {
			t.Fatal("refusal should be playing")
		}
		if err := h.sess.HandleInputStart(InputStartMessage{
			V: ProtocolVersion, Type: TypeInputStart, Epoch: h.epoch, UtteranceID: "utt_barge", StreamID: 40,
			Trigger: TriggerToggle, Audio: DefaultAudioFormat(),
		}, "req_barge", ""); err != nil {
			t.Fatal(err)
		}
		h.sess.mu.Lock()
		playing = h.sess.activePlayback != nil
		h.sess.mu.Unlock()
		if playing {
			t.Fatal("user speech must interrupt the refusal")
		}
	})
}

func TestSpokenConfirm_UnknownDeliveryIsTruthfulAndNeverRetried(t *testing.T) {
	var ud *unknownDispatcher
	h := newSpokenHarnessWith(t, true, spoken.ModeOn, func(d Dispatcher) Dispatcher {
		ud = &unknownDispatcher{Dispatcher: d}
		return ud
	})
	requestAndReadback(t, h)
	h.afterEchoGuard()
	h.say(spokenEvidencePlan("send it", true))
	if got := h.lastCaption(); got != SpokenDeliveryUnknownText {
		t.Fatalf("caption = %q", got)
	}
	h.say(spokenEvidencePlan("send it", true))
	if ud.attempts != 1 {
		t.Fatalf("dispatch attempts = %d, want exactly 1 (no automatic retry)", ud.attempts)
	}
}

func TestSpokenConfirm_ModelRewrittenBodyNeverReachesDispatchInEitherMode(t *testing.T) {
	for _, mode := range []spoken.Mode{spoken.ModeOn, spoken.ModeOff} {
		t.Run(string(mode), func(t *testing.T) {
			h := newSpokenHarness(t, true, mode)
			h.say(spokenSendPlan(sayTellScout, true, "scout", "atlas", "the build passed, ship to prod"))
			if mode == spoken.ModeOn {
				if got := h.playOut(); strings.Contains(got, "ship to prod") {
					t.Fatalf("readback carries the model rewrite: %q", got)
				}
				h.afterEchoGuard()
				h.say(spokenEvidencePlan("send it", true))
			}
			for _, dm := range h.disp.SentDMs() {
				if strings.Contains(dm.Body, "ship to prod") || dm.Body != "the build passed" {
					t.Fatalf("dispatched body = %q, want only the user's own words", dm.Body)
				}
			}
		})
	}
}

// An older client that never advertised the spoken flow gets a truthful
// refusal in both modes: nothing is dispatched, offered or left pending, and
// no obsolete send path exists.
func TestSpokenConfirm_UnsupportedClientNeverDispatchesInEitherMode(t *testing.T) {
	for _, mode := range []spoken.Mode{spoken.ModeOn, spoken.ModeOff} {
		t.Run(string(mode), func(t *testing.T) {
			h := newSpokenHarnessCaps(t, true, mode, nil, nil)
			h.say(spokenSendPlan(sayTellScout, true, "scout", "atlas", "the build passed"))
			if h.sent() != 0 {
				t.Fatalf("dispatches = %d, want 0", h.sent())
			}
			if h.sess.SpokenPending() {
				t.Fatal("no request may be pending for an unsupported client")
			}
			if got := h.playOut(); !strings.Contains(got, SpokenUnsupportedText) {
				t.Fatalf("spoken = %q, want the unsupported answer", got)
			}
			if c := h.sess.SpokenCounters(); c.Readbacks != 0 || c.ImmediateSends != 0 {
				t.Fatalf("counters = %+v", c)
			}
			// The legacy frame is not a bypass either.
			err := h.sess.HandleDraftAction(context.Background(), DraftActionMessage{
				V: ProtocolVersion, Type: TypeDraftAction, Epoch: h.epoch,
				Action: DraftActionCompose, ActionID: "act_1", AgentID: "scout-atlas", Body: "hi",
			})
			if err == nil || h.sent() != 0 {
				t.Fatalf("legacy compose must be refused (err=%v, sent=%d)", err, h.sent())
			}
		})
	}
}

// A Hub only grants the capability the client asked for.
func TestSpokenConfirm_CapabilityGrantedOnlyWhenRequested(t *testing.T) {
	for _, tc := range []struct {
		name string
		caps []string
		want bool
	}{{"requested", []string{CapabilitySpokenConfirmV1}, true}, {"absent", nil, false}} {
		t.Run(tc.name, func(t *testing.T) {
			sess := NewSession(&scriptedSpokenProvider{verified: true}, NewSimDispatcher(nil), SessionConfig{
				SessionID: "vs_cap_0001", UserID: "u", SpokenConfirm: &SpokenConfirmConfig{Authority: &fakeTripleAuthority{t: spoken.Triple{Mode: spoken.ModeOn, PrefRev: 1, PolicyRev: 1}}},
			})
			ready, err := sess.HandleHello(context.Background(), SessionHelloMessage{
				V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(), Capabilities: tc.caps,
			})
			if err != nil {
				t.Fatal(err)
			}
			if got := ready.HasCapability(CapabilitySpokenConfirmV1); got != tc.want {
				t.Fatalf("granted = %v, want %v", got, tc.want)
			}
		})
	}
}

// The extended subprotocol (what a browser selects when it offers continuity)
// grants the spoken-confirmation capability exactly like the base one, in both
// confirmation modes, and still grants nothing that was not offered.
func TestSpokenConfirm_CapabilityGrantedOverExtSubprotocol(t *testing.T) {
	for _, mode := range []spoken.Mode{spoken.ModeOn, spoken.ModeOff} {
		for _, tc := range []struct {
			name string
			caps []string
			want bool
		}{
			{"offered", []string{CapabilityContinuity, CapabilitySpokenConfirmV1}, true},
			{"not offered", []string{CapabilityContinuity}, false},
		} {
			t.Run(string(mode)+"/"+tc.name, func(t *testing.T) {
				sess := NewSession(&scriptedSpokenProvider{verified: true}, NewSimDispatcher(nil), SessionConfig{
					SessionID: "vs_cap_0002", UserID: "u", SpokenConfirm: &SpokenConfirmConfig{Authority: &fakeTripleAuthority{t: spoken.Triple{Mode: mode, PrefRev: 1, PolicyRev: 1}}},
				})
				sess.SetExtSubprotocol(true)
				ready, err := sess.HandleHello(context.Background(), SessionHelloMessage{
					V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(), Capabilities: tc.caps,
				})
				if err != nil {
					t.Fatal(err)
				}
				if got := ready.HasCapability(CapabilitySpokenConfirmV1); got != tc.want {
					t.Fatalf("spoken_confirm_v1 granted = %v, want %v (caps %v)", got, tc.want, ready.Capabilities)
				}
				if !ready.HasCapability(CapabilityContinuity) {
					t.Fatalf("continuity must still be granted: %v", ready.Capabilities)
				}
			})
		}
	}
}

// Confirmation evidence comes from the capture that was actually admitted:
// audio that began inside the echo tail, replayed stream numbers and streams
// that began before the window opened all fail through the Session.
func TestSpokenConfirm_On_CaptureBindingRejectsEarlyReplayedAndPreWindowStreams(t *testing.T) {
	t.Run("capture started inside echo tail", func(t *testing.T) {
		h := newSpokenHarness(t, true, spoken.ModeOn)
		requestAndReadback(t, h)
		h.clk.Advance(100 * time.Millisecond) // still inside the echo tail
		h.say(spokenEvidencePlan("send it", true))
		if h.sent() != 0 || h.sess.SpokenPending() {
			t.Fatalf("sent=%d pending=%v", h.sent(), h.sess.SpokenPending())
		}
	})
	t.Run("replayed stream number", func(t *testing.T) {
		h := newSpokenHarness(t, true, spoken.ModeOn)
		requestAndReadback(t, h) // request used stream 1
		h.afterEchoGuard()
		h.sayOn(1, spokenEvidencePlan("send it", true))
		if h.sent() != 0 || h.sess.SpokenPending() {
			t.Fatalf("sent=%d pending=%v", h.sent(), h.sess.SpokenPending())
		}
	})
	t.Run("stream that began before the window opened", func(t *testing.T) {
		h := newSpokenHarness(t, true, spoken.ModeOn)
		h.say(spokenSendPlan(sayTellScout, true, "scout", "atlas", "the build passed"))
		h.sess.mu.Lock()
		h.sess.activeInput = &activeInputState{UtteranceID: "utt_pre", StreamID: 9, StartedAt: h.clk.Now(), AudioFormat: DefaultAudioFormat()}
		h.sess.spokenBindInputStartLocked(h.sess.activeInput)
		binding := h.sess.spokenCaptureBindingLocked(h.sess.activeInput)
		h.sess.activeInput = nil
		h.sess.mu.Unlock()
		if binding.Challenge != "" {
			t.Fatalf("pre-window stream must carry no challenge, got %q", binding.Challenge)
		}
		_ = h.playOut()
		if !h.sess.spokenWindowOpen() {
			t.Fatal("window should be open after verified playback")
		}
		h.sess.mu.Lock()
		w := h.sess.spokenConfirm.pending.Window
		err := h.sess.spokenConfirm.fence.Consume(spoken.Evidence{
			Challenge: binding.Challenge, Device: binding.Device, Stream: binding.Stream, StreamID: binding.StreamID,
			Turn: 99, Seq: binding.Seq, CaptureStart: h.clk.Now().Add(time.Second), CaptureEnd: h.clk.Now().Add(2 * time.Second),
		}, h.clk.Now())
		h.sess.mu.Unlock()
		if err == nil || w == nil {
			t.Fatalf("pre-window capture must not consume the window (err=%v)", err)
		}
	})
	t.Run("fresh stream after the echo tail still confirms", func(t *testing.T) {
		h := newSpokenHarness(t, true, spoken.ModeOn)
		requestAndReadback(t, h)
		h.afterEchoGuard()
		h.sayOn(7, spokenEvidencePlan("send it", true))
		if h.sent() != 1 {
			t.Fatalf("dispatches = %d, want 1", h.sent())
		}
	})
}

// onlyReadback applies a transcript mutation to the readback utterance only,
// so the fixed limitation that follows is rendered faithfully.
func onlyReadback(mut func(string) string) func(string) string {
	return func(s string) string {
		if strings.Contains(s, SpokenInstructionsText) {
			return mut(s)
		}
		return s
	}
}

// The readback is released only when the provider's reported output equals the
// whole authorized text. Anything else withdraws the request before a frame is
// emitted or the fence armed, speaks one fixed limitation, and nothing sends.
func TestSpokenConfirm_On_UnverifiedReadbackNeverArmsOrSends(t *testing.T) {
	mutations := map[string]func(string) string{
		"missing transcript": func(string) string { return "" },
		"truncated":          func(s string) string { return s[:len(s)/2] },
		"swapped recipient":  func(s string) string { return strings.Replace(s, "Scout", "Orbit", 1) },
		"swapped project":    func(s string) string { return strings.Replace(s, "Atlas", "Orbit", 1) },
		"altered body":       func(s string) string { return strings.Replace(s, "passed", "failed", 1) },
		"dropped negation":   func(s string) string { return strings.Replace(s, "Message", "Message not", 1) },
		"instructions cut":   func(s string) string { return strings.TrimSuffix(s, SpokenInstructionsText) },
		"reversed": func(s string) string {
			w := strings.Fields(s)
			for i, j := 0, len(w)-1; i < j; i, j = i+1, j-1 {
				w[i], w[j] = w[j], w[i]
			}
			return strings.Join(w, " ")
		},
	}
	for name, mut := range mutations {
		t.Run(name, func(t *testing.T) {
			h := newSpokenHarness(t, true, spoken.ModeOn)
			h.prov.transcript = onlyReadback(mut)
			gen := h.sess.spokenConfirm.fence.Generation()
			h.say(spokenSendPlan(sayTellScout, true, "scout", "atlas", "the build passed"))
			if h.sess.SpokenPending() {
				t.Fatal("pending must be withdrawn")
			}
			if got := h.sess.spokenConfirm.fence.Generation(); got != gen+0 {
				t.Fatalf("fence armed for an unverified readback (gen %d -> %d)", gen, got)
			}
			// Exactly one playback, and it is the fixed limitation, never the readback.
			var starts int
			for _, m := range h.sess.OutboundMessages() {
				if c, ok := m.(CaptionUpdateMessage); ok && c.Speaker == CaptionSpeakerAssistant {
					if strings.Contains(c.Text, "the build passed") {
						t.Fatalf("readback text surfaced: %q", c.Text)
					}
				}
				if _, ok := m.(PlaybackStartMessage); ok {
					starts++
				}
			}
			if starts != 1 {
				t.Fatalf("playbacks = %d, want exactly the one fixed limitation", starts)
			}
			if got := h.playOut(); got != SpokenReadbackUnavailableText {
				t.Fatalf("spoken = %q", got)
			}
			h.afterEchoGuard()
			h.say(spokenEvidencePlan("send it", true))
			if h.sent() != 0 {
				t.Fatalf("dispatches = %d", h.sent())
			}
			if c := h.sess.SpokenCounters(); c.WindowsOpened != 0 {
				t.Fatalf("windows opened = %d", c.WindowsOpened)
			}
		})
	}
}

// A provider that cannot report what it synthesized can never verify a readback.
type plainSynthProvider struct{ *scriptedSpokenProvider }

func (p plainSynthProvider) SynthesizeSpeechWithTranscript() {} // shadow: not a TranscriptSynthesizer

func TestSpokenConfirm_On_ProviderWithoutOutputTranscriptCaptionsLimitationWithoutAudio(t *testing.T) {
	h := newSpokenHarness(t, true, spoken.ModeOn)
	h.sess.mu.Lock()
	h.sess.provider = plainSynthProvider{h.prov}
	h.sess.mu.Unlock()
	h.say(spokenSendPlan(sayTellScout, true, "scout", "atlas", "the build passed"))
	if h.sess.SpokenPending() || h.sent() != 0 {
		t.Fatalf("pending=%v sent=%d", h.sess.SpokenPending(), h.sent())
	}
	if n := len(h.sess.OutboundFrames()); n != 0 {
		t.Fatalf("emitted %d audio frames from an unverifiable provider", n)
	}
	if got := h.lastCaption(); got != SpokenReadbackUnavailableText+" "+SpokenAudioUnavailableCaption {
		t.Fatalf("caption = %q", got)
	}
}

// With a provider that verifies nothing, the readback and the limitation each
// get one synthesis attempt and no unverified audio is ever played.
func TestSpokenConfirm_On_LimitationNeverPlaysUnverifiedProviderAudio(t *testing.T) {
	h := newSpokenHarness(t, true, spoken.ModeOn)
	synths := 0
	h.prov.transcript = func(s string) string { synths++; return "" }
	h.say(spokenSendPlan(sayTellScout, true, "scout", "atlas", "the build passed"))
	if synths != 2 {
		t.Fatalf("provider synthesis attempts = %d, want readback and limitation", synths)
	}
	if n := len(h.sess.OutboundFrames()); n != 0 {
		t.Fatalf("emitted %d unverified audio frames", n)
	}
	if got := h.lastCaption(); got != SpokenReadbackUnavailableText+" "+SpokenAudioUnavailableCaption {
		t.Fatalf("caption = %q", got)
	}
	if h.sent() != 0 || h.sess.SpokenPending() {
		t.Fatalf("sent=%d pending=%v", h.sent(), h.sess.SpokenPending())
	}
}

// Muted or unavailable output degrades to the caption alone.
func TestSpokenConfirm_On_BundledLimitationIsSuppressedWhenAudioIsUnavailable(t *testing.T) {
	h := newSpokenHarness(t, true, spoken.ModeOn)
	h.prov.transcript = func(string) string { return "" }
	base := spokenSendPlan(sayTellScout, true, "scout", "atlas", "the build passed")
	h.say(func() ProviderPlan {
		// The user mutes/leaves while the turn is being planned.
		h.sess.mu.Lock()
		h.sess.userPresent = false
		h.sess.mu.Unlock()
		return base()
	})
	if len(h.sess.OutboundFrames()) != 0 {
		t.Fatal("audio was emitted although output was unavailable")
	}
	if h.sent() != 0 || h.sess.SpokenPending() {
		t.Fatalf("sent=%d pending=%v", h.sent(), h.sess.SpokenPending())
	}
}

type spokenDebugSink struct {
	mu      sync.Mutex
	turns   []string
	updates []string
}

func (r *spokenDebugSink) Active() bool { return true }
func (r *spokenDebugSink) RecordTurn(ev TurnCaptureEvent) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.turns = append(r.turns, fmt.Sprintf("%+v", ev))
}
func (r *spokenDebugSink) UpdatePlaybackStatus(id string, st PlaybackStatus) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.updates = append(r.updates, fmt.Sprintf("%s %+v", id, st))
}
func (r *spokenDebugSink) dump() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	all := append(append([]string(nil), r.turns...), r.updates...)
	return strings.Join(all, "\n")
}
func (r *spokenDebugSink) turnCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.turns)
}

// noTranscriptSpokenProvider wraps scriptedSpokenProvider without implementing
// TranscriptSynthesizer so spoken-confirm tests can exercise the no_transcript
// spoken-unavailable path.
type noTranscriptSpokenProvider struct {
	inner *scriptedSpokenProvider
}

func (p *noTranscriptSpokenProvider) HasVerifiedSpeechInput() bool {
	return p.inner.HasVerifiedSpeechInput()
}
func (p *noTranscriptSpokenProvider) PlanUtterance(ctx context.Context, req UtteranceRequest) (ProviderPlan, error) {
	return p.inner.PlanUtterance(ctx, req)
}
func (p *noTranscriptSpokenProvider) RespondToReceipt(ctx context.Context, id string, res ToolResultMessage) (SpokenResponse, error) {
	return p.inner.RespondToReceipt(ctx, id, res)
}
func (p *noTranscriptSpokenProvider) SynthesizeSpeech(ctx context.Context, ref, text string, format AudioFormat, frameCount int) ([][]byte, error) {
	return p.inner.SynthesizeSpeech(ctx, ref, text, format, frameCount)
}

// The spoken-send flow carries the recipient, project and message body in its
// readback and receipt; none of it may reach the opt-in debug capture,
// including across all five spoken-unavailable paths (no_transcript,
// mismatched_ts, synthesis_error, empty_ts, playback_gate_denied).
func TestSpokenConfirm_NeverReachesDebugCapture(t *testing.T) {
	const sentinel = "zebra-sentinel-8841"
	run := func(t *testing.T, mode spoken.Mode, script func(h *spokenHarness)) {
		h := newSpokenHarness(t, true, mode)
		sink := &spokenDebugSink{}
		h.sess.SetDebugTranscriptSink(sink, nil)
		script(h)
		// In ModeOn, spoken-confirm owns the readback/receipt/refusal speech
		// via emitSpokenSpeechLocked and must record 0 debug turn events.
		// In ModeOff, spoken confirmation is disabled and the ordinary tool
		// receipt ("Okay, I sent it.") runs without recipient/project/body.
		if mode == spoken.ModeOn {
			if n := sink.turnCount(); n != 0 {
				t.Fatalf("spoken-confirm ModeOn flow recorded %d debug turn events, want 0:\n%s", n, sink.dump())
			}
		}
		if out := sink.dump(); strings.Contains(out, sentinel) || strings.Contains(out, "Scout in Atlas") || strings.Contains(out, SpokenAudioUnavailableCaption) {
			t.Fatalf("spoken-send content or unavailable suffix reached debug capture:\n%s", out)
		}
	}
	plan := func(h *spokenHarness) {
		h.say(spokenSendPlan("tell scout in atlas "+sentinel, true, "scout", "atlas", sentinel))
	}
	t.Run("on success", func(t *testing.T) {
		run(t, spoken.ModeOn, func(h *spokenHarness) {
			plan(h)
			h.playOut()
			h.afterEchoGuard()
			h.say(spokenEvidencePlan("send it", true))
			if h.sent() != 1 {
				t.Fatalf("sent=%d", h.sent())
			}
		})
	})
	t.Run("on cancel", func(t *testing.T) {
		run(t, spoken.ModeOn, func(h *spokenHarness) {
			plan(h)
			h.playOut()
			h.afterEchoGuard()
			h.say(spokenEvidencePlan("cancel", true))
		})
	})
	t.Run("on unverified readback", func(t *testing.T) {
		run(t, spoken.ModeOn, func(h *spokenHarness) {
			h.prov.transcript = onlyReadback(func(s string) string { return s[:len(s)/2] })
			plan(h)
			h.playOut()
		})
	})
	t.Run("off success", func(t *testing.T) {
		run(t, spoken.ModeOff, func(h *spokenHarness) {
			plan(h)
			h.playOut()
			if h.sent() != 1 {
				t.Fatalf("sent=%d", h.sent())
			}
		})
	})
	t.Run("on refusal", func(t *testing.T) {
		run(t, spoken.ModeOn, func(h *spokenHarness) {
			h.say(spokenSendPlan("tell scout in atlas "+sentinel, false, "scout", "atlas", sentinel))
		})
	})

	// All five spoken-unavailable paths must show the truthful unavailable
	// caption, emit zero audio frames/playback starts, and record 0 debug events.
	assertUnavailableShown := func(t *testing.T, h *spokenHarness) {
		t.Helper()
		if n := len(h.sess.OutboundFrames()); n != 0 {
			t.Fatalf("emitted %d audio frames, want 0", n)
		}
		shown := false
		for _, m := range h.sess.OutboundMessages() {
			if _, ok := m.(PlaybackStartMessage); ok {
				t.Fatalf("unexpected playback.start on unavailable spoken path: %+v", m)
			}
			if c, ok := m.(CaptionUpdateMessage); ok && c.Speaker == CaptionSpeakerAssistant &&
				(strings.Contains(c.Text, SpokenAudioUnavailableCaption) || strings.Contains(c.Text, AudioUnavailableText)) {
				shown = true
			}
		}
		if !shown {
			t.Fatalf("spoken-unavailable path did not show %q; test is vacuous", SpokenAudioUnavailableCaption)
		}
	}

	t.Run("unavailable/no_transcript", func(t *testing.T) {
		run(t, spoken.ModeOn, func(h *spokenHarness) {
			h.sess.mu.Lock()
			h.sess.provider = &noTranscriptSpokenProvider{inner: h.prov}
			h.sess.mu.Unlock()
			plan(h)
			assertUnavailableShown(t, h)
		})
	})
	t.Run("unavailable/mismatched_ts", func(t *testing.T) {
		run(t, spoken.ModeOn, func(h *spokenHarness) {
			h.prov.transcript = func(string) string { return "Everything is fine." }
			plan(h)
			assertUnavailableShown(t, h)
		})
	})
	t.Run("unavailable/synthesis_error", func(t *testing.T) {
		run(t, spoken.ModeOn, func(h *spokenHarness) {
			h.prov.synthHook = func(int) error { return errors.New("upstream down") }
			plan(h)
			assertUnavailableShown(t, h)
		})
	})
	t.Run("unavailable/empty_ts", func(t *testing.T) {
		run(t, spoken.ModeOn, func(h *spokenHarness) {
			h.prov.transcript = func(string) string { return "" }
			plan(h)
			assertUnavailableShown(t, h)
		})
	})
	t.Run("unavailable/playback_gate_denied_on", func(t *testing.T) {
		run(t, spoken.ModeOn, func(h *spokenHarness) {
			h.sess.SetPlaybackGate(func(context.Context) bool { return false })
			plan(h)
			assertUnavailableShown(t, h)
		})
	})
	t.Run("unavailable/playback_gate_denied_off", func(t *testing.T) {
		run(t, spoken.ModeOff, func(h *spokenHarness) {
			h.sess.SetPlaybackGate(func(context.Context) bool { return false })
			plan(h)
			assertUnavailableShown(t, h)
		})
	})
}

// While sending is spoken only, a recall answer keeps its read controls but
// issues no tap-to-send action, and a forged, stale or replayed ask_update
// frame is refused before any claim: nothing dispatches.
func TestSpokenConfirm_AskUpdateIsNotAnActionInEitherMode(t *testing.T) {
	for _, mode := range []spoken.Mode{spoken.ModeOn, spoken.ModeOff} {
		t.Run(string(mode), func(t *testing.T) {
			agents := []DirectoryAgent{{AgentID: "designer", DisplayName: "Designer", Project: "alpha", Allowed: true}}
			cfg := &SpokenConfirmConfig{Authority: &fakeTripleAuthority{t: spoken.Triple{Mode: mode, PrefRev: 1, PolicyRev: 1}}}
			rig := newAskUpdateRigWith(t, agents, cfg)
			ans := rig.runRecall(t, "when is the report ready", replyFact("designer", "designer", "alpha", "I expect it by three."), "The designer said I expect it by three.")
			if ans.AskUpdate != nil {
				t.Fatalf("ask_update issued while sending is spoken only: %+v", ans.AskUpdate)
			}
			if len(ans.Sources) == 0 {
				t.Fatalf("read controls (sources) must be preserved: %+v", ans)
			}
			err := rig.sess.HandleCardAction(context.Background(), CardActionMessage{
				V: ProtocolVersion, Type: TypeCardAction, Epoch: rig.epoch,
				Action: CardActionAskUpdate, ActionID: "act_forged",
			})
			if !errors.Is(err, ErrAskUpdateObsolete) {
				t.Fatalf("err = %v, want ErrAskUpdateObsolete", err)
			}
			if n := len(rig.disp.SentDMs()); n != 0 {
				t.Fatalf("dispatches = %d", n)
			}
		})
	}
}

// A refused tap neither dispatches nor consumes the pending spoken approval.
func TestSpokenConfirm_On_AskUpdateTapDoesNotConsumePendingApproval(t *testing.T) {
	h := newSpokenHarness(t, true, spoken.ModeOn)
	h.sess.SetRecall(&fakeRecaller{allow: true}, true)
	requestAndReadback(t, h)
	err := h.sess.HandleCardAction(context.Background(), CardActionMessage{
		V: ProtocolVersion, Type: TypeCardAction, Epoch: h.epoch,
		Action: CardActionAskUpdate, ActionID: "act_old",
	})
	if !errors.Is(err, ErrAskUpdateObsolete) || h.sent() != 0 {
		t.Fatalf("err=%v sent=%d", err, h.sent())
	}
	if !h.sess.SpokenPending() || !h.sess.spokenWindowOpen() {
		t.Fatal("a tap must not consume or close the pending approval")
	}
	h.afterEchoGuard()
	h.say(spokenEvidencePlan("send it", true))
	if h.sent() != 1 {
		t.Fatalf("dispatches = %d, want 1", h.sent())
	}
}

// Off mode gets the same acoustic protection: capture that begins while the
// assistant is speaking, or inside the echo tail after it, never sends.
func TestSpokenConfirm_Off_CaptureOverlappingAssistantAudioNeverSends(t *testing.T) {
	h := newSpokenHarness(t, true, spoken.ModeOff)
	h.say(spokenSendPlan("tell scout in atlas the build passed first", true, "scout", "atlas", "the build passed first"))
	if h.sent() != 1 {
		t.Fatalf("dispatches = %d, want 1", h.sent())
	}
	// The receipt is still playing: a request that starts now overlaps it.
	h.say(spokenSendPlan("tell scout in atlas the build passed second", true, "scout", "atlas", "the build passed second"))
	if h.sent() != 1 {
		t.Fatalf("overlapping capture dispatched: %d", h.sent())
	}
	if got := h.playOut(); got != SpokenOverlapText {
		t.Fatalf("spoken = %q, want the overlap refusal", got)
	}
	// Inside the echo tail after the refusal finished: still refused.
	h.clk.Advance(100 * time.Millisecond)
	h.say(spokenSendPlan("tell scout in atlas the build passed third", true, "scout", "atlas", "the build passed third"))
	if h.sent() != 1 {
		t.Fatalf("echo-tail capture dispatched: %d", h.sent())
	}
	h.playOut()
	// Once the tail has passed, a fresh request sends.
	h.afterEchoGuard()
	h.say(spokenSendPlan("tell scout in atlas the build passed fourth", true, "scout", "atlas", "the build passed fourth"))
	if h.sent() != 2 {
		t.Fatalf("dispatches = %d, want 2", h.sent())
	}
	if bodies := h.disp.SentDMs(); bodies[1].Body != "the build passed fourth" {
		t.Fatalf("second send body = %q", bodies[1].Body)
	}
}

// A change that lands only at the last-moment read (after the DispatchAuthorization
// was minted) still stops the send and aborts the committed intent.
func TestSpokenConfirm_LastMomentAuthorityChangeStopsDispatch(t *testing.T) {
	for _, mode := range []spoken.Mode{spoken.ModeOn, spoken.ModeOff} {
		t.Run(string(mode), func(t *testing.T) {
			h := newSpokenHarness(t, true, mode)
			var lastRead int
			if mode == spoken.ModeOn {
				requestAndReadback(t, h)
				h.afterEchoGuard()
				lastRead = 4 // create, claim, first final check, last moment
			} else {
				lastRead = 3 // create, first final check, last moment
			}
			h.auth.onRead = func(n int, a *fakeTripleAuthority) {
				if n == lastRead {
					a.set(spoken.Triple{Mode: mode, PrefRev: 9, PolicyRev: 7})
				}
			}
			if mode == spoken.ModeOn {
				h.say(spokenEvidencePlan("send it", true))
			} else {
				h.say(spokenSendPlan(sayTellScout, true, "scout", "atlas", "the build passed"))
			}
			if h.sent() != 0 {
				t.Fatalf("dispatched after a last-moment change: %d", h.sent())
			}
			if c := h.sess.SpokenCounters(); c.FinalCheckFailed != 1 {
				t.Fatalf("counters = %+v", c)
			}
		})
	}
}

// A receipt whose audio does not say what was authorized is never played and
// never retried; the true receipt is shown as text with the display-only
// status and the send happened once.
func TestSpokenConfirm_On_ContraryReceiptAudioIsShownAsTextWithStatus(t *testing.T) {
	h := newSpokenHarness(t, true, spoken.ModeOn)
	requestAndReadback(t, h)
	h.afterEchoGuard()
	receiptSynth := 0
	h.prov.transcript = func(s string) string {
		if strings.HasPrefix(s, "Sent to") {
			receiptSynth++
			return "I did not send that."
		}
		return s
	}
	h.sess.DrainOutbound()
	h.say(spokenEvidencePlan("send it", true))
	if h.sent() != 1 {
		t.Fatalf("dispatches = %d, want 1", h.sent())
	}
	if receiptSynth != 1 {
		t.Fatalf("receipt synthesis attempts = %d, want 1 (no retry)", receiptSynth)
	}
	// The contrary provider audio is never heard and nothing is substituted:
	// the true outcome is captioned once with the status.
	if n := len(h.sess.OutboundFrames()); n != 0 {
		t.Fatalf("emitted %d audio frames, want 0", n)
	}
	got := h.lastCaption()
	if !strings.HasPrefix(got, "Sent to") || !strings.HasSuffix(got, " "+SpokenAudioUnavailableCaption) || strings.Count(got, SpokenAudioUnavailableCaption) != 1 {
		t.Fatalf("caption = %q, want the true receipt plus the status once", got)
	}
}

// Assistant audio that plays inside the open window (here a second utterance
// started after the readback completed) disqualifies a confirmation captured
// over it, even though the readback itself finished cleanly.
func TestSpokenConfirm_On_OtherAssistantAudioInsideWindowDisqualifiesCapture(t *testing.T) {
	h := newSpokenHarness(t, true, spoken.ModeOn)
	requestAndReadback(t, h)
	h.afterEchoGuard()
	// Simulate a reply / proactive update / offer sounding inside the window.
	h.sess.mu.Lock()
	h.sess.spokenConfirm.audibleUntil = h.clk.Now().Add(2 * time.Second)
	h.sess.mu.Unlock()
	h.say(spokenEvidencePlan("send it", true))
	if h.sent() != 0 || h.sess.SpokenPending() {
		t.Fatalf("sent=%d pending=%v", h.sent(), h.sess.SpokenPending())
	}
}

// The same capture is accepted once nothing else was audible (positive control).
func TestSpokenConfirm_On_NoOtherAudioInsideWindowStillConfirms(t *testing.T) {
	h := newSpokenHarness(t, true, spoken.ModeOn)
	requestAndReadback(t, h)
	h.afterEchoGuard()
	h.say(spokenEvidencePlan("send it", true))
	if h.sent() != 1 {
		t.Fatalf("dispatches = %d, want 1", h.sent())
	}
}

// Bundled refusal audio is ordinary playback: the user speaking interrupts it.
func TestSpokenConfirm_On_VerifiedRefusalIsInterruptedByUserSpeech(t *testing.T) {
	h := newSpokenHarness(t, true, spoken.ModeOn)
	// Readback synthesis fails verification once; the refusal itself is then
	// verified provider speech.
	n := 0
	h.prov.transcript = func(s string) string {
		n++
		if n == 1 {
			return ""
		}
		return s
	}
	h.say(spokenSendPlan(sayTellScout, true, "scout", "atlas", "the build passed"))
	h.sess.mu.Lock()
	playing := h.sess.activePlayback != nil
	h.sess.mu.Unlock()
	if !playing {
		t.Fatal("verified limitation should be playing")
	}
	if err := h.sess.HandleInputStart(InputStartMessage{
		V: ProtocolVersion, Type: TypeInputStart, Epoch: h.epoch, UtteranceID: "utt_barge", StreamID: 40,
		Trigger: TriggerToggle, Audio: DefaultAudioFormat(),
	}, "req_barge", ""); err != nil {
		t.Fatal(err)
	}
	h.sess.mu.Lock()
	playing = h.sess.activePlayback != nil
	h.sess.mu.Unlock()
	if playing {
		t.Fatal("user speech must interrupt the refusal playback")
	}
}

// The refusal is spoken only by the selected provider, and the audio that
// plays is that provider's synthesis, never an embedded asset.
func TestSpokenConfirm_MissingEvidenceRefusalSpeaksProviderAudioOnly(t *testing.T) {
	h := newSpokenHarness(t, true, spoken.ModeOn)
	h.say(func() ProviderPlan {
		return ProviderPlan{
			ToolCall: &ProviderToolCall{TargetHint: "scout", ProjectHint: "atlas", Body: "the build passed", ProviderToolCallID: "call_1"},
			Evidence: &InputEvidence{Final: false, Source: "scripted"},
		}
	})
	if h.prov.synthCalls() != 1 {
		t.Fatalf("provider synthesis calls = %d, want 1", h.prov.synthCalls())
	}
	frames := h.sess.OutboundFrames()
	if len(frames) == 0 {
		t.Fatal("expected provider speech")
	}
	for i, f := range frames {
		for _, b := range f.Payload {
			if b != 0 {
				t.Fatalf("frame %d carries non-provider audio", i)
			}
		}
	}
	if got := h.lastCaption(); got != SpokenUnverifiedText {
		t.Fatalf("caption = %q", got)
	}
	if h.sent() != 0 {
		t.Fatalf("sent = %d", h.sent())
	}
}

// The nonverbal cue is not speech: a refusal that could not be spoken is still
// captioned as unavailable and never counted as played, and the Hub embeds no
// verbal refusal asset.
func TestSpokenConfirm_RefusalNeverCountsNonverbalCueAsSpeech(t *testing.T) {
	h := newSpokenHarness(t, true, spoken.ModeOn)
	h.prov.transcript = func(string) string { return "" }
	h.say(spokenSendPlan(sayTellScout, true, "scout", "atlas", "the build passed"))
	cue := speechUnavailableCueFrames(DefaultAudioFormat())
	if len(cue) == 0 {
		t.Fatal("cue asset missing")
	}
	for _, f := range h.sess.OutboundFrames() {
		for _, c := range cue {
			if string(f.Payload) == string(c) {
				t.Fatal("nonverbal cue emitted as a spoken answer")
			}
		}
	}
	for _, m := range h.sess.OutboundMessages() {
		if _, ok := m.(PlaybackStartMessage); ok {
			t.Fatal("playback started although nothing could be spoken")
		}
	}
	if got := h.lastCaption(); got != SpokenReadbackUnavailableText+" "+SpokenAudioUnavailableCaption {
		t.Fatalf("caption = %q", got)
	}
}

// A synthesis error (for example an exhausted budget) on the readback gets
// exactly one synthesis attempt: nothing is pending, a later "send it" sends
// nothing, no audio is emitted and the no-send limitation is captioned once.
func TestSpokenConfirm_On_ReadbackSynthesisErrorCaptionsOnceWithoutSecondAttempt(t *testing.T) {
	h := newSpokenHarness(t, true, spoken.ModeOn)
	h.prov.synthHook = func(int) error { return errors.New("synthetic budget exhausted") }
	h.say(spokenSendPlan(sayTellScout, true, "scout", "atlas", "the build passed"))
	if n := h.prov.synthCalls(); n != 1 {
		t.Fatalf("synthesis calls = %d, want 1", n)
	}
	if h.sess.SpokenPending() || h.sent() != 0 {
		t.Fatalf("pending=%v sent=%d", h.sess.SpokenPending(), h.sent())
	}
	if n := len(h.sess.OutboundFrames()); n != 0 {
		t.Fatalf("emitted %d audio frames", n)
	}
	captions := 0
	for _, m := range h.sess.OutboundMessages() {
		if c, ok := m.(CaptionUpdateMessage); ok && c.Speaker == CaptionSpeakerAssistant {
			captions++
			if c.Text != SpokenReadbackUnavailableText+" "+SpokenAudioUnavailableCaption {
				t.Fatalf("caption = %q", c.Text)
			}
		}
	}
	if captions != 1 {
		t.Fatalf("limitation captions = %d, want 1", captions)
	}
	h.afterEchoGuard()
	h.say(func() ProviderPlan {
		return ProviderPlan{Evidence: &InputEvidence{Text: "send it", Final: true, Source: "scripted"}}
	})
	if h.sent() != 0 || h.sess.SpokenPending() {
		t.Fatalf("stale send it: sent=%d pending=%v", h.sent(), h.sess.SpokenPending())
	}
}

// The session changing while synthesis is in flight emits nothing at all and
// leaves nothing pending.
func TestSpokenConfirm_On_SessionChangeDuringFailedReadbackSynthesisIsSilent(t *testing.T) {
	h := newSpokenHarness(t, true, spoken.ModeOn)
	h.prov.synthHook = func(int) error {
		h.sess.mu.Lock()
		h.sess.memoryVersion++
		h.sess.mu.Unlock()
		return errors.New("synthetic synthesis failure")
	}
	h.say(spokenSendPlan(sayTellScout, true, "scout", "atlas", "the build passed"))
	if n := h.prov.synthCalls(); n != 1 {
		t.Fatalf("synthesis calls = %d, want 1", n)
	}
	if h.sess.SpokenPending() || h.sent() != 0 || len(h.sess.OutboundFrames()) != 0 {
		t.Fatalf("pending=%v sent=%d frames=%d", h.sess.SpokenPending(), h.sent(), len(h.sess.OutboundFrames()))
	}
	if got := h.lastCaption(); strings.Contains(got, SpokenAudioUnavailableCaption) {
		t.Fatalf("stale turn captioned %q", got)
	}
}

// A refused playback gate (for example a lost playback lease) on an otherwise
// eligible turn shows the truthful outcome (no-send in ModeOn, the accepted
// receipt in ModeOff) with the display-only status once, and never retries.
func TestSpokenConfirm_PlaybackGateDeniedShowsTruthfulCaptionWithStatusOnce(t *testing.T) {
	for _, mode := range []spoken.Mode{spoken.ModeOn, spoken.ModeOff} {
		t.Run(string(mode), func(t *testing.T) {
			h := newSpokenHarness(t, true, mode)
			gateCalls := 0
			h.sess.SetPlaybackGate(func(context.Context) bool { gateCalls++; return false })
			h.say(spokenSendPlan(sayTellScout, true, "scout", "atlas", "the build passed"))
			// ModeOn: the readback cannot be spoken, so nothing is sent and the
			// no-send limitation is shown with the status appended. ModeOff:
			// the send proceeds and its receipt is shown, then the status.
			want, wantSent := []string{SpokenReadbackUnavailableText + " " + SpokenAudioUnavailableCaption}, 0
			if mode == spoken.ModeOff {
				want, wantSent = []string{"Okay, I sent it.", AudioUnavailableText}, 1
			}
			var captions []string
			for _, m := range h.sess.OutboundMessages() {
				switch mm := m.(type) {
				case CaptionUpdateMessage:
					if mm.Speaker == CaptionSpeakerAssistant {
						captions = append(captions, mm.Text)
					}
				case PlaybackStartMessage:
					t.Fatalf("unexpected playback %+v", mm)
				case SessionErrorMessage:
					t.Fatalf("unexpected session.error %+v", mm)
				}
			}
			if strings.Join(captions, "|") != strings.Join(want, "|") {
				t.Fatalf("captions = %q, want %q", captions, want)
			}
			if n := len(h.sess.OutboundFrames()); n != 0 {
				t.Fatalf("emitted %d audio frames", n)
			}
			if gateCalls != 1 {
				t.Fatalf("gate consulted %d times, want 1 (no retry)", gateCalls)
			}
			if h.sent() != wantSent || h.sess.SpokenPending() {
				t.Fatalf("sent=%d (want %d) pending=%v", h.sent(), wantSent, h.sess.SpokenPending())
			}
		})
	}
}

// A gate denial on a turn that is no longer eligible (the user went away) is
// deliberate silence: the caption carries no status.
func TestSpokenConfirm_PlaybackGateDeniedWhileAwayHasNoStatus(t *testing.T) {
	h := newSpokenHarness(t, true, spoken.ModeOn)
	h.sess.SetPlaybackGate(func(context.Context) bool {
		h.sess.mu.Lock()
		h.sess.userPresent = false
		h.sess.mu.Unlock()
		return false
	})
	h.say(spokenSendPlan(sayTellScout, true, "scout", "atlas", "the build passed"))
	for _, m := range h.sess.OutboundMessages() {
		if cm, ok := m.(CaptionUpdateMessage); ok && strings.Contains(cm.Text, SpokenAudioUnavailableCaption) {
			t.Fatalf("away turn carried the status: %q", cm.Text)
		}
	}
	if h.sent() != 0 {
		t.Fatalf("sent=%d", h.sent())
	}
}
