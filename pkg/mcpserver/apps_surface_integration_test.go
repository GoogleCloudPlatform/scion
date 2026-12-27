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
	"net/http"
	"net/http/httptest"
	"strings"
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

func TestMCPApps_Integration_SurfaceCrossUseAndCrossChannelRecovery(t *testing.T) {
	ctx := context.Background()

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
		Name: "Surface Integration Project",
		Slug: "surface-proj-" + projectID[:8],
	}); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	if err := st.CreateAgent(ctx, &store.Agent{
		ID:              agentID,
		Slug:            "status-owner",
		Name:            "Status Owner",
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
		Kind:        store.UserKindHuman,
	}); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	appRole, err := st.CreateRoleDefinition(ctx, &store.RoleDefinition{
		Name:        "surface-invoker-" + projectID[:8],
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
		Name:        "surface-owner-agent-" + projectID[:8],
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
		Email:       "ada-" + adaID[:8] + "@example.com",
		DisplayName: "Ada Lovelace",
		Role:        store.UserRoleMember,
		ClientType:  hub.ClientTypeCLI,
	})
	if err != nil {
		t.Fatalf("MintAccessToken(Ada): %v", err)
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
		dispatched: make(chan artifactapps.AppReferenceDelivery, 8),
	}
	hubSrv.SetArtifactAppTransport(transport)

	// Publish zero-input checkOwner app artifact.
	now := time.Now().UTC()
	artID := uuid.NewString()
	verID := uuid.NewString()
	contractJSON := `{"schemaVersion":1,"entry":"index.html","actions":[{"name":"checkOwner","label":"Check owner status","mode":"typed","input":{},"output":{"status":{"kind":"string","type":"string","maxLength":200}}}]}`

	if err := artStore.CreatePending(ctx, &artifacts.Artifact{
		ID:        artID,
		ScopeKind: artifacts.ScopeKindProject,
		ScopeRef:  projectID,
		OwnerKind: artifacts.PrincipalKindAgent,
		OwnerRef:  agentID,
		Title:     "Owner Status Check",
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
		Size:      10,
		SHA256:    strings.Repeat("b", 64),
		MediaType: "text/html",
		Origin:    artifacts.FileOriginUpload,
	}}, nil); err != nil {
		t.Fatalf("CreatePending: %v", err)
	}
	claim, err := artStore.ClaimFinalize(ctx, artID, 1, now.Add(-time.Hour))
	if err != nil {
		t.Fatalf("ClaimFinalize: %v", err)
	}
	if _, _, err := artStore.FinalizeVersionWithApp(ctx, artID, 1, claim, nil, 0, &artifacts.AppVersionDecl{
		ProjectID:      projectID,
		OwnerAgentID:   agentID,
		ManifestDigest: "digest-checkowner-v1",
		ContractJSON:   contractJSON,
	}); err != nil {
		t.Fatalf("FinalizeVersionWithApp: %v", err)
	}

	// Start embedded MCP server with trusted host verifier.
	backend := mcpserver.NewBackend(mcpserver.BackendOptions{
		HubBaseURL: "http://in-process",
		Transport:  &mcpserver.InProcessTransport{Handler: hubSrv.Handler()},
		ExperimentChecker: func(_ context.Context, _ mcpserver.Credential, name string) (bool, error) {
			return hubSrv.ExperimentEnabled(name), nil
		},
		DisableTransportAuth: true,
	})
	mcpSrv, err := mcpserver.New(mcpserver.Options{
		PublicURL:  "https://mcp.example.com/mcp",
		WebBaseURL: "https://web.example.com",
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
	sharedMountID := uuid.NewString()

	// 1. Mint MCP binding via MCP app_load (surface="mcp").
	mcpLoadRes, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "app_load",
		Arguments: map[string]any{"artifact_id": artID, "seq": 1, "mount_id": sharedMountID},
	})
	if err != nil || mcpLoadRes.IsError {
		t.Fatalf("MCP app_load: err=%v res=%+v", err, mcpLoadRes)
	}
	var mcpLoaded mcpserver.AppLoadResult
	rawMeta, _ := json.Marshal(mcpLoadRes.Meta["scion/app"])
	if err := json.Unmarshal(rawMeta, &mcpLoaded); err != nil || mcpLoaded.Binding == "" {
		t.Fatalf("decode MCP app_load meta: err=%v raw=%s", err, string(rawMeta))
	}

	// 2. Mint Web binding via direct Hub HTTP POST /app/load (surface="web") with IDENTICAL mountId.
	var webLoaded struct {
		Binding string `json:"binding"`
	}
	{
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/artifacts/"+artID+"/app/load",
			bytes.NewBufferString(`{"seq":1,"mountId":"`+sharedMountID+`","surface":"web"}`))
		req.Header.Set("Authorization", "Bearer "+adaJWT)
		req.Header.Set("Content-Type", "application/json")
		hubSrv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("Web HTTP load: status=%d body=%s", rec.Code, rec.Body.String())
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &webLoaded); err != nil || webLoaded.Binding == "" {
			t.Fatalf("decode Web load: err=%v body=%s", err, rec.Body.String())
		}
	}

	// 3. Cross-use A: MCP binding submitted to direct Web HTTP POST /app/requests -> 403 invalid_binding.
	{
		body, _ := json.Marshal(map[string]any{
			"binding":     mcpLoaded.Binding,
			"mountId":     sharedMountID,
			"operationId": uuid.NewString(),
			"action":      "checkOwner",
			"input":       map[string]any{},
		})
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/artifacts/"+artID+"/app/requests", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+adaJWT)
		req.Header.Set("Content-Type", "application/json")
		hubSrv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("MCP binding on Web HTTP create: status=%d, want 403 (body=%s)", rec.Code, rec.Body.String())
		}
	}

	// 4. Cross-use B: Web binding submitted to MCP app_action -> IsError=true.
	{
		res, err := sess.CallTool(ctx, &mcp.CallToolParams{
			Name: "app_action",
			Arguments: map[string]any{
				"artifact_id":  artID,
				"binding":      webLoaded.Binding,
				"mount_id":     sharedMountID,
				"operation_id": uuid.NewString(),
				"action":       "checkOwner",
				"input":        map[string]any{},
			},
		})
		if err != nil {
			t.Fatalf("MCP app_action with Web binding transport err: %v", err)
		}
		if !res.IsError {
			t.Fatalf("MCP app_action with Web binding succeeded, want IsError=true")
		}
	}

	if transport.count.Load() != 0 {
		t.Fatalf("cross-use triggered %d dispatches, want 0", transport.count.Load())
	}

	respondAsOwner := func(reqID, statusVal string) {
		t.Helper()
		claimed, err := artStore.ClaimNextAppRequest(ctx, agentID, "run-1", "broker-1", 30*time.Second, time.Now().UTC())
		if err != nil || claimed == nil || claimed.ID != reqID {
			t.Fatalf("ClaimNextAppRequest(%s): claimed=%+v err=%v", reqID, claimed, err)
		}
		getRec := httptest.NewRecorder()
		getReq := httptest.NewRequest(http.MethodGet, "/api/v1/artifacts/"+artID+"/app/requests/"+reqID, nil)
		getReq.Header.Set("X-Scion-Agent-Token", agentToken)
		hubSrv.Handler().ServeHTTP(getRec, getReq)
		if getRec.Code != http.StatusOK {
			t.Fatalf("owner GET request %s: status=%d body=%s", reqID, getRec.Code, getRec.Body.String())
		}
		respBody, _ := json.Marshal(map[string]any{"result": map[string]any{"status": statusVal}})
		postRec := httptest.NewRecorder()
		postReq := httptest.NewRequest(http.MethodPost, "/api/v1/artifacts/"+artID+"/app/requests/"+reqID+"/response", bytes.NewReader(respBody))
		postReq.Header.Set("X-Scion-Agent-Token", agentToken)
		postReq.Header.Set("Content-Type", "application/json")
		hubSrv.Handler().ServeHTTP(postRec, postReq)
		if postRec.Code != http.StatusOK {
			t.Fatalf("owner POST response %s: status=%d body=%s", reqID, postRec.Code, postRec.Body.String())
		}
	}

	// 5. Submit via MCP, complete via owner, recover via Web HTTP without re-execution!
	mcpActRes, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name: "app_action",
		Arguments: map[string]any{
			"artifact_id":  artID,
			"binding":      mcpLoaded.Binding,
			"mount_id":     sharedMountID,
			"operation_id": uuid.NewString(),
			"action":       "checkOwner",
			"input":        map[string]any{},
		},
	})
	if err != nil || mcpActRes.IsError {
		t.Fatalf("MCP app_action: err=%v res=%+v", err, mcpActRes)
	}
	var mcpCreated mcpserver.AppCreateRequestResult
	rawCreated, _ := json.Marshal(mcpActRes.Meta["scion/app"])
	_ = json.Unmarshal(rawCreated, &mcpCreated)
	respondAsOwner(mcpCreated.ID, "from-mcp-submit")

	{
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/artifacts/"+artID+"/app/requests/"+mcpCreated.ID+"/wait?after=0", nil)
		req.Header.Set("Authorization", "Bearer "+adaJWT)
		hubSrv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("Web recover MCP request: status=%d body=%s", rec.Code, rec.Body.String())
		}
		var proj struct {
			ID     string            `json:"id"`
			State  string            `json:"state"`
			Result map[string]string `json:"result"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &proj); err != nil {
			t.Fatalf("decode Web recovery: %v", err)
		}
		if proj.ID != mcpCreated.ID || proj.State != "completed" || proj.Result["status"] != "from-mcp-submit" {
			t.Fatalf("Web recovery mismatch: %+v", proj)
		}
	}

	// 6. Submit via Web HTTP, complete via owner, recover via MCP app_recent_checks + app_wait!
	var webCreated struct {
		ID string `json:"id"`
	}
	{
		body, _ := json.Marshal(map[string]any{
			"binding":     webLoaded.Binding,
			"mountId":     sharedMountID,
			"operationId": uuid.NewString(),
			"action":      "checkOwner",
			"input":       map[string]any{},
		})
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/artifacts/"+artID+"/app/requests", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+adaJWT)
		req.Header.Set("Content-Type", "application/json")
		hubSrv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("Web HTTP create: status=%d body=%s", rec.Code, rec.Body.String())
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &webCreated)
	}
	respondAsOwner(webCreated.ID, "from-web-submit")

	recentRes, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "app_recent_checks",
		Arguments: map[string]any{"artifact_id": artID, "seq": 1},
	})
	if err != nil || recentRes.IsError {
		t.Fatalf("MCP app_recent_checks: err=%v res=%+v", err, recentRes)
	}
	var recent mcpserver.AppRecentChecksResult
	rawRecent, _ := json.Marshal(recentRes.Meta["scion/app"])
	_ = json.Unmarshal(rawRecent, &recent)
	if len(recent.Requests) != 2 {
		t.Fatalf("MCP app_recent_checks count = %d, want 2", len(recent.Requests))
	}

	waitRes, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "app_wait",
		Arguments: map[string]any{"artifact_id": artID, "request_id": webCreated.ID, "after": 0},
	})
	if err != nil || waitRes.IsError {
		t.Fatalf("MCP app_wait(webCreated): err=%v res=%+v", err, waitRes)
	}
	var waitOut mcpserver.AppWaitResult
	rawWait, _ := json.Marshal(waitRes.Meta["scion/app"])
	_ = json.Unmarshal(rawWait, &waitOut)
	var resultMap map[string]string
	_ = json.Unmarshal(waitOut.Result, &resultMap)
	if waitOut.ID != webCreated.ID || waitOut.State != "completed" || resultMap["status"] != "from-web-submit" {
		t.Fatalf("MCP recovery of Web request mismatch: %+v", waitOut)
	}
	// Confirm no extra request was created during cross-channel recovery.
	if claimed, err := artStore.ClaimNextAppRequest(ctx, agentID, "run-1", "broker-1", 30*time.Second, time.Now().UTC()); err != nil || claimed != nil {
		t.Fatalf("unexpected extra queued request after recovery: claimed=%+v err=%v", claimed, err)
	}
}

func TestMCPApps_Integration_SharedStateSnapshotAndTypedActionReload(t *testing.T) {
	ctx := context.Background()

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
		Name: "Typed State Integration Project",
		Slug: "typed-state-proj-" + projectID[:8],
	}); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	if err := st.CreateAgent(ctx, &store.Agent{
		ID:              agentID,
		Slug:            "typed-owner",
		Name:            "Typed Owner",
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
		Email:       "ada-state-" + adaID[:8] + "@example.com",
		DisplayName: "Ada Lovelace",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
		Kind:        store.UserKindHuman,
	}); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	appRole, err := st.CreateRoleDefinition(ctx, &store.RoleDefinition{
		Name:        "typed-state-invoker-" + projectID[:8],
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
		Name:        "typed-state-owner-agent-" + projectID[:8],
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
		Email:       "ada-state-" + adaID[:8] + "@example.com",
		DisplayName: "Ada Lovelace",
		Role:        store.UserRoleMember,
		ClientType:  hub.ClientTypeCLI,
	})
	if err != nil {
		t.Fatalf("MintAccessToken(Ada): %v", err)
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
		dispatched: make(chan artifactapps.AppReferenceDelivery, 8),
	}
	hubSrv.SetArtifactAppTransport(transport)

	// Publish a multi-action shared-state manifest (non-todo renamed keys).
	now := time.Now().UTC()
	artID := uuid.NewString()
	verID := uuid.NewString()
	contractJSON := `{
		"schemaVersion": 1,
		"entry": "index.html",
		"state": {
			"scope": "shared",
			"fields": {
				"entry_01_ref": {"kind": "integer", "type": "integer", "minimum": 0},
				"entry_01_label": {"kind": "string", "type": "string", "maxLength": 120},
				"entry_01_active": {"kind": "boolean", "type": "boolean"},
				"total_open": {"kind": "integer", "type": "integer", "minimum": 0}
			}
		},
		"actions": [
			{
				"name": "register_entry",
				"label": "Register entry",
				"mode": "typed",
				"input": {"label": {"kind": "string", "type": "string", "maxLength": 120}},
				"output": {"ref_id": {"kind": "integer", "type": "integer", "minimum": 1}}
			},
			{
				"name": "toggle_entry",
				"label": "Toggle entry",
				"mode": "typed",
				"input": {"ref_id": {"kind": "integer", "type": "integer", "minimum": 1}},
				"output": {"ref_id": {"kind": "integer", "type": "integer", "minimum": 1}, "active": {"kind": "boolean", "type": "boolean"}}
			}
		]
	}`

	if err := artStore.CreatePending(ctx, &artifacts.Artifact{
		ID:        artID,
		ScopeKind: artifacts.ScopeKindProject,
		ScopeRef:  projectID,
		OwnerKind: artifacts.PrincipalKindAgent,
		OwnerRef:  agentID,
		Title:     "Shared Registry App",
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
		Size:      10,
		SHA256:    strings.Repeat("c", 64),
		MediaType: "text/html",
		Origin:    artifacts.FileOriginUpload,
	}}, nil); err != nil {
		t.Fatalf("CreatePending: %v", err)
	}
	claim, err := artStore.ClaimFinalize(ctx, artID, 1, now.Add(-time.Hour))
	if err != nil {
		t.Fatalf("ClaimFinalize: %v", err)
	}
	if _, _, err := artStore.FinalizeVersionWithApp(ctx, artID, 1, claim, nil, 0, &artifacts.AppVersionDecl{
		ProjectID:      projectID,
		OwnerAgentID:   agentID,
		ManifestDigest: "digest-shared-registry-v1",
		ContractJSON:   contractJSON,
	}); err != nil {
		t.Fatalf("FinalizeVersionWithApp: %v", err)
	}

	backend := mcpserver.NewBackend(mcpserver.BackendOptions{
		HubBaseURL: "http://in-process",
		Transport:  &mcpserver.InProcessTransport{Handler: hubSrv.Handler()},
		ExperimentChecker: func(_ context.Context, _ mcpserver.Credential, name string) (bool, error) {
			return hubSrv.ExperimentEnabled(name), nil
		},
		DisableTransportAuth: true,
	})
	mcpSrv, err := mcpserver.New(mcpserver.Options{
		PublicURL:  "https://mcp.example.com/mcp",
		WebBaseURL: "https://web.example.com",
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
	mountID := uuid.NewString()

	// 1. Initial app_load before any shared state row is written: stateScope="shared", state empty, revision 0.
	load1Res, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "app_load",
		Arguments: map[string]any{"artifact_id": artID, "seq": 1, "mount_id": mountID},
	})
	if err != nil || load1Res.IsError {
		t.Fatalf("initial app_load: err=%v res=%+v", err, load1Res)
	}
	var loaded1 mcpserver.AppLoadResult
	raw1, _ := json.Marshal(load1Res.Meta["scion/app"])
	if err := json.Unmarshal(raw1, &loaded1); err != nil {
		t.Fatalf("unmarshal loaded1: %v", err)
	}
	if loaded1.StateScope != artifacts.AppStateScopeShared || len(loaded1.State) != 0 || loaded1.StateRevision != 0 {
		t.Fatalf("initial state projection unexpected: scope=%q state=%s rev=%d", loaded1.StateScope, string(loaded1.State), loaded1.StateRevision)
	}

	// 2. Submit typed action register_entry via MCP binding.
	actRes, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name: "app_action",
		Arguments: map[string]any{
			"artifact_id":  artID,
			"binding":      loaded1.Binding,
			"mount_id":     mountID,
			"operation_id": uuid.NewString(),
			"action":       "register_entry",
			"input":        map[string]any{"label": "SecretSharedLabel"},
		},
	})
	if err != nil || actRes.IsError {
		t.Fatalf("app_action(register_entry): err=%v res=%+v", err, actRes)
	}
	var created mcpserver.AppCreateRequestResult
	rawCreated, _ := json.Marshal(actRes.Meta["scion/app"])
	_ = json.Unmarshal(rawCreated, &created)

	// 3. Owner claims, reads, and responds with result + shared state snapshot.
	claimed, err := artStore.ClaimNextAppRequest(ctx, agentID, "run-1", "broker-1", 30*time.Second, time.Now().UTC())
	if err != nil || claimed == nil || claimed.ID != created.ID {
		t.Fatalf("ClaimNextAppRequest: claimed=%+v err=%v", claimed, err)
	}
	getRec := httptest.NewRecorder()
	getReq := httptest.NewRequest(http.MethodGet, "/api/v1/artifacts/"+artID+"/app/requests/"+created.ID, nil)
	getReq.Header.Set("X-Scion-Agent-Token", agentToken)
	hubSrv.Handler().ServeHTTP(getRec, getReq)
	if getRec.Code != http.StatusOK {
		t.Fatalf("owner GET request: status=%d body=%s", getRec.Code, getRec.Body.String())
	}
	respBody, _ := json.Marshal(map[string]any{
		"result": map[string]any{"ref_id": 77},
		"state": map[string]any{
			"entry_01_ref":    77,
			"entry_01_label":  "SecretSharedLabel",
			"entry_01_active": false,
			"total_open":      1,
		},
	})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/artifacts/"+artID+"/app/requests/"+created.ID+"/response", bytes.NewReader(respBody))
	req.Header.Set("X-Scion-Agent-Token", agentToken)
	req.Header.Set("Content-Type", "application/json")
	hubSrv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("owner respond: status=%d body=%s", rec.Code, rec.Body.String())
	}

	// 4. Read-only app_load reload returns persisted shared state & revision 1 in _meta["scion/app"] ONLY.
	load2Res, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "app_load",
		Arguments: map[string]any{"artifact_id": artID, "seq": 1, "mount_id": mountID},
	})
	if err != nil || load2Res.IsError {
		t.Fatalf("reload app_load: err=%v res=%+v", err, load2Res)
	}
	load2Text := load2Res.Content[0].(*mcp.TextContent).Text
	load2SC, _ := json.Marshal(load2Res.StructuredContent)
	if strings.Contains(load2Text, "SecretSharedLabel") || strings.Contains(string(load2SC), "SecretSharedLabel") {
		t.Fatalf("state snapshot leaked into model-visible text/StructuredContent: text=%q sc=%s", load2Text, string(load2SC))
	}
	var loaded2 mcpserver.AppLoadResult
	raw2, _ := json.Marshal(load2Res.Meta["scion/app"])
	if err := json.Unmarshal(raw2, &loaded2); err != nil {
		t.Fatalf("unmarshal loaded2: %v", err)
	}
	if loaded2.StateScope != artifacts.AppStateScopeShared || loaded2.StateRevision != 1 {
		t.Fatalf("reload state projection unexpected: scope=%q rev=%d state=%s", loaded2.StateScope, loaded2.StateRevision, string(loaded2.State))
	}
	var stateMap map[string]any
	if err := json.Unmarshal(loaded2.State, &stateMap); err != nil {
		t.Fatalf("unmarshal loaded2.State: %v", err)
	}
	if stateMap["entry_01_label"] != "SecretSharedLabel" || stateMap["entry_01_active"] != false {
		t.Fatalf("unexpected state map: %+v", stateMap)
	}
}
