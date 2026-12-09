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

package scheduler

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestScheduleRunNow_AuthzAndCrossProjectIsolation(t *testing.T) {
	f := setupScheduleTest(t)
	ctx := context.Background()

	runCalled := false
	f.deps.runScheduleNowFn = func(_ context.Context, _ store.Schedule, evt store.ScheduledEvent, _ bool) RunNowOutcome {
		runCalled = true
		return RunNowOutcome{Status: RunNowStatusCompleted, Event: evt}
	}

	// Create a second project to verify cross-project isolation.
	otherProj := &store.Project{
		ID:   uuid.NewString(),
		Name: "other-project",
		Slug: "other-project",
	}
	require.NoError(t, f.store.CreateProject(ctx, otherProj))

	createRec := f.doSchedule(t, f.admin, http.MethodPost, "", CreateScheduleRequest{
		Name:      "authz-check",
		CronExpr:  "0 9 * * *",
		EventType: "message",
		AgentName: "all",
		Message:   "ping",
	})
	require.Equal(t, http.StatusCreated, createRec.Code, createRec.Body.String())
	var sched store.Schedule
	require.NoError(t, json.NewDecoder(createRec.Body).Decode(&sched))

	// 1. Cross-project access must fail with 404 (schedule does not belong to otherProj).
	crossRec := doSchedulerRequest(t, f.deps, f.svc, f.admin, http.MethodPost,
		"/api/v1/projects/"+otherProj.ID+"/schedules/"+sched.ID+"/run", nil)
	assert.Equal(t, http.StatusNotFound, crossRec.Code, crossRec.Body.String())

	// 2. Read-only user (scheduled_event.read, no scheduled_event.update) -> 403.
	reader := setupNonAdminUserWithPerms(t, f.store, []string{"scheduled_event.read", "scheduled_event.list", "project.read"})
	readerRec := f.doSchedule(t, reader, http.MethodPost, sched.ID+"/run", nil)
	assert.Equal(t, http.StatusForbidden, readerRec.Code, readerRec.Body.String())

	// 3. Creator who lost scheduled_event.update MUST NOT get the creatorStop exemption (403).
	creator := setupNonAdminUserWithPerms(t, f.store, []string{
		"scheduled_event.create", "scheduled_event.read", "project.read", "agent.read", "agent.message",
	})
	creatorSched := store.Schedule{
		ID:                   uuid.NewString(),
		ProjectID:            f.projectID,
		Name:                 "creator-no-update",
		CronExpr:             "0 9 * * *",
		EventType:            "message",
		Payload:              `{"agentName":"all","message":"hi"}`,
		Status:               store.ScheduleStatusActive,
		CreatedBy:            creator.ID(),
		InitiatorAttribution: store.InitiatorAttribution{InitiatorPrincipalKind: "user", InitiatorPrincipalID: creator.ID(), InitiatorCredentialKind: "session", AttributionVersion: 1, AuthorizationRevision: 1},
	}
	require.NoError(t, f.store.CreateSchedule(ctx, &creatorSched))

	// Creator CAN pause via creatorStop (with an interactive session
	// credential), but CANNOT run now without scheduled_event.update.
	f.deps.sessionCredAllowedFn = func(context.Context) bool { return true }
	creatorRunRec := f.doSchedule(t, creator, http.MethodPost, creatorSched.ID+"/run", nil)
	assert.Equal(t, http.StatusForbidden, creatorRunRec.Code, creatorRunRec.Body.String())
	assert.False(t, runCalled, "denied or cross-project /run must not invoke fire runtime")
}

// TestScheduleRunNow_MessageAuthzDenied verifies that a caller holding
// scheduled_event.update but lacking agent.message on the schedule's target
// agent is refused on /run (no confused-deputy message delivery).
func TestScheduleRunNow_MessageAuthzDenied(t *testing.T) {
	f := setupScheduleTest(t)
	ctx := context.Background()

	runCalled := false
	f.deps.runScheduleNowFn = func(_ context.Context, _ store.Schedule, evt store.ScheduledEvent, _ bool) RunNowOutcome {
		runCalled = true
		return RunNowOutcome{Status: RunNowStatusCompleted, Event: evt}
	}

	agent := &store.Agent{
		ID:        uuid.NewString(),
		Slug:      "restricted-worker",
		Name:      "Restricted Worker",
		ProjectID: f.projectID,
		Phase:     "running",
	}
	require.NoError(t, f.store.CreateAgent(ctx, agent))

	createRec := f.doSchedule(t, f.admin, http.MethodPost, "", CreateScheduleRequest{
		Name:      "msg-authz-check",
		CronExpr:  "0 9 * * *",
		EventType: "message",
		AgentName: agent.Slug,
		Message:   "restricted ping",
	})
	require.Equal(t, http.StatusCreated, createRec.Code, createRec.Body.String())
	var sched store.Schedule
	require.NoError(t, json.NewDecoder(createRec.Body).Decode(&sched))

	// Caller has scheduled_event.update and agent.read, but NOT agent.message.
	noMsgUser := setupNonAdminUserWithPerms(t, f.store, []string{
		"scheduled_event.read", "scheduled_event.update", "project.read", "agent.read",
	})
	rec := f.doSchedule(t, noMsgUser, http.MethodPost, sched.ID+"/run", nil)
	assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	assert.False(t, runCalled, "denied manual run must not invoke fire runtime")

	after, err := f.store.GetSchedule(ctx, sched.ID)
	require.NoError(t, err)
	assert.Equal(t, 0, after.RunCount, "denied manual run must not fire or increment RunCount")
}

// TestScheduleRunNow_DispatchAgentAuthzDenied verifies that a caller holding
// scheduled_event.update but lacking agent.create is refused on /run for a
// dispatch_agent schedule without writing a manual event or mutating counters.
func TestScheduleRunNow_DispatchAgentAuthzDenied(t *testing.T) {
	f := setupScheduleTest(t)
	ctx := context.Background()

	runCalled := false
	f.deps.runScheduleNowFn = func(_ context.Context, _ store.Schedule, evt store.ScheduledEvent, _ bool) RunNowOutcome {
		runCalled = true
		return RunNowOutcome{Status: RunNowStatusCompleted, Event: evt}
	}

	createRec := f.doSchedule(t, f.admin, http.MethodPost, "", CreateScheduleRequest{
		Name:      "dispatch-authz-check",
		CronExpr:  "0 9 * * *",
		EventType: "dispatch_agent",
		AgentName: "scheduled-worker",
	})
	require.Equal(t, http.StatusCreated, createRec.Code, createRec.Body.String())
	var sched store.Schedule
	require.NoError(t, json.NewDecoder(createRec.Body).Decode(&sched))

	// Caller has scheduled_event.update and project/agent read, but NOT agent.create.
	noCreateUser := setupNonAdminUserWithPerms(t, f.store, []string{
		"scheduled_event.read", "scheduled_event.update", "project.read", "agent.read",
	})
	rec := f.doSchedule(t, noCreateUser, http.MethodPost, sched.ID+"/run", nil)
	assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	assert.False(t, runCalled, "denied manual run must not invoke fire runtime")

	after, err := f.store.GetSchedule(ctx, sched.ID)
	require.NoError(t, err)
	assert.Equal(t, 0, after.RunCount, "denied manual run must not increment RunCount")
	assert.Equal(t, 0, after.ErrorCount, "denied manual run must not increment ErrorCount")

	evts, err := f.store.ListScheduledEvents(ctx, store.ScheduledEventFilter{
		ProjectID:  f.projectID,
		ScheduleID: sched.ID,
	}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	assert.Empty(t, evts.Items, "denied manual run must not write a manual event")
}
