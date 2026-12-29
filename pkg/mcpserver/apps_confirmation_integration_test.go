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
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/artifactapps"
	"github.com/GoogleCloudPlatform/scion/pkg/mcpserver"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	_ "modernc.org/sqlite"
)

// TestMCPApps_Integration_ActionConfirmationCapabilityGate verifies end-to-end
// against the real Hub POST /api/v1/artifacts/{id}/app/load handler that:
//  1. An enforcing shell sending capabilities=["action_confirmation_v1"] loads
//     a policy-bearing manifest with enabled=true, a valid signed binding, and
//     pinned actions[].confirmation values.
//  2. A cached/unaware viewer omitting capabilities on the SAME MCP connection
//     does NOT inherit support and receives enabled=false with no binding.
//  3. An unchanged manifest without confirmation loads enabled=true with a
//     valid binding for both callers.
func TestMCPApps_Integration_ActionConfirmationCapabilityGate(t *testing.T) {
	ctx := context.Background()
	hubSrv, st, ops := newAppIntegrationHub(t)

	setHubExperiments(t, ctx, st, ops, map[string]bool{
		experiments.MCPServer:     true,
		experiments.ArtifactsApps: true,
	})

	artDBPath := filepath.Join(t.TempDir(), "artifacts-confirm-cap.db")
	artDB, err := sql.Open("sqlite", "file:"+artDBPath+"?_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	artDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = artDB.Close() })

	artStore := artifacts.NewStore(artDB, "sqlite")
	if err := artStore.Init(ctx); err != nil {
		t.Fatalf("artStore.Init: %v", err)
	}
	hubSrv.SetArtifactStore(artStore)

	blobs, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, Bucket: "hub", LocalPath: t.TempDir()})
	if err != nil {
		t.Fatalf("storage.NewLocal: %v", err)
	}
	hubSrv.SetStorage(blobs)

	projectID := uuid.NewString()
	agentID := uuid.NewString()
	adaID := uuid.NewString()

	if err := st.CreateProject(ctx, &store.Project{
		ID:   projectID,
		Name: "Confirm Cap Project",
		Slug: "confirm-cap-" + projectID[:8],
	}); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	if err := st.CreateAgent(ctx, &store.Agent{
		ID:              agentID,
		Slug:            "game-bot",
		Name:            "game-bot",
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
		Email:       "ada-" + adaID[:8] + "@example.com",
		DisplayName: "Ada Lovelace",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
	}); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	appRole, err := st.CreateRoleDefinition(ctx, &store.RoleDefinition{
		Name:        "confirm-cap-invoker-" + projectID[:8],
		ScopeType:   store.RoleScopeProject,
		Permissions: []string{"artifact.read", "artifact.app.invoke", "artifact.app.respond", "agent.read", "agent.message"},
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

	adaJWT, _, err := hubSrv.GetUserTokenService().MintAccessToken(hub.UserTokenSubject{
		UserID:      adaID,
		Email:       "ada-" + adaID[:8] + "@example.com",
		DisplayName: "Ada Lovelace",
		Role:        store.UserRoleMember,
		ClientType:  hub.ClientTypeCLI,
	})
	if err != nil {
		t.Fatalf("MintAccessToken: %v", err)
	}

	publishApp := func(title, digest, contractJSON string) string {
		now := time.Now().UTC()
		artID := uuid.NewString()
		verID := uuid.NewString()
		if err := artStore.CreatePending(ctx, &artifacts.Artifact{
			ID:        artID,
			ScopeKind: artifacts.ScopeKindProject,
			ScopeRef:  projectID,
			OwnerKind: artifacts.PrincipalKindAgent,
			OwnerRef:  agentID,
			Title:     title,
			CreatedAt: now,
			UpdatedAt: now,
		}, &artifacts.Version{
			ID:            verID,
			ArtifactID:    artID,
			Seq:           1,
			Kind:          artifacts.VersionKindPublish,
			EntryPath:     "index.html",
			CreatedByKind: artifacts.PrincipalKindAgent,
			CreatedByRef:  agentID,
			CreatedAt:     now,
			State:         artifacts.VersionStatePending,
		}, []artifacts.File{{
			VersionID: verID,
			Path:      "index.html",
			Size:      24,
			SHA256:    strings.Repeat("a", 64),
			MediaType: "text/html",
			Origin:    artifacts.FileOriginUpload,
		}}, nil); err != nil {
			t.Fatalf("CreatePending(%s): %v", title, err)
		}
		claim, err := artStore.ClaimFinalize(ctx, artID, 1, now.Add(-time.Hour))
		if err != nil {
			t.Fatalf("ClaimFinalize(%s): %v", title, err)
		}
		if _, _, err := artStore.FinalizeVersionWithApp(ctx, artID, 1, claim, nil, 0, &artifacts.AppVersionDecl{
			ProjectID:      projectID,
			OwnerAgentID:   agentID,
			ManifestDigest: digest,
			ContractJSON:   contractJSON,
		}); err != nil {
			t.Fatalf("FinalizeVersionWithApp(%s): %v", title, err)
		}
		return artID
	}

	policyContract := `{"schemaVersion":1,"entry":"index.html","actions":[` +
		`{"name":"make_move","label":"Play cell","mode":"typed","confirmation":"none","input":{"cell":{"kind":"integer","minimum":0,"maximum":8}},"output":{"ok":{"kind":"boolean"}}},` +
		`{"name":"new_game","label":"New game","mode":"typed","input":{},"output":{"ok":{"kind":"boolean"}}},` +
		`{"name":"reset_scores","label":"Reset board & scores","mode":"typed","confirmation":"always","input":{},"output":{"ok":{"kind":"boolean"}}}` +
		`]}`
	legacyContract := `{"schemaVersion":1,"entry":"index.html","actions":[` +
		`{"name":"checkOwner","label":"Check owner","mode":"typed","input":{},"output":{"ok":{"kind":"boolean"}}}` +
		`]}`

	artPolicyID := publishApp("Tic-Tac-Toe Policy", "sha256-policy-v1", policyContract)
	artLegacyID := publishApp("Legacy Status Check", "sha256-legacy-v1", legacyContract)

	hubSrv.SetArtifactAppTransport(&integrationAppTransport{
		placement: artifactapps.TargetPlacement{
			ProjectID:  projectID,
			AgentID:    agentID,
			BrokerID:   "broker-1",
			RunID:      "run-1",
			Running:    true,
			Compatible: true,
		},
		dispatched: make(chan artifactapps.AppReferenceDelivery, 4),
	})

	var logBuf lockedBuffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	ep, _, cleanup := startMCPServerForModeWithOpts(t, ctx, modeEmbedded, hubSrv, nil, func(o *mcpserver.Options) {
		o.PublicURL = "https://scion.example.com/mcp"
		o.WebBaseURL = "https://scion.example.com"
		o.Logger = logger
		o.VerifyInteractiveHost = func(_ context.Context, _ *mcp.CallToolRequest) bool { return true }
	})
	t.Cleanup(cleanup)

	sess := connectIntegrationMCPClient(t, ctx, ep, adaJWT, true)

	callLoad := func(artID, mountID string, caps []string) mcpserver.AppLoadResult {
		t.Helper()
		args := map[string]any{
			"artifact_id": artID,
			"seq":         1,
			"mount_id":    mountID,
		}
		if caps != nil {
			args["capabilities"] = caps
		}
		res, err := sess.CallTool(ctx, &mcp.CallToolParams{
			Name:      "app_load",
			Arguments: args,
		})
		if err != nil {
			t.Fatalf("app_load(%s, caps=%v): %v", artID, caps, err)
		}
		if res.IsError {
			t.Fatalf("app_load(%s, caps=%v) IsError: %+v", artID, caps, res.Content)
		}
		rawMeta, err := json.Marshal(res.Meta["scion/app"])
		if err != nil {
			t.Fatalf("marshal meta: %v", err)
		}
		var out mcpserver.AppLoadResult
		if err := json.Unmarshal(rawMeta, &out); err != nil {
			t.Fatalf("unmarshal AppLoadResult: %v (raw=%s)", err, string(rawMeta))
		}
		return out
	}

	// 1. Enforcing shell sends capabilities=["action_confirmation_v1"] on policy-bearing manifest.
	loadedCapable := callLoad(artPolicyID, "mount-enforcing-1", []string{mcpserver.AppCapabilityActionConfirmationV1})
	if !loadedCapable.Enabled || loadedCapable.Binding == "" {
		t.Fatalf("enforcing shell on policy-bearing manifest: got enabled=%t binding=%q, want enabled=true with binding", loadedCapable.Enabled, loadedCapable.Binding)
	}
	var actions []artifacts.AppActionContract
	if err := json.Unmarshal(loadedCapable.Actions, &actions); err != nil {
		t.Fatalf("unmarshal actions: %v", err)
	}
	byName := make(map[string]string, len(actions))
	for _, a := range actions {
		byName[a.Name] = a.Confirmation
	}
	if byName["make_move"] != artifacts.AppActionConfirmationNone || byName["reset_scores"] != artifacts.AppActionConfirmationAlways {
		t.Fatalf("unexpected pinned confirmation policies: %#v", byName)
	}

	// 2. Cached/unaware viewer omitting capabilities on the SAME MCP connection
	//    must receive enabled=false and no binding (zero carryover).
	loadedUnaware := callLoad(artPolicyID, "mount-cached-unaware", nil)
	if loadedUnaware.Enabled || loadedUnaware.Binding != "" {
		t.Fatalf("cached/unaware viewer on policy-bearing manifest must receive enabled=false and empty binding, got enabled=%t binding=%q", loadedUnaware.Enabled, loadedUnaware.Binding)
	}

	// 3. Unchanged manifest without confirmation loads enabled=true for BOTH callers.
	legacyCapable := callLoad(artLegacyID, "mount-legacy-capable", []string{mcpserver.AppCapabilityActionConfirmationV1})
	if !legacyCapable.Enabled || legacyCapable.Binding == "" {
		t.Fatalf("capable caller on legacy manifest: got enabled=%t binding=%q, want enabled=true with binding", legacyCapable.Enabled, legacyCapable.Binding)
	}
	legacyUnaware := callLoad(artLegacyID, "mount-legacy-unaware", nil)
	if !legacyUnaware.Enabled || legacyUnaware.Binding == "" {
		t.Fatalf("unaware caller on legacy manifest: got enabled=%t binding=%q, want enabled=true with binding", legacyUnaware.Enabled, legacyUnaware.Binding)
	}
}
