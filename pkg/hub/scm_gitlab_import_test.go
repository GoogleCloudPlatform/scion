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
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/artifacts/remotefetch"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/gitlabfetch"
	"github.com/GoogleCloudPlatform/scion/pkg/gitlabfetch/gitlabfake"
	"github.com/GoogleCloudPlatform/scion/pkg/scm"
	"github.com/GoogleCloudPlatform/scion/pkg/scmfetch"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setSCMMultiProviderExperiment(t *testing.T, srv *Server, on bool) {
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

func newFakeGitLabClient(fake *gitlabfake.Server, extraAllowedHosts ...string) *gitlabfetch.Client {
	ep := gitlabfetch.DefaultEndpoint()
	ep.ExtraAllowedHosts = extraAllowedHosts
	return gitlabfetch.New(gitlabfetch.Options{
		Endpoint:   ep,
		Doer:       fake.Doer(extraAllowedHosts...),
		Cooldown:   scmfetch.NewCooldown(nil),
		MaxRetries: 0,
	})
}

func setupGitLabImportTestServer(t *testing.T, multiProvider bool) (*Server, store.Store) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	srv, s := testServer(t)
	srv.SetStorage(newMockStorage("test-bucket"))
	srv.SetSecretBackend(secret.NewLocalBackend(s, srv.HubID(), "test-secret"))
	setSCMMultiProviderExperiment(t, srv, multiProvider)
	return srv, s
}

func setSecret(t *testing.T, srv *Server, scope, scopeID, name, value string) {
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

func deleteSecretIfPresent(t *testing.T, srv *Server, scope, scopeID, name string) {
	t.Helper()
	_ = srv.GetSecretBackend().Delete(context.Background(), name, scope, scopeID)
}

// TestSCMCredential_GitLabPrecedenceScopesAndIsolation verifies scmCredential
// precedence (deepest-first convention keys > default key > anon) across
// project, global, and user scopes, cross-provider secret isolation, Q5
// provider-prefixed cache scopes, and importCredential experiment gating.
func TestSCMCredential_GitLabPrecedenceScopesAndIsolation(t *testing.T) {
	srv, s, project, _ := setupWorkspaceProject(t, "scm-cred-gl")
	ctx := context.Background()

	glRepo := scm.Repo{
		Provider: scm.GitLab,
		Host:     "gitlab.com",
		Path:     scm.RepoPath{"grp", "sub", "repo"},
	}
	ghRepo := scm.Repo{
		Provider: scm.GitHub,
		Host:     "github.com",
		Path:     scm.RepoPath{"grp", "repo"},
	}

	const (
		tokRepo    = "glpat-fake-repo-secret"
		tokSub     = "glpat-fake-sub-secret"
		tokGrp     = "glpat-fake-grp-secret"
		tokDefault = "glpat-fake-default-secret"
		tokShared  = "shared-identical-token-value"
		tokGH      = "ghp_fake_github_token"
	)

	t.Run("project precedence deepest-first GL_GRP__SUB__REPO > GL_GRP__SUB > GL_GRP > GITLAB_TOKEN > anon", func(t *testing.T) {
		useReimportCredBackend(srv, secret.ScopeProject, project.ID, map[string]string{
			"GL_GRP__SUB__REPO": tokRepo,
			"GL_GRP__SUB":       tokSub,
			"GL_GRP":            tokGrp,
			"GITLAB_TOKEN":      tokDefault,
			"GITHUB_TOKEN":      tokGH,
		})

		cred := srv.scmCredential(ctx, scmCredRequest{Repo: glRepo, Scope: store.TemplateScopeProject, ScopeID: project.ID})
		assert.Equal(t, tokRepo, cred.Token)
		assert.Equal(t, scmfetch.CredSecret, cred.Kind)
		assert.True(t, strings.HasPrefix(cred.Scope, "gitlab:secret:"), "non-GitHub scope must carry provider prefix: %q", cred.Scope)
		assert.Len(t, strings.TrimPrefix(cred.Scope, "gitlab:secret:"), 32)
		assert.NotContains(t, cred.Scope, tokRepo)

		useReimportCredBackend(srv, secret.ScopeProject, project.ID, map[string]string{
			"GL_GRP__SUB":  tokSub,
			"GL_GRP":       tokGrp,
			"GITLAB_TOKEN": tokDefault,
		})
		cred = srv.scmCredential(ctx, scmCredRequest{Repo: glRepo, Scope: store.TemplateScopeProject, ScopeID: project.ID})
		assert.Equal(t, tokSub, cred.Token)

		useReimportCredBackend(srv, secret.ScopeProject, project.ID, map[string]string{
			"GL_GRP":       tokGrp,
			"GITLAB_TOKEN": tokDefault,
		})
		cred = srv.scmCredential(ctx, scmCredRequest{Repo: glRepo, Scope: store.TemplateScopeProject, ScopeID: project.ID})
		assert.Equal(t, tokGrp, cred.Token)

		useReimportCredBackend(srv, secret.ScopeProject, project.ID, map[string]string{
			"GITLAB_TOKEN": tokDefault,
		})
		cred = srv.scmCredential(ctx, scmCredRequest{Repo: glRepo, Scope: store.TemplateScopeProject, ScopeID: project.ID})
		assert.Equal(t, tokDefault, cred.Token)

		// Only GitHub tokens set -> GitLab must resolve to anon (never read GH_* or GITHUB_TOKEN).
		useReimportCredBackend(srv, secret.ScopeProject, project.ID, map[string]string{
			"GITHUB_TOKEN": tokGH,
			"GH_GRP__REPO": tokGH,
			"GH_GRP":       tokGH,
		})
		cred = srv.scmCredential(ctx, scmCredRequest{Repo: glRepo, Scope: store.TemplateScopeProject, ScopeID: project.ID})
		assert.True(t, cred.IsAnonymous())
		assert.Equal(t, scmfetch.AnonScope, cred.Scope)

		// Only GitLab tokens set -> GitHub must resolve to anon (never read GL_* or GITLAB_TOKEN).
		useReimportCredBackend(srv, secret.ScopeProject, project.ID, map[string]string{
			"GITLAB_TOKEN": tokDefault,
			"GL_GRP__REPO": tokRepo,
			"GL_GRP":       tokGrp,
		})
		ghCred := srv.scmCredential(ctx, scmCredRequest{Repo: ghRepo, Scope: store.TemplateScopeProject, ScopeID: project.ID})
		assert.True(t, ghCred.IsAnonymous())
	})

	t.Run("Q5 cache scope keeps GitHub unprefixed and prefixes non-GitHub providers", func(t *testing.T) {
		useReimportCredBackend(srv, secret.ScopeProject, project.ID, map[string]string{
			"GITHUB_TOKEN": tokShared,
			"GITLAB_TOKEN": tokShared,
		})
		ghCred := srv.scmCredential(ctx, scmCredRequest{Repo: ghRepo, Scope: store.TemplateScopeProject, ScopeID: project.ID})
		glCred := srv.scmCredential(ctx, scmCredRequest{Repo: glRepo, Scope: store.TemplateScopeProject, ScopeID: project.ID})
		assert.True(t, strings.HasPrefix(ghCred.Scope, "secret:"), "GitHub scope stays unprefixed: %q", ghCred.Scope)
		assert.Equal(t, "gitlab:"+ghCred.Scope, glCred.Scope, "GitLab scope must prefix provider onto the same HMAC")
		assert.NotEqual(t, ghCred.Scope, glCred.Scope)
	})

	t.Run("global scope uses hub secrets only", func(t *testing.T) {
		useReimportCredBackend(srv, secret.ScopeHub, srv.HubID(), map[string]string{
			"GL_GRP":       tokGrp,
			"GITLAB_TOKEN": tokDefault,
		})
		cred := srv.scmCredential(ctx, scmCredRequest{Repo: glRepo, Scope: store.TemplateScopeGlobal})
		assert.Equal(t, tokGrp, cred.Token)
		assert.Equal(t, scmfetch.CredSecret, cred.Kind)
	})

	t.Run("user scope requires requester == user", func(t *testing.T) {
		alice := &store.User{ID: tid("scm-alice"), Email: "alice@example.com", DisplayName: "Alice", Role: store.UserRoleMember, Status: "active"}
		bob := &store.User{ID: tid("scm-bob"), Email: "bob@example.com", DisplayName: "Bob", Role: store.UserRoleMember, Status: "active"}
		require.NoError(t, s.CreateUser(ctx, alice))
		require.NoError(t, s.CreateUser(ctx, bob))

		useReimportCredBackend(srv, secret.ScopeUser, alice.ID, map[string]string{
			"GL_GRP__SUB__REPO": tokRepo,
		})

		// Matching requester gets Alice's token.
		aliceCtx := contextWithIdentity(ctx, NewAuthenticatedUser(alice.ID, alice.Email, alice.DisplayName, alice.Role, "test"))
		cred := srv.scmCredential(aliceCtx, scmCredRequest{Repo: glRepo, Scope: store.TemplateScopeUser, ScopeID: alice.ID})
		assert.Equal(t, tokRepo, cred.Token)

		// Another user requesting Alice's scope gets anon.
		bobCtx := contextWithIdentity(ctx, NewAuthenticatedUser(bob.ID, bob.Email, bob.DisplayName, bob.Role, "test"))
		cred = srv.scmCredential(bobCtx, scmCredRequest{Repo: glRepo, Scope: store.TemplateScopeUser, ScopeID: alice.ID})
		assert.True(t, cred.IsAnonymous())

		// No requester in context gets anon.
		cred = srv.scmCredential(ctx, scmCredRequest{Repo: glRepo, Scope: store.TemplateScopeUser, ScopeID: alice.ID})
		assert.True(t, cred.IsAnonymous())
	})

	t.Run("importCredential gates GitLab URLs on scm.multi_provider", func(t *testing.T) {
		useReimportCredBackend(srv, secret.ScopeProject, project.ID, map[string]string{
			"GL_GRP__SUB__REPO": tokRepo,
		})
		const glURL = "https://gitlab.com/grp/sub/repo/-/tree/main/tmpl"

		setSCMMultiProviderExperiment(t, srv, false)
		assert.Empty(t, srv.importCredential(ctx, store.TemplateScopeProject, project.ID, glURL))

		setSCMMultiProviderExperiment(t, srv, true)
		assert.Equal(t, tokRepo, srv.importCredential(ctx, store.TemplateScopeProject, project.ID, glURL))
		// Archive URLs and unregistered providers never read credentials.
		assert.Empty(t, srv.importCredential(ctx, store.TemplateScopeProject, project.ID, "https://gitlab.com/grp/sub/repo/-/archive/main/repo-main.tar.gz"))
		assert.Empty(t, srv.importCredential(ctx, store.TemplateScopeProject, project.ID, "https://dev.azure.com/org/proj/_git/repo"))
		assert.Empty(t, srv.importCredential(ctx, store.TemplateScopeProject, project.ID, "https://bitbucket.org/ws/repo/src/main/tmpl"))
	})

	t.Run("scmMintFailureHint returns fixed per-provider text", func(t *testing.T) {
		assert.Equal(t, "GitLab token could not be minted", scmMintFailureHint(scm.GitLab))
		assert.Equal(t, "GitHub App token could not be minted", scmMintFailureHint(scm.GitHub))
	})
}

// TestGitLabImport_PrivateRepoScopesAndPrecedence exercises end-to-end Hub
// template imports against gitlabfake for project secrets (GL_GRP__SUB__REPO,
// GL_GRP, GITLAB_TOKEN), hub (global) secrets, user secrets (own user only),
// and anonymous public imports.
func TestGitLabImport_PrivateRepoScopesAndPrecedence(t *testing.T) {
	srv, s := setupGitLabImportTestServer(t, true)
	ctx := context.Background()

	project := &store.Project{ID: tid("gl-import-proj"), Name: "GL Import", Slug: "gl-import"}
	require.NoError(t, s.CreateProject(ctx, project))

	const shaMain = "1111111111111111111111111111111111111111"
	const shaPub = "2222222222222222222222222222222222222222"

	fake := gitlabfake.New()
	defer fake.Close()

	privRepo := gitlabfake.NewRepo("grp/sub/repo")
	privRepo.Private = true
	privRepo.AcceptedTokens = []string{
		"glpat-repo-tok",
		"glpat-grp-tok",
		"glpat-default-tok",
		"glpat-hub-tok",
		"glpat-alice-tok",
	}
	privRepo.Branches["main"] = shaMain
	privRepo.AddCommit(shaMain, map[string][]byte{
		"templates/demo/scion-agent.yaml": []byte("default_harness_config: claude\n"),
	})
	fake.AddRepo(privRepo)

	pubRepo := gitlabfake.NewRepo("pubgrp/pubrepo")
	pubRepo.Private = false
	pubRepo.Branches["main"] = shaPub
	pubRepo.AddCommit(shaPub, map[string][]byte{
		"templates/public-demo/scion-agent.yaml": []byte("default_harness_config: claude\n"),
	})
	fake.AddRepo(pubRepo)

	srv.templateGitLabClient = newFakeGitLabClient(fake)
	const privURL = "https://gitlab.com/grp/sub/repo/-/tree/main/templates/demo"
	const pubURL = "https://gitlab.com/pubgrp/pubrepo/-/tree/main/templates/public-demo"

	t.Run("project GL_GRP__SUB__REPO", func(t *testing.T) {
		fake.ResetRequests()
		setSecret(t, srv, secret.ScopeProject, project.ID, "GL_GRP__SUB__REPO", "glpat-repo-tok")
		setSecret(t, srv, secret.ScopeProject, project.ID, "GL_GRP", "glpat-grp-tok")
		setSecret(t, srv, secret.ScopeProject, project.ID, "GITLAB_TOKEN", "glpat-default-tok")

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+project.ID+"/import-templates",
			ImportTemplatesRequest{SourceURL: privURL})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		reqs := fake.Requests()
		require.NotEmpty(t, reqs)
		for _, r := range reqs {
			assert.Equal(t, "Bearer glpat-repo-tok", r.Authorization)
		}
		tmpl, err := s.GetTemplateBySlug(ctx, "demo", store.TemplateScopeProject, project.ID)
		require.NoError(t, err)
		assert.Equal(t, shaMain, tmpl.SourceCommit)
	})

	t.Run("project GL_GRP group key", func(t *testing.T) {
		fake.ResetRequests()
		deleteSecretIfPresent(t, srv, secret.ScopeProject, project.ID, "GL_GRP__SUB__REPO")

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+project.ID+"/import-templates",
			ImportTemplatesRequest{SourceURL: privURL})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		reqs := fake.Requests()
		require.NotEmpty(t, reqs)
		for _, r := range reqs {
			assert.Equal(t, "Bearer glpat-grp-tok", r.Authorization)
		}
	})

	t.Run("project default GITLAB_TOKEN", func(t *testing.T) {
		fake.ResetRequests()
		deleteSecretIfPresent(t, srv, secret.ScopeProject, project.ID, "GL_GRP")

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+project.ID+"/import-templates",
			ImportTemplatesRequest{SourceURL: privURL})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		reqs := fake.Requests()
		require.NotEmpty(t, reqs)
		for _, r := range reqs {
			assert.Equal(t, "Bearer glpat-default-tok", r.Authorization)
		}
	})

	t.Run("global hub scope key", func(t *testing.T) {
		fake.ResetRequests()
		setSecret(t, srv, secret.ScopeHub, srv.HubID(), "GL_GRP", "glpat-hub-tok")

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/resources/import", ImportResourcesRequest{
			Kind:      "template",
			Scope:     store.TemplateScopeGlobal,
			SourceURL: privURL,
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		reqs := fake.Requests()
		require.NotEmpty(t, reqs)
		for _, r := range reqs {
			assert.Equal(t, "Bearer glpat-hub-tok", r.Authorization)
		}
	})

	t.Run("user scope key own user only", func(t *testing.T) {
		alice := &store.User{ID: tid("gl-user-alice"), Email: "gl-alice@example.com", DisplayName: "Alice", Role: store.UserRoleMember, Status: "active"}
		bob := &store.User{ID: tid("gl-user-bob"), Email: "gl-bob@example.com", DisplayName: "Bob", Role: store.UserRoleMember, Status: "active"}
		require.NoError(t, s.CreateUser(ctx, alice))
		require.NoError(t, s.CreateUser(ctx, bob))

		setSecret(t, srv, secret.ScopeUser, alice.ID, "GL_GRP__SUB__REPO", "glpat-alice-tok")

		// Alice imports into her own user scope -> succeeds with Alice's token.
		fake.ResetRequests()
		aliceCtx := contextWithIdentity(ctx, NewAuthenticatedUser(alice.ID, alice.Email, alice.DisplayName, alice.Role, "test"))
		names, err := srv.importFromRemote(aliceCtx, alice.ID, privURL, store.TemplateScopeUser, srv.templateImportKind(), nil, nil)
		require.NoError(t, err)
		assert.Equal(t, []string{"demo"}, names)
		reqs := fake.Requests()
		require.NotEmpty(t, reqs)
		for _, r := range reqs {
			assert.Equal(t, "Bearer glpat-alice-tok", r.Authorization)
		}

		// Bob importing against Alice's scopeID must NEVER use Alice's secret.
		fake.ResetRequests()
		bobCtx := contextWithIdentity(ctx, NewAuthenticatedUser(bob.ID, bob.Email, bob.DisplayName, bob.Role, "test"))
		_, err = srv.importFromRemote(bobCtx, alice.ID, privURL, store.TemplateScopeUser, srv.templateImportKind(), nil, nil)
		require.Error(t, err)
		for _, r := range fake.Requests() {
			assert.Empty(t, r.Authorization, "another user's secret must never be sent")
		}
	})

	t.Run("anonymous public repo", func(t *testing.T) {
		fake.ResetRequests()
		deleteSecretIfPresent(t, srv, secret.ScopeProject, project.ID, "GITLAB_TOKEN")

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+project.ID+"/import-templates",
			ImportTemplatesRequest{SourceURL: pubURL})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		reqs := fake.Requests()
		require.NotEmpty(t, reqs)
		for _, r := range reqs {
			assert.Empty(t, r.Authorization)
		}
		tmpl, err := s.GetTemplateBySlug(ctx, "public-demo", store.TemplateScopeProject, project.ID)
		require.NoError(t, err)
		assert.Equal(t, shaPub, tmpl.SourceCommit)
	})
}

// TestGitLabImport_RefsNestedGroupTagSHASlashedBranch verifies nested groups
// plus default branch, tag, 40-hex commit SHA, and slashed branch refs.
func TestGitLabImport_RefsNestedGroupTagSHASlashedBranch(t *testing.T) {
	srv, s := setupGitLabImportTestServer(t, true)
	ctx := context.Background()

	project := &store.Project{ID: tid("gl-refs-proj"), Name: "GL Refs", Slug: "gl-refs"}
	require.NoError(t, s.CreateProject(ctx, project))

	const (
		shaDefault = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		shaTag     = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		shaCommit  = "cccccccccccccccccccccccccccccccccccccccc"
		shaSlashed = "dddddddddddddddddddddddddddddddddddddddd"
	)

	fake := gitlabfake.New()
	defer fake.Close()

	repo := gitlabfake.NewRepo("org/team/sub/templates")
	repo.Private = true
	repo.AcceptedTokens = []string{"glpat-nested-tok"}
	repo.DefaultBranch = "main"
	repo.Branches["main"] = shaDefault
	repo.Branches["feature/my-branch"] = shaSlashed
	repo.Tags["v1.2.3"] = shaTag
	repo.AddCommit(shaDefault, map[string][]byte{
		"default-tmpl/scion-agent.yaml": []byte("default_harness_config: claude\n"),
	})
	repo.AddCommit(shaTag, map[string][]byte{
		"tmpl/scion-agent.yaml": []byte("default_harness_config: claude\n"),
	})
	repo.AddCommit(shaCommit, map[string][]byte{
		"tmpl/scion-agent.yaml": []byte("default_harness_config: claude\n"),
	})
	repo.AddCommit(shaSlashed, map[string][]byte{
		"tmpl/scion-agent.yaml": []byte("default_harness_config: claude\n"),
	})
	fake.AddRepo(repo)

	srv.templateGitLabClient = newFakeGitLabClient(fake)
	setSecret(t, srv, secret.ScopeProject, project.ID, "GL_ORG__TEAM", "glpat-nested-tok")

	cases := []struct {
		name     string
		url      string
		wantSlug string
		wantSHA  string
	}{
		{
			name:     "nested group default branch",
			url:      "https://gitlab.com/org/team/sub/templates",
			wantSlug: "default-tmpl",
			wantSHA:  shaDefault,
		},
		{
			name:     "tag ref",
			url:      "https://gitlab.com/org/team/sub/templates/-/tree/v1.2.3/tmpl",
			wantSlug: "tmpl",
			wantSHA:  shaTag,
		},
		{
			name:     "40-hex commit SHA ref",
			url:      "https://gitlab.com/org/team/sub/templates/-/tree/" + shaCommit + "/tmpl",
			wantSlug: "tmpl",
			wantSHA:  shaCommit,
		},
		{
			name:     "slashed branch ref",
			url:      "https://gitlab.com/org/team/sub/templates/-/tree/feature/my-branch/tmpl",
			wantSlug: "tmpl",
			wantSHA:  shaSlashed,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+project.ID+"/import-templates",
				ImportTemplatesRequest{SourceURL: tc.url})
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

			tmpl, err := s.GetTemplateBySlug(ctx, tc.wantSlug, store.TemplateScopeProject, project.ID)
			require.NoError(t, err)
			assert.Equal(t, tc.wantSHA, tmpl.SourceCommit)
		})
	}
}

// TestGitLabImport_CrossProviderTokenIsolationOnWire proves via both fakes'
// request logs that a GitHub token (GITHUB_TOKEN, GH_*) is never sent to
// GitLab and a GitLab token (GITLAB_TOKEN, GL_*) is never sent to GitHub.
func TestGitLabImport_CrossProviderTokenIsolationOnWire(t *testing.T) {
	srv, s := setupGitLabImportTestServer(t, true)
	ctx := context.Background()

	project := &store.Project{ID: tid("scm-iso-proj"), Name: "SCM Isolation", Slug: "scm-iso"}
	require.NoError(t, s.CreateProject(ctx, project))

	const (
		ghTokDefault = "ghp_secret_github_default_only"
		ghTokRepo    = "ghp_secret_github_repo_only"
		glTokDefault = "glpat_secret_gitlab_default_only"
		glTokRepo    = "glpat_secret_gitlab_repo_only"
		shaGH        = "3333333333333333333333333333333333333333"
		shaGL        = "4444444444444444444444444444444444444444"
	)

	ghFake := &fakeImportGitHub{
		refs:         map[string]string{"refs/heads/main": shaGH},
		requireToken: ghTokRepo,
		filesByPath: map[string]map[string]string{
			"gh-tmpl": {"scion-agent.yaml": "default_harness_config: claude\n"},
		},
	}
	srv.templateGitHubClient = ghFake.client(t)

	glFake := gitlabfake.New()
	defer glFake.Close()
	glRepo := gitlabfake.NewRepo("sharedorg/sharedrepo")
	glRepo.Private = true
	glRepo.AcceptedTokens = []string{glTokRepo}
	glRepo.Branches["main"] = shaGL
	glRepo.AddCommit(shaGL, map[string][]byte{
		"gl-tmpl/scion-agent.yaml": []byte("default_harness_config: claude\n"),
	})
	glFake.AddRepo(glRepo)
	srv.templateGitLabClient = newFakeGitLabClient(glFake)

	// Set both providers' tokens on the same project with matching org/repo names.
	setSecret(t, srv, secret.ScopeProject, project.ID, "GITHUB_TOKEN", ghTokDefault)
	setSecret(t, srv, secret.ScopeProject, project.ID, "GH_SHAREDORG__SHAREDREPO", ghTokRepo)
	setSecret(t, srv, secret.ScopeProject, project.ID, "GITLAB_TOKEN", glTokDefault)
	setSecret(t, srv, secret.ScopeProject, project.ID, "GL_SHAREDORG__SHAREDREPO", glTokRepo)

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+project.ID+"/import-templates",
		ImportTemplatesRequest{SourceURL: "https://gitlab.com/sharedorg/sharedrepo/-/tree/main/gl-tmpl"})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	rec = doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+project.ID+"/import-templates",
		ImportTemplatesRequest{SourceURL: "https://github.com/sharedorg/sharedrepo/tree/main/gh-tmpl"})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	glReqs := glFake.Requests()
	require.NotEmpty(t, glReqs)
	for _, r := range glReqs {
		assert.NotContains(t, r.Authorization, ghTokDefault, "GitHub default token must never be sent to GitLab")
		assert.NotContains(t, r.Authorization, ghTokRepo, "GitHub repo token must never be sent to GitLab")
		assert.Equal(t, "Bearer "+glTokRepo, r.Authorization)
	}

	ghReqs := ghFake.reqs()
	require.NotEmpty(t, ghReqs)
	for _, r := range ghReqs {
		assert.NotContains(t, r.Auth, glTokDefault, "GitLab default token must never be sent to GitHub")
		assert.NotContains(t, r.Auth, glTokRepo, "GitLab repo token must never be sent to GitHub")
		assert.Equal(t, "Bearer "+ghTokRepo, r.Auth)
	}
}

// TestGitLabImport_RedirectNeverCarriesAuth verifies that an archive redirect
// from gitlab.com to another allowlisted host strips Authorization on hop 1,
// and a redirect to a non-allowlisted host is blocked before any request reaches it.
func TestGitLabImport_RedirectNeverCarriesAuth(t *testing.T) {
	srv, s := setupGitLabImportTestServer(t, true)
	ctx := context.Background()

	project := &store.Project{ID: tid("gl-redir-proj"), Name: "GL Redir", Slug: "gl-redir"}
	require.NoError(t, s.CreateProject(ctx, project))

	const (
		sha = "5555555555555555555555555555555555555555"
		tok = "glpat-redirect-secret-token"
	)

	fake := gitlabfake.New()
	defer fake.Close()

	// Build a commit large enough to trigger the archive strategy (or redirect raw file).
	// Raw file fetch happens for small folders; redirecting the raw endpoint tests hop-0 auth stripping.
	repo := gitlabfake.NewRepo("grp/redir")
	repo.Private = true
	repo.AcceptedTokens = []string{tok}
	repo.Branches["main"] = sha
	repo.AddCommit(sha, map[string][]byte{
		"tmpl/scion-agent.yaml": []byte("default_harness_config: claude\n"),
	})
	fake.AddRepo(repo)

	archiveBytes := func() []byte {
		var buf bytes.Buffer
		gz := gzip.NewWriter(&buf)
		tw := tar.NewWriter(gz)
		require.NoError(t, tw.WriteHeader(&tar.Header{
			Name:       "pax_global_header",
			Typeflag:   tar.TypeXGlobalHeader,
			PAXRecords: map[string]string{"comment": sha},
		}))
		body := []byte("default_harness_config: claude\n")
		require.NoError(t, tw.WriteHeader(&tar.Header{
			Name:     "redir-" + sha + "/tmpl/scion-agent.yaml",
			Typeflag: tar.TypeReg,
			Mode:     0o644,
			Size:     int64(len(body)),
		}))
		_, err := tw.Write(body)
		require.NoError(t, err)
		require.NoError(t, tw.Close())
		require.NoError(t, gz.Close())
		return buf.Bytes()
	}()

	fake.AddHost("cdn.gitlab.example", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/gzip")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(archiveBytes)
	}))
	fake.AddHost("evil.example", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(archiveBytes)
	}))

	setSecret(t, srv, secret.ScopeProject, project.ID, "GL_GRP__REDIR", tok)

	t.Run("allowlisted redirect strips Authorization on hop 1", func(t *testing.T) {
		fake.ResetRequests()
		fake.SetOverride(func(w http.ResponseWriter, r *http.Request) bool {
			if strings.HasSuffix(r.URL.Path, "/repository/archive.tar.gz") {
				http.Redirect(w, r, "https://cdn.gitlab.example/archive.tar.gz", http.StatusFound)
				return true
			}
			return false
		})
		srv.templateGitLabClient = newFakeGitLabClient(fake, "cdn.gitlab.example")

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+project.ID+"/import-templates",
			ImportTemplatesRequest{SourceURL: "https://gitlab.com/grp/redir/-/tree/main/tmpl"})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		var sawGitLab, sawCDN bool
		for _, r := range fake.Requests() {
			switch r.Host {
			case "gitlab.com":
				sawGitLab = true
				assert.Equal(t, "Bearer "+tok, r.Authorization)
			case "cdn.gitlab.example":
				sawCDN = true
				assert.Empty(t, r.Authorization, "redirect hop must never carry Authorization")
			}
		}
		assert.True(t, sawGitLab, "expected requests to gitlab.com")
		assert.True(t, sawCDN, "expected redirected request to cdn.gitlab.example")
	})

	t.Run("non-allowlisted redirect is refused without contacting target", func(t *testing.T) {
		fake.ResetRequests()
		fake.SetOverride(func(w http.ResponseWriter, r *http.Request) bool {
			if strings.HasSuffix(r.URL.Path, "/repository/archive.tar.gz") {
				http.Redirect(w, r, "https://evil.example/steal", http.StatusFound)
				return true
			}
			return false
		})
		srv.templateGitLabClient = newFakeGitLabClient(fake)

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+project.ID+"/import-templates",
			ImportTemplatesRequest{SourceURL: "https://gitlab.com/grp/redir/-/tree/main/tmpl"})
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		assert.NotContains(t, rec.Body.String(), tok)
		assert.NotContains(t, rec.Body.String(), "evil.example")

		for _, r := range fake.Requests() {
			assert.NotEqual(t, "evil.example", r.Host, "non-allowlisted redirect target must never be contacted")
		}
	})
}

// TestGitLabImport_ErrorKindMapping verifies that GitLab error kinds map to the
// right Hub API status codes, error codes, and caller-safe fixed messages
// without leaking tokens.
func TestGitLabImport_ErrorKindMapping(t *testing.T) {
	srv, s := setupGitLabImportTestServer(t, true)
	ctx := context.Background()

	project := &store.Project{ID: tid("gl-err-proj"), Name: "GL Errors", Slug: "gl-err"}
	require.NoError(t, s.CreateProject(ctx, project))

	const tok = "glpat-super-secret-error-test"
	setSecret(t, srv, secret.ScopeProject, project.ID, "GL_GRP__ERR", tok)

	fake := gitlabfake.New()
	defer fake.Close()

	const srcURL = "https://gitlab.com/grp/err/-/tree/main/tmpl"

	cases := []struct {
		name           string
		status         int
		headers        map[string]string
		wantHTTPStatus int
		wantCode       string
		wantMsgSubstr  string
		wantRetryAfter string
	}{
		{
			name:           "401 auth rejected",
			status:         http.StatusUnauthorized,
			wantHTTPStatus: http.StatusBadRequest,
			wantCode:       "import_failed",
			wantMsgSubstr:  "GitLab rejected the configured repository credential",
		},
		{
			name:           "403 forbidden",
			status:         http.StatusForbidden,
			wantHTTPStatus: http.StatusBadRequest,
			wantCode:       "import_failed",
			wantMsgSubstr:  "GitLab denied access to the repository",
		},
		{
			name:           "404 not found",
			status:         http.StatusNotFound,
			wantHTTPStatus: http.StatusBadRequest,
			wantCode:       "import_failed",
			wantMsgSubstr:  "GitLab repository, ref, or folder was not found",
		},
		{
			name:           "429 rate limited",
			status:         http.StatusTooManyRequests,
			headers:        map[string]string{"Retry-After": "42"},
			wantHTTPStatus: http.StatusTooManyRequests,
			wantCode:       "rate_limited",
			wantMsgSubstr:  "GitLab rate limit exceeded; retry later",
			wantRetryAfter: "42",
		},
		{
			name:           "500 upstream",
			status:         http.StatusInternalServerError,
			wantHTTPStatus: http.StatusBadRequest,
			wantCode:       "import_failed",
			wantMsgSubstr:  "GitLab returned an invalid or inconsistent archive",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Fresh client/cooldown per subtest so 429 cooldown doesn't leak across cases.
			srv.templateGitLabClient = newFakeGitLabClient(fake)
			fake.SetOverride(func(w http.ResponseWriter, r *http.Request) bool {
				for k, v := range tc.headers {
					w.Header().Set(k, v)
				}
				w.WriteHeader(tc.status)
				return true
			})

			rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+project.ID+"/import-templates",
				ImportTemplatesRequest{SourceURL: srcURL})
			require.Equal(t, tc.wantHTTPStatus, rec.Code, rec.Body.String())

			var resp struct {
				Error struct {
					Code    string `json:"code"`
					Message string `json:"message"`
				} `json:"error"`
			}
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp), rec.Body.String())
			assert.Equal(t, tc.wantCode, resp.Error.Code)
			assert.Contains(t, resp.Error.Message, tc.wantMsgSubstr)
			assert.NotContains(t, resp.Error.Message, tok, "token must never appear in API error")
			if tc.wantRetryAfter != "" {
				assert.Equal(t, tc.wantRetryAfter, rec.Header().Get("Retry-After"))
			}
		})
	}
}

// TestSCMImport_ExperimentOffAndUnsupportedProviders verifies that:
//   - with scm.multi_provider disabled, gitlab.com/ADO/Bitbucket are refused by
//     hosted import policy (byte-identical to main) and gitlab.com never routes
//     to gitlabfetch even when allowlisted or in workstation mode;
//   - with scm.multi_provider enabled, ADO and Bitbucket URLs pass policy and
//     fail cleanly with a typed KindInvalidSource error (no crash, no generic
//     archive fallback, no secret read).
func TestSCMImport_ExperimentOffAndUnsupportedProviders(t *testing.T) {
	srv, s := setupGitLabImportTestServer(t, false)
	ctx := context.Background()

	project := &store.Project{ID: tid("scm-gate-proj"), Name: "SCM Gate", Slug: "scm-gate"}
	require.NoError(t, s.CreateProject(ctx, project))

	fake := gitlabfake.New()
	defer fake.Close()
	srv.templateGitLabClient = newFakeGitLabClient(fake)

	t.Run("experiment off refuses gitlab/ADO/Bitbucket on hosted hub", func(t *testing.T) {
		setSCMMultiProviderExperiment(t, srv, false)
		for _, src := range []string{
			"https://gitlab.com/grp/proj/-/tree/main/tmpl",
			"https://dev.azure.com/org/proj/_git/repo",
			"https://myorg.visualstudio.com/proj/_git/repo",
			"https://bitbucket.org/ws/repo/src/main/tmpl",
		} {
			rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+project.ID+"/import-templates",
				ImportTemplatesRequest{SourceURL: src})
			requireInvalidRequest(t, rec, src)
		}
		assert.Empty(t, fake.Requests(), "gitlabfake must not be contacted when experiment is off")
	})

	t.Run("experiment off with allowlisted gitlab.com does not dispatch to gitlabfetch", func(t *testing.T) {
		setSCMMultiProviderExperiment(t, srv, false)
		allow, err := config.NormalizeAllowedImportSources([]string{"https://gitlab.com/grp"})
		require.NoError(t, err)
		origAllow := srv.config.AllowedImportSources
		srv.config.AllowedImportSources = allow
		t.Cleanup(func() { srv.config.AllowedImportSources = origAllow })

		fake.ResetRequests()
		rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+project.ID+"/import-templates",
			ImportTemplatesRequest{SourceURL: "https://gitlab.com/grp/proj/-/tree/main/tmpl"})
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		assert.Empty(t, fake.Requests(), "gitlabfetch must not run while scm.multi_provider is off")
	})

	t.Run("experiment on registers all four providers and rejects malformed URLs without generic fallback", func(t *testing.T) {
		setSCMMultiProviderExperiment(t, srv, true)
		downloadCalled := false
		origOverride := importDownloadOverride
		importDownloadOverride = func(ctx context.Context, rawURL, auth string) ([]byte, error) {
			downloadCalled = true
			return nil, assert.AnError
		}
		t.Cleanup(func() { importDownloadOverride = origOverride })

		reg := srv.getImportSCMRegistry(scmfetch.ImportHostedLimits())
		for _, prov := range []scm.Provider{scm.GitHub, scm.GitLab, scm.AzureDevOps, scm.Bitbucket} {
			f, ok := reg.Fetcher(prov)
			assert.True(t, ok && f != nil, "expected %s fetcher to be registered", prov)
		}

		cases := []struct {
			url     string
			wantMsg string
		}{
			{"https://dev.azure.com/org/proj", "invalid Azure DevOps source URL"},
			{"https://myorg.visualstudio.com/proj", "invalid Azure DevOps source URL"},
			{"https://bitbucket.org/ws/repo/unknown/path", "invalid Bitbucket source URL"},
		}
		for _, tc := range cases {
			downloadCalled = false
			rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+project.ID+"/import-templates",
				ImportTemplatesRequest{SourceURL: tc.url})
			require.Equal(t, http.StatusBadRequest, rec.Code, tc.url+": "+rec.Body.String())
			var resp struct {
				Error struct {
					Code    string `json:"code"`
					Message string `json:"message"`
				} `json:"error"`
			}
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp), rec.Body.String())
			assert.Equal(t, "import_failed", resp.Error.Code, tc.url)
			assert.Equal(t, tc.wantMsg, resp.Error.Message, tc.url)
			assert.False(t, downloadCalled, "must not fall back to generic archive download for %q", tc.url)
		}
	})

	t.Run("workstation hub with experiment off preserves invalid GitHub source URL wording", func(t *testing.T) {
		wsSrv, _ := setupGitLabImportTestServer(t, false)
		wsSrv.workstation = true

		for _, raw := range []string{
			"http://github.com/acme/repo",
			"https://github.com:8443/acme/repo",
		} {
			_, err := wsSrv.fetchRemoteForImport(ctx, store.TemplateScopeProject, project.ID, raw)
			require.Error(t, err, raw)
			assert.Equal(t, "invalid GitHub source URL", importFetchErrorMessage(err), raw)
		}
	})

	t.Run("staging directory failure returns fixed message without leaking server path", func(t *testing.T) {
		setSCMMultiProviderExperiment(t, srv, true)
		// Point HOME at a regular file so MkdirAll(filepath.Join(HOME, ".scion", ...)) fails.
		blockingFile := filepath.Join(t.TempDir(), "not-a-dir")
		require.NoError(t, os.WriteFile(blockingFile, []byte("x"), 0o644))
		t.Setenv("HOME", blockingFile)

		_, err := srv.fetchRemoteForImport(ctx, store.TemplateScopeProject, project.ID, "https://gitlab.com/grp/proj/-/tree/main/tmpl")
		require.Error(t, err)
		msg := importFetchErrorMessage(err)
		assert.Equal(t, "could not download the GitLab source", msg)
		assert.NotContains(t, msg, blockingFile)
	})
}

// TestGetImportGitLabClient_HostedAndWorkstationTransport verifies the
// production GitLab client construction through getImportGitLabClient for both
// hosted and workstation servers: the Doer actually held by the returned client
// is a *scmfetch.RemoteFetchDoer whose Fetcher has AllowedHosts == ["gitlab.com"],
// NetworkMode == NetworkVetted (hosted) / NetworkSystem (workstation), and
// refuses non-gitlab.com URLs with ReasonHostNotAllowed before dialing.
func TestGetImportGitLabClient_HostedAndWorkstationTransport(t *testing.T) {
	cases := []struct {
		name        string
		workstation bool
		wantNetwork remotefetch.NetworkMode
	}{
		{name: "hosted", workstation: false, wantNetwork: remotefetch.NetworkVetted},
		{name: "workstation", workstation: true, wantNetwork: remotefetch.NetworkSystem},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := &Server{workstation: tc.workstation}
			lim := srv.templateReimportLimits()

			client := srv.getImportGitLabClient(lim)
			require.NotNil(t, client)
			assert.Equal(t, []string{"gitlab.com"}, client.AllowedHosts())

			rfd, ok := client.Doer().(*scmfetch.RemoteFetchDoer)
			require.True(t, ok, "production GitLab client must use *scmfetch.RemoteFetchDoer, got %T", client.Doer())
			require.NotNil(t, rfd.Fetcher)
			assert.Equal(t, []string{"gitlab.com"}, rfd.Fetcher.AllowedHosts())
			assert.Equal(t, tc.wantNetwork, rfd.Fetcher.NetworkMode())

			_, err := client.Doer().Open(context.Background(), scmfetch.Request{
				URL: "https://evil.example/api/v4/projects",
			})
			require.Error(t, err)
			var rfe *remotefetch.Error
			require.True(t, errors.As(err, &rfe), "expected *remotefetch.Error, got %T: %v", err, err)
			assert.Equal(t, remotefetch.ReasonHostNotAllowed, rfe.Reason)
		})
	}
}
