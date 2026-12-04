// Copyright 2026 Google LLC
// SPDX-License-Identifier: Apache-2.0

//go:build !no_sqlite

package entc

import (
	"bytes"
	"context"
	"database/sql"
	"log/slog"
	"path/filepath"
	"testing"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/migrate"
	"github.com/GoogleCloudPlatform/scion/pkg/version"
	"github.com/GoogleCloudPlatform/scion/pkg/version/update"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func sqliteMessagesColumns(t *testing.T, db *sql.DB) map[string]bool {
	t.Helper()
	rows, err := db.Query("SELECT name FROM pragma_table_info('messages')")
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	cols := map[string]bool{}
	for rows.Next() {
		var name string
		require.NoError(t, rows.Scan(&name))
		cols[name] = true
	}
	require.NoError(t, rows.Err())
	require.NotEmpty(t, cols, "messages table must exist")
	return cols
}

func sqliteMessagesIndexes(t *testing.T, db *sql.DB) map[string]bool {
	t.Helper()
	rows, err := db.Query("SELECT name FROM sqlite_master WHERE type = 'index' AND tbl_name = 'messages'")
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	idxs := map[string]bool{}
	for rows.Next() {
		var name string
		require.NoError(t, rows.Scan(&name))
		idxs[name] = true
	}
	require.NoError(t, rows.Err())
	return idxs
}

func requireNoMessagesLegacyThreadID(t *testing.T, db *sql.DB) {
	t.Helper()
	cols := sqliteMessagesColumns(t, db)
	require.False(t, cols["thread_id"], "messages.thread_id must be absent")
	require.True(t, cols["channel"], "messages.channel must be kept (P5-D2)")
	require.True(t, cols["recipient"], "messages.recipient must be kept (P5-D2)")
	require.True(t, cols["recipient_id"], "messages.recipient_id must be kept (P5-D2)")
	require.True(t, cols["conversation_id"], "messages.conversation_id must be kept")

	idxs := sqliteMessagesIndexes(t, db)
	for _, idx := range messagesLegacyIndexes {
		require.False(t, idxs[idx], "legacy index %s must be absent", idx)
	}
}

func addMessagesLegacyThreadIDSchemaSQLite(t *testing.T, db *sql.DB) {
	t.Helper()
	_, err := db.Exec(`ALTER TABLE messages ADD COLUMN thread_id TEXT`)
	require.NoError(t, err)
	_, err = db.Exec(`CREATE INDEX message_thread_id_channel_created_id ON messages (thread_id, channel, created, id)`)
	require.NoError(t, err)
	_, err = db.Exec(`CREATE INDEX message_thread_id_created_id ON messages (thread_id, created, id)`)
	require.NoError(t, err)
	_, err = db.Exec(`CREATE INDEX idx_messages_thread_id ON messages (thread_id)`)
	require.NoError(t, err)
}

func TestMessagesLegacyColumnsDrop_NotInSchema(t *testing.T) {
	for _, table := range migrate.Tables {
		if table.Name != "messages" {
			continue
		}
		for _, col := range table.Columns {
			require.NotEqual(t, "thread_id", col.Name)
		}
		for _, idx := range table.Indexes {
			for _, legacy := range messagesLegacyIndexes {
				require.NotEqual(t, legacy, idx.Name)
			}
		}
		return
	}
	t.Fatal("messages table not in migrate.Tables")
}

func TestMessagesLegacyColumnsDrop_DowngradeFloor(t *testing.T) {
	below, known := update.BelowFloor(messagesLegacyColumnDropFloor, update.Ref{Version: version.DowngradeFloor})
	require.True(t, known, "DowngradeFloor %q must be comparable against %q", version.DowngradeFloor, messagesLegacyColumnDropFloor)
	require.False(t, below, "pkg/version.DowngradeFloor (%q) must be >= %q", version.DowngradeFloor, messagesLegacyColumnDropFloor)
}

func TestMessagesLegacyColumnsDrop_FreshDB(t *testing.T) {
	ctx := context.Background()
	client, err := OpenSQLite(filepath.Join(t.TempDir(), "fresh.db"), PoolConfig{MaxOpenConns: 1})
	require.NoError(t, err)
	defer func() { require.NoError(t, client.Close()) }()

	require.NoError(t, AutoMigrate(ctx, client))
	db := SQLDB(client.Driver())
	requireNoMessagesLegacyThreadID(t, db)
}

func TestMessagesLegacyColumnsDrop_UpgradeWithDataAndIdempotent(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "upgrade.db")
	open := func() *ent.Client {
		client, err := OpenSQLite(path, PoolConfig{MaxOpenConns: 1})
		require.NoError(t, err)
		return client
	}

	client := open()
	require.NoError(t, AutoMigrate(ctx, client))
	db := SQLDB(client.Driver())
	addMessagesLegacyThreadIDSchemaSQLite(t, db)

	projectID := uuid.New()
	convExisting := uuid.New()
	convTopic := uuid.New()
	convDM := uuid.New()
	msgExisting := uuid.New()
	msgTopic := uuid.New()
	msgDM := uuid.New()
	msgBroadcast := uuid.New()

	// Seed webchat_topic and conversations rows so inline backfill can resolve
	// unattributed legacy rows before the drop.
	_, err := db.Exec(`CREATE TABLE webchat_topic (id TEXT PRIMARY KEY, conversation_id TEXT)`)
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO webchat_topic (id, conversation_id) VALUES ('topic-legacy-1', ?)`, convTopic.String())
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO conversations (id, kind, surface, external_ref, drift_state, last_activity_at, created_at)
		VALUES (?, 'direct', 'native', 'dm:agent:a1:user:u1', 'active', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`,
		convDM.String())
	require.NoError(t, err)

	// 1. Pre-P6 row with both conversation_id and thread_id set.
	_, err = db.Exec(`INSERT INTO messages (id, project_id, sender, recipient, msg, type, urgent, broadcasted, read, dispatch_state, chat_v2_origin, fanout_copy, channel, thread_id, conversation_id, created)
		VALUES (?, ?, 'user:alice', 'agent:bot', 'existing', 'chat', 0, 0, 0, 'dispatched', 0, 0, 'web', 'topic-old', ?, '2026-01-01T00:00:00Z')`,
		msgExisting.String(), projectID.String(), convExisting.String())
	require.NoError(t, err)
	// 2. Unattributed native topic row resolvable via webchat_topic.
	_, err = db.Exec(`INSERT INTO messages (id, project_id, sender, recipient, msg, type, urgent, broadcasted, read, dispatch_state, chat_v2_origin, fanout_copy, channel, thread_id, conversation_id, created)
		VALUES (?, ?, 'user:alice', 'agent:bot', 'topic-backfill', 'chat', 0, 0, 0, 'dispatched', 0, 0, 'web', 'topic-legacy-1', NULL, '2026-01-01T00:00:01Z')`,
		msgTopic.String(), projectID.String())
	require.NoError(t, err)
	// 3. Unattributed DM row resolvable via conversations.external_ref.
	_, err = db.Exec(`INSERT INTO messages (id, project_id, sender, recipient, msg, type, urgent, broadcasted, read, dispatch_state, chat_v2_origin, fanout_copy, channel, thread_id, conversation_id, created)
		VALUES (?, ?, 'user:alice', 'agent:bot', 'dm-backfill', 'chat', 0, 0, 0, 'dispatched', 0, 0, 'web', 'dm:agent:a1:user:u1', NULL, '2026-01-01T00:00:02Z')`,
		msgDM.String(), projectID.String())
	require.NoError(t, err)
	// 4. Broadcast row with empty thread_id and NULL conversation_id (must not block drop).
	_, err = db.Exec(`INSERT INTO messages (id, project_id, sender, recipient, msg, type, urgent, broadcasted, read, dispatch_state, chat_v2_origin, fanout_copy, channel, thread_id, conversation_id, created)
		VALUES (?, ?, 'user:alice', 'broadcast', 'hello all', 'broadcast', 0, 1, 0, 'dispatched', 0, 0, 'web', '', NULL, '2026-01-01T00:00:03Z')`,
		msgBroadcast.String(), projectID.String())
	require.NoError(t, err)

	require.NoError(t, client.Close())

	// Upgrade restart: AutoMigrate backfills the resolvable rows, drops all 3
	// indexes and thread_id, and preserves every message row.
	client = open()
	defer func() { require.NoError(t, client.Close()) }()
	db = SQLDB(client.Driver())

	require.NoError(t, AutoMigrate(ctx, client))
	requireNoMessagesLegacyThreadID(t, db)

	// Running AutoMigrate again is a no-op.
	for range 2 {
		require.NoError(t, AutoMigrate(ctx, client))
		requireNoMessagesLegacyThreadID(t, db)
	}

	// Verify all 4 rows survive with their conversation_id intact.
	var count int
	require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM messages").Scan(&count))
	require.Equal(t, 4, count)

	rowExisting, err := client.Message.Get(ctx, msgExisting)
	require.NoError(t, err)
	require.NotNil(t, rowExisting.ConversationID)
	require.Equal(t, convExisting, *rowExisting.ConversationID)

	rowTopic, err := client.Message.Get(ctx, msgTopic)
	require.NoError(t, err)
	require.NotNil(t, rowTopic.ConversationID)
	require.Equal(t, convTopic, *rowTopic.ConversationID)

	rowDM, err := client.Message.Get(ctx, msgDM)
	require.NoError(t, err)
	require.NotNil(t, rowDM.ConversationID)
	require.Equal(t, convDM, *rowDM.ConversationID)

	rowBroadcast, err := client.Message.Get(ctx, msgBroadcast)
	require.NoError(t, err)
	require.Nil(t, rowBroadcast.ConversationID)
}

func TestMessagesLegacyColumnsDrop_PreconditionAbortAndRetry(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "precond.db")
	client, err := OpenSQLite(path, PoolConfig{MaxOpenConns: 1})
	require.NoError(t, err)
	defer func() { require.NoError(t, client.Close()) }()

	require.NoError(t, AutoMigrate(ctx, client))
	db := SQLDB(client.Driver())
	addMessagesLegacyThreadIDSchemaSQLite(t, db)

	projectID := uuid.New()
	orphanMsg := uuid.New()
	_, err = db.Exec(`INSERT INTO messages (id, project_id, sender, recipient, msg, type, urgent, broadcasted, read, dispatch_state, chat_v2_origin, fanout_copy, channel, thread_id, conversation_id, created)
		VALUES (?, ?, 'user:alice', 'agent:bot', 'orphan', 'chat', 0, 0, 0, 'dispatched', 0, 0, 'web', 'unresolvable-topic', NULL, '2026-01-01T00:00:00Z')`,
		orphanMsg.String(), projectID.String())
	require.NoError(t, err)

	// Capture slog output to verify the precondition abort is logged as an error.
	var logBuf bytes.Buffer
	origLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(origLogger)

	// AutoMigrate must succeed (keep serving), log an error, and leave thread_id
	// and all 3 indexes untouched.
	require.NoError(t, AutoMigrate(ctx, client))
	require.Contains(t, logBuf.String(), "level=ERROR")
	require.Contains(t, logBuf.String(), "aborting messages.thread_id drop")

	cols := sqliteMessagesColumns(t, db)
	require.True(t, cols["thread_id"], "thread_id must remain when precondition fails")
	idxs := sqliteMessagesIndexes(t, db)
	for _, idx := range messagesLegacyIndexes {
		require.True(t, idxs[idx], "legacy index %s must remain when precondition fails", idx)
	}

	// Serving continues: Ent can still read the row.
	got, err := client.Message.Get(ctx, orphanMsg)
	require.NoError(t, err)
	require.Equal(t, "orphan", got.Msg)

	// Once the row is resolved, the next AutoMigrate drops the column and indexes.
	resolvedConv := uuid.New()
	_, err = db.Exec(`UPDATE messages SET conversation_id = ? WHERE id = ?`, resolvedConv.String(), orphanMsg.String())
	require.NoError(t, err)

	require.NoError(t, AutoMigrate(ctx, client))
	requireNoMessagesLegacyThreadID(t, db)
}

type messagesDropDriver struct {
	dialect.Driver
	name   string
	tx     *messagesDropTx
	begins int
}

func (d *messagesDropDriver) Dialect() string { return d.name }
func (d *messagesDropDriver) Tx(context.Context) (dialect.Tx, error) {
	d.begins++
	return d.tx, nil
}

type messagesDropTx struct {
	dialect.Tx
	tableOID   string
	columns    []string
	indexes    []string
	unresolved int64
	statements []string
	commits    int
	rollbacks  int
}

func (tx *messagesDropTx) Query(_ context.Context, query string, _, v any) error {
	rows := v.(*entsql.Rows)
	switch {
	case query == "SELECT to_regclass($1)::oid::text":
		rows.ColumnScanner = &nullableStringScanner{val: tx.tableOID}
	case query == "SELECT attname FROM pg_attribute WHERE attrelid = $1::oid AND attnum > 0 AND NOT attisdropped":
		rows.ColumnScanner = &columnNameScanner{names: tx.columns, i: -1}
	case query == "SELECT c.relname FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid WHERE i.indrelid = $1::oid":
		rows.ColumnScanner = &columnNameScanner{names: tx.indexes, i: -1}
	default:
		rows.ColumnScanner = &int64Scanner{val: tx.unresolved}
	}
	return nil
}

type nullableStringScanner struct {
	val  string
	done bool
}

func (s *nullableStringScanner) Close() error                            { return nil }
func (s *nullableStringScanner) ColumnTypes() ([]*sql.ColumnType, error) { return nil, nil }
func (s *nullableStringScanner) Columns() ([]string, error)              { return []string{"oid"}, nil }
func (s *nullableStringScanner) Err() error                              { return nil }
func (s *nullableStringScanner) NextResultSet() bool                     { return false }
func (s *nullableStringScanner) Next() bool {
	if s.done {
		return false
	}
	s.done = true
	return true
}
func (s *nullableStringScanner) Scan(dest ...any) error {
	if s.val == "" {
		*(dest[0].(**string)) = nil
		return nil
	}
	v := s.val
	*(dest[0].(**string)) = &v
	return nil
}

func (tx *messagesDropTx) Exec(_ context.Context, query string, _, _ any) error {
	tx.statements = append(tx.statements, query)
	return nil
}
func (tx *messagesDropTx) Commit() error   { tx.commits++; return nil }
func (tx *messagesDropTx) Rollback() error { tx.rollbacks++; return nil }

type int64Scanner struct {
	val  int64
	done bool
}

func (s *int64Scanner) Close() error                            { return nil }
func (s *int64Scanner) ColumnTypes() ([]*sql.ColumnType, error) { return nil, nil }
func (s *int64Scanner) Columns() ([]string, error)              { return []string{"count"}, nil }
func (s *int64Scanner) Err() error                              { return nil }
func (s *int64Scanner) NextResultSet() bool                     { return false }
func (s *int64Scanner) Next() bool {
	if s.done {
		return false
	}
	s.done = true
	return true
}
func (s *int64Scanner) Scan(dest ...any) error {
	*(dest[0].(*int64)) = s.val
	return nil
}

func TestMessagesLegacyColumnsDrop_PostgresDialect(t *testing.T) {
	ctx := context.Background()

	t.Run("column and all 3 indexes present", func(t *testing.T) {
		tx := &messagesDropTx{
			tableOID: "16384",
			columns:  []string{"id", "channel", "thread_id", "conversation_id"},
			indexes:  append([]string{"messages_pkey"}, messagesLegacyIndexes...),
		}
		drv := &messagesDropDriver{name: dialect.Postgres, tx: tx}
		require.NoError(t, dropMessagesLegacyColumns(ctx, ent.NewClient(ent.Driver(drv))))
		require.Equal(t, []string{
			"SET LOCAL lock_timeout = '10s'",
			"DROP INDEX IF EXISTS message_thread_id_channel_created_id",
			"DROP INDEX IF EXISTS message_thread_id_created_id",
			"DROP INDEX IF EXISTS idx_messages_thread_id",
			"ALTER TABLE messages DROP COLUMN IF EXISTS thread_id",
		}, tx.statements)
		require.Equal(t, 1, tx.commits)
		require.Zero(t, tx.rollbacks)
	})

	t.Run("already dropped runs zero DDL", func(t *testing.T) {
		tx := &messagesDropTx{
			tableOID: "16384",
			columns:  []string{"id", "channel", "conversation_id"},
			indexes:  []string{"messages_pkey", "message_conversation_id"},
		}
		drv := &messagesDropDriver{name: dialect.Postgres, tx: tx}
		require.NoError(t, dropMessagesLegacyColumns(ctx, ent.NewClient(ent.Driver(drv))))
		require.Empty(t, tx.statements)
		require.Zero(t, tx.commits)
		require.Equal(t, 1, tx.rollbacks)
	})

	t.Run("unsupported dialect", func(t *testing.T) {
		drv := &messagesDropDriver{name: "mysql", tx: &messagesDropTx{}}
		require.ErrorContains(t, dropMessagesLegacyColumns(ctx, ent.NewClient(ent.Driver(drv))), "unsupported dialect")
		require.Zero(t, drv.begins)
	})
}
