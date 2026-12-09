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
	"net/http"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The revision ceiling of a scoped UAT is the token's frozen ceiling, with
// its project boundary. revisionAuthorityCeiling is called directly here;
// recording through the routes is covered by
// TestSchedUATAuthoringRecordsTokenCeiling and, for real tokens, by
// TestScheduleAuthoringToken_RequiresCreateSelector.
func TestSchedUATRevisionCeilingIsTokenCeiling(t *testing.T) {
	srv, s, projectID := setupScheduleTest(t)
	owner := setupScopedDispatchAgentOwner(t, srv, s, projectID, tid("sched-uat-ceiling-owner"))
	uat := NewScopedUserIdentity(owner, projectID, []string{"scheduled_event:create", "agent:create"})
	want := uat.Ceiling()

	c, ok, rec := fireRevisionCeiling(srv, uat, projectID)
	require.True(t, ok, rec.Body.String())
	assert.Equal(t, store.EffectCeilingBounded, c.Kind)
	assert.Equal(t, want.Version, c.Version)
	assert.Equal(t, want.PermissionIDs, c.PermissionIDs)
	assert.Equal(t, projectID, c.BoundaryProjectID)
}

// An update that changes a schedule's type to dispatch_agent is held to the
// ceiling rule: a credential whose ceiling cannot be recorded is refused
// with 403 and nothing changes. The same credential's change to the message
// schedule is refused the same way.
func TestScheduleTypeChangeToDispatchAgentUsesDispatchRule(t *testing.T) {
	srv, s, projectID := setupScheduleTest(t)
	owner := setupScopedDispatchAgentOwner(t, srv, s, projectID, tid("sched-typechange-owner"))
	rec := doAuthoredScheduleRequest(t, srv, owner, projectID, "", http.MethodPost,
		CreateScheduleRequest{Name: "type-change", CronExpr: "0 * * * *", EventType: "message", AgentName: "worker", Message: "hi"})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var created store.Schedule
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&created))
	before, err := s.GetSchedule(context.Background(), created.ID)
	require.NoError(t, err)

	// A local development user other than the recognized one, holding the
	// project owner role: it may create agents, but its ceiling cannot be
	// recorded as an authority source. Agent callers do not edit schedule
	// definitions, so the PATCH caller is a user.
	devID := tid("sched-typechange-dev")
	require.NoError(t, s.CreateUser(context.Background(), &store.User{
		ID: devID, Email: "devtypechange@example.com", DisplayName: "Dev", Role: "member", Status: "active",
	}))
	require.NoError(t, srv.createProjectOwnerRoleBinding(context.Background(), projectID, devID))
	unrecordable := &DevUser{id: devID, email: "devtypechange@example.com", displayName: "Dev"}

	rec = doAuthoredScheduleRequest(t, srv, unrecordable, projectID, created.ID, http.MethodPatch,
		UpdateScheduleRequest{EventType: "dispatch_agent", Payload: `{"agentName":"ghost-worker"}`})
	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), string(DeniedByDelegationCeiling))
	assert.Contains(t, rec.Body.String(), "cannot authorize scheduled work")
	after, err := s.GetSchedule(context.Background(), created.ID)
	require.NoError(t, err)
	assert.Equal(t, "message", after.EventType)
	assert.Equal(t, before.InitiatorAttribution, after.InitiatorAttribution)
	assert.Equal(t, before.AuthorityCeiling, after.AuthorityCeiling)

	// The same credential re-targeting the message schedule is refused too.
	rec = doAuthoredScheduleRequest(t, srv, unrecordable, projectID, created.ID, http.MethodPatch,
		UpdateScheduleRequest{Payload: `{"agentName":"all","message":"hi"}`})
	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), string(DeniedByDelegationCeiling))
	assert.Contains(t, rec.Body.String(), "cannot authorize scheduled work")
	after, err = s.GetSchedule(context.Background(), created.ID)
	require.NoError(t, err)
	assert.Equal(t, before.Payload, after.Payload)
	assert.Equal(t, before.InitiatorAttribution, after.InitiatorAttribution)
	assert.Equal(t, before.AuthorityCeiling, after.AuthorityCeiling)
}
