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
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

// TestProactiveScheduler_GateReasonParity pins, per gate, that EvaluateAndSpeak
// still refuses (returns false, zero provider calls) and records exactly the
// expected closed reason code.
func TestProactiveScheduler_GateReasonParity(t *testing.T) {
	ctx := context.Background()

	type tc struct {
		name   string
		setup  func(t *testing.T, h *parityHarness)
		reason ProactiveGateReason
	}
	cases := []tc{
		{"experiment_off", func(t *testing.T, h *parityHarness) {
			h.mu.Lock()
			h.expEnabled = false
			h.mu.Unlock()
		}, GateReasonExperimentOff},
		{"device_muted", func(t *testing.T, h *parityHarness) {
			perm, err := h.ps.GetDevicePermission(ctx, h.ownerID, h.installationID)
			require.NoError(t, err)
			perm.Muted = true
			_, err = h.ps.SaveDevicePermission(ctx, perm, perm.Revision)
			require.NoError(t, err)
		}, GateReasonDeviceMuted},
		{"device_announcements_off", func(t *testing.T, h *parityHarness) {
			perm, err := h.ps.GetDevicePermission(ctx, h.ownerID, h.installationID)
			require.NoError(t, err)
			perm.AllowAnnouncements = false
			_, err = h.ps.SaveDevicePermission(ctx, perm, perm.Revision)
			require.NoError(t, err)
		}, GateReasonDeviceUnknown},
		{"not_visible", func(t *testing.T, h *parityHarness) {
			vis := false
			require.NoError(t, h.rec.Session.HandleActivityUpdate(ctx, voiceproto.ActivityUpdateMessage{
				V: voiceproto.ProtocolVersion, Type: voiceproto.TypeActivityUpdate,
				Epoch: h.rec.Session.Epoch(), Presence: voiceproto.PresenceActive, Visible: &vis,
			}))
		}, GateReasonNotVisible},
		{"lease_released", func(t *testing.T, h *parityHarness) {
			_, _ = h.leaseCtrl.Release(ctx)
		}, GateReasonLeaseNotOwner},
	}
	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			h := newParityHarness(t, "gemini", false, "")
			h.seedUpdate("Build blocked", h.clock())
			h.advance(2 * time.Second)
			c.setup(t, h)

			require.False(t, h.sched.EvaluateAndSpeak(ctx))
			require.Equal(t, map[string]int64{c.reason.String(): 1}, h.sched.GateReasonCounts())
			calls, _, _ := h.mock.snapshot()
			require.Equal(t, 0, calls, "a refused gate must make zero provider calls")
		})
	}

	t.Run("foreground_busy_while_hesitating", func(t *testing.T) {
		h := newParityHarness(t, "gemini", false, "")
		h.seedUpdate("Build blocked", h.clock())
		hes := true
		require.NoError(t, h.rec.Session.HandleActivityUpdate(ctx, voiceproto.ActivityUpdateMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypeActivityUpdate,
			Epoch: h.rec.Session.Epoch(), Presence: voiceproto.PresenceActive, UserHesitating: &hes,
		}))
		h.advance(2 * time.Second)
		require.False(t, h.sched.EvaluateAndSpeak(ctx))
		require.Equal(t, map[string]int64{"foreground_busy": 1}, h.sched.GateReasonCounts())
	})

	t.Run("eligible_cycle_records_no_gate_reason", func(t *testing.T) {
		h := newParityHarness(t, "gemini", false, "")
		h.seedUpdate("Build blocked", h.clock())
		h.advance(2 * time.Second)
		require.True(t, h.sched.EvaluateAndSpeak(ctx))
		require.Empty(t, h.sched.GateReasonCounts())
	})
}
