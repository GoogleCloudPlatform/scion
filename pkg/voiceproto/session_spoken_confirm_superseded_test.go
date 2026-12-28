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

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/spoken"
)

// assertPlainCaptionOnly verifies that the session emitted exactly one
// assistant caption matching wantText, with no "Audio unavailable." suffix,
// no playback, no audio frames, no session error, no dispatch, no pending
// spoken request, and no armed agent offer.
func assertPlainCaptionOnly(t *testing.T, h *spokenHarness, wantText string) {
	t.Helper()
	var captions []string
	for _, m := range h.sess.OutboundMessages() {
		switch mm := m.(type) {
		case CaptionUpdateMessage:
			if mm.Speaker == CaptionSpeakerAssistant {
				captions = append(captions, mm.Text)
			}
		case PlaybackStartMessage:
			t.Fatalf("unexpected playback started: %+v", mm)
		case SessionErrorMessage:
			t.Fatalf("unexpected session.error: %+v", mm)
		}
	}
	if len(captions) != 1 || captions[0] != wantText {
		t.Fatalf("assistant captions = %q, want [%q]", captions, wantText)
	}
	if strings.Contains(captions[0], SpokenAudioUnavailableCaption) {
		t.Fatalf("caption %q unexpectedly carries %q", captions[0], SpokenAudioUnavailableCaption)
	}
	if n := len(h.sess.OutboundFrames()); n != 0 {
		t.Fatalf("outbound audio frames = %d, want 0", n)
	}
	if h.sent() != 0 {
		t.Fatalf("dispatches = %d, want 0 (%+v)", h.sent(), h.disp.SentDMs())
	}
	if h.sess.SpokenPending() {
		t.Fatal("pending spoken request remained armed")
	}
	if h.sess.agentOffer != nil {
		t.Fatalf("unexpected agent offer armed: %+v", h.sess.agentOffer)
	}
}

// assertSilentNoEmission verifies that no assistant caption, playback, or
// audio frame was emitted and that no dispatch, pending request, or offer
// remains.
func assertSilentNoEmission(t *testing.T, h *spokenHarness, forbidden ...string) {
	t.Helper()
	for _, m := range h.sess.OutboundMessages() {
		switch mm := m.(type) {
		case CaptionUpdateMessage:
			if mm.Speaker == CaptionSpeakerAssistant {
				t.Fatalf("unexpected assistant caption: %q", mm.Text)
			}
			for _, f := range forbidden {
				if strings.Contains(mm.Text, f) {
					t.Fatalf("caption leaked %q: %q", f, mm.Text)
				}
			}
		case PlaybackStartMessage:
			t.Fatalf("unexpected playback started: %+v", mm)
		case SessionErrorMessage:
			t.Fatalf("unexpected session.error: %+v", mm)
		}
	}
	if n := len(h.sess.OutboundFrames()); n != 0 {
		t.Fatalf("outbound audio frames = %d, want 0", n)
	}
	if h.sent() != 0 {
		t.Fatalf("dispatches = %d, want 0 (%+v)", h.sent(), h.disp.SentDMs())
	}
	if h.sess.SpokenPending() {
		t.Fatal("pending spoken request remained armed")
	}
	if h.sess.agentOffer != nil {
		t.Fatalf("unexpected agent offer armed: %+v", h.sess.agentOffer)
	}
}

func TestSessionSpokenConfirm_SupersededCancelEmitsPlainCaptionOnce(t *testing.T) {
	triggers := []struct {
		name  string
		setup func(h *spokenHarness)
		fire  func(t *testing.T, h *spokenHarness)
	}{
		{
			name: "activity_update_audio_not_ready",
			setup: func(h *spokenHarness) {
				// Mirror claimPlayback=false where hub-side audioReady is false
				// and an activity.update{presence:active} bumps outputFence mid-synth.
				h.sess.mu.Lock()
				h.sess.audioReady = false
				h.sess.mu.Unlock()
			},
			fire: func(t *testing.T, h *spokenHarness) {
				if err := h.sess.HandleActivityUpdate(context.Background(), ActivityUpdateMessage{
					V:        ProtocolVersion,
					Type:     TypeActivityUpdate,
					Epoch:    h.epoch,
					Presence: PresenceActive,
				}); err != nil {
					t.Errorf("HandleActivityUpdate: %v", err)
				}
			},
		},
		{
			name: "output_fence_bump",
			fire: func(_ *testing.T, h *spokenHarness) {
				h.sess.mu.Lock()
				h.sess.outputFence++
				h.sess.mu.Unlock()
			},
		},
	}

	for _, tc := range triggers {
		t.Run(tc.name, func(t *testing.T) {
			h := newSpokenHarness(t, true, spoken.ModeOn)
			requestAndReadback(t, h)
			if tc.setup != nil {
				tc.setup(h)
			}
			beforeSynth := h.prov.synthCalls()
			h.prov.mu.Lock()
			h.prov.synthHook = func(n int) error {
				if n == beforeSynth+1 {
					tc.fire(t, h)
				}
				return nil
			}
			h.prov.mu.Unlock()

			h.afterEchoGuard()
			h.sess.DrainOutbound()
			h.say(spokenEvidencePlan("cancel", true))

			assertPlainCaptionOnly(t, h, SpokenCancelledText)
			if got := h.prov.synthCalls() - beforeSynth; got != 1 {
				t.Fatalf("synthesis calls = %d, want 1 (no retry)", got)
			}
		})
	}
}

func TestSessionSpokenConfirm_SupersededStaleFollowUpEmitsPlainCaptionOnce(t *testing.T) {
	triggers := []struct {
		name  string
		setup func(h *spokenHarness)
		fire  func(t *testing.T, h *spokenHarness)
	}{
		{
			name: "activity_update_audio_not_ready",
			setup: func(h *spokenHarness) {
				h.sess.mu.Lock()
				h.sess.audioReady = false
				h.sess.mu.Unlock()
			},
			fire: func(t *testing.T, h *spokenHarness) {
				if err := h.sess.HandleActivityUpdate(context.Background(), ActivityUpdateMessage{
					V:        ProtocolVersion,
					Type:     TypeActivityUpdate,
					Epoch:    h.epoch,
					Presence: PresenceActive,
				}); err != nil {
					t.Errorf("HandleActivityUpdate: %v", err)
				}
			},
		},
		{
			name: "output_fence_bump",
			fire: func(_ *testing.T, h *spokenHarness) {
				h.sess.mu.Lock()
				h.sess.outputFence++
				h.sess.mu.Unlock()
			},
		},
	}

	for _, phrase := range []string{"send it", "yes"} {
		for _, tc := range triggers {
			t.Run(phrase+"/"+tc.name, func(t *testing.T) {
				h := newSpokenHarness(t, true, spoken.ModeOn)
				requestAndReadback(t, h)
				h.reproExpectNoSend(t, "cancel", SpokenCancelledText)
				if tc.setup != nil {
					tc.setup(h)
				}
				beforeSynth := h.prov.synthCalls()
				h.prov.mu.Lock()
				h.prov.synthHook = func(n int) error {
					if n == beforeSynth+1 {
						tc.fire(t, h)
					}
					return nil
				}
				h.prov.mu.Unlock()

				h.afterEchoGuard()
				h.sess.DrainOutbound()
				h.say(spokenEvidencePlan(phrase, true))

				assertPlainCaptionOnly(t, h, SpokenNothingPendingText)
				if got := h.prov.synthCalls() - beforeSynth; got != 1 {
					t.Fatalf("synthesis calls = %d, want 1 (no retry)", got)
				}
			})
		}
	}
}

func TestSessionSpokenConfirm_SupersededReadbackStaysSilentAndInvalidates(t *testing.T) {
	const draftBody = "top secret launch code 9912"
	h := newSpokenHarness(t, true, spoken.ModeOn)
	h.prov.mu.Lock()
	h.prov.synthHook = func(n int) error {
		if n == 1 {
			h.sess.mu.Lock()
			h.sess.outputFence++
			h.sess.mu.Unlock()
		}
		return nil
	}
	h.prov.mu.Unlock()

	h.say(spokenSendPlan("Tell Scout in Atlas "+draftBody, true, "scout", "atlas", draftBody))

	assertSilentNoEmission(t, h, draftBody, "Scout", "Atlas")
	if h.prov.synthCalls() != 1 {
		t.Fatalf("synthesis calls = %d, want 1", h.prov.synthCalls())
	}
}

func TestSessionSpokenConfirm_SupersededStaleEpochAndRevokedStaySilent(t *testing.T) {
	cases := []struct {
		name string
		fire func(h *spokenHarness)
	}{
		{
			name: "stale_epoch",
			fire: func(h *spokenHarness) {
				h.sess.mu.Lock()
				h.sess.epoch++
				h.sess.mu.Unlock()
			},
		},
		{
			name: "revoked_closed",
			fire: func(h *spokenHarness) {
				h.sess.Close()
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newSpokenHarness(t, true, spoken.ModeOn)
			requestAndReadback(t, h)
			beforeSynth := h.prov.synthCalls()
			h.prov.mu.Lock()
			h.prov.synthHook = func(n int) error {
				if n == beforeSynth+1 {
					tc.fire(h)
				}
				return nil
			}
			h.prov.mu.Unlock()

			h.afterEchoGuard()
			h.sess.DrainOutbound()
			h.say(spokenEvidencePlan("cancel", true))

			assertSilentNoEmission(t, h)
		})
	}
}

func TestSessionSpokenConfirm_GateDeniedCancelKeepsAudioUnavailableStatus(t *testing.T) {
	h := newSpokenHarness(t, true, spoken.ModeOn)
	requestAndReadback(t, h)
	gateCalls := 0
	h.sess.SetPlaybackGate(func(context.Context) bool {
		gateCalls++
		return false
	})
	h.afterEchoGuard()
	h.sess.DrainOutbound()
	h.say(spokenEvidencePlan("cancel", true))

	want := SpokenCancelledText + " " + SpokenAudioUnavailableCaption
	var captions []string
	for _, m := range h.sess.OutboundMessages() {
		switch mm := m.(type) {
		case CaptionUpdateMessage:
			if mm.Speaker == CaptionSpeakerAssistant {
				captions = append(captions, mm.Text)
			}
		case PlaybackStartMessage:
			t.Fatalf("unexpected playback started: %+v", mm)
		}
	}
	if len(captions) != 1 || captions[0] != want {
		t.Fatalf("captions = %q, want [%q]", captions, want)
	}
	if gateCalls != 1 {
		t.Fatalf("gateCalls = %d, want 1", gateCalls)
	}
	if h.sent() != 0 || h.sess.SpokenPending() || h.sess.agentOffer != nil {
		t.Fatalf("sent=%d pending=%v offer=%v", h.sent(), h.sess.SpokenPending(), h.sess.agentOffer)
	}
}
