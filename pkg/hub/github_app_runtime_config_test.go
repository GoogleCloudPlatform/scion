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
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func createRuntimeConfigTestProjectAndAdmin(
	t *testing.T,
	st store.Store,
	prefix string,
	gitRemote string,
	installationID int64,
) (*store.User, *store.Project, *store.RuntimeBroker) {
	t.Helper()
	ctx := t.Context()

	admin := &store.User{
		ID:          tid(prefix + "-admin"),
		Email:       prefix + "-admin@example.com",
		DisplayName: prefix + " Admin",
		Role:        store.UserRoleAdmin,
		Status:      store.UserStatusActive,
		Created:     time.Now(),
	}
	require.NoError(t, st.CreateUser(ctx, admin))
	rd, err := st.GetRoleDefinitionByName(ctx, store.SystemRoleSuperAdmin, store.RoleScopeSystem)
	require.NoError(t, err)
	_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: rd.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      admin.ID,
		ScopeType:        store.RoleScopeSystem,
		CreatedBy:        store.SystemReconcileCreatedBy,
	})
	require.NoError(t, err)

	require.NoError(t, st.CreateGitHubInstallation(ctx, &store.GitHubInstallation{
		InstallationID: installationID,
		AccountLogin:   "acme",
		AccountType:    "Organization",
		AppID:          424242,
		Repositories:   []string{"acme/widgets"},
		Status:         store.GitHubInstallationStatusActive,
	}))

	instID := installationID
	bindingRaw, err := json.Marshal(githubInstallationBinding{
		InstallationID: installationID,
		Remote:         util.NormalizeGitRemote(gitRemote),
		BoundBy:        admin.ID,
		BoundAt:        time.Now(),
	})
	require.NoError(t, err)

	proj := &store.Project{
		ID:                   tid(prefix + "-proj"),
		Name:                 prefix + "-proj",
		Slug:                 tid(prefix + "-proj"),
		GitRemote:            gitRemote,
		CreatedBy:            admin.ID,
		GitHubInstallationID: &instID,
		Annotations: map[string]string{
			githubInstallationBindingAnnotation: string(bindingRaw),
		},
		Created: time.Now(),
		Updated: time.Now(),
	}
	require.NoError(t, st.CreateProject(ctx, proj))

	broker := &store.RuntimeBroker{
		ID:           tid(prefix + "-broker"),
		Name:         prefix + "-broker",
		Slug:         tid(prefix + "-broker"),
		Endpoint:     "http://localhost:9800",
		Status:       store.BrokerStatusOnline,
		Capabilities: &store.BrokerCapabilities{GitHubTokenInstallationOnly: true},
	}
	require.NoError(t, st.CreateRuntimeBroker(ctx, broker))

	return admin, proj, broker
}

// TestGitHubAppRuntimeConfig_MinterDeliversTokenWithoutRestart verifies that a
// Hub started with github_app.app_id == 0 wires its dispatcher minter so that
// configuring the GitHub App at runtime via PUT /api/v1/github-app enables
// installation token delivery (and headless/preview mint checks) immediately
// without restarting the Hub, and clearing app_id back to 0 disables it again.
func TestGitHubAppRuntimeConfig_MinterDeliversTokenWithoutRestart(t *testing.T) {
	ctx := t.Context()

	var mintCalls atomic.Int32
	fakeGH := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/app":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"id":   424242,
				"slug": "runtime-test-app",
				"permissions": map[string]string{
					"contents":      "write",
					"pull_requests": "write",
					"issues":        "write",
					"metadata":      "read",
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/app/installations/77777/access_tokens":
			mintCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"token":      "ghs_runtime_configured_token",
				"expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(fakeGH.Close)

	// Start Hub with AppID == 0 (the default in testServer).
	srv, st := testServer(t)
	require.False(t, srv.IsGitHubAppConfigured(), "server must start with AppID == 0")

	// Wire the dispatcher through the exact production helper.
	brokerClient := &mockRuntimeBrokerClient{}
	disp := srv.CreateAuthenticatedDispatcher()
	disp.client = brokerClient
	srv.SetDispatcher(disp)

	gitRemote := fakeGH.URL + "/acme/widgets"
	admin, proj, broker := createRuntimeConfigTestProjectAndAdmin(t, st, "rtminter", gitRemote, 77777)
	auth := FireAuthority{
		PrincipalKind: store.DelegationPrincipalUser,
		PrincipalID:   admin.ID,
	}

	// 1. Before runtime configuration: no token minted, headless/preview checks false.
	assert.False(t, srv.hasProjectGitHubMintInstallation(proj))
	assert.False(t, srv.hasGitHubMintProjectForHeadless(ctx, proj, auth, nil))

	agentBefore := &store.Agent{
		ID:              tid("rtminter-agent-before"),
		Slug:            "rtminter-agent-before",
		Name:            "rtminter-agent-before",
		ProjectID:       proj.ID,
		RuntimeBrokerID: broker.ID,
		CreatedBy:       admin.ID,
		OwnerID:         admin.ID,
	}
	require.NoError(t, st.CreateAgent(ctx, agentBefore))
	_, err := disp.DispatchAgentCreate(ctx, agentBefore)
	require.NoError(t, err)
	require.True(t, brokerClient.createCalled)
	require.NotNil(t, brokerClient.lastCreateReq)
	assert.Empty(t, brokerClient.lastCreateReq.ResolvedEnv["GITHUB_TOKEN"])
	assert.Empty(t, brokerClient.lastCreateReq.ResolvedEnv["SCION_GITHUB_APP_ENABLED"])
	assert.Equal(t, int32(0), mintCalls.Load())

	// 2. Configure the GitHub App at runtime via the admin API (no restart).
	appID := int64(424242)
	pemKey := generateTestGitHubAppKey(t)
	apiURL := fakeGH.URL
	webhooksEnabled := true
	rec := doRequest(t, srv, http.MethodPut, "/api/v1/github-app", GitHubAppConfigUpdateRequest{
		AppID:           &appID,
		PrivateKey:      &pemKey,
		APIBaseURL:      &apiURL,
		WebhooksEnabled: &webhooksEnabled,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var updateResp GitHubAppConfigResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&updateResp))
	assert.True(t, updateResp.Configured)
	assert.Equal(t, appID, updateResp.AppID)

	// 3. After runtime configuration: headless/preview checks are true and
	// dispatching an agent resolves and delivers the installation token.
	assert.True(t, srv.IsGitHubAppConfigured())
	assert.True(t, srv.hasProjectGitHubMintInstallation(proj))
	assert.True(t, srv.hasGitHubMintProjectForHeadless(ctx, proj, auth, nil))

	brokerClient.createCalled = false
	brokerClient.lastCreateReq = nil
	agentAfter := &store.Agent{
		ID:              tid("rtminter-agent-after"),
		Slug:            "rtminter-agent-after",
		Name:            "rtminter-agent-after",
		ProjectID:       proj.ID,
		RuntimeBrokerID: broker.ID,
		CreatedBy:       admin.ID,
		OwnerID:         admin.ID,
	}
	require.NoError(t, st.CreateAgent(ctx, agentAfter))
	_, err = disp.DispatchAgentCreate(ctx, agentAfter)
	require.NoError(t, err)
	require.True(t, brokerClient.createCalled)
	require.NotNil(t, brokerClient.lastCreateReq)
	assert.Equal(t, "ghs_runtime_configured_token", brokerClient.lastCreateReq.ResolvedEnv["GITHUB_TOKEN"])
	assert.Equal(t, "true", brokerClient.lastCreateReq.ResolvedEnv["SCION_GITHUB_APP_ENABLED"])
	assert.NotEmpty(t, brokerClient.lastCreateReq.ResolvedEnv["SCION_GITHUB_TOKEN_EXPIRY"])
	assert.Equal(t, int32(1), mintCalls.Load())

	// 4. Clearing AppID back to 0 at runtime disables minting again.
	zeroAppID := int64(0)
	recClear := doRequest(t, srv, http.MethodPut, "/api/v1/github-app", GitHubAppConfigUpdateRequest{
		AppID: &zeroAppID,
	})
	require.Equal(t, http.StatusOK, recClear.Code, recClear.Body.String())

	assert.False(t, srv.IsGitHubAppConfigured())
	assert.False(t, srv.hasProjectGitHubMintInstallation(proj))
	assert.False(t, srv.hasGitHubMintProjectForHeadless(ctx, proj, auth, nil))

	brokerClient.createCalled = false
	brokerClient.lastCreateReq = nil
	agentCleared := &store.Agent{
		ID:              tid("rtminter-agent-cleared"),
		Slug:            "rtminter-agent-cleared",
		Name:            "rtminter-agent-cleared",
		ProjectID:       proj.ID,
		RuntimeBrokerID: broker.ID,
		CreatedBy:       admin.ID,
		OwnerID:         admin.ID,
	}
	require.NoError(t, st.CreateAgent(ctx, agentCleared))
	_, err = disp.DispatchAgentCreate(ctx, agentCleared)
	require.NoError(t, err)
	require.True(t, brokerClient.createCalled)
	require.NotNil(t, brokerClient.lastCreateReq)
	assert.Empty(t, brokerClient.lastCreateReq.ResolvedEnv["GITHUB_TOKEN"])
	assert.Empty(t, brokerClient.lastCreateReq.ResolvedEnv["SCION_GITHUB_APP_ENABLED"])
	assert.Equal(t, int32(1), mintCalls.Load(), "clearing AppID must prevent further mint calls")
}

// TestGitHubAppRuntimeConfig_UnconfiguredPreservesNoAppBehavior is a negative
// control verifying that unconditionally wiring the Server as the dispatcher's
// minter does not change behavior when no GitHub App is configured (AppID == 0):
// user PATs are untouched, SCION_USER_GITHUB_TOKEN / SCION_GITHUB_APP_ENABLED
// are not set, installation-only preference still strips PATs, and no warning
// or error logs are emitted.
func TestGitHubAppRuntimeConfig_UnconfiguredPreservesNoAppBehavior(t *testing.T) {
	ctx := t.Context()
	srv, st := testServer(t)
	require.False(t, srv.IsGitHubAppConfigured())

	var logBuf bytes.Buffer
	disp := srv.CreateAuthenticatedDispatcher()
	disp.log = slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn}))
	srv.SetDispatcher(disp)

	admin, proj, _ := createRuntimeConfigTestProjectAndAdmin(t, st, "rtminter-neg", "https://github.com/acme/widgets", 88888)
	auth := FireAuthority{
		PrincipalKind: store.DelegationPrincipalUser,
		PrincipalID:   admin.ID,
	}

	// Headless and preview helpers must still report no GitHub App access.
	assert.False(t, srv.hasProjectGitHubMintInstallation(proj))
	assert.False(t, srv.hasGitHubMintProjectForHeadless(ctx, proj, auth, nil))

	// User-preferred agent with a PAT: PAT survives untouched, no App flags set,
	// and no precedence warning logged.
	agentPAT := &store.Agent{
		ID:        tid("rtminter-neg-pat"),
		ProjectID: proj.ID,
		CreatedBy: admin.ID,
		OwnerID:   admin.ID,
	}
	envPAT := map[string]string{"GITHUB_TOKEN": "ghp_user_pat_must_survive"}
	clsPAT := map[string]api.EnvKind{"GITHUB_TOKEN": api.EnvKindSecretInjected}
	_, _, ownTok := disp.deliverGitHubToken(ctx, agentPAT, envPAT, &clsPAT, nil, nil, "buildCreateRequest")
	assert.Empty(t, ownTok)
	assert.Equal(t, "ghp_user_pat_must_survive", envPAT["GITHUB_TOKEN"])
	assert.NotContains(t, envPAT, "SCION_USER_GITHUB_TOKEN")
	assert.NotContains(t, envPAT, "SCION_GITHUB_APP_ENABLED")
	assert.Empty(t, strings.TrimSpace(logBuf.String()), "unconfigured Hub must emit no warn/error log noise")

	// Installation-only agent with a PAT: PAT is still stripped fail-closed,
	// no token is delivered, and no log noise is emitted.
	agentInstOnly := &store.Agent{
		ID:        tid("rtminter-neg-instonly"),
		ProjectID: proj.ID,
		CreatedBy: admin.ID,
		OwnerID:   admin.ID,
		AppliedConfig: &store.AgentAppliedConfig{
			GitHubTokenPreference: DispatchAgentGitHubTokenInstallation,
		},
	}
	envInst := map[string]string{"GITHUB_TOKEN": "ghp_user_pat_must_be_stripped"}
	clsInst := map[string]api.EnvKind{"GITHUB_TOKEN": api.EnvKindSecretInjected}
	_, _, ownTokInst := disp.deliverGitHubToken(ctx, agentInstOnly, envInst, &clsInst, nil, nil, "buildCreateRequest")
	assert.Empty(t, ownTokInst)
	assert.NotContains(t, envInst, "GITHUB_TOKEN")
	assert.NotContains(t, envInst, "SCION_USER_GITHUB_TOKEN")
	assert.NotContains(t, envInst, "SCION_GITHUB_APP_ENABLED")
	assert.Empty(t, strings.TrimSpace(logBuf.String()), "unconfigured Hub must emit no warn/error log noise")
}

// TestGitHubAppRuntimeConfig_SkillEndpointUpdatesLive verifies that
// skillGitHubEndpoint reads the live APIBaseURL updated via PUT /api/v1/github-app
// under s.mu without racing against concurrent updates.
func TestGitHubAppRuntimeConfig_SkillEndpointUpdatesLive(t *testing.T) {
	srv, _ := testServer(t)

	defaultEP := srv.skillGitHubEndpoint()
	assert.Equal(t, "https://api.github.com", defaultEP.APIBase)

	ghesURL := "https://github.enterprise.example/api/v3"
	rec := doRequest(t, srv, http.MethodPut, "/api/v1/github-app", GitHubAppConfigUpdateRequest{
		APIBaseURL: &ghesURL,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	updatedEP := srv.skillGitHubEndpoint()
	assert.Equal(t, ghesURL, updatedEP.APIBase)

	// Exercise concurrent reads and writes to confirm no lock/race issue.
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			_ = srv.skillGitHubEndpoint()
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			srv.mu.Lock()
			srv.config.GitHubAppConfig.APIBaseURL = ghesURL
			srv.mu.Unlock()
		}
	}()
	wg.Wait()
}
