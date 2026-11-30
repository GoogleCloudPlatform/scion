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
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/artifacts/remotefetch"
	"github.com/GoogleCloudPlatform/scion/pkg/bitbucketfetch"
	"github.com/GoogleCloudPlatform/scion/pkg/bitbucketfetch/bitbucketfake"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/scm"
	"github.com/GoogleCloudPlatform/scion/pkg/scmfetch"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setBitbucketMultiProviderExperiment(t *testing.T, srv *Server, on bool) {
	t.Helper()
	var active []experiments.Experiment
	for _, e := range experiments.Default().All() {
		if e.Name == experiments.SCMMultiProvider {
			e.Default = on
		}
		active = append(active, e)
	}
	reg, err := experiments.NewRegistry(active, experiments.Default().Retired())
	require.NoError(t, err)
	srv.mu.Lock()
	srv.experiments = reg
	srv.mu.Unlock()
	require.Equal(t, on, srv.experimentEnabled(experiments.SCMMultiProvider))
}

func newFakeBitbucketClient(fake *bitbucketfake.Server, extraAllowedHosts ...string) *bitbucketfetch.Client {
	ep := bitbucketfetch.DefaultEndpoint()
	ep.ExtraAllowedHosts = extraAllowedHosts
	return bitbucketfetch.New(bitbucketfetch.Options{
		Endpoint:   ep,
		Doer:       fake.Doer(extraAllowedHosts...),
		Cooldown:   scmfetch.NewCooldown(nil),
		MaxRetries: 0,
	})
}

func setupBitbucketImportTestServer(t *testing.T, multiProvider bool) (*Server, store.Store) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	srv, s := testServer(t)
	srv.SetStorage(newMockStorage("test-bucket"))
	srv.SetSecretBackend(secret.NewLocalBackend(s, srv.HubID(), "test-secret"))
	setBitbucketMultiProviderExperiment(t, srv, multiProvider)
	return srv, s
}

func setBitbucketSecret(t *testing.T, srv *Server, scope, scopeID, name, value string) {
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

func deleteBitbucketSecret(t *testing.T, srv *Server, scope, scopeID, name string) {
	t.Helper()
	_ = srv.GetSecretBackend().Delete(context.Background(), name, scope, scopeID)
}

// TestSCMCredential_BitbucketPrecedenceScopesAndIsolation verifies scmCredential
// precedence (BB_WS__REPO > BB_WS > BITBUCKET_TOKEN > anon) across project,
// global, and user scopes, cross-provider secret isolation, Q5 provider-prefixed
// cache scopes, and importCredential experiment gating (including no-token for
// Bitbucket archive URLs).
func TestSCMCredential_BitbucketPrecedenceScopesAndIsolation(t *testing.T) {
	srv, s, project, _ := setupWorkspaceProject(t, "scm-cred-bb")
	ctx := context.Background()

	bbRepo := scm.Repo{
		Provider: scm.Bitbucket,
		Host:     "bitbucket.org",
		Path:     scm.RepoPath{"myws", "myrepo"},
	}
	ghRepo := scm.Repo{
		Provider: scm.GitHub,
		Host:     "github.com",
		Path:     scm.RepoPath{"myws", "myrepo"},
	}
	glRepo := scm.Repo{
		Provider: scm.GitLab,
		Host:     "gitlab.com",
		Path:     scm.RepoPath{"myws", "myrepo"},
	}

	const (
		tokRepo    = "bb-fake-repo-secret"
		tokWS      = "bb-fake-ws-secret"
		tokDefault = "bb-fake-default-secret"
		tokGH      = "ghp-fake-github-secret"
		tokGL      = "glpat-fake-gitlab-secret"
	)

	t.Run("project scope deepest-first precedence and cross-provider isolation", func(t *testing.T) {
		useReimportCredBackend(srv, secret.ScopeProject, project.ID, map[string]string{
			"GITHUB_TOKEN":    tokGH,
			"GH_MYWS__MYREPO": tokGH,
			"GITLAB_TOKEN":    tokGL,
			"GL_MYWS__MYREPO": tokGL,
			"BITBUCKET_TOKEN": tokDefault,
			"BB_MYWS":         tokWS,
			"BB_MYWS__MYREPO": tokRepo,
		})

		cred := srv.scmCredential(ctx, scmCredRequest{Repo: bbRepo, Scope: store.TemplateScopeProject, ScopeID: project.ID})
		assert.Equal(t, tokRepo, cred.Token)
		assert.Equal(t, scmfetch.CredSecret, cred.Kind)
		assert.True(t, strings.HasPrefix(cred.Scope, "bitbucket:secret:"), "scope = %q", cred.Scope)

		useReimportCredBackend(srv, secret.ScopeProject, project.ID, map[string]string{
			"BITBUCKET_TOKEN": tokDefault,
			"BB_MYWS":         tokWS,
		})
		cred = srv.scmCredential(ctx, scmCredRequest{Repo: bbRepo, Scope: store.TemplateScopeProject, ScopeID: project.ID})
		assert.Equal(t, tokWS, cred.Token)

		useReimportCredBackend(srv, secret.ScopeProject, project.ID, map[string]string{
			"BITBUCKET_TOKEN": tokDefault,
		})
		cred = srv.scmCredential(ctx, scmCredRequest{Repo: bbRepo, Scope: store.TemplateScopeProject, ScopeID: project.ID})
		assert.Equal(t, tokDefault, cred.Token)

		// Only GitHub/GitLab secrets present: Bitbucket gets anon.
		useReimportCredBackend(srv, secret.ScopeProject, project.ID, map[string]string{
			"GITHUB_TOKEN":    tokGH,
			"GH_MYWS__MYREPO": tokGH,
			"GITLAB_TOKEN":    tokGL,
			"GL_MYWS__MYREPO": tokGL,
		})
		cred = srv.scmCredential(ctx, scmCredRequest{Repo: bbRepo, Scope: store.TemplateScopeProject, ScopeID: project.ID})
		assert.True(t, cred.IsAnonymous())

		// Only Bitbucket secrets present: GitHub and GitLab get anon.
		useReimportCredBackend(srv, secret.ScopeProject, project.ID, map[string]string{
			"BITBUCKET_TOKEN": tokDefault,
			"BB_MYWS__MYREPO": tokRepo,
		})
		assert.True(t, srv.scmCredential(ctx, scmCredRequest{Repo: ghRepo, Scope: store.TemplateScopeProject, ScopeID: project.ID}).IsAnonymous())
		assert.True(t, srv.scmCredential(ctx, scmCredRequest{Repo: glRepo, Scope: store.TemplateScopeProject, ScopeID: project.ID}).IsAnonymous())
	})

	t.Run("equal token across providers gets distinct cache scopes", func(t *testing.T) {
		const sharedVal = "same-token-value-for-scope-test"
		useReimportCredBackend(srv, secret.ScopeProject, project.ID, map[string]string{
			"GITHUB_TOKEN":    sharedVal,
			"GITLAB_TOKEN":    sharedVal,
			"BITBUCKET_TOKEN": sharedVal,
		})
		bbCred := srv.scmCredential(ctx, scmCredRequest{Repo: bbRepo, Scope: store.TemplateScopeProject, ScopeID: project.ID})
		ghCred := srv.scmCredential(ctx, scmCredRequest{Repo: ghRepo, Scope: store.TemplateScopeProject, ScopeID: project.ID})
		glCred := srv.scmCredential(ctx, scmCredRequest{Repo: glRepo, Scope: store.TemplateScopeProject, ScopeID: project.ID})
		assert.True(t, strings.HasPrefix(bbCred.Scope, "bitbucket:secret:"))
		assert.NotEqual(t, bbCred.Scope, ghCred.Scope)
		assert.NotEqual(t, bbCred.Scope, glCred.Scope)
	})

	t.Run("global scope precedence", func(t *testing.T) {
		useReimportCredBackend(srv, secret.ScopeHub, srv.HubID(), map[string]string{
			"BITBUCKET_TOKEN": tokDefault,
			"BB_MYWS":         tokWS,
		})
		cred := srv.scmCredential(ctx, scmCredRequest{Repo: bbRepo, Scope: store.TemplateScopeGlobal})
		assert.Equal(t, tokWS, cred.Token)
	})

	t.Run("user scope requires matching requester", func(t *testing.T) {
		alice := &store.User{ID: tid("bb-alice"), Email: "bb-alice@example.com", DisplayName: "Alice", Role: store.UserRoleMember, Status: "active"}
		bob := &store.User{ID: tid("bb-bob"), Email: "bb-bob@example.com", DisplayName: "Bob", Role: store.UserRoleMember, Status: "active"}
		require.NoError(t, s.CreateUser(ctx, alice))
		require.NoError(t, s.CreateUser(ctx, bob))

		useReimportCredBackend(srv, secret.ScopeUser, alice.ID, map[string]string{
			"BB_MYWS__MYREPO": tokRepo,
		})

		aliceCtx := contextWithIdentity(ctx, NewAuthenticatedUser(alice.ID, alice.Email, alice.DisplayName, alice.Role, "test"))
		cred := srv.scmCredential(aliceCtx, scmCredRequest{Repo: bbRepo, Scope: store.TemplateScopeUser, ScopeID: alice.ID})
		assert.Equal(t, tokRepo, cred.Token)

		bobCtx := contextWithIdentity(ctx, NewAuthenticatedUser(bob.ID, bob.Email, bob.DisplayName, bob.Role, "test"))
		cred = srv.scmCredential(bobCtx, scmCredRequest{Repo: bbRepo, Scope: store.TemplateScopeUser, ScopeID: alice.ID})
		assert.True(t, cred.IsAnonymous())

		cred = srv.scmCredential(ctx, scmCredRequest{Repo: bbRepo, Scope: store.TemplateScopeUser, ScopeID: alice.ID})
		assert.True(t, cred.IsAnonymous())
	})

	t.Run("importCredential gates Bitbucket URLs on scm.multi_provider and excludes archive URLs", func(t *testing.T) {
		useReimportCredBackend(srv, secret.ScopeProject, project.ID, map[string]string{
			"BB_MYWS__MYREPO": tokRepo,
		})
		const bbURL = "https://bitbucket.org/myws/myrepo/src/main/tmpl"
		const bbArchive = "https://bitbucket.org/myws/myrepo/get/1111111111111111111111111111111111111111.tar.gz"

		setBitbucketMultiProviderExperiment(t, srv, false)
		assert.Empty(t, srv.importCredential(ctx, store.TemplateScopeProject, project.ID, bbURL))

		setBitbucketMultiProviderExperiment(t, srv, true)
		assert.Equal(t, tokRepo, srv.importCredential(ctx, store.TemplateScopeProject, project.ID, bbURL))
		assert.Empty(t, srv.importCredential(ctx, store.TemplateScopeProject, project.ID, bbArchive))
	})

	t.Run("scmMintFailureHint for Bitbucket", func(t *testing.T) {
		assert.Equal(t, "Bitbucket token could not be minted", scmMintFailureHint(scm.Bitbucket))
	})
}

// TestBitbucketImport_PrivateRepoScopesAndPrecedence exercises end-to-end Hub
// template imports against bitbucketfake for project secrets (BB_MYWS__MYREPO,
// BB_MYWS, BITBUCKET_TOKEN), global secrets, user secrets (own user only),
// anonymous public repos, slashed branches, tags, and 40-hex SHAs.
func TestBitbucketImport_PrivateRepoScopesAndPrecedence(t *testing.T) {
	srv, s := setupBitbucketImportTestServer(t, true)
	ctx := context.Background()

	project := &store.Project{ID: tid("bb-proj"), Name: "BB Project", Slug: "bb-proj"}
	require.NoError(t, s.CreateProject(ctx, project))

	const (
		shaMain    = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		shaSlashed = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		shaTag     = "cccccccccccccccccccccccccccccccccccccccc"
		tokRepo    = "bb-tok-repo"
		tokWS      = "bb-tok-ws"
		tokDefault = "bb-tok-default"
		tokGlobal  = "bb-tok-global"
		tokUser    = "bb-tok-user"
	)

	fake := bitbucketfake.New()
	defer fake.Close()

	privRepo := bitbucketfake.NewRepo("myws", "myrepo")
	privRepo.Private = true
	privRepo.AcceptedTokens = []string{tokRepo, tokWS, tokDefault, tokGlobal, tokUser}
	privRepo.DefaultBranch = "main"
	privRepo.AddCommit(shaMain, map[string][]byte{
		"templates/dev/scion-agent.yaml": []byte("harness: claude\n"),
	})
	privRepo.AddCommit(shaSlashed, map[string][]byte{
		"templates/dev/scion-agent.yaml": []byte("harness: gemini\n"),
	})
	privRepo.AddCommit(shaTag, map[string][]byte{
		"templates/dev/scion-agent.yaml": []byte("harness: codex\n"),
	})
	privRepo.Branches["main"] = shaMain
	privRepo.Branches["release/v2"] = shaSlashed
	privRepo.Tags["v1.0.0"] = shaTag
	fake.AddRepo(privRepo)

	pubRepo := bitbucketfake.NewRepo("pubws", "pubrepo")
	pubRepo.Private = false
	pubRepo.DefaultBranch = "main"
	pubRepo.AddCommit(shaMain, map[string][]byte{
		"templates/pub/scion-agent.yaml": []byte("harness: claude\n"),
	})
	pubRepo.Branches["main"] = shaMain
	fake.AddRepo(pubRepo)

	srv.templateBitbucketClient = newFakeBitbucketClient(fake)

	assertProjectImported := func(t *testing.T, url, slug, wantToken, wantSHA string) {
		t.Helper()
		fake.ResetRequests()

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+project.ID+"/import-templates",
			ImportTemplatesRequest{SourceURL: url})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		tmpl, err := s.GetTemplateBySlug(ctx, slug, store.TemplateScopeProject, project.ID)
		require.NoError(t, err)
		assert.Equal(t, wantSHA, tmpl.SourceCommit)

		reqs := fake.Requests()
		require.NotEmpty(t, reqs)
		wantAuth := ""
		if wantToken != "" {
			wantAuth = "Bearer " + wantToken
		}
		for _, rq := range reqs {
			assert.Equal(t, wantAuth, rq.Authorization, "host=%s path=%s", rq.Host, rq.Path)
		}
	}

	t.Run("project BB_MYWS__MYREPO wins over BB_MYWS and BITBUCKET_TOKEN", func(t *testing.T) {
		setBitbucketSecret(t, srv, secret.ScopeProject, project.ID, "BITBUCKET_TOKEN", tokDefault)
		setBitbucketSecret(t, srv, secret.ScopeProject, project.ID, "BB_MYWS", tokWS)
		setBitbucketSecret(t, srv, secret.ScopeProject, project.ID, "BB_MYWS__MYREPO", tokRepo)
		assertProjectImported(t, "https://bitbucket.org/myws/myrepo/src/main/templates/dev", "dev", tokRepo, shaMain)
	})

	t.Run("project BB_MYWS used when repo key absent", func(t *testing.T) {
		deleteBitbucketSecret(t, srv, secret.ScopeProject, project.ID, "BB_MYWS__MYREPO")
		assertProjectImported(t, "https://bitbucket.org/myws/myrepo/src/release/v2/templates/dev", "dev", tokWS, shaSlashed)
	})

	t.Run("project BITBUCKET_TOKEN used as fallback on tag", func(t *testing.T) {
		deleteBitbucketSecret(t, srv, secret.ScopeProject, project.ID, "BB_MYWS")
		assertProjectImported(t, "https://bitbucket.org/myws/myrepo/src/v1.0.0/templates/dev", "dev", tokDefault, shaTag)
	})

	t.Run("40-hex SHA import", func(t *testing.T) {
		assertProjectImported(t, "https://bitbucket.org/myws/myrepo/src/"+shaSlashed+"/templates/dev", "dev", tokDefault, shaSlashed)
	})

	t.Run("global scope uses hub secret", func(t *testing.T) {
		fake.ResetRequests()
		setBitbucketSecret(t, srv, secret.ScopeHub, srv.HubID(), "BB_MYWS__MYREPO", tokGlobal)

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/resources/import", ImportResourcesRequest{
			Kind:      "template",
			Scope:     store.TemplateScopeGlobal,
			SourceURL: "https://bitbucket.org/myws/myrepo/src/main/templates/dev",
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		reqs := fake.Requests()
		require.NotEmpty(t, reqs)
		for _, rq := range reqs {
			assert.Equal(t, "Bearer "+tokGlobal, rq.Authorization)
		}
	})

	t.Run("user scope uses own user secret only", func(t *testing.T) {
		alice := &store.User{ID: tid("bb-imp-alice"), Email: "bb-imp-alice@example.com", DisplayName: "Alice", Role: store.UserRoleMember, Status: "active"}
		bob := &store.User{ID: tid("bb-imp-bob"), Email: "bb-imp-bob@example.com", DisplayName: "Bob", Role: store.UserRoleMember, Status: "active"}
		require.NoError(t, s.CreateUser(ctx, alice))
		require.NoError(t, s.CreateUser(ctx, bob))
		setBitbucketSecret(t, srv, secret.ScopeUser, alice.ID, "BITBUCKET_TOKEN", tokUser)

		fake.ResetRequests()
		aliceCtx := contextWithIdentity(ctx, NewAuthenticatedUser(alice.ID, alice.Email, alice.DisplayName, alice.Role, "test"))
		names, err := srv.importFromRemote(aliceCtx, alice.ID, "https://bitbucket.org/myws/myrepo/src/main/templates/dev", store.TemplateScopeUser, srv.templateImportKind(), nil, nil)
		require.NoError(t, err)
		assert.Equal(t, []string{"dev"}, names)
		reqs := fake.Requests()
		require.NotEmpty(t, reqs)
		for _, rq := range reqs {
			assert.Equal(t, "Bearer "+tokUser, rq.Authorization)
		}

		// Bob importing against Alice's scopeID must never use Alice's secret.
		fake.ResetRequests()
		bobCtx := contextWithIdentity(ctx, NewAuthenticatedUser(bob.ID, bob.Email, bob.DisplayName, bob.Role, "test"))
		_, err = srv.importFromRemote(bobCtx, alice.ID, "https://bitbucket.org/myws/myrepo/src/main/templates/dev", store.TemplateScopeUser, srv.templateImportKind(), nil, nil)
		require.Error(t, err)
		for _, rq := range fake.Requests() {
			assert.Empty(t, rq.Authorization)
		}
	})

	t.Run("anonymous public repo import sends no Authorization", func(t *testing.T) {
		deleteBitbucketSecret(t, srv, secret.ScopeProject, project.ID, "BITBUCKET_TOKEN")
		assertProjectImported(t, "https://bitbucket.org/pubws/pubrepo/src/main/templates/pub", "pub", "", shaMain)
	})
}

// TestBitbucketImport_CrossProviderWireIsolation verifies that GitHub/GitLab
// secrets are never sent to Bitbucket hosts on the wire.
func TestBitbucketImport_CrossProviderWireIsolation(t *testing.T) {
	srv, s := setupBitbucketImportTestServer(t, true)
	ctx := context.Background()

	project := &store.Project{ID: tid("bb-iso-proj"), Name: "BB Iso", Slug: "bb-iso"}
	require.NoError(t, s.CreateProject(ctx, project))

	const (
		sha   = "dddddddddddddddddddddddddddddddddddddddd"
		tokGH = "ghp-must-never-reach-bitbucket"
		tokGL = "glpat-must-never-reach-bitbucket"
	)

	fake := bitbucketfake.New()
	defer fake.Close()
	repo := bitbucketfake.NewRepo("myws", "priv")
	repo.Private = true
	repo.AddCommit(sha, map[string][]byte{"tmpl/scion-agent.yaml": []byte("harness: claude\n")})
	repo.Branches["main"] = sha
	fake.AddRepo(repo)
	srv.templateBitbucketClient = newFakeBitbucketClient(fake)

	setBitbucketSecret(t, srv, secret.ScopeProject, project.ID, "GITHUB_TOKEN", tokGH)
	setBitbucketSecret(t, srv, secret.ScopeProject, project.ID, "GH_MYWS__PRIV", tokGH)
	setBitbucketSecret(t, srv, secret.ScopeProject, project.ID, "GITLAB_TOKEN", tokGL)
	setBitbucketSecret(t, srv, secret.ScopeProject, project.ID, "GL_MYWS__PRIV", tokGL)

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+project.ID+"/import-templates",
		ImportTemplatesRequest{SourceURL: "https://bitbucket.org/myws/priv/src/main/tmpl"})
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())

	for _, rq := range fake.Requests() {
		assert.Empty(t, rq.Authorization, "non-Bitbucket secrets must never be sent to %s", rq.Host)
		assert.NotContains(t, rq.Authorization, tokGH)
		assert.NotContains(t, rq.Authorization, tokGL)
	}
}

// TestBitbucketImport_RedirectNeverCarriesAuth verifies that redirects strip
// Authorization and non-allowlisted redirects fail cleanly without leaking
// tokens or redirect hosts.
func TestBitbucketImport_RedirectNeverCarriesAuth(t *testing.T) {
	srv, s := setupBitbucketImportTestServer(t, true)
	ctx := context.Background()

	project := &store.Project{ID: tid("bb-redir-proj"), Name: "BB Redir", Slug: "bb-redir"}
	require.NoError(t, s.CreateProject(ctx, project))

	const (
		sha = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
		tok = "bb-tok-never-forwarded-on-redirect"
	)
	setBitbucketSecret(t, srv, secret.ScopeProject, project.ID, "BITBUCKET_TOKEN", tok)

	fake := bitbucketfake.New()
	defer fake.Close()
	repo := bitbucketfake.NewRepo("myws", "redir")
	repo.Private = true
	repo.AcceptedTokens = []string{tok}
	repo.AddCommit(sha, map[string][]byte{"tmpl/scion-agent.yaml": []byte("harness: claude\n")})
	repo.Branches["main"] = sha
	fake.AddRepo(repo)

	var archiveBuf bytes.Buffer
	gzw := gzip.NewWriter(&archiveBuf)
	tw := tar.NewWriter(gzw)
	require.NoError(t, tw.WriteHeader(&tar.Header{
		Name:       "pax_global_header",
		Typeflag:   tar.TypeXGlobalHeader,
		PAXRecords: map[string]string{"comment": sha},
	}))
	tmplBody := []byte("harness: claude\n")
	require.NoError(t, tw.WriteHeader(&tar.Header{
		Name:     "myws-redir-" + sha[:12] + "/tmpl/scion-agent.yaml",
		Typeflag: tar.TypeReg,
		Mode:     0o644,
		Size:     int64(len(tmplBody)),
	}))
	_, err := tw.Write(tmplBody)
	require.NoError(t, err)
	require.NoError(t, tw.Close())
	require.NoError(t, gzw.Close())
	archiveBytes := archiveBuf.Bytes()

	fake.AddHost("cdn.bitbucket.example", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-tar-gz")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(archiveBytes)
	}))
	fake.SetOverride(func(host string, w http.ResponseWriter, r *http.Request) bool {
		if host == "bitbucket.org" && strings.Contains(r.URL.Path, "/get/") {
			http.Redirect(w, r, "https://cdn.bitbucket.example/archive.tar.gz", http.StatusFound)
			return true
		}
		return false
	})

	t.Run("allowlisted redirect strips Authorization", func(t *testing.T) {
		fake.ResetRequests()
		c := newFakeBitbucketClient(fake, "cdn.bitbucket.example")
		srv.templateBitbucketClient = bitbucketfetch.New(bitbucketfetch.Options{
			Endpoint:    c.Endpoint(),
			Doer:        c.Doer(),
			Cooldown:    scmfetch.NewCooldown(nil),
			RawMaxFiles: -1,
		})
		rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+project.ID+"/import-templates",
			ImportTemplatesRequest{SourceURL: "https://bitbucket.org/myws/redir/src/main/tmpl"})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		var sawCDN bool
		for _, rq := range fake.Requests() {
			if rq.Host == "cdn.bitbucket.example" {
				sawCDN = true
				assert.Empty(t, rq.Authorization, "redirect must never carry Authorization")
			}
		}
		assert.True(t, sawCDN)
	})

	t.Run("non-allowlisted redirect fails cleanly without leaking token or host", func(t *testing.T) {
		c := newFakeBitbucketClient(fake)
		srv.templateBitbucketClient = bitbucketfetch.New(bitbucketfetch.Options{
			Endpoint:    c.Endpoint(),
			Doer:        c.Doer(),
			Cooldown:    scmfetch.NewCooldown(nil),
			RawMaxFiles: -1,
		})
		rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+project.ID+"/import-templates",
			ImportTemplatesRequest{SourceURL: "https://bitbucket.org/myws/redir/src/main/tmpl"})
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		assert.NotContains(t, rec.Body.String(), tok)
		assert.NotContains(t, rec.Body.String(), "cdn.bitbucket.example")
	})
}

// TestBitbucketImport_ArchiveURLKeepsGenericPathNoToken verifies that pasted
// Bitbucket archive URLs (/get/<sha>.tar.gz) route through the generic archive
// downloader with NO token and never invoke bitbucketfetch.
func TestBitbucketImport_ArchiveURLKeepsGenericPathNoToken(t *testing.T) {
	srv, s := setupBitbucketImportTestServer(t, true)
	ctx := context.Background()

	project := &store.Project{ID: tid("bb-arch-proj"), Name: "BB Archive", Slug: "bb-arch"}
	require.NoError(t, s.CreateProject(ctx, project))

	setBitbucketSecret(t, srv, secret.ScopeProject, project.ID, "BITBUCKET_TOKEN", "bb-must-not-be-sent-to-generic-archive")

	fake := bitbucketfake.New()
	defer fake.Close()
	srv.templateBitbucketClient = newFakeBitbucketClient(fake)

	var buf bytes.Buffer
	gzw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gzw)
	body := []byte("harness: claude\n")
	require.NoError(t, tw.WriteHeader(&tar.Header{
		Name:     "myws-myrepo-111111111111/scion-agent.yaml",
		Typeflag: tar.TypeReg,
		Mode:     0o644,
		Size:     int64(len(body)),
	}))
	_, err := tw.Write(body)
	require.NoError(t, err)
	require.NoError(t, tw.Close())
	require.NoError(t, gzw.Close())
	archiveBytes := buf.Bytes()

	var (
		downloadCalled bool
		gotURL         string
		gotAuth        string
	)
	origOverride := importDownloadOverride
	importDownloadOverride = func(ctx context.Context, rawURL, auth string) ([]byte, error) {
		downloadCalled = true
		gotURL = rawURL
		gotAuth = auth
		return archiveBytes, nil
	}
	t.Cleanup(func() { importDownloadOverride = origOverride })

	const archiveURL = "https://bitbucket.org/myws/myrepo/get/1111111111111111111111111111111111111111.tar.gz"
	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+project.ID+"/import-templates",
		ImportTemplatesRequest{SourceURL: archiveURL})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	assert.True(t, downloadCalled, "pasted Bitbucket archive URL must use generic archive path")
	assert.Equal(t, archiveURL, gotURL)
	assert.Empty(t, gotAuth, "generic archive path must not send Bitbucket token")
	assert.Empty(t, fake.Requests(), "bitbucketfetch must not be called for pasted archive URLs")
}

// TestBitbucketImport_ErrorKindsAndExperimentOff verifies HTTP status mapping
// for Bitbucket errors (401, 403, 404, 429 + Retry-After, HTML -> auth_rejected,
// bad top-dir -> upstream) and confirms experiment-off leaves Bitbucket refused.
func TestBitbucketImport_ErrorKindsAndExperimentOff(t *testing.T) {
	srv, s := setupBitbucketImportTestServer(t, true)
	ctx := context.Background()

	project := &store.Project{ID: tid("bb-err-proj"), Name: "BB Errors", Slug: "bb-err"}
	require.NoError(t, s.CreateProject(ctx, project))

	const sha = "ffffffffffffffffffffffffffffffffffffffff"

	cases := []struct {
		name           string
		status         int
		headers        map[string]string
		body           string
		wantHTTP       int
		wantCode       string
		wantMsgContain string
		wantRetryAfter string
	}{
		{
			name:           "401 auth rejected",
			status:         http.StatusUnauthorized,
			body:           `{"error":{"message":"unauthorized"}}`,
			wantHTTP:       http.StatusBadRequest,
			wantCode:       "import_failed",
			wantMsgContain: "Bitbucket rejected the configured repository credential",
		},
		{
			name:           "403 forbidden",
			status:         http.StatusForbidden,
			body:           `{"error":{"message":"forbidden"}}`,
			wantHTTP:       http.StatusBadRequest,
			wantCode:       "import_failed",
			wantMsgContain: "Bitbucket denied access",
		},
		{
			name:           "404 not found",
			status:         http.StatusNotFound,
			body:           `{"error":{"message":"not found"}}`,
			wantHTTP:       http.StatusBadRequest,
			wantCode:       "import_failed",
			wantMsgContain: "Bitbucket repository, ref, or folder was not found",
		},
		{
			name:           "429 rate limited",
			status:         http.StatusTooManyRequests,
			headers:        map[string]string{"Retry-After": "30"},
			body:           `{"error":{"message":"rate limit"}}`,
			wantHTTP:       http.StatusTooManyRequests,
			wantCode:       "rate_limited",
			wantMsgContain: "Bitbucket rate limit exceeded",
			wantRetryAfter: "30",
		},
		{
			name:           "200 HTML sign-in page maps to auth_rejected",
			status:         http.StatusOK,
			headers:        map[string]string{"Content-Type": "text/html; charset=utf-8"},
			body:           "<!DOCTYPE html><html><body>Sign in</body></html>",
			wantHTTP:       http.StatusBadRequest,
			wantCode:       "import_failed",
			wantMsgContain: "Bitbucket rejected the configured repository credential",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := bitbucketfake.New()
			defer fake.Close()
			fake.SetOverride(func(host string, w http.ResponseWriter, r *http.Request) bool {
				for k, v := range tc.headers {
					w.Header().Set(k, v)
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
				return true
			})
			srv.templateBitbucketClient = newFakeBitbucketClient(fake)

			rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+project.ID+"/import-templates",
				ImportTemplatesRequest{SourceURL: "https://bitbucket.org/myws/myrepo/src/main/tmpl"})
			require.Equal(t, tc.wantHTTP, rec.Code, rec.Body.String())

			var resp struct {
				Error struct {
					Code    string `json:"code"`
					Message string `json:"message"`
				} `json:"error"`
			}
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp), rec.Body.String())
			assert.Equal(t, tc.wantCode, resp.Error.Code)
			assert.Contains(t, resp.Error.Message, tc.wantMsgContain)
			if tc.wantRetryAfter != "" {
				assert.Equal(t, tc.wantRetryAfter, rec.Header().Get("Retry-After"))
			}
		})
	}

	t.Run("bad tarball top-dir maps to invalid archive", func(t *testing.T) {
		fake := bitbucketfake.New()
		defer fake.Close()
		repo := bitbucketfake.NewRepo("myws", "badtop")
		c := repo.AddCommit(sha, map[string][]byte{"tmpl/scion-agent.yaml": []byte("harness: claude\n")})
		c.OverrideTopDir = "myws-badtop-000000000000"
		repo.Branches["main"] = sha
		fake.AddRepo(repo)
		baseClient := newFakeBitbucketClient(fake)
		srv.templateBitbucketClient = bitbucketfetch.New(bitbucketfetch.Options{
			Endpoint:    baseClient.Endpoint(),
			Doer:        baseClient.Doer(),
			Cooldown:    scmfetch.NewCooldown(nil),
			RawMaxFiles: -1,
		})

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+project.ID+"/import-templates",
			ImportTemplatesRequest{SourceURL: "https://bitbucket.org/myws/badtop/src/main/tmpl"})
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "Bitbucket returned an invalid or inconsistent archive")
	})

	t.Run("experiment off refuses Bitbucket without contacting bitbucketfetch", func(t *testing.T) {
		fake := bitbucketfake.New()
		defer fake.Close()
		srv.templateBitbucketClient = newFakeBitbucketClient(fake)
		setBitbucketMultiProviderExperiment(t, srv, false)
		t.Cleanup(func() { setBitbucketMultiProviderExperiment(t, srv, true) })

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+project.ID+"/import-templates",
			ImportTemplatesRequest{SourceURL: "https://bitbucket.org/myws/myrepo/src/main/tmpl"})
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		assert.Empty(t, fake.Requests())
	})
}

// TestGetImportBitbucketClient_HostedAndWorkstationTransport verifies
// production Bitbucket client construction for both hosted (NetworkVetted) and
// workstation (NetworkSystem) servers and exact AllowedHosts pinning.
func TestGetImportBitbucketClient_HostedAndWorkstationTransport(t *testing.T) {
	cases := []struct {
		name        string
		workstation bool
		wantNetwork remotefetch.NetworkMode
	}{
		{name: "hosted", workstation: false, wantNetwork: remotefetch.NetworkVetted},
		{name: "workstation", workstation: true, wantNetwork: remotefetch.NetworkSystem},
	}

	wantHosts := []string{"api.bitbucket.org", "bitbucket.org"}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := &Server{workstation: tc.workstation}
			lim := srv.templateReimportLimits()

			client := srv.getImportBitbucketClient(lim)
			require.NotNil(t, client)
			assert.Equal(t, wantHosts, client.AllowedHosts())

			rfd, ok := client.Doer().(*scmfetch.RemoteFetchDoer)
			require.True(t, ok, "production Bitbucket client must use *scmfetch.RemoteFetchDoer, got %T", client.Doer())
			require.NotNil(t, rfd.Fetcher)
			assert.Equal(t, wantHosts, rfd.Fetcher.AllowedHosts())
			assert.Equal(t, tc.wantNetwork, rfd.Fetcher.NetworkMode())

			_, err := client.Doer().Open(context.Background(), scmfetch.Request{
				URL: "https://evil.example/2.0/repositories/ws/repo",
			})
			require.Error(t, err)
			var rfe *remotefetch.Error
			require.True(t, errors.As(err, &rfe), "expected *remotefetch.Error, got %T: %v", err, err)
			assert.Equal(t, remotefetch.ReasonHostNotAllowed, rfe.Reason)
		})
	}
}
