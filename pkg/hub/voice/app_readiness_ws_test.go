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
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

func readinessWSHandler(t *testing.T, proactive bool, deps *continuityTestDeps) *httptest.Server {
	t.Helper()
	cfg := DefaultConfig()
	cfg.ProviderMode = ProviderModeSimulator
	cfg.ContinuityStore = newLeaseTestStore(t)
	cfg.HubInstanceID = "hub-readiness"
	cfg.RecheckInterval = 10 * time.Minute // standing must be caught by the readiness path itself
	cfg.ProactiveUpdatesEnabled = func() bool { return proactive }
	ts := httptest.NewServer(NewHandler(deps, cfg))
	t.Cleanup(ts.Close)
	return ts
}

func readinessHello(caps ...string) voiceproto.SessionHelloMessage {
	return voiceproto.SessionHelloMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello,
		ClientKind: voiceproto.ClientKindWeb, Audio: voiceproto.DefaultAudioFormat(),
		Capabilities: caps, DeviceID: "vd_ready", InstallationID: "inst_ready",
		Visible: true, AudioReady: true,
	}
}

func readinessFrame(epoch uint64) voiceproto.AppReadinessMessage {
	vis, aud := true, true
	return voiceproto.AppReadinessMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeAppReadiness, Epoch: epoch,
		Visible: &vis, AudioReady: &aud, MicState: voiceproto.MicStateOff,
	}
}

func TestVoiceWS_AppReadinessNegotiation(t *testing.T) {
	t.Run("granted_on_ext_with_proactive", func(t *testing.T) {
		deps := newContinuityTestDeps()
		ts := readinessWSHandler(t, true, deps)
		conn := dialExtVoiceWS(t, ts, uuid.NewString(), SubprotocolV1Ext, SubprotocolV1)
		writeLeaseWSControl(t, conn, readinessHello(voiceproto.CapabilityContinuity, voiceproto.CapabilityProactive, voiceproto.CapabilityAppReadinessV1))
		ready := readLeaseUntilType[voiceproto.SessionReadyMessage](t, conn, voiceproto.TypeSessionReady)
		require.True(t, slices.Contains(ready.Capabilities, voiceproto.CapabilityAppReadinessV1))
		// A valid renewal keeps the connection open and is not answered.
		writeLeaseWSControl(t, conn, readinessFrame(ready.Epoch))
		writeLeaseWSControl(t, conn, readinessFrame(ready.Epoch))
		_ = conn.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
		_, _, err := conn.ReadMessage()
		require.Error(t, err)
		require.True(t, websocket.IsUnexpectedCloseError(err) == false, "connection must stay open: %v", err)
	})
	t.Run("not_granted_without_offer_or_proactive", func(t *testing.T) {
		for name, tc := range map[string]struct {
			proactive bool
			caps      []string
		}{
			"hub_without_proactive": {false, []string{voiceproto.CapabilityProactive, voiceproto.CapabilityAppReadinessV1}},
			"no_offer":              {true, []string{voiceproto.CapabilityProactive}},
			"offer_without_pro":     {true, []string{voiceproto.CapabilityAppReadinessV1}},
		} {
			t.Run(name, func(t *testing.T) {
				ts := readinessWSHandler(t, tc.proactive, newContinuityTestDeps())
				conn := dialExtVoiceWS(t, ts, uuid.NewString(), SubprotocolV1Ext, SubprotocolV1)
				writeLeaseWSControl(t, conn, readinessHello(tc.caps...))
				ready := readLeaseUntilType[voiceproto.SessionReadyMessage](t, conn, voiceproto.TypeSessionReady)
				require.False(t, slices.Contains(ready.Capabilities, voiceproto.CapabilityAppReadinessV1))
				// Sending it anyway is a protocol error.
				writeLeaseWSControl(t, conn, readinessFrame(ready.Epoch))
				expectCloseCode(t, conn, websocket.CloseProtocolError)
			})
		}
	})
}

func TestVoiceWS_AppReadinessStandingExpiryClosesGenericUnauthorized(t *testing.T) {
	for name, res := range map[string]StandingResult{"revoked": StandingRevoked, "token_expired": StandingTokenExpired} {
		t.Run(name, func(t *testing.T) {
			deps := newContinuityTestDeps()
			ts := readinessWSHandler(t, true, deps)
			userID := uuid.NewString()
			conn := dialExtVoiceWS(t, ts, userID, SubprotocolV1Ext, SubprotocolV1)
			writeLeaseWSControl(t, conn, readinessHello(voiceproto.CapabilityContinuity, voiceproto.CapabilityProactive, voiceproto.CapabilityAppReadinessV1))
			ready := readLeaseUntilType[voiceproto.SessionReadyMessage](t, conn, voiceproto.TypeSessionReady)
			writeLeaseWSControl(t, conn, readinessFrame(ready.Epoch))

			deps.SetStanding(userID, res)
			writeLeaseWSControl(t, conn, readinessFrame(ready.Epoch))
			expectCloseCodeAndReason(t, conn, WSCloseUnauthorized, "unauthorized")
		})
	}
}

func TestVoiceWS_AppReadinessAckOrderingAndFailClosed(t *testing.T) {
	t.Run("positive_barrier_acks_ready_true", func(t *testing.T) {
		deps := newContinuityTestDeps()
		ts := readinessWSHandler(t, true, deps)
		conn := dialExtVoiceWS(t, ts, uuid.NewString(), SubprotocolV1Ext, SubprotocolV1)
		writeLeaseWSControl(t, conn, readinessHello(voiceproto.CapabilityContinuity, voiceproto.CapabilityProactive, voiceproto.CapabilityAppReadinessV1, voiceproto.CapabilityAppReadinessAckV1))
		ready := readLeaseUntilType[voiceproto.SessionReadyMessage](t, conn, voiceproto.TypeSessionReady)
		require.True(t, slices.Contains(ready.Capabilities, voiceproto.CapabilityAppReadinessAckV1))

		frame := readinessFrame(ready.Epoch)
		frame.Seq = 1
		writeLeaseWSControl(t, conn, frame)
		ack := readLeaseUntilType[voiceproto.AppReadinessAckMessage](t, conn, voiceproto.TypeAppReadinessAck)
		require.Equal(t, ready.Epoch, ack.Epoch)
		require.Equal(t, uint64(1), ack.Seq)
		require.True(t, ack.Ready)
	})

	t.Run("hidden_and_not_audio_ready_ack_ready_false", func(t *testing.T) {
		deps := newContinuityTestDeps()
		ts := readinessWSHandler(t, true, deps)
		conn := dialExtVoiceWS(t, ts, uuid.NewString(), SubprotocolV1Ext, SubprotocolV1)
		writeLeaseWSControl(t, conn, readinessHello(voiceproto.CapabilityContinuity, voiceproto.CapabilityProactive, voiceproto.CapabilityAppReadinessV1, voiceproto.CapabilityAppReadinessAckV1))
		ready := readLeaseUntilType[voiceproto.SessionReadyMessage](t, conn, voiceproto.TypeSessionReady)

		// Hidden tab fails closed with ready=false.
		hidden, aud := false, true
		writeLeaseWSControl(t, conn, voiceproto.AppReadinessMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypeAppReadiness,
			Epoch: ready.Epoch, Seq: 2, Visible: &hidden, AudioReady: &aud, MicState: voiceproto.MicStateOff,
		})
		ackHidden := readLeaseUntilType[voiceproto.AppReadinessAckMessage](t, conn, voiceproto.TypeAppReadinessAck)
		require.Equal(t, uint64(2), ackHidden.Seq)
		require.False(t, ackHidden.Ready)

		// audio_ready=false fails closed with ready=false.
		vis, notAud := true, false
		writeLeaseWSControl(t, conn, voiceproto.AppReadinessMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypeAppReadiness,
			Epoch: ready.Epoch, Seq: 3, Visible: &vis, AudioReady: &notAud, MicState: voiceproto.MicStateOff,
		})
		ackAudio := readLeaseUntilType[voiceproto.AppReadinessAckMessage](t, conn, voiceproto.TypeAppReadinessAck)
		require.Equal(t, uint64(3), ackAudio.Seq)
		require.False(t, ackAudio.Ready)
	})

	t.Run("revoked_standing_closes_4401_without_ack", func(t *testing.T) {
		deps := newContinuityTestDeps()
		ts := readinessWSHandler(t, true, deps)
		userID := uuid.NewString()
		conn := dialExtVoiceWS(t, ts, userID, SubprotocolV1Ext, SubprotocolV1)
		writeLeaseWSControl(t, conn, readinessHello(voiceproto.CapabilityContinuity, voiceproto.CapabilityProactive, voiceproto.CapabilityAppReadinessV1, voiceproto.CapabilityAppReadinessAckV1))
		ready := readLeaseUntilType[voiceproto.SessionReadyMessage](t, conn, voiceproto.TypeSessionReady)

		deps.SetStanding(userID, StandingRevoked)
		frame := readinessFrame(ready.Epoch)
		frame.Seq = 4
		writeLeaseWSControl(t, conn, frame)
		expectCloseCodeAndReason(t, conn, WSCloseUnauthorized, "unauthorized")
	})
}

func TestVoiceWS_AppReadinessAckMixedVersionMatrix(t *testing.T) {
	t.Run("old_web_new_hub_unsequenced_ok_seq_rejected", func(t *testing.T) {
		deps := newContinuityTestDeps()
		ts := readinessWSHandler(t, true, deps)
		conn := dialExtVoiceWS(t, ts, uuid.NewString(), SubprotocolV1Ext, SubprotocolV1)
		writeLeaseWSControl(t, conn, readinessHello(voiceproto.CapabilityContinuity, voiceproto.CapabilityProactive, voiceproto.CapabilityAppReadinessV1))
		ready := readLeaseUntilType[voiceproto.SessionReadyMessage](t, conn, voiceproto.TypeSessionReady)
		require.True(t, slices.Contains(ready.Capabilities, voiceproto.CapabilityAppReadinessV1))
		require.False(t, slices.Contains(ready.Capabilities, voiceproto.CapabilityAppReadinessAckV1))

		// Unsequenced app.readiness works cleanly with no ack.
		writeLeaseWSControl(t, conn, readinessFrame(ready.Epoch))
		// Sequenced app.readiness without app_readiness_ack_v1 is a protocol error.
		seqFrame := readinessFrame(ready.Epoch)
		seqFrame.Seq = 1
		writeLeaseWSControl(t, conn, seqFrame)
		expectCloseCode(t, conn, websocket.CloseProtocolError)
	})

	t.Run("ack_without_base_readiness_not_granted", func(t *testing.T) {
		deps := newContinuityTestDeps()
		ts := readinessWSHandler(t, true, deps)
		conn := dialExtVoiceWS(t, ts, uuid.NewString(), SubprotocolV1Ext, SubprotocolV1)
		writeLeaseWSControl(t, conn, readinessHello(voiceproto.CapabilityContinuity, voiceproto.CapabilityProactive, voiceproto.CapabilityAppReadinessAckV1))
		ready := readLeaseUntilType[voiceproto.SessionReadyMessage](t, conn, voiceproto.TypeSessionReady)
		require.False(t, slices.Contains(ready.Capabilities, voiceproto.CapabilityAppReadinessV1))
		require.False(t, slices.Contains(ready.Capabilities, voiceproto.CapabilityAppReadinessAckV1))
	})

	t.Run("reconnect_losing_ack_grant_stops_allowing_seq", func(t *testing.T) {
		deps := newContinuityTestDeps()
		ts := readinessWSHandler(t, true, deps)
		userID := uuid.NewString()

		// Connection 1: both new -> granted, seq=1 acked.
		conn1 := dialExtVoiceWS(t, ts, userID, SubprotocolV1Ext, SubprotocolV1)
		writeLeaseWSControl(t, conn1, readinessHello(voiceproto.CapabilityContinuity, voiceproto.CapabilityProactive, voiceproto.CapabilityAppReadinessV1, voiceproto.CapabilityAppReadinessAckV1))
		ready1 := readLeaseUntilType[voiceproto.SessionReadyMessage](t, conn1, voiceproto.TypeSessionReady)
		require.True(t, slices.Contains(ready1.Capabilities, voiceproto.CapabilityAppReadinessAckV1))
		f1 := readinessFrame(ready1.Epoch)
		f1.Seq = 1
		writeLeaseWSControl(t, conn1, f1)
		ack1 := readLeaseUntilType[voiceproto.AppReadinessAckMessage](t, conn1, voiceproto.TypeAppReadinessAck)
		require.True(t, ack1.Ready)
		_ = conn1.Close()

		// Connection 2: resume same session WITHOUT app_readiness_ack_v1 -> grant lost.
		conn2 := dialExtVoiceWS(t, ts, userID, SubprotocolV1Ext, SubprotocolV1)
		hello2 := readinessHello(voiceproto.CapabilityContinuity, voiceproto.CapabilityProactive, voiceproto.CapabilityAppReadinessV1)
		hello2.SessionID = ready1.SessionID
		writeLeaseWSControl(t, conn2, hello2)
		ready2 := readLeaseUntilType[voiceproto.SessionReadyMessage](t, conn2, voiceproto.TypeSessionReady)
		require.Equal(t, ready1.SessionID, ready2.SessionID)
		require.Greater(t, ready2.Epoch, ready1.Epoch)
		require.False(t, slices.Contains(ready2.Capabilities, voiceproto.CapabilityAppReadinessAckV1))

		// Unsequenced readiness works; seq=2 fails closed with protocol error.
		writeLeaseWSControl(t, conn2, readinessFrame(ready2.Epoch))
		f2 := readinessFrame(ready2.Epoch)
		f2.Seq = 2
		writeLeaseWSControl(t, conn2, f2)
		expectCloseCode(t, conn2, websocket.CloseProtocolError)
	})
}
