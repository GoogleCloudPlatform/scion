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

// Offline synthetic lifecycle integration for debug transcript capture: real
// WebSocket handler, real capture store and the simulated provider. No live
// Hub, provider, microphone or experiment-flag change is involved.

import (
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

// framePump owns all reads of a connection. gorilla/websocket read errors are
// permanent (a deadline timeout poisons the connection), so tests read through
// one goroutine and poll its queue with their own timeouts.
type framePump struct {
	t    *testing.T
	ch   chan []byte
	done chan struct{} // closed after the terminal read error is recorded
	err  error         // terminal read error; valid once done is closed
}

func newFramePump(t *testing.T, conn *websocket.Conn) *framePump {
	p := &framePump{t: t, ch: make(chan []byte, 256), done: make(chan struct{})}
	go func() {
		defer close(p.done)
		for {
			mt, data, err := conn.ReadMessage()
			if err != nil {
				p.err = err
				return
			}
			if mt == websocket.TextMessage {
				p.ch <- data
			}
		}
	}()
	return p
}

// next returns the next text frame, or nil after wait with no frame or when
// the connection has ended; use closeCode to tell those apart.
func (p *framePump) next(wait time.Duration) []byte {
	select {
	case d := <-p.ch:
		return d
	default:
	}
	select {
	case d := <-p.ch:
		return d
	case <-p.done:
		select {
		case d := <-p.ch:
			return d
		default:
			return nil
		}
	case <-time.After(wait):
		return nil
	}
}

// closeCode waits up to wait for the connection to end and returns the
// WebSocket close code of the terminal read error. It fails the test when the
// connection stays open or ends without a close frame.
func (p *framePump) closeCode(wait time.Duration) int {
	p.t.Helper()
	select {
	case <-p.done:
	case <-time.After(wait):
		p.t.Fatalf("connection did not close within %s", wait)
	}
	var ce *websocket.CloseError
	if !errors.As(p.err, &ce) {
		p.t.Fatalf("connection ended without a close frame: %v", p.err)
	}
	return ce.Code
}

// requireOpen fails when the connection has already ended, so a quiet period
// cannot be mistaken for "nothing sent" on a dead socket.
func (p *framePump) requireOpen() {
	p.t.Helper()
	select {
	case <-p.done:
		p.t.Fatalf("connection ended unexpectedly: %v", p.err)
	default:
	}
}

// usable proves the socket still round-trips: a sentinel request is answered.
func (p *framePump) usable(conn *websocket.Conn, epoch uint64) {
	p.t.Helper()
	p.requireOpen()
	require.NotEmpty(p.t, p.settle(conn, epoch), "socket did not answer a round-trip")
}

// states collects the raw JSON object of every debug.transcript.state frame
// until the connection has been quiet for quiet.
func (p *framePump) states(quiet time.Duration) []map[string]any {
	var out []map[string]any
	for {
		d := p.next(quiet)
		if d == nil {
			return out
		}
		var m map[string]any
		require.NoError(p.t, json.Unmarshal(d, &m))
		if m["type"] == string(voiceproto.TypeDebugTranscriptState) {
			out = append(out, m)
		}
	}
}

// oneState waits for the next debug.transcript.state frame.
func (p *framePump) oneState() map[string]any {
	p.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		d := p.next(time.Until(deadline))
		if d == nil {
			break
		}
		var m map[string]any
		require.NoError(p.t, json.Unmarshal(d, &m))
		if m["type"] == string(voiceproto.TypeDebugTranscriptState) {
			return m
		}
	}
	p.t.Fatal("expected a debug.transcript.state frame")
	return nil
}

// turn runs one committed utterance and returns the assistant reply's
// playback start frame.
func (p *framePump) turn(conn *websocket.Conn, epoch uint64, utt string) voiceproto.PlaybackStartMessage {
	p.t.Helper()
	writeControl(p.t, conn, voiceproto.InputStartMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputStart, Epoch: epoch,
		UtteranceID: utt, StreamID: 1, Trigger: voiceproto.TriggerPTT, Audio: voiceproto.DefaultAudioFormat(),
	})
	writeControl(p.t, conn, voiceproto.InputEndMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputEnd, Epoch: epoch,
		UtteranceID: utt, StreamID: 1, Disposition: voiceproto.InputDispositionCommit, Reason: voiceproto.InputEndRelease,
	})
	var pb voiceproto.PlaybackStartMessage
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		d := p.next(time.Until(deadline))
		if d == nil {
			break
		}
		msg, err := voiceproto.UnmarshalMessage(d)
		require.NoError(p.t, err)
		switch m := msg.(type) {
		case voiceproto.PlaybackStartMessage:
			pb = m
		case voiceproto.CaptionUpdateMessage:
			if m.Speaker == voiceproto.CaptionSpeakerAssistant && pb.PlaybackID != "" {
				return pb
			}
		}
	}
	p.t.Fatal("turn did not produce an assistant reply with a playback start")
	return pb
}

// settle returns the recoverable session.error frames produced up to and
// including a sentinel request, proving earlier frames were processed.
func (p *framePump) settle(conn *websocket.Conn, epoch uint64) []voiceproto.SessionErrorMessage {
	p.t.Helper()
	writeControl(p.t, conn, voiceproto.CardActionMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeCardAction, Epoch: epoch,
		MessageID: "settle-sentinel", Action: voiceproto.CardActionDismissed,
	})
	var errs []voiceproto.SessionErrorMessage
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		d := p.next(time.Until(deadline))
		if d == nil {
			break
		}
		msg, err := voiceproto.UnmarshalMessage(d)
		require.NoError(p.t, err)
		if e, ok := msg.(voiceproto.SessionErrorMessage); ok && e.Recoverable {
			errs = append(errs, e)
			if e.Code != voiceproto.ErrCodeStaleEpoch {
				return errs
			}
		}
	}
	p.t.Fatal("sentinel was never answered")
	return errs
}

func sendPlaybackStatus(t *testing.T, conn *websocket.Conn, epoch uint64, pb voiceproto.PlaybackStartMessage, reason voiceproto.DebugPlaybackStatusReason) {
	t.Helper()
	writeControl(t, conn, voiceproto.DebugPlaybackStatusMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeDebugPlaybackStatus, Epoch: epoch,
		PlaybackID: pb.PlaybackID, Generation: pb.Generation,
		CuePlayback: voiceproto.PlaybackStatusSkipped, SpeechPlayback: voiceproto.PlaybackStatusFailed, Reason: reason,
	})
}

// 1. ready -> explicit Start.
func TestDebugLifecycle_ReadyBaselineThenExplicitStart(t *testing.T) {
	w, _ := newDebugWire(t, true, true)
	ownerConn, ready := w.connect(t, SubprotocolV1Ext, voiceproto.CapabilityDebugTranscriptV1)
	bobConn, bobReady := w.connectAs(t, "bob", voiceproto.CapabilityDebugTranscriptV1)
	owner, bob := newFramePump(t, ownerConn), newFramePump(t, bobConn)

	// Baseline: inactive, and the wire omits every deadline and the reason.
	base := owner.states(400 * time.Millisecond)
	require.Len(t, base, 1, "exactly one baseline frame and nothing before an explicit Start")
	assert.Equal(t, false, base[0]["active"])
	assert.EqualValues(t, ready.Epoch, base[0]["epoch"])
	for _, k := range []string{"capture_expires_at", "expires_at", "stop_reason"} {
		assert.NotContains(t, base[0], k)
	}
	require.Len(t, bob.states(200*time.Millisecond), 1, "non-owner gets only its own baseline")
	owner.requireOpen()

	// Explicit Start (owner only): active frame with a deadline.
	started, err := w.deps.store.Start("alice")
	require.NoError(t, err)
	st := owner.oneState()
	assert.Equal(t, true, st["active"])
	assert.Equal(t, *started.CaptureExpiresAt, st["capture_expires_at"])
	assert.EqualValues(t, ready.Epoch, st["epoch"])

	// The non-owner receives zero additional frames for alice's lifecycle.
	w.deps.store.Stop("alice")
	assert.Empty(t, bob.states(300*time.Millisecond))
	bob.usable(bobConn, bobReady.Epoch)
}

func TestDebugLifecycle_UnnegotiatedAndGateOffGetNoFrames(t *testing.T) {
	cases := map[string]struct {
		gate bool
		caps []string
	}{
		"capability not offered": {true, nil},
		"gate off":               {false, []string{voiceproto.CapabilityDebugTranscriptV1}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			w, _ := newDebugWire(t, tc.gate, true)
			conn, ready := w.connect(t, SubprotocolV1Ext, tc.caps...)
			require.False(t, ready.DebugTranscriptV1)
			pump := newFramePump(t, conn)
			// Synthetic capture is started only inside this fixture.
			_, err := w.deps.store.Start("alice")
			require.NoError(t, err)
			w.deps.store.Stop("alice")
			assert.Empty(t, pump.states(400*time.Millisecond), "no baseline and no lifecycle frames")
			pump.usable(conn, ready.Epoch)
		})
	}
}

// 2. Capture replacement A -> B on one socket.
func TestDebugLifecycle_CaptureReplacementFenceAndPlaybackBinding(t *testing.T) {
	w, _ := newDebugWire(t, true, true)
	conn, ready := w.connect(t, SubprotocolV1Ext, voiceproto.CapabilityDebugTranscriptV1)
	pump := newFramePump(t, conn)
	assert.Equal(t, false, pump.oneState()["active"])

	a, err := w.deps.store.Start("alice")
	require.NoError(t, err)
	assert.Equal(t, true, pump.oneState()["active"])
	pbA := pump.turn(conn, ready.Epoch, "uA")

	w.deps.store.Stop("alice")
	b, err := w.deps.store.Start("alice")
	require.NoError(t, err)
	require.NotEqual(t, *a.LogSessionID, *b.LogSessionID)

	frames := pump.states(400 * time.Millisecond)
	require.Len(t, frames, 2, "inactive fence then B active")
	assert.Equal(t, false, frames[0]["active"])
	assert.Equal(t, string(voiceproto.DebugStopReasonUserStopped), frames[0]["stop_reason"])
	assert.Equal(t, true, frames[1]["active"])
	assert.NotContains(t, frames[1], "stop_reason")

	pbB := pump.turn(conn, ready.Epoch, "uB")
	require.NotEqual(t, pbA.PlaybackID, pbB.PlaybackID)

	failed := func(logID string) (n int, reason string) {
		_, entries, err := w.deps.store.Entries("alice", logID)
		require.NoError(t, err)
		require.NotEmpty(t, entries)
		for _, e := range entries {
			if e.BrowserPlaybackStatus.SpeechPlayback.Status == voiceproto.PlaybackStatusFailed {
				n++
				reason = e.BrowserPlaybackStatus.SpeechPlayback.Reason
			}
		}
		return n, reason
	}

	// A late status for pb_A is suppressed: it touches neither A nor B.
	sendPlaybackStatus(t, conn, ready.Epoch, pbA, voiceproto.DebugPlaybackReasonAwayWhileHidden)
	pump.settle(conn, ready.Epoch)
	nA, _ := failed(*a.LogSessionID)
	nB, _ := failed(*b.LogSessionID)
	assert.Zero(t, nA, "late pb_A must not apply to retained capture A")
	assert.Zero(t, nB, "late pb_A must not leak into capture B")

	// pb_B belongs to the authorized capture generation and is applied.
	sendPlaybackStatus(t, conn, ready.Epoch, pbB, voiceproto.DebugPlaybackReasonAwayWhileHidden)
	pump.settle(conn, ready.Epoch)
	nB, reason := failed(*b.LogSessionID)
	assert.Equal(t, 1, nB)
	assert.Equal(t, string(voiceproto.DebugPlaybackReasonAwayWhileHidden), reason)
}

// 3. Reconnect: the stale epoch is rejected and a fresh baseline is sent
// without carrying the prior capture's authorization.
func TestDebugLifecycle_ReconnectStaleEpochAndFreshBaseline(t *testing.T) {
	w, _ := newDebugWire(t, true, true)
	conn1, ready1 := w.connect(t, SubprotocolV1Ext, voiceproto.CapabilityDebugTranscriptV1)
	pump1 := newFramePump(t, conn1)
	pump1.oneState()
	a, err := w.deps.store.Start("alice")
	require.NoError(t, err)
	assert.Equal(t, true, pump1.oneState()["active"])
	pbA := pump1.turn(conn1, ready1.Epoch, "uA")

	// Capture ends while the client is away; the same session reconnects.
	w.deps.store.Stop("alice")
	d := websocket.Dialer{Subprotocols: []string{SubprotocolV1Ext, SubprotocolV1}}
	conn2, _, err := d.Dial(wsURL(w.ts), map[string][]string{"Authorization": {"Bearer user:alice"}})
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn2.Close() })
	writeControl(t, conn2, voiceproto.SessionHelloMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello, SessionID: ready1.SessionID,
		ClientKind: voiceproto.ClientKindWeb, Audio: voiceproto.DefaultAudioFormat(),
		Capabilities: []string{voiceproto.CapabilityDebugTranscriptV1},
		Cursor:       &voiceproto.PlaybackCursor{LastAckedSeq: -1},
	})
	readyMsg := readControl(t, conn2)
	ready2, ok := readyMsg.(voiceproto.SessionReadyMessage)
	require.True(t, ok, "first frame on reconnect must be session.ready, got %T (%+v)", readyMsg, readyMsg)
	require.Equal(t, ready1.SessionID, ready2.SessionID)
	require.Greater(t, ready2.Epoch, ready1.Epoch)
	pump2 := newFramePump(t, conn2)

	// Fresh baseline is inactive on the new epoch (no authorization leak).
	frames := pump2.states(400 * time.Millisecond)
	require.Len(t, frames, 1)
	assert.Equal(t, false, frames[0]["active"])
	assert.EqualValues(t, ready2.Epoch, frames[0]["epoch"])
	assert.NotContains(t, frames[0], "capture_expires_at")

	// A playback status carrying the old epoch is rejected as stale.
	sendPlaybackStatus(t, conn2, ready1.Epoch, pbA, voiceproto.DebugPlaybackReasonAwayWhileHidden)
	var sawStale bool
	for _, e := range pump2.settle(conn2, ready2.Epoch) {
		sawStale = sawStale || e.Code == voiceproto.ErrCodeStaleEpoch
	}
	assert.True(t, sawStale, "stale epoch rejected")

	// A new explicit Start emits on the new epoch only.
	_, err = w.deps.store.Start("alice")
	require.NoError(t, err)
	st := pump2.oneState()
	assert.Equal(t, true, st["active"])
	assert.EqualValues(t, ready2.Epoch, st["epoch"])
	_, aEntries, err := w.deps.store.Entries("alice", *a.LogSessionID)
	require.NoError(t, err)
	for _, e := range aEntries {
		assert.NotEqual(t, voiceproto.PlaybackStatusFailed, e.BrowserPlaybackStatus.SpeechPlayback.Status)
	}
}

// 4. Revocation mapping end to end through the standing recheck.
func TestDebugLifecycle_StandingMappingOverWire(t *testing.T) {
	cases := []struct {
		res       StandingResult
		closeCode int
		want      voiceproto.DebugTranscriptStopReason
	}{
		{StandingRevoked, WSCloseUnauthorized, voiceproto.DebugStopReasonStandingRevoked},
		{StandingForbidden, WSCloseForbidden, voiceproto.DebugStopReasonStandingRevoked},
		{StandingExperimentDisabled, WSCloseExperimentOff, voiceproto.DebugStopReasonExperimentDisabled},
		{StandingTokenExpired, WSCloseUnauthorized, voiceproto.DebugStopReasonNone},
		{StandingError, WSCloseUnauthorized, voiceproto.DebugStopReasonNone},
	}
	for _, tc := range cases {
		t.Run(fmt.Sprint(tc.res), func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.RecheckInterval = 25 * time.Millisecond
			w, _ := newDebugWireCfg(t, true, true, cfg)
			conn, _ := w.connect(t, SubprotocolV1Ext, voiceproto.CapabilityDebugTranscriptV1)
			pump := newFramePump(t, conn)
			pump.oneState()
			_, err := w.deps.store.Start("alice")
			require.NoError(t, err)
			require.Equal(t, true, pump.oneState()["active"])

			w.deps.SetStanding("alice", tc.res)
			// The recheck must close the socket with the mapped code within a
			// bounded wait; frames flushed before the close are inspected.
			code := pump.closeCode(5 * time.Second)
			assert.Equal(t, tc.closeCode, code)
			// Stop-reason proof is store + conditional wire: the store is
			// authoritative; a final state frame is optional, but if one was
			// flushed before the close it must be inactive with the mapped
			// reason, and no new active frame may appear.
			for _, f := range pump.states(0) {
				require.Equal(t, false, f["active"], "only inactive frames after standing loss")
				if tc.want == voiceproto.DebugStopReasonNone {
					assert.NotContains(t, f, "stop_reason")
				} else {
					assert.Equal(t, string(tc.want), f["stop_reason"])
				}
			}
			assert.False(t, w.deps.store.Status("alice").Active)
			assert.Equal(t, tc.want, w.deps.store.StopWireReason("alice"))
		})
	}
}
