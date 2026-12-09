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
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtest"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtestutil"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type testSessionCredKey struct{}

func withInteractiveSession(ctx context.Context) context.Context {
	return context.WithValue(ctx, testSessionCredKey{}, true)
}

func enableSessionCredentialGate(d *fakeDeps) {
	d.sessionCredAllowedFn = func(ctx context.Context) bool {
		v, _ := ctx.Value(testSessionCredKey{}).(bool)
		return v
	}
}

func createTestUserWithProjectRole(t testing.TB, st store.Store, id, email, projectID, roleName string) {
	t.Helper()
	ctx := context.Background()
	u := &store.User{
		ID:          id,
		Email:       email,
		DisplayName: email,
		Role:        store.UserRoleMember,
		Status:      "active",
		Created:     time.Now().UTC(),
	}
	require.NoError(t, st.CreateUser(ctx, u))
	ensureSchedulerHubMember(t, st, id)
	rd, err := st.GetRoleDefinitionByName(ctx, roleName, store.RoleScopeProject)
	require.NoError(t, err)
	_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: rd.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      id,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          projectID,
		CreatedBy:        "test",
	})
	require.NoError(t, err)
}

// doScheduleSessionRequest calls HandleSchedules as identity with an
// interactive session credential.
func doScheduleSessionRequest(t *testing.T, f *scheduleTestFixture, identity principal.Identity, method, schedulePath string) *httptest.ResponseRecorder {
	t.Helper()
	target := "/api/v1/projects/" + f.projectID + "/schedules/" + schedulePath
	req := f.deps.env.Request(method, target, nil, identity)
	req = req.WithContext(withInteractiveSession(req.Context()))
	return hubtest.Serve(t, newSchedulerTestHandler(f.svc), req)
}

// TestSchedule_CreatorMayPauseAndDelete: a project member, who holds
// neither scheduled_event.update nor scheduled_event.delete, may pause and
// delete a schedule they created, and no one else's; resume and edit stay
// refused.
func TestSchedule_CreatorMayPauseAndDelete(t *testing.T) {
	f := setupScheduleTest(t)
	enableSessionCredentialGate(f.deps)
	ctx := context.Background()

	memberID := hubtestutil.TID("sched-creator-member")
	createTestUserWithProjectRole(t, f.store, memberID, "schedcreator@test.com", f.projectID, store.ProjectRoleMember)
	member := principal.NewAuthenticatedUser(memberID, "schedcreator@test.com", "Creator", "member", "web")
	otherID := hubtestutil.TID("sched-creator-other")
	createTestUserWithProjectRole(t, f.store, otherID, "schedother@test.com", f.projectID, store.ProjectRoleMember)

	mk := func(name, createdBy, authorizedBy string) *store.Schedule {
		next := time.Now().Add(time.Hour).UTC()
		sc := &store.Schedule{
			ID: hubtestutil.TID("sched-creator-" + name), ProjectID: f.projectID, Name: name, CronExpr: "0 * * * *",
			EventType: "message", Payload: `{"agentName":"all","message":"hi"}`,
			Status: store.ScheduleStatusActive, NextRunAt: &next, CreatedBy: createdBy,
			InitiatorAttribution: store.InitiatorAttribution{
				InitiatorPrincipalKind: member.Type(), InitiatorPrincipalID: authorizedBy,
				InitiatorCredentialKind: store.InitiatorCredentialKindSession,
				AttributionVersion:      1, AuthorizationRevision: 1,
			},
		}
		require.NoError(t, f.store.CreateSchedule(ctx, sc))
		return sc
	}
	own := mk("own", memberID, memberID)
	ownDel := mk("own-delete", memberID, memberID)
	others := mk("others", otherID, otherID)
	// Created by the member, then re-authorized (edited or resumed) by
	// someone else: it now runs under that principal.
	reattributed := mk("reattributed", memberID, otherID)

	// Someone else's schedule: still refused.
	assert.Equal(t, http.StatusForbidden, doScheduleSessionRequest(t, f, member, http.MethodPost, others.ID+"/pause").Code)
	assert.Equal(t, http.StatusForbidden, doScheduleSessionRequest(t, f, member, http.MethodPost, reattributed.ID+"/pause").Code)
	assert.Equal(t, http.StatusForbidden, doScheduleSessionRequest(t, f, member, http.MethodDelete, reattributed.ID).Code)
	assert.Equal(t, http.StatusForbidden, doScheduleSessionRequest(t, f, member, http.MethodDelete, others.ID).Code)

	// Their own: pause and delete succeed.
	rec := doScheduleSessionRequest(t, f, member, http.MethodPost, own.ID+"/pause")
	assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	got, err := f.store.GetSchedule(ctx, own.ID)
	require.NoError(t, err)
	assert.Equal(t, store.ScheduleStatusPaused, got.Status)

	rec = doScheduleSessionRequest(t, f, member, http.MethodDelete, ownDel.ID)
	assert.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
	_, err = f.store.GetSchedule(ctx, ownDel.ID)
	assert.ErrorIs(t, err, store.ErrNotFound)

	// Resume re-arms future work: not covered by creator ownership.
	rec = doScheduleSessionRequest(t, f, member, http.MethodPost, own.ID+"/resume")
	assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())

	// A non-session credential does not get the creator path.
	otherUser := principal.NewAuthenticatedUser(otherID, "schedother@test.com", "Other", "member", "api")
	rec = f.doSchedule(t, otherUser, http.MethodPost, others.ID+"/pause", nil)
	assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())

	// A creator who no longer holds scheduled_event.read on the project
	// (e.g. membership revoked) cannot use the creator pause/delete path.
	formerID := hubtestutil.TID("sched-creator-former")
	require.NoError(t, f.store.CreateUser(ctx, &store.User{
		ID: formerID, Email: "schedformer@test.com", DisplayName: "Former", Role: "member", Status: "active",
	}))
	former := principal.NewAuthenticatedUser(formerID, "schedformer@test.com", "Former", "member", "web")
	formerOwn := mk("former-own", formerID, formerID)
	assert.Equal(t, http.StatusForbidden, doScheduleSessionRequest(t, f, former, http.MethodPost, formerOwn.ID+"/pause").Code)
	assert.Equal(t, http.StatusForbidden, doScheduleSessionRequest(t, f, former, http.MethodDelete, formerOwn.ID).Code)
	got, err = f.store.GetSchedule(ctx, formerOwn.ID)
	require.NoError(t, err)
	assert.Equal(t, store.ScheduleStatusActive, got.Status)
}

// TestSchedule_CreatorStopRefusedWhenReauthorizedMeanwhile: when an owner
// re-authorizes a schedule after the creator check, before the handler
// reloads it or after, the creator's pause or delete is refused with 409
// and the schedule, now running under the owner, is left unchanged.
func TestSchedule_CreatorStopRefusedWhenReauthorizedMeanwhile(t *testing.T) {
	for _, tc := range []struct {
		name, method, suffix string
		onRead               int
	}{
		{"delete after the check", http.MethodDelete, "", 1},
		{"pause after the check", http.MethodPost, "/pause", 1},
		{"delete after the reload", http.MethodDelete, "", 2},
		{"pause after the reload", http.MethodPost, "/pause", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var (
				hook    *hubstorefakes.HookStore
				schedID string
				ownerID = hubtestutil.TID("sched-race-owner")
				reads   int
			)
			f := setupScheduleTest(t, hubtest.WithStoreFault(func(h *hubstorefakes.HookStore) {
				h.Fault = &hubtestutil.StoreFaultSwitch{}
				hook = h
				h.OnGetSchedule = func(ctx context.Context, id string) (*store.Schedule, error) {
					sc, err := h.Store.GetSchedule(ctx, id)
					if err != nil || id != schedID {
						return sc, err
					}
					reads++
					if reads == tc.onRead {
						next := *sc
						attr := sc.InitiatorAttribution
						attr.InitiatorPrincipalID = ownerID
						attr.AuthorizationRevision = sc.AuthorizationRevision + 1
						require.NoError(t, h.UpdateSchedule(ctx, &next, store.ScheduleFieldMask{Status: true},
							sc.AuthorizationRevision, true, &attr))
					}
					return sc, nil
				}
			}))
			enableSessionCredentialGate(f.deps)
			ctx := context.Background()

			memberID := hubtestutil.TID("sched-race-member")
			createTestUserWithProjectRole(t, f.store, memberID, "schedrace@test.com", f.projectID, store.ProjectRoleMember)
			member := principal.NewAuthenticatedUser(memberID, "schedrace@test.com", "Creator", "member", "web")

			next := time.Now().Add(time.Hour).UTC()
			sc := &store.Schedule{
				ID: hubtestutil.TID("sched-race-" + strings.ReplaceAll(tc.name, " ", "-")), ProjectID: f.projectID,
				Name: strings.ReplaceAll(tc.name, " ", "-"), CronExpr: "0 * * * *",
				EventType: "message", Payload: `{"agentName":"all","message":"hi"}`,
				Status: store.ScheduleStatusActive, NextRunAt: &next, CreatedBy: memberID,
				InitiatorAttribution: store.InitiatorAttribution{
					InitiatorPrincipalKind: member.Type(), InitiatorPrincipalID: memberID,
					InitiatorCredentialKind: store.InitiatorCredentialKindSession,
					AttributionVersion:      1, AuthorizationRevision: 1,
				},
			}
			require.NoError(t, f.store.CreateSchedule(ctx, sc))

			schedID = sc.ID
			hook.Fault.Arm()

			rec := doScheduleSessionRequest(t, f, member, tc.method, sc.ID+tc.suffix)
			assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
			assert.Equal(t, 2, reads, "the creator check and the handler each read the schedule once")

			got, err := hook.Store.GetSchedule(ctx, sc.ID)
			require.NoError(t, err, "the schedule must not be deleted")
			assert.Equal(t, store.ScheduleStatusActive, got.Status, "the schedule must not be paused")
			assert.Equal(t, ownerID, got.InitiatorPrincipalID)
		})
	}
}
