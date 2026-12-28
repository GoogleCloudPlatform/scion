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

//go:build !no_sqlite

package voice

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

// Synthetic, offline coverage of the proactive wake -> scheduler gate reason
// codes that proactive_gate_sched_test.go does not already pin: connection,
// presence, readiness (both modes), foreground, lease, quiet hours and device
// identity. Expected codes are literal wire strings, never derived from the
// code under test.

const reasonCoverageSummary = "Build blocked for Atlas confidential"

func reasonHarness(t *testing.T, caps ...string) *parityHarness {
	t.Helper()
	h := newParityHarnessCaps(t, "gemini", false, "", caps)
	h.seedUpdate(reasonCoverageSummary, h.clock())
	h.advance(2 * time.Second)
	return h
}

// requireOnlyGate asserts EvaluateAndSpeak refused with exactly one recorded
// reason code, made zero provider calls and emitted no outbound audio, and that
// the recorded evidence contains none of the seeded message content.
func requireOnlyGate(t *testing.T, h *parityHarness, code string) {
	t.Helper()
	require.False(t, h.sched.EvaluateAndSpeak(context.Background()))
	counts := h.sched.GateReasonCounts()
	require.Equal(t, map[string]int64{code: 1}, counts)
	calls, _, _ := h.mock.snapshot()
	require.Zero(t, calls, "a refused gate must make zero provider calls")
	requireNoContentLeak(t, counts)
}

func requireNoContentLeak(t *testing.T, counts map[string]int64) {
	t.Helper()
	raw, err := json.Marshal(counts)
	require.NoError(t, err)
	for _, needle := range []string{reasonCoverageSummary, "Build", "Atlas", "confidential", "vi_laptop_1", "vd_tab_1"} {
		require.NotContains(t, string(raw), needle)
	}
}

func TestProactiveReasonCoverage_PreCandidateGates(t *testing.T) {
	ctx := context.Background()
	min := func(v int) *int { return &v }

	cases := []struct {
		name  string
		caps  []string
		setup func(t *testing.T, h *parityHarness)
		code  string
	}{
		{"not_connected", nil, func(t *testing.T, h *parityHarness) {
			h.rec.Session.Disconnect()
		}, "not_connected"},
		{"away", nil, func(t *testing.T, h *parityHarness) {
			require.NoError(t, h.rec.Session.HandleActivityUpdate(ctx, activityUpdate(h, func(m *voiceproto.ActivityUpdateMessage) {
				m.Presence = voiceproto.PresenceAway
			})))
		}, "away"},
		{"not_audio_ready", nil, func(t *testing.T, h *parityHarness) {
			ar := false
			require.NoError(t, h.rec.Session.HandleActivityUpdate(ctx, activityUpdate(h, func(m *voiceproto.ActivityUpdateMessage) {
				m.AudioReady = &ar
			})))
		}, "not_audio_ready"},
		{"readiness_stale_activity_lapsed", nil, func(t *testing.T, h *parityHarness) {
			// Activity reported once, then silence for longer than the lease TTL.
			require.NoError(t, h.rec.Session.HandleActivityUpdate(ctx, activityUpdate(h, nil)))
			h.advance(16 * time.Second)
		}, "readiness_stale"},
		{"readiness_stale_never_received", []string{voiceproto.CapabilityAppReadinessV1}, func(t *testing.T, h *parityHarness) {
			// Mic-off with app.readiness negotiated requires a receipt; none arrived.
			require.NoError(t, h.rec.Session.HandleActivityUpdate(ctx, activityUpdate(h, nil)))
		}, "readiness_stale"},
		{"readiness_stale_receipt_expired", []string{voiceproto.CapabilityAppReadinessV1}, func(t *testing.T, h *parityHarness) {
			require.NoError(t, h.rec.Session.HandleActivityUpdate(ctx, activityUpdate(h, nil)))
			require.NoError(t, h.rec.Session.HandleAppReadiness(wireReadiness(t, h.rec.Session.Epoch(), true, true, "mic_off")))
			h.advance(16 * time.Second)
			// Activity alone must not stand in for a fresh readiness receipt.
			require.NoError(t, h.rec.Session.HandleActivityUpdate(ctx, activityUpdate(h, nil)))
		}, "readiness_stale"},
		{"lease_degraded", nil, func(t *testing.T, h *parityHarness) {
			h.leaseCtrl.mu.Lock()
			h.leaseCtrl.degraded = true
			h.leaseCtrl.mu.Unlock()
		}, "lease_degraded"},
		{"lease_verify_failed_taken_over", nil, func(t *testing.T, h *parityHarness) {
			other := newPlaybackLeaseController(h.cs, h.ownerID, "vd_other", "vi_other", "", "hub-2", 15*time.Second, h.clock, nil, nil)
			ok, _, err := other.Claim(ctx, true)
			require.NoError(t, err)
			require.True(t, ok)
		}, "lease_verify_failed"},
		{"quiet_hours_valid_window", nil, func(t *testing.T, h *parityHarness) {
			cur := h.clock().UTC().Hour()*60 + h.clock().UTC().Minute()
			start, end := (cur+1440-30)%1440, (cur+30)%1440
			setPrefs(t, h, func(p *store.VoiceProactivePreferences) {
				p.QuietHoursEnabled = true
				p.QuietTimezone = "UTC"
				p.QuietStartMinute = min(start)
				p.QuietEndMinute = min(end)
			})
		}, "quiet_hours"},
		{"device_unknown", nil, func(t *testing.T, h *parityHarness) {
			h.sched.installationID = ""
		}, "device_unknown"},
	}
	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			h := reasonHarness(t, c.caps...)
			c.setup(t, h)
			requireOnlyGate(t, h, c.code)
		})
	}

	t.Run("foreground_busy_before_quiet_gate_elapses", func(t *testing.T) {
		h := newParityHarness(t, "gemini", false, "")
		h.seedUpdate(reasonCoverageSummary, h.clock())
		// No clock advance: the foreground has not been clear for QuietGate yet.
		requireOnlyGate(t, h, "foreground_busy")
	})

	t.Run("quiet_hours_outside_window_does_not_gate", func(t *testing.T) {
		h := reasonHarness(t)
		cur := h.clock().UTC().Hour()*60 + h.clock().UTC().Minute()
		setPrefs(t, h, func(p *store.VoiceProactivePreferences) {
			p.QuietHoursEnabled = true
			p.QuietTimezone = "UTC"
			p.QuietStartMinute = min((cur + 120) % 1440)
			p.QuietEndMinute = min((cur + 180) % 1440)
		})
		require.True(t, h.sched.EvaluateAndSpeak(ctx))
		require.Empty(t, h.sched.GateReasonCounts())
	})
}

// TestProactiveReasonCoverage_DistinctReasonsNeverConflated drives several
// different refusals through one scheduler and requires each to land in its own
// counter.
func TestProactiveReasonCoverage_DistinctReasonsNeverConflated(t *testing.T) {
	ctx := context.Background()
	h := reasonHarness(t)

	_, _ = h.leaseCtrl.Release(ctx)
	require.False(t, h.sched.EvaluateAndSpeak(ctx))
	require.False(t, h.sched.EvaluateAndSpeak(ctx))

	owner, _, err := h.leaseCtrl.Claim(ctx, true)
	require.NoError(t, err)
	require.True(t, owner)
	h.leaseCtrl.mu.Lock()
	h.leaseCtrl.degraded = true
	h.leaseCtrl.mu.Unlock()
	require.False(t, h.sched.EvaluateAndSpeak(ctx))

	h.leaseCtrl.mu.Lock()
	h.leaseCtrl.degraded = false
	h.leaseCtrl.mu.Unlock()
	h.sched.installationID = ""
	require.False(t, h.sched.EvaluateAndSpeak(ctx))

	counts := h.sched.GateReasonCounts()
	require.Equal(t, int64(2), counts["lease_not_owner"])
	require.Equal(t, int64(1), counts["lease_degraded"])
	require.Equal(t, int64(1), counts["device_unknown"])
	require.Len(t, counts, 3)
	requireNoContentLeak(t, counts)
}

// TestProactiveReasonCoverage_PostGateRefusalsRecordNoGateReason documents a
// gap against ptone/scion#12978: refusals after the pre-candidate gates (no
// candidate, muted agent, disallowed category, source-access denial) return
// false without recording any reason code. The test pins the current fail-closed
// behaviour (no speech, no provider call, no content in evidence); when those
// decision points gain codes, update the expected maps to the new literals.
func TestProactiveReasonCoverage_PostGateRefusalsRecordNoGateReason(t *testing.T) {
	ctx := context.Background()

	refused := func(t *testing.T, h *parityHarness) {
		t.Helper()
		require.False(t, h.sched.EvaluateAndSpeak(ctx))
		require.Empty(t, h.sched.GateReasonCounts(), "gap: no content-free reason is recorded here")
		calls, _, _ := h.mock.snapshot()
		require.Zero(t, calls)
	}

	t.Run("no_candidate", func(t *testing.T) {
		h := newParityHarness(t, "gemini", false, "")
		h.advance(2 * time.Second)
		refused(t, h)
	})
	t.Run("muted_agent_suppression", func(t *testing.T) {
		h := reasonHarness(t)
		setPrefs(t, h, func(p *store.VoiceProactivePreferences) {
			p.MutedAgentIDs = []string{h.agentID}
		})
		refused(t, h)
	})
	t.Run("category_not_allowed", func(t *testing.T) {
		h := reasonHarness(t)
		setPrefs(t, h, func(p *store.VoiceProactivePreferences) {
			p.AllowedCategories = []string{"category_that_matches_nothing"}
		})
		refused(t, h)
	})
	t.Run("source_access_lost", func(t *testing.T) {
		h := reasonHarness(t)
		h.mu.Lock()
		h.accessResult.Allowed = false
		h.mu.Unlock()
		refused(t, h)
	})
}
