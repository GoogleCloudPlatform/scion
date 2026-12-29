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
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeProvider struct {
	mu         sync.Mutex
	entries    map[string]ProviderEntry
	invErr     error
	destroyErr error
	// destroyNoop makes Destroy report success without removing the workload.
	destroyNoop bool
	stopErr     error
	// stopHook, when set, is consulted by Stop for an injected failure.
	stopHook  func() error
	stops     int
	starts    int
	destroyed []string
	// dupes are extra rows appended to (or, with dupFirst, prepended to) the
	// inventory, so two rows can claim one allocation in either order.
	dupes    []ProviderEntry
	dupFirst bool
	// invHook runs after an inventory snapshot is taken and before it is
	// returned, outside the provider lock.
	invHook func()
}

func newFakeProvider() *fakeProvider { return &fakeProvider{entries: map[string]ProviderEntry{}} }

func (p *fakeProvider) put(e ProviderEntry) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.entries[e.AllocationID] = e
}

func (p *fakeProvider) Inventory(context.Context) ([]ProviderEntry, error) {
	p.mu.Lock()
	if p.invErr != nil {
		err := p.invErr
		p.mu.Unlock()
		return nil, err
	}
	out := make([]ProviderEntry, 0, len(p.entries))
	for _, e := range p.entries {
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].AllocationID < out[j].AllocationID })
	if p.dupFirst {
		out = append(append([]ProviderEntry{}, p.dupes...), out...)
	} else {
		out = append(out, p.dupes...)
	}
	hook := p.invHook
	p.mu.Unlock()
	if hook != nil {
		hook()
	}
	return out, nil
}

func (p *fakeProvider) Stop(_ context.Context, id string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stopErr != nil {
		return p.stopErr
	}
	if p.stopHook != nil {
		if err := p.stopHook(); err != nil {
			return err
		}
	}
	p.stops++
	e := p.entries[id]
	e.Running = false
	p.entries[id] = e
	return nil
}

func (p *fakeProvider) Start(_ context.Context, id string, incarnation int64) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.starts++
	e := p.entries[id]
	e.Running = true
	e.Incarnation = incarnation
	p.entries[id] = e
	return nil
}

func (p *fakeProvider) Destroy(_ context.Context, id string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.destroyErr != nil {
		return p.destroyErr
	}
	if p.destroyNoop {
		return nil
	}
	p.destroyed = append(p.destroyed, id)
	delete(p.entries, id)
	return nil
}

type mgmtEnv struct {
	t    *testing.T
	mgr  *BrokerDesktopManager
	ep   *ManagementEndpoint
	key  []byte
	prov *fakeProvider
	now  time.Time
}

func newMgmtEnv(t *testing.T, max int) *mgmtEnv {
	t.Helper()
	prov := newFakeProvider()
	e := &mgmtEnv{t: t, key: []byte("0123456789abcdef0123456789abcdef"), prov: prov, now: time.Now()}
	e.boot(max, prov)
	return e
}

// boot starts a fresh broker process over the same provider.
func (e *mgmtEnv) boot(max int, prov Provider) {
	e.mgr = NewBrokerDesktopManager(BrokerDesktopConfig{
		BrokerID: "b1", TargetID: "linux:b1", SupportedWorkloads: []string{"desktops"}, EnabledWorkloads: []string{"desktops"},
		MaxDesktops: max, Provider: prov,
		SourceFactory: func(context.Context, string, string) (CaptureSource, error) {
			return NewSyntheticCaptureSource(MakeLiveTestFrame(32, 24, 1, 0x42)), nil
		},
	})
	e.t.Cleanup(func() { _ = e.mgr.Close() })
	e.ep = NewManagementEndpoint(e.mgr, "b1", e.key)
	e.ep.now = func() time.Time { return e.now }
}

func (e *mgmtEnv) cmd(verb ManagementVerb, alloc string, inc, rev int64) ManagementCommand {
	c := ManagementCommand{Verb: verb, BrokerID: "b1", ProjectID: "p1", DesktopID: "d-" + alloc, AllocationID: alloc, Incarnation: inc, Revision: rev, IssuedAt: e.now}
	if verb == VerbCreate || verb == VerbStart || verb == VerbRestart {
		c.Launch = &CreateSpec{OperationID: "op-" + alloc, AllocationID: alloc, Incarnation: inc, ProjectID: "p1",
			DesktopID: "d-" + alloc, Name: "n", SessionGen: 1, ControlGen: 1, Revision: rev}
	}
	return c
}

func (e *mgmtEnv) do(c ManagementCommand) (ManagementResult, error) {
	return e.ep.Execute(context.Background(), SignManagementCommand(e.key, c))
}

func (e *mgmtEnv) reconcile(exp ...ExpectedAllocation) (ManagementResult, error) {
	return e.do(ManagementCommand{Verb: VerbInventory, BrokerID: "b1", IssuedAt: e.now, Expected: exp})
}

// created provisions alloc through the real create path with a provider entry.
func (e *mgmtEnv) created(alloc string) {
	e.t.Helper()
	if !e.mgr.Reconciled() {
		_, err := e.reconcile()
		require.NoError(e.t, err)
	}
	e.prov.put(ProviderEntry{AllocationID: alloc, DesktopID: "d-" + alloc, ProjectID: "p1", Incarnation: 1, Running: true})
	_, err := e.do(e.cmd(VerbCreate, alloc, 1, 2))
	require.NoError(e.t, err)
}

func TestManagement_AuthenticationAndScope(t *testing.T) {
	e := newMgmtEnv(t, 2)
	e.created("a1")

	forged := SignManagementCommand([]byte("another-key-another-key-another!"), e.cmd(VerbStop, "a1", 1, 3))
	_, err := e.ep.Execute(context.Background(), forged)
	assert.ErrorIs(t, err, ErrCommandUnauthenticated)

	tampered := SignManagementCommand(e.key, e.cmd(VerbInspect, "a1", 1, 3))
	tampered.AllocationID = "a2"
	_, err = e.ep.Execute(context.Background(), tampered)
	assert.ErrorIs(t, err, ErrCommandUnauthenticated)

	unsigned := e.cmd(VerbStop, "a1", 1, 3)
	_, err = e.ep.Execute(context.Background(), unsigned)
	assert.ErrorIs(t, err, ErrCommandUnauthenticated)

	old := e.cmd(VerbInspect, "a1", 1, 3)
	old.IssuedAt = e.now.Add(-time.Hour)
	_, err = e.do(old)
	assert.ErrorIs(t, err, ErrCommandUnauthenticated, "an old signed command is not replayable")

	other := e.cmd(VerbStop, "a1", 1, 3)
	other.BrokerID = "b2"
	_, err = e.do(other)
	assert.ErrorIs(t, err, ErrCommandScope, "a command signed for another broker is refused")

	wrongProject := e.cmd(VerbStop, "a1", 1, 3)
	wrongProject.ProjectID = "p2"
	_, err = e.do(wrongProject)
	assert.ErrorIs(t, err, ErrCommandScope)
	wrongDesktop := e.cmd(VerbDelete, "a1", 1, 3)
	wrongDesktop.DesktopID = "other"
	_, err = e.do(wrongDesktop)
	assert.ErrorIs(t, err, ErrCommandScope)

	used, _, rel := e.mgr.CapacitySnapshot()
	assert.Equal(t, [2]int{1, 0}, [2]int{used, rel}, "no refused command changed the allocation")
	assert.Zero(t, e.prov.stops)
	assert.Empty(t, e.prov.destroyed)
}

func TestManagement_MediaAndUnknownVerbsRejected(t *testing.T) {
	e := newMgmtEnv(t, 2)
	e.created("a1")
	for _, v := range []ManagementVerb{"frame", "capture", "input", "watch", "take", "pass", "viewers", "credential", "participants", "stream"} {
		_, err := e.do(e.cmd(v, "a1", 1, 3))
		assert.ErrorIs(t, err, ErrMediaVerbRejected, string(v))
	}
	_, err := e.do(e.cmd("format-disk", "a1", 1, 3))
	assert.ErrorIs(t, err, ErrUnknownVerb)
	// Even an authenticated media verb for an unauthenticated sender stays an
	// authentication failure first.
	_, err = e.ep.Execute(context.Background(), e.cmd("frame", "a1", 1, 3))
	assert.ErrorIs(t, err, ErrCommandUnauthenticated)
}

func TestManagement_ReadVerbs(t *testing.T) {
	e := newMgmtEnv(t, 2)
	e.created("a1")
	res, err := e.do(e.cmd(VerbInspect, "a1", 1, 3))
	require.NoError(t, err)
	assert.Equal(t, StateLive, res.State)
	assert.True(t, res.ProviderConfirmed)
	res, err = e.do(e.cmd(VerbHealth, "a1", 1, 3))
	require.NoError(t, err)
	assert.Equal(t, StateLive, res.State)
	res, err = e.do(e.cmd(VerbInspect, "nope", 1, 3))
	require.NoError(t, err)
	assert.Equal(t, StateAbsent, res.State, "the provider answered: it does not hold the allocation")
	e.prov.invErr = errors.New("provider down")
	_, err = e.do(e.cmd(VerbInspect, "a1", 1, 3))
	assert.ErrorIs(t, err, ErrProviderUnconfirmed, "a provider outage proves nothing")
}

func TestManagement_OrderingAndFencing(t *testing.T) {
	e := newMgmtEnv(t, 2)
	e.created("a1")

	res, err := e.do(e.cmd(VerbStop, "a1", 1, 5))
	require.NoError(t, err)
	assert.Equal(t, StateStopped, res.State)

	// Duplicate retry: same answer, no second provider effect.
	again, err := e.do(e.cmd(VerbStop, "a1", 1, 5))
	require.NoError(t, err)
	assert.Equal(t, res, again)
	assert.Equal(t, 1, e.prov.stops)

	// A different verb at an already used revision, and any older revision, are stale.
	_, err = e.do(e.cmd(VerbDelete, "a1", 0, 5))
	assert.ErrorIs(t, err, ErrStaleCommand, "older incarnation")
	conflicting := e.cmd(VerbRestart, "a1", 1, 5)
	_, err = e.do(conflicting)
	assert.ErrorIs(t, err, ErrStaleCommand, "revision 5 already carried stop")
	_, err = e.do(e.cmd(VerbStart, "a1", 2, 4))
	assert.ErrorIs(t, err, ErrStaleCommand, "revision 4 predates 5")
	assert.Equal(t, 0, e.prov.starts)
}

func TestManagement_StopStartRotatesIdentityAndRechecksCapacity(t *testing.T) {
	e := newMgmtEnv(t, 1)
	e.created("a1")
	oldAlloc, _ := e.mgr.GetByDesktopID("d-a1")
	require.NotNil(t, oldAlloc.Mux)

	_, err := e.do(e.cmd(VerbStop, "a1", 1, 3))
	require.NoError(t, err)
	used, _, releases := e.mgr.CapacitySnapshot()
	assert.Equal(t, [2]int{0, 0}, [2]int{used, releases}, "stop frees the run slot without counting a delete release")
	stopped, _ := e.mgr.GetByDesktopID("d-a1")
	assert.Nil(t, stopped.Mux, "the stopped run has no media path")

	// The freed slot is taken; Start must recheck capacity and refuse.
	e.prov.put(ProviderEntry{AllocationID: "a2", DesktopID: "d-a2", ProjectID: "p1", Incarnation: 1, Running: true})
	_, err = e.do(e.cmd(VerbCreate, "a2", 1, 2))
	require.NoError(t, err)
	_, err = e.do(e.cmd(VerbStart, "a1", 2, 4))
	assert.ErrorIs(t, err, ErrDesktopCapacityExhausted)
	_, err = e.do(e.cmd(VerbDelete, "a2", 1, 3))
	require.NoError(t, err)

	// Start must advance the run identity.
	_, err = e.do(e.cmd(VerbStart, "a1", 1, 5))
	assert.ErrorIs(t, err, ErrStaleCommand)
	res, err := e.do(e.cmd(VerbStart, "a1", 2, 6))
	require.NoError(t, err)
	assert.Equal(t, int64(2), res.Incarnation)
	assert.Equal(t, StateLive, res.State)
	fresh, _ := e.mgr.GetByDesktopID("d-a1")
	require.NotNil(t, fresh.Mux)
	assert.NotSame(t, oldAlloc.Mux, fresh.Mux, "a new multiplexer and capture source back the new run")
	assert.Equal(t, int64(2), fresh.Incarnation)

	// Old-incarnation commands are now refused outright.
	_, err = e.do(e.cmd(VerbStop, "a1", 1, 9))
	assert.ErrorIs(t, err, ErrStaleCommand)

	// Restart rotates again with one command.
	res, err = e.do(e.cmd(VerbRestart, "a1", 3, 7))
	require.NoError(t, err)
	assert.Equal(t, int64(3), res.Incarnation)
	assert.Equal(t, StateLive, res.State)
}

func TestManagement_DeleteConfirmsThroughProviderAndReleasesOnce(t *testing.T) {
	e := newMgmtEnv(t, 2)
	e.created("a1")

	e.prov.destroyErr = errors.New("provider api 503")
	_, err := e.do(e.cmd(VerbDelete, "a1", 1, 3))
	assert.ErrorIs(t, err, ErrProviderUnconfirmed)
	used, _, rel := e.mgr.CapacitySnapshot()
	assert.Equal(t, [2]int{1, 0}, [2]int{used, rel}, "no release without confirmed provider cleanup")
	assert.Equal(t, AllocationLive, e.mgr.Presence("a1"), "still unconfirmed, never reported absent")

	e.prov.destroyErr = nil
	res, err := e.do(e.cmd(VerbDelete, "a1", 1, 3))
	require.NoError(t, err)
	assert.True(t, res.Released)
	assert.Equal(t, StateAbsent, res.State)
	assert.True(t, res.ProviderConfirmed)
	for i := 0; i < 3; i++ {
		again, err := e.do(e.cmd(VerbDelete, "a1", 1, 3+int64(i)))
		require.NoError(t, err)
		assert.False(t, again.Released, "a retry never releases again")
	}
	used, _, rel = e.mgr.CapacitySnapshot()
	assert.Equal(t, [2]int{0, 1}, [2]int{used, rel})
	assert.Equal(t, 1, e.mgr.AllocationReleaseCount("a1"))

	// Late work is fenced: no start, stop or create can revive it.
	for _, v := range []ManagementVerb{VerbCreate, VerbStart, VerbRestart, VerbStop} {
		_, err := e.do(e.cmd(v, "a1", 5, 99))
		assert.ErrorIs(t, err, ErrAllocationReleased, string(v))
	}
	assert.Equal(t, AllocationAbsent, e.mgr.Presence("a1"))
}

func TestManagement_DeleteRefusesWorkloadWithAnotherIdentity(t *testing.T) {
	e := newMgmtEnv(t, 2)
	_, err := e.reconcile()
	require.NoError(t, err)
	e.prov.put(ProviderEntry{AllocationID: "x", DesktopID: "someone-elses", ProjectID: "p9", Incarnation: 1, Running: true})
	_, err = e.do(e.cmd(VerbDelete, "x", 1, 1))
	assert.ErrorIs(t, err, ErrCommandScope)
	assert.Empty(t, e.prov.destroyed, "identity mismatch never destroys")
}

func TestManagement_RestartReconcilesBeforeAdmissionAndQuarantinesUnknown(t *testing.T) {
	e := newMgmtEnv(t, 3)
	e.created("a1")
	e.created("a2")
	// A workload the Hub knows nothing about, with a label that looks ours.
	e.prov.put(ProviderEntry{AllocationID: "ghost", DesktopID: "d-ghost", ProjectID: "p1", Incarnation: 1, Name: "scion-managed", Running: true})
	// a3 existed in the Hub but the provider lost it.
	require.NoError(t, e.mgr.Close())

	e.boot(3, e.prov)
	assert.False(t, e.mgr.Reconciled())
	_, err := e.do(e.cmd(VerbCreate, "a9", 1, 2))
	assert.ErrorIs(t, err, ErrReconciliationRequired, "nothing is admitted before reconciliation")
	assert.Equal(t, AllocationUnknown, e.mgr.Presence("a1"), "an empty manager proves nothing")

	res, err := e.reconcile(
		ExpectedAllocation{AllocationID: "a1", DesktopID: "d-a1", ProjectID: "p1", Incarnation: 1, Revision: 2},
		ExpectedAllocation{AllocationID: "a2", DesktopID: "d-a2", ProjectID: "p1", Incarnation: 1, Revision: 2},
		ExpectedAllocation{AllocationID: "a3", DesktopID: "d-a3", ProjectID: "p1", Incarnation: 1, Revision: 2},
	)
	require.NoError(t, err)
	states := map[string]string{}
	for _, in := range res.Inventory {
		states[in.AllocationID] = in.State
	}
	assert.Equal(t, map[string]string{"a1": StateLive, "a2": StateLive, "a3": StateAbsent, "ghost": StateQuarantined}, states)
	assert.True(t, e.mgr.Reconciled())
	assert.Equal(t, []string{"ghost"}, e.mgr.Quarantined())
	assert.Empty(t, e.prov.destroyed, "nothing is deleted by label alone")
	_, ok := e.prov.entries["ghost"]
	assert.True(t, ok)

	// Capacity: two adopted plus one quarantined running workload hold all 3.
	used, max, _ := e.mgr.CapacitySnapshot()
	assert.Equal(t, [2]int{3, 3}, [2]int{used, max})
	_, err = e.do(e.cmd(VerbCreate, "a9", 1, 2))
	assert.ErrorIs(t, err, ErrDesktopCapacityExhausted, "quarantined workloads keep their capacity charge")

	// Adopted allocations are managed again, with a fresh media path.
	a, ok := e.mgr.GetByDesktopID("d-a1")
	require.True(t, ok)
	assert.NotNil(t, a.Mux)

	// A late command older than the Hub record that reconciliation saw is stale.
	_, err = e.do(e.cmd(VerbStop, "a1", 1, 1))
	assert.ErrorIs(t, err, ErrStaleCommand)

	// Only an explicit Hub delete naming the quarantined workload's own
	// identity can resolve it, and it releases the retained capacity once.
	c := e.cmd(VerbDelete, "ghost", 1, 1)
	res2, err := e.do(c)
	require.NoError(t, err)
	assert.True(t, res2.Released)
	assert.Equal(t, []string{"ghost"}, e.prov.destroyed)
	assert.Empty(t, e.mgr.Quarantined())
}

func TestManagement_ReconcileProviderOutageKeepsAdmissionClosed(t *testing.T) {
	e := newMgmtEnv(t, 2)
	e.created("a1")
	require.NoError(t, e.mgr.Close())
	e.boot(2, e.prov)
	e.prov.invErr = errors.New("provider unreachable")
	_, err := e.reconcile(ExpectedAllocation{AllocationID: "a1", DesktopID: "d-a1", ProjectID: "p1", Incarnation: 1, Revision: 2})
	assert.ErrorIs(t, err, ErrProviderUnconfirmed)
	assert.False(t, e.mgr.Reconciled())
	_, err = e.do(e.cmd(VerbCreate, "a9", 1, 2))
	assert.ErrorIs(t, err, ErrReconciliationRequired)
}

func TestManagement_ReconcileMismatchedIdentityIsQuarantinedNotAdopted(t *testing.T) {
	e := newMgmtEnv(t, 2)
	e.prov.put(ProviderEntry{AllocationID: "a1", DesktopID: "d-a1", ProjectID: "p1", Incarnation: 7, Running: true})
	res, err := e.reconcile(ExpectedAllocation{AllocationID: "a1", DesktopID: "d-a1", ProjectID: "p1", Incarnation: 1, Revision: 2})
	require.NoError(t, err)
	require.Len(t, res.Inventory, 1)
	assert.Equal(t, StateQuarantined, res.Inventory[0].State, "wrong-incarnation workload is not the Hub's run")
	_, ok := e.mgr.GetByDesktopID("d-a1")
	assert.False(t, ok)
}

func TestManagement_DeleteAfterNeverDeliveredCreateNeedsProviderProof(t *testing.T) {
	// Hub recorded dispatch=attempted, the create never arrived, the user
	// deleted, and the broker restarted: its map is empty.
	e := newMgmtEnv(t, 2)
	exp := ExpectedAllocation{AllocationID: "a1", DesktopID: "d-a1", ProjectID: "p1", Incarnation: 1, Revision: 4, Deleting: true}

	// While the provider cannot answer, absence is not assumed.
	e.prov.invErr = errors.New("provider unreachable")
	_, err := e.do(e.cmd(VerbDelete, "a1", 1, 4))
	assert.ErrorIs(t, err, ErrProviderUnconfirmed)
	used, _, rel := e.mgr.CapacitySnapshot()
	assert.Zero(t, used+rel)

	e.prov.invErr = nil
	res, err := e.reconcile(exp)
	require.NoError(t, err)
	assert.Equal(t, StateAbsent, res.Inventory[0].State)
	assert.True(t, res.ProviderConfirmed)

	// The delayed create finally arrives: fenced, never resurrected.
	_, err = e.do(e.cmd(VerbCreate, "a1", 1, 3))
	assert.ErrorIs(t, err, ErrAllocationReleased)
	assert.Equal(t, AllocationAbsent, e.mgr.Presence("a1"))
	_, ok := e.prov.entries["a1"]
	assert.False(t, ok)
}

func TestManagement_NoProviderNeverProvesAbsenceFromEmptyMap(t *testing.T) {
	mgr := NewBrokerDesktopManager(BrokerDesktopConfig{
		BrokerID: "b1", SupportedWorkloads: []string{"desktops"}, EnabledWorkloads: []string{"desktops"}, MaxDesktops: 1,
		SourceFactory: func(context.Context, string, string) (CaptureSource, error) {
			return NewSyntheticCaptureSource(MakeLiveTestFrame(32, 24, 1, 0x42)), nil
		},
	})
	t.Cleanup(func() { _ = mgr.Close() })
	c := ManagementCommand{Verb: VerbDelete, BrokerID: "b1", ProjectID: "p1", DesktopID: "d", AllocationID: "a1", Incarnation: 1, Revision: 2}
	res, err := mgr.Execute(context.Background(), c)
	require.NoError(t, err)
	assert.Equal(t, StateUnknown, res.State)
	assert.False(t, res.Released)
	assert.Equal(t, AllocationUnknown, mgr.Presence("a1"))
}

func TestManagement_ConcurrentDuplicateStopsHaveOneEffect(t *testing.T) {
	e := newMgmtEnv(t, 2)
	e.created("a1")
	var wg sync.WaitGroup
	errs := make([]error, 8)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = e.do(e.cmd(VerbStop, "a1", 1, 3))
		}()
	}
	wg.Wait()
	for _, err := range errs {
		assert.NoError(t, err)
	}
	e.prov.mu.Lock()
	defer e.prov.mu.Unlock()
	assert.Equal(t, 1, e.prov.stops)
}

func TestManagement_ReconcileAdoptsStartedIncarnationAfterBrokerRestart(t *testing.T) {
	e := newMgmtEnv(t, 2)
	e.created("a1")
	_, err := e.do(e.cmd(VerbStop, "a1", 1, 3))
	require.NoError(t, err)
	_, err = e.do(e.cmd(VerbStart, "a1", 2, 4))
	require.NoError(t, err)
	require.Equal(t, int64(2), e.prov.entries["a1"].Incarnation, "start records the new run on the provider")
	require.NoError(t, e.mgr.Close())

	e.boot(2, e.prov)
	res, err := e.reconcile(ExpectedAllocation{AllocationID: "a1", DesktopID: "d-a1", ProjectID: "p1", Incarnation: 2, Revision: 4})
	require.NoError(t, err)
	require.Len(t, res.Inventory, 1)
	assert.Equal(t, StateLive, res.Inventory[0].State)
	a, ok := e.mgr.GetByDesktopID("d-a1")
	require.True(t, ok)
	assert.NotNil(t, a.Mux, "adopted with a fresh multiplexer")
	assert.Equal(t, int64(2), a.Incarnation)
	assert.Empty(t, e.mgr.Quarantined())
	used, _, _ := e.mgr.CapacitySnapshot()
	assert.Equal(t, 1, used)
}

func TestManagement_HubCrashAfterIncarnationRotationBeforeBrokerStartRecovers(t *testing.T) {
	e := newMgmtEnv(t, 2)
	e.created("a1")
	_, err := e.do(e.cmd(VerbStop, "a1", 1, 3))
	require.NoError(t, err)
	require.NoError(t, e.mgr.Close())
	e.boot(2, e.prov)

	// The Hub committed incarnation 2 (revision 4) but never sent Start; the
	// provider workload is stopped and still labelled 1.
	res, err := e.reconcile(ExpectedAllocation{AllocationID: "a1", DesktopID: "d-a1", ProjectID: "p1", Incarnation: 2, Revision: 4})
	require.NoError(t, err)
	assert.Equal(t, StateStopped, res.Inventory[0].State)
	assert.Empty(t, e.mgr.Quarantined(), "an older label is an in-flight rotation, not a foreign workload")
	used, _, _ := e.mgr.CapacitySnapshot()
	assert.Zero(t, used, "a stopped adoption holds no slot")

	started, err := e.do(e.cmd(VerbStart, "a1", 2, 4))
	require.NoError(t, err)
	assert.Equal(t, StateLive, started.State)
	assert.Equal(t, int64(2), started.Incarnation)
	assert.Equal(t, int64(2), e.prov.entries["a1"].Incarnation)
}

func TestManagement_ProviderLabelNewerThanHubStaysQuarantined(t *testing.T) {
	e := newMgmtEnv(t, 2)
	e.prov.put(ProviderEntry{AllocationID: "a1", DesktopID: "d-a1", ProjectID: "p1", Incarnation: 7, Running: true})
	res, err := e.reconcile(ExpectedAllocation{AllocationID: "a1", DesktopID: "d-a1", ProjectID: "p1", Incarnation: 1, Revision: 2})
	require.NoError(t, err)
	assert.Equal(t, StateQuarantined, res.Inventory[0].State)
	_, ok := e.mgr.GetByDesktopID("d-a1")
	assert.False(t, ok)
	used, _, _ := e.mgr.CapacitySnapshot()
	assert.Equal(t, 1, used, "quarantine retains capacity")
}

func TestManagement_DeleteWhenProviderStillListsWorkloadAfterDestroyIsUnconfirmed(t *testing.T) {
	e := newMgmtEnv(t, 2)
	e.created("a1")
	e.prov.destroyNoop = true
	res, err := e.do(e.cmd(VerbDelete, "a1", 1, 3))
	assert.ErrorIs(t, err, ErrProviderUnconfirmed)
	assert.False(t, res.Released)
	used, _, rel := e.mgr.CapacitySnapshot()
	assert.Equal(t, [2]int{1, 0}, [2]int{used, rel}, "the slot stays held")
	assert.Equal(t, AllocationLive, e.mgr.Presence("a1"))
}

func TestManagement_ReconcileWaitsForInFlightCommandOnSameAllocation(t *testing.T) {
	e := newMgmtEnv(t, 2)
	e.created("a1")
	lock := e.mgr.allocLock("a1")
	lock.Lock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = e.reconcile(ExpectedAllocation{AllocationID: "a1", DesktopID: "d-a1", ProjectID: "p1", Incarnation: 1, Revision: 2})
	}()
	select {
	case <-done:
		t.Fatal("reconcile judged an allocation while a command on it was in flight")
	case <-time.After(100 * time.Millisecond):
	}
	lock.Unlock()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("reconcile did not proceed after the command finished")
	}
}

func TestManagement_ProviderStartThenSourceFailureLeaksNoUnchargedWorkload(t *testing.T) {
	for _, stopFails := range []bool{false, true} {
		name := "compensated"
		if stopFails {
			name = "stop-fails-slot-stays-held"
		}
		t.Run(name, func(t *testing.T) {
			e := newMgmtEnv(t, 2)
			e.created("a1")
			_, err := e.do(e.cmd(VerbStop, "a1", 1, 3))
			require.NoError(t, err)

			fail := true
			e.mgr.cfg.SourceFactory = func(context.Context, string, string) (CaptureSource, error) {
				if fail {
					return nil, errors.New("capture source unavailable")
				}
				return NewSyntheticCaptureSource(MakeLiveTestFrame(32, 24, 1, 0x42)), nil
			}
			e.prov.mu.Lock()
			stops := e.prov.stops
			e.prov.mu.Unlock()
			// The compensating stop fails when requested.
			e.prov.stopHook = func() error {
				if stopFails {
					return errors.New("provider stop failed")
				}
				return nil
			}
			_, err = e.do(e.cmd(VerbStart, "a1", 2, 4))
			require.Error(t, err)
			used, _, _ := e.mgr.CapacitySnapshot()
			if stopFails {
				assert.ErrorIs(t, err, ErrProviderUnconfirmed)
				assert.Equal(t, 1, used, "a possibly running workload keeps its slot")
				// A later stop resolves it and frees the slot.
				e.prov.stopHook = nil
				fail = false
				_, err = e.do(e.cmd(VerbStop, "a1", 2, 5))
				require.NoError(t, err)
				used, _, _ = e.mgr.CapacitySnapshot()
				assert.Zero(t, used)
			} else {
				assert.Zero(t, used)
				e.prov.mu.Lock()
				assert.Equal(t, stops+1, e.prov.stops, "the started workload was stopped again")
				assert.False(t, e.prov.entries["a1"].Running)
				e.prov.mu.Unlock()
			}
		})
	}
}
