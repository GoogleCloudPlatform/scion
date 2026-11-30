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
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/githubfetch"
	"github.com/GoogleCloudPlatform/scion/pkg/gitlabfetch"
	"github.com/GoogleCloudPlatform/scion/pkg/gitlabfetch/gitlabfake"
	"github.com/GoogleCloudPlatform/scion/pkg/scmfetch"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func p2bSetExperiments(t *testing.T, srv *Server, overrides map[string]bool) {
	t.Helper()
	var active []experiments.Experiment
	for _, e := range experiments.Default().All() {
		if on, ok := overrides[e.Name]; ok {
			e.Default = on
		}
		active = append(active, e)
	}
	reg, err := experiments.NewRegistry(active, experiments.Default().Retired())
	require.NoError(t, err)
	srv.mu.Lock()
	srv.experiments = reg
	srv.mu.Unlock()
	for name, want := range overrides {
		require.Equal(t, want, srv.experimentEnabled(name))
	}
}

func p2bSetupServer(t *testing.T, multiProvider, driftWarning bool) (*Server, store.Store) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	srv, s := testServer(t)
	srv.SetStorage(newMockStorage("test-bucket"))
	srv.SetSecretBackend(secret.NewLocalBackend(s, srv.HubID(), "test-secret"))
	p2bSetExperiments(t, srv, map[string]bool{
		experiments.SCMMultiProvider:     multiProvider,
		experiments.TemplateDriftWarning: driftWarning,
	})
	return srv, s
}

func p2bNewGitLabClient(fake *gitlabfake.Server, cd *scmfetch.Cooldown) *gitlabfetch.Client {
	if cd == nil {
		cd = scmfetch.NewCooldown(nil)
	}
	return gitlabfetch.New(gitlabfetch.Options{
		Endpoint:   gitlabfetch.DefaultEndpoint(),
		Doer:       fake.Doer(),
		Cooldown:   cd,
		MaxRetries: 0,
	})
}

func p2bSetSecret(t *testing.T, srv *Server, scope, scopeID, name, value string) {
	t.Helper()
	_, _, err := srv.GetSecretBackend().Set(context.Background(), &secret.SetSecretInput{
		Name:       name,
		Value:      value,
		SecretType: secret.TypeEnvironment,
		Scope:      scope,
		ScopeID:    scopeID,
	})
	require.NoError(t, err)
}

func p2bDeleteSecret(t *testing.T, srv *Server, scope, scopeID, name string) {
	t.Helper()
	_ = srv.GetSecretBackend().Delete(context.Background(), name, scope, scopeID)
}

type p2bDoerFunc func(ctx context.Context, r scmfetch.Request) (*scmfetch.Response, error)

func (f p2bDoerFunc) Open(ctx context.Context, r scmfetch.Request) (*scmfetch.Response, error) {
	return f(ctx, r)
}

type p2bCountingStorage struct {
	*mockStorage
	uploads atomic.Int64
}

func (c *p2bCountingStorage) Upload(ctx context.Context, objectPath string, reader io.Reader, opts storage.UploadOptions) (*storage.Object, error) {
	c.uploads.Add(1)
	return c.mockStorage.Upload(ctx, objectPath, reader, opts)
}

func p2bCountArchiveRequests(reqs []gitlabfake.RecordedRequest) int {
	n := 0
	for _, r := range reqs {
		if strings.Contains(r.Path, "/repository/archive.tar.gz") {
			n++
		}
	}
	return n
}

// TestGitLabTemplateReimport_NewCommitSameCommitContentHashAndRateLimit verifies
// GitLab template reimport end-to-end:
//   - same commit no-ops without downloading an archive;
//   - new commit with identical template folder content skips storage write via
//     post-fetch content hash comparison while advancing SourceCommit;
//   - new commit with changed template content refreshes stored files and
//     SourceCommit;
//   - GitLab 429 rate-limit triggers upstream #6047 "not_refreshed" status
//     (JSON and NDJSON) keeping the stored commit untouched.
func TestGitLabTemplateReimport_NewCommitSameCommitContentHashAndRateLimit(t *testing.T) {
	srv, s := p2bSetupServer(t, true, false)
	stor := &p2bCountingStorage{mockStorage: newMockStorage("test-bucket")}
	srv.SetStorage(stor)
	ctx := context.Background()

	project := &store.Project{ID: tid("gl-reimport-proj"), Name: "GL Reimport", Slug: "gl-reimport"}
	require.NoError(t, s.CreateProject(ctx, project))

	const (
		sha1 = "1111111111111111111111111111111111111111"
		sha2 = "2222222222222222222222222222222222222222"
		sha3 = "3333333333333333333333333333333333333333"
	)

	fake := gitlabfake.New()
	defer fake.Close()

	repo := gitlabfake.NewRepo("grp/sub/repo")
	repo.Branches["release/v1"] = sha1
	repo.AddCommit(sha1, map[string][]byte{
		"templates/demo/scion-agent.yaml": []byte("harness: claude\n"),
		"README.md":                       []byte("v1"),
	})
	repo.AddCommit(sha2, map[string][]byte{
		"templates/demo/scion-agent.yaml": []byte("harness: claude\n"),
		"README.md":                       []byte("v2 unrelated"),
	})
	repo.AddCommit(sha3, map[string][]byte{
		"templates/demo/scion-agent.yaml": []byte("harness: gemini\n"),
		"README.md":                       []byte("v3 changed"),
	})
	fake.AddRepo(repo)

	glCD := scmfetch.NewCooldown(nil)
	srv.glCooldown = glCD
	srv.templateGitLabClient = p2bNewGitLabClient(fake, glCD)

	const importURL = "https://gitlab.com/grp/sub/repo/-/tree/release/v1/templates/demo?ref_type=heads"

	// Initial import records SourceCommit = sha1 and SourceURL.
	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+project.ID+"/import-templates",
		ImportTemplatesRequest{SourceURL: importURL})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	tmpl, err := s.GetTemplateBySlug(ctx, "demo", store.TemplateScopeProject, project.ID)
	require.NoError(t, err)
	assert.Equal(t, sha1, tmpl.SourceCommit)
	assert.Equal(t, importURL, tmpl.SourceURL)
	initialHash := tmpl.ContentHash
	require.NotEmpty(t, initialHash)

	// 1. Same commit: no-op without downloading archive.tar.gz.
	fake.ResetRequests()
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/templates/"+tmpl.ID+"/reimport", map[string]any{})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, 0, p2bCountArchiveRequests(fake.Requests()), "same-commit reimport must skip archive download")

	tmpl, err = s.GetTemplate(ctx, tmpl.ID)
	require.NoError(t, err)
	assert.Equal(t, sha1, tmpl.SourceCommit)
	assert.Equal(t, initialHash, tmpl.ContentHash)

	// 2. New commit with identical folder content: fetches archive (GitLab has
	// no TreeSHA), detects content-hash match via ResourceStore, performs zero
	// blob uploads, and advances SourceCommit to sha2.
	repo.Branches["release/v1"] = sha2
	fake.ResetRequests()
	uploadsBeforeNoOp := stor.uploads.Load()
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/templates/"+tmpl.ID+"/reimport", map[string]any{})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, 1, p2bCountArchiveRequests(fake.Requests()), "GitLab without TreeSHA fetches to verify content hash")
	assert.Equal(t, uploadsBeforeNoOp, stor.uploads.Load(), "identical folder on a newer commit must cause zero blob uploads")

	tmpl, err = s.GetTemplate(ctx, tmpl.ID)
	require.NoError(t, err)
	assert.Equal(t, sha2, tmpl.SourceCommit)
	assert.Equal(t, initialHash, tmpl.ContentHash)

	// 3. New commit with modified folder content: uploads new blobs and updates
	// ContentHash and SourceCommit to sha3.
	repo.Branches["release/v1"] = sha3
	fake.ResetRequests()
	uploadsBeforeChange := stor.uploads.Load()
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/templates/"+tmpl.ID+"/reimport", map[string]any{})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Greater(t, stor.uploads.Load(), uploadsBeforeChange, "modified folder must upload updated blobs")

	tmpl, err = s.GetTemplate(ctx, tmpl.ID)
	require.NoError(t, err)
	assert.Equal(t, sha3, tmpl.SourceCommit)
	assert.NotEqual(t, initialHash, tmpl.ContentHash)
	updatedHash := tmpl.ContentHash

	// 4. Rate limit on GitLab -> #6047 "not_refreshed" status (JSON), keeping sha3.
	fake.SetOverride(func(w http.ResponseWriter, r *http.Request) bool {
		w.Header().Set("Retry-After", "45")
		w.WriteHeader(http.StatusTooManyRequests)
		return true
	})
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/templates/"+tmpl.ID+"/reimport", map[string]any{})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var resp ImportTemplatesResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, ReimportStatusNotRefreshed, resp.Status)
	assert.Equal(t, sha3, resp.KeptCommit)
	assert.Contains(t, resp.Reason, sha3[:7])
	assert.Contains(t, resp.Reason, "GitLab rate limit exceeded")
	assert.GreaterOrEqual(t, resp.RetryAfterSeconds, int64(1))

	tmpl, err = s.GetTemplate(ctx, tmpl.ID)
	require.NoError(t, err)
	assert.Equal(t, sha3, tmpl.SourceCommit)
	assert.Equal(t, updatedHash, tmpl.ContentHash)

	// 5. Rate limit under NDJSON streaming (active cooldown) also emits not_refreshed.
	ndReq := httptest.NewRequest(http.MethodPost, "/api/v1/templates/"+tmpl.ID+"/reimport", bytes.NewReader([]byte(`{}`)))
	ndReq.Header.Set("Content-Type", "application/json")
	ndReq.Header.Set("Accept", "application/x-ndjson")
	ndReq.Header.Set("Authorization", "Bearer "+testDevToken)
	ndRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(ndRec, ndReq)
	require.Equal(t, http.StatusOK, ndRec.Code, ndRec.Body.String())
	assert.Contains(t, ndRec.Body.String(), `"status":"not_refreshed"`)
	assert.Contains(t, ndRec.Body.String(), `"keptCommit":"`+sha3+`"`)
}

// TestGitLabTemplateReimport_CredentialScopesAndCrossProviderIsolation verifies
// private GitLab template reimport across project, global, and user scopes,
// and asserts that GitHub secrets never appear on the GitLab wire (and vice
// versa).
func TestGitLabTemplateReimport_CredentialScopesAndCrossProviderIsolation(t *testing.T) {
	srv, s := p2bSetupServer(t, true, false)
	ctx := context.Background()

	project := &store.Project{ID: tid("gl-reimport-cred-proj"), Name: "GL Cred", Slug: "gl-cred"}
	require.NoError(t, s.CreateProject(ctx, project))

	alice := &store.User{
		ID: tid("user-gl-reimport-alice"), Email: "alice-gl-reimport@test.com",
		DisplayName: "Alice", Role: store.UserRoleMember, Status: "active", Created: time.Now(),
	}
	require.NoError(t, s.CreateUser(ctx, alice))
	ensureHubMembership(ctx, s, alice.ID)

	const (
		sha1 = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		sha2 = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		sha3 = "cccccccccccccccccccccccccccccccccccccccc"
		sha4 = "dddddddddddddddddddddddddddddddddddddddd"
	)

	fake := gitlabfake.New()
	defer fake.Close()

	repo := gitlabfake.NewRepo("grp/sub/repo")
	repo.Private = true
	repo.AcceptedTokens = []string{"glpat-proj-repo", "glpat-proj-grp", "glpat-proj-def", "glpat-hub", "glpat-alice"}
	repo.Branches["main"] = sha1
	repo.AddCommit(sha1, map[string][]byte{"templates/priv/scion-agent.yaml": []byte("harness: claude\n")})
	repo.AddCommit(sha2, map[string][]byte{"templates/priv/scion-agent.yaml": []byte("harness: gemini\n")})
	repo.AddCommit(sha3, map[string][]byte{"templates/priv/scion-agent.yaml": []byte("harness: codex\n")})
	repo.AddCommit(sha4, map[string][]byte{"templates/priv/scion-agent.yaml": []byte("harness: opencode\n")})
	fake.AddRepo(repo)

	srv.templateGitLabClient = p2bNewGitLabClient(fake, nil)
	const srcURL = "https://gitlab.com/grp/sub/repo/-/tree/main/templates/priv"

	// Plant GitHub secrets across every scope; they must never reach GitLab.
	const ghTok = "ghp_must_never_go_to_gitlab_0123456789"
	p2bSetSecret(t, srv, secret.ScopeProject, project.ID, "GITHUB_TOKEN", ghTok)
	p2bSetSecret(t, srv, secret.ScopeProject, project.ID, "GH_GRP__REPO", ghTok)
	p2bSetSecret(t, srv, secret.ScopeHub, srv.HubID(), "GITHUB_TOKEN", ghTok)
	p2bSetSecret(t, srv, secret.ScopeUser, alice.ID, "GITHUB_TOKEN", ghTok)

	// Project scope: repo key -> group key -> default key.
	p2bSetSecret(t, srv, secret.ScopeProject, project.ID, "GL_GRP__SUB__REPO", "glpat-proj-repo")
	p2bSetSecret(t, srv, secret.ScopeProject, project.ID, "GL_GRP", "glpat-proj-grp")
	p2bSetSecret(t, srv, secret.ScopeProject, project.ID, "GITLAB_TOKEN", "glpat-proj-def")

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+project.ID+"/import-templates",
		ImportTemplatesRequest{SourceURL: srcURL})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	projTmpl, err := s.GetTemplateBySlug(ctx, "priv", store.TemplateScopeProject, project.ID)
	require.NoError(t, err)

	// Reimport with repo key.
	repo.Branches["main"] = sha2
	fake.ResetRequests()
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/templates/"+projTmpl.ID+"/reimport", map[string]any{})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	for _, r := range fake.Requests() {
		assert.Equal(t, "Bearer glpat-proj-repo", r.Authorization)
		assert.NotContains(t, r.Authorization, ghTok)
	}

	// Remove repo key -> falls back to GL_GRP.
	p2bDeleteSecret(t, srv, secret.ScopeProject, project.ID, "GL_GRP__SUB__REPO")
	repo.Branches["main"] = sha3
	fake.ResetRequests()
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/templates/"+projTmpl.ID+"/reimport", map[string]any{})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	for _, r := range fake.Requests() {
		assert.Equal(t, "Bearer glpat-proj-grp", r.Authorization)
	}

	// Remove group key -> falls back to GITLAB_TOKEN.
	p2bDeleteSecret(t, srv, secret.ScopeProject, project.ID, "GL_GRP")
	repo.Branches["main"] = sha4
	fake.ResetRequests()
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/templates/"+projTmpl.ID+"/reimport", map[string]any{})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	for _, r := range fake.Requests() {
		assert.Equal(t, "Bearer glpat-proj-def", r.Authorization)
	}

	// Global scope: uses Hub secret.
	p2bSetSecret(t, srv, secret.ScopeHub, srv.HubID(), "GL_GRP__SUB__REPO", "glpat-hub")
	repo.Branches["main"] = sha1
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/resources/import", ImportResourcesRequest{
		Kind:      "template",
		Scope:     store.TemplateScopeGlobal,
		SourceURL: srcURL,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	globalTmpl, err := s.GetTemplateBySlug(ctx, "priv", store.TemplateScopeGlobal, "")
	require.NoError(t, err)

	repo.Branches["main"] = sha2
	fake.ResetRequests()
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/templates/"+globalTmpl.ID+"/reimport", map[string]any{})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NotEmpty(t, fake.Requests())
	for _, r := range fake.Requests() {
		assert.Equal(t, "Bearer glpat-hub", r.Authorization)
		assert.NotContains(t, r.Authorization, ghTok)
	}

	// User scope: uses Alice's own secret.
	p2bSetSecret(t, srv, secret.ScopeUser, alice.ID, "GL_GRP__SUB__REPO", "glpat-alice")
	repo.Branches["main"] = sha1
	rec = doRequestAsUser(t, srv, alice, http.MethodPost, "/api/v1/resources/import", ImportResourcesRequest{
		Kind:      "template",
		Scope:     store.TemplateScopeUser,
		SourceURL: srcURL,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	userTmpl, err := s.GetTemplateBySlug(ctx, "priv", store.TemplateScopeUser, alice.ID)
	require.NoError(t, err)

	repo.Branches["main"] = sha2
	fake.ResetRequests()
	rec = doRequestAsUser(t, srv, alice, http.MethodPost, "/api/v1/templates/"+userTmpl.ID+"/reimport", map[string]any{})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NotEmpty(t, fake.Requests())
	for _, r := range fake.Requests() {
		assert.Equal(t, "Bearer glpat-alice", r.Authorization)
		assert.NotContains(t, r.Authorization, ghTok)
	}

	// Cross-provider isolation in reverse: GitHub reimport never sends GitLab tokens.
	const glPoison = "glpat-must-never-go-to-github"
	p2bSetSecret(t, srv, secret.ScopeHub, srv.HubID(), "GITLAB_TOKEN", glPoison)
	var ghAuthSeen []string
	srv.templateGitHubClient = githubfetch.New(githubfetch.Options{
		Endpoint: githubfetch.DefaultEndpoint(),
		Doer: p2bDoerFunc(func(_ context.Context, req scmfetch.Request) (*scmfetch.Response, error) {
			ghAuthSeen = append(ghAuthSeen, req.Authorization)
			var body string
			switch {
			case strings.Contains(req.URL, "/git/matching-refs/heads/"):
				body = `[{"ref":"refs/heads/main","object":{"sha":"` + sha2 + `","type":"commit"}}]`
			case strings.Contains(req.URL, "/git/matching-refs/tags/"):
				body = `[]`
			case strings.Contains(req.URL, "/commits/"):
				body = `{"sha":"` + sha2 + `"}`
			case strings.Contains(req.URL, "/git/trees/"):
				blobSHA := gitlabfake.GitBlobSHA([]byte("harness: gemini\n"))
				body = `{"sha":"` + sha2 + `","tree":[{"path":"templates/gh-demo/scion-agent.yaml","mode":"100644","type":"blob","size":16,"sha":"` + blobSHA + `"}]}`
			default:
				body = "harness: gemini\n"
			}
			return &scmfetch.Response{
				Status: http.StatusOK,
				Header: make(http.Header),
				Body:   io.NopCloser(bytes.NewBufferString(body)),
			}, nil
		}),
		Cooldown:   scmfetch.NewCooldown(nil),
		MaxRetries: 0,
	})
	ghTmpl := &store.Template{
		ID:           tid("gh-iso-tpl"),
		Name:         "gh-demo",
		Slug:         "gh-demo",
		Scope:        store.TemplateScopeGlobal,
		Status:       store.TemplateStatusActive,
		SourceURL:    "https://github.com/acme/repo/tree/main/templates/gh-demo",
		SourceCommit: sha1,
		ContentHash:  "old-hash",
	}
	require.NoError(t, s.CreateTemplate(ctx, ghTmpl))

	rec = doRequest(t, srv, http.MethodPost, "/api/v1/templates/"+ghTmpl.ID+"/reimport", map[string]any{})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NotEmpty(t, ghAuthSeen)
	for _, auth := range ghAuthSeen {
		assert.NotContains(t, auth, glPoison)
		assert.Equal(t, "Bearer "+ghTok, auth)
	}
}

// TestGitLabTemplateReimport_ExperimentOffUnchanged verifies that with
// scm.multi_provider disabled, GitLab template reimport (stored or override) is
// refused with the exact GitHub-only error and zero GitLab network traffic.
func TestGitLabTemplateReimport_ExperimentOffUnchanged(t *testing.T) {
	srv, s := p2bSetupServer(t, false, false)
	ctx := context.Background()

	fake := gitlabfake.New()
	defer fake.Close()
	srv.templateGitLabClient = p2bNewGitLabClient(fake, nil)

	tmpl := &store.Template{
		ID:           tid("gl-off-tpl"),
		Name:         "demo",
		Slug:         "demo",
		Scope:        store.TemplateScopeGlobal,
		Status:       store.TemplateStatusActive,
		SourceURL:    "https://gitlab.com/grp/sub/repo/-/tree/main/templates/demo",
		SourceCommit: "1111111111111111111111111111111111111111",
		ContentHash:  "hash1",
	}
	require.NoError(t, s.CreateTemplate(ctx, tmpl))

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/templates/"+tmpl.ID+"/reimport", map[string]any{})
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	var errResp ErrorResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp))
	assert.Equal(t, "unsupported_source", errResp.Error.Code)
	assert.Equal(t, errTemplateSourceUnsupported.Error(), errResp.Error.Message)
	assert.Empty(t, fake.Requests())
}

// TestGitLabTemplateDrift_DetectedNotDetectedAndExperimentOff verifies GitLab
// template drift checks via scmfetch.Fetcher + tree blob fingerprinting:
//   - same commit -> no warning;
//   - unrelated commit with unchanged template folder -> no warning;
//   - commit modifying template folder -> advisory warning naming gitlab.com/...;
//   - private repo uses GL_* project secret and never sends GITHUB_TOKEN;
//   - experiment off -> no drift check and zero GitLab requests.
func TestGitLabTemplateDrift_DetectedNotDetectedAndExperimentOff(t *testing.T) {
	srv, s := p2bSetupServer(t, true, true)
	ctx := context.Background()

	const (
		sha1 = "1111111111111111111111111111111111111111"
		sha2 = "2222222222222222222222222222222222222222"
		sha3 = "3333333333333333333333333333333333333333"
	)

	fake := gitlabfake.New()
	defer fake.Close()

	repo := gitlabfake.NewRepo("grp/sub/repo")
	repo.Private = true
	repo.AcceptedTokens = []string{"glpat-drift-secret"}
	repo.Branches["main"] = sha1
	repo.AddCommit(sha1, map[string][]byte{
		"templates/demo/scion-agent.yaml": []byte("harness: claude\n"),
		"README.md":                       []byte("v1"),
	})
	repo.AddCommit(sha2, map[string][]byte{
		"templates/demo/scion-agent.yaml": []byte("harness: claude\n"),
		"README.md":                       []byte("v2 unrelated"),
	})
	repo.AddCommit(sha3, map[string][]byte{
		"templates/demo/scion-agent.yaml": []byte("harness: gemini\n"),
		"README.md":                       []byte("v3 template changed"),
	})
	fake.AddRepo(repo)

	srv.templateDrift.gitlabClient = p2bNewGitLabClient(fake, nil)
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	srv.templateDrift.now = func() time.Time { return now }

	project := &store.Project{
		ID:        tid("gl-drift-proj"),
		Name:      "GL Drift",
		Slug:      "gl-drift",
		GitRemote: "git@gitlab.com:grp/sub/repo.git",
	}
	require.NoError(t, s.CreateProject(ctx, project))
	p2bSetSecret(t, srv, secret.ScopeProject, project.ID, "GL_GRP__SUB__REPO", "glpat-drift-secret")
	p2bSetSecret(t, srv, secret.ScopeProject, project.ID, "GITHUB_TOKEN", "ghp_drift_must_not_leak")

	tmpl := &store.Template{
		ID:           tid("gl-drift-tpl"),
		Name:         "demo",
		Slug:         "demo",
		Scope:        store.TemplateScopeProject,
		ScopeID:      project.ID,
		SourceURL:    "https://gitlab.com/grp/sub/repo/-/tree/main/templates/demo",
		SourceCommit: sha1,
	}

	// 1. Same commit -> no drift.
	ch, cancel := srv.startTemplateDriftCheck(ctx, project, tmpl, "agent-1")
	warn := awaitTemplateDriftWarning(ch)
	cancel()
	assert.Empty(t, warn)
	require.NotEmpty(t, fake.Requests())
	for _, r := range fake.Requests() {
		assert.Equal(t, "Bearer glpat-drift-secret", r.Authorization)
	}

	// 2. Newer commit with unchanged template folder -> no drift.
	now = now.Add(2 * time.Minute)
	repo.Branches["main"] = sha2
	fake.ResetRequests()
	ch, cancel = srv.startTemplateDriftCheck(ctx, project, tmpl, "agent-2")
	warn = awaitTemplateDriftWarning(ch)
	cancel()
	assert.Empty(t, warn, "unrelated commit must not report template drift")

	// 3. Newer commit with changed template folder -> drift warning!
	now = now.Add(2 * time.Minute)
	repo.Branches["main"] = sha3
	fake.ResetRequests()
	ch, cancel = srv.startTemplateDriftCheck(ctx, project, tmpl, "agent-3")
	warn = awaitTemplateDriftWarning(ch)
	cancel()
	require.NotEmpty(t, warn)
	assert.Contains(t, warn, "gitlab.com/grp/sub/repo/templates/demo")
	assert.Contains(t, warn, sha1[:7])
	assert.Contains(t, warn, `"main"`)
	for _, r := range fake.Requests() {
		assert.Equal(t, "Bearer glpat-drift-secret", r.Authorization)
		assert.NotContains(t, r.Authorization, "ghp_drift_must_not_leak")
	}

	// 4. Experiment off -> no drift check and zero GitLab wire traffic.
	p2bSetExperiments(t, srv, map[string]bool{
		experiments.SCMMultiProvider:     false,
		experiments.TemplateDriftWarning: true,
	})
	fake.ResetRequests()
	assert.Nil(t, srv.resolveTemplateDriftTarget(project, tmpl))
	assert.Empty(t, fake.Requests())
}

// TestGitLabHarnessConfigReimport_StoredOverrideAndExperimentOff verifies
// harness-config reimport from GitLab (stored URL, scheme-less override,
// private credential isolation, and experiment-off refusal).
func TestGitLabHarnessConfigReimport_StoredOverrideAndExperimentOff(t *testing.T) {
	srv, s := p2bSetupServer(t, true, false)
	ctx := context.Background()

	project := &store.Project{ID: tid("gl-hc-proj"), Name: "GL HC", Slug: "gl-hc"}
	require.NoError(t, s.CreateProject(ctx, project))

	const (
		sha1 = "4444444444444444444444444444444444444444"
		sha2 = "5555555555555555555555555555555555555555"
	)

	fake := gitlabfake.New()
	defer fake.Close()

	repo := gitlabfake.NewRepo("grp/sub/repo")
	repo.Private = true
	repo.AcceptedTokens = []string{"glpat-hc-secret"}
	repo.Branches["main"] = sha1
	repo.AddCommit(sha1, map[string][]byte{
		"harness-configs/my-claude/config.yaml": []byte("harness: claude\nimage: example.com/claude:v1\n"),
	})
	repo.AddCommit(sha2, map[string][]byte{
		"harness-configs/my-claude/config.yaml": []byte("harness: claude\nimage: example.com/claude:v2\n"),
	})
	fake.AddRepo(repo)

	srv.templateGitLabClient = p2bNewGitLabClient(fake, nil)
	p2bSetSecret(t, srv, secret.ScopeProject, project.ID, "GL_GRP__SUB__REPO", "glpat-hc-secret")
	p2bSetSecret(t, srv, secret.ScopeProject, project.ID, "GITHUB_TOKEN", "ghp_hc_must_not_leak")

	const hcURL = "https://gitlab.com/grp/sub/repo/-/tree/main/harness-configs/my-claude"

	// Import initial harness-config from GitLab.
	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+project.ID+"/import-harness-configs",
		ImportHarnessConfigsRequest{SourceURL: hcURL})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	hc, err := s.GetHarnessConfigBySlug(ctx, "my-claude", store.HarnessConfigScopeProject, project.ID)
	require.NoError(t, err)
	hash1 := hc.ContentHash
	require.NotEmpty(t, hash1)

	// Reimport from stored GitLab URL after commit advances.
	repo.Branches["main"] = sha2
	fake.ResetRequests()
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/harness-configs/"+hc.ID+"/reimport", map[string]any{})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	hc, err = s.GetHarnessConfig(ctx, hc.ID)
	require.NoError(t, err)
	assert.NotEqual(t, hash1, hc.ContentHash)
	require.NotEmpty(t, fake.Requests())
	for _, r := range fake.Requests() {
		assert.Equal(t, "Bearer glpat-hc-secret", r.Authorization)
		assert.NotContains(t, r.Authorization, "ghp_hc_must_not_leak")
	}

	// Scheme-less gitlab.com/... override accepted when experiment is on.
	fake.ResetRequests()
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/harness-configs/"+hc.ID+"/reimport",
		ReimportHarnessConfigRequest{SourceURL: "gitlab.com/grp/sub/repo/-/tree/main/harness-configs/my-claude"})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NotEmpty(t, fake.Requests())

	// Experiment off: stored GitLab URL and scheme-less override both refused, zero wire traffic.
	p2bSetExperiments(t, srv, map[string]bool{experiments.SCMMultiProvider: false})
	fake.ResetRequests()
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/harness-configs/"+hc.ID+"/reimport", map[string]any{})
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	assert.Empty(t, fake.Requests())

	rec = doRequest(t, srv, http.MethodPost, "/api/v1/harness-configs/"+hc.ID+"/reimport",
		ReimportHarnessConfigRequest{SourceURL: "gitlab.com/grp/sub/repo/-/tree/main/harness-configs/my-claude"})
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	assert.Empty(t, fake.Requests())
}

// TestGitLabSkillsDiscoverDirectory_NestedGroupSlashedBranchRefTypeAndExperimentOff
// verifies POST /api/v1/skills/discover-directory for GitLab folders:
//   - nested group, slashed branch, ?ref_type=heads, ?token=GL_SKILL_TOK,
//     #fragment, and userinfo stripping without echoing credentials;
//   - private repo authenticated via project GL_* secret with cross-provider
//     isolation;
//   - bare repo and /-/blob/ URLs rejected up front;
//   - experiment off returns the exact GitHub-only error with zero GitLab traffic.
func TestGitLabSkillsDiscoverDirectory_NestedGroupSlashedBranchRefTypeAndExperimentOff(t *testing.T) {
	srv, s := p2bSetupServer(t, true, false)
	ctx := context.Background()

	createTestUserWithRole(t, s, tid("gl-disc-admin"), "gl-disc-admin@test.com", "admin", store.SystemRoleSuperAdmin)
	admin, err := s.GetUser(ctx, tid("gl-disc-admin"))
	require.NoError(t, err)

	project := &store.Project{ID: tid("gl-disc-proj"), Name: "GL Disc", Slug: "gl-disc"}
	require.NoError(t, s.CreateProject(ctx, project))

	const sha1 = "6666666666666666666666666666666666666666"
	fake := gitlabfake.New()
	defer fake.Close()

	repo := gitlabfake.NewRepo("grp/sub/repo")
	repo.Private = true
	repo.AcceptedTokens = []string{"glpat-disc-secret"}
	repo.Branches["release/v1"] = sha1
	repo.AddCommit(sha1, map[string][]byte{
		"skills/alpha-skill/SKILL.md": []byte("---\nname: alpha-skill\n---\nAlpha\n"),
		"skills/beta-skill/SKILL.md":  []byte("---\nname: beta-skill\n---\nBeta\n"),
		"skills/not-a-skill/README":   []byte("no marker"),
	})
	fake.AddRepo(repo)

	srv.templateGitLabClient = p2bNewGitLabClient(fake, nil)
	p2bSetSecret(t, srv, secret.ScopeProject, project.ID, "GL_GRP__SUB__REPO", "glpat-disc-secret")
	p2bSetSecret(t, srv, secret.ScopeProject, project.ID, "GITHUB_TOKEN", "ghp_disc_must_not_leak")

	// 1. Discover with nested group, slashed branch, ?ref_type=heads, ?token=, #fragment, and userinfo.
	rec := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/skills/discover-directory", DiscoverSkillsRequest{
		SourceURL: "https://oauth2:pastedsecret@GitLab.com/grp/sub/repo/-/tree/release/v1/skills?ref_type=heads&token=GL_SKILL_TOK#section",
		ProjectID: project.ID,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.NotContains(t, rec.Body.String(), "pastedsecret")
	assert.NotContains(t, rec.Body.String(), "ref_type")
	assert.NotContains(t, rec.Body.String(), "#section")

	var resp DiscoverSkillsResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, 2, resp.Count)
	assert.Contains(t, resp.Skipped, "not-a-skill")

	byName := map[string]string{}
	for _, sk := range resp.Skills {
		byName[sk.Name] = sk.URI
	}
	assert.Equal(t, "https://gitlab.com/grp/sub/repo/-/tree/release/v1/skills/alpha-skill?token=GL_SKILL_TOK", byName["alpha-skill"])
	assert.Equal(t, "https://gitlab.com/grp/sub/repo/-/tree/release/v1/skills/beta-skill?token=GL_SKILL_TOK", byName["beta-skill"])

	require.NotEmpty(t, fake.Requests())
	for _, r := range fake.Requests() {
		assert.Equal(t, "Bearer glpat-disc-secret", r.Authorization)
		assert.NotContains(t, r.Authorization, "ghp_disc_must_not_leak")
	}

	// 2. Bare repo URL and /-/blob/ URL are rejected up front without network traffic.
	fake.ResetRequests()
	for _, bad := range []string{
		"https://gitlab.com/grp/sub/repo",
		"https://gitlab.com/grp/sub/repo/-/blob/release/v1/skills/alpha-skill/SKILL.md",
	} {
		rec = doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/skills/discover-directory", DiscoverSkillsRequest{
			SourceURL: bad,
			ProjectID: project.ID,
		})
		assert.Equal(t, http.StatusBadRequest, rec.Code, "expected 400 for %s: %s", bad, rec.Body.String())
	}
	assert.Empty(t, fake.Requests())

	// 3. Experiment off: gitlab.com returns exact GitHub-only error, zero wire traffic.
	p2bSetExperiments(t, srv, map[string]bool{experiments.SCMMultiProvider: false})
	fake.ResetRequests()
	rec = doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/skills/discover-directory", DiscoverSkillsRequest{
		SourceURL: "https://gitlab.com/grp/sub/repo/-/tree/release/v1/skills",
		ProjectID: project.ID,
	})
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "sourceUrl must be an https://github.com/... URL")
	assert.Empty(t, fake.Requests())
}

// TestGitLabImport_ExperimentOffFallbackBlockedWorkstationAndHostedAllowlist
// verifies that when scm.multi_provider is off, the Hub's non-SCM fallback into
// config.FetchRemoteTemplateWithResult never dispatches GitLab URLs through
// pkg/config's local registry — neither on a workstation Hub nor on a hosted
// Hub whose allowed_import_sources covers gitlab.com. When the experiment is
// enabled on a hosted Hub with an allowlist, the import routes through
// fetchSCMForImport (Hub registry + project credential), not the local registry.
func TestGitLabImport_ExperimentOffFallbackBlockedWorkstationAndHostedAllowlist(t *testing.T) {
	const sha = "7777777777777777777777777777777777777777"
	const (
		tplURL = "https://gitlab.com/grp/repo/-/tree/main/templates/demo"
		hcURL  = "https://gitlab.com/grp/repo/-/tree/main/harness-configs/my-claude"
	)

	// Install a fake GitLab fetcher into pkg/config's local test registry so
	// any accidental fallback dispatch is observed directly rather than failing
	// with a network timeout.
	localFake := gitlabfake.New()
	defer localFake.Close()
	localRepo := gitlabfake.NewRepo("grp/repo")
	localRepo.Branches["main"] = sha
	localRepo.AddCommit(sha, map[string][]byte{
		"templates/demo/scion-agent.yaml":       []byte("harness: claude\n"),
		"harness-configs/my-claude/config.yaml": []byte("harness: claude\nimage: example.com/claude:v1\n"),
	})
	localFake.AddRepo(localRepo)
	localReg := scmfetch.NewRegistry(nil)
	gitlabfetch.Register(localReg, p2bNewGitLabClient(localFake, nil))
	t.Cleanup(config.SetSCMRegistryForTest(localReg))

	t.Run("workstation Hub experiment off refuses GitLab template and harness-config", func(t *testing.T) {
		srv, s := p2bSetupServer(t, false, false)
		srv.workstation = true
		ctx := context.Background()

		project := &store.Project{ID: tid("ws-off-proj"), Name: "WS Off", Slug: "ws-off"}
		require.NoError(t, s.CreateProject(ctx, project))

		localFake.ResetRequests()
		rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+project.ID+"/import-templates",
			ImportTemplatesRequest{SourceURL: tplURL})
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "unsupported remote template type")
		assert.Empty(t, localFake.Requests(), "workstation fallback must not dispatch GitLab with experiment off")

		rec = doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+project.ID+"/import-harness-configs",
			ImportHarnessConfigsRequest{SourceURL: hcURL})
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "unsupported remote template type")
		assert.Empty(t, localFake.Requests(), "workstation harness-config fallback must not dispatch GitLab with experiment off")
	})

	t.Run("hosted Hub with allowlist and experiment off refuses GitLab template and harness-config", func(t *testing.T) {
		srv, s := p2bSetupServer(t, false, false)
		srv.config.AllowedImportSources = []string{"https://gitlab.com/"}
		ctx := context.Background()

		project := &store.Project{ID: tid("hosted-al-off-proj"), Name: "Hosted AL Off", Slug: "hosted-al-off"}
		require.NoError(t, s.CreateProject(ctx, project))

		localFake.ResetRequests()
		rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+project.ID+"/import-templates",
			ImportTemplatesRequest{SourceURL: tplURL})
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "unsupported remote template type")
		assert.Empty(t, localFake.Requests(), "hosted allowlist fallback must not dispatch GitLab with experiment off")

		rec = doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+project.ID+"/import-harness-configs",
			ImportHarnessConfigsRequest{SourceURL: hcURL})
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "unsupported remote template type")
		assert.Empty(t, localFake.Requests(), "hosted allowlist harness-config fallback must not dispatch GitLab with experiment off")
	})

	t.Run("hosted Hub with allowlist and experiment on routes through fetchSCMForImport with scope credential", func(t *testing.T) {
		srv, s := p2bSetupServer(t, true, false)
		srv.config.AllowedImportSources = []string{"https://gitlab.com/"}
		ctx := context.Background()

		project := &store.Project{ID: tid("hosted-al-on-proj"), Name: "Hosted AL On", Slug: "hosted-al-on"}
		require.NoError(t, s.CreateProject(ctx, project))

		hubFake := gitlabfake.New()
		defer hubFake.Close()
		hubRepo := gitlabfake.NewRepo("grp/repo")
		hubRepo.Private = true
		hubRepo.AcceptedTokens = []string{"glpat-hub-allowlist-tok"}
		hubRepo.Branches["main"] = sha
		hubRepo.AddCommit(sha, map[string][]byte{
			"templates/demo/scion-agent.yaml": []byte("harness: claude\n"),
		})
		hubFake.AddRepo(hubRepo)
		srv.templateGitLabClient = p2bNewGitLabClient(hubFake, nil)
		p2bSetSecret(t, srv, secret.ScopeProject, project.ID, "GL_GRP__REPO", "glpat-hub-allowlist-tok")

		localFake.ResetRequests()
		rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+project.ID+"/import-templates",
			ImportTemplatesRequest{SourceURL: tplURL})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Empty(t, localFake.Requests(), "hosted import must not use pkg/config local registry")
		require.NotEmpty(t, hubFake.Requests())
		for _, r := range hubFake.Requests() {
			assert.Equal(t, "Bearer glpat-hub-allowlist-tok", r.Authorization)
		}
	})
}

// Keep githubfetch import referenced for compile-time verification of the
// *githubfetch.Fetcher fast path.
var _ scmfetch.Fetcher = (*githubfetch.Fetcher)(nil)
