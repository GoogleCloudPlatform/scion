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
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/gorilla/websocket"
)

// planCall records one PlanUtterance invocation.
type planCall struct {
	utteranceID string
	requestID   string
	pcm         []byte
	ctx         context.Context
}

// gatedProvider records the PCM of every planned utterance and can hold the
// n-th (1-based) planning call until released.
type gatedProvider struct {
	mu      sync.Mutex
	plans   []planCall
	holds   map[int]chan struct{}
	entered chan int
}

func newGatedProvider() *gatedProvider {
	return &gatedProvider{holds: map[int]chan struct{}{}, entered: make(chan int, 64)}
}

// hold blocks the n-th planning call until the returned func is called.
func (p *gatedProvider) hold(n int) func() {
	ch := make(chan struct{})
	p.mu.Lock()
	p.holds[n] = ch
	p.mu.Unlock()
	var once sync.Once
	return func() { once.Do(func() { close(ch) }) }
}

func (p *gatedProvider) planCalls() []planCall {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]planCall(nil), p.plans...)
}

func (p *gatedProvider) PlanUtterance(ctx context.Context, req voiceproto.UtteranceRequest) (voiceproto.ProviderPlan, error) {
	p.mu.Lock()
	p.plans = append(p.plans, planCall{
		utteranceID: req.UtteranceID,
		requestID:   req.RequestID,
		pcm:         append([]byte(nil), req.AudioPCM16...),
		ctx:         ctx,
	})
	n := len(p.plans)
	hold := p.holds[n]
	p.mu.Unlock()
	select {
	case p.entered <- n:
	default:
	}
	if hold != nil {
		select {
		case <-hold:
		case <-ctx.Done():
		}
	}
	return voiceproto.ProviderPlan{ToolCall: &voiceproto.ProviderToolCall{
		ProviderToolCallID: "tc",
		TargetHint:         "build-red",
		Body:               req.UtteranceID,
	}}, nil
}

func (p *gatedProvider) RespondToReceipt(_ context.Context, _ string, _ voiceproto.ToolResultMessage) (voiceproto.SpokenResponse, error) {
	return voiceproto.SpokenResponse{Text: "sent", FrameCount: 2}, nil
}

func (p *gatedProvider) SynthesizeSpeech(_ context.Context, _ string, _ string, format voiceproto.AudioFormat, frameCount int) ([][]byte, error) {
	if frameCount <= 0 {
		frameCount = 1
	}
	out := make([][]byte, frameCount)
	for i := range out {
		out[i] = make([]byte, format.BytesPerFrame())
	}
	return out, nil
}

// gatedDispatcher wraps the simulator dispatcher and can hold the n-th
// dispatch, recording the context error observed when it returns.
type gatedDispatcher struct {
	inner   *voiceproto.SimDispatcher
	mu      sync.Mutex
	calls   int
	holds   map[int]chan struct{}
	ctxErrs []error
	entered chan int
}

func newGatedDispatcher() *gatedDispatcher {
	return &gatedDispatcher{
		inner: voiceproto.NewSimDispatcher([]voiceproto.DirectoryAgent{
			{AgentID: "build-red", Project: "red", DisplayName: "Build Red", Role: "build", Allowed: true},
		}),
		holds:   map[int]chan struct{}{},
		entered: make(chan int, 64),
	}
}

func (d *gatedDispatcher) hold(n int) func() {
	ch := make(chan struct{})
	d.mu.Lock()
	d.holds[n] = ch
	d.mu.Unlock()
	var once sync.Once
	return func() { once.Do(func() { close(ch) }) }
}

func (d *gatedDispatcher) callCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.calls
}

func (d *gatedDispatcher) observedCtxErrs() []error {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]error(nil), d.ctxErrs...)
}

func (d *gatedDispatcher) ResolveTarget(ctx context.Context, req voiceproto.ResolveTargetRequest) (voiceproto.ResolveTargetResult, error) {
	return d.inner.ResolveTarget(ctx, req)
}

func (d *gatedDispatcher) Dispatch(ctx context.Context, req voiceproto.DispatchRequest) (voiceproto.DispatchReceipt, error) {
	d.mu.Lock()
	d.calls++
	n := d.calls
	hold := d.holds[n]
	d.mu.Unlock()
	select {
	case d.entered <- n:
	default:
	}
	if hold != nil {
		select {
		case <-hold:
		case <-ctx.Done():
		}
	}
	d.mu.Lock()
	d.ctxErrs = append(d.ctxErrs, ctx.Err())
	d.mu.Unlock()
	if ctx.Err() != nil {
		return voiceproto.DispatchReceipt{}, ctx.Err()
	}
	return d.inner.Dispatch(ctx, req)
}

func (d *gatedDispatcher) Reconcile(ctx context.Context, requestID string) (voiceproto.DispatchReceipt, error) {
	return d.inner.Reconcile(ctx, requestID)
}

// wireMsg is one inbound text message with its raw bytes.
type wireMsg struct {
	msg voiceproto.Message
	raw []byte
}

// turnHarness drives the real Handler over a WebSocket with gated fakes.
type turnHarness struct {
	t     *testing.T
	deps  *fakeDeps
	prov  *gatedProvider
	disp  *gatedDispatcher
	conn  *websocket.Conn
	ts    interface{ Close() }
	sess  *voiceproto.Session
	ready voiceproto.SessionReadyMessage

	mu       sync.Mutex
	msgs     []wireMsg
	frames   int
	seq      map[uint32]uint64
	closed   chan struct{}
	closeErr error
}

type harnessOpts struct {
	autoTurns bool // experiment on in the Hub
	hello     []string
	cfg       func(*Config)
}

func newTurnHarness(t *testing.T, o harnessOpts) *turnHarness {
	t.Helper()
	h := &turnHarness{
		t:      t,
		deps:   newFakeDeps(),
		prov:   newGatedProvider(),
		disp:   newGatedDispatcher(),
		seq:    map[uint32]uint64{},
		closed: make(chan struct{}),
	}
	h.deps.autoTurns = o.autoTurns
	cfg := DefaultConfig()
	cfg.EnforcePreSendGround = false // stub turn-queue harness has no input transcription
	cfg.SessionFactory = func(_ string, sc voiceproto.SessionConfig) *voiceproto.Session {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.sess = voiceproto.NewSession(h.prov, h.disp, sc)
		return h.sess
	}
	if o.cfg != nil {
		o.cfg(&cfg)
	}
	ts, _ := startTestServer(t, h.deps, cfg)
	h.ts = ts
	conn, _, err := websocket.DefaultDialer.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	h.conn = conn
	t.Cleanup(func() { _ = conn.Close() })
	writeControl(t, conn, voiceproto.SessionHelloMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello,
		ClientKind: voiceproto.ClientKindWeb, Audio: voiceproto.DefaultAudioFormat(),
		Capabilities: o.hello,
	})
	h.ready = readControl(t, conn).(voiceproto.SessionReadyMessage)
	go h.readLoop()
	return h
}

func (h *turnHarness) readLoop() {
	defer close(h.closed)
	for {
		mt, data, err := h.conn.ReadMessage()
		if err != nil {
			h.mu.Lock()
			h.closeErr = err
			h.mu.Unlock()
			return
		}
		h.mu.Lock()
		if mt == websocket.BinaryMessage {
			h.frames++
		} else if m, err := voiceproto.UnmarshalMessage(data); err == nil {
			h.msgs = append(h.msgs, wireMsg{msg: m, raw: append([]byte(nil), data...)})
		}
		h.mu.Unlock()
	}
}

func (h *turnHarness) session() *voiceproto.Session {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.sess
}

// messages returns the inbound messages received so far.
func (h *turnHarness) messages() []wireMsg {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]wireMsg(nil), h.msgs...)
}

func (h *turnHarness) toolResults() []voiceproto.ToolResultMessage {
	var out []voiceproto.ToolResultMessage
	for _, m := range h.messages() {
		if r, ok := m.msg.(voiceproto.ToolResultMessage); ok {
			out = append(out, r)
		}
	}
	return out
}

func (h *turnHarness) errors() []voiceproto.SessionErrorMessage {
	var out []voiceproto.SessionErrorMessage
	for _, m := range h.messages() {
		if r, ok := m.msg.(voiceproto.SessionErrorMessage); ok {
			out = append(out, r)
		}
	}
	return out
}

func (h *turnHarness) captions() []voiceproto.CaptionUpdateMessage {
	var out []voiceproto.CaptionUpdateMessage
	for _, m := range h.messages() {
		if r, ok := m.msg.(voiceproto.CaptionUpdateMessage); ok {
			out = append(out, r)
		}
	}
	return out
}

func (h *turnHarness) waitFor(what string, cond func() bool) {
	h.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	h.t.Fatalf("timed out waiting for %s", what)
}

func (h *turnHarness) waitToolResults(n int) {
	h.t.Helper()
	h.waitFor("tool results", func() bool { return len(h.toolResults()) >= n })
}

// waitClose waits for the server to close the socket with wantCode.
func (h *turnHarness) waitClose(wantCode int) {
	h.t.Helper()
	select {
	case <-h.closed:
	case <-time.After(5 * time.Second):
		h.t.Fatal("timed out waiting for close")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	ce, ok := h.closeErr.(*websocket.CloseError)
	if !ok || ce.Code != wantCode {
		h.t.Fatalf("close = %v, want code %d", h.closeErr, wantCode)
	}
}

func (h *turnHarness) start(utt string, stream uint32) {
	h.t.Helper()
	writeControl(h.t, h.conn, voiceproto.InputStartMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputStart, Epoch: h.ready.Epoch,
		UtteranceID: utt, StreamID: stream, Trigger: voiceproto.TriggerToggle, Audio: voiceproto.DefaultAudioFormat(),
	})
}

// frame sends one input frame whose payload is tag repeated size times.
func (h *turnHarness) frame(stream uint32, tag byte, size int) {
	h.t.Helper()
	if err := h.tryFrame(stream, tag, size); err != nil {
		h.t.Fatalf("WriteMessage: %v", err)
	}
}

func (h *turnHarness) tryFrame(stream uint32, tag byte, size int) error {
	h.mu.Lock()
	seq := h.seq[stream]
	h.seq[stream] = seq + 1
	h.mu.Unlock()
	raw, err := voiceproto.EncodeAudioFrame(voiceproto.AudioFrame{
		Version: voiceproto.ProtocolVersion, Kind: voiceproto.FrameKindInput,
		StreamID: stream, Epoch: h.ready.Epoch, Sequence: seq, Payload: bytes.Repeat([]byte{tag}, size),
	})
	if err != nil {
		h.t.Fatalf("EncodeAudioFrame: %v", err)
	}
	return h.conn.WriteMessage(websocket.BinaryMessage, raw)
}

func (h *turnHarness) end(utt string, stream uint32, disp voiceproto.InputDisposition, reason voiceproto.InputEndReason) {
	h.t.Helper()
	writeControl(h.t, h.conn, voiceproto.InputEndMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputEnd, Epoch: h.ready.Epoch,
		UtteranceID: utt, StreamID: stream, Disposition: disp, Reason: reason,
	})
}

// turn sends a complete committed utterance whose PCM is tag x (frames*size).
func (h *turnHarness) turn(utt string, stream uint32, tag byte, frames, size int) {
	h.t.Helper()
	h.start(utt, stream)
	for i := 0; i < frames; i++ {
		h.frame(stream, tag, size)
	}
	h.end(utt, stream, voiceproto.InputDispositionCommit, voiceproto.InputEndStop)
}

func (h *turnHarness) activity(p voiceproto.PresenceState) {
	h.t.Helper()
	writeControl(h.t, h.conn, voiceproto.ActivityUpdateMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeActivityUpdate, Epoch: h.ready.Epoch, Presence: p,
	})
}
