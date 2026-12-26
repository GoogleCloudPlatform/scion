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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestInboxEvents_ListPollAndStreamUnit(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	var streamCalls atomic.Int32
	var expEnabled atomic.Bool
	expEnabled.Store(true)
	var expErrCount atomic.Int32
	var expShouldErr atomic.Bool

	hubMux := http.NewServeMux()
	hubMux.HandleFunc("/api/v1/auth/me", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":          "user-inbox",
			"email":       "inbox@example.com",
			"displayName": "Inbox User",
		})
	})
	hubMux.HandleFunc("/api/v1/users/me/messages/stream", func(w http.ResponseWriter, r *http.Request) {
		n := streamCalls.Add(1)
		if r.Header.Get("Authorization") == "Bearer scion_pat_forbidden" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]any{"code": "forbidden", "message": "missing inbox:read"})
			return
		}
		if r.Header.Get("Authorization") == "Bearer scion_pat_html_err" {
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte("<html>secret-internal-proxy-token</html>"))
			return
		}
		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "no flusher", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher.Flush()

		if n == 1 {
			// Poll test opens and closes immediately.
			<-r.Context().Done()
			return
		}
		// Stream test: emit one message, a heartbeat, and then wait for cancel.
		msgJSON := `{"id":"m-100","projectId":"proj-1","sender":"agent:echo","senderId":"ag-1","recipient":"user:user-inbox","recipientId":"user-inbox","msg":"hello inbox","type":"instruction","conversationId":"conv-9","cursor":"v1-conv-9-seq-5","createdAt":"2026-11-29T12:00:00Z"}`
		_, _ = fmt.Fprintf(w, "event: message\ndata: %s\n\n", msgJSON)
		flusher.Flush()
		_, _ = fmt.Fprint(w, "event: heartbeat\ndata: {}\n\n")
		flusher.Flush()
		<-r.Context().Done()
	})
	hubTS := httptest.NewServer(hubMux)
	defer hubTS.Close()

	backend := NewBackend(BackendOptions{
		HubBaseURL: hubTS.URL,
		Transport:  hubTS.Client().Transport,
		Version:    "test-p3b",
		ExperimentChecker: func(_ context.Context, _ Credential, _ string) (bool, error) {
			if expShouldErr.Load() {
				expErrCount.Add(1)
				return false, errors.New("experiment probe failed")
			}
			return expEnabled.Load(), nil
		},
		DisableTransportAuth: true,
	})

	srv, err := New(Options{
		Version:                "test-p3b",
		Backend:                backend,
		StreamWait:             100 * time.Millisecond,
		MaxStreamsPerPrincipal: 1,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	mcpTS := httptest.NewServer(srv.Handler())
	defer mcpTS.Close()

	client := mcp.NewClient(&mcp.Implementation{Name: "inbox-unit-client", Version: "1.0"}, nil)
	if err := mcp.AddSendingCustomMethod[*EventsListParams, *EventsListResult](client, "events/list"); err != nil {
		t.Fatalf("AddSendingCustomMethod(events/list): %v", err)
	}
	if err := mcp.AddSendingCustomMethod[*EventsPollParams, *EventsPollResult](client, "events/poll"); err != nil {
		t.Fatalf("AddSendingCustomMethod(events/poll): %v", err)
	}
	sess, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint: mcpTS.URL + "/mcp",
		HTTPClient: &http.Client{
			Transport: &staticHeaderTransport{
				base:    &http.Transport{DisableKeepAlives: true},
				headers: map[string]string{"Authorization": "Bearer scion_pat_ok"},
			},
		},
	}, nil)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer func() { _ = sess.Close() }()

	// 1. events/list includes inbox.message.created with no required arguments and conversation_cursor in payloadSchema.
	listRes, err := mcp.CallCustomMethod[*EventsListParams, *EventsListResult](ctx, sess, "events/list", &EventsListParams{})
	if err != nil {
		t.Fatalf("events/list: %v", err)
	}
	var inboxDef *EventDefinition
	for i := range listRes.Events {
		if listRes.Events[i].Name == EventNameInboxMessageCreated {
			inboxDef = &listRes.Events[i]
			break
		}
	}
	if inboxDef == nil {
		t.Fatalf("events/list missing %q: %+v", EventNameInboxMessageCreated, listRes.Events)
	}
	if !slices.Equal(inboxDef.Delivery, []string{"push"}) {
		t.Fatalf("inbox delivery = %v, want [push]", inboxDef.Delivery)
	}
	if props, _ := inboxDef.PayloadSchema["properties"].(map[string]any); props["conversation_cursor"] == nil || props["conversation_id"] == nil {
		t.Fatalf("inbox payloadSchema missing conversation_id or conversation_cursor: %+v", inboxDef.PayloadSchema)
	}

	// 2. events/poll on inbox.message.created rejects unexpected arguments with -32602.
	_, argErr := mcp.CallCustomMethod[*EventsPollParams, *EventsPollResult](ctx, sess, "events/poll", &EventsPollParams{
		Name:      EventNameInboxMessageCreated,
		Arguments: map[string]any{"conversation_id": "conv-1"},
	})
	var rpcErr *jsonrpc.Error
	if !errors.As(argErr, &rpcErr) || rpcErr.Code != jsonrpc.CodeInvalidParams {
		t.Fatalf("events/poll with unexpected args error = %v, want JSON-RPC -32602", argErr)
	}

	// 3. events/poll on inbox.message.created returns empty events and cursor: null.
	pollRes, err := mcp.CallCustomMethod[*EventsPollParams, *EventsPollResult](ctx, sess, "events/poll", &EventsPollParams{
		Name: EventNameInboxMessageCreated,
	})
	if err != nil {
		t.Fatalf("events/poll(inbox): %v", err)
	}
	if pollRes.ResultType != "complete" || len(pollRes.Events) != 0 || pollRes.Cursor != nil || pollRes.Truncated || pollRes.HasMore {
		t.Fatalf("unexpected inbox poll result: %+v", pollRes)
	}

	// 4. events/poll with a cursor on no-replay event returns truncated: true and cursor: null.
	someCur := "some-cursor"
	pollWithCur, err := mcp.CallCustomMethod[*EventsPollParams, *EventsPollResult](ctx, sess, "events/poll", &EventsPollParams{
		Name:   EventNameInboxMessageCreated,
		Cursor: &someCur,
	})
	if err != nil {
		t.Fatalf("events/poll(inbox, with cursor): %v", err)
	}
	if pollWithCur.Cursor != nil || !pollWithCur.Truncated || len(pollWithCur.Events) != 0 {
		t.Fatalf("expected cursor=nil truncated=true empty events, got %+v", pollWithCur)
	}

	// 5. events/stream on inbox.message.created delivers active(cursor:null), event(cursor:null + conversation_cursor), heartbeat(cursor:null).
	streamCalls.Store(1) // ensure next call is stream #2
	sCtx, sCancel := context.WithCancel(ctx)
	body := `{"jsonrpc":"2.0","id":"inbox-sub-1","method":"events/stream","params":{"name":"inbox.message.created"}}`
	req, err := http.NewRequestWithContext(sCtx, http.MethodPost, mcpTS.URL+"/mcp", strings.NewReader(body))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Authorization", "Bearer scion_pat_ok")
	req.Header.Set("Mcp-Method", "events/stream")
	req.Header.Set("Mcp-Name", EventNameInboxMessageCreated)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("events/stream POST: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("events/stream status = %d, want 200", resp.StatusCode)
	}

	frames := make(chan sseRPCMessage, 32)
	go readSSEJSONRPCFrames(resp.Body, frames)

	// Active frame must have explicit JSON null cursor.
	fActive := <-frames
	if fActive.Method != "notifications/events/active" {
		t.Fatalf("frame 1 = %q, want notifications/events/active", fActive.Method)
	}
	var activeMap map[string]any
	if err := json.Unmarshal(fActive.Params, &activeMap); err != nil {
		t.Fatalf("unmarshal active: %v", err)
	}
	if v, ok := activeMap["cursor"]; !ok || v != nil {
		t.Fatalf("active.cursor = %#v (present=%v), want explicit JSON null", v, ok)
	}

	// Event frame must have explicit JSON null top-level cursor and data.conversation_cursor.
	fEvent := <-frames
	if fEvent.Method != "notifications/events/event" {
		t.Fatalf("frame 2 = %q, want notifications/events/event", fEvent.Method)
	}
	var eventMap map[string]any
	if err := json.Unmarshal(fEvent.Params, &eventMap); err != nil {
		t.Fatalf("unmarshal event: %v", err)
	}
	if v, ok := eventMap["cursor"]; !ok || v != nil {
		t.Fatalf("event.cursor = %#v (present=%v), want explicit JSON null", v, ok)
	}
	var occ EventOccurrence
	if err := json.Unmarshal(fEvent.Params, &occ); err != nil {
		t.Fatalf("unmarshal EventOccurrence: %v", err)
	}
	if occ.Name != EventNameInboxMessageCreated || occ.EventID != "msg:m-100" {
		t.Fatalf("unexpected occurrence envelope: %+v", occ)
	}
	if occ.Data.ConversationID != "conv-9" || occ.Data.ConversationCursor != "v1-conv-9-seq-5" || occ.Data.Text != "hello inbox" {
		t.Fatalf("unexpected occurrence data: %+v", occ.Data)
	}

	// Heartbeat frame must have cursor: null.
	fHB := <-frames
	if fHB.Method != "notifications/events/heartbeat" {
		t.Fatalf("frame 3 = %q, want notifications/events/heartbeat", fHB.Method)
	}
	var hbMap map[string]any
	if err := json.Unmarshal(fHB.Params, &hbMap); err != nil {
		t.Fatalf("unmarshal heartbeat: %v", err)
	}
	if v, ok := hbMap["cursor"]; !ok || v != nil {
		t.Fatalf("heartbeat.cursor = %#v (present=%v), want explicit JSON null", v, ok)
	}

	// 6. StreamLimiter: a second concurrent stream for the same principal must be refused with -32025.
	capReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, mcpTS.URL+"/mcp", strings.NewReader(body))
	capReq.Header.Set("Content-Type", "application/json")
	capReq.Header.Set("Authorization", "Bearer scion_pat_ok")
	capResp, err := http.DefaultClient.Do(capReq)
	if err != nil {
		t.Fatalf("second stream POST: %v", err)
	}
	var capRPC struct {
		Error *jsonrpc.Error `json:"error"`
	}
	_ = json.NewDecoder(capResp.Body).Decode(&capRPC)
	_ = capResp.Body.Close()
	if capRPC.Error == nil || capRPC.Error.Code != CodeResourceExhausted {
		t.Fatalf("second concurrent stream error = %+v, want -32025", capRPC.Error)
	}

	// 7. Experiment re-check fail-closed: 3 consecutive probe errors terminate the stream.
	expShouldErr.Store(true)
	var sawTerminated bool
	deadline := time.After(3 * time.Second)
	for !sawTerminated {
		select {
		case fr, ok := <-frames:
			if !ok {
				t.Fatalf("stream closed before notifications/events/terminated")
			}
			if fr.Method == "notifications/events/terminated" {
				if !strings.Contains(string(fr.Params), `"experiment_check_failed"`) {
					t.Fatalf("terminated params = %s, want experiment_check_failed", string(fr.Params))
				}
				sawTerminated = true
			}
		case <-deadline:
			t.Fatalf("timed out waiting for fail-closed experiment termination")
		}
	}
	sCancel()
	expShouldErr.Store(false)

	// 8. Redaction: non-JSON HTML error body from Hub must NOT leak raw HTML.
	htmlReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, mcpTS.URL+"/mcp", strings.NewReader(body))
	htmlReq.Header.Set("Content-Type", "application/json")
	htmlReq.Header.Set("Authorization", "Bearer scion_pat_html_err")
	htmlResp, err := http.DefaultClient.Do(htmlReq)
	if err != nil {
		t.Fatalf("html err stream POST: %v", err)
	}
	var htmlBuf bytes.Buffer
	_, _ = htmlBuf.ReadFrom(htmlResp.Body)
	_ = htmlResp.Body.Close()
	if strings.Contains(htmlBuf.String(), "secret-internal-proxy-token") {
		t.Fatalf("raw non-JSON Hub error leaked into MCP response: %s", htmlBuf.String())
	}
}

// TestInboxEvents_StreamReconnectEmitsTruncatedActive verifies O1: when the
// upstream Hub inbox stream closes (e.g. max-age timeout or transient EOF) and
// reconnects, MCP emits notifications/events/active with cursor: null and
// truncated: true before streaming subsequent events.
func TestInboxEvents_StreamReconnectEmitsTruncatedActive(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	var attempt atomic.Int32
	hubMux := http.NewServeMux()
	hubMux.HandleFunc("/api/v1/auth/me", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "user-reconn"})
	})
	hubMux.HandleFunc("/api/v1/users/me/messages/stream", func(w http.ResponseWriter, r *http.Request) {
		n := attempt.Add(1)
		flusher := w.(http.Flusher)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher.Flush()

		switch n {
		case 1:
			_, _ = fmt.Fprint(w, "event: message\ndata: {\"id\":\"m-1\",\"projectId\":\"p1\",\"sender\":\"agent:a\",\"senderId\":\"a1\",\"recipient\":\"user:user-reconn\",\"recipientId\":\"user-reconn\",\"msg\":\"before-timeout\",\"type\":\"instruction\",\"conversationId\":\"c1\",\"cursor\":\"cur-1\",\"createdAt\":\"2026-11-30T00:00:00Z\"}\n\n")
			flusher.Flush()
			_, _ = fmt.Fprint(w, "event: timeout\ndata: {\"message\":\"stream timeout, please reconnect\"}\n\n")
			flusher.Flush()
		case 2:
			_, _ = fmt.Fprint(w, "event: message\ndata: {\"id\":\"m-2\",\"projectId\":\"p1\",\"sender\":\"agent:a\",\"senderId\":\"a1\",\"recipient\":\"user:user-reconn\",\"recipientId\":\"user-reconn\",\"msg\":\"after-timeout\",\"type\":\"instruction\",\"conversationId\":\"c1\",\"cursor\":\"cur-2\",\"createdAt\":\"2026-11-30T00:00:01Z\"}\n\n")
			flusher.Flush()
			// Close cleanly (EOF) to test non-timeout upstream drop reconnect too.
		default:
			_, _ = fmt.Fprint(w, "event: message\ndata: {\"id\":\"m-3\",\"projectId\":\"p1\",\"sender\":\"agent:a\",\"senderId\":\"a1\",\"recipient\":\"user:user-reconn\",\"recipientId\":\"user-reconn\",\"msg\":\"after-eof\",\"type\":\"instruction\",\"conversationId\":\"c1\",\"cursor\":\"cur-3\",\"createdAt\":\"2026-11-30T00:00:02Z\"}\n\n")
			flusher.Flush()
			<-r.Context().Done()
		}
	})
	hubTS := httptest.NewServer(hubMux)
	defer hubTS.Close()

	backend := NewBackend(BackendOptions{
		HubBaseURL: hubTS.URL,
		Transport:  hubTS.Client().Transport,
		Version:    "test-o1",
		ExperimentChecker: func(_ context.Context, _ Credential, _ string) (bool, error) {
			return true, nil
		},
		DisableTransportAuth: true,
	})
	srv, err := New(Options{Version: "test-o1", Backend: backend, StreamWait: 5 * time.Second})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	mcpTS := httptest.NewServer(srv.Handler())
	defer mcpTS.Close()

	sCtx, sCancel := context.WithCancel(ctx)
	defer sCancel()
	body := `{"jsonrpc":"2.0","id":"reconn-1","method":"events/stream","params":{"name":"inbox.message.created"}}`
	req, _ := http.NewRequestWithContext(sCtx, http.MethodPost, mcpTS.URL+"/mcp", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Authorization", "Bearer scion_pat_reconn")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /mcp: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	frames := make(chan sseRPCMessage, 32)
	go readSSEJSONRPCFrames(resp.Body, frames)

	expectActive := func(wantTruncated bool, label string) {
		t.Helper()
		fr := <-frames
		if fr.Method != "notifications/events/active" {
			t.Fatalf("%s: got method %q, want notifications/events/active", label, fr.Method)
		}
		var m map[string]any
		if err := json.Unmarshal(fr.Params, &m); err != nil {
			t.Fatalf("%s: unmarshal: %v", label, err)
		}
		if v, ok := m["cursor"]; !ok || v != nil {
			t.Fatalf("%s: cursor = %#v (present=%v), want null", label, v, ok)
		}
		if got, _ := m["truncated"].(bool); got != wantTruncated {
			t.Fatalf("%s: truncated = %v, want %v", label, got, wantTruncated)
		}
	}
	expectEvent := func(wantText string, label string) {
		t.Helper()
		fr := <-frames
		if fr.Method != "notifications/events/event" {
			t.Fatalf("%s: got method %q, want notifications/events/event", label, fr.Method)
		}
		var occ EventOccurrence
		if err := json.Unmarshal(fr.Params, &occ); err != nil {
			t.Fatalf("%s: unmarshal: %v", label, err)
		}
		if occ.Data.Text != wantText {
			t.Fatalf("%s: text = %q, want %q", label, occ.Data.Text, wantText)
		}
	}

	expectActive(false, "initial active")
	expectEvent("before-timeout", "msg 1")
	expectActive(true, "reconnect after timeout")
	expectEvent("after-timeout", "msg 2")
	expectActive(true, "reconnect after EOF")
	expectEvent("after-eof", "msg 3")
}

// TestInboxEvents_StreamDisconnectNoGoroutineLeak is the R2 regression test:
// disconnecting a client while rapid inbox frames are in flight must not leak
// the upstream reader goroutine.
func TestInboxEvents_StreamDisconnectNoGoroutineLeak(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	hubMux := http.NewServeMux()
	hubMux.HandleFunc("/api/v1/auth/me", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "user-leak"})
	})
	hubMux.HandleFunc("/api/v1/users/me/messages/stream", func(w http.ResponseWriter, r *http.Request) {
		flusher := w.(http.Flusher)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher.Flush()
		// Blast frames continuously so the 1-slot readCh is saturated when the client disconnects.
		for i := 0; i < 200; i++ {
			select {
			case <-r.Context().Done():
				return
			default:
			}
			_, err := fmt.Fprintf(w, "event: message\ndata: {\"id\":\"m-%d\",\"projectId\":\"p1\",\"sender\":\"agent:a\",\"senderId\":\"a1\",\"recipient\":\"user:user-leak\",\"recipientId\":\"user-leak\",\"msg\":\"burst-%d\",\"type\":\"instruction\",\"conversationId\":\"c1\",\"cursor\":\"cur-%d\",\"createdAt\":\"2026-11-30T00:00:00Z\"}\n\n", i, i, i)
			if err != nil {
				return
			}
			flusher.Flush()
			time.Sleep(1 * time.Millisecond)
		}
		<-r.Context().Done()
	})
	hubTS := httptest.NewServer(hubMux)
	defer hubTS.Close()

	backend := NewBackend(BackendOptions{
		HubBaseURL: hubTS.URL,
		Transport:  hubTS.Client().Transport,
		Version:    "test-r2",
		ExperimentChecker: func(_ context.Context, _ Credential, _ string) (bool, error) {
			return true, nil
		},
		DisableTransportAuth: true,
	})
	srv, err := New(Options{Version: "test-r2", Backend: backend, StreamWait: 5 * time.Second})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	mcpTS := httptest.NewServer(srv.Handler())
	defer mcpTS.Close()

	// Warm up one call so http.DefaultTransport / httptest pool goroutines are in baseline.
	runtime.GC()
	time.Sleep(30 * time.Millisecond)
	baseline := runtime.NumGoroutine()

	const iterations = 12
	body := `{"jsonrpc":"2.0","id":"leak-1","method":"events/stream","params":{"name":"inbox.message.created"}}`
	for i := 0; i < iterations; i++ {
		reqCtx, reqCancel := context.WithCancel(ctx)
		req, _ := http.NewRequestWithContext(reqCtx, http.MethodPost, mcpTS.URL+"/mcp", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "text/event-stream")
		req.Header.Set("Authorization", "Bearer scion_pat_leak")

		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			reqCancel()
			t.Fatalf("iter %d: POST /mcp: %v", i, err)
		}
		// Read a tiny prefix so frames are actively flowing, then abruptly disconnect.
		buf := make([]byte, 64)
		_, _ = resp.Body.Read(buf)
		reqCancel()
		_ = resp.Body.Close()
	}

	// Wait up to 2s for all handler + reader goroutines to exit.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		runtime.GC()
		if runtime.NumGoroutine() <= baseline+4 {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("goroutine leak after %d mid-flight disconnects: baseline=%d, current=%d", iterations, baseline, runtime.NumGoroutine())
}

// TestInboxEvents_StreamInitialTransientEmitsTruncatedActive verifies R2 and O2:
// when the first Hub /users/me/messages/stream open fails transiently (503),
// the stream emits active(truncated:false), error, then on the first successful
// reconnect emits active(truncated:true, cursor:null) followed by the event
// (whose Hub AttachmentRef decodes contentType from "mime" and projects uri).
func TestInboxEvents_StreamInitialTransientEmitsTruncatedActive(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	var attempts atomic.Int32
	hubMux := http.NewServeMux()
	hubMux.HandleFunc("/api/v1/auth/me", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "user-init-transient"})
	})
	hubMux.HandleFunc("/api/v1/users/me/messages/stream", func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		if n == 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"code":"unavailable","message":"temporary hub outage"}}`))
			return
		}
		flusher := w.(http.Flusher)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher.Flush()
		_, _ = fmt.Fprintf(w, "event: message\ndata: {\"id\":\"m-after-503\",\"projectId\":\"p1\",\"sender\":\"agent:a\",\"senderId\":\"a1\",\"recipient\":\"user:user-init-transient\",\"recipientId\":\"user-init-transient\",\"msg\":\"recovered\",\"type\":\"instruction\",\"conversationId\":\"c1\",\"cursor\":\"cur-503\",\"attachments\":[{\"id\":\"att-9\",\"name\":\"report.txt\",\"mime\":\"text/plain\",\"size\":42}],\"createdAt\":\"2026-11-30T00:00:00Z\"}\n\n")
		flusher.Flush()
		<-r.Context().Done()
	})
	hubTS := httptest.NewServer(hubMux)
	defer hubTS.Close()

	backend := NewBackend(BackendOptions{
		HubBaseURL: hubTS.URL,
		Transport:  hubTS.Client().Transport,
		Version:    "test-r2",
		ExperimentChecker: func(_ context.Context, _ Credential, _ string) (bool, error) {
			return true, nil
		},
		DisableTransportAuth: true,
	})
	srv, err := New(Options{Version: "test-r2", Backend: backend, StreamWait: 5 * time.Second})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	mcpTS := httptest.NewServer(srv.Handler())
	defer mcpTS.Close()

	body := `{"jsonrpc":"2.0","id":"init-503","method":"events/stream","params":{"name":"inbox.message.created"}}`
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, mcpTS.URL+"/mcp", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Authorization", "Bearer scion_pat_init_transient")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /mcp: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	frames := make(chan sseRPCMessage, 16)
	go readSSEJSONRPCFrames(resp.Body, frames)

	// 1. Initial active(truncated: false, cursor: null)
	fr1 := <-frames
	if fr1.Method != "notifications/events/active" {
		t.Fatalf("frame 1: got %q, want notifications/events/active", fr1.Method)
	}
	var active1 map[string]any
	if err := json.Unmarshal(fr1.Params, &active1); err != nil {
		t.Fatalf("frame 1 unmarshal: %v", err)
	}
	if active1["cursor"] != nil || active1["truncated"] != false {
		t.Fatalf("frame 1: got %v, want cursor=null truncated=false", active1)
	}

	// 2. Non-terminal error from initial 503
	fr2 := <-frames
	if fr2.Method != "notifications/events/error" {
		t.Fatalf("frame 2: got %q, want notifications/events/error", fr2.Method)
	}

	// 3. Reconnect active(truncated: true, cursor: null)
	fr3 := <-frames
	if fr3.Method != "notifications/events/active" {
		t.Fatalf("frame 3: got %q, want notifications/events/active", fr3.Method)
	}
	var active3 map[string]any
	if err := json.Unmarshal(fr3.Params, &active3); err != nil {
		t.Fatalf("frame 3 unmarshal: %v", err)
	}
	if v, ok := active3["cursor"]; !ok || v != nil {
		t.Fatalf("frame 3: cursor = %#v (present=%v), want null", v, ok)
	}
	if active3["truncated"] != true {
		t.Fatalf("frame 3: truncated = %#v, want true", active3["truncated"])
	}

	// 4. Event with projected attachment uri + content_type
	fr4 := <-frames
	if fr4.Method != "notifications/events/event" {
		t.Fatalf("frame 4: got %q, want notifications/events/event", fr4.Method)
	}
	var occ EventOccurrence
	if err := json.Unmarshal(fr4.Params, &occ); err != nil {
		t.Fatalf("frame 4 unmarshal: %v", err)
	}
	if occ.Data.Text != "recovered" {
		t.Fatalf("frame 4: text = %q, want recovered", occ.Data.Text)
	}
	if len(occ.Data.Attachments) != 1 {
		t.Fatalf("frame 4: attachments = %#v, want 1", occ.Data.Attachments)
	}
	att := occ.Data.Attachments[0]
	if att.Name != "report.txt" || att.URI != "scion://attachment/att-9" || att.ContentType != "text/plain" {
		t.Fatalf("frame 4: attachment = %+v, want {Name:report.txt URI:scion://attachment/att-9 ContentType:text/plain}", att)
	}
}

// TestInboxEvents_StreamReconnect404TerminatesWithEventKind verifies O3:
// a 404 on inbox-stream reconnect emits notifications/events/terminated with
// data.kind == "event" (not "conversation").
func TestInboxEvents_StreamReconnect404TerminatesWithEventKind(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	var attempts atomic.Int32
	hubMux := http.NewServeMux()
	hubMux.HandleFunc("/api/v1/auth/me", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "user-404-kind"})
	})
	hubMux.HandleFunc("/api/v1/users/me/messages/stream", func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		if n == 1 {
			flusher := w.(http.Flusher)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			flusher.Flush()
			_, _ = fmt.Fprintf(w, "event: timeout\ndata: {}\n\n")
			flusher.Flush()
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":{"code":"not_found","message":"experiment disabled"}}`))
	})
	hubTS := httptest.NewServer(hubMux)
	defer hubTS.Close()

	backend := NewBackend(BackendOptions{
		HubBaseURL: hubTS.URL,
		Transport:  hubTS.Client().Transport,
		Version:    "test-o3",
		ExperimentChecker: func(_ context.Context, _ Credential, _ string) (bool, error) {
			return true, nil
		},
		DisableTransportAuth: true,
	})
	srv, err := New(Options{Version: "test-o3", Backend: backend, StreamWait: 5 * time.Second})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	mcpTS := httptest.NewServer(srv.Handler())
	defer mcpTS.Close()

	body := `{"jsonrpc":"2.0","id":"reconn-404","method":"events/stream","params":{"name":"inbox.message.created"}}`
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, mcpTS.URL+"/mcp", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Authorization", "Bearer scion_pat_404_kind")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /mcp: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	frames := make(chan sseRPCMessage, 16)
	go readSSEJSONRPCFrames(resp.Body, frames)

	fr1 := <-frames
	if fr1.Method != "notifications/events/active" {
		t.Fatalf("frame 1: got %q, want notifications/events/active", fr1.Method)
	}
	fr2 := <-frames
	if fr2.Method != "notifications/events/terminated" {
		t.Fatalf("frame 2: got %q, want notifications/events/terminated", fr2.Method)
	}
	var term map[string]any
	if err := json.Unmarshal(fr2.Params, &term); err != nil {
		t.Fatalf("frame 2 unmarshal: %v", err)
	}
	errObj, _ := term["error"].(map[string]any)
	data, _ := errObj["data"].(map[string]any)
	if got, _ := data["kind"].(string); got != "event" {
		t.Fatalf("terminated error.data.kind = %q, want %q (params=%v)", got, "event", term)
	}
}

func TestEventsList_InboxDeliveryPushOnly(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	hubMux := http.NewServeMux()
	hubMux.HandleFunc("/api/v1/auth/me", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":          "user-delivery",
			"email":       "delivery@example.com",
			"displayName": "Delivery User",
		})
	})
	hubMux.HandleFunc("/api/v1/users/me/messages/stream", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
	})
	hubTS := httptest.NewServer(hubMux)
	defer hubTS.Close()

	backend := NewBackend(BackendOptions{
		HubBaseURL: hubTS.URL,
		Transport:  hubTS.Client().Transport,
		Version:    "test-delivery",
		ExperimentChecker: func(_ context.Context, _ Credential, _ string) (bool, error) {
			return true, nil
		},
		DisableTransportAuth: true,
	})

	srv, err := New(Options{
		Version: "test-delivery",
		Backend: backend,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	mcpTS := httptest.NewServer(srv.Handler())
	defer mcpTS.Close()

	client := mcp.NewClient(&mcp.Implementation{Name: "delivery-test", Version: "0.1"}, nil)
	if err := mcp.AddSendingCustomMethod[*EventsListParams, *EventsListResult](client, "events/list"); err != nil {
		t.Fatalf("AddSendingCustomMethod(events/list): %v", err)
	}
	if err := mcp.AddSendingCustomMethod[*EventsPollParams, *EventsPollResult](client, "events/poll"); err != nil {
		t.Fatalf("AddSendingCustomMethod(events/poll): %v", err)
	}
	sess, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint: mcpTS.URL + "/mcp",
		HTTPClient: &http.Client{
			Transport: &staticHeaderTransport{
				base:    &http.Transport{DisableKeepAlives: true},
				headers: map[string]string{"Authorization": "Bearer scion_pat_delivery"},
			},
		},
	}, nil)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer func() { _ = sess.Close() }()

	listRes, err := mcp.CallCustomMethod[*EventsListParams, *EventsListResult](ctx, sess, "events/list", &EventsListParams{})
	if err != nil {
		t.Fatalf("events/list: %v", err)
	}

	byName := make(map[string]EventDefinition, len(listRes.Events))
	for _, ev := range listRes.Events {
		byName[ev.Name] = ev
	}

	convDef, ok := byName[EventNameConversationMessageCreated]
	if !ok {
		t.Fatalf("events/list missing %q: %+v", EventNameConversationMessageCreated, listRes.Events)
	}
	if !slices.Equal(convDef.Delivery, []string{"poll", "push"}) {
		t.Fatalf("%s delivery = %v, want [poll push]", EventNameConversationMessageCreated, convDef.Delivery)
	}

	inboxDef, ok := byName[EventNameInboxMessageCreated]
	if !ok {
		t.Fatalf("events/list missing %q: %+v", EventNameInboxMessageCreated, listRes.Events)
	}
	if !slices.Equal(inboxDef.Delivery, []string{"push"}) {
		t.Fatalf("%s delivery = %v, want [push]", EventNameInboxMessageCreated, inboxDef.Delivery)
	}

	// Verify events/poll on inbox.message.created still returns an empty list with cursor: null.
	pollRes, err := mcp.CallCustomMethod[*EventsPollParams, *EventsPollResult](ctx, sess, "events/poll", &EventsPollParams{
		Name: EventNameInboxMessageCreated,
	})
	if err != nil {
		t.Fatalf("events/poll(inbox): %v", err)
	}
	if pollRes.ResultType != "complete" || len(pollRes.Events) != 0 || pollRes.Cursor != nil || pollRes.Truncated || pollRes.HasMore {
		t.Fatalf("unexpected inbox poll result: %+v", pollRes)
	}
}
