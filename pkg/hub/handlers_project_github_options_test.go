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
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/githubapp"
	triggithub "github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/github"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setGitHubOptionsExperiments(t *testing.T, srv *Server, triggersOn, githubTriggersOn bool) {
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

func createUserForGitHubOptionsTest(t *testing.T, s store.Store, suffix, role string) *store.User {
	t.Helper()
	u := &store.User{
		ID:          tid(suffix),
		Email:       suffix + "@example.com",
		DisplayName: suffix,
		Role:        role,
		Status:      store.UserStatusActive,
		Created:     time.Now(),
	}
	require.NoError(t, s.CreateUser(context.Background(), u))
	return u
}

func bindProjectRoleForGitHubOptionsTest(t *testing.T, s store.Store, projectID, userID, roleName string) {
	t.Helper()
	ctx := context.Background()
	rd, err := s.GetRoleDefinitionByName(ctx, roleName, store.RoleScopeProject)
	require.NoError(t, err)
	_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: rd.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      userID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          projectID,
		CreatedBy:        "test",
	})
	require.NoError(t, err)
}

func setupBoundGitHubOptionsProject(
	t *testing.T,
	srv *Server,
	s store.Store,
	ghURL string,
	adminID string,
	installationID int64,
	owner, repo string,
) *store.Project {
	t.Helper()
	ctx := context.Background()

	srv.mu.Lock()
	srv.config.GitHubAppConfig.APIBaseURL = ghURL
	srv.config.GitHubAppConfig.AppID = 42
	srv.config.GitHubAppConfig.PrivateKey = generateTestGitHubAppKey(t)
	srv.mu.Unlock()

	require.NoError(t, s.CreateGitHubInstallation(ctx, &store.GitHubInstallation{
		InstallationID: installationID,
		AccountLogin:   owner,
		AccountType:    "Organization",
		AppID:          42,
		Repositories:   []string{owner + "/" + repo},
		Status:         store.GitHubInstallationStatusActive,
	}))

	remote := ghURL + "/" + owner + "/" + repo
	bindingRaw, err := json.Marshal(githubInstallationBinding{
		InstallationID: installationID,
		Remote:         util.NormalizeGitRemote(remote),
		BoundBy:        adminID,
		BoundAt:        time.Now().UTC(),
	})
	require.NoError(t, err)

	projID := tid("ghopt-proj")
	proj := &store.Project{
		ID:                   projID,
		Name:                 "ghopt-" + projID,
		Slug:                 "ghopt-" + projID,
		GitRemote:            remote,
		GitHubInstallationID: &installationID,
		CreatedBy:            adminID,
		Created:              time.Now(),
		Updated:              time.Now(),
		Annotations: map[string]string{
			githubInstallationBindingAnnotation: string(bindingRaw),
		},
	}
	require.NoError(t, s.CreateProject(ctx, proj))
	stored, err := s.GetProject(ctx, proj.ID)
	require.NoError(t, err)
	if stored.Annotations == nil {
		stored.Annotations = map[string]string{}
	}
	stored.Annotations[githubInstallationBindingAnnotation] = string(bindingRaw)
	require.NoError(t, s.UpdateProject(ctx, stored))
	return stored
}

func TestProjectGitHubOptions_AuthzGatingAndKinds(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	srv.githubOptionsCache.now = func() time.Time { return now }
	srv.githubTokenCache.now = func() time.Time { return now }

	var (
		mu             sync.Mutex
		mintRequests   []map[string]string
		labelsCalls    atomic.Int32
		branchesCalls  atomic.Int32
		githubAllCalls atomic.Int32
		labelsMode     atomic.Int32 // 0=normal, 1=truncated(>200), 2=error
	)

	mux := http.NewServeMux()
	mux.HandleFunc("/app", func(w http.ResponseWriter, r *http.Request) {
		githubAllCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":          42,
			"slug":        "options-test-app",
			"permissions": map[string]string{"contents": "read", "issues": "read", "metadata": "read"},
		})
	})
	mux.HandleFunc("/app/installations/9001/access_tokens", func(w http.ResponseWriter, r *http.Request) {
		githubAllCalls.Add(1)
		var body struct {
			Permissions map[string]string `json:"permissions"`
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		mu.Lock()
		mintRequests = append(mintRequests, body.Permissions)
		mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"token":       "ghs_options_test_token",
			"expires_at":  now.Add(time.Hour).Format(time.RFC3339),
			"permissions": body.Permissions,
		})
	})
	mux.HandleFunc("/repos/acme/api/labels", func(w http.ResponseWriter, r *http.Request) {
		githubAllCalls.Add(1)
		labelsCalls.Add(1)
		assert.Equal(t, "Bearer ghs_options_test_token", r.Header.Get("Authorization"))
		switch labelsMode.Load() {
		case 1:
			page, _ := strconv.Atoi(r.URL.Query().Get("page"))
			items := make([]map[string]string, 0, 100)
			start := (page - 1) * 100
			for i := start; i < start+100; i++ {
				items = append(items, map[string]string{"name": fmt.Sprintf("lbl-%03d", i)})
			}
			if page < 3 {
				w.Header().Set("Link", fmt.Sprintf(`<http://%s/repos/acme/api/labels?per_page=100&page=%d>; rel="next"`, r.Host, page+1))
			}
			_ = json.NewEncoder(w).Encode(items)
		case 2:
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"message":"SENSITIVE_UPSTREAM_GITHUB_ERROR_TEXT"}`))
		default:
			_ = json.NewEncoder(w).Encode([]map[string]string{
				{"name": "bug"},
				{"name": "agent:review"},
			})
		}
	})
	mux.HandleFunc("/repos/acme/api/branches", func(w http.ResponseWriter, r *http.Request) {
		githubAllCalls.Add(1)
		branchesCalls.Add(1)
		assert.Equal(t, "Bearer ghs_options_test_token", r.Header.Get("Authorization"))
		_ = json.NewEncoder(w).Encode([]map[string]string{
			{"name": "main"},
			{"name": "release/v1"},
		})
	})
	gh := httptest.NewServer(mux)
	t.Cleanup(gh.Close)

	admin := createUserForGitHubOptionsTest(t, s, "ghopt-admin", store.UserRoleAdmin)
	superRD, err := s.GetRoleDefinitionByName(ctx, store.SystemRoleSuperAdmin, store.RoleScopeSystem)
	require.NoError(t, err)
	_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: superRD.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      admin.ID,
		ScopeType:        store.RoleScopeSystem,
		CreatedBy:        store.SystemReconcileCreatedBy,
	})
	require.NoError(t, err)
	author := createUserForGitHubOptionsTest(t, s, "ghopt-author", store.UserRoleMember)
	viewer := createUserForGitHubOptionsTest(t, s, "ghopt-viewer", store.UserRoleMember)
	outsider := createUserForGitHubOptionsTest(t, s, "ghopt-outsider", store.UserRoleMember)

	proj := setupBoundGitHubOptionsProject(t, srv, s, gh.URL, admin.ID, 9001, "acme", "api")
	bindProjectRoleForGitHubOptionsTest(t, s, proj.ID, author.ID, store.ProjectRoleMember)
	bindProjectRoleForGitHubOptionsTest(t, s, proj.ID, viewer.ID, store.ProjectRoleViewer)

	// Seed triggers in the project for commands_in_use:
	// two github.command triggers (including a duplicate), one non-command preset,
	// and one hand-written CEL rule with no MatchForm.
	seedTrigger := func(name, matchForm string) {
		require.NoError(t, s.CreateTrigger(ctx, &store.Trigger{
			ID:            tid("tr-ghopt-" + name),
			ProjectID:     proj.ID,
			Name:          name,
			SourceKind:    triggithub.SourceKind,
			MatchTypes:    []string{"issue_comment.created"},
			Status:        store.TriggerStatusActive,
			MatchForm:     matchForm,
			ActionType:    "message",
			ActionPayload: `{"agentName":"a","message":"hi"}`,
			SubjectMode:   "new",
			CreatedAt:     now,
			UpdatedAt:     now,
		}))
	}
	seedTrigger("cmd-review", `{"preset":"github.command","version":1,"fields":{"command":"review"}}`)
	seedTrigger("cmd-fix", `{"preset":"github.command","version":1,"fields":{"command":"fix"}}`)
	seedTrigger("cmd-review-dup", `{"preset":"github.command","version":1,"fields":{"command":"review"}}`)
	seedTrigger("pr-opened", `{"preset":"github.pr_opened","version":1,"fields":{"base_branches":["default"]}}`)
	seedTrigger("cel-only", "")

	basePath := "/api/v1/projects/" + proj.ID + "/github/options"

	// 1. Gating off: both off, and triggers off with github_triggers on -> 404.
	setGitHubOptionsExperiments(t, srv, false, false)
	rr := doRequestAsUser(t, srv, author, http.MethodGet, basePath+"?kind=labels", nil)
	assert.Equal(t, http.StatusNotFound, rr.Code)
	assert.Empty(t, rr.Header().Get("Allow"))

	rr = doRequestAsUser(t, srv, author, http.MethodPost, basePath+"?kind=labels", nil)
	assert.Equal(t, http.StatusNotFound, rr.Code)

	setGitHubOptionsExperiments(t, srv, false, true)
	rr = doRequestAsUser(t, srv, author, http.MethodGet, basePath+"?kind=commands_in_use", nil)
	assert.Equal(t, http.StatusNotFound, rr.Code)

	// Enable both hub.triggers and hub.github_triggers.
	setGitHubOptionsExperiments(t, srv, true, true)

	// 2. Method check when enabled -> 405 with Allow: GET.
	rr = doRequestAsUser(t, srv, author, http.MethodPost, basePath+"?kind=labels", nil)
	assert.Equal(t, http.StatusMethodNotAllowed, rr.Code)
	assert.Equal(t, http.MethodGet, rr.Header().Get("Allow"))

	// 3. Authz: unauthenticated -> 401; viewer (project.read without trigger.create) -> 403;
	// outsider -> 403; agent -> 403; author (holds trigger.create) -> 200.
	unauthReq := httptest.NewRequest(http.MethodGet, basePath+"?kind=commands_in_use", nil)
	unauthRec := httptest.NewRecorder()
	srv.mux.ServeHTTP(unauthRec, unauthReq)
	assert.Equal(t, http.StatusUnauthorized, unauthRec.Code)

	rr = doRequestAsUser(t, srv, viewer, http.MethodGet, basePath+"?kind=labels", nil)
	assert.Equal(t, http.StatusForbidden, rr.Code, "project reader without trigger.create must get 403")

	rr = doRequestAsUser(t, srv, outsider, http.MethodGet, basePath+"?kind=labels", nil)
	assert.Equal(t, http.StatusForbidden, rr.Code)

	agentTok := srv.generateRecordedAgentToken(t, tid("ghopt-agent"), proj.ID, []AgentTokenScope{ScopeProjectRead}, []string{author.ID})
	rr = doRequestWithAgentToken(t, srv, http.MethodGet, basePath+"?kind=commands_in_use", nil, agentTok)
	assert.Equal(t, http.StatusForbidden, rr.Code, "agent must get 403")

	// 4. Unknown / missing kind -> 400 without echoing input.
	rr = doRequestAsUser(t, srv, author, http.MethodGet, basePath+"?kind=evil_unknown_kind", nil)
	assert.Equal(t, http.StatusBadRequest, rr.Code)
	assert.NotContains(t, rr.Body.String(), "evil_unknown_kind")

	rr = doRequestAsUser(t, srv, author, http.MethodGet, basePath, nil)
	assert.Equal(t, http.StatusBadRequest, rr.Code)

	// 5. commands_in_use: returns deduplicated sorted commands, makes ZERO GitHub calls.
	beforeCalls := githubAllCalls.Load()
	rr = doRequestAsUser(t, srv, author, http.MethodGet, basePath+"?kind=commands_in_use", nil)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.Equal(t, beforeCalls, githubAllCalls.Load(), "commands_in_use must make no GitHub call")

	var cmdResp ProjectGitHubOptionsResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &cmdResp))
	assert.Equal(t, "commands_in_use", cmdResp.Kind)
	assert.Equal(t, []string{"fix", "review"}, cmdResp.Values)
	assert.False(t, cmdResp.Truncated)
	assert.Empty(t, cmdResp.Error)
	require.NotNil(t, cmdResp.FetchedAt)

	// 6. labels: mints with {metadata: read, issues: read}, returns values, cached within 60 s.
	rr = doRequestAsUser(t, srv, author, http.MethodGet, basePath+"?kind=labels", nil)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var lblResp ProjectGitHubOptionsResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &lblResp))
	assert.Equal(t, "labels", lblResp.Kind)
	assert.Equal(t, []string{"bug", "agent:review"}, lblResp.Values)
	assert.False(t, lblResp.Truncated)
	assert.Empty(t, lblResp.Error)
	require.NotNil(t, lblResp.FetchedAt)
	assert.Equal(t, int32(1), labelsCalls.Load())

	// Second call within 60s TTL hits cache (no second GitHub call).
	now = now.Add(30 * time.Second)
	rr = doRequestAsUser(t, srv, author, http.MethodGet, basePath+"?kind=labels", nil)
	require.Equal(t, http.StatusOK, rr.Code)
	assert.Equal(t, int32(1), labelsCalls.Load(), "cached labels should avoid second GitHub call within TTL")

	// 7. branches: mints with {metadata: read, contents: read}, returns values.
	rr = doRequestAsUser(t, srv, author, http.MethodGet, basePath+"?kind=branches", nil)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var brResp ProjectGitHubOptionsResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &brResp))
	assert.Equal(t, "branches", brResp.Kind)
	assert.Equal(t, []string{"main", "release/v1"}, brResp.Values)
	assert.False(t, brResp.Truncated)
	assert.Equal(t, int32(1), branchesCalls.Load())

	// Verify minimal permissions requested on mint.
	mu.Lock()
	require.Len(t, mintRequests, 2)
	assert.Equal(t, map[string]string{"metadata": "read", "issues": "read"}, mintRequests[0])
	assert.Equal(t, map[string]string{"metadata": "read", "contents": "read"}, mintRequests[1])
	mu.Unlock()

	// 8. After TTL expires, >200 labels sets truncated=true and caps at 200.
	now = now.Add(35 * time.Second) // 65s since first labels fetch
	labelsMode.Store(1)
	rr = doRequestAsUser(t, srv, author, http.MethodGet, basePath+"?kind=labels", nil)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var truncResp ProjectGitHubOptionsResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &truncResp))
	assert.Equal(t, "labels", truncResp.Kind)
	assert.Len(t, truncResp.Values, githubapp.MaxRepoOptionValues)
	assert.True(t, truncResp.Truncated)
	assert.Empty(t, truncResp.Error)

	// 9. Failure returns 200 {kind, values: [], error: "unavailable"} with no upstream text,
	// is negatively cached for 15 s so immediate retries do not hammer GitHub,
	// and retries against GitHub once the failure TTL expires.
	now = now.Add(65 * time.Second)
	labelsMode.Store(2)
	callsBeforeFail := labelsCalls.Load()
	rr = doRequestAsUser(t, srv, author, http.MethodGet, basePath+"?kind=labels", nil)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.NotContains(t, rr.Body.String(), "SENSITIVE_UPSTREAM_GITHUB_ERROR_TEXT")
	assert.Equal(t, callsBeforeFail+1, labelsCalls.Load())

	var errResp ProjectGitHubOptionsResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &errResp))
	assert.Equal(t, "labels", errResp.Kind)
	assert.NotNil(t, errResp.Values)
	assert.Empty(t, errResp.Values)
	assert.Equal(t, "unavailable", errResp.Error)
	assert.Nil(t, errResp.FetchedAt)

	// Immediate retry within the 15 s failure TTL must be served from the
	// negative cache without calling GitHub again.
	labelsMode.Store(0)
	now = now.Add(5 * time.Second)
	rr = doRequestAsUser(t, srv, author, http.MethodGet, basePath+"?kind=labels", nil)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.Equal(t, callsBeforeFail+1, labelsCalls.Load(), "failure must be negatively cached within TTL")
	var cachedErrResp ProjectGitHubOptionsResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &cachedErrResp))
	assert.Equal(t, "unavailable", cachedErrResp.Error)
	assert.Empty(t, cachedErrResp.Values)

	// Once the 15 s failure TTL expires, the next request hits GitHub again and recovers.
	now = now.Add(11 * time.Second) // 16 s since failure
	rr = doRequestAsUser(t, srv, author, http.MethodGet, basePath+"?kind=labels", nil)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.Equal(t, callsBeforeFail+2, labelsCalls.Load(), "retry after failure TTL must hit GitHub again")
	var recovResp ProjectGitHubOptionsResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &recovResp))
	assert.Equal(t, []string{"bug", "agent:review"}, recovResp.Values)
	assert.Empty(t, recovResp.Error)
}

func TestProjectGitHubOptions_ConcurrentMissesSingleflight(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()
	setGitHubOptionsExperiments(t, srv, true, true)

	now := time.Date(2026, 11, 29, 14, 0, 0, 0, time.UTC)
	srv.githubOptionsCache.now = func() time.Time { return now }
	srv.githubTokenCache.now = func() time.Time { return now }

	var labelsCalls atomic.Int32
	inFlight := make(chan struct{})
	release := make(chan struct{})

	mux := http.NewServeMux()
	mux.HandleFunc("/app", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":          42,
			"slug":        "sf-test-app",
			"permissions": map[string]string{"issues": "read", "metadata": "read"},
		})
	})
	mux.HandleFunc("/app/installations/9003/access_tokens", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"token":       "ghs_sf_token",
			"expires_at":  now.Add(time.Hour).Format(time.RFC3339),
			"permissions": map[string]string{"issues": "read", "metadata": "read"},
		})
	})
	mux.HandleFunc("/repos/acme/sf-repo/labels", func(w http.ResponseWriter, r *http.Request) {
		if labelsCalls.Add(1) == 1 {
			close(inFlight)
			<-release
		}
		_ = json.NewEncoder(w).Encode([]map[string]string{{"name": "coalesced"}})
	})
	gh := httptest.NewServer(mux)
	t.Cleanup(gh.Close)

	admin := createUserForGitHubOptionsTest(t, s, "ghopt-sf-admin", store.UserRoleAdmin)
	superRD, err := s.GetRoleDefinitionByName(ctx, store.SystemRoleSuperAdmin, store.RoleScopeSystem)
	require.NoError(t, err)
	_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: superRD.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      admin.ID,
		ScopeType:        store.RoleScopeSystem,
		CreatedBy:        store.SystemReconcileCreatedBy,
	})
	require.NoError(t, err)
	author := createUserForGitHubOptionsTest(t, s, "ghopt-sf-author", store.UserRoleMember)

	proj := setupBoundGitHubOptionsProject(t, srv, s, gh.URL, admin.ID, 9003, "acme", "sf-repo")
	bindProjectRoleForGitHubOptionsTest(t, s, proj.ID, author.ID, store.ProjectRoleMember)

	const concurrency = 8
	path := "/api/v1/projects/" + proj.ID + "/github/options?kind=labels"
	results := make([]*httptest.ResponseRecorder, concurrency)
	var wg sync.WaitGroup
	wg.Add(concurrency)

	// Start the first caller and wait until it is inside the GitHub ListLabels call,
	// then launch the remaining callers concurrently so they all coalesce in singleflight.
	go func() {
		defer wg.Done()
		results[0] = doRequestAsUser(t, srv, author, http.MethodGet, path, nil)
	}()
	<-inFlight

	for i := 1; i < concurrency; i++ {
		idx := i
		go func() {
			defer wg.Done()
			results[idx] = doRequestAsUser(t, srv, author, http.MethodGet, path, nil)
		}()
	}

	// Give concurrent callers a moment to enter singleflight, then release GitHub.
	time.Sleep(50 * time.Millisecond)
	close(release)
	wg.Wait()

	assert.Equal(t, int32(1), labelsCalls.Load(), "N concurrent cache misses must collapse to 1 GitHub call")
	for i, rr := range results {
		require.Equal(t, http.StatusOK, rr.Code, "caller %d: %s", i, rr.Body.String())
		var resp ProjectGitHubOptionsResponse
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
		assert.Equal(t, []string{"coalesced"}, resp.Values)
		assert.Empty(t, resp.Error)
	}
}

func TestProjectGitHubOptions_CacheIsolatedAcrossProjects(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()
	setGitHubOptionsExperiments(t, srv, true, true)

	now := time.Date(2026, 11, 29, 13, 0, 0, 0, time.UTC)
	srv.githubOptionsCache.now = func() time.Time { return now }
	srv.githubTokenCache.now = func() time.Time { return now }

	var repoACalls, repoBCalls atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/app", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":          42,
			"slug":        "iso-test-app",
			"permissions": map[string]string{"issues": "read", "metadata": "read"},
		})
	})
	mux.HandleFunc("/app/installations/9002/access_tokens", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"token":       "ghs_iso_token",
			"expires_at":  now.Add(time.Hour).Format(time.RFC3339),
			"permissions": map[string]string{"issues": "read", "metadata": "read"},
		})
	})
	mux.HandleFunc("/repos/acme/repo-a/labels", func(w http.ResponseWriter, r *http.Request) {
		repoACalls.Add(1)
		_ = json.NewEncoder(w).Encode([]map[string]string{{"name": "alpha-only"}})
	})
	mux.HandleFunc("/repos/acme/repo-b/labels", func(w http.ResponseWriter, r *http.Request) {
		repoBCalls.Add(1)
		_ = json.NewEncoder(w).Encode([]map[string]string{{"name": "beta-only"}})
	})
	gh := httptest.NewServer(mux)
	t.Cleanup(gh.Close)

	admin := createUserForGitHubOptionsTest(t, s, "ghopt-iso-admin", store.UserRoleAdmin)
	superRD, err := s.GetRoleDefinitionByName(ctx, store.SystemRoleSuperAdmin, store.RoleScopeSystem)
	require.NoError(t, err)
	_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: superRD.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      admin.ID,
		ScopeType:        store.RoleScopeSystem,
		CreatedBy:        store.SystemReconcileCreatedBy,
	})
	require.NoError(t, err)
	author := createUserForGitHubOptionsTest(t, s, "ghopt-iso-author", store.UserRoleMember)

	srv.mu.Lock()
	srv.config.GitHubAppConfig.APIBaseURL = gh.URL
	srv.config.GitHubAppConfig.AppID = 42
	srv.config.GitHubAppConfig.PrivateKey = generateTestGitHubAppKey(t)
	srv.mu.Unlock()

	var instID int64 = 9002
	require.NoError(t, s.CreateGitHubInstallation(ctx, &store.GitHubInstallation{
		InstallationID: instID,
		AccountLogin:   "acme",
		AccountType:    "Organization",
		AppID:          42,
		Repositories:   []string{"acme/repo-a", "acme/repo-b"},
		Status:         store.GitHubInstallationStatusActive,
	}))

	mkBoundProject := func(slug, repo string) *store.Project {
		remote := gh.URL + "/acme/" + repo
		bindingRaw, mErr := json.Marshal(githubInstallationBinding{
			InstallationID: instID,
			Remote:         util.NormalizeGitRemote(remote),
			BoundBy:        admin.ID,
			BoundAt:        now,
		})
		require.NoError(t, mErr)
		p := &store.Project{
			ID:                   tid(slug),
			Name:                 slug,
			Slug:                 slug,
			GitRemote:            remote,
			GitHubInstallationID: &instID,
			CreatedBy:            admin.ID,
			Created:              now,
			Updated:              now,
		}
		require.NoError(t, s.CreateProject(ctx, p))
		stored, gErr := s.GetProject(ctx, p.ID)
		require.NoError(t, gErr)
		stored.Annotations = map[string]string{githubInstallationBindingAnnotation: string(bindingRaw)}
		require.NoError(t, s.UpdateProject(ctx, stored))
		bindProjectRoleForGitHubOptionsTest(t, s, stored.ID, author.ID, store.ProjectRoleMember)
		return stored
	}

	projA := mkBoundProject("ghopt-iso-a", "repo-a")
	projB := mkBoundProject("ghopt-iso-b", "repo-b")

	rrA := doRequestAsUser(t, srv, author, http.MethodGet, "/api/v1/projects/"+projA.ID+"/github/options?kind=labels", nil)
	require.Equal(t, http.StatusOK, rrA.Code, rrA.Body.String())
	var respA ProjectGitHubOptionsResponse
	require.NoError(t, json.Unmarshal(rrA.Body.Bytes(), &respA))
	assert.Equal(t, []string{"alpha-only"}, respA.Values)

	rrB := doRequestAsUser(t, srv, author, http.MethodGet, "/api/v1/projects/"+projB.ID+"/github/options?kind=labels", nil)
	require.Equal(t, http.StatusOK, rrB.Code, rrB.Body.String())
	var respB ProjectGitHubOptionsResponse
	require.NoError(t, json.Unmarshal(rrB.Body.Bytes(), &respB))
	assert.Equal(t, []string{"beta-only"}, respB.Values)

	assert.Equal(t, int32(1), repoACalls.Load())
	assert.Equal(t, int32(1), repoBCalls.Load())
}

func TestProjectGitHubOptions_ScopedTokens(t *testing.T) {
	srv, s := testServer(t)
	setGitHubOptionsExperiments(t, srv, true, true)

	ownerID := tid("ghopt-tok-owner")
	projID := tid("ghopt-tok-proj")
	otherProjID := tid("ghopt-tok-other")
	createRS1Project(t, s, projID, ownerID)
	require.NoError(t, s.CreateProject(context.Background(), &store.Project{
		ID:      otherProjID,
		Name:    "ghopt-tok-other",
		Slug:    "ghopt-tok-other",
		Created: time.Now(),
		Updated: time.Now(),
	}))
	bindProjectRoleForGitHubOptionsTest(t, s, otherProjID, ownerID, store.ProjectRoleOwner)

	mintHub := func(scopes ...string) string {
		key, _, err := srv.uatService.CreateTokenWithParams(rs4MintContext(ownerID), CreateTokenParams{
			UserID: ownerID, Name: "ghopt-hub-" + tid("tok"), Boundary: hubBoundary(), Scopes: scopes,
		})
		require.NoError(t, err)
		return key
	}
	mintProj := func(targetProjID string, scopes ...string) string {
		key, _, err := srv.uatService.CreateTokenWithParams(rs4MintContext(ownerID), CreateTokenParams{
			UserID: ownerID, Name: "ghopt-proj-" + tid("tok"), Boundary: projectBoundary(targetProjID), Scopes: scopes,
		})
		require.NoError(t, err)
		return key
	}

	projTriggerCreateTok := mintProj(projID, "trigger:create")
	hubTriggerCreateTok := mintHub("trigger:create")
	projReadOnlyTok := mintProj(projID, "project:read")
	otherProjTok := mintProj(otherProjID, "trigger:create")
	hubUnrelatedTok := mintHub("template:read")

	path := "/api/v1/projects/" + projID + "/github/options?kind=commands_in_use"

	rec := doRequestWithToken(t, srv, projTriggerCreateTok, http.MethodGet, path, nil)
	assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	rec = doRequestWithToken(t, srv, hubTriggerCreateTok, http.MethodGet, path, nil)
	assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	rec = doRequestWithToken(t, srv, projReadOnlyTok, http.MethodGet, path, nil)
	assert.Equal(t, http.StatusForbidden, rec.Code, "project:read without trigger:create must fail: %s", rec.Body.String())

	rec = doRequestWithToken(t, srv, otherProjTok, http.MethodGet, path, nil)
	assert.Equal(t, http.StatusForbidden, rec.Code, "other-project boundary must fail: %s", rec.Body.String())

	rec = doRequestWithToken(t, srv, hubUnrelatedTok, http.MethodGet, path, nil)
	assert.Equal(t, http.StatusForbidden, rec.Code, "unrelated hub token must fail: %s", rec.Body.String())
}
