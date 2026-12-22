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
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/gorilla/websocket"
)

var autoHello = []string{voiceproto.CapabilityAutoTurns}

func TestTurnsWire_StalledWorkerRunsQueuedTurnsInOrderWithOwnPCM(t *testing.T) {
	h := newTurnHarness(t, harnessOpts{autoTurns: true, hello: autoHello})
	release := h.prov.hold(1)
	h.turn("u1", 1, 0x11, 3, 960)
	select {
	case <-h.prov.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("turn 1 never reached planning")
	}
	h.turn("u2", 2, 0x22, 2, 960)
	h.turn("u3", 3, 0x33, 4, 960)
	h.turn("u4", 4, 0x44, 1, 960)
	h.waitFor("three queued turns", func() bool { return h.session().QueuedTurnCount() == 3 })
	if got := len(h.prov.planCalls()); got != 1 {
		t.Fatalf("plans while worker stalled = %d, want 1", got)
	}
	release()
	h.waitToolResults(4)

	want := []struct {
		utt string
		tag byte
		n   int
	}{{"u1", 0x11, 3 * 960}, {"u2", 0x22, 2 * 960}, {"u3", 0x33, 4 * 960}, {"u4", 0x44, 960}}
	plans := h.prov.planCalls()
	if len(plans) != 4 {
		t.Fatalf("plans = %d, want 4", len(plans))
	}
	for i, w := range want {
		if plans[i].utteranceID != w.utt || !bytes.Equal(plans[i].pcm, bytes.Repeat([]byte{w.tag}, w.n)) {
			t.Fatalf("plan %d = utt %q len %d, want %q with its own %d bytes of %#x", i, plans[i].utteranceID, len(plans[i].pcm), w.utt, w.n, w.tag)
		}
	}
	seen := map[string]bool{}
	for i, r := range h.toolResults() {
		if r.UtteranceID != want[i].utt || seen[r.RequestID] {
			t.Fatalf("tool.result %d = %+v, want utterance %s with a distinct request id", i, r, want[i].utt)
		}
		seen[r.RequestID] = true
	}
	if h.disp.callCount() != 4 {
		t.Fatalf("dispatch calls = %d, want 4", h.disp.callCount())
	}
	if errs := h.errors(); len(errs) != 0 {
		t.Fatalf("unexpected session errors: %+v", errs)
	}
	if n, b := h.session().QueuedTurnCount(), h.session().QueuedTurnBytes(); n != 0 || b != 0 {
		t.Fatalf("queue not empty after drain: %d turns %d bytes", n, b)
	}
}

func TestTurnsWire_StartWhileTurnQueuedLeavesQueuedPCMIntact(t *testing.T) {
	h := newTurnHarness(t, harnessOpts{autoTurns: true, hello: autoHello})
	release := h.prov.hold(1)
	h.turn("u1", 1, 0x11, 1, 960)
	<-h.prov.entered
	h.turn("u2", 2, 0x22, 2, 960)
	h.waitFor("u2 queued", func() bool { return h.session().QueuedTurnCount() == 1 })
	// A new capture opens and streams while u2 waits.
	h.start("u3", 3)
	h.frame(3, 0x33, 960)
	h.waitFor("u3 active", func() bool { return h.session().MatchesActiveInput("u3", 3) })
	release()
	h.waitToolResults(2)
	plans := h.prov.planCalls()
	if len(plans) != 2 || !bytes.Equal(plans[1].pcm, bytes.Repeat([]byte{0x22}, 2*960)) {
		t.Fatalf("queued turn PCM altered by later start: %+v", plans)
	}
	if !h.session().MatchesActiveInput("u3", 3) {
		t.Fatal("open capture was disturbed by the queued turn running")
	}
	h.end("u3", 3, voiceproto.InputDispositionCommit, voiceproto.InputEndEOF)
	h.waitToolResults(3)
	if got := h.prov.planCalls()[2].pcm; !bytes.Equal(got, bytes.Repeat([]byte{0x33}, 960)) {
		t.Fatalf("third turn PCM = %d bytes, want its own 960", len(got))
	}
}

func TestTurnsWire_DuplicateAndStaleEndsNeverCreateOrDisturbTurns(t *testing.T) {
	h := newTurnHarness(t, harnessOpts{autoTurns: true, hello: autoHello})
	release := h.prov.hold(1)
	h.turn("u1", 1, 0x11, 1, 960)
	<-h.prov.entered
	h.turn("u2", 2, 0x22, 1, 960)
	h.waitFor("u2 queued", func() bool { return h.session().QueuedTurnCount() == 1 })
	// A capture is open when duplicates arrive.
	h.start("u3", 3)
	h.frame(3, 0x33, 960)
	h.waitFor("u3 active", func() bool { return h.session().MatchesActiveInput("u3", 3) })

	// Identical key (queued): ignored without any error.
	h.end("u2", 2, voiceproto.InputDispositionCommit, voiceproto.InputEndEOF)
	// Same utterance, different stream: unmatched, must not touch anything.
	h.end("u2", 9, voiceproto.InputDispositionCommit, voiceproto.InputEndEOF)
	// Stale epoch.
	writeControl(t, h.conn, voiceproto.InputEndMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputEnd, Epoch: h.ready.Epoch + 7,
		UtteranceID: "u2", StreamID: 2, Disposition: voiceproto.InputDispositionCommit, Reason: voiceproto.InputEndStop,
	})
	h.waitFor("two recoverable errors", func() bool { return len(h.errors()) >= 2 })
	time.Sleep(50 * time.Millisecond)
	errs := h.errors()
	if len(errs) != 2 {
		t.Fatalf("errors = %+v, want exactly the unmatched and stale-epoch errors", errs)
	}
	if errs[0].UtteranceID != "u2" {
		t.Fatalf("unmatched error utterance_id = %q on a negotiated session, want u2", errs[0].UtteranceID)
	}
	if h.session().QueuedTurnCount() != 1 || !h.session().MatchesActiveInput("u3", 3) {
		t.Fatal("stale or duplicate ends modified the queue or the open capture")
	}
	release()
	h.waitToolResults(2)
	time.Sleep(50 * time.Millisecond)
	if got := len(h.prov.planCalls()); got != 2 {
		t.Fatalf("plans = %d, want exactly 2 (no duplicate turn)", got)
	}
	// Duplicate after completion is still ignored silently.
	h.end("u1", 1, voiceproto.InputDispositionCommit, voiceproto.InputEndStop)
	time.Sleep(50 * time.Millisecond)
	if len(h.errors()) != 2 || len(h.prov.planCalls()) != 2 {
		t.Fatal("duplicate end of a completed turn produced an error or a turn")
	}
}

func TestTurnsWire_QueueCountOverflowReportsBusyAndKeepsEarlierTurns(t *testing.T) {
	h := newTurnHarness(t, harnessOpts{autoTurns: true, hello: autoHello, cfg: func(c *Config) { c.MaxQueuedTurns = 2 }})
	release := h.prov.hold(1)
	h.turn("u1", 1, 0x11, 1, 960)
	<-h.prov.entered
	h.turn("u2", 2, 0x22, 1, 960)
	h.turn("u3", 3, 0x33, 1, 960)
	h.turn("u4", 4, 0x44, 1, 960) // overflow
	h.waitFor("turn_busy error", func() bool { return len(h.errors()) == 1 })
	e := h.errors()[0]
	if e.Stage != voiceproto.ErrorStageTurnBusy || e.UtteranceID != "u4" || e.RequestID == "" || !e.Recoverable {
		t.Fatalf("busy error = %+v, want turn_busy for u4 with request id", e)
	}
	if h.session().HasActiveInput() {
		t.Fatal("rejected capture left active input behind")
	}
	release()
	h.waitToolResults(3)
	time.Sleep(50 * time.Millisecond)
	plans := h.prov.planCalls()
	if len(plans) != 3 || plans[0].utteranceID != "u1" || plans[1].utteranceID != "u2" || plans[2].utteranceID != "u3" {
		t.Fatalf("plans = %+v, want u1,u2,u3 only", plans)
	}
	for _, r := range h.toolResults() {
		if r.UtteranceID == "u4" {
			t.Fatal("rejected turn produced a tool.result")
		}
	}
}

func TestTurnsWire_QueueByteOverflowReportsBusy(t *testing.T) {
	h := newTurnHarness(t, harnessOpts{autoTurns: true, hello: autoHello, cfg: func(c *Config) { c.MaxQueuedTurnBytes = 2500 }})
	release := h.prov.hold(1)
	h.turn("u1", 1, 0x11, 1, 960)
	<-h.prov.entered
	h.turn("u2", 2, 0x22, 2, 960) // 1920 queued
	h.turn("u3", 3, 0x33, 1, 960) // 2880 > 2500
	h.waitFor("turn_busy error", func() bool { return len(h.errors()) == 1 })
	if e := h.errors()[0]; e.Stage != voiceproto.ErrorStageTurnBusy || e.UtteranceID != "u3" {
		t.Fatalf("error = %+v, want turn_busy for u3", e)
	}
	if got := h.session().QueuedTurnBytes(); got != 1920 {
		t.Fatalf("queued bytes = %d, want 1920 (rejected PCM never counted)", got)
	}
	release()
	h.waitToolResults(2)
	if len(h.prov.planCalls()) != 2 {
		t.Fatalf("plans = %d, want 2", len(h.prov.planCalls()))
	}
}

func TestTurnsWire_UnnegotiatedSessionKeepsSinglePendingSlotAndLegacyErrorShape(t *testing.T) {
	// Experiment on in the Hub but the client never asks for the capability.
	h := newTurnHarness(t, harnessOpts{autoTurns: true})
	if h.ready.AutoTurns {
		t.Fatal("ready granted auto_turns to a client that did not request it")
	}
	h.prov.hold(1)
	h.turn("u1", 1, 0x11, 1, 960)
	<-h.prov.entered
	h.turn("u2", 2, 0x22, 1, 960)
	h.turn("u3", 3, 0x33, 1, 960)
	h.waitFor("turn_busy error", func() bool { return len(h.errors()) == 1 })
	e := h.errors()[0]
	if e.Stage != voiceproto.ErrorStageTurnBusy || e.UtteranceID != "" {
		t.Fatalf("error = %+v, want legacy shape without utterance_id", e)
	}
	var raw map[string]any
	for _, m := range h.messages() {
		if _, ok := m.msg.(voiceproto.SessionErrorMessage); ok {
			_ = json.Unmarshal(m.raw, &raw)
		}
	}
	if _, has := raw["utterance_id"]; has {
		t.Fatal("legacy session received utterance_id on the wire")
	}
}

func TestTurnsWire_DisconnectClearsQueuedTurnsAndNeverDispatchesThem(t *testing.T) {
	h := newTurnHarness(t, harnessOpts{autoTurns: true, hello: autoHello})
	h.prov.hold(1)
	h.turn("u1", 1, 0x11, 1, 960)
	<-h.prov.entered
	h.turn("u2", 2, 0x22, 1, 960)
	h.turn("u3", 3, 0x33, 1, 960)
	h.waitFor("two queued", func() bool { return h.session().QueuedTurnCount() == 2 })
	sess := h.session()
	_ = h.conn.Close()
	h.waitFor("queue cleared", func() bool { return sess.QueuedTurnCount() == 0 && sess.QueuedTurnBytes() == 0 })
	time.Sleep(100 * time.Millisecond)
	if got := len(h.prov.planCalls()); got != 1 {
		t.Fatalf("plans after disconnect = %d, want only the running turn", got)
	}
	if h.disp.callCount() != 0 {
		t.Fatalf("dispatches after disconnect = %d, want 0", h.disp.callCount())
	}
	// A real disconnect cancels the running turn's context.
	h.waitFor("running turn cancelled", func() bool { return h.prov.planCalls()[0].ctx.Err() != nil })
}

func TestTurnsWire_StandingRevokedWhileQueuedDropsTurnBeforePlanning(t *testing.T) {
	h := newTurnHarness(t, harnessOpts{autoTurns: true, hello: autoHello})
	releaseDispatch := h.disp.hold(1)
	h.turn("u1", 1, 0x11, 1, 960)
	<-h.disp.entered
	h.turn("u2", 2, 0x22, 1, 960)
	h.waitFor("u2 queued", func() bool { return h.session().QueuedTurnCount() == 1 })
	h.deps.SetStanding("alice", StandingForbidden)
	releaseDispatch()
	h.waitClose(WSCloseForbidden)
	if got := len(h.prov.planCalls()); got != 1 {
		t.Fatalf("plans = %d, want only turn 1 (queued turn must not be planned)", got)
	}
	if h.disp.callCount() != 1 {
		t.Fatalf("dispatches = %d, want 1", h.disp.callCount())
	}
}

func TestTurnsWire_LegacyReasonsReplayIdenticallyWithoutNegotiation(t *testing.T) {
	for _, reason := range []voiceproto.InputEndReason{voiceproto.InputEndRelease, voiceproto.InputEndStop, voiceproto.InputEndEOF} {
		t.Run(string(reason), func(t *testing.T) {
			h := newTurnHarness(t, harnessOpts{})
			h.start("u1", 1)
			h.frame(1, 0x11, 960)
			h.end("u1", 1, voiceproto.InputDispositionCommit, reason)
			h.waitToolResults(1)
			if len(h.prov.planCalls()) != 1 || h.disp.callCount() != 1 {
				t.Fatalf("plans=%d dispatches=%d, want 1/1", len(h.prov.planCalls()), h.disp.callCount())
			}
			if h.ready.AutoTurns {
				t.Fatal("legacy client granted auto_turns")
			}
		})
	}
}

func TestTurnsWire_CapabilityNegotiationMatrix(t *testing.T) {
	cases := []struct {
		name      string
		hubOn     bool
		hello     []string
		wantGrant bool
	}{
		{"experiment off, client does not ask", false, nil, false},
		{"experiment off, client asks", false, autoHello, false},
		{"experiment on, client does not ask", true, nil, false},
		{"experiment on, client asks", true, autoHello, true},
		{"experiment on, unknown capability ignored", true, []string{"future_thing"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newTurnHarness(t, harnessOpts{autoTurns: tc.hubOn, hello: tc.hello})
			if h.ready.AutoTurns != tc.wantGrant {
				t.Fatalf("ready.auto_turns = %v, want %v", h.ready.AutoTurns, tc.wantGrant)
			}
		})
	}
}

// legacyReady and legacyError mirror the pre-capability v1 envelopes decoded
// with strict unknown-field rejection.
type legacyReady struct {
	V                  int             `json:"v"`
	Type               string          `json:"type"`
	SessionID          string          `json:"session_id"`
	Epoch              uint64          `json:"epoch"`
	Audio              json.RawMessage `json:"audio"`
	CreditWindowFrames int             `json:"credit_window_frames"`
	IdleTimeoutMs      int             `json:"idle_timeout_ms"`
	PendingCount       int             `json:"pending_count"`
	Reconciled         bool            `json:"reconciled"`
	ResumeFromSeq      int64           `json:"resume_from_seq,omitempty"`
}

type legacyError struct {
	V           int    `json:"v"`
	Type        string `json:"type"`
	Epoch       uint64 `json:"epoch,omitempty"`
	Code        string `json:"code"`
	Stage       string `json:"stage,omitempty"`
	Message     string `json:"message"`
	Recoverable bool   `json:"recoverable"`
	RequestID   string `json:"request_id,omitempty"`
}

func strictDecode(t *testing.T, raw []byte, into any) {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(into); err != nil {
		t.Fatalf("strict legacy decoder rejected %s: %v", raw, err)
	}
}

func TestTurnsWire_StrictLegacyDecoderNeverSeesNegotiatedFields(t *testing.T) {
	// New Hub (experiment on), legacy client that never sends capabilities.
	conn := dialRawHello(t, true, nil)
	raw := conn.readRaw()
	var ready legacyReady
	strictDecode(t, raw, &ready)

	// Provoke an unmatched-end error on this legacy session.
	writeControl(t, conn.ws, voiceproto.InputEndMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputEnd, Epoch: ready.Epoch,
		UtteranceID: "nope", StreamID: 1, Disposition: voiceproto.InputDispositionCommit, Reason: voiceproto.InputEndEOF,
	})
	var le legacyError
	strictDecode(t, conn.readRaw(), &le)
	if le.Code != string(voiceproto.ErrCodeInvalidMessage) {
		t.Fatalf("legacy error = %+v", le)
	}
}

func TestTurnsWire_NegotiatedSessionEchoesCapabilityAndErrorCorrelation(t *testing.T) {
	conn := dialRawHello(t, true, autoHello)
	raw := conn.readRaw()
	if !strings.Contains(string(raw), `"auto_turns":true`) {
		t.Fatalf("ready missing auto_turns: %s", raw)
	}
	var ready voiceproto.SessionReadyMessage
	if err := json.Unmarshal(raw, &ready); err != nil {
		t.Fatal(err)
	}
	writeControl(t, conn.ws, voiceproto.InputEndMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputEnd, Epoch: ready.Epoch,
		UtteranceID: "nope", StreamID: 1, Disposition: voiceproto.InputDispositionCommit, Reason: voiceproto.InputEndEOF,
	})
	if next := string(conn.readRaw()); !strings.Contains(next, `"utterance_id":"nope"`) {
		t.Fatalf("negotiated error lacks utterance_id: %s", next)
	}
}

type rawConn struct {
	t  *testing.T
	ws *websocket.Conn
}

func (c *rawConn) readRaw() []byte {
	c.t.Helper()
	_ = c.ws.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, data, err := c.ws.ReadMessage()
	if err != nil {
		c.t.Fatalf("ReadMessage: %v", err)
	}
	return data
}

func dialRawHello(t *testing.T, hubOn bool, caps []string) *rawConn {
	t.Helper()
	deps := newFakeDeps()
	deps.autoTurns = hubOn
	ts, _ := startTestServer(t, deps, DefaultConfig())
	conn, _, err := websocket.DefaultDialer.Dial(wsURL(ts), map[string][]string{"Authorization": {"Bearer user:alice"}})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	writeControl(t, conn, voiceproto.SessionHelloMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello,
		ClientKind: voiceproto.ClientKindWeb, Audio: voiceproto.DefaultAudioFormat(), Capabilities: caps,
	})
	return &rawConn{t: t, ws: conn}
}

func TestTurnsWire_NewInputAndPlaybackBargeInNeverCancelRunningPlanning(t *testing.T) {
	h := newTurnHarness(t, harnessOpts{autoTurns: true, hello: autoHello})
	release := h.prov.hold(1)
	h.turn("u1", 1, 0x11, 1, 960)
	<-h.prov.entered
	h.start("u2", 2)
	h.frame(2, 0x22, 960)
	h.waitFor("u2 active", func() bool { return h.session().MatchesActiveInput("u2", 2) })
	if err := h.prov.planCalls()[0].ctx.Err(); err != nil {
		t.Fatalf("turn 1 context cancelled by a later input.start: %v", err)
	}
	release()
	h.waitToolResults(1)
	if h.disp.callCount() != 1 {
		t.Fatalf("dispatches = %d, want 1", h.disp.callCount())
	}
	for _, e := range h.errors() {
		t.Fatalf("unexpected error %+v", e)
	}
	h.end("u2", 2, voiceproto.InputDispositionCommit, voiceproto.InputEndStop)
	h.waitToolResults(2)
	if h.disp.callCount() != 2 || len(h.prov.planCalls()) != 2 {
		t.Fatalf("second turn: dispatches=%d plans=%d, want 2/2", h.disp.callCount(), len(h.prov.planCalls()))
	}
}

func TestTurnsWire_PlaybackStopSessionCancelAndAwayNeverCancelTurnInDispatch(t *testing.T) {
	h := newTurnHarness(t, harnessOpts{autoTurns: true, hello: autoHello})
	releaseDispatch := h.disp.hold(1)
	h.turn("u1", 1, 0x11, 1, 960)
	<-h.disp.entered
	// Turn 2 starts and a session.cancel and presence=away arrive.
	h.turn("u2", 2, 0x22, 1, 960)
	writeControl(t, h.conn, voiceproto.SessionCancelMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionCancel, Epoch: h.ready.Epoch, Generation: 1, Reason: "user",
	})
	h.activity(voiceproto.PresenceAway)
	time.Sleep(100 * time.Millisecond)
	releaseDispatch()
	h.waitToolResults(2)
	for i, e := range h.disp.observedCtxErrs() {
		if e != nil {
			t.Fatalf("dispatch %d saw cancelled context: %v", i+1, e)
		}
	}
	for _, r := range h.toolResults() {
		if r.Outcome == voiceproto.ToolOutcomeUnknown {
			t.Fatalf("outcome unknown for %s; committed turn was cancelled", r.UtteranceID)
		}
	}
	if h.disp.callCount() != 2 {
		t.Fatalf("dispatches = %d, want exactly 2", h.disp.callCount())
	}
	// Away: no spoken audio, a text receipt instead.
	h.mu.Lock()
	frames := h.frames
	h.mu.Unlock()
	if frames != 0 {
		t.Fatalf("received %d audio frames while away, want none", frames)
	}
	h.waitFor("text receipts", func() bool { return len(h.captions()) >= 2 })
}

func TestTurnsWire_IdleWindowSurvivesPendingTurnWithHeartbeatAndContinuousFrames(t *testing.T) {
	// A short idle window: heartbeat activity.update keeps a session whose
	// turn is pending alive well past the window.
	h := newTurnHarness(t, harnessOpts{autoTurns: true, hello: autoHello, cfg: func(c *Config) { c.IdleTimeout = time.Second }})
	releaseDispatch := h.disp.hold(1)
	h.turn("u1", 1, 0x11, 1, 960)
	<-h.disp.entered
	deadline := time.Now().Add(2500 * time.Millisecond)
	for time.Now().Before(deadline) {
		h.activity(voiceproto.PresenceActive)
		time.Sleep(300 * time.Millisecond)
	}
	for _, m := range h.messages() {
		if c, ok := m.msg.(voiceproto.SessionCloseMessage); ok {
			t.Fatalf("session closed while turn pending: %+v", c)
		}
	}
	releaseDispatch()
	h.waitToolResults(1)
}

func TestTurnsWire_BufferedBurstWithinLimitDoesNotClose(t *testing.T) {
	cfg := DefaultConfig()
	h := newTurnHarness(t, harnessOpts{autoTurns: true, hello: autoHello})
	h.start("u1", 1)
	// Burst at exactly the bucket depth is admitted.
	for i := 0; i < int(cfg.MaxInputFramesBurst); i++ {
		h.frame(1, 0x11, 960)
	}
	h.end("u1", 1, voiceproto.InputDispositionCommit, voiceproto.InputEndEOF)
	h.waitToolResults(1)
	select {
	case <-h.closed:
		t.Fatal("connection closed on a within-limit burst")
	default:
	}
}

func TestTurnsWire_InstantBurstBeyondLimiterClosesWithPolicyViolation(t *testing.T) {
	h := newTurnHarness(t, harnessOpts{autoTurns: true, hello: autoHello})
	h.start("u1", 1)
	for i := 0; i < 90; i++ {
		if err := h.tryFrame(1, 0x11, 960); err != nil {
			break // server already closed the socket
		}
	}
	h.waitClose(websocket.ClosePolicyViolation)
}

func TestTurnsWire_ContinuousFramesKeepSessionAliveThenSilenceClosesIdle(t *testing.T) {
	h := newTurnHarness(t, harnessOpts{autoTurns: true, hello: autoHello, cfg: func(c *Config) { c.IdleTimeout = time.Second }})
	h.start("u1", 1)
	// 2.5 idle windows of valid frames and no other control traffic.
	deadline := time.Now().Add(2500 * time.Millisecond)
	for time.Now().Before(deadline) {
		h.frame(1, 0x11, 960)
		time.Sleep(20 * time.Millisecond)
	}
	select {
	case <-h.closed:
		t.Fatal("session closed while valid frames were flowing")
	default:
	}
	// Then nothing at all: the idle window must close it.
	h.waitFor("idle close", func() bool {
		select {
		case <-h.closed:
			return true
		default:
			return false
		}
	})
}
