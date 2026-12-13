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
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/githubfetch"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/githubapp"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
)

func setGitHubExtraReposExperiment(t *testing.T, srv *Server, on bool) {
	t.Helper()
	var active []experiments.Experiment
	for _, e := range experiments.Default().All() {
		if e.Name == experiments.GitHubExtraRepos {
			e.Default = on
		}
		active = append(active, e)
	}
	reg, err := experiments.NewRegistry(active, experiments.Default().Retired())
	require.NoError(t, err)
	srv.mu.Lock()
	srv.experiments = reg
	srv.mu.Unlock()
	require.Equal(t, on, srv.experimentEnabled(experiments.GitHubExtraRepos))
}

type extraReposMintRecord struct {
	Repos       []string
	Permissions map[string]string
	Token       string
}

type extraReposFakeGitHub struct {
	srv *httptest.Server

	mu             sync.Mutex
	appPermissions map[string]string
	mintStatus     int
	mintSeq        int
	mints          []extraReposMintRecord
}

func newExtraReposFakeGitHub(t *testing.T, appPerms map[string]string) *extraReposFakeGitHub {
	t.Helper()
	f := &extraReposFakeGitHub{
		appPermissions: appPerms,
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/app", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		perms := make(map[string]string, len(f.appPermissions))
		for k, v := range f.appPermissions {
			perms[k] = v
		}
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":          1,
			"slug":        "test-extra-repos-bot",
			"permissions": perms,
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
		status := f.mintStatus
		f.mintSeq++
		tok := fmt.Sprintf("ghs_extra_test_tok_%d", f.mintSeq)
		if status == 0 {
			f.mints = append(f.mints, extraReposMintRecord{
				Repos:       append([]string(nil), body.Repositories...),
				Permissions: body.Permissions,
				Token:       tok,
			})
		}
		f.mu.Unlock()
		if status != 0 {
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(map[string]any{"message": "upstream failure"})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"token":       tok,
			"expires_at":  time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
			"permissions": body.Permissions,
		})
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *extraReposFakeGitHub) mintCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.mints)
}

func (f *extraReposFakeGitHub) lastMint() extraReposMintRecord {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.mints[len(f.mints)-1]
}

type extraReposFixture struct {
	srv          *Server
	st           store.Store
	fakeGH       *extraReposFakeGitHub
	hubAdmin     *store.User
	projectAdmin *store.User
	projectView  *store.User
	project      *store.Project
	instID       int64
}

func setupExtraReposFixture(t *testing.T, appPerms map[string]string) *extraReposFixture {
	t.Helper()
	if appPerms == nil {
		appPerms = map[string]string{
			"contents":      "write",
			"pull_requests": "write",
			"issues":        "write",
			"metadata":      "read",
		}
	}
	fakeGH := newExtraReposFakeGitHub(t, appPerms)
	srv, st := testServer(t)
	ctx := context.Background()

	srv.mu.Lock()
	srv.config.GitHubAppConfig.AppID = 1
	srv.config.GitHubAppConfig.APIBaseURL = fakeGH.srv.URL
	srv.config.GitHubAppConfig.PrivateKey = generateTestGitHubAppKey(t)
	srv.config.GitHubAppConfig.ExtraReposPolicy = config.GitHubExtraReposPolicyProjectAdmin
	srv.mu.Unlock()

	_, ok := srv.GitHubAppIdentity(ctx)
	require.True(t, ok)

	hubAdmin := &store.User{
		ID:          tid("er-hub-admin"),
		Email:       "er-hub-admin@example.com",
		DisplayName: "Hub Admin",
		Role:        store.UserRoleAdmin,
		Status:      store.UserStatusActive,
	}
	require.NoError(t, st.CreateUser(ctx, hubAdmin))
	if roleDef, err := st.GetRoleDefinitionByName(ctx, store.SystemRoleHubAdmin, store.RoleScopeSystem); err == nil && roleDef != nil {
		_, _ = st.CreateRoleBinding(ctx, &store.RoleBinding{
			RoleDefinitionID: roleDef.ID,
			PrincipalType:    store.RoleBindingPrincipalUser,
			PrincipalID:      hubAdmin.ID,
			ScopeType:        store.RoleScopeSystem,
			CreatedBy:        hubAdmin.ID,
			CreatedAt:        time.Now(),
		})
	}

	projAdmin := &store.User{
		ID:          tid("er-proj-admin"),
		Email:       "er-proj-admin@example.com",
		DisplayName: "Project Admin",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
	}
	require.NoError(t, st.CreateUser(ctx, projAdmin))

	projView := &store.User{
		ID:          tid("er-proj-viewer"),
		Email:       "er-proj-viewer@example.com",
		DisplayName: "Project Viewer",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
	}
	require.NoError(t, st.CreateUser(ctx, projView))

	instID := int64(7701)
	require.NoError(t, st.CreateGitHubInstallation(ctx, &store.GitHubInstallation{
		InstallationID: instID,
		AccountLogin:   "acme",
		AccountType:    "Organization",
		AppID:          1,
		Status:         store.GitHubInstallationStatusActive,
		Repositories: []string{
			"acme/primary",
			"acme/lib-a",
			"acme/lib-b",
			"acme/skills-private",
		},
	}))

	remote := fakeGH.srv.URL + "/acme/primary"
	bindingJSON, err := json.Marshal(githubInstallationBinding{
		InstallationID: instID,
		Remote:         util.NormalizeGitRemote(remote),
		BoundBy:        hubAdmin.ID,
		BoundAt:        time.Now().UTC(),
	})
	require.NoError(t, err)

	proj := &store.Project{
		ID:                   tid("er-project"),
		Name:                 "Extra Repos Project",
		Slug:                 tid("er-project"),
		GitRemote:            remote,
		GitHubInstallationID: &instID,
		Annotations: map[string]string{
			githubInstallationBindingAnnotation: string(bindingJSON),
		},
		CreatedBy: hubAdmin.ID,
		OwnerID:   hubAdmin.ID,
		Created:   time.Now(),
		Updated:   time.Now(),
	}
	require.NoError(t, st.CreateProject(ctx, proj))

	// Bind project-admin and project-viewer roles on proj.
	if rd, err := st.GetRoleDefinitionByName(ctx, store.ProjectRoleAdmin, store.RoleScopeProject); err == nil && rd != nil {
		_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
			RoleDefinitionID: rd.ID,
			PrincipalType:    store.RoleBindingPrincipalUser,
			PrincipalID:      projAdmin.ID,
			ScopeType:        store.RoleScopeProject,
			ScopeID:          proj.ID,
			CreatedBy:        hubAdmin.ID,
			CreatedAt:        time.Now(),
		})
		require.NoError(t, err)
	}
	if rd, err := st.GetRoleDefinitionByName(ctx, store.ProjectRoleViewer, store.RoleScopeProject); err == nil && rd != nil {
		_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
			RoleDefinitionID: rd.ID,
			PrincipalType:    store.RoleBindingPrincipalUser,
			PrincipalID:      projView.ID,
			ScopeType:        store.RoleScopeProject,
			ScopeID:          proj.ID,
			CreatedBy:        hubAdmin.ID,
			CreatedAt:        time.Now(),
		})
		require.NoError(t, err)
	}

	return &extraReposFixture{
		srv:          srv,
		st:           st,
		fakeGH:       fakeGH,
		hubAdmin:     hubAdmin,
		projectAdmin: projAdmin,
		projectView:  projView,
		project:      proj,
		instID:       instID,
	}
}

func TestGitHubExtraRepos_AuthzMatrixAndExperimentGate(t *testing.T) {
	f := setupExtraReposFixture(t, nil)
	ctx := context.Background()
	path := "/api/v1/projects/" + f.project.ID + "/github-extra-repos"
	emptyVer := store.HashGitHubExtraRepos(nil)

	// 1. Experiment OFF (default): routes return 404 BEFORE authz (even for a
	// project viewer who lacks project.update), read model omits extra_repos,
	// and mint refuses with ErrExtraReposDisabled.
	for _, actor := range []*store.User{f.hubAdmin, f.projectView} {
		rec := doRequestAsUser(t, f.srv, actor, http.MethodPut, path, map[string]any{
			"repos":            []string{"acme/lib-a"},
			"expected_version": emptyVer,
		})
		assert.Equal(t, http.StatusNotFound, rec.Code, "experiment off must return 404 before authz for %s", actor.ID)

		rec = doRequestAsUser(t, f.srv, actor, http.MethodDelete, path, nil)
		assert.Equal(t, http.StatusNotFound, rec.Code, "experiment off must return 404 before authz for %s", actor.ID)
	}

	rec := doRequestAsUser(t, f.srv, f.projectAdmin, http.MethodGet, "/api/v1/projects/"+f.project.ID+"/github", nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var raw map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &raw))
	assert.NotContains(t, raw, "extra_repos")

	_, _, _, mintErr := f.srv.MintGitHubAppExtraReadToken(ctx, f.project)
	assert.ErrorIs(t, mintErr, ErrExtraReposDisabled)

	// Enable experiment.
	setGitHubExtraReposExperiment(t, f.srv, true)

	// 2. Policy = project_admin (default):
	//    - project viewer (no project.update): 403
	//    - project admin: 200
	//    - hub admin: 200
	rec = doRequestAsUser(t, f.srv, f.projectView, http.MethodPut, path, map[string]any{
		"repos":            []string{"acme/lib-a"},
		"expected_version": emptyVer,
	})
	assert.Equal(t, http.StatusForbidden, rec.Code)

	rec = doRequestAsUser(t, f.srv, f.projectAdmin, http.MethodPut, path, map[string]any{
		"repos":            []string{"acme/lib-a"},
		"expected_version": emptyVer,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var info ProjectGitHubExtraReposInfo
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &info))
	assert.Equal(t, config.GitHubExtraReposPolicyProjectAdmin, info.Policy)
	require.Len(t, info.Repos, 1)
	assert.Equal(t, "acme/lib-a", info.Repos[0].Repo)

	// 3. Policy = hub_admin (set via PUT /api/v1/github-app):
	//    - project admin: 403 (lacks hub.github_app.update)
	//    - hub admin: 200
	policyHubAdmin := config.GitHubExtraReposPolicyHubAdmin
	rec = doRequestAsUser(t, f.srv, f.hubAdmin, http.MethodPut, "/api/v1/github-app", map[string]any{
		"extra_repos_policy": policyHubAdmin,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	// Invalid policy value rejected with 400.
	rec = doRequestAsUser(t, f.srv, f.hubAdmin, http.MethodPut, "/api/v1/github-app", map[string]any{
		"extra_repos_policy": "everyone",
	})
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	rec = doRequestAsUser(t, f.srv, f.projectAdmin, http.MethodPut, path, map[string]any{
		"repos":            []string{"acme/lib-a", "acme/lib-b"},
		"expected_version": info.Version,
	})
	assert.Equal(t, http.StatusForbidden, rec.Code)

	// Read model reflects can.edit_extra_repos=false for projectAdmin under hub_admin policy.
	rec = doRequestAsUser(t, f.srv, f.projectAdmin, http.MethodGet, "/api/v1/projects/"+f.project.ID+"/github", nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var ghResp ProjectGitHubResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &ghResp))
	assert.False(t, ghResp.Can.EditExtraRepos)
	require.NotNil(t, ghResp.ExtraRepos)
	assert.Equal(t, config.GitHubExtraReposPolicyHubAdmin, ghResp.ExtraRepos.Policy)

	rec = doRequestAsUser(t, f.srv, f.hubAdmin, http.MethodPut, path, map[string]any{
		"repos":            []string{"acme/lib-a", "acme/lib-b"},
		"expected_version": info.Version,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &info))
	assert.Len(t, info.Repos, 2)

	// 4. Policy = off:
	//    - both project admin and hub admin get 403 extra_repos_disabled
	//    - MintGitHubAppExtraReadToken returns ErrExtraReposDisabled (immediate kill switch)
	//    - primary mintGitHubAppToken still succeeds!
	rec = doRequestAsUser(t, f.srv, f.hubAdmin, http.MethodPut, "/api/v1/github-app", map[string]any{
		"extra_repos_policy": config.GitHubExtraReposPolicyOff,
	})
	require.Equal(t, http.StatusOK, rec.Code)

	for _, actor := range []*store.User{f.projectAdmin, f.hubAdmin} {
		rec = doRequestAsUser(t, f.srv, actor, http.MethodPut, path, map[string]any{
			"repos":            []string{"acme/lib-a"},
			"expected_version": info.Version,
		})
		assert.Equal(t, http.StatusForbidden, rec.Code)
		assert.Contains(t, rec.Body.String(), ErrCodeExtraReposDisabled)
	}

	reloaded, err := f.st.GetProject(ctx, f.project.ID)
	require.NoError(t, err)
	_, _, _, mintErr = f.srv.MintGitHubAppExtraReadToken(ctx, reloaded)
	assert.ErrorIs(t, mintErr, ErrExtraReposDisabled)

	primaryTok, _, primaryErr := f.srv.mintGitHubAppToken(ctx, reloaded)
	require.NoError(t, primaryErr)
	assert.NotEmpty(t, primaryTok)

	// 5. Unknown/unrecognised policy values set directly on config (reachable
	// in file-mode settings) must fail closed on PUT, DELETE, and mint.
	mintsBefore := f.fakeGH.mintCount()
	for _, badPolicy := range []string{"OFF", "unknown_policy", "all"} {
		f.srv.mu.Lock()
		f.srv.config.GitHubAppConfig.ExtraReposPolicy = badPolicy
		f.srv.mu.Unlock()

		putRec := doRequestAsUser(t, f.srv, f.projectAdmin, http.MethodPut, path, map[string]any{
			"repos":            []string{"acme/lib-a"},
			"expected_version": info.Version,
		})
		assert.Equal(t, http.StatusForbidden, putRec.Code, "PUT with unrecognised policy %q must fail closed", badPolicy)
		assert.Contains(t, putRec.Body.String(), ErrCodeExtraReposDisabled)

		delRec := doRequestAsUser(t, f.srv, f.projectAdmin, http.MethodDelete, path, nil)
		assert.Equal(t, http.StatusForbidden, delRec.Code, "DELETE with unrecognised policy %q must fail closed", badPolicy)
		assert.Contains(t, delRec.Body.String(), ErrCodeExtraReposDisabled)

		stillStored, getErr := f.st.GetProject(ctx, f.project.ID)
		require.NoError(t, getErr)
		assert.Len(t, stillStored.GitHubExtraRepos, 2, "unrecognised policy %q must leave stored list unchanged", badPolicy)

		_, _, _, err := f.srv.MintGitHubAppExtraReadToken(ctx, reloaded)
		assert.ErrorIs(t, err, ErrExtraReposDisabled, "unrecognised policy %q must fail closed", badPolicy)
	}
	assert.Equal(t, mintsBefore, f.fakeGH.mintCount(), "unrecognised policy must never contact GitHub")
}

func TestGitHubExtraRepos_ValidationAndCASConflict(t *testing.T) {
	f := setupExtraReposFixture(t, nil)
	setGitHubExtraReposExperiment(t, f.srv, true)
	path := "/api/v1/projects/" + f.project.ID + "/github-extra-repos"
	emptyVer := store.HashGitHubExtraRepos(nil)

	// Owner mismatch -> 422 owner_mismatch.
	rec := doRequestAsUser(t, f.srv, f.projectAdmin, http.MethodPut, path, map[string]any{
		"repos":            []string{"otherorg/lib-a"},
		"expected_version": emptyVer,
	})
	assert.Equal(t, http.StatusUnprocessableEntity, rec.Code)
	assert.Contains(t, rec.Body.String(), ErrCodeOwnerMismatch)

	// Not in installation -> 422 repo_not_in_installation.
	rec = doRequestAsUser(t, f.srv, f.projectAdmin, http.MethodPut, path, map[string]any{
		"repos":            []string{"acme/not-installed"},
		"expected_version": emptyVer,
	})
	assert.Equal(t, http.StatusUnprocessableEntity, rec.Code)
	assert.Contains(t, rec.Body.String(), ErrCodeRepoNotInInstallation)

	// Primary repo rejected -> 422.
	rec = doRequestAsUser(t, f.srv, f.projectAdmin, http.MethodPut, path, map[string]any{
		"repos":            []string{"ACME/PRIMARY"},
		"expected_version": emptyVer,
	})
	assert.Equal(t, http.StatusUnprocessableEntity, rec.Code)

	// Duplicate (case-insensitive) rejected -> 422.
	rec = doRequestAsUser(t, f.srv, f.projectAdmin, http.MethodPut, path, map[string]any{
		"repos":            []string{"acme/lib-a", "Acme/Lib-A"},
		"expected_version": emptyVer,
	})
	assert.Equal(t, http.StatusUnprocessableEntity, rec.Code)

	// Invalid format rejected -> 422.
	rec = doRequestAsUser(t, f.srv, f.projectAdmin, http.MethodPut, path, map[string]any{
		"repos":            []string{"not-a-slug"},
		"expected_version": emptyVer,
	})
	assert.Equal(t, http.StatusUnprocessableEntity, rec.Code)

	// Exceeding max (20) rejected -> 422.
	tooMany := make([]string, maxGitHubExtraRepos+1)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf("acme/repo-%d", i)
	}
	rec = doRequestAsUser(t, f.srv, f.projectAdmin, http.MethodPut, path, map[string]any{
		"repos":            tooMany,
		"expected_version": emptyVer,
	})
	assert.Equal(t, http.StatusUnprocessableEntity, rec.Code)

	// Stale expected_version -> 409 conflict.
	rec = doRequestAsUser(t, f.srv, f.projectAdmin, http.MethodPut, path, map[string]any{
		"repos":            []string{"acme/lib-a"},
		"expected_version": "stale-hash",
	})
	assert.Equal(t, http.StatusConflict, rec.Code)

	// Valid PUT succeeds; reusing old emptyVer fails with 409 conflict.
	rec = doRequestAsUser(t, f.srv, f.projectAdmin, http.MethodPut, path, map[string]any{
		"repos":            []string{"acme/lib-a"},
		"expected_version": emptyVer,
	})
	require.Equal(t, http.StatusOK, rec.Code)

	rec = doRequestAsUser(t, f.srv, f.projectAdmin, http.MethodPut, path, map[string]any{
		"repos":            []string{"acme/lib-b"},
		"expected_version": emptyVer,
	})
	assert.Equal(t, http.StatusConflict, rec.Code)

	// Generic PATCH (rename) never clears or alters github_extra_repos.
	rec = doRequestAsUser(t, f.srv, f.projectAdmin, http.MethodPatch, "/api/v1/projects/"+f.project.ID, map[string]any{
		"name": "Renamed Project",
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	gotProj, err := f.st.GetProject(context.Background(), f.project.ID)
	require.NoError(t, err)
	assert.Equal(t, "Renamed Project", gotProj.Name)
	require.Len(t, gotProj.GitHubExtraRepos, 1)
	assert.Equal(t, "acme/lib-a", gotProj.GitHubExtraRepos[0].Repo)
}

func TestGitHubExtraRepos_MintReadOnlyScopedCachingAndNoStatusMutation(t *testing.T) {
	f := setupExtraReposFixture(t, nil)
	setGitHubExtraReposExperiment(t, f.srv, true)
	ctx := context.Background()

	emptyVer := store.HashGitHubExtraRepos(nil)
	path := "/api/v1/projects/" + f.project.ID + "/github-extra-repos"
	rec := doRequestAsUser(t, f.srv, f.projectAdmin, http.MethodPut, path, map[string]any{
		"repos":            []string{"acme/lib-b", "acme/lib-a"},
		"expected_version": emptyVer,
	})
	require.Equal(t, http.StatusOK, rec.Code)

	proj, err := f.st.GetProject(ctx, f.project.ID)
	require.NoError(t, err)

	// Mint extra-read token: must be read-only (contents: read, metadata: read)
	// and scoped strictly to bare repo names ["lib-a", "lib-b"].
	tok1, exp1, repos1, err := f.srv.MintGitHubAppExtraReadToken(ctx, proj)
	require.NoError(t, err)
	assert.NotEmpty(t, tok1)
	assert.NotEmpty(t, exp1)
	assert.ElementsMatch(t, []string{"acme/lib-b", "acme/lib-a"}, repos1)
	require.Equal(t, 1, f.fakeGH.mintCount())

	m := f.fakeGH.lastMint()
	assert.Equal(t, []string{"lib-a", "lib-b"}, m.Repos)
	assert.Equal(t, map[string]string{
		"contents": "read",
		"metadata": "read",
	}, m.Permissions)

	// Second call hits cache (no second GitHub mint).
	tok2, _, _, err := f.srv.MintGitHubAppExtraReadToken(ctx, proj)
	require.NoError(t, err)
	assert.Equal(t, tok1, tok2)
	assert.Equal(t, 1, f.fakeGH.mintCount())

	// Shrinking the installation's repo list directly in the store (without
	// calling githubTokenCache.invalidateProject) must still miss the cache
	// because the effective repo list is part of the cache key.
	inst, err := f.st.GetGitHubInstallation(ctx, f.instID)
	require.NoError(t, err)
	inst.Repositories = []string{"acme/primary", "acme/lib-a"}
	require.NoError(t, f.st.UpdateGitHubInstallation(ctx, inst))

	tok3, _, repos3, err := f.srv.MintGitHubAppExtraReadToken(ctx, proj)
	require.NoError(t, err)
	assert.Equal(t, 2, f.fakeGH.mintCount(), "shrinking effective repo list must bypass previous cache entry")
	assert.NotEqual(t, tok1, tok3)
	assert.Equal(t, []string{"acme/lib-a"}, repos3)
	assert.Equal(t, []string{"lib-a"}, f.fakeGH.lastMint().Repos)

	// Mint failure does NOT change project.GitHubAppStatus.
	initialStatus := &store.GitHubAppProjectStatus{
		State:       store.GitHubAppStateOK,
		LastChecked: time.Now().UTC().Truncate(time.Microsecond),
	}
	require.NoError(t, f.st.UpdateProjectGitHubAppStatus(ctx, proj.ID, initialStatus))
	f.srv.githubTokenCache.invalidateProject(proj.ID)

	f.fakeGH.mu.Lock()
	f.fakeGH.mintStatus = http.StatusInternalServerError
	f.fakeGH.mu.Unlock()

	_, _, _, err = f.srv.MintGitHubAppExtraReadToken(ctx, proj)
	require.Error(t, err)

	afterFail, err := f.st.GetProject(ctx, proj.ID)
	require.NoError(t, err)
	require.NotNil(t, afterFail.GitHubAppStatus)
	assert.Equal(t, store.GitHubAppStateOK, afterFail.GitHubAppStatus.State,
		"extra-read mint failure must never mutate project.GitHubAppStatus")

	// Metric recorded both ok and error/token_mint_failed results, exposed on /metrics.
	snap := f.srv.githubExtraReadMetrics.GetSnapshot()
	require.NotNil(t, snap)
	assert.GreaterOrEqual(t, snap.MintsByResult["ok"], int64(2))
	assert.GreaterOrEqual(t, snap.MintsByResult["error"]+snap.MintsByResult["token_mint_failed"], int64(1))
}

func TestGitHubExtraRepos_NeverInEnvOrDisk(t *testing.T) {
	f := setupExtraReposFixture(t, nil)
	setGitHubExtraReposExperiment(t, f.srv, true)
	ctx := context.Background()

	emptyVer := store.HashGitHubExtraRepos(nil)
	rec := doRequestAsUser(t, f.srv, f.projectAdmin, http.MethodPut,
		"/api/v1/projects/"+f.project.ID+"/github-extra-repos",
		map[string]any{
			"repos":            []string{"acme/lib-a"},
			"expected_version": emptyVer,
		})
	require.Equal(t, http.StatusOK, rec.Code)

	proj, err := f.st.GetProject(ctx, f.project.ID)
	require.NoError(t, err)

	extraTok, _, _, err := f.srv.MintGitHubAppExtraReadToken(ctx, proj)
	require.NoError(t, err)
	require.NotEmpty(t, extraTok)

	// Confirm the extra-read token does not leak into process env, temp dir,
	// or agent launch delivery env.
	for _, kv := range os.Environ() {
		assert.NotContains(t, kv, extraTok)
	}

	// Verify agent GitHub token delivery only mints/delivers the primary repo token,
	// never the extra-read token, and that neither logs nor mutation audit records
	// contain the minted extra-read token.
	var logBuf bytes.Buffer
	prevLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prevLogger) })

	f.srv.githubTokenCache.invalidateProject(proj.ID)
	extraTok2, _, _, err := f.srv.MintGitHubAppExtraReadToken(ctx, proj)
	require.NoError(t, err)
	require.NotEmpty(t, extraTok2)
	assert.NotContains(t, logBuf.String(), extraTok2, "extra-read token must never be logged")

	auditRecs, _, err := f.st.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: mutationTypeProjectGitHubExtraReposUpdate,
		TargetID:     proj.ID,
	})
	require.NoError(t, err)
	for _, rec := range auditRecs {
		assert.NotContains(t, rec.BeforeSummary, extraTok)
		assert.NotContains(t, rec.AfterSummary, extraTok)
		assert.NotContains(t, rec.AfterSummary, extraTok2)
	}

	agent := &store.Agent{
		ID:        tid("er-agent"),
		Slug:      tid("er-agent"),
		Name:      "er-agent",
		ProjectID: proj.ID,
		OwnerID:   f.projectAdmin.ID,
	}
	require.NoError(t, f.st.CreateAgent(ctx, agent))

	disp := &HTTPAgentDispatcher{
		store:           f.st,
		githubAppMinter: f.srv,
	}
	envMap := map[string]string{}
	envClassifications := map[string]api.EnvKind{}
	_, _, ownAppTok := disp.deliverGitHubToken(ctx, agent, envMap, &envClassifications, nil, nil, "create")
	assert.NotEqual(t, extraTok, ownAppTok, "deliverGitHubToken must never deliver the extra-read token")
	assert.NotEqual(t, extraTok2, ownAppTok, "deliverGitHubToken must never deliver the extra-read token")
	for k, v := range envMap {
		assert.NotEqual(t, extraTok, v, "extra-read token must never be delivered in env key %s", k)
		assert.NotEqual(t, extraTok2, v, "extra-read token must never be delivered in env key %s", k)
	}

	// Structural caller-census: MintGitHubAppExtraReadToken must only be
	// referenced in its definition file, the HTTP refresh-token handler, and
	// github_credential.go (opted in only by Hub-side gh:// skill resolution)
	// so no launch/env/file delivery path can silently start calling it.
	// pkgmove:scan-covers guardScanSubdirs
	// scanned through guardScanSubdirs; guards MintGitHubAppExtraReadToken production callers.
	entries, err := readGuardScanDirs(".")
	require.NoError(t, err)
	allowedCallFiles := map[string]bool{
		"handlers_github_extra_repos.go": true,
		"handlers_agent_messaging.go":    true,
		"github_credential.go":           true,
	}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		data, readErr := os.ReadFile(filepath.Join(".", name))
		require.NoError(t, readErr)
		if strings.Contains(string(data), "MintGitHubAppExtraReadToken") {
			assert.True(t, allowedCallFiles[name],
				"unexpected production reference to MintGitHubAppExtraReadToken in %s (extra-read tokens are HTTP-only)", name)
		}
	}
}

func TestGitHubExtraRepos_RefreshTokenScope(t *testing.T) {
	f := setupExtraReposFixture(t, nil)
	setGitHubExtraReposExperiment(t, f.srv, true)
	ctx := context.Background()

	emptyVer := store.HashGitHubExtraRepos(nil)
	rec := doRequestAsUser(t, f.srv, f.projectAdmin, http.MethodPut,
		"/api/v1/projects/"+f.project.ID+"/github-extra-repos",
		map[string]any{
			"repos":            []string{"acme/lib-a"},
			"expected_version": emptyVer,
		})
	require.Equal(t, http.StatusOK, rec.Code)

	agent := &store.Agent{
		ID:        tid("er-refresh-agent"),
		Slug:      tid("er-refresh-agent"),
		Name:      "er-refresh-agent",
		ProjectID: f.project.ID,
		OwnerID:   f.projectAdmin.ID,
	}
	require.NoError(t, f.st.CreateAgent(ctx, agent))

	agentToken := f.srv.generateRecordedAgentToken(t,
		agent.ID, f.project.ID, []AgentTokenScope{ScopeAgentTokenRefresh}, nil,
	)

	endpoint := "/api/v1/agents/" + agent.ID + "/refresh-token"

	// 1. No body -> primary token response byte-identical (no purpose, no repos).
	rec = doRequestWithAgentToken(t, f.srv, http.MethodPost, endpoint, nil, agentToken)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var primaryResp map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &primaryResp))
	assert.Contains(t, primaryResp, "token")
	assert.Contains(t, primaryResp, "expires_at")
	assert.NotContains(t, primaryResp, "purpose")
	assert.NotContains(t, primaryResp, "repos")

	// 2. extra_read scope for configured extra repo -> 200 with purpose + repos.
	rec = doRequestWithAgentToken(t, f.srv, http.MethodPost, endpoint, map[string]any{
		"scope": map[string]any{
			"purpose": "extra_read",
			"repo":    "ACME/LIB-A",
		},
	}, agentToken)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var extraResp struct {
		Token     string   `json:"token"`
		ExpiresAt string   `json:"expires_at"`
		Purpose   string   `json:"purpose"`
		Repos     []string `json:"repos"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &extraResp))
	assert.NotEmpty(t, extraResp.Token)
	assert.NotEmpty(t, extraResp.ExpiresAt)
	assert.Equal(t, "extra_read", extraResp.Purpose)
	assert.Equal(t, []string{"acme/lib-a"}, extraResp.Repos)

	// 3. extra_read scope for unconfigured repo -> 404 {"error": "not_extra_repo"}.
	rec = doRequestWithAgentToken(t, f.srv, http.MethodPost, endpoint, map[string]any{
		"scope": map[string]any{
			"purpose": "extra_read",
			"repo":    "acme/lib-b",
		},
	}, agentToken)
	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Contains(t, rec.Body.String(), ErrCodeNotExtraRepo)

	// 4. Unknown purpose -> 400.
	rec = doRequestWithAgentToken(t, f.srv, http.MethodPost, endpoint, map[string]any{
		"scope": map[string]any{
			"purpose": "write_all",
			"repo":    "acme/lib-a",
		},
	}, agentToken)
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	// 4b. Repo configured in store but filtered out at mint time (owner_mismatch)
	// while another extra repo IS valid -> mint succeeds for acme/lib-a, but the
	// refresh handler's repo-matched re-check must still return 404 not_extra_repo.
	curProj, err := f.st.GetProject(ctx, f.project.ID)
	require.NoError(t, err)
	now := time.Now().UTC().Truncate(time.Microsecond)
	_, err = f.st.UpdateProjectGitHubExtraRepos(ctx, f.project.ID, store.HashGitHubExtraRepos(curProj.GitHubExtraRepos), []store.GitHubExtraRepo{
		{Repo: "acme/lib-a", AddedBy: f.projectAdmin.ID, AddedAt: now},
		{Repo: "otherorg/bad", AddedBy: f.projectAdmin.ID, AddedAt: now},
	})
	require.NoError(t, err)
	f.srv.githubTokenCache.invalidateProject(f.project.ID)

	rec = doRequestWithAgentToken(t, f.srv, http.MethodPost, endpoint, map[string]any{
		"scope": map[string]any{
			"purpose": "extra_read",
			"repo":    "otherorg/bad",
		},
	}, agentToken)
	assert.Equal(t, http.StatusNotFound, rec.Code, "repo filtered out at mint time must return 404 not_extra_repo")
	assert.Contains(t, rec.Body.String(), ErrCodeNotExtraRepo)

	// 5. Policy off -> 404 not_extra_repo.
	f.srv.mu.Lock()
	f.srv.config.GitHubAppConfig.ExtraReposPolicy = config.GitHubExtraReposPolicyOff
	f.srv.mu.Unlock()

	rec = doRequestWithAgentToken(t, f.srv, http.MethodPost, endpoint, map[string]any{
		"scope": map[string]any{
			"purpose": "extra_read",
			"repo":    "acme/lib-a",
		},
	}, agentToken)
	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Contains(t, rec.Body.String(), ErrCodeNotExtraRepo)
}

func TestGitHubExtraRepos_ReadModelStatusesWebhookHookAuditAndAdminReport(t *testing.T) {
	f := setupExtraReposFixture(t, nil)
	setGitHubExtraReposExperiment(t, f.srv, true)
	ctx := context.Background()

	emptyVer := store.HashGitHubExtraRepos(nil)
	path := "/api/v1/projects/" + f.project.ID + "/github-extra-repos"

	// Add two extra repos via PUT.
	rec := doRequestAsUser(t, f.srv, f.projectAdmin, http.MethodPut, path, map[string]any{
		"repos":            []string{"acme/lib-a", "acme/lib-b"},
		"expected_version": emptyVer,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	// Wait briefly for async emitMutationAudit and verify audit record.
	var auditFound bool
	for i := 0; i < 30; i++ {
		recs, _, err := f.st.ListMutationAudits(ctx, store.MutationAuditFilter{
			MutationType: mutationTypeProjectGitHubExtraReposUpdate,
			TargetID:     f.project.ID,
		})
		require.NoError(t, err)
		if len(recs) > 0 {
			auditFound = true
			assert.Equal(t, f.projectAdmin.ID, recs[0].ActorPrincipalID)
			assert.Contains(t, recs[0].AfterSummary, "acme/lib-a")
			assert.NotContains(t, recs[0].AfterSummary, "ghs_")
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	assert.True(t, auditFound, "expected project.github_extra_repos.update audit record")

	// Admin association report includes extra_repos_count == 2.
	_, _, byID := getAssociationReport(t, f.srv, "?refresh=true")
	entry, ok := byID[f.project.ID]
	require.True(t, ok)
	assert.Equal(t, 2, entry.ExtraReposCount)

	// Simulate installation_repositories.removed webhook removing acme/lib-b
	// (primary repo acme/primary is NOT removed).
	removedPayload, err := json.Marshal(map[string]any{
		"action":       "removed",
		"installation": map[string]any{"id": f.instID},
		"repositories_removed": []map[string]any{
			{"id": 99, "full_name": "acme/lib-b", "name": "lib-b"},
		},
	})
	require.NoError(t, err)
	require.NoError(t, f.srv.processInstallationRepositoriesWebhook(ctx, removedPayload))

	// Entry is flagged (not deleted) and read-model shows removed_from_installation.
	proj, err := f.st.GetProject(ctx, f.project.ID)
	require.NoError(t, err)
	require.Len(t, proj.GitHubExtraRepos, 2)
	assert.Nil(t, proj.GitHubExtraRepos[0].RemovedFromInstallationAt)
	assert.NotNil(t, proj.GitHubExtraRepos[1].RemovedFromInstallationAt)

	rec = doRequestAsUser(t, f.srv, f.projectAdmin, http.MethodGet, "/api/v1/projects/"+f.project.ID+"/github", nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var ghResp ProjectGitHubResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &ghResp))
	require.NotNil(t, ghResp.ExtraRepos)
	require.Len(t, ghResp.ExtraRepos.Repos, 2)
	assert.Equal(t, extraRepoStatusOK, ghResp.ExtraRepos.Repos[0].Status)
	assert.Equal(t, extraRepoStatusRemovedFromInstallation, ghResp.ExtraRepos.Repos[1].Status)

	// Mint skips flagged repo and mints only for acme/lib-a.
	_, _, mintedRepos, err := f.srv.MintGitHubAppExtraReadToken(ctx, proj)
	require.NoError(t, err)
	assert.Equal(t, []string{"acme/lib-a"}, mintedRepos)

	// Simulate installation_repositories.added re-adding acme/lib-b -> flag cleared.
	addedPayload, err := json.Marshal(map[string]any{
		"action":       "added",
		"installation": map[string]any{"id": f.instID},
		"repositories_added": []map[string]any{
			{"id": 99, "full_name": "acme/lib-b", "name": "lib-b"},
		},
	})
	require.NoError(t, err)
	require.NoError(t, f.srv.processInstallationRepositoriesWebhook(ctx, addedPayload))

	proj, err = f.st.GetProject(ctx, f.project.ID)
	require.NoError(t, err)
	assert.Nil(t, proj.GitHubExtraRepos[1].RemovedFromInstallationAt)

	// Also verify owner_mismatch and not_in_installation statuses directly via store.
	now := time.Now().UTC().Truncate(time.Microsecond)
	_, err = f.st.UpdateProjectGitHubExtraRepos(ctx, f.project.ID, store.HashGitHubExtraRepos(proj.GitHubExtraRepos), []store.GitHubExtraRepo{
		{Repo: "other/repo", AddedBy: f.hubAdmin.ID, AddedAt: now},
		{Repo: "acme/missing-from-inst", AddedBy: f.hubAdmin.ID, AddedAt: now},
	})
	require.NoError(t, err)

	rec = doRequestAsUser(t, f.srv, f.projectAdmin, http.MethodGet, "/api/v1/projects/"+f.project.ID+"/github", nil)
	require.Equal(t, http.StatusOK, rec.Code)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &ghResp))
	require.NotNil(t, ghResp.ExtraRepos)
	require.Len(t, ghResp.ExtraRepos.Repos, 2)
	assert.Equal(t, extraRepoStatusOwnerMismatch, ghResp.ExtraRepos.Repos[0].Status)
	assert.Equal(t, extraRepoStatusNotInInstallation, ghResp.ExtraRepos.Repos[1].Status)

	// DELETE clears the list.
	rec = doRequestAsUser(t, f.srv, f.projectAdmin, http.MethodDelete, path, bytes.NewReader(nil))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	proj, err = f.st.GetProject(ctx, f.project.ID)
	require.NoError(t, err)
	assert.Empty(t, proj.GitHubExtraRepos)
}

// TestGitHubExtraRepos_R2Guards_AppGrantAndStatusIsolation pins the three
// credential-path guards identified in R2:
//  1. App grant without contents: fails closed with ErrCodePermissionDenied,
//     no GitHub mint, stored GitHubAppStatus unchanged (and contents-only grant
//     mints strictly {"contents":"read"}).
//  2. Successful extra-read mint on a project whose status is error: stored
//     GitHubAppStatus remains unchanged.
//  3. Association refusal on the extra-read path: returns error, makes no
//     GitHub mint, leaves stored GitHubAppStatus unchanged, and refresh-token
//     does not return 200.
func TestGitHubExtraRepos_R2Guards_AppGrantAndStatusIsolation(t *testing.T) {
	t.Run("app grant without contents fails closed with zero mints", func(t *testing.T) {
		f := setupExtraReposFixture(t, map[string]string{
			"metadata": "read",
			"issues":   "write",
		})
		setGitHubExtraReposExperiment(t, f.srv, true)
		ctx := context.Background()

		now := time.Now().UTC().Truncate(time.Microsecond)
		_, err := f.st.UpdateProjectGitHubExtraRepos(ctx, f.project.ID, store.HashGitHubExtraRepos(nil), []store.GitHubExtraRepo{
			{Repo: "acme/lib-a", AddedBy: f.projectAdmin.ID, AddedAt: now},
		})
		require.NoError(t, err)

		initialStatus := &store.GitHubAppProjectStatus{
			State:       store.GitHubAppStateOK,
			LastChecked: now,
		}
		require.NoError(t, f.st.UpdateProjectGitHubAppStatus(ctx, f.project.ID, initialStatus))

		proj, err := f.st.GetProject(ctx, f.project.ID)
		require.NoError(t, err)

		_, _, _, err = f.srv.MintGitHubAppExtraReadToken(ctx, proj)
		require.Error(t, err)
		var mintErr *githubapp.TokenMintError
		require.ErrorAs(t, err, &mintErr)
		assert.Equal(t, githubapp.ErrCodePermissionDenied, mintErr.ErrorCode)
		assert.Equal(t, 0, f.fakeGH.mintCount(), "missing contents grant must fail closed without contacting GitHub")

		after, err := f.st.GetProject(ctx, f.project.ID)
		require.NoError(t, err)
		require.NotNil(t, after.GitHubAppStatus)
		assert.Equal(t, store.GitHubAppStateOK, after.GitHubAppStatus.State)
	})

	t.Run("app grant with contents only omits metadata", func(t *testing.T) {
		f := setupExtraReposFixture(t, map[string]string{
			"contents": "read",
		})
		setGitHubExtraReposExperiment(t, f.srv, true)
		ctx := context.Background()

		now := time.Now().UTC().Truncate(time.Microsecond)
		_, err := f.st.UpdateProjectGitHubExtraRepos(ctx, f.project.ID, store.HashGitHubExtraRepos(nil), []store.GitHubExtraRepo{
			{Repo: "acme/lib-a", AddedBy: f.projectAdmin.ID, AddedAt: now},
		})
		require.NoError(t, err)

		proj, err := f.st.GetProject(ctx, f.project.ID)
		require.NoError(t, err)

		tok, _, _, err := f.srv.MintGitHubAppExtraReadToken(ctx, proj)
		require.NoError(t, err)
		assert.NotEmpty(t, tok)
		assert.Equal(t, map[string]string{"contents": "read"}, f.fakeGH.lastMint().Permissions)
	})

	t.Run("successful extra-read mint leaves error GitHubAppStatus unchanged", func(t *testing.T) {
		f := setupExtraReposFixture(t, nil)
		setGitHubExtraReposExperiment(t, f.srv, true)
		ctx := context.Background()

		now := time.Now().UTC().Truncate(time.Microsecond)
		_, err := f.st.UpdateProjectGitHubExtraRepos(ctx, f.project.ID, store.HashGitHubExtraRepos(nil), []store.GitHubExtraRepo{
			{Repo: "acme/lib-a", AddedBy: f.projectAdmin.ID, AddedAt: now},
		})
		require.NoError(t, err)

		errStatus := &store.GitHubAppProjectStatus{
			State:        store.GitHubAppStateError,
			ErrorCode:    githubapp.ErrCodeRepoNotAccessible,
			ErrorMessage: "Primary repo removed",
			LastChecked:  now,
			LastError:    &now,
		}
		require.NoError(t, f.st.UpdateProjectGitHubAppStatus(ctx, f.project.ID, errStatus))
		f.srv.githubTokenCache.invalidateProject(f.project.ID)

		proj, err := f.st.GetProject(ctx, f.project.ID)
		require.NoError(t, err)

		tok, _, _, err := f.srv.MintGitHubAppExtraReadToken(ctx, proj)
		require.NoError(t, err)
		assert.NotEmpty(t, tok)

		after, err := f.st.GetProject(ctx, f.project.ID)
		require.NoError(t, err)
		require.NotNil(t, after.GitHubAppStatus)
		assert.Equal(t, store.GitHubAppStateError, after.GitHubAppStatus.State,
			"successful extra-read mint must not overwrite project error status with ok")
		assert.Equal(t, githubapp.ErrCodeRepoNotAccessible, after.GitHubAppStatus.ErrorCode)
	})

	t.Run("association refusal on extra-read path makes zero mints and preserves status", func(t *testing.T) {
		f := setupExtraReposFixture(t, nil)
		setGitHubExtraReposExperiment(t, f.srv, true)
		ctx := context.Background()

		now := time.Now().UTC().Truncate(time.Microsecond)
		_, err := f.st.UpdateProjectGitHubExtraRepos(ctx, f.project.ID, store.HashGitHubExtraRepos(nil), []store.GitHubExtraRepo{
			{Repo: "acme/lib-a", AddedBy: f.projectAdmin.ID, AddedAt: now},
		})
		require.NoError(t, err)

		okStatus := &store.GitHubAppProjectStatus{
			State:       store.GitHubAppStateOK,
			LastChecked: now,
		}
		require.NoError(t, f.st.UpdateProjectGitHubAppStatus(ctx, f.project.ID, okStatus))

		// Remove the admin binding annotation so authorizeGitHubAppAssociation refuses.
		proj, err := f.st.GetProject(ctx, f.project.ID)
		require.NoError(t, err)
		proj.Annotations = map[string]string{}
		require.NoError(t, f.st.UpdateProject(ctx, proj))
		f.srv.invalidateGitHubAssociation(f.project.ID)

		proj, err = f.st.GetProject(ctx, f.project.ID)
		require.NoError(t, err)

		_, _, _, err = f.srv.MintGitHubAppExtraReadToken(ctx, proj)
		require.Error(t, err)
		assert.Equal(t, 0, f.fakeGH.mintCount(), "association refusal must never contact GitHub")

		after, err := f.st.GetProject(ctx, f.project.ID)
		require.NoError(t, err)
		require.NotNil(t, after.GitHubAppStatus)
		assert.Equal(t, store.GitHubAppStateOK, after.GitHubAppStatus.State,
			"association refusal on extra-read path must not mutate project.GitHubAppStatus")

		// Also verify refresh-token with extra_read does not return 200.
		agent := &store.Agent{
			ID:        tid("er-refused-agent"),
			Slug:      tid("er-refused-agent"),
			Name:      "er-refused-agent",
			ProjectID: f.project.ID,
			OwnerID:   f.projectAdmin.ID,
		}
		require.NoError(t, f.st.CreateAgent(ctx, agent))
		agentToken := f.srv.generateRecordedAgentToken(t,
			agent.ID, f.project.ID, []AgentTokenScope{ScopeAgentTokenRefresh}, nil,
		)
		rec := doRequestWithAgentToken(t, f.srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/refresh-token", map[string]any{
			"scope": map[string]any{
				"purpose": "extra_read",
				"repo":    "acme/lib-a",
			},
		}, agentToken)
		assert.NotEqual(t, http.StatusOK, rec.Code)
	})
}

// TestGitHubExtraRepos_ScopedTokens pins bearer-token boundary and selector
// enforcement for PUT and DELETE /api/v1/projects/{id}/github-extra-repos
// across project_admin and hub_admin policies.
func TestGitHubExtraRepos_ScopedTokens(t *testing.T) {
	f := setupExtraReposFixture(t, nil)
	setGitHubExtraReposExperiment(t, f.srv, true)
	ctx := context.Background()

	otherProj := &store.Project{
		ID:        tid("er-other-proj"),
		Name:      "Other Project",
		Slug:      tid("er-other-proj"),
		CreatedBy: f.hubAdmin.ID,
		OwnerID:   f.hubAdmin.ID,
		Created:   time.Now(),
		Updated:   time.Now(),
	}
	require.NoError(t, f.st.CreateProject(ctx, otherProj))
	if rd, err := f.st.GetRoleDefinitionByName(ctx, store.ProjectRoleAdmin, store.RoleScopeProject); err == nil && rd != nil {
		_, err = f.st.CreateRoleBinding(ctx, &store.RoleBinding{
			RoleDefinitionID: rd.ID,
			PrincipalType:    store.RoleBindingPrincipalUser,
			PrincipalID:      f.projectAdmin.ID,
			ScopeType:        store.RoleScopeProject,
			ScopeID:          otherProj.ID,
			CreatedBy:        f.hubAdmin.ID,
			CreatedAt:        time.Now(),
		})
		require.NoError(t, err)
	}

	mintProj := func(userID, targetProjID string, scopes ...string) string {
		key, _, err := f.srv.uatService.CreateTokenWithParams(rs4MintContext(userID), CreateTokenParams{
			UserID: userID, Name: "er-proj-" + tid("tok"), Boundary: projectBoundary(targetProjID), Scopes: scopes,
		})
		require.NoError(t, err)
		return key
	}
	mintHub := func(userID string, scopes ...string) string {
		key, _, err := f.srv.uatService.CreateTokenWithParams(rs4MintContext(userID), CreateTokenParams{
			UserID: userID, Name: "er-hub-" + tid("tok"), Boundary: hubBoundary(), Scopes: scopes,
		})
		require.NoError(t, err)
		return key
	}

	path := "/api/v1/projects/" + f.project.ID + "/github-extra-repos"
	emptyVer := store.HashGitHubExtraRepos(nil)

	projReadOnly := mintProj(f.projectAdmin.ID, f.project.ID, "project:read")
	projUpdate := mintProj(f.projectAdmin.ID, f.project.ID, "project:update")
	otherProjUpdate := mintProj(f.projectAdmin.ID, otherProj.ID, "project:update")
	hubUpdate := mintHub(f.hubAdmin.ID, "project:update")
	hubUpdateWithGH := mintHub(f.hubAdmin.ID, "project:update", "hub_github_app:update")

	// Under project_admin policy:
	// - project:read only -> 403
	// - other project boundary -> 403
	// - project:update on target project -> 200 (PUT and DELETE)
	// - hub boundary with project:update -> 200
	rec := doRequestWithToken(t, f.srv, projReadOnly, http.MethodPut, path, map[string]any{
		"repos": []string{"acme/lib-a"}, "expected_version": emptyVer,
	})
	assert.Equal(t, http.StatusForbidden, rec.Code)

	rec = doRequestWithToken(t, f.srv, otherProjUpdate, http.MethodPut, path, map[string]any{
		"repos": []string{"acme/lib-a"}, "expected_version": emptyVer,
	})
	assert.Equal(t, http.StatusForbidden, rec.Code)

	rec = doRequestWithToken(t, f.srv, projUpdate, http.MethodPut, path, map[string]any{
		"repos": []string{"acme/lib-a"}, "expected_version": emptyVer,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	rec = doRequestWithToken(t, f.srv, projReadOnly, http.MethodDelete, path, nil)
	assert.Equal(t, http.StatusForbidden, rec.Code)

	rec = doRequestWithToken(t, f.srv, projUpdate, http.MethodDelete, path, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	// Under hub_admin policy:
	// - project-boundary UAT with project:update -> 403 (lacks hub.github_app.update)
	// - hub-boundary UAT with project:update only -> 403 (lacks hub_github_app:update)
	// - hub-boundary UAT with project:update + hub_github_app:update -> 200
	f.srv.mu.Lock()
	f.srv.config.GitHubAppConfig.ExtraReposPolicy = config.GitHubExtraReposPolicyHubAdmin
	f.srv.mu.Unlock()

	rec = doRequestWithToken(t, f.srv, projUpdate, http.MethodPut, path, map[string]any{
		"repos": []string{"acme/lib-a"}, "expected_version": emptyVer,
	})
	assert.Equal(t, http.StatusForbidden, rec.Code)

	rec = doRequestWithToken(t, f.srv, hubUpdate, http.MethodPut, path, map[string]any{
		"repos": []string{"acme/lib-a"}, "expected_version": emptyVer,
	})
	assert.Equal(t, http.StatusForbidden, rec.Code)

	rec = doRequestWithToken(t, f.srv, hubUpdateWithGH, http.MethodPut, path, map[string]any{
		"repos": []string{"acme/lib-a"}, "expected_version": emptyVer,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
}

// TestGitHubExtraRepos_CreatorProofEnforcement verifies Option A security
// enforcement: for creator-basis associations (creator_pull / creator_push),
// extra read-only repositories are limited to repos the project creator can
// read via their own GitHub token, while admin_binding projects keep their
// existing behaviour.
func TestGitHubExtraRepos_CreatorProofEnforcement(t *testing.T) {
	f := setupExtraReposFixture(t, nil)
	setGitHubExtraReposExperiment(t, f.srv, true)
	ctx := context.Background()

	// Configure a local secret backend so githubCreatorRepoAccess can resolve
	// the creator's user-scope GITHUB_TOKEN.
	f.srv.SetSecretBackend(secret.NewLocalBackend(f.st, "test-hub-id", "test-secret"))

	creator := &store.User{
		ID:          tid("er-creator"),
		Email:       "er-creator@example.com",
		DisplayName: "Creator Member",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
	}
	require.NoError(t, f.st.CreateUser(ctx, creator))
	require.NoError(t, f.st.CreateSecret(ctx, &store.Secret{
		ID:             tid("er-creator-gh-tok"),
		Key:            "GITHUB_TOKEN",
		EncryptedValue: "ghp_creator_token",
		SecretType:     store.SecretTypeEnvironment,
		Target:         "GITHUB_TOKEN",
		Scope:          store.ScopeUser,
		ScopeID:        creator.ID,
	}))

	// Create a creator-proof project (NO admin binding) whose primary repo is
	// acme/primary (e.g., public repo where creator has pull only -> creator_pull).
	creatorProj := &store.Project{
		ID:                   tid("er-creator-proj"),
		Name:                 "Creator Proof Project",
		Slug:                 tid("er-creator-proj"),
		GitRemote:            f.fakeGH.srv.URL + "/acme/primary",
		GitHubInstallationID: &f.instID,
		CreatedBy:            creator.ID,
		OwnerID:              creator.ID,
		Created:              time.Now(),
		Updated:              time.Now(),
	}
	require.NoError(t, f.st.CreateProject(ctx, creatorProj))
	if rd, err := f.st.GetRoleDefinitionByName(ctx, store.ProjectRoleAdmin, store.RoleScopeProject); err == nil && rd != nil {
		_, err = f.st.CreateRoleBinding(ctx, &store.RoleBinding{
			RoleDefinitionID: rd.ID,
			PrincipalType:    store.RoleBindingPrincipalUser,
			PrincipalID:      creator.ID,
			ScopeType:        store.RoleScopeProject,
			ScopeID:          creatorProj.ID,
			CreatedBy:        creator.ID,
			CreatedAt:        time.Now(),
		})
		require.NoError(t, err)
	}

	// Track per-repo creator access checks to verify caching and no-call-per-read.
	type repoResult struct {
		access githubapp.RepoAccess
		err    error
	}
	var checkMu sync.Mutex
	repoResults := map[string]repoResult{
		"acme/primary":        {access: githubapp.RepoAccess{Pull: true}}, // creator_pull basis
		"acme/lib-a":          {access: githubapp.RepoAccess{Pull: true}},
		"acme/lib-b":          {err: errors.New("github 503 service unavailable")}, // inconclusive
		"acme/skills-private": {err: githubapp.ErrRepoAccessDenied},                // definitive denial
	}
	checkCounts := map[string]int{}
	f.srv.githubRepoAccessCheck = func(_ context.Context, _, _, owner, repo string) (githubapp.RepoAccess, error) {
		key := strings.ToLower(owner + "/" + repo)
		checkMu.Lock()
		checkCounts[key]++
		res, ok := repoResults[key]
		checkMu.Unlock()
		if !ok {
			return githubapp.RepoAccess{}, githubapp.ErrRepoAccessDenied
		}
		return res.access, res.err
	}
	getCheckCount := func(repo string) int {
		checkMu.Lock()
		defer checkMu.Unlock()
		return checkCounts[strings.ToLower(repo)]
	}

	// Create an agent in creatorProj to exercise POST /refresh-token extra_read.
	ag := &store.Agent{
		ID:        tid("er-creator-agent"),
		Slug:      tid("er-creator-agent"),
		Name:      "er-creator-agent",
		ProjectID: creatorProj.ID,
		OwnerID:   creator.ID,
		CreatedBy: creator.ID,
	}
	require.NoError(t, f.st.CreateAgent(ctx, ag))
	agentToken := f.srv.generateRecordedAgentToken(t, ag.ID, creatorProj.ID, []AgentTokenScope{ScopeAgentTokenRefresh}, nil)

	putPath := "/api/v1/projects/" + creatorProj.ID + "/github-extra-repos"
	refreshPath := "/api/v1/agents/" + ag.ID + "/refresh-token"
	emptyVer := store.HashGitHubExtraRepos(nil)

	// 1. PUT 422 on definitive denial (creator_no_access).
	rec := doRequestAsUser(t, f.srv, creator, http.MethodPut, putPath, map[string]any{
		"repos":            []string{"acme/skills-private"},
		"expected_version": emptyVer,
	})
	assert.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), ErrCodeCreatorNoAccess)

	// 2. Full attack chain refused: even if acme/skills-private is present in
	// storage (e.g., creator's access was revoked after save), creator_pull on
	// public primary MUST NOT mint for acme/skills-private, and refresh-token
	// must return 404 not_extra_repo with 0 GitHub mints.
	_, err := f.st.UpdateProjectGitHubExtraRepos(ctx, creatorProj.ID, emptyVer, []store.GitHubExtraRepo{
		{Repo: "acme/skills-private", AddedBy: creator.ID, AddedAt: time.Now().UTC()},
	})
	require.NoError(t, err)
	reloaded, err := f.st.GetProject(ctx, creatorProj.ID)
	require.NoError(t, err)

	mintsBefore := f.fakeGH.mintCount()
	_, _, _, mintErr := f.srv.MintGitHubAppExtraReadToken(ctx, reloaded)
	assert.ErrorIs(t, mintErr, ErrNoExtraRepos)
	assert.Equal(t, mintsBefore, f.fakeGH.mintCount(), "denied extra repo must trigger 0 GitHub mints")

	refRec := doRequestWithToken(t, f.srv, agentToken, http.MethodPost, refreshPath, map[string]any{
		"scope": map[string]string{"purpose": "extra_read", "repo": "acme/skills-private"},
	})
	assert.Equal(t, http.StatusNotFound, refRec.Code, refRec.Body.String())
	assert.Contains(t, refRec.Body.String(), ErrCodeNotExtraRepo)
	assert.Equal(t, mintsBefore, f.fakeGH.mintCount())

	// 3. Inconclusive check: PUT allows save (200), but mint still fails closed
	// and excludes the inconclusive repo.
	rec = doRequestAsUser(t, f.srv, creator, http.MethodPut, putPath, map[string]any{
		"repos":            []string{"acme/lib-b"},
		"expected_version": store.HashGitHubExtraRepos(reloaded.GitHubExtraRepos),
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	reloaded, err = f.st.GetProject(ctx, creatorProj.ID)
	require.NoError(t, err)

	_, _, _, mintErr = f.srv.MintGitHubAppExtraReadToken(ctx, reloaded)
	assert.ErrorIs(t, mintErr, ErrNoExtraRepos, "inconclusive creator check must exclude repo at mint time")
	assert.Equal(t, mintsBefore, f.fakeGH.mintCount())

	// 4. Mixed list (readable acme/lib-a + unreadable acme/skills-private +
	// inconclusive acme/lib-b): mint includes ONLY acme/lib-a; refresh-token
	// serves acme/lib-a (200) and refuses acme/skills-private (404 not_extra_repo).
	_, err = f.st.UpdateProjectGitHubExtraRepos(ctx, creatorProj.ID, store.HashGitHubExtraRepos(reloaded.GitHubExtraRepos), []store.GitHubExtraRepo{
		{Repo: "acme/lib-a", AddedBy: creator.ID, AddedAt: time.Now().UTC()},
		{Repo: "acme/lib-b", AddedBy: creator.ID, AddedAt: time.Now().UTC()},
		{Repo: "acme/skills-private", AddedBy: creator.ID, AddedAt: time.Now().UTC()},
	})
	require.NoError(t, err)
	reloaded, err = f.st.GetProject(ctx, creatorProj.ID)
	require.NoError(t, err)

	tok, _, repos, err := f.srv.MintGitHubAppExtraReadToken(ctx, reloaded)
	require.NoError(t, err)
	assert.NotEmpty(t, tok)
	assert.Equal(t, []string{"acme/lib-a"}, repos)
	assert.Equal(t, []string{"lib-a"}, f.fakeGH.lastMint().Repos)

	// Refresh-token for readable acme/lib-a succeeds.
	refRec = doRequestWithToken(t, f.srv, agentToken, http.MethodPost, refreshPath, map[string]any{
		"scope": map[string]string{"purpose": "extra_read", "repo": "acme/lib-a"},
	})
	require.Equal(t, http.StatusOK, refRec.Code, refRec.Body.String())

	// Refresh-token for excluded acme/skills-private is refused with 404 not_extra_repo.
	refRec = doRequestWithToken(t, f.srv, agentToken, http.MethodPost, refreshPath, map[string]any{
		"scope": map[string]string{"purpose": "extra_read", "repo": "acme/skills-private"},
	})
	assert.Equal(t, http.StatusNotFound, refRec.Code, refRec.Body.String())
	assert.Contains(t, refRec.Body.String(), ErrCodeNotExtraRepo)

	// 5. GitHub call counts bounded: per-repo cache prevents repeat calls across
	// mints (even after token cache invalidation), and GET /github makes 0 calls
	// for extra repos.
	libACallsAfterFirstMint := getCheckCount("acme/lib-a")
	assert.Equal(t, 1, libACallsAfterFirstMint, "acme/lib-a access check should be called once and cached")

	f.srv.githubTokenCache.invalidateProject(creatorProj.ID)
	_, _, repos2, err := f.srv.MintGitHubAppExtraReadToken(ctx, reloaded)
	require.NoError(t, err)
	assert.Equal(t, []string{"acme/lib-a"}, repos2)
	assert.Equal(t, libACallsAfterFirstMint, getCheckCount("acme/lib-a"), "second mint must reuse githubAccessCache for acme/lib-a")

	privCallsBeforeGet := getCheckCount("acme/skills-private")
	getRec := doRequestAsUser(t, f.srv, creator, http.MethodGet, "/api/v1/projects/"+creatorProj.ID+"/github", nil)
	require.Equal(t, http.StatusOK, getRec.Code)
	assert.Equal(t, libACallsAfterFirstMint, getCheckCount("acme/lib-a"), "GET /github must not trigger extra-repo access checks")
	assert.Equal(t, privCallsBeforeGet, getCheckCount("acme/skills-private"), "GET /github must not trigger extra-repo access checks for denied repos")

	var ghResp ProjectGitHubResponse
	require.NoError(t, json.Unmarshal(getRec.Body.Bytes(), &ghResp))
	require.NotNil(t, ghResp.ExtraRepos)
	statusByRepo := make(map[string]string, len(ghResp.ExtraRepos.Repos))
	for _, entry := range ghResp.ExtraRepos.Repos {
		statusByRepo[entry.Repo] = entry.Status
	}
	assert.Equal(t, extraRepoStatusOK, statusByRepo["acme/lib-a"], "cached readable repo should show ok")
	assert.Equal(t, extraRepoStatusCreatorNoAccess, statusByRepo["acme/skills-private"], "cached creator denial should surface as creator_no_access without a GitHub call")
	assert.Equal(t, extraRepoStatusOK, statusByRepo["acme/lib-b"], "uncached repo should fall back to existing ok status without a GitHub call")

	// 6. admin_binding keeps current behaviour: no creator check on PUT or mint,
	// even for acme/skills-private.
	adminPath := "/api/v1/projects/" + f.project.ID + "/github-extra-repos"
	privCallsBeforeAdmin := getCheckCount("acme/skills-private")
	rec = doRequestAsUser(t, f.srv, f.projectAdmin, http.MethodPut, adminPath, map[string]any{
		"repos":            []string{"acme/skills-private"},
		"expected_version": emptyVer,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	adminProj, err := f.st.GetProject(ctx, f.project.ID)
	require.NoError(t, err)
	adminTok, _, adminRepos, err := f.srv.MintGitHubAppExtraReadToken(ctx, adminProj)
	require.NoError(t, err)
	assert.NotEmpty(t, adminTok)
	assert.Equal(t, []string{"acme/skills-private"}, adminRepos)
	assert.Equal(t, privCallsBeforeAdmin, getCheckCount("acme/skills-private"), "admin_binding must not invoke creator repo access checks")
}

// TestGitHubExtraRepos_SkillResolution verifies M3.2 hub-side gh:// skill
// resolution:
//   - a gh://owner/sibling skill on a project where sibling is a valid extra
//     repo resolves with the extra-read token (read-only perms);
//   - primary repo still uses the primary token;
//   - non-extra repo, experiment off, policy off, and creator-proof association
//     where creator lacks access all behave as before or refuse as the mint does;
//   - githubCredential without AllowExtraRepos (template/import callers) does
//     not receive the extra-read token;
//   - no token appears in logs or audit records.
func TestGitHubExtraRepos_SkillResolution(t *testing.T) {
	f := setupExtraReposFixture(t, nil)
	setGitHubExtraReposExperiment(t, f.srv, true)
	ctx := context.Background()

	const shaMain = "1111111111111111111111111111111111111111"

	var (
		ghMu       sync.Mutex
		mints      []extraReposMintRecord
		mintSeq    int
		validToks  = map[string]map[string]bool{} // token -> set of lowercase bare repo names
		seenAuthBy = map[string][]string{}        // "owner/repo" -> list of Authorization headers
	)

	mux := http.NewServeMux()
	mux.HandleFunc("/app", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":   1,
			"slug": "test-extra-skill-bot",
			"permissions": map[string]string{
				"contents":      "write",
				"pull_requests": "write",
				"metadata":      "read",
			},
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
		ghMu.Lock()
		mintSeq++
		tok := fmt.Sprintf("ghs_skill_m32_tok_%d", mintSeq)
		repoSet := map[string]bool{}
		for _, rname := range body.Repositories {
			repoSet[strings.ToLower(rname)] = true
		}
		validToks[tok] = repoSet
		mints = append(mints, extraReposMintRecord{
			Repos:       append([]string(nil), body.Repositories...),
			Permissions: body.Permissions,
			Token:       tok,
		})
		ghMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"token":       tok,
			"expires_at":  time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
			"permissions": body.Permissions,
		})
	})
	mux.HandleFunc("/repos/", func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/repos/"), "/")
		if len(parts) < 4 {
			http.NotFound(w, r)
			return
		}
		owner, repo := parts[0], parts[1]
		slug := strings.ToLower(owner + "/" + repo)
		auth := r.Header.Get("Authorization")
		tok := strings.TrimPrefix(auth, "Bearer ")

		ghMu.Lock()
		seenAuthBy[slug] = append(seenAuthBy[slug], auth)
		allowed := strings.HasPrefix(auth, "Bearer ") && validToks[tok][strings.ToLower(repo)]
		ghMu.Unlock()

		if !allowed {
			http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
			return
		}
		if parts[2] == "commits" && parts[3] == "main" {
			w.Header().Set("ETag", `"etag-`+repo+`"`)
			_, _ = w.Write([]byte(shaMain))
			return
		}
		if parts[2] == "git" && parts[3] == "trees" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"sha":"tree1","truncated":false,"tree":[
				{"path":"SKILL.md","mode":"100644","type":"blob","sha":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","size":10}
			]}`))
			return
		}
		http.NotFound(w, r)
	})
	skillGH := httptest.NewServer(mux)
	t.Cleanup(skillGH.Close)

	entClient := enttest.NewClient(t)
	f.srv.ghResolutionStore = NewGitHubResolutionStore(entClient)
	wireFakeSkillGitHub(f.srv, skillGH.URL)
	f.srv.mu.Lock()
	f.srv.config.GitHubAppConfig.APIBaseURL = skillGH.URL
	f.srv.githubAppIdentity.reset()
	f.srv.mu.Unlock()
	newRemote := skillGH.URL + "/acme/primary"
	bindingJSON, err := json.Marshal(githubInstallationBinding{
		InstallationID: f.instID,
		Remote:         util.NormalizeGitRemote(newRemote),
		BoundBy:        f.hubAdmin.ID,
		BoundAt:        time.Now().UTC(),
	})
	require.NoError(t, err)
	f.project.GitRemote = newRemote
	f.project.Annotations = map[string]string{
		githubInstallationBindingAnnotation: string(bindingJSON),
	}
	require.NoError(t, f.st.UpdateProject(ctx, f.project))
	_, ok := f.srv.GitHubAppIdentity(ctx)
	require.True(t, ok)

	// Configure acme/skills-private as an extra repo on f.project (admin-bound).
	emptyVer := store.HashGitHubExtraRepos(nil)
	putRec := doRequestAsUser(t, f.srv, f.projectAdmin, http.MethodPut,
		"/api/v1/projects/"+f.project.ID+"/github-extra-repos",
		map[string]any{
			"repos":            []string{"acme/skills-private"},
			"expected_version": emptyVer,
		})
	require.Equal(t, http.StatusOK, putRec.Code, putRec.Body.String())

	// Register an agent in f.project so we can verify DownloadToken delivery
	// via POST /api/v1/skills/resolve (agent receives token; project user does not).
	ag := &store.Agent{
		ID:        tid("er-skill-agent"),
		Slug:      tid("er-skill-agent"),
		Name:      "er-skill-agent",
		ProjectID: f.project.ID,
		OwnerID:   f.projectAdmin.ID,
		CreatedBy: f.projectAdmin.ID,
	}
	require.NoError(t, f.st.CreateAgent(ctx, ag))
	agentToken := f.srv.generateRecordedAgentToken(t, ag.ID, f.project.ID, []AgentTokenScope{ScopeAgentTokenRefresh}, nil)

	logs := captureJSONSlog(t)

	// 1. Valid extra repo resolves with the extra-read token (read-only perms).
	resp, err := f.srv.resolveGitHubSkill(ctx, "gh://acme/skills-private/my-skill@main", f.project.ID, nil)
	require.NoError(t, err)
	require.NotEmpty(t, resp.DownloadToken)
	extraTok := resp.DownloadToken

	ghMu.Lock()
	require.Len(t, mints, 1, "expected exactly 1 mint for extra repo skill")
	assert.Equal(t, []string{"skills-private"}, mints[0].Repos)
	assert.Equal(t, map[string]string{"contents": "read", "metadata": "read"}, mints[0].Permissions)
	assert.Equal(t, extraTok, mints[0].Token)
	assert.Contains(t, seenAuthBy["acme/skills-private"], "Bearer "+extraTok)
	ghMu.Unlock()

	// HTTP /api/v1/skills/resolve: project agent gets DownloadToken; project viewer gets "" (no raw token).
	agentRec := doRequestWithToken(t, f.srv, agentToken, http.MethodPost, "/api/v1/skills/resolve",
		ResolveSkillsRequest{
			Skills:    []ResolveSkillRef{{URI: "gh://acme/skills-private/my-skill@main"}},
			ProjectID: f.project.ID,
		})
	require.Equal(t, http.StatusOK, agentRec.Code, agentRec.Body.String())
	var agentResolveResp ResolveSkillsResponse
	require.NoError(t, json.Unmarshal(agentRec.Body.Bytes(), &agentResolveResp))
	require.Len(t, agentResolveResp.Resolved, 1)
	assert.Equal(t, extraTok, agentResolveResp.Resolved[0].DownloadToken)

	viewerRec := doRequestAsUser(t, f.srv, f.projectAdmin, http.MethodPost, "/api/v1/skills/resolve",
		ResolveSkillsRequest{
			Skills:    []ResolveSkillRef{{URI: "gh://acme/skills-private/my-skill@main"}},
			ProjectID: f.project.ID,
		})
	require.Equal(t, http.StatusOK, viewerRec.Code, viewerRec.Body.String())
	var viewerResolveResp ResolveSkillsResponse
	require.NoError(t, json.Unmarshal(viewerRec.Body.Bytes(), &viewerResolveResp))
	require.Len(t, viewerResolveResp.Resolved, 1, viewerRec.Body.String())
	assert.Empty(t, viewerResolveResp.Resolved[0].DownloadToken, "user callers must never receive raw DownloadToken")

	// Non-opt-in githubCredential callers (template drift/import) must NOT receive the extra-read token.
	nonOptInCred := f.srv.githubCredential(ctx, ghCredRequest{
		Scope:   store.TemplateScopeProject,
		ScopeID: f.project.ID,
		Owner:   "acme",
		Repo:    "skills-private",
		Quiet:   true,
	})
	assert.Equal(t, githubfetch.CredAnonymous, nonOptInCred.Kind)
	assert.Empty(t, nonOptInCred.Token)

	// 2. Primary repo still uses primary token, not MintGitHubAppExtraReadToken.
	mintsBeforePrimary := len(mints)
	primaryResp, err := f.srv.resolveGitHubSkill(ctx, "gh://acme/primary/my-skill@main", f.project.ID, nil)
	require.NoError(t, err)
	assert.NotEmpty(t, primaryResp.DownloadToken)
	assert.NotEqual(t, extraTok, primaryResp.DownloadToken)
	ghMu.Lock()
	require.Equal(t, mintsBeforePrimary+1, len(mints))
	assert.Equal(t, []string{"primary"}, mints[len(mints)-1].Repos)
	assert.Equal(t, map[string]string{"contents": "read", "metadata": "read"}, mints[len(mints)-1].Permissions)
	ghMu.Unlock()

	// 3. Non-extra repo (acme/lib-a is in installation, not in project's extra repos):
	// resolves anonymously (no token, 0 mints, fails 404 on private fake repo).
	mintsBeforeNonExtra := len(mints)
	_, err = f.srv.resolveGitHubSkill(ctx, "gh://acme/lib-a/my-skill@main", f.project.ID, nil)
	require.Error(t, err)
	ghMu.Lock()
	assert.Equal(t, mintsBeforeNonExtra, len(mints), "non-extra repo must not trigger a mint")
	assert.Contains(t, seenAuthBy["acme/lib-a"], "")
	ghMu.Unlock()

	// 4. Experiment off: extra repo does NOT receive extra-read token.
	f.srv.githubTokenCache.invalidateProject(f.project.ID)
	setGitHubExtraReposExperiment(t, f.srv, false)
	credExpOff := f.srv.githubCredential(ctx, ghCredRequest{
		Scope:           store.TemplateScopeProject,
		ScopeID:         f.project.ID,
		Owner:           "acme",
		Repo:            "skills-private",
		Quiet:           true,
		AppPermissions:  &skillGitHubReadOnlyPermissions,
		AllowExtraRepos: true,
	})
	assert.Equal(t, githubfetch.CredAnonymous, credExpOff.Kind)
	assert.Empty(t, credExpOff.Token)
	assert.Empty(t, credExpOff.Hint, "experiment off must be byte-identical to today (no error hint)")
	setGitHubExtraReposExperiment(t, f.srv, true)

	// 5. Policy off: extra repo does NOT receive extra-read token.
	f.srv.mu.Lock()
	f.srv.config.GitHubAppConfig.ExtraReposPolicy = config.GitHubExtraReposPolicyOff
	f.srv.mu.Unlock()
	credPolicyOff := f.srv.githubCredential(ctx, ghCredRequest{
		Scope:           store.TemplateScopeProject,
		ScopeID:         f.project.ID,
		Owner:           "acme",
		Repo:            "skills-private",
		Quiet:           true,
		AppPermissions:  &skillGitHubReadOnlyPermissions,
		AllowExtraRepos: true,
	})
	assert.Equal(t, githubfetch.CredAnonymous, credPolicyOff.Kind)
	assert.Empty(t, credPolicyOff.Token)
	assert.Empty(t, credPolicyOff.Hint, "policy off must be byte-identical to today (no error hint)")
	f.srv.mu.Lock()
	f.srv.config.GitHubAppConfig.ExtraReposPolicy = config.GitHubExtraReposPolicyProjectAdmin
	f.srv.mu.Unlock()

	// 6. Creator-proof association where creator has access to acme/lib-a but
	// NOT acme/skills-private: gh:// for lib-a gets the extra-read token;
	// gh:// for skills-private must NOT get any token even though the project's
	// mint succeeds for lib-a.
	f.srv.SetSecretBackend(secret.NewLocalBackend(f.st, "test-hub-id", "test-secret"))
	creator := &store.User{
		ID:          tid("er-skill-creator"),
		Email:       "er-skill-creator@example.com",
		DisplayName: "Skill Creator",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
	}
	require.NoError(t, f.st.CreateUser(ctx, creator))
	require.NoError(t, f.st.CreateSecret(ctx, &store.Secret{
		ID:             tid("er-skill-creator-tok"),
		Key:            "GITHUB_TOKEN",
		EncryptedValue: "ghp_skill_creator_tok",
		SecretType:     store.SecretTypeEnvironment,
		Target:         "GITHUB_TOKEN",
		Scope:          store.ScopeUser,
		ScopeID:        creator.ID,
	}))
	creatorProj := &store.Project{
		ID:                   tid("er-skill-creator-proj"),
		Name:                 "Creator Skill Project",
		Slug:                 tid("er-skill-creator-proj"),
		GitRemote:            skillGH.URL + "/acme/primary",
		GitHubInstallationID: &f.instID,
		CreatedBy:            creator.ID,
		OwnerID:              creator.ID,
		Created:              time.Now(),
		Updated:              time.Now(),
	}
	require.NoError(t, f.st.CreateProject(ctx, creatorProj))
	_, err = f.st.UpdateProjectGitHubExtraRepos(ctx, creatorProj.ID, store.HashGitHubExtraRepos(nil), []store.GitHubExtraRepo{
		{Repo: "acme/lib-a", AddedBy: creator.ID, AddedAt: time.Now().UTC()},
		{Repo: "acme/skills-private", AddedBy: creator.ID, AddedAt: time.Now().UTC()},
	})
	require.NoError(t, err)
	f.srv.githubRepoAccessCheck = func(_ context.Context, _, _, owner, repo string) (githubapp.RepoAccess, error) {
		switch strings.ToLower(owner + "/" + repo) {
		case "acme/primary", "acme/lib-a":
			return githubapp.RepoAccess{Pull: true}, nil
		default:
			return githubapp.RepoAccess{}, githubapp.ErrRepoAccessDenied
		}
	}

	// Readable extra repo resolves with extra-read token scoped strictly to lib-a.
	libAResp, err := f.srv.resolveGitHubSkill(ctx, "gh://acme/lib-a/my-skill@main", creatorProj.ID, nil)
	require.NoError(t, err)
	require.NotEmpty(t, libAResp.DownloadToken)
	ghMu.Lock()
	assert.Equal(t, []string{"lib-a"}, mints[len(mints)-1].Repos)
	ghMu.Unlock()

	// Unreadable extra repo must NOT receive the extra-read token.
	deniedCred := f.srv.githubCredential(ctx, ghCredRequest{
		Scope:           store.TemplateScopeProject,
		ScopeID:         creatorProj.ID,
		Owner:           "acme",
		Repo:            "skills-private",
		Quiet:           true,
		AppPermissions:  &skillGitHubReadOnlyPermissions,
		AllowExtraRepos: true,
	})
	assert.Equal(t, githubfetch.CredAnonymous, deniedCred.Kind)
	assert.Empty(t, deniedCred.Token)

	// 7. No token in logs or audit records.
	allLogs := logs()
	assert.NotContains(t, allLogs, extraTok, "extra-read token must never appear in logs")
	assert.NotContains(t, allLogs, libAResp.DownloadToken, "extra-read token must never appear in logs")

	auditRecs, _, err := f.st.ListMutationAudits(ctx, store.MutationAuditFilter{TargetID: f.project.ID})
	require.NoError(t, err)
	for _, ar := range auditRecs {
		assert.NotContains(t, ar.BeforeSummary, extraTok)
		assert.NotContains(t, ar.AfterSummary, extraTok)
	}
}

// TestGitHubExtraRepos_CreatorCheckDeadlineAndNegativeCache verifies that
// MintGitHubAppExtraReadToken bounds creator-access check latency with an
// overall per-mint deadline (excluding unchecked/timed-out repos fail-closed)
// and briefly negative-caches inconclusive results so repeated mints during a
// GitHub outage do not stall.
func TestGitHubExtraRepos_CreatorCheckDeadlineAndNegativeCache(t *testing.T) {
	f := setupExtraReposFixture(t, nil)
	setGitHubExtraReposExperiment(t, f.srv, true)
	ctx := context.Background()

	// Add 5 repos to the installation so we can test N slow checks.
	inst, err := f.st.GetGitHubInstallation(ctx, f.instID)
	require.NoError(t, err)
	inst.Repositories = []string{
		"acme/primary",
		"acme/lib-a",
		"acme/lib-b",
		"acme/lib-c",
		"acme/lib-d",
		"acme/lib-e",
	}
	require.NoError(t, f.st.UpdateGitHubInstallation(ctx, inst))

	f.srv.SetSecretBackend(secret.NewLocalBackend(f.st, "test-hub-id", "test-secret"))
	creator := &store.User{
		ID:          tid("er-lat-creator"),
		Email:       "er-lat-creator@example.com",
		DisplayName: "Latency Creator",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
	}
	require.NoError(t, f.st.CreateUser(ctx, creator))
	require.NoError(t, f.st.CreateSecret(ctx, &store.Secret{
		ID:             tid("er-lat-creator-tok"),
		Key:            "GITHUB_TOKEN",
		EncryptedValue: "ghp_lat_creator_tok",
		SecretType:     store.SecretTypeEnvironment,
		Target:         "GITHUB_TOKEN",
		Scope:          store.ScopeUser,
		ScopeID:        creator.ID,
	}))

	proj := &store.Project{
		ID:                   tid("er-lat-proj"),
		Name:                 "Latency Project",
		Slug:                 tid("er-lat-proj"),
		GitRemote:            f.fakeGH.srv.URL + "/acme/primary",
		GitHubInstallationID: &f.instID,
		CreatedBy:            creator.ID,
		OwnerID:              creator.ID,
		Created:              time.Now(),
		Updated:              time.Now(),
	}
	require.NoError(t, f.st.CreateProject(ctx, proj))
	_, err = f.st.UpdateProjectGitHubExtraRepos(ctx, proj.ID, store.HashGitHubExtraRepos(nil), []store.GitHubExtraRepo{
		{Repo: "acme/lib-a", AddedBy: creator.ID, AddedAt: time.Now().UTC()},
		{Repo: "acme/lib-b", AddedBy: creator.ID, AddedAt: time.Now().UTC()},
		{Repo: "acme/lib-c", AddedBy: creator.ID, AddedAt: time.Now().UTC()},
		{Repo: "acme/lib-d", AddedBy: creator.ID, AddedAt: time.Now().UTC()},
		{Repo: "acme/lib-e", AddedBy: creator.ID, AddedAt: time.Now().UTC()},
	})
	require.NoError(t, err)
	proj, err = f.st.GetProject(ctx, proj.ID)
	require.NoError(t, err)

	// Subtest 1: Overall deadline bounds N slow checks and excludes every
	// timed-out and unchecked repo (fail closed).
	// Removing the deadline would make 4 slow checks run serially (~2s > 400ms).
	const budget = 100 * time.Millisecond
	const slowCheckDelay = 500 * time.Millisecond
	f.srv.githubExtraReposCreatorCheckTimeout = budget

	var mu sync.Mutex
	calls := map[string]int{}
	f.srv.githubRepoAccessCheck = func(checkCtx context.Context, _, _, owner, repo string) (githubapp.RepoAccess, error) {
		slug := strings.ToLower(owner + "/" + repo)
		mu.Lock()
		calls[slug]++
		mu.Unlock()
		switch slug {
		case "acme/primary", "acme/lib-a":
			return githubapp.RepoAccess{Pull: true}, nil
		default:
			select {
			case <-time.After(slowCheckDelay):
				return githubapp.RepoAccess{Pull: true}, nil
			case <-checkCtx.Done():
				return githubapp.RepoAccess{}, checkCtx.Err()
			}
		}
	}

	start := time.Now()
	tok, _, repos, err := f.srv.MintGitHubAppExtraReadToken(ctx, proj)
	elapsed := time.Since(start)
	require.NoError(t, err)
	assert.NotEmpty(t, tok)
	assert.Less(t, elapsed, 400*time.Millisecond, "mint must complete within the overall creator-check deadline (elapsed=%s)", elapsed)
	assert.Equal(t, []string{"acme/lib-a"}, repos, "only repos verified before deadline may be included")
	assert.Equal(t, []string{"lib-a"}, f.fakeGH.lastMint().Repos)

	mu.Lock()
	assert.Equal(t, 1, calls["acme/lib-b"], "lib-b should have started and hit the deadline")
	assert.Equal(t, 0, calls["acme/lib-c"], "unchecked repo lib-c must not be called after deadline")
	assert.Equal(t, 0, calls["acme/lib-d"], "unchecked repo lib-d must not be called after deadline")
	assert.Equal(t, 0, calls["acme/lib-e"], "unchecked repo lib-e must not be called after deadline")
	mu.Unlock()

	// Subtest 2: When ALL extra repos time out (none verified in time), mint
	// returns ErrNoExtraRepos within the bound and triggers 0 GitHub mints.
	f.srv.invalidateGitHubAssociation(proj.ID)
	f.srv.githubTokenCache.invalidateProject(proj.ID)
	f.srv.githubRepoAccessCheck = func(checkCtx context.Context, _, _, owner, repo string) (githubapp.RepoAccess, error) {
		slug := strings.ToLower(owner + "/" + repo)
		if slug == "acme/primary" {
			return githubapp.RepoAccess{Pull: true}, nil
		}
		select {
		case <-time.After(slowCheckDelay):
			return githubapp.RepoAccess{Pull: true}, nil
		case <-checkCtx.Done():
			return githubapp.RepoAccess{}, checkCtx.Err()
		}
	}
	mintsBefore := f.fakeGH.mintCount()
	start = time.Now()
	_, _, _, err = f.srv.MintGitHubAppExtraReadToken(ctx, proj)
	elapsed = time.Since(start)
	assert.ErrorIs(t, err, ErrNoExtraRepos)
	assert.Less(t, elapsed, 400*time.Millisecond, "all-slow mint must still complete within the deadline")
	assert.Equal(t, mintsBefore, f.fakeGH.mintCount(), "timed-out repos must never be minted")

	// Subtest 3: Short negative cache for inconclusive results avoids repeated
	// GitHub calls during an outage and recovers once the TTL expires.
	f.srv.invalidateGitHubAssociation(proj.ID)
	f.srv.githubTokenCache.invalidateProject(proj.ID)
	f.srv.githubExtraReposCreatorCheckTimeout = 5 * time.Second

	fakeNow := time.Now().UTC()
	origTimeNow := timeNow
	timeNow = func() time.Time { return fakeNow }
	t.Cleanup(func() { timeNow = origTimeNow })

	inconclusive := true
	mu.Lock()
	calls = map[string]int{}
	mu.Unlock()
	f.srv.githubRepoAccessCheck = func(_ context.Context, _, _, owner, repo string) (githubapp.RepoAccess, error) {
		slug := strings.ToLower(owner + "/" + repo)
		mu.Lock()
		calls[slug]++
		inc := inconclusive
		mu.Unlock()
		if slug == "acme/primary" {
			return githubapp.RepoAccess{Pull: true}, nil
		}
		if slug == "acme/lib-b" {
			if inc {
				return githubapp.RepoAccess{}, errors.New("github 503 service unavailable")
			}
			return githubapp.RepoAccess{Pull: true}, nil
		}
		return githubapp.RepoAccess{}, githubapp.ErrRepoAccessDenied
	}

	// First mint: lib-b is inconclusive -> excluded and negatively cached.
	_, _, _, err = f.srv.MintGitHubAppExtraReadToken(ctx, proj)
	assert.ErrorIs(t, err, ErrNoExtraRepos)
	mu.Lock()
	assert.Equal(t, 1, calls["acme/lib-b"])
	mu.Unlock()

	// Second mint within TTL: lib-b hits negative cache -> 0 new GitHub calls, still excluded.
	_, _, _, err = f.srv.MintGitHubAppExtraReadToken(ctx, proj)
	assert.ErrorIs(t, err, ErrNoExtraRepos)
	mu.Lock()
	assert.Equal(t, 1, calls["acme/lib-b"], "inconclusive negative cache must suppress repeat GitHub call within TTL")
	mu.Unlock()

	// Advance clock past TTL and recover GitHub -> lib-b is retried and included.
	fakeNow = fakeNow.Add(githubExtraReposInconclusiveTTL + time.Second)
	mu.Lock()
	inconclusive = false
	mu.Unlock()

	tok, _, repos, err = f.srv.MintGitHubAppExtraReadToken(ctx, proj)
	require.NoError(t, err)
	assert.NotEmpty(t, tok)
	assert.Equal(t, []string{"acme/lib-b"}, repos)
	mu.Lock()
	assert.Equal(t, 2, calls["acme/lib-b"], "lib-b should be re-checked after negative-cache TTL expiry")
	mu.Unlock()

	// Grant creator the project-admin role on proj for HTTP resolve & PUT tests below.
	if rd, rdErr := f.st.GetRoleDefinitionByName(ctx, store.ProjectRoleAdmin, store.RoleScopeProject); rdErr == nil && rd != nil {
		_, rbErr := f.st.CreateRoleBinding(ctx, &store.RoleBinding{
			RoleDefinitionID: rd.ID,
			PrincipalType:    store.RoleBindingPrincipalUser,
			PrincipalID:      creator.ID,
			ScopeType:        store.RoleScopeProject,
			ScopeID:          proj.ID,
			CreatedBy:        creator.ID,
			CreatedAt:        time.Now(),
		})
		require.NoError(t, rbErr)
	}

	// Subtest 4: Multi-skill POST /api/v1/skills/resolve with N extra-repo URIs
	// against a hanging GitHub completes within roughly one deadline budget
	// (because deadline-skipped repos are negatively cached for the TTL).
	// A mutant that does not negative-cache skipped repos runs ~5 budgets (>500ms)
	// and calls every repo.
	f.srv.invalidateGitHubAssociation(proj.ID)
	f.srv.githubTokenCache.invalidateProject(proj.ID)
	f.srv.githubExtraReposCreatorCheckTimeout = budget

	// Wire fake skill GitHub to f.fakeGH.srv.URL (which returns 404 fast for
	// /repos/... so anon fallback never touches the network).
	wireFakeSkillGitHub(f.srv, f.fakeGH.srv.URL)
	entClient := enttest.NewClient(t)
	f.srv.ghResolutionStore = NewGitHubResolutionStore(entClient)

	mu.Lock()
	calls = map[string]int{}
	mu.Unlock()
	f.srv.githubRepoAccessCheck = func(checkCtx context.Context, _, _, owner, repo string) (githubapp.RepoAccess, error) {
		slug := strings.ToLower(owner + "/" + repo)
		mu.Lock()
		calls[slug]++
		mu.Unlock()
		if slug == "acme/primary" {
			return githubapp.RepoAccess{Pull: true}, nil
		}
		<-checkCtx.Done()
		return githubapp.RepoAccess{}, checkCtx.Err()
	}

	mintsBeforeMulti := f.fakeGH.mintCount()
	start = time.Now()
	resolveRec := doRequestAsUser(t, f.srv, creator, http.MethodPost, "/api/v1/skills/resolve",
		ResolveSkillsRequest{
			ProjectID: proj.ID,
			Skills: []ResolveSkillRef{
				{URI: "gh://acme/lib-a/s@main"},
				{URI: "gh://acme/lib-b/s@main"},
				{URI: "gh://acme/lib-c/s@main"},
				{URI: "gh://acme/lib-d/s@main"},
				{URI: "gh://acme/lib-e/s@main"},
			},
		})
	elapsed = time.Since(start)
	require.Equal(t, http.StatusOK, resolveRec.Code, resolveRec.Body.String())
	assert.Less(t, elapsed, 350*time.Millisecond,
		"multi-skill /skills/resolve against hanging GitHub must complete within ~1 deadline budget (elapsed=%s)", elapsed)
	assert.Equal(t, mintsBeforeMulti, f.fakeGH.mintCount(), "hanging extra repos must never mint")
	mu.Lock()
	assert.Equal(t, 1, calls["acme/lib-a"], "only the first hanging extra repo should hit GitHub before the deadline")
	assert.Equal(t, 0, calls["acme/lib-b"], "deadline-skipped lib-b must be negatively cached across subsequent mints in the request")
	assert.Equal(t, 0, calls["acme/lib-c"], "deadline-skipped lib-c must be negatively cached across subsequent mints in the request")
	assert.Equal(t, 0, calls["acme/lib-d"], "deadline-skipped lib-d must be negatively cached across subsequent mints in the request")
	assert.Equal(t, 0, calls["acme/lib-e"], "deadline-skipped lib-e must be negatively cached across subsequent mints in the request")
	mu.Unlock()

	// Subtest 5: Updating the extra-repo list via PUT /github-extra-repos
	// invalidates githubExtraReposInconclusive so a recovered repo is re-checked
	// immediately without waiting for the 30s negative-cache TTL (catches m8).
	f.srv.invalidateGitHubAssociation(proj.ID)
	f.srv.githubTokenCache.invalidateProject(proj.ID)
	f.srv.githubExtraReposCreatorCheckTimeout = 5 * time.Second

	mu.Lock()
	calls = map[string]int{}
	inconclusive = true
	mu.Unlock()
	f.srv.githubRepoAccessCheck = func(_ context.Context, _, _, owner, repo string) (githubapp.RepoAccess, error) {
		slug := strings.ToLower(owner + "/" + repo)
		mu.Lock()
		calls[slug]++
		inc := inconclusive
		mu.Unlock()
		if slug == "acme/primary" {
			return githubapp.RepoAccess{Pull: true}, nil
		}
		if slug == "acme/lib-b" {
			if inc {
				return githubapp.RepoAccess{}, errors.New("github 503 service unavailable")
			}
			return githubapp.RepoAccess{Pull: true}, nil
		}
		return githubapp.RepoAccess{}, githubapp.ErrRepoAccessDenied
	}

	// Mint while lib-b is inconclusive -> excluded and negatively cached.
	_, _, _, err = f.srv.MintGitHubAppExtraReadToken(ctx, proj)
	assert.ErrorIs(t, err, ErrNoExtraRepos)
	mu.Lock()
	assert.Equal(t, 1, calls["acme/lib-b"])
	mu.Unlock()

	// GitHub recovers for lib-b, clock does NOT advance (still within TTL),
	// and project admin re-saves the extra-repos list.
	mu.Lock()
	inconclusive = false
	mu.Unlock()

	putRec := doRequestAsUser(t, f.srv, creator, http.MethodPut,
		"/api/v1/projects/"+proj.ID+"/github-extra-repos",
		map[string]any{
			"repos":            []string{"acme/lib-b"},
			"expected_version": store.HashGitHubExtraRepos(proj.GitHubExtraRepos),
		})
	require.Equal(t, http.StatusOK, putRec.Code, putRec.Body.String())

	// PUT itself checks creator access for acme/lib-b (which caches the grant in
	// githubAccessCache); clear githubAccessCache only (NOT githubExtraReposInconclusive)
	// so the mint below proves PUT actually cleared githubExtraReposInconclusive.
	f.srv.githubAccessCache.invalidateProject(proj.ID)
	reloadedProj, err := f.st.GetProject(ctx, proj.ID)
	require.NoError(t, err)

	callsBeforeMint := func() int {
		mu.Lock()
		defer mu.Unlock()
		return calls["acme/lib-b"]
	}()
	tok, _, repos, err = f.srv.MintGitHubAppExtraReadToken(ctx, reloadedProj)
	require.NoError(t, err, "re-saving extra-repos list must invalidate githubExtraReposInconclusive")
	assert.NotEmpty(t, tok)
	assert.Equal(t, []string{"acme/lib-b"}, repos)
	mu.Lock()
	assert.Equal(t, callsBeforeMint+1, calls["acme/lib-b"], "mint must re-check lib-b after PUT invalidates negative cache")
	mu.Unlock()
}

// TestGitHubExtraRepos_PolicyEmptyStringRejectedNoDivergence verifies that
// PUT /api/v1/github-app rejects extra_repos_policy: "" (as well as unknown
// values) consistently with the opsettings schema, so in-memory config and DB
// operational settings can never diverge.
func TestGitHubExtraRepos_PolicyEmptyStringRejectedNoDivergence(t *testing.T) {
	f := setupExtraReposFixture(t, nil)
	ctx := context.Background()

	ops := NewOperationalSettings(f.st, config.LoadServerSeedBootstrapKoanf("", nil), emptyKoanf())
	_, err := ops.Refresh(ctx)
	require.NoError(t, err)
	f.srv.SetOperationalSettings(ops)

	// 1. Set policy to "off" via PUT /api/v1/github-app; verify both in-memory and DB store "off".
	rec := doRequestAsUser(t, f.srv, f.hubAdmin, http.MethodPut, "/api/v1/github-app", map[string]any{
		"extra_repos_policy": config.GitHubExtraReposPolicyOff,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, config.GitHubExtraReposPolicyOff, f.srv.githubExtraReposPolicy())
	assert.Equal(t, config.GitHubExtraReposPolicyOff, ops.Snapshot().GitHubExtraReposPolicy)

	// 2. PUT /api/v1/github-app with extra_repos_policy: "" must be rejected (400)
	// and must leave BOTH in-memory and DB policy at "off" (no divergence).
	rec = doRequestAsUser(t, f.srv, f.hubAdmin, http.MethodPut, "/api/v1/github-app", map[string]any{
		"extra_repos_policy": "",
	})
	assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	assert.Equal(t, config.GitHubExtraReposPolicyOff, f.srv.githubExtraReposPolicy(), "in-memory policy must not change on empty string")
	assert.Equal(t, config.GitHubExtraReposPolicyOff, ops.Snapshot().GitHubExtraReposPolicy, "DB policy must not change on empty string")

	// 3. Unknown values are also rejected consistently on both PUT /api/v1/github-app
	// and opsettings.Validate("github_app", ...).
	rec = doRequestAsUser(t, f.srv, f.hubAdmin, http.MethodPut, "/api/v1/github-app", map[string]any{
		"extra_repos_policy": "everyone",
	})
	assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	assert.Equal(t, config.GitHubExtraReposPolicyOff, f.srv.githubExtraReposPolicy())
	assert.Equal(t, config.GitHubExtraReposPolicyOff, ops.Snapshot().GitHubExtraReposPolicy)

	assert.NotEmpty(t, opsettings.Validate("github_app", json.RawMessage(`{"extra_repos_policy":""}`)),
		"opsettings schema must reject empty extra_repos_policy")
	assert.NotEmpty(t, opsettings.Validate("github_app", json.RawMessage(`{"extra_repos_policy":"everyone"}`)),
		"opsettings schema must reject unknown extra_repos_policy")

	// 4. Partial PUT omitting extra_repos_policy preserves "off" in both memory and DB.
	rec = doRequestAsUser(t, f.srv, f.hubAdmin, http.MethodPut, "/api/v1/github-app", map[string]any{
		"webhooks_enabled": true,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, config.GitHubExtraReposPolicyOff, f.srv.githubExtraReposPolicy())
	assert.Equal(t, config.GitHubExtraReposPolicyOff, ops.Snapshot().GitHubExtraReposPolicy)
}

// TestGitHubExtraRepos_ClientCancelDoesNotPoisonNegativeCache verifies that
// when a caller cancels its context mid-mint, neither the in-flight repo nor
// any subsequent skipped repo is written to githubExtraReposInconclusive, so
// the next mint immediately re-checks and includes both repos.
func TestGitHubExtraRepos_ClientCancelDoesNotPoisonNegativeCache(t *testing.T) {
	f := setupExtraReposFixture(t, nil)
	setGitHubExtraReposExperiment(t, f.srv, true)
	ctx := context.Background()

	f.srv.SetSecretBackend(secret.NewLocalBackend(f.st, "test-hub-id", "test-secret"))
	creator := &store.User{
		ID:          tid("er-cancel-creator"),
		Email:       "er-cancel-creator@example.com",
		DisplayName: "Cancel Creator",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
	}
	require.NoError(t, f.st.CreateUser(ctx, creator))
	require.NoError(t, f.st.CreateSecret(ctx, &store.Secret{
		ID:             tid("er-cancel-creator-tok"),
		Key:            "GITHUB_TOKEN",
		EncryptedValue: "ghp_cancel_creator_tok",
		SecretType:     store.SecretTypeEnvironment,
		Target:         "GITHUB_TOKEN",
		Scope:          store.ScopeUser,
		ScopeID:        creator.ID,
	}))

	proj := &store.Project{
		ID:                   tid("er-cancel-proj"),
		Name:                 "Cancel Project",
		Slug:                 tid("er-cancel-proj"),
		GitRemote:            f.fakeGH.srv.URL + "/acme/primary",
		GitHubInstallationID: &f.instID,
		CreatedBy:            creator.ID,
		OwnerID:              creator.ID,
		Created:              time.Now(),
		Updated:              time.Now(),
	}
	require.NoError(t, f.st.CreateProject(ctx, proj))
	_, err := f.st.UpdateProjectGitHubExtraRepos(ctx, proj.ID, store.HashGitHubExtraRepos(nil), []store.GitHubExtraRepo{
		{Repo: "acme/lib-a", AddedBy: creator.ID, AddedAt: time.Now().UTC()},
		{Repo: "acme/lib-b", AddedBy: creator.ID, AddedAt: time.Now().UTC()},
	})
	require.NoError(t, err)
	proj, err = f.st.GetProject(ctx, proj.ID)
	require.NoError(t, err)

	reqCtx, cancelReq := context.WithCancel(ctx)
	defer cancelReq()

	var (
		mu             sync.Mutex
		calls          = map[string]int{}
		cancelOnFirstA = true
	)
	f.srv.githubRepoAccessCheck = func(checkCtx context.Context, _, _, owner, repo string) (githubapp.RepoAccess, error) {
		slug := strings.ToLower(owner + "/" + repo)
		mu.Lock()
		calls[slug]++
		shouldCancel := slug == "acme/lib-a" && cancelOnFirstA
		if shouldCancel {
			cancelOnFirstA = false
		}
		mu.Unlock()
		if slug == "acme/primary" {
			return githubapp.RepoAccess{Pull: true}, nil
		}
		if shouldCancel {
			// Simulate client cancelling the request while acme/lib-a is in flight.
			// acme/lib-a exits via the in-flight error path; acme/lib-b hits the
			// pre-call checkCtx.Err() != nil path. Neither may poison the negative cache.
			cancelReq()
			<-checkCtx.Done()
			return githubapp.RepoAccess{}, checkCtx.Err()
		}
		return githubapp.RepoAccess{Pull: true}, nil
	}

	// Mint 1: client cancels mid-mint -> fails closed (ErrNoExtraRepos).
	_, _, _, err = f.srv.MintGitHubAppExtraReadToken(reqCtx, proj)
	assert.ErrorIs(t, err, ErrNoExtraRepos)
	mu.Lock()
	assert.Equal(t, 1, calls["acme/lib-a"], "lib-a should have been in flight when caller cancelled")
	assert.Equal(t, 0, calls["acme/lib-b"], "lib-b should have been skipped after caller cancelled")
	mu.Unlock()

	// Mint 2: immediate retry with a fresh context (no clock advance) must
	// re-check BOTH lib-a and lib-b rather than serving cached-inconclusive.
	tok, _, repos, err := f.srv.MintGitHubAppExtraReadToken(ctx, proj)
	require.NoError(t, err, "client cancellation must not poison githubExtraReposInconclusive")
	assert.NotEmpty(t, tok)
	assert.Equal(t, []string{"acme/lib-a", "acme/lib-b"}, repos,
		"both in-flight lib-a and skipped lib-b must be re-checked and included after client cancel")
	mu.Lock()
	assert.Equal(t, 2, calls["acme/lib-a"], "lib-a must be re-checked after client cancel")
	assert.Equal(t, 1, calls["acme/lib-b"], "lib-b must be checked after client cancel")
	mu.Unlock()
}
