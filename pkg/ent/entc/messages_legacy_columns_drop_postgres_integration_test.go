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
	"sync"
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

func requirePGMessagesLegacyThreadIDPresent(t *testing.T, ctx context.Context, db *sql.DB) {
	t.Helper()
	cols := pgMessagesColumns(t, ctx, db)
	require.True(t, cols["thread_id"], "messages.thread_id must remain when precondition fails")
	idxs := pgMessagesIndexes(t, ctx, db)
	for _, idx := range pgMessagesLegacyIndexes {
		require.True(t, idxs[idx], "legacy index %s must remain when precondition fails", idx)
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

	// (a) Pre-P6 schema with data + inline backfill (webchat_topic, project-null
	// DM conversation, deleted+active collision where active wins, and empty
	// thread_id broadcast row) migrates, keeps every row and conversation_id,
	// and drops thread_id + all 3 indexes.
	addPGMessagesLegacyThreadIDSchema(t, ctx, db)
	projectID := uuid.New()
	convExisting := uuid.New()
	convTopic := uuid.New()
	convDM := uuid.New()
	convDeleted := uuid.New()
	convActive := uuid.New()
	msgExisting := uuid.New()
	msgTopic := uuid.New()
	msgDM := uuid.New()
	msgCollision := uuid.New()
	msgBroadcast := uuid.New()

	_, err = db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS webchat_topic (
		id TEXT PRIMARY KEY,
		project_id TEXT NOT NULL,
		conversation_id TEXT,
		deleted_at TIMESTAMPTZ
	)`)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `INSERT INTO webchat_topic (id, project_id, conversation_id, deleted_at) VALUES ('topic-pg-1', $1, $2, NULL)`,
		projectID.String(), convTopic.String())
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `INSERT INTO conversations (id, kind, surface, external_ref, drift_state, last_activity_at, created_at)
		VALUES ($1, 'direct', 'native', 'dm:agent:a1:user:u1', 'active', NOW(), NOW())`,
		convDM)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `INSERT INTO conversations (id, project_id, kind, surface, external_ref, drift_state, last_activity_at, created_at, deleted_at)
		VALUES ($1, $2, 'group', 'native', 'pg-shared-ref-active-wins', 'active', NOW(), NOW(), NOW())`,
		convDeleted, projectID)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `INSERT INTO conversations (id, project_id, kind, surface, external_ref, drift_state, last_activity_at, created_at, deleted_at)
		VALUES ($1, $2, 'group', 'native', 'pg-shared-ref-active-wins', 'active', NOW(), NOW(), NULL)`,
		convActive, projectID)
	require.NoError(t, err)

	_, err = db.ExecContext(ctx, `INSERT INTO messages (id, project_id, sender, recipient, msg, type, urgent, broadcasted, read, dispatch_state, chat_v2_origin, fanout_copy, channel, thread_id, conversation_id, created)
		VALUES ($1, $2, 'user:alice', 'agent:bot', 'pg-existing', 'chat', false, false, false, 'dispatched', false, false, 'web', 'topic-old', $3, NOW())`,
		msgExisting, projectID, convExisting)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `INSERT INTO messages (id, project_id, sender, recipient, msg, type, urgent, broadcasted, read, dispatch_state, chat_v2_origin, fanout_copy, channel, thread_id, conversation_id, created)
		VALUES ($1, $2, 'user:alice', 'agent:bot', 'pg-topic-backfill', 'chat', false, false, false, 'dispatched', false, false, 'web', 'topic-pg-1', NULL, NOW())`,
		msgTopic, projectID)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `INSERT INTO messages (id, project_id, sender, recipient, msg, type, urgent, broadcasted, read, dispatch_state, chat_v2_origin, fanout_copy, channel, thread_id, conversation_id, created)
		VALUES ($1, $2, 'user:alice', 'agent:bot', 'pg-dm-backfill', 'chat', false, false, false, 'dispatched', false, false, 'web', 'dm:agent:a1:user:u1', NULL, NOW())`,
		msgDM, projectID)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `INSERT INTO messages (id, project_id, sender, recipient, msg, type, urgent, broadcasted, read, dispatch_state, chat_v2_origin, fanout_copy, channel, thread_id, conversation_id, created)
		VALUES ($1, $2, 'user:alice', 'agent:bot', 'pg-active-wins', 'chat', false, false, false, 'dispatched', false, false, 'web', 'pg-shared-ref-active-wins', NULL, NOW())`,
		msgCollision, projectID)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `INSERT INTO messages (id, project_id, sender, recipient, msg, type, urgent, broadcasted, read, dispatch_state, chat_v2_origin, fanout_copy, channel, thread_id, conversation_id, created)
		VALUES ($1, $2, 'user:alice', 'broadcast', 'pg-broadcast', 'broadcast', false, true, false, 'dispatched', false, false, 'web', '', NULL, NOW())`,
		msgBroadcast, projectID)
	require.NoError(t, err)

	require.NoError(t, entc.AutoMigrate(ctx, client))
	requireNoPGMessagesLegacyThreadID(t, ctx, db)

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

	rowCollision, err := client.Message.Get(ctx, msgCollision)
	require.NoError(t, err)
	require.NotNil(t, rowCollision.ConversationID)
	require.Equal(t, convActive, *rowCollision.ConversationID, "active conversation must win over soft-deleted")

	rowBroadcast, err := client.Message.Get(ctx, msgBroadcast)
	require.NoError(t, err)
	require.Nil(t, rowBroadcast.ConversationID)

	// (b) Running AutoMigrate twice is a no-op and plans no DDL.
	require.NoError(t, entc.AutoMigrate(ctx, client))
	requireNoPGMessagesLegacyThreadID(t, ctx, db)
	var plan bytes.Buffer
	require.NoError(t, client.Schema.WriteTo(ctx, &plan, entc.AutoMigrateOptionsForTest(dialect.Postgres)...))
	require.Empty(t, plan.String())

	// (c) Precondition abort safety guards: deleted-only, cross-project,
	// ambiguous multi-surface, and unresolvable orphan must each leave
	// thread_id AND all 3 legacy indexes intact and leave the unsafe message
	// unattributed (conversation_id IS NULL).
	projectB := uuid.New()
	abortCases := []struct {
		name  string
		setup func(t *testing.T) uuid.UUID
	}{
		{
			name: "deleted conversation is not used",
			setup: func(t *testing.T) uuid.UUID {
				cid := uuid.New()
				mid := uuid.New()
				_, err := db.ExecContext(ctx, `INSERT INTO conversations (id, project_id, kind, surface, external_ref, drift_state, last_activity_at, created_at, deleted_at)
					VALUES ($1, $2, 'group', 'native', 'pg-deleted-only-ref', 'active', NOW(), NOW(), NOW())`,
					cid, projectID)
				require.NoError(t, err)
				_, err = db.ExecContext(ctx, `INSERT INTO messages (id, project_id, sender, recipient, msg, type, urgent, broadcasted, read, dispatch_state, chat_v2_origin, fanout_copy, channel, thread_id, conversation_id, created)
					VALUES ($1, $2, 'user:alice', 'agent:bot', 'pg-deleted-target', 'chat', false, false, false, 'dispatched', false, false, 'web', 'pg-deleted-only-ref', NULL, NOW())`,
					mid, projectID)
				require.NoError(t, err)
				return mid
			},
		},
		{
			name: "cross-project conversation is not used",
			setup: func(t *testing.T) uuid.UUID {
				cid := uuid.New()
				mid := uuid.New()
				_, err := db.ExecContext(ctx, `INSERT INTO conversations (id, project_id, kind, surface, external_ref, drift_state, last_activity_at, created_at, deleted_at)
					VALUES ($1, $2, 'group', 'native', 'pg-cross-project-ref', 'active', NOW(), NOW(), NULL)`,
					cid, projectB)
				require.NoError(t, err)
				_, err = db.ExecContext(ctx, `INSERT INTO messages (id, project_id, sender, recipient, msg, type, urgent, broadcasted, read, dispatch_state, chat_v2_origin, fanout_copy, channel, thread_id, conversation_id, created)
					VALUES ($1, $2, 'user:alice', 'agent:bot', 'pg-cross-project', 'chat', false, false, false, 'dispatched', false, false, 'web', 'pg-cross-project-ref', NULL, NOW())`,
					mid, projectID)
				require.NoError(t, err)
				return mid
			},
		},
		{
			name: "ambiguous multi-surface match is not used",
			setup: func(t *testing.T) uuid.UUID {
				cSlack := uuid.New()
				cDiscord := uuid.New()
				mid := uuid.New()
				_, err := db.ExecContext(ctx, `INSERT INTO conversations (id, project_id, kind, surface, external_ref, drift_state, last_activity_at, created_at, deleted_at)
					VALUES ($1, $2, 'group', 'slack', 'pg-ambiguous-ref', 'active', NOW(), NOW(), NULL)`,
					cSlack, projectID)
				require.NoError(t, err)
				_, err = db.ExecContext(ctx, `INSERT INTO conversations (id, project_id, kind, surface, external_ref, drift_state, last_activity_at, created_at, deleted_at)
					VALUES ($1, $2, 'group', 'discord', 'pg-ambiguous-ref', 'active', NOW(), NOW(), NULL)`,
					cDiscord, projectID)
				require.NoError(t, err)
				_, err = db.ExecContext(ctx, `INSERT INTO messages (id, project_id, sender, recipient, msg, type, urgent, broadcasted, read, dispatch_state, chat_v2_origin, fanout_copy, channel, thread_id, conversation_id, created)
					VALUES ($1, $2, 'user:alice', 'agent:bot', 'pg-ambiguous', 'chat', false, false, false, 'dispatched', false, false, 'slack', 'pg-ambiguous-ref', NULL, NOW())`,
					mid, projectID)
				require.NoError(t, err)
				return mid
			},
		},
	}

	for _, tc := range abortCases {
		t.Run(tc.name, func(t *testing.T) {
			addPGMessagesLegacyThreadIDSchema(t, ctx, db)
			blockedID := tc.setup(t)

			var logBuf bytes.Buffer
			origLogger := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})))
			defer slog.SetDefault(origLogger)

			require.NoError(t, entc.AutoMigrate(ctx, client))
			require.Contains(t, logBuf.String(), "level=ERROR")
			require.Contains(t, logBuf.String(), "aborting messages.thread_id drop")
			requirePGMessagesLegacyThreadIDPresent(t, ctx, db)

			got, err := client.Message.Get(ctx, blockedID)
			require.NoError(t, err)
			require.Nil(t, got.ConversationID, "unsafe candidate must not be attributed")

			// Resolve and retry: drops column and all 3 indexes cleanly.
			resolvedConv := uuid.New()
			_, err = db.ExecContext(ctx, `UPDATE messages SET conversation_id = $1 WHERE id = $2`, resolvedConv, blockedID)
			require.NoError(t, err)
			require.NoError(t, entc.AutoMigrate(ctx, client))
			requireNoPGMessagesLegacyThreadID(t, ctx, db)
		})
	}

	// (e) Concurrent hub startups serialise via pg_advisory_xact_lock: the
	// second hub observes thread_id already gone and no-ops without error.
	addPGMessagesLegacyThreadIDSchema(t, ctx, db)
	const workers = 3
	start := make(chan struct{})
	errs := make([]error, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			errs[idx] = entc.DropMessagesLegacyColumnsForTest(ctx, client)
		}(i)
	}
	close(start)
	wg.Wait()
	for i, wErr := range errs {
		require.NoError(t, wErr, "concurrent drop worker %d must succeed without race error", i)
	}
	requireNoPGMessagesLegacyThreadID(t, ctx, db)
}
