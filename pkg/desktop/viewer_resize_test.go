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
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
)

// A DesktopSize-only update must not publish the zeroed reallocated surface;
// the first frame at the new geometry carries real pixels only.
func TestRFBDesktopSizeOnlyDoesNotPublishBlackFrame(t *testing.T) {
	s := newFakeRFB(t)
	s.password = "secret"
	s.width, s.height = 64, 48
	s.pixelByte = 0x7A
	var holdFull atomic.Bool
	s.respond = func(s *fakeRFBServer, conn net.Conn, req furReq) {
		if !req.incremental && req.w > 1 && !holdFull.Load() {
			s.sendRaw(conn, req.w, req.h)
		}
	}
	s.serve()
	src := NewRFBCaptureSource(s.addr(), 1)
	require.NoError(t, src.RequireVNCAuth([]byte("secret")))
	errc, frames := runSource(t, src)

	require.Eventually(t, func() bool { return len(frames) > 0 }, 5*time.Second, 10*time.Millisecond)
	for len(frames) > 0 {
		<-frames
	}

	holdFull.Store(true)
	s.mu.Lock()
	c := s.conn
	s.mu.Unlock()
	sendDesktopSize(c, 32, 24) // shrink
	select {
	case fb := <-frames:
		t.Fatalf("published %dx%d frame before real pixels arrived", fb.Width, fb.Height)
	case <-time.After(300 * time.Millisecond):
	}
	select {
	case err := <-errc:
		t.Fatalf("source stopped: %v", err)
	default:
	}
	require.Equal(t, uint16(64), src.LatestFrame().Width, "latest frame must stay at the last real geometry")

	holdFull.Store(false)
	s.mu.Lock()
	c = s.conn
	s.mu.Unlock()
	s.sendRaw(c, 32, 24)
	select {
	case fb := <-frames:
		require.Equal(t, uint16(32), fb.Width)
		require.Equal(t, uint16(24), fb.Height)
		require.Len(t, fb.Pixels, 32*24*4)
		for i := 0; i < len(fb.Pixels); i += 4 {
			require.Equal(t, byte(0x7A), fb.Pixels[i], "pixel %d must be real, not zeroed", i/4)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no frame at new geometry")
	}
}

// Downstream viewers learn authoritative geometry in both directions via a
// DesktopSize rectangle ahead of the full raw rectangle, and the shrunken
// frame carries none of the larger frame's bottom/right pixels.
func TestViewerGeometryGrowAndShrinkAnnounceDesktopSize(t *testing.T) {
	small := MakeLiveTestFrame(32, 24, 1, 0x3A)
	src := NewSyntheticCaptureSource(small)
	mux := NewSessionMultiplexer("alloc-geom", "Geom", 1, 1, src)
	mux.Start(context.Background())
	src.WaitStarted()
	t.Cleanup(func() { _ = mux.Close() })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = mux.ServeViewerWS(w, r, ViewerIdentity{PrincipalID: "op-1", PrincipalKind: "human", Role: "owner"})
	}))
	t.Cleanup(srv.Close)
	ws, first := dialRFBViewer(t, "ws"+strings.TrimPrefix(srv.URL, "http"))
	require.Equal(t, uint16(1), binary.BigEndian.Uint16(first[2:4]), "unchanged geometry carries no DesktopSize")

	readUpdate := func() []byte {
		_ = ws.SetReadDeadline(time.Now().Add(3 * time.Second))
		defer func() { _ = ws.SetReadDeadline(time.Time{}) }()
		mt, data, err := ws.ReadMessage()
		require.NoError(t, err)
		require.Equal(t, websocket.BinaryMessage, mt)
		return data
	}
	checkAnnounce := func(update []byte, w, h uint16) []byte {
		require.Equal(t, uint16(2), binary.BigEndian.Uint16(update[2:4]))
		require.Equal(t, w, binary.BigEndian.Uint16(update[8:10]))
		require.Equal(t, h, binary.BigEndian.Uint16(update[10:12]))
		require.Equal(t, uint32(0xFFFFFF21), binary.BigEndian.Uint32(update[12:16]))
		require.Equal(t, w, binary.BigEndian.Uint16(update[20:22]))
		require.Equal(t, h, binary.BigEndian.Uint16(update[22:24]))
		return update[28:]
	}

	// Grow to 64x48 with a non-zero bottom/right pixel.
	big := MakeLiveTestFrame(64, 48, 1, 0x5B)
	last := len(big.Pixels) - 4
	big.Pixels[last], big.Pixels[last+1], big.Pixels[last+2] = 0xAA, 0xBB, 0xCC
	src.PushFrame(big)
	grown := checkAnnounce(readUpdate(), 64, 48)
	require.Len(t, grown, 64*48*4)
	require.Equal(t, byte(0xAA), grown[len(grown)-4])

	// Shrink back: payload is exactly the new surface; no old extents.
	src.PushFrame(MakeLiveTestFrame(32, 24, 1, 0x3A))
	shrunk := checkAnnounce(readUpdate(), 32, 24)
	require.Len(t, shrunk, 32*24*4)
	for i := 0; i < len(shrunk); i += 4 {
		require.NotEqual(t, byte(0xAA), shrunk[i], "old extent pixel survived at %d", i/4)
	}
}
