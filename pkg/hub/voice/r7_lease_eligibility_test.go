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
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

// r7LeaseWatcher reads control frames from a WebSocket connection without
// setting per-call read deadlines, forwarding PlaybackLeaseMessage and
// AppReadinessAckMessage onto buffered channels.
type r7LeaseWatcher struct {
	leases chan voiceproto.PlaybackLeaseMessage
	acks   chan voiceproto.AppReadinessAckMessage
}

func startR7LeaseWatcher(conn *websocket.Conn) *r7LeaseWatcher {
	w := &r7LeaseWatcher{
		leases: make(chan voiceproto.PlaybackLeaseMessage, 32),
		acks:   make(chan voiceproto.AppReadinessAckMessage, 16),
	}
	go func() {
		for {
			msgType, raw, err := conn.ReadMessage()
			if err != nil {
				return
			}
			if msgType != websocket.TextMessage {
				continue
			}
			var env struct {
				Type voiceproto.MessageType `json:"type"`
			}
			if json.Unmarshal(raw, &env) != nil {
				continue
			}
			switch env.Type {
			case voiceproto.TypePlaybackLease:
				var ls voiceproto.PlaybackLeaseMessage
				if json.Unmarshal(raw, &ls) == nil {
					w.leases <- ls
				}
			case voiceproto.TypeAppReadinessAck:
				var ack voiceproto.AppReadinessAckMessage
				if json.Unmarshal(raw, &ack) == nil {
					w.acks <- ack
				}
			}
		}
	}()
	return w
}

func (w *r7LeaseWatcher) waitLeaseOwner(wantOwner bool, timeout time.Duration) (voiceproto.PlaybackLeaseMessage, bool) {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case ls := <-w.leases:
			if ls.Owner == wantOwner {
				return ls, true
			}
		case <-timer.C:
			return voiceproto.PlaybackLeaseMessage{}, false
		}
	}
}

func (w *r7LeaseWatcher) waitAck(timeout time.Duration) (voiceproto.AppReadinessAckMessage, bool) {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case ack := <-w.acks:
		return ack, true
	case <-timer.C:
		return voiceproto.AppReadinessAckMessage{}, false
	}
}

// TestR7_PartialActivityUpdate_UsesCurrentSessionEligibility verifies that
// partial activity.update(active) messages use the session's current eligibility
// (visible && audio_ready) rather than reverting to stale session.hello values:
//   - Both fields omitted after downgrade cannot passively reclaim the lease.
//   - One-field omissions (visible omitted with audio_ready=true after visible
//     downgrade; audio_ready omitted with visible=true after audio downgrade)
//     cannot passively reclaim the lease.
//   - Explicit valid recovery (visible=true, audio_ready=true) reclaims cleanly.
func TestR7_PartialActivityUpdate_UsesCurrentSessionEligibility(t *testing.T) {
	visTrue := true
	visFalse := false
	audTrue := true
	audFalse := false

	type subcase struct {
		name               string
		downgradeTab1      func(t *testing.T, conn1 *websocket.Conn, watch1 *r7LeaseWatcher, epoch uint64)
		sendUpdate         func(epoch uint64) voiceproto.ActivityUpdateMessage
		wantPassiveReclaim bool
	}

	cases := []subcase{
		{
			name: "both_omitted_after_audio_downgrade_cannot_reclaim",
			downgradeTab1: func(t *testing.T, conn1 *websocket.Conn, watch1 *r7LeaseWatcher, epoch uint64) {
				writeLeaseWSControl(t, conn1, voiceproto.AppReadinessMessage{
					V: voiceproto.ProtocolVersion, Type: voiceproto.TypeAppReadiness,
					Epoch: epoch, Seq: 1, Visible: &visTrue, AudioReady: &audFalse, MicState: voiceproto.MicStateOff,
				})
				ack, ok := watch1.waitAck(1 * time.Second)
				require.True(t, ok, "expected app.readiness.ack")
				require.False(t, ack.Ready)

				writeLeaseWSControl(t, conn1, voiceproto.ActivityUpdateMessage{
					V: voiceproto.ProtocolVersion, Type: voiceproto.TypeActivityUpdate,
					Epoch: epoch, Presence: voiceproto.PresenceActive,
					Visible: &visTrue, AudioReady: &audFalse,
				})
			},
			sendUpdate: func(epoch uint64) voiceproto.ActivityUpdateMessage {
				return voiceproto.ActivityUpdateMessage{
					V: voiceproto.ProtocolVersion, Type: voiceproto.TypeActivityUpdate,
					Epoch: epoch, Presence: voiceproto.PresenceActive,
				}
			},
			wantPassiveReclaim: false,
		},
		{
			name: "both_omitted_after_app_readiness_only_downgrade_cannot_reclaim",
			downgradeTab1: func(t *testing.T, conn1 *websocket.Conn, watch1 *r7LeaseWatcher, epoch uint64) {
				writeLeaseWSControl(t, conn1, voiceproto.AppReadinessMessage{
					V: voiceproto.ProtocolVersion, Type: voiceproto.TypeAppReadiness,
					Epoch: epoch, Seq: 1, Visible: &visTrue, AudioReady: &audFalse, MicState: voiceproto.MicStateOff,
				})
				ack, ok := watch1.waitAck(1 * time.Second)
				require.True(t, ok, "expected app.readiness.ack")
				require.False(t, ack.Ready)
			},
			sendUpdate: func(epoch uint64) voiceproto.ActivityUpdateMessage {
				return voiceproto.ActivityUpdateMessage{
					V: voiceproto.ProtocolVersion, Type: voiceproto.TypeActivityUpdate,
					Epoch: epoch, Presence: voiceproto.PresenceActive,
				}
			},
			wantPassiveReclaim: false,
		},
		{
			name: "one_field_omission_visible_omitted_with_audio_ready_true_cannot_reclaim",
			downgradeTab1: func(t *testing.T, conn1 *websocket.Conn, watch1 *r7LeaseWatcher, epoch uint64) {
				// Downgrade visible to false while audio_ready remains true.
				writeLeaseWSControl(t, conn1, voiceproto.AppReadinessMessage{
					V: voiceproto.ProtocolVersion, Type: voiceproto.TypeAppReadiness,
					Epoch: epoch, Seq: 1, Visible: &visFalse, AudioReady: &audTrue, MicState: voiceproto.MicStateOff,
				})
				rel, ok := watch1.waitLeaseOwner(false, 1*time.Second)
				require.True(t, ok, "expected Tab 1 lease release when visible=false")
				require.Equal(t, "released", rel.Reason)
				ack, ok := watch1.waitAck(1 * time.Second)
				require.True(t, ok, "expected app.readiness.ack")
				require.False(t, ack.Ready)
			},
			sendUpdate: func(epoch uint64) voiceproto.ActivityUpdateMessage {
				// Visible is omitted (nil); AudioReady is explicitly true.
				return voiceproto.ActivityUpdateMessage{
					V: voiceproto.ProtocolVersion, Type: voiceproto.TypeActivityUpdate,
					Epoch: epoch, Presence: voiceproto.PresenceActive,
					AudioReady: &audTrue,
				}
			},
			wantPassiveReclaim: false,
		},
		{
			name: "one_field_omission_audio_ready_omitted_with_visible_true_cannot_reclaim",
			downgradeTab1: func(t *testing.T, conn1 *websocket.Conn, watch1 *r7LeaseWatcher, epoch uint64) {
				// Downgrade audio_ready to false while visible remains true.
				writeLeaseWSControl(t, conn1, voiceproto.AppReadinessMessage{
					V: voiceproto.ProtocolVersion, Type: voiceproto.TypeAppReadiness,
					Epoch: epoch, Seq: 1, Visible: &visTrue, AudioReady: &audFalse, MicState: voiceproto.MicStateOff,
				})
				ack, ok := watch1.waitAck(1 * time.Second)
				require.True(t, ok, "expected app.readiness.ack")
				require.False(t, ack.Ready)

				writeLeaseWSControl(t, conn1, voiceproto.ActivityUpdateMessage{
					V: voiceproto.ProtocolVersion, Type: voiceproto.TypeActivityUpdate,
					Epoch: epoch, Presence: voiceproto.PresenceActive,
					Visible: &visTrue, AudioReady: &audFalse,
				})
			},
			sendUpdate: func(epoch uint64) voiceproto.ActivityUpdateMessage {
				// AudioReady is omitted (nil); Visible is explicitly true.
				return voiceproto.ActivityUpdateMessage{
					V: voiceproto.ProtocolVersion, Type: voiceproto.TypeActivityUpdate,
					Epoch: epoch, Presence: voiceproto.PresenceActive,
					Visible: &visTrue,
				}
			},
			wantPassiveReclaim: false,
		},
		{
			name: "explicit_valid_recovery_reclaims_cleanly",
			downgradeTab1: func(t *testing.T, conn1 *websocket.Conn, watch1 *r7LeaseWatcher, epoch uint64) {
				// Downgrade both visible and audio_ready to false.
				writeLeaseWSControl(t, conn1, voiceproto.AppReadinessMessage{
					V: voiceproto.ProtocolVersion, Type: voiceproto.TypeAppReadiness,
					Epoch: epoch, Seq: 1, Visible: &visFalse, AudioReady: &audFalse, MicState: voiceproto.MicStateOff,
				})
				rel, ok := watch1.waitLeaseOwner(false, 1*time.Second)
				require.True(t, ok, "expected Tab 1 lease release when visible=false")
				require.Equal(t, "released", rel.Reason)
				ack, ok := watch1.waitAck(1 * time.Second)
				require.True(t, ok, "expected app.readiness.ack")
				require.False(t, ack.Ready)
			},
			sendUpdate: func(epoch uint64) voiceproto.ActivityUpdateMessage {
				return voiceproto.ActivityUpdateMessage{
					V: voiceproto.ProtocolVersion, Type: voiceproto.TypeActivityUpdate,
					Epoch: epoch, Presence: voiceproto.PresenceActive,
					Visible: &visTrue, AudioReady: &audTrue,
				}
			},
			wantPassiveReclaim: true,
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			cs := newLeaseTestStore(t)
			deps := newContinuityTestDeps()
			cfg := DefaultConfig()
			cfg.ProviderMode = ProviderModeSimulator
			cfg.ContinuityStore = cs
			cfg.HubInstanceID = "hub-r7-fix"
			cfg.PlaybackLeaseTTL = 15 * time.Second
			cfg.PlaybackLeaseRenewInterval = 40 * time.Millisecond
			cfg.RecheckInterval = 10 * time.Minute
			cfg.ProactiveUpdatesEnabled = func() bool { return true }
			ts := httptest.NewServer(NewHandler(deps, cfg))
			defer ts.Close()

			userID := uuid.NewString()

			// 1. Tab 1 connects with Visible=true, AudioReady=true, ClaimPlayback=true -> owns lease gen 1.
			conn1 := dialExtVoiceWS(t, ts, userID, SubprotocolV1Ext, SubprotocolV1)
			defer func() { _ = conn1.Close() }()
			hello1 := readinessHello(
				voiceproto.CapabilityContinuity,
				voiceproto.CapabilityProactive,
				voiceproto.CapabilityAppReadinessV1,
				voiceproto.CapabilityAppReadinessAckV1,
			)
			hello1.DeviceID = "vd_r7_tab1"
			hello1.ClaimPlayback = true
			writeLeaseWSControl(t, conn1, hello1)
			ready1 := readLeaseUntilType[voiceproto.SessionReadyMessage](t, conn1, voiceproto.TypeSessionReady)
			require.NotNil(t, ready1.PlaybackOwner)
			require.True(t, *ready1.PlaybackOwner)
			watch1 := startR7LeaseWatcher(conn1)

			// 2. Downgrade Tab 1 eligibility per subcase.
			tc.downgradeTab1(t, conn1, watch1, ready1.Epoch)

			// 3. Tab 2 connects and takes over the lease (gen 2), then hides to release it.
			conn2 := dialExtVoiceWS(t, ts, userID, SubprotocolV1Ext, SubprotocolV1)
			defer func() { _ = conn2.Close() }()
			hello2 := readinessHello(voiceproto.CapabilityContinuity, voiceproto.CapabilityProactive)
			hello2.DeviceID = "vd_r7_tab2"
			hello2.ClaimPlayback = true
			writeLeaseWSControl(t, conn2, hello2)
			ready2 := readLeaseUntilType[voiceproto.SessionReadyMessage](t, conn2, voiceproto.TypeSessionReady)
			require.NotNil(t, ready2.PlaybackOwner)
			require.True(t, *ready2.PlaybackOwner)
			watch2 := startR7LeaseWatcher(conn2)

			// Drain Tab 1's lease-loss notification if it still held the lease before Tab 2 took over.
			_, _ = watch1.waitLeaseOwner(false, 250*time.Millisecond)

			// Tab 2 hides -> releases lease so no tab holds it.
			writeLeaseWSControl(t, conn2, voiceproto.ActivityUpdateMessage{
				V: voiceproto.ProtocolVersion, Type: voiceproto.TypeActivityUpdate,
				Epoch: ready2.Epoch, Presence: voiceproto.PresenceBackground,
				Visible: &visFalse, AudioReady: &audFalse,
			})
			relMsg, sawRel := watch2.waitLeaseOwner(false, 1*time.Second)
			require.True(t, sawRel, "Tab 2 must observe lease release on hide")
			require.Equal(t, "released", relMsg.Reason)

			// Confirm Tab 1 does not prematurely reclaim before the test update.
			_, premature := watch1.waitLeaseOwner(true, 180*time.Millisecond)
			require.False(t, premature, "Tab 1 must not passively reclaim before test update")

			// 4. Send the single test activity.update(active) and observe passive reclaim behavior.
			writeLeaseWSControl(t, conn1, tc.sendUpdate(ready1.Epoch))

			reclaimMsg, reclaimed := watch1.waitLeaseOwner(true, 300*time.Millisecond)
			statusAfter, err := cs.GetPlaybackLeaseStatus(ctx, userID, "vd_r7_tab1")
			require.NoError(t, err)

			if tc.wantPassiveReclaim {
				require.True(t, reclaimed, "%s: expected Tab 1 to passively reclaim lease", tc.name)
				require.True(t, reclaimMsg.Owner)
				require.Equal(t, "claimed", reclaimMsg.Reason)
				require.False(t, statusAfter.ActiveElsewhere)
				require.Equal(t, reclaimMsg.Generation, statusAfter.Generation)
				valid, err := cs.VerifyPlaybackLease(ctx, userID, "vd_r7_tab1", reclaimMsg.Generation)
				require.NoError(t, err)
				require.True(t, valid)
			} else {
				require.False(t, reclaimed, "%s: Tab 1 must NOT passively reclaim lease", tc.name)
				valid, err := cs.VerifyPlaybackLease(ctx, userID, "vd_r7_tab1", statusAfter.Generation)
				require.NoError(t, err)
				require.False(t, valid, "%s: Tab 1 must not hold DB playback lease", tc.name)
			}
		})
	}
}

// TestR7_LegacySubprotocolV1_PassiveAttach_PreservesUseWithoutStealingActiveOwner
// verifies that legacy SubprotocolV1 passive attach (lease.go:142) preserves
// supported legacy single-tab use when no active owner exists, while never
// stealing active ownership from an existing eligible owner.
func TestR7_LegacySubprotocolV1_PassiveAttach_PreservesUseWithoutStealingActiveOwner(t *testing.T) {
	ctx := context.Background()

	t.Run("vacant_lease_allows_legacy_single_tab_claim", func(t *testing.T) {
		cs := newLeaseTestStore(t)
		userID := uuid.NewString()
		cont, err := cs.AttachOrCreateContinuation(ctx, userID, "", "vd_legacy_solo", "hub-1", time.Hour)
		require.NoError(t, err)
		lc := newPlaybackLeaseController(cs, userID, "vd_legacy_solo", "vi_legacy", cont.Continuation.ID, "hub-1", 15*time.Second, time.Now, nil, nil)

		owner, gen, degraded := lc.InitOnHello(ctx, false /* extNegotiated */, false /* claimPlayback */, false /* visible */, false /* audioReady */)
		require.True(t, owner, "legacy single-tab client must acquire vacant lease")
		require.Equal(t, int64(1), gen)
		require.False(t, degraded)
	})

	t.Run("existing_eligible_owner_not_stolen_by_legacy_controller_attach", func(t *testing.T) {
		cs := newLeaseTestStore(t)
		userID := uuid.NewString()
		contExt, err := cs.AttachOrCreateContinuation(ctx, userID, "", "vd_ext_owner", "hub-1", time.Hour)
		require.NoError(t, err)
		extCtrl := newPlaybackLeaseController(cs, userID, "vd_ext_owner", "vi_ext", contExt.Continuation.ID, "hub-1", 15*time.Second, time.Now, nil, nil)

		ownerExt, genExt, degradedExt := extCtrl.InitOnHello(ctx, true, true, true, true)
		require.True(t, ownerExt)
		require.Equal(t, int64(1), genExt)
		require.False(t, degradedExt)

		// Legacy SubprotocolV1 client attaches passively while ext owner holds active lease.
		contLegacy, err := cs.AttachOrCreateContinuation(ctx, userID, "", "vd_legacy_peer", "hub-1", time.Hour)
		require.NoError(t, err)
		legacyCtrl := newPlaybackLeaseController(cs, userID, "vd_legacy_peer", "vi_legacy", contLegacy.Continuation.ID, "hub-1", 15*time.Second, time.Now, nil, nil)

		ownerLegacy, genLegacy, degradedLegacy := legacyCtrl.InitOnHello(ctx, false, false, false, false)
		require.False(t, ownerLegacy, "legacy passive attach must NOT steal active ownership from eligible owner")
		require.Equal(t, genExt, genLegacy)
		require.False(t, degradedLegacy)

		// Legacy client must also not passively reclaim while not eligible.
		reclaimed, _ := legacyCtrl.TryPassiveReclaim(ctx)
		require.False(t, reclaimed)

		// Existing eligible owner retains live DB lease at unchanged generation.
		ok, lostNow, verifyGen, reason := extCtrl.VerifyForSynthesis(ctx)
		require.True(t, ok, "existing eligible owner must retain synthesis lease (reason=%s)", reason)
		require.False(t, lostNow)
		require.Equal(t, genExt, verifyGen)
	})

	t.Run("live_ws_legacy_v1_attach_preserves_legacy_session_without_stealing_ext_owner", func(t *testing.T) {
		cs := newLeaseTestStore(t)
		deps := newContinuityTestDeps()
		cfg := DefaultConfig()
		cfg.ProviderMode = ProviderModeSimulator
		cfg.ContinuityStore = cs
		cfg.HubInstanceID = "hub-r7-legacy"
		cfg.PlaybackLeaseTTL = 15 * time.Second
		cfg.PlaybackLeaseRenewInterval = 40 * time.Millisecond
		cfg.RecheckInterval = 10 * time.Minute
		ts := httptest.NewServer(NewHandler(deps, cfg))
		defer ts.Close()

		userID := uuid.NewString()

		// 1. Eligible SubprotocolV1Ext owner connects and claims lease gen 1.
		extConn := dialExtVoiceWS(t, ts, userID, SubprotocolV1Ext, SubprotocolV1)
		defer func() { _ = extConn.Close() }()
		extHello := readinessHello(voiceproto.CapabilityContinuity, voiceproto.CapabilityProactive)
		extHello.DeviceID = "vd_ext_owner"
		extHello.ClaimPlayback = true
		writeLeaseWSControl(t, extConn, extHello)
		extReady := readLeaseUntilType[voiceproto.SessionReadyMessage](t, extConn, voiceproto.TypeSessionReady)
		require.NotNil(t, extReady.PlaybackOwner)
		require.True(t, *extReady.PlaybackOwner)
		require.Equal(t, int64(1), extReady.PlaybackLeaseGeneration)
		extWatch := startR7LeaseWatcher(extConn)

		// 2. Legacy SubprotocolV1 client connects passively (no ext fields).
		legacyConn := dialExtVoiceWS(t, ts, userID, SubprotocolV1)
		defer func() { _ = legacyConn.Close() }()
		require.Equal(t, SubprotocolV1, legacyConn.Subprotocol())
		writeLeaseWSControl(t, legacyConn, voiceproto.SessionHelloMessage{
			V:          voiceproto.ProtocolVersion,
			Type:       voiceproto.TypeSessionHello,
			ClientKind: voiceproto.ClientKindWeb,
			Audio:      voiceproto.DefaultAudioFormat(),
		})
		legacyReady := readLeaseUntilType[voiceproto.SessionReadyMessage](t, legacyConn, voiceproto.TypeSessionReady)
		require.NotZero(t, legacyReady.Epoch, "legacy SubprotocolV1 session must still complete handshake")

		// 3. Existing eligible owner must NOT lose its lease over 250ms (6+ renew ticks).
		_, lost := extWatch.waitLeaseOwner(false, 250*time.Millisecond)
		require.False(t, lost, "existing eligible owner must not be preempted by legacy SubprotocolV1 attach")

		st, err := cs.GetPlaybackLeaseStatus(ctx, userID, "vd_ext_owner")
		require.NoError(t, err)
		require.Equal(t, int64(1), st.Generation)
		require.False(t, st.ActiveElsewhere)
		valid, err := cs.VerifyPlaybackLease(ctx, userID, "vd_ext_owner", 1)
		require.NoError(t, err)
		require.True(t, valid)
	})
}
