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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// gateFactory holds chosen allocations' source creation at an entered/release
// barrier; every other allocation starts at once.
type gateFactory struct {
	mu    sync.Mutex
	gates map[string]*factoryGate
}

type factoryGate struct {
	entered chan struct{}
	release chan struct{}
	err     error
}

func newGateFactory() *gateFactory { return &gateFactory{gates: map[string]*factoryGate{}} }

func (g *gateFactory) hold(alloc string) *factoryGate {
	g.mu.Lock()
	defer g.mu.Unlock()
	fg := &factoryGate{entered: make(chan struct{}), release: make(chan struct{})}
	g.gates[alloc] = fg
	return fg
}

func (g *gateFactory) factory(_ context.Context, _, alloc string) (CaptureSource, error) {
	g.mu.Lock()
	fg := g.gates[alloc]
	g.mu.Unlock()
	if fg != nil {
		close(fg.entered)
		<-fg.release
		if fg.err != nil {
			return nil, fg.err
		}
	}
	return NewSyntheticCaptureSource(MakeLiveTestFrame(32, 24, 1, 0x42)), nil
}

func (fg *factoryGate) waitEntered(t *testing.T) {
	t.Helper()
	select {
	case <-fg.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("factory was never entered")
	}
}

func (e *mgmtEnv) gate(g *gateFactory) { e.mgr.cfg.SourceFactory = g.factory }

func (e *mgmtEnv) running(alloc string) ProviderEntry {
	return ProviderEntry{AllocationID: alloc, DesktopID: "d-" + alloc, ProjectID: "p1", Incarnation: 1, Running: true}
}

func (e *mgmtEnv) used() int { u, _, _ := e.mgr.CapacitySnapshot(); return u }

func (e *mgmtEnv) createAsync(alloc string, rev int64) chan error {
	done := make(chan error, 1)
	go func() { _, err := e.do(e.cmd(VerbCreate, alloc, 1, rev)); done <- err }()
	return done
}

// A create whose source is still starting holds one slot. Provider inventory
// that already lists its workload, taken against a stale or empty Hub record,
// neither quarantines it nor charges it again, across every way the create ends.
func TestSlots_InFlightCreateIsNotQuarantinedOrDoubleChargedByInventory(t *testing.T) {
	for _, path := range []string{"late-completion", "factory-failure"} {
		t.Run(path, func(t *testing.T) {
			e := newMgmtEnv(t, 2)
			_, err := e.reconcile()
			require.NoError(t, err)
			g := newGateFactory()
			e.gate(g)
			a := g.hold("a9")
			if path == "factory-failure" {
				a.err = errors.New("source unavailable")
			}
			e.prov.put(e.running("a9"))
			done := e.createAsync("a9", 2)
			a.waitEntered(t)
			require.Equal(t, 1, e.used())

			for i := 0; i < 3; i++ {
				// Empty, then stale, Hub expectations: neither lists a9.
				exp := []ExpectedAllocation{}
				if i == 1 {
					exp = append(exp, ExpectedAllocation{AllocationID: "other", DesktopID: "d-other", ProjectID: "p1", Incarnation: 1, Revision: 1})
				}
				_, err = e.reconcile(exp...)
				require.NoError(t, err)
				assert.Empty(t, e.mgr.Quarantined(), "round %d: the in-flight create was quarantined", i)
				assert.Equal(t, 1, e.used(), "round %d", i)
			}

			// B fits beside A; C does not.
			_, err = e.do(e.cmd(VerbCreate, "b1x", 1, 2))
			require.NoError(t, err)
			assert.Equal(t, 2, e.used())
			_, err = e.do(e.cmd(VerbCreate, "c1x", 1, 2))
			assert.ErrorIs(t, err, ErrDesktopCapacityExhausted)
			assert.Equal(t, 2, e.used())

			close(a.release)
			err = <-done
			if path == "factory-failure" {
				require.Error(t, err)
				assert.Equal(t, 1, e.used(), "the failed create gave back exactly its own slot")
				// Its workload is still in the provider and now nobody owns it.
				_, err = e.reconcile()
				require.NoError(t, err)
				assert.ElementsMatch(t, []string{"a9"}, e.mgr.Quarantined())
				assert.Equal(t, 2, e.used())
				return
			}
			require.NoError(t, err)
			assert.Empty(t, e.mgr.Quarantined())
			assert.Equal(t, 2, e.used())

			// Cleanup frees exactly one and the slot is reusable.
			res, err := e.do(e.cmd(VerbDelete, "a9", 1, 3))
			require.NoError(t, err)
			assert.True(t, res.Released)
			used, _, rel := e.mgr.CapacitySnapshot()
			assert.Equal(t, [2]int{1, 1}, [2]int{used, rel})
			_, err = e.do(e.cmd(VerbCreate, "c1x", 1, 2))
			require.NoError(t, err)
			assert.Equal(t, 2, e.used())
		})
	}
}

// A genuinely unattributed workload is still quarantined beside an in-flight
// create, and holds its own slot.
func TestSlots_UnattributedWorkloadStillQuarantinedBesideInFlightCreate(t *testing.T) {
	e := newMgmtEnv(t, 3)
	_, err := e.reconcile()
	require.NoError(t, err)
	g := newGateFactory()
	e.gate(g)
	a := g.hold("a9")
	e.prov.put(e.running("a9"))
	e.prov.put(e.running("stray"))
	done := e.createAsync("a9", 2)
	a.waitEntered(t)
	_, err = e.reconcile()
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"stray"}, e.mgr.Quarantined())
	assert.Equal(t, 2, e.used())
	close(a.release)
	require.NoError(t, <-done)
	assert.Equal(t, 2, e.used())
}

// The same desktop under another allocation is a different workload: it is
// quarantined, holds its own slot, and does not borrow the in-flight claim.
func TestSlots_SameDesktopOtherAllocationIsADistinctWorkload(t *testing.T) {
	e := newMgmtEnv(t, 3)
	_, err := e.reconcile()
	require.NoError(t, err)
	g := newGateFactory()
	e.gate(g)
	a := g.hold("a1")
	e.prov.put(e.running("a1"))
	other := e.running("a1-other")
	other.DesktopID = "d-a1"
	e.prov.put(other)
	done := e.createAsync("a1", 2)
	a.waitEntered(t)

	_, err = e.reconcile()
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"a1-other"}, e.mgr.Quarantined())
	assert.Equal(t, 2, e.used())
	close(a.release)
	require.NoError(t, <-done)
	assert.Equal(t, 2, e.used())
	_, err = e.reconcile()
	require.NoError(t, err)
	assert.Equal(t, 2, e.used())
}

// A provider row for an in-flight allocation that carries another identity is
// a true mismatch: it is quarantined, never mistaken for the create's workload.
func TestSlots_InFlightIdentityMismatchIsQuarantinedWithoutSecondCharge(t *testing.T) {
	e := newMgmtEnv(t, 2)
	_, err := e.reconcile()
	require.NoError(t, err)
	g := newGateFactory()
	e.gate(g)
	a := g.hold("a1")
	foreign := e.running("a1")
	foreign.ProjectID = "someone-else"
	e.prov.put(foreign)
	done := e.createAsync("a1", 2)
	a.waitEntered(t)
	_, err = e.reconcile()
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"a1"}, e.mgr.Quarantined())
	assert.Equal(t, 1, e.used(), "one allocation, one slot, however many records name it")
	close(a.release)
	require.NoError(t, <-done)
	assert.Equal(t, 1, e.used())
}

// Start owns its slot before any provider work, so neither a concurrent
// admission nor an inventory can take it, and a start that never publishes
// gives it back only when the workload is confirmed stopped.
func TestSlots_StartReservesBeforeProviderWork(t *testing.T) {
	for _, outcome := range []string{"publishes", "fails-confirmed-stop", "fails-unconfirmed-stop"} {
		t.Run(outcome, func(t *testing.T) {
			e := newMgmtEnv(t, 1)
			e.created("a1")
			_, err := e.do(e.cmd(VerbStop, "a1", 1, 3))
			require.NoError(t, err)
			require.Zero(t, e.used())

			g := newGateFactory()
			e.gate(g)
			a := g.hold("a1")
			if outcome != "publishes" {
				a.err = errors.New("source unavailable")
			}
			if outcome == "fails-unconfirmed-stop" {
				e.prov.stopHook = func() error { return errors.New("provider stop failed") }
			}
			done := make(chan error, 1)
			go func() { _, err := e.do(e.cmd(VerbStart, "a1", 2, 4)); done <- err }()
			a.waitEntered(t)

			assert.Equal(t, 1, e.used(), "the starting slot is held before publication")
			_, err = e.do(e.cmd(VerbCreate, "other", 1, 2))
			assert.ErrorIs(t, err, ErrDesktopCapacityExhausted)
			_, err = e.reconcile()
			require.NoError(t, err)
			assert.Empty(t, e.mgr.Quarantined())
			assert.Equal(t, 1, e.used())

			close(a.release)
			err = <-done
			switch outcome {
			case "publishes":
				require.NoError(t, err)
				assert.Equal(t, 1, e.used())
			case "fails-confirmed-stop":
				require.Error(t, err)
				assert.Zero(t, e.used())
			default:
				assert.ErrorIs(t, err, ErrProviderUnconfirmed)
				assert.Equal(t, 1, e.used(), "an unconfirmed rollback keeps the slot")
			}
		})
	}
}

// A stop the provider could not confirm keeps its slot, and a later Start takes
// that slot over instead of charging a second one.
func TestSlots_UnconfirmedStopKeepsSlotAndStartDoesNotChargeTwice(t *testing.T) {
	e := newMgmtEnv(t, 1)
	e.created("a1")
	e.prov.stopHook = func() error { return errors.New("provider stop failed") }
	_, err := e.do(e.cmd(VerbStop, "a1", 1, 3))
	require.ErrorIs(t, err, ErrProviderUnconfirmed)
	assert.Equal(t, 1, e.used())

	e.prov.stopHook = nil
	g := newGateFactory()
	e.gate(g)
	a := g.hold("a1")
	done := make(chan error, 1)
	go func() { _, err := e.do(e.cmd(VerbStart, "a1", 2, 4)); done <- err }()
	a.waitEntered(t)
	assert.Equal(t, 1, e.used(), "no second charge for the same workload")
	close(a.release)
	require.NoError(t, <-done)
	assert.Equal(t, 1, e.used())
}

// A running workload the Hub attributes keeps its slot when the re-attach
// fails, repeated inventory never charges it again, and a later successful
// attach transfers the same slot.
func TestSlots_AdoptionFailureRetainsRunningClaimWithoutRecharge(t *testing.T) {
	e := newMgmtEnv(t, 2)
	e.prov.put(e.running("a1"))
	exp := ExpectedAllocation{AllocationID: "a1", DesktopID: "d-a1", ProjectID: "p1", Incarnation: 1, Revision: 2, Name: "n"}
	g := newGateFactory()
	e.gate(g)
	a := g.hold("a1")
	a.err = errors.New("attach failed")
	close(a.release)
	// The factory is entered once per attach; closing entered is the gate's.
	for i := 0; i < 3; i++ {
		_, err := e.reconcile(exp)
		require.NoError(t, err)
		assert.Equal(t, 1, e.used(), "round %d", i)
		assert.ElementsMatch(t, []string{"a1"}, e.mgr.Quarantined())
		g.mu.Lock()
		g.gates["a1"] = &factoryGate{entered: make(chan struct{}), release: make(chan struct{}), err: errors.New("attach failed")}
		close(g.gates["a1"].release)
		g.mu.Unlock()
	}
	g.mu.Lock()
	delete(g.gates, "a1")
	g.mu.Unlock()
	_, err := e.reconcile(exp)
	require.NoError(t, err)
	assert.Empty(t, e.mgr.Quarantined())
	assert.Equal(t, 1, e.used())
	_, err = e.reconcile(exp)
	require.NoError(t, err)
	assert.Equal(t, 1, e.used(), "repeated adoption charges nothing")
}

// Repeated warm inventory and a cold one give one slot per distinct workload.
func TestSlots_WarmAndColdInventoryChargeOncePerDistinctWorkload(t *testing.T) {
	e := newMgmtEnv(t, 3)
	e.prov.put(e.running("a1"))
	sameDesktop := e.running("a1b")
	sameDesktop.DesktopID = "d-a1"
	e.prov.put(sameDesktop)
	e.prov.put(e.running("stray"))
	exp := ExpectedAllocation{AllocationID: "a1", DesktopID: "d-a1", ProjectID: "p1", Incarnation: 1, Revision: 2, Name: "n"}

	for i := 0; i < 3; i++ {
		_, err := e.reconcile(exp)
		require.NoError(t, err)
		assert.Equal(t, 3, e.used(), "warm round %d", i)
		assert.ElementsMatch(t, []string{"a1b", "stray"}, e.mgr.Quarantined())
	}
	// A cold boot over the same provider reaches the same occupancy.
	e.boot(3, e.prov)
	for i := 0; i < 2; i++ {
		_, err := e.reconcile(exp)
		require.NoError(t, err)
		assert.Equal(t, 3, e.used(), "cold round %d", i)
	}
	_, err := e.do(e.cmd(VerbCreate, "fourth", 1, 2))
	assert.ErrorIs(t, err, ErrDesktopCapacityExhausted)
}

// Two rows claiming one allocation cannot be told from one workload listed
// twice: the inventory is refused in either order, prior claims are kept,
// admission and commands on the allocation are fenced, and nothing is deleted.
func TestSlots_DuplicateProviderRowsAreAmbiguousInEitherOrder(t *testing.T) {
	for _, first := range []bool{false, true} {
		name := "dup-last"
		if first {
			name = "dup-first"
		}
		t.Run(name, func(t *testing.T) {
			e := newMgmtEnv(t, 3)
			e.created("a1")
			dup := e.running("a1")
			dup.Running = false
			dup.ProjectID = "p-other"
			e.prov.mu.Lock()
			e.prov.dupes, e.prov.dupFirst = []ProviderEntry{dup}, first
			e.prov.mu.Unlock()

			_, err := e.reconcile(ExpectedAllocation{AllocationID: "a1", DesktopID: "d-a1", ProjectID: "p1", Incarnation: 1, Revision: 2})
			require.ErrorIs(t, err, ErrInventoryAmbiguous)
			assert.Equal(t, 1, e.used(), "the prior claim is retained")
			assert.Empty(t, e.mgr.Quarantined(), "neither row was chosen")
			assert.Equal(t, AllocationLive, e.mgr.Presence("a1"))

			_, err = e.do(e.cmd(VerbCreate, "b1x", 1, 2))
			assert.ErrorIs(t, err, ErrInventoryAmbiguous, "new admission is fenced")
			for _, verb := range []ManagementVerb{VerbStop, VerbDelete} {
				_, err = e.do(e.cmd(verb, "a1", 1, 3))
				assert.ErrorIs(t, err, ErrInventoryAmbiguous, string(verb))
			}
			e.prov.mu.Lock()
			assert.Empty(t, e.prov.destroyed, "nothing is deleted by label")
			assert.Zero(t, e.prov.stops)
			e.prov.mu.Unlock()
			assert.Zero(t, e.mgr.AllocationReleaseCount("a1"))

			// Once the provider lists it once, the broker resumes.
			e.prov.mu.Lock()
			e.prov.dupes = nil
			e.prov.mu.Unlock()
			_, err = e.reconcile(ExpectedAllocation{AllocationID: "a1", DesktopID: "d-a1", ProjectID: "p1", Incarnation: 1, Revision: 2})
			require.NoError(t, err)
			_, err = e.do(e.cmd(VerbCreate, "b1x", 1, 2))
			require.NoError(t, err)
			assert.Equal(t, 2, e.used())
		})
	}
}

// A quarantined workload's running state follows the provider: a stopped one
// holds no slot, one seen running consumes capacity, and repeating the same
// observation never charges twice.
func TestSlots_QuarantineRunningStateFollowsProvider(t *testing.T) {
	e := newMgmtEnv(t, 2)
	stray := e.running("stray")
	stray.Running = false
	e.prov.put(stray)
	for i := 0; i < 2; i++ {
		_, err := e.reconcile()
		require.NoError(t, err)
		assert.Zero(t, e.used(), "a confirmed-stopped unknown holds no running slot")
		assert.ElementsMatch(t, []string{"stray"}, e.mgr.Quarantined())
	}
	stray.Running = true
	e.prov.put(stray)
	for i := 0; i < 2; i++ {
		_, err := e.reconcile()
		require.NoError(t, err)
		assert.Equal(t, 1, e.used(), "newly observed running consumes capacity")
	}
	stray.Running = false
	e.prov.put(stray)
	_, err := e.reconcile()
	require.NoError(t, err)
	assert.Zero(t, e.used())
}

// An inventory taken before a create completed and was deleted cannot
// reinstall the released slot: it is discarded and taken afresh.
func TestSlots_InventoryOverlappingDeleteCannotReinstallReleasedSlot(t *testing.T) {
	e := newMgmtEnv(t, 2)
	e.created("a2")
	var once sync.Once
	var delErr error
	e.prov.mu.Lock()
	e.prov.invHook = func() {
		once.Do(func() {
			e.prov.mu.Lock()
			hook := e.prov.invHook
			e.prov.invHook = nil
			e.prov.mu.Unlock()
			_, delErr = e.do(e.cmd(VerbDelete, "a2", 1, 3))
			e.prov.mu.Lock()
			e.prov.invHook = hook
			e.prov.mu.Unlock()
		})
	}
	e.prov.mu.Unlock()
	// a2 is live when the snapshot is taken and gone when it is applied; the
	// Hub's expectation does not list it, so it is outside the locked set.
	_, err := e.reconcile()
	require.NoError(t, err)
	require.NoError(t, delErr)
	assert.Empty(t, e.mgr.Quarantined(), "the deleted workload was quarantined from a stale snapshot")
	assert.Zero(t, e.used())
	assert.Equal(t, 1, e.mgr.AllocationReleaseCount("a2"))
}

// The finite accounting oracle: every local state against every Hub
// expectation and every provider observation. For each cell it asserts the
// claim count, owner continuity for pending and starting claims, whether the
// workload is quarantined, the admission that follows, and that a repeated
// snapshot changes nothing.
func TestSlots_AccountingMatrix(t *testing.T) {
	locals := []string{"none", "pending", "starting", "live", "stopped", "quarantined"}
	exps := []string{"match", "mismatch", "absent"}
	provs := []string{"running", "stopped", "absent"}

	wantUsed := func(local, prov string) int {
		switch local {
		case "none":
			if prov == "running" {
				return 1
			}
			return 0
		case "pending", "starting", "live":
			return 1
		case "stopped":
			if prov == "running" {
				return 1
			}
			return 0
		default: // quarantined
			if prov == "stopped" {
				return 0
			}
			return 1
		}
	}
	wantQuarantined := func(local, exp, prov string) bool {
		switch local {
		case "none":
			return prov != "absent" && exp != "match"
		case "quarantined":
			if prov == "absent" {
				return true
			}
			return exp != "match"
		default:
			return false
		}
	}

	for _, local := range locals {
		for _, exp := range exps {
			for _, prov := range provs {
				local, exp, prov := local, exp, prov
				t.Run(local+"/"+exp+"/"+prov, func(t *testing.T) {
					e := newMgmtEnv(t, 1)
					_, err := e.reconcile()
					require.NoError(t, err)
					g := newGateFactory()
					e.gate(g)
					ctx := context.Background()
					var gate *factoryGate
					var finished chan error
					inc := int64(1)

					switch local {
					case "pending":
						gate = g.hold("a1")
						e.prov.put(e.running("a1"))
						finished = make(chan error, 1)
						go func() {
							_, err := e.mgr.Create(ctx, *e.cmd(VerbCreate, "a1", 1, 2).Launch)
							finished <- err
						}()
						gate.waitEntered(t)
					case "live":
						e.created("a1")
					case "stopped", "starting":
						e.created("a1")
						_, err := e.do(e.cmd(VerbStop, "a1", 1, 3))
						require.NoError(t, err)
						if local == "starting" {
							inc = 2
							gate = g.hold("a1")
							finished = make(chan error, 1)
							go func() { _, err := e.mgr.startAllocation(ctx, e.cmd(VerbStart, "a1", 2, 4)); finished <- err }()
							gate.waitEntered(t)
						}
					case "quarantined":
						e.prov.put(e.running("a1"))
						_, err := e.reconcile()
						require.NoError(t, err)
						require.Equal(t, []string{"a1"}, e.mgr.Quarantined())
					}

					// The provider's observation for this round.
					switch prov {
					case "absent":
						e.prov.mu.Lock()
						delete(e.prov.entries, "a1")
						e.prov.mu.Unlock()
					default:
						entry := e.running("a1")
						entry.Incarnation = inc
						entry.Running = prov == "running"
						e.prov.put(entry)
					}

					var expected []ExpectedAllocation
					switch exp {
					case "match":
						expected = []ExpectedAllocation{{AllocationID: "a1", DesktopID: "d-a1", ProjectID: "p1", Incarnation: inc, Revision: 5, Name: "n"}}
					case "mismatch":
						expected = []ExpectedAllocation{{AllocationID: "a1", DesktopID: "d-a1", ProjectID: "p2", Incarnation: inc, Revision: 5, Name: "n"}}
					}

					var before *slotClaim
					e.mgr.mu.Lock()
					if s := e.mgr.slots["a1"]; s != nil {
						c := *s
						before = &c
					}
					e.mgr.mu.Unlock()

					for round := 0; round < 2; round++ {
						_, err := e.reconcile(expected...)
						require.NoError(t, err, "round %d", round)
						assert.Equal(t, wantUsed(local, prov), e.used(), "claim count, round %d", round)
						assert.Equal(t, wantQuarantined(local, exp, prov), contains(e.mgr.Quarantined(), "a1"), "classification, round %d", round)
						if local == "pending" || local == "starting" {
							e.mgr.mu.Lock()
							s := e.mgr.slots["a1"]
							require.NotNil(t, s)
							assert.Equal(t, before.owner, s.owner, "owner continuity, round %d", round)
							assert.Equal(t, before.kind, s.kind, "kind is never relabelled, round %d", round)
							e.mgr.mu.Unlock()
						}
					}

					// Admission follows the derived occupancy.
					_, err = e.do(e.cmd(VerbCreate, "other", 1, 2))
					if wantUsed(local, prov) == 0 {
						assert.NoError(t, err, "a free slot admits")
					} else {
						assert.ErrorIs(t, err, ErrDesktopCapacityExhausted)
					}

					if gate != nil {
						close(gate.release)
						require.NoError(t, <-finished)
					}
				})
			}
		}
	}
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// A stopped allocation whose workload the provider reports running holds a
// slot, repeated inventory does not charge again, and Stop or Delete gives it
// back exactly once.
func TestSlots_StoppedAllocationObservedRunningHoldsASlot(t *testing.T) {
	for _, path := range []string{"stop", "delete"} {
		t.Run(path, func(t *testing.T) {
			e := newMgmtEnv(t, 2)
			e.created("a1")
			_, err := e.do(e.cmd(VerbStop, "a1", 1, 3))
			require.NoError(t, err)
			require.Zero(t, e.used())

			// The provider reports the workload running again, unasked.
			e.prov.put(e.running("a1"))
			exp := ExpectedAllocation{AllocationID: "a1", DesktopID: "d-a1", ProjectID: "p1", Incarnation: 1, Revision: 3, Name: "n"}
			for i := 0; i < 2; i++ {
				res, err := e.reconcile(exp)
				require.NoError(t, err)
				assert.Equal(t, 1, e.used(), "round %d", i)
				assert.Equal(t, StateLive, res.Inventory[0].State)
				alloc, _ := e.mgr.GetByDesktopID("d-a1")
				assert.Nil(t, alloc.Mux, "observing a run grants no media")
			}
			_, err = e.do(e.cmd(VerbCreate, "b1x", 1, 2))
			require.NoError(t, err)
			_, err = e.do(e.cmd(VerbCreate, "c1x", 1, 2))
			assert.ErrorIs(t, err, ErrDesktopCapacityExhausted)

			if path == "stop" {
				_, err = e.do(e.cmd(VerbStop, "a1", 1, 4))
				require.NoError(t, err)
				assert.Equal(t, 1, e.used())
				e.prov.mu.Lock()
				assert.False(t, e.prov.entries["a1"].Running)
				e.prov.mu.Unlock()
			} else {
				res, err := e.do(e.cmd(VerbDelete, "a1", 1, 4))
				require.NoError(t, err)
				assert.True(t, res.Released)
				assert.Equal(t, 1, e.used())
				assert.Equal(t, 1, e.mgr.AllocationReleaseCount("a1"))
				res, err = e.do(e.cmd(VerbDelete, "a1", 1, 5))
				require.NoError(t, err)
				assert.False(t, res.Released, "a repeated delete adds nothing")
			}
			_, err = e.do(e.cmd(VerbCreate, "c1x", 1, 2))
			require.NoError(t, err, "the freed slot is reusable")
		})
	}
}

// While one attachment is blocked, every other running workload in the same
// inventory is already counted: there is no moment at which capacity looks free.
func TestSlots_QueuedAdoptionIsCountedBehindABlockedAttachment(t *testing.T) {
	e := newMgmtEnv(t, 2)
	_, err := e.reconcile()
	require.NoError(t, err)
	g := newGateFactory()
	e.gate(g)
	a := g.hold("a1")
	e.prov.put(e.running("a1"))
	e.prov.put(e.running("a2"))
	expected := []ExpectedAllocation{
		{AllocationID: "a1", DesktopID: "d-a1", ProjectID: "p1", Incarnation: 1, Revision: 2, Name: "n"},
		{AllocationID: "a2", DesktopID: "d-a2", ProjectID: "p1", Incarnation: 1, Revision: 2, Name: "n"},
	}
	done := make(chan error, 1)
	go func() { _, err := e.reconcile(expected...); done <- err }()
	a.waitEntered(t)
	assert.Equal(t, 2, e.used(), "the queued second workload is already counted")
	_, err = e.do(e.cmd(VerbCreate, "c1x", 1, 2))
	assert.ErrorIs(t, err, ErrDesktopCapacityExhausted)
	close(a.release)
	require.NoError(t, <-done)
	assert.Equal(t, 2, e.used())
	assert.Empty(t, e.mgr.Quarantined())
}

// Running workloads beyond the limit are recorded as they are and admission
// stays closed until occupancy is back under it; nothing is clamped.
func TestSlots_ObservedOverCapacityIsRecordedAndRefusesAdmission(t *testing.T) {
	e := newMgmtEnv(t, 2)
	for _, id := range []string{"x1", "x2", "x3"} {
		e.prov.put(e.running(id))
	}
	_, err := e.reconcile()
	require.NoError(t, err)
	assert.Equal(t, 3, e.used())
	_, err = e.do(e.cmd(VerbCreate, "c1x", 1, 2))
	assert.ErrorIs(t, err, ErrDesktopCapacityExhausted)
}

// Only the owner that took a slot can hand it back: a stale or duplicate
// cleanup does not free a replacement.
func TestSlots_OnlyTheCurrentOwnerReleases(t *testing.T) {
	m := NewBrokerDesktopManager(BrokerDesktopConfig{BrokerID: "b", MaxDesktops: 1})
	m.mu.Lock()
	defer m.mu.Unlock()
	first := m.reserveSlotLocked("a1", "p", "d", 1, slotPending)
	assert.True(t, m.relinquishSlotLocked("a1", first.owner))
	assert.False(t, m.relinquishSlotLocked("a1", first.owner), "a duplicate callback frees nothing")
	second := m.reserveSlotLocked("a1", "p", "d", 1, slotPending)
	assert.False(t, m.relinquishSlotLocked("a1", first.owner), "a late cleanup cannot free the replacement")
	assert.Equal(t, 1, m.usedLocked())
	assert.True(t, m.relinquishSlotLocked("a1", second.owner))
	assert.Zero(t, m.usedLocked())
}
