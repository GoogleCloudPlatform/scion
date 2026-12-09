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
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Layer-C / hub-wiring agent-scope tests (reclassified W; stay in pkg/hub):
// every test below exercises hub-staying (*Server).healthSummarySchedules
// and/or srv.authzService.SetDecisionAuditEmitter. Pure schedule/event handler
// scope tests live in pkg/hub/scheduler/schedule_agent_scope_test.go.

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
			InitiatorPrincipalID:    authzHelperAgentID,
			InitiatorCredentialKind: store.InitiatorCredentialKindAgent,
			AttributionVersion:      1,
			AuthorizationRevision:   1,
		}
	case holderOtherAgent:
		return store.InitiatorAttribution{
			InitiatorPrincipalKind:  store.DelegationPrincipalAgent,
			InitiatorPrincipalID:    tid("agent-scope-other-agent"),
			InitiatorCredentialKind: store.InitiatorCredentialKindAgent,
			AttributionVersion:      1,
			AuthorizationRevision:   1,
		}
	case holderUser:
		return store.InitiatorAttribution{
			InitiatorPrincipalKind:  store.DelegationPrincipalUser,
			InitiatorPrincipalID:    tid("agent-scope-user"),
			InitiatorCredentialKind: store.InitiatorCredentialKindSession,
			AttributionVersion:      1,
			AuthorizationRevision:   1,
		}
	default:
		return store.InitiatorAttribution{}
	}
}

// agentScopeCaller is the agent identity the tests act as. It holds the
// rows attributed to holderCallerAgent.
func agentScopeCaller(projectID string) AgentIdentity {
	return authzHelperAgent(projectID, ScopeProjectRead, ScopeAgentCreate)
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
		CreatedBy:            authzHelperAgentID,
		InitiatorAttribution: h.attribution(),
	}
	require.NoError(t, s.CreateSchedule(context.Background(), sc))
	return sc
}

// storeAgentScopeEvent stores a pending scheduled event held by h.
func storeAgentScopeEvent(t *testing.T, s store.Store, projectID string, h agentScopeHolder) *store.ScheduledEvent {
	t.Helper()
	evt := &store.ScheduledEvent{
		ID:                   api.NewUUID(),
		ProjectID:            projectID,
		EventType:            "message",
		FireAt:               time.Now().UTC().Add(time.Hour),
		Payload:              `{"agentName":"agent-scope-worker","message":"hi"}`,
		Status:               store.ScheduledEventPending,
		CreatedBy:            authzHelperAgentID,
		InitiatorAttribution: h.attribution(),
	}
	require.NoError(t, s.CreateScheduledEvent(context.Background(), evt))
	return evt
}

// doAgentScopeEventRequest sends a request to the scheduled-events route.
func doAgentScopeEventRequest(t *testing.T, srv *Server, identity Identity, projectID, eventPath, method string) *httptest.ResponseRecorder {
	t.Helper()
	path := "/api/v1/projects/" + projectID + "/scheduled-events"
	if eventPath != "" {
		path += "/" + eventPath
	}
	req := authoredRequest(t, identity, method, path, nil)
	rec := httptest.NewRecorder()
	srv.handleScheduledEvents(rec, req, projectID, eventPath)
	return rec
}

// The health summary shows an agent only the failing schedules it holds.
func TestAgentScheduleScope_HealthSummaryHidesUnheldRows(t *testing.T) {
	srv, s, projectID := setupScheduleTest(t)
	ctx := context.Background()
	ranAt := time.Now().UTC().Add(-time.Minute)
	ids := map[agentScopeHolder]string{}
	for _, h := range agentScopeHolders {
		sc := storeAgentScopeSchedule(t, s, projectID, "scope-health-"+string(h), h, store.ScheduleStatusActive)
		require.NoError(t, s.UpdateScheduleAfterRun(ctx, sc.ID, ranAt, ranAt.Add(time.Hour), store.ScheduleRunError, "run failed"))
		ids[h] = sc.ID
	}

	r := httptest.NewRequest(http.MethodGet, "/api/v1/admin/health/summary", nil)
	r = r.WithContext(contextWithIdentity(r.Context(), agentScopeCaller(projectID)))
	sec, err := srv.healthSummarySchedules(r)
	require.NoError(t, err)
	assert.Equal(t, []string{ids[holderCallerAgent]}, failingScheduleIDs(sec))
	assert.Equal(t, 1, sec.Total)
}

// scheduledDecisionCounter counts the scheduled_event authorization
// decisions the authz service records.
type scheduledDecisionCounter struct {
	mu sync.Mutex
	n  int
}

func (c *scheduledDecisionCounter) EmitDecisionAudit(_ context.Context, rec *store.DecisionAuditRecord) {
	if rec != nil && rec.ResourceType == "scheduled_event" {
		c.mu.Lock()
		c.n++
		c.mu.Unlock()
	}
}

func (c *scheduledDecisionCounter) take() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := c.n
	c.n = 0
	return n
}

// countScheduledDecisions records every scheduled_event decision of srv's
// authz service (no sampling) for the rest of the test.
func countScheduledDecisions(t *testing.T, srv *Server) *scheduledDecisionCounter {
	t.Helper()
	c := &scheduledDecisionCounter{}
	prevEmitter, prevRate := srv.authzService.DecisionAuditEmitter(), srv.authzService.DecisionAuditSampleRate
	srv.authzService.SetDecisionAuditEmitter(c)
	srv.authzService.DecisionAuditSampleRate = 1.0
	t.Cleanup(func() {
		srv.authzService.SetDecisionAuditEmitter(prevEmitter)
		srv.authzService.DecisionAuditSampleRate = prevRate
	})
	return c
}

// A user caller is decided once per request: a per-ID read or pause makes
// one scheduled_event decision, and a health poll over several failing
// schedules of one project makes one.
func TestAgentScheduleScope_UserCallerDecidedOnce(t *testing.T) {
	srv, s, projectID := setupScheduleTest(t)
	owner := setupScopedDispatchAgentOwner(t, srv, s, projectID, tid("scope-once-owner"))
	ctx := context.Background()
	ranAt := time.Now().UTC().Add(-time.Minute)
	var ids []string
	for _, h := range agentScopeHolders {
		sc := storeAgentScopeSchedule(t, s, projectID, "scope-once-"+string(h), h, store.ScheduleStatusActive)
		require.NoError(t, s.UpdateScheduleAfterRun(ctx, sc.ID, ranAt, ranAt.Add(time.Hour), store.ScheduleRunError, "run failed"))
		ids = append(ids, sc.ID)
	}
	decisions := countScheduledDecisions(t, srv)

	rec := doAuthoredScheduleRequest(t, srv, owner, projectID, ids[0], http.MethodGet, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, 1, decisions.take(), "a per-ID read is decided once")

	rec = doAuthoredScheduleRequest(t, srv, owner, projectID, ids[1]+"/pause", http.MethodPost, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, 1, decisions.take(), "a per-ID pause is decided once")

	r := httptest.NewRequest(http.MethodGet, "/api/v1/admin/health/summary", nil)
	r = r.WithContext(contextWithIdentity(r.Context(), owner))
	sec, err := srv.healthSummarySchedules(r)
	require.NoError(t, err)
	assert.Len(t, sec.Failing, len(ids)-1, "every active failing schedule is shown to the owner")
	assert.Equal(t, 1, decisions.take(), "a health poll over one project is decided once")
}

// scheduledListReadStore, once its switch is armed, fails every schedule
// and scheduled-event list read and counts them.
type scheduledListReadStore struct {
	hook  *hubstorefakes.HookStore
	reads int
}

func (f *scheduledListReadStore) asStore() store.Store { return f.hook }

func newScheduledListReadStore(inner store.Store, fault *storeFaultSwitch) *scheduledListReadStore {
	r := &scheduledListReadStore{}
	r.hook = &hubstorefakes.HookStore{
		Store: inner,
		Fault: fault,
		OnListSchedules: func(context.Context, store.ScheduleFilter, store.ListOptions) (*store.ListResult[store.Schedule], error) {
			r.reads++
			return nil, errors.New("schedule list read")
		},
		OnListScheduledEvents: func(context.Context, store.ScheduledEventFilter, store.ListOptions) (*store.ListResult[store.ScheduledEvent], error) {
			r.reads++
			return nil, errors.New("scheduled event list read")
		},
	}
	return r
}

// An agent caller with an empty ID holds no rows: its schedule and
// scheduled-event lists and its health summary section are empty, carry no
// cursor or count, and do not read the store.
func TestAgentScheduleScope_EmptyAgentIDListsNothing(t *testing.T) {
	srv, s, projectID, reads, fault := setupScheduleTestWithStore(t, newScheduledListReadStore)
	storeAgentScopeSchedule(t, s, projectID, "scope-empty-id-legacy", holderLegacy, store.ScheduleStatusActive)
	noID := &agentIdentityWrapper{&AgentTokenClaims{
		Claims:    jwt.Claims{Subject: ""},
		ProjectID: projectID,
		Scopes:    []AgentTokenScope{ScopeProjectRead},
	}}
	fault.Arm()

	rec := doAuthoredScheduleRequest(t, srv, noID, projectID, "", http.MethodGet, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var list ListSchedulesResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&list))
	assert.Equal(t, ScheduleListScopeCaller, list.Scope)
	assert.Empty(t, list.Schedules)
	assert.Empty(t, list.NextCursor)
	assert.Zero(t, list.TotalCount)

	rec = doAgentScopeEventRequest(t, srv, noID, projectID, "", http.MethodGet)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var events ListScheduledEventsResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&events))
	assert.Equal(t, ScheduleListScopeCaller, events.Scope)
	assert.Empty(t, events.Events)
	assert.Empty(t, events.NextCursor)
	assert.Zero(t, events.TotalCount)

	r := httptest.NewRequest(http.MethodGet, "/api/v1/admin/health/summary", nil)
	r = r.WithContext(contextWithIdentity(r.Context(), noID))
	sec, err := srv.healthSummarySchedules(r)
	require.NoError(t, err)
	assert.Empty(t, sec.Failing)
	assert.Zero(t, sec.Total)

	assert.Zero(t, reads.reads, "an agent caller with an empty ID does not read the store")
}

// An agent's health summary scan reads only the failing schedules it holds
// in its own project, so rows it cannot see do not use up the scan limit.
func TestAgentScheduleScope_HealthScanSkipsUnheldRows(t *testing.T) {
	srv, s, projectID := setupScheduleTest(t)
	ctx := context.Background()
	base := time.Now().UTC().Add(-time.Hour)
	held := storeAgentScopeScheduleAt(t, s, projectID, "scope-scan-held", holderCallerAgent, store.ScheduleStatusActive, base)
	require.NoError(t, s.UpdateScheduleAfterRun(ctx, held.ID, base, base.Add(time.Hour), store.ScheduleRunError, "run failed"))
	for i, h := range []agentScopeHolder{holderOtherAgent, holderUser, holderLegacy} {
		at := base.Add(time.Duration(i+1) * time.Minute)
		sc := storeAgentScopeScheduleAt(t, s, projectID, "scope-scan-"+string(h), h, store.ScheduleStatusActive, at)
		require.NoError(t, s.UpdateScheduleAfterRun(ctx, sc.ID, at, at.Add(time.Hour), store.ScheduleRunError, "run failed"))
	}
	prevScan, prevPage := healthSummaryScheduleScanLimit, healthSummarySchedulePageSize
	healthSummaryScheduleScanLimit, healthSummarySchedulePageSize = 1, 1
	t.Cleanup(func() { healthSummaryScheduleScanLimit, healthSummarySchedulePageSize = prevScan, prevPage })

	r := httptest.NewRequest(http.MethodGet, "/api/v1/admin/health/summary", nil)
	r = r.WithContext(contextWithIdentity(r.Context(), agentScopeCaller(projectID)))
	sec, err := srv.healthSummarySchedules(r)
	require.NoError(t, err)
	assert.Equal(t, []string{held.ID}, failingScheduleIDs(sec))
	assert.Equal(t, 1, sec.Total)
	assert.False(t, sec.ScanLimited)
}

// newScheduledListWideStore, once its switch is armed, lists schedules and
// scheduled events without the InitiatorAgentID and ProjectID filters, as a
// store that ignored them would.
func newScheduledListWideStore(inner store.Store, fault *storeFaultSwitch) *hubstorefakes.HookStore {
	return &hubstorefakes.HookStore{
		Store: inner,
		Fault: fault,
		OnListSchedules: func(ctx context.Context, f store.ScheduleFilter, o store.ListOptions) (*store.ListResult[store.Schedule], error) {
			f.InitiatorAgentID, f.ProjectID = "", ""
			return inner.ListSchedules(ctx, f, o)
		},
		OnListScheduledEvents: func(ctx context.Context, f store.ScheduledEventFilter, o store.ListOptions) (*store.ListResult[store.ScheduledEvent], error) {
			f.InitiatorAgentID, f.ProjectID = "", ""
			return inner.ListScheduledEvents(ctx, f, o)
		},
	}
}

// Each row a store returns is decided for an agent caller: with a store that
// ignores the agent and project filters, the schedule list, the
// scheduled-event list and the health summary still show only the row the
// agent holds.
func TestAgentScheduleScope_RowDecisionHidesRowsStoreReturns(t *testing.T) {
	srv, s, projectID, _, fault := setupScheduleTestWithStore(t, newScheduledListWideStore)
	ctx := context.Background()
	ranAt := time.Now().UTC().Add(-time.Minute)
	ids := map[agentScopeHolder]string{}
	evtIDs := map[agentScopeHolder]string{}
	for _, h := range agentScopeHolders {
		sc := storeAgentScopeSchedule(t, s, projectID, "scope-wide-"+string(h), h, store.ScheduleStatusActive)
		require.NoError(t, s.UpdateScheduleAfterRun(ctx, sc.ID, ranAt, ranAt.Add(time.Hour), store.ScheduleRunError, "run failed"))
		ids[h] = sc.ID
		evtIDs[h] = storeAgentScopeEvent(t, s, projectID, h).ID
	}
	fault.Arm()
	caller := agentScopeCaller(projectID)

	rec := doAuthoredScheduleRequest(t, srv, caller, projectID, "", http.MethodGet, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var list ListSchedulesResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&list))
	require.Len(t, list.Schedules, 1)
	assert.Equal(t, ids[holderCallerAgent], list.Schedules[0].ID)
	assert.Zero(t, list.TotalCount, "the count is omitted when rows are dropped")

	rec = doAgentScopeEventRequest(t, srv, caller, projectID, "", http.MethodGet)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var events ListScheduledEventsResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&events))
	require.Len(t, events.Events, 1)
	assert.Equal(t, evtIDs[holderCallerAgent], events.Events[0].ID)

	r := httptest.NewRequest(http.MethodGet, "/api/v1/admin/health/summary", nil)
	r = r.WithContext(contextWithIdentity(r.Context(), caller))
	sec, err := srv.healthSummarySchedules(r)
	require.NoError(t, err)
	require.Len(t, sec.Failing, 1)
	assert.Equal(t, ids[holderCallerAgent], sec.Failing[0].ID)
}

// An agent whose project claim is not a project ID reads no schedules in
// its health summary: the section is empty and the store is not read.
func TestAgentScheduleScope_HealthNonUUIDProjectClaimIsEmpty(t *testing.T) {
	srv, _, _, reads, fault := setupScheduleTestWithStore(t, newScheduledListReadStore)
	agent := authzHelperAgent("not-a-project-id", ScopeProjectRead)
	fault.Arm()

	r := httptest.NewRequest(http.MethodGet, "/api/v1/admin/health/summary", nil)
	r = r.WithContext(contextWithIdentity(r.Context(), agent))
	sec, err := srv.healthSummarySchedules(r)
	require.NoError(t, err)
	require.NotNil(t, sec)
	require.NotNil(t, sec.Failing, "the section lists no rows as an empty list, not null")
	assert.Empty(t, sec.Failing)
	assert.Zero(t, sec.Total)
	assert.Zero(t, reads.reads, "the store is not read")
}

// An agent caller's hub-paused list in the health summary holds only the
// schedule it holds: the store narrows the paused scan to it, and with a
// store that ignores the agent and project filters the per-row decision
// still leaves out the rows another agent, a user or no recorded principal
// holds. A schedule the agent holds that a user paused (no reason) is not a
// hub-paused schedule and is not listed.
func TestAgentScheduleScope_HealthPausedShowsHeldRows(t *testing.T) {
	srv, s, projectID, _, fault := setupScheduleTestWithStore(t, newScheduledListWideStore)
	ids := map[agentScopeHolder]string{}
	for _, h := range agentScopeHolders {
		sc := storeAgentScopeSchedule(t, s, projectID, "scope-paused-"+string(h), h, store.ScheduleStatusActive)
		require.NoError(t, s.UpdateScheduleStatus(context.Background(), sc.ID, store.ScheduleStatusPaused, store.ScheduleStatusReasonCreatorDeleted))
		ids[h] = sc.ID
	}
	userPaused := storeAgentScopeSchedule(t, s, projectID, "scope-paused-user-pause", holderCallerAgent, store.ScheduleStatusActive)
	require.NoError(t, s.UpdateScheduleStatus(context.Background(), userPaused.ID, store.ScheduleStatusPaused, store.ScheduleStatusReasonNone))

	r := httptest.NewRequest(http.MethodGet, "/api/v1/admin/health/summary", nil)
	r = r.WithContext(contextWithIdentity(r.Context(), agentScopeCaller(projectID)))
	sec, err := srv.healthSummarySchedules(r)
	require.NoError(t, err)
	assert.False(t, sec.PausedUnavailable)
	require.Len(t, sec.Paused, 1)
	assert.Equal(t, ids[holderCallerAgent], sec.Paused[0].ID)
	assert.Equal(t, 1, sec.PausedTotal)

	fault.Arm()
	sec, err = srv.healthSummarySchedules(r)
	require.NoError(t, err)
	require.Len(t, sec.Paused, 1)
	assert.Equal(t, ids[holderCallerAgent], sec.Paused[0].ID)
	assert.Equal(t, 1, sec.PausedTotal)
}

// An agent caller with an empty ID, or whose project claim is not a project
// ID, gets an empty (not null) hub-paused list, and the store is not read.
func TestAgentScheduleScope_HealthPausedEmptyWithoutScope(t *testing.T) {
	srv, s, projectID, reads, fault := setupScheduleTestWithStore(t, newScheduledListReadStore)
	held := storeAgentScopeSchedule(t, s, projectID, "scope-paused-no-scope", holderCallerAgent, store.ScheduleStatusActive)
	require.NoError(t, s.UpdateScheduleStatus(context.Background(), held.ID, store.ScheduleStatusPaused, store.ScheduleStatusReasonCreatorDeleted))
	noID := &agentIdentityWrapper{&AgentTokenClaims{
		Claims:    jwt.Claims{Subject: ""},
		ProjectID: projectID,
		Scopes:    []AgentTokenScope{ScopeProjectRead},
	}}
	nonUUID := authzHelperAgent("not-a-project-id", ScopeProjectRead)
	fault.Arm()

	for _, caller := range []Identity{noID, nonUUID} {
		r := httptest.NewRequest(http.MethodGet, "/api/v1/admin/health/summary", nil)
		r = r.WithContext(contextWithIdentity(r.Context(), caller))
		sec, err := srv.healthSummarySchedules(r)
		require.NoError(t, err)
		require.NotNil(t, sec)
		require.NotNil(t, sec.Paused, "the paused section lists no rows as an empty list, not null")
		assert.Empty(t, sec.Paused)
		assert.Zero(t, sec.PausedTotal)
		assert.False(t, sec.PausedUnavailable)
	}
	assert.Zero(t, reads.reads, "the store is not read")
}

// An agent's health summary scan of hub-paused schedules reads only the
// ones it holds in its own project, so rows it cannot see do not use up the
// scan limit.
func TestAgentScheduleScope_HealthPausedScanSkipsUnheldRows(t *testing.T) {
	srv, s, projectID := setupScheduleTest(t)
	ctx := context.Background()
	base := time.Now().UTC().Add(-time.Hour)
	held := storeAgentScopeScheduleAt(t, s, projectID, "scope-paused-scan-held", holderCallerAgent, store.ScheduleStatusActive, base)
	require.NoError(t, s.UpdateScheduleStatus(ctx, held.ID, store.ScheduleStatusPaused, store.ScheduleStatusReasonCreatorDeleted))
	for i, h := range []agentScopeHolder{holderOtherAgent, holderUser, holderLegacy} {
		at := base.Add(time.Duration(i+1) * time.Minute)
		sc := storeAgentScopeScheduleAt(t, s, projectID, "scope-paused-scan-"+string(h), h, store.ScheduleStatusActive, at)
		require.NoError(t, s.UpdateScheduleStatus(ctx, sc.ID, store.ScheduleStatusPaused, store.ScheduleStatusReasonCreatorDeleted))
	}
	prevScan, prevPage := healthSummaryScheduleScanLimit, healthSummarySchedulePageSize
	healthSummaryScheduleScanLimit, healthSummarySchedulePageSize = 1, 1
	t.Cleanup(func() { healthSummaryScheduleScanLimit, healthSummarySchedulePageSize = prevScan, prevPage })

	r := httptest.NewRequest(http.MethodGet, "/api/v1/admin/health/summary", nil)
	r = r.WithContext(contextWithIdentity(r.Context(), agentScopeCaller(projectID)))
	sec, err := srv.healthSummarySchedules(r)
	require.NoError(t, err)
	require.Len(t, sec.Paused, 1)
	assert.Equal(t, held.ID, sec.Paused[0].ID)
	assert.Equal(t, 1, sec.PausedTotal)
	assert.False(t, sec.PausedScanLimited)
	assert.False(t, sec.PausedUnavailable)
}
