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
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/ent/voiceproactiverateevent"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

// gateFaultStore injects store read failures at the system boundary.
type gateFaultStore struct {
	ProactiveStore
	failPrefs, failPerm, failRate bool
}

func (f *gateFaultStore) GetPreferences(ctx context.Context, owner string) (*store.VoiceProactivePreferences, error) {
	if f.failPrefs {
		return nil, errors.New("injected")
	}
	return f.ProactiveStore.GetPreferences(ctx, owner)
}

func (f *gateFaultStore) GetDevicePermission(ctx context.Context, owner, inst string) (*store.VoiceDevicePermission, error) {
	if f.failPerm {
		return nil, errors.New("injected")
	}
	return f.ProactiveStore.GetDevicePermission(ctx, owner, inst)
}

func (f *gateFaultStore) CheckRateBudget(ctx context.Context, owner string) (bool, error) {
	if f.failRate {
		return false, errors.New("injected")
	}
	return f.ProactiveStore.CheckRateBudget(ctx, owner)
}

func setPrefs(t *testing.T, h *parityHarness, mut func(*store.VoiceProactivePreferences)) {
	t.Helper()
	p, err := h.ps.GetPreferences(context.Background(), h.ownerID)
	require.NoError(t, err)
	mut(p)
	_, err = h.ps.SavePreferences(context.Background(), p, p.Revision)
	require.NoError(t, err)
}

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
		{"announcements_off", func(t *testing.T, h *parityHarness) {
			perm, err := h.ps.GetDevicePermission(ctx, h.ownerID, h.installationID)
			require.NoError(t, err)
			perm.AllowAnnouncements = false
			_, err = h.ps.SaveDevicePermission(ctx, perm, perm.Revision)
			require.NoError(t, err)
		}, GateReasonAnnouncementsOff},
		{"account_disabled", func(t *testing.T, h *parityHarness) {
			setPrefs(t, h, func(p *store.VoiceProactivePreferences) { p.Enabled = false })
		}, GateReasonAccountDisabled},
		{"cards_only", func(t *testing.T, h *parityHarness) {
			setPrefs(t, h, func(p *store.VoiceProactivePreferences) { p.DeliveryMode = store.VoiceProactiveDeliveryCardsOnly })
		}, GateReasonCardsOnly},
		{"quiet_hours_invalid_timezone_fail_closed", func(t *testing.T, h *parityHarness) {
			setPrefs(t, h, func(p *store.VoiceProactivePreferences) {
				p.QuietHoursEnabled = true
				p.QuietTimezone = "Not/AZone"
			})
		}, GateReasonQuietHours},
		{"preferences_unavailable", func(t *testing.T, h *parityHarness) {
			h.sched.store = &gateFaultStore{ProactiveStore: h.sched.store, failPrefs: true}
		}, GateReasonPreferencesUnavailable},
		{"device_permission_unavailable", func(t *testing.T, h *parityHarness) {
			h.sched.store = &gateFaultStore{ProactiveStore: h.sched.store, failPerm: true}
		}, GateReasonDevicePermissionUnavailable},
		{"rate_budget_unavailable", func(t *testing.T, h *parityHarness) {
			h.sched.store = &gateFaultStore{ProactiveStore: h.sched.store, failRate: true}
		}, GateReasonRateBudgetUnavailable},
		{"rate_limited", func(t *testing.T, h *parityHarness) {
			_, gen, _ := h.leaseCtrl.Status()
			_, err := h.client.VoiceProactiveRateEvent.Create().
				SetOwnerUserID(uuid.MustParse(h.ownerID)).
				SetKind(voiceproactiverateevent.KindSingleUpdate).
				SetLeaseGeneration(gen).
				SetClaimedAtMs(time.Now().UTC().UnixMilli() - 10_000).
				Save(ctx)
			require.NoError(t, err)
		}, GateReasonRateLimited},
		{"proactive_not_granted", func(t *testing.T, h *parityHarness) {
			// A connected session that never negotiated the proactive capability.
			sess := voiceproto.NewSession(h.mock.provider, nil, voiceproto.SessionConfig{
				SessionID: "vs_gate_nogrant", UserID: h.ownerID, Clock: h.clock,
			})
			sess.SetExtSubprotocol(true)
			sess.SetProactiveAllowed(true)
			_, err := sess.HandleHello(ctx, voiceproto.SessionHelloMessage{
				V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello,
				ClientKind: voiceproto.ClientKindWeb, Audio: voiceproto.DefaultAudioFormat(),
				Capabilities: []string{voiceproto.CapabilityContinuity},
				DeviceID:     h.deviceID, InstallationID: h.installationID,
				Visible: true, AudioReady: true, ClaimPlayback: true,
			})
			require.NoError(t, err)
			h.rec.Session = sess
		}, GateReasonNotGranted},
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
