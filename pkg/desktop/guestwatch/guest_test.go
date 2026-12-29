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

package guestwatch

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/conduit"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/clock"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/grant"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/registry"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/relay"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/relay/relaytest"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/target"
	conduitv1 "github.com/GoogleCloudPlatform/scion/proto/conduit/v1"
)

const (
	testAlloc   = "alloc-1"
	testDesktop = "desk-1"
	testProject = "proj-1"
	testInc     = "7"
	testIssuer  = "scion-hub"
	frameW      = 4
	frameH      = 2
)

// captureServer is a recording RFB 3.8 capture source standing in for the
// guest's wayvnc. It records every byte a viewer delivers to it and counts
// every message that would have a side effect on the guest (input,
// clipboard, resize, lifecycle, extensions).
type captureServer struct {
	t  *testing.T
	ln net.Listener

	dials       atomic.Int32
	mu          sync.Mutex
	received    []byte
	sideEffects []byte // message types with guest side effects
	shared      []byte // ClientInit shared flags
	conns       []net.Conn
	marker      atomic.Uint32
	closed      chan struct{}
}

func newCaptureServer(t *testing.T) *captureServer {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	c := &captureServer{t: t, ln: ln, closed: make(chan struct{}, 16)}
	c.marker.Store(0x11)
	t.Cleanup(func() { _ = ln.Close() })
	go c.accept()
	return c
}

func (c *captureServer) dial(ctx context.Context) (io.ReadWriteCloser, error) {
	c.dials.Add(1)
	var d net.Dialer
	return d.DialContext(ctx, "tcp", c.ln.Addr().String())
}

func (c *captureServer) accept() {
	for {
		conn, err := c.ln.Accept()
		if err != nil {
			return
		}
		c.mu.Lock()
		c.conns = append(c.conns, conn)
		c.mu.Unlock()
		go c.serve(conn)
	}
}

func (c *captureServer) record(b []byte) {
	c.mu.Lock()
	c.received = append(c.received, b...)
	c.mu.Unlock()
}

func (c *captureServer) readN(conn net.Conn, n int) ([]byte, error) {
	b := make([]byte, n)
	if _, err := io.ReadFull(conn, b); err != nil {
		return nil, err
	}
	c.record(b)
	return b, nil
}

// frame is a raw FramebufferUpdate of the whole 4x2 screen, every pixel
// carrying the current marker (RFC 6143 §7.6.1, raw encoding, 32bpp).
func (c *captureServer) frame() []byte {
	b := []byte{0, 0, 0, 1, 0, 0, 0, 0, 0, frameW, 0, frameH, 0, 0, 0, 0}
	px := bytes.Repeat([]byte{byte(c.marker.Load()), 0, 0, 0}, frameW*frameH)
	return append(b, px...)
}

func (c *captureServer) serve(conn net.Conn) {
	defer func() {
		_ = conn.Close()
		c.closed <- struct{}{}
	}()
	if _, err := conn.Write([]byte("RFB 003.008\n")); err != nil {
		return
	}
	if _, err := c.readN(conn, 12); err != nil {
		return
	}
	_, _ = conn.Write([]byte{1, 1}) // one security type: None
	sec, err := c.readN(conn, 1)
	if err != nil || sec[0] != 1 {
		return
	}
	_, _ = conn.Write([]byte{0, 0, 0, 0}) // SecurityResult OK
	init, err := c.readN(conn, 1)
	if err != nil {
		return
	}
	c.mu.Lock()
	c.shared = append(c.shared, init[0])
	c.mu.Unlock()
	si := []byte{0, frameW, 0, frameH, 32, 24, 0, 1, 0, 255, 0, 255, 0, 255, 16, 8, 0, 0, 0, 0, 0, 0, 0, 5}
	_, _ = conn.Write(append(si, "guest"...))
	for {
		hdr, err := c.readN(conn, 1)
		if err != nil {
			return
		}
		switch hdr[0] {
		case 0:
			if _, err := c.readN(conn, 19); err != nil {
				return
			}
		case 2:
			h, err := c.readN(conn, 3)
			if err != nil {
				return
			}
			if _, err := c.readN(conn, 4*int(binary.BigEndian.Uint16(h[1:3]))); err != nil {
				return
			}
		case 3:
			if _, err := c.readN(conn, 9); err != nil {
				return
			}
			if _, err := conn.Write(c.frame()); err != nil {
				return
			}
		default:
			// Any other message reaching the capture source is a guest side
			// effect; this recorder stops parsing at the first one.
			c.mu.Lock()
			c.sideEffects = append(c.sideEffects, hdr[0])
			c.mu.Unlock()
			return
		}
	}
}

func (c *captureServer) snapshot() (received, sideEffects, shared []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]byte(nil), c.received...), append([]byte(nil), c.sideEffects...), append([]byte(nil), c.shared...)
}

// pushFrame sends an unsolicited frame on every live capture connection.
func (c *captureServer) pushFrame() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, conn := range c.conns {
		_, _ = conn.Write(c.frame())
	}
}

// world is a real relay node, a real guest Conduit session and the hub's
// grant signer.
type world struct {
	t       *testing.T
	w       *relaytest.World
	node    *relaytest.Node
	clk     *clock.Fake
	signer  *grant.Signer
	keys    *target.KeyHolder
	replay  grant.ReplayCache
	credExp atomic.Int64
	capture *captureServer

	mu       sync.Mutex
	denials  []DenialKind
	renewals chan renewalOutcome
}

type renewalOutcome struct {
	streamID uint32
	until    time.Time
	err      error
}

func newWorld(t *testing.T) *world {
	t.Helper()
	now := time.Now().Truncate(time.Second)
	ring := grant.KeyRing{}
	k, err := grant.NewRingKey(now.Add(-time.Hour), now.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	ring.Keys = []grant.RingKey{k}
	signer, err := ring.Signer(now)
	if err != nil {
		t.Fatal(err)
	}
	keys := &target.KeyHolder{}
	if err := keys.Set(ring.PublicKeys(now)); err != nil {
		t.Fatal(err)
	}
	rw := relaytest.NewWorld(t)
	x := &world{
		t: t, w: rw, node: rw.StartNode("relay-a", nil), clk: clock.NewFake(now), signer: signer, keys: keys,
		capture: newCaptureServer(t), renewals: make(chan renewalOutcome, 16),
	}
	x.replay = grant.NewMemoryReplayCache(x.clk.Now, 0)
	x.credExp.Store(now.Add(10 * time.Minute).UnixNano())
	rw.SetPrincipal("guest", relay.Principal{Kind: registry.PrincipalDesktop, ID: testAlloc, ProjectID: testProject, ExecScope: testDesktop, Incarnation: testInc})
	return x
}

func (x *world) guest() *Guest {
	return &Guest{
		AllocationID: testAlloc, ProjectID: testProject, Keys: x.keys, Replay: x.replay, Issuer: testIssuer, Clock: x.clk,
		CredentialExpiry: func() time.Time { return time.Unix(0, x.credExp.Load()) },
		DialCapture:      x.capture.dial,
		OnDeny: func(_ uint32, d Denial) {
			x.mu.Lock()
			x.denials = append(x.denials, d.Kind)
			x.mu.Unlock()
		},
		OnRenewal: func(id uint32, until time.Time, err error) { x.renewals <- renewalOutcome{id, until, err} },
	}
}

// connect dials the guest's Conduit session; the relay's view of it is
// returned.
func (x *world) connect(g *Guest) (*conduitv1.Welcome, conduit.LocalSession) {
	x.t.Helper()
	_, wel := x.node.MustDial("guest", Hello(testAlloc, testInc), g.Configure(conduit.Config{}))
	rs, _, ok := x.node.Relay.Local(context.Background(), wel.GetSessionId())
	if !ok {
		x.t.Fatal("relay does not hold the guest session")
	}
	return wel, rs
}

func (x *world) claims(wel *conduitv1.Welcome, authz time.Duration) grant.Claims {
	now := x.clk.Now()
	return grant.Claims{
		Issuer: testIssuer, Subject: "user:viewer-1", ProjectID: testProject,
		Target: grant.Target{Kind: grant.TargetKindDesktop, ID: testAlloc, EndpointIncarnation: testInc,
			SessionID: wel.GetSessionId(), ConnectionEpoch: wel.GetConnectionEpoch()},
		Stream:    grant.StreamHeader{Kind: grant.StreamKindDesktopWatch, Params: grant.DesktopWatchParams()},
		NotBefore: now, Expiry: now.Add(30 * time.Second),
		AuthzUntil: now.Add(authz), AuthzInterval: authz, Via: grant.ViaWatch,
	}
}

func (x *world) mint(c grant.Claims) []byte {
	x.t.Helper()
	tok, err := grant.Mint(x.signer, c)
	if err != nil {
		x.t.Fatal(err)
	}
	return tok
}

// open opens a watch stream on the guest session sessionID through the
// relay, as the hub does.
func (x *world) open(sessionID string, kind conduitv1.StreamKind, params map[string]string, tok []byte) (conduit.Stream, relay.TargetStream, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	st, ids, _, err := x.node.Relay.OpenLocalWithSession(ctx, sessionID,
		registry.Want{ProjectID: testProject, ExecScope: testDesktop, Incarnation: testInc},
		&conduitv1.StreamOpen{Kind: kind, Params: params, Grant: tok})
	return st, ids, err
}

func (x *world) openWatch(wel *conduitv1.Welcome, authz time.Duration) (conduit.Stream, relay.TargetStream, grant.Claims) {
	x.t.Helper()
	c := x.claims(wel, authz)
	c.JTI, _ = grant.NewJTI()
	st, ids, err := x.open(wel.GetSessionId(), conduitv1.StreamKind_STREAM_KIND_DESKTOP_WATCH, grant.DesktopWatchParams(), x.mint(c))
	if err != nil {
		x.t.Fatalf("open watch: %v", err)
	}
	return st, ids, c
}

func (x *world) renewal(open grant.Claims, streamID uint32, until time.Time) []byte {
	x.t.Helper()
	now := x.clk.Now()
	tok, err := grant.MintRenewal(x.signer, grant.RenewalClaims{
		Issuer: open.Issuer, Subject: open.Subject, ProjectID: open.ProjectID, Target: open.Target,
		Stream: open.Stream, Via: open.Via, StreamID: streamID, OpenJTI: open.JTI,
		AuthzUntil: until, NotBefore: now, Expiry: now.Add(30 * time.Second),
	})
	if err != nil {
		x.t.Fatal(err)
	}
	return tok
}

func (x *world) waitRenewal() renewalOutcome {
	x.t.Helper()
	return relaytest.Wait(x.t, x.renewals, "renewal outcome")
}

// viewer is the browser side of a watch stream, as the hub relays it.
type viewer struct {
	t  *testing.T
	st conduit.Stream
}

func (v viewer) read(n int) []byte {
	v.t.Helper()
	b := make([]byte, n)
	if _, err := io.ReadFull(v.st, b); err != nil {
		v.t.Fatalf("viewer read: %v", err)
	}
	return b
}

func (v viewer) write(b []byte) {
	v.t.Helper()
	if _, err := v.st.Write(b); err != nil {
		v.t.Fatalf("viewer write: %v", err)
	}
}

// handshake runs the RFB 3.8 handshake, asking for an exclusive session
// (which the guest must turn into a shared one).
func (v viewer) handshake() {
	v.t.Helper()
	if got := v.read(12); string(got) != "RFB 003.008\n" {
		v.t.Fatalf("server version %q", got)
	}
	v.write([]byte("RFB 003.008\n"))
	if got := v.read(2); got[0] != 1 || got[1] != 1 {
		v.t.Fatalf("security types %v", got)
	}
	v.write([]byte{1})
	if got := v.read(4); !bytes.Equal(got, []byte{0, 0, 0, 0}) {
		v.t.Fatalf("security result %v", got)
	}
	v.write([]byte{0}) // exclusive ClientInit
	si := v.read(24)
	v.read(int(binary.BigEndian.Uint32(si[20:24])))
}

// frame reads one raw 4x2 FramebufferUpdate and returns its marker.
func (v viewer) frame() byte {
	v.t.Helper()
	b := v.read(16 + 4*frameW*frameH)
	if b[0] != 0 || binary.BigEndian.Uint16(b[2:4]) != 1 {
		v.t.Fatalf("not a framebuffer update: %x", b[:16])
	}
	return b[16]
}

func (x *world) denialKinds() []DenialKind {
	x.mu.Lock()
	defer x.mu.Unlock()
	return append([]DenialKind(nil), x.denials...)
}

func closeCode(err error) (uint32, string) {
	var ce *conduit.CloseError
	if errors.As(err, &ce) {
		return ce.Code, ce.Reason
	}
	return 0, ""
}

// readClosed waits for the viewer side to end and returns its close error.
func readClosed(t *testing.T, st conduit.Stream) error {
	t.Helper()
	errc := make(chan error, 1)
	go func() {
		b := make([]byte, 4096)
		for {
			if _, err := st.Read(b); err != nil {
				errc <- err
				return
			}
		}
	}()
	select {
	case err := <-errc:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("viewer stream did not end")
		return nil
	}
}

// On one open stream, after valid negotiation and a real frame, keyboard,
// pointer, clipboard writes, remote resize, lifecycle and known extensions
// are refused whether they arrive coalesced with display requests or split
// byte by byte; display traffic keeps working; the capture source sees only
// display traffic and a shared ClientInit; an unknown extension then ends
// the stream.
func TestWatchOnlyOnOpenStreamAfterFrame(t *testing.T) {
	x := newWorld(t)
	g := x.guest()
	wel, _ := x.connect(g)
	st, _, _ := x.openWatch(wel, time.Minute)
	v := viewer{t, st}
	v.handshake()
	v.write(cat(setPixelFormat(), setEncodings(0, -223, -308, -309), fbUpdateRequest(false)))
	if m := v.frame(); m != 0x11 {
		t.Fatalf("first frame marker %x", m)
	}

	// Coalesced: every denied message packed with display requests in one write.
	x.capture.marker.Store(0x22)
	v.write(cat(
		keyEvent(true, 0x72), pointerEvent(1, 1, 1), clientCutText("secret"),
		setDesktopSize(1920, 1080, 1), xvp(3), enableContinuousUpdates(), clientFence([]byte("x")),
		fbUpdateRequest(true),
	))
	if m := v.frame(); m != 0x22 {
		t.Fatalf("frame after coalesced denials %x", m)
	}

	// Fragmented: the same denials one byte per write, then a request.
	x.capture.marker.Store(0x33)
	for _, b := range cat(keyEvent(false, 0x72), pointerEvent(0, 2, 2), extendedCutText([]byte("clip")), setDesktopSize(800, 600, 1)) {
		v.write([]byte{b})
	}
	fr := fbUpdateRequest(true)
	v.write(fr[:3])
	v.write(fr[3:])
	if m := v.frame(); m != 0x33 {
		t.Fatalf("frame after fragmented denials %x", m)
	}

	received, sideEffects, shared := x.capture.snapshot()
	if len(sideEffects) != 0 {
		t.Fatalf("guest side effects: message types %v reached the capture source", sideEffects)
	}
	if !bytes.Equal(shared, []byte{1}) {
		t.Fatalf("ClientInit shared flags %v, want [1]", shared)
	}
	wantReceived := cat([]byte("RFB 003.008\n"), []byte{1, 1}, setPixelFormat(), setEncodings(0, -223), fbUpdateRequest(false),
		fbUpdateRequest(true), fbUpdateRequest(true))
	if !bytes.Equal(received, wantReceived) {
		t.Fatalf("capture source received\n %x\nwant\n %x", received, wantReceived)
	}
	wantDenials := []DenialKind{DenyEncoding, DenyEncoding,
		DenyKeyboard, DenyPointer, DenyClipboardWrite, DenyResize, DenyLifecycle, DenyExtension, DenyExtension,
		DenyKeyboard, DenyPointer, DenyClipboardWrite, DenyResize}
	if got := x.denialKinds(); len(got) != len(wantDenials) {
		t.Fatalf("denials %v, want %v", got, wantDenials)
	}

	// An extension of unknown length ends the stream, forwarding nothing.
	v.write([]byte{127, 0, 0, 0})
	code, reason := closeCode(readClosed(t, st))
	if code != conduit.CloseForbidden || reason != ReasonWatchOnly {
		t.Fatalf("close %d %q, want 4403 %s", code, reason, ReasonWatchOnly)
	}
	if _, sideEffects, _ = x.capture.snapshot(); len(sideEffects) != 0 {
		t.Fatalf("guest side effects after refusal: %v", sideEffects)
	}
}

// openRunning opens a watch stream and completes the handshake and a first
// frame.
func (x *world) openRunning(wel *conduitv1.Welcome, authz time.Duration) (viewer, relay.TargetStream, grant.Claims) {
	x.t.Helper()
	st, ids, c := x.openWatch(wel, authz)
	v := viewer{x.t, st}
	v.handshake()
	v.write(fbUpdateRequest(false))
	v.frame()
	return v, ids, c
}

// expireAndCheck advances the guest clock past at and verifies the stream
// ended with authz_expired, the capture connection closed, and no frame
// flows to the viewer and no request to the capture source afterwards. No
// hub renewal is delivered: the guest enforces the deadline on its own.
func (x *world) expireAndCheck(v viewer, before, at time.Duration) {
	x.t.Helper()
	x.clk.Advance(before)
	if x.capture.dials.Load() == 0 {
		x.t.Fatal("no capture dial")
	}
	// Still open just before the deadline.
	v.write(fbUpdateRequest(true))
	v.frame()
	recvBefore, _, _ := x.capture.snapshot()
	x.clk.Advance(at - before)
	code, reason := closeCode(readClosed(x.t, v.st))
	if code != conduit.CloseUnauthenticated || reason != ReasonExpired {
		x.t.Fatalf("close %d %q, want 4401 %s", code, reason, ReasonExpired)
	}
	relaytest.Wait(x.t, x.capture.closed, "capture connection closed")
	x.capture.pushFrame()
	_, _ = v.st.Write(fbUpdateRequest(true))
	recvAfter, _, _ := x.capture.snapshot()
	if !bytes.Equal(recvBefore, recvAfter) {
		x.t.Fatalf("capture source received %x after the deadline", recvAfter[len(recvBefore):])
	}
}

// Grant expiry earlier than the guest credential: the open stream ends at
// the grant deadline with no hub contact.
func TestWatchLocalExpiryGrantFirst(t *testing.T) {
	x := newWorld(t)
	g := x.guest()
	wel, _ := x.connect(g)
	v, _, _ := x.openRunning(wel, time.Minute)
	x.expireAndCheck(v, 59*time.Second, 60*time.Second)
	if g.OpenStreams() != 0 {
		t.Fatalf("open streams %d", g.OpenStreams())
	}
}

// Guest credential expiry earlier than the grant: the stream ends at the
// credential expiry, and a credential refresh after the open does not
// extend it.
func TestWatchLocalExpiryCredentialFirst(t *testing.T) {
	x := newWorld(t)
	g := x.guest()
	x.credExp.Store(x.clk.Now().Add(30 * time.Second).UnixNano())
	wel, _ := x.connect(g)
	v, _, _ := x.openRunning(wel, time.Minute)
	// The guest refreshes its credential: the issued grant is not extended.
	x.credExp.Store(x.clk.Now().Add(10 * time.Minute).UnixNano())
	x.expireAndCheck(v, 29*time.Second, 30*time.Second)
}

// A renewal can extend an open stream only up to the credential expiry;
// once expired, a renewal cannot reopen it, and a fresh grant on a new
// stream works.
func TestWatchRenewalCappedAndNoReopen(t *testing.T) {
	x := newWorld(t)
	g := x.guest()
	x.credExp.Store(x.clk.Now().Add(90 * time.Second).UnixNano())
	wel, rs := x.connect(g)
	v, ids, open := x.openRunning(wel, time.Minute)

	x.clk.Advance(30 * time.Second)
	if err := rs.RefreshAuth(x.renewal(open, ids.StreamID, x.clk.Now().Add(time.Minute)), ids.StreamID); err != nil {
		t.Fatal(err)
	}
	r := x.waitRenewal()
	if r.err != nil || !r.until.Equal(time.Unix(0, x.credExp.Load())) {
		t.Fatalf("renewal = %v %v, want capped at the credential expiry", r.until, r.err)
	}
	// The renewed stream outlives the original grant deadline...
	x.clk.Advance(40 * time.Second)
	v.write(fbUpdateRequest(true))
	v.frame()
	// ...and ends at the credential expiry.
	x.clk.Advance(20 * time.Second)
	if code, _ := closeCode(readClosed(t, v.st)); code != conduit.CloseUnauthenticated {
		t.Fatalf("close code %d, want 4401", code)
	}
	// A renewal arriving after expiry cannot reopen it.
	if err := rs.RefreshAuth(x.renewal(open, ids.StreamID, x.clk.Now().Add(time.Minute)), ids.StreamID); err != nil {
		t.Fatal(err)
	}
	if r := x.waitRenewal(); !errors.Is(r.err, ErrUntracked) {
		t.Fatalf("renewal after expiry = %v, want ErrUntracked", r.err)
	}
	// Fresh authorization (credential refreshed, new grant) succeeds.
	x.credExp.Store(x.clk.Now().Add(10 * time.Minute).UnixNano())
	x.openRunning(wel, time.Minute)
}

// A renewal that is refused (wrong stream binding, replay) leaves the
// deadline unchanged: the stream still ends at its original deadline.
func TestWatchFailedRenewal(t *testing.T) {
	x := newWorld(t)
	g := x.guest()
	wel, rs := x.connect(g)
	v, ids, open := x.openRunning(wel, time.Minute)
	other := open
	other.JTI = "not-the-open-grant"
	if err := rs.RefreshAuth(x.renewal(other, ids.StreamID, x.clk.Now().Add(time.Minute+30*time.Second)), ids.StreamID); err != nil {
		t.Fatal(err)
	}
	if r := x.waitRenewal(); !errors.Is(r.err, grant.ErrStreamBinding) {
		t.Fatalf("mismatched renewal = %v", r.err)
	}
	x.clk.Advance(20 * time.Second)
	good := x.renewal(open, ids.StreamID, x.clk.Now().Add(50*time.Second))
	if err := rs.RefreshAuth(good, ids.StreamID); err != nil {
		t.Fatal(err)
	}
	if r := x.waitRenewal(); r.err != nil {
		t.Fatalf("renewal: %v", r.err)
	}
	if err := rs.RefreshAuth(good, ids.StreamID); err != nil {
		t.Fatal(err)
	}
	if r := x.waitRenewal(); r.err == nil {
		t.Fatal("a replayed renewal was accepted")
	}
	// Renewed to 70s after the open: 50s from now.
	x.expireAndCheck(v, 49*time.Second, 50*time.Second)
}

// A replacement connection fences the old one: the old session's grant
// cannot open a stream on the new session, a delayed renewal minted for the
// old epoch cannot move a new stream's deadline, and the replacement needs
// its own fresh grant.
func TestWatchReplacementSessionFencesOldEpoch(t *testing.T) {
	x := newWorld(t)
	g := x.guest()
	welA, _ := x.connect(g)
	_, idsA, openA := x.openRunning(welA, time.Minute)

	welB, rsB := x.connect(g)
	if welB.GetConnectionEpoch() <= welA.GetConnectionEpoch() {
		t.Fatalf("replacement epoch %d not after %d", welB.GetConnectionEpoch(), welA.GetConnectionEpoch())
	}
	// A's grant (cross-session replay) on B: refused, nothing dialed.
	dials := x.capture.dials.Load()
	staleOpen := x.claims(welA, time.Minute)
	if _, _, err := x.open(welB.GetSessionId(), conduitv1.StreamKind_STREAM_KIND_DESKTOP_WATCH, grant.DesktopWatchParams(), x.mint(staleOpen)); err == nil {
		t.Fatal("a grant for the replaced session opened a stream on the replacement")
	}
	if x.capture.dials.Load() != dials {
		t.Fatal("a refused grant dialed the capture source")
	}
	// B with its own fresh grant works.
	vB, idsB, openB := x.openRunning(welB, time.Minute)
	// A delayed renewal for A's stream (old epoch) delivered on B for B's stream.
	stale := x.renewal(openA, idsB.StreamID, x.clk.Now().Add(2*time.Minute))
	if err := rsB.RefreshAuth(stale, idsB.StreamID); err != nil {
		t.Fatal(err)
	}
	if r := x.waitRenewal(); r.err == nil {
		t.Fatal("a renewal for the old epoch moved the new stream's deadline")
	}
	_ = idsA
	_ = openB
	x.expireAndCheck(vB, 59*time.Second, 60*time.Second)
}

// Nothing but the pinned watch stream is served: tcp (arbitrary TCP), pty,
// ssh, logs and events are refused before any grant check or capture dial,
// and every RPC (including lifecycle verbs) on the media session is
// refused.
func TestWatchDeniedSurfaces(t *testing.T) {
	x := newWorld(t)
	g := x.guest()
	wel, rs := x.connect(g)
	tcp := map[string]string{grant.ParamHost: "127.0.0.1", grant.ParamPort: "5900"}
	for kind, params := range map[conduitv1.StreamKind]map[string]string{
		conduitv1.StreamKind_STREAM_KIND_TCP:    tcp,
		conduitv1.StreamKind_STREAM_KIND_PTY:    {grant.ParamCols: "80", grant.ParamRows: "24", grant.ParamSession: "scion"},
		conduitv1.StreamKind_STREAM_KIND_SSH:    nil,
		conduitv1.StreamKind_STREAM_KIND_LOGS:   nil,
		conduitv1.StreamKind_STREAM_KIND_EVENTS: nil,
	} {
		// The relay refuses kinds the guest does not advertise; the guest
		// refuses them as well when opened directly on its session.
		if _, _, err := x.open(wel.GetSessionId(), kind, params, []byte("x")); err == nil {
			t.Fatalf("%v stream opened", kind)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, err := rs.OpenStream(ctx, &conduitv1.StreamOpen{Kind: kind, Params: params, Grant: []byte("x")})
		cancel()
		if code, reason := closeCode(err); code != conduit.CloseProtocolError || reason != ReasonUnsupportedKind {
			t.Fatalf("%v: %v, want 4400 %s", kind, err, ReasonUnsupportedKind)
		}
	}
	// A watch stream naming a port or another source (listener or arbitrary
	// local endpoint) is refused.
	c := x.claims(wel, time.Minute)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := rs.OpenStream(ctx, &conduitv1.StreamOpen{Kind: conduitv1.StreamKind_STREAM_KIND_DESKTOP_WATCH,
		Params: map[string]string{grant.ParamSource: grant.DesktopWatchSource, grant.ParamPort: "22"}, Grant: x.mint(c)})
	if code, _ := closeCode(err); code != conduit.CloseForbidden {
		t.Fatalf("watch with a port: %v", err)
	}
	if x.capture.dials.Load() != 0 {
		t.Fatalf("capture dialed %d times for refused streams", x.capture.dials.Load())
	}
	for _, path := range []string{"/stop", "/restart", "/input", "/exec"} {
		resp, err := rs.Call(ctx, &conduitv1.RpcRequest{Method: http.MethodPost, Path: path})
		if err != nil || resp.GetStatus() != http.StatusForbidden {
			t.Fatalf("RPC %s = %v, %v; want 403", path, resp, err)
		}
	}
}
