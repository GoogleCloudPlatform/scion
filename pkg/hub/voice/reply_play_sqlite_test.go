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
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
)

func TestRehearsal12607_Req2_MonitorResponsiveDuringStalledSynth_SQLiteLeaseAndProactive(t *testing.T) {
	t.Run("lease_renewal_and_replyStateCh_and_proactiveWakeCh", func(t *testing.T) {
		client := enttest.NewClient(t)
		st := entadapter.NewCompositeStore(client).VoiceContinuity()
		deps := newRehearsalDeps(t)
		userID := uuid.NewString()
		baseProv := newRehearsalProvider()
		barrier1 := make(chan struct{})
		baseProv.holdRef("msg-mon-1", barrier1)
		t.Cleanup(func() { safeClose(barrier1) })

		proactiveWakeCh := make(chan ProactiveWakeEvent, 8)
		proactiveStore := entadapter.NewVoiceProactiveStore(client)
		if _, err := proactiveStore.SaveDevicePermission(context.Background(), &store.VoiceDevicePermission{
			OwnerUserID:        userID,
			InstallationID:     "vi_rehearsal_1",
			DeviceLabel:        "Rehearsal Workstation",
			AllowAnnouncements: true,
			Muted:              false,
		}, 0); err != nil {
			t.Fatalf("SaveDevicePermission: %v", err)
		}

		cfg := DefaultConfig()
		cfg.ContinuityStore = st
		cfg.HubInstanceID = "hub-rehearsal"
		cfg.PlaybackLeaseTTL = 140 * time.Millisecond
		cfg.PlaybackLeaseRenewInterval = 35 * time.Millisecond
		cfg.ProactiveStore = proactiveStore
		cfg.ProactiveUpdatesEnabled = func() bool { return true }
		cfg.SubscribeProactiveWakes = func(_ string) (<-chan ProactiveWakeEvent, func()) {
			return proactiveWakeCh, func() {}
		}
		cfg.SessionFactory = func(_ string, sc voiceproto.SessionConfig) *voiceproto.Session {
			return voiceproto.NewSession(rehearsalTranscriptProvider{baseProv}, voiceproto.NewSimDispatcher(deps.directory), sc)
		}

		h := NewHandler(deps, cfg)
		ts := httptest.NewServer(h)
		t.Cleanup(ts.Close)

		dialer := websocket.Dialer{Subprotocols: []string{SubprotocolV1Ext}}
		conn, _, err := dialer.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:" + userID}})
		if err != nil {
			t.Fatalf("Dial: %v", err)
		}
		t.Cleanup(func() { _ = conn.Close() })

		writeControl(t, conn, voiceproto.SessionHelloMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello,
			ClientKind: voiceproto.ClientKindWeb, Audio: voiceproto.DefaultAudioFormat(),
			Capabilities: []string{
				voiceproto.CapabilityContinuity,
				voiceproto.CapabilityReplyStateV1,
				voiceproto.CapabilityProactive,
			},
			DeviceID:       "vd_rehearsal_1",
			InstallationID: "vi_rehearsal_1",
			ClaimPlayback:  true,
			Visible:        true,
			AudioReady:     true,
		})
		_ = readControl(t, conn).(voiceproto.SessionReadyMessage)
		_ = conn.SetReadDeadline(time.Time{})
		ev := startWSCollector(conn)

		// Start stalled synthesis on Reply 1.
		deps.registerAndWake(ResolvedReply{
			ReplyID: "rep-mon-1", SenderAgentID: "agent-alpha",
			Incoming: voiceproto.IncomingReply{
				MessageID: "msg-mon-1", Sender: "build-alpha", SenderAgentID: "agent-alpha",
				Project: "alpha", Summary: "Monitor test.", FrameCount: 2,
			},
		})
		select {
		case <-baseProv.entered:
		case <-time.After(2 * time.Second):
			t.Fatal("Reply 1 never entered synthesis barrier")
		}

		// 1. Hold synthesis longer than PlaybackLeaseTTL (140ms) and confirm
		//    leaseRenewCh kept the lease alive (no lease loss emitted!).
		time.Sleep(240 * time.Millisecond)
		select {
		case l := <-ev.leases:
			if !l.Owner {
				t.Fatalf("lease lost during stalled synth (monitor blocked?): %+v", l)
			}
		default:
		}

		// 2. Push external replyStateCh event while synthesis is still stalled
		//    and confirm reply.state_changed reaches the client immediately.
		deps.stateCh <- ReplyStateChanged{
			Revision:            1,
			Kind:                "dismissed",
			DismissedMessageIDs: []string{"msg-other"},
		}
		select {
		case sc := <-ev.stateChanges:
			if sc.Revision != 1 || len(sc.DismissedMessageIDs) != 1 || sc.DismissedMessageIDs[0] != "msg-other" {
				t.Fatalf("unexpected reply.state_changed: %+v", sc)
			}
		case <-time.After(1 * time.Second):
			t.Fatal("replyStateCh was blocked while synthesis was stalled")
		}

		// 3. Push proactiveWakeCh event while synthesis is still stalled and
		//    confirm the monitor drains it promptly (channel becomes empty).
		proactiveWakeCh <- ProactiveWakeEvent{
			Kind:   "update_changed",
			Action: "play_refused",
		}
		deadline := time.Now().Add(1 * time.Second)
		for len(proactiveWakeCh) > 0 && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		if len(proactiveWakeCh) != 0 {
			t.Fatal("proactiveWakeCh was not drained by monitor while synthesis was stalled")
		}

		safeClose(barrier1)
	})
}
