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

package entadapter

import (
	"context"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestEnforceDeletionHoldSurvival_StateMachineTable verifies the H3a
// hold-survival invariant across every transition through the store choke
// point (UpdateAgentDeletion -> EnforceDeletionHoldSurvival).
func TestEnforceDeletionHoldSurvival_StateMachineTable(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)
	futureLease := now.Add(5 * time.Minute)
	pastLease := now.Add(-5 * time.Minute)

	type tc struct {
		name              string
		startState        string
		startCode         string
		startSoftDeleted  bool
		startLease        *time.Time
		set               store.DeletionFields
		wantState         string
		wantCode          string
		wantPhase         string
		wantActivity      string
		wantErrorContains string
		wantLeaseCleared  bool
		wantFailedCleared bool
		wantRetryBumped   bool
	}

	cases := []tc{
		{
			name:              "held -> none without HoldExit stays held (retained purge release)",
			startState:        store.DeletionStateHeld,
			startCode:         store.DeletionCodeCapturePending,
			startSoftDeleted:  true,
			set:               store.DeletionFields{State: strPtr(store.DeletionStateNone), ClearLeaseAt: true},
			wantState:         store.DeletionStateHeld,
			wantCode:          store.DeletionCodeCapturePending,
			wantPhase:         string(state.PhaseStopped),
			wantErrorContains: "pending",
			wantLeaseCleared:  true,
			wantFailedCleared: true,
		},
		{
			name:              "deleting(capture_pending) -> none without HoldExit restores held (R1)",
			startState:        store.DeletionStateDeleting,
			startCode:         store.DeletionCodeCapturePending,
			startSoftDeleted:  true,
			startLease:        timePtr(futureLease),
			set:               store.DeletionFields{State: strPtr(store.DeletionStateNone), ClearLeaseAt: true},
			wantState:         store.DeletionStateHeld,
			wantCode:          store.DeletionCodeCapturePending,
			wantPhase:         string(state.PhaseStopped),
			wantErrorContains: "pending",
			wantLeaseCleared:  true,
			wantFailedCleared: true,
		},
		{
			name:       "deleting(capture_pending) -> failed rollback drops phase=running and restores held (R2)",
			startState: store.DeletionStateDeleting,
			startCode:  store.DeletionCodeCapturePending,
			startLease: timePtr(futureLease),
			set: store.DeletionFields{
				State:    strPtr(store.DeletionStateFailed),
				Code:     strPtr(store.DeletionCodeConflict),
				Error:    strPtr("broker holds another run"),
				FailedAt: timePtr(now),
				Phase:    strPtr(string(state.PhaseRunning)),
				Activity: strPtr("working"),
			},
			wantState:         store.DeletionStateHeld,
			wantCode:          store.DeletionCodeCapturePending,
			wantPhase:         string(state.PhaseStopped),
			wantActivity:      "",
			wantErrorContains: "broker holds another run",
			wantLeaseCleared:  true,
			wantFailedCleared: true,
			wantRetryBumped:   true,
		},
		{
			name:              "deleting(capture_pending) -> finalizing without HoldExit restores held",
			startState:        store.DeletionStateDeleting,
			startCode:         store.DeletionCodeCapturePending,
			startLease:        timePtr(futureLease),
			set:               store.DeletionFields{State: strPtr(store.DeletionStateFinalizing)},
			wantState:         store.DeletionStateHeld,
			wantCode:          store.DeletionCodeCapturePending,
			wantPhase:         string(state.PhaseStopped),
			wantErrorContains: "pending",
			wantLeaseCleared:  true,
			wantFailedCleared: true,
			wantRetryBumped:   true,
		},
		{
			name:              "deleting(capture_pending) abandon (lease<=now) restores held",
			startState:        store.DeletionStateDeleting,
			startCode:         store.DeletionCodeCapturePending,
			startLease:        timePtr(futureLease),
			set:               store.DeletionFields{LeaseAt: timePtr(pastLease)},
			wantState:         store.DeletionStateHeld,
			wantCode:          store.DeletionCodeCapturePending,
			wantPhase:         string(state.PhaseStopped),
			wantErrorContains: "pending",
			wantLeaseCleared:  true,
			wantFailedCleared: true,
			wantRetryBumped:   true,
		},
		{
			name:       "held -> deleting retry claim preserves capture_pending and prior summary",
			startState: store.DeletionStateHeld,
			startCode:  store.DeletionCodeCapturePending,
			set: store.DeletionFields{
				State:     strPtr(store.DeletionStateDeleting),
				Code:      strPtr(""),
				Error:     strPtr(""),
				LeaseAt:   timePtr(futureLease),
				BumpClaim: true,
			},
			wantState:         store.DeletionStateDeleting,
			wantCode:          store.DeletionCodeCapturePending,
			wantPhase:         string(state.PhaseStopped),
			wantErrorContains: "pending",
		},
		{
			name:       "deleting(capture_pending) -> finalizing with HoldExit=completed exits hold",
			startState: store.DeletionStateDeleting,
			startCode:  store.DeletionCodeCapturePending,
			startLease: timePtr(futureLease),
			set: store.DeletionFields{
				State:    strPtr(store.DeletionStateFinalizing),
				HoldExit: store.DeletionHoldExitCompleted,
			},
			wantState: store.DeletionStateFinalizing,
			wantCode:  store.DeletionCodeCapturePending,
			wantPhase: string(state.PhaseStopped),
		},
		{
			name:       "deleting(capture_pending) -> finalizing with HoldExit=force exits hold",
			startState: store.DeletionStateDeleting,
			startCode:  store.DeletionCodeCapturePending,
			startLease: timePtr(futureLease),
			set: store.DeletionFields{
				State:    strPtr(store.DeletionStateFinalizing),
				HoldExit: store.DeletionHoldExitForce,
			},
			wantState: store.DeletionStateFinalizing,
			wantCode:  store.DeletionCodeCapturePending,
			wantPhase: string(state.PhaseStopped),
		},
		{
			name:       "held -> none with HoldExit=loss exits hold",
			startState: store.DeletionStateHeld,
			startCode:  store.DeletionCodeCapturePending,
			set: store.DeletionFields{
				State:        strPtr(store.DeletionStateNone),
				Code:         strPtr(""),
				Error:        strPtr(""),
				ClearLeaseAt: true,
				HoldExit:     store.DeletionHoldExitLoss,
			},
			wantState:        store.DeletionStateNone,
			wantCode:         "",
			wantPhase:        string(state.PhaseStopped),
			wantLeaseCleared: true,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cs := newTestCompositeStore(t)
			projID := uuid.NewString()
			require.NoError(t, cs.CreateProject(ctx, &store.Project{
				ID: projID, Name: "p-" + projID[:8], Slug: "p-" + projID[:8],
			}))
			agID := uuid.NewString()
			ag := &store.Agent{
				ID:        agID,
				Slug:      "ag-" + agID[:8],
				Name:      "ag",
				ProjectID: projID,
				Phase:     string(state.PhaseStopped),
			}
			require.NoError(t, cs.CreateAgent(ctx, ag))

			// Seed starting deletion state directly via UpdateAgentDeletion.
			seed := store.DeletionFields{
				State:   strPtr(c.startState),
				Code:    strPtr(c.startCode),
				Error:   strPtr("awaiting trajectory capture harvest (512 B pending)"),
				LeaseAt: c.startLease,
			}
			if c.startSoftDeleted {
				seed.DeletedAt = timePtr(now.Add(-24 * time.Hour))
			}
			n, err := cs.UpdateAgentDeletion(ctx, agID, store.DeletionPredicate{}, seed)
			require.NoError(t, err)
			require.Equal(t, 1, n)

			// Apply the transition under test.
			n, err = cs.UpdateAgentDeletion(ctx, agID, store.DeletionPredicate{}, c.set)
			require.NoError(t, err)
			require.Equal(t, 1, n)

			got, err := cs.GetAgent(ctx, agID)
			require.NoError(t, err)
			assert.Equal(t, c.wantState, got.DeletionState)
			assert.Equal(t, c.wantCode, got.DeletionCode)
			assert.Equal(t, c.wantPhase, got.Phase)
			assert.Equal(t, c.wantActivity, got.Activity)
			if c.wantErrorContains != "" {
				assert.Contains(t, got.DeletionError, c.wantErrorContains)
			}
			if c.wantLeaseCleared {
				assert.Nil(t, got.DeletionLeaseAt)
			}
			if c.wantFailedCleared {
				assert.Nil(t, got.DeletionFailedAt)
			}
			if c.wantRetryBumped {
				assert.GreaterOrEqual(t, got.DeletionRetryCount, 1)
				require.NotNil(t, got.DeletionNextRetryAt)
				assert.True(t, got.DeletionNextRetryAt.After(now))
			}
		})
	}
}

func TestFinalizeAgentDeletion_RefusesHeldRowWithoutHoldExit(t *testing.T) {
	ctx := context.Background()
	cs := newTestCompositeStore(t)
	projID := uuid.NewString()
	require.NoError(t, cs.CreateProject(ctx, &store.Project{
		ID: projID, Name: "p-" + projID[:8], Slug: "p-" + projID[:8],
	}))
	agID := uuid.NewString()
	require.NoError(t, cs.CreateAgent(ctx, &store.Agent{
		ID: agID, Slug: "ag-" + agID[:8], Name: "ag", ProjectID: projID, Phase: string(state.PhaseStopped),
	}))
	n, err := cs.UpdateAgentDeletion(ctx, agID, store.DeletionPredicate{}, store.DeletionFields{
		State: strPtr(store.DeletionStateHeld),
		Code:  strPtr(store.DeletionCodeCapturePending),
	})
	require.NoError(t, err)
	require.Equal(t, 1, n)

	_, err = cs.FinalizeAgentDeletion(ctx, agID, store.DeletionPredicate{}, store.DeletionFinalizeHard, store.DeletionFields{}, nil)
	require.ErrorIs(t, err, store.ErrInvalidInput)

	got, err := cs.GetAgent(ctx, agID)
	require.NoError(t, err)
	assert.Equal(t, store.DeletionStateHeld, got.DeletionState)
}

func TestListHeldDeletionAgents_IncludesCrashExpiredDeletingCapturePending(t *testing.T) {
	ctx := context.Background()
	cs := newTestCompositeStore(t)
	projID := uuid.NewString()
	require.NoError(t, cs.CreateProject(ctx, &store.Project{
		ID: projID, Name: "p-" + projID[:8], Slug: "p-" + projID[:8],
	}))
	agID := uuid.NewString()
	require.NoError(t, cs.CreateAgent(ctx, &store.Agent{
		ID: agID, Slug: "ag-" + agID[:8], Name: "ag", ProjectID: projID, Phase: string(state.PhaseStopped),
	}))
	expired := time.Now().UTC().Add(-2 * time.Minute)
	n, err := cs.UpdateAgentDeletion(ctx, agID, store.DeletionPredicate{}, store.DeletionFields{
		State:   strPtr(store.DeletionStateDeleting),
		Code:    strPtr(store.DeletionCodeCapturePending),
		LeaseAt: timePtr(expired),
	})
	require.NoError(t, err)
	require.Equal(t, 1, n)

	listed, err := cs.ListHeldDeletionAgents(ctx, time.Now().UTC(), nil, 10)
	require.NoError(t, err)
	require.Len(t, listed, 1)
	assert.Equal(t, agID, listed[0].ID)
}

func TestListHeldDeletionAgents_IncludesSoftDeletedPurgeHeldAndRespectsNextRetryAt(t *testing.T) {
	ctx := context.Background()
	cs := newTestCompositeStore(t)
	projID := uuid.NewString()
	require.NoError(t, cs.CreateProject(ctx, &store.Project{
		ID: projID, Name: "p-" + projID[:8], Slug: "p-" + projID[:8],
	}))

	now := time.Now().UTC().Truncate(time.Microsecond)
	deletedAt := now.Add(-2 * time.Hour)

	// 1. Soft-deleted purge-held agent whose backoff is ready (due in the past).
	dueID := uuid.NewString()
	require.NoError(t, cs.CreateAgent(ctx, &store.Agent{
		ID: dueID, Slug: "due-" + dueID[:8], Name: "due", ProjectID: projID, Phase: string(state.PhaseStopped),
	}))
	dueAt := now.Add(-time.Minute)
	n, err := cs.UpdateAgentDeletion(ctx, dueID, store.DeletionPredicate{}, store.DeletionFields{
		State:       strPtr(store.DeletionStateHeld),
		Code:        strPtr(store.DeletionCodeCapturePending),
		DeletedAt:   timePtr(deletedAt),
		NextRetryAt: timePtr(dueAt),
	})
	require.NoError(t, err)
	require.Equal(t, 1, n)

	// 2. Soft-deleted purge-held agent whose backoff is in the future (not due yet).
	futureID := uuid.NewString()
	require.NoError(t, cs.CreateAgent(ctx, &store.Agent{
		ID: futureID, Slug: "fut-" + futureID[:8], Name: "fut", ProjectID: projID, Phase: string(state.PhaseStopped),
	}))
	futureAt := now.Add(10 * time.Minute)
	n, err = cs.UpdateAgentDeletion(ctx, futureID, store.DeletionPredicate{}, store.DeletionFields{
		State:       strPtr(store.DeletionStateHeld),
		Code:        strPtr(store.DeletionCodeCapturePending),
		DeletedAt:   timePtr(deletedAt),
		NextRetryAt: timePtr(futureAt),
	})
	require.NoError(t, err)
	require.Equal(t, 1, n)

	// 3. Soft-deleted row with crash-expired (deleting, capture_pending) lease.
	expiredID := uuid.NewString()
	require.NoError(t, cs.CreateAgent(ctx, &store.Agent{
		ID: expiredID, Slug: "exp-" + expiredID[:8], Name: "exp", ProjectID: projID, Phase: string(state.PhaseStopped),
	}))
	expiredLease := now.Add(-2 * time.Minute)
	n, err = cs.UpdateAgentDeletion(ctx, expiredID, store.DeletionPredicate{}, store.DeletionFields{
		State:     strPtr(store.DeletionStateDeleting),
		Code:      strPtr(store.DeletionCodeCapturePending),
		DeletedAt: timePtr(deletedAt),
		LeaseAt:   timePtr(expiredLease),
	})
	require.NoError(t, err)
	require.Equal(t, 1, n)

	// With softDeleteCutoff == nil (purging disabled), soft-deleted rows are excluded.
	listedDisabled, err := cs.ListHeldDeletionAgents(ctx, now, nil, 10)
	require.NoError(t, err)
	assert.Empty(t, listedDisabled, "soft-deleted rows must be excluded when softDeleteCutoff is nil")

	// With softDeleteCutoff earlier than deletedAt (within raised retention window),
	// soft-deleted rows are excluded.
	earlierCutoff := deletedAt.Add(-time.Hour)
	listedWithinWindow, err := cs.ListHeldDeletionAgents(ctx, now, &earlierCutoff, 10)
	require.NoError(t, err)
	assert.Empty(t, listedWithinWindow, "soft-deleted rows within the retention window must be excluded")

	// With softDeleteCutoff past deletedAt, due and crash-expired soft-deleted
	// held rows are returned while future-backoff rows remain excluded.
	cutoff := now.Add(-time.Hour)
	listed, err := cs.ListHeldDeletionAgents(ctx, now, &cutoff, 10)
	require.NoError(t, err)
	gotIDs := make([]string, 0, len(listed))
	for _, a := range listed {
		gotIDs = append(gotIDs, a.ID)
	}
	assert.ElementsMatch(t, []string{dueID, expiredID}, gotIDs, "due and crash-expired soft-deleted held rows must be returned, future-backoff row excluded")

	// Once readyBefore passes futureAt, futureID is included too.
	listedLater, err := cs.ListHeldDeletionAgents(ctx, futureAt.Add(time.Second), &cutoff, 10)
	require.NoError(t, err)
	laterIDs := make([]string, 0, len(listedLater))
	for _, a := range listedLater {
		laterIDs = append(laterIDs, a.ID)
	}
	assert.ElementsMatch(t, []string{dueID, expiredID, futureID}, laterIDs)
}
