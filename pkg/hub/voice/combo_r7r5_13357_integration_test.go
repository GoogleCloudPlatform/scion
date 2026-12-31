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

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

// TestCombo_R7_R5_13357_HubWS_LeaseRecoveryAndMuteEnforcement verifies the
// end-to-end Hub WebSocket composition of R7 (app.readiness downgrade, omitted
// activity.update(active) non-reclaim, valid explicit recovery) + R5 R3
// (ProactiveStore device mute enforcement on automatic delivery vs allowed
// signalled manual Play).
func TestCombo_R7_R5_13357_HubWS_LeaseRecoveryAndMuteEnforcement(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	ps := entadapter.NewVoiceProactiveStore(client)
	cs := entadapter.NewVoiceContinuityStore(client)

	userID := uuid.NewString()
	install1 := "vi_combo_tab1"
	install2 := "vi_combo_tab2"
	now := time.Now().UTC().Truncate(time.Microsecond)

	// Configure ProactiveStore preferences + muted device permissions so initial
	// connect does not auto-speak while we test R7 lease downgrade/recovery + R5 mute.
	_, err := ps.SavePreferences(ctx, &store.VoiceProactivePreferences{
		OwnerUserID:       userID,
		Enabled:           true,
		DeliveryMode:      store.VoiceProactiveDeliverySpoken,
		ProjectScope:      store.VoiceProactiveProjectScopeAll,
		AgentScope:        store.VoiceProactiveAgentScopeAllInProjects,
		AllowedCategories: store.DefaultVoiceProactiveCategories(),
	}, 0)
	require.NoError(t, err)
	for _, inst := range []string{install1, install2} {
		_, err = ps.SaveDevicePermission(ctx, &store.VoiceDevicePermission{
			OwnerUserID:        userID,
			InstallationID:     inst,
			DeviceLabel:        "Combo Workstation",
			AllowAnnouncements: true,
			Muted:              true,
		}, 0)
		require.NoError(t, err)
	}

	replyMsgID := uuid.NewString()
	prov := newR5FixCountingProvider(2)
	deps := newR5FixHubDeps(false, []ResolvedReply{
		{
			ReplyID:       uuid.NewString(),
			SenderAgentID: uuid.NewString(),
			Incoming: voiceproto.IncomingReply{
				MessageID:          replyMsgID,
				SourceKey:          "message:" + replyMsgID,
				ReplyToMessageID:   uuid.NewString(),
				Sender:             "alpha",
				Project:            "proj-one",
				Summary:            "Build passed on combo check.",
				FrameCount:         2,
				ParentVerified:     true,
				ParentLabel:        "build",
				SensitivityChecked: true,
				CreatedAt:          now.Add(-30 * time.Second),
			},
		},
	})
	cfg := DefaultConfig()
	cfg.ProviderMode = ProviderModeSimulator
	cfg.SessionFactory = func(sessionID string, sessCfg voiceproto.SessionConfig) *voiceproto.Session {
		sessCfg.SessionID = sessionID
		return voiceproto.NewSession(prov, voiceproto.NewSimDispatcher(nil), sessCfg)
	}
	cfg.ContinuityStore = cs
	cfg.ProactiveStore = ps
	cfg.HubInstanceID = "hub-combo-r7r5"
	cfg.PlaybackLeaseTTL = 15 * time.Second
	cfg.PlaybackLeaseRenewInterval = 40 * time.Millisecond
	cfg.RecheckInterval = 10 * time.Minute
	cfg.ProactiveUpdatesEnabled = func() bool { return true }

	ts := httptest.NewServer(NewHandler(deps, cfg))
	defer ts.Close()

	visTrue, visFalse := true, false
	audTrue, audFalse := true, false

	// 1. Tab 1 connects with Visible=true, AudioReady=true, ClaimPlayback=true -> owns lease gen 1.
	conn1 := dialExtVoiceWS(t, ts, userID, SubprotocolV1Ext, SubprotocolV1)
	defer func() { _ = conn1.Close() }()
	hello1 := readinessHello(
		voiceproto.CapabilityContinuity,
		voiceproto.CapabilityProactive,
		voiceproto.CapabilityAppReadinessV1,
		voiceproto.CapabilityAppReadinessAckV1,
		voiceproto.CapabilityPlayRetryV1,
	)
	hello1.DeviceID = "vd_combo_tab1"
	hello1.InstallationID = install1
	hello1.ClaimPlayback = true
	writeLeaseWSControl(t, conn1, hello1)
	ready1 := readLeaseUntilType[voiceproto.SessionReadyMessage](t, conn1, voiceproto.TypeSessionReady)
	require.NotNil(t, ready1.PlaybackOwner)
	require.True(t, *ready1.PlaybackOwner)

	// Confirm muted Tab 1 received 0 automatic synth calls on initial connect.
	time.Sleep(120 * time.Millisecond)
	require.Equal(t, int64(0), prov.synthCalls.Load(), "muted Tab 1 must make 0 automatic synth calls")

	watch1 := startR7LeaseWatcher(conn1)

	// 2. Tab 1 loses audio output via app.readiness(audio_ready=false).
	writeLeaseWSControl(t, conn1, voiceproto.AppReadinessMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeAppReadiness,
		Epoch: ready1.Epoch, Seq: 1, Visible: &visTrue, AudioReady: &audFalse, MicState: voiceproto.MicStateOff,
	})
	ack1, ok := watch1.waitAck(1 * time.Second)
	require.True(t, ok, "expected app.readiness.ack")
	require.False(t, ack1.Ready)

	// 3. Tab 2 connects (muted) and takes lease gen 2, then hides to vacate lease.
	conn2 := dialExtVoiceWS(t, ts, userID, SubprotocolV1Ext, SubprotocolV1)
	defer func() { _ = conn2.Close() }()
	hello2 := readinessHello(voiceproto.CapabilityContinuity, voiceproto.CapabilityProactive)
	hello2.DeviceID = "vd_combo_tab2"
	hello2.InstallationID = install2
	hello2.ClaimPlayback = true
	writeLeaseWSControl(t, conn2, hello2)
	ready2 := readLeaseUntilType[voiceproto.SessionReadyMessage](t, conn2, voiceproto.TypeSessionReady)
	require.NotNil(t, ready2.PlaybackOwner)
	require.True(t, *ready2.PlaybackOwner)
	watch2 := startR7LeaseWatcher(conn2)

	_, _ = watch1.waitLeaseOwner(false, 500*time.Millisecond)

	// Tab 2 hides -> releases lease.
	writeLeaseWSControl(t, conn2, voiceproto.ActivityUpdateMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeActivityUpdate,
		Epoch: ready2.Epoch, Presence: voiceproto.PresenceBackground,
		Visible: &visFalse, AudioReady: &audFalse,
	})
	relMsg, sawRel := watch2.waitLeaseOwner(false, 1*time.Second)
	require.True(t, sawRel)
	require.Equal(t, "released", relMsg.Reason)

	// 4. R7 invariant: Tab 1 sends omitted activity.update(active) -> MUST NOT reclaim lease.
	writeLeaseWSControl(t, conn1, voiceproto.ActivityUpdateMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeActivityUpdate,
		Epoch: ready1.Epoch, Presence: voiceproto.PresenceActive,
	})
	_, reclaimedOmitted := watch1.waitLeaseOwner(true, 250*time.Millisecond)
	require.False(t, reclaimedOmitted, "R7: omitted activity.update(active) after audio_ready=false must NOT reclaim lease")

	// 5. R7 invariant: Tab 1 sends explicit valid recovery (visible=true, audio_ready=true) -> reclaims cleanly once.
	writeLeaseWSControl(t, conn1, voiceproto.ActivityUpdateMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeActivityUpdate,
		Epoch: ready1.Epoch, Presence: voiceproto.PresenceActive,
		Visible: &visTrue, AudioReady: &audTrue,
	})
	reclaimedMsg, reclaimedValid := watch1.waitLeaseOwner(true, 1*time.Second)
	require.True(t, reclaimedValid, "R7: explicit valid recovery must reclaim lease")
	require.Greater(t, reclaimedMsg.Generation, int64(2))

	// 6. R5 invariant: Tab 1 is still muted on the recovered lease -> 0 automatic synth/credit,
	//    while explicit user-initiated manual Play succeeds with UserInitiated=true!
	require.Equal(t, int64(0), prov.synthCalls.Load(), "R5: muted recovered lease must still have 0 automatic synth calls")
	completed, recapped := deps.creditCounts()
	require.Equal(t, 0, completed)
	require.Equal(t, 0, recapped)

	// Open a fresh conn3 for clean wire inspection on manual Play while muted.
	conn3 := dialExtVoiceWS(t, ts, userID, SubprotocolV1Ext, SubprotocolV1)
	defer func() { _ = conn3.Close() }()
	hello3 := readinessHello(
		voiceproto.CapabilityContinuity,
		voiceproto.CapabilityProactive,
		voiceproto.CapabilityPlayRetryV1,
	)
	hello3.DeviceID = "vd_combo_tab3"
	hello3.InstallationID = install1 // muted device
	hello3.ClaimPlayback = true
	writeLeaseWSControl(t, conn3, hello3)
	ready3 := readLeaseUntilType[voiceproto.SessionReadyMessage](t, conn3, voiceproto.TypeSessionReady)
	require.NotNil(t, ready3.PlaybackOwner)
	require.True(t, *ready3.PlaybackOwner)

	// Read conn3 via a dedicated goroutine (no read deadline, so gorilla/websocket never poisons conn3).
	startsCh := make(chan voiceproto.PlaybackStartMessage, 8)
	framesCh := make(chan struct{}, 32)
	go func() {
		for {
			mt, raw, readErr := conn3.ReadMessage()
			if readErr != nil {
				return
			}
			switch mt {
			case websocket.TextMessage:
				var env struct {
					Type voiceproto.MessageType `json:"type"`
				}
				if json.Unmarshal(raw, &env) == nil && env.Type == voiceproto.TypePlaybackStart {
					var psMsg voiceproto.PlaybackStartMessage
					if json.Unmarshal(raw, &psMsg) == nil {
						startsCh <- psMsg
					}
				}
			case websocket.BinaryMessage:
				if fr, decErr := voiceproto.DecodeAudioFrame(raw); decErr == nil && fr.Kind == voiceproto.FrameKindPlayback {
					framesCh <- struct{}{}
				}
			}
		}
	}()

	// Confirm 0 automatic playback on muted conn3.
	select {
	case unexpected := <-startsCh:
		t.Fatalf("R5: muted conn3 must not emit automatic playback.start, got %+v", unexpected)
	case <-time.After(180 * time.Millisecond):
	}
	require.Equal(t, 0, len(framesCh), "R5: muted conn3 must emit 0 automatic binary frames")

	// Send explicit manual Play (card.action selected with nonempty attempt_id) while muted.
	writeLeaseWSControl(t, conn3, voiceproto.CardActionMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeCardAction,
		Epoch: ready3.Epoch, MessageID: replyMsgID,
		Action: voiceproto.CardActionSelected, AttemptID: "att_combo_manual_1",
	})

	// Expect playback.start with UserInitiated=true and AttemptID="att_combo_manual_1" plus binary frames.
	var gotStart voiceproto.PlaybackStartMessage
	select {
	case gotStart = <-startsCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("R5: explicit manual Play while muted must emit playback.start")
	}
	require.True(t, gotStart.UserInitiated, "R5: explicit manual Play on ext must set user_initiated=true")
	require.Equal(t, "att_combo_manual_1", gotStart.AttemptID)

	binFrames := 0
	deadline := time.After(2 * time.Second)
	for binFrames < gotStart.TotalFrames {
		select {
		case <-framesCh:
			binFrames++
		case <-deadline:
			t.Fatalf("R5: timed out waiting for manual Play binary frames: got %d want %d", binFrames, gotStart.TotalFrames)
		}
	}
	require.Greater(t, binFrames, 0, "R5: explicit manual Play while muted must stream binary audio frames")
}
