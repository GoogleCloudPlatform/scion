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
	reproCancelledText    = "Okay, I didn't send it."
	reproNothingPending   = "There's nothing waiting to send. I didn't send anything this time."
	reproRetargetReadback = "To Scout in Orbit. Message \u2014 ship it. " + SpokenInstructionsText
	reproRetargetBody     = "ship it"
)

// reproPlayback requires the last turn to have produced real scripted speech: a
// non-cue playback stream with frames, and audio frames on the wire. It then
// completes the simulated playback acks and returns the spoken caption, so a
// caption without speech fails.
func (h *spokenHarness) reproPlayback(t *testing.T) string {
	t.Helper()
	var start *PlaybackStartMessage
	for _, m := range h.sess.OutboundMessages() {
		if ps, ok := m.(PlaybackStartMessage); ok {
			ps := ps
			start = &ps
		}
	}
	if start == nil {
		t.Fatal("caption without scripted playback: no playback stream started")
	}
	if start.Kind == PlaybackKindCue {
		t.Fatalf("playback is a nonverbal cue, not speech (kind=%q)", start.Kind)
	}
	if start.TotalFrames <= 0 || len(h.sess.OutboundFrames()) == 0 {
		t.Fatalf("playback has no audio frames: total=%d", start.TotalFrames)
	}
	return h.playOut() // acks every frame, completes, returns the caption
}

func (h *spokenHarness) reproExpectNoSend(t *testing.T, phrase, wantCaption string) {
	t.Helper()
	before := h.sent()
	h.afterEchoGuard()
	h.sess.DrainOutbound()
	h.say(spokenEvidencePlan(phrase, true))
	if got := h.sent(); got != before {
		t.Fatalf("%q dispatched: sent %d -> %d (%+v)", phrase, before, got, h.disp.SentDMs())
	}
	if h.sess.SpokenPending() {
		t.Fatalf("%q left a pending request", phrase)
	}
	if h.sess.agentOffer != nil && wantCaption == reproNothingPending {
		t.Fatalf("%q armed an agent offer", phrase)
	}
	if got := h.reproPlayback(t); got != wantCaption {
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
	if got := h.reproPlayback(t); got != "Sent to Scout in Atlas." {
		t.Fatalf("receipt = %q", got)
	}
	// Stale replay of the confirmation does not re-dispatch.
	h.reproExpectNoSend(t, "send it", reproNothingPending)
}

func TestSpokenConfirmRepro_CancelThenSendItDispatchesNothing(t *testing.T) {
	for _, word := range []string{"cancel", "never mind", "no"} {
		t.Run(word, func(t *testing.T) {
			h := newSpokenHarness(t, true, spoken.ModeOn)
			requestAndReadback(t, h)
			h.reproExpectNoSend(t, word, reproCancelledText)
			h.reproExpectNoSend(t, "send it", reproNothingPending)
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
			h.reproExpectNoSend(t, "send it", reproNothingPending)
			// The refusal arms no agent offer, so a following "yes" is refused too.
			h.reproExpectNoSend(t, "yes", reproNothingPending)
		})
	}
}

func TestSpokenConfirmRepro_YesAsFirstUtteranceAfterExpiryDispatchesNothing(t *testing.T) {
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
			before := h.sent()
			h.afterEchoGuard()
			h.sess.DrainOutbound()
			h.say(spokenEvidencePlan("yes", true))
			if h.sent() != before || h.sess.SpokenPending() {
				t.Fatalf("first yes after expiry: sent=%d pending=%v", h.sent(), h.sess.SpokenPending())
			}
			if got := h.reproPlayback(t); got != reproNothingPending {
				t.Fatalf("first yes caption = %q, want %q", got, reproNothingPending)
			}
		})
	}
}

func TestSpokenConfirmRepro_CancelAfterExpiryIsNotACancellation(t *testing.T) {
	h := newSpokenHarness(t, true, spoken.ModeOn)
	requestAndReadback(t, h)
	h.clk.Advance(DefaultDraftTTL + time.Second)
	// Expiry is decided before cancellation: the user never "cancels" an
	// expired request.
	h.reproExpectNoSend(t, "cancel", reproNothingPending)
	if c := h.sess.spokenConfirm.counters.Cancellations; c != 0 {
		t.Fatalf("Cancellations = %d, want 0", c)
	}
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
	if got := h.reproPlayback(t); got != "Sent to Scout in Orbit." {
		t.Fatalf("receipt = %q", got)
	}
	h.reproExpectNoSend(t, "send it", reproNothingPending)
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
	h.reproExpectNoSend(t, "send it", reproNothingPending)
	h.reproExpectNoSend(t, "yes", reproNothingPending)
}

func TestSpokenConfirmRepro_GenuineAgentOfferStillAcceptsYes(t *testing.T) {
	h := newSpokenHarness(t, true, spoken.ModeOn)
	// A stale confirmation is refused with no offer; an unrelated request then
	// arms a genuine offer, and a bare "yes" only asks for recipient and wording.
	h.reproExpectNoSend(t, "send it", reproNothingPending)
	h.afterEchoGuard()
	h.sess.DrainOutbound()
	h.say(spokenEvidencePlan("what is the meaning of life", true))
	if h.sess.agentOffer == nil {
		t.Fatal("unrelated request did not arm an agent offer")
	}
	h.playOut()
	h.afterEchoGuard()
	h.sess.DrainOutbound()
	h.say(spokenEvidencePlan("yes", true))
	if got := h.reproPlayback(t); got != NoDispatchOfferAskText {
		t.Fatalf("yes caption = %q, want %q", got, NoDispatchOfferAskText)
	}
	if n := h.sent(); n != 0 {
		t.Fatalf("dispatches = %d", n)
	}
}
