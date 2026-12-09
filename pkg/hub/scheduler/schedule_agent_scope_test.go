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
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtestutil"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Agent callers manage only the schedules and scheduled events whose
// current initiator principal is the calling agent. User callers and
// create are covered for comparison.

// agentScopeNotVisibleMessage is the content-free 403 message returned when an
// agent caller addresses a schedule or scheduled event in its project that is
// held by another principal.
const agentScopeNotVisibleMessage = "Schedule or scheduled event is not visible to this agent (agent callers can only access schedules and events they hold)"

const agentScopeNotVisibleBody = `{"error":{"code":"forbidden","message":"` + agentScopeNotVisibleMessage + `"}}`

const agentScopeCallerID = "agent-scope-caller-id"

// agentScopeHolder names whose authority a fixture row is held under.
type agentScopeHolder string

const (
	holderCallerAgent agentScopeHolder = "caller agent"
	holderOtherAgent  agentScopeHolder = "other agent"
	holderUser        agentScopeHolder = "user"
	holderLegacy      agentScopeHolder = "legacy unknown"
)

var agentScopeHolders = []agentScopeHolder{holderCallerAgent, holderOtherAgent, holderUser, holderLegacy}

// attribution is the current initiator attribution of a row held by h.
// The legacy row carries a CreatedBy naming the caller agent elsewhere, so
// a decision that read CreatedBy would admit it.
func (h agentScopeHolder) attribution() store.InitiatorAttribution {
	switch h {
	case holderCallerAgent:
		return store.InitiatorAttribution{
			InitiatorPrincipalKind:  store.DelegationPrincipalAgent,
			InitiatorPrincipalID:    agentScopeCallerID,
			InitiatorCredentialKind: store.InitiatorCredentialKindAgent,
			AttributionVersion:      1,
			AuthorizationRevision:   1,
		}
	case holderOtherAgent:
		return store.InitiatorAttribution{
			InitiatorPrincipalKind:  store.DelegationPrincipalAgent,
			InitiatorPrincipalID:    hubtestutil.TID("agent-scope-other-agent"),
			InitiatorCredentialKind: store.InitiatorCredentialKindAgent,
			AttributionVersion:      1,
			AuthorizationRevision:   1,
		}
	case holderUser:
		return store.InitiatorAttribution{
			InitiatorPrincipalKind:  store.DelegationPrincipalUser,
			InitiatorPrincipalID:    hubtestutil.TID("agent-scope-user"),
			InitiatorCredentialKind: store.InitiatorCredentialKindSession,
			AttributionVersion:      1,
			AuthorizationRevision:   1,
		}
	default:
		return store.InitiatorAttribution{}
	}
}

// agentScopeCallerWithScopes builds the agent identity the tests act as.
// It holds the rows attributed to holderCallerAgent.
func agentScopeCallerWithScopes(projectID string, scopes ...principal.AgentTokenScope) principal.AgentIdentity {
	return &fakeAgentIdentity{
		id:        agentScopeCallerID,
		projectID: projectID,
		scopes:    scopes,
	}
}

func agentScopeCaller(projectID string) principal.AgentIdentity {
	return agentScopeCallerWithScopes(projectID, principal.ScopeProjectRead, principal.ScopeAgentCreate)
}

// storeAgentScopeSchedule stores a dispatch_agent schedule held by h with
// the given status, and returns it. CreatedBy always names the caller
// agent, so only the current attribution separates the rows.
func storeAgentScopeSchedule(t *testing.T, s store.Store, projectID, name string, h agentScopeHolder, status string) *store.Schedule {
	t.Helper()
	return storeAgentScopeScheduleAt(t, s, projectID, name, h, status, time.Time{})
}

// storeAgentScopeScheduleAt is storeAgentScopeSchedule with the row's
// creation time (zero: the store's).
func storeAgentScopeScheduleAt(t *testing.T, s store.Store, projectID, name string, h agentScopeHolder, status string, createdAt time.Time) *store.Schedule {
	t.Helper()
	next := time.Now().UTC().Add(time.Hour)
	sc := &store.Schedule{
		ID:                   api.NewUUID(),
		ProjectID:            projectID,
		Name:                 name,
		CronExpr:             "0 * * * *",
		EventType:            "dispatch_agent",
		Payload:              `{"agentName":"agent-scope-worker"}`,
		Status:               status,
		NextRunAt:            &next,
		CreatedAt:            createdAt,
		CreatedBy:            agentScopeCallerID,
		InitiatorAttribution: h.attribution(),
	}
	require.NoError(t, s.CreateSchedule(context.Background(), sc))
	return sc
}

// storeAgentScopeEvent stores a pending scheduled event held by h.
func storeAgentScopeEvent(t *testing.T, s store.Store, projectID string, h agentScopeHolder) *store.ScheduledEvent {
	t.Helper()
	return storeAgentScopeEventAt(t, s, projectID, h, time.Time{})
}

// storeAgentScopeEventAt is storeAgentScopeEvent with the row's creation
// time (zero: the store's).
func storeAgentScopeEventAt(t *testing.T, s store.Store, projectID string, h agentScopeHolder, createdAt time.Time) *store.ScheduledEvent {
	t.Helper()
	evt := &store.ScheduledEvent{
		ID:                   api.NewUUID(),
		ProjectID:            projectID,
		EventType:            "message",
		FireAt:               time.Now().UTC().Add(time.Hour),
		Payload:              `{"agentName":"agent-scope-worker","message":"hi"}`,
		Status:               store.ScheduledEventPending,
		CreatedAt:            createdAt,
		CreatedBy:            agentScopeCallerID,
		InitiatorAttribution: h.attribution(),
	}
	require.NoError(t, s.CreateScheduledEvent(context.Background(), evt))
	return evt
}

// agentScopeScheduleAction is one per-ID schedule action.
type agentScopeScheduleAction struct {
	name    string
	suffix  string
	method  string
	status  string // row status the action needs to succeed
	allowed int    // status code when the caller holds the row
}

var agentScopeScheduleActions = []agentScopeScheduleAction{
	{"read", "", http.MethodGet, store.ScheduleStatusActive, http.StatusOK},
	{"history", "/history", http.MethodGet, store.ScheduleStatusActive, http.StatusOK},
	{"pause", "/pause", http.MethodPost, store.ScheduleStatusActive, http.StatusOK},
	{"resume", "/resume", http.MethodPost, store.ScheduleStatusPaused, http.StatusOK},
	{"run", "/run", http.MethodPost, store.ScheduleStatusActive, http.StatusOK},
	{"delete", "", http.MethodDelete, store.ScheduleStatusActive, http.StatusNoContent},
}

// Every per-ID schedule action is allowed for an agent on a row it holds,
// and denied with 403 on a row held by another agent, a user, or no one
// recorded (legacy unknown). A denied action changes nothing.
func TestAgentScheduleScope_PerIDActions(t *testing.T) {
	f := setupScheduleTest(t)
	f.deps.runScheduleNowFn = func(_ context.Context, _ store.Schedule, evt store.ScheduledEvent, _ bool) RunNowOutcome {
		return RunNowOutcome{Status: RunNowStatusCompleted, Event: evt}
	}
	caller := agentScopeCaller(f.projectID)

	for _, action := range agentScopeScheduleActions {
		for _, h := range agentScopeHolders {
			t.Run(action.name+"/"+string(h), func(t *testing.T) {
				sc := storeAgentScopeSchedule(t, f.store, f.projectID, "scope-"+action.name+"-"+string(h), h, action.status)
				before, err := f.store.GetSchedule(context.Background(), sc.ID)
				require.NoError(t, err)

				rec := f.doSchedule(t, caller, action.method, sc.ID+action.suffix, nil)
				if h == holderCallerAgent {
					require.Equal(t, action.allowed, rec.Code, rec.Body.String())
					return
				}
				require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
				assert.JSONEq(t, agentScopeNotVisibleBody, rec.Body.String())
				assert.NotContains(t, rec.Body.String(), sc.Name)
				assert.NotContains(t, rec.Body.String(), "agent-scope-worker")
				after, err := f.store.GetSchedule(context.Background(), sc.ID)
				require.NoError(t, err, "a denied action leaves the row in place")
				assert.Equal(t, before.Status, after.Status)
				assert.Equal(t, before.InitiatorAttribution, after.InitiatorAttribution)
			})
		}
	}
}

// Every per-ID scheduled-event action (read, cancel) is allowed for an
// agent on an event it holds and denied with 403 otherwise.
func TestAgentScheduledEventScope_PerIDActions(t *testing.T) {
	f := setupScheduledEventTest(t)
	caller := agentScopeCaller(f.projectID)

	actions := []struct {
		name    string
		method  string
		allowed int
	}{
		{"read", http.MethodGet, http.StatusOK},
		{"cancel", http.MethodDelete, http.StatusNoContent},
	}
	for _, action := range actions {
		for _, h := range agentScopeHolders {
			t.Run(action.name+"/"+string(h), func(t *testing.T) {
				evt := storeAgentScopeEvent(t, f.store, f.projectID, h)
				rec := doSchedulerRequest(t, f.deps, f.svc, caller, action.method, "/api/v1/projects/"+f.projectID+"/scheduled-events/"+evt.ID, nil)
				if h == holderCallerAgent {
					require.Equal(t, action.allowed, rec.Code, rec.Body.String())
					return
				}
				require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
				assert.JSONEq(t, agentScopeNotVisibleBody, rec.Body.String())
				assert.NotContains(t, rec.Body.String(), "agent-scope-worker")
				after, err := f.store.GetScheduledEvent(context.Background(), evt.ID)
				require.NoError(t, err)
				assert.Equal(t, store.ScheduledEventPending, after.Status, "a denied cancel leaves the event pending")
			})
		}
	}
}

// An agent's schedule list holds only the rows it holds, counted, and marks
// scope="caller"; a user's list is every row with its count and omits scope.
func TestAgentScheduleScope_List(t *testing.T) {
	f := setupScheduleTest(t)
	ids := map[agentScopeHolder]string{}
	for _, h := range agentScopeHolders {
		ids[h] = storeAgentScopeSchedule(t, f.store, f.projectID, "scope-list-"+string(h), h, store.ScheduleStatusActive).ID
	}

	rec := f.doSchedule(t, agentScopeCaller(f.projectID), http.MethodGet, "", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var resp ListSchedulesResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, ScheduleListScopeCaller, resp.Scope)
	require.Len(t, resp.Schedules, 1)
	assert.Equal(t, ids[holderCallerAgent], resp.Schedules[0].ID)
	assert.Equal(t, 1, resp.TotalCount)

	// Per-schedule history is scoped to one schedule (not caller-filtered), so scope is omitted.
	histRec := f.doSchedule(t, agentScopeCaller(f.projectID), http.MethodGet, ids[holderCallerAgent]+"/history", nil)
	require.Equal(t, http.StatusOK, histRec.Code, histRec.Body.String())
	var histResp ListScheduledEventsResponse
	require.NoError(t, json.Unmarshal(histRec.Body.Bytes(), &histResp))
	assert.Empty(t, histResp.Scope)
	assert.NotContains(t, histRec.Body.String(), `"scope"`)

	rec = f.doSchedule(t, f.admin, http.MethodGet, "", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.NotContains(t, rec.Body.String(), `"scope"`)
	resp = ListSchedulesResponse{}
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
	assert.Empty(t, resp.Scope)
	assert.Len(t, resp.Schedules, len(agentScopeHolders))
	assert.Equal(t, len(agentScopeHolders), resp.TotalCount)
}

// An agent's scheduled-event list holds only the events it holds and marks
// scope="caller"; a user's list is every event and omits scope.
func TestAgentScheduledEventScope_List(t *testing.T) {
	f := setupScheduledEventTest(t)
	ids := map[agentScopeHolder]string{}
	for _, h := range agentScopeHolders {
		ids[h] = storeAgentScopeEvent(t, f.store, f.projectID, h).ID
	}

	rec := doSchedulerRequest(t, f.deps, f.svc, agentScopeCaller(f.projectID), http.MethodGet, "/api/v1/projects/"+f.projectID+"/scheduled-events", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var resp ListScheduledEventsResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
	assert.Equal(t, ScheduleListScopeCaller, resp.Scope)
	require.Len(t, resp.Events, 1)
	assert.Equal(t, ids[holderCallerAgent], resp.Events[0].ID)
	assert.Equal(t, 1, resp.TotalCount)

	rec = doSchedulerRequest(t, f.deps, f.svc, f.admin, http.MethodGet, "/api/v1/projects/"+f.projectID+"/scheduled-events", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.NotContains(t, rec.Body.String(), `"scope"`)
	resp = ListScheduledEventsResponse{}
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
	assert.Empty(t, resp.Scope)
	assert.Len(t, resp.Events, len(agentScopeHolders))
}

// A user caller reads, pauses and deletes rows whatever their holder.
func TestAgentScheduleScope_UserCallerAnyHolder(t *testing.T) {
	f := setupScheduleTest(t)
	for _, h := range agentScopeHolders {
		t.Run(string(h), func(t *testing.T) {
			sc := storeAgentScopeSchedule(t, f.store, f.projectID, "scope-user-"+string(h), h, store.ScheduleStatusActive)
			rec := f.doSchedule(t, f.admin, http.MethodGet, sc.ID, nil)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			rec = f.doSchedule(t, f.admin, http.MethodGet, sc.ID+"/history", nil)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			rec = f.doSchedule(t, f.admin, http.MethodPost, sc.ID+"/pause", nil)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			rec = f.doSchedule(t, f.admin, http.MethodPatch, sc.ID, UpdateScheduleRequest{Name: "scope-user-renamed"})
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			rec = f.doSchedule(t, f.admin, http.MethodDelete, sc.ID, nil)
			require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())

			evt := storeAgentScopeEvent(t, f.store, f.projectID, h)
			rec = f.doEvent(t, f.admin, http.MethodGet, evt.ID, nil)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			rec = f.doEvent(t, f.admin, http.MethodDelete, evt.ID, nil)
			require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
		})
	}
}

// PATCH of a schedule definition is denied to agent callers, including on
// a row the agent holds, and the row is unchanged.
func TestAgentScheduleScope_PatchDeniedOnHeldRow(t *testing.T) {
	f := setupScheduleTest(t)
	sc := storeAgentScopeSchedule(t, f.store, f.projectID, "scope-patch", holderCallerAgent, store.ScheduleStatusActive)

	rec := f.doSchedule(t, agentScopeCaller(f.projectID), http.MethodPatch, sc.ID,
		UpdateScheduleRequest{Name: "scope-patch-renamed"})
	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	assert.JSONEq(t, testAgentScopeForbiddenBody, rec.Body.String())
	after, err := f.store.GetSchedule(context.Background(), sc.ID)
	require.NoError(t, err)
	assert.Equal(t, "scope-patch", after.Name)
	assert.Equal(t, sc.InitiatorAttribution, after.InitiatorAttribution)
}

// Create is unchanged for agent callers: an agent creates a schedule and a
// scheduled event, holds both, and sees them in its lists.
func TestAgentScheduleScope_CreateThenHeld(t *testing.T) {
	f := setupScheduleTest(t)
	caller := agentScopeCaller(f.projectID)
	storeAgentScopeSchedule(t, f.store, f.projectID, "scope-create-user-row", holderUser, store.ScheduleStatusActive)

	id := createOwnerSchedule(t, f, caller, "scope-create", "dispatch_agent")
	rec := f.doSchedule(t, caller, http.MethodGet, id, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	rec = f.doSchedule(t, caller, http.MethodGet, "", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var list ListSchedulesResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&list))
	require.Len(t, list.Schedules, 1)
	assert.Equal(t, id, list.Schedules[0].ID)

	rec = f.doEvent(t, caller, http.MethodPost, "",
		CreateScheduledEventRequest{EventType: "dispatch_agent", FireIn: "1h", AgentName: "scope-one-shot"})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var evt store.ScheduledEvent
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&evt))
	rec = f.doEvent(t, caller, http.MethodGet, evt.ID, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
}

// Resuming a held dispatch_agent schedule still runs the agent-create
// reauthorization: without agent:create the holder is refused by that
// gate and the revision is unchanged; with it the resume succeeds.
func TestAgentScheduleScope_ResumeKeepsAgentCreateGate(t *testing.T) {
	f := setupScheduleTest(t)
	sc := storeAgentScopeSchedule(t, f.store, f.projectID, "scope-resume-da", holderCallerAgent, store.ScheduleStatusPaused)
	before := loadScheduleRevision(t, f.store, sc.ID)

	rec := f.doSchedule(t, agentScopeCallerWithScopes(f.projectID, principal.ScopeProjectRead), http.MethodPost, sc.ID+"/resume", nil)
	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), string(principal.ScopeAgentCreate), "the denial is the resume's agent-create reauthorization")
	assert.Equal(t, before, loadScheduleRevision(t, f.store, sc.ID))

	rec = f.doSchedule(t, agentScopeCaller(f.projectID), http.MethodPost, sc.ID+"/resume", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	after := loadScheduleRevision(t, f.store, sc.ID)
	assert.Equal(t, agentScopeCallerID, after.Attribution.InitiatorPrincipalID)
	assert.Equal(t, before.Attribution.AuthorizationRevision+1, after.Attribution.AuthorizationRevision)
}

// Resuming a held message schedule still runs the scheduled-message
// reauthorization: an unreadable target in another project is refused with
// masked 404 (ptone/scion#8588), and the revision is unchanged.
func TestAgentScheduleScope_ResumeKeepsMessageGate(t *testing.T) {
	f := setupScheduleTest(t)
	ctx := context.Background()
	other := &store.Project{ID: hubtestutil.TID("agent-scope-other-project"), Name: "Agent Scope Other", Slug: "agent-scope-other"}
	require.NoError(t, f.store.CreateProject(ctx, other))
	target := &store.Agent{ID: hubtestutil.TID("agent-scope-xp-target"), Slug: "agent-scope-xp-target", Name: "agent-scope-xp-target", ProjectID: other.ID, Phase: "running"}
	require.NoError(t, f.store.CreateAgent(ctx, target))

	sc := storeAgentScopeSchedule(t, f.store, f.projectID, "scope-resume-msg", holderCallerAgent, store.ScheduleStatusPaused)
	sc.EventType = "message"
	sc.Payload = `{"agentId":"` + target.ID + `","message":"hi"}`
	require.NoError(t, f.store.UpdateSchedule(ctx, sc, store.ScheduleFieldMask{EventType: true, Payload: true}, 1, true, nil))
	before := loadScheduleRevision(t, f.store, sc.ID)

	rec := f.doSchedule(t, agentScopeCaller(f.projectID), http.MethodPost, sc.ID+"/resume", nil)
	require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "Agent not found",
		"the denial is the resume's masked scheduled-message reauthorization")
	assert.Equal(t, before, loadScheduleRevision(t, f.store, sc.ID))
}

// Resuming moves authority to the resumer: a schedule a user resumed is
// held by that user, so the agent that held it before the resume is
// denied it. A user pause does not move authority, so the agent still
// holds a schedule a user paused.
func TestAgentScheduleScope_ResumeHandOver(t *testing.T) {
	f := setupScheduleTest(t)
	caller := agentScopeCaller(f.projectID)
	sc := storeAgentScopeSchedule(t, f.store, f.projectID, "scope-handover", holderCallerAgent, store.ScheduleStatusActive)

	rec := f.doSchedule(t, f.admin, http.MethodPost, sc.ID+"/pause", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	rec = f.doSchedule(t, caller, http.MethodGet, sc.ID, nil)
	require.Equal(t, http.StatusOK, rec.Code, "a user pause keeps the agent as holder: %s", rec.Body.String())

	rec = f.doSchedule(t, f.admin, http.MethodPost, sc.ID+"/resume", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	rec = f.doSchedule(t, caller, http.MethodGet, sc.ID, nil)
	require.Equal(t, http.StatusForbidden, rec.Code, "the user resume makes the user the holder: %s", rec.Body.String())
	rec = f.doSchedule(t, caller, http.MethodGet, "", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var list ListSchedulesResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&list))
	assert.Empty(t, list.Schedules)
}

// PATCH of a schedule another agent holds is denied to an agent caller,
// and the row is unchanged.
func TestAgentScheduleScope_PatchDeniedOnOtherAgentRow(t *testing.T) {
	f := setupScheduleTest(t)
	sc := storeAgentScopeSchedule(t, f.store, f.projectID, "scope-patch-other", holderOtherAgent, store.ScheduleStatusActive)

	rec := f.doSchedule(t, agentScopeCaller(f.projectID), http.MethodPatch, sc.ID,
		UpdateScheduleRequest{Name: "scope-patch-other-renamed"})
	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	assert.JSONEq(t, testAgentScopeForbiddenBody, rec.Body.String())
	after, err := f.store.GetSchedule(context.Background(), sc.ID)
	require.NoError(t, err)
	assert.Equal(t, "scope-patch-other", after.Name)
	assert.Equal(t, sc.InitiatorAttribution, after.InitiatorAttribution)
}

// An agent's list is narrowed before paging: with a page size of one and
// newer rows held by others ahead of it, the agent's first page is the row
// it holds, for schedules and for scheduled events.
func TestAgentScheduleScope_ListPagesHeldRowsFirst(t *testing.T) {
	f := setupScheduleTest(t)
	base := time.Now().UTC().Add(-time.Hour)
	held := storeAgentScopeScheduleAt(t, f.store, f.projectID, "scope-page-held", holderCallerAgent, store.ScheduleStatusActive, base)
	heldEvt := storeAgentScopeEventAt(t, f.store, f.projectID, holderCallerAgent, base)
	for i, h := range []agentScopeHolder{holderOtherAgent, holderUser, holderLegacy, holderOtherAgent, holderUser} {
		at := base.Add(time.Duration(i+1) * time.Minute)
		storeAgentScopeScheduleAt(t, f.store, f.projectID, "scope-page-"+string(h)+"-"+string(rune('a'+i)), h, store.ScheduleStatusActive, at)
		storeAgentScopeEventAt(t, f.store, f.projectID, h, at)
	}
	caller := agentScopeCaller(f.projectID)

	rec := doSchedulerRequest(t, f.deps, f.svc, caller, http.MethodGet, "/api/v1/projects/"+f.projectID+"/schedules?limit=1", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var list ListSchedulesResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&list))
	require.Len(t, list.Schedules, 1)
	assert.Equal(t, held.ID, list.Schedules[0].ID)
	assert.Equal(t, 1, list.TotalCount)
	assert.Empty(t, list.NextCursor)

	rec = doSchedulerRequest(t, f.deps, f.svc, caller, http.MethodGet, "/api/v1/projects/"+f.projectID+"/scheduled-events?limit=1", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var events ListScheduledEventsResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&events))
	require.Len(t, events.Events, 1)
	assert.Equal(t, heldEvt.ID, events.Events[0].ID)
	assert.Equal(t, 1, events.TotalCount)
}

// Creating a recurring schedule whose name is already taken in the project
// returns a 409 carrying an actionable caller-scope hint for agent callers
// without leaking any field of the conflicting row (ID, holder, cron, status,
// target, or payload). User create and rename conflicts name the schedule
// without claiming agent scoping.
func TestAgentScheduleScope_CreateAndRenameNameConflictHintNoLeak(t *testing.T) {
	f := setupScheduleTest(t)
	caller := agentScopeCaller(f.projectID)

	for _, h := range agentScopeHolders {
		t.Run("agent-create/"+string(h), func(t *testing.T) {
			name := "conflict-" + string(h)
			next := time.Now().UTC().Add(time.Hour)
			existing := &store.Schedule{
				ID:                   api.NewUUID(),
				ProjectID:            f.projectID,
				Name:                 name,
				CronExpr:             "13 4 * * *",
				EventType:            "dispatch_agent",
				Payload:              `{"agentName":"secret-target-sentinel","template":"secret-tmpl","task":"secret-task-sentinel"}`,
				Status:               store.ScheduleStatusPaused,
				StatusReason:         store.ScheduleStatusReasonCreatorDeleted,
				NextRunAt:            &next,
				CreatedBy:            "secret-creator-sentinel",
				InitiatorAttribution: h.attribution(),
			}
			require.NoError(t, f.store.CreateSchedule(context.Background(), existing))

			rec := f.doSchedule(t, caller, http.MethodPost, "", CreateScheduleRequest{
				Name:      name,
				CronExpr:  "0 * * * *",
				EventType: "dispatch_agent",
				AgentName: "caller-worker",
			})
			require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
			var errResp apierr.ErrorResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp))
			assert.Equal(t, apierr.ErrCodeConflict, errResp.Error.Code)
			assert.Contains(t, errResp.Error.Message, name)
			assert.Contains(t, errResp.Error.Message, "scion schedule list")
			assert.Contains(t, errResp.Error.Message, "not visible to this agent")

			// Content-free boundary: nothing from the existing row may appear.
			body := rec.Body.String()
			for _, forbidden := range []string{
				existing.ID,
				existing.CronExpr,
				"secret-target-sentinel",
				"secret-tmpl",
				"secret-task-sentinel",
				"secret-creator-sentinel",
				store.ScheduleStatusReasonCreatorDeleted,
				hubtestutil.TID("agent-scope-other-agent"),
				hubtestutil.TID("agent-scope-user"),
			} {
				assert.NotContains(t, body, forbidden)
			}
		})
	}

	t.Run("user-create-and-rename", func(t *testing.T) {
		first := storeAgentScopeSchedule(t, f.store, f.projectID, "user-taken-name", holderOtherAgent, store.ScheduleStatusActive)
		second := storeAgentScopeSchedule(t, f.store, f.projectID, "user-second-name", holderUser, store.ScheduleStatusActive)

		rec := f.doSchedule(t, f.admin, http.MethodPost, "", CreateScheduleRequest{
			Name:      first.Name,
			CronExpr:  "0 * * * *",
			EventType: "dispatch_agent",
			AgentName: "w",
		})
		require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
		var createErr apierr.ErrorResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &createErr))
		assert.Equal(t, apierr.ErrCodeConflict, createErr.Error.Code)
		assert.Contains(t, createErr.Error.Message, `"user-taken-name" already exists in this project`)
		assert.NotContains(t, createErr.Error.Message, "not visible to this agent")

		patchRec := f.doSchedule(t, f.admin, http.MethodPatch, second.ID,
			UpdateScheduleRequest{Name: first.Name})
		require.Equal(t, http.StatusConflict, patchRec.Code, patchRec.Body.String())
		var patchErr apierr.ErrorResponse
		require.NoError(t, json.Unmarshal(patchRec.Body.Bytes(), &patchErr))
		assert.Equal(t, apierr.ErrCodeConflict, patchErr.Error.Code)
		assert.Contains(t, patchErr.Error.Message, `"user-taken-name" already exists in this project`)
		assert.NotContains(t, patchErr.Error.Message, "not visible to this agent")
	})
}

// Per-ID 404 responses on schedules and scheduled events carry a content-free
// hint for agent callers (covering schedule names passed in place of UUIDs and
// caller-scoped visibility), and return the exact same 404 body for a missing
// ID and for a row belonging to another project (no cross-project oracle).
func TestAgentScheduleScope_NotFoundHintAndCrossProjectParity(t *testing.T) {
	f := setupScheduleTest(t)
	ctx := context.Background()
	caller := agentScopeCaller(f.projectID)

	otherProject := &store.Project{ID: hubtestutil.TID("agent-scope-404-other"), Name: "Other 404", Slug: "agent-scope-404-other"}
	require.NoError(t, f.store.CreateProject(ctx, otherProject))
	otherSched := storeAgentScopeSchedule(t, f.store, otherProject.ID, "secret-other-proj-sched", holderOtherAgent, store.ScheduleStatusActive)
	otherEvt := storeAgentScopeEvent(t, f.store, otherProject.ID, holderOtherAgent)
	missingUUID := api.NewUUID()

	for _, action := range agentScopeScheduleActions {
		t.Run("schedule/"+action.name, func(t *testing.T) {
			missingRec := f.doSchedule(t, caller, action.method, missingUUID+action.suffix, nil)
			require.Equal(t, http.StatusNotFound, missingRec.Code, missingRec.Body.String())
			assert.Contains(t, missingRec.Body.String(), "schedule ID, not a name")
			assert.Contains(t, missingRec.Body.String(), "hidden from agent lists")

			nameRec := f.doSchedule(t, caller, action.method, "some-hidden-schedule-name"+action.suffix, nil)
			require.Equal(t, http.StatusNotFound, nameRec.Code, nameRec.Body.String())
			assert.JSONEq(t, missingRec.Body.String(), nameRec.Body.String())

			otherProjRec := f.doSchedule(t, caller, action.method, otherSched.ID+action.suffix, nil)
			require.Equal(t, http.StatusNotFound, otherProjRec.Code, otherProjRec.Body.String())
			assert.JSONEq(t, missingRec.Body.String(), otherProjRec.Body.String(), "cross-project UUID must match missing UUID")
			assert.NotContains(t, otherProjRec.Body.String(), otherSched.Name)
		})
	}

	// User cross-project 404 parity on schedules
	userMissing := f.doSchedule(t, f.admin, http.MethodGet, missingUUID, nil)
	userOther := f.doSchedule(t, f.admin, http.MethodGet, otherSched.ID, nil)
	require.Equal(t, http.StatusNotFound, userMissing.Code)
	assert.JSONEq(t, userMissing.Body.String(), userOther.Body.String())
	assert.NotContains(t, userMissing.Body.String(), "hidden from agent lists")

	for _, method := range []string{http.MethodGet, http.MethodDelete} {
		t.Run("scheduled-event/"+method, func(t *testing.T) {
			missingRec := f.doEvent(t, caller, method, missingUUID, nil)
			require.Equal(t, http.StatusNotFound, missingRec.Code, missingRec.Body.String())
			assert.Contains(t, missingRec.Body.String(), "event ID")
			assert.Contains(t, missingRec.Body.String(), "hidden from agent lists")

			otherProjRec := f.doEvent(t, caller, method, otherEvt.ID, nil)
			require.Equal(t, http.StatusNotFound, otherProjRec.Code, otherProjRec.Body.String())
			assert.JSONEq(t, missingRec.Body.String(), otherProjRec.Body.String(), "cross-project event UUID must match missing UUID")
		})
	}
}
