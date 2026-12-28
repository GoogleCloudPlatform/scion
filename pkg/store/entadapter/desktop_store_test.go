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

package entadapter_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
)

func TestDesktopStore_ControlCASConcurrencyCommitSyncDeleteParticipants(t *testing.T) {
	client := enttest.NewClient(t)
	st := entadapter.NewCompositeStore(client)
	ctx := context.Background()

	proj := &store.Project{
		ID:   uuid.NewString(),
		Name: "desktop-store-proj",
		Slug: "desktop-store-proj",
	}
	require.NoError(t, st.CreateProject(ctx, proj))

	// 1. Persisted RuntimeBroker with explicit empty EnabledWorkloads preserves
	// empty slice across SQLite persistence (neither agents nor desktops eligible).
	broker := &store.RuntimeBroker{
		ID:     uuid.NewString(),
		Name:   "empty-workloads-broker",
		Slug:   "empty-workloads-broker",
		Status: store.BrokerStatusOnline,
		Capabilities: &store.BrokerCapabilities{
			SupportedWorkloads: []string{store.BrokerWorkloadAgents, store.BrokerWorkloadDesktops},
			EnabledWorkloads:   []string{},
		},
	}
	require.NoError(t, st.CreateRuntimeBroker(ctx, broker))
	gotBroker, err := st.GetRuntimeBroker(ctx, broker.ID)
	require.NoError(t, err)
	require.NotNil(t, gotBroker.Capabilities)
	require.NotNil(t, gotBroker.Capabilities.EnabledWorkloads)
	assert.Empty(t, gotBroker.Capabilities.EnabledWorkloads)
	assert.False(t, gotBroker.Capabilities.WorkloadEligible(store.BrokerWorkloadAgents))
	assert.False(t, gotBroker.Capabilities.WorkloadEligible(store.BrokerWorkloadDesktops))

	// 2. Create desktops and verify ListDesktopsByProject excludes deleted rows.
	d1 := &store.Desktop{
		ID:                uuid.NewString(),
		ProjectID:         proj.ID,
		Name:              "desk-1",
		Status:            store.DesktopStatusRunning,
		BrokerID:          broker.ID,
		TargetID:          "linux:" + broker.ID,
		AllocationID:      uuid.NewString(),
		SessionGeneration: 1,
		ControlGeneration: 1,
		ControlPaused:     true,
		CreatedByID:       "owner-1",
	}
	d2 := &store.Desktop{
		ID:                uuid.NewString(),
		ProjectID:         proj.ID,
		Name:              "desk-2",
		Status:            store.DesktopStatusRunning,
		BrokerID:          broker.ID,
		TargetID:          "linux:" + broker.ID,
		AllocationID:      uuid.NewString(),
		SessionGeneration: 1,
		ControlGeneration: 1,
		ControlPaused:     true,
		CreatedByID:       "owner-1",
	}
	require.NoError(t, st.CreateDesktop(ctx, d1))
	require.NoError(t, st.CreateDesktop(ctx, d2))

	listed, err := st.ListDesktopsByProject(ctx, proj.ID)
	require.NoError(t, err)
	require.Len(t, listed, 2)

	// 3. Stale-generation AdvanceDesktopControl returns ErrVersionConflict.
	_, err = st.AdvanceDesktopControl(ctx, d1.ID, 99, store.DesktopControlUpdate{
		PendingOperatorID: "op-stale",
		ControlPaused:     true,
		Status:            store.DesktopStatusPaused,
	})
	assert.ErrorIs(t, err, store.ErrVersionConflict)

	// 4. Concurrent AdvanceDesktopControl against gen=1 admits strictly ONE winner.
	var wg sync.WaitGroup
	var wins, conflicts int
	var mu sync.Mutex
	var winnerOp string
	for _, op := range []string{"op-a", "op-b", "op-c", "op-d"} {
		wg.Add(1)
		go func(opID string) {
			defer wg.Done()
			res, advErr := st.AdvanceDesktopControl(ctx, d1.ID, 1, store.DesktopControlUpdate{
				PendingOperatorID:   opID,
				PendingOperatorKind: store.DesktopPrincipalHuman,
				ControlPaused:       true,
				Status:              store.DesktopStatusPaused,
			})
			mu.Lock()
			defer mu.Unlock()
			switch {
			case advErr == nil:
				wins++
				winnerOp = res.PendingOperatorID
			case errors.Is(advErr, store.ErrVersionConflict):
				conflicts++
			}
		}(op)
	}
	wg.Wait()
	assert.Equal(t, 1, wins, "concurrent AdvanceDesktopControl must admit strictly one winner")
	assert.Equal(t, 3, conflicts)
	require.NotEmpty(t, winnerOp)

	// 5. CommitDesktopControl rejects mismatched pending operator with ErrVersionConflict.
	_, err = st.CommitDesktopControl(ctx, d1.ID, 2, "wrong-pending-op", store.DesktopControlUpdate{
		ActiveOperatorID:   "wrong-pending-op",
		ActiveOperatorKind: store.DesktopPrincipalHuman,
		ControlPaused:      false,
		Status:             store.DesktopStatusRunning,
	})
	assert.ErrorIs(t, err, store.ErrVersionConflict)

	// Matching pending operator commits cleanly.
	committed, err := st.CommitDesktopControl(ctx, d1.ID, 2, winnerOp, store.DesktopControlUpdate{
		ActiveOperatorID:   winnerOp,
		ActiveOperatorKind: store.DesktopPrincipalHuman,
		ControlPaused:      false,
		Status:             store.DesktopStatusRunning,
	})
	require.NoError(t, err)
	assert.Equal(t, int64(2), committed.ControlGeneration)
	assert.Equal(t, winnerOp, committed.ActiveOperatorID)
	assert.Empty(t, committed.PendingOperatorID)
	assert.False(t, committed.ControlPaused)

	// 6. SyncDesktopControlGeneration rejects target <= expected, accepts target > expected.
	_, err = st.SyncDesktopControlGeneration(ctx, d1.ID, 2, 2, store.DesktopControlUpdate{ControlPaused: true, Status: store.DesktopStatusPaused})
	assert.Error(t, err, "target == expected must be rejected")
	_, err = st.SyncDesktopControlGeneration(ctx, d1.ID, 2, 1, store.DesktopControlUpdate{ControlPaused: true, Status: store.DesktopStatusPaused})
	assert.Error(t, err, "target < expected must be rejected")

	synced, err := st.SyncDesktopControlGeneration(ctx, d1.ID, 2, 5, store.DesktopControlUpdate{
		ControlPaused: true,
		Status:        store.DesktopStatusPaused,
	})
	require.NoError(t, err)
	assert.Equal(t, int64(5), synced.ControlGeneration)
	assert.True(t, synced.ControlPaused)
	assert.Empty(t, synced.ActiveOperatorID)

	// 7. Participant upsert idempotency & role update.
	require.NoError(t, st.UpsertDesktopParticipant(ctx, &store.DesktopParticipant{
		DesktopID:     d1.ID,
		PrincipalID:   "user-1",
		PrincipalKind: store.DesktopPrincipalHuman,
		Role:          store.DesktopRoleViewer,
		GrantSource:   "link:a",
	}))
	require.NoError(t, st.UpsertDesktopParticipant(ctx, &store.DesktopParticipant{
		DesktopID:     d1.ID,
		PrincipalID:   "user-1",
		PrincipalKind: store.DesktopPrincipalHuman,
		Role:          store.DesktopRoleOperator,
		GrantSource:   "link:a",
	}))
	parts, err := st.ListDesktopParticipants(ctx, d1.ID)
	require.NoError(t, err)
	require.Len(t, parts, 1, "duplicate participant upsert must update in place idempotently")
	assert.Equal(t, store.DesktopRoleOperator, parts[0].Role)

	// 8. Delete lifecycle: MarkDesktopDeleting -> MarkDesktopCapacityReleased
	// (newlyReleased true then false), deleted row excluded from List, and
	// Advance/Commit on deleted row return ErrNotFound.
	deleting, err := st.MarkDesktopDeleting(ctx, d2.ID, time.Now().UTC())
	require.NoError(t, err)
	assert.Equal(t, store.DesktopStatusDeleting, deleting.Status)
	assert.NotNil(t, deleting.DeletedAt)
	assert.False(t, deleting.CapacityReleased)

	rel1, newly1, err := st.MarkDesktopCapacityReleased(ctx, d2.ID)
	require.NoError(t, err)
	assert.True(t, newly1)
	assert.True(t, rel1.CapacityReleased)
	assert.Equal(t, store.DesktopStatusDeleted, rel1.Status)

	rel2, newly2, err := st.MarkDesktopCapacityReleased(ctx, d2.ID)
	require.NoError(t, err)
	assert.False(t, newly2, "second MarkDesktopCapacityReleased must report newlyReleased=false")
	assert.True(t, rel2.CapacityReleased)

	listedAfterDelete, err := st.ListDesktopsByProject(ctx, proj.ID)
	require.NoError(t, err)
	require.Len(t, listedAfterDelete, 1)
	assert.Equal(t, d1.ID, listedAfterDelete[0].ID)

	_, err = st.AdvanceDesktopControl(ctx, d2.ID, 1, store.DesktopControlUpdate{ControlPaused: true, Status: store.DesktopStatusPaused})
	assert.ErrorIs(t, err, store.ErrNotFound, "AdvanceDesktopControl on deleted desktop must return ErrNotFound")
	_, err = st.CommitDesktopControl(ctx, d2.ID, 1, "", store.DesktopControlUpdate{ControlPaused: false, Status: store.DesktopStatusRunning})
	assert.ErrorIs(t, err, store.ErrNotFound, "CommitDesktopControl on deleted desktop must return ErrNotFound")

	// 9. CAS preconditions: RequireUnoccupied rejects pending or active rows;
	// RequireActiveOperatorID rejects paused or different active driver.
	curD1, err := st.GetDesktop(ctx, d1.ID)
	require.NoError(t, err)
	require.True(t, curD1.ControlPaused)

	// Reserve paused/unoccupied d1 with RequireUnoccupied -> succeeds.
	reservedD1, err := st.AdvanceDesktopControl(ctx, d1.ID, curD1.ControlGeneration, store.DesktopControlUpdate{
		PendingOperatorID: "op-new",
		ControlPaused:     true,
		Status:            store.DesktopStatusPaused,
		RequireUnoccupied: true,
	})
	require.NoError(t, err)

	// Second RequireUnoccupied while pending MUST fail with ErrVersionConflict.
	_, err = st.AdvanceDesktopControl(ctx, d1.ID, reservedD1.ControlGeneration, store.DesktopControlUpdate{
		PendingOperatorID: "op-rival",
		ControlPaused:     true,
		Status:            store.DesktopStatusPaused,
		RequireUnoccupied: true,
	})
	assert.ErrorIs(t, err, store.ErrVersionConflict, "RequireUnoccupied must reject pending desktop")

	// Commit op-new as active, then verify RequireUnoccupied and wrong RequireActiveOperatorID both fail.
	activeD1, err := st.CommitDesktopControl(ctx, d1.ID, reservedD1.ControlGeneration, "op-new", store.DesktopControlUpdate{
		ActiveOperatorID:   "op-new",
		ActiveOperatorKind: store.DesktopPrincipalHuman,
		ControlPaused:      false,
		Status:             store.DesktopStatusRunning,
	})
	require.NoError(t, err)

	_, err = st.AdvanceDesktopControl(ctx, d1.ID, activeD1.ControlGeneration, store.DesktopControlUpdate{
		PendingOperatorID: "other-op",
		ControlPaused:     true,
		Status:            store.DesktopStatusPaused,
		RequireUnoccupied: true,
	})
	assert.ErrorIs(t, err, store.ErrVersionConflict, "RequireUnoccupied must reject occupied desktop")

	_, err = st.AdvanceDesktopControl(ctx, d1.ID, activeD1.ControlGeneration, store.DesktopControlUpdate{
		PendingOperatorID:       "other-op",
		ControlPaused:           true,
		Status:                  store.DesktopStatusPaused,
		RequireActiveOperatorID: "not-the-active-driver",
	})
	assert.ErrorIs(t, err, store.ErrVersionConflict, "RequireActiveOperatorID must reject non-active driver")

	pausedAgain, err := st.AdvanceDesktopControl(ctx, d1.ID, activeD1.ControlGeneration, store.DesktopControlUpdate{
		ControlPaused:           true,
		Status:                  store.DesktopStatusPaused,
		RequireActiveOperatorID: "op-new",
	})
	require.NoError(t, err)
	assert.True(t, pausedAgain.ControlPaused)
}

func TestDesktopStore_AdvanceSessionGenerationIsAllocationScopedAndMonotonic(t *testing.T) {
	client := enttest.NewClient(t)
	st := entadapter.NewCompositeStore(client)
	ctx := context.Background()

	proj := &store.Project{ID: uuid.NewString(), Name: "sessgen-store", Slug: "sessgen-store"}
	require.NoError(t, st.CreateProject(ctx, proj))
	alloc := uuid.NewString()
	d := &store.Desktop{
		ID: uuid.NewString(), ProjectID: proj.ID, Name: "d", Status: store.DesktopStatusRunning,
		AllocationID: alloc, SessionGeneration: 1, ControlGeneration: 1, ControlPaused: true, CreatedByID: "o",
	}
	require.NoError(t, st.CreateDesktop(ctx, d))

	cur, advanced, err := advanceSessionGen(ctx, st, d.ID, alloc, 2)
	require.NoError(t, err)
	assert.True(t, advanced)
	assert.EqualValues(t, 2, cur.SessionGeneration)

	for _, stale := range []int64{1, 2} {
		cur, advanced, err = advanceSessionGen(ctx, st, d.ID, alloc, stale)
		require.NoError(t, err)
		assert.False(t, advanced)
		assert.EqualValues(t, 2, cur.SessionGeneration)
	}

	cur, advanced, err = advanceSessionGen(ctx, st, d.ID, uuid.NewString(), 9)
	require.NoError(t, err)
	assert.False(t, advanced)
	assert.EqualValues(t, 2, cur.SessionGeneration)

	_, _, err = advanceSessionGen(ctx, st, d.ID, "", 3)
	assert.ErrorIs(t, err, store.ErrInvalidInput)

	// Delete wins over a later report.
	_, err = st.MarkDesktopDeleting(ctx, d.ID, time.Now().UTC())
	require.NoError(t, err)
	_, advanced, err = advanceSessionGen(ctx, st, d.ID, alloc, 5)
	assert.ErrorIs(t, err, store.ErrNotFound)
	assert.False(t, advanced)
}

func TestDesktopStore_AdvanceSessionGenerationLeavesSoftDeletedRowUntouched(t *testing.T) {
	client := enttest.NewClient(t)
	st := entadapter.NewCompositeStore(client)
	ctx := context.Background()

	proj := &store.Project{ID: uuid.NewString(), Name: "sessgen-deleted", Slug: "sessgen-deleted"}
	require.NoError(t, st.CreateProject(ctx, proj))
	alloc := uuid.NewString()
	d := &store.Desktop{
		ID: uuid.NewString(), ProjectID: proj.ID, Name: "d", Status: store.DesktopStatusRunning,
		AllocationID: alloc, SessionGeneration: 1, ControlGeneration: 1, ControlPaused: true, CreatedByID: "o",
	}
	require.NoError(t, st.CreateDesktop(ctx, d))
	_, err := st.MarkDesktopDeleting(ctx, d.ID, time.Now().UTC())
	require.NoError(t, err)

	_, advanced, err := advanceSessionGen(ctx, st, d.ID, alloc, 7)
	assert.ErrorIs(t, err, store.ErrNotFound)
	assert.False(t, advanced)

	row, err := client.Desktop.Get(ctx, d.ID)
	require.NoError(t, err)
	require.NotNil(t, row.DeletedAt)
	assert.EqualValues(t, 1, row.SessionGeneration)
}

func TestDesktopStore_LastOwnerGuard_SerializesConcurrentDemotionsAndRemovals(t *testing.T) {
	client := enttest.NewClient(t)
	st := entadapter.NewCompositeStore(client)
	ctx := context.Background()

	proj := &store.Project{ID: uuid.NewString(), Name: "last-owner-store", Slug: "last-owner-store"}
	require.NoError(t, st.CreateProject(ctx, proj))

	newDesk := func(name string) *store.Desktop {
		d := &store.Desktop{
			ID: uuid.NewString(), ProjectID: proj.ID, Name: name, Status: store.DesktopStatusRunning,
			SessionGeneration: 1, ControlGeneration: 1, ControlPaused: true, CreatedByID: "o1",
		}
		require.NoError(t, st.CreateDesktop(ctx, d))
		require.NoError(t, st.UpsertDesktopParticipant(ctx, &store.DesktopParticipant{
			DesktopID: d.ID, PrincipalID: "o1", PrincipalKind: store.DesktopPrincipalHuman,
			Role: store.DesktopRoleOwner, GrantSource: "creator",
		}))
		return d
	}

	// 1. Sole owner cannot be demoted or removed via guarded path, but CAN be
	//    removed unconditionally (project access loss / principal deletion).
	d1 := newDesk("sole-owner")
	err := st.UpsertDesktopParticipant(ctx, &store.DesktopParticipant{
		DesktopID: d1.ID, PrincipalID: "o1", PrincipalKind: store.DesktopPrincipalHuman,
		Role: store.DesktopRoleViewer, GrantSource: "owner_grant",
	})
	assert.ErrorIs(t, err, store.ErrLastDesktopOwner)
	err = st.DeleteDesktopParticipantGuarded(ctx, d1.ID, "o1")
	assert.ErrorIs(t, err, store.ErrLastDesktopOwner)

	p, err := st.GetDesktopParticipant(ctx, d1.ID, "o1")
	require.NoError(t, err)
	assert.Equal(t, store.DesktopRoleOwner, p.Role)

	require.NoError(t, st.DeleteDesktopParticipant(ctx, d1.ID, "o1"))
	_, err = st.GetDesktopParticipant(ctx, d1.ID, "o1")
	assert.ErrorIs(t, err, store.ErrNotFound)

	// 2. Two owners concurrently demoting each other -> exactly one wins,
	//    one gets ErrLastDesktopOwner, and one Owner remains.
	d2 := newDesk("concurrent-demote")
	require.NoError(t, st.UpsertDesktopParticipant(ctx, &store.DesktopParticipant{
		DesktopID: d2.ID, PrincipalID: "o2", PrincipalKind: store.DesktopPrincipalHuman,
		Role: store.DesktopRoleOwner, GrantSource: "owner_grant",
	}))
	start := make(chan struct{})
	errs := make([]error, 2)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		errs[0] = st.UpsertDesktopParticipant(ctx, &store.DesktopParticipant{
			DesktopID: d2.ID, PrincipalID: "o1", PrincipalKind: store.DesktopPrincipalHuman,
			Role: store.DesktopRoleOperator, GrantSource: "owner_grant",
		})
	}()
	go func() {
		defer wg.Done()
		<-start
		errs[1] = st.UpsertDesktopParticipant(ctx, &store.DesktopParticipant{
			DesktopID: d2.ID, PrincipalID: "o2", PrincipalKind: store.DesktopPrincipalHuman,
			Role: store.DesktopRoleOperator, GrantSource: "owner_grant",
		})
	}()
	close(start)
	wg.Wait()

	var okCnt, guardCnt int
	for _, e := range errs {
		if e == nil {
			okCnt++
		} else if errors.Is(e, store.ErrLastDesktopOwner) {
			guardCnt++
		}
	}
	assert.Equal(t, 1, okCnt, "errs=%v", errs)
	assert.Equal(t, 1, guardCnt, "errs=%v", errs)

	// 3. Two owners concurrently removing each other -> exactly one wins,
	//    one gets ErrLastDesktopOwner, and one Owner remains.
	d3 := newDesk("concurrent-remove")
	require.NoError(t, st.UpsertDesktopParticipant(ctx, &store.DesktopParticipant{
		DesktopID: d3.ID, PrincipalID: "o2", PrincipalKind: store.DesktopPrincipalHuman,
		Role: store.DesktopRoleOwner, GrantSource: "owner_grant",
	}))
	start3 := make(chan struct{})
	errs3 := make([]error, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start3
		errs3[0] = st.DeleteDesktopParticipantGuarded(ctx, d3.ID, "o1")
	}()
	go func() {
		defer wg.Done()
		<-start3
		errs3[1] = st.DeleteDesktopParticipantGuarded(ctx, d3.ID, "o2")
	}()
	close(start3)
	wg.Wait()

	okCnt, guardCnt = 0, 0
	for _, e := range errs3 {
		if e == nil {
			okCnt++
		} else if errors.Is(e, store.ErrLastDesktopOwner) {
			guardCnt++
		}
	}
	assert.Equal(t, 1, okCnt, "errs=%v", errs3)
	assert.Equal(t, 1, guardCnt, "errs=%v", errs3)
}

func TestDesktopStore_DeleteParticipantBefore_AndBulkInTx(t *testing.T) {
	client := enttest.NewClient(t)
	st := entadapter.NewCompositeStore(client)
	ctx := context.Background()

	projA := &store.Project{ID: uuid.NewString(), Name: "proj-a", Slug: "proj-a"}
	projB := &store.Project{ID: uuid.NewString(), Name: "proj-b", Slug: "proj-b"}
	require.NoError(t, st.CreateProject(ctx, projA))
	require.NoError(t, st.CreateProject(ctx, projB))

	dA := &store.Desktop{ID: uuid.NewString(), ProjectID: projA.ID, Name: "dA", Status: store.DesktopStatusRunning, ControlPaused: true}
	dB := &store.Desktop{ID: uuid.NewString(), ProjectID: projB.ID, Name: "dB", Status: store.DesktopStatusRunning, ControlPaused: true}
	require.NoError(t, st.CreateDesktop(ctx, dA))
	require.NoError(t, st.CreateDesktop(ctx, dB))

	// Grant 1 at T1.
	g1 := &store.DesktopParticipant{
		DesktopID: dA.ID, PrincipalID: "u1", PrincipalKind: store.DesktopPrincipalHuman,
		Role: store.DesktopRoleOperator, GrantSource: "owner_grant",
	}
	require.NoError(t, st.UpsertDesktopParticipant(ctx, g1))
	require.NoError(t, st.UpsertDesktopParticipant(ctx, &store.DesktopParticipant{
		DesktopID: dB.ID, PrincipalID: "u1", PrincipalKind: store.DesktopPrincipalHuman,
		Role: store.DesktopRoleViewer, GrantSource: "owner_grant",
	}))

	// ListDesktopParticipantProjects sees both projects.
	projs, err := st.ListDesktopParticipantProjects(ctx, "u1")
	require.NoError(t, err)
	assert.Len(t, projs, 2)

	// Cutoff T2 strictly after T1.
	cutoff := store.NextMonotonicTimestamp()
	assert.True(t, cutoff.After(g1.CreatedAt))

	// Delete inside WithTx for projA only.
	var deleted int
	var affected []string
	err = st.WithTx(ctx, func(tx store.Store) error {
		var dErr error
		deleted, affected, dErr = tx.DeleteDesktopParticipantsForPrincipal(ctx, projA.ID, "u1", cutoff)
		return dErr
	})
	require.NoError(t, err)
	assert.Equal(t, 1, deleted)
	assert.Equal(t, []string{projA.ID}, affected)

	// Grant 1 on dA is gone; grant on dB remains.
	_, err = st.GetDesktopParticipant(ctx, dA.ID, "u1")
	assert.ErrorIs(t, err, store.ErrNotFound)
	_, err = st.GetDesktopParticipant(ctx, dB.ID, "u1")
	require.NoError(t, err)

	// Fresh Grant 2 on dA at T3 > T2.
	g2 := &store.DesktopParticipant{
		DesktopID: dA.ID, PrincipalID: "u1", PrincipalKind: store.DesktopPrincipalHuman,
		Role: store.DesktopRoleOperator, GrantSource: "owner_grant",
	}
	require.NoError(t, st.UpsertDesktopParticipant(ctx, g2))
	assert.True(t, g2.CreatedAt.After(cutoff))

	// Delayed/duplicate DeleteDesktopParticipantBefore with old cutoff MUST NOT delete Grant 2.
	err = st.DeleteDesktopParticipantBefore(ctx, dA.ID, "u1", cutoff)
	assert.ErrorIs(t, err, store.ErrNotFound)
	got, err := st.GetDesktopParticipant(ctx, dA.ID, "u1")
	require.NoError(t, err)
	assert.Equal(t, g2.ID, got.ID)
}

func TestDesktopStore_LastOwnerGuardWithOwnerCheck_IgnoresIneligibleCoOwners(t *testing.T) {
	client := enttest.NewClient(t)
	st := entadapter.NewCompositeStore(client)
	ctx := context.Background()

	proj := &store.Project{ID: uuid.NewString(), Name: "owner-check-proj", Slug: "owner-check-proj"}
	require.NoError(t, st.CreateProject(ctx, proj))

	d := &store.Desktop{
		ID: uuid.NewString(), ProjectID: proj.ID, Name: "desk",
		Status: store.DesktopStatusRunning, ControlPaused: true,
	}
	require.NoError(t, st.CreateDesktop(ctx, d))
	for _, pid := range []string{"live-a", "stale-b"} {
		require.NoError(t, st.UpsertDesktopParticipant(ctx, &store.DesktopParticipant{
			DesktopID: d.ID, PrincipalID: pid, PrincipalKind: store.DesktopPrincipalHuman,
			Role: store.DesktopRoleOwner, GrantSource: "owner_grant",
		}))
	}

	eligibleSet := map[string]bool{"live-a": true, "live-c": true}
	checkFn := func(_ context.Context, owner *store.DesktopParticipant) (bool, error) {
		return eligibleSet[owner.PrincipalID], nil
	}

	// Demoting or removing live-a when only stale-b remains must fail with ErrLastDesktopOwner.
	err := st.UpsertDesktopParticipantWithOwnerCheck(ctx, &store.DesktopParticipant{
		DesktopID: d.ID, PrincipalID: "live-a", PrincipalKind: store.DesktopPrincipalHuman,
		Role: store.DesktopRoleViewer, GrantSource: "owner_grant",
	}, checkFn)
	assert.ErrorIs(t, err, store.ErrLastDesktopOwner)

	err = st.DeleteDesktopParticipantGuardedWithOwnerCheck(ctx, d.ID, "live-a", checkFn)
	assert.ErrorIs(t, err, store.ErrLastDesktopOwner)

	gotA, err := st.GetDesktopParticipant(ctx, d.ID, "live-a")
	require.NoError(t, err)
	assert.Equal(t, store.DesktopRoleOwner, gotA.Role, "live-a must remain owner after rejected demotion/removal")

	// Add an eligible co-owner live-c, then race concurrent removals of live-a and live-c
	// while stale-b is still present: exactly one wins, the other gets ErrLastDesktopOwner.
	require.NoError(t, st.UpsertDesktopParticipant(ctx, &store.DesktopParticipant{
		DesktopID: d.ID, PrincipalID: "live-c", PrincipalKind: store.DesktopPrincipalHuman,
		Role: store.DesktopRoleOwner, GrantSource: "owner_grant",
	}))

	start := make(chan struct{})
	errs := make([]error, 2)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		errs[0] = st.WithTx(ctx, func(tx store.Store) error {
			return tx.DeleteDesktopParticipantGuardedWithOwnerCheck(ctx, d.ID, "live-a", checkFn)
		})
	}()
	go func() {
		defer wg.Done()
		<-start
		errs[1] = st.WithTx(ctx, func(tx store.Store) error {
			return tx.DeleteDesktopParticipantGuardedWithOwnerCheck(ctx, d.ID, "live-c", checkFn)
		})
	}()
	close(start)
	wg.Wait()

	okCnt, guardCnt := 0, 0
	for _, e := range errs {
		if e == nil {
			okCnt++
		} else if errors.Is(e, store.ErrLastDesktopOwner) {
			guardCnt++
		}
	}
	assert.Equal(t, 1, okCnt, "errs=%v", errs)
	assert.Equal(t, 1, guardCnt, "errs=%v", errs)

	parts, err := st.ListDesktopParticipants(ctx, d.ID)
	require.NoError(t, err)
	liveOwners := 0
	for _, p := range parts {
		if p.Role == store.DesktopRoleOwner && eligibleSet[p.PrincipalID] {
			liveOwners++
		}
	}
	assert.Equal(t, 1, liveOwners, "at least one eligible owner must remain")
}

// advanceSessionGen drives the guarded heartbeat writer for a pre-intent row
// (incarnation 1, no operation) in a live state.
func advanceSessionGen(ctx context.Context, st store.Store, id, allocationID string, newGen int64) (*store.Desktop, bool, error) {
	return st.AdvanceDesktopSessionGenerationGuarded(ctx, id, store.DesktopWriteGuard{
		AllocationID: allocationID, Incarnation: 1,
		PermittedStatuses: []string{store.DesktopStatusRunning, store.DesktopStatusPaused},
	}, newGen)
}
