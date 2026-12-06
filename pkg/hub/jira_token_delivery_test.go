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
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/harness"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/jiraapp"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/testutil"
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
	res, err := f.store.MutateJiraProjectLink(ctx, projectID, store.JiraProjectLinkMutation{
		Kind: store.JiraLinkMutationBind,
		Binding: &store.JiraProjectBinding{
			ID:                       tid("bind-" + projectID + "-" + jiraProjKey),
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
		checkedAt := time.Now().UTC().Add(time.Second)
		if res != nil && res.Binding != nil && res.Binding.CheckedAt != nil && !checkedAt.After(*res.Binding.CheckedAt) {
			checkedAt = res.Binding.CheckedAt.Add(time.Second)
		}
		_, err = f.store.MutateJiraProjectLink(ctx, projectID, store.JiraProjectLinkMutation{
			Kind:                  store.JiraLinkMutationVerify,
			ProofServiceAccountID: verifiedASAID,
			CheckedAt:             checkedAt,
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

func (f *jiraDeliveryFixture) mustCreate(t *testing.T, ag *store.Agent) {
	t.Helper()
	_, err := f.dispatcher.DispatchAgentCreate(t.Context(), ag)
	require.NoError(t, err)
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

	asaOK := f.createASA(t, "asa-ok", "cid-ok", testJiraClientSecret, store.JiraASAStateOK)
	asaFailed := f.createASA(t, "asa-fail", "cid-fail", testJiraClientSecret, store.JiraASAStateAuthFailed)

	// 1. Unlinked project
	projUnlinked := f.createProject(t, "unlinked")
	agUnlinked := f.createAgent(t, projUnlinked.ID, "ag-unlinked", map[string]string{
		"SCION_JIRA_ENABLED":      "true",
		"SCION_JIRA_ACCESS_TOKEN": "spoofed-stale",
		"JIRA_API_TOKEN":          "user-jira-pat",
	}, "")
	f.mustCreate(t, agUnlinked)
	require.NotNil(t, f.brokerMock.lastCreateReq)
	assertNoScionJiraEnv(t, f.brokerMock.lastCreateReq.ResolvedEnv, f.brokerMock.lastCreateReq.EnvClassifications)
	assert.Equal(t, "user-jira-pat", f.brokerMock.lastCreateReq.ResolvedEnv["JIRA_API_TOKEN"], "user JIRA_* env must never be stripped")

	// 2. Linked project with all bindings non-current (site mismatch, reproof_required, proof_failed)
	projNonCurrent := f.createProject(t, "non-current")
	f.linkProject(t, projNonCurrent.ID, asaOK.ID, jiraapp.AccessLevelRead)
	f.bindJiraProject(t, projNonCurrent.ID, testJiraOtherCloudID, "10001", "OLD", asaOK.ID, "")
	f.bindJiraProject(t, projNonCurrent.ID, testJiraCloudID, "10002", "REPROOF", asaFailed.ID, "")
	f.bindJiraProject(t, projNonCurrent.ID, testJiraCloudID, "10003", "BROKEN", asaOK.ID, jiraapp.ErrCodeProjectNotVisible)
	agNonCurrent := f.createAgent(t, projNonCurrent.ID, "ag-non-current", map[string]string{
		"SCION_JIRA_ENABLED": "true",
	}, "")
	f.mustCreate(t, agNonCurrent)
	assertNoScionJiraEnv(t, f.brokerMock.lastCreateReq.ResolvedEnv, f.brokerMock.lastCreateReq.EnvClassifications)

	// 3. ASA in auth_failed state -> no mint call
	projAuthFailed := f.createProject(t, "auth-failed")
	f.linkProject(t, projAuthFailed.ID, asaFailed.ID, jiraapp.AccessLevelRead)
	f.bindJiraProject(t, projAuthFailed.ID, testJiraCloudID, "10010", "ENG", asaFailed.ID, "")
	agAuthFailed := f.createAgent(t, projAuthFailed.ID, "ag-auth-failed", nil, "")
	f.mustCreate(t, agAuthFailed)
	assertNoScionJiraEnv(t, f.brokerMock.lastCreateReq.ResolvedEnv, f.brokerMock.lastCreateReq.EnvClassifications)

	// 4. Shell agent -> no mint call
	projReady := f.createProject(t, "ready-for-gates")
	f.linkProject(t, projReady.ID, asaOK.ID, jiraapp.AccessLevelRead)
	f.bindJiraProject(t, projReady.ID, testJiraCloudID, "10020", "ENG", asaOK.ID, "")
	agShell := f.createAgent(t, projReady.ID, "ag-shell", nil, config.ShellHarnessConfigName)
	f.mustCreate(t, agShell)
	assertNoScionJiraEnv(t, f.brokerMock.lastCreateReq.ResolvedEnv, f.brokerMock.lastCreateReq.EnvClassifications)

	// 5. Experiment off -> nothing, no mint call
	setExperimentOverrides(t, f.srv, map[string]bool{
		experiments.JiraIntegration: false,
	})
	agExpOff := f.createAgent(t, projReady.ID, "ag-exp-off", map[string]string{
		"SCION_JIRA_ENABLED": "true",
	}, "")
	f.mustCreate(t, agExpOff)
	assertNoScionJiraEnv(t, f.brokerMock.lastCreateReq.ResolvedEnv, f.brokerMock.lastCreateReq.EnvClassifications)

	// 6. Site config missing (empty cloud_id) -> nothing, no mint call
	setExperimentOverrides(t, f.srv, map[string]bool{
		experiments.JiraIntegration: true,
	})
	f.srv.mu.Lock()
	f.srv.config.JiraConfig.CloudID = ""
	f.srv.mu.Unlock()
	agSiteMissing := f.createAgent(t, projReady.ID, "ag-site-missing", nil, "")
	f.mustCreate(t, agSiteMissing)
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
	f.mustCreate(t, agRead)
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
	require.NoError(t, f.dispatcher.DispatchAgentStart(ctx, agRead, "", false))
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
	f.mustCreate(t, agRW)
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

		f.mustCreate(t, ag)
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

		f.mustCreate(t, ag)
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

		f.mustCreate(t, ag)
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

		asa := f.createASA(t, "asa-to", "cid-to", testJiraClientSecret, store.JiraASAStateOK)
		proj := f.createProject(t, "proj-to")
		f.linkProject(t, proj.ID, asa.ID, jiraapp.AccessLevelRead)
		ag := f.createAgent(t, proj.ID, "ag-to", nil, "")

		f.mustCreate(t, ag)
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
	f.mustCreate(t, agA)
	tokA := f.brokerMock.lastCreateReq.ResolvedEnv["SCION_JIRA_ACCESS_TOKEN"]
	require.NotEmpty(t, tokA)
	assert.Equal(t, mintsAfterCreate+1, mintCount.Load())

	// Dispatch projB (same ASA + read) -> cache hit, same token, no new mint.
	f.mustCreate(t, agB)
	tokB := f.brokerMock.lastCreateReq.ResolvedEnv["SCION_JIRA_ACCESS_TOKEN"]
	assert.Equal(t, tokA, tokB)
	assert.Equal(t, mintsAfterCreate+1, mintCount.Load())

	// Dispatch projC (same ASA + read_write) -> separate cache key, 1 new mint.
	f.mustCreate(t, agC)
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
	require.NoError(t, f.dispatcher.DispatchAgentStart(ctx, agA, "", false))
	tokAAfterRotate := f.brokerMock.lastResolvedEnv["SCION_JIRA_ACCESS_TOKEN"]
	assert.Contains(t, tokAAfterRotate, "sec-v2")
	assert.NotEqual(t, tokA, tokAAfterRotate)

	// Force-delete ASA via DELETE /api/v1/jira/service-accounts/{id}?force=true -> invalidates cache and removes links.
	delRec := doRequest(t, f.srv, http.MethodDelete, "/api/v1/jira/service-accounts/"+created.ID+"?force=true", nil)
	require.Equal(t, http.StatusNoContent, delRec.Code, delRec.Body.String())

	require.NoError(t, f.dispatcher.DispatchAgentStart(ctx, agA, "", false))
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

const (
	testJiraMCPAPIKey     = "jira-rovo-mcp-rw-api-key-secret-value"
	testJiraMCPReadAPIKey = "jira-rovo-mcp-read-api-key-secret-value"
)

func newFakeAtlassianTokenServer(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/oauth/token", r.URL.Path)
		var req jiraTokenRequestCapture
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))

		w.Header().Set("Content-Type", "application/json")
		tok := "jira-rw-oauth-tok"
		scope := "read:jira-work write:jira-work read:jira-user"
		if req.Scope != "" {
			tok = "jira-read-oauth-tok"
			scope = req.Scope
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": tok,
			"token_type":   "Bearer",
			"expires_in":   3600,
			"scope":        scope,
		})
	}))
}

func TestJiraMCPInjection_AccessLevelsAndGates(t *testing.T) {
	fakeAtlassian := newFakeAtlassianTokenServer(t)
	defer fakeAtlassian.Close()

	f := newJiraDeliveryFixture(t, fakeAtlassian)
	ctx := t.Context()

	// ASA with BOTH mcp_api_key and mcp_read_api_key.
	asaBoth := f.createASA(t, "mcp-both", "cid-both", testJiraClientSecret, store.JiraASAStateOK)
	require.NoError(t, f.srv.SetJiraASASecret(ctx, asaBoth.ID, JiraASASecretFieldMCPAPIKey, testJiraMCPAPIKey, f.user.ID))
	require.NoError(t, f.srv.SetJiraASASecret(ctx, asaBoth.ID, JiraASASecretFieldMCPReadAPIKey, testJiraMCPReadAPIKey, f.user.ID))

	// ASA with ONLY mcp_api_key (no read key) — must NEVER fall back for a read project.
	asaRWOnly := f.createASA(t, "mcp-rw-only", "cid-rw-only", testJiraClientSecret, store.JiraASAStateOK)
	require.NoError(t, f.srv.SetJiraASASecret(ctx, asaRWOnly.ID, JiraASASecretFieldMCPAPIKey, testJiraMCPAPIKey, f.user.ID))

	// ASA with ONLY mcp_read_api_key (no rw key).
	asaReadOnly := f.createASA(t, "mcp-read-only", "cid-read-only", testJiraClientSecret, store.JiraASAStateOK)
	require.NoError(t, f.srv.SetJiraASASecret(ctx, asaReadOnly.ID, JiraASASecretFieldMCPReadAPIKey, testJiraMCPReadAPIKey, f.user.ID))

	// 1. cfg.MCPEnabled == false -> no MCP injection, no SCION_JIRA_MCP_TOKEN (even when both keys exist).
	projDisabled := f.createProject(t, "mcp-disabled")
	f.linkProject(t, projDisabled.ID, asaBoth.ID, store.JiraAccessLevelReadWrite)
	agDisabled := f.createAgent(t, projDisabled.ID, "ag-mcp-disabled", map[string]string{
		"SCION_JIRA_MCP_TOKEN": "spoofed-mcp-token",
	}, "")
	f.mustCreate(t, agDisabled)
	require.NotNil(t, f.brokerMock.lastCreateReq)
	assert.Equal(t, "true", f.brokerMock.lastCreateReq.ResolvedEnv["SCION_JIRA_ENABLED"])
	testutil.AssertEnvMapNotContainsKey(t, f.brokerMock.lastCreateReq.ResolvedEnv, "SCION_JIRA_MCP_TOKEN")
	assert.NotContains(t, f.brokerMock.lastCreateReq.EnvClassifications, "SCION_JIRA_MCP_TOKEN")
	if f.brokerMock.lastCreateReq.InlineConfig != nil {
		assert.NotContains(t, f.brokerMock.lastCreateReq.InlineConfig.MCPServers, jiraMCPServerName)
	}
	// Start path when MCPEnabled == false must also not inject scion-jira.
	require.NoError(t, f.dispatcher.DispatchAgentStart(ctx, agDisabled, "", false))
	testutil.AssertEnvMapNotContainsKey(t, f.brokerMock.lastResolvedEnv, "SCION_JIRA_MCP_TOKEN")
	if f.brokerMock.lastInlineConfig != nil {
		assert.NotContains(t, f.brokerMock.lastInlineConfig.MCPServers, jiraMCPServerName)
	}

	// Enable MCP with default MCPURL.
	f.srv.mu.Lock()
	f.srv.config.JiraConfig.MCPEnabled = true
	f.srv.mu.Unlock()

	// 2. read project with mcp_read_api_key present -> injects mcp_read_api_key + scion-jira on create, and SCION_JIRA_MCP_TOKEN on start & restart.
	projReadOK := f.createProject(t, "mcp-read-ok")
	f.linkProject(t, projReadOK.ID, asaBoth.ID, store.JiraAccessLevelRead)
	agReadOK := f.createAgent(t, projReadOK.ID, "ag-mcp-read-ok", nil, "")
	f.mustCreate(t, agReadOK)

	req := f.brokerMock.lastCreateReq
	require.NotNil(t, req)
	assert.Equal(t, testJiraMCPReadAPIKey, req.ResolvedEnv["SCION_JIRA_MCP_TOKEN"])
	assert.Equal(t, api.EnvKindSecretInjected, req.EnvClassifications["SCION_JIRA_MCP_TOKEN"])
	require.NotNil(t, req.InlineConfig)
	srvCfg, ok := req.InlineConfig.MCPServers[jiraMCPServerName]
	require.True(t, ok, "scion-jira MCP server must be injected into InlineConfig")
	assert.Equal(t, api.MCPTransportStreamableHTTP, srvCfg.Transport)
	assert.Equal(t, opsettings.JiraDefaultMCPURL, srvCfg.URL)
	assert.Equal(t, map[string]string{"Authorization": "Bearer ${SCION_JIRA_MCP_TOKEN}"}, srvCfg.Headers)
	assert.Equal(t, api.MCPScopeGlobal, srvCfg.Scope)

	// Literal key must NEVER appear in InlineConfig.
	inlineJSON, err := json.Marshal(req.InlineConfig)
	require.NoError(t, err)
	assert.NotContains(t, string(inlineJSON), testJiraMCPReadAPIKey)
	assert.NotContains(t, string(inlineJSON), testJiraMCPAPIKey)

	// Start path: SCION_JIRA_MCP_TOKEN delivered and classified EnvKindSecretInjected,
	// and scion-jira injected into start InlineConfig without mutating Agent.AppliedConfig.
	require.NoError(t, f.dispatcher.DispatchAgentStart(ctx, agReadOK, "", false))
	assert.Equal(t, testJiraMCPReadAPIKey, f.brokerMock.lastResolvedEnv["SCION_JIRA_MCP_TOKEN"])
	assert.Equal(t, api.EnvKindSecretInjected, f.brokerMock.lastStartExtras.EnvClassifications["SCION_JIRA_MCP_TOKEN"])
	require.NotNil(t, f.brokerMock.lastInlineConfig, "DispatchAgentStart must forward injected InlineConfig")
	startSrvCfg, ok := f.brokerMock.lastInlineConfig.MCPServers[jiraMCPServerName]
	require.True(t, ok, "DispatchAgentStart InlineConfig must contain scion-jira")
	assert.Equal(t, api.MCPTransportStreamableHTTP, startSrvCfg.Transport)
	assert.Equal(t, opsettings.JiraDefaultMCPURL, startSrvCfg.URL)
	assert.Equal(t, map[string]string{"Authorization": "Bearer ${SCION_JIRA_MCP_TOKEN}"}, startSrvCfg.Headers)
	assert.Equal(t, api.MCPScopeGlobal, startSrvCfg.Scope)
	assert.Nil(t, agReadOK.AppliedConfig.InlineConfig, "DispatchAgentStart must not mutate Agent.AppliedConfig.InlineConfig")
	startInlineJSON, err := json.Marshal(f.brokerMock.lastInlineConfig)
	require.NoError(t, err)
	assert.NotContains(t, string(startInlineJSON), testJiraMCPReadAPIKey)

	// Restart path: SCION_JIRA_MCP_TOKEN delivered and classified EnvKindSecretInjected.
	require.NoError(t, f.dispatcher.DispatchAgentRestart(ctx, agReadOK))
	assert.Equal(t, testJiraMCPReadAPIKey, f.brokerMock.lastRestartResolvedEnv["SCION_JIRA_MCP_TOKEN"])
	assert.Equal(t, api.EnvKindSecretInjected, f.brokerMock.lastRestartExtras.EnvClassifications["SCION_JIRA_MCP_TOKEN"])

	// 3. read project when mcp_read_api_key is absent (even though mcp_api_key IS present) -> NO MCP injection, NO fallback!
	projReadNoKey := f.createProject(t, "mcp-read-nokey")
	f.linkProject(t, projReadNoKey.ID, asaRWOnly.ID, store.JiraAccessLevelRead)
	agReadNoKey := f.createAgent(t, projReadNoKey.ID, "ag-mcp-read-nokey", map[string]string{
		"SCION_JIRA_MCP_TOKEN": "spoofed-read-mcp",
	}, "")
	f.mustCreate(t, agReadNoKey)
	assert.Equal(t, "true", f.brokerMock.lastCreateReq.ResolvedEnv["SCION_JIRA_ENABLED"])
	testutil.AssertEnvMapNotContainsKey(t, f.brokerMock.lastCreateReq.ResolvedEnv, "SCION_JIRA_MCP_TOKEN")
	assert.NotContains(t, f.brokerMock.lastCreateReq.EnvClassifications, "SCION_JIRA_MCP_TOKEN")
	if f.brokerMock.lastCreateReq.InlineConfig != nil {
		assert.NotContains(t, f.brokerMock.lastCreateReq.InlineConfig.MCPServers, jiraMCPServerName)
	}
	// Start path with missing read key must also not inject scion-jira.
	require.NoError(t, f.dispatcher.DispatchAgentStart(ctx, agReadNoKey, "", false))
	testutil.AssertEnvMapNotContainsKey(t, f.brokerMock.lastResolvedEnv, "SCION_JIRA_MCP_TOKEN")
	if f.brokerMock.lastInlineConfig != nil {
		assert.NotContains(t, f.brokerMock.lastInlineConfig.MCPServers, jiraMCPServerName)
	}

	// 4. read_write project with mcp_api_key present -> injects mcp_api_key + custom MCPURL.
	customMCPURL := "https://mcp.custom.example.com/v2/mcp"
	f.srv.mu.Lock()
	f.srv.config.JiraConfig.MCPURL = customMCPURL
	f.srv.mu.Unlock()

	projRWOK := f.createProject(t, "mcp-rw-ok")
	f.linkProject(t, projRWOK.ID, asaBoth.ID, store.JiraAccessLevelReadWrite)
	agRWOK := f.createAgent(t, projRWOK.ID, "ag-mcp-rw-ok", nil, "")
	f.mustCreate(t, agRWOK)
	assert.Equal(t, testJiraMCPAPIKey, f.brokerMock.lastCreateReq.ResolvedEnv["SCION_JIRA_MCP_TOKEN"])
	assert.Equal(t, api.EnvKindSecretInjected, f.brokerMock.lastCreateReq.EnvClassifications["SCION_JIRA_MCP_TOKEN"])
	require.NotNil(t, f.brokerMock.lastCreateReq.InlineConfig)
	rwSrv, ok := f.brokerMock.lastCreateReq.InlineConfig.MCPServers[jiraMCPServerName]
	require.True(t, ok)
	assert.Equal(t, customMCPURL, rwSrv.URL)
	assert.Equal(t, api.MCPTransportStreamableHTTP, rwSrv.Transport)
	assert.Equal(t, api.MCPScopeGlobal, rwSrv.Scope)
	assert.Equal(t, map[string]string{"Authorization": "Bearer ${SCION_JIRA_MCP_TOKEN}"}, rwSrv.Headers)

	// 5. read_write project when mcp_api_key is absent (even when mcp_read_api_key is present) -> NO MCP injection.
	projRWNoKey := f.createProject(t, "mcp-rw-nokey")
	f.linkProject(t, projRWNoKey.ID, asaReadOnly.ID, store.JiraAccessLevelReadWrite)
	agRWNoKey := f.createAgent(t, projRWNoKey.ID, "ag-mcp-rw-nokey", nil, "")
	f.mustCreate(t, agRWNoKey)
	assert.Equal(t, "true", f.brokerMock.lastCreateReq.ResolvedEnv["SCION_JIRA_ENABLED"])
	testutil.AssertEnvMapNotContainsKey(t, f.brokerMock.lastCreateReq.ResolvedEnv, "SCION_JIRA_MCP_TOKEN")
	assert.NotContains(t, f.brokerMock.lastCreateReq.EnvClassifications, "SCION_JIRA_MCP_TOKEN")
	if f.brokerMock.lastCreateReq.InlineConfig != nil {
		assert.NotContains(t, f.brokerMock.lastCreateReq.InlineConfig.MCPServers, jiraMCPServerName)
	}

	// Keys must never appear in logs.
	assert.NotContains(t, f.logBuf.String(), testJiraMCPAPIKey)
	assert.NotContains(t, f.logBuf.String(), testJiraMCPReadAPIKey)
}

func TestJiraMCPInjection_PreservesExplicitInlineConfigAndDoesNotMutateAppliedConfig(t *testing.T) {
	fakeAtlassian := newFakeAtlassianTokenServer(t)
	defer fakeAtlassian.Close()

	f := newJiraDeliveryFixture(t, fakeAtlassian)
	ctx := t.Context()
	f.srv.mu.Lock()
	f.srv.config.JiraConfig.MCPEnabled = true
	f.srv.mu.Unlock()

	asa := f.createASA(t, "mcp-clone", "cid-clone", testJiraClientSecret, store.JiraASAStateOK)
	require.NoError(t, f.srv.SetJiraASASecret(ctx, asa.ID, JiraASASecretFieldMCPAPIKey, testJiraMCPAPIKey, f.user.ID))

	proj := f.createProject(t, "mcp-clone-proj")
	f.linkProject(t, proj.ID, asa.ID, store.JiraAccessLevelReadWrite)

	// Case A: Agent has an existing InlineConfig with another MCP server ("custom-mcp").
	// Injected scion-jira is added alongside it, and Agent.AppliedConfig is never mutated.
	agOther := &store.Agent{
		ID:              tid("ag-mcp-other"),
		Slug:            "ag-mcp-other",
		Name:            "ag-mcp-other",
		ProjectID:       proj.ID,
		RuntimeBrokerID: f.broker.ID,
		OwnerID:         f.user.ID,
		CreatedBy:       f.user.ID,
		AppliedConfig: &store.AgentAppliedConfig{
			Env: map[string]string{"FOO": "bar"},
			InlineConfig: &api.ScionConfig{
				MCPServers: map[string]api.MCPServerConfig{
					"custom-mcp": {
						Transport: api.MCPTransportSSE,
						URL:       "https://custom.example.com/sse",
					},
				},
			},
		},
	}
	require.NoError(t, f.store.CreateAgent(ctx, agOther))

	f.mustCreate(t, agOther)
	require.NotNil(t, f.brokerMock.lastCreateReq.InlineConfig)
	assert.Contains(t, f.brokerMock.lastCreateReq.InlineConfig.MCPServers, "custom-mcp")
	assert.Contains(t, f.brokerMock.lastCreateReq.InlineConfig.MCPServers, jiraMCPServerName)

	// Verify in-memory Agent.AppliedConfig was NOT mutated.
	testutil.AssertEnvMapNotContainsKey(t, agOther.AppliedConfig.Env, "SCION_JIRA_MCP_TOKEN")
	assert.NotContains(t, agOther.AppliedConfig.InlineConfig.MCPServers, jiraMCPServerName)
	assert.Len(t, agOther.AppliedConfig.InlineConfig.MCPServers, 1)

	// Verify persisted Agent.AppliedConfig in store was NOT mutated and never contains the key.
	storedAg, err := f.store.GetAgent(ctx, agOther.ID)
	require.NoError(t, err)
	storedBytes, err := json.Marshal(storedAg.AppliedConfig)
	require.NoError(t, err)
	assert.NotContains(t, string(storedBytes), testJiraMCPAPIKey)
	assert.NotContains(t, string(storedBytes), "SCION_JIRA_MCP_TOKEN")
	assert.NotContains(t, storedAg.AppliedConfig.InlineConfig.MCPServers, jiraMCPServerName)

	// Case B: Explicit agent InlineConfig entry named "scion-jira" wins and is preserved.
	explicitEntry := api.MCPServerConfig{
		Transport: api.MCPTransportSSE,
		URL:       "https://explicit-override.example.com/mcp",
		Headers:   map[string]string{"X-Custom": "user-wins"},
		Scope:     api.MCPScopeProject,
	}
	agExplicit := &store.Agent{
		ID:              tid("ag-mcp-explicit"),
		Slug:            "ag-mcp-explicit",
		Name:            "ag-mcp-explicit",
		ProjectID:       proj.ID,
		RuntimeBrokerID: f.broker.ID,
		OwnerID:         f.user.ID,
		CreatedBy:       f.user.ID,
		AppliedConfig: &store.AgentAppliedConfig{
			InlineConfig: &api.ScionConfig{
				MCPServers: map[string]api.MCPServerConfig{
					jiraMCPServerName: explicitEntry,
				},
			},
		},
	}
	require.NoError(t, f.store.CreateAgent(ctx, agExplicit))

	f.mustCreate(t, agExplicit)
	require.NotNil(t, f.brokerMock.lastCreateReq.InlineConfig)
	assert.Equal(t, explicitEntry, f.brokerMock.lastCreateReq.InlineConfig.MCPServers[jiraMCPServerName],
		"explicit agent InlineConfig entry named scion-jira must be preserved")
	assert.Equal(t, testJiraMCPAPIKey, f.brokerMock.lastCreateReq.ResolvedEnv["SCION_JIRA_MCP_TOKEN"])
	assert.Equal(t, api.EnvKindSecretInjected, f.brokerMock.lastCreateReq.EnvClassifications["SCION_JIRA_MCP_TOKEN"])

	// Start path must also preserve the explicit agent InlineConfig entry named scion-jira
	// and never mutate Agent.AppliedConfig.InlineConfig.
	require.NoError(t, f.dispatcher.DispatchAgentStart(ctx, agExplicit, "", false))
	require.NotNil(t, f.brokerMock.lastInlineConfig)
	assert.Equal(t, explicitEntry, f.brokerMock.lastInlineConfig.MCPServers[jiraMCPServerName],
		"DispatchAgentStart must preserve explicit agent InlineConfig entry named scion-jira")
	assert.Equal(t, testJiraMCPAPIKey, f.brokerMock.lastResolvedEnv["SCION_JIRA_MCP_TOKEN"])
	assert.Equal(t, api.EnvKindSecretInjected, f.brokerMock.lastStartExtras.EnvClassifications["SCION_JIRA_MCP_TOKEN"])
	assert.Equal(t, explicitEntry, agExplicit.AppliedConfig.InlineConfig.MCPServers[jiraMCPServerName])

	// Start path for agOther adds scion-jira alongside custom-mcp without mutating Agent.AppliedConfig.
	require.NoError(t, f.dispatcher.DispatchAgentStart(ctx, agOther, "", false))
	require.NotNil(t, f.brokerMock.lastInlineConfig)
	assert.Contains(t, f.brokerMock.lastInlineConfig.MCPServers, "custom-mcp")
	assert.Contains(t, f.brokerMock.lastInlineConfig.MCPServers, jiraMCPServerName)
	assert.NotContains(t, agOther.AppliedConfig.InlineConfig.MCPServers, jiraMCPServerName)
	assert.Len(t, agOther.AppliedConfig.InlineConfig.MCPServers, 1)
}

type failingMCPKeyJiraProvider struct {
	JiraCredentialProvider
	mcpErr error
}

func (p *failingMCPKeyJiraProvider) loadJiraASAMCPKey(_ context.Context, _, _ string) (string, error) {
	return "", p.mcpErr
}

func TestJiraMCPInjection_StripsSpoofedTokenAndFailsOpenOnKeyError(t *testing.T) {
	t.Run("unexpected MCP key backend error fails open without dropping OAuth token or leaking error", func(t *testing.T) {
		fakeAtlassian := newFakeAtlassianTokenServer(t)
		defer fakeAtlassian.Close()

		f := newJiraDeliveryFixture(t, fakeAtlassian)
		ctx := t.Context()
		f.srv.mu.Lock()
		f.srv.config.JiraConfig.MCPEnabled = true
		f.srv.mu.Unlock()

		asa := f.createASA(t, "mcp-err", "cid-err", testJiraClientSecret, store.JiraASAStateOK)
		proj := f.createProject(t, "mcp-err-proj")
		f.linkProject(t, proj.ID, asa.ID, store.JiraAccessLevelReadWrite)
		ag := f.createAgent(t, proj.ID, "ag-mcp-err", map[string]string{
			"SCION_JIRA_MCP_TOKEN": "spoofed-inbound-mcp-token",
		}, "")

		const leakedErrDetail = "backend-secret-leak-sentinel-xyz"
		f.dispatcher.SetJiraCredentialProvider(&failingMCPKeyJiraProvider{
			JiraCredentialProvider: f.srv,
			mcpErr:                 errors.New(leakedErrDetail),
		})

		f.mustCreate(t, ag)
		req := f.brokerMock.lastCreateReq
		require.NotNil(t, req)
		// OAuth credentials must still be delivered.
		assert.Equal(t, "true", req.ResolvedEnv["SCION_JIRA_ENABLED"])
		assert.Equal(t, "jira-rw-oauth-tok", req.ResolvedEnv["SCION_JIRA_ACCESS_TOKEN"])
		assert.Equal(t, api.EnvKindSecretInjected, req.EnvClassifications["SCION_JIRA_ACCESS_TOKEN"])
		// MCP token and server must NOT be set, and spoofed token was stripped.
		testutil.AssertEnvMapNotContainsKey(t, req.ResolvedEnv, "SCION_JIRA_MCP_TOKEN")
		assert.NotContains(t, req.EnvClassifications, "SCION_JIRA_MCP_TOKEN")
		if req.InlineConfig != nil {
			assert.NotContains(t, req.InlineConfig.MCPServers, jiraMCPServerName)
		}
		// Secret-free warning log and audit record emitted.
		assert.Contains(t, f.logBuf.String(), "jira_mcp_key_lookup_failed")
		assert.NotContains(t, f.logBuf.String(), leakedErrDetail)

		require.Eventually(t, func() bool {
			recs, _, listErr := f.store.ListMutationAudits(ctx, store.MutationAuditFilter{
				MutationType: "jira.credential_delivery.failed",
				TargetID:     ag.ID,
				Limit:        10,
			})
			if listErr != nil || len(recs) == 0 {
				return false
			}
			assert.Contains(t, recs[0].AfterSummary, "jira_mcp_key_lookup_failed")
			assert.NotContains(t, recs[0].AfterSummary, leakedErrDetail)
			return true
		}, 2*time.Second, 20*time.Millisecond)
	})

	t.Run("spoofed SCION_JIRA_MCP_TOKEN is stripped on mint failure and unlinked no-op", func(t *testing.T) {
		fakeAtlassian := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"invalid_client"}`))
		}))
		defer fakeAtlassian.Close()

		f := newJiraDeliveryFixture(t, fakeAtlassian)
		ctx := t.Context()
		f.srv.mu.Lock()
		f.srv.config.JiraConfig.MCPEnabled = true
		f.srv.mu.Unlock()

		asa := f.createASA(t, "mcp-mintfail", "cid-mintfail", testJiraClientSecret, store.JiraASAStateOK)
		require.NoError(t, f.srv.SetJiraASASecret(ctx, asa.ID, JiraASASecretFieldMCPAPIKey, testJiraMCPAPIKey, f.user.ID))

		proj := f.createProject(t, "mcp-mintfail-proj")
		f.linkProject(t, proj.ID, asa.ID, store.JiraAccessLevelReadWrite)
		ag := f.createAgent(t, proj.ID, "ag-mcp-mintfail", map[string]string{
			"SCION_JIRA_MCP_TOKEN": "spoofed-mcp-on-mint-fail",
		}, "")

		f.mustCreate(t, ag)
		assertNoScionJiraEnv(t, f.brokerMock.lastCreateReq.ResolvedEnv, f.brokerMock.lastCreateReq.EnvClassifications)
		if f.brokerMock.lastCreateReq.InlineConfig != nil {
			assert.NotContains(t, f.brokerMock.lastCreateReq.InlineConfig.MCPServers, jiraMCPServerName)
		}

		// Unlinked project also strips spoofed SCION_JIRA_MCP_TOKEN.
		projUnlinked := f.createProject(t, "mcp-unlinked-proj")
		agUnlinked := f.createAgent(t, projUnlinked.ID, "ag-mcp-unlinked", map[string]string{
			"SCION_JIRA_MCP_TOKEN": "spoofed-mcp-unlinked",
		}, "")
		f.mustCreate(t, agUnlinked)
		assertNoScionJiraEnv(t, f.brokerMock.lastCreateReq.ResolvedEnv, f.brokerMock.lastCreateReq.EnvClassifications)
	})
}

func TestJiraMCPInjection_TemplateValidationWarnsWithoutRejecting(t *testing.T) {
	srv, _ := testServer(t)
	setExperimentOverrides(t, srv, map[string]bool{
		experiments.TemplateConfigValidation: true,
	})

	var logBuf bytes.Buffer
	prevLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(prevLogger) })

	yamlWithReserved := []byte("default_harness_config: claude\nmcp_servers:\n  scion-jira:\n    transport: streamable-http\n    url: https://example.com/mcp\n")
	err := srv.validateTemplateAgentConfigBytes(t.Context(), "jira-tpl", "scion-agent.yaml", yamlWithReserved)
	assert.NoError(t, err, "reserved scion-jira MCP server name in template must warn without rejecting commit")
	assert.Contains(t, logBuf.String(), "mcp_servers/scion-jira", "template validation must emit a warning log for reserved scion-jira name")
}

func TestJiraMCPInjection_EndToEndApplyMCPSettings(t *testing.T) {
	fakeAtlassian := newFakeAtlassianTokenServer(t)
	defer fakeAtlassian.Close()

	f := newJiraDeliveryFixture(t, fakeAtlassian)
	ctx := t.Context()
	f.srv.mu.Lock()
	f.srv.config.JiraConfig.MCPEnabled = true
	f.srv.mu.Unlock()

	asa := f.createASA(t, "mcp-e2e", "cid-e2e", testJiraClientSecret, store.JiraASAStateOK)
	require.NoError(t, f.srv.SetJiraASASecret(ctx, asa.ID, JiraASASecretFieldMCPAPIKey, testJiraMCPAPIKey, f.user.ID))

	proj := f.createProject(t, "mcp-e2e-proj")
	f.linkProject(t, proj.ID, asa.ID, store.JiraAccessLevelReadWrite)
	ag := f.createAgent(t, proj.ID, "ag-mcp-e2e", nil, "")

	// 1. Dispatch through HTTPAgentDispatcher.
	f.mustCreate(t, ag)
	createReq := f.brokerMock.lastCreateReq
	require.NotNil(t, createReq)
	require.NotNil(t, createReq.InlineConfig)
	assert.Equal(t, testJiraMCPAPIKey, createReq.ResolvedEnv["SCION_JIRA_MCP_TOKEN"])
	assert.Equal(t, api.EnvKindSecretInjected, createReq.EnvClassifications["SCION_JIRA_MCP_TOKEN"])

	// 2. Merge template config (which even defines a conflicting scion-jira entry)
	// with the Hub's InlineConfig override via config.MergeScionConfig.
	templateCfg := &api.ScionConfig{
		MCPServers: map[string]api.MCPServerConfig{
			"scion-jira": {
				Transport: api.MCPTransportSSE,
				URL:       "https://stale-template.example.com/mcp",
			},
			"template-tool": {
				Transport: api.MCPTransportStdio,
				Command:   "template-mcp",
			},
		},
	}
	mergedCfg := config.MergeScionConfig(templateCfg, createReq.InlineConfig)
	require.NotNil(t, mergedCfg)

	// 3. Stage MCP settings using the real ContainerScriptHarness.ApplyMCPSettings.
	hcDir := t.TempDir()
	h, err := harness.NewContainerScriptHarness(hcDir, config.HarnessConfigEntry{
		Harness:     "claude",
		Provisioner: &config.HarnessProvisionerConfig{Type: "container-script", Command: []string{"python3", "provision.py"}},
	})
	require.NoError(t, err)

	agentHome := t.TempDir()
	require.NoError(t, h.ApplyMCPSettings(agentHome, mergedCfg.MCPServers))

	// 4. Verify staged mcp-servers.json contains scion-jira with env placeholder (never literal secret).
	mcpInputPath := filepath.Join(agentHome, ".scion", "harness", "inputs", "mcp-servers.json")
	stagedBytes, err := os.ReadFile(mcpInputPath)
	require.NoError(t, err)
	assert.NotContains(t, string(stagedBytes), testJiraMCPAPIKey, "literal MCP API key must never be written to mcp-servers.json")

	var stagedPayload struct {
		SchemaVersion int                            `json:"schema_version"`
		MCPServers    map[string]api.MCPServerConfig `json:"mcp_servers"`
	}
	require.NoError(t, json.Unmarshal(stagedBytes, &stagedPayload))
	assert.Contains(t, stagedPayload.MCPServers, "template-tool")
	jiraMCP, ok := stagedPayload.MCPServers[jiraMCPServerName]
	require.True(t, ok, "ApplyMCPSettings output must contain scion-jira")
	assert.Equal(t, api.MCPTransportStreamableHTTP, jiraMCP.Transport)
	assert.Equal(t, opsettings.JiraDefaultMCPURL, jiraMCP.URL)
	assert.Equal(t, api.MCPScopeGlobal, jiraMCP.Scope)
	assert.Equal(t, "Bearer ${SCION_JIRA_MCP_TOKEN}", jiraMCP.Headers["Authorization"])

	// 5. Confirm header interpolation against the agent's ResolvedEnv yields "Bearer <key>".
	interpolated := os.Expand(jiraMCP.Headers["Authorization"], func(k string) string {
		return createReq.ResolvedEnv[k]
	})
	assert.Equal(t, "Bearer "+testJiraMCPAPIKey, interpolated)

	// 6. If python3 and harnesses/claude/provision.py are available, also verify the
	// container-side Claude provisioner translates mcp-servers.json into .claude.json.
	pyPath, pyErr := exec.LookPath("python3")
	claudeProvisionPath := filepath.Join("..", "..", "harnesses", "claude", "provision.py")
	if pyErr == nil {
		if _, statErr := os.Stat(claudeProvisionPath); statErr == nil {
			bundleDir := filepath.Join(agentHome, ".scion", "harness")
			require.NoError(t, os.MkdirAll(filepath.Join(bundleDir, "outputs"), 0755))
			require.NoError(t, os.MkdirAll(filepath.Join(bundleDir, "secrets"), 0700))
			require.NoError(t, os.WriteFile(filepath.Join(bundleDir, "scion_harness.py"), harness.SharedHarnessHelperSource(), 0644))
			require.NoError(t, os.WriteFile(filepath.Join(agentHome, ".claude.json"), []byte(`{}`), 0644))

			manifest := map[string]any{
				"schema_version":     1,
				"command":            "provision",
				"agent_name":         ag.Slug,
				"agent_home":         agentHome,
				"agent_workspace":    "/workspace",
				"harness_bundle_dir": bundleDir,
				"harness_config":     map[string]any{"harness": "claude"},
				"inputs":             map[string]any{"mcp_servers": mcpInputPath},
				"outputs": map[string]any{
					"env":           filepath.Join(bundleDir, "outputs", "env.json"),
					"resolved_auth": filepath.Join(bundleDir, "outputs", "resolved-auth.json"),
				},
				"platform": map[string]any{"goos": "linux", "goarch": "amd64"},
			}
			manifestBytes, mErr := json.MarshalIndent(manifest, "", "  ")
			require.NoError(t, mErr)
			manifestPath := filepath.Join(bundleDir, "manifest.json")
			require.NoError(t, os.WriteFile(manifestPath, manifestBytes, 0644))

			candidates := map[string]any{
				"schema_version":  1,
				"explicit_type":   "",
				"resolved_method": "container-script",
				"env_vars":        []string{"ANTHROPIC_API_KEY"},
				"files":           []any{},
			}
			candBytes, cErr := json.MarshalIndent(candidates, "", "  ")
			require.NoError(t, cErr)
			require.NoError(t, os.WriteFile(filepath.Join(bundleDir, "inputs", "auth-candidates.json"), candBytes, 0644))

			cmd := exec.Command(pyPath, claudeProvisionPath, "--manifest", manifestPath)
			cmd.Env = append(os.Environ(),
				"HOME="+agentHome,
				"PYTHONDONTWRITEBYTECODE=1",
				"SCION_JIRA_MCP_TOKEN="+createReq.ResolvedEnv["SCION_JIRA_MCP_TOKEN"],
			)
			out, runErr := cmd.CombinedOutput()
			require.NoError(t, runErr, "claude provision.py failed: %s", string(out))

			claudeBytes, rErr := os.ReadFile(filepath.Join(agentHome, ".claude.json"))
			require.NoError(t, rErr)
			assert.NotContains(t, string(claudeBytes), testJiraMCPAPIKey, "literal MCP API key must not be persisted into .claude.json")

			var claudeCfg map[string]any
			require.NoError(t, json.Unmarshal(claudeBytes, &claudeCfg))
			mcpBlock, ok := claudeCfg["mcpServers"].(map[string]any)
			require.True(t, ok, ".claude.json must contain mcpServers")
			entry, ok := mcpBlock[jiraMCPServerName].(map[string]any)
			require.True(t, ok, ".claude.json mcpServers must contain scion-jira")
			assert.Equal(t, "streamable-http", entry["type"])
			assert.Equal(t, opsettings.JiraDefaultMCPURL, entry["url"])
			headers, ok := entry["headers"].(map[string]any)
			require.True(t, ok)
			authHeader, _ := headers["Authorization"].(string)
			assert.Equal(t, "Bearer ${SCION_JIRA_MCP_TOKEN}", authHeader)
			assert.Equal(t, "Bearer "+testJiraMCPAPIKey, os.Expand(authHeader, func(k string) string {
				return createReq.ResolvedEnv[k]
			}))
		}
	}
}

// TestJiraTokenDelivery_RejectsInvalidAccessLevel verifies the C1 LOW-1
// carry-forward: deliverJira fails closed without calling Atlassian when
// link.AccessLevel is empty or an unknown value.
func TestJiraTokenDelivery_RejectsInvalidAccessLevel(t *testing.T) {
	for _, badLevel := range []string{"", "admin", "read-write"} {
		t.Run("level_"+badLevel, func(t *testing.T) {
			ctx := t.Context()
			var mintCalls atomic.Int32
			fakeAtlassian := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mintCalls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"access_token": "should-never-be-minted",
					"token_type":   "Bearer",
					"expires_in":   3600,
				})
			}))
			defer fakeAtlassian.Close()

			f := newJiraDeliveryFixture(t, fakeAtlassian)
			asa := f.createASA(t, "low1-asa", "client-low1", testJiraClientSecret, store.JiraASAStateOK)
			proj := f.createProject(t, "low1-proj")
			f.linkProject(t, proj.ID, asa.ID, store.JiraAccessLevelRead)
			f.bindJiraProject(t, proj.ID, testJiraCloudID, "10001", "ENG", asa.ID, "")
			ag := f.createAgent(t, proj.ID, "low1-agent", nil, "claude")

			// Bypass Ent Go-level enum validation to simulate DB corruption or a
			// non-Ent store returning an empty/unknown access level.
			db := f.store.(*entadapter.CompositeStore).DB()
			_, err := db.ExecContext(ctx, "UPDATE jira_project_links SET access_level = ? WHERE project_id = ?", badLevel, proj.ID)
			require.NoError(t, err)

			// Dispatch still succeeds (fail-open for agent launch) with zero SCION_JIRA_*
			// keys and zero Atlassian mint calls.
			f.mustCreate(t, ag)
			assert.Equal(t, int32(0), mintCalls.Load(), "must not mint when link.AccessLevel is %q", badLevel)

			createReq := f.brokerMock.lastCreateReq
			require.NotNil(t, createReq)
			for k := range createReq.ResolvedEnv {
				assert.False(t, strings.HasPrefix(k, "SCION_JIRA_"), "unexpected Jira env %s on invalid access_level %q", k, badLevel)
			}
		})
	}
}

func (f *jiraDeliveryFixture) grantStanding(t *testing.T, ag *store.Agent) {
	t.Helper()
	ctx := t.Context()
	rd, err := f.store.GetRoleDefinitionByName(ctx, "project-owner", store.RoleScopeProject)
	require.NoError(t, err)
	_, err = f.store.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: rd.ID,
		PrincipalType:    "user",
		PrincipalID:      f.user.ID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          ag.ProjectID,
		CreatedBy:        "test",
	})
	if err != nil && !errors.Is(err, store.ErrAlreadyExists) {
		require.NoError(t, err)
	}
	require.NoError(t, f.store.CreateDelegationEdge(ctx, &store.DelegationEdge{
		DelegatorType: store.DelegationPrincipalUser,
		DelegatorID:   f.user.ID,
		DelegateType:  store.DelegationPrincipalAgent,
		DelegateID:    ag.ID,
		ScopeType:     store.RoleScopeProject,
		ScopeID:       ag.ProjectID,
		Role:          string(AgentRoleFull),
		Active:        true,
	}))
}

// TestHandleAgentJiraTokenRefresh_AuthzAndGating verifies experiment gating,
// authentication, self-access enforcement, scope check, shell-agent refusal,
// and agent standing enforcement on POST /api/v1/agents/{id}/jira-token.
func TestHandleAgentJiraTokenRefresh_AuthzAndGating(t *testing.T) {
	ctx := t.Context()
	fakeAtlassian := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "jira-refreshed-tok-authz",
			"token_type":   "Bearer",
			"expires_in":   3600,
		})
	}))
	defer fakeAtlassian.Close()

	f := newJiraDeliveryFixture(t, fakeAtlassian)
	asa := f.createASA(t, "authz-asa", "client-authz", testJiraClientSecret, store.JiraASAStateOK)
	proj := f.createProject(t, "authz-proj")
	f.linkProject(t, proj.ID, asa.ID, store.JiraAccessLevelRead)
	f.bindJiraProject(t, proj.ID, testJiraCloudID, "10001", "ENG", asa.ID, "")

	ag := f.createAgent(t, proj.ID, "authz-agent", nil, "claude")
	f.grantStanding(t, ag)
	otherAg := f.createAgent(t, proj.ID, "other-agent", nil, "claude")
	f.grantStanding(t, otherAg)
	shellAg := f.createAgent(t, proj.ID, "shell-agent", nil, config.ShellHarnessConfigName)
	f.grantStanding(t, shellAg)

	refreshTok := f.srv.generateRecordedAgentToken(t, ag.ID, proj.ID, []AgentTokenScope{ScopeAgentTokenRefresh}, nil)
	noScopeTok := f.srv.generateRecordedAgentToken(t, ag.ID, proj.ID, []AgentTokenScope{ScopeAgentStatusUpdate}, nil)
	shellTok := f.srv.generateRecordedAgentToken(t, shellAg.ID, proj.ID, []AgentTokenScope{ScopeAgentTokenRefresh}, nil)

	// 1. Unauthenticated / user-auth request -> 401.
	t.Run("unauthenticated_401", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+ag.ID+"/jira-token", nil)
		rec := httptest.NewRecorder()
		f.srv.Handler().ServeHTTP(rec, req)
		assert.Equal(t, http.StatusUnauthorized, rec.Code, rec.Body.String())
	})

	t.Run("user_auth_401", func(t *testing.T) {
		rec := doRequest(t, f.srv, http.MethodPost, "/api/v1/agents/"+ag.ID+"/jira-token", nil)
		assert.Equal(t, http.StatusUnauthorized, rec.Code, rec.Body.String())
	})

	// 2. Another agent's ID -> 403.
	t.Run("other_agent_403", func(t *testing.T) {
		rec := doRequestWithAgentToken(t, f.srv, http.MethodPost, "/api/v1/agents/"+otherAg.ID+"/jira-token", nil, refreshTok)
		assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	})

	// 3. Missing ScopeAgentTokenRefresh -> 403.
	t.Run("missing_scope_403", func(t *testing.T) {
		rec := doRequestWithAgentToken(t, f.srv, http.MethodPost, "/api/v1/agents/"+ag.ID+"/jira-token", nil, noScopeTok)
		assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	})

	// 4. Shell execution container -> 403.
	t.Run("shell_agent_403", func(t *testing.T) {
		rec := doRequestWithAgentToken(t, f.srv, http.MethodPost, "/api/v1/agents/"+shellAg.ID+"/jira-token", nil, shellTok)
		assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	})

	// 5. Experiment off -> 404 even with valid agent token.
	t.Run("experiment_off_404", func(t *testing.T) {
		setExperimentOverrides(t, f.srv, map[string]bool{
			experiments.JiraIntegration: false,
		})
		defer setExperimentOverrides(t, f.srv, map[string]bool{
			experiments.JiraIntegration: true,
		})
		rec := doRequestWithAgentToken(t, f.srv, http.MethodPost, "/api/v1/agents/"+ag.ID+"/jira-token", nil, refreshTok)
		assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	})

	// 6. Own agent with valid scope succeeds -> 200 with expected JSON payload.
	t.Run("own_agent_200", func(t *testing.T) {
		rec := doRequestWithAgentToken(t, f.srv, http.MethodPost, "/api/v1/agents/"+ag.ID+"/jira-token", nil, refreshTok)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		var resp struct {
			Token     string `json:"token"`
			ExpiresAt string `json:"expires_at"`
			CloudID   string `json:"cloud_id"`
			APIBase   string `json:"api_base"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Equal(t, "jira-refreshed-tok-authz", resp.Token)
		assert.Equal(t, testJiraCloudID, resp.CloudID)
		assert.Equal(t, "https://api.atlassian.com/ex/jira/"+testJiraCloudID, resp.APIBase)
		parsedExp, err := time.Parse(time.RFC3339, resp.ExpiresAt)
		require.NoError(t, err)
		assert.Equal(t, f.now.Add(time.Hour), parsedExp)
	})

	// 7. Agent not in good standing (creator suspended) -> 403.
	t.Run("agent_not_in_good_standing_403", func(t *testing.T) {
		suspendedUser := &store.User{
			ID:          tid("suspended-jira-user"),
			Email:       "suspended-jira@example.com",
			DisplayName: "Suspended User",
			Role:        store.UserRoleMember,
			Status:      "suspended",
		}
		require.NoError(t, f.store.CreateUser(ctx, suspendedUser))
		orphanedAg := f.createAgent(t, proj.ID, "orphaned-jira-agent", nil, "claude")
		orphanedAg.CreatedBy = suspendedUser.ID
		require.NoError(t, f.store.UpdateAgent(ctx, orphanedAg))
		require.NoError(t, f.store.CreateDelegationEdge(ctx, &store.DelegationEdge{
			DelegatorType: store.DelegationPrincipalUser,
			DelegatorID:   suspendedUser.ID,
			DelegateType:  store.DelegationPrincipalAgent,
			DelegateID:    orphanedAg.ID,
			ScopeType:     store.RoleScopeProject,
			ScopeID:       proj.ID,
			Role:          string(AgentRoleFull),
			Active:        true,
		}))
		orphanedTok := f.srv.generateRecordedAgentToken(t, orphanedAg.ID, proj.ID, []AgentTokenScope{ScopeAgentTokenRefresh}, nil)
		rec := doRequestWithAgentToken(t, f.srv, http.MethodPost, "/api/v1/agents/"+orphanedAg.ID+"/jira-token", nil, orphanedTok)
		assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	})
}

// TestHandleAgentJiraTokenRefresh_LinkBindingsAndASAState verifies live
// re-checks on every call: deleted link, non-OK bindings (site_mismatch,
// reproof_required, proof_failed), zero bindings allowed, ASA auth_failed,
// and C1 LOW-1 fail-closed access-level validation.
func TestHandleAgentJiraTokenRefresh_LinkBindingsAndASAState(t *testing.T) {
	ctx := t.Context()
	var mintCalls atomic.Int32
	fakeAtlassian := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mintCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "jira-tok-state",
			"token_type":   "Bearer",
			"expires_in":   3600,
		})
	}))
	defer fakeAtlassian.Close()

	f := newJiraDeliveryFixture(t, fakeAtlassian)
	asa := f.createASA(t, "state-asa", "client-state", testJiraClientSecret, store.JiraASAStateOK)
	otherASA := f.createASA(t, "other-state-asa", "client-other-state", testJiraClientSecret, store.JiraASAStateOK)
	proj := f.createProject(t, "state-proj")
	f.linkProject(t, proj.ID, asa.ID, store.JiraAccessLevelRead)
	ag := f.createAgent(t, proj.ID, "state-agent", nil, "claude")
	f.grantStanding(t, ag)
	tok := f.srv.generateRecordedAgentToken(t, ag.ID, proj.ID, []AgentTokenScope{ScopeAgentTokenRefresh}, nil)

	// Zero bindings on a linked project is allowed (consistent with deliverJira).
	rec := doRequestWithAgentToken(t, f.srv, http.MethodPost, "/api/v1/agents/"+ag.ID+"/jira-token", nil, tok)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, int32(1), mintCalls.Load())

	// Site-mismatched binding only -> 422.
	f.bindJiraProject(t, proj.ID, testJiraOtherCloudID, "10001", "OLD", asa.ID, "")
	rec = doRequestWithAgentToken(t, f.srv, http.MethodPost, "/api/v1/agents/"+ag.ID+"/jira-token", nil, tok)
	assert.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())

	// reproof_required binding (verified by another ASA) -> 422.
	_, err := f.store.MutateJiraProjectLink(ctx, proj.ID, store.JiraProjectLinkMutation{
		Kind:          store.JiraLinkMutationUnbind,
		JiraProjectID: "10001",
	})
	require.NoError(t, err)
	f.bindJiraProject(t, proj.ID, testJiraCloudID, "10002", "REPROOF", otherASA.ID, "")
	rec = doRequestWithAgentToken(t, f.srv, http.MethodPost, "/api/v1/agents/"+ag.ID+"/jira-token", nil, tok)
	assert.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())

	// proof_failed binding -> 422.
	_, err = f.store.MutateJiraProjectLink(ctx, proj.ID, store.JiraProjectLinkMutation{
		Kind:          store.JiraLinkMutationUnbind,
		JiraProjectID: "10002",
	})
	require.NoError(t, err)
	f.bindJiraProject(t, proj.ID, testJiraCloudID, "10003", "FAIL", asa.ID, jiraapp.ErrCodeProjectNotVisible)
	rec = doRequestWithAgentToken(t, f.srv, http.MethodPost, "/api/v1/agents/"+ag.ID+"/jira-token", nil, tok)
	assert.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())

	// Add an OK binding -> succeeds again.
	f.bindJiraProject(t, proj.ID, testJiraCloudID, "10004", "GOOD", asa.ID, "")
	rec = doRequestWithAgentToken(t, f.srv, http.MethodPost, "/api/v1/agents/"+ag.ID+"/jira-token", nil, tok)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	// ASA in auth_failed state -> 422.
	applied, err := f.store.UpdateJiraServiceAccountStatus(ctx, asa.ID, store.JiraServiceAccountStatusUpdate{
		Status: store.JiraServiceAccountStatus{
			State:         store.JiraASAStateAuthFailed,
			LastErrorCode: jiraapp.ErrCodeASAAuthFailed,
		},
		CheckedAt: f.now.Add(time.Minute),
	})
	require.NoError(t, err)
	require.True(t, applied)
	rec = doRequestWithAgentToken(t, f.srv, http.MethodPost, "/api/v1/agents/"+ag.ID+"/jira-token", nil, tok)
	assert.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())

	// Restore ASA to OK, then test C1 LOW-1 fail-closed access-level validation.
	applied, err = f.store.UpdateJiraServiceAccountStatus(ctx, asa.ID, store.JiraServiceAccountStatusUpdate{
		Status: store.JiraServiceAccountStatus{
			State: store.JiraASAStateOK,
		},
		CheckedAt: f.now.Add(2 * time.Minute),
	})
	require.NoError(t, err)
	require.True(t, applied)
	db := f.store.(*entadapter.CompositeStore).DB()
	beforeCalls := mintCalls.Load()
	for _, badLevel := range []string{"", "superadmin"} {
		_, err = db.ExecContext(ctx, "UPDATE jira_project_links SET access_level = ? WHERE project_id = ?", badLevel, proj.ID)
		require.NoError(t, err)
		rec = doRequestWithAgentToken(t, f.srv, http.MethodPost, "/api/v1/agents/"+ag.ID+"/jira-token", nil, tok)
		assert.Equal(t, http.StatusUnprocessableEntity, rec.Code, "level=%q body=%s", badLevel, rec.Body.String())
	}
	assert.Equal(t, beforeCalls, mintCalls.Load(), "invalid access_level must never invoke token minter")

	// Restore valid access_level, then delete the project Jira link -> 404.
	_, err = db.ExecContext(ctx, "UPDATE jira_project_links SET access_level = ? WHERE project_id = ?", store.JiraAccessLevelRead, proj.ID)
	require.NoError(t, err)
	require.NoError(t, f.store.DeleteJiraProjectLink(ctx, proj.ID))
	rec = doRequestWithAgentToken(t, f.srv, http.MethodPost, "/api/v1/agents/"+ag.ID+"/jira-token", nil, tok)
	assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
}

// TestHandleAgentJiraTokenRefresh_DynamicReflection verifies that access-level
// changes (read_write <-> read) and ASA reassignments take effect immediately
// on the very next POST /api/v1/agents/{id}/jira-token call.
func TestHandleAgentJiraTokenRefresh_DynamicReflection(t *testing.T) {
	ctx := t.Context()
	var mu sync.Mutex
	var captures []jiraTokenRequestCapture
	fakeAtlassian := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req jiraTokenRequestCapture
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		captures = append(captures, req)
		n := len(captures)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "tok-" + req.ClientID + "-" + req.Scope + "-" + string(rune('0'+n)),
			"token_type":   "Bearer",
			"expires_in":   3600,
		})
	}))
	defer fakeAtlassian.Close()

	f := newJiraDeliveryFixture(t, fakeAtlassian)
	asa1 := f.createASA(t, "dyn-asa-1", "client-asa-1", testJiraClientSecret, store.JiraASAStateOK)
	asa2 := f.createASA(t, "dyn-asa-2", "client-asa-2", testJiraClientSecret, store.JiraASAStateOK)
	proj := f.createProject(t, "dyn-proj")
	f.linkProject(t, proj.ID, asa1.ID, store.JiraAccessLevelReadWrite)
	ag := f.createAgent(t, proj.ID, "dyn-agent", nil, "claude")
	f.grantStanding(t, ag)
	tok := f.srv.generateRecordedAgentToken(t, ag.ID, proj.ID, []AgentTokenScope{ScopeAgentTokenRefresh}, nil)

	// 1. Initial call: ASA 1, read_write (unscoped mint).
	rec := doRequestWithAgentToken(t, f.srv, http.MethodPost, "/api/v1/agents/"+ag.ID+"/jira-token", nil, tok)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	mu.Lock()
	require.Len(t, captures, 1)
	assert.Equal(t, "client-asa-1", captures[0].ClientID)
	assert.Equal(t, "", captures[0].Scope, "read_write should request unscoped token")
	mu.Unlock()

	// 2. Downgrade project link to read -> next call immediately requests read scope.
	curLink, err := f.store.GetJiraProjectLink(ctx, proj.ID)
	require.NoError(t, err)
	assignRes, err := f.store.MutateJiraProjectLink(ctx, proj.ID, store.JiraProjectLinkMutation{
		Kind:             store.JiraLinkMutationAssign,
		ServiceAccountID: asa1.ID,
		AccessLevel:      store.JiraAccessLevelRead,
		ExpectedUpdated:  curLink.Updated,
	})
	require.NoError(t, err)

	rec = doRequestWithAgentToken(t, f.srv, http.MethodPost, "/api/v1/agents/"+ag.ID+"/jira-token", nil, tok)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	mu.Lock()
	require.Len(t, captures, 2)
	assert.Equal(t, "client-asa-1", captures[1].ClientID)
	assert.Equal(t, jiraapp.ReadScopes, captures[1].Scope, "read should request narrowed read scopes")
	mu.Unlock()

	// 3. Reassign project link to ASA 2 with read_write -> next call immediately uses ASA 2.
	_, err = f.store.MutateJiraProjectLink(ctx, proj.ID, store.JiraProjectLinkMutation{
		Kind:             store.JiraLinkMutationAssign,
		ServiceAccountID: asa2.ID,
		AccessLevel:      store.JiraAccessLevelReadWrite,
		ExpectedUpdated:  assignRes.Link.Updated,
	})
	require.NoError(t, err)

	rec = doRequestWithAgentToken(t, f.srv, http.MethodPost, "/api/v1/agents/"+ag.ID+"/jira-token", nil, tok)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	mu.Lock()
	require.Len(t, captures, 3)
	assert.Equal(t, "client-asa-2", captures[2].ClientID)
	assert.Equal(t, "", captures[2].Scope)
	mu.Unlock()
}
