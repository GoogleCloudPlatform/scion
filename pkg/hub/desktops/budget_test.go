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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/desktop"
	"github.com/GoogleCloudPlatform/scion/pkg/desktop/budget"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/brokerbudget"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// twoDesktopBudget admits two default desktops (1000m/2048MiB each).
func twoDesktopBudget() *store.BrokerDesktopBudget {
	return &store.BrokerDesktopBudget{
		AllocatableCPUMillis: 2000, AllocatableMemoryMiB: 4096,
		AgentDefaultCPUMillis: 500, AgentDefaultMemoryMiB: 512, MaxDesktops: 10,
	}
}

// ledgerClock is an adjustable clock for the ledger's PendingGrace
// diagnostic.
type ledgerClock struct{ skew atomic.Int64 }

func (c *ledgerClock) now() time.Time { return time.Now().Add(time.Duration(c.skew.Load())) }

// newLedgerOver builds a settings-backed ledger over st as the hub wires
// it: budget, version and drain from the settings document, absence
// confirmed by the environment's current broker adapter. It runs the
// startup reconciliation pass.
func newLedgerOver(t *testing.T, env *testEnv, st store.Store, clock *ledgerClock) *brokerbudget.Ledger {
	t.Helper()
	require.NoError(t, brokerbudget.SeedLimitDefinitions(context.Background(), st))
	cfg := brokerbudget.Config{
		Store:         st,
		Budgets:       brokerbudget.SettingsBudgetResolver(st),
		BudgetVersion: brokerbudget.SettingsBudgetVersion(st),
		Drain:         brokerbudget.SettingsDrainChecker(),
		AbsenceConfirmer: func(ctx context.Context, brokerID string, kind budget.WorkloadKind, id string) (bool, error) {
			if kind != budget.KindDesktop {
				return false, nil
			}
			reporter, ok := env.deps.BrokerAdapter().(AllocationReporter)
			if !ok {
				return false, nil
			}
			return reporter.DesktopAllocationAbsent(ctx, brokerID, id)
		},
	}
	if clock != nil {
		cfg.Now = clock.now
	}
	l, err := brokerbudget.New(cfg)
	require.NoError(t, err)
	_, err = l.ReconcileAll(context.Background())
	require.NoError(t, err)
	return l
}

// newLedger is newLedgerOver on the environment's store.
func newLedger(t *testing.T, env *testEnv) *brokerbudget.Ledger {
	t.Helper()
	return newLedgerOver(t, env, env.st, nil)
}

// reconcile runs one broker's reconciliation.
func reconcile(t *testing.T, l *brokerbudget.Ledger, brokerID string) brokerbudget.ReconcileReport {
	t.Helper()
	rep, err := l.ReconcileBroker(context.Background(), brokerID)
	require.NoError(t, err)
	return rep
}

// chargedDesktopIDs lists the desktop IDs holding a CPU charge on brokerID.
func chargedDesktopIDs(t *testing.T, st store.Store, brokerID string) []string {
	t.Helper()
	ctx := context.Background()
	def, err := st.GetLimitDefinitionByName(ctx, store.LimitBrokerBudgetCPUMillis)
	require.NoError(t, err)
	rows, err := st.ListActiveReservations(ctx, def.ID, store.QuotaScopeBroker, brokerID)
	require.NoError(t, err)
	var ids []string
	for _, r := range rows {
		if kind, id, ok := budget.ParseResourceKey(r.ResourceID); ok && kind == budget.KindDesktop {
			ids = append(ids, id)
		}
	}
	return ids
}

// putBrokerSettings writes the broker's desktop budget and drain.
func (e *testEnv) putBrokerSettings(t *testing.T, brokerID string, b *store.BrokerDesktopBudget, drain bool) {
	t.Helper()
	ctx := context.Background()
	var rev int64
	if rec, err := e.st.GetBrokerSettings(ctx, brokerID); err == nil {
		rev = rec.Revision
	}
	_, err := e.st.PutBrokerSettings(ctx, brokerID, store.BrokerSettings{DesktopBudget: b, DesktopDrain: drain}, rev, "test")
	require.NoError(t, err)
}

func (e *testEnv) createDesktopExpect(t *testing.T, projectID, principal string, req CreateDesktopRequest, wantStatus int, wantCode string) DesktopResponse {
	t.Helper()
	resp := e.doJSON(t, http.MethodPost, "/api/v1/projects/"+projectID+"/desktops", principal, store.DesktopPrincipalHuman, req)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, wantStatus, resp.StatusCode)
	if wantCode != "" {
		var errBody struct {
			Error apiError `json:"error"`
		}
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&errBody))
		assert.Equal(t, wantCode, errBody.Error.Code)
		return DesktopResponse{}
	}
	var d DesktopResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&d))
	return d
}

func (e *testEnv) deleteDesktopExpect(t *testing.T, id, principal string) map[string]any {
	t.Helper()
	resp := e.doJSON(t, http.MethodDelete, "/api/v1/desktops/"+id, principal, store.DesktopPrincipalHuman, nil)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var body map[string]any
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&body))
	return body
}

func desktopCount(t *testing.T, l *brokerbudget.Ledger, brokerID string) int64 {
	t.Helper()
	u, err := l.Usage(context.Background(), brokerID)
	require.NoError(t, err)
	return u.Desktops.Count
}

func TestComponent_Budget_AdmissionDisabledRefusesBudgetBrokerOnly(t *testing.T) {
	env := newComponentEnv(t, true)
	ledger := newLedger(t, env)
	env.deps.setBudget(ledger, false)
	proj := env.seedProject(t, "budget-off-proj", map[string]string{ProjectExperimentOptInLabel: "true"})
	mixed, _ := env.seedBroker(t, proj.ID, "mixed-broker", []string{"desktops"}, []string{"desktops"}, 2)
	env.putBrokerSettings(t, mixed.ID, twoDesktopBudget(), false)

	// A broker with a shared budget admits nothing until admission is on:
	// its agents are not charged yet, so a desktop charge could not be
	// trusted. Explicit and generic placement alike.
	env.createDesktopExpect(t, proj.ID, "o1", CreateDesktopRequest{Name: "D", BrokerID: mixed.ID}, http.StatusServiceUnavailable, "desktop_budget_admission_disabled")
	env.createDesktopExpect(t, proj.ID, "o1", CreateDesktopRequest{Name: "D"}, http.StatusServiceUnavailable, "desktop_budget_admission_disabled")
	assert.Zero(t, desktopCount(t, ledger, mixed.ID))

	// A broker without one keeps slot-count placement, uncharged.
	legacy, _ := env.seedBroker(t, proj.ID, "legacy-broker", []string{"desktops"}, []string{"desktops"}, 2)
	d := env.createDesktopExpect(t, proj.ID, "o1", CreateDesktopRequest{Name: "D", BrokerID: legacy.ID}, http.StatusCreated, "")
	assert.Equal(t, legacy.ID, d.BrokerID)
	assert.Zero(t, desktopCount(t, ledger, legacy.ID))

	// Admission on without a ledger fails closed for every broker: no
	// slot-count fallback.
	env.deps.setBudget(nil, true)
	env.createDesktopExpect(t, proj.ID, "o1", CreateDesktopRequest{Name: "D", BrokerID: mixed.ID}, http.StatusServiceUnavailable, "desktop_budget_unavailable")
	env.createDesktopExpect(t, proj.ID, "o1", CreateDesktopRequest{Name: "D", BrokerID: legacy.ID}, http.StatusServiceUnavailable, "desktop_budget_unavailable")
	env.createDesktopExpect(t, proj.ID, "o1", CreateDesktopRequest{Name: "D"}, http.StatusServiceUnavailable, "desktop_budget_unavailable")
	used, _, _ := mgrOf(t, env, legacy.ID).CapacitySnapshot()
	assert.Equal(t, 1, used, "only the desktop placed while admission was off")
}

// mgrOf returns the environment's registered manager for brokerID.
func mgrOf(t *testing.T, env *testEnv, brokerID string) *desktop.BrokerDesktopManager {
	t.Helper()
	env.adapter.mu.RLock()
	defer env.adapter.mu.RUnlock()
	mgr, ok := env.adapter.brokers[brokerID]
	require.True(t, ok)
	return mgr
}

func TestComponent_Budget_ChargesReleasesAndDuplicateDeleteReleasesOnce(t *testing.T) {
	env := newComponentEnv(t, true)
	ledger := newLedger(t, env)
	env.deps.setBudget(ledger, true)
	proj := env.seedProject(t, "budget-proj", map[string]string{ProjectExperimentOptInLabel: "true"})
	broker, mgr := env.seedBroker(t, proj.ID, "mixed-broker", []string{"desktops"}, []string{"desktops"}, 10)

	// With admission on, a broker without a budget has unknown capacity.
	env.createDesktopExpect(t, proj.ID, "o1", CreateDesktopRequest{Name: "D"}, http.StatusServiceUnavailable, "desktop_budget_unknown")
	used, _, _ := mgr.CapacitySnapshot()
	assert.Zero(t, used, "no broker allocation without a charge")

	env.putBrokerSettings(t, broker.ID, twoDesktopBudget(), false)
	d1 := env.createDesktopExpect(t, proj.ID, "o1", CreateDesktopRequest{Name: "D1"}, http.StatusCreated, "")
	d2 := env.createDesktopExpect(t, proj.ID, "o1", CreateDesktopRequest{Name: "D2"}, http.StatusCreated, "")
	assert.EqualValues(t, 2, desktopCount(t, ledger, broker.ID))
	// The charge is keyed by the desktop ID.
	u, err := ledger.Usage(context.Background(), broker.ID)
	require.NoError(t, err)
	assert.Equal(t, budget.Charge{CPUMillis: 2000, MemoryMiB: 4096}, u.Pool)

	// The budget, not the slot count (10), refuses the third.
	env.createDesktopExpect(t, proj.ID, "o1", CreateDesktopRequest{Name: "D3"}, http.StatusConflict, "desktop_budget_exhausted")
	used, _, _ = mgr.CapacitySnapshot()
	assert.Equal(t, 2, used, "a refused placement makes no broker allocation")

	// DELETE releases the charge with the capacity; a repeat DELETE is
	// idempotent and releases nothing more.
	body := env.deleteDesktopExpect(t, d1.ID, "o1")
	assert.Equal(t, true, body["capacity_released"])
	assert.EqualValues(t, 1, desktopCount(t, ledger, broker.ID))
	body = env.deleteDesktopExpect(t, d1.ID, "o1")
	assert.Equal(t, true, body["already_deleted"])
	assert.EqualValues(t, 1, desktopCount(t, ledger, broker.ID))
	used, _, releases := mgr.CapacitySnapshot()
	assert.Equal(t, 1, used)
	assert.Equal(t, 1, releases)

	d3 := env.createDesktopExpect(t, proj.ID, "o1", CreateDesktopRequest{Name: "D3"}, http.StatusCreated, "")
	assert.EqualValues(t, 2, desktopCount(t, ledger, broker.ID))
	_ = d2
	_ = d3
}

type failCreateDesktopStore struct {
	store.Store
}

func (f *failCreateDesktopStore) CreateDesktop(ctx context.Context, d *store.Desktop) error {
	return errors.New("injected desktop insert failure")
}

type failCreateAdapter struct {
	BrokerAdapter
	err error
}

func (f *failCreateAdapter) CreateDesktop(ctx context.Context, brokerID, targetID string, spec desktop.CreateSpec) (string, error) {
	return "", f.err
}

// A create that fails after the budget charge hands the charge back whenever
// no allocation can exist, and the durable intent keeps the operation (so the
// same request ID resumes it rather than leaking or double charging).
func TestComponent_Budget_FailureAfterChargeReleasesCharge(t *testing.T) {
	env := newComponentEnv(t, true)
	ledger := newLedger(t, env)
	env.deps.setBudget(ledger, true)
	proj := env.seedProject(t, "budget-crash-proj", map[string]string{ProjectExperimentOptInLabel: "true"})
	broker, mgr := env.seedBroker(t, proj.ID, "mixed-broker", []string{"desktops"}, []string{"desktops"}, 10)
	env.putBrokerSettings(t, broker.ID, twoDesktopBudget(), false)
	origStore := env.deps.Store()
	origAdapter := env.deps.BrokerAdapter()

	noLeak := func(t *testing.T) {
		t.Helper()
		assert.Zero(t, desktopCount(t, ledger, broker.ID), "the charge is handed back")
		used, _, _ := mgr.CapacitySnapshot()
		assert.Zero(t, used, "no broker allocation leaks")
	}

	t.Run("broker refuses before reserving, after the charge", func(t *testing.T) {
		// A typed pre-allocation refusal: no allocation can exist, so
		// the charge is handed back at once. (An untyped create error is
		// an uncertain outcome and keeps the charge: see
		// TestComponent_Budget_UncertainCreateFailureRetainsCharge.)
		env.deps.setAdapter(&failCreateAdapter{BrokerAdapter: origAdapter, err: fmt.Errorf("%w (broker=x)", desktop.ErrDesktopCapacityExhausted)})
		defer env.deps.setAdapter(origAdapter)
		env.createDesktopExpect(t, proj.ID, "o1", CreateDesktopRequest{Name: "D"}, http.StatusConflict, "desktop_capacity_exhausted")
		noLeak(t)
	})
	t.Run("local gate draining after the charge", func(t *testing.T) {
		env.deps.setAdapter(&failCreateAdapter{BrokerAdapter: origAdapter, err: desktop.ErrBrokerDraining})
		defer env.deps.setAdapter(origAdapter)
		env.createDesktopExpect(t, proj.ID, "o1", CreateDesktopRequest{Name: "D"}, http.StatusServiceUnavailable, "broker_draining")
		noLeak(t)
	})
	t.Run("intent insert fails before any charge", func(t *testing.T) {
		env.deps.setStore(&failBeginCreateStore{Store: origStore})
		defer env.deps.setStore(origStore)
		env.createDesktopExpect(t, proj.ID, "o1", CreateDesktopRequest{Name: "D"}, http.StatusInternalServerError, "store_error")
		noLeak(t)
	})

	// The identity is not poisoned and the budget is whole: two admit.
	env.createDesktopExpect(t, proj.ID, "o1", CreateDesktopRequest{Name: "D1"}, http.StatusCreated, "")
	env.createDesktopExpect(t, proj.ID, "o1", CreateDesktopRequest{Name: "D2"}, http.StatusCreated, "")
	env.createDesktopExpect(t, proj.ID, "o1", CreateDesktopRequest{Name: "D3"}, http.StatusConflict, "desktop_budget_exhausted")
}

func TestComponent_Drain_BothOrderingsExplicitPlacementAndHeartbeat(t *testing.T) {
	env := newComponentEnv(t, true)
	ledger := newLedger(t, env)
	env.deps.setBudget(ledger, true)
	proj := env.seedProject(t, "drain-proj", map[string]string{ProjectExperimentOptInLabel: "true"})
	broker, mgr := env.seedBroker(t, proj.ID, "mixed-broker", []string{"desktops"}, []string{"desktops"}, 10)
	ctx := context.Background()

	// Reserve, then drain: the existing desktop keeps working, new
	// placement is refused, explicit broker_id included.
	env.putBrokerSettings(t, broker.ID, twoDesktopBudget(), false)
	d1 := env.createDesktopExpect(t, proj.ID, "o1", CreateDesktopRequest{Name: "D1"}, http.StatusCreated, "")
	env.putBrokerSettings(t, broker.ID, twoDesktopBudget(), true)
	env.createDesktopExpect(t, proj.ID, "o1", CreateDesktopRequest{Name: "D2"}, http.StatusServiceUnavailable, "broker_draining")
	env.createDesktopExpect(t, proj.ID, "o1", CreateDesktopRequest{Name: "D2", BrokerID: broker.ID}, http.StatusServiceUnavailable, "broker_draining")
	assert.True(t, mgr.Draining(), "the persisted drain is pushed to the local gate")
	assert.EqualValues(t, 1, desktopCount(t, ledger, broker.ID), "a refused placement leaves no charge")
	got := env.getDesktop(t, d1.ID, "o1")
	assert.Equal(t, d1.ID, got.ID)

	// A heartbeat rewrites the broker row, not the settings document.
	b, err := env.st.GetRuntimeBroker(ctx, broker.ID)
	require.NoError(t, err)
	b.Capabilities = &store.BrokerCapabilities{SupportedWorkloads: []string{"desktops", "agents"}, EnabledWorkloads: []string{"desktops", "agents"}, WebPTY: true}
	require.NoError(t, env.st.UpdateRuntimeBroker(ctx, b))
	env.createDesktopExpect(t, proj.ID, "o1", CreateDesktopRequest{Name: "D2"}, http.StatusServiceUnavailable, "broker_draining")

	// The existing desktop can still be deleted while draining, and its
	// charge goes back.
	body := env.deleteDesktopExpect(t, d1.ID, "o1")
	assert.Equal(t, true, body["capacity_released"])
	assert.Zero(t, desktopCount(t, ledger, broker.ID))

	// Drain lifted by the operator (the settings handler pushes the gate).
	env.putBrokerSettings(t, broker.ID, twoDesktopBudget(), false)
	env.adapter.SetBrokerDraining(broker.ID, false)
	env.createDesktopExpect(t, proj.ID, "o1", CreateDesktopRequest{Name: "D2"}, http.StatusCreated, "")

	// Drain, then reserve on a fresh broker: refused before any charge or
	// allocation.
	other, otherMgr := env.seedBroker(t, proj.ID, "drained-broker", []string{"desktops"}, []string{"desktops"}, 10)
	env.putBrokerSettings(t, other.ID, twoDesktopBudget(), true)
	env.createDesktopExpect(t, proj.ID, "o1", CreateDesktopRequest{Name: "D", BrokerID: other.ID}, http.StatusServiceUnavailable, "broker_draining")
	assert.Zero(t, desktopCount(t, ledger, other.ID))
	used, _, _ := otherMgr.CapacitySnapshot()
	assert.Zero(t, used)
}

// failListDesktopsStore makes a broker's reconciliation fail while armed.
type failListDesktopsStore struct {
	store.Store
	armed *atomic.Bool
}

func (f *failListDesktopsStore) ListDesktopsByBroker(ctx context.Context, brokerID string) ([]*store.Desktop, error) {
	if f.armed.Load() {
		return nil, errors.New("injected desktop list failure")
	}
	return f.Store.ListDesktopsByBroker(ctx, brokerID)
}

func (f *failListDesktopsStore) WithTx(ctx context.Context, fn func(tx store.Store) error) error {
	return f.Store.WithTx(ctx, func(tx store.Store) error { return fn(&failListDesktopsStore{Store: tx, armed: f.armed}) })
}

func TestComponent_Budget_RestartReconcilesBeforeAdmitting(t *testing.T) {
	env := newComponentEnv(t, true)
	ledger := newLedger(t, env)
	env.deps.setBudget(ledger, true)
	proj := env.seedProject(t, "restart-proj", map[string]string{ProjectExperimentOptInLabel: "true"})
	broker, _ := env.seedBroker(t, proj.ID, "mixed-broker", []string{"desktops"}, []string{"desktops"}, 10)
	env.putBrokerSettings(t, broker.ID, twoDesktopBudget(), false)
	ctx := context.Background()

	d1 := env.createDesktopExpect(t, proj.ID, "o1", CreateDesktopRequest{Name: "D1"}, http.StatusCreated, "")
	env.createDesktopExpect(t, proj.ID, "o1", CreateDesktopRequest{Name: "D2"}, http.StatusCreated, "")
	// The process dies between the capacity release mark and the charge
	// release of d1: the row says released, which is definitive.
	_, err := env.st.MarkDesktopDeleting(ctx, d1.ID, time.Now())
	require.NoError(t, err)
	_, newly, err := env.st.MarkDesktopCapacityReleased(ctx, d1.ID)
	require.NoError(t, err)
	require.True(t, newly)
	assert.EqualValues(t, 2, desktopCount(t, ledger, broker.ID))

	// The next process: its ledger refuses the broker until its
	// reconciliation completes.
	var armed atomic.Bool
	armed.Store(true)
	flaky := &failListDesktopsStore{Store: env.st, armed: &armed}
	restarted, err := brokerbudget.New(brokerbudget.Config{
		Store: flaky, Budgets: brokerbudget.SettingsBudgetResolver(flaky), BudgetVersion: brokerbudget.SettingsBudgetVersion(flaky),
		Drain: brokerbudget.SettingsDrainChecker(),
	})
	require.NoError(t, err)
	_, err = restarted.ReconcileAll(ctx)
	require.Error(t, err)
	env.deps.setBudget(restarted, true)
	env.createDesktopExpect(t, proj.ID, "o1", CreateDesktopRequest{Name: "D3"}, http.StatusServiceUnavailable, "desktop_budget_reconciling")
	assert.EqualValues(t, 2, desktopCount(t, restarted, broker.ID), "nothing changes while reconciliation cannot run")

	// Reconciliation releases d1's stale charge once; the DELETE retry of
	// d1 then finds nothing more to release, and d3 fits.
	armed.Store(false)
	env.createDesktopExpect(t, proj.ID, "o1", CreateDesktopRequest{Name: "D3"}, http.StatusCreated, "")
	assert.EqualValues(t, 2, desktopCount(t, restarted, broker.ID))
	body := env.deleteDesktopExpect(t, d1.ID, "o1")
	assert.Equal(t, true, body["already_deleted"])
	assert.EqualValues(t, 2, desktopCount(t, restarted, broker.ID))
	env.createDesktopExpect(t, proj.ID, "o1", CreateDesktopRequest{Name: "D4"}, http.StatusConflict, "desktop_budget_exhausted")
}

// failDeleteAdapter fails DeleteDesktop while armed.
type failDeleteAdapter struct {
	BrokerAdapter
	armed atomic.Bool
}

func (f *failDeleteAdapter) DeleteDesktop(ctx context.Context, brokerID, allocationID string) (bool, error) {
	if f.armed.Load() {
		return false, errors.New("injected teardown failure")
	}
	return f.BrokerAdapter.DeleteDesktop(ctx, brokerID, allocationID)
}

func TestComponent_Budget_AgedRowlessLiveAllocationStaysCharged(t *testing.T) {
	env := newComponentEnv(t, true)
	clock := &ledgerClock{}
	ledger := newLedgerOver(t, env, env.st, clock)
	env.deps.setBudget(ledger, true)
	proj := env.seedProject(t, "aged-proj", map[string]string{ProjectExperimentOptInLabel: "true"})
	broker, mgr := env.seedBroker(t, proj.ID, "mixed-broker", []string{"desktops"}, []string{"desktops"}, 10)
	env.putBrokerSettings(t, broker.ID, twoDesktopBudget(), false)
	ctx := context.Background()

	// A previous process charged and allocated this desktop and died
	// before inserting its row.
	const orphanID = "11111111-2222-4333-8444-555555555555"
	_, err := ledger.Admit(ctx, brokerbudget.AdmitRequest{BrokerID: broker.ID, Kind: budget.KindDesktop, ResourceID: orphanID})
	require.NoError(t, err)
	alloc, err := mgr.ReserveAndCreate(ctx, proj.ID, orphanID, "orphan", 1, 1)
	require.NoError(t, err)

	// Restart, long after: the charge is older than PendingGrace, the
	// allocation is live, and nothing releases it.
	clock.skew.Store(int64(3 * brokerbudget.PendingGrace))
	restarted := newLedgerOver(t, env, env.st, clock)
	env.deps.setBudget(restarted, true)
	rep := reconcile(t, restarted, broker.ID)
	assert.Equal(t, 1, rep.Unresolved)
	assert.Zero(t, rep.Released)
	assert.EqualValues(t, 1, desktopCount(t, restarted, broker.ID))
	env.createDesktopExpect(t, proj.ID, "o1", CreateDesktopRequest{Name: "D1"}, http.StatusCreated, "")
	env.createDesktopExpect(t, proj.ID, "o1", CreateDesktopRequest{Name: "D2"}, http.StatusConflict, "desktop_budget_exhausted")

	// Confirmed orphan cleanup: once the broker no longer holds the
	// allocation, one reconciliation releases the charge, and only one.
	released, err := mgr.DeleteAllocation(alloc.AllocationID)
	require.NoError(t, err)
	require.True(t, released)
	rep = reconcile(t, restarted, broker.ID)
	assert.Equal(t, 1, rep.Released)
	rep = reconcile(t, restarted, broker.ID)
	assert.Zero(t, rep.Released)
	assert.EqualValues(t, 1, desktopCount(t, restarted, broker.ID))
	env.createDesktopExpect(t, proj.ID, "o1", CreateDesktopRequest{Name: "D2"}, http.StatusCreated, "")
}

func TestComponent_Budget_RemovalRestartReaddPreservesCharges(t *testing.T) {
	env := newComponentEnv(t, true)
	ledger := newLedger(t, env)
	env.deps.setBudget(ledger, true)
	proj := env.seedProject(t, "readd-proj", map[string]string{ProjectExperimentOptInLabel: "true"})
	broker, _ := env.seedBroker(t, proj.ID, "mixed-broker", []string{"desktops"}, []string{"desktops"}, 10)
	env.putBrokerSettings(t, broker.ID, twoDesktopBudget(), false)

	d1 := env.createDesktopExpect(t, proj.ID, "o1", CreateDesktopRequest{Name: "D1"}, http.StatusCreated, "")
	env.createDesktopExpect(t, proj.ID, "o1", CreateDesktopRequest{Name: "D2"}, http.StatusCreated, "")

	// Budget removed: nothing admits, the charges stay.
	env.putBrokerSettings(t, broker.ID, nil, false)
	env.createDesktopExpect(t, proj.ID, "o1", CreateDesktopRequest{Name: "D3"}, http.StatusServiceUnavailable, "desktop_budget_unknown")
	rep := reconcile(t, ledger, broker.ID)
	assert.True(t, rep.NoBudget)
	assert.Equal(t, 2, rep.Kept)
	assert.EqualValues(t, 2, desktopCount(t, ledger, broker.ID))

	// Restart, then the budget comes back: the first admission reconciles
	// under the re-added budget and finds it already full.
	restarted := newLedger(t, env)
	env.deps.setBudget(restarted, true)
	env.putBrokerSettings(t, broker.ID, twoDesktopBudget(), false)
	env.createDesktopExpect(t, proj.ID, "o1", CreateDesktopRequest{Name: "D3"}, http.StatusConflict, "desktop_budget_exhausted")
	assert.EqualValues(t, 2, desktopCount(t, restarted, broker.ID))
	env.deleteDesktopExpect(t, d1.ID, "o1")
	env.createDesktopExpect(t, proj.ID, "o1", CreateDesktopRequest{Name: "D3"}, http.StatusCreated, "")
}

func TestComponent_Budget_FirstBudgetAddAndFlagOnChargeExistingDesktops(t *testing.T) {
	env := newComponentEnv(t, true)
	ledger := newLedger(t, env)
	env.deps.setBudget(ledger, false)
	proj := env.seedProject(t, "first-add-proj", map[string]string{ProjectExperimentOptInLabel: "true"})
	broker, mgr := env.seedBroker(t, proj.ID, "legacy-broker", []string{"desktops"}, []string{"desktops"}, 10)

	// Admission off, no budget: two desktops by slot count, uncharged.
	d1 := env.createDesktopExpect(t, proj.ID, "o1", CreateDesktopRequest{Name: "D1"}, http.StatusCreated, "")
	env.createDesktopExpect(t, proj.ID, "o1", CreateDesktopRequest{Name: "D2"}, http.StatusCreated, "")
	assert.Zero(t, desktopCount(t, ledger, broker.ID))

	// A budget appears while admission is still off: the broker refuses.
	env.putBrokerSettings(t, broker.ID, twoDesktopBudget(), false)
	env.createDesktopExpect(t, proj.ID, "o1", CreateDesktopRequest{Name: "D3"}, http.StatusServiceUnavailable, "desktop_budget_admission_disabled")
	assert.Zero(t, desktopCount(t, ledger, broker.ID))

	// Admission turned on: the first placement reconciles the broker,
	// charging the two live desktops before deciding, and the budget of
	// two is full. Nothing was oversubscribed.
	env.deps.setBudget(ledger, true)
	env.createDesktopExpect(t, proj.ID, "o1", CreateDesktopRequest{Name: "D3"}, http.StatusConflict, "desktop_budget_exhausted")
	assert.EqualValues(t, 2, desktopCount(t, ledger, broker.ID))
	used, _, _ := mgr.CapacitySnapshot()
	assert.Equal(t, 2, used)
	env.deleteDesktopExpect(t, d1.ID, "o1")
	env.createDesktopExpect(t, proj.ID, "o1", CreateDesktopRequest{Name: "D3"}, http.StatusCreated, "")
	assert.EqualValues(t, 2, desktopCount(t, ledger, broker.ID))
}

// orderedBrokers seeds two desktop brokers for projectID and returns them
// in generic placement order (GetProjectProviders), first candidate first.
func orderedBrokers(t *testing.T, env *testEnv, projectID, nameA, nameB string) (first, second *store.RuntimeBroker) {
	t.Helper()
	a, _ := env.seedBroker(t, projectID, nameA, []string{"desktops"}, []string{"desktops"}, 10)
	b, _ := env.seedBroker(t, projectID, nameB, []string{"desktops"}, []string{"desktops"}, 10)
	providers, err := env.st.GetProjectProviders(context.Background(), projectID)
	require.NoError(t, err)
	require.Len(t, providers, 2)
	if providers[0].BrokerID == a.ID {
		return a, b
	}
	require.Equal(t, b.ID, providers[0].BrokerID)
	return b, a
}

func TestComponent_Budget_AutoPlacementSkipsDrainedAndUnconfigured(t *testing.T) {
	env := newComponentEnv(t, true)
	ledger := newLedger(t, env)
	env.deps.setBudget(ledger, true)

	t.Run("drained first candidate", func(t *testing.T) {
		proj := env.seedProject(t, "auto-drain-proj", map[string]string{ProjectExperimentOptInLabel: "true"})
		// Roles follow the candidate order so the refusing broker is the
		// first candidate.
		drained, configured := orderedBrokers(t, env, proj.ID, "drained", "configured")
		drainedMgr := mgrOf(t, env, drained.ID)
		env.putBrokerSettings(t, drained.ID, twoDesktopBudget(), true)
		env.putBrokerSettings(t, configured.ID, twoDesktopBudget(), false)

		d := env.createDesktopExpect(t, proj.ID, "o1", CreateDesktopRequest{Name: "D"}, http.StatusCreated, "")
		assert.Equal(t, configured.ID, d.BrokerID)
		used, _, _ := drainedMgr.CapacitySnapshot()
		assert.Zero(t, used)
		assert.Zero(t, desktopCount(t, ledger, drained.ID))
		env.createDesktopExpect(t, proj.ID, "o1", CreateDesktopRequest{Name: "D", BrokerID: drained.ID}, http.StatusServiceUnavailable, "broker_draining")
	})
	t.Run("unconfigured first candidate", func(t *testing.T) {
		proj := env.seedProject(t, "auto-unconf-proj", map[string]string{ProjectExperimentOptInLabel: "true"})
		unconfigured, configured := orderedBrokers(t, env, proj.ID, "unconfigured", "configured-2")
		unconfMgr := mgrOf(t, env, unconfigured.ID)
		env.putBrokerSettings(t, configured.ID, twoDesktopBudget(), false)

		d := env.createDesktopExpect(t, proj.ID, "o1", CreateDesktopRequest{Name: "D"}, http.StatusCreated, "")
		assert.Equal(t, configured.ID, d.BrokerID)
		used, _, _ := unconfMgr.CapacitySnapshot()
		assert.Zero(t, used)
		env.createDesktopExpect(t, proj.ID, "o1", CreateDesktopRequest{Name: "D", BrokerID: unconfigured.ID}, http.StatusServiceUnavailable, "desktop_budget_unknown")
	})
	t.Run("no admitting candidate reports the first refusal", func(t *testing.T) {
		proj := env.seedProject(t, "auto-none-proj", map[string]string{ProjectExperimentOptInLabel: "true"})
		drained, _ := env.seedBroker(t, proj.ID, "drained-only", []string{"desktops"}, []string{"desktops"}, 10)
		env.putBrokerSettings(t, drained.ID, twoDesktopBudget(), true)
		env.createDesktopExpect(t, proj.ID, "o1", CreateDesktopRequest{Name: "D"}, http.StatusServiceUnavailable, "broker_draining")
	})
}

// TestComponent_Budget_PreRegistrationWindowKeepsInFlightCharge pins the
// window between a desktop's durable charge and its broker allocation
// (ptone/scion#13027): request A is paused there while reconciliation runs
// and request B competes for the last capacity. A's charge must survive
// (the broker does not know A yet, but A is in flight), B must be refused,
// and A must complete without oversubscribing the budget of two.
func TestComponent_Budget_PreRegistrationWindowKeepsInFlightCharge(t *testing.T) {
	env := newComponentEnv(t, true)
	ledger := newLedger(t, env)
	env.deps.setBudget(ledger, true)
	proj := env.seedProject(t, "window-proj", map[string]string{ProjectExperimentOptInLabel: "true"})
	broker, mgr := env.seedBroker(t, proj.ID, "mixed-broker", []string{"desktops"}, []string{"desktops"}, 10)
	env.putBrokerSettings(t, broker.ID, twoDesktopBudget(), false)
	env.createDesktopExpect(t, proj.ID, "o1", CreateDesktopRequest{Name: "D1"}, http.StatusCreated, "")

	paused := make(chan string, 1)
	resume := make(chan struct{})
	var resumeOnce sync.Once
	resumeA := func() { resumeOnce.Do(func() { close(resume) }) }
	// A failing assertion must not leave A parked, or the test server
	// cannot drain on cleanup.
	t.Cleanup(resumeA)
	var pausedOnce atomic.Bool
	env.handler.SetAfterBudgetAdmitHook(func(_, desktopID string) {
		if pausedOnce.CompareAndSwap(false, true) {
			paused <- desktopID
			<-resume
		}
	})
	defer env.handler.SetAfterBudgetAdmitHook(nil)

	// A: charged, then parked before adapter.CreateDesktop.
	aDone := make(chan DesktopResponse, 1)
	go func() {
		aDone <- env.createDesktopExpect(t, proj.ID, "o1", CreateDesktopRequest{Name: "A"}, http.StatusCreated, "")
	}()
	var aID string
	select {
	case aID = <-paused:
	case <-time.After(10 * time.Second):
		t.Fatal("request A never reached the window")
	}
	_, allocated := mgr.GetByDesktopID(aID)
	assert.False(t, allocated, "A has no allocation on the broker yet")
	assert.True(t, mgr.KnowsDesktop(aID), "A's placement intent is registered")
	assert.EqualValues(t, 2, desktopCount(t, ledger, broker.ID))

	// Reconciliation during the window (as after a budget edit): A has no
	// row and the broker does not know it, yet A is in flight, so its
	// charge is kept.
	ledger.InvalidateBroker(broker.ID)
	rep := reconcile(t, ledger, broker.ID)
	assert.Zero(t, rep.Released, "A's in-flight charge must not be released")
	assert.Equal(t, 1, rep.Unresolved)
	assert.EqualValues(t, 2, desktopCount(t, ledger, broker.ID))

	// B competes for the last capacity: the budget is full.
	env.createDesktopExpect(t, proj.ID, "o1", CreateDesktopRequest{Name: "B"}, http.StatusConflict, "desktop_budget_exhausted")

	// A resumes and completes; nothing was dispatched twice.
	resumeA()
	select {
	case a := <-aDone:
		assert.Equal(t, aID, a.ID)
	case <-time.After(10 * time.Second):
		t.Fatal("request A did not complete")
	}
	assert.EqualValues(t, 2, desktopCount(t, ledger, broker.ID))
	used, _, _ := mgr.CapacitySnapshot()
	assert.Equal(t, 2, used, "two live allocations on a budget of two")
	items, err := env.st.ListDesktopsByProject(context.Background(), proj.ID)
	require.NoError(t, err)
	assert.Len(t, items, 2)

	// After A's allocation, the window has closed: a reconciliation sees
	// the live row and keeps the charge the ordinary way.
	rep = reconcile(t, ledger, broker.ID)
	assert.Equal(t, 2, rep.Kept)
	assert.Zero(t, rep.Released+rep.Unresolved)
}

// placementSpyAdapter counts every intent registration and every dispatch
// while keeping the local adapter's optional capabilities (placement
// intent, absence reporting, readiness), so the budgeted create path runs
// exactly as in production.
type placementSpyAdapter struct {
	*LocalBrokerAdapter
	intents atomic.Int64
	creates atomic.Int64
}

func (s *placementSpyAdapter) BeginDesktopPlacement(brokerID, desktopID string) (func(), bool) {
	s.intents.Add(1)
	return s.LocalBrokerAdapter.BeginDesktopPlacement(brokerID, desktopID)
}

func (s *placementSpyAdapter) CreateDesktop(ctx context.Context, brokerID, targetID string, spec desktop.CreateSpec) (string, error) {
	s.creates.Add(1)
	return s.LocalBrokerAdapter.CreateDesktop(ctx, brokerID, targetID, spec)
}

// TestComponent_Budget_UnsupportedTargetRefusedBeforeIntentOrCharge proves,
// with shared-budget admission on, that a broker without an isolated
// provider (a remote broker with no dispatch path, or a co-located broker
// whose manager has none) is refused under explicit and automatic selection,
// across a retry, before any placement intent is registered, any budget
// capacity is charged, anything is dispatched or any desktop row is written.
// No setting or environment variable overrides the refusal.
func TestComponent_Budget_UnsupportedTargetRefusedBeforeIntentOrCharge(t *testing.T) {
	t.Setenv("SCION_DESKTOP_ALLOW_HOST_LAUNCH", "1")
	t.Setenv("SCION_DESKTOPS_HOST_LAUNCH", "true")
	for _, kind := range []string{"remote_broker_no_dispatch_path", "colocated_no_isolated_provider"} {
		for _, selection := range []string{"explicit", "automatic"} {
			t.Run(kind+"/"+selection, func(t *testing.T) {
				env := newComponentEnv(t, true)
				ledger := newLedger(t, env)
				env.deps.setBudget(ledger, true)
				proj := env.seedProject(t, "unsupported-"+uuid.NewString()[:8], map[string]string{ProjectExperimentOptInLabel: "true"})
				broker := env.seedAdvertisingBroker(t, proj.ID, "target")
				var mgr *desktop.BrokerDesktopManager
				if kind == "colocated_no_isolated_provider" {
					mgr = desktop.NewBrokerDesktopManager(desktop.BrokerDesktopConfig{
						BrokerID:           broker.ID,
						TargetID:           "docker:" + broker.ID,
						SupportedWorkloads: []string{"desktops"},
						EnabledWorkloads:   []string{"desktops"},
						MaxDesktops:        2,
					})
					env.adapter.RegisterBroker(broker.ID, mgr)
				}
				env.putBrokerSettings(t, broker.ID, twoDesktopBudget(), false)
				spy := &placementSpyAdapter{LocalBrokerAdapter: env.adapter}
				env.deps.setAdapter(spy)

				req := CreateDesktopRequest{Name: "Refused"}
				if selection == "explicit" {
					req.BrokerID = broker.ID
				}
				for attempt := 0; attempt < 2; attempt++ { // the second attempt is a retry
					env.createDesktopExpect(t, proj.ID, "o1", req, http.StatusUnprocessableEntity, ErrCodeIsolatedProviderRequired)
				}

				assert.Zero(t, spy.intents.Load(), "zero placement intents")
				assert.Zero(t, spy.creates.Load(), "zero broker dispatch")
				assert.Zero(t, desktopCount(t, ledger, broker.ID), "zero budget charge")
				assert.Empty(t, chargedDesktopIDs(t, env.st, broker.ID))
				rows, err := env.st.ListDesktopsByProject(context.Background(), proj.ID)
				require.NoError(t, err)
				assert.Empty(t, rows, "zero desktop rows")
				if mgr != nil {
					used, _, releases := mgr.CapacitySnapshot()
					assert.Zero(t, used, "zero capacity reservation")
					assert.Zero(t, releases)
				}
				rep := reconcile(t, ledger, broker.ID)
				assert.Equal(t, brokerbudget.ReconcileReport{BrokerID: broker.ID}, rep, "nothing to reconcile")
			})
		}
	}
}

// TestComponent_Budget_UncertainCreateFailureRetainsCharge pins the
// retention of uncertain charges: when a create fails without a typed
// pre-allocation refusal and the broker cannot positively confirm that the
// desktop was never allocated (a lost create reply, an unreachable broker),
// the charge stays; reconciliation keeps it unresolved whatever its age; a
// restarted, empty broker manager confirms nothing, so the charge survives
// the restart and still counts against admission. By contrast a failure the
// manager settled itself in its current run (its source failed to start)
// is confirmed absent and released.
func TestComponent_Budget_UncertainCreateFailureRetainsCharge(t *testing.T) {
	ctx := context.Background()
	env := newComponentEnv(t, true)
	clock := &ledgerClock{}
	ledger := newLedgerOver(t, env, env.st, clock)
	env.deps.setBudget(ledger, true)
	proj := env.seedProject(t, "uncertain-proj", map[string]string{ProjectExperimentOptInLabel: "true"})
	broker, mgr := env.seedBroker(t, proj.ID, "mixed-broker", []string{"desktops"}, []string{"desktops"}, 10)
	env.putBrokerSettings(t, broker.ID, twoDesktopBudget(), false)
	origAdapter := env.deps.BrokerAdapter()
	var lastAdmitted atomic.Value
	env.handler.SetAfterBudgetAdmitHook(func(_, desktopID string) { lastAdmitted.Store(desktopID) })
	defer env.handler.SetAfterBudgetAdmitHook(nil)

	// Lost create reply: the adapter errors without a typed refusal and
	// cannot report absence. The charge is retained.
	env.deps.setAdapter(&failCreateAdapter{BrokerAdapter: origAdapter, err: errors.New("injected: create reply lost")})
	env.createDesktopExpect(t, proj.ID, "o1", CreateDesktopRequest{Name: "Lost"}, http.StatusBadGateway, "broker_create_uncertain")
	env.deps.setAdapter(origAdapter)
	lostID, _ := lastAdmitted.Load().(string)
	require.NotEmpty(t, lostID)
	assert.EqualValues(t, 1, desktopCount(t, ledger, broker.ID), "the uncertain charge is retained")
	assert.Equal(t, []string{lostID}, chargedDesktopIDs(t, env.st, broker.ID))
	// The durable intent recorded the attempt before the charge: the row is
	// quarantined with dispatch attempted, not absent.
	lost, err := env.st.GetDesktop(ctx, lostID)
	require.NoError(t, err)
	assert.Equal(t, store.DesktopDispatchAttempted, lost.DispatchState)
	assert.True(t, lost.Quarantined)
	assert.False(t, mgr.KnowsDesktop(lostID))
	assert.False(t, mgr.DesktopSettledAbsent(lostID), "the manager never handled the desktop: unknown, not absent")

	// Unreachable broker: the local adapter's own lookup fails before any
	// dispatch; still an uncertain outcome, still retained.
	env.adapter.SetBrokerUnreachable(broker.ID, true)
	env.createDesktopExpect(t, proj.ID, "o1", CreateDesktopRequest{Name: "Unreachable"}, http.StatusBadGateway, "broker_create_uncertain")
	env.adapter.SetBrokerUnreachable(broker.ID, false)
	unreachableID, _ := lastAdmitted.Load().(string)
	require.NotEqual(t, lostID, unreachableID)
	assert.EqualValues(t, 2, desktopCount(t, ledger, broker.ID), "both uncertain charges are retained")

	// Reconciliation: the quarantined rows still hold capacity and no absence
	// is confirmed: both charges are kept, now and long past PendingGrace.
	rep := reconcile(t, ledger, broker.ID)
	assert.Equal(t, brokerbudget.ReconcileReport{BrokerID: broker.ID, Kept: 2}, rep)
	clock.skew.Store(int64(brokerbudget.PendingGrace + time.Hour))
	rep = reconcile(t, ledger, broker.ID)
	assert.Equal(t, brokerbudget.ReconcileReport{BrokerID: broker.ID, Kept: 2}, rep, "age releases nothing")
	assert.EqualValues(t, 2, desktopCount(t, ledger, broker.ID))

	// Broker restart: an empty manager (new incarnation) replaces the old
	// one and a restarted ledger reconciles at startup and before its
	// first admission. The empty memory confirms no absence: both charges
	// survive and the budget of two is full.
	fresh := desktop.NewBrokerDesktopManager(desktop.BrokerDesktopConfig{
		BrokerID:           broker.ID,
		TargetID:           "linux:" + broker.ID,
		SupportedWorkloads: []string{"desktops"},
		EnabledWorkloads:   []string{"desktops"},
		MaxDesktops:        10,
		SourceFactory: func(ctx context.Context, desktopID, allocationID string) (desktop.CaptureSource, error) {
			return desktop.NewSyntheticCaptureSource(desktop.MakeLiveTestFrame(32, 24, 1, 0x42)), nil
		},
	})
	env.adapter.RegisterBroker(broker.ID, fresh)
	restarted := newLedgerOver(t, env, env.st, clock)
	env.deps.setBudget(restarted, true)
	assert.EqualValues(t, 2, desktopCount(t, restarted, broker.ID), "startup reconciliation released nothing")
	rep = reconcile(t, restarted, broker.ID)
	assert.Equal(t, brokerbudget.ReconcileReport{BrokerID: broker.ID, Kept: 2}, rep)
	assert.False(t, fresh.DesktopSettledAbsent(lostID))
	assert.False(t, fresh.DesktopSettledAbsent(unreachableID))
	env.createDesktopExpect(t, proj.ID, "o1", CreateDesktopRequest{Name: "D"}, http.StatusConflict, "desktop_budget_exhausted")
	for _, id := range []string{lostID, unreachableID} {
		held, gerr := env.st.GetDesktop(ctx, id)
		require.NoError(t, gerr)
		assert.True(t, held.Quarantined, "unresolved rows stay quarantined")
		assert.False(t, held.CapacityReleased)
	}

	// Contrast, on a second broker: a source that fails to start in this
	// incarnation is settled by the manager itself, so the charge is
	// confirmed absent and handed back at once.
	failing := env.seedAdvertisingBroker(t, proj.ID, "failing-source")
	failMgr := desktop.NewBrokerDesktopManager(desktop.BrokerDesktopConfig{
		BrokerID:           failing.ID,
		TargetID:           "linux:" + failing.ID,
		SupportedWorkloads: []string{"desktops"},
		EnabledWorkloads:   []string{"desktops"},
		MaxDesktops:        10,
		SourceFactory: func(ctx context.Context, desktopID, allocationID string) (desktop.CaptureSource, error) {
			return nil, errors.New("injected source start failure")
		},
	})
	env.adapter.RegisterBroker(failing.ID, failMgr)
	env.putBrokerSettings(t, failing.ID, twoDesktopBudget(), false)
	env.createDesktopExpect(t, proj.ID, "o1", CreateDesktopRequest{Name: "Settled", BrokerID: failing.ID}, http.StatusBadGateway, "broker_create_failed")
	settledID, _ := lastAdmitted.Load().(string)
	require.NotEmpty(t, settledID)
	assert.True(t, failMgr.DesktopSettledAbsent(settledID), "the manager settled the desktop itself")
	assert.Zero(t, desktopCount(t, restarted, failing.ID), "a confirmed absence hands the charge back")
	used, _, _ := failMgr.CapacitySnapshot()
	assert.Zero(t, used)
}

// intentProbeAdapter is the local adapter with an injectable CreateDesktop
// failure; unlike failCreateAdapter it embeds the concrete adapter, so the
// handler still sees PlacementIntentController and registers its intent.
type intentProbeAdapter struct {
	*LocalBrokerAdapter
	createErr error
}

func (a *intentProbeAdapter) CreateDesktop(ctx context.Context, brokerID, targetID, projectID, desktopID, name string, sessionGen, controlGen int64) (string, error) {
	if a.createErr != nil {
		return "", a.createErr
	}
	return a.LocalBrokerAdapter.CreateDesktop(ctx, brokerID, targetID, projectID, desktopID, name, sessionGen, controlGen)
}

// TestComponent_Budget_PlacementIntentWithdrawnOnEveryPath verifies the
// handler's placement intent cleanup independently of the live allocation
// and of the ledger charge, across the four outcomes of a placement: success,
// client cancellation after the charge, broker creation failure and desktop
// row insert failure. The intent must be gone once the handler returns in
// every case, while the allocation and the charge follow their own rules
// (kept on success, handed back or kept per the compensation path). Each
// request is served by a handler wrapper that reports when the handler has
// returned, so the assertion is not racing the deferred withdrawal.
func TestComponent_Budget_PlacementIntentWithdrawnOnEveryPath(t *testing.T) {
	env := newComponentEnv(t, true)
	ledger := newLedger(t, env)
	env.deps.setBudget(ledger, true)
	proj := env.seedProject(t, "intent-proj", map[string]string{ProjectExperimentOptInLabel: "true"})
	env.seedUser(t, "o1") // the hand-built server below bypasses the env helpers that seed the caller
	broker, mgr := env.seedBroker(t, proj.ID, "mixed-broker", []string{"desktops"}, []string{"desktops"}, 10)
	env.putBrokerSettings(t, broker.ID, twoDesktopBudget(), false)
	origStore := env.deps.Store()
	localAdapter := env.adapter
	probe := &intentProbeAdapter{LocalBrokerAdapter: localAdapter}
	env.deps.setAdapter(probe)
	defer env.deps.setAdapter(localAdapter)

	// A server whose handler wrapper signals when the handler returned.
	returned := make(chan struct{}, 8)
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/projects/", func(w http.ResponseWriter, r *http.Request) {
		ctx := context.WithValue(r.Context(), callerCtxKey{}, Caller{PrincipalID: "o1", PrincipalKind: store.DesktopPrincipalHuman})
		env.handler.HandleProjectDesktops(w, r.WithContext(ctx), proj.ID)
		returned <- struct{}{}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	var mu sync.Mutex
	var lastID string
	block := make(chan struct{})
	var blockOnce sync.Once
	blocking := false
	env.handler.SetAfterBudgetAdmitHook(func(_, desktopID string) {
		mu.Lock()
		lastID = desktopID
		b := blocking
		mu.Unlock()
		if b {
			<-block
		}
	})
	t.Cleanup(func() { env.handler.SetAfterBudgetAdmitHook(nil) })
	currentID := func() string {
		mu.Lock()
		defer mu.Unlock()
		return lastID
	}
	create := func(ctx context.Context) (int, string, error) {
		body, _ := json.Marshal(CreateDesktopRequest{Name: "D"})
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/api/v1/projects/"+proj.ID+"/desktops", bytes.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return 0, "", err
		}
		defer func() { _ = resp.Body.Close() }()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		code := ""
		if e, ok := out["error"].(map[string]any); ok {
			code, _ = e["code"].(string)
		}
		return resp.StatusCode, code, nil
	}
	waitReturned := func(t *testing.T) {
		t.Helper()
		select {
		case <-returned:
		case <-time.After(10 * time.Second):
			t.Fatal("the handler did not return")
		}
	}
	charged := func(id string) bool {
		for _, c := range chargedDesktopIDs(t, origStore, broker.ID) {
			if c == id {
				return true
			}
		}
		return false
	}

	t.Run("success", func(t *testing.T) {
		status, code, err := create(context.Background())
		require.NoError(t, err)
		waitReturned(t)
		require.Equal(t, http.StatusCreated, status, code)
		id := currentID()
		assert.Zero(t, mgr.PlacementIntents(id), "no intent survives the handler")
		_, ok := mgr.GetByDesktopID(id)
		assert.True(t, ok, "the allocation is live")
		assert.True(t, charged(id), "the charge is held")
		assert.True(t, mgr.KnowsDesktop(id))
	})

	t.Run("cancellation after the charge", func(t *testing.T) {
		mu.Lock()
		blocking = true
		mu.Unlock()
		ctx, cancel := context.WithCancel(context.Background())
		errc := make(chan error, 1)
		go func() {
			_, _, err := create(ctx)
			errc <- err
		}()
		// The handler is parked after its charge with its intent held.
		require.Eventually(t, func() bool { return currentID() != "" && mgr.PlacementIntents(currentID()) == 1 }, 5*time.Second, 10*time.Millisecond)
		id := currentID()
		cancel()
		require.Error(t, <-errc, "the client gave up")
		mu.Lock()
		blocking = false
		mu.Unlock()
		blockOnce.Do(func() { close(block) })
		waitReturned(t)
		assert.Zero(t, mgr.PlacementIntents(id), "the intent is withdrawn when the handler returns, however it ended")
		// The allocation and the charge follow the compensation rules of
		// the path the cancelled request took; the intent is independent
		// of them: whatever is left is a live allocation with its charge,
		// or nothing at all.
		_, live := mgr.GetByDesktopID(id)
		assert.Equal(t, live, charged(id), "charge and allocation agree")
		assert.Equal(t, live, mgr.KnowsDesktop(id), "known only by its allocation")
	})

	t.Run("broker creation failure", func(t *testing.T) {
		probe.createErr = desktop.ErrDesktopCapacityExhausted
		defer func() { probe.createErr = nil }()
		status, code, err := create(context.Background())
		require.NoError(t, err)
		waitReturned(t)
		require.Equal(t, http.StatusConflict, status)
		assert.Equal(t, "desktop_capacity_exhausted", code)
		id := currentID()
		assert.Zero(t, mgr.PlacementIntents(id))
		_, live := mgr.GetByDesktopID(id)
		assert.False(t, live)
		assert.False(t, charged(id), "the charge is handed back")
		assert.False(t, mgr.KnowsDesktop(id))
	})

	t.Run("desktop row insert failure", func(t *testing.T) {
		env.deps.setStore(&failCreateDesktopStore{Store: origStore})
		defer env.deps.setStore(origStore)
		status, code, err := create(context.Background())
		require.NoError(t, err)
		waitReturned(t)
		require.Equal(t, http.StatusInternalServerError, status)
		assert.Equal(t, "store_error", code)
		id := currentID()
		assert.Zero(t, mgr.PlacementIntents(id))
		_, live := mgr.GetByDesktopID(id)
		assert.False(t, live, "the allocation was torn down")
		assert.False(t, charged(id), "the charge is handed back once the teardown is confirmed")
		assert.False(t, mgr.KnowsDesktop(id))
	})
}
