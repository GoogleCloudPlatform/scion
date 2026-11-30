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

package main

import (
	"context"
	"encoding/json"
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

	"github.com/GoogleCloudPlatform/scion/pkg/mcpserver"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestConfigValidate(t *testing.T) {
	base := Config{
		MCPURL:          "https://mcp.example.com/mcp",
		Token:           "scion_pat_test",
		ConversationID:  "conv-1",
		ResumeTotal:     2,
		ResumeKillAfter: 1,
	}
	if err := base.Validate(); err != nil {
		t.Fatalf("valid config failed: %v", err)
	}

	// Loopback http:// is allowed without AllowInsecureHTTP.
	loopback := base
	loopback.MCPURL = "http://127.0.0.1:9820/mcp"
	if err := loopback.Validate(); err != nil {
		t.Fatalf("loopback http config failed: %v", err)
	}

	// Non-loopback http:// is allowed when AllowInsecureHTTP is explicitly true.
	explicitHTTP := base
	explicitHTTP.MCPURL = "http://mcp.internal.example/mcp"
	explicitHTTP.AllowInsecureHTTP = true
	if err := explicitHTTP.Validate(); err != nil {
		t.Fatalf("explicit AllowInsecureHTTP config failed: %v", err)
	}

	cases := []struct {
		name    string
		mutate  func(*Config)
		wantErr string
	}{
		{"missing_url", func(c *Config) { c.MCPURL = "" }, "SCION_MCP_URL"},
		{"non_loopback_http_refused", func(c *Config) { c.MCPURL = "http://mcp.example.com/mcp" }, "plaintext http://"},
		{"missing_token", func(c *Config) { c.Token = "" }, "SCION_MCP_TOKEN"},
		{"both_tokens", func(c *Config) { c.FederationToken = "fed-jwt" }, "only one"},
		{"missing_target", func(c *Config) { c.ConversationID = ""; c.Project = "p1"; c.Agent = "" }, "SCION_MCP_CONVERSATION"},
		{"resume_total_lt_2", func(c *Config) { c.ResumeTotal = 1 }, "resume-total"},
		{"resume_kill_ge_total", func(c *Config) { c.ResumeKillAfter = 2 }, "resume-kill-after"},
		{"b7_partial_auto_revoke", func(c *Config) { c.HubURL = "https://hub.example.com"; c.RevokeTokenID = "tok-1" }, "SCION_HUB_SESSION_TOKEN"},
		{"b7_uat_as_session_token_refused", func(c *Config) {
			c.HubURL = "https://hub.example.com"
			c.RevokeTokenID = "tok-1"
			c.HubSessionToken = "scion_pat_not_a_session"
		}, "not a UAT"},
		{"b7_non_loopback_http_hub_refused", func(c *Config) {
			c.HubURL = "http://hub.example.com"
			c.RevokeTokenID = "tok-1"
			c.HubSessionToken = "eyJ-owner-session"
		}, "plaintext http://"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := base
			tc.mutate(&cfg)
			err := cfg.Validate()
			if err == nil {
				t.Fatalf("expected validation error for %s", tc.name)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantErr)
			}
		})
	}
}

func TestConfigBudgetForScenarios(t *testing.T) {
	cfg := Config{
		EventTimeout:     20 * time.Second,
		HeartbeatTimeout: 45 * time.Second,
		TerminateTimeout: 45 * time.Second,
	}
	allBudget := cfg.BudgetForScenarios([]string{"b2", "b3", "b7"})
	// Must exceed worst-case sum of B2 (2*20+45=85) + B3 (4*20=80) + B7 (20+45=65) = 230s.
	if allBudget < 230*time.Second {
		t.Fatalf("BudgetForScenarios(all) = %s, want >= 230s", allBudget)
	}
}

// newFakeMCPServer creates an httptest.Server that answers go-sdk initialize
// and delegates events/stream requests to streamHandler.
func newFakeMCPServer(t *testing.T, wantAuth string, streamHandler func(w http.ResponseWriter, r *http.Request, cursor string)) *httptest.Server {
	t.Helper()
	mcpSrv := mcp.NewServer(&mcp.Implementation{Name: "fake-mcp", Version: "1.0"}, nil)
	sdkHandler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return mcpSrv }, &mcp.StreamableHTTPOptions{
		Stateless: true,
	})
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != wantAuth {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Method == http.MethodPost && r.Header.Get("Mcp-Method") == "events/stream" {
			var body struct {
				Params struct {
					Cursor string `json:"cursor"`
				} `json:"params"`
			}
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &body)
			streamHandler(w, r, body.Params.Cursor)
			return
		}
		sdkHandler.ServeHTTP(w, r)
	}))
}

func writeSSE(w http.ResponseWriter, flusher http.Flusher, method string, params any) {
	payload, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
		"params":  params,
	})
	_, _ = fmt.Fprintf(w, "data: %s\n\n", payload)
	flusher.Flush()
}

func TestProbe_RunB2_CorrelatesReplyAndMeasuresLatency(t *testing.T) {
	ts := newFakeMCPServer(t, "Bearer scion_pat_b2", func(w http.ResponseWriter, _ *http.Request, _ string) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		writeSSE(w, flusher, "notifications/events/active", map[string]any{
			"cursor":      "v1.conv-1.0",
			"truncated":   false,
			"heartbeatMs": 500,
		})
		// Emit an unrelated event first; B2 must skip it and correlate to "PONG target-nonce".
		writeSSE(w, flusher, "notifications/events/event", mcpserver.EventOccurrence{
			EventID:   "msg:m0",
			Name:      mcpserver.EventNameConversationMessageCreated,
			Timestamp: time.Now().UTC(),
			Cursor:    "v1.conv-1.1",
			Data:      mcpserver.MessageDTO{ID: "m0", ConversationID: "conv-1", Text: "unrelated chatter"},
		})
		writeSSE(w, flusher, "notifications/events/event", mcpserver.EventOccurrence{
			EventID:   "msg:m1",
			Name:      mcpserver.EventNameConversationMessageCreated,
			Timestamp: time.Now().UTC().Add(-25 * time.Millisecond),
			Cursor:    "v1.conv-1.2",
			Data:      mcpserver.MessageDTO{ID: "m1", ConversationID: "conv-1", Text: "PONG target-nonce"},
		})
		writeSSE(w, flusher, "notifications/events/heartbeat", map[string]any{
			"cursor": "v1.conv-1.2",
		})
	})
	defer ts.Close()

	probe, err := NewProbe(Config{
		MCPURL:           ts.URL,
		Token:            "scion_pat_b2",
		ConversationID:   "conv-1",
		ExpectSubstring:  "target-nonce",
		EventTimeout:     5 * time.Second,
		HeartbeatTimeout: 5 * time.Second,
		TerminateTimeout: 5 * time.Second,
		ResumeTotal:      2,
		ResumeKillAfter:  1,
	})
	if err != nil {
		t.Fatalf("NewProbe: %v", err)
	}

	res, err := probe.RunB2(context.Background())
	if err != nil {
		t.Fatalf("RunB2: %v", err)
	}
	if res.ActiveCursor != "v1.conv-1.0" || res.EventID != "msg:m1" || res.EventText != "PONG target-nonce" || res.HeartbeatCursor != "v1.conv-1.2" {
		t.Fatalf("unexpected B2Result: %+v", res)
	}
	if res.EventLatency <= 0 || res.EventLatency > 2*time.Second {
		t.Fatalf("unexpected B2 EventLatency: %s", res.EventLatency)
	}
}

func TestProbe_RunB3_ResumeAndDedup(t *testing.T) {
	var streamCalls atomic.Int32
	var seenResumeCursor string
	var mu sync.Mutex

	ts := newFakeMCPServer(t, "Bearer scion_pat_b3", func(w http.ResponseWriter, r *http.Request, cursor string) {
		call := streamCalls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)

		if call == 1 {
			writeSSE(w, flusher, "notifications/events/active", map[string]any{"cursor": "v1.conv-1.0"})
			writeSSE(w, flusher, "notifications/events/event", mcpserver.EventOccurrence{
				EventID: "msg:m1", Name: mcpserver.EventNameConversationMessageCreated,
				Timestamp: time.Now().UTC(), Cursor: "v1.conv-1.1",
				Data: mcpserver.MessageDTO{ID: "m1", Text: "reply-1"},
			})
			// Hold open until client kills stream 1.
			<-r.Context().Done()
			return
		}

		mu.Lock()
		seenResumeCursor = cursor
		mu.Unlock()
		writeSSE(w, flusher, "notifications/events/active", map[string]any{"cursor": cursor})
		// Emit a duplicate of msg:m1 to verify client dedup, followed by msg:m2 and msg:m3.
		writeSSE(w, flusher, "notifications/events/event", mcpserver.EventOccurrence{
			EventID: "msg:m1", Name: mcpserver.EventNameConversationMessageCreated,
			Timestamp: time.Now().UTC(), Cursor: "v1.conv-1.1",
			Data: mcpserver.MessageDTO{ID: "m1", Text: "reply-1"},
		})
		writeSSE(w, flusher, "notifications/events/event", mcpserver.EventOccurrence{
			EventID: "msg:m2", Name: mcpserver.EventNameConversationMessageCreated,
			Timestamp: time.Now().UTC(), Cursor: "v1.conv-1.2",
			Data: mcpserver.MessageDTO{ID: "m2", Text: "reply-2"},
		})
		writeSSE(w, flusher, "notifications/events/event", mcpserver.EventOccurrence{
			EventID: "msg:m3", Name: mcpserver.EventNameConversationMessageCreated,
			Timestamp: time.Now().UTC(), Cursor: "v1.conv-1.3",
			Data: mcpserver.MessageDTO{ID: "m3", Text: "reply-3"},
		})
	})
	defer ts.Close()

	probe, err := NewProbe(Config{
		MCPURL:           ts.URL,
		Token:            "scion_pat_b3",
		ConversationID:   "conv-1",
		EventTimeout:     5 * time.Second,
		HeartbeatTimeout: 5 * time.Second,
		TerminateTimeout: 5 * time.Second,
		ResumeTotal:      3,
		ResumeKillAfter:  1,
	})
	if err != nil {
		t.Fatalf("NewProbe: %v", err)
	}

	res, err := probe.RunB3(context.Background())
	if err != nil {
		t.Fatalf("RunB3: %v", err)
	}
	mu.Lock()
	gotResume := seenResumeCursor
	mu.Unlock()
	if gotResume != "v1.conv-1.1" {
		t.Fatalf("stream 2 resume cursor = %q, want v1.conv-1.1", gotResume)
	}
	if len(res.BeforeKillIDs) != 1 || len(res.AfterResumeIDs) != 2 || res.TotalUniqueCount != 3 {
		t.Fatalf("unexpected B3Result: %+v", res)
	}
}

// TestProbe_RunB7_RealMCPServerAndRevokeRoute pins both:
// 1. The real Hub revoke route POST /api/v1/auth/tokens/{id}/revoke (via hubclient.Tokens().Revoke)
// 2. Real mcpserver.Server events/stream wire frames (notifications/events/active -> terminated{unauthorized}).
func TestProbe_RunB7_RealMCPServerAndRevokeRoute(t *testing.T) {
	var revoked atomic.Bool
	var revokeMethod, revokePath, revokeAuth string
	var mu sync.Mutex

	fakeHub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/auth/tokens/tok-123/revoke":
			mu.Lock()
			revokeMethod = r.Method
			revokePath = r.URL.Path
			revokeAuth = r.Header.Get("Authorization")
			mu.Unlock()
			revoked.Store(true)
			w.WriteHeader(http.StatusNoContent)
		case r.URL.Path == "/api/v1/auth/me":
			if revoked.Load() {
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": "unauthorized", "message": "token revoked"}})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "u-b7", "email": "b7@example.com"})
		case strings.HasSuffix(r.URL.Path, "/watch"):
			if revoked.Load() {
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": "unauthorized", "message": "token revoked"}})
				return
			}
			// Return immediate empty poll on wait=0, short poll otherwise so revocation is detected quickly.
			if r.URL.Query().Get("wait") == "0s" || r.URL.Query().Get("wait") == "0" {
				_ = json.NewEncoder(w).Encode(map[string]any{"events": []any{}, "nextCursor": "v1.conv-b7.0"})
				return
			}
			select {
			case <-time.After(100 * time.Millisecond):
				if revoked.Load() {
					w.WriteHeader(http.StatusUnauthorized)
					_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": "unauthorized", "message": "token revoked"}})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"events": []any{}, "nextCursor": "v1.conv-b7.0", "timedOut": true})
			case <-r.Context().Done():
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer fakeHub.Close()

	backend := mcpserver.NewBackend(mcpserver.BackendOptions{
		HubBaseURL:           fakeHub.URL,
		Transport:            fakeHub.Client().Transport,
		DisableTransportAuth: true,
		ExperimentChecker: func(context.Context, mcpserver.Credential, string) (bool, error) {
			return true, nil
		},
	})
	mcpSrv, err := mcpserver.New(mcpserver.Options{
		Backend:    backend,
		StreamWait: 150 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("mcpserver.New: %v", err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	srvCtx, srvCancel := context.WithCancel(context.Background())
	srvDone := make(chan error, 1)
	go func() { srvDone <- mcpSrv.Serve(srvCtx, ln) }()
	defer func() {
		srvCancel()
		if err := <-srvDone; err != nil {
			t.Errorf("mcpSrv.Serve: %v", err)
		}
	}()

	probe, err := NewProbe(Config{
		MCPURL:           "http://" + ln.Addr().String() + "/mcp",
		Token:            "scion_pat_b7_live_shape",
		ConversationID:   "conv-b7",
		HubURL:           fakeHub.URL,
		HubSessionToken:  "eyJ-owner-session-jwt",
		RevokeTokenID:    "tok-123",
		ExpectReason:     "unauthorized",
		EventTimeout:     5 * time.Second,
		HeartbeatTimeout: 5 * time.Second,
		TerminateTimeout: 5 * time.Second,
		ResumeTotal:      2,
		ResumeKillAfter:  1,
	})
	if err != nil {
		t.Fatalf("NewProbe: %v", err)
	}

	res, err := probe.RunB7(context.Background())
	if err != nil {
		t.Fatalf("RunB7 against real mcpserver.Server: %v", err)
	}
	if res.Reason != "unauthorized" {
		t.Fatalf("B7 reason = %q, want unauthorized", res.Reason)
	}

	mu.Lock()
	gotMethod, gotPath, gotAuth := revokeMethod, revokePath, revokeAuth
	mu.Unlock()
	if gotMethod != http.MethodPost || gotPath != "/api/v1/auth/tokens/tok-123/revoke" || gotAuth != "Bearer eyJ-owner-session-jwt" {
		t.Fatalf("revoke call = (%s %s, %q), want (POST /api/v1/auth/tokens/tok-123/revoke, Bearer eyJ-owner-session-jwt)", gotMethod, gotPath, gotAuth)
	}
}
