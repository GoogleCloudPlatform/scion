// Copyright 2026 Google LLC
// SPDX-License-Identifier: Apache-2.0

package entc

import (
	"context"
	"fmt"
	"log/slog"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/GoogleCloudPlatform/scion/pkg/ent"
)

// messagesLegacyColumnDropFloor is the minimum pkg/version.DowngradeFloor tag
// required for this destructive migration (ptone/scion#9002, P6 of epic #8959):
// the first nightly that will contain the drop of messages.thread_id and its
// three indexes (nightlies cut at ~03:00 UTC; nightly-20261204 already cut
// before this merge).
const messagesLegacyColumnDropFloor = "nightly-20261205"

// messagesLegacyColumn is the retired messages column dropped in P6
// (ptone/scion#9002, P5-D2: only thread_id is dropped; channel, recipient, and
// recipient_id remain).
const messagesLegacyColumn = "thread_id"

// messagesLegacyIndexes are the three indexes on messages.thread_id dropped
// before removing the column: the two Ent-managed composite indexes and the
// raw-SQL index previously created by webchat store Init.
var messagesLegacyIndexes = []string{
	"message_thread_id_channel_created_id",
	"message_thread_id_created_id",
	"idx_messages_thread_id",
}

// messagesDropLockTimeout bounds lock waits on PostgreSQL DDL inside
// dropMessagesLegacyColumns's dedicated transaction. Scoped via SET LOCAL so
// it ends automatically at commit/rollback and never leaks into Atlas DDL.
const messagesDropLockTimeout = "10s"

// messagesDropAdvisoryLockKey is a fixed 64-bit PostgreSQL advisory lock key
// (ASCII "SCIONMSG") acquired via pg_advisory_xact_lock before re-probing,
// counting, backfilling, and dropping messages.thread_id so concurrent hub
// startups serialise cleanly and the second hub observes the column gone.
const messagesDropAdvisoryLockKey int64 = 0x5343494f4e4d5347

// dropMessagesLegacyColumns physically removes the retired messages.thread_id
// column and its three indexes after Schema.Create. AutoMigrate runs with
// migrate.WithDropColumn(false) and migrate.WithDropIndex(false), so removing
// the field and indexes from pkg/ent/schema/message.go alone leaves them in
// place on upgraded databases.
//
// Precondition: before dropping thread_id, no row may have a non-empty
// thread_id with a NULL conversation_id. If any such rows exist, this helper
// attempts an idempotent SQL backfill from webchat_topic and conversations
// first. If unresolvable rows remain, it logs an error and aborts the drop
// without returning an error so the server keeps serving and retries on the
// next boot.
//
// Idempotency: it probes present columns and indexes first and executes zero
// DDL (and zero parameterized Execs) when thread_id and all three indexes are
// already absent, avoiding ACCESS EXCLUSIVE locks on steady-state PostgreSQL
// startups and keeping fresh-DB AutoMigrate snapshots clean.
func dropMessagesLegacyColumns(ctx context.Context, client *ent.Client) error {
	driver := client.Driver()
	dial := driver.Dialect()
	switch dial {
	case dialect.SQLite, dialect.Postgres:
	default:
		return fmt.Errorf("drop retired messages column: unsupported dialect %q", dial)
	}

	tx, err := driver.Tx(ctx)
	if err != nil {
		return fmt.Errorf("begin retired messages column removal: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	presentCols, presentIdxs, exists, err := messagesSchemaInTx(ctx, tx, dial)
	if err != nil {
		return fmt.Errorf("probe messages schema for drop: %w", err)
	}
	if !exists {
		logDestructiveMigrationOutcome(ctx, destructiveMigrationOutcome{
			name:           "drop_messages_legacy_columns",
			downgradeFloor: messagesLegacyColumnDropFloor,
			dialect:        dial,
			objectKind:     "object",
		})
		return nil
	}

	hasThreadID := presentCols[messagesLegacyColumn]
	var idxsToDrop []string
	for _, idx := range messagesLegacyIndexes {
		if presentIdxs[idx] {
			idxsToDrop = append(idxsToDrop, idx)
		}
	}
	if !hasThreadID && len(idxsToDrop) == 0 {
		logDestructiveMigrationOutcome(ctx, destructiveMigrationOutcome{
			name:           "drop_messages_legacy_columns",
			downgradeFloor: messagesLegacyColumnDropFloor,
			dialect:        dial,
			objectKind:     "object",
		})
		return nil
	}

	if dial == dialect.Postgres {
		if err := tx.Exec(ctx, "SET LOCAL lock_timeout = '"+messagesDropLockTimeout+"'", []any{}, nil); err != nil {
			return fmt.Errorf("set lock_timeout for retired messages column removal: %w", err)
		}
		if err := tx.Exec(ctx, fmt.Sprintf("SELECT pg_advisory_xact_lock(%d)", messagesDropAdvisoryLockKey), []any{}, nil); err != nil {
			return fmt.Errorf("acquire advisory lock for retired messages column removal: %w", err)
		}
		// Re-probe under the advisory lock: if a concurrent hub already
		// completed the drop while we waited, exit cleanly as a no-op.
		presentCols, presentIdxs, exists, err = messagesSchemaInTx(ctx, tx, dial)
		if err != nil {
			return fmt.Errorf("re-probe messages schema under advisory lock: %w", err)
		}
		if !exists {
			logDestructiveMigrationOutcome(ctx, destructiveMigrationOutcome{
				name:           "drop_messages_legacy_columns",
				downgradeFloor: messagesLegacyColumnDropFloor,
				dialect:        dial,
				objectKind:     "object",
			})
			return nil
		}
		hasThreadID = presentCols[messagesLegacyColumn]
		idxsToDrop = nil
		for _, idx := range messagesLegacyIndexes {
			if presentIdxs[idx] {
				idxsToDrop = append(idxsToDrop, idx)
			}
		}
		if !hasThreadID && len(idxsToDrop) == 0 {
			logDestructiveMigrationOutcome(ctx, destructiveMigrationOutcome{
				name:           "drop_messages_legacy_columns",
				downgradeFloor: messagesLegacyColumnDropFloor,
				dialect:        dial,
				objectKind:     "object",
			})
			return nil
		}
	}

	if hasThreadID {
		unresolved, err := countUnresolvedThreadIDMessagesInTx(ctx, tx, dial)
		if err != nil {
			return fmt.Errorf("check messages.thread_id drop precondition: %w", err)
		}
		if unresolved > 0 {
			if err := backfillUnresolvedThreadIDMessagesInTx(ctx, tx, dial); err != nil {
				return fmt.Errorf("backfill unresolved messages.thread_id rows: %w", err)
			}
			unresolved, err = countUnresolvedThreadIDMessagesInTx(ctx, tx, dial)
			if err != nil {
				return fmt.Errorf("re-check messages.thread_id drop precondition: %w", err)
			}
			if unresolved > 0 {
				slog.Error("aborting messages.thread_id drop: unresolved rows have thread_id without conversation_id; keeping column and retrying on next boot",
					"unresolved_count", unresolved,
					"dialect", dial,
				)
				return nil
			}
		}
	}

	for _, idx := range idxsToDrop {
		if err := tx.Exec(ctx, "DROP INDEX IF EXISTS "+idx, []any{}, nil); err != nil {
			return fmt.Errorf("drop retired messages index %s: %w", idx, err)
		}
	}

	if hasThreadID {
		stmt := "ALTER TABLE messages DROP COLUMN " + messagesLegacyColumn
		if dial == dialect.Postgres {
			stmt = "ALTER TABLE messages DROP COLUMN IF EXISTS " + messagesLegacyColumn
		}
		if err := tx.Exec(ctx, stmt, []any{}, nil); err != nil {
			return fmt.Errorf("drop retired messages column %s: %w", messagesLegacyColumn, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit retired messages column removal: %w", err)
	}
	committed = true
	var dropped []string
	if hasThreadID {
		dropped = append(dropped, messagesLegacyColumn)
	}
	dropped = append(dropped, idxsToDrop...)
	objectKind := "object"
	switch {
	case hasThreadID && len(idxsToDrop) == 0:
		objectKind = "column"
	case !hasThreadID && len(idxsToDrop) > 0:
		objectKind = "index"
	}
	logDestructiveMigrationOutcome(ctx, destructiveMigrationOutcome{
		name:           "drop_messages_legacy_columns",
		downgradeFloor: messagesLegacyColumnDropFloor,
		dialect:        dial,
		objectKind:     objectKind,
		dropped:        dropped,
	})
	return nil
}

// messagesSchemaInTx probes whether the messages table exists and returns its
// live column and index name sets inside tx.
func messagesSchemaInTx(ctx context.Context, tx dialect.Tx, dial string) (map[string]bool, map[string]bool, bool, error) {
	switch dial {
	case dialect.SQLite:
		exists, err := sqliteTableExistsInTx(ctx, tx, "messages")
		if err != nil {
			return nil, nil, false, err
		}
		if !exists {
			return nil, nil, false, nil
		}
		var colRows entsql.Rows
		if err := tx.Query(ctx, "SELECT name FROM pragma_table_info('messages')", []any{}, &colRows); err != nil {
			return nil, nil, false, fmt.Errorf("list messages columns: %w", err)
		}
		defer func() { _ = colRows.Close() }()
		cols, err := scanColumnNameSet(&colRows)
		if err != nil {
			return nil, nil, false, err
		}
		var idxRows entsql.Rows
		if err := tx.Query(ctx, "SELECT name FROM sqlite_master WHERE type = 'index' AND tbl_name = 'messages'", []any{}, &idxRows); err != nil {
			return nil, nil, false, fmt.Errorf("list messages indexes: %w", err)
		}
		defer func() { _ = idxRows.Close() }()
		idxs, err := scanColumnNameSet(&idxRows)
		if err != nil {
			return nil, nil, false, err
		}
		return cols, idxs, true, nil

	case dialect.Postgres:
		oid, exists, err := postgresTableOIDInTx(ctx, tx, "messages")
		if err != nil {
			return nil, nil, false, err
		}
		if !exists {
			return nil, nil, false, nil
		}
		var colRows entsql.Rows
		if err := tx.Query(
			ctx,
			"SELECT attname FROM pg_attribute WHERE attrelid = $1::oid AND attnum > 0 AND NOT attisdropped",
			[]any{oid},
			&colRows,
		); err != nil {
			return nil, nil, false, fmt.Errorf("list messages columns: %w", err)
		}
		defer func() { _ = colRows.Close() }()
		cols, err := scanColumnNameSet(&colRows)
		if err != nil {
			return nil, nil, false, err
		}
		var idxRows entsql.Rows
		if err := tx.Query(
			ctx,
			"SELECT c.relname FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid WHERE i.indrelid = $1::oid",
			[]any{oid},
			&idxRows,
		); err != nil {
			return nil, nil, false, fmt.Errorf("list messages indexes: %w", err)
		}
		defer func() { _ = idxRows.Close() }()
		idxs, err := scanColumnNameSet(&idxRows)
		if err != nil {
			return nil, nil, false, err
		}
		return cols, idxs, true, nil

	default:
		return nil, nil, false, fmt.Errorf("unsupported dialect %q", dial)
	}
}

// countUnresolvedThreadIDMessagesInTx returns the number of messages rows with
// a non-empty thread_id and a missing conversation_id.
func countUnresolvedThreadIDMessagesInTx(ctx context.Context, tx dialect.Tx, dial string) (int64, error) {
	query := "SELECT COUNT(*) FROM messages WHERE thread_id IS NOT NULL AND thread_id <> '' AND conversation_id IS NULL"
	if dial == dialect.SQLite {
		query = "SELECT COUNT(*) FROM messages WHERE thread_id IS NOT NULL AND thread_id <> '' AND (conversation_id IS NULL OR conversation_id = '')"
	}
	var rows entsql.Rows
	if err := tx.Query(ctx, query, []any{}, &rows); err != nil {
		return 0, err
	}
	defer func() { _ = rows.Close() }()
	var count int64
	if rows.Next() {
		if err := rows.Scan(&count); err != nil {
			return 0, err
		}
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	return count, nil
}

// DropMessagesLegacyColumnsForTest invokes dropMessagesLegacyColumns directly
// for integration tests (e.g. concurrent PostgreSQL startup serialization).
func DropMessagesLegacyColumnsForTest(ctx context.Context, client *ent.Client) error {
	return dropMessagesLegacyColumns(ctx, client)
}

// backfillUnresolvedThreadIDMessagesInTx attempts to resolve messages that
// still have thread_id set and conversation_id NULL using webchat_topic (for
// native topic rows) and conversations.external_ref (for DM and external-ref
// rows) before deciding whether the drop precondition holds.
//
// Safety invariant: a message is matched to a conversation only when the
// candidate is NOT soft-deleted (deleted_at IS NULL), is project-compatible
// (same project_id, or project_id IS NULL for direct/project-less conversations
// mirroring the store's external-ref upsert project rule), and is the ONLY matching
// candidate (no ambiguity across surfaces or rows). Unresolvable or ambiguous
// rows remain conversation_id IS NULL so the precondition check safely aborts
// the drop.
func backfillUnresolvedThreadIDMessagesInTx(ctx context.Context, tx dialect.Tx, dial string) error {
	switch dial {
	case dialect.SQLite:
		hasTopic, err := sqliteTableExistsInTx(ctx, tx, "webchat_topic")
		if err != nil {
			return err
		}
		if hasTopic {
			if err := tx.Exec(ctx, `
UPDATE messages
   SET conversation_id = lower(t.conversation_id)
  FROM webchat_topic t
 WHERE messages.thread_id = t.id
   AND COALESCE(t.conversation_id, '') <> ''
   AND t.deleted_at IS NULL
   AND lower(t.project_id) = lower(messages.project_id)
   AND (messages.conversation_id IS NULL OR messages.conversation_id = '')`, []any{}, nil); err != nil {
				return fmt.Errorf("backfill from webchat_topic: %w", err)
			}
		}
		hasConv, err := sqliteTableExistsInTx(ctx, tx, "conversations")
		if err != nil {
			return err
		}
		if hasConv {
			if err := tx.Exec(ctx, `
UPDATE messages
   SET conversation_id = c.id
  FROM conversations c
 WHERE messages.thread_id = c.external_ref
   AND messages.thread_id IS NOT NULL
   AND messages.thread_id <> ''
   AND (messages.conversation_id IS NULL OR messages.conversation_id = '')
   AND c.deleted_at IS NULL
   AND (c.project_id IS NULL OR c.project_id = '' OR lower(c.project_id) = lower(messages.project_id))
   AND (
       SELECT COUNT(*)
         FROM conversations c2
        WHERE c2.external_ref = messages.thread_id
          AND c2.deleted_at IS NULL
          AND (c2.project_id IS NULL OR c2.project_id = '' OR lower(c2.project_id) = lower(messages.project_id))
   ) = 1`, []any{}, nil); err != nil {
				return fmt.Errorf("backfill from conversations: %w", err)
			}
		}
		return nil

	case dialect.Postgres:
		_, hasTopic, err := postgresTableOIDInTx(ctx, tx, "webchat_topic")
		if err != nil {
			return err
		}
		if hasTopic {
			if err := tx.Exec(ctx, `
UPDATE messages m
   SET conversation_id = CASE
       WHEN lower(t.conversation_id) ~* '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'
       THEN lower(t.conversation_id)::uuid
       ELSE NULL
   END
  FROM webchat_topic t
 WHERE m.thread_id = t.id
   AND COALESCE(t.conversation_id, '') <> ''
   AND t.deleted_at IS NULL
   AND lower(t.project_id) = lower(m.project_id::text)
   AND lower(t.conversation_id) ~* '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'
   AND m.conversation_id IS NULL`, []any{}, nil); err != nil {
				return fmt.Errorf("backfill from webchat_topic: %w", err)
			}
		}
		_, hasConv, err := postgresTableOIDInTx(ctx, tx, "conversations")
		if err != nil {
			return err
		}
		if hasConv {
			if err := tx.Exec(ctx, `
UPDATE messages m
   SET conversation_id = c.id
  FROM conversations c
 WHERE m.thread_id = c.external_ref
   AND m.thread_id IS NOT NULL
   AND m.thread_id <> ''
   AND m.conversation_id IS NULL
   AND c.deleted_at IS NULL
   AND (c.project_id IS NULL OR c.project_id = m.project_id)
   AND (
       SELECT COUNT(*)
         FROM conversations c2
        WHERE c2.external_ref = m.thread_id
          AND c2.deleted_at IS NULL
          AND (c2.project_id IS NULL OR c2.project_id = m.project_id)
   ) = 1`, []any{}, nil); err != nil {
				return fmt.Errorf("backfill from conversations: %w", err)
			}
		}
		return nil

	default:
		return fmt.Errorf("unsupported dialect %q", dial)
	}
}
