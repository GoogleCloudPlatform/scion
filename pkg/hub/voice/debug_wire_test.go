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
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

type debugFakeDeps struct {
	*fakeDeps
	gate  atomic.Bool
	store *DebugCaptureStore
}

func (d *debugFakeDeps) DebugTranscriptGateEnabled() bool      { return d.gate.Load() }
func (d *debugFakeDeps) DebugCaptureStore() *DebugCaptureStore { return d.store }

type debugWire struct {
	ts   *httptest.Server
	deps *debugFakeDeps
}

func newDebugWire(t *testing.T, gate bool, withDebugDeps bool) (*debugWire, Deps) {
	t.Helper()
	return newDebugWireCfg(t, gate, withDebugDeps, DefaultConfig())
}

type verifiedSimProvider struct {
	*voiceproto.SimProvider
}

func (p *verifiedSimProvider) SynthesizeSpeechWithTranscript(ctx context.Context, refID, text string, format voiceproto.AudioFormat, frameCount int) ([][]byte, string, error) {
	frames, err := p.SynthesizeSpeech(ctx, refID, text, format, frameCount)
	if err != nil {
		return nil, "", err
	}
	return frames, text, nil
}

func newDebugWireCfg(t *testing.T, gate bool, withDebugDeps bool, cfg Config) (*debugWire, Deps) {
	t.Helper()
	fd := newFakeDeps()
	dd := &debugFakeDeps{fakeDeps: fd, store: NewDebugCaptureStore(DebugCaptureConfig{})}
	dd.gate.Store(gate)
	var deps Deps = fd
	if withDebugDeps {
		deps = dd
	}
	prov := &verifiedSimProvider{SimProvider: voiceproto.NewSimProvider()}
	disp := voiceproto.NewSimDispatcher([]voiceproto.DirectoryAgent{{AgentID: "designer", Project: "alpha", Allowed: true}})
	cfg.SessionFactory = func(_ string, sc voiceproto.SessionConfig) *voiceproto.Session {
		return voiceproto.NewSession(prov, disp, sc)
	}
	ts, _ := startTestServer(t, deps, cfg)
	return &debugWire{ts: ts, deps: dd}, deps
}

func (w *debugWire) connect(t *testing.T, subprotocol string, caps ...string) (*websocket.Conn, voiceproto.SessionReadyMessage) {
	t.Helper()
	d := websocket.Dialer{Subprotocols: []string{subprotocol, SubprotocolV1}}
	conn, _, err := d.Dial(wsURL(w.ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	writeControl(t, conn, voiceproto.SessionHelloMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello,
		ClientKind: voiceproto.ClientKindWeb, Audio: voiceproto.DefaultAudioFormat(), Capabilities: caps,
	})
	return conn, readControl(t, conn).(voiceproto.SessionReadyMessage)
}

func TestDebugWire_NegotiationMatrix(t *testing.T) {
	cases := map[string]struct {
		gate, withDeps bool
		subprotocol    string
		caps           []string
		want           bool
	}{
		"gate on, ext, offered":         {true, true, SubprotocolV1Ext, []string{voiceproto.CapabilityDebugTranscriptV1}, true},
		"gate on, ext, not offered":     {true, true, SubprotocolV1Ext, nil, false},
		"gate off, ext, offered":        {false, true, SubprotocolV1Ext, []string{voiceproto.CapabilityDebugTranscriptV1}, false},
		"gate on, legacy, offered":      {true, true, SubprotocolV1, []string{voiceproto.CapabilityDebugTranscriptV1}, false},
		"deps lack debug seam, offered": {true, false, SubprotocolV1Ext, []string{voiceproto.CapabilityDebugTranscriptV1}, false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			w, _ := newDebugWire(t, tc.gate, tc.withDeps)
			_, ready := w.connect(t, tc.subprotocol, tc.caps...)
			assert.Equal(t, tc.want, ready.DebugTranscriptV1)
			if tc.subprotocol == SubprotocolV1Ext {
				assert.Equal(t, tc.want, ready.HasCapability(voiceproto.CapabilityDebugTranscriptV1))
			}
		})
	}
}

func TestDebugWire_SessionCaptureHonoursLeaseAndGate(t *testing.T) {
	w, _ := newDebugWire(t, true, true)
	conn, ready := w.connect(t, SubprotocolV1Ext, voiceproto.CapabilityDebugTranscriptV1)
	require.True(t, ready.DebugTranscriptV1)

	turn := func(utt string) {
		writeControl(t, conn, voiceproto.InputStartMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputStart, Epoch: ready.Epoch,
			UtteranceID: utt, StreamID: 1, Trigger: voiceproto.TriggerPTT, Audio: voiceproto.DefaultAudioFormat(),
		})
		writeControl(t, conn, voiceproto.InputEndMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputEnd, Epoch: ready.Epoch,
			UtteranceID: utt, StreamID: 1, Disposition: voiceproto.InputDispositionCommit, Reason: voiceproto.InputEndRelease,
		})
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		for {
			mt, data, err := conn.ReadMessage()
			require.NoError(t, err)
			if mt != websocket.TextMessage {
				continue
			}
			msg, err := voiceproto.UnmarshalMessage(data)
			require.NoError(t, err)
			if c, ok := msg.(voiceproto.CaptionUpdateMessage); ok && c.Speaker == voiceproto.CaptionSpeakerAssistant {
				return
			}
		}
	}
	count := func() int {
		_, entries, err := w.deps.store.Entries("alice", "")
		if err != nil {
			return 0
		}
		return len(entries)
	}

	// Negotiated but no explicit start: nothing is captured.
	turn("u1")
	assert.Zero(t, count())

	// After an explicit start, the next turn is captured for the owner only.
	_, err := w.deps.store.Start("alice")
	require.NoError(t, err)
	turn("u2")
	assert.Positive(t, count())
	_, _, err = w.deps.store.Entries("bob", "")
	assert.ErrorIs(t, err, ErrDebugNotFound)

	// Gate closed mid-session: further turns are dropped.
	before := count()
	w.deps.gate.Store(false)
	turn("u3")
	assert.Equal(t, before, count())

	// Stopped capture rejects subsequent turns.
	w.deps.gate.Store(true)
	w.deps.store.Stop("alice")
	turn("u4")
	assert.Equal(t, before, count())
}

func TestDebugWire_PlaybackStatusRequiresNegotiation(t *testing.T) {
	w, _ := newDebugWire(t, true, true)
	conn, ready := w.connect(t, SubprotocolV1Ext, voiceproto.CapabilityDebugTranscriptV1)
	require.True(t, ready.DebugTranscriptV1)
	writeControl(t, conn, voiceproto.DebugPlaybackStatusMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeDebugPlaybackStatus, Epoch: ready.Epoch,
		PlaybackID: "pb", SpeechPlayback: voiceproto.PlaybackStatusOK,
	})
	// Still connected: a following valid frame round-trips.
	writeControl(t, conn, voiceproto.SessionCloseMessage{V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionClose, Epoch: ready.Epoch, Code: voiceproto.CloseCodeNormal})
	expectCloseCode(t, conn, websocket.CloseNormalClosure)

	w2, _ := newDebugWire(t, false, true)
	conn2, ready2 := w2.connect(t, SubprotocolV1Ext)
	require.False(t, ready2.DebugTranscriptV1)
	writeControl(t, conn2, voiceproto.DebugPlaybackStatusMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeDebugPlaybackStatus, Epoch: ready2.Epoch,
		PlaybackID: "pb", SpeechPlayback: voiceproto.PlaybackStatusOK,
	})
	expectCloseCode(t, conn2, websocket.CloseProtocolError)
}

func debugTurn(t *testing.T, conn *websocket.Conn, epoch uint64, utt string) {
	t.Helper()
	writeControl(t, conn, voiceproto.InputStartMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputStart, Epoch: epoch,
		UtteranceID: utt, StreamID: 1, Trigger: voiceproto.TriggerPTT, Audio: voiceproto.DefaultAudioFormat(),
	})
	writeControl(t, conn, voiceproto.InputEndMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputEnd, Epoch: epoch,
		UtteranceID: utt, StreamID: 1, Disposition: voiceproto.InputDispositionCommit, Reason: voiceproto.InputEndRelease,
	})
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		mt, data, err := conn.ReadMessage()
		require.NoError(t, err)
		if mt != websocket.TextMessage {
			continue
		}
		msg, err := voiceproto.UnmarshalMessage(data)
		require.NoError(t, err)
		if c, ok := msg.(voiceproto.CaptionUpdateMessage); ok && c.Speaker == voiceproto.CaptionSpeakerAssistant {
			return
		}
	}
}

func TestDebugWire_StandingLossRevokesAndNeedsExplicitRestart(t *testing.T) {
	cfg := DefaultConfig()
	cfg.RecheckInterval = 25 * time.Millisecond
	w, _ := newDebugWireCfg(t, true, true, cfg)
	count := func() int {
		_, entries, err := w.deps.store.Entries("alice", "")
		if err != nil {
			return 0
		}
		return len(entries)
	}

	conn, ready := w.connect(t, SubprotocolV1Ext, voiceproto.CapabilityDebugTranscriptV1)
	require.True(t, ready.DebugTranscriptV1)
	_, err := w.deps.store.Start("alice")
	require.NoError(t, err)
	debugTurn(t, conn, ready.Epoch, "u1")
	require.Positive(t, count())

	// Standing lost: the connection is closed and the capture is revoked.
	w.deps.SetStanding("alice", StandingForbidden)
	expectCloseCode(t, conn, WSCloseForbidden)
	st := w.deps.store.Status("alice")
	assert.False(t, st.Active)
	require.NotNil(t, st.StopReason)
	assert.Equal(t, DebugStopRevoked, *st.StopReason)

	// Standing recovers and the client reconnects: capture does not resume.
	w.deps.SetStanding("alice", StandingAllowed)
	before := count()
	conn2, ready2 := w.connect(t, SubprotocolV1Ext, voiceproto.CapabilityDebugTranscriptV1)
	require.True(t, ready2.DebugTranscriptV1)
	debugTurn(t, conn2, ready2.Epoch, "u2")
	assert.False(t, w.deps.store.Status("alice").Active)
	assert.Equal(t, before, count(), "no capture after recovery without a new start")

	// Explicit opt-in again captures subsequent turns (into the new log only).
	s, err := w.deps.store.Start("alice")
	require.NoError(t, err)
	debugTurn(t, conn2, ready2.Epoch, "u3")
	_, entries, err := w.deps.store.Entries("alice", *s.LogSessionID)
	require.NoError(t, err)
	assert.NotEmpty(t, entries)
}

func TestDebugWire_GateDisableRevokesAndReconnectStaysOff(t *testing.T) {
	w, _ := newDebugWire(t, true, true)
	conn, ready := w.connect(t, SubprotocolV1Ext, voiceproto.CapabilityDebugTranscriptV1)
	require.True(t, ready.DebugTranscriptV1)
	_, err := w.deps.store.Start("alice")
	require.NoError(t, err)
	w.deps.gate.Store(false)
	debugTurn(t, conn, ready.Epoch, "u1")
	w.deps.gate.Store(true)
	assert.False(t, w.deps.store.Status("alice").Active)

	conn2, ready2 := w.connect(t, SubprotocolV1Ext, voiceproto.CapabilityDebugTranscriptV1)
	debugTurn(t, conn2, ready2.Epoch, "u2")
	_, entries, _ := w.deps.store.Entries("alice", "")
	assert.Empty(t, entries)
}
