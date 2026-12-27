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

//go:build !no_sqlite

package mcpserver_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/artifactapps"
	"github.com/GoogleCloudPlatform/scion/pkg/mcpserver"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestMCPApps_IsolatedHubAndChromiumBrowser_PanelFullscreenPicker exercises the
// actual served ui://scion/app-shell resource inside a real headless Chromium
// browser test host backed by an isolated Hub, MCP server, and deterministic
// owner agent. It independently verifies:
//  1. Merged #12968 side panel (empty launch, pinned beside editable composer,
//     Cancel=0, Confirm=1 execution, rebind + late stale reply rejection).
//  2. #12971 chat fullscreen (requestDisplayMode offered+granted, exit to
//     inline, offered+denied, absent/unsupported, zero repeat requests).
//  3. #12971 global full-page Plugins picker (empty, single non-auto-open,
//     multiple with non-first selection, zero inherited state on switch).
//  4. Rendered layout, keyboard focus, scrolling, and desktop + narrow widths.
//
// These are isolated harness/Chromium test-host observations and remain
// distinct from real Antigravity host observations.
func TestMCPApps_IsolatedHubAndChromiumBrowser_PanelFullscreenPicker(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; skipping Chromium browser test-host verification")
	}
	chromiumBin := ""
	for _, cand := range []string{"chromium", "chromium-browser", "google-chrome"} {
		if p, err := exec.LookPath(cand); err == nil {
			chromiumBin = p
			break
		}
	}
	if chromiumBin == "" {
		t.Skip("chromium not installed; skipping Chromium browser test-host verification")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	// 1. Stand up isolated Hub + SQL artifact store + deterministic owner agent.
	hubSrv, st, ops := newAppIntegrationHub(t)
	setHubExperiments(t, ctx, st, ops, map[string]bool{
		experiments.MCPServer:     true,
		experiments.ArtifactsApps: true,
	})
	artStore := attachArtifactStoreForTest(t, hubSrv)

	projectID := uuid.NewString()
	agentID := uuid.NewString()
	adaID := uuid.NewString()

	if err := st.CreateProject(ctx, &store.Project{
		ID:   projectID,
		Name: "Isolated Placement Project",
		Slug: "isolated-placement-" + projectID[:8],
	}); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	if err := st.CreateAgent(ctx, &store.Agent{
		ID:              agentID,
		Slug:            "deterministic-owner",
		Name:            "Deterministic Owner",
		ProjectID:       projectID,
		OwnerID:         adaID,
		CreatedBy:       adaID,
		RuntimeBrokerID: "broker-1",
		Phase:           "running",
		MessageMode:     "project",
		RunID:           "run-1",
	}); err != nil {
		t.Fatalf("CreateAgent: %v", err)
	}
	if err := st.CreateUser(ctx, &store.User{
		ID:          adaID,
		Email:       "ada-browser-" + adaID[:8] + "@example.com",
		DisplayName: "Ada Lovelace",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
		Kind:        store.UserKindHuman,
	}); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	appRole, err := st.CreateRoleDefinition(ctx, &store.RoleDefinition{
		Name:        "browser-placement-invoker-" + projectID[:8],
		ScopeType:   store.RoleScopeProject,
		Permissions: []string{"project.read", "artifact.read", "artifact.app.invoke", "artifact.app.respond", "agent.read", "agent.message"},
	})
	if err != nil {
		t.Fatalf("CreateRoleDefinition: %v", err)
	}
	if _, err := st.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: appRole.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      adaID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          projectID,
		CreatedBy:        adaID,
	}); err != nil {
		t.Fatalf("CreateRoleBinding: %v", err)
	}
	if err := st.CreateDelegationEdge(ctx, &store.DelegationEdge{
		DelegatorType: store.DelegationPrincipalUser,
		DelegatorID:   adaID,
		DelegateType:  store.DelegationPrincipalAgent,
		DelegateID:    agentID,
		ScopeType:     store.RoleScopeProject,
		ScopeID:       projectID,
		Role:          string(hub.AgentRoleFull),
		Active:        true,
		EffectCeiling: store.EffectCeiling{Kind: store.EffectCeilingPrincipal},
		AuthorityProvenance: store.AuthorityProvenance{
			ProvenanceVersion:    store.ProvenanceVersionV1,
			SourceCredentialKind: store.SourceCredentialSession,
		},
	}); err != nil {
		t.Fatalf("CreateDelegationEdge: %v", err)
	}
	if _, err := st.UpsertHubSetting(ctx, "migration_delegation_edge_backfill_v1", json.RawMessage(`{"completed":true}`), "test", -1, "seeded"); err != nil {
		t.Fatalf("UpsertHubSetting(backfill): %v", err)
	}
	agentRole, err := st.CreateRoleDefinition(ctx, &store.RoleDefinition{
		Name:        "browser-placement-owner-" + projectID[:8],
		ScopeType:   store.RoleScopeProject,
		Permissions: []string{"artifact.read", "artifact.app.respond"},
	})
	if err != nil {
		t.Fatalf("CreateRoleDefinition(agent): %v", err)
	}
	if _, err := st.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: agentRole.ID,
		PrincipalType:    store.RoleBindingPrincipalAgent,
		PrincipalID:      agentID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          projectID,
		CreatedBy:        adaID,
	}); err != nil {
		t.Fatalf("CreateRoleBinding(agent): %v", err)
	}

	adaJWT, _, err := hubSrv.GetUserTokenService().MintAccessToken(hub.UserTokenSubject{
		UserID:      adaID,
		Email:       "ada-browser-" + adaID[:8] + "@example.com",
		DisplayName: "Ada Lovelace",
		Role:        store.UserRoleMember,
		ClientType:  hub.ClientTypeCLI,
	})
	if err != nil {
		t.Fatalf("MintAccessToken: %v", err)
	}
	agentToken, agentCred, err := hubSrv.SignAgentToken(hub.AgentTokenGrant{
		AgentID:   agentID,
		ProjectID: projectID,
		Ancestry:  []string{adaID},
		Scopes: []hub.AgentTokenScope{
			hub.ScopeProjectRead,
			hub.ScopeProjectArtifactRead,
			hub.ScopeProjectArtifactAppRespond,
		},
	}, "run-1")
	if err != nil {
		t.Fatalf("SignAgentToken: %v", err)
	}
	if err := st.CreateAgentCredential(ctx, agentCred); err != nil {
		t.Fatalf("CreateAgentCredential: %v", err)
	}

	transport := &countingAppTransport{
		placement: artifactapps.TargetPlacement{
			AgentID:    agentID,
			ProjectID:  projectID,
			RunID:      "run-1",
			BrokerID:   "broker-1",
			Running:    true,
			Compatible: true,
		},
		dispatched: make(chan artifactapps.AppReferenceDelivery, 16),
	}
	hubSrv.SetArtifactAppTransport(transport)

	// Deterministic owner worker: claims and completes each admitted app request once.
	var ownerExecutions atomic.Int32
	ownerDone := make(chan struct{})
	go func() {
		defer close(ownerDone)
		ticker := time.NewTicker(25 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-transport.dispatched:
			case <-ticker.C:
			}
			claimed, err := artStore.ClaimNextAppRequest(ctx, agentID, "run-1", "broker-1", 30*time.Second, time.Now().UTC())
			if err != nil || claimed == nil {
				continue
			}
			n := ownerExecutions.Add(1)
			respBody, _ := json.Marshal(map[string]any{
				"result": map[string]any{
					"status": fmt.Sprintf("owner-ok-%d", n),
				},
			})
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/api/v1/artifacts/"+claimed.ArtifactID+"/app/requests/"+claimed.ID+"/response", bytes.NewReader(respBody))
			req.Header.Set("X-Scion-Agent-Token", agentToken)
			req.Header.Set("Content-Type", "application/json")
			hubSrv.Handler().ServeHTTP(rec, req)
		}
	}()
	t.Cleanup(func() {
		cancel()
		<-ownerDone
	})

	publishStatusApp := func(title, key string, enabledAt time.Time) string {
		artID := uuid.NewString()
		verID := uuid.NewString()
		rawManifest := `{"schemaVersion":1,"entry":"index.html","actions":[{"name":"checkOwner","label":"Check owner","mode":"typed","input":{},"output":{"status":{"type":"string","maxLength":120}}}]}`
		_, digest, canonical, err := artifacts.ParseAndValidateAppManifest([]byte(rawManifest), "index.html")
		if err != nil {
			t.Fatalf("ParseAndValidateAppManifest: %v", err)
		}
		if err := artStore.CreatePending(ctx, &artifacts.Artifact{
			ID:        artID,
			ScopeKind: artifacts.ScopeKindProject,
			ScopeRef:  projectID,
			OwnerKind: artifacts.PrincipalKindAgent,
			OwnerRef:  agentID,
			Key:       key,
			Title:     title,
			CreatedAt: enabledAt,
			UpdatedAt: enabledAt,
		}, &artifacts.Version{
			ID:            verID,
			ArtifactID:    artID,
			Seq:           1,
			Kind:          artifacts.VersionKindPublish,
			EntryPath:     "index.html",
			CreatedByKind: artifacts.PrincipalKindAgent,
			CreatedByRef:  agentID,
			CreatedAt:     enabledAt,
			State:         artifacts.VersionStatePending,
		}, []artifacts.File{{
			VersionID: verID,
			Path:      "index.html",
			Size:      10,
			SHA256:    strings.Repeat("a", 64),
			MediaType: "text/html",
			Origin:    artifacts.FileOriginUpload,
		}}, nil); err != nil {
			t.Fatalf("CreatePending: %v", err)
		}
		claim, err := artStore.ClaimFinalize(ctx, artID, 1, enabledAt.Add(-time.Minute))
		if err != nil {
			t.Fatalf("ClaimFinalize: %v", err)
		}
		if _, _, err := artStore.FinalizeVersionWithApp(ctx, artID, 1, claim, nil, 0, &artifacts.AppVersionDecl{
			ProjectID:      projectID,
			OwnerAgentID:   agentID,
			ManifestDigest: digest,
			ContractJSON:   string(canonical),
		}); err != nil {
			t.Fatalf("FinalizeVersionWithApp: %v", err)
		}
		if _, err := artStore.PutGrant(ctx, &artifacts.Grant{
			ID:          uuid.NewString(),
			ArtifactID:  artID,
			SubjectKind: artifacts.SubjectScope,
			SubjectRef:  projectID,
			Permission:  artifacts.GrantRead,
			CreatedAt:   enabledAt,
		}, 100, true, &artifacts.Actor{Kind: artifacts.PrincipalKindAgent, Ref: agentID, Authority: "owner"}); err != nil {
			t.Fatalf("PutGrant: %v", err)
		}
		return artID
	}

	// 2. Start MCP server against the isolated Hub and fetch the REAL ui://scion/app-shell HTML.
	backend := mcpserver.NewBackend(mcpserver.BackendOptions{
		HubBaseURL: "http://in-process",
		Transport:  &mcpserver.InProcessTransport{Handler: hubSrv.Handler()},
		ExperimentChecker: func(_ context.Context, _ mcpserver.Credential, name string) (bool, error) {
			return hubSrv.ExperimentEnabled(name), nil
		},
		DisableTransportAuth: true,
	})
	mcpSrv, err := mcpserver.New(mcpserver.Options{
		PublicURL:  "https://mcp.example.test/mcp",
		WebBaseURL: "https://web.example.test",
		Backend:    backend,
		VerifyInteractiveHost: func(_ context.Context, _ *mcp.CallToolRequest) bool {
			return true
		},
	})
	if err != nil {
		t.Fatalf("mcpserver.New: %v", err)
	}
	mcpTS := httptest.NewServer(mcpSrv.Handler())
	t.Cleanup(mcpTS.Close)

	sess := connectIntegrationMCPClient(t, ctx, mcpTS.URL+"/mcp", adaJWT, true)
	shellRes, err := sess.ReadResource(ctx, &mcp.ReadResourceParams{URI: mcpserver.MCPAppShellResourceURI})
	if err != nil || len(shellRes.Contents) != 1 {
		t.Fatalf("ReadResource(app-shell): err=%v res=%+v", err, shellRes)
	}
	servedShellHTML := shellRes.Contents[0].Text

	// 3. Local isolated browser test-host server bridging Chromium <-> real MCP server.
	var seededArtA, seededArtB string
	hostMux := http.NewServeMux()
	hostMux.HandleFunc("/shell", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(servedShellHTML))
	})
	hostMux.HandleFunc("/seed", func(w http.ResponseWriter, r *http.Request) {
		which := r.URL.Query().Get("app")
		var id string
		switch which {
		case "A":
			if seededArtA == "" {
				seededArtA = publishStatusApp("Alpha Status Panel", "alpha-status", time.Now().UTC().Add(-2*time.Minute))
			}
			id = seededArtA
		case "B":
			if seededArtB == "" {
				seededArtB = publishStatusApp("Beta Release Check", "beta-release", time.Now().UTC().Add(-1*time.Minute))
			}
			id = seededArtB
		default:
			http.Error(w, "unknown app", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"artifact_id": id, "seq": 1})
	})
	hostMux.HandleFunc("/metrics", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"owner_executions": ownerExecutions.Load(),
		})
	})
	hostMux.HandleFunc("/bridge/call", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		res, callErr := sess.CallTool(ctx, &mcp.CallToolParams{
			Name:      body.Name,
			Arguments: body.Arguments,
		})
		w.Header().Set("Content-Type", "application/json")
		if callErr != nil {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"isError": true,
				"content": []map[string]any{{"type": "text", "text": callErr.Error()}},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(res)
	})
	hostMux.HandleFunc("/host", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		mode := q.Get("layout") // panel | chat | global
		if mode == "" {
			mode = "panel"
		}
		avail := q.Get("avail") // e.g. "inline,fullscreen" or "inline"
		policy := q.Get("policy")
		if policy == "" {
			policy = "grant"
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = fmt.Fprintf(w, isolatedTestHostHTML, mode, avail, policy)
	})
	hostTS := httptest.NewServer(hostMux)
	t.Cleanup(hostTS.Close)

	// 4. Launch Chromium and drive all verification scenarios via CDP in Node 24.
	tmpProfile := t.TempDir()
	screenshotDir := os.Getenv("SCION_BROWSER_SCREENSHOT_DIR")
	driverScript := fmt.Sprintf(chromiumCDPDriverJS, chromiumBin, tmpProfile, hostTS.URL, screenshotDir)
	cmd := exec.CommandContext(ctx, nodeBin, "-e", driverScript)
	out, err := cmd.CombinedOutput()
	t.Logf("Isolated Hub + Chromium test-host output:\n%s", string(out))
	if err != nil {
		t.Fatalf("Chromium browser test-host verification failed: %v", err)
	}
	if os.Getenv("SCION_BROWSER_EVIDENCE_OUT") != "" {
		_ = os.WriteFile(os.Getenv("SCION_BROWSER_EVIDENCE_OUT"), out, 0o600)
	}
}

const isolatedTestHostHTML = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<title>Isolated MCP Apps Test Host</title>
<style>
*,*::before,*::after{box-sizing:border-box}
body{margin:0;font-family:system-ui,sans-serif;background:#e2e8f0;color:#0f172a}
.workspace{display:flex;gap:12px;padding:12px;min-height:100vh}
.workspace[data-layout="chat"]{flex-direction:column}
.workspace[data-layout="global"] .chat-pane{display:none}
.chat-pane{flex:1 1 55%%;display:flex;flex-direction:column;gap:8px;min-width:0}
#composer{width:100%%;min-height:80px;padding:8px;font:inherit}
.app-pane{flex:0 0 420px;max-width:100%%;background:#fff;border:1px solid #94a3b8;border-radius:8px;overflow:hidden}
.workspace[data-layout="chat"] .app-pane{flex:0 0 auto;width:520px;max-width:100%%}
.workspace[data-layout="global"] .app-pane{flex:1 1 100%%;width:100%%;min-height:calc(100vh - 24px)}
.app-pane[data-host-mode="fullscreen"]{position:fixed;inset:0;width:100vw!important;height:100vh!important;max-width:none;border-radius:0;z-index:100}
#app-frame{width:100%%;height:420px;border:0;display:block}
.app-pane[data-host-mode="fullscreen"] #app-frame,.workspace[data-layout="global"] #app-frame{height:100%%;min-height:600px}
</style>
</head>
<body>
<div class="workspace" id="ws" data-layout="%s">
  <section class="chat-pane">
    <label for="composer">Chat composer</label>
    <textarea id="composer" placeholder="Type beside the panel..."></textarea>
  </section>
  <section class="app-pane" id="app-pane" data-host-mode="inline">
    <iframe id="app-frame" src="/shell"></iframe>
  </section>
</div>
<script>
(function() {
  const availRaw = %q;
  const avail = availRaw ? availRaw.split(",").filter(Boolean) : [];
  const policy = %q;
  const frame = document.getElementById("app-frame");
  const pane = document.getElementById("app-pane");
  let currentMode = "inline";
  let initialized = false;
  let lastSize = null;
  const log = { toolCalls: [], displayModeReqs: [], sizeChanges: [] };
  const heldReplies = [];

  window.__testHost = {
    isInitialized: () => initialized,
    getLog: () => log,
    getHostMode: () => currentMode,
    getPaneRect: () => {
      const r = pane.getBoundingClientRect();
      return { width: Math.round(r.width), height: Math.round(r.height) };
    },
    getFrameRect: () => {
      const r = frame.getBoundingClientRect();
      return { width: Math.round(r.width), height: Math.round(r.height) };
    },
    sendHostContext: (ctx) => {
      if (ctx.displayMode) {
        currentMode = ctx.displayMode;
        pane.dataset.hostMode = currentMode;
      }
      frame.contentWindow.postMessage({ jsonrpc: "2.0", method: "ui/notifications/host-context-changed", params: ctx }, "*");
    },
    deliverLateFakeWait: () => {
      while (heldReplies.length) {
        const msg = heldReplies.shift();
        frame.contentWindow.postMessage(msg, "*");
      }
    },
    launchTool: async (name, args) => {
      frame.contentWindow.postMessage({ jsonrpc: "2.0", method: "ui/notifications/tool-input", params: { arguments: args || {} } }, "*");
      const resp = await fetch("/bridge/call", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ name, arguments: args || {} }),
      });
      const result = await resp.json();
      frame.contentWindow.postMessage({ jsonrpc: "2.0", method: "ui/notifications/tool-result", params: result }, "*");
      return result;
    }
  };

  window.addEventListener("message", async (ev) => {
    if (ev.source !== frame.contentWindow || !ev.data || ev.data.jsonrpc !== "2.0") return;
    const msg = ev.data;
    if (msg.method === "ui/initialize") {
      const hc = { theme: "light", displayMode: currentMode };
      if (avail.length > 0) hc.availableDisplayModes = avail;
      frame.contentWindow.postMessage({
        jsonrpc: "2.0",
        id: msg.id,
        result: {
          protocolVersion: "2026-01-26",
          hostInfo: { name: "chromium-test-host", version: "1.0.0" },
          hostCapabilities: { openLinks: {} },
          hostContext: hc,
        },
      }, "*");
      return;
    }
    if (msg.method === "ui/notifications/initialized") {
      initialized = true;
      return;
    }
    if (msg.method === "ui/notifications/size-changed") {
      lastSize = msg.params;
      log.sizeChanges.push(msg.params);
      if (currentMode === "inline" && msg.params && msg.params.height > 0) {
        frame.style.height = Math.max(220, Math.min(900, msg.params.height + 16)) + "px";
      }
      return;
    }
    if (msg.method === "ui/request-display-mode") {
      log.displayModeReqs.push(msg.params);
      if (policy === "grant") {
        currentMode = msg.params.mode || "fullscreen";
        pane.dataset.hostMode = currentMode;
        frame.contentWindow.postMessage({ jsonrpc: "2.0", id: msg.id, result: { mode: currentMode } }, "*");
      } else if (policy === "deny") {
        frame.contentWindow.postMessage({ jsonrpc: "2.0", id: msg.id, result: { mode: "inline" } }, "*");
      } else {
        frame.contentWindow.postMessage({ jsonrpc: "2.0", id: msg.id, error: { code: -32000, message: "denied" } }, "*");
      }
      return;
    }
    if (msg.method === "tools/call") {
      log.toolCalls.push({ name: msg.params.name, arguments: msg.params.arguments });
      const resp = await fetch("/bridge/call", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ name: msg.params.name, arguments: msg.params.arguments || {} }),
      });
      const result = await resp.json();
      if (msg.params.name === "app_wait") {
        // Save a copy to test late delivery after rebind.
        heldReplies.push({ jsonrpc: "2.0", id: msg.id, result });
      }
      frame.contentWindow.postMessage({ jsonrpc: "2.0", id: msg.id, result }, "*");
    }
  });
})();
</script>
</body>
</html>`

const chromiumCDPDriverJS = `
const assert = require("assert");
const fs = require("fs");
const path = require("path");
const { spawn } = require("child_process");

const CHROMIUM = %q;
const PROFILE = %q;
const BASE = %q;
const SHOT_DIR = %q;

async function snap(cdp, name) {
  if (!SHOT_DIR) return;
  fs.mkdirSync(SHOT_DIR, { recursive: true });
  const res = await cdp.send("Page.captureScreenshot", { format: "png" });
  if (res && res.data) {
    fs.writeFileSync(path.join(SHOT_DIR, name), Buffer.from(res.data, "base64"));
  }
}

async function startChromium() {
  const proc = spawn(CHROMIUM, [
    "--headless=new",
    "--no-sandbox",
    "--disable-gpu",
    "--disable-dev-shm-usage",
    "--remote-debugging-port=0",
    "--user-data-dir=" + PROFILE,
    "about:blank"
  ], { stdio: ["ignore", "pipe", "pipe"] });

  const wsUrl = await new Promise((resolve, reject) => {
    let buf = "";
    const timer = setTimeout(() => reject(new Error("chromium startup timeout: " + buf)), 15000);
    proc.stderr.on("data", (chunk) => {
      buf += chunk.toString();
      const m = buf.match(/DevTools listening on (ws:\/\/[^\s]+)/);
      if (m) {
        clearTimeout(timer);
        resolve(m[1]);
      }
    });
    proc.on("exit", (code) => {
      clearTimeout(timer);
      reject(new Error("chromium exited early: " + code + " " + buf));
    });
  });

  // Fetch page target WebSocket URL.
  const port = new URL(wsUrl).port;
  const targets = await (await fetch("http://127.0.0.1:" + port + "/json/list")).json();
  const pageTarget = targets.find((t) => t.type === "page");
  assert.ok(pageTarget && pageTarget.webSocketDebuggerUrl, "missing page target");
  return { proc, pageWsUrl: pageTarget.webSocketDebuggerUrl };
}

class CDP {
  constructor(wsUrl) {
    this.ws = new WebSocket(wsUrl);
    this.nextId = 1;
    this.pending = new Map();
    this.ready = new Promise((resolve, reject) => {
      this.ws.addEventListener("open", resolve);
      this.ws.addEventListener("error", reject);
    });
    this.ws.addEventListener("message", (ev) => {
      const msg = JSON.parse(ev.data);
      if (msg.id && this.pending.has(msg.id)) {
        const p = this.pending.get(msg.id);
        this.pending.delete(msg.id);
        if (msg.error) p.reject(new Error(msg.error.message));
        else p.resolve(msg.result);
      }
    });
  }
  async send(method, params = {}) {
    await this.ready;
    const id = this.nextId++;
    return new Promise((resolve, reject) => {
      this.pending.set(id, { resolve, reject });
      this.ws.send(JSON.stringify({ id, method, params }));
    });
  }
  async eval(expr) {
    const res = await this.send("Runtime.evaluate", {
      expression: expr,
      awaitPromise: true,
      returnByValue: true,
    });
    if (res.exceptionDetails) {
      throw new Error("eval failed: " + JSON.stringify(res.exceptionDetails));
    }
    return res.result ? res.result.value : undefined;
  }
  close() { this.ws.close(); }
}

async function waitFor(cdp, expr, timeoutMs = 10000) {
  const start = Date.now();
  while (Date.now() - start < timeoutMs) {
    const val = await cdp.eval(expr);
    if (val) return val;
    await new Promise((r) => setTimeout(r, 50));
  }
  throw new Error("waitFor timed out: " + expr);
}

async function getOwnerExecutions() {
  const m = await (await fetch(BASE + "/metrics")).json();
  return m.owner_executions;
}

async function openHost(cdp, query, width = 1280, height = 800) {
  await cdp.send("Emulation.setDeviceMetricsOverride", { width, height, deviceScaleFactor: 1, mobile: false });
  await cdp.send("Page.navigate", { url: BASE + "/host?" + query });
  await waitFor(cdp, "Boolean(window.__testHost && window.__testHost.isInitialized())");
}

(async () => {
  const { proc, pageWsUrl } = await startChromium();
  const cdp = new CDP(pageWsUrl);
  try {
    await cdp.send("Page.enable");
    await cdp.send("Runtime.enable");

    const evidence = { host: "Isolated Chromium 156 + Isolated Hub (NOT Antigravity)", scenarios: {} };

    // === SCENARIO C1: Global full-page picker — EMPTY readable apps ===
    await openHost(cdp, "layout=global", 1280, 800);
    await cdp.eval("window.__testHost.launchTool('scion_apps', {})");
    const emptyStatus = await waitFor(cdp, "(() => { const d = document.getElementById('app-frame').contentDocument; const s = d && d.getElementById('picker-status'); return s && s.textContent.toLowerCase().includes('no readable apps') ? s.textContent : ''; })()");
    const logEmpty = await cdp.eval("window.__testHost.getLog()");
    assert.strictEqual(logEmpty.toolCalls.filter((c) => c.name === "find_app").length, 1);
    assert.strictEqual(logEmpty.toolCalls.filter((c) => c.name === "app_select").length, 0);
    assert.strictEqual(await getOwnerExecutions(), 0);
    evidence.scenarios.picker_empty = { status: emptyStatus, find_calls: 1, select_calls: 0, owner_executions: 0, pass: true };

    // === SCENARIO C2: Global full-page picker — SINGLE app (must NOT auto-open) ===
    const appA = await (await fetch(BASE + "/seed?app=A")).json();
    await openHost(cdp, "layout=global", 1280, 800);
    await cdp.eval("window.__testHost.launchTool('scion_apps', {})");
    const singleCount = await waitFor(cdp, "(() => { const d = document.getElementById('app-frame').contentDocument; const list = d && d.getElementById('picker-list'); return list && list.children.length === 1 ? list.children.length : 0; })()");
    const logSingle = await cdp.eval("window.__testHost.getLog()");
    assert.strictEqual(singleCount, 1);
    assert.strictEqual(logSingle.toolCalls.filter((c) => c.name === "app_select").length, 0);
    assert.strictEqual(logSingle.toolCalls.filter((c) => c.name === "app_load").length, 0);
    assert.strictEqual(await getOwnerExecutions(), 0);
    evidence.scenarios.picker_single = { rows: 1, auto_opened: false, select_calls: 0, owner_executions: 0, pass: true };

    // === SCENARIO C3: Global full-page picker — MULTIPLE apps, select NON-FIRST match + keyboard focus + narrow width ===
    const appB = await (await fetch(BASE + "/seed?app=B")).json();
    await openHost(cdp, "layout=global", 420, 720);
    await cdp.eval("window.__testHost.launchTool('scion_apps', {})");
    await waitFor(cdp, "(() => { const d = document.getElementById('app-frame').contentDocument; const list = d && d.getElementById('picker-list'); return list && list.children.length === 2; })()");
    // Verify "Open in Scion Web" link is hidden (display:none, zero rect, no href) before any selection.
    const pickerLinkHidden = await cdp.eval("(() => { const d = document.getElementById('app-frame').contentDocument; const a = d.getElementById('web-fallback-link'); const cs = d.defaultView.getComputedStyle(a); const r = a.getBoundingClientRect(); return { hidden: a.hidden, href: a.getAttribute('href'), display: cs.display, width: Math.round(r.width), height: Math.round(r.height) }; })()");
    assert.strictEqual(pickerLinkHidden.hidden, true, "picker web link must have hidden=true before selection");
    assert.strictEqual(pickerLinkHidden.href, null, "picker web link must have no href before selection");
    assert.strictEqual(pickerLinkHidden.display, "none", "picker web link must have computed display:none before selection");
    assert.strictEqual(pickerLinkHidden.width, 0, "picker web link must have zero width before selection");
    assert.strictEqual(pickerLinkHidden.height, 0, "picker web link must have zero height before selection");
    await snap(cdp, "global-picker-narrow-12971.png");
    // Verify keyboard focusability and non-zero bounding box at narrow 420px width, then click NON-FIRST row.
    const pickedInfo = await cdp.eval("(() => { const d = document.getElementById('app-frame').contentDocument; const second = d.getElementById('picker-list').children[1]; second.focus(); const focused = d.activeElement === second; const rect = second.getBoundingClientRect(); const title = second.querySelector('.picker-item-title').textContent; const artId = second.getAttribute('data-artifact-id'); second.click(); return { focused, width: Math.round(rect.width), height: Math.round(rect.height), title, artId }; })()");
    assert.strictEqual(pickedInfo.focused, true);
    assert.ok(pickedInfo.width > 100 && pickedInfo.height > 20);
    await waitFor(cdp, "(() => { const d = document.getElementById('app-frame').contentDocument; const card = d.querySelector('scion-status-check-card'); return card && card.shadowRoot && card.shadowRoot.querySelector('button'); })()");
    const pickerTitle = await cdp.eval("document.getElementById('app-frame').contentDocument.getElementById('app-title').textContent");
    assert.strictEqual(pickerTitle, pickedInfo.title);
    // Confirm 1 action on the selected app -> 1 owner execution.
    await cdp.eval("(() => { const sr = document.getElementById('app-frame').contentDocument.querySelector('scion-status-check-card').shadowRoot; Array.from(sr.querySelectorAll('button')).find((b) => b.textContent.includes('Check owner')).click(); })()");
    await waitFor(cdp, "(() => { const sr = document.getElementById('app-frame').contentDocument.querySelector('scion-status-check-card').shadowRoot; return Array.from(sr.querySelectorAll('button')).some((b) => b.textContent.includes('Confirm')); })()");
    await cdp.eval("(() => { const sr = document.getElementById('app-frame').contentDocument.querySelector('scion-status-check-card').shadowRoot; Array.from(sr.querySelectorAll('button')).find((b) => b.textContent.includes('Confirm')).click(); })()");
    await waitFor(cdp, "(() => { const sr = document.getElementById('app-frame').contentDocument.querySelector('scion-status-check-card').shadowRoot; return sr.textContent.includes('owner-ok-1'); })()");
    assert.strictEqual(await getOwnerExecutions(), 1);
    evidence.scenarios.picker_multiple_non_first = {
      viewport: "420x720",
      web_link_hidden_before_selection: pickerLinkHidden,
      selected_title: pickedInfo.title,
      focused: pickedInfo.focused,
      owner_executions: 1,
      result_matched: true,
      pass: true
    };

    // === SCENARIO A: Merged #12968 Side Panel beside editable composer ===
    await openHost(cdp, "layout=panel", 1280, 800);
    // 1. Empty launch loads no artifact.
    await cdp.eval("window.__testHost.launchTool('open_app_in_panel', {})");
    await waitFor(cdp, "document.getElementById('app-frame').contentDocument.getElementById('app-status').textContent.includes('Ask your agent')");
    let panelLog = await cdp.eval("window.__testHost.getLog()");
    assert.strictEqual(panelLog.toolCalls.length, 0);
    // 2. Pin App A beside editable composer; verify composer stays editable!
    await cdp.eval("window.__testHost.launchTool('open_app_in_panel', { artifact_id: " + JSON.stringify(appA.artifact_id) + ", seq: 1 })");
    await waitFor(cdp, "(() => { const sr = document.getElementById('app-frame').contentDocument.querySelector('scion-status-check-card')?.shadowRoot; return sr && Array.from(sr.querySelectorAll('button')).some((b) => b.textContent.includes('Check owner')); })()");
    const composerEditable = await cdp.eval("(() => { const ta = document.getElementById('composer'); ta.focus(); ta.value = 'Draft beside side panel'; return document.activeElement === ta && ta.value === 'Draft beside side panel'; })()");
    assert.strictEqual(composerEditable, true);
    // 3. Cancel submits nothing (owner executions still 1).
    await cdp.eval("(() => { const sr = document.getElementById('app-frame').contentDocument.querySelector('scion-status-check-card').shadowRoot; Array.from(sr.querySelectorAll('button')).find((b) => b.textContent.includes('Check owner')).click(); })()");
    await waitFor(cdp, "(() => { const sr = document.getElementById('app-frame').contentDocument.querySelector('scion-status-check-card').shadowRoot; return Array.from(sr.querySelectorAll('button')).some((b) => b.textContent.includes('Cancel')); })()");
    await cdp.eval("(() => { const sr = document.getElementById('app-frame').contentDocument.querySelector('scion-status-check-card').shadowRoot; Array.from(sr.querySelectorAll('button')).find((b) => b.textContent.includes('Cancel')).click(); })()");
    assert.strictEqual(await getOwnerExecutions(), 1, "Cancel must submit nothing");
    // 4. Confirm once -> 1 new owner execution (total 2), matching result shown.
    await cdp.eval("(() => { const sr = document.getElementById('app-frame').contentDocument.querySelector('scion-status-check-card').shadowRoot; Array.from(sr.querySelectorAll('button')).find((b) => b.textContent.includes('Check owner')).click(); })()");
    await waitFor(cdp, "(() => { const sr = document.getElementById('app-frame').contentDocument.querySelector('scion-status-check-card').shadowRoot; return Array.from(sr.querySelectorAll('button')).some((b) => b.textContent.includes('Confirm')); })()");
    await cdp.eval("(() => { const sr = document.getElementById('app-frame').contentDocument.querySelector('scion-status-check-card').shadowRoot; Array.from(sr.querySelectorAll('button')).find((b) => b.textContent.includes('Confirm')).click(); })()");
    await waitFor(cdp, "(() => { const sr = document.getElementById('app-frame').contentDocument.querySelector('scion-status-check-card').shadowRoot; return sr.textContent.includes('owner-ok-2'); })()");
    await snap(cdp, "side-panel-12968.png");
    assert.strictEqual(await getOwnerExecutions(), 2);
    // 5. Place draft, focus, and interior caret in composer BEFORE asynchronous panel rebind to App B
    //    + late App A reply -> verify draft, focus, and interior caret survive the async panel update
    //    and no old content, mixed label, or replay occurs.
    const caretBefore = await cdp.eval("(() => { const ta = document.getElementById('composer'); ta.focus(); ta.value = 'Draft beside side panel'; ta.setSelectionRange(12, 12); return { focused: document.activeElement === ta, value: ta.value, start: ta.selectionStart, end: ta.selectionEnd }; })()");
    assert.strictEqual(caretBefore.focused, true);
    assert.strictEqual(caretBefore.start, 12);
    assert.strictEqual(caretBefore.end, 12);
    await cdp.eval("window.__testHost.launchTool('open_app_in_panel', { artifact_id: " + JSON.stringify(appB.artifact_id) + ", seq: 1 })");
    await cdp.eval("window.__testHost.deliverLateFakeWait()");
    await waitFor(cdp, "(() => { const d = document.getElementById('app-frame').contentDocument; const sr = d.querySelector('scion-status-check-card')?.shadowRoot; return d.getElementById('app-title').textContent === 'Beta Release Check' && Boolean(sr && sr.querySelector('button')); })()");
    const caretAfter = await cdp.eval("(() => { const ta = document.getElementById('composer'); return { focused: document.activeElement === ta, value: ta.value, start: ta.selectionStart, end: ta.selectionEnd }; })()");
    assert.strictEqual(caretAfter.focused, true, "composer must retain focus across async panel update");
    assert.strictEqual(caretAfter.value, "Draft beside side panel", "composer draft must survive async panel update");
    assert.strictEqual(caretAfter.start, 12, "composer interior caret start must survive async panel update");
    assert.strictEqual(caretAfter.end, 12, "composer interior caret end must survive async panel update");
    const rebindClean = await cdp.eval("(() => { const d = document.getElementById('app-frame').contentDocument; const sr = d.querySelector('scion-status-check-card')?.shadowRoot; return Boolean(sr) && !sr.textContent.includes('owner-ok-2'); })()");
    assert.strictEqual(rebindClean, true, "rebind must not show old App A result");
    assert.strictEqual(await getOwnerExecutions(), 2, "rebind must not replay");
    evidence.scenarios.side_panel_12968 = {
      viewport: "1280x800",
      composer_editable: true,
      composer_preserved_across_async_update: caretAfter,
      cancel_executions: 0,
      confirm_executions: 1,
      rebind_clean: true,
      late_reply_rejected: true,
      total_owner_executions: 2,
      pass: true
    };

    // === SCENARIO B1: Chat Fullscreen — Offered & Granted + Exit to Inline ===
    await openHost(cdp, "layout=chat&avail=inline,fullscreen&policy=grant", 1280, 800);
    const beforeRect = await cdp.eval("window.__testHost.getPaneRect()");
    await cdp.eval("window.__testHost.launchTool('open_app_fullscreen', { artifact_id: " + JSON.stringify(appA.artifact_id) + ", seq: 1 })");
    await waitFor(cdp, "window.__testHost.getHostMode() === 'fullscreen' && document.getElementById('app-frame').contentDocument.documentElement.dataset.displayMode === 'fullscreen'");
    await snap(cdp, "fullscreen-granted-12971.png");
    const fsRect = await cdp.eval("window.__testHost.getPaneRect()");
    assert.ok(fsRect.width > beforeRect.width && fsRect.width >= 1200, "fullscreen pane must visibly expand: " + JSON.stringify({ beforeRect, fsRect }));
    // Exit to inline: no repeated requestDisplayMode, inline geometry restored.
    await cdp.eval("window.__testHost.sendHostContext({ displayMode: 'inline' })");
    await waitFor(cdp, "document.getElementById('app-frame').contentDocument.documentElement.dataset.displayMode === 'inline'");
    const afterExitRect = await cdp.eval("window.__testHost.getPaneRect()");
    const fsGrantLog = await cdp.eval("window.__testHost.getLog()");
    assert.strictEqual(fsGrantLog.displayModeReqs.length, 1, "must request fullscreen exactly once");
    assert.ok(afterExitRect.width < fsRect.width, "must return to inline width after exit");
    evidence.scenarios.fullscreen_granted_and_exit = {
      before_rect: beforeRect,
      fullscreen_rect: fsRect,
      after_exit_rect: afterExitRect,
      display_mode_requests: fsGrantLog.displayModeReqs.length,
      pass: true
    };

    // === SCENARIO B2: Chat Fullscreen — Offered & Denied (controls stay usable) ===
    await openHost(cdp, "layout=chat&avail=inline,fullscreen&policy=deny", 1280, 800);
    await cdp.eval("window.__testHost.launchTool('open_app_fullscreen', { artifact_id: " + JSON.stringify(appA.artifact_id) + ", seq: 1 })");
    const denyBanner = await waitFor(cdp, "(() => { const d = document.getElementById('app-frame').contentDocument; const bar = d.getElementById('display-mode-bar'); return bar && !bar.hidden ? d.getElementById('display-mode-banner').textContent : ''; })()");
    assert.ok(denyBanner.toLowerCase().includes("declined"));
    const denyLog = await cdp.eval("window.__testHost.getLog()");
    assert.strictEqual(denyLog.displayModeReqs.length, 1);
    const denyUsable = await waitFor(cdp, "(() => { const sr = document.getElementById('app-frame').contentDocument.querySelector('scion-status-check-card')?.shadowRoot; const btn = sr && Array.from(sr.querySelectorAll('button')).find((b) => b.textContent.includes('Check owner')); return Boolean(btn && !btn.disabled); })()");
    assert.strictEqual(denyUsable, true);
    await snap(cdp, "fullscreen-denied-12971.png");
    evidence.scenarios.fullscreen_denied = {
      banner: denyBanner,
      display_mode_requests: 1,
      controls_usable: true,
      pass: true
    };

    // === SCENARIO B3: Chat Fullscreen — Absent / Unsupported ===
    await openHost(cdp, "layout=chat&avail=inline&policy=grant", 420, 720);
    await cdp.eval("window.__testHost.launchTool('open_app_fullscreen', { artifact_id: " + JSON.stringify(appA.artifact_id) + ", seq: 1 })");
    const absentBanner = await waitFor(cdp, "(() => { const d = document.getElementById('app-frame').contentDocument; const bar = d.getElementById('display-mode-bar'); return bar && !bar.hidden ? d.getElementById('display-mode-banner').textContent : ''; })()");
    assert.ok(absentBanner.toLowerCase().includes("not available"));
    const absentLog = await cdp.eval("window.__testHost.getLog()");
    assert.strictEqual(absentLog.displayModeReqs.length, 0);
    evidence.scenarios.fullscreen_absent = {
      viewport: "420x720",
      banner: absentBanner,
      display_mode_requests: 0,
      pass: true
    };

    console.log(JSON.stringify(evidence, null, 2));
  } finally {
    cdp.close();
    await new Promise((r) => {
      proc.once("exit", r);
      proc.kill("SIGTERM");
      setTimeout(r, 2000);
    });
  }
})().catch((e) => {
  console.error(e);
  process.exit(1);
});
`
