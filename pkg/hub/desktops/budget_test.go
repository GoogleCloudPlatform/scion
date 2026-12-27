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
	"encoding/json"
	"errors"
	"net/http"
	"testing"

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

// newLedger builds a settings-backed ledger over st, reconciled, as the hub
// wires it.
func newLedger(t *testing.T, st store.Store) *brokerbudget.Ledger {
	t.Helper()
	require.NoError(t, brokerbudget.SeedLimitDefinitions(context.Background(), st))
	l, err := brokerbudget.New(brokerbudget.Config{
		Store: st, Budgets: brokerbudget.SettingsBudgetResolver(st), Drain: brokerbudget.SettingsDrainChecker(),
	})
	require.NoError(t, err)
	_, err = l.ReconcileAll(context.Background())
	require.NoError(t, err)
	return l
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
	ledger := newLedger(t, env.st)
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

	// No ledger at all: the same.
	env.deps.setBudget(nil, true)
	env.createDesktopExpect(t, proj.ID, "o1", CreateDesktopRequest{Name: "D", BrokerID: mixed.ID}, http.StatusServiceUnavailable, "desktop_budget_admission_disabled")
}

func TestComponent_Budget_ChargesReleasesAndDuplicateDeleteReleasesOnce(t *testing.T) {
	env := newComponentEnv(t, true)
	ledger := newLedger(t, env.st)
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

func (f *failCreateAdapter) CreateDesktop(ctx context.Context, brokerID, targetID, projectID, desktopID, name string, sessionGen, controlGen int64) (string, error) {
	return "", f.err
}

func TestComponent_Budget_FailureAfterChargeReleasesCharge(t *testing.T) {
	env := newComponentEnv(t, true)
	ledger := newLedger(t, env.st)
	env.deps.setBudget(ledger, true)
	proj := env.seedProject(t, "budget-crash-proj", map[string]string{ProjectExperimentOptInLabel: "true"})
	broker, mgr := env.seedBroker(t, proj.ID, "mixed-broker", []string{"desktops"}, []string{"desktops"}, 10)
	env.putBrokerSettings(t, broker.ID, twoDesktopBudget(), false)
	origStore := env.deps.Store()
	origAdapter := env.deps.BrokerAdapter()

	noLeak := func(t *testing.T, wantReleases int) {
		t.Helper()
		assert.Zero(t, desktopCount(t, ledger, broker.ID), "the charge is handed back")
		used, _, releases := mgr.CapacitySnapshot()
		assert.Zero(t, used, "no broker allocation leaks")
		assert.Equal(t, wantReleases, releases)
		items, err := origStore.ListDesktopsByProject(context.Background(), proj.ID)
		require.NoError(t, err)
		assert.Empty(t, items)
	}

	t.Run("broker create fails after the charge", func(t *testing.T) {
		env.deps.setAdapter(&failCreateAdapter{BrokerAdapter: origAdapter, err: errors.New("injected broker failure")})
		defer env.deps.setAdapter(origAdapter)
		env.createDesktopExpect(t, proj.ID, "o1", CreateDesktopRequest{Name: "D"}, http.StatusBadGateway, "broker_create_failed")
		noLeak(t, 0)
	})
	t.Run("local gate draining after the charge", func(t *testing.T) {
		env.deps.setAdapter(&failCreateAdapter{BrokerAdapter: origAdapter, err: desktop.ErrBrokerDraining})
		defer env.deps.setAdapter(origAdapter)
		env.createDesktopExpect(t, proj.ID, "o1", CreateDesktopRequest{Name: "D"}, http.StatusServiceUnavailable, "broker_draining")
		noLeak(t, 0)
	})
	t.Run("desktop insert fails after the broker allocation", func(t *testing.T) {
		env.deps.setStore(&failCreateDesktopStore{Store: origStore})
		defer env.deps.setStore(origStore)
		env.createDesktopExpect(t, proj.ID, "o1", CreateDesktopRequest{Name: "D"}, http.StatusInternalServerError, "store_error")
		noLeak(t, 1)
	})
	t.Run("owner insert fails after the desktop row", func(t *testing.T) {
		env.deps.setStore(&failParticipantUpsertStore{Store: origStore})
		defer env.deps.setStore(origStore)
		env.createDesktopExpect(t, proj.ID, "o1", CreateDesktopRequest{Name: "D"}, http.StatusInternalServerError, "store_error")
		noLeak(t, 2)
	})

	// The identity is not poisoned and the budget is whole: two admit.
	env.createDesktopExpect(t, proj.ID, "o1", CreateDesktopRequest{Name: "D1"}, http.StatusCreated, "")
	env.createDesktopExpect(t, proj.ID, "o1", CreateDesktopRequest{Name: "D2"}, http.StatusCreated, "")
	env.createDesktopExpect(t, proj.ID, "o1", CreateDesktopRequest{Name: "D3"}, http.StatusConflict, "desktop_budget_exhausted")
}

func TestComponent_Drain_BothOrderingsExplicitPlacementAndHeartbeat(t *testing.T) {
	env := newComponentEnv(t, true)
	ledger := newLedger(t, env.st)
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

// failListBrokersStore makes startup reconciliation fail while armed.
type failListBrokersStore struct {
	store.Store
	armed bool
}

func (f *failListBrokersStore) ListRuntimeBrokers(ctx context.Context, filter store.RuntimeBrokerFilter, opts store.ListOptions) (*store.ListResult[store.RuntimeBroker], error) {
	if f.armed {
		return nil, errors.New("injected broker list failure")
	}
	return f.Store.ListRuntimeBrokers(ctx, filter, opts)
}

func TestComponent_Budget_RestartReconcilesBeforeAdmitting(t *testing.T) {
	env := newComponentEnv(t, true)
	ledger := newLedger(t, env.st)
	env.deps.setBudget(ledger, true)
	proj := env.seedProject(t, "restart-proj", map[string]string{ProjectExperimentOptInLabel: "true"})
	broker, _ := env.seedBroker(t, proj.ID, "mixed-broker", []string{"desktops"}, []string{"desktops"}, 10)
	env.putBrokerSettings(t, broker.ID, twoDesktopBudget(), false)
	ctx := context.Background()

	d1 := env.createDesktopExpect(t, proj.ID, "o1", CreateDesktopRequest{Name: "D1"}, http.StatusCreated, "")
	d2 := env.createDesktopExpect(t, proj.ID, "o1", CreateDesktopRequest{Name: "D2"}, http.StatusCreated, "")
	// The process dies between the capacity release mark and the charge
	// release of d1.
	_, newly, err := env.st.MarkDesktopCapacityReleased(ctx, d1.ID)
	require.NoError(t, err)
	require.True(t, newly)
	assert.EqualValues(t, 2, desktopCount(t, ledger, broker.ID))

	// The next process: its ledger refuses until reconciliation completes.
	flaky := &failListBrokersStore{Store: env.st, armed: true}
	restarted, err := brokerbudget.New(brokerbudget.Config{
		Store: flaky, Budgets: brokerbudget.SettingsBudgetResolver(flaky), Drain: brokerbudget.SettingsDrainChecker(),
	})
	require.NoError(t, err)
	_, err = restarted.ReconcileAll(ctx)
	require.Error(t, err)
	env.deps.setBudget(restarted, true)
	env.createDesktopExpect(t, proj.ID, "o1", CreateDesktopRequest{Name: "D3"}, http.StatusServiceUnavailable, "desktop_budget_reconciling")
	assert.EqualValues(t, 2, desktopCount(t, restarted, broker.ID), "nothing changes while reconciliation cannot run")

	// Reconciliation releases d1's stale charge once; the DELETE retry of
	// d1 then finds nothing more to release, and d3 fits.
	flaky.armed = false
	env.createDesktopExpect(t, proj.ID, "o1", CreateDesktopRequest{Name: "D3"}, http.StatusCreated, "")
	assert.EqualValues(t, 2, desktopCount(t, restarted, broker.ID))
	body := env.deleteDesktopExpect(t, d1.ID, "o1")
	assert.Equal(t, true, body["already_deleted"])
	assert.EqualValues(t, 2, desktopCount(t, restarted, broker.ID))
	env.createDesktopExpect(t, proj.ID, "o1", CreateDesktopRequest{Name: "D4"}, http.StatusConflict, "desktop_budget_exhausted")
	_ = d2
}
