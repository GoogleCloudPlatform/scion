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

//go:build !no_sqlite

package voice

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

// wireReadiness builds the exact JSON a browser emits for app.readiness and
// decodes it through the production decoder, so scenarios exercise the wire
// path rather than constructing structs directly.
func wireReadiness(t *testing.T, epoch uint64, visible, audioReady bool, mic string) voiceproto.AppReadinessMessage {
	t.Helper()
	raw := []byte(`{"v":1,"type":"app.readiness","epoch":` + itoa(epoch) +
		`,"visible":` + boolJSON(visible) + `,"audio_ready":` + boolJSON(audioReady) +
		`,"mic_state":"` + mic + `"}`)
	msg, err := voiceproto.UnmarshalMessage(raw)
	require.NoError(t, err)
	return msg.(voiceproto.AppReadinessMessage)
}

func itoa(v uint64) string {
	if v == 0 {
		return "0"
	}
	var b []byte
	for v > 0 {
		b = append([]byte{byte('0' + v%10)}, b...)
		v /= 10
	}
	return string(b)
}

func boolJSON(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

func newReadinessHarness(t *testing.T, provider string) *parityHarness {
	t.Helper()
	h := newParityHarnessCaps(t, provider, false, "", []string{voiceproto.CapabilityAppReadinessV1})
	require.True(t, h.rec.Session.AppReadinessNegotiated())
	return h
}

// renewEvery5s advances the fake clock to total, renewing readiness and the
// playback lease every 5s like a foreground browser would.
func (h *parityHarness) renewEvery5s(t *testing.T, total time.Duration) {
	t.Helper()
	ctx := context.Background()
	var elapsed time.Duration
	for elapsed+5*time.Second <= total {
		h.advance(5 * time.Second)
		elapsed += 5 * time.Second
		lost, _, _ := h.leaseCtrl.Renew(ctx)
		require.False(t, lost)
		require.NoError(t, h.rec.Session.HandleAppReadiness(wireReadiness(t, h.rec.Session.Epoch(), true, true, "mic_off")))
	}
	h.advance(total - elapsed)
}

func (h *parityHarness) requireSpokeOnce(t *testing.T) {
	t.Helper()
	require.True(t, h.sched.EvaluateAndSpeak(context.Background()))
	starts, _, _, frames := countSpeechOutbound(h.rec.Session.DrainOutboundOrdered())
	require.Equal(t, 1, starts)
	require.Greater(t, frames, 0)
	calls, _, _ := h.mock.snapshot()
	require.Equal(t, 1, calls)
}

func (h *parityHarness) requireRefusedSilently(t *testing.T) {
	t.Helper()
	require.False(t, h.sched.EvaluateAndSpeak(context.Background()))
	starts, _, _, frames := countOutboundKinds(h.rec.Session.DrainOutboundOrdered())
	require.Zero(t, starts)
	require.Zero(t, frames)
	calls, _, _ := h.mock.snapshot()
	require.Zero(t, calls, "refusal must happen before synthesis")
}

func activityUpdate(h *parityHarness, mod func(*voiceproto.ActivityUpdateMessage)) voiceproto.ActivityUpdateMessage {
	m := voiceproto.ActivityUpdateMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeActivityUpdate,
		Epoch: h.rec.Session.Epoch(), Presence: voiceproto.PresenceActive,
		MicState: voiceproto.MicStateOff,
	}
	if mod != nil {
		mod(&m)
	}
	return m
}

func TestAppReadiness_QuietMicOffPlayback(t *testing.T) {
	for _, prov := range []string{"openai", "gemini"} {
		for _, at := range []time.Duration{16 * time.Second, 39 * time.Second, 65 * time.Second} {
			t.Run(prov+"/"+at.String(), func(t *testing.T) {
				h := newReadinessHarness(t, prov)
				h.renewEvery5s(t, at)
				h.seedUpdate("Synthetic build finished", h.clock())
				require.False(t, h.rec.Session.CheckIdleTimeout())
				h.requireSpokeOnce(t)
			})
		}
	}
}

func TestAppReadiness_FrozenClientWithPongsOnlyIsRefused(t *testing.T) {
	h := newReadinessHarness(t, "openai")
	// Pongs never reach the session; the page simply stops sending readiness.
	for i := 0; i < 7; i++ {
		h.advance(5 * time.Second)
		lost, _, _ := h.leaseCtrl.Renew(context.Background())
		require.False(t, lost)
	}
	h.advance(4 * time.Second)
	h.seedUpdate("Synthetic build finished", h.clock())
	require.False(t, h.rec.Session.CheckIdleTimeout())
	h.requireRefusedSilently(t)

	// Fresh proof restores eligibility without any other activity.
	require.NoError(t, h.rec.Session.HandleAppReadiness(wireReadiness(t, h.rec.Session.Epoch(), true, true, "mic_off")))
	h.requireSpokeOnce(t)
}

func TestAppReadiness_ActivityUpdateCannotRefreshReadiness(t *testing.T) {
	h := newReadinessHarness(t, "gemini")
	require.NoError(t, h.rec.Session.HandleAppReadiness(wireReadiness(t, h.rec.Session.Epoch(), true, true, "mic_off")))
	h.advance(10 * time.Second)
	require.NoError(t, h.rec.Session.HandleActivityUpdate(context.Background(), activityUpdate(h, nil)))
	h.advance(10 * time.Second)
	h.seedUpdate("Synthetic build finished", h.clock())
	// Readiness is 20s old; fresh activity (10s old) must not stand in for it.
	h.requireRefusedSilently(t)
}

func TestAppReadiness_PriorEpochRefusedUntilCurrentEpochSignal(t *testing.T) {
	ctx := context.Background()
	h := newReadinessHarness(t, "openai")
	oldEpoch := h.rec.Session.Epoch()
	require.NoError(t, h.rec.Session.HandleAppReadiness(wireReadiness(t, oldEpoch, true, true, "mic_off")))

	// Reconnect: new epoch, readiness state is dropped.
	h.rec.Session.BeginTransportConnect()
	_, err := h.rec.Session.HandleHello(ctx, voiceproto.SessionHelloMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello,
		ClientKind: voiceproto.ClientKindWeb, Audio: voiceproto.DefaultAudioFormat(),
		Capabilities: []string{voiceproto.CapabilityContinuity, voiceproto.CapabilityProactive, voiceproto.CapabilityAppReadinessV1},
		DeviceID:     h.deviceID, InstallationID: h.installationID, Visible: true, AudioReady: true,
	})
	require.NoError(t, err)
	require.Greater(t, h.rec.Session.Epoch(), oldEpoch)
	_ = h.rec.Session.DrainOutboundOrdered()

	h.advance(2 * time.Second)
	h.seedUpdate("Synthetic build finished", h.clock())
	h.requireRefusedSilently(t)

	require.Error(t, h.rec.Session.HandleAppReadiness(wireReadiness(t, oldEpoch, true, true, "mic_off")))
	_ = h.rec.Session.DrainOutboundOrdered()
	h.requireRefusedSilently(t)

	require.NoError(t, h.rec.Session.HandleAppReadiness(wireReadiness(t, h.rec.Session.Epoch(), true, true, "mic_off")))
	h.requireSpokeOnce(t)
}

func TestAppReadiness_HiddenOrAudioLossStopsRenewal(t *testing.T) {
	cases := map[string]struct{ visible, audio bool }{
		"hidden":     {false, true},
		"audio_lost": {true, false},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			h := newReadinessHarness(t, "openai")
			h.renewEvery5s(t, 10*time.Second)
			// Negative signal withdraws eligibility immediately.
			require.NoError(t, h.rec.Session.HandleAppReadiness(wireReadiness(t, h.rec.Session.Epoch(), c.visible, c.audio, "mic_off")))
			h.advance(2 * time.Second)
			h.seedUpdate("Synthetic build finished", h.clock())
			h.requireRefusedSilently(t)

			// Returning requires fresh proof: activity.update alone is not enough.
			vis, aud := true, true
			require.NoError(t, h.rec.Session.HandleActivityUpdate(context.Background(), activityUpdate(h, func(m *voiceproto.ActivityUpdateMessage) {
				m.Visible, m.AudioReady = &vis, &aud
			})))
			h.advance(2 * time.Second)
			h.requireRefusedSilently(t)

			require.NoError(t, h.rec.Session.HandleAppReadiness(wireReadiness(t, h.rec.Session.Epoch(), true, true, "mic_off")))
			h.requireSpokeOnce(t)
		})
	}
}

func TestAppReadiness_MicActiveDoesNotRenew(t *testing.T) {
	h := newReadinessHarness(t, "openai")
	require.NoError(t, h.rec.Session.HandleAppReadiness(wireReadiness(t, h.rec.Session.Epoch(), true, true, "on_device")))
	require.True(t, h.rec.Session.ProactiveForegroundSnapshot().LastReadiness.IsZero())
}

func TestAppReadiness_ItemAccessDenialAndRevocation(t *testing.T) {
	ctx := context.Background()
	t.Run("denied_before_synthesis", func(t *testing.T) {
		h := newReadinessHarness(t, "openai")
		h.renewEvery5s(t, 39*time.Second)
		h.mu.Lock()
		h.accessResult = SourceAccessResult{Allowed: false}
		h.mu.Unlock()
		h.seedUpdate("Synthetic build finished", h.clock())
		h.requireRefusedSilently(t)
		// Item denial alone does not disturb the connection or readiness.
		snap := h.rec.Session.ProactiveForegroundSnapshot()
		require.True(t, snap.Connected)
		require.False(t, snap.LastReadiness.IsZero())
	})
	t.Run("revoked_at_final_recheck", func(t *testing.T) {
		h := newReadinessHarness(t, "openai")
		h.renewEvery5s(t, 39*time.Second)
		u := h.seedUpdate("Synthetic build finished", h.clock())
		h.mu.Lock()
		h.onVerifyAccess = func(callNum int, _ *store.VoiceProactiveUpdate) {
			if callNum >= 1 { // takes effect from the next verification (the final recheck)
				h.mu.Lock()
				h.accessResult = SourceAccessResult{Allowed: false}
				h.mu.Unlock()
			}
		}
		h.mu.Unlock()
		require.False(t, h.sched.EvaluateAndSpeak(ctx))
		h.mu.Lock()
		require.GreaterOrEqual(t, h.verifyCalls, 2, "final recheck must have run")
		h.mu.Unlock()
		starts, _, _, frames := countOutboundKinds(h.rec.Session.DrainOutboundOrdered())
		require.Zero(t, starts)
		require.Zero(t, frames)
		got, err := h.ps.GetUpdate(ctx, h.ownerID, u.ID)
		require.NoError(t, err)
		require.NotEqual(t, store.VoiceProactiveStatusSpoken, got.DeliveryStatus)
	})
}

func TestAppReadiness_TrueIdleStillExpiresAt300s(t *testing.T) {
	h := newReadinessHarness(t, "openai")
	before := h.rec.Session.ProactiveForegroundSnapshot().LastActivity
	var total time.Duration
	for total < 295*time.Second {
		h.advance(5 * time.Second)
		total += 5 * time.Second
		require.NoError(t, h.rec.Session.HandleAppReadiness(wireReadiness(t, h.rec.Session.Epoch(), true, true, "mic_off")))
		require.False(t, h.rec.Session.CheckIdleTimeout(), "no idle expiry before 300s at +%s", total)
	}
	require.Equal(t, before, h.rec.Session.ProactiveForegroundSnapshot().LastActivity, "readiness never writes lastActivity")
	h.advance(5 * time.Second)
	require.NoError(t, h.rec.Session.HandleAppReadiness(wireReadiness(t, h.rec.Session.Epoch(), true, true, "mic_off")))
	require.True(t, h.rec.Session.CheckIdleTimeout(), "idle expiry fires at 300s despite renewal")
}

func TestAppReadiness_MixedVersionControls(t *testing.T) {
	t.Run("old_browser_new_hub_keeps_activity_freshness", func(t *testing.T) {
		h := newParityHarness(t, "openai", false, "") // hello does not offer app_readiness_v1
		require.False(t, h.rec.Session.AppReadinessNegotiated())
		require.False(t, h.rec.Session.ProactiveForegroundSnapshot().ReadinessRequired)
		h.advance(35 * time.Second)
		require.NoError(t, h.rec.Session.HandleActivityUpdate(context.Background(), activityUpdate(h, nil)))
		h.advance(4 * time.Second)
		h.seedUpdate("Synthetic build finished", h.clock())
		h.requireSpokeOnce(t)
	})
	t.Run("old_browser_new_hub_stale_activity_still_refused", func(t *testing.T) {
		h := newParityHarness(t, "openai", false, "")
		h.advance(39 * time.Second)
		h.seedUpdate("Synthetic build finished", h.clock())
		h.requireRefusedSilently(t)
	})
	t.Run("new_browser_old_hub_gets_no_grant", func(t *testing.T) {
		// An old Hub never echoes app_readiness_v1; model it as a session that
		// did not enable proactive, which must not grant it either.
		h := newParityHarness(t, "openai", false, "")
		sess := h.rec.Session
		sess.SetProactiveAllowed(false)
		ready, err := sess.HandleHello(context.Background(), voiceproto.SessionHelloMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello,
			ClientKind: voiceproto.ClientKindWeb, Audio: voiceproto.DefaultAudioFormat(),
			Capabilities: []string{voiceproto.CapabilityProactive, voiceproto.CapabilityAppReadinessV1},
			Visible:      true, AudioReady: true,
		})
		require.NoError(t, err)
		require.False(t, slices.Contains(ready.Capabilities, voiceproto.CapabilityAppReadinessV1))
		require.ErrorIs(t, sess.HandleAppReadiness(wireReadiness(t, sess.Epoch(), true, true, "mic_off")), voiceproto.ErrAppReadinessNotNegotiated)
	})
}
