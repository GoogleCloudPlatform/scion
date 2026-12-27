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
	"fmt"
	"sync"
	"sync/atomic"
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
		// Capacity is only ever released for a desktop already deleting.
		_, err := e.st.MarkDesktopDeleting(ctx, d.ID, time.Now())
		require.NoError(e.t, err)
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

func TestReconcile_RowlessChargesStayUntilAbsenceConfirmed(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	// Charges whose desktops never got a row: the crash window between the
	// charge and the desktop insert, across a restart. The broker
	// allocation precedes the row, so a missing row proves nothing.
	for _, id := range []string{"d1", "d2"} {
		_, err := e.ledger.Admit(ctx, desktopReq(id))
		require.NoError(t, err)
	}
	require.Equal(t, 4, e.activeRows(brokerA))

	rep, err := e.ledger.ReconcileBroker(ctx, brokerA)
	require.NoError(t, err)
	assert.Equal(t, ReconcileReport{BrokerID: brokerA, Unresolved: 2}, rep)
	assert.Equal(t, 4, e.activeRows(brokerA))

	// Age is a diagnostic only: well past PendingGrace, still charged.
	e.advance(2 * PendingGrace)
	rep, err = e.ledger.ReconcileBroker(ctx, brokerA)
	require.NoError(t, err)
	assert.Equal(t, ReconcileReport{BrokerID: brokerA, Unresolved: 2}, rep)
	assert.Equal(t, 4, e.activeRows(brokerA))
	assert.Equal(t, budget.Charge{CPUMillis: 2000, MemoryMiB: 4096}, e.usage(brokerA).Pool, "unresolved charges still count against admission")

	// A positively confirmed absence releases, once; the other stays.
	e.confirmAbsent(brokerA, budget.KindDesktop, "d1")
	rep, err = e.ledger.ReconcileBroker(ctx, brokerA)
	require.NoError(t, err)
	assert.Equal(t, ReconcileReport{BrokerID: brokerA, Released: 1, Unresolved: 1}, rep)
	assert.Equal(t, 2, e.activeRows(brokerA))
	rep, err = e.ledger.ReconcileBroker(ctx, brokerA)
	require.NoError(t, err)
	assert.Equal(t, ReconcileReport{BrokerID: brokerA, Unresolved: 1}, rep)
	assert.Zero(t, e.ledger.heldBrokerLocks())

	// Late completion: the row of d2 arrives after reconciliation saw it
	// missing; its charge was never lost and now matches a live desktop.
	proj := e.createProject()
	d := &store.Desktop{ID: "d2", ProjectID: proj, Name: "late", Status: store.DesktopStatusRunning,
		BrokerID: brokerA, TargetID: "linux:" + brokerA, AllocationID: uuid.NewString(), CreatedByID: "owner"}
	require.NoError(t, e.st.CreateDesktop(ctx, d))
	rep, err = e.ledger.ReconcileBroker(ctx, brokerA)
	require.NoError(t, err)
	assert.Equal(t, ReconcileReport{BrokerID: brokerA, Kept: 1}, rep)
}

func TestReconcile_DesktopsKeptChargedRepairedReleased(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	// Reconciled once under this budget, as after startup; the rows below
	// are then what a crashed process could have left behind.
	_, err := e.ledger.ReconcileBroker(ctx, brokerA)
	require.NoError(t, err)
	proj := e.createProject()
	kept := e.createDesktop(proj, brokerA, store.DesktopStatusRunning, false)
	_, err = e.ledger.Admit(ctx, AdmitRequest{BrokerID: brokerA, Kind: budget.KindDesktop, ResourceID: kept.ID,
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
	e.advance(2 * PendingGrace)

	// Rows that exist are definitive; "gone" has no row and is unresolved
	// whatever its age.
	rep, err := e.ledger.ReconcileBroker(ctx, brokerA)
	require.NoError(t, err)
	assert.Equal(t, ReconcileReport{BrokerID: brokerA, Kept: 2, Unresolved: 1, Released: 2, Charged: 1, Repaired: 1, Unknown: 1}, rep)

	deskKey := func(d *store.Desktop) string { return mustKey(t, budget.KindDesktop, d.ID) }
	assert.Equal(t, budget.Charge{CPUMillis: 1500, MemoryMiB: 2048}, e.charge(brokerA, deskKey(kept)), "kept at its admitted price")
	assert.Equal(t, budget.DefaultDesktopCharge, e.charge(brokerA, deskKey(uncharged)), "charged at the desktop default")
	assert.Equal(t, budget.Charge{CPUMillis: 1000, MemoryMiB: 2048}, e.charge(brokerA, deskKey(partial)), "memory completed at the default")
	assert.Equal(t, budget.Charge{CPUMillis: 1000, MemoryMiB: 2048}, e.charge(brokerA, deskKey(deleting)), "an unconfirmed teardown still holds capacity")
	assert.Zero(t, e.charge(brokerA, deskKey(released)))
	assert.Zero(t, e.charge(brokerA, deskKey(moved)))
	assert.Equal(t, budget.Charge{CPUMillis: 1000, MemoryMiB: 2048}, e.charge(brokerA, mustKey(t, budget.KindDesktop, "gone")), "row-less charge kept")
	assert.Equal(t, budget.Charge{CPUMillis: 7, MemoryMiB: 7}, e.charge(brokerA, "mystery:row"), "unknown kind kept")
	assert.EqualValues(t, 5, e.usage(brokerA).Desktops.Count)

	// A second pass changes nothing.
	rep, err = e.ledger.ReconcileBroker(ctx, brokerA)
	require.NoError(t, err)
	assert.Equal(t, ReconcileReport{BrokerID: brokerA, Kept: 4, Unresolved: 1, Unknown: 1}, rep)

	// A budget the charges no longer fit is still recorded in full:
	// reconciliation never refuses, admission does afterwards.
	e.setBudget(brokerA, &budget.BrokerBudget{AllocatableCPUMillis: 1000, AllocatableMemoryMiB: 2048,
		AgentDefault: budget.Charge{CPUMillis: 500, MemoryMiB: 512}, Desktops: budget.ClassCeiling{MaxCount: 10}})
	_, err = e.ledger.Admit(ctx, desktopReq("d-new"))
	var exceeded *ExceededError
	require.ErrorAs(t, err, &exceeded)
	assert.EqualValues(t, 5, e.usage(brokerA).Desktops.Count)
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
	rowless := uuid.NewString()
	e.insertCharge(brokerA, mustKey(t, budget.KindAgent, rowless), 1000, 1024)
	uncharged := e.createAgent(proj, brokerA, "running")
	e.advance(2 * PendingGrace)

	// Without the agent hook (this slice), uncharged agents stay with the
	// count-only quota; charged ones follow the capacity rules; a charge
	// with no agent row stays until its absence is confirmed.
	rep, err := e.ledger.ReconcileBroker(ctx, brokerA)
	require.NoError(t, err)
	assert.Equal(t, ReconcileReport{BrokerID: brokerA, Kept: 1, Repaired: 1, Released: 2, Unresolved: 1}, rep)
	assert.Equal(t, budget.Charge{CPUMillis: 1000, MemoryMiB: 1024}, e.charge(brokerA, agentKey(running)))
	assert.Equal(t, budget.Charge{CPUMillis: 1000, MemoryMiB: 1024}, e.charge(brokerA, agentKey(launching)), "in-flight launch holds capacity")
	assert.Zero(t, e.charge(brokerA, agentKey(stopped)))
	assert.Zero(t, e.charge(brokerA, agentKey(moved)))
	assert.Zero(t, e.charge(brokerA, agentKey(uncharged)))
	assert.Equal(t, budget.Charge{CPUMillis: 1000, MemoryMiB: 1024}, e.charge(brokerA, mustKey(t, budget.KindAgent, rowless)))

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
	assert.Equal(t, ReconcileReport{BrokerID: brokerA, Kept: 2, Charged: 1, Unresolved: 1}, rep)
	assert.Equal(t, budget.Charge{CPUMillis: 1000, MemoryMiB: 1024}, e.charge(brokerA, agentKey(uncharged)))
	assert.EqualValues(t, 4, e.usage(brokerA).Agents.Count)

	// A legacy agent-only broker (no budget) is untouched by the hook:
	// nothing is charged, and a stray half pair of no known price is kept.
	e.setBudget(brokerB, nil)
	e.insertCharge(brokerB, agentKey(moved), 1000, 0)
	rep, err = e.ledger.ReconcileBroker(ctx, brokerB)
	require.NoError(t, err)
	assert.Equal(t, ReconcileReport{BrokerID: brokerB, Kept: 1, NoBudget: true}, rep)
	assert.Equal(t, 1, e.activeRows(brokerB))
}

func TestReconcileAll_NoBudgetAndRetiredBrokersKeepCharges(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	proj := e.createProject()
	live := e.createDesktop(proj, brokerA, store.DesktopStatusRunning, false)
	e.insertCharge(brokerA, mustKey(t, budget.KindDesktop, live.ID), 1000, 2048)
	// brokerB exists but has no shared budget (removed): its charges stay,
	// a released row is still released, nothing new is charged.
	e.setBudget(brokerB, nil)
	bLive := e.createDesktop(proj, brokerB, store.DesktopStatusRunning, false)
	e.insertCharge(brokerB, mustKey(t, budget.KindDesktop, bLive.ID), 1000, 2048)
	bUncharged := e.createDesktop(proj, brokerB, store.DesktopStatusRunning, false)
	bReleased := e.createDesktop(proj, brokerB, store.DesktopStatusDeleting, true)
	e.insertCharge(brokerB, mustKey(t, budget.KindDesktop, bReleased.ID), 1000, 2048)
	e.insertCharge(brokerB, mustKey(t, budget.KindDesktop, "old"), 1000, 2048)
	// brokerC has charges but no broker row: retired, charges kept.
	e.setBudget(brokerC, mixedBudget())
	e.insertCharge(brokerC, mustKey(t, budget.KindDesktop, "orphan"), 1000, 2048)
	e.insertCharge(brokerC, mustKey(t, budget.KindAgent, "orphan"), 1000, 1024)
	e.advance(2 * PendingGrace)

	reports, err := e.ledger.ReconcileAll(ctx)
	require.NoError(t, err)
	byID := map[string]ReconcileReport{}
	for _, r := range reports {
		byID[r.BrokerID] = r
	}
	assert.Len(t, byID, 3)
	assert.Equal(t, ReconcileReport{BrokerID: brokerA, Kept: 1}, byID[brokerA])
	assert.Equal(t, ReconcileReport{BrokerID: brokerB, Kept: 1, Released: 1, Unresolved: 1, NoBudget: true}, byID[brokerB])
	assert.Equal(t, ReconcileReport{BrokerID: brokerC, Unresolved: 2, Retired: true}, byID[brokerC])
	assert.Equal(t, 2, e.activeRows(brokerA))
	assert.Equal(t, 4, e.activeRows(brokerB))
	assert.Zero(t, e.charge(brokerB, mustKey(t, budget.KindDesktop, bUncharged.ID)), "no budget: nothing new is charged")
	assert.Equal(t, 4, e.activeRows(brokerC))
	assert.Zero(t, e.ledger.heldBrokerLocks())
	for _, id := range []string{brokerA, brokerB, brokerC} {
		ok, err := e.ledger.Reconciled(ctx, id)
		require.NoError(t, err)
		assert.True(t, ok, id)
	}

	// Re-adding brokerB's budget: the next admission reconciles under the
	// new configuration, charging the uncharged live desktop first.
	e.setBudget(brokerB, mixedBudget())
	ok, err := e.ledger.Reconciled(ctx, brokerB)
	require.NoError(t, err)
	assert.False(t, ok)
	_, err = e.ledger.Admit(ctx, AdmitRequest{BrokerID: brokerB, Kind: budget.KindDesktop, ResourceID: "b-new"})
	require.NoError(t, err)
	assert.Equal(t, budget.DefaultDesktopCharge, e.charge(brokerB, mustKey(t, budget.KindDesktop, bUncharged.ID)))
	assert.EqualValues(t, 4, e.usage(brokerB).Desktops.Count, "live, unresolved and new charges all count")

	// Rerun: nothing to do.
	reports, err = e.ledger.ReconcileAll(ctx)
	require.NoError(t, err)
	require.Len(t, reports, 3)
	for _, r := range reports {
		assert.Zero(t, r.Released+r.Charged+r.Repaired, r.BrokerID)
	}
}

// failListDesktops makes ReconcileBroker fail while armed.
type failListDesktops struct {
	store.Store
	armed bool
}

func (f *failListDesktops) ListDesktopsByBroker(ctx context.Context, brokerID string) ([]*store.Desktop, error) {
	if f.armed {
		return nil, errors.New("injected desktop list failure")
	}
	return f.Store.ListDesktopsByBroker(ctx, brokerID)
}

func (f *failListDesktops) WithTx(ctx context.Context, fn func(tx store.Store) error) error {
	return f.Store.WithTx(ctx, func(tx store.Store) error { return fn(&failListDesktops{Store: tx, armed: f.armed}) })
}

func TestAdmit_GatedPerBrokerUntilReconciled(t *testing.T) {
	raw := entadapter.NewCompositeStore(enttest.NewClient(t))
	wrapped := &failListDesktops{Store: raw, armed: true}
	e := newEnv(t, func(c *Config) { c.Store = wrapped })
	ctx := context.Background()
	proj := e.createProject()
	// A live desktop placed before the broker had a budget: uncharged.
	existing := e.createDesktop(proj, brokerA, store.DesktopStatusRunning, false)
	// And a charge left by a previous process for a desktop never inserted.
	e.insertCharge(brokerA, mustKey(t, budget.KindDesktop, "stale"), 1000, 2048)

	// A legacy broker is not gated: agents on a broker without a budget
	// are reported legacy without touching the ledger.
	e.setBudget(brokerB, nil)
	res, err := e.ledger.Admit(ctx, AdmitRequest{BrokerID: brokerB, Kind: budget.KindAgent, ResourceID: "a1"})
	require.NoError(t, err)
	assert.Equal(t, OutcomeLegacy, res.Outcome)

	// A shared budget refuses until the broker reconciles, and the stale
	// charge still counts (nothing is admitted on unreconciled capacity).
	_, err = e.ledger.Admit(ctx, desktopReq("d-new"))
	require.ErrorIs(t, err, ErrReconcilePending)
	assert.Contains(t, err.Error(), "injected desktop list failure")
	ok, err := e.ledger.Reconciled(ctx, brokerA)
	require.NoError(t, err)
	assert.False(t, ok)
	assert.Equal(t, 2, e.activeRows(brokerA))

	// Once the store recovers, the next admission reconciles first: the
	// existing desktop is charged, the stale charge stays (no row, no
	// confirmed absence), and the new desktop admits on what is left.
	wrapped.armed = false
	res, err = e.ledger.Admit(ctx, desktopReq("d-new"))
	require.NoError(t, err)
	assert.Equal(t, OutcomeAdmitted, res.Outcome)
	ok, err = e.ledger.Reconciled(ctx, brokerA)
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, budget.DefaultDesktopCharge, e.charge(brokerA, mustKey(t, budget.KindDesktop, existing.ID)))
	assert.Equal(t, budget.Charge{CPUMillis: 1000, MemoryMiB: 2048}, e.charge(brokerA, mustKey(t, budget.KindDesktop, "stale")))
	assert.EqualValues(t, 3, e.usage(brokerA).Desktops.Count)
	// 4000m usable: existing + stale + d-new leave one; the fifth refuses.
	_, err = e.ledger.Admit(ctx, desktopReq("d-4"))
	require.NoError(t, err)
	_, err = e.ledger.Admit(ctx, desktopReq("d-5"))
	var exceeded *ExceededError
	require.ErrorAs(t, err, &exceeded)

	// Changing the budget (or re-adding the same one) reconciles again
	// before admitting; InvalidateBroker forces it without a change.
	e.setBudget(brokerA, mixedBudget())
	ok, err = e.ledger.Reconciled(ctx, brokerA)
	require.NoError(t, err)
	assert.False(t, ok, "a new budget version is not reconciled yet")
	_, err = e.ledger.Admit(ctx, desktopReq("d-5"))
	require.ErrorAs(t, err, &exceeded, "reconciled under the new version: still full")
	ok, err = e.ledger.Reconciled(ctx, brokerA)
	require.NoError(t, err)
	assert.True(t, ok)
	e.ledger.InvalidateBroker(brokerA)
	ok, err = e.ledger.Reconciled(ctx, brokerA)
	require.NoError(t, err)
	assert.False(t, ok)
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
	draining, err := e.ledger.drain(ctx, e.st, brokerA, budget.KindDesktop)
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
	draining, err = e.ledger.drain(ctx, e.st, brokerA, budget.KindDesktop)
	require.NoError(t, err)
	assert.True(t, draining)
	_, err = e.ledger.Admit(ctx, desktopReq("d1"))
	require.ErrorIs(t, err, ErrBrokerDraining)
	// desktopDrain drains desktops only: an agent launch on the same broker
	// is still admitted and charged against the shared budget.
	draining, err = e.ledger.drain(ctx, e.st, brokerA, budget.KindAgent)
	require.NoError(t, err)
	assert.False(t, draining)
	agentRes, err := e.ledger.Admit(ctx, agentReq("a-drained"))
	require.NoError(t, err)
	assert.Equal(t, OutcomeAdmitted, agentRes.Outcome)
	released, err := e.ledger.Release(ctx, brokerA, budget.KindAgent, "a-drained")
	require.NoError(t, err)
	assert.True(t, released)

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
	e.advance(2 * PendingGrace)
	rep, err := e.ledger.ReconcileBroker(ctx, brokerA)
	require.NoError(t, err)
	assert.Equal(t, 2, rep.Unresolved, "charges without desktop rows stay, whatever the heartbeat says")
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
	_, err = l.ReconcileBroker(ctx, brokerA)
	require.ErrorIs(t, err, ErrLimitDefinitionIncompatible)
}

// A Hub-recorded create that has not been admitted yet (provisioning, nothing
// dispatched) holds no capacity: reconciliation must not charge it on its own
// (which would bypass admission), and a charge it already holds is unresolved,
// never released as gone, because a request may be charging it right now.
func TestReconcile_PendingAdmissionCreateIsNeitherChargedNorReleased(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	_, err := e.ledger.ReconcileBroker(ctx, brokerA)
	require.NoError(t, err)
	proj := e.createProject()
	pending := func() *store.Desktop {
		d := &store.Desktop{
			ID: uuid.NewString(), ProjectID: proj, Name: "i-" + uuid.NewString()[:8], Status: store.DesktopStatusProvisioning,
			BrokerID: brokerA, TargetID: "linux:" + brokerA, AllocationID: uuid.NewString(), CreatedByID: "owner",
			OperationID: uuid.NewString(), DispatchState: store.DesktopDispatchNone,
		}
		require.NoError(t, e.st.CreateDesktop(ctx, d))
		return d
	}
	uncharged := pending()
	charged := pending()
	e.insertCharge(brokerA, mustKey(t, budget.KindDesktop, charged.ID), 1000, 2048)
	e.advance(2 * PendingGrace)

	rep, err := e.ledger.ReconcileBroker(ctx, brokerA)
	require.NoError(t, err)
	assert.Equal(t, ReconcileReport{BrokerID: brokerA, Unresolved: 1}, rep)
	assert.Zero(t, e.charge(brokerA, mustKey(t, budget.KindDesktop, uncharged.ID)), "an unadmitted create is not charged by reconciliation")
	assert.Equal(t, budget.Charge{CPUMillis: 1000, MemoryMiB: 2048}, e.charge(brokerA, mustKey(t, budget.KindDesktop, charged.ID)), "its in-flight charge is kept")
}

// TestReleaseAgentIf_ConditionOnLockedRow pins the conditional agent release
// the hub's quota release sites use: the condition is evaluated on the agent
// row inside the release transaction, a condition that does not hold (a run
// minted since the caller read the row, a start-kind claim, capacity still
// held) releases nothing, a missing row releases only with OnlyIfAgentAbsent,
// and a second release of the same charge reports false.
func TestReleaseAgentIf_ConditionOnLockedRow(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	proj := e.createProject()
	a := e.createAgent(proj, brokerA, "stopped")

	_, err := e.ledger.Admit(ctx, AdmitRequest{BrokerID: brokerA, Kind: budget.KindAgent, ResourceID: a.ID})
	require.NoError(t, err)
	require.Equal(t, 2, e.activeRows(brokerA))

	idle := store.AgentReleaseCond{ExpectedRunID: a.RunID, NoStartKindClaim: true, NotCounted: true}

	// A run minted since the caller read the row keeps the charge.
	released, err := e.ledger.ReleaseAgentIf(ctx, brokerA, a.ID, store.AgentReleaseCond{ExpectedRunID: "stale-run", NoStartKindClaim: true, NotCounted: true})
	require.NoError(t, err)
	assert.False(t, released)
	assert.Equal(t, 2, e.activeRows(brokerA))

	// A row that holds capacity (the agent is running) keeps the charge.
	require.NoError(t, e.st.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{Phase: "running", ContainerStatus: "running"}))
	released, err = e.ledger.ReleaseAgentIf(ctx, brokerA, a.ID, idle)
	require.NoError(t, err)
	assert.False(t, released, "a running agent holds its charge")
	assert.Equal(t, 2, e.activeRows(brokerA))
	require.NoError(t, e.st.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{Phase: "stopped", ContainerStatus: "stopped"}))

	// The idle row releases both dimensions once; a charge held on another
	// broker is not released by a stale release naming this one.
	other := e.createAgent(proj, brokerB, "stopped")
	e.insertCharge(brokerB, mustKey(t, budget.KindAgent, other.ID), 1000, 1024)
	released, err = e.ledger.ReleaseAgentIf(ctx, brokerA, a.ID, idle)
	require.NoError(t, err)
	assert.True(t, released)
	assert.Equal(t, 0, e.activeRows(brokerA))
	released, err = e.ledger.ReleaseAgentIf(ctx, brokerA, other.ID, store.AgentReleaseCond{ExpectedRunID: other.RunID, NoStartKindClaim: true, NotCounted: true})
	require.NoError(t, err)
	assert.False(t, released, "rows on another broker are left untouched")
	assert.Equal(t, 2, e.activeRows(brokerB))
	released, err = e.ledger.ReleaseAgentIf(ctx, brokerA, a.ID, idle)
	require.NoError(t, err)
	assert.False(t, released, "a second release reports false")

	// A missing row releases nothing unless the caller asserts the absence.
	ghost := uuid.NewString()
	e.insertCharge(brokerA, mustKey(t, budget.KindAgent, ghost), 1000, 1024)
	released, err = e.ledger.ReleaseAgentIf(ctx, brokerA, ghost, idle)
	require.NoError(t, err)
	assert.False(t, released)
	released, err = e.ledger.ReleaseAgentIf(ctx, brokerA, ghost, store.AgentReleaseCond{OnlyIfAgentAbsent: true})
	require.NoError(t, err)
	assert.True(t, released)
	assert.Equal(t, 0, e.activeRows(brokerA))
}

// TestReconcile_InFlightAgentChargeKept pins InFlightGrace: an agent charge
// younger than the grace whose row is on the broker without capacity (a
// launch that charged before its starting write) is kept, an older one is
// released, and a charge whose row moved to another broker is released
// whatever its age.
func TestReconcile_InFlightAgentChargeKept(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	proj := e.createProject()
	e.createBroker(brokerA)
	agentKey := func(a *store.Agent) string { return mustKey(t, budget.KindAgent, a.ID) }

	inFlight := e.createAgent(proj, brokerA, "stopped")
	_, err := e.ledger.Admit(ctx, AdmitRequest{BrokerID: brokerA, Kind: budget.KindAgent, ResourceID: inFlight.ID})
	require.NoError(t, err)
	moved := e.createAgent(proj, brokerB, "stopped")
	e.insertCharge(brokerA, agentKey(moved), 1000, 1024)

	rep, err := e.ledger.ReconcileBroker(ctx, brokerA)
	require.NoError(t, err)
	assert.Equal(t, ReconcileReport{BrokerID: brokerA, InFlight: 1, Released: 1}, rep)
	assert.Equal(t, budget.Charge{CPUMillis: 1000, MemoryMiB: 1024}, e.charge(brokerA, agentKey(inFlight)), "a young idle charge is kept")
	assert.Zero(t, e.charge(brokerA, agentKey(moved)))

	// Once the launch lands (the row holds capacity), the charge is a
	// kept live charge.
	require.NoError(t, e.st.UpdateAgentStatus(ctx, inFlight.ID, store.AgentStatusUpdate{Phase: "running", ContainerStatus: "running"}))
	rep, err = e.ledger.ReconcileBroker(ctx, brokerA)
	require.NoError(t, err)
	assert.Equal(t, ReconcileReport{BrokerID: brokerA, Kept: 1}, rep)
	require.NoError(t, e.st.UpdateAgentStatus(ctx, inFlight.ID, store.AgentStatusUpdate{Phase: "stopped", ContainerStatus: "stopped"}))

	// Past the grace, the idle row's evidence is trusted and the charge
	// is released.
	e.advance(InFlightGrace)
	rep, err = e.ledger.ReconcileBroker(ctx, brokerA)
	require.NoError(t, err)
	assert.Equal(t, ReconcileReport{BrokerID: brokerA, Released: 1}, rep)
	assert.Zero(t, e.charge(brokerA, agentKey(inFlight)))
}

// capacityHooks is the hub's liveness contract as the ledger sees it: the
// count quota's predicate in a switchable accounting mode (countPreDispatch
// true while any live hub replica still reserves before dispatch) and the
// set of agents holding a live count slot per broker.
type capacityHooks struct {
	countPreDispatch atomic.Bool
	slots            sync.Map // brokerID+"/"+agentID
}

func (h *capacityHooks) apply(cfg *Config) {
	cfg.AgentHoldsCapacity = func(_ context.Context, tx store.Store, a *store.Agent) (bool, error) {
		if tx == nil {
			return false, errors.New("liveness hook ran without the transactional store")
		}
		return store.AgentHoldsBrokerCapacityAt(a, time.Now(), 30*time.Minute, h.countPreDispatch.Load()), nil
	}
	cfg.CountSlotHeld = func(_ context.Context, tx store.Store, brokerID, agentID string) (bool, error) {
		if tx == nil {
			return false, errors.New("count slot hook ran without the transactional store")
		}
		_, ok := h.slots.Load(brokerID + "/" + agentID)
		return ok, nil
	}
}

// TestReconcile_PreDispatchChargeFollowsCountAccountingMode pins SEC-2 of
// the S5 review: a "created" agent whose charge is older than InFlightGrace
// is kept while the count quota counts pre-dispatch rows (every live hub
// replica has not yet moved to launch-commit accounting) and released once
// it does not, so the budget never releases a charge whose count slot the
// count sweep would keep, and age alone establishes nothing.
func TestReconcile_PreDispatchChargeFollowsCountAccountingMode(t *testing.T) {
	for _, countPreDispatch := range []bool{true, false} {
		t.Run(fmt.Sprintf("countPreDispatch=%v", countPreDispatch), func(t *testing.T) {
			hooks := &capacityHooks{}
			hooks.countPreDispatch.Store(countPreDispatch)
			e := newEnv(t, hooks.apply)
			ctx := context.Background()
			proj := e.createProject()
			created := e.createAgent(proj, brokerA, "created")
			key := mustKey(t, budget.KindAgent, created.ID)
			e.insertCharge(brokerA, key, 1000, 1024)
			e.advance(InFlightGrace + time.Minute)

			rep, err := e.ledger.ReconcileBroker(ctx, brokerA)
			require.NoError(t, err)
			if countPreDispatch {
				assert.Equal(t, ReconcileReport{BrokerID: brokerA, Kept: 1}, rep)
				assert.Equal(t, budget.Charge{CPUMillis: 1000, MemoryMiB: 1024}, e.charge(brokerA, key), "a pre-dispatch row holds capacity in this mode: its charge stays")
			} else {
				assert.Equal(t, ReconcileReport{BrokerID: brokerA, Released: 1}, rep)
				assert.Zero(t, e.charge(brokerA, key), "past the grace, a created row without a count slot holds nothing")
			}
		})
	}
}

// TestReconcile_LiveCountSlotKeepsChargeInEitherMode pins the second half
// of SEC-2: a delayed "created" launch whose count slot is live keeps its
// budget charge in both accounting modes and however old the charge is
// (a replayed old charge included), and the charge is released only once
// the count slot is gone. The kept charge competes for the last unit of
// CPU and of memory independently.
func TestReconcile_LiveCountSlotKeepsChargeInEitherMode(t *testing.T) {
	for _, countPreDispatch := range []bool{true, false} {
		t.Run(fmt.Sprintf("countPreDispatch=%v", countPreDispatch), func(t *testing.T) {
			hooks := &capacityHooks{}
			hooks.countPreDispatch.Store(countPreDispatch)
			e := newEnv(t, hooks.apply)
			ctx := context.Background()
			proj := e.createProject()
			// Budget: 2000m / 2048Mi usable; agent default 1000m / 1024Mi.
			e.setBudget(brokerA, &budget.BrokerBudget{
				AllocatableCPUMillis: 2000, AllocatableMemoryMiB: 2048,
				AgentDefault: budget.Charge{CPUMillis: 1000, MemoryMiB: 1024},
				Desktops:     budget.ClassCeiling{MaxCount: 10},
			})
			delayed := e.createAgent(proj, brokerA, "created")
			key := mustKey(t, budget.KindAgent, delayed.ID)
			hooks.slots.Store(brokerA+"/"+delayed.ID, struct{}{})
			e.insertCharge(brokerA, key, 1500, 1024)
			e.advance(3 * InFlightGrace)

			// A replay of the old charge is still the same charge.
			res, err := e.ledger.Admit(ctx, AdmitRequest{BrokerID: brokerA, Kind: budget.KindAgent, ResourceID: delayed.ID})
			require.NoError(t, err)
			assert.Equal(t, OutcomeReplayed, res.Outcome)

			rep, err := e.ledger.ReconcileBroker(ctx, brokerA)
			require.NoError(t, err)
			assert.Equal(t, ReconcileReport{BrokerID: brokerA, Kept: 1}, rep, "a live count slot keeps the charge past every deadline")
			assert.Equal(t, budget.Charge{CPUMillis: 1500, MemoryMiB: 1024}, e.charge(brokerA, key))

			// The kept charge is real capacity: a competitor for the last
			// CPU is refused (500m left of 2000m), and so is one for the
			// last memory (1024Mi left, default 1024Mi fits only if CPU
			// did; ask memory alone with a tiny CPU request).
			cpuRival := e.createAgent(proj, brokerA, "stopped")
			_, err = e.ledger.Admit(ctx, AdmitRequest{BrokerID: brokerA, Kind: budget.KindAgent, ResourceID: cpuRival.ID})
			var exceeded *ExceededError
			require.ErrorAs(t, err, &exceeded)
			assert.Equal(t, DimensionCPU, exceeded.Dimension)
			e.setBudget(brokerA, &budget.BrokerBudget{
				AllocatableCPUMillis: 4000, AllocatableMemoryMiB: 2048,
				AgentDefault: budget.Charge{CPUMillis: 1000, MemoryMiB: 1024},
				Desktops:     budget.ClassCeiling{MaxCount: 10},
			})
			memRival := e.createAgent(proj, brokerA, "stopped")
			_, err = e.ledger.Admit(ctx, AdmitRequest{BrokerID: brokerA, Kind: budget.KindAgent, ResourceID: memRival.ID, Request: budget.Request{MemoryMiB: 1025}})
			require.ErrorAs(t, err, &exceeded)
			assert.Equal(t, DimensionMemory, exceeded.Dimension)
			assert.Equal(t, budget.Charge{CPUMillis: 1500, MemoryMiB: 1024}, e.charge(brokerA, key), "the budget change re-reconciled and kept the charge")

			// Once the count slot is gone, a created row holds capacity
			// only in pre-dispatch accounting.
			hooks.slots.Delete(brokerA + "/" + delayed.ID)
			rep, err = e.ledger.ReconcileBroker(ctx, brokerA)
			require.NoError(t, err)
			if countPreDispatch {
				assert.Equal(t, ReconcileReport{BrokerID: brokerA, Kept: 1}, rep)
			} else {
				assert.Equal(t, ReconcileReport{BrokerID: brokerA, Released: 1}, rep)
				assert.Zero(t, e.charge(brokerA, key))
			}
		})
	}
}

// TestReconcile_LivenessHookErrorFailsReconcile: a liveness or count-slot
// hook that cannot answer fails the broker's reconciliation rather than
// releasing or keeping on a guess.
func TestReconcile_LivenessHookErrorFailsReconcile(t *testing.T) {
	boom := errors.New("registry unavailable")
	e := newEnv(t, func(cfg *Config) {
		cfg.AgentHoldsCapacity = func(context.Context, store.Store, *store.Agent) (bool, error) { return false, boom }
	})
	ctx := context.Background()
	proj := e.createProject()
	a := e.createAgent(proj, brokerA, "running")
	key := mustKey(t, budget.KindAgent, a.ID)
	e.insertCharge(brokerA, key, 1000, 1024)
	_, err := e.ledger.ReconcileBroker(ctx, brokerA)
	require.ErrorIs(t, err, boom)
	assert.Equal(t, budget.Charge{CPUMillis: 1000, MemoryMiB: 1024}, e.charge(brokerA, key))
}

// TestReconcile_ChargesAgentAtKnownRequest pins the SEC-1 reconcile floor:
// an uncharged live agent is charged at max(agent default, the request the
// AgentRequest hook knows) per dimension, a half pair is completed the same
// way, and a request the hook cannot read falls back to the default (a
// floor, never less).
func TestReconcile_ChargesAgentAtKnownRequest(t *testing.T) {
	requests := sync.Map{}
	e := newEnv(t, func(cfg *Config) {
		cfg.AgentsHoldingCapacity = func(ctx context.Context, tx store.Store, brokerID string) ([]*store.Agent, error) {
			page, err := tx.ListAgents(ctx, store.AgentFilter{RuntimeBrokerID: brokerID}, store.ListOptions{Limit: 100, SkipTotalCount: true})
			if err != nil {
				return nil, err
			}
			var out []*store.Agent
			for i := range page.Items {
				if store.AgentHoldsBrokerCapacity(&page.Items[i]) {
					out = append(out, &page.Items[i])
				}
			}
			return out, nil
		}
		cfg.AgentRequest = func(_ context.Context, a *store.Agent) (budget.Request, error) {
			v, ok := requests.Load(a.ID)
			if !ok {
				return budget.Request{}, nil
			}
			if err, isErr := v.(error); isErr {
				return budget.Request{}, err
			}
			return v.(budget.Request), nil
		}
	})
	ctx := context.Background()
	proj := e.createProject()
	big := e.createAgent(proj, brokerA, "running")
	requests.Store(big.ID, budget.Request{CPUMillis: 2500, MemoryMiB: 512})
	small := e.createAgent(proj, brokerA, "running")
	requests.Store(small.ID, budget.Request{CPUMillis: 100, MemoryMiB: 100})
	broken := e.createAgent(proj, brokerA, "running")
	requests.Store(broken.ID, errors.New("unparseable"))
	half := e.createAgent(proj, brokerA, "running")
	requests.Store(half.ID, budget.Request{MemoryMiB: 3072})
	e.insertCharge(brokerA, mustKey(t, budget.KindAgent, half.ID), 1000, 0)

	rep, err := e.ledger.ReconcileBroker(ctx, brokerA)
	require.NoError(t, err)
	assert.Equal(t, ReconcileReport{BrokerID: brokerA, Charged: 3, Repaired: 1}, rep)
	assert.Equal(t, budget.Charge{CPUMillis: 2500, MemoryMiB: 1024}, e.charge(brokerA, mustKey(t, budget.KindAgent, big.ID)), "the larger request is charged, the default floors memory")
	assert.Equal(t, budget.Charge{CPUMillis: 1000, MemoryMiB: 1024}, e.charge(brokerA, mustKey(t, budget.KindAgent, small.ID)), "a smaller request is never discounted below the default")
	assert.Equal(t, budget.Charge{CPUMillis: 1000, MemoryMiB: 1024}, e.charge(brokerA, mustKey(t, budget.KindAgent, broken.ID)), "an unreadable request is charged at the default")
	assert.Equal(t, budget.Charge{CPUMillis: 1000, MemoryMiB: 3072}, e.charge(brokerA, mustKey(t, budget.KindAgent, half.ID)), "the missing dimension is completed at max(default, request)")
}

// TestLedgerCharge reads the held charge of a workload: held only when both
// rows are active on the named broker.
func TestLedgerCharge(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	proj := e.createProject()
	a := e.createAgent(proj, brokerA, "stopped")
	_, held, err := e.ledger.Charge(ctx, brokerA, budget.KindAgent, a.ID)
	require.NoError(t, err)
	assert.False(t, held)

	res, err := e.ledger.Admit(ctx, AdmitRequest{BrokerID: brokerA, Kind: budget.KindAgent, ResourceID: a.ID, Request: budget.Request{CPUMillis: 1500}})
	require.NoError(t, err)
	require.Equal(t, OutcomeAdmitted, res.Outcome)
	c, held, err := e.ledger.Charge(ctx, brokerA, budget.KindAgent, a.ID)
	require.NoError(t, err)
	assert.True(t, held)
	assert.Equal(t, budget.Charge{CPUMillis: 1500, MemoryMiB: 1024}, c)

	_, held, err = e.ledger.Charge(ctx, brokerB, budget.KindAgent, a.ID)
	require.NoError(t, err)
	assert.False(t, held, "a charge on another broker is not held here")

	b := e.createAgent(proj, brokerA, "stopped")
	e.insertCharge(brokerA, mustKey(t, budget.KindAgent, b.ID), 1000, 0)
	_, held, err = e.ledger.Charge(ctx, brokerA, budget.KindAgent, b.ID)
	require.NoError(t, err)
	assert.False(t, held, "a half pair is not a held charge")

	_, _, err = e.ledger.Charge(ctx, brokerA, "nope", a.ID)
	require.ErrorIs(t, err, store.ErrInvalidInput)
}
