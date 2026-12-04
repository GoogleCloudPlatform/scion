// Copyright 2026 Google LLC
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package entc_test

import (
	"bytes"
	"context"
	"database/sql"
	"log/slog"
	"os"
	"testing"

	"entgo.io/ent/dialect"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/entc"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func pgMessagesColumns(t *testing.T, ctx context.Context, db *sql.DB) map[string]bool {
	t.Helper()
	rows, err := db.QueryContext(ctx,
		`SELECT attname FROM pg_attribute WHERE attrelid = to_regclass('messages') AND attnum > 0 AND NOT attisdropped`)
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

func pgMessagesIndexes(t *testing.T, ctx context.Context, db *sql.DB) map[string]bool {
	t.Helper()
	rows, err := db.QueryContext(ctx,
		`SELECT c.relname FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid WHERE i.indrelid = to_regclass('messages')`)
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

var pgMessagesLegacyIndexes = []string{
	"message_thread_id_channel_created_id",
	"message_thread_id_created_id",
	"idx_messages_thread_id",
}

func requireNoPGMessagesLegacyThreadID(t *testing.T, ctx context.Context, db *sql.DB) {
	t.Helper()
	cols := pgMessagesColumns(t, ctx, db)
	require.False(t, cols["thread_id"], "messages.thread_id must be absent")
	require.True(t, cols["channel"], "messages.channel must be kept (P5-D2)")
	require.True(t, cols["recipient"], "messages.recipient must be kept (P5-D2)")
	require.True(t, cols["recipient_id"], "messages.recipient_id must be kept (P5-D2)")
	require.True(t, cols["conversation_id"], "messages.conversation_id must be kept")

	idxs := pgMessagesIndexes(t, ctx, db)
	for _, idx := range pgMessagesLegacyIndexes {
		require.False(t, idxs[idx], "legacy index %s must be absent", idx)
	}
}

func addPGMessagesLegacyThreadIDSchema(t *testing.T, ctx context.Context, db *sql.DB) {
	t.Helper()
	_, err := db.ExecContext(ctx, `ALTER TABLE messages ADD COLUMN thread_id varchar(256)`)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `CREATE INDEX message_thread_id_channel_created_id ON messages (thread_id, channel, created, id)`)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `CREATE INDEX message_thread_id_created_id ON messages (thread_id, created, id)`)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `CREATE INDEX idx_messages_thread_id ON messages (thread_id)`)
	require.NoError(t, err)
}

func TestMessagesLegacyColumnsDrop_Postgres(t *testing.T) {
	baseDSN := os.Getenv("SCION_TEST_POSTGRES_URL")
	if baseDSN == "" {
		baseDSN = os.Getenv("SCION_PG_TEST_DSN")
	}
	if baseDSN == "" {
		t.Skip("SCION_TEST_POSTGRES_URL (or SCION_PG_TEST_DSN) not set; skipping Postgres integration test")
	}
	ctx := context.Background()

	// (d) Fresh DB never creates thread_id or its 3 indexes.
	dsn := newIsolatedPostgresSchema(t, baseDSN)
	client, err := entc.OpenPostgres(dsn, entc.PoolConfig{MaxOpenConns: 5})
	require.NoError(t, err)
	defer func() { _ = client.Close() }()

	require.NoError(t, entc.AutoMigrate(ctx, client))
	db := entc.SQLDB(client.Driver())
	require.NotNil(t, db)
	requireNoPGMessagesLegacyThreadID(t, ctx, db)

	// (a) Pre-P6 schema with data migrates, keeps every row and conversation_id,
	// and drops thread_id + all 3 indexes.
	addPGMessagesLegacyThreadIDSchema(t, ctx, db)
	projectID := uuid.New()
	convID := uuid.New()
	msgID := uuid.New()
	_, err = db.ExecContext(ctx, `INSERT INTO messages (id, project_id, sender, recipient, msg, type, urgent, broadcasted, read, dispatch_state, chat_v2_origin, fanout_copy, channel, thread_id, conversation_id, created)
		VALUES ($1, $2, 'user:alice', 'agent:bot', 'pg-existing', 'chat', false, false, false, 'dispatched', false, false, 'web', 'topic-pg', $3, NOW())`,
		msgID, projectID, convID)
	require.NoError(t, err)

	require.NoError(t, entc.AutoMigrate(ctx, client))
	requireNoPGMessagesLegacyThreadID(t, ctx, db)

	row, err := client.Message.Get(ctx, msgID)
	require.NoError(t, err)
	require.NotNil(t, row.ConversationID)
	require.Equal(t, convID, *row.ConversationID)

	// (b) Running AutoMigrate twice is a no-op and plans no DDL.
	require.NoError(t, entc.AutoMigrate(ctx, client))
	requireNoPGMessagesLegacyThreadID(t, ctx, db)
	var plan bytes.Buffer
	require.NoError(t, client.Schema.WriteTo(ctx, &plan, entc.AutoMigrateOptionsForTest(dialect.Postgres)...))
	require.Empty(t, plan.String())

	// (c) Precondition failure aborts without dropping, logs an error, keeps serving,
	// and drops cleanly once resolved on the next AutoMigrate.
	addPGMessagesLegacyThreadIDSchema(t, ctx, db)
	orphanID := uuid.New()
	_, err = db.ExecContext(ctx, `INSERT INTO messages (id, project_id, sender, recipient, msg, type, urgent, broadcasted, read, dispatch_state, chat_v2_origin, fanout_copy, channel, thread_id, conversation_id, created)
		VALUES ($1, $2, 'user:alice', 'agent:bot', 'pg-orphan', 'chat', false, false, false, 'dispatched', false, false, 'web', 'orphan-pg-topic', NULL, NOW())`,
		orphanID, projectID)
	require.NoError(t, err)

	var logBuf bytes.Buffer
	origLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(origLogger)

	require.NoError(t, entc.AutoMigrate(ctx, client))
	require.Contains(t, logBuf.String(), "level=ERROR")
	require.Contains(t, logBuf.String(), "aborting messages.thread_id drop")
	cols := pgMessagesColumns(t, ctx, db)
	require.True(t, cols["thread_id"], "thread_id must remain when precondition fails")

	// Resolve and retry: drops column and all 3 indexes.
	resolvedConv := uuid.New()
	_, err = db.ExecContext(ctx, `UPDATE messages SET conversation_id = $1 WHERE id = $2`, resolvedConv, orphanID)
	require.NoError(t, err)
	require.NoError(t, entc.AutoMigrate(ctx, client))
	requireNoPGMessagesLegacyThreadID(t, ctx, db)
}
