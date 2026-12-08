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
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Start and restart fail fast with 400 when the assigned service account
// would be refused at token mint; nothing is dispatched and the agent is
// left as it was.
func TestAgentLifecycle_StartRefusedForInadmissibleGCPSA(t *testing.T) {
	cases := []struct {
		name     string
		verified bool
		status   string
		mutate   func(t *testing.T, s store.Store, agent *store.Agent, sa *store.GCPServiceAccount)
		reason   string
	}{
		{name: "unverified", status: store.GCPVerificationUnverified, reason: "not verified"},
		{name: "failed", status: store.GCPVerificationFailed, reason: "not verified"},
		{name: "deleted", verified: true, status: store.GCPVerificationVerified, reason: "no longer available",
			mutate: func(t *testing.T, s store.Store, _ *store.Agent, sa *store.GCPServiceAccount) {
				require.NoError(t, s.DeleteGCPServiceAccount(context.Background(), sa.ID))
			}},
		{name: "email changed", verified: true, status: store.GCPVerificationVerified, reason: "no longer matches",
			mutate: func(t *testing.T, s store.Store, agent *store.Agent, _ *store.GCPServiceAccount) {
				got, err := s.GetAgent(context.Background(), agent.ID)
				require.NoError(t, err)
				got.AppliedConfig.GCPIdentity.ServiceAccountEmail = "other@p.iam.gserviceaccount.com"
				require.NoError(t, s.UpdateAgent(context.Background(), got))
			}},
	}
	for i, tc := range cases {
		for _, action := range []string{api.AgentActionStart, api.AgentActionRestart} {
			t.Run(tc.name+"/"+action, func(t *testing.T) {
				srv, s := testServer(t)
				disp := &deleteGuardDispatcher{}
				srv.SetDispatcher(disp)
				suffix := fmt.Sprintf("gcp-%s-%d", action, i)
				agent := setupBrokerAgentInPhase(t, s, suffix, state.PhaseStopped)
				sa := assignAgentGCPSA(t, s, agent, suffix, tc.verified, tc.status)
				if tc.mutate != nil {
					tc.mutate(t, s, agent, sa)
				}

				rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/"+action, nil)
				require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
				assert.Contains(t, rec.Body.String(), tc.reason)
				assert.Contains(t, rec.Body.String(), "Cannot "+action+" agent")
				assert.Zero(t, disp.starts, "no start dispatch")
				assert.Zero(t, disp.stops, "restart must not stop the agent before refusing")

				got, err := s.GetAgent(context.Background(), agent.ID)
				require.NoError(t, err)
				assert.Equal(t, string(state.PhaseStopped), got.Phase)
			})
		}
	}
}

// Stop and suspend are never gated on the GCP identity: an agent with an
// inadmissible service account must still be stoppable.
func TestAgentLifecycle_StopSuspendNotGatedOnGCPSA(t *testing.T) {
	for _, action := range []string{api.AgentActionStop, api.AgentActionSuspend} {
		t.Run(action, func(t *testing.T) {
			srv, s := testServer(t)
			disp := &deleteGuardDispatcher{}
			srv.SetDispatcher(disp)
			suffix := "gcp-" + action
			agent := setupBrokerAgentInPhase(t, s, suffix, state.PhaseRunning)
			assignAgentGCPSA(t, s, agent, suffix, false, store.GCPVerificationFailed)

			rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/"+action, nil)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			assert.Equal(t, 1, disp.stops)
		})
	}
}

// An admissible (verified, reachable, matching) service account starts.
func TestAgentLifecycle_StartAllowedForAdmissibleGCPSA(t *testing.T) {
	for _, action := range []string{api.AgentActionStart, api.AgentActionRestart} {
		t.Run(action, func(t *testing.T) {
			srv, s := testServer(t)
			disp := &deleteGuardDispatcher{}
			srv.SetDispatcher(disp)
			suffix := "gcp-ok-" + action
			agent := setupBrokerAgentInPhase(t, s, suffix, state.PhaseStopped)
			assignAgentGCPSA(t, s, agent, suffix, true, store.GCPVerificationVerified)

			rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/"+action, nil)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			assert.Equal(t, 1, disp.starts)
		})
	}
}

// A hub-scoped assignment is inadmissible while gcpIamCheckMode is not
// enforce -- the same refusal the token-mint gate applies.
func TestAgentLifecycle_StartRefusedForHubScopedSAWithoutEnforce(t *testing.T) {
	srv, s := testServer(t)
	disp := &deleteGuardDispatcher{}
	srv.SetDispatcher(disp)
	agent := setupBrokerAgentInPhase(t, s, "gcp-hub-mode", state.PhaseStopped)
	sa := assignAgentGCPSA(t, s, agent, "gcp-hub-mode", true, store.GCPVerificationVerified)

	// Repoint the agent at a hub-scoped copy (Scope cannot be updated in place).
	hubSA := *sa
	hubSA.ID = tid("sa-start-gcp-hub-mode-hub")
	hubSA.Scope, hubSA.ScopeID = store.ScopeHub, srv.HubID()
	hubSA.Email = "hub-" + sa.Email
	require.NoError(t, s.CreateGCPServiceAccount(context.Background(), &hubSA))
	got, err := s.GetAgent(context.Background(), agent.ID)
	require.NoError(t, err)
	got.AppliedConfig.GCPIdentity.ServiceAccountID = hubSA.ID
	got.AppliedConfig.GCPIdentity.ServiceAccountEmail = hubSA.Email
	require.NoError(t, s.UpdateAgent(context.Background(), got))

	srv.mu.RLock()
	mode := srv.saAssignCheckMode
	srv.mu.RUnlock()
	require.NotEqual(t, SAAssignCheckEnforce, mode, "test assumes the default mode is not enforce")

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/start", nil)
	// identity_assign_denied is a 403 on every path (ptone/scion#4019).
	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"code":"`+ErrCodeIdentityAssignDenied+`"`)
	assert.True(t, strings.Contains(rec.Body.String(), "gcpIamCheckMode=enforce"), rec.Body.String())
	assert.Zero(t, disp.starts)
}

// A restart refused on a running agent leaves it running: phase and run
// intent are untouched, and nothing is stopped or started.
func TestAgentLifecycle_RunningRestartRefusedLeavesAgentRunning(t *testing.T) {
	srv, s := testServer(t)
	disp := &deleteGuardDispatcher{}
	srv.SetDispatcher(disp)
	ctx := context.Background()
	agent := setupBrokerAgentInPhase(t, s, "gcp-running-restart", state.PhaseRunning)
	_, err := s.SetRunIntent(ctx, agent.ID, store.RunIntentRunning)
	require.NoError(t, err)
	assignAgentGCPSA(t, s, agent, "gcp-running-restart", false, store.GCPVerificationFailed)
	before, err := s.GetAgent(ctx, agent.ID)
	require.NoError(t, err)
	require.NotNil(t, before.RunIntentAt)

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/restart", nil)
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	assert.Zero(t, disp.stops, "the running agent must not be stopped")
	assert.Zero(t, disp.starts)

	after, err := s.GetAgent(ctx, agent.ID)
	require.NoError(t, err)
	assert.Equal(t, string(state.PhaseRunning), after.Phase)
	assert.Equal(t, store.RunIntentRunning, after.RunIntent)
	require.NotNil(t, after.RunIntentAt)
	assert.True(t, before.RunIntentAt.Equal(*after.RunIntentAt), "run intent must not be rewritten")
}

// A store failure while checking admissibility is a 500, not a 400: the
// assignment was not shown to be inadmissible, and the start does not proceed.
// The injected error wraps a store sentinel (ErrVersionConflict) that
// writeErrorFromErr would map to 409, pinning that this path answers a plain
// 500 whatever the store returns.
func TestAgentLifecycle_StartAdmissibilityStoreErrorIs500(t *testing.T) {
	srv, s, _, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
		return &hubstorefakes.HookStore{
			Store: inner,
			Fault: f,
			OnGetGCPServiceAccount: func(context.Context, string) (*store.GCPServiceAccount, error) {
				return nil, fmt.Errorf("injected lookup failure: %w", store.ErrVersionConflict)
			},
		}
	})
	disp := &deleteGuardDispatcher{}
	srv.SetDispatcher(disp)
	agent := setupBrokerAgentInPhase(t, s, "gcp-store-err", state.PhaseStopped)
	assignAgentGCPSA(t, s, agent, "gcp-store-err", true, store.GCPVerificationVerified)
	fault.Arm()

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/start", nil)
	require.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
	assert.NotContains(t, rec.Body.String(), "injected lookup failure", "internal error detail is not echoed")
	assert.Zero(t, disp.starts)
}

// handleExistingAgent is the path the CLI uses to start or resume an
// existing agent (POST /agents with the agent's name). Each branch that
// starts or resumes applies the same refusal as the lifecycle route.
func TestHandleExistingAgent_GCPIdentityStartRefusal(t *testing.T) {
	branches := []struct {
		name   string
		phase  state.Phase
		resume bool
		verb   string
	}{
		{name: "suspended resume", phase: state.PhaseSuspended, resume: true, verb: "resume"},
		{name: "stopped resume in place", phase: state.PhaseStopped, resume: true, verb: "resume"},
		{name: "created start", phase: state.PhaseCreated, verb: "start"},
	}
	for i, br := range branches {
		for _, admissible := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/admissible=%v", br.name, admissible), func(t *testing.T) {
				f := handleExistingAgentAuthzSetup(t)
				disp := &deleteGuardDispatcher{}
				f.srv.SetDispatcher(disp)
				ctx := context.Background()
				name := fmt.Sprintf("hea-gcp-%d-%v", i, admissible)
				agent := f.agent(t, name, string(br.phase))
				before, err := f.store.GetAgent(ctx, agent.ID)
				require.NoError(t, err)
				status := store.GCPVerificationFailed
				if admissible {
					status = store.GCPVerificationVerified
				}
				assignAgentGCPSA(t, f.store, agent, name, admissible, status)
				// A ceiling makes the broker quota reservation observable.
				setBrokerAgentCeiling(t, f.store, 5)

				body := map[string]interface{}{"name": agent.Slug, "projectId": f.project.ID, "task": "new task text"}
				if br.resume {
					body["resume"] = true
				}
				rec := doRequestAsUser(t, f.srv, f.owner, http.MethodPost, "/api/v1/agents", body)

				if admissible {
					require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
					assert.Equal(t, 1, disp.starts, "an admissible assignment proceeds to dispatch")
					if br.phase != state.PhaseCreated {
						// The resume branches reserve a broker slot; seeing it
						// here shows the refused-case assertion below is live.
						assert.True(t, hasReservation(t, f.store, store.LimitMaxAgentsPerBroker, agent.ID))
					}
					return
				}
				require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
				assert.Contains(t, rec.Body.String(), "Cannot "+br.verb+" agent")
				assert.Contains(t, rec.Body.String(), "not verified")
				assert.Zero(t, disp.starts, "nothing dispatched")
				assert.False(t, disp.deleteCalled)

				got, err := f.store.GetAgent(ctx, agent.ID)
				require.NoError(t, err)
				assert.Equal(t, string(br.phase), got.Phase)
				assert.Equal(t, before.RunIntent, got.RunIntent, "no run-intent write before the refusal")
				require.NotNil(t, got.AppliedConfig)
				assert.Equal(t, before.AppliedConfig.Task, got.AppliedConfig.Task, "the request's task is not applied")
				assert.False(t, hasReservation(t, f.store, store.LimitMaxAgentsPerBroker, agent.ID),
					"no broker quota reserved before the refusal")
			})
		}
	}
}
