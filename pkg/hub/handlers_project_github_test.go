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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/githubapp"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type projectGitHubFakeAPI struct {
	srv *httptest.Server

	mu             sync.Mutex
	appSlug        string
	appEvents      []string
	appPermissions map[string]string
	appStatus      int
	repoStatus     int
	repoAccess     map[string]map[string]githubapp.RepoAccess
	appCalls       int
	repoCalls      int
	mintPerms      []map[string]string
}

func newProjectGitHubFakeAPI(t *testing.T, slug string, appPerms map[string]string) *projectGitHubFakeAPI {
	t.Helper()
	f := &projectGitHubFakeAPI{
		appSlug:        slug,
		appPermissions: appPerms,
		repoAccess:     map[string]map[string]githubapp.RepoAccess{},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/app", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.appCalls++
		appStatus := f.appStatus
		perms := make(map[string]string, len(f.appPermissions))
		for k, v := range f.appPermissions {
			perms[k] = v
		}
		events := append([]string(nil), f.appEvents...)
		s := f.appSlug
		f.mu.Unlock()
		if appStatus != 0 {
			w.WriteHeader(appStatus)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"id":          1,
			"slug":        s,
			"events":      events,
			"permissions": perms,
		})
	})
	mux.HandleFunc("/repos/", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.repoCalls++
		if f.repoStatus != 0 {
			w.WriteHeader(f.repoStatus)
			return
		}
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		repo := strings.ToLower(strings.TrimPrefix(r.URL.Path, "/repos/"))
		access, ok := f.repoAccess[tok][repo]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"full_name":   repo,
			"permissions": access,
		})
	})
	mux.HandleFunc("/app/installations/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/access_tokens") {
			http.NotFound(w, r)
			return
		}
		var body struct {
			Repositories []string          `json:"repositories"`
			Permissions  map[string]string `json:"permissions"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		f.mintPerms = append(f.mintPerms, body.Permissions)
		f.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"token":      "ghs_test_minted_token",
			"expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
		})
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *projectGitHubFakeAPI) grant(token, ownerRepo string, access githubapp.RepoAccess) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.repoAccess[token] == nil {
		f.repoAccess[token] = map[string]githubapp.RepoAccess{}
	}
	f.repoAccess[token][strings.ToLower(ownerRepo)] = access
}

func (f *projectGitHubFakeAPI) callCounts() (appCalls, repoCalls int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.appCalls, f.repoCalls
}

func (f *projectGitHubFakeAPI) lastMintPerms() map[string]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.mintPerms) == 0 {
		return nil
	}
	return f.mintPerms[len(f.mintPerms)-1]
}

func setupProjectGitHubTestHub(t *testing.T, fakeAPI *projectGitHubFakeAPI) (*Server, store.Store, *store.User) {
	t.Helper()
	srv, st := testServer(t)

	srv.mu.Lock()
	srv.config.GitHubAppConfig.AppID = 1
	srv.config.GitHubAppConfig.APIBaseURL = fakeAPI.srv.URL
	srv.config.GitHubAppConfig.PrivateKey = generateTestGitHubAppKey(t)
	srv.config.GitHubAppConfig.InstallationURL = "https://github.com/apps/test-scion-bot/installations/new"
	srv.mu.Unlock()

	// Seed the App identity cache once (not during GET /projects/{id}/github).
	_, ok := srv.GitHubAppIdentity(context.Background())
	require.True(t, ok, "expected fake GET /app to populate identity cache")

	admin := &store.User{
		ID:          tid("pg-hub-admin"),
		Email:       "pg-admin@example.com",
		DisplayName: "PG Admin",
		Role:        store.UserRoleAdmin,
		Status:      store.UserStatusActive,
	}
	require.NoError(t, st.CreateUser(context.Background(), admin))

	// Grant the hub admin role binding so routePermissionDecision and githubBindingUserIsAdmin allow bind.
	if roleDef, err := st.GetRoleDefinitionByName(context.Background(), store.SystemRoleHubAdmin, store.RoleScopeSystem); err == nil && roleDef != nil {
		_, _ = st.CreateRoleBinding(context.Background(), &store.RoleBinding{
			RoleDefinitionID: roleDef.ID,
			PrincipalType:    store.RoleBindingPrincipalUser,
			PrincipalID:      admin.ID,
			ScopeType:        store.RoleScopeSystem,
			CreatedBy:        admin.ID,
			CreatedAt:        time.Now(),
		})
	}

	return srv, st, admin
}

func TestProjectGitHub_ReadModelStatesAndNoGitHubCalls(t *testing.T) {
	fakeAPI := newProjectGitHubFakeAPI(t, "test-scion-bot", map[string]string{
		"contents":      "write",
		"pull_requests": "write",
		"issues":        "write",
		"metadata":      "read",
	})
	srv, st, admin := setupProjectGitHubTestHub(t, fakeAPI)
	ctx := context.Background()

	require.NoError(t, st.CreateGitHubInstallation(ctx, &store.GitHubInstallation{
		InstallationID: 4412,
		AccountLogin:   "acme",
		AccountType:    "Organization",
		AppID:          1,
		Status:         store.GitHubInstallationStatusActive,
	}))

	// 1. Unassociated project.
	unassoc := &store.Project{
		ID:        tid("pg-unassoc"),
		Name:      "pg-unassoc",
		Slug:      tid("pg-unassoc"),
		GitRemote: fakeAPI.srv.URL + "/acme/api",
		CreatedBy: admin.ID,
		Created:   time.Now(),
		Updated:   time.Now(),
	}
	require.NoError(t, st.CreateProject(ctx, unassoc))

	appBefore, repoBefore := fakeAPI.callCounts()
	rec := doRequestAsUser(t, srv, admin, http.MethodGet, "/api/v1/projects/"+unassoc.ID+"/github", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	// Ensure omitted M3/M1.4 fields are absent.
	var raw map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &raw))
	assert.NotContains(t, raw, "extra_repos")
	assert.NotContains(t, raw, "triggers_readiness")

	var resp ProjectGitHubResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, unassoc.ID, resp.ProjectID)
	assert.True(t, resp.App.Configured)
	assert.Equal(t, "test-scion-bot", resp.App.Slug)
	assert.Equal(t, "acme", resp.Remote.Owner)
	assert.Equal(t, "api", resp.Remote.Repo)
	assert.True(t, resp.Remote.OnAppHost)
	assert.Nil(t, resp.Association.InstallationID)
	assert.Nil(t, resp.Association.Basis)
	assert.False(t, resp.Association.Authorized)
	assert.Equal(t, "default", resp.Permissions.Mode)
	assert.Empty(t, resp.Permissions.Effective)
	assert.True(t, resp.Can.Bind)
	assert.True(t, resp.Can.EditPermissions)
	assert.True(t, resp.Can.Discover)

	appAfter, repoAfter := fakeAPI.callCounts()
	assert.Equal(t, appBefore, appAfter, "GET /github must not call GitHub /app")
	assert.Equal(t, repoBefore, repoAfter, "GET /github must not call GitHub /repos")

	// MethodNotAllowed on POST.
	recMethod := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/projects/"+unassoc.ID+"/github", nil)
	assert.Equal(t, http.StatusMethodNotAllowed, recMethod.Code)

	// 2. Admin-bound project (via PUT /github-installation).
	bindRec := doRequestAsUser(t, srv, admin, http.MethodPut, "/api/v1/projects/"+unassoc.ID+"/github-installation", map[string]int64{
		"installation_id": 4412,
	})
	require.Equal(t, http.StatusOK, bindRec.Code, bindRec.Body.String())

	appBefore, repoBefore = fakeAPI.callCounts()
	rec = doRequestAsUser(t, srv, admin, http.MethodGet, "/api/v1/projects/"+unassoc.ID+"/github", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.NotNil(t, resp.Association.InstallationID)
	assert.Equal(t, int64(4412), *resp.Association.InstallationID)
	assert.Equal(t, "acme", resp.Association.AccountLogin)
	require.NotNil(t, resp.Association.Basis)
	assert.Equal(t, githubAssociationBasisAdminBinding, *resp.Association.Basis)
	assert.True(t, resp.Association.WriteAllowed)
	assert.True(t, resp.Association.Authorized)
	assert.True(t, resp.Association.Verified)
	assert.Equal(t, admin.ID, resp.Association.BoundBy)
	assert.Equal(t, admin.DisplayName, resp.Association.BoundByName)
	assert.NotEmpty(t, resp.Association.BoundAt)
	assert.True(t, resp.Permissions.AppGrantKnown)
	assert.Equal(t, "https://github.com/apps/test-scion-bot/installations/new", resp.App.InstallationURL)

	// When the binding admin has no display name, bound_by_name falls back to
	// a neutral label and must NOT expose the admin's email address.
	admin.DisplayName = ""
	require.NoError(t, st.UpdateUser(ctx, admin))
	recNoName := doRequestAsUser(t, srv, admin, http.MethodGet, "/api/v1/projects/"+unassoc.ID+"/github", nil)
	require.Equal(t, http.StatusOK, recNoName.Code, recNoName.Body.String())
	var noNameResp ProjectGitHubResponse
	require.NoError(t, json.Unmarshal(recNoName.Body.Bytes(), &noNameResp))
	assert.Equal(t, "a hub admin", noNameResp.Association.BoundByName)
	assert.NotContains(t, noNameResp.Association.BoundByName, admin.Email)
	admin.DisplayName = "PG Admin"
	require.NoError(t, st.UpdateUser(ctx, admin))
	assert.Equal(t, map[string]string{
		"contents":      "write",
		"pull_requests": "write",
		"issues":        "write",
		"metadata":      "read",
	}, resp.Permissions.Effective)
	assert.Empty(t, resp.Permissions.Capped)
	assert.Empty(t, resp.Permissions.CapReasons)

	appAfter, repoAfter = fakeAPI.callCounts()
	assert.Equal(t, appBefore, appAfter)
	assert.Equal(t, repoBefore, repoAfter)

	// 3. Creator-proof project (populated in association report cache).
	creator := &store.User{
		ID:          tid("pg-creator"),
		Email:       "pg-creator@example.com",
		DisplayName: "PG Creator",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
	}
	require.NoError(t, st.CreateUser(ctx, creator))
	require.NoError(t, st.CreateSecret(ctx, &store.Secret{
		ID:             tid("pg-creator-tok"),
		Key:            "GITHUB_TOKEN",
		EncryptedValue: "ghp_creator_push",
		SecretType:     store.SecretTypeEnvironment,
		Target:         "GITHUB_TOKEN",
		Scope:          store.ScopeUser,
		ScopeID:        creator.ID,
	}))
	srv.SetSecretBackend(secret.NewLocalBackend(st, "test-hub-id", "test-secret"))
	fakeAPI.grant("ghp_creator_push", "acme/web", githubapp.RepoAccess{Pull: true, Push: true})

	instID := int64(4412)
	creatorProj := &store.Project{
		ID:                   tid("pg-creator-proj"),
		Name:                 "pg-creator-proj",
		Slug:                 tid("pg-creator-proj"),
		GitRemote:            fakeAPI.srv.URL + "/acme/web",
		CreatedBy:            creator.ID,
		GitHubInstallationID: &instID,
		Created:              time.Now(),
		Updated:              time.Now(),
	}
	require.NoError(t, st.CreateProject(ctx, creatorProj))

	// Populate the association report cache once (simulating background/admin report).
	_, _, err := srv.githubAssociationReport(ctx, false)
	require.NoError(t, err)

	appBefore, repoBefore = fakeAPI.callCounts()
	rec = doRequestAsUser(t, srv, admin, http.MethodGet, "/api/v1/projects/"+creatorProj.ID+"/github", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var creatorResp ProjectGitHubResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &creatorResp))
	require.NotNil(t, creatorResp.Association.Basis)
	assert.Equal(t, githubAssociationBasisCreatorPush, *creatorResp.Association.Basis)
	assert.True(t, creatorResp.Association.Authorized)
	assert.True(t, creatorResp.Association.WriteAllowed)
	assert.Empty(t, creatorResp.Association.BoundBy)
	assert.Empty(t, creatorResp.Association.BoundAt)

	appAfter, repoAfter = fakeAPI.callCounts()
	assert.Equal(t, appBefore, appAfter, "GET /github must not call GitHub /app")
	assert.Equal(t, repoBefore, repoAfter, "GET /github must use cached report entry without calling GitHub /repos")
}

func TestProjectGitHub_AuthzAndCapabilities(t *testing.T) {
	fakeAPI := newProjectGitHubFakeAPI(t, "test-scion-bot", map[string]string{
		"contents": "write",
		"metadata": "read",
	})
	srv, st, admin := setupProjectGitHubTestHub(t, fakeAPI)
	ctx := context.Background()

	require.NoError(t, st.CreateGitHubInstallation(ctx, &store.GitHubInstallation{
		InstallationID: 7711,
		AccountLogin:   "acme",
		AccountType:    "Organization",
		AppID:          1,
		Status:         store.GitHubInstallationStatusActive,
	}))

	projAdmin := &store.User{
		ID:          tid("pg-proj-admin"),
		Email:       "pg-proj-admin@example.com",
		DisplayName: "Project Admin",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
	}
	outsider := &store.User{
		ID:          tid("pg-outsider"),
		Email:       "pg-outsider@example.com",
		DisplayName: "Outsider",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
	}
	projViewer := &store.User{
		ID:          tid("pg-proj-viewer"),
		Email:       "pg-proj-viewer@example.com",
		DisplayName: "Project Viewer",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
	}
	require.NoError(t, st.CreateUser(ctx, projAdmin))
	require.NoError(t, st.CreateUser(ctx, outsider))
	require.NoError(t, st.CreateUser(ctx, projViewer))

	proj := &store.Project{
		ID:        tid("pg-authz"),
		Name:      "pg-authz",
		Slug:      tid("pg-authz"),
		GitRemote: fakeAPI.srv.URL + "/acme/authz-repo",
		OwnerID:   projAdmin.ID,
		CreatedBy: projAdmin.ID,
		Created:   time.Now(),
		Updated:   time.Now(),
	}
	require.NoError(t, st.CreateProject(ctx, proj))

	// Give projAdmin and admin the project-admin role on proj so admin can also mint a project-scoped UAT.
	if roleDef, err := st.GetRoleDefinitionByName(ctx, store.ProjectRoleAdmin, store.RoleScopeProject); err == nil && roleDef != nil {
		for _, uid := range []string{projAdmin.ID, admin.ID} {
			_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
				RoleDefinitionID: roleDef.ID,
				PrincipalType:    store.RoleBindingPrincipalUser,
				PrincipalID:      uid,
				ScopeType:        store.RoleScopeProject,
				ScopeID:          proj.ID,
				CreatedBy:        admin.ID,
				CreatedAt:        time.Now(),
			})
			require.NoError(t, err)
		}
	}

	// Give projViewer the read-only project-viewer role on proj.
	if viewerRole, err := st.GetRoleDefinitionByName(ctx, store.ProjectRoleViewer, store.RoleScopeProject); err == nil && viewerRole != nil {
		_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
			RoleDefinitionID: viewerRole.ID,
			PrincipalType:    store.RoleBindingPrincipalUser,
			PrincipalID:      projViewer.ID,
			ScopeType:        store.RoleScopeProject,
			ScopeID:          proj.ID,
			CreatedBy:        admin.ID,
			CreatedAt:        time.Now(),
		})
		require.NoError(t, err)
	}

	// Non-member gets 403 or 404.
	recOut := doRequestAsUser(t, srv, outsider, http.MethodGet, "/api/v1/projects/"+proj.ID+"/github", nil)
	assert.Contains(t, []int{http.StatusForbidden, http.StatusNotFound}, recOut.Code, "outsider should be denied: %s", recOut.Body.String())

	// Read-only project viewer gets 200 with all write capabilities false and DELETE /github-installation 403.
	recViewer := doRequestAsUser(t, srv, projViewer, http.MethodGet, "/api/v1/projects/"+proj.ID+"/github", nil)
	require.Equal(t, http.StatusOK, recViewer.Code, recViewer.Body.String())
	var viewerResp ProjectGitHubResponse
	require.NoError(t, json.Unmarshal(recViewer.Body.Bytes(), &viewerResp))
	assert.False(t, viewerResp.Can.Bind, "project viewer must not have can.bind")
	assert.False(t, viewerResp.Can.Unbind, "project viewer must not have can.unbind")
	assert.False(t, viewerResp.Can.Check, "project viewer must not have can.check")
	assert.False(t, viewerResp.Can.EditPermissions, "project viewer must not have can.edit_permissions")
	assert.False(t, viewerResp.Can.Discover, "project viewer must not have can.discover")

	recViewerDel := doRequestAsUser(t, srv, projViewer, http.MethodDelete, "/api/v1/projects/"+proj.ID+"/github-installation", nil)
	assert.Equal(t, http.StatusForbidden, recViewerDel.Code, "project viewer DELETE /github-installation must be 403: %s", recViewerDel.Body.String())

	// Non-hub-admin project admin gets 200 with can.bind=false, can.unbind=true, can.check=true, can.edit_permissions=true, can.discover=false.
	recMember := doRequestAsUser(t, srv, projAdmin, http.MethodGet, "/api/v1/projects/"+proj.ID+"/github", nil)
	require.Equal(t, http.StatusOK, recMember.Code, recMember.Body.String())
	var resp ProjectGitHubResponse
	require.NoError(t, json.Unmarshal(recMember.Body.Bytes(), &resp))
	assert.False(t, resp.Can.Bind, "non-hub-admin must not have can.bind")
	assert.False(t, resp.Can.Discover, "non-hub-admin must not have can.discover")
	assert.True(t, resp.Can.Unbind, "project admin should have can.unbind")
	assert.True(t, resp.Can.Check, "project admin should have can.check")
	assert.True(t, resp.Can.EditPermissions, "project admin should have can.edit_permissions")
	assert.Empty(t, resp.App.InstallationURL, "non-discover caller should not receive installation_url")

	// Non-admin PUT bind still returns 403.
	recPut := doRequestAsUser(t, srv, projAdmin, http.MethodPut, "/api/v1/projects/"+proj.ID+"/github-installation", map[string]int64{
		"installation_id": 7711,
	})
	assert.Equal(t, http.StatusForbidden, recPut.Code, "non-hub-admin PUT bind must be 403: %s", recPut.Body.String())

	// Hub admin gets can.bind=true, can.unbind=true, can.check=true, can.discover=true.
	recAdmin := doRequestAsUser(t, srv, admin, http.MethodGet, "/api/v1/projects/"+proj.ID+"/github", nil)
	require.Equal(t, http.StatusOK, recAdmin.Code, recAdmin.Body.String())
	require.NoError(t, json.Unmarshal(recAdmin.Body.Bytes(), &resp))
	assert.True(t, resp.Can.Bind)
	assert.True(t, resp.Can.Unbind)
	assert.True(t, resp.Can.Check)
	assert.True(t, resp.Can.Discover)
	assert.True(t, resp.Can.EditPermissions)
	assert.Equal(t, "https://github.com/apps/test-scion-bot/installations/new", resp.App.InstallationURL)

	// Hub admin using a project-scoped UAT must get can.bind=false (hub boundary required) and PUT 403.
	tokRec := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/auth/tokens", map[string]interface{}{
		"name":     "proj-scoped-admin-uat",
		"boundary": map[string]string{"kind": "project", "projectId": proj.ID},
		"scopes":   []string{"project:read", "project:update"},
	})
	require.Equal(t, http.StatusCreated, tokRec.Code, tokRec.Body.String())
	var tokResp struct {
		Token string `json:"token"`
	}
	require.NoError(t, json.Unmarshal(tokRec.Body.Bytes(), &tokResp))
	require.NotEmpty(t, tokResp.Token)

	recUAT := doRequestWithUAT(t, srv, tokResp.Token, http.MethodGet, "/api/v1/projects/"+proj.ID+"/github", nil)
	require.Equal(t, http.StatusOK, recUAT.Code, recUAT.Body.String())
	var uatResp ProjectGitHubResponse
	require.NoError(t, json.Unmarshal(recUAT.Body.Bytes(), &uatResp))
	assert.False(t, uatResp.Can.Bind, "project-scoped UAT must never get can.bind=true")
	assert.False(t, uatResp.Can.Discover, "project-scoped UAT must never get can.discover=true")
	assert.True(t, uatResp.Can.Unbind)
	assert.True(t, uatResp.Can.Check)

	recUATPut := doRequestWithUAT(t, srv, tokResp.Token, http.MethodPut, "/api/v1/projects/"+proj.ID+"/github-installation", map[string]int64{
		"installation_id": 7711,
	})
	assert.Equal(t, http.StatusForbidden, recUATPut.Code, "project-scoped UAT PUT bind must be 403: %s", recUATPut.Body.String())
}

func TestProjectGitHub_ColdAppIdentity(t *testing.T) {
	fakeAPI := newProjectGitHubFakeAPI(t, "cold-app", map[string]string{
		"contents":      "write",
		"pull_requests": "write",
		"issues":        "write",
		"metadata":      "read",
	})
	srv, st, admin := setupProjectGitHubTestHub(t, fakeAPI)
	ctx := context.Background()

	require.NoError(t, st.CreateGitHubInstallation(ctx, &store.GitHubInstallation{
		InstallationID: 8101,
		AccountLogin:   "acme",
		AccountType:    "Organization",
		AppID:          1,
		Status:         store.GitHubInstallationStatusActive,
	}))
	proj := &store.Project{
		ID:        tid("pg-cold-id"),
		Name:      "pg-cold-id",
		Slug:      tid("pg-cold-id"),
		GitRemote: fakeAPI.srv.URL + "/acme/cold-id-repo",
		CreatedBy: admin.ID,
		Created:   time.Now(),
		Updated:   time.Now(),
	}
	require.NoError(t, st.CreateProject(ctx, proj))
	bindRec := doRequestAsUser(t, srv, admin, http.MethodPut, "/api/v1/projects/"+proj.ID+"/github-installation", map[string]int64{"installation_id": 8101})
	require.Equal(t, http.StatusOK, bindRec.Code)

	// Reset App identity cache (simulating hub restart): GET /github populates via ensureGitHubAppIdentity (1 /app call), no false app_grant caps.
	srv.githubAppIdentity.reset()
	appBefore, _ := fakeAPI.callCounts()

	rec := doRequestAsUser(t, srv, admin, http.MethodGet, "/api/v1/projects/"+proj.ID+"/github", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var resp ProjectGitHubResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.True(t, resp.Permissions.AppGrantKnown)
	assert.Equal(t, "cold-app", resp.App.Slug)
	assert.Equal(t, map[string]string{
		"contents":      "write",
		"pull_requests": "write",
		"issues":        "write",
		"metadata":      "read",
	}, resp.Permissions.Effective)
	assert.Empty(t, resp.Permissions.Capped)
	assert.Empty(t, resp.Permissions.CapReasons)

	appAfterFirst, _ := fakeAPI.callCounts()
	assert.Equal(t, appBefore+1, appAfterFirst, "cold identity cache should fetch GET /app once")

	// Second GET reuses cached App identity with 0 additional /app calls.
	rec2 := doRequestAsUser(t, srv, admin, http.MethodGet, "/api/v1/projects/"+proj.ID+"/github", nil)
	require.Equal(t, http.StatusOK, rec2.Code)
	appAfterSecond, _ := fakeAPI.callCounts()
	assert.Equal(t, appAfterFirst, appAfterSecond, "warm identity cache must not call GET /app again")

	// When GET /app fails, app_grant_known=false, app_granted=null, and NO false app_grant caps are reported.
	fakeAPI.mu.Lock()
	fakeAPI.appStatus = http.StatusInternalServerError
	fakeAPI.mu.Unlock()
	srv.githubAppIdentity.reset()

	recFail := doRequestAsUser(t, srv, admin, http.MethodGet, "/api/v1/projects/"+proj.ID+"/github", nil)
	require.Equal(t, http.StatusOK, recFail.Code, recFail.Body.String())
	var failResp ProjectGitHubResponse
	require.NoError(t, json.Unmarshal(recFail.Body.Bytes(), &failResp))
	assert.False(t, failResp.Permissions.AppGrantKnown)
	assert.Nil(t, failResp.Permissions.AppGranted)
	assert.Empty(t, failResp.Permissions.Effective)
	assert.Empty(t, failResp.Permissions.Capped, "unknown App permissions must not produce false app_grant caps")
	assert.Empty(t, failResp.Permissions.CapReasons)
}

func TestProjectGitHub_CreatorProofColdAndUnverified(t *testing.T) {
	fakeAPI := newProjectGitHubFakeAPI(t, "creator-app", map[string]string{
		"contents":      "write",
		"pull_requests": "write",
		"issues":        "write",
		"metadata":      "read",
	})
	srv, st, admin := setupProjectGitHubTestHub(t, fakeAPI)
	ctx := context.Background()

	require.NoError(t, st.CreateGitHubInstallation(ctx, &store.GitHubInstallation{
		InstallationID: 8201,
		AccountLogin:   "acme",
		AccountType:    "Organization",
		AppID:          1,
		Status:         store.GitHubInstallationStatusActive,
	}))

	creator := &store.User{
		ID:          tid("pg-cold-creator"),
		Email:       "pg-cold-creator@example.com",
		DisplayName: "Cold Creator",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
	}
	require.NoError(t, st.CreateUser(ctx, creator))
	require.NoError(t, st.CreateSecret(ctx, &store.Secret{
		ID:             tid("pg-cold-creator-tok"),
		Key:            "GITHUB_TOKEN",
		EncryptedValue: "ghp_cold_push",
		SecretType:     store.SecretTypeEnvironment,
		Target:         "GITHUB_TOKEN",
		Scope:          store.ScopeUser,
		ScopeID:        creator.ID,
	}))
	srv.SetSecretBackend(secret.NewLocalBackend(st, "test-hub-id", "test-secret"))
	fakeAPI.grant("ghp_cold_push", "acme/cold-creator-repo", githubapp.RepoAccess{Pull: true, Push: true})

	instID := int64(8201)
	proj := &store.Project{
		ID:                   tid("pg-cold-creator-proj"),
		Name:                 "pg-cold-creator-proj",
		Slug:                 tid("pg-cold-creator-proj"),
		GitRemote:            fakeAPI.srv.URL + "/acme/cold-creator-repo",
		CreatedBy:            creator.ID,
		GitHubInstallationID: &instID,
		Created:              time.Now(),
		Updated:              time.Now(),
	}
	require.NoError(t, st.CreateProject(ctx, proj))

	// Advance timeNow past the 10-minute access-cache TTL after an initial mint to exercise the cold path.
	now := time.Now().UTC()
	origTimeNow := timeNow
	timeNow = func() time.Time { return now }
	t.Cleanup(func() { timeNow = origTimeNow })

	_, _, err := srv.mintGitHubAppToken(ctx, proj)
	require.NoError(t, err)
	now = now.Add(11 * time.Minute)

	_, repoBefore := fakeAPI.callCounts()
	rec := doRequestAsUser(t, srv, admin, http.MethodGet, "/api/v1/projects/"+proj.ID+"/github", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var resp ProjectGitHubResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.True(t, resp.Association.Authorized)
	assert.True(t, resp.Association.Verified)
	require.NotNil(t, resp.Association.Basis)
	assert.Equal(t, githubAssociationBasisCreatorPush, *resp.Association.Basis)
	assert.Equal(t, map[string]string{
		"contents":      "write",
		"pull_requests": "write",
		"issues":        "write",
		"metadata":      "read",
	}, resp.Permissions.Effective)
	_, repoAfterFirst := fakeAPI.callCounts()
	assert.Equal(t, repoBefore+1, repoAfterFirst, "expired access cache should run bounded creator check once")

	// Immediate second GET reuses the access cache (0 additional /repos calls).
	rec2 := doRequestAsUser(t, srv, admin, http.MethodGet, "/api/v1/projects/"+proj.ID+"/github", nil)
	require.Equal(t, http.StatusOK, rec2.Code)
	_, repoAfterSecond := fakeAPI.callCounts()
	assert.Equal(t, repoAfterFirst, repoAfterSecond, "warm access cache must not call GitHub /repos again")

	// When the GitHub check fails (500), return explicit unverified state (not unauthorized) with fixed safe text.
	now = now.Add(11 * time.Minute)
	fakeAPI.mu.Lock()
	fakeAPI.repoStatus = http.StatusInternalServerError
	fakeAPI.mu.Unlock()

	recUnverified := doRequestAsUser(t, srv, admin, http.MethodGet, "/api/v1/projects/"+proj.ID+"/github", nil)
	require.Equal(t, http.StatusOK, recUnverified.Code, recUnverified.Body.String())
	var unvResp ProjectGitHubResponse
	require.NoError(t, json.Unmarshal(recUnverified.Body.Bytes(), &unvResp))
	assert.False(t, unvResp.Association.Authorized)
	assert.False(t, unvResp.Association.Verified)
	assert.Equal(t, githubAppErrAssociationUnverified, unvResp.Association.ErrorCode)
	assert.Equal(t, githubAppStatusMessage(githubAppErrAssociationCheckFailed), unvResp.Association.Reason)

	// Cached report entry with association_check_failed + internal error text must be sanitized to fixed text.
	srv.githubAssociationReportCache.mu.Lock()
	srv.githubAssociationReportCache.valid = true
	srv.githubAssociationReportCache.generatedAt = now
	srv.githubAssociationReportCache.entries = map[string]githubAssociationReportEntry{
		proj.ID: {
			ProjectID:      proj.ID,
			InstallationID: instID,
			Authorized:     false,
			ErrorCode:      githubAppErrAssociationCheckFailed,
			Reason:         "internal sqlite secret lookup boom: sensitive detail",
		},
	}
	srv.githubAssociationReportCache.dirty = nil
	srv.githubAssociationReportCache.mu.Unlock()

	recSanitized := doRequestAsUser(t, srv, admin, http.MethodGet, "/api/v1/projects/"+proj.ID+"/github", nil)
	require.Equal(t, http.StatusOK, recSanitized.Code, recSanitized.Body.String())
	var sanResp ProjectGitHubResponse
	require.NoError(t, json.Unmarshal(recSanitized.Body.Bytes(), &sanResp))
	assert.False(t, sanResp.Association.Verified)
	assert.Equal(t, githubAppErrAssociationUnverified, sanResp.Association.ErrorCode)
	assert.NotContains(t, sanResp.Association.Reason, "sensitive detail")
	assert.Equal(t, githubAppStatusMessage(githubAppErrAssociationCheckFailed), sanResp.Association.Reason)

	// Missing creator token yields explicit unverified state (not plain unauthorized),
	// both when the association report cache is cold AND after the report cache is warmed.
	noTokProj := &store.Project{
		ID:                   tid("pg-no-creator-tok"),
		Name:                 "pg-no-creator-tok",
		Slug:                 tid("pg-no-creator-tok"),
		GitRemote:            fakeAPI.srv.URL + "/acme/no-tok-repo",
		CreatedBy:            admin.ID, // admin has no stored GITHUB_TOKEN
		GitHubInstallationID: &instID,
		Created:              time.Now(),
		Updated:              time.Now(),
	}
	require.NoError(t, st.CreateProject(ctx, noTokProj))
	recNoTok := doRequestAsUser(t, srv, admin, http.MethodGet, "/api/v1/projects/"+noTokProj.ID+"/github", nil)
	require.Equal(t, http.StatusOK, recNoTok.Code, recNoTok.Body.String())
	var noTokResp ProjectGitHubResponse
	require.NoError(t, json.Unmarshal(recNoTok.Body.Bytes(), &noTokResp))
	assert.False(t, noTokResp.Association.Authorized)
	assert.False(t, noTokResp.Association.Verified)
	assert.Equal(t, githubAppErrAssociationUnverified, noTokResp.Association.ErrorCode)

	// Warm the association report cache via githubAssociationReport(ctx, true) and
	// verify GET /github still returns verified=false, association_unverified.
	fakeAPI.mu.Lock()
	fakeAPI.repoStatus = 0
	fakeAPI.mu.Unlock()
	_, _, err = srv.githubAssociationReport(ctx, true)
	require.NoError(t, err)
	_, freshNoTok := srv.githubAssociationReportCache.lookupFreshProject(noTokProj.ID, instID, now)
	require.True(t, freshNoTok, "expected fresh report cache entry for noTokProj")

	recNoTokWarm := doRequestAsUser(t, srv, admin, http.MethodGet, "/api/v1/projects/"+noTokProj.ID+"/github", nil)
	require.Equal(t, http.StatusOK, recNoTokWarm.Code, recNoTokWarm.Body.String())
	var noTokWarmResp ProjectGitHubResponse
	require.NoError(t, json.Unmarshal(recNoTokWarm.Body.Bytes(), &noTokWarmResp))
	assert.False(t, noTokWarmResp.Association.Authorized)
	assert.False(t, noTokWarmResp.Association.Verified)
	assert.Equal(t, githubAppErrAssociationUnverified, noTokWarmResp.Association.ErrorCode)
	assert.Equal(t, noTokResp.Association.Reason, noTokWarmResp.Association.Reason)

	// Definitively denied creator: cold-cache GET and report-warm GET must match
	// and preserve the specific denial reason.
	deniedProj := &store.Project{
		ID:                   tid("pg-denied-creator-proj"),
		Name:                 "pg-denied-creator-proj",
		Slug:                 tid("pg-denied-creator-proj"),
		GitRemote:            fakeAPI.srv.URL + "/acme/denied-repo",
		CreatedBy:            creator.ID, // has ghp_cold_push, which is NOT granted on acme/denied-repo
		GitHubInstallationID: &instID,
		Created:              time.Now(),
		Updated:              time.Now(),
	}
	require.NoError(t, st.CreateProject(ctx, deniedProj))

	recDeniedCold := doRequestAsUser(t, srv, admin, http.MethodGet, "/api/v1/projects/"+deniedProj.ID+"/github", nil)
	require.Equal(t, http.StatusOK, recDeniedCold.Code, recDeniedCold.Body.String())
	var deniedColdResp ProjectGitHubResponse
	require.NoError(t, json.Unmarshal(recDeniedCold.Body.Bytes(), &deniedColdResp))
	assert.False(t, deniedColdResp.Association.Authorized)
	assert.True(t, deniedColdResp.Association.Verified)
	assert.Equal(t, githubAppErrAssociationUnauthorized, deniedColdResp.Association.ErrorCode)
	assert.Contains(t, deniedColdResp.Association.Reason, "acme/denied-repo")

	// Advance fake clock past the report rebuild cooldown and force-rebuild the
	// report cache so deniedProj has a fresh non-authorized entry.
	now = now.Add(time.Minute)
	_, _, err = srv.githubAssociationReport(ctx, true)
	require.NoError(t, err)
	_, freshDenied := srv.githubAssociationReportCache.lookupFreshProject(deniedProj.ID, instID, now)
	require.True(t, freshDenied, "expected fresh report cache entry for deniedProj")

	recDeniedWarm := doRequestAsUser(t, srv, admin, http.MethodGet, "/api/v1/projects/"+deniedProj.ID+"/github", nil)
	require.Equal(t, http.StatusOK, recDeniedWarm.Code, recDeniedWarm.Body.String())
	var deniedWarmResp ProjectGitHubResponse
	require.NoError(t, json.Unmarshal(recDeniedWarm.Body.Bytes(), &deniedWarmResp))
	assert.Equal(t, deniedColdResp.Association.Authorized, deniedWarmResp.Association.Authorized)
	assert.Equal(t, deniedColdResp.Association.Verified, deniedWarmResp.Association.Verified)
	assert.Equal(t, deniedColdResp.Association.ErrorCode, deniedWarmResp.Association.ErrorCode)
	assert.Equal(t, deniedColdResp.Association.Reason, deniedWarmResp.Association.Reason)
}

func TestProjectGitHub_EffectivePermissionsMatchMint(t *testing.T) {
	t.Run("default mode on full App grant", func(t *testing.T) {
		fakeAPI := newProjectGitHubFakeAPI(t, "full-app", map[string]string{
			"contents":      "write",
			"pull_requests": "write",
			"issues":        "write",
			"metadata":      "read",
		})
		srv, st, admin := setupProjectGitHubTestHub(t, fakeAPI)
		ctx := context.Background()

		require.NoError(t, st.CreateGitHubInstallation(ctx, &store.GitHubInstallation{
			InstallationID: 8001,
			AccountLogin:   "acme",
			AccountType:    "Organization",
			AppID:          1,
			Status:         store.GitHubInstallationStatusActive,
		}))
		proj := &store.Project{
			ID:        tid("pg-eff-full"),
			Name:      "pg-eff-full",
			Slug:      tid("pg-eff-full"),
			GitRemote: fakeAPI.srv.URL + "/acme/full-repo",
			CreatedBy: admin.ID,
			Created:   time.Now(),
			Updated:   time.Now(),
		}
		require.NoError(t, st.CreateProject(ctx, proj))
		bindRec := doRequestAsUser(t, srv, admin, http.MethodPut, "/api/v1/projects/"+proj.ID+"/github-installation", map[string]int64{"installation_id": 8001})
		require.Equal(t, http.StatusOK, bindRec.Code, bindRec.Body.String())

		reloaded, err := st.GetProject(ctx, proj.ID)
		require.NoError(t, err)
		_, _, err = srv.mintGitHubAppToken(ctx, reloaded)
		require.NoError(t, err)
		mintedPerms := fakeAPI.lastMintPerms()
		require.NotEmpty(t, mintedPerms)

		rec := doRequestAsUser(t, srv, admin, http.MethodGet, "/api/v1/projects/"+proj.ID+"/github", nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var resp ProjectGitHubResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Equal(t, "default", resp.Permissions.Mode)
		assert.Equal(t, mintedPerms, resp.Permissions.Effective)
		assert.Empty(t, resp.Permissions.Capped)
		assert.Empty(t, resp.Permissions.CapReasons)
	})

	t.Run("default mode on git-only App grant", func(t *testing.T) {
		fakeAPI := newProjectGitHubFakeAPI(t, "git-only-app", map[string]string{
			"contents": "write",
		})
		srv, st, admin := setupProjectGitHubTestHub(t, fakeAPI)
		ctx := context.Background()

		require.NoError(t, st.CreateGitHubInstallation(ctx, &store.GitHubInstallation{
			InstallationID: 8002,
			AccountLogin:   "acme",
			AccountType:    "Organization",
			AppID:          1,
			Status:         store.GitHubInstallationStatusActive,
		}))
		proj := &store.Project{
			ID:        tid("pg-eff-gitonly"),
			Name:      "pg-eff-gitonly",
			Slug:      tid("pg-eff-gitonly"),
			GitRemote: fakeAPI.srv.URL + "/acme/gitonly-repo",
			CreatedBy: admin.ID,
			Created:   time.Now(),
			Updated:   time.Now(),
		}
		require.NoError(t, st.CreateProject(ctx, proj))
		bindRec := doRequestAsUser(t, srv, admin, http.MethodPut, "/api/v1/projects/"+proj.ID+"/github-installation", map[string]int64{"installation_id": 8002})
		require.Equal(t, http.StatusOK, bindRec.Code, bindRec.Body.String())

		reloaded, err := st.GetProject(ctx, proj.ID)
		require.NoError(t, err)
		_, _, err = srv.mintGitHubAppToken(ctx, reloaded)
		require.NoError(t, err)
		mintedPerms := fakeAPI.lastMintPerms()
		require.Equal(t, map[string]string{"contents": "write"}, mintedPerms)

		rec := doRequestAsUser(t, srv, admin, http.MethodGet, "/api/v1/projects/"+proj.ID+"/github", nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var resp ProjectGitHubResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Equal(t, "default", resp.Permissions.Mode)
		assert.Equal(t, mintedPerms, resp.Permissions.Effective)
		assert.Equal(t, []string{"pull_requests", "issues", "metadata"}, resp.Permissions.Capped)
		assert.Equal(t, map[string]string{
			"pull_requests": "app_grant",
			"issues":        "app_grant",
			"metadata":      "app_grant",
		}, resp.Permissions.CapReasons)
	})

	t.Run("custom contents write on creator-pull association", func(t *testing.T) {
		fakeAPI := newProjectGitHubFakeAPI(t, "full-app", map[string]string{
			"contents":      "write",
			"pull_requests": "write",
			"issues":        "write",
			"metadata":      "read",
		})
		srv, st, admin := setupProjectGitHubTestHub(t, fakeAPI)
		ctx := context.Background()

		require.NoError(t, st.CreateGitHubInstallation(ctx, &store.GitHubInstallation{
			InstallationID: 8003,
			AccountLogin:   "acme",
			AccountType:    "Organization",
			AppID:          1,
			Status:         store.GitHubInstallationStatusActive,
		}))

		creator := &store.User{
			ID:          tid("pg-pull-creator"),
			Email:       "pg-pull-creator@example.com",
			DisplayName: "Pull Creator",
			Role:        store.UserRoleMember,
			Status:      store.UserStatusActive,
		}
		require.NoError(t, st.CreateUser(ctx, creator))
		require.NoError(t, st.CreateSecret(ctx, &store.Secret{
			ID:             tid("pg-pull-creator-tok"),
			Key:            "GITHUB_TOKEN",
			EncryptedValue: "ghp_pull_only",
			SecretType:     store.SecretTypeEnvironment,
			Target:         "GITHUB_TOKEN",
			Scope:          store.ScopeUser,
			ScopeID:        creator.ID,
		}))
		srv.SetSecretBackend(secret.NewLocalBackend(st, "test-hub-id", "test-secret"))
		fakeAPI.grant("ghp_pull_only", "acme/pull-repo", githubapp.RepoAccess{Pull: true, Push: false})

		instID := int64(8003)
		proj := &store.Project{
			ID:                   tid("pg-eff-pull"),
			Name:                 "pg-eff-pull",
			Slug:                 tid("pg-eff-pull"),
			GitRemote:            fakeAPI.srv.URL + "/acme/pull-repo",
			CreatedBy:            creator.ID,
			GitHubInstallationID: &instID,
			GitHubPermissions:    &store.GitHubTokenPermissions{Contents: "write"},
			Created:              time.Now(),
			Updated:              time.Now(),
		}
		require.NoError(t, st.CreateProject(ctx, proj))

		// Minting populates the access cache and exercises mintGitHubAppTokenInternal.
		_, _, err := srv.mintGitHubAppToken(ctx, proj)
		require.NoError(t, err)
		mintedPerms := fakeAPI.lastMintPerms()
		require.Equal(t, map[string]string{"contents": "read"}, mintedPerms)

		rec := doRequestAsUser(t, srv, admin, http.MethodGet, "/api/v1/projects/"+proj.ID+"/github", nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var resp ProjectGitHubResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		require.NotNil(t, resp.Association.Basis)
		assert.Equal(t, githubAssociationBasisCreatorPull, *resp.Association.Basis)
		assert.False(t, resp.Association.WriteAllowed)
		assert.Equal(t, "custom", resp.Permissions.Mode)
		assert.Equal(t, mintedPerms, resp.Permissions.Effective)
		assert.Equal(t, []string{"contents"}, resp.Permissions.Capped)
		assert.Equal(t, map[string]string{"contents": "association_read_only"}, resp.Permissions.CapReasons)
	})
}

func TestProjectGitHub_CreatorCheckBoundedConcurrencyAndNegativeCache(t *testing.T) {
	fakeAPI := newProjectGitHubFakeAPI(t, "bounded-app", map[string]string{
		"contents":      "write",
		"pull_requests": "write",
		"issues":        "write",
		"metadata":      "read",
	})
	srv, st, admin := setupProjectGitHubTestHub(t, fakeAPI)
	ctx := context.Background()

	require.NoError(t, st.CreateGitHubInstallation(ctx, &store.GitHubInstallation{
		InstallationID: 8301,
		AccountLogin:   "acme",
		AccountType:    "Organization",
		AppID:          1,
		Status:         store.GitHubInstallationStatusActive,
	}))

	creator := &store.User{
		ID:          tid("pg-bounded-creator"),
		Email:       "pg-bounded-creator@example.com",
		DisplayName: "Bounded Creator",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
	}
	require.NoError(t, st.CreateUser(ctx, creator))
	require.NoError(t, st.CreateSecret(ctx, &store.Secret{
		ID:             tid("pg-bounded-creator-tok"),
		Key:            "GITHUB_TOKEN",
		EncryptedValue: "ghp_bounded_push",
		SecretType:     store.SecretTypeEnvironment,
		Target:         "GITHUB_TOKEN",
		Scope:          store.ScopeUser,
		ScopeID:        creator.ID,
	}))
	srv.SetSecretBackend(secret.NewLocalBackend(st, "test-hub-id", "test-secret"))

	instID := int64(8301)
	proj := &store.Project{
		ID:                   tid("pg-bounded-proj"),
		Name:                 "pg-bounded-proj",
		Slug:                 tid("pg-bounded-proj"),
		GitRemote:            fakeAPI.srv.URL + "/acme/bounded-repo",
		CreatedBy:            creator.ID,
		GitHubInstallationID: &instID,
		Created:              time.Now(),
		Updated:              time.Now(),
	}
	require.NoError(t, st.CreateProject(ctx, proj))

	// Use a mutex-protected fake clock so concurrent singleflight goroutines
	// are race-free under -race.
	var clockMu sync.Mutex
	now := time.Now().UTC()
	origTimeNow := timeNow
	timeNow = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	t.Cleanup(func() { timeNow = origTimeNow })
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	token, _, _, err := srv.userTokenService.GenerateTokenPair(
		admin.ID, admin.Email, admin.DisplayName, admin.Role, ClientTypeWeb,
	)
	require.NoError(t, err)

	var calls atomic.Int32
	origCheck := srv.githubRepoAccessCheck
	t.Cleanup(func() { srv.githubRepoAccessCheck = origCheck })

	// 1. N concurrent cold GETs collapse into a single creator-token check.
	started := make(chan struct{})
	release := make(chan struct{})
	var startOnce sync.Once
	srv.githubRepoAccessCheck = func(_ context.Context, _, _, _, _ string) (githubapp.RepoAccess, error) {
		calls.Add(1)
		startOnce.Do(func() { close(started) })
		<-release
		return githubapp.RepoAccess{Pull: true, Push: true}, nil
	}

	const concurrency = 10
	type getResult struct {
		code int
		resp ProjectGitHubResponse
		err  error
	}
	results := make([]getResult, concurrency)
	var wg sync.WaitGroup
	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodGet, "/api/v1/projects/"+proj.ID+"/github", nil)
			req.Header.Set("Authorization", "Bearer "+token)
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)
			var r ProjectGitHubResponse
			uerr := json.Unmarshal(rec.Body.Bytes(), &r)
			results[idx] = getResult{code: rec.Code, resp: r, err: uerr}
		}(i)
	}
	<-started
	time.Sleep(25 * time.Millisecond)
	close(release)
	wg.Wait()

	assert.Equal(t, int32(1), calls.Load(), "concurrent cold GETs must collapse into 1 creator-token call")
	for i, res := range results {
		require.NoError(t, res.err, "request %d decode", i)
		require.Equal(t, http.StatusOK, res.code, "request %d status", i)
		assert.True(t, res.resp.Association.Authorized, "request %d authorized", i)
		assert.True(t, res.resp.Association.Verified, "request %d verified", i)
	}

	// 2. N sequential GETs after an inconclusive error make only 1 creator-token
	// call within the negative-cache TTL, while minting still makes its own live call.
	advance(11 * time.Minute)
	srv.githubRepoAccessCheck = func(_ context.Context, _, _, _, _ string) (githubapp.RepoAccess, error) {
		calls.Add(1)
		return githubapp.RepoAccess{}, errors.New("transient github 503")
	}

	for i := 0; i < 5; i++ {
		rec := doRequestAsUser(t, srv, admin, http.MethodGet, "/api/v1/projects/"+proj.ID+"/github", nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var resp ProjectGitHubResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.False(t, resp.Association.Authorized, "sequential GET %d authorized", i)
		assert.False(t, resp.Association.Verified, "sequential GET %d verified", i)
		assert.Equal(t, githubAppErrAssociationUnverified, resp.Association.ErrorCode)
	}
	assert.Equal(t, int32(2), calls.Load(), "5 sequential GETs after inconclusive error must share 1 call within TTL")

	// Mint path is unchanged: bypasses the read-model negative cache and calls live.
	_, _, mintErr := srv.mintGitHubAppToken(ctx, proj)
	require.Error(t, mintErr)
	assert.Equal(t, int32(3), calls.Load(), "mint must still make its own live creator-token check")

	// After the negative-cache TTL expires, GET retries and recovers.
	advance(githubReadModelInconclusiveTTL + time.Second)
	srv.githubRepoAccessCheck = func(_ context.Context, _, _, _, _ string) (githubapp.RepoAccess, error) {
		calls.Add(1)
		return githubapp.RepoAccess{Pull: true, Push: true}, nil
	}
	recRecovered := doRequestAsUser(t, srv, admin, http.MethodGet, "/api/v1/projects/"+proj.ID+"/github", nil)
	require.Equal(t, http.StatusOK, recRecovered.Code, recRecovered.Body.String())
	var recovResp ProjectGitHubResponse
	require.NoError(t, json.Unmarshal(recRecovered.Body.Bytes(), &recovResp))
	assert.True(t, recovResp.Association.Authorized)
	assert.True(t, recovResp.Association.Verified)
	assert.Equal(t, int32(4), calls.Load(), "GET after negative-cache TTL expiry should retry once")

	// 3. Cancelling the caller's request context returns immediately with the
	// unverified state while the shared detached creator-access check continues
	// and populates the access cache (and serves any other concurrent waiter).
	advance(11 * time.Minute)
	detachStarted := make(chan struct{})
	detachRelease := make(chan struct{})
	detachReturned := make(chan struct{})
	var detachOnce sync.Once
	var checkCtxErr atomic.Value
	srv.githubRepoAccessCheck = func(checkCtx context.Context, _, _, _, _ string) (githubapp.RepoAccess, error) {
		defer close(detachReturned)
		calls.Add(1)
		detachOnce.Do(func() { close(detachStarted) })
		<-detachRelease
		if err := checkCtx.Err(); err != nil {
			checkCtxErr.Store(err)
		}
		return githubapp.RepoAccess{Pull: true, Push: true}, nil
	}

	reqCtx, cancelReq := context.WithCancel(context.Background())
	reqDone := make(chan struct{})
	var cancelledCode int
	var cancelledResp ProjectGitHubResponse
	var cancelledDecodeErr error
	go func() {
		defer close(reqDone)
		req := httptest.NewRequest(http.MethodGet, "/api/v1/projects/"+proj.ID+"/github", nil).WithContext(reqCtx)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		cancelledCode = rec.Code
		cancelledDecodeErr = json.Unmarshal(rec.Body.Bytes(), &cancelledResp)
	}()

	<-detachStarted

	// Launch a second uncancelled caller that joins the same singleflight check.
	waiterDone := make(chan struct{})
	var waiterCode int
	var waiterResp ProjectGitHubResponse
	var waiterDecodeErr error
	go func() {
		defer close(waiterDone)
		req := httptest.NewRequest(http.MethodGet, "/api/v1/projects/"+proj.ID+"/github", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		waiterCode = rec.Code
		waiterDecodeErr = json.Unmarshal(rec.Body.Bytes(), &waiterResp)
	}()
	time.Sleep(15 * time.Millisecond)

	// Cancel the first request: it must return promptly while detachRelease is still blocked.
	cancelReq()
	select {
	case <-reqDone:
	case <-time.After(2 * time.Second):
		close(detachRelease)
		t.Fatal("cancelled request did not return early while detached check was blocked")
	}
	require.NoError(t, cancelledDecodeErr)
	require.Equal(t, http.StatusOK, cancelledCode)
	assert.False(t, cancelledResp.Association.Authorized)
	assert.False(t, cancelledResp.Association.Verified)
	assert.Equal(t, githubAppErrAssociationUnverified, cancelledResp.Association.ErrorCode)
	assert.Equal(t, githubAppStatusMessage(githubAppErrAssociationCheckFailed), cancelledResp.Association.Reason)

	// Unblock the shared detached check: it completes without context cancellation
	// and delivers the authorized result to the uncancelled waiter.
	close(detachRelease)
	<-detachReturned
	<-waiterDone

	require.NoError(t, waiterDecodeErr)
	require.Equal(t, http.StatusOK, waiterCode)
	assert.True(t, waiterResp.Association.Authorized)
	assert.True(t, waiterResp.Association.Verified)
	assert.Nil(t, checkCtxErr.Load(), "cancelling caller request context must not cancel the creator-access check")
	assert.Equal(t, int32(5), calls.Load())

	// Subsequent GET hits the warm access cache populated by the detached check.
	recWarm := doRequestAsUser(t, srv, admin, http.MethodGet, "/api/v1/projects/"+proj.ID+"/github", nil)
	require.Equal(t, http.StatusOK, recWarm.Code, recWarm.Body.String())
	var warmResp ProjectGitHubResponse
	require.NoError(t, json.Unmarshal(recWarm.Body.Bytes(), &warmResp))
	assert.True(t, warmResp.Association.Authorized)
	assert.True(t, warmResp.Association.Verified)
	assert.Equal(t, int32(5), calls.Load(), "warm cache after detached check must require 0 additional calls")
}

func setProjectGitHubExperiments(t *testing.T, srv *Server, triggersOn, githubTriggersOn bool) {
	t.Helper()
	var active []experiments.Experiment
	for _, e := range experiments.Default().All() {
		switch e.Name {
		case experiments.Triggers:
			e.Default = triggersOn
		case experiments.GitHubTriggers:
			e.Default = githubTriggersOn
		}
		active = append(active, e)
	}
	reg, err := experiments.NewRegistry(active, experiments.Default().Retired())
	require.NoError(t, err)
	srv.mu.Lock()
	srv.experiments = reg
	srv.mu.Unlock()
}

func TestProjectGitHub_TriggersReadiness(t *testing.T) {
	allRequiredEvents := []string{
		"issue_comment",
		"issues",
		"pull_request",
		"pull_request_review",
		"pull_request_review_comment",
	}
	allRequiredPerms := map[string]string{
		"contents":      "write",
		"issues":        "write",
		"metadata":      "read",
		"pull_requests": "write",
	}

	fakeAPI := newProjectGitHubFakeAPI(t, "test-scion-bot", allRequiredPerms)
	fakeAPI.mu.Lock()
	fakeAPI.appEvents = append([]string(nil), allRequiredEvents...)
	fakeAPI.mu.Unlock()

	srv, st, admin := setupProjectGitHubTestHub(t, fakeAPI)
	ctx := context.Background()

	// Create a non-admin project viewer with project read only.
	viewer := &store.User{
		ID:          tid("pg-tr-viewer"),
		Email:       "pg-tr-viewer@example.com",
		DisplayName: "Triggers Readiness Viewer",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
	}
	require.NoError(t, st.CreateUser(ctx, viewer))

	proj := &store.Project{
		ID:        tid("pg-tr-proj"),
		Name:      "pg-tr-proj",
		Slug:      tid("pg-tr-proj"),
		GitRemote: fakeAPI.srv.URL + "/acme/readiness-repo",
		OwnerID:   admin.ID,
		CreatedBy: admin.ID,
		Created:   time.Now(),
		Updated:   time.Now(),
	}
	require.NoError(t, st.CreateProject(ctx, proj))

	viewerRole, err := st.GetRoleDefinitionByName(ctx, store.ProjectRoleViewer, store.RoleScopeProject)
	require.NoError(t, err)
	require.NotNil(t, viewerRole)
	_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: viewerRole.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      viewer.ID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          proj.ID,
		CreatedBy:        admin.ID,
		CreatedAt:        time.Now(),
	})
	require.NoError(t, err)

	// Helper to assert no hub-config leakage in raw triggers_readiness JSON.
	assertNoHubConfigLeak := func(t *testing.T, raw map[string]any) {
		t.Helper()
		forbidden := []string{
			"webhooks_enabled",
			"has_webhook_secret",
			"webhook_secret",
			"private_key",
			"private_key_source",
			"api_base_url",
			"app_id",
			"installation_url",
		}
		for _, k := range forbidden {
			_, present := raw[k]
			assert.False(t, present, "triggers_readiness must not expose hub config field %q", k)
		}
	}

	// Helper to compare project triggers_readiness against GET /api/v1/github-app .triggers.
	assertMatchesAdminTriggers := func(t *testing.T, caller *store.User) (ProjectGitHubResponse, map[string]any) {
		t.Helper()
		adminRec := doRequestAsUser(t, srv, admin, http.MethodGet, "/api/v1/github-app", nil)
		require.Equal(t, http.StatusOK, adminRec.Code, adminRec.Body.String())
		var adminResp GitHubAppConfigResponse
		require.NoError(t, json.Unmarshal(adminRec.Body.Bytes(), &adminResp))
		require.NotNil(t, adminResp.Triggers, "expected GET /api/v1/github-app .triggers when enabled")

		projRec := doRequestAsUser(t, srv, caller, http.MethodGet, "/api/v1/projects/"+proj.ID+"/github", nil)
		require.Equal(t, http.StatusOK, projRec.Code, projRec.Body.String())

		var rawBody map[string]any
		require.NoError(t, json.Unmarshal(projRec.Body.Bytes(), &rawBody))
		rawTR, ok := rawBody["triggers_readiness"].(map[string]any)
		require.True(t, ok, "expected triggers_readiness object in JSON: %s", projRec.Body.String())
		assertNoHubConfigLeak(t, rawTR)

		var projResp ProjectGitHubResponse
		require.NoError(t, json.Unmarshal(projRec.Body.Bytes(), &projResp))
		require.NotNil(t, projResp.TriggersReadiness)

		assert.Equal(t, adminResp.Triggers.Ready, projResp.TriggersReadiness.Ready)
		assert.Equal(t, adminResp.Triggers.MissingEvents, projResp.TriggersReadiness.MissingEvents)
		assert.Equal(t, adminResp.Triggers.MissingPermissions, projResp.TriggersReadiness.MissingPermissions)
		assert.Equal(t, adminResp.Triggers.AppSlug, projResp.TriggersReadiness.AppSlug)
		assert.Equal(t, adminResp.Triggers.Error, projResp.TriggersReadiness.Error)
		if adminResp.Triggers.CheckedAt == nil {
			assert.Nil(t, projResp.TriggersReadiness.CheckedAt)
		} else {
			require.NotNil(t, projResp.TriggersReadiness.CheckedAt)
			assert.True(t, adminResp.Triggers.CheckedAt.Equal(*projResp.TriggersReadiness.CheckedAt))
		}
		return projResp, rawTR
	}

	// 1. Experiment off (default, and partial flag combinations): triggers_readiness omitted.
	for _, tc := range []struct {
		name             string
		triggersOn       bool
		githubTriggersOn bool
	}{
		{"both_off", false, false},
		{"only_triggers_on", true, false},
		{"only_github_triggers_on", false, true},
	} {
		t.Run("absent_when_"+tc.name, func(t *testing.T) {
			setProjectGitHubExperiments(t, srv, tc.triggersOn, tc.githubTriggersOn)
			for _, u := range []*store.User{admin, viewer} {
				rec := doRequestAsUser(t, srv, u, http.MethodGet, "/api/v1/projects/"+proj.ID+"/github", nil)
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
				var raw map[string]any
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &raw))
				_, hasKey := raw["triggers_readiness"]
				assert.False(t, hasKey, "triggers_readiness must be absent when %s (user=%s)", tc.name, u.ID)
			}
		})
	}

	// Enable hub.triggers + hub.github_triggers for remaining subtests.
	setProjectGitHubExperiments(t, srv, true, true)

	// 2. Ready state: webhooks enabled + secret + all required events & permissions.
	t.Run("ready_matches_admin_and_zero_extra_github_calls", func(t *testing.T) {
		srv.mu.Lock()
		srv.config.GitHubAppConfig.WebhooksEnabled = true
		srv.config.GitHubAppConfig.WebhookSecret = "whsec_test_secret_value"
		srv.mu.Unlock()

		appBefore, _ := fakeAPI.callCounts()
		projResp, _ := assertMatchesAdminTriggers(t, viewer)
		appAfter, _ := fakeAPI.callCounts()

		assert.True(t, projResp.TriggersReadiness.Ready)
		assert.Empty(t, projResp.TriggersReadiness.MissingEvents)
		assert.Empty(t, projResp.TriggersReadiness.MissingPermissions)
		assert.Empty(t, projResp.TriggersReadiness.Error)
		assert.Equal(t, appBefore, appAfter, "warm identity cache must require 0 additional GET /app calls")
	})

	// 3. Hub webhooks disabled: ready=false, empty missing lists, no hub-config leakage.
	t.Run("not_ready_when_webhooks_disabled_without_leaking_config", func(t *testing.T) {
		srv.mu.Lock()
		srv.config.GitHubAppConfig.WebhooksEnabled = false
		srv.config.GitHubAppConfig.WebhookSecret = ""
		srv.mu.Unlock()

		projResp, _ := assertMatchesAdminTriggers(t, viewer)
		assert.False(t, projResp.TriggersReadiness.Ready)
		assert.Empty(t, projResp.TriggersReadiness.MissingEvents)
		assert.Empty(t, projResp.TriggersReadiness.MissingPermissions)
		assert.Empty(t, projResp.TriggersReadiness.Error)
	})

	// 4. Missing events and permissions: matches GET /api/v1/github-app .triggers verbatim.
	t.Run("missing_events_and_permissions_match_admin", func(t *testing.T) {
		srv.mu.Lock()
		srv.config.GitHubAppConfig.WebhooksEnabled = true
		srv.config.GitHubAppConfig.WebhookSecret = "whsec_test_secret_value"
		srv.mu.Unlock()

		fakeAPI.mu.Lock()
		fakeAPI.appEvents = []string{"issues"}
		fakeAPI.appPermissions = map[string]string{
			"contents": "read",
			"metadata": "read",
		}
		fakeAPI.mu.Unlock()
		srv.githubAppIdentity.reset()
		_, ok := srv.GitHubAppIdentity(ctx)
		require.True(t, ok)

		projResp, _ := assertMatchesAdminTriggers(t, viewer)
		assert.False(t, projResp.TriggersReadiness.Ready)
		assert.Equal(t, []string{
			"issue_comment",
			"pull_request",
			"pull_request_review",
			"pull_request_review_comment",
		}, projResp.TriggersReadiness.MissingEvents)
		assert.Equal(t, []string{
			"contents:write",
			"issues:write",
			"pull_requests:write",
		}, projResp.TriggersReadiness.MissingPermissions)
		assert.Empty(t, projResp.TriggersReadiness.Error)
	})

	// 5. Identity fetch error: ready=false with sanitized error matching GET /api/v1/github-app .triggers.
	t.Run("identity_error_matches_admin", func(t *testing.T) {
		fakeAPI.mu.Lock()
		fakeAPI.appStatus = http.StatusInternalServerError
		fakeAPI.mu.Unlock()
		srv.githubAppIdentity.reset()

		projResp, _ := assertMatchesAdminTriggers(t, viewer)
		assert.False(t, projResp.TriggersReadiness.Ready)
		assert.NotEmpty(t, projResp.TriggersReadiness.Error)
	})
}

func TestProjectGitHub_CreatorCheckCancelledRequestReturnsEarly(t *testing.T) {
	fakeAPI := newProjectGitHubFakeAPI(t, "early-app", map[string]string{
		"contents": "write",
		"metadata": "read",
	})
	srv, st, admin := setupProjectGitHubTestHub(t, fakeAPI)
	ctx := context.Background()

	require.NoError(t, st.CreateGitHubInstallation(ctx, &store.GitHubInstallation{
		InstallationID: 8302,
		AccountLogin:   "acme",
		AccountType:    "Organization",
		AppID:          1,
		Status:         store.GitHubInstallationStatusActive,
	}))
	creator := &store.User{
		ID:          tid("pg-early-creator"),
		Email:       "pg-early-creator@example.com",
		DisplayName: "Early Creator",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
	}
	require.NoError(t, st.CreateUser(ctx, creator))
	require.NoError(t, st.CreateSecret(ctx, &store.Secret{
		ID:             tid("pg-early-creator-tok"),
		Key:            "GITHUB_TOKEN",
		EncryptedValue: "ghp_early_tok",
		SecretType:     store.SecretTypeEnvironment,
		Target:         "GITHUB_TOKEN",
		Scope:          store.ScopeUser,
		ScopeID:        creator.ID,
	}))
	srv.SetSecretBackend(secret.NewLocalBackend(st, "test-hub-id", "test-secret"))

	instID := int64(8302)
	proj := &store.Project{
		ID:                   tid("pg-early-proj"),
		Name:                 "pg-early-proj",
		Slug:                 tid("pg-early-proj"),
		GitRemote:            fakeAPI.srv.URL + "/acme/early-repo",
		CreatedBy:            creator.ID,
		GitHubInstallationID: &instID,
		Created:              time.Now(),
		Updated:              time.Now(),
	}
	require.NoError(t, st.CreateProject(ctx, proj))

	started := make(chan struct{})
	release := make(chan struct{})
	finished := make(chan struct{})
	var calls atomic.Int32
	origCheck := srv.githubRepoAccessCheck
	t.Cleanup(func() { srv.githubRepoAccessCheck = origCheck })
	srv.githubRepoAccessCheck = func(_ context.Context, _, _, _, _ string) (githubapp.RepoAccess, error) {
		defer close(finished)
		calls.Add(1)
		close(started)
		<-release
		return githubapp.RepoAccess{}, errors.New("transient 503")
	}

	reqCtx, cancel := context.WithCancel(context.Background())
	done := make(chan githubAssociationCachedEval, 1)
	go func() {
		eval, _ := srv.evaluateGitHubAssociationCached(reqCtx, proj, true)
		done <- eval
	}()

	<-started
	cancel()

	select {
	case eval := <-done:
		assert.False(t, eval.Authorized)
		assert.False(t, eval.Verified)
		assert.Equal(t, githubAppErrAssociationUnverified, eval.ErrorCode)
		assert.Equal(t, githubAppStatusMessage(githubAppErrAssociationCheckFailed), eval.Reason)
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatal("evaluateGitHubAssociationCached did not return early on context cancellation")
	}

	// Let the detached check finish with an inconclusive error; it must populate
	// the read-model negative cache so a subsequent GET makes 0 additional calls.
	close(release)
	<-finished

	rec := doRequestAsUser(t, srv, admin, http.MethodGet, "/api/v1/projects/"+proj.ID+"/github", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var resp ProjectGitHubResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.False(t, resp.Association.Authorized)
	assert.False(t, resp.Association.Verified)
	assert.Equal(t, githubAppErrAssociationUnverified, resp.Association.ErrorCode)
	assert.Equal(t, int32(1), calls.Load(), "detached inconclusive check must populate negative cache")
}

func TestProjectGitHub_RefusalStepInAuthorizeReflectedByReadModel(t *testing.T) {
	fakeAPI := newProjectGitHubFakeAPI(t, "step-app", map[string]string{
		"contents":      "write",
		"pull_requests": "write",
		"issues":        "write",
		"metadata":      "read",
	})
	srv, st, admin := setupProjectGitHubTestHub(t, fakeAPI)
	ctx := context.Background()

	require.NoError(t, st.CreateGitHubInstallation(ctx, &store.GitHubInstallation{
		InstallationID: 8303,
		AccountLogin:   "acme",
		AccountType:    "Organization",
		AppID:          1,
		Status:         store.GitHubInstallationStatusActive,
	}))
	proj := &store.Project{
		ID:        tid("pg-step-proj"),
		Name:      "pg-step-proj",
		Slug:      tid("pg-step-proj"),
		GitRemote: fakeAPI.srv.URL + "/acme/step-repo",
		CreatedBy: admin.ID, // no creator token stored
		Created:   time.Now(),
		Updated:   time.Now(),
	}
	require.NoError(t, st.CreateProject(ctx, proj))
	bindRec := doRequestAsUser(t, srv, admin, http.MethodPut, "/api/v1/projects/"+proj.ID+"/github-installation", map[string]int64{"installation_id": 8303})
	require.Equal(t, http.StatusOK, bindRec.Code, bindRec.Body.String())

	origExtra := srv.githubAssociationExtraCheck
	t.Cleanup(func() { srv.githubAssociationExtraCheck = origExtra })

	// 1. Definitive refusal added only inside authorizeGitHubAppAssociation must
	// be reflected by GET /projects/{id}/github as unauthorized (not unverified
	// even when the creator has no token, and even with a valid admin binding).
	srv.githubAssociationExtraCheck = func(_ context.Context, _ *store.Project, _ int64) error {
		return fmt.Errorf("%w: org policy blocks installation", errGitHubAssociationUnauthorized)
	}
	recRefused := doRequestAsUser(t, srv, admin, http.MethodGet, "/api/v1/projects/"+proj.ID+"/github", nil)
	require.Equal(t, http.StatusOK, recRefused.Code, recRefused.Body.String())
	var refusedResp ProjectGitHubResponse
	require.NoError(t, json.Unmarshal(recRefused.Body.Bytes(), &refusedResp))
	assert.False(t, refusedResp.Association.Authorized)
	assert.True(t, refusedResp.Association.Verified)
	assert.Equal(t, githubAppErrAssociationUnauthorized, refusedResp.Association.ErrorCode)
	assert.Equal(t, "org policy blocks installation", refusedResp.Association.Reason)
	assert.Empty(t, refusedResp.Permissions.Effective)

	// 2. Inconclusive error added inside authorizeGitHubAppAssociation must map
	// to unverified with fixed safe text (no internal error leakage).
	srv.invalidateGitHubAssociation(proj.ID)
	srv.githubAssociationExtraCheck = func(_ context.Context, _ *store.Project, _ int64) error {
		return fmt.Errorf("%w: sensitive backend timeout detail", errGitHubAssociationCheckFailed)
	}
	recInconclusive := doRequestAsUser(t, srv, admin, http.MethodGet, "/api/v1/projects/"+proj.ID+"/github", nil)
	require.Equal(t, http.StatusOK, recInconclusive.Code, recInconclusive.Body.String())
	var incResp ProjectGitHubResponse
	require.NoError(t, json.Unmarshal(recInconclusive.Body.Bytes(), &incResp))
	assert.False(t, incResp.Association.Authorized)
	assert.False(t, incResp.Association.Verified)
	assert.Equal(t, githubAppErrAssociationUnverified, incResp.Association.ErrorCode)
	assert.NotContains(t, incResp.Association.Reason, "sensitive backend timeout detail")
	assert.Equal(t, githubAppStatusMessage(githubAppErrAssociationCheckFailed), incResp.Association.Reason)

	// 3. An unexpected error wrapping neither sentinel must map to unverified
	// with fixed safe text (never a verified refusal with raw error text).
	srv.invalidateGitHubAssociation(proj.ID)
	srv.githubAssociationExtraCheck = func(_ context.Context, _ *store.Project, _ int64) error {
		return errors.New("db: secret detail")
	}
	recBare := doRequestAsUser(t, srv, admin, http.MethodGet, "/api/v1/projects/"+proj.ID+"/github", nil)
	require.Equal(t, http.StatusOK, recBare.Code, recBare.Body.String())
	var bareResp ProjectGitHubResponse
	require.NoError(t, json.Unmarshal(recBare.Body.Bytes(), &bareResp))
	assert.False(t, bareResp.Association.Authorized)
	assert.False(t, bareResp.Association.Verified)
	assert.Equal(t, githubAppErrAssociationUnverified, bareResp.Association.ErrorCode)
	assert.NotContains(t, bareResp.Association.Reason, "secret detail")
	assert.Equal(t, githubAppStatusMessage(githubAppErrAssociationCheckFailed), bareResp.Association.Reason)

	// 4. A panic inside the singleflight DoChan function must be recovered and
	// mapped to unverified with fixed safe text rather than crashing the process.
	srv.invalidateGitHubAssociation(proj.ID)
	srv.githubAssociationExtraCheck = func(_ context.Context, _ *store.Project, _ int64) error {
		panic("boom: internal secret state")
	}
	recPanic := doRequestAsUser(t, srv, admin, http.MethodGet, "/api/v1/projects/"+proj.ID+"/github", nil)
	require.Equal(t, http.StatusOK, recPanic.Code, recPanic.Body.String())
	var panicResp ProjectGitHubResponse
	require.NoError(t, json.Unmarshal(recPanic.Body.Bytes(), &panicResp))
	assert.False(t, panicResp.Association.Authorized)
	assert.False(t, panicResp.Association.Verified)
	assert.Equal(t, githubAppErrAssociationUnverified, panicResp.Association.ErrorCode)
	assert.NotContains(t, panicResp.Association.Reason, "boom")
	assert.NotContains(t, panicResp.Association.Reason, "internal secret state")
	assert.Equal(t, githubAppStatusMessage(githubAppErrAssociationCheckFailed), panicResp.Association.Reason)
}

func TestProjectGitHub_PermissionsRoundTripAndNextMint(t *testing.T) {
	fakeAPI := newProjectGitHubFakeAPI(t, "roundtrip-app", map[string]string{
		"contents":      "write",
		"pull_requests": "write",
		"issues":        "write",
		"metadata":      "read",
	})
	srv, st, admin := setupProjectGitHubTestHub(t, fakeAPI)
	ctx := context.Background()

	require.NoError(t, st.CreateGitHubInstallation(ctx, &store.GitHubInstallation{
		InstallationID: 8304,
		AccountLogin:   "acme",
		AccountType:    "Organization",
		AppID:          1,
		Status:         store.GitHubInstallationStatusActive,
	}))
	proj := &store.Project{
		ID:        tid("pg-perm-rt"),
		Name:      "pg-perm-rt",
		Slug:      tid("pg-perm-rt"),
		GitRemote: fakeAPI.srv.URL + "/acme/rt-repo",
		CreatedBy: admin.ID,
		Created:   time.Now(),
		Updated:   time.Now(),
	}
	require.NoError(t, st.CreateProject(ctx, proj))
	bindRec := doRequestAsUser(t, srv, admin, http.MethodPut, "/api/v1/projects/"+proj.ID+"/github-installation", map[string]int64{"installation_id": 8304})
	require.Equal(t, http.StatusOK, bindRec.Code, bindRec.Body.String())

	// 1. Initial default mode: read model and mint both use defaults.
	reloaded, err := st.GetProject(ctx, proj.ID)
	require.NoError(t, err)
	_, _, err = srv.mintGitHubAppToken(ctx, reloaded)
	require.NoError(t, err)
	defaultMint := fakeAPI.lastMintPerms()
	require.Equal(t, map[string]string{
		"contents":      "write",
		"pull_requests": "write",
		"issues":        "write",
		"metadata":      "read",
	}, defaultMint)

	// 2. PUT custom permissions -> read model reflects custom, and next mint uses the new set.
	putRec := doRequestAsUser(t, srv, admin, http.MethodPut, "/api/v1/projects/"+proj.ID+"/github-permissions", map[string]string{
		"contents": "read",
		"metadata": "read",
	})
	require.Equal(t, http.StatusOK, putRec.Code, putRec.Body.String())

	getCustom := doRequestAsUser(t, srv, admin, http.MethodGet, "/api/v1/projects/"+proj.ID+"/github", nil)
	require.Equal(t, http.StatusOK, getCustom.Code, getCustom.Body.String())
	var customResp ProjectGitHubResponse
	require.NoError(t, json.Unmarshal(getCustom.Body.Bytes(), &customResp))
	assert.Equal(t, "custom", customResp.Permissions.Mode)
	assert.True(t, customResp.Can.EditPermissions)
	assert.Equal(t, map[string]string{"contents": "read", "metadata": "read"}, customResp.Permissions.Requested)
	assert.Equal(t, map[string]string{"contents": "read", "metadata": "read"}, customResp.Permissions.Effective)

	reloaded, err = st.GetProject(ctx, proj.ID)
	require.NoError(t, err)
	_, _, err = srv.mintGitHubAppToken(ctx, reloaded)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"contents": "read", "metadata": "read"}, fakeAPI.lastMintPerms())

	// 3. DELETE resets to defaults -> read model returns to default, and next mint uses defaults again.
	delRec := doRequestAsUser(t, srv, admin, http.MethodDelete, "/api/v1/projects/"+proj.ID+"/github-permissions", nil)
	require.Equal(t, http.StatusNoContent, delRec.Code, delRec.Body.String())

	getReset := doRequestAsUser(t, srv, admin, http.MethodGet, "/api/v1/projects/"+proj.ID+"/github", nil)
	require.Equal(t, http.StatusOK, getReset.Code, getReset.Body.String())
	var resetResp ProjectGitHubResponse
	require.NoError(t, json.Unmarshal(getReset.Body.Bytes(), &resetResp))
	assert.Equal(t, "default", resetResp.Permissions.Mode)
	assert.Equal(t, defaultMint, resetResp.Permissions.Effective)

	reloaded, err = st.GetProject(ctx, proj.ID)
	require.NoError(t, err)
	_, _, err = srv.mintGitHubAppToken(ctx, reloaded)
	require.NoError(t, err)
	assert.Equal(t, defaultMint, fakeAPI.lastMintPerms())

	// 4. Read-only project member gets can.edit_permissions=false and 403 on PUT/DELETE.
	viewer := &store.User{
		ID:          tid("pg-perm-viewer"),
		Email:       "pg-perm-viewer@example.com",
		DisplayName: "Perm Viewer",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
	}
	require.NoError(t, st.CreateUser(ctx, viewer))
	viewerRole, err := st.GetRoleDefinitionByName(ctx, store.ProjectRoleViewer, store.RoleScopeProject)
	require.NoError(t, err)
	require.NotNil(t, viewerRole)
	_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: viewerRole.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      viewer.ID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          proj.ID,
		CreatedBy:        admin.ID,
		CreatedAt:        time.Now(),
	})
	require.NoError(t, err)

	getViewer := doRequestAsUser(t, srv, viewer, http.MethodGet, "/api/v1/projects/"+proj.ID+"/github", nil)
	require.Equal(t, http.StatusOK, getViewer.Code, getViewer.Body.String())
	var viewerResp ProjectGitHubResponse
	require.NoError(t, json.Unmarshal(getViewer.Body.Bytes(), &viewerResp))
	assert.False(t, viewerResp.Can.EditPermissions)

	putDenied := doRequestAsUser(t, srv, viewer, http.MethodPut, "/api/v1/projects/"+proj.ID+"/github-permissions", map[string]string{
		"contents": "read",
	})
	assert.Equal(t, http.StatusForbidden, putDenied.Code, putDenied.Body.String())

	delDenied := doRequestAsUser(t, srv, viewer, http.MethodDelete, "/api/v1/projects/"+proj.ID+"/github-permissions", nil)
	assert.Equal(t, http.StatusForbidden, delDenied.Code, delDenied.Body.String())
}

// Workflows is opt-in through custom permissions: the defaults never request
// it even when the App grants it, PUT accepts only "write" or empty (GitHub
// has no read level for workflows), and once stored the read model and the
// next mint both carry it.
func TestProjectGitHub_WorkflowsPermissionOptIn(t *testing.T) {
	fakeAPI := newProjectGitHubFakeAPI(t, "workflows-app", map[string]string{
		"contents":      "write",
		"pull_requests": "write",
		"issues":        "write",
		"metadata":      "read",
		"workflows":     "write",
	})
	srv, st, admin := setupProjectGitHubTestHub(t, fakeAPI)
	ctx := context.Background()

	require.NoError(t, st.CreateGitHubInstallation(ctx, &store.GitHubInstallation{
		InstallationID: 8411,
		AccountLogin:   "acme",
		AccountType:    "Organization",
		AppID:          1,
		Status:         store.GitHubInstallationStatusActive,
	}))
	proj := &store.Project{
		ID:        tid("pg-perm-wf"),
		Name:      "pg-perm-wf",
		Slug:      tid("pg-perm-wf"),
		GitRemote: fakeAPI.srv.URL + "/acme/wf-repo",
		CreatedBy: admin.ID,
		Created:   time.Now(),
		Updated:   time.Now(),
	}
	require.NoError(t, st.CreateProject(ctx, proj))
	bindRec := doRequestAsUser(t, srv, admin, http.MethodPut, "/api/v1/projects/"+proj.ID+"/github-installation", map[string]int64{"installation_id": 8411})
	require.Equal(t, http.StatusOK, bindRec.Code, bindRec.Body.String())

	permsPath := "/api/v1/projects/" + proj.ID + "/github-permissions"

	// 1. Default mode never requests workflows, even though the App grants it.
	reloaded, err := st.GetProject(ctx, proj.ID)
	require.NoError(t, err)
	_, _, err = srv.mintGitHubAppToken(ctx, reloaded)
	require.NoError(t, err)
	assert.NotContains(t, fakeAPI.lastMintPerms(), "workflows")

	getDefault := doRequestAsUser(t, srv, admin, http.MethodGet, "/api/v1/projects/"+proj.ID+"/github", nil)
	require.Equal(t, http.StatusOK, getDefault.Code, getDefault.Body.String())
	var defaultResp ProjectGitHubResponse
	require.NoError(t, json.Unmarshal(getDefault.Body.Bytes(), &defaultResp))
	assert.Equal(t, "default", defaultResp.Permissions.Mode)
	assert.NotContains(t, defaultResp.Permissions.Requested, "workflows")
	assert.NotContains(t, defaultResp.Permissions.Effective, "workflows")
	assert.Equal(t, "write", defaultResp.Permissions.AppGranted["workflows"])

	// 2. PUT rejects workflows levels other than "write", storing nothing.
	for name, level := range map[string]string{"read": "read", "admin": "admin"} {
		t.Run("put rejects workflows "+name, func(t *testing.T) {
			rec := doRequestAsUser(t, srv, admin, http.MethodPut, permsPath, map[string]string{
				"contents":  "write",
				"metadata":  "read",
				"workflows": level,
			})
			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			var errResp ErrorResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp))
			assert.Equal(t, ErrCodeValidationError, errResp.Error.Code)
			assert.Equal(t, `workflows must be "write" or empty: GitHub has no read level for workflows`, errResp.Error.Message)
			got, err := st.GetProject(ctx, proj.ID)
			require.NoError(t, err)
			assert.Nil(t, got.GitHubPermissions, "nothing stored")
		})
	}

	// 3. PUT accepts workflows=write and returns the stored set.
	want := map[string]string{
		"contents":      "write",
		"pull_requests": "write",
		"metadata":      "read",
		"workflows":     "write",
	}
	putRec := doRequestAsUser(t, srv, admin, http.MethodPut, permsPath, want)
	require.Equal(t, http.StatusOK, putRec.Code, putRec.Body.String())
	var putResp map[string]string
	require.NoError(t, json.Unmarshal(putRec.Body.Bytes(), &putResp))
	assert.Equal(t, want, putResp)

	getPerms := doRequestAsUser(t, srv, admin, http.MethodGet, permsPath, nil)
	require.Equal(t, http.StatusOK, getPerms.Code, getPerms.Body.String())
	var stored map[string]string
	require.NoError(t, json.Unmarshal(getPerms.Body.Bytes(), &stored))
	assert.Equal(t, want, stored)

	// 4. The read model shows the workflows row as requested, granted and effective.
	getCustom := doRequestAsUser(t, srv, admin, http.MethodGet, "/api/v1/projects/"+proj.ID+"/github", nil)
	require.Equal(t, http.StatusOK, getCustom.Code, getCustom.Body.String())
	var customResp ProjectGitHubResponse
	require.NoError(t, json.Unmarshal(getCustom.Body.Bytes(), &customResp))
	assert.Equal(t, "custom", customResp.Permissions.Mode)
	assert.Equal(t, want, customResp.Permissions.Requested)
	assert.Equal(t, "write", customResp.Permissions.AppGranted["workflows"])
	assert.Equal(t, want, customResp.Permissions.Effective)
	assert.Empty(t, customResp.Permissions.Capped)

	// 5. The next mint requests workflows:write.
	reloaded, err = st.GetProject(ctx, proj.ID)
	require.NoError(t, err)
	_, _, err = srv.mintGitHubAppToken(ctx, reloaded)
	require.NoError(t, err)
	assert.Equal(t, want, fakeAPI.lastMintPerms())
}
