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

package brokerbudget

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/desktop/budget"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/brokersettings"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
)

// brokerC has charges in some tests but never a Runtime Broker row.
const brokerC = "0c0c0c0c-0c0c-4c0c-8c0c-0c0c0c0c0c0c"

func (e *env) createProject() string {
	e.t.Helper()
	id := uuid.NewString()
	require.NoError(e.t, e.st.CreateProject(context.Background(), &store.Project{ID: id, Name: "p-" + id[:8], Slug: "p-" + id[:8]}))
	return id
}

// createDesktop inserts a desktop row pinned to brokerID.
func (e *env) createDesktop(projectID, brokerID, status string, released bool) *store.Desktop {
	e.t.Helper()
	ctx := context.Background()
	d := &store.Desktop{
		ID: uuid.NewString(), ProjectID: projectID, Name: "d-" + uuid.NewString()[:8], Status: status,
		BrokerID: brokerID, TargetID: "linux:" + brokerID, AllocationID: uuid.NewString(), CreatedByID: "owner",
	}
	require.NoError(e.t, e.st.CreateDesktop(ctx, d))
	if released {
		_, newly, err := e.st.MarkDesktopCapacityReleased(ctx, d.ID)
		require.NoError(e.t, err)
		require.True(e.t, newly)
		d.CapacityReleased = true
	}
	return d
}

// createAgent inserts an agent row on brokerID in phase.
func (e *env) createAgent(projectID, brokerID, phase string) *store.Agent {
	e.t.Helper()
	a := &store.Agent{
		ID: uuid.NewString(), Slug: "a-" + uuid.NewString()[:8], Template: "default", ProjectID: projectID,
		Phase: phase, RuntimeBrokerID: brokerID,
	}
	a.Name = "Agent " + a.Slug
	require.NoError(e.t, e.st.CreateAgent(context.Background(), a))
	return a
}

// insertCharge writes raw ledger rows for key on brokerID; a zero amount
// skips that dimension (a partial pair).
func (e *env) insertCharge(brokerID, key string, cpu, mem int64) {
	e.t.Helper()
	ctx := context.Background()
	defs, err := loadDefinitions(ctx, e.st)
	require.NoError(e.t, err)
	if cpu > 0 {
		_, err = insertRow(ctx, e.st, defs.cpu.ID, brokerID, key, cpu)
		require.NoError(e.t, err)
	}
	if mem > 0 {
		_, err = insertRow(ctx, e.st, defs.mem.ID, brokerID, key, mem)
		require.NoError(e.t, err)
	}
}

// charge returns key's active charge on brokerID, or the zero Charge.
func (e *env) charge(brokerID, key string) budget.Charge {
	e.t.Helper()
	ctx := context.Background()
	defs, err := loadDefinitions(ctx, e.st)
	require.NoError(e.t, err)
	var c budget.Charge
	for _, def := range []*store.LimitDefinition{defs.cpu, defs.mem} {
		rows, err := e.st.ListActiveReservations(ctx, def.ID, store.QuotaScopeBroker, brokerID)
		require.NoError(e.t, err)
		for _, r := range rows {
			if r.ResourceID != key {
				continue
			}
			if def.ID == defs.cpu.ID {
				c.CPUMillis += r.Reserved
			} else {
				c.MemoryMiB += r.Reserved
			}
		}
	}
	return c
}

func mustKey(t *testing.T, kind budget.WorkloadKind, id string) string {
	t.Helper()
	k, err := budget.ResourceKey(kind, id)
	require.NoError(t, err)
	return k
}

func TestReconcile_StaleDesktopChargesReleasedOnce(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	// Charges whose desktops never got a row: the crash window between the
	// charge and the desktop insert, across a restart.
	for _, id := range []string{"d1", "d2"} {
		_, err := e.ledger.Admit(ctx, desktopReq(id))
		require.NoError(t, err)
	}
	require.Equal(t, 4, e.activeRows(brokerA))

	// Young charges may belong to an admission still inserting its row
	// (on this or another hub replica): kept.
	rep, err := e.ledger.ReconcileBroker(ctx, brokerA)
	require.NoError(t, err)
	assert.Equal(t, ReconcileReport{BrokerID: brokerA, Pending: 2}, rep)
	assert.Equal(t, 4, e.activeRows(brokerA))

	e.advance(PendingGrace)
	rep, err = e.ledger.ReconcileBroker(ctx, brokerA)
	require.NoError(t, err)
	assert.Equal(t, ReconcileReport{BrokerID: brokerA, Released: 2}, rep)
	assert.Zero(t, e.activeRows(brokerA))
	assert.Zero(t, e.usage(brokerA).Pool)

	// A second pass after a clean one changes nothing: released once.
	rep, err = e.ledger.ReconcileBroker(ctx, brokerA)
	require.NoError(t, err)
	assert.Equal(t, ReconcileReport{BrokerID: brokerA}, rep)
	assert.Zero(t, e.ledger.heldBrokerLocks())
}

func TestReconcile_DesktopsKeptChargedRepairedReleased(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	proj := e.createProject()
	kept := e.createDesktop(proj, brokerA, store.DesktopStatusRunning, false)
	_, err := e.ledger.Admit(ctx, AdmitRequest{BrokerID: brokerA, Kind: budget.KindDesktop, ResourceID: kept.ID,
		Request: budget.Request{CPUMillis: 1500, MemoryMiB: 2048}})
	require.NoError(t, err)
	uncharged := e.createDesktop(proj, brokerA, store.DesktopStatusProvisioning, false)
	partial := e.createDesktop(proj, brokerA, store.DesktopStatusPaused, false)
	e.insertCharge(brokerA, mustKey(t, budget.KindDesktop, partial.ID), 1000, 0)
	deleting := e.createDesktop(proj, brokerA, store.DesktopStatusDeleting, false)
	e.insertCharge(brokerA, mustKey(t, budget.KindDesktop, deleting.ID), 1000, 2048)
	released := e.createDesktop(proj, brokerA, store.DesktopStatusDeleting, true)
	e.insertCharge(brokerA, mustKey(t, budget.KindDesktop, released.ID), 1000, 2048)
	moved := e.createDesktop(proj, brokerB, store.DesktopStatusRunning, false)
	e.insertCharge(brokerA, mustKey(t, budget.KindDesktop, moved.ID), 1000, 2048)
	e.insertCharge(brokerA, mustKey(t, budget.KindDesktop, "gone"), 1000, 2048)
	e.insertCharge(brokerA, "mystery:row", 7, 7)

	// Rows that exist are definitive at any age; only "gone" has no row
	// and waits out the grace.
	rep, err := e.ledger.ReconcileBroker(ctx, brokerA)
	require.NoError(t, err)
	assert.Equal(t, ReconcileReport{BrokerID: brokerA, Kept: 2, Pending: 1, Released: 2, Charged: 1, Repaired: 1, Unknown: 1}, rep)
	assert.Equal(t, budget.Charge{CPUMillis: 1000, MemoryMiB: 2048}, e.charge(brokerA, mustKey(t, budget.KindDesktop, "gone")))
	e.advance(PendingGrace)
	rep, err = e.ledger.ReconcileBroker(ctx, brokerA)
	require.NoError(t, err)
	assert.Equal(t, ReconcileReport{BrokerID: brokerA, Kept: 4, Released: 1, Unknown: 1}, rep)

	deskKey := func(d *store.Desktop) string { return mustKey(t, budget.KindDesktop, d.ID) }
	assert.Equal(t, budget.Charge{CPUMillis: 1500, MemoryMiB: 2048}, e.charge(brokerA, deskKey(kept)), "kept at its admitted price")
	assert.Equal(t, budget.DefaultDesktopCharge, e.charge(brokerA, deskKey(uncharged)), "charged at the desktop default")
	assert.Equal(t, budget.Charge{CPUMillis: 1000, MemoryMiB: 2048}, e.charge(brokerA, deskKey(partial)), "memory completed at the default")
	assert.Equal(t, budget.Charge{CPUMillis: 1000, MemoryMiB: 2048}, e.charge(brokerA, deskKey(deleting)), "an unconfirmed teardown still holds capacity")
	assert.Zero(t, e.charge(brokerA, deskKey(released)))
	assert.Zero(t, e.charge(brokerA, deskKey(moved)))
	assert.Zero(t, e.charge(brokerA, mustKey(t, budget.KindDesktop, "gone")))
	assert.Equal(t, budget.Charge{CPUMillis: 7, MemoryMiB: 7}, e.charge(brokerA, "mystery:row"), "unknown kind kept")
	u := e.usage(brokerA)
	assert.EqualValues(t, 4, u.Desktops.Count)

	// A desktop whose budget cannot be charged within the ceilings is still
	// recorded: reconciliation never refuses, admission does afterwards.
	e.setBudget(brokerA, &budget.BrokerBudget{AllocatableCPUMillis: 1000, AllocatableMemoryMiB: 2048,
		AgentDefault: budget.Charge{CPUMillis: 500, MemoryMiB: 512}, Desktops: budget.ClassCeiling{MaxCount: 10}})
	rep, err = e.ledger.ReconcileBroker(ctx, brokerA)
	require.NoError(t, err)
	assert.Equal(t, ReconcileReport{BrokerID: brokerA, Kept: 4, Unknown: 1}, rep)
	_, err = e.ledger.Admit(ctx, desktopReq("d-new"))
	var exceeded *ExceededError
	require.ErrorAs(t, err, &exceeded)
	assert.Zero(t, e.ledger.heldBrokerLocks())
}

func TestReconcile_AgentChargesFollowCapacityRules(t *testing.T) {
	var hook func(ctx context.Context, tx store.Store, brokerID string) ([]*store.Agent, error)
	e := newEnv(t, func(c *Config) {
		c.AgentsHoldingCapacity = func(ctx context.Context, tx store.Store, brokerID string) ([]*store.Agent, error) {
			if hook == nil {
				return nil, nil
			}
			return hook(ctx, tx, brokerID)
		}
	})
	ctx := context.Background()
	proj := e.createProject()
	agentKey := func(a *store.Agent) string { return mustKey(t, budget.KindAgent, a.ID) }

	running := e.createAgent(proj, brokerA, "running")
	_, err := e.ledger.Admit(ctx, AdmitRequest{BrokerID: brokerA, Kind: budget.KindAgent, ResourceID: running.ID})
	require.NoError(t, err)
	launching := e.createAgent(proj, brokerA, "provisioning")
	_, err = e.st.BeginLaunch(ctx, launching.ID, store.LaunchKindCreate, time.Minute)
	require.NoError(t, err)
	e.insertCharge(brokerA, agentKey(launching), 1000, 0)
	stopped := e.createAgent(proj, brokerA, "stopped")
	e.insertCharge(brokerA, agentKey(stopped), 1000, 1024)
	moved := e.createAgent(proj, brokerB, "running")
	e.insertCharge(brokerA, agentKey(moved), 1000, 1024)
	e.insertCharge(brokerA, mustKey(t, budget.KindAgent, uuid.NewString()), 1000, 1024)
	uncharged := e.createAgent(proj, brokerA, "running")
	e.advance(PendingGrace)

	// Without the agent hook (this slice), uncharged agents stay with the
	// count-only quota; charged ones follow the capacity rules.
	rep, err := e.ledger.ReconcileBroker(ctx, brokerA)
	require.NoError(t, err)
	assert.Equal(t, ReconcileReport{BrokerID: brokerA, Kept: 1, Repaired: 1, Released: 3}, rep)
	assert.Equal(t, budget.Charge{CPUMillis: 1000, MemoryMiB: 1024}, e.charge(brokerA, agentKey(running)))
	assert.Equal(t, budget.Charge{CPUMillis: 1000, MemoryMiB: 1024}, e.charge(brokerA, agentKey(launching)), "in-flight launch holds capacity")
	assert.Zero(t, e.charge(brokerA, agentKey(stopped)))
	assert.Zero(t, e.charge(brokerA, agentKey(moved)))
	assert.Zero(t, e.charge(brokerA, agentKey(uncharged)))

	// With the hook (the agent-charging slice), live agents without a
	// charge are charged at the agent default.
	hook = func(ctx context.Context, tx store.Store, brokerID string) ([]*store.Agent, error) {
		var out []*store.Agent
		for _, a := range []*store.Agent{running, launching, uncharged, stopped} {
			got, err := tx.GetAgent(ctx, a.ID)
			if err != nil {
				return nil, err
			}
			if got.RuntimeBrokerID == brokerID && store.AgentHoldsBrokerCapacity(got) {
				out = append(out, got)
			}
		}
		return out, nil
	}
	rep, err = e.ledger.ReconcileBroker(ctx, brokerA)
	require.NoError(t, err)
	assert.Equal(t, ReconcileReport{BrokerID: brokerA, Kept: 2, Charged: 1}, rep)
	assert.Equal(t, budget.Charge{CPUMillis: 1000, MemoryMiB: 1024}, e.charge(brokerA, agentKey(uncharged)))
	assert.EqualValues(t, 3, e.usage(brokerA).Agents.Count)

	// A legacy agent-only broker (no budget) is untouched by the hook: its
	// rows, if any, are released and nothing is charged.
	e.setBudget(brokerB, nil)
	rep, err = e.ledger.ReconcileBroker(ctx, brokerB)
	require.NoError(t, err)
	assert.Equal(t, ReconcileReport{BrokerID: brokerB, NoBudget: true}, rep)
	assert.Zero(t, e.activeRows(brokerB))
}

func TestReconcileAll_NoBudgetAndRetiredBrokersReleased(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	proj := e.createProject()
	live := e.createDesktop(proj, brokerA, store.DesktopStatusRunning, false)
	e.insertCharge(brokerA, mustKey(t, budget.KindDesktop, live.ID), 1000, 2048)
	// brokerB exists but has no shared budget: a legacy broker whose stray
	// rows (from a budget since removed) are released.
	e.insertCharge(brokerB, mustKey(t, budget.KindDesktop, "old"), 1000, 2048)
	// brokerC has rows but no broker row: retired.
	e.setBudget(brokerC, mixedBudget())
	e.insertCharge(brokerC, mustKey(t, budget.KindDesktop, "orphan"), 1000, 2048)
	e.insertCharge(brokerC, mustKey(t, budget.KindAgent, "orphan"), 1000, 1024)
	// Young rows: a retired broker or a broker without a budget releases
	// them regardless of age.

	reports, err := e.ledger.ReconcileAll(ctx)
	require.NoError(t, err)
	byID := map[string]ReconcileReport{}
	for _, r := range reports {
		byID[r.BrokerID] = r
	}
	assert.Len(t, byID, 3)
	assert.Equal(t, ReconcileReport{BrokerID: brokerA, Kept: 1}, byID[brokerA])
	assert.Equal(t, ReconcileReport{BrokerID: brokerB, Released: 1, NoBudget: true}, byID[brokerB])
	assert.Equal(t, ReconcileReport{BrokerID: brokerC, Released: 2, Retired: true}, byID[brokerC])
	assert.Equal(t, 2, e.activeRows(brokerA))
	assert.Zero(t, e.activeRows(brokerB))
	assert.Zero(t, e.activeRows(brokerC))
	assert.True(t, e.ledger.Ready())
	assert.Zero(t, e.ledger.heldBrokerLocks())

	// Rerun: nothing to do, and the retired scope is no longer visited.
	reports, err = e.ledger.ReconcileAll(ctx)
	require.NoError(t, err)
	require.Len(t, reports, 2)
	for _, r := range reports {
		assert.Equal(t, ReconcileReport{BrokerID: r.BrokerID, Kept: r.Kept, NoBudget: r.BrokerID == brokerB}, r)
	}
}

// failListBrokers makes ListRuntimeBrokers fail while armed, so startup
// reconciliation cannot complete.
type failListBrokers struct {
	store.Store
	armed bool
}

func (f *failListBrokers) ListRuntimeBrokers(ctx context.Context, filter store.RuntimeBrokerFilter, opts store.ListOptions) (*store.ListResult[store.RuntimeBroker], error) {
	if f.armed {
		return nil, errors.New("injected broker list failure")
	}
	return f.Store.ListRuntimeBrokers(ctx, filter, opts)
}

func TestAdmit_GatedUntilReconciled(t *testing.T) {
	raw := entadapter.NewCompositeStore(enttest.NewClient(t))
	wrapped := &failListBrokers{Store: raw, armed: true}
	e := newEnv(t, func(c *Config) { c.Store = wrapped })
	e.ledger.ready.Store(false)
	ctx := context.Background()
	// Rows left by a previous process for a desktop that was never inserted.
	e.insertCharge(brokerA, mustKey(t, budget.KindDesktop, "stale"), 1000, 2048)
	e.advance(PendingGrace)
	assert.False(t, e.ledger.Ready())

	// A legacy broker is not gated: agents on a broker without a budget
	// are reported legacy without touching the ledger.
	e.setBudget(brokerB, nil)
	res, err := e.ledger.Admit(ctx, AdmitRequest{BrokerID: brokerB, Kind: budget.KindAgent, ResourceID: "a1"})
	require.NoError(t, err)
	assert.Equal(t, OutcomeLegacy, res.Outcome)
	assert.False(t, e.ledger.Ready())

	// A shared budget refuses until reconciliation has run, and the stale
	// rows still count (nothing is admitted on unreconciled capacity).
	_, err = e.ledger.Admit(ctx, desktopReq("d-new"))
	require.ErrorIs(t, err, ErrReconcilePending)
	assert.Contains(t, err.Error(), "injected broker list failure")
	assert.False(t, e.ledger.Ready())
	assert.Equal(t, 2, e.activeRows(brokerA))

	// Once the store recovers, the next admission reconciles first: the
	// stale rows are released and the desktop admits.
	wrapped.armed = false
	res, err = e.ledger.Admit(ctx, desktopReq("d-new"))
	require.NoError(t, err)
	assert.Equal(t, OutcomeAdmitted, res.Outcome)
	assert.True(t, e.ledger.Ready())
	assert.Zero(t, e.charge(brokerA, mustKey(t, budget.KindDesktop, "stale")))
	assert.EqualValues(t, 1, e.usage(brokerA).Desktops.Count)
	assert.Zero(t, e.ledger.heldBrokerLocks())
}

// settingsEnv is a ledger whose budget and drain come from the broker
// settings document, as the hub wires it.
func settingsEnv(t *testing.T) *env {
	t.Helper()
	return newEnv(t, func(c *Config) {
		c.Budgets = SettingsBudgetResolver(c.Store)
		c.Drain = SettingsDrainChecker()
	})
}

// desktopBudgetSettings is a mixed budget of two default desktops; a mixed
// broker must name its agent default (budget.BrokerBudget.Validate).
func desktopBudgetSettings() *store.BrokerDesktopBudget {
	return &store.BrokerDesktopBudget{
		AllocatableCPUMillis: 2000, AllocatableMemoryMiB: 4096,
		AgentDefaultCPUMillis: 500, AgentDefaultMemoryMiB: 512, MaxDesktops: 10,
	}
}

func TestSettingsResolvers(t *testing.T) {
	e := settingsEnv(t)
	ctx := context.Background()

	// No settings document: no budget, not draining.
	b, err := e.ledger.budgets(ctx, brokerA)
	require.NoError(t, err)
	assert.Nil(t, b)
	draining, err := e.ledger.drain(ctx, e.st, brokerA)
	require.NoError(t, err)
	assert.False(t, draining)
	_, err = e.ledger.Admit(ctx, desktopReq("d1"))
	require.ErrorIs(t, err, ErrCapacityUnknown, "a broker without a configured budget admits no desktop")

	// A document without the desktop keys: the same.
	_, err = e.st.PutBrokerSettings(ctx, brokerA, store.BrokerSettings{}, 0, "test")
	require.NoError(t, err)
	b, err = e.ledger.budgets(ctx, brokerA)
	require.NoError(t, err)
	assert.Nil(t, b)

	rec, err := e.st.PutBrokerSettings(ctx, brokerA, store.BrokerSettings{DesktopBudget: desktopBudgetSettings(), DesktopDrain: true}, 1, "test")
	require.NoError(t, err)
	b, err = e.ledger.budgets(ctx, brokerA)
	require.NoError(t, err)
	assert.Equal(t, brokersettings.DesktopBudgetModel(desktopBudgetSettings()), b)
	draining, err = e.ledger.drain(ctx, e.st, brokerA)
	require.NoError(t, err)
	assert.True(t, draining)
	_, err = e.ledger.Admit(ctx, desktopReq("d1"))
	require.ErrorIs(t, err, ErrBrokerDraining)

	_, err = e.st.PutBrokerSettings(ctx, brokerA, store.BrokerSettings{DesktopBudget: desktopBudgetSettings()}, rec.Revision, "test")
	require.NoError(t, err)
	res, err := e.ledger.Admit(ctx, desktopReq("d1"))
	require.NoError(t, err)
	assert.Equal(t, OutcomeAdmitted, res.Outcome)
	assert.Equal(t, budget.DefaultDesktopCharge, res.Charge)
}

func TestSettings_HeartbeatCannotClearDrainOrFabricateCapacity(t *testing.T) {
	e := settingsEnv(t)
	ctx := context.Background()
	rec, err := e.st.PutBrokerSettings(ctx, brokerA, store.BrokerSettings{DesktopBudget: desktopBudgetSettings(), DesktopDrain: true}, 0, "operator")
	require.NoError(t, err)

	// A heartbeat rewrites the broker row (status, capabilities, health)
	// but never the settings document.
	heartbeat := func() {
		b, err := e.st.GetRuntimeBroker(ctx, brokerA)
		require.NoError(t, err)
		b.Status = store.BrokerStatusOnline
		b.Capabilities = &store.BrokerCapabilities{
			SupportedWorkloads: []string{store.BrokerWorkloadAgents, store.BrokerWorkloadDesktops},
			EnabledWorkloads:   []string{store.BrokerWorkloadAgents, store.BrokerWorkloadDesktops},
			WebPTY:             true,
			AsyncLaunch:        true,
		}
		require.NoError(e.t, e.st.UpdateRuntimeBroker(ctx, b))
	}
	heartbeat()
	_, err = e.ledger.Admit(ctx, desktopReq("d1"))
	require.ErrorIs(t, err, ErrBrokerDraining, "a heartbeat does not clear an operator drain")

	// Drain lifted by the operator; the budget admits two defaults.
	_, err = e.st.PutBrokerSettings(ctx, brokerA, store.BrokerSettings{DesktopBudget: desktopBudgetSettings()}, rec.Revision, "operator")
	require.NoError(t, err)
	for _, id := range []string{"d1", "d2"} {
		_, err = e.ledger.Admit(ctx, desktopReq(id))
		require.NoError(t, err)
	}
	_, err = e.ledger.Admit(ctx, desktopReq("d3"))
	var exceeded *ExceededError
	require.ErrorAs(t, err, &exceeded)

	// A heartbeat during and after reconciliation changes neither the
	// budget nor the charges.
	heartbeat()
	e.advance(PendingGrace)
	rep, err := e.ledger.ReconcileBroker(ctx, brokerA)
	require.NoError(t, err)
	assert.Equal(t, 2, rep.Released, "charges without desktop rows are released regardless of the heartbeat")
	e.insertCharge(brokerA, mustKey(t, budget.KindDesktop, "d1"), 1000, 2048)
	e.insertCharge(brokerA, mustKey(t, budget.KindDesktop, "d2"), 1000, 2048)
	heartbeat()
	_, err = e.ledger.Admit(ctx, desktopReq("d3"))
	require.ErrorAs(t, err, &exceeded, "a heartbeat does not fabricate capacity")
	assert.Equal(t, budget.Charge{CPUMillis: 2000, MemoryMiB: 4096}, e.usage(brokerA).Pool)
}

func TestLimitDefinitions_IncompatibleExistingRowFailsClosed(t *testing.T) {
	st := entadapter.NewCompositeStore(enttest.NewClient(t))
	ctx := context.Background()
	// A pre-existing non-system definition with a budget name.
	_, err := st.CreateLimitDefinition(ctx, &store.LimitDefinition{
		Name: store.LimitBrokerBudgetCPUMillis, ResourceType: "custom", Unit: "count", DefaultValue: 5,
	})
	require.NoError(t, err)
	err = SeedLimitDefinitions(ctx, st)
	require.ErrorIs(t, err, ErrLimitDefinitionIncompatible)
	// Seeding did not adopt or alter the foreign row.
	def, err := st.GetLimitDefinitionByName(ctx, store.LimitBrokerBudgetCPUMillis)
	require.NoError(t, err)
	assert.False(t, def.System)
	assert.Equal(t, "custom", def.ResourceType)

	l, err := New(Config{Store: st, Budgets: func(context.Context, string) (*budget.BrokerBudget, error) { return mixedBudget(), nil }})
	require.NoError(t, err)
	_, err = l.Admit(ctx, desktopReq("d1"))
	require.ErrorIs(t, err, ErrLimitDefinitionIncompatible)
	require.ErrorIs(t, err, ErrReconcilePending, "startup reconciliation cannot complete over the foreign row")
	_, err = l.Release(ctx, brokerA, budget.KindDesktop, "d1")
	require.ErrorIs(t, err, ErrLimitDefinitionIncompatible)
	_, err = l.Usage(ctx, brokerA)
	require.ErrorIs(t, err, ErrLimitDefinitionIncompatible)
	_, err = l.ReconcileAll(ctx)
	require.ErrorIs(t, err, ErrLimitDefinitionIncompatible)
	assert.False(t, l.Ready())
}
