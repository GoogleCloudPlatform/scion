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

package brokerbudget

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/desktop/budget"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// PendingGrace is a diagnostic threshold only: an unresolved charge (one
// whose desktop or agent row does not exist and whose absence from the
// broker is not confirmed) older than this is logged as a warning by
// ReconcileBroker. Age never releases a charge: the broker allocation is
// made before the row is inserted (ptone/scion#13027), so a missing row
// cannot prove that no live allocation exists.
const PendingGrace = 5 * time.Minute

// InFlightGrace keeps a young agent charge whose agent row is on the broker
// but does not hold capacity yet: an agent launch charges the budget before
// its PhaseStarting write or start claim lands, and a reconciliation run in
// that window (a budget change, the periodic pass) must not release the
// charge the launch holds. Once the charge is older than this, the row's
// evidence is trusted and the charge is released. Desktop charges have no
// such window (a desktop's capacity_released flag is definitive) and
// charges with no row at all are never released for their age
// (PendingGrace).
const InFlightGrace = 5 * time.Minute

// ReconcileReport summarizes one broker's reconciliation.
type ReconcileReport struct {
	BrokerID string
	// Kept charges matched a live workload. Unresolved charges have no
	// desktop or agent row and no confirmed absence; they stay charged.
	// InFlight charges belong to an agent row on the broker that holds no
	// capacity yet and are younger than InFlightGrace; they stay charged.
	// Released charges had a row saying the capacity is released, moved
	// or no longer counted, or a confirmed absence. Charged live workloads
	// had no charge and were charged at the class default (only under a
	// valid budget). Repaired charges were missing one dimension. Unknown
	// rows have a resource key of no known kind and are kept.
	Kept, Unresolved, InFlight, Released, Charged, Repaired, Unknown int
	// NoBudget is true when the broker has no valid shared budget (charges
	// are kept and nothing new is charged); Retired when the broker row no
	// longer exists (its charges are treated the same way).
	NoBudget, Retired bool
}

// ReconcileAll reconciles every broker that is registered or still holds a
// charge, and records each success for admission readiness. It continues
// past a failing broker and returns the joined errors.
func (l *Ledger) ReconcileAll(ctx context.Context) ([]ReconcileReport, error) {
	brokerIDs, err := l.brokersToReconcile(ctx)
	if err != nil {
		return nil, err
	}
	reports := make([]ReconcileReport, 0, len(brokerIDs))
	var errs []error
	for _, id := range brokerIDs {
		rep, err := l.ReconcileBroker(ctx, id)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		reports = append(reports, rep)
	}
	return reports, errors.Join(errs...)
}

// brokersToReconcile is the union of registered broker IDs and the broker
// scope IDs holding an active charge.
func (l *Ledger) brokersToReconcile(ctx context.Context) ([]string, error) {
	seen := map[string]bool{}
	var ids []string
	add := func(id string) {
		if id != "" && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	cursor := ""
	for {
		page, err := l.st.ListRuntimeBrokers(ctx, store.RuntimeBrokerFilter{}, store.ListOptions{Limit: 200, Cursor: cursor, SkipTotalCount: true})
		if err != nil {
			return nil, fmt.Errorf("brokerbudget: list runtime brokers: %w", err)
		}
		for i := range page.Items {
			add(page.Items[i].ID)
		}
		if page.NextCursor == "" || len(page.Items) == 0 {
			break
		}
		cursor = page.NextCursor
	}
	defs, err := loadDefinitions(ctx, l.st)
	if err != nil {
		return nil, err
	}
	for _, def := range []*store.LimitDefinition{defs.cpu, defs.mem} {
		rows, err := l.st.ListActiveReservationsByScopeType(ctx, def.ID, store.QuotaScopeBroker)
		if err != nil {
			return nil, fmt.Errorf("brokerbudget: list active charges: %w", err)
		}
		for _, row := range rows {
			add(row.ScopeID)
		}
	}
	return ids, nil
}

// budgetFingerprint identifies the budget configuration a broker's charges
// were reconciled under: the budget's content plus its version.
func (l *Ledger) budgetFingerprint(ctx context.Context, brokerID string, b *budget.BrokerBudget) (string, error) {
	version := ""
	if l.budgetVersion != nil {
		v, err := l.budgetVersion(ctx, brokerID)
		if err != nil {
			return "", fmt.Errorf("brokerbudget: budget version of broker %s: %w", brokerID, err)
		}
		version = v
	}
	if b == nil {
		return "none|" + version, nil
	}
	return fmt.Sprintf("%+v|%s", *b, version), nil
}

// InvalidateBroker forgets brokerID's reconciliation, so its next admission
// reconciles first. The broker settings handler calls it when the budget
// changes; the fingerprint comparison covers replicas that did not see the
// write.
func (l *Ledger) InvalidateBroker(brokerID string) {
	l.reconciledMu.Lock()
	defer l.reconciledMu.Unlock()
	delete(l.reconciled, brokerID)
}

// Reconciled reports whether brokerID's charges were reconciled under its
// current budget configuration by this ledger.
func (l *Ledger) Reconciled(ctx context.Context, brokerID string) (bool, error) {
	b, err := l.budgets(ctx, brokerID)
	if err != nil {
		return false, err
	}
	fp, err := l.budgetFingerprint(ctx, brokerID, b)
	if err != nil {
		return false, err
	}
	l.reconciledMu.Lock()
	defer l.reconciledMu.Unlock()
	return l.reconciled[brokerID] == fp, nil
}

// ensureBrokerReconciled reconciles brokerID when its charges have not been
// reconciled under budget b's fingerprint, so pre-existing live workloads
// are charged before any new admission. Concurrent callers wait for one
// run.
func (l *Ledger) ensureBrokerReconciled(ctx context.Context, brokerID string, b *budget.BrokerBudget) error {
	fp, err := l.budgetFingerprint(ctx, brokerID, b)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrReconcilePending, err)
	}
	l.reconciledMu.Lock()
	current := l.reconciled[brokerID]
	l.reconciledMu.Unlock()
	if current == fp {
		return nil
	}
	l.reconcileMu.Lock()
	defer l.reconcileMu.Unlock()
	l.reconciledMu.Lock()
	current = l.reconciled[brokerID]
	l.reconciledMu.Unlock()
	if current == fp {
		return nil
	}
	if _, err := l.reconcileBrokerLocked(ctx, brokerID); err != nil {
		return fmt.Errorf("%w: %w", ErrReconcilePending, err)
	}
	return nil
}

// chargePair is a workload's two ledger rows; either may be nil.
type chargePair struct {
	cpu, mem *store.UsageReservation
}

// createdAt is the age reference of a pair: its oldest row.
func (p chargePair) createdAt() time.Time {
	var t time.Time
	for _, row := range []*store.UsageReservation{p.cpu, p.mem} {
		if row != nil && (t.IsZero() || row.CreatedAt.Before(t)) {
			t = row.CreatedAt
		}
	}
	return t
}

// ReconcileBroker reconciles brokerID's charges with the desktop and agent
// records in one transaction under the broker boundary, and records the
// budget fingerprint it ran under for admission readiness:
//   - a desktop charge is kept while the desktop row is pinned to the
//     broker with capacity_released = false (any status, deleting
//     included: an unconfirmed teardown still holds capacity) and released
//     when the row says the capacity is released or the desktop moved;
//   - an agent charge is kept while the agent row is on the broker and
//     holds broker capacity (Config.AgentHoldsCapacity, the count quota's
//     predicate in its accounting mode; store.AgentHoldsBrokerCapacity when
//     unset) or while the agent holds a live count-quota reservation on
//     the broker (Config.CountSlotHeld), and released when the row says it
//     moved or is no longer counted, except that a charge younger than
//     InFlightGrace whose row is on the broker without capacity is kept as
//     in flight (a launch charges before its starting write lands);
//   - a charge with no row at all stays charged (unresolved) unless
//     Config.AbsenceConfirmer positively confirms the broker holds no such
//     allocation, in which case it is released; an unresolved charge older
//     than PendingGrace is logged, never released for its age;
//   - a kept charge missing one dimension is completed at the class
//     price; under a valid budget, a desktop holding capacity with no
//     charge is charged at the desktop default and, when
//     Config.AgentsHoldingCapacity is set, so are agents holding capacity,
//     at max(agent default, the request Config.AgentRequest knows);
//   - a row of unknown kind is kept;
//   - a broker without a valid budget, or without a broker row, keeps its
//     charges by the same rules and has nothing new charged: removing a
//     budget or retiring a broker never erases unresolved costs.
//
// Reconciliation never refuses: it records what exists, over budget or not,
// so admission refuses new work until capacity frees. A heartbeat touches
// neither the settings document nor the ledger, so it cannot change the
// outcome.
func (l *Ledger) ReconcileBroker(ctx context.Context, brokerID string) (ReconcileReport, error) {
	if brokerID == "" {
		return ReconcileReport{}, fmt.Errorf("%w: broker ID is required", store.ErrInvalidInput)
	}
	l.reconcileMu.Lock()
	defer l.reconcileMu.Unlock()
	return l.reconcileBrokerLocked(ctx, brokerID)
}

func (l *Ledger) reconcileBrokerLocked(ctx context.Context, brokerID string) (ReconcileReport, error) {
	rep := ReconcileReport{BrokerID: brokerID}
	b, err := l.budgets(ctx, brokerID)
	if err != nil {
		return rep, fmt.Errorf("brokerbudget: reconcile broker %s: resolve budget: %w", brokerID, err)
	}
	fp, err := l.budgetFingerprint(ctx, brokerID, b)
	if err != nil {
		return rep, err
	}
	if b != nil {
		if err := b.Validate(); err != nil {
			l.logger.Warn("broker budget invalid during reconcile; charges kept, nothing charged", "broker_id", brokerID, "error", err)
			b = nil
		}
	}
	if _, err := l.st.GetRuntimeBroker(ctx, brokerID); err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			return rep, fmt.Errorf("brokerbudget: reconcile broker %s: %w", brokerID, err)
		}
		rep.Retired = true
	}

	unlock := l.lockBroker(brokerID)
	defer unlock()

	err = l.st.WithTx(ctx, func(tx store.Store) error {
		rep = ReconcileReport{BrokerID: brokerID, Retired: rep.Retired, NoBudget: b == nil}
		if err := tx.LockBrokerBudget(ctx, brokerID); err != nil {
			return fmt.Errorf("brokerbudget: lock broker %s: %w", brokerID, err)
		}
		defs, err := loadDefinitions(ctx, tx)
		if err != nil {
			return err
		}
		pairs, err := activePairs(ctx, tx, defs, brokerID)
		if err != nil {
			return err
		}
		releasePair := func(p chargePair) error {
			for _, row := range []*store.UsageReservation{p.cpu, p.mem} {
				if row == nil {
					continue
				}
				if err := tx.ReleaseReservationByID(ctx, row.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
					return fmt.Errorf("brokerbudget: release %s on broker %s: %w", row.ResourceID, brokerID, err)
				}
			}
			return nil
		}

		desktops, err := tx.ListDesktopsByBroker(ctx, brokerID)
		if err != nil {
			return fmt.Errorf("brokerbudget: list desktops of broker %s: %w", brokerID, err)
		}
		liveDesktops := make(map[string]*store.Desktop, len(desktops))
		for _, d := range desktops {
			liveDesktops[d.ID] = d
		}
		var liveAgents []*store.Agent
		if l.agentsHoldingCapacity != nil && b != nil {
			liveAgents, err = l.agentsHoldingCapacity(ctx, tx, brokerID)
			if err != nil {
				return fmt.Errorf("brokerbudget: list agents of broker %s: %w", brokerID, err)
			}
		}

		chargedKeys := make(map[string]bool, len(pairs))
		for key, p := range pairs {
			kind, id, ok := budget.ParseResourceKey(key)
			if !ok {
				l.logger.Warn("broker budget charge of unknown kind kept", "broker_id", brokerID, "resource_id", key)
				rep.Unknown++
				continue
			}
			state, err := l.workloadStateOf(ctx, tx, brokerID, kind, id, liveDesktops)
			if err != nil {
				return err
			}
			// A missing row is released only on the confirmer's positive
			// knowledge (Config.AbsenceConfirmer); an uncertain charge
			// (restarted broker, lost create reply) stays unresolved.
			if state == workloadMissing && l.absenceConfirmer != nil {
				absent, err := l.absenceConfirmer(ctx, brokerID, kind, id)
				if err != nil {
					return fmt.Errorf("brokerbudget: confirm absence of %s on broker %s: %w", key, brokerID, err)
				}
				if absent {
					l.logger.Info("broker budget charge released: workload confirmed absent", "broker_id", brokerID, "resource_id", key)
					state = workloadGone
				}
			}
			switch state {
			case workloadIdle:
				if kind == budget.KindAgent && l.now().Sub(p.createdAt()) < InFlightGrace {
					chargedKeys[key] = true
					rep.InFlight++
					continue
				}
				if err := releasePair(p); err != nil {
					return err
				}
				rep.Released++
				continue
			case workloadGone:
				if err := releasePair(p); err != nil {
					return err
				}
				rep.Released++
				continue
			case workloadMissing:
				chargedKeys[key] = true
				rep.Unresolved++
				if age := l.now().Sub(p.createdAt()); age >= PendingGrace {
					l.logger.Warn("broker budget charge unresolved: no record and no confirmed absence; kept",
						"broker_id", brokerID, "resource_id", key, "age", age.Truncate(time.Second))
				}
				continue
			}
			chargedKeys[key] = true
			if p.cpu != nil && p.mem != nil {
				rep.Kept++
				continue
			}
			def := budget.DefaultDesktopCharge
			if b != nil {
				def = l.priceOf(ctx, tx, b, kind, id)
			} else if kind != budget.KindDesktop {
				// No budget names an agent default: keep the half pair
				// as it is rather than invent a price.
				rep.Kept++
				continue
			}
			if p.cpu == nil {
				if _, err := insertRow(ctx, tx, defs.cpu.ID, brokerID, key, def.CPUMillis); err != nil {
					return err
				}
			}
			if p.mem == nil {
				if _, err := insertRow(ctx, tx, defs.mem.ID, brokerID, key, def.MemoryMiB); err != nil {
					return err
				}
			}
			rep.Repaired++
		}

		if b == nil {
			return nil
		}
		charge := func(kind budget.WorkloadKind, id string) error {
			key, err := budget.ResourceKey(kind, id)
			if err != nil {
				return fmt.Errorf("brokerbudget: reconcile broker %s: %w", brokerID, err)
			}
			if chargedKeys[key] {
				return nil
			}
			def := l.priceOf(ctx, tx, b, kind, id)
			if _, err := insertRow(ctx, tx, defs.cpu.ID, brokerID, key, def.CPUMillis); err != nil {
				return err
			}
			if _, err := insertRow(ctx, tx, defs.mem.ID, brokerID, key, def.MemoryMiB); err != nil {
				return err
			}
			rep.Charged++
			return nil
		}
		for _, d := range desktops {
			if err := charge(budget.KindDesktop, d.ID); err != nil {
				return err
			}
		}
		for _, a := range liveAgents {
			if err := charge(budget.KindAgent, a.ID); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return rep, err
	}
	l.reconciledMu.Lock()
	l.reconciled[brokerID] = fp
	l.reconciledMu.Unlock()
	level := slog.LevelDebug
	if rep.Released+rep.Charged+rep.Repaired+rep.Unknown+rep.Unresolved > 0 {
		level = slog.LevelInfo
	}
	l.logger.Log(ctx, level, "broker budget reconciled", "broker_id", brokerID,
		"kept", rep.Kept, "unresolved", rep.Unresolved, "released", rep.Released, "charged", rep.Charged,
		"repaired", rep.Repaired, "unknown", rep.Unknown, "no_budget", rep.NoBudget, "retired", rep.Retired)
	return rep, nil
}

// activePairs reads brokerID's active charges grouped by resource key.
func activePairs(ctx context.Context, tx store.Store, defs definitions, brokerID string) (map[string]chargePair, error) {
	pairs := map[string]chargePair{}
	cpuRows, err := tx.ListActiveReservations(ctx, defs.cpu.ID, store.QuotaScopeBroker, brokerID)
	if err != nil {
		return nil, fmt.Errorf("brokerbudget: list cpu charges of broker %s: %w", brokerID, err)
	}
	for _, row := range cpuRows {
		p := pairs[row.ResourceID]
		p.cpu = row
		pairs[row.ResourceID] = p
	}
	memRows, err := tx.ListActiveReservations(ctx, defs.mem.ID, store.QuotaScopeBroker, brokerID)
	if err != nil {
		return nil, fmt.Errorf("brokerbudget: list memory charges of broker %s: %w", brokerID, err)
	}
	for _, row := range memRows {
		p := pairs[row.ResourceID]
		p.mem = row
		pairs[row.ResourceID] = p
	}
	return pairs, nil
}

// workloadState is what the records say about the workload behind a charge.
type workloadState int

const (
	// workloadLive: the row exists on the broker and holds capacity.
	workloadLive workloadState = iota
	// workloadGone: the row exists and says the capacity is released, or
	// the workload is on another broker; or the absence is confirmed.
	workloadGone
	// workloadIdle: the row exists on the broker and holds no capacity
	// (an agent that stopped, or one whose launch has charged but not yet
	// written its starting state; see InFlightGrace).
	workloadIdle
	// workloadMissing: no row at all.
	workloadMissing
)

// priceOf is the charge ReconcileBroker records for a workload it charges
// or repairs: the class default, raised for an agent to the request
// Config.AgentRequest knows (never lowered; a request that cannot be read
// is logged and priced at the default). Reads go through tx.
func (l *Ledger) priceOf(ctx context.Context, tx store.Store, b *budget.BrokerBudget, kind budget.WorkloadKind, id string) budget.Charge {
	def := b.Default(kind)
	if kind != budget.KindAgent || l.agentRequest == nil {
		return def
	}
	a, err := tx.GetAgent(ctx, id)
	if err != nil {
		l.logger.Warn("broker budget: agent request unknown during reconcile; charged at the agent default", "agent_id", id, "error", err)
		return def
	}
	req, err := l.agentRequest(ctx, a)
	if err != nil || req.Validate() != nil {
		l.logger.Warn("broker budget: agent request invalid during reconcile; charged at the agent default", "agent_id", id, "error", err)
		return def
	}
	return def.Max(budget.Charge(req))
}

// holdsCapacity is Config.AgentHoldsCapacity, or the store predicate.
func (l *Ledger) holdsCapacity(ctx context.Context, tx store.Store, a *store.Agent) (bool, error) {
	if l.agentHoldsCapacity == nil {
		return store.AgentHoldsBrokerCapacity(a), nil
	}
	return l.agentHoldsCapacity(ctx, tx, a)
}

func (l *Ledger) workloadStateOf(ctx context.Context, tx store.Store, brokerID string, kind budget.WorkloadKind, id string, liveDesktops map[string]*store.Desktop) (workloadState, error) {
	switch kind {
	case budget.KindDesktop:
		if d, ok := liveDesktops[id]; ok && d.BrokerID == brokerID && !d.CapacityReleased {
			return workloadLive, nil
		}
		d, err := tx.GetDesktop(ctx, id)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return workloadMissing, nil
			}
			return workloadGone, fmt.Errorf("brokerbudget: read desktop %s: %w", id, err)
		}
		if d.PendingAdmission() {
			// A recorded create that has not finished admission may be
			// mid-charge in a request: its charge is neither live nor gone,
			// so it stays unresolved until the create settles or is deleted.
			return workloadMissing, nil
		}
		return workloadGone, nil
	case budget.KindAgent:
		a, err := tx.GetAgent(ctx, id)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return workloadMissing, nil
			}
			return workloadGone, fmt.Errorf("brokerbudget: read agent %s: %w", id, err)
		}
		if a.RuntimeBrokerID != brokerID {
			return workloadGone, nil
		}
		live, err := l.holdsCapacity(ctx, tx, a)
		if err != nil {
			return workloadGone, fmt.Errorf("brokerbudget: capacity of agent %s: %w", id, err)
		}
		if live {
			return workloadLive, nil
		}
		if l.countSlotHeld != nil {
			held, err := l.countSlotHeld(ctx, tx, brokerID, id)
			if err != nil {
				return workloadGone, fmt.Errorf("brokerbudget: count reservation of agent %s: %w", id, err)
			}
			if held {
				return workloadLive, nil
			}
		}
		return workloadIdle, nil
	default:
		return workloadGone, nil
	}
}
