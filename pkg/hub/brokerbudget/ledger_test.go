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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/desktop/budget"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
)

// Broker IDs are UUIDs because Runtime Broker rows exist for them (a broker
// with charges but no row is retired, and reconciliation releases it).
const (
	brokerA = "0a0a0a0a-0a0a-4a0a-8a0a-0a0a0a0a0a0a"
	brokerB = "0b0b0b0b-0b0b-4b0b-8b0b-0b0b0b0b0b0b"
)

// env is one ledger over a fresh store with a mutable per-broker budget map.
type env struct {
	t       *testing.T
	st      store.Store
	ledger  *Ledger
	mu      sync.Mutex
	budgets map[string]*budget.BrokerBudget
	// draining brokers, consulted by the drain checker inside the tx.
	draining sync.Map
	enforced atomic.Bool
	// skew is added to the ledger clock (ReconcileBroker's PendingGrace
	// diagnostic).
	skew atomic.Int64
	// versions counts budget writes per broker (Config.BudgetVersion).
	versions map[string]int
	// absent holds "kind:id" keys the absence confirmer confirms absent.
	absent sync.Map
}

// mixedBudget is a broker with 4000m / 8192MiB usable, desktops charged
// 1000m/2048MiB and agents 1000m/1024MiB by default.
func mixedBudget() *budget.BrokerBudget {
	return &budget.BrokerBudget{
		AllocatableCPUMillis: 5000,
		AllocatableMemoryMiB: 10240,
		HeadroomCPUMillis:    1000,
		HeadroomMemoryMiB:    2048,
		AgentDefault:         budget.Charge{CPUMillis: 1000, MemoryMiB: 1024},
		Desktops:             budget.ClassCeiling{MaxCount: 10},
	}
}

func newEnv(t *testing.T, opts ...func(*Config)) *env {
	t.Helper()
	st := entadapter.NewCompositeStore(enttest.NewClient(t))
	e := &env{t: t, st: st, budgets: map[string]*budget.BrokerBudget{brokerA: mixedBudget()}, versions: map[string]int{}}
	e.enforced.Store(true)
	cfg := Config{
		Store: st,
		Budgets: func(_ context.Context, brokerID string) (*budget.BrokerBudget, error) {
			e.mu.Lock()
			defer e.mu.Unlock()
			b, ok := e.budgets[brokerID]
			if !ok {
				return nil, nil
			}
			cp := *b
			return &cp, nil
		},
		Drain: func(_ context.Context, tx store.Store, brokerID string, _ budget.WorkloadKind) (bool, error) {
			if tx == nil {
				return false, errors.New("drain checker ran without the transactional store")
			}
			_, draining := e.draining.Load(brokerID)
			return draining, nil
		},
		Enforced: e.enforced.Load,
		Now:      func() time.Time { return time.Now().Add(time.Duration(e.skew.Load())) },
		BudgetVersion: func(_ context.Context, brokerID string) (string, error) {
			e.mu.Lock()
			defer e.mu.Unlock()
			return fmt.Sprint(e.versions[brokerID]), nil
		},
		AbsenceConfirmer: func(_ context.Context, brokerID string, kind budget.WorkloadKind, id string) (bool, error) {
			_, ok := e.absent.Load(brokerID + "/" + string(kind) + ":" + id)
			return ok, nil
		},
	}
	for _, o := range opts {
		o(&cfg)
	}
	l, err := New(cfg)
	require.NoError(t, err)
	e.ledger = l
	ctx := context.Background()
	require.NoError(t, SeedLimitDefinitions(ctx, st))
	for _, id := range []string{brokerA, brokerB} {
		e.createBroker(id)
	}
	return e
}

// confirmAbsent makes the absence confirmer answer true for the workload.
func (e *env) confirmAbsent(brokerID string, kind budget.WorkloadKind, id string) {
	e.absent.Store(brokerID+"/"+string(kind)+":"+id, struct{}{})
}

// advance moves the ledger clock forward by d.
func (e *env) advance(d time.Duration) { e.skew.Add(int64(d)) }

// createBroker registers a Runtime Broker row for id (once per store: a
// test's envs share one database).
func (e *env) createBroker(id string) {
	e.t.Helper()
	if _, err := e.st.GetRuntimeBroker(context.Background(), id); err == nil {
		return
	}
	require.NoError(e.t, e.st.CreateRuntimeBroker(context.Background(), &store.RuntimeBroker{
		ID: id, Name: "broker " + id[:8], Slug: "broker-" + id[:8], Status: store.BrokerStatusOnline,
		Capabilities: &store.BrokerCapabilities{
			SupportedWorkloads: []string{store.BrokerWorkloadAgents, store.BrokerWorkloadDesktops},
			EnabledWorkloads:   []string{store.BrokerWorkloadAgents, store.BrokerWorkloadDesktops},
		},
	}))
}

func (e *env) setBudget(brokerID string, b *budget.BrokerBudget) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.versions[brokerID]++
	if b == nil {
		delete(e.budgets, brokerID)
		return
	}
	e.budgets[brokerID] = b
}

func desktopReq(id string) AdmitRequest {
	return AdmitRequest{BrokerID: brokerA, Kind: budget.KindDesktop, ResourceID: id}
}

func agentReq(id string) AdmitRequest {
	return AdmitRequest{BrokerID: brokerA, Kind: budget.KindAgent, ResourceID: id}
}

// usage asserts the broker's pool and class usage.
func (e *env) usage(brokerID string) Usage {
	e.t.Helper()
	u, err := e.ledger.Usage(context.Background(), brokerID)
	require.NoError(e.t, err)
	return u
}

// activeRows counts all active rows of both definitions for brokerID.
func (e *env) activeRows(brokerID string) int {
	e.t.Helper()
	ctx := context.Background()
	defs, err := loadDefinitions(ctx, e.st)
	require.NoError(e.t, err)
	n := 0
	for _, def := range []*store.LimitDefinition{defs.cpu, defs.mem} {
		rows, err := e.st.ListActiveReservations(ctx, def.ID, store.QuotaScopeBroker, brokerID)
		require.NoError(e.t, err)
		n += len(rows)
	}
	return n
}

func TestNew_RequiresStoreAndResolver(t *testing.T) {
	_, err := New(Config{})
	require.Error(t, err)
	st := entadapter.NewCompositeStore(enttest.NewClient(t))
	_, err = New(Config{Store: st})
	require.Error(t, err)
	_, err = New(Config{Store: st, Budgets: func(context.Context, string) (*budget.BrokerBudget, error) { return nil, nil }})
	require.NoError(t, err)
}

func TestSeedLimitDefinitions_IdempotentSystemRows(t *testing.T) {
	st := entadapter.NewCompositeStore(enttest.NewClient(t))
	ctx := context.Background()
	require.NoError(t, SeedLimitDefinitions(ctx, st))
	require.NoError(t, SeedLimitDefinitions(ctx, st), "reseed is a no-op")
	defs, err := st.ListLimitDefinitions(ctx)
	require.NoError(t, err)
	require.Len(t, defs, 2)
	for _, def := range defs {
		assert.True(t, def.System, def.Name)
		assert.True(t, IsBudgetLimit(def.Name), def.Name)
		assert.Equal(t, store.LimitResourceTypeBrokerBudget, def.ResourceType)
		assert.Zero(t, def.DefaultValue, "capacity is per-broker configuration, not the default value")
	}
	assert.False(t, IsBudgetLimit(store.LimitMaxAgentsPerBroker))
}

func TestAdmit_ChargesBothDimensionsAndReleasesOnce(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()

	res, err := e.ledger.Admit(ctx, desktopReq("d1"))
	require.NoError(t, err)
	assert.Equal(t, OutcomeAdmitted, res.Outcome)
	assert.Equal(t, budget.DefaultDesktopCharge, res.Charge)
	assert.Equal(t, "desktop:d1", res.ResourceKey)
	require.NotNil(t, res.CPU)
	require.NotNil(t, res.Memory)
	assert.Equal(t, int64(1000), res.CPU.Reserved)
	assert.Equal(t, int64(2048), res.Memory.Reserved)
	assert.Equal(t, brokerA, res.CPU.ScopeID)
	assert.Equal(t, store.QuotaScopeBroker, res.CPU.ScopeType)

	res, err = e.ledger.Admit(ctx, agentReq("a1"))
	require.NoError(t, err)
	assert.Equal(t, OutcomeAdmitted, res.Outcome)
	assert.Equal(t, budget.Charge{CPUMillis: 1000, MemoryMiB: 1024}, res.Charge)

	// An explicit request raises each dimension to max(default, request).
	res, err = e.ledger.Admit(ctx, AdmitRequest{BrokerID: brokerA, Kind: budget.KindAgent, ResourceID: "a2",
		Request: budget.Request{CPUMillis: 1500, MemoryMiB: 512}})
	require.NoError(t, err)
	assert.Equal(t, budget.Charge{CPUMillis: 1500, MemoryMiB: 1024}, res.Charge)

	u := e.usage(brokerA)
	assert.Equal(t, budget.Charge{CPUMillis: 3500, MemoryMiB: 4096}, u.Pool)
	assert.Equal(t, ClassUsage{Count: 1, CPUMillis: 1000, MemoryMiB: 2048}, u.Desktops)
	assert.Equal(t, ClassUsage{Count: 2, CPUMillis: 2500, MemoryMiB: 2048}, u.Agents)
	assert.Equal(t, 6, e.activeRows(brokerA))

	released, err := e.ledger.Release(ctx, brokerA, budget.KindDesktop, "d1")
	require.NoError(t, err)
	assert.True(t, released)
	released, err = e.ledger.Release(ctx, brokerA, budget.KindDesktop, "d1")
	require.NoError(t, err)
	assert.False(t, released, "second release is a no-op")
	released, err = e.ledger.Release(ctx, brokerA, budget.KindAgent, "d1")
	require.NoError(t, err)
	assert.False(t, released, "another kind with the same ID is another identity")
	assert.Equal(t, 4, e.activeRows(brokerA))
	assert.Equal(t, budget.Charge{CPUMillis: 2500, MemoryMiB: 2048}, e.usage(brokerA).Pool)

	// After release the identity can be charged again.
	res, err = e.ledger.Admit(ctx, desktopReq("d1"))
	require.NoError(t, err)
	assert.Equal(t, OutcomeAdmitted, res.Outcome)
}

func TestAdmit_RetryReplaysWithoutRepricing(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()

	first, err := e.ledger.Admit(ctx, desktopReq("d1"))
	require.NoError(t, err)

	again, err := e.ledger.Admit(ctx, desktopReq("d1"))
	require.NoError(t, err)
	assert.Equal(t, OutcomeReplayed, again.Outcome)
	assert.Equal(t, first.Charge, again.Charge)
	assert.Equal(t, first.CPU.ID, again.CPU.ID)
	assert.Equal(t, first.Memory.ID, again.Memory.ID)
	assert.Equal(t, 2, e.activeRows(brokerA), "a retry charges nothing more")

	// A changed configuration cannot reprice a retry.
	b := mixedBudget()
	b.DesktopDefault = budget.Charge{CPUMillis: 2000, MemoryMiB: 4096}
	e.setBudget(brokerA, b)
	again, err = e.ledger.Admit(ctx, desktopReq("d1"))
	require.NoError(t, err)
	assert.Equal(t, OutcomeReplayed, again.Outcome)
	assert.Equal(t, budget.DefaultDesktopCharge, again.Charge, "admitted charge is kept across config changes")
	assert.Equal(t, budget.Charge{CPUMillis: 1000, MemoryMiB: 2048}, e.usage(brokerA).Pool)

	// A smaller explicit request on retry is still the same workload.
	again, err = e.ledger.Admit(ctx, AdmitRequest{BrokerID: brokerA, Kind: budget.KindDesktop, ResourceID: "d1",
		Request: budget.Request{CPUMillis: 500}})
	require.NoError(t, err)
	assert.Equal(t, OutcomeReplayed, again.Outcome)

	// An explicit request above the admitted charge is a conflicting reuse.
	_, err = e.ledger.Admit(ctx, AdmitRequest{BrokerID: brokerA, Kind: budget.KindDesktop, ResourceID: "d1",
		Request: budget.Request{MemoryMiB: 4096}})
	assert.True(t, errors.Is(err, ErrReservationConflict), "%v", err)

	// The same identity on another broker is a conflicting reuse: the held
	// charge stays where it is and nothing is charged on the other broker.
	e.setBudget(brokerB, mixedBudget())
	_, err = e.ledger.Admit(ctx, AdmitRequest{BrokerID: brokerB, Kind: budget.KindDesktop, ResourceID: "d1"})
	assert.True(t, errors.Is(err, ErrReservationConflict), "%v", err)
	assert.Equal(t, 0, e.activeRows(brokerB))
	assert.Equal(t, 2, e.activeRows(brokerA))

	// A stale release from the other broker releases nothing.
	released, err := e.ledger.Release(ctx, brokerB, budget.KindDesktop, "d1")
	require.NoError(t, err)
	assert.False(t, released)
	assert.Equal(t, 2, e.activeRows(brokerA))
}

func TestAdmit_PartialPairIsConflict(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	defs, err := loadDefinitions(ctx, e.st)
	require.NoError(t, err)
	// A row in one dimension only (as an interrupted older writer or a
	// manual edit could leave) must never be completed silently.
	_, err = e.st.CreateUsageReservation(ctx, &store.UsageReservation{
		LimitDefinitionID: defs.cpu.ID, SubjectID: brokerA, ScopeType: store.QuotaScopeBroker, ScopeID: brokerA,
		ResourceID: "desktop:d1", Reserved: 1000,
	})
	require.NoError(t, err)
	_, err = e.ledger.Admit(ctx, desktopReq("d1"))
	assert.True(t, errors.Is(err, ErrReservationConflict), "%v", err)
	assert.Equal(t, 1, e.activeRows(brokerA))
	// Release clears the orphan row too, so the identity recovers.
	released, err := e.ledger.Release(ctx, brokerA, budget.KindDesktop, "d1")
	require.NoError(t, err)
	assert.True(t, released)
	assert.Equal(t, 0, e.activeRows(brokerA))
}

func TestAdmit_FailsClosed(t *testing.T) {
	ctx := context.Background()

	t.Run("no budget: desktop refused, agent legacy", func(t *testing.T) {
		e := newEnv(t)
		e.setBudget(brokerA, nil)
		_, err := e.ledger.Admit(ctx, desktopReq("d1"))
		assert.True(t, errors.Is(err, ErrCapacityUnknown), "%v", err)
		res, err := e.ledger.Admit(ctx, agentReq("a1"))
		require.NoError(t, err)
		assert.Equal(t, OutcomeLegacy, res.Outcome)
		assert.Zero(t, res.Charge)
		assert.Nil(t, res.CPU)
		assert.Equal(t, 0, e.activeRows(brokerA), "a legacy agent-only broker is never charged")
	})

	t.Run("invalid budget refuses both kinds", func(t *testing.T) {
		e := newEnv(t)
		for name, mutate := range map[string]func(*budget.BrokerBudget){
			"zero capacity":          func(b *budget.BrokerBudget) { b.AllocatableCPUMillis = 0 },
			"headroom eats memory":   func(b *budget.BrokerBudget) { b.HeadroomMemoryMiB = b.AllocatableMemoryMiB },
			"missing agent default":  func(b *budget.BrokerBudget) { b.AgentDefault = budget.Charge{} },
			"zero desktop ceiling":   func(b *budget.BrokerBudget) { b.Desktops.MaxCount = 0 },
			"partition above usable": func(b *budget.BrokerBudget) { b.Agents.MaxCPUMillis = 4001 },
		} {
			b := mixedBudget()
			mutate(b)
			e.setBudget(brokerA, b)
			_, err := e.ledger.Admit(ctx, desktopReq("d1"))
			assert.True(t, errors.Is(err, ErrCapacityUnknown), "%s desktop: %v", name, err)
			_, err = e.ledger.Admit(ctx, agentReq("a1"))
			assert.True(t, errors.Is(err, ErrCapacityUnknown), "%s agent: %v", name, err)
		}
		assert.Equal(t, 0, e.activeRows(brokerA))
	})

	t.Run("resolver error", func(t *testing.T) {
		e := newEnv(t, func(c *Config) {
			c.Budgets = func(context.Context, string) (*budget.BrokerBudget, error) { return nil, errors.New("boom") }
		})
		_, err := e.ledger.Admit(ctx, agentReq("a1"))
		assert.True(t, errors.Is(err, ErrCapacityUnknown), "%v", err)
	})

	t.Run("enforcement off refuses rather than admits unchecked", func(t *testing.T) {
		e := newEnv(t)
		e.enforced.Store(false)
		_, err := e.ledger.Admit(ctx, desktopReq("d1"))
		assert.True(t, errors.Is(err, ErrEnforcementDisabled), "%v", err)
		_, err = e.ledger.Admit(ctx, agentReq("a1"))
		assert.True(t, errors.Is(err, ErrEnforcementDisabled), "%v", err)
		assert.Equal(t, 0, e.activeRows(brokerA))
		e.enforced.Store(true)
		_, err = e.ledger.Admit(ctx, desktopReq("d1"))
		require.NoError(t, err)
	})

	t.Run("nil enforcement hook means enforced", func(t *testing.T) {
		e := newEnv(t, func(c *Config) { c.Enforced = nil })
		_, err := e.ledger.Admit(ctx, desktopReq("d1"))
		require.NoError(t, err)
	})

	t.Run("missing limit definition", func(t *testing.T) {
		e := newEnv(t)
		def, err := e.st.GetLimitDefinitionByName(ctx, store.LimitBrokerBudgetMemoryMiB)
		require.NoError(t, err)
		require.NoError(t, e.st.DeleteLimitDefinition(ctx, def.ID))
		_, err = e.ledger.Admit(ctx, desktopReq("d1"))
		assert.True(t, errors.Is(err, ErrLimitDefinitionMissing), "%v", err)
		_, err = e.ledger.Admit(ctx, agentReq("a1"))
		assert.True(t, errors.Is(err, ErrLimitDefinitionMissing), "%v", err)
		cpuDef, err := e.st.GetLimitDefinitionByName(ctx, store.LimitBrokerBudgetCPUMillis)
		require.NoError(t, err)
		rows, err := e.st.ListActiveReservations(ctx, cpuDef.ID, store.QuotaScopeBroker, brokerA)
		require.NoError(t, err)
		assert.Empty(t, rows, "no one-dimension charge is left behind")
	})

	t.Run("invalid input", func(t *testing.T) {
		e := newEnv(t)
		for _, req := range []AdmitRequest{
			{Kind: budget.KindDesktop, ResourceID: "d1"},
			{BrokerID: brokerA, Kind: "vm", ResourceID: "d1"},
			{BrokerID: brokerA, Kind: budget.KindDesktop},
			{BrokerID: brokerA, Kind: budget.KindDesktop, ResourceID: "d:1"},
			{BrokerID: brokerA, Kind: budget.KindDesktop, ResourceID: "d1", Request: budget.Request{CPUMillis: -1}},
			{BrokerID: brokerA, Kind: budget.KindAgent, ResourceID: "a1", Request: budget.Request{MemoryMiB: -1}},
		} {
			_, err := e.ledger.Admit(ctx, req)
			assert.True(t, errors.Is(err, store.ErrInvalidInput), "%+v: %v", req, err)
		}
		_, err := e.ledger.Release(ctx, "", budget.KindDesktop, "d1")
		assert.True(t, errors.Is(err, store.ErrInvalidInput))
		_, err = e.ledger.Release(ctx, brokerA, "vm", "d1")
		assert.True(t, errors.Is(err, store.ErrInvalidInput))
		_, err = e.ledger.Usage(ctx, "")
		assert.True(t, errors.Is(err, store.ErrInvalidInput))
		assert.Equal(t, 0, e.activeRows(brokerA))
	})
}

func TestAdmit_PoolAndClassCeilings(t *testing.T) {
	ctx := context.Background()

	t.Run("pool cpu exhausted refuses either kind", func(t *testing.T) {
		e := newEnv(t) // 4000m usable
		for _, id := range []string{"d1", "d2", "d3"} {
			_, err := e.ledger.Admit(ctx, desktopReq(id))
			require.NoError(t, err)
		}
		_, err := e.ledger.Admit(ctx, agentReq("a1")) // 3000 + 1000 fits exactly
		require.NoError(t, err)
		var exceeded *ExceededError
		_, err = e.ledger.Admit(ctx, desktopReq("d4"))
		require.True(t, errors.As(err, &exceeded), "%v", err)
		assert.True(t, errors.Is(err, store.ErrQuotaExceeded))
		assert.Equal(t, DimensionCPU, exceeded.Dimension)
		assert.False(t, exceeded.Class)
		assert.Equal(t, int64(4000), exceeded.Used)
		assert.Equal(t, int64(4000), exceeded.Limit)
		_, err = e.ledger.Admit(ctx, agentReq("a2"))
		require.True(t, errors.As(err, &exceeded), "%v", err)
		assert.Equal(t, DimensionCPU, exceeded.Dimension)
		assert.Equal(t, 8, e.activeRows(brokerA))
	})

	t.Run("pool memory exhausted while cpu remains", func(t *testing.T) {
		e := newEnv(t)
		b := mixedBudget()
		b.AllocatableCPUMillis = 100000                 // cpu is not the constraint
		e.setBudget(brokerA, b)                         // 8192 MiB usable
		for _, id := range []string{"d1", "d2", "d3"} { // 6144
			_, err := e.ledger.Admit(ctx, desktopReq(id))
			require.NoError(t, err)
		}
		_, err := e.ledger.Admit(ctx, agentReq("a1")) // 7168
		require.NoError(t, err)
		_, err = e.ledger.Admit(ctx, agentReq("a2")) // 8192, fits exactly
		require.NoError(t, err)
		var exceeded *ExceededError
		_, err = e.ledger.Admit(ctx, agentReq("a3"))
		require.True(t, errors.As(err, &exceeded), "%v", err)
		assert.Equal(t, DimensionMemory, exceeded.Dimension)
		assert.False(t, exceeded.Class)
		_, err = e.ledger.Admit(ctx, desktopReq("d4"))
		require.True(t, errors.As(err, &exceeded), "%v", err)
		assert.Equal(t, DimensionMemory, exceeded.Dimension)
	})

	t.Run("desktop count ceiling leaves agents admissible", func(t *testing.T) {
		e := newEnv(t)
		b := mixedBudget()
		b.Desktops.MaxCount = 1
		e.setBudget(brokerA, b)
		_, err := e.ledger.Admit(ctx, desktopReq("d1"))
		require.NoError(t, err)
		var exceeded *ExceededError
		_, err = e.ledger.Admit(ctx, desktopReq("d2"))
		require.True(t, errors.As(err, &exceeded), "%v", err)
		assert.Equal(t, DimensionCount, exceeded.Dimension)
		assert.True(t, exceeded.Class)
		assert.Equal(t, budget.KindDesktop, exceeded.Kind)
		assert.Equal(t, int64(1), exceeded.Limit)
		_, err = e.ledger.Admit(ctx, agentReq("a1"))
		require.NoError(t, err, "the desktop ceiling does not bound agents")
		// A replay of the admitted desktop is still fine at the ceiling.
		res, err := e.ledger.Admit(ctx, desktopReq("d1"))
		require.NoError(t, err)
		assert.Equal(t, OutcomeReplayed, res.Outcome)
	})

	t.Run("class partition within the pool", func(t *testing.T) {
		e := newEnv(t)
		b := mixedBudget()
		b.Desktops.MaxCPUMillis = 1500 // one desktop fits, two do not, pool has 4000
		b.Agents.MaxMemoryMiB = 1024   // one agent fits by memory
		b.Agents.MaxCount = 5
		e.setBudget(brokerA, b)
		_, err := e.ledger.Admit(ctx, desktopReq("d1"))
		require.NoError(t, err)
		var exceeded *ExceededError
		_, err = e.ledger.Admit(ctx, desktopReq("d2"))
		require.True(t, errors.As(err, &exceeded), "%v", err)
		assert.Equal(t, DimensionCPU, exceeded.Dimension)
		assert.True(t, exceeded.Class)
		assert.Equal(t, int64(1500), exceeded.Limit)
		_, err = e.ledger.Admit(ctx, agentReq("a1"))
		require.NoError(t, err)
		_, err = e.ledger.Admit(ctx, agentReq("a2"))
		require.True(t, errors.As(err, &exceeded), "%v", err)
		assert.Equal(t, DimensionMemory, exceeded.Dimension)
		assert.True(t, exceeded.Class)
		assert.Equal(t, budget.KindAgent, exceeded.Kind)
		assert.Equal(t, 4, e.activeRows(brokerA))
	})

	t.Run("agent count ceiling when set", func(t *testing.T) {
		e := newEnv(t)
		b := mixedBudget()
		b.Agents.MaxCount = 1
		e.setBudget(brokerA, b)
		_, err := e.ledger.Admit(ctx, agentReq("a1"))
		require.NoError(t, err)
		var exceeded *ExceededError
		_, err = e.ledger.Admit(ctx, agentReq("a2"))
		require.True(t, errors.As(err, &exceeded), "%v", err)
		assert.Equal(t, DimensionCount, exceeded.Dimension)
		_, err = e.ledger.Admit(ctx, desktopReq("d1"))
		require.NoError(t, err)
	})

	t.Run("release frees the unit", func(t *testing.T) {
		e := newEnv(t)
		for _, id := range []string{"d1", "d2", "d3", "d4"} {
			_, err := e.ledger.Admit(ctx, desktopReq(id))
			require.NoError(t, err)
		}
		_, err := e.ledger.Admit(ctx, desktopReq("d5"))
		assert.True(t, errors.Is(err, store.ErrQuotaExceeded))
		released, err := e.ledger.Release(ctx, brokerA, budget.KindDesktop, "d2")
		require.NoError(t, err)
		assert.True(t, released)
		_, err = e.ledger.Admit(ctx, desktopReq("d5"))
		require.NoError(t, err)
	})
}

func TestAdmit_Drain(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()

	first, err := e.ledger.Admit(ctx, desktopReq("d1"))
	require.NoError(t, err)

	e.draining.Store(brokerA, struct{}{})
	_, err = e.ledger.Admit(ctx, desktopReq("d2"))
	assert.True(t, errors.Is(err, ErrBrokerDraining), "%v", err)
	_, err = e.ledger.Admit(ctx, agentReq("a1"))
	assert.True(t, errors.Is(err, ErrBrokerDraining), "%v", err)
	assert.Equal(t, 2, e.activeRows(brokerA), "drain charges nothing")

	// Accepted work is honored: its retry replays and its release works.
	again, err := e.ledger.Admit(ctx, desktopReq("d1"))
	require.NoError(t, err)
	assert.Equal(t, OutcomeReplayed, again.Outcome)
	assert.Equal(t, first.CPU.ID, again.CPU.ID)
	released, err := e.ledger.Release(ctx, brokerA, budget.KindDesktop, "d1")
	require.NoError(t, err)
	assert.True(t, released)

	// Another broker is unaffected by this broker's drain.
	e.setBudget(brokerB, mixedBudget())
	_, err = e.ledger.Admit(ctx, AdmitRequest{BrokerID: brokerB, Kind: budget.KindDesktop, ResourceID: "d9"})
	require.NoError(t, err)

	// A drain check error fails closed.
	e.draining.Delete(brokerA)
	e2 := newEnv(t, func(c *Config) {
		c.Drain = func(context.Context, store.Store, string, budget.WorkloadKind) (bool, error) {
			return false, errors.New("drain state unavailable")
		}
	})
	_, err = e2.ledger.Admit(ctx, desktopReq("d1"))
	require.Error(t, err)
	assert.False(t, errors.Is(err, ErrBrokerDraining))
	assert.Equal(t, 0, e2.activeRows(brokerA))

	// nil checker: never draining.
	e3 := newEnv(t, func(c *Config) { c.Drain = nil })
	_, err = e3.ledger.Admit(ctx, desktopReq("d1"))
	require.NoError(t, err)
}

// TestAdmit_DrainRaceOrderings runs reserve-then-drain and drain-then-reserve
// concurrently many times: a drain set before the admission transaction
// refuses, one set after it admits, and no run charges one dimension only.
func TestAdmit_DrainRaceOrderings(t *testing.T) {
	e := newEnv(t)
	b := mixedBudget()
	b.AllocatableCPUMillis = 1_000_000
	b.AllocatableMemoryMiB = 1_000_000
	b.Desktops.MaxCount = 1000
	e.setBudget(brokerA, b)
	ctx := context.Background()

	const rounds = 40
	var admitted, drained atomic.Int64
	for i := 0; i < rounds; i++ {
		id := fmt.Sprintf("d%d", i)
		e.draining.Delete(brokerA)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, err := e.ledger.Admit(ctx, desktopReq(id))
			switch {
			case err == nil:
				admitted.Add(1)
			case errors.Is(err, ErrBrokerDraining):
				drained.Add(1)
			default:
				t.Errorf("unexpected error: %v", err)
			}
		}()
		go func() {
			defer wg.Done()
			e.draining.Store(brokerA, struct{}{})
		}()
		wg.Wait()
	}
	assert.Equal(t, int64(rounds), admitted.Load()+drained.Load())
	u := e.usage(brokerA)
	assert.Equal(t, admitted.Load(), u.Desktops.Count)
	assert.Equal(t, admitted.Load()*1000, u.Pool.CPUMillis)
	assert.Equal(t, admitted.Load()*2048, u.Pool.MemoryMiB)
	assert.Equal(t, int(admitted.Load())*2, e.activeRows(brokerA), "every admitted desktop holds exactly two rows")
}

// raceForLastUnit races n goroutines of each kind for the last unit of one
// dimension and asserts exactly one wins.
func raceForLastUnit(t *testing.T, e *env, desktops, agents int, dim Dimension, check func(Usage)) {
	t.Helper()
	ctx := context.Background()
	var wg sync.WaitGroup
	var winners, refused atomic.Int64
	var winnerKind atomic.Value
	run := func(req AdmitRequest) {
		defer wg.Done()
		res, err := e.ledger.Admit(ctx, req)
		if err == nil {
			if res.Outcome != OutcomeAdmitted {
				t.Errorf("%s: outcome %s", req.ResourceID, res.Outcome)
			}
			winners.Add(1)
			winnerKind.Store(req.Kind)
			return
		}
		var exceeded *ExceededError
		if !errors.As(err, &exceeded) || exceeded.Dimension != dim || exceeded.Class {
			t.Errorf("%s: want pool %s exceeded, got %v", req.ResourceID, dim, err)
			return
		}
		refused.Add(1)
	}
	start := make(chan struct{})
	for i := 0; i < desktops; i++ {
		wg.Add(1)
		go func(i int) { <-start; run(desktopReq(fmt.Sprintf("race-d%d", i))) }(i)
	}
	for i := 0; i < agents; i++ {
		wg.Add(1)
		go func(i int) { <-start; run(agentReq(fmt.Sprintf("race-a%d", i))) }(i)
	}
	close(start)
	wg.Wait()
	assert.Equal(t, int64(1), winners.Load(), "exactly one fits")
	assert.Equal(t, int64(desktops+agents-1), refused.Load())
	check(e.usage(brokerA))
	t.Logf("winner kind: %v", winnerKind.Load())
}

// TestAdmit_RaceLastCPUUnit: a broker with exactly one 1000m unit of CPU left
// (memory plentiful), raced by desktops and agents together and by
// desktops alone. Exactly one wins and the pool never exceeds usable.
func TestAdmit_RaceLastCPUUnit(t *testing.T) {
	ctx := context.Background()
	t.Run("agent vs desktop", func(t *testing.T) {
		e := newEnv(t)
		b := mixedBudget()
		b.AllocatableMemoryMiB = 1_000_000 // memory is not the constraint
		b.Desktops.MaxCount = 100
		e.setBudget(brokerA, b) // 4000m usable
		for _, id := range []string{"d1", "d2", "d3"} {
			_, err := e.ledger.Admit(ctx, desktopReq(id))
			require.NoError(t, err)
		}
		raceForLastUnit(t, e, 8, 8, DimensionCPU, func(u Usage) {
			assert.Equal(t, int64(4000), u.Pool.CPUMillis)
			assert.Contains(t, []int64{3*2048 + 2048, 3*2048 + 1024}, u.Pool.MemoryMiB)
			assert.Equal(t, int64(4), u.Desktops.Count+u.Agents.Count)
		})
	})
	t.Run("desktop vs desktop", func(t *testing.T) {
		e := newEnv(t)
		b := mixedBudget()
		b.AllocatableMemoryMiB = 1_000_000
		b.Desktops.MaxCount = 100
		e.setBudget(brokerA, b)
		for _, id := range []string{"d1", "d2", "d3"} {
			_, err := e.ledger.Admit(ctx, desktopReq(id))
			require.NoError(t, err)
		}
		raceForLastUnit(t, e, 16, 0, DimensionCPU, func(u Usage) {
			assert.Equal(t, budget.Charge{CPUMillis: 4000, MemoryMiB: 4 * 2048}, u.Pool)
		})
	})
}

// TestAdmit_RaceLastMemoryUnit: a broker with exactly 1024 MiB left (CPU
// plentiful; a desktop needs 2048 and an agent 1024, so only an agent can
// win the mixed race and no desktop can, while two desktops racing for 2048
// admit exactly one).
func TestAdmit_RaceLastMemoryUnit(t *testing.T) {
	ctx := context.Background()
	t.Run("agent vs desktop", func(t *testing.T) {
		e := newEnv(t)
		b := mixedBudget()
		b.AllocatableCPUMillis = 1_000_000
		b.AllocatableMemoryMiB = 9216 // 7168 usable after 2048 headroom
		b.Desktops.MaxCount = 100
		e.setBudget(brokerA, b)
		for _, id := range []string{"d1", "d2", "d3"} { // 6144
			_, err := e.ledger.Admit(ctx, desktopReq(id))
			require.NoError(t, err)
		}
		// 1024 left: a desktop (2048) never fits, an agent (1024) does once.
		var wg sync.WaitGroup
		var agentWins, desktopWins, refused atomic.Int64
		start := make(chan struct{})
		for i := 0; i < 8; i++ {
			wg.Add(2)
			go func(i int) {
				defer wg.Done()
				<-start
				_, err := e.ledger.Admit(ctx, agentReq(fmt.Sprintf("race-a%d", i)))
				if err == nil {
					agentWins.Add(1)
					return
				}
				var exceeded *ExceededError
				if assert.True(t, errors.As(err, &exceeded), "%v", err) {
					assert.Equal(t, DimensionMemory, exceeded.Dimension)
				}
				refused.Add(1)
			}(i)
			go func(i int) {
				defer wg.Done()
				<-start
				_, err := e.ledger.Admit(ctx, desktopReq(fmt.Sprintf("race-d%d", i)))
				if err == nil {
					desktopWins.Add(1)
					return
				}
				var exceeded *ExceededError
				if assert.True(t, errors.As(err, &exceeded), "%v", err) {
					assert.Equal(t, DimensionMemory, exceeded.Dimension)
				}
				refused.Add(1)
			}(i)
		}
		close(start)
		wg.Wait()
		assert.Equal(t, int64(1), agentWins.Load())
		assert.Equal(t, int64(0), desktopWins.Load())
		assert.Equal(t, int64(15), refused.Load())
		assert.Equal(t, budget.Charge{CPUMillis: 4000, MemoryMiB: 7168}, e.usage(brokerA).Pool)
	})
	t.Run("desktop vs desktop", func(t *testing.T) {
		e := newEnv(t)
		b := mixedBudget()
		b.AllocatableCPUMillis = 1_000_000
		b.AllocatableMemoryMiB = 10240 // 8192 usable
		b.Desktops.MaxCount = 100
		e.setBudget(brokerA, b)
		for _, id := range []string{"d1", "d2", "d3"} { // 6144, 2048 left
			_, err := e.ledger.Admit(ctx, desktopReq(id))
			require.NoError(t, err)
		}
		raceForLastUnit(t, e, 16, 0, DimensionMemory, func(u Usage) {
			assert.Equal(t, budget.Charge{CPUMillis: 4000, MemoryMiB: 8192}, u.Pool)
		})
	})
	t.Run("agent vs agent", func(t *testing.T) {
		e := newEnv(t)
		b := mixedBudget()
		b.AllocatableCPUMillis = 1_000_000
		b.AllocatableMemoryMiB = 9216 // 7168 usable
		b.Desktops.MaxCount = 100
		e.setBudget(brokerA, b)
		for _, id := range []string{"d1", "d2", "d3"} { // 6144, 1024 left
			_, err := e.ledger.Admit(ctx, desktopReq(id))
			require.NoError(t, err)
		}
		raceForLastUnit(t, e, 0, 16, DimensionMemory, func(u Usage) {
			assert.Equal(t, budget.Charge{CPUMillis: 4000, MemoryMiB: 7168}, u.Pool)
		})
	})
}

// TestAdmit_RaceSameIdentity: concurrent retries of one identity charge it
// once; every caller sees the same rows.
func TestAdmit_RaceSameIdentity(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	var wg sync.WaitGroup
	var admitted, replayed atomic.Int64
	ids := make(chan string, 32)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := e.ledger.Admit(ctx, desktopReq("d1"))
			if !assert.NoError(t, err) {
				return
			}
			ids <- res.CPU.ID
			switch res.Outcome {
			case OutcomeAdmitted:
				admitted.Add(1)
			case OutcomeReplayed:
				replayed.Add(1)
			}
		}()
	}
	wg.Wait()
	close(ids)
	assert.Equal(t, int64(1), admitted.Load())
	assert.Equal(t, int64(15), replayed.Load())
	first := ""
	for id := range ids {
		if first == "" {
			first = id
		}
		assert.Equal(t, first, id)
	}
	assert.Equal(t, 2, e.activeRows(brokerA))

	// Concurrent releases release once.
	var released atomic.Int64
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok, err := e.ledger.Release(ctx, brokerA, budget.KindDesktop, "d1")
			if assert.NoError(t, err) && ok {
				released.Add(1)
			}
		}()
	}
	wg.Wait()
	assert.Equal(t, int64(1), released.Load())
	assert.Equal(t, 0, e.activeRows(brokerA))
}

// failSecondWrite wraps a store so the second CreateUsageReservation inside
// the next transaction fails, simulating a crash between the CPU and the
// memory write.
type failSecondWrite struct {
	store.Store
	writes atomic.Int64
	armed  atomic.Bool
}

type failingTx struct {
	store.Store
	p *failSecondWrite
}

func (f *failSecondWrite) WithTx(ctx context.Context, fn func(tx store.Store) error) error {
	return f.Store.WithTx(ctx, func(tx store.Store) error { return fn(&failingTx{Store: tx, p: f}) })
}

func (t *failingTx) CreateUsageReservation(ctx context.Context, r *store.UsageReservation) (*store.UsageReservation, error) {
	if t.p.armed.Load() && t.p.writes.Add(1) == 2 {
		return nil, errors.New("injected failure between the cpu and memory writes")
	}
	return t.Store.CreateUsageReservation(ctx, r)
}

func TestAdmit_InjectedFailureBetweenWritesLeavesNothing(t *testing.T) {
	raw := entadapter.NewCompositeStore(enttest.NewClient(t))
	wrapped := &failSecondWrite{Store: raw}
	ctx := context.Background()
	require.NoError(t, SeedLimitDefinitions(ctx, wrapped))
	l, err := New(Config{Store: wrapped, Budgets: func(context.Context, string) (*budget.BrokerBudget, error) { return mixedBudget(), nil }})
	require.NoError(t, err)

	wrapped.armed.Store(true)
	_, err = l.Admit(ctx, desktopReq("d1"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "injected failure")
	wrapped.armed.Store(false)

	defs, err := loadDefinitions(ctx, raw)
	require.NoError(t, err)
	for _, def := range []*store.LimitDefinition{defs.cpu, defs.mem} {
		rows, err := raw.ListActiveReservations(ctx, def.ID, store.QuotaScopeBroker, brokerA)
		require.NoError(t, err)
		assert.Empty(t, rows, "%s: the cpu charge was rolled back with the failed memory charge", def.Name)
	}
	u, err := l.Usage(ctx, brokerA)
	require.NoError(t, err)
	assert.Zero(t, u.Pool)

	// The identity is not poisoned: the next attempt admits cleanly.
	res, err := l.Admit(ctx, desktopReq("d1"))
	require.NoError(t, err)
	assert.Equal(t, OutcomeAdmitted, res.Outcome)
}

// TestLedger_OlderReaderTolerance pins what readers built before this
// ledger see (pkg/hub handlers_quota.go at main): the definitions list two
// extra system rows; the system-scope reservation reads that the usage
// summary, usage-by-limit and my-usage default branches issue find none of
// the broker-scoped charges; the legacy agent definition and its reservations
// are untouched; the rows have the shape the admin UI already renders.
func TestLedger_OlderReaderTolerance(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	legacy, err := e.st.CreateLimitDefinition(ctx, &store.LimitDefinition{
		Name: store.LimitMaxAgentsPerBroker, ResourceType: "agent", Unit: "count", DefaultValue: 100, System: true,
	})
	require.NoError(t, err)
	_, err = e.st.CreateUsageReservation(ctx, &store.UsageReservation{
		LimitDefinitionID: legacy.ID, SubjectID: brokerA, ScopeType: store.QuotaScopeBroker, ScopeID: brokerA,
		ResourceID: "agent-row-id", Reserved: 1,
	})
	require.NoError(t, err)

	_, err = e.ledger.Admit(ctx, desktopReq("d1"))
	require.NoError(t, err)
	_, err = e.ledger.Admit(ctx, agentReq("a1"))
	require.NoError(t, err)

	defs, err := e.st.ListLimitDefinitions(ctx)
	require.NoError(t, err)
	require.Len(t, defs, 3)
	for _, def := range defs {
		assert.NotEmpty(t, def.Name)
		assert.NotEmpty(t, def.ResourceType)
		assert.NotEmpty(t, def.Unit)
		assert.True(t, def.System)
		if !IsBudgetLimit(def.Name) {
			continue
		}
		assert.False(t, store.IsUsageBudgetResourceType(def.ResourceType),
			"not a tokenomics budget: an older listLimitDefinitions passes it through unfiltered")
		// getUsageSummary / getUsageByLimit default branch at main.
		rows, err := e.st.ListActiveReservations(ctx, def.ID, store.QuotaScopeSystem, "")
		require.NoError(t, err)
		assert.Empty(t, rows, "%s: system-scope reads see no broker-scoped charge", def.Name)
		// getMyUsage at main: per-user count at system scope.
		n, err := e.st.CountActiveReservations(ctx, def.ID, "some-user", store.QuotaScopeSystem, "")
		require.NoError(t, err)
		assert.Zero(t, n)
		// ResolveEffectiveLimit at main: no bindings, default 0 (shown as unlimited).
		bindings, err := e.st.ListEntitlementBindings(ctx, def.ID)
		require.NoError(t, err)
		assert.Empty(t, bindings)
		assert.Zero(t, def.DefaultValue)
	}

	// ReconcileStaleBrokerQuotaReservations at main reads only the legacy
	// definition's broker rows: the budget rows are not in that set, and
	// the legacy row is not in the budget's.
	legacyRows, err := e.st.ListActiveReservationsByScopeType(ctx, legacy.ID, store.QuotaScopeBroker)
	require.NoError(t, err)
	require.Len(t, legacyRows, 1)
	assert.Equal(t, "agent-row-id", legacyRows[0].ResourceID)
	u := e.usage(brokerA)
	assert.Equal(t, budget.Charge{CPUMillis: 2000, MemoryMiB: 3072}, u.Pool)
	count, err := e.st.CountActiveReservations(ctx, legacy.ID, brokerA, store.QuotaScopeBroker, brokerA)
	require.NoError(t, err)
	assert.Equal(t, int64(1), count, "the count-only quota is unchanged by budget charges")

	// A releasing sweep keyed by a budget row's resource ID cannot hit an
	// agent row, and vice versa: the keys are kind-prefixed.
	require.NoError(t, e.st.ReleaseReservationsByResource(ctx, "a1"))
	assert.Equal(t, 4, e.activeRows(brokerA), "an unprefixed agent ID releases no budget row")
}
