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

package runtimebroker

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/wsprotocol"
	"github.com/gorilla/websocket"
)

// blockingAgentLookup is a minimal AgentLookup whose LookupAgent signals
// entered and blocks until release or ctx is done, letting tests hold a real
// PTY stream open through handleStreamOpen without launching a container.
type blockingAgentLookup struct {
	entered chan string
	release chan struct{}
}

func (b *blockingAgentLookup) LookupContainerID(context.Context, string, string) (string, error) {
	return "", nil
}

func (b *blockingAgentLookup) LookupAgent(ctx context.Context, slug, _ string) (*AgentLookupResult, error) {
	if b.entered != nil {
		select {
		case b.entered <- slug:
		default:
		}
	}
	if ctx != nil {
		select {
		case <-b.release:
		case <-ctx.Done():
		}
	} else {
		<-b.release
	}
	return nil, errors.New("test lookup ended")
}

func (b *blockingAgentLookup) RuntimeCommand() string { return "docker" }

// TestControlChannel_D1_CloseCancelsInFlightRequestAndReturnsPromptly verifies
// that Close() cancels in-flight tunneled HTTP requests and returns promptly
// without waiting for PongWait or a Hub disconnect (ptone/scion#10598, D1).
func TestControlChannel_D1_CloseCancelsInFlightRequestAndReturnsPromptly(t *testing.T) {
	handlerEntered := make(chan struct{})
	handlerExit := make(chan struct{})
	var handlerCtxCanceled atomic.Bool
	handlerFallback := make(chan struct{})
	defer close(handlerFallback)

	mux := http.NewServeMux()
	mux.HandleFunc("/slow", func(w http.ResponseWriter, r *http.Request) {
		close(handlerEntered)
		defer close(handlerExit)
		select {
		case <-r.Context().Done():
			handlerCtxCanceled.Store(true)
			w.WriteHeader(http.StatusRequestTimeout)
		case <-handlerFallback:
			w.WriteHeader(http.StatusOK)
		}
	})

	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	hubRelease := make(chan struct{})
	defer close(hubRelease)
	hubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		if _, _, err := conn.ReadMessage(); err != nil {
			return
		}
		_ = conn.WriteJSON(wsprotocol.NewConnectedMessage("broker-d1", "sess-d1", 30000))
		req := wsprotocol.NewRequestEnvelope("req-d1", http.MethodGet, "/slow", "", nil, nil)
		_ = conn.WriteJSON(req)
		<-hubRelease
	}))
	defer hubSrv.Close()

	cfg := DefaultControlChannelConfig()
	cfg.HubEndpoint = hubSrv.URL
	cfg.BrokerID = "broker-d1"
	cfg.PingInterval = 30 * time.Second
	cfg.PongWait = 30 * time.Second

	client := NewControlChannelClient(cfg, mux, nil, "hub-d1", slog.Default())
	connectDone := make(chan error, 1)
	go func() {
		connectDone <- client.Connect(context.Background())
	}()

	select {
	case <-handlerEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for tunneled handler to start")
	}

	closeDone := make(chan error, 1)
	go func() {
		closeDone <- client.Close()
	}()

	select {
	case err := <-closeDone:
		if err != nil {
			t.Errorf("Close() returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		// Unblock cleanup so the test does not hang on failure.
		hubSrv.CloseClientConnections()
		t.Fatal("Close() deadlocked waiting for in-flight request (D1)")
	}

	select {
	case <-handlerExit:
	case <-time.After(2 * time.Second):
		t.Fatal("tunneled handler did not exit after Close()")
	}
	if !handlerCtxCanceled.Load() {
		t.Error("expected tunneled request context to be cancelled by Close()")
	}

	select {
	case err := <-connectDone:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("Connect() = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Connect() did not return after Close()")
	}
}

// TestControlChannel_D2_CloseAndExitPathsMarkDisconnectedAndCloseStreams
// verifies that every exit path of runMessageLoop marks the client disconnected,
// invokes OnConnectionStateChange(false) exactly once, and closes open streams,
// and that doConnect does not mark connected after c.ctx is cancelled
// (ptone/scion#10598, D2).
func TestControlChannel_D2_CloseAndExitPathsMarkDisconnectedAndCloseStreams(t *testing.T) {
	t.Run("Close after Connect marks disconnected and closes open streams", func(t *testing.T) {
		stateCh := make(chan bool, 4)
		var stateMu sync.Mutex
		var transitions []bool

		lookup := &blockingAgentLookup{
			entered: make(chan string, 1),
			release: make(chan struct{}),
		}
		defer close(lookup.release)

		upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
		sendOpen := make(chan struct{})
		hubDone := make(chan struct{})
		defer close(hubDone)

		hubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer func() { _ = conn.Close() }()
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
			_ = conn.WriteJSON(wsprotocol.NewConnectedMessage("broker-d2", "sess-d2", 30000))
			<-sendOpen
			_ = conn.WriteJSON(wsprotocol.NewStreamOpenMessage("stream-d2", wsprotocol.StreamTypePTY, "agent-1", "proj-1", 80, 24))
			for {
				select {
				case <-hubDone:
					return
				case <-time.After(10 * time.Millisecond):
					if err := conn.WriteJSON(wsprotocol.NewPingMessage()); err != nil {
						return
					}
				}
			}
		}))
		defer hubSrv.Close()

		cfg := DefaultControlChannelConfig()
		cfg.HubEndpoint = hubSrv.URL
		cfg.BrokerID = "broker-d2"
		cfg.OnConnectionStateChange = func(connected bool) {
			stateMu.Lock()
			transitions = append(transitions, connected)
			stateMu.Unlock()
			stateCh <- connected
		}

		client := NewControlChannelClient(cfg, http.NotFoundHandler(), lookup, "hub-d2", slog.Default())
		connectDone := make(chan error, 1)
		go func() {
			connectDone <- client.Connect(context.Background())
		}()

		select {
		case got := <-stateCh:
			if !got {
				t.Fatal("first state transition = false, want true")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for connected state")
		}

		close(sendOpen)
		select {
		case <-lookup.entered:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for stream-d2 to start")
		}

		client.streamMu.RLock()
		streamHandler := client.streams["stream-d2"]
		client.streamMu.RUnlock()
		if streamHandler == nil {
			t.Fatal("expected stream-d2 to be registered")
		}

		// Hold a tracked slot briefly so Close() cancels c.ctx while runMessageLoop
		// is active and processing pings.
		if !client.addTracked() {
			t.Fatal("addTracked failed")
		}
		closeDone := make(chan error, 1)
		go func() {
			closeDone <- client.Close()
		}()

		select {
		case err := <-connectDone:
			if !errors.Is(err, context.Canceled) {
				client.wg.Done()
				t.Fatalf("Connect() = %v, want context.Canceled", err)
			}
		case <-time.After(5 * time.Second):
			client.wg.Done()
			t.Fatal("timed out waiting for Connect() to return")
		}
		client.wg.Done()
		select {
		case err := <-closeDone:
			if err != nil {
				t.Errorf("Close() returned error: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for Close() to return")
		}

		if client.IsConnected() {
			t.Error("IsConnected() = true after Close() and Connect() returned, want false")
		}
		if got := client.CommandPathState(); got == api.BrokerHealthHealthy {
			t.Errorf("CommandPathState() = %q after Close(), want non-healthy", got)
		}
		stateMu.Lock()
		gotTransitions := append([]bool(nil), transitions...)
		stateMu.Unlock()
		if len(gotTransitions) != 2 || !gotTransitions[0] || gotTransitions[1] {
			t.Errorf("OnConnectionStateChange transitions = %v, want [true false]", gotTransitions)
		}
		if !streamHandler.isClosed() {
			streamHandler.claimClose()
			t.Error("streamHandler was not closed on disconnect (leaked input.run)")
		}
	})

	t.Run("runMessageLoop ctx.Done exit calls markDisconnected", func(t *testing.T) {
		brokerConn, hubConn, cleanup := newWSPair(t)
		defer cleanup()

		var stateMu sync.Mutex
		var transitions []bool
		ctx, cancel := context.WithCancel(context.Background())

		client := &ControlChannelClient{
			config: ControlChannelConfig{
				PingInterval: time.Minute,
				PongWait:     time.Minute,
				OnConnectionStateChange: func(connected bool) {
					stateMu.Lock()
					transitions = append(transitions, connected)
					stateMu.Unlock()
				},
			},
			conn:        brokerConn,
			connected:   true,
			handlers:    http.NotFoundHandler(),
			log:         slog.Default(),
			streams:     make(map[string]*StreamHandler),
			dispatchSem: make(chan struct{}, 1),
			cancels:     make(map[string]*requestCancel),
			ctx:         ctx,
			cancel:      cancel,
		}

		h := &StreamHandler{
			streamID: "s-ctx",
			closeCh:  make(chan struct{}),
		}
		client.streams["s-ctx"] = h

		loopDone := make(chan struct{})
		go func() {
			defer close(loopDone)
			client.runMessageLoop()
		}()

		// Cancel context without closing the socket, then send a ping so
		// ReadMessage returns and the loop hits `case <-c.ctx.Done(): return`.
		cancel()
		_ = hubConn.WriteJSON(wsprotocol.NewPingMessage())

		select {
		case <-loopDone:
		case <-time.After(5 * time.Second):
			_ = hubConn.Close()
			t.Fatal("runMessageLoop did not exit after ctx.Done")
		}

		if client.IsConnected() {
			t.Error("IsConnected() = true after ctx.Done exit, want false")
		}
		stateMu.Lock()
		got := append([]bool(nil), transitions...)
		stateMu.Unlock()
		if len(got) != 1 || got[0] {
			t.Errorf("OnConnectionStateChange = %v, want [false]", got)
		}
		if !h.isClosed() {
			h.claimClose()
			t.Error("open stream was not closed on ctx.Done exit")
		}
	})

	t.Run("runMessageLoop !addTracked exit calls markDisconnected", func(t *testing.T) {
		brokerConn, _, cleanup := newWSPair(t)
		defer cleanup()

		var stateMu sync.Mutex
		var transitions []bool
		ctx, cancel := context.WithCancel(context.Background())
		cancel() // already cancelled so addTracked() returns false

		client := &ControlChannelClient{
			config: ControlChannelConfig{
				PingInterval: time.Minute,
				PongWait:     time.Minute,
				OnConnectionStateChange: func(connected bool) {
					stateMu.Lock()
					transitions = append(transitions, connected)
					stateMu.Unlock()
				},
			},
			conn:        brokerConn,
			connected:   true,
			handlers:    http.NotFoundHandler(),
			log:         slog.Default(),
			streams:     make(map[string]*StreamHandler),
			dispatchSem: make(chan struct{}, 1),
			cancels:     make(map[string]*requestCancel),
			ctx:         ctx,
			cancel:      cancel,
		}

		h := &StreamHandler{
			streamID: "s-untracked",
			closeCh:  make(chan struct{}),
		}
		client.streams["s-untracked"] = h

		client.runMessageLoop()

		if client.IsConnected() {
			t.Error("IsConnected() = true after !addTracked exit, want false")
		}
		stateMu.Lock()
		got := append([]bool(nil), transitions...)
		stateMu.Unlock()
		if len(got) != 1 || got[0] {
			t.Errorf("OnConnectionStateChange = %v, want [false]", got)
		}
		if !h.isClosed() {
			h.claimClose()
			t.Error("open stream was not closed on !addTracked exit")
		}
	})

	t.Run("doConnect does not mark connected if ctx cancelled during handshake", func(t *testing.T) {
		var stateMu sync.Mutex
		var transitions []bool

		connectCtx, cancelConnect := context.WithCancel(context.Background())
		defer cancelConnect()

		upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
		hubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer func() { _ = conn.Close() }()
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
			// Cancel Connect's context right before sending the connected frame:
			// waitForConnected() reads the frame and succeeds, so doConnect must
			// re-check c.ctx.Err() before marking connected=true.
			cancelConnect()
			_ = conn.WriteJSON(wsprotocol.NewConnectedMessage("broker-d2-hs", "sess-d2-hs", 30000))
			_, _, _ = conn.ReadMessage()
		}))
		defer hubSrv.Close()

		cfg := DefaultControlChannelConfig()
		cfg.HubEndpoint = hubSrv.URL
		cfg.BrokerID = "broker-d2-hs"
		cfg.OnConnectionStateChange = func(connected bool) {
			stateMu.Lock()
			transitions = append(transitions, connected)
			stateMu.Unlock()
		}

		client := NewControlChannelClient(cfg, http.NotFoundHandler(), nil, "hub-d2-hs", slog.Default())
		err := client.Connect(connectCtx)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Connect() = %v, want context.Canceled", err)
		}
		if client.IsConnected() {
			t.Error("IsConnected() = true after cancelled handshake, want false")
		}
		client.mu.RLock()
		gotConn := client.conn
		client.mu.RUnlock()
		if gotConn != nil {
			t.Error("c.conn != nil after cancelled handshake, want nil")
		}
		stateMu.Lock()
		got := append([]bool(nil), transitions...)
		stateMu.Unlock()
		if len(got) != 0 {
			t.Errorf("OnConnectionStateChange = %v, want no transitions on cancelled handshake", got)
		}
	})

	t.Run("markDisconnected does not double-fire OnConnectionStateChange", func(t *testing.T) {
		var calls atomic.Int32
		cfg := DefaultControlChannelConfig()
		cfg.OnConnectionStateChange = func(connected bool) {
			if !connected {
				calls.Add(1)
			}
		}
		client := NewControlChannelClient(cfg, nil, nil, "hub-d2-idem", slog.Default())
		client.mu.Lock()
		client.connected = true
		client.mu.Unlock()

		client.markDisconnected()
		client.markDisconnected()

		if got := calls.Load(); got != 1 {
			t.Errorf("OnConnectionStateChange(false) called %d times, want 1", got)
		}
	})
}

// TestControlChannel_D4_HandleStreamOpenRejectsUnknownTypeAndDuplicateID
// verifies that handleStreamOpen validates StreamType and duplicate StreamID
// before inserting into c.streams or starting input.run, replies StreamClose
// for unknown stream types, and rejects duplicate IDs without overwriting or
// leaking the existing stream handler (ptone/scion#10598, D4).
func TestControlChannel_D4_HandleStreamOpenRejectsUnknownTypeAndDuplicateID(t *testing.T) {
	t.Run("unknown stream type is not registered and replies StreamClose", func(t *testing.T) {
		brokerConn, hubConn, cleanup := newWSPair(t)
		defer cleanup()

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		client := &ControlChannelClient{
			config:      ControlChannelConfig{Debug: true},
			conn:        brokerConn,
			connected:   true,
			handlers:    http.NotFoundHandler(),
			log:         slog.Default(),
			streams:     make(map[string]*StreamHandler),
			dispatchSem: make(chan struct{}, 1),
			cancels:     make(map[string]*requestCancel),
			ctx:         ctx,
			cancel:      cancel,
		}

		feed(t, client, wsprotocol.NewStreamOpenMessage("s-unknown", "unsupported_kind", "a1", "p1", 80, 24))

		client.streamMu.RLock()
		h, exists := client.streams["s-unknown"]
		client.streamMu.RUnlock()
		if exists || h != nil {
			if h != nil {
				h.claimClose()
			}
			t.Fatal("unknown stream type must not be registered in c.streams")
		}

		expectStreamClose(t, hubConn, "s-unknown", wsprotocol.ClosePTYProtocolError, wsprotocol.CloseReasonStreamOpenFailed)
		waitWG(t, client)
	})

	t.Run("duplicate stream ID is rejected without overwriting or leaking existing handler", func(t *testing.T) {
		brokerConn, hubConn, cleanup := newWSPair(t)
		defer cleanup()

		lookup := &blockingAgentLookup{
			entered: make(chan string, 2),
			release: make(chan struct{}),
		}
		defer close(lookup.release)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		client := &ControlChannelClient{
			config:      ControlChannelConfig{Debug: true},
			conn:        brokerConn,
			connected:   true,
			handlers:    http.NotFoundHandler(),
			agentLookup: lookup,
			log:         slog.Default(),
			streams:     make(map[string]*StreamHandler),
			dispatchSem: make(chan struct{}, 1),
			cancels:     make(map[string]*requestCancel),
			ctx:         ctx,
			cancel:      cancel,
		}

		feed(t, client, wsprotocol.NewStreamOpenMessage("s-dup", wsprotocol.StreamTypePTY, "a1", "p1", 80, 24))
		select {
		case <-lookup.entered:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for first PTY stream to start")
		}

		client.streamMu.RLock()
		firstHandler := client.streams["s-dup"]
		client.streamMu.RUnlock()
		if firstHandler == nil {
			t.Fatal("expected first stream handler to be registered")
		}

		// Duplicate open with same StreamID must be rejected without replacing
		// firstHandler or sending a StreamClose that would tear down the live
		// stream on the Hub.
		feed(t, client, wsprotocol.NewStreamOpenMessage("s-dup", wsprotocol.StreamTypePTY, "a1", "p1", 80, 24))

		client.streamMu.RLock()
		currentHandler := client.streams["s-dup"]
		client.streamMu.RUnlock()
		if currentHandler != firstHandler {
			t.Fatal("duplicate StreamOpen overwrote existing stream handler")
		}
		if firstHandler.isClosed() {
			t.Fatal("duplicate StreamOpen unexpectedly closed existing stream handler")
		}

		// Verify no spurious StreamClose was sent for s-dup by sending a
		// sentinel data frame on s-dup and confirming it is the first frame on hubConn.
		if err := client.SendStreamData("s-dup", []byte("still-alive")); err != nil {
			t.Fatalf("SendStreamData(s-dup): %v", err)
		}
		if err := hubConn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
			t.Fatal(err)
		}
		var frame wsprotocol.StreamFrame
		if err := hubConn.ReadJSON(&frame); err != nil {
			t.Fatalf("read frame on hubConn: %v", err)
		}
		if frame.Type != wsprotocol.TypeStream || frame.StreamID != "s-dup" || string(frame.Data) != "still-alive" {
			t.Fatalf("first frame on hubConn = %+v, want stream s-dup/still-alive", frame)
		}

		// Disconnecting closes the original handler cleanly (no orphan).
		client.markDisconnected()
		if !firstHandler.isClosed() {
			firstHandler.claimClose()
			t.Fatal("firstHandler was not closed by markDisconnected")
		}
		waitWG(t, client)
	})

	t.Run("empty stream ID is ignored without registering, spawning, or sending StreamClose", func(t *testing.T) {
		brokerConn, hubConn, cleanup := newWSPair(t)
		defer cleanup()

		var ptyStarted atomic.Int32
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		client := &ControlChannelClient{
			config:      ControlChannelConfig{Debug: true},
			conn:        brokerConn,
			connected:   true,
			handlers:    http.NotFoundHandler(),
			log:         slog.Default(),
			streams:     make(map[string]*StreamHandler),
			dispatchSem: make(chan struct{}, 1),
			cancels:     make(map[string]*requestCancel),
			ctx:         ctx,
			cancel:      cancel,
			startPTYStream: func(*StreamHandler, int, int) {
				ptyStarted.Add(1)
			},
		}

		feed(t, client, wsprotocol.NewStreamOpenMessage("", wsprotocol.StreamTypePTY, "a1", "p1", 80, 24))

		client.streamMu.RLock()
		nStreams := len(client.streams)
		client.streamMu.RUnlock()
		if nStreams != 0 {
			t.Fatalf("len(c.streams) = %d after empty StreamID open, want 0", nStreams)
		}
		if got := ptyStarted.Load(); got != 0 {
			t.Fatalf("PTY handler started %d times for empty StreamID, want 0", got)
		}

		// Verify no StreamClose was sent for the empty StreamID by sending a
		// sentinel unknown-type StreamOpen and confirming its StreamClose is
		// the very first frame received on hubConn.
		feed(t, client, wsprotocol.NewStreamOpenMessage("s-sentinel", "unsupported_kind", "a1", "p1", 80, 24))
		expectStreamClose(t, hubConn, "s-sentinel", wsprotocol.ClosePTYProtocolError, wsprotocol.CloseReasonStreamOpenFailed)
		waitWG(t, client)
	})
}

// TestControlChannel_CloseStreamAndMarkDisconnectedAtomic verifies that
// CloseStream claims handler closure before releasing streamMu, so a
// concurrent markDisconnected cannot observe an empty stream map and return
// while the handler is still open (ptone/scion#11579).
func TestControlChannel_CloseStreamAndMarkDisconnectedAtomic(t *testing.T) {
	t.Run("markDisconnected waits until CloseStream claims handler close", func(t *testing.T) {
		h := &StreamHandler{
			streamID: "s-race",
			closeCh:  make(chan struct{}),
		}
		client := &ControlChannelClient{
			connected: true,
			log:       slog.Default(),
			streams: map[string]*StreamHandler{
				"s-race": h,
			},
		}

		// Hold h.closeMu so CloseStream pauses inside handler.claimClose().
		// If CloseStream released c.streamMu before calling claimClose(),
		// markDisconnected() will see an empty c.streams and return while
		// h.closed is still false.
		h.closeMu.Lock()
		unlocked := false
		unlockCloseMu := func() {
			if !unlocked {
				unlocked = true
				h.closeMu.Unlock()
			}
		}
		defer unlockCloseMu()

		closeStreamStarted := make(chan struct{})
		closeStreamDone := make(chan struct{})
		go func() {
			defer close(closeStreamDone)
			close(closeStreamStarted)
			_ = client.CloseStream("s-race", "done", 0)
		}()

		<-closeStreamStarted
		// Give CloseStream time to acquire streamMu and park on h.closeMu.
		time.Sleep(10 * time.Millisecond)

		markDone := make(chan struct{})
		go func() {
			defer close(markDone)
			client.markDisconnected()
		}()

		select {
		case <-markDone:
			// h.closeMu is still held here, so h.closed is guaranteed false.
			closed := h.closed
			unlockCloseMu()
			<-closeStreamDone
			t.Fatalf("markDisconnected returned before CloseStream claimed handler close (h.closed=%v)", closed)
		case <-time.After(20 * time.Millisecond):
			// Expected: markDisconnected is blocked on streamMu (or closeMu)
			// until handler.claimClose() completes.
		}

		unlockCloseMu()

		select {
		case <-markDone:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for markDisconnected to return")
		}
		select {
		case <-closeStreamDone:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for CloseStream to return")
		}

		if !h.isClosed() {
			t.Fatal("streamHandler was not closed after markDisconnected and CloseStream returned")
		}
		select {
		case <-h.closeCh:
		default:
			t.Fatal("streamHandler.closeCh was not closed after markDisconnected and CloseStream returned")
		}
	})

	t.Run("concurrent CloseStream and markDisconnected always leave handler closed", func(t *testing.T) {
		const iterations = 1000
		for i := 0; i < iterations; i++ {
			h := &StreamHandler{
				streamID: "s-race",
				closeCh:  make(chan struct{}),
			}
			client := &ControlChannelClient{
				connected: true,
				log:       slog.Default(),
				streams: map[string]*StreamHandler{
					"s-race": h,
				},
			}

			start := make(chan struct{})
			closeStreamDone := make(chan struct{})
			go func() {
				defer close(closeStreamDone)
				<-start
				_ = client.CloseStream("s-race", "done", 0)
			}()

			close(start)
			client.markDisconnected()

			if !h.isClosed() {
				<-closeStreamDone
				t.Fatalf("iteration %d: streamHandler was not closed when markDisconnected returned", i)
			}
			select {
			case <-h.closeCh:
			default:
				<-closeStreamDone
				t.Fatalf("iteration %d: streamHandler.closeCh was not closed when markDisconnected returned", i)
			}
			<-closeStreamDone
		}
	})
}
