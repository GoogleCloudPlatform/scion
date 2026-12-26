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
	"bufio"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// fakeRFBServer is a minimal RFB 3.8 server that records what the client
// sends so tests can assert on handshake bytes and upstream writes.
type fakeRFBServer struct {
	t  *testing.T
	ln net.Listener

	version   string
	secTypes  []byte
	password  string // expected VNC auth password (type 2)
	failWith  string // reason text sent on auth failure
	failLen   *uint32
	width     uint16
	height    uint16
	pixelByte byte

	mu          sync.Mutex
	chosen      []byte // bytes received at the security-type selection point
	authFailed  bool
	initRead    bool
	encodings   []int32
	requests    []furReq
	conn        net.Conn
	inputBytes  atomic.Int64
	acceptedErr error
	respond     func(s *fakeRFBServer, conn net.Conn, req furReq) // per-request hook
}

type furReq struct {
	incremental bool
	w, h        uint16
}

func newFakeRFB(t *testing.T) *fakeRFBServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	s := &fakeRFBServer{t: t, ln: ln, version: RFBProtocolVersion38, secTypes: []byte{RFBSecurityVNCAuth}, width: 64, height: 48, pixelByte: 0x40}
	t.Cleanup(func() { _ = ln.Close() })
	return s
}

func (s *fakeRFBServer) addr() string { return s.ln.Addr().String() }

func (s *fakeRFBServer) serve() {
	go func() {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.mu.Lock()
		s.conn = conn
		s.mu.Unlock()
		defer func() { _ = conn.Close() }()
		s.handle(conn)
	}()
}

func (s *fakeRFBServer) handle(conn net.Conn) {
	br := bufio.NewReader(conn)
	_, _ = conn.Write([]byte(s.version))
	ver := make([]byte, 12)
	if _, err := io.ReadFull(br, ver); err != nil {
		return
	}
	if string(ver) == RFBProtocolVersion38 {
		_, _ = conn.Write(append([]byte{byte(len(s.secTypes))}, s.secTypes...))
	} else {
		return
	}
	_ = conn.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
	buf := make([]byte, 1)
	n, _ := br.Read(buf)
	_ = conn.SetReadDeadline(time.Time{})
	s.mu.Lock()
	s.chosen = append(s.chosen, buf[:n]...)
	s.mu.Unlock()
	if n == 0 {
		return
	}
	switch buf[0] {
	case RFBSecurityVNCAuth:
		var ch [16]byte
		for i := range ch {
			ch[i] = byte(i*7 + 3)
		}
		_, _ = conn.Write(ch[:])
		var resp [16]byte
		if _, err := io.ReadFull(br, resp[:]); err != nil {
			return
		}
		want, _ := vncAuthResponse(ch, []byte(s.password))
		if resp != want {
			s.mu.Lock()
			s.authFailed = true
			s.mu.Unlock()
			_, _ = conn.Write([]byte{0, 0, 0, 1})
			l := uint32(len(s.failWith))
			if s.failLen != nil {
				l = *s.failLen
			}
			var lb [4]byte
			binary.BigEndian.PutUint32(lb[:], l)
			_, _ = conn.Write(lb[:])
			_, _ = conn.Write([]byte(s.failWith))
			return
		}
		_, _ = conn.Write([]byte{0, 0, 0, 0})
	case RFBSecurityNone:
		_, _ = conn.Write([]byte{0, 0, 0, 0})
	default:
		return
	}
	if _, err := br.ReadByte(); err != nil { // ClientInit
		return
	}
	s.mu.Lock()
	s.initRead = true
	s.mu.Unlock()
	_, _ = conn.Write(EncodeRFBServerInit(s.width, s.height, "fake"))
	for {
		mt, err := br.ReadByte()
		if err != nil {
			return
		}
		switch mt {
		case RFBMsgSetPixelFormat:
			_, _ = io.CopyN(io.Discard, br, 19)
		case RFBMsgSetEncodings:
			var h [3]byte
			if _, err := io.ReadFull(br, h[:]); err != nil {
				return
			}
			cnt := int(binary.BigEndian.Uint16(h[1:3]))
			encs := make([]int32, cnt)
			for i := range encs {
				var e [4]byte
				if _, err := io.ReadFull(br, e[:]); err != nil {
					return
				}
				encs[i] = int32(binary.BigEndian.Uint32(e[:]))
			}
			s.mu.Lock()
			s.encodings = encs
			s.mu.Unlock()
		case RFBMsgFramebufferUpdateRequest:
			var r [9]byte
			if _, err := io.ReadFull(br, r[:]); err != nil {
				return
			}
			req := furReq{incremental: r[0] != 0, w: binary.BigEndian.Uint16(r[5:7]), h: binary.BigEndian.Uint16(r[7:9])}
			s.mu.Lock()
			s.requests = append(s.requests, req)
			hook := s.respond
			s.mu.Unlock()
			if hook != nil {
				hook(s, conn, req)
			} else if !req.incremental && req.w > 1 {
				s.sendRaw(conn, req.w, req.h)
			}
		case RFBMsgKeyEvent:
			s.inputBytes.Add(8)
			_, _ = io.CopyN(io.Discard, br, 7)
		case RFBMsgPointerEvent:
			s.inputBytes.Add(6)
			_, _ = io.CopyN(io.Discard, br, 5)
		default:
			s.inputBytes.Add(1)
		}
	}
}

func (s *fakeRFBServer) sendRaw(conn net.Conn, w, h uint16) {
	px := make([]byte, int(w)*int(h)*4)
	for i := range px {
		px[i] = s.pixelByte
	}
	for i := 3; i < len(px); i += 4 {
		px[i] = 0xFF
	}
	_, _ = conn.Write(EncodeRFBFramebufferUpdateRaw(&Framebuffer{Width: w, Height: h, Pixels: px, CaptureHealthy: true}))
}

// sendDesktopSize writes an update containing only a DesktopSize rectangle.
func sendDesktopSize(conn net.Conn, w, h uint16) {
	msg := []byte{RFBMsgFramebufferUpdate, 0, 0, 1}
	rect := make([]byte, 12)
	binary.BigEndian.PutUint16(rect[4:6], w)
	binary.BigEndian.PutUint16(rect[6:8], h)
	enc := RFBEncodingDesktopSize
	binary.BigEndian.PutUint32(rect[8:12], uint32(enc))
	_, _ = conn.Write(append(msg, rect...))
}

func (s *fakeRFBServer) snapshot() (chosen []byte, authFailed, initRead bool, encs []int32, reqs []furReq) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]byte(nil), s.chosen...), s.authFailed, s.initRead, append([]int32(nil), s.encodings...), append([]furReq(nil), s.requests...)
}

func runSource(t *testing.T, src *RFBCaptureSource) (errc chan error, frames chan *Framebuffer) {
	t.Helper()
	errc = make(chan error, 1)
	frames = make(chan *Framebuffer, 64)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() {
		errc <- src.Start(ctx, func(fb *Framebuffer) {
			select {
			case frames <- fb:
			default:
			}
		})
	}()
	return errc, frames
}

func waitErr(t *testing.T, errc chan error) error {
	t.Helper()
	select {
	case err := <-errc:
		require.Error(t, err)
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("source did not fail closed in time")
		return nil
	}
}

func TestRFBSecurityVNCAuthSuccess(t *testing.T) {
	s := newFakeRFB(t)
	s.password = "secret"
	s.serve()
	src := NewRFBCaptureSource(s.addr(), 1)
	require.NoError(t, src.RequireVNCAuth([]byte("secret")))
	_, frames := runSource(t, src)
	select {
	case fb := <-frames:
		require.True(t, fb.CaptureHealthy)
		require.Equal(t, uint16(64), fb.Width)
	case <-time.After(5 * time.Second):
		t.Fatal("no frame after successful VNC authentication")
	}
	chosen, _, _, encs, _ := s.snapshot()
	require.Equal(t, []byte{RFBSecurityVNCAuth}, chosen)
	require.Equal(t, []int32{RFBEncodingRaw, RFBEncodingDesktopSize}, encs)
}

func TestRFBSecurityWrongPasswordFailsClosedWithoutLeaks(t *testing.T) {
	s := newFakeRFB(t)
	s.password = "right-pw"
	s.failWith = "Authentication failed: hint=SERVER-REASON-TEXT"
	s.serve()
	src := NewRFBCaptureSource(s.addr(), 1)
	require.NoError(t, src.RequireVNCAuth([]byte("wrongpw1")))
	errc, frames := runSource(t, src)
	err := waitErr(t, errc)
	require.NotContains(t, err.Error(), "wrongpw1")
	require.NotContains(t, err.Error(), "right-pw")
	require.NotContains(t, err.Error(), "SERVER-REASON-TEXT")
	_, authFailed, initRead, _, _ := s.snapshot()
	require.True(t, authFailed)
	require.False(t, initRead, "ClientInit must not be sent after failed authentication")
	for len(frames) > 0 {
		require.False(t, (<-frames).CaptureHealthy, "no healthy frame after failed authentication")
	}
	require.Nil(t, src.LatestFrame())
	require.NotContains(t, fmtSprint(src), "wrongpw1")
}

func fmtSprint(v any) string {
	return fmt.Sprintf("%v|%+v|%#v", v, v, v)
}

func TestRFBSecurityHostileFailureReasonIsBounded(t *testing.T) {
	s := newFakeRFB(t)
	s.password = "right-pw"
	huge := uint32(0xFFFFFFFF)
	s.failLen = &huge
	s.serve()
	src := NewRFBCaptureSource(s.addr(), 1)
	require.NoError(t, src.RequireVNCAuth([]byte("wrongpw1")))
	errc, _ := runSource(t, src)
	require.Contains(t, waitErr(t, errc).Error(), "security failed")
}

func TestRFBSecurityNoDowngrade(t *testing.T) {
	cases := []struct {
		name       string
		offered    []byte
		wantChosen []byte
		wantErr    bool
	}{
		{"none and vncauth offered selects only vncauth", []byte{RFBSecurityNone, RFBSecurityVNCAuth}, []byte{RFBSecurityVNCAuth}, false},
		{"only none refused before any selection byte", []byte{RFBSecurityNone}, nil, true},
		{"only tight refused", []byte{16}, nil, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newFakeRFB(t)
			s.password = "secret"
			s.secTypes = tc.offered
			s.serve()
			src := NewRFBCaptureSource(s.addr(), 1)
			require.NoError(t, src.RequireVNCAuth([]byte("secret")))
			errc, frames := runSource(t, src)
			if tc.wantErr {
				err := waitErr(t, errc)
				require.Contains(t, err.Error(), "does not offer required security type")
			} else {
				select {
				case <-frames:
				case <-time.After(5 * time.Second):
					t.Fatal("no frame")
				}
			}
			chosen, _, _, _, _ := s.snapshot()
			require.Equal(t, tc.wantChosen, chosen)
		})
	}
}

func TestRFBSecurityDefaultPolicyRefusesVNCAuthOnlyServer(t *testing.T) {
	s := newFakeRFB(t)
	s.secTypes = []byte{RFBSecurityVNCAuth}
	s.serve()
	errc, _ := runSource(t, NewRFBCaptureSource(s.addr(), 1))
	require.Error(t, waitErr(t, errc))
	chosen, _, _, _, _ := s.snapshot()
	require.Empty(t, chosen)
}

func TestRFBSecurityRefusesOlderProtocolVersions(t *testing.T) {
	for _, v := range []string{"RFB 003.003\n", "RFB 003.007\n", "RFB 004.000\n", "HTTP/1.1 200\n"} {
		s := newFakeRFB(t)
		s.version = v
		s.serve()
		src := NewRFBCaptureSource(s.addr(), 1)
		require.NoError(t, src.RequireVNCAuth([]byte("secret")))
		errc, _ := runSource(t, src)
		require.Contains(t, waitErr(t, errc).Error(), "protocol 3.8", v)
	}
}

func TestRFBDesktopSizeLiveResize(t *testing.T) {
	s := newFakeRFB(t)
	s.password = "secret"
	s.width, s.height = 1280, 768
	s.respond = func(s *fakeRFBServer, conn net.Conn, req furReq) {
		// Full refreshes are answered at whatever size was requested; resizes
		// are pushed by the test below against the client's outstanding
		// incremental request.
		if !req.incremental && req.w > 1 {
			s.sendRaw(conn, req.w, req.h)
		}
	}
	push := func(w, h uint16) {
		s.mu.Lock()
		c := s.conn
		s.mu.Unlock()
		sendDesktopSize(c, w, h)
	}
	s.serve()
	src := NewRFBCaptureSource(s.addr(), 1)
	require.NoError(t, src.RequireVNCAuth([]byte("secret")))
	mux := NewSessionMultiplexer("alloc-resize", "resize", 1, 1, src)
	mux.Start(context.Background())
	t.Cleanup(func() { _ = mux.Close() })
	gate := mux.Gate()
	geom := func() (uint16, uint16) { st := mux.Status(); return st.Width, st.Height }

	require.Eventually(t, func() bool { w, h := geom(); return w == 1280 && h == 768 && mux.Status().FrameReady }, 5*time.Second, 10*time.Millisecond)
	gate.RegisterViewer("v1", "p1", "human", "owner")
	needs, obs, sg, cg := gate.ViewerNeedsRenewal("v1")
	_ = needs
	deliverAndAckForUnitTest(t, gate, "alloc-resize", "v1", "p1", src.LatestFrame())
	_ = obs
	_, _ = sg, cg

	push(1920, 1080)
	require.Eventually(t, func() bool { w, h := geom(); return w == 1920 && h == 1080 && mux.Status().FrameReady }, 8*time.Second, 10*time.Millisecond)
	needs, _, _, _ = gate.ViewerNeedsRenewal("v1")
	require.True(t, needs, "geometry change must require fresh viewer observation")
	push(1280, 768)
	require.Eventually(t, func() bool { w, h := geom(); return w == 1280 && h == 768 && mux.Status().FrameReady }, 8*time.Second, 10*time.Millisecond)

	// The refresh request follows the frame it belongs to, so wait for it.
	sawRefresh := func(w, h uint16, after int) int {
		_, _, _, _, reqs := s.snapshot()
		for i := after; i < len(reqs); i++ {
			if !reqs[i].incremental && reqs[i].w == w && reqs[i].h == h {
				return i + 1
			}
		}
		return -1
	}
	var at int
	require.Eventually(t, func() bool { at = sawRefresh(1920, 1080, 0); return at > 0 }, 3*time.Second, 10*time.Millisecond,
		"resize must trigger a non-incremental refresh at the new size")
	require.Eventually(t, func() bool { return sawRefresh(1280, 768, at) > 0 }, 3*time.Second, 10*time.Millisecond,
		"shrinking must trigger a non-incremental refresh at the new size")
}

func TestRFBDesktopSizeRejectsInvalidAndOversized(t *testing.T) {
	for _, tc := range []struct {
		name string
		w, h uint16
	}{
		{"zero", 0, 0},
		{"zero height", 640, 0},
		{"over dimension cap", 65535, 65535},
		{"over framebuffer byte cap", MaxRFBDimension, MaxRFBDimension},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newFakeRFB(t)
			s.password = "secret"
			s.respond = func(s *fakeRFBServer, conn net.Conn, req furReq) {
				if !req.incremental && req.w > 1 {
					sendDesktopSize(conn, tc.w, tc.h)
				}
			}
			s.serve()
			src := NewRFBCaptureSource(s.addr(), 1)
			require.NoError(t, src.RequireVNCAuth([]byte("secret")))
			errc, _ := runSource(t, src)
			require.Contains(t, waitErr(t, errc).Error(), "upstream RFB")
		})
	}
}

func TestRFBDesktopSizeRectsAreCheckedAgainstNewSize(t *testing.T) {
	s := newFakeRFB(t)
	s.password = "secret"
	s.respond = func(s *fakeRFBServer, conn net.Conn, req furReq) {
		if req.incremental || req.w <= 1 {
			return
		}
		// DesktopSize 32x32 then a Raw rect that fit the OLD 64x48 surface only.
		msg := []byte{RFBMsgFramebufferUpdate, 0, 0, 2}
		ds := make([]byte, 12)
		binary.BigEndian.PutUint16(ds[4:6], 32)
		binary.BigEndian.PutUint16(ds[6:8], 32)
		enc := RFBEncodingDesktopSize
		binary.BigEndian.PutUint32(ds[8:12], uint32(enc))
		raw := make([]byte, 12)
		binary.BigEndian.PutUint16(raw[0:2], 40) // x=40 fits 64 wide, not 32
		binary.BigEndian.PutUint16(raw[4:6], 8)
		binary.BigEndian.PutUint16(raw[6:8], 8)
		_, _ = conn.Write(append(append(msg, ds...), append(raw, make([]byte, 8*8*4)...)...))
	}
	s.serve()
	src := NewRFBCaptureSource(s.addr(), 1)
	require.NoError(t, src.RequireVNCAuth([]byte("secret")))
	errc, _ := runSource(t, src)
	require.Contains(t, waitErr(t, errc).Error(), "out-of-bounds")
}

func TestInputGateWatchOnly(t *testing.T) {
	var injected atomic.Int64
	sink := countingSink{n: &injected}
	g := NewInputGate(1, 1, sink)
	g.SetInstanceID("alloc-wo")
	g.EnableWatchOnly()
	g.UpdateFrame(MakeLiveTestFrame(16, 16, 1, 0x20))
	g.RegisterViewer("v1", "p1", "human", "owner")

	require.ErrorIs(t, g.ActivateOperator("alloc-wo", 1, "p1", "human", "v1"), ErrWatchOnly)
	st := g.Status()
	require.True(t, st.ControlPaused)
	require.Empty(t, st.ActiveOperatorID)
	require.Equal(t, int64(1), st.ControlGeneration)

	ok, reason := g.SubmitInput("v1", InputEvent{Kind: InputKindKey, Keysym: 'a', KeyDown: true})
	require.False(t, ok)
	require.Equal(t, RejectWatchOnly, reason)
	require.Zero(t, injected.Load())
	require.True(t, g.WatchOnly())
}

type countingSink struct{ n *atomic.Int64 }

func (c countingSink) InjectInput(InputEvent) error { c.n.Add(1); return nil }

func TestRFBInjectInputWatchOnlyWritesNothing(t *testing.T) {
	s := newFakeRFB(t)
	s.password = "secret"
	s.serve()
	src := NewRFBCaptureSource(s.addr(), 1)
	require.NoError(t, src.RequireVNCAuth([]byte("secret")))
	src.SetWatchOnly()
	_, frames := runSource(t, src)
	<-frames
	for _, ev := range []InputEvent{
		{Kind: InputKindKey, Keysym: 'a', KeyDown: true},
		{Kind: InputKindPointer, X: 1, Y: 1, ButtonMask: 1},
		{Kind: InputKindClipboard, Text: "x"},
	} {
		require.ErrorIs(t, src.InjectInput(ev), ErrWatchOnly)
	}
	time.Sleep(150 * time.Millisecond)
	require.Zero(t, s.inputBytes.Load(), "no input byte may reach the upstream")

	// Control: the same server accepts input from a source that is not
	// watch-only, proving the counter would have seen a write.
	s2 := newFakeRFB(t)
	s2.password = "secret"
	s2.serve()
	src2 := NewRFBCaptureSource(s2.addr(), 1)
	require.NoError(t, src2.RequireVNCAuth([]byte("secret")))
	_, frames2 := runSource(t, src2)
	<-frames2
	require.NoError(t, src2.InjectInput(InputEvent{Kind: InputKindKey, Keysym: 'a', KeyDown: true}))
	require.Eventually(t, func() bool { return s2.inputBytes.Load() > 0 }, 2*time.Second, 10*time.Millisecond)
}

func TestMuxWatchOnlySourceFixesCapabilityBeforeUse(t *testing.T) {
	src := NewRFBCaptureSource("127.0.0.1:1", 1)
	src.SetWatchOnly()
	mux := NewSessionMultiplexer("alloc-wo", "wo", 1, 1, src)
	t.Cleanup(func() { _ = mux.Close() })
	require.True(t, mux.Gate().WatchOnly())
	mux.Gate().RegisterViewer("v1", "p1", "human", "owner")
	require.ErrorIs(t, mux.ActivateOperator("alloc-wo", 1, "p1", "human", "v1"), ErrWatchOnly)
}

func TestTunnelLossMasksCaptureAndEndsViewerStreams(t *testing.T) {
	s := newFakeRFB(t)
	s.password = "secret"
	s.serve()
	src := NewRFBCaptureSource(s.addr(), 1)
	require.NoError(t, src.RequireVNCAuth([]byte("secret")))
	src.SetWatchOnly()
	mux := NewSessionMultiplexer("alloc-loss", "loss", 1, 1, src)
	mux.Start(context.Background())
	t.Cleanup(func() { _ = mux.Close() })
	require.Eventually(t, func() bool { return mux.Status().FrameReady }, 5*time.Second, 10*time.Millisecond)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = mux.ServeViewerWS(w, r, ViewerIdentity{PrincipalID: "p1", PrincipalKind: "human", Role: "viewer"})
	}))
	t.Cleanup(srv.Close)
	ws, _ := dialRFBViewer(t, "ws"+strings.TrimPrefix(srv.URL, "http"))
	require.Eventually(t, func() bool { return mux.LiveViewerCount() == 1 }, 2*time.Second, 10*time.Millisecond)

	// Drop the forward.
	s.mu.Lock()
	_ = s.conn.Close()
	s.mu.Unlock()

	require.Eventually(t, func() bool {
		st := mux.Status()
		return !st.FrameReady && !st.CaptureHealthy
	}, 3*time.Second, 5*time.Millisecond, "capture must be unready immediately on tunnel loss")
	require.Nil(t, src.LatestFrame(), "no stale frame may remain cached")
	require.Eventually(t, func() bool { return mux.LiveViewerCount() == 0 }, 3*time.Second, 10*time.Millisecond)
	_ = ws.SetReadDeadline(time.Now().Add(3 * time.Second))
	for {
		if _, _, err := ws.ReadMessage(); err != nil {
			break // stream ended
		}
	}
}
