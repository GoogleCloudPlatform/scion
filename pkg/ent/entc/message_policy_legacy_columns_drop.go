// Copyright 2026 Google LLC
// SPDX-License-Identifier: Apache-2.0

package entc

import (
	"context"
	"fmt"
	"sync"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/GoogleCloudPlatform/scion/pkg/ent"
)

// messagePolicyLegacyColumnDropFloor is the minimum pkg/version.DowngradeFloor
// tag for dropping the retired message_policies columns (R-D).
const messagePolicyLegacyColumnDropFloor = "nightly-20261204"

// messagePolicyLegacyColumns are the retired message_policies columns, in drop
// order. None participate in any index, constraint, or foreign key.
//
// On SQLite, tightening message_policies.chain to NOT NULL forces an Atlas
// table rebuild inside Schema.Create that copies only the desired columns, so
// these four columns are already absent when dropMessagePolicyLegacyColumns
// runs (making it a zero-DDL probe-only no-op on SQLite). On PostgreSQL,
// AutoMigrate runs with migrate.WithDropColumn(false), so this step performs
// the actual transactional DROP COLUMN IF EXISTS with a scoped lock_timeout.
var messagePolicyLegacyColumns = []string{
	"violation_rule",
	"system_one_rule",
	"reject_reason",
	"reject_remediation",
}

// messagePolicyDropLockTimeout bounds lock waits on PostgreSQL ALTER TABLE
// DROP COLUMN inside dropMessagePolicyLegacyColumns's dedicated transaction.
// Scoped via SET LOCAL so it ends automatically at commit/rollback and never
// leaks into Atlas Schema.Create DDL.
const messagePolicyDropLockTimeout = "10s"

var (
	mpDropHookMu              sync.RWMutex
	beforeMPDropColCommitHook func(ctx context.Context, col string) error
)

// SetBeforeMessagePolicyDropColumnHookForTest installs a test-only hook called
// inside dropMessagePolicyLegacyColumns right after dropping col (before tx
// commit). Returning a non-nil error rolls back the entire drop transaction.
func SetBeforeMessagePolicyDropColumnHookForTest(fn func(ctx context.Context, col string) error) {
	mpDropHookMu.Lock()
	defer mpDropHookMu.Unlock()
	beforeMPDropColCommitHook = fn
}

func runBeforeMPDropColHook(ctx context.Context, col string) error {
	mpDropHookMu.RLock()
	fn := beforeMPDropColCommitHook
	mpDropHookMu.RUnlock()
	if fn != nil {
		return fn(ctx, col)
	}
	return nil
}

// dropMessagePolicyLegacyColumns physically removes the retired
// message_policies legacy columns after Schema.Create. It is idempotent:
// it probes present columns inside a single transaction and executes zero DDL
// once all four columns are absent (no ACCESS EXCLUSIVE lock on PostgreSQL on
// steady-state startups, and a probe-only no-op on SQLite after Atlas rebuild).
func dropMessagePolicyLegacyColumns(ctx context.Context, client *ent.Client) error {
	driver := client.Driver()
	dial := driver.Dialect()
	switch dial {
	case dialect.SQLite, dialect.Postgres:
	default:
		return fmt.Errorf("drop retired message_policies columns: unsupported dialect %q", dial)
	}

	tx, err := driver.Tx(ctx)
	if err != nil {
		return fmt.Errorf("begin retired message_policies column removal: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	present, exists, err := messagePolicyColumnsInTx(ctx, tx, dial)
	if err != nil {
		return fmt.Errorf("probe message_policies columns for drop: %w", err)
	}
	if !exists {
		logDestructiveMigrationOutcome(ctx, destructiveMigrationOutcome{
			name:           "drop_message_policy_legacy_columns",
			downgradeFloor: messagePolicyLegacyColumnDropFloor,
			dialect:        dial,
			objectKind:     "column",
		})
		return nil
	}

	var toDrop []string
	for _, col := range messagePolicyLegacyColumns {
		if present[col] {
			toDrop = append(toDrop, col)
		}
	}
	if len(toDrop) == 0 {
		logDestructiveMigrationOutcome(ctx, destructiveMigrationOutcome{
			name:           "drop_message_policy_legacy_columns",
			downgradeFloor: messagePolicyLegacyColumnDropFloor,
			dialect:        dial,
			objectKind:     "column",
		})
		return nil
	}

	if dial == dialect.Postgres {
		if err := tx.Exec(ctx, "SET LOCAL lock_timeout = '"+messagePolicyDropLockTimeout+"'", []any{}, nil); err != nil {
			return fmt.Errorf("set lock_timeout for retired message_policies column removal: %w", err)
		}
	}

	for _, col := range toDrop {
		stmt := "ALTER TABLE message_policies DROP COLUMN " + col
		if dial == dialect.Postgres {
			stmt = "ALTER TABLE message_policies DROP COLUMN IF EXISTS " + col
		}
		if err := tx.Exec(ctx, stmt, []any{}, nil); err != nil {
			return fmt.Errorf("drop retired message_policies column %s: %w", col, err)
		}
		if err := runBeforeMPDropColHook(ctx, col); err != nil {
			return err
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit retired message_policies column removal: %w", err)
	}
	committed = true
	logDestructiveMigrationOutcome(ctx, destructiveMigrationOutcome{
		name:           "drop_message_policy_legacy_columns",
		downgradeFloor: messagePolicyLegacyColumnDropFloor,
		dialect:        dial,
		objectKind:     "column",
		dropped:        toDrop,
	})
	return nil
}

// messagePolicyColumnsInTx probes whether message_policies exists and returns
// its live column set inside tx. On PostgreSQL it uses pg_attribute joined to
// to_regclass('message_policies') (avoiding privilege-filtered
// information_schema and resolving the exact search_path target). Any probe
// error is returned directly and never treated as absent.
func messagePolicyColumnsInTx(ctx context.Context, tx dialect.Tx, dial string) (map[string]bool, bool, error) {
	switch dial {
	case dialect.SQLite:
		exists, err := sqliteTableExistsInTx(ctx, tx, "message_policies")
		if err != nil {
			return nil, false, err
		}
		if !exists {
			return nil, false, nil
		}
		var rows entsql.Rows
		if err := tx.Query(ctx, "SELECT name FROM pragma_table_info('message_policies')", []any{}, &rows); err != nil {
			return nil, false, fmt.Errorf("list message_policies columns: %w", err)
		}
		cols, err := scanColumnNameSet(&rows)
		if err != nil {
			return nil, false, err
		}
		return cols, true, nil

	case dialect.Postgres:
		oid, exists, err := postgresTableOIDInTx(ctx, tx, "message_policies")
		if err != nil {
			return nil, false, err
		}
		if !exists {
			return nil, false, nil
		}
		var rows entsql.Rows
		if err := tx.Query(
			ctx,
			"SELECT attname FROM pg_attribute WHERE attrelid = $1::oid AND attnum > 0 AND NOT attisdropped",
			[]any{oid},
			&rows,
		); err != nil {
			return nil, false, fmt.Errorf("list message_policies columns: %w", err)
		}
		cols, err := scanColumnNameSet(&rows)
		if err != nil {
			return nil, false, err
		}
		return cols, true, nil

	default:
		return nil, false, fmt.Errorf("unsupported dialect %q", dial)
	}
}

func sqliteTableExistsInTx(ctx context.Context, tx dialect.Tx, table string) (bool, error) {
	var rows entsql.Rows
	if err := tx.Query(ctx, "SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = ? LIMIT 1", []any{table}, &rows); err != nil {
		return false, fmt.Errorf("probe sqlite table %s: %w", table, err)
	}
	found := rows.Next()
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return false, fmt.Errorf("probe sqlite table %s: %w", table, err)
	}
	if err := rows.Close(); err != nil {
		return false, fmt.Errorf("probe sqlite table %s: %w", table, err)
	}
	return found, nil
}

func postgresTableOIDInTx(ctx context.Context, tx dialect.Tx, table string) (string, bool, error) {
	var rows entsql.Rows
	if err := tx.Query(ctx, "SELECT to_regclass($1)::oid::text", []any{table}, &rows); err != nil {
		return "", false, fmt.Errorf("probe postgres table %s: %w", table, err)
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return "", false, fmt.Errorf("probe postgres table %s: %w", table, err)
		}
		return "", false, nil
	}
	var oid *string
	if err := rows.Scan(&oid); err != nil {
		return "", false, fmt.Errorf("scan postgres table OID for %s: %w", table, err)
	}
	if err := rows.Err(); err != nil {
		return "", false, fmt.Errorf("probe postgres table %s: %w", table, err)
	}
	if oid == nil || *oid == "" {
		return "", false, nil
	}
	return *oid, true, nil
}

func scanColumnNameSet(rows *entsql.Rows) (map[string]bool, error) {
	present := map[string]bool{}
	for rows.Next() {
		var col string
		if err := rows.Scan(&col); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("scan column name: %w", err)
		}
		present[col] = true
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, fmt.Errorf("iterate column names: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("close column rows: %w", err)
	}
	return present, nil
}
