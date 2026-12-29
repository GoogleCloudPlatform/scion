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
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeManagementProvider is a deterministic test-only ManagementProvider.
type fakeManagementProvider struct {
	mu               sync.Mutex
	instances        map[string]ManagementInstanceStatus // keyed by InstanceID
	nextID           int
	createCalls      int
	inspectCalls     int
	inventoryCalls   int
	destroyCalls     int
	destroyedIDs     []string
	destroyedIdents  []ManagementInstanceIdentity
	createErr        error
	createAfterStore bool // if true, store the instance before returning createErr (lost reply)
	inspectErr       error
	inventoryErr     error
	destroyErr       error
	emptyInventory   bool
	appReady         bool
	displayReady     bool
	nonRootApp       bool
	// Optional deterministic hooks run outside p.mu.
	onCreate  func(ManagementCreateRequest)
	onInspect func(instanceID string)
	onDestroy func(instanceID string, expected ManagementInstanceIdentity)
}

func newFakeManagementProvider() *fakeManagementProvider {
	return &fakeManagementProvider{
		instances:    make(map[string]ManagementInstanceStatus),
		appReady:     true,
		displayReady: true,
		nonRootApp:   true,
	}
}

func (p *fakeManagementProvider) Inventory(ctx context.Context) ([]ManagementInventoryEntry, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.inventoryCalls++
	if p.inventoryErr != nil {
		return nil, p.inventoryErr
	}
	if p.emptyInventory {
		return nil, nil
	}
	out := make([]ManagementInventoryEntry, 0, len(p.instances))
	for _, st := range p.instances {
		out = append(out, ManagementInventoryEntry{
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

func (p *fakeManagementProvider) Inspect(ctx context.Context, instanceID string) (ManagementInstanceStatus, error) {
	p.mu.Lock()
	hook := p.onInspect
	p.inspectCalls++
	p.mu.Unlock()
	if hook != nil {
		hook(instanceID)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.inspectErr != nil {
		return ManagementInstanceStatus{}, p.inspectErr
	}
	st, ok := p.instances[instanceID]
	if !ok {
		return ManagementInstanceStatus{InstanceID: instanceID, Present: false}, nil
	}
	st.Present = true
	st.InteractiveAppRunning = p.appReady
	st.ProtectedDisplayReady = p.displayReady
	st.NonRootApp = p.nonRootApp
	return st, nil
}

func (p *fakeManagementProvider) Create(ctx context.Context, req ManagementCreateRequest) (ManagementInstanceStatus, error) {
	p.mu.Lock()
	hook := p.onCreate
	p.createCalls++
	p.mu.Unlock()
	if hook != nil {
		hook(req)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.createErr != nil && !p.createAfterStore {
		return ManagementInstanceStatus{}, p.createErr
	}
	// Idempotent across restart for identical (AllocationID, OperationID, Incarnation).
	for _, existing := range p.instances {
		if existing.AllocationID == req.AllocationID && existing.OperationID == req.OperationID && existing.Incarnation == req.Incarnation {
			if p.createErr != nil {
				return existing, p.createErr
			}
			return existing, nil
		}
	}
	p.nextID++
	instID := fmt.Sprintf("inst-%d", p.nextID)
	st := ManagementInstanceStatus{
		InstanceID:            instID,
		AllocationID:          req.AllocationID,
		DesktopID:             req.DesktopID,
		ProjectID:             req.ProjectID,
		Incarnation:           req.Incarnation,
		OperationID:           req.OperationID,
		Name:                  req.Name,
		Present:               true,
		Running:               true,
		InteractiveAppRunning: p.appReady,
		ProtectedDisplayReady: p.displayReady,
		NonRootApp:            p.nonRootApp,
	}
	p.instances[instID] = st
	if p.createErr != nil {
		return ManagementInstanceStatus{}, p.createErr
	}
	return st, nil
}

func (p *fakeManagementProvider) DestroyInstance(ctx context.Context, instanceID string, expected ManagementInstanceIdentity) error {
	p.mu.Lock()
	hook := p.onDestroy
	p.destroyCalls++
	p.mu.Unlock()
	if hook != nil {
		hook(instanceID, expected)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.destroyErr != nil {
		return p.destroyErr
	}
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
	p.destroyedIdents = append(p.destroyedIdents, expected)
	delete(p.instances, instanceID)
	return nil
}

func (p *fakeManagementProvider) totalCalls() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.createCalls + p.inspectCalls + p.inventoryCalls + p.destroyCalls
}

func newTestMgmtManager(mp *fakeManagementProvider, maxDesktops int) (*BrokerDesktopManager, *ManagementEndpoint, []byte) {
	key := []byte("0123456789abcdef0123456789abcdef")
	mgr := NewBrokerDesktopManager(BrokerDesktopConfig{
		BrokerID:           "broker-mgmt",
		TargetID:           "target-mgmt",
		SupportedWorkloads: []string{"desktops"},
		EnabledWorkloads:   []string{"desktops"},
		MaxDesktops:        maxDesktops,
		ManagementProvider: mp,
	})
	ep := NewManagementEndpoint(mgr, "broker-mgmt", key)
	return mgr, ep, key
}

func signCmd(key []byte, cmd ManagementCommand) ManagementCommand {
	if cmd.BrokerID == "" {
		cmd.BrokerID = "broker-mgmt"
	}
	if cmd.IssuedAt.IsZero() {
		cmd.IssuedAt = time.Now()
	}
	return SignManagementCommand(key, cmd)
}

type stubProjectBinding struct{}

func (stubProjectBinding) Admit(string) error   { return nil }
func (stubProjectBinding) Retire() error        { return nil }
func (stubProjectBinding) SourceVerified() bool { return false }

func stubSourceFactory(context.Context, string, string) (CaptureSource, error) {
	return NewSyntheticCaptureSource(MakeLiveTestFrame(32, 24, 1, 0x42)), nil
}

func TestManagementOnly_MixedConfigRefusedBeforeIO(t *testing.T) {
	ctx := context.Background()
	dummyFactory := func(context.Context, string, string) (CaptureSource, error) {
		t.Fatal("legacy SourceFactory must never be called on mixed config")
		return nil, nil
	}
	dummyBinding := stubProjectBinding{}
	dummyLegacyProv := newFakeProvider()

	cases := []struct {
		name string
		cfg  func(mp *fakeManagementProvider) BrokerDesktopConfig
	}{
		{
			name: "SourceFactory plus ManagementProvider",
			cfg: func(mp *fakeManagementProvider) BrokerDesktopConfig {
				return BrokerDesktopConfig{
					BrokerID: "b1", SupportedWorkloads: []string{"desktops"}, EnabledWorkloads: []string{"desktops"},
					SourceFactory: dummyFactory, ManagementProvider: mp,
				}
			},
		},
		{
			name: "Binding plus ManagementProvider",
			cfg: func(mp *fakeManagementProvider) BrokerDesktopConfig {
				return BrokerDesktopConfig{
					BrokerID: "b1", SupportedWorkloads: []string{"desktops"}, EnabledWorkloads: []string{"desktops"},
					Binding: dummyBinding, ManagementProvider: mp,
				}
			},
		},
		{
			name: "Legacy Provider plus ManagementProvider",
			cfg: func(mp *fakeManagementProvider) BrokerDesktopConfig {
				return BrokerDesktopConfig{
					BrokerID: "b1", SupportedWorkloads: []string{"desktops"}, EnabledWorkloads: []string{"desktops"},
					Provider: dummyLegacyProv, ManagementProvider: mp,
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mp := newFakeManagementProvider()
			mgr := NewBrokerDesktopManager(tc.cfg(mp))
			assert.False(t, mgr.HasIsolatedProvider())
			assert.False(t, mgr.SourceVerified())
			assert.False(t, mgr.Reconciled())

			_, err := mgr.Create(ctx, CreateSpec{
				OperationID: "op-1", AllocationID: "alloc-1", Incarnation: 1,
				ProjectID: "proj-1", DesktopID: "desk-1", Name: "d1",
			})
			require.ErrorIs(t, err, ErrMixedProviderConfig)

			_, err = mgr.ReserveAndCreate(ctx, "proj-1", "desk-1", "d1", 1, 1)
			require.ErrorIs(t, err, ErrMixedProviderConfig)

			_, err = mgr.Execute(ctx, ManagementCommand{Verb: VerbInventory})
			require.ErrorIs(t, err, ErrMixedProviderConfig)

			released, err := mgr.DeleteAllocation("alloc-1")
			assert.False(t, released)
			require.ErrorIs(t, err, ErrMixedProviderConfig)

			assert.Zero(t, mp.totalCalls(), "mixed configuration must fail closed before any provider I/O")
		})
	}
}

func TestManagementOnly_ConstructorStateAndLegacyDenial(t *testing.T) {
	ctx := context.Background()
	mp := newFakeManagementProvider()
	mgr, ep, key := newTestMgmtManager(mp, 2)

	// Starts unreconciled even though legacy cfg.Provider == nil.
	assert.False(t, mgr.Reconciled())
	assert.True(t, mgr.HasIsolatedProvider())
	assert.False(t, mgr.SourceVerified())
	assert.False(t, mgr.SourceUnverified())
	assert.False(t, mgr.ExcludedFromAutoPlacement())

	// Create before reconcile is refused.
	spec := CreateSpec{
		OperationID: "op-1", AllocationID: "alloc-1", Incarnation: 1,
		ProjectID: "proj-1", DesktopID: "desk-1", Name: "d1", Revision: 1,
	}
	_, err := ep.Execute(ctx, signCmd(key, ManagementCommand{
		Verb: VerbCreate, ProjectID: "proj-1", DesktopID: "desk-1",
		AllocationID: "alloc-1", Incarnation: 1, Revision: 1, Launch: &spec,
	}))
	require.ErrorIs(t, err, ErrReconciliationRequired)

	// Reconcile opens admission.
	_, err = ep.Execute(ctx, signCmd(key, ManagementCommand{Verb: VerbInventory}))
	require.NoError(t, err)
	assert.True(t, mgr.Reconciled())

	// Legacy shortcuts are denied.
	_, err = mgr.ReserveAndCreate(ctx, "proj-1", "desk-1", "d1", 1, 1)
	require.ErrorIs(t, err, ErrManagementOnlyUnsupported)

	released, err := mgr.DeleteAllocation("alloc-1")
	assert.False(t, released)
	require.ErrorIs(t, err, ErrManagementOnlyUnsupported)

	// Authenticated Create produces alloc with Mux == nil.
	res, err := ep.Execute(ctx, signCmd(key, ManagementCommand{
		Verb: VerbCreate, ProjectID: "proj-1", DesktopID: "desk-1",
		AllocationID: "alloc-1", Incarnation: 1, Revision: 1, Launch: &spec,
	}))
	require.NoError(t, err)
	assert.Equal(t, StateLive, res.State)
	assert.True(t, res.ProviderConfirmed)

	alloc, ok := mgr.GetByDesktopID("desk-1")
	require.True(t, ok)
	assert.Nil(t, alloc.Mux, "management-only allocation must have zero SessionMultiplexer")
	assert.Equal(t, "op-1", alloc.OperationID)
	assert.NotEmpty(t, alloc.InstanceID)

	// Close does not communicate provider absence or release capacity.
	require.NoError(t, mgr.Close())
	used, _, releases := mgr.CapacitySnapshot()
	assert.Equal(t, 1, used)
	assert.Zero(t, releases)
	assert.Equal(t, AllocationUnknown, mgr.Presence("alloc-1"))
}

func TestManagementOnly_UnsupportedVerbsRefusedWithZeroSideEffects(t *testing.T) {
	ctx := context.Background()
	mp := newFakeManagementProvider()
	mgr, ep, key := newTestMgmtManager(mp, 2)

	_, err := ep.Execute(ctx, signCmd(key, ManagementCommand{Verb: VerbInventory}))
	require.NoError(t, err)

	spec := CreateSpec{
		OperationID: "op-1", AllocationID: "alloc-1", Incarnation: 1,
		ProjectID: "proj-1", DesktopID: "desk-1", Name: "d1", Revision: 1,
	}
	_, err = ep.Execute(ctx, signCmd(key, ManagementCommand{
		Verb: VerbCreate, ProjectID: "proj-1", DesktopID: "desk-1",
		AllocationID: "alloc-1", Incarnation: 1, Revision: 1, Launch: &spec,
	}))
	require.NoError(t, err)

	beforeCalls := mp.totalCalls()

	// Stop, Start and Restart must all be refused BEFORE any side effects
	// (specifically Restart must NOT stop the active workload).
	for _, verb := range []ManagementVerb{VerbStop, VerbStart, VerbRestart} {
		cmd := ManagementCommand{
			Verb: verb, ProjectID: "proj-1", DesktopID: "desk-1",
			AllocationID: "alloc-1", Incarnation: 2, Revision: 2,
		}
		if verb != VerbStop {
			s := spec
			s.Incarnation = 2
			s.Revision = 2
			cmd.Launch = &s
		}
		_, err = ep.Execute(ctx, signCmd(key, cmd))
		require.ErrorIs(t, err, ErrManagementOnlyUnsupported, "verb=%s", verb)
	}

	assert.Equal(t, beforeCalls, mp.totalCalls(), "unsupported verbs must perform zero provider I/O")

	// Workload is still live, not stopped, and holds its slot.
	alloc, ok := mgr.GetByDesktopID("desk-1")
	require.True(t, ok)
	assert.False(t, alloc.stopped)
	used, _, releases := mgr.CapacitySnapshot()
	assert.Equal(t, 1, used)
	assert.Zero(t, releases)

	// Health check confirms workload is still live and healthy.
	hres, err := ep.Execute(ctx, signCmd(key, ManagementCommand{
		Verb: VerbHealth, ProjectID: "proj-1", DesktopID: "desk-1",
		AllocationID: "alloc-1", Incarnation: 1, Revision: 1, OperationID: "op-1",
	}))
	require.NoError(t, err)
	assert.Equal(t, StateLive, hres.State)
	assert.True(t, hres.Healthy)
}

func TestManagementOnly_SignedOperationID_CompatAndValidation(t *testing.T) {
	ctx := context.Background()

	// 1. Byte-identical legacy JSON/MAC input when OperationID is omitted.
	issued := time.Date(2026, 12, 29, 21, 0, 0, 0, time.UTC)
	legacyCmd := ManagementCommand{
		Verb:         VerbDelete,
		BrokerID:     "broker-legacy",
		ProjectID:    "proj-1",
		DesktopID:    "desk-1",
		AllocationID: "alloc-1",
		Incarnation:  1,
		Revision:     2,
		IssuedAt:     issued,
	}
	raw := legacyCmd.macInput()
	assert.NotContains(t, string(raw), `"operation_id"`, "omitted OperationID must not appear in legacy MAC input")

	var decoded map[string]any
	require.NoError(t, json.Unmarshal(raw, &decoded))
	_, hasOp := decoded["operation_id"]
	assert.False(t, hasOp)

	legacyInv := ManagementCommand{
		Verb:     VerbInventory,
		BrokerID: "broker-legacy",
		Expected: []ExpectedAllocation{{
			AllocationID: "alloc-1", DesktopID: "desk-1", ProjectID: "proj-1",
			Incarnation: 1, Revision: 1,
		}},
		IssuedAt: issued,
	}
	assert.NotContains(t, string(legacyInv.macInput()), `"operation_id"`)

	// 2. Signed round-trip on management-only endpoint.
	mp := newFakeManagementProvider()
	mgr, ep, key := newTestMgmtManager(mp, 2)
	_, err := ep.Execute(ctx, signCmd(key, ManagementCommand{Verb: VerbInventory}))
	require.NoError(t, err)

	spec := CreateSpec{
		OperationID: "op-1", AllocationID: "alloc-1", Incarnation: 1,
		ProjectID: "proj-1", DesktopID: "desk-1", Name: "d1", Revision: 1,
	}

	// Reject top-level OperationID on VerbCreate even if identical to Launch.OperationID.
	_, err = ep.Execute(ctx, signCmd(key, ManagementCommand{
		Verb: VerbCreate, ProjectID: "proj-1", DesktopID: "desk-1",
		AllocationID: "alloc-1", Incarnation: 1, Revision: 1, OperationID: "op-1", Launch: &spec,
	}))
	require.ErrorIs(t, err, ErrOperationMismatch)

	// Reject top-level OperationID on VerbInventory.
	_, err = ep.Execute(ctx, signCmd(key, ManagementCommand{
		Verb: VerbInventory, OperationID: "op-1",
	}))
	require.ErrorIs(t, err, ErrOperationMismatch)

	// Reject duplicate ExpectedAllocation entries for the same AllocationID.
	_, err = ep.Execute(ctx, signCmd(key, ManagementCommand{
		Verb: VerbInventory,
		Expected: []ExpectedAllocation{
			{AllocationID: "alloc-1", DesktopID: "desk-1", ProjectID: "proj-1", Incarnation: 1, Revision: 1, OperationID: "op-1"},
			{AllocationID: "alloc-1", DesktopID: "desk-1", ProjectID: "proj-1", Incarnation: 1, Revision: 1, OperationID: "op-1"},
		},
	}))
	require.ErrorIs(t, err, ErrOperationMismatch)

	// Valid Create succeeds.
	_, err = ep.Execute(ctx, signCmd(key, ManagementCommand{
		Verb: VerbCreate, ProjectID: "proj-1", DesktopID: "desk-1",
		AllocationID: "alloc-1", Incarnation: 1, Revision: 1, Launch: &spec,
	}))
	require.NoError(t, err)

	// Tampered OperationID fails HMAC verification.
	tampered := signCmd(key, ManagementCommand{
		Verb: VerbInspect, ProjectID: "proj-1", DesktopID: "desk-1",
		AllocationID: "alloc-1", Incarnation: 1, Revision: 1, OperationID: "op-1",
	})
	tampered.OperationID = "op-tampered"
	_, err = ep.Execute(ctx, tampered)
	require.ErrorIs(t, err, ErrCommandUnauthenticated)

	// Tampered ExpectedAllocation.OperationID fails HMAC verification.
	tamperedInv := signCmd(key, ManagementCommand{
		Verb: VerbInventory,
		Expected: []ExpectedAllocation{{
			AllocationID: "alloc-1", DesktopID: "desk-1", ProjectID: "proj-1",
			Incarnation: 1, Revision: 1, OperationID: "op-1",
		}},
	})
	tamperedInv.Expected[0].OperationID = "op-other"
	_, err = ep.Execute(ctx, tamperedInv)
	require.ErrorIs(t, err, ErrCommandUnauthenticated)

	// Missing OperationID on Inspect, Health, Delete is refused before provider I/O.
	beforeCalls := mp.totalCalls()
	for _, verb := range []ManagementVerb{VerbInspect, VerbHealth, VerbDelete} {
		_, err = ep.Execute(ctx, signCmd(key, ManagementCommand{
			Verb: verb, ProjectID: "proj-1", DesktopID: "desk-1",
			AllocationID: "alloc-1", Incarnation: 1, Revision: 1,
		}))
		require.ErrorIs(t, err, ErrOperationMismatch, "missing opID on %s", verb)
	}
	assert.Equal(t, beforeCalls, mp.totalCalls())

	// Wrong OperationID on same revision (replay cache conflict) is refused.
	wrongSpec := spec
	wrongSpec.OperationID = "op-different"
	_, err = ep.Execute(ctx, signCmd(key, ManagementCommand{
		Verb: VerbCreate, ProjectID: "proj-1", DesktopID: "desk-1",
		AllocationID: "alloc-1", Incarnation: 1, Revision: 1, Launch: &wrongSpec,
	}))
	require.ErrorIs(t, err, ErrOperationMismatch)

	// Stale revision is refused.
	_, err = ep.Execute(ctx, signCmd(key, ManagementCommand{
		Verb: VerbCreate, ProjectID: "proj-1", DesktopID: "desk-1",
		AllocationID: "alloc-1", Incarnation: 1, Revision: 0, Launch: &spec,
	}))
	require.ErrorIs(t, err, ErrStaleCommand)

	// Confirm slot is still intact.
	used, _, _ := mgr.CapacitySnapshot()
	assert.Equal(t, 1, used)

	// 3. Unrelated legacy manager continues working with OperationID omitted.
	legacyProv := newFakeProvider()
	legacyMgr := NewBrokerDesktopManager(BrokerDesktopConfig{
		BrokerID:           "broker-legacy",
		SupportedWorkloads: []string{"desktops"},
		EnabledWorkloads:   []string{"desktops"},
		MaxDesktops:        2,
		SourceFactory:      stubSourceFactory,
		Provider:           legacyProv,
	})
	legacyEP := NewManagementEndpoint(legacyMgr, "broker-legacy", key)
	_, err = legacyEP.Execute(ctx, signCmd(key, ManagementCommand{Verb: VerbInventory, BrokerID: "broker-legacy"}))
	require.NoError(t, err)
	legacySpec := CreateSpec{
		OperationID: "leg-op-1", AllocationID: "leg-alloc-1", Incarnation: 1,
		ProjectID: "proj-1", DesktopID: "desk-leg", Name: "leg", Revision: 1,
	}
	_, err = legacyEP.Execute(ctx, signCmd(key, ManagementCommand{
		Verb: VerbCreate, BrokerID: "broker-legacy", ProjectID: "proj-1", DesktopID: "desk-leg",
		AllocationID: "leg-alloc-1", Incarnation: 1, Revision: 1, Launch: &legacySpec,
	}))
	require.NoError(t, err)
	legacyProv.put(ProviderEntry{AllocationID: "leg-alloc-1", DesktopID: "desk-leg", ProjectID: "proj-1", Incarnation: 1, Running: true})
	dres, err := legacyEP.Execute(ctx, signCmd(key, ManagementCommand{
		Verb: VerbDelete, BrokerID: "broker-legacy", ProjectID: "proj-1", DesktopID: "desk-leg",
		AllocationID: "leg-alloc-1", Incarnation: 1, Revision: 2,
	}))
	require.NoError(t, err)
	assert.Equal(t, StateAbsent, dres.State)
	assert.True(t, dres.Released)
}

func TestManagementOnly_DeleteSerializedBehindCreateViaAllocLock(t *testing.T) {
	ctx := context.Background()
	mp := newFakeManagementProvider()
	createEntered := make(chan struct{})
	releaseCreate := make(chan struct{})
	mp.onCreate = func(ManagementCreateRequest) {
		close(createEntered)
		<-releaseCreate
	}

	mgr, ep, key := newTestMgmtManager(mp, 1)
	_, err := ep.Execute(ctx, signCmd(key, ManagementCommand{Verb: VerbInventory}))
	require.NoError(t, err)

	spec := CreateSpec{
		OperationID: "op-1", AllocationID: "alloc-1", Incarnation: 1,
		ProjectID: "proj-1", DesktopID: "desk-1", Name: "d1", Revision: 1,
	}

	createDone := make(chan error, 1)
	go func() {
		_, err := ep.Execute(ctx, signCmd(key, ManagementCommand{
			Verb: VerbCreate, ProjectID: "proj-1", DesktopID: "desk-1",
			AllocationID: "alloc-1", Incarnation: 1, Revision: 1, Launch: &spec,
		}))
		createDone <- err
	}()

	<-createEntered

	deleteDone := make(chan ManagementResult, 1)
	deleteErr := make(chan error, 1)
	go func() {
		res, err := ep.Execute(ctx, signCmd(key, ManagementCommand{
			Verb: VerbDelete, ProjectID: "proj-1", DesktopID: "desk-1",
			AllocationID: "alloc-1", Incarnation: 1, Revision: 2, OperationID: "op-1",
		}))
		deleteDone <- res
		deleteErr <- err
	}()

	// Give Delete goroutine time to block on allocLock; it must NOT touch DestroyInstance yet.
	time.Sleep(25 * time.Millisecond)
	mp.mu.Lock()
	assert.Zero(t, mp.destroyCalls, "Delete must queue behind Create on allocLock")
	mp.mu.Unlock()

	close(releaseCreate)
	require.NoError(t, <-createDone)
	require.NoError(t, <-deleteErr)
	dres := <-deleteDone
	assert.Equal(t, StateAbsent, dres.State)
	assert.True(t, dres.Released)
	assert.True(t, dres.ProviderConfirmed)

	used, _, releases := mgr.CapacitySnapshot()
	assert.Zero(t, used)
	assert.Equal(t, 1, releases)
	mp.mu.Lock()
	assert.Equal(t, []string{"inst-1"}, mp.destroyedIDs)
	mp.mu.Unlock()
}

func TestManagementOnly_LostCreateReply_ColdRestart_ReconcileAndRetry(t *testing.T) {
	ctx := context.Background()
	mp := newFakeManagementProvider()
	mp.createAfterStore = true
	mp.createErr = errors.New("network reply lost after start")

	// Manager 1: Create starts the workload, then loses the reply.
	mgr1, ep1, key := newTestMgmtManager(mp, 1)
	_, err := ep1.Execute(ctx, signCmd(key, ManagementCommand{Verb: VerbInventory}))
	require.NoError(t, err)

	spec := CreateSpec{
		OperationID: "op-1", AllocationID: "alloc-1", Incarnation: 1,
		ProjectID: "proj-1", DesktopID: "desk-1", Name: "d1", Revision: 1,
	}
	_, err = ep1.Execute(ctx, signCmd(key, ManagementCommand{
		Verb: VerbCreate, ProjectID: "proj-1", DesktopID: "desk-1",
		AllocationID: "alloc-1", Incarnation: 1, Revision: 1, Launch: &spec,
	}))
	require.ErrorIs(t, err, ErrProviderUnconfirmed)

	// Uncertain Create must NOT abortClaim; slot stays held.
	used, _, releases := mgr1.CapacitySnapshot()
	assert.Equal(t, 1, used)
	assert.Zero(t, releases)
	assert.False(t, mgr1.DesktopSettledAbsent("desk-1"))

	// Broker restarts (fresh manager on same provider).
	mp.mu.Lock()
	mp.createErr = nil
	mp.createAfterStore = false
	createsAfterLoss := mp.createCalls
	mp.mu.Unlock()
	require.Equal(t, 1, createsAfterLoss)

	mgr2, ep2, key2 := newTestMgmtManager(mp, 1)
	assert.False(t, mgr2.Reconciled())

	// Cold Reconcile with signed ExpectedAllocation carrying OperationID.
	invRes, err := ep2.Execute(ctx, signCmd(key2, ManagementCommand{
		Verb: VerbInventory,
		Expected: []ExpectedAllocation{{
			AllocationID: "alloc-1", DesktopID: "desk-1", ProjectID: "proj-1",
			Incarnation: 1, Revision: 1, OperationID: "op-1", Name: "d1",
		}},
	}))
	require.NoError(t, err)
	assert.True(t, invRes.ProviderConfirmed)
	require.Len(t, invRes.Inventory, 1)
	assert.Equal(t, StateLive, invRes.Inventory[0].State)

	mp.mu.Lock()
	assert.Equal(t, 1, mp.createCalls, "reconcile must start zero extra terminals")
	assert.GreaterOrEqual(t, mp.inspectCalls, 1, "cold adoption must run exact-instance Inspect")
	mp.mu.Unlock()

	used, _, _ = mgr2.CapacitySnapshot()
	assert.Equal(t, 1, used)

	// Retry the exact same Create after restart: 0 extra terminals, 1 slot, exact-instance Inspect runs.
	inspectBeforeRetry := func() int {
		mp.mu.Lock()
		defer mp.mu.Unlock()
		return mp.inspectCalls
	}()
	cRes, err := ep2.Execute(ctx, signCmd(key2, ManagementCommand{
		Verb: VerbCreate, ProjectID: "proj-1", DesktopID: "desk-1",
		AllocationID: "alloc-1", Incarnation: 1, Revision: 1, Launch: &spec,
	}))
	require.NoError(t, err)
	assert.Equal(t, StateLive, cRes.State)
	assert.True(t, cRes.ProviderConfirmed)

	mp.mu.Lock()
	assert.Equal(t, 1, mp.createCalls, "retried Create must not start a second terminal")
	assert.Greater(t, mp.inspectCalls, inspectBeforeRetry, "retried Create must re-run exact-instance Inspect")
	mp.mu.Unlock()

	used, _, _ = mgr2.CapacitySnapshot()
	assert.Equal(t, 1, used)
}

func TestManagementOnly_PreStartRefusalFreesSlot(t *testing.T) {
	ctx := context.Background()
	mp := newFakeManagementProvider()
	mp.createErr = fmt.Errorf("%w: image digest unavailable", ErrCreateRefusedBeforeStart)

	mgr, ep, key := newTestMgmtManager(mp, 1)
	_, err := ep.Execute(ctx, signCmd(key, ManagementCommand{Verb: VerbInventory}))
	require.NoError(t, err)

	spec := CreateSpec{
		OperationID: "op-1", AllocationID: "alloc-1", Incarnation: 1,
		ProjectID: "proj-1", DesktopID: "desk-1", Name: "d1", Revision: 1,
	}
	_, err = ep.Execute(ctx, signCmd(key, ManagementCommand{
		Verb: VerbCreate, ProjectID: "proj-1", DesktopID: "desk-1",
		AllocationID: "alloc-1", Incarnation: 1, Revision: 1, Launch: &spec,
	}))
	require.ErrorIs(t, err, ErrCreateRefusedBeforeStart)

	used, _, _ := mgr.CapacitySnapshot()
	assert.Zero(t, used, "definite pre-start refusal must free the slot")
	assert.True(t, mgr.DesktopSettledAbsent("desk-1"))
}

func TestManagementOnly_UncertainReadinessAndEmptySnapshotRetainOccupancy(t *testing.T) {
	ctx := context.Background()
	mp := newFakeManagementProvider()
	mp.appReady = false // Container runs, fixed interactive app is NOT ready.

	mgr, ep, key := newTestMgmtManager(mp, 1)
	_, err := ep.Execute(ctx, signCmd(key, ManagementCommand{Verb: VerbInventory}))
	require.NoError(t, err)

	spec := CreateSpec{
		OperationID: "op-1", AllocationID: "alloc-1", Incarnation: 1,
		ProjectID: "proj-1", DesktopID: "desk-1", Name: "d1", Revision: 1,
	}
	_, err = ep.Execute(ctx, signCmd(key, ManagementCommand{
		Verb: VerbCreate, ProjectID: "proj-1", DesktopID: "desk-1",
		AllocationID: "alloc-1", Incarnation: 1, Revision: 1, Launch: &spec,
	}))
	require.ErrorIs(t, err, ErrProviderUnconfirmed)
	assert.Contains(t, err.Error(), ReasonAppNotReady)

	// Single slot is retained; a second desktop is refused.
	used, _, _ := mgr.CapacitySnapshot()
	assert.Equal(t, 1, used)

	spec2 := CreateSpec{
		OperationID: "op-2", AllocationID: "alloc-2", Incarnation: 1,
		ProjectID: "proj-1", DesktopID: "desk-2", Name: "d2", Revision: 1,
	}
	_, err = ep.Execute(ctx, signCmd(key, ManagementCommand{
		Verb: VerbCreate, ProjectID: "proj-1", DesktopID: "desk-2",
		AllocationID: "alloc-2", Incarnation: 1, Revision: 1, Launch: &spec2,
	}))
	require.ErrorIs(t, err, ErrDesktopCapacityExhausted)

	// Reconcile while app is still not ready withholds StateLive and keeps slot.
	invRes, err := ep.Execute(ctx, signCmd(key, ManagementCommand{
		Verb: VerbInventory,
		Expected: []ExpectedAllocation{{
			AllocationID: "alloc-1", DesktopID: "desk-1", ProjectID: "proj-1",
			Incarnation: 1, Revision: 1, OperationID: "op-1",
		}},
	}))
	require.NoError(t, err)
	require.Len(t, invRes.Inventory, 1)
	assert.Equal(t, StateQuarantined, invRes.Inventory[0].State)
	assert.Equal(t, ReasonAppNotReady, invRes.Inventory[0].Reason)

	// Health withholds Healthy: true while app is not ready.
	hres, err := ep.Execute(ctx, signCmd(key, ManagementCommand{
		Verb: VerbHealth, ProjectID: "proj-1", DesktopID: "desk-1",
		AllocationID: "alloc-1", Incarnation: 1, Revision: 1, OperationID: "op-1",
	}))
	require.NoError(t, err)
	assert.False(t, hres.Healthy)
	assert.NotEqual(t, StateLive, hres.State)

	// Empty snapshot during unresolved startup does NOT release capacity or report absent.
	mp.mu.Lock()
	mp.emptyInventory = true
	mp.mu.Unlock()
	emptyRes, err := ep.Execute(ctx, signCmd(key, ManagementCommand{
		Verb: VerbInventory,
		Expected: []ExpectedAllocation{{
			AllocationID: "alloc-1", DesktopID: "desk-1", ProjectID: "proj-1",
			Incarnation: 1, Revision: 1, OperationID: "op-1",
		}},
	}))
	require.NoError(t, err)
	require.Len(t, emptyRes.Inventory, 1)
	assert.Equal(t, StateUnknown, emptyRes.Inventory[0].State)
	used, _, releases := mgr.CapacitySnapshot()
	assert.Equal(t, 1, used)
	assert.Zero(t, releases)

	// Absent ExpectedAllocation.OperationID quarantines and retains occupancy.
	mp.mu.Lock()
	mp.emptyInventory = false
	mp.appReady = true
	mp.mu.Unlock()
	missingOpRes, err := ep.Execute(ctx, signCmd(key, ManagementCommand{
		Verb: VerbInventory,
		Expected: []ExpectedAllocation{{
			AllocationID: "alloc-1", DesktopID: "desk-1", ProjectID: "proj-1",
			Incarnation: 1, Revision: 1,
		}},
	}))
	require.NoError(t, err)
	require.Len(t, missingOpRes.Inventory, 1)
	assert.Equal(t, StateQuarantined, missingOpRes.Inventory[0].State)
	assert.Equal(t, ReasonMissingOperationID, missingOpRes.Inventory[0].Reason)
	used, _, _ = mgr.CapacitySnapshot()
	assert.Equal(t, 1, used)
}

func TestManagementOnly_StaleInspectAndConditionalDestroyAfterReplacement(t *testing.T) {
	ctx := context.Background()
	mp := newFakeManagementProvider()
	mgr, ep, key := newTestMgmtManager(mp, 1)

	_, err := ep.Execute(ctx, signCmd(key, ManagementCommand{Verb: VerbInventory}))
	require.NoError(t, err)

	spec1 := CreateSpec{
		OperationID: "op-1", AllocationID: "alloc-1", Incarnation: 1,
		ProjectID: "proj-1", DesktopID: "desk-1", Name: "d1", Revision: 1,
	}
	_, err = ep.Execute(ctx, signCmd(key, ManagementCommand{
		Verb: VerbCreate, ProjectID: "proj-1", DesktopID: "desk-1",
		AllocationID: "alloc-1", Incarnation: 1, Revision: 1, Launch: &spec1,
	}))
	require.NoError(t, err)

	// Delete alloc-1 and prove immediate slot reuse by replacement alloc-2.
	dres, err := ep.Execute(ctx, signCmd(key, ManagementCommand{
		Verb: VerbDelete, ProjectID: "proj-1", DesktopID: "desk-1",
		AllocationID: "alloc-1", Incarnation: 1, Revision: 2, OperationID: "op-1",
	}))
	require.NoError(t, err)
	assert.Equal(t, StateAbsent, dres.State)
	assert.True(t, dres.Released)
	used, _, releases := mgr.CapacitySnapshot()
	assert.Zero(t, used)
	assert.Equal(t, 1, releases)

	// Create replacement alloc-2 using the freed last slot.
	spec2 := CreateSpec{
		OperationID: "op-2", AllocationID: "alloc-2", Incarnation: 1,
		ProjectID: "proj-1", DesktopID: "desk-1", Name: "d1-new", Revision: 1,
	}
	_, err = ep.Execute(ctx, signCmd(key, ManagementCommand{
		Verb: VerbCreate, ProjectID: "proj-1", DesktopID: "desk-1",
		AllocationID: "alloc-2", Incarnation: 1, Revision: 1, Launch: &spec2,
	}))
	require.NoError(t, err)
	used, _, _ = mgr.CapacitySnapshot()
	assert.Equal(t, 1, used)

	// Late/stale Delete targeting alloc-2 with the old op-1 must be refused
	// and must NOT destroy inst-2.
	_, err = ep.Execute(ctx, signCmd(key, ManagementCommand{
		Verb: VerbDelete, ProjectID: "proj-1", DesktopID: "desk-1",
		AllocationID: "alloc-2", Incarnation: 1, Revision: 2, OperationID: "op-1",
	}))
	require.ErrorIs(t, err, ErrOperationMismatch)
	mp.mu.Lock()
	_, inst2Alive := mp.instances["inst-2"]
	mp.mu.Unlock()
	assert.True(t, inst2Alive, "stale Delete must never destroy replacement instance")

	// Stale Inspect blocked outside m.mu while allocation is replaced/closed.
	inspectEntered := make(chan struct{})
	releaseInspect := make(chan struct{})
	mp.mu.Lock()
	mp.onInspect = func(instanceID string) {
		if instanceID == "inst-2" {
			close(inspectEntered)
			<-releaseInspect
		}
	}
	mp.mu.Unlock()

	inspectErr := make(chan error, 1)
	go func() {
		// Call execInspectManagement directly (outside allocLock) to exercise
		// the post-Inspect recheck under m.mu if state changes mid-Inspect.
		_, err := mgr.execInspectManagement(ctx, ManagementCommand{
			Verb: VerbInspect, ProjectID: "proj-1", DesktopID: "desk-1",
			AllocationID: "alloc-2", Incarnation: 1, Revision: 1, OperationID: "op-2",
		})
		inspectErr <- err
	}()

	<-inspectEntered
	// Simulate cancellation/tombstone while Inspect is in flight.
	mgr.mu.Lock()
	mgr.tombstones["alloc-2"] = tombstoneCancelled
	mgr.mu.Unlock()

	close(releaseInspect)
	require.ErrorIs(t, <-inspectErr, ErrAllocationReleased, "stale Inspect must fail closed when allocation is cancelled mid-flight")
}
