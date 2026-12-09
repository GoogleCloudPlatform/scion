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
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Tests in this file exercise hub-staying execRevealer (pkg/hub/exec_revealer.go)
// creator-visibility rules, batch lookup preloading, and /api/v1/admin/scheduler
// (pkg/hub/admin_mode.go). Schedule CRUD/authz/filter tests live in
// pkg/hub/scheduler/handlers_schedules_test.go.

func TestSchedule_CreatorNameResolution(t *testing.T) {
	srv, s, projectID := setupScheduleTest(t)
	ctx := context.Background()

	// 1. User with display name
	aliceID := tid("sched-creator-alice")
	require.NoError(t, s.CreateUser(ctx, &store.User{
		ID:          aliceID,
		Email:       "alice@example.com",
		DisplayName: "Alice Example",
		Role:        "member",
		Status:      "active",
	}))
	require.NoError(t, srv.createProjectOwnerRoleBinding(ctx, projectID, aliceID))

	// 2. User without display name (falls back to email)
	bobID := tid("sched-creator-bob")
	require.NoError(t, s.CreateUser(ctx, &store.User{
		ID:          bobID,
		Email:       "bob@example.com",
		DisplayName: "",
		Role:        "member",
		Status:      "active",
	}))
	require.NoError(t, srv.createProjectOwnerRoleBinding(ctx, projectID, bobID))

	// 3. Agent in the same project
	agentID := tid("sched-creator-agent")
	require.NoError(t, s.CreateAgent(ctx, &store.Agent{
		ID:        agentID,
		Slug:      "ops-bot",
		Name:      "Ops Bot",
		ProjectID: projectID,
		Phase:     "running",
	}))

	// 4. Agent in another project (viewer without access to that project must not see its slug)
	otherProjID := tid("sched-creator-other-proj")
	require.NoError(t, s.CreateProject(ctx, &store.Project{
		ID:   otherProjID,
		Name: "Secret Project",
		Slug: "secret-project",
	}))
	otherAgentID := tid("sched-creator-other-agent")
	require.NoError(t, s.CreateAgent(ctx, &store.Agent{
		ID:        otherAgentID,
		Slug:      "secret-bot",
		Name:      "Secret Bot",
		ProjectID: otherProjID,
		Phase:     "running",
	}))

	// 5. Soft-deleted agent (must fall back to UUID; exercises DeletedAt guard)
	deletedAgentID := tid("sched-creator-deleted-agent")
	require.NoError(t, s.CreateAgent(ctx, &store.Agent{
		ID:        deletedAgentID,
		Slug:      "gone-bot",
		Name:      "Gone Bot",
		ProjectID: projectID,
		Phase:     "stopped",
	}))
	deletedAgentRow, err := s.GetAgent(ctx, deletedAgentID)
	require.NoError(t, err)
	markAgentSoftDeletedAt(t, ctx, s, deletedAgentRow.ID, time.Now())
	reloadedDeleted, err := s.GetAgent(ctx, deletedAgentID)
	require.NoError(t, err)
	require.False(t, reloadedDeleted.DeletedAt.IsZero(), "agent must remain soft-deleted in store")

	missingID := tid("sched-creator-missing")

	mkSched := func(name, createdBy string) string {
		id := tid("sched-row-" + name)
		sc := &store.Schedule{
			ID:        id,
			ProjectID: projectID,
			Name:      name,
			CronExpr:  "0 9 * * *",
			EventType: "message",
			Payload:   `{"agentName":"worker","message":"hi"}`,
			Status:    store.ScheduleStatusActive,
			CreatedBy: createdBy,
		}
		require.NoError(t, s.CreateSchedule(ctx, sc))
		return id
	}

	aliceSchedID := mkSched("by-alice", aliceID)
	bobSchedID := mkSched("by-bob", bobID)
	agentSchedID := mkSched("by-agent", agentID)
	otherAgentSchedID := mkSched("by-other-agent", otherAgentID)
	deletedAgentSchedID := mkSched("by-deleted-agent", deletedAgentID)
	missingSchedID := mkSched("by-missing", missingID)

	aliceUser := NewAuthenticatedUser(aliceID, "alice@example.com", "Alice Example", "member", "web")

	t.Run("list resolves user display name, user email, agent slug, and omits unresolvable or unauthorized", func(t *testing.T) {
		rec := doScheduleUserRequest(t, srv, aliceUser, http.MethodGet, projectID, "", nil)
		require.Equal(t, http.StatusOK, rec.Code)

		var resp ListSchedulesResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))

		byID := make(map[string]ScheduleResponse, len(resp.Schedules))
		for _, sc := range resp.Schedules {
			byID[sc.ID] = sc
		}

		assert.Equal(t, "Alice Example", byID[aliceSchedID].CreatedByName)
		assert.Equal(t, "user", byID[aliceSchedID].CreatedByType)

		assert.Equal(t, "bob@example.com", byID[bobSchedID].CreatedByName)
		assert.Equal(t, "user", byID[bobSchedID].CreatedByType)

		assert.Equal(t, "ops-bot", byID[agentSchedID].CreatedByName)
		assert.Equal(t, "agent", byID[agentSchedID].CreatedByType)

		// Agent in another project that alice cannot read: omitted (falls back to UUID)
		assert.Empty(t, byID[otherAgentSchedID].CreatedByName)
		assert.Empty(t, byID[otherAgentSchedID].CreatedByType)
		assert.Equal(t, otherAgentID, byID[otherAgentSchedID].CreatedBy)

		// Deleted agent: omitted (falls back to UUID)
		assert.Empty(t, byID[deletedAgentSchedID].CreatedByName)
		assert.Empty(t, byID[deletedAgentSchedID].CreatedByType)
		assert.Equal(t, deletedAgentID, byID[deletedAgentSchedID].CreatedBy)

		// Non-existent creator: omitted (falls back to UUID)
		assert.Empty(t, byID[missingSchedID].CreatedByName)
		assert.Empty(t, byID[missingSchedID].CreatedByType)
		assert.Equal(t, missingID, byID[missingSchedID].CreatedBy)
	})

	t.Run("get single schedule resolves creator and omits soft-deleted agent", func(t *testing.T) {
		rec := doScheduleUserRequest(t, srv, aliceUser, http.MethodGet, projectID, agentSchedID, nil)
		require.Equal(t, http.StatusOK, rec.Code)

		var resp ScheduleResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
		assert.Equal(t, "ops-bot", resp.CreatedByName)
		assert.Equal(t, "agent", resp.CreatedByType)

		// Single-row GET uses GetAgent (which returns soft-deleted rows), so this
		// exercises the DeletedAt guard in resolveCreatorAgent.
		delRec := doScheduleUserRequest(t, srv, aliceUser, http.MethodGet, projectID, deletedAgentSchedID, nil)
		require.Equal(t, http.StatusOK, delRec.Code)

		var delResp ScheduleResponse
		require.NoError(t, json.NewDecoder(delRec.Body).Decode(&delResp))
		assert.Empty(t, delResp.CreatedByName)
		assert.Empty(t, delResp.CreatedByType)
		assert.Equal(t, deletedAgentID, delResp.CreatedBy)
	})

	t.Run("scoped token without user.read does not resolve users", func(t *testing.T) {
		scopedAlice := NewScopedUserIdentity(aliceUser, projectID, []string{"scheduled_event:read", "scheduled_event:list", "agent:read"})
		rec := doScheduleUserRequest(t, srv, scopedAlice, http.MethodGet, projectID, "", nil)
		require.Equal(t, http.StatusOK, rec.Code)

		var resp ListSchedulesResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))

		byID := make(map[string]ScheduleResponse, len(resp.Schedules))
		for _, sc := range resp.Schedules {
			byID[sc.ID] = sc
		}

		// Mirrors GET /api/v1/users/{id}: no user.read means no user names (self or other)
		assert.Empty(t, byID[aliceSchedID].CreatedByName)
		assert.Empty(t, byID[aliceSchedID].CreatedByType)
		assert.Equal(t, aliceID, byID[aliceSchedID].CreatedBy)

		assert.Empty(t, byID[bobSchedID].CreatedByName)
		assert.Empty(t, byID[bobSchedID].CreatedByType)
		assert.Equal(t, bobID, byID[bobSchedID].CreatedBy)

		// Token has agent:read, so same-project agent still resolves
		assert.Equal(t, "ops-bot", byID[agentSchedID].CreatedByName)
		assert.Equal(t, "agent", byID[agentSchedID].CreatedByType)
	})

	t.Run("agent caller sees own slug only, never user names or other agents", func(t *testing.T) {
		peerAgentID := tid("sched-creator-peer-agent")
		require.NoError(t, s.CreateAgent(ctx, &store.Agent{
			ID:        peerAgentID,
			Slug:      "peer-bot",
			Name:      "Peer Bot",
			ProjectID: projectID,
			Phase:     "running",
		}))

		mkAgentOwnedSched := func(name, createdBy string) string {
			id := tid("sched-agent-owned-" + name)
			sc := &store.Schedule{
				ID:        id,
				ProjectID: projectID,
				Name:      name,
				CronExpr:  "0 9 * * *",
				EventType: "message",
				Payload:   `{"agentName":"worker","message":"hi"}`,
				Status:    store.ScheduleStatusActive,
				CreatedBy: createdBy,
				InitiatorAttribution: store.InitiatorAttribution{
					InitiatorPrincipalKind:  store.DelegationPrincipalAgent,
					InitiatorPrincipalID:    agentID,
					InitiatorCredentialKind: "agent",
					AttributionVersion:      1,
				},
			}
			require.NoError(t, s.CreateSchedule(ctx, sc))
			return id
		}

		selfOwnedID := mkAgentOwnedSched("owned-by-self", agentID)
		userCreatedID := mkAgentOwnedSched("owned-created-by-user", aliceID)
		peerCreatedID := mkAgentOwnedSched("owned-created-by-peer", peerAgentID)

		agentIdent := &agentIdentityWrapper{&AgentTokenClaims{
			Claims:    jwt.Claims{Subject: agentID},
			ProjectID: projectID,
			Scopes:    []AgentTokenScope{ScopeProjectRead},
		}}
		rec := doScheduleAgentRequest(t, srv, agentIdent, projectID, "", http.MethodGet, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		var resp ListSchedulesResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))

		byID := make(map[string]ScheduleResponse, len(resp.Schedules))
		for _, sc := range resp.Schedules {
			byID[sc.ID] = sc
		}
		require.Contains(t, byID, selfOwnedID)
		require.Contains(t, byID, userCreatedID)
		require.Contains(t, byID, peerCreatedID)

		// Self resolves to own slug
		assert.Equal(t, "ops-bot", byID[selfOwnedID].CreatedByName)
		assert.Equal(t, "agent", byID[selfOwnedID].CreatedByType)

		// User creator is hidden from agent callers
		assert.Empty(t, byID[userCreatedID].CreatedByName)
		assert.Empty(t, byID[userCreatedID].CreatedByType)
		assert.Equal(t, aliceID, byID[userCreatedID].CreatedBy)

		// Another agent's slug is hidden from agent callers
		assert.Empty(t, byID[peerCreatedID].CreatedByName)
		assert.Empty(t, byID[peerCreatedID].CreatedByType)
		assert.Equal(t, peerAgentID, byID[peerCreatedID].CreatedBy)
	})

	t.Run("admin scheduler authorizes creator visibility per viewer and keeps exec argv redacted", func(t *testing.T) {
		execSentinel := "SUPER_SECRET_ADMIN_EXEC_ARGV"
		execSchedID := tid("sched-row-admin-exec")
		require.NoError(t, s.CreateSchedule(ctx, &store.Schedule{
			ID:        execSchedID,
			ProjectID: projectID,
			Name:      "admin-exec-check",
			CronExpr:  "0 9 * * *",
			EventType: scheduledEventTypeExec,
			Payload:   `{"agentId":"` + agentID + `","agentName":"ops-bot","command":["sh","-c","echo ` + execSentinel + `"]}`,
			Status:    store.ScheduleStatusActive,
			CreatedBy: aliceID,
		}))

		superID := hubConfigTokenUser(t, s, "sched-admin-viewer", store.SystemRoleSuperAdmin)

		// 1. Hub token with hub_scheduler:read only (no user:read, no agent:read)
		schedOnlyKey := mintHubConfigToken(t, srv, superID, hubBoundary(), "hub_scheduler:read")

		userRec := doRequestWithToken(t, srv, schedOnlyKey, http.MethodGet, "/api/v1/users/"+aliceID, nil)
		require.Equal(t, http.StatusForbidden, userRec.Code, "token without user:read must be denied GET /users/{id}")

		adminRec := doRequestWithToken(t, srv, schedOnlyKey, http.MethodGet, "/api/v1/admin/scheduler", nil)
		require.Equal(t, http.StatusOK, adminRec.Code, adminRec.Body.String())
		assert.NotContains(t, adminRec.Body.String(), execSentinel)

		var adminResp struct {
			RecurringSchedules []ScheduleResponse `json:"recurringSchedules"`
		}
		require.NoError(t, json.NewDecoder(adminRec.Body).Decode(&adminResp))
		byID := make(map[string]ScheduleResponse, len(adminResp.RecurringSchedules))
		for _, sc := range adminResp.RecurringSchedules {
			byID[sc.ID] = sc
		}
		require.Contains(t, byID, aliceSchedID)
		require.Contains(t, byID, agentSchedID)

		// Must NOT expose user display name/email or agent slug without user:read / agent:read
		assert.Empty(t, byID[aliceSchedID].CreatedByName)
		assert.Empty(t, byID[aliceSchedID].CreatedByType)
		assert.Equal(t, aliceID, byID[aliceSchedID].CreatedBy)

		assert.Empty(t, byID[bobSchedID].CreatedByName)
		assert.Empty(t, byID[bobSchedID].CreatedByType)

		assert.Empty(t, byID[agentSchedID].CreatedByName)
		assert.Empty(t, byID[agentSchedID].CreatedByType)
		assert.Equal(t, agentID, byID[agentSchedID].CreatedBy)

		// 2. Hub token with hub_scheduler:read + user:read + agent:read DOES resolve creators
		fullReadKey := mintHubConfigToken(t, srv, superID, hubBoundary(), "hub_scheduler:read", "user:read", "agent:read")
		fullRec := doRequestWithToken(t, srv, fullReadKey, http.MethodGet, "/api/v1/admin/scheduler", nil)
		require.Equal(t, http.StatusOK, fullRec.Code, fullRec.Body.String())
		assert.NotContains(t, fullRec.Body.String(), execSentinel)

		var fullResp struct {
			RecurringSchedules []ScheduleResponse `json:"recurringSchedules"`
		}
		require.NoError(t, json.NewDecoder(fullRec.Body).Decode(&fullResp))
		fullByID := make(map[string]ScheduleResponse, len(fullResp.RecurringSchedules))
		for _, sc := range fullResp.RecurringSchedules {
			fullByID[sc.ID] = sc
		}
		assert.Equal(t, "Alice Example", fullByID[aliceSchedID].CreatedByName)
		assert.Equal(t, "user", fullByID[aliceSchedID].CreatedByType)
		assert.Equal(t, "ops-bot", fullByID[agentSchedID].CreatedByName)
		assert.Equal(t, "agent", fullByID[agentSchedID].CreatedByType)
		assert.Empty(t, fullByID[deletedAgentSchedID].CreatedByName)
		assert.Empty(t, fullByID[deletedAgentSchedID].CreatedByType)

		// 3. Interactive super-admin session resolves creators while still redacting exec argv
		superUser := NewAuthenticatedUser(superID, superID+"@test.com", "Super Admin", store.UserRoleAdmin, "web")
		sessRec := requestAsIdentity(t, srv, superUser, http.MethodGet, "/api/v1/admin/scheduler", nil)
		require.Equal(t, http.StatusOK, sessRec.Code, sessRec.Body.String())
		assert.NotContains(t, sessRec.Body.String(), execSentinel, "admin view must still redact exec argv")

		var sessResp struct {
			RecurringSchedules []ScheduleResponse `json:"recurringSchedules"`
		}
		require.NoError(t, json.NewDecoder(sessRec.Body).Decode(&sessResp))
		sessByID := make(map[string]ScheduleResponse, len(sessResp.RecurringSchedules))
		for _, sc := range sessResp.RecurringSchedules {
			sessByID[sc.ID] = sc
		}
		assert.Equal(t, "Alice Example", sessByID[aliceSchedID].CreatedByName)
		assert.Equal(t, "user", sessByID[aliceSchedID].CreatedByType)
		assert.Equal(t, "ops-bot", sessByID[agentSchedID].CreatedByName)
		assert.Equal(t, "agent", sessByID[agentSchedID].CreatedByType)
	})
}

func TestSchedule_CreatorNameResolutionBatchesLookups(t *testing.T) {
	var (
		getUserCalls    atomic.Int64
		getAgentCalls   atomic.Int64
		getUsersByIDs   atomic.Int64
		getAgentsByIDs  atomic.Int64
		failUsersBatch  atomic.Bool
		failAgentsBatch atomic.Bool
	)
	resetSpy := func() {
		getUserCalls.Store(0)
		getAgentCalls.Store(0)
		getUsersByIDs.Store(0)
		getAgentsByIDs.Store(0)
		failUsersBatch.Store(false)
		failAgentsBatch.Store(false)
	}

	srv, s, _, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
		h := &hubstorefakes.HookStore{Store: inner, Fault: f}
		h.OnGetUser = func(ctx context.Context, id string) (*store.User, error) {
			getUserCalls.Add(1)
			return inner.GetUser(ctx, id)
		}
		h.OnGetAgent = func(ctx context.Context, id string) (*store.Agent, error) {
			getAgentCalls.Add(1)
			return inner.GetAgent(ctx, id)
		}
		h.OnGetUsersByIDs = func(ctx context.Context, ids []string) (map[string]*store.User, error) {
			getUsersByIDs.Add(1)
			if failUsersBatch.Load() {
				return nil, errors.New("injected batch user lookup failure")
			}
			return inner.GetUsersByIDs(ctx, ids)
		}
		h.OnGetAgentsByIDs = func(ctx context.Context, ids []string) (map[string]*store.Agent, error) {
			getAgentsByIDs.Add(1)
			if failAgentsBatch.Load() {
				return nil, errors.New("injected batch agent lookup failure")
			}
			return inner.GetAgentsByIDs(ctx, ids)
		}
		return h
	})
	srv, s, projectID := initScheduleTest(t, srv, s)
	ctx := context.Background()

	u1ID := tid("batch-creator-u1")
	u2ID := tid("batch-creator-u2")
	for _, u := range []*store.User{
		{ID: u1ID, Email: "u1@example.com", DisplayName: "User One", Role: "member", Status: "active"},
		{ID: u2ID, Email: "u2@example.com", DisplayName: "", Role: "member", Status: "active"},
	} {
		require.NoError(t, s.CreateUser(ctx, u))
	}
	require.NoError(t, srv.createProjectOwnerRoleBinding(ctx, projectID, u1ID))

	a1ID := tid("batch-creator-a1")
	a2ID := tid("batch-creator-a2")
	for _, a := range []*store.Agent{
		{ID: a1ID, Slug: "batch-bot-1", Name: "Batch Bot 1", ProjectID: projectID, Phase: "running"},
		{ID: a2ID, Slug: "batch-bot-2", Name: "Batch Bot 2", ProjectID: projectID, Phase: "running"},
	} {
		require.NoError(t, s.CreateAgent(ctx, a))
	}

	missingID := tid("batch-creator-missing")
	mkSched := func(projID, name, createdBy string) string {
		id := tid("batch-sched-" + name)
		require.NoError(t, s.CreateSchedule(ctx, &store.Schedule{
			ID:        id,
			ProjectID: projID,
			Name:      name,
			CronExpr:  "0 9 * * *",
			EventType: "message",
			Payload:   `{"agentName":"worker","message":"hi"}`,
			Status:    store.ScheduleStatusActive,
			CreatedBy: createdBy,
		}))
		return id
	}

	sU1 := mkSched(projectID, "u1", u1ID)
	sU2 := mkSched(projectID, "u2", u2ID)
	sA1 := mkSched(projectID, "a1", a1ID)
	sA2 := mkSched(projectID, "a2", a2ID)
	sMissing := mkSched(projectID, "missing", missingID)

	// Separate project with only user-created schedules to verify agent batch is skipped.
	userOnlyProjID := tid("batch-user-only-proj")
	require.NoError(t, s.CreateProject(ctx, &store.Project{
		ID:   userOnlyProjID,
		Name: "User Only Schedules",
		Slug: "user-only-schedules",
	}))
	require.NoError(t, srv.createProjectOwnerRoleBinding(ctx, userOnlyProjID, u1ID))
	mkSched(userOnlyProjID, "only-u1", u1ID)
	mkSched(userOnlyProjID, "only-u2", u2ID)

	viewer := NewAuthenticatedUser(u1ID, "u1@example.com", "User One", "member", "web")
	fault.Arm()

	t.Run("mixed creators resolved in one user batch and one agent batch", func(t *testing.T) {
		resetSpy()
		rec := doScheduleUserRequest(t, srv, viewer, http.MethodGet, projectID, "", nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		assert.Equal(t, int64(1), getUsersByIDs.Load(), "expected one GetUsersByIDs batch call")
		assert.Equal(t, int64(1), getAgentsByIDs.Load(), "expected one GetAgentsByIDs batch call")
		assert.Zero(t, getUserCalls.Load(), "expected zero per-row GetUser calls")
		assert.Zero(t, getAgentCalls.Load(), "expected zero per-row GetAgent calls")

		var resp ListSchedulesResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
		byID := make(map[string]ScheduleResponse, len(resp.Schedules))
		for _, sc := range resp.Schedules {
			byID[sc.ID] = sc
		}
		assert.Equal(t, "User One", byID[sU1].CreatedByName)
		assert.Equal(t, "user", byID[sU1].CreatedByType)
		assert.Equal(t, "u2@example.com", byID[sU2].CreatedByName)
		assert.Equal(t, "user", byID[sU2].CreatedByType)
		assert.Equal(t, "batch-bot-1", byID[sA1].CreatedByName)
		assert.Equal(t, "agent", byID[sA1].CreatedByType)
		assert.Equal(t, "batch-bot-2", byID[sA2].CreatedByName)
		assert.Equal(t, "agent", byID[sA2].CreatedByType)
		assert.Empty(t, byID[sMissing].CreatedByName)
		assert.Empty(t, byID[sMissing].CreatedByType)
	})

	t.Run("all user creators skips agent batch lookup", func(t *testing.T) {
		resetSpy()
		rec := doScheduleUserRequest(t, srv, viewer, http.MethodGet, userOnlyProjID, "", nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		assert.Equal(t, int64(1), getUsersByIDs.Load())
		assert.Zero(t, getAgentsByIDs.Load())
		assert.Zero(t, getUserCalls.Load())
		assert.Zero(t, getAgentCalls.Load())
	})

	t.Run("batch lookup error fails closed without per-row fallback", func(t *testing.T) {
		resetSpy()
		failUsersBatch.Store(true)
		rec := doScheduleUserRequest(t, srv, viewer, http.MethodGet, projectID, "", nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		assert.Equal(t, int64(1), getUsersByIDs.Load())
		assert.Equal(t, int64(1), getAgentsByIDs.Load())
		assert.Zero(t, getUserCalls.Load())
		assert.Zero(t, getAgentCalls.Load())

		var resp ListSchedulesResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
		byID := make(map[string]ScheduleResponse, len(resp.Schedules))
		for _, sc := range resp.Schedules {
			byID[sc.ID] = sc
		}
		assert.Empty(t, byID[sU1].CreatedByName)
		assert.Equal(t, "batch-bot-1", byID[sA1].CreatedByName)

		resetSpy()
		failAgentsBatch.Store(true)
		rec = doScheduleUserRequest(t, srv, viewer, http.MethodGet, projectID, "", nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		assert.Equal(t, int64(1), getUsersByIDs.Load())
		assert.Equal(t, int64(1), getAgentsByIDs.Load())
		assert.Zero(t, getUserCalls.Load())
		assert.Zero(t, getAgentCalls.Load())

		resp = ListSchedulesResponse{}
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
		byID = make(map[string]ScheduleResponse, len(resp.Schedules))
		for _, sc := range resp.Schedules {
			byID[sc.ID] = sc
		}
		assert.Equal(t, "User One", byID[sU1].CreatedByName)
		assert.Empty(t, byID[sA1].CreatedByName)
	})
}
