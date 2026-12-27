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
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestMCPAppsSDK_BundleIntegrityNoticesAndNoClosingScript(t *testing.T) {
	if len(embeddedMCPShellAdapterJS) == 0 {
		t.Fatal("embeddedMCPShellAdapterJS is empty")
	}

	// Closing </script sequences must be escaped so the bundle is safe in an inline <script> tag.
	if strings.Contains(strings.ToLower(embeddedMCPShellAdapterJS), "</script") {
		t.Fatal("embeddedMCPShellAdapterJS contains an unescaped </script sequence")
	}

	// Must remain completely offline with no remote CDN/script references.
	for _, forbidden := range []string{
		"esm.sh",
		"unpkg.com",
		"jsdelivr.net",
		"cdnjs.cloudflare.com",
		"<script src=",
	} {
		if strings.Contains(strings.ToLower(appShellHTML), forbidden) {
			t.Fatalf("appShellHTML contains forbidden remote/external asset token %q", forbidden)
		}
	}

	// Bundle banner must attribute the pinned official MCP Apps SDK and readable source.
	for _, want := range []string{
		"pkg/mcpserver/appkit/shell-build/src/mcp-shell-adapter.js",
		"@modelcontextprotocol/ext-apps@2.2.0",
		"pkg/mcpserver/appkit/THIRD_PARTY_NOTICES.txt",
	} {
		if !strings.Contains(embeddedMCPShellAdapterJS, want) {
			t.Fatalf("embeddedMCPShellAdapterJS banner missing %q", want)
		}
	}

	// Readable source, lockfile, and third-party notices must be present alongside the embed.
	for _, rel := range []string{
		filepath.Join("appkit", "THIRD_PARTY_NOTICES.txt"),
		filepath.Join("appkit", "shell-build", "package.json"),
		filepath.Join("appkit", "shell-build", "package-lock.json"),
		filepath.Join("appkit", "shell-build", "build.mjs"),
		filepath.Join("appkit", "shell-build", "src", "mcp-shell-adapter.js"),
	} {
		info, err := os.Stat(rel)
		if err != nil {
			t.Fatalf("missing required SDK packaging file %s: %v", rel, err)
		}
		if info.Size() == 0 {
			t.Fatalf("required SDK packaging file %s is empty", rel)
		}
	}

	t.Logf("appShellHTML bytes=%d embeddedMCPShellAdapterJS bytes=%d", len(appShellHTML), len(embeddedMCPShellAdapterJS))
}

func TestMCPAppsSDK_SingleListenerSingleResizeObserverAndTeardown_Node(t *testing.T) {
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
  addEventListener(type, fn) { (this.listeners[type] = this.listeners[type] || []).push(fn); }
  dispatchEvent(ev) {
    for (const fn of (this.listeners[ev.type] || [])) fn(ev);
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
const parentObj = { postMessage(msg) { posted.push(JSON.parse(JSON.stringify(msg))); } };
const winObj = {
  parent: parentObj,
  addEventListener(type, fn) { (winListeners[type] = winListeners[type] || []).push(fn); },
  removeEventListener(type, fn) {
    const arr = winListeners[type];
    if (!arr) return;
    const idx = arr.indexOf(fn);
    if (idx >= 0) arr.splice(idx, 1);
  }
};

let roInstances = 0;
const roCallbacks = [];
class FakeResizeObserver {
  constructor(cb) { roInstances++; roCallbacks.push(cb); }
  observe() {}
  disconnect() {}
}

const bodyBox = { width: 360, height: 180 };
const bodyEl = new FakeNode("body");
Object.defineProperty(bodyEl, "scrollWidth", { get: () => bodyBox.width });
Object.defineProperty(bodyEl, "scrollHeight", { get: () => bodyBox.height });
bodyEl.getBoundingClientRect = () => ({ width: bodyBox.width, height: bodyBox.height });

const ids = {
  "scion-app-shell": bodyEl,
  "app-title": new FakeNode("h1"),
  "app-status": new FakeNode("p"),
  "web-fallback-link": Object.assign(new FakeNode("a"), { hidden: true }),
  "preview-only-note": new FakeNode("p"),
  "interactive-mount": Object.assign(new FakeNode("div"), { hidden: true }),
};
const docObj = {
  documentElement: new FakeNode("html"),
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
  ResizeObserver: FakeResizeObserver,
  console: { debug() {}, log() {}, warn() {}, error() {} },
  AbortController,
  URL,
  crypto,
  setTimeout,
  clearTimeout,
};
winObj.ResizeObserver = FakeResizeObserver;

const t0 = process.hrtime.bigint();
vm.runInNewContext(shellScript, sandbox);

function dispatchFrom(source, data) {
  for (const fn of [...(winListeners.message || [])]) fn({ source, data });
}
function flush() { return new Promise((r) => setImmediate(r)); }
function toolCalls(name) {
  return posted.filter((m) => m.method === "tools/call" && (!name || m.params.name === name));
}

(async () => {
  await flush();

  // 1. Single message listener and single ResizeObserver before and after handshake.
  assert.strictEqual((winListeners.message || []).length, 1, "expected exactly 1 window message listener");
  assert.strictEqual(roInstances, 1, "expected exactly 1 ResizeObserver");

  const initReq = posted.find((m) => m.method === "ui/initialize");
  assert.ok(initReq, "missing ui/initialize");

  // Unrelated window ignored.
  dispatchFrom({}, {
    jsonrpc: "2.0",
    id: initReq.id,
    result: {
      protocolVersion: "2026-01-26",
      hostInfo: { name: "evil", version: "1.0.0" },
      hostCapabilities: {},
      hostContext: { theme: "dark" }
    }
  });
  await flush();
  assert.strictEqual(posted.filter((m) => m.method === "ui/notifications/initialized").length, 0);

  // Real parent handshake succeeds once.
  dispatchFrom(parentObj, {
    jsonrpc: "2.0",
    id: initReq.id,
    result: {
      protocolVersion: "2026-01-26",
      hostInfo: { name: "test-host", version: "1.0.0" },
      hostCapabilities: { openLinks: {} },
      hostContext: { theme: "light" }
    }
  });
  await flush();
  assert.strictEqual(posted.filter((m) => m.method === "ui/notifications/initialized").length, 1);
  assert.strictEqual(roInstances, 1, "SDK must not create a second ResizeObserver after connect");
  assert.strictEqual((winListeners.message || []).length, 1, "must still have 1 message listener after connect");

  // 2. Real checkOwner vertical slice: Cancel=0, Confirm=1, pending departure, remount, Inspect=matching result.
  const artId = "11111111-1111-4111-8111-111111111111";
  const binding = "ab1.payload.sig";
  const checkOwnerAction = [{
    name: "checkOwner",
    label: "Check owner",
    mode: "request",
    input: {},
    output: { status: { kind: "string" } }
  }];

  dispatchFrom(parentObj, {
    jsonrpc: "2.0",
    method: "ui/notifications/tool-result",
    params: {
      structuredContent: { artifact_id: artId, title: "Status Check", seq: 2, web_url: "https://hub.example.com/artifacts/" + artId + "/v/2" },
      _meta: { "scion/app": { interactiveEligible: true } }
    }
  });
  await flush();
  assert.strictEqual(toolCalls("app_load").length, 1);
  const load1 = toolCalls("app_load")[0];
  assert.strictEqual(load1.params.arguments.artifact_id, artId);
  assert.strictEqual(load1.params.arguments.seq, 2);
  assert.ok(typeof load1.params.arguments.mount_id === "string" && load1.params.arguments.mount_id.length > 0);

  dispatchFrom(parentObj, {
    jsonrpc: "2.0",
    id: load1.id,
    result: {
      _meta: {
        "scion/app": {
          seq: 2,
          enabled: true,
          ownerDisplayName: "Ops Owner",
          ownerAvailability: "available",
          digest: "sha256:checkowner",
          binding,
          expiresAt: new Date(Date.now() + 300000).toISOString(),
          actions: checkOwnerAction
        }
      }
    }
  });
  await flush();
  const firstUsableMs = Number(process.hrtime.bigint() - t0) / 1e6;
  assert.ok(firstUsableMs >= 0);

  const card = ids["interactive-mount"].children[0];
  assert.ok(card, "expected mounted status-check card");

  // Review + Cancel -> 0 app_action calls.
  card.find((n) => n.getAttribute("data-kit-action") === "run").dispatchEvent({ type: "click" });
  await flush();
  card.find((n) => n.getAttribute("data-kit-action") === "cancel").dispatchEvent({ type: "click" });
  await flush();
  assert.strictEqual(toolCalls("app_action").length, 0, "Cancel must submit zero app_action calls");

  // Confirm -> exactly 1 app_action with exact argument shape.
  card.find((n) => n.getAttribute("data-kit-action") === "run").dispatchEvent({ type: "click" });
  await flush();
  card.find((n) => n.getAttribute("data-kit-action") === "confirm").dispatchEvent({ type: "click" });
  await flush();
  assert.strictEqual(toolCalls("app_action").length, 1, "Confirm must submit exactly 1 app_action call");
  const actCall = toolCalls("app_action")[0];
  assert.deepStrictEqual(Object.keys(actCall.params.arguments).sort(), [
    "action", "artifact_id", "binding", "input", "mount_id", "operation_id"
  ]);
  assert.strictEqual(actCall.params.arguments.action, "checkOwner");
  assert.deepStrictEqual(actCall.params.arguments.input, {});
  assert.strictEqual(actCall.params.arguments.binding, binding);

  // Transport error on app_action must NEVER retry.
  dispatchFrom(parentObj, {
    jsonrpc: "2.0",
    id: actCall.id,
    error: { code: -32000, message: "simulated transport failure" }
  });
  await flush();
  assert.strictEqual(toolCalls("app_action").length, 1, "must never retry app_action after SDK error");

  // 3. Rebind multiple times: message listener count stays 1, ResizeObserver count stays 1.
  for (let i = 0; i < 3; i++) {
    dispatchFrom(parentObj, {
      jsonrpc: "2.0",
      method: "ui/notifications/tool-result",
      params: {
        structuredContent: { artifact_id: artId, title: "Status Check", seq: 2 },
        _meta: { "scion/app": { interactiveEligible: true } }
      }
    });
    await flush();
  }
  assert.strictEqual((winListeners.message || []).length, 1, "rebind must not add duplicate message listeners");
  assert.strictEqual(roInstances, 1, "rebind must not create duplicate ResizeObservers");

  // 4. SDK ui/resource-teardown clears mount state and replies with {}.
  const teardownId = 999;
  dispatchFrom(parentObj, {
    jsonrpc: "2.0",
    id: teardownId,
    method: "ui/resource-teardown",
    params: {}
  });
  await flush();
  const teardownResp = posted.find((m) => m.id === teardownId);
  assert.ok(teardownResp && teardownResp.result !== undefined, "expected ui/resource-teardown response");
  assert.strictEqual(ids["interactive-mount"].hidden, true, "teardown must hide interactive mount");
  assert.strictEqual(ids["interactive-mount"].children.length, 0, "teardown must unmount active card");

  process.stdout.write(JSON.stringify({ firstUsableMs: Math.round(firstUsableMs * 100) / 100 }));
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
		t.Fatalf("node SDK parity test failed: %v\noutput:\n%s", err, string(out))
	}
	t.Logf("SDK parity & teardown verified: %s", strings.TrimSpace(string(out)))
}

func TestMCPAppsSDK_AuthorGuidancePresentAndExperimentGated(t *testing.T) {
	refPath := filepath.Join("..", "..", "resources", "platform_skills", "scion-artifacts", "references", "interactive-app.md")
	refBytes, err := os.ReadFile(refPath)
	if err != nil {
		t.Fatalf("read %s: %v", refPath, err)
	}
	ref := string(refBytes)
	for _, want := range []string{
		"experiment: hub.artifacts_apps",
		"scion-app-helper.js",
		"@modelcontextprotocol/ext-apps",
		"Adding the SDK to your artifact does not make arbitrary HTML render in an MCP",
		"https://modelcontextprotocol.io/extensions/apps/build",
	} {
		if !strings.Contains(ref, want) {
			t.Errorf("%s missing expected author guidance %q", refPath, want)
		}
	}

	skillPath := filepath.Join("..", "..", "resources", "platform_skills", "scion-artifacts", "SKILL.md")
	skillBytes, err := os.ReadFile(skillPath)
	if err != nil {
		t.Fatalf("read %s: %v", skillPath, err)
	}
	skill := string(skillBytes)
	expStart := strings.Index(skill, "<!-- scion:experiment hub.artifacts_apps -->")
	expEnd := strings.Index(skill[expStart:], "<!-- scion:end-experiment -->")
	if expStart < 0 || expEnd < 0 {
		t.Fatalf("%s missing hub.artifacts_apps experiment gate", skillPath)
	}
	gatedSection := skill[expStart : expStart+expEnd]
	if !strings.Contains(gatedSection, "MCP Apps SDK boundary") {
		t.Errorf("%s missing MCP Apps SDK boundary guidance inside hub.artifacts_apps gate", skillPath)
	}
}
