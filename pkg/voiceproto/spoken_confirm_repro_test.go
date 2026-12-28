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
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/spoken"
)

// Synthetic cancel/expiry/retarget reproducers for ptone/scion#13039. They run
// against the in-memory simulator dispatcher and a scripted provider: no live
// model calls and no real sends. Each test records the actual dispatch
// target/body, the audible outcome (assistant caption) and the pending state.

const (
	// Truth-pins of current behavior on main (d0d0bcf9); see the #13039 notes.
	reproCancelAfterExpiryText  = SpokenCancelledText
	reproStaleSendAfterExpiry   = "I can\u2019t help with that directly. Would you like me to ask an agent?"
	reproStaleYesAfterExpiry    = "Nothing was sent. Who should I ask, and what should the message say?"
	reproRetargetReadback       = "To Scout in Orbit. Message \u2014 ship it. " + SpokenInstructionsText
	reproRetargetBody           = "ship it"
	reproStaleReplayAfterSendIt = reproStaleSendAfterExpiry
)

func (h *spokenHarness) reproExpectNoSend(t *testing.T, phrase, wantCaption string) {
	t.Helper()
	before := h.sent()
	h.afterEchoGuard()
	h.say(spokenEvidencePlan(phrase, true))
	if got := h.sent(); got != before {
		t.Fatalf("%q dispatched: sent %d -> %d (%+v)", phrase, before, got, h.disp.SentDMs())
	}
	if h.sess.SpokenPending() {
		t.Fatalf("%q left a pending request", phrase)
	}
	if got := h.lastCaption(); got != wantCaption {
		t.Fatalf("%q caption = %q, want %q", phrase, got, wantCaption)
	}
}

func TestSpokenConfirmRepro_PositiveControlDispatchesOnceToExactTarget(t *testing.T) {
	h := newSpokenHarness(t, true, spoken.ModeOn)
	requestAndReadback(t, h)
	h.afterEchoGuard()
	h.say(spokenEvidencePlan("send it", true))
	dms := h.disp.SentDMs()
	if len(dms) != 1 {
		t.Fatalf("dispatches = %d, want 1", len(dms))
	}
	if dms[0].Recipient != "scout-atlas" || dms[0].Project != "Atlas" || dms[0].Body != "the build passed" {
		t.Fatalf("dispatch = %+v", dms[0])
	}
	if got := h.lastCaption(); got != "Sent to Scout in Atlas." {
		t.Fatalf("receipt = %q", got)
	}
	// Stale replay of the confirmation does not re-dispatch.
	h.reproExpectNoSend(t, "send it", reproStaleReplayAfterSendIt)
}

func TestSpokenConfirmRepro_CancelThenSendItDispatchesNothing(t *testing.T) {
	for _, word := range []string{"cancel", "never mind", "no"} {
		t.Run(word, func(t *testing.T) {
			h := newSpokenHarness(t, true, spoken.ModeOn)
			requestAndReadback(t, h)
			h.reproExpectNoSend(t, word, SpokenCancelledText)
			h.reproExpectNoSend(t, "send it", reproStaleSendAfterExpiry)
			if n := h.sent(); n != 0 {
				t.Fatalf("dispatches = %d", n)
			}
		})
	}
}

func TestSpokenConfirmRepro_ExpiryThenSendItDispatchesNothing(t *testing.T) {
	for _, sweep := range []bool{false, true} {
		name := "lazy"
		if sweep {
			name = "swept"
		}
		t.Run(name, func(t *testing.T) {
			h := newSpokenHarness(t, true, spoken.ModeOn)
			requestAndReadback(t, h)
			h.clk.Advance(DefaultDraftTTL + time.Second)
			if sweep {
				h.sess.SweepExpiredDrafts()
			}
			// Truth-pin: the expired confirmation is dropped silently into normal
			// planning, so the user hears the generic no-answer line and is never
			// told the request expired.
			h.reproExpectNoSend(t, "send it", reproStaleSendAfterExpiry)
			h.reproExpectNoSend(t, "yes", reproStaleYesAfterExpiry)
		})
	}
}

func TestSpokenConfirmRepro_CancelAfterExpiryStillSaysCancelled(t *testing.T) {
	h := newSpokenHarness(t, true, spoken.ModeOn)
	requestAndReadback(t, h)
	h.clk.Advance(DefaultDraftTTL + time.Second)
	// Truth-pin of a current defect: Cancel is decided before expiry, so the
	// user hears "Okay, I didn't send it." for a request that had already
	// expired, rather than a "nothing is waiting" line.
	h.reproExpectNoSend(t, "cancel", reproCancelAfterExpiryText)
}

func TestSpokenConfirmRepro_RetargetSendsOnlyToReplacement(t *testing.T) {
	h := newSpokenHarness(t, true, spoken.ModeOn)
	requestAndReadback(t, h) // draft A: scout-atlas
	h.afterEchoGuard()
	h.say(spokenSendPlan("Tell Scout in Orbit ship it", true, "scout", "orbit", reproRetargetBody)) // draft B
	if h.sent() != 0 {
		t.Fatalf("retarget dispatched %d", h.sent())
	}
	if got := h.playOut(); got != reproRetargetReadback {
		t.Fatalf("readback = %q, want %q", got, reproRetargetReadback)
	}
	h.afterEchoGuard()
	h.say(spokenEvidencePlan("send it", true))
	dms := h.disp.SentDMs()
	if len(dms) != 1 {
		t.Fatalf("dispatches = %d, want 1", len(dms))
	}
	if dms[0].Recipient != "scout-orbit" || dms[0].Project != "Orbit" || dms[0].Body != reproRetargetBody {
		t.Fatalf("dispatch = %+v, want only the replacement target", dms[0])
	}
	if got := h.lastCaption(); got != "Sent to Scout in Orbit." {
		t.Fatalf("receipt = %q", got)
	}
	h.reproExpectNoSend(t, "send it", reproStaleReplayAfterSendIt)
	for _, dm := range h.disp.SentDMs() {
		if dm.Recipient == "scout-atlas" {
			t.Fatalf("superseded target received %+v", dm)
		}
	}
}

func TestSpokenConfirmRepro_ReconnectCrossingPendingWindowDispatchesNothing(t *testing.T) {
	h := newSpokenHarness(t, true, spoken.ModeOn)
	requestAndReadback(t, h)
	h.sess.mu.Lock()
	h.sess.clearActiveDraftsOnReconnectLocked()
	h.sess.mu.Unlock()
	if h.sess.SpokenPending() {
		t.Fatal("pending survived reconnect")
	}
	h.reproExpectNoSend(t, "send it", reproStaleSendAfterExpiry)
	h.reproExpectNoSend(t, "yes", reproStaleYesAfterExpiry)
}
