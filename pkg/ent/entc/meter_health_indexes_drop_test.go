// Copyright 2026 Google LLC
// SPDX-License-Identifier: Apache-2.0

//go:build !no_sqlite

package entc

import (
	"context"
	"testing"

	"entgo.io/ent/dialect/sql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func sqliteTableIndexes(t *testing.T, ctx context.Context, drv interface {
	Query(ctx context.Context, query string, args, v any) error
}, table string) map[string][]string {
	t.Helper()
	rows := &sql.Rows{}
	require.NoError(t, drv.Query(ctx, "PRAGMA index_list('"+table+"')", []any{}, rows))
	defer func() { _ = rows.Close() }()

	var names []string
	for rows.Next() {
		var seq int
		var name string
		var unique int
		var origin string
		var partial int
		require.NoError(t, rows.Scan(&seq, &name, &unique, &origin, &partial))
		names = append(names, name)
	}
	require.NoError(t, rows.Err())

	out := make(map[string][]string, len(names))
	for _, idxName := range names {
		irows := &sql.Rows{}
		require.NoError(t, drv.Query(ctx, "PRAGMA index_info('"+idxName+"')", []any{}, irows))
		var cols []string
		for irows.Next() {
			var seqno, cid int
			var colName string
			require.NoError(t, irows.Scan(&seqno, &cid, &colName))
			cols = append(cols, colName)
		}
		require.NoError(t, irows.Err())
		_ = irows.Close()
		out[idxName] = cols
	}
	return out
}

func TestAutoMigrate_DropsLegacyMeterHealthTimestampIndexes(t *testing.T) {
	ctx := context.Background()
	client, err := OpenSQLite(":memory:", PoolConfig{MaxOpenConns: 1})
	require.NoError(t, err)
	defer func() { _ = client.Close() }()

	require.NoError(t, AutoMigrate(ctx, client))

	drv := client.Driver()

	retiredIndexes := []string{
		"meterhealth_final_state_updated_at",
		"meterhealth_updated_at",
		"meterhealth_last_receipt_at_agent_id",
	}

	// Fresh schema must not have any of the three retired timestamp indexes.
	indexes := sqliteTableIndexes(t, ctx, drv, "meter_health")
	for _, retired := range retiredIndexes {
		assert.NotContains(t, indexes, retired, "fresh schema must not contain retired index %s", retired)
	}
	assert.Contains(t, indexes, "meter_health_agent_run_epoch")
	assert.Contains(t, indexes, "meterhealth_run_id")

	// Every indexed column on meter_health must be an immutable key column so
	// per-heartbeat updates to last_receipt_at and updated_at stay HOT-eligible.
	allowedCols := map[string]bool{
		"id":             true,
		"agent_id":       true,
		"run_id":         true,
		"producer_epoch": true,
	}
	for idxName, cols := range indexes {
		for _, col := range cols {
			assert.True(t, allowedCols[col],
				"meter_health index %s indexes mutable column %q; heartbeat updates would be non-HOT on Postgres",
				idxName, col)
		}
	}

	// Simulate an upgraded database that still carries the three retired indexes.
	require.NoError(t, drv.Exec(ctx,
		`CREATE INDEX meterhealth_final_state_updated_at ON meter_health(final_state, updated_at)`,
		[]any{}, nil))
	require.NoError(t, drv.Exec(ctx,
		`CREATE INDEX meterhealth_updated_at ON meter_health(updated_at)`,
		[]any{}, nil))
	require.NoError(t, drv.Exec(ctx,
		`CREATE INDEX meterhealth_last_receipt_at_agent_id ON meter_health(last_receipt_at, agent_id)`,
		[]any{}, nil))

	before := sqliteTableIndexes(t, ctx, drv, "meter_health")
	for _, retired := range retiredIndexes {
		require.Contains(t, before, retired, "setup: expected legacy index %s to exist", retired)
	}

	// Re-running AutoMigrate must drop all three legacy indexes while preserving
	// the immutable-column indexes.
	require.NoError(t, AutoMigrate(ctx, client))

	after := sqliteTableIndexes(t, ctx, drv, "meter_health")
	for _, retired := range retiredIndexes {
		assert.NotContains(t, after, retired, "AutoMigrate must drop legacy index %s", retired)
	}
	assert.Contains(t, after, "meter_health_agent_run_epoch")
	assert.Contains(t, after, "meterhealth_run_id")

	// Running AutoMigrate again must be idempotent.
	require.NoError(t, AutoMigrate(ctx, client))
}
