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
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/artifactapps"
	"github.com/GoogleCloudPlatform/scion/pkg/mcpserver"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type countingAppTransport struct {
	placement  artifactapps.TargetPlacement
	dispatched chan artifactapps.AppReferenceDelivery
	count      atomic.Int64
}

func (r *countingAppTransport) ResolveTarget(_ context.Context, projectID, agentID string) (artifactapps.TargetPlacement, error) {
	p := r.placement
	if p.ProjectID == "" {
		p.ProjectID = projectID
	}
	if p.AgentID == "" {
		p.AgentID = agentID
	}
	return p, nil
}

func (r *countingAppTransport) DispatchReference(_ context.Context, ref artifactapps.AppReferenceDelivery) (artifactapps.DeliveryOutcome, error) {
	r.count.Add(1)
	select {
	case r.dispatched <- ref:
	default:
	}
	return artifactapps.DeliveryOutcome{Kind: artifactapps.DeliveryAccepted}, nil
}

func collectRecoveryIntegrationText(content []mcp.Content) string {
	var b strings.Builder
	for _, c := range content {
		if tc, ok := c.(*mcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String()
}

func TestMCPApps_Integration_RecoveryRecentChecksAndOAuthDenial(t *testing.T) {
	ctx := context.Background()
	const (
		publicURL   = "https://mcp.example.com/mcp"
		clientID    = "mcp-apps-recovery-oauth-client"
		redirectURI = "http://127.0.0.1:41236/callback"
	)

	hubSrv, mcpSrv, st, ops := newOAuthIntegrationStack(t, publicURL, []config.MCPOAuthStaticClientConfig{
		{
			ClientID:     clientID,
			ClientName:   "MCP Apps Recovery Test Host",
			RedirectURIs: []string{"http://127.0.0.1/callback"},
		},
	})
	setHubExperiments(t, ctx, st, ops, map[string]bool{
		experiments.MCPServer:     true,
		experiments.MCPOAuth:      true,
		experiments.ArtifactsApps: true,
	})
	artStore := attachArtifactStoreForTest(t, hubSrv)

	projectID := uuid.NewString()
	agentID := uuid.NewString()
	adaID := uuid.NewString()
	boID := uuid.NewString()

	if err := st.CreateProject(ctx, &store.Project{
		ID:   projectID,
		Name: "Recovery Verification Project",
		Slug: "recovery-proj-" + projectID[:8],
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
	for _, u := range []*store.User{
		{ID: adaID, Email: "ada-" + adaID[:8] + "@example.com", DisplayName: "Ada Lovelace", Role: store.UserRoleMember, Status: store.UserStatusActive, Kind: store.UserKindHuman},
		{ID: boID, Email: "bo-" + boID[:8] + "@example.com", DisplayName: "Bo Reviewer", Role: store.UserRoleMember, Status: store.UserStatusActive, Kind: store.UserKindHuman},
	} {
		if err := st.CreateUser(ctx, u); err != nil {
			t.Fatalf("CreateUser(%s): %v", u.DisplayName, err)
		}
	}

	appRole, err := st.CreateRoleDefinition(ctx, &store.RoleDefinition{
		Name:        "app-recovery-invoker-" + projectID[:8],
		ScopeType:   store.RoleScopeProject,
		Permissions: []string{"project.read", "artifact.read", "artifact.app.invoke", "artifact.app.respond", "agent.read", "agent.message"},
	})
	if err != nil {
		t.Fatalf("CreateRoleDefinition: %v", err)
	}
	for _, uid := range []string{adaID, boID} {
		if _, err := st.CreateRoleBinding(ctx, &store.RoleBinding{
			RoleDefinitionID: appRole.ID,
			PrincipalType:    store.RoleBindingPrincipalUser,
			PrincipalID:      uid,
			ScopeType:        store.RoleScopeProject,
			ScopeID:          projectID,
			CreatedBy:        adaID,
		}); err != nil {
			t.Fatalf("CreateRoleBinding(%s): %v", uid, err)
		}
	}

	// Record live delegation edge + agent role so the owning agent can fetch and respond.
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
		Name:        "app-recovery-responder-" + projectID[:8],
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
	boJWT, _, err := hubSrv.GetUserTokenService().MintAccessToken(hub.UserTokenSubject{
		UserID:      boID,
		Email:       "bo-" + boID[:8] + "@example.com",
		DisplayName: "Bo Reviewer",
		Role:        store.UserRoleMember,
		ClientType:  hub.ClientTypeCLI,
	})
	if err != nil {
		t.Fatalf("MintAccessToken(Bo): %v", err)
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

	// Mint an OAuth-only access token for Ada with mcp:artifact:read (same project boundary).
	oauthBundle := runOAuthFlowForTest(
		t, hubSrv, mcpSrv, adaJWT, clientID, redirectURI, publicURL,
		"mcp:artifact:read", "project", projectID,
	)

	// Publish v1 (seq=1) of an interactive artifact app with a zero-input action.
	now := time.Now().UTC()
	artID := uuid.NewString()
	ver1ID := uuid.NewString()
	contractJSON := `{"schemaVersion":1,"entry":"index.html","actions":[{"name":"checkStatus","label":"Check status","mode":"typed","input":{},"output":{"receipt":{"kind":"string","type":"string","maxLength":2000}}}]}`

	if err := artStore.CreatePending(ctx, &artifacts.Artifact{
		ID:        artID,
		ScopeKind: artifacts.ScopeKindProject,
		ScopeRef:  projectID,
		OwnerKind: artifacts.PrincipalKindAgent,
		OwnerRef:  agentID,
		Title:     "Recovery Status App",
		CreatedAt: now,
		UpdatedAt: now,
	}, &artifacts.Version{
		ID:            ver1ID,
		ArtifactID:    artID,
		Seq:           1,
		Kind:          artifacts.VersionKindPublish,
		EntryPath:     "index.html",
		CreatedByKind: artifacts.PrincipalKindAgent,
		CreatedByRef:  agentID,
		CreatedAt:     now,
		State:         artifacts.VersionStatePending,
	}, []artifacts.File{{
		VersionID: ver1ID,
		Path:      "index.html",
		Size:      24,
		SHA256:    strings.Repeat("c", 64),
		MediaType: "text/html",
		Origin:    artifacts.FileOriginUpload,
	}}, nil); err != nil {
		t.Fatalf("CreatePending(v1): %v", err)
	}
	claim1, err := artStore.ClaimFinalize(ctx, artID, 1, now.Add(-time.Hour))
	if err != nil {
		t.Fatalf("ClaimFinalize(v1): %v", err)
	}
	if _, _, err := artStore.FinalizeVersionWithApp(ctx, artID, 1, claim1, nil, 0, &artifacts.AppVersionDecl{
		ProjectID:      projectID,
		OwnerAgentID:   agentID,
		ManifestDigest: "sha256-recovery-v1",
		ContractJSON:   contractJSON,
	}); err != nil {
		t.Fatalf("FinalizeVersionWithApp(v1): %v", err)
	}

	transport := &countingAppTransport{
		placement: artifactapps.TargetPlacement{
			ProjectID:  projectID,
			AgentID:    agentID,
			BrokerID:   "broker-1",
			RunID:      "run-1",
			Running:    true,
			Compatible: true,
		},
		dispatched: make(chan artifactapps.AppReferenceDelivery, 16),
	}
	hubSrv.SetArtifactAppTransport(transport)

	// Start an embedded MCP server with log capture for secret/ID non-disclosure checks.
	var logBuf lockedBuffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	mcpEndpoint, _, cleanupMCP := startMCPServerForModeWithOpts(t, ctx, modeEmbedded, hubSrv, nil, func(o *mcpserver.Options) {
		o.PublicURL = publicURL
		o.WebBaseURL = "https://web.example.com"
		o.Logger = logger
		o.VerifyInteractiveHost = func(_ context.Context, _ *mcp.CallToolRequest) bool { return true }
	})
	t.Cleanup(cleanupMCP)

	sessAda := connectIntegrationMCPClient(t, ctx, mcpEndpoint, adaJWT, true)
	sessBo := connectIntegrationMCPClient(t, ctx, mcpEndpoint, boJWT, true)
	sessAdaOAuth := connectIntegrationMCPClient(t, ctx, mcpEndpoint, oauthBundle.AccessToken, true)

	// --- 1. ownerAvailability projection in AppLoadResult / _meta["scion/app"] ---
	loadRes, err := sessAda.CallTool(ctx, &mcp.CallToolParams{
		Name: "app_load",
		Arguments: map[string]any{
			"artifact_id": artID,
			"mount_id":    "mount-ada-v1",
			"seq":         1,
		},
	})
	if err != nil {
		t.Fatalf("Ada app_load: %v", err)
	}
	if loadRes.IsError {
		t.Fatalf("Ada app_load IsError: %+v", loadRes.Content)
	}
	metaLoadJSON, _ := json.Marshal(loadRes.Meta["scion/app"])
	var loaded mcpserver.AppLoadResult
	if err := json.Unmarshal(metaLoadJSON, &loaded); err != nil {
		t.Fatalf("unmarshal AppLoadResult: %v", err)
	}
	if !loaded.Enabled || !strings.HasPrefix(loaded.Binding, "ab1.") {
		t.Fatalf("unexpected AppLoadResult: enabled=%v bindingPrefix=%v", loaded.Enabled, strings.HasPrefix(loaded.Binding, "ab1."))
	}
	if loaded.OwnerAvailability != artifacts.AppOwnerAvailabilityAvailable {
		t.Fatalf("AppLoadResult.OwnerAvailability = %q, want %q", loaded.OwnerAvailability, artifacts.AppOwnerAvailabilityAvailable)
	}
	loadSCJSON, _ := json.Marshal(loadRes.StructuredContent)
	if strings.Contains(collectRecoveryIntegrationText(loadRes.Content), loaded.OwnerAvailability) ||
		strings.Contains(string(loadSCJSON), "ownerAvailability") {
		t.Fatalf("app_load leaked ownerAvailability into model-visible output")
	}

	// --- 2. app_recent_checks when empty (capture constant text & StructuredContent) ---
	emptyRes, err := sessAda.CallTool(ctx, &mcp.CallToolParams{
		Name: "app_recent_checks",
		Arguments: map[string]any{
			"artifact_id": artID,
			"seq":         1,
		},
	})
	if err != nil {
		t.Fatalf("Ada app_recent_checks(empty): %v", err)
	}
	if emptyRes.IsError {
		t.Fatalf("Ada app_recent_checks(empty) IsError: %+v", emptyRes.Content)
	}
	emptyText := collectRecoveryIntegrationText(emptyRes.Content)
	emptySCJSON, _ := json.Marshal(emptyRes.StructuredContent)
	var emptyMeta mcpserver.AppRecentChecksResult
	emptyMetaJSON, _ := json.Marshal(emptyRes.Meta["scion/app"])
	if err := json.Unmarshal(emptyMetaJSON, &emptyMeta); err != nil {
		t.Fatalf("unmarshal empty AppRecentChecksResult: %v", err)
	}
	if len(emptyMeta.Requests) != 0 {
		t.Fatalf("empty app_recent_checks returned %d rows, want 0", len(emptyMeta.Requests))
	}
	if transport.count.Load() != 0 {
		t.Fatalf("app_recent_checks(empty) triggered %d dispatches, want 0", transport.count.Load())
	}

	// --- 3. Submit 6 zero-input actions for Ada on seq 1, completing the first before the 6th ---
	// (respecting the Hub's in-flight request quota while producing 6 history rows to test limit=5).
	const privateReceipt = "PRIVATE-RECEIPT-CHECK-4242"
	createdIDs := make([]string, 0, 6)
	for i := 0; i < 6; i++ {
		actRes, err := sessAda.CallTool(ctx, &mcp.CallToolParams{
			Name: "app_action",
			Arguments: map[string]any{
				"artifact_id":  artID,
				"binding":      loaded.Binding,
				"mount_id":     "mount-ada-v1",
				"operation_id": uuid.NewString(),
				"action":       "checkStatus",
				"input":        map[string]any{},
			},
		})
		if err != nil {
			t.Fatalf("Ada app_action[%d]: %v", i, err)
		}
		if actRes.IsError {
			t.Fatalf("Ada app_action[%d] IsError: %+v", i, actRes.Content)
		}
		var created mcpserver.AppCreateRequestResult
		metaActJSON, _ := json.Marshal(actRes.Meta["scion/app"])
		if err := json.Unmarshal(metaActJSON, &created); err != nil {
			t.Fatalf("unmarshal AppCreateRequestResult[%d]: %v", i, err)
		}
		createdIDs = append(createdIDs, created.ID)

		if i == 0 {
			// Claim and complete the first request so it holds a private receipt and frees an in-flight slot.
			claimed, err := artStore.ClaimNextAppRequest(ctx, agentID, "run-1", "broker-1", 30*time.Second, time.Now().UTC())
			if err != nil || claimed == nil || claimed.ID != created.ID {
				t.Fatalf("ClaimNextAppRequest: claimed=%+v err=%v", claimed, err)
			}
			getReq := httptest.NewRequest(http.MethodGet, "/api/v1/artifacts/"+artID+"/app/requests/"+created.ID, nil)
			getReq.Header.Set("X-Scion-Agent-Token", agentToken)
			getRec := httptest.NewRecorder()
			hubSrv.Handler().ServeHTTP(getRec, getReq)
			if getRec.Code != http.StatusOK {
				t.Fatalf("owner GET request = %d (%s), want 200", getRec.Code, getRec.Body.String())
			}
			respBody := bytes.NewBufferString(`{"result":{"receipt":"` + privateReceipt + `"}}`)
			postResp := httptest.NewRequest(http.MethodPost, "/api/v1/artifacts/"+artID+"/app/requests/"+created.ID+"/response", respBody)
			postResp.Header.Set("X-Scion-Agent-Token", agentToken)
			postResp.Header.Set("Content-Type", "application/json")
			postRec := httptest.NewRecorder()
			hubSrv.Handler().ServeHTTP(postRec, postResp)
			if postRec.Code != http.StatusOK {
				t.Fatalf("owner POST response = %d (%s), want 200", postRec.Code, postRec.Body.String())
			}
		}
	}
	firstReqID := createdIDs[0]

	dispatchesBeforeRead := transport.count.Load()
	rowsBeforeRead, _, err := artStore.ListViewerAppRequests(ctx, artID, ver1ID, adaID, 50, nil, "")
	if err != nil {
		t.Fatalf("ListViewerAppRequests(before): %v", err)
	}
	if len(rowsBeforeRead) != 6 {
		t.Fatalf("store request count before recovery = %d, want 6", len(rowsBeforeRead))
	}

	// --- 4. app_recent_checks when populated: bounded limit=5, constant summary, strict 6-field projection ---
	popRes, err := sessAda.CallTool(ctx, &mcp.CallToolParams{
		Name: "app_recent_checks",
		Arguments: map[string]any{
			"artifact_id": artID,
			"seq":         1,
		},
	})
	if err != nil {
		t.Fatalf("Ada app_recent_checks(populated): %v", err)
	}
	if popRes.IsError {
		t.Fatalf("Ada app_recent_checks(populated) IsError: %+v", popRes.Content)
	}
	popText := collectRecoveryIntegrationText(popRes.Content)
	popSCJSON, _ := json.Marshal(popRes.StructuredContent)
	if popText != emptyText {
		t.Fatalf("model-visible summary text differed between empty and populated:\nempty: %q\npop:   %q", emptyText, popText)
	}
	if string(popSCJSON) != string(emptySCJSON) {
		t.Fatalf("StructuredContent differed between empty and populated:\nempty: %s\npop:   %s", string(emptySCJSON), string(popSCJSON))
	}

	popMetaJSON, _ := json.Marshal(popRes.Meta["scion/app"])
	var popMetaMap map[string]any
	if err := json.Unmarshal(popMetaJSON, &popMetaMap); err != nil {
		t.Fatalf("unmarshal populated _meta: %v", err)
	}
	if len(popMetaMap) != 1 {
		t.Fatalf("populated _meta has unexpected keys: %v", popMetaMap)
	}
	rawList, ok := popMetaMap["requests"].([]any)
	if !ok || len(rawList) != 5 {
		t.Fatalf("populated _meta.requests len = %d, want 5 (limit=5 cap)", len(rawList))
	}
	allowedKeys := map[string]bool{
		"id": true, "seq": true, "action": true, "state": true, "revision": true, "createdAt": true,
	}
	for i, elem := range rawList {
		m, ok := elem.(map[string]any)
		if !ok {
			t.Fatalf("requests[%d] not an object", i)
		}
		if len(m) != len(allowedKeys) {
			t.Fatalf("requests[%d] keys = %v, want exact 6 keys", i, m)
		}
		for k := range m {
			if !allowedKeys[k] {
				t.Fatalf("requests[%d] contains disallowed key %q", i, k)
			}
		}
	}
	if strings.Contains(string(popMetaJSON), privateReceipt) {
		t.Fatal("app_recent_checks _meta leaked private result payload")
	}

	// Explicit history inspection via app_wait(after=0) recovers private receipt in _meta only.
	waitRes, err := sessAda.CallTool(ctx, &mcp.CallToolParams{
		Name: "app_wait",
		Arguments: map[string]any{
			"artifact_id": artID,
			"request_id":  firstReqID,
			"after":       0,
		},
	})
	if err != nil {
		t.Fatalf("Ada app_wait(after=0): %v", err)
	}
	if waitRes.IsError {
		t.Fatalf("Ada app_wait(after=0) IsError: %+v", waitRes.Content)
	}
	waitMetaJSON, _ := json.Marshal(waitRes.Meta["scion/app"])
	if !strings.Contains(string(waitMetaJSON), privateReceipt) {
		t.Fatalf("app_wait(after=0) missing private receipt in _meta: %s", string(waitMetaJSON))
	}
	waitSCJSON, _ := json.Marshal(waitRes.StructuredContent)
	if strings.Contains(collectRecoveryIntegrationText(waitRes.Content), privateReceipt) || strings.Contains(string(waitSCJSON), privateReceipt) {
		t.Fatal("app_wait(after=0) leaked private receipt into model-visible output")
	}

	// --- 5. Zero additional Hub action requests or dispatches from app_recent_checks / app_wait ---
	if transport.count.Load() != dispatchesBeforeRead {
		t.Fatalf("dispatch count changed during read-only recovery: before=%d after=%d", dispatchesBeforeRead, transport.count.Load())
	}
	rowsAfterRead, _, err := artStore.ListViewerAppRequests(ctx, artID, ver1ID, adaID, 50, nil, "")
	if err != nil {
		t.Fatalf("ListViewerAppRequests(after): %v", err)
	}
	if len(rowsAfterRead) != len(rowsBeforeRead) {
		t.Fatalf("persisted request count changed during read-only recovery: before=%d after=%d", len(rowsBeforeRead), len(rowsAfterRead))
	}

	// --- 6. Cross-viewer denial (Bo sees 0 rows in app_recent_checks and error on app_wait) ---
	boChecksRes, err := sessBo.CallTool(ctx, &mcp.CallToolParams{
		Name: "app_recent_checks",
		Arguments: map[string]any{
			"artifact_id": artID,
			"seq":         1,
		},
	})
	if err != nil {
		t.Fatalf("Bo app_recent_checks: %v", err)
	}
	if boChecksRes.IsError {
		t.Fatalf("Bo app_recent_checks IsError: %+v", boChecksRes.Content)
	}
	var boMeta mcpserver.AppRecentChecksResult
	boMetaJSON, _ := json.Marshal(boChecksRes.Meta["scion/app"])
	if err := json.Unmarshal(boMetaJSON, &boMeta); err != nil {
		t.Fatalf("unmarshal Bo AppRecentChecksResult: %v", err)
	}
	if len(boMeta.Requests) != 0 {
		t.Fatalf("Bo saw %d of Ada's requests in app_recent_checks, want 0", len(boMeta.Requests))
	}
	boWaitRes, err := sessBo.CallTool(ctx, &mcp.CallToolParams{
		Name: "app_wait",
		Arguments: map[string]any{
			"artifact_id": artID,
			"request_id":  firstReqID,
			"after":       0,
		},
	})
	if err != nil {
		t.Fatalf("Bo app_wait transport err: %v", err)
	}
	if !boWaitRes.IsError {
		t.Fatal("Bo app_wait on Ada's request succeeded, want IsError=true")
	}

	// --- 7. Cross-version filtering (publish seq=2, verify seq=2 returns 0 rows for seq=1 requests) ---
	ver2ID := uuid.NewString()
	nowV2 := time.Now().UTC()
	if err := artStore.CreateVersion(ctx, &artifacts.Version{
		ID:            ver2ID,
		ArtifactID:    artID,
		Seq:           2,
		Kind:          artifacts.VersionKindPublish,
		EntryPath:     "index.html",
		CreatedByKind: artifacts.PrincipalKindAgent,
		CreatedByRef:  agentID,
		CreatedAt:     nowV2,
		State:         artifacts.VersionStatePending,
	}, []artifacts.File{{
		VersionID: ver2ID,
		Path:      "index.html",
		Size:      24,
		SHA256:    strings.Repeat("d", 64),
		MediaType: "text/html",
		Origin:    artifacts.FileOriginUpload,
	}}, 5); err != nil {
		t.Fatalf("CreateVersion(v2): %v", err)
	}
	claim2, err := artStore.ClaimFinalize(ctx, artID, 2, nowV2.Add(-time.Hour))
	if err != nil {
		t.Fatalf("ClaimFinalize(v2): %v", err)
	}
	if _, _, err := artStore.FinalizeVersionWithApp(ctx, artID, 2, claim2, nil, 0, &artifacts.AppVersionDecl{
		ProjectID:      projectID,
		OwnerAgentID:   agentID,
		ManifestDigest: "sha256-recovery-v2",
		ContractJSON:   contractJSON,
	}); err != nil {
		t.Fatalf("FinalizeVersionWithApp(v2): %v", err)
	}

	v2ChecksRes, err := sessAda.CallTool(ctx, &mcp.CallToolParams{
		Name: "app_recent_checks",
		Arguments: map[string]any{
			"artifact_id": artID,
			"seq":         2,
		},
	})
	if err != nil {
		t.Fatalf("Ada app_recent_checks(seq=2): %v", err)
	}
	if v2ChecksRes.IsError {
		t.Fatalf("Ada app_recent_checks(seq=2) IsError: %+v", v2ChecksRes.Content)
	}
	var v2Meta mcpserver.AppRecentChecksResult
	v2MetaJSON, _ := json.Marshal(v2ChecksRes.Meta["scion/app"])
	if err := json.Unmarshal(v2MetaJSON, &v2Meta); err != nil {
		t.Fatalf("unmarshal v2 AppRecentChecksResult: %v", err)
	}
	if len(v2Meta.Requests) != 0 {
		t.Fatalf("app_recent_checks(seq=2) returned %d seq=1 requests, want 0", len(v2Meta.Requests))
	}

	// --- 8. Read-only OAuth-only credential: open_app permitted, app_load/app_action/app_recent_checks/app_wait DENIED ---
	oauthOpenRes, err := sessAdaOAuth.CallTool(ctx, &mcp.CallToolParams{
		Name:      "open_app",
		Arguments: map[string]any{"artifact_id": artID},
	})
	if err != nil || oauthOpenRes.IsError {
		t.Fatalf("OAuth open_app should succeed (#12827 intact): err=%v res=%+v", err, oauthOpenRes)
	}

	for i, tc := range []struct {
		tool string
		args map[string]any
	}{
		{
			tool: "app_load",
			args: map[string]any{"artifact_id": artID, "mount_id": "mount-oauth", "seq": 2},
		},
		{
			tool: "app_recent_checks",
			args: map[string]any{"artifact_id": artID, "seq": 1},
		},
		{
			tool: "app_wait",
			args: map[string]any{"artifact_id": artID, "request_id": firstReqID, "after": 0},
		},
		{
			tool: "app_action",
			args: map[string]any{
				"artifact_id":  artID,
				"binding":      loaded.Binding,
				"mount_id":     "mount-ada-v1",
				"operation_id": uuid.NewString(),
				"action":       "checkStatus",
				"input":        map[string]any{},
			},
		},
	} {
		rec := postMCPJSONRPC(mcpSrv, oauthBundle.AccessToken, map[string]any{
			"jsonrpc": "2.0", "id": 100 + i, "method": "tools/call",
			"params": map[string]any{"name": tc.tool, "arguments": tc.args},
		})
		if rec.Code != http.StatusForbidden {
			t.Fatalf("OAuth preview-only %s: expected HTTP 403 insufficient_scope, got %d: %s", tc.tool, rec.Code, rec.Body.String())
		}
		wwwAuth := rec.Header().Get("WWW-Authenticate")
		if !strings.Contains(wwwAuth, `error="insufficient_scope"`) || !strings.Contains(wwwAuth, `scope="mcp:artifact:read mcp:artifact:invoke"`) {
			t.Fatalf("OAuth preview-only %s: unexpected WWW-Authenticate = %q", tc.tool, wwwAuth)
		}
	}

	// Verify audit logs never recorded private receipt, signed binding, or request IDs.
	logs := logBuf.String()
	for _, secret := range append([]string{privateReceipt, loaded.Binding}, createdIDs...) {
		if strings.Contains(logs, secret) {
			t.Fatalf("MCP server logs leaked %q", secret)
		}
	}
}
