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

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authzkernel"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtestutil"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A project-scoped UAT with scheduled_event:create and the event type's
// agent selector authors a schedule or a one-shot event of either type,
// and each row records the token's attribution and its bounded ceiling with
// the project boundary. scheduled_event.create is eligible for a project
// boundary.
func TestSchedUATAuthoringRecordsTokenCeiling(t *testing.T) {
	f := setupScheduleTest(t)
	owner := setupScopedDispatchAgentOwner(t, f.store, f.projectID, hubtestutil.TID("sched-uat-boundary-owner"))
	projBnd := principal.TokenBoundary{Kind: principal.BoundaryKindProject, ProjectID: f.projectID}
	uat := scheduleTestUAT(t, owner, projBnd, "scheduled_event:create", "agent:create", "agent:message")
	want := uat.Ceiling()
	assertRecorded := func(t *testing.T, label string, attr store.InitiatorAttribution, c store.EffectCeiling) {
		t.Helper()
		assert.Equal(t, store.InitiatorCredentialKindUAT, attr.InitiatorCredentialKind, label)
		assert.Equal(t, owner.ID(), attr.InitiatorPrincipalID, label)
		assert.Equal(t, store.EffectCeilingBounded, c.Kind, label)
		assert.Equal(t, want.PermissionIDs, c.PermissionIDs, label)
		assert.Equal(t, string(principal.BoundaryKindProject), c.BoundaryKind, label)
		assert.Equal(t, f.projectID, c.BoundaryProjectID, label)
	}

	schedules := []CreateScheduleRequest{
		{Name: "uat-dispatch", CronExpr: "0 * * * *", EventType: "dispatch_agent", AgentName: "uat-worker"},
		{Name: "uat-message", CronExpr: "0 * * * *", EventType: "message", AgentName: testScheduleAuthorAgentSlug, Message: "hi"},
	}
	for _, req := range schedules {
		rec := f.doSchedule(t, uat, http.MethodPost, "", req)
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		res, err := f.store.ListSchedules(context.Background(), store.ScheduleFilter{ProjectID: f.projectID, Name: req.Name}, store.ListOptions{})
		require.NoError(t, err)
		require.Len(t, res.Items, 1, req.Name)
		assertRecorded(t, req.Name, res.Items[0].InitiatorAttribution, res.Items[0].AuthorityCeiling)
	}

	rec := f.doEvent(t, uat, http.MethodPost, "",
		CreateScheduledEventRequest{EventType: "dispatch_agent", FireIn: "1h", AgentName: "uat-one-shot"})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var evt store.ScheduledEvent
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&evt))
	stored, err := f.store.GetScheduledEvent(context.Background(), evt.ID)
	require.NoError(t, err)
	assertRecorded(t, "one-shot dispatch_agent event", stored.InitiatorAttribution, stored.AuthorityCeiling)

	allowed, reason := f.deps.decideFn(context.Background(), uat,
		authzkernel.Resource{Type: "scheduled_event", ParentType: "project", ParentID: f.projectID},
		authzkernel.ActionCreate, "scheduled_event.create")
	assert.True(t, allowed, reason)
}

// A session-authored edit that changes what a future dispatch does records
// the editor's principal ceiling and session attribution, and bumps the
// revision: converting a message schedule to dispatch_agent, and
// re-targeting a dispatch_agent schedule authored by another principal.
func TestSchedSessionReauthoringRecordsCeiling(t *testing.T) {
	f := setupScheduleTest(t)
	owner := setupScopedDispatchAgentOwner(t, f.store, f.projectID, hubtestutil.TID("sched-session-reauth-owner"))

	t.Run("convert message schedule to dispatch_agent", func(t *testing.T) {
		author := f.authorAgentIdentity(principal.ScopeProjectRead, principal.ScopeAgentCreate)
		id := createOwnerSchedule(t, f, author, "session-convert", "message")
		before := loadScheduleRevision(t, f.store, id)
		require.Equal(t, store.EffectCeilingBounded, before.Ceiling.Kind)

		rec := f.doSchedule(t, owner, http.MethodPatch, id,
			UpdateScheduleRequest{EventType: "dispatch_agent", Payload: `{"agentName":"worker-c"}`})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		after := loadScheduleRevision(t, f.store, id)
		assert.Equal(t, store.EffectCeiling{Kind: store.EffectCeilingPrincipal}, after.Ceiling)
		assert.Equal(t, store.InitiatorCredentialKindSession, after.Attribution.InitiatorCredentialKind)
		assert.Equal(t, owner.ID(), after.Attribution.InitiatorPrincipalID)
		assert.Equal(t, before.Attribution.AuthorizationRevision+1, after.Attribution.AuthorizationRevision)
	})

	t.Run("re-target a dispatch_agent schedule", func(t *testing.T) {
		author := f.authorAgentIdentity(principal.ScopeProjectRead, principal.ScopeAgentCreate)
		id := createOwnerSchedule(t, f, author, "session-retarget", "dispatch_agent")
		before := loadScheduleRevision(t, f.store, id)
		require.Equal(t, store.EffectCeilingBounded, before.Ceiling.Kind)

		rec := f.doSchedule(t, owner, http.MethodPatch, id,
			UpdateScheduleRequest{Payload: `{"agentName":"worker-b"}`})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		after := loadScheduleRevision(t, f.store, id)
		assert.Equal(t, store.EffectCeiling{Kind: store.EffectCeilingPrincipal}, after.Ceiling)
		assert.Equal(t, store.InitiatorCredentialKindSession, after.Attribution.InitiatorCredentialKind)
		assert.Equal(t, owner.ID(), after.Attribution.InitiatorPrincipalID)
		assert.Equal(t, before.Attribution.AuthorizationRevision+1, after.Attribution.AuthorizationRevision)
	})
}
