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
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestMCPApps_NoHardcodedAppLiteralsInShell(t *testing.T) {
	forbidden := []string{
		"todo",
		"add_task",
		"toggle_task",
		"refresh_list",
		"slot_01",
		"cac84b18",
	}
	sources := map[string]string{
		"scion-typed-app-card.js": embeddedTypedAppCardKitJS,
		"mcp-shell-adapter.js":    embeddedMCPShellAdapterJS,
	}
	for name, src := range sources {
		if len(src) == 0 {
			t.Fatalf("%s is empty", name)
		}
		lower := strings.ToLower(src)
		for _, lit := range forbidden {
			if strings.Contains(lower, lit) {
				t.Errorf("%s must not contain app-specific literal %q", name, lit)
			}
		}
	}
	if !strings.Contains(appShellHTML, embeddedTypedAppCardKitJS) {
		t.Fatal("appShellHTML does not embed scion-typed-app-card.js")
	}
	for _, wantCSS := range []string{
		"@media (prefers-color-scheme:dark)",
		`:root[data-theme="dark"]`,
		"--scion-primary:#1d4ed8",
		"background:var(--scion-primary,#1d4ed8)",
		"@media (max-width:420px)",
		"overflow-wrap:anywhere",
		":focus-visible",
	} {
		if !strings.Contains(appShellHTML, wantCSS) {
			t.Errorf("appShellHTML missing accessible styling token/rule %q", wantCSS)
		}
	}
}

func TestMCPApps_AppLoadStateSnapshotProjection(t *testing.T) {
	ctx := context.Background()
	artID := uuid.NewString()

	cases := []struct {
		name             string
		hubResp          map[string]any
		wantStateScope   string
		wantStateJSON    string
		wantStateRev     int
		secretStateValue string
	}{
		{
			name: "shared_flat_state_projected_in_private_meta_only",
			hubResp: map[string]any{
				"seq":               2,
				"enabled":           true,
				"ownerDisplayName":  "App Owner",
				"ownerAvailability": "available",
				"digest":            "sha256:deadbeef",
				"binding":           "ab1.payload.sig",
				"expiresAt":         "2030-01-01T00:00:00Z",
				"actions": []map[string]any{
					{
						"name":   "create_item",
						"label":  "Create item",
						"mode":   "typed",
						"input":  map[string]any{"title": map[string]any{"kind": "string", "type": "string", "maxLength": 120}},
						"output": map[string]any{"item_id": map[string]any{"kind": "integer", "type": "integer", "minimum": 1}},
					},
				},
				"stateScope":    "shared",
				"state":         map[string]any{"row_01_id": 7, "row_01_title": "PrivateSecretItem", "row_01_done": false, "total_count": 0},
				"stateRevision": 4,
				"canModify":     true,
			},
			wantStateScope:   "shared",
			wantStateJSON:    `{"row_01_done":false,"row_01_id":7,"row_01_title":"PrivateSecretItem","total_count":0}`,
			wantStateRev:     4,
			secretStateValue: "PrivateSecretItem",
		},
		{
			name: "shared_declared_without_snapshot_row",
			hubResp: map[string]any{
				"seq":               2,
				"enabled":           true,
				"ownerDisplayName":  "App Owner",
				"ownerAvailability": "available",
				"digest":            "sha256:deadbeef",
				"binding":           "ab1.payload.sig",
				"expiresAt":         "2030-01-01T00:00:00Z",
				"actions":           []map[string]any{},
				"stateScope":        "shared",
			},
			wantStateScope: "shared",
			wantStateJSON:  "",
			wantStateRev:   0,
		},
		{
			name: "viewer_scoped_state_omitted",
			hubResp: map[string]any{
				"seq":               2,
				"enabled":           true,
				"ownerDisplayName":  "App Owner",
				"ownerAvailability": "available",
				"digest":            "sha256:deadbeef",
				"binding":           "ab1.payload.sig",
				"expiresAt":         "2030-01-01T00:00:00Z",
				"actions":           []map[string]any{},
				"stateScope":        "viewer",
				"state":             map[string]any{"note": "ViewerOnlySecret"},
				"stateRevision":     3,
			},
			wantStateScope:   "",
			wantStateJSON:    "",
			wantStateRev:     0,
			secretStateValue: "ViewerOnlySecret",
		},
		{
			name: "unbound_payload_omits_state",
			hubResp: map[string]any{
				"seq":               2,
				"enabled":           true,
				"ownerDisplayName":  "App Owner",
				"ownerAvailability": "available",
				"digest":            "sha256:deadbeef",
				"binding":           "",
				"actions":           []map[string]any{},
				"stateScope":        "shared",
				"state":             map[string]any{"label": "UnboundSecret"},
				"stateRevision":     2,
			},
			wantStateScope:   "",
			wantStateJSON:    "",
			wantStateRev:     0,
			secretStateValue: "UnboundSecret",
		},
		{
			name: "nested_state_object_rejected_fail_closed",
			hubResp: map[string]any{
				"seq":               2,
				"enabled":           true,
				"ownerDisplayName":  "App Owner",
				"ownerAvailability": "available",
				"digest":            "sha256:deadbeef",
				"binding":           "ab1.payload.sig",
				"expiresAt":         "2030-01-01T00:00:00Z",
				"actions":           []map[string]any{},
				"stateScope":        "shared",
				"state":             map[string]any{"nested": map[string]any{"bad": true}},
				"stateRevision":     2,
			},
			wantStateScope: "shared",
			wantStateJSON:  "",
			wantStateRev:   0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fakeHub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api/v1/auth/me":
					_ = json.NewEncoder(w).Encode(map[string]any{"id": "user-ada", "email": "ada@example.com"})
				case "/api/v1/artifacts/" + artID + "/app/load":
					_ = json.NewEncoder(w).Encode(tc.hubResp)
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			})

			backend := NewBackend(BackendOptions{
				HubBaseURL: "http://in-process",
				Transport:  &InProcessTransport{Handler: fakeHub},
				ExperimentChecker: func(_ context.Context, _ Credential, name string) (bool, error) {
					return name == experiments.MCPServer || name == experiments.ArtifactsApps, nil
				},
				DisableTransportAuth: true,
			})
			srv, err := New(Options{
				PublicURL:  "https://hub.example.com/mcp",
				WebBaseURL: "https://hub.example.com",
				Backend:    backend,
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
			res, err := sess.CallTool(ctx, &mcp.CallToolParams{
				Name: "app_load",
				Arguments: map[string]any{
					"artifact_id": artID,
					"seq":         2,
					"mount_id":    uuid.NewString(),
				},
			})
			if err != nil || res.IsError {
				t.Fatalf("app_load: err=%v res=%+v", err, res)
			}

			// Model-visible Content and StructuredContent must NEVER contain state snapshot, stateScope, stateRevision, or canModify.
			text := res.Content[0].(*mcp.TextContent).Text
			scBytes, _ := json.Marshal(res.StructuredContent)
			for _, forbidden := range []string{"stateScope", "stateRevision", "canModify", "PrivateSecretItem", "ViewerOnlySecret", "UnboundSecret"} {
				if strings.Contains(text, forbidden) {
					t.Errorf("app_load model text leaked %q: %s", forbidden, text)
				}
				if strings.Contains(string(scBytes), forbidden) {
					t.Errorf("app_load StructuredContent leaked %q: %s", forbidden, string(scBytes))
				}
			}

			metaBytes, err := json.Marshal(res.Meta[mcpAppMetaKey])
			if err != nil {
				t.Fatalf("marshal meta: %v", err)
			}
			if strings.Contains(string(metaBytes), "canModify") {
				t.Errorf("app_load _meta must not forward write hint canModify: %s", string(metaBytes))
			}

			var loaded AppLoadResult
			if err := json.Unmarshal(metaBytes, &loaded); err != nil {
				t.Fatalf("unmarshal AppLoadResult: %v", err)
			}
			if loaded.StateScope != tc.wantStateScope {
				t.Errorf("StateScope = %q, want %q", loaded.StateScope, tc.wantStateScope)
			}
			if loaded.StateRevision != tc.wantStateRev {
				t.Errorf("StateRevision = %d, want %d", loaded.StateRevision, tc.wantStateRev)
			}
			if string(loaded.State) != tc.wantStateJSON {
				t.Errorf("State = %s, want %s", string(loaded.State), tc.wantStateJSON)
			}
		})
	}
}

func TestMCPApps_OpenAppCopyDistinguishesEligibleVsPreview(t *testing.T) {
	ctx := context.Background()
	artID := uuid.NewString()
	fakeHub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/auth/me":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "user-ada", "email": "ada@example.com"})
		case "/api/v1/artifacts/" + artID:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"artifact": map[string]any{
					"id":         artID,
					"title":      "Typed Tracker",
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

	backend := NewBackend(BackendOptions{
		HubBaseURL: "http://in-process",
		Transport:  &InProcessTransport{Handler: fakeHub},
		ExperimentChecker: func(_ context.Context, _ Credential, name string) (bool, error) {
			return name == experiments.MCPServer || name == experiments.ArtifactsApps, nil
		},
		DisableTransportAuth: true,
	})
	srv, err := New(Options{
		PublicURL:  "https://hub.example.com/mcp",
		WebBaseURL: "https://hub.example.com",
		Backend:    backend,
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
	res, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "open_app",
		Arguments: map[string]any{"artifact_id": artID},
	})
	if err != nil || res.IsError {
		t.Fatalf("open_app: err=%v res=%+v", err, res)
	}
	text := res.Content[0].(*mcp.TextContent).Text
	if strings.Contains(strings.ToLower(text), "interactive controls are only in scion web") {
		t.Errorf("eligible open_app must not claim interactive controls are only in Scion Web: %q", text)
	}
	if !strings.Contains(strings.ToLower(text), "inline") {
		t.Errorf("eligible open_app should mention inline typed controls: %q", text)
	}
}

func TestMCPApps_TypedControls_ToDoAndUnrelatedManifest_Node(t *testing.T) {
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
  allText() {
    let s = this.textContent || "";
    for (const c of this.children) s += " " + c.allText();
    if (this.shadowRoot) s += " " + this.shadowRoot.allText();
    return s;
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
bodyEl.scrollWidth = 640;
bodyEl.scrollHeight = 420;
bodyEl.getBoundingClientRect = () => ({ width: 640, height: 420 });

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
    el.tagName = tag.toUpperCase();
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
function toolCalls(name) {
  return posted.filter((m) => m.method === "tools/call" && (!name || m.params.name === name));
}

(async () => {
  // Handshake
  await flush();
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

  // =========================================================================
  // PART 1: To-Do-shaped manifest (slot_01..12_{id,title,done}, add_task, toggle_task, refresh_list)
  // =========================================================================
  const todoActions = [
    {
      name: "add_task",
      label: "Add task",
      mode: "typed",
      input: { title: { kind: "string", type: "string", maxLength: 120 } },
      output: {
        task_id: { kind: "integer", type: "integer", minimum: 1 },
        task_count: { kind: "integer", type: "integer", minimum: 0 }
      }
    },
    {
      name: "toggle_task",
      label: "Toggle task",
      mode: "typed",
      input: { task_id: { kind: "integer", type: "integer", minimum: 1 } },
      output: {
        task_id: { kind: "integer", type: "integer", minimum: 1 },
        done: { kind: "boolean", type: "boolean" }
      }
    },
    {
      name: "refresh_list",
      label: "Refresh list",
      mode: "typed",
      input: {},
      output: {
        task_count: { kind: "integer", type: "integer", minimum: 0 },
        done_count: { kind: "integer", type: "integer", minimum: 0 }
      }
    }
  ];

  function makeTodoState(tasks) {
    const st = { task_count: tasks.length, done_count: tasks.filter((t) => t.done).length };
    for (let i = 1; i <= 12; i++) {
      const idx = i < 10 ? "0" + i : String(i);
      const t = tasks[i - 1] || { id: 0, title: "", done: false };
      st["slot_" + idx + "_id"] = t.id;
      st["slot_" + idx + "_title"] = t.title;
      st["slot_" + idx + "_done"] = t.done;
    }
    return st;
  }

  dispatchMsg({
    jsonrpc: "2.0",
    method: "ui/notifications/tool-result",
    params: {
      structuredContent: {
        artifact_id: "art-todo",
        title: "Team Checklist",
        seq: 2,
        web_url: "https://hub.example.com/projects/p1/artifacts/art-todo/v/2"
      },
      _meta: { "scion/app": { interactiveEligible: true } }
    }
  });
  await flush();

  const todoLoad1 = toolCalls("app_load").pop();
  assert.ok(todoLoad1, "expected initial app_load");
  assert.strictEqual(todoLoad1.params.arguments.seq, 2);

  const initialTasks = [
    { id: 101, title: "Write spec", done: true },
    { id: 102, title: "Build controls", done: false }
  ];
  dispatchMsg({
    jsonrpc: "2.0",
    id: todoLoad1.id,
    result: {
      _meta: {
        "scion/app": {
          seq: 2,
          enabled: true,
          ownerDisplayName: "Checklist Owner",
          ownerAvailability: "available",
          digest: "sha256:todo-v2",
          binding: "ab1.todo.sig1",
          expiresAt: new Date(Date.now() + 300000).toISOString(),
          actions: todoActions,
          stateScope: "shared",
          state: makeTodoState(initialTasks),
          stateRevision: 4
        }
      }
    }
  });
  await flush();

  assert.strictEqual(ids["interactive-mount"].hidden, false);
  assert.strictEqual(ids["preview-only-note"].hidden, true);
  const todoCard = ids["interactive-mount"].children[0];
  assert.strictEqual(todoCard.tagName, "SCION-TYPED-APP-CARD");

  // Verify grouped rows sorted numerically 1..12, zero and false visible.
  const rows = todoCard.findAll((n) => n.getAttribute("data-state-row-index") !== null);
  assert.strictEqual(rows.length, 12, "all 12 slot rows rendered");
  assert.strictEqual(rows[0].getAttribute("data-state-row-index"), "1");
  assert.strictEqual(rows[11].getAttribute("data-state-row-index"), "12");
  assert.ok(todoCard.allText().includes("Write spec"));
  assert.ok(todoCard.allText().includes("false"));
  assert.ok(todoCard.allText().includes("0"));

  // Select add_task, type title, open review, click Cancel -> ZERO app_action calls.
  todoCard.find((n) => n.getAttribute("data-kit-select-action") === "add_task").dispatchEvent({ type: "click" });
  const titleInput = todoCard.find((n) => n.getAttribute("data-kit-field-input") === "title");
  titleInput.value = "Verify generic shell";
  titleInput.dispatchEvent({ type: "input" });
  todoCard.find((n) => n.getAttribute("data-kit-action") === "run").dispatchEvent({ type: "click" });
  assert.ok(todoCard.find((n) => n.getAttribute("data-kit-review") === "true"), "review must open");
  todoCard.find((n) => n.getAttribute("data-kit-action") === "cancel").dispatchEvent({ type: "click" });
  await flush();
  assert.strictEqual(toolCalls("app_action").length, 0, "Cancel must send zero app_action calls");

  // Now Review -> Confirm add_task -> exactly 1 app_action.
  todoCard.find((n) => n.getAttribute("data-kit-action") === "run").dispatchEvent({ type: "click" });
  todoCard.find((n) => n.getAttribute("data-kit-action") === "confirm").dispatchEvent({ type: "click" });
  await flush();
  assert.strictEqual(toolCalls("app_action").length, 1, "Confirm must send exactly one app_action");
  const addCall = toolCalls("app_action")[0];
  assert.strictEqual(addCall.params.arguments.action, "add_task");
  assert.strictEqual(JSON.stringify(addCall.params.arguments.input), JSON.stringify({ title: "Verify generic shell" }));

  // Accept + complete add_task with task_id=42 -> triggers read-only app_load reload (NO refresh_list!).
  dispatchMsg({
    jsonrpc: "2.0",
    id: addCall.id,
    result: { _meta: { "scion/app": { id: "req-add", seq: 2, state: "queued", revision: 1, deadline: new Date(Date.now() + 60000).toISOString() } } }
  });
  await flush();
  const waitAdd = toolCalls("app_wait").pop();
  dispatchMsg({
    jsonrpc: "2.0",
    id: waitAdd.id,
    result: { _meta: { "scion/app": { id: "req-add", seq: 2, action: "add_task", state: "completed", revision: 2, result: { task_id: 42, task_count: 3 } } } }
  });
  await flush();

  // Verify NO refresh_list was called automatically, and a read-only app_load WAS called!
  assert.strictEqual(toolCalls("app_action").length, 1, "must not auto-invoke refresh_list");
  assert.strictEqual(toolCalls("app_load").length, 2, "must trigger read-only app_load reload after completion");

  const updatedTasks = [...initialTasks, { id: 42, title: "Verify generic shell", done: false }];
  dispatchMsg({
    jsonrpc: "2.0",
    id: toolCalls("app_load")[1].id,
    result: {
      _meta: {
        "scion/app": {
          seq: 2,
          enabled: true,
          ownerDisplayName: "Checklist Owner",
          ownerAvailability: "available",
          digest: "sha256:todo-v2",
          binding: "ab1.todo.sig2",
          expiresAt: new Date(Date.now() + 300000).toISOString(),
          actions: todoActions,
          stateScope: "shared",
          state: makeTodoState(updatedTasks),
          stateRevision: 5
        }
      }
    }
  });
  await flush();

  // Select toggle_task, then click integer chip for task_id=42 (row 3 -> slot_03_id).
  // Must preserve identifier 42 (NOT position 3), show Source: slot_03_id, and NOT auto-submit!
  todoCard.find((n) => n.getAttribute("data-kit-select-action") === "toggle_task").dispatchEvent({ type: "click" });
  const chip42 = todoCard.find((n) => n.getAttribute("data-kit-pick-int") === "true" && n.getAttribute("data-pick-value") === "42");
  assert.ok(chip42, "expected clickable integer chip for task_id=42");
  chip42.dispatchEvent({ type: "click" });
  await flush();
  assert.strictEqual(toolCalls("app_action").length, 1, "picking an integer must never submit");
  const srcEl = todoCard.find((n) => n.getAttribute("data-kit-field-source") === "task_id");
  assert.ok(srcEl && srcEl.textContent.includes("slot_03_id"), "must show source attribution slot_03_id");

  // Confirm toggle_task -> sends { task_id: 42 } with rotated binding ab1.todo.sig2!
  todoCard.find((n) => n.getAttribute("data-kit-action") === "run").dispatchEvent({ type: "click" });
  todoCard.find((n) => n.getAttribute("data-kit-action") === "confirm").dispatchEvent({ type: "click" });
  await flush();
  assert.strictEqual(toolCalls("app_action").length, 2);
  const toggleCall = toolCalls("app_action")[1];
  assert.strictEqual(toggleCall.params.arguments.action, "toggle_task");
  assert.strictEqual(JSON.stringify(toggleCall.params.arguments.input), JSON.stringify({ task_id: 42 }));
  assert.strictEqual(toggleCall.params.arguments.binding, "ab1.todo.sig2", "must use atomically replaced binding");

  // Complete toggle_task, but reload returns stale revision 5 first -> must show pending_sync separately!
  dispatchMsg({
    jsonrpc: "2.0",
    id: toggleCall.id,
    result: { _meta: { "scion/app": { id: "req-tog", seq: 2, state: "queued", revision: 1, deadline: new Date(Date.now() + 60000).toISOString() } } }
  });
  await flush();
  dispatchMsg({
    jsonrpc: "2.0",
    id: toolCalls("app_wait").pop().id,
    result: { _meta: { "scion/app": { id: "req-tog", seq: 2, action: "toggle_task", state: "completed", revision: 2, result: { task_id: 42, done: true } } } }
  });
  await flush();
  dispatchMsg({
    jsonrpc: "2.0",
    id: toolCalls("app_load").pop().id,
    result: {
      _meta: {
        "scion/app": {
          seq: 2,
          enabled: true,
          ownerDisplayName: "Checklist Owner",
          ownerAvailability: "available",
          digest: "sha256:todo-v2",
          binding: "ab1.todo.sig3",
          expiresAt: new Date(Date.now() + 300000).toISOString(),
          actions: todoActions,
          stateScope: "shared",
          state: makeTodoState(updatedTasks),
          stateRevision: 5
        }
      }
    }
  });
  await flush();
  assert.ok(todoCard.find((n) => n.getAttribute("data-kit-sync-status") === "pending_sync"), "must show pending_sync when state revision has not advanced");

  // Manual Reload state with regressing revision 4 must NOT regress snapshot revision!
  todoCard.find((n) => n.getAttribute("data-kit-action") === "reload-state").dispatchEvent({ type: "click" });
  await flush();
  dispatchMsg({
    jsonrpc: "2.0",
    id: toolCalls("app_load").pop().id,
    result: {
      _meta: {
        "scion/app": {
          seq: 2,
          enabled: true,
          ownerDisplayName: "Checklist Owner",
          ownerAvailability: "available",
          digest: "sha256:todo-v2",
          binding: "ab1.todo.sig4",
          expiresAt: new Date(Date.now() + 300000).toISOString(),
          actions: todoActions,
          stateScope: "shared",
          state: makeTodoState(initialTasks),
          stateRevision: 4
        }
      }
    }
  });
  await flush();
  assert.strictEqual(todoCard.model.stateRevision, 5, "must never regress snapshot revision");

  // =========================================================================
  // PART 2: Unrelated manifest with renamed keys/actions (proves zero hardcoding)
  // =========================================================================
  const customActions = [
    {
      name: "register_record",
      label: "Register record",
      mode: "typed",
      input: {
        name: { kind: "string", type: "string", maxLength: 20 },
        severity: { kind: "enum", enum: ["low", "high"] },
        urgent: { kind: "boolean", type: "boolean" }
      },
      output: {
        record_ref: { kind: "integer", type: "integer", minimum: 1 },
        accepted: { kind: "boolean", type: "boolean" }
      }
    },
    {
      name: "flip_flag",
      label: "Flip flag",
      mode: "typed",
      input: {
        ref_code: { kind: "integer", type: "integer", minimum: 10, maximum: 999 },
        flag: { kind: "boolean", type: "boolean" }
      },
      output: {
        ref_code: { kind: "integer", type: "integer", minimum: 10 },
        active: { kind: "boolean", type: "boolean" }
      }
    }
  ];

  const customState = {
    entry_1_ref: 55,
    entry_1_label: "Alpha",
    entry_1_active: true,
    entry_2_ref: 77,
    entry_2_label: "Beta",
    entry_2_active: false,
    total_open: 0,
    archived: false,
    a_1_b_2_c: "ambiguous-exact-key"
  };

  const actionsBeforeCustom = toolCalls("app_action").length;
  dispatchMsg({
    jsonrpc: "2.0",
    method: "ui/notifications/tool-result",
    params: {
      structuredContent: {
        artifact_id: "art-custom",
        title: "Incident Registry",
        seq: 3,
        web_url: "https://hub.example.com/projects/p2/artifacts/art-custom/v/3"
      },
      _meta: { "scion/app": { interactiveEligible: true } }
    }
  });
  await flush();

  dispatchMsg({
    jsonrpc: "2.0",
    id: toolCalls("app_load").pop().id,
    result: {
      _meta: {
        "scion/app": {
          seq: 3,
          enabled: true,
          ownerDisplayName: "Registry Owner",
          ownerAvailability: "available",
          digest: "sha256:custom-v3",
          binding: "ab1.custom.sig1",
          expiresAt: new Date(Date.now() + 300000).toISOString(),
          actions: customActions,
          stateScope: "shared",
          state: customState,
          stateRevision: 1
        }
      }
    }
  });
  await flush();

  const customCard = ids["interactive-mount"].children[0];
  assert.strictEqual(customCard.tagName, "SCION-TYPED-APP-CARD");
  assert.ok(customCard.find((n) => n.getAttribute("data-kit-state-group") === "entry"), "must group entry_* rows");
  assert.ok(customCard.allText().includes("a_1_b_2_c"), "ambiguous key must render with exact flat key");
  assert.ok(customCard.allText().includes("ambiguous-exact-key"));

  // Click integer chip 77 BEFORE selecting any action -> must NOT guess an action or submit!
  const chip77 = customCard.find((n) => n.getAttribute("data-kit-pick-int") === "true" && n.getAttribute("data-pick-value") === "77");
  chip77.dispatchEvent({ type: "click" });
  await flush();
  assert.strictEqual(toolCalls("app_action").length, actionsBeforeCustom, "picking integer before selecting action must not submit");
  assert.strictEqual(customCard.find((n) => n.getAttribute("data-kit-action-form") !== null), null, "must not auto-select an action");

  // Select register_record, try invalid input (too long string + missing enum) -> client validation blocks submit!
  customCard.find((n) => n.getAttribute("data-kit-select-action") === "register_record").dispatchEvent({ type: "click" });
  const nameIn = customCard.find((n) => n.getAttribute("data-kit-field-input") === "name");
  nameIn.value = "this-string-is-way-too-long-for-maxlength-20";
  nameIn.dispatchEvent({ type: "input" });
  customCard.find((n) => n.getAttribute("data-kit-action") === "run").dispatchEvent({ type: "click" });
  assert.ok(customCard.find((n) => n.getAttribute("data-kit-validation-error") === "true"), "invalid input must show validation error");
  assert.strictEqual(toolCalls("app_action").length, actionsBeforeCustom, "invalid input must not submit");

  // Fix input, confirm with skipConfirmation checked -> scoped ONLY to register_record!
  nameIn.value = "Outage";
  nameIn.dispatchEvent({ type: "input" });
  const sevSel = customCard.find((n) => n.getAttribute("data-kit-field-input") === "severity");
  sevSel.value = "high";
  sevSel.dispatchEvent({ type: "change" });
  const urgCb = customCard.find((n) => n.getAttribute("data-kit-field-input") === "urgent");
  urgCb.checked = true;
  urgCb.dispatchEvent({ type: "change" });
  customCard.find((n) => n.getAttribute("data-kit-action") === "run").dispatchEvent({ type: "click" });
  const skipCb = customCard.find((n) => n.getAttribute("data-kit-skip-checkbox") === "true");
  skipCb.checked = true;
  skipCb.dispatchEvent({ type: "change" });
  customCard.find((n) => n.getAttribute("data-kit-action") === "confirm").dispatchEvent({ type: "click" });
  await flush();

  const regCall = toolCalls("app_action").pop();
  assert.strictEqual(regCall.params.arguments.action, "register_record");
  assert.strictEqual(JSON.stringify(regCall.params.arguments.input), JSON.stringify({ name: "Outage", severity: "high", urgent: true }));

  dispatchMsg({
    jsonrpc: "2.0",
    id: regCall.id,
    result: { _meta: { "scion/app": { id: "req-reg", seq: 3, state: "queued", revision: 1, deadline: new Date(Date.now() + 60000).toISOString() } } }
  });
  await flush();

  // Switch to flip_flag: skipConfirmation from register_record must NOT apply here!
  customCard.find((n) => n.getAttribute("data-kit-select-action") === "flip_flag").dispatchEvent({ type: "click" });
  customCard.find((n) => n.getAttribute("data-kit-apply-pick") === "ref_code").dispatchEvent({ type: "click" });
  customCard.find((n) => n.getAttribute("data-kit-action") === "run").dispatchEvent({ type: "click" });
  assert.ok(customCard.find((n) => n.getAttribute("data-kit-review") === "true"), "skipConfirmation must be isolated per action");

  // Confirm flip_flag -> simulate 429 rate limit -> fail closed, no retry!
  const before429 = toolCalls("app_action").length;
  customCard.find((n) => n.getAttribute("data-kit-action") === "confirm").dispatchEvent({ type: "click" });
  await flush();
  assert.strictEqual(toolCalls("app_action").length, before429 + 1);
  dispatchMsg({
    jsonrpc: "2.0",
    id: toolCalls("app_action").pop().id,
    result: { isError: true, content: [{ type: "text", text: "Hub returned 429 Too Many Requests" }] }
  });
  await flush();
  assert.strictEqual(toolCalls("app_action").length, before429 + 1, "must not auto-retry on 429");
  assert.strictEqual(customCard.model.phase, "failed");

  // Simulate 409 Conflict -> clears binding (fail closed, no retry).
  customCard.find((n) => n.getAttribute("data-kit-action") === "run").dispatchEvent({ type: "click" });
  customCard.find((n) => n.getAttribute("data-kit-action") === "confirm").dispatchEvent({ type: "click" });
  await flush();
  dispatchMsg({
    jsonrpc: "2.0",
    id: toolCalls("app_action").pop().id,
    result: { isError: true, content: [{ type: "text", text: "Hub returned 409 Conflict: app digest mismatch" }] }
  });
  await flush();
  assert.strictEqual(customCard.model.canRun, false, "409 conflict must invalidate binding and disable run");

  // Digest mismatch on manual reload -> fails closed!
  customCard.find((n) => n.getAttribute("data-kit-action") === "reload-state").dispatchEvent({ type: "click" });
  await flush();
  dispatchMsg({
    jsonrpc: "2.0",
    id: toolCalls("app_load").pop().id,
    result: {
      _meta: {
        "scion/app": {
          seq: 3,
          enabled: true,
          ownerDisplayName: "Registry Owner",
          ownerAvailability: "available",
          digest: "sha256:TAMPERED",
          binding: "ab1.custom.sig9",
          expiresAt: new Date(Date.now() + 300000).toISOString(),
          actions: customActions,
          stateScope: "shared",
          state: customState,
          stateRevision: 2
        }
      }
    }
  });
  await flush();
  assert.strictEqual(customCard.model.canRun, false, "digest mismatch must fail closed");
  assert.strictEqual(customCard.model.stateRevision, 1, "digest mismatch must not accept state");

  // Explicit recovery via app_recent_checks + Inspect (compatible actions only, no replay).
  const actionsBeforeRecover = toolCalls("app_action").length;
  customCard.find((n) => n.getAttribute("data-kit-action") === "refresh").dispatchEvent({ type: "click" });
  await flush();
  dispatchMsg({
    jsonrpc: "2.0",
    id: toolCalls("app_recent_checks").pop().id,
    result: {
      _meta: {
        "scion/app": {
          requests: [
            { id: "req-unknown", seq: 3, action: "undeclared_action", state: "completed", revision: 2, createdAt: "2026-12-26T20:02:00Z" },
            { id: "req-reg", seq: 3, action: "register_record", state: "completed", revision: 2, createdAt: "2026-12-26T20:01:00Z" }
          ]
        }
      }
    }
  });
  await flush();
  const inspectBtns = customCard.findAll((n) => n.getAttribute("data-kit-action") === "inspect");
  assert.strictEqual(inspectBtns.length, 1, "must filter to declared compatible actions only");
  inspectBtns[0].dispatchEvent({ type: "click" });
  await flush();
  dispatchMsg({
    jsonrpc: "2.0",
    id: toolCalls("app_wait").pop().id,
    result: {
      _meta: {
        "scion/app": {
          id: "req-reg",
          seq: 3,
          action: "register_record",
          state: "completed",
          revision: 2,
          result: { record_ref: 88, accepted: true }
        }
      }
    }
  });
  await flush();
  assert.strictEqual(toolCalls("app_action").length, actionsBeforeRecover, "Inspect must never replay actions");
  const vals = customCard.findAll((n) => n.className === "field-val").map((n) => n.textContent);
  assert.deepStrictEqual(vals, ["true", "88"]);

  // Auth loss on refresh clears state snapshot, rows, detail, binding, and drafts.
  customCard.find((n) => n.getAttribute("data-kit-action") === "refresh").dispatchEvent({ type: "click" });
  await flush();
  dispatchMsg({
    jsonrpc: "2.0",
    id: toolCalls("app_recent_checks").pop().id,
    result: { isError: true, content: [{ type: "text", text: "Hub returned 403 Forbidden" }] }
  });
  await flush();
  assert.ok(customCard.find((n) => n.getAttribute("data-kit-denied") === "true"));
  assert.strictEqual(customCard.model.stateSnapshot, null, "auth loss must clear state snapshot");
  assert.strictEqual(customCard.model.stateRevision, 0, "auth loss must clear state revision");

  // =========================================================================
  // PART 3: Unsupported / ambiguous contract stays in preview-only fallback
  // =========================================================================
  dispatchMsg({
    jsonrpc: "2.0",
    method: "ui/notifications/tool-result",
    params: {
      structuredContent: {
        artifact_id: "art-bad",
        title: "Unsupported App",
        seq: 1,
        web_url: "https://hub.example.com/projects/p1/artifacts/art-bad/v/1"
      },
      _meta: { "scion/app": { interactiveEligible: true } }
    }
  });
  await flush();
  dispatchMsg({
    jsonrpc: "2.0",
    id: toolCalls("app_load").pop().id,
    result: {
      _meta: {
        "scion/app": {
          seq: 1,
          enabled: true,
          ownerDisplayName: "Owner",
          ownerAvailability: "available",
          digest: "sha256:bad",
          binding: "ab1.bad.sig",
          expiresAt: new Date(Date.now() + 300000).toISOString(),
          actions: [
            {
              name: "ambiguous_action",
              label: "Bad",
              mode: "typed",
              input: { x: { kind: "string", type: "integer" } },
              output: { ok: { kind: "boolean" } }
            }
          ]
        }
      }
    }
  });
  await flush();
  assert.strictEqual(ids["interactive-mount"].hidden, true, "unsupported contract must stay hidden");
  assert.strictEqual(ids["preview-only-note"].hidden, false);
  assert.ok(ids["preview-only-note"].textContent.includes("not supported for inline controls"));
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
		t.Fatalf("node typed controls test failed: %v\noutput:\n%s", err, string(out))
	}
}

func TestMCPApps_TypedCard_ActionConfirmationPolicy_Node(t *testing.T) {
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available in PATH")
	}

	harness := `
const vm = require("vm");
const assert = require("assert");
const fs = require("fs");

const kitScript = fs.readFileSync(0, "utf8");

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
  removeAttribute(k) { delete this.attrs[k]; }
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
  allText() {
    let s = this.textContent || "";
    for (const c of this.children) s += " " + c.allText();
    if (this.shadowRoot) s += " " + this.shadowRoot.allText();
    return s;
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

const docObj = {
  createElement(tag) {
    const Ctor = registry.get(tag.toLowerCase());
    const el = Ctor ? new Ctor() : new FakeNode(tag);
    el.tagName = tag.toUpperCase();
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

const sandbox = {
  window: {},
  document: docObj,
  HTMLElement: FakeNode,
  CustomEvent: FakeCustomEvent,
  customElements,
  console: { debug() {}, log() {}, warn() {}, error() {} }
};
sandbox.globalThis = sandbox;

vm.runInNewContext(kitScript, sandbox);

const kit = sandbox.__scionTypedAppCardKit;
assert.ok(kit, "expected __scionTypedAppCardKit export");

// 1. normalizeTypedActions confirmation normalization (including fail-closed unknown & non-string values).
function makeAction(name, label, extra) {
  return Object.assign({
    name,
    label,
    mode: "typed",
    input: {},
    output: { ok: { kind: "boolean", type: "boolean" } }
  }, extra);
}

const normInput = [
  makeAction("act_omitted", "Omitted", {}),
  makeAction("act_empty", "Empty", { confirmation: "" }),
  makeAction("act_default", "Default", { confirmation: "default" }),
  makeAction("act_none", "None", { confirmation: "none" }),
  makeAction("act_always", "Always", { confirmation: "always" }),
  makeAction("act_never", "Never", { confirmation: "never" }),
  makeAction("act_upper", "Upper", { confirmation: "NONE" }),
  makeAction("act_null", "Null", { confirmation: null }),
  makeAction("act_bool", "Bool", { confirmation: true }),
  makeAction("act_num", "Num", { confirmation: 123 }),
];

const normalized = kit.normalizeTypedActions(normInput);
assert.ok(Array.isArray(normalized) && normalized.length === normInput.length, "expected all actions normalized");

const byName = Object.create(null);
for (const a of normalized) byName[a.name] = a;

assert.strictEqual(byName.act_omitted.confirmation, "default", "omitted -> default");
assert.strictEqual(byName.act_empty.confirmation, "default", "empty string -> default");
assert.strictEqual(byName.act_default.confirmation, "default", "default -> default");
assert.strictEqual(byName.act_none.confirmation, "none", "none -> none");
assert.strictEqual(byName.act_always.confirmation, "always", "always -> always");
assert.strictEqual(byName.act_never.confirmation, "always", "unknown string 'never' fails closed -> always");
assert.strictEqual(byName.act_upper.confirmation, "always", "wrong case 'NONE' fails closed -> always");
assert.strictEqual(byName.act_null.confirmation, "always", "null fails closed -> always");
assert.strictEqual(byName.act_bool.confirmation, "always", "boolean true fails closed -> always");
assert.strictEqual(byName.act_num.confirmation, "always", "number 123 fails closed -> always");

// 2. Rendering & event behavior across none, always, fail-closed unknown, default, and omitted.
const card = docObj.createElement("scion-typed-app-card");
const emitted = [];
for (const evName of ["scion-app-run", "scion-app-confirm", "scion-app-cancel", "scion-app-restore-review"]) {
  card.addEventListener(evName, (ev) => emitted.push({ type: ev.type, detail: ev.detail }));
}

const policyActions = [
  {
    name: "play_cell",
    label: "Play cell",
    mode: "typed",
    confirmation: "none",
    input: { cell: { kind: "integer", type: "integer", minimum: 0, maximum: 8 } },
    output: { ok: { kind: "boolean", type: "boolean" } }
  },
  {
    name: "reset_scores",
    label: "Reset board & scores",
    mode: "typed",
    confirmation: "always",
    input: {},
    output: { ok: { kind: "boolean", type: "boolean" } }
  },
  {
    name: "unknown_policy",
    label: "Unknown policy",
    mode: "typed",
    confirmation: "never",
    input: {},
    output: { ok: { kind: "boolean", type: "boolean" } }
  },
  {
    name: "new_game",
    label: "New game",
    mode: "typed",
    confirmation: "default",
    input: {},
    output: { ok: { kind: "boolean", type: "boolean" } }
  },
  {
    name: "legacy_action",
    label: "Legacy action",
    mode: "typed",
    input: {},
    output: { ok: { kind: "boolean", type: "boolean" } }
  }
];

function baseModel(overrides) {
  return Object.assign({
    title: "Board Game",
    version: 1,
    owner: "Game Owner",
    availability: "available",
    phase: "idle",
    canRun: true,
    actions: policyActions,
    skipConfirmationByAction: {}
  }, overrides || {});
}

// 2a. confirmation: "none" -> "Run <label>", no skip badge, direct run intent on click without opening review.
card.setModel(baseModel({ skipConfirmationByAction: { play_cell: true, undeclared_action: true } }));
assert.strictEqual(card.model.skipConfirmationByAction.play_cell, undefined, "none action must not retain skip opt-out flag");
assert.strictEqual(card.model.skipConfirmationByAction.undeclared_action, undefined, "undeclared action must not retain skip opt-out flag");
card.find((n) => n.getAttribute("data-kit-select-action") === "play_cell").dispatchEvent({ type: "click" });

let runBtn = card.find((n) => n.getAttribute("data-kit-action") === "run");
assert.strictEqual(runBtn.textContent, "Run Play cell", "none action must render 'Run <label>'");
assert.strictEqual(card.find((n) => n.getAttribute("data-kit-skip-indicator") !== null), null, "none action must not show Confirmation off badge");
assert.strictEqual(card.find((n) => n.getAttribute("data-kit-action") === "restore-review"), null, "none action must not show Restore confirmation");

// Invalid input still blocked before emitting scion-app-run.
const cellInput = card.find((n) => n.getAttribute("data-kit-field-input") === "cell");
cellInput.value = "99";
cellInput.dispatchEvent({ type: "input" });
runBtn.dispatchEvent({ type: "click" });
assert.strictEqual(emitted.length, 0, "invalid input on none action must not emit run");
assert.ok(card.find((n) => n.getAttribute("data-kit-validation-error") === "true"), "invalid input must display validation error");

// Valid input emits scion-app-run directly without opening review box.
cellInput.value = "4";
cellInput.dispatchEvent({ type: "input" });
card.find((n) => n.getAttribute("data-kit-action") === "run").dispatchEvent({ type: "click" });
assert.strictEqual(emitted.length, 1, "none action click must emit scion-app-run immediately");
assert.strictEqual(emitted[0].type, "scion-app-run");
assert.strictEqual(JSON.stringify(emitted[0].detail), JSON.stringify({ action: "play_cell", input: { cell: 4 } }));
assert.strictEqual(card.find((n) => n.getAttribute("data-kit-review") === "true"), null, "none action must not open review box");

// 2b. confirmation: "always" -> always "Review <label>", ignores skipConfirmationByAction, review omits skip checkbox and rejects skipConfirmation: true.
emitted.length = 0;
card.setModel(baseModel({ skipConfirmationByAction: { reset_scores: true } }));
assert.strictEqual(card.model.skipConfirmationByAction.reset_scores, undefined, "always action must strip skipConfirmationByAction");
card.find((n) => n.getAttribute("data-kit-select-action") === "reset_scores").dispatchEvent({ type: "click" });
runBtn = card.find((n) => n.getAttribute("data-kit-action") === "run");
assert.strictEqual(runBtn.textContent, "Review Reset board & scores", "always action must always render 'Review <label>'");
assert.strictEqual(card.find((n) => n.getAttribute("data-kit-skip-indicator") !== null), null, "always action must never show Confirmation off badge");
assert.strictEqual(card.find((n) => n.getAttribute("data-kit-action") === "restore-review"), null, "always action must never show Restore confirmation");

card.setModel(baseModel({
  reviewOpen: true,
  pendingReview: { actionName: "reset_scores", actionLabel: "Reset board & scores", inputFields: [] },
  skipConfirmationByAction: { reset_scores: true }
}));
assert.ok(card.find((n) => n.getAttribute("data-kit-review") === "true"), "always action review box must render");
assert.strictEqual(card.find((n) => n.getAttribute("data-kit-skip-checkbox") === "true"), null, "always action review box must omit skip checkbox");
assert.ok(!card.allText().includes("Skip confirmation"), "always action review box must not contain skip confirmation text");

// Attempt to force skipConfirmation: true via draft state -> must still emit skipConfirmation: false.
card._reviewDraftSkip = true;
card.find((n) => n.getAttribute("data-kit-action") === "confirm").dispatchEvent({ type: "click" });
assert.strictEqual(emitted.length, 1);
assert.strictEqual(emitted[0].type, "scion-app-confirm");
assert.strictEqual(JSON.stringify(emitted[0].detail), JSON.stringify({ skipConfirmation: false }), "always action must reject/ignore skipConfirmation: true");
assert.strictEqual(card._reviewDraftSkip, false, "draft skip must be cleared");

// 2c. Fail-closed unknown confirmation ("never") behaves identically to "always".
emitted.length = 0;
card.setModel(baseModel({ skipConfirmationByAction: { unknown_policy: true } }));
assert.strictEqual(card.model.skipConfirmationByAction.unknown_policy, undefined, "fail-closed action must strip skipConfirmationByAction");
card.find((n) => n.getAttribute("data-kit-select-action") === "unknown_policy").dispatchEvent({ type: "click" });
assert.strictEqual(card.find((n) => n.getAttribute("data-kit-action") === "run").textContent, "Review Unknown policy");
card.setModel(baseModel({
  reviewOpen: true,
  pendingReview: { actionName: "unknown_policy", actionLabel: "Unknown policy", inputFields: [] }
}));
assert.strictEqual(card.find((n) => n.getAttribute("data-kit-skip-checkbox") === "true"), null, "fail-closed action must omit skip checkbox");
card._reviewDraftSkip = true;
card.find((n) => n.getAttribute("data-kit-action") === "confirm").dispatchEvent({ type: "click" });
assert.strictEqual(JSON.stringify(emitted[0].detail), JSON.stringify({ skipConfirmation: false }), "fail-closed action must emit skipConfirmation: false");

// 2d. confirmation: "default" and omitted preserve existing behavior verbatim.
for (const [actName, actLabel] of [["new_game", "New game"], ["legacy_action", "Legacy action"]]) {
  emitted.length = 0;
  card.setModel(baseModel());
  card.find((n) => n.getAttribute("data-kit-select-action") === actName).dispatchEvent({ type: "click" });
  assert.strictEqual(card.find((n) => n.getAttribute("data-kit-action") === "run").textContent, "Review " + actLabel, actName + " starts as Review");
  assert.strictEqual(card.find((n) => n.getAttribute("data-kit-skip-indicator") !== null), null, actName + " has no skip badge before opt-out");

  // Review box shows skip checkbox and emits skipConfirmation: true when checked.
  card.setModel(baseModel({
    reviewOpen: true,
    pendingReview: { actionName: actName, actionLabel: actLabel, inputFields: [] }
  }));
  const skipCb = card.find((n) => n.getAttribute("data-kit-skip-checkbox") === "true");
  assert.ok(skipCb, actName + " review box must render skip checkbox");
  skipCb.checked = true;
  skipCb.dispatchEvent({ type: "change" });
  card.find((n) => n.getAttribute("data-kit-action") === "confirm").dispatchEvent({ type: "click" });
  assert.strictEqual(emitted.length, 1);
  assert.strictEqual(emitted[0].type, "scion-app-confirm");
  assert.strictEqual(JSON.stringify(emitted[0].detail), JSON.stringify({ skipConfirmation: true }), actName + " must emit skipConfirmation: true when checked");

  // When skipConfirmationByAction is active: primary button becomes "Run <label>" + Confirmation off badge + Restore confirmation.
  emitted.length = 0;
  card.setModel(baseModel({ skipConfirmationByAction: { [actName]: true } }));
  assert.strictEqual(card.model.skipConfirmationByAction[actName], true);
  assert.strictEqual(card.find((n) => n.getAttribute("data-kit-action") === "run").textContent, "Run " + actLabel, actName + " shows Run when skipped");
  const badge = card.find((n) => n.getAttribute("data-kit-skip-indicator") === actName);
  assert.ok(badge && badge.textContent === "Confirmation off", actName + " shows Confirmation off badge");
  const restoreBtn = card.find((n) => n.getAttribute("data-kit-action") === "restore-review");
  assert.ok(restoreBtn && restoreBtn.textContent === "Restore confirmation", actName + " shows Restore confirmation button");
  restoreBtn.dispatchEvent({ type: "click" });
  assert.strictEqual(emitted.length, 1);
  assert.strictEqual(emitted[0].type, "scion-app-restore-review");
  assert.strictEqual(JSON.stringify(emitted[0].detail), JSON.stringify({ action: actName }));
}

process.exit(0);
`
	cmd := exec.Command(nodePath, "-e", harness)
	cmd.Stdin = strings.NewReader(embeddedTypedAppCardKitJS)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("node typed card confirmation policy test failed: %v\noutput:\n%s", err, string(out))
	}
}
