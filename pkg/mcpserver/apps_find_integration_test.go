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
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/mcpserver"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestMCPFindApp_Integration_EmbeddedStandaloneAndReadOnlyOAuth exercises an
// actual MCP client against a real Hub with two publishers in both embedded
// and standalone server modes, verifying read-only OAuth (mcp:artifact:read
// without mcp:artifact:invoke), insufficient_scope enforcement, unique find ->
// open_app handoff, namesake latest clarification, and browse=true mode.
func TestMCPFindApp_Integration_EmbeddedStandaloneAndReadOnlyOAuth(t *testing.T) {
	ctx := context.Background()
	publicURL := "https://mcp.example.test/mcp"
	redirectURI := "http://127.0.0.1/callback"
	clientID := "find-app-oauth-client"

	hubSrv, embeddedSrv, st, ops := newOAuthIntegrationStack(t, publicURL, []config.MCPOAuthStaticClientConfig{
		{
			ClientID:      clientID,
			ClientName:    "Find App Test Client",
			RedirectURIs:  []string{redirectURI},
			AllowedScopes: []string{"mcp:messaging:read", "mcp:messaging", "mcp:artifact:read"},
		},
	})
	artStore := attachArtifactStoreForTest(t, hubSrv)

	setExperiments(t, st, ops, map[string]bool{
		experiments.MCPServer:     true,
		experiments.MCPOAuth:      true,
		experiments.ArtifactsApps: true,
	})

	projA := uuid.NewString()
	projB := uuid.NewString()
	opsLeadA := uuid.NewString()
	opsLeadB := uuid.NewString()
	todoAgent := uuid.NewString()
	aliceID := uuid.NewString()

	for _, p := range []*store.Project{
		{ID: projA, Name: "Alpha", Slug: "alpha-" + projA[:8]},
		{ID: projB, Name: "Beta", Slug: "beta-" + projB[:8]},
	} {
		if err := st.CreateProject(ctx, p); err != nil {
			t.Fatalf("CreateProject: %v", err)
		}
	}
	for _, a := range []*store.Agent{
		{ID: opsLeadA, Slug: "operations-lead", Name: "Operations Lead", ProjectID: projA, Phase: "running"},
		{ID: opsLeadB, Slug: "operations-lead", Name: "Operations Lead", ProjectID: projB, Phase: "running"},
		{ID: todoAgent, Slug: "todo-agent", Name: "Todo Agent", ProjectID: projA, Phase: "running"},
	} {
		if err := st.CreateAgent(ctx, a); err != nil {
			t.Fatalf("CreateAgent: %v", err)
		}
	}
	if err := st.CreateUser(ctx, &store.User{
		ID:          aliceID,
		Email:       "alice-find@example.com",
		DisplayName: "Alice",
		Role:        store.UserRoleMember,
		Status:      "active",
		Kind:        store.UserKindHuman,
	}); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	readRole, err := st.CreateRoleDefinition(ctx, &store.RoleDefinition{
		Name:        "mcp-find-reader-" + projA[:8],
		ScopeType:   store.RoleScopeProject,
		Permissions: []string{"artifact.read"},
	})
	if err != nil {
		t.Fatalf("CreateRoleDefinition: %v", err)
	}
	for _, pid := range []string{projA, projB} {
		if _, err := st.CreateRoleBinding(ctx, &store.RoleBinding{
			RoleDefinitionID: readRole.ID,
			PrincipalType:    store.RoleBindingPrincipalUser,
			PrincipalID:      aliceID,
			ScopeType:        store.RoleScopeProject,
			ScopeID:          pid,
			CreatedBy:        aliceID,
		}); err != nil {
			t.Fatalf("CreateRoleBinding(%s): %v", pid, err)
		}
	}

	seedApp := func(projectID, ownerID, title, key string, enabledAt time.Time) string {
		artID := uuid.NewString()
		verID := uuid.NewString()
		if err := artStore.CreatePending(ctx, &artifacts.Artifact{
			ID:        artID,
			ScopeKind: artifacts.ScopeKindProject,
			ScopeRef:  projectID,
			OwnerKind: artifacts.PrincipalKindAgent,
			OwnerRef:  ownerID,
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
			CreatedByRef:  ownerID,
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
			OwnerAgentID:   ownerID,
			ManifestDigest: strings.Repeat("b", 64),
			ContractJSON:   `{"schemaVersion":1,"entry":"index.html","actions":[{"name":"ping","label":"Ping","mode":"typed","input":{},"output":{"ok":{"type":"boolean"}}}]}`,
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
		}, 100, true, &artifacts.Actor{Kind: artifacts.PrincipalKindAgent, Ref: ownerID, Authority: "owner"}); err != nil {
			t.Fatalf("PutGrant: %v", err)
		}
		return artID
	}

	t0 := time.Now().UTC().Add(-2 * time.Hour)
	todoID := seedApp(projA, todoAgent, "Interactive To-Do List", "todo-list", t0)
	_ = seedApp(projA, opsLeadA, "Ops Dashboard", "ops-dash-a", t0.Add(10*time.Minute))
	_ = seedApp(projB, opsLeadB, "Ops Dashboard", "ops-dash-b", t0.Add(20*time.Minute))

	aliceJWT, _, err := hubSrv.GetUserTokenService().MintAccessToken(hub.UserTokenSubject{
		UserID:      aliceID,
		Email:       "alice-find@example.com",
		DisplayName: "Alice",
		Role:        store.UserRoleMember,
		ClientType:  hub.ClientTypeWeb,
	})
	if err != nil {
		t.Fatalf("MintAccessToken: %v", err)
	}

	embeddedHTTP := httptest.NewServer(embeddedSrv.Handler())
	t.Cleanup(embeddedHTTP.Close)
	embeddedEP := embeddedHTTP.URL + "/mcp"

	hubHTTP := httptest.NewServer(hubSrv.Handler())
	t.Cleanup(hubHTTP.Close)
	standaloneBackend := mcpserver.NewBackend(mcpserver.BackendOptions{
		HubBaseURL:           hubHTTP.URL,
		Transport:            hubHTTP.Client().Transport,
		DisableTransportAuth: true,
	})
	standaloneSrv, err := mcpserver.New(mcpserver.Options{
		Backend:   standaloneBackend,
		PublicURL: publicURL,
	})
	if err != nil {
		t.Fatalf("mcpserver.New(standalone): %v", err)
	}
	standaloneHTTP := httptest.NewServer(standaloneSrv.Handler())
	t.Cleanup(standaloneHTTP.Close)
	standaloneEP := standaloneHTTP.URL + "/mcp"

	artReadTok := runOAuthFlowForTest(t, hubSrv, embeddedSrv, aliceJWT, clientID, redirectURI, publicURL, "mcp:artifact:read", "hub", "")
	if artReadTok.Scope != "mcp:artifact:read" {
		t.Fatalf("read-only OAuth scope = %q, want mcp:artifact:read", artReadTok.Scope)
	}
	msgOnlyTok := runOAuthFlowForTest(t, hubSrv, embeddedSrv, aliceJWT, clientID, redirectURI, publicURL, "mcp:messaging:read", "hub", "")

	for _, mode := range []struct {
		name string
		ep   string
	}{
		{"embedded", embeddedEP},
		{"standalone", standaloneEP},
	} {
		t.Run(mode.name, func(t *testing.T) {
			sess := connectIntegrationMCPClient(t, ctx, mode.ep, artReadTok.AccessToken, true)

			// 1. Unique Todo discovery -> open_app handoff with exact open_args.
			findRes, err := sess.CallTool(ctx, &mcp.CallToolParams{
				Name:      "find_app",
				Arguments: map[string]any{"query": "Todo"},
			})
			if err != nil || findRes.IsError {
				t.Fatalf("find_app(Todo) failed: err=%v res=%+v", err, findRes)
			}
			var out mcpserver.FindAppResult
			raw, _ := json.Marshal(findRes.StructuredContent)
			if err := json.Unmarshal(raw, &out); err != nil {
				t.Fatalf("unmarshal FindAppResult: %v", err)
			}
			if out.Status != artifacts.FindAppStatusUnique || out.OpenArgs == nil || out.OpenArgs.ArtifactID != todoID || out.OpenArgs.Seq != 1 {
				t.Fatalf("unexpected unique find_app result: %+v", out)
			}

			openRes, err := sess.CallTool(ctx, &mcp.CallToolParams{
				Name:      "open_app",
				Arguments: map[string]any{"artifact_id": out.OpenArgs.ArtifactID, "seq": out.OpenArgs.Seq},
			})
			if err != nil || openRes.IsError {
				t.Fatalf("open_app with open_args failed: err=%v res=%+v", err, openRes)
			}

			// 2. Namesake publisher with latest=true refuses silent winner.
			nameRes, err := sess.CallTool(ctx, &mcp.CallToolParams{
				Name:      "find_app",
				Arguments: map[string]any{"query": "Dashboard", "publisher": "operations-lead", "latest": true},
			})
			if err != nil || nameRes.IsError {
				t.Fatalf("find_app(namesake latest) failed: err=%v res=%+v", err, nameRes)
			}
			var nameOut mcpserver.FindAppResult
			rawN, _ := json.Marshal(nameRes.StructuredContent)
			_ = json.Unmarshal(rawN, &nameOut)
			if nameOut.Status != artifacts.FindAppStatusMultiple || nameOut.OpenArgs != nil || len(nameOut.Matches) != 2 {
				t.Fatalf("expected multiple without open_args for namesake latest, got %+v", nameOut)
			}

			// 3. Browse mode returns list-only with no open_args.
			browseRes, err := sess.CallTool(ctx, &mcp.CallToolParams{
				Name:      "find_app",
				Arguments: map[string]any{"browse": true, "project_id": projB},
			})
			if err != nil || browseRes.IsError {
				t.Fatalf("find_app(browse) failed: err=%v res=%+v", err, browseRes)
			}
			var browseOut mcpserver.FindAppResult
			rawB, _ := json.Marshal(browseRes.StructuredContent)
			_ = json.Unmarshal(rawB, &browseOut)
			if browseOut.Status != artifacts.FindAppStatusMultiple || browseOut.OpenArgs != nil || len(browseOut.Matches) != 1 {
				t.Fatalf("unexpected browse result: %+v", browseOut)
			}

			// 4. OAuth token lacking mcp:artifact:read gets 403 insufficient_scope at HTTP boundary.
			rpcBody, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      1,
				"method":  "tools/call",
				"params": map[string]any{
					"name":      "find_app",
					"arguments": map[string]any{"query": "Todo"},
				},
			})
			httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, mode.ep, bytes.NewReader(rpcBody))
			if err != nil {
				t.Fatalf("NewRequest: %v", err)
			}
			httpReq.Header.Set("Authorization", "Bearer "+msgOnlyTok.AccessToken)
			httpReq.Header.Set("Content-Type", "application/json")
			httpReq.Header.Set("Accept", "application/json, text/event-stream")
			httpResp, err := http.DefaultClient.Do(httpReq)
			if err != nil {
				t.Fatalf("Do(insufficient_scope): %v", err)
			}
			_ = httpResp.Body.Close()
			if httpResp.StatusCode != http.StatusForbidden {
				t.Fatalf("expected 403 insufficient_scope for messaging-only token, got %d", httpResp.StatusCode)
			}
			if !strings.Contains(httpResp.Header.Get("WWW-Authenticate"), "insufficient_scope") {
				t.Fatalf("expected insufficient_scope in WWW-Authenticate, got %q", httpResp.Header.Get("WWW-Authenticate"))
			}
		})
	}
}
