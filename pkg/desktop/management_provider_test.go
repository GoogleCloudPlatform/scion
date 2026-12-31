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

func TestManagementOnly_WarmInstanceContinuity(t *testing.T) {
	ctx := context.Background()
	makeSpec := func(allocID, opID, deskID string) CreateSpec {
		return CreateSpec{
			OperationID: opID, AllocationID: allocID, Incarnation: 1,
			ProjectID: "proj-1", DesktopID: deskID, Name: "d-" + deskID, Revision: 1,
		}
	}

	t.Run("replacement_before_delete_inventory", func(t *testing.T) {
		mp := newFakeManagementProvider()
		mgr, ep, key := newTestMgmtManager(mp, 1)
		_, err := ep.Execute(ctx, signCmd(key, ManagementCommand{Verb: VerbInventory}))
		require.NoError(t, err)

		spec := makeSpec("alloc-1", "op-1", "desk-1")
		_, err = ep.Execute(ctx, signCmd(key, ManagementCommand{
			Verb: VerbCreate, ProjectID: "proj-1", DesktopID: "desk-1",
			AllocationID: "alloc-1", Incarnation: 1, Revision: 1, Launch: &spec,
		}))
		require.NoError(t, err)

		mgr.mu.Lock()
		origOwner := mgr.slots["alloc-1"].owner
		origInst := mgr.slots["alloc-1"].instanceID
		mgr.mu.Unlock()
		require.Equal(t, "inst-1", origInst)

		// Replace inst-1 with inst-B carrying identical logical labels.
		mp.mu.Lock()
		orig := mp.instances["inst-1"]
		delete(mp.instances, "inst-1")
		orig.InstanceID = "inst-B"
		mp.instances["inst-B"] = orig
		mp.mu.Unlock()

		_, err = ep.Execute(ctx, signCmd(key, ManagementCommand{
			Verb: VerbDelete, ProjectID: "proj-1", DesktopID: "desk-1",
			AllocationID: "alloc-1", Incarnation: 1, Revision: 2, OperationID: "op-1",
		}))
		require.ErrorIs(t, err, ErrOperationMismatch)

		mp.mu.Lock()
		assert.Zero(t, mp.destroyCalls, "must never call DestroyInstance on replacement B")
		_, hasB := mp.instances["inst-B"]
		mp.mu.Unlock()
		assert.True(t, hasB)

		used, _, rel := mgr.CapacitySnapshot()
		assert.Equal(t, 1, used)
		assert.Zero(t, rel)
		mgr.mu.Lock()
		assert.Equal(t, origOwner, mgr.slots["alloc-1"].owner)
		assert.Equal(t, "inst-1", mgr.slots["alloc-1"].instanceID)
		_, tombstoned := mgr.tombstones["alloc-1"]
		mgr.mu.Unlock()
		assert.False(t, tombstoned)
	})

	t.Run("replacement_between_delete_inventory_and_destroy", func(t *testing.T) {
		mp := newFakeManagementProvider()
		mgr, ep, key := newTestMgmtManager(mp, 1)
		_, err := ep.Execute(ctx, signCmd(key, ManagementCommand{Verb: VerbInventory}))
		require.NoError(t, err)

		spec := makeSpec("alloc-1", "op-1", "desk-1")
		_, err = ep.Execute(ctx, signCmd(key, ManagementCommand{
			Verb: VerbCreate, ProjectID: "proj-1", DesktopID: "desk-1",
			AllocationID: "alloc-1", Incarnation: 1, Revision: 1, Launch: &spec,
		}))
		require.NoError(t, err)

		var swapped bool
		mp.onDestroy = func(instanceID string, _ ManagementInstanceIdentity) {
			mp.mu.Lock()
			defer mp.mu.Unlock()
			if !swapped {
				swapped = true
				orig := mp.instances["inst-1"]
				delete(mp.instances, "inst-1")
				orig.InstanceID = "inst-B"
				mp.instances["inst-B"] = orig
			}
		}

		_, err = ep.Execute(ctx, signCmd(key, ManagementCommand{
			Verb: VerbDelete, ProjectID: "proj-1", DesktopID: "desk-1",
			AllocationID: "alloc-1", Incarnation: 1, Revision: 2, OperationID: "op-1",
		}))
		require.ErrorIs(t, err, ErrProviderUnconfirmed)

		mp.mu.Lock()
		assert.Equal(t, 1, mp.destroyCalls)
		assert.Empty(t, mp.destroyedIDs, "conditional destroy of inst-1 must not delete inst-B")
		_, hasB := mp.instances["inst-B"]
		mp.mu.Unlock()
		assert.True(t, hasB)

		used, _, rel := mgr.CapacitySnapshot()
		assert.Equal(t, 1, used)
		assert.Zero(t, rel)
	})

	t.Run("replacement_during_warm_reconcile_live_slot", func(t *testing.T) {
		mp := newFakeManagementProvider()
		mgr, ep, key := newTestMgmtManager(mp, 1)
		_, err := ep.Execute(ctx, signCmd(key, ManagementCommand{Verb: VerbInventory}))
		require.NoError(t, err)

		spec := makeSpec("alloc-1", "op-1", "desk-1")
		_, err = ep.Execute(ctx, signCmd(key, ManagementCommand{
			Verb: VerbCreate, ProjectID: "proj-1", DesktopID: "desk-1",
			AllocationID: "alloc-1", Incarnation: 1, Revision: 1, Launch: &spec,
		}))
		require.NoError(t, err)

		mp.mu.Lock()
		orig := mp.instances["inst-1"]
		delete(mp.instances, "inst-1")
		orig.InstanceID = "inst-B"
		mp.instances["inst-B"] = orig
		inspectsBefore := mp.inspectCalls
		mp.mu.Unlock()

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
		assert.Equal(t, ReasonIdentityMismatch, invRes.Inventory[0].Reason)

		mp.mu.Lock()
		assert.Equal(t, inspectsBefore, mp.inspectCalls, "conflicting replacement B must not be inspected or published live")
		mp.mu.Unlock()

		// Subsequent Delete must still refuse to destroy B.
		_, err = ep.Execute(ctx, signCmd(key, ManagementCommand{
			Verb: VerbDelete, ProjectID: "proj-1", DesktopID: "desk-1",
			AllocationID: "alloc-1", Incarnation: 1, Revision: 2, OperationID: "op-1",
		}))
		require.ErrorIs(t, err, ErrOperationMismatch)
		mp.mu.Lock()
		assert.Zero(t, mp.destroyCalls)
		_, hasB := mp.instances["inst-B"]
		mp.mu.Unlock()
		assert.True(t, hasB)
		used, _, _ := mgr.CapacitySnapshot()
		assert.Equal(t, 1, used)
	})

	t.Run("replacement_during_warm_reconcile_quarantined_bound_slot", func(t *testing.T) {
		mp := newFakeManagementProvider()
		mp.inspectErr = errors.New("inspect transient failure")
		mgr, ep, key := newTestMgmtManager(mp, 1)
		_, err := ep.Execute(ctx, signCmd(key, ManagementCommand{Verb: VerbInventory}))
		require.NoError(t, err)

		spec := makeSpec("alloc-1", "op-1", "desk-1")
		_, err = ep.Execute(ctx, signCmd(key, ManagementCommand{
			Verb: VerbCreate, ProjectID: "proj-1", DesktopID: "desk-1",
			AllocationID: "alloc-1", Incarnation: 1, Revision: 1, Launch: &spec,
		}))
		require.ErrorIs(t, err, ErrProviderUnconfirmed)

		mgr.mu.Lock()
		assert.Equal(t, "inst-1", mgr.slots["alloc-1"].instanceID)
		assert.True(t, mgr.slots["alloc-1"].instanceBound)
		mgr.mu.Unlock()

		// Swap inst-1 -> inst-B and clear inspectErr.
		mp.mu.Lock()
		mp.inspectErr = nil
		orig := mp.instances["inst-1"]
		delete(mp.instances, "inst-1")
		orig.InstanceID = "inst-B"
		mp.instances["inst-B"] = orig
		mp.mu.Unlock()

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
		assert.Equal(t, ReasonIdentityMismatch, invRes.Inventory[0].Reason)

		mgr.mu.Lock()
		assert.Equal(t, "inst-1", mgr.slots["alloc-1"].instanceID, "bound instance must never be overwritten to inst-B")
		assert.Nil(t, mgr.allocations["alloc-1"], "conflicting B must never be adopted")
		mgr.mu.Unlock()
		used, _, _ := mgr.CapacitySnapshot()
		assert.Equal(t, 1, used)
	})

	t.Run("unresolved_create_no_instance_id_delete_empty_inventory", func(t *testing.T) {
		mp := newFakeManagementProvider()
		mp.createAfterStore = true
		mp.createErr = errors.New("transport timeout after dispatch")
		mgr, ep, key := newTestMgmtManager(mp, 1)
		_, err := ep.Execute(ctx, signCmd(key, ManagementCommand{Verb: VerbInventory}))
		require.NoError(t, err)

		spec := makeSpec("alloc-1", "op-1", "desk-1")
		_, err = ep.Execute(ctx, signCmd(key, ManagementCommand{
			Verb: VerbCreate, ProjectID: "proj-1", DesktopID: "desk-1",
			AllocationID: "alloc-1", Incarnation: 1, Revision: 1, Launch: &spec,
		}))
		require.ErrorIs(t, err, ErrProviderUnconfirmed)

		mp.mu.Lock()
		mp.emptyInventory = true
		mp.mu.Unlock()

		_, err = ep.Execute(ctx, signCmd(key, ManagementCommand{
			Verb: VerbDelete, ProjectID: "proj-1", DesktopID: "desk-1",
			AllocationID: "alloc-1", Incarnation: 1, Revision: 2, OperationID: "op-1",
		}))
		require.ErrorIs(t, err, ErrProviderUnconfirmed)

		used, _, rel := mgr.CapacitySnapshot()
		assert.Equal(t, 1, used, "empty inventory must not release unresolved create slot")
		assert.Zero(t, rel)
		assert.Equal(t, AllocationUnknown, mgr.Presence("alloc-1"))
		mgr.mu.Lock()
		_, tombstoned := mgr.tombstones["alloc-1"]
		mgr.mu.Unlock()
		assert.False(t, tombstoned)

		// Exact retry of Create still succeeds once provider answers.
		mp.mu.Lock()
		mp.createErr = nil
		mp.createAfterStore = false
		mp.emptyInventory = false
		mp.mu.Unlock()
		res, err := ep.Execute(ctx, signCmd(key, ManagementCommand{
			Verb: VerbCreate, ProjectID: "proj-1", DesktopID: "desk-1",
			AllocationID: "alloc-1", Incarnation: 1, Revision: 1, Launch: &spec,
		}))
		require.NoError(t, err)
		assert.Equal(t, StateLive, res.State)
	})

	t.Run("unresolved_create_inspect_failed_delete_empty_inventory_and_positive_control", func(t *testing.T) {
		mp := newFakeManagementProvider()
		mp.inspectErr = errors.New("inspect unavailable")
		mgr, ep, key := newTestMgmtManager(mp, 1)
		_, err := ep.Execute(ctx, signCmd(key, ManagementCommand{Verb: VerbInventory}))
		require.NoError(t, err)

		spec := makeSpec("alloc-1", "op-1", "desk-1")
		_, err = ep.Execute(ctx, signCmd(key, ManagementCommand{
			Verb: VerbCreate, ProjectID: "proj-1", DesktopID: "desk-1",
			AllocationID: "alloc-1", Incarnation: 1, Revision: 1, Launch: &spec,
		}))
		require.ErrorIs(t, err, ErrProviderUnconfirmed)

		// Empty inventory while inst-1 is still present in provider -> refused.
		mp.mu.Lock()
		mp.emptyInventory = true
		mp.inspectErr = nil
		mp.mu.Unlock()
		_, err = ep.Execute(ctx, signCmd(key, ManagementCommand{
			Verb: VerbDelete, ProjectID: "proj-1", DesktopID: "desk-1",
			AllocationID: "alloc-1", Incarnation: 1, Revision: 2, OperationID: "op-1",
		}))
		require.ErrorIs(t, err, ErrProviderUnconfirmed)
		used, _, rel := mgr.CapacitySnapshot()
		assert.Equal(t, 1, used)
		assert.Zero(t, rel)

		// Positive control: once inst-1 is genuinely absent (Inspect confirms !Present),
		// Delete confirms absence and frees the last slot for reuse.
		mp.mu.Lock()
		delete(mp.instances, "inst-1")
		mp.mu.Unlock()
		dres, err := ep.Execute(ctx, signCmd(key, ManagementCommand{
			Verb: VerbDelete, ProjectID: "proj-1", DesktopID: "desk-1",
			AllocationID: "alloc-1", Incarnation: 1, Revision: 2, OperationID: "op-1",
		}))
		require.NoError(t, err)
		assert.Equal(t, StateAbsent, dres.State)
		assert.True(t, dres.ProviderConfirmed)
		assert.True(t, dres.Released)
		used, _, rel = mgr.CapacitySnapshot()
		assert.Zero(t, used)
		assert.Equal(t, 1, rel)

		mp.mu.Lock()
		mp.emptyInventory = false
		mp.mu.Unlock()
		spec2 := makeSpec("alloc-2", "op-2", "desk-2")
		cres, err := ep.Execute(ctx, signCmd(key, ManagementCommand{
			Verb: VerbCreate, ProjectID: "proj-1", DesktopID: "desk-2",
			AllocationID: "alloc-2", Incarnation: 1, Revision: 1, Launch: &spec2,
		}))
		require.NoError(t, err)
		assert.Equal(t, StateLive, cres.State)
		used, _, _ = mgr.CapacitySnapshot()
		assert.Equal(t, 1, used)
	})

	t.Run("positive_control_matched_cleanup_and_last_slot_reuse", func(t *testing.T) {
		mp := newFakeManagementProvider()
		mgr, ep, key := newTestMgmtManager(mp, 1)
		_, err := ep.Execute(ctx, signCmd(key, ManagementCommand{Verb: VerbInventory}))
		require.NoError(t, err)

		spec1 := makeSpec("alloc-1", "op-1", "desk-1")
		_, err = ep.Execute(ctx, signCmd(key, ManagementCommand{
			Verb: VerbCreate, ProjectID: "proj-1", DesktopID: "desk-1",
			AllocationID: "alloc-1", Incarnation: 1, Revision: 1, Launch: &spec1,
		}))
		require.NoError(t, err)

		spec2 := makeSpec("alloc-2", "op-2", "desk-2")
		_, err = ep.Execute(ctx, signCmd(key, ManagementCommand{
			Verb: VerbCreate, ProjectID: "proj-1", DesktopID: "desk-2",
			AllocationID: "alloc-2", Incarnation: 1, Revision: 1, Launch: &spec2,
		}))
		require.ErrorIs(t, err, ErrDesktopCapacityExhausted)

		dres, err := ep.Execute(ctx, signCmd(key, ManagementCommand{
			Verb: VerbDelete, ProjectID: "proj-1", DesktopID: "desk-1",
			AllocationID: "alloc-1", Incarnation: 1, Revision: 2, OperationID: "op-1",
		}))
		require.NoError(t, err)
		assert.Equal(t, StateAbsent, dres.State)
		assert.True(t, dres.Released)
		mp.mu.Lock()
		assert.Equal(t, []string{"inst-1"}, mp.destroyedIDs)
		require.Len(t, mp.destroyedIdents, 1)
		assert.Equal(t, ManagementInstanceIdentity{
			InstanceID: "inst-1", AllocationID: "alloc-1", DesktopID: "desk-1",
			ProjectID: "proj-1", Incarnation: 1, OperationID: "op-1",
		}, mp.destroyedIdents[0])
		mp.mu.Unlock()

		_, err = ep.Execute(ctx, signCmd(key, ManagementCommand{
			Verb: VerbCreate, ProjectID: "proj-1", DesktopID: "desk-2",
			AllocationID: "alloc-2", Incarnation: 1, Revision: 1, Launch: &spec2,
		}))
		require.NoError(t, err)
		used, _, rel := mgr.CapacitySnapshot()
		assert.Equal(t, 1, used)
		assert.Equal(t, 1, rel)
	})
}

func TestManagementOnly_OwnershipAndAbsenceInvariants(t *testing.T) {
	ctx := context.Background()

	t.Run("missing_or_wrong_operation_id_on_empty_inventory", func(t *testing.T) {
		mp := newFakeManagementProvider()
		mp.createAfterStore = true
		mp.createErr = errors.New("lost reply")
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

		mp.mu.Lock()
		mp.emptyInventory = true
		mp.mu.Unlock()

		for _, tc := range []struct {
			opID     string
			deleting bool
			wantCode string
		}{
			{"", false, ReasonMissingOperationID},
			{"", true, ReasonMissingOperationID},
			{"op-wrong", false, ReasonInspectUnconfirmed},
			{"op-wrong", true, ReasonInspectUnconfirmed},
		} {
			res, rerr := ep.Execute(ctx, signCmd(key, ManagementCommand{
				Verb: VerbInventory,
				Expected: []ExpectedAllocation{{
					AllocationID: "alloc-1", DesktopID: "desk-1", ProjectID: "proj-1",
					Incarnation: 1, Revision: 1, OperationID: tc.opID, Deleting: tc.deleting,
				}},
			}))
			require.NoError(t, rerr)
			require.Len(t, res.Inventory, 1)
			assert.Equal(t, StateUnknown, res.Inventory[0].State)
			assert.Equal(t, tc.wantCode, res.Inventory[0].Reason)
		}

		used, _, rel := mgr.CapacitySnapshot()
		assert.Equal(t, 1, used)
		assert.Zero(t, rel)
		mgr.mu.Lock()
		_, tombstoned := mgr.tombstones["alloc-1"]
		mgr.mu.Unlock()
		assert.False(t, tombstoned)
	})

	t.Run("conflicting_operation_never_populates_unbound_slot_instance", func(t *testing.T) {
		mp := newFakeManagementProvider()
		mp.createErr = errors.New("uncertain create")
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

		// Provider shows a workload for alloc-1 under a conflicting operation.
		mp.mu.Lock()
		mp.instances["inst-foreign"] = ManagementInstanceStatus{
			InstanceID: "inst-foreign", AllocationID: "alloc-1", DesktopID: "desk-1",
			ProjectID: "proj-1", Incarnation: 1, OperationID: "op-other", Running: true,
			Present: true, InteractiveAppRunning: true, ProtectedDisplayReady: true, NonRootApp: true,
		}
		mp.mu.Unlock()

		res, err := ep.Execute(ctx, signCmd(key, ManagementCommand{
			Verb: VerbInventory,
			Expected: []ExpectedAllocation{{
				AllocationID: "alloc-1", DesktopID: "desk-1", ProjectID: "proj-1",
				Incarnation: 1, Revision: 1, OperationID: "op-1",
			}},
		}))
		require.NoError(t, err)
		require.Len(t, res.Inventory, 1)
		assert.Equal(t, StateQuarantined, res.Inventory[0].State)

		mgr.mu.Lock()
		assert.Empty(t, mgr.slots["alloc-1"].instanceID, "conflicting inventory entry must never populate slot.instanceID")
		assert.False(t, mgr.slots["alloc-1"].instanceBound)
		mgr.mu.Unlock()
		used, _, _ := mgr.CapacitySnapshot()
		assert.Equal(t, 1, used)
	})

	t.Run("stopped_conflicting_replacement_retains_bound_slot", func(t *testing.T) {
		mp := newFakeManagementProvider()
		mp.inspectErr = errors.New("inspect failed")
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

		// Replace inst-1 with a STOPPED inst-B carrying identical logical labels.
		mp.mu.Lock()
		mp.inspectErr = nil
		orig := mp.instances["inst-1"]
		delete(mp.instances, "inst-1")
		orig.InstanceID = "inst-B"
		orig.Running = false
		mp.instances["inst-B"] = orig
		mp.mu.Unlock()

		res, err := ep.Execute(ctx, signCmd(key, ManagementCommand{
			Verb: VerbInventory,
			Expected: []ExpectedAllocation{{
				AllocationID: "alloc-1", DesktopID: "desk-1", ProjectID: "proj-1",
				Incarnation: 1, Revision: 1, OperationID: "op-1",
			}},
		}))
		require.NoError(t, err)
		require.Len(t, res.Inventory, 1)
		assert.Equal(t, StateQuarantined, res.Inventory[0].State)
		assert.Equal(t, ReasonIdentityMismatch, res.Inventory[0].Reason)

		used, _, _ := mgr.CapacitySnapshot()
		assert.Equal(t, 1, used, "stopped conflicting replacement must never drop bound slot")
		mgr.mu.Lock()
		assert.Equal(t, "inst-1", mgr.slots["alloc-1"].instanceID)
		mgr.mu.Unlock()
	})

	t.Run("zombie_after_terminal_cleanup_cannot_revive", func(t *testing.T) {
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

		dres, err := ep.Execute(ctx, signCmd(key, ManagementCommand{
			Verb: VerbDelete, ProjectID: "proj-1", DesktopID: "desk-1",
			AllocationID: "alloc-1", Incarnation: 1, Revision: 2, OperationID: "op-1",
		}))
		require.NoError(t, err)
		assert.True(t, dres.Released)

		// Resurrect a zombie workload in the provider with identical labels.
		mp.mu.Lock()
		mp.instances["inst-zombie"] = ManagementInstanceStatus{
			InstanceID: "inst-zombie", AllocationID: "alloc-1", DesktopID: "desk-1",
			ProjectID: "proj-1", Incarnation: 1, OperationID: "op-1", Running: true,
			Present: true, InteractiveAppRunning: true, ProtectedDisplayReady: true, NonRootApp: true,
		}
		mp.mu.Unlock()

		// Stale VerbInventory with Deleting: false must NOT adopt or revive it.
		res, err := ep.Execute(ctx, signCmd(key, ManagementCommand{
			Verb: VerbInventory,
			Expected: []ExpectedAllocation{{
				AllocationID: "alloc-1", DesktopID: "desk-1", ProjectID: "proj-1",
				Incarnation: 1, Revision: 1, OperationID: "op-1", Deleting: false,
			}},
		}))
		require.NoError(t, err)
		require.Len(t, res.Inventory, 1)
		assert.Equal(t, StateQuarantined, res.Inventory[0].State)
		assert.Equal(t, ReasonIdentityMismatch, res.Inventory[0].Reason)

		_, adopted := mgr.GetByDesktopID("desk-1")
		assert.False(t, adopted, "zombie workload must never revive a terminal allocation")
		mgr.mu.Lock()
		assert.True(t, mgr.fences["alloc-1"].terminal, "terminal fence must never be rewritten by stale inventory")
		mgr.mu.Unlock()
		used, _, _ := mgr.CapacitySnapshot()
		assert.Equal(t, 1, used, "running zombie must still be accounted for capacity")
	})

	t.Run("post_destroy_residual_with_changed_instance_and_operation_id", func(t *testing.T) {
		mp := newFakeManagementProvider()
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
		require.NoError(t, err)

		// Inject a residual entry for alloc-1 with BOTH InstanceID and OperationID changed.
		mp.onDestroy = func(string, ManagementInstanceIdentity) {
			mp.mu.Lock()
			mp.instances["inst-residual"] = ManagementInstanceStatus{
				InstanceID: "inst-residual", AllocationID: "alloc-1", DesktopID: "desk-1",
				ProjectID: "proj-1", Incarnation: 1, OperationID: "op-residual", Running: true,
				Present: true, InteractiveAppRunning: true, ProtectedDisplayReady: true, NonRootApp: true,
			}
			mp.mu.Unlock()
		}

		_, err = ep.Execute(ctx, signCmd(key, ManagementCommand{
			Verb: VerbDelete, ProjectID: "proj-1", DesktopID: "desk-1",
			AllocationID: "alloc-1", Incarnation: 1, Revision: 2, OperationID: "op-1",
		}))
		require.ErrorIs(t, err, ErrProviderUnconfirmed)
		used, _, rel := mgr.CapacitySnapshot()
		assert.Equal(t, 1, used)
		assert.Zero(t, rel)
	})

	t.Run("omitted_bound_instance_verified_by_exact_inspect_on_inventory", func(t *testing.T) {
		mp := newFakeManagementProvider()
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
		require.NoError(t, err)

		// Omitted from Inventory while inst-1 is still present -> must NOT report StateAbsent.
		mp.mu.Lock()
		mp.emptyInventory = true
		mp.mu.Unlock()
		res, err := ep.Execute(ctx, signCmd(key, ManagementCommand{
			Verb: VerbInventory,
			Expected: []ExpectedAllocation{{
				AllocationID: "alloc-1", DesktopID: "desk-1", ProjectID: "proj-1",
				Incarnation: 1, Revision: 1, OperationID: "op-1",
			}},
		}))
		require.NoError(t, err)
		require.Len(t, res.Inventory, 1)
		assert.Equal(t, StateQuarantined, res.Inventory[0].State)

		// Omitted from Inventory and Inspect errors -> StateUnknown, never StateAbsent.
		mp.mu.Lock()
		mp.inspectErr = errors.New("inspect timeout")
		mp.mu.Unlock()
		res, err = ep.Execute(ctx, signCmd(key, ManagementCommand{
			Verb: VerbInventory,
			Expected: []ExpectedAllocation{{
				AllocationID: "alloc-1", DesktopID: "desk-1", ProjectID: "proj-1",
				Incarnation: 1, Revision: 1, OperationID: "op-1",
			}},
		}))
		require.NoError(t, err)
		require.Len(t, res.Inventory, 1)
		assert.Equal(t, StateUnknown, res.Inventory[0].State)

		// Omitted from Inventory AND Inspect confirms inst-1 absent -> StateAbsent,
		// while broker conservatively keeps local slot until explicit Delete.
		mp.mu.Lock()
		mp.inspectErr = nil
		delete(mp.instances, "inst-1")
		mp.mu.Unlock()
		res, err = ep.Execute(ctx, signCmd(key, ManagementCommand{
			Verb: VerbInventory,
			Expected: []ExpectedAllocation{{
				AllocationID: "alloc-1", DesktopID: "desk-1", ProjectID: "proj-1",
				Incarnation: 1, Revision: 1, OperationID: "op-1",
			}},
		}))
		require.NoError(t, err)
		require.Len(t, res.Inventory, 1)
		assert.Equal(t, StateAbsent, res.Inventory[0].State)
		used, _, rel := mgr.CapacitySnapshot()
		assert.Equal(t, 1, used, "broker retains local slot until authorized Delete")
		assert.Zero(t, rel)
	})
}

func TestManagementOnly_PrePublishBarriers(t *testing.T) {
	ctx := context.Background()

	runBarrierCase := func(t *testing.T, name string, mutate func(mgr *BrokerDesktopManager), wantErr error) {
		t.Helper()
		t.Run(name, func(t *testing.T) {
			mp := newFakeManagementProvider()
			mgr, ep, key := newTestMgmtManager(mp, 2)
			_, err := ep.Execute(ctx, signCmd(key, ManagementCommand{Verb: VerbInventory}))
			require.NoError(t, err)

			enteredPublish := make(chan struct{})
			releasePublish := make(chan struct{})
			joined := make(chan struct{})
			var enterOnce, joinOnce sync.Once
			mgr.beforePublishHook = func() {
				enterOnce.Do(func() {
					close(enteredPublish)
					<-releasePublish
				})
			}
			mgr.joinedPendingHook = func() {
				joinOnce.Do(func() { close(joined) })
			}

			spec := CreateSpec{
				OperationID: "op-1", AllocationID: "alloc-1", Incarnation: 1,
				ProjectID: "proj-1", DesktopID: "desk-1", Name: "d1", Revision: 1,
			}

			type createOut struct {
				alloc *BrokerAllocation
				err   error
			}
			ch1 := make(chan createOut, 1)
			go func() {
				a, cerr := mgr.Create(ctx, spec)
				ch1 <- createOut{a, cerr}
			}()
			<-enteredPublish

			// Launch a second caller for the same operation so it joins c.pend.
			ch2 := make(chan createOut, 1)
			go func() {
				a, cerr := mgr.Create(ctx, spec)
				ch2 <- createOut{a, cerr}
			}()
			<-joined

			if mutate != nil {
				mutate(mgr)
			}
			close(releasePublish)

			out1 := <-ch1
			out2 := <-ch2
			if wantErr == nil {
				require.NoError(t, out1.err)
				require.NoError(t, out2.err)
				require.NotNil(t, out1.alloc)
				assert.Equal(t, out1.alloc, out2.alloc)
				assert.Equal(t, "inst-1", out1.alloc.InstanceID)
				used, _, _ := mgr.CapacitySnapshot()
				assert.Equal(t, 1, used)
			} else {
				require.ErrorIs(t, out1.err, wantErr)
				require.ErrorIs(t, out2.err, wantErr)
				assert.Nil(t, out1.alloc)
				assert.Nil(t, out2.alloc)
				_, ok := mgr.GetByDesktopID("desk-1")
				assert.False(t, ok, "stale publication must not occur")
			}
		})
	}

	runBarrierCase(t, "healthy_control", nil, nil)
	runBarrierCase(t, "closed_before_publish", func(mgr *BrokerDesktopManager) {
		mgr.mu.Lock()
		mgr.closed = true
		mgr.mu.Unlock()
	}, ErrBrokerDesktopManagerClosed)
	runBarrierCase(t, "tombstoned_before_publish", func(mgr *BrokerDesktopManager) {
		mgr.mu.Lock()
		mgr.tombstones["alloc-1"] = tombstoneCancelled
		mgr.mu.Unlock()
	}, ErrAllocationReleased)
	runBarrierCase(t, "owner_replaced_before_publish", func(mgr *BrokerDesktopManager) {
		mgr.mu.Lock()
		mgr.slots["alloc-1"] = &slotClaim{
			allocationID:  "alloc-1",
			projectID:     "proj-1",
			desktopID:     "desk-1",
			incarnation:   2,
			operationID:   "op-newer",
			instanceID:    "inst-newer",
			instanceBound: true,
			owner:         999999,
			kind:          slotLive,
		}
		mgr.mu.Unlock()
	}, ErrOperationMismatch)
	t.Run("owner_replaced_preserves_newer_slot", func(t *testing.T) {
		mp := newFakeManagementProvider()
		mgr, ep, key := newTestMgmtManager(mp, 2)
		_, err := ep.Execute(ctx, signCmd(key, ManagementCommand{Verb: VerbInventory}))
		require.NoError(t, err)
		entered := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		mgr.beforePublishHook = func() {
			once.Do(func() {
				close(entered)
				<-release
			})
		}
		spec := CreateSpec{
			OperationID: "op-1", AllocationID: "alloc-1", Incarnation: 1,
			ProjectID: "proj-1", DesktopID: "desk-1", Name: "d1", Revision: 1,
		}
		done := make(chan error, 1)
		go func() {
			_, cerr := mgr.Create(ctx, spec)
			done <- cerr
		}()
		<-entered
		mgr.mu.Lock()
		mgr.slots["alloc-1"] = &slotClaim{
			allocationID: "alloc-1", projectID: "proj-1", desktopID: "desk-1",
			incarnation: 2, operationID: "op-newer", instanceID: "inst-newer",
			instanceBound: true, owner: 999999, kind: slotLive,
		}
		mgr.mu.Unlock()
		close(release)
		require.ErrorIs(t, <-done, ErrOperationMismatch)
		mgr.mu.Lock()
		s := mgr.slots["alloc-1"]
		mgr.mu.Unlock()
		require.NotNil(t, s)
		assert.Equal(t, uint64(999999), s.owner)
		assert.Equal(t, "inst-newer", s.instanceID)
		assert.Equal(t, slotLive, s.kind)
	})
}

func TestManagementOnly_RefusalAfterUncertainCreateRetainsOccupancy(t *testing.T) {
	ctx := context.Background()

	t.Run("without_partial_instance_id_repeated_refusals_and_exact_retry_recovery", func(t *testing.T) {
		mp := newFakeManagementProvider()
		mp.createAfterStore = true
		mp.createErr = errors.New("lost create reply")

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
		require.ErrorIs(t, err, ErrProviderUnconfirmed)

		// Attempt 2: pre-start refusal with a coalesced waiter joining c.pend.
		entered := make(chan struct{})
		release := make(chan struct{})
		joined := make(chan struct{})
		var enterOnce, joinOnce sync.Once
		mp.mu.Lock()
		mp.createAfterStore = false
		mp.createErr = fmt.Errorf("%w: transient pre-start refusal", ErrCreateRefusedBeforeStart)
		mp.onCreate = func(ManagementCreateRequest) {
			enterOnce.Do(func() {
				close(entered)
				<-release
			})
		}
		mp.mu.Unlock()
		mgr.joinedPendingHook = func() {
			joinOnce.Do(func() { close(joined) })
		}

		ch1 := make(chan error, 1)
		go func() {
			_, cerr := mgr.Create(ctx, spec1)
			ch1 <- cerr
		}()
		<-entered
		ch2 := make(chan error, 1)
		go func() {
			_, cerr := mgr.Create(ctx, spec1)
			ch2 <- cerr
		}()
		<-joined
		close(release)

		err1 := <-ch1
		err2 := <-ch2
		for _, gotErr := range []error{err1, err2} {
			require.ErrorIs(t, gotErr, ErrProviderUnconfirmed)
			assert.NotErrorIs(t, gotErr, ErrCreateRefusedBeforeStart)
			assert.NotErrorIs(t, gotErr, ErrBrokerDraining)
		}

		// Attempt 3: second consecutive refused retry through signed endpoint.
		mp.mu.Lock()
		mp.onCreate = nil
		mp.mu.Unlock()
		mgr.joinedPendingHook = nil
		_, err = ep.Execute(ctx, signCmd(key, ManagementCommand{
			Verb: VerbCreate, ProjectID: "proj-1", DesktopID: "desk-1",
			AllocationID: "alloc-1", Incarnation: 1, Revision: 1, Launch: &spec1,
		}))
		require.ErrorIs(t, err, ErrProviderUnconfirmed)
		assert.NotErrorIs(t, err, ErrCreateRefusedBeforeStart)
		assert.NotErrorIs(t, err, ErrBrokerDraining)

		// Occupancy, provider instance, settled-absent, and conflict guards all hold.
		used, _, rel := mgr.CapacitySnapshot()
		assert.Equal(t, 1, used)
		assert.Zero(t, rel)
		assert.False(t, mgr.DesktopSettledAbsent("desk-1"))
		mp.mu.Lock()
		assert.Len(t, mp.instances, 1)
		mp.mu.Unlock()
		mgr.mu.Lock()
		_, tombstoned := mgr.tombstones["alloc-1"]
		fence := mgr.fences["alloc-1"]
		mgr.mu.Unlock()
		assert.False(t, tombstoned)
		if fence != nil {
			assert.False(t, fence.terminal)
		}

		// Another allocation cannot take the last slot; conflicting op cannot take over.
		spec2 := CreateSpec{
			OperationID: "op-2", AllocationID: "alloc-2", Incarnation: 1,
			ProjectID: "proj-1", DesktopID: "desk-2", Name: "d2", Revision: 1,
		}
		_, err = ep.Execute(ctx, signCmd(key, ManagementCommand{
			Verb: VerbCreate, ProjectID: "proj-1", DesktopID: "desk-2",
			AllocationID: "alloc-2", Incarnation: 1, Revision: 1, Launch: &spec2,
		}))
		require.ErrorIs(t, err, ErrDesktopCapacityExhausted)

		conflictSpec := spec1
		conflictSpec.OperationID = "op-conflict"
		_, err = ep.Execute(ctx, signCmd(key, ManagementCommand{
			Verb: VerbCreate, ProjectID: "proj-1", DesktopID: "desk-1",
			AllocationID: "alloc-1", Incarnation: 1, Revision: 1, Launch: &conflictSpec,
		}))
		require.ErrorIs(t, err, ErrOperationMismatch)

		// Recover via exact retry, confirm matched teardown, and reuse last slot.
		mp.mu.Lock()
		mp.createErr = nil
		mp.mu.Unlock()
		cres, err := ep.Execute(ctx, signCmd(key, ManagementCommand{
			Verb: VerbCreate, ProjectID: "proj-1", DesktopID: "desk-1",
			AllocationID: "alloc-1", Incarnation: 1, Revision: 1, Launch: &spec1,
		}))
		require.NoError(t, err)
		assert.Equal(t, StateLive, cres.State)

		dres, err := ep.Execute(ctx, signCmd(key, ManagementCommand{
			Verb: VerbDelete, ProjectID: "proj-1", DesktopID: "desk-1",
			AllocationID: "alloc-1", Incarnation: 1, Revision: 2, OperationID: "op-1",
		}))
		require.NoError(t, err)
		assert.Equal(t, StateAbsent, dres.State)
		assert.True(t, dres.Released)
		mp.mu.Lock()
		assert.Equal(t, []string{"inst-1"}, mp.destroyedIDs)
		mp.mu.Unlock()

		_, err = ep.Execute(ctx, signCmd(key, ManagementCommand{
			Verb: VerbCreate, ProjectID: "proj-1", DesktopID: "desk-2",
			AllocationID: "alloc-2", Incarnation: 1, Revision: 1, Launch: &spec2,
		}))
		require.NoError(t, err)
		used, _, rel = mgr.CapacitySnapshot()
		assert.Equal(t, 1, used)
		assert.Equal(t, 1, rel)
	})

	t.Run("with_partial_instance_id_repeated_refusals_and_reconcile_recovery", func(t *testing.T) {
		mp := newFakeManagementProvider()
		mp.inspectErr = errors.New("inspect unavailable on attempt 1")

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
		require.ErrorIs(t, err, ErrProviderUnconfirmed)

		// Two consecutive refused retries returning empty InstanceID.
		mp.mu.Lock()
		mp.createErr = fmt.Errorf("%w: refused on retry", ErrCreateRefusedBeforeStart)
		mp.mu.Unlock()
		for i := 0; i < 2; i++ {
			_, err = ep.Execute(ctx, signCmd(key, ManagementCommand{
				Verb: VerbCreate, ProjectID: "proj-1", DesktopID: "desk-1",
				AllocationID: "alloc-1", Incarnation: 1, Revision: 1, Launch: &spec1,
			}))
			require.ErrorIs(t, err, ErrProviderUnconfirmed)
			assert.NotErrorIs(t, err, ErrCreateRefusedBeforeStart)
			assert.NotErrorIs(t, err, ErrBrokerDraining)
		}

		// Bound inst-1, slot, and quarantine instanceID are all preserved.
		used, _, _ := mgr.CapacitySnapshot()
		assert.Equal(t, 1, used)
		assert.False(t, mgr.DesktopSettledAbsent("desk-1"))
		mgr.mu.Lock()
		assert.Equal(t, "inst-1", mgr.slots["alloc-1"].instanceID)
		assert.True(t, mgr.slots["alloc-1"].instanceBound)
		require.NotNil(t, mgr.quarantined["alloc-1"])
		assert.Equal(t, "inst-1", mgr.quarantined["alloc-1"].instanceID)
		mgr.mu.Unlock()

		// Recover via authoritative reconciliation, then confirm matched teardown & reuse.
		mp.mu.Lock()
		mp.createErr = nil
		mp.inspectErr = nil
		mp.mu.Unlock()
		invRes, err := ep.Execute(ctx, signCmd(key, ManagementCommand{
			Verb: VerbInventory,
			Expected: []ExpectedAllocation{{
				AllocationID: "alloc-1", DesktopID: "desk-1", ProjectID: "proj-1",
				Incarnation: 1, Revision: 1, OperationID: "op-1", Name: "d1",
			}},
		}))
		require.NoError(t, err)
		require.Len(t, invRes.Inventory, 1)
		assert.Equal(t, StateLive, invRes.Inventory[0].State)

		dres, err := ep.Execute(ctx, signCmd(key, ManagementCommand{
			Verb: VerbDelete, ProjectID: "proj-1", DesktopID: "desk-1",
			AllocationID: "alloc-1", Incarnation: 1, Revision: 2, OperationID: "op-1",
		}))
		require.NoError(t, err)
		assert.Equal(t, StateAbsent, dres.State)
		assert.True(t, dres.Released)
		mp.mu.Lock()
		assert.Equal(t, []string{"inst-1"}, mp.destroyedIDs)
		mp.mu.Unlock()

		spec2 := CreateSpec{
			OperationID: "op-2", AllocationID: "alloc-2", Incarnation: 1,
			ProjectID: "proj-1", DesktopID: "desk-2", Name: "d2", Revision: 1,
		}
		_, err = ep.Execute(ctx, signCmd(key, ManagementCommand{
			Verb: VerbCreate, ProjectID: "proj-1", DesktopID: "desk-2",
			AllocationID: "alloc-2", Incarnation: 1, Revision: 1, Launch: &spec2,
		}))
		require.NoError(t, err)
		used, _, rel := mgr.CapacitySnapshot()
		assert.Equal(t, 1, used)
		assert.Equal(t, 1, rel)
	})

	t.Run("first_attempt_pre_start_refusal_releases_immediately", func(t *testing.T) {
		mp := newFakeManagementProvider()
		mp.createErr = fmt.Errorf("%w: refused before start", ErrCreateRefusedBeforeStart)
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
		require.ErrorIs(t, err, ErrCreateRefusedBeforeStart)
		used, _, _ := mgr.CapacitySnapshot()
		assert.Zero(t, used)
		assert.True(t, mgr.DesktopSettledAbsent("desk-1"))

		// Subsequent create can use the slot immediately.
		mp.mu.Lock()
		mp.createErr = nil
		mp.mu.Unlock()
		spec2 := CreateSpec{
			OperationID: "op-2", AllocationID: "alloc-2", Incarnation: 1,
			ProjectID: "proj-1", DesktopID: "desk-2", Name: "d2", Revision: 1,
		}
		res, err := ep.Execute(ctx, signCmd(key, ManagementCommand{
			Verb: VerbCreate, ProjectID: "proj-1", DesktopID: "desk-2",
			AllocationID: "alloc-2", Incarnation: 1, Revision: 1, Launch: &spec2,
		}))
		require.NoError(t, err)
		assert.Equal(t, StateLive, res.State)
	})
}

func TestManagementOnly_DeletePendingWaitRespectsContextAndExecuteSerialization(t *testing.T) {
	ctx := context.Background()

	t.Run("pending_wait_cancelled_preserves_uncertainty", func(t *testing.T) {
		mp := newFakeManagementProvider()
		entered := make(chan struct{})
		release := make(chan struct{})
		var enterOnce, releaseOnce sync.Once
		unblock := func() { releaseOnce.Do(func() { close(release) }) }
		defer unblock()

		mp.onCreate = func(ManagementCreateRequest) {
			enterOnce.Do(func() {
				close(entered)
				<-release
			})
		}
		mgr, ep, key := newTestMgmtManager(mp, 1)
		_, err := ep.Execute(ctx, signCmd(key, ManagementCommand{Verb: VerbInventory}))
		require.NoError(t, err)

		// Launch Create directly (without holding allocLock) so Delete reaches
		// the pending wait inside execDeleteManagement while Create is blocked.
		spec := CreateSpec{
			OperationID: "op-1", AllocationID: "alloc-1", Incarnation: 1,
			ProjectID: "proj-1", DesktopID: "desk-1", Name: "d1", Revision: 1,
		}
		createErrCh := make(chan error, 1)
		go func() {
			_, cerr := mgr.Create(ctx, spec)
			createErrCh <- cerr
		}()
		<-entered

		delCtx, delCancel := context.WithCancel(ctx)
		delErrCh := make(chan error, 1)
		go func() {
			_, derr := ep.Execute(delCtx, signCmd(key, ManagementCommand{
				Verb: VerbDelete, ProjectID: "proj-1", DesktopID: "desk-1",
				AllocationID: "alloc-1", Incarnation: 1, Revision: 2, OperationID: "op-1",
			}))
			delErrCh <- derr
		}()

		// Cancel Delete while Create is still blocked: Delete must return
		// context.Canceled promptly without waiting for Create or releasing occupancy.
		time.Sleep(20 * time.Millisecond)
		delCancel()
		select {
		case derr := <-delErrCh:
			require.ErrorIs(t, derr, context.Canceled)
		case <-time.After(2 * time.Second):
			t.Fatal("Delete hung on pending wait after context cancellation")
		}

		// Cancellation preserves slot occupancy and does not tombstone the allocation.
		used, _, rel := mgr.CapacitySnapshot()
		assert.Equal(t, 1, used)
		assert.Zero(t, rel)
		assert.False(t, mgr.DesktopSettledAbsent("desk-1"))
		mp.mu.Lock()
		assert.Zero(t, mp.destroyCalls)
		mp.mu.Unlock()

		// Unblock Create; it finishes cleanly, then a fresh Delete tears down inst-1.
		unblock()
		require.NoError(t, <-createErrCh)

		dres, err := ep.Execute(ctx, signCmd(key, ManagementCommand{
			Verb: VerbDelete, ProjectID: "proj-1", DesktopID: "desk-1",
			AllocationID: "alloc-1", Incarnation: 1, Revision: 2, OperationID: "op-1",
		}))
		require.NoError(t, err)
		assert.Equal(t, StateAbsent, dres.State)
		assert.True(t, dres.Released)
		used, _, rel = mgr.CapacitySnapshot()
		assert.Zero(t, used)
		assert.Equal(t, 1, rel)
	})

	t.Run("execute_serializes_delete_behind_alloc_lock", func(t *testing.T) {
		mp := newFakeManagementProvider()
		entered := make(chan struct{})
		release := make(chan struct{})
		var enterOnce, releaseOnce sync.Once
		unblock := func() { releaseOnce.Do(func() { close(release) }) }
		defer unblock()

		mp.onCreate = func(ManagementCreateRequest) {
			enterOnce.Do(func() {
				close(entered)
				<-release
			})
		}
		mgr, ep, key := newTestMgmtManager(mp, 1)
		_, err := ep.Execute(ctx, signCmd(key, ManagementCommand{Verb: VerbInventory}))
		require.NoError(t, err)

		// Launch Create through Execute so allocLock is held across provider Create.
		spec := CreateSpec{
			OperationID: "op-1", AllocationID: "alloc-1", Incarnation: 1,
			ProjectID: "proj-1", DesktopID: "desk-1", Name: "d1", Revision: 1,
		}
		createDone := make(chan error, 1)
		go func() {
			_, cerr := ep.Execute(ctx, signCmd(key, ManagementCommand{
				Verb: VerbCreate, ProjectID: "proj-1", DesktopID: "desk-1",
				AllocationID: "alloc-1", Incarnation: 1, Revision: 1, Launch: &spec,
			}))
			createDone <- cerr
		}()
		<-entered

		// A concurrent Execute(VerbDelete) serializes on allocLock before reaching
		// execDeleteManagement; it must NOT return until Create releases allocLock.
		delDone := make(chan ManagementResult, 1)
		delErr := make(chan error, 1)
		go func() {
			dres, derr := ep.Execute(ctx, signCmd(key, ManagementCommand{
				Verb: VerbDelete, ProjectID: "proj-1", DesktopID: "desk-1",
				AllocationID: "alloc-1", Incarnation: 1, Revision: 2, OperationID: "op-1",
			}))
			delDone <- dres
			delErr <- derr
		}()

		select {
		case derr := <-delErr:
			t.Fatalf("Delete returned before Create released allocLock: err=%v", derr)
		case <-time.After(40 * time.Millisecond):
		}

		unblock()
		require.NoError(t, <-createDone)
		require.NoError(t, <-delErr)
		dres := <-delDone
		assert.Equal(t, StateAbsent, dres.State)
		assert.True(t, dres.Released)
		used, _, rel := mgr.CapacitySnapshot()
		assert.Zero(t, used)
		assert.Equal(t, 1, rel)
	})
}

func TestManagementOnly_DefensiveClaimAndSlotGuards(t *testing.T) {
	ctx := context.Background()

	// Defense-in-depth: in normal flow Delete waits on pend.ready so the slot
	// owner cannot change while pend is registered. This test exercises the
	// owner guard in the refusal branch directly to ensure a refusal never
	// aborts a replacement owner's slot.
	t.Run("owner_replacement_prevents_refusal_abort", func(t *testing.T) {
		mp := newFakeManagementProvider()
		entered := make(chan struct{})
		release := make(chan struct{})
		var enterOnce sync.Once
		mp.onCreate = func(ManagementCreateRequest) {
			enterOnce.Do(func() {
				close(entered)
				<-release
			})
		}
		mp.createErr = fmt.Errorf("%w: refused before start", ErrCreateRefusedBeforeStart)

		mgr, ep, key := newTestMgmtManager(mp, 1)
		_, err := ep.Execute(ctx, signCmd(key, ManagementCommand{Verb: VerbInventory}))
		require.NoError(t, err)

		spec := CreateSpec{
			OperationID: "op-1", AllocationID: "alloc-1", Incarnation: 1,
			ProjectID: "proj-1", DesktopID: "desk-1", Name: "d1", Revision: 1,
		}
		errCh := make(chan error, 1)
		go func() {
			_, cerr := mgr.Create(ctx, spec)
			errCh <- cerr
		}()
		<-entered

		// Simulate a newer slot owner while pend is still in flight.
		mgr.mu.Lock()
		mgr.slots["alloc-1"].owner = 888888
		mgr.mu.Unlock()
		close(release)

		err = <-errCh
		require.ErrorIs(t, err, ErrProviderUnconfirmed)
		assert.NotErrorIs(t, err, ErrCreateRefusedBeforeStart)
		mgr.mu.Lock()
		s := mgr.slots["alloc-1"]
		mgr.mu.Unlock()
		require.NotNil(t, s, "newer owner's slot must not be aborted by stale refusal")
		assert.Equal(t, uint64(888888), s.owner)
	})

	// Defense-in-depth: normal bindSlotInstanceLocked sets s.instanceID whenever
	// an instance is learned, so prev.instanceID is only consulted if a prior
	// quarantine record carries an instance ID while the slot is unbound.
	t.Run("quarantine_preserves_prior_instance_id_when_slot_unbound", func(t *testing.T) {
		mp := newFakeManagementProvider()
		mgr, _, _ := newTestMgmtManager(mp, 1)

		spec := CreateSpec{
			OperationID: "op-1", AllocationID: "alloc-1", Incarnation: 1,
			ProjectID: "proj-1", DesktopID: "desk-1", Name: "d1", Revision: 1,
		}
		mgr.mu.Lock()
		slot := mgr.reserveSlotLocked("alloc-1", "proj-1", "desk-1", 1, slotPending)
		slot.operationID = "op-1"
		pend := &pendingAllocation{ready: make(chan struct{}), spec: spec, owner: slot.owner}
		mgr.pending["desk-1"] = pend
		mgr.pendingByAlloc["alloc-1"] = pend
		mgr.quarantined["alloc-1"] = &quarantinedAllocation{
			operationID: "op-1",
			instanceID:  "prior-inst-1",
			reason:      ReasonInspectUnconfirmed,
		}
		c := &claim{spec: spec, pend: pend}
		mgr.failUncertainManagementCreateLocked(c, "", ReasonInspectUnconfirmed, ErrProviderUnconfirmed)
		q := mgr.quarantined["alloc-1"]
		mgr.mu.Unlock()

		require.NotNil(t, q)
		assert.Equal(t, "prior-inst-1", q.instanceID)
	})

	// Defense-in-depth: m.ops and m.allocOps normally align with held.operationID.
	// Verify that a mismatched held.operationID on the slot prevents slot reuse
	// and fails closed with ErrOperationMismatch.
	t.Run("slot_reuse_requires_matching_operation_id", func(t *testing.T) {
		mp := newFakeManagementProvider()
		mgr, ep, key := newTestMgmtManager(mp, 1)
		_, err := ep.Execute(ctx, signCmd(key, ManagementCommand{Verb: VerbInventory}))
		require.NoError(t, err)

		spec := CreateSpec{
			OperationID: "op-1", AllocationID: "alloc-1", Incarnation: 1,
			ProjectID: "proj-1", DesktopID: "desk-1", Name: "d1", Revision: 1,
		}
		mgr.mu.Lock()
		slot := mgr.reserveSlotLocked("alloc-1", "proj-1", "desk-1", 1, slotQuarantine)
		slot.operationID = "op-other"
		mgr.ops["op-1"] = &opRecord{spec: spec}
		mgr.mu.Unlock()

		_, err = mgr.Create(ctx, spec)
		require.ErrorIs(t, err, ErrOperationMismatch)
		mp.mu.Lock()
		assert.Zero(t, mp.createCalls)
		mp.mu.Unlock()
	})
}
