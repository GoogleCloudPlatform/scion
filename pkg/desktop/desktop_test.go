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
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// deliverAndAckForUnitTest exercises CompleteFrameWrite + correlated ack for
// pure InputGate unit tests (no multiplexer). Multiplexer and Hub tests read
// the negotiated ObservationMarker directly off the WebSocket stream instead.
func deliverAndAckForUnitTest(t *testing.T, gate *InputGate, allocID, viewerID, principalID string, fb *Framebuffer) {
	t.Helper()
	_, obsSeq, sessGen, ctrlGen := gate.ViewerNeedsRenewal(viewerID)
	marker, ok := gate.CompleteFrameWrite(viewerID, obsSeq, sessGen, ctrlGen, fb.Width, fb.Height, fb.Sequence)
	require.True(t, ok, "CompleteFrameWrite should succeed for healthy current frame")
	require.NoError(t, gate.AckViewerObservationCorrelated(
		allocID, marker.ConnectionID, principalID, marker.CorrelationToken,
		marker.ObservationSeq, marker.SessionGeneration, marker.ControlGeneration, marker.Width, marker.Height,
	))
}

// dialRFBViewer connects a stock WebSocket RFB 3.8 client (without correlation
// marker negotiation) to wsURL and completes the RFB handshake, returning the
// connected socket and the first FramebufferUpdate received.
func dialRFBViewer(t *testing.T, wsURL string) (*websocket.Conn, []byte) {
	t.Helper()
	return dialRFBViewerWithHeaders(t, wsURL, nil)
}

func dialRFBViewerWithHeaders(t *testing.T, wsURL string, hdr http.Header) (*websocket.Conn, []byte) {
	t.Helper()
	ws, _, err := websocket.DefaultDialer.Dial(wsURL, hdr)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ws.Close() })

	// 1. Server ProtocolVersion
	_, ver, err := ws.ReadMessage()
	require.NoError(t, err)
	require.Equal(t, RFBProtocolVersion38, string(ver))
	require.NoError(t, ws.WriteMessage(websocket.BinaryMessage, []byte(RFBProtocolVersion38)))

	// 2. Security types -> select None (1)
	_, secTypes, err := ws.ReadMessage()
	require.NoError(t, err)
	require.True(t, len(secTypes) >= 2 && secTypes[1] == RFBSecurityNone)
	require.NoError(t, ws.WriteMessage(websocket.BinaryMessage, []byte{RFBSecurityNone}))

	// 3. SecurityResult OK
	_, secRes, err := ws.ReadMessage()
	require.NoError(t, err)
	require.Equal(t, uint32(0), binary.BigEndian.Uint32(secRes))

	// 4. ClientInit (shared=1) -> ServerInit
	require.NoError(t, ws.WriteMessage(websocket.BinaryMessage, []byte{1}))
	_, srvInit, err := ws.ReadMessage()
	require.NoError(t, err)
	require.True(t, len(srvInit) >= 24)

	// 5. Initial FramebufferUpdate pushed by multiplexer
	_ = ws.SetReadDeadline(time.Now().Add(3 * time.Second))
	mt, frame, err := ws.ReadMessage()
	require.NoError(t, err)
	require.Equal(t, websocket.BinaryMessage, mt)
	require.Equal(t, RFBMsgFramebufferUpdate, frame[0])
	_ = ws.SetReadDeadline(time.Time{})
	return ws, frame
}

// dialCorrelatedRFBViewer negotiates the Scion observation correlation marker
// on wsURL while preserving stock binary RFB 3.8 framing, returning the socket,
// initial binary FramebufferUpdate, and paired ObservationMarker.
func dialCorrelatedRFBViewer(t *testing.T, wsURL string) (*websocket.Conn, []byte, ObservationMarker) {
	t.Helper()
	hdr := http.Header{ObservationMarkerHeader: []string{"1"}}
	ws, frame := dialRFBViewerWithHeaders(t, wsURL, hdr)
	marker := readObservationMarker(t, ws)
	return ws, frame, marker
}

func readObservationMarker(t *testing.T, ws *websocket.Conn) ObservationMarker {
	t.Helper()
	_ = ws.SetReadDeadline(time.Now().Add(3 * time.Second))
	defer func() { _ = ws.SetReadDeadline(time.Time{}) }()
	mt, data, err := ws.ReadMessage()
	require.NoError(t, err)
	require.Equal(t, websocket.TextMessage, mt, "expected negotiated observation marker text frame")
	var m ObservationMarker
	require.NoError(t, json.Unmarshal(data, &m))
	require.Equal(t, ObservationMarkerMessageType, m.Type)
	require.NotEmpty(t, m.CorrelationToken)
	require.NotEmpty(t, m.ConnectionID)
	return m
}

func readFrameAndMarker(t *testing.T, ws *websocket.Conn) ([]byte, ObservationMarker) {
	t.Helper()
	_ = ws.SetReadDeadline(time.Now().Add(3 * time.Second))
	defer func() { _ = ws.SetReadDeadline(time.Time{}) }()
	mt, frame, err := ws.ReadMessage()
	require.NoError(t, err)
	require.Equal(t, websocket.BinaryMessage, mt)
	require.Equal(t, RFBMsgFramebufferUpdate, frame[0])
	return frame, readObservationMarker(t, ws)
}

func TestSimulation_GrayScreenNegativeControl(t *testing.T) {
	src := NewSyntheticCaptureSource(nil)
	mux := NewSessionMultiplexer("desk-gray", "Gray Test", 1, 1, src)
	mux.Start(context.Background())
	src.WaitStarted()
	t.Cleanup(func() { _ = mux.Close() })

	// Before any frame: gray/unready.
	st := mux.Status()
	assert.False(t, st.FrameReady)
	assert.True(t, st.GrayScreenDetected)

	// Push uniform flat gray screen (WayVNC 0.9.1 negative control).
	src.PushFrame(MakeGrayTestFrame(64, 48, 1))
	st = mux.Status()
	assert.False(t, st.FrameReady)
	assert.True(t, st.GrayScreenDetected)

	// Register active operator and activate control; input MUST still be blocked.
	gate := mux.Gate()
	gate.RegisterViewer("v-op", "user-1", "human", "owner")
	require.NoError(t, gate.ActivateOperator("desk-gray", 1, "user-1", "human", "v-op"))
	assert.Error(t, gate.AckViewerObservationCorrelated("desk-gray", "v-op", "user-1", "forged", 1, 1, 1, 64, 48), "must not ack observation on gray screen")

	ok, reason := gate.SubmitInput("v-op", InputEvent{
		Kind: InputKindKey, Keysym: 'a', KeyDown: true, ControlGeneration: 1,
	})
	assert.False(t, ok)
	assert.Equal(t, RejectGrayScreen, reason)
	assert.Empty(t, src.InjectedEvents())

	// Output power-off after a live frame also reverts to gray/unready.
	src.PushFrame(MakeLiveTestFrame(64, 48, 1, 0xAA))
	assert.True(t, mux.Status().FrameReady)
	assert.False(t, mux.Status().GrayScreenDetected)

	src.PushFrame(&Framebuffer{OutputPowerOff: true, SessionGeneration: 1})
	assert.False(t, mux.Status().FrameReady)
	assert.True(t, mux.Status().GrayScreenDetected)
}

func TestSimulation_BlindInputBlockingAndFocusRenewal(t *testing.T) {
	live := MakeLiveTestFrame(64, 48, 1, 0xCC)
	src := NewSyntheticCaptureSource(live)
	gate := NewInputGate(1, 1, src)
	gate.SetInstanceID("alloc-blind")
	gate.UpdateFrame(live)
	gate.RegisterViewer("v-op", "op-1", "agent", "operator")
	require.NoError(t, gate.ActivateOperator("alloc-blind", 1, "op-1", "agent", "v-op"))

	// Even as active operator with a live frame, blind input is blocked until
	// this viewer receives the frame AND acknowledges observation readiness.
	ok, reason := gate.SubmitInput("v-op", InputEvent{
		Kind: InputKindKey, Keysym: 'x', KeyDown: true, ControlGeneration: 1,
	})
	assert.False(t, ok)
	assert.Equal(t, RejectBlindInput, reason)
	assert.Error(t, gate.AckViewerObservationCorrelated("alloc-blind", "v-op", "op-1", "none", 1, 1, 1, 64, 48))

	// Deliver frame to this viewer and acknowledge observation.
	deliverAndAckForUnitTest(t, gate, "alloc-blind", "v-op", "op-1", live)

	// D2 gate #4: agent operator must also explicitly confirm target on handback.
	ok, reason = gate.SubmitInput("v-op", InputEvent{
		Kind: InputKindKey, Keysym: 'x', KeyDown: true, ControlGeneration: 1,
	})
	assert.False(t, ok)
	assert.Equal(t, RejectTargetUnconfirmed, reason)
	require.NoError(t, gate.ConfirmViewerTarget("alloc-blind", "v-op", "editor-orchid"))

	ok, reason = gate.SubmitInput("v-op", InputEvent{
		Kind: InputKindKey, Keysym: 'x', KeyDown: true, ControlGeneration: 1,
	})
	assert.True(t, ok)
	assert.Empty(t, reason)

	// After focus/target change (or geometry resize), blind input is blocked again
	// until renewed observation and renewed target confirmation.
	gate.RequireFreshObservation()
	ok, reason = gate.SubmitInput("v-op", InputEvent{
		Kind: InputKindKey, Keysym: 'y', KeyDown: true, ControlGeneration: 1,
	})
	assert.False(t, ok)
	assert.Equal(t, RejectBlindInput, reason)

	// Geometry change also requires fresh frame delivery at the new geometry.
	resized := MakeLiveTestFrame(80, 60, 1, 0xDD)
	gate.UpdateFrame(resized)
	assert.Error(t, gate.AckViewerObservationCorrelated("alloc-blind", "v-op", "op-1", "stale", 2, 1, 1, 80, 60))
	deliverAndAckForUnitTest(t, gate, "alloc-blind", "v-op", "op-1", resized)
	require.NoError(t, gate.ConfirmViewerTarget("alloc-blind", "v-op", "editor-orchid"))

	ok, _ = gate.SubmitInput("v-op", InputEvent{
		Kind: InputKindKey, Keysym: 'z', KeyDown: true, ControlGeneration: 1,
	})
	assert.True(t, ok)
}

func TestSimulation_D2_CaptureHealth_HealthyUniformGray_And_StalledNonGray(t *testing.T) {
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	src := NewSyntheticCaptureSource(nil)
	gate := NewInputGate(1, 1, src)
	gate.SetInstanceID("alloc-health")
	gate.SetClock(func() time.Time { return now })
	gate.SetCaptureStaleTimeout(5 * time.Second)
	gate.RegisterViewer("v-op", "user-1", "human", "owner")
	require.NoError(t, gate.ActivateOperator("alloc-health", 1, "user-1", "human", "v-op"))

	// (a) Healthy uniform-gray content MUST NOT false-fail (pixel color alone
	// cannot establish failure).
	healthyGray := MakeHealthyUniformGrayTestFrame(64, 48, 1)
	healthyGray.CapturedAt = now
	gate.UpdateFrame(healthyGray)
	st := gate.Status()
	assert.True(t, st.FrameReady, "healthy uniform-gray content must be ready")
	assert.True(t, st.CaptureHealthy)
	assert.False(t, st.CaptureStalled)
	assert.False(t, st.GrayScreenDetected)

	deliverAndAckForUnitTest(t, gate, "alloc-health", "v-op", "user-1", healthyGray)
	ok, reason := gate.SubmitInput("v-op", InputEvent{
		Kind: InputKindKey, Keysym: 'g', KeyDown: true, ControlGeneration: 1,
	})
	assert.True(t, ok, "healthy uniform-gray content must accept observed input (reason=%s)", reason)

	// (b) Stalled capture holding an old non-gray image MUST FAIL readiness and
	// block input even though pixels are colorful.
	colorful := MakeLiveTestFrame(64, 48, 1, 0xCC)
	colorful.CapturedAt = now
	gate.UpdateFrame(colorful)
	assert.True(t, gate.Status().FrameReady)

	// Advance clock past stale timeout without any fresh frame from upstream.
	now = now.Add(10 * time.Second)
	st = gate.Status()
	assert.False(t, st.FrameReady, "stalled capture holding old non-gray image must fail readiness")
	assert.True(t, st.CaptureStalled)

	ok, reason = gate.SubmitInput("v-op", InputEvent{
		Kind: InputKindKey, Keysym: 's', KeyDown: true, ControlGeneration: 1,
	})
	assert.False(t, ok)
	assert.Equal(t, RejectCaptureStalled, reason)
}

func TestSimulation_ObserverExclusionAndExclusiveHandoffWithModifierRelease(t *testing.T) {
	live := MakeLiveTestFrame(64, 48, 1, 0xAB)
	src := NewSyntheticCaptureSource(live)
	gate := NewInputGate(1, 1, src)
	gate.SetInstanceID("alloc-excl")
	gate.UpdateFrame(live)

	gate.RegisterViewer("v-op1", "op-1", "agent", "operator")
	gate.RegisterViewer("v-op2", "op-2", "human", "owner")
	gate.RegisterViewer("v-view", "viewer-1", "human", "viewer")

	require.NoError(t, gate.ActivateOperator("alloc-excl", 1, "op-1", "agent", "v-op1"))
	deliverAndAckForUnitTest(t, gate, "alloc-excl", "v-op1", "op-1", live)
	require.NoError(t, gate.ConfirmViewerTarget("alloc-excl", "v-op1", "editor-cobalt"))
	deliverAndAckForUnitTest(t, gate, "alloc-excl", "v-op2", "op-2", live)
	deliverAndAckForUnitTest(t, gate, "alloc-excl", "v-view", "viewer-1", live)

	// Observer (viewer role) and inactive operator (op-2) cannot inject Key, Pointer, or CutText.
	for _, ev := range []InputEvent{
		{Kind: InputKindKey, Keysym: 'a', KeyDown: true, ControlGeneration: 1},
		{Kind: InputKindPointer, ButtonMask: 1, X: 10, Y: 10, ControlGeneration: 1},
		{Kind: InputKindClipboard, Text: "pasted", ControlGeneration: 1},
	} {
		ok, reason := gate.SubmitInput("v-view", ev)
		assert.False(t, ok)
		assert.Equal(t, RejectViewerRole, reason)

		ok, reason = gate.SubmitInput("v-op2", ev)
		assert.False(t, ok)
		assert.Equal(t, RejectNotActiveOperator, reason)
	}

	// Active operator op-1 presses Shift_L and queues a delayed key event for gen 1.
	ok, _ := gate.SubmitInput("v-op1", InputEvent{
		Kind: InputKindKey, Keysym: KeysymShiftL, KeyDown: true, ControlGeneration: 1,
	})
	require.True(t, ok)
	gate.EnqueueInput("v-op1", InputEvent{
		Kind: InputKindKey, Keysym: 'Q', KeyDown: true, ControlGeneration: 1,
	})

	// Handoff cutoff: pause & advance to gen 2.
	ack, err := gate.PauseAndAcknowledge("alloc-excl", 2)
	require.NoError(t, err)
	assert.Equal(t, int64(2), ack.ControlGeneration)
	assert.True(t, ack.Paused)
	assert.Equal(t, 1, ack.DiscardedQueued)
	assert.Contains(t, ack.ReleasedModifiers, "Shift_L")
	assert.Contains(t, ack.ReleasedKeysyms, KeysymShiftL)

	// Verify Shift_L key-up was synthesized to upstream and queued 'Q' was discarded.
	injected := src.InjectedEvents()
	require.Len(t, injected, 2)
	assert.Equal(t, KeysymShiftL, injected[0].Keysym)
	assert.True(t, injected[0].KeyDown)
	assert.Equal(t, KeysymShiftL, injected[1].Keysym)
	assert.False(t, injected[1].KeyDown)

	// While paused (host acked gen 2, not yet activated), ZERO participants can type.
	ok, reason := gate.SubmitInput("v-op1", InputEvent{Kind: InputKindKey, Keysym: 'a', KeyDown: true, ControlGeneration: 1})
	assert.False(t, ok)
	assert.Equal(t, RejectStaleGeneration, reason)

	ok, reason = gate.SubmitInput("v-op2", InputEvent{Kind: InputKindKey, Keysym: 'b', KeyDown: true, ControlGeneration: 2})
	assert.False(t, ok)
	assert.Equal(t, RejectControlPaused, reason)

	// Activate op-2 on gen 2; op-2 must observe a fresh frame on gen 2 before typing.
	require.NoError(t, gate.ActivateOperator("alloc-excl", 2, "op-2", "human", "v-op2"))
	ok, reason = gate.SubmitInput("v-op2", InputEvent{Kind: InputKindKey, Keysym: 'b', KeyDown: true, ControlGeneration: 2})
	assert.False(t, ok)
	assert.Equal(t, RejectBlindInput, reason)

	deliverAndAckForUnitTest(t, gate, "alloc-excl", "v-op2", "op-2", live)
	ok, _ = gate.SubmitInput("v-op2", InputEvent{Kind: InputKindKey, Keysym: 'b', KeyDown: true, ControlGeneration: 2})
	assert.True(t, ok)

	// Check per-generation metrics & trace.
	metrics := gate.MetricsSnapshot()
	assert.Equal(t, int64(1), metrics[1].Accepted)
	assert.Equal(t, int64(1), metrics[2].Accepted)
	assert.NotNil(t, metrics[2].PauseAckedAt)
	assert.NotNil(t, metrics[2].ActivatedAt)
	assert.NotEmpty(t, gate.TraceSnapshot())
}

func TestSimulation_SingleCaptureFanOut_BothConnectionOrdersAndReconnect(t *testing.T) {
	for _, order := range []string{"driver-first", "observer-first"} {
		t.Run(order, func(t *testing.T) {
			live := MakeLiveTestFrame(32, 24, 1, 0x11)
			src := NewSyntheticCaptureSource(live)
			allocID := "alloc-" + order
			mux := NewSessionMultiplexer(allocID, "Order Test", 1, 1, src)
			mux.Start(context.Background())
			t.Cleanup(func() { _ = mux.Close() })

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				role := r.URL.Query().Get("role")
				principal := r.URL.Query().Get("principal")
				viewerID := ""
				if principal == "driver" {
					viewerID = "driver-conn"
				}
				_ = mux.ServeViewerWS(w, r, ViewerIdentity{
					ViewerID:      viewerID,
					PrincipalID:   principal,
					PrincipalKind: "human",
					Role:          role,
				})
			}))
			t.Cleanup(srv.Close)
			wsBase := "ws" + strings.TrimPrefix(srv.URL, "http")

			var driverWS, observerWS *websocket.Conn
			var driverFrame, observerFrame []byte
			var driverMarker, observerMarker ObservationMarker
			if order == "driver-first" {
				driverWS, driverFrame, driverMarker = dialCorrelatedRFBViewer(t, wsBase+"?principal=driver&role=owner")
				observerWS, observerFrame, observerMarker = dialCorrelatedRFBViewer(t, wsBase+"?principal=observer&role=viewer")
			} else {
				observerWS, observerFrame, observerMarker = dialCorrelatedRFBViewer(t, wsBase+"?principal=observer&role=viewer")
				driverWS, driverFrame, driverMarker = dialCorrelatedRFBViewer(t, wsBase+"?principal=driver&role=owner")
			}
			// Both viewers saw the initial non-gray marker pixel (0x11 at offset 16).
			assert.Equal(t, byte(0x11), driverFrame[16])
			assert.Equal(t, byte(0x11), observerFrame[16])

			// Activate driver now that its viewer connection is live, and consume renewed markers.
			require.NoError(t, mux.ActivateOperator(allocID, 1, "driver", "human", driverMarker.ConnectionID))
			_, driverMarker = readFrameAndMarker(t, driverWS)
			_, observerMarker = readFrameAndMarker(t, observerWS)

			// Push a new frame marker (0x77); both viewers must receive the updated binary frame
			// while preserving their existing correlation tokens for obsSeq=1 (no ack starvation).
			src.PushFrame(MakeLiveTestFrame(32, 24, 1, 0x77))
			for _, ws := range []*websocket.Conn{driverWS, observerWS} {
				_ = ws.SetReadDeadline(time.Now().Add(3 * time.Second))
				mt, upd, err := ws.ReadMessage()
				require.NoError(t, err)
				require.Equal(t, websocket.BinaryMessage, mt)
				assert.Equal(t, byte(0x77), upd[16])
				_ = ws.SetReadDeadline(time.Time{})
			}

			// Acknowledge directly using the stream-emitted markers (zero gate introspection).
			require.NoError(t, mux.Gate().AckViewerObservationCorrelated(
				driverMarker.AllocationID, driverMarker.ConnectionID, "driver", driverMarker.CorrelationToken,
				driverMarker.ObservationSeq, driverMarker.SessionGeneration, driverMarker.ControlGeneration, driverMarker.Width, driverMarker.Height,
			))
			require.NoError(t, mux.Gate().AckViewerObservationCorrelated(
				observerMarker.AllocationID, observerMarker.ConnectionID, "observer", observerMarker.CorrelationToken,
				observerMarker.ObservationSeq, observerMarker.SessionGeneration, observerMarker.ControlGeneration, observerMarker.Width, observerMarker.Height,
			))

			// Observer keystroke is dropped; driver keystroke is accepted.
			require.NoError(t, observerWS.WriteMessage(websocket.BinaryMessage, EncodeRFBKeyEvent(true, 'O')))
			require.NoError(t, driverWS.WriteMessage(websocket.BinaryMessage, EncodeRFBKeyEvent(true, KeysymShiftL)))
			require.NoError(t, driverWS.WriteMessage(websocket.BinaryMessage, EncodeRFBKeyEvent(true, 'D')))

			require.Eventually(t, func() bool {
				return len(src.InjectedEvents()) == 2
			}, 2*time.Second, 10*time.Millisecond)
			evs := src.InjectedEvents()
			assert.Equal(t, KeysymShiftL, evs[0].Keysym)
			assert.Equal(t, uint32('D'), evs[1].Keysym)

			// Disconnect driver: allocation stays alive, control pauses, Shift_L is released!
			require.NoError(t, driverWS.Close())
			require.Eventually(t, func() bool {
				return mux.Status().ControlPaused
			}, 2*time.Second, 10*time.Millisecond)
			assert.Equal(t, 1, mux.LiveViewerCount(), "observer remains connected")

			// D3: Ordinary last-viewer disconnect (both viewers leaving) preserves
			// the live allocation and upstream capture until explicit DELETE.
			require.NoError(t, observerWS.Close())
			require.Eventually(t, func() bool {
				return mux.LiveViewerCount() == 0
			}, 2*time.Second, 10*time.Millisecond)
			assert.True(t, mux.Status().FrameReady, "upstream capture remains alive after last viewer disconnects")
			assert.True(t, mux.Status().ControlPaused)

			// Reconnecting driver receives full live frame and does NOT auto-resume control.
			driverWS2, reconnectFrame := dialRFBViewer(t, wsBase+"?principal=driver&role=owner")
			_ = driverWS2
			assert.Equal(t, byte(0x77), reconnectFrame[16], "reconnecting viewer receives latest full frame")
			assert.True(t, mux.Status().ControlPaused)
		})
	}
}

func TestComponent_RFBCaptureSource_RealTCPLoopbackFanOut(t *testing.T) {
	// Minimal real TCP RFB 3.8 server on loopback.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })

	var receivedKeys []uint32
	var keysMu sync.Mutex
	frame := MakeLiveTestFrame(16, 16, 1, 0x55)

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		br := bufio.NewReader(conn)
		_, _ = conn.Write([]byte(RFBProtocolVersion38))
		ver := make([]byte, 12)
		if _, err := bufio.NewReader(br).Read(ver); err != nil {
			return
		}
		_, _ = conn.Write([]byte{1, RFBSecurityNone})
		_, _ = br.ReadByte()
		_, _ = conn.Write([]byte{0, 0, 0, 0})
		_, _ = br.ReadByte() // ClientInit
		_, _ = conn.Write(EncodeRFBServerInit(16, 16, "Loopback RFB"))

		for {
			msgType, err := br.ReadByte()
			if err != nil {
				return
			}
			switch msgType {
			case RFBMsgSetPixelFormat:
				var pf [19]byte
				_, _ = io.ReadFull(br, pf[:])
			case RFBMsgSetEncodings:
				var hdr [3]byte
				_, _ = br.Read(hdr[:])
				n := int(binary.BigEndian.Uint16(hdr[1:3]))
				enc := make([]byte, n*4)
				_, _ = br.Read(enc)
			case RFBMsgFramebufferUpdateRequest:
				var req [9]byte
				_, _ = br.Read(req[:])
				if req[0] == 0 {
					_, _ = conn.Write(EncodeRFBFramebufferUpdateRaw(frame))
				}
			case RFBMsgKeyEvent:
				var ev [7]byte
				_, _ = br.Read(ev[:])
				ks := binary.BigEndian.Uint32(ev[3:7])
				keysMu.Lock()
				receivedKeys = append(receivedKeys, ks)
				keysMu.Unlock()
			}
		}
	}()

	src := NewRFBCaptureSource(ln.Addr().String(), 1)
	mux := NewSessionMultiplexer("desk-rfb", "Loopback", 1, 1, src)
	mux.Start(context.Background())
	t.Cleanup(func() { _ = mux.Close() })

	require.Eventually(t, func() bool {
		return mux.Status().FrameReady && !mux.Status().GrayScreenDetected
	}, 3*time.Second, 20*time.Millisecond)

	gate := mux.Gate()
	gate.RegisterViewer("v1", "op-1", "human", "owner")
	require.NoError(t, gate.ActivateOperator("desk-rfb", 1, "op-1", "human", "v1"))
	deliverAndAckForUnitTest(t, gate, "desk-rfb", "v1", "op-1", src.LatestFrame())

	ok, _ := gate.SubmitInput("v1", InputEvent{Kind: InputKindKey, Keysym: 'K', KeyDown: true, ControlGeneration: 1})
	require.True(t, ok)

	require.Eventually(t, func() bool {
		keysMu.Lock()
		defer keysMu.Unlock()
		return len(receivedKeys) == 1 && receivedKeys[0] == 'K'
	}, 2*time.Second, 20*time.Millisecond)
}

func TestComponent_BrokerDesktopManager_EligibilityCapacityAndIdempotentDelete(t *testing.T) {
	// 1. Agent-only broker MUST reject desktop placement.
	agentOnly := NewBrokerDesktopManager(BrokerDesktopConfig{
		BrokerID: "broker-agents-only",
		TargetID: "docker-1",
	})
	_, err := agentOnly.ReserveAndCreate(context.Background(), "proj-1", "d1", "Desktop 1", 1, 1)
	assert.ErrorIs(t, err, ErrDesktopWorkloadUnsupported)

	// 2. Supported but not locally opted-in MUST reject.
	disabled := NewBrokerDesktopManager(BrokerDesktopConfig{
		BrokerID:           "broker-disabled",
		TargetID:           "docker-2",
		SupportedWorkloads: []string{"agents", "desktops"},
		EnabledWorkloads:   []string{"agents"},
	})
	_, err = disabled.ReserveAndCreate(context.Background(), "proj-1", "d2", "Desktop 2", 1, 1)
	assert.ErrorIs(t, err, ErrDesktopWorkloadDisabled)

	// 3. Desktop-only broker admits desktop with zero agents, enforces atomic
	// capacity cap, and releases capacity strictly ONCE under concurrent deletes.
	desktopOnly := NewBrokerDesktopManager(BrokerDesktopConfig{
		BrokerID:           "broker-desktops-only",
		TargetID:           "linux-vm-1",
		SupportedWorkloads: []string{"desktops"},
		EnabledWorkloads:   []string{"desktops"},
		MaxDesktops:        1,
		SourceFactory: func(context.Context, string, string) (CaptureSource, error) {
			return NewSyntheticCaptureSource(MakeLiveTestFrame(32, 24, 1, 0x42)), nil
		},
	})
	var wg sync.WaitGroup
	var wins int
	var winMu sync.Mutex
	var allocID string
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			id := "desk-" + string(rune('a'+idx))
			alloc, err := desktopOnly.ReserveAndCreate(context.Background(), "proj-1", id, id, 1, 1)
			if err == nil {
				winMu.Lock()
				wins++
				allocID = alloc.AllocationID
				winMu.Unlock()
			}
		}(i)
	}
	wg.Wait()
	require.Equal(t, 1, wins, "atomic capacity reservation must admit strictly 1 desktop for max=1")
	used, maxSlots, releases := desktopOnly.CapacitySnapshot()
	assert.Equal(t, 1, used)
	assert.Equal(t, 1, maxSlots)
	assert.Equal(t, 0, releases)

	// Concurrent + repeated DeleteAllocation calls MUST release strictly ONCE.
	var delWins int
	var delMu sync.Mutex
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rel, err := desktopOnly.DeleteAllocation(allocID)
			assert.NoError(t, err)
			if rel {
				delMu.Lock()
				delWins++
				delMu.Unlock()
			}
		}()
	}
	wg.Wait()
	assert.Equal(t, 1, delWins, "concurrent deletes must release capacity strictly once")
	used, _, releases = desktopOnly.CapacitySnapshot()
	assert.Equal(t, 0, used)
	assert.Equal(t, 1, releases)
}

func TestComponent_WebSocketOriginCheckAndReadLimit(t *testing.T) {
	live := MakeLiveTestFrame(32, 24, 1, 0x22)
	src := NewSyntheticCaptureSource(live)
	mux := NewSessionMultiplexer("desk-ws-sec", "WS Security", 1, 1, src)
	mux.Start(context.Background())
	t.Cleanup(func() { _ = mux.Close() })

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = mux.ServeViewerWS(w, r, ViewerIdentity{
			PrincipalID:   "user-1",
			PrincipalKind: "human",
			Role:          "owner",
		})
	}))
	t.Cleanup(srv.Close)
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

	// 1. Foreign Origin header MUST be rejected with 403 Forbidden.
	foreignHdr := http.Header{"Origin": []string{"https://evil.example"}}
	_, resp, err := websocket.DefaultDialer.Dial(wsURL, foreignHdr)
	assert.Error(t, err)
	require.NotNil(t, resp)
	assert.Equal(t, http.StatusForbidden, resp.StatusCode)

	// 2. Same-origin succeeds, and sending an oversize WS frame (>64 KiB)
	// closes the connection.
	sameOriginHdr := http.Header{"Origin": []string{srv.URL}}
	ws, _, err := websocket.DefaultDialer.Dial(wsURL, sameOriginHdr)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ws.Close() })

	// Complete RFB handshake.
	_, _, err = ws.ReadMessage()
	require.NoError(t, err)
	require.NoError(t, ws.WriteMessage(websocket.BinaryMessage, []byte(RFBProtocolVersion38)))
	_, _, err = ws.ReadMessage()
	require.NoError(t, err)
	require.NoError(t, ws.WriteMessage(websocket.BinaryMessage, []byte{RFBSecurityNone}))
	_, _, err = ws.ReadMessage()
	require.NoError(t, err)
	require.NoError(t, ws.WriteMessage(websocket.BinaryMessage, []byte{1}))
	_, _, err = ws.ReadMessage()
	require.NoError(t, err)
	_, _, err = ws.ReadMessage() // initial frame
	require.NoError(t, err)

	// Send oversize binary frame exceeding DefaultWSReadLimit (64 KiB).
	oversize := make([]byte, DefaultWSReadLimit+1024)
	_ = ws.WriteMessage(websocket.BinaryMessage, oversize)
	_ = ws.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, _, readErr := ws.ReadMessage()
	assert.Error(t, readErr, "oversize WS frame must close connection")

	// 3. Oversize ClientCutText rejected by parser.
	oversizeCut := EncodeRFBClientCutText(strings.Repeat("a", int(MaxClientCutTextBytes)+1))
	_, _, parseErr := ParseRFBClientInput(oversizeCut, 1)
	assert.Error(t, parseErr)
}

func TestComponent_RFBCaptureSource_IdleLivenessAndStalledServer(t *testing.T) {
	t.Run("idle-alive-server-accepts-input-past-stale-timeout", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		t.Cleanup(func() { _ = ln.Close() })

		frame := MakeLiveTestFrame(16, 16, 1, 0x33)
		probeFrame := &Framebuffer{
			Width: 1, Height: 1, SessionGeneration: 1,
			Pixels: []byte{0x33, 0xEE, 0x11, 0xFF},
		}
		go func() {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			defer func() { _ = conn.Close() }()
			br := bufio.NewReader(conn)
			_, _ = conn.Write([]byte(RFBProtocolVersion38))
			ver := make([]byte, 12)
			_, _ = br.Read(ver)
			_, _ = conn.Write([]byte{1, RFBSecurityNone})
			_, _ = br.ReadByte()
			_, _ = conn.Write([]byte{0, 0, 0, 0})
			_, _ = br.ReadByte()
			_, _ = conn.Write(EncodeRFBServerInit(16, 16, "Idle Live RFB"))
			for {
				msgType, err := br.ReadByte()
				if err != nil {
					return
				}
				switch msgType {
				case RFBMsgSetPixelFormat:
					var pf [19]byte
					_, _ = io.ReadFull(br, pf[:])
				case RFBMsgSetEncodings:
					var hdr [3]byte
					_, _ = br.Read(hdr[:])
					n := int(binary.BigEndian.Uint16(hdr[1:3]))
					_, _ = br.Read(make([]byte, n*4))
				case RFBMsgFramebufferUpdateRequest:
					var req [9]byte
					_, _ = br.Read(req[:])
					if req[0] == 0 {
						rw := binary.BigEndian.Uint16(req[5:7])
						if rw == 1 {
							_, _ = conn.Write(EncodeRFBFramebufferUpdateRaw(probeFrame))
						} else {
							_, _ = conn.Write(EncodeRFBFramebufferUpdateRaw(frame))
						}
					}
				case RFBMsgKeyEvent:
					_, _ = br.Read(make([]byte, 7))
				}
			}
		}()

		src := NewRFBCaptureSource(ln.Addr().String(), 1)
		src.SetLivenessTiming(50*time.Millisecond, 200*time.Millisecond)
		mux := NewSessionMultiplexer("desk-idle-live", "Idle Live", 1, 1, src)
		mux.Gate().SetCaptureStaleTimeout(150 * time.Millisecond)
		mux.Start(context.Background())
		t.Cleanup(func() { _ = mux.Close() })

		require.Eventually(t, func() bool {
			return mux.Status().FrameReady
		}, 2*time.Second, 15*time.Millisecond)

		gate := mux.Gate()
		gate.RegisterViewer("v1", "op-1", "human", "owner")
		require.NoError(t, gate.ActivateOperator("desk-idle-live", 1, "op-1", "human", "v1"))
		deliverAndAckForUnitTest(t, gate, "desk-idle-live", "v1", "op-1", src.LatestFrame())

		// Wait LONGER than captureStaleTimeout (150ms) with zero pixel changes;
		// live 1x1 RFB liveness probes must keep capture ready and accept input!
		time.Sleep(300 * time.Millisecond)
		st := mux.Status()
		assert.True(t, st.FrameReady, "idle live RFB server must stay ready past stale timeout")
		assert.False(t, st.CaptureStalled)
		ok, reason := gate.SubmitInput("v1", InputEvent{Kind: InputKindKey, Keysym: 'a', KeyDown: true, ControlGeneration: 1})
		assert.True(t, ok, "input on idle live RFB desktop must be accepted (reason=%s)", reason)
	})

	t.Run("stalled-unresponsive-server-blocks-input", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		t.Cleanup(func() { _ = ln.Close() })

		frame := MakeLiveTestFrame(16, 16, 1, 0x44)
		stopCh := make(chan struct{})
		t.Cleanup(func() { close(stopCh) })

		go func() {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			defer func() { _ = conn.Close() }()
			br := bufio.NewReader(conn)
			_, _ = conn.Write([]byte(RFBProtocolVersion38))
			ver := make([]byte, 12)
			_, _ = br.Read(ver)
			_, _ = conn.Write([]byte{1, RFBSecurityNone})
			_, _ = br.ReadByte()
			_, _ = conn.Write([]byte{0, 0, 0, 0})
			_, _ = br.ReadByte()
			_, _ = conn.Write(EncodeRFBServerInit(16, 16, "Stalled RFB"))

			// Send one initial colorful frame, then freeze (stop answering probes).
			for {
				msgType, err := br.ReadByte()
				if err != nil {
					return
				}
				switch msgType {
				case RFBMsgSetPixelFormat:
					var pf [19]byte
					_, _ = io.ReadFull(br, pf[:])
				case RFBMsgSetEncodings:
					var hdr [3]byte
					_, _ = br.Read(hdr[:])
					n := int(binary.BigEndian.Uint16(hdr[1:3]))
					_, _ = br.Read(make([]byte, n*4))
				case RFBMsgFramebufferUpdateRequest:
					var req [9]byte
					_, _ = br.Read(req[:])
					_, _ = conn.Write(EncodeRFBFramebufferUpdateRaw(frame))
					<-stopCh
					return
				}
			}
		}()

		src := NewRFBCaptureSource(ln.Addr().String(), 1)
		src.SetLivenessTiming(40*time.Millisecond, 80*time.Millisecond)
		mux := NewSessionMultiplexer("desk-stalled", "Stalled", 1, 1, src)
		mux.Gate().SetCaptureStaleTimeout(120 * time.Millisecond)
		mux.Start(context.Background())
		t.Cleanup(func() { _ = mux.Close() })

		require.Eventually(t, func() bool {
			return mux.Status().FrameReady
		}, 2*time.Second, 15*time.Millisecond)

		gate := mux.Gate()
		gate.RegisterViewer("v1", "op-1", "human", "owner")
		require.NoError(t, gate.ActivateOperator("desk-stalled", 1, "op-1", "human", "v1"))
		deliverAndAckForUnitTest(t, gate, "desk-stalled", "v1", "op-1", src.LatestFrame())

		// Wait for unresponsive server to fail liveness probe and mark stalled.
		require.Eventually(t, func() bool {
			st := mux.Status()
			return !st.FrameReady && st.CaptureStalled
		}, 2*time.Second, 20*time.Millisecond)

		ok, reason := gate.SubmitInput("v1", InputEvent{Kind: InputKindKey, Keysym: 'b', KeyDown: true, ControlGeneration: 1})
		assert.False(t, ok)
		assert.Equal(t, RejectCaptureStalled, reason)
	})
}

func TestSimulation_MultiTabOperatorDisconnect(t *testing.T) {
	live := MakeLiveTestFrame(32, 24, 1, 0x55)
	src := NewSyntheticCaptureSource(live)
	gate := NewInputGate(1, 1, src)
	gate.UpdateFrame(live)

	var hostPauses int
	gate.SetOnHostPause(func(ack ControlAck) {
		hostPauses++
	})

	gate.SetInstanceID("alloc-tab")
	gate.RegisterViewer("tab-1", "op-1", "human", "owner")
	gate.RegisterViewer("tab-2", "op-1", "human", "owner")
	require.NoError(t, gate.ActivateOperator("alloc-tab", 1, "op-1", "human", "tab-1"))

	// Closing second tab MUST NOT pause active operator while tab-1 remains connected.
	ack := gate.UnregisterViewer("tab-2")
	assert.Nil(t, ack)
	assert.False(t, gate.Status().ControlPaused)
	assert.Equal(t, 0, hostPauses)

	// Closing the last tab MUST pause control and invoke host-pause callback.
	ack = gate.UnregisterViewer("tab-1")
	require.NotNil(t, ack)
	assert.True(t, gate.Status().ControlPaused)
	assert.Equal(t, 1, hostPauses)
}

func TestSimulation_DuplicatePauseOnActivatedGenerationNeverUndoesActivation(t *testing.T) {
	live := MakeLiveTestFrame(32, 24, 1, 0x66)
	src := NewSyntheticCaptureSource(live)
	gate := NewInputGate(1, 1, src)
	gate.SetInstanceID("alloc-dup")
	gate.UpdateFrame(live)

	ack2, err := gate.PauseAndAcknowledge("alloc-dup", 2)
	require.NoError(t, err)
	assert.True(t, ack2.Applied)
	assert.True(t, ack2.Paused)

	gate.RegisterViewer("v-win", "op-winner", "human", "operator")
	require.NoError(t, gate.ActivateOperator("alloc-dup", 2, "op-winner", "human", "v-win"))
	deliverAndAckForUnitTest(t, gate, "alloc-dup", "v-win", "op-winner", live)

	// Duplicate pause for already-activated generation 2 and lower generation 1
	// MUST NEVER undo activation.
	dup2, err := gate.PauseAndAcknowledge("alloc-dup", 2)
	require.NoError(t, err)
	assert.False(t, dup2.Applied)
	assert.False(t, dup2.Paused)

	low1, err := gate.PauseAndAcknowledge("alloc-dup", 1)
	require.NoError(t, err)
	assert.False(t, low1.Applied)
	assert.False(t, low1.Paused)

	st := gate.Status()
	assert.Equal(t, int64(2), st.ControlGeneration)
	assert.Equal(t, "op-winner", st.ActiveOperatorID)
	assert.False(t, st.ControlPaused)

	ok, reason := gate.SubmitInput("v-win", InputEvent{Kind: InputKindKey, Keysym: 'k', KeyDown: true, ControlGeneration: 2})
	assert.True(t, ok, "winning operator input must remain accepted (reason=%s)", reason)
}

func TestSimulation_InstanceIdentityFence_WrongAllocationIDRejected(t *testing.T) {
	live := MakeLiveTestFrame(32, 24, 1, 0x71)
	src := NewSyntheticCaptureSource(live)
	gate := NewInputGate(1, 1, src)
	gate.SetInstanceID("alloc-A")
	gate.UpdateFrame(live)
	gate.RegisterViewer("v-1", "op-1", "agent", "operator")

	// Pause with valid generation (2) but wrong allocation_id MUST fail with zero mutation.
	_, err := gate.PauseAndAcknowledge("alloc-B", 2)
	assert.ErrorIs(t, err, ErrInstanceMismatch)
	assert.Equal(t, int64(1), gate.Status().ControlGeneration)
	assert.True(t, gate.Status().ControlPaused)

	// Pause with matching allocation_id succeeds.
	ack, err := gate.PauseAndAcknowledge("alloc-A", 2)
	require.NoError(t, err)
	assert.True(t, ack.Applied)
	assert.Equal(t, int64(2), gate.Status().ControlGeneration)

	// Activate with valid generation (2) but wrong allocation_id MUST fail with zero mutation.
	err = gate.ActivateOperator("alloc-B", 2, "op-1", "agent", "v-1")
	assert.ErrorIs(t, err, ErrInstanceMismatch)
	assert.True(t, gate.Status().ControlPaused)
	assert.Empty(t, gate.Status().ActiveOperatorID)

	// Activate with matching allocation_id succeeds.
	require.NoError(t, gate.ActivateOperator("alloc-A", 2, "op-1", "agent", "v-1"))
	assert.False(t, gate.Status().ControlPaused)
	assert.Equal(t, "op-1", gate.Status().ActiveOperatorID)

	// Ack and ConfirmTarget with wrong allocation_id MUST fail; matching allocation_id succeeds.
	_, obsSeq, sessGen, ctrlGen := gate.ViewerNeedsRenewal("v-1")
	marker, ok := gate.CompleteFrameWrite("v-1", obsSeq, sessGen, ctrlGen, live.Width, live.Height, live.Sequence)
	require.True(t, ok)
	assert.Equal(t, "alloc-A", marker.AllocationID)

	err = gate.AckViewerObservationCorrelated("alloc-B", marker.ConnectionID, "op-1", marker.CorrelationToken, marker.ObservationSeq, marker.SessionGeneration, marker.ControlGeneration, marker.Width, marker.Height)
	assert.ErrorIs(t, err, ErrInstanceMismatch)
	require.NoError(t, gate.AckViewerObservationCorrelated("alloc-A", marker.ConnectionID, "op-1", marker.CorrelationToken, marker.ObservationSeq, marker.SessionGeneration, marker.ControlGeneration, marker.Width, marker.Height))

	err = gate.ConfirmViewerTarget("alloc-B", "v-1", "editor-1")
	assert.ErrorIs(t, err, ErrInstanceMismatch)
	require.NoError(t, gate.ConfirmViewerTarget("alloc-A", "v-1", "editor-1"))
}

func TestSimulation_SameGenerationPrincipalReActivationRejected(t *testing.T) {
	live := MakeLiveTestFrame(32, 24, 1, 0x72)
	src := NewSyntheticCaptureSource(live)
	gate := NewInputGate(1, 1, src)
	gate.SetInstanceID("alloc-samegen")
	gate.UpdateFrame(live)

	_, err := gate.PauseAndAcknowledge("alloc-samegen", 2)
	require.NoError(t, err)

	gate.RegisterViewer("c1", "op-1", "human", "operator")
	gate.RegisterViewer("c2", "op-2", "human", "operator")

	// First activation at G=2 for op-1 succeeds.
	require.NoError(t, gate.ActivateOperator("alloc-samegen", 2, "op-1", "human", "c1"))

	// Second activation at the SAME G=2 for a different principal MUST be rejected
	// with zero host state mutation.
	err = gate.ActivateOperator("alloc-samegen", 2, "op-2", "human", "c2")
	assert.Error(t, err, "reusing generation G=2 for a different principal must be rejected")
	st := gate.Status()
	assert.Equal(t, int64(2), st.ControlGeneration)
	assert.Equal(t, "op-1", st.ActiveOperatorID)
	assert.False(t, st.ControlPaused)

	// Idempotent retry for the exact same decision (same G, same principal, same driving tab) succeeds.
	require.NoError(t, gate.ActivateOperator("alloc-samegen", 2, "op-1", "human", "c1"))
}

// TestComponent_IdleDesktopObservationRenewal_RealMuxAndWSWriter exercises the
// real SessionMultiplexer and WebSocket writer with a protocol test client
// reading negotiated ObservationMarker control frames directly from the stream
// (zero gate introspection, zero injected delivery).
//
// Browser-render integration gap (Phase 1.1): echoing the negotiated stream
// marker verifies authenticated stream delivery correlation only; Phase 1.2
// owns browser canvas decode/render acknowledgment.
func TestComponent_IdleDesktopObservationRenewal_RealMuxAndWSWriter(t *testing.T) {
	// Idle healthy source: delivers ONE initial frame and NEVER changes pixels
	// during the idle renewal scenarios.
	live := MakeLiveTestFrame(32, 24, 1, 0x3A)
	src := NewSyntheticCaptureSource(live)
	const allocID = "alloc-idle-renew"
	mux := NewSessionMultiplexer(allocID, "Idle Renew", 1, 1, src)
	mux.Start(context.Background())
	src.WaitStarted()
	t.Cleanup(func() { _ = mux.Close() })

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		principal := r.URL.Query().Get("principal")
		if principal == "" {
			principal = "op-1"
		}
		_ = mux.ServeViewerWS(w, r, ViewerIdentity{
			PrincipalID:   principal,
			PrincipalKind: "human",
			Role:          "owner",
		})
	}))
	t.Cleanup(srv.Close)
	wsBase := "ws" + strings.TrimPrefix(srv.URL, "http")

	// 1. Stock RFB client (no marker negotiation) receives ONLY binary RFB
	// frames (stock framing preserved) and fails closed with input blocked.
	stockWS, stockFrame := dialRFBViewer(t, wsBase+"?principal=op-1")
	require.Equal(t, byte(0x3A), stockFrame[16])

	// 2. Correlated protocol client negotiates stream markers BEFORE activation
	// (late activation scenario) and reads its initial frame + marker off the stream.
	ws, initFrame, initMarker := dialCorrelatedRFBViewer(t, wsBase+"?principal=op-1")
	require.Equal(t, byte(0x3A), initFrame[16])
	assert.Equal(t, allocID, initMarker.AllocationID)

	// Second correlated connection for wrong-connection ack test.
	wsOther, _, otherInitMarker := dialCorrelatedRFBViewer(t, wsBase+"?principal=op-2")
	require.NotEqual(t, initMarker.ConnectionID, otherInitMarker.ConnectionID)

	// Send an incremental RFB request BEFORE activation; must NOT confer readiness on its own.
	require.NoError(t, ws.WriteMessage(websocket.BinaryMessage, EncodeRFBFramebufferUpdateRequest(true, 0, 0, 32, 24)))
	time.Sleep(25 * time.Millisecond)

	// Late activation at gen 1 explicitly binding ws's connection_id:
	// invalidates observation and schedules full-frame renewal on the idle
	// desktop without upstream pixel change.
	require.NoError(t, mux.ActivateOperator(allocID, 1, "op-1", "human", initMarker.ConnectionID))

	// Stock client receives a pure binary RFB frame (no text control frame).
	_ = stockWS.SetReadDeadline(time.Now().Add(2 * time.Second))
	mtStock, stockRenew, err := stockWS.ReadMessage()
	require.NoError(t, err)
	assert.Equal(t, websocket.BinaryMessage, mtStock, "stock RFB client must receive only binary RFB frames")
	assert.Equal(t, byte(0x3A), stockRenew[16])
	_ = stockWS.SetReadDeadline(time.Time{})

	// Stock client without correlated ack fails closed: input rejected.
	require.NoError(t, stockWS.WriteMessage(websocket.BinaryMessage, EncodeRFBKeyEvent(true, 'S')))
	time.Sleep(30 * time.Millisecond)
	assert.Empty(t, src.InjectedEvents(), "uncorrelated stock RFB client must remain fail-closed")

	// Correlated client reads the renewed binary RFB frame + paired ObservationMarker directly from WS.
	renewedFrame, m1 := readFrameAndMarker(t, ws)
	assert.Equal(t, byte(0x3A), renewedFrame[16])
	assert.Equal(t, allocID, m1.AllocationID)
	assert.Equal(t, initMarker.ConnectionID, m1.ConnectionID)
	assert.Greater(t, m1.ObservationSeq, initMarker.ObservationSeq)

	// Drain wsOther's renewal frame + marker too.
	_, otherM1 := readFrameAndMarker(t, wsOther)

	// Absent ack: input before correlated ack MUST be rejected.
	require.NoError(t, ws.WriteMessage(websocket.BinaryMessage, EncodeRFBKeyEvent(true, 'X')))
	time.Sleep(30 * time.Millisecond)
	assert.Empty(t, src.InjectedEvents(), "input before correlated observation ack must be rejected")

	// Wrong-connection ack: using wsOther's connection_id or correlation_token for op-1 MUST fail.
	assert.Error(t, mux.Gate().AckViewerObservationCorrelated(
		otherM1.AllocationID, otherM1.ConnectionID, "op-1", otherM1.CorrelationToken,
		otherM1.ObservationSeq, otherM1.SessionGeneration, otherM1.ControlGeneration, otherM1.Width, otherM1.Height,
	), "wrong-principal/wrong-connection ack must fail")
	assert.Error(t, mux.Gate().AckViewerObservationCorrelated(
		m1.AllocationID, m1.ConnectionID, "op-1", otherM1.CorrelationToken,
		m1.ObservationSeq, m1.SessionGeneration, m1.ControlGeneration, m1.Width, m1.Height,
	), "mismatched correlation_token from another connection must fail")

	// Stale ack (using pre-activation initMarker) MUST fail.
	assert.Error(t, mux.Gate().AckViewerObservationCorrelated(
		initMarker.AllocationID, initMarker.ConnectionID, "op-1", initMarker.CorrelationToken,
		initMarker.ObservationSeq, initMarker.SessionGeneration, initMarker.ControlGeneration, initMarker.Width, initMarker.Height,
	), "stale pre-activation marker ack must fail")

	// Valid correlated observation ack unlocks exactly one edit without upstream pixel change.
	require.NoError(t, mux.Gate().AckViewerObservationCorrelated(
		m1.AllocationID, m1.ConnectionID, "op-1", m1.CorrelationToken,
		m1.ObservationSeq, m1.SessionGeneration, m1.ControlGeneration, m1.Width, m1.Height,
	))
	require.NoError(t, ws.WriteMessage(websocket.BinaryMessage, EncodeRFBKeyEvent(true, 'A')))
	require.Eventually(t, func() bool { return len(src.InjectedEvents()) == 1 }, 2*time.Second, 10*time.Millisecond)
	assert.Equal(t, uint32('A'), src.InjectedEvents()[0].Keysym)

	// Same-generation reset (RequireFreshObservation): advances observation_seq
	// within gen 1, blocks input, and reissues full frame + marker on idle desktop.
	mux.RequireFreshObservation()
	resetFrame, m2 := readFrameAndMarker(t, ws)
	assert.Equal(t, byte(0x3A), resetFrame[16])
	assert.Greater(t, m2.ObservationSeq, m1.ObservationSeq)
	assert.NotEqual(t, m1.CorrelationToken, m2.CorrelationToken)

	// Incremental request AFTER reset also does NOT confer readiness without correlated ack.
	require.NoError(t, ws.WriteMessage(websocket.BinaryMessage, EncodeRFBFramebufferUpdateRequest(true, 0, 0, 32, 24)))
	require.NoError(t, ws.WriteMessage(websocket.BinaryMessage, EncodeRFBKeyEvent(true, 'B')))
	time.Sleep(30 * time.Millisecond)
	assert.Len(t, src.InjectedEvents(), 1, "input after same-gen reset must stay blocked until new correlated ack")

	// Stale m1 ack MUST fail; fresh m2 ack succeeds.
	assert.Error(t, mux.Gate().AckViewerObservationCorrelated(
		m1.AllocationID, m1.ConnectionID, "op-1", m1.CorrelationToken,
		m1.ObservationSeq, m1.SessionGeneration, m1.ControlGeneration, m1.Width, m1.Height,
	))
	require.NoError(t, mux.Gate().AckViewerObservationCorrelated(
		m2.AllocationID, m2.ConnectionID, "op-1", m2.CorrelationToken,
		m2.ObservationSeq, m2.SessionGeneration, m2.ControlGeneration, m2.Width, m2.Height,
	))
	require.NoError(t, ws.WriteMessage(websocket.BinaryMessage, EncodeRFBKeyEvent(true, 'C')))
	require.Eventually(t, func() bool { return len(src.InjectedEvents()) == 2 }, 2*time.Second, 10*time.Millisecond)
	assert.Equal(t, uint32('C'), src.InjectedEvents()[1].Keysym)

	// Blocked WS writer + early ack attempt + superseded refresh:
	// Block ws's writer before WriteMessage; attempt early ack (MUST fail);
	// supersede with RequireFreshObservation while old write is blocked;
	// release old write (MUST confer ZERO readiness and emit NO marker for
	// superseded seq); then read and ack the superseding refresh's marker!
	writeEntered := make(chan struct{}, 4)
	releaseWrite := make(chan struct{})
	var blockOnce sync.Once
	mux.SetBeforeWriteHook(func(viewerID string) {
		if viewerID == m2.ConnectionID {
			blockOnce.Do(func() {
				writeEntered <- struct{}{}
				<-releaseWrite
			})
		}
	})

	mux.RequireFreshObservation()
	<-writeEntered
	supersededSeq := m2.ObservationSeq + 1
	// Early ack before WriteMessage completes MUST fail!
	assert.Error(t, mux.Gate().AckViewerObservationCorrelated(
		allocID, m2.ConnectionID, "op-1", m2.CorrelationToken,
		supersededSeq, m2.SessionGeneration, m2.ControlGeneration, m2.Width, m2.Height,
	), "early ack before write completion must fail")

	// Supersede while the old write is still blocked.
	mux.RequireFreshObservation()
	close(releaseWrite)

	// Read frames until we receive the superseding ObservationMarker text frame
	// (the superseded binary write fails revalidation so it emits NO marker).
	var mSupersededWinner ObservationMarker
	for {
		_ = ws.SetReadDeadline(time.Now().Add(2 * time.Second))
		mt, payload, rErr := ws.ReadMessage()
		require.NoError(t, rErr)
		if mt == websocket.TextMessage {
			require.NoError(t, json.Unmarshal(payload, &mSupersededWinner))
			if mSupersededWinner.ObservationSeq > supersededSeq {
				break
			}
		}
	}
	_ = ws.SetReadDeadline(time.Time{})
	mux.SetBeforeWriteHook(nil)

	// Superseded seq ack MUST fail; superseding marker ack succeeds.
	assert.Error(t, mux.Gate().AckViewerObservationCorrelated(
		allocID, m2.ConnectionID, "op-1", mSupersededWinner.CorrelationToken,
		supersededSeq, m2.SessionGeneration, m2.ControlGeneration, m2.Width, m2.Height,
	))
	require.NoError(t, mux.Gate().AckViewerObservationCorrelated(
		mSupersededWinner.AllocationID, mSupersededWinner.ConnectionID, "op-1", mSupersededWinner.CorrelationToken,
		mSupersededWinner.ObservationSeq, mSupersededWinner.SessionGeneration, mSupersededWinner.ControlGeneration, mSupersededWinner.Width, mSupersededWinner.Height,
	))

	// Capture lost (OutputPowerOff) invalidates readiness and blocks input.
	src.PushFrame(&Framebuffer{OutputPowerOff: true, SessionGeneration: 1})
	require.NoError(t, ws.WriteMessage(websocket.BinaryMessage, EncodeRFBKeyEvent(true, 'L')))
	time.Sleep(30 * time.Millisecond)
	assert.Len(t, src.InjectedEvents(), 2, "capture loss must block input")

	// Geometry change (48x32) requires fresh write + new-geometry correlated marker ack.
	resized := MakeLiveTestFrame(48, 32, 1, 0x5B)
	src.PushFrame(resized)
	resizedFrame, mResized := readFrameAndMarker(t, ws)
	// Geometry change is announced by a leading DesktopSize rectangle, so the
	// raw pixel rectangle starts after it.
	assert.Equal(t, uint16(2), binary.BigEndian.Uint16(resizedFrame[2:4]))
	assert.Equal(t, uint32(0xFFFFFF21), binary.BigEndian.Uint32(resizedFrame[12:16]))
	assert.Equal(t, byte(0x5B), resizedFrame[28])
	assert.Equal(t, uint16(48), mResized.Width)
	assert.Equal(t, uint16(32), mResized.Height)

	// Old geometry (32x24) ack MUST fail; new geometry (48x32) ack succeeds!
	assert.Error(t, mux.Gate().AckViewerObservationCorrelated(
		mResized.AllocationID, mResized.ConnectionID, "op-1", mResized.CorrelationToken,
		mResized.ObservationSeq, mResized.SessionGeneration, mResized.ControlGeneration, 32, 24,
	))
	require.NoError(t, mux.Gate().AckViewerObservationCorrelated(
		mResized.AllocationID, mResized.ConnectionID, "op-1", mResized.CorrelationToken,
		mResized.ObservationSeq, mResized.SessionGeneration, mResized.ControlGeneration, 48, 32,
	))
	require.NoError(t, ws.WriteMessage(websocket.BinaryMessage, EncodeRFBKeyEvent(true, 'R')))
	require.Eventually(t, func() bool { return len(src.InjectedEvents()) == 3 }, 2*time.Second, 10*time.Millisecond)
	assert.Equal(t, uint32('R'), src.InjectedEvents()[2].Keysym)
}

func TestSimulation_ExclusiveDrivingConnectionAcrossTabs(t *testing.T) {
	live := MakeLiveTestFrame(32, 24, 1, 0x81)
	src := NewSyntheticCaptureSource(live)
	gate := NewInputGate(1, 1, src)
	gate.SetInstanceID("alloc-tabs")
	gate.UpdateFrame(live)

	var hostPauses int
	gate.SetOnHostPause(func(ack ControlAck) { hostPauses++ })

	// Two tabs (c1, c2) of the SAME active principal.
	gate.RegisterViewer("c1", "op-1", "human", "owner")
	gate.RegisterViewer("c2", "op-1", "human", "owner")

	// Reject empty drivingConnID (no first-to-ack fallback).
	assert.Error(t, gate.ActivateOperator("alloc-tabs", 1, "op-1", "human", ""), "empty driving_conn_id must be rejected")

	// Explicitly designate c2 as the driving connection on activation (NOT first-to-ack).
	require.NoError(t, gate.ActivateOperator("alloc-tabs", 1, "op-1", "human", "c2"))
	assert.Equal(t, "c2", gate.Status().DrivingConnID)

	// Have sibling tab c1 ack FIRST (before c2). c1 MUST still NOT become driver!
	deliverAndAckForUnitTest(t, gate, "alloc-tabs", "c1", "op-1", live)
	ok, reason := gate.SubmitInput("c1", InputEvent{Kind: InputKindKey, Keysym: '1', KeyDown: true, ControlGeneration: 1})
	assert.False(t, ok, "non-driving sibling tab must be rejected even if it acked first")
	assert.Equal(t, RejectNotDrivingConnection, reason)

	// Now designated driving tab c2 acks. Interleave input from c2 and c1:
	// ONLY c2 is accepted; c1 is rejected with RejectNotDrivingConnection.
	deliverAndAckForUnitTest(t, gate, "alloc-tabs", "c2", "op-1", live)
	ok, reason = gate.SubmitInput("c2", InputEvent{Kind: InputKindKey, Keysym: 'A', KeyDown: true, ControlGeneration: 1})
	assert.True(t, ok, "designated driving tab c2 must be accepted (reason=%s)", reason)
	ok, reason = gate.SubmitInput("c1", InputEvent{Kind: InputKindKey, Keysym: 'B', KeyDown: true, ControlGeneration: 1})
	assert.False(t, ok)
	assert.Equal(t, RejectNotDrivingConnection, reason)
	ok, _ = gate.SubmitInput("c2", InputEvent{Kind: InputKindKey, Keysym: 'C', KeyDown: true, ControlGeneration: 1})
	assert.True(t, ok)

	// Closing driving tab c2 MUST pause control and leave sibling tab c1
	// strictly read-only (never silently transferring drive to c1).
	ack := gate.UnregisterViewer("c2")
	require.NotNil(t, ack)
	assert.True(t, ack.Paused)
	assert.True(t, gate.Status().ControlPaused)
	assert.Empty(t, gate.Status().DrivingConnID)
	assert.Equal(t, 1, hostPauses)

	ok, reason = gate.SubmitInput("c1", InputEvent{Kind: InputKindKey, Keysym: 'D', KeyDown: true, ControlGeneration: ack.ControlGeneration})
	assert.False(t, ok, "sibling tab c1 must stay read-only after driving tab closes")
	assert.Equal(t, RejectControlPaused, reason)
}

func TestSimulation_HeldPointerButtonsReleasedOnPauseAndDisconnect(t *testing.T) {
	live := MakeLiveTestFrame(64, 48, 1, 0x82)
	src := NewSyntheticCaptureSource(live)
	gate := NewInputGate(1, 1, src)
	gate.SetInstanceID("alloc-ptr")
	gate.UpdateFrame(live)

	gate.RegisterViewer("cA", "op-A", "human", "owner")
	gate.RegisterViewer("cB", "op-B", "human", "operator")

	// 1. Driver A presses pointer button (mask=0x01) at (120, 80); pause via
	// PauseAndAcknowledge MUST inject ButtonMask=0 at (120, 80) before driver B's
	// first accepted event.
	require.NoError(t, gate.ActivateOperator("alloc-ptr", 1, "op-A", "human", "cA"))
	deliverAndAckForUnitTest(t, gate, "alloc-ptr", "cA", "op-A", live)

	ok, reason := gate.SubmitInput("cA", InputEvent{
		Kind: InputKindPointer, ButtonMask: 0x01, X: 120, Y: 80, ControlGeneration: 1,
	})
	require.True(t, ok, "driver A pointer press must succeed (reason=%s)", reason)

	ack2, err := gate.PauseAndAcknowledge("alloc-ptr", 2)
	require.NoError(t, err)
	assert.Equal(t, uint8(0x01), ack2.ReleasedButtons)

	evs := src.InjectedEvents()
	require.Len(t, evs, 2)
	assert.Equal(t, InputKindPointer, evs[1].Kind)
	assert.Equal(t, uint8(0), evs[1].ButtonMask, "pause must release held pointer buttons")
	assert.Equal(t, uint16(120), evs[1].X)
	assert.Equal(t, uint16(80), evs[1].Y)

	// 2. Driver B takes control, presses button mask 0x04 at (200, 150), and
	// disconnects via UnregisterViewer -> MUST inject ButtonMask=0 at (200, 150).
	require.NoError(t, gate.ActivateOperator("alloc-ptr", 2, "op-B", "human", "cB"))
	deliverAndAckForUnitTest(t, gate, "alloc-ptr", "cB", "op-B", live)

	ok, reason = gate.SubmitInput("cB", InputEvent{
		Kind: InputKindPointer, ButtonMask: 0x04, X: 200, Y: 150, ControlGeneration: 2,
	})
	require.True(t, ok, "driver B pointer press must succeed (reason=%s)", reason)

	ackDisc := gate.UnregisterViewer("cB")
	require.NotNil(t, ackDisc)
	assert.Equal(t, uint8(0x04), ackDisc.ReleasedButtons)

	evs = src.InjectedEvents()
	require.Len(t, evs, 4)
	assert.Equal(t, InputKindPointer, evs[3].Kind)
	assert.Equal(t, uint8(0), evs[3].ButtonMask, "disconnect must release held pointer buttons")
	assert.Equal(t, uint16(200), evs[3].X)
	assert.Equal(t, uint16(150), evs[3].Y)
}

func TestComponent_RFBCaptureSource_SetPixelFormatNegotiated(t *testing.T) {
	cases := []struct {
		name      string
		bpp       byte
		depth     byte
		redShift  byte
		blueShift byte
	}{
		{name: "bgrx-32bpp-upstream", bpp: 32, depth: 24, redShift: 16, blueShift: 0},
		{name: "16bpp-upstream", bpp: 16, depth: 16, redShift: 11, blueShift: 0},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			t.Cleanup(func() { _ = ln.Close() })

			var gotPF []byte
			var pfMu sync.Mutex
			frame := MakeLiveTestFrame(16, 16, 1, 0xAB)

			go func() {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				defer func() { _ = conn.Close() }()
				br := bufio.NewReader(conn)
				_, _ = conn.Write([]byte(RFBProtocolVersion38))
				ver := make([]byte, 12)
				if _, err := io.ReadFull(br, ver); err != nil {
					return
				}
				_, _ = conn.Write([]byte{1, RFBSecurityNone})
				_, _ = br.ReadByte()
				_, _ = conn.Write([]byte{0, 0, 0, 0})
				_, _ = br.ReadByte()

				// Advertise non-RGBX ServerInit pixel format.
				srvInit := EncodeRFBServerInit(16, 16, tc.name)
				srvInit[4] = tc.bpp
				srvInit[5] = tc.depth
				srvInit[14] = tc.redShift
				srvInit[16] = tc.blueShift
				_, _ = conn.Write(srvInit)

				for {
					msgType, err := br.ReadByte()
					if err != nil {
						return
					}
					switch msgType {
					case RFBMsgSetPixelFormat:
						var pf [19]byte
						if _, err := io.ReadFull(br, pf[:]); err != nil {
							return
						}
						pfMu.Lock()
						gotPF = append([]byte{msgType}, pf[:]...)
						pfMu.Unlock()
					case RFBMsgSetEncodings:
						var hdr [3]byte
						_, _ = io.ReadFull(br, hdr[:])
						n := int(binary.BigEndian.Uint16(hdr[1:3]))
						_, _ = io.ReadFull(br, make([]byte, n*4))
					case RFBMsgFramebufferUpdateRequest:
						var req [9]byte
						_, _ = io.ReadFull(br, req[:])
						if req[0] == 0 {
							_, _ = conn.Write(EncodeRFBFramebufferUpdateRaw(frame))
						}
					}
				}
			}()

			src := NewRFBCaptureSource(ln.Addr().String(), 1)
			mux := NewSessionMultiplexer("alloc-pf-"+tc.name, tc.name, 1, 1, src)
			mux.Start(context.Background())
			t.Cleanup(func() { _ = mux.Close() })

			require.Eventually(t, func() bool {
				return mux.Status().FrameReady && src.LatestFrame() != nil
			}, 3*time.Second, 20*time.Millisecond)

			pfMu.Lock()
			pf := append([]byte(nil), gotPF...)
			pfMu.Unlock()
			require.Len(t, pf, 20, "RFBCaptureSource must send SetPixelFormat after ServerInit")
			assert.Equal(t, EncodeRFBSetPixelFormatRGBX32(), pf)
			assert.Equal(t, byte(0xAB), src.LatestFrame().Pixels[0], "RGBX pixel marker must decode accurately after SetPixelFormat")
		})
	}
}

func TestComponent_ContinuousBusyScreenFrames_NoAckStarvation(t *testing.T) {
	live := MakeLiveTestFrame(32, 24, 1, 0x10)
	src := NewSyntheticCaptureSource(live)
	const allocID = "alloc-busy"
	mux := NewSessionMultiplexer(allocID, "Busy Screen", 1, 1, src)
	mux.Start(context.Background())
	src.WaitStarted()
	t.Cleanup(func() { _ = mux.Close() })

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = mux.ServeViewerWS(w, r, ViewerIdentity{
			PrincipalID:   "op-1",
			PrincipalKind: "human",
			Role:          "owner",
		})
	}))
	t.Cleanup(srv.Close)
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

	ws, _, initMarker := dialCorrelatedRFBViewer(t, wsURL)
	require.NoError(t, mux.ActivateOperator(allocID, 1, "op-1", "human", initMarker.ConnectionID))

	// Continuously push upstream frames every 5ms WITHOUT stopping during ack or edit.
	stopFrames := make(chan struct{})
	var frameWG sync.WaitGroup
	frameWG.Add(1)
	go func() {
		defer frameWG.Done()
		ticker := time.NewTicker(5 * time.Millisecond)
		defer ticker.Stop()
		var b byte = 0x20
		for {
			select {
			case <-stopFrames:
				return
			case <-ticker.C:
				b++
				src.PushFrame(MakeLiveTestFrame(32, 24, 1, b))
			}
		}
	}()
	t.Cleanup(func() {
		close(stopFrames)
		frameWG.Wait()
	})

	// Read frames off the live busy stream until the post-activation marker arrives.
	var actMarker ObservationMarker
	for {
		_ = ws.SetReadDeadline(time.Now().Add(3 * time.Second))
		mt, payload, err := ws.ReadMessage()
		require.NoError(t, err)
		if mt == websocket.TextMessage {
			require.NoError(t, json.Unmarshal(payload, &actMarker))
			if actMarker.ObservationSeq > initMarker.ObservationSeq {
				break
			}
		}
	}
	_ = ws.SetReadDeadline(time.Time{})

	// Simulate client ack latency (40ms) while upstream frames continue streaming
	// every 5ms (~8 frames in flight) — token MUST NOT be overwritten/starved.
	time.Sleep(40 * time.Millisecond)

	require.NoError(t, mux.Gate().AckViewerObservationCorrelated(
		actMarker.AllocationID, actMarker.ConnectionID, "op-1", actMarker.CorrelationToken,
		actMarker.ObservationSeq, actMarker.SessionGeneration, actMarker.ControlGeneration, actMarker.Width, actMarker.Height,
	), "in-flight ack must succeed under continuous upstream frame updates")

	// Send keystroke while continuous upstream updates are STILL running.
	require.NoError(t, ws.WriteMessage(websocket.BinaryMessage, EncodeRFBKeyEvent(true, 'B')))
	require.Eventually(t, func() bool {
		evs := src.InjectedEvents()
		return len(evs) == 1 && evs[0].Keysym == 'B'
	}, 2*time.Second, 10*time.Millisecond)
}

func TestSimulation_FailClosedEmptyPrincipalAndRandFailure(t *testing.T) {
	live := MakeLiveTestFrame(32, 24, 1, 0x91)
	src := NewSyntheticCaptureSource(live)
	gate := NewInputGate(1, 1, src)
	gate.SetInstanceID("alloc-fc")
	gate.UpdateFrame(live)
	gate.RegisterViewer("v-1", "op-1", "human", "owner")
	require.NoError(t, gate.ActivateOperator("alloc-fc", 1, "op-1", "human", "v-1"))

	// 1. Fail closed on crypto/rand failure: CompleteFrameWrite returns ok=false
	// and does not mark delivery or emit a fallback token.
	gate.SetRandReader(func(b []byte) (int, error) {
		return 0, errors.New("entropy source unavailable")
	})
	_, obsSeq, sessGen, ctrlGen := gate.ViewerNeedsRenewal("v-1")
	marker, ok := gate.CompleteFrameWrite("v-1", obsSeq, sessGen, ctrlGen, live.Width, live.Height, live.Sequence)
	assert.False(t, ok, "CompleteFrameWrite must fail closed when CSPRNG fails")
	assert.Empty(t, marker.CorrelationToken)
	accepted, reason := gate.SubmitInput("v-1", InputEvent{Kind: InputKindKey, Keysym: 'x', KeyDown: true, ControlGeneration: 1})
	assert.False(t, accepted)
	assert.Equal(t, RejectBlindInput, reason)

	// Restore CSPRNG and mint a real marker.
	gate.SetRandReader(nil)
	marker, ok = gate.CompleteFrameWrite("v-1", obsSeq, sessGen, ctrlGen, live.Width, live.Height, live.Sequence)
	require.True(t, ok)
	require.NotEmpty(t, marker.CorrelationToken)

	// 2. Fail closed on empty principalID in AckViewerObservationCorrelated.
	err := gate.AckViewerObservationCorrelated(
		"alloc-fc", marker.ConnectionID, "", marker.CorrelationToken,
		marker.ObservationSeq, marker.SessionGeneration, marker.ControlGeneration, marker.Width, marker.Height,
	)
	assert.Error(t, err, "empty principal_id must be rejected")

	// Valid non-empty principalID succeeds.
	require.NoError(t, gate.AckViewerObservationCorrelated(
		"alloc-fc", marker.ConnectionID, "op-1", marker.CorrelationToken,
		marker.ObservationSeq, marker.SessionGeneration, marker.ControlGeneration, marker.Width, marker.Height,
	))
}

func TestComponent_RFBCaptureSource_WedgedUpstreamWriteDeadlineNoDeadlock(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })

	frame := MakeLiveTestFrame(16, 16, 1, 0x7E)
	stopSrv := make(chan struct{})
	t.Cleanup(func() { close(stopSrv) })

	// Upstream server completes handshake, sends one live frame, then stops
	// reading from the TCP socket completely so client writes eventually block.
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		if tc, ok := conn.(*net.TCPConn); ok {
			_ = tc.SetReadBuffer(4096)
		}
		br := bufio.NewReader(conn)
		_, _ = conn.Write([]byte(RFBProtocolVersion38))
		ver := make([]byte, 12)
		if _, err := io.ReadFull(br, ver); err != nil {
			return
		}
		_, _ = conn.Write([]byte{1, RFBSecurityNone})
		_, _ = br.ReadByte()
		_, _ = conn.Write([]byte{0, 0, 0, 0})
		_, _ = br.ReadByte()
		_, _ = conn.Write(EncodeRFBServerInit(16, 16, "Wedged RFB"))

		for {
			msgType, err := br.ReadByte()
			if err != nil {
				return
			}
			switch msgType {
			case RFBMsgSetPixelFormat:
				var pf [19]byte
				_, _ = io.ReadFull(br, pf[:])
			case RFBMsgSetEncodings:
				var hdr [3]byte
				_, _ = io.ReadFull(br, hdr[:])
				n := int(binary.BigEndian.Uint16(hdr[1:3]))
				_, _ = io.ReadFull(br, make([]byte, n*4))
			case RFBMsgFramebufferUpdateRequest:
				var req [9]byte
				_, _ = io.ReadFull(br, req[:])
				_, _ = conn.Write(EncodeRFBFramebufferUpdateRaw(frame))
				// Wedge: stop reading from the socket until test cleanup.
				<-stopSrv
				return
			}
		}
	}()

	src := NewRFBCaptureSource(ln.Addr().String(), 1)
	src.SetWriteTimeout(40 * time.Millisecond)
	mux := NewSessionMultiplexer("alloc-wedged", "Wedged", 1, 1, src)
	mux.Start(context.Background())
	t.Cleanup(func() { _ = mux.Close() })

	require.Eventually(t, func() bool {
		return mux.Status().FrameReady && src.LatestFrame() != nil
	}, 2*time.Second, 15*time.Millisecond)

	gate := mux.Gate()
	gate.RegisterViewer("v1", "op-1", "human", "owner")
	require.NoError(t, gate.ActivateOperator("alloc-wedged", 1, "op-1", "human", "v1"))
	deliverAndAckForUnitTest(t, gate, "alloc-wedged", "v1", "op-1", src.LatestFrame())

	// Flood clipboard payloads until the wedged TCP send buffer fills and
	// hits the 40ms write deadline.
	bigText := strings.Repeat("Z", 16*1024)
	var hitStall bool
	for i := 0; i < 512; i++ {
		ok, reason := gate.SubmitInput("v1", InputEvent{
			Kind:              InputKindClipboard,
			Text:              bigText,
			ControlGeneration: 1,
		})
		if !ok {
			assert.Equal(t, RejectCaptureStalled, reason)
			hitStall = true
			break
		}
	}
	require.True(t, hitStall, "wedged upstream must trigger bounded write deadline stall")

	// Subsequent SubmitInput MUST be rejected immediately.
	okAfter, _ := gate.SubmitInput("v1", InputEvent{
		Kind: InputKindKey, Keysym: 'a', KeyDown: true, ControlGeneration: 1,
	})
	assert.False(t, okAfter, "input after wedged write failure must be rejected")

	// PauseAndAcknowledge MUST complete within a tight bound (zero deadlock on g.mu).
	pauseDone := make(chan error, 1)
	go func() {
		_, pErr := gate.PauseAndAcknowledge("alloc-wedged", 2)
		pauseDone <- pErr
	}()
	select {
	case pErr := <-pauseDone:
		require.NoError(t, pErr)
	case <-time.After(500 * time.Millisecond):
		t.Fatal("PauseAndAcknowledge deadlocked or blocked after wedged upstream write")
	}
}

func TestComponent_BrokerDesktopManager_ConcurrentReserveAndCreateIdempotent(t *testing.T) {
	var factoryCalls atomic.Int64
	mgr := NewBrokerDesktopManager(BrokerDesktopConfig{
		BrokerID:           "broker-idemp",
		TargetID:           "linux-1",
		SupportedWorkloads: []string{"desktops"},
		EnabledWorkloads:   []string{"desktops"},
		MaxDesktops:        4,
		SourceFactory: func(ctx context.Context, desktopID, allocationID string) (CaptureSource, error) {
			factoryCalls.Add(1)
			time.Sleep(30 * time.Millisecond)
			return NewSyntheticCaptureSource(MakeLiveTestFrame(32, 24, 1, 0x33)), nil
		},
	})

	const n = 12
	results := make([]*BrokerAllocation, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	startCh := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-startCh
			results[idx], errs[idx] = mgr.ReserveAndCreate(context.Background(), "proj-1", "same-desktop-id", "Shared Desk", 1, 1)
		}(i)
	}
	close(startCh)
	wg.Wait()

	assert.Equal(t, int64(1), factoryCalls.Load(), "concurrent ReserveAndCreate for same desktopID must invoke factory once")
	used, _, _ := mgr.CapacitySnapshot()
	assert.Equal(t, 1, used, "concurrent ReserveAndCreate for same desktopID must consume strictly 1 slot")

	for i := 0; i < n; i++ {
		require.NoError(t, errs[i])
		require.NotNil(t, results[i])
		assert.Same(t, results[0], results[i], "every concurrent caller must receive the exact same *BrokerAllocation pointer")
	}
	t.Cleanup(func() { _, _ = mgr.DeleteAllocation(results[0].AllocationID) })
}

func TestComponent_RFBCaptureSource_NonFramebufferMessagesDiscardedWithoutDesync(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })

	frame := MakeLiveTestFrame(16, 16, 1, 0xCA)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		br := bufio.NewReader(conn)
		_, _ = conn.Write([]byte(RFBProtocolVersion38))
		ver := make([]byte, 12)
		if _, err := io.ReadFull(br, ver); err != nil {
			return
		}
		_, _ = conn.Write([]byte{1, RFBSecurityNone})
		_, _ = br.ReadByte()
		_, _ = conn.Write([]byte{0, 0, 0, 0})
		_, _ = br.ReadByte()
		_, _ = conn.Write(EncodeRFBServerInit(16, 16, "CutTextAndBell"))

		for {
			msgType, err := br.ReadByte()
			if err != nil {
				return
			}
			switch msgType {
			case RFBMsgSetPixelFormat:
				var pf [19]byte
				_, _ = io.ReadFull(br, pf[:])
			case RFBMsgSetEncodings:
				var hdr [3]byte
				_, _ = io.ReadFull(br, hdr[:])
				n := int(binary.BigEndian.Uint16(hdr[1:3]))
				_, _ = io.ReadFull(br, make([]byte, n*4))
			case RFBMsgFramebufferUpdateRequest:
				var req [9]byte
				_, _ = io.ReadFull(br, req[:])
				if req[0] == 0 {
					// Send SetColourMapEntries (count=3 -> 18 RGB payload bytes),
					// ServerCutText("hi"), and Bell BEFORE the real FramebufferUpdate.
					cm := make([]byte, 1+1+2+2+3*6)
					cm[0] = RFBMsgSetColourMapEntries
					binary.BigEndian.PutUint16(cm[2:4], 0)
					binary.BigEndian.PutUint16(cm[4:6], 3)
					for i := 6; i < len(cm); i++ {
						cm[i] = byte(i)
					}
					_, _ = conn.Write(cm)
					cut := []byte{RFBMsgServerCutText, 0, 0, 0, 0, 0, 0, 2, 'h', 'i'}
					_, _ = conn.Write(cut)
					_, _ = conn.Write([]byte{RFBMsgBell})
					_, _ = conn.Write(EncodeRFBFramebufferUpdateRaw(frame))
				}
			}
		}
	}()

	src := NewRFBCaptureSource(ln.Addr().String(), 1)
	var frameCount atomic.Int64
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		_ = src.Start(ctx, func(fb *Framebuffer) {
			if fb != nil && fb.CaptureHealthy {
				frameCount.Add(1)
			}
		})
	}()

	require.Eventually(t, func() bool {
		return src.LatestFrame() != nil && src.LatestFrame().CaptureHealthy
	}, 2*time.Second, 15*time.Millisecond)
	assert.Equal(t, int64(1), frameCount.Load(), "only the real FramebufferUpdate must be published")
	assert.Equal(t, byte(0xCA), src.LatestFrame().Pixels[0], "pixels following ServerCutText and Bell must arrive intact")
}

func TestComponent_RFBCaptureSource_HostileUpstreamBoundsFailClosed(t *testing.T) {
	runHostile := func(t *testing.T, serverFn func(conn net.Conn, br *bufio.Reader, holdOpen <-chan struct{})) error {
		t.Helper()
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		t.Cleanup(func() { _ = ln.Close() })

		holdOpen := make(chan struct{})
		t.Cleanup(func() { close(holdOpen) })

		go func() {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			defer func() { _ = conn.Close() }()
			br := bufio.NewReader(conn)
			_, _ = conn.Write([]byte(RFBProtocolVersion38))
			ver := make([]byte, 12)
			if _, err := io.ReadFull(br, ver); err != nil {
				return
			}
			_, _ = conn.Write([]byte{1, RFBSecurityNone})
			_, _ = br.ReadByte()
			_, _ = conn.Write([]byte{0, 0, 0, 0})
			_, _ = br.ReadByte()
			serverFn(conn, br, holdOpen)
			// Keep connection open so EOF cannot masquerade as a protocol cap error.
			<-holdOpen
		}()

		src := NewRFBCaptureSource(ln.Addr().String(), 1)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		return src.Start(ctx, nil)
	}

	waitForUpdateReq := func(br *bufio.Reader) bool {
		for {
			msgType, err := br.ReadByte()
			if err != nil {
				return false
			}
			switch msgType {
			case RFBMsgSetPixelFormat:
				var pf [19]byte
				_, _ = io.ReadFull(br, pf[:])
			case RFBMsgSetEncodings:
				var hdr [3]byte
				_, _ = io.ReadFull(br, hdr[:])
				n := int(binary.BigEndian.Uint16(hdr[1:3]))
				_, _ = io.ReadFull(br, make([]byte, n*4))
			case RFBMsgFramebufferUpdateRequest:
				var req [9]byte
				_, _ = io.ReadFull(br, req[:])
				return true
			}
		}
	}

	t.Run("dimension-cap", func(t *testing.T) {
		err := runHostile(t, func(conn net.Conn, br *bufio.Reader, _ <-chan struct{}) {
			hdr := EncodeRFBServerInit(MaxRFBDimension+1, 16, "Wide")
			_, _ = conn.Write(hdr)
		})
		require.Error(t, err)
		assert.ErrorContains(t, err, "invalid upstream RFB dimensions")
	})

	t.Run("total-framebuffer-bytes-cap", func(t *testing.T) {
		err := runHostile(t, func(conn net.Conn, br *bufio.Reader, _ <-chan struct{}) {
			// 16384 * 16384 * 4 = 1 GiB > 256 MiB cap while each axis <= 16384.
			hdr := EncodeRFBServerInit(MaxRFBDimension, MaxRFBDimension, "BigFB")
			_, _ = conn.Write(hdr)
		})
		require.Error(t, err)
		assert.ErrorContains(t, err, "framebuffer size")
		assert.ErrorContains(t, err, "exceeds cap")
	})

	t.Run("name-len-cap", func(t *testing.T) {
		err := runHostile(t, func(conn net.Conn, br *bufio.Reader, _ <-chan struct{}) {
			hdr := EncodeRFBServerInit(16, 16, "")
			binary.BigEndian.PutUint32(hdr[20:24], MaxRFBDesktopNameBytes+1)
			_, _ = conn.Write(hdr)
		})
		require.Error(t, err)
		assert.ErrorContains(t, err, "desktop name length")
		assert.ErrorContains(t, err, "exceeds cap")
	})

	t.Run("num-rects-cap", func(t *testing.T) {
		err := runHostile(t, func(conn net.Conn, br *bufio.Reader, _ <-chan struct{}) {
			_, _ = conn.Write(EncodeRFBServerInit(16, 16, "ManyRects"))
			if !waitForUpdateReq(br) {
				return
			}
			bad := make([]byte, 4)
			bad[0] = RFBMsgFramebufferUpdate
			binary.BigEndian.PutUint16(bad[2:4], MaxRFBRectsPerUpdate+1)
			_, _ = conn.Write(bad)
		})
		require.Error(t, err)
		assert.ErrorContains(t, err, "rectangle count")
		assert.ErrorContains(t, err, "exceeds cap")
	})

	t.Run("out-of-bounds-rect", func(t *testing.T) {
		err := runHostile(t, func(conn net.Conn, br *bufio.Reader, _ <-chan struct{}) {
			_, _ = conn.Write(EncodeRFBServerInit(16, 16, "OOB"))
			if !waitForUpdateReq(br) {
				return
			}
			// Send 1 rectangle claiming x=10, y=10, w=10, h=10 on a 16x16 framebuffer.
			bad := make([]byte, 16)
			bad[0] = RFBMsgFramebufferUpdate
			binary.BigEndian.PutUint16(bad[2:4], 1)
			binary.BigEndian.PutUint16(bad[4:6], 10)
			binary.BigEndian.PutUint16(bad[6:8], 10)
			binary.BigEndian.PutUint16(bad[8:10], 10)
			binary.BigEndian.PutUint16(bad[10:12], 10)
			binary.BigEndian.PutUint32(bad[12:16], uint32(RFBEncodingRaw))
			_, _ = conn.Write(bad)
		})
		require.Error(t, err)
		assert.ErrorContains(t, err, "out-of-bounds")
	})

	t.Run("server-cut-text-cap", func(t *testing.T) {
		err := runHostile(t, func(conn net.Conn, br *bufio.Reader, _ <-chan struct{}) {
			_, _ = conn.Write(EncodeRFBServerInit(16, 16, "BigCut"))
			if !waitForUpdateReq(br) {
				return
			}
			bad := make([]byte, 8)
			bad[0] = RFBMsgServerCutText
			binary.BigEndian.PutUint32(bad[4:8], MaxRFBServerCutTextBytes+1)
			_, _ = conn.Write(bad)
		})
		require.Error(t, err)
		assert.ErrorContains(t, err, "ServerCutText length")
		assert.ErrorContains(t, err, "exceeds cap")
	})

	t.Run("colour-map-entries-cap", func(t *testing.T) {
		err := runHostile(t, func(conn net.Conn, br *bufio.Reader, _ <-chan struct{}) {
			_, _ = conn.Write(EncodeRFBServerInit(16, 16, "BigCM"))
			if !waitForUpdateReq(br) {
				return
			}
			bad := make([]byte, 6)
			bad[0] = RFBMsgSetColourMapEntries
			binary.BigEndian.PutUint16(bad[4:6], MaxRFBColourMapEntries+1)
			_, _ = conn.Write(bad)
		})
		require.Error(t, err)
		assert.ErrorContains(t, err, "SetColourMapEntries count")
		assert.ErrorContains(t, err, "exceeds cap")
	})
}

func TestComponent_ExclusiveViewerID_EvictionGuardedTeardownAndRevokedInputBlocked(t *testing.T) {
	live := MakeLiveTestFrame(32, 24, 1, 0x21)
	src := NewSyntheticCaptureSource(live)
	const allocID = "alloc-viewerid"
	mux := NewSessionMultiplexer(allocID, "ViewerID", 1, 1, src)
	mux.Start(context.Background())
	src.WaitStarted()
	t.Cleanup(func() { _ = mux.Close() })

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = mux.ServeViewerWS(w, r, ViewerIdentity{
			ViewerID:      r.URL.Query().Get("vid"),
			PrincipalID:   r.URL.Query().Get("principal"),
			PrincipalKind: "human",
			Role:          "owner",
		})
	}))
	t.Cleanup(srv.Close)
	wsBase := "ws" + strings.TrimPrefix(srv.URL, "http")

	// 1. Dial first connection with fixed ViewerID="shared-vid".
	wsOld, _, _ := dialCorrelatedRFBViewer(t, wsBase+"?vid=shared-vid&principal=op-1")
	require.Equal(t, 1, mux.LiveViewerCount())

	// 2. Reconnect with the SAME ViewerID="shared-vid": old connection is evicted
	// and closed, and its deferred teardown MUST NOT unregister the new connection!
	wsNew, _, mNew := dialCorrelatedRFBViewer(t, wsBase+"?vid=shared-vid&principal=op-1")
	require.Equal(t, "shared-vid", mNew.ConnectionID)

	// Old connection must be closed promptly by eviction (not a read timeout).
	_ = wsOld.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
	_, _, oldErr := wsOld.ReadMessage()
	require.Error(t, oldErr, "evicted old connection must be closed")
	var netErr net.Error
	if errors.As(oldErr, &netErr) {
		assert.False(t, netErr.Timeout(), "evicted old connection must receive close error, not read timeout")
	}
	_ = wsOld.Close()

	// New connection MUST remain registered and continue receiving frames!
	require.Equal(t, 1, mux.LiveViewerCount())
	src.PushFrame(MakeLiveTestFrame(32, 24, 1, 0x99))
	_ = wsNew.SetReadDeadline(time.Now().Add(2 * time.Second))
	mt, upd, err := wsNew.ReadMessage()
	require.NoError(t, err)
	require.Equal(t, websocket.BinaryMessage, mt)
	assert.Equal(t, byte(0x99), upd[16], "active replacement session must still receive frames after old connection closes")
	_ = wsNew.SetReadDeadline(time.Time{})

	// 3. Activate op-1 on wsNew, ack, then revoke op-1 via DisconnectPrincipal:
	// orphaned/revoked connection cannot submit input.
	require.NoError(t, mux.ActivateOperator(allocID, 1, "op-1", "human", "shared-vid"))
	_, mAct := readFrameAndMarker(t, wsNew)
	require.NoError(t, mux.Gate().AckViewerObservationCorrelated(
		mAct.AllocationID, mAct.ConnectionID, "op-1", mAct.CorrelationToken,
		mAct.ObservationSeq, mAct.SessionGeneration, mAct.ControlGeneration, mAct.Width, mAct.Height,
	))

	mux.DisconnectPrincipal("op-1")
	_ = wsNew.WriteMessage(websocket.BinaryMessage, EncodeRFBKeyEvent(true, 'X'))
	time.Sleep(30 * time.Millisecond)
	assert.Empty(t, src.InjectedEvents(), "revoked principal's disconnected connection must not inject input")
}

func TestSimulation_ActivateOperator_RejectsUnavailableOrMismatchedConnection(t *testing.T) {
	live := MakeLiveTestFrame(32, 24, 1, 0x55)
	src := NewSyntheticCaptureSource(live)
	gate := NewInputGate(1, 1, src)
	gate.SetInstanceID("alloc-live-check")
	gate.UpdateFrame(live)

	// 1. Nonexistent connection_id must fail with ErrTargetConnectionUnavailable and keep gate paused.
	err := gate.CheckLiveViewer("alloc-live-check", "missing-conn", "op-1")
	assert.ErrorIs(t, err, ErrTargetConnectionUnavailable)
	err = gate.ActivateOperator("alloc-live-check", 1, "op-1", "human", "missing-conn")
	assert.ErrorIs(t, err, ErrTargetConnectionUnavailable)
	assert.True(t, gate.Status().ControlPaused)
	assert.Empty(t, gate.Status().ActiveOperatorID)

	// 2. Connection belonging to a different principal must fail with ErrTargetConnectionUnavailable.
	gate.RegisterViewer("conn-op2", "op-2", "human", "operator")
	err = gate.CheckLiveViewer("alloc-live-check", "conn-op2", "op-1")
	assert.ErrorIs(t, err, ErrTargetConnectionUnavailable)
	err = gate.ActivateOperator("alloc-live-check", 1, "op-1", "human", "conn-op2")
	assert.ErrorIs(t, err, ErrTargetConnectionUnavailable)
	assert.True(t, gate.Status().ControlPaused)
	assert.Empty(t, gate.Status().ActiveOperatorID)

	// 3. Disconnected connection must fail with ErrTargetConnectionUnavailable.
	gate.RegisterViewer("conn-op1", "op-1", "human", "operator")
	require.NoError(t, gate.CheckLiveViewer("alloc-live-check", "conn-op1", "op-1"))
	gate.UnregisterViewer("conn-op1")
	err = gate.ActivateOperator("alloc-live-check", 1, "op-1", "human", "conn-op1")
	assert.ErrorIs(t, err, ErrTargetConnectionUnavailable)
	assert.True(t, gate.Status().ControlPaused)
	assert.Empty(t, gate.Status().ActiveOperatorID)
}

func TestBrokerDesktopManager_AllocationReleaseCount(t *testing.T) {
	mgr := NewBrokerDesktopManager(BrokerDesktopConfig{
		BrokerID:           "broker-rel",
		TargetID:           "linux:broker-rel",
		SupportedWorkloads: []string{"desktops"},
		EnabledWorkloads:   []string{"desktops"},
		MaxDesktops:        2,
		SourceFactory: func(context.Context, string, string) (CaptureSource, error) {
			return NewSyntheticCaptureSource(MakeLiveTestFrame(32, 24, 1, 0x42)), nil
		},
	})
	t.Cleanup(func() { _ = mgr.Close() })

	alloc, err := mgr.ReserveAndCreate(context.Background(), "proj-1", "desk-rel-1", "ReleaseTest", 1, 1)
	require.NoError(t, err)
	assert.Equal(t, 0, mgr.AllocationReleaseCount(alloc.AllocationID))

	var wg sync.WaitGroup
	releasedCh := make(chan bool, 5)
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rel, delErr := mgr.DeleteAllocation(alloc.AllocationID)
			assert.NoError(t, delErr)
			releasedCh <- rel
		}()
	}
	wg.Wait()
	close(releasedCh)

	trueCount := 0
	for rel := range releasedCh {
		if rel {
			trueCount++
		}
	}
	assert.Equal(t, 1, trueCount, "concurrent DeleteAllocation must return released=true strictly once")
	assert.Equal(t, 1, mgr.AllocationReleaseCount(alloc.AllocationID), "per-allocation release count must transition 0 -> 1 strictly once")

	// Sequential repeat must also return false and preserve count == 1.
	relRepeat, err := mgr.DeleteAllocation(alloc.AllocationID)
	require.NoError(t, err)
	assert.False(t, relRepeat)
	assert.Equal(t, 1, mgr.AllocationReleaseCount(alloc.AllocationID))
	used, _, totalRel := mgr.CapacitySnapshot()
	assert.Equal(t, 0, used)
	assert.Equal(t, 1, totalRel)
}

func TestComponent_D5_HostPacing_20Hz_720p_Flood_TrailingFlush_And_BalancedInput(t *testing.T) {
	const (
		allocID     = "alloc-d5-flood"
		width       = uint16(1280)
		height      = uint16(720)
		totalFrames = 20
		framePeriod = 50 * time.Millisecond // 20 Hz
	)

	initial := MakeLiveTestFrame(width, height, 1, 0x01)
	initial.Sequence = 1
	src := NewSyntheticCaptureSource(initial)
	mux := NewSessionMultiplexer(allocID, "D5 20Hz Flood", 1, 1, src)
	require.Equal(t, DefaultViewerMinFrameInterval, mux.ViewerMinFrameInterval())
	mux.Start(context.Background())
	src.WaitStarted()
	t.Cleanup(func() { _ = mux.Close() })

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = mux.ServeViewerWS(w, r, ViewerIdentity{
			ViewerID:      r.URL.Query().Get("vid"),
			PrincipalID:   r.URL.Query().Get("principal"),
			PrincipalKind: "human",
			Role:          r.URL.Query().Get("role"),
		})
	}))
	t.Cleanup(srv.Close)
	wsBase := "ws" + strings.TrimPrefix(srv.URL, "http")

	wsDriver, _, mDriver := dialCorrelatedRFBViewer(t, wsBase+"?vid=v-driver&principal=op-1&role=owner")
	wsObserver, _, _ := dialCorrelatedRFBViewer(t, wsBase+"?vid=v-observer&principal=obs-1&role=viewer")

	// Activate v-driver and ack renewal so SubmitInput is ready.
	require.NoError(t, mux.ActivateOperator(allocID, 1, "op-1", "human", "v-driver"))
	_, mAct := readFrameAndMarker(t, wsDriver)
	require.NoError(t, mux.Gate().AckViewerObservationCorrelated(
		mAct.AllocationID, mAct.ConnectionID, "op-1", mAct.CorrelationToken,
		mAct.ObservationSeq, mAct.SessionGeneration, mAct.ControlGeneration, mAct.Width, mAct.Height,
	))
	// Drain observer's renewal frame+marker from ActivateOperator -> ScheduleRenewal.
	_, _ = readFrameAndMarker(t, wsObserver)
	_ = mDriver

	type viewerStats struct {
		mu         sync.Mutex
		frames     int
		lastMarker byte
		done       chan struct{}
	}
	startReader := func(ws *websocket.Conn) *viewerStats {
		st := &viewerStats{done: make(chan struct{})}
		go func() {
			defer close(st.done)
			for {
				mt, payload, err := ws.ReadMessage()
				if err != nil {
					return
				}
				if mt == websocket.BinaryMessage && len(payload) > 16 && payload[0] == RFBMsgFramebufferUpdate {
					st.mu.Lock()
					st.frames++
					st.lastMarker = payload[16]
					st.mu.Unlock()
				}
			}
		}()
		return st
	}

	driverStats := startReader(wsDriver)
	observerStats := startReader(wsObserver)

	// Pre-build 20 distinct 1280x720 frames so allocation does not skew 20 Hz timing.
	frames := make([]*Framebuffer, totalFrames)
	for i := 0; i < totalFrames; i++ {
		fb := MakeLiveTestFrame(width, height, 1, byte(0x40+i))
		fb.Sequence = uint64(i + 2)
		frames[i] = fb
	}

	// Run 20 Hz upstream flood concurrently with 20 KeyDown/KeyUp pairs.
	var (
		inputWG    sync.WaitGroup
		maxInputNs atomic.Int64
		inputFails atomic.Int64
	)
	inputWG.Add(1)
	go func() {
		defer inputWG.Done()
		for i := 0; i < 20; i++ {
			ks := uint32('a' + (i % 26))
			for _, down := range []bool{true, false} {
				start := time.Now()
				ok, _ := mux.Gate().SubmitInput("v-driver", InputEvent{
					Kind:              InputKindKey,
					Keysym:            ks,
					KeyDown:           down,
					ControlGeneration: 1,
				})
				elapsed := time.Since(start).Nanoseconds()
				for {
					prev := maxInputNs.Load()
					if elapsed <= prev || maxInputNs.CompareAndSwap(prev, elapsed) {
						break
					}
				}
				if !ok {
					inputFails.Add(1)
				}
			}
			time.Sleep(30 * time.Millisecond)
		}
	}()

	burstStart := time.Now()
	for i := 0; i < totalFrames; i++ {
		src.PushFrame(frames[i])
		if i+1 < totalFrames {
			time.Sleep(framePeriod)
		}
	}
	burstElapsed := time.Since(burstStart)
	inputWG.Wait()

	// Wait for trailing-edge flush to deliver the exact final frame after idle.
	finalMarker := byte(0x40 + totalFrames - 1)
	require.Eventually(t, func() bool {
		driverStats.mu.Lock()
		dm := driverStats.lastMarker
		driverStats.mu.Unlock()
		observerStats.mu.Lock()
		om := observerStats.lastMarker
		observerStats.mu.Unlock()
		return dm == finalMarker && om == finalMarker
	}, 2*time.Second, 15*time.Millisecond, "both viewers must converge to exact final frame via trailing-edge flush")

	// Close sockets cleanly and join readers before inspecting final counts.
	_ = wsDriver.Close()
	_ = wsObserver.Close()
	<-driverStats.done
	<-observerStats.done

	// Upper bound: 1 immediate first unmarked frame + floor(burstElapsed/125ms) + 1 trailing flush (+1 scheduling slack).
	maxExpectedWrites := int(burstElapsed/DefaultViewerMinFrameInterval) + 3
	driverStats.mu.Lock()
	driverCount := driverStats.frames
	driverFinal := driverStats.lastMarker
	driverStats.mu.Unlock()

	observerStats.mu.Lock()
	observerCount := observerStats.frames
	observerFinal := observerStats.lastMarker
	observerStats.mu.Unlock()

	assert.LessOrEqual(t, driverCount, maxExpectedWrites, "driver unmarked writes must be bounded to <= 8 Hz (+ trailing flush), got %d for %v burst", driverCount, burstElapsed)
	assert.LessOrEqual(t, observerCount, maxExpectedWrites, "observer unmarked writes must be bounded to <= 8 Hz (+ trailing flush), got %d for %v burst", observerCount, burstElapsed)
	assert.Less(t, driverCount, totalFrames, "driver must coalesce 20 Hz flood")
	assert.Less(t, observerCount, totalFrames, "observer must coalesce 20 Hz flood")
	assert.Equal(t, finalMarker, driverFinal, "driver must receive exact final frame")
	assert.Equal(t, finalMarker, observerFinal, "observer must receive exact final frame")

	// Verify 100% balanced KeyDown/KeyUp delivery with low latency.
	assert.Zero(t, inputFails.Load(), "zero KeyDown/KeyUp events may be dropped during 20 Hz flood")
	assert.Less(t, time.Duration(maxInputNs.Load()), 50*time.Millisecond, "SubmitInput must remain low-latency under 20 Hz flood")
	injected := src.InjectedEvents()
	require.Len(t, injected, 40, "all 20 KeyDown + 20 KeyUp events must be injected")
	for i := 0; i < len(injected); i += 2 {
		assert.True(t, injected[i].KeyDown, "event %d must be KeyDown", i)
		assert.False(t, injected[i+1].KeyDown, "event %d must be KeyUp", i+1)
		assert.Equal(t, injected[i].Keysym, injected[i+1].Keysym, "KeyDown/KeyUp pair %d must match keysym", i/2)
	}
}

func TestComponent_D5_HostPacing_ImmediateCorrelatedRenewalBypass(t *testing.T) {
	const (
		allocID = "alloc-d5-renewal-bypass"
		width   = uint16(128)
		height  = uint16(96)
	)
	initial := MakeLiveTestFrame(width, height, 1, 0x10)
	initial.Sequence = 1
	src := NewSyntheticCaptureSource(initial)
	mux := NewSessionMultiplexer(allocID, "D5 Renewal Bypass", 1, 1, src)
	// Use a generous 400ms pacing interval so immediate renewal (<100ms) is
	// unambiguously distinct from waiting out the pacing timer even on loaded CI.
	mux.SetViewerMinFrameInterval(400 * time.Millisecond)
	mux.Start(context.Background())
	src.WaitStarted()
	t.Cleanup(func() { _ = mux.Close() })

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = mux.ServeViewerWS(w, r, ViewerIdentity{
			ViewerID:      "v-handoff",
			PrincipalID:   "op-1",
			PrincipalKind: "human",
			Role:          "owner",
		})
	}))
	t.Cleanup(srv.Close)
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

	ws, _, _ := dialCorrelatedRFBViewer(t, wsURL)

	// Push one unmarked frame and read it so lastUnmarkedWriteAt is freshly set
	// and the viewer is now at the start of a 400ms pacing window.
	firstUnmarked := MakeLiveTestFrame(width, height, 1, 0x20)
	firstUnmarked.Sequence = 2
	src.PushFrame(firstUnmarked)
	_ = ws.SetReadDeadline(time.Now().Add(2 * time.Second))
	mt, upd, err := ws.ReadMessage()
	require.NoError(t, err)
	require.Equal(t, websocket.BinaryMessage, mt)
	require.Equal(t, byte(0x20), upd[16])
	_ = ws.SetReadDeadline(time.Time{})

	// Start a continuous 20 Hz unmarked flood in the background while inside
	// the 400ms pacing window.
	stopFlood := make(chan struct{})
	floodDone := make(chan struct{})
	go func() {
		defer close(floodDone)
		seq := uint64(3)
		ticker := time.NewTicker(50 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stopFlood:
				return
			case <-ticker.C:
				fb := MakeLiveTestFrame(width, height, 1, byte(0x30+(seq%64)))
				fb.Sequence = seq
				seq++
				src.PushFrame(fb)
			}
		}
	}()
	t.Cleanup(func() {
		select {
		case <-stopFlood:
		default:
			close(stopFlood)
		}
		<-floodDone
	})

	// Trigger handoff to control_generation=2 while inside the pacing window.
	time.Sleep(25 * time.Millisecond)
	handoffStart := time.Now()
	_, err = mux.Gate().PauseAndAcknowledge(allocID, 2)
	require.NoError(t, err)
	require.NoError(t, mux.ActivateOperator(allocID, 2, "op-1", "human", "v-handoff"))

	// Read frames until we see the correlated ObservationMarker for gen 2; it
	// MUST arrive immediately without waiting for the 400ms pacing window.
	var (
		gotMarker     ObservationMarker
		sawBinaryPrev bool
	)
	_ = ws.SetReadDeadline(time.Now().Add(2 * time.Second))
	for {
		mt, data, readErr := ws.ReadMessage()
		require.NoError(t, readErr)
		if mt == websocket.BinaryMessage && len(data) > 16 && data[0] == RFBMsgFramebufferUpdate {
			sawBinaryPrev = true
			continue
		}
		if mt == websocket.TextMessage {
			var m ObservationMarker
			require.NoError(t, json.Unmarshal(data, &m))
			if m.ControlGeneration == 2 {
				gotMarker = m
				break
			}
		}
	}
	renewalLatency := time.Since(handoffStart)
	_ = ws.SetReadDeadline(time.Time{})

	close(stopFlood)
	<-floodDone

	assert.True(t, sawBinaryPrev, "renewal ObservationMarker must be paired with a full RFB binary frame")
	assert.Equal(t, int64(2), gotMarker.ControlGeneration)
	assert.NotEmpty(t, gotMarker.CorrelationToken)
	assert.Less(t, renewalLatency, 200*time.Millisecond, "correlated renewal must bypass 400ms pacing window (took %v)", renewalLatency)

	// Confirm the delivered marker is accepted by the gate.
	require.NoError(t, mux.Gate().AckViewerObservationCorrelated(
		gotMarker.AllocationID, gotMarker.ConnectionID, "op-1", gotMarker.CorrelationToken,
		gotMarker.ObservationSeq, gotMarker.SessionGeneration, gotMarker.ControlGeneration, gotMarker.Width, gotMarker.Height,
	))
}

func TestComponent_D5_HostPacing_SlowViewerIsolation(t *testing.T) {
	const (
		allocID     = "alloc-d5-slow-viewer"
		width       = uint16(128)
		height      = uint16(96)
		totalFrames = 12
	)
	initial := MakeLiveTestFrame(width, height, 1, 0x05)
	initial.Sequence = 1
	src := NewSyntheticCaptureSource(initial)
	mux := NewSessionMultiplexer(allocID, "D5 Slow Viewer Isolation", 1, 1, src)
	mux.Start(context.Background())
	src.WaitStarted()
	t.Cleanup(func() { _ = mux.Close() })

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = mux.ServeViewerWS(w, r, ViewerIdentity{
			ViewerID:      r.URL.Query().Get("vid"),
			PrincipalID:   r.URL.Query().Get("principal"),
			PrincipalKind: "human",
			Role:          r.URL.Query().Get("role"),
		})
	}))
	t.Cleanup(srv.Close)
	wsBase := "ws" + strings.TrimPrefix(srv.URL, "http")

	wsFast, _, _ := dialCorrelatedRFBViewer(t, wsBase+"?vid=v-fast&principal=op-1&role=owner")
	wsSlow, _, _ := dialCorrelatedRFBViewer(t, wsBase+"?vid=v-slow&principal=obs-1&role=viewer")

	require.NoError(t, mux.ActivateOperator(allocID, 1, "op-1", "human", "v-fast"))
	_, mAct := readFrameAndMarker(t, wsFast)
	require.NoError(t, mux.Gate().AckViewerObservationCorrelated(
		mAct.AllocationID, mAct.ConnectionID, "op-1", mAct.CorrelationToken,
		mAct.ObservationSeq, mAct.SessionGeneration, mAct.ControlGeneration, mAct.Width, mAct.Height,
	))
	_, _ = readFrameAndMarker(t, wsSlow)

	// Block ONLY v-slow's writer goroutine on its first unmarked write.
	slowBlocked := make(chan struct{})
	releaseSlow := make(chan struct{})
	var slowBlockOnce sync.Once
	mux.SetBeforeWriteHook(func(viewerID string) {
		if viewerID == "v-slow" {
			slowBlockOnce.Do(func() {
				close(slowBlocked)
				<-releaseSlow
			})
		}
	})

	type readerState struct {
		mu         sync.Mutex
		frames     int
		lastMarker byte
		done       chan struct{}
	}
	readLoop := func(ws *websocket.Conn) *readerState {
		rs := &readerState{done: make(chan struct{})}
		go func() {
			defer close(rs.done)
			for {
				mt, payload, err := ws.ReadMessage()
				if err != nil {
					return
				}
				if mt == websocket.BinaryMessage && len(payload) > 16 && payload[0] == RFBMsgFramebufferUpdate {
					rs.mu.Lock()
					rs.frames++
					rs.lastMarker = payload[16]
					rs.mu.Unlock()
				}
			}
		}()
		return rs
	}
	fastState := readLoop(wsFast)
	slowState := readLoop(wsSlow)

	// Push 12 frames at 50ms (20 Hz) while v-slow is blocked for the first 8 frames,
	// and submit KeyDown/KeyUp pairs from v-fast throughout.
	var maxPushDur time.Duration
	for i := 0; i < totalFrames; i++ {
		fb := MakeLiveTestFrame(width, height, 1, byte(0x60+i))
		fb.Sequence = uint64(i + 2)
		start := time.Now()
		src.PushFrame(fb)
		if d := time.Since(start); d > maxPushDur {
			maxPushDur = d
		}
		if i == 0 {
			select {
			case <-slowBlocked:
			case <-time.After(2 * time.Second):
				t.Fatal("v-slow never entered blocked write hook")
			}
		}

		// Submit balanced key pair from fast driver while slow spectator is blocked.
		ks := uint32('a' + i)
		okDown, reasonDown := mux.Gate().SubmitInput("v-fast", InputEvent{
			Kind: InputKindKey, Keysym: ks, KeyDown: true, ControlGeneration: 1,
		})
		okUp, reasonUp := mux.Gate().SubmitInput("v-fast", InputEvent{
			Kind: InputKindKey, Keysym: ks, KeyDown: false, ControlGeneration: 1,
		})
		require.True(t, okDown, "driver KeyDown must not be blocked by slow spectator: %s", reasonDown)
		require.True(t, okUp, "driver KeyUp must not be blocked by slow spectator: %s", reasonUp)

		if i == 7 {
			// Verify fast viewer is progressing while slow viewer is still blocked.
			fastState.mu.Lock()
			fc := fastState.frames
			fastState.mu.Unlock()
			assert.GreaterOrEqual(t, fc, 2, "fast viewer must continue receiving paced frames while slow spectator is blocked")
			close(releaseSlow)
		}
		if i+1 < totalFrames {
			time.Sleep(50 * time.Millisecond)
		}
	}

	assert.Less(t, maxPushDur, 50*time.Millisecond, "upstream PushFrame must never block on slow viewer")

	finalMarker := byte(0x60 + totalFrames - 1)
	require.Eventually(t, func() bool {
		fastState.mu.Lock()
		fm := fastState.lastMarker
		fastState.mu.Unlock()
		slowState.mu.Lock()
		sm := slowState.lastMarker
		slowState.mu.Unlock()
		return fm == finalMarker && sm == finalMarker
	}, 2*time.Second, 15*time.Millisecond, "both fast and recovered slow viewer must converge to exact final frame")

	_ = wsFast.Close()
	_ = wsSlow.Close()
	<-fastState.done
	<-slowState.done

	slowState.mu.Lock()
	slowCount := slowState.frames
	slowState.mu.Unlock()
	assert.Less(t, slowCount, totalFrames, "slow viewer must coalesce rather than drain a backlog in a burst (got %d/%d)", slowCount, totalFrames)
	assert.Len(t, src.InjectedEvents(), totalFrames*2, "all driver KeyDown/KeyUp events must be delivered")
}

func TestComponent_D5_HostPacing_MidWindowTeardownCleanUnderRace(t *testing.T) {
	for iter := 0; iter < 5; iter++ {
		initial := MakeLiveTestFrame(64, 48, 1, 0x01)
		initial.Sequence = 1
		src := NewSyntheticCaptureSource(initial)
		mux := NewSessionMultiplexer("alloc-d5-teardown", "Teardown", 1, 1, src)
		mux.SetViewerMinFrameInterval(500 * time.Millisecond)
		mux.Start(context.Background())
		src.WaitStarted()

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = mux.ServeViewerWS(w, r, ViewerIdentity{
				ViewerID:      "v-teardown",
				PrincipalID:   "op-1",
				PrincipalKind: "human",
				Role:          "owner",
			})
		}))
		wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
		ws, _, _ := dialCorrelatedRFBViewer(t, wsURL)

		// First unmarked frame writes immediately; second arms the 500ms trailing timer.
		f1 := MakeLiveTestFrame(64, 48, 1, 0x11)
		f1.Sequence = 2
		src.PushFrame(f1)
		_ = ws.SetReadDeadline(time.Now().Add(2 * time.Second))
		_, _, err := ws.ReadMessage()
		require.NoError(t, err)

		f2 := MakeLiveTestFrame(64, 48, 1, 0x22)
		f2.Sequence = 3
		src.PushFrame(f2)
		time.Sleep(10 * time.Millisecond)

		// Tear down while pacing timer is armed.
		require.NoError(t, mux.Close())
		_ = ws.Close()
		srv.Close()
	}
}

func TestUnit_ViewerMailbox_PreservesImmediateRenewalOverUnmarkedAndOlderFrames(t *testing.T) {
	newMailbox := func() *viewerConn {
		return &viewerConn{
			id:               "v-mailbox",
			markerNegotiated: true,
			notifyCh:         make(chan struct{}, 1),
			closedCh:         make(chan struct{}),
		}
	}

	renewal := outboundFrame{
		payload:    []byte{RFBMsgFramebufferUpdate, 0xAA},
		sessionGen: 2,
		controlGen: 3,
		obsSeq:     4,
		width:      1280,
		height:     720,
		frameSeq:   10,
		healthy:    true,
		immediate:  true,
	}

	t.Run("unmarked_ordinary_frame_cannot_clobber_or_downgrade_pending_renewal", func(t *testing.T) {
		vc := newMailbox()
		vc.enqueue(renewal)

		// Enqueue an unmarked ordinary frame with a higher frameSeq before the
		// writer drains the mailbox; the pending immediate renewal MUST remain intact.
		vc.enqueue(outboundFrame{
			payload:    []byte{RFBMsgFramebufferUpdate, 0xBB},
			sessionGen: 2,
			controlGen: 3,
			obsSeq:     4,
			width:      1280,
			height:     720,
			frameSeq:   11,
			healthy:    true,
			immediate:  false,
		})

		got, ok := vc.dequeue()
		require.True(t, ok)
		assert.Equal(t, renewal, got, "unmarked ordinary frame must not overwrite or downgrade pending immediate renewal")
		assert.True(t, vc.sendBlocked.Load(), "coalesced write should record backpressure")
	})

	t.Run("older_generation_or_obsSeq_immediate_frame_cannot_clobber_newer_renewal", func(t *testing.T) {
		cases := []struct {
			name  string
			older outboundFrame
		}{
			{
				name: "older_control_gen",
				older: outboundFrame{
					payload: []byte{RFBMsgFramebufferUpdate, 0x01}, sessionGen: 2, controlGen: 2, obsSeq: 4,
					width: 1280, height: 720, frameSeq: 99, healthy: true, immediate: true,
				},
			},
			{
				name: "older_obs_seq",
				older: outboundFrame{
					payload: []byte{RFBMsgFramebufferUpdate, 0x02}, sessionGen: 2, controlGen: 3, obsSeq: 3,
					width: 1280, height: 720, frameSeq: 99, healthy: true, immediate: true,
				},
			},
			{
				name: "older_session_gen",
				older: outboundFrame{
					payload: []byte{RFBMsgFramebufferUpdate, 0x03}, sessionGen: 1, controlGen: 3, obsSeq: 4,
					width: 1280, height: 720, frameSeq: 99, healthy: true, immediate: true,
				},
			},
			{
				name: "same_epoch_older_frame_seq",
				older: outboundFrame{
					payload: []byte{RFBMsgFramebufferUpdate, 0x04}, sessionGen: 2, controlGen: 3, obsSeq: 4,
					width: 1280, height: 720, frameSeq: 9, healthy: true, immediate: true,
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				vc := newMailbox()
				vc.enqueue(renewal)
				vc.enqueue(tc.older)

				got, ok := vc.dequeue()
				require.True(t, ok)
				assert.Equal(t, renewal, got, "older frame (%s) must not clobber newer pending renewal", tc.name)
			})
		}
	})

	t.Run("fresher_immediate_renewal_replaces_pending_renewal", func(t *testing.T) {
		vc := newMailbox()
		vc.enqueue(renewal)

		fresher := renewal
		fresher.payload = []byte{RFBMsgFramebufferUpdate, 0xCC}
		fresher.frameSeq = 11
		vc.enqueue(fresher)

		got, ok := vc.dequeue()
		require.True(t, ok)
		assert.Equal(t, fresher, got, "fresher immediate renewal for same epoch should replace pending renewal")
	})
}

func TestSessionMultiplexer_CheckLiveViewerGrant_RejectsMismatchedGrantID(t *testing.T) {
	src := NewSyntheticCaptureSource(MakeLiveTestFrame(32, 24, 1, 0x42))
	mux := NewSessionMultiplexer("alloc-grant-check", "Grant Check", 1, 1, src)
	defer func() { _ = mux.Close() }()

	// Register a viewer directly on the multiplexer and input gate with GrantID="grant-A".
	vc := &viewerConn{
		id: "conn-grant-a",
		identity: ViewerIdentity{
			ViewerID:       "conn-grant-a",
			PrincipalID:    "user-1",
			PrincipalKind:  "human",
			Role:           "operator",
			GrantID:        "grant-A",
			GrantCreatedAt: time.Now().UTC(),
		},
		notifyCh: make(chan struct{}, 1),
		closedCh: make(chan struct{}),
	}
	mux.mu.Lock()
	mux.viewers[vc.id] = vc
	mux.gate.RegisterViewer(vc.id, vc.identity.PrincipalID, vc.identity.PrincipalKind, vc.identity.Role)
	mux.mu.Unlock()

	require.NoError(t, mux.CheckLiveViewerGrant("alloc-grant-check", vc.id, "user-1", "grant-A"))
	err := mux.CheckLiveViewerGrant("alloc-grant-check", vc.id, "user-1", "grant-B")
	assert.ErrorIs(t, err, ErrTargetConnectionUnavailable)
}
