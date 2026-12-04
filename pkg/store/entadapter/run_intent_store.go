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

package entadapter

import (
	"context"
	"fmt"
	"time"

	"entgo.io/ent/dialect"

	"github.com/GoogleCloudPlatform/scion/pkg/ent/agent"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// This file implements the run intent writers: SetRunIntent, RevertRunIntent
// and BackfillRunIntent. They reuse the launch store's hand-built
// transaction (beginLaunchTx) and store clock (storeNow), so every
// run_intent_at value comes from the same clock as the launch timestamps:
// Postgres now() inside the transaction, or the single SQLite process's
// clock. None of them touches state_version.

// SetRunIntent implements store.AgentStore.SetRunIntent.
func (s *AgentStore) SetRunIntent(ctx context.Context, agentID string, intent store.RunIntent) (time.Time, error) {
	_, at, err := s.SwapRunIntent(ctx, agentID, intent)
	return at, err
}

// SwapRunIntent implements store.AgentStore.SwapRunIntent.
func (s *AgentStore) SwapRunIntent(ctx context.Context, agentID string, intent store.RunIntent) (store.RunIntent, time.Time, error) {
	return s.swapRunIntent(ctx, agentID, intent, true, false)
}

// SwapSystemRunIntent implements store.AgentStore.SwapSystemRunIntent.
func (s *AgentStore) SwapSystemRunIntent(ctx context.Context, agentID string, intent store.RunIntent) (store.RunIntent, time.Time, error) {
	return s.swapRunIntent(ctx, agentID, intent, false, false)
}

// SwapAutoSuspendRunIntent implements store.AgentStore.SwapAutoSuspendRunIntent.
func (s *AgentStore) SwapAutoSuspendRunIntent(ctx context.Context, agentID string, intent store.RunIntent, requireSuspendPolicyAuto bool) (store.RunIntent, time.Time, error) {
	return s.swapRunIntent(ctx, agentID, intent, false, requireSuspendPolicyAuto)
}

func (s *AgentStore) swapRunIntent(ctx context.Context, agentID string, intent store.RunIntent, preemptIdleClaim, requireSuspendPolicyAuto bool) (store.RunIntent, time.Time, error) {
	if !intent.Valid() {
		return "", time.Time{}, fmt.Errorf("%w: unknown run intent %q", store.ErrInvalidInput, intent)
	}
	uid, err := parseUUID(agentID)
	if err != nil {
		return "", time.Time{}, err
	}

	ltx, err := s.beginLaunchTx(ctx)
	if err != nil {
		return "", time.Time{}, err
	}
	defer ltx.cleanup()
	isPG := s.dialect() == dialect.Postgres
	committed := false
	defer func() {
		if !committed {
			_ = ltx.tx.Rollback()
		}
	}()

	// Lock the row so the clock read and the write below are ordered with
	// every other intent write to it: the commit order is the intent order.
	// SQLite write transactions are serialised already.
	q := ltx.client.Agent.Query().Where(agent.IDEQ(uid))
	if isPG {
		q = q.ForUpdate()
	}
	current, err := q.Select(agent.FieldRunIntent, agent.FieldRunIntentAt,
		agent.FieldIdleSuspendClaimUntil, agent.FieldSuspendPolicy,
		agent.FieldDeletedAt, agent.FieldDeletionState, agent.FieldDeletionLeaseAt).Only(ctx)
	if err != nil {
		return "", time.Time{}, mapError(err)
	}
	// A running intent is refused, like SetAgentRunID's run-ID write, on a
	// row a delete holds or a soft-deleted row: that start fails with
	// ErrDeleteInProgress before dispatch, so the intent must not say
	// running (ptone/scion#2550). The delete claim is a write to this row,
	// so the row lock (Postgres) or the serialised write transaction
	// (SQLite) orders it with this read. Stopped intents are always
	// recorded: the delete engine records one itself.
	if intent == store.RunIntentRunning &&
		(current.DeletedAt != nil || store.DeletionHoldsRow(current.DeletionState, current.DeletionLeaseAt, time.Now())) {
		return "", time.Time{}, store.ErrDeleteInProgress
	}
	var prior store.RunIntent
	if current.RunIntent != nil {
		prior = store.RunIntent(*current.RunIntent)
	}

	now, err := storeNow(ctx, ltx.tx, isPG)
	if err != nil {
		return "", time.Time{}, err
	}
	if !preemptIdleClaim && current.IdleSuspendClaimUntil != nil && claimTime(now).Before(*current.IdleSuspendClaimUntil) {
		return "", time.Time{}, store.ErrIdleSuspendPrecondition
	}
	if requireSuspendPolicyAuto && current.SuspendPolicy == agent.SuspendPolicyNever {
		return "", time.Time{}, store.ErrAgentNeverSuspend
	}
	at := nextRunIntentAt(now, current.RunIntentAt)

	upd := ltx.client.Agent.UpdateOneID(uid).
		SetRunIntent(string(intent)).
		SetRunIntentAt(at).
		SetRunIntentMarkedAt(at)
	if preemptIdleClaim {
		upd.ClearIdleSuspendClaimUntil()
		upd.ClearAutoSuspendClaimReason()
	}
	if _, err := upd.Save(ctx); err != nil {
		return "", time.Time{}, mapError(err)
	}
	if err := ltx.tx.Commit(); err != nil {
		return "", time.Time{}, fmt.Errorf("run intent: commit SwapRunIntent: %w", err)
	}
	committed = true
	return prior, at, nil
}

// nextRunIntentAt returns max(now, stored + resolution), normalised to the
// stored precision, so run_intent_at strictly increases per row.
func nextRunIntentAt(now time.Time, stored *time.Time) time.Time {
	at := store.NormalizeRunIntentTime(now)
	if stored != nil {
		floor := store.NormalizeRunIntentTime(*stored).Add(store.RunIntentResolution)
		if at.Before(floor) {
			at = floor
		}
	}
	return at
}

// RevertRunIntent implements store.AgentStore.RevertRunIntent.
func (s *AgentStore) RevertRunIntent(ctx context.Context, agentID string, from store.RunIntent, fromAt time.Time, to store.RunIntent) (bool, error) {
	if !from.Valid() || !to.Valid() {
		return false, fmt.Errorf("%w: unknown run intent %q -> %q", store.ErrInvalidInput, from, to)
	}
	uid, err := parseUUID(agentID)
	if err != nil {
		return false, err
	}

	ltx, err := s.beginLaunchTx(ctx)
	if err != nil {
		return false, err
	}
	defer ltx.cleanup()
	isPG := s.dialect() == dialect.Postgres
	committed := false
	defer func() {
		if !committed {
			_ = ltx.tx.Rollback()
		}
	}()

	q := ltx.client.Agent.Query().Where(agent.IDEQ(uid))
	if isPG {
		q = q.ForUpdate()
	}
	current, err := q.Select(agent.FieldRunIntent, agent.FieldRunIntentAt,
		agent.FieldDeletedAt, agent.FieldDeletionState, agent.FieldDeletionLeaseAt).Only(ctx)
	if err != nil {
		return false, mapError(err)
	}
	// As in SwapRunIntent, a revert to running does not apply to a row a
	// delete holds or a soft-deleted row (ptone/scion#2550).
	if to == store.RunIntentRunning &&
		(current.DeletedAt != nil || store.DeletionHoldsRow(current.DeletionState, current.DeletionLeaseAt, time.Now())) {
		return false, nil
	}
	// Compare in Go rather than with a SQL time equality, which depends on
	// each backend's timestamp encoding.
	row := store.Agent{RunIntentAt: current.RunIntentAt}
	if current.RunIntent != nil {
		row.RunIntent = store.RunIntent(*current.RunIntent)
	}
	if !row.RunIntentMatches(from, fromAt) {
		return false, nil
	}
	if _, err := ltx.client.Agent.UpdateOneID(uid).
		SetRunIntent(string(to)).
		Save(ctx); err != nil {
		return false, mapError(err)
	}
	if err := ltx.tx.Commit(); err != nil {
		return false, fmt.Errorf("run intent: commit RevertRunIntent: %w", err)
	}
	committed = true
	return true, nil
}

// BackfillRunIntent implements store.AgentStore.BackfillRunIntent.
func (s *AgentStore) BackfillRunIntent(ctx context.Context) (int, error) {
	ltx, err := s.beginLaunchTx(ctx)
	if err != nil {
		return 0, err
	}
	defer ltx.cleanup()
	isPG := s.dialect() == dialect.Postgres
	committed := false
	defer func() {
		if !committed {
			_ = ltx.tx.Rollback()
		}
	}()

	now, err := storeNow(ctx, ltx.tx, isPG)
	if err != nil {
		return 0, err
	}
	at := store.NormalizeRunIntentTime(now)

	running, err := ltx.client.Agent.Update().
		Where(agent.RunIntentIsNil(), agent.PhaseIn("running", "starting")).
		SetRunIntent(string(store.RunIntentRunning)).
		SetRunIntentAt(at).
		Save(ctx)
	if err != nil {
		return 0, mapError(err)
	}
	stopped, err := ltx.client.Agent.Update().
		Where(agent.RunIntentIsNil()).
		SetRunIntent(string(store.RunIntentStopped)).
		SetRunIntentAt(at).
		Save(ctx)
	if err != nil {
		return 0, mapError(err)
	}
	if err := ltx.tx.Commit(); err != nil {
		return 0, fmt.Errorf("run intent: commit BackfillRunIntent: %w", err)
	}
	committed = true
	return running + stopped, nil
}
