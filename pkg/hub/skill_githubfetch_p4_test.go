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
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/agent"
	"github.com/GoogleCloudPlatform/scion/pkg/artifacts/remotefetch"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/githubresolutioncache"
	"github.com/GoogleCloudPlatform/scion/pkg/githubfetch"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
)

// TestSkillsResolve_P4_CredentialsAndRefs covers private skill resolution via
// App, GH_REPO, GH_OWNER, and GITHUB_TOKEN across main, slashed branch, tag,
// and 40-hex SHA refs, asserting no token leaks into responses, logs, or DB rows.
func TestSkillsResolve_P4_CredentialsAndRefs(t *testing.T) {
	const (
		owner     = "acme"
		repo      = "private-skills"
		skillPath = "skills/deploy"
		shaMain   = "1111111111111111111111111111111111111111"
		shaSlash  = "2222222222222222222222222222222222222222"
		shaTag    = "3333333333333333333333333333333333333333"
		shaDirect = "4444444444444444444444444444444444444444"

		tokRepo  = "ghp_secret_repo_token_9549"
		tokOwner = "ghp_secret_owner_token_9549"
		tokDef   = "ghp_secret_default_token_9549"
		tokApp   = "ghs_minted_app_token_9549"
	)

	var (
		mu             sync.Mutex
		acceptedTokens = map[string]bool{
			tokRepo:  true,
			tokOwner: true,
			tokDef:   true,
			tokApp:   true,
		}
		lastAuthHeader string
		seenRawPaths   []string
	)

	mux := http.NewServeMux()
	mux.HandleFunc("/app", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":          1,
			"slug":        "p4-test-app",
			"permissions": map[string]string{"contents": "read", "metadata": "read"},
		})
	})
	mux.HandleFunc("/app/installations/", func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/access_tokens") {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"token":      tokApp,
			"expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
		})
	})
	mux.HandleFunc("/repos/"+owner+"/"+repo+"/", func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		tok := strings.TrimPrefix(auth, "Bearer ")
		mu.Lock()
		ok := strings.HasPrefix(auth, "Bearer ") && acceptedTokens[tok]
		lastAuthHeader = auth
		seenRawPaths = append(seenRawPaths, r.URL.EscapedPath())
		mu.Unlock()
		if !ok {
			http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
			return
		}

		escaped := r.URL.EscapedPath()
		switch {
		case escaped == "/repos/"+owner+"/"+repo+"/commits/main":
			w.Header().Set("ETag", `"etag-main"`)
			_, _ = w.Write([]byte(shaMain))
		case escaped == "/repos/"+owner+"/"+repo+"/commits/"+url.PathEscape("feat/x/y"):
			w.Header().Set("ETag", `"etag-slash"`)
			_, _ = w.Write([]byte(shaSlash))
		case escaped == "/repos/"+owner+"/"+repo+"/commits/v1.2.3":
			w.Header().Set("ETag", `"etag-tag"`)
			_, _ = w.Write([]byte(shaTag))
		case strings.HasPrefix(r.URL.Path, "/repos/"+owner+"/"+repo+"/git/trees/"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"sha":"tree1","truncated":false,"tree":[
				{"path":"SKILL.md","mode":"100644","type":"blob","sha":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","size":10},
				{"path":"run.sh","mode":"100755","type":"blob","sha":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","size":20}
			]}`))
		default:
			http.NotFound(w, r)
		}
	})
	gh := httptest.NewServer(mux)
	t.Cleanup(gh.Close)

	srv, s, alice, _, project := setupSkillAuthzTest(t)
	entClient := enttest.NewClient(t)
	srv.ghResolutionStore = NewGitHubResolutionStore(entClient)
	wireFakeSkillGitHub(srv, gh.URL)
	srv.config.GitHubAppConfig.AppID = 1
	srv.config.GitHubAppConfig.PrivateKey = generateTestGitHubAppKey(t)

	ctx := context.Background()
	const instID = int64(9001)
	require.NoError(t, s.CreateGitHubInstallation(ctx, &store.GitHubInstallation{
		InstallationID: instID,
		AccountLogin:   owner,
		AccountType:    "Organization",
		AppID:          1,
		Status:         store.GitHubInstallationStatusActive,
	}))
	bindProjectForTest(t, srv, s, project, instID, owner, repo)

	logs := captureJSONSlog(t)

	resolveOne := func(t *testing.T, uri string) (string, ResolveSkillsResponse) {
		t.Helper()
		rec := doRequestAsUser(t, srv, alice, http.MethodPost, "/api/v1/skills/resolve",
			ResolveSkillsRequest{Skills: []ResolveSkillRef{{URI: uri}}, ProjectID: project.ID})
		require.Equal(t, http.StatusOK, rec.Code, "body: %s\nlogs: %s", rec.Body.String(), logs())
		raw := rec.Body.String()
		var resp ResolveSkillsResponse
		require.NoError(t, json.Unmarshal([]byte(raw), &resp))
		return raw, resp
	}

	localBackend := secret.NewLocalBackend(s, srv.HubID(), "")
	setProjectSecrets := func(vals map[string]string) {
		b := &importCredSecretBackend{
			SecretBackend: localBackend,
			scope:         secret.ScopeProject,
			projectID:     project.ID,
			values:        vals,
		}
		srv.SetSecretBackend(b)
	}

	// 1. GH_OWNER__REPO takes precedence over GH_OWNER, App, GITHUB_TOKEN.
	setProjectSecrets(map[string]string{
		"GH_ACME__PRIVATE_SKILLS": tokRepo,
		"GH_ACME":                 tokOwner,
		"GITHUB_TOKEN":            tokDef,
	})
	raw, resp := resolveOne(t, "gh://"+owner+"/"+repo+"/deploy@main")
	require.Empty(t, resp.Errors)
	require.Len(t, resp.Resolved, 1)
	assert.Equal(t, safeShortSHA(shaMain), resp.Resolved[0].ResolvedVersion)
	mu.Lock()
	assert.Equal(t, "Bearer "+tokRepo, lastAuthHeader)
	mu.Unlock()
	assert.NotContains(t, raw, tokRepo)

	// 2. GH_OWNER takes precedence over App and GITHUB_TOKEN, with slashed branch ref.
	setProjectSecrets(map[string]string{
		"GH_ACME":      tokOwner,
		"GITHUB_TOKEN": tokDef,
	})
	raw, resp = resolveOne(t, "gh://"+owner+"/"+repo+"/deploy@feat/x/y")
	require.Empty(t, resp.Errors)
	require.Len(t, resp.Resolved, 1)
	assert.Equal(t, safeShortSHA(shaSlash), resp.Resolved[0].ResolvedVersion)
	mu.Lock()
	assert.Equal(t, "Bearer "+tokOwner, lastAuthHeader)
	assert.Contains(t, seenRawPaths, "/repos/"+owner+"/"+repo+"/commits/feat%2Fx%2Fy",
		"slashed branch ref must be path-escaped")
	mu.Unlock()
	assert.NotContains(t, raw, tokOwner)

	// 3. GitHub App takes precedence over GITHUB_TOKEN, with tag ref.
	setProjectSecrets(map[string]string{
		"GITHUB_TOKEN": tokDef,
	})
	raw, resp = resolveOne(t, "gh://"+owner+"/"+repo+"/deploy@v1.2.3")
	require.Empty(t, resp.Errors)
	require.Len(t, resp.Resolved, 1)
	assert.Equal(t, safeShortSHA(shaTag), resp.Resolved[0].ResolvedVersion)
	mu.Lock()
	assert.Equal(t, "Bearer "+tokApp, lastAuthHeader)
	mu.Unlock()
	assert.NotContains(t, raw, tokApp)

	// 4. GITHUB_TOKEN is used when no App installation is attached, with 40-hex SHA ref.
	project.GitHubInstallationID = nil
	require.NoError(t, s.UpdateProject(ctx, project))
	raw, resp = resolveOne(t, "gh://"+owner+"/"+repo+"/deploy@"+shaDirect)
	require.Empty(t, resp.Errors)
	require.Len(t, resp.Resolved, 1)
	assert.Equal(t, safeShortSHA(shaDirect), resp.Resolved[0].ResolvedVersion)
	mu.Lock()
	assert.Equal(t, "Bearer "+tokDef, lastAuthHeader)
	mu.Unlock()
	assert.NotContains(t, raw, tokDef)

	// Verify no token ever leaked into logs or DB rows.
	logBuf := logs()
	rows, err := entClient.GitHubResolutionCache.Query().All(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, rows)
	for _, secretTok := range []string{tokRepo, tokOwner, tokDef, tokApp} {
		assert.NotContains(t, logBuf, secretTok, "token must never appear in logs")
		for _, row := range rows {
			assert.NotContains(t, row.CacheKey, secretTok, "token must never appear in cache_key")
			assert.NotContains(t, row.TokenScope, secretTok, "token must never appear in token_scope")
			assert.NotContains(t, row.OriginalURI, secretTok, "token must never appear in original_uri")
		}
	}
}

// TestSkillsResolve_P4_ScopeSharingAndIsolation verifies:
//   - Two projects linked to the same GitHub App installation share a cache entry.
//   - A different installation, different PAT, or anonymous request never hits another scope's entry.
//   - A requester failing canUseProjectGitHubToken gets "forbidden" BEFORE any cache read.
func TestSkillsResolve_P4_ScopeSharingAndIsolation(t *testing.T) {
	const (
		owner     = "acme"
		repo      = "shared-repo"
		skillPath = "skills/widget"
		uri       = "gh://" + owner + "/" + repo + "/widget@main"
		sha       = "5555555555555555555555555555555555555555"
		instA     = int64(7001)
		instB     = int64(7002)
	)

	var apiCalls atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc("/app", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":          1,
			"slug":        "p4-scope-app",
			"permissions": map[string]string{"contents": "read", "metadata": "read"},
		})
	})
	mux.HandleFunc("/app/installations/", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"token":      "ghs_inst_tok_" + r.URL.Path,
			"expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
		})
	})
	mux.HandleFunc("/repos/"+owner+"/"+repo+"/commits/main", func(w http.ResponseWriter, r *http.Request) {
		apiCalls.Add(1)
		_, _ = w.Write([]byte(sha))
	})
	mux.HandleFunc(ghTreeTestPath(owner, repo, sha, skillPath), func(w http.ResponseWriter, r *http.Request) {
		apiCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(ghTreeTestSingleFile))
	})
	gh := httptest.NewServer(mux)
	t.Cleanup(gh.Close)

	srv, s, alice, bob, projectA1 := setupSkillAuthzTest(t)
	srv.ghResolutionStore = NewGitHubResolutionStore(enttest.NewClient(t))
	wireFakeSkillGitHub(srv, gh.URL)
	srv.config.GitHubAppConfig.AppID = 1
	srv.config.GitHubAppConfig.PrivateKey = generateTestGitHubAppKey(t)

	ctx := context.Background()
	for _, id := range []int64{instA, instB} {
		require.NoError(t, s.CreateGitHubInstallation(ctx, &store.GitHubInstallation{
			InstallationID: id, AccountLogin: owner, AccountType: "Organization", AppID: 1, Status: store.GitHubInstallationStatusActive,
		}))
	}

	makeProjectForAlice := func(slug string, instID *int64) *store.Project {
		p := &store.Project{
			ID:        tid("proj-" + slug),
			Name:      slug,
			Slug:      slug,
			OwnerID:   alice.ID,
			CreatedBy: alice.ID,
			Created:   time.Now(),
			Updated:   time.Now(),
		}
		require.NoError(t, s.CreateProject(ctx, p))
		srv.seedProjectCreatorMembership(ctx, p)
		if instID != nil {
			bindProjectForTest(t, srv, s, p, *instID, owner, repo)
		}
		return p
	}

	bindProjectForTest(t, srv, s, projectA1, instA, owner, repo)
	instAPtr, instBPtr := instA, instB
	projectA2 := makeProjectForAlice("proj-a2", &instAPtr)
	projectB := makeProjectForAlice("proj-b", &instBPtr)
	projectPAT := makeProjectForAlice("proj-pat", nil)
	projectAnon := makeProjectForAlice("proj-anon", nil)

	resolve := func(t *testing.T, user *store.User, projID string) ResolveSkillsResponse {
		t.Helper()
		rec := doRequestAsUser(t, srv, user, http.MethodPost, "/api/v1/skills/resolve",
			ResolveSkillsRequest{Skills: []ResolveSkillRef{{URI: uri}}, ProjectID: projID})
		require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
		var resp ResolveSkillsResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
		return resp
	}

	// 1. projectA1 populates cache for app:7001.
	resp := resolve(t, alice, projectA1.ID)
	require.Len(t, resp.Resolved, 1)
	require.Equal(t, int64(2), apiCalls.Load())

	// 2. projectA2 on the SAME installation shares the cache entry (0 new calls).
	resp = resolve(t, alice, projectA2.ID)
	require.Len(t, resp.Resolved, 1)
	assert.Equal(t, int64(2), apiCalls.Load(), "two projects on the same installation must share the cache entry")

	// 3. Unauthorized user (bob) gets forbidden BEFORE any cache read even though app:7001 is warm.
	resp = resolve(t, bob, projectA1.ID)
	require.Empty(t, resp.Resolved)
	require.Len(t, resp.Errors, 1)
	assert.Equal(t, agent.SkillErrCodeForbidden, resp.Errors[0].Code)
	assert.Equal(t, int64(2), apiCalls.Load())

	// 4. Different installation (app:7002) misses and calls GitHub.
	resp = resolve(t, alice, projectB.ID)
	require.Len(t, resp.Resolved, 1)
	assert.Equal(t, int64(4), apiCalls.Load(), "different installation must not hit app:7001 cache")

	// 5. Different PAT (secret:<hmac>) misses and calls GitHub.
	useReimportCredBackend(srv, secret.ScopeProject, projectPAT.ID, map[string]string{
		"GITHUB_TOKEN": "ghp_isolated_pat_token",
	})
	resp = resolve(t, alice, projectPAT.ID)
	require.Len(t, resp.Resolved, 1)
	assert.Equal(t, int64(6), apiCalls.Load(), "PAT scope must not hit App cache")

	// 6. Anonymous project misses and calls GitHub.
	resp = resolve(t, alice, projectAnon.ID)
	require.Len(t, resp.Resolved, 1)
	assert.Equal(t, int64(8), apiCalls.Load(), "anon scope must not hit credentialed cache")
}

// TestSkillsResolve_P4_RevocationStaleAndETag304 verifies:
//   - Refresh sends If-None-Match; 304 extends TTL without re-listing tree.
//   - For a credentialed scope, transient failure (5xx / 429) serves stale.
//   - For a credentialed scope, authoritative 404/401/403 deletes all {host,owner,repo,scope}
//     rows, writes 1-minute negative memo, and is NOT served stale.
func TestSkillsResolve_P4_RevocationStaleAndETag304(t *testing.T) {
	const (
		owner     = "acme"
		repo      = "revocation-repo"
		skillPath = "skills/s"
		uri       = "gh://" + owner + "/" + repo + "/s@main"
		sha       = "6666666666666666666666666666666666666666"
		pat       = "ghp_revocation_test_pat"
	)

	var (
		mode        atomic.Int32 // 0=200, 1=304, 2=500, 3=404
		commitCalls atomic.Int64
		treeCalls   atomic.Int64
		gotINM      atomic.Value
	)
	gotINM.Store("")

	mux := http.NewServeMux()
	mux.HandleFunc("/repos/"+owner+"/"+repo+"/commits/main", func(w http.ResponseWriter, r *http.Request) {
		commitCalls.Add(1)
		gotINM.Store(r.Header.Get("If-None-Match"))
		switch mode.Load() {
		case 1:
			w.Header().Set("ETag", `"etag-v1"`)
			w.WriteHeader(http.StatusNotModified)
		case 2:
			w.WriteHeader(http.StatusInternalServerError)
		case 3:
			http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
		default:
			w.Header().Set("ETag", `"etag-v1"`)
			_, _ = w.Write([]byte(sha))
		}
	})
	mux.HandleFunc(ghTreeTestPath(owner, repo, sha, skillPath), func(w http.ResponseWriter, _ *http.Request) {
		treeCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(ghTreeTestSingleFile))
	})
	gh := httptest.NewServer(mux)
	t.Cleanup(gh.Close)

	srv, _, alice, _, project := setupSkillAuthzTest(t)
	entClient := enttest.NewClient(t)
	srv.ghResolutionStore = NewGitHubResolutionStore(entClient)
	wireFakeSkillGitHub(srv, gh.URL)
	useReimportCredBackend(srv, secret.ScopeProject, project.ID, map[string]string{
		"GITHUB_TOKEN": pat,
	})

	ctx := context.Background()
	cred := srv.githubCredential(ctx, ghCredRequest{
		Scope: store.TemplateScopeProject, ScopeID: project.ID, Owner: owner, Repo: repo,
	})
	scope := cred.EffectiveScope()
	require.True(t, strings.HasPrefix(scope, "secret:"))

	resolve := func(t *testing.T) ResolveSkillsResponse {
		t.Helper()
		rec := doRequestAsUser(t, srv, alice, http.MethodPost, "/api/v1/skills/resolve",
			ResolveSkillsRequest{Skills: []ResolveSkillRef{{URI: uri}}, ProjectID: project.ID})
		require.Equal(t, http.StatusOK, rec.Code)
		var resp ResolveSkillsResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
		return resp
	}

	// 1. Initial resolve populates ref (with ETag) + tree.
	resp := resolve(t)
	require.Len(t, resp.Resolved, 1)
	require.Equal(t, int64(1), commitCalls.Load())
	require.Equal(t, int64(1), treeCalls.Load())

	ep := srv.skillGitHubEndpoint()
	refKey := githubfetch.RefCacheKey(ep.APIHost(), owner, repo, "main", scope)

	// Expire the ref row so the next call revalidates.
	expireRef := func() {
		row, err := srv.ghResolutionStore.load(ctx, refKey)
		require.NoError(t, err)
		require.NotNil(t, row)
		row.ExpiresAt = time.Now().Add(-time.Minute)
		require.NoError(t, srv.ghResolutionStore.Put(ctx, refKey, *row))
	}

	// 2. Refresh sends If-None-Match; 304 extends TTL without re-listing tree.
	expireRef()
	mode.Store(1)
	resp = resolve(t)
	require.Len(t, resp.Resolved, 1)
	assert.Equal(t, `"etag-v1"`, gotINM.Load())
	assert.Equal(t, int64(2), commitCalls.Load())
	assert.Equal(t, int64(1), treeCalls.Load(), "304 must extend TTL without re-listing tree")

	// Ref row should now be fresh again (next resolve makes 0 GitHub calls).
	resp = resolve(t)
	require.Len(t, resp.Resolved, 1)
	assert.Equal(t, int64(2), commitCalls.Load(), "extended TTL must serve fresh cache hit")

	// 3. Transient 5xx serves stale entry for credentialed scope.
	expireRef()
	mode.Store(2)
	resp = resolve(t)
	require.Len(t, resp.Resolved, 1, "5xx must serve stale entry")
	assert.Equal(t, safeShortSHA(sha), resp.Resolved[0].ResolvedVersion)

	// 4. Authoritative 404 for credentialed scope deletes ref+tree rows and is NOT served stale.
	// Step 3's transient 5xx activated refresh-failure backoff; clear it to
	// simulate backoff expiry before the next revalidation sees the revoked 404.
	srv.clearGHRefreshFailure(refKey + ":" + skillPath)
	expireRef()
	mode.Store(3)
	resp = resolve(t)
	require.Empty(t, resp.Resolved, "revoked 404 must NOT serve stale entry for credentialed scope")
	require.Len(t, resp.Errors, 1)
	assert.Equal(t, agent.SkillErrCodeNotFound, resp.Errors[0].Code)

	count, err := entClient.GitHubResolutionCache.Query().
		Where(githubresolutioncache.TokenScopeEQ(scope)).
		Count(ctx)
	require.NoError(t, err)
	assert.Zero(t, count, "authoritative 404 must delete both ref and tree rows for the scope")

	// 5. Negative memo absorbs the immediate retry (0 new GitHub calls).
	callsBefore := commitCalls.Load()
	resp = resolve(t)
	require.Len(t, resp.Errors, 1)
	assert.Equal(t, agent.SkillErrCodeNotFound, resp.Errors[0].Code)
	assert.Equal(t, callsBefore, commitCalls.Load(), "negative memo must absorb immediate retry")
}

// TestSkillsResolve_P4_HostedRefusesDenylistedAddress verifies that hosted Hub
// skill resolution (s.workstation == false, production remotefetch Doer) reaches
// the IP denylist and refuses loopback addresses (ReasonDeniedAddress) rather
// than failing earlier on scheme/port checks or talking to loopback via a bare
// http.Client.
func TestSkillsResolve_P4_HostedRefusesDenylistedAddress(t *testing.T) {
	srv, _, alice, _, project := setupSkillAuthzTest(t)
	srv.workstation = false
	srv.skillGitHubDoer = nil // production remotefetch.NetworkVetted path
	// Use https://127.0.0.1 (default port 443) so the request passes both the
	// HTTPS scheme check and the port-443 check and is refused specifically by
	// NetworkVetted's IP denylist (ReasonDeniedAddress).
	srv.config.GitHubAppConfig.APIBaseURL = "https://127.0.0.1"
	srv.config.GitHubAppConfig.RawBaseURL = "https://127.0.0.1"

	// Verify the production Doer rejects https://127.0.0.1 specifically at the
	// IP denylist (ReasonDeniedAddress), not earlier on scheme or port checks.
	ep := srv.skillGitHubEndpoint()
	_, err := srv.skillGitHubDoerForEndpoint(ep).Open(context.Background(), githubfetch.Request{
		URL: ep.APIBase + "/repos/acme/repo/commits/main",
	})
	require.Error(t, err)
	var fe *remotefetch.Error
	require.ErrorAs(t, err, &fe, "hosted NetworkVetted must return a remotefetch.Error")
	assert.Equal(t, remotefetch.ReasonDeniedAddress, fe.Reason,
		"hosted NetworkVetted must refuse https://127.0.0.1 at the IP denylist (not scheme/port)")

	rec := doRequestAsUser(t, srv, alice, http.MethodPost, "/api/v1/skills/resolve",
		ResolveSkillsRequest{
			Skills:    []ResolveSkillRef{{URI: "gh://acme/repo/s@main"}},
			ProjectID: project.ID,
		})
	require.Equal(t, http.StatusOK, rec.Code)
	var resp ResolveSkillsResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
	require.Empty(t, resp.Resolved)
	require.Len(t, resp.Errors, 1)
	assert.Equal(t, agent.SkillErrCodeResolveFailed, resp.Errors[0].Code)
}

// TestSkillsResolve_P4_SharedCooldownWithReimport verifies that a rate limit
// recorded on Hub skills activates the cooldown for that exact principal scope
// ("app:<id>") and is immediately observed by template reimport (and vice versa),
// without affecting other scopes.
func TestSkillsResolve_P4_SharedCooldownWithReimport(t *testing.T) {
	const instID = int64(8181)
	srv, s, _, _, project := setupSkillAuthzTest(t)
	srv.ghResolutionStore = NewGitHubResolutionStore(enttest.NewClient(t))
	clock := &ghCooldownClock{t: time.Now()}
	srv.ghNow = clock.Now
	srv.ghCooldown = githubfetch.NewCooldown(clock.Now)

	mux := http.NewServeMux()
	mux.HandleFunc("/app", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":          1,
			"slug":        "p4-shared-cd-app",
			"permissions": map[string]string{"contents": "read", "metadata": "read"},
		})
	})
	mux.HandleFunc("/app/installations/", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"token":      "ghs_shared_cd_tok",
			"expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
		})
	})
	mux.HandleFunc("/repos/acme/limited/", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "45")
		w.WriteHeader(http.StatusTooManyRequests)
	})
	gh := httptest.NewServer(mux)
	t.Cleanup(gh.Close)
	wireFakeSkillGitHub(srv, gh.URL)
	srv.config.GitHubAppConfig.AppID = 1
	srv.config.GitHubAppConfig.PrivateKey = generateTestGitHubAppKey(t)

	ctx := context.Background()
	require.NoError(t, s.CreateGitHubInstallation(ctx, &store.GitHubInstallation{
		InstallationID: instID, AccountLogin: "acme", AccountType: "Organization", AppID: 1, Status: store.GitHubInstallationStatusActive,
	}))
	bindProjectForTest(t, srv, s, project, instID, "acme", "limited")

	// Trigger 429 on skill resolution.
	_, err := srv.resolveGitHubSkill(ctx, "gh://acme/limited/s@main", project.ID, nil)
	var ghe *githubfetch.Error
	require.ErrorAs(t, err, &ghe)
	require.Equal(t, githubfetch.KindRateLimited, ghe.Kind)

	// Reimport uses the same githubCredential -> Credential.Scope ("app:8181:acme/limited")
	// and the same srv.githubCooldown().
	reimportCred := srv.githubCredential(ctx, ghCredRequest{
		Scope: store.TemplateScopeProject, ScopeID: project.ID, Owner: "acme", Repo: "limited",
	})
	assert.Equal(t, "app:"+strconv.FormatInt(instID, 10)+":acme/limited", reimportCred.Scope)
	_, active := srv.githubCooldown().Active(reimportCred.EffectiveScope())
	assert.True(t, active, "cooldown triggered by skills must be active for reimport on the same principal")

	_, otherActive := srv.githubCooldown().Active(githubfetch.AnonScope)
	assert.False(t, otherActive, "cooldown must not leak to anon scope")
}

// TestSkillsResolve_P4_PerRequestCredentialMemo verifies R1: resolving N warm
// gh:// URIs in one repo for one project performs only one pass of SecretBackend
// Get calls (including for anon/absent results), while a URI in a different repo
// in the same batch performs its own lookup.
func TestSkillsResolve_P4_PerRequestCredentialMemo(t *testing.T) {
	const (
		owner = "acme"
		repoA = "repo-a"
		repoB = "repo-b"
		sha   = "7777777777777777777777777777777777777777"
		pat   = "ghp_memo_test_pat"
	)

	t.Run("PAT project deduplicates same repo and separates other repo", func(t *testing.T) {
		srv, _, alice, _, project := setupSkillAuthzTest(t)
		srv.ghResolutionStore = NewGitHubResolutionStore(enttest.NewClient(t))
		wireFakeSkillGitHub(srv, "https://api.github.com")

		backend, _ := useReimportCredBackend(srv, secret.ScopeProject, project.ID, map[string]string{
			"GITHUB_TOKEN": pat,
		})
		cred := srv.githubCredential(context.Background(), ghCredRequest{
			Scope: store.TemplateScopeProject, ScopeID: project.ID, Owner: owner, Repo: repoA,
		})
		scope := cred.EffectiveScope()
		require.True(t, strings.HasPrefix(scope, "secret:"))

		// Seed 4 warm skills in repoA (mixed case owner/repo) and 1 in repoB.
		uris := []string{
			"gh://acme/repo-a/s1@main",
			"gh://Acme/Repo-A/s2@main",
			"gh://ACME/REPO-A/s3@main",
			"gh://acme/repo-a/s4@main",
			"gh://acme/repo-b/s5@main",
		}
		for _, u := range uris {
			seedGHSkillCache(t, srv, u, scope, sha, `"e1"`, time.Now().Add(time.Hour), nil)
		}

		// Reset counter right before the batch resolve.
		backend.gets = 0
		refs := make([]ResolveSkillRef, len(uris))
		for i, u := range uris {
			refs[i] = ResolveSkillRef{URI: u}
		}
		rec := doRequestAsUser(t, srv, alice, http.MethodPost, "/api/v1/skills/resolve",
			ResolveSkillsRequest{Skills: refs, ProjectID: project.ID})
		require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
		var resp ResolveSkillsResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
		require.Empty(t, resp.Errors)
		require.Len(t, resp.Resolved, len(uris))

		// One lookup pass for (project, acme/repo-a) = 3 Gets (GH_ACME__REPO_A,
		// GH_ACME, GITHUB_TOKEN) + one lookup pass for (project, acme/repo-b) = 3 Gets.
		// Without per-request memoization, 5 URIs would perform 15 Gets.
		assert.Equal(t, 6, backend.gets, "4 URIs in repo-a + 1 in repo-b must do exactly 2 credential lookup passes")
	})

	t.Run("anon project memoizes absent credentials across same repo", func(t *testing.T) {
		srv, _, alice, _, project := setupSkillAuthzTest(t)
		srv.ghResolutionStore = NewGitHubResolutionStore(enttest.NewClient(t))
		wireFakeSkillGitHub(srv, "https://api.github.com")

		backend, _ := useReimportCredBackend(srv, secret.ScopeProject, project.ID, nil)
		uris := []string{
			"gh://acme/repo-a/s1@main",
			"gh://acme/repo-a/s2@main",
			"gh://acme/repo-a/s3@main",
			"gh://acme/repo-a/s4@main",
		}
		for _, u := range uris {
			seedGHSkillCache(t, srv, u, githubfetch.AnonScope, sha, `"e1"`, time.Now().Add(time.Hour), nil)
		}

		backend.gets = 0
		refs := make([]ResolveSkillRef, len(uris))
		for i, u := range uris {
			refs[i] = ResolveSkillRef{URI: u}
		}
		rec := doRequestAsUser(t, srv, alice, http.MethodPost, "/api/v1/skills/resolve",
			ResolveSkillsRequest{Skills: refs, ProjectID: project.ID})
		require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
		var resp ResolveSkillsResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
		require.Empty(t, resp.Errors)
		require.Len(t, resp.Resolved, len(uris))

		// Exactly 1 lookup pass (3 Gets: GH_ACME__REPO_A, GH_ACME, GITHUB_TOKEN)
		// for all 4 URIs, not 12.
		assert.Equal(t, 3, backend.gets, "absent/anon credentials must be memoized per repo within a request")
	})
}

type ghFuncDoer func(ctx context.Context, req githubfetch.Request) (*githubfetch.Response, error)

func (f ghFuncDoer) Open(ctx context.Context, req githubfetch.Request) (*githubfetch.Response, error) {
	return f(ctx, req)
}

// TestSkillsResolve_P4_CredentialedStaleTimeoutBackoff verifies R1 (fix round 3):
//   - When GitHub hangs longer than the caller's deadline on a credentialed stale
//     revalidation (returning remotefetch.ReasonTimeout through the production
//     retry path), (a) the first call serves the stale entry once
//     hubGHStaleRevalidateTimeout fires (well before the caller's deadline), and
//     (b) after the detached flight drains and records transient backoff inside
//     the flight, a second call serves stale with 0 new upstream calls.
//   - If an authoritative denial (404) arrives in the detached flight after
//     hubGHStaleRevalidateTimeout already served stale, the flight deletes the
//     cached rows and records the negative memo so the next request is not served.
func TestSkillsResolve_P4_CredentialedStaleTimeoutBackoff(t *testing.T) {
	t.Run("hang_serves_stale_and_records_backoff", func(t *testing.T) {
		const (
			owner     = "acme"
			repo      = "hanging-repo"
			skillPath = "skills/s"
			uri       = "gh://" + owner + "/" + repo + "/s@main"
			sha       = "8888888888888888888888888888888888888888"
			pat       = "ghp_timeout_backoff_pat"
		)

		origTimeout := hubGHStaleRevalidateTimeout
		hubGHStaleRevalidateTimeout = 40 * time.Millisecond
		t.Cleanup(func() { hubGHStaleRevalidateTimeout = origTimeout })

		var upstreamCalls atomic.Int64
		srv, _, _, _, project := setupSkillAuthzTest(t)
		srv.ghResolutionStore = NewGitHubResolutionStore(enttest.NewClient(t))
		// Doer hangs 250ms per attempt (longer than the 150ms caller deadline)
		// and returns remotefetch.ReasonTimeout so githubfetch.Client exercises
		// its real KindTimeout + retry path.
		srv.skillGitHubDoer = ghFuncDoer(func(ctx context.Context, _ githubfetch.Request) (*githubfetch.Response, error) {
			upstreamCalls.Add(1)
			select {
			case <-time.After(250 * time.Millisecond):
				return nil, &remotefetch.Error{Reason: remotefetch.ReasonTimeout, Detail: "upstream hung"}
			case <-ctx.Done():
				return nil, &remotefetch.Error{Reason: remotefetch.ReasonTimeout, Detail: ctx.Err().Error()}
			}
		})

		useReimportCredBackend(srv, secret.ScopeProject, project.ID, map[string]string{
			"GITHUB_TOKEN": pat,
		})
		cred := srv.githubCredential(context.Background(), ghCredRequest{
			Scope: store.TemplateScopeProject, ScopeID: project.ID, Owner: owner, Repo: repo,
		})
		scope := cred.EffectiveScope()
		seedGHSkillCache(t, srv, uri, scope, sha, `"e1"`, time.Now().Add(-time.Minute), nil)

		ep := srv.skillGitHubEndpoint()
		flightKey := githubfetch.RefCacheKey(ep.APIHost(), owner, repo, "main", scope) + ":" + skillPath

		// (a) Caller deadline (150ms) is shorter than upstream hang (250ms per
		// attempt, ~700ms with retry), yet the first call returns stale in ~40ms.
		callerCtx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		defer cancel()
		resp1, err := srv.resolveGitHubSkill(callerCtx, uri, project.ID, nil)
		require.NoError(t, err, "first call must serve stale before caller deadline expires")
		require.NotNil(t, resp1)
		assert.Equal(t, safeShortSHA(sha), resp1.ResolvedVersion)

		// Wait for the detached flight to finish its ReasonTimeout + retry and
		// record refresh-failure backoff inside the flight.
		require.Eventually(t, func() bool {
			return srv.recentGHRefreshFailure(flightKey)
		}, 3*time.Second, 20*time.Millisecond, "detached flight must record transient refresh-failure backoff")
		callsAfterDrain := upstreamCalls.Load()
		require.Equal(t, int64(2), callsAfterDrain, "production MaxRetries=1 must attempt initial + 1 retry on ReasonTimeout")

		// (b) Second call after the flight drains serves stale with 0 new upstream calls.
		resp2, err := srv.resolveGitHubSkill(context.Background(), uri, project.ID, nil)
		require.NoError(t, err)
		require.NotNil(t, resp2)
		assert.Equal(t, safeShortSHA(sha), resp2.ResolvedVersion)
		assert.Equal(t, callsAfterDrain, upstreamCalls.Load(),
			"second resolve within transient-failure backoff must not call hanging upstream again")
	})

	t.Run("denial_after_timer_purges_and_blocks_next", func(t *testing.T) {
		const (
			owner = "acme"
			repo  = "slow-deny-repo"
			uri   = "gh://" + owner + "/" + repo + "/s@main"
			sha   = "8888888888888888888888888888888888888889"
			pat   = "ghp_slow_deny_pat"
		)

		origTimeout := hubGHStaleRevalidateTimeout
		hubGHStaleRevalidateTimeout = 40 * time.Millisecond
		t.Cleanup(func() { hubGHStaleRevalidateTimeout = origTimeout })

		gate := make(chan struct{})
		t.Cleanup(func() {
			select {
			case <-gate:
			default:
				close(gate)
			}
		})

		srv, _, alice, _, project := setupSkillAuthzTest(t)
		entClient := enttest.NewClient(t)
		srv.ghResolutionStore = NewGitHubResolutionStore(entClient)
		srv.skillGitHubDoer = ghFuncDoer(func(ctx context.Context, _ githubfetch.Request) (*githubfetch.Response, error) {
			select {
			case <-gate:
				return nil, &remotefetch.Error{Reason: remotefetch.ReasonStatus, Status: http.StatusNotFound}
			case <-ctx.Done():
				return nil, &remotefetch.Error{Reason: remotefetch.ReasonTimeout, Detail: ctx.Err().Error()}
			}
		})

		useReimportCredBackend(srv, secret.ScopeProject, project.ID, map[string]string{
			"GITHUB_TOKEN": pat,
		})
		cred := srv.githubCredential(context.Background(), ghCredRequest{
			Scope: store.TemplateScopeProject, ScopeID: project.ID, Owner: owner, Repo: repo,
		})
		scope := cred.EffectiveScope()
		seedGHSkillCache(t, srv, uri, scope, sha, `"e1"`, time.Now().Add(-time.Minute), nil)

		resolve := func(t *testing.T) ResolveSkillsResponse {
			t.Helper()
			rec := doRequestAsUser(t, srv, alice, http.MethodPost, "/api/v1/skills/resolve",
				ResolveSkillsRequest{Skills: []ResolveSkillRef{{URI: uri}}, ProjectID: project.ID})
			require.Equal(t, http.StatusOK, rec.Code)
			var resp ResolveSkillsResponse
			require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
			return resp
		}

		// First call: revalidation timer fires at 40ms while flight is blocked -> serves stale.
		resp1 := resolve(t)
		require.Empty(t, resp1.Errors)
		require.Len(t, resp1.Resolved, 1)
		assert.Equal(t, safeShortSHA(sha), resp1.Resolved[0].ResolvedVersion)

		// Release the detached flight to receive 404 -> deletes all rows and writes negative memo.
		close(gate)
		require.Eventually(t, func() bool {
			n, err := entClient.GitHubResolutionCache.Query().
				Where(githubresolutioncache.TokenScopeEQ(scope)).
				Count(context.Background())
			return err == nil && n == 0
		}, 3*time.Second, 20*time.Millisecond, "detached flight denial must purge cached rows")

		// Next request must NOT be served stale; it gets the denial.
		resp2 := resolve(t)
		require.Empty(t, resp2.Resolved, "request after late denial must not be served stale")
		require.Len(t, resp2.Errors, 1)
		assert.Equal(t, agent.SkillErrCodeNotFound, resp2.Errors[0].Code)
	})
}

// TestSkillsResolve_P4_SHAPinnedTTLBoundsRevocationForNonAnon verifies O3:
// SHA-pinned (@<40-hex>) tree rows for non-anon scopes use the 30m fresh TTL
// (DefaultResolutionCacheTTL) rather than the 24h SHA TTL, while anon keeps 24h.
func TestSkillsResolve_P4_SHAPinnedTTLBoundsRevocationForNonAnon(t *testing.T) {
	const (
		owner     = "acme"
		repo      = "sha-ttl-repo"
		skillPath = "skills/s"
		sha       = "9999999999999999999999999999999999999999"
		uri       = "gh://" + owner + "/" + repo + "/s@" + sha
		pat       = "ghp_sha_ttl_pat"
	)

	mux := http.NewServeMux()
	mux.HandleFunc(ghTreeTestPath(owner, repo, sha, skillPath), func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(ghTreeTestSingleFile))
	})
	gh := httptest.NewServer(mux)
	t.Cleanup(gh.Close)

	srv, _, _, _, project := setupSkillAuthzTest(t)
	srv.ghResolutionStore = NewGitHubResolutionStore(enttest.NewClient(t))
	wireFakeSkillGitHub(srv, gh.URL)

	fixedNow := time.Now().UTC().Truncate(time.Second)
	srv.ghNow = func() time.Time { return fixedNow }
	srv.ghRandFloat64 = func() float64 { return 0.5 } // 0% jitter = exact nominal TTL

	ctx := context.Background()
	ep := srv.skillGitHubEndpoint()

	// 1. Anon SHA-pinned ref gets 24h TTL.
	_, err := srv.resolveGitHubSkill(ctx, uri, "", nil)
	require.NoError(t, err)
	anonKey := githubfetch.TreeCacheKey(ep.APIHost(), owner, repo, sha, skillPath, githubfetch.AnonScope)
	anonEntry, hit, err := srv.ghResolutionStore.Get(ctx, anonKey)
	require.NoError(t, err)
	require.True(t, hit)
	assert.WithinDuration(t, fixedNow.Add(agent.DefaultSHAResolutionCacheTTL), anonEntry.ExpiresAt, time.Second,
		"anon SHA-pinned tree row must keep 24h TTL")

	// 2. Credentialed SHA-pinned ref gets 30m fresh TTL.
	useReimportCredBackend(srv, secret.ScopeProject, project.ID, map[string]string{
		"GITHUB_TOKEN": pat,
	})
	cred := srv.githubCredential(ctx, ghCredRequest{
		Scope: store.TemplateScopeProject, ScopeID: project.ID, Owner: owner, Repo: repo,
	})
	_, err = srv.resolveGitHubSkill(ctx, uri, project.ID, nil)
	require.NoError(t, err)
	credKey := githubfetch.TreeCacheKey(ep.APIHost(), owner, repo, sha, skillPath, cred.EffectiveScope())
	credEntry, hit, err := srv.ghResolutionStore.Get(ctx, credKey)
	require.NoError(t, err)
	require.True(t, hit)
	assert.WithinDuration(t, fixedNow.Add(agent.DefaultResolutionCacheTTL), credEntry.ExpiresAt, time.Second,
		"non-anon SHA-pinned tree row must use 30m fresh TTL to bound revocation exposure")
}

// TestSkillsResolve_P4_BranchWrittenTreeExpiresForSHAPinned verifies R1 (fix round 2):
//   - Branch resolves write non-anon tree rows with DefaultResolutionCacheTTL (30m),
//     not the 24h SHA TTL, so a later SHA-pinned resolve reusing that TreeCacheKey
//     cannot serve stale metadata past 30m after credential revocation.
//   - A warm branch 304 Not Modified extends both the ref row and the tree row
//     without re-listing the tree (0 extra tree calls on 304 and on the follow-up).
//   - Once >30m has elapsed after the branch resolve (simulated via advancing the
//     branch-written row's age past its 30m expiry), a SHA-pinned resolve while
//     upstream returns 404 or 401 calls upstream, is not served, and deletes rows.
func TestSkillsResolve_P4_BranchWrittenTreeExpiresForSHAPinned(t *testing.T) {
	for _, tc := range []struct {
		name       string
		denyStatus int
		wantCode   string
	}{
		{name: "revoked_404", denyStatus: http.StatusNotFound, wantCode: agent.SkillErrCodeNotFound},
		{name: "revoked_401", denyStatus: http.StatusUnauthorized, wantCode: agent.SkillErrCodeCredentialRejected},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const (
				owner     = "acme"
				repo      = "branch-sha-ttl-repo"
				skillPath = "skills/s"
				sha       = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
				branchURI = "gh://" + owner + "/" + repo + "/s@main"
				shaURI    = "gh://" + owner + "/" + repo + "/s@" + sha
				pat       = "ghp_branch_sha_ttl_pat"
			)

			var (
				refMode     atomic.Int32 // 0=200, 1=304
				treeDeny    atomic.Bool
				commitCalls atomic.Int64
				treeCalls   atomic.Int64
			)

			mux := http.NewServeMux()
			mux.HandleFunc("/repos/"+owner+"/"+repo+"/commits/main", func(w http.ResponseWriter, _ *http.Request) {
				commitCalls.Add(1)
				if refMode.Load() == 1 {
					w.Header().Set("ETag", `"etag-branch-1"`)
					w.WriteHeader(http.StatusNotModified)
					return
				}
				w.Header().Set("ETag", `"etag-branch-1"`)
				_, _ = w.Write([]byte(sha))
			})
			mux.HandleFunc(ghTreeTestPath(owner, repo, sha, skillPath), func(w http.ResponseWriter, _ *http.Request) {
				treeCalls.Add(1)
				if treeDeny.Load() {
					http.Error(w, `{"message":"denied"}`, tc.denyStatus)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(ghTreeTestSingleFile))
			})
			gh := httptest.NewServer(mux)
			t.Cleanup(gh.Close)

			srv, _, alice, _, project := setupSkillAuthzTest(t)
			entClient := enttest.NewClient(t)
			srv.ghResolutionStore = NewGitHubResolutionStore(entClient)
			wireFakeSkillGitHub(srv, gh.URL)
			useReimportCredBackend(srv, secret.ScopeProject, project.ID, map[string]string{
				"GITHUB_TOKEN": pat,
			})

			now := time.Now().UTC().Truncate(time.Second)
			srv.ghNow = func() time.Time { return now }
			srv.ghRandFloat64 = func() float64 { return 0.5 } // exact nominal TTL

			ctx := context.Background()
			ep := srv.skillGitHubEndpoint()
			cred := srv.githubCredential(ctx, ghCredRequest{
				Scope: store.TemplateScopeProject, ScopeID: project.ID, Owner: owner, Repo: repo,
			})
			scope := cred.EffectiveScope()
			refKey := githubfetch.RefCacheKey(ep.APIHost(), owner, repo, "main", scope)
			treeKey := githubfetch.TreeCacheKey(ep.APIHost(), owner, repo, sha, skillPath, scope)

			resolve := func(t *testing.T, u string) ResolveSkillsResponse {
				t.Helper()
				rec := doRequestAsUser(t, srv, alice, http.MethodPost, "/api/v1/skills/resolve",
					ResolveSkillsRequest{Skills: []ResolveSkillRef{{URI: u}}, ProjectID: project.ID})
				require.Equal(t, http.StatusOK, rec.Code)
				var resp ResolveSkillsResponse
				require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
				return resp
			}

			// 1. Branch resolve populates ref + tree; tree row MUST have 30m TTL (not 24h).
			resp := resolve(t, branchURI)
			require.Len(t, resp.Resolved, 1)
			require.Equal(t, int64(1), commitCalls.Load())
			require.Equal(t, int64(1), treeCalls.Load())

			treeRow, err := srv.ghResolutionStore.load(ctx, treeKey)
			require.NoError(t, err)
			require.NotNil(t, treeRow)
			assert.WithinDuration(t, now.Add(agent.DefaultResolutionCacheTTL), treeRow.ExpiresAt, time.Second,
				"branch-written non-anon tree row must use 30m TTL, not 24h")

			// 2. Warm branch 304: expire both ref and tree rows, return 304 on ref.
			// Must make 0 extra tree calls AND extend tree row ExpiresAt so the
			// subsequent branch resolve hits cache with 0 commit and 0 tree calls.
			refRow, err := srv.ghResolutionStore.load(ctx, refKey)
			require.NoError(t, err)
			require.NotNil(t, refRow)
			refRow.ExpiresAt = time.Now().Add(-time.Minute)
			require.NoError(t, srv.ghResolutionStore.Put(ctx, refKey, *refRow))
			treeRow.ExpiresAt = time.Now().Add(-time.Minute)
			require.NoError(t, srv.ghResolutionStore.Put(ctx, treeKey, *treeRow))

			refMode.Store(1)
			resp = resolve(t, branchURI)
			require.Len(t, resp.Resolved, 1)
			assert.Equal(t, int64(2), commitCalls.Load())
			assert.Equal(t, int64(1), treeCalls.Load(), "304 must NOT re-list tree")

			// Follow-up branch resolve must hit fresh ref + refreshed tree with 0 API calls.
			resp = resolve(t, branchURI)
			require.Len(t, resp.Resolved, 1)
			assert.Equal(t, int64(2), commitCalls.Load())
			assert.Equal(t, int64(1), treeCalls.Load(), "warm branch resolve after 304 must make 0 tree calls")

			// 3. Simulate >30m elapsing since the branch-written tree row was written/refreshed:
			// backdate the row by 31m (beyond its 30m TTL, well under 24h) while upstream denies.
			treeRow, err = srv.ghResolutionStore.load(ctx, treeKey)
			require.NoError(t, err)
			require.NotNil(t, treeRow)
			treeRow.ExpiresAt = treeRow.ExpiresAt.Add(-31 * time.Minute)
			require.NoError(t, srv.ghResolutionStore.Put(ctx, treeKey, *treeRow))

			treeDeny.Store(true)
			resp = resolve(t, shaURI)
			require.Empty(t, resp.Resolved, "SHA-pinned resolve >30m after branch write must NOT serve stale tree row")
			require.Len(t, resp.Errors, 1)
			assert.Equal(t, tc.wantCode, resp.Errors[0].Code)
			assert.Equal(t, int64(2), treeCalls.Load(), "SHA-pinned resolve must call upstream after 30m expiry")

			count, err := entClient.GitHubResolutionCache.Query().
				Where(githubresolutioncache.TokenScopeEQ(scope)).
				Count(ctx)
			require.NoError(t, err)
			assert.Zero(t, count, "revocation denial on SHA-pinned resolve must delete cached rows for scope")
		})
	}
}

// TestSkillsResolve_P4_ListTreeNotFoundDeletesOnlyPath verifies O1 (fix rounds 2 & 3):
//   - A 404 from ListTree when ResolveRefConditional succeeded in THIS flight
//     (refProven == true) deletes only that path's tree row and records the
//     negative memo without wiping other cached ref/tree rows for {host, owner, repo, scope}.
//   - A 404 from ListTree when the ref was NOT proven in this flight (fresh ref
//     row cached before credential revocation) purges the entire repo/scope cache
//     so a cached sibling skill is no longer servable.
//   - A 403 (forbidden) from ListTree still purges all cached rows for the scope.
func TestSkillsResolve_P4_ListTreeNotFoundDeletesOnlyPath(t *testing.T) {
	const (
		owner      = "acme"
		repo       = "path-404-repo"
		sha        = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		goodURI    = "gh://" + owner + "/" + repo + "/good@main"
		missingURI = "gh://" + owner + "/" + repo + "/missing@main"
		otherURI   = "gh://" + owner + "/" + repo + "/other@main"
		forbidURI  = "gh://" + owner + "/" + repo + "/forbid@main"
		pat        = "ghp_path_404_pat"
	)

	var (
		revoked      atomic.Bool
		missingCalls atomic.Int64
	)
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/"+owner+"/"+repo+"/commits/main", func(w http.ResponseWriter, _ *http.Request) {
		if revoked.Load() {
			http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(sha))
	})
	mux.HandleFunc(ghTreeTestPath(owner, repo, sha, "skills/good"), func(w http.ResponseWriter, _ *http.Request) {
		if revoked.Load() {
			http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(ghTreeTestSingleFile))
	})
	mux.HandleFunc(ghTreeTestPath(owner, repo, sha, "skills/missing"), func(w http.ResponseWriter, _ *http.Request) {
		missingCalls.Add(1)
		http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
	})
	mux.HandleFunc(ghTreeTestPath(owner, repo, sha, "skills/other"), func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
	})
	mux.HandleFunc(ghTreeTestPath(owner, repo, sha, "skills/forbid"), func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"message":"Forbidden"}`, http.StatusForbidden)
	})
	gh := httptest.NewServer(mux)
	t.Cleanup(gh.Close)

	srv, _, alice, _, project := setupSkillAuthzTest(t)
	entClient := enttest.NewClient(t)
	srv.ghResolutionStore = NewGitHubResolutionStore(entClient)
	wireFakeSkillGitHub(srv, gh.URL)
	useReimportCredBackend(srv, secret.ScopeProject, project.ID, map[string]string{
		"GITHUB_TOKEN": pat,
	})

	ctx := context.Background()
	ep := srv.skillGitHubEndpoint()
	cred := srv.githubCredential(ctx, ghCredRequest{
		Scope: store.TemplateScopeProject, ScopeID: project.ID, Owner: owner, Repo: repo,
	})
	scope := cred.EffectiveScope()
	refKey := githubfetch.RefCacheKey(ep.APIHost(), owner, repo, "main", scope)

	resolve := func(t *testing.T, u string) ResolveSkillsResponse {
		t.Helper()
		rec := doRequestAsUser(t, srv, alice, http.MethodPost, "/api/v1/skills/resolve",
			ResolveSkillsRequest{Skills: []ResolveSkillRef{{URI: u}}, ProjectID: project.ID})
		require.Equal(t, http.StatusOK, rec.Code)
		var resp ResolveSkillsResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
		return resp
	}

	// 1. Populate valid skill "good" (ref row + tree row = 2 rows).
	resp := resolve(t, goodURI)
	require.Len(t, resp.Resolved, 1)
	count, err := entClient.GitHubResolutionCache.Query().
		Where(githubresolutioncache.TokenScopeEQ(scope)).
		Count(ctx)
	require.NoError(t, err)
	require.Equal(t, 2, count)

	// 2. Expire the ref row so ResolveRefConditional runs and succeeds in THIS
	// flight (refProven == true). ListTree 404 for "missing" deletes only that
	// path's tree row, preserving ref + "good" tree rows (count == 2).
	refRow, err := srv.ghResolutionStore.load(ctx, refKey)
	require.NoError(t, err)
	require.NotNil(t, refRow)
	refRow.ExpiresAt = time.Now().Add(-time.Minute)
	require.NoError(t, srv.ghResolutionStore.Put(ctx, refKey, *refRow))

	resp = resolve(t, missingURI)
	require.Empty(t, resp.Resolved)
	require.Len(t, resp.Errors, 1)
	assert.Equal(t, agent.SkillErrCodeNotFound, resp.Errors[0].Code)
	assert.Equal(t, int64(1), missingCalls.Load())

	count, err = entClient.GitHubResolutionCache.Query().
		Where(githubresolutioncache.TokenScopeEQ(scope)).
		Count(ctx)
	require.NoError(t, err)
	assert.Equal(t, 2, count, "ListTree 404 after in-flight ResolveRef success must NOT wipe other cached rows")

	// Immediate retry of missing path is absorbed by the negative memo.
	resp = resolve(t, missingURI)
	require.Len(t, resp.Errors, 1)
	assert.Equal(t, agent.SkillErrCodeNotFound, resp.Errors[0].Code)
	assert.Equal(t, int64(1), missingCalls.Load(), "negative memo must absorb immediate retry of missing path")

	// 3. Fresh ref row + revoked credential: ref is NOT proven in this flight
	// (freshRef != nil), so ListTree 404 on "other" must purge the entire
	// repo/scope cache and prevent serving cached sibling "good".
	revoked.Store(true)
	resp = resolve(t, otherURI)
	require.Empty(t, resp.Resolved)
	require.Len(t, resp.Errors, 1)
	assert.Equal(t, agent.SkillErrCodeNotFound, resp.Errors[0].Code)

	count, err = entClient.GitHubResolutionCache.Query().
		Where(githubresolutioncache.TokenScopeEQ(scope)).
		Count(ctx)
	require.NoError(t, err)
	assert.Zero(t, count, "ListTree 404 without in-flight ref proof must purge all repo/scope rows")

	resp = resolve(t, goodURI)
	require.Empty(t, resp.Resolved, "cached sibling must NOT be servable after fresh-ref ListTree 404 purge")
	require.Len(t, resp.Errors, 1)
	assert.Equal(t, agent.SkillErrCodeNotFound, resp.Errors[0].Code)

	// 4. Re-populate and verify a 403 (forbidden) from ListTree wipes ALL rows.
	revoked.Store(false)
	srv.ghFailures.Clear(refKey + ":skills/good")
	resp = resolve(t, goodURI)
	require.Len(t, resp.Resolved, 1)

	resp = resolve(t, forbidURI)
	require.Empty(t, resp.Resolved)
	require.Len(t, resp.Errors, 1)
	assert.Equal(t, agent.SkillErrCodeCredentialRejected, resp.Errors[0].Code)

	count, err = entClient.GitHubResolutionCache.Query().
		Where(githubresolutioncache.TokenScopeEQ(scope)).
		Count(ctx)
	require.NoError(t, err)
	assert.Zero(t, count, "ListTree 403 must wipe all cached rows for the repo/scope")
}

// TestSkillsResolve_P4_AppScopeIsolatedAcrossProjectsOnSameInstallation verifies
// Security M1: two projects sharing one GitHub App installation are each bound
// to their own repository. Project A (bound to acme/repo-a) must NOT read
// Project B's cached private listing for acme/repo-b, and Project A's 404 must
// NOT purge Project B's cached rows or set Project B's denial memo.
func TestSkillsResolve_P4_AppScopeIsolatedAcrossProjectsOnSameInstallation(t *testing.T) {
	const (
		instID     = int64(9191)
		owner      = "acme"
		repoA      = "repo-a"
		repoB      = "repo-b"
		shaB       = "cccccccccccccccccccccccccccccccccccccccc"
		uriB       = "gh://" + owner + "/" + repoB + "/secret@main"
		tokenRepoB = "ghs_inst9191_repo_b_only"
	)

	var repoBCalls atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc("/app", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"permissions": map[string]string{"contents": "read", "metadata": "read"}})
	})
	mux.HandleFunc("/app/installations/"+strconv.FormatInt(instID, 10)+"/access_tokens", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Repositories []string `json:"repositories"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		tok := "ghs_inst9191_other"
		if len(body.Repositories) == 1 && body.Repositories[0] == repoB {
			tok = tokenRepoB
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"token":      tok,
			"expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
		})
	})
	mux.HandleFunc("/repos/"+owner+"/"+repoB+"/commits/main", func(w http.ResponseWriter, r *http.Request) {
		repoBCalls.Add(1)
		if r.Header.Get("Authorization") != "Bearer "+tokenRepoB {
			http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(shaB))
	})
	mux.HandleFunc(ghTreeTestPath(owner, repoB, shaB, "skills/secret"), func(w http.ResponseWriter, r *http.Request) {
		repoBCalls.Add(1)
		if r.Header.Get("Authorization") != "Bearer "+tokenRepoB {
			http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(ghTreeTestSingleFile))
	})
	gh := httptest.NewServer(mux)
	t.Cleanup(gh.Close)

	srv, st, alice, _, projectA := setupSkillAuthzTest(t)
	entClient := enttest.NewClient(t)
	srv.ghResolutionStore = NewGitHubResolutionStore(entClient)
	wireFakeSkillGitHub(srv, gh.URL)
	srv.config.GitHubAppConfig.AppID = 1
	srv.config.GitHubAppConfig.PrivateKey = generateTestGitHubAppKey(t)

	ctx := context.Background()
	// Create Project B with its own member Bob (Alice has no access to Project B).
	projectB := &store.Project{
		ID:   tid("project-b-m1"),
		Name: "project-b-m1",
		Slug: "project-b-m1",
	}
	require.NoError(t, st.CreateProject(ctx, projectB))
	bob := createNamedTestUser(t, st, "bob-m1", store.UserRoleMember)
	createTestUserWithProjectRole(t, st, bob.ID, bob.Email, projectB.ID, store.ProjectRoleMember)

	require.NoError(t, st.CreateGitHubInstallation(ctx, &store.GitHubInstallation{
		InstallationID: instID,
		AccountLogin:   owner,
		AccountType:    "Organization",
		AppID:          1,
		Repositories:   []string{owner + "/" + repoA, owner + "/" + repoB},
		Status:         store.GitHubInstallationStatusActive,
	}))
	bindProjectForTest(t, srv, st, projectA, instID, owner, repoA)
	bindProjectForTest(t, srv, st, projectB, instID, owner, repoB)

	resolve := func(t *testing.T, u *store.User, projID string) ResolveSkillsResponse {
		t.Helper()
		rec := doRequestAsUser(t, srv, u, http.MethodPost, "/api/v1/skills/resolve",
			ResolveSkillsRequest{Skills: []ResolveSkillRef{{URI: uriB}}, ProjectID: projID})
		require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
		var resp ResolveSkillsResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
		return resp
	}

	// 1. Bob resolves acme/repo-b via Project B -> caches under app:9191:acme/repo-b.
	respB := resolve(t, bob, projectB.ID)
	require.Empty(t, respB.Errors)
	require.Len(t, respB.Resolved, 1)
	callsAfterB := repoBCalls.Load()
	require.Equal(t, int64(2), callsAfterB)

	// 2. Alice (member of Project A, bound to acme/repo-a) tries to resolve
	// acme/repo-b via Project A -> must NOT read Project B's cache!
	respA := resolve(t, alice, projectA.ID)
	require.Empty(t, respA.Resolved, "Project A must NOT read Project B's cached private listing")
	require.Len(t, respA.Errors, 1)
	assert.Equal(t, agent.SkillErrCodeNotFound, respA.Errors[0].Code)

	// 3. Alice's 404 must NOT purge Project B's cached rows or set Project B's
	// denial memo: Bob's next resolve hits cache with 0 new GitHub calls.
	callsBeforeBobRetry := repoBCalls.Load()
	respB2 := resolve(t, bob, projectB.ID)
	require.Empty(t, respB2.Errors)
	require.Len(t, respB2.Resolved, 1)
	assert.Equal(t, callsBeforeBobRetry, repoBCalls.Load(),
		"Project A's 404 must not purge Project B's cached rows or poison Project B's memo")
}

// TestSkillsResolve_P4_Anon404DoesNotPurgePublicRepoCache verifies Security L2:
// an anonymous 404 on an unknown SHA (ListTree) or bogus branch (ResolveRef)
// deletes only that exact key and never purges other cached anon rows for the
// public repository.
func TestSkillsResolve_P4_Anon404DoesNotPurgePublicRepoCache(t *testing.T) {
	const (
		owner     = "acme"
		repo      = "public-l2-repo"
		sha       = "dddddddddddddddddddddddddddddddddddddddd"
		bogusSHA  = "0000000000000000000000000000000000000000"
		goodURI   = "gh://" + owner + "/" + repo + "/good@main"
		bogusSHAU = "gh://" + owner + "/" + repo + "/good@" + bogusSHA
		bogusRefU = "gh://" + owner + "/" + repo + "/good@no-such-branch"
	)

	var goodCalls atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/"+owner+"/"+repo+"/commits/main", func(w http.ResponseWriter, _ *http.Request) {
		goodCalls.Add(1)
		_, _ = w.Write([]byte(sha))
	})
	mux.HandleFunc("/repos/"+owner+"/"+repo+"/commits/no-such-branch", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
	})
	mux.HandleFunc(ghTreeTestPath(owner, repo, sha, "skills/good"), func(w http.ResponseWriter, _ *http.Request) {
		goodCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(ghTreeTestSingleFile))
	})
	mux.HandleFunc(ghTreeTestPath(owner, repo, bogusSHA, "skills/good"), func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
	})
	gh := httptest.NewServer(mux)
	t.Cleanup(gh.Close)

	srv, _, _, _, _ := setupSkillAuthzTest(t)
	entClient := enttest.NewClient(t)
	srv.ghResolutionStore = NewGitHubResolutionStore(entClient)
	wireFakeSkillGitHub(srv, gh.URL)

	ctx := context.Background()
	// 1. Populate anon cache for good@main (ref + tree = 2 rows).
	_, err := srv.resolveGitHubSkill(ctx, goodURI, "", nil)
	require.NoError(t, err)
	require.Equal(t, int64(2), goodCalls.Load())

	// 2. Anonymous 404 on unknown SHA (ListTree) and bogus branch (ResolveRef).
	_, err = srv.resolveGitHubSkill(ctx, bogusSHAU, "", nil)
	require.Error(t, err)
	_, err = srv.resolveGitHubSkill(ctx, bogusRefU, "", nil)
	require.Error(t, err)

	// 3. Public repo's cached anon rows must still be intact (0 new API calls).
	count, err := entClient.GitHubResolutionCache.Query().
		Where(githubresolutioncache.TokenScopeEQ(githubfetch.AnonScope)).
		Count(ctx)
	require.NoError(t, err)
	assert.Equal(t, 2, count, "anon 404 on unknown SHA or bogus ref must not purge other anon rows")

	_, err = srv.resolveGitHubSkill(ctx, goodURI, "", nil)
	require.NoError(t, err)
	assert.Equal(t, int64(2), goodCalls.Load(), "good@main must still be served from anon cache")
}

// TestSkillsResolve_P4_BrokerPATCapabilityGate verifies R1 (fix round 5):
//   - A broker without Capabilities.HubGHCredentialRef receives a per-URI
//     resolve_failed error for a PAT-resolved private skill (so older brokers
//     fall back to their local GitHubSkillResolver as before).
//   - A broker advertising Capabilities.HubGHCredentialRef receives the resolved
//     result (without DownloadToken) so it downloads with its local GH_* chain.
//   - App-resolved skills (with DownloadToken) still succeed for older brokers.
func TestSkillsResolve_P4_BrokerPATCapabilityGate(t *testing.T) {
	const (
		owner = "acme"
		repo  = "cap-gate-repo"
		sha   = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
		uri   = "gh://" + owner + "/" + repo + "/s@main"
		pat   = "ghp_cap_gate_pat"
	)

	mux := http.NewServeMux()
	mux.HandleFunc("/repos/"+owner+"/"+repo+"/commits/main", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+pat {
			http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(sha))
	})
	mux.HandleFunc(ghTreeTestPath(owner, repo, sha, "skills/s"), func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+pat {
			http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(ghTreeTestSingleFile))
	})
	gh := httptest.NewServer(mux)
	t.Cleanup(gh.Close)

	srv, st, _, _, project := setupSkillAuthzTest(t)
	srv.ghResolutionStore = NewGitHubResolutionStore(enttest.NewClient(t))
	wireFakeSkillGitHub(srv, gh.URL)
	useReimportCredBackend(srv, secret.ScopeProject, project.ID, map[string]string{
		"GH_ACME": pat,
	})

	ctx := context.Background()
	oldBrokerID := tid("old-broker-cap-gate")
	newBrokerID := tid("new-broker-cap-gate")
	require.NoError(t, st.CreateRuntimeBroker(ctx, &store.RuntimeBroker{
		ID:           oldBrokerID,
		Name:         "old-broker",
		Slug:         "old-broker",
		Status:       store.BrokerStatusOnline,
		Capabilities: &store.BrokerCapabilities{HubGHCredentialRef: false},
	}))
	require.NoError(t, st.CreateRuntimeBroker(ctx, &store.RuntimeBroker{
		ID:           newBrokerID,
		Name:         "new-broker",
		Slug:         "new-broker",
		Status:       store.BrokerStatusOnline,
		Capabilities: &store.BrokerCapabilities{HubGHCredentialRef: true},
	}))
	for _, b := range []struct{ id, name string }{{oldBrokerID, "old-broker"}, {newBrokerID, "new-broker"}} {
		require.NoError(t, st.AddProjectProvider(ctx, &store.ProjectProvider{
			ProjectID:  project.ID,
			BrokerID:   b.id,
			BrokerName: b.name,
			Status:     "online",
		}))
	}

	resolveAsBroker := func(t *testing.T, brokerID string) ResolveSkillsResponse {
		t.Helper()
		raw, err := json.Marshal(ResolveSkillsRequest{
			Skills:    []ResolveSkillRef{{URI: uri}},
			ProjectID: project.ID,
		})
		require.NoError(t, err)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/skills/resolve", strings.NewReader(string(raw)))
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(contextWithBrokerIdentity(req.Context(), NewBrokerIdentity(brokerID)))
		rec := httptest.NewRecorder()
		srv.mux.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
		var resp ResolveSkillsResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
		return resp
	}

	// 1. Old broker without HubGHCredentialRef -> per-URI resolve_failed error (fallback path).
	oldResp := resolveAsBroker(t, oldBrokerID)
	require.Empty(t, oldResp.Resolved, "old broker lacking HubGHCredentialRef must not receive PAT-resolved result")
	require.Len(t, oldResp.Errors, 1)
	assert.Equal(t, agent.SkillErrCodeResolveFailed, oldResp.Errors[0].Code)

	// 2. New broker advertising HubGHCredentialRef -> resolved result (without DownloadToken).
	newResp := resolveAsBroker(t, newBrokerID)
	require.Empty(t, newResp.Errors)
	require.Len(t, newResp.Resolved, 1)
	assert.Empty(t, newResp.Resolved[0].DownloadToken, "PAT-resolved skill must never carry DownloadToken")
	assert.Equal(t, safeShortSHA(sha), newResp.Resolved[0].ResolvedVersion)
}

// TestSkillsResolve_P4_ListTree404DisambiguatesViaLiveRefProbe verifies R2 (fix round 5):
//   - Repeated [good@main, missing@main] batches across negative-memo cycles
//     disambiguate missing@main's ListTree 404 via a live ResolveRefConditional
//     (sending stored ETag -> 304) and keep good@main's tree cached (1 tree call total).
//   - For SHA-pinned refs, a ListTree 404 probes commits/{sha}: 200 preserves
//     sibling cached rows, while 404 purges the repo scope.
func TestSkillsResolve_P4_ListTree404DisambiguatesViaLiveRefProbe(t *testing.T) {
	const (
		owner      = "acme"
		repo       = "r2-probe-repo"
		sha        = "ffffffffffffffffffffffffffffffffffffffff"
		goodURI    = "gh://" + owner + "/" + repo + "/good@main"
		missingURI = "gh://" + owner + "/" + repo + "/missing@main"
		shaMissURI = "gh://" + owner + "/" + repo + "/missing@" + sha
		pat        = "ghp_r2_probe_pat"
	)

	var (
		goodTreeCalls atomic.Int64
		got304Probe   atomic.Bool
		shaRevoked    atomic.Bool
	)
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/"+owner+"/"+repo+"/commits/main", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-None-Match") == `"etag-r2"` {
			got304Probe.Store(true)
			w.Header().Set("ETag", `"etag-r2"`)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"etag-r2"`)
		_, _ = w.Write([]byte(sha))
	})
	mux.HandleFunc("/repos/"+owner+"/"+repo+"/commits/"+sha, func(w http.ResponseWriter, _ *http.Request) {
		if shaRevoked.Load() {
			http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(sha))
	})
	mux.HandleFunc(ghTreeTestPath(owner, repo, sha, "skills/good"), func(w http.ResponseWriter, _ *http.Request) {
		goodTreeCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(ghTreeTestSingleFile))
	})
	mux.HandleFunc(ghTreeTestPath(owner, repo, sha, "skills/missing"), func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
	})
	gh := httptest.NewServer(mux)
	t.Cleanup(gh.Close)

	srv, _, alice, _, project := setupSkillAuthzTest(t)
	entClient := enttest.NewClient(t)
	srv.ghResolutionStore = NewGitHubResolutionStore(entClient)
	wireFakeSkillGitHub(srv, gh.URL)
	useReimportCredBackend(srv, secret.ScopeProject, project.ID, map[string]string{
		"GITHUB_TOKEN": pat,
	})

	ctx := context.Background()
	ep := srv.skillGitHubEndpoint()
	cred := srv.githubCredential(ctx, ghCredRequest{
		Scope: store.TemplateScopeProject, ScopeID: project.ID, Owner: owner, Repo: repo,
	})
	scope := cred.EffectiveScope()
	refKey := githubfetch.RefCacheKey(ep.APIHost(), owner, repo, "main", scope)

	resolveBatch := func(t *testing.T, uris ...string) ResolveSkillsResponse {
		t.Helper()
		refs := make([]ResolveSkillRef, len(uris))
		for i, u := range uris {
			refs[i] = ResolveSkillRef{URI: u}
		}
		rec := doRequestAsUser(t, srv, alice, http.MethodPost, "/api/v1/skills/resolve",
			ResolveSkillsRequest{Skills: refs, ProjectID: project.ID})
		require.Equal(t, http.StatusOK, rec.Code)
		var resp ResolveSkillsResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
		return resp
	}

	// Cycle 1: [good@main, missing@main]. missing@main hits refSHAMemo, ListTree 404 ->
	// live ResolveRefConditional with stored ETag -> 304 -> preserves good@main.
	resp1 := resolveBatch(t, goodURI, missingURI)
	require.Len(t, resp1.Resolved, 1)
	require.Len(t, resp1.Errors, 1)
	assert.Equal(t, agent.SkillErrCodeNotFound, resp1.Errors[0].Code)
	assert.True(t, got304Probe.Load(), "disambiguation probe must send stored ETag and accept 304")
	assert.Equal(t, int64(1), goodTreeCalls.Load())

	// Cycle 2 (after memo expiry): good@main stays cached (still 1 tree call total!).
	srv.ghFailures.Clear(refKey + ":skills/missing")
	resp2 := resolveBatch(t, goodURI, missingURI)
	require.Len(t, resp2.Resolved, 1)
	require.Len(t, resp2.Errors, 1)
	assert.Equal(t, int64(1), goodTreeCalls.Load(), "repeated [good@main, missing@main] must keep good's tree cached")

	// SHA-pinned ListTree 404 with valid commit (commits/{sha} -> 200) preserves sibling rows.
	respSHA := resolveBatch(t, shaMissURI)
	require.Empty(t, respSHA.Resolved)
	require.Len(t, respSHA.Errors, 1)
	count, err := entClient.GitHubResolutionCache.Query().
		Where(githubresolutioncache.TokenScopeEQ(scope)).
		Count(ctx)
	require.NoError(t, err)
	assert.Equal(t, 2, count, "SHA-pinned ListTree 404 with valid commits/{sha} must preserve sibling rows")

	// SHA-pinned ListTree 404 with revoked credential (commits/{sha} -> 404) purges repo scope.
	shaMissKey := githubfetch.TreeCacheKey(ep.APIHost(), owner, repo, sha, "skills/missing", scope)
	srv.ghFailures.Clear(shaMissKey)
	shaRevoked.Store(true)
	respSHARevoked := resolveBatch(t, shaMissURI)
	require.Empty(t, respSHARevoked.Resolved)
	require.Len(t, respSHARevoked.Errors, 1)
	count, err = entClient.GitHubResolutionCache.Query().
		Where(githubresolutioncache.TokenScopeEQ(scope)).
		Count(ctx)
	require.NoError(t, err)
	assert.Zero(t, count, "SHA-pinned ListTree 404 with commits/{sha} 404 must purge repo scope")
}

// TestSkillsResolve_P4_DownloadTokenIsAppOnly pins that DownloadToken is only
// populated for CredAppInstallation and is NEVER populated for PAT (GH_* or
// GITHUB_TOKEN) or anonymous resolutions, even when the caller is an authorized
// provider broker advertising HubGHCredentialRef.
func TestSkillsResolve_P4_DownloadTokenIsAppOnly(t *testing.T) {
	const (
		instID      = int64(9292)
		owner       = "acme"
		repo        = "dl-token-pin-repo"
		sha         = "1212121212121212121212121212121212121212"
		uri         = "gh://" + owner + "/" + repo + "/s@main"
		patOwner    = "ghp_pin_owner_pat"
		patDefault  = "ghp_pin_default_pat"
		mintedToken = "ghs_pin_app_token_only"
	)

	mux := http.NewServeMux()
	mux.HandleFunc("/app", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"permissions": map[string]string{"contents": "read", "metadata": "read"}})
	})
	mux.HandleFunc("/app/installations/"+strconv.FormatInt(instID, 10)+"/access_tokens", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"token":      mintedToken,
			"expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
		})
	})
	mux.HandleFunc("/repos/"+owner+"/"+repo+"/commits/main", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(sha))
	})
	mux.HandleFunc(ghTreeTestPath(owner, repo, sha, "skills/s"), func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(ghTreeTestSingleFile))
	})
	gh := httptest.NewServer(mux)
	t.Cleanup(gh.Close)

	srv, st, _, _, project := setupSkillAuthzTest(t)
	srv.ghResolutionStore = NewGitHubResolutionStore(enttest.NewClient(t))
	wireFakeSkillGitHub(srv, gh.URL)
	srv.config.GitHubAppConfig.AppID = 1
	srv.config.GitHubAppConfig.PrivateKey = generateTestGitHubAppKey(t)

	ctx := context.Background()
	brokerID := tid("pin-broker")
	require.NoError(t, st.CreateRuntimeBroker(ctx, &store.RuntimeBroker{
		ID:           brokerID,
		Name:         "pin-broker",
		Slug:         "pin-broker",
		Status:       store.BrokerStatusOnline,
		Capabilities: &store.BrokerCapabilities{HubGHCredentialRef: true},
	}))
	require.NoError(t, st.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID:  project.ID,
		BrokerID:   brokerID,
		BrokerName: "pin-broker",
		Status:     "online",
	}))

	resolveAsBroker := func(t *testing.T) ResolveSkillsResponse {
		t.Helper()
		raw, err := json.Marshal(ResolveSkillsRequest{
			Skills:    []ResolveSkillRef{{URI: uri}},
			ProjectID: project.ID,
		})
		require.NoError(t, err)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/skills/resolve", strings.NewReader(string(raw)))
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(contextWithBrokerIdentity(req.Context(), NewBrokerIdentity(brokerID)))
		rec := httptest.NewRecorder()
		srv.mux.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
		var resp ResolveSkillsResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
		return resp
	}

	// 1. Anon -> DownloadToken MUST be empty.
	resp := resolveAsBroker(t)
	require.Empty(t, resp.Errors)
	require.Len(t, resp.Resolved, 1)
	assert.Empty(t, resp.Resolved[0].DownloadToken, "anon resolution must never populate DownloadToken")

	// 2. GITHUB_TOKEN PAT -> DownloadToken MUST be empty.
	useReimportCredBackend(srv, secret.ScopeProject, project.ID, map[string]string{"GITHUB_TOKEN": patDefault})
	resp = resolveAsBroker(t)
	require.Empty(t, resp.Errors)
	require.Len(t, resp.Resolved, 1)
	assert.Empty(t, resp.Resolved[0].DownloadToken, "GITHUB_TOKEN PAT must never populate DownloadToken")

	// 3. GH_ACME PAT -> DownloadToken MUST be empty.
	useReimportCredBackend(srv, secret.ScopeProject, project.ID, map[string]string{"GH_ACME": patOwner})
	resp = resolveAsBroker(t)
	require.Empty(t, resp.Errors)
	require.Len(t, resp.Resolved, 1)
	assert.Empty(t, resp.Resolved[0].DownloadToken, "GH_ACME PAT must never populate DownloadToken")

	// 4. GitHub App installation (no overriding GH_ACME) -> DownloadToken MUST equal mintedToken.
	srv.secretBackend = secret.NewLocalBackend(st, srv.HubID(), "")
	require.NoError(t, st.CreateGitHubInstallation(ctx, &store.GitHubInstallation{
		InstallationID: instID,
		AccountLogin:   owner,
		AccountType:    "Organization",
		AppID:          1,
		Repositories:   []string{owner + "/" + repo},
		Status:         store.GitHubInstallationStatusActive,
	}))
	bindProjectForTest(t, srv, st, project, instID, owner, repo)
	resp = resolveAsBroker(t)
	require.Empty(t, resp.Errors)
	require.Len(t, resp.Resolved, 1)
	assert.Equal(t, mintedToken, resp.Resolved[0].DownloadToken, "App installation must populate DownloadToken for authorized broker")
}

// TestSkillsResolve_P4_AppRepoMatchGuardFallsThroughToPAT verifies O2 (fix round 6):
// when a project is bound to acme/repo-a via a GitHub App installation AND also has
// a project GITHUB_TOKEN that can read acme/repo-b, resolving a skill from
// acme/repo-b skips App minting altogether (0 App mint calls), succeeds via the PAT,
// and omits DownloadToken.
func TestSkillsResolve_P4_AppRepoMatchGuardFallsThroughToPAT(t *testing.T) {
	const (
		instID = int64(9393)
		owner  = "acme"
		repoA  = "repo-a"
		repoB  = "repo-b"
		shaB   = "3434343434343434343434343434343434343434"
		uriB   = "gh://" + owner + "/" + repoB + "/s@main"
		patB   = "ghp_repo_b_pat_only"
	)

	var mintCalls atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc("/app", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"permissions": map[string]string{"contents": "read", "metadata": "read"}})
	})
	mux.HandleFunc("/app/installations/"+strconv.FormatInt(instID, 10)+"/access_tokens", func(w http.ResponseWriter, _ *http.Request) {
		mintCalls.Add(1)
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"token":      "ghs_repo_a_only_token",
			"expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
		})
	})
	mux.HandleFunc("/repos/"+owner+"/"+repoB+"/commits/main", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+patB {
			http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(shaB))
	})
	mux.HandleFunc(ghTreeTestPath(owner, repoB, shaB, "skills/s"), func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+patB {
			http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(ghTreeTestSingleFile))
	})
	gh := httptest.NewServer(mux)
	t.Cleanup(gh.Close)

	srv, st, _, _, project := setupSkillAuthzTest(t)
	srv.ghResolutionStore = NewGitHubResolutionStore(enttest.NewClient(t))
	wireFakeSkillGitHub(srv, gh.URL)
	srv.config.GitHubAppConfig.AppID = 1
	srv.config.GitHubAppConfig.PrivateKey = generateTestGitHubAppKey(t)

	ctx := context.Background()
	require.NoError(t, st.CreateGitHubInstallation(ctx, &store.GitHubInstallation{
		InstallationID: instID,
		AccountLogin:   owner,
		AccountType:    "Organization",
		AppID:          1,
		Repositories:   []string{owner + "/" + repoA},
		Status:         store.GitHubInstallationStatusActive,
	}))
	bindProjectForTest(t, srv, st, project, instID, owner, repoA)
	backend := secret.NewLocalBackend(st, srv.HubID(), "")
	srv.SetSecretBackend(backend)
	_, _, err := backend.Set(ctx, &secret.SetSecretInput{
		Name:       "GITHUB_TOKEN",
		Value:      patB,
		SecretType: store.SecretTypeEnvironment,
		Target:     "GITHUB_TOKEN",
		Scope:      secret.ScopeProject,
		ScopeID:    project.ID,
	})
	require.NoError(t, err)

	brokerID := tid("repo-match-broker")
	require.NoError(t, st.CreateRuntimeBroker(ctx, &store.RuntimeBroker{
		ID:           brokerID,
		Name:         "repo-match-broker",
		Slug:         "repo-match-broker",
		Status:       store.BrokerStatusOnline,
		Capabilities: &store.BrokerCapabilities{HubGHCredentialRef: true},
	}))
	require.NoError(t, st.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID:  project.ID,
		BrokerID:   brokerID,
		BrokerName: "repo-match-broker",
		Status:     "online",
	}))

	raw, err := json.Marshal(ResolveSkillsRequest{
		Skills:    []ResolveSkillRef{{URI: uriB}},
		ProjectID: project.ID,
	})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/skills/resolve", strings.NewReader(string(raw)))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(contextWithBrokerIdentity(req.Context(), NewBrokerIdentity(brokerID)))
	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

	var resp ResolveSkillsResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
	require.Empty(t, resp.Errors)
	require.Len(t, resp.Resolved, 1)
	assert.Equal(t, safeShortSHA(shaB), resp.Resolved[0].ResolvedVersion)
	assert.Empty(t, resp.Resolved[0].DownloadToken, "PAT fallback must not populate DownloadToken")
	assert.Zero(t, mintCalls.Load(), "App mint must NOT be requested when skill repo does not match project remote")
}
