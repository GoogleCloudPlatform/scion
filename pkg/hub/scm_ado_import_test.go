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
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/adofetch"
	"github.com/GoogleCloudPlatform/scion/pkg/adofetch/adofake"
	"github.com/GoogleCloudPlatform/scion/pkg/artifacts/remotefetch"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/scm"
	"github.com/GoogleCloudPlatform/scion/pkg/scmfetch"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newFakeADOClient(fake *adofake.Server, extraAllowedHosts ...string) *adofetch.Client {
	ep := adofetch.DefaultEndpoint()
	ep.ExtraAllowedHosts = extraAllowedHosts
	return adofetch.New(adofetch.Options{
		Endpoint:   ep,
		Doer:       fake.Doer(extraAllowedHosts...),
		Cooldown:   scmfetch.NewCooldown(nil),
		MaxRetries: 0,
	})
}

func buildFakeADOTemplateZip(t *testing.T, name string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create(name + "/scion-agent.yaml")
	require.NoError(t, err)
	_, err = w.Write([]byte("default_harness_config: claude\n"))
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	return buf.Bytes()
}

// TestSCMCredential_ADOPrecedenceScopesAndIsolation verifies scmCredential
// precedence for Azure DevOps (ADO_ORG__PROJ__REPO > ADO_ORG__PROJ > ADO_ORG >
// AZURE_DEVOPS_EXT_PAT) across project, global, and user scopes, provider-prefixed
// cache scopes, and strict cross-provider isolation.
func TestSCMCredential_ADOPrecedenceScopesAndIsolation(t *testing.T) {
	srv, s := setupGitLabImportTestServer(t, true)
	ctx := context.Background()

	project := &store.Project{ID: tid("ado-cred-proj"), Name: "ADO Cred", Slug: "ado-cred"}
	require.NoError(t, s.CreateProject(ctx, project))

	adoRepo := scm.Repo{
		Provider: scm.AzureDevOps,
		Host:     "dev.azure.com",
		Path:     scm.RepoPath{"acme", "platform", "templates"},
	}

	// Cross-provider isolation: GitHub and GitLab tokens must never be returned for ADO.
	setSecret(t, srv, store.ScopeProject, project.ID, "GITHUB_TOKEN", "fake-gh-tok")
	setSecret(t, srv, store.ScopeProject, project.ID, "GITLAB_TOKEN", "fake-gl-tok")
	setSecret(t, srv, store.ScopeProject, project.ID, "GH_ACME__PLATFORM", "fake-gh-repo-tok")
	setSecret(t, srv, store.ScopeProject, project.ID, "GL_ACME__PLATFORM__TEMPLATES", "fake-gl-repo-tok")

	cred := srv.scmCredential(ctx, scmCredRequest{Repo: adoRepo, Scope: store.TemplateScopeProject, ScopeID: project.ID})
	assert.True(t, cred.IsAnonymous(), "non-ADO tokens must never be returned for Azure DevOps")

	// Default key -> org key -> org__proj key -> org__proj__repo key precedence.
	setSecret(t, srv, store.ScopeProject, project.ID, "AZURE_DEVOPS_EXT_PAT", "fake-ado-default")
	cred = srv.scmCredential(ctx, scmCredRequest{Repo: adoRepo, Scope: store.TemplateScopeProject, ScopeID: project.ID})
	assert.Equal(t, "fake-ado-default", cred.Token)
	assert.True(t, strings.HasPrefix(cred.Scope, "azuredevops:secret:"), "scope = %q", cred.Scope)

	setSecret(t, srv, store.ScopeProject, project.ID, "ADO_ACME", "fake-ado-org")
	cred = srv.scmCredential(ctx, scmCredRequest{Repo: adoRepo, Scope: store.TemplateScopeProject, ScopeID: project.ID})
	assert.Equal(t, "fake-ado-org", cred.Token)

	setSecret(t, srv, store.ScopeProject, project.ID, "ADO_ACME__PLATFORM", "fake-ado-proj")
	cred = srv.scmCredential(ctx, scmCredRequest{Repo: adoRepo, Scope: store.TemplateScopeProject, ScopeID: project.ID})
	assert.Equal(t, "fake-ado-proj", cred.Token)

	setSecret(t, srv, store.ScopeProject, project.ID, "ADO_ACME__PLATFORM__TEMPLATES", "fake-ado-repo")
	cred = srv.scmCredential(ctx, scmCredRequest{Repo: adoRepo, Scope: store.TemplateScopeProject, ScopeID: project.ID})
	assert.Equal(t, "fake-ado-repo", cred.Token)

	// ADO tokens must never be offered to GitHub or GitLab.
	ghCred := srv.scmCredential(ctx, scmCredRequest{
		Repo:    scm.Repo{Provider: scm.GitHub, Host: "github.com", Path: scm.RepoPath{"other", "repo"}},
		Scope:   store.TemplateScopeProject,
		ScopeID: project.ID,
	})
	assert.Equal(t, "fake-gh-tok", ghCred.Token)

	// Global/hub scope.
	setSecret(t, srv, store.ScopeHub, srv.HubID(), "AZURE_DEVOPS_EXT_PAT", "fake-ado-hub")
	hubCred := srv.scmCredential(ctx, scmCredRequest{Repo: adoRepo, Scope: store.TemplateScopeGlobal, ScopeID: ""})
	assert.Equal(t, "fake-ado-hub", hubCred.Token)

	// User scope (requires authenticated requester matching ScopeID).
	userID := tid("ado-user")
	otherUserID := tid("ado-other-user")
	setSecret(t, srv, store.ScopeUser, userID, "ADO_ACME__PLATFORM", "fake-ado-user")
	userCtx := contextWithIdentity(ctx, NewAuthenticatedUser(userID, "ado@example.com", "ADO User", "member", "test"))
	userCred := srv.scmCredential(userCtx, scmCredRequest{Repo: adoRepo, Scope: store.TemplateScopeUser, ScopeID: userID})
	assert.Equal(t, "fake-ado-user", userCred.Token)

	// Other user or unauthenticated context must not receive userID's secret.
	otherCtx := contextWithIdentity(ctx, NewAuthenticatedUser(otherUserID, "other@example.com", "Other", "member", "test"))
	assert.True(t, srv.scmCredential(otherCtx, scmCredRequest{Repo: adoRepo, Scope: store.TemplateScopeUser, ScopeID: userID}).IsAnonymous())
	assert.True(t, srv.scmCredential(ctx, scmCredRequest{Repo: adoRepo, Scope: store.TemplateScopeUser, ScopeID: userID}).IsAnonymous())
}

// TestSCMImport_ADO_PrivateRepoScopesAndWireIsolation verifies end-to-end Hub
// template import from Azure DevOps against adofake across project/org/default/
// hub/user/anon credentials, dev.azure.com and legacy *.visualstudio.com URLs,
// branch/slashed-branch/tag/SHA refs, and wire-level cross-provider isolation.
func TestSCMImport_ADO_PrivateRepoScopesAndWireIsolation(t *testing.T) {
	srv, s := setupGitLabImportTestServer(t, true)
	ctx := context.Background()

	project := &store.Project{ID: tid("ado-imp-proj"), Name: "ADO Import", Slug: "ado-imp"}
	require.NoError(t, s.CreateProject(ctx, project))

	fake := adofake.New()
	defer fake.Close()
	srv.templateADOClient = newFakeADOClient(fake)

	const (
		shaMain = "1111111111111111111111111111111111111111"
		shaTag  = "2222222222222222222222222222222222222222"
	)

	privRepo := adofake.NewRepo("acme", "platform", "templates")
	privRepo.Private = true
	privRepo.AcceptedTokens = []string{"fake-ado-repo-pat", "fake-ado-org-pat", "fake-ado-def-pat", "fake-ado-hub-pat", "fake-ado-user-pat"}
	privRepo.Branches["main"] = shaMain
	privRepo.Branches["release/2026/q4"] = shaTag
	privRepo.Tags["v1.0.0"] = shaTag
	privRepo.AddCommit(shaMain, map[string][]byte{
		"go-svc/scion-agent.yaml": []byte("default_harness_config: claude\n"),
		"go-svc/README.md":        []byte("hello ado\n"),
		"a/scion-agent.yaml":      []byte("default_harness_config: claude\n"),
		"b/scion-agent.yaml":      []byte("default_harness_config: claude\n"),
	})
	privRepo.AddCommit(shaTag, map[string][]byte{
		"go-svc/scion-agent.yaml": []byte("default_harness_config: claude\n"),
	})
	fake.AddRepo(privRepo)

	pubRepo := adofake.NewRepo("puborg", "pubproj", "pubrepo")
	pubRepo.Private = false
	pubRepo.Branches["main"] = shaMain
	pubRepo.AddCommit(shaMain, map[string][]byte{
		"public-tmpl/scion-agent.yaml": []byte("default_harness_config: claude\n"),
	})
	fake.AddRepo(pubRepo)

	rootRepo := adofake.NewRepo("puborg", "pubproj", "rootrepo")
	rootRepo.Private = false
	rootRepo.Branches["main"] = shaMain
	rootRepo.AddCommit(shaMain, map[string][]byte{
		"scion-agent.yaml": []byte("default_harness_config: claude\n"),
	})
	fake.AddRepo(rootRepo)

	t.Run("cross-provider isolation on the wire", func(t *testing.T) {
		setSecret(t, srv, store.ScopeProject, project.ID, "GITHUB_TOKEN", "fake-gh-secret-never-sent")
		setSecret(t, srv, store.ScopeProject, project.ID, "GITLAB_TOKEN", "fake-gl-secret-never-sent")
		t.Cleanup(func() {
			deleteSecretIfPresent(t, srv, store.ScopeProject, project.ID, "GITHUB_TOKEN")
			deleteSecretIfPresent(t, srv, store.ScopeProject, project.ID, "GITLAB_TOKEN")
		})

		fake.ResetRequests()
		rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+project.ID+"/import-templates",
			ImportTemplatesRequest{SourceURL: "https://dev.azure.com/acme/platform/_git/templates?path=/go-svc&version=GBmain"})
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())

		reqs := fake.Requests()
		require.NotEmpty(t, reqs)
		for _, r := range reqs {
			assert.Empty(t, r.Authorization, "non-ADO tokens must never be sent on the wire to dev.azure.com")
		}
	})

	t.Run("project repo key imports dev.azure.com with Basic :PAT", func(t *testing.T) {
		setSecret(t, srv, store.ScopeProject, project.ID, "ADO_ACME__PLATFORM__TEMPLATES", "fake-ado-repo-pat")
		t.Cleanup(func() {
			deleteSecretIfPresent(t, srv, store.ScopeProject, project.ID, "ADO_ACME__PLATFORM__TEMPLATES")
		})

		fake.ResetRequests()
		rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+project.ID+"/import-templates",
			ImportTemplatesRequest{
				SourceURL: "https://dev.azure.com/acme/platform/_git/templates?path=/go-svc&version=GBmain",
			})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		wantAuth := scm.AzureDevOps.APIAuth("fake-ado-repo-pat")
		reqs := fake.Requests()
		require.NotEmpty(t, reqs)
		for _, r := range reqs {
			assert.Equal(t, wantAuth, r.Authorization)
		}
		tmpl, err := s.GetTemplateBySlug(ctx, "go-svc", store.TemplateScopeProject, project.ID)
		require.NoError(t, err, "?path=/go-svc must derive template name go-svc, not repo name")
		assert.Equal(t, "go-svc", tmpl.Slug)

		// Importing two distinct folders from the same repo creates two distinct templates.
		recA := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+project.ID+"/import-templates",
			ImportTemplatesRequest{SourceURL: "https://dev.azure.com/acme/platform/_git/templates?path=/a&version=GBmain"})
		require.Equal(t, http.StatusOK, recA.Code, recA.Body.String())
		recB := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+project.ID+"/import-templates",
			ImportTemplatesRequest{SourceURL: "https://dev.azure.com/acme/platform/_git/templates?path=/b&version=GBmain"})
		require.Equal(t, http.StatusOK, recB.Code, recB.Body.String())

		tmplA, err := s.GetTemplateBySlug(ctx, "a", store.TemplateScopeProject, project.ID)
		require.NoError(t, err)
		tmplB, err := s.GetTemplateBySlug(ctx, "b", store.TemplateScopeProject, project.ID)
		require.NoError(t, err)
		assert.NotEqual(t, tmplA.ID, tmplB.ID)
	})

	t.Run("project org key imports legacy visualstudio.com slashed branch", func(t *testing.T) {
		setSecret(t, srv, store.ScopeProject, project.ID, "ADO_ACME", "fake-ado-org-pat")
		t.Cleanup(func() {
			deleteSecretIfPresent(t, srv, store.ScopeProject, project.ID, "ADO_ACME")
		})

		fake.ResetRequests()
		rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+project.ID+"/import-templates",
			ImportTemplatesRequest{
				SourceURL: "https://acme.visualstudio.com/platform/_git/templates?path=/go-svc&version=GBrelease/2026/q4",
			})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		reqs := fake.Requests()
		require.NotEmpty(t, reqs)
		assert.Equal(t, scm.AzureDevOps.APIAuth("fake-ado-org-pat"), reqs[0].Authorization)
	})

	t.Run("default key imports tag and commit SHA", func(t *testing.T) {
		setSecret(t, srv, store.ScopeProject, project.ID, "AZURE_DEVOPS_EXT_PAT", "fake-ado-def-pat")
		t.Cleanup(func() {
			deleteSecretIfPresent(t, srv, store.ScopeProject, project.ID, "AZURE_DEVOPS_EXT_PAT")
		})

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+project.ID+"/import-templates",
			ImportTemplatesRequest{
				SourceURL: "https://dev.azure.com/acme/platform/_git/templates?path=/go-svc&version=GTv1.0.0",
			})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		rec2 := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+project.ID+"/import-templates",
			ImportTemplatesRequest{
				SourceURL: "https://dev.azure.com/acme/platform/_git/templates?path=/go-svc&version=GC" + shaTag,
			})
		require.Equal(t, http.StatusOK, rec2.Code, rec2.Body.String())
	})

	t.Run("hub global scope and user scope", func(t *testing.T) {
		setSecret(t, srv, store.ScopeHub, srv.HubID(), "AZURE_DEVOPS_EXT_PAT", "fake-ado-hub-pat")
		t.Cleanup(func() {
			deleteSecretIfPresent(t, srv, store.ScopeHub, srv.HubID(), "AZURE_DEVOPS_EXT_PAT")
		})

		fake.ResetRequests()
		res, err := srv.fetchRemoteForImportWithResult(ctx, store.TemplateScopeGlobal, "",
			"https://dev.azure.com/acme/platform/_git/templates?path=/go-svc&version=GBmain")
		require.NoError(t, err)
		require.NotNil(t, res)
		assert.Equal(t, shaMain, res.Commit)
		assert.Equal(t, scm.AzureDevOps.APIAuth("fake-ado-hub-pat"), fake.Requests()[0].Authorization)

		userID := tid("ado-imp-user")
		setSecret(t, srv, store.ScopeUser, userID, "ADO_ACME__PLATFORM", "fake-ado-user-pat")
		userCtx := contextWithIdentity(ctx, NewAuthenticatedUser(userID, "ado-imp@example.com", "ADO User", "member", "test"))
		fake.ResetRequests()
		res2, err := srv.fetchRemoteForImportWithResult(userCtx, store.TemplateScopeUser, userID,
			"https://dev.azure.com/acme/platform/_git/templates?path=/go-svc&version=GBmain")
		require.NoError(t, err)
		require.NotNil(t, res2)
		assert.Equal(t, scm.AzureDevOps.APIAuth("fake-ado-user-pat"), fake.Requests()[0].Authorization)
	})

	t.Run("anonymous public repo and root path fallback naming", func(t *testing.T) {
		fake.ResetRequests()
		rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+project.ID+"/import-templates",
			ImportTemplatesRequest{
				SourceURL: "https://dev.azure.com/puborg/pubproj/_git/pubrepo?path=/public-tmpl",
			})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		for _, r := range fake.Requests() {
			assert.Empty(t, r.Authorization)
		}
		pubTmpl, err := s.GetTemplateBySlug(ctx, "public-tmpl", store.TemplateScopeProject, project.ID)
		require.NoError(t, err)
		assert.Equal(t, "public-tmpl", pubTmpl.Slug)

		// ?path=/ and bare repo URL both fall back to the repository name ("rootrepo").
		recRootSlash := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+project.ID+"/import-templates",
			ImportTemplatesRequest{
				SourceURL: "https://dev.azure.com/puborg/pubproj/_git/rootrepo?path=/&version=GBmain",
			})
		require.Equal(t, http.StatusOK, recRootSlash.Code, recRootSlash.Body.String())
		rootTmpl, err := s.GetTemplateBySlug(ctx, "rootrepo", store.TemplateScopeProject, project.ID)
		require.NoError(t, err)
		assert.Equal(t, "rootrepo", rootTmpl.Slug)

		recBare := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+project.ID+"/import-templates",
			ImportTemplatesRequest{
				SourceURL: "https://dev.azure.com/puborg/pubproj/_git/rootrepo",
			})
		require.Equal(t, http.StatusOK, recBare.Code, recBare.Body.String())
	})
}

// TestSCMImport_ADO_RedirectAndErrorKinds verifies redirect auth stripping,
// non-allowlisted redirect refusal, and ADO error classification (203/HTML
// sign-in, 401, 403, 404, 429 + Retry-After) through the Hub import path.
func TestSCMImport_ADO_RedirectAndErrorKinds(t *testing.T) {
	srv, s := setupGitLabImportTestServer(t, true)
	ctx := context.Background()

	project := &store.Project{ID: tid("ado-err-proj"), Name: "ADO Err", Slug: "ado-err"}
	require.NoError(t, s.CreateProject(ctx, project))

	fake := adofake.New()
	defer fake.Close()
	srv.templateADOClient = newFakeADOClient(fake)

	const sha1 = "3333333333333333333333333333333333333333"
	repo := adofake.NewRepo("acme", "proj", "repo")
	repo.Private = true
	repo.AcceptedTokens = []string{"fake-ado-good-pat"}
	repo.ForbiddenTokens = []string{"fake-ado-forbid-pat"}
	repo.SignInOnUnauth = true
	repo.Branches["main"] = sha1
	repo.AddCommit(sha1, map[string][]byte{
		"tmpl/scion-agent.yaml": []byte("default_harness_config: claude\n"),
	})
	fake.AddRepo(repo)

	t.Run("anonymous vs configured auth failures (302, 203, 401) never contact vssps or leak URL/token", func(t *testing.T) {
		vsspsHit := false
		fake.AddHost("spsprodscus1.vssps.visualstudio.com", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			vsspsHit = true
			w.WriteHeader(http.StatusNonAuthoritativeInfo)
		}))

		modes := []struct {
			name           string
			signInOnUnauth bool
			signInStatus   int
		}{
			{name: "302 vssps sign-in redirect", signInOnUnauth: true, signInStatus: 0},
			{name: "203 HTML sign-in", signInOnUnauth: true, signInStatus: http.StatusNonAuthoritativeInfo},
			{name: "401 unauthorized", signInOnUnauth: false, signInStatus: 0},
		}

		for _, m := range modes {
			t.Run(m.name, func(t *testing.T) {
				repo.SignInOnUnauth = m.signInOnUnauth
				repo.SignInStatus = m.signInStatus
				t.Cleanup(func() {
					repo.SignInOnUnauth = true
					repo.SignInStatus = 0
				})

				// Anonymous request -> "requires authentication and no credential is configured"
				recAnon := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+project.ID+"/import-templates",
					ImportTemplatesRequest{SourceURL: "https://dev.azure.com/acme/proj/_git/repo?path=/tmpl&version=GBmain"})
				require.Equal(t, http.StatusBadRequest, recAnon.Code, recAnon.Body.String())
				assert.Contains(t, recAnon.Body.String(), "Azure DevOps requires authentication and no credential is configured for this repository")
				assert.NotContains(t, recAnon.Body.String(), "rejected the configured repository credential")
				assert.NotContains(t, recAnon.Body.String(), "could not reach")
				assert.NotContains(t, recAnon.Body.String(), "vssps")
				assert.False(t, vsspsHit, "vssps sign-in host must never be contacted")

				// Configured invalid PAT -> "rejected the configured repository credential"
				const badPAT = "fake-bad-ado-pat-secret"
				setSecret(t, srv, store.ScopeProject, project.ID, "AZURE_DEVOPS_EXT_PAT", badPAT)
				t.Cleanup(func() { deleteSecretIfPresent(t, srv, store.ScopeProject, project.ID, "AZURE_DEVOPS_EXT_PAT") })

				recCred := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+project.ID+"/import-templates",
					ImportTemplatesRequest{SourceURL: "https://dev.azure.com/acme/proj/_git/repo?path=/tmpl&version=GBmain"})
				require.Equal(t, http.StatusBadRequest, recCred.Code, recCred.Body.String())
				assert.Contains(t, recCred.Body.String(), "Azure DevOps rejected the configured repository credential")
				assert.NotContains(t, recCred.Body.String(), badPAT)
				assert.NotContains(t, recCred.Body.String(), "vssps")
				assert.False(t, vsspsHit, "vssps sign-in host must never be contacted")
			})
		}
	})

	t.Run("403 forbidden classifies cleanly", func(t *testing.T) {
		setSecret(t, srv, store.ScopeProject, project.ID, "AZURE_DEVOPS_EXT_PAT", "fake-ado-forbid-pat")
		t.Cleanup(func() { deleteSecretIfPresent(t, srv, store.ScopeProject, project.ID, "AZURE_DEVOPS_EXT_PAT") })

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+project.ID+"/import-templates",
			ImportTemplatesRequest{SourceURL: "https://dev.azure.com/acme/proj/_git/repo?path=/tmpl&version=GBmain"})
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "Azure DevOps denied access")
	})

	t.Run("429 rate limited returns 429 with Retry-After", func(t *testing.T) {
		setSecret(t, srv, store.ScopeProject, project.ID, "AZURE_DEVOPS_EXT_PAT", "fake-ado-good-pat")
		t.Cleanup(func() { deleteSecretIfPresent(t, srv, store.ScopeProject, project.ID, "AZURE_DEVOPS_EXT_PAT") })

		fake.SetOverride(func(w http.ResponseWriter, r *http.Request) bool {
			w.Header().Set("Retry-After", "42")
			w.WriteHeader(http.StatusTooManyRequests)
			return true
		})
		t.Cleanup(func() { fake.SetOverride(nil) })

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+project.ID+"/import-templates",
			ImportTemplatesRequest{SourceURL: "https://dev.azure.com/acme/proj/_git/repo?path=/tmpl&version=GBmain"})
		require.Equal(t, http.StatusTooManyRequests, rec.Code, rec.Body.String())
		assert.Equal(t, "42", rec.Header().Get("Retry-After"))
	})

	t.Run("redirect never carries Authorization", func(t *testing.T) {
		srv.templateADOClient = newFakeADOClient(fake, "cdn.ado.test")
		t.Cleanup(func() { srv.templateADOClient = newFakeADOClient(fake) })
		setSecret(t, srv, store.ScopeProject, project.ID, "AZURE_DEVOPS_EXT_PAT", "fake-ado-good-pat")
		t.Cleanup(func() { deleteSecretIfPresent(t, srv, store.ScopeProject, project.ID, "AZURE_DEVOPS_EXT_PAT") })

		cdnHit := false
		var redirAuth string
		fake.AddHost("cdn.ado.test", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			cdnHit = true
			redirAuth = r.Header.Get("Authorization")
			w.Header().Set("Content-Type", "application/octet-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(buildFakeADOTemplateZip(t, "from-cdn"))
		}))
		fake.SetOverride(func(w http.ResponseWriter, r *http.Request) bool {
			if strings.Contains(r.URL.RawQuery, "format=zip") {
				http.Redirect(w, r, "https://cdn.ado.test/download.zip", http.StatusFound)
				return true
			}
			return false
		})
		t.Cleanup(func() { fake.SetOverride(nil) })

		_, _ = srv.fetchRemoteForImport(ctx, store.TemplateScopeProject, project.ID,
			"https://dev.azure.com/acme/proj/_git/repo?path=/tmpl&version=GBmain")
		assert.True(t, cdnHit, "expected allowlisted CDN redirect target to be contacted")
		assert.Empty(t, redirAuth, "redirect hop must never receive Authorization")
	})
}

// TestSCMImport_ADO_ArchiveURLAndExperimentOff verifies that:
//   - ADO archive/zip download URLs a user pastes route to the generic archive
//     path with no token (never adofetch);
//   - with scm.multi_provider disabled, ADO URLs are refused on hosted Hubs
//     and never dispatch to adofetch even when allowlisted.
func TestSCMImport_ADO_ArchiveURLAndExperimentOff(t *testing.T) {
	srv, s := setupGitLabImportTestServer(t, true)
	ctx := context.Background()

	project := &store.Project{ID: tid("ado-arch-proj"), Name: "ADO Arch", Slug: "ado-arch"}
	require.NoError(t, s.CreateProject(ctx, project))

	fake := adofake.New()
	defer fake.Close()
	srv.templateADOClient = newFakeADOClient(fake)

	t.Run("ADO zip archive URL uses generic archive path with no token", func(t *testing.T) {
		setSecret(t, srv, store.ScopeProject, project.ID, "AZURE_DEVOPS_EXT_PAT", "fake-ado-secret-never-for-archive")
		t.Cleanup(func() { deleteSecretIfPresent(t, srv, store.ScopeProject, project.ID, "AZURE_DEVOPS_EXT_PAT") })

		var gotURL, gotAuth string
		origOverride := importDownloadOverride
		importDownloadOverride = func(ctx context.Context, rawURL, auth string) ([]byte, error) {
			gotURL = rawURL
			gotAuth = auth
			return buildFakeADOTemplateZip(t, "archive-tmpl"), nil
		}
		t.Cleanup(func() { importDownloadOverride = origOverride })

		fake.ResetRequests()
		rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+project.ID+"/import-templates",
			ImportTemplatesRequest{
				SourceURL: "https://dev.azure.com/acme/proj/releases/template.zip",
			})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Equal(t, "https://dev.azure.com/acme/proj/releases/template.zip", gotURL)
		assert.Empty(t, gotAuth, "generic archive download must not receive ADO token")
		assert.Empty(t, fake.Requests(), "adofetch must not handle generic archive URLs")

		// Case-insensitive $format=zip query URLs also stay off the adofetch path.
		for _, zipAPIURL := range []string{
			"https://dev.azure.com/acme/proj/_apis/git/repositories/repo/items?path=/&$format=zip",
			"https://dev.azure.com/acme/proj/_apis/git/repositories/repo/items?path=/&$Format=ZIP",
		} {
			assert.False(t, srv.isSCMImportURL(zipAPIURL), "isSCMImportURL(%q) must be false", zipAPIURL)
		}
	})

	t.Run("experiment off with allowlisted dev.azure.com does not dispatch to adofetch", func(t *testing.T) {
		setSCMMultiProviderExperiment(t, srv, false)
		t.Cleanup(func() { setSCMMultiProviderExperiment(t, srv, true) })

		allow, err := config.NormalizeAllowedImportSources([]string{"https://dev.azure.com/acme"})
		require.NoError(t, err)
		origAllow := srv.config.AllowedImportSources
		srv.config.AllowedImportSources = allow
		t.Cleanup(func() { srv.config.AllowedImportSources = origAllow })

		fake.ResetRequests()
		rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+project.ID+"/import-templates",
			ImportTemplatesRequest{SourceURL: "https://dev.azure.com/acme/proj/_git/repo"})
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		assert.Empty(t, fake.Requests(), "adofetch must not run while scm.multi_provider is off")
		var resp struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Equal(t, "import_failed", resp.Error.Code)
	})
}

// TestGetImportADOClient_HostedAndWorkstationTransport verifies production
// Azure DevOps client construction through getImportADOClient for both hosted
// and workstation servers: AllowedHosts == ["dev.azure.com"], NetworkVetted
// (hosted) / NetworkSystem (workstation), and non-dev.azure.com URLs refused
// with ReasonHostNotAllowed before dialing.
func TestGetImportADOClient_HostedAndWorkstationTransport(t *testing.T) {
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

			client := srv.getImportADOClient(lim)
			require.NotNil(t, client)
			assert.Equal(t, []string{"dev.azure.com"}, client.AllowedHosts())

			rfd, ok := client.Doer().(*scmfetch.RemoteFetchDoer)
			require.True(t, ok, "production ADO client must use *scmfetch.RemoteFetchDoer, got %T", client.Doer())
			require.NotNil(t, rfd.Fetcher)
			assert.Equal(t, []string{"dev.azure.com"}, rfd.Fetcher.AllowedHosts())
			assert.Equal(t, tc.wantNetwork, rfd.Fetcher.NetworkMode())
			assert.True(t, rfd.Fetcher.RedirectsDisabled(), "production ADO doer must refuse redirects")

			_, err := client.Doer().Open(context.Background(), scmfetch.Request{
				URL: "https://evil.example/org/proj/_apis/git/repositories/repo",
			})
			require.Error(t, err)
			var rfe *remotefetch.Error
			require.True(t, errors.As(err, &rfe), "expected *remotefetch.Error, got %T: %v", err, err)
			assert.Equal(t, remotefetch.ReasonHostNotAllowed, rfe.Reason)
		})
	}
}

// TestMapSCMImportError_GitHubAnonymousAuthRejectedParity pins that GitHub
// retains its exact base auth_rejected wording even for anonymous credentials,
// while non-GitHub providers (Azure DevOps, GitLab) surface the no-credential
// message when CredKind is CredAnonymous.
func TestMapSCMImportError_GitHubAnonymousAuthRejectedParity(t *testing.T) {
	ghErr := mapSCMImportError(&scmfetch.Error{
		Kind:     scmfetch.KindAuthRejected,
		Provider: scm.GitHub,
		CredKind: scmfetch.CredAnonymous,
	}, scm.GitHub)
	assert.Equal(t, "GitHub rejected the configured repository credential (it may be invalid or expired)", importFetchErrorMessage(ghErr))

	adoErr := mapSCMImportError(&scmfetch.Error{
		Kind:     scmfetch.KindAuthRejected,
		Provider: scm.AzureDevOps,
		CredKind: scmfetch.CredAnonymous,
	}, scm.AzureDevOps)
	assert.Equal(t, "Azure DevOps requires authentication and no credential is configured for this repository", importFetchErrorMessage(adoErr))
}
