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

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/firepayload"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtestutil"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSchedule_Create(t *testing.T) {
	f := setupScheduleTest(t)

	req := CreateScheduleRequest{
		Name:      "daily-standup",
		CronExpr:  "0 9 * * 1-5",
		EventType: "message",
		AgentName: "all",
		Message:   "Good morning! Status update please.",
	}

	rec := f.doSchedule(t, f.admin, http.MethodPost, "", req)
	assert.Equal(t, http.StatusCreated, rec.Code)

	var sched store.Schedule
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&sched))

	assert.NotEmpty(t, sched.ID)
	assert.Equal(t, f.projectID, sched.ProjectID)
	assert.Equal(t, "daily-standup", sched.Name)
	assert.Equal(t, "0 9 * * 1-5", sched.CronExpr)
	assert.Equal(t, "message", sched.EventType)
	assert.Equal(t, store.ScheduleStatusActive, sched.Status)
	assert.NotNil(t, sched.NextRunAt)
	assert.NotEmpty(t, sched.Payload)
}

// TestSchedule_CreateWithWakeFlag: wake on the create request reaches the
// stored message payload (ptone/scion#7734).
func TestSchedule_CreateWithWakeFlag(t *testing.T) {
	f := setupScheduleTest(t)

	req := CreateScheduleRequest{
		Name:      "wake-poke",
		CronExpr:  "*/5 * * * *",
		EventType: "message",
		AgentName: "all",
		Message:   "recheck",
		Wake:      true,
	}
	rec := f.doSchedule(t, f.admin, http.MethodPost, "", req)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

	var sched store.Schedule
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&sched))
	var payload firepayload.MessageEventPayload
	require.NoError(t, json.Unmarshal([]byte(sched.Payload), &payload))
	assert.True(t, payload.Wake)

	// wake is refused on any event type but message.
	rec = f.doSchedule(t, f.admin, http.MethodPost, "", CreateScheduleRequest{
		Name: "wake-dispatch", CronExpr: "*/5 * * * *", EventType: "dispatch_agent", AgentName: "new-agent", Wake: true,
	})
	assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "wake applies to message and exec events only")
}

func TestSchedule_CreateDispatchAgentRequiresAgentCreateScope(t *testing.T) {
	f := setupScheduleTest(t)

	req := CreateScheduleRequest{
		Name:      "spawn-worker",
		CronExpr:  "0 * * * *",
		EventType: "dispatch_agent",
		AgentName: "scheduled-worker",
	}

	rec := f.doSchedule(t, f.authorAgentIdentity(principal.ScopeProjectRead), http.MethodPost, "", req)
	assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), string(principal.ScopeAgentCreate))

	rec = f.doSchedule(t, f.authorAgentIdentity(principal.ScopeProjectRead, principal.ScopeAgentCreate), http.MethodPost, "", req)
	assert.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
}

// An agent caller's PATCH converting a message schedule to dispatch_agent
// is refused, and the schedule keeps its type. Agent callers do not edit
// schedule definitions; the agent:create gate on this conversion is
// covered for user callers by
// TestSchedule_UpdateDispatchAgentScopedUATNeedsUpdateAndAgentCreate.
func TestSchedule_UpdateToDispatchAgentRefusedForAgentCaller(t *testing.T) {
	f := setupScheduleTest(t)

	createRec := f.doSchedule(t, f.admin, http.MethodPost, "",
		CreateScheduleRequest{
			Name:      "message-first",
			CronExpr:  "0 * * * *",
			EventType: "message",
			AgentName: "worker",
			Message:   "ping",
		})
	require.Equal(t, http.StatusCreated, createRec.Code, createRec.Body.String())
	var sched store.Schedule
	require.NoError(t, json.NewDecoder(createRec.Body).Decode(&sched))

	rec := f.doSchedule(t, f.authorAgentIdentity(principal.ScopeProjectRead), http.MethodPatch, sched.ID,
		UpdateScheduleRequest{EventType: "dispatch_agent", Payload: `{"agentName":"scheduled-worker"}`})
	assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	assert.JSONEq(t, testAgentScopeForbiddenBody, rec.Body.String())
	stored, err := f.store.GetSchedule(context.Background(), sched.ID)
	require.NoError(t, err)
	assert.Equal(t, "message", stored.EventType)
}

// TestSchedule_CreateDispatchAgentScopedUATNeedsBothSelectors covers
// recurring-schedule create of a dispatch_agent schedule by a scoped UAT of
// a project owner: a project or hub token is admitted when it carries
// scheduled_event:create and agent:create, and refused with 403 when either
// selector is missing. The same unscoped user is admitted.
func TestSchedule_CreateDispatchAgentScopedUATNeedsBothSelectors(t *testing.T) {
	f := setupScheduleTest(t)
	ownerUser := setupScopedDispatchAgentOwner(t, f.store, f.projectID, hubtestutil.TID("sched-create-dispatch-owner"))

	request := func(name string) CreateScheduleRequest {
		return CreateScheduleRequest{
			Name:      name,
			CronExpr:  "0 * * * *",
			EventType: "dispatch_agent",
			AgentName: "scoped-worker",
		}
	}

	t.Run("unscoped project owner allowed", func(t *testing.T) {
		rec := f.doSchedule(t, ownerUser, http.MethodPost, "", request("scoped-dispatch-session"))
		assert.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	})

	for _, boundary := range []struct {
		name     string
		boundary principal.TokenBoundary
	}{
		{"project-scoped", principal.TokenBoundary{Kind: principal.BoundaryKindProject, ProjectID: f.projectID}},
		{"hub-scoped", principal.TokenBoundary{Kind: principal.BoundaryKindHub}},
	} {
		t.Run(boundary.name+" UAT with both selectors admitted", func(t *testing.T) {
			scoped := scheduleTestUAT(t, ownerUser, boundary.boundary, "scheduled_event:create", "agent:create")
			rec := f.doSchedule(t, scoped, http.MethodPost, "", request("scoped-dispatch-"+boundary.name))
			assert.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		})
		t.Run(boundary.name+" UAT without scheduled_event:create refused", func(t *testing.T) {
			scoped := scheduleTestUAT(t, ownerUser, boundary.boundary, "scheduled_event:read", "agent:create")
			rec := f.doSchedule(t, scoped, http.MethodPost, "", request("scoped-dispatch-nocreate-"+boundary.name))
			assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
		})
		t.Run(boundary.name+" UAT without agent:create refused", func(t *testing.T) {
			scoped := scheduleTestUAT(t, ownerUser, boundary.boundary, "scheduled_event:create", "agent:read")
			rec := f.doSchedule(t, scoped, http.MethodPost, "", request("scoped-dispatch-noagent-"+boundary.name))
			assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
		})
	}
}

// TestSchedule_UpdateDispatchAgentScopedUATNeedsUpdateAndAgentCreate covers
// every alternate mutation of an existing schedule that changes what a
// future dispatch_agent dispatch does or who it runs as: converting a
// message schedule to dispatch_agent, and re-targeting (editing the payload
// of) an existing dispatch_agent schedule. A project-scoped UAT needs
// scheduled_event:update and agent:create: with both it is admitted and the
// revision records the token's bounded ceiling; without either it is
// refused with 403 and nothing changes. The same unscoped user is admitted.
func TestSchedule_UpdateDispatchAgentScopedUATNeedsUpdateAndAgentCreate(t *testing.T) {
	f := setupScheduleTest(t)
	ownerUser := setupScopedDispatchAgentOwner(t, f.store, f.projectID, hubtestutil.TID("sched-update-dispatch-owner"))
	projBnd := principal.TokenBoundary{Kind: principal.BoundaryKindProject, ProjectID: f.projectID}
	scoped := scheduleTestUAT(t, ownerUser, projBnd, "scheduled_event:update", "agent:create")
	refused := map[string]principal.Identity{
		"without scheduled_event:update": scheduleTestUAT(t, ownerUser, projBnd, "scheduled_event:create", "agent:create"),
		"without agent:create":           scheduleTestUAT(t, ownerUser, projBnd, "scheduled_event:update", "agent:read"),
	}

	create := func(t *testing.T, req CreateScheduleRequest) string {
		t.Helper()
		createRec := f.doSchedule(t, ownerUser, http.MethodPost, "", req)
		require.Equal(t, http.StatusCreated, createRec.Code, createRec.Body.String())
		var sched store.Schedule
		require.NoError(t, json.NewDecoder(createRec.Body).Decode(&sched))
		return sched.ID
	}
	check := func(t *testing.T, id string, update UpdateScheduleRequest) {
		t.Helper()
		before := loadScheduleRevision(t, f.store, id)
		for label, identity := range refused {
			rec := f.doSchedule(t, identity, http.MethodPatch, id, update)
			assert.Equal(t, http.StatusForbidden, rec.Code, "%s: %s", label, rec.Body.String())
			assert.Equal(t, before, loadScheduleRevision(t, f.store, id), label)
		}
		rec := f.doSchedule(t, scoped, http.MethodPatch, id, update)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		after := loadScheduleRevision(t, f.store, id)
		assert.Equal(t, store.EffectCeilingBounded, after.Ceiling.Kind)
		assert.Equal(t, string(principal.BoundaryKindProject), after.Ceiling.BoundaryKind)
		assert.Equal(t, f.projectID, after.Ceiling.BoundaryProjectID)
		assert.Equal(t, store.InitiatorCredentialKindUAT, after.Attribution.InitiatorCredentialKind)
		assert.Equal(t, before.Attribution.AuthorizationRevision+1, after.Attribution.AuthorizationRevision)
	}

	t.Run("convert message schedule to dispatch_agent", func(t *testing.T) {
		id := create(t, CreateScheduleRequest{
			Name: "message-first-scoped", CronExpr: "0 * * * *",
			EventType: "message", AgentName: "worker", Message: "ping",
		})
		check(t, id, UpdateScheduleRequest{EventType: "dispatch_agent", Payload: `{"agentName":"worker-c"}`})
	})

	t.Run("re-target existing dispatch_agent schedule", func(t *testing.T) {
		id := create(t, CreateScheduleRequest{
			Name: "existing-dispatch-scoped", CronExpr: "0 * * * *",
			EventType: "dispatch_agent", AgentName: "worker-a",
		})
		check(t, id, UpdateScheduleRequest{Payload: `{"agentName":"worker-b"}`})

		// The same unscoped user is admitted.
		rec := f.doSchedule(t, ownerUser, http.MethodPatch, id,
			UpdateScheduleRequest{Payload: `{"agentName":"worker-d"}`})
		assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	})
}

// TestSchedule_ResumeDispatchAgentScopedUATNeedsUpdateAndAgentCreate covers
// resume: resuming a paused dispatch_agent schedule re-arms future runs. A
// project-scoped UAT needs scheduled_event:update and agent:create: without
// either it is refused with 403 and the schedule stays paused; with both it
// resumes the schedule. The unscoped project owner resumes it too.
func TestSchedule_ResumeDispatchAgentScopedUATNeedsUpdateAndAgentCreate(t *testing.T) {
	f := setupScheduleTest(t)
	ownerUser := setupScopedDispatchAgentOwner(t, f.store, f.projectID, hubtestutil.TID("sched-resume-dispatch-owner"))
	projBnd := principal.TokenBoundary{Kind: principal.BoundaryKindProject, ProjectID: f.projectID}
	scoped := scheduleTestUAT(t, ownerUser, projBnd, "scheduled_event:update", "agent:create")

	createRec := f.doSchedule(t, ownerUser, http.MethodPost, "",
		CreateScheduleRequest{
			Name: "resume-dispatch-scoped", CronExpr: "0 * * * *",
			EventType: "dispatch_agent", AgentName: "resume-worker",
		})
	require.Equal(t, http.StatusCreated, createRec.Code, createRec.Body.String())
	var sched store.Schedule
	require.NoError(t, json.NewDecoder(createRec.Body).Decode(&sched))
	pauseSchedule(t, f, ownerUser, sched.ID)

	t.Run("scoped UAT without a required selector is refused", func(t *testing.T) {
		for label, identity := range map[string]principal.Identity{
			"without scheduled_event:update": scheduleTestUAT(t, ownerUser, projBnd, "scheduled_event:create", "agent:create"),
			"without agent:create":           scheduleTestUAT(t, ownerUser, projBnd, "scheduled_event:update", "agent:read"),
		} {
			rec := f.doSchedule(t, identity, http.MethodPost, sched.ID+"/resume", nil)
			assert.Equal(t, http.StatusForbidden, rec.Code, "%s: %s", label, rec.Body.String())
			got, err := f.store.GetSchedule(context.Background(), sched.ID)
			require.NoError(t, err)
			assert.Equal(t, store.ScheduleStatusPaused, got.Status, label)
		}
	})

	t.Run("scoped UAT with both selectors resumes it", func(t *testing.T) {
		rec := f.doSchedule(t, scoped, http.MethodPost, sched.ID+"/resume", nil)
		assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	})

	t.Run("unscoped project owner can resume it", func(t *testing.T) {
		pauseSchedule(t, f, ownerUser, sched.ID)
		rec := f.doSchedule(t, ownerUser, http.MethodPost, sched.ID+"/resume", nil)
		assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	})
}

func TestSchedule_CreateInvalidCron(t *testing.T) {
	f := setupScheduleTest(t)

	req := CreateScheduleRequest{
		Name:      "bad-cron",
		CronExpr:  "not a cron expression",
		EventType: "message",
		AgentName: "worker",
		Message:   "test",
	}

	rec := f.doSchedule(t, f.admin, http.MethodPost, "", req)
	assert.Equal(t, http.StatusBadRequest, rec.Code)
}

func TestSchedule_CreateMissingFields(t *testing.T) {
	f := setupScheduleTest(t)

	// Missing name
	rec := f.doSchedule(t, f.admin, http.MethodPost, "",
		CreateScheduleRequest{CronExpr: "0 * * * *", EventType: "message", AgentName: "worker", Message: "m"})
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	// Missing cron
	rec = f.doSchedule(t, f.admin, http.MethodPost, "",
		CreateScheduleRequest{Name: "test", EventType: "message", AgentName: "worker", Message: "m"})
	assert.Equal(t, http.StatusBadRequest, rec.Code)
}

func TestSchedule_List(t *testing.T) {
	f := setupScheduleTest(t)

	// Create two schedules
	for _, name := range []string{"sched-1", "sched-2"} {
		rec := f.doSchedule(t, f.admin, http.MethodPost, "",
			CreateScheduleRequest{
				Name: name, CronExpr: "0 * * * *", EventType: "message",
				AgentName: "worker", Message: "hello",
			})
		require.Equal(t, http.StatusCreated, rec.Code)
	}

	// List
	rec := f.doSchedule(t, f.admin, http.MethodGet, "", nil)
	assert.Equal(t, http.StatusOK, rec.Code)

	var resp ListSchedulesResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
	assert.Equal(t, 2, resp.TotalCount)
	assert.Len(t, resp.Schedules, 2)
}

func TestSchedule_Get(t *testing.T) {
	f := setupScheduleTest(t)

	// Create
	rec := f.doSchedule(t, f.admin, http.MethodPost, "",
		CreateScheduleRequest{
			Name: "get-test", CronExpr: "30 8 * * *", EventType: "message",
			AgentName: "worker", Message: "hello",
		})
	require.Equal(t, http.StatusCreated, rec.Code)

	var created store.Schedule
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&created))

	// Get
	rec = f.doSchedule(t, f.admin, http.MethodGet, created.ID, nil)
	assert.Equal(t, http.StatusOK, rec.Code)

	var got store.Schedule
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&got))
	assert.Equal(t, created.ID, got.ID)
	assert.Equal(t, "get-test", got.Name)
}

func TestSchedule_PauseResume(t *testing.T) {
	f := setupScheduleTest(t)

	// Create
	rec := f.doSchedule(t, f.admin, http.MethodPost, "",
		CreateScheduleRequest{
			Name: "pause-test", CronExpr: "0 * * * *", EventType: "message",
			AgentName: "worker", Message: "hello",
		})
	require.Equal(t, http.StatusCreated, rec.Code)

	var created store.Schedule
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&created))

	// Pause
	rec = f.doSchedule(t, f.admin, http.MethodPost, created.ID+"/pause", nil)
	assert.Equal(t, http.StatusOK, rec.Code)

	var paused store.Schedule
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&paused))
	assert.Equal(t, store.ScheduleStatusPaused, paused.Status)

	// Pause again should fail
	rec = f.doSchedule(t, f.admin, http.MethodPost, created.ID+"/pause", nil)
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	// Resume
	rec = f.doSchedule(t, f.admin, http.MethodPost, created.ID+"/resume", nil)
	assert.Equal(t, http.StatusOK, rec.Code)

	var resumed store.Schedule
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resumed))
	assert.Equal(t, store.ScheduleStatusActive, resumed.Status)
	assert.NotNil(t, resumed.NextRunAt)
}

func TestSchedule_Delete(t *testing.T) {
	f := setupScheduleTest(t)

	// Create
	rec := f.doSchedule(t, f.admin, http.MethodPost, "",
		CreateScheduleRequest{
			Name: "delete-test", CronExpr: "0 * * * *", EventType: "message",
			AgentName: "worker", Message: "hello",
		})
	require.Equal(t, http.StatusCreated, rec.Code)

	var created store.Schedule
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&created))

	// Delete
	rec = f.doSchedule(t, f.admin, http.MethodDelete, created.ID, nil)
	assert.Equal(t, http.StatusNoContent, rec.Code)

	// Get should fail
	rec = f.doSchedule(t, f.admin, http.MethodGet, created.ID, nil)
	assert.Equal(t, http.StatusNotFound, rec.Code)
}

func TestSchedule_Update(t *testing.T) {
	f := setupScheduleTest(t)

	// Create
	rec := f.doSchedule(t, f.admin, http.MethodPost, "",
		CreateScheduleRequest{
			Name: "update-test", CronExpr: "0 * * * *", EventType: "message",
			AgentName: "worker", Message: "hello",
		})
	require.Equal(t, http.StatusCreated, rec.Code)

	var created store.Schedule
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&created))

	// Update
	rec = f.doSchedule(t, f.admin, http.MethodPatch, created.ID,
		UpdateScheduleRequest{Name: "updated-name", CronExpr: "30 9 * * *"})
	assert.Equal(t, http.StatusOK, rec.Code)

	var updated store.Schedule
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&updated))
	assert.Equal(t, "updated-name", updated.Name)
	assert.Equal(t, "30 9 * * *", updated.CronExpr)
}

func TestSchedule_History(t *testing.T) {
	f := setupScheduleTest(t)
	ctx := context.Background()

	// Create a schedule
	rec := f.doSchedule(t, f.admin, http.MethodPost, "",
		CreateScheduleRequest{
			Name: "history-test", CronExpr: "0 * * * *", EventType: "message",
			AgentName: "worker", Message: "hello",
		})
	require.Equal(t, http.StatusCreated, rec.Code)

	var created store.Schedule
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&created))

	// Create some events linked to this schedule
	for i := 0; i < 3; i++ {
		evt := &store.ScheduledEvent{
			ID:         hubtestutil.TID("hist-evt-" + string(rune('a'+i))),
			ProjectID:  f.projectID,
			EventType:  "message",
			FireAt:     created.CreatedAt,
			Payload:    created.Payload,
			ScheduleID: created.ID,
		}
		require.NoError(t, f.store.CreateScheduledEvent(ctx, evt))
	}

	// Get history
	rec = f.doSchedule(t, f.admin, http.MethodGet, created.ID+"/history", nil)
	assert.Equal(t, http.StatusOK, rec.Code)

	var resp ListScheduledEventsResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
	assert.Equal(t, 3, resp.TotalCount)
}

func TestSchedule_NonMemberUserDenied(t *testing.T) {
	f := setupScheduleTest(t)
	ctx := context.Background()

	nonMemberID := hubtestutil.TID("sched-non-member")
	nonMember := principal.NewAuthenticatedUser(nonMemberID, "schednonmember@test.com", "Non Member", "member", "api")
	require.NoError(t, f.store.CreateUser(ctx, &store.User{
		ID:          nonMemberID,
		Email:       nonMember.Email(),
		DisplayName: nonMember.DisplayName(),
		Role:        "member",
		Status:      "active",
	}))

	// Create a schedule via the admin user to test get/update/delete on
	createRec := f.doSchedule(t, f.admin, http.MethodPost, "",
		CreateScheduleRequest{
			Name: "authz-test-sched", CronExpr: "0 * * * *", EventType: "message",
			AgentName: "worker", Message: "hello",
		})
	require.Equal(t, http.StatusCreated, createRec.Code)
	var created store.Schedule
	require.NoError(t, json.NewDecoder(createRec.Body).Decode(&created))

	t.Run("list denied", func(t *testing.T) {
		rec := f.doSchedule(t, nonMember, http.MethodGet, "", nil)
		assert.Equal(t, http.StatusForbidden, rec.Code)
	})

	t.Run("get denied", func(t *testing.T) {
		rec := f.doSchedule(t, nonMember, http.MethodGet, created.ID, nil)
		assert.Equal(t, http.StatusForbidden, rec.Code)
	})

	t.Run("create denied", func(t *testing.T) {
		req := CreateScheduleRequest{
			Name: "denied", CronExpr: "0 * * * *", EventType: "message",
			AgentName: "worker", Message: "hello",
		}
		rec := f.doSchedule(t, nonMember, http.MethodPost, "", req)
		assert.Equal(t, http.StatusForbidden, rec.Code)
	})

	t.Run("update denied", func(t *testing.T) {
		rec := f.doSchedule(t, nonMember, http.MethodPatch, created.ID,
			UpdateScheduleRequest{Name: "hacked"})
		assert.Equal(t, http.StatusForbidden, rec.Code)
	})

	t.Run("delete denied", func(t *testing.T) {
		rec := f.doSchedule(t, nonMember, http.MethodDelete, created.ID, nil)
		assert.Equal(t, http.StatusForbidden, rec.Code)
	})

	t.Run("pause denied", func(t *testing.T) {
		rec := f.doSchedule(t, nonMember, http.MethodPost, created.ID+"/pause", nil)
		assert.Equal(t, http.StatusForbidden, rec.Code)
	})

	t.Run("resume denied", func(t *testing.T) {
		rec := f.doSchedule(t, nonMember, http.MethodPost, created.ID+"/resume", nil)
		assert.Equal(t, http.StatusForbidden, rec.Code)
	})

	t.Run("history denied", func(t *testing.T) {
		rec := f.doSchedule(t, nonMember, http.MethodGet, created.ID+"/history", nil)
		assert.Equal(t, http.StatusForbidden, rec.Code)
	})
}

func TestSchedule_AdminUserAllowed(t *testing.T) {
	f := setupScheduleTest(t)

	t.Run("list allowed", func(t *testing.T) {
		rec := f.doSchedule(t, f.admin, http.MethodGet, "", nil)
		assert.Equal(t, http.StatusOK, rec.Code)
	})

	t.Run("create allowed", func(t *testing.T) {
		req := CreateScheduleRequest{
			Name: "admin-test", CronExpr: "0 * * * *", EventType: "message",
			AgentName: "worker", Message: "hello",
		}
		rec := f.doSchedule(t, f.admin, http.MethodPost, "", req)
		assert.Equal(t, http.StatusCreated, rec.Code)
	})
}

func TestSchedule_ProjectOwnerAllowed(t *testing.T) {
	f := setupScheduleTest(t)
	ctx := context.Background()

	ownerUserID := hubtestutil.TID("sched-owner-user")
	ownerUser := principal.NewAuthenticatedUser(ownerUserID, "schedowner@test.com", "Owner", "member", "api")
	require.NoError(t, f.store.CreateUser(ctx, &store.User{
		ID:          ownerUserID,
		Email:       ownerUser.Email(),
		DisplayName: ownerUser.DisplayName(),
		Role:        "member",
		Status:      "active",
	}))
	bindProjectOwnerRole(t, f.store, f.projectID, ownerUserID)

	t.Run("list allowed", func(t *testing.T) {
		rec := f.doSchedule(t, ownerUser, http.MethodGet, "", nil)
		assert.Equal(t, http.StatusOK, rec.Code)
	})

	t.Run("create allowed", func(t *testing.T) {
		req := CreateScheduleRequest{
			Name: "owner-test", CronExpr: "0 * * * *", EventType: "message",
			AgentName: "worker", Message: "hello",
		}
		rec := f.doSchedule(t, ownerUser, http.MethodPost, "", req)
		assert.Equal(t, http.StatusCreated, rec.Code)
	})
}

func TestSchedule_ProjectIsolation(t *testing.T) {
	f := setupScheduleTest(t)
	ctx := context.Background()

	otherProject := &store.Project{
		ID:   hubtestutil.TID("project-other-sched"),
		Name: "Other Project",
		Slug: "other-project-sched",
	}
	require.NoError(t, f.store.CreateProject(ctx, otherProject))

	rec := f.doSchedule(t, f.admin, http.MethodPost, "",
		CreateScheduleRequest{
			Name: "isolated", CronExpr: "0 * * * *", EventType: "message",
			AgentName: "worker", Message: "hello",
		})
	require.Equal(t, http.StatusCreated, rec.Code)

	var created store.Schedule
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&created))

	// Try to access from another project
	rec = doSchedulerRequest(t, f.deps, f.svc, f.admin, http.MethodGet, "/api/v1/projects/"+otherProject.ID+"/schedules/"+created.ID, nil)
	assert.Equal(t, http.StatusNotFound, rec.Code)
}

func TestSchedule_ListFilterByCreatedByAndTargetAgent(t *testing.T) {
	f := setupScheduleTest(t)
	ctx := context.Background()

	agentA := f.authorAgent
	agentB := &store.Agent{
		ID:        hubtestutil.TID("sched-filter-agent-b"),
		Slug:      "beta-agent",
		Name:      "Beta Agent",
		ProjectID: f.projectID,
		Phase:     "running",
	}
	require.NoError(t, f.store.CreateAgent(ctx, agentB))

	// Seed schedules covering all relations:
	// 1. Created by agentA, targeting agentB by slug
	schedCreatedByA := &store.Schedule{
		ID:        hubtestutil.TID("sched-created-by-a"),
		ProjectID: f.projectID,
		Name:      "created-by-a",
		CronExpr:  "0 * * * *",
		EventType: "message",
		Payload:   `{"agentName":"beta-agent","message":"hi beta"}`,
		Status:    store.ScheduleStatusActive,
		CreatedBy: agentA.ID,
		InitiatorAttribution: store.InitiatorAttribution{
			InitiatorPrincipalKind:  store.DelegationPrincipalAgent,
			InitiatorPrincipalID:    agentA.ID,
			InitiatorCredentialKind: store.InitiatorCredentialKindAgent,
			AttributionVersion:      1,
			AuthorizationRevision:   1,
		},
	}
	// 2. Created by user, targeting agentA by slug with wake=true
	schedTargetABySlug := &store.Schedule{
		ID:        hubtestutil.TID("sched-target-a-slug"),
		ProjectID: f.projectID,
		Name:      "target-a-wake-slug",
		CronExpr:  "*/15 * * * *",
		EventType: "message",
		Payload:   `{"agentName":"` + agentA.Slug + `","message":"wake up","wake":true}`,
		Status:    store.ScheduleStatusActive,
		CreatedBy: hubtestutil.TID("user-creator"),
	}
	// 3. Created by agentB, targeting agentA by agentId (message)
	schedTargetAByID := &store.Schedule{
		ID:        hubtestutil.TID("sched-target-a-id"),
		ProjectID: f.projectID,
		Name:      "target-a-msg-id",
		CronExpr:  "0 8 * * *",
		EventType: "message",
		Payload:   `{"agentId":"` + agentA.ID + `","message":"by id"}`,
		Status:    store.ScheduleStatusActive,
		CreatedBy: agentB.ID,
		InitiatorAttribution: store.InitiatorAttribution{
			InitiatorPrincipalKind:  store.DelegationPrincipalAgent,
			InitiatorPrincipalID:    agentB.ID,
			InitiatorCredentialKind: store.InitiatorCredentialKindAgent,
			AttributionVersion:      1,
			AuthorizationRevision:   1,
		},
	}
	// 4. Created by user, targeting agentA via exec payload
	schedTargetAExec := &store.Schedule{
		ID:        hubtestutil.TID("sched-target-a-exec"),
		ProjectID: f.projectID,
		Name:      "target-a-exec",
		CronExpr:  "0 12 * * *",
		EventType: firepayload.ScheduledEventTypeExec,
		Payload:   `{"agentId":"` + agentA.ID + `","agentName":"` + agentA.Slug + `","command":["echo","ok"]}`,
		Status:    store.ScheduleStatusActive,
		CreatedBy: hubtestutil.TID("user-creator"),
	}
	// 5. Self-targeted schedule: created by agentA AND targeting agentA
	schedSelfA := &store.Schedule{
		ID:        hubtestutil.TID("sched-self-a"),
		ProjectID: f.projectID,
		Name:      "self-a",
		CronExpr:  "0 6 * * *",
		EventType: "message",
		Payload:   `{"agentName":"` + agentA.Slug + `","message":"self check"}`,
		Status:    store.ScheduleStatusActive,
		CreatedBy: agentA.ID,
		InitiatorAttribution: store.InitiatorAttribution{
			InitiatorPrincipalKind:  store.DelegationPrincipalAgent,
			InitiatorPrincipalID:    agentA.ID,
			InitiatorCredentialKind: store.InitiatorCredentialKindAgent,
			AttributionVersion:      1,
			AuthorizationRevision:   1,
		},
	}
	// 6. Unrelated dispatch_agent schedule
	schedDispatch := &store.Schedule{
		ID:        hubtestutil.TID("sched-dispatch-unrelated"),
		ProjectID: f.projectID,
		Name:      "dispatch-other",
		CronExpr:  "0 0 * * *",
		EventType: "dispatch_agent",
		Payload:   `{"agentName":"` + agentA.Slug + `","template":"default"}`,
		Status:    store.ScheduleStatusActive,
		CreatedBy: hubtestutil.TID("user-creator"),
	}
	for _, sc := range []*store.Schedule{
		schedCreatedByA, schedTargetABySlug, schedTargetAByID,
		schedTargetAExec, schedSelfA, schedDispatch,
	} {
		require.NoError(t, f.store.CreateSchedule(ctx, sc))
	}

	namesOf := func(resp ListSchedulesResponse) []string {
		out := make([]string, len(resp.Schedules))
		for i, sc := range resp.Schedules {
			out[i] = sc.Name
		}
		return out
	}

	t.Run("createdBy filter returns schedules created by agentA", func(t *testing.T) {
		rec := doSchedulerRequest(t, f.deps, f.svc, f.admin, http.MethodGet,
			"/api/v1/projects/"+f.projectID+"/schedules?createdBy="+agentA.ID, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		var resp ListSchedulesResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
		assert.ElementsMatch(t, []string{"created-by-a", "self-a"}, namesOf(resp))
		assert.Equal(t, 2, resp.TotalCount)
	})

	t.Run("targetAgentId filter returns message, wake, and exec schedules targeting agentA", func(t *testing.T) {
		rec := doSchedulerRequest(t, f.deps, f.svc, f.admin, http.MethodGet,
			"/api/v1/projects/"+f.projectID+"/schedules?targetAgentId="+agentA.ID, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		var resp ListSchedulesResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
		assert.ElementsMatch(t, []string{
			"target-a-wake-slug",
			"target-a-msg-id",
			"target-a-exec",
			"self-a",
		}, namesOf(resp))
		assert.Equal(t, 4, resp.TotalCount)
	})

	t.Run("targetAgentId with limit returns all matching rows unpaginated", func(t *testing.T) {
		rec := doSchedulerRequest(t, f.deps, f.svc, f.admin, http.MethodGet,
			"/api/v1/projects/"+f.projectID+"/schedules?limit=1&targetAgentId="+agentA.ID, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		var resp ListSchedulesResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
		assert.ElementsMatch(t, []string{
			"target-a-wake-slug",
			"target-a-msg-id",
			"target-a-exec",
			"self-a",
		}, namesOf(resp))
		assert.Empty(t, resp.NextCursor)
		assert.Equal(t, 4, resp.TotalCount)
	})

	t.Run("targetAgentId with cursor returns 400", func(t *testing.T) {
		rec := doSchedulerRequest(t, f.deps, f.svc, f.admin, http.MethodGet,
			"/api/v1/projects/"+f.projectID+"/schedules?cursor=opaque&targetAgentId="+agentA.ID, nil)
		assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "cursor cannot be combined with targetAgentId")
	})

	t.Run("unknown targetAgentId returns empty list", func(t *testing.T) {
		rec := doSchedulerRequest(t, f.deps, f.svc, f.admin, http.MethodGet,
			"/api/v1/projects/"+f.projectID+"/schedules?targetAgentId="+hubtestutil.TID("no-such-agent"), nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		var resp ListSchedulesResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
		assert.Empty(t, resp.Schedules)
		assert.Equal(t, 0, resp.TotalCount)
	})

	t.Run("non-member user is denied for both filters", func(t *testing.T) {
		nonMember := principal.NewAuthenticatedUser(hubtestutil.TID("sched-filter-nonmember"), "outsider@test.com", "Outsider", "member", "api")

		recCreated := doSchedulerRequest(t, f.deps, f.svc, nonMember, http.MethodGet,
			"/api/v1/projects/"+f.projectID+"/schedules?createdBy="+agentA.ID, nil)
		assert.Equal(t, http.StatusForbidden, recCreated.Code)

		recTarget := doSchedulerRequest(t, f.deps, f.svc, nonMember, http.MethodGet,
			"/api/v1/projects/"+f.projectID+"/schedules?targetAgentId="+agentA.ID, nil)
		assert.Equal(t, http.StatusForbidden, recTarget.Code)
	})

	t.Run("agent caller cannot see another principal's schedules via createdBy or targetAgentId", func(t *testing.T) {
		callerA := f.authorAgentIdentity(principal.ScopeProjectRead)

		// Asking for createdBy=agentB returns empty because callerA holds none of agentB's schedules.
		recCreated := doSchedulerRequest(t, f.deps, f.svc, callerA, http.MethodGet,
			"/api/v1/projects/"+f.projectID+"/schedules?createdBy="+agentB.ID, nil)
		require.Equal(t, http.StatusOK, recCreated.Code, recCreated.Body.String())
		var respCreated ListSchedulesResponse
		require.NoError(t, json.NewDecoder(recCreated.Body).Decode(&respCreated))
		assert.Empty(t, respCreated.Schedules)
		assert.Equal(t, ScheduleListScopeCaller, respCreated.Scope)

		// Asking for targetAgentId=agentA as callerA only returns self-a (held by callerA),
		// never user-created or agentB-created schedules targeting agentA.
		recTarget := doSchedulerRequest(t, f.deps, f.svc, callerA, http.MethodGet,
			"/api/v1/projects/"+f.projectID+"/schedules?targetAgentId="+agentA.ID, nil)
		require.Equal(t, http.StatusOK, recTarget.Code, recTarget.Body.String())
		var respTarget ListSchedulesResponse
		require.NoError(t, json.NewDecoder(recTarget.Body).Decode(&respTarget))
		assert.Equal(t, []string{"self-a"}, namesOf(respTarget))
		assert.Equal(t, ScheduleListScopeCaller, respTarget.Scope)
	})
}
