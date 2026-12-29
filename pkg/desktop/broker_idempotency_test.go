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

package desktop

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newIdempotencyManager(t *testing.T, max int, factoryCalls *atomic.Int64) *BrokerDesktopManager {
	t.Helper()
	m := NewBrokerDesktopManager(BrokerDesktopConfig{
		BrokerID: "b1", TargetID: "linux:b1",
		SupportedWorkloads: []string{"desktops"}, EnabledWorkloads: []string{"desktops"}, MaxDesktops: max,
		SourceFactory: func(ctx context.Context, desktopID, allocationID string) (CaptureSource, error) {
			if factoryCalls != nil {
				factoryCalls.Add(1)
			}
			return NewSyntheticCaptureSource(MakeLiveTestFrame(32, 24, 1, 0x42)), nil
		},
	})
	t.Cleanup(func() { _ = m.Close() })
	return m
}

func specFor(op, alloc, dsk string) CreateSpec {
	return CreateSpec{OperationID: op, AllocationID: alloc, Incarnation: 1, ProjectID: "p", DesktopID: dsk, Name: "n", SessionGen: 1, ControlGen: 1}
}

func TestBrokerCreate_DuplicateDeliveryCoalescesOnOperationAndAllocation(t *testing.T) {
	var factory atomic.Int64
	m := newIdempotencyManager(t, 3, &factory)
	spec := specFor("op-1", "alloc-1", "dsk-1")

	var wg sync.WaitGroup
	allocs := make([]*BrokerAllocation, 8)
	for i := range allocs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			a, err := m.Create(context.Background(), spec)
			assert.NoError(t, err)
			allocs[i] = a
		}(i)
	}
	wg.Wait()
	for _, a := range allocs {
		require.Same(t, allocs[0], a)
	}
	used, _, _ := m.CapacitySnapshot()
	assert.Equal(t, 1, used, "one slot for any number of exact deliveries")
	assert.EqualValues(t, 1, factory.Load(), "one capture source")
	assert.Equal(t, AllocationLive, m.Presence("alloc-1"))

	again, err := m.Create(context.Background(), spec)
	require.NoError(t, err)
	assert.Same(t, allocs[0], again)
}

func TestBrokerCreate_MismatchedReuseIsRejected(t *testing.T) {
	m := newIdempotencyManager(t, 4, nil)
	_, err := m.Create(context.Background(), specFor("op-1", "alloc-1", "dsk-1"))
	require.NoError(t, err)

	cases := map[string]CreateSpec{
		"operation with another allocation":  specFor("op-1", "alloc-2", "dsk-1"),
		"operation with another desktop":     specFor("op-1", "alloc-1", "dsk-2"),
		"allocation under another operation": specFor("op-2", "alloc-1", "dsk-1"),
		"desktop under another allocation":   specFor("op-3", "alloc-3", "dsk-1"),
	}
	for name, spec := range cases {
		_, err := m.Create(context.Background(), spec)
		assert.ErrorIs(t, err, ErrOperationMismatch, name)
	}
	renamed := specFor("op-1", "alloc-1", "dsk-1")
	renamed.Name = "renamed"
	_, err = m.Create(context.Background(), renamed)
	assert.ErrorIs(t, err, ErrOperationMismatch, "changed parameters")

	used, _, _ := m.CapacitySnapshot()
	assert.Equal(t, 1, used, "rejected reuse reserves nothing")
}

func TestBrokerCreate_ReleasedOrCancelledAllocationIsNeverResurrected(t *testing.T) {
	m := newIdempotencyManager(t, 2, nil)
	spec := specFor("op-1", "alloc-1", "dsk-1")
	_, err := m.Create(context.Background(), spec)
	require.NoError(t, err)

	released, err := m.DeleteAllocation("alloc-1")
	require.NoError(t, err)
	require.True(t, released)
	assert.Equal(t, AllocationAbsent, m.Presence("alloc-1"))
	_, err = m.Create(context.Background(), spec)
	assert.ErrorIs(t, err, ErrAllocationReleased)

	// Cancellation that arrives before the create is fenced, and is not proof
	// the allocation never existed in an earlier process life.
	released, err = m.DeleteAllocation("alloc-9")
	require.NoError(t, err)
	assert.False(t, released)
	assert.Equal(t, AllocationUnknown, m.Presence("alloc-9"), "a cancel fence is not proof of absence")
	_, err = m.Create(context.Background(), specFor("op-9", "alloc-9", "dsk-9"))
	assert.ErrorIs(t, err, ErrAllocationReleased)

	used, _, releases := m.CapacitySnapshot()
	assert.Equal(t, 0, used)
	assert.Equal(t, 1, releases, "capacity released once")
}

func TestBrokerCreate_EmptyManagerAfterRestartIsUnknownNotAbsent(t *testing.T) {
	old := newIdempotencyManager(t, 2, nil)
	_, err := old.Create(context.Background(), specFor("op-1", "alloc-1", "dsk-1"))
	require.NoError(t, err)

	restarted := newIdempotencyManager(t, 2, nil)
	assert.Equal(t, AllocationUnknown, restarted.Presence("alloc-1"))
	released, err := restarted.DeleteAllocation("alloc-1")
	require.NoError(t, err)
	assert.False(t, released)
	assert.Equal(t, AllocationUnknown, restarted.Presence("alloc-1"), "delete on an empty manager does not prove absence")
}

// barrier releases all n callers together once all have arrived, so the two
// callers are inside create, before any deduplication decision, at the same
// moment on every run.
func barrier(n int) func() {
	var mu sync.Mutex
	arrived := 0
	release := make(chan struct{})
	return func() {
		mu.Lock()
		arrived++
		if arrived == n {
			close(release)
		}
		mu.Unlock()
		<-release
	}
}

// Two callers that are both inside create before either has registered an
// in-flight allocation must still produce one factory call, one slot and one
// allocation. Before the fix, ReserveAndCreate checked for an existing
// allocation, dropped the lock and called Create with minted IDs; both callers
// passed that check and each started a source.
func TestConcurrentReserveAndCreate_BothCallersAtAdmissionBoundaryShareOneAllocation(t *testing.T) {
	var factory atomic.Int64
	m := newIdempotencyManager(t, 4, &factory)
	m.beforeAdmitHook = barrier(2)

	var wg sync.WaitGroup
	allocs := make([]*BrokerAllocation, 2)
	errs := make([]error, 2)
	for i := range allocs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			allocs[i], errs[i] = m.ReserveAndCreate(context.Background(), "p", "same-desktop", "n", 1, 1)
		}(i)
	}
	wg.Wait()
	require.NoError(t, errs[0])
	require.NoError(t, errs[1])
	assert.Same(t, allocs[0], allocs[1])
	assert.EqualValues(t, 1, factory.Load(), "one source start")
	used, _, _ := m.CapacitySnapshot()
	assert.Equal(t, 1, used, "one slot")
}

func TestConcurrentManagedCreate_DifferentOperationsForOneDesktopAdmitExactlyOne(t *testing.T) {
	var factory atomic.Int64
	m := newIdempotencyManager(t, 4, &factory)
	m.beforeAdmitHook = barrier(2)

	specs := []CreateSpec{specFor("op-a", "alloc-a", "dsk-1"), specFor("op-b", "alloc-b", "dsk-1")}
	var wg sync.WaitGroup
	allocs := make([]*BrokerAllocation, 2)
	errs := make([]error, 2)
	for i := range specs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			allocs[i], errs[i] = m.Create(context.Background(), specs[i])
		}(i)
	}
	wg.Wait()

	ok := 0
	for i := range errs {
		if errs[i] == nil {
			ok++
		} else {
			assert.ErrorIs(t, errs[i], ErrOperationMismatch)
		}
	}
	assert.Equal(t, 1, ok, "exactly one operation wins the desktop")
	assert.EqualValues(t, 1, factory.Load())
	used, _, _ := m.CapacitySnapshot()
	assert.Equal(t, 1, used)
}

func TestConcurrentManagedCreate_SameOperationAtAdmissionBoundaryCoalesces(t *testing.T) {
	var factory atomic.Int64
	m := newIdempotencyManager(t, 4, &factory)
	m.beforeAdmitHook = barrier(2)

	spec := specFor("op-1", "alloc-1", "dsk-1")
	var wg sync.WaitGroup
	allocs := make([]*BrokerAllocation, 2)
	errs := make([]error, 2)
	for i := range allocs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			allocs[i], errs[i] = m.Create(context.Background(), spec)
		}(i)
	}
	wg.Wait()
	require.NoError(t, errs[0])
	require.NoError(t, errs[1])
	assert.Same(t, allocs[0], allocs[1])
	assert.EqualValues(t, 1, factory.Load())
	used, _, _ := m.CapacitySnapshot()
	assert.Equal(t, 1, used)
}

// pausedFactory lets a test hold the first source start inside the factory and
// choose its outcome, counting every invocation.
type pausedFactory struct {
	calls   atomic.Int64
	entered chan struct{}
	release chan struct{}
	failure error
}

func newPausedFactory() *pausedFactory {
	return &pausedFactory{entered: make(chan struct{}, 8), release: make(chan struct{})}
}

func (p *pausedFactory) factory(ctx context.Context, desktopID, allocationID string) (CaptureSource, error) {
	p.calls.Add(1)
	p.entered <- struct{}{}
	<-p.release
	if p.failure != nil {
		return nil, p.failure
	}
	return NewSyntheticCaptureSource(MakeLiveTestFrame(32, 24, 1, 0x42)), nil
}

func newPausedManager(t *testing.T, pf *pausedFactory, binding ProjectBinding) *BrokerDesktopManager {
	t.Helper()
	m := NewBrokerDesktopManager(BrokerDesktopConfig{
		BrokerID: "b1", TargetID: "linux:b1",
		SupportedWorkloads: []string{"desktops"}, EnabledWorkloads: []string{"desktops"}, MaxDesktops: 4,
		SourceFactory: pf.factory, Binding: binding,
	})
	t.Cleanup(func() { _ = m.Close() })
	return m
}

type result struct {
	alloc *BrokerAllocation
	err   error
}

func async(f func() (*BrokerAllocation, error)) <-chan result {
	ch := make(chan result, 1)
	go func() {
		a, err := f()
		ch <- result{a, err}
	}()
	return ch
}

func slots(m *BrokerDesktopManager) int { u, _, _ := m.CapacitySnapshot(); return u }

func TestMixedAPI_LegacyFirstInFlight_ConflictingManagedRefusedBeforeSlotOrFactory(t *testing.T) {
	pf := newPausedFactory()
	m := newPausedManager(t, pf, nil)
	legacy := async(func() (*BrokerAllocation, error) {
		return m.ReserveAndCreate(context.Background(), "p", "dsk-1", "n", 1, 1)
	})
	<-pf.entered

	_, err := m.Create(context.Background(), specFor("op-m", "alloc-m", "dsk-1"))
	assert.ErrorIs(t, err, ErrOperationMismatch, "a desktop-only match cannot authorize a managed allocation")
	assert.EqualValues(t, 1, pf.calls.Load(), "refused before any factory call")
	assert.Equal(t, 1, slots(m), "refused before any slot")

	close(pf.release)
	r := <-legacy
	require.NoError(t, r.err)
	assert.Equal(t, 1, slots(m))
	assert.EqualValues(t, 1, pf.calls.Load())
}

func TestMixedAPI_ManagedFirstInFlight_LegacyCannotShareOrBlockOnIt(t *testing.T) {
	pf := newPausedFactory()
	m := newPausedManager(t, pf, nil)
	spec := specFor("op-m", "alloc-m", "dsk-1")
	managed := async(func() (*BrokerAllocation, error) { return m.Create(context.Background(), spec) })
	<-pf.entered

	_, err := m.ReserveAndCreate(context.Background(), "p", "dsk-1", "n", 1, 1)
	assert.ErrorIs(t, err, ErrOperationMismatch, "returns immediately: no desktop-only share of a managed claim")
	assert.EqualValues(t, 1, pf.calls.Load())
	assert.Equal(t, 1, slots(m))

	close(pf.release)
	r := <-managed
	require.NoError(t, r.err)
	assert.Equal(t, "alloc-m", r.alloc.AllocationID)

	// Also refused once the managed allocation is live.
	_, err = m.ReserveAndCreate(context.Background(), "p", "dsk-1", "n", 1, 1)
	assert.ErrorIs(t, err, ErrOperationMismatch)
	assert.Equal(t, 1, slots(m))
}

func TestManagedCreate_ConflictingInFlightRefusedAndExactReplayShares(t *testing.T) {
	pf := newPausedFactory()
	m := newPausedManager(t, pf, nil)
	spec := specFor("op-a", "alloc-a", "dsk-1")
	first := async(func() (*BrokerAllocation, error) { return m.Create(context.Background(), spec) })
	<-pf.entered

	_, err := m.Create(context.Background(), specFor("op-b", "alloc-b", "dsk-1"))
	assert.ErrorIs(t, err, ErrOperationMismatch)
	_, err = m.Create(context.Background(), specFor("op-a", "alloc-other", "dsk-1"))
	assert.ErrorIs(t, err, ErrOperationMismatch)
	assert.EqualValues(t, 1, pf.calls.Load(), "conflicts never reach the factory")
	assert.Equal(t, 1, slots(m), "conflicts never take a slot")

	replay := async(func() (*BrokerAllocation, error) { return m.Create(context.Background(), spec) })
	close(pf.release)
	a, b := <-first, <-replay
	require.NoError(t, a.err)
	require.NoError(t, b.err)
	assert.Same(t, a.alloc, b.alloc, "exact replay shares the pending result")
	assert.EqualValues(t, 1, pf.calls.Load())
	assert.Equal(t, 1, slots(m))
}

func TestLegacyReserve_CompatibleCallersShareInFlightAndShareItsFailure(t *testing.T) {
	pf := newPausedFactory()
	pf.failure = errors.New("source start failed")
	m := newPausedManager(t, pf, nil)
	joined := make(chan struct{})
	m.joinedPendingHook = func() { close(joined) }
	first := async(func() (*BrokerAllocation, error) {
		return m.ReserveAndCreate(context.Background(), "p", "dsk-1", "n", 1, 1)
	})
	<-pf.entered
	second := async(func() (*BrokerAllocation, error) {
		return m.ReserveAndCreate(context.Background(), "p", "dsk-1", "n", 1, 1)
	})
	<-joined // the second caller is registered as a waiter on the in-flight claim
	close(pf.release)
	a, b := <-first, <-second
	require.Error(t, a.err)
	assert.Equal(t, a.err, b.err, "the waiter receives the same failure")
	assert.EqualValues(t, 1, pf.calls.Load())
	assert.Equal(t, 0, slots(m), "failure returns the slot once")
}

type onlyProjectBinding struct{ project string }

func (b onlyProjectBinding) Admit(projectID string) error {
	if projectID != b.project {
		return ErrProjectBindingMismatch
	}
	return nil
}
func (onlyProjectBinding) Retire() error        { return nil }
func (onlyProjectBinding) SourceVerified() bool { return true }

func TestEligibilityIsEnforcedBeforeSharingAnInFlightOrLiveAllocation(t *testing.T) {
	pf := newPausedFactory()
	m := newPausedManager(t, pf, onlyProjectBinding{project: "p"})
	first := async(func() (*BrokerAllocation, error) {
		return m.ReserveAndCreate(context.Background(), "p", "dsk-1", "n", 1, 1)
	})
	<-pf.entered

	_, err := m.ReserveAndCreate(context.Background(), "intruder", "dsk-1", "n", 1, 1)
	assert.ErrorIs(t, err, ErrProjectBindingMismatch, "in flight")
	_, err = m.Create(context.Background(), CreateSpec{OperationID: "o", AllocationID: "a", Incarnation: 1, ProjectID: "intruder", DesktopID: "dsk-1", Name: "n"})
	assert.ErrorIs(t, err, ErrProjectBindingMismatch)

	close(pf.release)
	require.NoError(t, (<-first).err)
	_, err = m.ReserveAndCreate(context.Background(), "intruder", "dsk-1", "n", 1, 1)
	assert.ErrorIs(t, err, ErrProjectBindingMismatch, "live")
	assert.EqualValues(t, 1, pf.calls.Load())
	assert.Equal(t, 1, slots(m))
}

// A cleanup for an earlier, already-finished claim must not clear a newer
// claim of the same desktop: indexes, slot and in-flight registration stay.
func TestLateCleanupOfEarlierClaimCannotClearNewerClaim(t *testing.T) {
	pf := newPausedFactory()
	pf.failure = errors.New("first attempt fails")
	m := newPausedManager(t, pf, nil)

	// Attempt A claims and fails; capture its claim for a late, duplicate cleanup.
	specA := specFor("op-a", "alloc-a", "dsk-1")
	var staleA *claim
	m.mu.Lock()
	// Register A the same way create does, without running a factory.
	slotA := m.reserveSlotLocked(specA.AllocationID, specA.ProjectID, specA.DesktopID, specA.Incarnation, slotPending)
	staleA = &claim{spec: specA, pend: &pendingAllocation{ready: make(chan struct{}), spec: specA, owner: slotA.owner}, rec: &opRecord{spec: specA}}
	m.pending[specA.DesktopID] = staleA.pend
	m.pendingByAlloc[specA.AllocationID] = staleA.pend
	m.ops[specA.OperationID] = staleA.rec
	m.allocOps[specA.AllocationID] = specA.OperationID
	m.mu.Unlock()
	require.True(t, m.abortClaim(staleA, errors.New("cancelled")))
	assert.Equal(t, 0, slots(m))

	// Attempt B (new operation, same desktop) is now in flight.
	pf.failure = nil
	specB := specFor("op-b", "alloc-b", "dsk-1")
	b := async(func() (*BrokerAllocation, error) { return m.Create(context.Background(), specB) })
	<-pf.entered

	// The late duplicate cleanup of A arrives now.
	assert.False(t, m.abortClaim(staleA, errors.New("late")), "A no longer owns anything")
	assert.Equal(t, 1, slots(m), "B's slot is intact")
	assert.Equal(t, AllocationLive, m.Presence("alloc-b"), "B is still registered in flight")
	_, err := m.Create(context.Background(), specFor("op-c", "alloc-c", "dsk-1"))
	assert.ErrorIs(t, err, ErrOperationMismatch, "B's desktop claim still blocks a conflicting create")

	close(pf.release)
	r := <-b
	require.NoError(t, r.err)
	assert.Equal(t, "alloc-b", r.alloc.AllocationID)
	assert.Equal(t, 1, slots(m))
}
