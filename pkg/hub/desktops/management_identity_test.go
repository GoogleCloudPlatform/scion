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
	"maps"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/desktop"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func newMgmtOnlyManager(brokerID string, prov desktop.ManagementProvider) *desktop.BrokerDesktopManager {
	return desktop.NewBrokerDesktopManager(desktop.BrokerDesktopConfig{
		BrokerID: brokerID, TargetID: "linux:" + brokerID,
		SupportedWorkloads: []string{"desktops"}, EnabledWorkloads: []string{"desktops"},
		MaxDesktops:        2,
		ManagementProvider: prov,
	})
}

// newMgmtIdentityEnv wires the real LocalBrokerAdapter, with no wrapper, to a
// reconciled management-only broker holding one running desktop.
func newMgmtIdentityEnv(t *testing.T) (*intentEnv, *hubMgmtProvider, *desktop.BrokerDesktopManager, string) {
	t.Helper()
	ie := newIntentEnv(t, 2)
	prov := newHubMgmtProvider()
	mgr := newMgmtOnlyManager(ie.broker.ID, prov)
	ie.adapter.RegisterBroker(ie.broker.ID, mgr)
	ie.deps.setAdapter(ie.adapter)
	_, err := ie.handler.ReconcileBroker(context.Background(), ie.broker.ID)
	require.NoError(t, err)
	resp := ie.create(t, "owner-1", CreateDesktopRequest{Name: "D1", RequestID: "req-1"})
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	return ie, prov, mgr, stringID(t, decodeBody(t, resp))
}

func assertReleasedOnce(t *testing.T, ie *intentEnv, mgr *desktop.BrokerDesktopManager, desktopID string) {
	t.Helper()
	row, err := ie.st.GetDesktop(context.Background(), desktopID)
	require.NoError(t, err)
	assert.True(t, row.CapacityReleased)
	used, _, released := mgr.CapacitySnapshot()
	assert.Zero(t, used)
	assert.Equal(t, 1, released)
	charges, releases, held := ie.ledger.snapshot()
	assert.Equal(t, []int{1, 1, 0}, []int{charges, releases, held})
}

func TestManagementIdentity_LocalAdapter_ColdReconcileAdopts(t *testing.T) {
	ctx := context.Background()
	ie, prov, _, dID := newMgmtIdentityEnv(t)

	cold := newMgmtOnlyManager(ie.broker.ID, prov)
	ie.adapter.RegisterBroker(ie.broker.ID, cold)
	rep, err := ie.handler.ReconcileBroker(ctx, ie.broker.ID)
	require.NoError(t, err)
	require.Len(t, rep.Outcomes, 1)
	assert.Equal(t, desktop.StateLive, rep.Outcomes[0].State)
	row, err := ie.st.GetDesktop(ctx, dID)
	require.NoError(t, err)
	assert.Equal(t, store.DesktopStatusRunning, row.Status)
	assert.False(t, row.Quarantined)

	// Create replay under the same request does not start a second workload.
	resp := ie.create(t, "owner-1", CreateDesktopRequest{Name: "D1", RequestID: "req-1"})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, dID, stringID(t, decodeBody(t, resp)))
	assert.Len(t, prov.instances, 1)

	require.Equal(t, http.StatusOK, ie.deleteDesktopHTTP(t, dID))
	require.Equal(t, http.StatusOK, ie.deleteDesktopHTTP(t, dID))
	assertReleasedOnce(t, ie, cold, dID)
}

func TestManagementIdentity_LocalAdapter_DeleteReleasesOnce(t *testing.T) {
	ie, prov, mgr, dID := newMgmtIdentityEnv(t)

	require.Equal(t, http.StatusOK, ie.deleteDesktopHTTP(t, dID))
	require.Equal(t, http.StatusOK, ie.deleteDesktopHTTP(t, dID))
	assert.Empty(t, prov.instances)
	assertReleasedOnce(t, ie, mgr, dID)
}

// hookedAdapter embeds the real LocalBrokerAdapter, so the Handlers still pin
// through it, and adds barriers either side of Manage.
type hookedAdapter struct {
	*LocalBrokerAdapter
	before, after func(desktop.ManagementCommand)
	sent          []desktop.ManagementCommand
}

func (a *hookedAdapter) Manage(ctx context.Context, brokerID string, cmd desktop.ManagementCommand) (desktop.ManagementResult, error) {
	a.sent = append(a.sent, cmd)
	if a.before != nil {
		a.before(cmd)
	}
	res, err := a.LocalBrokerAdapter.Manage(ctx, brokerID, cmd)
	if a.after != nil {
		a.after(cmd)
	}
	return res, err
}

// countingProvider counts provider I/O and can hold a reply in flight.
type countingProvider struct {
	*hubMgmtProvider
	inventories, destroys  int
	onInventory, onDestroy func()
}

func (p *countingProvider) Inventory(ctx context.Context) ([]desktop.ManagementInventoryEntry, error) {
	p.inventories++
	out, err := p.hubMgmtProvider.Inventory(ctx)
	if hook := p.onInventory; hook != nil {
		p.onInventory = nil
		hook()
	}
	return out, err
}

func (p *countingProvider) DestroyInstance(ctx context.Context, id string, want desktop.ManagementInstanceIdentity) error {
	p.destroys++
	err := p.hubMgmtProvider.DestroyInstance(ctx, id, want)
	if hook := p.onDestroy; hook != nil {
		p.onDestroy = nil
		hook()
	}
	return err
}

// cloneProvider returns an independent provider holding the same workloads.
func cloneProvider(p *hubMgmtProvider) *countingProvider {
	c := newHubMgmtProvider()
	p.mu.Lock()
	defer p.mu.Unlock()
	maps.Copy(c.instances, p.instances)
	return &countingProvider{hubMgmtProvider: c}
}

func assertRetained(t *testing.T, ie *intentEnv, desktopID string) {
	t.Helper()
	row, err := ie.st.GetDesktop(context.Background(), desktopID)
	require.NoError(t, err)
	assert.False(t, row.CapacityReleased)
	assert.NotEqual(t, store.DesktopStatusLost, row.Status)
	_, releases, held := ie.ledger.snapshot()
	assert.Zero(t, releases)
	assert.Equal(t, 1, held)
}

func TestManagementIdentity_ReplacedBeforeSend(t *testing.T) {
	type replacement struct {
		name string
		// swap re-registers the broker between mode selection and send.
		swap func(a *LocalBrokerAdapter, brokerID string, old, next, legacy *desktop.BrokerDesktopManager)
		// endsLegacy marks a replacement that leaves a legacy registration.
		startsLegacy, endsLegacy bool
	}
	cases := []replacement{
		{name: "same manager", swap: func(a *LocalBrokerAdapter, id string, old, _, _ *desktop.BrokerDesktopManager) {
			a.RegisterBroker(id, old)
		}},
		{name: "same mode", swap: func(a *LocalBrokerAdapter, id string, _, next, _ *desktop.BrokerDesktopManager) {
			a.RegisterBroker(id, next)
		}},
		{name: "A to B to A", swap: func(a *LocalBrokerAdapter, id string, old, next, _ *desktop.BrokerDesktopManager) {
			a.RegisterBroker(id, next)
			a.RegisterBroker(id, old)
		}},
		{name: "management to legacy", endsLegacy: true, swap: func(a *LocalBrokerAdapter, id string, _, _, legacy *desktop.BrokerDesktopManager) {
			a.RegisterBroker(id, legacy)
		}},
		{name: "legacy to management", startsLegacy: true, swap: func(a *LocalBrokerAdapter, id string, _, next, _ *desktop.BrokerDesktopManager) {
			a.RegisterBroker(id, next)
		}},
	}
	for _, tc := range cases {
		for _, verb := range []desktop.ManagementVerb{desktop.VerbInventory, desktop.VerbDelete} {
			t.Run(tc.name+"/"+string(verb), func(t *testing.T) {
				ctx := context.Background()
				ie := newIntentEnv(t, 2)
				legacy := ie.mgr
				prov := &countingProvider{hubMgmtProvider: newHubMgmtProvider()}
				old := newMgmtOnlyManager(ie.broker.ID, prov)
				if tc.startsLegacy {
					old = legacy
				}
				ie.adapter.RegisterBroker(ie.broker.ID, old)
				adapter := &hookedAdapter{LocalBrokerAdapter: ie.adapter}
				ie.deps.setAdapter(adapter)
				_, err := ie.handler.ReconcileBroker(ctx, ie.broker.ID)
				require.NoError(t, err)
				resp := ie.create(t, "owner-1", CreateDesktopRequest{Name: "D1", RequestID: "req-1"})
				require.Equal(t, http.StatusCreated, resp.StatusCode)
				dID := stringID(t, decodeBody(t, resp))

				nextProv := cloneProvider(prov.hubMgmtProvider)
				next := newMgmtOnlyManager(ie.broker.ID, nextProv)
				adapter.before = func(desktop.ManagementCommand) {
					adapter.before = nil
					tc.swap(ie.adapter, ie.broker.ID, old, next, legacy)
				}
				inventories := prov.inventories
				if verb == desktop.VerbInventory {
					_, err = ie.handler.ReconcileBroker(ctx, ie.broker.ID)
					require.ErrorIs(t, err, errBrokerRegistrationChanged)
					assert.ErrorContains(t, err, "not sent")
				} else {
					assert.Equal(t, http.StatusServiceUnavailable, ie.deleteDesktopHTTP(t, dID))
				}
				assert.Nil(t, adapter.before, "the barrier must have run")
				assert.Equal(t, inventories, prov.inventories)
				assert.Zero(t, prov.destroys+nextProv.destroys)
				assert.Zero(t, nextProv.inventories)
				assertRetained(t, ie, dID)

				// The next command is shaped for the registration now current.
				row, err := ie.st.GetDesktop(ctx, dID)
				require.NoError(t, err)
				wantOpID := row.OperationID
				if tc.endsLegacy {
					wantOpID = ""
				}
				adapter.sent = nil
				_, err = ie.handler.ReconcileBroker(ctx, ie.broker.ID)
				require.NoError(t, err)
				require.Len(t, adapter.sent, 1)
				require.Len(t, adapter.sent[0].Expected, 1)
				assert.Equal(t, wantOpID, adapter.sent[0].Expected[0].OperationID)
			})
		}
	}
}

func TestManagementIdentity_MissingOrInvalidRegistrationRefused(t *testing.T) {
	prov := &countingProvider{hubMgmtProvider: newHubMgmtProvider()}
	cases := map[string]func(ie *intentEnv){
		"missing": func(ie *intentEnv) {
			delete(ie.adapter.brokers, ie.broker.ID)
		},
		"nil manager": func(ie *intentEnv) {
			ie.adapter.RegisterBroker(ie.broker.ID, nil)
		},
		"mixed configuration": func(ie *intentEnv) {
			ie.adapter.RegisterBroker(ie.broker.ID, desktop.NewBrokerDesktopManager(desktop.BrokerDesktopConfig{
				BrokerID: ie.broker.ID, ManagementProvider: prov, Provider: newHubProvider(),
			}))
		},
	}
	for name, invalidate := range cases {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			ie, _, _, dID := newMgmtIdentityEnv(t)
			adapter := &hookedAdapter{LocalBrokerAdapter: ie.adapter}
			ie.deps.setAdapter(adapter)
			invalidate(ie)

			_, err := ie.handler.ReconcileBroker(ctx, ie.broker.ID)
			require.Error(t, err)
			assert.Equal(t, http.StatusServiceUnavailable, ie.deleteDesktopHTTP(t, dID))
			assert.Empty(t, adapter.sent, "refused before send")
			_, err = ie.adapter.Manage(ctx, ie.broker.ID, desktop.ManagementCommand{Verb: desktop.VerbInventory})
			require.Error(t, err)
			assert.Zero(t, prov.inventories+prov.destroys)
			assertRetained(t, ie, dID)
		})
	}
}

// A reply from a replaced registration says the workload is absent while the
// replacement still runs it.
func TestManagementIdentity_DelayedAbsentReplyAgainstReplacement(t *testing.T) {
	for _, verb := range []desktop.ManagementVerb{desktop.VerbInventory, desktop.VerbDelete} {
		t.Run(string(verb), func(t *testing.T) {
			ctx := context.Background()
			ie, base, _, dID := newMgmtIdentityEnv(t)
			oldProv := cloneProvider(base)
			old := newMgmtOnlyManager(ie.broker.ID, oldProv)
			ie.adapter.RegisterBroker(ie.broker.ID, old)
			_, err := ie.handler.ReconcileBroker(ctx, ie.broker.ID)
			require.NoError(t, err)

			liveProv := cloneProvider(base)
			live := newMgmtOnlyManager(ie.broker.ID, liveProv)
			// The hook re-registers while the old manager is still executing,
			// which would deadlock if the adapter held its lock over Execute.
			replace := func() { ie.adapter.RegisterBroker(ie.broker.ID, live) }
			if verb == desktop.VerbInventory {
				clear(oldProv.instances)
				oldProv.onInventory = replace
				_, err = ie.handler.ReconcileBroker(ctx, ie.broker.ID)
				require.ErrorIs(t, err, errBrokerRegistrationChanged)
			} else {
				oldProv.onDestroy = replace
				assert.Equal(t, http.StatusServiceUnavailable, ie.deleteDesktopHTTP(t, dID))
				_, _, released := old.CapacitySnapshot()
				assert.Equal(t, 1, released, "the old manager did answer released and absent")
			}
			assertRetained(t, ie, dID)
			assert.Len(t, liveProv.instances, 1)
			assert.Zero(t, liveProv.destroys)

			// A fresh reconcile of the replacement settles the row.
			_, err = ie.handler.ReconcileBroker(ctx, ie.broker.ID)
			require.NoError(t, err)
			assertRetained(t, ie, dID)
			require.Equal(t, http.StatusOK, ie.deleteDesktopHTTP(t, dID))
			assert.Empty(t, liveProv.instances)
			assertReleasedOnce(t, ie, live, dID)
		})
	}
}

// The reply arrives in time but the registration is replaced before the Hub
// applies it.
func TestManagementIdentity_ReplacedBeforeApplyingInventory(t *testing.T) {
	ctx := context.Background()
	ie, base, mgr, dID := newMgmtIdentityEnv(t)
	adapter := &hookedAdapter{LocalBrokerAdapter: ie.adapter}
	ie.deps.setAdapter(adapter)
	clear(base.instances)
	adapter.after = func(desktop.ManagementCommand) { ie.adapter.RegisterBroker(ie.broker.ID, mgr) }

	rep, err := ie.handler.ReconcileBroker(ctx, ie.broker.ID)
	require.NoError(t, err)
	require.Len(t, rep.Outcomes, 1)
	assert.Equal(t, desktop.StateAbsent, rep.Outcomes[0].State)
	assert.ErrorIs(t, rep.Outcomes[0].Err, ErrReportStale)
	assertRetained(t, ie, dID)
}

// A create whose registration is replaced in flight stays unresolved until the
// replacement reconciles, then replays without a second workload.
func TestManagementIdentity_ReplacedDuringCreate(t *testing.T) {
	ctx := context.Background()
	ie := newIntentEnv(t, 2)
	prov := newHubMgmtProvider()
	first := newMgmtOnlyManager(ie.broker.ID, prov)
	next := newMgmtOnlyManager(ie.broker.ID, prov)
	ie.adapter.RegisterBroker(ie.broker.ID, first)
	ie.deps.setAdapter(ie.adapter)
	_, err := ie.handler.ReconcileBroker(ctx, ie.broker.ID)
	require.NoError(t, err)
	prov.onCreate = func(desktop.ManagementCreateRequest) {
		prov.onCreate = nil
		ie.adapter.RegisterBroker(ie.broker.ID, next)
	}
	req := CreateDesktopRequest{Name: "D1", RequestID: "req-1"}

	resp := ie.create(t, "owner-1", req)
	require.Equal(t, http.StatusBadGateway, resp.StatusCode)
	_ = resp.Body.Close()
	rows, err := ie.st.ListDesktopsByBroker(ctx, ie.broker.ID)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, store.DesktopDispatchAttempted, rows[0].DispatchState)
	assertRetained(t, ie, rows[0].ID)

	_, err = ie.handler.ReconcileBroker(ctx, ie.broker.ID)
	require.NoError(t, err)
	resp = ie.create(t, "owner-1", req)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, rows[0].ID, stringID(t, decodeBody(t, resp)))
	assert.Len(t, prov.instances, 1)
	require.Equal(t, http.StatusOK, ie.deleteDesktopHTTP(t, rows[0].ID))
	assertReleasedOnce(t, ie, next, rows[0].ID)
}

func TestManagementIdentity_LegacyCommandShapeUnchanged(t *testing.T) {
	ctx := context.Background()
	ie := newIntentEnv(t, 2)
	adapter := &hookedAdapter{LocalBrokerAdapter: ie.adapter}
	ie.deps.setAdapter(adapter)
	resp := ie.create(t, "owner-1", CreateDesktopRequest{Name: "D1", RequestID: "req-1"})
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	dID := stringID(t, decodeBody(t, resp))
	row, err := ie.st.GetDesktop(ctx, dID)
	require.NoError(t, err)

	_, err = ie.handler.ReconcileBroker(ctx, ie.broker.ID)
	require.NoError(t, err)
	require.Len(t, adapter.sent, 1)
	assert.Equal(t, desktop.ManagementCommand{
		Verb: desktop.VerbInventory,
		Expected: []desktop.ExpectedAllocation{{
			AllocationID: row.AllocationID, DesktopID: row.ID, ProjectID: row.ProjectID,
			Incarnation: row.Incarnation, Revision: row.Revision, Name: row.Name,
			SessionGen: row.SessionGeneration, ControlGen: row.ControlGeneration,
		}},
	}, adapter.sent[0])

	adapter.sent = nil
	require.Equal(t, http.StatusOK, ie.deleteDesktopHTTP(t, dID))
	require.Len(t, adapter.sent, 1)
	deleting, err := ie.st.GetDesktop(ctx, dID)
	require.NoError(t, err)
	got := adapter.sent[0]
	assert.Less(t, got.Revision, deleting.Revision, "sent at the revision before release was recorded")
	got.Revision = 0
	assert.Equal(t, desktop.ManagementCommand{
		Verb: desktop.VerbDelete, ProjectID: row.ProjectID, DesktopID: row.ID,
		AllocationID: row.AllocationID, Incarnation: row.Incarnation,
	}, got)
	assertReleasedOnce(t, ie, ie.mgr, dID)
}

func TestManagementIdentity_ReplacedRegistrationCallbacksDropped(t *testing.T) {
	ie := newIntentEnv(t, 2)
	var calls int
	ie.adapter.SetOnSessionGeneration(func(string, string, int64) { calls++ })
	resp := ie.create(t, "owner-1", CreateDesktopRequest{Name: "D1", RequestID: "req-1"})
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	alloc, ok := ie.mgr.GetByDesktopID(stringID(t, decodeBody(t, resp)))
	require.True(t, ok)
	advance := func(gen int64) { alloc.Mux.Gate().UpdateFrame(desktop.MakeLiveTestFrame(32, 24, gen, 0x42)) }

	advance(100)
	require.Equal(t, 1, calls)
	ie.adapter.RegisterBroker(ie.broker.ID, ie.mgr)
	advance(101)
	require.Equal(t, 2, calls, "the same manager still owns the run")
	ie.adapter.RegisterBroker(ie.broker.ID, newMgmtOnlyManager(ie.broker.ID, newHubMgmtProvider()))
	advance(102)
	assert.Equal(t, 2, calls, "a replaced manager must not report into the Hub")
}

type selectorOnlyClient struct{ ManagementClient }

func (selectorOnlyClient) UsesManagementOperationIdentity(string) bool { return true }

func TestManagementIdentity_NonPinningAdapters(t *testing.T) {
	d, err := dispatchFor(context.Background(), selectorOnlyClient{}, "b")
	require.NoError(t, err)
	assert.True(t, d.includeOpID)
	assert.True(t, d.current())

	d, err = dispatchFor(context.Background(), struct{ ManagementClient }{}, "b")
	require.NoError(t, err)
	assert.False(t, d.includeOpID)
}
