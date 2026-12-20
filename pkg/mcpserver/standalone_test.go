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
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/transportauth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestStandalone_HeaderAllowlistStripsCookieAndIAP verifies §10 AC4 in
// standalone mode (network transport): Cookie and X-Goog-Iap-Jwt-Assertion sent
// to /mcp never reach the Hub.
func TestStandalone_HeaderAllowlistStripsCookieAndIAP(t *testing.T) {
	var mu sync.Mutex
	var captured []http.Header

	fakeHub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		captured = append(captured, r.Header.Clone())
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/v1/experiments":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"experiments": map[string]bool{experiments.MCPServer: true},
			})
		case r.URL.Path == "/api/v1/auth/me":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":          "user-1",
				"email":       "alice@example.com",
				"displayName": "Alice",
			})
		case strings.HasSuffix(r.URL.Path, "/message"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"message_id":      "msg-1",
				"conversation_id": "conv-1",
				"status":          "delivered",
				"cursor":          "cur-1",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer fakeHub.Close()

	backend := NewBackend(BackendOptions{
		HubBaseURL:           fakeHub.URL,
		Transport:            fakeHub.Client().Transport,
		Version:              "standalone-test",
		DisableTransportAuth: false,
	})
	srv, err := New(Options{Version: "standalone-test", Backend: backend})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	mcpTS := httptest.NewServer(srv.Handler())
	defer mcpTS.Close()

	callBody := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"send_message","arguments":{"project":"11111111-1111-1111-1111-111111111111","agent":"echo-t","text":"hello"}}}`
	req, err := http.NewRequest(http.MethodPost, mcpTS.URL+"/mcp", strings.NewReader(callBody))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer scion_pat_standalone")
	req.Header.Set("Cookie", "session=secret-cookie")
	req.Header.Set("X-Goog-Iap-Jwt-Assertion", "eyJ.iap.assertion")
	req.Header.Set("Proxy-Authorization", "Bearer caller-injected-iap")
	req.Header.Set("X-Serverless-Authorization", "Bearer caller-injected-run")
	req.Header.Set("X-Forwarded-For", "203.0.113.42")
	req.Header.Set("Forwarded", "for=203.0.113.42;proto=https")
	req.Header.Set("X-Real-IP", "203.0.113.42")
	req.Header.Set("X-Custom-Untrusted", "drop-me")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /mcp status = %d (%s), want 200", resp.StatusCode, string(body))
	}

	mu.Lock()
	defer mu.Unlock()
	if len(captured) < 3 {
		t.Fatalf("expected >= 3 Hub requests (experiments, me, message), got %d", len(captured))
	}
	for i, h := range captured {
		if h.Get("Cookie") != "" {
			t.Errorf("request[%d]: Cookie leaked to Hub: %q", i, h.Get("Cookie"))
		}
		if h.Get("X-Goog-Iap-Jwt-Assertion") != "" {
			t.Errorf("request[%d]: X-Goog-Iap-Jwt-Assertion leaked to Hub: %q", i, h.Get("X-Goog-Iap-Jwt-Assertion"))
		}
		if h.Get("Proxy-Authorization") != "" {
			t.Errorf("request[%d]: caller-injected Proxy-Authorization leaked to Hub: %q", i, h.Get("Proxy-Authorization"))
		}
		if h.Get("X-Serverless-Authorization") != "" {
			t.Errorf("request[%d]: caller-injected X-Serverless-Authorization leaked to Hub: %q", i, h.Get("X-Serverless-Authorization"))
		}
		if h.Get("X-Forwarded-For") == "203.0.113.42" {
			t.Errorf("request[%d]: standalone mode passed caller X-Forwarded-For through unchanged: %q", i, h.Get("X-Forwarded-For"))
		}
		if xff := h.Get("X-Forwarded-For"); !strings.HasPrefix(xff, "203.0.113.42, ") {
			t.Errorf("request[%d]: X-Forwarded-For = %q, want observed peer appended to caller chain", i, xff)
		}
		if h.Get("Forwarded") != "" {
			t.Errorf("request[%d]: Forwarded leaked to Hub: %q", i, h.Get("Forwarded"))
		}
		if h.Get("X-Real-IP") != "" {
			t.Errorf("request[%d]: X-Real-IP leaked to Hub: %q", i, h.Get("X-Real-IP"))
		}
		if h.Get("X-Custom-Untrusted") != "" {
			t.Errorf("request[%d]: X-Custom-Untrusted leaked to Hub: %q", i, h.Get("X-Custom-Untrusted"))
		}
		if got := h.Get("Authorization"); got != "Bearer scion_pat_standalone" {
			t.Errorf("request[%d]: Authorization = %q, want Bearer scion_pat_standalone", i, got)
		}
		if got := h.Get(HeaderScionClient); got != ClientHeaderValue {
			t.Errorf("request[%d]: X-Scion-Client = %q, want %q", i, got, ClientHeaderValue)
		}
	}
}

// TestStandalone_TransportAuthKeepsCallerAuthorizationSeparate verifies F12:
// when SCION_TRANSPORT_MODE=iap|cloudrun_invoker is set, hubclient.New layers
// the bridge's transport credential into Proxy-Authorization or
// X-Serverless-Authorization without replacing the caller's Authorization.
func TestStandalone_TransportAuthKeepsCallerAuthorizationSeparate(t *testing.T) {
	cases := []struct {
		mode       string
		wantHeader string
	}{
		{mode: "iap", wantHeader: "Proxy-Authorization"},
		{mode: "cloudrun_invoker", wantHeader: "X-Serverless-Authorization"},
	}

	for _, tc := range cases {
		t.Run(tc.mode, func(t *testing.T) {
			const (
				transportTok = "eyJhbGciOiJSUzI1NiJ9.eyJleHAiOjQxMDI0NDQ4MDB9.transport-sig"
				callerTok    = "scion_pat_caller_secret"
			)
			t.Setenv("SCION_TRANSPORT_MODE", tc.mode)
			t.Setenv("SCION_TRANSPORT_TOKEN", transportTok)

			var mu sync.Mutex
			var captured []http.Header

			fakeHub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				captured = append(captured, r.Header.Clone())
				mu.Unlock()

				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api/v1/experiments":
					_ = json.NewEncoder(w).Encode(map[string]any{
						"experiments": map[string]bool{experiments.MCPServer: true},
					})
				case "/api/v1/auth/me":
					_ = json.NewEncoder(w).Encode(map[string]any{
						"id":    "user-1",
						"email": "alice@example.com",
					})
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer fakeHub.Close()

			backend := NewBackend(BackendOptions{
				HubBaseURL:           fakeHub.URL,
				Transport:            fakeHub.Client().Transport,
				Version:              "ta-test",
				DisableTransportAuth: false,
			})
			srv, err := New(Options{Version: "ta-test", Backend: backend})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			mcpTS := httptest.NewServer(srv.Handler())
			defer mcpTS.Close()

			initBody := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"ta-client","version":"0.1"}}}`
			req, err := http.NewRequest(http.MethodPost, mcpTS.URL+"/mcp", strings.NewReader(initBody))
			if err != nil {
				t.Fatalf("NewRequest: %v", err)
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			req.Header.Set("Authorization", "Bearer "+callerTok)
			req.Header.Set("Cookie", "session=drop-me")
			req.Header.Set("X-Goog-Iap-Jwt-Assertion", "eyJ.drop-me.sig")
			req.Header.Set("Proxy-Authorization", "Bearer caller-injected-iap")
			req.Header.Set("X-Serverless-Authorization", "Bearer caller-injected-run")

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
			defer mu.Unlock()
			if len(captured) < 2 {
				t.Fatalf("expected >= 2 Hub requests (experiments, me), got %d", len(captured))
			}
			otherHeader := "X-Serverless-Authorization"
			if tc.wantHeader == otherHeader {
				otherHeader = "Proxy-Authorization"
			}
			for i, h := range captured {
				if got := h.Get("Authorization"); got != "Bearer "+callerTok {
					t.Errorf("request[%d]: Authorization = %q, want %q", i, got, "Bearer "+callerTok)
				}
				if got := h.Get(tc.wantHeader); got != "Bearer "+transportTok {
					t.Errorf("request[%d]: %s = %q, want %q", i, tc.wantHeader, got, "Bearer "+transportTok)
				}
				if vals := h.Values(tc.wantHeader); len(vals) != 1 {
					t.Errorf("request[%d]: %s values = %v, want single bridge token", i, tc.wantHeader, vals)
				}
				if got := h.Get(otherHeader); got != "" {
					t.Errorf("request[%d]: caller-injected %s leaked to Hub: %q", i, otherHeader, got)
				}
				if h.Get("Cookie") != "" {
					t.Errorf("request[%d]: Cookie leaked: %q", i, h.Get("Cookie"))
				}
				if h.Get("X-Goog-Iap-Jwt-Assertion") != "" {
					t.Errorf("request[%d]: X-Goog-Iap-Jwt-Assertion leaked: %q", i, h.Get("X-Goog-Iap-Jwt-Assertion"))
				}
			}
		})
	}
}

// TestStandalone_ExperimentProbeCachingAndAuthErrors verifies §4.5:
//   - experiment check runs after credential extraction so invalid/missing
//     credentials never probe the Hub;
//   - GET /api/v1/experiments?include=server is cached for 30s per Hub;
//   - 401 from the Hub during experiment probe surfaces as 401 (not 503) and is
//     not cached.
func TestStandalone_ExperimentProbeCachingAndAuthErrors(t *testing.T) {
	var expFlag atomic.Bool
	expFlag.Store(true)
	var expCalls atomic.Int32

	var nowMu sync.Mutex
	curNow := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	getNow := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return curNow
	}
	advance := func(d time.Duration) {
		nowMu.Lock()
		curNow = curNow.Add(d)
		nowMu.Unlock()
	}

	fakeHub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("Authorization") != "Bearer scion_pat_good" {
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]any{"code": "unauthorized", "message": "invalid token"},
			})
			return
		}
		switch r.URL.Path {
		case "/api/v1/experiments":
			switch name := r.URL.Query().Get("name"); name {
			case experiments.MCPServer:
				expCalls.Add(1)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"experiments": map[string]bool{experiments.MCPServer: expFlag.Load()},
				})
			case experiments.ArtifactsApps:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"experiments": map[string]bool{experiments.ArtifactsApps: false},
				})
			default:
				t.Errorf("unexpected experiment query param: %q", r.URL.RawQuery)
			}
		case "/api/v1/auth/me":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "u1", "email": "u1@example.com"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer fakeHub.Close()

	backend := NewBackend(BackendOptions{
		HubBaseURL:           fakeHub.URL,
		Transport:            fakeHub.Client().Transport,
		ExperimentCacheTTL:   30 * time.Second,
		Now:                  getNow,
		DisableTransportAuth: true,
	})
	srv, err := New(Options{Backend: backend})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	mcpTS := httptest.NewServer(srv.Handler())
	defer mcpTS.Close()

	initBody := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"cache-test","version":"0.1"}}}`
	post := func(auth string) *http.Response {
		req, _ := http.NewRequest(http.MethodPost, mcpTS.URL+"/mcp", strings.NewReader(initBody))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("Do: %v", err)
		}
		return resp
	}

	// 1. Missing credential -> 401 without calling /api/v1/experiments.
	r := post("")
	_ = r.Body.Close()
	if r.StatusCode != http.StatusUnauthorized {
		t.Fatalf("missing cred status = %d, want 401", r.StatusCode)
	}
	if expCalls.Load() != 0 {
		t.Fatalf("expected 0 experiment calls for missing credential, got %d", expCalls.Load())
	}

	// 2. Bad token while cache is cold -> Hub 401 surfaces as 401 (not 503), not cached.
	r = post("Bearer scion_pat_bad")
	_ = r.Body.Close()
	if r.StatusCode != http.StatusUnauthorized {
		t.Fatalf("bad cred status = %d, want 401", r.StatusCode)
	}
	if r.Header.Get("WWW-Authenticate") != wwwAuthenticateHeader {
		t.Fatalf("WWW-Authenticate = %q, want %q", r.Header.Get("WWW-Authenticate"), wwwAuthenticateHeader)
	}

	// 3. Valid token populates cache (1 call).
	r = post("Bearer scion_pat_good")
	_ = r.Body.Close()
	if r.StatusCode != http.StatusOK {
		t.Fatalf("good cred status = %d, want 200", r.StatusCode)
	}
	if expCalls.Load() != 1 {
		t.Fatalf("expCalls = %d, want 1", expCalls.Load())
	}

	// 4. At +29s, cache is still hot (still 1 call even after flipping flag off).
	expFlag.Store(false)
	advance(29 * time.Second)
	r = post("Bearer scion_pat_good")
	_ = r.Body.Close()
	if r.StatusCode != http.StatusOK {
		t.Fatalf("cached status at +29s = %d, want 200", r.StatusCode)
	}
	if expCalls.Load() != 1 {
		t.Fatalf("expCalls at +29s = %d, want 1 (cached)", expCalls.Load())
	}

	// 5. At +30s, cache expires -> re-probes Hub -> sees flag off -> 404.
	advance(1 * time.Second)
	r = post("Bearer scion_pat_good")
	_ = r.Body.Close()
	if r.StatusCode != http.StatusNotFound {
		t.Fatalf("post-expiry status at +30s = %d, want 404", r.StatusCode)
	}
	if expCalls.Load() != 2 {
		t.Fatalf("expCalls at +30s = %d, want 2", expCalls.Load())
	}
}

// TestStandalone_ReadyzUnhealthyAfter30sAndRecovers verifies §4.5: /readyz
// returns 503 once hub_endpoint's /healthz has been failing for >= 30s, stays
// 200 before 30s, recovers to 200 once /healthz succeeds, and leaks no
// goroutines on shutdown.
func TestStandalone_ReadyzUnhealthyAfter30sAndRecovers(t *testing.T) {
	var hubHealthy atomic.Bool
	hubHealthy.Store(true)
	var probeCount atomic.Int32

	var nowMu sync.Mutex
	curNow := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	getNow := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return curNow
	}
	advance := func(d time.Duration) {
		nowMu.Lock()
		curNow = curNow.Add(d)
		nowMu.Unlock()
	}

	backend := NewBackend(BackendOptions{
		HubBaseURL: "http://in-process",
		Transport: &InProcessTransport{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		})},
		ExperimentChecker:    func(context.Context, Credential, string) (bool, error) { return true, nil },
		DisableTransportAuth: true,
	})

	srv, err := New(Options{
		Backend: backend,
		HubHealthProbe: func(ctx context.Context) error {
			probeCount.Add(1)
			if !hubHealthy.Load() {
				return errors.New("hub unreachable")
			}
			return nil
		},
		HubHealthInterval: 10 * time.Millisecond,
		HubUnhealthyAfter: 30 * time.Second,
		Now:               getNow,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	runtime.GC()
	time.Sleep(20 * time.Millisecond)
	beforeG := runtime.NumGoroutine()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx, ln) }()

	baseURL := "http://" + ln.Addr().String()
	waitProbe := func(minCount int32) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if probeCount.Load() >= minCount {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for probe count >= %d (got %d)", minCount, probeCount.Load())
	}

	getStatus := func(path string) int {
		t.Helper()
		resp, err := http.Get(baseURL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}

	waitProbe(1)
	if code := getStatus("/readyz"); code != http.StatusOK {
		t.Fatalf("healthy /readyz = %d, want 200", code)
	}

	// Hub starts failing; wait for at least one failed probe to record failingSince.
	hubHealthy.Store(false)
	waitProbe(probeCount.Load() + 2)

	// At +29s: still ready (200).
	advance(29 * time.Second)
	if code := getStatus("/readyz"); code != http.StatusOK {
		t.Fatalf("failing 29s /readyz = %d, want 200", code)
	}

	// At +30s: unhealthy (503), while /healthz stays 200.
	advance(1 * time.Second)
	if code := getStatus("/readyz"); code != http.StatusServiceUnavailable {
		t.Fatalf("failing 30s /readyz = %d, want 503", code)
	}
	if code := getStatus("/healthz"); code != http.StatusOK {
		t.Fatalf("failing 30s /healthz = %d, want 200", code)
	}

	// Hub recovers -> /readyz returns 200 again.
	hubHealthy.Store(true)
	waitProbe(probeCount.Load() + 2)
	if code := getStatus("/readyz"); code != http.StatusOK {
		t.Fatalf("recovered /readyz = %d, want 200", code)
	}

	// Shutdown cleanly with no goroutine leak.
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve error on shutdown: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not exit within 5s")
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		runtime.GC()
		if runtime.NumGoroutine() <= beforeG+2 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	if afterG := runtime.NumGoroutine(); afterG > beforeG+2 {
		t.Fatalf("goroutine leak after standalone shutdown: before=%d after=%d", beforeG, afterG)
	}
}

// TestReadMessages_OldHubRejectsStartTail verifies the P1 deferred item: when
// standalone mode talks to an older Hub that returns 400 on start=tail,
// read_messages returns a clear, actionable tool error guiding the caller to
// pass from_start=true or a cursor, and from_start=true still succeeds.
func TestReadMessages_OldHubRejectsStartTail(t *testing.T) {
	fakeHub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/v1/experiments":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"experiments": map[string]bool{experiments.MCPServer: true},
			})
		case r.URL.Path == "/api/v1/auth/me":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "u1", "email": "u1@example.com"})
		case strings.HasSuffix(r.URL.Path, "/watch"):
			if r.URL.Query().Get("start") == "tail" {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"error": map[string]any{
						"code":    "validation_error",
						"message": `invalid 'start' parameter "tail": must be head or beginning`,
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"events": []any{
					map[string]any{
						"eventId":    "msg:m1",
						"type":       "conversation.message.created",
						"occurredAt": time.Now().UTC().Format(time.RFC3339),
						"cursor":     "cur-1",
						"data": map[string]any{
							"id":              "m1",
							"conversation_id": "conv-old",
							"sender":          "user:alice",
							"sender_id":       "u1",
							"msg":             "hello from old hub",
						},
					},
				},
				"nextCursor": "cur-1",
				"hasMore":    false,
				"truncated":  false,
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer fakeHub.Close()

	backend := NewBackend(BackendOptions{
		HubBaseURL:           fakeHub.URL,
		Transport:            fakeHub.Client().Transport,
		DisableTransportAuth: true,
	})
	srv, err := New(Options{Backend: backend})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	mcpTS := httptest.NewServer(srv.Handler())
	defer mcpTS.Close()

	ctx := context.Background()
	cl := mcp.NewClient(&mcp.Implementation{Name: "old-hub-client", Version: "0.1"}, nil)
	hc := &http.Client{
		Transport: &staticHeaderTransport{
			base:    &http.Transport{DisableKeepAlives: true},
			headers: map[string]string{"Authorization": "Bearer scion_pat_test"},
		},
	}
	sess, err := cl.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:   mcpTS.URL + "/mcp",
		HTTPClient: hc,
	}, nil)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer func() { _ = sess.Close() }()

	// 1. Default read_messages (start=tail) -> clear actionable tool error.
	res, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "read_messages",
		Arguments: map[string]any{"conversation_id": "conv-old"},
	})
	if err != nil {
		t.Fatalf("CallTool protocol error: %v", err)
	}
	if !res.IsError {
		t.Fatalf("expected tool error on old Hub start=tail 400, got success")
	}
	errText := res.Content[0].(*mcp.TextContent).Text
	if !strings.Contains(errText, "from_start=true") || !strings.Contains(errText, "cursor") {
		t.Fatalf("expected clear guidance naming from_start=true and cursor, got: %q", errText)
	}

	// 2. read_messages with from_start=true -> succeeds.
	okRes, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name: "read_messages",
		Arguments: map[string]any{
			"conversation_id": "conv-old",
			"from_start":      true,
		},
	})
	if err != nil || okRes.IsError {
		t.Fatalf("read_messages(from_start=true) failed: err=%v res=%+v", err, okRes)
	}
	var out ReadMessagesOutput
	if err := json.Unmarshal([]byte(okRes.Content[0].(*mcp.TextContent).Text), &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(out.Messages) != 1 || out.Messages[0].Text != "hello from old hub" {
		t.Fatalf("unexpected messages: %+v", out.Messages)
	}
}

type countingTokenSource struct {
	mu      sync.Mutex
	mints   int
	token   string
	expires time.Time
}

func (s *countingTokenSource) Token() (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.token == "" || time.Now().After(s.expires) {
		s.mints++
		s.token = "eyJhbGciOiJSUzI1NiJ9.eyJleHAiOjQxMDI0NDQ4MDB9.counted-sig"
		s.expires = time.Now().Add(time.Hour)
	}
	return s.token, nil
}

func (s *countingTokenSource) SetToken(tok string, exp time.Time) {
	s.mu.Lock()
	s.token = tok
	s.expires = exp
	s.mu.Unlock()
}

func (s *countingTokenSource) Expiry() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.expires
}

func (s *countingTokenSource) mintCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.mints
}

// TestStandalone_TransportAuthTokenSourceReusedAcrossCalls verifies R1:
// a single resolved transportauth.TokenSource shared across the backend and
// health probe mints at most 1 token over N Hub calls and health probes.
func TestStandalone_TransportAuthTokenSourceReusedAcrossCalls(t *testing.T) {
	var hubCalls atomic.Int32
	fakeHub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hubCalls.Add(1)
		if got := r.Header.Get("X-Serverless-Authorization"); !strings.HasPrefix(got, "Bearer ") {
			t.Errorf("%s %s: missing X-Serverless-Authorization header (got %q)", r.Method, r.URL.Path, got)
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/healthz":
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "healthy"})
		case "/api/v1/experiments":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"experiments": map[string]bool{experiments.MCPServer: true},
			})
		case "/api/v1/auth/me":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "u1", "email": "u1@example.com"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer fakeHub.Close()

	src := &countingTokenSource{}
	opts := BackendOptions{
		HubBaseURL:           fakeHub.URL,
		Transport:            fakeHub.Client().Transport,
		DisableTransportAuth: false,
		TransportAuthSource:  src,
		TransportAuthMode:    transportauth.HeaderServerlessAuthorization,
	}
	backend := NewBackend(opts)
	probe := NewHubHealthProbe(opts)

	ctx := context.Background()
	cred := Credential{Bearer: "scion_pat_caller"}

	if ok, err := backend.ExperimentEnabled(ctx, cred, experiments.MCPServer); err != nil || !ok {
		t.Fatalf("ExperimentEnabled: ok=%v err=%v", ok, err)
	}
	for i := 0; i < 10; i++ {
		if _, err := backend.Me(ctx, cred); err != nil {
			t.Fatalf("Me[%d]: %v", i, err)
		}
	}
	for i := 0; i < 5; i++ {
		if err := probe(ctx); err != nil {
			t.Fatalf("health probe[%d]: %v", i, err)
		}
	}

	if got := src.mintCount(); got != 1 {
		t.Fatalf("transport token mints = %d over %d Hub calls, want exactly 1", got, hubCalls.Load())
	}
}

// TestStandalone_RefusesTransportAuthWithoutProxyMode verifies O2: when a
// transport token source resolves from the environment but SCION_TRANSPORT_MODE
// is unset or unrecognised, standalone mode refuses to place the bridge token
// in Authorization.
func TestStandalone_RefusesTransportAuthWithoutProxyMode(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	const fakeTok = "eyJhbGciOiJSUzI1NiJ9.eyJleHAiOjQxMDI0NDQ4MDB9.sig"
	for _, badMode := range []string{"", "authorization", "unknown"} {
		t.Run("mode_"+badMode, func(t *testing.T) {
			t.Setenv("SCION_TRANSPORT_TOKEN", fakeTok)
			t.Setenv("SCION_TRANSPORT_MODE", badMode)

			if _, _, err := ResolveStandaloneTransportAuth(); err == nil {
				t.Fatalf("ResolveStandaloneTransportAuth(mode=%q) = nil, want error", badMode)
			}

			backend := NewBackend(BackendOptions{
				HubBaseURL:           "http://127.0.0.1:1",
				DisableTransportAuth: false,
			})
			if _, err := backend.Me(context.Background(), Credential{Bearer: "scion_pat_caller"}); err == nil {
				t.Fatalf("NewBackend.Me(mode=%q) succeeded, want fail-closed error", badMode)
			}
		})
	}
}

// TestStandalone_UpstreamProxyAuthRejectionReturns503Not401 verifies O3:
// non-JSON 401/403 responses from an upstream proxy (IAP or Cloud Run invoker)
// return 503 upstream_auth_failed without WWW-Authenticate instead of blaming
// the caller's credential, while structured Hub JSON 401/403 still pass through.
func TestStandalone_UpstreamProxyAuthRejectionReturns503Not401(t *testing.T) {
	cases := []struct {
		name        string
		hubStatus   int
		hubCT       string
		hubBody     string
		wantStatus  int
		wantErrCode string
		wantWWWAuth bool
	}{
		{
			name:        "iap_html_401",
			hubStatus:   http.StatusUnauthorized,
			hubCT:       "text/html; charset=utf-8",
			hubBody:     "<html><body>Invalid IAP credentials</body></html>",
			wantStatus:  http.StatusServiceUnavailable,
			wantErrCode: "upstream_auth_failed",
			wantWWWAuth: false,
		},
		{
			name:        "cloudrun_invoker_html_403",
			hubStatus:   http.StatusForbidden,
			hubCT:       "text/html; charset=utf-8",
			hubBody:     "<html><body>Your client does not have permission to get URL /api/v1/experiments</body></html>",
			wantStatus:  http.StatusServiceUnavailable,
			wantErrCode: "upstream_auth_failed",
			wantWWWAuth: false,
		},
		{
			name:        "hub_json_401",
			hubStatus:   http.StatusUnauthorized,
			hubCT:       "application/json",
			hubBody:     `{"error":{"code":"unauthorized","message":"token expired"}}`,
			wantStatus:  http.StatusUnauthorized,
			wantErrCode: "unauthorized",
			wantWWWAuth: true,
		},
		{
			name:        "hub_json_403",
			hubStatus:   http.StatusForbidden,
			hubCT:       "application/json",
			hubBody:     `{"error":{"code":"forbidden","message":"account suspended"}}`,
			wantStatus:  http.StatusForbidden,
			wantErrCode: "forbidden",
			wantWWWAuth: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fakeHub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", tc.hubCT)
				w.WriteHeader(tc.hubStatus)
				_, _ = io.WriteString(w, tc.hubBody)
			}))
			defer fakeHub.Close()

			backend := NewBackend(BackendOptions{
				HubBaseURL:           fakeHub.URL,
				Transport:            fakeHub.Client().Transport,
				DisableTransportAuth: true,
			})
			srv, err := New(Options{Backend: backend})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			mcpTS := httptest.NewServer(srv.Handler())
			defer mcpTS.Close()

			initBody := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"o3-test","version":"0.1"}}}`
			req, _ := http.NewRequest(http.MethodPost, mcpTS.URL+"/mcp", strings.NewReader(initBody))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			req.Header.Set("Authorization", "Bearer scion_pat_caller")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("Do: %v", err)
			}
			defer func() { _ = resp.Body.Close() }()

			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("status = %d, want %d", resp.StatusCode, tc.wantStatus)
			}
			gotWWW := resp.Header.Get("WWW-Authenticate")
			if tc.wantWWWAuth && gotWWW != wwwAuthenticateHeader {
				t.Fatalf("WWW-Authenticate = %q, want %q", gotWWW, wwwAuthenticateHeader)
			}
			if !tc.wantWWWAuth && gotWWW != "" {
				t.Fatalf("WWW-Authenticate = %q, want empty", gotWWW)
			}
			var body map[string]string
			if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
				t.Fatalf("decode body: %v", err)
			}
			if body["error"] != tc.wantErrCode {
				t.Fatalf("error = %q, want %q", body["error"], tc.wantErrCode)
			}
		})
	}
}

// TestStandalone_ExperimentProbeIsolationAcrossConcurrentCallers verifies R1:
//   - a bad-credential leader blocking on a cold experiment probe does not
//     cause a concurrent good-credential caller to inherit its 401;
//   - cancelling a leader's request context does not fail a concurrent caller.
func TestStandalone_ExperimentProbeIsolationAcrossConcurrentCallers(t *testing.T) {
	t.Run("bad_leader_does_not_fail_good_joiner", func(t *testing.T) {
		badStarted := make(chan struct{})
		releaseBad := make(chan struct{})

		fakeHub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.Header.Get("Authorization") == "Bearer scion_pat_bad" {
				select {
				case <-badStarted:
				default:
					close(badStarted)
				}
				<-releaseBad
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"error": map[string]any{"code": "unauthorized", "message": "bad token"},
				})
				return
			}
			switch r.URL.Path {
			case "/api/v1/experiments":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"experiments": map[string]bool{experiments.MCPServer: true},
				})
			case "/api/v1/auth/me":
				_ = json.NewEncoder(w).Encode(map[string]any{"id": "u1", "email": "u1@example.com"})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer fakeHub.Close()

		backend := NewBackend(BackendOptions{
			HubBaseURL:           fakeHub.URL,
			Transport:            fakeHub.Client().Transport,
			DisableTransportAuth: true,
		})
		srv, err := New(Options{Backend: backend})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		mcpTS := httptest.NewServer(srv.Handler())
		defer mcpTS.Close()

		postInit := func(token string) int {
			initBody := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"conc-test","version":"0.1"}}}`
			req, _ := http.NewRequest(http.MethodPost, mcpTS.URL+"/mcp", strings.NewReader(initBody))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			req.Header.Set("Authorization", "Bearer "+token)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("Do(%s): %v", token, err)
			}
			_ = resp.Body.Close()
			return resp.StatusCode
		}

		badStatus := make(chan int, 1)
		go func() { badStatus <- postInit("scion_pat_bad") }()
		<-badStarted

		goodStatus := make(chan int, 1)
		go func() { goodStatus <- postInit("scion_pat_good") }()

		// Good caller must succeed even while bad caller is still in flight or releasing.
		close(releaseBad)
		if got := <-goodStatus; got != http.StatusOK {
			t.Fatalf("good concurrent caller status = %d, want 200", got)
		}
		if got := <-badStatus; got != http.StatusUnauthorized {
			t.Fatalf("bad leader status = %d, want 401", got)
		}
	})

	t.Run("cancelled_leader_does_not_fail_joiner", func(t *testing.T) {
		leaderEntered := make(chan struct{})
		fakeHub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.Header.Get("Authorization") == "Bearer scion_pat_leader" {
				select {
				case <-leaderEntered:
				default:
					close(leaderEntered)
				}
				<-r.Context().Done()
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"experiments": map[string]bool{experiments.MCPServer: true},
			})
		}))
		defer fakeHub.Close()

		backend := NewBackend(BackendOptions{
			HubBaseURL:           fakeHub.URL,
			Transport:            fakeHub.Client().Transport,
			DisableTransportAuth: true,
		})

		leaderCtx, leaderCancel := context.WithCancel(context.Background())
		leaderErr := make(chan error, 1)
		go func() {
			_, err := backend.ExperimentEnabled(leaderCtx, Credential{Bearer: "scion_pat_leader"}, experiments.MCPServer)
			leaderErr <- err
		}()
		<-leaderEntered

		joinerRes := make(chan struct {
			ok  bool
			err error
		}, 1)
		go func() {
			ok, err := backend.ExperimentEnabled(context.Background(), Credential{Bearer: "scion_pat_joiner"}, experiments.MCPServer)
			joinerRes <- struct {
				ok  bool
				err error
			}{ok, err}
		}()

		leaderCancel()
		if err := <-leaderErr; err == nil {
			t.Fatal("expected cancelled leader to return error")
		}
		jr := <-joinerRes
		if jr.err != nil || !jr.ok {
			t.Fatalf("joiner after leader cancel: ok=%v err=%v, want ok=true err=nil", jr.ok, jr.err)
		}
	})
}

// TestToolPath_UpstreamProxyRejectionDoesNotEchoBodyOrBlameCaller verifies R2:
// when a tool's Hub call receives a non-JSON 401/403 from an upstream proxy
// (IAP / Cloud Run invoker), the tool error reports upstream_auth_failed and
// never echoes the proxy diagnostic body or presents it as a caller 401/403.
func TestToolPath_UpstreamProxyRejectionDoesNotEchoBodyOrBlameCaller(t *testing.T) {
	const leakedBody = "<html>Invalid IAP credentials: secret-audience-98765</html>"
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			fakeHub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/experiments":
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(map[string]any{
						"experiments": map[string]bool{experiments.MCPServer: true},
					})
				case "/api/v1/auth/me":
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(map[string]any{"id": "u1", "email": "u1@example.com"})
				default:
					w.Header().Set("Content-Type", "text/html; charset=utf-8")
					w.WriteHeader(status)
					_, _ = io.WriteString(w, leakedBody)
				}
			}))
			defer fakeHub.Close()

			backend := NewBackend(BackendOptions{
				HubBaseURL:           fakeHub.URL,
				Transport:            fakeHub.Client().Transport,
				DisableTransportAuth: true,
			})
			srv, err := New(Options{Backend: backend})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			mcpTS := httptest.NewServer(srv.Handler())
			defer mcpTS.Close()

			ctx := context.Background()
			cl := mcp.NewClient(&mcp.Implementation{Name: "tool-proxy-test", Version: "0.1"}, nil)
			hc := &http.Client{
				Transport: &staticHeaderTransport{
					base:    &http.Transport{DisableKeepAlives: true},
					headers: map[string]string{"Authorization": "Bearer scion_pat_test"},
				},
			}
			sess, err := cl.Connect(ctx, &mcp.StreamableClientTransport{
				Endpoint:   mcpTS.URL + "/mcp",
				HTTPClient: hc,
			}, nil)
			if err != nil {
				t.Fatalf("Connect: %v", err)
			}
			defer func() { _ = sess.Close() }()

			for _, call := range []mcp.CallToolParams{
				{
					Name: "send_message",
					Arguments: map[string]any{
						"project": "11111111-1111-1111-1111-111111111111",
						"agent":   "echo-t",
						"text":    "hi",
					},
				},
				{
					Name: "read_messages",
					Arguments: map[string]any{
						"conversation_id": "conv-1",
					},
				},
			} {
				res, err := sess.CallTool(ctx, &call)
				if err != nil {
					t.Fatalf("%s protocol error: %v", call.Name, err)
				}
				if !res.IsError {
					t.Fatalf("%s: expected tool error, got success", call.Name)
				}
				got := res.Content[0].(*mcp.TextContent).Text
				if !strings.Contains(got, "upstream_auth_failed") {
					t.Errorf("%s: tool error = %q, want upstream_auth_failed", call.Name, got)
				}
				for _, forbidden := range []string{"401", "403", "Invalid IAP", "secret-audience-98765"} {
					if strings.Contains(got, forbidden) {
						t.Errorf("%s: tool error must not contain %q, got %q", call.Name, forbidden, got)
					}
				}
			}
		})
	}
}

// TestStandalone_RefusesProxyModeWithNoResolvableSource verifies O1:
// setting SCION_TRANSPORT_MODE=iap|cloudrun_invoker when no transport token
// source can be resolved fails closed at startup instead of starting silently
// without transport auth.
func TestStandalone_RefusesProxyModeWithNoResolvableSource(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	origOnGCE := transportauth.IsOnGCEFunc
	transportauth.IsOnGCEFunc = func() bool { return false }
	t.Cleanup(func() { transportauth.IsOnGCEFunc = origOnGCE })

	for _, mode := range []string{"iap", "cloudrun_invoker"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("SCION_TRANSPORT_MODE", mode)
			t.Setenv("SCION_TRANSPORT_TOKEN", "")
			t.Setenv("SCION_TRANSPORT_TOKEN_FILE", "")
			t.Setenv("SCION_TRANSPORT_AUDIENCE", "")
			t.Setenv("SCION_HUB_OIDC_AUDIENCE", "")

			if _, _, err := ResolveStandaloneTransportAuth(); err == nil {
				t.Fatalf("ResolveStandaloneTransportAuth(mode=%q, no source) = nil, want error", mode)
			}
		})
	}
}

// TestAllowlistTransport_XFF_EmbeddedVsStandalone verifies that embedded mode
// preserves P2's X-Forwarded-For forwarding while standalone mode appends the
// MCP front-door's observed peer IP (and drops raw XFF when no peer is known),
// while both modes strip Forwarded and X-Real-IP.
func TestAllowlistTransport_XFF_EmbeddedVsStandalone(t *testing.T) {
	capture := func(t *testing.T, appendPeer bool, meta transportMeta, rawXFF string) http.Header {
		t.Helper()
		var got http.Header
		rt := &AllowlistTransport{
			Base: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				got = r.Header.Clone()
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader("{}")),
				}, nil
			}),
			Version:                  "test",
			AppendPeerToForwardedFor: appendPeer,
		}
		ctx := withTransportMeta(context.Background(), meta)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://hub.example.com/api/v1/auth/me", nil)
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		if rawXFF != "" {
			req.Header.Set("X-Forwarded-For", rawXFF)
		}
		req.Header.Set("Forwarded", "for=203.0.113.42")
		req.Header.Set("X-Real-IP", "203.0.113.42")
		resp, err := rt.RoundTrip(req)
		if err != nil {
			t.Fatalf("RoundTrip: %v", err)
		}
		_ = resp.Body.Close()
		return got
	}

	t.Run("embedded_forwards_xff_unchanged", func(t *testing.T) {
		h := capture(t, false, transportMeta{
			RemoteAddr:   "127.0.0.1:43210",
			ForwardedFor: []string{"203.0.113.42"},
		}, "")
		if got := h.Get("X-Forwarded-For"); got != "203.0.113.42" {
			t.Fatalf("embedded X-Forwarded-For = %q, want %q", got, "203.0.113.42")
		}
		if h.Get("Forwarded") != "" || h.Get("X-Real-IP") != "" {
			t.Fatalf("Forwarded=%q X-Real-IP=%q, want both stripped", h.Get("Forwarded"), h.Get("X-Real-IP"))
		}
	})

	t.Run("standalone_appends_observed_peer", func(t *testing.T) {
		h := capture(t, true, transportMeta{
			RemoteAddr:   "198.51.100.9:54321",
			ForwardedFor: []string{"203.0.113.42"},
		}, "")
		if got := h.Get("X-Forwarded-For"); got != "203.0.113.42, 198.51.100.9" {
			t.Fatalf("standalone X-Forwarded-For = %q, want %q", got, "203.0.113.42, 198.51.100.9")
		}
		if h.Get("Forwarded") != "" || h.Get("X-Real-IP") != "" {
			t.Fatalf("Forwarded=%q X-Real-IP=%q, want both stripped", h.Get("Forwarded"), h.Get("X-Real-IP"))
		}
	})

	t.Run("standalone_sets_peer_when_no_inbound_xff", func(t *testing.T) {
		h := capture(t, true, transportMeta{
			RemoteAddr: "198.51.100.9:54321",
		}, "")
		if got := h.Get("X-Forwarded-For"); got != "198.51.100.9" {
			t.Fatalf("standalone X-Forwarded-For = %q, want %q", got, "198.51.100.9")
		}
	})

	t.Run("standalone_drops_raw_xff_when_no_peer", func(t *testing.T) {
		h := capture(t, true, transportMeta{}, "203.0.113.42")
		if got := h.Get("X-Forwarded-For"); got != "" {
			t.Fatalf("standalone X-Forwarded-For without peer = %q, want empty", got)
		}
	})
}

// TestIsUnsupportedTailError_Negative verifies that an unrelated 400 response
// mentioning "start" is not misclassified as an unsupported start=tail error.
func TestIsUnsupportedTailError_Negative(t *testing.T) {
	negCases := []struct {
		name string
		err  error
	}{
		{
			name: "unrelated_400_mentioning_start",
			err: &apiclient.APIError{
				StatusCode: http.StatusBadRequest,
				Code:       "invalid_request",
				Message:    "cannot start conversation: invalid participant",
			},
		},
		{
			name: "unrelated_400_start_time",
			err: &apiclient.APIError{
				StatusCode: http.StatusBadRequest,
				Code:       "invalid_request",
				Message:    "start_time must be RFC3339",
			},
		},
		{
			name: "non_400_with_phrase",
			err: &apiclient.APIError{
				StatusCode: http.StatusInternalServerError,
				Code:       "internal_error",
				Message:    "invalid 'start' parameter",
			},
		},
	}
	for _, tc := range negCases {
		t.Run(tc.name, func(t *testing.T) {
			if isUnsupportedTailError(tc.err) {
				t.Fatalf("isUnsupportedTailError(%v) = true, want false", tc.err)
			}
		})
	}
	if !isUnsupportedTailError(&apiclient.APIError{
		StatusCode: http.StatusBadRequest,
		Code:       "invalid_request",
		Message:    "invalid 'start' parameter: must be head",
	}) {
		t.Fatal("isUnsupportedTailError(400 invalid 'start' parameter) = false, want true")
	}

	// End-to-end: read_messages with default start=tail receiving an unrelated
	// 400 mentioning "start" surfaces the Hub's original error, not tail guidance.
	fakeHub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/v1/experiments":
			_ = json.NewEncoder(w).Encode(map[string]any{"experiments": map[string]bool{experiments.MCPServer: true}})
		case r.URL.Path == "/api/v1/auth/me":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "u1", "email": "a@example.com"})
		case strings.HasSuffix(r.URL.Path, "/watch"):
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]any{
					"code":    "invalid_request",
					"message": "cannot start reading archived conversation",
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer fakeHub.Close()

	backend := NewBackend(BackendOptions{
		HubBaseURL:           fakeHub.URL,
		Transport:            fakeHub.Client().Transport,
		DisableTransportAuth: true,
	})
	srv, err := New(Options{Backend: backend})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	mcpTS := httptest.NewServer(srv.Handler())
	defer mcpTS.Close()

	ctx := context.Background()
	cl := mcp.NewClient(&mcp.Implementation{Name: "neg-tail-client", Version: "0.1"}, nil)
	sess, err := cl.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint: mcpTS.URL + "/mcp",
		HTTPClient: &http.Client{
			Transport: &staticHeaderTransport{
				base:    &http.Transport{DisableKeepAlives: true},
				headers: map[string]string{"Authorization": "Bearer scion_pat_test"},
			},
		},
	}, nil)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer func() { _ = sess.Close() }()

	res, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "read_messages",
		Arguments: map[string]any{"conversation_id": "conv-archived"},
	})
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if !res.IsError {
		t.Fatalf("expected tool error, got success")
	}
	got := res.Content[0].(*mcp.TextContent).Text
	if strings.Contains(got, "from_start=true") {
		t.Fatalf("unrelated 400 mentioning 'start' was misclassified as unsupported tail: %q", got)
	}
	if !strings.Contains(got, "cannot start reading archived conversation") {
		t.Fatalf("expected original Hub 400 message, got: %q", got)
	}
}

// TestStandalone_NoRedirectFollowed verifies Audit L2: no standalone Hub client
// (health probe, /api/v1/experiments probe, or /api/v1/auth/me) follows HTTP
// redirects.
func TestStandalone_NoRedirectFollowed(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	var targetHits atomic.Int32
	redirectTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok","name":"hub.mcp_server","enabled":true}`))
	}))
	defer redirectTarget.Close()

	redirectingHub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, redirectTarget.URL+r.URL.RequestURI(), http.StatusFound)
	}))
	defer redirectingHub.Close()

	opts := BackendOptions{
		HubBaseURL:           redirectingHub.URL,
		Transport:            redirectingHub.Client().Transport,
		DisableTransportAuth: false,
	}

	t.Run("health_probe", func(t *testing.T) {
		probe := NewHubHealthProbe(opts)
		if err := probe(context.Background()); err == nil {
			t.Fatal("NewHubHealthProbe followed redirect and succeeded, want error")
		}
		if hits := targetHits.Load(); hits != 0 {
			t.Fatalf("redirect target received %d hits from health probe, want 0", hits)
		}
	})

	backend := NewBackend(opts)
	cred := Credential{Bearer: "scion_pat_noredirect"}

	t.Run("experiment_probe", func(t *testing.T) {
		if _, err := backend.ExperimentEnabled(context.Background(), cred, "hub.mcp_server"); err == nil {
			t.Fatal("ExperimentEnabled followed redirect and succeeded, want error")
		}
		if hits := targetHits.Load(); hits != 0 {
			t.Fatalf("redirect target received %d hits from experiment probe, want 0", hits)
		}
	})

	t.Run("auth_me", func(t *testing.T) {
		if _, err := backend.Me(context.Background(), cred); err == nil {
			t.Fatal("Me followed redirect and succeeded, want error")
		}
		if hits := targetHits.Load(); hits != 0 {
			t.Fatalf("redirect target received %d hits from /auth/me, want 0", hits)
		}
	})
}

// TestFormatHubToolError_NonJSONBodiesRedactedForAllStatuses verifies Audit L3:
// non-JSON upstream responses for any HTTP status return a fixed message with
// the status code and never echo the upstream body into MCP tool errors.
func TestFormatHubToolError_NonJSONBodiesRedactedForAllStatuses(t *testing.T) {
	statuses := []int{
		http.StatusBadRequest,
		http.StatusNotFound,
		http.StatusInternalServerError,
		http.StatusBadGateway,
		http.StatusServiceUnavailable,
	}
	const secretBody = "<html><body>SECRET-UPSTREAM-STACK-TRACE-9911</body></html>"
	for _, code := range statuses {
		got := formatHubToolError(&apiclient.APIError{
			StatusCode:  code,
			Message:     secretBody,
			NonJSONBody: true,
		})
		if strings.Contains(got, "SECRET-UPSTREAM-STACK-TRACE-9911") || strings.Contains(got, "<html>") {
			t.Errorf("status %d: non-JSON body leaked into tool error: %q", code, got)
		}
		if !strings.Contains(got, fmt.Sprintf("status %d", code)) {
			t.Errorf("status %d: tool error %q missing status code", code, got)
		}
	}

	// Structured JSON Hub errors still preserve code and message.
	jsonGot := formatHubToolError(&apiclient.APIError{
		StatusCode: http.StatusBadGateway,
		Code:       "broker_unreachable",
		Message:    "runtime broker offline",
	})
	if !strings.Contains(jsonGot, "broker_unreachable") || !strings.Contains(jsonGot, "runtime broker offline") {
		t.Fatalf("structured JSON error not preserved: %q", jsonGot)
	}

	// End-to-end tool call with a 502 HTML body from an upstream load balancer.
	fakeHub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/experiments":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"experiments": map[string]bool{experiments.MCPServer: true}})
		case "/api/v1/auth/me":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "u1", "email": "a@example.com"})
		default:
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(secretBody))
		}
	}))
	defer fakeHub.Close()

	backend := NewBackend(BackendOptions{
		HubBaseURL:           fakeHub.URL,
		Transport:            fakeHub.Client().Transport,
		DisableTransportAuth: true,
	})
	srv, err := New(Options{Backend: backend})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	mcpTS := httptest.NewServer(srv.Handler())
	defer mcpTS.Close()

	ctx := context.Background()
	cl := mcp.NewClient(&mcp.Implementation{Name: "l3-client", Version: "0.1"}, nil)
	sess, err := cl.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint: mcpTS.URL + "/mcp",
		HTTPClient: &http.Client{
			Transport: &staticHeaderTransport{
				base:    &http.Transport{DisableKeepAlives: true},
				headers: map[string]string{"Authorization": "Bearer scion_pat_test"},
			},
		},
	}, nil)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer func() { _ = sess.Close() }()

	res, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name: "send_message",
		Arguments: map[string]any{
			"project": "11111111-1111-1111-1111-111111111111",
			"agent":   "echo-1",
			"text":    "hello",
		},
	})
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if !res.IsError {
		t.Fatalf("expected tool error on 502 HTML, got success")
	}
	got := res.Content[0].(*mcp.TextContent).Text
	if strings.Contains(got, "SECRET-UPSTREAM-STACK-TRACE-9911") || strings.Contains(got, "<html>") {
		t.Fatalf("502 HTML body leaked into tool error: %q", got)
	}
	if !strings.Contains(got, "status 502") {
		t.Fatalf("expected fixed message with status 502, got: %q", got)
	}
}

// TestStandalone_ShutdownDrainsInFlightWaitForMessages verifies R1: in
// standalone mode with a 30s wait_for_messages blocked on a remote Hub that
// does not end /watch early, calling BeginShutdown + cancelling Serve's context
// ends the in-flight tool call promptly with a normal cursor-preserving result
// (not a dropped connection or transport error), finishes Serve well within
// ShutdownTimeout, and leaks no goroutines.
func TestStandalone_ShutdownDrainsInFlightWaitForMessages(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	watchEntered := make(chan struct{}, 1)
	watchCancelled := make(chan struct{}, 1)
	fakeHub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/experiments":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"experiments": map[string]bool{experiments.MCPServer: true}})
		case r.URL.Path == "/api/v1/auth/me":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "u1", "email": "a@example.com"})
		case r.URL.Path == "/healthz":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok"})
		case strings.HasSuffix(r.URL.Path, "/watch"):
			select {
			case watchEntered <- struct{}{}:
			default:
			}
			// Hold the long-poll for 30s unless the standalone MCP cancels it.
			select {
			case <-r.Context().Done():
				select {
				case watchCancelled <- struct{}{}:
				default:
				}
			case <-time.After(30 * time.Second):
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer fakeHub.Close()

	baseGoroutines := runtime.NumGoroutine()

	hubTransport := fakeHub.Client().Transport.(*http.Transport).Clone()
	hubTransport.DisableKeepAlives = true
	backendOpts := BackendOptions{
		HubBaseURL:           fakeHub.URL,
		Transport:            hubTransport,
		DisableTransportAuth: false,
	}
	var drainCtxUsed atomic.Bool
	srv, err := New(Options{
		Backend:         NewBackend(backendOpts),
		HubHealthProbe:  NewHubHealthProbe(backendOpts),
		ShutdownTimeout: 10 * time.Second,
		ShutdownContext: func(parent context.Context) (context.Context, context.CancelFunc) {
			drainCtxUsed.Store(true)
			return context.WithTimeout(parent, 5*time.Second)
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

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cl := mcp.NewClient(&mcp.Implementation{Name: "standalone-shutdown-client", Version: "1.0"}, nil)
	sess, err := cl.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint: "http://" + ln.Addr().String() + "/mcp",
		HTTPClient: &http.Client{
			Transport: &staticHeaderTransport{
				base:    &http.Transport{DisableKeepAlives: true},
				headers: map[string]string{"Authorization": "Bearer scion_pat_shutdown"},
			},
		},
	}, nil)
	if err != nil {
		srvCancel()
		t.Fatalf("Connect: %v", err)
	}
	defer func() { _ = sess.Close() }()

	type callResult struct {
		res *mcp.CallToolResult
		err error
	}
	waitCh := make(chan callResult, 1)
	go func() {
		res, err := sess.CallTool(ctx, &mcp.CallToolParams{
			Name: "wait_for_messages",
			Arguments: map[string]any{
				"conversation_id": "conv-shutdown",
				"cursor":          "cur-42",
				"timeout_seconds": 30,
			},
		})
		waitCh <- callResult{res: res, err: err}
	}()

	select {
	case <-watchEntered:
	case <-time.After(3 * time.Second):
		srvCancel()
		t.Fatal("wait_for_messages did not reach Hub /watch")
	}

	start := time.Now()
	srv.BeginShutdown()
	srvCancel()

	var cr callResult
	select {
	case cr = <-waitCh:
	case <-time.After(3 * time.Second):
		t.Fatal("in-flight wait_for_messages did not return promptly on standalone shutdown")
	}
	if cr.err != nil {
		t.Fatalf("wait_for_messages returned transport/protocol error on shutdown: %v", cr.err)
	}
	if cr.res == nil || cr.res.IsError {
		t.Fatalf("wait_for_messages returned tool error on shutdown: %+v", cr.res)
	}
	var out WaitForMessagesOutput
	if err := json.Unmarshal([]byte(cr.res.Content[0].(*mcp.TextContent).Text), &out); err != nil {
		t.Fatalf("unmarshal WaitForMessagesOutput: %v", err)
	}
	if !out.TimedOut || out.NextCursor != "cur-42" {
		t.Fatalf("shutdown WaitForMessagesOutput = %+v, want TimedOut=true NextCursor=cur-42", out)
	}

	select {
	case err := <-srvDone:
		if err != nil {
			t.Fatalf("Serve returned error on shutdown: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Serve did not exit promptly after shutdown")
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("standalone shutdown took %s, want well under 10s budget", elapsed)
	}
	if !drainCtxUsed.Load() {
		t.Fatal("expected ShutdownContext hook to be invoked during standalone Serve shutdown")
	}
	select {
	case <-watchCancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("upstream Hub /watch request context was not cancelled on standalone shutdown")
	}

	// Verify no goroutine leak after closing client session.
	_ = sess.Close()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if runtime.NumGoroutine() <= baseGoroutines+4 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if after := runtime.NumGoroutine(); after > baseGoroutines+4 {
		t.Fatalf("goroutine count grew from %d to %d after standalone shutdown", baseGoroutines, after)
	}
}
