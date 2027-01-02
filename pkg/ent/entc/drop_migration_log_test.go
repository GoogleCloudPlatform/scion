// Copyright 2026 Google LLC
// SPDX-License-Identifier: Apache-2.0

//go:build !no_sqlite

package entc

import (
	"context"
	"log"
	"log/slog"
	"path/filepath"
	"sync"
	"testing"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/stretchr/testify/require"
)

type capturedMigrationLog struct {
	level slog.Level
	msg   string
	attrs map[string]any
}

type migrationLogCapture struct {
	mu      sync.Mutex
	records []capturedMigrationLog
}

func (c *migrationLogCapture) Enabled(context.Context, slog.Level) bool { return true }

func (c *migrationLogCapture) Handle(_ context.Context, r slog.Record) error {
	attrs := make(map[string]any, r.NumAttrs())
	r.Attrs(func(a slog.Attr) bool {
		attrs[a.Key] = a.Value.Any()
		return true
	})
	c.mu.Lock()
	c.records = append(c.records, capturedMigrationLog{
		level: r.Level,
		msg:   r.Message,
		attrs: attrs,
	})
	c.mu.Unlock()
	return nil
}

func (c *migrationLogCapture) WithAttrs([]slog.Attr) slog.Handler { return c }
func (c *migrationLogCapture) WithGroup(string) slog.Handler      { return c }

func (c *migrationLogCapture) reset() {
	c.mu.Lock()
	c.records = nil
	c.mu.Unlock()
}

func (c *migrationLogCapture) byMigration(name string) []capturedMigrationLog {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []capturedMigrationLog
	for _, r := range c.records {
		if r.attrs["migration"] == name {
			out = append(out, r)
		}
	}
	return out
}

func captureMigrationLogs(t *testing.T) *migrationLogCapture {
	t.Helper()
	capture := &migrationLogCapture{}
	origSlog := slog.Default()
	origWriter := log.Writer()
	origFlags := log.Flags()
	slog.SetDefault(slog.New(capture))
	t.Cleanup(func() {
		slog.SetDefault(origSlog)
		log.SetOutput(origWriter)
		log.SetFlags(origFlags)
	})
	return capture
}

func requireSingleMigrationOutcome(
	t *testing.T,
	capture *migrationLogCapture,
	name string,
	wantOutcome string,
	wantCount int64,
	wantFloor string,
	wantMsgSubstr string,
) {
	t.Helper()
	recs := capture.byMigration(name)
	require.Len(t, recs, 1, "expected exactly one outcome log line for migration %q", name)
	rec := recs[0]
	require.Equal(t, slog.LevelInfo, rec.level, "migration %q outcome must be logged at INFO", name)
	require.Equal(t, wantOutcome, rec.attrs["outcome"], "migration %q outcome", name)
	require.Equal(t, wantCount, rec.attrs["affected_count"], "migration %q affected_count", name)
	require.Equal(t, dialect.SQLite, rec.attrs["dialect"], "migration %q dialect", name)
	if wantFloor == "" {
		_, hasFloor := rec.attrs["downgrade_floor"]
		require.False(t, hasFloor, "migration %q should omit empty downgrade_floor", name)
	} else {
		require.Equal(t, wantFloor, rec.attrs["downgrade_floor"], "migration %q downgrade_floor", name)
	}
	if wantMsgSubstr != "" {
		require.Contains(t, rec.msg, wantMsgSubstr, "migration %q message", name)
	}
}

func TestDestructiveMigrations_AutoMigrateFreshLogsAllEightSkipped(t *testing.T) {
	ctx := context.Background()
	client, err := OpenSQLite(filepath.Join(t.TempDir(), "fresh.db"), PoolConfig{MaxOpenConns: 1})
	require.NoError(t, err)
	defer func() { require.NoError(t, client.Close()) }()

	capture := captureMigrationLogs(t)
	require.NoError(t, AutoMigrate(ctx, client))

	expected := []struct {
		name  string
		floor string
	}{
		{"drop_decision_audits_table", decisionAuditDropFloor},
		{"drop_chat_trigger_bindings_table", chatTriggerBindingsDropFloor},
		{"drop_template_legacy_columns", templateLegacyColumnDropFloor},
		{"drop_message_policy_legacy_columns", messagePolicyLegacyColumnDropFloor},
		{"drop_messages_legacy_columns", messagesLegacyColumnDropFloor},
		{"drop_agent_session_metrics_legacy_columns", agentSessionMetricsLegacyColumnDropFloor},
		{"drop_legacy_trigger_unique_indexes", triggerLegacyIndexesDropFloor},
		{"drop_legacy_meter_health_timestamp_indexes", ""},
	}
	for _, tc := range expected {
		requireSingleMigrationOutcome(t, capture, tc.name, "skipped", 0, tc.floor, "already absent, skipped")
	}
}

func TestDestructiveMigrations_DroppedAndAlreadyAbsentOutcomes(t *testing.T) {
	ctx := context.Background()

	cases := []struct {
		name          string
		floor         string
		wantCount     int64
		wantMsgSubstr string
		seed          func(t *testing.T, client *ent.Client)
		run           func(ctx context.Context, client *ent.Client) error
	}{
		{
			name:          "drop_decision_audits_table",
			floor:         decisionAuditDropFloor,
			wantCount:     1,
			wantMsgSubstr: "dropped 1 retired table (decision_audits)",
			seed: func(t *testing.T, client *ent.Client) {
				createLegacyDecisionAuditFixture(t, SQLDB(client.Driver()))
			},
			run: dropDecisionAuditTable,
		},
		{
			name:          "drop_chat_trigger_bindings_table",
			floor:         chatTriggerBindingsDropFloor,
			wantCount:     1,
			wantMsgSubstr: "dropped 1 retired table (chat_trigger_bindings)",
			seed: func(t *testing.T, client *ent.Client) {
				_, err := SQLDB(client.Driver()).Exec(`CREATE TABLE chat_trigger_bindings (id TEXT PRIMARY KEY)`)
				require.NoError(t, err)
			},
			run: dropChatTriggerBindingsTable,
		},
		{
			name:          "drop_template_legacy_columns",
			floor:         templateLegacyColumnDropFloor,
			wantCount:     2,
			wantMsgSubstr: "dropped 2 retired columns (config, image)",
			seed: func(t *testing.T, client *ent.Client) {
				addTemplateLegacyColumns(t, SQLDB(client.Driver()), "config", "image")
			},
			run: dropTemplateLegacyColumns,
		},
		{
			name:          "drop_message_policy_legacy_columns",
			floor:         messagePolicyLegacyColumnDropFloor,
			wantCount:     4,
			wantMsgSubstr: "dropped 4 retired columns (violation_rule, system_one_rule, reject_reason, reject_remediation)",
			seed: func(t *testing.T, client *ent.Client) {
				db := SQLDB(client.Driver())
				for _, col := range messagePolicyLegacyColumns {
					_, err := db.Exec("ALTER TABLE message_policies ADD COLUMN " + col + " TEXT")
					require.NoError(t, err)
				}
			},
			run: dropMessagePolicyLegacyColumns,
		},
		{
			name:          "drop_messages_legacy_columns",
			floor:         messagesLegacyColumnDropFloor,
			wantCount:     4,
			wantMsgSubstr: "dropped 4 retired objects (thread_id, message_thread_id_channel_created_id, message_thread_id_created_id, idx_messages_thread_id)",
			seed: func(t *testing.T, client *ent.Client) {
				addMessagesLegacyThreadIDSchemaSQLite(t, SQLDB(client.Driver()))
			},
			run: dropMessagesLegacyColumns,
		},
		{
			name:          "drop_agent_session_metrics_legacy_columns",
			floor:         agentSessionMetricsLegacyColumnDropFloor,
			wantCount:     4,
			wantMsgSubstr: "dropped 4 retired columns (tokens_input, tokens_output, tokens_cached, tokens_reasoning)",
			seed: func(t *testing.T, client *ent.Client) {
				db := SQLDB(client.Driver())
				for _, col := range agentSessionMetricsLegacyColumns {
					_, err := db.Exec("ALTER TABLE agent_session_metrics ADD COLUMN " + col + " INTEGER DEFAULT 0")
					require.NoError(t, err)
				}
			},
			run: dropAgentSessionMetricsLegacyColumns,
		},
		{
			name:          "drop_legacy_trigger_unique_indexes",
			floor:         triggerLegacyIndexesDropFloor,
			wantCount:     2,
			wantMsgSubstr: "dropped 2 retired indexes (triggerfire_event_id_trigger_id, triggersubjectclaim_trigger_id_subject)",
			seed: func(t *testing.T, client *ent.Client) {
				db := SQLDB(client.Driver())
				_, err := db.Exec(`CREATE UNIQUE INDEX triggerfire_event_id_trigger_id ON trigger_fires(event_id, trigger_id)`)
				require.NoError(t, err)
				_, err = db.Exec(`CREATE UNIQUE INDEX triggersubjectclaim_trigger_id_subject ON trigger_subject_claims(trigger_id, subject)`)
				require.NoError(t, err)
			},
			run: dropLegacyTriggerUniqueIndexes,
		},
		{
			name:          "drop_legacy_meter_health_timestamp_indexes",
			floor:         "",
			wantCount:     3,
			wantMsgSubstr: "dropped 3 retired indexes (meterhealth_final_state_updated_at, meterhealth_updated_at, meterhealth_last_receipt_at_agent_id)",
			seed: func(t *testing.T, client *ent.Client) {
				db := SQLDB(client.Driver())
				_, err := db.Exec(`CREATE INDEX meterhealth_final_state_updated_at ON meter_health(final_state, updated_at)`)
				require.NoError(t, err)
				_, err = db.Exec(`CREATE INDEX meterhealth_updated_at ON meter_health(updated_at)`)
				require.NoError(t, err)
				_, err = db.Exec(`CREATE INDEX meterhealth_last_receipt_at_agent_id ON meter_health(last_receipt_at, agent_id)`)
				require.NoError(t, err)
			},
			run: dropLegacyMeterHealthTimestampIndexes,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client, err := OpenSQLite(filepath.Join(t.TempDir(), "test.db"), PoolConfig{MaxOpenConns: 1})
			require.NoError(t, err)
			defer func() { require.NoError(t, client.Close()) }()

			require.NoError(t, AutoMigrate(ctx, client))
			tc.seed(t, client)

			capture := captureMigrationLogs(t)

			// First run: drops the seeded retired objects and logs "dropped".
			require.NoError(t, tc.run(ctx, client))
			requireSingleMigrationOutcome(t, capture, tc.name, "dropped", tc.wantCount, tc.floor, tc.wantMsgSubstr)

			// Second run: objects are already absent and logs "skipped".
			capture.reset()
			require.NoError(t, tc.run(ctx, client))
			requireSingleMigrationOutcome(t, capture, tc.name, "skipped", 0, tc.floor, "already absent, skipped")
		})
	}
}

func TestDestructiveMigrations_ErrorLogsNoOutcome(t *testing.T) {
	ctx := context.Background()
	capture := captureMigrationLogs(t)

	driver := &decisionDropDriver{name: "unsupported", tx: &decisionDropTx{}}
	client := ent.NewClient(ent.Driver(driver))

	require.ErrorContains(t, dropDecisionAuditTable(ctx, client), "unsupported dialect")
	require.Empty(t, capture.byMigration("drop_decision_audits_table"))

	require.ErrorContains(t, dropChatTriggerBindingsTable(ctx, client), "unsupported dialect")
	require.Empty(t, capture.byMigration("drop_chat_trigger_bindings_table"))

	require.ErrorContains(t, dropLegacyTriggerUniqueIndexes(ctx, client), "unsupported dialect")
	require.Empty(t, capture.byMigration("drop_legacy_trigger_unique_indexes"))

	require.ErrorContains(t, dropLegacyMeterHealthTimestampIndexes(ctx, client), "unsupported dialect")
	require.Empty(t, capture.byMigration("drop_legacy_meter_health_timestamp_indexes"))
}

type indexProbeTx struct {
	dialect.Tx
	present    map[string]bool
	queries    []string
	statements []string
	commits    int
	rollbacks  int
}

func (tx *indexProbeTx) Query(_ context.Context, query string, args, v any) error {
	tx.queries = append(tx.queries, query)
	argSlice, _ := args.([]any)
	var name string
	if len(argSlice) > 0 {
		name, _ = argSlice[0].(string)
	}
	var names []string
	if tx.present[name] {
		names = []string{"1"}
	}
	v.(*entsql.Rows).ColumnScanner = &columnNameScanner{names: names, i: -1}
	return nil
}

func (tx *indexProbeTx) Exec(_ context.Context, query string, _, _ any) error {
	tx.statements = append(tx.statements, query)
	return nil
}

func (tx *indexProbeTx) Commit() error   { tx.commits++; return nil }
func (tx *indexProbeTx) Rollback() error { tx.rollbacks++; return nil }

type indexProbeDriver struct {
	dialect.Driver
	name string
	tx   *indexProbeTx
}

func (d *indexProbeDriver) Dialect() string                        { return d.name }
func (d *indexProbeDriver) Tx(context.Context) (dialect.Tx, error) { return d.tx, nil }

func TestDestructiveMigrations_PostgresDialectProbesAndLogs(t *testing.T) {
	ctx := context.Background()

	t.Run("trigger_legacy_indexes dropped and skipped", func(t *testing.T) {
		capture := captureMigrationLogs(t)
		tx := &indexProbeTx{
			present: map[string]bool{
				"triggerfire_event_id_trigger_id":        true,
				"triggersubjectclaim_trigger_id_subject": false,
			},
		}
		client := ent.NewClient(ent.Driver(&indexProbeDriver{name: dialect.Postgres, tx: tx}))
		require.NoError(t, dropLegacyTriggerUniqueIndexes(ctx, client))
		require.Equal(t, []string{"DROP INDEX IF EXISTS triggerfire_event_id_trigger_id"}, tx.statements)
		require.Equal(t, 1, tx.commits)
		recs := capture.byMigration("drop_legacy_trigger_unique_indexes")
		require.Len(t, recs, 1)
		require.Equal(t, "dropped", recs[0].attrs["outcome"])
		require.Equal(t, int64(1), recs[0].attrs["affected_count"])
		require.Equal(t, dialect.Postgres, recs[0].attrs["dialect"])
		require.Equal(t, triggerLegacyIndexesDropFloor, recs[0].attrs["downgrade_floor"])

		capture.reset()
		tx2 := &indexProbeTx{present: map[string]bool{}}
		client2 := ent.NewClient(ent.Driver(&indexProbeDriver{name: dialect.Postgres, tx: tx2}))
		require.NoError(t, dropLegacyTriggerUniqueIndexes(ctx, client2))
		require.Empty(t, tx2.statements)
		require.Zero(t, tx2.commits)
		require.Equal(t, 1, tx2.rollbacks)
		recs = capture.byMigration("drop_legacy_trigger_unique_indexes")
		require.Len(t, recs, 1)
		require.Equal(t, "skipped", recs[0].attrs["outcome"])
		require.Equal(t, int64(0), recs[0].attrs["affected_count"])
		require.Equal(t, dialect.Postgres, recs[0].attrs["dialect"])
	})

	t.Run("meter_health_indexes keeps fillfactor when already absent", func(t *testing.T) {
		capture := captureMigrationLogs(t)
		tx := &indexProbeTx{present: map[string]bool{}}
		client := ent.NewClient(ent.Driver(&indexProbeDriver{name: dialect.Postgres, tx: tx}))
		require.NoError(t, dropLegacyMeterHealthTimestampIndexes(ctx, client))
		require.Equal(t, []string{"ALTER TABLE meter_health SET (fillfactor = 80)"}, tx.statements)
		require.Equal(t, 1, tx.commits)
		recs := capture.byMigration("drop_legacy_meter_health_timestamp_indexes")
		require.Len(t, recs, 1)
		require.Equal(t, "skipped", recs[0].attrs["outcome"])
		require.Equal(t, int64(0), recs[0].attrs["affected_count"])
		require.Equal(t, dialect.Postgres, recs[0].attrs["dialect"])
		_, hasFloor := recs[0].attrs["downgrade_floor"]
		require.False(t, hasFloor)
	})
}
