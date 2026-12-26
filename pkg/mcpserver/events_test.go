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

package mcpserver

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type sseRPCMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *struct {
		Code    int64           `json:"code"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data,omitempty"`
	} `json:"error,omitempty"`
}

func readSSEJSONRPCFrames(body io.Reader, out chan<- sseRPCMessage) {
	defer close(out)
	sc := bufio.NewScanner(body)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	var dataLines []string
	for sc.Scan() {
		line := sc.Text()
		if line == "" {
			if len(dataLines) > 0 {
				var msg sseRPCMessage
				if err := json.Unmarshal([]byte(strings.Join(dataLines, "\n")), &msg); err == nil {
					out <- msg
				}
				dataLines = nil
			}
			continue
		}
		if strings.HasPrefix(line, "data:") {
			dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}
	if len(dataLines) > 0 {
		var msg sseRPCMessage
		if err := json.Unmarshal([]byte(strings.Join(dataLines, "\n")), &msg); err == nil {
			out <- msg
		}
	}
}

func readSSEFrameWithDeadline(t *testing.T, frames <-chan sseRPCMessage, timeout time.Duration, desc string) sseRPCMessage {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case fr, ok := <-frames:
		if !ok {
			t.Fatalf("%s: stream closed before frame arrived", desc)
		}
		return fr
	case <-timer.C:
		t.Fatalf("%s: timed out after %v waiting for frame", desc, timeout)
		return sseRPCMessage{}
	}
}

func readNonHeartbeatSSEFrame(t *testing.T, frames <-chan sseRPCMessage, timeout time.Duration, desc string) sseRPCMessage {
	t.Helper()
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	for {
		select {
		case fr, ok := <-frames:
			if !ok {
				t.Fatalf("%s: stream closed before non-heartbeat frame arrived", desc)
			}
			if fr.Method == "notifications/events/heartbeat" {
				continue
			}
			return fr
		case <-deadline.C:
			t.Fatalf("%s: timed out after %v waiting for non-heartbeat frame", desc, timeout)
			return sseRPCMessage{}
		}
	}
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestEvents_CapabilitiesListPollAndStreamUnit(t *testing.T) {
	var failWatchCount atomic.Int32
	var forceLongPoll atomic.Bool
	var logBuf syncBuffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))

	fakeHub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/auth/me":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "user-ev-1", "email": "ev@example.com"})
		case strings.HasSuffix(r.URL.Path, "/watch"):
			if failWatchCount.Add(-1) >= 0 {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusServiceUnavailable)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": "unavailable", "message": "temporary 503"}})
				return
			}
			if r.URL.Query().Get("cursor") == "bad-cursor" {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": "invalid_cursor", "message": "malformed cursor"}})
				return
			}
			if r.URL.Query().Get("cursor") == "expired-cursor" {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusGone)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": "cursor_expired", "message": "cursor ahead of head"}})
				return
			}

			if strings.Contains(r.Header.Get("Accept"), "text/event-stream") && !forceLongPoll.Load() {
				fl, ok := w.(http.Flusher)
				if !ok {
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				fl.Flush()
				_, _ = fmt.Fprintf(w, "id: cur-head\nevent: active\ndata: {\"cursor\":\"cur-head\",\"truncated\":false}\n\n")
				fl.Flush()
				select {
				case <-r.Context().Done():
				case <-time.After(150 * time.Millisecond):
					_, _ = fmt.Fprintf(w, "id: cur-head\nevent: heartbeat\ndata: {\"cursor\":\"cur-head\"}\n\n")
					fl.Flush()
					<-r.Context().Done()
				}
				return
			}

			// JSON long-poll response.
			w.Header().Set("Content-Type", "application/json")
			timedOut := r.URL.Query().Get("wait") != "0"
			if timedOut {
				select {
				case <-r.Context().Done():
					return
				case <-time.After(100 * time.Millisecond):
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"events":     []any{},
				"nextCursor": "cur-head",
				"hasMore":    false,
				"truncated":  false,
				"timedOut":   timedOut,
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	backend := NewBackend(BackendOptions{
		HubBaseURL: "http://in-process",
		Transport:  &InProcessTransport{Handler: fakeHub},
		Version:    "test-p3",
		ExperimentChecker: func(_ context.Context, _ Credential, name string) (bool, error) {
			return name == experiments.MCPServer, nil
		},
		DisableTransportAuth: true,
	})

	srv, err := New(Options{
		Version:                "test-p3",
		Backend:                backend,
		Logger:                 logger,
		MaxStreamsPerPrincipal: 2,
		StreamWait:             200 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 1. Capabilities advertise io.modelcontextprotocol/events via go-sdk client.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cl := mcp.NewClient(&mcp.Implementation{Name: "ev-client", Version: "1.0"}, nil)
	if err := mcp.AddSendingCustomMethod[*EventsListParams, *EventsListResult](cl, "events/list"); err != nil {
		t.Fatalf("AddSendingCustomMethod(events/list): %v", err)
	}
	if err := mcp.AddSendingCustomMethod[*EventsPollParams, *EventsPollResult](cl, "events/poll"); err != nil {
		t.Fatalf("AddSendingCustomMethod(events/poll): %v", err)
	}
	hc := &http.Client{
		Transport: &staticHeaderTransport{
			base:    &http.Transport{DisableKeepAlives: true},
			headers: map[string]string{"Authorization": "Bearer scion_pat_ev"},
		},
	}
	sess, err := cl.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:   ts.URL + "/mcp",
		HTTPClient: hc,
	}, nil)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer func() { _ = sess.Close() }()

	initRes := sess.InitializeResult()
	if initRes == nil || initRes.Capabilities == nil || initRes.Capabilities.Extensions == nil {
		t.Fatalf("expected Capabilities.Extensions in InitializeResult, got %+v", initRes)
	}
	if _, ok := initRes.Capabilities.Extensions[EventsExtensionID]; !ok {
		t.Fatalf("expected extension %q in capabilities, got %+v", EventsExtensionID, initRes.Capabilities.Extensions)
	}

	// 2. events/list returns conversation.message.created and inbox.message.created.
	listRes, err := mcp.CallCustomMethod[*EventsListParams, *EventsListResult](ctx, sess, "events/list", &EventsListParams{})
	if err != nil {
		t.Fatalf("events/list: %v", err)
	}
	if listRes.ResultType != "complete" || len(listRes.Events) != 2 {
		t.Fatalf("unexpected events/list result: %+v", listRes)
	}
	if listRes.Events[0].Name != EventNameConversationMessageCreated {
		t.Fatalf("event[0] name = %q, want %q", listRes.Events[0].Name, EventNameConversationMessageCreated)
	}
	if !slices.Equal(listRes.Events[0].Delivery, []string{"poll", "push"}) {
		t.Fatalf("event[0] delivery = %v, want [poll push]", listRes.Events[0].Delivery)
	}
	if listRes.Events[1].Name != EventNameInboxMessageCreated {
		t.Fatalf("event[1] name = %q, want %q", listRes.Events[1].Name, EventNameInboxMessageCreated)
	}
	if !slices.Equal(listRes.Events[1].Delivery, []string{"push"}) {
		t.Fatalf("event[1] delivery = %v, want [push]", listRes.Events[1].Delivery)
	}

	// 3. events/poll: 410 resets to head with truncated:true; 400 -> -32602.
	expCur := "expired-cursor"
	pollTrunc, err := mcp.CallCustomMethod[*EventsPollParams, *EventsPollResult](ctx, sess, "events/poll", &EventsPollParams{
		Name:      EventNameConversationMessageCreated,
		Arguments: map[string]any{"conversation_id": "conv-1"},
		Cursor:    &expCur,
	})
	if err != nil {
		t.Fatalf("events/poll (expired cursor): %v", err)
	}
	if !pollTrunc.Truncated || pollTrunc.Cursor == nil || *pollTrunc.Cursor != "cur-head" {
		t.Fatalf("expected truncated=true and cursor=cur-head, got %+v", pollTrunc)
	}

	badCur := "bad-cursor"
	_, badErr := mcp.CallCustomMethod[*EventsPollParams, *EventsPollResult](ctx, sess, "events/poll", &EventsPollParams{
		Name:      EventNameConversationMessageCreated,
		Arguments: map[string]any{"conversation_id": "conv-1"},
		Cursor:    &badCur,
	})
	var rpcErr *jsonrpc.Error
	if badErr == nil || !errors.As(badErr, &rpcErr) || rpcErr.Code != jsonrpc.CodeInvalidParams {
		t.Fatalf("expected JSON-RPC -32602 for bad cursor, got: %v (rpcErr=%+v)", badErr, rpcErr)
	}

	// 4. events/stream: SEP-2243 Mcp-Name mismatch -> HTTP 400 + -32020.
	mismatchReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":10,"method":"events/stream","params":{"name":"conversation.message.created","arguments":{"conversation_id":"conv-1"}}}`))
	mismatchReq.Header.Set("Authorization", "Bearer scion_pat_ev")
	mismatchReq.Header.Set("Content-Type", "application/json")
	mismatchReq.Header.Set("Mcp-Name", "wrong.event")
	mismatchResp, err := http.DefaultClient.Do(mismatchReq)
	if err != nil {
		t.Fatalf("mismatch request: %v", err)
	}
	mismatchBody, _ := io.ReadAll(mismatchResp.Body)
	_ = mismatchResp.Body.Close()
	if mismatchResp.StatusCode != http.StatusBadRequest || !strings.Contains(string(mismatchBody), "-32020") {
		t.Fatalf("expected 400/-32020 on Mcp-Name mismatch, got %d: %s", mismatchResp.StatusCode, string(mismatchBody))
	}

	waitLimiterCount := func(want int) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for {
			got := srv.streams.Active("user-ev-1")
			if got == want {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for streamLimiter count = %d, still %d", want, got)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}

	// 5. events/stream long-poll fallback when Hub answers JSON instead of SSE.
	forceLongPoll.Store(true)
	lpCtx, lpCancel := context.WithTimeout(ctx, 5*time.Second)
	lpReq, _ := http.NewRequestWithContext(lpCtx, http.MethodPost, ts.URL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":11,"method":"events/stream","params":{"name":"conversation.message.created","arguments":{"conversation_id":"conv-1"}}}`))
	lpReq.Header.Set("Authorization", "Bearer scion_pat_ev")
	lpReq.Header.Set("Content-Type", "application/json")
	lpResp, err := http.DefaultClient.Do(lpReq)
	if err != nil {
		t.Fatalf("long-poll fallback stream: %v", err)
	}
	lpFrames := make(chan sseRPCMessage, 8)
	go readSSEJSONRPCFrames(lpResp.Body, lpFrames)

	gotActive := readSSEFrameWithDeadline(t, lpFrames, 3*time.Second, "long-poll fallback active")
	if gotActive.Method != "notifications/events/active" {
		t.Fatalf("long-poll fallback first frame = %q, want active", gotActive.Method)
	}
	gotHB := readSSEFrameWithDeadline(t, lpFrames, 3*time.Second, "long-poll fallback heartbeat")
	if gotHB.Method != "notifications/events/heartbeat" {
		t.Fatalf("long-poll fallback second frame = %q, want heartbeat", gotHB.Method)
	}
	lpCancel()
	_ = lpResp.Body.Close()
	// Wait for step 5's server-side stream handler to exit before mutating shared
	// fakeHub state for step 6; otherwise its next long-poll request can steal
	// failWatchCount's 503.
	waitLimiterCount(0)
	forceLongPoll.Store(false)

	// 6. Transient Hub 503 emits notifications/events/error and recovers without closing the stream.
	failWatchCount.Store(1)
	trCtx, trCancel := context.WithTimeout(ctx, 5*time.Second)
	trReq, _ := http.NewRequestWithContext(trCtx, http.MethodPost, ts.URL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":12,"method":"events/stream","params":{"name":"conversation.message.created","arguments":{"conversation_id":"conv-1"}}}`))
	trReq.Header.Set("Authorization", "Bearer scion_pat_ev")
	trReq.Header.Set("Content-Type", "application/json")
	trResp, err := http.DefaultClient.Do(trReq)
	if err != nil {
		t.Fatalf("transient error stream: %v", err)
	}
	trFrames := make(chan sseRPCMessage, 8)
	go readSSEJSONRPCFrames(trResp.Body, trFrames)

	trActiveFrame := readSSEFrameWithDeadline(t, trFrames, 3*time.Second, "transient stream active")
	if trActiveFrame.Method != "notifications/events/active" {
		t.Fatalf("transient first frame = %q, want notifications/events/active", trActiveFrame.Method)
	}
	trErrFrame := readNonHeartbeatSSEFrame(t, trFrames, 3*time.Second, "transient stream error")
	if trErrFrame.Method != "notifications/events/error" {
		t.Fatalf("transient error frame = %q, want notifications/events/error", trErrFrame.Method)
	}
	trCancel()
	_ = trResp.Body.Close()

	// 7. Stream cap (MaxStreamsPerPrincipal = 2): 3rd concurrent stream returns -32025.
	// Wait for cancelled streams from steps 5-6 to finish releasing their limiter slots
	// on the server side before opening the 2 cap-filling streams.
	waitLimiterCount(0)

	capCtx, capCancel := context.WithTimeout(ctx, 5*time.Second)
	defer capCancel()
	var openResps []*http.Response
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		req, _ := http.NewRequestWithContext(capCtx, http.MethodPost, ts.URL+"/mcp", strings.NewReader(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"events/stream","params":{"name":"conversation.message.created","arguments":{"conversation_id":"conv-1"}}}`, 20+i)))
		req.Header.Set("Authorization", "Bearer scion_pat_ev")
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("open stream %d: %v", i, err)
		}
		if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
			b, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			t.Fatalf("open stream %d: Content-Type = %q, want text/event-stream (body=%s)", i, ct, string(b))
		}
		openResps = append(openResps, resp)
		ch := make(chan sseRPCMessage, 4)
		wg.Add(1)
		go func(r io.Reader) {
			defer wg.Done()
			readSSEJSONRPCFrames(r, ch)
		}(resp.Body)
		fr, ok := <-ch // wait for active so stream is held
		if !ok || fr.Method != "notifications/events/active" {
			t.Fatalf("open stream %d: expected notifications/events/active, got ok=%v frame=%+v", i, ok, fr)
		}
	}
	waitLimiterCount(2)

	thirdReq, _ := http.NewRequestWithContext(capCtx, http.MethodPost, ts.URL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":22,"method":"events/stream","params":{"name":"conversation.message.created","arguments":{"conversation_id":"conv-1"}}}`))
	thirdReq.Header.Set("Authorization", "Bearer scion_pat_ev")
	thirdReq.Header.Set("Content-Type", "application/json")
	thirdResp, err := http.DefaultClient.Do(thirdReq)
	if err != nil {
		t.Fatalf("third stream: %v", err)
	}
	thirdBody, _ := io.ReadAll(thirdResp.Body)
	_ = thirdResp.Body.Close()
	if !strings.Contains(string(thirdBody), "-32025") {
		t.Fatalf("expected -32025 ResourceExhausted on 3rd stream, got: %s", string(thirdBody))
	}

	capCancel()
	for _, r := range openResps {
		_ = r.Body.Close()
	}
	wg.Wait()
	waitLimiterCount(0)

	// Verify audit logs were written for events/list, events/poll, and events/stream.
	logs := logBuf.String()
	for _, m := range []string{`"method":"events/list"`, `"method":"events/poll"`, `"method":"events/stream"`} {
		if !strings.Contains(logs, m) {
			t.Errorf("audit log missing %s", m)
		}
	}
}

func TestEventsStream_MaxAgeMsTruncatedActiveOnSSE(t *testing.T) {
	now := time.Now().UTC()
	oldTime := now.Add(-10 * time.Minute)
	freshTime := now.Add(-5 * time.Second)

	fakeHub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/auth/me":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "user-age", "email": "age@example.com"})
		case strings.HasSuffix(r.URL.Path, "/watch"):
			fl := w.(http.Flusher)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			fl.Flush()
			_, _ = fmt.Fprintf(w, "id: cur-0\nevent: active\ndata: {\"cursor\":\"cur-0\",\"truncated\":false}\n\n")
			fl.Flush()
			for i, ts := range []time.Time{oldTime, oldTime.Add(time.Second)} {
				evJSON, _ := json.Marshal(map[string]any{
					"eventId":    fmt.Sprintf("msg:old-%d", i),
					"type":       EventNameConversationMessageCreated,
					"occurredAt": ts,
					"cursor":     fmt.Sprintf("cur-old-%d", i),
					"data":       map[string]any{"id": fmt.Sprintf("old-%d", i), "conversationId": "conv-age", "sender": "agent:a", "msg": "old", "createdAt": ts},
				})
				_, _ = fmt.Fprintf(w, "id: cur-old-%d\nevent: message\ndata: %s\n\n", i, evJSON)
				fl.Flush()
			}
			freshJSON, _ := json.Marshal(map[string]any{
				"eventId":    "msg:fresh-1",
				"type":       EventNameConversationMessageCreated,
				"occurredAt": freshTime,
				"cursor":     "cur-fresh-1",
				"data":       map[string]any{"id": "fresh-1", "conversationId": "conv-age", "sender": "agent:a", "msg": "fresh", "createdAt": freshTime},
			})
			_, _ = fmt.Fprintf(w, "id: cur-fresh-1\nevent: message\ndata: %s\n\n", freshJSON)
			fl.Flush()
			<-r.Context().Done()
		}
	})

	backend := NewBackend(BackendOptions{
		HubBaseURL:           "http://in-process",
		Transport:            &InProcessTransport{Handler: fakeHub},
		ExperimentChecker:    func(context.Context, Credential, string) (bool, error) { return true, nil },
		DisableTransportAuth: true,
	})
	srv, err := New(Options{Backend: backend, StreamWait: time.Second})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/mcp", strings.NewReader(
		`{"jsonrpc":"2.0","id":1,"method":"events/stream","params":{"name":"conversation.message.created","arguments":{"conversation_id":"conv-age"},"cursor":"cur-0","maxAgeMs":60000}}`,
	))
	req.Header.Set("Authorization", "Bearer scion_pat_age")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	frames := make(chan sseRPCMessage, 16)
	go readSSEJSONRPCFrames(resp.Body, frames)

	var sawTruncatedActiveBeforeEvent bool
	for {
		select {
		case fr := <-frames:
			switch fr.Method {
			case "notifications/events/active":
				var p struct {
					Truncated bool `json:"truncated"`
				}
				_ = json.Unmarshal(fr.Params, &p)
				if p.Truncated {
					sawTruncatedActiveBeforeEvent = true
				}
			case "notifications/events/event":
				var occ EventOccurrence
				_ = json.Unmarshal(fr.Params, &occ)
				if occ.Data.Text != "fresh" {
					t.Fatalf("expected only fresh message, got %q", occ.Data.Text)
				}
				if !sawTruncatedActiveBeforeEvent {
					t.Fatal("expected notifications/events/active with truncated:true before fresh event")
				}
				cancel()
				return
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for fresh event")
		}
	}
}

func TestEventsStream_MidStreamGapAndErrorCodes(t *testing.T) {
	t.Run("mid-stream 410 sends active truncated without error", func(t *testing.T) {
		var calls atomic.Int32
		fakeHub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/v1/auth/me" {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"id": "u-gap", "email": "gap@example.com"})
				return
			}
			n := calls.Add(1)
			switch n {
			case 1:
				fl := w.(http.Flusher)
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				fl.Flush()
				_, _ = fmt.Fprintf(w, "id: cur-1\nevent: active\ndata: {\"cursor\":\"cur-1\",\"truncated\":false}\n\n")
				fl.Flush()
				// Close stream cleanly to trigger reconnect.
			case 2:
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusGone)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": "cursor_expired", "message": "ahead"}})
			default:
				fl := w.(http.Flusher)
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				fl.Flush()
				_, _ = fmt.Fprintf(w, "id: cur-head\nevent: active\ndata: {\"cursor\":\"cur-head\",\"truncated\":false}\n\n")
				fl.Flush()
				<-r.Context().Done()
			}
		})

		backend := NewBackend(BackendOptions{
			HubBaseURL:           "http://in-process",
			Transport:            &InProcessTransport{Handler: fakeHub},
			ExperimentChecker:    func(context.Context, Credential, string) (bool, error) { return true, nil },
			DisableTransportAuth: true,
		})
		srv, err := New(Options{Backend: backend, StreamWait: time.Second})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		ts := httptest.NewServer(srv.Handler())
		defer ts.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/mcp", strings.NewReader(
			`{"jsonrpc":"2.0","id":1,"method":"events/stream","params":{"name":"conversation.message.created","arguments":{"conversation_id":"conv-gap"}}}`,
		))
		req.Header.Set("Authorization", "Bearer scion_pat_gap")
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("Do: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()

		frames := make(chan sseRPCMessage, 16)
		go readSSEJSONRPCFrames(resp.Body, frames)

		// First active (initial connect).
		f1 := readSSEFrameWithDeadline(t, frames, 3*time.Second, "mid-stream 410 initial active")
		if f1.Method != "notifications/events/active" {
			t.Fatalf("first frame = %q, want active", f1.Method)
		}
		// Second non-heartbeat frame after mid-stream 410 must be active{truncated:true}, never error.
		f2 := readNonHeartbeatSSEFrame(t, frames, 3*time.Second, "mid-stream 410 truncated active")
		if f2.Method != "notifications/events/active" {
			t.Fatalf("mid-stream 410 frame = %q, want notifications/events/active (no error frame)", f2.Method)
		}
		var p struct {
			Cursor    string `json:"cursor"`
			Truncated bool   `json:"truncated"`
		}
		_ = json.Unmarshal(f2.Params, &p)
		if !p.Truncated || p.Cursor != "cur-head" {
			t.Fatalf("mid-stream 410 active = %+v, want truncated=true cursor=cur-head", p)
		}
		cancel()
	})

	for _, tc := range []struct {
		name     string
		status   int
		hubCode  string
		wantCode int64
		wantKind string
	}{
		{"mid-stream 400 -> -32602", http.StatusBadRequest, "invalid_cursor", jsonrpc.CodeInvalidParams, ""},
		{"mid-stream 404 -> -32023 kind=conversation", http.StatusNotFound, "not_found", codeNotFound, "conversation"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			fakeHub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/auth/me" {
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(map[string]any{"id": "u-err", "email": "err@example.com"})
					return
				}
				if calls.Add(1) == 1 {
					fl := w.(http.Flusher)
					w.Header().Set("Content-Type", "text/event-stream")
					w.WriteHeader(http.StatusOK)
					fl.Flush()
					_, _ = fmt.Fprintf(w, "id: cur-1\nevent: active\ndata: {\"cursor\":\"cur-1\",\"truncated\":false}\n\n")
					fl.Flush()
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": tc.hubCode, "message": "hub err"}})
			})

			backend := NewBackend(BackendOptions{
				HubBaseURL:           "http://in-process",
				Transport:            &InProcessTransport{Handler: fakeHub},
				ExperimentChecker:    func(context.Context, Credential, string) (bool, error) { return true, nil },
				DisableTransportAuth: true,
			})
			srv, err := New(Options{Backend: backend, StreamWait: time.Second})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			ts := httptest.NewServer(srv.Handler())
			defer ts.Close()

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			req, _ := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/mcp", strings.NewReader(
				`{"jsonrpc":"2.0","id":1,"method":"events/stream","params":{"name":"conversation.message.created","arguments":{"conversation_id":"conv-err"}}}`,
			))
			req.Header.Set("Authorization", "Bearer scion_pat_err")
			req.Header.Set("Content-Type", "application/json")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("Do: %v", err)
			}
			defer func() { _ = resp.Body.Close() }()

			frames := make(chan sseRPCMessage, 8)
			go readSSEJSONRPCFrames(resp.Body, frames)
			_ = readSSEFrameWithDeadline(t, frames, 3*time.Second, tc.name+" active")
			term := readNonHeartbeatSSEFrame(t, frames, 3*time.Second, tc.name+" terminated")
			if term.Method != "notifications/events/terminated" {
				t.Fatalf("expected terminated, got %q", term.Method)
			}
			var payload struct {
				Error struct {
					Code int64          `json:"code"`
					Data map[string]any `json:"data"`
				} `json:"error"`
			}
			_ = json.Unmarshal(term.Params, &payload)
			if payload.Error.Code != tc.wantCode {
				t.Fatalf("terminated error.code = %d, want %d (params=%s)", payload.Error.Code, tc.wantCode, string(term.Params))
			}
			if tc.wantKind != "" && payload.Error.Data["kind"] != tc.wantKind {
				t.Fatalf("terminated error.data.kind = %v, want %q", payload.Error.Data["kind"], tc.wantKind)
			}
		})
	}
}

func TestEventsStream_FrontDoorRefusals(t *testing.T) {
	var expOn atomic.Bool
	expOn.Store(true)

	fakeHub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "u-ref", "email": "ref@example.com"})
	})
	backend := NewBackend(BackendOptions{
		HubBaseURL:           "http://in-process",
		Transport:            &InProcessTransport{Handler: fakeHub},
		ExperimentChecker:    func(context.Context, Credential, string) (bool, error) { return expOn.Load(), nil },
		DisableTransportAuth: true,
	})
	srv, err := New(Options{
		Backend:        backend,
		AllowedOrigins: []string{"https://allowed.example.com"},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	streamBody := `{"jsonrpc":"2.0","id":1,"method":"events/stream","params":{"name":"conversation.message.created","arguments":{"conversation_id":"conv-1"}}}`
	agentJWT := makeFakeJWT(t, map[string]any{
		"iss":        "scion-hub",
		"aud":        []string{"scion-hub-api"},
		"sub":        "agent-1",
		"project_id": "proj-1",
		"scopes":     []string{"agent:status:update"},
	})

	cases := []struct {
		name       string
		setup      func()
		headers    map[string]string
		wantStatus int
	}{
		{
			name:       "disallowed origin -> 403",
			setup:      func() { expOn.Store(true) },
			headers:    map[string]string{"Authorization": "Bearer scion_pat_ok", "Origin": "https://evil.example.com"},
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "experiment off -> 404",
			setup:      func() { expOn.Store(false) },
			headers:    map[string]string{"Authorization": "Bearer scion_pat_ok"},
			wantStatus: http.StatusNotFound,
		},
		{
			name:       "agent JWT -> 401",
			setup:      func() { expOn.Store(true) },
			headers:    map[string]string{"Authorization": "Bearer " + agentJWT},
			wantStatus: http.StatusUnauthorized,
		},
		{
			name:       "shutdown -> 503",
			setup:      func() { expOn.Store(true); srv.BeginShutdown() },
			headers:    map[string]string{"Authorization": "Bearer scion_pat_ok"},
			wantStatus: http.StatusServiceUnavailable,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.setup()
			req, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(streamBody))
			req.Header.Set("Content-Type", "application/json")
			for k, v := range tc.headers {
				req.Header.Set(k, v)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("Do: %v", err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("got status %d, want %d", resp.StatusCode, tc.wantStatus)
			}
		})
	}
}

func TestEventsStream_InvalidJSONRPCRequest(t *testing.T) {
	fakeHub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "u-inv", "email": "inv@example.com"})
	})
	backend := NewBackend(BackendOptions{
		HubBaseURL:           "http://in-process",
		Transport:            &InProcessTransport{Handler: fakeHub},
		ExperimentChecker:    func(context.Context, Credential, string) (bool, error) { return true, nil },
		DisableTransportAuth: true,
	})
	srv, err := New(Options{Backend: backend})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	for _, tc := range []struct {
		name string
		body string
	}{
		{"missing id", `{"jsonrpc":"2.0","method":"events/stream","params":{"name":"conversation.message.created","arguments":{"conversation_id":"conv-1"}}}`},
		{"null id", `{"jsonrpc":"2.0","id":null,"method":"events/stream","params":{"name":"conversation.message.created","arguments":{"conversation_id":"conv-1"}}}`},
		{"wrong jsonrpc version", `{"jsonrpc":"1.0","id":1,"method":"events/stream","params":{"name":"conversation.message.created","arguments":{"conversation_id":"conv-1"}}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			req, _ := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/mcp", strings.NewReader(tc.body))
			req.Header.Set("Authorization", "Bearer scion_pat_inv")
			req.Header.Set("Content-Type", "application/json")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("Do: %v", err)
			}
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if !strings.Contains(string(body), "-32600") {
				t.Fatalf("expected -32600 InvalidRequest, got: %s", string(body))
			}
		})
	}
}

func TestEventsStream_StreamWaitClampedTo55s(t *testing.T) {
	fakeHub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/auth/me" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "u-clamp", "email": "clamp@example.com"})
			return
		}
		fl := w.(http.Flusher)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fl.Flush()
		_, _ = fmt.Fprintf(w, "id: cur-1\nevent: active\ndata: {\"cursor\":\"cur-1\",\"truncated\":false}\n\n")
		fl.Flush()
		<-r.Context().Done()
	})
	backend := NewBackend(BackendOptions{
		HubBaseURL:           "http://in-process",
		Transport:            &InProcessTransport{Handler: fakeHub},
		ExperimentChecker:    func(context.Context, Credential, string) (bool, error) { return true, nil },
		DisableTransportAuth: true,
	})
	// StreamWait > MaxStreamWait (55s) is rejected by New (P2 validation).
	if _, err := New(Options{Backend: backend, StreamWait: 90 * time.Second}); err == nil {
		t.Fatal("expected New to reject StreamWait > 55s")
	}

	// Client heartbeatMs suggestion above StreamWait is clamped to MaxStreamWait (55000ms).
	srv, err := New(Options{Backend: backend, StreamWait: MaxStreamWait})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/mcp", strings.NewReader(
		`{"jsonrpc":"2.0","id":1,"method":"events/stream","params":{"name":"conversation.message.created","arguments":{"conversation_id":"conv-1"},"heartbeatMs":90000}}`,
	))
	req.Header.Set("Authorization", "Bearer scion_pat_clamp")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	frames := make(chan sseRPCMessage, 4)
	go readSSEJSONRPCFrames(resp.Body, frames)
	act := <-frames
	var p struct {
		HeartbeatMs int64 `json:"heartbeatMs"`
	}
	_ = json.Unmarshal(act.Params, &p)
	if p.HeartbeatMs != MaxStreamWait.Milliseconds() {
		t.Fatalf("active.heartbeatMs = %d, want clamped %d", p.HeartbeatMs, MaxStreamWait.Milliseconds())
	}
	cancel()
}

func TestEventsStream_SharedStreamLimiterWithAcquireStream(t *testing.T) {
	fakeHub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/auth/me" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "u-shared", "email": "shared@example.com"})
			return
		}
		fl := w.(http.Flusher)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fl.Flush()
		_, _ = fmt.Fprintf(w, "id: cur-1\nevent: active\ndata: {\"cursor\":\"cur-1\",\"truncated\":false}\n\n")
		fl.Flush()
		<-r.Context().Done()
	})
	backend := NewBackend(BackendOptions{
		HubBaseURL:           "http://in-process",
		Transport:            &InProcessTransport{Handler: fakeHub},
		ExperimentChecker:    func(context.Context, Credential, string) (bool, error) { return true, nil },
		DisableTransportAuth: true,
	})
	srv, err := New(Options{Backend: backend, MaxStreamsPerPrincipal: 2, StreamWait: time.Second})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// Reserve 1 slot via Server.AcquireStream (as wait_for_messages does).
	relWait, err := srv.AcquireStream("u-shared")
	if err != nil {
		t.Fatalf("AcquireStream: %v", err)
	}
	defer relWait()

	// Open 1 events/stream (takes slot 2 of 2).
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req1, _ := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/mcp", strings.NewReader(
		`{"jsonrpc":"2.0","id":1,"method":"events/stream","params":{"name":"conversation.message.created","arguments":{"conversation_id":"conv-1"}}}`,
	))
	req1.Header.Set("Authorization", "Bearer scion_pat_shared")
	req1.Header.Set("Content-Type", "application/json")
	resp1, err := http.DefaultClient.Do(req1)
	if err != nil {
		t.Fatalf("stream 1: %v", err)
	}
	ch1 := make(chan sseRPCMessage, 4)
	go readSSEJSONRPCFrames(resp1.Body, ch1)
	fr1, ok := <-ch1
	if !ok || fr1.Method != "notifications/events/active" {
		t.Fatalf("stream 1 expected active, got ok=%v fr=%+v", ok, fr1)
	}

	// Next events/stream must fail with -32025 because both slots are occupied.
	req2, _ := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/mcp", strings.NewReader(
		`{"jsonrpc":"2.0","id":2,"method":"events/stream","params":{"name":"conversation.message.created","arguments":{"conversation_id":"conv-1"}}}`,
	))
	req2.Header.Set("Authorization", "Bearer scion_pat_shared")
	req2.Header.Set("Content-Type", "application/json")
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatalf("stream 2: %v", err)
	}
	b2, _ := io.ReadAll(resp2.Body)
	_ = resp2.Body.Close()
	if !strings.Contains(string(b2), "-32025") {
		t.Fatalf("expected -32025 on shared cap exhaustion, got: %s", string(b2))
	}

	// Also AcquireStream (wait_for_messages) must fail with -32025 while events/stream holds slot 2.
	if _, err := srv.AcquireStream("u-shared"); err == nil {
		t.Fatal("expected AcquireStream to fail while cap is full")
	}

	cancel()
	_ = resp1.Body.Close()
}

func TestEventsStream_MaxAgeMsTruncatedPreservedAcrossUpstreamClose(t *testing.T) {
	now := time.Now().UTC()
	oldTime := now.Add(-10 * time.Minute)
	freshTime := now.Add(-5 * time.Second)
	var calls atomic.Int32

	fakeHub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/auth/me" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "u-resid", "email": "resid@example.com"})
			return
		}
		fl := w.(http.Flusher)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fl.Flush()
		if calls.Add(1) == 1 {
			// Stream #1 sends active + old event dropped by maxAgeMs, then closes before any fresh event.
			_, _ = fmt.Fprintf(w, "id: cur-0\nevent: active\ndata: {\"cursor\":\"cur-0\",\"truncated\":false}\n\n")
			fl.Flush()
			oldJSON, _ := json.Marshal(map[string]any{
				"eventId":    "msg:old-1",
				"type":       EventNameConversationMessageCreated,
				"occurredAt": oldTime,
				"cursor":     "cur-old-1",
				"data":       map[string]any{"id": "old-1", "conversationId": "conv-resid", "sender": "agent:a", "msg": "old", "createdAt": oldTime},
			})
			_, _ = fmt.Fprintf(w, "id: cur-old-1\nevent: message\ndata: %s\n\n", oldJSON)
			fl.Flush()
			return
		}
		// Stream #2 reconnects and sends active{truncated:false} + fresh event.
		_, _ = fmt.Fprintf(w, "id: cur-old-1\nevent: active\ndata: {\"cursor\":\"cur-old-1\",\"truncated\":false}\n\n")
		fl.Flush()
		freshJSON, _ := json.Marshal(map[string]any{
			"eventId":    "msg:fresh-1",
			"type":       EventNameConversationMessageCreated,
			"occurredAt": freshTime,
			"cursor":     "cur-fresh-1",
			"data":       map[string]any{"id": "fresh-1", "conversationId": "conv-resid", "sender": "agent:a", "msg": "fresh", "createdAt": freshTime},
		})
		_, _ = fmt.Fprintf(w, "id: cur-fresh-1\nevent: message\ndata: %s\n\n", freshJSON)
		fl.Flush()
		<-r.Context().Done()
	})

	backend := NewBackend(BackendOptions{
		HubBaseURL:           "http://in-process",
		Transport:            &InProcessTransport{Handler: fakeHub},
		ExperimentChecker:    func(context.Context, Credential, string) (bool, error) { return true, nil },
		DisableTransportAuth: true,
	})
	srv, err := New(Options{Backend: backend, StreamWait: time.Second})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/mcp", strings.NewReader(
		`{"jsonrpc":"2.0","id":1,"method":"events/stream","params":{"name":"conversation.message.created","arguments":{"conversation_id":"conv-resid"},"cursor":"cur-0","maxAgeMs":60000}}`,
	))
	req.Header.Set("Authorization", "Bearer scion_pat_resid")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	frames := make(chan sseRPCMessage, 16)
	go readSSEJSONRPCFrames(resp.Body, frames)

	var sawTruncatedActive bool
	for {
		select {
		case fr := <-frames:
			switch fr.Method {
			case "notifications/events/active":
				var p struct {
					Truncated bool `json:"truncated"`
				}
				_ = json.Unmarshal(fr.Params, &p)
				if p.Truncated {
					sawTruncatedActive = true
				}
			case "notifications/events/event":
				var occ EventOccurrence
				_ = json.Unmarshal(fr.Params, &occ)
				if occ.Data.Text != "fresh" {
					t.Fatalf("expected fresh event, got %q", occ.Data.Text)
				}
				if !sawTruncatedActive {
					t.Fatal("expected active{truncated:true} preserved across upstream close before fresh event")
				}
				cancel()
				return
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for fresh event after reconnect")
		}
	}
}

func TestValidatePathSegment_RejectsSeparators(t *testing.T) {
	for _, bad := range []string{"", ".", "..", "a/b", "a\\b", "/", "\\", "../secret", "conv\\1"} {
		if err := validatePathSegment("conversation_id", bad); err == nil {
			t.Errorf("validatePathSegment(%q) = nil, want error", bad)
		}
	}
	for _, good := range []string{"conv-123", "550e8400-e29b-41d4-a716-446655440000", "proj.v1"} {
		if err := validatePathSegment("conversation_id", good); err != nil {
			t.Errorf("validatePathSegment(%q) = %v, want nil", good, err)
		}
	}
}

func TestEventsStream_ForwardsXFFThroughFrontDoor(t *testing.T) {
	var mu sync.Mutex
	var gotXFF string

	fakeHub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/auth/me" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "u-xff", "email": "xff@example.com"})
			return
		}
		mu.Lock()
		gotXFF = r.Header.Get("X-Forwarded-For")
		mu.Unlock()
		fl := w.(http.Flusher)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fl.Flush()
		_, _ = fmt.Fprintf(w, "id: cur-1\nevent: active\ndata: {\"cursor\":\"cur-1\",\"truncated\":false}\n\n")
		fl.Flush()
		<-r.Context().Done()
	})
	backend := NewBackend(BackendOptions{
		HubBaseURL:           "http://in-process",
		Transport:            &InProcessTransport{Handler: fakeHub},
		ExperimentChecker:    func(context.Context, Credential, string) (bool, error) { return true, nil },
		DisableTransportAuth: true,
	})
	srv, err := New(Options{Backend: backend, StreamWait: time.Second})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/mcp", strings.NewReader(
		`{"jsonrpc":"2.0","id":1,"method":"events/stream","params":{"name":"conversation.message.created","arguments":{"conversation_id":"conv-xff"}}}`,
	))
	req.Header.Set("Authorization", "Bearer scion_pat_xff")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Forwarded-For", "203.0.113.42")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	frames := make(chan sseRPCMessage, 4)
	go readSSEJSONRPCFrames(resp.Body, frames)
	<-frames // active
	cancel()
	_ = resp.Body.Close()

	mu.Lock()
	xff := gotXFF
	mu.Unlock()
	if xff != "203.0.113.42" {
		t.Fatalf("Hub X-Forwarded-For = %q, want %q", xff, "203.0.113.42")
	}
}

func TestEventsStream_ExperimentDisabledTerminatesStream(t *testing.T) {
	for _, tc := range []struct {
		name    string
		sseMode bool
	}{
		{name: "sse_mode", sseMode: true},
		{name: "long_poll_fallback", sseMode: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var enabled atomic.Bool
			enabled.Store(true)
			var streamOpened atomic.Bool
			flagTurnedOff := make(chan struct{})

			fakeHub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/auth/me" {
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(map[string]any{"id": "u-exp", "email": "exp@example.com"})
					return
				}
				if tc.sseMode {
					if !enabled.Load() {
						// Embedded Hub behavior: when hub.mcp_server is off, /watch falls back to JSON.
						w.Header().Set("Content-Type", "application/json")
						_ = json.NewEncoder(w).Encode(map[string]any{"events": []any{}, "nextCursor": "cur-1", "timedOut": true})
						return
					}
					fl := w.(http.Flusher)
					w.Header().Set("Content-Type", "text/event-stream")
					w.WriteHeader(http.StatusOK)
					fl.Flush()
					_, _ = fmt.Fprintf(w, "id: cur-1\nevent: active\ndata: {\"cursor\":\"cur-1\",\"truncated\":false}\n\n")
					fl.Flush()
					streamOpened.Store(true)
					select {
					case <-flagTurnedOff:
					case <-r.Context().Done():
						return
					}
					// Emit a heartbeat after the flag is turned off; MCP must re-check and terminate without forwarding it or subsequent events.
					_, _ = fmt.Fprintf(w, "id: cur-1\nevent: heartbeat\ndata: {\"cursor\":\"cur-1\"}\n\n")
					fl.Flush()
					_, _ = fmt.Fprintf(w, "id: cur-2\nevent: message\ndata: {\"eventId\":\"msg:m-after\",\"type\":\"conversation.message.created\",\"cursor\":\"cur-2\",\"data\":{\"id\":\"m-after\",\"msg\":\"must-not-deliver\"}}\n\n")
					fl.Flush()
					<-r.Context().Done()
					return
				}

				// Long-poll fallback mode: always return JSON.
				w.Header().Set("Content-Type", "application/json")
				if strings.Contains(r.Header.Get("Accept"), "text/event-stream") || r.URL.Query().Get("wait") == "0" {
					_ = json.NewEncoder(w).Encode(map[string]any{"events": []any{}, "nextCursor": "cur-1", "timedOut": false})
					return
				}
				select {
				case <-flagTurnedOff:
				case <-r.Context().Done():
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"events": []map[string]any{
						{"eventId": "msg:m-after", "type": "conversation.message.created", "cursor": "cur-2", "data": map[string]any{"id": "m-after", "msg": "must-not-deliver"}},
					},
					"nextCursor": "cur-2",
					"timedOut":   false,
				})
			})

			backend := NewBackend(BackendOptions{
				HubBaseURL: "http://in-process",
				Transport:  &InProcessTransport{Handler: fakeHub},
				ExperimentChecker: func(_ context.Context, _ Credential, _ string) (bool, error) {
					return enabled.Load(), nil
				},
				DisableTransportAuth: true,
			})
			srv, err := New(Options{Backend: backend, StreamWait: 200 * time.Millisecond})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			ts := httptest.NewServer(srv.Handler())
			defer ts.Close()

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			req, _ := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/mcp", strings.NewReader(
				`{"jsonrpc":"2.0","id":7,"method":"events/stream","params":{"name":"conversation.message.created","arguments":{"conversation_id":"conv-exp"}}}`,
			))
			req.Header.Set("Authorization", "Bearer scion_pat_exp")
			req.Header.Set("Content-Type", "application/json")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("Do: %v", err)
			}
			defer func() { _ = resp.Body.Close() }()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status = %d, want 200", resp.StatusCode)
			}

			frames := make(chan sseRPCMessage, 16)
			go readSSEJSONRPCFrames(resp.Body, frames)

			// First frame must be active.
			select {
			case fr, ok := <-frames:
				if !ok || fr.Method != "notifications/events/active" {
					t.Fatalf("first frame = (%v, %+v), want notifications/events/active", ok, fr)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("timed out waiting for active frame")
			}

			// Flip the experiment flag off and let the Hub emit its next frame/poll.
			enabled.Store(false)
			close(flagTurnedOff)

			var gotTerminated, gotFinalResult bool
			for fr := range frames {
				switch fr.Method {
				case "notifications/events/event", "notifications/events/heartbeat":
					t.Fatalf("received unexpected %s frame after hub.mcp_server was disabled", fr.Method)
				case "notifications/events/terminated":
					var p struct {
						Reason string `json:"reason"`
						Error  struct {
							Code int64 `json:"code"`
						} `json:"error"`
					}
					_ = json.Unmarshal(fr.Params, &p)
					if p.Reason != "experiment_disabled" {
						t.Fatalf("terminated reason = %q, want experiment_disabled", p.Reason)
					}
					if p.Error.Code != codeNotFound {
						t.Fatalf("terminated error code = %d, want %d", p.Error.Code, codeNotFound)
					}
					gotTerminated = true
				case "":
					if len(fr.Result) > 0 {
						gotFinalResult = true
					}
				}
			}
			if !gotTerminated {
				t.Fatal("expected notifications/events/terminated when hub.mcp_server is disabled")
			}
			if !gotFinalResult {
				t.Fatal("expected final StreamEventsResult before EOF")
			}
		})
	}
}

func TestEvents_McpNameHeaderValidation(t *testing.T) {
	fakeHub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/auth/me" {
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "u-hdr", "email": "hdr@example.com"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"events": []any{}, "nextCursor": "cur-hdr", "timedOut": false})
	})
	backend := NewBackend(BackendOptions{
		HubBaseURL:           "http://in-process",
		Transport:            &InProcessTransport{Handler: fakeHub},
		ExperimentChecker:    func(context.Context, Credential, string) (bool, error) { return true, nil },
		DisableTransportAuth: true,
	})
	srv, err := New(Options{Backend: backend})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	post := func(body, mcpName string) (*http.Response, []byte) {
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer scion_pat_hdr")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if mcpName != "" {
			req.Header.Set("Mcp-Name", mcpName)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("Do: %v", err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp, b
	}

	pollBody := `{"jsonrpc":"2.0","id":1,"method":"events/poll","params":{"name":"conversation.message.created","arguments":{"conversation_id":"conv-1"}}}`
	listBody := `{"jsonrpc":"2.0","id":2,"method":"events/list","params":{}}`

	// events/poll: mismatched Mcp-Name -> HTTP 400 + JSON-RPC -32020.
	resp, b := post(pollBody, "some.other.event")
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("events/poll mismatch status = %d, want 400 (body=%s)", resp.StatusCode, b)
	}
	if !strings.Contains(string(b), "-32020") {
		t.Fatalf("events/poll mismatch body = %s, want -32020", b)
	}

	// events/poll: matching Mcp-Name -> HTTP 200.
	resp, b = post(pollBody, EventNameConversationMessageCreated)
	if resp.StatusCode != http.StatusOK || strings.Contains(string(b), `"error"`) {
		t.Fatalf("events/poll matching header failed: status=%d body=%s", resp.StatusCode, b)
	}

	// events/poll: missing Mcp-Name -> HTTP 200 (lenient).
	resp, b = post(pollBody, "")
	if resp.StatusCode != http.StatusOK || strings.Contains(string(b), `"error"`) {
		t.Fatalf("events/poll missing header failed: status=%d body=%s", resp.StatusCode, b)
	}

	// events/list: non-empty Mcp-Name -> HTTP 400 + JSON-RPC -32020.
	resp, b = post(listBody, EventNameConversationMessageCreated)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("events/list mismatch status = %d, want 400 (body=%s)", resp.StatusCode, b)
	}
	if !strings.Contains(string(b), "-32020") {
		t.Fatalf("events/list mismatch body = %s, want -32020", b)
	}

	// events/list: missing Mcp-Name -> HTTP 200.
	resp, b = post(listBody, "")
	if resp.StatusCode != http.StatusOK || strings.Contains(string(b), `"error"`) {
		t.Fatalf("events/list missing header failed: status=%d body=%s", resp.StatusCode, b)
	}
}

func TestEventsStream_ActiveBeforeErrorOnDegradedOpen(t *testing.T) {
	var attempts atomic.Int32
	fakeHub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/auth/me" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "u-deg", "email": "deg@example.com"})
			return
		}
		if attempts.Add(1) == 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": "internal_error", "message": "temporary outage"}})
			return
		}
		fl := w.(http.Flusher)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fl.Flush()
		_, _ = fmt.Fprintf(w, "id: cur-ok\nevent: active\ndata: {\"cursor\":\"cur-ok\",\"truncated\":false}\n\n")
		fl.Flush()
		<-r.Context().Done()
	})
	backend := NewBackend(BackendOptions{
		HubBaseURL:           "http://in-process",
		Transport:            &InProcessTransport{Handler: fakeHub},
		ExperimentChecker:    func(context.Context, Credential, string) (bool, error) { return true, nil },
		DisableTransportAuth: true,
	})
	srv, err := New(Options{Backend: backend, StreamWait: time.Second})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/mcp", strings.NewReader(
		`{"jsonrpc":"2.0","id":1,"method":"events/stream","params":{"name":"conversation.message.created","arguments":{"conversation_id":"conv-deg"}}}`,
	))
	req.Header.Set("Authorization", "Bearer scion_pat_deg")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	frames := make(chan sseRPCMessage, 8)
	go readSSEJSONRPCFrames(resp.Body, frames)

	fr1 := readSSEFrameWithDeadline(t, frames, 3*time.Second, "degraded open active")
	fr2 := readNonHeartbeatSSEFrame(t, frames, 3*time.Second, "degraded open error")
	cancel()

	if fr1.Method != "notifications/events/active" {
		t.Fatalf("frame 1 = %q, want notifications/events/active before error", fr1.Method)
	}
	if fr2.Method != "notifications/events/error" {
		t.Fatalf("frame 2 = %q, want notifications/events/error", fr2.Method)
	}
}

func TestEventsStream_LongPollFallbackExpiredCursorImmediateActive(t *testing.T) {
	var watchCalls atomic.Int32
	var secondWait atomic.Value

	fakeHub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/auth/me" {
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "u-lpf", "email": "lpf@example.com"})
			return
		}
		if strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
			// Return JSON so WatchStream returns ErrWatchStreamUnsupported.
			_ = json.NewEncoder(w).Encode(map[string]any{"events": []any{}, "nextCursor": "cur-ignored"})
			return
		}
		n := watchCalls.Add(1)
		if n == 1 {
			// Initial validation poll sees expired cursor -> 410.
			w.WriteHeader(http.StatusGone)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": "cursor_expired", "message": "cursor expired"}})
			return
		}
		if n == 2 {
			secondWait.Store(r.URL.Query().Get("wait"))
			_ = json.NewEncoder(w).Encode(map[string]any{"events": []any{}, "nextCursor": "cur-head", "timedOut": false})
			return
		}
		<-r.Context().Done()
	})
	backend := NewBackend(BackendOptions{
		HubBaseURL:           "http://in-process",
		Transport:            &InProcessTransport{Handler: fakeHub},
		ExperimentChecker:    func(context.Context, Credential, string) (bool, error) { return true, nil },
		DisableTransportAuth: true,
	})
	srv, err := New(Options{Backend: backend, StreamWait: 5 * time.Second})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	start := time.Now()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/mcp", strings.NewReader(
		`{"jsonrpc":"2.0","id":1,"method":"events/stream","params":{"name":"conversation.message.created","arguments":{"conversation_id":"conv-lpf"},"cursor":"cur-expired"}}`,
	))
	req.Header.Set("Authorization", "Bearer scion_pat_lpf")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	frames := make(chan sseRPCMessage, 8)
	go readSSEJSONRPCFrames(resp.Body, frames)

	select {
	case fr := <-frames:
		if fr.Method != "notifications/events/active" {
			t.Fatalf("first frame = %q, want notifications/events/active", fr.Method)
		}
		var p struct {
			Cursor    string `json:"cursor"`
			Truncated bool   `json:"truncated"`
		}
		_ = json.Unmarshal(fr.Params, &p)
		if !p.Truncated || p.Cursor != "cur-head" {
			t.Fatalf("active params = %+v, want cursor=cur-head truncated=true", p)
		}
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Fatalf("active{truncated:true} took %v, want immediate (<1s)", elapsed)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for immediate active{truncated:true}")
	}
	cancel()

	if got, _ := secondWait.Load().(string); got != "0" {
		t.Fatalf("fallback recovery poll wait = %q, want \"0\" (immediate)", got)
	}
}

func TestEvents_RejectsWhitespaceAndControlCharsInCursor(t *testing.T) {
	fakeHub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/auth/me" {
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "u-cur", "email": "cur@example.com"})
			return
		}
		t.Errorf("Hub should not be called for malformed cursor: %s", r.URL.String())
		w.WriteHeader(http.StatusInternalServerError)
	})
	backend := NewBackend(BackendOptions{
		HubBaseURL:           "http://in-process",
		Transport:            &InProcessTransport{Handler: fakeHub},
		ExperimentChecker:    func(context.Context, Credential, string) (bool, error) { return true, nil },
		DisableTransportAuth: true,
	})
	srv, err := New(Options{Backend: backend})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	badCursors := []string{
		"abc\ndef",
		"abc\rdef",
		"abc def",
		"abc\tdef",
		"abc\x00def",
		" leading",
		"trailing ",
	}
	for _, method := range []string{"events/poll", "events/stream"} {
		for _, cur := range badCursors {
			payload, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      1,
				"method":  method,
				"params": map[string]any{
					"name":      EventNameConversationMessageCreated,
					"arguments": map[string]any{"conversation_id": "conv-1"},
					"cursor":    cur,
				},
			})
			req, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", bytes.NewReader(payload))
			req.Header.Set("Authorization", "Bearer scion_pat_cur")
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("%s(%q): Do: %v", method, cur, err)
			}
			b, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if !strings.Contains(string(b), "-32602") {
				t.Errorf("%s(%q): response = %s, want JSON-RPC -32602", method, cur, b)
			}
		}
	}
}

func TestEventsStream_ExperimentRecheckPassesCallerCredentialAndFailsClosed(t *testing.T) {
	t.Run("passes_caller_credential", func(t *testing.T) {
		var (
			mu           sync.Mutex
			recheckCreds []Credential
			streamActive atomic.Bool
		)
		sendHB := make(chan struct{})

		fakeHub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/v1/auth/me" {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"id": "u-cred", "email": "cred@example.com"})
				return
			}
			fl := w.(http.Flusher)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			fl.Flush()
			_, _ = fmt.Fprintf(w, "id: cur-1\nevent: active\ndata: {\"cursor\":\"cur-1\",\"truncated\":false}\n\n")
			fl.Flush()
			select {
			case <-sendHB:
			case <-r.Context().Done():
				return
			}
			_, _ = fmt.Fprintf(w, "id: cur-1\nevent: heartbeat\ndata: {\"cursor\":\"cur-1\"}\n\n")
			fl.Flush()
			<-r.Context().Done()
		})

		backend := NewBackend(BackendOptions{
			HubBaseURL: "http://in-process",
			Transport:  &InProcessTransport{Handler: fakeHub},
			ExperimentChecker: func(_ context.Context, cred Credential, _ string) (bool, error) {
				if streamActive.Load() {
					mu.Lock()
					recheckCreds = append(recheckCreds, cred)
					mu.Unlock()
					if cred.Bearer == "" {
						return false, fmt.Errorf("empty credential on stream re-check")
					}
				}
				return true, nil
			},
			DisableTransportAuth: true,
		})
		srv, err := New(Options{Backend: backend, StreamWait: time.Second})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		ts := httptest.NewServer(srv.Handler())
		defer ts.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/mcp", strings.NewReader(
			`{"jsonrpc":"2.0","id":1,"method":"events/stream","params":{"name":"conversation.message.created","arguments":{"conversation_id":"conv-cred"}}}`,
		))
		req.Header.Set("Authorization", "Bearer scion_pat_caller_cred")
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("Do: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()

		frames := make(chan sseRPCMessage, 8)
		go readSSEJSONRPCFrames(resp.Body, frames)

		fr := <-frames
		if fr.Method != "notifications/events/active" {
			t.Fatalf("first frame = %q, want notifications/events/active", fr.Method)
		}
		streamActive.Store(true)
		close(sendHB)

		fr = <-frames
		if fr.Method != "notifications/events/heartbeat" {
			t.Fatalf("second frame = %q, want notifications/events/heartbeat", fr.Method)
		}
		cancel()

		mu.Lock()
		got := append([]Credential(nil), recheckCreds...)
		mu.Unlock()
		if len(got) == 0 {
			t.Fatal("expected at least one experiment re-check on heartbeat")
		}
		for i, c := range got {
			if c.Bearer != "scion_pat_caller_cred" {
				t.Fatalf("re-check[%d] credential Bearer = %q, want %q", i, c.Bearer, "scion_pat_caller_cred")
			}
		}
	})

	t.Run("fails_closed_after_consecutive_errors", func(t *testing.T) {
		var failChecks atomic.Bool
		triggerErrors := make(chan struct{})

		fakeHub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/v1/auth/me" {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"id": "u-fc", "email": "fc@example.com"})
				return
			}
			fl := w.(http.Flusher)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			fl.Flush()
			_, _ = fmt.Fprintf(w, "id: cur-1\nevent: active\ndata: {\"cursor\":\"cur-1\",\"truncated\":false}\n\n")
			fl.Flush()
			select {
			case <-triggerErrors:
			case <-r.Context().Done():
				return
			}
			// Emit 4 heartbeats; the 3rd consecutive experiment check error must terminate the stream.
			for i := 0; i < 4; i++ {
				_, _ = fmt.Fprintf(w, "id: cur-1\nevent: heartbeat\ndata: {\"cursor\":\"cur-1\"}\n\n")
				fl.Flush()
			}
			<-r.Context().Done()
		})

		backend := NewBackend(BackendOptions{
			HubBaseURL: "http://in-process",
			Transport:  &InProcessTransport{Handler: fakeHub},
			ExperimentChecker: func(_ context.Context, _ Credential, _ string) (bool, error) {
				if failChecks.Load() {
					return false, fmt.Errorf("hub experiment probe unavailable")
				}
				return true, nil
			},
			DisableTransportAuth: true,
		})
		srv, err := New(Options{Backend: backend, StreamWait: time.Second})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		ts := httptest.NewServer(srv.Handler())
		defer ts.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/mcp", strings.NewReader(
			`{"jsonrpc":"2.0","id":2,"method":"events/stream","params":{"name":"conversation.message.created","arguments":{"conversation_id":"conv-fc"}}}`,
		))
		req.Header.Set("Authorization", "Bearer scion_pat_fc")
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("Do: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()

		frames := make(chan sseRPCMessage, 16)
		go readSSEJSONRPCFrames(resp.Body, frames)

		fr := <-frames
		if fr.Method != "notifications/events/active" {
			t.Fatalf("first frame = %q, want notifications/events/active", fr.Method)
		}

		failChecks.Store(true)
		close(triggerErrors)

		var heartbeats int
		var gotTerminated, gotFinalResult bool
		for fr := range frames {
			switch fr.Method {
			case "notifications/events/heartbeat":
				heartbeats++
			case "notifications/events/terminated":
				var p struct {
					Reason string `json:"reason"`
					Error  struct {
						Data struct {
							Detail string `json:"detail"`
						} `json:"data"`
					} `json:"error"`
				}
				_ = json.Unmarshal(fr.Params, &p)
				if p.Reason != "experiment_check_failed" {
					t.Fatalf("terminated reason = %q, want experiment_check_failed", p.Reason)
				}
				if p.Error.Data.Detail != "experiment status check failed repeatedly" {
					t.Fatalf("terminated detail = %q, want fixed message without raw checker error", p.Error.Data.Detail)
				}
				if strings.Contains(string(fr.Params), "hub experiment probe unavailable") {
					t.Fatalf("terminated params must not echo raw checker error: %s", fr.Params)
				}
				gotTerminated = true
			case "":
				if len(fr.Result) > 0 {
					gotFinalResult = true
				}
			}
		}
		if heartbeats != maxConsecutiveExperimentCheckErrors-1 {
			t.Fatalf("heartbeats delivered before fail-closed = %d, want %d", heartbeats, maxConsecutiveExperimentCheckErrors-1)
		}
		if !gotTerminated {
			t.Fatal("expected notifications/events/terminated after consecutive experiment check errors")
		}
		if !gotFinalResult {
			t.Fatal("expected final StreamEventsResult before EOF")
		}
	})

	t.Run("resets_consecutive_errors_on_success", func(t *testing.T) {
		var recheckCalls atomic.Int32
		var streamActive atomic.Bool
		startHeartbeats := make(chan struct{})

		fakeHub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/v1/auth/me" {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"id": "u-rst", "email": "rst@example.com"})
				return
			}
			fl := w.(http.Flusher)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			fl.Flush()
			_, _ = fmt.Fprintf(w, "id: cur-1\nevent: active\ndata: {\"cursor\":\"cur-1\",\"truncated\":false}\n\n")
			fl.Flush()
			select {
			case <-startHeartbeats:
			case <-r.Context().Done():
				return
			}
			// Emit 6 heartbeats: pattern err, err, ok, err, err, ok (never reaches 3 consecutive errors).
			for i := 0; i < 6; i++ {
				_, _ = fmt.Fprintf(w, "id: cur-1\nevent: heartbeat\ndata: {\"cursor\":\"cur-1\"}\n\n")
				fl.Flush()
			}
			<-r.Context().Done()
		})

		backend := NewBackend(BackendOptions{
			HubBaseURL: "http://in-process",
			Transport:  &InProcessTransport{Handler: fakeHub},
			ExperimentChecker: func(_ context.Context, _ Credential, _ string) (bool, error) {
				if !streamActive.Load() {
					return true, nil
				}
				n := recheckCalls.Add(1)
				// Calls 1, 2 fail; call 3 succeeds (resets counter); calls 4, 5 fail; call 6 succeeds.
				if n%3 != 0 {
					return false, fmt.Errorf("transient probe error #%d", n)
				}
				return true, nil
			},
			DisableTransportAuth: true,
		})
		srv, err := New(Options{Backend: backend, StreamWait: time.Second})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		ts := httptest.NewServer(srv.Handler())
		defer ts.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/mcp", strings.NewReader(
			`{"jsonrpc":"2.0","id":3,"method":"events/stream","params":{"name":"conversation.message.created","arguments":{"conversation_id":"conv-rst"}}}`,
		))
		req.Header.Set("Authorization", "Bearer scion_pat_rst")
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("Do: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()

		frames := make(chan sseRPCMessage, 16)
		go readSSEJSONRPCFrames(resp.Body, frames)

		fr := <-frames
		if fr.Method != "notifications/events/active" {
			t.Fatalf("first frame = %q, want notifications/events/active", fr.Method)
		}
		streamActive.Store(true)
		close(startHeartbeats)

		var heartbeats int
		for heartbeats < 6 {
			select {
			case fr, ok := <-frames:
				if !ok {
					t.Fatalf("stream closed prematurely after %d heartbeats (expected 6)", heartbeats)
				}
				if fr.Method == "notifications/events/terminated" {
					t.Fatalf("stream terminated prematurely after %d heartbeats: %s", heartbeats, fr.Params)
				}
				if fr.Method == "notifications/events/heartbeat" {
					heartbeats++
				}
			case <-time.After(3 * time.Second):
				t.Fatalf("timed out after %d heartbeats, want 6", heartbeats)
			}
		}
		cancel()
	})
}

func TestStandaloneBackend_ExperimentEnabledRejectsEmptyCredential(t *testing.T) {
	var hubCalls atomic.Int32
	fakeHub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hubCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"experiments": map[string]bool{experiments.MCPServer: true},
		})
	})
	backend := NewBackend(BackendOptions{
		HubBaseURL:           "http://in-process",
		Transport:            &InProcessTransport{Handler: fakeHub},
		DisableTransportAuth: true,
	})

	// Empty credential before cache warm -> error, Hub never called.
	enabled, err := backend.ExperimentEnabled(context.Background(), Credential{}, experiments.MCPServer)
	if err == nil || enabled {
		t.Fatalf("ExperimentEnabled(empty) = (%v, %v), want (false, error)", enabled, err)
	}
	if hubCalls.Load() != 0 {
		t.Fatalf("Hub called %d times for empty credential, want 0", hubCalls.Load())
	}

	// Valid caller credential warms the standalone cache.
	enabled, err = backend.ExperimentEnabled(context.Background(), Credential{Bearer: "scion_pat_valid"}, experiments.MCPServer)
	if err != nil || !enabled {
		t.Fatalf("ExperimentEnabled(valid) = (%v, %v), want (true, nil)", enabled, err)
	}
	if hubCalls.Load() != 1 {
		t.Fatalf("Hub called %d times, want 1", hubCalls.Load())
	}

	// Empty credential even after cache is warm -> still refused (fail closed).
	enabled, err = backend.ExperimentEnabled(context.Background(), Credential{}, experiments.MCPServer)
	if err == nil || enabled {
		t.Fatalf("ExperimentEnabled(empty, warm cache) = (%v, %v), want (false, error)", enabled, err)
	}
}

func TestEventsStream_StandaloneFrontDoorCallerCredentialAndXFFPeerAppend(t *testing.T) {
	var mu sync.Mutex
	var expAuthHeader, watchXFF string

	fakeHub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/experiments":
			mu.Lock()
			expAuthHeader = r.Header.Get("Authorization")
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"experiments": map[string]bool{experiments.MCPServer: true},
			})
		case "/api/v1/auth/me":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "u-sa", "email": "sa@example.com"})
		default:
			mu.Lock()
			watchXFF = r.Header.Get("X-Forwarded-For")
			mu.Unlock()
			fl := w.(http.Flusher)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			fl.Flush()
			_, _ = fmt.Fprintf(w, "id: cur-sa\nevent: active\ndata: {\"cursor\":\"cur-sa\",\"truncated\":false}\n\n")
			fl.Flush()
			<-r.Context().Done()
		}
	})

	// Standalone mode: DisableTransportAuth=false (no transport auth env set), no ExperimentChecker override.
	backend := NewBackend(BackendOptions{
		HubBaseURL: "http://in-process",
		Transport:  &InProcessTransport{Handler: fakeHub},
	})
	srv, err := New(Options{Backend: backend, StreamWait: time.Second})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/mcp", strings.NewReader(
		`{"jsonrpc":"2.0","id":1,"method":"events/stream","params":{"name":"conversation.message.created","arguments":{"conversation_id":"conv-sa"}}}`,
	))
	req.Header.Set("Authorization", "Bearer scion_pat_standalone")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Forwarded-For", "198.51.100.7")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	frames := make(chan sseRPCMessage, 4)
	go readSSEJSONRPCFrames(resp.Body, frames)
	fr := <-frames
	if fr.Method != "notifications/events/active" {
		t.Fatalf("first frame = %q, want notifications/events/active", fr.Method)
	}
	cancel()
	_ = resp.Body.Close()

	mu.Lock()
	gotExpAuth := expAuthHeader
	gotXFF := watchXFF
	mu.Unlock()
	if gotExpAuth != "Bearer scion_pat_standalone" {
		t.Fatalf("standalone /api/v1/experiments Authorization = %q, want %q", gotExpAuth, "Bearer scion_pat_standalone")
	}
	if !strings.HasPrefix(gotXFF, "198.51.100.7, ") || !strings.Contains(gotXFF, "127.0.0.1") {
		t.Fatalf("standalone /watch X-Forwarded-For = %q, want \"198.51.100.7, 127.0.0.1\"", gotXFF)
	}
}

func TestEvents_CaseVariantJSONKeyDifferentialRejected(t *testing.T) {
	fakeHub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/auth/me" {
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "u-l1", "email": "l1@example.com"})
			return
		}
		t.Errorf("Hub should not be called on parser-differential bypass: %s", r.URL.String())
		w.WriteHeader(http.StatusInternalServerError)
	})
	backend := NewBackend(BackendOptions{
		HubBaseURL:           "http://in-process",
		Transport:            &InProcessTransport{Handler: fakeHub},
		ExperimentChecker:    func(context.Context, Credential, string) (bool, error) { return true, nil },
		DisableTransportAuth: true,
	})
	srv, err := New(Options{Backend: backend})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	tests := []struct {
		name      string
		body      string
		mcpMethod string
		mcpName   string
		wantCode  string
	}{
		{
			name:      "single_message_mixed_case_Method_bypass",
			body:      `{"jsonrpc":"2.0","id":1,"method":"events/poll","Method":"tools/list","params":{"name":"conversation.message.created","arguments":{"conversation_id":"conv-1"}}}`,
			mcpMethod: "tools/list",
			mcpName:   "some.other.event",
			wantCode:  "-32600",
		},
		{
			name:      "batch_mixed_case_Method_bypass",
			body:      `[{"jsonrpc":"2.0","id":1,"method":"events/poll","Method":"tools/list","params":{"name":"conversation.message.created","arguments":{"conversation_id":"conv-1"}}}]`,
			mcpMethod: "tools/list",
			mcpName:   "some.other.event",
			wantCode:  "-32600",
		},
		{
			name:     "params_mixed_case_Name_bypass",
			body:     `{"jsonrpc":"2.0","id":1,"method":"events/poll","params":{"name":"conversation.message.created","Name":"some.other.event","arguments":{"conversation_id":"conv-1"}}}`,
			mcpName:  "some.other.event",
			wantCode: "-32020",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(tc.body))
			req.Header.Set("Authorization", "Bearer scion_pat_l1")
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			if tc.mcpMethod != "" {
				req.Header.Set("Mcp-Method", tc.mcpMethod)
			}
			if tc.mcpName != "" {
				req.Header.Set("Mcp-Name", tc.mcpName)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("Do: %v", err)
			}
			b, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 (body=%s)", resp.StatusCode, b)
			}
			if !strings.Contains(string(b), tc.wantCode) {
				t.Fatalf("body = %s, want JSON-RPC %s", b, tc.wantCode)
			}
		})
	}
}

func TestEvents_RedactsNonJSONUpstreamProxyErrors(t *testing.T) {
	const proxyHTML = "<html><body>IAP internal-host.corp rejected transport token</body></html>"

	t.Run("poll_and_initial_stream_open_redact_non_json_proxy_errors", func(t *testing.T) {
		var statusToReturn atomic.Int32

		fakeHub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/v1/auth/me" {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"id": "u-l2", "email": "l2@example.com"})
				return
			}
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(int(statusToReturn.Load()))
			_, _ = io.WriteString(w, proxyHTML)
		})
		backend := NewBackend(BackendOptions{
			HubBaseURL:           "http://in-process",
			Transport:            &InProcessTransport{Handler: fakeHub},
			ExperimentChecker:    func(context.Context, Credential, string) (bool, error) { return true, nil },
			DisableTransportAuth: true,
		})
		srv, err := New(Options{Backend: backend})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		ts := httptest.NewServer(srv.Handler())
		defer ts.Close()

		for _, status := range []int32{http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound} {
			statusToReturn.Store(status)
			for _, method := range []string{"events/poll", "events/stream"} {
				body := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":%q,"params":{"name":"conversation.message.created","arguments":{"conversation_id":"conv-l2"}}}`, method)
				req, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(body))
				req.Header.Set("Authorization", "Bearer scion_pat_l2")
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Accept", "application/json, text/event-stream")
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Fatalf("%s status %d: Do: %v", method, status, err)
				}
				b, _ := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				s := string(b)
				if strings.Contains(s, "internal-host.corp") || strings.Contains(s, "<html>") {
					t.Fatalf("%s status %d echoed raw proxy HTML: %s", method, status, s)
				}
				if status == http.StatusUnauthorized || status == http.StatusForbidden {
					if !strings.Contains(s, "upstream_auth_failed") {
						t.Fatalf("%s status %d: want upstream_auth_failed, got %s", method, status, s)
					}
				} else if !strings.Contains(s, "non-JSON error response (status 404)") {
					t.Fatalf("%s status 404: want redacted status detail, got %s", method, s)
				}
			}
		}
	})

	t.Run("mid_stream_reconnect_redacts_non_json_proxy_403", func(t *testing.T) {
		var watchCalls atomic.Int32
		fakeHub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/v1/auth/me" {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"id": "u-l2s", "email": "l2s@example.com"})
				return
			}
			if watchCalls.Add(1) == 1 {
				fl := w.(http.Flusher)
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				fl.Flush()
				_, _ = fmt.Fprintf(w, "id: cur-1\nevent: active\ndata: {\"cursor\":\"cur-1\",\"truncated\":false}\n\n")
				fl.Flush()
				return // close upstream cleanly so MCP reconnects
			}
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, proxyHTML)
		})
		backend := NewBackend(BackendOptions{
			HubBaseURL:           "http://in-process",
			Transport:            &InProcessTransport{Handler: fakeHub},
			ExperimentChecker:    func(context.Context, Credential, string) (bool, error) { return true, nil },
			DisableTransportAuth: true,
		})
		srv, err := New(Options{Backend: backend, StreamWait: time.Second})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		ts := httptest.NewServer(srv.Handler())
		defer ts.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/mcp", strings.NewReader(
			`{"jsonrpc":"2.0","id":1,"method":"events/stream","params":{"name":"conversation.message.created","arguments":{"conversation_id":"conv-l2s"}}}`,
		))
		req.Header.Set("Authorization", "Bearer scion_pat_l2s")
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("Do: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()

		frames := make(chan sseRPCMessage, 8)
		go readSSEJSONRPCFrames(resp.Body, frames)

		var gotTerminated bool
		for fr := range frames {
			if fr.Method == "notifications/events/terminated" {
				raw := string(fr.Params)
				if strings.Contains(raw, "internal-host.corp") || strings.Contains(raw, "<html>") {
					t.Fatalf("terminated frame echoed raw proxy HTML: %s", raw)
				}
				if !strings.Contains(raw, `"reason":"upstream_auth_failed"`) {
					t.Fatalf("terminated frame missing upstream_auth_failed reason: %s", raw)
				}
				gotTerminated = true
			}
		}
		if !gotTerminated {
			t.Fatal("expected notifications/events/terminated on non-JSON proxy 403 reconnect")
		}
	})
}

func TestEvents_RejectsTrailingBytesAfterJSONRPCBody(t *testing.T) {
	var watchCalls atomic.Int32
	fakeHub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/auth/me" {
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "u-trail", "email": "trail@example.com"})
			return
		}
		watchCalls.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{"events": []any{}, "nextCursor": "cur-trail", "timedOut": false})
	})
	backend := NewBackend(BackendOptions{
		HubBaseURL:           "http://in-process",
		Transport:            &InProcessTransport{Handler: fakeHub},
		ExperimentChecker:    func(context.Context, Credential, string) (bool, error) { return true, nil },
		DisableTransportAuth: true,
	})
	srv, err := New(Options{Backend: backend})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	validPoll := `{"jsonrpc":"2.0","id":1,"method":"events/poll","params":{"name":"conversation.message.created","arguments":{"conversation_id":"conv-1"}}}`

	rejected := []struct {
		name string
		body string
	}{
		{name: "single_trailing_ident", body: validPoll + " x"},
		{name: "single_trailing_object", body: validPoll + `{"a":1}`},
		{name: "single_trailing_bracket", body: validPoll + "]"},
		{name: "batch_trailing_bytes", body: "[" + validPoll + "] x"},
	}

	for _, tc := range rejected {
		t.Run(tc.name, func(t *testing.T) {
			req, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(tc.body))
			req.Header.Set("Authorization", "Bearer scion_pat_trail")
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			req.Header.Set("Mcp-Name", "some.other.event")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("Do: %v", err)
			}
			b, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 (body=%s)", resp.StatusCode, b)
			}
			if !strings.Contains(string(b), "-32700") {
				t.Fatalf("body = %s, want JSON-RPC -32700", b)
			}
		})
	}
	if got := watchCalls.Load(); got != 0 {
		t.Fatalf("Hub /watch called %d times for trailing-bytes requests, want 0", got)
	}

	// Legitimate body with trailing whitespace and newlines must still succeed.
	t.Run("valid_body_with_trailing_whitespace_succeeds", func(t *testing.T) {
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(validPoll+"  \n\t\r\n"))
		req.Header.Set("Authorization", "Bearer scion_pat_trail")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Mcp-Name", EventNameConversationMessageCreated)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("Do: %v", err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || strings.Contains(string(b), `"error"`) {
			t.Fatalf("valid body with trailing whitespace failed: status=%d body=%s", resp.StatusCode, b)
		}
		if got := watchCalls.Load(); got != 1 {
			t.Fatalf("Hub /watch calls = %d, want 1", got)
		}
	})
}

type failingReadCloser struct{ err error }

func (f failingReadCloser) Read([]byte) (int, error) { return 0, f.err }
func (f failingReadCloser) Close() error             { return nil }

func TestDispatchMCP_RequestBodyLimitAndReadError(t *testing.T) {
	var watchCalls atomic.Int32
	fakeHub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/auth/me" {
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "u-lim", "email": "lim@example.com"})
			return
		}
		watchCalls.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{"events": []any{}, "nextCursor": "cur-lim", "timedOut": false})
	})
	backend := NewBackend(BackendOptions{
		HubBaseURL:           "http://in-process",
		Transport:            &InProcessTransport{Handler: fakeHub},
		ExperimentChecker:    func(context.Context, Credential, string) (bool, error) { return true, nil },
		DisableTransportAuth: true,
	})
	srv, err := New(Options{Backend: backend})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	validPoll := `{"jsonrpc":"2.0","id":1,"method":"events/poll","params":{"name":"conversation.message.created","arguments":{"conversation_id":"conv-1"}}}`

	t.Run("padded_events_poll_over_1MiB_returns_413_without_hub_call", func(t *testing.T) {
		overBody := validPoll + strings.Repeat(" ", int(MaxRequestBodyBytes)-len(validPoll)+1)
		if int64(len(overBody)) != MaxRequestBodyBytes+1 {
			t.Fatalf("len(overBody) = %d, want %d", len(overBody), MaxRequestBodyBytes+1)
		}
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(overBody))
		req.Header.Set("Authorization", "Bearer scion_pat_lim")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Mcp-Name", "some.other.event")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("Do: %v", err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusRequestEntityTooLarge {
			t.Fatalf("status = %d, want 413", resp.StatusCode)
		}
		if got := watchCalls.Load(); got != 0 {
			t.Fatalf("Hub /watch calls = %d, want 0", got)
		}
	})

	t.Run("oversized_batch_on_2025_03_26_returns_413", func(t *testing.T) {
		batch := "[" + validPoll + "]"
		overBatch := batch + strings.Repeat(" ", int(MaxRequestBodyBytes)-len(batch)+1)
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(overBatch))
		req.Header.Set("Authorization", "Bearer scion_pat_lim")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("MCP-Protocol-Version", "2025-03-26")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("Do: %v", err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusRequestEntityTooLarge {
			t.Fatalf("status = %d, want 413", resp.StatusCode)
		}
		if got := watchCalls.Load(); got != 0 {
			t.Fatalf("Hub /watch calls = %d, want 0", got)
		}
	})

	t.Run("body_exactly_at_1MiB_limit_is_accepted", func(t *testing.T) {
		exactBody := validPoll + strings.Repeat(" ", int(MaxRequestBodyBytes)-len(validPoll))
		if int64(len(exactBody)) != MaxRequestBodyBytes {
			t.Fatalf("len(exactBody) = %d, want %d", len(exactBody), MaxRequestBodyBytes)
		}
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(exactBody))
		req.Header.Set("Authorization", "Bearer scion_pat_lim")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Mcp-Name", EventNameConversationMessageCreated)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("Do: %v", err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || strings.Contains(string(b), `"error"`) {
			t.Fatalf("exact-limit body failed: status=%d body=%s", resp.StatusCode, b)
		}
		if got := watchCalls.Load(); got != 1 {
			t.Fatalf("Hub /watch calls = %d, want 1", got)
		}
	})

	t.Run("body_read_error_returns_400_without_forwarding", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/mcp", failingReadCloser{err: errors.New("boom")})
		req.Header.Set("Authorization", "Bearer scion_pat_lim")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400 (body=%s)", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "-32700") {
			t.Fatalf("body = %s, want JSON-RPC -32700", rec.Body.String())
		}
		if got := watchCalls.Load(); got != 1 {
			t.Fatalf("Hub /watch calls = %d, want 1 (unchanged)", got)
		}
	})

	t.Run("normal_tools_list_unaffected", func(t *testing.T) {
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`))
		req.Header.Set("Authorization", "Bearer scion_pat_lim")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("Do: %v", err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !strings.Contains(string(b), "list_agents") {
			t.Fatalf("tools/list failed: status=%d body=%s", resp.StatusCode, b)
		}
	})
}

func TestEvents_RejectsJSONRPCBatchContainingEventsMethod(t *testing.T) {
	fakeHub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/auth/me" {
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "u-batch", "email": "batch@example.com"})
			return
		}
		t.Errorf("Hub should not be called for batched events/* request: %s", r.URL.String())
		w.WriteHeader(http.StatusInternalServerError)
	})
	backend := NewBackend(BackendOptions{
		HubBaseURL:           "http://in-process",
		Transport:            &InProcessTransport{Handler: fakeHub},
		ExperimentChecker:    func(context.Context, Credential, string) (bool, error) { return true, nil },
		DisableTransportAuth: true,
	})
	srv, err := New(Options{Backend: backend})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	batchBody := `[{"jsonrpc":"2.0","id":1,"method":"events/poll","params":{"name":"conversation.message.created","arguments":{"conversation_id":"conv-1"}}}]`
	for _, mcpName := range []string{"some.other.event", ""} {
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(batchBody))
		req.Header.Set("Authorization", "Bearer scion_pat_batch")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if mcpName != "" {
			req.Header.Set("Mcp-Name", mcpName)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("Do(Mcp-Name=%q): %v", mcpName, err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("batch Mcp-Name=%q status = %d, want 400 (body=%s)", mcpName, resp.StatusCode, b)
		}
		if !strings.Contains(string(b), "-32600") {
			t.Fatalf("batch Mcp-Name=%q body = %s, want JSON-RPC -32600", mcpName, b)
		}
	}
}
