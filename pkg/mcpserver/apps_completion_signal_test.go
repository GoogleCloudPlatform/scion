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

// TestMCPApps_AuthoredCompletionSignals_Node verifies the correlated scion.app.v1
// proposal completion/failure/uncertain signal contract in the embedded MCP Apps
// shell adapter (ptone/scion#13226).
func TestMCPApps_AuthoredCompletionSignals_Node(t *testing.T) {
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

class FakePort {
  constructor() {
    this.peer = null;
    this.onmessage = null;
    this.closed = false;
    this.started = false;
    this.received = [];
  }
  start() { this.started = true; }
  close() { this.closed = true; }
  postMessage(msg) {
    if (this.closed || !this.peer || this.peer.closed) return;
    const cloned = JSON.parse(JSON.stringify(msg));
    this.peer.received.push(cloned);
    if (typeof this.peer.onmessage === "function") {
      this.peer.onmessage({ data: cloned });
    }
  }
}

class FakeMessageChannel {
  constructor() {
    this.port1 = new FakePort();
    this.port2 = new FakePort();
    this.port1.peer = this.port2;
    this.port2.peer = this.port1;
  }
}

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
    this.srcdoc = "";
    this.title = "";
    this.style = {};
    this.dataset = {};
    this.shadowRoot = null;
    this.ownerDocument = null;
    this.parentNode = null;
    this.contentWindow = null;
  }
  get firstChild() { return this.children[0] || null; }
  focus() {}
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
    return true;
  }
  click() {
    this.dispatchEvent({ type: "click", preventDefault() {} });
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

function flushMicrotasks() {
  return new Promise((r) => setImmediate(() => setImmediate(r)));
}

const SECRET_BINDING = "hdr.payload-SECRET_BINDING_TOKEN.sig";
const SECRET_OWNER_ERROR = "PRIVATE_OWNER_ERR_sk-live-99999";
const SECRET_RESULT_RECEIPT = "PRIVATE_RESULT_RECEIPT_88888";

function makeHarness(toolHandler) {
  const registry = new Map();
  const customElements = {
    define(name, ctor) { registry.set(name, ctor); },
    get(name) { return registry.get(name); }
  };

  const winListeners = {};
  const postedToHost = [];
  const allFrameBootstraps = [];
  const allFrameMessages = [];
  const toolCalls = [];

  const bodyEl = new FakeNode("body");
  bodyEl.scrollWidth = 640;
  bodyEl.scrollHeight = 480;
  bodyEl.getBoundingClientRect = () => ({ width: 640, height: 480 });

  const ids = {
    "scion-app-shell": bodyEl,
    "app-title": new FakeNode("h1"),
    "app-status": new FakeNode("p"),
    "web-fallback-link": Object.assign(new FakeNode("a"), { hidden: true }),
    "preview-only-note": Object.assign(new FakeNode("p"), { hidden: true }),
    "interactive-mount": Object.assign(new FakeNode("div"), { hidden: true }),
    "authored-app-mount": Object.assign(new FakeNode("div"), { hidden: true }),
    "authored-frame-slot": new FakeNode("div"),
    "authored-status": new FakeNode("p"),
    "authored-reload-btn": new FakeNode("button"),
    "authored-fallback-btn": new FakeNode("button"),
    "authored-skip-banner": Object.assign(new FakeNode("div"), { hidden: true }),
    "authored-skip-text": new FakeNode("p"),
    "authored-restore-confirm-btn": new FakeNode("button"),
    "authored-review-bar": Object.assign(new FakeNode("div"), { hidden: true }),
    "authored-review-title": new FakeNode("p"),
    "authored-review-details": new FakeNode("p"),
    "authored-review-skip-label": new FakeNode("span"),
    "authored-review-skip-input": Object.assign(new FakeNode("input"), { type: "checkbox" }),
    "authored-review-cancel-btn": new FakeNode("button"),
    "authored-review-confirm-btn": new FakeNode("button"),
  };

  const docEl = new FakeNode("html");
  const docObj = {
    documentElement: docEl,
    body: bodyEl,
    getElementById(id) { return ids[id] || null; },
    createElement(tag) {
      const Ctor = registry.get(String(tag).toLowerCase());
      const node = Ctor ? new Ctor() : new FakeNode(tag);
      node.ownerDocument = docObj;
      if (String(tag).toLowerCase() === "iframe") {
        node.contentWindow = {
          postMessage(data, _origin, transfer) {
            if (data && data.type === "scion.app.v1:bootstrap" && transfer && transfer[0]) {
              const framePort = transfer[0];
              const entry = {
                iframe: node,
                mountId: data.mountId,
                generation: data.generation,
                port: framePort,
                messages: [],
              };
              framePort.onmessage = (ev) => {
                entry.messages.push(ev.data);
                allFrameMessages.push({ frame: entry, msg: ev.data });
              };
              framePort.start();
              allFrameBootstraps.push(entry);
            }
          }
        };
      }
      return node;
    }
  };

  const scheduledTimers = [];
  let timerIdSeq = 1;
  let nowMs = 1767000000000;

  class FakeDate extends Date {
    constructor(...args) {
      if (args.length === 0) super(nowMs);
      else super(...args);
    }
    static now() { return nowMs; }
  }

  function fakeSetTimeout(fn, delay) {
    const id = timerIdSeq++;
    const rec = { id, fn, delay: Number(delay) || 0, cleared: false };
    scheduledTimers.push(rec);
    return id;
  }
  function fakeClearTimeout(id) {
    for (const r of scheduledTimers) {
      if (r.id === id) r.cleared = true;
    }
  }

  const parentObj = {
    postMessage(msg) {
      postedToHost.push(msg);
      if (!msg || msg.jsonrpc !== "2.0") return;
      if (msg.method === "ui/initialize") {
        deliverFromHost({
          jsonrpc: "2.0",
          id: msg.id,
          result: {
            protocolVersion: "2026-01-26",
            hostInfo: { name: "test-host", version: "1.0.0" },
            hostCapabilities: { serverTools: {} },
            hostContext: { theme: "light" },
          }
        });
        return;
      }
      if (msg.method === "tools/call") {
        const name = msg.params && msg.params.name;
        const args = (msg.params && msg.params.arguments) || {};
        toolCalls.push({ name, args });
        Promise.resolve()
          .then(() => toolHandler(name, args))
          .then(
            (result) => {
              deliverFromHost({ jsonrpc: "2.0", id: msg.id, result });
            },
            (err) => {
              deliverFromHost({
                jsonrpc: "2.0",
                id: msg.id,
                error: { code: -32000, message: (err && err.message) || "transport error" },
              });
            }
          );
      }
    }
  };

  const winObj = {
    parent: parentObj,
    addEventListener(type, fn) {
      winListeners[type] = winListeners[type] || [];
      winListeners[type].push(fn);
    },
    removeEventListener(type, fn) {
      const list = winListeners[type];
      if (!list) return;
      const idx = list.indexOf(fn);
      if (idx >= 0) list.splice(idx, 1);
    },
  };

  function deliverFromHost(data) {
    const list = (winListeners["message"] || []).slice();
    for (const fn of list) {
      fn({ data, source: parentObj, origin: "null" });
    }
  }

  const sandbox = {
    window: winObj,
    self: winObj,
    document: docObj,
    HTMLElement: FakeNode,
    CustomEvent: FakeCustomEvent,
    customElements,
    MessageChannel: FakeMessageChannel,
    crypto: {
      randomUUID: () => crypto.randomUUID(),
      getRandomValues: (arr) => crypto.randomFillSync(arr),
    },
    URL,
    AbortController,
    Date: FakeDate,
    setTimeout: fakeSetTimeout,
    clearTimeout: fakeClearTimeout,
    console,
  };
  sandbox.globalThis = sandbox;
  winObj.window = winObj;
  winObj.document = docObj;

  vm.runInNewContext(shellScript, sandbox, { filename: "mcp-shell-adapter.js" });

  function triggerAuthoredLoad() {
    const slot = ids["authored-frame-slot"];
    const iframe = slot.children[0];
    assert(iframe, "expected authored iframe in slot");
    iframe.dispatchEvent({ type: "load" });
    const boot = allFrameBootstraps[allFrameBootstraps.length - 1];
    assert(boot, "expected scion.app.v1:bootstrap on iframe load");
    boot.port.postMessage({
      protocol: "scion.app.v1",
      mountId: boot.mountId,
      generation: boot.generation,
      type: "ready",
      correlationId: "frame:ready",
      payload: { channels: ["app"], file: "index.html" },
    });
    return boot;
  }

  function sendOpenApp(artifactId = "art-1", seq = 1) {
    deliverFromHost({
      jsonrpc: "2.0",
      method: "ui/notifications/tool-result",
      params: {
        structuredContent: {
          artifact_id: artifactId,
          project_id: "proj-1",
          seq,
          title: "Tic Tac Toe",
          web_url: "https://scion.example/projects/proj-1/artifacts/" + artifactId + "/v/" + seq,
        },
        _meta: {
          "scion/app": {
            interactiveEligible: true,
          }
        }
      }
    });
  }

  function sendTeardown() {
    deliverFromHost({
      jsonrpc: "2.0",
      id: "teardown-1",
      method: "ui/resource-teardown",
      params: {},
    });
  }

  function assertNoPrivateDataInFrameTraffic(forbiddenValues) {
    for (const { msg } of allFrameMessages) {
      const keys = Object.keys(msg).sort();
      assert.deepStrictEqual(
        keys,
        ["correlationId", "generation", "mountId", "payload", "protocol", "type"],
        "v1 envelope must have exact 6 keys, got: " + JSON.stringify(keys)
      );
      assert.strictEqual(msg.protocol, "scion.app.v1");
      const raw = JSON.stringify(msg);
      for (const forbidden of forbiddenValues) {
        assert.strictEqual(
          raw.indexOf(forbidden),
          -1,
          "private data leaked into frame message: " + forbidden + " in " + raw
        );
      }
    }
  }

  return {
    ids,
    toolCalls,
    allFrameBootstraps,
    allFrameMessages,
    scheduledTimers,
    advanceTime(ms) { nowMs += ms; },
    getNow() { return nowMs; },
    triggerAuthoredLoad,
    sendOpenApp,
    sendTeardown,
    assertNoPrivateDataInFrameTraffic,
    deliverFromHost,
  };
}

function makeAppLoadResult(opts = {}) {
  const seq = opts.seq || 1;
  const rev = opts.stateRevision !== undefined ? opts.stateRevision : 1;
  const digest = opts.digest || "sha256:digest-v1";
  const expiresAt = opts.expiresAt || new Date(1767000000000 + 3600000).toISOString();
  const stateObj = opts.state !== undefined ? opts.state : { board: "---------", turn: "X" };
  return {
    isError: false,
    content: [{ type: "text", text: "loaded" }],
    _meta: {
      "scion/app": {
        enabled: true,
        seq,
        digest,
        binding: SECRET_BINDING,
        expiresAt,
        ownerDisplayName: "Game Owner",
        ownerAvailability: "available",
        stateScope: "shared",
        state: stateObj,
        stateRevision: rev,
        actions: [
          {
            name: "make_move",
            label: "Play cell",
            mode: "typed",
            input: {
              cell: { kind: "integer", type: "integer", minimum: 0, maximum: 8 },
            },
            output: {
              receipt: { kind: "string", type: "string" },
            },
          }
        ],
        authoredBundle: {
          entry: "index.html",
          srcdocHtml: "<!doctype html><html><body>stub</body></html>",
        },
      }
    }
  };
}

function deferred() {
  let resolve, reject;
  const promise = new Promise((res, rej) => { resolve = res; reject = rej; });
  return { promise, resolve, reject };
}

(async function runAll() {
  // -------------------------------------------------------------------------
  // 1. Delayed success: accepted once -> non-terminal polls -> single completed
  //    with empty payload -> independent read-only app_load state delivery ->
  //    no private data leaked.
  // -------------------------------------------------------------------------
  {
    const reqId = "req-private-uuid-1001";
    let loadCount = 0;
    const wait1 = deferred();
    const wait2 = deferred();
    const wait3 = deferred();
    let waitIdx = 0;
    let reloadDef = null;

    const h = makeHarness((name, args) => {
      if (name === "app_load") {
        loadCount++;
        if (loadCount === 1) return makeAppLoadResult({ stateRevision: 1, state: { board: "---------", turn: "X" } });
        reloadDef = deferred();
        return reloadDef.promise;
      }
      if (name === "app_action") {
        return {
          isError: false,
          content: [{ type: "text", text: "accepted" }],
          _meta: {
            "scion/app": {
              id: reqId,
              seq: 1,
              state: "queued",
              revision: 1,
              deadline: new Date(h.getNow() + 60000).toISOString(),
            }
          }
        };
      }
      if (name === "app_wait") {
        waitIdx++;
        if (waitIdx === 1) return wait1.promise;
        if (waitIdx === 2) return wait2.promise;
        return wait3.promise;
      }
      throw new Error("unexpected tool " + name);
    });

    await flushMicrotasks();
    h.sendOpenApp("art-1", 1);
    await flushMicrotasks();
    const boot = h.triggerAuthoredLoad();
    await flushMicrotasks();

    // Initial state rev 1 delivered on ready.
    const initStates = boot.messages.filter((m) => m.type === "state");
    assert.strictEqual(initStates.length, 1);
    assert.strictEqual(initStates[0].payload.revision, 1);

    // Propose from frame and confirm.
    boot.port.postMessage({
      protocol: "scion.app.v1",
      mountId: boot.mountId,
      generation: boot.generation,
      type: "propose",
      correlationId: "corr-delayed-1",
      payload: { action: "make_move", input: { cell: 4 } },
    });
    assert.strictEqual(h.ids["authored-review-bar"].hidden, false);
    h.ids["authored-review-confirm-btn"].click();
    await flushMicrotasks();

    // Exactly one accepted emitted with empty payload.
    const acceptedMsgs = boot.messages.filter((m) => m.type === "accepted");
    assert.strictEqual(acceptedMsgs.length, 1);
    assert.strictEqual(acceptedMsgs[0].correlationId, "corr-delayed-1");
    assert.deepStrictEqual(acceptedMsgs[0].payload, {});
    assert.strictEqual(boot.messages.filter((m) => m.type === "completed" || m.type === "failed").length, 0);

    // Wait 1: non-terminal "sent" -> no terminal signal yet.
    wait1.resolve({
      isError: false,
      content: [{ type: "text", text: "sent" }],
      _meta: { "scion/app": { id: reqId, seq: 1, action: "make_move", state: "sent", revision: 2 } },
    });
    await flushMicrotasks();
    assert.strictEqual(boot.messages.filter((m) => m.type === "completed" || m.type === "failed").length, 0);

    // Wait 2: timed_out before deadline -> schedules retry, no signal yet.
    wait2.resolve({
      isError: false,
      content: [{ type: "text", text: "timeout" }],
      _meta: { "scion/app": { timed_out: true } },
    });
    await flushMicrotasks();
    assert.strictEqual(boot.messages.filter((m) => m.type === "completed" || m.type === "failed" || m.type === "uncertain").length, 0);
    const pollTimer = h.scheduledTimers.find((t) => !t.cleared && t.delay === 250);
    assert(pollTimer, "expected backoff retry timer");
    pollTimer.fn();
    await flushMicrotasks();

    // Wait 3: verified terminal completed with sensitive result payload.
    wait3.resolve({
      isError: false,
      content: [{ type: "text", text: "completed" }],
      _meta: {
        "scion/app": {
          id: reqId,
          seq: 1,
          action: "make_move",
          state: "completed",
          revision: 3,
          result: { receipt: SECRET_RESULT_RECEIPT },
        }
      },
    });
    await flushMicrotasks();

    // Single completed with empty payload; state has NOT updated yet because reloadDef is still pending!
    const completedMsgs = boot.messages.filter((m) => m.type === "completed");
    assert.strictEqual(completedMsgs.length, 1);
    assert.strictEqual(completedMsgs[0].correlationId, "corr-delayed-1");
    assert.deepStrictEqual(completedMsgs[0].payload, {});
    assert.strictEqual(boot.messages.filter((m) => m.type === "state").length, 1, "completion alone must not deliver state");
    assert(reloadDef, "post-complete read-only app_load must have been triggered");

    // Now read-only app_load resolves with rev 2 -> valid state delivered independently.
    reloadDef.resolve(makeAppLoadResult({ stateRevision: 2, state: { board: "----X----", turn: "O" } }));
    await flushMicrotasks();
    const statesAfter = boot.messages.filter((m) => m.type === "state");
    assert.strictEqual(statesAfter.length, 2);
    assert.strictEqual(statesAfter[1].payload.revision, 2);
    assert.strictEqual(statesAfter[1].payload.state.board, "----X----");

    // Zero resubmissions.
    assert.strictEqual(h.toolCalls.filter((c) => c.name === "app_action").length, 1);
    h.assertNoPrivateDataInFrameTraffic([reqId, SECRET_BINDING, SECRET_RESULT_RECEIPT, SECRET_OWNER_ERROR]);
  }

  // -------------------------------------------------------------------------
  // 2. Failure after acceptance: failed, canceled, expired -> single failed
  //    with bounded reason only; zero owner error / private ID leakage.
  // -------------------------------------------------------------------------
  for (const terminalState of ["failed", "canceled", "expired"]) {
    const reqId = "req-private-fail-" + terminalState;
    const waitDef = deferred();
    const h = makeHarness((name) => {
      if (name === "app_load") return makeAppLoadResult();
      if (name === "app_action") {
        return {
          isError: false,
          content: [{ type: "text", text: "accepted" }],
          _meta: {
            "scion/app": {
              id: reqId,
              seq: 1,
              state: "queued",
              revision: 1,
              deadline: new Date(h.getNow() + 60000).toISOString(),
            }
          }
        };
      }
      if (name === "app_wait") return waitDef.promise;
      throw new Error("unexpected tool " + name);
    });

    await flushMicrotasks();
    h.sendOpenApp("art-1", 1);
    await flushMicrotasks();
    const boot = h.triggerAuthoredLoad();
    await flushMicrotasks();

    boot.port.postMessage({
      protocol: "scion.app.v1",
      mountId: boot.mountId,
      generation: boot.generation,
      type: "propose",
      correlationId: "corr-" + terminalState,
      payload: { action: "make_move", input: { cell: 0 } },
    });
    h.ids["authored-review-confirm-btn"].click();
    await flushMicrotasks();

    assert.strictEqual(boot.messages.filter((m) => m.type === "accepted").length, 1);

    waitDef.resolve({
      isError: false,
      content: [{ type: "text", text: SECRET_OWNER_ERROR }],
      _meta: {
        "scion/app": {
          id: reqId,
          seq: 1,
          action: "make_move",
          state: terminalState,
          revision: 2,
          error: SECRET_OWNER_ERROR,
        }
      }
    });
    await flushMicrotasks();

    const failedMsgs = boot.messages.filter((m) => m.type === "failed");
    assert.strictEqual(failedMsgs.length, 1, "expected exactly 1 failed signal for " + terminalState);
    assert.strictEqual(failedMsgs[0].correlationId, "corr-" + terminalState);
    assert.deepStrictEqual(failedMsgs[0].payload, { reason: terminalState });
    assert.strictEqual(boot.messages.filter((m) => m.type === "completed").length, 0);
    h.assertNoPrivateDataInFrameTraffic([reqId, SECRET_BINDING, SECRET_OWNER_ERROR]);
  }

  // -------------------------------------------------------------------------
  // 3. Reversed message order: state rev 2 delivered via manual reload BEFORE
  //    app_wait resolves completed -> correlated completed still emitted once,
  //    and post-complete app_load does not regress state.
  // -------------------------------------------------------------------------
  {
    const reqId = "req-reversed-1";
    const waitDef = deferred();
    let loadCall = 0;
    const h = makeHarness((name) => {
      if (name === "app_load") {
        loadCall++;
        if (loadCall === 1) return makeAppLoadResult({ stateRevision: 1, state: { board: "---------", turn: "X" } });
        return makeAppLoadResult({ stateRevision: 2, state: { board: "X--------", turn: "O" } });
      }
      if (name === "app_action") {
        return {
          isError: false,
          content: [{ type: "text", text: "accepted" }],
          _meta: {
            "scion/app": {
              id: reqId,
              seq: 1,
              state: "queued",
              revision: 1,
              deadline: new Date(h.getNow() + 60000).toISOString(),
            }
          }
        };
      }
      if (name === "app_wait") return waitDef.promise;
      throw new Error("unexpected tool " + name);
    });

    await flushMicrotasks();
    h.sendOpenApp("art-1", 1);
    await flushMicrotasks();
    const boot = h.triggerAuthoredLoad();
    await flushMicrotasks();

    boot.port.postMessage({
      protocol: "scion.app.v1",
      mountId: boot.mountId,
      generation: boot.generation,
      type: "propose",
      correlationId: "corr-reversed",
      payload: { action: "make_move", input: { cell: 0 } },
    });
    h.ids["authored-review-confirm-btn"].click();
    await flushMicrotasks();

    // Manual reload delivers rev 2 state BEFORE app_wait resolves!
    h.ids["authored-reload-btn"].click();
    await flushMicrotasks();

    const stateIdx = boot.messages.findIndex((m) => m.type === "state" && m.payload.revision === 2);
    assert(stateIdx > 0, "rev 2 state must arrive before completed");

    waitDef.resolve({
      isError: false,
      content: [{ type: "text", text: "completed" }],
      _meta: {
        "scion/app": {
          id: reqId,
          seq: 1,
          action: "make_move",
          state: "completed",
          revision: 2,
          result: { receipt: SECRET_RESULT_RECEIPT },
        }
      }
    });
    await flushMicrotasks();

    const compIdx = boot.messages.findIndex((m) => m.type === "completed");
    assert(compIdx > stateIdx, "completed must arrive after rev 2 state in reversed-order test");
    assert.strictEqual(boot.messages.filter((m) => m.type === "completed").length, 1);
    assert.strictEqual(boot.messages[compIdx].correlationId, "corr-reversed");
    h.assertNoPrivateDataInFrameTraffic([reqId, SECRET_BINDING, SECRET_RESULT_RECEIPT]);
  }

  // -------------------------------------------------------------------------
  // 4. Uncertain outcomes: timeout, transport loss, tool error, and malformed
  //    wait -> uncertain with bounded reason, zero completed/failed, zero
  //    resubmission; manual reload rechecks.
  // -------------------------------------------------------------------------
  for (const mode of ["timeout", "transport_error", "tool_error", "unknown_outcome"]) {
    const reqId = "req-uncertain-" + mode;
    let loadCount = 0;
    const h = makeHarness((name) => {
      if (name === "app_load") {
        loadCount++;
        if (loadCount === 1) return makeAppLoadResult({ stateRevision: 1 });
        return makeAppLoadResult({ stateRevision: 2, state: { board: "--X------", turn: "O" } });
      }
      if (name === "app_action") {
        return {
          isError: false,
          content: [{ type: "text", text: "accepted" }],
          _meta: {
            "scion/app": {
              id: reqId,
              seq: 1,
              state: "queued",
              revision: 1,
              deadline: new Date(h.getNow() + 1000).toISOString(),
            }
          }
        };
      }
      if (name === "app_wait") {
        if (mode === "timeout") {
          h.advanceTime(2000);
          return {
            isError: false,
            content: [{ type: "text", text: "timed out" }],
            _meta: { "scion/app": { timed_out: true } },
          };
        }
        if (mode === "transport_error") {
          return Promise.reject(new Error("network lost: " + SECRET_OWNER_ERROR));
        }
        if (mode === "tool_error") {
          return {
            isError: true,
            content: [{ type: "text", text: "502 bad gateway: " + SECRET_OWNER_ERROR }],
          };
        }
        // unknown_outcome: mismatched request id
        return {
          isError: false,
          content: [{ type: "text", text: "wrong id" }],
          _meta: { "scion/app": { id: "wrong-req-id", seq: 1, action: "make_move", state: "completed", revision: 2 } },
        };
      }
      throw new Error("unexpected tool " + name);
    });

    await flushMicrotasks();
    h.sendOpenApp("art-1", 1);
    await flushMicrotasks();
    const boot = h.triggerAuthoredLoad();
    await flushMicrotasks();

    boot.port.postMessage({
      protocol: "scion.app.v1",
      mountId: boot.mountId,
      generation: boot.generation,
      type: "propose",
      correlationId: "corr-unc-" + mode,
      payload: { action: "make_move", input: { cell: 2 } },
    });
    h.ids["authored-review-confirm-btn"].click();
    await flushMicrotasks();

    const expectedReason = mode === "tool_error" ? "transport_error" : mode;
    assert.strictEqual(boot.messages.filter((m) => m.type === "accepted").length, 1);
    assert.strictEqual(boot.messages.filter((m) => m.type === "completed").length, 0);
    assert.strictEqual(boot.messages.filter((m) => m.type === "failed").length, 0);
    const uncMsgs = boot.messages.filter((m) => m.type === "uncertain");
    assert.strictEqual(uncMsgs.length, 1, "expected exactly 1 uncertain signal for " + mode);
    assert.strictEqual(uncMsgs[0].correlationId, "corr-unc-" + mode);
    assert.deepStrictEqual(uncMsgs[0].payload, { reason: expectedReason });

    // Recheck via read-only app_load without resubmitting app_action!
    h.ids["authored-reload-btn"].click();
    await flushMicrotasks();
    assert.strictEqual(h.toolCalls.filter((c) => c.name === "app_action").length, 1, "must never resubmit on " + mode);
    const rev2 = boot.messages.filter((m) => m.type === "state" && m.payload.revision === 2);
    assert.strictEqual(rev2.length, 1, "recheck via app_load must deliver updated state");
    h.assertNoPrivateDataInFrameTraffic([reqId, SECRET_BINDING, SECRET_OWNER_ERROR]);
  }

  // -------------------------------------------------------------------------
  // 4B. Duplicate / superseded terminal reply suppression:
  //     (a) A proposal superseded by a second proposal never emits a late
  //         terminal signal when its old app_wait resolves.
  //     (b) A single proposal emits at most one terminal signal even if a
  //         duplicate JSON-RPC response arrives for the same wait call.
  // -------------------------------------------------------------------------
  {
    const req1 = "req-dup-1";
    const req2 = "req-dup-2";
    const wait1 = deferred();
    const wait2 = deferred();
    let actionCount = 0;
    const h = makeHarness((name) => {
      if (name === "app_load") return makeAppLoadResult();
      if (name === "app_action") {
        actionCount++;
        const id = actionCount === 1 ? req1 : req2;
        return {
          isError: false,
          content: [{ type: "text", text: "accepted" }],
          _meta: { "scion/app": { id, seq: 1, state: "queued", revision: 1, deadline: new Date(h.getNow() + 60000).toISOString() } }
        };
      }
      if (name === "app_wait") {
        return actionCount === 1 ? wait1.promise : wait2.promise;
      }
      throw new Error("unexpected tool " + name);
    });
    await flushMicrotasks();
    h.sendOpenApp("art-1", 1);
    await flushMicrotasks();
    const boot = h.triggerAuthoredLoad();
    await flushMicrotasks();

    // Proposal 1 accepted, wait1 still pending.
    boot.port.postMessage({
      protocol: "scion.app.v1",
      mountId: boot.mountId,
      generation: boot.generation,
      type: "propose",
      correlationId: "corr-dup-1",
      payload: { action: "make_move", input: { cell: 0 } },
    });
    h.ids["authored-review-confirm-btn"].click();
    await flushMicrotasks();
    assert.strictEqual(boot.messages.filter((m) => m.type === "accepted" && m.correlationId === "corr-dup-1").length, 1);

    // Proposal 2 accepted while wait1 is still pending -> retires corr-dup-1.
    boot.port.postMessage({
      protocol: "scion.app.v1",
      mountId: boot.mountId,
      generation: boot.generation,
      type: "propose",
      correlationId: "corr-dup-2",
      payload: { action: "make_move", input: { cell: 1 } },
    });
    h.ids["authored-review-confirm-btn"].click();
    await flushMicrotasks();
    assert.strictEqual(boot.messages.filter((m) => m.type === "accepted" && m.correlationId === "corr-dup-2").length, 1);

    // Late completion of wait1 must be suppressed.
    wait1.resolve({
      isError: false,
      content: [{ type: "text", text: "completed" }],
      _meta: { "scion/app": { id: req1, seq: 1, action: "make_move", state: "completed", revision: 2 } }
    });
    await flushMicrotasks();
    assert.strictEqual(boot.messages.filter((m) => m.type === "completed" && m.correlationId === "corr-dup-1").length, 0);

    // wait2 completes -> corr-dup-2 gets exactly one completed.
    wait2.resolve({
      isError: false,
      content: [{ type: "text", text: "completed" }],
      _meta: { "scion/app": { id: req2, seq: 1, action: "make_move", state: "completed", revision: 2 } }
    });
    await flushMicrotasks();
    assert.strictEqual(boot.messages.filter((m) => m.type === "completed" && m.correlationId === "corr-dup-2").length, 1);

    // Even if a duplicate JSON-RPC completion response is replayed by a buggy host, no second completed fires.
    h.deliverFromHost({
      jsonrpc: "2.0",
      id: 9999,
      result: {
        isError: false,
        content: [{ type: "text", text: "completed" }],
        _meta: { "scion/app": { id: req2, seq: 1, action: "make_move", state: "completed", revision: 3 } }
      }
    });
    await flushMicrotasks();
    assert.strictEqual(boot.messages.filter((m) => m.type === "completed" && m.correlationId === "corr-dup-2").length, 1);
    h.assertNoPrivateDataInFrameTraffic([req1, req2, SECRET_BINDING]);
  }

  // -------------------------------------------------------------------------
  // 5. Retirement on teardown, remount, generic fallback, and digest change:
  //    late replies must NEVER target the old or replacement frame.
  // -------------------------------------------------------------------------
  // 5A. Teardown while app_wait is in flight
  {
    const reqId = "req-teardown-1";
    const waitDef = deferred();
    const h = makeHarness((name) => {
      if (name === "app_load") return makeAppLoadResult();
      if (name === "app_action") {
        return {
          isError: false,
          content: [{ type: "text", text: "accepted" }],
          _meta: { "scion/app": { id: reqId, seq: 1, state: "queued", revision: 1, deadline: new Date(h.getNow() + 60000).toISOString() } }
        };
      }
      if (name === "app_wait") return waitDef.promise;
      throw new Error("unexpected tool " + name);
    });
    await flushMicrotasks();
    h.sendOpenApp("art-1", 1);
    await flushMicrotasks();
    const boot = h.triggerAuthoredLoad();
    await flushMicrotasks();

    boot.port.postMessage({
      protocol: "scion.app.v1",
      mountId: boot.mountId,
      generation: boot.generation,
      type: "propose",
      correlationId: "corr-teardown",
      payload: { action: "make_move", input: { cell: 1 } },
    });
    h.ids["authored-review-confirm-btn"].click();
    await flushMicrotasks();
    assert.strictEqual(boot.messages.filter((m) => m.type === "accepted").length, 1);

    const beforeCount = boot.messages.length;
    h.sendTeardown();
    await flushMicrotasks();

    waitDef.resolve({
      isError: false,
      content: [{ type: "text", text: "completed" }],
      _meta: { "scion/app": { id: reqId, seq: 1, action: "make_move", state: "completed", revision: 2 } }
    });
    await flushMicrotasks();
    assert.strictEqual(boot.messages.length, beforeCount, "late reply after teardown must emit nothing");
  }

  // 5B. Remount (new open_app -> replacement frame) while app_wait is in flight
  {
    const reqId = "req-remount-1";
    const waitDef = deferred();
    const h = makeHarness((name) => {
      if (name === "app_load") return makeAppLoadResult();
      if (name === "app_action") {
        return {
          isError: false,
          content: [{ type: "text", text: "accepted" }],
          _meta: { "scion/app": { id: reqId, seq: 1, state: "queued", revision: 1, deadline: new Date(h.getNow() + 60000).toISOString() } }
        };
      }
      if (name === "app_wait") return waitDef.promise;
      throw new Error("unexpected tool " + name);
    });
    await flushMicrotasks();
    h.sendOpenApp("art-1", 1);
    await flushMicrotasks();
    const boot1 = h.triggerAuthoredLoad();
    await flushMicrotasks();

    boot1.port.postMessage({
      protocol: "scion.app.v1",
      mountId: boot1.mountId,
      generation: boot1.generation,
      type: "propose",
      correlationId: "corr-remount",
      payload: { action: "make_move", input: { cell: 3 } },
    });
    h.ids["authored-review-confirm-btn"].click();
    await flushMicrotasks();
    assert.strictEqual(boot1.messages.filter((m) => m.type === "accepted").length, 1);

    // Remount with a fresh open_app (replacement frame).
    h.sendOpenApp("art-1", 1);
    await flushMicrotasks();
    const boot2 = h.triggerAuthoredLoad();
    await flushMicrotasks();
    assert.notStrictEqual(boot2.generation, boot1.generation);
    assert.notStrictEqual(boot2.port, boot1.port);

    // Late reply from Frame 1's app_wait arrives.
    waitDef.resolve({
      isError: false,
      content: [{ type: "text", text: "completed" }],
      _meta: { "scion/app": { id: reqId, seq: 1, action: "make_move", state: "completed", revision: 2 } }
    });
    await flushMicrotasks();

    assert.strictEqual(boot1.messages.filter((m) => m.type === "completed").length, 0, "retired frame must not get late completed");
    assert.strictEqual(
      boot2.messages.filter((m) => m.type === "completed" || m.type === "failed" || m.type === "accepted").length,
      0,
      "replacement frame must never receive late proposal callbacks from prior mount"
    );
  }

  // 5C. Generic fallback while app_wait is in flight AND while app_action is in flight
  {
    const reqId = "req-fallback-1";
    const actionDef = deferred();
    const waitDef = deferred();
    const h = makeHarness((name) => {
      if (name === "app_load") return makeAppLoadResult();
      if (name === "app_action") return actionDef.promise;
      if (name === "app_wait") return waitDef.promise;
      throw new Error("unexpected tool " + name);
    });
    await flushMicrotasks();
    h.sendOpenApp("art-1", 1);
    await flushMicrotasks();
    const boot = h.triggerAuthoredLoad();
    await flushMicrotasks();

    boot.port.postMessage({
      protocol: "scion.app.v1",
      mountId: boot.mountId,
      generation: boot.generation,
      type: "propose",
      correlationId: "corr-fallback-in-action",
      payload: { action: "make_move", input: { cell: 5 } },
    });
    h.ids["authored-review-confirm-btn"].click();
    await flushMicrotasks();

    // User clicks Generic controls before app_action resolves!
    h.ids["authored-fallback-btn"].click();
    await flushMicrotasks();

    actionDef.resolve({
      isError: false,
      content: [{ type: "text", text: "accepted" }],
      _meta: { "scion/app": { id: reqId, seq: 1, state: "queued", revision: 1, deadline: new Date(h.getNow() + 60000).toISOString() } }
    });
    await flushMicrotasks();

    waitDef.resolve({
      isError: false,
      content: [{ type: "text", text: "completed" }],
      _meta: { "scion/app": { id: reqId, seq: 1, action: "make_move", state: "completed", revision: 2 } }
    });
    await flushMicrotasks();

    assert.strictEqual(
      boot.messages.filter((m) => m.type === "accepted" || m.type === "completed" || m.type === "failed").length,
      0,
      "fallback must suppress accepted and terminal callbacks to the retired authored frame"
    );
  }

  // 5D. Digest change within a mount retires active proposal before late app_wait completes
  {
    const reqId = "req-digest-drift-1";
    const waitDef = deferred();
    let loadCount = 0;
    const h = makeHarness((name) => {
      if (name === "app_load") {
        loadCount++;
        if (loadCount === 1) return makeAppLoadResult({ digest: "sha256:digest-v1" });
        return makeAppLoadResult({ digest: "sha256:digest-CHANGED" });
      }
      if (name === "app_action") {
        return {
          isError: false,
          content: [{ type: "text", text: "accepted" }],
          _meta: { "scion/app": { id: reqId, seq: 1, state: "queued", revision: 1, deadline: new Date(h.getNow() + 60000).toISOString() } }
        };
      }
      if (name === "app_wait") return waitDef.promise;
      throw new Error("unexpected tool " + name);
    });
    await flushMicrotasks();
    h.sendOpenApp("art-1", 1);
    await flushMicrotasks();
    const boot = h.triggerAuthoredLoad();
    await flushMicrotasks();

    boot.port.postMessage({
      protocol: "scion.app.v1",
      mountId: boot.mountId,
      generation: boot.generation,
      type: "propose",
      correlationId: "corr-digest",
      payload: { action: "make_move", input: { cell: 6 } },
    });
    h.ids["authored-review-confirm-btn"].click();
    await flushMicrotasks();
    assert.strictEqual(boot.messages.filter((m) => m.type === "accepted").length, 1);

    // Reload detects manifest digest change -> retires correlation.
    h.ids["authored-reload-btn"].click();
    await flushMicrotasks();

    waitDef.resolve({
      isError: false,
      content: [{ type: "text", text: "completed" }],
      _meta: { "scion/app": { id: reqId, seq: 1, action: "make_move", state: "completed", revision: 2 } }
    });
    await flushMicrotasks();
    assert.strictEqual(boot.messages.filter((m) => m.type === "completed").length, 0, "digest drift must retire correlation");
  }

  // -------------------------------------------------------------------------
  // 6. History inspection (app_recent_checks + scion-app-inspect) emits ZERO
  //    proposal callbacks.
  // -------------------------------------------------------------------------
  {
    const histReqId = "req-history-999";
    const h = makeHarness((name) => {
      if (name === "app_load") return makeAppLoadResult();
      if (name === "app_recent_checks") {
        return {
          isError: false,
          content: [{ type: "text", text: "recent" }],
          _meta: {
            "scion/app": {
              requests: [
                { id: histReqId, seq: 1, action: "make_move", state: "completed", revision: 2, createdAt: "2026-12-29T10:00:00Z" }
              ]
            }
          }
        };
      }
      if (name === "app_wait") {
        return {
          isError: false,
          content: [{ type: "text", text: "completed" }],
          _meta: {
            "scion/app": {
              id: histReqId,
              seq: 1,
              action: "make_move",
              state: "completed",
              revision: 2,
              result: { receipt: SECRET_RESULT_RECEIPT },
            }
          }
        };
      }
      throw new Error("unexpected tool " + name);
    });
    await flushMicrotasks();
    h.sendOpenApp("art-1", 1);
    await flushMicrotasks();
    const boot = h.triggerAuthoredLoad();
    await flushMicrotasks();

    // Switch to generic typed card where history inspection lives.
    h.ids["authored-fallback-btn"].click();
    await flushMicrotasks();

    const typedCard = h.ids["interactive-mount"].children[0];
    assert(typedCard, "expected scion-typed-app-card after fallback");

    typedCard.dispatchEvent(new FakeCustomEvent("scion-app-refresh", { bubbles: true, composed: true }));
    await flushMicrotasks();
    typedCard.dispatchEvent(new FakeCustomEvent("scion-app-inspect", { detail: { key: "row-0" }, bubbles: true, composed: true }));
    await flushMicrotasks();

    assert.strictEqual(h.toolCalls.filter((c) => c.name === "app_recent_checks").length, 1);
    assert.strictEqual(h.toolCalls.filter((c) => c.name === "app_wait").length, 1);
    assert.strictEqual(
      boot.messages.filter((m) => m.type === "accepted" || m.type === "completed" || m.type === "failed" || m.type === "uncertain").length,
      0,
      "history inspection must never emit proposal callbacks"
    );
    h.assertNoPrivateDataInFrameTraffic([histReqId, SECRET_BINDING, SECRET_RESULT_RECEIPT]);
  }

  console.log("ALL_COMPLETION_SIGNAL_TESTS_PASSED");
})().catch((err) => {
  console.error(err && err.stack ? err.stack : String(err));
  process.exit(1);
});
`

	harnessPath := filepath.Join(t.TempDir(), "harness.js")
	if err := os.WriteFile(harnessPath, []byte(harness), 0600); err != nil {
		t.Fatalf("write harness file: %v", err)
	}

	cmd := exec.Command(nodePath, harnessPath)
	cmd.Stdin = strings.NewReader(shellScript)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("node completion signal test failed: %v\noutput:\n%s", err, string(out))
	}
	if !strings.Contains(string(out), "ALL_COMPLETION_SIGNAL_TESTS_PASSED") {
		t.Fatalf("unexpected node output:\n%s", string(out))
	}
}
