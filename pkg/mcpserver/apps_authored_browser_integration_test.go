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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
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

// TestMCPApps_IsolatedHubAndChromiumBrowser_AuthoredTicTacToe exercises the
// exact unchanged 6-file interactive-tictactoe bundle inside the served
// ui://scion/app-shell SDK shell running in headless Chromium against an
// isolated Hub, SQLite artifact store, blob storage, MCP server, and a
// deterministic Tic-Tac-Toe owner handler.
//
// It verifies:
//  1. Unchanged 6-file bundle loads in a sandbox="allow-scripts" srcdoc iframe
//     (opaque null origin; parent document & privileged MCP SDK unreachable).
//  2. MessageChannel scion.app.v1:bootstrap handshake with channels:["app"]
//     tolerates file:"srcdoc" and pushes initial validated state snapshot.
//  3. Theme token mapping for all 7 allowlisted --scion-* vars on initial dark
//     context + removal clearing on light snapshot without remounting or losing
//     a pending confirmation.
//  4. All 6 data-review-id targets match scion-review.json and remain inert in
//     app-only mode (contextmenu, Shift+F10, text selection, passive click = 0
//     proposals; tagged board-grid square still works in normal play).
//  5. Cancel = 0 app_action dispatches; Confirm = 1 dispatch, acceptance kept
//     pending, raw tool result canary kept outside the iframe, followed by a
//     fresh read-only pinned app_load pushing validated state rev 2 to the board.
//  6. Explicit fallback to generic <scion-typed-app-card> both via shell button
//     and automatically for an ineligible bundle without scion-app-helper.js.
//  7. Separate Web-mode check (channels:["app","review"], review armed):
//     clicking a playable square emits a review selection with tag="board-grid"
//     and produces zero app proposals.
//
// These are isolated Chromium test-host observations and remain distinct from
// native Antigravity Desktop host observations.
func TestMCPApps_IsolatedHubAndChromiumBrowser_AuthoredTicTacToe(t *testing.T) {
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

	// 1. Stand up isolated Hub + SQLite artifact store + local blob storage.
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
		Name: "Authored MCP Proof Project",
		Slug: "authored-mcp-" + projectID[:8],
	}); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	if err := st.CreateAgent(ctx, &store.Agent{
		ID:              agentID,
		Slug:            "tictactoe-owner",
		Name:            "Tic-Tac-Toe Owner",
		ProjectID:       projectID,
		OwnerID:         adaID,
		CreatedBy:       adaID,
		RuntimeBrokerID: "broker-1",
		Phase:           "running",
		MessageMode:     "project",
		RunID:           "run-ttt-1",
	}); err != nil {
		t.Fatalf("CreateAgent: %v", err)
	}
	if err := st.CreateUser(ctx, &store.User{
		ID:          adaID,
		Email:       "ada-ttt-" + adaID[:8] + "@example.com",
		DisplayName: "Ada Lovelace",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
		Kind:        store.UserKindHuman,
	}); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	appRole, err := st.CreateRoleDefinition(ctx, &store.RoleDefinition{
		Name:      "authored-ttt-viewer-" + projectID[:8],
		ScopeType: store.RoleScopeProject,
		Permissions: []string{
			"project.read",
			"artifact.read",
			"artifact.create",
			"artifact.write",
			"artifact.app.publish",
			"artifact.app.invoke",
			"artifact.app.respond",
			"agent.read",
			"agent.message",
		},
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
		Name:        "authored-ttt-owner-" + projectID[:8],
		ScopeType:   store.RoleScopeProject,
		Permissions: []string{"artifact.read", "artifact.create", "artifact.write", "artifact.app.publish", "artifact.app.respond"},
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

	adaToken, _, err := hubSrv.GetUserTokenService().MintAccessToken(hub.UserTokenSubject{
		UserID:      adaID,
		Email:       "ada-ttt-" + adaID[:8] + "@example.com",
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
			hub.ScopeProjectArtifactWrite,
			hub.ScopeProjectArtifactAppPublish,
			hub.ScopeProjectArtifactAppRespond,
		},
	}, "run-ttt-1")
	if err != nil {
		t.Fatalf("SignAgentToken: %v", err)
	}
	if err := st.CreateAgentCredential(ctx, agentCred); err != nil {
		t.Fatalf("CreateAgentCredential: %v", err)
	}

	// 2. Publish the exact unchanged 6-file interactive-tictactoe bundle through the real Hub HTTP API.
	fixtureDir := filepath.Join("testdata", "interactive-tictactoe")
	fileNames := []string{
		"index.html",
		"styles.css",
		"app.js",
		"scion-app-helper.js",
		"scion-app.json",
		"scion-review.json",
	}
	fileMediaTypes := map[string]string{
		"index.html":          "text/html",
		"styles.css":          "text/css",
		"app.js":              "text/javascript",
		"scion-app-helper.js": "text/javascript",
		"scion-app.json":      "application/json",
		"scion-review.json":   "application/json",
	}

	publishBundle := func(key, title string, files map[string][]byte, mediaTypes map[string]string) string {
		var manifestFiles []map[string]any
		for name, b := range files {
			sum := sha256.Sum256(b)
			manifestFiles = append(manifestFiles, map[string]any{
				"path":      name,
				"size":      len(b),
				"sha256":    hex.EncodeToString(sum[:]),
				"mediaType": mediaTypes[name],
			})
		}
		createBody, _ := json.Marshal(map[string]any{
			"key":   key,
			"title": title,
			"entry": "index.html",
			"app":   true,
			"files": manifestFiles,
		})
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/artifacts", bytes.NewReader(createBody))
		req.Header.Set("X-Scion-Agent-Token", agentToken)
		req.Header.Set("Content-Type", "application/json")
		hubSrv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusCreated {
			t.Fatalf("publish create %s: status=%d body=%s", key, rec.Code, rec.Body.String())
		}
		var created struct {
			Artifact struct {
				ID string `json:"id"`
			} `json:"artifact"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil || created.Artifact.ID == "" {
			t.Fatalf("decode created artifact %s: err=%v body=%s", key, err, rec.Body.String())
		}
		artID := created.Artifact.ID

		for name, b := range files {
			putRec := httptest.NewRecorder()
			putReq := httptest.NewRequest(http.MethodPut, "/api/v1/artifacts/"+artID+"/versions/1/files/"+name, bytes.NewReader(b))
			putReq.Header.Set("X-Scion-Agent-Token", agentToken)
			putReq.Header.Set("Content-Type", mediaTypes[name])
			hubSrv.Handler().ServeHTTP(putRec, putReq)
			if putRec.Code != http.StatusOK && putRec.Code != http.StatusNoContent {
				t.Fatalf("upload %s/%s: status=%d body=%s", key, name, putRec.Code, putRec.Body.String())
			}
		}

		finRec := httptest.NewRecorder()
		finReq := httptest.NewRequest(http.MethodPost, "/api/v1/artifacts/"+artID+"/versions/1/finalize", bytes.NewReader([]byte(`{"app":true}`)))
		finReq.Header.Set("X-Scion-Agent-Token", agentToken)
		finReq.Header.Set("Content-Type", "application/json")
		hubSrv.Handler().ServeHTTP(finRec, finReq)
		if finRec.Code != http.StatusOK {
			t.Fatalf("finalize %s: status=%d body=%s", key, finRec.Code, finRec.Body.String())
		}

		if _, err := artStore.PutGrant(ctx, &artifacts.Grant{
			ID:          uuid.NewString(),
			ArtifactID:  artID,
			SubjectKind: artifacts.SubjectScope,
			SubjectRef:  projectID,
			Permission:  artifacts.GrantRead,
			CreatedAt:   time.Now().UTC(),
		}, 100, true, &artifacts.Actor{Kind: artifacts.PrincipalKindAgent, Ref: agentID, Authority: "owner"}); err != nil {
			t.Fatalf("PutGrant %s: %v", key, err)
		}
		return artID
	}

	tttFiles := make(map[string][]byte, len(fileNames))
	for _, name := range fileNames {
		b, err := os.ReadFile(filepath.Join(fixtureDir, name))
		if err != nil {
			t.Fatalf("read fixture %s: %v", name, err)
		}
		tttFiles[name] = b
	}
	tttArtID := publishBundle("interactive-tictactoe", "Interactive Tic-Tac-Toe", tttFiles, fileMediaTypes)

	// Also publish an ineligible bundle (valid scion-app.json, but index.html has NO scion-app-helper.js)
	// to prove automatic fallback to <scion-typed-app-card>.
	ineligFiles := map[string][]byte{
		"index.html":     []byte(`<!doctype html><html><body><p>Static placeholder without helper</p></body></html>`),
		"scion-app.json": tttFiles["scion-app.json"],
	}
	ineligArtID := publishBundle("ineligible-ttt", "Ineligible Fallback App", ineligFiles, map[string]string{
		"index.html":     "text/html",
		"scion-app.json": "application/json",
	})

	// Also publish a pre-ready probe bundle that attempts to send propose BEFORE sending ready.
	preReadyFiles := map[string][]byte{
		"index.html": []byte(`<!doctype html><html><body><div id="probe-reply">waiting</div><script>
window.addEventListener("message", function (e) {
  var d = e && e.data;
  if (!d || d.type !== "scion.app.v1:bootstrap" || !e.ports || !e.ports[0]) return;
  var p = e.ports[0];
  p.onmessage = function (ev) {
    var m = ev && ev.data;
    if (m && m.correlationId === "pre-ready-1") {
      document.getElementById("probe-reply").textContent = m.type + ":" + (m.payload && m.payload.reason || "");
    }
  };
  p.start();
  p.postMessage({
    protocol: "scion.app.v1",
    mountId: d.mountId,
    generation: d.generation,
    type: "propose",
    correlationId: "pre-ready-1",
    payload: { action: "make_move", input: { cell: 0 } }
  });
});
</script></body></html>`),
		"scion-app.json": tttFiles["scion-app.json"],
	}
	preReadyArtID := publishBundle("pre-ready-probe", "Pre-Ready Proposal Probe", preReadyFiles, map[string]string{
		"index.html":     "text/html",
		"scion-app.json": "application/json",
	})

	// Seed initial shared state (rev 1) for both artifacts.
	var boardMu sync.Mutex
	boardState := map[string]any{
		"c0": "_", "c1": "_", "c2": "_",
		"c3": "_", "c4": "_", "c5": "_",
		"c6": "_", "c7": "_", "c8": "_",
		"turn":        "X",
		"status":      "playing",
		"win_line":    "none",
		"move_count":  0,
		"history":     "",
		"x_wins":      0,
		"o_wins":      0,
		"draws":       0,
		"game_number": 1,
	}
	putSharedState := func(artID string, stMap map[string]any) {
		body, _ := json.Marshal(stMap)
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPut, "/api/v1/artifacts/"+artID+"/app/state", bytes.NewReader(body))
		req.Header.Set("X-Scion-Agent-Token", agentToken)
		req.Header.Set("Content-Type", "application/json")
		hubSrv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("PUT app/state (%s): status=%d body=%s", artID, rec.Code, rec.Body.String())
		}
	}
	putSharedState(tttArtID, boardState)
	putSharedState(ineligArtID, boardState)
	putSharedState(preReadyArtID, boardState)

	// 3. Deterministic Tic-Tac-Toe owner handler with private result canary.
	const privateResultCanary = "PRIVATE_TOOL_RESULT_CANARY_987654"
	coords := []string{"A1", "B1", "C1", "A2", "B2", "C2", "A3", "B3", "C3"}

	transport := &countingAppTransport{
		placement: artifactapps.TargetPlacement{
			AgentID:    agentID,
			ProjectID:  projectID,
			RunID:      "run-ttt-1",
			BrokerID:   "broker-1",
			Running:    true,
			Compatible: true,
		},
		dispatched: make(chan artifactapps.AppReferenceDelivery, 16),
	}
	hubSrv.SetArtifactAppTransport(transport)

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
			claimed, err := artStore.ClaimNextAppRequest(ctx, agentID, "run-ttt-1", "broker-1", 30*time.Second, time.Now().UTC())
			if err != nil || claimed == nil {
				continue
			}
			ownerExecutions.Add(1)

			var inputMap map[string]any
			_ = json.Unmarshal([]byte(claimed.InputJSON), &inputMap)

			boardMu.Lock()
			var resObj map[string]any
			if claimed.Action == "make_move" {
				cellIdx := int(inputMap["cell"].(float64))
				turn := boardState["turn"].(string)
				boardState[fmt.Sprintf("c%d", cellIdx)] = turn
				mc := boardState["move_count"].(int) + 1
				boardState["move_count"] = mc
				hist := boardState["history"].(string)
				entry := turn + ":" + coords[cellIdx]
				if hist == "" {
					boardState["history"] = entry
				} else {
					boardState["history"] = hist + "," + entry
				}
				if turn == "X" {
					boardState["turn"] = "O"
				} else {
					boardState["turn"] = "X"
				}
				// Detect win lines so a full 5-move game reaches x_wins / o_wins / draw.
				winLines := map[string][3]int{
					"r0": {0, 1, 2}, "r1": {3, 4, 5}, "r2": {6, 7, 8},
					"c0": {0, 3, 6}, "c1": {1, 4, 7}, "c2": {2, 5, 8},
					"d0": {0, 4, 8}, "d1": {2, 4, 6},
				}
				won := false
				for wl, idx := range winLines {
					a := boardState[fmt.Sprintf("c%d", idx[0])].(string)
					b := boardState[fmt.Sprintf("c%d", idx[1])].(string)
					c := boardState[fmt.Sprintf("c%d", idx[2])].(string)
					if a == turn && b == turn && c == turn {
						boardState["win_line"] = wl
						if turn == "X" {
							boardState["status"] = "x_wins"
							boardState["x_wins"] = boardState["x_wins"].(int) + 1
						} else {
							boardState["status"] = "o_wins"
							boardState["o_wins"] = boardState["o_wins"].(int) + 1
						}
						won = true
						break
					}
				}
				if !won && mc == 9 {
					boardState["status"] = "draw"
					boardState["draws"] = boardState["draws"].(int) + 1
				}
				putSharedState(claimed.ArtifactID, boardState)
				resObj = map[string]any{
					"ok":            true,
					"error_code":    "none",
					"message":       "Played " + entry + " (" + privateResultCanary + ")",
					"board_summary": entry,
				}
			} else if claimed.Action == "new_game" {
				for i := 0; i < 9; i++ {
					boardState[fmt.Sprintf("c%d", i)] = "_"
				}
				boardState["turn"] = "X"
				boardState["status"] = "playing"
				boardState["win_line"] = "none"
				boardState["move_count"] = 0
				boardState["history"] = ""
				boardState["game_number"] = boardState["game_number"].(int) + 1
				putSharedState(claimed.ArtifactID, boardState)
				resObj = map[string]any{
					"ok":          true,
					"error_code":  "none",
					"message":     "Started game (" + privateResultCanary + ")",
					"game_number": boardState["game_number"].(int),
				}
			} else {
				resObj = map[string]any{
					"ok":         true,
					"error_code": "none",
					"message":    "ok (" + privateResultCanary + ")",
				}
			}
			boardMu.Unlock()

			respBody, _ := json.Marshal(map[string]any{"result": resObj})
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

	// 4. Stand up real MCP server backed by the isolated Hub.
	backend := mcpserver.NewBackend(mcpserver.BackendOptions{
		HubBaseURL:           "http://in-process",
		Transport:            &mcpserver.InProcessTransport{Handler: hubSrv.Handler()},
		DisableTransportAuth: true,
		ExperimentChecker: func(_ context.Context, _ mcpserver.Credential, name string) (bool, error) {
			return name == experiments.MCPServer || name == experiments.ArtifactsApps, nil
		},
	})
	mcpSrv, err := mcpserver.New(mcpserver.Options{
		Backend:    backend,
		WebBaseURL: "https://web.example.test",
		VerifyInteractiveHost: func(context.Context, *mcp.CallToolRequest) bool {
			return true
		},
	})
	if err != nil {
		t.Fatalf("mcpserver.New: %v", err)
	}
	mcpTS := httptest.NewServer(mcpSrv.Handler())
	t.Cleanup(mcpTS.Close)

	client := mcp.NewClient(&mcp.Implementation{Name: "chromium-authored-host", Version: "1.0.0"}, &mcp.ClientOptions{
		Capabilities: &mcp.ClientCapabilities{
			Extensions: map[string]any{mcpserver.MCPAppsExtensionID: map[string]any{}},
		},
	})
	sess, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:   mcpTS.URL + "/mcp",
		HTTPClient: &http.Client{Transport: authoredBearerRT{base: mcpTS.Client().Transport, token: adaToken}},
	}, nil)
	if err != nil {
		t.Fatalf("client.Connect: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })

	// Read the real served ui://scion/app-shell resource.
	shellRes, err := sess.ReadResource(ctx, &mcp.ReadResourceParams{URI: mcpserver.MCPAppShellResourceURI})
	if err != nil || len(shellRes.Contents) != 1 {
		t.Fatalf("ReadResource(%s): err=%v res=%+v", mcpserver.MCPAppShellResourceURI, err, shellRes)
	}
	servedShellHTML := shellRes.Contents[0].Text

	// Also fetch the inlined srcdoc HTML for the standalone Web review-armed check.
	loadRes, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name: "app_load",
		Arguments: map[string]any{
			"artifact_id":    tttArtID,
			"seq":            1,
			"mount_id":       "web-review-check-mount",
			"include_bundle": true,
		},
	})
	if err != nil || loadRes.IsError {
		t.Fatalf("app_load for web review check: err=%v res=%+v", err, loadRes)
	}
	metaBytes, _ := json.Marshal(loadRes.Meta["scion/app"])
	var loadedCheck mcpserver.AppLoadResult
	if err := json.Unmarshal(metaBytes, &loadedCheck); err != nil || loadedCheck.AuthoredBundle == nil {
		t.Fatalf("expected authoredBundle in app_load meta: err=%v loaded=%+v", err, loadedCheck)
	}
	derivedSrcdocHTML := loadedCheck.AuthoredBundle.SrcdocHTML

	// 5. Local test-host HTTP server serving the real ui://scion/app-shell + MCP bridge + Web review check harness.
	hostMux := http.NewServeMux()
	hostMux.HandleFunc("/shell", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(servedShellHTML))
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
	hostMux.HandleFunc("/host", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = fmt.Fprint(w, authoredTestHostHTML)
	})
	hostMux.HandleFunc("/web-review-check", func(w http.ResponseWriter, r *http.Request) {
		mode := r.URL.Query().Get("mode")
		var (
			stateRev  int
			stateJSON []byte
		)
		if mode == "unfinished" {
			// Unfinished playing board for testing armed Review on a legal empty square (B2 = cell 4).
			stateRev = 1
			stateJSON, _ = json.Marshal(map[string]any{
				"c0": "_", "c1": "_", "c2": "_",
				"c3": "_", "c4": "_", "c5": "_",
				"c6": "_", "c7": "_", "c8": "_",
				"turn":        "X",
				"status":      "playing",
				"win_line":    "none",
				"move_count":  0,
				"history":     "",
				"x_wins":      0,
				"o_wins":      0,
				"draws":       0,
				"game_number": 1,
			})
		} else {
			// Fetch the live Hub shared state via surface="web" app/load on the same pinned version
			// to verify saved-state parity without replay.
			loadBody, _ := json.Marshal(map[string]any{
				"seq":     1,
				"mountId": "web-reopen-check-mount",
				"surface": artifacts.AppSurfaceWeb,
			})
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/api/v1/artifacts/"+tttArtID+"/app/load", bytes.NewReader(loadBody))
			req.Header.Set("Authorization", "Bearer "+adaToken)
			req.Header.Set("Content-Type", "application/json")
			hubSrv.Handler().ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				http.Error(w, fmt.Sprintf("web app/load failed: %d %s", rec.Code, rec.Body.String()), http.StatusInternalServerError)
				return
			}
			var webLoaded struct {
				State         json.RawMessage `json:"state"`
				StateRevision int             `json:"stateRevision"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &webLoaded); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			stateRev = webLoaded.StateRevision
			stateJSON = webLoaded.State
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		srcdocJSON, _ := json.Marshal(derivedSrcdocHTML)
		_, _ = fmt.Fprintf(w, webReviewArmedCheckHTML, string(srcdocJSON), stateRev, string(stateJSON))
	})
	hostTS := httptest.NewServer(hostMux)
	t.Cleanup(hostTS.Close)

	// 6. Launch headless Chromium and run all assertions via CDP.
	tmpProfile := t.TempDir()
	driverScript := fmt.Sprintf(
		authoredChromiumDriverJS,
		chromiumBin,
		tmpProfile,
		hostTS.URL,
		tttArtID,
		ineligArtID,
		preReadyArtID,
		privateResultCanary,
	)
	cmd := exec.CommandContext(ctx, nodeBin, "-e", driverScript)
	out, err := cmd.CombinedOutput()
	t.Logf("Authored Tic-Tac-Toe Chromium verification output:\n%s", string(out))
	if err != nil {
		t.Fatalf("Authored Tic-Tac-Toe Chromium verification failed: %v", err)
	}
}

const authoredTestHostHTML = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<title>Authored MCP Apps Test Host</title>
<style>
body{margin:0;padding:12px;font-family:system-ui,sans-serif;background:#e2e8f0}
#app-frame{width:540px;height:760px;border:1px solid #94a3b8;display:block;background:#fff}
</style>
</head>
<body>
<iframe id="app-frame" src="/shell"></iframe>
<script>
(function() {
  const frame = document.getElementById("app-frame");
  let initialized = false;
  let holdNextAppAction = false;
  let heldActionRelease = null;
  let actionHeld = false;
  const log = { toolCalls: [], sizeChanges: [] };
  const initialHostContext = {
    theme: "dark",
    displayMode: "inline",
    availableDisplayModes: ["inline", "fullscreen"],
    styles: {
      variables: {
        "--color-background-primary": "#101828",
        "--color-background-secondary": "#1d2939",
        "--color-text-primary": "#f9fafb",
        "--color-text-secondary": "#d0d5dd",
        "--color-border-secondary": "#344054",
        "--color-ring-primary": "#38bdf8",
        "--color-background-info": "rgba(56, 189, 248, 0.22)"
      }
    }
  };

  window.__testHost = {
    isInitialized: () => initialized,
    getLog: () => log,
    holdNextAction: () => { holdNextAppAction = true; actionHeld = false; heldActionRelease = null; },
    isActionHeld: () => actionHeld,
    releaseHeldAction: () => { if (heldActionRelease) { const fn = heldActionRelease; heldActionRelease = null; fn(); } },
    sendHostContext: (ctx) => {
      frame.contentWindow.postMessage({
        jsonrpc: "2.0",
        method: "ui/notifications/host-context-changed",
        params: ctx
      }, "*");
    },
    launchTool: async (name, args) => {
      frame.contentWindow.postMessage({
        jsonrpc: "2.0",
        method: "ui/notifications/tool-input",
        params: { arguments: args || {} }
      }, "*");
      const resp = await fetch("/bridge/call", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ name, arguments: args || {} })
      });
      const result = await resp.json();
      frame.contentWindow.postMessage({
        jsonrpc: "2.0",
        method: "ui/notifications/tool-result",
        params: result
      }, "*");
      return result;
    }
  };

  window.addEventListener("message", async (ev) => {
    if (ev.source !== frame.contentWindow || !ev.data || ev.data.jsonrpc !== "2.0") return;
    const msg = ev.data;
    if (msg.method === "ui/initialize") {
      frame.contentWindow.postMessage({
        jsonrpc: "2.0",
        id: msg.id,
        result: {
          protocolVersion: "2026-01-26",
          hostInfo: { name: "chromium-authored-host", version: "1.0.0" },
          hostCapabilities: { openLinks: {} },
          hostContext: initialHostContext
        }
      }, "*");
      return;
    }
    if (msg.method === "ui/notifications/initialized") {
      initialized = true;
      return;
    }
    if (msg.method === "ui/notifications/size-changed") {
      log.sizeChanges.push(msg.params);
      return;
    }
    if (msg.method === "tools/call") {
      const p = msg.params || {};
      log.toolCalls.push({ name: p.name, args: p.arguments || {} });
      const resp = await fetch("/bridge/call", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ name: p.name, arguments: p.arguments || {} })
      });
      const result = await resp.json();
      if (p.name === "app_action" && holdNextAppAction) {
        holdNextAppAction = false;
        actionHeld = true;
        await new Promise((resolve) => { heldActionRelease = resolve; });
      }
      frame.contentWindow.postMessage({ jsonrpc: "2.0", id: msg.id, result }, "*");
    }
  });
})();
</script>
</body>
</html>`

const webReviewArmedCheckHTML = `<!doctype html>
<html lang="en">
<head><meta charset="utf-8"><title>Web Review Armed Check</title></head>
<body>
<iframe id="web-frame" sandbox="allow-scripts" style="width:540px;height:700px;border:0"></iframe>
<script>
(function() {
  const srcdocHtml = %s;
  const liveStateRev = %d;
  const liveStateObj = %s;
  const frame = document.getElementById("web-frame");
  const received = { ready: false, reviewSelections: [], appProposals: [] };
  let port1 = null;
  window.__webReviewCheck = {
    getReceived: () => received,
    armReview: () => {
      port1.postMessage({
        protocol: "scion.review.v1",
        mountId: "web-mount-1",
        generation: 1,
        type: "enable"
      });
      port1.postMessage({
        protocol: "scion.review.v1",
        mountId: "web-mount-1",
        generation: 1,
        type: "arm"
      });
    },
    disableReview: () => {
      port1.postMessage({
        protocol: "scion.review.v1",
        mountId: "web-mount-1",
        generation: 1,
        type: "disable"
      });
    }
  };
  frame.addEventListener("load", () => {
    const ch = new MessageChannel();
    port1 = ch.port1;
    port1.onmessage = (ev) => {
      const m = ev.data || {};
      if (m.protocol === "scion.app.v1" && m.type === "ready") {
        received.ready = true;
        port1.postMessage({
          protocol: "scion.app.v1",
          mountId: "web-mount-1",
          generation: 1,
          type: "state",
          correlationId: "web:state-" + liveStateRev,
          payload: {
            revision: liveStateRev,
            state: liveStateObj
          }
        });
      } else if (m.protocol === "scion.app.v1" && m.type === "propose") {
        received.appProposals.push(m);
      } else if (m.protocol === "scion.review.v1" && m.type === "selection") {
        received.reviewSelections.push(m);
      }
    };
    port1.start();
    frame.contentWindow.postMessage({
      type: "scion.app.v1:bootstrap",
      mountId: "web-mount-1",
      generation: 1,
      theme: "light",
      tokens: {},
      channels: ["app", "review"]
    }, "*", [ch.port2]);
  });
  frame.srcdoc = srcdocHtml;
})();
</script>
</body>
</html>`

const authoredChromiumDriverJS = `
const assert = require("assert");
const { spawn } = require("child_process");

const CHROMIUM = %q;
const PROFILE = %q;
const BASE = %q;
const TTT_ART_ID = %q;
const INELIG_ART_ID = %q;
const PREREADY_ART_ID = %q;
const CANARY = %q;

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
    this.contexts = new Map();
    this.sessions = new Map();
    this.ready = new Promise((resolve, reject) => {
      this.ws.addEventListener("open", resolve);
      this.ws.addEventListener("error", reject);
    });
    this.ws.addEventListener("message", (ev) => {
      const msg = JSON.parse(ev.data);
      const sid = msg.sessionId || "";
      if (msg.method === "Target.attachedToTarget" && msg.params && msg.params.sessionId) {
        this.sessions.set(msg.params.sessionId, msg.params.targetInfo || {});
        this.send("Runtime.enable", {}, msg.params.sessionId).catch(() => {});
      } else if (msg.method === "Target.detachedFromTarget" && msg.params && msg.params.sessionId) {
        const dSid = msg.params.sessionId;
        this.sessions.delete(dSid);
        for (const [k, v] of this.contexts.entries()) {
          if (v.sessionId === dSid) this.contexts.delete(k);
        }
      } else if (msg.method === "Runtime.executionContextCreated" && msg.params && msg.params.context) {
        const c = msg.params.context;
        this.contexts.set(sid + ":" + c.id, { ...c, sessionId: sid });
      } else if (msg.method === "Runtime.executionContextDestroyed" && msg.params) {
        this.contexts.delete(sid + ":" + msg.params.executionContextId);
      } else if (msg.method === "Runtime.executionContextsCleared") {
        for (const [k, v] of this.contexts.entries()) {
          if (v.sessionId === sid) this.contexts.delete(k);
        }
      }
      if (msg.id && this.pending.has(msg.id)) {
        const p = this.pending.get(msg.id);
        this.pending.delete(msg.id);
        if (msg.error) p.reject(new Error(msg.error.message));
        else p.resolve(msg.result);
      }
    });
  }
  async send(method, params = {}, sessionId = "") {
    await this.ready;
    const id = this.nextId++;
    return new Promise((resolve, reject) => {
      this.pending.set(id, { resolve, reject });
      const payload = { id, method, params };
      if (sessionId) payload.sessionId = sessionId;
      this.ws.send(JSON.stringify(payload));
    });
  }
  async eval(expr, ctxRef) {
    const params = { expression: expr, awaitPromise: true, returnByValue: true };
    let sessionId = "";
    if (ctxRef && typeof ctxRef === "object") {
      params.contextId = ctxRef.id;
      sessionId = ctxRef.sessionId || "";
    } else if (typeof ctxRef === "number") {
      params.contextId = ctxRef;
    }
    const res = await this.send("Runtime.evaluate", params, sessionId);
    if (res.exceptionDetails) {
      throw new Error("eval failed: " + JSON.stringify(res.exceptionDetails));
    }
    return res.result ? res.result.value : undefined;
  }
  findSrcdocContextId() {
    for (const c of this.contexts.values()) {
      if (c.origin === "null" || (c.auxData && c.auxData.isDefault && c.origin === "://")) {
        return c.id;
      }
    }
    // Fallback: inspect frame tree for about:srcdoc
    return null;
  }
  close() { this.ws.close(); }
}

async function waitFor(fn, label, timeoutMs = 12000) {
  const start = Date.now();
  while (Date.now() - start < timeoutMs) {
    const val = await fn();
    if (val) return val;
    await new Promise((r) => setTimeout(r, 50));
  }
  throw new Error("waitFor timed out: " + label);
}

async function getOwnerExecutions() {
  const m = await (await fetch(BASE + "/metrics")).json();
  return m.owner_executions;
}

(async () => {
  const { proc, pageWsUrl } = await startChromium();
  const cdp = new CDP(pageWsUrl);
  try {
    await cdp.send("Page.enable");
    await cdp.send("Runtime.enable");
    await cdp.send("Target.setAutoAttach", { autoAttach: true, waitForDebuggerOnStart: false, flatten: true });
    await cdp.send("Emulation.setDeviceMetricsOverride", { width: 1280, height: 900, deviceScaleFactor: 1, mobile: false });

    // === Part 1: Isolated MCP Apps host rendering unchanged interactive-tictactoe ===
    await cdp.send("Page.navigate", { url: BASE + "/host" });
    await waitFor(() => cdp.eval("Boolean(window.__testHost && window.__testHost.isInitialized())"), "host init");

    // Instrument shell's MessagePort.prototype.postMessage to inspect every frame-bound message.
    await cdp.eval([
      "(() => {",
      "  const w = document.getElementById('app-frame').contentWindow;",
      "  w.__frameBoundMessages = [];",
      "  const orig = w.MessagePort.prototype.postMessage;",
      "  w.MessagePort.prototype.postMessage = function(msg) {",
      "    try { w.__frameBoundMessages.push(JSON.stringify(msg)); } catch (_) {}",
      "    return orig.apply(this, arguments);",
      "  };",
      "})()"
    ].join("\n"));

    // 1a. Verify pre-ready proposals are rejected with reason=not_ready and 0 dispatches.
    await cdp.eval("window.__testHost.launchTool('open_app', { artifact_id: " + JSON.stringify(PREREADY_ART_ID) + ", seq: 1 })");
    const preReadyReply = await waitFor(async () => {
      for (const c of cdp.contexts.values()) {
        try {
          const txt = await cdp.eval("document.getElementById('probe-reply') && document.getElementById('probe-reply').textContent", c);
          if (txt && txt !== "waiting") return txt;
        } catch (_) {}
      }
      return null;
    }, "pre-ready rejection reply");
    assert.strictEqual(preReadyReply, "failed:not_ready", "pre-ready propose must be rejected with failed:not_ready");
    assert.strictEqual(await getOwnerExecutions(), 0, "pre-ready propose must trigger 0 owner executions");

    // 1b. Launch unchanged interactive-tictactoe.
    await cdp.eval("window.__testHost.launchTool('open_app', { artifact_id: " + JSON.stringify(TTT_ART_ID) + ", seq: 1 })");

    // Wait for opaque-origin srcdoc iframe execution context and Live badge.
    const srcdocCtxId = await waitFor(async () => {
      for (const c of cdp.contexts.values()) {
        try {
          const badge = await cdp.eval("document.getElementById('conn-badge') && document.getElementById('conn-badge').textContent", c);
          if (badge === "Live") return c;
        } catch (_) {}
      }
      return null;
    }, "srcdoc iframe Live", 10000);

    // Verify sandbox attribute on the authored iframe (allow-scripts ONLY, no allow-same-origin).
    const shellSandbox = await cdp.eval([
      "(() => {",
      "  const shellDoc = document.getElementById('app-frame').contentDocument;",
      "  const ifr = shellDoc.querySelector('iframe.authored-app-frame');",
      "  return ifr ? { sandbox: ifr.getAttribute('sandbox'), hasSrcdoc: ifr.hasAttribute('srcdoc') } : null;",
      "})()"
    ].join("\n"));
    assert.strictEqual(shellSandbox.sandbox, "allow-scripts", "iframe must be sandbox=allow-scripts without allow-same-origin");
    assert.strictEqual(shellSandbox.hasSrcdoc, true, "iframe must use srcdoc");

    // Verify script isolation inside the opaque-origin srcdoc iframe.
    const isolationCheck = await cdp.eval([
      "(() => {",
      "  let parentBlocked = false;",
      "  try { void window.parent.document.title; } catch (e) { parentBlocked = true; }",
      "  return {",
      "    origin: window.location.origin,",
      "    pathname: window.location.pathname,",
      "    parentBlocked,",
      "    hasReady: Boolean(window.scionApp && window.scionApp.isReady()),",
      "    reviewArmed: Boolean(window.scionApp && window.scionApp.isReviewArmed()),",
      "    revText: document.getElementById('state-rev').textContent,",
      "    turnText: document.getElementById('turn-text').textContent",
      "  };",
      "})()"
    ].join("\n"), srcdocCtxId);
    assert.strictEqual(isolationCheck.origin, "null", "srcdoc iframe must have opaque null origin");
    assert.strictEqual(isolationCheck.parentBlocked, true, "srcdoc iframe must not access parent shell DOM");
    assert.strictEqual(isolationCheck.hasReady, true, "scionApp must be ready");
    assert.strictEqual(isolationCheck.reviewArmed, false, "review must remain inert in app-only host");
    assert.strictEqual(isolationCheck.revText, "rev 1", "initial shared state rev 1 must be pushed");

    // Verify all 6 data-review-id targets are preserved in the srcdoc DOM.
    const domReviewIds = await cdp.eval("Array.from(document.querySelectorAll('[data-review-id]')).map(el => el.getAttribute('data-review-id')).sort()", srcdocCtxId);
    assert.deepStrictEqual(domReviewIds, ["board-grid", "controls-bar", "game-header", "move-history", "scoreboard", "turn-banner"]);

    // Verify all 7 allowlisted --scion-* theme tokens mapped from initial dark host context.
    const darkTheme = await cdp.eval([
      "(() => {",
      "  const s = document.documentElement.style;",
      "  return {",
      "    theme: document.documentElement.getAttribute('data-scion-theme'),",
      "    surface: s.getPropertyValue('--scion-surface'),",
      "    surfaceSubtle: s.getPropertyValue('--scion-surface-subtle'),",
      "    text: s.getPropertyValue('--scion-text'),",
      "    textSecondary: s.getPropertyValue('--scion-text-secondary'),",
      "    divider: s.getPropertyValue('--scion-divider'),",
      "    accent: s.getPropertyValue('--scion-accent'),",
      "    selectionFill: s.getPropertyValue('--scion-selection-fill')",
      "  };",
      "})()"
    ].join("\n"), srcdocCtxId);
    assert.strictEqual(darkTheme.theme, "dark");
    assert.strictEqual(darkTheme.surface, "#101828");
    assert.strictEqual(darkTheme.surfaceSubtle, "#1d2939");
    assert.strictEqual(darkTheme.text, "#f9fafb");
    assert.strictEqual(darkTheme.textSecondary, "#d0d5dd");
    assert.strictEqual(darkTheme.divider, "#344054");
    assert.strictEqual(darkTheme.accent, "#38bdf8");
    assert.strictEqual(darkTheme.selectionFill, "rgba(56, 189, 248, 0.22)");

    // Verify text selection, contextmenu, Shift+F10, and clicking passive tagged element produce 0 proposals.
    await cdp.eval([
      "(() => {",
      "  const hdr = document.querySelector('[data-review-id=\"game-header\"]');",
      "  hdr.click();",
      "  hdr.dispatchEvent(new MouseEvent('contextmenu', { bubbles: true, cancelable: true }));",
      "  hdr.dispatchEvent(new KeyboardEvent('keydown', { key: 'F10', shiftKey: true, bubbles: true, cancelable: true }));",
      "  const sel = window.getSelection();",
      "  const range = document.createRange();",
      "  range.selectNodeContents(hdr);",
      "  sel.removeAllRanges();",
      "  sel.addRange(range);",
      "  document.dispatchEvent(new Event('selectionchange'));",
      "  sel.removeAllRanges();",
      "})()"
    ].join("\n"), srcdocCtxId);
    const reviewBarAfterNoise = await cdp.eval("!document.getElementById('app-frame').contentDocument.getElementById('authored-review-bar').hidden");
    assert.strictEqual(reviewBarAfterNoise, false, "review gestures and passive tagged clicks must not open confirmation");
    assert.strictEqual(await getOwnerExecutions(), 0);

    // Click legal move Cell A1 (index 0) inside data-review-id="board-grid" -> opens trusted confirmation bar.
    await cdp.eval("document.querySelector('button.cell[data-cell=\"0\"]').click()", srcdocCtxId);
    await waitFor(() => cdp.eval("!document.getElementById('app-frame').contentDocument.getElementById('authored-review-bar').hidden"), "review bar open");

    // Verify skip checkbox uses the manifest action label generically ("Play cell").
    const skipLabelText = await cdp.eval("document.getElementById('app-frame').contentDocument.getElementById('authored-review-skip-label').textContent");
    assert.ok(skipLabelText.includes("Play cell"), "skip label must name declared action label, got: " + skipLabelText);

    // While confirmation is pending, switch to light theme omitting accent & selectionFill:
    // verify overrides clear without remounting or losing the pending confirmation!
    await cdp.eval("window.__testHost.sendHostContext(" + JSON.stringify({
      theme: "light",
      styles: {
        variables: {
          "--color-background-primary": "#ffffff",
          "--color-background-secondary": "#f8fafc",
          "--color-text-primary": "#0f172a",
          "--color-text-secondary": "#475569",
          "--color-border-secondary": "#cbd5e1"
        }
      }
    }) + ")");
    const lightTheme = await waitFor(async () => {
      const t = await cdp.eval([
        "(() => {",
        "  const s = document.documentElement.style;",
        "  return {",
        "    theme: document.documentElement.getAttribute('data-scion-theme'),",
        "    surface: s.getPropertyValue('--scion-surface'),",
        "    accent: s.getPropertyValue('--scion-accent'),",
        "    selectionFill: s.getPropertyValue('--scion-selection-fill')",
        "  };",
        "})()"
      ].join("\n"), srcdocCtxId);
      return t.theme === "light" ? t : null;
    }, "light theme applied");
    assert.strictEqual(lightTheme.surface, "#ffffff");
    assert.strictEqual(lightTheme.accent, "", "removed --scion-accent override must be cleared");
    assert.strictEqual(lightTheme.selectionFill, "", "removed --scion-selection-fill override must be cleared");
    const stillPending = await cdp.eval("!document.getElementById('app-frame').contentDocument.getElementById('authored-review-bar').hidden");
    assert.strictEqual(stillPending, true, "theme update must not cancel pending confirmation");

    // Cancel -> 0 app_action dispatches.
    await cdp.eval("document.getElementById('app-frame').contentDocument.getElementById('authored-review-cancel-btn').click()");
    await waitFor(() => cdp.eval("document.getElementById('app-frame').contentDocument.getElementById('authored-review-bar').hidden"), "review bar closed after cancel");
    const logAfterCancel = await cdp.eval("window.__testHost.getLog()");
    assert.strictEqual(logAfterCancel.toolCalls.filter(c => c.name === "app_action").length, 0, "Cancel must dispatch 0 app_action calls");
    assert.strictEqual(await getOwnerExecutions(), 0, "Cancel must execute 0 owner calls");

    // Reload during a pending confirmation must retire the authored mount, clear pending choice, and dispatch 0 moves.
    await cdp.eval("document.querySelector('button.cell[data-cell=\"0\"]').click()", srcdocCtxId);
    await waitFor(() => cdp.eval("!document.getElementById('app-frame').contentDocument.getElementById('authored-review-bar').hidden"), "review bar open before reload");
    await cdp.eval([
      "(() => {",
      "  const ifr = document.getElementById('app-frame').contentDocument.querySelector('iframe.authored-app-frame');",
      "  ifr.srcdoc = ifr.srcdoc;",
      "})()"
    ].join("\n"));
    await waitFor(() => cdp.eval([
      "(() => {",
      "  const d = document.getElementById('app-frame').contentDocument;",
      "  return d.getElementById('authored-app-mount').hidden && d.getElementById('authored-review-bar').hidden && !d.querySelector('iframe.authored-app-frame') && Boolean(d.querySelector('scion-typed-app-card'));",
      "})()"
    ].join("\n")), "authored mount retired on second load during pending confirmation");
    assert.strictEqual(await getOwnerExecutions(), 0, "reload during pending move must dispatch 0 moves");

    // Fresh trusted mount after reload retirement to play the full 5-move X-win game.
    await cdp.eval("window.__testHost.launchTool('open_app', { artifact_id: " + JSON.stringify(TTT_ART_ID) + ", seq: 1 })");
    const gameCtxId = await waitFor(async () => {
      for (const c of cdp.contexts.values()) {
        try {
          const badge = await cdp.eval("document.getElementById('conn-badge') && document.getElementById('conn-badge').textContent", c);
          if (badge === "Live") return c;
        } catch (_) {}
      }
      return null;
    }, "fresh authored mount Live");

    // Full playable 5-move X-win game (A1, A2, B1, B2, C1 -> X wins on r0):
    // Move 1 (A1, cell 0): opt into skipping confirmation for Play cell ("make_move") and Confirm.
    const timings = [];
    await cdp.eval("document.querySelector('button.cell[data-cell=\"0\"]').click()", gameCtxId);
    await waitFor(() => cdp.eval("!document.getElementById('app-frame').contentDocument.getElementById('authored-review-bar').hidden"), "review bar reopen");
    await cdp.eval("document.getElementById('app-frame').contentDocument.getElementById('authored-review-skip-input').checked = true");
    const m1Start = Date.now();
    await cdp.eval("document.getElementById('app-frame').contentDocument.getElementById('authored-review-confirm-btn').click()");
    await waitFor(async () => (await cdp.eval("document.getElementById('state-rev').textContent", gameCtxId)) === "rev 2", "state rev 2 pushed");
    timings.push({ move: 1, coord: "A1", confirmed: true, totalMs: Date.now() - m1Start });

    // Verify persistent warning banner is visible for Play cell.
    const skipBannerState = await cdp.eval([
      "(() => {",
      "  const d = document.getElementById('app-frame').contentDocument;",
      "  return { visible: !d.getElementById('authored-skip-banner').hidden, text: d.getElementById('authored-skip-text').textContent };",
      "})()"
    ].join("\n"));
    assert.strictEqual(skipBannerState.visible, true, "skip warning banner must be visible when opt-out is active");
    assert.ok(skipBannerState.text.includes("Play cell"), "skip banner must name opted-out action");

    // Verify New Game and Reset Scores STILL require explicit confirmation (per-action scope!).
    await cdp.eval("document.getElementById('btn-reset-all').click()", gameCtxId);
    await waitFor(() => cdp.eval("!document.getElementById('app-frame').contentDocument.getElementById('authored-review-bar').hidden"), "reset_scores still prompts");
    await cdp.eval("document.getElementById('app-frame').contentDocument.getElementById('authored-review-cancel-btn').click()");
    await waitFor(() => cdp.eval("document.getElementById('app-frame').contentDocument.getElementById('authored-review-bar').hidden"), "reset_scores cancelled");
    assert.strictEqual(await getOwnerExecutions(), 1, "cancelling reset_scores must not execute");

    // Moves 2-5 (A2=3, B1=1, B2=4, C1=2): one click each, 0 confirmation prompts, measure latency!
    const followUpMoves = [
      { move: 2, cell: 3, coord: "A2", wantRev: "rev 3" },
      { move: 3, cell: 1, coord: "B1", wantRev: "rev 4" },
      { move: 4, cell: 4, coord: "B2", wantRev: "rev 5" },
      { move: 5, cell: 2, coord: "C1", wantRev: "rev 6" }
    ];
    for (const mv of followUpMoves) {
      const t0 = Date.now();
      await cdp.eval("document.querySelector('button.cell[data-cell=\"" + mv.cell + "\"]').click()", gameCtxId);
      await waitFor(async () => {
        const fb = await cdp.eval("document.getElementById('feedback').textContent", gameCtxId);
        return Boolean(fb && fb.length > 0);
      }, "pending DOM feedback move " + mv.move);
      const domFeedbackMs = Date.now() - t0;
      const barHidden = await cdp.eval("document.getElementById('app-frame').contentDocument.getElementById('authored-review-bar').hidden");
      assert.strictEqual(barHidden, true, "opted-out move " + mv.move + " must not show confirmation bar");
      await waitFor(async () => (await cdp.eval("document.getElementById('state-rev').textContent", gameCtxId)) === mv.wantRev, "state " + mv.wantRev);
      timings.push({ move: mv.move, coord: mv.coord, confirmed: false, domFeedbackMs, totalMs: Date.now() - t0 });
    }
    console.log("PLAYABLE_GAME_TIMINGS=" + JSON.stringify(timings));

    const postGame = await cdp.eval([
      "({",
      "  cell0: document.querySelector('button.cell[data-cell=\"0\"] .mark').textContent,",
      "  cell1: document.querySelector('button.cell[data-cell=\"1\"] .mark').textContent,",
      "  cell2: document.querySelector('button.cell[data-cell=\"2\"] .mark').textContent,",
      "  turnText: document.getElementById('turn-text').textContent,",
      "  scoreX: document.getElementById('score-x').textContent,",
      "  historyText: document.getElementById('history-list').textContent,",
      "  bodyText: document.body.textContent",
      "})"
    ].join("\n"), gameCtxId);
    assert.strictEqual(postGame.cell0, "X");
    assert.strictEqual(postGame.cell1, "X");
    assert.strictEqual(postGame.cell2, "X");
    assert.ok(postGame.turnText.includes("X wins!"), "expected X wins! banner, got: " + postGame.turnText);
    assert.strictEqual(postGame.scoreX, "1", "expected X score 1");
    assert.strictEqual(postGame.bodyText.includes(CANARY), false, "raw tool result canary must never enter authored iframe");

    // Inspect EVERY actual frame-bound MessagePort message sent by the shell to the iframe.
    const frameBound = await cdp.eval("document.getElementById('app-frame').contentWindow.__frameBoundMessages");
    assert.ok(frameBound.length > 0, "expected captured frame-bound MessagePort messages");
    for (const rawMsg of frameBound) {
      assert.strictEqual(rawMsg.includes(CANARY), false, "canary leaked in frame-bound MessagePort message: " + rawMsg);
      assert.strictEqual(rawMsg.includes("board_summary"), false, "raw action result leaked in frame-bound message: " + rawMsg);
    }

    const logAfterGame = await cdp.eval("window.__testHost.getLog()");
    assert.strictEqual(logAfterGame.toolCalls.filter(c => c.name === "app_action").length, 5, "expected 5 app_action dispatches for 5 moves");
    assert.strictEqual(await getOwnerExecutions(), 5, "expected 5 owner executions for 5 moves");
    const appLoadCalls = logAfterGame.toolCalls.filter(c => c.name === "app_load");
    // 1 pre-ready probe + 1 initial ttt + 1 fresh ttt after reload + 5 post-complete reloads = 8
    assert.strictEqual(appLoadCalls.length, 8, "expected 3 initial app_loads + 5 post-complete reloads, got " + appLoadCalls.length);
    for (let i = 3; i < appLoadCalls.length; i++) {
      assert.ok(!appLoadCalls[i].args.include_bundle, "post-complete reload must not re-fetch bundle");
    }

    // Manual fallback ("Generic controls") while skip is ON must clear skips, and next generic action must prompt.
    await cdp.eval("document.getElementById('app-frame').contentDocument.getElementById('authored-fallback-btn').click()");
    await waitFor(() => cdp.eval([
      "(() => {",
      "  const d = document.getElementById('app-frame').contentDocument;",
      "  const card = d.querySelector('scion-typed-app-card');",
      "  return d.getElementById('authored-app-mount').hidden && d.getElementById('authored-skip-banner').hidden && Boolean(card) && Object.keys(card.model.skipConfirmationByAction || {}).length === 0;",
      "})()"
    ].join("\n")), "manual fallback clears skips");
    // Dispatch a run intent on the generic card for make_move and verify it opens review instead of auto-submitting.
    await cdp.eval([
      "(() => {",
      "  const card = document.getElementById('app-frame').contentDocument.querySelector('scion-typed-app-card');",
      "  card.dispatchEvent(new CustomEvent('scion-app-run', { bubbles: true, composed: true, detail: { action: 'make_move', input: { cell: 5 } } }));",
      "})()"
    ].join("\n"));
    await waitFor(() => cdp.eval("Boolean(document.getElementById('app-frame').contentDocument.querySelector('scion-typed-app-card').model.reviewOpen)"), "generic card prompts after manual fallback");
    assert.strictEqual(await getOwnerExecutions(), 5, "generic card prompt must not dispatch before Confirm");

    // Reopen fresh authored mount to test second-load reload after opt-out AND fallback before acceptance arrives.
    await cdp.eval("window.__testHost.launchTool('open_app', { artifact_id: " + JSON.stringify(TTT_ART_ID) + ", seq: 1 })");
    const reloadOptCtxId = await waitFor(async () => {
      for (const c of cdp.contexts.values()) {
        try {
          const rev = await cdp.eval("document.getElementById('state-rev') && document.getElementById('state-rev').textContent", c);
          if (rev === "rev 6") return c;
        } catch (_) {}
      }
      return null;
    }, "fresh mount at rev 6 for delayed-acceptance test");

    // Fallback BEFORE app_action acceptance arrives: Confirm new_game with skip checked, hold acceptance,
    // click Generic controls before acceptance returns, then release acceptance.
    // Accepted work must still complete (+1 execution, rev 7, no replay) AND skip must NOT be written back!
    await cdp.eval("window.__testHost.holdNextAction()");
    await cdp.eval("document.getElementById('btn-new-game').click()", reloadOptCtxId);
    await waitFor(() => cdp.eval("!document.getElementById('app-frame').contentDocument.getElementById('authored-review-bar').hidden"), "new_game review bar open");
    await cdp.eval("document.getElementById('app-frame').contentDocument.getElementById('authored-review-skip-input').checked = true");
    await cdp.eval("document.getElementById('app-frame').contentDocument.getElementById('authored-review-confirm-btn').click()");
    await waitFor(() => cdp.eval("window.__testHost.isActionHeld()"), "app_action held in flight");
    // Exit authored frame via Generic controls BEFORE acceptance arrives.
    await cdp.eval("document.getElementById('app-frame').contentDocument.getElementById('authored-fallback-btn').click()");
    await waitFor(() => cdp.eval("Boolean(document.getElementById('app-frame').contentDocument.querySelector('scion-typed-app-card'))"), "fallback mounted while acceptance in flight");
    // Release acceptance and wait for accepted work to complete and reload rev 7 without replay.
    await cdp.eval("window.__testHost.releaseHeldAction()");
    await waitFor(() => cdp.eval([
      "(() => {",
      "  const card = document.getElementById('app-frame').contentDocument.querySelector('scion-typed-app-card');",
      "  return Boolean(card && card.model && card.model.stateRevision === 7 && card.model.phase === 'completed');",
      "})()"
    ].join("\n")), "accepted new_game tracked to completion (rev 7) after fallback");
    assert.strictEqual(await getOwnerExecutions(), 6, "delayed acceptance must complete once without replay");
    const skipsAfterDelayedAccept = await cdp.eval("Object.keys(document.getElementById('app-frame').contentDocument.querySelector('scion-typed-app-card').model.skipConfirmationByAction || {})");
    assert.deepStrictEqual(skipsAfterDelayedAccept, [], "delayed acceptance must NOT write old skip back after retirement");
    // Verify next generic new_game action still prompts.
    await cdp.eval([
      "(() => {",
      "  const card = document.getElementById('app-frame').contentDocument.querySelector('scion-typed-app-card');",
      "  card.dispatchEvent(new CustomEvent('scion-app-run', { bubbles: true, composed: true, detail: { action: 'new_game', input: {} } }));",
      "})()"
    ].join("\n"));
    await waitFor(() => cdp.eval("Boolean(document.getElementById('app-frame').contentDocument.querySelector('scion-typed-app-card').model.reviewOpen)"), "next generic new_game prompts");
    assert.strictEqual(await getOwnerExecutions(), 6, "prompting generic new_game must not dispatch");

    // Reopen fresh authored mount at rev 7, opt out of make_move on a legal move (rev 8), then trigger second load.
    await cdp.eval("window.__testHost.launchTool('open_app', { artifact_id: " + JSON.stringify(TTT_ART_ID) + ", seq: 1 })");
    const postOptCtxId = await waitFor(async () => {
      for (const c of cdp.contexts.values()) {
        try {
          const rev = await cdp.eval("document.getElementById('state-rev') && document.getElementById('state-rev').textContent", c);
          if (rev === "rev 7") return c;
        } catch (_) {}
      }
      return null;
    }, "fresh mount at rev 7");
    await cdp.eval("document.querySelector('button.cell[data-cell=\"0\"]').click()", postOptCtxId);
    await waitFor(() => cdp.eval("!document.getElementById('app-frame').contentDocument.getElementById('authored-review-bar').hidden"), "rev 7 review bar open");
    await cdp.eval("document.getElementById('app-frame').contentDocument.getElementById('authored-review-skip-input').checked = true");
    await cdp.eval("document.getElementById('app-frame').contentDocument.getElementById('authored-review-confirm-btn').click()");
    await waitFor(async () => (await cdp.eval("document.getElementById('state-rev').textContent", postOptCtxId)) === "rev 8", "state rev 8 pushed");
    assert.strictEqual(await getOwnerExecutions(), 7);
    await cdp.eval([
      "(() => {",
      "  const ifr = document.getElementById('app-frame').contentDocument.querySelector('iframe.authored-app-frame');",
      "  ifr.srcdoc = ifr.srcdoc;",
      "})()"
    ].join("\n"));
    await waitFor(() => cdp.eval([
      "(() => {",
      "  const d = document.getElementById('app-frame').contentDocument;",
      "  const card = d.querySelector('scion-typed-app-card');",
      "  return d.getElementById('authored-app-mount').hidden && d.getElementById('authored-skip-banner').hidden && Boolean(card) && Object.keys(card.model.skipConfirmationByAction || {}).length === 0;",
      "})()"
    ].join("\n")), "authored mount retired and skips cleared on second load after opt-out");
    assert.strictEqual(await getOwnerExecutions(), 7, "reload after opt-out must dispatch 0 extra moves");

    // Automatic fallback for ineligible bundle without scion-app-helper.js.
    await cdp.eval("window.__testHost.launchTool('open_app', { artifact_id: " + JSON.stringify(INELIG_ART_ID) + ", seq: 1 })");
    await waitFor(() => cdp.eval([
      "(() => {",
      "  const d = document.getElementById('app-frame').contentDocument;",
      "  return d.getElementById('authored-app-mount').hidden && Boolean(d.querySelector('scion-typed-app-card'));",
      "})()"
    ].join("\n")), "automatic fallback for ineligible bundle");

    // === Part 2a: Hub surface="web" saved-state parity check (rev 8, Game #2, scoreX=1, A1=X, 0 replay) ===
    await cdp.send("Page.navigate", { url: BASE + "/web-review-check" });
    await waitFor(() => cdp.eval("Boolean(window.__webReviewCheck && window.__webReviewCheck.getReceived().ready)"), "web saved-state ready");
    const webSavedCtxId = await waitFor(async () => {
      for (const c of cdp.contexts.values()) {
        try {
          const rev = await cdp.eval("document.getElementById('state-rev') && document.getElementById('state-rev').textContent", c);
          if (rev === "rev 8") return c;
        } catch (_) {}
      }
      return null;
    }, "web srcdoc ctx at rev 8");

    const webContinuity = await cdp.eval([
      "({",
      "  rev: document.getElementById('state-rev').textContent,",
      "  gameBadge: document.getElementById('game-badge').textContent,",
      "  cell0: document.querySelector('button.cell[data-cell=\"0\"] .mark').textContent,",
      "  turnText: document.getElementById('turn-text').textContent,",
      "  scoreX: document.getElementById('score-x').textContent",
      "})"
    ].join("\n"), webSavedCtxId);
    assert.strictEqual(webContinuity.rev, "rev 8");
    assert.strictEqual(webContinuity.gameBadge, "Game #2");
    assert.strictEqual(webContinuity.cell0, "X");
    assert.ok(webContinuity.turnText.includes("O's turn"));
    assert.strictEqual(webContinuity.scoreX, "1");
    assert.strictEqual(await getOwnerExecutions(), 7, "reopening via surface=web must not replay any owner execution");

    // === Part 2b: Helper armed Review check on an unfinished board using the SAME legal empty square (B2 = cell 4) ===
    await cdp.send("Page.navigate", { url: BASE + "/web-review-check?mode=unfinished" });
    await waitFor(() => cdp.eval("Boolean(window.__webReviewCheck && window.__webReviewCheck.getReceived().ready)"), "unfinished board ready");
    const webUnfinCtxId = await waitFor(async () => {
      for (const c of cdp.contexts.values()) {
        try {
          const rev = await cdp.eval("document.getElementById('state-rev') && document.getElementById('state-rev').textContent", c);
          if (rev === "rev 1") return c;
        } catch (_) {}
      }
      return null;
    }, "web unfinished srcdoc ctx at rev 1");

    // Arm Review and click legal empty square B2 (cell 4) -> 1 selection (board-grid), 0 proposals.
    await cdp.eval("window.__webReviewCheck.armReview()");
    await waitFor(() => cdp.eval("window.scionApp.isReviewArmed()", webUnfinCtxId), "review armed on unfinished board");
    await cdp.eval("document.querySelector('button.cell[data-cell=\"4\"]').click()", webUnfinCtxId);
    const webRec = await waitFor(async () => {
      const r = await cdp.eval("window.__webReviewCheck.getReceived()");
      return r.reviewSelections.length > 0 ? r : null;
    }, "review selection received on legal square");
    assert.strictEqual(webRec.reviewSelections.length, 1);
    assert.strictEqual(webRec.reviewSelections[0].tag, "board-grid");
    assert.strictEqual(webRec.appProposals.length, 0, "armed review must consume legal square pick without proposing a move");

    // Exit Review, verify nothing replayed, then click the SAME legal empty square B2 (cell 4) -> 1 make_move proposal!
    await cdp.eval("window.__webReviewCheck.disableReview()");
    const afterDisable = await cdp.eval("window.__webReviewCheck.getReceived()");
    assert.strictEqual(afterDisable.appProposals.length, 0, "disabling review must not replay prior click");
    await cdp.eval("document.querySelector('button.cell[data-cell=\"4\"]').click()", webUnfinCtxId);
    const afterPlayClick = await waitFor(async () => {
      const r = await cdp.eval("window.__webReviewCheck.getReceived()");
      return r.appProposals.length > 0 ? r : null;
    }, "play mode proposal on same legal square after exiting review");
    assert.strictEqual(afterPlayClick.appProposals.length, 1);
    assert.strictEqual(afterPlayClick.appProposals[0].payload.action, "make_move");
    assert.strictEqual(afterPlayClick.appProposals[0].payload.input.cell, 4);

    console.log("ALL AUTHORED TICTACTOE CHROMIUM CHECKS PASSED");
  } finally {
    cdp.close();
    proc.kill("SIGKILL");
  }
})().catch((err) => {
  console.error(err);
  process.exit(1);
});
`

type authoredBearerRT struct {
	base  http.RoundTripper
	token string
}

func (rt authoredBearerRT) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.Header.Set("Authorization", "Bearer "+rt.token)
	base := rt.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(clone)
}
