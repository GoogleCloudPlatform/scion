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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestAuditM1_XForwardedForAllowlist(t *testing.T) {
	var mu sync.Mutex
	var gotHeaders http.Header

	fakeHub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotHeaders = r.Header.Clone()
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/v1/auth/me":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "u1", "email": "u1@example.com"})
		case strings.HasSuffix(r.URL.Path, "/agents"):
			_ = json.NewEncoder(w).Encode(map[string]any{"agents": []any{}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	backend := NewBackend(BackendOptions{
		HubBaseURL: "http://in-process",
		Transport:  &InProcessTransport{Handler: fakeHub},
		Version:    "test-m1",
		ExperimentChecker: func(_ context.Context, _ Credential, _ string) (bool, error) {
			return true, nil
		},
		DisableTransportAuth: true,
	})
	var logBuf syncBuffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	srv, err := New(Options{Backend: backend, Logger: logger})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	callBody := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_agents","arguments":{"project":"11111111-1111-1111-1111-111111111111"}}}`
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(callBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer scion_pat_valid")
	req.Header.Add("X-Forwarded-For", "198.51.100.7, 10.0.0.1")
	req.Header.Set("Cookie", "session=secret")
	req.Header.Set("X-Goog-Iap-Jwt-Assertion", "iap-jwt")
	req.Header.Set("X-Untrusted", "drop-me")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d (%s), want 200", resp.StatusCode, string(body))
	}

	mu.Lock()
	h := gotHeaders
	mu.Unlock()

	xff := h.Values("X-Forwarded-For")
	if len(xff) != 1 || xff[0] != "198.51.100.7, 10.0.0.1" {
		t.Fatalf("X-Forwarded-For forwarded to Hub = %q, want [%q]", xff, "198.51.100.7, 10.0.0.1")
	}
	if h.Get("Cookie") != "" {
		t.Fatalf("Cookie leaked: %q", h.Get("Cookie"))
	}
	if h.Get("X-Goog-Iap-Jwt-Assertion") != "" {
		t.Fatalf("X-Goog-Iap-Jwt-Assertion leaked: %q", h.Get("X-Goog-Iap-Jwt-Assertion"))
	}
	if h.Get("X-Untrusted") != "" {
		t.Fatalf("X-Untrusted leaked: %q", h.Get("X-Untrusted"))
	}
}

func TestAuditL1_NoRedirectsAndDotSegmentRejection(t *testing.T) {
	t.Run("backend_does_not_follow_redirects", func(t *testing.T) {
		var redirectTargetHit atomic.Bool
		fakeHub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/v1/redirect-target" {
				redirectTargetHit.Store(true)
				w.WriteHeader(http.StatusOK)
				return
			}
			http.Redirect(w, r, "/api/v1/redirect-target", http.StatusFound)
		})

		backend := NewBackend(BackendOptions{
			HubBaseURL:           "http://in-process",
			Transport:            &InProcessTransport{Handler: fakeHub},
			DisableTransportAuth: true,
		})
		_, err := backend.ListAgents(context.Background(), Credential{Bearer: "scion_pat_x"}, "11111111-1111-1111-1111-111111111111")
		if err == nil {
			t.Fatal("expected error when Hub responds with 302 redirect")
		}
		if redirectTargetHit.Load() {
			t.Fatal("backend http.Client followed a redirect from the Hub")
		}
	})

	t.Run("dot_segments_rejected", func(t *testing.T) {
		var hubTouched atomic.Bool
		fakeHub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/api/v1/auth/me" {
				_ = json.NewEncoder(w).Encode(map[string]any{"id": "u1", "email": "u1@example.com"})
				return
			}
			hubTouched.Store(true)
			w.WriteHeader(http.StatusOK)
		})

		backend := NewBackend(BackendOptions{
			HubBaseURL: "http://in-process",
			Transport:  &InProcessTransport{Handler: fakeHub},
			ExperimentChecker: func(_ context.Context, _ Credential, _ string) (bool, error) {
				return true, nil
			},
			DisableTransportAuth: true,
		})
		srv, err := New(Options{Backend: backend})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		ts := httptest.NewServer(srv.Handler())
		defer ts.Close()

		ctx := context.Background()
		cl := mcp.NewClient(&mcp.Implementation{Name: "l1-test", Version: "1.0"}, nil)
		sess, err := cl.Connect(ctx, &mcp.StreamableClientTransport{
			Endpoint: ts.URL + "/mcp",
			HTTPClient: &http.Client{
				Transport: &staticHeaderTransport{
					base:    &http.Transport{DisableKeepAlives: true},
					headers: map[string]string{"Authorization": "Bearer scion_pat_l1"},
				},
			},
		}, nil)
		if err != nil {
			t.Fatalf("Connect: %v", err)
		}
		defer func() { _ = sess.Close() }()

		badCalls := []struct {
			name string
			args map[string]any
		}{
			{"list_agents", map[string]any{"project": ".."}},
			{"list_agents", map[string]any{"project": "."}},
			{"list_agents", map[string]any{"project": ""}},
			{"send_message", map[string]any{"project": "11111111-1111-1111-1111-111111111111", "agent": "..", "text": "hi"}},
			{"send_message", map[string]any{"project": "..", "agent": "echo-t", "text": "hi"}},
			{"send_message", map[string]any{"conversation_id": "..", "text": "hi"}},
			{"list_conversations", map[string]any{"project": ".."}},
			{"read_messages", map[string]any{"conversation_id": ".."}},
			{"read_messages", map[string]any{"conversation_id": "."}},
			{"wait_for_messages", map[string]any{"conversation_id": ".."}},
		}
		for _, tc := range badCalls {
			res, err := sess.CallTool(ctx, &mcp.CallToolParams{Name: tc.name, Arguments: tc.args})
			if err != nil {
				t.Fatalf("%s(%v) protocol error: %v", tc.name, tc.args, err)
			}
			if !res.IsError {
				t.Fatalf("%s(%v): expected tool error for dot/empty segment, got success", tc.name, tc.args)
			}
		}

		for _, badURI := range []string{
			"scion://conversations/..",
			"scion://conversations/.",
			"scion://conversations/conv-1/messages/..",
			"scion://conversations/../messages/msg-1",
		} {
			if _, err := sess.ReadResource(ctx, &mcp.ReadResourceParams{URI: badURI}); err == nil {
				t.Fatalf("ReadResource(%q): expected error for dot segment", badURI)
			}
		}

		if hubTouched.Load() {
			t.Fatal("dot-segment inputs reached the Hub backend")
		}
	})
}

func TestAuditL2_PrincipalCacheBoundedByLiveEntries(t *testing.T) {
	const capLimit = 16
	cache := newPrincipalCacheWithCap(time.Minute, capLimit)
	now := time.Now()

	for i := 0; i < capLimit*4; i++ {
		key := fmt.Sprintf("cred-hash-%d", i)
		cache.set(key, Principal{ID: fmt.Sprintf("user-%d", i)}, now)
		if got := cache.len(); got > capLimit {
			t.Fatalf("after insert %d: cache.len() = %d, exceeds cap %d", i, got, capLimit)
		}
	}
	if got := cache.len(); got != capLimit {
		t.Fatalf("final cache.len() = %d, want %d", got, capLimit)
	}

	// Updating an existing key must not grow past capLimit.
	existing := fmt.Sprintf("cred-hash-%d", capLimit*4-1)
	cache.set(existing, Principal{ID: "updated"}, now)
	if got := cache.len(); got != capLimit {
		t.Fatalf("after update: cache.len() = %d, want %d", got, capLimit)
	}
	if p, ok := cache.get(existing, now); !ok || p.ID != "updated" {
		t.Fatalf("updated entry = (%+v, %v), want updated", p, ok)
	}
}

func TestStreamLimiter_CapAndRelease(t *testing.T) {
	lim := NewStreamLimiter(2)
	if lim.Max() != 2 {
		t.Fatalf("Max() = %d, want 2", lim.Max())
	}

	r1, ok := lim.Acquire("user-a")
	if !ok {
		t.Fatal("first Acquire failed")
	}
	r2, ok := lim.Acquire("user-a")
	if !ok {
		t.Fatal("second Acquire failed")
	}
	if _, ok := lim.Acquire("user-a"); ok {
		t.Fatal("third Acquire for user-a should have been capped")
	}
	// Different principal has its own cap.
	rB, ok := lim.Acquire("user-b")
	if !ok {
		t.Fatal("Acquire for user-b should succeed independently")
	}
	rB()

	// Release is idempotent.
	r1()
	r1()
	if lim.Active("user-a") != 1 {
		t.Fatalf("Active(user-a) = %d, want 1", lim.Active("user-a"))
	}
	r3, ok := lim.Acquire("user-a")
	if !ok {
		t.Fatal("Acquire after release should succeed")
	}
	r2()
	r3()
	if lim.Active("user-a") != 0 {
		t.Fatalf("Active(user-a) = %d, want 0", lim.Active("user-a"))
	}
}

func TestWaitForMessages_ClientDisconnectCancelsHubWatch(t *testing.T) {
	watchStarted := make(chan struct{})
	watchCancelled := make(chan struct{})

	fakeHub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/auth/me" {
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "u-cancel", "email": "cancel@example.com"})
			return
		}
		if strings.HasSuffix(r.URL.Path, "/watch") {
			close(watchStarted)
			<-r.Context().Done()
			close(watchCancelled)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})

	backend := NewBackend(BackendOptions{
		HubBaseURL: "http://in-process",
		Transport:  &InProcessTransport{Handler: fakeHub},
		ExperimentChecker: func(_ context.Context, _ Credential, _ string) (bool, error) {
			return true, nil
		},
		DisableTransportAuth: true,
	})
	srv, err := New(Options{Backend: backend, MaxStreamsPerPrincipal: 2})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	reqCtx, cancel := context.WithCancel(context.Background())
	callBody := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"wait_for_messages","arguments":{"conversation_id":"conv-cancel","timeout_seconds":30}}}`
	req, _ := http.NewRequestWithContext(reqCtx, http.MethodPost, ts.URL+"/mcp", strings.NewReader(callBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer scion_pat_cancel")

	done := make(chan error, 1)
	go func() {
		resp, err := http.DefaultClient.Do(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		done <- err
	}()

	select {
	case <-watchStarted:
	case <-time.After(3 * time.Second):
		cancel()
		t.Fatal("Hub /watch was not invoked")
	}

	// Simulate client disconnect.
	cancel()

	select {
	case <-watchCancelled:
	case <-time.After(3 * time.Second):
		t.Fatal("Hub /watch context was not cancelled on client disconnect")
	}

	if err := <-done; err == nil {
		t.Error("expected HTTP client error after request cancellation")
	}
	// Wait briefly for deferred stream release to run.
	deadline := time.Now().Add(2 * time.Second)
	for srv.streams.Active("u-cancel") != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := srv.streams.Active("u-cancel"); got != 0 {
		t.Fatalf("stream slot not released after disconnect: active=%d", got)
	}
}

type visitorMockBackend struct {
	HubBackend
	principal Principal
}

func (m *visitorMockBackend) Me(_ context.Context, _ Credential) (Principal, error) {
	return m.principal, nil
}

func (m *visitorMockBackend) ExperimentEnabled(_ context.Context, _ Credential, _ string) (bool, error) {
	return true, nil
}

func TestListConversations_VisitorNotAvailable(t *testing.T) {
	t.Run("principal_kind_visitor", func(t *testing.T) {
		srv, err := New(Options{
			Backend: &visitorMockBackend{
				principal: Principal{Kind: "visitor", ID: "vis-1", Email: "vis@partner.example"},
			},
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		ts := httptest.NewServer(srv.Handler())
		defer ts.Close()

		ctx := context.Background()
		cl := mcp.NewClient(&mcp.Implementation{Name: "vis-test", Version: "1.0"}, nil)
		sess, err := cl.Connect(ctx, &mcp.StreamableClientTransport{
			Endpoint: ts.URL + "/mcp",
			HTTPClient: &http.Client{
				Transport: &staticHeaderTransport{
					base:    &http.Transport{DisableKeepAlives: true},
					headers: map[string]string{HeaderFederationToken: "fed-visitor-jwt"},
				},
			},
		}, nil)
		if err != nil {
			t.Fatalf("Connect: %v", err)
		}
		defer func() { _ = sess.Close() }()

		res, err := sess.CallTool(ctx, &mcp.CallToolParams{Name: "list_conversations", Arguments: map[string]any{}})
		if err != nil {
			t.Fatalf("CallTool: %v", err)
		}
		if res.IsError {
			t.Fatalf("expected structured not_available result, got tool error: %+v", res.Content)
		}
		var out ListConversationsOutput
		if err := json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &out); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if !out.NotAvailable || !strings.Contains(strings.ToLower(out.Reason), "visitor") {
			t.Fatalf("got %+v, want NotAvailable=true with visitor reason", out)
		}
	})

	t.Run("hub_visitor_403_fallback", func(t *testing.T) {
		fakeHub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/api/v1/auth/me" {
				_ = json.NewEncoder(w).Encode(map[string]any{"id": "vis-2", "email": "vis2@partner.example"})
				return
			}
			if r.URL.Path == "/api/v1/conversations" {
				w.WriteHeader(http.StatusForbidden)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"error": map[string]any{
						"code":    "forbidden",
						"message": "project visitor credentials are not permitted on this route",
					},
				})
				return
			}
			w.WriteHeader(http.StatusNotFound)
		})
		backend := NewBackend(BackendOptions{
			HubBaseURL: "http://in-process",
			Transport:  &InProcessTransport{Handler: fakeHub},
			ExperimentChecker: func(_ context.Context, _ Credential, _ string) (bool, error) {
				return true, nil
			},
			DisableTransportAuth: true,
		})
		srv, err := New(Options{Backend: backend})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		ts := httptest.NewServer(srv.Handler())
		defer ts.Close()

		ctx := context.Background()
		cl := mcp.NewClient(&mcp.Implementation{Name: "vis-403-test", Version: "1.0"}, nil)
		sess, err := cl.Connect(ctx, &mcp.StreamableClientTransport{
			Endpoint: ts.URL + "/mcp",
			HTTPClient: &http.Client{
				Transport: &staticHeaderTransport{
					base:    &http.Transport{DisableKeepAlives: true},
					headers: map[string]string{HeaderFederationToken: "fed-visitor-jwt-2"},
				},
			},
		}, nil)
		if err != nil {
			t.Fatalf("Connect: %v", err)
		}
		defer func() { _ = sess.Close() }()

		res, err := sess.CallTool(ctx, &mcp.CallToolParams{Name: "list_conversations", Arguments: map[string]any{}})
		if err != nil {
			t.Fatalf("CallTool: %v", err)
		}
		if res.IsError {
			t.Fatalf("expected structured not_available result on visitor 403, got error: %+v", res.Content)
		}
		var out ListConversationsOutput
		if err := json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &out); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if !out.NotAvailable {
			t.Fatalf("got %+v, want NotAvailable=true", out)
		}
	})
}

func TestSendMessage_TargetXORAndUnknownAgentCandidates(t *testing.T) {
	fakeHub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/v1/auth/me":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "u1", "email": "u1@example.com"})
		case strings.HasSuffix(r.URL.Path, "/agents/unknown-agent/message"):
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]any{"code": "not_found", "message": "agent not found"},
			})
		case strings.HasSuffix(r.URL.Path, "/agents"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"agents": []map[string]any{
					{"id": "ag-1", "slug": "echo-t", "name": "Echo T", "projectId": "11111111-1111-1111-1111-111111111111", "phase": "running"},
					{"id": "ag-2", "slug": "worker-2", "name": "Worker 2", "projectId": "11111111-1111-1111-1111-111111111111", "phase": "stopped"},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	backend := NewBackend(BackendOptions{
		HubBaseURL: "http://in-process",
		Transport:  &InProcessTransport{Handler: fakeHub},
		ExperimentChecker: func(_ context.Context, _ Credential, _ string) (bool, error) {
			return true, nil
		},
		DisableTransportAuth: true,
	})
	var logBuf syncBuffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	srv, err := New(Options{Backend: backend, Logger: logger})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	ctx := context.Background()
	cl := mcp.NewClient(&mcp.Implementation{Name: "xor-test", Version: "1.0"}, nil)
	sess, err := cl.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint: ts.URL + "/mcp",
		HTTPClient: &http.Client{
			Transport: &staticHeaderTransport{
				base:    &http.Transport{DisableKeepAlives: true},
				headers: map[string]string{"Authorization": "Bearer scion_pat_xor"},
			},
		},
	}, nil)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer func() { _ = sess.Close() }()

	// Both target forms -> error.
	res, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name: "send_message",
		Arguments: map[string]any{
			"project":         "11111111-1111-1111-1111-111111111111",
			"agent":           "echo-t",
			"conversation_id": "conv-1",
			"text":            "hi",
		},
	})
	if err != nil || !res.IsError {
		t.Fatalf("both targets: err=%v isError=%v, want tool error", err, res != nil && res.IsError)
	}

	// Neither target form -> error.
	res, err = sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "send_message",
		Arguments: map[string]any{"text": "hi"},
	})
	if err != nil || !res.IsError {
		t.Fatalf("neither target: err=%v isError=%v, want tool error", err, res != nil && res.IsError)
	}

	// Unknown agent -> includes candidate list from list_agents (§4.4).
	res, err = sess.CallTool(ctx, &mcp.CallToolParams{
		Name: "send_message",
		Arguments: map[string]any{
			"project": "11111111-1111-1111-1111-111111111111",
			"agent":   "unknown-agent",
			"text":    "hi",
		},
	})
	if err != nil || !res.IsError {
		t.Fatalf("unknown agent: err=%v res=%+v, want tool error", err, res)
	}
	msg := res.Content[0].(*mcp.TextContent).Text
	if !strings.Contains(msg, "echo-t") || !strings.Contains(msg, "worker-2") {
		t.Fatalf("expected candidate agents in error message, got: %q", msg)
	}
	// Stop the server so all handler/session-disconnect log writes finish
	// before inspecting logBuf under -race.
	_ = sess.Close()
	ts.Close()
	// Audit log must preserve hub_status=404 even when wrapped with candidate hint.
	if logText := logBuf.String(); !strings.Contains(logText, `"hub_status":404`) {
		t.Fatalf("expected audit log to record hub_status:404 for unknown agent, got:\n%s", logText)
	}
}

func TestServerOptions_DefaultsAndValidation(t *testing.T) {
	backend := NewBackend(BackendOptions{DisableTransportAuth: true})

	srv, err := New(Options{Backend: backend})
	if err != nil {
		t.Fatalf("New default: %v", err)
	}
	if srv.opts.MaxStreamsPerPrincipal != DefaultMaxStreamsPerPrincipal {
		t.Fatalf("MaxStreamsPerPrincipal = %d, want %d", srv.opts.MaxStreamsPerPrincipal, DefaultMaxStreamsPerPrincipal)
	}
	if srv.opts.StreamWait != DefaultStreamWait {
		t.Fatalf("StreamWait = %s, want %s", srv.opts.StreamWait, DefaultStreamWait)
	}

	if _, err := New(Options{Backend: backend, MaxStreamsPerPrincipal: -1}); err == nil {
		t.Fatal("expected error for negative MaxStreamsPerPrincipal")
	}
	if _, err := New(Options{Backend: backend, StreamWait: -time.Second}); err == nil {
		t.Fatal("expected error for negative StreamWait")
	}
	if _, err := New(Options{Backend: backend, StreamWait: MaxStreamWait + time.Second}); err == nil {
		t.Fatal("expected error for StreamWait exceeding Hub 55s maximum")
	}
	if _, err := New(Options{Backend: backend, StreamWait: MaxStreamWait}); err != nil {
		t.Fatalf("StreamWait at 55s maximum should be accepted, got: %v", err)
	}

	// Verify AcquireStream returns *jsonrpc.Error with CodeResourceExhausted (-32025).
	srv1, err := New(Options{Backend: backend, MaxStreamsPerPrincipal: 1})
	if err != nil {
		t.Fatalf("New(cap=1): %v", err)
	}
	rel, err := srv1.AcquireStream("p1")
	if err != nil {
		t.Fatalf("first AcquireStream: %v", err)
	}
	defer rel()
	_, err = srv1.AcquireStream("p1")
	var jErr *jsonrpc.Error
	if !errors.As(err, &jErr) || jErr.Code != CodeResourceExhausted {
		t.Fatalf("capped AcquireStream err = %v, want *jsonrpc.Error code %d", err, CodeResourceExhausted)
	}
}

func TestMessageDTO_Hardening(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	raw := &hubclient.Message{
		ID:                    "msg-42",
		ConversationID:        "conv-9",
		Sender:                "visitor:bob@partner.example",
		SenderID:              "u-bob",
		Recipient:             "agent:echo-t",
		Msg:                   "untrusted payload",
		CreatedAt:             now,
		DispatchFailureReason: strPtr("internal-secret-reason"),
	}
	dto := projectHubMessageDTO(raw, "conv-9")
	if dto.Sender.Kind != "user" {
		t.Fatalf("Sender.Kind = %q, want user", dto.Sender.Kind)
	}
	if dto.ResourceURI != "scion://conversations/conv-9/messages/msg-42" {
		t.Fatalf("ResourceURI = %q", dto.ResourceURI)
	}
	b, err := json.Marshal(dto)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(b), "internal-secret-reason") {
		t.Fatalf("raw internal store field leaked into MessageDTO JSON: %s", string(b))
	}
}

func strPtr(s string) *string { return &s }

// TestServer_ShutdownBoundedWhenShutdownContextHasNoDeadline covers R3:
// when ShutdownContext returns an un-deadlined context (default config with
// no shutdown_grace) and an in-flight handler blocks without observing ctx,
// Serve must still bound httpSrv.Shutdown by ShutdownTimeout.
func TestServer_ShutdownBoundedWhenShutdownContextHasNoDeadline(t *testing.T) {
	reqEntered := make(chan struct{})
	releaseHandler := make(chan struct{})
	defer close(releaseHandler)

	fakeHub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/auth/me" {
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "u-r3", "email": "r3@example.com"})
			return
		}
		if strings.HasSuffix(r.URL.Path, "/agents") {
			close(reqEntered)
			<-releaseHandler
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})

	backend := NewBackend(BackendOptions{
		HubBaseURL: "http://in-process",
		Transport:  &InProcessTransport{Handler: fakeHub},
		ExperimentChecker: func(_ context.Context, _ Credential, _ string) (bool, error) {
			return true, nil
		},
		DisableTransportAuth: true,
	})
	srv, err := New(Options{
		Backend:         backend,
		ShutdownTimeout: 150 * time.Millisecond,
		// No deadline — matches serverShutdownPlan.httpDrainContext when shutdown_grace is unset.
		ShutdownContext: func(parent context.Context) (context.Context, context.CancelFunc) {
			return parent, func() {}
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	srvCtx, srvCancel := context.WithCancel(context.Background())
	srvDone := make(chan error, 1)
	go func() { srvDone <- srv.Serve(srvCtx, ln) }()

	// Launch a blocking MCP request that ignores cancellation.
	reqBody := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_agents","arguments":{"project":"11111111-1111-1111-1111-111111111111"}}}`
	req, _ := http.NewRequest(http.MethodPost, "http://"+ln.Addr().String()+"/mcp", strings.NewReader(reqBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer scion_pat_r3")
	go func() {
		resp, err := http.DefaultClient.Do(req)
		if err == nil && resp != nil {
			_ = resp.Body.Close()
		}
	}()

	select {
	case <-reqEntered:
	case <-time.After(3 * time.Second):
		srvCancel()
		t.Fatal("blocking handler was not reached")
	}

	start := time.Now()
	srvCancel()
	select {
	case err := <-srvDone:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Serve err = %v, want context.DeadlineExceeded", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("R3 regression: Serve hung indefinitely when ShutdownContext had no deadline")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("Serve took %s, expected ~150ms bound", elapsed)
	}
}

// TestWaitForMessages_CursorExpiredAndInvalidCursor covers O2:
// Hub 410 (ErrCursorExpired) restarts from head with truncated=true, and Hub
// 400 (ErrInvalidCursor) maps to JSON-RPC -32602.
func TestWaitForMessages_CursorExpiredAndInvalidCursor(t *testing.T) {
	fakeHub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/auth/me" {
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "u-cur", "email": "cur@example.com"})
			return
		}
		if strings.HasSuffix(r.URL.Path, "/watch") {
			cur := r.URL.Query().Get("cursor")
			switch cur {
			case "expired-cursor":
				w.WriteHeader(http.StatusGone)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"error": map[string]any{"code": "cursor_expired", "message": "cursor ahead of head"},
				})
				return
			case "bad-cursor":
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"error": map[string]any{"code": "invalid_cursor", "message": "malformed cursor"},
				})
				return
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"events":     []any{},
					"nextCursor": "v1.conv-1.99",
					"hasMore":    false,
					"truncated":  false,
					"timedOut":   false,
				})
				return
			}
		}
		w.WriteHeader(http.StatusNotFound)
	})

	backend := NewBackend(BackendOptions{
		HubBaseURL: "http://in-process",
		Transport:  &InProcessTransport{Handler: fakeHub},
		ExperimentChecker: func(_ context.Context, _ Credential, _ string) (bool, error) {
			return true, nil
		},
		DisableTransportAuth: true,
	})
	var logBuf syncBuffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	srv, err := New(Options{Backend: backend, Logger: logger})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	ctx := context.Background()
	cl := mcp.NewClient(&mcp.Implementation{Name: "cur-test", Version: "1.0"}, nil)
	sess, err := cl.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint: ts.URL + "/mcp",
		HTTPClient: &http.Client{
			Transport: &staticHeaderTransport{
				base:    &http.Transport{DisableKeepAlives: true},
				headers: map[string]string{"Authorization": "Bearer scion_pat_cur"},
			},
		},
	}, nil)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer func() { _ = sess.Close() }()

	// 1. 410 cursor_expired -> truncated: true + restarted head next_cursor.
	res, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name: "wait_for_messages",
		Arguments: map[string]any{
			"conversation_id": "conv-1",
			"cursor":          "expired-cursor",
			"timeout_seconds": 5,
		},
	})
	if err != nil || res.IsError {
		t.Fatalf("expired cursor wait failed: err=%v res=%+v", err, res)
	}
	var out WaitForMessagesOutput
	if err := json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !out.Truncated || out.NextCursor != "v1.conv-1.99" {
		t.Fatalf("expired cursor result = %+v, want Truncated=true NextCursor=v1.conv-1.99", out)
	}

	// 2. 400 invalid_cursor -> JSON-RPC -32602.
	_, err = sess.CallTool(ctx, &mcp.CallToolParams{
		Name: "wait_for_messages",
		Arguments: map[string]any{
			"conversation_id": "conv-1",
			"cursor":          "bad-cursor",
			"timeout_seconds": 5,
		},
	})
	var rpcErr *jsonrpc.Error
	if !errors.As(err, &rpcErr) || rpcErr.Code != jsonrpc.CodeInvalidParams {
		t.Fatalf("invalid cursor err = %v, want JSON-RPC %d", err, jsonrpc.CodeInvalidParams)
	}
}

// TestWaitForMessages_ShutdownBeforeAndDuringHeadCapture verifies O1: even when
// graceful shutdown is already active before handleWaitForMessages begins or
// triggers while the call-start head capture is in flight, wait_for_messages
// without a cursor still returns the captured head cursor (never "") — and if
// head capture itself fails, it returns a tool error rather than NextCursor="".
func TestWaitForMessages_ShutdownBeforeAndDuringHeadCapture(t *testing.T) {
	t.Run("shutdown_during_head_capture_still_returns_head_cursor", func(t *testing.T) {
		headEntered := make(chan struct{})
		releaseHead := make(chan struct{})

		fakeHub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.URL.Path == "/api/v1/auth/me":
				_ = json.NewEncoder(w).Encode(map[string]any{"id": "u-o1", "email": "o1@example.com"})
			case strings.HasSuffix(r.URL.Path, "/watch"):
				if r.URL.Query().Get("wait") == "0s" || r.URL.Query().Get("wait") == "0" {
					close(headEntered)
					<-releaseHead
					_ = json.NewEncoder(w).Encode(map[string]any{
						"events":     []any{},
						"nextCursor": "v1.conv-o1.7",
						"timedOut":   false,
					})
					return
				}
				t.Errorf("unexpected blocking /watch after shutdown began")
				w.WriteHeader(http.StatusServiceUnavailable)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})

		backend := NewBackend(BackendOptions{
			HubBaseURL: "http://in-process",
			Transport:  &InProcessTransport{Handler: fakeHub},
			ExperimentChecker: func(_ context.Context, _ Credential, _ string) (bool, error) {
				return true, nil
			},
			DisableTransportAuth: true,
		})
		srv, err := New(Options{Backend: backend, MaxStreamsPerPrincipal: 2})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		ts := httptest.NewServer(srv.Handler())
		defer ts.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		cl := mcp.NewClient(&mcp.Implementation{Name: "o1-client", Version: "1.0"}, nil)
		sess, err := cl.Connect(ctx, &mcp.StreamableClientTransport{
			Endpoint: ts.URL + "/mcp",
			HTTPClient: &http.Client{
				Transport: &staticHeaderTransport{
					base:    &http.Transport{DisableKeepAlives: true},
					headers: map[string]string{"Authorization": "Bearer scion_pat_o1"},
				},
			},
		}, nil)
		if err != nil {
			t.Fatalf("Connect: %v", err)
		}
		defer func() { _ = sess.Close() }()

		type callRes struct {
			res *mcp.CallToolResult
			err error
		}
		done := make(chan callRes, 1)
		go func() {
			res, err := sess.CallTool(ctx, &mcp.CallToolParams{
				Name: "wait_for_messages",
				Arguments: map[string]any{
					"conversation_id": "conv-o1",
					"timeout_seconds": 30,
				},
			})
			done <- callRes{res: res, err: err}
		}()

		select {
		case <-headEntered:
		case <-time.After(3 * time.Second):
			t.Fatal("head capture /watch did not start")
		}
		// Trigger MCP server shutdown WHILE head capture is in flight, then
		// let the immediate Hub /watch finish.
		srv.BeginShutdown()
		close(releaseHead)

		cr := <-done
		if cr.err != nil || cr.res == nil || cr.res.IsError {
			t.Fatalf("wait_for_messages failed: err=%v res=%+v", cr.err, cr.res)
		}
		var out WaitForMessagesOutput
		if err := json.Unmarshal([]byte(cr.res.Content[0].(*mcp.TextContent).Text), &out); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if !out.TimedOut || out.NextCursor != "v1.conv-o1.7" {
			t.Fatalf("got %+v, want TimedOut=true NextCursor=v1.conv-o1.7", out)
		}
	})

	t.Run("head_capture_failure_returns_tool_error_not_empty_cursor", func(t *testing.T) {
		fakeHub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/api/v1/auth/me" {
				_ = json.NewEncoder(w).Encode(map[string]any{"id": "u-o1b", "email": "o1b@example.com"})
				return
			}
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": "hub shutting down"}})
		})

		backend := NewBackend(BackendOptions{
			HubBaseURL: "http://in-process",
			Transport:  &InProcessTransport{Handler: fakeHub},
			ExperimentChecker: func(_ context.Context, _ Credential, _ string) (bool, error) {
				return true, nil
			},
			DisableTransportAuth: true,
		})
		srv, err := New(Options{Backend: backend, MaxStreamsPerPrincipal: 2})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		ts := httptest.NewServer(srv.Handler())
		defer ts.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		cl := mcp.NewClient(&mcp.Implementation{Name: "o1b-client", Version: "1.0"}, nil)
		sess, err := cl.Connect(ctx, &mcp.StreamableClientTransport{
			Endpoint: ts.URL + "/mcp",
			HTTPClient: &http.Client{
				Transport: &staticHeaderTransport{
					base:    &http.Transport{DisableKeepAlives: true},
					headers: map[string]string{"Authorization": "Bearer scion_pat_o1b"},
				},
			},
		}, nil)
		if err != nil {
			t.Fatalf("Connect: %v", err)
		}
		defer func() { _ = sess.Close() }()

		res, err := sess.CallTool(ctx, &mcp.CallToolParams{
			Name: "wait_for_messages",
			Arguments: map[string]any{
				"conversation_id": "conv-o1b",
				"timeout_seconds": 30,
			},
		})
		if err != nil {
			t.Fatalf("unexpected transport error: %v", err)
		}
		if res == nil || !res.IsError {
			t.Fatalf("expected tool error when head capture fails, got %+v", res)
		}
	})

	t.Run("head_capture_hub_shutdown_503_still_returns_tool_error", func(t *testing.T) {
		fakeHub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/api/v1/auth/me" {
				_ = json.NewEncoder(w).Encode(map[string]any{"id": "u-o1c", "email": "o1c@example.com"})
				return
			}
			w.Header().Set("Retry-After", "10")
			w.Header().Set("Connection", "close")
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]any{
					"code":    "unavailable",
					"message": "the server is shutting down; retry shortly",
				},
			})
		})

		backend := NewBackend(BackendOptions{
			HubBaseURL: "http://in-process",
			Transport:  &InProcessTransport{Handler: fakeHub},
			ExperimentChecker: func(_ context.Context, _ Credential, _ string) (bool, error) {
				return true, nil
			},
			DisableTransportAuth: true,
		})
		srv, err := New(Options{Backend: backend, MaxStreamsPerPrincipal: 2})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		ts := httptest.NewServer(srv.Handler())
		defer ts.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		cl := mcp.NewClient(&mcp.Implementation{Name: "o1c-client", Version: "1.0"}, nil)
		sess, err := cl.Connect(ctx, &mcp.StreamableClientTransport{
			Endpoint: ts.URL + "/mcp",
			HTTPClient: &http.Client{
				Transport: &staticHeaderTransport{
					base:    &http.Transport{DisableKeepAlives: true},
					headers: map[string]string{"Authorization": "Bearer scion_pat_o1c"},
				},
			},
		}, nil)
		if err != nil {
			t.Fatalf("Connect: %v", err)
		}
		defer func() { _ = sess.Close() }()

		res, err := sess.CallTool(ctx, &mcp.CallToolParams{
			Name: "wait_for_messages",
			Arguments: map[string]any{
				"conversation_id": "conv-o1c",
				"timeout_seconds": 30,
			},
		})
		if err != nil {
			t.Fatalf("unexpected transport error: %v", err)
		}
		if res == nil || !res.IsError {
			t.Fatalf("expected tool error when head capture gets Hub shutdown 503, got %+v", res)
		}
	})
}

// TestWaitForMessages_HubShuttingDownBetweenWatchCalls verifies that when the
// Hub begins shutting down between the call-start head-capture /watch and the
// blocking /watch (or when a standalone MCP server hits a draining Hub on its
// blocking /watch), wait_for_messages drains gracefully with the captured
// cursor and TimedOut=true — while non-shutdown 503s and other Hub errors still
// surface as tool errors.
func TestWaitForMessages_HubShuttingDownBetweenWatchCalls(t *testing.T) {
	t.Run("hub_shutdown_503_drains_gracefully", func(t *testing.T) {
		var blockingCalls atomic.Int32
		fakeHub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.URL.Path == "/api/v1/auth/me":
				_ = json.NewEncoder(w).Encode(map[string]any{"id": "u-shut", "email": "shut@example.com"})
			case strings.HasSuffix(r.URL.Path, "/watch"):
				if r.URL.Query().Get("wait") == "0s" || r.URL.Query().Get("wait") == "0" {
					_ = json.NewEncoder(w).Encode(map[string]any{
						"events":     []any{},
						"nextCursor": "v1.conv-shut.9",
						"timedOut":   false,
					})
					return
				}
				blockingCalls.Add(1)
				// Exact response contract emitted by pkg/hub/shutdown_state.go
				// (refuseDuringShutdown -> writeShuttingDownWithMessageID).
				w.Header().Set("Retry-After", "10")
				w.Header().Set("Connection", "close")
				w.WriteHeader(http.StatusServiceUnavailable)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"error": map[string]any{
						"code":    "unavailable",
						"message": "the server is shutting down; retry shortly",
					},
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})

		backend := NewBackend(BackendOptions{
			HubBaseURL: "http://in-process",
			Transport:  &InProcessTransport{Handler: fakeHub},
			ExperimentChecker: func(_ context.Context, _ Credential, _ string) (bool, error) {
				return true, nil
			},
			DisableTransportAuth: true,
		})
		srv, err := New(Options{Backend: backend, MaxStreamsPerPrincipal: 2})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		ts := httptest.NewServer(srv.Handler())
		defer ts.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		cl := mcp.NewClient(&mcp.Implementation{Name: "shut-client", Version: "1.0"}, nil)
		sess, err := cl.Connect(ctx, &mcp.StreamableClientTransport{
			Endpoint: ts.URL + "/mcp",
			HTTPClient: &http.Client{
				Transport: &staticHeaderTransport{
					base:    &http.Transport{DisableKeepAlives: true},
					headers: map[string]string{"Authorization": "Bearer scion_pat_shut"},
				},
			},
		}, nil)
		if err != nil {
			t.Fatalf("Connect: %v", err)
		}
		defer func() { _ = sess.Close() }()

		res, err := sess.CallTool(ctx, &mcp.CallToolParams{
			Name: "wait_for_messages",
			Arguments: map[string]any{
				"conversation_id": "conv-shut",
				"timeout_seconds": 30,
			},
		})
		if err != nil {
			t.Fatalf("unexpected transport error: %v", err)
		}
		if res == nil || res.IsError {
			t.Fatalf("expected graceful drain result on Hub shutdown 503, got tool error: %+v", res)
		}
		if blockingCalls.Load() != 1 {
			t.Fatalf("expected 1 blocking /watch call, got %d", blockingCalls.Load())
		}
		var out WaitForMessagesOutput
		if err := json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &out); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if len(out.Messages) != 0 || out.NextCursor != "v1.conv-shut.9" || !out.TimedOut || out.Truncated {
			t.Fatalf("got %+v, want empty Messages, NextCursor=v1.conv-shut.9, TimedOut=true, Truncated=false", out)
		}
	})

	nonShutdownCases := []struct {
		name        string
		status      int
		contentType string
		body        string
	}{
		{
			name:        "non_shutdown_503_unavailable_message",
			status:      http.StatusServiceUnavailable,
			contentType: "application/json",
			body:        `{"error":{"code":"unavailable","message":"hub services not available"}}`,
		},
		{
			name:        "non_shutdown_503_plain_text_proxy",
			status:      http.StatusServiceUnavailable,
			contentType: "text/plain",
			body:        "Service Unavailable",
		},
		{
			name:        "non_shutdown_503_other_code",
			status:      http.StatusServiceUnavailable,
			contentType: "application/json",
			body:        `{"error":{"code":"internal_error","message":"the server is shutting down; retry shortly"}}`,
		},
		{
			name:        "hub_500_internal_error",
			status:      http.StatusInternalServerError,
			contentType: "application/json",
			body:        `{"error":{"code":"internal_error","message":"database error"}}`,
		},
	}

	for _, tc := range nonShutdownCases {
		t.Run(tc.name, func(t *testing.T) {
			fakeHub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/api/v1/auth/me":
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(map[string]any{"id": "u-err", "email": "err@example.com"})
				case strings.HasSuffix(r.URL.Path, "/watch"):
					if r.URL.Query().Get("wait") == "0s" || r.URL.Query().Get("wait") == "0" {
						w.Header().Set("Content-Type", "application/json")
						_ = json.NewEncoder(w).Encode(map[string]any{
							"events":     []any{},
							"nextCursor": "v1.conv-err.3",
							"timedOut":   false,
						})
						return
					}
					w.Header().Set("Content-Type", tc.contentType)
					w.WriteHeader(tc.status)
					_, _ = w.Write([]byte(tc.body))
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			})

			backend := NewBackend(BackendOptions{
				HubBaseURL: "http://in-process",
				Transport:  &InProcessTransport{Handler: fakeHub},
				ExperimentChecker: func(_ context.Context, _ Credential, _ string) (bool, error) {
					return true, nil
				},
				DisableTransportAuth: true,
			})
			srv, err := New(Options{Backend: backend, MaxStreamsPerPrincipal: 2})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			ts := httptest.NewServer(srv.Handler())
			defer ts.Close()

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			cl := mcp.NewClient(&mcp.Implementation{Name: "err-client", Version: "1.0"}, nil)
			sess, err := cl.Connect(ctx, &mcp.StreamableClientTransport{
				Endpoint: ts.URL + "/mcp",
				HTTPClient: &http.Client{
					Transport: &staticHeaderTransport{
						base:    &http.Transport{DisableKeepAlives: true},
						headers: map[string]string{"Authorization": "Bearer scion_pat_err"},
					},
				},
			}, nil)
			if err != nil {
				t.Fatalf("Connect: %v", err)
			}
			defer func() { _ = sess.Close() }()

			res, err := sess.CallTool(ctx, &mcp.CallToolParams{
				Name: "wait_for_messages",
				Arguments: map[string]any{
					"conversation_id": "conv-err",
					"timeout_seconds": 30,
				},
			})
			if err != nil {
				t.Fatalf("unexpected transport error: %v", err)
			}
			if res == nil || !res.IsError {
				t.Fatalf("expected tool error for %s, got %+v", tc.name, res)
			}
		})
	}
}

// TestResources_ErrorCodeMapping covers the resource error-code nit:
// 400 -> -32602, 401 -> CodeResourceUnauthorized, 403 -> CodeResourceForbidden,
// 404 -> ResourceNotFoundError (-32002).
func TestResources_ErrorCodeMapping(t *testing.T) {
	fakeHub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/auth/me" {
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "u-res", "email": "res@example.com"})
			return
		}
		switch r.URL.Path {
		case "/api/v1/conversations/bad":
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": "bad_request", "message": "bad id"}})
		case "/api/v1/conversations/unauth":
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": "unauthorized", "message": "token expired"}})
		case "/api/v1/conversations/forbid":
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": "forbidden", "message": "missing inbox:read"}})
		default:
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": "not_found", "message": "not found"}})
		}
	})

	backend := NewBackend(BackendOptions{
		HubBaseURL: "http://in-process",
		Transport:  &InProcessTransport{Handler: fakeHub},
		ExperimentChecker: func(_ context.Context, _ Credential, _ string) (bool, error) {
			return true, nil
		},
		DisableTransportAuth: true,
	})
	var logBuf syncBuffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	srv, err := New(Options{Backend: backend, Logger: logger})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	ctx := context.Background()
	cl := mcp.NewClient(&mcp.Implementation{Name: "res-err-test", Version: "1.0"}, nil)
	sess, err := cl.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint: ts.URL + "/mcp",
		HTTPClient: &http.Client{
			Transport: &staticHeaderTransport{
				base:    &http.Transport{DisableKeepAlives: true},
				headers: map[string]string{"Authorization": "Bearer scion_pat_res"},
			},
		},
	}, nil)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer func() { _ = sess.Close() }()

	cases := []struct {
		uri      string
		wantCode int64
	}{
		{"scion://conversations/bad", jsonrpc.CodeInvalidParams},
		{"scion://conversations/unauth", CodeResourceUnauthorized},
		{"scion://conversations/forbid", CodeResourceForbidden},
		{"scion://conversations/missing", jsonrpc.CodeInvalidParams},
	}
	for _, tc := range cases {
		_, err := sess.ReadResource(ctx, &mcp.ReadResourceParams{URI: tc.uri})
		var rpcErr *jsonrpc.Error
		if !errors.As(err, &rpcErr) || rpcErr.Code != tc.wantCode {
			t.Errorf("ReadResource(%q) err = %v, want JSON-RPC code %d", tc.uri, err, tc.wantCode)
		}
	}
}

// TestAuditL1_BackendDirectDotSegments exercises the backend-layer
// validatePathSegment guard directly (without going through tool handlers).
func TestAuditL1_BackendDirectDotSegments(t *testing.T) {
	var hubTouched atomic.Bool
	fakeHub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hubTouched.Store(true)
		w.WriteHeader(http.StatusOK)
	})
	backend := NewBackend(BackendOptions{
		HubBaseURL:           "http://in-process",
		Transport:            &InProcessTransport{Handler: fakeHub},
		DisableTransportAuth: true,
	})
	ctx := context.Background()
	cred := Credential{Bearer: "scion_pat_direct"}

	for _, seg := range []string{"", ".", ".."} {
		if _, err := backend.ListAgents(ctx, cred, seg); err == nil {
			t.Errorf("ListAgents(%q): expected error", seg)
		}
		if _, err := backend.SendToAgent(ctx, cred, seg, "a", "hi"); err == nil {
			t.Errorf("SendToAgent(project=%q): expected error", seg)
		}
		if _, err := backend.SendToAgent(ctx, cred, "11111111-1111-1111-1111-111111111111", seg, "hi"); err == nil {
			t.Errorf("SendToAgent(agent=%q): expected error", seg)
		}
		if _, err := backend.SendToConversation(ctx, cred, seg, "hi"); err == nil {
			t.Errorf("SendToConversation(%q): expected error", seg)
		}
		if _, err := backend.GetConversation(ctx, cred, seg); err == nil {
			t.Errorf("GetConversation(%q): expected error", seg)
		}
		if _, err := backend.GetMessage(ctx, cred, seg, "m1"); err == nil {
			t.Errorf("GetMessage(conv=%q): expected error", seg)
		}
		if _, err := backend.GetMessage(ctx, cred, "c1", seg); err == nil {
			t.Errorf("GetMessage(msg=%q): expected error", seg)
		}
		if _, err := backend.Watch(ctx, cred, seg, hubclient.WatchOptions{Immediate: true}); err == nil {
			t.Errorf("Watch(%q): expected error", seg)
		}
		if seg != "" {
			if _, err := backend.ListConversations(ctx, cred, ListConvOpts{Project: seg}); err == nil {
				t.Errorf("ListConversations(project=%q): expected error", seg)
			}
		}
	}
	if hubTouched.Load() {
		t.Fatal("direct backend dot-segment call reached Hub transport")
	}
}

// TestSendToConversation_UnsupportedExternalGroup verifies that a group
// conversation without a native thread:<proj>:<thread> reference returns a
// clear unsupported error rather than a misleading 404 (R1).
func TestSendToConversation_UnsupportedExternalGroup(t *testing.T) {
	fakeHub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/conversations/conv-slack" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":          "conv-slack",
				"kind":        "group",
				"surface":     "slack",
				"externalRef": "slack:C12345",
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})
	backend := NewBackend(BackendOptions{
		HubBaseURL:           "http://in-process",
		Transport:            &InProcessTransport{Handler: fakeHub},
		DisableTransportAuth: true,
	})
	_, err := backend.SendToConversation(context.Background(), Credential{Bearer: "scion_pat_ext"}, "conv-slack", "hello")
	if err == nil || !strings.Contains(err.Error(), "not supported") {
		t.Fatalf("err = %v, want clear 'not supported' error", err)
	}
}

// TestSendToConversation_DMMismatchReturnsWarningNotError verifies that if the
// Hub delivers (2xx) to a different conversation_id than requested on the DM
// shortcut, SendToConversation returns success with a Warning ("do not resend")
// instead of an error that would prompt duplicate retries.
func TestSendToConversation_DMMismatchReturnsWarningNotError(t *testing.T) {
	fakeHub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/v1/conversations/conv-requested":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":          "conv-requested",
				"kind":        "direct",
				"surface":     "native",
				"externalRef": "dm:agent:22222222-2222-2222-2222-222222222222:user:11111111-1111-1111-1111-111111111111",
			})
		case strings.HasSuffix(r.URL.Path, "/agents/22222222-2222-2222-2222-222222222222/message"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"message_id":      "msg-delivered",
				"conversation_id": "conv-actual",
				"status":          "delivered",
				"cursor":          "v1.conv-actual.1",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	backend := NewBackend(BackendOptions{
		HubBaseURL:           "http://in-process",
		Transport:            &InProcessTransport{Handler: fakeHub},
		DisableTransportAuth: true,
	})
	ctx := withRequestAuth(context.Background(), requestAuth{
		Credential: Credential{Bearer: "scion_pat_dm"},
		Principal:  Principal{ID: "11111111-1111-1111-1111-111111111111"},
	})
	res, err := backend.SendToConversation(ctx, Credential{Bearer: "scion_pat_dm"}, "conv-requested", "hello")
	if err != nil {
		t.Fatalf("expected success with warning after 2xx delivery, got error: %v", err)
	}
	if res.MessageID != "msg-delivered" || res.ConversationID != "conv-actual" {
		t.Fatalf("unexpected result: %+v", res)
	}
	if !strings.Contains(res.Warning, "conv-actual") || !strings.Contains(res.Warning, "do not resend") {
		t.Fatalf("expected warning mentioning actual conversation and do not resend, got %q", res.Warning)
	}
}

// TestSendToConversation_DMShortcutSkipsExtraMeCall verifies that DM sends
// through the MCP front door reuse the already-resolved principal ID for
// routing and do not issue a second /api/v1/auth/me call.
func TestSendToConversation_DMShortcutSkipsExtraMeCall(t *testing.T) {
	var meCalls atomic.Int32
	fakeHub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/v1/auth/me":
			meCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "11111111-1111-1111-1111-111111111111", "email": "u@example.com"})
		case r.URL.Path == "/api/v1/conversations/conv-dm-1":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":          "conv-dm-1",
				"kind":        "direct",
				"surface":     "native",
				"externalRef": "dm:agent:22222222-2222-2222-2222-222222222222:user:11111111-1111-1111-1111-111111111111",
			})
		case strings.HasSuffix(r.URL.Path, "/agents/22222222-2222-2222-2222-222222222222/message"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"message_id":      "msg-1",
				"conversation_id": "conv-dm-1",
				"status":          "delivered",
				"cursor":          "v1.conv-dm-1.1",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	backend := NewBackend(BackendOptions{
		HubBaseURL: "http://in-process",
		Transport:  &InProcessTransport{Handler: fakeHub},
		ExperimentChecker: func(_ context.Context, _ Credential, _ string) (bool, error) {
			return true, nil
		},
		DisableTransportAuth: true,
	})
	srv, err := New(Options{Backend: backend})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	ctx := context.Background()
	cl := mcp.NewClient(&mcp.Implementation{Name: "dm-me-test", Version: "1.0"}, nil)
	sess, err := cl.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint: ts.URL + "/mcp",
		HTTPClient: &http.Client{
			Transport: &staticHeaderTransport{
				base:    &http.Transport{DisableKeepAlives: true},
				headers: map[string]string{"Authorization": "Bearer scion_pat_dm_me"},
			},
		},
	}, nil)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer func() { _ = sess.Close() }()

	res, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "send_message",
		Arguments: map[string]any{"conversation_id": "conv-dm-1", "text": "hello"},
	})
	if err != nil || res.IsError {
		t.Fatalf("send_message failed: err=%v res=%+v", err, res)
	}
	if got := meCalls.Load(); got != 1 {
		t.Fatalf("/api/v1/auth/me called %d times, want 1 (front door only)", got)
	}
}
