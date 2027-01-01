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
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/knadh/koanf/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/apiratelimit"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
)

func setAPIRateLimitExperiments(t *testing.T, srv *Server, apiRateLimitsOn, usageLedgerOn, tokenBudgetsOn bool) {
	t.Helper()
	var active []experiments.Experiment
	for _, e := range experiments.Default().All() {
		switch e.Name {
		case experiments.APIRateLimits:
			e.Default = apiRateLimitsOn
		case experiments.TokenomicsUsageLedger:
			e.Default = usageLedgerOn
		case experiments.TokenomicsTokenBudgets:
			e.Default = tokenBudgetsOn
		}
		active = append(active, e)
	}
	reg, err := experiments.NewRegistry(active, nil)
	require.NoError(t, err)
	srv.experiments = reg
}

func attachOperationalSettingsForRateLimitTest(t *testing.T, srv *Server, st store.Store) *OperationalSettings {
	t.Helper()
	ops := NewOperationalSettings(st, koanf.New("."), koanf.New("."))
	ops.server = srv
	_, err := ops.Refresh(context.Background())
	require.NoError(t, err)
	srv.SetOperationalSettings(ops)
	return ops
}

func createRateLimitTestUser(t *testing.T, st store.Store, email, role string) *store.User {
	t.Helper()
	ctx := context.Background()
	u := &store.User{
		ID:          uuid.NewString(),
		Email:       email,
		DisplayName: email,
		Role:        role,
		Status:      "active",
	}
	require.NoError(t, st.CreateUser(ctx, u))
	if role == store.UserRoleAdmin {
		hubAdminRole, err := st.GetRoleDefinitionByName(ctx, store.SystemRoleHubAdmin, store.RoleScopeSystem)
		require.NoError(t, err)
		_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
			ID:               uuid.NewString(),
			PrincipalType:    "user",
			PrincipalID:      u.ID,
			RoleDefinitionID: hubAdminRole.ID,
			ScopeType:        store.RoleScopeSystem,
			ScopeID:          "",
		})
		require.NoError(t, err)
	}
	return u
}

func createRateLimitTestProject(t *testing.T, st store.Store, name string, owner *store.User) *store.Project {
	t.Helper()
	ctx := context.Background()
	proj := &store.Project{
		ID:      uuid.NewString(),
		Name:    name,
		Slug:    name + "-" + uuid.NewString()[:8],
		OwnerID: owner.ID,
	}
	require.NoError(t, st.CreateProject(ctx, proj))
	ownerRole, err := st.GetRoleDefinitionByName(ctx, store.ProjectRoleOwner, store.RoleScopeProject)
	require.NoError(t, err)
	_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
		ID:               uuid.NewString(),
		PrincipalType:    "user",
		PrincipalID:      owner.ID,
		RoleDefinitionID: ownerRole.ID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          proj.ID,
	})
	require.NoError(t, err)
	return proj
}

func doRequestWithBearerToken(t *testing.T, srv *Server, method, path, token string, body interface{}) *httptest.ResponseRecorder {
	t.Helper()
	var bodyReader *bytes.Reader
	if body != nil {
		b, err := json.Marshal(body)
		require.NoError(t, err)
		bodyReader = bytes.NewReader(b)
	} else {
		bodyReader = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, bodyReader)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func assertRateLimited429(t *testing.T, rec *httptest.ResponseRecorder, wantScope, wantLimit, wantScopeID string, wantRPM int) {
	t.Helper()
	require.Equal(t, http.StatusTooManyRequests, rec.Code, "body: %s", rec.Body.String())
	assert.NotEmpty(t, rec.Header().Get("Retry-After"))
	assert.Equal(t, wantScope, rec.Header().Get("X-RateLimit-Scope"))
	assert.NotEmpty(t, rec.Header().Get("X-RateLimit-Limit"))

	var env apierr.ErrorResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &env))
	assert.Equal(t, apierr.ErrCodeRateLimited, env.Error.Code)
	assert.Contains(t, env.Error.Message, wantLimit)
	assert.Equal(t, wantLimit, env.Error.Details["limit"])
	assert.Equal(t, wantScope, env.Error.Details["scope"])
	assert.Equal(t, float64(wantRPM), env.Error.Details["requestsPerMinute"])
	if wantScope == apiratelimit.ScopeProject {
		assert.Equal(t, wantScopeID, env.Error.Details["scopeId"])
	} else {
		_, hasScopeID := env.Error.Details["scopeId"]
		assert.False(t, hasScopeID, "hub 429 must omit scopeId")
	}
}

func TestAPIRateLimit_DefaultOffNoOp(t *testing.T) {
	srv, st := testServer(t)
	user := createRateLimitTestUser(t, st, "rl-off@example.com", store.UserRoleMember)
	proj := createRateLimitTestProject(t, st, "rl-off-proj", user)

	// Configure a very tight limit while experiment remains off (default false).
	srv.apiRateLimiter.UpdateConfig(apiratelimit.Config{
		HubRequestsPerMinute:            1,
		HubBurst:                        1,
		DefaultProjectRequestsPerMinute: 1,
		DefaultProjectBurst:             1,
	})

	for i := range 5 {
		rec := doRequestAsUser(t, srv, user, http.MethodGet, "/api/v1/projects/"+proj.ID+"/agents", nil)
		require.Equal(t, http.StatusOK, rec.Code, "request %d must pass while hub.api_rate_limits is off", i)
		assert.Empty(t, rec.Header().Get("X-RateLimit-Limit"))
		assert.Empty(t, rec.Header().Get("X-RateLimit-Scope"))
	}
}

func TestAPIRateLimit_HubWideAndProjectEnforcement(t *testing.T) {
	srv, st := testServer(t)
	setAPIRateLimitExperiments(t, srv, true, false, false)

	user := createRateLimitTestUser(t, st, "rl-member@example.com", store.UserRoleMember)
	projA := createRateLimitTestProject(t, st, "rl-proj-a", user)
	projB := createRateLimitTestProject(t, st, "rl-proj-b", user)

	// Create an agent in projA so we can test agent-authenticated attribution on non-nested routes.
	agentA := &store.Agent{
		ID:        uuid.NewString(),
		Slug:      "rl-agent-a",
		Name:      "rl-agent-a",
		ProjectID: projA.ID,
		OwnerID:   user.ID,
		Phase:     string(state.PhaseRunning),
	}
	require.NoError(t, st.CreateAgent(context.Background(), agentA))
	agentToken, err := srv.GenerateAgentToken(agentA.ID, projA.ID, []string{user.ID}, AgentRoleFull, nil)
	require.NoError(t, err)

	// Hub burst 3, project burst 2.
	srv.apiRateLimiter.UpdateConfig(apiratelimit.Config{
		HubRequestsPerMinute:            60,
		HubBurst:                        3,
		DefaultProjectRequestsPerMinute: 60,
		DefaultProjectBurst:             2,
	})

	// Request 1 to projA via /api/v1/projects/{id}/agents (consumes projA 1/2, Hub 1/3).
	rec := doRequestAsUser(t, srv, user, http.MethodGet, "/api/v1/projects/"+projA.ID+"/agents", nil)
	require.Equal(t, http.StatusOK, rec.Code)

	// Request 2 to projA via agent-authenticated non-nested route /api/v1/agents/{id}
	// (attributed to projA via AgentIdentity.ProjectID(); consumes projA 2/2, Hub 2/3).
	rec = doRequestWithBearerToken(t, srv, http.MethodGet, "/api/v1/agents/"+agentA.ID, agentToken, nil)
	require.Equal(t, http.StatusOK, rec.Code)

	// Request 3 to projA -> 429 project_api_requests_per_minute (must NOT burn Hub's 3rd token!).
	rec = doRequestAsUser(t, srv, user, http.MethodGet, "/api/v1/projects/"+projA.ID+"/agents", nil)
	assertRateLimited429(t, rec, apiratelimit.ScopeProject, apiratelimit.LimitProject, projA.ID, 60)

	// Agent-authenticated request for projA also hits project 429.
	rec = doRequestWithBearerToken(t, srv, http.MethodGet, "/api/v1/agents/"+agentA.ID, agentToken, nil)
	assertRateLimited429(t, rec, apiratelimit.ScopeProject, apiratelimit.LimitProject, projA.ID, 60)

	// Cross-project isolation: projB must still get the 3rd Hub token!
	rec = doRequestAsUser(t, srv, user, http.MethodGet, "/api/v1/projects/"+projB.ID+"/agents", nil)
	require.Equal(t, http.StatusOK, rec.Code)

	// Next request to projB hits Hub-wide 429 (Hub burst 3 exhausted).
	rec = doRequestAsUser(t, srv, user, http.MethodGet, "/api/v1/projects/"+projB.ID+"/agents", nil)
	assertRateLimited429(t, rec, apiratelimit.ScopeHub, apiratelimit.LimitHub, "", 60)
}

func TestAPIRateLimit_Exemptions(t *testing.T) {
	ctx := context.Background()
	srv, st := testServer(t)
	attachOperationalSettingsForRateLimitTest(t, srv, st)
	setAPIRateLimitExperiments(t, srv, true, true, false)

	admin := createRateLimitTestUser(t, st, "rl-admin@example.com", store.UserRoleAdmin)
	member := createRateLimitTestUser(t, st, "rl-user@example.com", store.UserRoleMember)
	proj := createRateLimitTestProject(t, st, "rl-exempt-proj", member)

	// Register a broker with HMAC secret so BrokerAuthMiddleware attaches BrokerIdentity.
	brokerID := uuid.NewString()
	require.NoError(t, st.CreateRuntimeBroker(ctx, &store.RuntimeBroker{
		ID:     brokerID,
		Name:   "rl-broker",
		Slug:   "rl-broker",
		Status: store.BrokerStatusOnline,
	}))
	rawSecret := bytes.Repeat([]byte("k"), 32)
	require.NoError(t, st.CreateBrokerSecret(ctx, &store.BrokerSecret{
		BrokerID:  brokerID,
		SecretKey: rawSecret,
		Algorithm: store.BrokerSecretAlgorithmHMACSHA256,
		Status:    store.BrokerSecretStatusActive,
	}))

	ag := &store.Agent{
		ID:              uuid.NewString(),
		Slug:            "rl-exempt-ag",
		Name:            "rl-exempt-ag",
		ProjectID:       proj.ID,
		RuntimeBrokerID: brokerID,
		OwnerID:         member.ID,
		Phase:           string(state.PhaseRunning),
	}
	require.NoError(t, st.CreateAgent(ctx, ag))
	agentToken, err := srv.GenerateAgentToken(ag.ID, proj.ID, []string{member.ID}, AgentRoleFull, nil)
	require.NoError(t, err)

	// Set tight Hub & project burst=1 and exhaust both via one regular request.
	srv.apiRateLimiter.UpdateConfig(apiratelimit.Config{
		HubRequestsPerMinute:            60,
		HubBurst:                        1,
		DefaultProjectRequestsPerMinute: 60,
		DefaultProjectBurst:             1,
	})
	rec := doRequestAsUser(t, srv, member, http.MethodGet, "/api/v1/projects/"+proj.ID+"/agents", nil)
	require.Equal(t, http.StatusOK, rec.Code)

	// Confirm regular request is now throttled.
	rec = doRequestAsUser(t, srv, member, http.MethodGet, "/api/v1/projects/"+proj.ID+"/agents", nil)
	require.Equal(t, http.StatusTooManyRequests, rec.Code)

	// 1. Non-/api/v1/ path (/healthz).
	rec = doRequest(t, srv, http.MethodGet, "/healthz", nil)
	assert.Equal(t, http.StatusOK, rec.Code)

	// 2. Authenticated Runtime Broker request (HMAC-signed).
	brokerReq := httptest.NewRequest(http.MethodPost, "/api/v1/runtime-brokers/"+brokerID+"/heartbeat", bytes.NewReader([]byte(`{}`)))
	brokerReq.Header.Set("Content-Type", "application/json")
	require.NoError(t, (&apiclient.HMACAuth{BrokerID: brokerID, SecretKey: rawSecret}).ApplyAuth(brokerReq))
	brokerRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(brokerRec, brokerReq)
	assert.NotEqual(t, http.StatusTooManyRequests, brokerRec.Code, "broker request must be exempt: %s", brokerRec.Body.String())

	// 3. Platform admin /api/v1/admin/server-config recovery path.
	rec = doRequestAsUser(t, srv, admin, http.MethodGet, "/api/v1/admin/server-config", nil)
	assert.Equal(t, http.StatusOK, rec.Code, "platform admin /api/v1/admin/* must be exempt: %s", rec.Body.String())

	// 4. GET /api/v1/settings/public and POST /api/v1/auth/logout.
	rec = doRequest(t, srv, http.MethodGet, "/api/v1/settings/public", nil)
	assert.Equal(t, http.StatusOK, rec.Code)
	rec = doRequestAsUser(t, srv, member, http.MethodPost, "/api/v1/auth/logout", nil)
	assert.NotEqual(t, http.StatusTooManyRequests, rec.Code)

	// 5. #13113 usage telemetry ingest: POST /api/v1/agents/{id}/usage/events.
	now := time.Now().UTC()
	ev := telemetrycontract.UsageEvent{
		Envelope:            telemetrycontract.NewEnvelope(telemetrycontract.EventTypeUsage, "ev-"+uuid.NewString(), "sciontool/agent/"+ag.ID, now, now),
		UsageSource:         telemetrycontract.UsageSourceNative,
		SourceKind:          "claude.api_request",
		SourceSchemaVersion: "1",
		SourceEventID:       "rid-" + uuid.NewString(),
		SourceIdentity:      telemetrycontract.SourceIdentityRequestID,
		SourceOccurrence:    1,
		ProducerEpoch:       "ep-1",
		ProducerSeq:         1,
		RunID:               "run-1",
		Harness:             "claude",
		Model:               "claude-sonnet-4-6",
		ModelSource:         telemetrycontract.ModelSourceEvent,
		Status:              telemetrycontract.StatusSuccess,
		Calls:               1,
		InputDerivation:     telemetrycontract.InputDerivationReported,
		TokenStatus:         telemetrycontract.TokenStatusReported,
		MalformedFields:     []string{},
	}
	ev.Envelope.HubID = srv.HubID()
	ev.Envelope.ProjectID = proj.ID
	ev.Envelope.AgentID = ag.ID
	rec = doRequestWithBearerToken(t, srv, http.MethodPost, "/api/v1/agents/"+ag.ID+"/usage/events", agentToken, map[string]any{
		"events": []telemetrycontract.UsageEvent{ev},
	})
	assert.NotEqual(t, http.StatusTooManyRequests, rec.Code, "usage/events ingest must be exempt: %s", rec.Body.String())

	// 6. Runaway-agent kill switch: stop, suspend, delete (both top-level and project-scoped).
	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/api/v1/agents/" + ag.ID + "/stop"},
		{http.MethodPost, "/api/v1/agents/" + ag.ID + "/suspend"},
		{http.MethodPost, "/api/v1/projects/" + proj.ID + "/agents/" + ag.ID + "/stop"},
		{http.MethodPost, "/api/v1/projects/" + proj.ID + "/agents/" + ag.ID + "/suspend"},
		{http.MethodDelete, "/api/v1/agents/" + ag.ID},
	} {
		rec = doRequestAsUser(t, srv, member, tc.method, tc.path, nil)
		assert.NotEqual(t, http.StatusTooManyRequests, rec.Code, "%s %s must be exempt: %s", tc.method, tc.path, rec.Body.String())
	}
}

func TestAPIRateLimit_HotReloadViaAdminServerConfig(t *testing.T) {
	srv, st := testServer(t)
	attachOperationalSettingsForRateLimitTest(t, srv, st)
	setAPIRateLimitExperiments(t, srv, true, false, false)

	admin := createRateLimitTestUser(t, st, "rl-hot-admin@example.com", store.UserRoleAdmin)
	member := createRateLimitTestUser(t, st, "rl-hot-member@example.com", store.UserRoleMember)
	proj := createRateLimitTestProject(t, st, "rl-hot-proj", member)

	// Initially unlimited: multiple requests succeed.
	for i := range 3 {
		rec := doRequestAsUser(t, srv, member, http.MethodGet, "/api/v1/projects/"+proj.ID+"/agents", nil)
		require.Equal(t, http.StatusOK, rec.Code, "initial req %d", i)
	}

	// Invalid config (default > max) rejected with 422.
	rec := doRequestAsUser(t, srv, admin, http.MethodPut, "/api/v1/admin/server-config", map[string]any{
		"api_rate_limits": map[string]any{
			"default_project_requests_per_minute": 500,
			"max_project_requests_per_minute":     100,
		},
	})
	require.Equal(t, http.StatusUnprocessableEntity, rec.Code, "default > max must be rejected: %s", rec.Body.String())

	// Hot-reload Hub limit via PUT /api/v1/admin/server-config without restart.
	rec = doRequestAsUser(t, srv, admin, http.MethodPut, "/api/v1/admin/server-config", map[string]any{
		"api_rate_limits": map[string]any{
			"hub_requests_per_minute": 60,
			"hub_burst":               1,
		},
	})
	require.Equal(t, http.StatusOK, rec.Code, "PUT server-config failed: %s", rec.Body.String())

	// Verify GET /api/v1/admin/server-config returns api_rate_limits.
	rec = doRequestAsUser(t, srv, admin, http.MethodGet, "/api/v1/admin/server-config", nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var getResp ServerConfigDBResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &getResp))
	require.NotNil(t, getResp.APIRateLimits)
	require.NotNil(t, getResp.APIRateLimits.HubRequestsPerMinute)
	assert.Equal(t, 60, *getResp.APIRateLimits.HubRequestsPerMinute)
	require.NotNil(t, getResp.APIRateLimits.HubBurst)
	assert.Equal(t, 1, *getResp.APIRateLimits.HubBurst)
	assert.Equal(t, "db", getResp.SectionMeta[opsettings.APIRateLimitsSectionName].Source)

	// Limit is live immediately: 1st request passes, 2nd returns 429 hub.
	rec = doRequestAsUser(t, srv, member, http.MethodGet, "/api/v1/projects/"+proj.ID+"/agents", nil)
	require.Equal(t, http.StatusOK, rec.Code)
	rec = doRequestAsUser(t, srv, member, http.MethodGet, "/api/v1/projects/"+proj.ID+"/agents", nil)
	assertRateLimited429(t, rec, apiratelimit.ScopeHub, apiratelimit.LimitHub, "", 60)

	// Admin clears Hub limit to 0 (unlimited) while Hub is exhausted (admin /api/v1/admin/* is exempt!).
	rec = doRequestAsUser(t, srv, admin, http.MethodPut, "/api/v1/admin/server-config", map[string]any{
		"api_rate_limits": map[string]any{
			"hub_requests_per_minute": 0,
			"hub_burst":               0,
		},
	})
	require.Equal(t, http.StatusOK, rec.Code, "clear PUT failed: %s", rec.Body.String())

	// Immediately unthrottled again.
	for i := range 3 {
		rec = doRequestAsUser(t, srv, member, http.MethodGet, "/api/v1/projects/"+proj.ID+"/agents", nil)
		require.Equal(t, http.StatusOK, rec.Code, "post-clear req %d", i)
	}
}

func runTokenBudgetNonInterferenceScenario(t *testing.T, srv *Server, st store.Store) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	srv.SetHubID("hub-rl-13113")
	setAPIRateLimitExperiments(t, srv, true, true, true)
	srv.reconcileTokenBudgets(ctx)
	srv.TokenBudgetEvaluator().nowFn = func() time.Time { return now }

	admin := createRateLimitTestUser(t, st, "rl-13113-admin-"+uuid.NewString()[:6]+"@example.com", store.UserRoleAdmin)
	member := createRateLimitTestUser(t, st, "rl-13113-member-"+uuid.NewString()[:6]+"@example.com", store.UserRoleMember)
	proj := createRateLimitTestProject(t, st, "rl-13113-proj", member)

	broker := &store.RuntimeBroker{
		ID:     uuid.NewString(),
		Name:   "rl-13113-broker",
		Slug:   "rl-13113-broker-" + uuid.NewString()[:6],
		Status: store.BrokerStatusOnline,
	}
	require.NoError(t, st.CreateRuntimeBroker(ctx, broker))
	require.NoError(t, st.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID:  proj.ID,
		BrokerID:   broker.ID,
		BrokerName: broker.Name,
		Status:     store.BrokerStatusOnline,
	}))

	// Exhaust #13113 project daily token budget (cap 500, consumed 700).
	def, err := st.GetLimitDefinitionByName(ctx, store.LimitLLMTokensPerProjectDay)
	require.NoError(t, err)
	action := store.TokenActionPauseNew
	_, err = st.CreateEntitlementBinding(ctx, &store.EntitlementBinding{
		LimitDefinitionID: def.ID,
		SubjectType:       store.EntitlementSubjectSystemDefault,
		ScopeType:         store.QuotaScopeProject,
		ScopeID:           proj.ID,
		Value:             500,
		TokenAction:       &action,
	})
	require.NoError(t, err)

	seedAgentID := uuid.NewString()
	seedRunID := "run-seed-" + uuid.NewString()[:8]
	_, err = st.EnsureRunAttribution(ctx, &store.RunAttribution{
		RunID:     seedRunID,
		HubID:     srv.HubID(),
		ProjectID: proj.ID,
		AgentID:   seedAgentID,
		Harness:   "claude",
	})
	require.NoError(t, err)
	seedIn := int64(400)
	seedOut := int64(300)
	seedEv := &store.UsageEvent{
		EventID:     "seed-" + uuid.NewString(),
		HubID:       srv.HubID(),
		ProjectID:   proj.ID,
		AgentID:     seedAgentID,
		RunID:       seedRunID,
		Harness:     "claude",
		Model:       "claude-sonnet-4-6",
		ModelSource: "event",
		UsageSource: store.UsageSourceNative,
		Status:      "success",
		Calls:       1,
		Input:       &seedIn,
		Output:      &seedOut,
		TokenStatus: "reported",
		EventTS:     now,
		ReceivedAt:  now,
	}
	ingested, err := st.IngestUsageBatch(ctx, &store.UsageIngestBatchInput{
		AgentID: seedAgentID,
		Events:  []*store.UsageEvent{seedEv},
	})
	require.NoError(t, err)
	require.Equal(t, 1, ingested.Accepted)

	// Create a running agent in proj for exempt usage/events & stop checks.
	ag := &store.Agent{
		ID:              uuid.NewString(),
		Slug:            "rl-13113-ag",
		Name:            "rl-13113-ag",
		ProjectID:       proj.ID,
		RuntimeBrokerID: broker.ID,
		OwnerID:         member.ID,
		Phase:           string(state.PhaseRunning),
	}
	require.NoError(t, st.CreateAgent(ctx, ag))
	agentToken, err := srv.GenerateAgentToken(ag.ID, proj.ID, []string{member.ID}, AgentRoleFull, nil)
	require.NoError(t, err)

	// Configure project API rate limit burst=1 via PUT /api/v1/admin/server-config.
	rec := doRequestAsUser(t, srv, admin, http.MethodPut, "/api/v1/admin/server-config", map[string]any{
		"api_rate_limits": map[string]any{
			"default_project_requests_per_minute": 60,
			"default_project_burst":               1,
		},
	})
	require.Equal(t, http.StatusOK, rec.Code, "PUT server-config: %s", rec.Body.String())

	// Launch attempt 1: #302 admits (1/1 token), #13113 fires 429 budget_exhausted.
	rec = doRequestAsUser(t, srv, member, http.MethodPost, "/api/v1/projects/"+proj.ID+"/agents", CreateAgentRequest{
		Name: "launch-1",
	})
	require.Equal(t, http.StatusTooManyRequests, rec.Code, "body: %s", rec.Body.String())
	var env1 apierr.ErrorResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &env1))
	assert.Equal(t, api.LaunchCodeBudgetExhausted, env1.Error.Code)

	// Launch attempt 2: #302 fires 429 rate_limited BEFORE #13113 budget_exhausted.
	rec = doRequestAsUser(t, srv, member, http.MethodPost, "/api/v1/projects/"+proj.ID+"/agents", CreateAgentRequest{
		Name: "launch-2",
	})
	assertRateLimited429(t, rec, apiratelimit.ScopeProject, apiratelimit.LimitProject, proj.ID, 60)

	// Zero double counting: project daily usage counter must still be exactly 700 tokens.
	dayUTC := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	counter, err := st.SumUsageScopeCounterWindow(ctx, store.UsageScopeKindProject, proj.ID, dayUTC, dayUTC.AddDate(0, 0, 1))
	require.NoError(t, err)
	assert.Equal(t, int64(700), counter.TokensSummable)

	// While project is actively API-rate-limited, POST /api/v1/agents/{id}/usage/events
	// MUST still succeed and record the usage event.
	_, err = st.EnsureRunAttribution(ctx, &store.RunAttribution{
		RunID:     "run-exempt",
		HubID:     srv.HubID(),
		ProjectID: proj.ID,
		AgentID:   ag.ID,
		Harness:   "claude",
	})
	require.NoError(t, err)
	inTok := int64(50)
	outTok := int64(25)
	wireEv := telemetrycontract.UsageEvent{
		Envelope:            telemetrycontract.NewEnvelope(telemetrycontract.EventTypeUsage, "ev-"+uuid.NewString(), "sciontool/agent/"+ag.ID, now, now),
		UsageSource:         telemetrycontract.UsageSourceNative,
		SourceKind:          "claude.api_request",
		SourceSchemaVersion: "1",
		SourceEventID:       "rid-exempt-" + uuid.NewString(),
		SourceIdentity:      telemetrycontract.SourceIdentityRequestID,
		SourceOccurrence:    1,
		ProducerEpoch:       "ep-1",
		ProducerSeq:         2,
		RunID:               "run-exempt",
		Harness:             "claude",
		Model:               "claude-sonnet-4-6",
		ModelSource:         telemetrycontract.ModelSourceEvent,
		Status:              telemetrycontract.StatusSuccess,
		Calls:               1,
		Input:               &inTok,
		Output:              &outTok,
		InputDerivation:     telemetrycontract.InputDerivationReported,
		TokenStatus:         telemetrycontract.TokenStatusReported,
		MalformedFields:     []string{},
	}
	wireEv.Envelope.HubID = srv.HubID()
	wireEv.Envelope.ProjectID = proj.ID
	wireEv.Envelope.AgentID = ag.ID
	rec = doRequestWithBearerToken(t, srv, http.MethodPost, "/api/v1/agents/"+ag.ID+"/usage/events", agentToken, map[string]any{
		"events": []telemetrycontract.UsageEvent{wireEv},
	})
	require.Equal(t, http.StatusOK, rec.Code, "exempt usage/events ingest failed: %s", rec.Body.String())

	counterAfter, err := st.SumUsageScopeCounterWindow(ctx, store.UsageScopeKindProject, proj.ID, dayUTC, dayUTC.AddDate(0, 0, 1))
	require.NoError(t, err)
	assert.Equal(t, int64(775), counterAfter.TokensSummable)

	// And agent stop still succeeds while project is API-rate-limited.
	rec = doRequestAsUser(t, srv, member, http.MethodPost, "/api/v1/agents/"+ag.ID+"/stop", nil)
	assert.NotEqual(t, http.StatusTooManyRequests, rec.Code, "agent stop must stay exempt: %s", rec.Body.String())
}

func TestAPIRateLimit_TokenBudgetNonInterference(t *testing.T) {
	srv, st := testServer(t)
	attachOperationalSettingsForRateLimitTest(t, srv, st)
	runTokenBudgetNonInterferenceScenario(t, srv, st)
}

// TestAPIRateLimit_EndToEndAndNonInterference_Postgres exercises Hub API rate
// limiting end-to-end (DB-backed opsettings hot-reload, Hub-wide and project
// enforcement, exemptions, and #13113 budget non-interference) against a real
// PostgreSQL database (registered in HUB_INTEGRATION_POSTGRES_TESTS).
func TestAPIRateLimit_EndToEndAndNonInterference_Postgres(t *testing.T) {
	if !enttest.Active() {
		t.Skip("requires -tags integration and SCION_TEST_POSTGRES_URL")
	}

	cs := entadapter.NewCompositeStore(enttest.NewClient(t))
	srv, st := testServerWithStore(t, cs)
	attachOperationalSettingsForRateLimitTest(t, srv, st)
	runTokenBudgetNonInterferenceScenario(t, srv, st)

	// Also verify Hub-wide limit hot-reload and cross-project isolation on Postgres.
	admin := createRateLimitTestUser(t, st, "rl-pg-admin@example.com", store.UserRoleAdmin)
	member := createRateLimitTestUser(t, st, "rl-pg-member@example.com", store.UserRoleMember)
	projA := createRateLimitTestProject(t, st, "rl-pg-a", member)
	projB := createRateLimitTestProject(t, st, "rl-pg-b", member)

	rec := doRequestAsUser(t, srv, admin, http.MethodPut, "/api/v1/admin/server-config", map[string]any{
		"api_rate_limits": map[string]any{
			"hub_requests_per_minute":             60,
			"hub_burst":                           2,
			"default_project_requests_per_minute": 60,
			"default_project_burst":               1,
		},
	})
	require.Equal(t, http.StatusOK, rec.Code, "PG PUT server-config: %s", rec.Body.String())

	// projA: 1st allowed (projA 1/1, Hub 1/2), 2nd rejected at project scope (Hub stays 1/2).
	rec = doRequestAsUser(t, srv, member, http.MethodGet, "/api/v1/projects/"+projA.ID+"/agents", nil)
	require.Equal(t, http.StatusOK, rec.Code)
	rec = doRequestAsUser(t, srv, member, http.MethodGet, "/api/v1/projects/"+projA.ID+"/agents", nil)
	assertRateLimited429(t, rec, apiratelimit.ScopeProject, apiratelimit.LimitProject, projA.ID, 60)

	// projB: 1st allowed (projB 1/1, Hub 2/2).
	rec = doRequestAsUser(t, srv, member, http.MethodGet, "/api/v1/projects/"+projB.ID+"/agents", nil)
	require.Equal(t, http.StatusOK, rec.Code)

	// Non-project route hits Hub 429.
	rec = doRequestAsUser(t, srv, member, http.MethodGet, "/api/v1/projects", nil)
	assertRateLimited429(t, rec, apiratelimit.ScopeHub, apiratelimit.LimitHub, "", 60)

	// Platform admin GET /api/v1/admin/server-config stays exempt and reads back DB-persisted values.
	rec = doRequestAsUser(t, srv, admin, http.MethodGet, "/api/v1/admin/server-config", nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var cfgResp ServerConfigDBResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &cfgResp))
	require.NotNil(t, cfgResp.APIRateLimits)
	assert.Equal(t, 60, *cfgResp.APIRateLimits.HubRequestsPerMinute)
	assert.Equal(t, 2, *cfgResp.APIRateLimits.HubBurst)
}

func runProjectOverridesCeilingsAndInvalidationScenario(t *testing.T, srv *Server, st store.Store) {
	t.Helper()
	ctx := context.Background()

	admin := createRateLimitTestUser(t, st, "rl-p2-admin-"+uuid.NewString()[:6]+"@example.com", store.UserRoleAdmin)
	owner := createRateLimitTestUser(t, st, "rl-p2-owner-"+uuid.NewString()[:6]+"@example.com", store.UserRoleMember)
	proj := createRateLimitTestProject(t, st, "rl-p2-proj", owner)

	// 1. Default-off byte-for-byte safety: even if annotations are stored on the
	// project, GET /settings and GET /settings/resolved omit rate-limit fields
	// while hub.api_rate_limits is off.
	setAPIRateLimitExperiments(t, srv, false, false, false)
	_, err := st.UpdateProjectSettings(ctx, proj.ID, map[string]string{
		projectSettingAPIRateLimitRequestsPerMinute: "120",
		projectSettingAPIRateLimitBurst:             "240",
	}, nil)
	require.NoError(t, err)

	recOff := doRequestAsUser(t, srv, owner, http.MethodGet, "/api/v1/projects/"+proj.ID+"/settings", nil)
	require.Equal(t, http.StatusOK, recOff.Code)
	assert.NotContains(t, recOff.Body.String(), "apiRateLimitRequestsPerMinute")
	assert.NotContains(t, recOff.Body.String(), "apiRateLimitBurst")

	recOffResolved := doRequestAsUser(t, srv, owner, http.MethodGet, "/api/v1/projects/"+proj.ID+"/settings/resolved", nil)
	require.Equal(t, http.StatusOK, recOffResolved.Code)
	assert.NotContains(t, recOffResolved.Body.String(), projectSettingAPIRateLimitRequestsPerMinute)
	assert.NotContains(t, recOffResolved.Body.String(), projectSettingAPIRateLimitBurst)

	// Clear stored annotations and enable hub.api_rate_limits.
	_, err = st.UpdateProjectSettings(ctx, proj.ID, map[string]string{}, nil)
	require.NoError(t, err)
	srv.apiRateLimiter.InvalidateProject(proj.ID)
	setAPIRateLimitExperiments(t, srv, true, false, false)

	// 2. Configure Hub default_project_requests_per_minute=60, burst=10,
	// max_project_requests_per_minute=100 via PUT /api/v1/admin/server-config.
	rec := doRequestAsUser(t, srv, admin, http.MethodPut, "/api/v1/admin/server-config", map[string]any{
		"api_rate_limits": map[string]any{
			"default_project_requests_per_minute": 60,
			"default_project_burst":               10,
			"max_project_requests_per_minute":     100,
		},
	})
	require.Equal(t, http.StatusOK, rec.Code, "PUT server-config: %s", rec.Body.String())

	// 3. Verify GET /settings/resolved exposes Hub defaults and ceiling.
	rec = doRequestAsUser(t, srv, owner, http.MethodGet, "/api/v1/projects/"+proj.ID+"/settings/resolved", nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var resolvedResp struct {
		Settings map[string]ResolvedProjectSetting `json:"settings"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resolvedResp))
	rpmEntry, ok := resolvedResp.Settings[projectSettingAPIRateLimitRequestsPerMinute]
	require.True(t, ok, "missing rpm entry in resolved settings")
	assert.Equal(t, ResolvedHubDefaultPresent, rpmEntry.HubDefault)
	assert.Equal(t, float64(60), rpmEntry.HubValue)
	assert.Equal(t, float64(100), rpmEntry.Ceiling)
	burstEntry, ok := resolvedResp.Settings[projectSettingAPIRateLimitBurst]
	require.True(t, ok, "missing burst entry in resolved settings")
	assert.Equal(t, ResolvedHubDefaultPresent, burstEntry.HubDefault)
	assert.Equal(t, float64(10), burstEntry.HubValue)
	assert.Nil(t, burstEntry.Ceiling)

	// 4. Hub ceiling enforcement on PUT /api/v1/projects/{id}/settings:
	//    - > ceiling (150 > 100) -> 400 limit_exceeds_hub_ceiling
	//    - explicit 0 (unlimited) while ceiling > 0 -> 400 limit_exceeds_hub_ceiling
	//    - out-of-bounds (-1 or > max) -> 422 validation_error
	rec = doRequestAsUser(t, srv, owner, http.MethodPut, "/api/v1/projects/"+proj.ID+"/settings", map[string]any{
		"apiRateLimitRequestsPerMinute": 150,
	})
	require.Equal(t, http.StatusBadRequest, rec.Code, "body: %s", rec.Body.String())
	var ceilErr apierr.ErrorResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &ceilErr))
	assert.Equal(t, ErrCodeLimitExceedsHubCeiling, ceilErr.Error.Code)
	assert.Equal(t, "apiRateLimitRequestsPerMinute", ceilErr.Error.Details["field"])
	assert.Equal(t, float64(100), ceilErr.Error.Details["ceiling"])
	assert.Equal(t, float64(150), ceilErr.Error.Details["requested"])

	rec = doRequestAsUser(t, srv, owner, http.MethodPut, "/api/v1/projects/"+proj.ID+"/settings", map[string]any{
		"apiRateLimitRequestsPerMinute": 0,
	})
	require.Equal(t, http.StatusBadRequest, rec.Code, "body: %s", rec.Body.String())
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &ceilErr))
	assert.Equal(t, ErrCodeLimitExceedsHubCeiling, ceilErr.Error.Code)

	rec = doRequestAsUser(t, srv, owner, http.MethodPut, "/api/v1/projects/"+proj.ID+"/settings", map[string]any{
		"apiRateLimitRequestsPerMinute": 1_000_001,
	})
	require.Equal(t, http.StatusUnprocessableEntity, rec.Code)

	rec = doRequestAsUser(t, srv, owner, http.MethodPut, "/api/v1/projects/"+proj.ID+"/settings", map[string]any{
		"apiRateLimitBurst": 5_000_001,
	})
	require.Equal(t, http.StatusUnprocessableEntity, rec.Code)

	// 5. Seed cache with inherited Hub default (burst=3): 1st request passes.
	rec = doRequestAsUser(t, srv, owner, http.MethodGet, "/api/v1/projects/"+proj.ID+"/agents", nil)
	require.Equal(t, http.StatusOK, rec.Code)

	// 6. Set project override rpm=60, burst=1 via PUT /settings:
	//    Immediate cache invalidation clamps the live bucket from 2 remaining to 1.
	rec = doRequestAsUser(t, srv, owner, http.MethodPut, "/api/v1/projects/"+proj.ID+"/settings", map[string]any{
		"apiRateLimitRequestsPerMinute": 60,
		"apiRateLimitBurst":             1,
	})
	require.Equal(t, http.StatusOK, rec.Code, "PUT override failed: %s", rec.Body.String())

	// Next request gets 429 project_api_requests_per_minute with burst=1 because
	// the PUT itself consumed the clamped 1 token (or the 1st post-PUT consumes it).
	// Send 2 requests: at least the 2nd must be 429 with burst=1!
	got429 := false
	for range 2 {
		r := doRequestAsUser(t, srv, owner, http.MethodGet, "/api/v1/projects/"+proj.ID+"/agents", nil)
		if r.Code == http.StatusTooManyRequests {
			assertRateLimited429(t, r, apiratelimit.ScopeProject, apiratelimit.LimitProject, proj.ID, 60)
			got429 = true
			break
		}
	}
	require.True(t, got429, "project override burst=1 must take effect immediately via cache invalidation")

	// 7. Lift Hub ceiling (max_project_requests_per_minute=0) so explicit 0
	//    (unlimited) is accepted on PUT /settings, and verify immediate unthrottling.
	rec = doRequestAsUser(t, srv, admin, http.MethodPut, "/api/v1/admin/server-config", map[string]any{
		"api_rate_limits": map[string]any{
			"default_project_requests_per_minute": 60,
			"default_project_burst":               1,
			"max_project_requests_per_minute":     0,
		},
	})
	require.Equal(t, http.StatusOK, rec.Code)

	// Wait 1.1s or just use a fresh project / admin path? No — let's use another
	// project or clear via admin? Wait: PUT /api/v1/projects/{id}/settings is
	// currently throttled for proj (1/1 burst)! Use a second project proj2 to test
	// explicit 0 (unlimited) + runtime ceiling clamp cleanly without sleeping.
	proj2 := createRateLimitTestProject(t, st, "rl-p2-proj2", owner)
	rec = doRequestAsUser(t, srv, owner, http.MethodPut, "/api/v1/projects/"+proj2.ID+"/settings", map[string]any{
		"apiRateLimitRequestsPerMinute": 0,
		"apiRateLimitBurst":             0,
	})
	require.Equal(t, http.StatusOK, rec.Code, "PUT explicit 0 failed: %s", rec.Body.String())

	// proj2 is now unlimited: 5 consecutive requests pass despite Hub default burst=1.
	for i := range 5 {
		r := doRequestAsUser(t, srv, owner, http.MethodGet, "/api/v1/projects/"+proj2.ID+"/agents", nil)
		require.Equal(t, http.StatusOK, r.Code, "explicit 0 unlimited req %d", i)
	}

	// 8. Runtime ceiling clamping: Hub admin lowers max_project_requests_per_minute=1
	//    (default_project_burst=0) without touching proj2's stored "0" annotation.
	//    proj2 is clamped to 1 rpm / burst 1 immediately at runtime!
	rec = doRequestAsUser(t, srv, admin, http.MethodPut, "/api/v1/admin/server-config", map[string]any{
		"api_rate_limits": map[string]any{
			"default_project_requests_per_minute": 1,
			"default_project_burst":               0,
			"max_project_requests_per_minute":     1,
		},
	})
	require.Equal(t, http.StatusOK, rec.Code)

	rec = doRequestAsUser(t, srv, owner, http.MethodGet, "/api/v1/projects/"+proj2.ID+"/agents", nil)
	require.Equal(t, http.StatusOK, rec.Code)
	rec = doRequestAsUser(t, srv, owner, http.MethodGet, "/api/v1/projects/"+proj2.ID+"/agents", nil)
	assertRateLimited429(t, rec, apiratelimit.ScopeProject, apiratelimit.LimitProject, proj2.ID, 1)

	// 9. Clearing override with JSON null restores inherit behavior, and deleting
	//    a project immediately forgets it from the rate-limiter cache and buckets.
	rec = doRequestAsUser(t, srv, admin, http.MethodPut, "/api/v1/admin/server-config", map[string]any{
		"api_rate_limits": map[string]any{
			"default_project_requests_per_minute": 60,
			"default_project_burst":               10,
			"max_project_requests_per_minute":     0,
		},
	})
	require.Equal(t, http.StatusOK, rec.Code)

	proj3 := createRateLimitTestProject(t, st, "rl-p2-proj3", owner)
	rec = doRequestAsUser(t, srv, owner, http.MethodPut, "/api/v1/projects/"+proj3.ID+"/settings", map[string]any{
		"apiRateLimitRequestsPerMinute": 50,
		"apiRateLimitBurst":             5,
	})
	require.Equal(t, http.StatusOK, rec.Code)
	rec = doRequestAsUser(t, srv, owner, http.MethodPut, "/api/v1/projects/"+proj3.ID+"/settings", map[string]any{
		"apiRateLimitRequestsPerMinute": nil,
		"apiRateLimitBurst":             nil,
	})
	require.Equal(t, http.StatusOK, rec.Code)
	assert.NotContains(t, rec.Body.String(), "apiRateLimitRequestsPerMinute")
	assert.NotContains(t, rec.Body.String(), "apiRateLimitBurst")

	// Populate cache + bucket for proj3, then delete via HTTP DELETE /api/v1/projects/{id}.
	rec = doRequestAsUser(t, srv, owner, http.MethodGet, "/api/v1/projects/"+proj3.ID+"/agents", nil)
	require.Equal(t, http.StatusOK, rec.Code)
	beforeTracked := srv.apiRateLimiter.TrackedProjects()
	beforeCached := srv.apiRateLimiter.CachedProjectConfigs()
	rec = doRequestAsUser(t, srv, owner, http.MethodDelete, "/api/v1/projects/"+proj3.ID+"?force=true", nil)
	require.Equal(t, http.StatusNoContent, rec.Code, "DELETE project failed: %s", rec.Body.String())
	assert.Equal(t, beforeTracked-1, srv.apiRateLimiter.TrackedProjects(), "project delete must evict project token bucket")
	assert.Equal(t, beforeCached-1, srv.apiRateLimiter.CachedProjectConfigs(), "project delete must evict project config cache")

	// 10. Bare-slug addressing resolves to the canonical project UUID, shares
	//     the exact same override and token bucket across bare slug and UUID,
	//     and immediately invalidates slug-cached entries on PUT /settings and
	//     DELETE /projects/{id}.
	projSlug := createRateLimitTestProject(t, st, "rl-p2-slug", owner)
	rec = doRequestAsUser(t, srv, owner, http.MethodPut, "/api/v1/projects/"+projSlug.ID+"/settings", map[string]any{
		"apiRateLimitRequestsPerMinute": 1,
		"apiRateLimitBurst":             1,
	})
	require.Equal(t, http.StatusOK, rec.Code, "PUT 1-rpm override failed: %s", rec.Body.String())

	// Note: PUT /settings above was itself attributed to projSlug and consumed
	// the initial token? Wait: PUT ran BEFORE the 1-rpm override was committed
	// (under Hub default burst=10, leaving 9 tokens); after PUT invalidates the
	// cache, the next request reloads rpm=1/burst=1, clamps remaining tokens
	// from 9 to 1, and consumes that 1 token!
	// Drive 1st request via bare slug -> 200 (consumes the 1 shared token).
	rec = doRequestAsUser(t, srv, owner, http.MethodGet, "/api/v1/projects/"+projSlug.Slug+"/agents", nil)
	require.Equal(t, http.StatusOK, rec.Code, "1st request via bare slug failed: %s", rec.Body.String())

	// Drive 2nd request via canonical UUID -> 429 rate_limited on the SAME bucket!
	rec = doRequestAsUser(t, srv, owner, http.MethodGet, "/api/v1/projects/"+projSlug.ID+"/agents", nil)
	assertRateLimited429(t, rec, apiratelimit.ScopeProject, apiratelimit.LimitProject, projSlug.ID, 1)

	// Drive 3rd request via bare slug -> also 429 with scopeId == canonical UUID!
	rec = doRequestAsUser(t, srv, owner, http.MethodGet, "/api/v1/projects/"+projSlug.Slug+"/agents", nil)
	assertRateLimited429(t, rec, apiratelimit.ScopeProject, apiratelimit.LimitProject, projSlug.ID, 1)

	// Verify immediate invalidation of the slug-cached entry on PUT /settings:
	// create another project, seed its slug cache at rpm=60/burst=10, then
	// update its override to explicit 0 (unlimited) via PUT /settings and
	// confirm subsequent bare-slug requests immediately observe unlimited.
	projSlugInv := createRateLimitTestProject(t, st, "rl-p2-sluginv", owner)
	rec = doRequestAsUser(t, srv, owner, http.MethodGet, "/api/v1/projects/"+projSlugInv.Slug+"/agents", nil)
	require.Equal(t, http.StatusOK, rec.Code)

	rec = doRequestAsUser(t, srv, owner, http.MethodPut, "/api/v1/projects/"+projSlugInv.ID+"/settings", map[string]any{
		"apiRateLimitRequestsPerMinute": 1,
		"apiRateLimitBurst":             1,
	})
	require.Equal(t, http.StatusOK, rec.Code)

	// Immediately after PUT, bare slug sees the new 1-rpm/1-burst override (not stale 10-burst cache!).
	rec = doRequestAsUser(t, srv, owner, http.MethodGet, "/api/v1/projects/"+projSlugInv.Slug+"/agents", nil)
	require.Equal(t, http.StatusOK, rec.Code)
	rec = doRequestAsUser(t, srv, owner, http.MethodGet, "/api/v1/projects/"+projSlugInv.Slug+"/agents", nil)
	assertRateLimited429(t, rec, apiratelimit.ScopeProject, apiratelimit.LimitProject, projSlugInv.ID, 1)

	// Verify DELETE /projects/{id} evicts the slug-cached entry as well.
	projSlugDel := createRateLimitTestProject(t, st, "rl-p2-slugdel", owner)
	rec = doRequestAsUser(t, srv, owner, http.MethodGet, "/api/v1/projects/"+projSlugDel.Slug+"/agents", nil)
	require.Equal(t, http.StatusOK, rec.Code)
	cachedBeforeSlugDel := srv.apiRateLimiter.CachedProjectConfigs()
	trackedBeforeSlugDel := srv.apiRateLimiter.TrackedProjects()
	rec = doRequestAsUser(t, srv, owner, http.MethodDelete, "/api/v1/projects/"+projSlugDel.ID+"?force=true", nil)
	require.Equal(t, http.StatusNoContent, rec.Code, "DELETE projSlugDel failed: %s", rec.Body.String())
	assert.Less(t, srv.apiRateLimiter.CachedProjectConfigs(), cachedBeforeSlugDel, "DELETE must evict slug-keyed cache entry")
	assert.Less(t, srv.apiRateLimiter.TrackedProjects(), trackedBeforeSlugDel, "DELETE must evict canonical token bucket")
}

func TestAPIRateLimit_ProjectSettingsOverridesCeilingsAndInvalidation(t *testing.T) {
	srv, st := testServer(t)
	attachOperationalSettingsForRateLimitTest(t, srv, st)
	runProjectOverridesCeilingsAndInvalidationScenario(t, srv, st)
}

// TestAPIRateLimit_ProjectOverridesAndCeilings_Postgres exercises Phase 2
// per-project API rate-limit overrides, Hub ceiling enforcement (400
// limit_exceeds_hub_ceiling), runtime ceiling clamping, immediate cache
// invalidation on settings PUT and project delete, and default-off safety
// against a real PostgreSQL database (registered in HUB_INTEGRATION_POSTGRES_TESTS).
func TestAPIRateLimit_ProjectOverridesAndCeilings_Postgres(t *testing.T) {
	if !enttest.Active() {
		t.Skip("requires -tags integration and SCION_TEST_POSTGRES_URL")
	}

	cs := entadapter.NewCompositeStore(enttest.NewClient(t))
	srv, st := testServerWithStore(t, cs)
	attachOperationalSettingsForRateLimitTest(t, srv, st)
	runProjectOverridesCeilingsAndInvalidationScenario(t, srv, st)
}
