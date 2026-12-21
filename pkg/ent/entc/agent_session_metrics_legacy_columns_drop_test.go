// Copyright 2026 Google LLC
// SPDX-License-Identifier: Apache-2.0

//go:build !no_sqlite

package entc

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/migrate"
	"github.com/GoogleCloudPlatform/scion/pkg/version"
	"github.com/GoogleCloudPlatform/scion/pkg/version/update"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func sqliteAgentSessionMetricsColumns(t *testing.T, db *sql.DB) map[string]bool {
	t.Helper()
	rows, err := db.Query("SELECT name FROM pragma_table_info('agent_session_metrics')")
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	cols := map[string]bool{}
	for rows.Next() {
		var name string
		require.NoError(t, rows.Scan(&name))
		cols[name] = true
	}
	require.NoError(t, rows.Err())
	require.NotEmpty(t, cols, "agent_session_metrics table must exist")
	return cols
}

func requireNoAgentSessionMetricsLegacyTokens(t *testing.T, db *sql.DB) {
	t.Helper()
	cols := sqliteAgentSessionMetricsColumns(t, db)
	for _, col := range agentSessionMetricsLegacyColumns {
		require.False(t, cols[col], "agent_session_metrics.%s must be absent", col)
	}
	for _, keep := range []string{
		"id", "agent_id", "grove_id", "session_id",
		"started_at", "ended_at", "status", "turn_count",
		"model", "tool_calls", "languages", "created_at", "converted_at",
	} {
		require.True(t, cols[keep], "agent_session_metrics.%s must be kept", keep)
	}
}

func TestAgentSessionMetricsLegacyColumnsDrop_NotInSchema(t *testing.T) {
	for _, table := range migrate.Tables {
		if table.Name != "agent_session_metrics" {
			continue
		}
		for _, col := range table.Columns {
			for _, legacy := range agentSessionMetricsLegacyColumns {
				require.NotEqual(t, legacy, col.Name)
			}
		}
		return
	}
	t.Fatal("agent_session_metrics table not in migrate.Tables")
}

func TestAgentSessionMetricsLegacyColumnsDrop_DowngradeFloor(t *testing.T) {
	below, known := update.BelowFloor(agentSessionMetricsLegacyColumnDropFloor, update.Ref{Version: version.DowngradeFloor})
	require.True(t, known, "DowngradeFloor %q must be comparable against %q", version.DowngradeFloor, agentSessionMetricsLegacyColumnDropFloor)
	require.False(t, below, "pkg/version.DowngradeFloor (%q) must be >= %q", version.DowngradeFloor, agentSessionMetricsLegacyColumnDropFloor)
}

func TestAgentSessionMetricsLegacyColumnsDrop_FreshDB(t *testing.T) {
	ctx := context.Background()
	dsn := "file:" + filepath.Join(t.TempDir(), "fresh.db")
	client, err := OpenSQLite(dsn, PoolConfig{MaxOpenConns: 1})
	require.NoError(t, err)
	defer func() { _ = client.Close() }()

	require.NoError(t, AutoMigrate(ctx, client))
	requireNoAgentSessionMetricsLegacyTokens(t, SQLDB(client.Driver()))
}

func TestAgentSessionMetricsLegacyColumnsDrop_SQLiteUpgradeAndIdempotency(t *testing.T) {
	ctx := context.Background()
	dsn := "file:" + filepath.Join(t.TempDir(), "legacy.db")

	// Seed a pre-P10.2 legacy agent_session_metrics table with all four
	// tokens_* columns populated alongside session metadata.
	raw, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	_, err = raw.ExecContext(ctx, `CREATE TABLE agent_session_metrics (
		id uuid NOT NULL,
		agent_id text NOT NULL,
		grove_id text NOT NULL,
		session_id text NOT NULL,
		started_at datetime NOT NULL,
		ended_at datetime NULL,
		status text NULL,
		turn_count integer NULL DEFAULT (0),
		model text NULL,
		tokens_input integer NULL DEFAULT (0),
		tokens_output integer NULL DEFAULT (0),
		tokens_cached integer NULL DEFAULT (0),
		tokens_reasoning integer NULL DEFAULT (0),
		tool_calls json NULL,
		languages json NULL,
		created_at datetime NOT NULL,
		converted_at datetime NULL,
		PRIMARY KEY (id)
	)`)
	require.NoError(t, err)

	rowID := uuid.New()
	started := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	ended := time.Date(2026, 12, 1, 10, 15, 0, 0, time.UTC)
	_, err = raw.ExecContext(ctx, `INSERT INTO agent_session_metrics
		(id, agent_id, grove_id, session_id, started_at, ended_at, status, turn_count, model,
		 tokens_input, tokens_output, tokens_cached, tokens_reasoning, tool_calls, languages, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		rowID.String(), "agent-1", "project-1", "sess-1",
		started, ended, "completed", 7, "claude-sonnet-4-6",
		12000, 3400, 5600, 800,
		`{"read_file":{"calls":4,"success":4,"error":0}}`,
		`["go","ts"]`,
		started,
	)
	require.NoError(t, err)
	require.NoError(t, raw.Close())

	client, err := OpenSQLite(dsn, PoolConfig{MaxOpenConns: 1})
	require.NoError(t, err)
	defer func() { _ = client.Close() }()

	// First AutoMigrate drops all four legacy token columns while preserving
	// every non-token column and row value.
	require.NoError(t, AutoMigrate(ctx, client))
	requireNoAgentSessionMetricsLegacyTokens(t, SQLDB(client.Driver()))

	got, err := client.AgentSessionMetrics.Get(ctx, rowID)
	require.NoError(t, err)
	require.Equal(t, "agent-1", got.AgentID)
	require.Equal(t, "project-1", got.ProjectID)
	require.Equal(t, "sess-1", got.SessionID)
	require.Equal(t, "completed", got.Status)
	require.Equal(t, 7, got.TurnCount)
	require.Equal(t, "claude-sonnet-4-6", got.Model)
	require.Equal(t, []string{"go", "ts"}, got.Languages)
	require.Contains(t, got.ToolCalls, "read_file")

	// Second AutoMigrate is a clean idempotent no-op.
	require.NoError(t, AutoMigrate(ctx, client))
	requireNoAgentSessionMetricsLegacyTokens(t, SQLDB(client.Driver()))
}

type asmDropDriver struct {
	dialect.Driver
	name   string
	tx     *asmDropTx
	begins int
}

func (d *asmDropDriver) Dialect() string { return d.name }
func (d *asmDropDriver) Tx(context.Context) (dialect.Tx, error) {
	d.begins++
	return d.tx, nil
}
func (d *asmDropDriver) Close() error { return nil }

type asmDropTx struct {
	dialect.Tx
	tableOID        string
	columns         []string
	columnsAfterLck []string
	lockAcquired    bool
	statements      []string
	commits         int
	rollbacks       int
}

func (tx *asmDropTx) Query(_ context.Context, query string, _, v any) error {
	rows, ok := v.(*entsql.Rows)
	if !ok {
		return fmt.Errorf("unexpected scan target %T", v)
	}
	switch query {
	case "SELECT to_regclass($1)::oid::text":
		rows.ColumnScanner = &nullableStringScanner{val: tx.tableOID}
	case "SELECT attname FROM pg_attribute WHERE attrelid = $1::oid AND attnum > 0 AND NOT attisdropped":
		cols := tx.columns
		if tx.lockAcquired && tx.columnsAfterLck != nil {
			cols = tx.columnsAfterLck
		}
		rows.ColumnScanner = &columnNameScanner{names: cols, i: -1}
	default:
		return fmt.Errorf("unexpected query %q", query)
	}
	return nil
}

func (tx *asmDropTx) Exec(_ context.Context, query string, _, _ any) error {
	tx.statements = append(tx.statements, query)
	if query == fmt.Sprintf("SELECT pg_advisory_xact_lock(%d)", agentSessionMetricsDropAdvisoryLockKey) {
		tx.lockAcquired = true
	}
	return nil
}

func (tx *asmDropTx) Commit() error   { tx.commits++; return nil }
func (tx *asmDropTx) Rollback() error { tx.rollbacks++; return nil }

func TestAgentSessionMetricsLegacyColumnsDrop_PostgresDialect(t *testing.T) {
	ctx := context.Background()
	advisoryLockStmt := fmt.Sprintf("SELECT pg_advisory_xact_lock(%d)", agentSessionMetricsDropAdvisoryLockKey)

	t.Run("all four legacy columns present", func(t *testing.T) {
		tx := &asmDropTx{
			tableOID: "24576",
			columns: []string{
				"id", "agent_id", "grove_id", "session_id", "turn_count",
				"tokens_input", "tokens_output", "tokens_cached", "tokens_reasoning",
			},
		}
		drv := &asmDropDriver{name: dialect.Postgres, tx: tx}
		require.NoError(t, dropAgentSessionMetricsLegacyColumns(ctx, ent.NewClient(ent.Driver(drv))))
		require.Equal(t, []string{
			"SET LOCAL lock_timeout = '10s'",
			advisoryLockStmt,
			"ALTER TABLE agent_session_metrics DROP COLUMN IF EXISTS tokens_input",
			"ALTER TABLE agent_session_metrics DROP COLUMN IF EXISTS tokens_output",
			"ALTER TABLE agent_session_metrics DROP COLUMN IF EXISTS tokens_cached",
			"ALTER TABLE agent_session_metrics DROP COLUMN IF EXISTS tokens_reasoning",
		}, tx.statements)
		require.Equal(t, 1, tx.commits)
		require.Zero(t, tx.rollbacks)
	})

	t.Run("subset of legacy columns present", func(t *testing.T) {
		tx := &asmDropTx{
			tableOID: "24576",
			columns:  []string{"id", "agent_id", "tokens_output", "tokens_reasoning"},
		}
		drv := &asmDropDriver{name: dialect.Postgres, tx: tx}
		require.NoError(t, dropAgentSessionMetricsLegacyColumns(ctx, ent.NewClient(ent.Driver(drv))))
		require.Equal(t, []string{
			"SET LOCAL lock_timeout = '10s'",
			advisoryLockStmt,
			"ALTER TABLE agent_session_metrics DROP COLUMN IF EXISTS tokens_output",
			"ALTER TABLE agent_session_metrics DROP COLUMN IF EXISTS tokens_reasoning",
		}, tx.statements)
		require.Equal(t, 1, tx.commits)
		require.Zero(t, tx.rollbacks)
	})

	t.Run("concurrent second hub no-ops after acquiring advisory lock", func(t *testing.T) {
		tx := &asmDropTx{
			tableOID:        "24576",
			columns:         []string{"id", "agent_id", "tokens_input", "tokens_output"},
			columnsAfterLck: []string{"id", "agent_id", "turn_count"},
		}
		drv := &asmDropDriver{name: dialect.Postgres, tx: tx}
		require.NoError(t, dropAgentSessionMetricsLegacyColumns(ctx, ent.NewClient(ent.Driver(drv))))
		require.Equal(t, []string{
			"SET LOCAL lock_timeout = '10s'",
			advisoryLockStmt,
		}, tx.statements)
		require.Zero(t, tx.commits)
		require.Equal(t, 1, tx.rollbacks)
	})

	t.Run("already dropped runs zero DDL and zero locks", func(t *testing.T) {
		tx := &asmDropTx{
			tableOID: "24576",
			columns:  []string{"id", "agent_id", "grove_id", "session_id", "turn_count"},
		}
		drv := &asmDropDriver{name: dialect.Postgres, tx: tx}
		require.NoError(t, dropAgentSessionMetricsLegacyColumns(ctx, ent.NewClient(ent.Driver(drv))))
		require.Empty(t, tx.statements)
		require.Zero(t, tx.commits)
		require.Equal(t, 1, tx.rollbacks)
	})

	t.Run("table missing runs zero DDL and zero locks", func(t *testing.T) {
		tx := &asmDropTx{tableOID: ""}
		drv := &asmDropDriver{name: dialect.Postgres, tx: tx}
		require.NoError(t, dropAgentSessionMetricsLegacyColumns(ctx, ent.NewClient(ent.Driver(drv))))
		require.Empty(t, tx.statements)
		require.Zero(t, tx.commits)
		require.Equal(t, 1, tx.rollbacks)
	})

	t.Run("unsupported dialect", func(t *testing.T) {
		drv := &asmDropDriver{name: "mysql", tx: &asmDropTx{}}
		require.ErrorContains(t, dropAgentSessionMetricsLegacyColumns(ctx, ent.NewClient(ent.Driver(drv))), "unsupported dialect")
		require.Zero(t, drv.begins)
	})
}
