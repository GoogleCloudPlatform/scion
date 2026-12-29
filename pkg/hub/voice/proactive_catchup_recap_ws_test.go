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
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

func readRawSessionReady(t *testing.T, conn *websocket.Conn) (voiceproto.SessionReadyMessage, map[string]any) {
	t.Helper()
	for {
		mt, raw, err := conn.ReadMessage()
		require.NoError(t, err)
		if mt != websocket.TextMessage {
			continue
		}
		var obj map[string]any
		require.NoError(t, json.Unmarshal(raw, &obj))
		if obj["type"] != string(voiceproto.TypeSessionReady) {
			continue
		}
		var ready voiceproto.SessionReadyMessage
		require.NoError(t, json.Unmarshal(raw, &ready))
		return ready, obj
	}
}

func TestVoiceWS_ProactiveCatchupRecapNegotiation(t *testing.T) {
	t.Run("granted_on_ext_with_proactive_and_zero_new_booleans", func(t *testing.T) {
		ts := readinessWSHandler(t, true, newContinuityTestDeps())
		conn := dialExtVoiceWS(t, ts, uuid.NewString(), SubprotocolV1Ext, SubprotocolV1)
		writeLeaseWSControl(t, conn, readinessHello(
			voiceproto.CapabilityContinuity,
			voiceproto.CapabilityProactive,
			"proactive_catchup_recap_v1",
		))
		ready, rawObj := readRawSessionReady(t, conn)
		require.True(t, slices.Contains(ready.Capabilities, "proactive_catchup_recap_v1"))
		for k := range rawObj {
			require.NotContains(t, strings.ToLower(k), "proactive_catchup_recap",
				"session.ready must not carry any new top-level boolean for proactive_catchup_recap")
		}
	})

	t.Run("not_granted_when_prerequisite_missing", func(t *testing.T) {
		for name, tc := range map[string]struct {
			proactive bool
			subprotos []string
			caps      []string
		}{
			"old_client_without_token": {
				proactive: true,
				subprotos: []string{SubprotocolV1Ext, SubprotocolV1},
				caps:      []string{voiceproto.CapabilityProactive},
			},
			"hub_without_proactive": {
				proactive: false,
				subprotos: []string{SubprotocolV1Ext, SubprotocolV1},
				caps:      []string{voiceproto.CapabilityProactive, "proactive_catchup_recap_v1"},
			},
			"token_without_proactive": {
				proactive: true,
				subprotos: []string{SubprotocolV1Ext, SubprotocolV1},
				caps:      []string{"proactive_catchup_recap_v1"},
			},
			"token_without_v1ext": {
				proactive: true,
				subprotos: []string{SubprotocolV1},
				caps:      []string{voiceproto.CapabilityProactive, "proactive_catchup_recap_v1"},
			},
		} {
			t.Run(name, func(t *testing.T) {
				ts := readinessWSHandler(t, tc.proactive, newContinuityTestDeps())
				conn := dialExtVoiceWS(t, ts, uuid.NewString(), tc.subprotos...)
				hello := voiceproto.SessionHelloMessage{
					V:            voiceproto.ProtocolVersion,
					Type:         voiceproto.TypeSessionHello,
					ClientKind:   voiceproto.ClientKindWeb,
					Audio:        voiceproto.DefaultAudioFormat(),
					Capabilities: tc.caps,
				}
				if slices.Contains(tc.subprotos, SubprotocolV1Ext) {
					hello.DeviceID = "vd_recap_cap"
					hello.InstallationID = "inst_recap_cap"
					hello.Visible = true
					hello.AudioReady = true
				}
				writeLeaseWSControl(t, conn, hello)
				ready, _ := readRawSessionReady(t, conn)
				require.False(t, slices.Contains(ready.Capabilities, "proactive_catchup_recap_v1"))
			})
		}
	})

	t.Run("grant_lost_on_reconnect_resume", func(t *testing.T) {
		userID := uuid.NewString()
		ts := readinessWSHandler(t, true, newContinuityTestDeps())

		// Connection 1: request and receive proactive_catchup_recap_v1.
		conn1 := dialExtVoiceWS(t, ts, userID, SubprotocolV1Ext, SubprotocolV1)
		writeLeaseWSControl(t, conn1, readinessHello(
			voiceproto.CapabilityContinuity,
			voiceproto.CapabilityProactive,
			"proactive_catchup_recap_v1",
		))
		ready1, _ := readRawSessionReady(t, conn1)
		require.True(t, slices.Contains(ready1.Capabilities, "proactive_catchup_recap_v1"))
		require.NoError(t, conn1.Close())

		// Connection 2: resume the same session_id omitting proactive_catchup_recap_v1.
		conn2 := dialExtVoiceWS(t, ts, userID, SubprotocolV1Ext, SubprotocolV1)
		resume2 := readinessHello(voiceproto.CapabilityContinuity, voiceproto.CapabilityProactive)
		resume2.SessionID = ready1.SessionID
		writeLeaseWSControl(t, conn2, resume2)
		ready2, _ := readRawSessionReady(t, conn2)
		require.Equal(t, ready1.SessionID, ready2.SessionID)
		require.Greater(t, ready2.Epoch, ready1.Epoch)
		require.False(t, slices.Contains(ready2.Capabilities, "proactive_catchup_recap_v1"),
			"grant must be revoked immediately when token is omitted on reconnect/resume")
		require.NoError(t, conn2.Close())

		// Connection 3: resume on SubprotocolV1 (no V1Ext) even if token is sent -> still revoked.
		conn3 := dialExtVoiceWS(t, ts, userID, SubprotocolV1)
		writeLeaseWSControl(t, conn3, voiceproto.SessionHelloMessage{
			V:            voiceproto.ProtocolVersion,
			Type:         voiceproto.TypeSessionHello,
			SessionID:    ready1.SessionID,
			ClientKind:   voiceproto.ClientKindWeb,
			Audio:        voiceproto.DefaultAudioFormat(),
			Capabilities: []string{voiceproto.CapabilityProactive, "proactive_catchup_recap_v1"},
		})
		ready3, _ := readRawSessionReady(t, conn3)
		require.Equal(t, ready1.SessionID, ready3.SessionID)
		require.Greater(t, ready3.Epoch, ready2.Epoch)
		require.Empty(t, ready3.Capabilities)
	})
}
