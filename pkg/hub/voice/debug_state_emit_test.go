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

package voice

import (
	"net/http"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

// nextDebugState reads frames until a debug.transcript.state arrives or the
// timeout elapses (returns nil on timeout).
func nextDebugState(t *testing.T, conn *websocket.Conn, wait time.Duration) *voiceproto.DebugTranscriptStateMessage {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(wait))
	defer func() { _ = conn.SetReadDeadline(time.Time{}) }()
	for {
		mt, data, err := conn.ReadMessage()
		if err != nil {
			return nil
		}
		if mt != websocket.TextMessage {
			continue
		}
		msg, err := voiceproto.UnmarshalMessage(data)
		require.NoError(t, err)
		if st, ok := msg.(voiceproto.DebugTranscriptStateMessage); ok {
			return &st
		}
	}
}

func requireDebugState(t *testing.T, conn *websocket.Conn) voiceproto.DebugTranscriptStateMessage {
	t.Helper()
	st := nextDebugState(t, conn, 5*time.Second)
	require.NotNil(t, st, "expected a debug.transcript.state frame")
	require.NoError(t, st.Validate())
	return *st
}

func (w *debugWire) connectAs(t *testing.T, user string, caps ...string) (*websocket.Conn, voiceproto.SessionReadyMessage) {
	t.Helper()
	d := websocket.Dialer{Subprotocols: []string{SubprotocolV1Ext, SubprotocolV1}}
	conn, _, err := d.Dial(wsURL(w.ts), http.Header{"Authorization": []string{"Bearer user:" + user}})
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	writeControl(t, conn, voiceproto.SessionHelloMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello,
		ClientKind: voiceproto.ClientKindWeb, Audio: voiceproto.DefaultAudioFormat(), Capabilities: caps,
	})
	return conn, readControl(t, conn).(voiceproto.SessionReadyMessage)
}

func TestDebugTranscriptState_NotNegotiatedEmitsNothing(t *testing.T) {
	cases := map[string]struct {
		gate, deps bool
		caps       []string
	}{
		"capability not offered": {true, true, nil},
		"gate off":               {false, true, []string{voiceproto.CapabilityDebugTranscriptV1}},
		"deps lack debug seam":   {true, false, []string{voiceproto.CapabilityDebugTranscriptV1}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			w, _ := newDebugWire(t, tc.gate, tc.deps)
			conn, ready := w.connect(t, SubprotocolV1Ext, tc.caps...)
			require.False(t, ready.DebugTranscriptV1)
			_, _ = w.deps.store.Start("alice")
			w.deps.store.Stop("alice")
			assert.Nil(t, nextDebugState(t, conn, 300*time.Millisecond))
		})
	}
}

func TestDebugTranscriptState_ReadyStartStopSameEpoch(t *testing.T) {
	w, _ := newDebugWire(t, true, true)
	conn, ready := w.connect(t, SubprotocolV1Ext, voiceproto.CapabilityDebugTranscriptV1)
	require.True(t, ready.DebugTranscriptV1)

	// On ready: current (inactive) state, no stop reason.
	st := requireDebugState(t, conn)
	assert.False(t, st.Active)
	assert.Empty(t, st.StopReason)
	assert.Equal(t, ready.Epoch, st.Epoch)

	// Start: active frame with a valid RFC3339 cutoff and no stop reason.
	started, err := w.deps.store.Start("alice")
	require.NoError(t, err)
	st = requireDebugState(t, conn)
	assert.True(t, st.Active)
	assert.Empty(t, st.StopReason)
	assert.Equal(t, ready.Epoch, st.Epoch)
	require.NotEmpty(t, st.CaptureExpiresAt)
	_, perr := time.Parse(time.RFC3339Nano, st.CaptureExpiresAt)
	require.NoError(t, perr)
	assert.Equal(t, *started.CaptureExpiresAt, st.CaptureExpiresAt)

	// Stop: inactive frame with the exact wire reason on the same epoch.
	w.deps.store.Stop("alice")
	st = requireDebugState(t, conn)
	assert.False(t, st.Active)
	assert.Equal(t, voiceproto.DebugStopReasonUserStopped, st.StopReason)
	assert.Empty(t, st.CaptureExpiresAt)
	assert.Equal(t, ready.Epoch, st.Epoch)
}

func TestDebugTranscriptState_StandingRevokedAndGateRevoked(t *testing.T) {
	w, _ := newDebugWire(t, true, true)
	conn, ready := w.connect(t, SubprotocolV1Ext, voiceproto.CapabilityDebugTranscriptV1)
	requireDebugState(t, conn) // initial

	_, err := w.deps.store.Start("alice")
	require.NoError(t, err)
	assert.True(t, requireDebugState(t, conn).Active)
	w.deps.store.RevokeStanding("alice")
	st := requireDebugState(t, conn)
	assert.False(t, st.Active)
	assert.Equal(t, voiceproto.DebugStopReasonStandingRevoked, st.StopReason)
	assert.Equal(t, ready.Epoch, st.Epoch)

	// A generic revoke (gate/eligibility closed) never reports standing loss.
	_, err = w.deps.store.Start("alice")
	require.NoError(t, err)
	assert.True(t, requireDebugState(t, conn).Active)
	w.deps.store.Revoke("alice")
	st = requireDebugState(t, conn)
	assert.False(t, st.Active)
	assert.Equal(t, voiceproto.DebugStopReasonExperimentDisabled, st.StopReason)
	assert.Equal(t, ready.Epoch, st.Epoch)
}

func TestDebugTranscriptState_CaptureExpiry(t *testing.T) {
	w, _ := newDebugWire(t, true, true)
	w.deps.store = NewDebugCaptureStore(DebugCaptureConfig{CaptureWindow: 100 * time.Millisecond})
	conn, ready := w.connect(t, SubprotocolV1Ext, voiceproto.CapabilityDebugTranscriptV1)
	requireDebugState(t, conn) // initial

	_, err := w.deps.store.Start("alice")
	require.NoError(t, err)
	assert.True(t, requireDebugState(t, conn).Active)
	st := requireDebugState(t, conn)
	assert.False(t, st.Active)
	assert.Equal(t, voiceproto.DebugStopReasonCaptureExpired, st.StopReason)
	assert.Equal(t, ready.Epoch, st.Epoch)
}

func TestDebugTranscriptState_NonOwnerSeesNothingOfOthersCapture(t *testing.T) {
	w, _ := newDebugWire(t, true, true)
	bob, _ := w.connectAs(t, "bob", voiceproto.CapabilityDebugTranscriptV1)
	// Bob's own (inactive) state on ready is all he ever gets.
	first := requireDebugState(t, bob)
	assert.False(t, first.Active)
	assert.Empty(t, first.StopReason)

	_, err := w.deps.store.Start("alice")
	require.NoError(t, err)
	w.deps.store.Stop("alice")
	assert.Nil(t, nextDebugState(t, bob, 300*time.Millisecond))
}

func TestDebugTranscriptState_ReconnectReportsCurrentState(t *testing.T) {
	w, _ := newDebugWire(t, true, true)
	_, err := w.deps.store.Start("alice")
	require.NoError(t, err)
	conn, ready := w.connect(t, SubprotocolV1Ext, voiceproto.CapabilityDebugTranscriptV1)
	st := requireDebugState(t, conn)
	assert.True(t, st.Active)
	assert.Equal(t, ready.Epoch, st.Epoch)
}
