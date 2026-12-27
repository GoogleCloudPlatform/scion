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
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestMCPApps_OpenLinkMarkupAndCSP(t *testing.T) {
	if strings.Contains(appShellHTML, `target="_blank"`) {
		t.Fatal("appShellHTML must not use target=\"_blank\" direct popup navigation on #web-fallback-link")
	}
	if strings.Contains(appShellHTML, "window.open(") {
		t.Fatal("appShellHTML must not call window.open()")
	}
	for _, want := range []string{
		`id="web-fallback-link"`,
		`id="web-link-fallback"`,
		`id="web-link-status"`,
		`id="web-link-url"`,
		`user-select:all`,
	} {
		if !strings.Contains(appShellHTML, want) {
			t.Fatalf("appShellHTML missing %q", want)
		}
	}
}

func TestMCPApps_OpenLinkFlow_Node(t *testing.T) {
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
    this.selected = false;
    this.value = "";
    this.id = "";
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
  setAttribute(k, v) { this.attrs[k] = String(v); if (k === "id") this.id = String(v); }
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
    return !ev.defaultPrevented;
  }
  attachShadow() {
    this.shadowRoot = new FakeNode("#SHADOW");
    this.shadowRoot.ownerDocument = this.ownerDocument;
    return this.shadowRoot;
  }
}

function createHarness(opts = {}) {
  const posted = [];
  const winListeners = {};
  const registry = new Map();
  let nextTimerId = 1;
  const timers = new Map();
  let windowOpenCalls = 0;

  const ids = {
    "scion-app-shell": new FakeNode("main"),
    "app-title": new FakeNode("h1"),
    "web-fallback-link": Object.assign(new FakeNode("a"), { hidden: true }),
    "web-link-fallback": Object.assign(new FakeNode("div"), { hidden: true }),
    "web-link-status": new FakeNode("p"),
    "web-link-url": new FakeNode("code"),
    "app-status": new FakeNode("p"),
    "preview-only-note": Object.assign(new FakeNode("p"), { hidden: true }),
    "interactive-mount": Object.assign(new FakeNode("div"), { hidden: true })
  };

  const doc = {
    documentElement: { style: {}, dataset: {} },
    body: { scrollWidth: 600, scrollHeight: 200, getBoundingClientRect: () => ({ width: 600, height: 200 }) },
    getElementById: (id) => ids[id] || null,
    createElement: (tag) => {
      const Ctor = registry.get(String(tag).toLowerCase());
      const el = Ctor ? new Ctor() : new FakeNode(tag);
      el.ownerDocument = doc;
      return el;
    },
    createTextNode: (t) => { const n = new FakeNode("#TEXT"); n.textContent = String(t); return n; }
  };
  for (const k of Object.keys(ids)) ids[k].ownerDocument = doc;

  const parentObj = { postMessage(msg) { posted.push(JSON.parse(JSON.stringify(msg))); } };
  const win = {
    parent: parentObj,
    open() { windowOpenCalls++; throw new Error("window.open must never be called"); },
    addEventListener(type, fn) { (winListeners[type] = winListeners[type] || []).push(fn); },
    removeEventListener(type, fn) {
      const arr = winListeners[type];
      if (!arr) return;
      const idx = arr.indexOf(fn);
      if (idx >= 0) arr.splice(idx, 1);
    }
  };
  const customElements = {
    define(name, ctor) { registry.set(name, ctor); },
    get(name) { return registry.get(name); }
  };
  class CustomEvent {
    constructor(type, init = {}) {
      this.type = type;
      this.detail = init.detail;
      this.bubbles = Boolean(init.bubbles);
    }
  }

  function fakeSetTimeout(fn, delay) {
    const id = nextTimerId++;
    timers.set(id, { fn, delay });
    return id;
  }
  function fakeClearTimeout(id) {
    timers.delete(id);
  }
  function fireAllTimers() {
    const entries = Array.from(timers.entries());
    timers.clear();
    for (const [, entry] of entries) entry.fn();
  }

  const sandbox = {
    window: win,
    document: doc,
    HTMLElement: FakeNode,
    CustomEvent,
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

  function dispatch(data) {
    for (const fn of (winListeners.message || [])) {
      fn({ source: parentObj, data });
    }
  }
  function initHost(hostCapabilities) {
    const send = () => {
      const result = {
        protocolVersion: "2026-01-26",
        hostInfo: { name: "test-host", version: "1.0.0" },
        hostCapabilities: hostCapabilities !== undefined ? hostCapabilities : {},
        hostContext: {}
      };
      dispatch({ jsonrpc: "2.0", id: posted[0].id, result });
    };
    if (posted.length > 0) {
      send();
      return Promise.resolve();
    }
    return flush().then(send).then(flush);
  }
  function openLinkCalls() {
    return posted.filter((m) => m.method === "ui/open-link");
  }
  function clickLink() {
    const ev = {
      type: "click",
      defaultPrevented: false,
      preventDefault() { this.defaultPrevented = true; }
    };
    ids["web-fallback-link"].dispatchEvent(ev);
    return ev;
  }
  function keydownLink(key, extra = {}) {
    const ev = Object.assign({
      type: "keydown",
      key,
      repeat: false,
      defaultPrevented: false,
      preventDefault() { this.defaultPrevented = true; }
    }, extra);
    ids["web-fallback-link"].dispatchEvent(ev);
    return ev;
  }
  const flush = () => new Promise((r) => setImmediate(r));
  return {
    ids, posted, dispatch, initHost, openLinkCalls, clickLink, keydownLink,
    fireAllTimers, timers, flush,
    getWindowOpenCalls: () => windowOpenCalls
  };
}

(async () => {
  const artId = "11111111-1111-4111-8111-111111111111";
  const projId = "22222222-2222-4222-8222-222222222222";
  const validUrl = "https://hub.example.com/projects/" + projId + "/artifacts/" + artId + "/v/2";

  // 1. Supported host: zero requests on mount, exactly one ui/open-link per click,
  // default anchor navigation prevented, no popup attempt, no credential/binding leakage,
  // and URL kept accessible in selectable fallback even on silent host acceptance.
  {
    const h = createHarness();
    await h.initHost({ openLinks: {} });
    await h.flush();

    h.dispatch({
      jsonrpc: "2.0",
      method: "ui/notifications/tool-result",
      params: {
        structuredContent: {
          artifact_id: artId,
          project_id: projId,
          title: "Ops Dashboard",
          seq: 2,
          web_url: validUrl
        },
        _meta: { "scion/app": { interactiveEligible: false } }
      }
    });
    await h.flush();

    assert.strictEqual(h.openLinkCalls().length, 0, "must send zero ui/open-link requests on mount");
    assert.strictEqual(h.ids["web-fallback-link"].hidden, false);
    assert.strictEqual(h.ids["web-link-fallback"].hidden, true);

    const clickEv = h.clickLink();
    assert.strictEqual(clickEv.defaultPrevented, true, "must prevent default anchor navigation");
    assert.strictEqual(h.openLinkCalls().length, 1, "explicit click must send exactly one ui/open-link");
    assert.deepStrictEqual(Object.keys(h.openLinkCalls()[0].params), ["url"]);
    assert.strictEqual(h.openLinkCalls()[0].params.url, validUrl);

    // Clicking again while in-flight must not send a duplicate request.
    h.clickLink();
    assert.strictEqual(h.openLinkCalls().length, 1, "in-flight click must not duplicate ui/open-link");

    // Host accepts silently ({}).
    h.dispatch({ jsonrpc: "2.0", id: h.openLinkCalls()[0].id, result: {} });
    await h.flush();

    assert.strictEqual(h.ids["web-link-fallback"].hidden, false, "URL must remain accessible on silent host acceptance");
    assert.strictEqual(h.ids["web-link-fallback"].dataset.state, "accepted");
    assert.strictEqual(h.ids["web-link-url"].textContent, validUrl);
    assert.strictEqual(h.openLinkCalls().length, 1, "must not auto-retry after acceptance");

    // Keyboard activation (Enter and Space) sends one request each; repeat is ignored.
    const repeatEv = h.keydownLink("Enter", { repeat: true });
    assert.strictEqual(repeatEv.defaultPrevented, false);
    assert.strictEqual(h.openLinkCalls().length, 1, "repeated keydown must be ignored");

    const enterEv = h.keydownLink("Enter");
    assert.strictEqual(enterEv.defaultPrevented, true);
    assert.strictEqual(h.openLinkCalls().length, 2, "Enter activation must send one ui/open-link");
    h.dispatch({ jsonrpc: "2.0", id: h.openLinkCalls()[1].id, result: {} });
    await h.flush();

    const spaceEv = h.keydownLink(" ");
    assert.strictEqual(spaceEv.defaultPrevented, true);
    assert.strictEqual(h.openLinkCalls().length, 3, "Space activation must send one ui/open-link");
    h.dispatch({ jsonrpc: "2.0", id: h.openLinkCalls()[2].id, result: {} });
    await h.flush();

    assert.strictEqual(h.getWindowOpenCalls(), 0);
  }

  // 2. Host denial (isError: true): shows selectable canonical URL fallback, no auto-retry.
  {
    const h = createHarness();
    await h.initHost({ openLinks: {} });
    await h.flush();
    h.dispatch({
      jsonrpc: "2.0",
      method: "ui/notifications/tool-result",
      params: {
        structuredContent: { artifact_id: artId, project_id: projId, title: "Ops", seq: 2, web_url: validUrl }
      }
    });
    await h.flush();

    h.clickLink();
    assert.strictEqual(h.openLinkCalls().length, 1);
    h.dispatch({ jsonrpc: "2.0", id: h.openLinkCalls()[0].id, result: { isError: true } });
    await h.flush();

    assert.strictEqual(h.ids["web-link-fallback"].hidden, false);
    assert.strictEqual(h.ids["web-link-fallback"].dataset.state, "denied");
    assert.strictEqual(h.ids["web-link-url"].textContent, validUrl);
    assert.ok(h.ids["web-link-status"].textContent.toLowerCase().includes("declined"));
    assert.strictEqual(h.openLinkCalls().length, 1, "must not auto-retry after denial");
  }

  // 3. JSON-RPC error rejection: shows selectable canonical URL fallback, no auto-retry.
  {
    const h = createHarness();
    await h.initHost({ openLinks: {} });
    await h.flush();
    h.dispatch({
      jsonrpc: "2.0",
      method: "ui/notifications/tool-result",
      params: {
        structuredContent: { artifact_id: artId, project_id: projId, title: "Ops", seq: 2, web_url: validUrl }
      }
    });
    await h.flush();

    h.clickLink();
    h.dispatch({ jsonrpc: "2.0", id: h.openLinkCalls()[0].id, error: { code: -32000, message: "blocked by policy" } });
    await h.flush();

    assert.strictEqual(h.ids["web-link-fallback"].hidden, false);
    assert.strictEqual(h.ids["web-link-fallback"].dataset.state, "error");
    assert.strictEqual(h.ids["web-link-url"].textContent, validUrl);
    assert.strictEqual(h.openLinkCalls().length, 1, "must not auto-retry after RPC error");

    // -32601 Method not found classifies as unsupported.
    h.clickLink();
    h.dispatch({ jsonrpc: "2.0", id: h.openLinkCalls()[1].id, error: { code: -32601, message: "Method not found" } });
    await h.flush();
    assert.strictEqual(h.ids["web-link-fallback"].dataset.state, "unsupported");
    assert.strictEqual(h.ids["web-link-url"].textContent, validUrl);
  }

  // 4. Unsupported host capability (no openLinks in hostCapabilities): zero ui/open-link sent,
  // immediately shows selectable canonical URL fallback.
  {
    const h = createHarness();
    await h.initHost({});
    await h.flush();
    h.dispatch({
      jsonrpc: "2.0",
      method: "ui/notifications/tool-result",
      params: {
        structuredContent: { artifact_id: artId, project_id: projId, title: "Ops", seq: 2, web_url: validUrl }
      }
    });
    await h.flush();

    const clickEv = h.clickLink();
    assert.strictEqual(clickEv.defaultPrevented, true);
    assert.strictEqual(h.openLinkCalls().length, 0, "must not send ui/open-link when host lacks openLinks capability");
    assert.strictEqual(h.ids["web-link-fallback"].hidden, false);
    assert.strictEqual(h.ids["web-link-fallback"].dataset.state, "unsupported");
    assert.strictEqual(h.ids["web-link-url"].textContent, validUrl);
  }

  // 5. Bounded timeout: shows selectable canonical URL fallback, ignores late response, no auto-retry.
  {
    const h = createHarness();
    await h.initHost({ openLinks: {} });
    await h.flush();
    h.dispatch({
      jsonrpc: "2.0",
      method: "ui/notifications/tool-result",
      params: {
        structuredContent: { artifact_id: artId, project_id: projId, title: "Ops", seq: 2, web_url: validUrl }
      }
    });
    await h.flush();

    h.clickLink();
    assert.strictEqual(h.openLinkCalls().length, 1);
    const reqId = h.openLinkCalls()[0].id;

    // Trigger bounded timeout.
    h.fireAllTimers();
    await h.flush();

    assert.strictEqual(h.ids["web-link-fallback"].hidden, false);
    assert.strictEqual(h.ids["web-link-fallback"].dataset.state, "timeout");
    assert.strictEqual(h.ids["web-link-url"].textContent, validUrl);
    assert.ok(h.ids["web-link-status"].textContent.toLowerCase().includes("timed out"));
    assert.strictEqual(h.openLinkCalls().length, 1, "must not auto-retry on timeout");

    // Late acceptance arriving after timeout must be ignored (state stays timeout).
    h.dispatch({ jsonrpc: "2.0", id: reqId, result: {} });
    await h.flush();
    assert.strictEqual(h.ids["web-link-fallback"].dataset.state, "timeout");
  }

  // 6. Malformed, unsafe, mismatched, signed, and missing URLs are rejected and hidden.
  {
    const h = createHarness();
    await h.initHost({ openLinks: {} });
    await h.flush();

    const badUrls = [
      "",
      "javascript:alert(1)",
      "data:text/html,<h1>x</h1>",
      "ftp://hub.example.com/artifacts/" + artId + "/v/2",
      "https://user:pass@hub.example.com/projects/" + projId + "/artifacts/" + artId + "/v/2",
      "https://hub.example.com:/projects/" + projId + "/artifacts/" + artId + "/v/2",
      "https://hub.example.com/api/v1/artifacts/view/signed-capability-token",
      validUrl + "?token=signed",
      validUrl + "#frag",
      "https://hub.example.com/projects/" + projId + "/artifacts/other-id/v/2",
      "https://hub.example.com/projects/" + projId + "/artifacts/" + artId + "/v/99",
      "https://hub.example.com/projects/other-proj/artifacts/" + artId + "/v/2",
      "https://hub.example.com/projects/" + projId + "/../artifacts/" + artId + "/v/2",
      "https://hub.example.com/projects/" + projId + "/artifacts/" + artId + "/v/2/extra"
    ];

    for (const bad of badUrls) {
      h.dispatch({
        jsonrpc: "2.0",
        method: "ui/notifications/tool-result",
        params: {
          structuredContent: {
            artifact_id: artId,
            project_id: projId,
            title: "Ops",
            seq: 2,
            web_url: bad
          }
        }
      });
      await h.flush();
      assert.strictEqual(h.ids["web-fallback-link"].hidden, true, "bad URL must be hidden: " + bad);
      assert.strictEqual(h.ids["web-fallback-link"].href, "", "bad URL must not populate href: " + bad);
      assert.strictEqual(h.ids["web-link-fallback"].hidden, true);
      h.clickLink();
      assert.strictEqual(h.openLinkCalls().length, 0, "clicking hidden/bad URL must send zero ui/open-link: " + bad);
    }
  }

  // 7. Rebind / panel switch / unbound clears prior destination, fallback UI, and discards late replies.
  {
    const h = createHarness();
    await h.initHost({ openLinks: {} });
    await h.flush();

    const artB = "33333333-3333-4333-8333-333333333333";
    const urlB = "https://hub.example.com/artifacts/" + artB + "/v/1";

    // Open app A, click open-link, leave request in-flight.
    h.dispatch({
      jsonrpc: "2.0",
      method: "ui/notifications/tool-result",
      params: {
        structuredContent: { artifact_id: artId, project_id: projId, title: "App A", seq: 2, web_url: validUrl }
      }
    });
    await h.flush();
    h.clickLink();
    assert.strictEqual(h.openLinkCalls().length, 1);
    const staleReqId = h.openLinkCalls()[0].id;

    // Panel rebind to app B via tool-input + tool-result clears prior state immediately.
    h.dispatch({
      jsonrpc: "2.0",
      method: "ui/notifications/tool-input",
      params: { arguments: { artifact_id: artB, seq: 1 } }
    });
    await h.flush();
    assert.strictEqual(h.ids["web-fallback-link"].hidden, true);
    assert.strictEqual(h.ids["web-link-fallback"].hidden, true);
    assert.strictEqual(h.ids["web-link-url"].textContent, "");

    h.dispatch({
      jsonrpc: "2.0",
      method: "ui/notifications/tool-result",
      params: {
        structuredContent: { artifact_id: artB, title: "App B", seq: 1, web_url: urlB }
      }
    });
    await h.flush();

    // Late error response for app A's open-link must NOT mutate app B's UI.
    h.dispatch({ jsonrpc: "2.0", id: staleReqId, result: { isError: true } });
    await h.flush();
    assert.strictEqual(h.ids["web-link-fallback"].hidden, true, "late response from previous generation must be discarded");
    assert.strictEqual(h.ids["web-link-url"].textContent, "");

    // Clicking on app B sends app B's canonical URL.
    h.clickLink();
    assert.strictEqual(h.openLinkCalls().length, 2);
    assert.strictEqual(h.openLinkCalls()[1].params.url, urlB);
    h.dispatch({ jsonrpc: "2.0", id: h.openLinkCalls()[1].id, result: {} });
    await h.flush();
    assert.strictEqual(h.ids["web-link-url"].textContent, urlB);

    // Unbound panel launch clears destination and fallback UI.
    h.dispatch({
      jsonrpc: "2.0",
      method: "ui/notifications/tool-result",
      params: {
        structuredContent: { unbound: true },
        _meta: { "scion/app": { unbound: true } }
      }
    });
    await h.flush();
    assert.strictEqual(h.ids["web-fallback-link"].hidden, true);
    assert.strictEqual(h.ids["web-fallback-link"].href, "");
    assert.strictEqual(h.ids["web-link-fallback"].hidden, true);
    assert.strictEqual(h.ids["web-link-url"].textContent, "");
  }
})().catch((err) => {
  console.error(err);
  process.exit(1);
});
`

	cmd := exec.Command(nodePath, "-e", harness)
	cmd.Stdin = strings.NewReader(shellScript)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("node open-link harness failed: %v\n%s", err, out.String())
	}
}

func TestMCPApps_OpenLink_InlineAndPanelEndToEnd_Node(t *testing.T) {
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available in PATH")
	}

	ctx := context.Background()
	artID := uuid.NewString()
	projID := uuid.NewString()
	nonProjArtID := uuid.NewString()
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
					"title":      "Release Checklist",
					"scopeKind":  "project",
					"scopeRef":   projID,
					"currentSeq": 3,
				},
			})
		case "/api/v1/artifacts/" + nonProjArtID:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"artifact": map[string]any{
					"id":         nonProjArtID,
					"title":      "Conversation Attachment App",
					"scopeKind":  "conversation",
					"scopeRef":   "conv-ref-123",
					"currentSeq": 2,
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	ts := newAppUnitTestServer(t, &appsEnabled, fakeHub, nil)
	sess := connectMCPAppClient(t, ctx, ts.URL+"/mcp", "scion_pat_ada", true)

	// Fetch the actual ui://scion/app-shell resource and verify CSP is unchanged.
	resRead, err := sess.ReadResource(ctx, &mcp.ReadResourceParams{URI: MCPAppShellResourceURI})
	if err != nil || len(resRead.Contents) != 1 {
		t.Fatalf("ReadResource(%s): err=%v res=%+v", MCPAppShellResourceURI, err, resRead)
	}
	uiMeta, _ := resRead.Contents[0].Meta["ui"].(map[string]any)
	csp, _ := uiMeta["csp"].(map[string]any)
	for _, k := range []string{"connectDomains", "resourceDomains", "frameDomains"} {
		if arr, ok := csp[k].([]any); !ok || len(arr) != 0 {
			t.Fatalf("CSP %s = %#v, want empty slice", k, csp[k])
		}
	}

	inlineRes, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "open_app",
		Arguments: map[string]any{"artifact_id": artID, "seq": 3},
	})
	if err != nil || inlineRes.IsError {
		t.Fatalf("open_app failed: err=%v res=%+v", err, inlineRes)
	}
	panelRes, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "open_app_in_panel",
		Arguments: map[string]any{"artifact_id": artID, "seq": 3},
	})
	if err != nil || panelRes.IsError {
		t.Fatalf("open_app_in_panel failed: err=%v res=%+v", err, panelRes)
	}

	nonProjInlineRes, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "open_app",
		Arguments: map[string]any{"artifact_id": nonProjArtID, "seq": 2},
	})
	if err != nil || nonProjInlineRes.IsError {
		t.Fatalf("open_app (non-project scope) failed: err=%v res=%+v", err, nonProjInlineRes)
	}
	nonProjPanelRes, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "open_app_in_panel",
		Arguments: map[string]any{"artifact_id": nonProjArtID, "seq": 2},
	})
	if err != nil || nonProjPanelRes.IsError {
		t.Fatalf("open_app_in_panel (non-project scope) failed: err=%v res=%+v", err, nonProjPanelRes)
	}

	wantProjWebURL := "https://hub.example.com/projects/" + projID + "/artifacts/" + artID + "/v/3"
	wantNonProjWebURL := "https://hub.example.com/artifacts/" + nonProjArtID + "/v/2"
	inlineSC, _ := json.Marshal(inlineRes.StructuredContent)
	panelSC, _ := json.Marshal(panelRes.StructuredContent)
	nonProjInlineSC, _ := json.Marshal(nonProjInlineRes.StructuredContent)
	nonProjPanelSC, _ := json.Marshal(nonProjPanelRes.StructuredContent)

	for name, rawSC := range map[string][]byte{
		"non-project open_app":          nonProjInlineSC,
		"non-project open_app_in_panel": nonProjPanelSC,
	} {
		var scMap map[string]any
		if err := json.Unmarshal(rawSC, &scMap); err != nil {
			t.Fatalf("unmarshal %s structuredContent: %v", name, err)
		}
		if got, ok := scMap["project_id"]; ok && got != "" {
			t.Fatalf("%s must not populate project_id for non-project scope, got %q", name, got)
		}
	}

	shellHTML := resRead.Contents[0].Text
	startIdx := strings.Index(shellHTML, "<script>")
	endIdx := strings.Index(shellHTML, "</script>")
	if startIdx < 0 || endIdx <= startIdx {
		t.Fatal("served shell HTML missing inline <script> block")
	}
	shellScript := shellHTML[startIdx+len("<script>") : endIdx]

	payloadJSON, _ := json.Marshal(map[string]any{
		"cases": []map[string]any{
			{"label": "inline open_app (project scope)", "wantWebURL": wantProjWebURL, "sc": json.RawMessage(inlineSC)},
			{"label": "panel open_app_in_panel (project scope)", "wantWebURL": wantProjWebURL, "sc": json.RawMessage(panelSC)},
			{"label": "inline open_app (non-project scope)", "wantWebURL": wantNonProjWebURL, "sc": json.RawMessage(nonProjInlineSC)},
			{"label": "panel open_app_in_panel (non-project scope)", "wantWebURL": wantNonProjWebURL, "sc": json.RawMessage(nonProjPanelSC)},
		},
	})

	harness := `
const vm = require("vm");
const assert = require("assert");
const fs = require("fs");
const crypto = require("crypto");

const shellScript = fs.readFileSync(0, "utf8");
const input = JSON.parse(process.argv[1]);

class FakeNode {
  constructor(tag) {
    this.tagName = tag ? tag.toUpperCase() : "#TEXT";
    this.children = [];
    this.attrs = {};
    this.listeners = {};
    this.textContent = "";
    this.hidden = false;
    this.href = "";
    this.dataset = {};
    this.style = {};
  }
  get firstChild() { return this.children[0] || null; }
  appendChild(ch) { this.children.push(ch); return ch; }
  removeChild(ch) { const i = this.children.indexOf(ch); if (i >= 0) this.children.splice(i, 1); return ch; }
  setAttribute(k, v) { this.attrs[k] = String(v); }
  removeAttribute(k) { delete this.attrs[k]; if (k === "href") this.href = ""; }
  addEventListener(type, fn) { (this.listeners[type] = this.listeners[type] || []).push(fn); }
  dispatchEvent(ev) { for (const fn of (this.listeners[ev.type] || [])) fn(ev); return !ev.defaultPrevented; }
}

async function exerciseSurface(label, sc, wantWebURL) {
  const posted = [];
  const winListeners = {};
  const ids = {
    "scion-app-shell": new FakeNode("main"),
    "app-title": new FakeNode("h1"),
    "web-fallback-link": Object.assign(new FakeNode("a"), { hidden: true }),
    "web-link-fallback": Object.assign(new FakeNode("div"), { hidden: true }),
    "web-link-status": new FakeNode("p"),
    "web-link-url": new FakeNode("code"),
    "app-status": new FakeNode("p"),
    "preview-only-note": Object.assign(new FakeNode("p"), { hidden: true }),
    "interactive-mount": Object.assign(new FakeNode("div"), { hidden: true })
  };
  const doc = {
    documentElement: { style: {}, dataset: {} },
    body: { scrollWidth: 420, scrollHeight: 180, getBoundingClientRect: () => ({ width: 420, height: 180 }) },
    getElementById: (id) => ids[id] || null,
    createElement: (tag) => new FakeNode(tag),
    createTextNode: (t) => Object.assign(new FakeNode("#TEXT"), { textContent: String(t) })
  };
  const parentObj = { postMessage(msg) { posted.push(JSON.parse(JSON.stringify(msg))); } };
  const win = {
    parent: parentObj,
    addEventListener(type, fn) { (winListeners[type] = winListeners[type] || []).push(fn); },
    removeEventListener(type, fn) {
      const arr = winListeners[type];
      if (!arr) return;
      const idx = arr.indexOf(fn);
      if (idx >= 0) arr.splice(idx, 1);
    }
  };
  const sandbox = {
    window: win,
    document: doc,
    HTMLElement: FakeNode,
    CustomEvent: class CustomEvent { constructor(t, i = {}) { this.type = t; this.detail = i.detail; } },
    customElements: { define() {}, get() {} },
    console: { debug() {}, log() {}, warn() {}, error() {} },
    URL,
    crypto: { randomUUID: () => crypto.randomUUID() },
    setTimeout, clearTimeout,
    Map, Promise, Date, Math, Number, String, Boolean, Array, Object, JSON, RegExp, isFinite
  };
  sandbox.globalThis = sandbox;
  vm.runInNewContext(shellScript, sandbox);

  const dispatch = (data) => { for (const fn of (winListeners.message || [])) fn({ source: parentObj, data }); };
  const flush = () => new Promise((r) => setImmediate(r));

  await flush();
  dispatch({
    jsonrpc: "2.0",
    id: posted[0].id,
    result: {
      protocolVersion: "2026-01-26",
      hostInfo: { name: "test-host", version: "1.0.0" },
      hostCapabilities: { openLinks: {} },
      hostContext: {}
    }
  });
  await flush();

  dispatch({ jsonrpc: "2.0", method: "ui/notifications/tool-result", params: { structuredContent: sc } });
  await flush();

  assert.strictEqual(ids["web-fallback-link"].hidden, false, label + ": link should be visible");
  assert.strictEqual(ids["web-fallback-link"].href, wantWebURL, label + ": href should match canonical URL");

  const ev = { type: "click", defaultPrevented: false, preventDefault() { this.defaultPrevented = true; } };
  ids["web-fallback-link"].dispatchEvent(ev);
  assert.strictEqual(ev.defaultPrevented, true, label + ": default anchor navigation must be prevented");

  const openCalls = posted.filter((m) => m.method === "ui/open-link");
  assert.strictEqual(openCalls.length, 1, label + ": expected 1 ui/open-link call");
  assert.deepStrictEqual(openCalls[0].params, { url: wantWebURL }, label + ": ui/open-link params");

  dispatch({ jsonrpc: "2.0", id: openCalls[0].id, result: { isError: true } });
  await flush();
  assert.strictEqual(ids["web-link-fallback"].hidden, false, label + ": fallback URL must be shown on denial");
  assert.strictEqual(ids["web-link-url"].textContent, wantWebURL, label + ": selectable fallback URL");
}

(async () => {
  for (const tc of input.cases) {
    await exerciseSurface(tc.label, tc.sc, tc.wantWebURL);
  }
})().catch((err) => {
  console.error(err);
  process.exit(1);
});
`

	cmd := exec.Command(nodePath, "-e", harness, string(payloadJSON))
	cmd.Stdin = strings.NewReader(shellScript)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("node inline+panel open-link test failed: %v\n%s", err, out.String())
	}
}
