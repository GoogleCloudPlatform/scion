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
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/spoken"
)

// Synthetic stale-recovery controls (ptone/scion#13039): whole-reply matching,
// offer and Inbox-confirm precedence, and audio-unavailable/away captions.

// staleSetups bring the harness to "no live draft" in each way a stale reply
// can arise.
var staleSetups = map[string]func(t *testing.T, h *spokenHarness){
	"cancelled": func(t *testing.T, h *spokenHarness) {
		requestAndReadback(t, h)
		h.reproExpectNoSend(t, "cancel", reproCancelledText)
	},
	"lazy-expiry": func(t *testing.T, h *spokenHarness) {
		requestAndReadback(t, h)
		h.clk.Advance(DefaultDraftTTL + time.Second)
	},
	"swept-expiry": func(t *testing.T, h *spokenHarness) {
		requestAndReadback(t, h)
		h.clk.Advance(DefaultDraftTTL + time.Second)
		h.sess.SweepExpiredDrafts()
	},
	"reconnect": func(t *testing.T, h *spokenHarness) {
		requestAndReadback(t, h)
		h.sess.mu.Lock()
		h.sess.clearActiveDraftsOnReconnectLocked()
		h.sess.mu.Unlock()
	},
}

func TestSpokenConfirmStale_CompleteRequestWithWithdrawalWordIsNotSwallowed(t *testing.T) {
	for name, setup := range staleSetups {
		t.Run(name, func(t *testing.T) {
			h := newSpokenHarness(t, true, spoken.ModeOn)
			setup(t, h)
			h.afterEchoGuard()
			h.sess.DrainOutbound()
			h.say(spokenSendPlan("Tell Scout in Orbit the build is not ready", true, "scout", "orbit", "the build is not ready"))
			if h.sent() != 0 {
				t.Fatalf("dispatched before confirmation: %+v", h.disp.SentDMs())
			}
			if !h.sess.SpokenPending() {
				t.Fatal("the new request was swallowed as a stale reply")
			}
			got := h.reproPlayback(t)
			if got == reproNothingPending || got == reproCancelledText || !strings.Contains(got, "Scout in Orbit") || !strings.Contains(got, "the build is not ready") {
				t.Fatalf("readback = %q, want a fresh Orbit-only readback", got)
			}
			h.afterEchoGuard()
			h.say(spokenEvidencePlan("send it", true))
			dms := h.disp.SentDMs()
			if len(dms) != 1 || dms[0].Recipient != "scout-orbit" || dms[0].Body != "the build is not ready" {
				t.Fatalf("dispatch = %+v, want only the Orbit request", dms)
			}
		})
	}
}

func TestSpokenConfirmStale_LiveDraftKeepsConservativeWithdrawalVeto(t *testing.T) {
	h := newSpokenHarness(t, true, spoken.ModeOn)
	requestAndReadback(t, h)
	h.reproExpectNoSend(t, "send it, not yet", reproCancelledText)
}

func TestSpokenConfirmStale_StatusQuestionWithStopIsNotACancel(t *testing.T) {
	for name, setup := range staleSetups {
		t.Run(name, func(t *testing.T) {
			h := newSpokenHarness(t, true, spoken.ModeOn)
			setup(t, h)
			h.afterEchoGuard()
			h.sess.DrainOutbound()
			h.say(spokenEvidencePlan("What is the status of the stop button?", true))
			if got := h.lastCaption(); got == reproNothingPending || got == reproCancelledText {
				t.Fatalf("question swallowed as a stale reply: %q", got)
			}
		})
	}
}

func TestSpokenConfirmStale_OfferPrecedence(t *testing.T) {
	arm := func(t *testing.T) *spokenHarness {
		h := newSpokenHarness(t, true, spoken.ModeOn)
		h.say(spokenEvidencePlan("what is the meaning of life", true))
		if h.sess.agentOffer == nil {
			t.Fatal("offer not armed")
		}
		h.playOut()
		h.afterEchoGuard()
		h.sess.DrainOutbound()
		return h
	}
	t.Run("send-it-during-offer-is-refused-and-offer-dropped", func(t *testing.T) {
		h := arm(t)
		h.say(spokenEvidencePlan("send it", true))
		if got := h.reproPlayback(t); got != reproNothingPending {
			t.Fatalf("caption = %q", got)
		}
		if h.sess.agentOffer != nil || h.sent() != 0 {
			t.Fatalf("offer=%v sent=%d", h.sess.agentOffer, h.sent())
		}
	})
	t.Run("send-it-with-empty-plan-and-offer", func(t *testing.T) {
		h := arm(t)
		h.say(func() ProviderPlan { return ProviderPlan{Evidence: spokenEvidencePlan("send it", true)().Evidence} })
		if got := h.reproPlayback(t); got != reproNothingPending || h.sess.agentOffer != nil || h.sent() != 0 {
			t.Fatalf("caption=%q offer=%v sent=%d", got, h.sess.agentOffer, h.sent())
		}
	})
	t.Run("expired-offer-does-not-protect-stale-yes", func(t *testing.T) {
		h := arm(t)
		h.sess.mu.Lock()
		h.sess.spokenConfirm.staleNext = true
		h.sess.mu.Unlock()
		h.clk.Advance(noDispatchOfferTTL + time.Second)
		h.say(spokenEvidencePlan("yes", true))
		if got := h.reproPlayback(t); got != reproNothingPending || h.sess.agentOffer != nil || h.sent() != 0 {
			t.Fatalf("caption=%q offer=%v sent=%d", got, h.sess.agentOffer, h.sent())
		}
	})
	t.Run("current-offer-still-accepts-yes", func(t *testing.T) {
		h := arm(t)
		h.sess.mu.Lock()
		h.sess.spokenConfirm.staleNext = true
		h.sess.mu.Unlock()
		h.say(spokenEvidencePlan("yes", true))
		if got := h.reproPlayback(t); got != NoDispatchOfferAskText || h.sent() != 0 {
			t.Fatalf("caption=%q sent=%d", got, h.sent())
		}
	})
}

func TestSpokenConfirmStale_ActiveInboxConfirmKeepsYes(t *testing.T) {
	h := newSpokenHarness(t, true, spoken.ModeOn)
	requestAndReadback(t, h)
	// An unrelated turn consumes the pending request, then an Inbox
	// confirmation is asked.
	h.afterEchoGuard()
	h.say(spokenEvidencePlan("check my inbox", true))
	h.playOut()
	h.sess.mu.Lock()
	h.sess.recall.pendingInboxConfirm = &pendingInboxConfirm{Epoch: h.sess.epoch, AskedAt: h.clk.Now()}
	h.sess.spokenConfirm.staleNext = true
	h.sess.mu.Unlock()
	h.afterEchoGuard()
	h.sess.DrainOutbound()
	h.say(spokenEvidencePlan("yes", true))
	h.sess.mu.Lock()
	left := h.sess.recall.pendingInboxConfirm
	h.sess.mu.Unlock()
	if left != nil {
		t.Fatal("yes did not reach the Inbox confirmation handler")
	}
	if got := h.lastCaption(); got == reproNothingPending {
		t.Fatalf("yes was refused as stale: %q", got)
	}
	// "send it" never confirms an Inbox question and stays refused.
	h.sess.mu.Lock()
	h.sess.recall.pendingInboxConfirm = &pendingInboxConfirm{Epoch: h.sess.epoch, AskedAt: h.clk.Now()}
	h.sess.mu.Unlock()
	h.afterEchoGuard()
	h.reproExpectNoSend(t, "send it", reproNothingPending)
}

func TestSpokenConfirmStale_AudioUnavailableAndAway(t *testing.T) {
	for name, setup := range staleSetups {
		for _, phrase := range []string{"send it", "yes", "cancel"} {
			t.Run(name+"/unavailable/"+phrase, func(t *testing.T) {
				h := newSpokenHarness(t, true, spoken.ModeOn)
				setup(t, h)
				h.prov.mu.Lock()
				h.prov.synthHook = func(int) error { return errors.New("synthesis down") }
				h.prov.mu.Unlock()
				h.afterEchoGuard()
				h.sess.DrainOutbound()
				h.say(spokenEvidencePlan(phrase, true))
				want := reproNothingPending + " " + SpokenAudioUnavailableCaption
				if got := h.lastCaption(); got != want || strings.Count(got, SpokenAudioUnavailableCaption) != 1 {
					t.Fatalf("caption = %q, want %q", got, want)
				}
				for _, m := range h.sess.OutboundMessages() {
					if _, ok := m.(PlaybackStartMessage); ok {
						t.Fatal("playback started despite failed synthesis")
					}
				}
				if h.sent() != 0 || h.sess.agentOffer != nil || h.sess.SpokenPending() {
					t.Fatalf("sent=%d offer=%v pending=%v", h.sent(), h.sess.agentOffer, h.sess.SpokenPending())
				}
			})
			t.Run(name+"/away/"+phrase, func(t *testing.T) {
				h := newSpokenHarness(t, true, spoken.ModeOn)
				setup(t, h)
				h.sess.mu.Lock()
				h.sess.userPresent = false
				h.sess.mu.Unlock()
				h.afterEchoGuard()
				h.sess.DrainOutbound()
				h.say(spokenEvidencePlan(phrase, true))
				if got := h.lastCaption(); got != reproNothingPending {
					t.Fatalf("caption = %q, want the plain line with no status", got)
				}
				if h.sent() != 0 || h.sess.agentOffer != nil {
					t.Fatalf("sent=%d offer=%v", h.sent(), h.sess.agentOffer)
				}
			})
		}
	}
}

// A withdrawal word in a send proposal vetoes authorization in both modes; the
// only exception is a grounded "not" in ModeOn, which gets a readback and no
// send until confirmed.
func TestSpokenConfirmStale_WithdrawalWordInProposalNeverSends(t *testing.T) {
	cases := []string{
		"Tell Scout in Orbit the build passed, stop",
		"Tell Scout in Orbit the build passed, wait",
		"Tell Scout in Orbit the build passed, cancel",
		"Tell Scout in Orbit the build passed, no",
		"Tell Scout in Orbit the build passed, never mind",
		"Tell Scout in Orbit the build passed, don't",
		"Tell Scout in Orbit the build passed, not yet",
	}
	for _, mode := range []spoken.Mode{spoken.ModeOn, spoken.ModeOff} {
		for _, text := range cases {
			t.Run(fmt.Sprint(mode)+"/"+text, func(t *testing.T) {
				h := newSpokenHarness(t, true, mode)
				h.say(spokenSendPlan(text, true, "scout", "orbit", "the build passed"))
				if h.sent() != 0 || h.sess.SpokenPending() {
					t.Fatalf("sent=%d pending=%v (%+v)", h.sent(), h.sess.SpokenPending(), h.disp.SentDMs())
				}
				h.afterEchoGuard()
				h.reproExpectNoSend(t, "send it", reproNothingPending)
				if h.sent() != 0 {
					t.Fatalf("stale replay dispatched: %+v", h.disp.SentDMs())
				}
			})
		}
	}
}

func TestSpokenConfirmStale_GroundedNotReadbackOnlyInModeOn(t *testing.T) {
	const text = "Tell Scout in Orbit the build is not ready"
	plan := spokenSendPlan(text, true, "scout", "orbit", "the build is not ready")
	t.Run("ModeOn", func(t *testing.T) {
		h := newSpokenHarness(t, true, spoken.ModeOn)
		h.say(plan)
		if h.sent() != 0 || !h.sess.SpokenPending() {
			t.Fatalf("sent=%d pending=%v", h.sent(), h.sess.SpokenPending())
		}
	})
	t.Run("ModeOff", func(t *testing.T) {
		h := newSpokenHarness(t, true, spoken.ModeOff)
		h.say(plan)
		if h.sent() != 0 || h.sess.SpokenPending() {
			t.Fatalf("immediate send with a withdrawal word: sent=%d (%+v)", h.sent(), h.disp.SentDMs())
		}
	})
	t.Run("ModeOn-ungrounded-not", func(t *testing.T) {
		h := newSpokenHarness(t, true, spoken.ModeOn)
		h.say(spokenSendPlan("Tell Scout in Orbit the build passed, not now", true, "scout", "orbit", "the build passed"))
		if h.sent() != 0 || h.sess.SpokenPending() {
			t.Fatalf("sent=%d pending=%v", h.sent(), h.sess.SpokenPending())
		}
	})
}
