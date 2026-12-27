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
