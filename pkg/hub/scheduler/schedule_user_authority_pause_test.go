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
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtest"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtestutil"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// userAuthoritySchedule returns a due schedule whose recorded authority is
// userID (a session revision, revision 1). CreatedBy is userID too, unless
// a test changes it.
func userAuthoritySchedule(name, projectID, userID, status string) *store.Schedule {
	due := time.Now().Add(-time.Minute).UTC()
	return &store.Schedule{
		ID:        hubtestutil.TID("user-pause-" + name),
		ProjectID: projectID,
		Name:      name,
		CronExpr:  "0 9 * * *",
		EventType: "message",
		Payload:   `{"agentName":"all","message":"hi"}`,
		Status:    status,
		NextRunAt: &due,
		CreatedBy: userID,
		InitiatorAttribution: store.InitiatorAttribution{
			InitiatorPrincipalKind:  store.DelegationPrincipalUser,
			InitiatorPrincipalID:    userID,
			InitiatorCredentialKind: store.InitiatorCredentialKindSession,
			AttributionVersion:      1,
			AuthorizationRevision:   1,
		},
		AuthorityCeiling: store.EffectCeiling{
			Kind: store.EffectCeilingPrincipal,
		},
	}
}

// A schedule resumed (re-attributed) after the user delete listed it is not
// paused: the pause is conditioned on the revision it read.
func TestScheduleUserAuthorityPause_ConcurrentResumeNotRepaused(t *testing.T) {
	var once sync.Once
	var hookMu sync.Mutex
	var hook func(ctx context.Context)

	f := setupScheduleTest(t, hubtest.WithStoreFault(func(h *hubstorefakes.HookStore) {
		h.OnListSchedules = func(ctx context.Context, filter store.ScheduleFilter, opts store.ListOptions) (*store.ListResult[store.Schedule], error) {
			res, err := h.Store.ListSchedules(ctx, filter, opts)
			if err == nil && !filter.AuthorityPrincipal.IsZero() {
				hookMu.Lock()
				fn := hook
				hookMu.Unlock()
				if fn != nil {
					once.Do(func() { fn(ctx) })
				}
			}
			return res, err
		}
	}))
	ctx := context.Background()

	dave := &store.User{
		ID:          hubtestutil.TID("user-pause-race"),
		Email:       "user-pause-race@test.com",
		DisplayName: "User Pause Race",
		Role:        store.UserRoleMember,
		Status:      "active",
		Created:     time.Now().UTC(),
	}
	require.NoError(t, f.store.CreateUser(ctx, dave))

	raced := userAuthoritySchedule("race", f.projectID, dave.ID, store.ScheduleStatusActive)
	plain := userAuthoritySchedule("race-plain", f.projectID, dave.ID, store.ScheduleStatusActive)
	require.NoError(t, f.store.CreateSchedule(ctx, raced))
	require.NoError(t, f.store.CreateSchedule(ctx, plain))

	hookMu.Lock()
	hook = func(ctx context.Context) {
		fresh := mustGetSchedule(t, f.store, raced.ID)
		attr := store.InitiatorAttribution{
			InitiatorPrincipalKind:  store.DelegationPrincipalUser,
			InitiatorPrincipalID:    f.admin.ID(),
			InitiatorCredentialKind: store.InitiatorCredentialKindSession,
			AttributionVersion:      1,
			AuthorizationRevision:   2,
		}
		fresh.AuthorityCeiling = store.EffectCeiling{Kind: store.EffectCeilingPrincipal}
		require.NoError(t, f.store.UpdateSchedule(ctx, fresh, store.ScheduleFieldMask{}, 1, true, &attr))
	}
	hookMu.Unlock()

	f.svc.PauseSchedulesAuthoredByUser(ctx, dave.ID)

	got := mustGetSchedule(t, f.store, raced.ID)
	assert.Equal(t, store.ScheduleStatusActive, got.Status, "the resumed schedule is not paused")
	assert.Empty(t, got.StatusReason)
	assert.Equal(t, 2, got.AuthorizationRevision)
	assert.Equal(t, f.admin.ID(), got.InitiatorPrincipalID)

	gotPlain := mustGetSchedule(t, f.store, plain.ID)
	assert.Equal(t, store.ScheduleStatusPaused, gotPlain.Status, gotPlain.Name)
	assert.Equal(t, store.ScheduleStatusReasonCreatorDeleted, gotPlain.StatusReason, gotPlain.Name)
	assert.Equal(t, 1, gotPlain.AuthorizationRevision, "%s: a system pause does not re-record authority", gotPlain.Name)
}
