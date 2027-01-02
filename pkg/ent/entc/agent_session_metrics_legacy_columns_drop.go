// Copyright 2026 Google LLC
// SPDX-License-Identifier: Apache-2.0

package entc

import (
	"context"
	"fmt"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/GoogleCloudPlatform/scion/pkg/ent"
)

// agentSessionMetricsLegacyColumnDropFloor is the minimum
// pkg/version.DowngradeFloor tag required for this destructive migration
// (ptone/scion#9270, Tokenomics P10.2): the first nightly that will contain
// the drop of agent_session_metrics.tokens_* columns (nightlies cut at ~03:00
// UTC; nightly-20261221 already cut before this merge).
const agentSessionMetricsLegacyColumnDropFloor = "nightly-20261222"

// agentSessionMetricsLegacyColumns are the retired token columns on
// agent_session_metrics dropped in Tokenomics P10.2 (ptone/scion#9270).
// Token accounting is owned by the Track 1 usage ledger and rollups;
// agent_session_metrics retains session metadata (turn_count, model,
// tool_calls, languages, duration). None of these columns carry indexes,
// constraints, or foreign keys.
var agentSessionMetricsLegacyColumns = []string{
	"tokens_input",
	"tokens_output",
	"tokens_cached",
	"tokens_reasoning",
}

// agentSessionMetricsDropLockTimeout bounds lock waits on PostgreSQL DDL inside
// dropAgentSessionMetricsLegacyColumns's dedicated transaction. Scoped via
// SET LOCAL so it ends automatically at commit/rollback and never leaks into
// Atlas DDL.
const agentSessionMetricsDropLockTimeout = "10s"

// agentSessionMetricsDropAdvisoryLockKey is a fixed 64-bit PostgreSQL advisory
// lock key (ASCII "SCIONASM") acquired via pg_advisory_xact_lock before
// re-probing and dropping agent_session_metrics.tokens_* so concurrent hub
// startups serialize cleanly and the second hub observes the columns gone.
const agentSessionMetricsDropAdvisoryLockKey int64 = 0x5343494f4e41534d

// dropAgentSessionMetricsLegacyColumns physically removes the retired
// agent_session_metrics.tokens_input, tokens_output, tokens_cached, and
// tokens_reasoning columns after Schema.Create. AutoMigrate runs with
// migrate.WithDropColumn(false), so removing the fields from
// pkg/ent/schema/agentsessionmetrics.go alone leaves them in place on upgraded
// databases.
//
// Idempotency: it probes present columns first and executes zero DDL (and zero
// parameterized Execs) when none of the retired columns exist, avoiding
// ACCESS EXCLUSIVE locks on steady-state PostgreSQL startups and keeping
// fresh-DB AutoMigrate snapshots clean.
func dropAgentSessionMetricsLegacyColumns(ctx context.Context, client *ent.Client) error {
	driver := client.Driver()
	dial := driver.Dialect()
	switch dial {
	case dialect.SQLite, dialect.Postgres:
	default:
		return fmt.Errorf("drop retired agent_session_metrics columns: unsupported dialect %q", dial)
	}

	tx, err := driver.Tx(ctx)
	if err != nil {
		return fmt.Errorf("begin retired agent_session_metrics column removal: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	presentCols, exists, err := agentSessionMetricsColumnsInTx(ctx, tx, dial)
	if err != nil {
		return fmt.Errorf("probe agent_session_metrics schema for drop: %w", err)
	}
	if !exists {
		logDestructiveMigrationOutcome(ctx, destructiveMigrationOutcome{
			name:           "drop_agent_session_metrics_legacy_columns",
			downgradeFloor: agentSessionMetricsLegacyColumnDropFloor,
			dialect:        dial,
			objectKind:     "column",
		})
		return nil
	}

	colsToDrop := presentAgentSessionMetricsLegacyColumns(presentCols)
	if len(colsToDrop) == 0 {
		logDestructiveMigrationOutcome(ctx, destructiveMigrationOutcome{
			name:           "drop_agent_session_metrics_legacy_columns",
			downgradeFloor: agentSessionMetricsLegacyColumnDropFloor,
			dialect:        dial,
			objectKind:     "column",
		})
		return nil
	}

	if dial == dialect.Postgres {
		if err := tx.Exec(ctx, "SET LOCAL lock_timeout = '"+agentSessionMetricsDropLockTimeout+"'", []any{}, nil); err != nil {
			return fmt.Errorf("set lock_timeout for retired agent_session_metrics column removal: %w", err)
		}
		if err := tx.Exec(ctx, fmt.Sprintf("SELECT pg_advisory_xact_lock(%d)", agentSessionMetricsDropAdvisoryLockKey), []any{}, nil); err != nil {
			return fmt.Errorf("acquire advisory lock for retired agent_session_metrics column removal: %w", err)
		}
		// Re-probe under the advisory lock: if a concurrent hub already
		// completed the drop while we waited, exit cleanly as a no-op.
		presentCols, exists, err = agentSessionMetricsColumnsInTx(ctx, tx, dial)
		if err != nil {
			return fmt.Errorf("re-probe agent_session_metrics schema under advisory lock: %w", err)
		}
		if !exists {
			logDestructiveMigrationOutcome(ctx, destructiveMigrationOutcome{
				name:           "drop_agent_session_metrics_legacy_columns",
				downgradeFloor: agentSessionMetricsLegacyColumnDropFloor,
				dialect:        dial,
				objectKind:     "column",
			})
			return nil
		}
		colsToDrop = presentAgentSessionMetricsLegacyColumns(presentCols)
		if len(colsToDrop) == 0 {
			logDestructiveMigrationOutcome(ctx, destructiveMigrationOutcome{
				name:           "drop_agent_session_metrics_legacy_columns",
				downgradeFloor: agentSessionMetricsLegacyColumnDropFloor,
				dialect:        dial,
				objectKind:     "column",
			})
			return nil
		}
	}

	for _, col := range colsToDrop {
		stmt := "ALTER TABLE agent_session_metrics DROP COLUMN " + col
		if dial == dialect.Postgres {
			stmt = "ALTER TABLE agent_session_metrics DROP COLUMN IF EXISTS " + col
		}
		if err := tx.Exec(ctx, stmt, []any{}, nil); err != nil {
			return fmt.Errorf("drop retired agent_session_metrics column %s: %w", col, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit retired agent_session_metrics column removal: %w", err)
	}
	committed = true
	logDestructiveMigrationOutcome(ctx, destructiveMigrationOutcome{
		name:           "drop_agent_session_metrics_legacy_columns",
		downgradeFloor: agentSessionMetricsLegacyColumnDropFloor,
		dialect:        dial,
		objectKind:     "column",
		dropped:        colsToDrop,
	})
	return nil
}

func presentAgentSessionMetricsLegacyColumns(presentCols map[string]bool) []string {
	var colsToDrop []string
	for _, col := range agentSessionMetricsLegacyColumns {
		if presentCols[col] {
			colsToDrop = append(colsToDrop, col)
		}
	}
	return colsToDrop
}

// agentSessionMetricsColumnsInTx probes whether the agent_session_metrics table
// exists and returns its live column name set inside tx.
func agentSessionMetricsColumnsInTx(ctx context.Context, tx dialect.Tx, dial string) (map[string]bool, bool, error) {
	switch dial {
	case dialect.SQLite:
		exists, err := sqliteTableExistsInTx(ctx, tx, "agent_session_metrics")
		if err != nil {
			return nil, false, err
		}
		if !exists {
			return nil, false, nil
		}
		var colRows entsql.Rows
		if err := tx.Query(ctx, "SELECT name FROM pragma_table_info('agent_session_metrics')", []any{}, &colRows); err != nil {
			return nil, false, fmt.Errorf("list agent_session_metrics columns: %w", err)
		}
		defer func() { _ = colRows.Close() }()
		cols, err := scanColumnNameSet(&colRows)
		if err != nil {
			return nil, false, err
		}
		return cols, true, nil

	case dialect.Postgres:
		oid, exists, err := postgresTableOIDInTx(ctx, tx, "agent_session_metrics")
		if err != nil {
			return nil, false, err
		}
		if !exists {
			return nil, false, nil
		}
		var colRows entsql.Rows
		if err := tx.Query(
			ctx,
			"SELECT attname FROM pg_attribute WHERE attrelid = $1::oid AND attnum > 0 AND NOT attisdropped",
			[]any{oid},
			&colRows,
		); err != nil {
			return nil, false, fmt.Errorf("list agent_session_metrics columns: %w", err)
		}
		defer func() { _ = colRows.Close() }()
		cols, err := scanColumnNameSet(&colRows)
		if err != nil {
			return nil, false, err
		}
		return cols, true, nil

	default:
		return nil, false, fmt.Errorf("unsupported dialect %q", dial)
	}
}
