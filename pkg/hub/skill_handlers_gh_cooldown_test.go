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
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/agent"
	"github.com/GoogleCloudPlatform/scion/pkg/githubfetch"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
)

const ghCooldownTestSHA = "cccccccccccccccccccccccccccccccccccccccc"

type ghCooldownClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *ghCooldownClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *ghCooldownClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// ghCooldownFake serves the commits and git trees endpoints for acme/skills,
// and answers every request for acme/limited with a 429.
type ghCooldownFake struct {
	*httptest.Server
	calls        atomic.Int64 // acme/skills requests
	limitedCalls atomic.Int64 // acme/limited requests
}

func newGHCooldownFake(t *testing.T) *ghCooldownFake {
	t.Helper()
	f := &ghCooldownFake{}
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/acme/skills/commits/", func(w http.ResponseWriter, _ *http.Request) {
		f.calls.Add(1)
		_, _ = w.Write([]byte(ghCooldownTestSHA))
	})
	mux.HandleFunc("/repos/acme/skills/git/trees/", func(w http.ResponseWriter, _ *http.Request) {
		f.calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(ghTreeTestSingleFile))
	})
	mux.HandleFunc("/repos/acme/limited/", func(w http.ResponseWriter, _ *http.Request) {
		f.limitedCalls.Add(1)
		w.Header().Set("Retry-After", "30")
		w.WriteHeader(http.StatusTooManyRequests)
	})
	f.Server = httptest.NewServer(mux)
	t.Cleanup(f.Close)
	return f
}

func setupGHCooldownTest(t *testing.T) (*Server, *ghCooldownFake, *ghCooldownClock, func(t *testing.T, uris ...string) ResolveSkillsResponse, string) {
	t.Helper()
	srv, _, alice, _, project := setupSkillAuthzTest(t)
	srv.ghResolutionStore = NewGitHubResolutionStore(enttest.NewClient(t))
	clock := &ghCooldownClock{t: time.Now()}
	srv.ghNow = clock.Now
	srv.ghCooldown = githubfetch.NewCooldown(clock.Now)
	gh := newGHCooldownFake(t)
	wireFakeSkillGitHub(srv, gh.URL)

	resolve := func(t *testing.T, uris ...string) ResolveSkillsResponse {
		t.Helper()
		refs := make([]ResolveSkillRef, 0, len(uris))
		for _, u := range uris {
			refs = append(refs, ResolveSkillRef{URI: u})
		}
		rec := doRequestAsUser(t, srv, alice, http.MethodPost, "/api/v1/skills/resolve",
			ResolveSkillsRequest{Skills: refs, ProjectID: project.ID})
		require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
		var resp ResolveSkillsResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
		return resp
	}
	return srv, gh, clock, resolve, project.ID
}

func putGHCooldownEntry(t *testing.T, srv *Server, uri string, expiresAt time.Time) string {
	t.Helper()
	_, _, flightKey := seedGHSkillCache(t, srv, uri, githubfetch.AnonScope, ghCooldownTestSHA, "", expiresAt, nil)
	return flightKey
}

// TestSkillsResolve_GHRateLimitedRefInBatch: a batch where one ref gets a
// 429. The limited ref reports rate_limited after one request; refs before
// it resolve; a cached ref after it is still served; an uncached ref after
// it (same identity) fails fast with no request. A second batch inside the
// cooldown sends nothing to GitHub for the limited identity.
func TestSkillsResolve_GHRateLimitedRefInBatch(t *testing.T) {
	srv, gh, _, resolve, _ := setupGHCooldownTest(t)

	const (
		first   = "gh://acme/skills/a@main"
		limited = "gh://acme/limited/b@main"
		cached  = "gh://acme/skills/c@main"
		later   = "gh://acme/skills/d@main"
	)
	putGHCooldownEntry(t, srv, cached, time.Now().Add(time.Hour))

	resp := resolve(t, first, limited, cached, later)
	gotResolved := map[string]bool{}
	for _, r := range resp.Resolved {
		gotResolved[r.URI] = true
	}
	assert.True(t, gotResolved[first], "a ref before the limited one must resolve")
	assert.True(t, gotResolved[cached], "a cached ref must be served during the cooldown")
	require.Len(t, resp.Errors, 2, "errors: %+v", resp.Errors)
	for _, e := range resp.Errors {
		assert.Equal(t, agent.SkillErrCodeRateLimited, e.Code, "%s", e.URI)
		assert.Equal(t, "rate limited by the skill source", e.Message, "%s", e.URI)
	}
	assert.Equal(t, int64(1), gh.limitedCalls.Load(), "the limited ref must be requested once, with no retry")
	// Note: cached already populated the shared ref:acme/skills@main#anon row, so
	// `first` only needs ListTree (1 call) or commits+tree (2 calls).
	assert.LessOrEqual(t, gh.calls.Load(), int64(2), "at most commit + tree for first ref")

	callsBefore := gh.calls.Load()
	resp = resolve(t, limited, later)
	require.Len(t, resp.Errors, 2)
	assert.Equal(t, int64(1), gh.limitedCalls.Load(), "no request during the cooldown")
	assert.Equal(t, callsBefore, gh.calls.Load(), "no request during the cooldown")
}

// TestResolveGitHubSkill_StaleServedWithoutRefreshDuringCooldown: a stale
// branch-ref entry is served during a cooldown, and no background refresh
// is started.
func TestResolveGitHubSkill_StaleServedWithoutRefreshDuringCooldown(t *testing.T) {
	srv, gh, _, _, projectID := setupGHCooldownTest(t)
	ctx := context.Background()
	const uri = "gh://acme/skills/s@main"
	flightKey := putGHCooldownEntry(t, srv, uri, time.Now().Add(-time.Minute))

	// Start the cooldown for the anonymous scope via a 429.
	_, err := srv.resolveGitHubSkill(ctx, "gh://acme/limited/x@main", projectID, nil)
	var ghe *githubfetch.Error
	require.True(t, errors.As(err, &ghe) && ghe.Kind == githubfetch.KindRateLimited, "want KindRateLimited, got %v", err)

	var served, started atomic.Int64
	hook := func(key string, refreshStarted bool) {
		if key != flightKey {
			return
		}
		served.Add(1)
		if refreshStarted {
			started.Add(1)
		}
	}
	ghStaleServeHook.Store(&hook)
	t.Cleanup(func() { ghStaleServeHook.Store(nil) })

	resp, err := srv.resolveGitHubSkill(ctx, uri, projectID, nil)
	require.NoError(t, err)
	assert.Equal(t, safeShortSHA(ghCooldownTestSHA), resp.ResolvedVersion, "the stale entry must be served")
	assert.Equal(t, int64(1), served.Load(), "expected one stale serve")
	assert.Equal(t, int64(0), started.Load(), "no background refresh may start during a cooldown")
	assert.Equal(t, int64(0), gh.calls.Load(), "no request during the cooldown")
}

// TestResolveGitHubSkill_MissDuringCooldownFailsFast: with no cached entry, a
// ref under a scope in cooldown fails with KindRateLimited and sends nothing;
// after T it resolves and the cooldown is cleared.
func TestResolveGitHubSkill_MissDuringCooldownFailsFast(t *testing.T) {
	srv, gh, clock, _, projectID := setupGHCooldownTest(t)
	ctx := context.Background()

	_, err := srv.resolveGitHubSkill(ctx, "gh://acme/limited/x@main", projectID, nil)
	var ghe *githubfetch.Error
	require.True(t, errors.As(err, &ghe) && ghe.Kind == githubfetch.KindRateLimited, "want KindRateLimited, got %v", err)
	require.Equal(t, int64(1), gh.limitedCalls.Load())

	const uri = "gh://acme/skills/s@main"
	var joins atomic.Int64
	join := func(string) { joins.Add(1) }
	ghFlightJoinHook.Store(&join)
	t.Cleanup(func() { ghFlightJoinHook.Store(nil) })

	_, err = srv.resolveGitHubSkill(ctx, uri, projectID, nil)
	require.True(t, errors.As(err, &ghe) && ghe.Kind == githubfetch.KindRateLimited, "want KindRateLimited, got %v", err)
	assert.Equal(t, int64(0), joins.Load(), "a miss during the cooldown must not start a flight")
	assert.Equal(t, int64(0), gh.calls.Load(), "no request during the cooldown")

	clock.Advance(30 * time.Second)
	resp, err := srv.resolveGitHubSkill(ctx, uri, projectID, nil)
	require.NoError(t, err)
	assert.Equal(t, uri, resp.URI)
	assert.Equal(t, int64(2), gh.calls.Load())
	_, active := srv.ghCooldown.Active(githubfetch.AnonScope)
	assert.False(t, active, "the cooldown must be over after T")
}

// TestResolveGitHubSkill_InstallationCooldownUsesUnifiedScope: for a project
// with a GitHub App installation, cooldown uses Credential.Scope ("app:<id>")
// shared with template reimport, and does not affect anonymous requests.
func TestResolveGitHubSkill_InstallationCooldownUsesUnifiedScope(t *testing.T) {
	const instID = int64(424242)
	srv, s, _, _, project := setupSkillAuthzTest(t)
	srv.ghResolutionStore = NewGitHubResolutionStore(enttest.NewClient(t))
	clock := &ghCooldownClock{t: time.Now()}
	srv.ghNow = clock.Now
	srv.ghCooldown = githubfetch.NewCooldown(clock.Now)

	var repoCalls atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc("/app", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"id":          1,
			"slug":        "skill-cooldown-app",
			"permissions": map[string]string{"contents": "write", "pull_requests": "write", "issues": "write", "metadata": "read"},
		})
	})
	mux.HandleFunc("/app/installations/", func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/access_tokens") {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"token":      "ghs_test_value",
			"expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
		})
	})
	mux.HandleFunc("/repos/", func(w http.ResponseWriter, _ *http.Request) {
		repoCalls.Add(1)
		http.NotFound(w, nil)
	})
	gh := httptest.NewServer(mux)
	t.Cleanup(gh.Close)
	wireFakeSkillGitHub(srv, gh.URL)
	srv.config.GitHubAppConfig.AppID = 1
	srv.config.GitHubAppConfig.PrivateKey = generateTestGitHubAppKey(t)

	ctx := context.Background()
	require.NoError(t, s.CreateGitHubInstallation(ctx, &store.GitHubInstallation{
		InstallationID: instID,
		AccountLogin:   "acme",
		AccountType:    "Organization",
		AppID:          1,
		Status:         store.GitHubInstallationStatusActive,
	}))
	bindProjectForTest(t, srv, s, project, instID, "acme", "skills")

	// Start the installation's cooldown using the unified repo-scoped Credential.Scope ("app:<id>:<owner>/<repo>").
	appScope := "app:" + strconv.FormatInt(instID, 10) + ":acme/skills"
	srv.ghCooldown.Record(appScope, 30*time.Second)

	const uri = "gh://acme/skills/s@main"
	_, err := srv.resolveGitHubSkill(ctx, uri, project.ID, nil)
	var ghe *githubfetch.Error
	require.True(t, errors.As(err, &ghe) && ghe.Kind == githubfetch.KindRateLimited, "want KindRateLimited, got %v", err)
	assert.Equal(t, githubfetch.CredAppInstallation, ghe.CredKind)
	assert.Equal(t, int64(0), repoCalls.Load(), "no request during the cooldown")

	_, anonActive := srv.ghCooldown.Active(githubfetch.AnonScope)
	assert.False(t, anonActive, "the installation's cooldown must not apply to anonymous requests")
}

// TestResolveGitHubSkill_InstallationCooldownPerInstallation: a 429 from GitHub
// while resolving for an installation-backed project records a cooldown keyed
// to that installation's scope (not the public/anonymous scope and not other
// installations). Subsequent refs for the limited installation fail fast with
// no upstream call, while a second installation and an anonymous project still
// resolve; after Retry-After elapses the limited installation recovers.
func TestResolveGitHubSkill_InstallationCooldownPerInstallation(t *testing.T) {
	const (
		instA = int64(100001)
		instB = int64(200002)
	)
	srv, s, _, _, projectA := setupSkillAuthzTest(t)
	srv.ghResolutionStore = NewGitHubResolutionStore(enttest.NewClient(t))
	clock := &ghCooldownClock{t: time.Now()}
	srv.ghNow = clock.Now
	srv.ghCooldown = githubfetch.NewCooldown(clock.Now)

	var alphaCalls, betaCalls, publicCalls atomic.Int64
	var alphaRateLimited atomic.Bool
	alphaRateLimited.Store(true)

	mux := http.NewServeMux()
	mux.HandleFunc("/app", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"id":          1,
			"slug":        "skill-cooldown-app",
			"permissions": map[string]string{"contents": "write", "pull_requests": "write", "issues": "write", "metadata": "read"},
		})
	})
	mux.HandleFunc("/app/installations/", func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/access_tokens") {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"token":      "ghs_tok_" + r.URL.Path,
			"expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
		})
	})
	mux.HandleFunc("/repos/acme/alpha/commits/", func(w http.ResponseWriter, _ *http.Request) {
		alphaCalls.Add(1)
		if alphaRateLimited.Load() {
			w.Header().Set("Retry-After", "30")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = w.Write([]byte(ghCooldownTestSHA))
	})
	mux.HandleFunc("/repos/acme/alpha/git/trees/", func(w http.ResponseWriter, _ *http.Request) {
		alphaCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(ghTreeTestSingleFile))
	})
	mux.HandleFunc("/repos/acme-beta/beta/commits/", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		betaCalls.Add(1)
		_, _ = w.Write([]byte(ghCooldownTestSHA))
	})
	mux.HandleFunc("/repos/acme-beta/beta/git/trees/", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		betaCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(ghTreeTestSingleFile))
	})
	mux.HandleFunc("/repos/acme/public/commits/", func(w http.ResponseWriter, _ *http.Request) {
		publicCalls.Add(1)
		_, _ = w.Write([]byte(ghCooldownTestSHA))
	})
	mux.HandleFunc("/repos/acme/public/git/trees/", func(w http.ResponseWriter, _ *http.Request) {
		publicCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(ghTreeTestSingleFile))
	})
	gh := httptest.NewServer(mux)
	t.Cleanup(gh.Close)
	wireFakeSkillGitHub(srv, gh.URL)
	srv.config.GitHubAppConfig.AppID = 1
	srv.config.GitHubAppConfig.PrivateKey = generateTestGitHubAppKey(t)

	ctx := context.Background()
	for _, inst := range []struct {
		id    int64
		login string
	}{
		{instA, "acme"},
		{instB, "acme-beta"},
	} {
		require.NoError(t, s.CreateGitHubInstallation(ctx, &store.GitHubInstallation{
			InstallationID: inst.id,
			AccountLogin:   inst.login,
			AccountType:    "Organization",
			AppID:          1,
			Status:         store.GitHubInstallationStatusActive,
		}))
	}
	bindProjectForTest(t, srv, s, projectA, instA, "acme", "alpha")

	projectB := &store.Project{
		ID:   tid("proj-cooldown-b"),
		Name: "Cooldown Project B",
		Slug: "cooldown-project-b",
	}
	require.NoError(t, s.CreateProject(ctx, projectB))
	bindProjectForTest(t, srv, s, projectB, instB, "acme-beta", "beta")

	projectAnon := &store.Project{
		ID:   tid("proj-cooldown-anon"),
		Name: "Cooldown Project Anon",
		Slug: "cooldown-project-anon",
	}
	require.NoError(t, s.CreateProject(ctx, projectAnon))

	// 1. Project A (installation A) hits a 429 from GitHub.
	_, err := srv.resolveGitHubSkill(ctx, "gh://acme/alpha/s1@main", projectA.ID, nil)
	var ghe *githubfetch.Error
	require.True(t, errors.As(err, &ghe) && ghe.Kind == githubfetch.KindRateLimited, "want KindRateLimited, got %v", err)
	assert.Equal(t, githubfetch.CredAppInstallation, ghe.CredKind)
	assert.Equal(t, int64(1), alphaCalls.Load(), "first 429 must hit GitHub once")

	// Verify cooldown is active only for installation A's scope.
	scopeA := "app:" + strconv.FormatInt(instA, 10) + ":acme/alpha"
	scopeB := "app:" + strconv.FormatInt(instB, 10) + ":acme-beta/beta"
	_, activeA := srv.ghCooldown.Active(scopeA)
	_, activeB := srv.ghCooldown.Active(scopeB)
	_, activeAnon := srv.ghCooldown.Active(githubfetch.AnonScope)
	assert.True(t, activeA, "installation A cooldown must be active after 429")
	assert.False(t, activeB, "installation B must not be in cooldown")
	assert.False(t, activeAnon, "anonymous scope must not be in cooldown")

	// 2. A second ref for installation A fails fast with zero upstream requests.
	_, err = srv.resolveGitHubSkill(ctx, "gh://acme/alpha/s2@main", projectA.ID, nil)
	require.True(t, errors.As(err, &ghe) && ghe.Kind == githubfetch.KindRateLimited, "want KindRateLimited, got %v", err)
	assert.Equal(t, githubfetch.CredAppInstallation, ghe.CredKind)
	assert.Equal(t, int64(1), alphaCalls.Load(), "no additional request during installation A cooldown")

	// 3. Installation B resolves normally with its own App installation token
	// while installation A is cooling down.
	respB, err := srv.resolveGitHubSkill(ctx, "gh://acme-beta/beta/s1@main", projectB.ID, nil)
	require.NoError(t, err)
	assert.Equal(t, "gh://acme-beta/beta/s1@main", respB.URI)
	assert.NotEmpty(t, respB.DownloadToken, "installation B must resolve with its App installation token")
	assert.Equal(t, int64(2), betaCalls.Load())

	// 4. Anonymous project resolves normally while installation A is cooling down.
	respAnon, err := srv.resolveGitHubSkill(ctx, "gh://acme/public/s1@main", projectAnon.ID, nil)
	require.NoError(t, err)
	assert.Equal(t, "gh://acme/public/s1@main", respAnon.URI)
	assert.Equal(t, int64(2), publicCalls.Load())

	// 5. After Retry-After elapses, installation A resolves again and clears its cooldown.
	alphaRateLimited.Store(false)
	clock.Advance(30 * time.Second)
	respA, err := srv.resolveGitHubSkill(ctx, "gh://acme/alpha/s1@main", projectA.ID, nil)
	require.NoError(t, err)
	assert.Equal(t, "gh://acme/alpha/s1@main", respA.URI)
	assert.Equal(t, int64(3), alphaCalls.Load())
	_, activeA = srv.ghCooldown.Active(scopeA)
	assert.False(t, activeA, "installation A cooldown must clear after expiry")
}
