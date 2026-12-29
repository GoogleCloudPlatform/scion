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
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/entitlementbinding"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/hubsetting"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/limitdefinition"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/usagegroupbudgetseed"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
)

const usageGroupEpisodeTTLCoverDelay = 2 * time.Minute

type usageGroupSeedRow struct {
	dayUTC             time.Time
	projectScopeID     string
	tokensSummable     int64
	input              int64
	output             int64
	cacheRead          int64
	cacheWrite         int64
	calls              int64
	events             int64
	costUSDNanos       int64
	costUnpricedEvents int64
	costUnpricedTokens int64
	costMeteredEvents  int64
}

type usageGroupMemberSeedRow struct {
	dayUTC             time.Time
	projectScopeID     string
	billingUserID      string
	tokensSummable     int64
	calls              int64
	events             int64
	costUSDNanos       int64
	costUnpricedEvents int64
	costUnpricedTokens int64
	costMeteredEvents  int64
}

func groupEpisodeSeedOrigin(episodeID string) string {
	return store.UsageGroupRollupOriginSeed + ":" + episodeID
}

func utcMonthStart(ts time.Time) time.Time {
	t := ts.UTC()
	return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
}

func sqlBigIntSumExpr(dialectName, innerExpr string) string {
	if dialectName == dialect.Postgres {
		return fmt.Sprintf("CAST(LEAST(COALESCE(SUM(%s), 0), 9223372036854775807) AS BIGINT)", innerExpr)
	}
	// SQLite's SUM() raises "integer overflow" if the 64-bit integer sum
	// exceeds MaxInt64 (9223372036854775807). Splitting non-negative terms by
	// 1e9 preserves exact int64 precision up to MaxInt64 and saturates cleanly
	// without throwing.
	hi := fmt.Sprintf("COALESCE(SUM((%s) / 1000000000), 0)", innerExpr)
	lo := fmt.Sprintf("COALESCE(SUM((%s) %% 1000000000), 0)", innerExpr)
	totHi := fmt.Sprintf("((%s) + (%s) / 1000000000)", hi, lo)
	rem := fmt.Sprintf("((%s) %% 1000000000)", lo)
	return fmt.Sprintf(
		"CASE WHEN %s > 9223372036 OR (%s = 9223372036 AND %s > 854775807) THEN 9223372036854775807 ELSE %s * 1000000000 + %s END",
		totHi, totHi, rem, totHi, rem,
	)
}

// acquireGroupEpisodeAdvisoryLock takes a two-key per-group transaction-scoped
// PostgreSQL advisory lock (store.LockUsageGroupEpisode, StableProjectHash(groupID))
// so every episode lifecycle transition (open, close, seed pass) for groupID
// serializes cleanly across Hub replicas without sharing the single-key int8
// singleton lock space (D6a, O4, O5). On SQLite, transactions are already
// serialized by the single writer connection.
func acquireGroupEpisodeAdvisoryLock(ctx context.Context, drv dialect.Driver, groupID string) error {
	if drv.Dialect() != dialect.Postgres {
		return nil
	}
	return drv.Exec(
		ctx,
		"SELECT pg_advisory_xact_lock($1, $2)",
		[]any{int32(store.LockUsageGroupEpisode), store.StableProjectHash(groupID)},
		nil,
	)
}

func entUsageGroupSeedToStore(r *ent.UsageGroupBudgetSeed) *store.UsageGroupSeedEpisode {
	if r == nil {
		return nil
	}
	var members []string
	if len(r.FrozenMemberIds) > 0 {
		members = make([]string, len(r.FrozenMemberIds))
		copy(members, r.FrozenMemberIds)
	}
	var endedCopy *time.Time
	if r.EndedAt != nil {
		t := r.EndedAt.UTC()
		endedCopy = &t
	}
	return &store.UsageGroupSeedEpisode{
		ID:                r.ID.String(),
		GroupID:           r.GroupID,
		ActivatedAt:       r.ActivatedAt.UTC(),
		SeedFromUTC:       r.SeedFromUtc.UTC(),
		CutoffAt:          r.CutoffAt.UTC(),
		EndedAt:           endedCopy,
		FrozenMemberIDs:   members,
		MemberSnapshotSet: r.MemberSnapshotSet,
		Finalized:         r.Finalized,
		StateVersion:      r.StateVersion,
		CreatedAt:         r.CreatedAt.UTC(),
		UpdatedAt:         r.UpdatedAt.UTC(),
	}
}

// computeUnchargedGroupEpisodeRollupSeedWithDriver aggregates uncharged
// usage_events in [fromTS, toTS) for memberUserIDs using SQL GROUP BY
// (day_utc, project_id, billing_user_id), returning both pool-level
// (usage_group_rollups_daily) and per-member (usage_group_member_rollups_daily)
// rollup rows for system (project_scope_id="") and project-scoped
// (project_scope_id=<event project>) pools, plus the sorted list of touched
// project scopes (D6a, R5).
func computeUnchargedGroupEpisodeRollupSeedWithDriver(
	ctx context.Context,
	drv dialect.Driver,
	groupID string,
	memberUserIDs []string,
	fromTS, toTS time.Time,
) ([]usageGroupSeedRow, []usageGroupMemberSeedRow, []string, error) {
	if groupID == "" {
		return nil, nil, nil, fmt.Errorf("%w: group_id is required", store.ErrInvalidInput)
	}
	if len(memberUserIDs) == 0 || !toTS.After(fromTS) {
		return nil, nil, nil, nil
	}

	dialectName := drv.Dialect()
	fromUTC := fromTS.UTC().Truncate(time.Microsecond)
	toUTC := toTS.UTC().Truncate(time.Microsecond)

	dayExpr := "substr(event_ts, 1, 10)"
	var groupParam any = groupID
	notChargedClause := "(charged_group_ids IS NULL OR NOT EXISTS (SELECT 1 FROM json_each(usage_events.charged_group_ids) WHERE json_each.value = ?))"
	if dialectName == dialect.Postgres {
		dayExpr = "to_char(event_ts AT TIME ZONE 'UTC', 'YYYY-MM-DD')"
		b, err := json.Marshal([]string{groupID})
		if err != nil {
			return nil, nil, nil, fmt.Errorf("marshal group id json: %w", err)
		}
		groupParam = string(b)
		notChargedClause = "(charged_group_ids IS NULL OR NOT (charged_group_ids @> CAST(? AS jsonb)))"
	}

	sumTok := sqlBigIntSumExpr(dialectName, "CASE WHEN anomalous THEN 0 ELSE COALESCE(input, 0) + COALESCE(output, 0) + COALESCE(cache_read, 0) + COALESCE(cache_write, 0) END")
	sumIn := sqlBigIntSumExpr(dialectName, "CASE WHEN anomalous THEN 0 ELSE COALESCE(input, 0) END")
	sumOut := sqlBigIntSumExpr(dialectName, "CASE WHEN anomalous THEN 0 ELSE COALESCE(output, 0) END")
	sumCR := sqlBigIntSumExpr(dialectName, "CASE WHEN anomalous THEN 0 ELSE COALESCE(cache_read, 0) END")
	sumCW := sqlBigIntSumExpr(dialectName, "CASE WHEN anomalous THEN 0 ELSE COALESCE(cache_write, 0) END")
	sumCalls := sqlBigIntSumExpr(dialectName, "COALESCE(calls, 0)")
	cntEvents := "COUNT(*)"
	sumCostNanos := sqlBigIntSumExpr(dialectName, "CASE WHEN anomalous THEN 0 WHEN budget_charge_nanos IS NOT NULL AND cost_counts_unpriced IS NOT NULL AND budget_charge_nanos > 0 THEN budget_charge_nanos ELSE 0 END")
	sumCostUnpricedEv := sqlBigIntSumExpr(dialectName, "CASE WHEN budget_charge_nanos IS NOT NULL AND cost_counts_unpriced THEN 1 ELSE 0 END")
	sumCostUnpricedTok := sqlBigIntSumExpr(dialectName, "CASE WHEN anomalous THEN 0 WHEN budget_charge_nanos IS NOT NULL AND cost_counts_unpriced THEN CASE WHEN COALESCE(input, 0) + COALESCE(output, 0) + COALESCE(cache_read, 0) + COALESCE(cache_write, 0) > 0 THEN COALESCE(input, 0) + COALESCE(output, 0) + COALESCE(cache_read, 0) + COALESCE(cache_write, 0) ELSE 0 END ELSE 0 END")
	sumCostMeteredEv := sqlBigIntSumExpr(dialectName, "CASE WHEN budget_charge_nanos IS NOT NULL AND cost_counts_unpriced IS NOT NULL THEN 1 ELSE 0 END")

	membersJSON, err := json.Marshal(memberUserIDs)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("marshal member user ids: %w", err)
	}
	memberClause := "billing_user_id IN (SELECT value FROM json_each(?))"
	if dialectName == dialect.Postgres {
		memberClause = "billing_user_id IN (SELECT jsonb_array_elements_text(CAST(? AS jsonb)))"
	}

	args := []any{fromUTC, toUTC, toUTC, string(membersJSON), groupParam}

	query := fmt.Sprintf(`
SELECT
	%s AS day_str,
	COALESCE(project_id, '') AS proj_id,
	COALESCE(billing_user_id, '') AS uid,
	%s AS tok_sum,
	%s AS in_sum,
	%s AS out_sum,
	%s AS cr_sum,
	%s AS cw_sum,
	%s AS calls_sum,
	%s AS events_cnt,
	%s AS cost_nanos_sum,
	%s AS cost_unpriced_ev_sum,
	%s AS cost_unpriced_tok_sum,
	%s AS cost_metered_ev_sum
FROM usage_events
WHERE event_ts >= ? AND event_ts < ?
  AND received_at <= ?
  AND %s
  AND %s
GROUP BY %s, COALESCE(project_id, ''), COALESCE(billing_user_id, '')
ORDER BY day_str ASC, proj_id ASC, uid ASC`,
		dayExpr, sumTok, sumIn, sumOut, sumCR, sumCW, sumCalls, cntEvents,
		sumCostNanos, sumCostUnpricedEv, sumCostUnpricedTok, sumCostMeteredEv,
		memberClause, notChargedClause, dayExpr,
	)
	query = usageRebindSQL(dialectName, query)

	rows := &entsql.Rows{}
	if err := drv.Query(ctx, query, args, rows); err != nil {
		return nil, nil, nil, fmt.Errorf("query uncharged group episode seed: %w", err)
	}
	defer func() { _ = rows.Close() }()

	type rowKey struct {
		dayUTC time.Time
		projID string
	}
	type memberRowKey struct {
		dayUTC time.Time
		projID string
		uid    string
	}
	byKey := make(map[rowKey]*usageGroupSeedRow)
	byMemberKey := make(map[memberRowKey]*usageGroupMemberSeedRow)
	projectSet := make(map[string]struct{})

	addAgg := func(dayUTC time.Time, projID string, tok, in, out, cr, cw, calls, evCnt, costNanos, costUnpricedEv, costUnpricedTok, costMeteredEv int64) {
		k := rowKey{dayUTC: dayUTC, projID: projID}
		r, ok := byKey[k]
		if !ok {
			r = &usageGroupSeedRow{dayUTC: dayUTC, projectScopeID: projID}
			byKey[k] = r
		}
		r.tokensSummable = saturatingAddInt64(r.tokensSummable, tok)
		r.input = saturatingAddInt64(r.input, in)
		r.output = saturatingAddInt64(r.output, out)
		r.cacheRead = saturatingAddInt64(r.cacheRead, cr)
		r.cacheWrite = saturatingAddInt64(r.cacheWrite, cw)
		r.calls = saturatingAddInt64(r.calls, calls)
		r.events = saturatingAddInt64(r.events, evCnt)
		r.costUSDNanos = saturatingAddInt64(r.costUSDNanos, costNanos)
		r.costUnpricedEvents = saturatingAddInt64(r.costUnpricedEvents, costUnpricedEv)
		r.costUnpricedTokens = saturatingAddInt64(r.costUnpricedTokens, costUnpricedTok)
		r.costMeteredEvents = saturatingAddInt64(r.costMeteredEvents, costMeteredEv)
	}

	addMemberAgg := func(dayUTC time.Time, projID, uid string, tok, calls, evCnt, costNanos, costUnpricedEv, costUnpricedTok, costMeteredEv int64) {
		if uid == "" {
			return
		}
		k := memberRowKey{dayUTC: dayUTC, projID: projID, uid: uid}
		r, ok := byMemberKey[k]
		if !ok {
			r = &usageGroupMemberSeedRow{dayUTC: dayUTC, projectScopeID: projID, billingUserID: uid}
			byMemberKey[k] = r
		}
		r.tokensSummable = saturatingAddInt64(r.tokensSummable, tok)
		r.calls = saturatingAddInt64(r.calls, calls)
		r.events = saturatingAddInt64(r.events, evCnt)
		r.costUSDNanos = saturatingAddInt64(r.costUSDNanos, costNanos)
		r.costUnpricedEvents = saturatingAddInt64(r.costUnpricedEvents, costUnpricedEv)
		r.costUnpricedTokens = saturatingAddInt64(r.costUnpricedTokens, costUnpricedTok)
		r.costMeteredEvents = saturatingAddInt64(r.costMeteredEvents, costMeteredEv)
	}

	for rows.Next() {
		var dayStr, projID, uid string
		var tok, in, out, cr, cw, calls, evCnt, costNanos, costUnpricedEv, costUnpricedTok, costMeteredEv int64
		if err := rows.Scan(&dayStr, &projID, &uid, &tok, &in, &out, &cr, &cw, &calls, &evCnt, &costNanos, &costUnpricedEv, &costUnpricedTok, &costMeteredEv); err != nil {
			return nil, nil, nil, fmt.Errorf("scan uncharged group episode seed: %w", err)
		}
		dayUTC, err := time.Parse("2006-01-02", dayStr)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("parse seed day %q: %w", dayStr, err)
		}
		dayUTC = dayUTC.UTC()
		// Mirror ingest: write BOTH system (project_scope_id="") and project
		// (project_scope_id=<event project>) rows for every uncharged event.
		addAgg(dayUTC, "", tok, in, out, cr, cw, calls, evCnt, costNanos, costUnpricedEv, costUnpricedTok, costMeteredEv)
		addMemberAgg(dayUTC, "", uid, tok, calls, evCnt, costNanos, costUnpricedEv, costUnpricedTok, costMeteredEv)
		if projID != "" {
			addAgg(dayUTC, projID, tok, in, out, cr, cw, calls, evCnt, costNanos, costUnpricedEv, costUnpricedTok, costMeteredEv)
			addMemberAgg(dayUTC, projID, uid, tok, calls, evCnt, costNanos, costUnpricedEv, costUnpricedTok, costMeteredEv)
			projectSet[projID] = struct{}{}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, nil, fmt.Errorf("iterate uncharged group episode seed: %w", err)
	}

	outRows := make([]usageGroupSeedRow, 0, len(byKey))
	for _, r := range byKey {
		outRows = append(outRows, *r)
	}
	sort.Slice(outRows, func(i, j int) bool {
		if !outRows[i].dayUTC.Equal(outRows[j].dayUTC) {
			return outRows[i].dayUTC.Before(outRows[j].dayUTC)
		}
		return outRows[i].projectScopeID < outRows[j].projectScopeID
	})

	outMemberRows := make([]usageGroupMemberSeedRow, 0, len(byMemberKey))
	for _, r := range byMemberKey {
		outMemberRows = append(outMemberRows, *r)
	}
	sort.Slice(outMemberRows, func(i, j int) bool {
		if !outMemberRows[i].dayUTC.Equal(outMemberRows[j].dayUTC) {
			return outMemberRows[i].dayUTC.Before(outMemberRows[j].dayUTC)
		}
		if outMemberRows[i].projectScopeID != outMemberRows[j].projectScopeID {
			return outMemberRows[i].projectScopeID < outMemberRows[j].projectScopeID
		}
		return outMemberRows[i].billingUserID < outMemberRows[j].billingUserID
	})

	touchedProjects := make([]string, 0, len(projectSet))
	for p := range projectSet {
		touchedProjects = append(touchedProjects, p)
	}
	sort.Strings(touchedProjects)
	return outRows, outMemberRows, touchedProjects, nil
}

func clampedSubInt64(a, b int64) int64 {
	if a <= b {
		return 0
	}
	return a - b
}

// computeUnchargedGroupEpisodeRollupSeedFromScopeCountersWithDriver computes
// uncharged daily seed rows for days older than the usage_events retention
// cutoff by reading durable usage_scope_counters_daily (scope_kind='user_project')
// and subtracting any spend already recorded for groupID in
// usage_group_member_rollups_daily under other origins (ingest or prior
// episodes). This preserves accurate mid-month pooled group budget seeding even
// when raw usage_events retention is shortened to 7 days.
func computeUnchargedGroupEpisodeRollupSeedFromScopeCountersWithDriver(
	ctx context.Context,
	drv dialect.Driver,
	groupID, episodeID string,
	memberUserIDs []string,
	fromDayUTC, toDayUTC time.Time,
) ([]usageGroupSeedRow, []usageGroupMemberSeedRow, []string, error) {
	fromDay := utcDayStart(fromDayUTC)
	toDay := utcDayStart(toDayUTC)
	if groupID == "" || len(memberUserIDs) == 0 || !toDay.After(fromDay) {
		return nil, nil, nil, nil
	}

	// Sort candidate member IDs longest-first so prefix matching is exact even
	// if a user ID contains ':'.
	sortedMembers := make([]string, 0, len(memberUserIDs))
	seenMember := make(map[string]struct{}, len(memberUserIDs))
	for _, uid := range memberUserIDs {
		if uid == "" {
			continue
		}
		if _, dup := seenMember[uid]; dup {
			continue
		}
		seenMember[uid] = struct{}{}
		sortedMembers = append(sortedMembers, uid)
	}
	if len(sortedMembers) == 0 {
		return nil, nil, nil, nil
	}
	sort.Slice(sortedMembers, func(i, j int) bool {
		if len(sortedMembers[i]) != len(sortedMembers[j]) {
			return len(sortedMembers[i]) > len(sortedMembers[j])
		}
		return sortedMembers[i] < sortedMembers[j]
	})

	matchUserProject := func(scopeID string) (string, string, bool) {
		for _, uid := range sortedMembers {
			if len(scopeID) > len(uid) && scopeID[len(uid)] == ':' && strings.HasPrefix(scopeID, uid) {
				return uid, scopeID[len(uid)+1:], true
			}
		}
		return "", "", false
	}

	dialectName := drv.Dialect()
	// 1. Read already-charged member rollups for this group from other origins
	//    (origin='ingest' or prior episode seeds) so reactivations never
	//    double-count.
	type memberDayProjKey struct {
		dayUTC time.Time
		projID string
		uid    string
	}
	type counterVals struct {
		tokensSummable     int64
		calls              int64
		events             int64
		costUSDNanos       int64
		costUnpricedEvents int64
		costUnpricedTokens int64
		costMeteredEvents  int64
	}
	charged := make(map[memberDayProjKey]counterVals)

	origin := groupEpisodeSeedOrigin(episodeID)
	chargedQuery := usageRebindSQL(dialectName, fmt.Sprintf(`
SELECT
	day_utc,
	project_scope_id,
	billing_user_id,
	%s AS tok_sum,
	%s AS calls_sum,
	%s AS events_sum,
	%s AS cost_nanos_sum,
	%s AS cost_unpriced_ev_sum,
	%s AS cost_unpriced_tok_sum,
	%s AS cost_metered_ev_sum
FROM usage_group_member_rollups_daily
WHERE group_id = ?
  AND origin <> ?
  AND day_utc >= ? AND day_utc < ?
GROUP BY day_utc, project_scope_id, billing_user_id`,
		sqlBigIntSumExpr(dialectName, "tokens_summable"),
		sqlBigIntSumExpr(dialectName, "calls"),
		sqlBigIntSumExpr(dialectName, "events"),
		sqlBigIntSumExpr(dialectName, "cost_usd_nanos"),
		sqlBigIntSumExpr(dialectName, "cost_unpriced_events"),
		sqlBigIntSumExpr(dialectName, "cost_unpriced_tokens"),
		sqlBigIntSumExpr(dialectName, "cost_metered_events"),
	))
	cRows := &entsql.Rows{}
	if err := drv.Query(ctx, chargedQuery, []any{groupID, origin, fromDay, toDay}, cRows); err != nil {
		return nil, nil, nil, fmt.Errorf("query existing group member rollups for seed fallback: %w", err)
	}
	for cRows.Next() {
		var rawDay any
		var projID, uid string
		var v counterVals
		if err := cRows.Scan(&rawDay, &projID, &uid, &v.tokensSummable, &v.calls, &v.events, &v.costUSDNanos, &v.costUnpricedEvents, &v.costUnpricedTokens, &v.costMeteredEvents); err != nil {
			_ = cRows.Close()
			return nil, nil, nil, fmt.Errorf("scan existing group member rollup: %w", err)
		}
		ts, err := parseSQLTimestamp(rawDay)
		if err != nil || ts == nil {
			_ = cRows.Close()
			return nil, nil, nil, fmt.Errorf("parse existing group member rollup day: %w", err)
		}
		charged[memberDayProjKey{dayUTC: utcDayStart(*ts), projID: projID, uid: uid}] = v
	}
	if err := cRows.Err(); err != nil {
		_ = cRows.Close()
		return nil, nil, nil, fmt.Errorf("iterate existing group member rollups: %w", err)
	}
	_ = cRows.Close()

	// 2. Read durable user_project scope counters over [fromDay, toDay).
	scopeQuery := usageRebindSQL(dialectName, `
SELECT
	day_utc,
	scope_id,
	tokens_summable,
	calls,
	events,
	cost_usd_nanos,
	cost_unpriced_events,
	cost_unpriced_tokens,
	cost_metered_events
FROM usage_scope_counters_daily
WHERE scope_kind = ?
  AND day_utc >= ? AND day_utc < ?
ORDER BY day_utc ASC, scope_id ASC`)
	sRows := &entsql.Rows{}
	if err := drv.Query(ctx, scopeQuery, []any{store.UsageScopeKindUserProject, fromDay, toDay}, sRows); err != nil {
		return nil, nil, nil, fmt.Errorf("query scope counters for group seed fallback: %w", err)
	}
	defer func() { _ = sRows.Close() }()

	type rowKey struct {
		dayUTC time.Time
		projID string
	}
	byKey := make(map[rowKey]*usageGroupSeedRow)
	byMemberKey := make(map[memberDayProjKey]*usageGroupMemberSeedRow)
	projectSet := make(map[string]struct{})

	addAgg := func(dayUTC time.Time, projID string, v counterVals) {
		k := rowKey{dayUTC: dayUTC, projID: projID}
		r, ok := byKey[k]
		if !ok {
			r = &usageGroupSeedRow{dayUTC: dayUTC, projectScopeID: projID}
			byKey[k] = r
		}
		r.tokensSummable = saturatingAddInt64(r.tokensSummable, v.tokensSummable)
		r.calls = saturatingAddInt64(r.calls, v.calls)
		r.events = saturatingAddInt64(r.events, v.events)
		r.costUSDNanos = saturatingAddInt64(r.costUSDNanos, v.costUSDNanos)
		r.costUnpricedEvents = saturatingAddInt64(r.costUnpricedEvents, v.costUnpricedEvents)
		r.costUnpricedTokens = saturatingAddInt64(r.costUnpricedTokens, v.costUnpricedTokens)
		r.costMeteredEvents = saturatingAddInt64(r.costMeteredEvents, v.costMeteredEvents)
	}
	addMemberAgg := func(dayUTC time.Time, projID, uid string, v counterVals) {
		k := memberDayProjKey{dayUTC: dayUTC, projID: projID, uid: uid}
		r, ok := byMemberKey[k]
		if !ok {
			r = &usageGroupMemberSeedRow{dayUTC: dayUTC, projectScopeID: projID, billingUserID: uid}
			byMemberKey[k] = r
		}
		r.tokensSummable = saturatingAddInt64(r.tokensSummable, v.tokensSummable)
		r.calls = saturatingAddInt64(r.calls, v.calls)
		r.events = saturatingAddInt64(r.events, v.events)
		r.costUSDNanos = saturatingAddInt64(r.costUSDNanos, v.costUSDNanos)
		r.costUnpricedEvents = saturatingAddInt64(r.costUnpricedEvents, v.costUnpricedEvents)
		r.costUnpricedTokens = saturatingAddInt64(r.costUnpricedTokens, v.costUnpricedTokens)
		r.costMeteredEvents = saturatingAddInt64(r.costMeteredEvents, v.costMeteredEvents)
	}

	for sRows.Next() {
		var rawDay any
		var scopeID string
		var tot counterVals
		if err := sRows.Scan(&rawDay, &scopeID, &tot.tokensSummable, &tot.calls, &tot.events, &tot.costUSDNanos, &tot.costUnpricedEvents, &tot.costUnpricedTokens, &tot.costMeteredEvents); err != nil {
			return nil, nil, nil, fmt.Errorf("scan scope counter for group seed fallback: %w", err)
		}
		uid, projID, ok := matchUserProject(scopeID)
		if !ok {
			continue
		}
		ts, err := parseSQLTimestamp(rawDay)
		if err != nil || ts == nil {
			return nil, nil, nil, fmt.Errorf("parse scope counter day: %w", err)
		}
		dayUTC := utcDayStart(*ts)
		prev := charged[memberDayProjKey{dayUTC: dayUTC, projID: projID, uid: uid}]
		rem := counterVals{
			tokensSummable:     clampedSubInt64(tot.tokensSummable, prev.tokensSummable),
			calls:              clampedSubInt64(tot.calls, prev.calls),
			events:             clampedSubInt64(tot.events, prev.events),
			costUSDNanos:       clampedSubInt64(tot.costUSDNanos, prev.costUSDNanos),
			costUnpricedEvents: clampedSubInt64(tot.costUnpricedEvents, prev.costUnpricedEvents),
			costUnpricedTokens: clampedSubInt64(tot.costUnpricedTokens, prev.costUnpricedTokens),
			costMeteredEvents:  clampedSubInt64(tot.costMeteredEvents, prev.costMeteredEvents),
		}
		if rem.tokensSummable == 0 && rem.calls == 0 && rem.events == 0 && rem.costUSDNanos == 0 && rem.costUnpricedEvents == 0 && rem.costUnpricedTokens == 0 && rem.costMeteredEvents == 0 {
			continue
		}
		addAgg(dayUTC, "", rem)
		addMemberAgg(dayUTC, "", uid, rem)
		if projID != "" {
			addAgg(dayUTC, projID, rem)
			addMemberAgg(dayUTC, projID, uid, rem)
			projectSet[projID] = struct{}{}
		}
	}
	if err := sRows.Err(); err != nil {
		return nil, nil, nil, fmt.Errorf("iterate scope counters for group seed fallback: %w", err)
	}

	outRows := make([]usageGroupSeedRow, 0, len(byKey))
	for _, r := range byKey {
		outRows = append(outRows, *r)
	}
	sort.Slice(outRows, func(i, j int) bool {
		if !outRows[i].dayUTC.Equal(outRows[j].dayUTC) {
			return outRows[i].dayUTC.Before(outRows[j].dayUTC)
		}
		return outRows[i].projectScopeID < outRows[j].projectScopeID
	})

	outMemberRows := make([]usageGroupMemberSeedRow, 0, len(byMemberKey))
	for _, r := range byMemberKey {
		outMemberRows = append(outMemberRows, *r)
	}
	sort.Slice(outMemberRows, func(i, j int) bool {
		if !outMemberRows[i].dayUTC.Equal(outMemberRows[j].dayUTC) {
			return outMemberRows[i].dayUTC.Before(outMemberRows[j].dayUTC)
		}
		if outMemberRows[i].projectScopeID != outMemberRows[j].projectScopeID {
			return outMemberRows[i].projectScopeID < outMemberRows[j].projectScopeID
		}
		return outMemberRows[i].billingUserID < outMemberRows[j].billingUserID
	})

	touchedProjects := make([]string, 0, len(projectSet))
	for p := range projectSet {
		touchedProjects = append(touchedProjects, p)
	}
	sort.Strings(touchedProjects)
	return outRows, outMemberRows, touchedProjects, nil
}

func mergeGroupSeedRows(a, b []usageGroupSeedRow) []usageGroupSeedRow {
	if len(a) == 0 {
		return b
	}
	if len(b) == 0 {
		return a
	}
	type k struct {
		dayUTC time.Time
		projID string
	}
	m := make(map[k]*usageGroupSeedRow, len(a)+len(b))
	add := func(list []usageGroupSeedRow) {
		for _, r := range list {
			key := k{dayUTC: utcDayStart(r.dayUTC), projID: r.projectScopeID}
			cur, ok := m[key]
			if !ok {
				cp := r
				cp.dayUTC = key.dayUTC
				m[key] = &cp
				continue
			}
			cur.tokensSummable = saturatingAddInt64(cur.tokensSummable, r.tokensSummable)
			cur.input = saturatingAddInt64(cur.input, r.input)
			cur.output = saturatingAddInt64(cur.output, r.output)
			cur.cacheRead = saturatingAddInt64(cur.cacheRead, r.cacheRead)
			cur.cacheWrite = saturatingAddInt64(cur.cacheWrite, r.cacheWrite)
			cur.calls = saturatingAddInt64(cur.calls, r.calls)
			cur.events = saturatingAddInt64(cur.events, r.events)
			cur.costUSDNanos = saturatingAddInt64(cur.costUSDNanos, r.costUSDNanos)
			cur.costUnpricedEvents = saturatingAddInt64(cur.costUnpricedEvents, r.costUnpricedEvents)
			cur.costUnpricedTokens = saturatingAddInt64(cur.costUnpricedTokens, r.costUnpricedTokens)
			cur.costMeteredEvents = saturatingAddInt64(cur.costMeteredEvents, r.costMeteredEvents)
		}
	}
	add(a)
	add(b)
	out := make([]usageGroupSeedRow, 0, len(m))
	for _, r := range m {
		out = append(out, *r)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].dayUTC.Equal(out[j].dayUTC) {
			return out[i].dayUTC.Before(out[j].dayUTC)
		}
		return out[i].projectScopeID < out[j].projectScopeID
	})
	return out
}

func mergeGroupMemberSeedRows(a, b []usageGroupMemberSeedRow) []usageGroupMemberSeedRow {
	if len(a) == 0 {
		return b
	}
	if len(b) == 0 {
		return a
	}
	type k struct {
		dayUTC time.Time
		projID string
		uid    string
	}
	m := make(map[k]*usageGroupMemberSeedRow, len(a)+len(b))
	add := func(list []usageGroupMemberSeedRow) {
		for _, r := range list {
			key := k{dayUTC: utcDayStart(r.dayUTC), projID: r.projectScopeID, uid: r.billingUserID}
			cur, ok := m[key]
			if !ok {
				cp := r
				cp.dayUTC = key.dayUTC
				m[key] = &cp
				continue
			}
			cur.tokensSummable = saturatingAddInt64(cur.tokensSummable, r.tokensSummable)
			cur.calls = saturatingAddInt64(cur.calls, r.calls)
			cur.events = saturatingAddInt64(cur.events, r.events)
			cur.costUSDNanos = saturatingAddInt64(cur.costUSDNanos, r.costUSDNanos)
			cur.costUnpricedEvents = saturatingAddInt64(cur.costUnpricedEvents, r.costUnpricedEvents)
			cur.costUnpricedTokens = saturatingAddInt64(cur.costUnpricedTokens, r.costUnpricedTokens)
			cur.costMeteredEvents = saturatingAddInt64(cur.costMeteredEvents, r.costMeteredEvents)
		}
	}
	add(a)
	add(b)
	out := make([]usageGroupMemberSeedRow, 0, len(m))
	for _, r := range m {
		out = append(out, *r)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].dayUTC.Equal(out[j].dayUTC) {
			return out[i].dayUTC.Before(out[j].dayUTC)
		}
		if out[i].projectScopeID != out[j].projectScopeID {
			return out[i].projectScopeID < out[j].projectScopeID
		}
		return out[i].billingUserID < out[j].billingUserID
	})
	return out
}

func mergeSortedStrings(a, b []string) []string {
	if len(a) == 0 {
		return b
	}
	if len(b) == 0 {
		return a
	}
	set := make(map[string]struct{}, len(a)+len(b))
	for _, s := range a {
		set[s] = struct{}{}
	}
	for _, s := range b {
		set[s] = struct{}{}
	}
	out := make([]string, 0, len(set))
	for s := range set {
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

// replaceUsageGroupEpisodeRollupSeedWithDriver replaces ONLY rows tagged with
// origin="seed:<episodeID>" for groupID inside an existing transaction in both
// usage_group_rollups_daily and usage_group_member_rollups_daily. It never
// touches origin="ingest" or any other episode's seed rows (D6a).
func replaceUsageGroupEpisodeRollupSeedWithDriver(
	ctx context.Context,
	drv dialect.Driver,
	groupID, episodeID string,
	rows []usageGroupSeedRow,
	memberRows []usageGroupMemberSeedRow,
) error {
	origin := groupEpisodeSeedOrigin(episodeID)
	dialectName := drv.Dialect()
	delSQL := usageRebindSQL(dialectName, `
DELETE FROM usage_group_rollups_daily
WHERE group_id = ?
  AND origin = ?`)
	if err := drv.Exec(ctx, delSQL, []any{groupID, origin}, nil); err != nil {
		return fmt.Errorf("delete existing episode seed rollups: %w", err)
	}

	delMemberSQL := usageRebindSQL(dialectName, `
DELETE FROM usage_group_member_rollups_daily
WHERE group_id = ?
  AND origin = ?`)
	if err := drv.Exec(ctx, delMemberSQL, []any{groupID, origin}, nil); err != nil {
		return fmt.Errorf("delete existing episode seed member rollups: %w", err)
	}

	if len(rows) > 0 {
		insSQL := usageRebindSQL(dialectName, `
INSERT INTO usage_group_rollups_daily
	(id, day_utc, group_id, project_scope_id, origin, tokens_summable, input, output, cache_read, cache_write, calls, events, cost_usd_nanos, cost_unpriced_events, cost_unpriced_tokens, cost_metered_events)
VALUES
	(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
		for _, r := range rows {
			if err := drv.Exec(ctx, insSQL, []any{
				uuid.New().String(),
				utcDayStart(r.dayUTC),
				groupID,
				r.projectScopeID,
				origin,
				r.tokensSummable,
				r.input,
				r.output,
				r.cacheRead,
				r.cacheWrite,
				r.calls,
				r.events,
				r.costUSDNanos,
				r.costUnpricedEvents,
				r.costUnpricedTokens,
				r.costMeteredEvents,
			}, nil); err != nil {
				return fmt.Errorf("insert episode seed rollup %s (%s): %w", r.dayUTC.UTC().Format("2006-01-02"), r.projectScopeID, err)
			}
		}
	}

	if len(memberRows) > 0 {
		insMemberSQL := usageRebindSQL(dialectName, `
INSERT INTO usage_group_member_rollups_daily
	(id, day_utc, group_id, project_scope_id, billing_user_id, origin, tokens_summable, calls, events, cost_usd_nanos, cost_unpriced_events, cost_unpriced_tokens, cost_metered_events)
VALUES
	(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
		for _, r := range memberRows {
			if r.billingUserID == "" {
				continue
			}
			if err := drv.Exec(ctx, insMemberSQL, []any{
				uuid.New().String(),
				utcDayStart(r.dayUTC),
				groupID,
				r.projectScopeID,
				r.billingUserID,
				origin,
				r.tokensSummable,
				r.calls,
				r.events,
				r.costUSDNanos,
				r.costUnpricedEvents,
				r.costUnpricedTokens,
				r.costMeteredEvents,
			}, nil); err != nil {
				return fmt.Errorf("insert episode seed member rollup %s (%s/%s): %w", r.dayUTC.UTC().Format("2006-01-02"), r.projectScopeID, r.billingUserID, err)
			}
		}
	}
	return nil
}

// OpenUsageGroupChargingEpisode implements store.UsageBudgetStore.OpenUsageGroupChargingEpisode.
//
// Under the per-group advisory lock:
//   - If an open episode (ended_at IS NULL) already exists for groupID, returns
//     (existing, opened=false, nil) — bindings activating inside an open
//     episode trigger NO seed (D6a).
//   - Otherwise creates a new episode with seed_from_utc = max(utcMonthStart(activatedAt),
//     previousEpisode.ended_at) and cutoff_at = activatedAt + 2m.
func (s *UsageLedgerStore) OpenUsageGroupChargingEpisode(
	ctx context.Context,
	groupID string,
	activatedAt time.Time,
) (*store.UsageGroupSeedEpisode, bool, error) {
	if groupID == "" {
		return nil, false, fmt.Errorf("%w: group_id is required", store.ErrInvalidInput)
	}
	if activatedAt.IsZero() {
		activatedAt = time.Now().UTC()
	}
	activatedAt = activatedAt.UTC().Truncate(time.Microsecond)

	tx, err := s.client.Tx(ctx)
	if err != nil {
		return nil, false, mapError(err)
	}
	defer func() { _ = tx.Rollback() }()

	txClient := tx.Client()
	drv := txClient.Driver()
	if err := acquireGroupEpisodeAdvisoryLock(ctx, drv, groupID); err != nil {
		return nil, false, fmt.Errorf("acquire group episode lock: %w", err)
	}

	existingOpen, err := txClient.UsageGroupBudgetSeed.Query().
		Where(
			usagegroupbudgetseed.GroupIDEQ(groupID),
			usagegroupbudgetseed.EndedAtIsNil(),
		).
		Order(ent.Desc(usagegroupbudgetseed.FieldActivatedAt)).
		First(ctx)
	if err != nil && !ent.IsNotFound(err) {
		return nil, false, mapError(err)
	}
	if existingOpen != nil {
		if err := tx.Commit(); err != nil {
			return nil, false, mapError(err)
		}
		return entUsageGroupSeedToStore(existingOpen), false, nil
	}

	// Determine seed_from_utc = max(min(current UTC week start, current UTC month start),
	// previous episode's ended_at, previous episode's cutoff_at) so a weekly
	// pooled rule crossing a month boundary covers the full week while a rapid
	// close-before-cutoff and reopen never overlaps the previous episode's
	// [seed_from, cutoff_at) seed window (D6a, R1).
	seedFrom := utcMonthStart(activatedAt)
	weekStart, _ := store.UTCWeekWindow(activatedAt)
	if weekStart.Before(seedFrom) {
		seedFrom = weekStart
	}
	prevClosed, err := txClient.UsageGroupBudgetSeed.Query().
		Where(
			usagegroupbudgetseed.GroupIDEQ(groupID),
			usagegroupbudgetseed.EndedAtNotNil(),
		).
		Order(ent.Desc(usagegroupbudgetseed.FieldEndedAt)).
		First(ctx)
	if err != nil && !ent.IsNotFound(err) {
		return nil, false, mapError(err)
	}
	if prevClosed != nil {
		if prevClosed.EndedAt != nil {
			prevEnd := prevClosed.EndedAt.UTC().Truncate(time.Microsecond)
			if prevEnd.After(seedFrom) {
				seedFrom = prevEnd
			}
		}
		prevCutoff := prevClosed.CutoffAt.UTC().Truncate(time.Microsecond)
		if prevCutoff.After(seedFrom) {
			seedFrom = prevCutoff
		}
		// Guarantee strict uniqueness on (group_id, activated_at) if a rapid
		// close+reopen occurs within the same microsecond.
		if !activatedAt.After(prevClosed.ActivatedAt.UTC()) {
			activatedAt = prevClosed.ActivatedAt.UTC().Add(time.Microsecond)
		}
	}

	now := time.Now().UTC().Truncate(time.Microsecond)
	cutoffAt := activatedAt.Add(usageGroupEpisodeTTLCoverDelay)
	created, err := txClient.UsageGroupBudgetSeed.Create().
		SetID(uuid.New()).
		SetGroupID(groupID).
		SetActivatedAt(activatedAt).
		SetSeedFromUtc(seedFrom).
		SetCutoffAt(cutoffAt).
		SetMemberSnapshotSet(false).
		SetFinalized(false).
		SetStateVersion(1).
		SetCreatedAt(now).
		SetUpdatedAt(now).
		Save(ctx)
	if err != nil {
		return nil, false, mapError(err)
	}
	if err := tx.Commit(); err != nil {
		return nil, false, mapError(err)
	}
	return entUsageGroupSeedToStore(created), true, nil
}

// CloseUsageGroupChargingEpisodeIfInactive implements
// store.UsageBudgetStore.CloseUsageGroupChargingEpisodeIfInactive.
func (s *UsageLedgerStore) CloseUsageGroupChargingEpisodeIfInactive(
	ctx context.Context,
	groupID string,
	endedAt time.Time,
) (*store.UsageGroupSeedEpisode, bool, error) {
	if groupID == "" {
		return nil, false, fmt.Errorf("%w: group_id is required", store.ErrInvalidInput)
	}
	if endedAt.IsZero() {
		endedAt = time.Now().UTC()
	}
	endedAt = endedAt.UTC().Truncate(time.Microsecond)

	tx, err := s.client.Tx(ctx)
	if err != nil {
		return nil, false, mapError(err)
	}
	defer func() { _ = tx.Rollback() }()

	txClient := tx.Client()
	drv := txClient.Driver()
	if err := acquireGroupEpisodeAdvisoryLock(ctx, drv, groupID); err != nil {
		return nil, false, fmt.Errorf("acquire group episode lock: %w", err)
	}

	// Check whether groupID still has ANY active pooled binding (day or month, any scope, tokens or cost).
	defs, err := txClient.LimitDefinition.Query().
		Where(limitdefinition.NameIn(store.PooledGroupBudgetLimitNames()...)).
		All(ctx)
	if err != nil {
		return nil, false, mapError(err)
	}
	if len(defs) > 0 {
		defIDs := make([]uuid.UUID, 0, len(defs))
		for _, d := range defs {
			defIDs = append(defIDs, d.ID)
		}
		hasActive, err := txClient.EntitlementBinding.Query().
			Where(
				entitlementbinding.LimitDefinitionIDIn(defIDs...),
				entitlementbinding.SubjectTypeEQ(store.EntitlementSubjectGroup),
				entitlementbinding.SubjectIDEQ(groupID),
				entitlementbinding.ValueGT(0),
			).
			Exist(ctx)
		if err != nil {
			return nil, false, mapError(err)
		}
		if hasActive {
			if err := tx.Commit(); err != nil {
				return nil, false, mapError(err)
			}
			return nil, false, nil
		}
	}

	openEp, err := txClient.UsageGroupBudgetSeed.Query().
		Where(
			usagegroupbudgetseed.GroupIDEQ(groupID),
			usagegroupbudgetseed.EndedAtIsNil(),
		).
		Order(ent.Desc(usagegroupbudgetseed.FieldActivatedAt)).
		First(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			if commitErr := tx.Commit(); commitErr != nil {
				return nil, false, mapError(commitErr)
			}
			return nil, false, nil
		}
		return nil, false, mapError(err)
	}

	now := time.Now().UTC().Truncate(time.Microsecond)
	n, err := txClient.UsageGroupBudgetSeed.Update().
		Where(
			usagegroupbudgetseed.IDEQ(openEp.ID),
			usagegroupbudgetseed.StateVersionEQ(openEp.StateVersion),
		).
		SetEndedAt(endedAt).
		SetStateVersion(openEp.StateVersion + 1).
		SetUpdatedAt(now).
		Save(ctx)
	if err != nil {
		return nil, false, mapError(err)
	}
	if n == 0 {
		return nil, false, store.ErrBudgetStateConflict
	}

	updated, err := txClient.UsageGroupBudgetSeed.Get(ctx, openEp.ID)
	if err != nil {
		return nil, false, mapError(err)
	}
	if err := tx.Commit(); err != nil {
		return nil, false, mapError(err)
	}
	return entUsageGroupSeedToStore(updated), true, nil
}

// ExecuteUsageGroupEpisodeSeedPass implements
// store.UsageBudgetStore.ExecuteUsageGroupEpisodeSeedPass.
func (s *UsageLedgerStore) ExecuteUsageGroupEpisodeSeedPass(
	ctx context.Context,
	in store.UsageGroupEpisodeSeedPassInput,
) (*store.UsageGroupEpisodeSeedPassResult, error) {
	if in.EpisodeID == "" || in.GroupID == "" {
		return nil, fmt.Errorf("%w: episode_id and group_id are required", store.ErrInvalidInput)
	}
	epUUID, err := uuid.Parse(in.EpisodeID)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid episode_id: %v", store.ErrInvalidInput, err)
	}
	now := in.Now.UTC().Truncate(time.Microsecond)
	if now.IsZero() {
		now = time.Now().UTC().Truncate(time.Microsecond)
	}

	var outRes *store.UsageGroupEpisodeSeedPassResult
	runOnce := func() error {
		tx, err := s.client.Tx(ctx)
		if err != nil {
			return mapError(err)
		}
		defer func() { _ = tx.Rollback() }()

		txClient := tx.Client()
		drv := txClient.Driver()
		if err := acquireGroupEpisodeAdvisoryLock(ctx, drv, in.GroupID); err != nil {
			return fmt.Errorf("acquire group episode lock: %w", err)
		}

		ep, err := txClient.UsageGroupBudgetSeed.Query().
			Where(
				usagegroupbudgetseed.IDEQ(epUUID),
				usagegroupbudgetseed.GroupIDEQ(in.GroupID),
			).
			Only(ctx)
		if err != nil {
			return mapError(err)
		}

		// Finalized episodes are immutable forever (D6a).
		if ep.Finalized {
			if err := tx.Commit(); err != nil {
				return mapError(err)
			}
			outRes = &store.UsageGroupEpisodeSeedPassResult{
				Episode:   entUsageGroupSeedToStore(ep),
				DidMutate: false,
			}
			return nil
		}

		frozenMembers := ep.FrozenMemberIds
		memberSnapshotSet := ep.MemberSnapshotSet
		if !memberSnapshotSet {
			members, err := NewGroupStore(txClient).GetEffectiveGroupMemberUserIDs(ctx, in.GroupID)
			if err != nil {
				return fmt.Errorf("snapshot effective group members: %w", err)
			}
			frozenMembers = members
			memberSnapshotSet = true
		}

		effectiveFrom := ep.SeedFromUtc.UTC()
		effectiveTo := ep.CutoffAt.UTC()

		var seedRows []usageGroupSeedRow
		var memberSeedRows []usageGroupMemberSeedRow
		var touchedProjects []string
		if len(frozenMembers) > 0 && effectiveTo.After(effectiveFrom) {
			eventsFrom := effectiveFrom
			if !in.LedgerRetentionCutoff.IsZero() && effectiveFrom.Before(in.LedgerRetentionCutoff.UTC()) {
				// Raw usage_events prior to LedgerRetentionCutoff may already
				// have been swept. Seed completed UTC days prior to the first
				// guaranteed-complete day in usage_events from durable
				// usage_scope_counters_daily, and seed the remaining tail from
				// usage_events for exact cutoff/charged_group_ids semantics.
				rollupFromDay := utcDayStart(effectiveFrom)
				splitDay := utcDayStart(in.LedgerRetentionCutoff.UTC()).AddDate(0, 0, 1)
				cutoffDay := utcDayStart(effectiveTo)
				if splitDay.After(cutoffDay) {
					splitDay = cutoffDay
				}
				if splitDay.After(rollupFromDay) {
					rRows, rMembers, rProjects, err := computeUnchargedGroupEpisodeRollupSeedFromScopeCountersWithDriver(
						ctx, drv, in.GroupID, ep.ID.String(), frozenMembers, rollupFromDay, splitDay,
					)
					if err != nil {
						return fmt.Errorf("compute uncharged group episode seed from rollups: %w", err)
					}
					seedRows = rRows
					memberSeedRows = rMembers
					touchedProjects = rProjects
				}
				if splitDay.After(eventsFrom) {
					eventsFrom = splitDay
				}
			}
			if effectiveTo.After(eventsFrom) {
				eRows, eMembers, eProjects, err := computeUnchargedGroupEpisodeRollupSeedWithDriver(
					ctx, drv, in.GroupID, frozenMembers, eventsFrom, effectiveTo,
				)
				if err != nil {
					return fmt.Errorf("compute uncharged group episode seed: %w", err)
				}
				seedRows = mergeGroupSeedRows(seedRows, eRows)
				memberSeedRows = mergeGroupMemberSeedRows(memberSeedRows, eMembers)
				touchedProjects = mergeSortedStrings(touchedProjects, eProjects)
			}
		}

		if err := replaceUsageGroupEpisodeRollupSeedWithDriver(ctx, drv, in.GroupID, ep.ID.String(), seedRows, memberSeedRows); err != nil {
			return fmt.Errorf("replace group episode rollup seed: %w", err)
		}

		finalized := in.IsFinalPass || !now.Before(ep.CutoffAt.UTC())

		upd := txClient.UsageGroupBudgetSeed.Update().
			Where(
				usagegroupbudgetseed.IDEQ(ep.ID),
				usagegroupbudgetseed.StateVersionEQ(ep.StateVersion),
			).
			SetMemberSnapshotSet(memberSnapshotSet).
			SetFinalized(finalized).
			SetStateVersion(ep.StateVersion + 1).
			SetUpdatedAt(now)
		if len(frozenMembers) > 0 {
			upd = upd.SetFrozenMemberIds(frozenMembers)
		} else {
			upd = upd.ClearFrozenMemberIds()
		}
		n, err := upd.Save(ctx)
		if err != nil {
			return mapError(err)
		}
		if n == 0 {
			return store.ErrBudgetStateConflict
		}

		saved, err := txClient.UsageGroupBudgetSeed.Get(ctx, ep.ID)
		if err != nil {
			return mapError(err)
		}
		if err := tx.Commit(); err != nil {
			return mapError(err)
		}
		outRes = &store.UsageGroupEpisodeSeedPassResult{
			Episode:             entUsageGroupSeedToStore(saved),
			DidMutate:           true,
			TouchedProjectScope: touchedProjects,
		}
		return nil
	}

	for attempt := 0; attempt < 4; attempt++ {
		err = runOnce()
		if err == nil {
			return outRes, nil
		}
		if !errors.Is(err, store.ErrBudgetStateConflict) {
			return nil, err
		}
	}
	return nil, err
}

// GetUsageGroupSeedEpisode implements store.UsageBudgetStore.GetUsageGroupSeedEpisode.
func (s *UsageLedgerStore) GetUsageGroupSeedEpisode(ctx context.Context, episodeID string) (*store.UsageGroupSeedEpisode, error) {
	epUUID, err := uuid.Parse(episodeID)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid episode_id: %v", store.ErrInvalidInput, err)
	}
	row, err := s.client.UsageGroupBudgetSeed.Get(ctx, epUUID)
	if err != nil {
		return nil, mapError(err)
	}
	return entUsageGroupSeedToStore(row), nil
}

// GetOpenUsageGroupChargingEpisode implements store.UsageBudgetStore.GetOpenUsageGroupChargingEpisode.
func (s *UsageLedgerStore) GetOpenUsageGroupChargingEpisode(ctx context.Context, groupID string) (*store.UsageGroupSeedEpisode, error) {
	if groupID == "" {
		return nil, fmt.Errorf("%w: group_id is required", store.ErrInvalidInput)
	}
	row, err := s.client.UsageGroupBudgetSeed.Query().
		Where(
			usagegroupbudgetseed.GroupIDEQ(groupID),
			usagegroupbudgetseed.EndedAtIsNil(),
		).
		Order(ent.Desc(usagegroupbudgetseed.FieldActivatedAt)).
		First(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	return entUsageGroupSeedToStore(row), nil
}

// ListIncompleteUsageGroupSeedEpisodes implements store.UsageBudgetStore.ListIncompleteUsageGroupSeedEpisodes.
func (s *UsageLedgerStore) ListIncompleteUsageGroupSeedEpisodes(ctx context.Context) ([]*store.UsageGroupSeedEpisode, error) {
	rows, err := s.client.UsageGroupBudgetSeed.Query().
		Where(usagegroupbudgetseed.FinalizedEQ(false)).
		Order(ent.Asc(usagegroupbudgetseed.FieldActivatedAt)).
		All(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	out := make([]*store.UsageGroupSeedEpisode, 0, len(rows))
	for _, r := range rows {
		out = append(out, entUsageGroupSeedToStore(r))
	}
	return out, nil
}

// ListUsageGroupSeedEpisodesOverlapping implements store.UsageBudgetStore.ListUsageGroupSeedEpisodesOverlapping.
func (s *UsageLedgerStore) ListUsageGroupSeedEpisodesOverlapping(
	ctx context.Context,
	groupID string,
	windowStartUTC, windowEndUTC time.Time,
) ([]*store.UsageGroupSeedEpisode, error) {
	if groupID == "" || !windowEndUTC.After(windowStartUTC) {
		return nil, nil
	}
	rows, err := s.client.UsageGroupBudgetSeed.Query().
		Where(
			usagegroupbudgetseed.GroupIDEQ(groupID),
			usagegroupbudgetseed.MemberSnapshotSetEQ(true),
			usagegroupbudgetseed.SeedFromUtcLT(windowEndUTC.UTC()),
			usagegroupbudgetseed.CutoffAtGT(windowStartUTC.UTC()),
		).
		Order(ent.Asc(usagegroupbudgetseed.FieldActivatedAt)).
		All(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	out := make([]*store.UsageGroupSeedEpisode, 0, len(rows))
	for _, r := range rows {
		out = append(out, entUsageGroupSeedToStore(r))
	}
	return out, nil
}

// QueryGroupMemberUsageBreakdown implements store.UsageBudgetStore.QueryGroupMemberUsageBreakdown.
// Aggregates per-member consumption from durable usage_group_member_rollups_daily
// (combining origin='ingest' and all episode origin='seed:<id>' rows), so
// monthly member breakdowns remain exact and match pool totals even after raw
// usage_events older than 7 days are swept.
func (s *UsageLedgerStore) QueryGroupMemberUsageBreakdown(
	ctx context.Context,
	groupID, projectScopeID string,
	_ []*store.UsageGroupSeedEpisode,
	windowStartUTC, windowEndUTC time.Time,
) ([]store.UsageGroupMemberBreakdown, error) {
	if groupID == "" || !windowEndUTC.After(windowStartUTC) {
		return nil, nil
	}

	drv := s.client.Driver()
	dialectName := drv.Dialect()
	fromDay := utcDayStart(windowStartUTC)
	toTS := windowEndUTC.UTC().Truncate(time.Microsecond)

	sumTok := sqlBigIntSumExpr(dialectName, "tokens_summable")
	sumCalls := sqlBigIntSumExpr(dialectName, "calls")
	sumEvents := sqlBigIntSumExpr(dialectName, "events")
	sumCostNanos := sqlBigIntSumExpr(dialectName, "cost_usd_nanos")
	sumCostUnpricedEv := sqlBigIntSumExpr(dialectName, "cost_unpriced_events")
	sumCostUnpricedTok := sqlBigIntSumExpr(dialectName, "cost_unpriced_tokens")
	sumCostMeteredEv := sqlBigIntSumExpr(dialectName, "cost_metered_events")

	query := fmt.Sprintf(`
SELECT
	billing_user_id AS uid,
	%s AS tok_sum,
	%s AS calls_sum,
	%s AS events_cnt,
	%s AS cost_nanos_sum,
	%s AS cost_unpriced_ev_sum,
	%s AS cost_unpriced_tok_sum,
	%s AS cost_metered_ev_sum
FROM usage_group_member_rollups_daily
WHERE group_id = ?
  AND project_scope_id = ?
  AND day_utc >= ? AND day_utc < ?
GROUP BY billing_user_id
ORDER BY tok_sum DESC, uid ASC`,
		sumTok, sumCalls, sumEvents, sumCostNanos, sumCostUnpricedEv, sumCostUnpricedTok, sumCostMeteredEv,
	)
	query = usageRebindSQL(dialectName, query)

	rows := &entsql.Rows{}
	if err := drv.Query(ctx, query, []any{groupID, projectScopeID, fromDay, toTS}, rows); err != nil {
		return nil, fmt.Errorf("query group member usage breakdown: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]store.UsageGroupMemberBreakdown, 0)
	for rows.Next() {
		var uid string
		var tok, calls, evCnt, costNanos, costUnpricedEv, costUnpricedTok, costMeteredEv int64
		if err := rows.Scan(&uid, &tok, &calls, &evCnt, &costNanos, &costUnpricedEv, &costUnpricedTok, &costMeteredEv); err != nil {
			return nil, fmt.Errorf("scan group member usage breakdown: %w", err)
		}
		if uid == "" {
			continue
		}
		var unmetered int64
		if evCnt > costMeteredEv {
			unmetered = evCnt - costMeteredEv
		}
		out = append(out, store.UsageGroupMemberBreakdown{
			UserID:             uid,
			TokensSummable:     tok,
			Calls:              calls,
			Events:             evCnt,
			CostUSDNanos:       costNanos,
			CostUnpricedEvents: costUnpricedEv,
			CostUnpricedTokens: costUnpricedTok,
			UnmeteredEvents:    unmetered,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate group member usage breakdown: %w", err)
	}
	return out, nil
}

// BackfillUsageGroupMemberRollupsDaily implements
// store.UsageLedgerStore.BackfillUsageGroupMemberRollupsDaily.
//
// Runs a one-time idempotent backfill of origin='ingest' rows in
// usage_group_member_rollups_daily from retained pre-upgrade charged
// usage_events (charged_group_ids IS NOT NULL, billing_user_id <> ”), guarded
// by a durable hub_settings completion marker so subsequent starts are no-ops.
// Uses a monotonic MAX(existing, EXCLUDED) upsert on origin='ingest' so any
// post-upgrade live-ingested events already present in both usage_events and
// usage_group_member_rollups_daily are never double-counted, and never touches
// origin='seed:<episodeID>' rows.
func (s *UsageLedgerStore) BackfillUsageGroupMemberRollupsDaily(ctx context.Context) (int64, error) {
	run := func(client *ent.Client) (int64, error) {
		done, err := client.HubSetting.Query().
			Where(hubsetting.SectionEQ(store.UsageGroupMemberRollupBackfillSection)).
			Exist(ctx)
		if err != nil {
			return 0, mapError(err)
		}
		if done {
			return 0, nil
		}

		drv := client.Driver()
		dialectName := drv.Dialect()

		const selectSQL = `
SELECT
	event_ts,
	COALESCE(project_id, ''),
	billing_user_id,
	charged_group_ids,
	anomalous,
	input,
	output,
	cache_read,
	cache_write,
	COALESCE(calls, 0),
	budget_charge_nanos,
	cost_counts_unpriced
FROM usage_events
WHERE charged_group_ids IS NOT NULL
  AND billing_user_id IS NOT NULL
  AND billing_user_id <> ''`

		rows := &entsql.Rows{}
		if err := drv.Query(ctx, selectSQL, []any{}, rows); err != nil {
			return 0, fmt.Errorf("query charged usage_events for member rollup backfill: %w", err)
		}

		aggs := make(map[groupMemberRollupKey]*groupMemberRollupAgg)
		addBucket := func(dayUTC time.Time, groupID, projectScopeID, uid string, tokens, calls, costNanos, unpricedEvents, unpricedTokens, meteredEvents int64) {
			k := groupMemberRollupKey{
				dayUTC:         dayUTC,
				groupID:        groupID,
				projectScopeID: projectScopeID,
				billingUserID:  uid,
			}
			agg, ok := aggs[k]
			if !ok {
				agg = &groupMemberRollupAgg{key: k}
				aggs[k] = agg
			}
			agg.tokensSummable = saturatingAddInt64(agg.tokensSummable, tokens)
			agg.calls = saturatingAddInt64(agg.calls, calls)
			agg.events = saturatingAddInt64(agg.events, 1)
			agg.costUSDNanos = saturatingAddInt64(agg.costUSDNanos, costNanos)
			agg.costUnpricedEvents = saturatingAddInt64(agg.costUnpricedEvents, unpricedEvents)
			agg.costUnpricedTokens = saturatingAddInt64(agg.costUnpricedTokens, unpricedTokens)
			agg.costMeteredEvents = saturatingAddInt64(agg.costMeteredEvents, meteredEvents)
		}

		for rows.Next() {
			var (
				rawTS         any
				projID, uid   string
				rawGroupIDs   any
				anomalous     bool
				inTok         sql.NullInt64
				outTok        sql.NullInt64
				crTok         sql.NullInt64
				cwTok         sql.NullInt64
				calls         int64
				chargeNanos   sql.NullInt64
				countsUnprice sql.NullBool
			)
			if err := rows.Scan(
				&rawTS, &projID, &uid, &rawGroupIDs, &anomalous,
				&inTok, &outTok, &crTok, &cwTok, &calls,
				&chargeNanos, &countsUnprice,
			); err != nil {
				_ = rows.Close()
				return 0, fmt.Errorf("scan charged usage_event for member rollup backfill: %w", err)
			}
			if uid == "" || rawGroupIDs == nil {
				continue
			}
			var rawJSON []byte
			switch v := rawGroupIDs.(type) {
			case []byte:
				rawJSON = v
			case string:
				rawJSON = []byte(v)
			default:
				continue
			}
			var groupIDs []string
			if err := json.Unmarshal(rawJSON, &groupIDs); err != nil || len(groupIDs) == 0 {
				continue
			}
			ts, err := parseSQLTimestamp(rawTS)
			if err != nil || ts == nil {
				_ = rows.Close()
				return 0, fmt.Errorf("parse event_ts for member rollup backfill: %w", err)
			}
			dayUTC := utcDayStart(*ts)

			var inPtr, outPtr, crPtr, cwPtr *int64
			if inTok.Valid {
				v := inTok.Int64
				inPtr = &v
			}
			if outTok.Valid {
				v := outTok.Int64
				outPtr = &v
			}
			if crTok.Valid {
				v := crTok.Int64
				crPtr = &v
			}
			if cwTok.Valid {
				v := cwTok.Int64
				cwPtr = &v
			}

			var tokens int64
			if !anomalous {
				tokens, _ = telemetrycontract.SumNonNegativeTokens(inPtr, outPtr, crPtr, cwPtr)
			}

			var costNanos, unpricedEvents, unpricedTokens, meteredEvents int64
			if chargeNanos.Valid && countsUnprice.Valid {
				meteredEvents = 1
				if !anomalous && chargeNanos.Int64 > 0 {
					costNanos = chargeNanos.Int64
				}
				if countsUnprice.Bool {
					unpricedEvents = 1
					if !anomalous && tokens > 0 {
						unpricedTokens = tokens
					}
				}
			}

			seenGroup := make(map[string]struct{}, len(groupIDs))
			for _, gid := range groupIDs {
				if gid == "" {
					continue
				}
				if _, dup := seenGroup[gid]; dup {
					continue
				}
				seenGroup[gid] = struct{}{}
				addBucket(dayUTC, gid, "", uid, tokens, calls, costNanos, unpricedEvents, unpricedTokens, meteredEvents)
				if projID != "" {
					addBucket(dayUTC, gid, projID, uid, tokens, calls, costNanos, unpricedEvents, unpricedTokens, meteredEvents)
				}
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return 0, fmt.Errorf("iterate charged usage_events for member rollup backfill: %w", err)
		}
		_ = rows.Close()

		ordered := make([]*groupMemberRollupAgg, 0, len(aggs))
		for _, agg := range aggs {
			ordered = append(ordered, agg)
		}
		sort.Slice(ordered, func(i, j int) bool {
			a, b := ordered[i].key, ordered[j].key
			if !a.dayUTC.Equal(b.dayUTC) {
				return a.dayUTC.Before(b.dayUTC)
			}
			if a.groupID != b.groupID {
				return a.groupID < b.groupID
			}
			if a.projectScopeID != b.projectScopeID {
				return a.projectScopeID < b.projectScopeID
			}
			return a.billingUserID < b.billingUserID
		})

		maxCol := func(col string) string {
			return fmt.Sprintf(
				"%s = CASE WHEN EXCLUDED.%s > usage_group_member_rollups_daily.%s THEN EXCLUDED.%s ELSE usage_group_member_rollups_daily.%s END",
				col, col, col, col, col,
			)
		}

		upsertSQL := usageRebindSQL(dialectName, fmt.Sprintf(`
INSERT INTO usage_group_member_rollups_daily (
	id, day_utc, group_id, project_scope_id, billing_user_id, origin,
	tokens_summable, calls, events,
	cost_usd_nanos, cost_unpriced_events, cost_unpriced_tokens, cost_metered_events
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (day_utc, group_id, project_scope_id, billing_user_id, origin)
DO UPDATE SET
	%s,
	%s,
	%s,
	%s,
	%s,
	%s,
	%s`,
			maxCol("tokens_summable"),
			maxCol("calls"),
			maxCol("events"),
			maxCol("cost_usd_nanos"),
			maxCol("cost_unpriced_events"),
			maxCol("cost_unpriced_tokens"),
			maxCol("cost_metered_events"),
		))

		var upserted int64
		for _, agg := range ordered {
			var res sql.Result
			args := []any{
				uuid.New(),
				agg.key.dayUTC,
				agg.key.groupID,
				agg.key.projectScopeID,
				agg.key.billingUserID,
				store.UsageGroupRollupOriginIngest,
				agg.tokensSummable,
				agg.calls,
				agg.events,
				agg.costUSDNanos,
				agg.costUnpricedEvents,
				agg.costUnpricedTokens,
				agg.costMeteredEvents,
			}
			if err := drv.Exec(ctx, upsertSQL, args, &res); err != nil {
				return 0, mapError(err)
			}
			upserted++
		}

		// Record durable completion marker in hub_settings inside the same tx.
		now := time.Now().UTC().Truncate(time.Microsecond)
		markerPayload, err := json.Marshal(struct {
			CompletedAt time.Time `json:"completed_at"`
			Rows        int64     `json:"rows"`
		}{CompletedAt: now, Rows: upserted})
		if err != nil {
			return 0, fmt.Errorf("marshal member rollup backfill marker: %w", err)
		}
		valParam := "?"
		if dialectName == dialect.Postgres {
			valParam = "CAST(? AS jsonb)"
		}
		markerSQL := usageRebindSQL(dialectName, fmt.Sprintf(`
INSERT INTO hub_settings (id, section, value, revision, updated_by, origin, create_time, update_time)
VALUES (?, ?, %s, 1, 'seed', 'seeded', ?, ?)
ON CONFLICT (section) DO NOTHING`, valParam))
		if err := drv.Exec(ctx, markerSQL, []any{uuid.New(), store.UsageGroupMemberRollupBackfillSection, string(markerPayload), now, now}, nil); err != nil {
			return 0, mapError(err)
		}
		return upserted, nil
	}

	if s.inTx {
		return run(s.client)
	}
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return 0, mapError(err)
	}
	defer func() { _ = tx.Rollback() }()
	n, err := run(tx.Client())
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, mapError(err)
	}
	return n, nil
}
