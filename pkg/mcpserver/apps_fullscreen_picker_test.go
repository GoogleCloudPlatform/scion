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
	"net/http"
	"net/http/httptest"
	"os/exec"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestMCPAppsFullscreenAndPicker_RegistrationAndMetadata(t *testing.T) {
	ctx := context.Background()
	var appsEnabled atomic.Bool

	fakeHub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/auth/me" {
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "user-ada", "email": "ada@example.com"})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})

	ts := newAppUnitTestServer(t, &appsEnabled, fakeHub, nil)

	// 1. Flag OFF: fullscreen and picker tools are hidden and calling them fails.
	appsEnabled.Store(false)
	sessOff := connectMCPAppClient(t, ctx, ts.URL+"/mcp", "scion_pat_ada", true)
	toolsOff, err := sessOff.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools(off): %v", err)
	}
	for _, tl := range toolsOff.Tools {
		switch tl.Name {
		case "open_app_fullscreen", "scion_apps", "app_select":
			t.Fatalf("%s must not be listed when hub.artifacts_apps is disabled", tl.Name)
		}
	}
	for _, name := range []string{"open_app_fullscreen", "scion_apps", "app_select"} {
		if _, err := sessOff.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: map[string]any{}}); err == nil {
			t.Fatalf("CallTool(%s) succeeded when hub.artifacts_apps is disabled, want error", name)
		}
	}

	// 2. Flag ON: static metadata is consistent across UI and non-UI stateless clients,
	//    and global Plugins metadata is strictly confined to scion_apps.
	appsEnabled.Store(true)
	for _, withUICap := range []bool{true, false} {
		sess := connectMCPAppClient(t, ctx, ts.URL+"/mcp", "scion_pat_ada", withUICap)
		list, err := sess.ListTools(ctx, nil)
		if err != nil {
			t.Fatalf("ListTools(withUICap=%t): %v", withUICap, err)
		}
		byName := make(map[string]*mcp.Tool, len(list.Tools))
		for _, tl := range list.Tools {
			byName[tl.Name] = tl
		}

		// Conversational launchers MUST NOT carry global Plugins metadata.
		for _, convName := range []string{"open_app", "open_app_fullscreen"} {
			tl := byName[convName]
			if tl == nil {
				t.Fatalf("missing %s (withUICap=%t)", convName, withUICap)
			}
			if _, hasAG := tl.Meta[MCPAntigravityUIMetaKey]; hasAG {
				t.Fatalf("%s must not declare %s metadata, got %+v", convName, MCPAntigravityUIMetaKey, tl.Meta)
			}
		}
		panelTool := byName["open_app_in_panel"]
		if panelTool == nil {
			t.Fatalf("missing open_app_in_panel (withUICap=%t)", withUICap)
		}
		if agMap, ok := panelTool.Meta[MCPAntigravityUIMetaKey].(map[string]any); ok {
			eps, _ := agMap["entrypoints"].([]any)
			for _, rawEP := range eps {
				if ep, ok := rawEP.(map[string]any); ok && ep["type"] == "global" {
					t.Fatalf("open_app_in_panel must not declare global entrypoint: %+v", eps)
				}
			}
		}

		// open_app_fullscreen: model-only, shared shell resourceUri, ReadOnlyHint, untrusted-data warning, no vendor entrypoints.
		fsTool := byName["open_app_fullscreen"]
		if vis := extractToolVisibility(t, fsTool); !slices.Equal(vis, []string{"model"}) {
			t.Fatalf("open_app_fullscreen visibility = %v, want [model]", vis)
		}
		if uiMap, ok := fsTool.Meta["ui"].(map[string]any); !ok || uiMap["resourceUri"] != MCPAppShellResourceURI {
			t.Fatalf("open_app_fullscreen _meta.ui = %+v, want resourceUri=%q", fsTool.Meta["ui"], MCPAppShellResourceURI)
		}
		if fsTool.Annotations == nil || !fsTool.Annotations.ReadOnlyHint {
			t.Fatalf("open_app_fullscreen annotations = %+v, want ReadOnlyHint=true", fsTool.Annotations)
		}
		if !strings.Contains(strings.ToLower(fsTool.Description), "untrusted data") {
			t.Fatalf("open_app_fullscreen description missing untrusted data warning: %q", fsTool.Description)
		}

		// scion_apps: app/manual visibility, shared shell resourceUri, global entrypoint ONLY.
		globalTool := byName["scion_apps"]
		if globalTool == nil {
			t.Fatalf("missing scion_apps (withUICap=%t)", withUICap)
		}
		if vis := extractToolVisibility(t, globalTool); !slices.Equal(vis, []string{"app"}) {
			t.Fatalf("scion_apps visibility = %v, want [app]", vis)
		}
		if uiMap, ok := globalTool.Meta["ui"].(map[string]any); !ok || uiMap["resourceUri"] != MCPAppShellResourceURI {
			t.Fatalf("scion_apps _meta.ui = %+v, want resourceUri=%q", globalTool.Meta["ui"], MCPAppShellResourceURI)
		}
		agMap, ok := globalTool.Meta[MCPAntigravityUIMetaKey].(map[string]any)
		if !ok {
			t.Fatalf("scion_apps missing _meta[%q]: %+v", MCPAntigravityUIMetaKey, globalTool.Meta)
		}
		eps, ok := agMap["entrypoints"].([]any)
		if !ok || len(eps) != 1 {
			t.Fatalf("scion_apps entrypoints = %#v, want 1 entry", agMap["entrypoints"])
		}
		ep, ok := eps[0].(map[string]any)
		if !ok || ep["type"] != "global" || ep["title"] != "Scion Apps" || len(ep) != 2 {
			t.Fatalf("scion_apps entrypoint = %#v, want {type:global, title:Scion Apps}", eps[0])
		}
		if globalTool.Annotations == nil || !globalTool.Annotations.ReadOnlyHint || globalTool.Annotations.DestructiveHint == nil || *globalTool.Annotations.DestructiveHint {
			t.Fatalf("scion_apps annotations = %+v, want ReadOnlyHint=true DestructiveHint=false", globalTool.Annotations)
		}

		// app_select: app-only, NO resourceUri, NO vendor entrypoints, ReadOnlyHint=true.
		selTool := byName["app_select"]
		if selTool == nil {
			t.Fatalf("missing app_select (withUICap=%t)", withUICap)
		}
		if vis := extractToolVisibility(t, selTool); !slices.Equal(vis, []string{"app"}) {
			t.Fatalf("app_select visibility = %v, want [app]", vis)
		}
		if uiMap, ok := selTool.Meta["ui"].(map[string]any); ok {
			if _, hasRes := uiMap["resourceUri"]; hasRes {
				t.Fatalf("app_select must not declare resourceUri, got %v", uiMap)
			}
		}
		if _, hasAG := selTool.Meta[MCPAntigravityUIMetaKey]; hasAG {
			t.Fatalf("app_select must not declare %s metadata, got %+v", MCPAntigravityUIMetaKey, selTool.Meta)
		}
		if selTool.Annotations == nil || !selTool.Annotations.ReadOnlyHint || selTool.Annotations.DestructiveHint == nil || *selTool.Annotations.DestructiveHint {
			t.Fatalf("app_select annotations = %+v, want ReadOnlyHint=true DestructiveHint=false", selTool.Annotations)
		}
	}
}

func TestMCPAppsFullscreenAndPicker_InputValidationAndZeroSideEffects(t *testing.T) {
	ctx := context.Background()
	var appsEnabled atomic.Bool
	appsEnabled.Store(true)
	var artifactReads atomic.Int32
	var appCalls atomic.Int32

	fakeHub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/v1/auth/me":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "user-ada", "email": "ada@example.com"})
		case strings.Contains(r.URL.Path, "/app/"):
			appCalls.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		case strings.HasPrefix(r.URL.Path, "/api/v1/artifacts/"):
			artifactReads.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	ts := newAppUnitTestServer(t, &appsEnabled, fakeHub, nil)
	sess := connectMCPAppClient(t, ctx, ts.URL+"/mcp", "scion_pat_ada", true)

	// 1. scion_apps accepts {} with zero backend calls and returns explicit picker payload.
	pickerRes, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "scion_apps",
		Arguments: map[string]any{},
	})
	if err != nil || pickerRes.IsError {
		t.Fatalf("scion_apps({}) failed: err=%v res=%+v", err, pickerRes)
	}
	var pickerOut ScionAppsOutput
	rawSC, _ := json.Marshal(pickerRes.StructuredContent)
	if err := json.Unmarshal(rawSC, &pickerOut); err != nil {
		t.Fatalf("unmarshal scion_apps output: %v", err)
	}
	if !pickerOut.Picker || pickerOut.UIResourceURI != MCPAppShellResourceURI || !pickerOut.HostUISupported || pickerOut.FallbackMode != "global_picker" {
		t.Fatalf("unexpected scion_apps output: %+v", pickerOut)
	}
	if m, ok := pickerRes.Meta[mcpAppMetaKey].(map[string]any); !ok || m["picker"] != true || m["requestedPlacement"] != "global_picker" {
		t.Fatalf("unexpected scion_apps _meta: %+v", pickerRes.Meta)
	}

	// scion_apps rejects non-empty or invalid inputs.
	for _, raw := range []string{`null`, `[]`, `""`, `123`, `{"extra":true}`, `{"artifact_id":"x"}`} {
		if err := decodeEmptyObjectInput([]byte(raw)); err == nil {
			t.Fatalf("decodeEmptyObjectInput(%s) succeeded, want error", raw)
		}
	}
	if res, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "scion_apps",
		Arguments: map[string]any{"extra": true},
	}); err == nil && (res == nil || !res.IsError) {
		t.Fatalf("scion_apps({extra:true}) succeeded, want error")
	}

	// 2. open_app_fullscreen and app_select both require exact canonical artifact_id + positive seq.
	validID := uuid.NewString()
	badArgs := []map[string]any{
		{},
		{"artifact_id": nil, "seq": 1},
		{"artifact_id": validID, "seq": nil},
		{"artifact_id": "", "seq": 1},
		{"artifact_id": validID},
		{"seq": 2},
		{"artifact_id": validID, "seq": 0},
		{"artifact_id": validID, "seq": -1},
		{"artifact_id": validID, "seq": 1.5},
		{"artifact_id": strings.ToUpper(validID), "seq": 1},
		{"artifact_id": "not-a-uuid", "seq": 1},
		{"artifact_id": validID, "seq": 1, "unknown": "x"},
	}
	for _, toolName := range []string{"open_app_fullscreen", "app_select"} {
		for _, args := range badArgs {
			res, callErr := sess.CallTool(ctx, &mcp.CallToolParams{
				Name:      toolName,
				Arguments: args,
			})
			if callErr == nil && (res == nil || !res.IsError) {
				t.Fatalf("%s(%v) succeeded, want error", toolName, args)
			}
		}
	}

	if artifactReads.Load() != 0 || appCalls.Load() != 0 {
		t.Fatalf("empty/invalid calls triggered backend reads: artifactReads=%d appCalls=%d", artifactReads.Load(), appCalls.Load())
	}
}

func TestMCPAppsFullscreenAndPicker_AuthzAndPlacementMeta(t *testing.T) {
	ctx := context.Background()
	artID := uuid.NewString()
	var appsEnabled atomic.Bool
	appsEnabled.Store(true)
	var hostTrusted atomic.Bool

	fakeHub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/auth/me":
			switch r.Header.Get("Authorization") {
			case "Bearer oauth_msg_only":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id": "user-ada", "email": "ada@example.com",
					"credentialKind": "oauth", "oauth_scopes": []string{"mcp:messaging"},
					"oauth_resource": "https://hub.example.com/mcp",
				})
			case "Bearer oauth_read_only":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id": "user-ada", "email": "ada@example.com",
					"credentialKind": "oauth", "oauth_scopes": []string{"mcp:artifact:read"},
					"oauth_resource": "https://hub.example.com/mcp",
				})
			case "Bearer oauth_interact":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id": "user-ada", "email": "ada@example.com",
					"credentialKind": "oauth", "oauth_scopes": []string{"mcp:artifact:read", "mcp:artifact:invoke"},
					"oauth_resource": "https://hub.example.com/mcp",
				})
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{"id": "user-ada", "email": "ada@example.com"})
			}
		case "/api/v1/artifacts/" + artID:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"artifact": map[string]any{
					"id":         artID,
					"title":      "Release Dashboard",
					"scopeKind":  "project",
					"scopeRef":   "proj-1",
					"currentSeq": 2,
				},
			})
		case "/api/v1/artifacts/" + artID + "/app/requests":
			_ = json.NewEncoder(w).Encode(map[string]any{"requests": []any{}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	newSrv := func(verify func(context.Context, *mcp.CallToolRequest) bool) *httptest.Server {
		backend := NewBackend(BackendOptions{
			HubBaseURL: "http://in-process",
			Transport:  &InProcessTransport{Handler: fakeHub},
			ExperimentChecker: func(_ context.Context, _ Credential, name string) (bool, error) {
				return name == experiments.MCPServer || (name == experiments.ArtifactsApps && appsEnabled.Load()), nil
			},
			DisableTransportAuth: true,
		})
		srv, err := New(Options{
			PublicURL:             "https://hub.example.com/mcp",
			WebBaseURL:            "https://hub.example.com",
			Backend:               backend,
			VerifyInteractiveHost: verify,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		ts := httptest.NewServer(srv.Handler())
		t.Cleanup(ts.Close)
		return ts
	}

	tsNil := newSrv(nil)

	// 1. Delegated OAuth read+invoke on UI host:
	//    - open_app_fullscreen emits requestedPlacement=fullscreen + interactiveEligible=true.
	//    - app_select emits interactiveEligible=true (no requestedPlacement override).
	oauthInteractSess := connectMCPAppClient(t, ctx, tsNil.URL+"/mcp", "oauth_interact", true)
	fsRes, err := oauthInteractSess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "open_app_fullscreen",
		Arguments: map[string]any{"artifact_id": artID, "seq": 2},
	})
	if err != nil || fsRes.IsError {
		t.Fatalf("oauth_interact open_app_fullscreen: err=%v res=%+v", err, fsRes)
	}
	fsMeta, ok := fsRes.Meta[mcpAppMetaKey].(map[string]any)
	if !ok || fsMeta["requestedPlacement"] != "fullscreen" || fsMeta["interactiveEligible"] != true {
		t.Fatalf("oauth_interact open_app_fullscreen _meta = %+v, want requestedPlacement=fullscreen + interactiveEligible=true", fsRes.Meta)
	}
	if txt, ok := fsRes.Content[0].(*mcp.TextContent); !ok || !strings.Contains(strings.ToLower(txt.Text), "host decides") {
		t.Fatalf("open_app_fullscreen text should report request without attesting layout: %+v", fsRes.Content)
	}

	selRes, err := oauthInteractSess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "app_select",
		Arguments: map[string]any{"artifact_id": artID, "seq": 2},
	})
	if err != nil || selRes.IsError {
		t.Fatalf("oauth_interact app_select: err=%v res=%+v", err, selRes)
	}
	if selMeta, ok := selRes.Meta[mcpAppMetaKey].(map[string]any); !ok || selMeta["interactiveEligible"] != true {
		t.Fatalf("oauth_interact app_select _meta = %+v, want interactiveEligible=true", selRes.Meta)
	}

	// 2. Delegated OAuth read-only on UI host:
	//    - open_app_fullscreen still carries requestedPlacement=fullscreen, but WITHHOLDS interactiveEligible.
	//    - app_select WITHHOLDS _meta["scion/app"].
	oauthReadSess := connectMCPAppClient(t, ctx, tsNil.URL+"/mcp", "oauth_read_only", true)
	fsReadRes, err := oauthReadSess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "open_app_fullscreen",
		Arguments: map[string]any{"artifact_id": artID, "seq": 2},
	})
	if err != nil || fsReadRes.IsError {
		t.Fatalf("oauth_read_only open_app_fullscreen: err=%v res=%+v", err, fsReadRes)
	}
	fsReadMeta, ok := fsReadRes.Meta[mcpAppMetaKey].(map[string]any)
	if !ok || fsReadMeta["requestedPlacement"] != "fullscreen" {
		t.Fatalf("oauth_read_only open_app_fullscreen missing requestedPlacement=fullscreen: %+v", fsReadRes.Meta)
	}
	if _, hasElig := fsReadMeta["interactiveEligible"]; hasElig {
		t.Fatalf("oauth_read_only open_app_fullscreen must withhold interactiveEligible: %+v", fsReadMeta)
	}

	selReadRes, err := oauthReadSess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "app_select",
		Arguments: map[string]any{"artifact_id": artID, "seq": 2},
	})
	if err != nil || selReadRes.IsError {
		t.Fatalf("oauth_read_only app_select: err=%v res=%+v", err, selReadRes)
	}
	if _, hasMeta := selReadRes.Meta[mcpAppMetaKey]; hasMeta {
		t.Fatalf("oauth_read_only app_select must withhold _meta[%q], got %+v", mcpAppMetaKey, selReadRes.Meta)
	}

	// 3. Delegated OAuth messaging-only gets HTTP 403 insufficient_scope on all 3 new tools.
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"open_app_fullscreen", map[string]any{"artifact_id": artID, "seq": 2}},
		{"scion_apps", map[string]any{}},
		{"app_select", map[string]any{"artifact_id": artID, "seq": 2}},
	} {
		body, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params":  map[string]any{"name": tc.name, "arguments": tc.args},
		})
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, tsNil.URL+"/mcp", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer oauth_msg_only")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST /mcp oauth_msg_only %s: %v", tc.name, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("oauth_msg_only %s status = %d, want 403", tc.name, resp.StatusCode)
		}
		if !strings.Contains(resp.Header.Get("WWW-Authenticate"), `scope="mcp:artifact:read"`) {
			t.Fatalf("oauth_msg_only %s missing mcp:artifact:read challenge: %q", tc.name, resp.Header.Get("WWW-Authenticate"))
		}
	}

	// 4. Non-UI client gets web_link fallback and withholds _meta["scion/app"] even when hostTrusted.
	hostTrusted.Store(true)
	tsTrusted := newSrv(func(context.Context, *mcp.CallToolRequest) bool { return hostTrusted.Load() })
	noUISess := connectMCPAppClient(t, ctx, tsTrusted.URL+"/mcp", "scion_pat_ada", false)
	noUIFS, err := noUISess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "open_app_fullscreen",
		Arguments: map[string]any{"artifact_id": artID, "seq": 2},
	})
	if err != nil || noUIFS.IsError {
		t.Fatalf("non-UI open_app_fullscreen: err=%v res=%+v", err, noUIFS)
	}
	if _, hasMeta := noUIFS.Meta[mcpAppMetaKey]; hasMeta {
		t.Fatalf("non-UI open_app_fullscreen must withhold _meta[%q], got %+v", mcpAppMetaKey, noUIFS.Meta)
	}
	var noUIOut OpenAppOutput
	rawNoUI, _ := json.Marshal(noUIFS.StructuredContent)
	_ = json.Unmarshal(rawNoUI, &noUIOut)
	if noUIOut.HostUISupported || noUIOut.FallbackMode != "web_link" {
		t.Fatalf("unexpected non-UI fullscreen output: %+v", noUIOut)
	}
}

func TestMCPAppsFullscreenAndPicker_NonProjectScopeOmitsProjectID(t *testing.T) {
	ctx := context.Background()
	artID := uuid.NewString()
	var appsEnabled atomic.Bool
	appsEnabled.Store(true)

	fakeHub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/auth/me":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "user-ada", "email": "ada@example.com"})
		case "/api/v1/artifacts/" + artID:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"artifact": map[string]any{
					"id":         artID,
					"title":      "Personal Status App",
					"scopeKind":  "user",
					"scopeRef":   "user-private-123",
					"currentSeq": 2,
				},
			})
		case "/api/v1/artifacts/" + artID + "/app/requests":
			_ = json.NewEncoder(w).Encode(map[string]any{"requests": []any{}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	ts := newAppUnitTestServer(t, &appsEnabled, fakeHub, nil)
	sess := connectMCPAppClient(t, ctx, ts.URL+"/mcp", "scion_pat_ada", true)

	for _, toolName := range []string{"open_app_fullscreen", "app_select"} {
		res, err := sess.CallTool(ctx, &mcp.CallToolParams{
			Name:      toolName,
			Arguments: map[string]any{"artifact_id": artID, "seq": 2},
		})
		if err != nil || res.IsError {
			t.Fatalf("%s failed: err=%v res=%+v", toolName, err, res)
		}
		var out OpenAppOutput
		rawSC, _ := json.Marshal(res.StructuredContent)
		if err := json.Unmarshal(rawSC, &out); err != nil {
			t.Fatalf("%s unmarshal structuredContent: %v", toolName, err)
		}
		if out.ProjectID != "" {
			t.Fatalf("%s leaked non-project scopeRef as project_id: got %q, want empty", toolName, out.ProjectID)
		}
		wantURL := "https://hub.example.com/artifacts/" + artID + "/v/2"
		if out.WebURL != wantURL {
			t.Fatalf("%s web_url = %q, want %q", toolName, out.WebURL, wantURL)
		}
	}
}

const nodeShellHarnessPrefix = `
const assert = require("assert");
const fs = require("fs");
const crypto = require("crypto");

const shellScript = fs.readFileSync(0, "utf8");

class FakeNode {
  constructor(tag) {
    this.tagName = tag ? tag.toUpperCase() : "#TEXT";
    this.children = [];
    this.attrs = {};
    this.listeners = {};
    this.textContent = "";
    this.value = "";
    this.hidden = false;
    this.disabled = false;
    this.checked = false;
    this.type = "";
    this.className = "";
    this.href = "";
    this.style = {};
    this.dataset = {};
    this.shadowRoot = null;
    this.ownerDocument = null;
    this.parentNode = null;
  }
  get firstChild() { return this.children[0] || null; }
  appendChild(ch) {
    ch.parentNode = this;
    if (!ch.ownerDocument) ch.ownerDocument = this.ownerDocument;
    this.children.push(ch);
    if (typeof ch.connectedCallback === "function") ch.connectedCallback();
    return ch;
  }
  removeChild(ch) {
    const idx = this.children.indexOf(ch);
    if (idx >= 0) this.children.splice(idx, 1);
    return ch;
  }
  setAttribute(k, v) { this.attrs[k] = String(v); }
  getAttribute(k) { return Object.prototype.hasOwnProperty.call(this.attrs, k) ? this.attrs[k] : null; }
  removeAttribute(k) { delete this.attrs[k]; if (k === "href") this.href = ""; }
  addEventListener(type, fn) {
    this.listeners[type] = this.listeners[type] || [];
    this.listeners[type].push(fn);
  }
  dispatchEvent(ev) {
    const list = this.listeners[ev.type] || [];
    for (const fn of list) fn(ev);
    if (ev.bubbles && this.parentNode) this.parentNode.dispatchEvent(ev);
    return true;
  }
  attachShadow() {
    this.shadowRoot = new FakeNode("#SHADOW");
    this.shadowRoot.ownerDocument = this.ownerDocument;
    return this.shadowRoot;
  }
}

class FakeCustomEvent {
  constructor(type, init = {}) {
    this.type = type;
    this.detail = init.detail !== undefined ? init.detail : null;
    this.bubbles = Boolean(init.bubbles);
    this.composed = Boolean(init.composed);
  }
}

const registry = new Map();
const customElements = {
  define(name, ctor) { registry.set(name, ctor); },
  get(name) { return registry.get(name); }
};

const winListeners = {};
const posted = [];
const parentObj = { postMessage(msg) { posted.push(msg); } };
const winObj = {
  parent: parentObj,
  addEventListener(type, fn) {
    winListeners[type] = winListeners[type] || [];
    winListeners[type].push(fn);
  }
};

const bodyEl = new FakeNode("body");
bodyEl.scrollWidth = 480;
bodyEl.scrollHeight = 280;
bodyEl.getBoundingClientRect = () => ({ width: 480, height: 280 });

const ids = {
  "scion-app-shell": bodyEl,
  "picker-back-bar": Object.assign(new FakeNode("div"), { hidden: true }),
  "picker-back-btn": new FakeNode("button"),
  "app-title": new FakeNode("h1"),
  "web-fallback-link": Object.assign(new FakeNode("a"), { hidden: true }),
  "display-mode-bar": Object.assign(new FakeNode("div"), { hidden: true }),
  "display-mode-banner": new FakeNode("p"),
  "expand-fullscreen-btn": Object.assign(new FakeNode("button"), { hidden: true }),
  "app-status": new FakeNode("p"),
  "preview-only-note": Object.assign(new FakeNode("p"), { hidden: true }),
  "app-picker": Object.assign(new FakeNode("section"), { hidden: true }),
  "picker-search-form": new FakeNode("form"),
  "picker-search-input": new FakeNode("input"),
  "picker-search-btn": new FakeNode("button"),
  "picker-browse-btn": new FakeNode("button"),
  "picker-status": new FakeNode("p"),
  "picker-list": new FakeNode("div"),
  "interactive-mount": Object.assign(new FakeNode("div"), { hidden: true }),
};
const docEl = new FakeNode("html");
const docObj = {
  documentElement: docEl,
  body: bodyEl,
  getElementById(id) { return ids[id] || null; },
  createElement(tag) {
    const Ctor = registry.get(tag.toLowerCase());
    const el = Ctor ? new Ctor() : new FakeNode(tag);
    el.ownerDocument = docObj;
    return el;
  },
  createTextNode(t) {
    const n = new FakeNode("#TEXT");
    n.textContent = String(t);
    return n;
  }
};

function sendFromParent(data) {
  for (const fn of (winListeners.message || [])) fn({ source: parentObj, data });
}
function flush() { return new Promise((r) => setTimeout(r, 0)); }

global.window = winObj;
global.document = docObj;
global.HTMLElement = FakeNode;
global.CustomEvent = FakeCustomEvent;
global.customElements = customElements;
if (!global.crypto) global.crypto = crypto.webcrypto;

eval(shellScript);

const checkOwnerActions = [{
  name: "checkOwner",
  label: "Check owner",
  mode: "request",
  input: {},
  output: { status: { kind: "string" } }
}];

function loadedMeta(seq, binding, digest) {
  return {
    seq,
    enabled: true,
    digest: digest || "sha256:digest-" + seq,
    binding: binding || "ab1.payload.sig" + seq,
    expiresAt: new Date(Date.now() + 300000).toISOString(),
    ownerDisplayName: "Ops Agent",
    ownerAvailability: "available",
    actions: checkOwnerActions,
  };
}

function toolCallsOf(name) {
  return posted.filter((m) => m.method === "tools/call" && m.params && m.params.name === name);
}
function displayModeCalls() {
  return posted.filter((m) => m.method === "ui/request-display-mode");
}
function sizeChangedCalls() {
  return posted.filter((m) => m.method === "ui/notifications/size-changed");
}
`

func runShellNodeTest(t *testing.T, bodyScript string) {
	t.Helper()
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; skipping shell adapter lifecycle test")
	}
	cmd := exec.Command(nodeBin, "-e", nodeShellHarnessPrefix+"\n"+bodyScript)
	cmd.Stdin = strings.NewReader(embeddedStatusCheckCardKitJS + "\n" + embeddedTypedAppCardKitJS + "\n" + embeddedMCPShellAdapterJS)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("node shell adapter test failed: %v\noutput:\n%s", err, string(out))
	}
}

func TestMCPAppsFullscreen_ShellAdapterNegotiation_Node(t *testing.T) {
	script := `
(async () => {
  const artA = "11111111-1111-4111-8111-111111111111";

  // 1. Handshake advertises inline + fullscreen (never pip).
  await flush();
  const initReq = posted.find((m) => m.method === "ui/initialize");
  assert.ok(initReq, "missing ui/initialize");
  assert.deepStrictEqual(initReq.params.appCapabilities.availableDisplayModes, ["inline", "fullscreen"]);
  sendFromParent({
    jsonrpc: "2.0",
    id: initReq.id,
    result: {
      protocolVersion: "2026-01-26",
      hostInfo: { name: "test-host", version: "1.0.0" },
      hostCapabilities: {},
      hostContext: { theme: "light", displayMode: "inline", availableDisplayModes: ["inline", "fullscreen"] }
    }
  });
  await flush();

  // 2. Offered & granted: requests fullscreen once, applies fullscreen mode, no repeat on redraw or exit.
  sendFromParent({
    jsonrpc: "2.0",
    method: "ui/notifications/tool-result",
    params: {
      structuredContent: { artifact_id: artA, seq: 1, title: "Dash A", web_url: "https://hub.example.com/artifacts/" + artA + "/v/1" },
      _meta: { "scion/app": { interactiveEligible: true, requestedPlacement: "fullscreen" } }
    }
  });
  await flush();
  assert.strictEqual(displayModeCalls().length, 1);
  assert.deepStrictEqual(displayModeCalls()[0].params, { mode: "fullscreen" });
  sendFromParent({ jsonrpc: "2.0", id: displayModeCalls()[0].id, result: { mode: "fullscreen" } });
  const load1 = toolCallsOf("app_load")[0];
  sendFromParent({ jsonrpc: "2.0", id: load1.id, result: { _meta: { "scion/app": loadedMeta(1, "ab1.a1.sig", "sha256:a1") } } });
  await flush();
  assert.strictEqual(docEl.dataset.displayMode, "fullscreen");
  assert.strictEqual(ids["display-mode-bar"].hidden, true);
  assert.strictEqual(ids["interactive-mount"].hidden, false);

  // Redraw / theme change does NOT re-request fullscreen.
  sendFromParent({ jsonrpc: "2.0", method: "ui/notifications/host-context-changed", params: { theme: "dark" } });
  await flush();
  assert.strictEqual(displayModeCalls().length, 1);

  // User exits fullscreen to inline: no automatic re-request, inline size reporting resumes.
  const sizesBeforeExit = sizeChangedCalls().length;
  sendFromParent({ jsonrpc: "2.0", method: "ui/notifications/host-context-changed", params: { displayMode: "inline" } });
  await flush();
  assert.strictEqual(docEl.dataset.displayMode, "inline");
  assert.strictEqual(displayModeCalls().length, 1, "must not re-request fullscreen after exit");
  assert.ok(sizeChangedCalls().length > sizesBeforeExit, "must report inline size after exit");
  assert.strictEqual(ids["expand-fullscreen-btn"].hidden, false, "deliberate Expand button available after exit");

  // 3. Already fullscreen: zero new ui/request-display-mode calls.
  sendFromParent({ jsonrpc: "2.0", method: "ui/notifications/host-context-changed", params: { displayMode: "fullscreen" } });
  sendFromParent({
    jsonrpc: "2.0",
    method: "ui/notifications/tool-result",
    params: {
      structuredContent: { artifact_id: artA, seq: 1, title: "Dash A", web_url: "https://hub.example.com/artifacts/" + artA + "/v/1" },
      _meta: { "scion/app": { interactiveEligible: true, requestedPlacement: "fullscreen" } }
    }
  });
  await flush();
  assert.strictEqual(displayModeCalls().length, 1, "already fullscreen must not call requestDisplayMode");

  // 4. Offered & declined: shows clear banner + deliberate Expand button; controls remain usable.
  sendFromParent({ jsonrpc: "2.0", method: "ui/notifications/host-context-changed", params: { displayMode: "inline", availableDisplayModes: ["inline", "fullscreen"] } });
  sendFromParent({
    jsonrpc: "2.0",
    method: "ui/notifications/tool-result",
    params: {
      structuredContent: { artifact_id: artA, seq: 2, title: "Dash A", web_url: "https://hub.example.com/artifacts/" + artA + "/v/2" },
      _meta: { "scion/app": { interactiveEligible: true, requestedPlacement: "fullscreen" } }
    }
  });
  await flush();
  assert.strictEqual(displayModeCalls().length, 2);
  sendFromParent({ jsonrpc: "2.0", id: displayModeCalls()[1].id, result: { mode: "inline" } });
  const loadDeclined = toolCallsOf("app_load")[toolCallsOf("app_load").length - 1];
  sendFromParent({ jsonrpc: "2.0", id: loadDeclined.id, result: { _meta: { "scion/app": loadedMeta(2, "ab1.a2.sig", "sha256:a2") } } });
  await flush();
  assert.strictEqual(ids["display-mode-bar"].hidden, false);
  assert.ok(ids["display-mode-banner"].textContent.toLowerCase().includes("declined"));
  assert.strictEqual(ids["expand-fullscreen-btn"].hidden, false);
  assert.strictEqual(ids["interactive-mount"].firstChild.model.canRun, true, "controls stay usable after refusal");

  // Deliberate Expand click issues one requestDisplayMode.
  ids["expand-fullscreen-btn"].dispatchEvent({ type: "click" });
  await flush();
  assert.strictEqual(displayModeCalls().length, 3);
  sendFromParent({ jsonrpc: "2.0", id: displayModeCalls()[2].id, result: { mode: "fullscreen" } });
  await flush();
  assert.strictEqual(docEl.dataset.displayMode, "fullscreen");
  assert.strictEqual(ids["display-mode-bar"].hidden, true);

  // 5. Offered & RPC error: shows clear banner, keeps controls usable.
  sendFromParent({ jsonrpc: "2.0", method: "ui/notifications/host-context-changed", params: { displayMode: "inline", availableDisplayModes: ["inline", "fullscreen"] } });
  sendFromParent({
    jsonrpc: "2.0",
    method: "ui/notifications/tool-result",
    params: {
      structuredContent: { artifact_id: artA, seq: 2, title: "Dash A", web_url: "https://hub.example.com/artifacts/" + artA + "/v/2" },
      _meta: { "scion/app": { interactiveEligible: true, requestedPlacement: "fullscreen" } }
    }
  });
  await flush();
  assert.strictEqual(displayModeCalls().length, 4);
  sendFromParent({ jsonrpc: "2.0", id: displayModeCalls()[3].id, error: { code: -32000, message: "denied" } });
  await flush();
  assert.strictEqual(ids["display-mode-bar"].hidden, false);
  assert.ok(ids["display-mode-banner"].textContent.toLowerCase().includes("could not be enabled"));

  // 6. Absent / unsupported: zero requestDisplayMode calls, clear banner, no Expand button.
  sendFromParent({ jsonrpc: "2.0", method: "ui/notifications/host-context-changed", params: { displayMode: "inline", availableDisplayModes: ["inline"] } });
  sendFromParent({
    jsonrpc: "2.0",
    method: "ui/notifications/tool-result",
    params: {
      structuredContent: { artifact_id: artA, seq: 2, title: "Dash A", web_url: "https://hub.example.com/artifacts/" + artA + "/v/2" },
      _meta: { "scion/app": { interactiveEligible: true, requestedPlacement: "fullscreen" } }
    }
  });
  await flush();
  assert.strictEqual(displayModeCalls().length, 4, "unsupported host must not call requestDisplayMode");
  assert.strictEqual(ids["display-mode-bar"].hidden, false);
  assert.ok(ids["display-mode-banner"].textContent.toLowerCase().includes("not available"));
  assert.strictEqual(ids["expand-fullscreen-btn"].hidden, true);
  console.log("OK");
  process.exit(0);
})().catch((e) => { console.error(e); process.exit(1); });
`
	runShellNodeTest(t, script)
}

func TestMCPAppsFullscreen_SameGenerationTimeoutRace_Node(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; skipping shell adapter lifecycle test")
	}

	script := `
const assert = require("assert");
const fs = require("fs");
const vm = require("vm");
const crypto = require("crypto");

const shellScript = fs.readFileSync(0, "utf8");
const realSetTimeout = setTimeout;
function flush() { return new Promise((r) => realSetTimeout(r, 0)); }

class FakeNode {
  constructor(tag) {
    this.tagName = tag ? tag.toUpperCase() : "#TEXT";
    this.children = [];
    this.attrs = {};
    this.listeners = {};
    this.textContent = "";
    this.value = "";
    this.hidden = false;
    this.disabled = false;
    this.style = {};
    this.dataset = {};
    this.ownerDocument = null;
    this.parentNode = null;
  }
  get firstChild() { return this.children[0] || null; }
  appendChild(ch) {
    ch.parentNode = this;
    if (!ch.ownerDocument) ch.ownerDocument = this.ownerDocument;
    this.children.push(ch);
    return ch;
  }
  removeChild(ch) {
    const idx = this.children.indexOf(ch);
    if (idx >= 0) this.children.splice(idx, 1);
    return ch;
  }
  setAttribute(k, v) { this.attrs[k] = String(v); }
  getAttribute(k) { return Object.prototype.hasOwnProperty.call(this.attrs, k) ? this.attrs[k] : null; }
  removeAttribute(k) { delete this.attrs[k]; }
  addEventListener(type, fn) {
    this.listeners[type] = this.listeners[type] || [];
    this.listeners[type].push(fn);
  }
  dispatchEvent(ev) {
    const list = this.listeners[ev.type] || [];
    for (const fn of list) fn(ev);
    return true;
  }
}

class FakeCustomEvent {
  constructor(type, init = {}) {
    this.type = type;
    this.detail = init.detail !== undefined ? init.detail : null;
    this.bubbles = Boolean(init.bubbles);
    this.composed = Boolean(init.composed);
  }
}

const registry = new Map();
const customElements = {
  define(name, ctor) { registry.set(name, ctor); },
  get(name) { return registry.get(name); }
};

const winListeners = {};
const posted = [];
const parentObj = { postMessage(msg) { posted.push(msg); } };
const winObj = {
  parent: parentObj,
  addEventListener(type, fn) {
    winListeners[type] = winListeners[type] || [];
    winListeners[type].push(fn);
  }
};

const bodyEl = new FakeNode("body");
bodyEl.scrollWidth = 480;
bodyEl.scrollHeight = 280;
bodyEl.getBoundingClientRect = () => ({ width: 480, height: 280 });

const ids = {
  "scion-app-shell": bodyEl,
  "picker-back-bar": Object.assign(new FakeNode("div"), { hidden: true }),
  "picker-back-btn": new FakeNode("button"),
  "app-title": new FakeNode("h1"),
  "web-fallback-link": Object.assign(new FakeNode("a"), { hidden: true }),
  "display-mode-bar": Object.assign(new FakeNode("div"), { hidden: true }),
  "display-mode-banner": new FakeNode("p"),
  "expand-fullscreen-btn": Object.assign(new FakeNode("button"), { hidden: true }),
  "app-status": new FakeNode("p"),
  "preview-only-note": Object.assign(new FakeNode("p"), { hidden: true }),
  "app-picker": Object.assign(new FakeNode("section"), { hidden: true }),
  "picker-search-form": new FakeNode("form"),
  "picker-search-input": new FakeNode("input"),
  "picker-search-btn": new FakeNode("button"),
  "picker-browse-btn": new FakeNode("button"),
  "picker-status": new FakeNode("p"),
  "picker-list": new FakeNode("div"),
  "interactive-mount": Object.assign(new FakeNode("div"), { hidden: true }),
};
const docEl = new FakeNode("html");
const docObj = {
  documentElement: docEl,
  body: bodyEl,
  getElementById(id) { return ids[id] || null; },
  createElement(tag) {
    const Ctor = registry.get(tag.toLowerCase());
    const el = Ctor ? new Ctor() : new FakeNode(tag);
    el.ownerDocument = docObj;
    return el;
  },
  createTextNode(t) {
    const n = new FakeNode("#TEXT");
    n.textContent = String(t);
    return n;
  }
};

let nowMs = 0;
let nextTimerId = 1;
const timers = new Map();
function fakeSetTimeout(fn, delay) {
  const id = nextTimerId++;
  const ms = Number(delay) > 0 ? Number(delay) : 0;
  timers.set(id, { fn, fireAt: nowMs + ms, delay: ms });
  return id;
}
function fakeClearTimeout(id) {
  timers.delete(id);
}
function advanceTimers(ms) {
  const target = nowMs + ms;
  while (true) {
    let nextId = null;
    let nextEntry = null;
    for (const [id, entry] of timers.entries()) {
      if (entry.fireAt <= target && (!nextEntry || entry.fireAt < nextEntry.fireAt)) {
        nextId = id;
        nextEntry = entry;
      }
    }
    if (nextId === null) break;
    timers.delete(nextId);
    nowMs = nextEntry.fireAt;
    nextEntry.fn();
  }
  nowMs = target;
}

const sandbox = {
  window: winObj,
  document: docObj,
  HTMLElement: FakeNode,
  CustomEvent: FakeCustomEvent,
  customElements,
  console: { debug() {}, log() {}, warn() {}, error() {} },
  URL,
  crypto: { randomUUID: () => crypto.randomUUID() },
  setTimeout: fakeSetTimeout,
  clearTimeout: fakeClearTimeout,
  Map, Promise, Date, Math, Number, String, Boolean, Array, Object, JSON, RegExp, isFinite
};
sandbox.globalThis = sandbox;
vm.runInNewContext(shellScript, sandbox);

function sendFromParent(data) {
  for (const fn of (winListeners.message || [])) fn({ source: parentObj, data });
}
function displayModeCalls() {
  return posted.filter((m) => m.method === "ui/request-display-mode");
}

(async () => {
  const artA = "11111111-1111-4111-8111-111111111111";

  await flush();
  const initReq = posted.find((m) => m.method === "ui/initialize");
  assert.ok(initReq, "missing ui/initialize");
  sendFromParent({
    jsonrpc: "2.0",
    id: initReq.id,
    result: {
      protocolVersion: "2026-01-26",
      hostInfo: { name: "test-host", version: "1.0.0" },
      hostCapabilities: {},
      hostContext: { theme: "light", displayMode: "inline", availableDisplayModes: ["inline", "fullscreen"] }
    }
  });
  await flush();

  // Launch fullscreen-requested app -> Request 1 dispatched.
  sendFromParent({
    jsonrpc: "2.0",
    method: "ui/notifications/tool-result",
    params: {
      structuredContent: { artifact_id: artA, seq: 1, title: "Dash A", web_url: "https://hub.example.com/artifacts/" + artA + "/v/1" },
      _meta: { "scion/app": { interactiveEligible: true, requestedPlacement: "fullscreen" } }
    }
  });
  await flush();
  assert.strictEqual(displayModeCalls().length, 1);
  const req1Id = displayModeCalls()[0].id;
  assert.strictEqual(ids["expand-fullscreen-btn"].disabled, true);

  // 1. Request 1 times out after 5000ms.
  advanceTimers(5000);
  await flush();
  assert.strictEqual(ids["display-mode-bar"].hidden, false);
  assert.ok(ids["display-mode-banner"].textContent.toLowerCase().includes("timed out"));
  assert.strictEqual(ids["expand-fullscreen-btn"].hidden, false);
  assert.strictEqual(ids["expand-fullscreen-btn"].disabled, false);
  assert.strictEqual(docEl.dataset.displayMode, "inline");

  // 2. Request 2 is dispatched in the SAME mount generation via deliberate Expand.
  ids["expand-fullscreen-btn"].dispatchEvent({ type: "click" });
  await flush();
  assert.strictEqual(displayModeCalls().length, 2);
  const req2Id = displayModeCalls()[1].id;
  assert.strictEqual(ids["expand-fullscreen-btn"].disabled, true);

  // 3. Late reply to Request 1 arrives while Request 2 is in flight -> must be ignored.
  advanceTimers(1000);
  sendFromParent({ jsonrpc: "2.0", id: req1Id, result: { mode: "fullscreen" } });
  await flush();
  assert.strictEqual(docEl.dataset.displayMode, "inline", "late Request 1 reply must not apply stale displayMode");
  assert.strictEqual(ids["display-mode-bar"].hidden, false, "late Request 1 reply must not clear Request 2 notice bar");
  assert.ok(ids["display-mode-banner"].textContent.toLowerCase().includes("timed out"), "late Request 1 reply must not alter banner");
  assert.strictEqual(ids["expand-fullscreen-btn"].disabled, true, "Request 2 must remain in flight");

  // Clicking Expand again while Request 2 is in flight must still be suppressed.
  ids["expand-fullscreen-btn"].dispatchEvent({ type: "click" });
  await flush();
  assert.strictEqual(displayModeCalls().length, 2, "displayModeInFlight must remain true after ignored Request 1 reply");

  // 4. Request 2 reply then settles Request 2 cleanly.
  sendFromParent({ jsonrpc: "2.0", id: req2Id, result: { mode: "fullscreen" } });
  await flush();
  assert.strictEqual(docEl.dataset.displayMode, "fullscreen");
  assert.strictEqual(ids["display-mode-bar"].hidden, true);
  assert.strictEqual(ids["expand-fullscreen-btn"].disabled, false);

  // 5. Late JSON-RPC error for a timed-out request must NOT clear Request 4's timer.
  sendFromParent({ jsonrpc: "2.0", method: "ui/notifications/host-context-changed", params: { displayMode: "inline" } });
  await flush();
  ids["expand-fullscreen-btn"].dispatchEvent({ type: "click" });
  await flush();
  assert.strictEqual(displayModeCalls().length, 3);
  const req3Id = displayModeCalls()[2].id;
  advanceTimers(5000);
  await flush();
  assert.strictEqual(ids["expand-fullscreen-btn"].disabled, false);

  ids["expand-fullscreen-btn"].dispatchEvent({ type: "click" });
  await flush();
  assert.strictEqual(displayModeCalls().length, 4);
  const req4Id = displayModeCalls()[3].id;
  assert.strictEqual(ids["expand-fullscreen-btn"].disabled, true);

  advanceTimers(1000);
  sendFromParent({ jsonrpc: "2.0", id: req3Id, error: { code: -32000, message: "late failure" } });
  await flush();
  assert.strictEqual(ids["expand-fullscreen-btn"].disabled, true, "late Request 3 error must not clear Request 4 in-flight state");
  assert.ok(ids["display-mode-banner"].textContent.toLowerCase().includes("timed out"), "late Request 3 error must not overwrite banner");

  // Request 4's own 5000ms timer must still be intact and fire after remaining 4000ms.
  advanceTimers(4000);
  await flush();
  assert.strictEqual(ids["expand-fullscreen-btn"].disabled, false, "Request 4 timer must still fire on schedule");
  assert.ok(ids["display-mode-banner"].textContent.toLowerCase().includes("timed out"));

  // Late reply for Request 4 with NO subsequent request must also be ignored.
  advanceTimers(1000);
  sendFromParent({ jsonrpc: "2.0", id: req4Id, result: { mode: "fullscreen" } });
  await flush();
  assert.strictEqual(docEl.dataset.displayMode, "inline", "late reply after timeout without retry must be ignored");
  assert.strictEqual(ids["display-mode-bar"].hidden, false);

  console.log("OK");
  process.exit(0);
})().catch((e) => { console.error(e); process.exit(1); });
`

	cmd := exec.Command(nodeBin, "-e", script)
	cmd.Stdin = strings.NewReader(embeddedStatusCheckCardKitJS + "\n" + embeddedTypedAppCardKitJS + "\n" + embeddedMCPShellAdapterJS)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("node shell adapter timeout race test failed: %v\noutput:\n%s", err, string(out))
	}
}

func TestMCPAppsGlobalPicker_ShellAdapterLifecycle_Node(t *testing.T) {
	script := `
(async () => {
  const artA = "11111111-1111-4111-8111-111111111111";
  const artB = "22222222-2222-4222-8222-222222222222";

  await flush();
  const initReq = posted.find((m) => m.method === "ui/initialize");
  sendFromParent({
    jsonrpc: "2.0",
    id: initReq.id,
    result: {
      protocolVersion: "2026-01-26",
      hostInfo: { name: "test-host", version: "1.0.0" },
      hostCapabilities: {},
      hostContext: { theme: "light" }
    }
  });
  await flush();

  // 1. Empty scion_apps launch opens picker and issues find_app({browse:true}), 0 app_select / app_load / app_action.
  sendFromParent({ jsonrpc: "2.0", method: "ui/notifications/tool-input", params: { arguments: {} } });
  sendFromParent({
    jsonrpc: "2.0",
    method: "ui/notifications/tool-result",
    params: {
      structuredContent: { picker: true, ui_resource_uri: "ui://scion/app-shell", fallback_mode: "global_picker" },
      _meta: { "scion/app": { picker: true, requestedPlacement: "global_picker" } }
    }
  });
  await flush();
  assert.strictEqual(ids["app-picker"].hidden, false);
  assert.strictEqual(ids["web-fallback-link"].hidden, true, "web link must be hidden in picker before selection");
  assert.strictEqual(ids["web-fallback-link"].href, "", "web link must have empty href in picker before selection");
  assert.strictEqual(toolCallsOf("find_app").length, 1);
  assert.deepStrictEqual(toolCallsOf("find_app")[0].params.arguments, { browse: true });
  assert.strictEqual(toolCallsOf("app_select").length, 0);
  assert.strictEqual(toolCallsOf("app_load").length, 0);
  assert.strictEqual(toolCallsOf("app_action").length, 0);

  // 2. Empty result: shows empty notice, 0 opens.
  sendFromParent({
    jsonrpc: "2.0",
    id: toolCallsOf("find_app")[0].id,
    result: { structuredContent: { status: "none", matches: [], truncated: false } }
  });
  await flush();
  assert.strictEqual(ids["picker-list"].children.length, 0);
  assert.ok(ids["picker-status"].textContent.toLowerCase().includes("no readable apps"));
  assert.strictEqual(toolCallsOf("app_select").length, 0);

  // 3. Single result: renders 1 row and NEVER auto-opens.
  ids["picker-browse-btn"].dispatchEvent({ type: "click" });
  await flush();
  const find2 = toolCallsOf("find_app")[1];
  sendFromParent({
    jsonrpc: "2.0",
    id: find2.id,
    result: {
      structuredContent: {
        status: "multiple",
        matches: [{ artifact_id: artA, seq: 1, title: "Alpha Status", publisher: "ops-lead", published_at: "2026-12-27T00:00:00Z" }],
        truncated: false
      }
    }
  });
  await flush();
  assert.strictEqual(ids["picker-list"].children.length, 1);
  assert.strictEqual(toolCallsOf("app_select").length, 0, "single match must NOT auto-open");
  assert.strictEqual(toolCallsOf("app_load").length, 0);

  // 4. Multiple results (with truncated=true): select NON-FIRST match B, verify pinned app_select -> app_load -> 1 action.
  ids["picker-search-input"].value = "dash";
  ids["picker-search-form"].dispatchEvent({ type: "submit", preventDefault() {} });
  await flush();
  const find3 = toolCallsOf("find_app")[2];
  assert.deepStrictEqual(find3.params.arguments, { query: "dash" });
  sendFromParent({
    jsonrpc: "2.0",
    id: find3.id,
    result: {
      structuredContent: {
        status: "multiple",
        matches: [
          { artifact_id: artA, seq: 1, title: "Alpha Dash", publisher: "ops-lead", published_at: "2026-12-27T01:00:00Z" },
          { artifact_id: artB, seq: 2, title: "Beta Dash", publisher: "release-lead", project: "Beta", published_at: "2026-12-27T02:00:00Z" }
        ],
        truncated: true
      }
    }
  });
  await flush();
  assert.strictEqual(ids["picker-list"].children.length, 2);
  assert.ok(ids["picker-status"].textContent.toLowerCase().includes("narrow"));
  assert.strictEqual(toolCallsOf("app_select").length, 0);

  // Click second row (Beta Dash v2).
  ids["picker-list"].children[1].dispatchEvent({ type: "click" });
  await flush();
  assert.strictEqual(toolCallsOf("app_select").length, 1);
  const sel1 = toolCallsOf("app_select")[0];
  assert.deepStrictEqual(sel1.params.arguments, { artifact_id: artB, seq: 2 });
  sendFromParent({
    jsonrpc: "2.0",
    id: sel1.id,
    result: {
      structuredContent: { artifact_id: artB, seq: 2, title: "Beta Dash", web_url: "https://hub.example.com/artifacts/" + artB + "/v/2" },
      _meta: { "scion/app": { interactiveEligible: true } }
    }
  });
  await flush();
  assert.strictEqual(ids["app-picker"].hidden, true);
  assert.strictEqual(ids["picker-back-bar"].hidden, false);
  assert.strictEqual(ids["app-title"].textContent, "Beta Dash");
  assert.strictEqual(toolCallsOf("app_load").length, 1);
  const loadB = toolCallsOf("app_load")[0];
  assert.strictEqual(loadB.params.arguments.artifact_id, artB);
  assert.strictEqual(loadB.params.arguments.seq, 2);
  sendFromParent({ jsonrpc: "2.0", id: loadB.id, result: { _meta: { "scion/app": loadedMeta(2, "ab1.b2.sig", "sha256:b2") } } });
  await flush();

  // Confirm 1 action with skipConfirmation on Beta Dash.
  const cardB = ids["interactive-mount"].firstChild;
  assert.ok(cardB && cardB.model.canRun === true);
  cardB.dispatchEvent(new FakeCustomEvent("scion-check-run"));
  cardB.dispatchEvent(new FakeCustomEvent("scion-check-confirm", { detail: { skipConfirmation: true } }));
  await flush();
  assert.strictEqual(toolCallsOf("app_action").length, 1);
  const actB = toolCallsOf("app_action")[0];
  sendFromParent({
    jsonrpc: "2.0",
    id: actB.id,
    result: { _meta: { "scion/app": { id: "req-b1", seq: 2, state: "queued", revision: 1, deadline: new Date(Date.now() + 60000).toISOString() } } }
  });
  await flush();
  assert.strictEqual(cardB.model.skipConfirmationActive, true);

  // 5. Back to Scion Apps clears all prior state and re-browses; selecting Alpha Dash inherits ZERO state.
  ids["picker-back-btn"].dispatchEvent({ type: "click" });
  await flush();
  assert.strictEqual(ids["app-picker"].hidden, false);
  assert.strictEqual(ids["interactive-mount"].hidden, true);
  assert.strictEqual(ids["interactive-mount"].firstChild, null);
  assert.strictEqual(ids["web-fallback-link"].hidden, true);
  const find4 = toolCallsOf("find_app")[3];
  assert.deepStrictEqual(find4.params.arguments, { browse: true });
  sendFromParent({
    jsonrpc: "2.0",
    id: find4.id,
    result: {
      structuredContent: {
        status: "multiple",
        matches: [{ artifact_id: artA, seq: 1, title: "Alpha Dash", publisher: "ops-lead", published_at: "2026-12-27T01:00:00Z" }],
        truncated: false
      }
    }
  });
  await flush();
  ids["picker-list"].children[0].dispatchEvent({ type: "click" });
  await flush();
  const sel2 = toolCallsOf("app_select")[1];
  sendFromParent({
    jsonrpc: "2.0",
    id: sel2.id,
    result: {
      structuredContent: { artifact_id: artA, seq: 1, title: "Alpha Dash", web_url: "https://hub.example.com/artifacts/" + artA + "/v/1" },
      _meta: { "scion/app": { interactiveEligible: true } }
    }
  });
  await flush();
  const loadA = toolCallsOf("app_load")[1];
  sendFromParent({ jsonrpc: "2.0", id: loadA.id, result: { _meta: { "scion/app": loadedMeta(1, "ab1.a1.sig", "sha256:a1") } } });
  await flush();
  const cardA = ids["interactive-mount"].firstChild;
  assert.ok(cardA);
  assert.strictEqual(cardA.model.skipConfirmationActive, false, "must not inherit skip preference from prior selection");
  assert.strictEqual(cardA.model.selectedResult, null, "must not inherit result from prior selection");
  assert.strictEqual(toolCallsOf("app_action").length, 1, "must not replay prior action");

  console.log("OK");
  process.exit(0);
})().catch((e) => { console.error(e); process.exit(1); });
`
	runShellNodeTest(t, script)
}
