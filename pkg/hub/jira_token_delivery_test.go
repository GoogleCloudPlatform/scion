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
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/jiraapp"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const (
	testJiraCloudID      = "11111111-2222-3333-4444-555555555555"
	testJiraOtherCloudID = "99999999-8888-7777-6666-555555555555"
	testJiraSiteURL      = "https://acme.atlassian.net"
	testJiraClientSecret = "jira-super-secret-client-secret-never-deliver"
)

type jiraTokenRequestCapture struct {
	GrantType    string `json:"grant_type"`
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
	Scope        string `json:"scope"`
}

type jiraDeliveryFixture struct {
	srv        *Server
	store      store.Store
	broker     *store.RuntimeBroker
	user       *store.User
	brokerMock *mockRuntimeBrokerClient
	dispatcher *HTTPAgentDispatcher
	logBuf     *bytes.Buffer
	now        time.Time
	nowMu      sync.Mutex
}

func newJiraDeliveryFixture(t *testing.T, fakeAtlassian *httptest.Server) *jiraDeliveryFixture {
	t.Helper()
	ctx := t.Context()

	srv, st := testServer(t)
	secBackend := secret.NewLocalBackendWithCipher(st, srv.hubID, srv.cipher)
	srv.SetSecretBackend(secBackend)
	setExperimentOverrides(t, srv, map[string]bool{
		experiments.JiraIntegration: true,
	})

	f := &jiraDeliveryFixture{
		srv:        srv,
		store:      st,
		brokerMock: &mockRuntimeBrokerClient{},
		logBuf:     &bytes.Buffer{},
		now:        time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC),
	}

	srv.jiraNowFn = func() time.Time {
		f.nowMu.Lock()
		defer f.nowMu.Unlock()
		return f.now
	}
	if fakeAtlassian != nil {
		srv.jiraHTTPClient = jiraRedirectClientToTestServer(fakeAtlassian)
	}
	srv.mu.Lock()
	srv.config.JiraConfig = JiraServerConfig{
		SiteURL:    testJiraSiteURL,
		CloudID:    testJiraCloudID,
		AuthURL:    "https://auth.atlassian.com",
		APIBaseURL: "https://api.atlassian.com",
	}
	srv.mu.Unlock()

	broker := &store.RuntimeBroker{
		ID:       tid("jira-c1-broker"),
		Name:     "jira-c1-broker",
		Slug:     "jira-c1-broker",
		Endpoint: "http://localhost:9800",
		Status:   store.BrokerStatusOnline,
	}
	require.NoError(t, st.CreateRuntimeBroker(ctx, broker))
	f.broker = broker

	user := &store.User{
		ID:          tid("jira-c1-user"),
		Email:       "jira-c1@example.com",
		DisplayName: "Jira C1 User",
		Role:        store.UserRoleAdmin,
		Status:      "active",
	}
	require.NoError(t, st.CreateUser(ctx, user))
	f.user = user

	logger := slog.New(slog.NewTextHandler(f.logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	disp := NewHTTPAgentDispatcherWithClient(st, f.brokerMock, true, logger)
	disp.SetSecretBackend(secBackend)
	disp.SetJiraCredentialProvider(srv)
	f.dispatcher = disp

	return f
}

func (f *jiraDeliveryFixture) advanceTime(d time.Duration) {
	f.nowMu.Lock()
	defer f.nowMu.Unlock()
	f.now = f.now.Add(d)
}

func (f *jiraDeliveryFixture) createASA(t *testing.T, name, clientID, clientSecret, state string) *store.JiraServiceAccount {
	t.Helper()
	ctx := t.Context()
	asaID := tid("asa-" + name)
	asa := &store.JiraServiceAccount{
		ID:            asaID,
		Name:          name,
		ClientID:      clientID,
		AccountID:     "712020:" + name,
		DisplayName:   "Bot " + name,
		GrantedScopes: []string{"read:jira-work", "write:jira-work", "read:jira-user"},
		Status: store.JiraServiceAccountStatus{
			State: state,
		},
		CreatedBy: f.user.ID,
	}
	require.NoError(t, f.store.CreateJiraServiceAccount(ctx, asa))
	err := f.srv.SetJiraASASecret(ctx, asaID, JiraASASecretFieldClientSecret, clientSecret, f.user.ID)
	require.NoError(t, err)
	return asa
}

func (f *jiraDeliveryFixture) createProject(t *testing.T, slug string) *store.Project {
	t.Helper()
	ctx := t.Context()
	p := &store.Project{
		ID:   tid("proj-" + slug),
		Name: slug,
		Slug: slug,
	}
	require.NoError(t, f.store.CreateProject(ctx, p))
	require.NoError(t, f.store.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID:  p.ID,
		BrokerID:   f.broker.ID,
		BrokerName: f.broker.Name,
		Status:     store.BrokerStatusOnline,
	}))
	return p
}

func (f *jiraDeliveryFixture) linkProject(t *testing.T, projectID, asaID, accessLevel string) {
	t.Helper()
	err := f.store.CreateJiraProjectLink(t.Context(), &store.JiraProjectLink{
		ProjectID:        projectID,
		ServiceAccountID: asaID,
		AccessLevel:      accessLevel,
		CreatedBy:        f.user.ID,
	})
	require.NoError(t, err)
}

func (f *jiraDeliveryFixture) bindJiraProject(t *testing.T, projectID, cloudID, jiraProjID, jiraProjKey, verifiedASAID, lastErrCode string) {
	t.Helper()
	ctx := t.Context()
	now := f.now
	_, err := f.store.MutateJiraProjectLink(ctx, projectID, store.JiraProjectLinkMutation{
		Kind: store.JiraLinkMutationBind,
		Binding: &store.JiraProjectBinding{
			ID:                       tid("bind-" + jiraProjKey),
			ProjectID:                projectID,
			CloudID:                  cloudID,
			JiraProjectID:            jiraProjID,
			JiraProjectKey:           jiraProjKey,
			VerifiedAt:               now,
			VerifiedServiceAccountID: verifiedASAID,
			CheckedAt:                &now,
			CreatedBy:                f.user.ID,
		},
	})
	require.NoError(t, err)
	if lastErrCode != "" {
		_, err = f.store.MutateJiraProjectLink(ctx, projectID, store.JiraProjectLinkMutation{
			Kind:                  store.JiraLinkMutationVerify,
			ProofServiceAccountID: verifiedASAID,
			CheckedAt:             now.Add(time.Second),
			BindingProofs: []store.JiraBindingProofResult{
				{
					JiraProjectID: jiraProjID,
					CloudID:       cloudID,
					Succeeded:     false,
					LastErrorCode: lastErrCode,
				},
			},
		})
		require.NoError(t, err)
	}
}

func (f *jiraDeliveryFixture) createAgent(t *testing.T, projectID, slug string, extraEnv map[string]string, harnessConfig string) *store.Agent {
	t.Helper()
	ag := &store.Agent{
		ID:              tid("ag-" + slug),
		Slug:            slug,
		Name:            slug,
		ProjectID:       projectID,
		RuntimeBrokerID: f.broker.ID,
		OwnerID:         f.user.ID,
		CreatedBy:       f.user.ID,
		HarnessConfig:   harnessConfig,
		AppliedConfig: &store.AgentAppliedConfig{
			HarnessConfig: harnessConfig,
			Env:           extraEnv,
		},
	}
	require.NoError(t, f.store.CreateAgent(t.Context(), ag))
	return ag
}

func assertNoScionJiraEnv(t *testing.T, env map[string]string, classes map[string]api.EnvKind) {
	t.Helper()
	for k := range env {
		assert.False(t, strings.HasPrefix(k, "SCION_JIRA_"), "unexpected SCION_JIRA_* env key %q=%q", k, env[k])
	}
	for k := range classes {
		assert.False(t, strings.HasPrefix(k, "SCION_JIRA_"), "unexpected SCION_JIRA_* classification key %q", k)
	}
}

func TestJiraTokenDelivery_RegistryContainsJira(t *testing.T) {
	assert.Contains(t, RegisteredCredentialInjectors(), jiraCredentialProvider)
	inj, ok := LookupCredentialInjector(jiraCredentialProvider)
	require.True(t, ok)
	assert.Equal(t, jiraCredentialInjector{}, inj)
}

func TestJiraTokenDelivery_NoOpCases(t *testing.T) {
	var mintCalls atomic.Int32
	fakeAtlassian := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mintCalls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer fakeAtlassian.Close()

	f := newJiraDeliveryFixture(t, fakeAtlassian)
	ctx := t.Context()

	asaOK := f.createASA(t, "asa-ok", "cid-ok", testJiraClientSecret, store.JiraASAStateOK)
	asaFailed := f.createASA(t, "asa-fail", "cid-fail", testJiraClientSecret, store.JiraASAStateAuthFailed)

	// 1. Unlinked project
	projUnlinked := f.createProject(t, "unlinked")
	agUnlinked := f.createAgent(t, projUnlinked.ID, "ag-unlinked", map[string]string{
		"SCION_JIRA_ENABLED":      "true",
		"SCION_JIRA_ACCESS_TOKEN": "spoofed-stale",
		"JIRA_API_TOKEN":          "user-jira-pat",
	}, "")
	require.NoError(t, f.dispatcher.DispatchAgentCreate(ctx, agUnlinked))
	require.NotNil(t, f.brokerMock.lastCreateReq)
	assertNoScionJiraEnv(t, f.brokerMock.lastCreateReq.ResolvedEnv, f.brokerMock.lastCreateReq.EnvClassifications)
	assert.Equal(t, "user-jira-pat", f.brokerMock.lastCreateReq.ResolvedEnv["JIRA_API_TOKEN"], "user JIRA_* env must never be stripped")

	// 2. Linked project with all bindings non-current (site mismatch, reproof_required, proof_failed)
	projNonCurrent := f.createProject(t, "non-current")
	f.linkProject(t, projNonCurrent.ID, asaOK.ID, jiraapp.AccessLevelRead)
	f.bindJiraProject(t, projNonCurrent.ID, testJiraOtherCloudID, "10001", "OLD", asaOK.ID, "")
	f.bindJiraProject(t, projNonCurrent.ID, testJiraCloudID, "10002", "REPROOF", "other-asa-id", "")
	f.bindJiraProject(t, projNonCurrent.ID, testJiraCloudID, "10003", "BROKEN", asaOK.ID, jiraapp.ErrCodeProjectNotVisible)
	agNonCurrent := f.createAgent(t, projNonCurrent.ID, "ag-non-current", map[string]string{
		"SCION_JIRA_ENABLED": "true",
	}, "")
	require.NoError(t, f.dispatcher.DispatchAgentCreate(ctx, agNonCurrent))
	assertNoScionJiraEnv(t, f.brokerMock.lastCreateReq.ResolvedEnv, f.brokerMock.lastCreateReq.EnvClassifications)

	// 3. ASA in auth_failed state -> no mint call
	projAuthFailed := f.createProject(t, "auth-failed")
	f.linkProject(t, projAuthFailed.ID, asaFailed.ID, jiraapp.AccessLevelRead)
	f.bindJiraProject(t, projAuthFailed.ID, testJiraCloudID, "10010", "ENG", asaFailed.ID, "")
	agAuthFailed := f.createAgent(t, projAuthFailed.ID, "ag-auth-failed", nil, "")
	require.NoError(t, f.dispatcher.DispatchAgentCreate(ctx, agAuthFailed))
	assertNoScionJiraEnv(t, f.brokerMock.lastCreateReq.ResolvedEnv, f.brokerMock.lastCreateReq.EnvClassifications)

	// 4. Shell agent -> no mint call
	projReady := f.createProject(t, "ready-for-gates")
	f.linkProject(t, projReady.ID, asaOK.ID, jiraapp.AccessLevelRead)
	f.bindJiraProject(t, projReady.ID, testJiraCloudID, "10020", "ENG", asaOK.ID, "")
	agShell := f.createAgent(t, projReady.ID, "ag-shell", nil, config.ShellHarnessConfigName)
	require.NoError(t, f.dispatcher.DispatchAgentCreate(ctx, agShell))
	assertNoScionJiraEnv(t, f.brokerMock.lastCreateReq.ResolvedEnv, f.brokerMock.lastCreateReq.EnvClassifications)

	// 5. Experiment off -> nothing, no mint call
	setExperimentOverrides(t, f.srv, map[string]bool{
		experiments.JiraIntegration: false,
	})
	agExpOff := f.createAgent(t, projReady.ID, "ag-exp-off", map[string]string{
		"SCION_JIRA_ENABLED": "true",
	}, "")
	require.NoError(t, f.dispatcher.DispatchAgentCreate(ctx, agExpOff))
	assertNoScionJiraEnv(t, f.brokerMock.lastCreateReq.ResolvedEnv, f.brokerMock.lastCreateReq.EnvClassifications)

	// 6. Site config missing (empty cloud_id) -> nothing, no mint call
	setExperimentOverrides(t, f.srv, map[string]bool{
		experiments.JiraIntegration: true,
	})
	f.srv.mu.Lock()
	f.srv.config.JiraConfig.CloudID = ""
	f.srv.mu.Unlock()
	agSiteMissing := f.createAgent(t, projReady.ID, "ag-site-missing", nil, "")
	require.NoError(t, f.dispatcher.DispatchAgentCreate(ctx, agSiteMissing))
	assertNoScionJiraEnv(t, f.brokerMock.lastCreateReq.ResolvedEnv, f.brokerMock.lastCreateReq.EnvClassifications)

	assert.Zero(t, mintCalls.Load(), "none of the no-op cases may invoke the Atlassian token endpoint")
}

func TestJiraTokenDelivery_CreateStartRestartAndSecretClassification(t *testing.T) {
	var mu sync.Mutex
	var captured []jiraTokenRequestCapture

	fakeAtlassian := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/oauth/token", r.URL.Path)
		var req jiraTokenRequestCapture
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		mu.Lock()
		captured = append(captured, req)
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		tok := "jira-rw-token-123"
		scope := "read:jira-work write:jira-work read:jira-user"
		if req.Scope != "" {
			tok = "jira-read-token-456"
			scope = req.Scope
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": tok,
			"token_type":   "Bearer",
			"expires_in":   3600,
			"scope":        scope,
		})
	}))
	defer fakeAtlassian.Close()

	f := newJiraDeliveryFixture(t, fakeAtlassian)
	ctx := t.Context()

	asa := f.createASA(t, "eng-bot", "cid-eng", testJiraClientSecret, store.JiraASAStateOK)

	// Read-only project with mixed bindings (2 ok, 1 old-cloud, 1 proof_failed).
	projRead := f.createProject(t, "read-proj")
	f.linkProject(t, projRead.ID, asa.ID, jiraapp.AccessLevelRead)
	f.bindJiraProject(t, projRead.ID, testJiraCloudID, "10001", "OPS", asa.ID, "")
	f.bindJiraProject(t, projRead.ID, testJiraCloudID, "10002", "ENG", asa.ID, "")
	f.bindJiraProject(t, projRead.ID, testJiraOtherCloudID, "10003", "OLD", asa.ID, "")
	f.bindJiraProject(t, projRead.ID, testJiraCloudID, "10004", "ERR", asa.ID, jiraapp.ErrCodeProjectNotVisible)

	// User-supplied JIRA_API_TOKEN secret must survive untouched.
	_, _, err := f.dispatcher.secretBackend.Set(ctx, &secret.SetSecretInput{
		Name:          "JIRA_API_TOKEN",
		Value:         "user-personal-jira-token",
		SecretType:    store.SecretTypeEnvironment,
		Target:        "JIRA_API_TOKEN",
		Scope:         store.ScopeUser,
		ScopeID:       f.user.ID,
		InjectionMode: store.InjectionModeAlways,
	})
	require.NoError(t, err)

	agRead := f.createAgent(t, projRead.ID, "ag-read", map[string]string{
		"SCION_JIRA_ACCESS_LEVEL": "spoofed-rw",
		"SCION_JIRA_ENABLED":      "false",
		"JIRA_URL":                "https://user-jira.example.com",
	}, "")

	// 1. Create path through HTTPAgentDispatcher
	require.NoError(t, f.dispatcher.DispatchAgentCreate(ctx, agRead))
	require.NotNil(t, f.brokerMock.lastCreateReq)

	createBytes, err := json.Marshal(f.brokerMock.lastCreateReq)
	require.NoError(t, err)
	assert.NotContains(t, string(createBytes), testJiraClientSecret, "client_secret must never appear in serialized create broker request")

	createEnv := f.brokerMock.lastCreateReq.ResolvedEnv
	assert.Equal(t, "true", createEnv["SCION_JIRA_ENABLED"])
	assert.Equal(t, testJiraSiteURL, createEnv["SCION_JIRA_SITE_URL"])
	assert.Equal(t, testJiraCloudID, createEnv["SCION_JIRA_CLOUD_ID"])
	assert.Equal(t, "ENG,OPS", createEnv["SCION_JIRA_PROJECT_KEYS"])
	assert.Equal(t, "read", createEnv["SCION_JIRA_ACCESS_LEVEL"])
	assert.Equal(t, "https://api.atlassian.com/ex/jira/"+testJiraCloudID, createEnv["SCION_JIRA_API_BASE"])
	assert.Equal(t, "jira-read-token-456", createEnv["SCION_JIRA_ACCESS_TOKEN"])
	_, parseErr := time.Parse(time.RFC3339, createEnv["SCION_JIRA_TOKEN_EXPIRY"])
	assert.NoError(t, parseErr, "SCION_JIRA_TOKEN_EXPIRY must be valid RFC3339")

	// Classification on create path.
	assert.Equal(t, api.EnvKindSecretInjected, f.brokerMock.lastCreateReq.EnvClassifications["SCION_JIRA_ACCESS_TOKEN"])
	assert.Equal(t, api.EnvKindPlain, f.brokerMock.lastCreateReq.EnvClassifications["SCION_JIRA_ENABLED"])

	// User JIRA_* env and secret preserved.
	assert.Equal(t, "https://user-jira.example.com", createEnv["JIRA_URL"])
	assert.Equal(t, "user-personal-jira-token", createEnv["JIRA_API_TOKEN"])

	// 2. Start path through HTTPAgentDispatcher
	require.NoError(t, f.dispatcher.DispatchAgentStart(ctx, agRead, ""))
	startBytes, err := json.Marshal(struct {
		Env    map[string]string
		Extras StartExtras
	}{f.brokerMock.lastResolvedEnv, f.brokerMock.lastStartExtras})
	require.NoError(t, err)
	assert.NotContains(t, string(startBytes), testJiraClientSecret, "client_secret must never appear in serialized start broker request")
	assert.Equal(t, "jira-read-token-456", f.brokerMock.lastResolvedEnv["SCION_JIRA_ACCESS_TOKEN"])
	assert.Equal(t, "ENG,OPS", f.brokerMock.lastResolvedEnv["SCION_JIRA_PROJECT_KEYS"])
	assert.Equal(t, api.EnvKindSecretInjected, f.brokerMock.lastStartExtras.EnvClassifications["SCION_JIRA_ACCESS_TOKEN"])

	// 3. Restart path through HTTPAgentDispatcher
	require.NoError(t, f.dispatcher.DispatchAgentRestart(ctx, agRead))
	restartBytes, err := json.Marshal(struct {
		Env    map[string]string
		Extras StartExtras
	}{f.brokerMock.lastRestartResolvedEnv, f.brokerMock.lastRestartExtras})
	require.NoError(t, err)
	assert.NotContains(t, string(restartBytes), testJiraClientSecret, "client_secret must never appear in serialized restart broker request")
	assert.Equal(t, "jira-read-token-456", f.brokerMock.lastRestartResolvedEnv["SCION_JIRA_ACCESS_TOKEN"])
	assert.Equal(t, api.EnvKindSecretInjected, f.brokerMock.lastRestartExtras.EnvClassifications["SCION_JIRA_ACCESS_TOKEN"])

	// 4. Read-write project with zero bindings -> unscoped mint, empty SCION_JIRA_PROJECT_KEYS.
	projRW := f.createProject(t, "rw-proj")
	f.linkProject(t, projRW.ID, asa.ID, jiraapp.AccessLevelReadWrite)
	agRW := f.createAgent(t, projRW.ID, "ag-rw", nil, "")
	require.NoError(t, f.dispatcher.DispatchAgentCreate(ctx, agRW))
	rwEnv := f.brokerMock.lastCreateReq.ResolvedEnv
	assert.Equal(t, "read_write", rwEnv["SCION_JIRA_ACCESS_LEVEL"])
	assert.Equal(t, "", rwEnv["SCION_JIRA_PROJECT_KEYS"])
	assert.Equal(t, "jira-rw-token-123", rwEnv["SCION_JIRA_ACCESS_TOKEN"])
	assert.Equal(t, api.EnvKindSecretInjected, f.brokerMock.lastCreateReq.EnvClassifications["SCION_JIRA_ACCESS_TOKEN"])

	// Verify exact scopes sent to fake Atlassian token server:
	// First call (read, cached across create/start/restart) requested ReadScopes;
	// Second call (read_write) omitted scope.
	mu.Lock()
	defer mu.Unlock()
	require.Len(t, captured, 2, "read token should be cached across create/start/restart, and read_write should mint once")
	assert.Equal(t, "client_credentials", captured[0].GrantType)
	assert.Equal(t, jiraapp.ReadScopes, captured[0].Scope)
	assert.Equal(t, "client_credentials", captured[1].GrantType)
	assert.Equal(t, "", captured[1].Scope)

	assert.NotContains(t, f.logBuf.String(), testJiraClientSecret, "client_secret must never appear in logs")
	assert.NotContains(t, f.logBuf.String(), "jira-read-token-456", "access token must never appear in logs")
	assert.NotContains(t, f.logBuf.String(), "jira-rw-token-123", "access token must never appear in logs")
}

func TestJiraTokenDelivery_MintErrorsFailOpenAndRecordASAState(t *testing.T) {
	t.Run("5xx twice retries once and fails open without failing ASA", func(t *testing.T) {
		var attempts atomic.Int32
		fakeAtlassian := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts.Add(1)
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`{"error":"bad_gateway","echo":"` + testJiraClientSecret + `"}`))
		}))
		defer fakeAtlassian.Close()

		f := newJiraDeliveryFixture(t, fakeAtlassian)
		ctx := t.Context()
		asa := f.createASA(t, "asa-5xx", "cid-5xx", testJiraClientSecret, store.JiraASAStateOK)
		proj := f.createProject(t, "proj-5xx")
		f.linkProject(t, proj.ID, asa.ID, jiraapp.AccessLevelRead)
		ag := f.createAgent(t, proj.ID, "ag-5xx", map[string]string{"SCION_JIRA_ENABLED": "true"}, "")

		require.NoError(t, f.dispatcher.DispatchAgentCreate(ctx, ag))
		assert.Equal(t, int32(2), attempts.Load(), "5xx must be retried exactly once")
		assertNoScionJiraEnv(t, f.brokerMock.lastCreateReq.ResolvedEnv, f.brokerMock.lastCreateReq.EnvClassifications)

		gotASA, err := f.store.GetJiraServiceAccount(ctx, asa.ID)
		require.NoError(t, err)
		assert.Equal(t, store.JiraASAStateOK, gotASA.Status.State, "5xx must not mark ASA auth_failed")
		assert.NotContains(t, f.logBuf.String(), testJiraClientSecret)

		require.Eventually(t, func() bool {
			recs, _, listErr := f.store.ListMutationAudits(ctx, store.MutationAuditFilter{
				MutationType: "jira.credential_delivery.failed",
				TargetID:     ag.ID,
				Limit:        10,
			})
			if listErr != nil || len(recs) == 0 {
				return false
			}
			assert.NotContains(t, recs[0].AfterSummary, testJiraClientSecret)
			assert.Contains(t, recs[0].AfterSummary, jiraapp.ErrCodeUpstreamError)
			return true
		}, 2*time.Second, 20*time.Millisecond)
	})

	t.Run("401 invalid_client fails open, records auth_failed, and honours 1m debounce", func(t *testing.T) {
		fakeAtlassian := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"invalid_client","secret_echo":"` + testJiraClientSecret + `"}`))
		}))
		defer fakeAtlassian.Close()

		f := newJiraDeliveryFixture(t, fakeAtlassian)
		ctx := t.Context()
		asa := f.createASA(t, "asa-401", "cid-401", testJiraClientSecret, store.JiraASAStateOK)
		proj := f.createProject(t, "proj-401")
		f.linkProject(t, proj.ID, asa.ID, jiraapp.AccessLevelRead)
		ag := f.createAgent(t, proj.ID, "ag-401", nil, "")

		require.NoError(t, f.dispatcher.DispatchAgentCreate(ctx, ag))
		assertNoScionJiraEnv(t, f.brokerMock.lastCreateReq.ResolvedEnv, f.brokerMock.lastCreateReq.EnvClassifications)

		gotASA, err := f.store.GetJiraServiceAccount(ctx, asa.ID)
		require.NoError(t, err)
		assert.Equal(t, store.JiraASAStateAuthFailed, gotASA.Status.State)
		assert.Equal(t, jiraapp.ErrCodeASAAuthFailed, gotASA.Status.LastErrorCode)
		firstCheckedAt := gotASA.Status.CheckedAt
		require.NotNil(t, firstCheckedAt)

		// Advance only 30s (< 1m debounce) and call MintForASA directly -> debounced, CheckedAt unchanged.
		f.advanceTime(30 * time.Second)
		_, err = f.srv.JiraMinter().MintForASA(ctx, asa.ID, jiraapp.AccessLevelRead)
		require.Error(t, err)
		gotASA2, err := f.store.GetJiraServiceAccount(ctx, asa.ID)
		require.NoError(t, err)
		require.NotNil(t, gotASA2.Status.CheckedAt)
		assert.True(t, firstCheckedAt.Equal(*gotASA2.Status.CheckedAt), "auth_failed status write must be debounced within 1m")

		assert.NotContains(t, f.logBuf.String(), testJiraClientSecret)
	})

	t.Run("invalid_scope fails open and records error without marking ASA auth_failed", func(t *testing.T) {
		fakeAtlassian := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_scope"}`))
		}))
		defer fakeAtlassian.Close()

		f := newJiraDeliveryFixture(t, fakeAtlassian)
		ctx := t.Context()
		asa := f.createASA(t, "asa-scope", "cid-scope", testJiraClientSecret, store.JiraASAStateOK)
		proj := f.createProject(t, "proj-scope")
		f.linkProject(t, proj.ID, asa.ID, jiraapp.AccessLevelRead)
		ag := f.createAgent(t, proj.ID, "ag-scope", nil, "")

		require.NoError(t, f.dispatcher.DispatchAgentCreate(ctx, ag))
		assertNoScionJiraEnv(t, f.brokerMock.lastCreateReq.ResolvedEnv, f.brokerMock.lastCreateReq.EnvClassifications)

		gotASA, err := f.store.GetJiraServiceAccount(ctx, asa.ID)
		require.NoError(t, err)
		assert.Equal(t, store.JiraASAStateOK, gotASA.Status.State, "invalid_scope must not mark ASA auth_failed")
		assert.Equal(t, jiraapp.ErrCodeInvalidScope, gotASA.Status.LastErrorCode)
	})

	t.Run("timeout fails open without SCION_JIRA_*", func(t *testing.T) {
		release := make(chan struct{})
		fakeAtlassian := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}))
		defer func() {
			close(release)
			fakeAtlassian.Close()
		}()

		f := newJiraDeliveryFixture(t, fakeAtlassian)
		// Tighten the HTTP client timeout so the test completes quickly.
		clientCopy := *f.srv.jiraHTTPClient
		clientCopy.Timeout = 50 * time.Millisecond
		f.srv.jiraHTTPClient = &clientCopy

		ctx := t.Context()
		asa := f.createASA(t, "asa-to", "cid-to", testJiraClientSecret, store.JiraASAStateOK)
		proj := f.createProject(t, "proj-to")
		f.linkProject(t, proj.ID, asa.ID, jiraapp.AccessLevelRead)
		ag := f.createAgent(t, proj.ID, "ag-to", nil, "")

		require.NoError(t, f.dispatcher.DispatchAgentCreate(ctx, ag))
		assertNoScionJiraEnv(t, f.brokerMock.lastCreateReq.ResolvedEnv, f.brokerMock.lastCreateReq.EnvClassifications)
		assert.NotContains(t, f.logBuf.String(), testJiraClientSecret)
	})
}

func TestJiraTokenDelivery_CacheSharedPerASALevelAndInvalidatedOnPoolWrites(t *testing.T) {
	var mintCount atomic.Int32
	fakeAtlassian := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/oauth/token":
			var req jiraTokenRequestCapture
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			n := mintCount.Add(1)
			scope := "read:jira-work write:jira-work read:jira-user"
			if req.Scope != "" {
				scope = req.Scope
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": "tok-" + req.ClientSecret + "-" + string(rune('0'+n)),
				"token_type":   "Bearer",
				"expires_in":   3600,
				"scope":        scope,
			})
		case "/ex/jira/" + testJiraCloudID + "/rest/api/3/myself":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"accountId":   "712020:shared-cache-asa",
				"displayName": "Shared Cache ASA",
				"accountType": "app",
				"active":      true,
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer fakeAtlassian.Close()

	f := newJiraDeliveryFixture(t, fakeAtlassian)
	ctx := t.Context()

	// Create ASA via the HTTP API so we can rotate and delete via pool API routes.
	createRec := doRequest(t, f.srv, http.MethodPost, "/api/v1/jira/service-accounts", map[string]any{
		"name":          "shared-cache-asa",
		"client_id":     "cid-shared",
		"client_secret": "sec-v1",
	})
	require.Equal(t, http.StatusCreated, createRec.Code, createRec.Body.String())
	var created struct {
		ID      string `json:"id"`
		Updated string `json:"updated"`
	}
	require.NoError(t, json.Unmarshal(createRec.Body.Bytes(), &created))
	mintsAfterCreate := mintCount.Load()

	projA := f.createProject(t, "share-a")
	projB := f.createProject(t, "share-b")
	projC := f.createProject(t, "share-c-rw")
	f.linkProject(t, projA.ID, created.ID, jiraapp.AccessLevelRead)
	f.linkProject(t, projB.ID, created.ID, jiraapp.AccessLevelRead)
	f.linkProject(t, projC.ID, created.ID, jiraapp.AccessLevelReadWrite)

	agA := f.createAgent(t, projA.ID, "ag-a", nil, "")
	agB := f.createAgent(t, projB.ID, "ag-b", nil, "")
	agC := f.createAgent(t, projC.ID, "ag-c", nil, "")

	// Dispatch projA (read) -> 1 mint.
	require.NoError(t, f.dispatcher.DispatchAgentCreate(ctx, agA))
	tokA := f.brokerMock.lastCreateReq.ResolvedEnv["SCION_JIRA_ACCESS_TOKEN"]
	require.NotEmpty(t, tokA)
	assert.Equal(t, mintsAfterCreate+1, mintCount.Load())

	// Dispatch projB (same ASA + read) -> cache hit, same token, no new mint.
	require.NoError(t, f.dispatcher.DispatchAgentCreate(ctx, agB))
	tokB := f.brokerMock.lastCreateReq.ResolvedEnv["SCION_JIRA_ACCESS_TOKEN"]
	assert.Equal(t, tokA, tokB)
	assert.Equal(t, mintsAfterCreate+1, mintCount.Load())

	// Dispatch projC (same ASA + read_write) -> separate cache key, 1 new mint.
	require.NoError(t, f.dispatcher.DispatchAgentCreate(ctx, agC))
	tokC := f.brokerMock.lastCreateReq.ResolvedEnv["SCION_JIRA_ACCESS_TOKEN"]
	assert.NotEqual(t, tokA, tokC)
	assert.Equal(t, mintsAfterCreate+2, mintCount.Load())

	// Rotate secret via PUT /api/v1/jira/service-accounts/{id} -> invalidates cache.
	putRec := doRequest(t, f.srv, http.MethodPut, "/api/v1/jira/service-accounts/"+created.ID, map[string]any{
		"client_secret": "sec-v2",
		"updated":       created.Updated,
	})
	require.Equal(t, http.StatusOK, putRec.Code, putRec.Body.String())

	// Next dispatch for projA must mint with sec-v2.
	require.NoError(t, f.dispatcher.DispatchAgentStart(ctx, agA, ""))
	tokAAfterRotate := f.brokerMock.lastResolvedEnv["SCION_JIRA_ACCESS_TOKEN"]
	assert.Contains(t, tokAAfterRotate, "sec-v2")
	assert.NotEqual(t, tokA, tokAAfterRotate)

	// Force-delete ASA via DELETE /api/v1/jira/service-accounts/{id}?force=true -> invalidates cache and removes links.
	delRec := doRequest(t, f.srv, http.MethodDelete, "/api/v1/jira/service-accounts/"+created.ID+"?force=true", nil)
	require.Equal(t, http.StatusNoContent, delRec.Code, delRec.Body.String())

	require.NoError(t, f.dispatcher.DispatchAgentStart(ctx, agA, ""))
	assertNoScionJiraEnv(t, f.brokerMock.lastResolvedEnv, f.brokerMock.lastStartExtras.EnvClassifications)
}

func TestJiraTokenDelivery_PreFailureStripStandsAndEmptyOwnProjectToken(t *testing.T) {
	t.Run("pre-failure strip stands on mint failure and preserves user JIRA_*", func(t *testing.T) {
		fakeAtlassian := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"invalid_client"}`))
		}))
		defer fakeAtlassian.Close()

		f := newJiraDeliveryFixture(t, fakeAtlassian)
		ctx := t.Context()
		asa := f.createASA(t, "asa-strip-fail", "cid-strip", testJiraClientSecret, store.JiraASAStateOK)
		proj := f.createProject(t, "proj-strip-fail")
		f.linkProject(t, proj.ID, asa.ID, jiraapp.AccessLevelRead)
		ag := f.createAgent(t, proj.ID, "ag-strip-fail", nil, "")

		reg := newCredentialInjectorRegistry()
		reg.Register(jiraCredentialInjector{})
		injReq := &CredentialInjectionRequest{
			Agent:     ag,
			Operation: "buildCreateRequest",
			ResolvedEnv: map[string]string{
				"SCION_JIRA_ACCESS_TOKEN": "stale-inbound-token",
				"SCION_JIRA_ENABLED":      "true",
				"JIRA_API_TOKEN":          "user-jira-pat",
			},
			EnvClassifications: map[string]api.EnvKind{
				"SCION_JIRA_ACCESS_TOKEN": api.EnvKindSecretFetchable,
				"SCION_JIRA_ENABLED":      api.EnvKindPlain,
				"JIRA_API_TOKEN":          api.EnvKindSecretFetchable,
			},
		}

		res := reg.Run(ctx, f.dispatcher, injReq)
		assert.Empty(t, res.ProjectBoundTokens())
		assertNoScionJiraEnv(t, injReq.ResolvedEnv, injReq.EnvClassifications)
		assert.Equal(t, "user-jira-pat", injReq.ResolvedEnv["JIRA_API_TOKEN"])
		assert.Equal(t, api.EnvKindSecretFetchable, injReq.EnvClassifications["JIRA_API_TOKEN"])
	})

	t.Run("successful Jira injection returns empty OwnProjectToken", func(t *testing.T) {
		fakeAtlassian := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": "jira-ok-tok",
				"token_type":   "Bearer",
				"expires_in":   3600,
				"scope":        jiraapp.ReadScopes,
			})
		}))
		defer fakeAtlassian.Close()

		f := newJiraDeliveryFixture(t, fakeAtlassian)
		ctx := t.Context()
		asa := f.createASA(t, "asa-own-tok", "cid-own", testJiraClientSecret, store.JiraASAStateOK)
		proj := f.createProject(t, "proj-own-tok")
		f.linkProject(t, proj.ID, asa.ID, jiraapp.AccessLevelRead)
		ag := f.createAgent(t, proj.ID, "ag-own-tok", nil, "")

		reg := newCredentialInjectorRegistry()
		reg.Register(jiraCredentialInjector{})
		injReq := &CredentialInjectionRequest{
			Agent:       ag,
			Operation:   "buildCreateRequest",
			ResolvedEnv: map[string]string{},
		}

		res := reg.Run(ctx, f.dispatcher, injReq)
		assert.Empty(t, res.ProjectBoundTokens(), "Jira injector must return empty OwnProjectToken")
		assert.Equal(t, "jira-ok-tok", injReq.ResolvedEnv["SCION_JIRA_ACCESS_TOKEN"])
	})
}
