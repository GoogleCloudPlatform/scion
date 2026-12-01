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
	"log/slog"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/wsprotocol"
)

// TestControlChannel_StreamFramesDroppedAfterReconnect covers ptone/scion#5874:
// stream data and close frames for a stream opened on an old connection must
// not be written to a newer connection after a reconnect.
func TestControlChannel_StreamFramesDroppedAfterReconnect(t *testing.T) {
	t.Run("after disconnect and reconnect", func(t *testing.T) {
		brokerConn1, hubConn1, cleanup1 := newWSPair(t)
		defer cleanup1()
		brokerConn2, hubConn2, cleanup2 := newWSPair(t)
		defer cleanup2()

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		client := &ControlChannelClient{
			config:      ControlChannelConfig{Debug: true},
			conn:        brokerConn1,
			connected:   true,
			handlers:    http.NotFoundHandler(),
			log:         slog.Default(),
			streams:     make(map[string]*StreamHandler),
			dispatchSem: make(chan struct{}, 1),
			cancels:     make(map[string]*requestCancel),
			ctx:         ctx,
			cancel:      cancel,
		}

		// Open a stream on connection 1 and verify data flows to hubConn1.
		openInputTestStream(t, client, "old-stream")
		if err := client.SendStreamData("old-stream", []byte("before-drop")); err != nil {
			t.Fatalf("SendStreamData on conn1: %v", err)
		}
		if err := hubConn1.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
			t.Fatal(err)
		}
		var firstFrame wsprotocol.StreamFrame
		if err := hubConn1.ReadJSON(&firstFrame); err != nil {
			t.Fatalf("read frame on hubConn1: %v", err)
		}
		if firstFrame.StreamID != "old-stream" || string(firstFrame.Data) != "before-drop" {
			t.Fatalf("hubConn1 got %+v, want old-stream/before-drop", firstFrame)
		}

		// Simulate disconnect and reconnect on connection 2.
		client.markDisconnected()
		_ = brokerConn1.Close()

		client.mu.Lock()
		client.conn = brokerConn2
		client.connected = true
		client.mu.Unlock()

		// Open a fresh stream on connection 2.
		openInputTestStream(t, client, "new-stream")

		// Late frames from the old stream's goroutine must be dropped, not
		// written to connection 2.
		if err := client.SendStreamData("old-stream", []byte("stale-data")); err != nil {
			t.Fatalf("SendStreamData(old-stream) after reconnect: %v", err)
		}
		if err := client.CloseStream("old-stream", "stale-close", 0); err != nil {
			t.Fatalf("CloseStream(old-stream) after reconnect: %v", err)
		}

		// Send a sentinel data frame and close frame on the new stream; they
		// must be the very first frames seen on hubConn2.
		if err := client.SendStreamData("new-stream", []byte("fresh-data")); err != nil {
			t.Fatalf("SendStreamData(new-stream): %v", err)
		}
		if err := client.CloseStream("new-stream", "done", 0); err != nil {
			t.Fatalf("CloseStream(new-stream): %v", err)
		}

		if err := hubConn2.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
			t.Fatal(err)
		}
		var gotData wsprotocol.StreamFrame
		if err := hubConn2.ReadJSON(&gotData); err != nil {
			t.Fatalf("read first frame on hubConn2: %v", err)
		}
		if gotData.Type != wsprotocol.TypeStream || gotData.StreamID != "new-stream" || string(gotData.Data) != "fresh-data" {
			t.Fatalf("first frame on hubConn2 = %+v, want stream new-stream/fresh-data (stale old-stream frame leaked)", gotData)
		}
		expectStreamClose(t, hubConn2, "new-stream", 0, "done")
	})

	t.Run("when connection replaced while handler still registered", func(t *testing.T) {
		brokerConn1, _, cleanup1 := newWSPair(t)
		defer cleanup1()
		brokerConn2, hubConn2, cleanup2 := newWSPair(t)
		defer cleanup2()

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		client := &ControlChannelClient{
			config:      ControlChannelConfig{Debug: true},
			conn:        brokerConn1,
			connected:   true,
			handlers:    http.NotFoundHandler(),
			log:         slog.Default(),
			streams:     make(map[string]*StreamHandler),
			dispatchSem: make(chan struct{}, 1),
			cancels:     make(map[string]*requestCancel),
			ctx:         ctx,
			cancel:      cancel,
		}

		// Open stream on conn1.
		openInputTestStream(t, client, "old-stream")

		// Replace c.conn with conn2 without clearing c.streams, verifying the
		// handler's recorded connection itself prevents writes to conn2.
		client.mu.Lock()
		client.conn = brokerConn2
		client.connected = true
		client.mu.Unlock()

		openInputTestStream(t, client, "new-stream")

		if err := client.SendStreamData("old-stream", []byte("stale-data")); err != nil {
			t.Fatalf("SendStreamData(old-stream): %v", err)
		}
		if err := client.CloseStream("old-stream", "stale-close", 0); err != nil {
			t.Fatalf("CloseStream(old-stream): %v", err)
		}

		if err := client.SendStreamData("new-stream", []byte("fresh-data")); err != nil {
			t.Fatalf("SendStreamData(new-stream): %v", err)
		}
		if err := client.CloseStream("new-stream", "done", 0); err != nil {
			t.Fatalf("CloseStream(new-stream): %v", err)
		}

		if err := hubConn2.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
			t.Fatal(err)
		}
		var gotData wsprotocol.StreamFrame
		if err := hubConn2.ReadJSON(&gotData); err != nil {
			t.Fatalf("read first frame on hubConn2: %v", err)
		}
		if gotData.Type != wsprotocol.TypeStream || gotData.StreamID != "new-stream" || string(gotData.Data) != "fresh-data" {
			t.Fatalf("first frame on hubConn2 = %+v, want stream new-stream/fresh-data (stale old-stream frame leaked)", gotData)
		}
		expectStreamClose(t, hubConn2, "new-stream", 0, "done")
	})
}

// TestControlChannel_DisconnectCancelsQueuedAndRunningRequests covers
// ptone/scion#3044: when a control-channel connection drops, both a running
// tunneled request and a request queued waiting for a dispatch slot on that
// connection are cancelled when runMessageLoop tears down.
func TestControlChannel_DisconnectCancelsQueuedAndRunningRequests(t *testing.T) {
	runningStarted := make(chan struct{}, 1)
	var runningSawCancel atomic.Bool
	var queuedRan atomic.Int32
	safetyRelease := make(chan struct{})
	defer close(safetyRelease)

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/running":
			runningStarted <- struct{}{}
			select {
			case <-r.Context().Done():
				runningSawCancel.Store(true)
			case <-safetyRelease:
			}
		case "/queued":
			queuedRan.Add(1)
		}
		w.WriteHeader(http.StatusOK)
	})

	brokerConn, hubConn, cleanup := newWSPair(t)
	defer cleanup()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	client := &ControlChannelClient{
		config: ControlChannelConfig{
			Debug:        true,
			PingInterval: time.Minute,
			PongWait:     time.Minute,
		},
		conn:        brokerConn,
		connected:   true,
		handlers:    handler,
		log:         slog.Default(),
		streams:     make(map[string]*StreamHandler),
		dispatchSem: make(chan struct{}, 1), // single slot: second request queues
		cancels:     make(map[string]*requestCancel),
		ctx:         ctx,
		cancel:      cancel,
	}

	loopDone := make(chan struct{})
	go func() {
		defer close(loopDone)
		client.runMessageLoop()
	}()

	// Send the first request and wait until its handler holds the only slot.
	reqRunning := wsprotocol.RequestEnvelope{
		Type:      wsprotocol.TypeRequest,
		RequestID: "req-running",
		Method:    "POST",
		Path:      "/running",
	}
	if err := hubConn.WriteJSON(reqRunning); err != nil {
		t.Fatalf("write running request: %v", err)
	}
	select {
	case <-runningStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("running request handler did not start")
	}

	// Send the second request; it will be registered on the read loop and
	// queue on dispatchSem behind req-running.
	reqQueued := wsprotocol.RequestEnvelope{
		Type:      wsprotocol.TypeRequest,
		RequestID: "req-queued",
		Method:    "POST",
		Path:      "/queued",
	}
	if err := hubConn.WriteJSON(reqQueued); err != nil {
		t.Fatalf("write queued request: %v", err)
	}

	// Wait until the read loop has registered both requests.
	deadline := time.Now().Add(5 * time.Second)
	for cancelCount(client) < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for 2 tracked cancels, got %d", cancelCount(client))
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Drop the connection from the Hub side without sending any cancel frames.
	_ = hubConn.Close()

	select {
	case <-loopDone:
	case <-time.After(5 * time.Second):
		t.Fatal("runMessageLoop did not exit after connection drop")
	}

	// Both request goroutines must exit promptly without needing safetyRelease.
	waitWG(t, client)

	if !runningSawCancel.Load() {
		t.Error("running request did not observe context cancellation on connection drop")
	}
	if got := queuedRan.Load(); got != 0 {
		t.Errorf("queued request handler ran %d times after connection drop, want 0", got)
	}
	if got := cancelCount(client); got != 0 {
		t.Errorf("tracked cancels after disconnect = %d, want 0", got)
	}
}

// TestControlChannel_DisconnectDoesNotCancelOtherConnectionRequests covers
// ptone/scion#3044: tearing down an old connection must not cancel requests
// tracked on a different (newer) connection.
func TestControlChannel_DisconnectDoesNotCancelOtherConnectionRequests(t *testing.T) {
	brokerConn1, hubConn1, cleanup1 := newWSPair(t)
	defer cleanup1()
	brokerConn2, hubConn2, cleanup2 := newWSPair(t)
	defer cleanup2()

	running1Started := make(chan struct{}, 1)
	running2Started := make(chan struct{}, 1)
	var conn1SawCancel atomic.Bool
	var conn2SawCancel atomic.Bool
	releaseConn2 := make(chan struct{})
	safetyRelease := make(chan struct{})
	defer close(safetyRelease)

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/conn1":
			running1Started <- struct{}{}
			select {
			case <-r.Context().Done():
				conn1SawCancel.Store(true)
			case <-safetyRelease:
			}
		case "/conn2":
			running2Started <- struct{}{}
			select {
			case <-r.Context().Done():
				conn2SawCancel.Store(true)
			case <-releaseConn2:
			}
		}
		w.WriteHeader(http.StatusOK)
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	client := &ControlChannelClient{
		config: ControlChannelConfig{
			Debug:        true,
			PingInterval: time.Minute,
			PongWait:     time.Minute,
		},
		conn:        brokerConn1,
		connected:   true,
		handlers:    handler,
		log:         slog.Default(),
		streams:     make(map[string]*StreamHandler),
		dispatchSem: make(chan struct{}, 2),
		cancels:     make(map[string]*requestCancel),
		ctx:         ctx,
		cancel:      cancel,
	}

	loopDone := make(chan struct{})
	go func() {
		defer close(loopDone)
		client.runMessageLoop()
	}()

	// Dispatch a request on conn1 through the read loop.
	if err := hubConn1.WriteJSON(wsprotocol.RequestEnvelope{
		Type:      wsprotocol.TypeRequest,
		RequestID: "conn1-req",
		Method:    "POST",
		Path:      "/conn1",
	}); err != nil {
		t.Fatalf("write conn1 request: %v", err)
	}
	select {
	case <-running1Started:
	case <-time.After(5 * time.Second):
		t.Fatal("conn1 handler did not start")
	}

	// Dispatch a request belonging to conn2.
	client.wg.Add(1)
	go client.dispatchRequest(brokerConn2, wsprotocol.RequestEnvelope{
		Type:      wsprotocol.TypeRequest,
		RequestID: "conn2-req",
		Method:    "POST",
		Path:      "/conn2",
	})
	select {
	case <-running2Started:
	case <-time.After(5 * time.Second):
		t.Fatal("conn2 handler did not start")
	}

	// Drop conn1.
	_ = hubConn1.Close()
	select {
	case <-loopDone:
	case <-time.After(5 * time.Second):
		t.Fatal("runMessageLoop did not exit after conn1 drop")
	}

	// Wait for conn1's request to observe cancellation.
	deadline := time.Now().Add(5 * time.Second)
	for !conn1SawCancel.Load() {
		if time.Now().After(deadline) {
			t.Fatal("conn1 request was not cancelled when conn1 dropped")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// conn2's request must still be running (not cancelled).
	if conn2SawCancel.Load() {
		t.Error("conn2 request was unexpectedly cancelled when conn1 dropped")
	}
	close(releaseConn2)
	if err := hubConn2.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	var resp wsprotocol.ResponseEnvelope
	if err := hubConn2.ReadJSON(&resp); err != nil {
		t.Fatalf("read conn2 response: %v", err)
	}
	if resp.RequestID != "conn2-req" || resp.StatusCode != http.StatusOK {
		t.Fatalf("conn2 response = %+v, want conn2-req 200", resp)
	}
	waitWG(t, client)
	if conn2SawCancel.Load() {
		t.Error("conn2 request observed cancellation when conn1 dropped")
	}
}
