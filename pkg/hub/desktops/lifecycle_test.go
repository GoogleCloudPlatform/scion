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

package desktops

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/desktop"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// hubProvider is an isolated provider double with an authoritative inventory.
type hubProvider struct {
	mu        sync.Mutex
	entries   map[string]desktop.ProviderEntry
	invErr    error
	stops     int
	destroyed []string
}

func newHubProvider() *hubProvider { return &hubProvider{entries: map[string]desktop.ProviderEntry{}} }

func (p *hubProvider) put(e desktop.ProviderEntry) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.entries[e.AllocationID] = e
}
func (p *hubProvider) remove(id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.entries, id)
}
func (p *hubProvider) has(id string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	_, ok := p.entries[id]
	return ok
}
func (p *hubProvider) setInvErr(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.invErr = err
}
func (p *hubProvider) Inventory(context.Context) ([]desktop.ProviderEntry, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.invErr != nil {
		return nil, p.invErr
	}
	out := make([]desktop.ProviderEntry, 0, len(p.entries))
	for _, e := range p.entries {
		out = append(out, e)
	}
	return out, nil
}
func (p *hubProvider) Stop(_ context.Context, id string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stops++
	e := p.entries[id]
	e.Running = false
	p.entries[id] = e
	return nil
}
func (p *hubProvider) Start(_ context.Context, id string, incarnation int64) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	e := p.entries[id]
	e.Running = true
	e.Incarnation = incarnation
	p.entries[id] = e
	return nil
}
func (p *hubProvider) Destroy(_ context.Context, id string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.destroyed = append(p.destroyed, id)
	delete(p.entries, id)
	return nil
}

// mgmtFault exposes the authenticated management channel through the fault
// adapter and can lose a reply after the broker really acted.
type mgmtFault struct {
	*faultAdapter
	mu        sync.Mutex
	loseReply map[desktop.ManagementVerb]bool
	// dropBefore refuses the command before it reaches the broker (the Hub
	// crashed or the network failed after its write-ahead).
	dropBefore map[desktop.ManagementVerb]bool
	calls      map[desktop.ManagementVerb]int
	// afterManage, when set, runs after the broker answered and before the
	// caller sees the reply (the window an observation can go stale in).
	afterManage func(desktop.ManagementVerb)
}

func (m *mgmtFault) Manage(ctx context.Context, brokerID string, cmd desktop.ManagementCommand) (desktop.ManagementResult, error) {
	m.mu.Lock()
	if m.calls == nil {
		m.calls = map[desktop.ManagementVerb]int{}
	}
	m.calls[cmd.Verb]++
	lose := m.loseReply[cmd.Verb]
	drop := m.dropBefore[cmd.Verb]
	m.mu.Unlock()
	if drop {
		return desktop.ManagementResult{}, errors.New("command never reached the broker")
	}
	res, err := m.BrokerAdapter.(ManagementClient).Manage(ctx, brokerID, cmd)
	m.mu.Lock()
	after := m.afterManage
	m.mu.Unlock()
	if err == nil && after != nil {
		after(cmd.Verb)
	}
	if err == nil && lose {
		return desktop.ManagementResult{}, errors.New("broker reply lost")
	}
	return res, err
}

func (m *mgmtFault) setDrop(v desktop.ManagementVerb, on bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.dropBefore == nil {
		m.dropBefore = map[desktop.ManagementVerb]bool{}
	}
	m.dropBefore[v] = on
}

func (m *mgmtFault) setLose(v desktop.ManagementVerb, on bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.loseReply == nil {
		m.loseReply = map[desktop.ManagementVerb]bool{}
	}
	m.loseReply[v] = on
}

type lcEnv struct {
	*intentEnv
	prov *hubProvider
	mf   *mgmtFault
}

func (e *lcEnv) bootBroker(max int) {
	mgr := desktop.NewBrokerDesktopManager(desktop.BrokerDesktopConfig{
		BrokerID: e.broker.ID, TargetID: "linux:" + e.broker.ID,
		SupportedWorkloads: []string{"desktops"}, EnabledWorkloads: []string{"desktops"}, MaxDesktops: max,
		Provider: e.prov,
		SourceFactory: func(_ context.Context, desktopID, allocationID string) (desktop.CaptureSource, error) {
			// The provider creates the workload when the broker asks for a
			// source; a restart re-attaches to an existing one.
			if !e.prov.has(allocationID) {
				e.prov.put(desktop.ProviderEntry{AllocationID: allocationID, DesktopID: desktopID, ProjectID: e.proj.ID, Incarnation: 1, Running: true})
			}
			return desktop.NewSyntheticCaptureSource(desktop.MakeLiveTestFrame(32, 24, 1, 0x42)), nil
		},
	})
	e.mgr = mgr
	e.adapter.RegisterBroker(e.broker.ID, mgr)
}

func newLifecycleEnv(t *testing.T, max int) *lcEnv {
	t.Helper()
	ie := newIntentEnv(t, max)
	e := &lcEnv{intentEnv: ie, prov: newHubProvider()}
	e.mf = &mgmtFault{faultAdapter: ie.fa}
	ie.deps.setAdapter(e.mf)
	e.bootBroker(max)
	_, err := e.handler.ReconcileBroker(context.Background(), e.broker.ID)
	require.NoError(t, err)
	return e
}

func (e *lcEnv) createDesktop(t *testing.T, reqID string) *store.Desktop {
	t.Helper()
	resp := e.create(t, "owner-1", CreateDesktopRequest{Name: "D-" + reqID, RequestID: reqID})
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	id := stringID(t, decodeBody(t, resp))
	d, err := e.st.GetDesktop(context.Background(), id)
	require.NoError(t, err)
	require.Equal(t, store.DesktopStatusRunning, d.Status)
	return d
}

func (e *lcEnv) row(t *testing.T, id string) *store.Desktop {
	t.Helper()
	d, err := e.st.GetDesktop(context.Background(), id)
	require.NoError(t, err)
	return d
}

func TestLifecycle_StopStartRotatesIncarnationWithOneCharge(t *testing.T) {
	e := newLifecycleEnv(t, 2)
	ctx := context.Background()
	d := e.createDesktop(t, "r1")
	assert.Equal(t, int64(1), d.Incarnation)

	stopped, err := e.handler.StopDesktop(ctx, d.ID)
	require.NoError(t, err)
	assert.Equal(t, store.DesktopStatusStopped, stopped.Status)
	assert.False(t, stopped.Quarantined)
	assert.True(t, stopped.ControlPaused)
	used, _, rel := e.mgr.CapacitySnapshot()
	assert.Equal(t, [2]int{0, 0}, [2]int{used, rel}, "stop ends the run and frees the broker slot")
	c, r, h := e.ledger.snapshot()
	assert.Equal(t, [3]int{1, 0, 1}, [3]int{c, r, h}, "the Hub charge is retained across stop")

	// A repeated stop is idempotent.
	again, err := e.handler.StopDesktop(ctx, d.ID)
	require.NoError(t, err)
	assert.Equal(t, stopped.Revision, again.Revision)
	assert.Equal(t, 1, e.prov.stops)

	started, err := e.handler.StartDesktop(ctx, d.ID)
	require.NoError(t, err)
	assert.Equal(t, store.DesktopStatusRunning, started.Status)
	assert.Equal(t, int64(2), started.Incarnation, "start rotates the run identity")
	assert.False(t, started.Quarantined)
	assert.True(t, started.ControlPaused)
	assert.Empty(t, started.ActiveOperatorID, "no authority survives into the new run")
	alloc, ok := e.mgr.GetByDesktopID(d.ID)
	require.True(t, ok)
	assert.Equal(t, int64(2), alloc.Incarnation)
	assert.NotNil(t, alloc.Mux)
	c, r, h = e.ledger.snapshot()
	assert.Equal(t, [3]int{1, 0, 1}, [3]int{c, r, h}, "start adds no charge")

	// A report from the old run is rejected without effect.
	err = e.handler.ApplyBrokerReport(ctx, BrokerReport{
		BrokerID: e.broker.ID, DesktopID: d.ID, AllocationID: d.AllocationID,
		Incarnation: 1, Revision: started.Revision, State: desktop.StateAbsent, ProviderConfirmed: true,
	})
	assert.ErrorIs(t, err, ErrReportStale)
	assert.Equal(t, store.DesktopStatusRunning, e.row(t, d.ID).Status)

	// Start on a running desktop is refused rather than rotating again.
	_, err = e.handler.StartDesktop(ctx, d.ID)
	assert.ErrorIs(t, err, ErrLifecycleState)

	restarted, err := e.handler.RestartDesktop(ctx, d.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(3), restarted.Incarnation)
	assert.Equal(t, store.DesktopStatusRunning, restarted.Status)
}

func TestLifecycle_StopWithLostReplyIsQuarantinedUntilProviderInventory(t *testing.T) {
	e := newLifecycleEnv(t, 2)
	ctx := context.Background()
	d := e.createDesktop(t, "r1")

	e.mf.setLose(desktop.VerbStop, true)
	_, err := e.handler.StopDesktop(ctx, d.ID)
	require.Error(t, err)
	got := e.row(t, d.ID)
	assert.Equal(t, store.DesktopStatusRunning, got.Status, "the Hub does not claim a stop it could not confirm")
	assert.True(t, got.Quarantined)
	assert.True(t, got.ControlPaused, "input is fenced while unresolved")

	rep, err := e.handler.ReconcileBroker(ctx, e.broker.ID)
	require.NoError(t, err)
	require.Len(t, rep.Outcomes, 1)
	require.NoError(t, rep.Outcomes[0].Err)
	got = e.row(t, d.ID)
	assert.Equal(t, store.DesktopStatusStopped, got.Status)
	assert.False(t, got.Quarantined)
	c, r, _ := e.ledger.snapshot()
	assert.Equal(t, [2]int{1, 0}, [2]int{c, r})
}

func TestLifecycle_ConcurrentDuplicateStopsHaveOneProviderEffect(t *testing.T) {
	e := newLifecycleEnv(t, 2)
	d := e.createDesktop(t, "r1")
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = e.handler.StopDesktop(context.Background(), d.ID)
		}()
	}
	wg.Wait()
	assert.Equal(t, store.DesktopStatusStopped, e.row(t, d.ID).Status)
	assert.Equal(t, 1, e.prov.stops)
}

func TestLifecycle_ReportsFromWrongBrokerOrStaleRevisionAreRejected(t *testing.T) {
	e := newLifecycleEnv(t, 2)
	ctx := context.Background()
	d := e.createDesktop(t, "r1")
	good := BrokerReport{BrokerID: e.broker.ID, DesktopID: d.ID, AllocationID: d.AllocationID,
		Incarnation: d.Incarnation, Revision: d.Revision, State: desktop.StateAbsent, ProviderConfirmed: true}

	wrong := good
	wrong.BrokerID = "another-broker"
	assert.ErrorIs(t, e.handler.ApplyBrokerReport(ctx, wrong), ErrReportWrongBroker)
	stale := good
	stale.Revision = d.Revision - 1
	assert.ErrorIs(t, e.handler.ApplyBrokerReport(ctx, stale), ErrReportStale)
	otherAlloc := good
	otherAlloc.AllocationID = "someone-elses"
	assert.ErrorIs(t, e.handler.ApplyBrokerReport(ctx, otherAlloc), ErrReportStale)
	assert.Equal(t, store.DesktopStatusRunning, e.row(t, d.ID).Status, "no rejected report changed the row")

	// A report is not an authority beyond its own confirmation: an unconfirmed
	// absence changes nothing either.
	unconfirmed := good
	unconfirmed.ProviderConfirmed = false
	require.NoError(t, e.handler.ApplyBrokerReport(ctx, unconfirmed))
	assert.Equal(t, store.DesktopStatusRunning, e.row(t, d.ID).Status)

	// The matching report applies once; replaying it is then stale.
	require.NoError(t, e.handler.ApplyBrokerReport(ctx, good))
	lost := e.row(t, d.ID)
	assert.Equal(t, store.DesktopStatusLost, lost.Status)
	assert.ErrorIs(t, e.handler.ApplyBrokerReport(ctx, good), ErrReportStale)
	_, r, h := e.ledger.snapshot()
	assert.Equal(t, [2]int{0, 1}, [2]int{r, h}, "loss keeps the charge until delete")
}

func TestLifecycle_ProviderLossShowsLostThenDeleteReleasesOnce(t *testing.T) {
	e := newLifecycleEnv(t, 2)
	ctx := context.Background()
	d := e.createDesktop(t, "r1")
	// The provider silently loses the workload and the broker restarts.
	e.prov.mu.Lock()
	delete(e.prov.entries, d.AllocationID)
	e.prov.mu.Unlock()
	e.bootBroker(2)

	rep, err := e.handler.ReconcileBroker(ctx, e.broker.ID)
	require.NoError(t, err)
	require.NoError(t, rep.Outcomes[0].Err)
	got := e.row(t, d.ID)
	assert.Equal(t, store.DesktopStatusLost, got.Status)
	_, r, h := e.ledger.snapshot()
	assert.Equal(t, [2]int{0, 1}, [2]int{r, h})

	for i := 0; i < 2; i++ {
		resp := e.doJSON(t, http.MethodDelete, "/api/v1/desktops/"+d.ID, "owner-1", store.DesktopPrincipalHuman, nil)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		_ = resp.Body.Close()
	}
	got = e.row(t, d.ID)
	assert.Equal(t, store.DesktopStatusDeleted, got.Status)
	assert.True(t, got.CapacityReleased)
	_, r, h = e.ledger.snapshot()
	assert.Equal(t, [2]int{1, 0}, [2]int{r, h}, "released exactly once")
}

func TestLifecycle_RestartWithUnknownAllocationQuarantinesAndNeverLabelDeletes(t *testing.T) {
	e := newLifecycleEnv(t, 3)
	ctx := context.Background()
	d := e.createDesktop(t, "r1")
	e.prov.put(desktop.ProviderEntry{AllocationID: "ghost", DesktopID: "ghost-desktop", ProjectID: e.proj.ID, Incarnation: 1, Name: d.Name, Running: true})

	e.bootBroker(3) // broker restart: empty memory, provider holds two workloads
	assert.False(t, e.mgr.Reconciled())

	// A create before reconciliation is not admitted; the Hub reconciles first.
	resp := e.create(t, "owner-1", CreateDesktopRequest{Name: "Second", RequestID: "r2"})
	require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
	assert.Equal(t, "broker_reconciling", errCode(decodeBody(t, resp)))
	assert.True(t, e.mgr.Reconciled(), "the refused create triggered provider reconciliation")
	assert.Equal(t, []string{"ghost"}, e.mgr.Quarantined())
	assert.Empty(t, e.prov.destroyed, "an unattributed workload is never deleted by label")
	assert.True(t, e.prov.has("ghost"))
	assert.Equal(t, store.DesktopStatusRunning, e.row(t, d.ID).Status, "the attributed desktop is adopted unchanged")
	alloc, ok := e.mgr.GetByDesktopID(d.ID)
	require.True(t, ok)
	assert.NotNil(t, alloc.Mux)

	// The same request retried now succeeds with one allocation.
	resp = e.create(t, "owner-1", CreateDesktopRequest{Name: "Second", RequestID: "r2"})
	require.Equal(t, http.StatusOK, resp.StatusCode, "the same operation resumes")
	_ = resp.Body.Close()
	c, r, h := e.ledger.snapshot()
	assert.Equal(t, [3]int{2, 0, 2}, [3]int{c, r, h})

	rep, err := e.handler.ReconcileBroker(ctx, e.broker.ID)
	require.NoError(t, err)
	assert.Equal(t, []string{"ghost"}, rep.Unattributed)
}

func TestLifecycle_LostCreateReplyThenProviderInventoryAdoptsOneAllocation(t *testing.T) {
	e := newLifecycleEnv(t, 2)
	ctx := context.Background()
	e.fa.loseReply = func() error { return errors.New("broker reply lost") }
	resp := e.create(t, "owner-1", CreateDesktopRequest{Name: "Lost", RequestID: "r1"})
	require.Equal(t, http.StatusBadGateway, resp.StatusCode)
	_ = resp.Body.Close()
	items, err := e.st.ListDesktopsByProject(ctx, e.proj.ID)
	require.NoError(t, err)
	require.Len(t, items, 1)
	d := items[0]
	assert.True(t, d.Quarantined)
	assert.Equal(t, store.DesktopDispatchAttempted, d.DispatchState)
	e.fa.loseReply = nil

	rep, err := e.handler.ReconcileBroker(ctx, e.broker.ID)
	require.NoError(t, err)
	require.NoError(t, rep.Outcomes[0].Err)
	got := e.row(t, d.ID)
	assert.Equal(t, store.DesktopStatusRunning, got.Status)
	assert.Equal(t, store.DesktopDispatchConfirmed, got.DispatchState)
	assert.False(t, got.Quarantined)

	// Replaying the same request returns the same desktop and dispatches nothing.
	resp = e.create(t, "owner-1", CreateDesktopRequest{Name: "Lost", RequestID: "r1"})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, d.ID, stringID(t, decodeBody(t, resp)))
	assert.Equal(t, effects{desktops: 1, intents: 1, slots: 1, dispatches: 1, charges: 1, releases: 0, held: 1}, e.effects(t))
}

func TestLifecycle_DeleteAfterNeverDeliveredCreateConvergesOnProviderInventory(t *testing.T) {
	e := newLifecycleEnv(t, 2)
	ctx := context.Background()
	// The create never reaches the broker (network fault) after the Hub wrote
	// dispatch=attempted.
	e.adapter.SetBrokerUnreachable(e.broker.ID, true)
	resp := e.create(t, "owner-1", CreateDesktopRequest{Name: "Never", RequestID: "r1"})
	require.Equal(t, http.StatusBadGateway, resp.StatusCode)
	_ = resp.Body.Close()
	items, err := e.st.ListDesktopsByProject(ctx, e.proj.ID)
	require.NoError(t, err)
	require.Len(t, items, 1)
	d := items[0]
	require.Equal(t, store.DesktopDispatchAttempted, d.DispatchState)
	e.adapter.SetBrokerUnreachable(e.broker.ID, false)

	// The broker restarted: its manager is empty. The provider cannot answer
	// yet, so absence is NOT assumed.
	e.bootBroker(2)
	e.prov.setInvErr(errors.New("provider api unavailable"))
	resp = e.doJSON(t, http.MethodDelete, "/api/v1/desktops/"+d.ID, "owner-1", store.DesktopPrincipalHuman, nil)
	require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
	assert.Equal(t, "broker_teardown_failed", errCode(decodeBody(t, resp)))
	got := e.row(t, d.ID)
	assert.Equal(t, store.DesktopStatusDeleting, got.Status)
	assert.True(t, got.Quarantined, "bounded, operator-visible: deleting and quarantined")
	assert.False(t, got.CapacityReleased)
	c, r, h := e.ledger.snapshot()
	assert.Equal(t, [3]int{1, 0, 1}, [3]int{c, r, h})

	// Provider inventory returns and proves absence: the same row converges
	// and releases exactly once, by the sweep or by a delete retry.
	e.prov.setInvErr(nil)
	rep, err := e.handler.ReconcileBroker(ctx, e.broker.ID)
	require.NoError(t, err)
	require.NoError(t, rep.Outcomes[0].Err)
	for i := 0; i < 2; i++ {
		resp = e.doJSON(t, http.MethodDelete, "/api/v1/desktops/"+d.ID, "owner-1", store.DesktopPrincipalHuman, nil)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		_ = resp.Body.Close()
	}
	got = e.row(t, d.ID)
	assert.Equal(t, store.DesktopStatusDeleted, got.Status)
	assert.True(t, got.CapacityReleased)
	assert.False(t, got.Quarantined)
	c, r, h = e.ledger.snapshot()
	assert.Equal(t, [3]int{1, 1, 0}, [3]int{c, r, h}, "one charge, one release")

	// The delayed create arriving now is fenced.
	spec := desktop.CreateSpec{OperationID: d.OperationID, AllocationID: d.AllocationID, Incarnation: d.Incarnation,
		ProjectID: d.ProjectID, DesktopID: d.ID, Name: d.Name, SessionGen: 1, ControlGen: 1, Revision: d.Revision}
	_, err = e.adapter.CreateDesktop(ctx, e.broker.ID, e.broker.ID, spec)
	assert.ErrorIs(t, err, desktop.ErrAllocationReleased)
	assert.False(t, e.prov.has(d.AllocationID))
}

func TestLifecycle_ReconcileFinalizesDeletingRowOnceWhenProviderProvesAbsence(t *testing.T) {
	e := newLifecycleEnv(t, 2)
	ctx := context.Background()
	e.adapter.SetBrokerUnreachable(e.broker.ID, true)
	resp := e.create(t, "owner-1", CreateDesktopRequest{Name: "Never", RequestID: "r1"})
	require.Equal(t, http.StatusBadGateway, resp.StatusCode)
	_ = resp.Body.Close()
	items, _ := e.st.ListDesktopsByProject(ctx, e.proj.ID)
	d := items[0]
	// Deleting while unreachable keeps the row deleting with its charge.
	resp = e.doJSON(t, http.MethodDelete, "/api/v1/desktops/"+d.ID, "owner-1", store.DesktopPrincipalHuman, nil)
	require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
	_ = resp.Body.Close()
	e.adapter.SetBrokerUnreachable(e.broker.ID, false)
	e.bootBroker(2)

	for i := 0; i < 3; i++ {
		_, err := e.handler.ReconcileBroker(ctx, e.broker.ID)
		require.NoError(t, err)
	}
	got := e.row(t, d.ID)
	assert.Equal(t, store.DesktopStatusDeleted, got.Status)
	assert.True(t, got.CapacityReleased)
	_, r, h := e.ledger.snapshot()
	assert.Equal(t, [2]int{1, 0}, [2]int{r, h}, "repeated reconciliation releases once")
}

func TestLifecycle_DeleteFencesLateCompletionAndReleasesExactlyOnce(t *testing.T) {
	e := newLifecycleEnv(t, 2)
	ctx := context.Background()
	d := e.createDesktop(t, "r1")
	resp := e.doJSON(t, http.MethodDelete, "/api/v1/desktops/"+d.ID, "owner-1", store.DesktopPrincipalHuman, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_ = resp.Body.Close()
	deleted := e.row(t, d.ID)
	assert.Equal(t, store.DesktopStatusDeleted, deleted.Status)
	assert.False(t, e.prov.has(d.AllocationID))

	// Late completions of every kind cannot revive or re-release.
	_, err := e.handler.StartDesktop(ctx, d.ID)
	assert.ErrorIs(t, err, ErrLifecycleState)
	_, err = e.handler.StopDesktop(ctx, d.ID)
	assert.ErrorIs(t, err, ErrLifecycleState)
	require.NoError(t, e.handler.ApplyBrokerReport(ctx, BrokerReport{
		BrokerID: e.broker.ID, DesktopID: d.ID, AllocationID: d.AllocationID, Incarnation: d.Incarnation,
		Revision: deleted.Revision, State: desktop.StateLive, ProviderConfirmed: true,
	}))
	assert.Equal(t, store.DesktopStatusDeleted, e.row(t, d.ID).Status)
	spec := desktop.CreateSpec{OperationID: d.OperationID, AllocationID: d.AllocationID, Incarnation: d.Incarnation,
		ProjectID: d.ProjectID, DesktopID: d.ID, Name: d.Name, SessionGen: 1, ControlGen: 1, Revision: d.Revision}
	_, err = e.adapter.CreateDesktop(ctx, e.broker.ID, e.broker.ID, spec)
	assert.ErrorIs(t, err, desktop.ErrAllocationReleased)

	for i := 0; i < 3; i++ {
		resp = e.doJSON(t, http.MethodDelete, "/api/v1/desktops/"+d.ID, "owner-1", store.DesktopPrincipalHuman, nil)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		_ = resp.Body.Close()
	}
	_, r, h := e.ledger.snapshot()
	assert.Equal(t, [2]int{1, 0}, [2]int{r, h})
	used, _, rel := e.mgr.CapacitySnapshot()
	assert.Equal(t, [2]int{0, 1}, [2]int{used, rel})
	assert.Equal(t, 1, e.mgr.AllocationReleaseCount(d.AllocationID))
}

func TestLifecycle_NoManagementChannelFailsClosed(t *testing.T) {
	env := newIntentEnv(t, 1)
	_, err := env.handler.StopDesktop(context.Background(), "x")
	assert.ErrorIs(t, err, ErrLifecycleUnavailable)
}

func TestLifecycle_ViewerDisconnectPreservesDurableDesiredState(t *testing.T) {
	e := newLifecycleEnv(t, 2)
	d := e.createDesktop(t, "r1")
	b := NewGuestBindings()
	id := identityOf(d, 1)
	require.NoError(t, b.Redeem(d, id))
	require.NoError(t, b.Disconnect(id))
	assert.NoError(t, e.mf.Manage0(t))
	got := e.row(t, d.ID)
	assert.Equal(t, d.Revision, got.Revision, "transport loss writes nothing durable")
	assert.Equal(t, store.DesktopStatusRunning, got.Status)
	assert.True(t, e.prov.has(d.AllocationID))
	_, r, h := e.ledger.snapshot()
	assert.Equal(t, [2]int{0, 1}, [2]int{r, h})
}

// Manage0 is a no-op hook keeping the disconnect test's intent explicit: no
// lifecycle command is sent on transport loss.
func (m *mgmtFault) Manage0(t *testing.T) error {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	for v, n := range m.calls {
		if v == desktop.VerbStop || v == desktop.VerbDelete || v == desktop.VerbRestart {
			require.Zero(t, n, "verb %s was sent", v)
		}
	}
	return nil
}

func identityOf(d *store.Desktop, epoch int64) LaunchIdentity {
	return LaunchIdentity{ProjectID: d.ProjectID, DesktopID: d.ID, AllocationID: d.AllocationID,
		Incarnation: d.Incarnation, OperationID: d.OperationID, Epoch: epoch}
}

func TestLifecycle_ProviderFirstLeavesPendingBootstrapRedeemable(t *testing.T) {
	e := newLifecycleEnv(t, 2)
	ctx := context.Background()
	e.fa.loseReply = func() error { return errors.New("broker reply lost") }
	resp := e.create(t, "owner-1", CreateDesktopRequest{Name: "PF", RequestID: "r1"})
	require.Equal(t, http.StatusBadGateway, resp.StatusCode)
	_ = resp.Body.Close()
	e.fa.loseReply = nil
	items, _ := e.st.ListDesktopsByProject(ctx, e.proj.ID)
	pending := items[0]
	b := NewGuestBindings()
	id := identityOf(pending, 1)
	assert.False(t, b.Eligible(pending, id))

	// Provider inventory confirms the workload first.
	_, err := e.handler.ReconcileBroker(ctx, e.broker.ID)
	require.NoError(t, err)
	confirmed := e.row(t, pending.ID)
	require.Equal(t, store.DesktopStatusRunning, confirmed.Status)
	assert.False(t, b.Eligible(confirmed, id), "provider confirmation alone grants nothing")

	// The still-pending bootstrap redeems, and only now both match.
	require.NoError(t, b.Redeem(confirmed, id))
	assert.True(t, b.Eligible(confirmed, id))
	assert.ErrorIs(t, b.Redeem(confirmed, id), ErrBootstrapConsumed)
}

func TestLifecycle_RedemptionFirstGrantsNoMediaUntilProviderConfirms(t *testing.T) {
	e := newLifecycleEnv(t, 2)
	ctx := context.Background()
	e.fa.loseReply = func() error { return errors.New("broker reply lost") }
	resp := e.create(t, "owner-1", CreateDesktopRequest{Name: "RF", RequestID: "r1"})
	require.Equal(t, http.StatusBadGateway, resp.StatusCode)
	_ = resp.Body.Close()
	e.fa.loseReply = nil
	items, _ := e.st.ListDesktopsByProject(ctx, e.proj.ID)
	pending := items[0]
	b := NewGuestBindings()
	id := identityOf(pending, 1)

	require.NoError(t, b.Redeem(pending, id), "a slow provider report does not strand the guest")
	assert.False(t, b.Eligible(pending, id), "redemption alone grants nothing: quarantined, unconfirmed")

	_, err := e.handler.ReconcileBroker(ctx, e.broker.ID)
	require.NoError(t, err)
	confirmed := e.row(t, pending.ID)
	assert.True(t, b.Eligible(confirmed, id))

	// A report for another incarnation never matches.
	wrong := id
	wrong.Incarnation = 9
	assert.False(t, b.Eligible(confirmed, wrong))
}

func TestLifecycle_ConcurrentProviderAndRedemptionArrivalYieldsOneEligibleBinding(t *testing.T) {
	e := newLifecycleEnv(t, 2)
	ctx := context.Background()
	e.fa.loseReply = func() error { return errors.New("broker reply lost") }
	resp := e.create(t, "owner-1", CreateDesktopRequest{Name: "CC", RequestID: "r1"})
	require.Equal(t, http.StatusBadGateway, resp.StatusCode)
	_ = resp.Body.Close()
	e.fa.loseReply = nil
	items, _ := e.st.ListDesktopsByProject(ctx, e.proj.ID)
	pending := items[0]
	b := NewGuestBindings()
	id := identityOf(pending, 1)

	var wg sync.WaitGroup
	redeemErrs := make([]error, 4)
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _ = e.handler.ReconcileBroker(ctx, e.broker.ID)
	}()
	for i := range redeemErrs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			redeemErrs[i] = b.Redeem(pending, id)
		}()
	}
	wg.Wait()
	ok := 0
	for _, err := range redeemErrs {
		if err == nil {
			ok++
		} else {
			assert.ErrorIs(t, err, ErrBootstrapConsumed)
		}
	}
	assert.Equal(t, 1, ok, "the single-use bootstrap redeems once")
	final := e.row(t, pending.ID)
	assert.True(t, b.Eligible(final, id))
	assert.Equal(t, effects{desktops: 1, intents: 1, slots: 1, dispatches: 1, charges: 1, releases: 0, held: 1}, e.effects(t))
}

func TestLifecycle_CancellationBetweenObservationsNeverRevives(t *testing.T) {
	e := newLifecycleEnv(t, 2)
	ctx := context.Background()
	e.fa.loseReply = func() error { return errors.New("broker reply lost") }
	resp := e.create(t, "owner-1", CreateDesktopRequest{Name: "CX", RequestID: "r1"})
	require.Equal(t, http.StatusBadGateway, resp.StatusCode)
	_ = resp.Body.Close()
	e.fa.loseReply = nil
	items, _ := e.st.ListDesktopsByProject(ctx, e.proj.ID)
	pending := items[0]
	b := NewGuestBindings()
	id := identityOf(pending, 1)
	require.NoError(t, b.Redeem(pending, id))

	// The user cancels between the two observations.
	resp = e.doJSON(t, http.MethodDelete, "/api/v1/desktops/"+pending.ID, "owner-1", store.DesktopPrincipalHuman, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_ = resp.Body.Close()

	// The late provider confirmation arrives after the cancellation.
	_, err := e.handler.ReconcileBroker(ctx, e.broker.ID)
	require.NoError(t, err)
	final := e.row(t, pending.ID)
	assert.Equal(t, store.DesktopStatusDeleted, final.Status)
	assert.False(t, b.Eligible(final, id), "no media after cancellation")
	assert.ErrorIs(t, b.Redeem(final, identityOf(final, 2)), ErrBootstrapNotRedeemable)
	assert.False(t, e.prov.has(pending.AllocationID))
	_, r, h := e.ledger.snapshot()
	assert.Equal(t, [2]int{1, 0}, [2]int{r, h})
}

func TestLifecycle_ReplacementConnectionOwnsEpochAndLateTransportLossChangesNothing(t *testing.T) {
	for _, order := range []string{"inventory-before-B", "inventory-after-B"} {
		t.Run(order, func(t *testing.T) {
			e := newLifecycleEnv(t, 2)
			ctx := context.Background()
			d := e.createDesktop(t, "r1")
			b := NewGuestBindings()
			a, bb := identityOf(d, 1), identityOf(d, 2)
			require.NoError(t, b.Redeem(d, a))
			require.True(t, b.Eligible(d, a))
			before := e.effects(t)
			rev := e.row(t, d.ID).Revision

			reconcile := func() {
				rep, err := e.handler.ReconcileBroker(ctx, e.broker.ID)
				require.NoError(t, err)
				require.NoError(t, rep.Outcomes[0].Err)
			}
			if order == "inventory-before-B" {
				reconcile()
			}
			// B is established through fresh authorization with a newer epoch;
			// the bootstrap is never redeemed twice.
			require.NoError(t, b.Replace(d, bb))
			assert.ErrorIs(t, b.Redeem(d, bb), ErrBootstrapConsumed)
			if order == "inventory-after-B" {
				reconcile()
			}

			// A's delayed disconnect and expiry arrive now.
			assert.ErrorIs(t, b.Disconnect(a), ErrStaleEpoch)
			assert.ErrorIs(t, b.Expire(a), ErrStaleEpoch)
			assert.ErrorIs(t, b.Renew(d, a), ErrStaleEpoch, "A cannot renew after B")
			cur := e.row(t, d.ID)
			assert.True(t, b.Eligible(cur, bb), "B remains the only eligible connection")
			assert.False(t, b.Eligible(cur, a))
			assert.NoError(t, b.Renew(cur, bb))
			assert.Equal(t, before, e.effects(t), "no extra charge, dispatch or release")
			assert.Equal(t, rev, cur.Revision)

			// B's real disconnect removes eligibility even though inventory
			// still confirms the running workload; nothing else follows.
			require.NoError(t, b.Disconnect(bb))
			reconcile()
			cur = e.row(t, d.ID)
			assert.False(t, b.Eligible(cur, bb))
			assert.ErrorIs(t, b.Renew(cur, bb), ErrStaleEpoch)
			assert.Equal(t, store.DesktopStatusRunning, cur.Status)
			assert.True(t, e.prov.has(d.AllocationID))
			assert.Equal(t, before, e.effects(t))
			assert.Zero(t, e.mf.calls[desktop.VerbStop]+e.mf.calls[desktop.VerbDelete]+e.mf.calls[desktop.VerbRestart])

			// An older epoch can never replace a newer one.
			assert.ErrorIs(t, b.Replace(cur, a), ErrStaleEpoch)
		})
	}
}

func TestLifecycle_ReconcileAfterIncarnationRotationAdoptsStartedRun(t *testing.T) {
	e := newLifecycleEnv(t, 2)
	ctx := context.Background()
	d := e.createDesktop(t, "r1")
	_, err := e.handler.StopDesktop(ctx, d.ID)
	require.NoError(t, err)
	started, err := e.handler.StartDesktop(ctx, d.ID)
	require.NoError(t, err)
	require.Equal(t, int64(2), started.Incarnation)

	e.bootBroker(2) // broker restart: empty memory, provider labelled incarnation 2
	rep, err := e.handler.ReconcileBroker(ctx, e.broker.ID)
	require.NoError(t, err)
	require.Len(t, rep.Outcomes, 1)
	require.NoError(t, rep.Outcomes[0].Err)
	assert.Equal(t, desktop.StateLive, rep.Outcomes[0].State)
	assert.Empty(t, e.mgr.Quarantined())
	alloc, ok := e.mgr.GetByDesktopID(d.ID)
	require.True(t, ok)
	assert.NotNil(t, alloc.Mux)
	assert.Equal(t, int64(2), alloc.Incarnation)
	assert.Equal(t, store.DesktopStatusRunning, e.row(t, d.ID).Status)

	// A Hub crash between the write-ahead rotation and the broker Start: the
	// stopped workload is adopted, and the retried start succeeds.
	_, err = e.handler.StopDesktop(ctx, d.ID)
	require.NoError(t, err)
	stopped := e.row(t, d.ID)
	yes := true
	_, err = e.st.TransitionDesktop(ctx, d.ID, store.DesktopWriteGuard{
		AllocationID: stopped.AllocationID, Incarnation: stopped.Incarnation, OperationID: stopped.OperationID,
		ExpectedRevision: stopped.Revision, PermittedStatuses: []string{store.DesktopStatusStopped}, AllowQuarantined: true,
	}, store.DesktopTransition{NewIncarnation: 3, Quarantine: &yes, QuarantineReason: quarantineStartPending})
	require.NoError(t, err)
	e.bootBroker(2)
	rep, err = e.handler.ReconcileBroker(ctx, e.broker.ID)
	require.NoError(t, err)
	require.NoError(t, rep.Outcomes[0].Err)
	assert.Empty(t, e.mgr.Quarantined(), "older provider label with a newer Hub incarnation is not foreign")
	retried, err := e.handler.StartDesktop(ctx, d.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(3), retried.Incarnation)
	assert.Equal(t, store.DesktopStatusRunning, retried.Status)
	assert.False(t, retried.Quarantined)
}

func TestLifecycle_RunningButDispatchAttemptedIsNotEligible(t *testing.T) {
	e := newLifecycleEnv(t, 2)
	d := e.createDesktop(t, "r1")
	b := NewGuestBindings()
	id := identityOf(d, 1)
	require.NoError(t, b.Redeem(d, id))
	require.True(t, b.Eligible(d, id))
	attempted := *d
	attempted.DispatchState = store.DesktopDispatchAttempted
	assert.False(t, b.Eligible(&attempted, id), "running without a confirmed dispatch grants nothing")
}

// brokerGen reads the session generation the broker's own run reports.
func (e *lcEnv) brokerGen(t *testing.T, desktopID string) int64 {
	t.Helper()
	alloc, ok := e.mgr.GetByDesktopID(desktopID)
	require.True(t, ok)
	require.NotNil(t, alloc.Mux)
	return alloc.Mux.Status().SessionGeneration
}

type opShape struct {
	status       string
	quarantined  bool
	incarnation  int64
	hubGen       int64
	brokerGen    int64
	reason       string
	chargeSnap   [3]int
	controlPause bool
}

func (e *lcEnv) shape(t *testing.T, id string, withBroker bool) opShape {
	t.Helper()
	d := e.row(t, id)
	c, r, h := e.ledger.snapshot()
	sh := opShape{status: d.Status, quarantined: d.Quarantined, incarnation: d.Incarnation, hubGen: d.SessionGeneration,
		reason: d.QuarantineReason, chargeSnap: [3]int{c, r, h}, controlPause: d.ControlPaused}
	if withBroker {
		sh.brokerGen = e.brokerGen(t, id)
	}
	return sh
}

// Lost-reply Start and Restart converge, on warm and cold brokers and under
// duplicate inventory, to exactly what a normal completion produces.
func TestLifecycle_LostReplyStartAndRestartConvergeLikeNormalCompletion(t *testing.T) {
	type start struct {
		name string
		verb desktop.ManagementVerb
		from string // stopped or running
	}
	for _, sc := range []start{
		{"start-from-stopped", desktop.VerbStart, "stopped"},
		{"restart-from-running", desktop.VerbRestart, "running"},
		{"restart-from-stopped", desktop.VerbRestart, "stopped"},
	} {
		for _, cold := range []bool{false, true} {
			name := sc.name + "/warm"
			if cold {
				name = sc.name + "/cold"
			}
			t.Run(name, func(t *testing.T) {
				e := newLifecycleEnv(t, 3)
				ctx := context.Background()
				drive := func(id string) error {
					if sc.from == "stopped" {
						if _, err := e.handler.StopDesktop(ctx, id); err != nil {
							return err
						}
					}
					var err error
					if sc.verb == desktop.VerbStart {
						_, err = e.handler.StartDesktop(ctx, id)
					} else {
						_, err = e.handler.RestartDesktop(ctx, id)
					}
					return err
				}
				// Baseline: the same operation completing normally.
				base := e.createDesktop(t, "base")
				require.NoError(t, drive(base.ID))
				want := e.shape(t, base.ID, true)
				require.Equal(t, store.DesktopStatusRunning, want.status)
				require.Equal(t, int64(2), want.incarnation)
				require.Equal(t, int64(2), want.hubGen)
				require.Equal(t, want.hubGen, want.brokerGen)

				// The same operation with the broker's reply lost.
				d := e.createDesktop(t, "lost")
				e.mf.setLose(sc.verb, true)
				require.Error(t, drive(d.ID))
				e.mf.setLose(sc.verb, false)
				mid := e.row(t, d.ID)
				assert.True(t, mid.Quarantined)
				assert.Equal(t, quarantineStartPending, mid.QuarantineReason)
				assert.Equal(t, int64(2), mid.SessionGeneration, "the target generation was fixed before dispatch")
				assert.True(t, mid.ControlPaused, "no inherited control while unresolved")
				if cold {
					e.bootBroker(3)
				}
				var settled int64
				for i := 0; i < 3; i++ { // duplicate inventory
					rep, err := e.handler.ReconcileBroker(ctx, e.broker.ID)
					require.NoError(t, err)
					for _, o := range rep.Outcomes {
						if o.DesktopID == d.ID {
							require.NoError(t, o.Err)
						}
					}
					if i == 0 {
						settled = e.row(t, d.ID).Revision
					}
				}
				got := e.shape(t, d.ID, true)
				want.chargeSnap = [3]int{2, 0, 2}
				assert.Equal(t, want, got)
				assert.Equal(t, settled, e.row(t, d.ID).Revision, "duplicate inventory writes nothing")
				assert.Equal(t, int64(2), got.hubGen, "never incremented again on replay")
			})
		}
	}
}

// The Hub commits the next incarnation and then never reaches the broker:
// inventory of the still-running (or stopped) old run must not confirm it.
func TestLifecycle_OlderRunNeverConfirmsCommittedNextIncarnation(t *testing.T) {
	for _, from := range []string{"running", "stopped"} {
		for _, cold := range []bool{false, true} {
			name := from + "/warm"
			if cold {
				name = from + "/cold"
			}
			t.Run(name, func(t *testing.T) {
				e := newLifecycleEnv(t, 2)
				ctx := context.Background()
				d := e.createDesktop(t, "r1")
				verb := desktop.VerbRestart
				if from == "stopped" {
					_, err := e.handler.StopDesktop(ctx, d.ID)
					require.NoError(t, err)
					verb = desktop.VerbStart
				}
				e.mf.setDrop(verb, true)
				var err error
				if verb == desktop.VerbStart {
					_, err = e.handler.StartDesktop(ctx, d.ID)
				} else {
					_, err = e.handler.RestartDesktop(ctx, d.ID)
				}
				require.Error(t, err)
				e.mf.setDrop(verb, false)
				pending := e.row(t, d.ID)
				require.Equal(t, int64(2), pending.Incarnation)
				require.Equal(t, int64(2), pending.SessionGeneration)
				require.True(t, pending.Quarantined)
				if cold {
					e.bootBroker(2)
				}

				// A valid guest redemption for the committed incarnation does
				// not turn the older provider run into the new one.
				b := NewGuestBindings()
				id := identityOf(pending, 1)
				if pending.Status != store.DesktopStatusStopped {
					require.NoError(t, b.Redeem(pending, id))
				}
				for i := 0; i < 3; i++ {
					rep, rerr := e.handler.ReconcileBroker(ctx, e.broker.ID)
					require.NoError(t, rerr)
					require.NoError(t, rep.Outcomes[0].Err)
					got := e.row(t, d.ID)
					assert.True(t, got.Quarantined, "still pending")
					assert.Equal(t, quarantineStartPending, got.QuarantineReason)
					assert.Equal(t, pending.Status, got.Status)
					assert.Equal(t, pending.Revision, got.Revision, "inventory of the older run writes nothing")
					assert.False(t, b.Eligible(got, id))
				}
				c, r, h := e.ledger.snapshot()
				assert.Equal(t, [3]int{1, 0, 1}, [3]int{c, r, h}, "charge retained")

				// The original operation retried completes it once.
				var done *store.Desktop
				if verb == desktop.VerbStart {
					done, err = e.handler.StartDesktop(ctx, d.ID)
				} else {
					done, err = e.handler.RestartDesktop(ctx, d.ID)
				}
				require.NoError(t, err)
				assert.Equal(t, store.DesktopStatusRunning, done.Status)
				assert.False(t, done.Quarantined)
				assert.Equal(t, int64(2), done.Incarnation)
				assert.Equal(t, int64(2), done.SessionGeneration, "same target as before dispatch")
				assert.Equal(t, int64(2), e.brokerGen(t, d.ID))
				c, r, h = e.ledger.snapshot()
				assert.Equal(t, [3]int{1, 0, 1}, [3]int{c, r, h})
			})
		}
	}
}

func TestLifecycle_StopPendingWithLiveProviderStaysPendingThenRetryCompletes(t *testing.T) {
	e := newLifecycleEnv(t, 2)
	ctx := context.Background()
	d := e.createDesktop(t, "r1")
	e.mf.setDrop(desktop.VerbStop, true)
	_, err := e.handler.StopDesktop(ctx, d.ID)
	require.Error(t, err)
	e.mf.setDrop(desktop.VerbStop, false)
	pending := e.row(t, d.ID)
	require.Equal(t, quarantineStopPending, pending.QuarantineReason)

	rep, err := e.handler.ReconcileBroker(ctx, e.broker.ID)
	require.NoError(t, err)
	require.NoError(t, rep.Outcomes[0].Err)
	got := e.row(t, d.ID)
	assert.Equal(t, pending.Revision, got.Revision, "a live provider keeps the stop pending")
	assert.Equal(t, quarantineStopPending, got.QuarantineReason)
	assert.Equal(t, store.DesktopStatusRunning, got.Status)

	stopped, err := e.handler.StopDesktop(ctx, d.ID)
	require.NoError(t, err)
	assert.Equal(t, store.DesktopStatusStopped, stopped.Status)
	assert.False(t, stopped.Quarantined)
}

func TestLifecycle_StableStoppedWithUnexpectedLiveWorkloadIsQuarantined(t *testing.T) {
	e := newLifecycleEnv(t, 2)
	ctx := context.Background()
	d := e.createDesktop(t, "r1")
	_, err := e.handler.StopDesktop(ctx, d.ID)
	require.NoError(t, err)
	e.prov.mu.Lock()
	ent := e.prov.entries[d.AllocationID]
	ent.Running = true
	e.prov.entries[d.AllocationID] = ent
	e.prov.mu.Unlock()
	for i := 0; i < 2; i++ {
		_, err = e.handler.ReconcileBroker(ctx, e.broker.ID)
		require.NoError(t, err)
	}
	got := e.row(t, d.ID)
	assert.Equal(t, store.DesktopStatusStopped, got.Status, "inventory cannot start a second operation or reinstate a run")
	assert.True(t, got.Quarantined)
	assert.Contains(t, got.QuarantineReason, "stopped desktop")
	c, r, h := e.ledger.snapshot()
	assert.Equal(t, [3]int{1, 0, 1}, [3]int{c, r, h})
}

func TestLifecycle_ConcurrentDeleteAndRecoveryOfPendingStartReleasesOnce(t *testing.T) {
	e := newLifecycleEnv(t, 2)
	ctx := context.Background()
	d := e.createDesktop(t, "r1")
	e.mf.setLose(desktop.VerbRestart, true)
	_, err := e.handler.RestartDesktop(ctx, d.ID)
	require.Error(t, err)
	e.mf.setLose(desktop.VerbRestart, false)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = e.handler.ReconcileBroker(ctx, e.broker.ID)
	}()
	go func() {
		defer wg.Done()
		resp := e.doJSON(t, http.MethodDelete, "/api/v1/desktops/"+d.ID, "owner-1", store.DesktopPrincipalHuman, nil)
		_ = resp.Body.Close()
	}()
	wg.Wait()
	// Whatever interleaving happened, a final delete and reconcile converge.
	resp := e.doJSON(t, http.MethodDelete, "/api/v1/desktops/"+d.ID, "owner-1", store.DesktopPrincipalHuman, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_ = resp.Body.Close()
	_, err = e.handler.ReconcileBroker(ctx, e.broker.ID)
	require.NoError(t, err)
	got := e.row(t, d.ID)
	assert.Equal(t, store.DesktopStatusDeleted, got.Status)
	assert.True(t, got.CapacityReleased)
	assert.False(t, e.prov.has(d.AllocationID))
	_, r, h := e.ledger.snapshot()
	assert.Equal(t, [2]int{1, 0}, [2]int{r, h})
}

// observationTransition is the closed-set contract; every cell is pinned.
func TestObservationTransitionContract(t *testing.T) {
	row := func(status string, quarantined bool, reason, dispatch string) *store.Desktop {
		return &store.Desktop{Status: status, Quarantined: quarantined, QuarantineReason: reason, DispatchState: dispatch, Incarnation: 2}
	}
	create := row(store.DesktopStatusProvisioning, true, quarantineLostReply, store.DesktopDispatchAttempted)
	startFromStopped := row(store.DesktopStatusStopped, true, quarantineStartPending, store.DesktopDispatchConfirmed)
	restartFromRunning := row(store.DesktopStatusRunning, true, quarantineStartPending, store.DesktopDispatchConfirmed)
	stopPending := row(store.DesktopStatusRunning, true, quarantineStopPending, store.DesktopDispatchConfirmed)
	stopped := row(store.DesktopStatusStopped, false, "", store.DesktopDispatchConfirmed)
	running := row(store.DesktopStatusRunning, false, "", store.DesktopDispatchConfirmed)
	paused := row(store.DesktopStatusPaused, false, "", store.DesktopDispatchConfirmed)

	type want struct {
		status     string
		quarantine *bool
	} // zero value: no transition
	no, yes := false, true
	none := want{}
	cases := []struct {
		name  string
		d     *store.Desktop
		state string
		inc   int64
		conf  bool
		want  want
	}{
		{"create+live same run", create, desktop.StateLive, 2, true, want{store.DesktopStatusRunning, &no}},
		{"create+live other run", create, desktop.StateLive, 1, true, none},
		{"create+stopped", create, desktop.StateStopped, 2, true, none},
		{"create+absent", create, desktop.StateAbsent, 2, true, none},
		{"start-from-stopped+live same", startFromStopped, desktop.StateLive, 2, true, want{store.DesktopStatusRunning, &no}},
		{"restart-from-running+live same", restartFromRunning, desktop.StateLive, 2, true, want{store.DesktopStatusRunning, &no}},
		{"start+live older run", startFromStopped, desktop.StateLive, 1, true, none},
		{"restart+live older run", restartFromRunning, desktop.StateLive, 1, true, none},
		{"start+stopped older", startFromStopped, desktop.StateStopped, 1, true, none},
		{"start+live newer label", startFromStopped, desktop.StateLive, 3, true, none},
		{"start+absent confirmed", startFromStopped, desktop.StateAbsent, 2, true, want{store.DesktopStatusLost, &no}},
		{"start+absent unconfirmed", startFromStopped, desktop.StateAbsent, 2, false, none},
		{"start+unknown", startFromStopped, desktop.StateUnknown, 0, false, none},
		{"stop pending+live", stopPending, desktop.StateLive, 2, true, none},
		{"stop pending+stopped same", stopPending, desktop.StateStopped, 2, true, want{store.DesktopStatusStopped, &no}},
		{"stop pending+stopped older", stopPending, desktop.StateStopped, 1, true, none},
		{"stop pending+absent", stopPending, desktop.StateAbsent, 2, true, want{store.DesktopStatusLost, &no}},
		{"stable stopped+live", stopped, desktop.StateLive, 2, true, want{"", &yes}},
		{"stable stopped+stopped", stopped, desktop.StateStopped, 2, true, none},
		{"stable stopped+absent", stopped, desktop.StateAbsent, 2, true, want{store.DesktopStatusLost, &no}},
		{"stable running+live", running, desktop.StateLive, 2, true, none},
		{"stable running+stopped", running, desktop.StateStopped, 2, true, want{"", &yes}},
		{"stable running+absent", running, desktop.StateAbsent, 2, true, want{store.DesktopStatusLost, &no}},
		{"stable paused+live", paused, desktop.StateLive, 2, true, none},
		{"stable paused+stopped", paused, desktop.StateStopped, 2, true, want{"", &yes}},
		{"stable running+older run", running, desktop.StateLive, 1, true, want{"", &yes}},
		{"stable running+newer label", running, desktop.StateLive, 7, true, want{"", &yes}},
		{"stable running+quarantined by broker", running, desktop.StateQuarantined, 2, true, want{"", &yes}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := observationTransition(c.d, c.state, c.inc, c.conf, "")
			if c.want == none {
				assert.Nil(t, got)
				return
			}
			require.NotNil(t, got)
			assert.Equal(t, c.want.status, got.Status)
			require.NotNil(t, got.Quarantine)
			assert.Equal(t, *c.want.quarantine, *got.Quarantine)
			assert.Zero(t, got.NewIncarnation+got.NewSessionGeneration, "an observation never rotates identity")
		})
	}
}

// A cold broker with matching provider inventory refuses the retried create
// until it has reconciled. The Hub reconciles without holding the per-desktop
// lock, the client retries the same request, and, on the real budget ledger,
// exactly one operation, allocation and charge result.
func TestLifecycle_CreateRetryAfterBrokerReconciliationConvergesOnOneCharge(t *testing.T) {
	e := newLifecycleEnv(t, 2)
	ctx := context.Background()
	e.fa.loseReply = func() error { return errors.New("broker reply lost") }
	resp := e.create(t, "owner-1", CreateDesktopRequest{Name: "Retry", RequestID: "r1"})
	require.Equal(t, http.StatusBadGateway, resp.StatusCode)
	_ = resp.Body.Close()
	e.fa.loseReply = nil
	items, err := e.st.ListDesktopsByProject(ctx, e.proj.ID)
	require.NoError(t, err)
	require.Len(t, items, 1)
	d := items[0]
	require.True(t, e.prov.has(d.AllocationID), "the provider holds the workload the lost reply described")

	e.bootBroker(2) // cold broker: nothing is admitted until reconciled
	done := make(chan *http.Response, 1)
	go func() { done <- e.create(t, "owner-1", CreateDesktopRequest{Name: "Retry", RequestID: "r1"}) }()
	select {
	case resp = <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("the retried create did not complete: the desktop lock is held across reconciliation")
	}
	require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
	assert.Equal(t, "broker_reconciling", errCode(decodeBody(t, resp)))
	assert.True(t, e.mgr.Reconciled())
	got := e.row(t, d.ID)
	assert.Equal(t, store.DesktopStatusRunning, got.Status, "matching inventory confirmed the same launch")
	assert.False(t, got.Quarantined)

	resp = e.create(t, "owner-1", CreateDesktopRequest{Name: "Retry", RequestID: "r1"})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, d.ID, stringID(t, decodeBody(t, resp)))
	items, err = e.st.ListDesktopsByProject(ctx, e.proj.ID)
	require.NoError(t, err)
	assert.Len(t, items, 1)
	c, r, h := e.ledger.snapshot()
	assert.Equal(t, [3]int{1, 0, 1}, [3]int{c, r, h}, "one charge on the real ledger")
	assert.Len(t, e.prov.entries, 1, "one allocation")
}

func TestLifecycle_DeleteWinsBeforeCreateRetryAfterReconciliationNeverResurrects(t *testing.T) {
	e := newLifecycleEnv(t, 1)
	ctx := context.Background()
	e.fa.loseReply = func() error { return errors.New("broker reply lost") }
	resp := e.create(t, "owner-1", CreateDesktopRequest{Name: "Gone", RequestID: "r1"})
	require.Equal(t, http.StatusBadGateway, resp.StatusCode)
	_ = resp.Body.Close()
	e.fa.loseReply = nil
	items, _ := e.st.ListDesktopsByProject(ctx, e.proj.ID)
	d := items[0]
	e.bootBroker(1)

	// The provider cannot answer yet: capacity stays retained.
	e.prov.setInvErr(errors.New("provider api unavailable"))
	resp = e.doJSON(t, http.MethodDelete, "/api/v1/desktops/"+d.ID, "owner-1", store.DesktopPrincipalHuman, nil)
	require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
	_ = resp.Body.Close()
	c, r, h := e.ledger.snapshot()
	assert.Equal(t, [3]int{1, 0, 1}, [3]int{c, r, h}, "uncertain capacity is retained")
	creates := e.fa.creates.Load()

	// Authoritative absence is established by the cancellation fence and a
	// definitive provider answer; the delete retry releases once.
	e.prov.setInvErr(nil)
	for i := 0; i < 2; i++ {
		resp = e.doJSON(t, http.MethodDelete, "/api/v1/desktops/"+d.ID, "owner-1", store.DesktopPrincipalHuman, nil)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		_ = resp.Body.Close()
	}
	c, r, h = e.ledger.snapshot()
	assert.Equal(t, [3]int{1, 1, 0}, [3]int{c, r, h}, "exactly one release")
	assert.False(t, e.prov.has(d.AllocationID))

	// The client's retry of the same request is refused: no dispatch, no
	// charge, no resurrection, even though the broker is now reconciled.
	for i := 0; i < 2; i++ {
		resp = e.create(t, "owner-1", CreateDesktopRequest{Name: "Gone", RequestID: "r1"})
		require.Equal(t, http.StatusGone, resp.StatusCode)
		assert.Equal(t, ErrCodeDesktopDeleted, errCode(decodeBody(t, resp)))
	}
	assert.Equal(t, creates, e.fa.creates.Load(), "no new dispatch")
	assert.False(t, e.prov.has(d.AllocationID))
	c, r, h = e.ledger.snapshot()
	assert.Equal(t, [3]int{1, 1, 0}, [3]int{c, r, h})
	// A late inventory result cannot overwrite the newer deleted revision.
	_, err := e.handler.ReconcileBroker(ctx, e.broker.ID)
	require.NoError(t, err)
	assert.Equal(t, store.DesktopStatusDeleted, e.row(t, d.ID).Status)

	// The released capacity is reusable by a different request.
	resp = e.create(t, "owner-1", CreateDesktopRequest{Name: "Next", RequestID: "r2"})
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	_ = resp.Body.Close()
	c, r, h = e.ledger.snapshot()
	assert.Equal(t, [3]int{2, 1, 1}, [3]int{c, r, h})
}

// An observation computed from a provider inventory is applied only to the row
// revision and incarnation it was computed for. Advancing either between the
// inventory reply and the apply discards the observation with no transition.
func TestLifecycle_InventoryObservationStaleAfterRowAdvancesIsDiscarded(t *testing.T) {
	for _, advance := range []string{"revision-only", "incarnation"} {
		t.Run(advance, func(t *testing.T) {
			e := newLifecycleEnv(t, 2)
			ctx := context.Background()
			d := e.createDesktop(t, "o1-"+advance)
			// The provider no longer lists the workload: applied to the row it
			// was computed for, this confirmed absence would end the run.
			e.prov.remove(d.AllocationID)

			var bumped *store.Desktop
			e.mf.mu.Lock()
			e.mf.afterManage = func(v desktop.ManagementVerb) {
				if v != desktop.VerbInventory || bumped != nil {
					return
				}
				cur := e.row(t, d.ID)
				yes := true
				tr := store.DesktopTransition{Quarantine: &yes, QuarantineReason: "test-bump"}
				if advance == "incarnation" {
					tr.NewIncarnation = cur.Incarnation + 1
				}
				var err error
				bumped, err = e.st.TransitionDesktop(ctx, d.ID, store.DesktopWriteGuard{
					AllocationID: cur.AllocationID, Incarnation: cur.Incarnation, OperationID: cur.OperationID,
					ExpectedRevision: cur.Revision, PermittedStatuses: []string{cur.Status}, AllowQuarantined: true,
				}, tr)
				require.NoError(t, err)
			}
			e.mf.mu.Unlock()

			rep, err := e.handler.ReconcileBroker(ctx, e.broker.ID)
			require.NoError(t, err)
			require.NotNil(t, bumped)
			require.Len(t, rep.Outcomes, 1)
			assert.ErrorIs(t, rep.Outcomes[0].Err, ErrReportStale)

			after := e.row(t, d.ID)
			assert.Equal(t, bumped.Revision, after.Revision, "the stale observation wrote nothing")
			assert.Equal(t, bumped.Status, after.Status)
			assert.Equal(t, bumped.Incarnation, after.Incarnation)
			assert.Equal(t, "test-bump", after.QuarantineReason)
			assert.Equal(t, store.DesktopStatusRunning, after.Status)
		})
	}
}
