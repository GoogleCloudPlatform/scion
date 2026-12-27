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
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestMCPFindApp_UnitAndFailClosed(t *testing.T) {
	ctx := context.Background()
	var appsEnabled atomic.Bool
	appsEnabled.Store(true)

	artID := uuid.NewString()
	var (
		listCalled   atomic.Bool
		appLoadCalls atomic.Int32
		hubMode      atomic.Int32 // 0=unique, 1=browse, 2=404 older hub, 3=malformed envelope, 4=unique without open_args, 5=browse returning unique
	)

	fakeHub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/v1/auth/me":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "user-ada", "email": "ada@example.com", "displayName": "Ada"})
		case r.URL.Path == "/api/v1/artifacts" && r.Method == http.MethodGet:
			listCalled.Store(true)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"artifacts":[]}`))
		case strings.HasSuffix(r.URL.Path, "/app/load"):
			appLoadCalls.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		case r.URL.Path == "/api/v1/artifacts/"+artID && r.Method == http.MethodGet:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"artifact": map[string]any{
					"id":         artID,
					"title":      "Interactive To-Do List",
					"scopeKind":  "project",
					"scopeRef":   uuid.NewString(),
					"currentSeq": 2,
				},
			})
		case r.URL.Path == "/api/v1/artifacts/find-app" && r.Method == http.MethodPost:
			switch hubMode.Load() {
			case 0:
				_ = json.NewEncoder(w).Encode(FindAppResult{
					Status: artifacts.FindAppStatusUnique,
					Matches: []FindAppMatch{{
						ArtifactID:  artID,
						Seq:         2,
						Title:       "Interactive To-Do List",
						Publisher:   "Operations Lead",
						Project:     "Alpha",
						PublishedAt: "2026-12-20T10:00:00Z",
					}},
					Truncated: false,
					OpenArgs:  &FindAppOpenArgs{ArtifactID: artID, Seq: 2},
				})
			case 1:
				_ = json.NewEncoder(w).Encode(FindAppResult{
					Status: artifacts.FindAppStatusMultiple,
					Matches: []FindAppMatch{{
						ArtifactID:  artID,
						Seq:         2,
						Title:       "Interactive To-Do List",
						PublishedAt: "2026-12-20T10:00:00Z",
					}},
					Truncated: false,
				})
			case 2:
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":"not_found"}`))
			case 3:
				_, _ = w.Write([]byte(`{"artifacts":[]}`))
			case 4:
				_, _ = w.Write([]byte(`{"status":"unique","matches":[{"artifact_id":"` + artID + `","seq":2,"published_at":"2026-12-20T10:00:00Z"}],"truncated":false}`))
			case 5:
				_ = json.NewEncoder(w).Encode(FindAppResult{
					Status: artifacts.FindAppStatusUnique,
					Matches: []FindAppMatch{{
						ArtifactID:  artID,
						Seq:         2,
						PublishedAt: "2026-12-20T10:00:00Z",
					}},
					Truncated: false,
					OpenArgs:  &FindAppOpenArgs{ArtifactID: artID, Seq: 2},
				})
			case 6:
				_, _ = w.Write([]byte(`{"status":"unique","future_top_level":true,"matches":[{"artifact_id":"` + artID + `","seq":2,"title":"Interactive To-Do List","published_at":"2026-12-20T10:00:00Z","future_match_field":"ignored"}],"truncated":false,"open_args":{"artifact_id":"` + artID + `","seq":2}}`))
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	var logBuf syncBuffer
	ts := newAppUnitTestServer(t, &appsEnabled, fakeHub, &logBuf)
	sess := connectMCPAppClient(t, ctx, ts.URL+"/mcp", "scion_pat_ada", true)

	// 1. Unique search returns structured content + JSON text fallback, then open_app succeeds with exact open_args.
	res, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "find_app",
		Arguments: map[string]any{"query": "SecretQueryPayload"},
	})
	if err != nil {
		t.Fatalf("CallTool(find_app): %v", err)
	}
	if res.IsError {
		t.Fatalf("find_app returned error: %+v", res.Content)
	}
	var out FindAppResult
	rawSC, _ := json.Marshal(res.StructuredContent)
	if err := json.Unmarshal(rawSC, &out); err != nil {
		t.Fatalf("unmarshal StructuredContent: %v", err)
	}
	if out.Status != artifacts.FindAppStatusUnique || out.OpenArgs == nil || out.OpenArgs.ArtifactID != artID || out.OpenArgs.Seq != 2 {
		t.Fatalf("unexpected FindAppResult: %+v", out)
	}
	// Verify text fallback is valid JSON matching the structured result.
	if len(res.Content) != 1 {
		t.Fatalf("expected 1 text content item, got %d", len(res.Content))
	}
	tc, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("expected *mcp.TextContent, got %T", res.Content[0])
	}
	var textOut FindAppResult
	if err := json.Unmarshal([]byte(tc.Text), &textOut); err != nil {
		t.Fatalf("text fallback is not valid JSON: %v (%q)", err, tc.Text)
	}
	if textOut.Status != out.Status || textOut.OpenArgs == nil || textOut.OpenArgs.ArtifactID != artID {
		t.Fatalf("text fallback mismatch: %+v", textOut)
	}

	// Open with exact open_args.
	openRes, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "open_app",
		Arguments: map[string]any{"artifact_id": out.OpenArgs.ArtifactID, "seq": out.OpenArgs.Seq},
	})
	if err != nil || openRes.IsError {
		t.Fatalf("open_app with open_args failed: err=%v res=%+v", err, openRes)
	}

	// Zero app_load calls during find_app.
	if appLoadCalls.Load() != 0 {
		t.Fatalf("expected 0 app_load calls, got %d", appLoadCalls.Load())
	}
	// Logs must never contain the query or title payloads.
	logs := logBuf.String()
	if strings.Contains(logs, "SecretQueryPayload") || strings.Contains(logs, "Interactive To-Do List") {
		t.Fatalf("audit logs leaked discovery payload: %s", logs)
	}

	// 2. Browse mode returns list without open_args.
	hubMode.Store(1)
	bRes, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "find_app",
		Arguments: map[string]any{"browse": true},
	})
	if err != nil || bRes.IsError {
		t.Fatalf("browse find_app failed: err=%v res=%+v", err, bRes)
	}
	var bOut FindAppResult
	rawB, _ := json.Marshal(bRes.StructuredContent)
	_ = json.Unmarshal(rawB, &bOut)
	if bOut.Status != artifacts.FindAppStatusMultiple || bOut.OpenArgs != nil || len(bOut.Matches) != 1 {
		t.Fatalf("unexpected browse output: %+v", bOut)
	}

	// 3. Invalid inputs rejected at MCP tool boundary.
	badInputs := []map[string]any{
		{},
		{"latest": true},
		{"browse": true, "query": "todo"},
		{"browse": true, "latest": true},
		{"query": "todo", "unknown_key": "x"},
		{"query": "---"},
		{"query": "bad\ncontrol"},
		{"project_id": "not-a-uuid"},
	}
	for _, args := range badInputs {
		r, callErr := sess.CallTool(ctx, &mcp.CallToolParams{Name: "find_app", Arguments: args})
		if callErr == nil && (r == nil || !r.IsError) {
			t.Fatalf("expected error for invalid args %v, got %+v", args, r)
		}
	}

	// 4. Older Hub returning 404 reports discovery unavailable and NEVER falls back to GET /api/v1/artifacts.
	hubMode.Store(2)
	oldRes, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "find_app",
		Arguments: map[string]any{"query": "Todo"},
	})
	if err != nil {
		t.Fatalf("CallTool(find_app older hub): %v", err)
	}
	if !oldRes.IsError {
		t.Fatalf("expected tool error for older hub 404, got %+v", oldRes)
	}
	if listCalled.Load() {
		t.Fatal("adapter fell back to GET /api/v1/artifacts on 404; must fail closed")
	}

	// 5. Malformed / invariant-violating Hub response envelopes fail closed.
	for _, tc := range []struct {
		name string
		mode int32
		args map[string]any
	}{
		{"unknown_envelope", 3, map[string]any{"query": "Todo"}},
		{"unique_missing_open_args", 4, map[string]any{"query": "Todo"}},
		{"browse_returning_unique", 5, map[string]any{"browse": true}},
	} {
		t.Run("fail_closed/"+tc.name, func(t *testing.T) {
			hubMode.Store(tc.mode)
			r, err := sess.CallTool(ctx, &mcp.CallToolParams{Name: "find_app", Arguments: tc.args})
			if err != nil {
				t.Fatalf("CallTool: %v", err)
			}
			if !r.IsError {
				t.Fatalf("expected fail-closed tool error for %s, got %+v", tc.name, r)
			}
		})
	}

	// 6. Forward compatibility: additive unknown fields on a valid Hub response
	// envelope are ignored rather than failing closed, and never projected.
	hubMode.Store(6)
	fcRes, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "find_app",
		Arguments: map[string]any{"query": "Todo"},
	})
	if err != nil || fcRes.IsError {
		t.Fatalf("forward-compatible find_app failed: err=%v res=%+v", err, fcRes)
	}
	rawFC, _ := json.Marshal(fcRes.StructuredContent)
	if strings.Contains(string(rawFC), "future_top_level") || strings.Contains(string(rawFC), "future_match_field") {
		t.Fatalf("unexpected additive fields leaked into StructuredContent: %s", rawFC)
	}
	var fcOut FindAppResult
	if err := json.Unmarshal(rawFC, &fcOut); err != nil {
		t.Fatalf("unmarshal forward-compat result: %v", err)
	}
	if fcOut.Status != artifacts.FindAppStatusUnique || fcOut.OpenArgs == nil || fcOut.OpenArgs.ArtifactID != artID || fcOut.OpenArgs.Seq != 2 {
		t.Fatalf("unexpected forward-compat output: %+v", fcOut)
	}
}

func TestMCPFindApp_PreferredPlacementWireSemantics(t *testing.T) {
	ctx := context.Background()
	var appsEnabled atomic.Bool
	appsEnabled.Store(true)

	idInline := uuid.NewString()
	idPanel := uuid.NewString()
	idFull := uuid.NewString()
	idAbsent := uuid.NewString()
	idFuture := uuid.NewString()

	var mode atomic.Int32 // 0=browse mixed, 1=unique with side_panel, 2=unique absent, 3=unknown future placement
	fakeHub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/v1/auth/me":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "user-ada", "email": "ada@example.com", "displayName": "Ada"})
		case r.URL.Path == "/api/v1/artifacts/find-app" && r.Method == http.MethodPost:
			switch mode.Load() {
			case 0:
				_ = json.NewEncoder(w).Encode(FindAppResult{
					Status: artifacts.FindAppStatusMultiple,
					Matches: []FindAppMatch{
						{ArtifactID: idInline, Seq: 1, Title: "Inline App", PublishedAt: "2026-12-20T10:00:00Z", PreferredPlacement: artifacts.AppPreferredPlacementInline},
						{ArtifactID: idPanel, Seq: 1, Title: "Panel App", PublishedAt: "2026-12-20T10:01:00Z", PreferredPlacement: artifacts.AppPreferredPlacementSidePanel},
						{ArtifactID: idFull, Seq: 1, Title: "Full App", PublishedAt: "2026-12-20T10:02:00Z", PreferredPlacement: artifacts.AppPreferredPlacementFullscreen},
						{ArtifactID: idAbsent, Seq: 1, Title: "Historical App", PublishedAt: "2026-12-20T10:03:00Z"},
					},
				})
			case 1:
				_ = json.NewEncoder(w).Encode(FindAppResult{
					Status: artifacts.FindAppStatusUnique,
					Matches: []FindAppMatch{{
						ArtifactID:         idPanel,
						Seq:                2,
						Title:              "Panel App",
						PublishedAt:        "2026-12-20T10:01:00Z",
						PreferredPlacement: artifacts.AppPreferredPlacementSidePanel,
					}},
					OpenArgs: &FindAppOpenArgs{ArtifactID: idPanel, Seq: 2},
				})
			case 2:
				_ = json.NewEncoder(w).Encode(FindAppResult{
					Status: artifacts.FindAppStatusUnique,
					Matches: []FindAppMatch{{
						ArtifactID:  idAbsent,
						Seq:         1,
						Title:       "Historical App",
						PublishedAt: "2026-12-20T10:03:00Z",
					}},
					OpenArgs: &FindAppOpenArgs{ArtifactID: idAbsent, Seq: 1},
				})
			case 3:
				_, _ = w.Write([]byte(`{"status":"unique","matches":[{"artifact_id":"` + idFuture + `","seq":1,"title":"Future App","published_at":"2026-12-20T10:04:00Z","preferred_placement":"floating_window"}],"truncated":false,"open_args":{"artifact_id":"` + idFuture + `","seq":1}}`))
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	var logBuf syncBuffer
	ts := newAppUnitTestServer(t, &appsEnabled, fakeHub, &logBuf)
	sess := connectMCPAppClient(t, ctx, ts.URL+"/mcp", "scion_pat_ada", true)

	parseRawMatches := func(res *mcp.CallToolResult) ([]map[string]any, []map[string]any) {
		rawSC, err := json.Marshal(res.StructuredContent)
		if err != nil {
			t.Fatalf("marshal StructuredContent: %v", err)
		}
		var scObj struct {
			Matches []map[string]any `json:"matches"`
		}
		if err := json.Unmarshal(rawSC, &scObj); err != nil {
			t.Fatalf("unmarshal StructuredContent: %v", err)
		}
		tc, ok := res.Content[0].(*mcp.TextContent)
		if !ok {
			t.Fatalf("expected *mcp.TextContent, got %T", res.Content[0])
		}
		var textObj struct {
			Matches []map[string]any `json:"matches"`
		}
		if err := json.Unmarshal([]byte(tc.Text), &textObj); err != nil {
			t.Fatalf("unmarshal text fallback: %v", err)
		}
		return scObj.Matches, textObj.Matches
	}

	// 1. browse=true preserves valid hints and omits absent ones on both structured and text wire formats.
	mode.Store(0)
	res, err := sess.CallTool(ctx, &mcp.CallToolParams{Name: "find_app", Arguments: map[string]any{"browse": true}})
	if err != nil || res.IsError {
		t.Fatalf("browse failed: err=%v res=%+v", err, res)
	}
	scMatches, textMatches := parseRawMatches(res)
	for label, matches := range map[string][]map[string]any{"structured": scMatches, "text": textMatches} {
		if len(matches) != 4 {
			t.Fatalf("%s matches len = %d, want 4", label, len(matches))
		}
		if matches[0]["preferred_placement"] != artifacts.AppPreferredPlacementInline ||
			matches[1]["preferred_placement"] != artifacts.AppPreferredPlacementSidePanel ||
			matches[2]["preferred_placement"] != artifacts.AppPreferredPlacementFullscreen {
			t.Fatalf("%s unexpected preferred_placement values: %+v", label, matches)
		}
		if val, exists := matches[3]["preferred_placement"]; exists {
			t.Fatalf("%s expected absent preferred_placement for historical row, got %q", label, val)
		}
	}

	// 2. Unique match preserves side_panel.
	mode.Store(1)
	res, err = sess.CallTool(ctx, &mcp.CallToolParams{Name: "find_app", Arguments: map[string]any{"query": "Panel"}})
	if err != nil || res.IsError {
		t.Fatalf("unique side_panel failed: err=%v res=%+v", err, res)
	}
	scMatches, textMatches = parseRawMatches(res)
	if scMatches[0]["preferred_placement"] != artifacts.AppPreferredPlacementSidePanel ||
		textMatches[0]["preferred_placement"] != artifacts.AppPreferredPlacementSidePanel {
		t.Fatalf("unique side_panel mismatch: sc=%+v text=%+v", scMatches, textMatches)
	}

	// 3. Unique match without hint keeps preferred_placement absent on wire.
	mode.Store(2)
	res, err = sess.CallTool(ctx, &mcp.CallToolParams{Name: "find_app", Arguments: map[string]any{"query": "Historical"}})
	if err != nil || res.IsError {
		t.Fatalf("unique absent failed: err=%v res=%+v", err, res)
	}
	scMatches, textMatches = parseRawMatches(res)
	if _, exists := scMatches[0]["preferred_placement"]; exists {
		t.Fatalf("structured output invented preferred_placement: %+v", scMatches[0])
	}
	if _, exists := textMatches[0]["preferred_placement"]; exists {
		t.Fatalf("text fallback invented preferred_placement: %+v", textMatches[0])
	}

	// 4. Unknown future placement hint from Hub degrades cleanly to absent (not projected).
	mode.Store(3)
	res, err = sess.CallTool(ctx, &mcp.CallToolParams{Name: "find_app", Arguments: map[string]any{"query": "Future"}})
	if err != nil || res.IsError {
		t.Fatalf("future placement failed: err=%v res=%+v", err, res)
	}
	scMatches, textMatches = parseRawMatches(res)
	if _, exists := scMatches[0]["preferred_placement"]; exists {
		t.Fatalf("unknown future placement should be omitted from structured output: %+v", scMatches[0])
	}
	if _, exists := textMatches[0]["preferred_placement"]; exists {
		t.Fatalf("unknown future placement should be omitted from text fallback: %+v", textMatches[0])
	}
}
