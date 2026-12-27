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

// PendingGrace is how long a charge with no desktop or agent row at all is
// kept as possibly in flight (charged, row not inserted yet, on this or
// another hub replica) before reconciliation releases it. A row that does
// exist is definitive at any age.
const PendingGrace = 5 * time.Minute

// ReconcileReport summarizes one broker's startup reconciliation.
type ReconcileReport struct {
	BrokerID string
	// Kept charges matched a live workload; Pending charges have no row
	// yet and are younger than PendingGrace, so they stay charged; Released
	// charges had no live workload (or the broker has no budget, or no
	// longer exists); Charged live workloads had no charge and were charged
	// at the current class default; Repaired charges were missing one
	// dimension. Unknown rows have a resource key of no known kind and are
	// kept.
	Kept, Pending, Released, Charged, Repaired, Unknown int
	// NoBudget is true when the broker has no shared budget (every row
	// released); Retired when the broker row no longer exists.
	NoBudget, Retired bool
}

// ReconcileAll reconciles every broker's charges against the desktop and
// agent records, then marks the ledger ready to admit. It covers every
// registered Runtime Broker and every broker scope that still holds a
// charge (a retired broker's charges are released). It is safe to run more
// than once; a second run after a clean first run changes nothing.
func (l *Ledger) ReconcileAll(ctx context.Context) ([]ReconcileReport, error) {
	l.readyMu.Lock()
	defer l.readyMu.Unlock()
	reports, err := l.reconcileAllLocked(ctx)
	if err != nil {
		return reports, err
	}
	l.ready.Store(true)
	return reports, nil
}

func (l *Ledger) reconcileAllLocked(ctx context.Context) ([]ReconcileReport, error) {
	brokerIDs, err := l.brokersToReconcile(ctx)
	if err != nil {
		return nil, err
	}
	reports := make([]ReconcileReport, 0, len(brokerIDs))
	for _, id := range brokerIDs {
		rep, err := l.ReconcileBroker(ctx, id)
		if err != nil {
			return reports, err
		}
		reports = append(reports, rep)
	}
	return reports, nil
}

// brokersToReconcile is the sorted union of registered broker IDs and the
// broker scope IDs holding an active charge.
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

// chargePair is a workload's two ledger rows; either may be nil.
type chargePair struct {
	cpu, mem *store.UsageReservation
}

// ReconcileBroker reconciles brokerID's charges in one transaction under
// the broker boundary:
//   - no shared budget (or no broker row): every charge is released;
//   - a desktop charge is kept while the desktop row is pinned to the
//     broker with capacity_released = false (any status, deleting
//     included: an unconfirmed teardown still holds capacity) and released
//     when the row says otherwise;
//   - an agent charge is kept while the agent row is on the broker and
//     holds broker capacity (store.AgentHoldsBrokerCapacity, which counts
//     in-flight launches) and released when the row says it moved or is
//     no longer counted;
//   - a charge with no row at all is kept while younger than PendingGrace
//     (the admission may still be inserting the row) and released after;
//   - a kept charge missing one dimension is completed at the class
//     default; a desktop holding capacity with no charge is charged at the
//     desktop default; agents holding capacity with no charge are charged
//     when Config.AgentsHoldingCapacity is set (the S5 hook) and left to
//     the count-only quota otherwise;
//   - a row of unknown kind is kept.
//
// Reconciliation never refuses: it records what exists, over budget or not,
// so admission refuses new work until capacity frees. A heartbeat touches
// neither the settings document nor the ledger, so it cannot change the
// outcome.
func (l *Ledger) ReconcileBroker(ctx context.Context, brokerID string) (ReconcileReport, error) {
	if brokerID == "" {
		return ReconcileReport{}, fmt.Errorf("%w: broker ID is required", store.ErrInvalidInput)
	}
	rep := ReconcileReport{BrokerID: brokerID}
	b, err := l.budgets(ctx, brokerID)
	if err != nil {
		return rep, fmt.Errorf("brokerbudget: reconcile broker %s: resolve budget: %w", brokerID, err)
	}
	if b != nil && b.Validate() != nil {
		// An invalid budget admits nothing; its existing charges are kept
		// as recorded so a fixed budget sees the true usage.
		l.logger.Warn("broker budget invalid during reconcile; charges kept", "broker_id", brokerID, "error", b.Validate())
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
		rep = ReconcileReport{BrokerID: brokerID, Retired: rep.Retired}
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
		if b == nil || rep.Retired {
			rep.NoBudget = b == nil
			for _, p := range pairs {
				if err := releasePair(p); err != nil {
					return err
				}
				rep.Released++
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
		var liveAgents map[string]*store.Agent
		if l.agentsHoldingCapacity != nil {
			agents, err := l.agentsHoldingCapacity(ctx, tx, brokerID)
			if err != nil {
				return fmt.Errorf("brokerbudget: list agents of broker %s: %w", brokerID, err)
			}
			liveAgents = make(map[string]*store.Agent, len(agents))
			for _, a := range agents {
				liveAgents[a.ID] = a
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
			state, err := workloadStateOf(ctx, tx, brokerID, kind, id, liveDesktops)
			if err != nil {
				return err
			}
			if state == workloadMissing && l.now().Sub(p.createdAt()) < PendingGrace {
				state = workloadPending
			}
			if state == workloadGone || state == workloadMissing {
				if err := releasePair(p); err != nil {
					return err
				}
				rep.Released++
				continue
			}
			chargedKeys[key] = true
			if state == workloadPending {
				rep.Pending++
				continue
			}
			if p.cpu != nil && p.mem != nil {
				rep.Kept++
				continue
			}
			def := b.Default(kind)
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

		charge := func(kind budget.WorkloadKind, id string) error {
			key, err := budget.ResourceKey(kind, id)
			if err != nil {
				return fmt.Errorf("brokerbudget: reconcile broker %s: %w", brokerID, err)
			}
			if chargedKeys[key] {
				return nil
			}
			def := b.Default(kind)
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
	level := slog.LevelDebug
	if rep.Released+rep.Charged+rep.Repaired+rep.Unknown > 0 {
		level = slog.LevelInfo
	}
	l.logger.Log(ctx, level, "broker budget reconciled", "broker_id", brokerID,
		"kept", rep.Kept, "pending", rep.Pending, "released", rep.Released, "charged", rep.Charged, "repaired", rep.Repaired,
		"unknown", rep.Unknown, "no_budget", rep.NoBudget, "retired", rep.Retired)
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

// workloadState is what the records say about the workload behind a charge.
type workloadState int

const (
	// workloadLive: the row exists on the broker and holds capacity.
	workloadLive workloadState = iota
	// workloadGone: the row exists and says the capacity is released, or
	// the workload is on another broker.
	workloadGone
	// workloadMissing: no row at all.
	workloadMissing
	// workloadPending: no row yet, within PendingGrace.
	workloadPending
)

func workloadStateOf(ctx context.Context, tx store.Store, brokerID string, kind budget.WorkloadKind, id string, liveDesktops map[string]*store.Desktop) (workloadState, error) {
	switch kind {
	case budget.KindDesktop:
		if d, ok := liveDesktops[id]; ok && d.BrokerID == brokerID && !d.CapacityReleased {
			return workloadLive, nil
		}
		if _, err := tx.GetDesktop(ctx, id); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return workloadMissing, nil
			}
			return workloadGone, fmt.Errorf("brokerbudget: read desktop %s: %w", id, err)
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
		if a.RuntimeBrokerID == brokerID && store.AgentHoldsBrokerCapacity(a) {
			return workloadLive, nil
		}
		return workloadGone, nil
	default:
		return workloadGone, nil
	}
}

// Ready reports whether ReconcileAll has completed since this ledger was
// created. Admit on a broker with a shared budget refuses until it has.
func (l *Ledger) Ready() bool { return l.ready.Load() }

// ensureReady runs ReconcileAll once when the ledger is not ready yet, so
// an admission after a failed or skipped startup reconciliation retries it
// rather than failing until restart. Concurrent callers wait for one run.
func (l *Ledger) ensureReady(ctx context.Context) error {
	if l.ready.Load() {
		return nil
	}
	l.readyMu.Lock()
	defer l.readyMu.Unlock()
	if l.ready.Load() {
		return nil
	}
	if _, err := l.reconcileAllLocked(ctx); err != nil {
		return fmt.Errorf("%w: %w", ErrReconcilePending, err)
	}
	l.ready.Store(true)
	return nil
}
