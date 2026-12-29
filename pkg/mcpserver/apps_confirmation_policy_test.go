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
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestMCPApps_PerActionConfirmationPolicy_Node verifies per-action confirmation
// policy runtime enforcement ("none", "always", "default"/omitted), untrusted
// frame isolation, fallback to Generic controls, status-check card
// allowSkipConfirmation wiring, in-flight serialization, and the mount-local
// 10/60s prompt-free burst circuit-breaker in the embedded MCP Apps shell
// adapter (ptone/scion#13228).
func TestMCPApps_PerActionConfirmationPolicy_Node(t *testing.T) {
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

const BINDING_TOKEN = "hdr.payload-confirm-test.sig";

function makeHarness(toolHandler) {
  const registry = new Map();
  const customElements = {
    define(name, ctor) { registry.set(name, ctor); },
    get(name) { return registry.get(name); }
  };

  const winListeners = {};
  const allFrameBootstraps = [];
  const toolCalls = [];

  const bodyEl = new FakeNode("body");
  bodyEl.scrollWidth = 640;
  bodyEl.scrollHeight = 480;
  bodyEl.getBoundingClientRect = () => ({ width: 640, height: 480 });

  const skipLabelWrapper = new FakeNode("label");
  skipLabelWrapper.className = "authored-review-skip";
  const skipInput = Object.assign(new FakeNode("input"), { type: "checkbox", id: "authored-review-skip-input" });
  const skipLabelSpan = Object.assign(new FakeNode("span"), { id: "authored-review-skip-label" });
  skipLabelWrapper.appendChild(skipInput);
  skipLabelWrapper.appendChild(skipLabelSpan);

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
    "authored-review-skip-label": skipLabelSpan,
    "authored-review-skip-input": skipInput,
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
      node.tagName = String(tag).toUpperCase();
      node.ownerDocument = docObj;
      if (String(tag).toLowerCase() === "scion-status-check-card" && Ctor) {
        const desc = Object.getOwnPropertyDescriptor(Ctor.prototype, "model");
        if (desc && desc.set && desc.get) {
          Object.defineProperty(node, "model", {
            get() { return desc.get.call(this); },
            set(v) {
              this._lastRawModel = v;
              desc.set.call(this, v);
            },
            configurable: true,
          });
        }
      }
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
              };
              framePort.start();
              allFrameBootstraps.push(entry);
            }
          }
        };
      }
      return node;
    },
    createTextNode(text) {
      const n = new FakeNode("#TEXT");
      n.textContent = String(text);
      return n;
    },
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

  vm.runInNewContext(shellScript, sandbox, { filename: "mcp-app-shell.js" });

  function launchApp(artId = "art-confirm-1", seq = 1, title = "Tic-Tac-Toe") {
    deliverFromHost({
      jsonrpc: "2.0",
      method: "ui/notifications/tool-input",
      params: { arguments: { artifact_id: artId, seq } },
    });
    deliverFromHost({
      jsonrpc: "2.0",
      method: "ui/notifications/tool-result",
      params: {
        structuredContent: {
          artifact_id: artId,
          project_id: "proj-1",
          title,
          seq,
          web_url: "https://scion.example/projects/proj-1/artifacts/" + artId + "/v/" + seq,
          ui_resource_uri: "ui://scion/app-shell",
          host_ui_supported: true,
          fallback_mode: "web_link",
        },
        _meta: { "scion/app": { interactiveEligible: true } },
      },
    });
  }

  async function mountAndReadyFrame(artId = "art-confirm-1", seq = 1) {
    launchApp(artId, seq);
    await flushMicrotasks();
    const slot = ids["authored-frame-slot"];
    const iframe = slot.children[slot.children.length - 1];
    assert(iframe, "expected authored iframe to be mounted");
    iframe.dispatchEvent({ type: "load" });
    await flushMicrotasks();
    const frame = allFrameBootstraps[allFrameBootstraps.length - 1];
    assert(frame, "expected bootstrap MessageChannel port");
    frame.port.postMessage({
      protocol: "scion.app.v1",
      mountId: frame.mountId,
      generation: frame.generation,
      type: "ready",
      correlationId: "ready-1",
      payload: { file: "index.html" },
    });
    await flushMicrotasks();
    return frame;
  }

  function sendPropose(frame, correlationId, action, input, extraPayload = {}) {
    frame.port.postMessage({
      protocol: "scion.app.v1",
      mountId: frame.mountId,
      generation: frame.generation,
      type: "propose",
      correlationId,
      payload: Object.assign({ action, input }, extraPayload),
    });
  }

  function advanceTime(ms) {
    nowMs += ms;
  }

  return {
    ids,
    skipLabelWrapper,
    toolCalls,
    launchApp,
    mountAndReadyFrame,
    sendPropose,
    advanceTime,
    now: () => nowMs,
  };
}

function defaultPolicyActions() {
  return [
    {
      name: "make_move",
      label: "Play cell",
      mode: "typed",
      confirmation: "none",
      input: { cell: { kind: "integer", minimum: 0, maximum: 8 } },
      output: { ok: { kind: "boolean" } },
    },
    {
      name: "new_game",
      label: "New game",
      mode: "typed",
      input: {},
      output: { ok: { kind: "boolean" } },
    },
    {
      name: "reset_scores",
      label: "Reset board & scores",
      mode: "typed",
      confirmation: "always",
      input: {},
      output: { ok: { kind: "boolean" } },
    },
  ];
}

function makeAppLoadResult(actions, opts = {}) {
  const now = opts.nowMs || 1767000000000;
  const meta = {
    seq: opts.seq || 1,
    ownerDisplayName: "Game Bot",
    ownerAvailability: "available",
    digest: opts.digest || "sha256:confirm-digest-v1",
    actions,
    enabled: true,
    binding: BINDING_TOKEN,
    expiresAt: new Date(now + 600000).toISOString(),
    stateScope: "shared",
    state: opts.state || { board: "---------", turn: "X" },
    stateRevision: opts.stateRevision || 1,
  };
  if (opts.authored !== false) {
    meta.authoredBundle = {
      entry: "index.html",
      srcdocHtml: "<!doctype html><html><body>Board</body></html>",
    };
  }
  return {
    content: [{ type: "text", text: "loaded" }],
    _meta: { "scion/app": meta },
  };
}

function makeActionAccepted(id, action, nowMs = 1767000000000) {
  return {
    content: [{ type: "text", text: "accepted" }],
    _meta: {
      "scion/app": {
        id,
        seq: 1,
        action,
        state: "queued",
        revision: 1,
        deadline: new Date(nowMs + 60000).toISOString(),
      },
    },
  };
}

function makeWaitCompleted(id, action, result = { ok: true }) {
  return {
    content: [{ type: "text", text: "completed" }],
    _meta: {
      "scion/app": {
        id,
        seq: 1,
        action,
        state: "completed",
        revision: 2,
        result,
      },
    },
  };
}

function deferred() {
  let resolve, reject;
  const promise = new Promise((res, rej) => { resolve = res; reject = rej; });
  return { promise, resolve, reject };
}

(async () => {
  // =========================================================================
  // 1. Fresh-open confirmation: "none" executes immediately (authored-app),
  //    review bar & skip banner stay hidden, and in-flight serialization
  //    declines concurrent proposals with "busy".
  // =========================================================================
  {
    let actionSeq = 0;
    let pendingActionDef = null;
    const h = makeHarness((name, args) => {
      if (name === "app_load") {
        return makeAppLoadResult(defaultPolicyActions(), { nowMs: h.now() });
      }
      if (name === "app_action") {
        actionSeq++;
        if (pendingActionDef) {
          const d = pendingActionDef;
          pendingActionDef = null;
          return d.promise;
        }
        return makeActionAccepted("req-" + actionSeq, args.action, h.now());
      }
      if (name === "app_wait") {
        return makeWaitCompleted(args.request_id, "make_move");
      }
      throw new Error("unexpected tool " + name);
    });

    const frame = await h.mountAndReadyFrame();
    const initialLoad = h.toolCalls.find((c) => c.name === "app_load");
    assert(initialLoad && Array.isArray(initialLoad.args.capabilities), "updated enforcing shell must advertise capabilities on app_load");
    assert.deepStrictEqual(Array.from(initialLoad.args.capabilities), ["action_confirmation_v1"]);
    assert.strictEqual(h.ids["authored-review-bar"].hidden, true);
    assert.strictEqual(h.ids["authored-skip-banner"].hidden, true);

    // Hold first action in-flight to verify busy serialization too.
    pendingActionDef = deferred();
    const holdDef = pendingActionDef;
    h.sendPropose(frame, "move-1", "make_move", { cell: 4 });
    await flushMicrotasks();

    assert.strictEqual(h.ids["authored-review-bar"].hidden, true, "confirmation:none must not open review bar");
    assert.strictEqual(h.ids["authored-skip-banner"].hidden, true, "confirmation:none must not show skip banner");
    assert.strictEqual(h.toolCalls.filter((c) => c.name === "app_action").length, 1, "first click must dispatch immediately");

    // Second proposal while submitting must decline with busy.
    h.sendPropose(frame, "move-busy", "make_move", { cell: 5 });
    await flushMicrotasks();
    const busyMsg = frame.messages.find((m) => m.correlationId === "move-busy" && m.type === "declined");
    assert(busyMsg && busyMsg.payload.reason === "busy", "expected busy decline while submitting");
    assert.strictEqual(h.toolCalls.filter((c) => c.name === "app_action").length, 1, "busy proposal must not dispatch");

    // Complete first action.
    holdDef.resolve(makeActionAccepted("req-1", "make_move", h.now()));
    await flushMicrotasks();
    assert(frame.messages.some((m) => m.correlationId === "move-1" && m.type === "accepted"));
    assert(frame.messages.some((m) => m.correlationId === "move-1" && m.type === "completed"));
    assert.strictEqual(h.ids["authored-skip-banner"].hidden, true, "confirmation:none must never populate skip banner");
  }

  // =========================================================================
  // 2. Destructive confirmation: "always" (reset_scores):
  //    - ignores spoofed confirmation:"none" from untrusted iframe
  //    - opens review bar, hides & disables skip checkbox and its label
  //    - ignores forced skipInput.checked=true on Confirm
  //    - never stores skipConfirmationByAction["reset_scores"]
  //    - second call still prompts
  //    - also blocks prompt-free proposals with "busy" while review bar is open
  // =========================================================================
  {
    let actionSeq = 0;
    const h = makeHarness((name, args) => {
      if (name === "app_load") {
        return makeAppLoadResult(defaultPolicyActions(), { nowMs: h.now() });
      }
      if (name === "app_action") {
        actionSeq++;
        return makeActionAccepted("req-always-" + actionSeq, args.action, h.now());
      }
      if (name === "app_wait") {
        return makeWaitCompleted(args.request_id, "reset_scores");
      }
      throw new Error("unexpected tool " + name);
    });

    const frame = await h.mountAndReadyFrame();
    // Untrusted frame tries to spoof confirmation: "none" on reset_scores.
    h.sendPropose(frame, "reset-1", "reset_scores", {}, { confirmation: "none" });
    await flushMicrotasks();

    assert.strictEqual(h.toolCalls.filter((c) => c.name === "app_action").length, 0, "confirmation:always must not auto-dispatch");
    assert.strictEqual(h.ids["authored-review-bar"].hidden, false, "review bar must open for confirmation:always");
    assert.strictEqual(h.ids["authored-review-skip-input"].hidden, true, "skip checkbox must be hidden for confirmation:always");
    assert.strictEqual(h.ids["authored-review-skip-input"].disabled, true, "skip checkbox must be disabled for confirmation:always");
    assert.strictEqual(h.skipLabelWrapper.hidden, true, "skip checkbox label must be hidden for confirmation:always");

    // While review bar is open, even a confirmation:none proposal must decline with busy.
    h.sendPropose(frame, "move-during-review", "make_move", { cell: 0 });
    await flushMicrotasks();
    const reviewBusy = frame.messages.find((m) => m.correlationId === "move-during-review" && m.type === "declined");
    assert(reviewBusy && reviewBusy.payload.reason === "busy", "prompt-free proposal while review bar is open must decline busy");

    // Force-check skip input and click Confirm -> must still NOT store skip.
    h.ids["authored-review-skip-input"].checked = true;
    h.ids["authored-review-confirm-btn"].click();
    await flushMicrotasks();

    assert.strictEqual(h.toolCalls.filter((c) => c.name === "app_action").length, 1);
    assert.strictEqual(h.ids["authored-skip-banner"].hidden, true, "confirmation:always must never appear in skip banner");

    // Second reset_scores proposal MUST still open review bar.
    h.sendPropose(frame, "reset-2", "reset_scores", {});
    await flushMicrotasks();
    assert.strictEqual(h.toolCalls.filter((c) => c.name === "app_action").length, 1, "second confirmation:always must still prompt");
    assert.strictEqual(h.ids["authored-review-bar"].hidden, false);
    assert.strictEqual(h.ids["authored-review-skip-input"].hidden, true);
    h.ids["authored-review-cancel-btn"].click();
    await flushMicrotasks();

    // =========================================================================
    // 3. Fallback to Generic controls (<scion-typed-app-card>):
    //    - confirmation:"none" executes immediately on scion-app-run
    //    - confirmation:"always" prompts, ignores skipConfirmation:true,
    //      and second call still prompts
    // =========================================================================
    h.ids["authored-fallback-btn"].click();
    await flushMicrotasks();
    const typedCard = h.ids["interactive-mount"].children[0];
    assert(typedCard && typedCard.tagName === "SCION-TYPED-APP-CARD", "expected typed card on fallback");

    // confirmation:"none" dispatches immediately on typed card.
    typedCard.dispatchEvent(new FakeCustomEvent("scion-app-run", {
      detail: { action: "make_move", input: { cell: 2 } },
    }));
    await flushMicrotasks();
    assert.strictEqual(h.toolCalls.filter((c) => c.name === "app_action").length, 2, "typed-app confirmation:none must execute immediately");
    assert.strictEqual(typedCard.model.reviewOpen, false);

    // confirmation:"always" prompts on typed card and rejects skipConfirmation:true.
    typedCard.dispatchEvent(new FakeCustomEvent("scion-app-run", {
      detail: { action: "reset_scores", input: {} },
    }));
    await flushMicrotasks();
    assert.strictEqual(typedCard.model.reviewOpen, true, "typed-app confirmation:always must open review");
    assert.strictEqual(h.toolCalls.filter((c) => c.name === "app_action").length, 2);

    typedCard.dispatchEvent(new FakeCustomEvent("scion-app-confirm", {
      detail: { skipConfirmation: true },
    }));
    await flushMicrotasks();
    assert.strictEqual(h.toolCalls.filter((c) => c.name === "app_action").length, 3);
    assert.strictEqual(typedCard.model.skipConfirmationByAction["reset_scores"], undefined, "skipConfirmationByAction must never be set for always");

    // Second typed-app reset_scores still prompts.
    typedCard.dispatchEvent(new FakeCustomEvent("scion-app-run", {
      detail: { action: "reset_scores", input: {} },
    }));
    await flushMicrotasks();
    assert.strictEqual(typedCard.model.reviewOpen, true, "second typed-app confirmation:always must still prompt");
    assert.strictEqual(h.toolCalls.filter((c) => c.name === "app_action").length, 3);
  }

  // =========================================================================
  // 4. Unchanged "default"/omitted action keeps mount-local skip checkbox
  //    behavior.
  // =========================================================================
  {
    let actionSeq = 0;
    const h = makeHarness((name, args) => {
      if (name === "app_load") {
        return makeAppLoadResult(defaultPolicyActions(), { nowMs: h.now() });
      }
      if (name === "app_action") {
        actionSeq++;
        return makeActionAccepted("req-def-" + actionSeq, args.action, h.now());
      }
      if (name === "app_wait") {
        return makeWaitCompleted(args.request_id, "new_game");
      }
      throw new Error("unexpected tool " + name);
    });

    const frame = await h.mountAndReadyFrame();
    h.sendPropose(frame, "ng-1", "new_game", {});
    await flushMicrotasks();
    assert.strictEqual(h.ids["authored-review-bar"].hidden, false, "default action must prompt first time");
    assert.strictEqual(h.ids["authored-review-skip-input"].hidden, false, "default action must show skip checkbox");
    assert.strictEqual(h.ids["authored-review-skip-input"].disabled, false);
    assert.strictEqual(h.skipLabelWrapper.hidden, false);

    h.ids["authored-review-skip-input"].checked = true;
    h.ids["authored-review-confirm-btn"].click();
    await flushMicrotasks();
    assert.strictEqual(h.toolCalls.filter((c) => c.name === "app_action").length, 1);
    assert.strictEqual(h.ids["authored-skip-banner"].hidden, false, "skip banner must show for skipped default action");

    // Second new_game executes immediately without opening review bar.
    h.sendPropose(frame, "ng-2", "new_game", {});
    await flushMicrotasks();
    assert.strictEqual(h.ids["authored-review-bar"].hidden, true);
    assert.strictEqual(h.toolCalls.filter((c) => c.name === "app_action").length, 2);
  }

  // =========================================================================
  // 5. Mixed prompt-free burst circuit-breaker (10 / 60_000 ms) in authored-app:
  //    - 5 skipped "default" + 5 "none" dispatches succeed immediately
  //    - 11th "none" is declined with rate_limited, preserves skip choices,
  //      shows visible cooldown notice, 0 prompts / 0 dispatches / 0 auto-replay
  //    - "always" still requires confirmation
  //    - skipped "default" retains prompt fallback and clears skip choices
  //    - fresh "none" click once 60 s window clears dispatches once (0 auto-replay)
  // =========================================================================
  {
    let actionSeq = 0;
    const actionByReqId = Object.create(null);
    const h = makeHarness((name, args) => {
      if (name === "app_load") {
        return makeAppLoadResult(defaultPolicyActions(), { nowMs: h.now() });
      }
      if (name === "app_action") {
        actionSeq++;
        const reqId = "req-burst-" + actionSeq;
        actionByReqId[reqId] = args.action;
        return makeActionAccepted(reqId, args.action, h.now());
      }
      if (name === "app_wait") {
        return makeWaitCompleted(args.request_id, actionByReqId[args.request_id] || "make_move");
      }
      throw new Error("unexpected tool " + name);
    });

    const frame = await h.mountAndReadyFrame();

    // Enable skip on default action "new_game" via explicit confirm (does not consume prompt-free quota).
    h.sendPropose(frame, "ng-setup", "new_game", {});
    await flushMicrotasks();
    h.ids["authored-review-skip-input"].checked = true;
    h.ids["authored-review-confirm-btn"].click();
    await flushMicrotasks();
    assert.strictEqual(h.ids["authored-skip-banner"].hidden, false);
    const baselineActions = h.toolCalls.filter((c) => c.name === "app_action").length;
    assert.strictEqual(baselineActions, 1);

    // Fire 5 skipped "default" + 5 "none" prompt-free dispatches within 60 s.
    for (let i = 1; i <= 5; i++) {
      h.advanceTime(1000);
      h.sendPropose(frame, "burst-def-" + i, "new_game", {});
      await flushMicrotasks();
      assert.strictEqual(h.ids["authored-review-bar"].hidden, true, "skipped default #" + i + " must succeed prompt-free");
    }
    for (let i = 1; i <= 5; i++) {
      h.advanceTime(1000);
      h.sendPropose(frame, "burst-none-" + i, "make_move", { cell: i % 9 });
      await flushMicrotasks();
      assert.strictEqual(h.ids["authored-review-bar"].hidden, true, "none #" + i + " must succeed prompt-free");
    }
    assert.strictEqual(h.toolCalls.filter((c) => c.name === "app_action").length, baselineActions + 10);

    // 11th "none" proposal within 60 s: declined with rate_limited, no prompt,
    // no dispatch, skip choices preserved, visible cooldown notice.
    h.advanceTime(1000);
    h.sendPropose(frame, "burst-11-none", "make_move", { cell: 0 });
    await flushMicrotasks();
    const rateLimitedMsg = frame.messages.find((m) => m.correlationId === "burst-11-none" && m.type === "declined");
    assert(rateLimitedMsg && rateLimitedMsg.payload.reason === "rate_limited", "11th none must decline with rate_limited");
    assert.strictEqual(h.ids["authored-review-bar"].hidden, true, "11th none must NOT open review bar");
    assert.strictEqual(h.ids["authored-skip-banner"].hidden, false, "rate-limited none must preserve skipConfirmationByAction");
    assert(/rate-limited/i.test(h.ids["authored-status"].textContent), "expected visible cooldown notice in authored-status");
    assert.strictEqual(h.toolCalls.filter((c) => c.name === "app_action").length, baselineActions + 10, "0 dispatches on rate_limited");

    // "always" still requires explicit confirmation during cooldown.
    h.sendPropose(frame, "burst-always", "reset_scores", {});
    await flushMicrotasks();
    assert.strictEqual(h.ids["authored-review-bar"].hidden, false, "always must still require confirmation");
    assert.strictEqual(h.ids["authored-review-skip-input"].hidden, true);
    h.ids["authored-review-cancel-btn"].click();
    await flushMicrotasks();

    // Skipped "default" during cooldown retains prompt fallback and clears skip choices.
    h.sendPropose(frame, "burst-11-default", "new_game", {});
    await flushMicrotasks();
    assert.strictEqual(h.ids["authored-review-bar"].hidden, false, "skipped default must fall back to confirmation prompt");
    assert.strictEqual(h.ids["authored-skip-banner"].hidden, true, "prompt fallback on skipped default must clear skipConfirmationByAction");
    assert.strictEqual(h.toolCalls.filter((c) => c.name === "app_action").length, baselineActions + 10);
    h.ids["authored-review-cancel-btn"].click();
    await flushMicrotasks();

    // Advance past 60 s so capacity returns: 0 automatic replay, fresh click dispatches once.
    h.advanceTime(61000);
    await flushMicrotasks();
    assert.strictEqual(h.toolCalls.filter((c) => c.name === "app_action").length, baselineActions + 10, "must never auto-replay after cooldown");
    h.sendPropose(frame, "burst-after-cooldown", "make_move", { cell: 2 });
    await flushMicrotasks();
    assert.strictEqual(h.ids["authored-review-bar"].hidden, true, "fresh none click after cooldown must dispatch immediately");
    assert.strictEqual(h.toolCalls.filter((c) => c.name === "app_action").length, baselineActions + 11);
  }

  // =========================================================================
  // 5b. Mixed prompt-free burst in typed-app (<scion-typed-app-card>):
  //     5 skipped "default" + 5 "none" -> 11th "none" rate-limited with
  //     preserved skips and 0 prompts/dispatches; skipped "default" prompts
  //     and clears skips; fresh "none" click after 60 s dispatches once.
  // =========================================================================
  {
    let actionSeq = 0;
    const actionByReqId = Object.create(null);
    const h = makeHarness((name, args) => {
      if (name === "app_load") {
        return makeAppLoadResult(defaultPolicyActions(), { nowMs: h.now(), authored: false });
      }
      if (name === "app_action") {
        actionSeq++;
        const reqId = "req-tburst-" + actionSeq;
        actionByReqId[reqId] = args.action;
        return makeActionAccepted(reqId, args.action, h.now());
      }
      if (name === "app_wait") {
        return makeWaitCompleted(args.request_id, actionByReqId[args.request_id] || "make_move");
      }
      throw new Error("unexpected tool " + name);
    });

    h.launchApp("art-typed-burst", 1, "Typed Burst");
    await flushMicrotasks();
    const typedCard = h.ids["interactive-mount"].children[0];
    assert(typedCard && typedCard.tagName === "SCION-TYPED-APP-CARD");

    // Enable skip on "new_game".
    typedCard.dispatchEvent(new FakeCustomEvent("scion-app-run", { detail: { action: "new_game", input: {} } }));
    await flushMicrotasks();
    typedCard.dispatchEvent(new FakeCustomEvent("scion-app-confirm", { detail: { skipConfirmation: true } }));
    await flushMicrotasks();
    assert.strictEqual(typedCard.model.skipConfirmationByAction["new_game"], true);
    const baseline = h.toolCalls.filter((c) => c.name === "app_action").length;
    assert.strictEqual(baseline, 1);

    // 5 skipped "default" + 5 "none".
    for (let i = 1; i <= 5; i++) {
      h.advanceTime(1000);
      typedCard.dispatchEvent(new FakeCustomEvent("scion-app-run", { detail: { action: "new_game", input: {} } }));
      await flushMicrotasks();
      assert.strictEqual(typedCard.model.reviewOpen, false);
    }
    for (let i = 1; i <= 5; i++) {
      h.advanceTime(1000);
      typedCard.dispatchEvent(new FakeCustomEvent("scion-app-run", { detail: { action: "make_move", input: { cell: i % 9 } } }));
      await flushMicrotasks();
      assert.strictEqual(typedCard.model.reviewOpen, false);
    }
    assert.strictEqual(h.toolCalls.filter((c) => c.name === "app_action").length, baseline + 10);

    // 11th "none" -> rate-limited, no prompt, no dispatch, skip preserved, cooldown visible.
    h.advanceTime(1000);
    typedCard.dispatchEvent(new FakeCustomEvent("scion-app-run", { detail: { action: "make_move", input: { cell: 0 } } }));
    await flushMicrotasks();
    assert.strictEqual(typedCard.model.reviewOpen, false, "typed-app 11th none must not open review");
    assert.strictEqual(typedCard.model.skipConfirmationByAction["new_game"], true, "typed-app rate-limited none must preserve skips");
    assert(/rate-limited/i.test(typedCard.model.statusMessage), "typed-app expected visible cooldown notice");
    assert.strictEqual(h.toolCalls.filter((c) => c.name === "app_action").length, baseline + 10);

    // Skipped "default" -> prompt fallback and clears skips.
    typedCard.dispatchEvent(new FakeCustomEvent("scion-app-run", { detail: { action: "new_game", input: {} } }));
    await flushMicrotasks();
    assert.strictEqual(typedCard.model.reviewOpen, true, "typed-app skipped default must prompt on burst");
    assert.strictEqual(typedCard.model.skipConfirmationByAction["new_game"], undefined, "typed-app prompt fallback must clear skips");
    typedCard.dispatchEvent(new FakeCustomEvent("scion-app-cancel"));
    await flushMicrotasks();

    // Advance past 60 s -> 0 auto-replay, fresh click dispatches once.
    h.advanceTime(61000);
    await flushMicrotasks();
    assert.strictEqual(h.toolCalls.filter((c) => c.name === "app_action").length, baseline + 10);
    typedCard.dispatchEvent(new FakeCustomEvent("scion-app-run", { detail: { action: "make_move", input: { cell: 3 } } }));
    await flushMicrotasks();
    assert.strictEqual(typedCard.model.reviewOpen, false);
    assert.strictEqual(h.toolCalls.filter((c) => c.name === "app_action").length, baseline + 11);
  }

  // =========================================================================
  // 6. Status-check card (<scion-status-check-card>) allowSkipConfirmation
  //    and per-action confirmation policy enforcement ("always" and "none").
  // =========================================================================
  {
    let actionSeq = 0;
    const h = makeHarness((name, args) => {
      if (name === "app_load") {
        return makeAppLoadResult(
          [
            {
              name: "checkOwner",
              label: "Check owner",
              mode: "typed",
              confirmation: "always",
              input: {},
              output: { ok: { kind: "boolean" } },
            },
          ],
          { nowMs: h.now(), authored: false }
        );
      }
      if (name === "app_action") {
        actionSeq++;
        return makeActionAccepted("req-sc-" + actionSeq, args.action, h.now());
      }
      if (name === "app_wait") {
        return makeWaitCompleted(args.request_id, "checkOwner");
      }
      throw new Error("unexpected tool " + name);
    });

    h.launchApp("art-sc-always", 1, "Status Check");
    await flushMicrotasks();
    const scCard = h.ids["interactive-mount"].children[0];
    assert(scCard && scCard.tagName === "SCION-STATUS-CHECK-CARD");
    assert.strictEqual(scCard._lastRawModel.allowSkipConfirmation, false, "allowSkipConfirmation must be false for confirmation:always");

    scCard.dispatchEvent(new FakeCustomEvent("scion-check-run"));
    await flushMicrotasks();
    assert.strictEqual(scCard.model.reviewOpen, true);

    scCard.dispatchEvent(new FakeCustomEvent("scion-check-confirm", {
      detail: { skipConfirmation: true },
    }));
    await flushMicrotasks();
    assert.strictEqual(scCard.model.skipConfirmationActive, false, "skipConfirmationActive must never be enabled for confirmation:always");
    assert.strictEqual(h.toolCalls.filter((c) => c.name === "app_action").length, 1);

    // Second run still opens review.
    scCard.dispatchEvent(new FakeCustomEvent("scion-check-run"));
    await flushMicrotasks();
    assert.strictEqual(scCard.model.reviewOpen, true);
  }

  {
    let actionSeq = 0;
    const h = makeHarness((name, args) => {
      if (name === "app_load") {
        return makeAppLoadResult(
          [
            {
              name: "checkOwner",
              label: "Check owner",
              mode: "typed",
              confirmation: "none",
              input: {},
              output: { ok: { kind: "boolean" } },
            },
          ],
          { nowMs: h.now(), authored: false }
        );
      }
      if (name === "app_action") {
        actionSeq++;
        return makeActionAccepted("req-sc-none-" + actionSeq, args.action, h.now());
      }
      if (name === "app_wait") {
        return makeWaitCompleted(args.request_id, "checkOwner");
      }
      throw new Error("unexpected tool " + name);
    });

    h.launchApp("art-sc-none", 1, "Status Check None");
    await flushMicrotasks();
    const scCard = h.ids["interactive-mount"].children[0];
    assert(scCard && scCard.tagName === "SCION-STATUS-CHECK-CARD");
    assert.strictEqual(scCard._lastRawModel.allowSkipConfirmation, true);

    scCard.dispatchEvent(new FakeCustomEvent("scion-check-run"));
    await flushMicrotasks();
    assert.strictEqual(scCard.model.reviewOpen, false, "status-check confirmation:none must execute immediately");
    assert.strictEqual(h.toolCalls.filter((c) => c.name === "app_action").length, 1);

    // 9 more rapid dispatches (total 10 in 60 s), then 11th is rate-limited with no prompt/dispatch.
    for (let i = 2; i <= 10; i++) {
      h.advanceTime(1000);
      scCard.dispatchEvent(new FakeCustomEvent("scion-check-run"));
      await flushMicrotasks();
      assert.strictEqual(scCard.model.reviewOpen, false);
    }
    assert.strictEqual(h.toolCalls.filter((c) => c.name === "app_action").length, 10);

    h.advanceTime(1000);
    scCard.dispatchEvent(new FakeCustomEvent("scion-check-run"));
    await flushMicrotasks();
    assert.strictEqual(scCard.model.reviewOpen, false, "status-check 11th none must not open review");
    assert(/rate-limited/i.test(scCard.model.statusMessage), "status-check expected visible cooldown notice");
    assert.strictEqual(h.toolCalls.filter((c) => c.name === "app_action").length, 10);

    // After 60 s cooldown clears: 0 auto-replay, fresh click dispatches once.
    h.advanceTime(61000);
    await flushMicrotasks();
    assert.strictEqual(h.toolCalls.filter((c) => c.name === "app_action").length, 10);
    scCard.dispatchEvent(new FakeCustomEvent("scion-check-run"));
    await flushMicrotasks();
    assert.strictEqual(scCard.model.reviewOpen, false);
    assert.strictEqual(h.toolCalls.filter((c) => c.name === "app_action").length, 11);
  }

  console.log("ALL_CONFIRMATION_POLICY_TESTS_PASSED");
})().catch((err) => {
  console.error(err);
  process.exit(1);
});
`

	tmpDir := t.TempDir()
	harnessPath := filepath.Join(tmpDir, "confirmation_policy_test.js")
	if err := os.WriteFile(harnessPath, []byte(harness), 0600); err != nil {
		t.Fatalf("write harness: %v", err)
	}

	cmd := exec.Command(nodePath, harnessPath)
	cmd.Stdin = strings.NewReader(shellScript)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("node confirmation policy tests failed: %v\n%s", err, string(out))
	}
	if !strings.Contains(string(out), "ALL_CONFIRMATION_POLICY_TESTS_PASSED") {
		t.Fatalf("unexpected node output:\n%s", string(out))
	}
}

// TestMCPApps_AppLoadCapabilities_PerCallAndCachedViewer verifies that
// app_load forwards the recognized action_confirmation_v1 capability token
// strictly per call:
//  1. A capable caller sending ["action_confirmation_v1"] gets the token
//     forwarded on that call and receives an actionable binding for a
//     policy-bearing manifest.
//  2. A subsequent cached/unaware caller omitting capabilities on the SAME
//     MCP connection does NOT carry over support — the Hub request omits
//     "capabilities" completely and receives no actionable binding.
//  3. Empty or unrecognized capability lists omit "capabilities" completely,
//     remaining compatible with an older strict Hub JSON decoder.
func TestMCPApps_AppLoadCapabilities_PerCallAndCachedViewer(t *testing.T) {
	ctx := context.Background()
	artID := uuid.NewString()
	const adaToken = "tok-ada-caps"
	const fakeBinding = "hdr.payload-capable-binding.sig"

	var appsEnabled atomic.Bool
	appsEnabled.Store(true)
	var logBuf syncBuffer

	var mu sync.Mutex
	var recordedBodies []map[string]any
	var strictLegacyMode atomic.Bool

	fakeHub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+adaToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.URL.Path == "/api/v1/auth/me" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "user-ada", "email": "ada@example.com"})
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == "/api/v1/artifacts/"+artID+"/app/load" {
			raw, err := io.ReadAll(r.Body)
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			var body map[string]any
			if err := json.Unmarshal(raw, &body); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			mu.Lock()
			recordedBodies = append(recordedBodies, body)
			mu.Unlock()

			if strictLegacyMode.Load() {
				for k := range body {
					if k != "seq" && k != "mountId" && k != "surface" {
						w.WriteHeader(http.StatusBadRequest)
						_, _ = w.Write([]byte(`{"error":"unknown field"}`))
						return
					}
				}
			}

			hasConfirmCap := false
			if caps, ok := body["capabilities"].([]any); ok {
				for _, c := range caps {
					if s, ok := c.(string); ok && s == AppCapabilityActionConfirmationV1 {
						hasConfirmCap = true
					}
				}
			}

			resp := map[string]any{
				"seq":               1,
				"ownerDisplayName":  "Game Bot",
				"ownerAvailability": "available",
				"digest":            "sha256:policy-v1",
				"actions": []map[string]any{
					{
						"name":         "reset_scores",
						"label":        "Reset scores",
						"mode":         "typed",
						"confirmation": "always",
						"input":        map[string]any{},
						"output":       map[string]any{"ok": map[string]any{"kind": "boolean"}},
					},
				},
				"enabled": hasConfirmCap,
			}
			if hasConfirmCap {
				resp["binding"] = fakeBinding
				resp["expiresAt"] = time.Now().Add(5 * time.Minute).UTC().Format(time.RFC3339)
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(resp)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})

	ts := newAppUnitTestServer(t, &appsEnabled, fakeHub, &logBuf)
	sess := connectMCPAppClient(t, ctx, ts.URL+"/mcp", adaToken, true)

	// 1. Capable caller advertises action_confirmation_v1 (plus duplicate & unknown token).
	res1, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name: "app_load",
		Arguments: map[string]any{
			"artifact_id":  artID,
			"mount_id":     "m-capable",
			"capabilities": []string{AppCapabilityActionConfirmationV1, "unknown_cap", AppCapabilityActionConfirmationV1},
		},
	})
	if err != nil {
		t.Fatalf("app_load capable: %v", err)
	}
	if res1.IsError {
		t.Fatalf("app_load capable IsError: %+v", res1.Content)
	}
	meta1Bytes, _ := json.Marshal(res1.Meta[mcpAppMetaKey])
	var meta1 AppLoadResult
	if err := json.Unmarshal(meta1Bytes, &meta1); err != nil {
		t.Fatalf("unmarshal meta1: %v", err)
	}
	if !meta1.Enabled || meta1.Binding != fakeBinding {
		t.Fatalf("expected capable caller to receive actionable binding, got enabled=%t binding=%q", meta1.Enabled, meta1.Binding)
	}

	// 2. Immediately on the SAME connection, a cached/unaware viewer omits capabilities.
	//    Must NOT inherit action_confirmation_v1 from call 1!
	res2, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name: "app_load",
		Arguments: map[string]any{
			"artifact_id": artID,
			"mount_id":    "m-cached-old-shell",
		},
	})
	if err != nil {
		t.Fatalf("app_load cached viewer: %v", err)
	}
	if res2.IsError {
		t.Fatalf("app_load cached viewer IsError: %+v", res2.Content)
	}
	meta2Bytes, _ := json.Marshal(res2.Meta[mcpAppMetaKey])
	var meta2 AppLoadResult
	if err := json.Unmarshal(meta2Bytes, &meta2); err != nil {
		t.Fatalf("unmarshal meta2: %v", err)
	}
	if meta2.Enabled || meta2.Binding != "" {
		t.Fatalf("cached/unaware viewer must NOT receive actionable binding, got enabled=%t binding=%q", meta2.Enabled, meta2.Binding)
	}

	// 3. Old strict Hub decoder (rejecting unknown keys) still accepts absent,
	//    empty, and unrecognized-only capabilities because the adapter omits the key.
	strictLegacyMode.Store(true)
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"absent", map[string]any{"artifact_id": artID, "mount_id": "m-legacy-absent"}},
		{"empty", map[string]any{"artifact_id": artID, "mount_id": "m-legacy-empty", "capabilities": []string{}}},
		{"unrecognized", map[string]any{"artifact_id": artID, "mount_id": "m-legacy-unknown", "capabilities": []string{"other_cap", ""}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := sess.CallTool(ctx, &mcp.CallToolParams{
				Name:      "app_load",
				Arguments: tc.args,
			})
			if err != nil {
				t.Fatalf("app_load(%s): %v", tc.name, err)
			}
			if res.IsError {
				t.Fatalf("app_load(%s) rejected by strict legacy decoder: %+v", tc.name, res.Content)
			}
		})
	}

	mu.Lock()
	defer mu.Unlock()
	if len(recordedBodies) != 5 {
		t.Fatalf("expected 5 Hub /app/load calls, got %d", len(recordedBodies))
	}
	// Call 1: deduped recognized token only.
	caps1, ok := recordedBodies[0]["capabilities"].([]any)
	if !ok || len(caps1) != 1 || caps1[0] != AppCapabilityActionConfirmationV1 {
		t.Fatalf("call 1 capabilities = %#v, want [%q]", recordedBodies[0]["capabilities"], AppCapabilityActionConfirmationV1)
	}
	// Calls 2..5: "capabilities" key must be completely absent on the wire.
	for i := 1; i < len(recordedBodies); i++ {
		if _, present := recordedBodies[i]["capabilities"]; present {
			t.Fatalf("call %d unexpectedly included capabilities key: %#v", i+1, recordedBodies[i])
		}
	}
}
