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

func newIntentFixture(projectID, requestID string) (*store.DesktopCreateIntent, *store.Desktop, *store.DesktopParticipant) {
	op, dsk, alloc := uuid.NewString(), uuid.NewString(), uuid.NewString()
	in := &store.DesktopCreateIntent{
		ID: op, ProjectID: projectID, CallerKind: store.DesktopPrincipalHuman, CallerID: "alice", RequestID: requestID,
		ParamsHash: "h", ParamsJSON: `{"name":"d"}`, DesktopID: dsk, AllocationID: alloc, Incarnation: 1,
		BrokerID: "b1", DesiredState: store.DesktopIntentDesiredRunning, CapacityIntent: `{"kind":"desktop"}`,
	}
	d := &store.Desktop{
		ID: dsk, ProjectID: projectID, Name: "d", Status: store.DesktopStatusProvisioning, BrokerID: "b1",
		AllocationID: alloc, OperationID: op, SessionGeneration: 1, ControlGeneration: 1, ControlPaused: true, CreatedByID: "alice",
	}
	owner := &store.DesktopParticipant{PrincipalID: "alice", PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleOwner}
	return in, d, owner
}

func TestDesktopStore_BeginDesktopCreateHasOneWinnerUnderConcurrency(t *testing.T) {
	client := enttest.NewClient(t)
	st := entadapter.NewCompositeStore(client)
	ctx := context.Background()
	proj := &store.Project{ID: uuid.NewString(), Name: "intent-race", Slug: "intent-race"}
	require.NoError(t, st.CreateProject(ctx, proj))

	const n = 8
	var wg sync.WaitGroup
	var mu sync.Mutex
	winners, ids := 0, map[string]struct{}{}
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			in, d, owner := newIntentFixture(proj.ID, "same-request")
			<-start
			got, created, err := st.BeginDesktopCreate(ctx, in, d, owner)
			if !assert.NoError(t, err) {
				return
			}
			mu.Lock()
			defer mu.Unlock()
			if created {
				winners++
			}
			ids[got.ID] = struct{}{}
		}()
	}
	close(start)
	wg.Wait()
	assert.Equal(t, 1, winners)
	assert.Len(t, ids, 1, "every submission observes the winner's operation")

	items, err := st.ListDesktopsByProject(ctx, proj.ID)
	require.NoError(t, err)
	assert.Len(t, items, 1, "losers leave no desktop row behind")
	parts, err := st.ListDesktopParticipants(ctx, items[0].ID)
	require.NoError(t, err)
	assert.Len(t, parts, 1, "owner is written with the intent")
	assert.Equal(t, store.DesktopRoleOwner, parts[0].Role)
}

func TestDesktopStore_CreateIntentKeyIsScopedByProjectAndTypedCaller(t *testing.T) {
	client := enttest.NewClient(t)
	st := entadapter.NewCompositeStore(client)
	ctx := context.Background()
	p1 := &store.Project{ID: uuid.NewString(), Name: "p1", Slug: "p1"}
	p2 := &store.Project{ID: uuid.NewString(), Name: "p2", Slug: "p2"}
	require.NoError(t, st.CreateProject(ctx, p1))
	require.NoError(t, st.CreateProject(ctx, p2))

	in, d, o := newIntentFixture(p1.ID, "r")
	_, created, err := st.BeginDesktopCreate(ctx, in, d, o)
	require.NoError(t, err)
	require.True(t, created)

	in2, d2, o2 := newIntentFixture(p2.ID, "r") // other project
	_, created, err = st.BeginDesktopCreate(ctx, in2, d2, o2)
	require.NoError(t, err)
	assert.True(t, created)

	in3, d3, o3 := newIntentFixture(p1.ID, "r") // other typed caller
	in3.CallerKind = store.DesktopPrincipalAgent
	o3.PrincipalKind = store.DesktopPrincipalAgent
	_, created, err = st.BeginDesktopCreate(ctx, in3, d3, o3)
	require.NoError(t, err)
	assert.True(t, created)

	got, err := st.GetDesktopCreateIntent(ctx, p1.ID, store.DesktopPrincipalHuman, "alice", "r")
	require.NoError(t, err)
	assert.Equal(t, in.ID, got.ID)
	_, err = st.GetDesktopCreateIntent(ctx, p1.ID, store.DesktopPrincipalHuman, "bob", "r")
	assert.ErrorIs(t, err, store.ErrNotFound)

	bad, badD, badO := newIntentFixture(p1.ID, "bad")
	badD.AllocationID = uuid.NewString() // row not bound to its intent
	_, _, err = st.BeginDesktopCreate(ctx, bad, badD, badO)
	assert.ErrorIs(t, err, store.ErrInvalidInput)
}

func TestDesktopStore_TransitionFencesStaleReportsWithinOneIncarnation(t *testing.T) {
	client := enttest.NewClient(t)
	st := entadapter.NewCompositeStore(client)
	ctx := context.Background()
	proj := &store.Project{ID: uuid.NewString(), Name: "fence", Slug: "fence"}
	require.NoError(t, st.CreateProject(ctx, proj))
	in, d, o := newIntentFixture(proj.ID, "r")
	_, _, err := st.BeginDesktopCreate(ctx, in, d, o)
	require.NoError(t, err)

	guard := func(rev int64, statuses ...string) store.DesktopWriteGuard {
		return store.DesktopWriteGuard{AllocationID: d.AllocationID, Incarnation: 1, OperationID: d.OperationID,
			ExpectedRevision: rev, PermittedStatuses: statuses, AllowQuarantined: true}
	}
	yes := true
	atDispatch, err := st.TransitionDesktop(ctx, d.ID, guard(d.Revision, store.DesktopStatusProvisioning),
		store.DesktopTransition{DispatchState: store.DesktopDispatchAttempted, Quarantine: &yes, QuarantineReason: "x"})
	require.NoError(t, err)
	assert.Greater(t, atDispatch.Revision, d.Revision)

	// A success report computed at the dispatch revision is delayed while a
	// different transition lands on the SAME allocation and incarnation.
	staleRev := atDispatch.Revision
	no := false
	_, err = st.TransitionDesktop(ctx, d.ID, guard(staleRev, store.DesktopStatusProvisioning),
		store.DesktopTransition{Status: store.DesktopStatusRunning, DispatchState: store.DesktopDispatchConfirmed, Quarantine: &no})
	require.NoError(t, err)

	_, err = st.TransitionDesktop(ctx, d.ID, guard(staleRev, store.DesktopStatusProvisioning),
		store.DesktopTransition{Status: store.DesktopStatusRunning})
	assert.ErrorIs(t, err, store.ErrVersionConflict, "stale revision is fenced")
	_, err = st.TransitionDesktop(ctx, d.ID, guard(0, store.DesktopStatusProvisioning),
		store.DesktopTransition{Status: store.DesktopStatusError})
	assert.ErrorIs(t, err, store.ErrVersionConflict, "running is not a permitted source for a provisioning-only writer")

	other := guard(0, store.DesktopStatusRunning)
	other.Incarnation = 2
	_, err = st.TransitionDesktop(ctx, d.ID, other, store.DesktopTransition{Status: store.DesktopStatusPaused})
	assert.ErrorIs(t, err, store.ErrVersionConflict, "another incarnation")
	other = guard(0, store.DesktopStatusRunning)
	other.OperationID = uuid.NewString()
	_, err = st.TransitionDesktop(ctx, d.ID, other, store.DesktopTransition{Status: store.DesktopStatusPaused})
	assert.ErrorIs(t, err, store.ErrVersionConflict, "another operation")

	// Command writer is gated on the same guard: provisioning-only guard fails.
	cur, err := st.GetDesktop(ctx, d.ID)
	require.NoError(t, err)
	g := guard(0, store.DesktopStatusProvisioning)
	_, err = st.AdvanceDesktopControl(ctx, d.ID, cur.ControlGeneration, store.DesktopControlUpdate{Guard: &g, ControlPaused: true})
	assert.ErrorIs(t, err, store.ErrVersionConflict)
	g = guard(0, store.DesktopStatusRunning, store.DesktopStatusPaused)
	_, err = st.AdvanceDesktopControl(ctx, d.ID, cur.ControlGeneration, store.DesktopControlUpdate{Guard: &g, ControlPaused: true, Status: store.DesktopStatusPaused})
	require.NoError(t, err)

	// Deletion wins and is recorded on the retained intent.
	_, err = st.MarkDesktopDeleting(ctx, d.ID, time.Now().UTC())
	require.NoError(t, err)
	_, err = st.TransitionDesktop(ctx, d.ID, guard(0, store.DesktopStatusRunning, store.DesktopStatusPaused),
		store.DesktopTransition{Status: store.DesktopStatusRunning})
	assert.ErrorIs(t, err, store.ErrNotFound)
	it, err := st.GetDesktopCreateIntent(ctx, proj.ID, store.DesktopPrincipalHuman, "alice", "r")
	require.NoError(t, err)
	assert.Equal(t, store.DesktopIntentDesiredDeleted, it.DesiredState)

	// Cleanup writer: capacity may be released only for a deleting row, once.
	_, newly, err := st.MarkDesktopCapacityReleased(ctx, d.ID)
	require.NoError(t, err)
	assert.True(t, newly)
	_, newly, err = st.MarkDesktopCapacityReleased(ctx, d.ID)
	require.NoError(t, err)
	assert.False(t, newly)

	live := &store.Desktop{ID: uuid.NewString(), ProjectID: proj.ID, Name: "live", Status: store.DesktopStatusRunning, AllocationID: "a"}
	require.NoError(t, st.CreateDesktop(ctx, live))
	_, newly, err = st.MarkDesktopCapacityReleased(ctx, live.ID)
	require.NoError(t, err)
	assert.False(t, newly, "a live desktop's capacity is never released without deletion")
}

func TestDesktopStore_TransitionRotatesIncarnationOnlyForward(t *testing.T) {
	client := enttest.NewClient(t)
	st := entadapter.NewCompositeStore(client)
	ctx := context.Background()
	proj := &store.Project{ID: uuid.NewString(), Name: "rot", Slug: "rot"}
	require.NoError(t, st.CreateProject(ctx, proj))
	in, d, o := newIntentFixture(proj.ID, "r")
	_, _, err := st.BeginDesktopCreate(ctx, in, d, o)
	require.NoError(t, err)
	g := store.DesktopWriteGuard{AllocationID: d.AllocationID, Incarnation: 1, OperationID: d.OperationID,
		PermittedStatuses: []string{store.DesktopStatusProvisioning}}

	_, err = st.TransitionDesktop(ctx, d.ID, g, store.DesktopTransition{NewIncarnation: 1})
	assert.ErrorIs(t, err, store.ErrInvalidInput, "the run identity can only advance")
	got, err := st.TransitionDesktop(ctx, d.ID, g, store.DesktopTransition{NewIncarnation: 2})
	require.NoError(t, err)
	assert.Equal(t, int64(2), got.Incarnation)
	// The old incarnation's writer is now fenced.
	_, err = st.TransitionDesktop(ctx, d.ID, g, store.DesktopTransition{Status: store.DesktopStatusError})
	assert.ErrorIs(t, err, store.ErrVersionConflict)
}

func TestDesktopStore_TransitionSetsSessionGenerationWithIncarnationAtomically(t *testing.T) {
	client := enttest.NewClient(t)
	st := entadapter.NewCompositeStore(client)
	ctx := context.Background()
	proj := &store.Project{ID: uuid.NewString(), Name: "sg", Slug: "sg"}
	require.NoError(t, st.CreateProject(ctx, proj))
	in, d, o := newIntentFixture(proj.ID, "r")
	_, _, err := st.BeginDesktopCreate(ctx, in, d, o)
	require.NoError(t, err)
	g := store.DesktopWriteGuard{AllocationID: d.AllocationID, Incarnation: 1, OperationID: d.OperationID,
		PermittedStatuses: []string{store.DesktopStatusProvisioning}}

	// A non-advancing target is refused and nothing else in the write applies.
	_, err = st.TransitionDesktop(ctx, d.ID, g, store.DesktopTransition{NewIncarnation: 2, NewSessionGeneration: 1})
	assert.ErrorIs(t, err, store.ErrVersionConflict)
	cur, err := st.GetDesktop(ctx, d.ID)
	require.NoError(t, err)
	assert.Equal(t, [2]int64{1, 1}, [2]int64{cur.Incarnation, cur.SessionGeneration})

	got, err := st.TransitionDesktop(ctx, d.ID, g, store.DesktopTransition{NewIncarnation: 2, NewSessionGeneration: 2})
	require.NoError(t, err)
	assert.Equal(t, [2]int64{2, 2}, [2]int64{got.Incarnation, got.SessionGeneration})
}

// ListDesktopsByBroker is the restart view of capacity-holding rows: it keeps
// every row whose capacity is not released, including a deleting row whose
// provider cleanup is unconfirmed, and excludes only a create that was
// recorded but never admitted or dispatched.
func TestDesktopStore_ListDesktopsByBrokerIncludesUnreleasedDeletingRows(t *testing.T) {
	client := enttest.NewClient(t)
	st := entadapter.NewCompositeStore(client)
	ctx := context.Background()
	proj := &store.Project{ID: uuid.NewString(), Name: "lb", Slug: "lb"}
	require.NoError(t, st.CreateProject(ctx, proj))
	mk := func(rid string) *store.Desktop {
		in, d, o := newIntentFixture(proj.ID, rid)
		_, _, err := st.BeginDesktopCreate(ctx, in, d, o)
		require.NoError(t, err)
		return d
	}
	attempt := func(d *store.Desktop) {
		yes := true
		_, err := st.TransitionDesktop(ctx, d.ID, store.DesktopWriteGuard{
			AllocationID: d.AllocationID, Incarnation: 1, OperationID: d.OperationID,
			PermittedStatuses: []string{store.DesktopStatusProvisioning}, AllowQuarantined: true,
		}, store.DesktopTransition{DispatchState: store.DesktopDispatchAttempted, Quarantine: &yes, QuarantineReason: "x"})
		require.NoError(t, err)
	}
	live := mk("live")                   // dispatched, holds capacity
	deletingUncertain := mk("uncertain") // dispatched, then deleted, cleanup unconfirmed
	pending := mk("pending")             // recorded, never admitted: holds no capacity
	released := mk("released")           // deleted and released: done
	deletingNever := mk("never")         // deleted before any dispatch, not yet released
	attempt(live)
	no := false
	_, err0 := st.TransitionDesktop(ctx, live.ID, store.DesktopWriteGuard{
		AllocationID: live.AllocationID, Incarnation: 1, OperationID: live.OperationID,
		PermittedStatuses: []string{store.DesktopStatusProvisioning}, AllowQuarantined: true,
	}, store.DesktopTransition{Status: store.DesktopStatusRunning, DispatchState: store.DesktopDispatchConfirmed, Quarantine: &no})
	require.NoError(t, err0)
	attempt(deletingUncertain)
	for _, d := range []*store.Desktop{deletingUncertain, released, deletingNever} {
		_, err := st.MarkDesktopDeleting(ctx, d.ID, time.Now())
		require.NoError(t, err)
	}
	_, _, err := st.MarkDesktopCapacityReleased(ctx, released.ID)
	require.NoError(t, err)

	rows, err := st.ListDesktopsByBroker(ctx, "b1")
	require.NoError(t, err)
	var got []string
	for _, r := range rows {
		got = append(got, r.ID)
	}
	assert.ElementsMatch(t, []string{live.ID, deletingUncertain.ID, deletingNever.ID}, got)
	assert.NotContains(t, got, pending.ID, "a create that was never admitted holds no capacity")
	assert.NotContains(t, got, released.ID)
	uncertain, err := st.GetDesktop(ctx, deletingUncertain.ID)
	require.NoError(t, err)
	assert.True(t, uncertain.Quarantined, "an uncertain deleting row stays quarantined and listed through restart")
}
