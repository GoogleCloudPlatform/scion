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
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/provision"
	"github.com/GoogleCloudPlatform/scion/pkg/scm"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func scmTestRSAKeyPEM(t *testing.T) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	return string(pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(key),
	}))
}

func scmTestGitHubAppServer(t *testing.T, tok string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && r.URL.Path == "/app" {
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":          1,
				"slug":        "test-app",
				"name":        "Test App",
				"permissions": map[string]string{"contents": "write"},
			})
			return
		}
		if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/repos/") {
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"full_name": "acme/api",
				"permissions": map[string]bool{
					"pull": true,
					"push": true,
				},
			})
			return
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"token":      tok,
			"expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
		})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func setSCMMultiProviderForTest(t *testing.T, srv *Server, on bool) {
	t.Helper()
	var active []experiments.Experiment
	for _, e := range experiments.Default().All() {
		if e.Name == experiments.SCMMultiProvider {
			e.Default = on
		}
		active = append(active, e)
	}
	reg, err := experiments.NewRegistry(active, nil)
	require.NoError(t, err)
	srv.mu.Lock()
	srv.experiments = reg
	srv.mu.Unlock()
	require.Equal(t, on, srv.experimentEnabled(experiments.SCMMultiProvider))
}

func newSCMCredTestServer(t *testing.T, multiProvider bool) (*Server, store.Store) {
	t.Helper()
	srv, st := testServer(t)
	srv.SetSecretBackend(secret.NewLocalBackend(st, "test-hub-id", "test-secret"))
	setSCMMultiProviderForTest(t, srv, multiProvider)
	return srv, st
}

func putSCMSecret(t *testing.T, st store.Store, id, scope, scopeID, key, secretType, val string) {
	t.Helper()
	require.NoError(t, st.CreateSecret(context.Background(), &store.Secret{
		ID:             tid(id),
		Key:            key,
		EncryptedValue: val,
		SecretType:     secretType,
		Target:         key,
		InjectionMode:  store.InjectionModeAlways,
		Scope:          scope,
		ScopeID:        scopeID,
	}))
}

// TestResolveGitCredential_GitLabPrecedenceAndHostGitAccess verifies GitLab
// deepest-first convention key precedence (repo > subgroup > group >
// GITLAB_TOKEN > creator user GITLAB_TOKEN) and hostGitAccess clone/pull wiring.
func TestResolveGitCredential_GitLabPrecedenceAndHostGitAccess(t *testing.T) {
	ctx := context.Background()
	const remote = "gitlab.com/grp/sub/api"
	const cloneURL = "https://gitlab.com/grp/sub/api.git"

	t.Run("repo key beats subgroup, group, default, and user", func(t *testing.T) {
		srv, st := newSCMCredTestServer(t, true)
		proj := &store.Project{ID: "proj-gl-1", GitRemote: remote, CreatedBy: "creator-gl"}
		putSCMSecret(t, st, "gl-repo", store.ScopeProject, proj.ID, "GL_GRP__SUB__API", store.SecretTypeEnvironment, "fake-gl-repo")
		putSCMSecret(t, st, "gl-sub", store.ScopeProject, proj.ID, "GL_GRP__SUB", store.SecretTypeEnvironment, "fake-gl-sub")
		putSCMSecret(t, st, "gl-grp", store.ScopeProject, proj.ID, "GL_GRP", store.SecretTypeEnvironment, "fake-gl-grp")
		putSCMSecret(t, st, "gl-def", store.ScopeProject, proj.ID, "GITLAB_TOKEN", store.SecretTypeEnvironment, "fake-gl-def")
		putSCMSecret(t, st, "gl-user", store.ScopeUser, proj.CreatedBy, "GITLAB_TOKEN", store.SecretTypeEnvironment, "fake-gl-user")

		p, tok := srv.resolveGitCredential(ctx, proj)
		assert.Equal(t, scm.GitLab, p)
		assert.Equal(t, "fake-gl-repo", tok)

		hostTok, h := srv.hostGitAccess(ctx, proj, cloneURL)
		assert.Equal(t, "fake-gl-repo", hostTok)
		assert.False(t, h.NoCredentialHelpers)
	})

	t.Run("subgroup key beats group and default", func(t *testing.T) {
		srv, st := newSCMCredTestServer(t, true)
		proj := &store.Project{ID: "proj-gl-2", GitRemote: remote, CreatedBy: "creator-gl"}
		putSCMSecret(t, st, "gl-sub", store.ScopeProject, proj.ID, "GL_GRP__SUB", store.SecretTypeEnvironment, "fake-gl-sub")
		putSCMSecret(t, st, "gl-grp", store.ScopeProject, proj.ID, "GL_GRP", store.SecretTypeEnvironment, "fake-gl-grp")
		putSCMSecret(t, st, "gl-def", store.ScopeProject, proj.ID, "GITLAB_TOKEN", store.SecretTypeEnvironment, "fake-gl-def")

		p, tok := srv.resolveGitCredential(ctx, proj)
		assert.Equal(t, scm.GitLab, p)
		assert.Equal(t, "fake-gl-sub", tok)
	})

	t.Run("group key beats default", func(t *testing.T) {
		srv, st := newSCMCredTestServer(t, true)
		proj := &store.Project{ID: "proj-gl-3", GitRemote: remote, CreatedBy: "creator-gl"}
		putSCMSecret(t, st, "gl-grp", store.ScopeProject, proj.ID, "GL_GRP", store.SecretTypeEnvironment, "fake-gl-grp")
		putSCMSecret(t, st, "gl-def", store.ScopeProject, proj.ID, "GITLAB_TOKEN", store.SecretTypeEnvironment, "fake-gl-def")

		p, tok := srv.resolveGitCredential(ctx, proj)
		assert.Equal(t, scm.GitLab, p)
		assert.Equal(t, "fake-gl-grp", tok)
	})

	t.Run("project default beats user default", func(t *testing.T) {
		srv, st := newSCMCredTestServer(t, true)
		proj := &store.Project{ID: "proj-gl-4", GitRemote: remote, CreatedBy: "creator-gl"}
		putSCMSecret(t, st, "gl-def", store.ScopeProject, proj.ID, "GITLAB_TOKEN", store.SecretTypeEnvironment, "fake-gl-def")
		putSCMSecret(t, st, "gl-user", store.ScopeUser, proj.CreatedBy, "GITLAB_TOKEN", store.SecretTypeEnvironment, "fake-gl-user")

		p, tok := srv.resolveGitCredential(ctx, proj)
		assert.Equal(t, scm.GitLab, p)
		assert.Equal(t, "fake-gl-def", tok)
	})

	t.Run("creator user GITLAB_TOKEN used on matching gitlab.com host", func(t *testing.T) {
		srv, st := newSCMCredTestServer(t, true)
		proj := &store.Project{ID: "proj-gl-5", GitRemote: remote, CreatedBy: "creator-gl"}
		putSCMSecret(t, st, "gl-user", store.ScopeUser, proj.CreatedBy, "GITLAB_TOKEN", store.SecretTypeEnvironment, "fake-gl-user")

		p, tok := srv.resolveGitCredential(ctx, proj)
		assert.Equal(t, scm.GitLab, p)
		assert.Equal(t, "fake-gl-user", tok)
	})
}

// TestResolveGitCredential_AzureDevOpsAndBitbucket verifies ADO (both
// dev.azure.com and *.visualstudio.com) and Bitbucket credential resolution.
func TestResolveGitCredential_AzureDevOpsAndBitbucket(t *testing.T) {
	ctx := context.Background()

	t.Run("ADO dev.azure.com convention and default keys", func(t *testing.T) {
		srv, st := newSCMCredTestServer(t, true)
		proj := &store.Project{ID: "proj-ado-1", GitRemote: "dev.azure.com/myorg/myproj/_git/myrepo", CreatedBy: "creator-ado"}
		putSCMSecret(t, st, "ado-repo", store.ScopeProject, proj.ID, "ADO_MYORG__MYPROJ__MYREPO", store.SecretTypeEnvironment, "fake-ado-repo")
		putSCMSecret(t, st, "ado-def", store.ScopeProject, proj.ID, "AZURE_DEVOPS_EXT_PAT", store.SecretTypeEnvironment, "fake-ado-def")

		p, tok := srv.resolveGitCredential(ctx, proj)
		assert.Equal(t, scm.AzureDevOps, p)
		assert.Equal(t, "fake-ado-repo", tok)

		hTok, h := srv.hostGitAccess(ctx, proj, "https://dev.azure.com/myorg/myproj/_git/myrepo")
		assert.Equal(t, "fake-ado-repo", hTok)
		assert.Equal(t, scm.AzureDevOps, h.Provider)
		assert.False(t, h.NoCredentialHelpers)
	})

	t.Run("ADO visualstudio.com falls back to creator user AZURE_DEVOPS_EXT_PAT", func(t *testing.T) {
		srv, st := newSCMCredTestServer(t, true)
		proj := &store.Project{ID: "proj-ado-2", GitRemote: "myorg.visualstudio.com/myproj/_git/myrepo", CreatedBy: "creator-ado"}
		putSCMSecret(t, st, "ado-user", store.ScopeUser, proj.CreatedBy, "AZURE_DEVOPS_EXT_PAT", store.SecretTypeEnvironment, "fake-ado-user")

		p, tok := srv.resolveGitCredential(ctx, proj)
		assert.Equal(t, scm.AzureDevOps, p)
		assert.Equal(t, "fake-ado-user", tok)
	})

	t.Run("Bitbucket convention, default, and user fallback", func(t *testing.T) {
		srv, st := newSCMCredTestServer(t, true)
		proj := &store.Project{ID: "proj-bb-1", GitRemote: "bitbucket.org/acme-ws/my-repo", CreatedBy: "creator-bb"}
		putSCMSecret(t, st, "bb-ws", store.ScopeProject, proj.ID, "BB_ACME_WS", store.SecretTypeEnvironment, "fake-bb-ws")
		putSCMSecret(t, st, "bb-def", store.ScopeProject, proj.ID, "BITBUCKET_TOKEN", store.SecretTypeEnvironment, "fake-bb-def")

		p, tok := srv.resolveGitCredential(ctx, proj)
		assert.Equal(t, scm.Bitbucket, p)
		assert.Equal(t, "fake-bb-ws", tok)

		hTok, h := srv.hostGitAccess(ctx, proj, "https://bitbucket.org/acme-ws/my-repo.git")
		assert.Equal(t, "fake-bb-ws", hTok)
		assert.Equal(t, scm.Bitbucket, h.Provider)
		assert.False(t, h.NoCredentialHelpers)

		proj2 := &store.Project{ID: "proj-bb-2", GitRemote: "bitbucket.org/acme-ws/my-repo", CreatedBy: "creator-bb"}
		putSCMSecret(t, st, "bb-user", store.ScopeUser, proj2.CreatedBy, "BITBUCKET_TOKEN", store.SecretTypeEnvironment, "fake-bb-user")
		p, tok = srv.resolveGitCredential(ctx, proj2)
		assert.Equal(t, scm.Bitbucket, p)
		assert.Equal(t, "fake-bb-user", tok)
	})
}

// TestResolveGitCredential_CrossProviderIsolation verifies that tokens for one
// provider are never returned for another provider's remote.
func TestResolveGitCredential_CrossProviderIsolation(t *testing.T) {
	ctx := context.Background()
	srv, st := newSCMCredTestServer(t, true)

	// GitLab project holding only GitHub tokens (project + user) gets no token.
	glProj := &store.Project{ID: "proj-iso-gl", GitRemote: "gitlab.com/acme/api", CreatedBy: "user-iso"}
	putSCMSecret(t, st, "iso-gh-proj", store.ScopeProject, glProj.ID, "GITHUB_TOKEN", store.SecretTypeEnvironment, "fake-gh-proj")
	putSCMSecret(t, st, "iso-gh-conv", store.ScopeProject, glProj.ID, "GH_ACME__API", store.SecretTypeEnvironment, "fake-gh-conv")
	putSCMSecret(t, st, "iso-gh-user", store.ScopeUser, glProj.CreatedBy, "GITHUB_TOKEN", store.SecretTypeEnvironment, "fake-gh-user")

	p, tok := srv.resolveGitCredential(ctx, glProj)
	assert.Equal(t, scm.GitLab, p)
	assert.Empty(t, tok, "GitHub token must never be resolved for a GitLab remote")

	// GitHub project holding only GitLab tokens (project + user) gets no token.
	ghProj := &store.Project{ID: "proj-iso-gh", GitRemote: "github.com/acme/api", CreatedBy: "user-iso-gl"}
	putSCMSecret(t, st, "iso-gl-proj", store.ScopeProject, ghProj.ID, "GITLAB_TOKEN", store.SecretTypeEnvironment, "fake-gl-proj")
	putSCMSecret(t, st, "iso-gl-conv", store.ScopeProject, ghProj.ID, "GL_ACME__API", store.SecretTypeEnvironment, "fake-gl-conv")
	putSCMSecret(t, st, "iso-gl-user", store.ScopeUser, ghProj.CreatedBy, "GITLAB_TOKEN", store.SecretTypeEnvironment, "fake-gl-user")

	p, tok = srv.resolveGitCredential(ctx, ghProj)
	assert.Equal(t, scm.GitHub, p)
	assert.Empty(t, tok, "GitLab token must never be resolved for a GitHub remote")
}

// TestResolveGitCredential_GitHubD4bAndAppPrecedence verifies D4b
// (GH_{OWNER}__{REPO} > GH_{OWNER} > GITHUB_TOKEN) and that a GitHub App
// installation token still takes precedence #1.
func TestResolveGitCredential_GitHubD4bAndAppPrecedence(t *testing.T) {
	ctx := context.Background()
	srv, st := newSCMCredTestServer(t, true)

	proj := &store.Project{ID: "proj-gh-d4b", GitRemote: "github.com/acme/api", CreatedBy: "user-gh"}
	putSCMSecret(t, st, "gh-repo", store.ScopeProject, proj.ID, "GH_ACME__API", store.SecretTypeEnvironment, "fake-gh-repo")
	putSCMSecret(t, st, "gh-owner", store.ScopeProject, proj.ID, "GH_ACME", store.SecretTypeEnvironment, "fake-gh-owner")
	putSCMSecret(t, st, "gh-def", store.ScopeProject, proj.ID, "GITHUB_TOKEN", store.SecretTypeEnvironment, "fake-gh-def")

	// Without App installation: GH_ACME__API beats GH_ACME and GITHUB_TOKEN.
	p, tok := srv.resolveGitCredential(ctx, proj)
	assert.Equal(t, scm.GitHub, p)
	assert.Equal(t, "fake-gh-repo", tok)

	// With App installation: App token still takes precedence #1 over GH_*.
	installID := int64(9001)
	appServer := scmTestGitHubAppServer(t, "fake-app-install-tok")
	appHost := strings.TrimPrefix(appServer.URL, "http://")
	require.NoError(t, st.CreateGitHubInstallation(ctx, &store.GitHubInstallation{
		InstallationID: installID,
		AccountLogin:   "acme",
		AccountType:    "Organization",
		AppID:          1,
		Status:         store.GitHubInstallationStatusActive,
	}))
	appProj := &store.Project{
		ID:                   tid("proj-gh-app-d4b"),
		Name:                 "GH App D4b",
		Slug:                 "gh-app-d4b",
		GitRemote:            appHost + "/acme/api",
		GitHubInstallationID: &installID,
		CreatedBy:            "user-gh",
	}
	require.NoError(t, st.CreateProject(ctx, appProj))
	putSCMSecret(t, st, "gh-app-repo", store.ScopeProject, appProj.ID, "GH_ACME__API", store.SecretTypeEnvironment, "fake-gh-repo")
	putSCMSecret(t, st, "gh-app-def", store.ScopeProject, appProj.ID, "GITHUB_TOKEN", store.SecretTypeEnvironment, "fake-gh-def")
	putSCMSecret(t, st, "gh-app-creator", store.ScopeUser, appProj.CreatedBy, "GITHUB_TOKEN", store.SecretTypeEnvironment, "fake-creator-proof")
	srv.mu.Lock()
	srv.config.GitHubAppConfig = GitHubAppServerConfig{
		AppID:      1,
		PrivateKey: scmTestRSAKeyPEM(t),
		APIBaseURL: appServer.URL,
	}
	srv.mu.Unlock()

	p, tok = srv.resolveGitCredential(ctx, appProj)
	assert.Equal(t, scm.GitHub, p)
	assert.Equal(t, "fake-app-install-tok", tok, "GitHub App installation token must stay precedence #1")
}

// TestResolveGitCredential_SecretTypeFilter verifies that resolveGitCredential
// applies isProvisionCredentialSecretType (admitting environment, "", file,
// on_demand; refusing internal and unknown types).
func TestResolveGitCredential_SecretTypeFilter(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		secretType string
		want       string
	}{
		{store.SecretTypeEnvironment, "fake-tok"},
		{"", "fake-tok"},
		{store.SecretTypeFile, "fake-tok"},
		{store.SecretTypeOnDemand, "fake-tok"},
		{store.SecretTypeInternal, ""},
	} {
		t.Run("type_"+tc.secretType, func(t *testing.T) {
			srv, st := newSCMCredTestServer(t, true)
			proj := &store.Project{ID: "proj-st-" + tc.secretType, GitRemote: "gitlab.com/grp/repo"}
			putSCMSecret(t, st, "sec-st-"+tc.secretType, store.ScopeProject, proj.ID, "GITLAB_TOKEN", tc.secretType, "fake-tok")

			_, got := srv.resolveGitCredential(ctx, proj)
			assert.Equal(t, tc.want, got)
		})
	}
}

// TestResolveGitCredential_UnknownProviderReturnsNone verifies that an unknown
// host returns no provider and no token when scm.multi_provider is enabled.
func TestResolveGitCredential_UnknownProviderReturnsNone(t *testing.T) {
	ctx := context.Background()
	srv, st := newSCMCredTestServer(t, true)
	proj := &store.Project{ID: "proj-unk", GitRemote: "attacker.example/org/repo", CreatedBy: "user-unk"}
	putSCMSecret(t, st, "unk-gh", store.ScopeProject, proj.ID, "GITHUB_TOKEN", store.SecretTypeEnvironment, "fake-gh")
	putSCMSecret(t, st, "unk-gl", store.ScopeProject, proj.ID, "GITLAB_TOKEN", store.SecretTypeEnvironment, "fake-gl")
	putSCMSecret(t, st, "unk-user-gh", store.ScopeUser, proj.CreatedBy, "GITHUB_TOKEN", store.SecretTypeEnvironment, "fake-user-gh")

	p, tok := srv.resolveGitCredential(ctx, proj)
	assert.Empty(t, p)
	assert.Empty(t, tok)
}

// TestResolveGitCredential_ExperimentOffUnchanged verifies that with
// scm.multi_provider disabled, resolveGitCredential behaves byte-identically
// to pre-P6 main for every provider (including legacy project GITHUB_TOKEN on
// a GitLab remote, and ignoring GH_* / GL_* / GITLAB_TOKEN).
func TestResolveGitCredential_ExperimentOffUnchanged(t *testing.T) {
	ctx := context.Background()
	srv, st := newSCMCredTestServer(t, false)

	// GitLab remote with project GITHUB_TOKEN + GITLAB_TOKEN: legacy main returns GITHUB_TOKEN.
	glProj := &store.Project{ID: "proj-off-gl", GitRemote: "gitlab.com/grp/repo", CreatedBy: "user-off"}
	putSCMSecret(t, st, "off-gl-gh", store.ScopeProject, glProj.ID, "GITHUB_TOKEN", store.SecretTypeEnvironment, "legacy-gh-tok")
	putSCMSecret(t, st, "off-gl-gl", store.ScopeProject, glProj.ID, "GITLAB_TOKEN", store.SecretTypeEnvironment, "fake-gl-tok")
	putSCMSecret(t, st, "off-gl-conv", store.ScopeProject, glProj.ID, "GL_GRP__REPO", store.SecretTypeEnvironment, "fake-gl-conv")

	_, tok := srv.resolveGitCredential(ctx, glProj)
	assert.Equal(t, "legacy-gh-tok", tok)

	// GitLab remote with only GITLAB_TOKEN: legacy main returns "".
	glOnly := &store.Project{ID: "proj-off-gl-only", GitRemote: "gitlab.com/grp/repo"}
	putSCMSecret(t, st, "off-gl-only", store.ScopeProject, glOnly.ID, "GITLAB_TOKEN", store.SecretTypeEnvironment, "fake-gl-tok")
	_, tok = srv.resolveGitCredential(ctx, glOnly)
	assert.Empty(t, tok)

	// GitHub remote with GH_ORG__REPO + GITHUB_TOKEN: legacy main returns GITHUB_TOKEN (no D4b when off).
	ghProj := &store.Project{ID: "proj-off-gh", GitRemote: "github.com/acme/api"}
	putSCMSecret(t, st, "off-gh-conv", store.ScopeProject, ghProj.ID, "GH_ACME__API", store.SecretTypeEnvironment, "fake-gh-conv")
	putSCMSecret(t, st, "off-gh-def", store.ScopeProject, ghProj.ID, "GITHUB_TOKEN", store.SecretTypeEnvironment, "fake-gh-def")
	_, tok = srv.resolveGitCredential(ctx, ghProj)
	assert.Equal(t, "fake-gh-def", tok)
}

// TestResolveGitCredential_PersonalTokenHostGate verifies that with
// scm.multi_provider enabled, resolveGitCredential enforces
// personalTokenHostAllowedForProvider before falling back to the creator's
// user-scope default token: non-default ports, lookalike hosts, and mismatched
// GHES/github.com hosts never receive a personal token.
func TestResolveGitCredential_PersonalTokenHostGate(t *testing.T) {
	ctx := context.Background()

	cases := []struct {
		name      string
		apiBase   string
		remote    string
		userKey   string
		userVal   string
		wantProv  scm.Provider
		wantToken string
	}{
		{
			name:      "gitlab default host accepts creator GITLAB_TOKEN",
			remote:    "https://gitlab.com/grp/api.git",
			userKey:   "GITLAB_TOKEN",
			userVal:   "fake-gl-user",
			wantProv:  scm.GitLab,
			wantToken: "fake-gl-user",
		},
		{
			name:      "gitlab non-default port refuses creator GITLAB_TOKEN",
			remote:    "https://gitlab.com:8443/grp/api.git",
			userKey:   "GITLAB_TOKEN",
			userVal:   "fake-gl-user",
			wantProv:  scm.GitLab,
			wantToken: "",
		},
		{
			name:      "gitlab lookalike host refuses creator GITLAB_TOKEN",
			remote:    "https://gitlab.com.evil.com/grp/api.git",
			userKey:   "GITLAB_TOKEN",
			userVal:   "fake-gl-user",
			wantProv:  "",
			wantToken: "",
		},
		{
			name:      "ado non-default port refuses creator AZURE_DEVOPS_EXT_PAT",
			remote:    "https://dev.azure.com:8443/org/proj/_git/repo",
			userKey:   "AZURE_DEVOPS_EXT_PAT",
			userVal:   "fake-ado-user",
			wantProv:  scm.AzureDevOps,
			wantToken: "",
		},
		{
			name:      "bitbucket non-default port refuses creator BITBUCKET_TOKEN",
			remote:    "https://bitbucket.org:8443/ws/repo.git",
			userKey:   "BITBUCKET_TOKEN",
			userVal:   "fake-bb-user",
			wantProv:  scm.Bitbucket,
			wantToken: "",
		},
		{
			name:      "GHES hub refuses creator GITHUB_TOKEN for github.com remote",
			apiBase:   "https://ghe.example.com/api/v3",
			remote:    "https://github.com/acme/api.git",
			userKey:   "GITHUB_TOKEN",
			userVal:   "fake-gh-user",
			wantProv:  scm.GitHub,
			wantToken: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, st := newSCMCredTestServer(t, true)
			if tc.apiBase != "" {
				srv.mu.Lock()
				srv.config.GitHubAppConfig.APIBaseURL = tc.apiBase
				srv.mu.Unlock()
			}
			proj := &store.Project{
				ID:        tid("host-gate-proj"),
				GitRemote: tc.remote,
				CreatedBy: "creator-host-gate",
			}
			putSCMSecret(t, st, "host-gate-sec", store.ScopeUser, proj.CreatedBy, tc.userKey, store.SecretTypeEnvironment, tc.userVal)

			prov, tok := srv.resolveGitCredential(ctx, proj)
			assert.Equal(t, tc.wantProv, prov)
			assert.Equal(t, tc.wantToken, tok)
		})
	}
}

// --- In-container dispatch parity with main (host-only P6-core) ---

type scmContainerDispatchSnapshot struct {
	createEnv         map[string]string
	createSecrets     []ResolvedSecret
	createTokenRemote string
	startEnv          map[string]string
	startSecrets      []ResolvedSecret
	startTokenRemote  string
}

func runSCMContainerDispatch(
	t *testing.T,
	gitRemote string,
	multiProvider bool,
	projectSecrets map[string]string,
	userSecrets map[string]string,
) scmContainerDispatchSnapshot {
	t.Helper()
	ctx := context.Background()
	srv, st := newSCMCredTestServer(t, multiProvider)

	projID := tid("incontainer-proj")
	brokerID := tid("incontainer-broker")
	ownerID := DevUserID

	proj := &store.Project{
		ID:        projID,
		Name:      "In-Container Parity Project",
		Slug:      "incontainer-parity",
		GitRemote: gitRemote,
		CreatedBy: ownerID,
	}
	require.NoError(t, st.CreateProject(ctx, proj))
	require.NoError(t, st.CreateRuntimeBroker(ctx, &store.RuntimeBroker{
		ID:           brokerID,
		Name:         "test-parity-broker",
		Slug:         "test-parity-broker",
		Endpoint:     "http://localhost:9800",
		Status:       store.BrokerStatusOnline,
		Capabilities: &store.BrokerCapabilities{},
	}))

	for k, v := range projectSecrets {
		putSCMSecret(t, st, "psec-"+k, store.ScopeProject, projID, k, store.SecretTypeEnvironment, v)
	}
	for k, v := range userSecrets {
		putSCMSecret(t, st, "usec-"+k, store.ScopeUser, ownerID, k, store.SecretTypeEnvironment, v)
	}

	cloneURL := "https://" + gitRemote + ".git"
	agent := &store.Agent{
		ID:              tid("incontainer-agent"),
		Slug:            "parity-agent",
		Name:            "parity-agent",
		ProjectID:       projID,
		OwnerID:         ownerID,
		CreatedBy:       ownerID,
		Ancestry:        []string{ownerID},
		RuntimeBrokerID: brokerID,
		Phase:           "created",
		AppliedConfig: &store.AgentAppliedConfig{
			HarnessConfig: "claude",
			GitClone:      &api.GitCloneConfig{URL: cloneURL},
		},
	}
	require.NoError(t, st.CreateAgent(ctx, agent))

	client := &mockRuntimeBrokerClient{}
	d := srv.CreateAuthenticatedDispatcher()
	d.client = client

	_, err := d.DispatchAgentCreate(ctx, agent)
	require.NoError(t, err)
	require.NotNil(t, client.lastCreateReq)
	require.NotNil(t, client.lastCreateReq.Config)
	require.NotNil(t, client.lastCreateReq.Config.GitClone)

	require.NoError(t, d.DispatchAgentStart(ctx, agent, "hello", false))
	require.NotNil(t, client.lastStartExtras.Workspace.GitClone)

	return scmContainerDispatchSnapshot{
		createEnv:         client.lastCreateReq.ResolvedEnv,
		createSecrets:     client.lastCreateReq.ResolvedSecrets,
		createTokenRemote: client.lastCreateReq.Config.GitClone.TokenRemote,
		startEnv:          client.lastResolvedEnv,
		startSecrets:      client.lastStartResolvedSecrets,
		startTokenRemote:  client.lastStartExtras.Workspace.GitClone.TokenRemote,
	}
}

// TestDispatch_InContainerUnchangedForNonGitHubProviders verifies that in-container
// agent delivery is completely unchanged from main for GitLab, Azure DevOps, and
// Bitbucket projects, both with scm.multi_provider off and on:
//   - Bitbucket launches are not refused.
//   - Provider-specific secrets (GL_*, GITLAB_TOKEN, ADO_*, AZURE_DEVOPS_EXT_PAT,
//     BB_*, BITBUCKET_TOKEN) are never aliased into GITHUB_TOKEN.
//   - ResolvedEnv, ResolvedSecrets, and TokenRemote match main's exact behavior
//     (withholding TokenRemote when GITHUB_TOKEN is a personal user token on a
//     non-GitHub host, and keeping TokenRemote when GITHUB_TOKEN is project-scoped)
//     identically with the experiment off and on.
func TestDispatch_InContainerUnchangedForNonGitHubProviders(t *testing.T) {
	providers := []struct {
		name           string
		remote         string
		projectSecrets map[string]string
		userSecrets    map[string]string
	}{
		{
			name:   "GitLab",
			remote: "gitlab.com/grp/sub/api",
			projectSecrets: map[string]string{
				"GL_GRP__SUB__API": "fake-gl-repo",
				"GITLAB_TOKEN":     "fake-gl-def",
			},
			userSecrets: map[string]string{
				"GITLAB_TOKEN": "fake-gl-user",
				"GITHUB_TOKEN": "fake-gh-personal",
			},
		},
		{
			name:   "AzureDevOps",
			remote: "dev.azure.com/myorg/myproj/_git/myrepo",
			projectSecrets: map[string]string{
				"ADO_MYORG__MYPROJ__MYREPO": "fake-ado-repo",
				"AZURE_DEVOPS_EXT_PAT":      "fake-ado-def",
			},
			userSecrets: map[string]string{
				"AZURE_DEVOPS_EXT_PAT": "fake-ado-user",
				"GITHUB_TOKEN":         "fake-gh-personal",
			},
		},
		{
			name:   "Bitbucket",
			remote: "bitbucket.org/myws/myrepo",
			projectSecrets: map[string]string{
				"BB_MYWS__MYREPO": "fake-bb-repo",
				"BITBUCKET_TOKEN": "fake-bb-def",
			},
			userSecrets: map[string]string{
				"BITBUCKET_TOKEN": "fake-bb-user",
				"GITHUB_TOKEN":    "fake-gh-personal",
			},
		},
	}

	normalizeEnv := func(env map[string]string) map[string]string {
		out := make(map[string]string, len(env))
		for k, v := range env {
			if k == "SCION_AUTH_TOKEN" && v != "" {
				out[k] = "<jwt>"
				continue
			}
			out[k] = v
		}
		return out
	}

	for _, tc := range providers {
		t.Run(tc.name+"/personal_GITHUB_TOKEN_withheld_same_as_main", func(t *testing.T) {
			off := runSCMContainerDispatch(t, tc.remote, false, tc.projectSecrets, tc.userSecrets)
			on := runSCMContainerDispatch(t, tc.remote, true, tc.projectSecrets, tc.userSecrets)

			assert.Equal(t, normalizeEnv(off.createEnv), normalizeEnv(on.createEnv), "Create ResolvedEnv must be identical with experiment on vs off")
			assert.ElementsMatch(t, off.createSecrets, on.createSecrets, "Create ResolvedSecrets must be identical with experiment on vs off")
			assert.Equal(t, off.createTokenRemote, on.createTokenRemote, "Create TokenRemote must be identical with experiment on vs off")
			assert.Equal(t, normalizeEnv(off.startEnv), normalizeEnv(on.startEnv), "Start ResolvedEnv must be identical with experiment on vs off")
			assert.ElementsMatch(t, off.startSecrets, on.startSecrets, "Start ResolvedSecrets must be identical with experiment on vs off")
			assert.Equal(t, off.startTokenRemote, on.startTokenRemote, "Start TokenRemote must be identical with experiment on vs off")

			// Exact main semantics: personal GITHUB_TOKEN is not offered to non-GitHub hosts,
			// and provider tokens are never written into GITHUB_TOKEN.
			assert.Empty(t, on.createEnv["GITHUB_TOKEN"])
			assert.Empty(t, on.startEnv["GITHUB_TOKEN"])
			assert.Empty(t, on.createTokenRemote)
			assert.Empty(t, on.startTokenRemote)
		})

		t.Run(tc.name+"/project_GITHUB_TOKEN_same_as_main", func(t *testing.T) {
			projSecrets := make(map[string]string, len(tc.projectSecrets)+1)
			for k, v := range tc.projectSecrets {
				projSecrets[k] = v
			}
			projSecrets["GITHUB_TOKEN"] = "fake-proj-gh-tok"

			off := runSCMContainerDispatch(t, tc.remote, false, projSecrets, nil)
			on := runSCMContainerDispatch(t, tc.remote, true, projSecrets, nil)

			assert.Equal(t, normalizeEnv(off.createEnv), normalizeEnv(on.createEnv), "Create ResolvedEnv must be identical with experiment on vs off")
			assert.ElementsMatch(t, off.createSecrets, on.createSecrets, "Create ResolvedSecrets must be identical with experiment on vs off")
			assert.Equal(t, off.createTokenRemote, on.createTokenRemote, "Create TokenRemote must be identical with experiment on vs off")
			assert.Equal(t, normalizeEnv(off.startEnv), normalizeEnv(on.startEnv), "Start ResolvedEnv must be identical with experiment on vs off")
			assert.ElementsMatch(t, off.startSecrets, on.startSecrets, "Start ResolvedSecrets must be identical with experiment on vs off")
			assert.Equal(t, off.startTokenRemote, on.startTokenRemote, "Start TokenRemote must be identical with experiment on vs off")

			// Exact main semantics: project-scoped GITHUB_TOKEN keeps TokenRemote.
			assert.Equal(t, tc.remote, on.createTokenRemote)
			assert.Equal(t, tc.remote, on.startTokenRemote)
		})
	}
}

// TestResolveHostGitAccess_GitLabSSHAndHTTPSNeverCross enforces D11 across
// P6-core (per-provider HTTPS tokens) and P7a (project-scoped SSH keys):
//   - An SSH gitlab.com remote never receives the project's GitLab HTTPS token
//     or provider, and receives only the project SSH identity.
//   - An HTTPS gitlab.com remote receives the project's GitLab HTTPS token and
//     provider, and never receives the project SSH identity.
func TestResolveHostGitAccess_GitLabSSHAndHTTPSNeverCross(t *testing.T) {
	ctx := context.Background()
	srv, st := testServer(t)
	srv.SetSecretBackend(secret.NewLocalBackend(st, "test-hub-id", "test-secret"))

	// Enable both scm.multi_provider and git.project_ssh_key.
	var active []experiments.Experiment
	for _, e := range experiments.Default().All() {
		if e.Name == experiments.SCMMultiProvider || e.Name == experiments.ProjectSSHKey {
			e.Default = true
		}
		active = append(active, e)
	}
	reg, err := experiments.NewRegistry(active, nil)
	require.NoError(t, err)
	srv.mu.Lock()
	srv.experiments = reg
	srv.mu.Unlock()

	proj := &store.Project{
		ID:        tid("gl-d11-proj"),
		Name:      "GitLab D11",
		Slug:      "gitlab-d11",
		GitRemote: "git@gitlab.com:grp/repo.git",
		CreatedBy: DevUserID,
	}
	require.NoError(t, st.CreateProject(ctx, proj))

	// Store both a project GitLab HTTPS token and a project SSH key.
	putSCMSecret(t, st, "gl-d11-tok", store.ScopeProject, proj.ID, "GITLAB_TOKEN", store.SecretTypeEnvironment, "fake-gl-https-tok")
	rec := doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+proj.ID+"/git/ssh-key", map[string]any{
		"generate":         true,
		"expected_version": 0,
	})
	require.Equal(t, http.StatusCreated, rec.Code, "PUT ssh-key: %s", rec.Body.String())

	t.Run("ssh gitlab.com remote gets SSH identity only, never HTTPS token or provider", func(t *testing.T) {
		sshURL := "git@gitlab.com:grp/repo.git"
		require.NoError(t, srv.refuseSSHCloneURL(ctx, proj, sshURL))
		tok, hardening, err := srv.resolveHostGitAccess(ctx, proj, sshURL)
		require.NoError(t, err)
		assert.Empty(t, tok, "SSH remote must never receive an HTTPS token")
		assert.Empty(t, hardening.Provider, "SSH remote must not set an HTTPS provider")
		assert.True(t, hardening.NoCredentialHelpers)
		require.NotNil(t, hardening.SSHIdentity, "SSH remote must receive the project SSH identity")
	})

	t.Run("https gitlab.com remote gets GitLab token and provider, never SSH identity", func(t *testing.T) {
		httpsURL := "https://gitlab.com/grp/repo.git"
		proj.GitRemote = httpsURL
		require.NoError(t, st.UpdateProject(ctx, proj))

		require.NoError(t, srv.refuseSSHCloneURL(ctx, proj, httpsURL))
		tok, hardening, err := srv.resolveHostGitAccess(ctx, proj, httpsURL)
		require.NoError(t, err)
		assert.Equal(t, "fake-gl-https-tok", tok)
		assert.Equal(t, scm.GitLab, hardening.Provider)
		assert.Nil(t, hardening.SSHIdentity, "HTTPS remote must never receive an SSH identity")
	})
}

// TestProvisionSharedWorkspace_CloneProviderReachesProvisioner verifies that
// provisionSharedWorkspace forwards the resolved scm.Provider through
// provisioner.SharedWorkspace.CloneProvider into provision.ProvisionInput, so
// Azure DevOps (pat) and Bitbucket (x-token-auth) cannot silently regress to
// oauth2 on Hub shared-workspace provisioning.
func TestProvisionSharedWorkspace_CloneProviderReachesProvisioner(t *testing.T) {
	ctx := context.Background()

	cases := []struct {
		name          string
		multiProvider bool
		remote        string
		cloneURL      string
		secretKey     string
		secretVal     string
		wantProvider  scm.Provider
		wantToken     string
	}{
		{
			name:          "bitbucket experiment on forwards Bitbucket",
			multiProvider: true,
			remote:        "bitbucket.org/ws/repo",
			cloneURL:      "https://bitbucket.org/ws/repo.git",
			secretKey:     "BITBUCKET_TOKEN",
			secretVal:     "fake-bb-tok",
			wantProvider:  scm.Bitbucket,
			wantToken:     "fake-bb-tok",
		},
		{
			name:          "azuredevops experiment on forwards AzureDevOps",
			multiProvider: true,
			remote:        "dev.azure.com/org/proj/_git/repo",
			cloneURL:      "https://dev.azure.com/org/proj/_git/repo",
			secretKey:     "AZURE_DEVOPS_EXT_PAT",
			secretVal:     "fake-ado-tok",
			wantProvider:  scm.AzureDevOps,
			wantToken:     "fake-ado-tok",
		},
		{
			name:          "gitlab experiment on forwards GitLab",
			multiProvider: true,
			remote:        "gitlab.com/grp/repo",
			cloneURL:      "https://gitlab.com/grp/repo.git",
			secretKey:     "GITLAB_TOKEN",
			secretVal:     "fake-gl-tok",
			wantProvider:  scm.GitLab,
			wantToken:     "fake-gl-tok",
		},
		{
			name:          "experiment off stays GitHub oauth2",
			multiProvider: false,
			remote:        "bitbucket.org/ws/repo",
			cloneURL:      "https://bitbucket.org/ws/repo.git",
			secretKey:     "GITHUB_TOKEN",
			secretVal:     "legacy-gh-tok",
			wantProvider:  scm.GitHub,
			wantToken:     "legacy-gh-tok",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newWorkspaceLayoutFixture(t)
			f.useNFS()
			f.srv.SetSecretBackend(secret.NewLocalBackend(f.s, "test-hub-id", "test-secret"))
			setSCMMultiProviderForTest(t, f.srv, tc.multiProvider)

			var got []provision.ProvisionInput
			orig := provisionSharedClone
			provisionSharedClone = func(in provision.ProvisionInput) error {
				got = append(got, in)
				return nil
			}
			t.Cleanup(func() { provisionSharedClone = orig })

			proj := &store.Project{
				ID:            tid("prov-sink-" + tc.name),
				Name:          "Provision Sink " + tc.name,
				Slug:          "prov-sink",
				GitRemote:     tc.remote,
				WorkspaceMode: store.WorkspaceModeShared,
				CreatedBy:     DevUserID,
				Labels: map[string]string{
					store.LabelCloneURL:      tc.cloneURL,
					store.LabelDefaultBranch: "main",
				},
			}
			require.NoError(t, f.s.CreateProject(ctx, proj))
			putSCMSecret(t, f.s, "prov-sec-"+tc.name, store.ScopeProject, proj.ID, tc.secretKey, store.SecretTypeEnvironment, tc.secretVal)

			require.NoError(t, f.srv.provisionSharedWorkspace(ctx, proj))
			require.Len(t, got, 1, "expected exactly one ProvisionShared call")
			assert.Equal(t, tc.wantProvider, got[0].CloneProvider)
			assert.Equal(t, tc.wantToken, got[0].CloneToken)
		})
	}
}

// TestRefuseSSHCloneURL_NonGitHubHTTPSTokenMessage verifies that with
// scm.multi_provider enabled, refuseSSHCloneURL detects a non-GitHub
// provider's HTTPS token and selects the HTTPS-only token message rather than
// the no-key / no-token message.
func TestRefuseSSHCloneURL_NonGitHubHTTPSTokenMessage(t *testing.T) {
	ctx := context.Background()

	setExps := func(t *testing.T, srv *Server, multiProvider, sshKey bool) {
		t.Helper()
		var active []experiments.Experiment
		for _, e := range experiments.Default().All() {
			if e.Name == experiments.SCMMultiProvider {
				e.Default = multiProvider
			}
			if e.Name == experiments.ProjectSSHKey {
				e.Default = sshKey
			}
			active = append(active, e)
		}
		reg, err := experiments.NewRegistry(active, nil)
		require.NoError(t, err)
		srv.mu.Lock()
		srv.experiments = reg
		srv.mu.Unlock()
	}

	t.Run("ssh_key on: GitLab HTTPS token without SSH key returns errSSHCloneURLProjectTokenHTTPSOnly", func(t *testing.T) {
		srv, st := testServer(t)
		srv.SetSecretBackend(secret.NewLocalBackend(st, "test-hub-id", "test-secret"))
		setExps(t, srv, true, true)

		proj := &store.Project{
			ID:        tid("ssh-msg-gl"),
			Name:      "GitLab SSH Msg",
			Slug:      "gitlab-ssh-msg",
			GitRemote: "git@gitlab.com:grp/repo.git",
			CreatedBy: DevUserID,
		}
		require.NoError(t, st.CreateProject(ctx, proj))
		putSCMSecret(t, st, "ssh-msg-gl-tok", store.ScopeProject, proj.ID, "GITLAB_TOKEN", store.SecretTypeEnvironment, "fake-gl-tok")

		err := srv.refuseSSHCloneURL(ctx, proj, "git@gitlab.com:grp/repo.git")
		require.Error(t, err)
		assert.True(t, errors.Is(err, errSSHCloneURLProjectTokenHTTPSOnly), "got %v, want errSSHCloneURLProjectTokenHTTPSOnly", err)
	})

	t.Run("ssh_key on: Bitbucket HTTPS token without SSH key returns errSSHCloneURLProjectTokenHTTPSOnly", func(t *testing.T) {
		srv, st := testServer(t)
		srv.SetSecretBackend(secret.NewLocalBackend(st, "test-hub-id", "test-secret"))
		setExps(t, srv, true, true)

		proj := &store.Project{
			ID:        tid("ssh-msg-bb"),
			Name:      "Bitbucket SSH Msg",
			Slug:      "bitbucket-ssh-msg",
			GitRemote: "git@bitbucket.org:ws/repo.git",
			CreatedBy: DevUserID,
		}
		require.NoError(t, st.CreateProject(ctx, proj))
		putSCMSecret(t, st, "ssh-msg-bb-tok", store.ScopeProject, proj.ID, "BITBUCKET_TOKEN", store.SecretTypeEnvironment, "fake-bb-tok")

		err := srv.refuseSSHCloneURL(ctx, proj, "git@bitbucket.org:ws/repo.git")
		require.Error(t, err)
		assert.True(t, errors.Is(err, errSSHCloneURLProjectTokenHTTPSOnly), "got %v, want errSSHCloneURLProjectTokenHTTPSOnly", err)
	})

	t.Run("ssh_key on: GitLab with no token and no SSH key returns errSSHCloneURLNoKey", func(t *testing.T) {
		srv, st := testServer(t)
		srv.SetSecretBackend(secret.NewLocalBackend(st, "test-hub-id", "test-secret"))
		setExps(t, srv, true, true)

		proj := &store.Project{
			ID:        tid("ssh-msg-gl-none"),
			Name:      "GitLab SSH Msg None",
			Slug:      "gitlab-ssh-msg-none",
			GitRemote: "git@gitlab.com:grp/repo.git",
			CreatedBy: DevUserID,
		}
		require.NoError(t, st.CreateProject(ctx, proj))

		err := srv.refuseSSHCloneURL(ctx, proj, "git@gitlab.com:grp/repo.git")
		require.Error(t, err)
		assert.True(t, errors.Is(err, errSSHCloneURLNoKey), "got %v, want errSSHCloneURLNoKey", err)
	})

	t.Run("ssh_key off: GitLab HTTPS token selects hasToken=true message", func(t *testing.T) {
		srv, st := testServer(t)
		srv.SetSecretBackend(secret.NewLocalBackend(st, "test-hub-id", "test-secret"))
		setExps(t, srv, true, false)

		proj := &store.Project{
			ID:        tid("ssh-msg-gl-off"),
			Name:      "GitLab SSH Msg Off",
			Slug:      "gitlab-ssh-msg-off",
			GitRemote: "git@gitlab.com:grp/repo.git",
			CreatedBy: DevUserID,
		}
		require.NoError(t, st.CreateProject(ctx, proj))
		putSCMSecret(t, st, "ssh-msg-gl-off-tok", store.ScopeProject, proj.ID, "GITLAB_TOKEN", store.SecretTypeEnvironment, "fake-gl-tok")

		const sshURL = "git@gitlab.com:grp/repo.git"
		err := srv.refuseSSHCloneURL(ctx, proj, sshURL)
		require.Error(t, err)
		assert.Equal(t, sshCloneURLRefused(sshURL, true).Error(), err.Error())
	})
}
