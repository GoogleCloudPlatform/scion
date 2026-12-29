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
	"database/sql"
	"fmt"
	"math"
	"sort"
	"time"

	"entgo.io/ent/dialect"
	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/quotapoolobservation"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/quotausagedaily"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/quotaweighthead"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/quotaweightrevision"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
)

const quotaWeightHeadSingletonID int64 = 1

func entQuotaWeightRevisionToStore(row *ent.QuotaWeightRevision) *store.QuotaWeightRevision {
	if row == nil {
		return nil
	}
	return &store.QuotaWeightRevision{
		Revision:               row.ID,
		EffectiveFrom:          row.EffectiveFrom.UTC().Truncate(time.Microsecond),
		InputWeightMillis:      row.InputWeightMillis,
		OutputWeightMillis:     row.OutputWeightMillis,
		CacheReadWeightMillis:  row.CacheReadWeightMillis,
		CacheWriteWeightMillis: row.CacheWriteWeightMillis,
		CreatedBy:              row.CreatedBy,
	}
}

func validateQuotaWeightMillis(name string, v int64) error {
	if v < store.MinQuotaWeightMillis || v > store.MaxQuotaWeightMillis {
		return fmt.Errorf("%w: %s weight %d out of allowed range [%d, %d]",
			store.ErrInvalidInput, name, v, store.MinQuotaWeightMillis, store.MaxQuotaWeightMillis)
	}
	return nil
}

func readCommittedQuotaWeights(ctx context.Context, client *ent.Client) (*store.QuotaWeightRevision, error) {
	head, err := client.QuotaWeightHead.Query().
		Where(quotaweighthead.IDEQ(quotaWeightHeadSingletonID)).
		Only(ctx)
	if err != nil {
		return nil, err
	}
	rev, err := client.QuotaWeightRevision.Query().
		Where(quotaweightrevision.IDEQ(head.CurrentRevision)).
		Only(ctx)
	if err != nil {
		return nil, err
	}
	return entQuotaWeightRevisionToStore(rev), nil
}

// ensureQuotaWeightsSeededTx ensures revision 1 and singleton head id=1 exist
// using unique-key ON CONFLICT DO NOTHING inserts inside an active transaction,
// then reads and returns the committed head revision.
func ensureQuotaWeightsSeededTx(ctx context.Context, client *ent.Client) (*store.QuotaWeightRevision, error) {
	if rev, err := readCommittedQuotaWeights(ctx, client); err == nil {
		return rev, nil
	} else if !ent.IsNotFound(err) {
		return nil, mapError(err)
	}

	drv := client.Driver()
	dialectName := drv.Dialect()
	now, err := dbNowFromDriver(ctx, drv, dialectName)
	if err != nil {
		return nil, err
	}
	now = now.UTC().Truncate(time.Microsecond)

	insertRevSQL := usageRebindSQL(dialectName, `
INSERT INTO quota_weight_revisions (
	revision, effective_from,
	input_weight_millis, output_weight_millis, cache_read_weight_millis, cache_write_weight_millis,
	created_by
) VALUES (?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (revision) DO NOTHING`)
	var res sql.Result
	if err := drv.Exec(ctx, insertRevSQL, []any{
		int64(1),
		now,
		store.DefaultQuotaWeightInputMillis,
		store.DefaultQuotaWeightOutputMillis,
		store.DefaultQuotaWeightCacheReadMillis,
		store.DefaultQuotaWeightCacheWriteMillis,
		"",
	}, &res); err != nil {
		return nil, mapError(err)
	}

	insertHeadSQL := usageRebindSQL(dialectName, `
INSERT INTO quota_weight_head (id, current_revision, updated_at)
VALUES (?, ?, ?)
ON CONFLICT (id) DO NOTHING`)
	if err := drv.Exec(ctx, insertHeadSQL, []any{
		quotaWeightHeadSingletonID,
		int64(1),
		now,
	}, &res); err != nil {
		return nil, mapError(err)
	}

	rev, err := readCommittedQuotaWeights(ctx, client)
	if err != nil {
		return nil, mapError(err)
	}
	return rev, nil
}

// GetCurrentQuotaWeights implements store.UsageBudgetStore.GetCurrentQuotaWeights.
func (s *UsageLedgerStore) GetCurrentQuotaWeights(ctx context.Context) (*store.QuotaWeightRevision, error) {
	if rev, err := readCommittedQuotaWeights(ctx, s.client); err == nil {
		return rev, nil
	} else if !ent.IsNotFound(err) {
		return nil, mapError(err)
	}

	if s.inTx {
		return ensureQuotaWeightsSeededTx(ctx, s.client)
	}
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	defer func() { _ = tx.Rollback() }()
	rev, err := ensureQuotaWeightsSeededTx(ctx, tx.Client())
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, mapError(err)
	}
	return rev, nil
}

// UpdateQuotaWeightsCAS implements store.UsageBudgetStore.UpdateQuotaWeightsCAS.
func (s *UsageLedgerStore) UpdateQuotaWeightsCAS(
	ctx context.Context,
	expectedRevision int64,
	input, output, cacheRead, cacheWrite int64,
	createdBy string,
) (*store.QuotaWeightRevision, error) {
	if err := validateQuotaWeightMillis("input", input); err != nil {
		return nil, err
	}
	if err := validateQuotaWeightMillis("output", output); err != nil {
		return nil, err
	}
	if err := validateQuotaWeightMillis("cache_read", cacheRead); err != nil {
		return nil, err
	}
	if err := validateQuotaWeightMillis("cache_write", cacheWrite); err != nil {
		return nil, err
	}
	if expectedRevision < 1 {
		return nil, fmt.Errorf("%w: expected_revision %d is invalid", store.ErrVersionConflict, expectedRevision)
	}

	run := func(client *ent.Client) (*store.QuotaWeightRevision, error) {
		if _, err := ensureQuotaWeightsSeededTx(ctx, client); err != nil {
			return nil, err
		}

		drv := client.Driver()
		dialectName := drv.Dialect()
		now, err := dbNowFromDriver(ctx, drv, dialectName)
		if err != nil {
			return nil, err
		}
		now = now.UTC().Truncate(time.Microsecond)
		nextRev := expectedRevision + 1

		// CAS the singleton head first so concurrent writers serialize on the
		// head row lock and stale writers fail cleanly with ErrConflict.
		updateHeadSQL := usageRebindSQL(dialectName, `
UPDATE quota_weight_head
SET current_revision = ?, updated_at = ?
WHERE id = ? AND current_revision = ?`)
		var res sql.Result
		if err := drv.Exec(ctx, updateHeadSQL, []any{
			nextRev,
			now,
			quotaWeightHeadSingletonID,
			expectedRevision,
		}, &res); err != nil {
			return nil, mapError(err)
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return nil, mapError(err)
		}
		if affected == 0 {
			return nil, fmt.Errorf("%w: quota weight revision %d is stale", store.ErrVersionConflict, expectedRevision)
		}

		insertRevSQL := usageRebindSQL(dialectName, `
INSERT INTO quota_weight_revisions (
	revision, effective_from,
	input_weight_millis, output_weight_millis, cache_read_weight_millis, cache_write_weight_millis,
	created_by
) VALUES (?, ?, ?, ?, ?, ?, ?)`)
		if err := drv.Exec(ctx, insertRevSQL, []any{
			nextRev,
			now,
			input,
			output,
			cacheRead,
			cacheWrite,
			createdBy,
		}, &res); err != nil {
			return nil, mapError(err)
		}

		return &store.QuotaWeightRevision{
			Revision:               nextRev,
			EffectiveFrom:          now,
			InputWeightMillis:      input,
			OutputWeightMillis:     output,
			CacheReadWeightMillis:  cacheRead,
			CacheWriteWeightMillis: cacheWrite,
			CreatedBy:              createdBy,
		}, nil
	}

	if s.inTx {
		return run(s.client)
	}
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	defer func() { _ = tx.Rollback() }()
	rev, err := run(tx.Client())
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, mapError(err)
	}
	return rev, nil
}

// SumQuotaUsageWindow implements store.UsageBudgetStore.SumQuotaUsageWindow.
func (s *UsageLedgerStore) SumQuotaUsageWindow(
	ctx context.Context,
	scopeKind, scopeID, projectScopeID string,
	startUTC, endUTC time.Time,
) (*store.QuotaUsageWindowSum, error) {
	if scopeKind == "" || scopeID == "" {
		return nil, fmt.Errorf("%w: scope_kind and scope_id are required", store.ErrInvalidInput)
	}
	fromDay := utcDayStart(startUTC)
	toDay := utcDayStart(endUTC)
	if !toDay.After(fromDay) {
		return &store.QuotaUsageWindowSum{}, nil
	}

	rows, err := s.client.QuotaUsageDaily.Query().
		Where(
			quotausagedaily.ScopeKindEQ(scopeKind),
			quotausagedaily.ScopeIDEQ(scopeID),
			quotausagedaily.ProjectScopeIDEQ(projectScopeID),
			quotausagedaily.DayUtcGTE(fromDay),
			quotausagedaily.DayUtcLT(toDay),
		).
		All(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	if len(rows) == 0 {
		return &store.QuotaUsageWindowSum{}, nil
	}

	revIDSet := make(map[int64]struct{}, len(rows))
	revIDs := make([]int64, 0, len(rows))
	for _, r := range rows {
		if _, ok := revIDSet[r.WeightRevision]; !ok {
			revIDSet[r.WeightRevision] = struct{}{}
			revIDs = append(revIDs, r.WeightRevision)
		}
	}
	sort.Slice(revIDs, func(i, j int) bool { return revIDs[i] < revIDs[j] })

	revRows, err := s.client.QuotaWeightRevision.Query().
		Where(quotaweightrevision.IDIn(revIDs...)).
		All(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	revByID := make(map[int64]*ent.QuotaWeightRevision, len(revRows))
	for _, rr := range revRows {
		revByID[rr.ID] = rr
	}

	out := &store.QuotaUsageWindowSum{}
	subByRev := make(map[int64]*store.QuotaUsageRevisionSubtotal, len(revIDs))
	for _, revID := range revIDs {
		sub := &store.QuotaUsageRevisionSubtotal{
			WeightRevision: revID,
		}
		if rr, ok := revByID[revID]; ok {
			sub.EffectiveFrom = rr.EffectiveFrom.UTC().Truncate(time.Microsecond)
			sub.InputWeightMillis = rr.InputWeightMillis
			sub.OutputWeightMillis = rr.OutputWeightMillis
			sub.CacheReadWeightMillis = rr.CacheReadWeightMillis
			sub.CacheWriteWeightMillis = rr.CacheWriteWeightMillis
		}
		subByRev[revID] = sub
	}

	for _, r := range rows {
		sub := subByRev[r.WeightRevision]
		if r.Saturated {
			sub.Saturated = true
			out.Saturated = true
		}

		out.EventCount = saturatingAddWithFlag(out.EventCount, r.EventCount, &out.Saturated)
		out.InputKnownEvents = saturatingAddWithFlag(out.InputKnownEvents, r.InputKnownEvents, &out.Saturated)
		out.OutputKnownEvents = saturatingAddWithFlag(out.OutputKnownEvents, r.OutputKnownEvents, &out.Saturated)
		out.CacheReadKnownEvents = saturatingAddWithFlag(out.CacheReadKnownEvents, r.CacheReadKnownEvents, &out.Saturated)
		out.CacheWriteKnownEvents = saturatingAddWithFlag(out.CacheWriteKnownEvents, r.CacheWriteKnownEvents, &out.Saturated)
		out.ExcludedAnomalies = saturatingAddWithFlag(out.ExcludedAnomalies, r.ExcludedAnomalies, &out.Saturated)
		out.UnmeteredCalls = saturatingAddWithFlag(out.UnmeteredCalls, r.UnmeteredCalls, &out.Saturated)

		sub.EventCount = saturatingAddWithFlag(sub.EventCount, r.EventCount, &sub.Saturated)
		sub.InputKnownEvents = saturatingAddWithFlag(sub.InputKnownEvents, r.InputKnownEvents, &sub.Saturated)
		sub.OutputKnownEvents = saturatingAddWithFlag(sub.OutputKnownEvents, r.OutputKnownEvents, &sub.Saturated)
		sub.CacheReadKnownEvents = saturatingAddWithFlag(sub.CacheReadKnownEvents, r.CacheReadKnownEvents, &sub.Saturated)
		sub.CacheWriteKnownEvents = saturatingAddWithFlag(sub.CacheWriteKnownEvents, r.CacheWriteKnownEvents, &sub.Saturated)
		sub.ExcludedAnomalies = saturatingAddWithFlag(sub.ExcludedAnomalies, r.ExcludedAnomalies, &sub.Saturated)
		sub.UnmeteredCalls = saturatingAddWithFlag(sub.UnmeteredCalls, r.UnmeteredCalls, &sub.Saturated)

		rcpt := r.LastReceiptAt.UTC().Truncate(time.Microsecond)
		if out.LastReceiptAt == nil || rcpt.After(*out.LastReceiptAt) {
			t := rcpt
			out.LastReceiptAt = &t
		}

		sub.InputTokens = saturatingAddWithFlag(sub.InputTokens, r.InputTokens, &sub.Saturated)
		sub.OutputTokens = saturatingAddWithFlag(sub.OutputTokens, r.OutputTokens, &sub.Saturated)
		sub.CacheReadTokens = saturatingAddWithFlag(sub.CacheReadTokens, r.CacheReadTokens, &sub.Saturated)
		sub.CacheWriteTokens = saturatingAddWithFlag(sub.CacheWriteTokens, r.CacheWriteTokens, &sub.Saturated)

		if r.InputWeightedMillis == math.MaxInt64 ||
			r.OutputWeightedMillis == math.MaxInt64 ||
			r.CacheReadWeightedMillis == math.MaxInt64 ||
			r.CacheWriteWeightedMillis == math.MaxInt64 {
			sub.Saturated = true
		}
		sub.InputWeightedMillis = saturatingAddWithFlag(sub.InputWeightedMillis, r.InputWeightedMillis, &sub.Saturated)
		sub.OutputWeightedMillis = saturatingAddWithFlag(sub.OutputWeightedMillis, r.OutputWeightedMillis, &sub.Saturated)
		sub.CacheReadWeightedMillis = saturatingAddWithFlag(sub.CacheReadWeightedMillis, r.CacheReadWeightedMillis, &sub.Saturated)
		sub.CacheWriteWeightedMillis = saturatingAddWithFlag(sub.CacheWriteWeightedMillis, r.CacheWriteWeightedMillis, &sub.Saturated)

		var rowSubtotal int64
		rowSubtotal = saturatingAddWithFlag(rowSubtotal, r.InputWeightedMillis, &sub.Saturated)
		rowSubtotal = saturatingAddWithFlag(rowSubtotal, r.OutputWeightedMillis, &sub.Saturated)
		rowSubtotal = saturatingAddWithFlag(rowSubtotal, r.CacheReadWeightedMillis, &sub.Saturated)
		rowSubtotal = saturatingAddWithFlag(rowSubtotal, r.CacheWriteWeightedMillis, &sub.Saturated)
		sub.SubtotalMillis = saturatingAddWithFlag(sub.SubtotalMillis, rowSubtotal, &sub.Saturated)
	}

	out.Revisions = make([]store.QuotaUsageRevisionSubtotal, 0, len(revIDs))
	for _, revID := range revIDs {
		sub := subByRev[revID]
		if sub.Saturated {
			out.Saturated = true
		}
		out.TotalWeightedMillis = saturatingAddWithFlag(out.TotalWeightedMillis, sub.SubtotalMillis, &out.Saturated)
		out.Revisions = append(out.Revisions, *sub)
	}
	return out, nil
}

// aggregateQuotaUsageRows computes a QuotaUsageWindowSum from preloaded
// quota_usage_daily rows and a revision metadata map using saturating int64
// arithmetic.
func aggregateQuotaUsageRows(rows []*ent.QuotaUsageDaily, revByID map[int64]*ent.QuotaWeightRevision) *store.QuotaUsageWindowSum {
	if len(rows) == 0 {
		return &store.QuotaUsageWindowSum{}
	}
	revIDSet := make(map[int64]struct{}, len(rows))
	revIDs := make([]int64, 0, len(rows))
	for _, r := range rows {
		if _, ok := revIDSet[r.WeightRevision]; !ok {
			revIDSet[r.WeightRevision] = struct{}{}
			revIDs = append(revIDs, r.WeightRevision)
		}
	}
	sort.Slice(revIDs, func(i, j int) bool { return revIDs[i] < revIDs[j] })

	out := &store.QuotaUsageWindowSum{}
	subByRev := make(map[int64]*store.QuotaUsageRevisionSubtotal, len(revIDs))
	for _, revID := range revIDs {
		sub := &store.QuotaUsageRevisionSubtotal{
			WeightRevision: revID,
		}
		if rr, ok := revByID[revID]; ok {
			sub.EffectiveFrom = rr.EffectiveFrom.UTC().Truncate(time.Microsecond)
			sub.InputWeightMillis = rr.InputWeightMillis
			sub.OutputWeightMillis = rr.OutputWeightMillis
			sub.CacheReadWeightMillis = rr.CacheReadWeightMillis
			sub.CacheWriteWeightMillis = rr.CacheWriteWeightMillis
		}
		subByRev[revID] = sub
	}

	for _, r := range rows {
		sub := subByRev[r.WeightRevision]
		if r.Saturated {
			sub.Saturated = true
			out.Saturated = true
		}

		out.EventCount = saturatingAddWithFlag(out.EventCount, r.EventCount, &out.Saturated)
		out.InputKnownEvents = saturatingAddWithFlag(out.InputKnownEvents, r.InputKnownEvents, &out.Saturated)
		out.OutputKnownEvents = saturatingAddWithFlag(out.OutputKnownEvents, r.OutputKnownEvents, &out.Saturated)
		out.CacheReadKnownEvents = saturatingAddWithFlag(out.CacheReadKnownEvents, r.CacheReadKnownEvents, &out.Saturated)
		out.CacheWriteKnownEvents = saturatingAddWithFlag(out.CacheWriteKnownEvents, r.CacheWriteKnownEvents, &out.Saturated)
		out.ExcludedAnomalies = saturatingAddWithFlag(out.ExcludedAnomalies, r.ExcludedAnomalies, &out.Saturated)
		out.UnmeteredCalls = saturatingAddWithFlag(out.UnmeteredCalls, r.UnmeteredCalls, &out.Saturated)

		sub.EventCount = saturatingAddWithFlag(sub.EventCount, r.EventCount, &sub.Saturated)
		sub.InputKnownEvents = saturatingAddWithFlag(sub.InputKnownEvents, r.InputKnownEvents, &sub.Saturated)
		sub.OutputKnownEvents = saturatingAddWithFlag(sub.OutputKnownEvents, r.OutputKnownEvents, &sub.Saturated)
		sub.CacheReadKnownEvents = saturatingAddWithFlag(sub.CacheReadKnownEvents, r.CacheReadKnownEvents, &sub.Saturated)
		sub.CacheWriteKnownEvents = saturatingAddWithFlag(sub.CacheWriteKnownEvents, r.CacheWriteKnownEvents, &sub.Saturated)
		sub.ExcludedAnomalies = saturatingAddWithFlag(sub.ExcludedAnomalies, r.ExcludedAnomalies, &sub.Saturated)
		sub.UnmeteredCalls = saturatingAddWithFlag(sub.UnmeteredCalls, r.UnmeteredCalls, &sub.Saturated)

		rcpt := r.LastReceiptAt.UTC().Truncate(time.Microsecond)
		if out.LastReceiptAt == nil || rcpt.After(*out.LastReceiptAt) {
			t := rcpt
			out.LastReceiptAt = &t
		}

		sub.InputTokens = saturatingAddWithFlag(sub.InputTokens, r.InputTokens, &sub.Saturated)
		sub.OutputTokens = saturatingAddWithFlag(sub.OutputTokens, r.OutputTokens, &sub.Saturated)
		sub.CacheReadTokens = saturatingAddWithFlag(sub.CacheReadTokens, r.CacheReadTokens, &sub.Saturated)
		sub.CacheWriteTokens = saturatingAddWithFlag(sub.CacheWriteTokens, r.CacheWriteTokens, &sub.Saturated)

		if r.InputWeightedMillis == math.MaxInt64 ||
			r.OutputWeightedMillis == math.MaxInt64 ||
			r.CacheReadWeightedMillis == math.MaxInt64 ||
			r.CacheWriteWeightedMillis == math.MaxInt64 {
			sub.Saturated = true
		}
		sub.InputWeightedMillis = saturatingAddWithFlag(sub.InputWeightedMillis, r.InputWeightedMillis, &sub.Saturated)
		sub.OutputWeightedMillis = saturatingAddWithFlag(sub.OutputWeightedMillis, r.OutputWeightedMillis, &sub.Saturated)
		sub.CacheReadWeightedMillis = saturatingAddWithFlag(sub.CacheReadWeightedMillis, r.CacheReadWeightedMillis, &sub.Saturated)
		sub.CacheWriteWeightedMillis = saturatingAddWithFlag(sub.CacheWriteWeightedMillis, r.CacheWriteWeightedMillis, &sub.Saturated)

		var rowSubtotal int64
		rowSubtotal = saturatingAddWithFlag(rowSubtotal, r.InputWeightedMillis, &sub.Saturated)
		rowSubtotal = saturatingAddWithFlag(rowSubtotal, r.OutputWeightedMillis, &sub.Saturated)
		rowSubtotal = saturatingAddWithFlag(rowSubtotal, r.CacheReadWeightedMillis, &sub.Saturated)
		rowSubtotal = saturatingAddWithFlag(rowSubtotal, r.CacheWriteWeightedMillis, &sub.Saturated)
		sub.SubtotalMillis = saturatingAddWithFlag(sub.SubtotalMillis, rowSubtotal, &sub.Saturated)
	}

	out.Revisions = make([]store.QuotaUsageRevisionSubtotal, 0, len(revIDs))
	for _, revID := range revIDs {
		sub := subByRev[revID]
		if sub.Saturated {
			out.Saturated = true
		}
		out.TotalWeightedMillis = saturatingAddWithFlag(out.TotalWeightedMillis, sub.SubtotalMillis, &out.Saturated)
		out.Revisions = append(out.Revisions, *sub)
	}
	return out
}

// SumQuotaUsageWindowBatch implements store.UsageBudgetStore.SumQuotaUsageWindowBatch.
func (s *UsageLedgerStore) SumQuotaUsageWindowBatch(
	ctx context.Context,
	keys []store.QuotaUsageWindowKey,
) (map[store.QuotaUsageWindowKey]*store.QuotaUsageWindowSum, error) {
	result := make(map[store.QuotaUsageWindowKey]*store.QuotaUsageWindowSum, len(keys))
	if len(keys) == 0 {
		return result, nil
	}

	var minFrom, maxTo time.Time
	scopeKindsSet := make(map[string]struct{}, 4)
	scopeIDsSet := make(map[string]struct{}, len(keys))
	validKeys := make([]store.QuotaUsageWindowKey, 0, len(keys))
	for _, k := range keys {
		if k.ScopeKind == "" || k.ScopeID == "" {
			return nil, fmt.Errorf("%w: scope_kind and scope_id are required", store.ErrInvalidInput)
		}
		fromDay := utcDayStart(k.StartUTC)
		toDay := utcDayStart(k.EndUTC)
		if !toDay.After(fromDay) {
			result[k] = &store.QuotaUsageWindowSum{}
			continue
		}
		validKeys = append(validKeys, k)
		scopeKindsSet[k.ScopeKind] = struct{}{}
		scopeIDsSet[k.ScopeID] = struct{}{}
		if minFrom.IsZero() || fromDay.Before(minFrom) {
			minFrom = fromDay
		}
		if maxTo.IsZero() || toDay.After(maxTo) {
			maxTo = toDay
		}
	}
	if len(validKeys) == 0 {
		return result, nil
	}

	scopeKinds := make([]string, 0, len(scopeKindsSet))
	for sk := range scopeKindsSet {
		scopeKinds = append(scopeKinds, sk)
	}
	scopeIDs := make([]string, 0, len(scopeIDsSet))
	for sid := range scopeIDsSet {
		scopeIDs = append(scopeIDs, sid)
	}

	rows, err := s.client.QuotaUsageDaily.Query().
		Where(
			quotausagedaily.ScopeKindIn(scopeKinds...),
			quotausagedaily.ScopeIDIn(scopeIDs...),
			quotausagedaily.DayUtcGTE(minFrom),
			quotausagedaily.DayUtcLT(maxTo),
		).
		All(ctx)
	if err != nil {
		return nil, mapError(err)
	}

	if len(rows) == 0 {
		for _, k := range validKeys {
			result[k] = &store.QuotaUsageWindowSum{}
		}
		return result, nil
	}

	revIDSet := make(map[int64]struct{}, len(rows))
	revIDs := make([]int64, 0, len(rows))
	type scopeTuple struct {
		scopeKind      string
		scopeID        string
		projectScopeID string
	}
	rowsByTuple := make(map[scopeTuple][]*ent.QuotaUsageDaily, len(validKeys))
	for _, r := range rows {
		if _, ok := revIDSet[r.WeightRevision]; !ok {
			revIDSet[r.WeightRevision] = struct{}{}
			revIDs = append(revIDs, r.WeightRevision)
		}
		t := scopeTuple{
			scopeKind:      r.ScopeKind,
			scopeID:        r.ScopeID,
			projectScopeID: r.ProjectScopeID,
		}
		rowsByTuple[t] = append(rowsByTuple[t], r)
	}

	revRows, err := s.client.QuotaWeightRevision.Query().
		Where(quotaweightrevision.IDIn(revIDs...)).
		All(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	revByID := make(map[int64]*ent.QuotaWeightRevision, len(revRows))
	for _, rr := range revRows {
		revByID[rr.ID] = rr
	}

	for _, k := range validKeys {
		if _, done := result[k]; done {
			continue
		}
		fromDay := utcDayStart(k.StartUTC)
		toDay := utcDayStart(k.EndUTC)
		candidates := rowsByTuple[scopeTuple{
			scopeKind:      k.ScopeKind,
			scopeID:        k.ScopeID,
			projectScopeID: k.ProjectScopeID,
		}]
		var matched []*ent.QuotaUsageDaily
		for _, r := range candidates {
			d := utcDayStart(r.DayUtc)
			if !d.Before(fromDay) && d.Before(toDay) {
				matched = append(matched, r)
			}
		}
		result[k] = aggregateQuotaUsageRows(matched, revByID)
	}
	return result, nil
}

// SweepQuotaUsageDaily implements store.UsageBudgetStore.SweepQuotaUsageDaily.
func (s *UsageLedgerStore) SweepQuotaUsageDaily(ctx context.Context, cutoffDayUTC time.Time, limit int) (int64, error) {
	const query = `
DELETE FROM quota_usage_daily
WHERE id IN (
	SELECT id FROM quota_usage_daily
	WHERE day_utc < ?
	ORDER BY day_utc ASC
	LIMIT ?
)`
	return s.execUsageRetentionDeleteBatch(ctx, query, []any{utcDayStart(cutoffDayUTC), limit}, limit)
}

func entQuotaPoolObservationToStore(row *ent.QuotaPoolObservation) *store.QuotaPoolObservation {
	if row == nil {
		return nil
	}
	var endedAt *time.Time
	if row.EndedAt != nil {
		t := row.EndedAt.UTC().Truncate(time.Microsecond)
		endedAt = &t
	}
	return &store.QuotaPoolObservation{
		GroupID:        row.GroupID,
		ProjectScopeID: row.ProjectScopeID,
		WindowKind:     row.WindowKind,
		StartedAt:      row.StartedAt.UTC().Truncate(time.Microsecond),
		EndedAt:        endedAt,
		HadGap:         row.HadGap,
		UpdatedAt:      row.UpdatedAt.UTC().Truncate(time.Microsecond),
	}
}

func recordQuotaPoolObservationStartTx(
	ctx context.Context,
	client *ent.Client,
	groupID, projectScopeID, windowKind string,
	now time.Time,
) (*store.QuotaPoolObservation, error) {
	if groupID == "" || windowKind == "" {
		return nil, fmt.Errorf("%w: group_id and window_kind are required", store.ErrInvalidInput)
	}
	nowUTC := now.UTC().Truncate(time.Microsecond)
	drv := client.Driver()
	dialectName := drv.Dialect()
	upsertSQL := usageRebindSQL(dialectName, `
INSERT INTO quota_pool_observations (
	id, group_id, project_scope_id, window_kind,
	started_at, ended_at, had_gap, updated_at
) VALUES (?, ?, ?, ?, ?, NULL, FALSE, ?)
ON CONFLICT (group_id, project_scope_id, window_kind)
DO UPDATE SET
	started_at = CASE
		WHEN quota_pool_observations.ended_at IS NOT NULL THEN EXCLUDED.started_at
		ELSE quota_pool_observations.started_at
	END,
	had_gap = CASE
		WHEN quota_pool_observations.ended_at IS NOT NULL THEN TRUE
		ELSE quota_pool_observations.had_gap
	END,
	ended_at = NULL,
	updated_at = EXCLUDED.updated_at`)
	var res sql.Result
	if err := drv.Exec(ctx, upsertSQL, []any{
		uuid.New(),
		groupID,
		projectScopeID,
		windowKind,
		nowUTC,
		nowUTC,
	}, &res); err != nil {
		return nil, mapError(err)
	}
	row, err := client.QuotaPoolObservation.Query().
		Where(
			quotapoolobservation.GroupIDEQ(groupID),
			quotapoolobservation.ProjectScopeIDEQ(projectScopeID),
			quotapoolobservation.WindowKindEQ(windowKind),
		).
		Only(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	return entQuotaPoolObservationToStore(row), nil
}

// RecordQuotaPoolObservationStart implements store.UsageBudgetStore.RecordQuotaPoolObservationStart.
func (s *UsageLedgerStore) RecordQuotaPoolObservationStart(
	ctx context.Context,
	groupID, projectScopeID, windowKind string,
	now time.Time,
) (*store.QuotaPoolObservation, error) {
	if groupID == "" || windowKind == "" {
		return nil, fmt.Errorf("%w: group_id and window_kind are required", store.ErrInvalidInput)
	}
	if s.inTx {
		return recordQuotaPoolObservationStartTx(ctx, s.client, groupID, projectScopeID, windowKind, now)
	}
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	defer func() { _ = tx.Rollback() }()
	obs, err := recordQuotaPoolObservationStartTx(ctx, tx.Client(), groupID, projectScopeID, windowKind, now)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, mapError(err)
	}
	return obs, nil
}

func endQuotaPoolObservationTx(
	ctx context.Context,
	client *ent.Client,
	groupID, projectScopeID, windowKind string,
	now time.Time,
) error {
	if groupID == "" || windowKind == "" {
		return fmt.Errorf("%w: group_id and window_kind are required", store.ErrInvalidInput)
	}
	nowUTC := now.UTC().Truncate(time.Microsecond)
	_, err := client.QuotaPoolObservation.Update().
		Where(
			quotapoolobservation.GroupIDEQ(groupID),
			quotapoolobservation.ProjectScopeIDEQ(projectScopeID),
			quotapoolobservation.WindowKindEQ(windowKind),
			quotapoolobservation.EndedAtIsNil(),
		).
		SetEndedAt(nowUTC).
		SetUpdatedAt(nowUTC).
		Save(ctx)
	return mapError(err)
}

// EndQuotaPoolObservation implements store.UsageBudgetStore.EndQuotaPoolObservation.
func (s *UsageLedgerStore) EndQuotaPoolObservation(
	ctx context.Context,
	groupID, projectScopeID, windowKind string,
	now time.Time,
) error {
	return endQuotaPoolObservationTx(ctx, s.client, groupID, projectScopeID, windowKind, now)
}

// GetQuotaPoolObservation implements store.UsageBudgetStore.GetQuotaPoolObservation.
func (s *UsageLedgerStore) GetQuotaPoolObservation(
	ctx context.Context,
	groupID, projectScopeID, windowKind string,
) (*store.QuotaPoolObservation, error) {
	if groupID == "" || windowKind == "" {
		return nil, fmt.Errorf("%w: group_id and window_kind are required", store.ErrInvalidInput)
	}
	row, err := s.client.QuotaPoolObservation.Query().
		Where(
			quotapoolobservation.GroupIDEQ(groupID),
			quotapoolobservation.ProjectScopeIDEQ(projectScopeID),
			quotapoolobservation.WindowKindEQ(windowKind),
		).
		Only(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	return entQuotaPoolObservationToStore(row), nil
}

// ListQuotaPoolObservations implements store.UsageBudgetStore.ListQuotaPoolObservations.
func (s *UsageLedgerStore) ListQuotaPoolObservations(
	ctx context.Context,
	groupIDs []string,
) ([]*store.QuotaPoolObservation, error) {
	if len(groupIDs) == 0 {
		return nil, nil
	}
	rows, err := s.client.QuotaPoolObservation.Query().
		Where(quotapoolobservation.GroupIDIn(groupIDs...)).
		All(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	out := make([]*store.QuotaPoolObservation, 0, len(rows))
	for _, r := range rows {
		out = append(out, entQuotaPoolObservationToStore(r))
	}
	return out, nil
}

// endQuotaPoolObservationsForGroupTx atomically ends all open
// quota_pool_observations rows for groupID inside the group deletion
// transaction without touching quota_usage_daily.
func endQuotaPoolObservationsForGroupTx(
	ctx context.Context,
	client *ent.Client,
	groupID string,
	now time.Time,
) error {
	if groupID == "" {
		return nil
	}
	nowUTC := now.UTC().Truncate(time.Microsecond)
	_, err := client.QuotaPoolObservation.Update().
		Where(
			quotapoolobservation.GroupIDEQ(groupID),
			quotapoolobservation.EndedAtIsNil(),
		).
		SetEndedAt(nowUTC).
		SetUpdatedAt(nowUTC).
		Save(ctx)
	return mapError(err)
}

// endQuotaPoolObservationsForProjectTx atomically ends all open
// quota_pool_observations rows scoped to projectID inside the project deletion
// transaction. Leaves global team pools (project_scope_id == "") and unrelated
// projects intact, and never touches quota_usage_daily.
func endQuotaPoolObservationsForProjectTx(
	ctx context.Context,
	client *ent.Client,
	projectID string,
	now time.Time,
) error {
	if projectID == "" {
		return nil
	}
	nowUTC := now.UTC().Truncate(time.Microsecond)
	_, err := client.QuotaPoolObservation.Update().
		Where(
			quotapoolobservation.ProjectScopeIDEQ(projectID),
			quotapoolobservation.EndedAtIsNil(),
		).
		SetEndedAt(nowUTC).
		SetUpdatedAt(nowUTC).
		Save(ctx)
	return mapError(err)
}

func checkedMulInt64Saturating(tokens, weightMillis int64, saturated *bool) int64 {
	if tokens <= 0 || weightMillis <= 0 {
		return 0
	}
	if tokens > math.MaxInt64/weightMillis {
		if saturated != nil {
			*saturated = true
		}
		return math.MaxInt64
	}
	return tokens * weightMillis
}

type quotaUsageDailyKey struct {
	scopeKind      string
	scopeID        string
	projectScopeID string
	dayUTC         time.Time
	weightRevision int64
}

type quotaUsageDailyAgg struct {
	key                   quotaUsageDailyKey
	inputTokens           int64
	outputTokens          int64
	cacheReadTokens       int64
	cacheWriteTokens      int64
	inputWeightedMillis   int64
	outputWeightedMillis  int64
	cacheReadWeighted     int64
	cacheWriteWeighted    int64
	eventCount            int64
	inputKnownEvents      int64
	outputKnownEvents     int64
	cacheReadKnownEvents  int64
	cacheWriteKnownEvents int64
	excludedAnomalies     int64
	unmeteredCalls        int64
	saturated             bool
	lastReceiptAt         time.Time
}

// deduplicateQuotaGroupIDs returns a sorted, deduplicated non-nil slice of
// non-empty group IDs.
func deduplicateQuotaGroupIDs(ids []string) []string {
	if len(ids) == 0 {
		return []string{}
	}
	seen := make(map[string]struct{}, len(ids))
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// quotaUsageKeysForEvent returns the deduplicated set of quota_usage_daily
// scope keys applicable to ev at weightRevision:
//  1. agent: (agent, ev.AgentID, "") when ev.AgentID != ""
//  2. project: (project, ev.ProjectID, "") when ev.ProjectID != ""
//  3. user: (user, *ev.BillingUserID, "") when billing user is non-empty
//  4. user_project: (user_project, *ev.BillingUserID, ev.ProjectID) when both non-empty
//  5. group: for each unique non-empty groupID in ev.QuotaGroupIDs (only when
//     billing user is non-empty): (group, groupID, "") and (when ev.ProjectID != "")
//     (group, groupID, ev.ProjectID).
func quotaUsageKeysForEvent(ev *store.UsageEvent, weightRevision int64) []quotaUsageDailyKey {
	if ev == nil {
		return nil
	}
	dayUTC := utcDayStart(ev.EventTS)
	keys := make([]quotaUsageDailyKey, 0, 4+2*len(ev.QuotaGroupIDs))
	seen := make(map[quotaUsageDailyKey]struct{}, 4+2*len(ev.QuotaGroupIDs))
	addKey := func(scopeKind, scopeID, projectScopeID string) {
		if scopeID == "" {
			return
		}
		k := quotaUsageDailyKey{
			scopeKind:      scopeKind,
			scopeID:        scopeID,
			projectScopeID: projectScopeID,
			dayUTC:         dayUTC,
			weightRevision: weightRevision,
		}
		if _, dup := seen[k]; dup {
			return
		}
		seen[k] = struct{}{}
		keys = append(keys, k)
	}

	if ev.AgentID != "" {
		addKey(store.UsageScopeKindAgent, ev.AgentID, "")
	}
	if ev.ProjectID != "" {
		addKey(store.UsageScopeKindProject, ev.ProjectID, "")
	}
	if ev.BillingUserID != nil && *ev.BillingUserID != "" {
		uid := *ev.BillingUserID
		addKey(store.UsageScopeKindUser, uid, "")
		if ev.ProjectID != "" {
			addKey(store.UsageScopeKindUserProject, uid, ev.ProjectID)
		}
		for _, gid := range ev.QuotaGroupIDs {
			if gid == "" {
				continue
			}
			addKey(store.UsageScopeKindGroup, gid, "")
			if ev.ProjectID != "" {
				addKey(store.UsageScopeKindGroup, gid, ev.ProjectID)
			}
		}
	}
	return keys
}

// upsertQuotaUsageDailyTx atomically increments quota_usage_daily for newly
// inserted events when OperationalQuotasEnabled is true, fanning each event
// out to all applicable distinct scope keys (agent, project, user,
// user_project, and global + project-scoped group rows) in deterministic
// key-sorted order so concurrent Postgres replicas never deadlock on row locks.
func upsertQuotaUsageDailyTx(
	ctx context.Context,
	drv dialect.Driver,
	dialectName string,
	events []*store.UsageEvent,
	weights *store.QuotaWeightRevision,
	receiptAt time.Time,
	companionTokenMetered func(*store.UsageEvent) bool,
) error {
	if len(events) == 0 || weights == nil {
		return nil
	}
	receiptUTC := receiptAt.UTC().Truncate(time.Microsecond)
	aggs := make(map[quotaUsageDailyKey]*quotaUsageDailyAgg, len(events)*4)

	for _, ev := range events {
		if ev == nil {
			continue
		}
		keys := quotaUsageKeysForEvent(ev, weights.Revision)
		if len(keys) == 0 {
			continue
		}

		isUnmetered := !ev.Anomalous && ev.Calls > 0 &&
			(ev.TokenStatus == telemetrycontract.TokenStatusNotReported ||
				(ev.Input == nil && ev.Output == nil && ev.CacheRead == nil && ev.CacheWrite == nil)) &&
			(companionTokenMetered == nil || !companionTokenMetered(ev))

		for _, k := range keys {
			agg, ok := aggs[k]
			if !ok {
				agg = &quotaUsageDailyAgg{
					key:           k,
					lastReceiptAt: receiptUTC,
				}
				aggs[k] = agg
			}

			agg.eventCount = saturatingAddWithFlag(agg.eventCount, 1, &agg.saturated)
			if receiptUTC.After(agg.lastReceiptAt) {
				agg.lastReceiptAt = receiptUTC
			}

			if ev.Anomalous {
				agg.excludedAnomalies = saturatingAddWithFlag(agg.excludedAnomalies, 1, &agg.saturated)
				continue
			}

			if isUnmetered {
				agg.unmeteredCalls = saturatingAddWithFlag(agg.unmeteredCalls, ev.Calls, &agg.saturated)
			}

			if ev.Input != nil && *ev.Input >= 0 {
				agg.inputKnownEvents = saturatingAddWithFlag(agg.inputKnownEvents, 1, &agg.saturated)
				agg.inputTokens = saturatingAddWithFlag(agg.inputTokens, *ev.Input, &agg.saturated)
				w := checkedMulInt64Saturating(*ev.Input, weights.InputWeightMillis, &agg.saturated)
				agg.inputWeightedMillis = saturatingAddWithFlag(agg.inputWeightedMillis, w, &agg.saturated)
			}
			if ev.Output != nil && *ev.Output >= 0 {
				agg.outputKnownEvents = saturatingAddWithFlag(agg.outputKnownEvents, 1, &agg.saturated)
				agg.outputTokens = saturatingAddWithFlag(agg.outputTokens, *ev.Output, &agg.saturated)
				w := checkedMulInt64Saturating(*ev.Output, weights.OutputWeightMillis, &agg.saturated)
				agg.outputWeightedMillis = saturatingAddWithFlag(agg.outputWeightedMillis, w, &agg.saturated)
			}
			if ev.CacheRead != nil && *ev.CacheRead >= 0 {
				agg.cacheReadKnownEvents = saturatingAddWithFlag(agg.cacheReadKnownEvents, 1, &agg.saturated)
				agg.cacheReadTokens = saturatingAddWithFlag(agg.cacheReadTokens, *ev.CacheRead, &agg.saturated)
				w := checkedMulInt64Saturating(*ev.CacheRead, weights.CacheReadWeightMillis, &agg.saturated)
				agg.cacheReadWeighted = saturatingAddWithFlag(agg.cacheReadWeighted, w, &agg.saturated)
			}
			if ev.CacheWrite != nil && *ev.CacheWrite >= 0 {
				agg.cacheWriteKnownEvents = saturatingAddWithFlag(agg.cacheWriteKnownEvents, 1, &agg.saturated)
				agg.cacheWriteTokens = saturatingAddWithFlag(agg.cacheWriteTokens, *ev.CacheWrite, &agg.saturated)
				w := checkedMulInt64Saturating(*ev.CacheWrite, weights.CacheWriteWeightMillis, &agg.saturated)
				agg.cacheWriteWeighted = saturatingAddWithFlag(agg.cacheWriteWeighted, w, &agg.saturated)
			}
		}
	}

	if len(aggs) == 0 {
		return nil
	}

	// Canonical key-sorted order prevents deadlocks across concurrent replicas.
	ordered := make([]*quotaUsageDailyAgg, 0, len(aggs))
	for _, agg := range aggs {
		ordered = append(ordered, agg)
	}
	sort.Slice(ordered, func(i, j int) bool {
		a, b := ordered[i].key, ordered[j].key
		if a.scopeKind != b.scopeKind {
			return a.scopeKind < b.scopeKind
		}
		if a.scopeID != b.scopeID {
			return a.scopeID < b.scopeID
		}
		if a.projectScopeID != b.projectScopeID {
			return a.projectScopeID < b.projectScopeID
		}
		if !a.dayUTC.Equal(b.dayUTC) {
			return a.dayUTC.Before(b.dayUTC)
		}
		return a.weightRevision < b.weightRevision
	})

	satAdd := func(col string) string {
		return fmt.Sprintf(
			"%s = CASE WHEN EXCLUDED.%s > 9223372036854775807 - quota_usage_daily.%s THEN 9223372036854775807 ELSE quota_usage_daily.%s + EXCLUDED.%s END",
			col, col, col, col, col,
		)
	}
	overflowCond := func(col string) string {
		return fmt.Sprintf("EXCLUDED.%s > 9223372036854775807 - quota_usage_daily.%s", col, col)
	}

	upsertSQL := usageRebindSQL(dialectName, fmt.Sprintf(`
INSERT INTO quota_usage_daily (
	id, scope_kind, scope_id, project_scope_id, day_utc, weight_revision,
	input_tokens, output_tokens, cache_read_tokens, cache_write_tokens,
	input_weighted_millis, output_weighted_millis, cache_read_weighted_millis, cache_write_weighted_millis,
	event_count, input_known_events, output_known_events, cache_read_known_events, cache_write_known_events,
	excluded_anomalies, unmetered_calls, saturated, last_receipt_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (scope_kind, scope_id, project_scope_id, day_utc, weight_revision)
DO UPDATE SET
	saturated = CASE WHEN quota_usage_daily.saturated OR EXCLUDED.saturated
		OR %s OR %s OR %s OR %s
		OR %s OR %s OR %s OR %s
		THEN TRUE ELSE FALSE END,
	%s,
	%s,
	%s,
	%s,
	%s,
	%s,
	%s,
	%s,
	%s,
	%s,
	%s,
	%s,
	%s,
	%s,
	%s,
	last_receipt_at = CASE WHEN EXCLUDED.last_receipt_at > quota_usage_daily.last_receipt_at THEN EXCLUDED.last_receipt_at ELSE quota_usage_daily.last_receipt_at END`,
		overflowCond("input_tokens"),
		overflowCond("output_tokens"),
		overflowCond("cache_read_tokens"),
		overflowCond("cache_write_tokens"),
		overflowCond("input_weighted_millis"),
		overflowCond("output_weighted_millis"),
		overflowCond("cache_read_weighted_millis"),
		overflowCond("cache_write_weighted_millis"),
		satAdd("input_tokens"),
		satAdd("output_tokens"),
		satAdd("cache_read_tokens"),
		satAdd("cache_write_tokens"),
		satAdd("input_weighted_millis"),
		satAdd("output_weighted_millis"),
		satAdd("cache_read_weighted_millis"),
		satAdd("cache_write_weighted_millis"),
		satAdd("event_count"),
		satAdd("input_known_events"),
		satAdd("output_known_events"),
		satAdd("cache_read_known_events"),
		satAdd("cache_write_known_events"),
		satAdd("excluded_anomalies"),
		satAdd("unmetered_calls"),
	))

	for _, agg := range ordered {
		var res sql.Result
		args := []any{
			uuid.New(),
			agg.key.scopeKind,
			agg.key.scopeID,
			agg.key.projectScopeID,
			agg.key.dayUTC,
			agg.key.weightRevision,
			agg.inputTokens,
			agg.outputTokens,
			agg.cacheReadTokens,
			agg.cacheWriteTokens,
			agg.inputWeightedMillis,
			agg.outputWeightedMillis,
			agg.cacheReadWeighted,
			agg.cacheWriteWeighted,
			agg.eventCount,
			agg.inputKnownEvents,
			agg.outputKnownEvents,
			agg.cacheReadKnownEvents,
			agg.cacheWriteKnownEvents,
			agg.excludedAnomalies,
			agg.unmeteredCalls,
			agg.saturated,
			agg.lastReceiptAt,
		}
		if err := drv.Exec(ctx, upsertSQL, args, &res); err != nil {
			return mapError(err)
		}
	}
	return nil
}
