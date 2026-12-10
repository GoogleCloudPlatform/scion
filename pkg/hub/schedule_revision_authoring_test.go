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
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Tests in this file exercise hub-staying layer-C code:
//   - (*Server).revisionAuthorityCeiling (pkg/hub/scheduled_authority.go)
//   - (*AuthzService).SourceEffectCeiling for hub agent JWTs (EffectSourceHubAgentJWT)
//   - (*Server).authorizeScheduledMessageAuthoring (pkg/hub/authorize_scheduled_message.go)
//   - (*Server).executeSchedule (pkg/hub/server.go)
// Schedule revision authoring handler tests live in
// pkg/hub/scheduler/schedule_revision_authoring_test.go.

// An agent-authored schedule records the agent's bounded write ceiling.
func TestScheduleAuthoringRecordsAgentCeiling(t *testing.T) {
	srv, s, projectID := setupScheduleTest(t)
	author := authzHelperAgent(projectID, ScopeProjectRead, ScopeAgentCreate)

	id := createOwnerSchedule(t, srv, author, projectID, "agent-ceiling", "dispatch_agent")
	rev := loadScheduleRevision(t, s, id)
	want, _, err := srv.authzService.SourceEffectCeiling(context.Background(), author)
	require.NoError(t, err)
	assert.Equal(t, store.EffectCeilingBounded, rev.Ceiling.Kind)
	assert.Equal(t, want.PermissionIDs, rev.Ceiling.PermissionIDs)
	assert.Equal(t, store.InitiatorCredentialKindAgent, rev.Attribution.InitiatorCredentialKind)
}

// The revision ceiling is computed before any write: a lookup fault answers
// 500, and a credential that cannot be recorded answers 403, for every event
// type.
func TestSchedCreateCeilingErrorDeniesWrite(t *testing.T) {
	srv, s, projectID := setupScheduleTest(t)
	owner := setupScopedDispatchAgentOwner(t, srv, s, projectID, tid("sched-ceil-err-owner"))

	t.Run("lookup fault", func(t *testing.T) {
		uat := NewScopedUserIdentityWithCeiling(owner, projectID, []string{"agent:create"}, "uat-lookup-fault",
			permissions.FrozenPermissionCeiling{Version: permissions.CeilingVersionV1, PermissionIDs: []string{"agent.create"}})
		fault := &storeFaultSwitch{}
		fault.Arm()
		hook := &hubstorefakes.HookStore{
			Store: s,
			Fault: fault,
			OnGetUserAccessToken: func(context.Context, string) (*store.UserAccessToken, error) {
				return nil, errors.New("injected access token lookup fault")
			},
		}
		srv.setTestAuthzStore(hook)
		defer func() { srv.setTestAuthzStore(s) }()
		_, ok, rec := fireRevisionCeiling(srv, uat, projectID)
		assert.False(t, ok)
		assert.Equal(t, http.StatusInternalServerError, rec.Code)
	})

	t.Run("unknown ceiling version", func(t *testing.T) {
		uat := NewScopedUserIdentityWithCeiling(owner, projectID, []string{"agent:create"}, "",
			permissions.FrozenPermissionCeiling{Version: 99, PermissionIDs: []string{"agent.create"}})
		_, ok, rec := fireRevisionCeiling(srv, uat, projectID)
		assert.False(t, ok)
		assert.Equal(t, http.StatusForbidden, rec.Code)
		assert.Contains(t, rec.Body.String(), string(DeniedByDelegationCeiling))
	})

	t.Run("identity kind not accepted", func(t *testing.T) {
		fed := &federatedTestIdentity{id: tid("sched-ceil-fed"), email: "fed@example.com", role: "member"}
		_, ok, rec := fireRevisionCeiling(srv, fed, projectID)
		assert.False(t, ok)
		assert.Equal(t, http.StatusForbidden, rec.Code)
		assert.Contains(t, rec.Body.String(), "cannot authorize scheduled work")
	})

	t.Run("session", func(t *testing.T) {
		c, ok, _ := fireRevisionCeiling(srv, owner, projectID)
		assert.True(t, ok)
		assert.Equal(t, store.EffectCeiling{Kind: store.EffectCeilingPrincipal}, c)
	})
}

// A ceiling denial is logged with the authoring action: create on the
// create paths, update on an edit or resume.
func TestSchedCeilingDenialLogsAuthoringAction(t *testing.T) {
	srv, _, projectID := setupScheduleTest(t)
	capture := &capturingHandler{}
	restoreLog := slog.Default()
	slog.SetDefault(slog.New(capture))
	t.Cleanup(func() { slog.SetDefault(restoreLog) })

	fed := &federatedTestIdentity{id: tid("sched-ceil-log-fed"), email: "fed@example.com", role: "member"}
	for _, action := range []Action{ActionCreate, ActionUpdate} {
		capture.mu.Lock()
		capture.records = nil
		capture.mu.Unlock()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/projects/"+projectID+"/schedules", nil)
		req = req.WithContext(contextWithIdentity(req.Context(), fed))
		rec := httptest.NewRecorder()
		_, ok := srv.revisionAuthorityCeiling(rec, req, projectID, action)
		require.False(t, ok)
		require.Equal(t, http.StatusForbidden, rec.Code)
		logRec, found := findRecord(capture.all(), "authorization denied")
		require.True(t, found, "expected a denial log line")
		assert.Equal(t, string(action), fmt.Sprint(recordAttrs(logRec)["action"]))
	}
}

// messageWriteCredential is a credential whose authority cannot be recorded
// on a schedule revision, and the response text that names why.
type messageWriteCredential struct {
	name     string
	identity Identity
	cause    string
}

// unrecordableMessageWriteCredentials returns, for the setupScheduleTest
// project, every credential fixture whose ceiling cannot be recorded, each
// admitted far enough to reach the revision ceiling on a message write:
//   - a federated user holding the project owner role;
//   - an agent whose row is not stored (an orphaned chain);
//   - the seeded author agent with no active delegation edge after the edge
//     backfill completed (the chain has no recorded provenance);
//   - a local development user other than the recognized one.
func unrecordableMessageWriteCredentials(t *testing.T, srv *Server, s store.Store, projectID string) []messageWriteCredential {
	t.Helper()
	ctx := context.Background()
	fedUserID := tid("sched-msg-unrec-fed")
	fed := &federatedTestIdentity{id: fedUserID, email: "fedunrec@example.com", displayName: "Fed", role: "member"}
	require.NoError(t, s.CreateUser(ctx, &store.User{ID: fedUserID, Email: fed.Email(), DisplayName: fed.DisplayName(), Role: "member", Status: "active"}))
	require.NoError(t, srv.createProjectOwnerRoleBinding(ctx, projectID, fedUserID))

	orphan := &agentIdentityWrapper{&AgentTokenClaims{
		Claims:    jwt.Claims{Subject: tid("sched-msg-unrec-unstored-agent")},
		ProjectID: projectID,
		Scopes:    []AgentTokenScope{ScopeProjectRead, ScopeAgentCreate},
	}}

	markEdgeBackfillComplete(t, s)
	agent := authzHelperAgent(projectID, ScopeProjectRead, ScopeAgentCreate)

	devID := tid("sched-msg-unrec-dev")
	require.NoError(t, s.CreateUser(ctx, &store.User{ID: devID, Email: "devunrec@example.com", DisplayName: "Dev", Role: "member", Status: "active"}))
	require.NoError(t, srv.createProjectOwnerRoleBinding(ctx, projectID, devID))
	dev := &DevUser{id: devID, email: "devunrec@example.com", displayName: "Dev"}

	return []messageWriteCredential{
		{name: "federated user", identity: fed, cause: "cannot authorize scheduled work"},
		{name: "agent whose row is not stored", identity: orphan, cause: "delegation record is missing or inconsistent"},
		{name: "agent without recorded provenance", identity: agent, cause: "delegation record is missing or inconsistent"},
		{name: "unrecognized local development user", identity: dev, cause: "cannot authorize scheduled work"},
	}
}

// holdScheduleFor records an agent identity as the current initiator of
// schedule id, so an agent caller reaches the checks that follow the
// row decision. A user identity leaves the row as it is.
func holdScheduleFor(t *testing.T, s store.Store, id string, identity Identity) {
	t.Helper()
	if identity.Type() != "agent" {
		return
	}
	ctx := context.Background()
	sc, err := s.GetSchedule(ctx, id)
	require.NoError(t, err)
	attr := sc.InitiatorAttribution
	attr.InitiatorPrincipalKind = store.DelegationPrincipalAgent
	attr.InitiatorPrincipalID = identity.ID()
	attr.InitiatorCredentialKind = store.InitiatorCredentialKindAgent
	attr.InitiatorCredentialID = ""
	attr.InitiatorCredentialSnapshot = ""
	attr.AttributionVersion = 1
	require.NoError(t, s.UpdateSchedule(ctx, sc, store.ScheduleFieldMask{}, sc.AuthorizationRevision, sc.AuthorizationRevision != 0, &attr))
}

// A message event or schedule write by a credential whose authority cannot
// be recorded is refused with the same 403 as a dispatch_agent write, and
// writes nothing: no event or schedule row on create, and no attribution,
// ceiling, revision or status change on PATCH or resume.
func TestMessageScheduleWriteDeniedWhenCeilingUnrecordable(t *testing.T) {
	srv, s, projectID := setupScheduleTest(t)
	ctx := context.Background()
	owner := setupScopedDispatchAgentOwner(t, srv, s, projectID, tid("sched-msg-unrec-owner"))
	creds := unrecordableMessageWriteCredentials(t, srv, s, projectID)

	assertCeilingDenial := func(t *testing.T, c messageWriteCredential, rec *httptest.ResponseRecorder) {
		t.Helper()
		require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), string(DeniedByDelegationCeiling))
		assert.Contains(t, rec.Body.String(), c.cause)
	}
	assertWriteDenial := func(t *testing.T, c messageWriteCredential, rec *httptest.ResponseRecorder) {
		t.Helper()
		if c.name == "agent whose row is not stored" {
			// With strict target resolution (ptone/scion#8588), an unstored
			// agent is already refused by live message authorization before
			// reaching revisionAuthorityCeiling.
			require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
			assert.Contains(t, rec.Body.String(), "not authorized to message this agent")
			return
		}
		assertCeilingDenial(t, c, rec)
	}
	// Seed a live target in projectID so scheduled-message authoring admits
	// each credential and the refusal comes from the revision ceiling alone.
	const unrecTarget = "unrec-ghost-target"
	require.NoError(t, s.CreateAgent(ctx, &store.Agent{
		ID:          tid("unrec-ghost-target"),
		Slug:        unrecTarget,
		Name:        unrecTarget,
		ProjectID:   projectID,
		Phase:       "running",
		MessageMode: store.MessageModeProject,
	}))
	createUnrecTargetSchedule := func(t *testing.T, name string) string {
		t.Helper()
		rec := doAuthoredScheduleRequest(t, srv, owner, projectID, "", http.MethodPost,
			CreateScheduleRequest{Name: name, CronExpr: "0 * * * *", EventType: "message", AgentName: unrecTarget, Message: "ping"})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		var created store.Schedule
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&created))
		return created.ID
	}
	countEvents := func(t *testing.T) int {
		t.Helper()
		res, err := s.ListScheduledEvents(ctx, store.ScheduledEventFilter{ProjectID: projectID}, store.ListOptions{})
		require.NoError(t, err)
		return len(res.Items)
	}
	countSchedules := func(t *testing.T) int {
		t.Helper()
		res, err := s.ListSchedules(ctx, store.ScheduleFilter{ProjectID: projectID}, store.ListOptions{})
		require.NoError(t, err)
		return len(res.Items)
	}

	for i, c := range creds {
		suffix := fmt.Sprintf("-%d", i)
		t.Run(c.name, func(t *testing.T) {
			t.Run("create event", func(t *testing.T) {
				before := countEvents(t)
				rec := doAuthoredEventRequest(t, srv, c.identity, projectID,
					CreateScheduledEventRequest{EventType: "message", FireIn: "30m", AgentName: unrecTarget, Message: "hi"})
				assertWriteDenial(t, c, rec)
				assert.Equal(t, before, countEvents(t), "no event is stored")
			})

			t.Run("create schedule", func(t *testing.T) {
				before := countSchedules(t)
				rec := doAuthoredScheduleRequest(t, srv, c.identity, projectID, "", http.MethodPost,
					CreateScheduleRequest{Name: "unrec-msg" + suffix, CronExpr: "0 * * * *", EventType: "message", AgentName: unrecTarget, Message: "hi"})
				assertWriteDenial(t, c, rec)
				assert.Equal(t, before, countSchedules(t), "no schedule is stored")
			})

			t.Run("PATCH", func(t *testing.T) {
				id := createUnrecTargetSchedule(t, "unrec-msg-patch"+suffix)
				holdScheduleFor(t, s, id, c.identity)
				before, err := s.GetSchedule(ctx, id)
				require.NoError(t, err)
				rec := doAuthoredScheduleRequest(t, srv, c.identity, projectID, id, http.MethodPatch,
					UpdateScheduleRequest{CronExpr: "30 * * * *"})
				if c.identity.Type() == "agent" {
					// Agent callers do not edit schedule definitions.
					require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
					assert.JSONEq(t, agentScopeForbiddenBody, rec.Body.String())
				} else {
					assertCeilingDenial(t, c, rec)
				}
				after, err := s.GetSchedule(ctx, id)
				require.NoError(t, err)
				assert.Equal(t, before.CronExpr, after.CronExpr)
				assert.Equal(t, before.InitiatorAttribution, after.InitiatorAttribution)
				assert.Equal(t, before.AuthorityCeiling, after.AuthorityCeiling)
			})

			t.Run("resume", func(t *testing.T) {
				id := createUnrecTargetSchedule(t, "unrec-msg-resume"+suffix)
				pauseSchedule(t, srv, owner, projectID, id)
				holdScheduleFor(t, s, id, c.identity)
				before := loadScheduleRevision(t, s, id)
				rec := doAuthoredScheduleRequest(t, srv, c.identity, projectID, id+"/resume", http.MethodPost, nil)
				assertWriteDenial(t, c, rec)
				assert.Equal(t, before, loadScheduleRevision(t, s, id))
				sc, err := s.GetSchedule(ctx, id)
				require.NoError(t, err)
				assert.Equal(t, store.ScheduleStatusPaused, sc.Status)
			})
		})
	}
}

// A recurring fire copies the schedule's ceiling onto the materialized
// event together with its attribution.
func TestExecuteScheduleCopiesAuthorityCeiling(t *testing.T) {
	srv, s, projectID := setupScheduleTest(t)
	owner := setupScopedDispatchAgentOwner(t, srv, s, projectID, tid("sched-copy-owner"))
	id := createOwnerSchedule(t, srv, owner, projectID, "copy-ceiling", "message")
	sc, err := s.GetSchedule(context.Background(), id)
	require.NoError(t, err)
	sc.AuthorityCeiling = store.EffectCeiling{Kind: store.EffectCeilingBounded, Version: permissions.CeilingVersionV1, PermissionIDs: []string{"agent.create"}}

	srv.executeSchedule(context.Background(), *sc, sc.CreatedAt)
	srv.scheduledDetachedFires.wg.Wait()

	res, err := s.ListScheduledEvents(context.Background(), store.ScheduledEventFilter{ProjectID: projectID, ScheduleID: id}, store.ListOptions{})
	require.NoError(t, err)
	require.Len(t, res.Items, 1)
	assert.Equal(t, sc.AuthorityCeiling.Kind, res.Items[0].AuthorityCeiling.Kind)
	assert.Equal(t, sc.AuthorityCeiling.PermissionIDs, res.Items[0].AuthorityCeiling.PermissionIDs)
	assert.Equal(t, sc.InitiatorAttribution, res.Items[0].InitiatorAttribution)
}
