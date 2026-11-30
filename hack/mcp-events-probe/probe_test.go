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

	cases := []struct {
		name   string
		mutate func(*Config)
	}{
		{"missing_url", func(c *Config) { c.MCPURL = "" }},
		{"missing_token", func(c *Config) { c.Token = "" }},
		{"both_tokens", func(c *Config) { c.FederationToken = "fed-jwt" }},
		{"missing_target", func(c *Config) { c.ConversationID = ""; c.Project = "p1"; c.Agent = "" }},
		{"resume_total_lt_2", func(c *Config) { c.ResumeTotal = 1 }},
		{"resume_kill_ge_total", func(c *Config) { c.ResumeKillAfter = 2 }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := base
			tc.mutate(&cfg)
			if err := cfg.Validate(); err == nil {
				t.Fatalf("expected validation error for %s", tc.name)
			}
		})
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

func TestProbe_RunB2(t *testing.T) {
	ts := newFakeMCPServer(t, "Bearer scion_pat_b2", func(w http.ResponseWriter, _ *http.Request, _ string) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		writeSSE(w, flusher, "notifications/events/active", map[string]any{
			"cursor":      "v1.conv-1.0",
			"truncated":   false,
			"heartbeatMs": 500,
		})
		writeSSE(w, flusher, "notifications/events/event", mcpserver.EventOccurrence{
			EventID:   "msg:m1",
			Name:      mcpserver.EventNameConversationMessageCreated,
			Timestamp: time.Now().UTC(),
			Cursor:    "v1.conv-1.1",
			Data:      mcpserver.MessageDTO{ID: "m1", ConversationID: "conv-1", Text: "PONG b2"},
		})
		writeSSE(w, flusher, "notifications/events/heartbeat", map[string]any{
			"cursor": "v1.conv-1.1",
		})
	})
	defer ts.Close()

	probe, err := NewProbe(Config{
		MCPURL:           ts.URL,
		Token:            "scion_pat_b2",
		ConversationID:   "conv-1",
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
	if res.ActiveCursor != "v1.conv-1.0" || res.EventID != "msg:m1" || res.EventText != "PONG b2" || res.HeartbeatCursor != "v1.conv-1.1" {
		t.Fatalf("unexpected B2Result: %+v", res)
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

func TestProbe_RunB7_RevocationTerminated(t *testing.T) {
	revoked := make(chan struct{})
	ts := newFakeMCPServer(t, "Bearer scion_pat_b7", func(w http.ResponseWriter, r *http.Request, _ string) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		writeSSE(w, flusher, "notifications/events/active", map[string]any{"cursor": "v1.conv-1.0"})
		select {
		case <-revoked:
			writeSSE(w, flusher, "notifications/events/terminated", map[string]any{
				"reason": "unauthorized",
				"error":  map[string]any{"code": -32021, "message": "token revoked"},
			})
		case <-r.Context().Done():
		}
	})
	defer ts.Close()

	probe, err := NewProbe(Config{
		MCPURL:           ts.URL,
		Token:            "scion_pat_b7",
		ConversationID:   "conv-1",
		EventTimeout:     5 * time.Second,
		HeartbeatTimeout: 5 * time.Second,
		TerminateTimeout: 5 * time.Second,
		ResumeTotal:      2,
		ResumeKillAfter:  1,
		ExpectReason:     "unauthorized",
		OnRevoke: func(context.Context) error {
			close(revoked)
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewProbe: %v", err)
	}

	res, err := probe.RunB7(context.Background())
	if err != nil {
		t.Fatalf("RunB7: %v", err)
	}
	if res.Reason != "unauthorized" {
		t.Fatalf("B7 reason = %q, want unauthorized", res.Reason)
	}
}

func TestProbe_RunB7_HubAPITokenRevoke(t *testing.T) {
	var deletePath string
	var deleteAuth string
	revoked := make(chan struct{})

	fakeHub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			deletePath = r.URL.Path
			deleteAuth = r.Header.Get("Authorization")
			close(revoked)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer fakeHub.Close()

	ts := newFakeMCPServer(t, "Bearer scion_pat_b7_hub", func(w http.ResponseWriter, r *http.Request, _ string) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		writeSSE(w, flusher, "notifications/events/active", map[string]any{"cursor": "v1.conv-1.0"})
		select {
		case <-revoked:
			writeSSE(w, flusher, "notifications/events/terminated", map[string]any{"reason": "unauthorized"})
		case <-r.Context().Done():
		}
	})
	defer ts.Close()

	probe, err := NewProbe(Config{
		MCPURL:           ts.URL,
		Token:            "scion_pat_b7_hub",
		ConversationID:   "conv-1",
		HubURL:           fakeHub.URL,
		HubToken:         "admin-jwt",
		RevokeTokenID:    "tok-123",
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
		t.Fatalf("RunB7: %v", err)
	}
	if res.Reason != "unauthorized" {
		t.Fatalf("B7 reason = %q, want unauthorized", res.Reason)
	}
	if deletePath != "/api/v1/tokens/tok-123" || !strings.HasPrefix(deleteAuth, "Bearer admin-jwt") {
		t.Fatalf("hub revoke request = (%q, %q), want (/api/v1/tokens/tok-123, Bearer admin-jwt)", deletePath, deleteAuth)
	}
}
