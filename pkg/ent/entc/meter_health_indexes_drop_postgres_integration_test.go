// Copyright 2026 Google LLC
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package entc_test

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/ent/entc"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAutoMigrate_DropsLegacyMeterHealthTimestampIndexes_Postgres(t *testing.T) {
	baseDSN := os.Getenv("SCION_TEST_POSTGRES_URL")
	if baseDSN == "" {
		baseDSN = os.Getenv("SCION_PG_TEST_DSN")
	}
	if baseDSN == "" {
		t.Skip("SCION_TEST_POSTGRES_URL (or SCION_PG_TEST_DSN) not set; skipping Postgres integration test")
	}
	ctx := context.Background()

	dsn := newIsolatedPostgresSchema(t, baseDSN)
	client, err := entc.OpenPostgres(dsn, entc.PoolConfig{MaxOpenConns: 5})
	require.NoError(t, err)
	defer func() { _ = client.Close() }()

	require.NoError(t, entc.AutoMigrate(ctx, client))

	sqlDrv, ok := entc.SQLDriver(client.Driver())
	require.True(t, ok)
	db := sqlDrv.DB()

	queryIndexes := func() map[string]bool {
		rows, err := db.QueryContext(ctx,
			`SELECT indexname FROM pg_indexes WHERE schemaname = current_schema() AND tablename = 'meter_health'`)
		require.NoError(t, err)
		defer func() { _ = rows.Close() }()
		out := map[string]bool{}
		for rows.Next() {
			var name string
			require.NoError(t, rows.Scan(&name))
			out[name] = true
		}
		require.NoError(t, rows.Err())
		return out
	}

	queryReloptions := func() string {
		var opts string
		err := db.QueryRowContext(ctx, `
SELECT COALESCE(array_to_string(c.reloptions, ','), '')
FROM pg_class c
JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE n.nspname = current_schema() AND c.relname = 'meter_health'`).Scan(&opts)
		require.NoError(t, err)
		return opts
	}

	retired := []string{
		"meterhealth_final_state_updated_at",
		"meterhealth_updated_at",
		"meterhealth_last_receipt_at_agent_id",
	}

	// Fresh schema: retired indexes absent, immutable indexes present, fillfactor=80 set.
	freshIdx := queryIndexes()
	for _, idx := range retired {
		assert.False(t, freshIdx[idx], "fresh Postgres schema must not contain %s", idx)
	}
	assert.True(t, freshIdx["meter_health_pkey"])
	assert.True(t, freshIdx["meter_health_agent_run_epoch"])
	assert.True(t, freshIdx["meterhealth_run_id"])
	assert.Contains(t, queryReloptions(), "fillfactor=80")

	// Simulate an upgraded database with the three legacy indexes and default fillfactor.
	_, err = db.ExecContext(ctx, `CREATE INDEX meterhealth_final_state_updated_at ON meter_health (final_state, updated_at)`)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `CREATE INDEX meterhealth_updated_at ON meter_health (updated_at)`)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `CREATE INDEX meterhealth_last_receipt_at_agent_id ON meter_health (last_receipt_at, agent_id)`)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `ALTER TABLE meter_health RESET (fillfactor)`)
	require.NoError(t, err)

	upgradedBefore := queryIndexes()
	for _, idx := range retired {
		require.True(t, upgradedBefore[idx], "setup: expected %s to exist before migration", idx)
	}
	require.NotContains(t, queryReloptions(), "fillfactor=80")

	// Re-running AutoMigrate drops all three legacy indexes and sets fillfactor=80.
	require.NoError(t, entc.AutoMigrate(ctx, client))

	upgradedAfter := queryIndexes()
	for _, idx := range retired {
		assert.False(t, upgradedAfter[idx], "AutoMigrate must drop legacy index %s", idx)
	}
	assert.True(t, upgradedAfter["meter_health_pkey"])
	assert.True(t, upgradedAfter["meter_health_agent_run_epoch"])
	assert.True(t, upgradedAfter["meterhealth_run_id"])
	assert.Contains(t, queryReloptions(), "fillfactor=80")

	// Verify that repeated per-heartbeat updates to last_receipt_at and updated_at
	// execute as PostgreSQL HOT updates (n_tup_hot_upd == n_tup_upd).
	now := time.Now().UTC().Truncate(time.Microsecond)
	row, err := client.MeterHealth.Create().
		SetID(uuid.New()).
		SetAgentID(uuid.NewString()).
		SetRunID("run-hot-check").
		SetProducerEpoch("ep-1").
		SetLastReceiptAt(now).
		SetUpdatedAt(now).
		Save(ctx)
	require.NoError(t, err)

	const heartbeats = 10
	for i := 1; i <= heartbeats; i++ {
		ts := now.Add(time.Duration(i) * time.Minute)
		_, err = client.MeterHealth.UpdateOneID(row.ID).
			SetLastReceiptAt(ts).
			SetUpdatedAt(ts).
			SetMaxSeqSeen(int64(i)).
			SetLastContiguousSeq(int64(i)).
			Save(ctx)
		require.NoError(t, err)
	}

	// Flush session stats and read pg_stat_user_tables for this schema's meter_health.
	_, err = db.ExecContext(ctx, `SELECT pg_stat_force_next_flush()`)
	require.NoError(t, err)

	var nUpd, nHotUpd int64
	require.Eventually(t, func() bool {
		err := db.QueryRowContext(ctx, `
SELECT n_tup_upd, n_tup_hot_upd
FROM pg_stat_user_tables
WHERE schemaname = current_schema() AND relname = 'meter_health'`).Scan(&nUpd, &nHotUpd)
		return err == nil && nUpd >= heartbeats
	}, 5*time.Second, 50*time.Millisecond, "expected pg_stat_user_tables to record at least %d updates", heartbeats)

	assert.Equal(t, int64(heartbeats), nUpd, "expected %d heartbeat updates", heartbeats)
	assert.Equal(t, nUpd, nHotUpd, "all meter_health heartbeat updates must be HOT updates on Postgres")
}
