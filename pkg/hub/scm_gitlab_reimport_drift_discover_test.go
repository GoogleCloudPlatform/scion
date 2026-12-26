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
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/adofetch"
	"github.com/GoogleCloudPlatform/scion/pkg/adofetch/adofake"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/bitbucketfetch"
	"github.com/GoogleCloudPlatform/scion/pkg/bitbucketfetch/bitbucketfake"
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
		"templates/demo/scion-agent.yaml": []byte("default_harness_config: claude\n"),
		"README.md":                       []byte("v1"),
	})
	repo.AddCommit(sha2, map[string][]byte{
		"templates/demo/scion-agent.yaml": []byte("default_harness_config: claude\n"),
		"README.md":                       []byte("v2 unrelated"),
	})
	repo.AddCommit(sha3, map[string][]byte{
		"templates/demo/scion-agent.yaml": []byte("default_harness_config: gemini\n"),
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
	assert.Equal(t, "https://gitlab.com/grp/sub/repo/-/tree/release/v1/templates/demo", tmpl.SourceURL)
	initialHash := tmpl.ContentHash
	require.NotEmpty(t, initialHash)

	// 1. Same commit: no-op without downloading archive.tar.gz (both without
	// override and with an override carrying ?ref_type=heads, proving the
	// override is canonicalized before the tmpl.SourceURL == sourceURL check).
	fake.ResetRequests()
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/templates/"+tmpl.ID+"/reimport", map[string]any{})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, 0, p2bCountArchiveRequests(fake.Requests()), "same-commit reimport must skip archive download")

	fake.ResetRequests()
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/templates/"+tmpl.ID+"/reimport", ReimportTemplateRequest{SourceURL: importURL})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, 0, p2bCountArchiveRequests(fake.Requests()), "same-commit reimport with ?ref_type= override must canonicalize and skip archive download")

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
	repo.AddCommit(sha1, map[string][]byte{"templates/priv/scion-agent.yaml": []byte("default_harness_config: claude\n")})
	repo.AddCommit(sha2, map[string][]byte{"templates/priv/scion-agent.yaml": []byte("default_harness_config: gemini\n")})
	repo.AddCommit(sha3, map[string][]byte{"templates/priv/scion-agent.yaml": []byte("default_harness_config: codex\n")})
	repo.AddCommit(sha4, map[string][]byte{"templates/priv/scion-agent.yaml": []byte("default_harness_config: opencode\n")})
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
				blobSHA := gitlabfake.GitBlobSHA([]byte("default_harness_config: gemini\n"))
				body = `{"sha":"` + sha2 + `","tree":[` +
					`{"path":"templates","mode":"040000","type":"tree","sha":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},` +
					`{"path":"templates/gh-demo","mode":"040000","type":"tree","sha":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"},` +
					`{"path":"templates/gh-demo/scion-agent.yaml","mode":"100644","type":"blob","size":16,"sha":"` + blobSHA + `"}]}`
			default:
				body = "default_harness_config: gemini\n"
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
		"templates/demo/scion-agent.yaml": []byte("default_harness_config: claude\n"),
		"README.md":                       []byte("v1"),
	})
	repo.AddCommit(sha2, map[string][]byte{
		"templates/demo/scion-agent.yaml": []byte("default_harness_config: claude\n"),
		"README.md":                       []byte("v2 unrelated"),
	})
	repo.AddCommit(sha3, map[string][]byte{
		"templates/demo/scion-agent.yaml": []byte("default_harness_config: gemini\n"),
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

	// 4. Remote-match guard: a project with a different GitLab remote or a
	// GitHub remote must not run drift checks for a GitLab template.
	fake.ResetRequests()
	for _, mismatchedRemote := range []string{
		"git@gitlab.com:other/repo.git",
		"https://github.com/grp/repo.git",
	} {
		otherProj := &store.Project{
			ID:        tid("gl-drift-mismatch-" + mismatchedRemote),
			Name:      "Mismatch",
			Slug:      "mismatch",
			GitRemote: mismatchedRemote,
		}
		assert.Nil(t, srv.resolveTemplateDriftTarget(otherProj, tmpl),
			"mismatched project remote %q must not resolve drift target for GitLab template", mismatchedRemote)
	}
	assert.Empty(t, fake.Requests())

	// 5. Experiment off -> no drift check and zero GitLab wire traffic.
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
	assert.Contains(t, rec.Body.String(), `"code":"validation_error"`)
	assert.Contains(t, rec.Body.String(), invalidSourceURLMessage)
	assert.Empty(t, fake.Requests())
}

// TestSCMSkillsDiscoverDirectory_MultiProviderAndExperimentOff verifies
// POST /api/v1/skills/discover-directory for GitLab, Azure DevOps, and
// Bitbucket behind scm.multi_provider:
//   - experiment on: discovers skills (including spaced and non-ASCII names),
//     strips userinfo and unknown query params, returns canonical gl://, ado://,
//     bb:// (or canonical https for custom paths) URIs with ?token= preserved,
//     and every discovered URI is accepted and normalized by project skill-add;
//   - experiment off: returns the exact GitHub-only error with zero traffic.
func TestSCMSkillsDiscoverDirectory_MultiProviderAndExperimentOff(t *testing.T) {
	srv, s := p2bSetupServer(t, true, false)
	ctx := context.Background()

	createTestUserWithRole(t, s, tid("gl-disc-admin"), "gl-disc-admin@test.com", "admin", store.SystemRoleSuperAdmin)
	admin, err := s.GetUser(ctx, tid("gl-disc-admin"))
	require.NoError(t, err)

	project := &store.Project{ID: tid("gl-disc-proj"), Name: "GL Disc", Slug: "gl-disc"}
	require.NoError(t, s.CreateProject(ctx, project))

	const sha = "4444444444444444444444444444444444444444"
	skillFiles := map[string][]byte{
		"skills/my skill/SKILL.md": []byte("# Spaced\n"),
		"skills/café/SKILL.md":     []byte("# Non-ASCII\n"),
		"custom/my skill/SKILL.md": []byte("# Custom Spaced\n"),
	}

	glFake := gitlabfake.New()
	defer glFake.Close()
	glRepo := gitlabfake.NewRepo("grp/sub/repo")
	glRepo.Branches["main"] = sha
	glRepo.AddCommit(sha, skillFiles)
	glFake.AddRepo(glRepo)
	srv.templateGitLabClient = p2bNewGitLabClient(glFake, nil)

	adoFake := adofake.New()
	defer adoFake.Close()
	adoRepo := adofake.NewRepo("org", "proj", "repo")
	adoRepo.Branches["main"] = sha
	adoRepo.AddCommit(sha, skillFiles)
	adoFake.AddRepo(adoRepo)
	srv.templateADOClient = adofetch.New(adofetch.Options{
		Endpoint:   adofetch.DefaultEndpoint(),
		Doer:       adoFake.Doer(),
		Cooldown:   scmfetch.NewCooldown(nil),
		MaxRetries: 0,
	})

	bbFake := bitbucketfake.New()
	defer bbFake.Close()
	bbRepo := bitbucketfake.NewRepo("ws", "repo")
	bbRepo.Branches["main"] = sha
	bbRepo.AddCommit(sha, skillFiles)
	bbFake.AddRepo(bbRepo)
	srv.templateBitbucketClient = bitbucketfetch.New(bitbucketfetch.Options{
		Endpoint:   bitbucketfetch.DefaultEndpoint(),
		Doer:       bbFake.Doer(),
		Cooldown:   scmfetch.NewCooldown(nil),
		MaxRetries: 0,
	})
	srv.templateGitHubClient = githubfetch.New(githubfetch.Options{
		Endpoint: githubfetch.DefaultEndpoint(),
		Doer: p2bDoerFunc(func(_ context.Context, req scmfetch.Request) (*scmfetch.Response, error) {
			t.Fatalf("unexpected live GitHub HTTP request: %s", req.URL)
			return nil, nil
		}),
		Cooldown:   githubfetch.NewCooldown(nil),
		MaxRetries: 0,
	})

	// 1. Experiment on: discover -> add -> normalize for GitLab, ADO, Bitbucket
	// with spaced and non-ASCII skill names, userinfo stripped, ?token= preserved.
	discoverCases := []struct {
		name      string
		sourceURL string
		wantURIs  []string
	}{
		{
			name:      "gitlab nested group with ref_type and userinfo",
			sourceURL: "https://oauth2:pastedsecret@GitLab.com/grp/sub/repo/-/tree/main/skills?ref_type=heads&token=GL_SKILL_TOK#section",
			wantURIs: []string{
				"gl://grp/sub/repo//café@main?token=GL_SKILL_TOK",
				"gl://grp/sub/repo//my skill@main?token=GL_SKILL_TOK",
			},
		},
		{
			name:      "ado skills/ directory",
			sourceURL: "https://pat:pastedsecret@dev.azure.com/org/proj/_git/repo?path=/skills&version=GBmain&token=ADO_SKILL_TOK",
			wantURIs: []string{
				"ado://org/proj/repo/café@main?token=ADO_SKILL_TOK",
				"ado://org/proj/repo/my skill@main?token=ADO_SKILL_TOK",
			},
		},
		{
			name:      "ado custom directory keeps canonical https with &token=",
			sourceURL: "https://dev.azure.com/org/proj/_git/repo?path=/custom&version=GBmain&token=ADO_SKILL_TOK",
			wantURIs: []string{
				"https://dev.azure.com/org/proj/_git/repo?path=/custom/my%20skill&version=GBmain&token=ADO_SKILL_TOK",
			},
		},
		{
			name:      "bitbucket skills/ directory",
			sourceURL: "https://x-token-auth:pastedsecret@Bitbucket.org/ws/repo/src/main/skills?token=BB_SKILL_TOK",
			wantURIs: []string{
				"bb://ws/repo/café@main?token=BB_SKILL_TOK",
				"bb://ws/repo/my skill@main?token=BB_SKILL_TOK",
			},
		},
	}

	for _, tc := range discoverCases {
		t.Run(tc.name, func(t *testing.T) {
			rec := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/skills/discover-directory", DiscoverSkillsRequest{
				SourceURL: tc.sourceURL,
				ProjectID: project.ID,
			})
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			assert.NotContains(t, rec.Body.String(), "pastedsecret")

			var resp DiscoverSkillsResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
			gotURIs := make([]string, 0, len(resp.Skills))
			for _, sk := range resp.Skills {
				gotURIs = append(gotURIs, sk.URI)

				// Every discovered URI must be accepted by project skill-add and
				// round-trip identically through api.NormalizeSkillURI.
				norm, nerr := api.NormalizeSkillURI(sk.URI)
				require.NoError(t, nerr, "NormalizeSkillURI(%q)", sk.URI)
				assert.Equal(t, sk.URI, norm)

				addRec := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/projects/"+project.ID+"/injected-skills", api.SkillInjectionEntry{
					SkillURI: sk.URI,
				})
				require.Equal(t, http.StatusCreated, addRec.Code, "add %q: %s", sk.URI, addRec.Body.String())
			}
			assert.ElementsMatch(t, tc.wantURIs, gotURIs)
		})
	}

	// 1b. Experiment on: bad GitHub directory URL and unknown host still return
	// exact GitHub error strings.
	rec := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/skills/discover-directory", DiscoverSkillsRequest{
		SourceURL: "https://github.com/org/repo/blob/main/skills",
		ProjectID: project.ID,
	})
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "sourceUrl must point to a directory in a GitHub repository (e.g. https://github.com/org/repo/tree/main/skills)")

	rec = doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/skills/discover-directory", DiscoverSkillsRequest{
		SourceURL: "https://example.com/org/repo/tree/main/skills",
		ProjectID: project.ID,
	})
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "sourceUrl must be an https://github.com/... URL")

	// 1c. Base parity: a GitHub /tree/ URL that githubfetch.ParseURL rejects
	// (e.g. invalid owner segment with leading hyphen) proceeds to fetch and
	// returns discover_failed with zero wire traffic, not the missing-/tree/
	// invalid_request message.
	rec = doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/skills/discover-directory", DiscoverSkillsRequest{
		SourceURL: "https://github.com/-bad/repo/tree/main/skills",
		ProjectID: project.ID,
	})
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), ErrCodeDiscoverFailed)

	// 2. Experiment off: gitlab.com, dev.azure.com, bitbucket.org all return
	// exact GitHub-only error, zero wire traffic.
	p2bSetExperiments(t, srv, map[string]bool{experiments.SCMMultiProvider: false})
	glFake.ResetRequests()
	adoFake.ResetRequests()
	bbFake.ResetRequests()
	for _, raw := range []string{
		"https://gitlab.com/grp/sub/repo/-/tree/main/skills",
		"https://dev.azure.com/org/proj/_git/repo?path=/skills&version=GBmain",
		"https://bitbucket.org/ws/repo/src/main/skills",
	} {
		rec = doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/skills/discover-directory", DiscoverSkillsRequest{
			SourceURL: raw,
			ProjectID: project.ID,
		})
		require.Equal(t, http.StatusBadRequest, rec.Code, raw+": "+rec.Body.String())
		assert.Contains(t, rec.Body.String(), "sourceUrl must be an https://github.com/... URL", raw)
	}
	assert.Empty(t, glFake.Requests())
	assert.Empty(t, adoFake.Requests())
	assert.Empty(t, bbFake.Requests())
}

// TestValidReimportSourceURLWithOptions_MultiProviderASCIIHost verifies that
// scheme-less multi-provider reimport overrides accept ASCII SCM hostnames
// when multiProvider is enabled and refuse non-ASCII Unicode case-folding
// lookalikes (e.g. U+0130 'İ' -> 'i', U+212A Kelvin 'K' -> 'k').
func TestValidReimportSourceURLWithOptions_MultiProviderASCIIHost(t *testing.T) {
	assert.True(t, validReimportSourceURLWithOptions("gitlab.com/grp/proj/-/tree/main/hc", true))
	assert.True(t, validReimportSourceURLWithOptions("GitLab.com/grp/proj/-/tree/main/hc", true))
	assert.False(t, validReimportSourceURLWithOptions("gitlab.com/grp/proj/-/tree/main/hc", false))

	for _, nonASCII := range []string{
		"g\u0130thub.com/org/repo",
		"g\u0130tlab.com/grp/proj",
		"bitbuc\u212aet.org/ws/repo",
	} {
		assert.False(t, validReimportSourceURLWithOptions(nonASCII, true),
			"non-ASCII host %q must be refused even with multiProvider=true", nonASCII)
	}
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
		"templates/demo/scion-agent.yaml":       []byte("default_harness_config: claude\n"),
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
			"templates/demo/scion-agent.yaml": []byte("default_harness_config: claude\n"),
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

// TestGitLabParentFolderImport_RefTypeChildURLsReimportAndDrift verifies that
// importing a GitLab parent folder holding multiple templates or
// harness-configs with ?ref_type=heads or ?ref_type=tags (on both hosted and
// workstation Hubs) stores canonical child SourceURLs with no query string,
// so child templates reimport cleanly (200, advancing SourceCommit), drift
// resolution evaluates them (non-nil target), and child harness-configs
// reimport cleanly.
func TestGitLabParentFolderImport_RefTypeChildURLsReimportAndDrift(t *testing.T) {
	const (
		sha1 = "1111111111111111111111111111111111111111"
		sha2 = "2222222222222222222222222222222222222222"
	)

	modes := []struct {
		name        string
		workstation bool
	}{
		{"hosted", false},
		{"workstation", true},
	}
	refs := []struct {
		name    string
		ref     string
		refType string
		isTag   bool
	}{
		{"heads", "main", "heads", false},
		{"tags", "v1.0.0", "tags", true},
	}

	for _, mode := range modes {
		for _, rf := range refs {
			t.Run(mode.name+"/"+rf.name, func(t *testing.T) {
				srv, s := p2bSetupServer(t, true, mode.workstation)
				p2bSetExperiments(t, srv, map[string]bool{
					experiments.SCMMultiProvider:     true,
					experiments.TemplateDriftWarning: true,
				})
				ctx := context.Background()

				project := &store.Project{
					ID:        tid("gl-parent-" + mode.name + "-" + rf.name),
					Name:      "GL Parent " + mode.name + " " + rf.name,
					Slug:      "gl-parent-" + mode.name + "-" + rf.name,
					GitRemote: "https://gitlab.com/grp/repo.git",
				}
				require.NoError(t, s.CreateProject(ctx, project))

				fake := gitlabfake.New()
				defer fake.Close()

				repo := gitlabfake.NewRepo("grp/repo")
				setRef := func(sha string) {
					if rf.isTag {
						repo.Tags[rf.ref] = sha
					} else {
						repo.Branches[rf.ref] = sha
					}
				}
				setRef(sha1)
				repo.AddCommit(sha1, map[string][]byte{
					"templates/alpha/scion-agent.yaml":     []byte("default_harness_config: claude\n"),
					"templates/beta/scion-agent.yaml":      []byte("default_harness_config: claude\n"),
					"harness-configs/hc-alpha/config.yaml": []byte("harness: claude\nimage: example.com/c:v1\n"),
					"harness-configs/hc-beta/config.yaml":  []byte("harness: gemini\nimage: example.com/g:v1\n"),
				})
				repo.AddCommit(sha2, map[string][]byte{
					"templates/alpha/scion-agent.yaml":     []byte("default_harness_config: gemini\n"),
					"templates/beta/scion-agent.yaml":      []byte("default_harness_config: claude\n"),
					"harness-configs/hc-alpha/config.yaml": []byte("harness: claude\nimage: example.com/c:v2\n"),
					"harness-configs/hc-beta/config.yaml":  []byte("harness: gemini\nimage: example.com/g:v1\n"),
				})
				fake.AddRepo(repo)
				srv.templateGitLabClient = p2bNewGitLabClient(fake, nil)

				// 1. Multi-template parent-folder import with ?ref_type=.
				tplParentURL := "https://gitlab.com/grp/repo/-/tree/" + rf.ref + "/templates?ref_type=" + rf.refType
				rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+project.ID+"/import-templates",
					ImportTemplatesRequest{SourceURL: tplParentURL})
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

				for _, slug := range []string{"alpha", "beta"} {
					tmpl, err := s.GetTemplateBySlug(ctx, slug, store.TemplateScopeProject, project.ID)
					require.NoError(t, err)
					wantURL := "https://gitlab.com/grp/repo/-/tree/" + rf.ref + "/templates/" + slug
					assert.Equal(t, wantURL, tmpl.SourceURL)
					assert.NotContains(t, tmpl.SourceURL, "?")
					assert.Equal(t, sha1, tmpl.SourceCommit)

					// Drift target must resolve (not nil / skipped).
					target := srv.resolveTemplateDriftTarget(project, tmpl)
					require.NotNil(t, target, "drift target must resolve for child %s", slug)
				}

				// Advance commit and reimport child "alpha".
				setRef(sha2)
				alpha, err := s.GetTemplateBySlug(ctx, "alpha", store.TemplateScopeProject, project.ID)
				require.NoError(t, err)
				rec = doRequest(t, srv, http.MethodPost, "/api/v1/templates/"+alpha.ID+"/reimport", map[string]any{})
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

				alpha, err = s.GetTemplate(ctx, alpha.ID)
				require.NoError(t, err)
				assert.Equal(t, sha2, alpha.SourceCommit)
				assert.NotContains(t, alpha.SourceURL, "?")

				// 2. Multi-harness-config parent-folder import with ?ref_type=.
				setRef(sha1)
				hcParentURL := "https://gitlab.com/grp/repo/-/tree/" + rf.ref + "/harness-configs?ref_type=" + rf.refType
				rec = doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+project.ID+"/import-harness-configs",
					ImportHarnessConfigsRequest{SourceURL: hcParentURL})
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

				for _, slug := range []string{"hc-alpha", "hc-beta"} {
					hc, err := s.GetHarnessConfigBySlug(ctx, slug, store.HarnessConfigScopeProject, project.ID)
					require.NoError(t, err)
					wantURL := "https://gitlab.com/grp/repo/-/tree/" + rf.ref + "/harness-configs/" + slug
					assert.Equal(t, wantURL, hc.SourceURL)
					assert.NotContains(t, hc.SourceURL, "?")
				}

				// Advance commit and reimport child harness-config "hc-alpha".
				setRef(sha2)
				hcAlpha, err := s.GetHarnessConfigBySlug(ctx, "hc-alpha", store.HarnessConfigScopeProject, project.ID)
				require.NoError(t, err)
				hash1 := hcAlpha.ContentHash
				rec = doRequest(t, srv, http.MethodPost, "/api/v1/harness-configs/"+hcAlpha.ID+"/reimport", map[string]any{})
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

				hcAlpha, err = s.GetHarnessConfig(ctx, hcAlpha.ID)
				require.NoError(t, err)
				assert.NotEqual(t, hash1, hcAlpha.ContentHash)
				assert.NotContains(t, hcAlpha.SourceURL, "?")
			})
		}
	}
}

// TestJoinChildSourceURL_ADOAndGitLabQueries verifies that joinChildSourceURL
// composes child folder URLs from parsed URLs across all SCM providers,
// updating ?path= for Azure DevOps (including legacy *.visualstudio.com and
// root repos without ?path=) and stripping ?ref_type=heads|tags for GitLab.
func TestJoinChildSourceURL_ADOAndGitLabQueries(t *testing.T) {
	t.Run("ADO parent folder with path and version", func(t *testing.T) {
		got := joinChildSourceURL("https://dev.azure.com/org/proj/_git/repo?path=/templates&version=GBmain", "alpha")
		src, err := adofetch.ParseWebURL(got)
		require.NoError(t, err, got)
		assert.Equal(t, "templates/alpha", src.Path)
		assert.Equal(t, "refs/heads/main", src.Ref)
		_, err = config.CheckHubImportSourceWithOptions(got, nil, config.ImportSourcePolicyOptions{MultiProviderSCM: true})
		require.NoError(t, err, got)
	})

	t.Run("ADO repo root without path query", func(t *testing.T) {
		got := joinChildSourceURL("https://dev.azure.com/org/proj/_git/repo?version=GBmain", "alpha")
		src, err := adofetch.ParseWebURL(got)
		require.NoError(t, err, got)
		assert.Equal(t, "alpha", src.Path)
		assert.Equal(t, "refs/heads/main", src.Ref)
	})

	t.Run("ADO legacy visualstudio.com parent folder", func(t *testing.T) {
		got := joinChildSourceURL("https://myorg.visualstudio.com/proj/_git/repo?path=/templates", "alpha")
		src, err := adofetch.ParseWebURL(got)
		require.NoError(t, err, got)
		assert.Equal(t, "templates/alpha", src.Path)
		_, err = config.CheckHubImportSourceWithOptions(got, nil, config.ImportSourcePolicyOptions{MultiProviderSCM: true})
		require.NoError(t, err, got)
	})

	t.Run("GitHub child URLs stay byte-identical to plain concatenation", func(t *testing.T) {
		cases := []struct {
			name   string
			parent string
			child  string
		}{
			{"space", "https://github.com/o/r/tree/main/skills", "my skill"},
			{"non-ASCII", "https://github.com/o/r/tree/main/skills", "café"},
			{"percent", "https://github.com/o/r/tree/main/skills", "a%b"},
			{"encoded slash in child", "https://github.com/o/r/tree/main/skills", "a%2Fb"},
			{"encoded slash in parent ref", "https://github.com/o/r/tree/feat%2Fx/skills", "a"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				want := strings.TrimRight(tc.parent, "/") + "/" + tc.child
				assert.Equal(t, want, joinChildSourceURL(tc.parent, tc.child))
			})
		}
	})

	t.Run("GitLab strips ref_type without re-encoding path", func(t *testing.T) {
		cases := []struct {
			name   string
			parent string
			child  string
			want   string
		}{
			{"plain", "https://gitlab.com/grp/repo/-/tree/main/templates?ref_type=heads", "alpha", "https://gitlab.com/grp/repo/-/tree/main/templates/alpha"},
			{"space", "https://gitlab.com/grp/repo/-/tree/main/templates?ref_type=heads", "my skill", "https://gitlab.com/grp/repo/-/tree/main/templates/my skill"},
			{"non-ASCII", "https://gitlab.com/grp/repo/-/tree/main/templates?ref_type=tags", "café", "https://gitlab.com/grp/repo/-/tree/main/templates/café"},
			{"percent", "https://gitlab.com/grp/repo/-/tree/main/templates?ref_type=heads", "a%b", "https://gitlab.com/grp/repo/-/tree/main/templates/a%b"},
			{"encoded slash in parent ref", "https://gitlab.com/grp/repo/-/tree/feat%2Fx/templates?ref_type=heads", "a%2Fb", "https://gitlab.com/grp/repo/-/tree/feat%2Fx/templates/a%2Fb"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got := joinChildSourceURL(tc.parent, tc.child)
				assert.Equal(t, tc.want, got)
				assert.NotContains(t, got, "?")
			})
		}
	})

	t.Run("ADO child names with special characters round-trip through ?path=", func(t *testing.T) {
		for _, child := range []string{"my skill", "café", "a%b", "a%2Fb"} {
			t.Run(child, func(t *testing.T) {
				got := joinChildSourceURL("https://dev.azure.com/org/proj/_git/repo?path=/templates&version=GBmain", child)
				src, err := adofetch.ParseWebURL(got)
				require.NoError(t, err, got)
				assert.Equal(t, "templates/"+child, src.Path)
				assert.Equal(t, "refs/heads/main", src.Ref)
			})
		}
	})

	t.Run("Bitbucket and rclone join path", func(t *testing.T) {
		assert.Equal(t, "https://bitbucket.org/ws/repo/src/main/templates/alpha",
			joinChildSourceURL("https://bitbucket.org/ws/repo/src/main/templates", "alpha"))
		assert.Equal(t, ":gcs:bucket/templates/alpha",
			joinChildSourceURL(":gcs:bucket/templates", "alpha"))
	})
}

// TestGitHubSkillsDiscoverDirectory_SpacedSkillNamePreserved verifies end-to-end
// that discovering a GitHub skill whose directory name contains a space yields
// the literal gh:// URI without percent-encoding the space.
func TestGitHubSkillsDiscoverDirectory_SpacedSkillNamePreserved(t *testing.T) {
	srv, s := p2bSetupServer(t, true, false)
	ctx := context.Background()

	createTestUserWithRole(t, s, tid("gh-space-admin"), "gh-space-admin@test.com", "admin", store.SystemRoleSuperAdmin)
	admin, err := s.GetUser(ctx, tid("gh-space-admin"))
	require.NoError(t, err)

	project := &store.Project{ID: tid("gh-space-proj"), Name: "GH Space", Slug: "gh-space"}
	require.NoError(t, s.CreateProject(ctx, project))

	const sha = "1234567890abcdef1234567890abcdef12345678"
	skillContent := []byte("---\nname: my-skill\ndescription: spaced skill\n---\n# My Skill\n")
	blobSHA := gitlabfake.GitBlobSHA(skillContent)

	srv.templateGitHubClient = githubfetch.New(githubfetch.Options{
		Endpoint: githubfetch.DefaultEndpoint(),
		Doer: p2bDoerFunc(func(_ context.Context, req scmfetch.Request) (*scmfetch.Response, error) {
			var body string
			switch {
			case strings.Contains(req.URL, "/git/matching-refs/heads/"):
				body = `[{"ref":"refs/heads/main","object":{"sha":"` + sha + `","type":"commit"}}]`
			case strings.Contains(req.URL, "/git/matching-refs/tags/"):
				body = `[]`
			case strings.Contains(req.URL, "/commits/"):
				body = `{"sha":"` + sha + `"}`
			case strings.Contains(req.URL, "/git/trees/"):
				body = `{"sha":"` + sha + `","tree":[` +
					`{"path":"my skill","mode":"040000","type":"tree","sha":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"},` +
					`{"path":"my skill/SKILL.md","mode":"100644","type":"blob","size":` + strconv.Itoa(len(skillContent)) + `,"sha":"` + blobSHA + `"}]}`
			default:
				body = string(skillContent)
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

	rec := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/skills/discover-directory", DiscoverSkillsRequest{
		SourceURL: "https://github.com/acme/repo/tree/main/skills",
		ProjectID: project.ID,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var resp DiscoverSkillsResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.Len(t, resp.Skills, 1)
	assert.Equal(t, "gh://acme/repo/my skill@main", resp.Skills[0].URI)
	assert.NotContains(t, resp.Skills[0].URI, "%20")
}

// TestADOAndBitbucketTemplateReimportAndDrift exercises Hub template reimport
// (same-commit no-op and new-commit refresh with private credentials) and
// template drift detection against adofake and bitbucketfake.
func TestADOAndBitbucketTemplateReimportAndDrift(t *testing.T) {
	const (
		sha1 = "1111111111111111111111111111111111111111"
		sha2 = "2222222222222222222222222222222222222222"
		sha3 = "3333333333333333333333333333333333333333"
	)

	t.Run("Azure DevOps reimport and drift", func(t *testing.T) {
		srv, s := p2bSetupServer(t, true, false)
		p2bSetExperiments(t, srv, map[string]bool{
			experiments.SCMMultiProvider:     true,
			experiments.TemplateDriftWarning: true,
		})
		ctx := context.Background()

		project := &store.Project{
			ID:        tid("ado-reimp-proj"),
			Name:      "ADO Reimp",
			Slug:      "ado-reimp",
			GitRemote: "https://dev.azure.com/acme/platform/_git/templates",
		}
		require.NoError(t, s.CreateProject(ctx, project))

		fake := adofake.New()
		defer fake.Close()

		repo := adofake.NewRepo("acme", "platform", "templates")
		repo.Private = true
		repo.AcceptedTokens = []string{"ado-reimp-pat"}
		repo.Branches["main"] = sha1
		repo.AddCommit(sha1, map[string][]byte{
			"templates/demo/scion-agent.yaml": []byte("default_harness_config: claude\n"),
		})
		repo.AddCommit(sha2, map[string][]byte{
			"templates/demo/scion-agent.yaml": []byte("default_harness_config: gemini\n"),
		})
		repo.AddCommit(sha3, map[string][]byte{
			"templates/demo/scion-agent.yaml": []byte("default_harness_config: codex\n"),
		})
		fake.AddRepo(repo)

		srv.templateADOClient = adofetch.New(adofetch.Options{
			Endpoint:   adofetch.DefaultEndpoint(),
			Doer:       fake.Doer(),
			Cooldown:   scmfetch.NewCooldown(nil),
			MaxRetries: 0,
		})
		p2bSetSecret(t, srv, secret.ScopeProject, project.ID, "ADO_ACME__PLATFORM__TEMPLATES", "ado-reimp-pat")

		const importURL = "https://dev.azure.com/acme/platform/_git/templates?path=/templates/demo&version=GBmain"
		rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+project.ID+"/import-templates",
			ImportTemplatesRequest{SourceURL: importURL})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		tmpl, err := s.GetTemplateBySlug(ctx, "demo", store.TemplateScopeProject, project.ID)
		require.NoError(t, err)
		assert.Equal(t, sha1, tmpl.SourceCommit)
		hash1 := tmpl.ContentHash
		require.NotEmpty(t, hash1)

		// Same-commit reimport is a no-op (only ref resolution, no tree/item fetch).
		fake.ResetRequests()
		rec = doRequest(t, srv, http.MethodPost, "/api/v1/templates/"+tmpl.ID+"/reimport", map[string]any{})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		for _, r := range fake.Requests() {
			assert.NotContains(t, r.Path, "/items", "same-commit ADO reimport must skip item downloads")
		}

		// New commit refreshes template and advances SourceCommit + ContentHash.
		repo.Branches["main"] = sha2
		fake.ResetRequests()
		rec = doRequest(t, srv, http.MethodPost, "/api/v1/templates/"+tmpl.ID+"/reimport", map[string]any{})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		tmpl, err = s.GetTemplate(ctx, tmpl.ID)
		require.NoError(t, err)
		assert.Equal(t, sha2, tmpl.SourceCommit)
		assert.NotEqual(t, hash1, tmpl.ContentHash)

		// Drift check detects change when branch advances to sha3.
		repo.Branches["main"] = sha3
		target := srv.resolveTemplateDriftTarget(project, tmpl)
		require.NotNil(t, target, "ADO drift target must resolve")
		warning := srv.checkTemplateDrift(ctx, project, tmpl, target, "agent-ado-1")
		assert.Contains(t, warning, "may be out of date")
	})

	t.Run("Bitbucket reimport and drift", func(t *testing.T) {
		srv, s := p2bSetupServer(t, true, false)
		p2bSetExperiments(t, srv, map[string]bool{
			experiments.SCMMultiProvider:     true,
			experiments.TemplateDriftWarning: true,
		})
		ctx := context.Background()

		project := &store.Project{
			ID:        tid("bb-reimp-proj"),
			Name:      "BB Reimp",
			Slug:      "bb-reimp",
			GitRemote: "https://bitbucket.org/myws/myrepo.git",
		}
		require.NoError(t, s.CreateProject(ctx, project))

		fake := bitbucketfake.New()
		defer fake.Close()

		repo := bitbucketfake.NewRepo("myws", "myrepo")
		repo.Private = true
		repo.AcceptedTokens = []string{"bb-reimp-tok"}
		repo.DefaultBranch = "main"
		repo.Branches["main"] = sha1
		repo.AddCommit(sha1, map[string][]byte{
			"templates/demo/scion-agent.yaml": []byte("default_harness_config: claude\n"),
		})
		repo.AddCommit(sha2, map[string][]byte{
			"templates/demo/scion-agent.yaml": []byte("default_harness_config: gemini\n"),
		})
		repo.AddCommit(sha3, map[string][]byte{
			"templates/demo/scion-agent.yaml": []byte("default_harness_config: codex\n"),
		})
		fake.AddRepo(repo)

		srv.templateBitbucketClient = bitbucketfetch.New(bitbucketfetch.Options{
			Endpoint:   bitbucketfetch.DefaultEndpoint(),
			Doer:       fake.Doer(),
			Cooldown:   scmfetch.NewCooldown(nil),
			MaxRetries: 0,
		})
		p2bSetSecret(t, srv, secret.ScopeProject, project.ID, "BB_MYWS__MYREPO", "bb-reimp-tok")

		const importURL = "https://bitbucket.org/myws/myrepo/src/main/templates/demo"
		rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+project.ID+"/import-templates",
			ImportTemplatesRequest{SourceURL: importURL})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		tmpl, err := s.GetTemplateBySlug(ctx, "demo", store.TemplateScopeProject, project.ID)
		require.NoError(t, err)
		assert.Equal(t, sha1, tmpl.SourceCommit)
		hash1 := tmpl.ContentHash
		require.NotEmpty(t, hash1)

		// Same-commit reimport is a no-op (no /src/<sha>/ file or archive downloads).
		fake.ResetRequests()
		rec = doRequest(t, srv, http.MethodPost, "/api/v1/templates/"+tmpl.ID+"/reimport", map[string]any{})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		for _, r := range fake.Requests() {
			assert.NotContains(t, r.Path, "/get/", "same-commit Bitbucket reimport must skip archive downloads")
			assert.NotContains(t, r.Path, "/src/"+sha1+"/", "same-commit Bitbucket reimport must skip file downloads")
		}

		// New commit refreshes template and advances SourceCommit + ContentHash.
		repo.Branches["main"] = sha2
		fake.ResetRequests()
		rec = doRequest(t, srv, http.MethodPost, "/api/v1/templates/"+tmpl.ID+"/reimport", map[string]any{})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		tmpl, err = s.GetTemplate(ctx, tmpl.ID)
		require.NoError(t, err)
		assert.Equal(t, sha2, tmpl.SourceCommit)
		assert.NotEqual(t, hash1, tmpl.ContentHash)

		// Bitbucket Cloud /src listings expose neither TreeSHA nor per-file
		// BlobSHA, so drift is explicitly skipped (nil target, zero wire calls).
		repo.Branches["main"] = sha3
		fake.ResetRequests()
		target := srv.resolveTemplateDriftTarget(project, tmpl)
		assert.Nil(t, target, "Bitbucket drift must be skipped explicitly")
		assert.Empty(t, fake.Requests())
	})
}

// Keep githubfetch import referenced for compile-time verification of the
// *githubfetch.Fetcher fast path.
var _ scmfetch.Fetcher = (*githubfetch.Fetcher)(nil)
