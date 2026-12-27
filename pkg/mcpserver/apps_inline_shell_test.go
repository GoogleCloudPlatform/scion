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
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestMCPApps_SharedKitByteIdenticalAndVersioned(t *testing.T) {
	webKitPath := filepath.Join("..", "..", "web", "src", "components", "artifact-app", "kit", "scion-status-check-card.js")
	webBytes, err := os.ReadFile(webKitPath)
	if err != nil {
		t.Fatalf("read web kit %s: %v", webKitPath, err)
	}
	if len(embeddedStatusCheckCardKitJS) == 0 {
		t.Fatal("embeddedStatusCheckCardKitJS is empty")
	}
	if !bytes.Equal([]byte(embeddedStatusCheckCardKitJS), webBytes) {
		t.Fatalf("pkg/mcpserver/appkit/scion-status-check-card.js drifted from %s; keep them byte-identical", webKitPath)
	}
	if !strings.Contains(embeddedStatusCheckCardKitJS, "KIT_VERSION = '1.0.0'") {
		t.Fatal("shared kit missing KIT_VERSION = '1.0.0'")
	}
	if !strings.Contains(appShellHTML, embeddedStatusCheckCardKitJS) {
		t.Fatal("appShellHTML does not embed shared scion-status-check-card.js kit")
	}
	if !strings.Contains(appShellHTML, embeddedMCPShellAdapterJS) {
		t.Fatal("appShellHTML does not embed mcp-shell-adapter.js")
	}
}

func TestMCPApps_HostTrustGateAndFlagOffPreviewContinuity(t *testing.T) {
	ctx := context.Background()
	artID := uuid.NewString()
	var appsEnabled atomic.Bool
	var hostTrusted atomic.Bool
	var viewerEligible atomic.Bool
	var hubAppCalls atomic.Int32

	fakeHub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/auth/me":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "user-ada", "email": "ada@example.com"})
		case "/api/v1/artifacts/" + artID:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"artifact": map[string]any{
					"id":         artID,
					"title":      "Status Card",
					"scopeKind":  "project",
					"scopeRef":   "proj-1",
					"currentSeq": 1,
				},
			})
		case "/api/v1/artifacts/" + artID + "/app/requests":
			hubAppCalls.Add(1)
			if !viewerEligible.Load() {
				w.WriteHeader(http.StatusForbidden)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "forbidden", "message": "not eligible"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"requests": []any{}})
		default:
			if strings.Contains(r.URL.Path, "/app/") {
				hubAppCalls.Add(1)
			}
			w.WriteHeader(http.StatusNotFound)
		}
	})

	backend := NewBackend(BackendOptions{
		HubBaseURL: "http://in-process",
		Transport:  &InProcessTransport{Handler: fakeHub},
		ExperimentChecker: func(_ context.Context, _ Credential, name string) (bool, error) {
			switch name {
			case experiments.MCPServer:
				return true, nil
			case experiments.ArtifactsApps:
				return appsEnabled.Load(), nil
			default:
				return false, nil
			}
		},
		DisableTransportAuth: true,
	})
	srv, err := New(Options{
		PublicURL:  "https://hub.example.com/mcp",
		WebBaseURL: "https://hub.example.com",
		Backend:    backend,
		VerifyInteractiveHost: func(_ context.Context, _ *mcp.CallToolRequest) bool {
			return hostTrusted.Load()
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	// 1. Flag OFF: open_app and interactive tools are unavailable.
	appsEnabled.Store(false)
	hostTrusted.Store(true)
	sessOff := connectMCPAppClient(t, ctx, ts.URL+"/mcp", "scion_pat_ada", true)
	if res, err := sessOff.CallTool(ctx, &mcp.CallToolParams{
		Name:      "open_app",
		Arguments: map[string]any{"artifact_id": artID},
	}); err == nil && !res.IsError {
		t.Fatal("open_app succeeded with hub.artifacts_apps=false, want error")
	}

	// 2. Flag ON + unverified host: open_app stays preview-only (no interactiveEligible),
	// and all 4 interactive helper tools refuse before touching the Hub.
	appsEnabled.Store(true)
	hostTrusted.Store(false)
	sessUntrusted := connectMCPAppClient(t, ctx, ts.URL+"/mcp", "scion_pat_ada", true)
	openRes, err := sessUntrusted.CallTool(ctx, &mcp.CallToolParams{
		Name:      "open_app",
		Arguments: map[string]any{"artifact_id": artID},
	})
	if err != nil || openRes.IsError {
		t.Fatalf("open_app(untrusted): err=%v res=%+v", err, openRes)
	}
	if openRes.Meta != nil {
		if raw, ok := openRes.Meta[mcpAppMetaKey]; ok {
			t.Fatalf("untrusted host open_app must not emit _meta[%q], got %+v", mcpAppMetaKey, raw)
		}
	}

	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"app_load", map[string]any{"artifact_id": artID, "seq": 1, "mount_id": uuid.NewString()}},
		{"app_action", map[string]any{"artifact_id": artID, "binding": "ab1.x.y", "mount_id": uuid.NewString(), "operation_id": uuid.NewString(), "action": "checkOwner", "input": map[string]any{}}},
		{"app_recent_checks", map[string]any{"artifact_id": artID, "seq": 1}},
		{"app_wait", map[string]any{"artifact_id": artID, "request_id": uuid.NewString(), "after": 0}},
	} {
		res, err := sessUntrusted.CallTool(ctx, &mcp.CallToolParams{Name: tc.name, Arguments: tc.args})
		if err != nil {
			t.Fatalf("%s(untrusted) transport err: %v", tc.name, err)
		}
		if !res.IsError {
			t.Fatalf("%s(untrusted) succeeded, want IsError=true", tc.name)
		}
	}
	if hubAppCalls.Load() != 0 {
		t.Fatalf("untrusted host reached Hub /app/* %d times, want 0", hubAppCalls.Load())
	}

	// 3. Flag ON + verified host + UI capability, but ineligible viewer:
	// open_app stays preview-only and withholds interactiveEligible.
	hostTrusted.Store(true)
	viewerEligible.Store(false)
	sessTrusted := connectMCPAppClient(t, ctx, ts.URL+"/mcp", "scion_pat_ada", true)
	openIneligible, err := sessTrusted.CallTool(ctx, &mcp.CallToolParams{
		Name:      "open_app",
		Arguments: map[string]any{"artifact_id": artID},
	})
	if err != nil || openIneligible.IsError {
		t.Fatalf("open_app(ineligible viewer): err=%v res=%+v", err, openIneligible)
	}
	if openIneligible.Meta != nil {
		if raw, ok := openIneligible.Meta[mcpAppMetaKey]; ok {
			t.Fatalf("ineligible viewer open_app must not emit _meta[%q], got %+v", mcpAppMetaKey, raw)
		}
	}

	// 4. Flag ON + verified host + eligible viewer + UI capability:
	// open_app emits private interactiveEligible=true.
	viewerEligible.Store(true)
	openTrusted, err := sessTrusted.CallTool(ctx, &mcp.CallToolParams{
		Name:      "open_app",
		Arguments: map[string]any{"artifact_id": artID},
	})
	if err != nil || openTrusted.IsError {
		t.Fatalf("open_app(trusted): err=%v res=%+v", err, openTrusted)
	}
	metaRaw, ok := openTrusted.Meta[mcpAppMetaKey]
	if !ok {
		t.Fatalf("trusted host open_app missing _meta[%q]", mcpAppMetaKey)
	}
	metaBytes, _ := json.Marshal(metaRaw)
	var metaMap map[string]any
	_ = json.Unmarshal(metaBytes, &metaMap)
	if metaMap["interactiveEligible"] != true {
		t.Fatalf("trusted host _meta[%q] = %s, want interactiveEligible=true", mcpAppMetaKey, string(metaBytes))
	}
	// Never leak interactiveEligible into model-visible Content or StructuredContent.
	scBytes, _ := json.Marshal(openTrusted.StructuredContent)
	if strings.Contains(string(scBytes), "interactiveEligible") {
		t.Fatalf("interactiveEligible leaked into StructuredContent: %s", string(scBytes))
	}

	// 5. Verified host WITHOUT UI capability: stays preview-only (no interactiveEligible).
	sessNoUI := connectMCPAppClient(t, ctx, ts.URL+"/mcp", "scion_pat_ada", false)
	openNoUI, err := sessNoUI.CallTool(ctx, &mcp.CallToolParams{
		Name:      "open_app",
		Arguments: map[string]any{"artifact_id": artID},
	})
	if err != nil || openNoUI.IsError {
		t.Fatalf("open_app(no-ui): err=%v res=%+v", err, openNoUI)
	}
	if openNoUI.Meta != nil {
		if raw, ok := openNoUI.Meta[mcpAppMetaKey]; ok {
			t.Fatalf("no-ui open_app must not emit _meta[%q], got %+v", mcpAppMetaKey, raw)
		}
	}

	// 6. Default nil VerifyInteractiveHost fails closed: open_app stays preview-only
	// and all 4 direct interactive helper tools are refused with 0 Hub /app/* calls.
	hubAppCalls.Store(0)
	srvNilVerifier, err := New(Options{
		PublicURL:  "https://hub.example.com/mcp",
		WebBaseURL: "https://hub.example.com",
		Backend:    backend,
	})
	if err != nil {
		t.Fatalf("New(nil verifier): %v", err)
	}
	tsNil := httptest.NewServer(srvNilVerifier.Handler())
	t.Cleanup(tsNil.Close)
	sessNil := connectMCPAppClient(t, ctx, tsNil.URL+"/mcp", "scion_pat_ada", true)
	openNil, err := sessNil.CallTool(ctx, &mcp.CallToolParams{
		Name:      "open_app",
		Arguments: map[string]any{"artifact_id": artID},
	})
	if err != nil || openNil.IsError {
		t.Fatalf("open_app(nil verifier): err=%v res=%+v", err, openNil)
	}
	if openNil.Meta != nil {
		if raw, ok := openNil.Meta[mcpAppMetaKey]; ok {
			t.Fatalf("nil verifier open_app must not emit _meta[%q], got %+v", mcpAppMetaKey, raw)
		}
	}
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"app_load", map[string]any{"artifact_id": artID, "seq": 1, "mount_id": uuid.NewString()}},
		{"app_action", map[string]any{"artifact_id": artID, "binding": "ab1.x.y", "mount_id": uuid.NewString(), "operation_id": uuid.NewString(), "action": "checkOwner", "input": map[string]any{}}},
		{"app_recent_checks", map[string]any{"artifact_id": artID, "seq": 1}},
		{"app_wait", map[string]any{"artifact_id": artID, "request_id": uuid.NewString(), "after": 0}},
	} {
		res, err := sessNil.CallTool(ctx, &mcp.CallToolParams{Name: tc.name, Arguments: tc.args})
		if err != nil {
			t.Fatalf("%s(nil verifier) transport err: %v", tc.name, err)
		}
		if !res.IsError {
			t.Fatalf("%s(nil verifier) succeeded, want IsError=true", tc.name)
		}
	}
	if hubAppCalls.Load() != 0 {
		t.Fatalf("nil verifier reached Hub /app/* %d times, want 0", hubAppCalls.Load())
	}
}

func TestMCPApps_InlineShellLifecycle_Node(t *testing.T) {
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available in PATH")
	}

	startTag := "<script>"
	endTag := "</script>"
	startIdx := strings.Index(appShellHTML, startTag)
	endIdx := strings.Index(appShellHTML, endTag)
	if startIdx < 0 || endIdx <= startIdx {
		t.Fatal("appShellHTML missing inline <script> block")
	}
	shellScript := appShellHTML[startIdx+len(startTag) : endIdx]

	harness := `
const vm = require("vm");
const assert = require("assert");
const fs = require("fs");
const crypto = require("crypto");

const shellScript = fs.readFileSync(0, "utf8");

// Minimal DOM + ShadowRoot + CustomElement shim for testing the real kit + adapter in Node.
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
const parentObj = {
  postMessage(msg) { posted.push(msg); }
};
const winObj = {
  parent: parentObj,
  addEventListener(type, fn) {
    winListeners[type] = winListeners[type] || [];
    winListeners[type].push(fn);
  },
  removeEventListener(type, fn) {
    const arr = winListeners[type];
    if (!arr) return;
    const idx = arr.indexOf(fn);
    if (idx >= 0) arr.splice(idx, 1);
  }
};

const bodyEl = new FakeNode("body");
bodyEl.scrollWidth = 600;
bodyEl.scrollHeight = 200;
bodyEl.getBoundingClientRect = () => ({ width: 600, height: 200 });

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
  createTextNode(text) {
    const n = new FakeNode("#TEXT");
    n.textContent = String(text);
    n.ownerDocument = docObj;
    return n;
  }
};
for (const el of Object.values(ids)) el.ownerDocument = docObj;

const sandbox = {
  window: winObj,
  document: docObj,
  HTMLElement: FakeNode,
  CustomEvent: FakeCustomEvent,
  customElements,
  console: { debug() {}, log() {}, warn() {}, error() {} },
  URL,
  crypto,
  setTimeout,
  clearTimeout
};

vm.runInNewContext(shellScript, sandbox);

function dispatchMsg(data) {
  for (const fn of (winListeners.message || [])) fn({ source: parentObj, data });
}
function flush() { return new Promise((r) => setImmediate(r)); }

(async () => {
  // Handshake
  await flush();
  assert.strictEqual(posted[0].method, "ui/initialize");
  // Non-plain-object JSON-RPC envelopes (arrays, null, primitives) must be ignored.
  dispatchMsg(null);
  dispatchMsg("not-an-object");
  dispatchMsg(42);
  dispatchMsg([{ jsonrpc: "2.0", id: posted[0].id, result: { protocolVersion: "2026-01-26" } }]);
  await flush();
  assert.strictEqual(posted.length, 1, "malformed envelopes must be ignored");

  dispatchMsg({
    jsonrpc: "2.0",
    id: posted[0].id,
    result: {
      protocolVersion: "2026-01-26",
      hostInfo: { name: "test-host", version: "1.0.0" },
      hostCapabilities: {},
      hostContext: {}
    }
  });
  await flush();

  // 1. Without interactiveEligible=true: stays preview-only, zero tools/call sent.
  const beforePreview = posted.length;
  dispatchMsg({
    jsonrpc: "2.0",
    method: "ui/notifications/tool-result",
    params: {
      structuredContent: {
        artifact_id: "art-1",
        title: "Status App",
        seq: 1,
        web_url: "https://hub.example.com/projects/p1/artifacts/art-1/v/1"
      }
    }
  });
  await flush();
  const toolCallsAfterPreview = posted.slice(beforePreview).filter((m) => m.method === "tools/call");
  assert.strictEqual(toolCallsAfterPreview.length, 0, "preview-only must not call tools/call");
  assert.strictEqual(ids["interactive-mount"].hidden, true);
  assert.strictEqual(ids["preview-only-note"].hidden, false);

  // 2. With interactiveEligible=true: calls app_load and mounts <scion-status-check-card> v1.0.0.
  dispatchMsg({
    jsonrpc: "2.0",
    method: "ui/notifications/tool-result",
    params: {
      structuredContent: {
        artifact_id: "art-1",
        title: "Status App",
        seq: 1,
        web_url: "https://hub.example.com/projects/p1/artifacts/art-1/v/1"
      },
      _meta: { "scion/app": { interactiveEligible: true } }
    }
  });
  await flush();
  const loadCall = posted.find((m) => m.method === "tools/call" && m.params.name === "app_load");
  assert.ok(loadCall, "expected app_load tools/call");
  assert.strictEqual(loadCall.params.arguments.artifact_id, "art-1");
  assert.strictEqual(loadCall.params.arguments.seq, 1);

  dispatchMsg({
    jsonrpc: "2.0",
    id: loadCall.id,
    result: {
      _meta: {
        "scion/app": {
          seq: 1,
          enabled: true,
          ownerDisplayName: "Status Owner",
          ownerAvailability: "available",
          digest: "sha256:abc",
          binding: "ab1.payload.sig",
          expiresAt: new Date(Date.now() + 300000).toISOString(),
          actions: [
            {
              name: "checkOwner",
              label: "Check owner status",
              mode: "request",
              input: {},
              output: { status: { kind: "string" } }
            }
          ]
        }
      }
    }
  });
  await flush();
  assert.strictEqual(ids["interactive-mount"].hidden, false, "interactive mount should be visible");
  assert.strictEqual(ids["preview-only-note"].hidden, true, "preview-only note should be hidden");

  const card = ids["interactive-mount"].children[0];
  assert.ok(card, "expected mounted scion-status-check-card");
  assert.strictEqual(card.kitVersion, "1.0.0");

  // 3. Cancel with skip checkbox checked sends ZERO app_action calls and discards draft.
  const runBtn1 = card.find((n) => n.getAttribute("data-kit-action") === "run");
  runBtn1.dispatchEvent({ type: "click" });
  const skipCb1 = card.find((n) => n.getAttribute("data-kit-skip-checkbox") === "true");
  assert.strictEqual(skipCb1.checked, false, "skip checkbox must start unchecked");
  skipCb1.checked = true;
  skipCb1.dispatchEvent({ type: "change" });
  const cancelBtn = card.find((n) => n.getAttribute("data-kit-action") === "cancel");
  cancelBtn.dispatchEvent({ type: "click" });
  await flush();
  assert.strictEqual(
    posted.filter((m) => m.method === "tools/call" && m.params.name === "app_action").length,
    0,
    "Cancel must send zero app_action calls"
  );

  // Reopen review: checkbox must be unchecked again (draft discarded).
  card.find((n) => n.getAttribute("data-kit-action") === "run").dispatchEvent({ type: "click" });
  const skipCb2 = card.find((n) => n.getAttribute("data-kit-skip-checkbox") === "true");
  assert.strictEqual(skipCb2.checked, false, "Cancel must discard draft skip choice");

  // 4. Confirm with skip checked -> 1 app_action -> activates skip only after accepted.
  skipCb2.checked = true;
  skipCb2.dispatchEvent({ type: "change" });
  card.find((n) => n.getAttribute("data-kit-action") === "confirm").dispatchEvent({ type: "click" });
  await flush();
  const actionCalls1 = posted.filter((m) => m.method === "tools/call" && m.params.name === "app_action");
  assert.strictEqual(actionCalls1.length, 1);
  assert.strictEqual(actionCalls1[0].params.arguments.action, "checkOwner");
  assert.strictEqual(JSON.stringify(actionCalls1[0].params.arguments.input), "{}");
  assert.strictEqual(card.find((n) => n.getAttribute("data-kit-skip-indicator") === "true"), null, "skip must not activate before acceptance");

  // Accept first action.
  dispatchMsg({
    jsonrpc: "2.0",
    id: actionCalls1[0].id,
    result: {
      _meta: {
        "scion/app": {
          id: "req-1",
          seq: 1,
          state: "queued",
          revision: 1,
          deadline: new Date(Date.now() + 60000).toISOString()
        }
      }
    }
  });
  await flush();
  assert.ok(card.find((n) => n.getAttribute("data-kit-skip-indicator") === "true"), "Confirmation off indicator must appear after accepted submit");

  // 5. Deliberate Run while skip active submits directly without review, then Restore confirmation resets it.
  card.find((n) => n.getAttribute("data-kit-action") === "run").dispatchEvent({ type: "click" });
  await flush();
  const actionCalls2 = posted.filter((m) => m.method === "tools/call" && m.params.name === "app_action");
  assert.strictEqual(actionCalls2.length, 2, "Run with skip active must submit once directly");
  dispatchMsg({
    jsonrpc: "2.0",
    id: actionCalls2[1].id,
    result: {
      _meta: {
        "scion/app": {
          id: "req-2",
          seq: 1,
          state: "queued",
          revision: 1,
          deadline: new Date(Date.now() + 60000).toISOString()
        }
      }
    }
  });
  await flush();

  // Restore confirmation -> next Run opens review again.
  card.find((n) => n.getAttribute("data-kit-action") === "restore-review").dispatchEvent({ type: "click" });
  assert.strictEqual(card.find((n) => n.getAttribute("data-kit-skip-indicator") === "true"), null);
  card.find((n) => n.getAttribute("data-kit-action") === "run").dispatchEvent({ type: "click" });
  assert.ok(card.find((n) => n.getAttribute("data-kit-review") === "true"), "review must reopen after Restore confirmation");
  card.find((n) => n.getAttribute("data-kit-action") === "cancel").dispatchEvent({ type: "click" });

  // 6. Refresh calls app_recent_checks once, filters action==="checkOwner", never auto-selects newest.
  card.find((n) => n.getAttribute("data-kit-action") === "refresh").dispatchEvent({ type: "click" });
  await flush();
  const recentCalls = posted.filter((m) => m.method === "tools/call" && m.params.name === "app_recent_checks");
  assert.strictEqual(recentCalls.length, 1);
  dispatchMsg({
    jsonrpc: "2.0",
    id: recentCalls[0].id,
    result: {
      _meta: {
        "scion/app": {
          requests: [
            { id: "req-other", seq: 1, action: "otherAction", state: "completed", revision: 2, createdAt: "2026-12-25T20:03:00Z" },
            { id: "req-2", seq: 1, action: "checkOwner", state: "completed", revision: 2, createdAt: "2026-12-25T20:02:00Z" },
            { id: "req-1", seq: 1, action: "checkOwner", state: "completed", revision: 2, createdAt: "2026-12-25T20:01:00Z" }
          ]
        }
      }
    }
  });
  await flush();
  const inspectBtns = card.findAll((n) => n.getAttribute("data-kit-action") === "inspect");
  assert.strictEqual(inspectBtns.length, 2, "must filter out non-matching action");

  // 7. Inspect older (row-1 -> req-1), then inspect newer (row-0 -> req-2); late reply for req-1 must be ignored!
  inspectBtns[1].dispatchEvent({ type: "click" });
  await flush();
  const waitForOld = posted.filter((m) => m.method === "tools/call" && m.params.name === "app_wait" && m.params.arguments.request_id === "req-1" && m.params.arguments.after === 0).pop();
  assert.ok(waitForOld, "expected app_wait(after=0) for older req-1");

  inspectBtns[0].dispatchEvent({ type: "click" });
  await flush();
  const waitForNew = posted.filter((m) => m.method === "tools/call" && m.params.name === "app_wait" && m.params.arguments.request_id === "req-2" && m.params.arguments.after === 0).pop();
  assert.ok(waitForNew, "expected app_wait(after=0) for newer req-2");

  // Deliver newer reply first, then stale older reply.
  dispatchMsg({
    jsonrpc: "2.0",
    id: waitForNew.id,
    result: {
      _meta: {
        "scion/app": {
          id: "req-2",
          seq: 1,
          action: "checkOwner",
          state: "completed",
          revision: 2,
          result: { status: "newer-ok" }
        }
      }
    }
  });
  dispatchMsg({
    jsonrpc: "2.0",
    id: waitForOld.id,
    result: {
      _meta: {
        "scion/app": {
          id: "req-1",
          seq: 1,
          action: "checkOwner",
          state: "completed",
          revision: 2,
          result: { status: "older-stale" }
        }
      }
    }
  });
  await flush();
  const fieldVals = card.findAll((n) => n.className === "field-val").map((n) => n.textContent);
  assert.deepStrictEqual(fieldVals, ["newer-ok"], "stale late reply must not overwrite newer selection");

  // 8. Access loss on Refresh clears rows, detail, binding, and preference.
  card.find((n) => n.getAttribute("data-kit-action") === "refresh").dispatchEvent({ type: "click" });
  await flush();
  const recentCall2 = posted.filter((m) => m.method === "tools/call" && m.params.name === "app_recent_checks").pop();
  dispatchMsg({
    jsonrpc: "2.0",
    id: recentCall2.id,
    result: {
      isError: true,
      content: [{ type: "text", text: "Hub returned 403 Forbidden: authority revoked" }]
    }
  });
  await flush();
  assert.ok(card.find((n) => n.getAttribute("data-kit-denied") === "true"), "must show access denied notice");
  assert.strictEqual(card.findAll((n) => n.getAttribute("data-kit-action") === "inspect").length, 0, "must clear rows on access loss");
  assert.strictEqual(card.find((n) => n.getAttribute("data-kit-detail") === "true"), null, "must clear detail on access loss");
  process.exit(0);
})().catch((err) => {
  console.error(err);
  process.exit(1);
});
`
	cmd := exec.Command(nodePath, "-e", harness)
	cmd.Stdin = strings.NewReader(shellScript)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("node inline shell lifecycle test failed: %v\noutput:\n%s", err, string(out))
	}
}
