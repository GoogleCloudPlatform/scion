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
	"fmt"
	"net/http"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ptone/scion#1978: a failed start on an agent that is already running (and
// so already holds its max_agents_per_broker reservation) must keep that
// reservation, and the broker must still reject a start beyond its cap.
func TestBrokerQuota_FailedStartOnRunningAgentKeepsReservation(t *testing.T) {
	srv, s := testServer(t)
	disp := &failingStartDispatcher{}
	srv.SetDispatcher(disp)
	setBrokerAgentCeiling(t, s, 1)

	broker, project := newQuotaTestBrokerAndProject(t, s, "rollback-running")
	running := newQuotaTestAgent(t, s, broker, project, "rollback-running", state.PhaseRunning)
	reserveBrokerSlot(t, s, broker, running.ID)
	require.EqualValues(t, 1, brokerReservationCount(t, s, broker.ID))

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+running.ID+"/start", nil)
	require.GreaterOrEqual(t, rec.Code, 500, rec.Body.String())
	require.EqualValues(t, 1, disp.startCount.Load(), "the start must have reached dispatch")
	assert.EqualValues(t, 1, brokerReservationCount(t, s, broker.ID),
		"a failed start must not release a reservation it did not create")

	// The broker is still full: another agent's start is rejected at the cap
	// and never dispatched.
	candidate := newQuotaTestAgent(t, s, broker, project, "rollback-candidate", state.PhaseStopped)
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+candidate.ID+"/start", nil)
	assert.Equal(t, http.StatusTooManyRequests, rec.Code, rec.Body.String())
	assert.EqualValues(t, 1, disp.startCount.Load(), "a start at the cap must not be dispatched")
	assert.EqualValues(t, 1, brokerReservationCount(t, s, broker.ID))
}

// A failed start that took a new reservation still rolls it back, so a
// stopped agent that fails to start does not strand a slot.
func TestBrokerQuota_FailedStartOnStoppedAgentReleasesNewReservation(t *testing.T) {
	srv, s := testServer(t)
	disp := &notSentStartDispatcher{}
	srv.SetDispatcher(disp)
	setBrokerAgentCeiling(t, s, 1)

	broker, project := newQuotaTestBrokerAndProject(t, s, "rollback-stopped")
	stopped := newQuotaTestAgent(t, s, broker, project, "rollback-stopped", state.PhaseStopped)
	require.EqualValues(t, 0, brokerReservationCount(t, s, broker.ID))

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+stopped.ID+"/start", nil)
	require.GreaterOrEqual(t, rec.Code, 500, rec.Body.String())
	require.EqualValues(t, 1, disp.startCount.Load())
	assert.EqualValues(t, 0, brokerReservationCount(t, s, broker.ID),
		"a failed start must roll back the reservation it created")
}

// A restart whose start leg fails with an unknown outcome ("simulated broker
// start failure") keeps the reservation: the start may have reached the
// runtime, so the slot is held until the start-claim reaper settles the
// restart's claim (ptone/scion#5143, erratum E-33c-1).
func TestBrokerQuota_AmbiguousRestartKeepsReservation(t *testing.T) {
	srv, s := testServer(t)
	disp := &failingStartDispatcher{}
	srv.SetDispatcher(disp)
	setBrokerAgentCeiling(t, s, 1)

	broker, project := newQuotaTestBrokerAndProject(t, s, "rollback-restart")
	running := newQuotaTestAgent(t, s, broker, project, "rollback-restart", state.PhaseRunning)
	reserveBrokerSlot(t, s, broker, running.ID)
	// The agent has a run, as every dispatched agent does: the confirmed
	// branch would record it stopped and release (ptone/scion#2550 P5).
	_, err := s.SetAgentRunID(context.Background(), running.ID, "run-x", nil)
	require.NoError(t, err)

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+running.ID+"/restart", nil)
	require.GreaterOrEqual(t, rec.Code, 500, rec.Body.String())
	assert.EqualValues(t, 1, brokerReservationCount(t, s, broker.ID), "an ambiguous restart keeps the reservation")
}

// notSentStartDispatcher fails every start before the request is sent: a
// start that definitely did not act.
type notSentStartDispatcher struct {
	quotaLifecycleDispatcher
}

func (d *notSentStartDispatcher) DispatchAgentStart(_ context.Context, _ *store.Agent, _ string, _ bool) error {
	d.startCount.Add(1)
	return fmt.Errorf("start: %w", errStartRequestNotSent)
}

// Restart tears the container down in its stop leg, so a start leg that
// definitely did not act leaves no container behind: the reservation is
// released and the agent recorded stopped.
func TestBrokerQuota_FailedRestartReleasesReservation(t *testing.T) {
	srv, s := testServer(t)
	disp := &notSentStartDispatcher{}
	srv.SetDispatcher(disp)
	setBrokerAgentCeiling(t, s, 1)

	broker, project := newQuotaTestBrokerAndProject(t, s, "rollback-restart-not-sent")
	running := newQuotaTestAgent(t, s, broker, project, "rollback-restart-not-sent", state.PhaseRunning)
	reserveBrokerSlot(t, s, broker, running.ID)
	_, err := s.SetAgentRunID(context.Background(), running.ID, "run-x", nil)
	require.NoError(t, err)

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+running.ID+"/restart", nil)
	require.GreaterOrEqual(t, rec.Code, 500, rec.Body.String())
	assert.EqualValues(t, 1, disp.startCount.Load())
	assert.EqualValues(t, 0, brokerReservationCount(t, s, broker.ID))
}

// ptone/scion#1978, ptone/scion#2710: when the stop leg of a restart fails,
// the container may still be running, so the restart aborts before the start
// leg, its reservation is kept, and the broker cap still holds.
func TestBrokerQuota_FailedStopLegKeepsReservation(t *testing.T) {
	for _, startFails := range []bool{true, false} {
		t.Run(fmt.Sprintf("startFails=%v", startFails), func(t *testing.T) {
			srv, s := testServer(t)
			if startFails {
				srv.SetDispatcher(&failingStopStartDispatcher{})
			} else {
				srv.SetDispatcher(&failingStopDispatcher{})
			}
			setBrokerAgentCeiling(t, s, 1)

			broker, project := newQuotaTestBrokerAndProject(t, s, "restart-stopfail")
			running := newQuotaTestAgent(t, s, broker, project, "restart-stopfail", state.PhaseRunning)
			reserveBrokerSlot(t, s, broker, running.ID)

			rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+running.ID+"/restart", nil)
			require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
			assert.EqualValues(t, 1, brokerReservationCount(t, s, broker.ID))
			assert.True(t, hasReservation(t, s, store.LimitMaxAgentsPerBroker, running.ID))

			other := newQuotaTestAgent(t, s, broker, project, "restart-stopfail-other", state.PhaseStopped)
			rec = doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+other.ID+"/start", nil)
			assert.Equal(t, http.StatusTooManyRequests, rec.Code, rec.Body.String())
		})
	}
}

// failingStopDispatcher fails only the stop leg.
type failingStopDispatcher struct {
	quotaLifecycleDispatcher
}

func (d *failingStopDispatcher) DispatchAgentStop(_ context.Context, _ *store.Agent) error {
	return errors.New("simulated broker stop failure")
}

// Suspended-agent wake via DM: a failed wake rolls back only a reservation
// it created.
func TestBrokerQuota_RollbackOnlyWhenCreated(t *testing.T) {
	srv, s := testServer(t)
	setBrokerAgentCeiling(t, s, 2)
	ctx := context.Background()

	broker, project := newQuotaTestBrokerAndProject(t, s, "rollback-unit")
	held := newQuotaTestAgent(t, s, broker, project, "rollback-held", state.PhaseRunning)
	reserveBrokerSlot(t, s, broker, held.ID)
	fresh := newQuotaTestAgent(t, s, broker, project, "rollback-fresh", state.PhaseSuspended)

	created, err := srv.checkAndReserveBrokerQuota(ctx, held)
	require.NoError(t, err)
	assert.False(t, created, "an existing reservation is not a new one")
	if created {
		_, _ = srv.releaseBrokerQuotaIf(ctx, held, store.AgentReleaseCond{
			ExpectedRunID:    held.RunID,
			NoStartKindClaim: true,
			NotCounted:       true,
		})
	}
	assert.EqualValues(t, 1, brokerReservationCount(t, s, broker.ID))

	created, err = srv.checkAndReserveBrokerQuota(ctx, fresh)
	require.NoError(t, err)
	assert.True(t, created)
	require.EqualValues(t, 2, brokerReservationCount(t, s, broker.ID))
	released, err := srv.releaseBrokerQuotaIf(ctx, fresh, store.AgentReleaseCond{
		ExpectedRunID:    fresh.RunID,
		NoStartKindClaim: true,
		NotCounted:       true,
	})
	require.NoError(t, err)
	assert.True(t, released)
	assert.EqualValues(t, 1, brokerReservationCount(t, s, broker.ID))
}

func TestQuotaService_ReserveReportsCreated(t *testing.T) {
	srv, s := testServer(t)
	setBrokerAgentCeiling(t, s, 1)
	ctx := context.Background()
	broker, _ := newQuotaTestBrokerAndProject(t, s, "reserve-created")
	qs := srv.quotaService

	created, err := qs.Reserve(ctx, store.LimitMaxAgentsPerBroker, broker.ID, store.QuotaScopeBroker, broker.ID, "res-a")
	require.NoError(t, err)
	assert.True(t, created)

	created, err = qs.Reserve(ctx, store.LimitMaxAgentsPerBroker, broker.ID, store.QuotaScopeBroker, broker.ID, "res-a")
	require.NoError(t, err)
	assert.False(t, created, "idempotent re-reserve")

	created, err = qs.Reserve(ctx, store.LimitMaxAgentsPerBroker, broker.ID, store.QuotaScopeBroker, broker.ID, "res-b")
	assert.ErrorIs(t, err, store.ErrQuotaExceeded)
	assert.False(t, created)

	created, err = qs.Reserve(ctx, "no-such-limit", broker.ID, store.QuotaScopeBroker, broker.ID, "res-c")
	require.NoError(t, err)
	assert.False(t, created, "no limit defined: nothing reserved")
}

// swappableStartDispatcher lets a test flip start dispatch between success
// and failure mid-test.
type swappableStartDispatcher struct {
	quotaLifecycleDispatcher
	failStart bool
}

func (d *swappableStartDispatcher) DispatchAgentStart(ctx context.Context, agent *store.Agent, task string, resume bool) error {
	if d.failStart {
		d.startCount.Add(1)
		return fmt.Errorf("simulated broker start failure: %w", errStartRequestNotSent)
	}
	return d.quotaLifecycleDispatcher.DispatchAgentStart(ctx, agent, task, resume)
}

// ptone/scion#6033: the per-project agent reservation follows the same
// lifecycle as the broker one. Stop and suspend release both; a start
// reserves both again; a failed start rolls back both, since it created
// them; delete releases both from an agent that holds them. (Before ptone/scion#6033 the project
// reservation lasted as long as the agent, ptone/scion#1978.)
func TestProjectQuota_FollowsBrokerLifecycle(t *testing.T) {
	disp := &swappableStartDispatcher{}
	srv, s, project := setupCreateAgentServer(t, disp)
	srv.SetDispatcher(disp)
	setBrokerAgentCeiling(t, s, 5)
	def, err := s.GetLimitDefinitionByName(context.Background(), store.LimitMaxAgentsPerProject)
	require.NoError(t, err)
	def.DefaultValue = 5
	_, err = s.UpdateLimitDefinition(context.Background(), def)
	require.NoError(t, err)

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents", CreateAgentRequest{
		Name: "project-quota-lifecycle", ProjectID: project.ID,
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var created CreateAgentResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &created))
	id := created.Agent.ID
	require.True(t, hasReservation(t, s, store.LimitMaxAgentsPerBroker, id))
	require.True(t, hasReservation(t, s, store.LimitMaxAgentsPerProject, id))

	post := func(action string) {
		t.Helper()
		rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+id+"/"+action, nil)
		require.Equal(t, http.StatusOK, rec.Code, "%s: %s", action, rec.Body.String())
	}

	post("stop")
	assert.False(t, hasReservation(t, s, store.LimitMaxAgentsPerBroker, id), "stop releases the broker slot")
	assert.False(t, hasReservation(t, s, store.LimitMaxAgentsPerProject, id), "stop releases the project slot")

	post("start")
	assert.True(t, hasReservation(t, s, store.LimitMaxAgentsPerBroker, id))
	assert.True(t, hasReservation(t, s, store.LimitMaxAgentsPerProject, id), "start reserves the project slot again")

	post("suspend")
	assert.False(t, hasReservation(t, s, store.LimitMaxAgentsPerBroker, id))
	assert.False(t, hasReservation(t, s, store.LimitMaxAgentsPerProject, id), "suspend releases the project slot")

	disp.failStart = true
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+id+"/start", nil)
	require.GreaterOrEqual(t, rec.Code, 500, rec.Body.String())
	assert.False(t, hasReservation(t, s, store.LimitMaxAgentsPerBroker, id), "failed start rolls back the new broker slot")
	assert.False(t, hasReservation(t, s, store.LimitMaxAgentsPerProject, id), "failed start rolls back the new project slot")

	// The failed start's outcome is unknown, so its start claim stays
	// unconfirmed and a further start is refused until it settles. The
	// agent can still be deleted.
	rec = doRequest(t, srv, http.MethodDelete, "/api/v1/agents/"+id, nil)
	require.Less(t, rec.Code, 300, rec.Body.String())
	assert.False(t, hasReservation(t, s, store.LimitMaxAgentsPerBroker, id))
	assert.False(t, hasReservation(t, s, store.LimitMaxAgentsPerProject, id))

	// Delete releases a project reservation the agent still holds.
	disp.failStart = false
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/agents", CreateAgentRequest{
		Name: "project-quota-lifecycle-delete", ProjectID: project.ID,
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var held CreateAgentResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &held))
	require.True(t, hasReservation(t, s, store.LimitMaxAgentsPerProject, held.Agent.ID))
	rec = doRequest(t, srv, http.MethodDelete, "/api/v1/agents/"+held.Agent.ID, nil)
	require.Less(t, rec.Code, 300, rec.Body.String())
	assert.False(t, hasReservation(t, s, store.LimitMaxAgentsPerBroker, held.Agent.ID))
	assert.False(t, hasReservation(t, s, store.LimitMaxAgentsPerProject, held.Agent.ID), "delete releases the project reservation")
}

// ptone/scion#1978: a restart holds the agent's broker reservation across
// the stop and start legs instead of releasing it and reserving again, so
// there is no point between the legs where another start could take the
// slot. The reservation row itself must survive the restart.
func TestBrokerQuota_RestartHoldsReservationAcrossLegs(t *testing.T) {
	srv, s := testServer(t)
	srv.SetDispatcher(&quotaLifecycleDispatcher{})
	setBrokerAgentCeiling(t, s, 1)

	broker, project := newQuotaTestBrokerAndProject(t, s, "restart-hold")
	running := newQuotaTestAgent(t, s, broker, project, "restart-hold", state.PhaseRunning)
	reserveBrokerSlot(t, s, broker, running.ID)
	before := brokerReservationIDs(t, s, broker.ID)
	require.Len(t, before, 1)

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+running.ID+"/restart", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, before, brokerReservationIDs(t, s, broker.ID),
		"restart must keep the existing reservation, not release and re-create it")
}

// ptone/scion#1978, ptone/scion#2710: a restart of a stopped agent whose
// stop leg fails aborts before the start leg, so it must not leave a
// reservation behind or the agent marked starting.
func TestBrokerQuota_RestartStoppedAgentStopLegFailsLeavesNoReservation(t *testing.T) {
	srv, s := testServer(t)
	srv.SetDispatcher(&failingStopStartDispatcher{})
	setBrokerAgentCeiling(t, s, 2)
	broker, project := newQuotaTestBrokerAndProject(t, s, "restart-stopped-bothfail")
	a := newQuotaTestAgent(t, s, broker, project, "restart-stopped-bothfail", state.PhaseStopped)

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+a.ID+"/restart", nil)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
	assert.EqualValues(t, 0, brokerReservationCount(t, s, broker.ID),
		"an aborted restart must not leave a reservation behind")
	assert.False(t, hasReservation(t, s, store.LimitMaxAgentsPerBroker, a.ID))
	got, err := s.GetAgent(context.Background(), a.ID)
	require.NoError(t, err)
	assert.Equal(t, string(state.PhaseStopped), got.Phase,
		"an aborted restart must leave a stopped agent stopped, not starting")
}

// assertCreateExistingAgentFailedStartReleases puts an agent into the state
// left by action ("suspend" or "stop"), which frees its broker slot, then
// re-creates it with a start that fails. The create reserved the slot, so it
// must roll the reservation back.
func assertCreateExistingAgentFailedStartReleases(t *testing.T, action string) {
	t.Helper()
	disp := &swappableStartDispatcher{}
	srv, s, project := setupCreateAgentServer(t, disp)
	srv.SetDispatcher(disp)
	setBrokerAgentCeiling(t, s, 2)
	brokerID := project.DefaultRuntimeBrokerID

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents", CreateAgentRequest{Name: "create-existing-fail", ProjectID: project.ID})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var cr CreateAgentResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &cr))
	require.NoError(t, s.UpdateAgentStatus(context.Background(), cr.Agent.ID, store.AgentStatusUpdate{Phase: string(state.PhaseRunning)}))
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+cr.Agent.ID+"/"+action, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.EqualValues(t, 0, brokerReservationCount(t, s, brokerID), action+" released the slot")

	disp.failStart = true
	before := disp.startCount.Load()
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/agents", CreateAgentRequest{Name: "create-existing-fail", ProjectID: project.ID, Resume: true})
	require.GreaterOrEqual(t, rec.Code, 500, rec.Body.String())
	require.Equal(t, before+1, disp.startCount.Load(), "the start reached dispatch")
	assert.EqualValues(t, 0, brokerReservationCount(t, s, brokerID),
		"create of an existing agent (after %s): a failed start rolls back the reservation it created", action)
}

// Create of an existing suspended agent (resume) whose start fails.
func TestBrokerQuota_CreateResumeSuspendedFailedStartReleases(t *testing.T) {
	assertCreateExistingAgentFailedStartReleases(t, "suspend")
}

// Create of an existing stopped agent (start) whose start fails.
func TestBrokerQuota_CreateStartStoppedFailedStartReleases(t *testing.T) {
	assertCreateExistingAgentFailedStartReleases(t, "stop")
}

// Waking a suspended agent for a DM reserves a slot; when the resume dispatch
// fails, the wake rolls that reservation back.
func TestBrokerQuota_WakeFailedStartReleases(t *testing.T) {
	srv, s := testServer(t)
	disp := &notSentStartDispatcher{}
	srv.SetDispatcher(disp)
	setBrokerAgentCeiling(t, s, 2)
	broker, project := newQuotaTestBrokerAndProject(t, s, "wake-failed-start")
	target := newQuotaTestAgent(t, s, broker, project, "wake-failed-start", state.PhaseSuspended)

	_, dmErr := srv.wakeAgentForDM(context.Background(), target)
	require.NotNil(t, dmErr)
	assert.Equal(t, http.StatusBadGateway, dmErr.HTTPStatus)
	assert.EqualValues(t, 1, disp.startCount.Load(), "the resume reached dispatch")
	assert.EqualValues(t, 0, brokerReservationCount(t, s, broker.ID), "a failed wake rolls back the reservation it created")
}
