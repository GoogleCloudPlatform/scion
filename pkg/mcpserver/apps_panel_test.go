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

func TestMCPAppsPanel_RegistrationAndStatelessMetadata(t *testing.T) {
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

	// 1. Flag OFF: open_app_in_panel is hidden and calling it fails.
	appsEnabled.Store(false)
	sessOff := connectMCPAppClient(t, ctx, ts.URL+"/mcp", "scion_pat_ada", true)
	toolsOff, err := sessOff.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools(off): %v", err)
	}
	for _, tl := range toolsOff.Tools {
		if tl.Name == "open_app_in_panel" {
			t.Fatal("open_app_in_panel must not be listed when hub.artifacts_apps is disabled")
		}
	}
	if _, err := sessOff.CallTool(ctx, &mcp.CallToolParams{Name: "open_app_in_panel", Arguments: map[string]any{}}); err == nil {
		t.Fatal("CallTool(open_app_in_panel) succeeded when hub.artifacts_apps is disabled, want error")
	}

	// 2. Flag ON: both UI-capable and non-UI stateless clients see identical static metadata.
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

		// Inline open_app MUST remain unchanged and MUST NOT carry vendor entrypoints.
		openInline := byName["open_app"]
		if openInline == nil {
			t.Fatalf("missing open_app (withUICap=%t)", withUICap)
		}
		if _, hasAG := openInline.Meta[MCPAntigravityUIMetaKey]; hasAG {
			t.Fatalf("open_app must not declare %s metadata, got %+v", MCPAntigravityUIMetaKey, openInline.Meta)
		}

		// Panel tool declares shared resourceUri, model visibility, ReadOnlyHint, and exact Antigravity aux_pane entrypoint.
		panelTool := byName["open_app_in_panel"]
		if panelTool == nil {
			t.Fatalf("missing open_app_in_panel (withUICap=%t)", withUICap)
		}
		if vis := extractToolVisibility(t, panelTool); !slices.Equal(vis, []string{"model"}) {
			t.Fatalf("open_app_in_panel visibility = %v, want [model]", vis)
		}
		uiMap, ok := panelTool.Meta["ui"].(map[string]any)
		if !ok || uiMap["resourceUri"] != MCPAppShellResourceURI {
			t.Fatalf("open_app_in_panel _meta.ui = %+v, want resourceUri=%q", panelTool.Meta["ui"], MCPAppShellResourceURI)
		}
		agMap, ok := panelTool.Meta[MCPAntigravityUIMetaKey].(map[string]any)
		if !ok {
			t.Fatalf("open_app_in_panel missing _meta[%q]: %+v", MCPAntigravityUIMetaKey, panelTool.Meta)
		}
		eps, ok := agMap["entrypoints"].([]any)
		if !ok || len(eps) != 1 {
			t.Fatalf("open_app_in_panel entrypoints = %#v, want 1 entry", agMap["entrypoints"])
		}
		ep, ok := eps[0].(map[string]any)
		if !ok || ep["type"] != "aux_pane" || ep["title"] != "Scion Apps" || len(ep) != 2 {
			t.Fatalf("open_app_in_panel entrypoint = %#v, want {type:aux_pane, title:Scion Apps}", eps[0])
		}
		if panelTool.Annotations == nil || !panelTool.Annotations.ReadOnlyHint {
			t.Fatalf("open_app_in_panel annotations = %+v, want ReadOnlyHint=true", panelTool.Annotations)
		}
		if !strings.Contains(strings.ToLower(panelTool.Description), "untrusted data") {
			t.Fatalf("open_app_in_panel description missing untrusted data warning: %q", panelTool.Description)
		}
	}
}

func TestMCPAppsPanel_EmptyAndInvalidInputs(t *testing.T) {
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

	// 1. Empty {} manual launch returns explicit unbound result with zero artifact/app calls.
	emptyRes, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "open_app_in_panel",
		Arguments: map[string]any{},
	})
	if err != nil || emptyRes.IsError {
		t.Fatalf("empty open_app_in_panel failed: err=%v res=%+v", err, emptyRes)
	}
	if artifactReads.Load() != 0 || appCalls.Load() != 0 {
		t.Fatalf("empty launch made backend calls: artifactReads=%d appCalls=%d", artifactReads.Load(), appCalls.Load())
	}
	var out OpenAppInPanelOutput
	rawSC, _ := json.Marshal(emptyRes.StructuredContent)
	if err := json.Unmarshal(rawSC, &out); err != nil {
		t.Fatalf("unmarshal structuredContent: %v", err)
	}
	if !out.Unbound || out.ArtifactID != "" || out.Seq != 0 || out.WebURL != "" || out.UIResourceURI != MCPAppShellResourceURI || out.FallbackMode != "panel_unbound" {
		t.Fatalf("unexpected empty launch output: %+v", out)
	}
	appMeta, ok := emptyRes.Meta[mcpAppMetaKey].(map[string]any)
	if !ok || appMeta["unbound"] != true {
		t.Fatalf("empty launch missing _meta[%q].unbound=true: %+v", mcpAppMetaKey, emptyRes.Meta)
	}
	if _, hasElig := appMeta["interactiveEligible"]; hasElig {
		t.Fatalf("empty launch must not emit interactiveEligible: %+v", appMeta)
	}
	if len(emptyRes.Content) != 1 {
		t.Fatalf("unexpected content length: %+v", emptyRes.Content)
	}
	if txt, ok := emptyRes.Content[0].(*mcp.TextContent); !ok || txt.Text != panelUnboundPrompt {
		t.Fatalf("empty launch text = %+v, want %q", emptyRes.Content[0], panelUnboundPrompt)
	}

	// 2. Direct unit tests for decodeOpenAppInPanelInput covering explicit null,
	// empty strings, partial objects, unknown keys, floats, non-canonical UUIDs, and non-objects.
	validID := uuid.NewString()
	badPayloads := []struct {
		name string
		raw  string
	}{
		{"explicit_null", `null`},
		{"array", `[]`},
		{"string", `""`},
		{"number", `123`},
		{"artifact_id_null", `{"artifact_id":null,"seq":1}`},
		{"seq_null", `{"artifact_id":"` + validID + `","seq":null}`},
		{"empty_artifact_id", `{"artifact_id":"","seq":1}`},
		{"partial_artifact_only", `{"artifact_id":"` + validID + `"}`},
		{"partial_seq_only", `{"seq":1}`},
		{"seq_zero", `{"artifact_id":"` + validID + `","seq":0}`},
		{"seq_negative", `{"artifact_id":"` + validID + `","seq":-2}`},
		{"seq_float", `{"artifact_id":"` + validID + `","seq":1.5}`},
		{"seq_string", `{"artifact_id":"` + validID + `","seq":"1"}`},
		{"uppercase_uuid", `{"artifact_id":"` + strings.ToUpper(validID) + `","seq":1}`},
		{"padded_uuid", `{"artifact_id":" ` + validID + ` ","seq":1}`},
		{"not_a_uuid", `{"artifact_id":"not-a-uuid","seq":1}`},
		{"unknown_key_only", `{"extra":true}`},
		{"unknown_key_with_pinned", `{"artifact_id":"` + validID + `","seq":1,"extra":true}`},
		{"duplicate_key", `{"artifact_id":"` + validID + `","artifact_id":"` + validID + `","seq":1}`},
	}
	for _, tc := range badPayloads {
		if _, _, _, err := decodeOpenAppInPanelInput([]byte(tc.raw)); err == nil {
			t.Fatalf("decodeOpenAppInPanelInput(%s=%s) succeeded, want error", tc.name, tc.raw)
		}
	}

	// 3. Invalid payloads sent over MCP tools/call are rejected with ZERO artifact lookup.
	badArgs := []map[string]any{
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
		{"unknown": "x"},
		{"artifact_id": validID, "seq": 1, "unknown": "x"},
	}
	for _, args := range badArgs {
		res, callErr := sess.CallTool(ctx, &mcp.CallToolParams{
			Name:      "open_app_in_panel",
			Arguments: args,
		})
		if callErr == nil && (res == nil || !res.IsError) {
			t.Fatalf("open_app_in_panel(%v) succeeded, want error", args)
		}
	}
	if artifactReads.Load() != 0 || appCalls.Load() != 0 {
		t.Fatalf("invalid inputs triggered backend calls: artifactReads=%d appCalls=%d", artifactReads.Load(), appCalls.Load())
	}
}

func TestMCPAppsPanel_PinnedLaunchAndAuthzInvariants(t *testing.T) {
	ctx := context.Background()
	artID := uuid.NewString()
	var appsEnabled atomic.Bool
	appsEnabled.Store(true)
	var hostTrusted atomic.Bool
	var viewerEligible atomic.Bool

	fakeHub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		authz := r.Header.Get("Authorization")
		switch r.URL.Path {
		case "/api/v1/auth/me":
			switch authz {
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
					"title":      "Ops Status",
					"scopeKind":  "project",
					"scopeRef":   "proj-1",
					"currentSeq": 3,
				},
			})
		case "/api/v1/artifacts/" + artID + "/app/requests":
			if !viewerEligible.Load() {
				w.WriteHeader(http.StatusForbidden)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "forbidden"})
				return
			}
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

	// 1. Default nil VerifyInteractiveHost:
	//    - non-OAuth fails closed (preview-only, no interactiveEligible)
	//    - delegated OAuth read+invoke succeeds with interactiveEligible=true
	//    - delegated OAuth read-only stays preview-only
	//    - delegated OAuth messaging-only gets HTTP 403 insufficient_scope on BOTH empty {} and pinned calls
	viewerEligible.Store(true)
	tsNil := newSrv(nil)

	nonOAuthSess := connectMCPAppClient(t, ctx, tsNil.URL+"/mcp", "scion_pat_ada", true)
	nonOAuthRes, err := nonOAuthSess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "open_app_in_panel",
		Arguments: map[string]any{"artifact_id": artID, "seq": 2},
	})
	if err != nil || nonOAuthRes.IsError {
		t.Fatalf("non-OAuth pinned open_app_in_panel: err=%v res=%+v", err, nonOAuthRes)
	}
	if _, hasMeta := nonOAuthRes.Meta[mcpAppMetaKey]; hasMeta {
		t.Fatalf("nil VerifyInteractiveHost non-OAuth must withhold _meta[%q], got %+v", mcpAppMetaKey, nonOAuthRes.Meta)
	}

	// Inline open_app still works with omitted seq defaulting to CurrentSeq=3.
	inlineRes, err := nonOAuthSess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "open_app",
		Arguments: map[string]any{"artifact_id": artID},
	})
	if err != nil || inlineRes.IsError {
		t.Fatalf("inline open_app preserved check failed: err=%v res=%+v", err, inlineRes)
	}
	var inlineOut OpenAppOutput
	rawInline, _ := json.Marshal(inlineRes.StructuredContent)
	_ = json.Unmarshal(rawInline, &inlineOut)
	if inlineOut.Seq != 3 || inlineOut.ArtifactID != artID {
		t.Fatalf("inline open_app output changed: %+v", inlineOut)
	}

	// Delegated OAuth read+invoke emits interactiveEligible=true even with nil VerifyInteractiveHost.
	oauthInteractSess := connectMCPAppClient(t, ctx, tsNil.URL+"/mcp", "oauth_interact", true)
	interactRes, err := oauthInteractSess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "open_app_in_panel",
		Arguments: map[string]any{"artifact_id": artID, "seq": 2},
	})
	if err != nil || interactRes.IsError {
		t.Fatalf("oauth_interact open_app_in_panel: err=%v res=%+v", err, interactRes)
	}
	if m, ok := interactRes.Meta[mcpAppMetaKey].(map[string]any); !ok || m["interactiveEligible"] != true {
		t.Fatalf("oauth_interact open_app_in_panel missing interactiveEligible=true: %+v", interactRes.Meta)
	}
	var panelOut OpenAppInPanelOutput
	rawPanel, _ := json.Marshal(interactRes.StructuredContent)
	_ = json.Unmarshal(rawPanel, &panelOut)
	if panelOut.Unbound || panelOut.ArtifactID != artID || panelOut.Seq != 2 || panelOut.WebURL != "https://hub.example.com/projects/proj-1/artifacts/"+artID+"/v/2" || panelOut.FallbackMode != "ui_shell_with_web_fallback" {
		t.Fatalf("unexpected pinned panel output: %+v", panelOut)
	}

	// Delegated OAuth read-only stays preview-only (withholds interactiveEligible).
	oauthReadSess := connectMCPAppClient(t, ctx, tsNil.URL+"/mcp", "oauth_read_only", true)
	readOnlyRes, err := oauthReadSess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "open_app_in_panel",
		Arguments: map[string]any{"artifact_id": artID, "seq": 2},
	})
	if err != nil || readOnlyRes.IsError {
		t.Fatalf("oauth_read_only open_app_in_panel: err=%v res=%+v", err, readOnlyRes)
	}
	if _, hasMeta := readOnlyRes.Meta[mcpAppMetaKey]; hasMeta {
		t.Fatalf("oauth_read_only must withhold interactiveEligible, got %+v", readOnlyRes.Meta)
	}

	// Delegated OAuth messaging-only gets HTTP 403 insufficient_scope on BOTH empty {} and pinned calls.
	for _, args := range []map[string]any{{}, {"artifact_id": artID, "seq": 2}} {
		body, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params":  map[string]any{"name": "open_app_in_panel", "arguments": args},
		})
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, tsNil.URL+"/mcp", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer oauth_msg_only")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST /mcp oauth_msg_only: %v", err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("oauth_msg_only open_app_in_panel(%v) status = %d, want 403", args, resp.StatusCode)
		}
		if !strings.Contains(resp.Header.Get("WWW-Authenticate"), `scope="mcp:artifact:read"`) {
			t.Fatalf("oauth_msg_only missing mcp:artifact:read challenge: %q", resp.Header.Get("WWW-Authenticate"))
		}
	}

	// 2. Non-UI client gets web_link fallback and withholds interactiveEligible even when hostTrusted.
	hostTrusted.Store(true)
	tsTrusted := newSrv(func(context.Context, *mcp.CallToolRequest) bool { return hostTrusted.Load() })
	noUISess := connectMCPAppClient(t, ctx, tsTrusted.URL+"/mcp", "scion_pat_ada", false)
	noUIRes, err := noUISess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "open_app_in_panel",
		Arguments: map[string]any{"artifact_id": artID, "seq": 2},
	})
	if err != nil || noUIRes.IsError {
		t.Fatalf("non-UI open_app_in_panel: err=%v res=%+v", err, noUIRes)
	}
	if _, hasMeta := noUIRes.Meta[mcpAppMetaKey]; hasMeta {
		t.Fatalf("non-UI client must withhold interactiveEligible, got %+v", noUIRes.Meta)
	}
	var noUIOut OpenAppInPanelOutput
	rawNoUI, _ := json.Marshal(noUIRes.StructuredContent)
	_ = json.Unmarshal(rawNoUI, &noUIOut)
	if noUIOut.HostUISupported || noUIOut.FallbackMode != "web_link" {
		t.Fatalf("unexpected non-UI output: %+v", noUIOut)
	}
}

func TestMCPAppsPanel_ShellAdapterLifecycle(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; skipping shell adapter panel lifecycle test")
	}

	script := `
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
  findAll(pred) {
    const out = [];
    function walk(n) {
      if (pred(n)) out.push(n);
      for (const c of n.children) walk(c);
      if (n.shadowRoot) walk(n.shadowRoot);
    }
    walk(this);
    return out;
  }
  find(pred) { return this.findAll(pred)[0] || null; }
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
bodyEl.scrollWidth = 420;
bodyEl.scrollHeight = 240;
bodyEl.getBoundingClientRect = () => ({ width: 420, height: 240 });

const ids = {
  "scion-app-shell": bodyEl,
  "app-title": new FakeNode("h1"),
  "app-status": new FakeNode("p"),
  "web-fallback-link": Object.assign(new FakeNode("a"), { hidden: true }),
  "preview-only-note": new FakeNode("p"),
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
function firePageHide() {
  for (const fn of (winListeners.pagehide || [])) fn({});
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

(async () => {
  // Handshake.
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
      hostContext: { theme: "light" }
    }
  });
  await flush();

  // 1. Empty {} manual launch shows unbound message, hides card & link, makes 0 tool calls.
  sendFromParent({ jsonrpc: "2.0", method: "ui/notifications/tool-input", params: { arguments: {} } });
  sendFromParent({
    jsonrpc: "2.0",
    method: "ui/notifications/tool-result",
    params: {
      structuredContent: { unbound: true, ui_resource_uri: "ui://scion/app-shell", fallback_mode: "panel_unbound" },
      _meta: { "scion/app": { unbound: true } }
    }
  });
  await flush();
  assert.strictEqual(ids["app-status"].textContent, "Ask your agent to open an app in this panel");
  assert.strictEqual(ids["web-fallback-link"].hidden, true);
  assert.strictEqual(ids["interactive-mount"].hidden, true);
  assert.strictEqual(toolCallsOf("app_load").length, 0);

  // 2. Explicit pinned launch A v1 -> app_load -> confirm with skip -> 1 execution.
  const artA = "11111111-1111-4111-8111-111111111111";
  const artB = "22222222-2222-4222-8222-222222222222";
  sendFromParent({ jsonrpc: "2.0", method: "ui/notifications/tool-input", params: { arguments: { artifact_id: artA, seq: 1 } } });
  sendFromParent({
    jsonrpc: "2.0",
    method: "ui/notifications/tool-result",
    params: {
      structuredContent: { artifact_id: artA, seq: 1, title: "App A", web_url: "https://hub.example.com/artifacts/" + artA + "/v/1" },
      _meta: { "scion/app": { interactiveEligible: true } }
    }
  });
  await flush();
  assert.strictEqual(toolCallsOf("app_load").length, 1);
  const load1 = toolCallsOf("app_load")[0];
  const mount1 = load1.params.arguments.mount_id;
  sendFromParent({ jsonrpc: "2.0", id: load1.id, result: { _meta: { "scion/app": loadedMeta(1, "ab1.a1.sig", "sha256:a1") } } });
  await flush();
  assert.strictEqual(ids["app-title"].textContent, "App A");
  assert.strictEqual(ids["interactive-mount"].hidden, false);
  const card1 = ids["interactive-mount"].firstChild;
  assert.ok(card1 && card1.model.canRun === true);

  // Cancel sends 0 app_action; Confirm with skipConfirmation sends 1 app_action.
  card1.dispatchEvent(new FakeCustomEvent("scion-check-run"));
  card1.dispatchEvent(new FakeCustomEvent("scion-check-cancel"));
  await flush();
  assert.strictEqual(toolCallsOf("app_action").length, 0);

  card1.dispatchEvent(new FakeCustomEvent("scion-check-run"));
  card1.dispatchEvent(new FakeCustomEvent("scion-check-confirm", { detail: { skipConfirmation: true } }));
  await flush();
  assert.strictEqual(toolCallsOf("app_action").length, 1);
  const act1 = toolCallsOf("app_action")[0];
  sendFromParent({
    jsonrpc: "2.0",
    id: act1.id,
    result: { _meta: { "scion/app": { id: "req-1", seq: 1, state: "queued", revision: 1, deadline: new Date(Date.now() + 60000).toISOString() } } }
  });
  await flush();
  assert.strictEqual(card1.model.skipConfirmationActive, true);
  assert.strictEqual(toolCallsOf("app_wait").length, 1);
  const wait1 = toolCallsOf("app_wait")[0];

  // 3. Reveal (host-context-changed) is distinct from a new launch: keeps card, binding, skip preference, 0 extra calls.
  sendFromParent({ jsonrpc: "2.0", method: "ui/notifications/host-context-changed", params: { theme: "dark" } });
  await flush();
  assert.strictEqual(docEl.dataset.theme, "dark");
  assert.strictEqual(ids["interactive-mount"].firstChild, card1);
  assert.strictEqual(card1.model.skipConfirmationActive, true);
  assert.strictEqual(toolCallsOf("app_load").length, 1);
  assert.strictEqual(toolCallsOf("app_action").length, 1);

  // 4. New tool-input invalidates prior content IMMEDIATELY before tool-result arrives; late wait1 reply is discarded.
  sendFromParent({ jsonrpc: "2.0", method: "ui/notifications/tool-input", params: { arguments: { artifact_id: artA, seq: 1 } } });
  await flush();
  assert.strictEqual(ids["interactive-mount"].hidden, true);
  assert.strictEqual(ids["interactive-mount"].firstChild, null);
  assert.strictEqual(ids["web-fallback-link"].hidden, true);
  // Deliver late wait1 completion from superseded generation — must be completely ignored.
  sendFromParent({
    jsonrpc: "2.0",
    id: wait1.id,
    result: { _meta: { "scion/app": { id: "req-1", seq: 1, action: "checkOwner", state: "completed", revision: 2, result: { status: "ok" } } } }
  });
  await flush();
  assert.strictEqual(ids["interactive-mount"].firstChild, null);

  // 5. Same-scope rebind (App A v1 again) creates a fresh mount_id and clears skipConfirmationActive (no inherited state, no replay).
  sendFromParent({
    jsonrpc: "2.0",
    method: "ui/notifications/tool-result",
    params: {
      structuredContent: { artifact_id: artA, seq: 1, title: "App A", web_url: "https://hub.example.com/artifacts/" + artA + "/v/1" },
      _meta: { "scion/app": { interactiveEligible: true } }
    }
  });
  await flush();
  assert.strictEqual(toolCallsOf("app_load").length, 2);
  const load2 = toolCallsOf("app_load")[1];
  assert.notStrictEqual(load2.params.arguments.mount_id, mount1, "same-scope rebind must generate fresh mount_id");
  sendFromParent({ jsonrpc: "2.0", id: load2.id, result: { _meta: { "scion/app": loadedMeta(1, "ab1.a1b.sig", "sha256:a1") } } });
  await flush();
  const card2 = ids["interactive-mount"].firstChild;
  assert.ok(card2);
  assert.strictEqual(card2.model.skipConfirmationActive, false, "same-scope rebind must clear skip preference");
  assert.strictEqual(card2.model.selectedResult, null, "same-scope rebind must not inherit prior result");
  assert.strictEqual(toolCallsOf("app_action").length, 1, "rebind must not replay prior action");

  // 6. Mismatched tool-input (A v1) vs tool-result (B v1) refuses to bind and clears prior card.
  sendFromParent({ jsonrpc: "2.0", method: "ui/notifications/tool-input", params: { arguments: { artifact_id: artA, seq: 1 } } });
  sendFromParent({
    jsonrpc: "2.0",
    method: "ui/notifications/tool-result",
    params: {
      structuredContent: { artifact_id: artB, seq: 1, title: "App B", web_url: "https://hub.example.com/artifacts/" + artB + "/v/1" },
      _meta: { "scion/app": { interactiveEligible: true } }
    }
  });
  await flush();
  assert.strictEqual(ids["interactive-mount"].hidden, true);
  assert.strictEqual(ids["web-fallback-link"].hidden, true);
  assert.ok(ids["app-status"].textContent.toLowerCase().includes("did not match"));
  assert.strictEqual(toolCallsOf("app_load").length, 2, "mismatched launch must not call app_load");

  // 7. Result WITHOUT prior tool-input still resets and binds cleanly to App B v2.
  sendFromParent({
    jsonrpc: "2.0",
    method: "ui/notifications/tool-result",
    params: {
      structuredContent: { artifact_id: artB, seq: 2, title: "App B", web_url: "https://hub.example.com/artifacts/" + artB + "/v/2" },
      _meta: { "scion/app": { interactiveEligible: true } }
    }
  });
  await flush();
  assert.strictEqual(toolCallsOf("app_load").length, 3);
  const load3 = toolCallsOf("app_load")[2];
  assert.strictEqual(load3.params.arguments.artifact_id, artB);
  assert.strictEqual(load3.params.arguments.seq, 2);
  sendFromParent({ jsonrpc: "2.0", id: load3.id, result: { _meta: { "scion/app": loadedMeta(2, "ab1.b2.sig", "sha256:b2") } } });
  await flush();
  assert.strictEqual(ids["app-title"].textContent, "App B");
  assert.strictEqual(ids["interactive-mount"].hidden, false);

  // 8. Empty {} launch AFTER a bound app clears card & link, shows unbound message, 0 extra calls.
  sendFromParent({ jsonrpc: "2.0", method: "ui/notifications/tool-input", params: { arguments: {} } });
  sendFromParent({
    jsonrpc: "2.0",
    method: "ui/notifications/tool-result",
    params: {
      structuredContent: { unbound: true, ui_resource_uri: "ui://scion/app-shell", fallback_mode: "panel_unbound" },
      _meta: { "scion/app": { unbound: true } }
    }
  });
  await flush();
  assert.strictEqual(ids["app-title"].textContent, "Scion Apps");
  assert.strictEqual(ids["app-status"].textContent, "Ask your agent to open an app in this panel");
  assert.strictEqual(ids["web-fallback-link"].hidden, true);
  assert.strictEqual(ids["web-fallback-link"].href, "");
  assert.strictEqual(ids["interactive-mount"].hidden, true);
  assert.strictEqual(toolCallsOf("app_load").length, 3);

  // 9. Error result clears any prior bound app and never leaves old detail visible.
  sendFromParent({
    jsonrpc: "2.0",
    method: "ui/notifications/tool-result",
    params: {
      structuredContent: { artifact_id: artB, seq: 2, title: "App B", web_url: "https://hub.example.com/artifacts/" + artB + "/v/2" },
      _meta: { "scion/app": { interactiveEligible: false } }
    }
  });
  await flush();
  assert.strictEqual(ids["web-fallback-link"].hidden, false);
  sendFromParent({
    jsonrpc: "2.0",
    method: "ui/notifications/tool-result",
    params: { isError: true, content: [{ type: "text", text: "artifact not found" }] }
  });
  await flush();
  assert.strictEqual(ids["web-fallback-link"].hidden, true);
  assert.strictEqual(ids["interactive-mount"].hidden, true);
  assert.ok(ids["app-status"].textContent.includes("artifact not found"));

  // 10. pagehide tears down without resubmitting.
  firePageHide();
  await flush();
  assert.strictEqual(toolCallsOf("app_action").length, 1);

  console.log("PANEL_LIFECYCLE_OK");
})().catch((err) => {
  console.error(err);
  process.exit(1);
});
`

	cmd := exec.Command(nodeBin, "-e", script)
	cmd.Stdin = strings.NewReader(embeddedStatusCheckCardKitJS + "\n" + embeddedTypedAppCardKitJS + "\n" + embeddedMCPShellAdapterJS)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("node panel lifecycle test failed: %v\noutput:\n%s", err, string(out))
	}
	if !strings.Contains(string(out), "PANEL_LIFECYCLE_OK") {
		t.Fatalf("missing PANEL_LIFECYCLE_OK marker; output:\n%s", string(out))
	}
}
