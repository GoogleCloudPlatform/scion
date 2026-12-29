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

// Package brokerbudget is the Hub-side durable ledger for the shared CPU and
// memory budget of a mixed Runtime Broker (ptone/scion#12807): one broker
// hosting desktops next to agents. It admits a workload by charging both
// dimensions on usage_reservations in one database transaction under one
// broker-scoped serialization boundary (an in-process broker mutex plus the
// transaction-scoped advisory lock store.LockBrokerBudget), so a competing
// agent and desktop can never both take the last unit of either dimension
// and a crash can never strand a one-dimension charge.
//
// The ledger fails closed: no configured budget, an invalid budget, a
// missing limit definition, a disabled enforcement switch, a draining
// broker or a lock failure all refuse a desktop. An agent on a broker with
// no shared budget is a legacy agent-only launch and is reported as such,
// unchanged, so the count-only max_agents_per_broker quota keeps governing
// it. The capacity itself (pkg/desktop/budget.BrokerBudget) is configuration
// supplied by the resolver, never the limit definition's default value.
package brokerbudget

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/desktop/budget"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// BudgetResolver returns the shared budget configured for brokerID, or nil
// when the broker has none (a legacy agent-only broker). An error refuses
// admission.
type BudgetResolver func(ctx context.Context, brokerID string) (*budget.BrokerBudget, error)

// DrainChecker reports whether brokerID is draining workloads of kind. It
// is evaluated inside the admission transaction, under the broker
// serialization boundary, with the transactional store, so an operator-set
// drain persisted in the database is read in the same snapshot that the
// charge is written in. A nil checker means no broker drains. The kind lets
// a drain of one workload class (the desktopDrain setting drains desktops)
// leave the other class admissible.
type DrainChecker func(ctx context.Context, tx store.Store, brokerID string, kind budget.WorkloadKind) (bool, error)

// Config configures a Ledger.
type Config struct {
	Store  store.Store
	Logger *slog.Logger
	// Budgets resolves the per-broker budget. Required.
	Budgets BudgetResolver
	// Drain is the drain check evaluated inside the admission boundary.
	Drain DrainChecker
	// Enforced reports whether broker quota enforcement is on. nil means
	// enforced (the fail-safe default, as QuotaService); a false return
	// refuses every shared-budget admission rather than admitting
	// unchecked.
	Enforced func() bool
	// AgentsHoldingCapacity lists the agents on a broker that hold broker
	// capacity, for ReconcileBroker to charge agents that have no charge
	// yet. nil (this slice) leaves uncharged agents to the count-only
	// quota; the agent-charging slice (S5) sets it so startup
	// reconciliation covers both classes without redesign.
	AgentsHoldingCapacity func(ctx context.Context, tx store.Store, brokerID string) ([]*store.Agent, error)
	// AgentHoldsCapacity decides, for ReconcileBroker, whether a charged
	// agent row on the broker still holds broker capacity: the hub supplies
	// the count quota's own predicate evaluated at the store clock and in
	// the count quota's accounting mode (a pre-dispatch "created" row holds
	// capacity while any live hub replica still reserves before dispatch),
	// so a budget charge is never released while the count slot of the
	// same launch is live. nil means store.AgentHoldsBrokerCapacity.
	AgentHoldsCapacity func(ctx context.Context, tx store.Store, a *store.Agent) (bool, error)
	// CountSlotHeld reports whether agentID holds a live count-quota
	// reservation on brokerID (read through tx). A charge whose agent row
	// holds no capacity by AgentHoldsCapacity is still kept while such a
	// reservation exists, in either accounting mode and however old the
	// charge is: the count slot is the launch's own evidence that it is
	// still accounted for, and the count sweep releases both by the same
	// rules. nil never finds one.
	CountSlotHeld func(ctx context.Context, tx store.Store, brokerID, agentID string) (bool, error)
	// AgentRequest returns the resource request the hub knows for an agent
	// (its own resources over the hub defaults), so ReconcileBroker charges
	// or repairs an agent at max(agent default, request), as Admit would
	// have. nil charges the agent default; an error is logged and charges
	// the default too (a floor, never less).
	AgentRequest func(ctx context.Context, a *store.Agent) (budget.Request, error)
	// BudgetVersion returns an opaque version of brokerID's budget
	// configuration (for the settings document, its revision). Together
	// with the budget's content it keys per-broker readiness: a changed
	// version means the broker is reconciled again before it admits, even
	// when the budget was removed and re-added unchanged, and on every hub
	// replica. nil keys readiness on the budget's content alone.
	BudgetVersion func(ctx context.Context, brokerID string) (string, error)
	// AbsenceConfirmer positively confirms that the broker holds no
	// allocation for a charged workload whose desktop or agent row does
	// not exist (the charge precedes the row, so a missing row alone
	// proves nothing). Only a confirmed absence releases such a charge;
	// nil never confirms, and a (false, nil) answer means "not known". A
	// confirmation must rest on what the broker did itself in its current
	// run, never on the workload being missing from its memory: after a
	// broker restart or a lost create reply the charge is uncertain and
	// stays (reported Unresolved) until an authoritative inspection
	// settles it (ptone/scion#13120).
	AbsenceConfirmer func(ctx context.Context, brokerID string, kind budget.WorkloadKind, id string) (bool, error)
	// Now is the clock ReconcileBroker ages unresolved charges with for
	// its PendingGrace diagnostic. nil means time.Now.
	Now func() time.Time
}

// Ledger admits and releases workload charges against a broker budget.
type Ledger struct {
	st      store.Store
	logger  *slog.Logger
	budgets BudgetResolver
	drain   DrainChecker
	enforce func() bool

	agentsHoldingCapacity func(ctx context.Context, tx store.Store, brokerID string) ([]*store.Agent, error)
	agentHoldsCapacity    func(ctx context.Context, tx store.Store, a *store.Agent) (bool, error)
	countSlotHeld         func(ctx context.Context, tx store.Store, brokerID, agentID string) (bool, error)
	agentRequest          func(ctx context.Context, a *store.Agent) (budget.Request, error)
	budgetVersion         func(ctx context.Context, brokerID string) (string, error)
	absenceConfirmer      func(ctx context.Context, brokerID string, kind budget.WorkloadKind, id string) (bool, error)
	now                   func() time.Time

	mu          sync.Mutex
	brokerLocks map[string]*brokerLock

	// reconciled maps a broker to the budget fingerprint its charges were
	// last reconciled under; reconcileMu serializes reconciliation runs.
	reconcileMu  sync.Mutex
	reconciledMu sync.Mutex
	reconciled   map[string]string
}

// brokerLock is one broker's in-process admission mutex with a holder
// count, so the map entry is dropped when no caller holds or waits on it
// and the map never grows with the number of broker IDs ever seen.
type brokerLock struct {
	mu   sync.Mutex
	refs int
}

// New returns a Ledger or an error when Store or Budgets is missing.
func New(cfg Config) (*Ledger, error) {
	if cfg.Store == nil {
		return nil, errors.New("brokerbudget: store is required")
	}
	if cfg.Budgets == nil {
		return nil, errors.New("brokerbudget: budget resolver is required")
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default().With("component", "brokerbudget")
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	return &Ledger{
		st:      cfg.Store,
		logger:  logger,
		budgets: cfg.Budgets,
		drain:   cfg.Drain,
		enforce: cfg.Enforced,

		agentsHoldingCapacity: cfg.AgentsHoldingCapacity,
		agentHoldsCapacity:    cfg.AgentHoldsCapacity,
		countSlotHeld:         cfg.CountSlotHeld,
		agentRequest:          cfg.AgentRequest,
		budgetVersion:         cfg.BudgetVersion,
		absenceConfirmer:      cfg.AbsenceConfirmer,
		now:                   now,
		brokerLocks:           make(map[string]*brokerLock),
		reconciled:            make(map[string]string),
	}, nil
}

// AdmitRequest asks to charge one workload against a broker budget.
type AdmitRequest struct {
	BrokerID string
	Kind     budget.WorkloadKind
	// ResourceID is the immutable launch identity: the desktop ID or the
	// agent ID. A retry with the same identity on the same broker returns
	// the existing outcome.
	ResourceID string
	// Request is the explicit per-launch resource request; zero means the
	// class default in that dimension.
	Request budget.Request
}

// Outcome classifies an admission.
type Outcome string

const (
	// OutcomeAdmitted charged the workload now.
	OutcomeAdmitted Outcome = "admitted"
	// OutcomeReplayed found the workload already charged on this broker and
	// charged nothing more.
	OutcomeReplayed Outcome = "replayed"
	// OutcomeLegacy is an agent on a broker with no shared budget: nothing
	// is charged and the caller keeps the legacy count-only quota path.
	OutcomeLegacy Outcome = "legacy"
)

// AdmitResult is the outcome of Admit.
type AdmitResult struct {
	Outcome Outcome
	// Charge is the admitted charge (on replay, the charge admitted
	// originally, never repriced). Zero for OutcomeLegacy.
	Charge budget.Charge
	// ResourceKey is the ledger resource key. Empty for OutcomeLegacy.
	ResourceKey string
	// CPU and Memory are the ledger rows. nil for OutcomeLegacy.
	CPU    *store.UsageReservation
	Memory *store.UsageReservation
}

// Dimension names a budget dimension in an ExceededError.
type Dimension string

const (
	DimensionCPU    Dimension = "cpu"
	DimensionMemory Dimension = "memory"
	DimensionCount  Dimension = "count"
)

// definitions holds the two budget limit definitions.
type definitions struct {
	cpu *store.LimitDefinition
	mem *store.LimitDefinition
}

// Admit charges req against its broker's shared budget, or refuses. It
// takes the broker's in-process mutex, then inside one WithTx transaction
// takes the transaction-scoped broker advisory lock and, in order: resolves
// both limit definitions (missing: ErrLimitDefinitionMissing); looks for an
// existing charge of the same resource key (both rows on this broker: the
// existing outcome, charged nothing more, even while draining, since it is
// accepted work; a partial pair, another broker, or an explicit request
// larger than the admitted charge: ErrReservationConflict); evaluates the
// drain check (ErrBrokerDraining); reads the pool and class aggregates of
// both dimensions and compares them with the usable budget, the class
// partition and the class count ceiling (*ExceededError); and inserts the
// CPU and memory rows. Any error rolls the whole transaction back, so the
// two rows exist together or not at all.
//
// Before the transaction, a broker with no budget refuses a desktop with
// ErrCapacityUnknown and reports an agent as OutcomeLegacy; an invalid
// budget is ErrCapacityUnknown for both kinds; an off enforcement switch is
// ErrEnforcementDisabled; a malformed request wraps store.ErrInvalidInput;
// a broker whose charges have not been reconciled under its current budget
// configuration (startup, a budget added, changed or re-added) is
// reconciled first (ReconcileBroker) and refused with ErrReconcilePending
// when that fails.
func (l *Ledger) Admit(ctx context.Context, req AdmitRequest) (AdmitResult, error) {
	if req.BrokerID == "" {
		return AdmitResult{}, fmt.Errorf("%w: broker ID is required", store.ErrInvalidInput)
	}
	key, err := budget.ResourceKey(req.Kind, req.ResourceID)
	if err != nil {
		return AdmitResult{}, fmt.Errorf("%w: %v", store.ErrInvalidInput, err)
	}
	if err := req.Request.Validate(); err != nil {
		return AdmitResult{}, fmt.Errorf("%w: %v", store.ErrInvalidInput, err)
	}
	b, err := l.budgets(ctx, req.BrokerID)
	if err != nil {
		return AdmitResult{}, fmt.Errorf("%w: broker %s: resolve budget: %v", ErrCapacityUnknown, req.BrokerID, err)
	}
	if b == nil {
		if req.Kind == budget.KindAgent {
			return AdmitResult{Outcome: OutcomeLegacy}, nil
		}
		return AdmitResult{}, fmt.Errorf("%w: broker %s has no shared budget", ErrCapacityUnknown, req.BrokerID)
	}
	if err := b.Validate(); err != nil {
		return AdmitResult{}, fmt.Errorf("%w: broker %s: %v", ErrCapacityUnknown, req.BrokerID, err)
	}
	if !l.isEnforced() {
		return AdmitResult{}, fmt.Errorf("%w: broker %s", ErrEnforcementDisabled, req.BrokerID)
	}
	// A shared budget admits nothing before the broker's charges have been
	// reconciled with the desktop and agent records under this budget
	// configuration; legacy brokers, handled above, are not gated.
	if err := l.ensureBrokerReconciled(ctx, req.BrokerID, b); err != nil {
		return AdmitResult{}, err
	}
	charge, err := b.ChargeFor(req.Kind, req.Request)
	if err != nil {
		return AdmitResult{}, fmt.Errorf("%w: %v", store.ErrInvalidInput, err)
	}

	unlock := l.lockBroker(req.BrokerID)
	defer unlock()

	var res AdmitResult
	err = l.st.WithTx(ctx, func(tx store.Store) error {
		if err := tx.LockBrokerBudget(ctx, req.BrokerID); err != nil {
			return fmt.Errorf("brokerbudget: lock broker %s: %w", req.BrokerID, err)
		}
		defs, err := loadDefinitions(ctx, tx)
		if err != nil {
			return err
		}
		held, err := l.heldCharge(ctx, tx, defs, req, key)
		if err != nil {
			return err
		}
		if held != nil {
			res = *held
			return nil
		}
		if l.drain != nil {
			draining, err := l.drain(ctx, tx, req.BrokerID, req.Kind)
			if err != nil {
				return fmt.Errorf("brokerbudget: drain check for broker %s: %w", req.BrokerID, err)
			}
			if draining {
				return fmt.Errorf("%w: broker %s", ErrBrokerDraining, req.BrokerID)
			}
		}
		if err := checkCapacity(ctx, tx, defs, b, req, charge); err != nil {
			return err
		}
		cpuRow, err := insertRow(ctx, tx, defs.cpu.ID, req.BrokerID, key, charge.CPUMillis)
		if err != nil {
			return err
		}
		memRow, err := insertRow(ctx, tx, defs.mem.ID, req.BrokerID, key, charge.MemoryMiB)
		if err != nil {
			return err
		}
		res = AdmitResult{Outcome: OutcomeAdmitted, Charge: charge, ResourceKey: key, CPU: cpuRow, Memory: memRow}
		return nil
	})
	if err != nil {
		return AdmitResult{}, err
	}
	l.logger.Debug("broker budget admission",
		"broker_id", req.BrokerID, "kind", req.Kind, "resource_id", req.ResourceID,
		"outcome", res.Outcome, "cpu_millis", res.Charge.CPUMillis, "memory_mib", res.Charge.MemoryMiB)
	return res, nil
}

// heldCharge classifies an existing charge of key: nil when there is none,
// the replayed outcome when both rows are held on this broker, else an
// error. Rows are read in the transaction, under the broker lock.
func (l *Ledger) heldCharge(ctx context.Context, tx store.Store, defs definitions, req AdmitRequest, key string) (*AdmitResult, error) {
	cpuRow, err := activeRow(ctx, tx, defs.cpu.ID, key)
	if err != nil {
		return nil, err
	}
	memRow, err := activeRow(ctx, tx, defs.mem.ID, key)
	if err != nil {
		return nil, err
	}
	switch {
	case cpuRow == nil && memRow == nil:
		return nil, nil
	case cpuRow == nil || memRow == nil:
		return nil, fmt.Errorf("%w: %s holds a charge in one dimension only (cpu=%v, memory=%v)",
			ErrReservationConflict, key, cpuRow != nil, memRow != nil)
	}
	for _, row := range []*store.UsageReservation{cpuRow, memRow} {
		if row.ScopeType != store.QuotaScopeBroker || row.ScopeID != req.BrokerID {
			return nil, fmt.Errorf("%w: %s is charged on broker %s, not %s", ErrReservationConflict, key, row.ScopeID, req.BrokerID)
		}
	}
	admitted := budget.Charge{CPUMillis: cpuRow.Reserved, MemoryMiB: memRow.Reserved}
	// A retry is never repriced by a changed default, but an explicit
	// request larger than the admitted charge is a different workload
	// under the same identity.
	if req.Request.CPUMillis > admitted.CPUMillis || req.Request.MemoryMiB > admitted.MemoryMiB {
		return nil, fmt.Errorf("%w: %s requests %+v above its admitted charge %+v",
			ErrReservationConflict, key, req.Request, admitted)
	}
	return &AdmitResult{Outcome: OutcomeReplayed, Charge: admitted, ResourceKey: key, CPU: cpuRow, Memory: memRow}, nil
}

// checkCapacity compares the active charges with the budget for one more
// workload of req's kind and charge.
func checkCapacity(ctx context.Context, tx store.Store, defs definitions, b *budget.BrokerBudget, req AdmitRequest, charge budget.Charge) error {
	usable := b.Usable()
	ceiling := b.Ceiling(req.Kind)
	prefix := budget.ResourceKeyPrefix(req.Kind)
	dims := []struct {
		dim     Dimension
		def     *store.LimitDefinition
		amount  int64
		pool    int64
		class   int64
		classOK bool
	}{
		{dim: DimensionCPU, def: defs.cpu, amount: charge.CPUMillis, pool: usable.CPUMillis, class: ceiling.MaxCPUMillis},
		{dim: DimensionMemory, def: defs.mem, amount: charge.MemoryMiB, pool: usable.MemoryMiB, class: ceiling.MaxMemoryMiB},
	}
	var classCount int64
	for i, d := range dims {
		poolAgg, err := tx.AggregateActiveReservations(ctx, d.def.ID, store.QuotaScopeBroker, req.BrokerID, "")
		if err != nil {
			return fmt.Errorf("brokerbudget: aggregate %s pool for broker %s: %w", d.dim, req.BrokerID, err)
		}
		classAgg, err := tx.AggregateActiveReservations(ctx, d.def.ID, store.QuotaScopeBroker, req.BrokerID, prefix)
		if err != nil {
			return fmt.Errorf("brokerbudget: aggregate %s class for broker %s: %w", d.dim, req.BrokerID, err)
		}
		if i == 0 {
			classCount = classAgg.Count
		}
		if next, ok := budget.AddCharge(poolAgg.Sum, d.amount); !ok || next > d.pool {
			return &ExceededError{BrokerID: req.BrokerID, Kind: req.Kind, Dimension: d.dim, Used: poolAgg.Sum, Requested: d.amount, Limit: d.pool}
		}
		if next, ok := budget.AddCharge(classAgg.Sum, d.amount); !ok || next > d.class {
			return &ExceededError{BrokerID: req.BrokerID, Kind: req.Kind, Dimension: d.dim, Class: true, Used: classAgg.Sum, Requested: d.amount, Limit: d.class}
		}
	}
	if ceiling.MaxCount > 0 && classCount+1 > ceiling.MaxCount {
		return &ExceededError{BrokerID: req.BrokerID, Kind: req.Kind, Dimension: DimensionCount, Class: true, Used: classCount, Requested: 1, Limit: ceiling.MaxCount}
	}
	return nil
}

// insertRow writes one ledger row. A unique-index violation means another
// writer charged the key between the held-charge read and here, which the
// broker lock excludes; it is reported as a conflict, never as success.
func insertRow(ctx context.Context, tx store.Store, limitDefID, brokerID, key string, amount int64) (*store.UsageReservation, error) {
	row, err := tx.CreateUsageReservation(ctx, &store.UsageReservation{
		LimitDefinitionID: limitDefID,
		SubjectID:         brokerID,
		ScopeType:         store.QuotaScopeBroker,
		ScopeID:           brokerID,
		ResourceID:        key,
		Reserved:          amount,
	})
	if err != nil {
		if errors.Is(err, store.ErrActiveReservationExists) {
			return nil, fmt.Errorf("%w: %s was charged concurrently", ErrReservationConflict, key)
		}
		return nil, fmt.Errorf("brokerbudget: charge %s on broker %s: %w", key, brokerID, err)
	}
	return row, nil
}

// Release releases the charge of (kind, resourceID) on brokerID: both rows
// in one transaction under the broker lock, once. It reports whether a
// charge was released; a second call, an unknown key or a charge held on
// another broker (a stale release after a move) releases nothing and
// reports false. Rows of another broker are left untouched.
func (l *Ledger) Release(ctx context.Context, brokerID string, kind budget.WorkloadKind, resourceID string) (released bool, err error) {
	if brokerID == "" {
		return false, fmt.Errorf("%w: broker ID is required", store.ErrInvalidInput)
	}
	key, err := budget.ResourceKey(kind, resourceID)
	if err != nil {
		return false, fmt.Errorf("%w: %v", store.ErrInvalidInput, err)
	}
	return l.releaseKey(ctx, brokerID, kind, resourceID, key, nil)
}

// ReleaseAgentIf releases agentID's agent charge on brokerID only if cond
// holds on the agent row, read and locked (store.LockAgentRows) inside the
// release transaction, under the broker lock: the shared-budget twin of
// store.ReleaseReservationIfAgent, so every conditional release site of the
// count-only quota (a stop, a suspend, a rollback after a failed dispatch,
// an idle release when a claim clears) releases the charge under the same
// condition on the same locked row. A missing agent row releases nothing
// unless cond.OnlyIfAgentAbsent is set. cond.Now, when zero, is the ledger
// clock. It reports whether a charge was released; a condition that does
// not hold or no charge is (false, nil).
func (l *Ledger) ReleaseAgentIf(ctx context.Context, brokerID, agentID string, cond store.AgentReleaseCond) (released bool, err error) {
	if brokerID == "" {
		return false, fmt.Errorf("%w: broker ID is required", store.ErrInvalidInput)
	}
	key, err := budget.ResourceKey(budget.KindAgent, agentID)
	if err != nil {
		return false, fmt.Errorf("%w: %v", store.ErrInvalidInput, err)
	}
	holds := func(tx store.Store) (bool, error) {
		if err := tx.LockAgentRows(ctx, []string{agentID}); err != nil {
			return false, fmt.Errorf("brokerbudget: lock agent %s: %w", agentID, err)
		}
		row, err := tx.GetAgent(ctx, agentID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return cond.OnlyIfAgentAbsent, nil
			}
			return false, fmt.Errorf("brokerbudget: read agent %s: %w", agentID, err)
		}
		now := cond.Now
		if now.IsZero() {
			now = l.now()
		}
		return cond.HoldsAt(row, now), nil
	}
	return l.releaseKey(ctx, brokerID, budget.KindAgent, agentID, key, holds)
}

// releaseKey releases key's rows on brokerID in one transaction under the
// broker lock, after cond (when set) holds inside that transaction.
func (l *Ledger) releaseKey(ctx context.Context, brokerID string, kind budget.WorkloadKind, resourceID, key string, cond func(tx store.Store) (bool, error)) (released bool, err error) {
	unlock := l.lockBroker(brokerID)
	defer unlock()

	err = l.st.WithTx(ctx, func(tx store.Store) error {
		if err := tx.LockBrokerBudget(ctx, brokerID); err != nil {
			return fmt.Errorf("brokerbudget: lock broker %s: %w", brokerID, err)
		}
		if cond != nil {
			ok, err := cond(tx)
			if err != nil || !ok {
				return err
			}
		}
		defs, err := loadDefinitions(ctx, tx)
		if err != nil {
			return err
		}
		for _, def := range []*store.LimitDefinition{defs.cpu, defs.mem} {
			row, err := activeRow(ctx, tx, def.ID, key)
			if err != nil {
				return err
			}
			if row == nil || row.ScopeType != store.QuotaScopeBroker || row.ScopeID != brokerID {
				continue
			}
			if err := tx.ReleaseReservationByID(ctx, row.ID); err != nil {
				if errors.Is(err, store.ErrNotFound) {
					continue
				}
				return fmt.Errorf("brokerbudget: release %s on broker %s: %w", key, brokerID, err)
			}
			released = true
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	if released {
		l.logger.Debug("broker budget release", "broker_id", brokerID, "kind", kind, "resource_id", resourceID)
	}
	return released, nil
}

// ClassUsage is the active charge of one workload class on a broker.
type ClassUsage struct {
	Count     int64
	CPUMillis int64
	MemoryMiB int64
}

// Usage is a read-only snapshot of a broker's active charges. It is
// advisory (placement ranking, operator views); admission never relies on
// it.
type Usage struct {
	Pool     budget.Charge
	Desktops ClassUsage
	Agents   ClassUsage
}

// Usage reads brokerID's active charges. It takes no lock.
func (l *Ledger) Usage(ctx context.Context, brokerID string) (Usage, error) {
	if brokerID == "" {
		return Usage{}, fmt.Errorf("%w: broker ID is required", store.ErrInvalidInput)
	}
	defs, err := loadDefinitions(ctx, l.st)
	if err != nil {
		return Usage{}, err
	}
	var u Usage
	for _, dim := range []struct {
		def  *store.LimitDefinition
		set  func(*ClassUsage, int64)
		pool *int64
	}{
		{defs.cpu, func(c *ClassUsage, v int64) { c.CPUMillis = v }, &u.Pool.CPUMillis},
		{defs.mem, func(c *ClassUsage, v int64) { c.MemoryMiB = v }, &u.Pool.MemoryMiB},
	} {
		pool, err := l.st.AggregateActiveReservations(ctx, dim.def.ID, store.QuotaScopeBroker, brokerID, "")
		if err != nil {
			return Usage{}, fmt.Errorf("brokerbudget: aggregate pool for broker %s: %w", brokerID, err)
		}
		*dim.pool = pool.Sum
		for _, class := range []struct {
			kind budget.WorkloadKind
			out  *ClassUsage
		}{{budget.KindDesktop, &u.Desktops}, {budget.KindAgent, &u.Agents}} {
			agg, err := l.st.AggregateActiveReservations(ctx, dim.def.ID, store.QuotaScopeBroker, brokerID, budget.ResourceKeyPrefix(class.kind))
			if err != nil {
				return Usage{}, fmt.Errorf("brokerbudget: aggregate %s class for broker %s: %w", class.kind, brokerID, err)
			}
			dim.set(class.out, agg.Sum)
			class.out.Count = agg.Count
		}
	}
	return u, nil
}

// isEnforced reports the enforcement switch; nil means enforced.
func (l *Ledger) isEnforced() bool {
	return l.enforce == nil || l.enforce()
}

// lockBroker takes brokerID's process-local admission mutex and returns the
// function that releases it. The entry is reference counted and removed
// when the last holder or waiter releases it, so the map is bounded by the
// number of brokers with an admission in flight, not by the IDs ever seen
// (callers pass broker IDs from Hub desktop, agent or broker records, but
// the map does not rely on that).
func (l *Ledger) lockBroker(brokerID string) (unlock func()) {
	l.mu.Lock()
	bl, ok := l.brokerLocks[brokerID]
	if !ok {
		bl = &brokerLock{}
		l.brokerLocks[brokerID] = bl
	}
	bl.refs++
	l.mu.Unlock()

	bl.mu.Lock()
	return func() {
		bl.mu.Unlock()
		l.mu.Lock()
		bl.refs--
		if bl.refs == 0 {
			delete(l.brokerLocks, brokerID)
		}
		l.mu.Unlock()
	}
}

// heldBrokerLocks reports the number of broker lock entries, for tests.
func (l *Ledger) heldBrokerLocks() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.brokerLocks)
}

// loadDefinitions resolves both budget limit definitions by name, failing
// closed when either is missing (ErrLimitDefinitionMissing) or is not the
// ledger's own definition (ErrLimitDefinitionIncompatible: a pre-existing
// same-name row that is not a system row, or has another resource type or
// unit, is never adopted as a ledger key).
func loadDefinitions(ctx context.Context, st store.Store) (definitions, error) {
	var defs definitions
	for _, d := range []struct {
		spec store.LimitDefinition
		dst  **store.LimitDefinition
	}{{LimitDefinitionSpecs[0], &defs.cpu}, {LimitDefinitionSpecs[1], &defs.mem}} {
		def, err := st.GetLimitDefinitionByName(ctx, d.spec.Name)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return definitions{}, fmt.Errorf("%w: %s", ErrLimitDefinitionMissing, d.spec.Name)
			}
			return definitions{}, fmt.Errorf("brokerbudget: lookup limit definition %s: %w", d.spec.Name, err)
		}
		if err := checkDefinitionCompatible(*def, d.spec); err != nil {
			return definitions{}, err
		}
		*d.dst = def
	}
	return defs, nil
}

// checkDefinitionCompatible verifies that an existing limit definition is
// the ledger's: a system row with the spec's resource type and unit.
func checkDefinitionCompatible(def, spec store.LimitDefinition) error {
	if !def.System || def.ResourceType != spec.ResourceType || def.Unit != spec.Unit {
		return fmt.Errorf("%w: %s exists with system=%t resource_type=%q unit=%q, want system=true resource_type=%q unit=%q",
			ErrLimitDefinitionIncompatible, def.Name, def.System, def.ResourceType, def.Unit, spec.ResourceType, spec.Unit)
	}
	return nil
}

// activeRow returns key's active reservation for a limit, or nil when none.
// Charge returns the active charge of one workload on brokerID: the
// amounts of its two ledger rows and held = true, or held = false when it
// has no complete charge there (none, one dimension only, or charged on
// another broker). A read outside the admission boundary, for a caller
// that reports or forwards an admitted charge (the dispatch ceiling); it
// decides nothing.
func (l *Ledger) Charge(ctx context.Context, brokerID string, kind budget.WorkloadKind, resourceID string) (charge budget.Charge, held bool, err error) {
	key, err := budget.ResourceKey(kind, resourceID)
	if err != nil {
		return budget.Charge{}, false, fmt.Errorf("%w: %v", store.ErrInvalidInput, err)
	}
	defs, err := loadDefinitions(ctx, l.st)
	if err != nil {
		return budget.Charge{}, false, err
	}
	cpuRow, err := activeRow(ctx, l.st, defs.cpu.ID, key)
	if err != nil {
		return budget.Charge{}, false, err
	}
	memRow, err := activeRow(ctx, l.st, defs.mem.ID, key)
	if err != nil {
		return budget.Charge{}, false, err
	}
	if cpuRow == nil || memRow == nil {
		return budget.Charge{}, false, nil
	}
	for _, row := range []*store.UsageReservation{cpuRow, memRow} {
		if row.ScopeType != store.QuotaScopeBroker || row.ScopeID != brokerID {
			return budget.Charge{}, false, nil
		}
	}
	return budget.Charge{CPUMillis: cpuRow.Reserved, MemoryMiB: memRow.Reserved}, true, nil
}

func activeRow(ctx context.Context, st store.Store, limitDefID, key string) (*store.UsageReservation, error) {
	row, err := st.GetActiveReservation(ctx, limitDefID, key)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("brokerbudget: read charge %s: %w", key, err)
	}
	return row, nil
}
