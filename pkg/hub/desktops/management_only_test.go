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
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/desktop"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// hubMgmtProvider is a deterministic test-only ManagementProvider for Hub
// integration tests.
type hubMgmtProvider struct {
	mu           sync.Mutex
	instances    map[string]desktop.ManagementInstanceStatus
	nextID       int
	createCalls  int
	inspectCalls int
	destroyCalls int
	destroyedIDs []string
	onCreate     func(desktop.ManagementCreateRequest)
}

func newHubMgmtProvider() *hubMgmtProvider {
	return &hubMgmtProvider{
		instances: make(map[string]desktop.ManagementInstanceStatus),
	}
}

func (p *hubMgmtProvider) Inventory(context.Context) ([]desktop.ManagementInventoryEntry, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]desktop.ManagementInventoryEntry, 0, len(p.instances))
	for _, st := range p.instances {
		out = append(out, desktop.ManagementInventoryEntry{
			InstanceID:   st.InstanceID,
			AllocationID: st.AllocationID,
			DesktopID:    st.DesktopID,
			ProjectID:    st.ProjectID,
			Incarnation:  st.Incarnation,
			OperationID:  st.OperationID,
			Name:         st.Name,
			Running:      st.Running,
		})
	}
	return out, nil
}

func (p *hubMgmtProvider) Inspect(_ context.Context, instanceID string) (desktop.ManagementInstanceStatus, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.inspectCalls++
	st, ok := p.instances[instanceID]
	if !ok {
		return desktop.ManagementInstanceStatus{InstanceID: instanceID, Present: false}, nil
	}
	st.Present = true
	return st, nil
}

func (p *hubMgmtProvider) Create(_ context.Context, req desktop.ManagementCreateRequest) (desktop.ManagementInstanceStatus, error) {
	p.mu.Lock()
	hook := p.onCreate
	p.createCalls++
	p.mu.Unlock()
	if hook != nil {
		hook(req)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, existing := range p.instances {
		if existing.AllocationID == req.AllocationID && existing.OperationID == req.OperationID && existing.Incarnation == req.Incarnation {
			return existing, nil
		}
	}
	p.nextID++
	instID := fmt.Sprintf("hub-inst-%d", p.nextID)
	st := desktop.ManagementInstanceStatus{
		InstanceID:            instID,
		AllocationID:          req.AllocationID,
		DesktopID:             req.DesktopID,
		ProjectID:             req.ProjectID,
		Incarnation:           req.Incarnation,
		OperationID:           req.OperationID,
		Name:                  req.Name,
		Present:               true,
		Running:               true,
		InteractiveAppRunning: true,
		ProtectedDisplayReady: true,
		NonRootApp:            true,
	}
	p.instances[instID] = st
	return st, nil
}

func (p *hubMgmtProvider) DestroyInstance(_ context.Context, instanceID string, expected desktop.ManagementInstanceIdentity) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.destroyCalls++
	st, ok := p.instances[instanceID]
	if !ok {
		return nil
	}
	if st.InstanceID != expected.InstanceID ||
		st.AllocationID != expected.AllocationID ||
		st.DesktopID != expected.DesktopID ||
		st.ProjectID != expected.ProjectID ||
		st.Incarnation != expected.Incarnation ||
		st.OperationID != expected.OperationID {
		return fmt.Errorf("conditional destroy identity mismatch for %s", instanceID)
	}
	p.destroyedIDs = append(p.destroyedIDs, instanceID)
	delete(p.instances, instanceID)
	return nil
}

// controlledDualModeAdapter wraps the real *LocalBrokerAdapter, implements the
// package-private managementOperationIdentitySelector capability solely for
// explicitly selected management-only brokers, records every ManagementCommand
// sent, and delegates to the actual LocalBrokerAdapter.Manage (HMAC-SHA256
// signing + ManagementEndpoint.Execute).
type controlledDualModeAdapter struct {
	*LocalBrokerAdapter
	mu          sync.Mutex
	selected    map[string]bool
	recorded    []recordedMgmtCmd
	afterManage func(brokerID string, cmd desktop.ManagementCommand, res desktop.ManagementResult)
}

type recordedMgmtCmd struct {
	BrokerID string
	Cmd      desktop.ManagementCommand
}

func newControlledDualModeAdapter(base *LocalBrokerAdapter) *controlledDualModeAdapter {
	return &controlledDualModeAdapter{
		LocalBrokerAdapter: base,
		selected:           make(map[string]bool),
	}
}

func (a *controlledDualModeAdapter) setSelected(brokerID string, on bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.selected[brokerID] = on
}

func (a *controlledDualModeAdapter) UsesManagementOperationIdentity(brokerID string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.selected[brokerID]
}

func (a *controlledDualModeAdapter) Manage(ctx context.Context, brokerID string, cmd desktop.ManagementCommand) (desktop.ManagementResult, error) {
	a.mu.Lock()
	a.recorded = append(a.recorded, recordedMgmtCmd{BrokerID: brokerID, Cmd: cmd})
	after := a.afterManage
	a.mu.Unlock()

	res, err := a.LocalBrokerAdapter.Manage(ctx, brokerID, cmd)
	if err == nil && after != nil {
		after(brokerID, cmd, res)
	}
	return res, err
}

func (a *controlledDualModeAdapter) commandsFor(brokerID string, verb desktop.ManagementVerb) []desktop.ManagementCommand {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []desktop.ManagementCommand
	for _, r := range a.recorded {
		if r.BrokerID == brokerID && r.Cmd.Verb == verb {
			out = append(out, r.Cmd)
		}
	}
	return out
}

func TestManagementOnly_DualModeSameHub_LegacyAndManagementPeers(t *testing.T) {
	ctx := context.Background()
	ie := newIntentEnv(t, 4)

	// Add a second broker on the same Hub for management-only mode.
	mgmtBroker, _ := ie.seedBroker(t, ie.proj.ID, "mgmt-only", []string{"desktops"}, []string{"desktops"}, 4)
	ie.putBrokerSettings(t, mgmtBroker.ID, bigBudget(), false)

	// Legacy broker: SourceFactory + legacy Provider.
	legacyProv := newHubProvider()
	legacyMgr := desktop.NewBrokerDesktopManager(desktop.BrokerDesktopConfig{
		BrokerID: ie.broker.ID, TargetID: "linux:" + ie.broker.ID,
		SupportedWorkloads: []string{"desktops"}, EnabledWorkloads: []string{"desktops"},
		MaxDesktops: 4,
		Provider:    legacyProv,
		SourceFactory: func(_ context.Context, desktopID, allocationID string) (desktop.CaptureSource, error) {
			if !legacyProv.has(allocationID) {
				legacyProv.put(desktop.ProviderEntry{
					AllocationID: allocationID, DesktopID: desktopID, ProjectID: ie.proj.ID,
					Incarnation: 1, Running: true,
				})
			}
			return desktop.NewSyntheticCaptureSource(desktop.MakeLiveTestFrame(32, 24, 1, 0x42)), nil
		},
	})

	// Management-only broker: exclusive ManagementProvider (no SourceFactory, no Binding, no legacy Provider).
	mgmtProv := newHubMgmtProvider()
	mgmtMgr := desktop.NewBrokerDesktopManager(desktop.BrokerDesktopConfig{
		BrokerID: mgmtBroker.ID, TargetID: "linux:" + mgmtBroker.ID,
		SupportedWorkloads: []string{"desktops"}, EnabledWorkloads: []string{"desktops"},
		MaxDesktops:        4,
		ManagementProvider: mgmtProv,
	})

	adapter := newControlledDualModeAdapter(ie.adapter)
	adapter.RegisterBroker(ie.broker.ID, legacyMgr)
	adapter.RegisterBroker(mgmtBroker.ID, mgmtMgr)
	ie.deps.setAdapter(adapter)

	// Install host callbacks on LocalBrokerAdapter to prove zero callback
	// invocation/installation on management-only allocations.
	var hostPauseCalls, sessionGenCalls int
	adapter.SetOnHostPause(func(string, desktop.ControlAck) { hostPauseCalls++ })
	adapter.SetOnSessionGeneration(func(string, string, int64) { sessionGenCalls++ })

	// Reconcile both brokers initially to open admission.
	_, err := ie.handler.ReconcileBroker(ctx, ie.broker.ID)
	require.NoError(t, err)
	adapter.setSelected(mgmtBroker.ID, true)
	_, err = ie.handler.ReconcileBroker(ctx, mgmtBroker.ID)
	require.NoError(t, err)

	// Create one desktop on legacy-broker and one on mgmt-broker.
	respLeg := ie.create(t, "owner-1", CreateDesktopRequest{Name: "Legacy-D", BrokerID: ie.broker.ID, RequestID: "req-leg-1"})
	require.Equal(t, http.StatusCreated, respLeg.StatusCode)
	legID := stringID(t, decodeBody(t, respLeg))
	legRow, err := ie.st.GetDesktop(ctx, legID)
	require.NoError(t, err)
	require.NotEmpty(t, legRow.OperationID)

	respMgmt := ie.create(t, "owner-1", CreateDesktopRequest{Name: "Mgmt-D", BrokerID: mgmtBroker.ID, RequestID: "req-mgmt-1"})
	require.Equal(t, http.StatusCreated, respMgmt.StatusCode)
	mgmtID := stringID(t, decodeBody(t, respMgmt))
	mgmtRow, err := ie.st.GetDesktop(ctx, mgmtID)
	require.NoError(t, err)
	require.NotEmpty(t, mgmtRow.OperationID)

	// Prove zero mux and zero callback installation on management-only allocation.
	mgmtAlloc, ok := mgmtMgr.GetByDesktopID(mgmtID)
	require.True(t, ok)
	assert.Nil(t, mgmtAlloc.Mux, "management-only allocation must have nil Mux")
	assert.False(t, mgmtMgr.SourceVerified())
	assert.True(t, mgmtMgr.HasIsolatedProvider())
	_, live := adapter.StreamStatus(ctx, mgmtBroker.ID, mgmtID)
	assert.False(t, live)
	_, err = adapter.PauseAndAckControl(ctx, mgmtBroker.ID, mgmtID, mgmtRow.AllocationID, 2)
	assert.Error(t, err)
	assert.Zero(t, hostPauseCalls)
	assert.Zero(t, sessionGenCalls)

	// 1. Reconcile legacy broker: OperationID MUST be omitted on ExpectedAllocation.
	repLeg, err := ie.handler.ReconcileBroker(ctx, ie.broker.ID)
	require.NoError(t, err)
	require.Len(t, repLeg.Outcomes, 1)
	assert.Equal(t, desktop.StateLive, repLeg.Outcomes[0].State)
	legInvs := adapter.commandsFor(ie.broker.ID, desktop.VerbInventory)
	lastLegInv := legInvs[len(legInvs)-1]
	require.Len(t, lastLegInv.Expected, 1)
	assert.Empty(t, lastLegInv.Expected[0].OperationID, "legacy broker must omit OperationID on ExpectedAllocation")

	// 2. Reconcile selected management broker: OperationID MUST be populated on every ExpectedAllocation.
	repMgmt, err := ie.handler.ReconcileBroker(ctx, mgmtBroker.ID)
	require.NoError(t, err)
	require.Len(t, repMgmt.Outcomes, 1)
	assert.Equal(t, desktop.StateLive, repMgmt.Outcomes[0].State)
	mgmtInvs := adapter.commandsFor(mgmtBroker.ID, desktop.VerbInventory)
	lastMgmtInv := mgmtInvs[len(mgmtInvs)-1]
	require.Len(t, lastMgmtInv.Expected, 1)
	assert.Equal(t, mgmtRow.OperationID, lastMgmtInv.Expected[0].OperationID)

	// 3. Explicit management Inspect & Health commands succeed with OperationID
	// and are denied without OperationID.
	ires, err := adapter.Manage(ctx, mgmtBroker.ID, desktop.ManagementCommand{
		Verb: desktop.VerbInspect, ProjectID: mgmtRow.ProjectID, DesktopID: mgmtRow.ID,
		AllocationID: mgmtRow.AllocationID, Incarnation: mgmtRow.Incarnation,
		Revision: mgmtRow.Revision, OperationID: mgmtRow.OperationID,
	})
	require.NoError(t, err)
	assert.Equal(t, desktop.StateLive, ires.State)
	hres, err := adapter.Manage(ctx, mgmtBroker.ID, desktop.ManagementCommand{
		Verb: desktop.VerbHealth, ProjectID: mgmtRow.ProjectID, DesktopID: mgmtRow.ID,
		AllocationID: mgmtRow.AllocationID, Incarnation: mgmtRow.Incarnation,
		Revision: mgmtRow.Revision, OperationID: mgmtRow.OperationID,
	})
	require.NoError(t, err)
	assert.True(t, hres.Healthy)

	_, err = adapter.Manage(ctx, mgmtBroker.ID, desktop.ManagementCommand{
		Verb: desktop.VerbInspect, ProjectID: mgmtRow.ProjectID, DesktopID: mgmtRow.ID,
		AllocationID: mgmtRow.AllocationID, Incarnation: mgmtRow.Incarnation,
		Revision: mgmtRow.Revision,
	})
	require.ErrorIs(t, err, desktop.ErrOperationMismatch)

	// 4. Unsupported lifecycle verbs (Stop, Restart) on mgmt-broker are
	// refused with zero provider side effects, and legacy Stop/Start still
	// omit top-level OperationID (lifecycle.go:105 and :171 unchanged).
	mgmtProv.mu.Lock()
	destroysBefore := mgmtProv.destroyCalls
	createsBefore := mgmtProv.createCalls
	mgmtProv.mu.Unlock()

	_, err = ie.handler.StopDesktop(ctx, mgmtID)
	require.ErrorIs(t, err, desktop.ErrManagementOnlyUnsupported)
	mgmtProv.mu.Lock()
	assert.Equal(t, destroysBefore, mgmtProv.destroyCalls)
	assert.Equal(t, createsBefore, mgmtProv.createCalls)
	mgmtProv.mu.Unlock()

	// Create a second management-only desktop to verify RestartDesktop refusal
	// from clean Running state (zero provider side effects, workload stays live).
	respMgmt2 := ie.create(t, "owner-1", CreateDesktopRequest{Name: "Mgmt-D2", BrokerID: mgmtBroker.ID, RequestID: "req-mgmt-2"})
	require.Equal(t, http.StatusCreated, respMgmt2.StatusCode)
	mgmtID2 := stringID(t, decodeBody(t, respMgmt2))
	mgmtRow2, err := ie.st.GetDesktop(ctx, mgmtID2)
	require.NoError(t, err)

	_, err = ie.handler.RestartDesktop(ctx, mgmtID2)
	require.ErrorIs(t, err, desktop.ErrManagementOnlyUnsupported)
	mgmtProv.mu.Lock()
	assert.Equal(t, destroysBefore, mgmtProv.destroyCalls)
	assert.Equal(t, createsBefore+1, mgmtProv.createCalls)
	mgmtProv.mu.Unlock()

	// Legacy Stop + Start on legacy-broker succeed and omit OperationID.
	_, err = ie.handler.StopDesktop(ctx, legID)
	require.NoError(t, err)
	legStops := adapter.commandsFor(ie.broker.ID, desktop.VerbStop)
	require.Len(t, legStops, 1)
	assert.Empty(t, legStops[0].OperationID, "legacy Stop must keep OperationID omitted")

	_, err = ie.handler.StartDesktop(ctx, legID)
	require.NoError(t, err)
	legStarts := adapter.commandsFor(ie.broker.ID, desktop.VerbStart)
	require.Len(t, legStarts, 1)
	assert.Empty(t, legStarts[0].OperationID, "legacy Start must keep OperationID omitted")

	// 5. Unselect mgmt-broker: absence of capability keeps legacy bytes
	// unchanged (OperationID omitted), so management-only broker denies
	// adoption/destruction with occupancy retained and NO fallback retry.
	adapter.setSelected(mgmtBroker.ID, false)
	repNoOpt, err := ie.handler.ReconcileBroker(ctx, mgmtBroker.ID)
	require.NoError(t, err)
	require.Len(t, repNoOpt.Outcomes, 2)
	for _, out := range repNoOpt.Outcomes {
		assert.Equal(t, desktop.StateQuarantined, out.State)
	}
	used, _, _ := mgmtMgr.CapacitySnapshot()
	assert.Equal(t, 2, used, "missing identity must retain occupancy")

	// Re-select mgmt-broker for authenticated deletion.
	adapter.setSelected(mgmtBroker.ID, true)

	// 6. Delete on legacy-broker omits OperationID; Delete on mgmt-broker
	// carries OperationID and releases both broker slots and Hub charges.
	require.Equal(t, http.StatusOK, ie.deleteDesktopHTTP(t, legID))
	legDels := adapter.commandsFor(ie.broker.ID, desktop.VerbDelete)
	require.Len(t, legDels, 1)
	assert.Empty(t, legDels[0].OperationID, "legacy Delete must omit OperationID")

	require.Equal(t, http.StatusOK, ie.deleteDesktopHTTP(t, mgmtID))
	require.Equal(t, http.StatusOK, ie.deleteDesktopHTTP(t, mgmtID2))
	mgmtDels := adapter.commandsFor(mgmtBroker.ID, desktop.VerbDelete)
	require.Len(t, mgmtDels, 2)
	assert.Equal(t, mgmtRow.OperationID, mgmtDels[0].OperationID, "selected management Delete must carry OperationID")
	assert.Equal(t, mgmtRow2.OperationID, mgmtDels[1].OperationID, "selected management Delete must carry OperationID")

	used, _, rel := mgmtMgr.CapacitySnapshot()
	assert.Zero(t, used)
	assert.Equal(t, 2, rel)
	_, _, held := ie.ledger.snapshot()
	assert.Zero(t, held, "all desktop Hub charges must be released after confirmed deletion")
}

func TestManagementOnly_ReconcileBroker_DelayedObservationAcrossReplacement(t *testing.T) {
	ctx := context.Background()
	ie := newIntentEnv(t, 2)

	mgmtProv := newHubMgmtProvider()
	mgmtMgr := desktop.NewBrokerDesktopManager(desktop.BrokerDesktopConfig{
		BrokerID: ie.broker.ID, TargetID: "linux:" + ie.broker.ID,
		SupportedWorkloads: []string{"desktops"}, EnabledWorkloads: []string{"desktops"},
		MaxDesktops:        2,
		ManagementProvider: mgmtProv,
	})
	adapter := newControlledDualModeAdapter(ie.adapter)
	adapter.RegisterBroker(ie.broker.ID, mgmtMgr)
	adapter.setSelected(ie.broker.ID, true)
	ie.deps.setAdapter(adapter)

	_, err := ie.handler.ReconcileBroker(ctx, ie.broker.ID)
	require.NoError(t, err)

	// Create desktop 1.
	resp := ie.create(t, "owner-1", CreateDesktopRequest{Name: "D1", RequestID: "req-1"})
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	dID := stringID(t, decodeBody(t, resp))

	// Put desktop 1 into a soft-deleted state (DeletedAt != nil, CapacityReleased=false)
	// and pause ReconcileBroker right after VerbInventory returns StateAbsent,
	// simulating a delayed observation arriving after the row's operation/allocation
	// or revision was replaced/advanced.
	dBefore, err := ie.st.GetDesktop(ctx, dID)
	require.NoError(t, err)

	// Inject a concurrent revision + incarnation advance while ReconcileBroker
	// is between mc.Manage(VerbInventory) and applying the observation.
	invPaused := make(chan struct{})
	invResume := make(chan struct{})
	var once sync.Once
	adapter.mu.Lock()
	adapter.afterManage = func(_ string, cmd desktop.ManagementCommand, _ desktop.ManagementResult) {
		if cmd.Verb == desktop.VerbInventory {
			once.Do(func() {
				close(invPaused)
				<-invResume
			})
		}
	}
	adapter.mu.Unlock()

	// Remove workload from provider so Inventory observes StateAbsent for dBefore.
	mgmtProv.mu.Lock()
	clear(mgmtProv.instances)
	mgmtProv.mu.Unlock()

	repCh := make(chan *ReconcileReport, 1)
	errCh := make(chan error, 1)
	go func() {
		rep, rerr := ie.handler.ReconcileBroker(ctx, ie.broker.ID)
		repCh <- rep
		errCh <- rerr
	}()

	<-invPaused
	// While the observation is delayed, advance the durable row (simulating replacement/rotation).
	yes := true
	_, err = ie.st.TransitionDesktop(ctx, dID, writeAheadGuard(dBefore, dBefore.Status), store.DesktopTransition{
		NewIncarnation:   dBefore.Incarnation + 1,
		Quarantine:       &yes,
		QuarantineReason: quarantineStartPending,
	})
	require.NoError(t, err)
	close(invResume)

	require.NoError(t, <-errCh)
	rep := <-repCh
	require.Len(t, rep.Outcomes, 1)
	assert.ErrorIs(t, rep.Outcomes[0].Err, ErrReportStale, "delayed observation across replacement must be rejected as stale")

	// Replacement row must remain untouched and its Hub charge must NOT be released.
	dAfter, err := ie.st.GetDesktop(ctx, dID)
	require.NoError(t, err)
	assert.Equal(t, dBefore.Incarnation+1, dAfter.Incarnation)
	assert.True(t, dAfter.Quarantined, "stale observation must not make replacement live or clear quarantine")
	assert.False(t, dAfter.CapacityReleased)
	_, _, held := ie.ledger.snapshot()
	assert.Equal(t, 1, held, "stale observation must never release replacement charge")
}

func TestManagementOnly_ConcurrentHubCancellationWhileCreateBlocked(t *testing.T) {
	ctx := context.Background()
	ie := newIntentEnv(t, 1)

	createEntered := make(chan struct{})
	releaseCreate := make(chan struct{})
	var enterOnce, releaseOnce sync.Once
	unblockCreate := func() { releaseOnce.Do(func() { close(releaseCreate) }) }
	defer unblockCreate()

	mgmtProv := newHubMgmtProvider()
	mgmtProv.onCreate = func(desktop.ManagementCreateRequest) {
		enterOnce.Do(func() {
			close(createEntered)
			<-releaseCreate
		})
	}
	mgmtMgr := desktop.NewBrokerDesktopManager(desktop.BrokerDesktopConfig{
		BrokerID: ie.broker.ID, TargetID: "linux:" + ie.broker.ID,
		SupportedWorkloads: []string{"desktops"}, EnabledWorkloads: []string{"desktops"},
		MaxDesktops:        1,
		ManagementProvider: mgmtProv,
	})
	adapter := newControlledDualModeAdapter(ie.adapter)
	adapter.RegisterBroker(ie.broker.ID, mgmtMgr)
	adapter.setSelected(ie.broker.ID, true)
	ie.deps.setAdapter(adapter)

	_, err := ie.handler.ReconcileBroker(ctx, ie.broker.ID)
	require.NoError(t, err)

	// Start HTTP Create; it blocks inside ManagementProvider.Create.
	createRespCh := make(chan *http.Response, 1)
	go func() {
		createRespCh <- ie.create(t, "owner-1", CreateDesktopRequest{Name: "Blocked-Create", RequestID: "req-cancel-1"})
	}()

	<-createEntered

	// Locate the durable provisioning row and issue concurrent Hub DELETE
	// while Create is still blocked at the provider.
	rows, err := ie.st.ListDesktopsByBroker(ctx, ie.broker.ID)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	dID := rows[0].ID

	// Delete will commit durable cancellation, then its VerbDelete will wait
	// behind Create on the broker's allocLock until Create unblocks.
	delStatusCh := make(chan int, 1)
	go func() {
		delStatusCh <- ie.deleteDesktopHTTP(t, dID)
	}()

	// Wait briefly until DeletedAt is durably committed on the Hub row.
	require.Eventually(t, func() bool {
		cur, gerr := ie.st.GetDesktop(ctx, dID)
		return gerr == nil && cur.DeletedAt != nil
	}, 2*time.Second, 5*time.Millisecond, "Hub DELETE must commit cancellation while Create is blocked")

	// Unblock Create: broker finishes Create, then serialized Delete cleans it up.
	unblockCreate()

	createResp := <-createRespCh
	defer func() { _ = createResp.Body.Close() }()
	delStatus := <-delStatusCh

	// Hub must reject the late Create success (409/410, never 201).
	assert.NotEqual(t, http.StatusCreated, createResp.StatusCode, "Hub must reject late Create success after cancellation")
	assert.Equal(t, http.StatusOK, delStatus)

	// Confirm cleanup and capacity release happened strictly once.
	cur, err := ie.st.GetDesktop(ctx, dID)
	require.NoError(t, err)
	assert.NotNil(t, cur.DeletedAt)
	assert.True(t, cur.CapacityReleased)

	used, _, rel := mgmtMgr.CapacitySnapshot()
	assert.Zero(t, used)
	assert.Equal(t, 1, rel)
	charges, releases, held := ie.ledger.snapshot()
	assert.Equal(t, 1, charges)
	assert.Equal(t, 1, releases)
	assert.Zero(t, held)
}
