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
