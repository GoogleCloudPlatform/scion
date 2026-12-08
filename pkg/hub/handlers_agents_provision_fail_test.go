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
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// assertSkillErrorRelayed checks that rec carries the broker's skill
// resolution failure unchanged: status, code, the ref in the message and the
// {skill, cause} details.
func assertSkillErrorRelayed(t *testing.T, rec *httptest.ResponseRecorder, wantStatus int, wantCause string) {
	t.Helper()
	require.Equal(t, wantStatus, rec.Code, rec.Body.String())
	var resp ErrorResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, skillResolutionErrorCode, resp.Error.Code)
	assert.Contains(t, resp.Error.Message, testSkillRef)
	assert.NotContains(t, resp.Error.Message, "Failed to dispatch to runtime broker",
		"the broker message is relayed without a hub prefix")
	assert.Equal(t, testSkillRef, resp.Error.Details["skill"])
	assert.Equal(t, wantCause, resp.Error.Details["cause"])
}

func TestCreateAgent_ProvisionOnlySkillResolutionFailure(t *testing.T) {
	tests := []struct {
		name       string
		status     int
		cause      string
		retryAfter string
	}{
		// A skill the caller cannot read is reported as not_found by the
		// broker; it must stay a 404.
		{name: "not found", status: http.StatusNotFound, cause: "not_found"},
		{name: "forbidden", status: http.StatusForbidden, cause: "forbidden"},
		{name: "rate limited", status: http.StatusTooManyRequests, cause: "rate_limited", retryAfter: "60"},
		{name: "timeout", status: http.StatusGatewayTimeout, cause: "timeout"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			disp := &skillFailDispatcher{provisionErr: brokerSkillError(tc.status, tc.cause, tc.retryAfter)}
			srv, s, project := setupCreateAgentServer(t, disp)
			logs := &levelCapturingHandler{}
			srv.agentLifecycleLog = slog.New(logs)

			rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents", CreateAgentRequest{
				Name:          "skill-fail-agent",
				ProjectID:     project.ID,
				Task:          "some task",
				ProvisionOnly: true,
			})

			assertSkillErrorRelayed(t, rec, tc.status, tc.cause)
			assert.Equal(t, tc.retryAfter, rec.Header().Get("Retry-After"))

			require.NotNil(t, disp.provisionedAgent, "provision must have been dispatched")
			_, err := s.GetAgent(context.Background(), disp.provisionedAgent.ID)
			assert.True(t, errors.Is(err, store.ErrNotFound), "the failed agent record must be deleted, got err=%v", err)
			assert.True(t, disp.deleteCalled, "the broker-side files must be cleaned up")

			found := false
			logs.mu.Lock()
			for _, r := range logs.records {
				if r.Level == slog.LevelWarn && strings.Contains(r.Message, "required skill could not be resolved") {
					found = true
				}
			}
			logs.mu.Unlock()
			assert.True(t, found, "the failure must be logged at WARN")
		})
	}
}

// TestCreateAgent_ProvisionOnlyOtherFailureStaysWarning pins that only the
// skill resolution failure changed: any other provision error still yields
// 201 with a warning and keeps the record.
func TestCreateAgent_ProvisionOnlyOtherFailureStaysWarning(t *testing.T) {
	tests := []struct {
		name string
		err  error
	}{
		{name: "plain error", err: errors.New("connection refused")},
		{name: "broker 404 not_found", err: &brokerStatusError{
			StatusCode: http.StatusNotFound,
			Body:       `{"error":{"code":"not_found","message":"Failed to provision agent: template not found"}}`,
		}},
		{name: "broker 500", err: &brokerStatusError{StatusCode: http.StatusInternalServerError, Body: "boom"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			disp := &skillFailDispatcher{provisionErr: tc.err}
			srv, s, project := setupCreateAgentServer(t, disp)

			rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents", CreateAgentRequest{
				Name:          "other-fail-agent",
				ProjectID:     project.ID,
				Task:          "some task",
				ProvisionOnly: true,
			})

			require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
			var resp CreateAgentResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
			require.NotNil(t, resp.Agent)
			require.NotNil(t, resp.Provisioned, "provision-only failure must set provisioned=false")
			assert.False(t, *resp.Provisioned)
			assert.Equal(t, project.Slug, resp.Agent.ProjectSlug)
			require.NotEmpty(t, resp.Warnings)
			assert.Contains(t, resp.Warnings[0], "Failed to provision on runtime broker")
			_, err := s.GetAgent(context.Background(), resp.Agent.ID)
			assert.NoError(t, err, "the record is kept")
			assert.False(t, disp.deleteCalled)
		})
	}
}

// TestCreateAgent_ProvisionedFlagAndProjectSlug verifies that CreateAgentResponse
// sets the structured provisioned flag on provision-only creates (true on
// success, false on non-fatal broker failure), omits it on full creates, and
// enriches Agent.ProjectSlug (ptone/scion#2876, ptone/scion#3083).
func TestCreateAgent_ProvisionedFlagAndProjectSlug(t *testing.T) {
	t.Run("provision-only success sets provisioned true and projectSlug", func(t *testing.T) {
		disp := &skillFailDispatcher{}
		srv, _, project := setupCreateAgentServer(t, disp)

		pub := NewChannelEventPublisher()
		srv.SetEventPublisher(pub)
		t.Cleanup(pub.Close)

		agentCh, unsubAgent := pub.Subscribe("agent.*.created")
		defer unsubAgent()
		projectCh, unsubProject := pub.Subscribe("project." + project.ID + ".agent.created")
		defer unsubProject()

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents", CreateAgentRequest{
			Name:          "po-ok-agent",
			ProjectID:     project.ID,
			ProvisionOnly: true,
		})

		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		var raw map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &raw))
		assert.Equal(t, "true", string(raw["provisioned"]))

		var resp CreateAgentResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		require.NotNil(t, resp.Provisioned)
		assert.True(t, *resp.Provisioned)
		require.NotNil(t, resp.Agent)
		assert.Equal(t, project.Slug, resp.Agent.ProjectSlug)

		// Verify SSE agent.created and project.<id>.agent.created events carry projectSlug (ptone/scion#3083).
		for _, tc := range []struct {
			name    string
			ch      <-chan Event
			subject string
		}{
			{"agent.created", agentCh, "agent." + resp.Agent.ID + ".created"},
			{"project.agent.created", projectCh, "project." + project.ID + ".agent.created"},
		} {
			select {
			case evt := <-tc.ch:
				assert.Equal(t, tc.subject, evt.Subject)
				var rawEvt map[string]json.RawMessage
				require.NoError(t, json.Unmarshal(evt.Data, &rawEvt))
				assert.Equal(t, `"`+project.Slug+`"`, string(rawEvt["projectSlug"]), "%s raw JSON must carry projectSlug", tc.name)

				var data AgentCreatedEvent
				require.NoError(t, json.Unmarshal(evt.Data, &data))
				assert.Equal(t, project.Slug, data.ProjectSlug, tc.name)
				assert.True(t, data.ProvisionedOnly, tc.name)
			case <-time.After(2 * time.Second):
				t.Fatalf("timeout waiting for %s event", tc.name)
			}
		}
	})

	t.Run("provision-only failure sets provisioned false and keeps warning", func(t *testing.T) {
		disp := &skillFailDispatcher{provisionErr: errors.New("connection refused")}
		srv, _, project := setupCreateAgentServer(t, disp)

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents", CreateAgentRequest{
			Name:          "po-fail-agent",
			ProjectID:     project.ID,
			ProvisionOnly: true,
		})

		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		var raw map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &raw))
		assert.Equal(t, "false", string(raw["provisioned"]))

		var resp CreateAgentResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		require.NotNil(t, resp.Provisioned)
		assert.False(t, *resp.Provisioned)
		require.NotNil(t, resp.Agent)
		assert.Equal(t, project.Slug, resp.Agent.ProjectSlug)
		require.NotEmpty(t, resp.Warnings)
		assert.Contains(t, resp.Warnings[0], "Failed to provision on runtime broker:")
	})

	t.Run("full create omits provisioned and populates projectSlug", func(t *testing.T) {
		disp := &skillFailDispatcher{}
		srv, _, project := setupCreateAgentServer(t, disp)

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents", CreateAgentRequest{
			Name:          "full-create-agent",
			ProjectID:     project.ID,
			ProvisionOnly: false,
		})

		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		var raw map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &raw))
		_, hasProvisioned := raw["provisioned"]
		assert.False(t, hasProvisioned, "full create must omit provisioned")

		var resp CreateAgentResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Nil(t, resp.Provisioned)
		require.NotNil(t, resp.Agent)
		assert.Equal(t, project.Slug, resp.Agent.ProjectSlug)
	})
}

func TestAgentLifecycle_StartRelaysSkillResolutionError(t *testing.T) {
	for _, action := range []string{"start", "restart"} {
		t.Run(action, func(t *testing.T) {
			disp := &skillFailDispatcher{startErr: brokerSkillError(http.StatusTooManyRequests, "rate_limited", "30")}
			srv, s, project := setupCreateAgentServer(t, disp)
			agent := createLifecycleTestAgent(t, s, project, "lc-"+action, state.PhaseStopped)

			rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/"+action, nil)

			assertSkillErrorRelayed(t, rec, http.StatusTooManyRequests, "rate_limited")
			assert.Equal(t, "30", rec.Header().Get("Retry-After"))
		})
	}
}

// TestAgentLifecycle_SkillErrorClientDetails checks that a relayed skill
// failure gives the client only the skill and cause details, not the
// broker's start markers, which the dispatcher reads for the run ID.
func TestAgentLifecycle_SkillErrorClientDetails(t *testing.T) {
	body := `{"error":{"code":"skill_resolution_failed","message":"Failed to provision agent: required skill \"` +
		testSkillRef + `\" could not be resolved: not_found","details":{"skill":"` + testSkillRef +
		`","cause":"not_found","startAttempted":true,"runId":"run-1","currentRunId":"run-0"}}}`
	for _, action := range []string{"start", "restart"} {
		t.Run(action, func(t *testing.T) {
			disp := &skillFailDispatcher{startErr: &brokerStatusError{StatusCode: http.StatusNotFound, Body: body}}
			srv, s, project := setupCreateAgentServer(t, disp)
			agent := createLifecycleTestAgent(t, s, project, "lc-details-"+action, state.PhaseStopped)

			rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/"+action, nil)

			assertSkillErrorRelayed(t, rec, http.StatusNotFound, "not_found")
			var resp ErrorResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
			assert.Equal(t, map[string]interface{}{"skill": testSkillRef, "cause": "not_found"}, resp.Error.Details,
				"only skill and cause reach the client")
		})
	}
}

// TestAgentLifecycle_StartCallerDenialStays404 pins that a skill the caller
// cannot read (reported by the broker as not_found) stays a 404 on start.
func TestAgentLifecycle_StartCallerDenialStays404(t *testing.T) {
	disp := &skillFailDispatcher{startErr: brokerSkillError(http.StatusNotFound, "not_found", "")}
	srv, s, project := setupCreateAgentServer(t, disp)
	agent := createLifecycleTestAgent(t, s, project, "lc-denied", state.PhaseStopped)

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/start", nil)

	assertSkillErrorRelayed(t, rec, http.StatusNotFound, "not_found")
}

// TestAgentLifecycle_StartOtherErrorStays502 pins that non-relayed start
// failures (plain errors and broker 404 agent_not_found) keep the generic 502.
func TestAgentLifecycle_StartOtherErrorStays502(t *testing.T) {
	tests := []struct {
		name string
		err  error
	}{
		{name: "plain error", err: errors.New("connection refused")},
		{name: "broker 404 agent_not_found", err: &brokerStatusError{
			StatusCode: http.StatusNotFound,
			Body:       `{"error":{"code":"agent_not_found","message":"agent not found"}}`,
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			disp := &skillFailDispatcher{startErr: tc.err}
			srv, s, project := setupCreateAgentServer(t, disp)
			agent := createLifecycleTestAgent(t, s, project, "lc-other", state.PhaseStopped)

			rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/start", nil)

			require.Equal(t, http.StatusBadGateway, rec.Code, rec.Body.String())
		})
	}
}

// TestCreateAgent_ExistingAgentStartRelaysSkillResolutionError covers the
// create calls that start an existing agent in place (suspended, stopped with
// resume, and created/provisioning).
func TestCreateAgent_ExistingAgentStartRelaysSkillResolutionError(t *testing.T) {
	tests := []struct {
		name   string
		phase  state.Phase
		resume bool
	}{
		{name: "suspended", phase: state.PhaseSuspended, resume: true},
		{name: "stopped resume", phase: state.PhaseStopped, resume: true},
		{name: "created", phase: state.PhaseCreated},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			disp := &skillFailDispatcher{startErr: brokerSkillError(http.StatusGatewayTimeout, "timeout", "")}
			srv, s, project := setupCreateAgentServer(t, disp)
			agent := createLifecycleTestAgent(t, s, project, "existing-skill-fail", tc.phase)

			rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents", CreateAgentRequest{
				Name:      agent.Name,
				ProjectID: project.ID,
				Task:      "x",
				Resume:    tc.resume,
			})

			require.True(t, disp.startCalled, "the existing agent must have been started")
			assertSkillErrorRelayed(t, rec, http.StatusGatewayTimeout, "timeout")
		})
	}
}

// The start that follows a workspace upload (sync-to finalize) relays a
// required-skill resolution failure from the broker with its status and
// code, as the other start paths do, instead of a 502.
func TestWorkspaceSyncToFinalize_RelaysSkillResolutionError(t *testing.T) {
	disp := &skillFailDispatcher{createErr: brokerSkillError(http.StatusTooManyRequests, "rate_limited", "30")}
	srv, s, project := setupCreateAgentServer(t, disp)
	srv.SetStorage(newMockStorage("test-bucket"))
	agent := createSiteAgent(t, s, project, "ws-skill-fail", state.PhaseProvisioning, store.RunIntentStopped)

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/workspace/sync-to/finalize",
		map[string]any{"manifest": map[string]any{"version": "1.0", "files": []any{}}})
	assertSkillErrorRelayed(t, rec, http.StatusTooManyRequests, "rate_limited")
	assert.Equal(t, "30", rec.Header().Get("Retry-After"))
}

type provisionReplayBrokerFixture struct {
	srv      *Server
	store    store.Store
	project  *store.Project
	brokerID string
	gen      *fakeMintingTokenGenerator
	logs     *levelCapturingHandler

	mu        sync.Mutex
	calls     int
	reqIDs    []string
	sawDelete bool
}

func (f *provisionReplayBrokerFixture) createCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func (f *provisionReplayBrokerFixture) requestIDs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.reqIDs))
	copy(out, f.reqIDs)
	return out
}

func (f *provisionReplayBrokerFixture) deleteSeen() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sawDelete
}

// TestCreateAgent_ProvisionOnlyReplayFailureAfterNeedsReporting verifies that
// when a provision-only create fails on the replay request after the broker
// reported its env needs (e.g. a transport drop or broker 500), the create
// fails and rolls back the agent row, broker files, minted credentials, and
// any quota reservations instead of answering 201 with a startable row
// (ptone/scion#6096). A first-pass transport failure still answers 201 with a
// warning.
func TestCreateAgent_ProvisionOnlyReplayFailureAfterNeedsReporting(t *testing.T) {
	setupFakeBroker := func(t *testing.T, onCreate func(call int, w http.ResponseWriter, r *http.Request, req RemoteCreateAgentRequest)) *provisionReplayBrokerFixture {
		t.Helper()
		ctx := context.Background()

		f := &provisionReplayBrokerFixture{}
		fakeBroker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/api/v1/agents/") {
				f.mu.Lock()
				f.sawDelete = true
				f.mu.Unlock()
				w.WriteHeader(http.StatusNoContent)
				return
			}
			if r.Method == http.MethodPost && r.URL.Path == "/api/v1/agents" {
				var req RemoteCreateAgentRequest
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				f.mu.Lock()
				f.calls++
				call := f.calls
				f.reqIDs = append(f.reqIDs, req.RequestID)
				f.mu.Unlock()
				onCreate(call, w, r, req)
				return
			}
			http.NotFound(w, r)
		}))
		t.Cleanup(fakeBroker.Close)

		srv, s := testServer(t)
		project := setupCreateAgentProject(t, s)
		brokerID := project.DefaultRuntimeBrokerID

		broker, err := s.GetRuntimeBroker(ctx, brokerID)
		require.NoError(t, err)
		broker.Endpoint = fakeBroker.URL
		require.NoError(t, s.UpdateRuntimeBroker(ctx, broker))

		err = s.CreateEnvVar(ctx, &store.EnvVar{
			ID:            tid("as-needed-var"),
			Key:           "NEEDED_API_KEY",
			Value:         "resolved-value",
			Scope:         store.ScopeProject,
			ScopeID:       project.ID,
			InjectionMode: store.InjectionModeAsNeeded,
		})
		require.NoError(t, err)

		disp := NewHTTPAgentDispatcher(s, false, slog.Default())
		gen := &fakeMintingTokenGenerator{store: s}
		disp.SetTokenGenerator(gen)
		srv.SetDispatcher(disp)

		logs := &levelCapturingHandler{}
		srv.agentLifecycleLog = slog.New(logs)

		f.srv = srv
		f.store = s
		f.project = project
		f.brokerID = brokerID
		f.gen = gen
		f.logs = logs
		return f
	}

	hijackClose := func(w http.ResponseWriter) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "hijack unsupported", http.StatusInternalServerError)
			return
		}
		conn, _, err := hj.Hijack()
		if err != nil {
			return
		}
		_ = conn.Close()
	}

	t.Run("replay transport failure fails create and rolls back", func(t *testing.T) {
		f := setupFakeBroker(t, func(call int, w http.ResponseWriter, _ *http.Request, req RemoteCreateAgentRequest) {
			if call == 1 {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusAccepted)
				_ = json.NewEncoder(w).Encode(RemoteEnvRequirementsResponse{
					AgentID: req.ID,
					Needs:   []string{"NEEDED_API_KEY"},
				})
				return
			}
			hijackClose(w)
		})

		rec := doRequest(t, f.srv, http.MethodPost, "/api/v1/agents", CreateAgentRequest{
			Name:          "replay-transport-fail",
			ProjectID:     f.project.ID,
			ProvisionOnly: true,
		})

		require.Equal(t, http.StatusBadGateway, rec.Code, rec.Body.String())
		var errResp ErrorResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp))
		assert.Equal(t, ErrCodeRuntimeError, errResp.Error.Code)
		assert.NotEmpty(t, errResp.Error.Message)

		assert.Equal(t, 2, f.createCalls(), "pass 1 (needs) + pass 2 (replay) must both reach broker")
		reqIDs := f.requestIDs()
		require.Len(t, reqIDs, 2)
		assert.NotEqual(t, reqIDs[0], reqIDs[1], "replay must use a fresh RequestID")
		assert.True(t, f.deleteSeen(), "broker-side files must be cleaned up on replay failure")

		ctx := context.Background()
		listed, err := f.store.ListAgents(ctx, store.AgentFilter{ProjectID: f.project.ID}, store.ListOptions{})
		require.NoError(t, err)
		assert.Empty(t, listed.Items, "failed replay must not leave a startable agent row")

		require.Len(t, f.gen.jtis, 1, "credential should have been minted before pass 1")
		cred := getTestAgentCredential(t, f.store, f.gen.lastJTI())
		assert.NotNil(t, cred.RevokedAt, "minted credential must be revoked on replay failure")

		brokerDef, err := f.store.GetLimitDefinitionByName(ctx, store.LimitMaxAgentsPerBroker)
		require.NoError(t, err)
		brokerActive, err := f.store.CountActiveReservationsByScope(ctx, brokerDef.ID, store.QuotaScopeBroker)
		require.NoError(t, err)
		assert.Zero(t, brokerActive[f.brokerID], "no broker quota reservation may remain active")
		projDef, err := f.store.GetLimitDefinitionByName(ctx, store.LimitMaxAgentsPerProject)
		require.NoError(t, err)
		projActive, err := f.store.CountActiveReservationsByScope(ctx, projDef.ID, store.QuotaScopeProject)
		require.NoError(t, err)
		assert.Zero(t, projActive[f.project.ID], "no project quota reservation may remain active")

		foundWarn := false
		f.logs.mu.Lock()
		for _, r := range f.logs.records {
			if r.Level == slog.LevelWarn && strings.Contains(r.Message, "replay after needs-reporting failed") {
				foundWarn = true
			}
		}
		f.logs.mu.Unlock()
		assert.True(t, foundWarn, "replay failure must be logged at WARN")
	})

	t.Run("replay broker 500 fails create and rolls back", func(t *testing.T) {
		f := setupFakeBroker(t, func(call int, w http.ResponseWriter, _ *http.Request, req RemoteCreateAgentRequest) {
			if call == 1 {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusAccepted)
				_ = json.NewEncoder(w).Encode(RemoteEnvRequirementsResponse{
					AgentID: req.ID,
					Needs:   []string{"NEEDED_API_KEY"},
				})
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":{"code":"runtime_error","message":"disk full"}}`))
		})

		rec := doRequest(t, f.srv, http.MethodPost, "/api/v1/agents", CreateAgentRequest{
			Name:          "replay-500-fail",
			ProjectID:     f.project.ID,
			ProvisionOnly: true,
		})

		require.Equal(t, http.StatusBadGateway, rec.Code, rec.Body.String())
		assert.Equal(t, 2, f.createCalls())
		assert.True(t, f.deleteSeen(), "broker-side files must be cleaned up on replay failure")

		listed, err := f.store.ListAgents(context.Background(), store.AgentFilter{ProjectID: f.project.ID}, store.ListOptions{})
		require.NoError(t, err)
		assert.Empty(t, listed.Items, "failed replay must not leave a startable agent row")

		require.Len(t, f.gen.jtis, 1, "credential should have been minted before pass 1")
		cred := getTestAgentCredential(t, f.store, f.gen.lastJTI())
		assert.NotNil(t, cred.RevokedAt, "minted credential must be revoked on replay failure")
	})

	t.Run("first-pass transport failure still returns 201 warning", func(t *testing.T) {
		f := setupFakeBroker(t, func(_ int, w http.ResponseWriter, _ *http.Request, _ RemoteCreateAgentRequest) {
			hijackClose(w)
		})

		rec := doRequest(t, f.srv, http.MethodPost, "/api/v1/agents", CreateAgentRequest{
			Name:          "first-pass-transport-fail",
			ProjectID:     f.project.ID,
			ProvisionOnly: true,
		})

		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		assert.Equal(t, 1, f.createCalls())
		assert.False(t, f.deleteSeen(), "first-pass warning must not delete broker files")

		var resp CreateAgentResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		require.NotNil(t, resp.Agent)
		require.NotNil(t, resp.Provisioned)
		assert.False(t, *resp.Provisioned)
		require.NotEmpty(t, resp.Warnings)
		assert.True(t, strings.HasPrefix(resp.Warnings[0], api.ProvisionFailedWarningPrefix))

		got, err := f.store.GetAgent(context.Background(), resp.Agent.ID)
		require.NoError(t, err)
		assert.Equal(t, string(state.PhaseCreated), got.Phase)
		require.NotNil(t, got.AppliedConfig)
		assert.True(t, got.AppliedConfig.ProvisionFailed)
	})
}

// TestProvisionReplayFailedError_UnwrapPreservesCauseAndClassification pins the
// unwrap contract of provisionReplayFailedError: errors.Is and errors.As must
// reach the wrapped replay cause through both provisionReplayFailedError and
// the outer provisionSentError wrapper, and the handler's error classification
// must preserve non-502 status codes rather than falling back to 502.
func TestProvisionReplayFailedError_UnwrapPreservesCauseAndClassification(t *testing.T) {
	sentinel := errors.New("replay transport sentinel")
	wrappedSentinel := provisionReplayFailed(sentinel)
	assert.True(t, errors.Is(wrappedSentinel, errProvisionReplayFailed))
	assert.True(t, errors.Is(wrappedSentinel, sentinel), "errors.Is must traverse provisionReplayFailedError.Unwrap")
	assert.Equal(t, sentinel.Error(), wrappedSentinel.Error())

	brokerErr := &brokerStatusError{
		StatusCode: http.StatusNotFound,
		Body:       `{"error":{"code":"not_found","message":"template missing"}}`,
	}
	wrapped := provisionSent(provisionReplayFailed(brokerErr))
	assert.True(t, errors.Is(wrapped, errProvisionSent))
	assert.True(t, errors.Is(wrapped, errProvisionReplayFailed))

	var gotBrokerErr *brokerStatusError
	require.True(t, errors.As(wrapped, &gotBrokerErr), "errors.As must reach *brokerStatusError through provisionReplayFailedError.Unwrap")
	assert.Equal(t, http.StatusNotFound, gotBrokerErr.StatusCode)

	rec := httptest.NewRecorder()
	dispatchCreateErrorResponseForBroker(rec, wrapped, "agent-1", nil, "", nil)
	require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	var resp ErrorResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, ErrCodeNotFound, resp.Error.Code)
	assert.Contains(t, resp.Error.Message, "template missing")

	skillWrapped := provisionSent(provisionReplayFailed(brokerSkillError(http.StatusNotFound, "not_found", "")))
	assert.True(t, isSkillResolutionDispatchError(skillWrapped), "handler skill-error classification must see through provisionReplayFailedError.Unwrap")
}
