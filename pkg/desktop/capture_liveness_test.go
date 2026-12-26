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

package desktop

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// liveEvent is one input event the mock RFB consumer actually processed.
type liveEvent struct {
	conn   int
	key    bool
	keysym uint32
	down   bool
	mask   uint8
}

// liveRFBConn is one accepted connection of the mock RFB server. It reads the
// raw socket without any read-ahead buffer, so bytes sent while it is frozen
// stay in the kernel receive buffer exactly as they would for a stopped
// process.
type liveRFBConn struct {
	srv       *liveRFBServer
	idx       int
	conn      net.Conn
	frozen    atomic.Bool
	parked    atomic.Bool
	killed    atomic.Bool
	lastReply atomic.Int64
	probes    atomic.Int64
	heldKeys  map[uint32]bool
	heldMask  uint8
}

type liveRFBServer struct {
	t  *testing.T
	ln net.Listener

	// probeHook, when set, replaces the default answer to a liveness probe on
	// the first connection (it runs on that connection's serving goroutine).
	probeHook atomic.Pointer[func(c *liveRFBConn)]

	mu     sync.Mutex
	conns  []*liveRFBConn
	events []liveEvent
	// Host-level state, released when a consumer dies (as a compositor does
	// when a virtual input device is destroyed).
	hostKeys map[uint32]bool
	hostMask uint8
}

func newLiveRFBServer(t *testing.T) *liveRFBServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	s := &liveRFBServer{t: t, ln: ln, hostKeys: map[uint32]bool{}}
	t.Cleanup(func() {
		_ = ln.Close()
		s.mu.Lock()
		for _, c := range s.conns {
			c.killed.Store(true)
		}
		s.mu.Unlock()
	})
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			s.mu.Lock()
			c := &liveRFBConn{srv: s, idx: len(s.conns), conn: conn, heldKeys: map[uint32]bool{}}
			s.conns = append(s.conns, c)
			s.mu.Unlock()
			go c.serve()
		}
	}()
	return s
}

func (s *liveRFBServer) addr() string { return s.ln.Addr().String() }

func (s *liveRFBServer) conn(i int) *liveRFBConn {
	s.mu.Lock()
	defer s.mu.Unlock()
	if i >= len(s.conns) {
		return nil
	}
	return s.conns[i]
}

func (s *liveRFBServer) connCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.conns)
}

func (s *liveRFBServer) eventsFor(conn int) []liveEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []liveEvent
	for _, e := range s.events {
		if e.conn == conn {
			out = append(out, e)
		}
	}
	return out
}

func (s *liveRFBServer) allEvents() []liveEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]liveEvent(nil), s.events...)
}

func (s *liveRFBServer) allEventsBefore(conn int) []liveEvent {
	var out []liveEvent
	for _, e := range s.allEvents() {
		if e.conn < conn {
			out = append(out, e)
		}
	}
	return out
}

func (s *liveRFBServer) hostHeld() (keys int, mask uint8) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.hostKeys), s.hostMask
}

// freeze stops the consumer reading its socket and returns once it has
// actually parked, so every later byte stays unread in the kernel buffer.
func (c *liveRFBConn) freeze() {
	c.frozen.Store(true)
	deadline := time.Now().Add(2 * time.Second)
	for !c.parked.Load() && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
}

func (c *liveRFBConn) unfreeze() {
	c.frozen.Store(false)
	c.parked.Store(false)
}

// kill models consumer process death: unread kernel-buffered bytes are never
// dispatched and everything it held down at the host is released.
func (c *liveRFBConn) kill() { c.killed.Store(true) }

// discardUnread reads and drops whatever is queued in the (frozen) consumer's
// receive buffer, returning the byte count. It only measures what the sender
// wrote; nothing is dispatched.
func (c *liveRFBConn) discardUnread() int {
	n := 0
	buf := make([]byte, 256)
	for {
		_ = c.conn.SetReadDeadline(time.Now().Add(40 * time.Millisecond))
		m, err := c.conn.Read(buf)
		n += m
		if err != nil {
			return n
		}
	}
}

func (c *liveRFBConn) writeRaw(b []byte) { _, _ = c.conn.Write(b) }

// waitKilled blocks the serving goroutine (a consumer stuck mid-update) until
// the consumer is killed or the deadline passes.
func (c *liveRFBConn) waitKilled(max time.Duration) {
	end := time.Now().Add(max)
	for !c.killed.Load() && time.Now().Before(end) {
		time.Sleep(2 * time.Millisecond)
	}
}

func (c *liveRFBConn) release() {
	s := c.srv
	s.mu.Lock()
	for ks := range c.heldKeys {
		delete(s.hostKeys, ks)
	}
	if c.heldMask != 0 {
		s.hostMask &^= c.heldMask
	}
	s.mu.Unlock()
}

func (c *liveRFBConn) readN(n int) ([]byte, error) {
	b := make([]byte, n)
	_ = c.conn.SetReadDeadline(time.Time{})
	_, err := io.ReadFull(c.conn, b)
	return b, err
}

func (c *liveRFBConn) serve() {
	defer func() { _ = c.conn.Close() }()
	defer c.release()
	marker := byte(0x30 + c.idx)
	full := MakeLiveTestFrame(16, 16, 1, marker)
	probe := &Framebuffer{Width: 1, Height: 1, SessionGeneration: 1, Pixels: []byte{marker, 0xEE, 0x11, 0xFF}}

	if _, err := c.conn.Write([]byte(RFBProtocolVersion38)); err != nil {
		return
	}
	if _, err := c.readN(12); err != nil {
		return
	}
	if _, err := c.conn.Write([]byte{1, RFBSecurityNone}); err != nil {
		return
	}
	if _, err := c.readN(1); err != nil {
		return
	}
	if _, err := c.conn.Write([]byte{0, 0, 0, 0}); err != nil {
		return
	}
	if _, err := c.readN(1); err != nil {
		return
	}
	if _, err := c.conn.Write(EncodeRFBServerInit(16, 16, "Liveness RFB")); err != nil {
		return
	}

	one := make([]byte, 1)
	for {
		if c.killed.Load() {
			return
		}
		if c.frozen.Load() {
			c.parked.Store(true)
			time.Sleep(2 * time.Millisecond)
			continue
		}
		_ = c.conn.SetReadDeadline(time.Now().Add(5 * time.Millisecond))
		if _, err := c.conn.Read(one); err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				continue
			}
			return
		}
		switch one[0] {
		case RFBMsgSetPixelFormat:
			_, err := c.readN(19)
			if err != nil {
				return
			}
		case RFBMsgSetEncodings:
			hdr, err := c.readN(3)
			if err != nil {
				return
			}
			if _, err := c.readN(int(binary.BigEndian.Uint16(hdr[1:3])) * 4); err != nil {
				return
			}
		case RFBMsgFramebufferUpdateRequest:
			req, err := c.readN(9)
			if err != nil {
				return
			}
			if req[0] != 0 {
				continue // incremental: idle desktop has no damage
			}
			if binary.BigEndian.Uint16(req[5:7]) == 1 {
				c.probes.Add(1)
				if hook := c.srv.probeHook.Load(); hook != nil && c.idx == 0 {
					(*hook)(c)
					continue
				}
				_, _ = c.conn.Write(EncodeRFBFramebufferUpdateRaw(probe))
			} else {
				_, _ = c.conn.Write(EncodeRFBFramebufferUpdateRaw(full))
			}
			c.lastReply.Store(time.Now().UnixNano())
		case RFBMsgKeyEvent:
			b, err := c.readN(7)
			if err != nil {
				return
			}
			ev := liveEvent{conn: c.idx, key: true, down: b[0] != 0, keysym: binary.BigEndian.Uint32(b[3:7])}
			c.srv.mu.Lock()
			c.srv.events = append(c.srv.events, ev)
			if ev.down {
				c.heldKeys[ev.keysym] = true
				c.srv.hostKeys[ev.keysym] = true
			} else {
				delete(c.heldKeys, ev.keysym)
				delete(c.srv.hostKeys, ev.keysym)
			}
			c.srv.mu.Unlock()
		case RFBMsgPointerEvent:
			b, err := c.readN(5)
			if err != nil {
				return
			}
			ev := liveEvent{conn: c.idx, mask: b[0]}
			c.srv.mu.Lock()
			c.srv.events = append(c.srv.events, ev)
			c.heldMask = b[0]
			c.srv.hostMask = b[0]
			c.srv.mu.Unlock()
		default:
			return
		}
	}
}

type liveHarness struct {
	srv  *liveRFBServer
	src  *RFBCaptureSource
	mux  *SessionMultiplexer
	gate *InputGate
}

const liveAlloc = "desk-live"

func newLiveHarness(t *testing.T, fence func(ctx context.Context) error) *liveHarness {
	t.Helper()
	return newLiveHarnessWith(t, func(*liveRFBServer) func(context.Context) error { return fence })
}

// killingFence returns a fence that kills the newest consumer (dropping its
// unread buffer) and counts invocations.
func killingFence(calls *atomic.Int64) func(*liveRFBServer) func(context.Context) error {
	return func(srv *liveRFBServer) func(context.Context) error {
		return func(context.Context) error {
			calls.Add(1)
			srv.conn(srv.connCount() - 1).kill()
			return nil
		}
	}
}

func newLiveHarnessWith(t *testing.T, mkFence func(*liveRFBServer) func(context.Context) error) *liveHarness {
	t.Helper()
	srv := newLiveRFBServer(t)
	src := NewRFBCaptureSource(srv.addr(), 1) // production liveness budget
	if fence := mkFence(srv); fence != nil {
		src.SetConsumerFence(fence)
	}
	mux := NewSessionMultiplexer(liveAlloc, "Live", 1, 1, src)
	mux.Start(context.Background())
	t.Cleanup(func() { _ = mux.Close() })
	require.Eventually(t, func() bool { return mux.Status().FrameReady }, 3*time.Second, 10*time.Millisecond)
	gate := mux.Gate()
	gate.RegisterViewer("v1", "op-1", "human", "owner")
	require.NoError(t, gate.ActivateOperator(liveAlloc, 1, "op-1", "human", "v1"))
	deliverAndAckForUnitTest(t, gate, liveAlloc, "v1", "op-1", src.LatestFrame())
	return &liveHarness{srv: srv, src: src, mux: mux, gate: gate}
}

func (h *liveHarness) key(keysym uint32, down bool) (bool, RejectionReason) {
	return h.gate.SubmitInput("v1", InputEvent{Kind: InputKindKey, Keysym: keysym, KeyDown: down})
}

func (h *liveHarness) unavailable() bool {
	st := h.mux.Status()
	return !st.FrameReady || st.CaptureStalled
}

func TestLiveness_ProductionDefaults(t *testing.T) {
	src := NewRFBCaptureSource("127.0.0.1:1", 1)
	assert.Equal(t, 500*time.Millisecond, src.livenessInterval)
	assert.Equal(t, 1500*time.Millisecond, src.livenessTimeout)
	assert.Equal(t, 5*time.Second, NewInputGate(1, 1, nil).captureStaleTimeout)
}

func TestLiveness_IdleServerStaysReadyAcrossProbeCycles(t *testing.T) {
	h := newLiveHarness(t, nil)
	deadline := time.Now().Add(3200 * time.Millisecond)
	flaps := 0
	for time.Now().Before(deadline) {
		st := h.mux.Status()
		if !st.FrameReady || st.CaptureStalled {
			flaps++
		}
		time.Sleep(20 * time.Millisecond)
	}
	assert.Zero(t, flaps, "healthy idle capture must never flap unready")
	assert.GreaterOrEqual(t, h.srv.conn(0).probes.Load(), int64(5), "several 500ms probe cycles must have been answered")
	ok, reason := h.key('a', true)
	assert.True(t, ok, "idle input must be accepted (reason=%s)", reason)
}

func TestLiveness_FrozenOpenSocketDeclaredWithinBudgetAcrossPhases(t *testing.T) {
	for _, phase := range []time.Duration{0, 250 * time.Millisecond, 490 * time.Millisecond} {
		phase := phase
		t.Run(phase.String(), func(t *testing.T) {
			h := newLiveHarness(t, nil)
			c := h.srv.conn(0)
			// Align to the last probe reply, then freeze at the requested phase.
			before := c.probes.Load()
			require.Eventually(t, func() bool { return c.probes.Load() > before }, 2*time.Second, time.Millisecond)
			time.Sleep(phase)
			frozenAt := time.Now()
			c.freeze()
			require.Eventually(t, h.unavailable, 3*time.Second, 2*time.Millisecond)
			elapsed := time.Since(frozenAt)
			assert.LessOrEqual(t, elapsed, 2500*time.Millisecond, "stall must be declared within 2.5s of the freeze")
			ok, _ := h.key('z', true)
			assert.False(t, ok)
		})
	}
}

func TestLiveness_OverdueProbeFencesInputWithoutTimerCallback(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = ln.Close() }()
	accepted := make(chan net.Conn, 1)
	go func() {
		c, _ := ln.Accept()
		accepted <- c
	}()
	client, err := net.Dial("tcp", ln.Addr().String())
	require.NoError(t, err)
	defer func() { _ = client.Close() }()
	peer := <-accepted
	defer func() { _ = peer.Close() }()

	src := NewRFBCaptureSource(ln.Addr().String(), 1)
	src.conn = client

	// Probe deadline still in the future: dispatched.
	src.probeDeadline = time.Now().Add(time.Minute)
	require.NoError(t, src.InjectInput(InputEvent{Kind: InputKindKey, Keysym: 'a', KeyDown: true}))
	buf := make([]byte, 64)
	_ = peer.SetReadDeadline(time.Now().Add(time.Second))
	n, err := peer.Read(buf)
	require.NoError(t, err)
	assert.Equal(t, len(EncodeRFBKeyEvent(true, 'a')), n)

	// Deadline already expired while no watchdog callback has run: fenced,
	// zero bytes written, and the fence is sticky.
	src.probeDeadline = time.Now().Add(-time.Millisecond)
	err = src.InjectInput(InputEvent{Kind: InputKindKey, Keysym: 'b', KeyDown: true})
	assert.ErrorIs(t, err, ErrCaptureOverdue)
	src.probeDeadline = time.Time{}
	err = src.InjectInput(InputEvent{Kind: InputKindPointer, ButtonMask: 1})
	assert.ErrorIs(t, err, ErrCaptureOverdue)
	_ = peer.SetReadDeadline(time.Now().Add(150 * time.Millisecond))
	n, err = peer.Read(buf)
	assert.Zero(t, n)
	// The overdue connection is dropped so the capture loop can recover; the
	// peer sees end-of-stream, never an input byte.
	assert.Error(t, err, "no byte may reach the peer once overdue")
}

// Without a consumer fence the stalled consumer cannot be proven unable to
// dispatch queued bytes, so control stays unavailable even when the peer
// resumes. The event written before detection is still delivered by the old
// consumer: closing the sender cannot retract it. That is the documented
// boundary; only events at or after expiry are rejected at the host.
func TestLiveness_NoFenceKeepsControlUnavailableAndDocumentsPreDetectionBoundary(t *testing.T) {
	h := newLiveHarness(t, nil)
	c := h.srv.conn(0)
	c.freeze()

	ok, reason := h.key('x', true)
	require.True(t, ok, "event written before detection is accepted (reason=%s)", reason)
	assert.Empty(t, h.srv.eventsFor(0), "frozen consumer has not dispatched it")

	require.Eventually(t, h.unavailable, 3*time.Second, 5*time.Millisecond)
	for _, r := range "STALLED-INPUT" {
		ok, _ := h.key(uint32(r), true)
		assert.False(t, ok)
	}

	c.unfreeze()
	require.Eventually(t, func() bool { return len(h.srv.eventsFor(0)) == 1 }, 2*time.Second, 5*time.Millisecond)
	time.Sleep(1200 * time.Millisecond) // >= 2 probe intervals
	evs := h.srv.eventsFor(0)
	require.Len(t, evs, 1, "only the pre-detection event may surface; fenced input never reaches the old consumer")
	assert.Equal(t, liveEvent{conn: 0, key: true, keysym: 'x', down: true}, evs[0])

	assert.True(t, h.unavailable(), "resumed old consumer must not restore readiness")
	assert.Equal(t, 1, h.srv.connCount(), "no reconnect without a consumer fence")
	ok, _ = h.key('y', true)
	assert.False(t, ok)
}

func TestLiveness_FrozenConsumerFencedAndRecoveredUnderNewGeneration(t *testing.T) {
	var srvRef atomic.Pointer[liveRFBServer]
	fenceEntered := make(chan struct{})
	releaseFence := make(chan struct{})
	var unreadAtFence atomic.Int64
	fence := func(ctx context.Context) error {
		close(fenceEntered)
		select {
		case <-releaseFence:
		case <-ctx.Done():
			return ctx.Err()
		}
		old := srvRef.Load().conn(0)
		unreadAtFence.Store(int64(old.discardUnread()))
		old.kill()
		return nil
	}
	h := newLiveHarness(t, fence)
	srvRef.Store(h.srv)
	old := h.srv.conn(0)

	// Held Shift and a pressed pointer button before the freeze.
	ok, reason := h.key(0xffe1, true)
	require.True(t, ok, reason)
	ok, reason = h.gate.SubmitInput("v1", InputEvent{Kind: InputKindPointer, ButtonMask: 1, X: 3, Y: 4})
	require.True(t, ok, reason)
	require.Eventually(t, func() bool { return len(h.srv.eventsFor(0)) == 2 }, 2*time.Second, 5*time.Millisecond)
	keys, mask := h.srv.hostHeld()
	require.Equal(t, 1, keys)
	require.Equal(t, uint8(1), mask)

	// Freeze with the socket open; the pre-detection event is genuinely
	// buffered, unread, in the consumer's kernel receive buffer.
	frozenAt := time.Now()
	old.freeze()
	ok, reason = h.key('p', true)
	require.True(t, ok, "pre-detection event is accepted (reason=%s)", reason)

	select {
	case <-fenceEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("stall never declared")
	}
	assert.LessOrEqual(t, time.Since(frozenAt), 2500*time.Millisecond)
	assert.True(t, h.unavailable())

	// Attempts after declaration: rejected, nothing written, nothing retried.
	for _, r := range "STALLED-INPUT" {
		ok, _ := h.key(uint32(r), true)
		assert.False(t, ok)
		ok, _ = h.key(uint32(r), false)
		assert.False(t, ok)
	}
	h.gate.mu.Lock()
	heldKeys, heldMask := len(h.gate.heldKeysyms), h.gate.heldPointerMask
	h.gate.mu.Unlock()
	assert.Zero(t, heldKeys, "held keys are forgotten on stall")
	assert.Zero(t, heldMask, "held buttons are forgotten on stall")

	close(releaseFence)
	require.Eventually(t, func() bool { return h.srv.connCount() == 2 }, 3*time.Second, 5*time.Millisecond)

	probeBytes := len(EncodeRFBFramebufferUpdateRequest(false, 0, 0, 1, 1))
	assert.Equal(t, int64(probeBytes+len(EncodeRFBKeyEvent(true, 'p'))), unreadAtFence.Load(),
		"the only bytes the sender wrote after the freeze are one liveness probe and the pre-detection event")
	assert.Len(t, h.srv.eventsFor(0), 2, "fenced consumer dispatched nothing more")
	require.Eventually(t, func() bool {
		keys, mask := h.srv.hostHeld()
		return keys == 0 && mask == 0
	}, 2*time.Second, 5*time.Millisecond, "host must be neutral after the old consumer is gone")

	// Recovery under a new generation, but not ready for input until a fresh
	// observation is acknowledged.
	require.Eventually(t, func() bool {
		st := h.mux.Status()
		return st.FrameReady && !st.CaptureStalled && st.SessionGeneration == 2
	}, 3*time.Second, 5*time.Millisecond)
	ok, reason = h.key('F', true)
	assert.False(t, ok)
	assert.Equal(t, RejectBlindInput, reason)

	deliverAndAckForUnitTest(t, h.gate, liveAlloc, "v1", "op-1", h.src.LatestFrame())
	ok, reason = h.key('F', true)
	require.True(t, ok, reason)
	ok, reason = h.key('F', false)
	require.True(t, ok, reason)
	require.Eventually(t, func() bool { return len(h.srv.eventsFor(1)) == 2 }, 2*time.Second, 5*time.Millisecond)

	time.Sleep(1200 * time.Millisecond) // >= 2 probe intervals: nothing replays
	assert.Equal(t, []liveEvent{
		{conn: 1, key: true, keysym: 'F', down: true},
		{conn: 1, key: true, keysym: 'F'},
	}, h.srv.eventsFor(1))
	for _, e := range h.srv.allEvents() {
		assert.NotEqual(t, uint32('p'), e.keysym, "pre-detection event must not be replayed")
		assert.NotEqual(t, uint32('S'), e.keysym, "fenced input must not be replayed")
	}
	keys, mask = h.srv.hostHeld()
	assert.Zero(t, keys)
	assert.Zero(t, mask)
	assert.True(t, h.mux.Status().FrameReady)
}

func TestLiveness_LateFrameFromStalledGenerationDoesNotRestoreReadiness(t *testing.T) {
	g := NewInputGate(1, 1, nil)
	g.UpdateFrame(MakeLiveTestFrame(16, 16, 1, 0x40))
	require.True(t, g.Status().FrameReady)

	g.MarkCaptureStalled()
	g.RecordCaptureLiveness() // arbitrary liveness cannot restore
	assert.False(t, g.Status().FrameReady)
	late := MakeLiveTestFrame(16, 16, 1, 0x41)
	late.Sequence = 9
	g.UpdateFrame(late)
	assert.False(t, g.Status().FrameReady, "late callback from the stalled generation is discarded")

	next := MakeLiveTestFrame(16, 16, 2, 0x42)
	g.UpdateFrame(next)
	st := g.Status()
	assert.True(t, st.FrameReady)
	assert.Equal(t, int64(2), st.SessionGeneration)
}

func (h *liveHarness) probeDeadlineSnapshot() time.Time {
	h.src.mu.Lock()
	defer h.src.mu.Unlock()
	return h.src.probeDeadline
}

// requireRecovered waits for the new generation, proves input is held back
// until a fresh acknowledged observation, and performs one fresh edit.
func (h *liveHarness) requireRecovered(t *testing.T, wantGen int64, conn int) {
	t.Helper()
	require.Eventually(t, func() bool {
		st := h.mux.Status()
		return st.FrameReady && !st.CaptureStalled && st.SessionGeneration == wantGen
	}, 4*time.Second, 5*time.Millisecond)
	ok, reason := h.key('F', true)
	assert.False(t, ok)
	assert.Equal(t, RejectBlindInput, reason)
	deliverAndAckForUnitTest(t, h.gate, liveAlloc, "v1", "op-1", h.src.LatestFrame())
	ok, reason = h.key('F', true)
	require.True(t, ok, reason)
	ok, reason = h.key('F', false)
	require.True(t, ok, reason)
	require.Eventually(t, func() bool { return len(h.srv.eventsFor(conn)) == 2 }, 2*time.Second, 5*time.Millisecond)
}

func TestLiveness_AnswerCompletingAfterDeadlineStillFencesAndRecovers(t *testing.T) {
	var fenceCalls atomic.Int64
	h := newLiveHarnessWith(t, killingFence(&fenceCalls))
	partial := make(chan struct{})
	submitted := make(chan struct{})
	hook := func(c *liveRFBConn) {
		enc := EncodeRFBFramebufferUpdateRaw(&Framebuffer{Width: 1, Height: 1, SessionGeneration: 1, Pixels: []byte{0x30, 0xEE, 0x11, 0xFF}})
		c.writeRaw(enc[:1]) // first byte arrives before the deadline
		close(partial)
		select {
		case <-submitted:
		case <-time.After(5 * time.Second):
		}
		c.writeRaw(enc[1:]) // body completes after the deadline
		c.waitKilled(2 * time.Second)
	}
	h.srv.probeHook.Store(&hook)

	<-partial
	var dl time.Time
	require.Eventually(t, func() bool { dl = h.probeDeadlineSnapshot(); return !dl.IsZero() }, time.Second, time.Millisecond)
	time.Sleep(time.Until(dl) + 20*time.Millisecond)
	ok, _ := h.key('q', true)
	assert.False(t, ok, "input after the probe deadline is fenced")
	close(submitted)

	h.requireRecovered(t, 2, 1)
	assert.Equal(t, int64(1), fenceCalls.Load())
	assert.Empty(t, h.srv.eventsFor(0), "overdue input never reached the old consumer")
	assert.Equal(t, 2, h.srv.connCount())
}

func TestLiveness_MessageStoppingMidBodyDeclaresStallAndRecovers(t *testing.T) {
	partialUpdate := EncodeRFBFramebufferUpdateRaw(MakeLiveTestFrame(16, 16, 1, 0x77))[:6]

	t.Run("probe-pending", func(t *testing.T) {
		var fenceCalls atomic.Int64
		h := newLiveHarnessWith(t, killingFence(&fenceCalls))
		hook := func(c *liveRFBConn) {
			c.writeRaw(partialUpdate)
			c.waitKilled(10 * time.Second)
		}
		h.srv.probeHook.Store(&hook)
		// Recovery is fast once the fence succeeds, so wait on the fence itself.
		require.Eventually(t, func() bool { return fenceCalls.Load() == 1 }, 4*time.Second, 2*time.Millisecond)
		ok, _ := h.key('m', true)
		assert.False(t, ok)
		h.srv.probeHook.Store(nil)
		h.requireRecovered(t, 2, 1)
		assert.Equal(t, int64(1), fenceCalls.Load())
		assert.Empty(t, h.srv.eventsFor(0))
	})

	t.Run("no-probe-pending", func(t *testing.T) {
		var fenceCalls atomic.Int64
		h := newLiveHarnessWith(t, killingFence(&fenceCalls))
		c := h.srv.conn(0)
		before := c.probes.Load()
		require.Eventually(t, func() bool { return c.probes.Load() > before }, 2*time.Second, time.Millisecond)
		time.Sleep(30 * time.Millisecond) // probe answered; next one is not yet due
		c.writeRaw(partialUpdate)
		// Recovery is fast once the fence succeeds, so wait on the fence itself.
		require.Eventually(t, func() bool { return fenceCalls.Load() == 1 }, 4*time.Second, 2*time.Millisecond)
		ok, _ := h.key('m', true)
		assert.False(t, ok)
		h.requireRecovered(t, 2, 1)
		assert.Equal(t, int64(1), fenceCalls.Load())
		assert.Empty(t, h.srv.eventsFor(0))
	})
}

func TestLiveness_BellAndCutTextDoNotAnswerProbe(t *testing.T) {
	h := newLiveHarness(t, nil)
	cutText := append([]byte{RFBMsgServerCutText, 0, 0, 0, 0, 0, 0, 2}, 'h', 'i')
	// The peer never answers a probe with an update; it only streams Bell and
	// ServerCutText every 200ms, before and after the probe comes due.
	noAnswer := func(c *liveRFBConn) {}
	h.srv.probeHook.Store(&noAnswer)
	startedAt := time.Now()
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		c := h.srv.conn(0)
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			case <-time.After(200 * time.Millisecond):
			}
			if i%2 == 0 {
				c.writeRaw([]byte{RFBMsgBell})
			} else {
				c.writeRaw(cutText)
			}
		}
	}()
	t.Cleanup(func() { close(stop); <-done })

	require.Eventually(t, h.unavailable, 3*time.Second, 5*time.Millisecond)
	assert.LessOrEqual(t, time.Since(startedAt), 2500*time.Millisecond,
		"non-update traffic must neither postpone the probe nor answer it")
	ok, _ := h.key('b', true)
	assert.False(t, ok)
	assert.Empty(t, h.srv.eventsFor(0))
}

func TestLiveness_FailingConsumerFenceFailsClosed(t *testing.T) {
	var fenceCalls atomic.Int64
	h := newLiveHarnessWith(t, func(*liveRFBServer) func(context.Context) error {
		return func(context.Context) error {
			fenceCalls.Add(1)
			return errors.New("cannot replace consumer")
		}
	})
	old := h.srv.conn(0)
	old.freeze()
	require.Eventually(t, func() bool { return fenceCalls.Load() == 1 }, 4*time.Second, 5*time.Millisecond)

	for i := 0; i < 3; i++ {
		ok, _ := h.key('n', true)
		assert.False(t, ok)
		time.Sleep(400 * time.Millisecond)
	}
	old.unfreeze() // even a resumed old consumer cannot restore control
	time.Sleep(1200 * time.Millisecond)

	assert.Equal(t, int64(1), fenceCalls.Load(), "no retry of a failed fence")
	assert.Equal(t, 1, h.srv.connCount(), "no reconnect after a failed fence")
	h.src.mu.Lock()
	gen := h.src.sessionGen
	h.src.mu.Unlock()
	assert.Equal(t, int64(1), gen)
	assert.Equal(t, int64(1), h.mux.Status().SessionGeneration)
	assert.True(t, h.unavailable())
	ok, _ := h.key('n', true)
	assert.False(t, ok)
}

// The answer's header arrives before the response deadline and its body only
// completes after it, with no input submitted in between: the late answer must
// still be treated as a missed deadline.
func TestLiveness_LateAnswerWithoutInputDeclaresStallAndRecovers(t *testing.T) {
	var fenceCalls atomic.Int64
	h := newLiveHarnessWith(t, killingFence(&fenceCalls))
	var used atomic.Bool
	hook := func(c *liveRFBConn) {
		enc := EncodeRFBFramebufferUpdateRaw(&Framebuffer{Width: 1, Height: 1, SessionGeneration: 1, Pixels: []byte{0x30, 0xEE, 0x11, 0xFF}})
		if used.Swap(true) {
			c.writeRaw(enc) // only the first probe gets the late answer
			return
		}
		time.Sleep(600 * time.Millisecond) // header lands well inside the response window
		c.writeRaw(enc[:4])                // header before the deadline
		var dl time.Time
		for dl.IsZero() {
			dl = h.probeDeadlineSnapshot()
			time.Sleep(time.Millisecond)
		}
		time.Sleep(time.Until(dl) + 50*time.Millisecond)
		c.writeRaw(enc[4:]) // body completes after the deadline
	}
	h.srv.probeHook.Store(&hook)

	require.Eventually(t, func() bool { return used.Load() }, 3*time.Second, 2*time.Millisecond)
	h.requireRecovered(t, 2, 1)
	assert.Equal(t, int64(1), fenceCalls.Load())
	assert.Empty(t, h.srv.allEventsBefore(1), "no input was ever submitted to the old consumer")
	assert.Equal(t, 2, h.srv.connCount())
}

func TestInputGate_SessionGenerationAdvanceReportedOnceAndNeverRegresses(t *testing.T) {
	gate := NewInputGate(1, 1, nil)
	var got []int64
	gate.SetOnSessionGeneration(func(g int64) { got = append(got, g) })

	gate.UpdateFrame(MakeLiveTestFrame(16, 16, 1, 0x40))
	gate.UpdateFrame(MakeLiveTestFrame(16, 16, 2, 0x41))
	gate.UpdateFrame(MakeLiveTestFrame(16, 16, 2, 0x42))
	gate.UpdateFrame(MakeLiveTestFrame(16, 16, 1, 0x43))

	assert.Equal(t, []int64{2}, got)
	assert.EqualValues(t, 2, gate.Status().SessionGeneration)
}
