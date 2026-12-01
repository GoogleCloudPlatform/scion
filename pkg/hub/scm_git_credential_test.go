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
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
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

type scmFakeGitHubAppMinter struct {
	token string
}

func (m *scmFakeGitHubAppMinter) MintGitHubAppTokenForProject(_ context.Context, _ *store.Project) (string, string, error) {
	return m.token, time.Now().Add(time.Hour).UTC().Format(time.RFC3339), nil
}

func (m *scmFakeGitHubAppMinter) AuthorizeGitHubTokenSourceProject(_ context.Context, _ *store.Agent, _ *store.Project) error {
	return nil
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

// --- Agent dispatch + in-container git credential delivery matrix ---

type scmDispatchFixture struct {
	st      store.Store
	client  *mockRuntimeBrokerClient
	d       *HTTPAgentDispatcher
	minter  *scmFakeGitHubAppMinter
	project *store.Project
	agent   *store.Agent
}

type scmDispatchOpts struct {
	gitRemote      string
	multiProvider  bool
	noAuth         bool
	installation   bool
	rootMemberNone bool
	noEdge         bool
	projectSecrets map[string]string
	userSecrets    map[string]string
}

func newSCMDispatchFixture(t *testing.T, o scmDispatchOpts) *scmDispatchFixture {
	t.Helper()
	ctx := context.Background()
	gf := newGoldenFixture(t)
	st := gf.store

	ownerID := gf.projectOwnerID
	if o.rootMemberNone {
		ownerID = gf.memberNoneID
	}
	projID := gf.projectAlpha.ID
	brokerID := tid("scm-dispatch-broker")

	project, err := st.GetProject(ctx, projID)
	require.NoError(t, err)
	project.GitRemote = o.gitRemote
	if o.installation {
		installID := int64(5150)
		require.NoError(t, st.CreateGitHubInstallation(ctx, &store.GitHubInstallation{
			InstallationID: installID,
			AccountLogin:   "acme",
			AccountType:    "Organization",
			AppID:          1,
			Status:         store.GitHubInstallationStatusActive,
		}))
		project.GitHubInstallationID = &installID
	}
	require.NoError(t, st.UpdateProject(ctx, project))

	require.NoError(t, st.CreateRuntimeBroker(ctx, &store.RuntimeBroker{
		ID:           brokerID,
		Name:         "test-scm-broker",
		Slug:         "test-scm-broker",
		Endpoint:     "http://localhost:9800",
		Status:       store.BrokerStatusOnline,
		Capabilities: &store.BrokerCapabilities{},
	}))

	for k, v := range o.projectSecrets {
		putSCMSecret(t, st, "psec-"+k, store.ScopeProject, projID, k, store.SecretTypeEnvironment, v)
	}
	for k, v := range o.userSecrets {
		putSCMSecret(t, st, "usec-"+k, store.ScopeUser, ownerID, k, store.SecretTypeEnvironment, v)
	}

	cloneURL := "https://" + o.gitRemote + ".git"
	applied := &store.AgentAppliedConfig{
		HarnessConfig: "claude",
		GitClone:      &api.GitCloneConfig{URL: cloneURL},
		NoAuth:        o.noAuth,
	}
	agentID := tid("scm-dispatch-agent")
	agent := &store.Agent{
		ID:              agentID,
		Slug:            "scm-agent",
		Name:            "scm-agent",
		ProjectID:       projID,
		OwnerID:         ownerID,
		CreatedBy:       ownerID,
		Ancestry:        []string{ownerID},
		RuntimeBrokerID: brokerID,
		Phase:           "created",
		AppliedConfig:   applied,
	}
	require.NoError(t, st.CreateAgent(ctx, agent))
	if !o.noEdge {
		hdEdge(t, st, store.DelegationPrincipalUser, ownerID, agentID, projID, nil)
	}

	client := &mockRuntimeBrokerClient{}
	d := NewHTTPAgentDispatcherWithClient(st, client, false, slog.Default())
	d.SetAuthzService(gf.authz)
	d.SetHubID("test-hub-id")
	d.SetSecretBackend(secret.NewLocalBackend(st, "test-hub-id", "test-secret"))
	d.SetSCMMultiProviderEnabledProvider(func() bool { return o.multiProvider })

	var minter *scmFakeGitHubAppMinter
	if o.installation {
		minter = &scmFakeGitHubAppMinter{token: "fake-app-dispatch-token"}
		d.SetGitHubAppMinter(minter)
	}

	return &scmDispatchFixture{
		st:      st,
		client:  client,
		d:       d,
		minter:  minter,
		project: project,
		agent:   agent,
	}
}

// TestDeliverSCMGitToken_DeliveryMatrix verifies P6-core in-container token
// delivery across Create and Start:
//   - GitLab and ADO tokens are resolved exclusively from their own provider's
//     keys and delivered under GITHUB_TOKEN (existing oauth2 helper path),
//     scoped to the bound TokenRemote.
//   - Cross-provider isolation: GitLab/ADO projects with only GITHUB_TOKEN
//     withhold TokenRemote so GITHUB_TOKEN is never offered to gitlab.com or
//     dev.azure.com; noAuth also strips pre-populated GITHUB_TOKEN.
//   - Bitbucket is refused with LaunchCodeGitProviderUnsupported across all
//     five dispatch operations.
//   - D4b GH_* beats GITHUB_TOKEN; GitHub App token beats GH_*.
//   - Unknown provider withholds TokenRemote.
//   - Experiment off: Bitbucket is not refused and all providers remain
//     byte-identical to main.
func TestDeliverSCMGitToken_DeliveryMatrix(t *testing.T) {
	ctx := context.Background()

	t.Run("GitLab convention key delivered under GITHUB_TOKEN on Create and Start", func(t *testing.T) {
		f := newSCMDispatchFixture(t, scmDispatchOpts{
			gitRemote:      "gitlab.com/grp/sub/api",
			multiProvider:  true,
			projectSecrets: map[string]string{"GL_GRP__SUB__API": "fake-gl-repo", "GITLAB_TOKEN": "fake-gl-def", "GITHUB_TOKEN": "fake-gh-other"},
		})
		_, err := f.d.DispatchAgentCreate(ctx, f.agent)
		require.NoError(t, err)
		require.NotNil(t, f.client.lastCreateReq)
		assert.Equal(t, "fake-gl-repo", f.client.lastCreateReq.ResolvedEnv["GITHUB_TOKEN"])
		assert.Equal(t, "gitlab.com/grp/sub/api", f.client.lastCreateReq.Config.GitClone.TokenRemote)

		require.NoError(t, f.d.DispatchAgentStart(ctx, f.agent, "hi", false))
		assert.Equal(t, "fake-gl-repo", f.client.lastResolvedEnv["GITHUB_TOKEN"])
		assert.Equal(t, "gitlab.com/grp/sub/api", f.client.lastStartExtras.Workspace.GitClone.TokenRemote)
	})

	t.Run("ADO project convention key and user default key delivered under GITHUB_TOKEN", func(t *testing.T) {
		adoProj := newSCMDispatchFixture(t, scmDispatchOpts{
			gitRemote:      "dev.azure.com/org/proj/_git/repo",
			multiProvider:  true,
			projectSecrets: map[string]string{"ADO_ORG__PROJ": "fake-ado-proj", "GITHUB_TOKEN": "fake-gh-other"},
		})
		_, err := adoProj.d.DispatchAgentCreate(ctx, adoProj.agent)
		require.NoError(t, err)
		assert.Equal(t, "fake-ado-proj", adoProj.client.lastCreateReq.ResolvedEnv["GITHUB_TOKEN"])
		assert.Equal(t, "dev.azure.com/org/proj/_git/repo", adoProj.client.lastCreateReq.Config.GitClone.TokenRemote)

		adoUser := newSCMDispatchFixture(t, scmDispatchOpts{
			gitRemote:     "dev.azure.com/org/proj/_git/repo",
			multiProvider: true,
			userSecrets:   map[string]string{"AZURE_DEVOPS_EXT_PAT": "fake-ado-user"},
		})
		_, err = adoUser.d.DispatchAgentCreate(ctx, adoUser.agent)
		require.NoError(t, err)
		assert.Equal(t, "fake-ado-user", adoUser.client.lastCreateReq.ResolvedEnv["GITHUB_TOKEN"])
		assert.Equal(t, "dev.azure.com/org/proj/_git/repo", adoUser.client.lastCreateReq.Config.GitClone.TokenRemote)
	})

	t.Run("cross-provider isolation: GitLab and ADO with only GITHUB_TOKEN withhold TokenRemote", func(t *testing.T) {
		for _, remote := range []string{"gitlab.com/grp/api", "dev.azure.com/org/proj/_git/repo"} {
			t.Run(remote, func(t *testing.T) {
				fx := newSCMDispatchFixture(t, scmDispatchOpts{
					gitRemote:      remote,
					multiProvider:  true,
					projectSecrets: map[string]string{"GITHUB_TOKEN": "unrelated-gh-pat"},
				})
				_, err := fx.d.DispatchAgentCreate(ctx, fx.agent)
				require.NoError(t, err)
				assert.Empty(t, fx.client.lastCreateReq.Config.GitClone.TokenRemote,
					"TokenRemote must be withheld when no token for %s was resolved", remote)
			})
		}
	})

	t.Run("Bitbucket refused with git_provider_unsupported across all dispatch ops", func(t *testing.T) {
		bb := newSCMDispatchFixture(t, scmDispatchOpts{
			gitRemote:      "bitbucket.org/ws/repo",
			multiProvider:  true,
			projectSecrets: map[string]string{"BITBUCKET_TOKEN": "fake-bb-tok"},
		})
		assertRefusal := func(t *testing.T, err error) {
			t.Helper()
			require.Error(t, err)
			var refusal *RuntimeTargetRefusal
			require.True(t, errors.As(err, &refusal), "expected *RuntimeTargetRefusal, got %T: %v", err, err)
			assert.Equal(t, api.LaunchCodeGitProviderUnsupported, refusal.Code)
			assert.Equal(t, http.StatusPreconditionFailed, refusal.Status)
			assert.Equal(t, "git provider is not yet supported in agent containers", refusal.Message)
			assert.NotContains(t, refusal.Message, "fake-bb-tok")
		}

		_, err := bb.d.DispatchAgentCreate(ctx, bb.agent)
		assertRefusal(t, err)

		_, err = bb.d.DispatchAgentCreateWithGather(ctx, bb.agent)
		assertRefusal(t, err)

		err = bb.d.DispatchAgentProvision(ctx, bb.agent)
		assertRefusal(t, err)

		err = bb.d.DispatchAgentStart(ctx, bb.agent, "hi", false)
		assertRefusal(t, err)

		err = bb.d.DispatchAgentRestart(ctx, bb.agent)
		assertRefusal(t, err)

		_, err = bb.d.DispatchFinalizeEnv(ctx, bb.agent, map[string]string{"FOO": "bar"})
		assertRefusal(t, err)
	})

	t.Run("noAuth cross-provider isolation: GitLab project receives GitLab token, never GITHUB_TOKEN", func(t *testing.T) {
		gl := newSCMDispatchFixture(t, scmDispatchOpts{
			gitRemote:      "gitlab.com/grp/api",
			multiProvider:  true,
			noAuth:         true,
			projectSecrets: map[string]string{"GITHUB_TOKEN": "fake-gh-tok", "GL_GRP__API": "fake-gl-tok"},
		})
		_, err := gl.d.DispatchAgentCreate(ctx, gl.agent)
		require.NoError(t, err)
		assert.Equal(t, "fake-gl-tok", gl.client.lastCreateReq.ResolvedEnv["GITHUB_TOKEN"])
		assert.Equal(t, "gitlab.com/grp/api", gl.client.lastCreateReq.Config.GitClone.TokenRemote)
	})

	t.Run("noAuth deliverSCMGitToken clears pre-populated GITHUB_TOKEN on GitLab remote with no GitLab key", func(t *testing.T) {
		gl := newSCMDispatchFixture(t, scmDispatchOpts{
			gitRemote:      "gitlab.com/grp/api",
			multiProvider:  true,
			noAuth:         true,
			projectSecrets: map[string]string{"GITHUB_TOKEN": "fake-gh-proj"},
		})
		resolvedEnv := map[string]string{"GITHUB_TOKEN": "fake-gh-proj"}
		envCls := map[string]api.EnvKind{"GITHUB_TOKEN": api.EnvKindSecretFetchable}
		_, res := gl.d.deliverSCMGitToken(ctx, nil, gl.agent, "gitlab.com/grp/api", resolvedEnv, &envCls, nil, "", true)
		assert.NotContains(t, resolvedEnv, "GITHUB_TOKEN", "noAuth non-GitHub delivery must strip pre-populated GITHUB_TOKEN")
		assert.NotContains(t, envCls, "GITHUB_TOKEN")
		assert.Empty(t, res.resolvedToken)
	})

	t.Run("D4b GH_* beats GITHUB_TOKEN and App token beats GH_* on dispatch", func(t *testing.T) {
		gh := newSCMDispatchFixture(t, scmDispatchOpts{
			gitRemote:      "github.com/acme/api",
			multiProvider:  true,
			projectSecrets: map[string]string{"GH_ACME__API": "fake-gh-conv", "GITHUB_TOKEN": "fake-gh-def"},
		})
		_, err := gh.d.DispatchAgentCreate(ctx, gh.agent)
		require.NoError(t, err)
		assert.Equal(t, "fake-gh-conv", gh.client.lastCreateReq.ResolvedEnv["GITHUB_TOKEN"])

		ghApp := newSCMDispatchFixture(t, scmDispatchOpts{
			gitRemote:      "github.com/acme/api",
			multiProvider:  true,
			installation:   true,
			projectSecrets: map[string]string{"GH_ACME__API": "fake-gh-conv"},
		})
		_, err = ghApp.d.DispatchAgentCreate(ctx, ghApp.agent)
		require.NoError(t, err)
		assert.Equal(t, "fake-app-dispatch-token", ghApp.client.lastCreateReq.ResolvedEnv["GITHUB_TOKEN"])
	})

	t.Run("unknown provider withholds TokenRemote", func(t *testing.T) {
		unk := newSCMDispatchFixture(t, scmDispatchOpts{
			gitRemote:      "attacker.example/org/repo",
			multiProvider:  true,
			projectSecrets: map[string]string{"GITHUB_TOKEN": "fake-gh", "GITLAB_TOKEN": "fake-gl"},
		})
		_, err := unk.d.DispatchAgentCreate(ctx, unk.agent)
		require.NoError(t, err)
		assert.Empty(t, unk.client.lastCreateReq.Config.GitClone.TokenRemote)
	})

	t.Run("experiment off leaves Bitbucket unrefused and GitLab unchanged", func(t *testing.T) {
		bb := newSCMDispatchFixture(t, scmDispatchOpts{
			gitRemote:      "bitbucket.org/ws/repo",
			multiProvider:  false,
			projectSecrets: map[string]string{"BB_WS__REPO": "fake-bb-tok"},
		})
		_, err := bb.d.DispatchAgentCreate(ctx, bb.agent)
		require.NoError(t, err, "experiment off must not refuse Bitbucket")
		assert.Empty(t, bb.client.lastCreateReq.ResolvedEnv["BITBUCKET_TOKEN"])

		gl := newSCMDispatchFixture(t, scmDispatchOpts{
			gitRemote:      "gitlab.com/grp/api",
			multiProvider:  false,
			projectSecrets: map[string]string{"GITHUB_TOKEN": "fake-gh-proj", "GL_GRP__API": "fake-gl-ignored"},
		})
		_, err = gl.d.DispatchAgentCreate(ctx, gl.agent)
		require.NoError(t, err)
		assert.Equal(t, "gitlab.com/grp/api", gl.client.lastCreateReq.Config.GitClone.TokenRemote,
			"experiment off must preserve main's project-bound GITHUB_TOKEN TokenRemote for GitLab")
		var gotGHTok string
		if v := gl.client.lastCreateReq.ResolvedEnv["GITHUB_TOKEN"]; v != "" {
			gotGHTok = v
		}
		for _, s := range gl.client.lastCreateReq.ResolvedSecrets {
			if s.Target == "GITHUB_TOKEN" || s.Name == "GITHUB_TOKEN" {
				gotGHTok = s.Value
			}
		}
		assert.Equal(t, "fake-gh-proj", gotGHTok, "experiment off must deliver project GITHUB_TOKEN, not GL_*")
	})
}

func putSCMSecretWithMode(t *testing.T, st store.Store, id, scope, scopeID, key, secretType, injectionMode, val string) {
	t.Helper()
	require.NoError(t, st.CreateSecret(context.Background(), &store.Secret{
		ID:             tid(id),
		Key:            key,
		EncryptedValue: val,
		SecretType:     secretType,
		Target:         key,
		InjectionMode:  injectionMode,
		Scope:          scope,
		ScopeID:        scopeID,
		Version:        1,
	}))
}

func TestDeliverSCMGitToken_DeliveryPolicyAndInjectionModes(t *testing.T) {
	ctx := context.Background()

	t.Run("on_demand secrets never reach container env on Create or Start (GitLab and GitHub D4b)", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			remote string
			key    string
		}{
			{"gitlab convention key", "gitlab.com/grp/api", "GL_GRP__API"},
			{"gitlab default key", "gitlab.com/grp/api", "GITLAB_TOKEN"},
			{"github D4b key", "github.com/acme/api", "GH_ACME__API"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := newSCMDispatchFixture(t, scmDispatchOpts{
					gitRemote:     tc.remote,
					multiProvider: true,
				})
				putSCMSecretWithMode(t, f.st, "od-"+tc.key, store.ScopeProject, f.project.ID, tc.key, store.SecretTypeOnDemand, store.InjectionModeAlways, "fake-on-demand-val")

				_, err := f.d.DispatchAgentCreate(ctx, f.agent)
				require.NoError(t, err)
				assert.NotEqual(t, "fake-on-demand-val", f.client.lastCreateReq.ResolvedEnv["GITHUB_TOKEN"],
					"on_demand secret %s must never be injected on Create", tc.key)
				if tc.remote == "gitlab.com/grp/api" {
					assert.Empty(t, f.client.lastCreateReq.Config.GitClone.TokenRemote)
				}

				require.NoError(t, f.d.DispatchAgentStart(ctx, f.agent, "hi", false))
				assert.NotEqual(t, "fake-on-demand-val", f.client.lastResolvedEnv["GITHUB_TOKEN"],
					"on_demand secret %s must never be injected on Start", tc.key)
			})
		}
	})

	t.Run("higher-scope on_demand row shadows lower-scope deliverable row on Create and Start", func(t *testing.T) {
		f := newSCMDispatchFixture(t, scmDispatchOpts{
			gitRemote:      "gitlab.com/grp/api",
			multiProvider:  true,
			projectSecrets: map[string]string{"GITLAB_TOKEN": "fake-gl-project"},
		})
		// User scope outranks project scope in selectDeliverySecretsCore; an
		// on_demand GITLAB_TOKEN in user scope must shadow project's deliverable one.
		putSCMSecretWithMode(t, f.st, "user-od-gl", store.ScopeUser, f.agent.OwnerID, "GITLAB_TOKEN", store.SecretTypeOnDemand, store.InjectionModeAlways, "fake-gl-user-ondemand")

		_, err := f.d.DispatchAgentCreate(ctx, f.agent)
		require.NoError(t, err)
		assert.Empty(t, f.client.lastCreateReq.ResolvedEnv["GITHUB_TOKEN"], "user on_demand must shadow project GITLAB_TOKEN on Create")
		assert.Empty(t, f.client.lastCreateReq.Config.GitClone.TokenRemote)

		require.NoError(t, f.d.DispatchAgentStart(ctx, f.agent, "hi", false))
		assert.Empty(t, f.client.lastResolvedEnv["GITHUB_TOKEN"], "user on_demand must shadow project GITLAB_TOKEN on Start")
	})

	t.Run("as_needed secrets are excluded while always secrets are delivered (GitLab and GitHub D4b)", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			remote string
			key    string
		}{
			{"gitlab convention key", "gitlab.com/grp/api", "GL_GRP__API"},
			{"gitlab default key", "gitlab.com/grp/api", "GITLAB_TOKEN"},
			{"github D4b key", "github.com/acme/api", "GH_ACME__API"},
		} {
			t.Run(tc.name+"/as_needed", func(t *testing.T) {
				f := newSCMDispatchFixture(t, scmDispatchOpts{
					gitRemote:     tc.remote,
					multiProvider: true,
				})
				putSCMSecretWithMode(t, f.st, "an-"+tc.key, store.ScopeProject, f.project.ID, tc.key, store.SecretTypeEnvironment, store.InjectionModeAsNeeded, "fake-as-needed-val")

				_, err := f.d.DispatchAgentCreate(ctx, f.agent)
				require.NoError(t, err)
				assert.NotEqual(t, "fake-as-needed-val", f.client.lastCreateReq.ResolvedEnv["GITHUB_TOKEN"],
					"as_needed secret %s must not be auto-injected on Create", tc.key)

				require.NoError(t, f.d.DispatchAgentStart(ctx, f.agent, "hi", false))
				assert.NotEqual(t, "fake-as-needed-val", f.client.lastResolvedEnv["GITHUB_TOKEN"],
					"as_needed secret %s must not be auto-injected on Start", tc.key)
			})
			t.Run(tc.name+"/always", func(t *testing.T) {
				f := newSCMDispatchFixture(t, scmDispatchOpts{
					gitRemote:     tc.remote,
					multiProvider: true,
				})
				putSCMSecretWithMode(t, f.st, "al-"+tc.key, store.ScopeProject, f.project.ID, tc.key, store.SecretTypeEnvironment, store.InjectionModeAlways, "fake-always-val")

				_, err := f.d.DispatchAgentCreate(ctx, f.agent)
				require.NoError(t, err)
				assert.Equal(t, "fake-always-val", f.client.lastCreateReq.ResolvedEnv["GITHUB_TOKEN"],
					"always secret %s must be delivered on Create", tc.key)

				require.NoError(t, f.d.DispatchAgentStart(ctx, f.agent, "hi", false))
				assert.Equal(t, "fake-always-val", f.client.lastResolvedEnv["GITHUB_TOKEN"],
					"always secret %s must be delivered on Start", tc.key)
			})
		}
	})

	t.Run("unauthorized delivery selector denies GitLab and GitHub D4b secrets", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			remote string
			key    string
		}{
			{"gitlab convention key", "gitlab.com/grp/api", "GL_GRP__API"},
			{"github D4b key", "github.com/acme/api", "GH_ACME__API"},
		} {
			t.Run(tc.name+"/nil_authz_fails_closed", func(t *testing.T) {
				f := newSCMDispatchFixture(t, scmDispatchOpts{
					gitRemote:      tc.remote,
					multiProvider:  true,
					projectSecrets: map[string]string{tc.key: "fake-secret-val"},
				})
				f.d.SetAuthzService(nil)
				resolvedEnv := map[string]string{}
				envCls := map[string]api.EnvKind{}
				_, res := f.d.deliverSCMGitToken(ctx, nil, f.agent, tc.remote, resolvedEnv, &envCls, nil, "", false)
				assert.Empty(t, resolvedEnv["GITHUB_TOKEN"], "nil authzService must fail closed and deliver no token")
				assert.Empty(t, res.resolvedToken)
			})
			t.Run(tc.name+"/unauthorized_owner_denied_by_selector", func(t *testing.T) {
				f := newSCMDispatchFixture(t, scmDispatchOpts{
					gitRemote:      tc.remote,
					multiProvider:  true,
					rootMemberNone: true,
					projectSecrets: map[string]string{tc.key: "fake-secret-val"},
				})
				_, err := f.d.DispatchAgentCreate(ctx, f.agent)
				require.NoError(t, err)
				assert.Empty(t, f.client.lastCreateReq.ResolvedEnv["GITHUB_TOKEN"], "non-member owner must be denied project secret %s on Create", tc.key)

				require.NoError(t, f.d.DispatchAgentStart(ctx, f.agent, "hi", false))
				assert.Empty(t, f.client.lastResolvedEnv["GITHUB_TOKEN"], "non-member owner must be denied project secret %s on Start", tc.key)
			})
		}
	})

	t.Run("file-type GITLAB_TOKEN is never delivered as a git token", func(t *testing.T) {
		f := newSCMDispatchFixture(t, scmDispatchOpts{
			gitRemote:     "gitlab.com/grp/api",
			multiProvider: true,
		})
		putSCMSecretWithMode(t, f.st, "file-gl", store.ScopeProject, f.project.ID, "GITLAB_TOKEN", store.SecretTypeFile, store.InjectionModeAlways, "file-secret-contents")

		_, err := f.d.DispatchAgentCreate(ctx, f.agent)
		require.NoError(t, err)
		assert.Empty(t, f.client.lastCreateReq.ResolvedEnv["GITHUB_TOKEN"], "file-type GITLAB_TOKEN must never be delivered on Create")
		assert.Empty(t, f.client.lastCreateReq.Config.GitClone.TokenRemote)

		require.NoError(t, f.d.DispatchAgentStart(ctx, f.agent, "hi", false))
		assert.Empty(t, f.client.lastResolvedEnv["GITHUB_TOKEN"], "file-type GITLAB_TOKEN must never be delivered on Start")
	})

	t.Run("restart reuses PurposeRestart selector and delivers GitLab token", func(t *testing.T) {
		f := newSCMDispatchFixture(t, scmDispatchOpts{
			gitRemote:      "gitlab.com/grp/api",
			multiProvider:  true,
			projectSecrets: map[string]string{"GL_GRP__API": "fake-gl-restart"},
		})
		require.NoError(t, f.d.DispatchAgentRestart(ctx, f.agent))
		assert.Equal(t, "fake-gl-restart", f.client.lastRestartResolvedEnv["GITHUB_TOKEN"])
		require.NotNil(t, f.client.lastRestartExtras.Workspace)
		require.NotNil(t, f.client.lastRestartExtras.Workspace.GitClone)
		assert.Equal(t, "gitlab.com/grp/api", f.client.lastRestartExtras.Workspace.GitClone.TokenRemote)
	})
}

func TestDeliverSCMGitToken_NoAuthOwnerProviderDefaultKey(t *testing.T) {
	ctx := context.Background()

	t.Run("noAuth GitLab owner default key delivered without GITHUB_TOKEN row (Create and Start)", func(t *testing.T) {
		f := newSCMDispatchFixture(t, scmDispatchOpts{
			gitRemote:     "gitlab.com/grp/api",
			multiProvider: true,
			noAuth:        true,
			userSecrets:   map[string]string{"GITLAB_TOKEN": "fake-gl-user-only"},
		})
		_, err := f.d.DispatchAgentCreate(ctx, f.agent)
		require.NoError(t, err)
		assert.Equal(t, "fake-gl-user-only", f.client.lastCreateReq.ResolvedEnv["GITHUB_TOKEN"])
		assert.Equal(t, "gitlab.com/grp/api", f.client.lastCreateReq.Config.GitClone.TokenRemote)

		require.NoError(t, f.d.DispatchAgentStart(ctx, f.agent, "hi", false))
		assert.Equal(t, "fake-gl-user-only", f.client.lastResolvedEnv["GITHUB_TOKEN"])
		assert.Equal(t, "gitlab.com/grp/api", f.client.lastStartExtras.Workspace.GitClone.TokenRemote)
	})

	t.Run("noAuth ADO owner default key delivered without GITHUB_TOKEN row (Create and Start)", func(t *testing.T) {
		f := newSCMDispatchFixture(t, scmDispatchOpts{
			gitRemote:     "dev.azure.com/org/proj/_git/repo",
			multiProvider: true,
			noAuth:        true,
			userSecrets:   map[string]string{"AZURE_DEVOPS_EXT_PAT": "fake-ado-user-only"},
		})
		_, err := f.d.DispatchAgentCreate(ctx, f.agent)
		require.NoError(t, err)
		assert.Equal(t, "fake-ado-user-only", f.client.lastCreateReq.ResolvedEnv["GITHUB_TOKEN"])
		assert.Equal(t, "dev.azure.com/org/proj/_git/repo", f.client.lastCreateReq.Config.GitClone.TokenRemote)

		require.NoError(t, f.d.DispatchAgentStart(ctx, f.agent, "hi", false))
		assert.Equal(t, "fake-ado-user-only", f.client.lastResolvedEnv["GITHUB_TOKEN"])
		assert.Equal(t, "dev.azure.com/org/proj/_git/repo", f.client.lastStartExtras.Workspace.GitClone.TokenRemote)
	})

	t.Run("noAuth owner provider row withheld when UserScopeCheck fails even if GITHUB_TOKEN exists", func(t *testing.T) {
		f := newSCMDispatchFixture(t, scmDispatchOpts{
			gitRemote:     "gitlab.com/grp/api",
			multiProvider: true,
			noAuth:        true,
			noEdge:        true,
			userSecrets: map[string]string{
				"GITLAB_TOKEN": "fake-gl-user-denied",
				"GITHUB_TOKEN": "fake-gh-user-irrelevant",
			},
		})
		_, err := f.d.DispatchAgentCreate(ctx, f.agent)
		require.NoError(t, err)
		assert.Empty(t, f.client.lastCreateReq.ResolvedEnv["GITHUB_TOKEN"])
		assert.Empty(t, f.client.lastCreateReq.Config.GitClone.TokenRemote)
	})
}

func TestDeliverSCMGitToken_FinalizeEnvAndConfigEnvIsolation(t *testing.T) {
	ctx := context.Background()

	cases := []struct {
		name           string
		remote         string
		projectSecrets map[string]string
		userSecrets    map[string]string
	}{
		{
			name:           "GitLab project convention key",
			remote:         "gitlab.com/grp/api",
			projectSecrets: map[string]string{"GL_GRP__API": "fake-gl-repo"},
		},
		{
			name:           "GitLab project default key",
			remote:         "gitlab.com/grp/api",
			projectSecrets: map[string]string{"GITLAB_TOKEN": "fake-gl-def"},
		},
		{
			name:        "GitLab user default key",
			remote:      "gitlab.com/grp/api",
			userSecrets: map[string]string{"GITLAB_TOKEN": "fake-gl-user"},
		},
		{
			name:           "ADO project convention key",
			remote:         "dev.azure.com/org/proj/_git/repo",
			projectSecrets: map[string]string{"ADO_ORG__PROJ": "fake-ado-proj"},
		},
		{
			name:        "ADO user default key",
			remote:      "dev.azure.com/org/proj/_git/repo",
			userSecrets: map[string]string{"AZURE_DEVOPS_EXT_PAT": "fake-ado-user"},
		},
	}

	for _, tc := range cases {
		t.Run("finalize-env submitted GITHUB_TOKEN withholds TokenRemote/"+tc.name, func(t *testing.T) {
			f := newSCMDispatchFixture(t, scmDispatchOpts{
				gitRemote:      tc.remote,
				multiProvider:  true,
				projectSecrets: tc.projectSecrets,
				userSecrets:    tc.userSecrets,
			})
			_, err := f.d.DispatchFinalizeEnv(ctx, f.agent, map[string]string{
				"GITHUB_TOKEN": "ghp_users_github_pat",
			})
			require.NoError(t, err)
			require.NotNil(t, f.client.lastCreateReq)
			assert.Empty(t, f.client.lastCreateReq.Config.GitClone.TokenRemote,
				"submitted GITHUB_TOKEN PAT must never be offered to %s", tc.remote)
		})
	}

	t.Run("requester config env GITHUB_TOKEN withholds TokenRemote on GitLab with no GitLab key", func(t *testing.T) {
		f := newSCMDispatchFixture(t, scmDispatchOpts{
			gitRemote:     "gitlab.com/grp/api",
			multiProvider: true,
		})
		f.agent.AppliedConfig.Env = map[string]string{"GITHUB_TOKEN": "ghp_requester_pat"}
		require.NoError(t, f.st.UpdateAgent(ctx, f.agent))

		_, err := f.d.DispatchAgentCreate(ctx, f.agent)
		require.NoError(t, err)
		assert.Empty(t, f.client.lastCreateReq.Config.GitClone.TokenRemote,
			"requester config GITHUB_TOKEN must not be offered to gitlab.com")
	})
}

func TestDeliverSCMGitToken_ShellAgentGitHubPreserved(t *testing.T) {
	ctx := context.Background()

	cases := []struct {
		name         string
		remote       string
		userSecrets  map[string]string
		wantWithheld bool
	}{
		{"github shell agent keeps TokenRemote", "github.com/acme/api", nil, false},
		{"gitlab shell agent with owner GITLAB_TOKEN gets no token and withholds TokenRemote", "gitlab.com/grp/api", map[string]string{"GITLAB_TOKEN": "fake-gl-user"}, true},
		{"unknown host shell agent withholds TokenRemote", "attacker.example/org/repo", nil, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newSCMDispatchFixture(t, scmDispatchOpts{
				gitRemote:     tc.remote,
				multiProvider: true,
				userSecrets:   tc.userSecrets,
			})
			f.agent.HarnessConfig = "shell"
			resolvedEnv := map[string]string{"GITHUB_TOKEN": "ghp_shell_user"}
			envCls := map[string]api.EnvKind{}
			_, res := f.d.deliverSCMGitToken(ctx, nil, f.agent, tc.remote, resolvedEnv, &envCls, nil, "", false)
			assert.Empty(t, res.resolvedToken, "shell agent must not receive a delivered provider token")
			assert.Equal(t, "ghp_shell_user", resolvedEnv["GITHUB_TOKEN"], "shell agent GITHUB_TOKEN must not be overwritten with a provider token")

			withheld := f.d.withholdTokenRemote(gitTokenDispatch{
				projectID:             f.project.ID,
				gitRemote:             tc.remote,
				env:                   resolvedEnv,
				multiProvider:         res.multiProvider,
				provider:              res.provider,
				resolvedProviderToken: res.resolvedToken,
			})
			assert.Equal(t, tc.wantWithheld, withheld)
		})
	}
}

func TestDeliverSCMGitToken_PortedHostAndDirectBitbucketDefense(t *testing.T) {
	ctx := context.Background()

	t.Run("user-default key on non-default HTTPS port https://gitlab.com:8443/grp/api.git is not delivered", func(t *testing.T) {
		f := newSCMDispatchFixture(t, scmDispatchOpts{
			gitRemote:     "https://gitlab.com:8443/grp/api.git",
			multiProvider: true,
			userSecrets:   map[string]string{"GITLAB_TOKEN": "fake-gl-user-tok"},
		})
		_, err := f.d.DispatchAgentCreate(ctx, f.agent)
		require.NoError(t, err)
		assert.Empty(t, f.client.lastCreateReq.ResolvedEnv["GITHUB_TOKEN"],
			"user-default GITLAB_TOKEN must not be delivered to non-default HTTPS port")
		assert.Empty(t, f.client.lastCreateReq.Config.GitClone.TokenRemote)
	})

	t.Run("direct deliverSCMGitToken for Bitbucket delivers no token and strips noAuth GITHUB_TOKEN", func(t *testing.T) {
		f := newSCMDispatchFixture(t, scmDispatchOpts{
			gitRemote:      "bitbucket.org/ws/repo",
			multiProvider:  true,
			noAuth:         true,
			projectSecrets: map[string]string{"BITBUCKET_TOKEN": "fake-bb-tok"},
		})
		resolvedEnv := map[string]string{"GITHUB_TOKEN": "fake-gh-stale"}
		envCls := map[string]api.EnvKind{"GITHUB_TOKEN": api.EnvKindSecretFetchable}
		_, res := f.d.deliverSCMGitToken(ctx, nil, f.agent, "bitbucket.org/ws/repo", resolvedEnv, &envCls, nil, "", true)
		assert.NotContains(t, resolvedEnv, "GITHUB_TOKEN")
		assert.Empty(t, res.resolvedToken)
		assert.Equal(t, scm.Bitbucket, res.provider)
	})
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
