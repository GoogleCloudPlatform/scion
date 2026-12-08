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
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/gcp"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// systemStartRecordingDispatcher counts start and restart calls for
// system-initiated start admissibility tests.
type systemStartRecordingDispatcher struct {
	createAgentDispatcher
	starts   int
	restarts int
}

func (d *systemStartRecordingDispatcher) DispatchAgentStart(_ context.Context, _ *store.Agent, _ string, _ bool) error {
	d.starts++
	return nil
}

func (d *systemStartRecordingDispatcher) DispatchAgentRestart(_ context.Context, _ *store.Agent) error {
	d.restarts++
	return nil
}

// Reconciled broker dispatches (op "start" and op "restart") refuse an agent
// whose assigned GCP service account is inadmissible, leave the agent in
// PhaseError with an actionable message, fail the dispatch row, and do not
// dispatch to the broker (ptone/scion#3177).
func TestReconcile_StartAndRestartRefusedForInadmissibleGCPSA(t *testing.T) {
	cases := []struct {
		name     string
		verified bool
		status   string
		mutate   func(t *testing.T, s store.Store, agent *store.Agent, sa *store.GCPServiceAccount)
		reason   string
	}{
		{name: "unverified", status: store.GCPVerificationUnverified, reason: "not verified"},
		{name: "deleted", verified: true, status: store.GCPVerificationVerified, reason: "no longer available",
			mutate: func(t *testing.T, s store.Store, _ *store.Agent, sa *store.GCPServiceAccount) {
				require.NoError(t, s.DeleteGCPServiceAccount(t.Context(), sa.ID))
			}},
		{name: "email changed", verified: true, status: store.GCPVerificationVerified, reason: "no longer matches",
			mutate: func(t *testing.T, s store.Store, agent *store.Agent, _ *store.GCPServiceAccount) {
				got, err := s.GetAgent(t.Context(), agent.ID)
				require.NoError(t, err)
				got.AppliedConfig.GCPIdentity.ServiceAccountEmail = "other@p.iam.gserviceaccount.com"
				require.NoError(t, s.UpdateAgent(t.Context(), got))
			}},
	}

	for i, tc := range cases {
		for _, op := range []string{"start", "restart"} {
			t.Run(tc.name+"/"+op, func(t *testing.T) {
				ctx := t.Context()
				srv, s := testServer(t)
				disp := &systemStartRecordingDispatcher{}
				srv.SetDispatcher(disp)

				suffix := fmt.Sprintf("reconcile-gcp-%s-%d", op, i)
				initialPhase := state.PhaseStopped
				if op == "restart" {
					initialPhase = state.PhaseRunning
				}
				agent := setupBrokerAgentInPhase(t, s, suffix, initialPhase)
				sa := assignAgentGCPSA(t, s, agent, suffix, tc.verified, tc.status)
				if tc.mutate != nil {
					tc.mutate(t, s, agent, sa)
				}

				row := &store.BrokerDispatch{
					ID:        tid("disp-" + suffix),
					BrokerID:  agent.RuntimeBrokerID,
					AgentID:   agent.ID,
					AgentSlug: agent.Slug,
					Op:        op,
					State:     "pending",
				}
				require.NoError(t, s.InsertBrokerDispatch(ctx, row))

				srv.ReconcileBroker(ctx, agent.RuntimeBrokerID)

				assert.Zero(t, disp.starts, "no start must be dispatched for inadmissible SA")
				assert.Zero(t, disp.restarts, "no restart must be dispatched for inadmissible SA")

				gotDisp, err := s.GetBrokerDispatch(ctx, row.ID)
				require.NoError(t, err)
				assert.Equal(t, "failed", gotDisp.State)
				assert.Contains(t, gotDisp.Error, "Cannot "+op+" agent")
				assert.Contains(t, gotDisp.Error, tc.reason)

				gotAgent, err := s.GetAgent(ctx, agent.ID)
				require.NoError(t, err)
				assert.Equal(t, string(state.PhaseError), gotAgent.Phase)
				assert.Contains(t, gotAgent.Message, "Cannot "+op+" agent")
				assert.Contains(t, gotAgent.Message, tc.reason)
			})
		}
	}
}

// Reconciled start and restart proceed when the assigned GCP service account
// is admissible.
func TestReconcile_StartAndRestartAllowedForAdmissibleGCPSA(t *testing.T) {
	for _, op := range []string{"start", "restart"} {
		t.Run(op, func(t *testing.T) {
			ctx := t.Context()
			srv, s := testServer(t)
			disp := &systemStartRecordingDispatcher{}
			srv.SetDispatcher(disp)

			suffix := "reconcile-gcp-ok-" + op
			agent := setupBrokerAgentInPhase(t, s, suffix, state.PhaseStopped)
			assignAgentGCPSA(t, s, agent, suffix, true, store.GCPVerificationVerified)

			row := &store.BrokerDispatch{
				ID:        tid("disp-" + suffix),
				BrokerID:  agent.RuntimeBrokerID,
				AgentID:   agent.ID,
				AgentSlug: agent.Slug,
				Op:        op,
				State:     "pending",
			}
			require.NoError(t, s.InsertBrokerDispatch(ctx, row))

			srv.ReconcileBroker(ctx, agent.RuntimeBrokerID)

			gotDisp, err := s.GetBrokerDispatch(ctx, row.ID)
			require.NoError(t, err)
			assert.Equal(t, "done", gotDisp.State, gotDisp.Error)
			if op == "start" {
				assert.Equal(t, 1, disp.starts)
			} else {
				assert.Equal(t, 1, disp.restarts)
			}
		})
	}
}

// Direct-message wake refuses to resume a suspended agent whose assigned GCP
// service account is inadmissible, records PhaseError with the refusal message
// on the agent row, and returns a structured AgentDMError without dispatching
// (ptone/scion#3177).
func TestWakeDM_RefusedForInadmissibleGCPSA(t *testing.T) {
	ctx := t.Context()
	srv, s := testServer(t)
	disp := &systemStartRecordingDispatcher{}
	srv.SetDispatcher(disp)

	agent := setupBrokerAgentInPhase(t, s, "wake-gcp-unverified", state.PhaseSuspended)
	assignAgentGCPSA(t, s, agent, "wake-gcp-unverified", false, store.GCPVerificationUnverified)
	agent, err := s.GetAgent(ctx, agent.ID)
	require.NoError(t, err)

	res, dmErr := srv.wakeAgentForDM(ctx, agent)
	assert.Nil(t, res)
	require.NotNil(t, dmErr)
	assert.Equal(t, http.StatusBadRequest, dmErr.HTTPStatus)
	assert.Equal(t, ErrCodeIdentityNotVerified, dmErr.Code)
	assert.Contains(t, dmErr.Message, "Cannot resume agent")
	assert.Contains(t, dmErr.Message, "not verified")
	assert.Zero(t, disp.starts, "no resume must be dispatched")

	got, err := s.GetAgent(ctx, agent.ID)
	require.NoError(t, err)
	assert.Equal(t, string(state.PhaseError), got.Phase)
	assert.Contains(t, got.Message, "Cannot resume agent")
	assert.Contains(t, got.Message, "not verified")
}

// A store error while checking GCP admissibility during DM wake fails closed
// with a 500 AgentDMError and does not start the agent.
func TestWakeDM_AdmissibilityStoreErrorFailsClosed(t *testing.T) {
	ctx := t.Context()
	srv, s, _, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
		return &hubstorefakes.HookStore{
			Store: inner,
			Fault: f,
			OnGetGCPServiceAccount: func(context.Context, string) (*store.GCPServiceAccount, error) {
				return nil, errors.New("injected sa lookup failure")
			},
		}
	})
	disp := &systemStartRecordingDispatcher{}
	srv.SetDispatcher(disp)

	agent := setupBrokerAgentInPhase(t, s, "wake-gcp-store-err", state.PhaseSuspended)
	assignAgentGCPSA(t, s, agent, "wake-gcp-store-err", true, store.GCPVerificationVerified)
	agent, err := s.GetAgent(ctx, agent.ID)
	require.NoError(t, err)
	fault.Arm()

	res, dmErr := srv.wakeAgentForDM(ctx, agent)
	assert.Nil(t, res)
	require.NotNil(t, dmErr)
	assert.Equal(t, http.StatusInternalServerError, dmErr.HTTPStatus)
	assert.Zero(t, disp.starts)
}

// Reincarnation worker re-checks GCP service account admissibility before
// DispatchAgentStart: if the SA becomes inadmissible mid-reincarnation (after
// the HTTP handler accepted the request), the worker refuses to start the
// container, fails the reincarnation record with the refusal reason, and
// leaves the agent in PhaseError (ptone/scion#3177).
func TestReincarnateWorker_StartRefusedWhenGCPSABecomesInadmissibleMidFlight(t *testing.T) {
	ctx := t.Context()
	disp := newReincarnateTestDispatcher()
	srv, s, project, broker := setupReincarnateTestServer(t, disp)
	agent := newReincarnateTestAgent(t, s, project, broker, nil)
	sa := assignAgentGCPSA(t, s, agent, "reinc-worker-gcp", true, store.GCPVerificationVerified)

	// Simulate the SA being deleted after the HTTP handler's pre-check passed
	// and before the worker dispatches the start leg.
	disp.reprovisionEcho = func(_ *store.AgentAppliedConfig) {
		_ = s.DeleteGCPServiceAccount(context.Background(), sa.ID)
	}

	self := agentIdentityFor(agent.ID, project.ID)
	req := reincarnateRequest(t, agent.ID, self, ReincarnateAgentRequest{})
	rec := httptest.NewRecorder()
	srv.handleReincarnateAgent(rec, req, agent.ID)
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())

	record := waitForReincarnationSettled(t, s, agent.ID)
	require.NotNil(t, record)
	assert.Equal(t, store.AgentReincarnationStateFailed, record.State)
	assert.Contains(t, record.Error, "Cannot reincarnate agent")
	assert.Contains(t, record.Error, "no longer available")

	disp.mu.Lock()
	starts := disp.startCalls
	disp.mu.Unlock()
	assert.Zero(t, starts, "worker must not dispatch start for inadmissible SA")

	got, err := s.GetAgent(ctx, agent.ID)
	require.NoError(t, err)
	assert.Equal(t, string(state.PhaseError), got.Phase)
	assert.Contains(t, got.Message, "Cannot reincarnate agent")
	assert.Contains(t, got.Message, "no longer available")
}

// Scheduled message wake (wakeFireTarget -> wakeOrAwaitStart -> wakeAgentForDM)
// refuses to resume a suspended target whose assigned GCP SA is inadmissible,
// returns the refusal error for the ScheduledEvent record, and leaves the
// agent in PhaseError (ptone/scion#3177).
func TestScheduledMessageWake_RefusedForInadmissibleGCPSA(t *testing.T) {
	ctx := t.Context()
	srv, s := testServer(t)
	disp := &systemStartRecordingDispatcher{}
	srv.SetDispatcher(disp)

	agent := setupBrokerAgentInPhase(t, s, "sched-wake-gcp", state.PhaseSuspended)
	assignAgentGCPSA(t, s, agent, "sched-wake-gcp", false, store.GCPVerificationFailed)
	agent, err := s.GetAgent(ctx, agent.ID)
	require.NoError(t, err)

	stillInit, err := srv.wakeFireTarget(ctx, "evt-gcp-1", "sched-gcp-1", agent)
	assert.False(t, stillInit)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Cannot resume agent")
	assert.Contains(t, err.Error(), "not verified")
	assert.Zero(t, disp.starts, "scheduled wake must not dispatch start for inadmissible SA")

	got, err := s.GetAgent(ctx, agent.ID)
	require.NoError(t, err)
	assert.Equal(t, string(state.PhaseError), got.Phase)
	assert.Contains(t, got.Message, "Cannot resume agent")
	assert.Contains(t, got.Message, "not verified")
}

// Scheduled dispatch_agent (createAgentHeadless) refuses to create and start
// an agent when the project's default GCP service account is not admissible
// (ptone/scion#3177).
func TestScheduledDispatchAgent_RefusedForInadmissibleDefaultGCPSA(t *testing.T) {
	ctx := t.Context()
	f := bypassAgentsSetup(t)
	sa := &store.GCPServiceAccount{
		ID:                 tid("sa-sched-unverified"),
		Scope:              store.ScopeProject,
		ScopeID:            f.proj.ID,
		Email:              "sched-unverified@test-proj.iam.gserviceaccount.com",
		ProjectID:          "test-proj",
		DisplayName:        "Unverified SA",
		Verified:           false,
		VerificationStatus: store.GCPVerificationUnverified,
	}
	require.NoError(t, f.store.CreateGCPServiceAccount(ctx, sa))

	proj, err := f.store.GetProject(ctx, f.proj.ID)
	require.NoError(t, err)
	if proj.Annotations == nil {
		proj.Annotations = map[string]string{}
	}
	proj.Annotations[projectSettingDefaultGCPIdentityMode] = store.GCPMetadataModeAssign
	proj.Annotations[projectSettingDefaultGCPIdentitySAID] = sa.ID
	require.NoError(t, f.store.UpdateProject(ctx, proj))

	err = fireScheduledDispatchAsOwner(t, f, "sched-bad-sa-agent")
	require.Error(t, err)

	_, getErr := f.store.GetAgentBySlug(ctx, f.proj.ID, "sched-bad-sa-agent")
	assert.ErrorIs(t, getErr, store.ErrNotFound, "agent must not be committed or started for inadmissible SA")
}

// startAgentCore applies the GCP admissibility check as defense in depth for
// any start path that enters it directly without an HTTP handler pre-check
// (such as command-run exec wakes or future bulk/system starts).
func TestStartAgentCore_RefusedForInadmissibleGCPSA(t *testing.T) {
	ctx := t.Context()
	srv, s := testServer(t)
	disp := &systemStartRecordingDispatcher{}
	srv.SetDispatcher(disp)

	agent := setupBrokerAgentInPhase(t, s, "core-gcp-unverified", state.PhaseSuspended)
	assignAgentGCPSA(t, s, agent, "core-gcp-unverified", false, store.GCPVerificationUnverified)
	agent, err := s.GetAgent(ctx, agent.ID)
	require.NoError(t, err)
	setBrokerAgentCeiling(t, s, 5)

	err = srv.startAgentCore(ctx, agent, StartOpts{
		Kind:   store.StartClaimWake,
		Resume: true,
	})
	require.Error(t, err)
	var refusal *gcp.GCPIdentityStartRefusalError
	require.ErrorAs(t, err, &refusal)
	assert.Equal(t, http.StatusBadRequest, refusal.HTTPStatus)
	assert.Equal(t, ErrCodeIdentityNotVerified, refusal.Code)
	assert.Contains(t, refusal.Message, "Cannot resume agent")
	assert.Contains(t, refusal.Message, "not verified")
	assert.Zero(t, disp.starts, "nothing must be dispatched")
	assert.False(t, hasReservation(t, s, store.LimitMaxAgentsPerBroker, agent.ID),
		"no broker quota reserved before refusal")
}
