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
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// decodeAppLoadMeta verifies that res.Meta contains a non-nil mcpAppMetaKey
// entry and decodes it into AppLoadResult so missing metadata cannot silently
// unmarshal as a zero-valued struct.
func decodeAppLoadMeta(t *testing.T, res *mcp.CallToolResult) AppLoadResult {
	t.Helper()
	if res.Meta == nil {
		t.Fatal("CallToolResult.Meta is nil, expected app metadata")
	}
	appMeta, ok := res.Meta[mcpAppMetaKey]
	if !ok || appMeta == nil {
		t.Fatalf("CallToolResult.Meta is missing key %q", mcpAppMetaKey)
	}
	metaBytes, err := json.Marshal(appMeta)
	if err != nil {
		t.Fatalf("marshal _meta[%q]: %v", mcpAppMetaKey, err)
	}
	var out AppLoadResult
	if err := json.Unmarshal(metaBytes, &out); err != nil {
		t.Fatalf("unmarshal _meta[%q]: %v", mcpAppMetaKey, err)
	}
	return out
}

// TestMCPApps_AppLoad_NoUnconditionalCapabilitiesAndOldViewerGating verifies
// mixed-version rollout safety for per-action confirmation policies:
//  1. app_load must NEVER unconditionally inject capabilities (such as
//     "action_confirmation_v1") onto POST /api/v1/artifacts/{id}/app/load, so
//     an older/cached MCP shell stays gated even after the backend upgrades and
//     strict Hub JSON field allowlists are respected.
//  2. When Hub returns enabled=false for a policy-bearing manifest (declaring
//     confirmation: "always" / "none") loaded by an unaware caller omitting
//     "action_confirmation_v1", app_load handles enabled=false cleanly without
//     leaking bindings, state, or authored bundles, and app_action cannot bypass
//     the "always" action.
//  3. Unchanged manifests omitting actions[].confirmation continue working
//     normally without any capabilities negotiation.
func TestMCPApps_AppLoad_NoUnconditionalCapabilitiesAndOldViewerGating(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	var appsEnabled atomic.Bool
	appsEnabled.Store(true)
	var logBuf syncBuffer

	policyArtID := uuid.NewString()
	legacyArtID := uuid.NewString()
	legacyBinding := "ab1.eyJ2IjoxLCJhcnQiOiJsZWdhY3kifQ.sig123"
	adaToken := "scion_pat_ada_cap_test"

	var (
		mu              sync.Mutex
		capturedBodies  = make(map[string]map[string]any)
		bundleFetches   atomic.Int32
		actionPostCount atomic.Int32
		legacyActionOK  atomic.Int32
	)

	fakeHub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/v1/auth/me":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "user-ada", "email": "ada@example.com"})

		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/artifacts/"+policyArtID+"/app/load":
			raw, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, "read error", http.StatusBadRequest)
				return
			}
			var body map[string]any
			if err := json.Unmarshal(raw, &body); err != nil {
				http.Error(w, "bad json", http.StatusBadRequest)
				return
			}
			mu.Lock()
			capturedBodies[policyArtID] = body
			mu.Unlock()

			// Model PR A's server-side capability gate: require "action_confirmation_v1"
			// before issuing an actionable binding for a manifest declaring non-default
			// actions[].confirmation ("always" / "none").
			hasCap := false
			if rawCaps, ok := body["capabilities"].([]any); ok {
				for _, c := range rawCaps {
					if s, ok := c.(string); ok && s == "action_confirmation_v1" {
						hasCap = true
						break
					}
				}
			}
			if !hasCap {
				_ = json.NewEncoder(w).Encode(AppLoadResult{
					Seq:               2,
					OwnerDisplayName:  "Game Owner",
					OwnerAvailability: "available",
					Digest:            "sha256:policy-v2",
					Actions:           json.RawMessage(`[]`),
					Enabled:           false,
					// Include state in fixture to confirm defense-in-depth stripping when enabled=false.
					StateScope:    "shared",
					State:         json.RawMessage(`{"turn":"X","score_x":3}`),
					StateRevision: 4,
				})
				return
			}
			_ = json.NewEncoder(w).Encode(AppLoadResult{
				Seq:               2,
				OwnerDisplayName:  "Game Owner",
				OwnerAvailability: "available",
				Digest:            "sha256:policy-v2",
				Actions: json.RawMessage(`[
					{"name":"make_move","label":"Play cell","mode":"typed","confirmation":"none","input":{"cell":{"type":"integer","minimum":0,"maximum":8}},"output":{"ok":{"type":"boolean"}}},
					{"name":"reset_scores","label":"Reset board & scores","mode":"typed","confirmation":"always","input":{},"output":{"ok":{"type":"boolean"}}}
				]`),
				Enabled: true,
				Binding: "ab1.should-not-be-issued-to-unaware-caller.sig",
			})

		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/artifacts/"+legacyArtID+"/app/load":
			raw, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, "read error", http.StatusBadRequest)
				return
			}
			var body map[string]any
			if err := json.Unmarshal(raw, &body); err != nil {
				http.Error(w, "bad json", http.StatusBadRequest)
				return
			}
			// Mirror current Hub strict field allowlist: reject unexpected keys.
			for k := range body {
				if !slices.Contains([]string{"seq", "mountId", "surface"}, k) {
					w.WriteHeader(http.StatusBadRequest)
					_ = json.NewEncoder(w).Encode(map[string]any{"error": "unknown field " + k})
					return
				}
			}
			mu.Lock()
			capturedBodies[legacyArtID] = body
			mu.Unlock()

			_ = json.NewEncoder(w).Encode(AppLoadResult{
				Seq:               1,
				OwnerDisplayName:  "Legacy Owner",
				OwnerAvailability: "available",
				Digest:            "sha256:legacy-v1",
				Actions:           json.RawMessage(`[{"name":"check_status","label":"Check status","mode":"typed","input":{},"output":{"ok":{"type":"boolean"}}}]`),
				Enabled:           true,
				Binding:           legacyBinding,
				ExpiresAt:         time.Now().UTC().Add(10 * time.Minute).Format(time.RFC3339),
				StateScope:        "shared",
				State:             json.RawMessage(`{"status":"ready"}`),
				StateRevision:     2,
			})

		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/artifacts/"+policyArtID+"/app/requests":
			actionPostCount.Add(1)
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "binding required"})

		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/artifacts/"+legacyArtID+"/app/requests":
			legacyActionOK.Add(1)
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(AppCreateRequestResult{
				ID:       uuid.NewString(),
				Seq:      1,
				State:    "queued",
				Revision: 1,
				Deadline: time.Now().UTC().Add(2 * time.Minute).Format(time.RFC3339),
			})

		case strings.HasPrefix(r.URL.Path, "/api/v1/artifacts/"+policyArtID+"/versions/"):
			bundleFetches.Add(1)
			http.NotFound(w, r)

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	ts := newAppUnitTestServer(t, &appsEnabled, fakeHub, &logBuf)
	sess := connectMCPAppClient(t, ctx, ts.URL+"/mcp", adaToken, true)

	// 1. Old/unaware caller loading a manifest with non-default confirmation ("always" / "none").
	policyLoadRes, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name: "app_load",
		Arguments: map[string]any{
			"artifact_id":    policyArtID,
			"mount_id":       "m-old-viewer-1",
			"seq":            2,
			"include_bundle": true,
		},
	})
	if err != nil {
		t.Fatalf("app_load(policy artifact) transport err: %v", err)
	}
	if policyLoadRes.IsError {
		t.Fatalf("app_load(policy artifact) returned IsError=true, want clean enabled=false response: %+v", policyLoadRes.Content)
	}

	// Verify backend did NOT unconditionally inject "capabilities" onto /app/load.
	mu.Lock()
	policyReqBody := capturedBodies[policyArtID]
	mu.Unlock()
	if policyReqBody == nil {
		t.Fatal("expected Hub /app/load to receive policy artifact request")
	}
	if _, hasCapsKey := policyReqBody["capabilities"]; hasCapsKey {
		t.Fatalf("app_load must not unconditionally advertise capabilities on /app/load; got %v", policyReqBody["capabilities"])
	}
	if gotSurface, _ := policyReqBody["surface"].(string); gotSurface != "mcp" {
		t.Fatalf("surface = %q, want %q", gotSurface, "mcp")
	}

	// Verify StructuredContent summary reports enabled=false, action_count=0.
	var policySummary AppLoadToolSummary
	scBytes, err := json.Marshal(policyLoadRes.StructuredContent)
	if err != nil {
		t.Fatalf("marshal policy StructuredContent: %v", err)
	}
	if err := json.Unmarshal(scBytes, &policySummary); err != nil {
		t.Fatalf("unmarshal policy StructuredContent: %v", err)
	}
	if policySummary.Enabled {
		t.Fatalf("policy artifact summary.Enabled = true, want false for unaware caller")
	}
	if policySummary.ActionCount != 0 {
		t.Fatalf("policy artifact summary.ActionCount = %d, want 0", policySummary.ActionCount)
	}

	// Verify _meta["scion/app"] has enabled=false, no binding, stripped state, and no authoredBundle.
	policyMeta := decodeAppLoadMeta(t, policyLoadRes)
	if policyMeta.Seq != 2 {
		t.Fatalf("policyMeta.Seq = %d, want 2", policyMeta.Seq)
	}
	if policyMeta.Enabled {
		t.Fatal("policyMeta.Enabled = true, want false")
	}
	if policyMeta.Binding != "" {
		t.Fatalf("policyMeta.Binding = %q, want empty for gated load", policyMeta.Binding)
	}
	if len(policyMeta.State) != 0 || policyMeta.StateScope != "" || policyMeta.StateRevision != 0 {
		t.Fatalf("expected state to be stripped when enabled=false; got scope=%q rev=%d state=%s", policyMeta.StateScope, policyMeta.StateRevision, string(policyMeta.State))
	}
	if policyMeta.AuthoredBundle != nil {
		t.Fatal("expected authoredBundle to be nil when enabled=false")
	}
	if bundleFetches.Load() != 0 {
		t.Fatalf("expected 0 bundle file fetches for gated enabled=false load, got %d", bundleFetches.Load())
	}

	// Attempting app_action for the "always" action without a binding is rejected locally before Hub.
	bypassRes, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name: "app_action",
		Arguments: map[string]any{
			"artifact_id":  policyArtID,
			"binding":      policyMeta.Binding,
			"mount_id":     "m-old-viewer-1",
			"operation_id": uuid.NewString(),
			"action":       "reset_scores",
			"input":        map[string]any{},
		},
	})
	if err != nil {
		t.Fatalf("app_action(gated reset_scores) transport err: %v", err)
	}
	if !bypassRes.IsError {
		t.Fatal("app_action for gated 'always' action succeeded, want IsError=true")
	}
	if actionPostCount.Load() != 0 {
		t.Fatalf("expected 0 Hub /app/requests calls for gated load, got %d", actionPostCount.Load())
	}

	// 2. Unchanged manifest omitting actions[].confirmation continues working normally.
	legacyLoadRes, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name: "app_load",
		Arguments: map[string]any{
			"artifact_id": legacyArtID,
			"mount_id":    "m-legacy-1",
			"seq":         1,
		},
	})
	if err != nil {
		t.Fatalf("app_load(legacy artifact) transport err: %v", err)
	}
	if legacyLoadRes.IsError {
		t.Fatalf("app_load(legacy artifact) returned IsError=true: %+v", legacyLoadRes.Content)
	}

	mu.Lock()
	legacyReqBody := capturedBodies[legacyArtID]
	mu.Unlock()
	if _, hasCapsKey := legacyReqBody["capabilities"]; hasCapsKey {
		t.Fatalf("legacy app_load unexpectedly sent capabilities: %v", legacyReqBody["capabilities"])
	}

	var legacySummary AppLoadToolSummary
	legacySCBytes, err := json.Marshal(legacyLoadRes.StructuredContent)
	if err != nil {
		t.Fatalf("marshal legacy StructuredContent: %v", err)
	}
	if err := json.Unmarshal(legacySCBytes, &legacySummary); err != nil {
		t.Fatalf("unmarshal legacy StructuredContent: %v", err)
	}
	if !legacySummary.Enabled || legacySummary.ActionCount != 1 {
		t.Fatalf("legacy summary = %+v, want Enabled=true ActionCount=1", legacySummary)
	}

	legacyMeta := decodeAppLoadMeta(t, legacyLoadRes)
	if !legacyMeta.Enabled || legacyMeta.Binding != legacyBinding {
		t.Fatalf("legacy meta enabled=%t binding=%q, want enabled=true binding=%q", legacyMeta.Enabled, legacyMeta.Binding, legacyBinding)
	}
	if string(legacyMeta.State) != `{"status":"ready"}` || legacyMeta.StateRevision != 2 {
		t.Fatalf("legacy meta state=%s rev=%d, want ready rev=2", string(legacyMeta.State), legacyMeta.StateRevision)
	}
	// Ensure binding and state stay out of model-visible text and StructuredContent.
	legacyText := legacyLoadRes.Content[0].(*mcp.TextContent).Text
	if strings.Contains(legacyText, legacyBinding) || strings.Contains(string(legacySCBytes), legacyBinding) {
		t.Fatal("legacy app_load leaked binding into model-visible output")
	}

	// Legacy action executes normally with the issued binding.
	legacyActRes, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name: "app_action",
		Arguments: map[string]any{
			"artifact_id":  legacyArtID,
			"binding":      legacyMeta.Binding,
			"mount_id":     "m-legacy-1",
			"operation_id": uuid.NewString(),
			"action":       "check_status",
			"input":        map[string]any{},
		},
	})
	if err != nil {
		t.Fatalf("app_action(legacy) transport err: %v", err)
	}
	if legacyActRes.IsError {
		t.Fatalf("app_action(legacy) returned IsError=true: %+v", legacyActRes.Content)
	}
	if legacyActionOK.Load() != 1 {
		t.Fatalf("expected 1 legacy Hub /app/requests call, got %d", legacyActionOK.Load())
	}
}

// TestMCPApps_AppLoad_DisabledWithPolicyActionsNeverMintsBinding verifies that
// even if Hub returns enabled=false alongside non-empty actions containing
// confirmation:"always", app_load preserves enabled=false with empty binding,
// strips state/bundle, and leaves app_action blocked.
func TestMCPApps_AppLoad_DisabledWithPolicyActionsNeverMintsBinding(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	var appsEnabled atomic.Bool
	appsEnabled.Store(true)
	var logBuf syncBuffer

	artID := uuid.NewString()
	actionsJSON := `[{"name":"reset_scores","label":"Reset board & scores","mode":"typed","confirmation":"always","input":{},"output":{"ok":{"type":"boolean"}}}]`

	fakeHub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/auth/me":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "user-ada", "email": "ada@example.com"})
		case "/api/v1/artifacts/" + artID + "/app/load":
			_ = json.NewEncoder(w).Encode(AppLoadResult{
				Seq:               3,
				OwnerDisplayName:  "Game Owner",
				OwnerAvailability: "available",
				Digest:            "sha256:policy-v3",
				Actions:           json.RawMessage(actionsJSON),
				Enabled:           false,
				Binding:           "",
				StateScope:        "shared",
				State:             json.RawMessage(`{"score_x":5}`),
				StateRevision:     7,
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	ts := newAppUnitTestServer(t, &appsEnabled, fakeHub, &logBuf)
	sess := connectMCPAppClient(t, ctx, ts.URL+"/mcp", "scion_pat_ada_disabled_policy", true)

	loadRes, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name: "app_load",
		Arguments: map[string]any{
			"artifact_id":    artID,
			"mount_id":       "m-disabled-policy",
			"include_bundle": true,
		},
	})
	if err != nil {
		t.Fatalf("app_load transport err: %v", err)
	}
	if loadRes.IsError {
		t.Fatalf("app_load returned IsError=true: %+v", loadRes.Content)
	}

	meta := decodeAppLoadMeta(t, loadRes)
	if meta.Enabled {
		t.Fatal("meta.Enabled = true, want false")
	}
	if meta.Binding != "" {
		t.Fatalf("meta.Binding = %q, want empty", meta.Binding)
	}
	if len(meta.State) != 0 || meta.StateScope != "" || meta.StateRevision != 0 {
		t.Fatalf("expected state stripped for enabled=false, got scope=%q rev=%d state=%s", meta.StateScope, meta.StateRevision, string(meta.State))
	}
	if meta.AuthoredBundle != nil {
		t.Fatal("expected authoredBundle nil for enabled=false")
	}
	if !strings.Contains(string(meta.Actions), `"confirmation":"always"`) {
		t.Fatalf("expected actions metadata to preserve confirmation:\"always\", got %s", string(meta.Actions))
	}
}
