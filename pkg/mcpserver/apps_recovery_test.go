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
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type syncLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func collectRecoveryText(content []mcp.Content) string {
	var b strings.Builder
	for _, c := range content {
		if tc, ok := c.(*mcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String()
}

func TestMCPApps_OwnerAvailabilityAndRecentChecksProjection(t *testing.T) {
	ctx := context.Background()
	var appsEnabled atomic.Bool
	appsEnabled.Store(true)

	artID := uuid.NewString()
	const (
		privateSecret = "PRIVATE-RESULT-RECEIPT-8842"
		rawErrDetail  = "RAW-INTERNAL-ERROR-DETAIL-9911"
		cursorSecret  = "sealed-cursor-opaque-7733"
		viewerSecret  = "ada-secret-identity-token"
	)

	var populated atomic.Bool
	var gotQueryLimit atomic.Int64
	var gotQueryVersion atomic.Int64

	reqIDs := make([]string, 7)
	for i := range reqIDs {
		reqIDs[i] = uuid.NewString()
	}

	fakeHub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/auth/me":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":            "user-ada",
				"email":         "ada@example.com",
				"displayName":   "Ada",
				"principalKind": "user",
			})
		case "/api/v1/artifacts/" + artID + "/app/load":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"seq":               1,
				"ownerDisplayName":  "analyst",
				"ownerAvailability": "auto_wake",
				"digest":            "sha256-test",
				"actions":           json.RawMessage(`[{"name":"checkStatus","label":"Check status","mode":"typed","input":{},"output":{"status":{"kind":"string"}}}]`),
				"enabled":           true,
				"binding":           "ab1.signed-binding-secret",
				"expiresAt":         "2026-12-25T18:00:00Z",
			})
		case "/api/v1/artifacts/" + artID + "/app/requests":
			if r.Method != http.MethodGet {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			v, _ := strconv.Atoi(r.URL.Query().Get("version"))
			l, _ := strconv.Atoi(r.URL.Query().Get("limit"))
			gotQueryVersion.Store(int64(v))
			gotQueryLimit.Store(int64(l))

			if !populated.Load() {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"requests": []any{},
				})
				return
			}
			// Return 7 rows (including 1 mismatched seq and extra sensitive fields)
			// to verify strict field allowlist, seq filtering, and limit=5 cap.
			rows := make([]map[string]any, 0, len(reqIDs))
			for i, id := range reqIDs {
				seq := 1
				if i == 0 {
					seq = 99 // mismatched version must be dropped
				}
				rows = append(rows, map[string]any{
					"id":          id,
					"seq":         seq,
					"action":      "checkStatus",
					"state":       "completed",
					"revision":    2,
					"createdAt":   "2026-12-25T17:50:00Z",
					"deadline":    "2026-12-25T17:55:00Z",
					"completedAt": "2026-12-25T17:50:05Z",
					"result":      map[string]any{"status": privateSecret},
					"error":       rawErrDetail,
					"input":       map[string]any{"secret": "input-leak"},
					"viewerId":    viewerSecret,
				})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"requests":   rows,
				"nextCursor": cursorSecret,
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(fakeHub.Close)

	var logBuf syncLogBuffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	backend := NewBackend(BackendOptions{
		HubBaseURL:           fakeHub.URL,
		Transport:            fakeHub.Client().Transport,
		DisableTransportAuth: true,
		ExperimentChecker: func(_ context.Context, _ Credential, name string) (bool, error) {
			switch name {
			case "hub.mcp_server":
				return true, nil
			case "hub.artifacts_apps":
				return appsEnabled.Load(), nil
			default:
				return false, nil
			}
		},
	})
	srv, err := New(Options{
		Backend:    backend,
		PublicURL:  "https://scion.example.com/mcp",
		WebBaseURL: "https://scion.example.com",
		Logger:     logger,
		VerifyInteractiveHost: func(_ context.Context, _ *mcp.CallToolRequest) bool {
			return true
		},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	sess := connectMCPAppClient(t, ctx, ts.URL+"/mcp", "scion_pat_ada", true)

	// 1. app_load projects ownerAvailability into _meta["scion/app"] only.
	loadRes, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name: "app_load",
		Arguments: map[string]any{
			"artifact_id": artID,
			"mount_id":    "mount-avail-1",
			"seq":         1,
		},
	})
	if err != nil {
		t.Fatalf("app_load: %v", err)
	}
	if loadRes.IsError {
		t.Fatalf("app_load IsError: %+v", loadRes.Content)
	}
	loadText := collectRecoveryText(loadRes.Content)
	loadSC, _ := json.Marshal(loadRes.StructuredContent)
	if strings.Contains(loadText, "auto_wake") || strings.Contains(string(loadSC), "auto_wake") {
		t.Fatalf("app_load leaked ownerAvailability into model-visible Content or StructuredContent: text=%q sc=%s", loadText, string(loadSC))
	}
	metaLoadBytes, _ := json.Marshal(loadRes.Meta[mcpAppMetaKey])
	var loaded AppLoadResult
	if err := json.Unmarshal(metaLoadBytes, &loaded); err != nil {
		t.Fatalf("unmarshal app_load _meta: %v", err)
	}
	if loaded.OwnerAvailability != "auto_wake" {
		t.Fatalf("AppLoadResult.OwnerAvailability = %q, want %q", loaded.OwnerAvailability, "auto_wake")
	}

	// 2. app_recent_checks input validation (seq <= 0, invalid artifact_id).
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"seq_zero", map[string]any{"artifact_id": artID, "seq": 0}},
		{"seq_negative", map[string]any{"artifact_id": artID, "seq": -2}},
		{"bad_artifact_id", map[string]any{"artifact_id": "../other", "seq": 1}},
	} {
		res, err := sess.CallTool(ctx, &mcp.CallToolParams{
			Name:      "app_recent_checks",
			Arguments: tc.args,
		})
		if err != nil {
			t.Fatalf("app_recent_checks(%s) transport err: %v", tc.name, err)
		}
		if !res.IsError {
			t.Fatalf("app_recent_checks(%s) succeeded, want IsError=true", tc.name)
		}
	}

	// 3. app_recent_checks empty result.
	emptyRes, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name: "app_recent_checks",
		Arguments: map[string]any{
			"artifact_id": artID,
			"seq":         1,
		},
	})
	if err != nil {
		t.Fatalf("app_recent_checks(empty): %v", err)
	}
	if emptyRes.IsError {
		t.Fatalf("app_recent_checks(empty) IsError: %+v", emptyRes.Content)
	}
	if gotQueryVersion.Load() != 1 || gotQueryLimit.Load() != 5 {
		t.Fatalf("Hub query params = (version=%d, limit=%d), want (1, 5)", gotQueryVersion.Load(), gotQueryLimit.Load())
	}
	emptyText := collectRecoveryText(emptyRes.Content)
	emptySCBytes, _ := json.Marshal(emptyRes.StructuredContent)
	emptyMetaBytes, _ := json.Marshal(emptyRes.Meta[mcpAppMetaKey])
	var emptyMeta map[string]any
	if err := json.Unmarshal(emptyMetaBytes, &emptyMeta); err != nil {
		t.Fatalf("unmarshal empty _meta: %v", err)
	}
	if len(emptyMeta) != 1 {
		t.Fatalf("empty _meta keys = %v, want only [requests]", emptyMeta)
	}
	emptyReqs, ok := emptyMeta["requests"].([]any)
	if !ok || len(emptyReqs) != 0 {
		t.Fatalf("empty _meta.requests = %#v, want empty []", emptyMeta["requests"])
	}

	// 4. app_recent_checks populated result: constant summary, strict 6-field projection, limit=5 cap, seq filter.
	populated.Store(true)
	popRes, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name: "app_recent_checks",
		Arguments: map[string]any{
			"artifact_id": artID,
			"seq":         1,
		},
	})
	if err != nil {
		t.Fatalf("app_recent_checks(populated): %v", err)
	}
	if popRes.IsError {
		t.Fatalf("app_recent_checks(populated) IsError: %+v", popRes.Content)
	}
	popText := collectRecoveryText(popRes.Content)
	popSCBytes, _ := json.Marshal(popRes.StructuredContent)
	if popText != emptyText {
		t.Fatalf("model-visible summary text changed between empty and populated:\nempty: %q\npop:   %q", emptyText, popText)
	}
	if string(popSCBytes) != string(emptySCBytes) {
		t.Fatalf("model-visible StructuredContent changed between empty and populated:\nempty: %s\npop:   %s", string(emptySCBytes), string(popSCBytes))
	}

	popMetaBytes, _ := json.Marshal(popRes.Meta[mcpAppMetaKey])
	var popMeta map[string]any
	if err := json.Unmarshal(popMetaBytes, &popMeta); err != nil {
		t.Fatalf("unmarshal populated _meta: %v", err)
	}
	if len(popMeta) != 1 {
		t.Fatalf("populated _meta keys = %v, want only [requests]", popMeta)
	}
	popReqs, ok := popMeta["requests"].([]any)
	if !ok || len(popReqs) != 5 {
		t.Fatalf("populated _meta.requests len = %d, want 5 (bounded cap after seq filter)", len(popReqs))
	}
	allowedKeys := map[string]bool{
		"id":        true,
		"seq":       true,
		"action":    true,
		"state":     true,
		"revision":  true,
		"createdAt": true,
	}
	for i, rawItem := range popReqs {
		item, ok := rawItem.(map[string]any)
		if !ok {
			t.Fatalf("item[%d] not object: %#v", i, rawItem)
		}
		if len(item) != len(allowedKeys) {
			t.Fatalf("item[%d] keys = %v, want exact 6 keys %v", i, item, allowedKeys)
		}
		for k := range item {
			if !allowedKeys[k] {
				t.Fatalf("item[%d] contains forbidden key %q", i, k)
			}
		}
		if item["id"] == reqIDs[0] {
			t.Fatalf("item[%d] included mismatched-seq request %s", i, reqIDs[0])
		}
	}

	// Verify no private data, request IDs, results, raw errors, cursors, or identities leaked to text, SC, _meta, or logs.
	for _, secret := range []string{privateSecret, rawErrDetail, cursorSecret, viewerSecret, "input-leak"} {
		if strings.Contains(popText, secret) || strings.Contains(string(popSCBytes), secret) || strings.Contains(string(popMetaBytes), secret) || strings.Contains(logBuf.String(), secret) {
			t.Fatalf("leaked secret %q into response or logs", secret)
		}
	}
	for _, id := range reqIDs {
		if strings.Contains(popText, id) || strings.Contains(string(popSCBytes), id) || strings.Contains(logBuf.String(), id) {
			t.Fatalf("leaked request ID %q into model-visible output or logs", id)
		}
	}

	// 5. Disabling hub.artifacts_apps denies app_recent_checks immediately (either
	// unregistered tool error or tool IsError=true).
	appsEnabled.Store(false)
	disabledRes, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name: "app_recent_checks",
		Arguments: map[string]any{
			"artifact_id": artID,
			"seq":         1,
		},
	})
	if err == nil && !disabledRes.IsError {
		t.Fatal("app_recent_checks succeeded when hub.artifacts_apps disabled, want error")
	}
}

func TestMCPApps_ClampUnknownEnums(t *testing.T) {
	ctx := context.Background()
	artID := uuid.NewString()
	reqKnownID := uuid.NewString()
	reqUnknownID := uuid.NewString()

	fakeHub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/auth/me":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":            "user-ada",
				"email":         "ada@example.com",
				"displayName":   "Ada",
				"principalKind": "user",
			})
		case "/api/v1/artifacts/" + artID + "/app/load":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"seq":               1,
				"ownerDisplayName":  "analyst",
				"ownerAvailability": "unexpected_availability_value",
				"actions":           json.RawMessage(`[]`),
				"enabled":           true,
				"binding":           "ab1.signed",
			})
		case "/api/v1/artifacts/" + artID + "/app/requests":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"requests": []map[string]any{
					{
						"id":        reqKnownID,
						"seq":       1,
						"action":    "checkStatus",
						"state":     "completed",
						"revision":  2,
						"createdAt": "2026-12-25T17:50:00Z",
					},
					{
						"id":        reqUnknownID,
						"seq":       1,
						"action":    "checkStatus",
						"state":     "unexpected_state_value",
						"revision":  1,
						"createdAt": "2026-12-25T17:49:00Z",
					},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(fakeHub.Close)

	backend := NewBackend(BackendOptions{
		HubBaseURL:           fakeHub.URL,
		Transport:            fakeHub.Client().Transport,
		DisableTransportAuth: true,
		ExperimentChecker: func(_ context.Context, _ Credential, name string) (bool, error) {
			return name == "hub.mcp_server" || name == "hub.artifacts_apps", nil
		},
	})
	srv, err := New(Options{
		Backend:    backend,
		PublicURL:  "https://scion.example.com/mcp",
		WebBaseURL: "https://scion.example.com",
		VerifyInteractiveHost: func(_ context.Context, _ *mcp.CallToolRequest) bool {
			return true
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	sess := connectMCPAppClient(t, ctx, ts.URL+"/mcp", "scion_pat_ada", true)

	loadRes, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name: "app_load",
		Arguments: map[string]any{
			"artifact_id": artID,
			"mount_id":    "mount-clamp",
			"seq":         1,
		},
	})
	if err != nil || loadRes.IsError {
		t.Fatalf("app_load failed: err=%v res=%+v", err, loadRes)
	}
	metaLoadBytes, _ := json.Marshal(loadRes.Meta[mcpAppMetaKey])
	var loaded AppLoadResult
	if err := json.Unmarshal(metaLoadBytes, &loaded); err != nil {
		t.Fatalf("unmarshal AppLoadResult: %v", err)
	}
	if loaded.OwnerAvailability != "unavailable" {
		t.Fatalf("OwnerAvailability = %q, want %q for unknown enum value", loaded.OwnerAvailability, "unavailable")
	}

	checksRes, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name: "app_recent_checks",
		Arguments: map[string]any{
			"artifact_id": artID,
			"seq":         1,
		},
	})
	if err != nil || checksRes.IsError {
		t.Fatalf("app_recent_checks failed: err=%v res=%+v", err, checksRes)
	}
	metaChecksBytes, _ := json.Marshal(checksRes.Meta[mcpAppMetaKey])
	var checks AppRecentChecksResult
	if err := json.Unmarshal(metaChecksBytes, &checks); err != nil {
		t.Fatalf("unmarshal AppRecentChecksResult: %v", err)
	}
	if len(checks.Requests) != 2 {
		t.Fatalf("requests len = %d, want 2", len(checks.Requests))
	}
	if checks.Requests[0].State != "completed" {
		t.Fatalf("requests[0].State = %q, want %q", checks.Requests[0].State, "completed")
	}
	if checks.Requests[1].State != "unknown" {
		t.Fatalf("requests[1].State = %q, want %q for unknown enum value", checks.Requests[1].State, "unknown")
	}
}
