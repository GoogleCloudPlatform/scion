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

package hub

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
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// TestArtifactsFindAppRoute pins POST /api/v1/artifacts/find-app on a real Hub
// Server with SQLite artifact storage, real artifactHost publisher/project
// resolution, experiment gating, project-access label disclosure, and scoped
// UAT boundary/ceiling isolation (ptone/scion#12967).
func TestArtifactsFindAppRoute(t *testing.T) {
	ctx := context.Background()
	srv, st := testServer(t)

	artStore, _ := enableArtifactsForTest(t, srv)

	projA := uuid.NewString()
	projB := uuid.NewString()
	agentA := uuid.NewString()
	agentB := uuid.NewString()
	userID := uuid.NewString()

	require.NoError(t, st.CreateProject(ctx, &store.Project{ID: projA, Name: "Alpha Project", Slug: "alpha-" + projA[:8]}))
	require.NoError(t, st.CreateProject(ctx, &store.Project{ID: projB, Name: "Beta Project", Slug: "beta-" + projB[:8]}))
	require.NoError(t, st.CreateAgent(ctx, &store.Agent{ID: agentA, Slug: "operations-lead", Name: "Operations Lead", ProjectID: projA, Phase: "running"}))
	require.NoError(t, st.CreateAgent(ctx, &store.Agent{ID: agentB, Slug: "secret-publisher", Name: "Secret Publisher", ProjectID: projB, Phase: "running"}))
	require.NoError(t, st.CreateUser(ctx, &store.User{
		ID:          userID,
		Email:       "viewer-" + userID[:8] + "@example.com",
		DisplayName: "Viewer",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
	}))

	readRole, err := st.CreateRoleDefinition(ctx, &store.RoleDefinition{
		Name:        "find-app-reader-" + projA[:8],
		ScopeType:   store.RoleScopeProject,
		Permissions: []string{"artifact.read"},
	})
	require.NoError(t, err)
	_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: readRole.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      userID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          projA,
		CreatedBy:        userID,
	})
	require.NoError(t, err)

	seedApp := func(projectID, ownerID, title, key string, grantUser string) string {
		now := time.Now().UTC()
		artID := uuid.NewString()
		verID := uuid.NewString()
		require.NoError(t, artStore.CreatePending(ctx, &artifacts.Artifact{
			ID:        artID,
			ScopeKind: artifacts.ScopeKindProject,
			ScopeRef:  projectID,
			OwnerKind: artifacts.PrincipalKindAgent,
			OwnerRef:  ownerID,
			Key:       key,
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
			CreatedByRef:  ownerID,
			CreatedAt:     now,
			State:         artifacts.VersionStatePending,
		}, []artifacts.File{{
			VersionID: verID,
			Path:      "index.html",
			Size:      10,
			SHA256:    strings.Repeat("a", 64),
			MediaType: "text/html",
			Origin:    artifacts.FileOriginUpload,
		}}, nil))
		claim, err := artStore.ClaimFinalize(ctx, artID, 1, now.Add(-time.Minute))
		require.NoError(t, err)
		_, _, err = artStore.FinalizeVersionWithApp(ctx, artID, 1, claim, nil, 0, &artifacts.AppVersionDecl{
			ProjectID:      projectID,
			OwnerAgentID:   ownerID,
			ManifestDigest: strings.Repeat("b", 64),
			ContractJSON:   `{"schemaVersion":1,"entry":"index.html","actions":[{"name":"ping","label":"Ping","mode":"typed","input":{},"output":{"ok":{"type":"boolean"}}}]}`,
		})
		require.NoError(t, err)
		if grantUser != "" {
			_, err = artStore.PutGrant(ctx, &artifacts.Grant{
				ID:          uuid.NewString(),
				ArtifactID:  artID,
				SubjectKind: artifacts.SubjectPrincipal,
				SubjectRef:  artifacts.PrincipalRef(artifacts.PrincipalKindUser, grantUser),
				Permission:  artifacts.GrantRead,
				CreatedAt:   now,
			}, 100, true, &artifacts.Actor{Kind: artifacts.PrincipalKindAgent, Ref: ownerID, Authority: "owner"})
			require.NoError(t, err)
		} else {
			_, err = artStore.PutGrant(ctx, &artifacts.Grant{
				ID:          uuid.NewString(),
				ArtifactID:  artID,
				SubjectKind: artifacts.SubjectScope,
				SubjectRef:  projectID,
				Permission:  artifacts.GrantRead,
				CreatedAt:   now,
			}, 100, true, &artifacts.Actor{Kind: artifacts.PrincipalKindAgent, Ref: ownerID, Authority: "owner"})
			require.NoError(t, err)
		}
		return artID
	}

	appAID := seedApp(projA, agentA, "Interactive To-Do List", "todo-list", "")
	appBSharedID := seedApp(projB, agentB, "Direct Shared Tracker", "shared-tracker", userID)
	_ = seedApp(projB, agentB, "Hidden Beta Dashboard", "hidden-beta", "")

	doFind := func(token, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/artifacts/find-app", bytes.NewBufferString(body))
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}

	sessionJWT, _, _, err := srv.userTokenService.GenerateTokenPair(userID, "viewer@example.com", "Viewer", string(store.UserRoleMember), ClientTypeWeb)
	require.NoError(t, err)

	// 1. Default-off hub.artifacts_apps -> 404.
	require.False(t, srv.experimentEnabled(experiments.ArtifactsApps))
	recOff := doFind(sessionJWT, `{"query":"Todo"}`)
	require.Equal(t, http.StatusNotFound, recOff.Code)

	// Enable hub.artifacts_apps.
	enableArtifactsAppsForTest(t, srv)

	// 2. Session user finds projA app with both publisher and project name disclosed.
	recA := doFind(sessionJWT, `{"query":"Todo","publisher":"operations-lead"}`)
	require.Equal(t, http.StatusOK, recA.Code)
	require.Equal(t, "private, no-store", recA.Header().Get("Cache-Control"))
	var respA artifacts.FindAppResponse
	require.NoError(t, json.Unmarshal(recA.Body.Bytes(), &respA))
	require.Equal(t, artifacts.FindAppStatusUnique, respA.Status)
	require.NotNil(t, respA.OpenArgs)
	require.Equal(t, appAID, respA.OpenArgs.ArtifactID)
	require.Equal(t, 1, respA.OpenArgs.Seq)
	require.Equal(t, "Operations Lead", respA.Matches[0].Publisher)
	require.Equal(t, "Alpha Project", respA.Matches[0].Project)

	// 3. Direct-shared app in projB (where user lacks project membership) omits project name.
	recDirect := doFind(sessionJWT, `{"query":"Direct Shared"}`)
	require.Equal(t, http.StatusOK, recDirect.Code)
	var respDirect artifacts.FindAppResponse
	require.NoError(t, json.Unmarshal(recDirect.Body.Bytes(), &respDirect))
	require.Equal(t, artifacts.FindAppStatusUnique, respDirect.Status)
	require.Equal(t, appBSharedID, respDirect.Matches[0].ArtifactID)
	require.Equal(t, "", respDirect.Matches[0].Project, "must not disclose project name without project access")

	// 4. Hidden app in projB returns status=none.
	recHidden := doFind(sessionJWT, `{"query":"Hidden Beta"}`)
	require.Equal(t, http.StatusOK, recHidden.Code)
	var respHidden artifacts.FindAppResponse
	require.NoError(t, json.Unmarshal(recHidden.Body.Bytes(), &respHidden))
	require.Equal(t, artifacts.FindAppStatusNone, respHidden.Status)
	require.Empty(t, respHidden.Matches)
	require.Nil(t, respHidden.OpenArgs)

	// 5. Scoped UAT bounded to projA with artifact:read sees projA app, not projB direct-shared app.
	userSession := NewAuthenticatedUser(userID, "viewer@example.com", "Viewer", store.UserRoleMember, "session")
	uatProjA := artifactTestUAT(t, userSession, projA, "artifact:read")
	recUATA := identityArtifactRequest(t, srv, uatProjA, http.MethodPost, "/api/v1/artifacts/find-app", []byte(`{"browse":true}`))
	require.Equal(t, http.StatusOK, recUATA.Code)
	var respUATA artifacts.FindAppResponse
	require.NoError(t, json.Unmarshal(recUATA.Body.Bytes(), &respUATA))
	require.Equal(t, artifacts.FindAppStatusMultiple, respUATA.Status)
	require.Nil(t, respUATA.OpenArgs)
	require.Len(t, respUATA.Matches, 1)
	require.Equal(t, appAID, respUATA.Matches[0].ArtifactID)

	// 6. Scoped UAT without artifact:read gets 200 status=none (no existence oracle).
	uatNoRead := artifactTestUAT(t, userSession, projA, "project:read")
	recNoRead := identityArtifactRequest(t, srv, uatNoRead, http.MethodPost, "/api/v1/artifacts/find-app", []byte(`{"query":"Todo"}`))
	require.Equal(t, http.StatusOK, recNoRead.Code)
	var respNoRead artifacts.FindAppResponse
	require.NoError(t, json.Unmarshal(recNoRead.Body.Bytes(), &respNoRead))
	require.Equal(t, artifacts.FindAppStatusNone, respNoRead.Status)
	require.Empty(t, respNoRead.Matches)
}
