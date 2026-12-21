// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package webchat

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/observability/txdiag"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// Postgres twin of the emoji reactions store in webchat_reaction_store.go.

const pgMessageReactionDDL = `
CREATE TABLE IF NOT EXISTS webchat_message_reaction (
    message_id       TEXT NOT NULL,
    emoji            TEXT NOT NULL,
    actor_kind       TEXT NOT NULL,
    actor_id         TEXT NOT NULL,
    actor_ref        TEXT NOT NULL,
    conversation_key TEXT NOT NULL,
    conversation_id  TEXT NOT NULL,
    project_id       TEXT,
    reacted_at       TIMESTAMPTZ NOT NULL,
    source           TEXT,
    PRIMARY KEY (message_id, emoji, actor_kind, actor_id)
);

CREATE INDEX IF NOT EXISTS idx_webchat_message_reaction_actor
    ON webchat_message_reaction (actor_kind, actor_id);

CREATE INDEX IF NOT EXISTS idx_webchat_message_reaction_convkey
    ON webchat_message_reaction (conversation_key);

CREATE INDEX IF NOT EXISTS idx_webchat_message_reaction_project
    ON webchat_message_reaction (project_id);

CREATE TABLE IF NOT EXISTS webchat_message_reaction_rev (
    message_id TEXT PRIMARY KEY,
    rev        BIGINT NOT NULL
);

CREATE TABLE IF NOT EXISTS webchat_reaction_event (
    message_id        TEXT PRIMARY KEY,
    event_id          TEXT NOT NULL,
    target_message_id TEXT NOT NULL,
    emoji             TEXT NOT NULL,
    op                TEXT NOT NULL,
    actor_kind        TEXT NOT NULL,
    actor_id          TEXT NOT NULL,
    source            TEXT
);

CREATE INDEX IF NOT EXISTS idx_webchat_reaction_event_target
    ON webchat_reaction_event (target_message_id);

CREATE INDEX IF NOT EXISTS idx_webchat_reaction_event_actor
    ON webchat_reaction_event (actor_kind, actor_id, target_message_id, emoji);

CREATE TABLE IF NOT EXISTS webchat_message_recipient (
    message_id TEXT NOT NULL,
    agent_id   TEXT NOT NULL,
    via        TEXT NOT NULL,
    PRIMARY KEY (message_id, agent_id)
);
`

// initMessageReactions creates the four reaction/recipient tables and their
// indexes (idempotent) and records the migration after all DDL succeeds.
func (s *PgWebChatStore) initMessageReactions() error {
	if _, err := s.db.Exec(pgMessageReactionDDL); err != nil {
		return fmt.Errorf("webchat store: create message reaction tables: %w", err)
	}
	for _, stmt := range []string{
		`ALTER TABLE webchat_message_reaction ADD COLUMN IF NOT EXISTS source TEXT`,
		`ALTER TABLE webchat_reaction_event ADD COLUMN IF NOT EXISTS source TEXT`,
	} {
		if _, err := s.db.Exec(stmt); err != nil {
			return fmt.Errorf("webchat store: add reaction source column: %w", err)
		}
	}
	if err := s.markMigrationCompleted(messageReactionTablesMigration); err != nil {
		return fmt.Errorf("webchat store: record message reaction migration: %w", err)
	}
	return nil
}

func pgPlaceholders(n int) string {
	parts := make([]string, n)
	for i := 0; i < n; i++ {
		parts[i] = fmt.Sprintf("$%d", i+1)
	}
	return strings.Join(parts, ",")
}

func (s *PgWebChatStore) ListMessageReactions(ctx context.Context, messageIDs []string, viewerKind, viewerID string) (map[string]store.MessageReactions, error) {
	ids := dedupeNonEmptyStrings(messageIDs)
	if len(ids) == 0 {
		return map[string]store.MessageReactions{}, nil
	}
	var allRows []store.ReactionRow
	revs := make(map[string]int64, len(ids))

	for start := 0; start < len(ids); start += reactionQueryChunkSize {
		end := start + reactionQueryChunkSize
		if end > len(ids) {
			end = len(ids)
		}
		chunk := ids[start:end]
		ph := pgPlaceholders(len(chunk))
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}

		// Read rev before reaction rows so a write committed between the two
		// queries can never pair stale items with a newer rev: returned items
		// are always at least as new as rev, preserving monotonic convergence.
		revRows, err := s.db.QueryContext(ctx, `
SELECT message_id, rev
  FROM webchat_message_reaction_rev
 WHERE message_id IN (`+ph+`)`, args...)
		if err != nil {
			return nil, fmt.Errorf("webchat store: list message reaction revs: %w", err)
		}
		for revRows.Next() {
			var mid string
			var rev int64
			if err := revRows.Scan(&mid, &rev); err != nil {
				_ = revRows.Close()
				return nil, fmt.Errorf("webchat store: scan message reaction rev: %w", err)
			}
			revs[mid] = rev
		}
		if err := revRows.Err(); err != nil {
			_ = revRows.Close()
			return nil, fmt.Errorf("webchat store: list message reaction revs rows: %w", err)
		}
		_ = revRows.Close()

		if s.beforeReactionRowsRead != nil {
			s.beforeReactionRowsRead()
		}

		rows, err := s.db.QueryContext(ctx, `
SELECT message_id, emoji, actor_kind, actor_id, actor_ref, reacted_at, COALESCE(source, '')
  FROM webchat_message_reaction
 WHERE message_id IN (`+ph+`)
 ORDER BY reacted_at ASC, emoji ASC, actor_kind ASC, actor_id ASC`, args...)
		if err != nil {
			return nil, fmt.Errorf("webchat store: list message reactions: %w", err)
		}
		for rows.Next() {
			var r store.ReactionRow
			var reactedAt time.Time
			if err := rows.Scan(&r.MessageID, &r.Emoji, &r.ActorKind, &r.ActorID, &r.ActorRef, &reactedAt, &r.Source); err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("webchat store: scan message reaction: %w", err)
			}
			r.ReactedAt = reactedAt.UTC().Truncate(StarTimePrecision)
			allRows = append(allRows, r)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("webchat store: list message reactions rows: %w", err)
		}
		_ = rows.Close()
	}

	return store.BuildReactionSummaries(allRows, revs, store.ReactionSummaryActorCap, viewerKind, viewerID, ReactionEmojiName), nil
}

func (s *PgWebChatStore) GetMessageReactionDetail(ctx context.Context, messageID, viewerKind, viewerID string) (store.MessageReactions, error) {
	if messageID == "" {
		return store.MessageReactions{Items: []store.ReactionSummary{}}, nil
	}
	// Read rev before reaction rows so items are always at least as new as rev.
	var rev int64
	if err := s.db.QueryRowContext(ctx, `SELECT rev FROM webchat_message_reaction_rev WHERE message_id = $1`, messageID).Scan(&rev); err != nil && err != sql.ErrNoRows {
		return store.MessageReactions{}, fmt.Errorf("webchat store: get message reaction rev: %w", err)
	}
	if s.beforeReactionRowsRead != nil {
		s.beforeReactionRowsRead()
	}

	rows, err := s.db.QueryContext(ctx, `
SELECT message_id, emoji, actor_kind, actor_id, actor_ref, reacted_at, COALESCE(source, '')
  FROM webchat_message_reaction
 WHERE message_id = $1
 ORDER BY reacted_at ASC, emoji ASC, actor_kind ASC, actor_id ASC`, messageID)
	if err != nil {
		return store.MessageReactions{}, fmt.Errorf("webchat store: get message reaction detail: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var raw []store.ReactionRow
	for rows.Next() {
		var r store.ReactionRow
		var reactedAt time.Time
		if err := rows.Scan(&r.MessageID, &r.Emoji, &r.ActorKind, &r.ActorID, &r.ActorRef, &reactedAt, &r.Source); err != nil {
			return store.MessageReactions{}, fmt.Errorf("webchat store: scan message reaction detail: %w", err)
		}
		r.ReactedAt = reactedAt.UTC().Truncate(StarTimePrecision)
		raw = append(raw, r)
	}
	if err := rows.Err(); err != nil {
		return store.MessageReactions{}, fmt.Errorf("webchat store: get message reaction detail rows: %w", err)
	}

	return store.BuildReactionSummary(messageID, raw, rev, 0, viewerKind, viewerID, ReactionEmojiName), nil
}

func (s *PgWebChatStore) ListReactionEvents(ctx context.Context, rowIDs []string) (map[string]ReactionEventRecord, error) {
	ids := dedupeNonEmptyStrings(rowIDs)
	out := make(map[string]ReactionEventRecord, len(ids))
	if len(ids) == 0 {
		return out, nil
	}

	for start := 0; start < len(ids); start += reactionQueryChunkSize {
		end := start + reactionQueryChunkSize
		if end > len(ids) {
			end = len(ids)
		}
		chunk := ids[start:end]
		ph := pgPlaceholders(len(chunk))
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}

		rows, err := s.db.QueryContext(ctx, `
SELECT message_id, event_id, target_message_id, emoji, op, actor_kind, actor_id, COALESCE(source, '')
  FROM webchat_reaction_event
 WHERE message_id IN (`+ph+`)`, args...)
		if err != nil {
			return nil, fmt.Errorf("webchat store: list reaction events: %w", err)
		}
		for rows.Next() {
			var rec ReactionEventRecord
			if err := rows.Scan(&rec.MessageID, &rec.EventID, &rec.TargetMessageID, &rec.Emoji, &rec.Op, &rec.ActorKind, &rec.ActorID, &rec.Source); err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("webchat store: scan reaction event: %w", err)
			}
			out[rec.MessageID] = rec
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("webchat store: list reaction events rows: %w", err)
		}
		_ = rows.Close()
	}
	return out, nil
}

func (s *PgWebChatStore) DeleteMessageReactionsOfConversation(ctx context.Context, conversationKey string) (int64, error) {
	if conversationKey == "" {
		return 0, fmt.Errorf("webchat store: delete message reactions for conversation: %w", store.ErrInvalidInput)
	}
	// Probe optional Ent tables before starting the transaction (INVARIANT U-TX-1).
	hasMessages, err := s.tableExists(ctx, "messages")
	if err != nil {
		return 0, fmt.Errorf("webchat store: check messages table: %w", err)
	}
	var messagesTable, conversationsTable string
	var hasConv bool
	if hasMessages {
		messagesTable, err = s.table(ctx, "messages")
		if err != nil {
			return 0, err
		}
		hasConv, err = s.tableExists(ctx, "conversations")
		if err != nil {
			return 0, fmt.Errorf("webchat store: check conversations table: %w", err)
		}
		if hasConv {
			conversationsTable, err = s.table(ctx, "conversations")
			if err != nil {
				return 0, err
			}
		}
	}

	subquery := `SELECT message_id FROM webchat_message_reaction WHERE conversation_key = $1`
	if hasMessages {
		subquery += `
UNION
SELECT id::text FROM ` + messagesTable + `
 WHERE conversation_id IN (
        SELECT ` + pgUUIDText("lower(conversation_id)") + ` FROM webchat_topic
         WHERE id = $1 AND conversation_id IS NOT NULL AND conversation_id != ''
    )
    OR conversation_id IN (
        SELECT DISTINCT ` + pgUUIDText("lower(conversation_id)") + ` FROM webchat_message_reaction
         WHERE conversation_key = $1 AND conversation_id != ''
    )`
		if hasConv {
			subquery += `
    OR conversation_id IN (
        SELECT id FROM ` + conversationsTable + ` WHERE external_ref = $1
    )`
		}
	}

	tx, err := txdiag.BeginTx(ctx, s.db, nil)
	if err != nil {
		return 0, fmt.Errorf("webchat store: delete message reactions for conversation begin tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	var total int64
	if err := execReactionDeleteCount(ctx, tx, &total, "conversation rev",
		`WITH target_ids(message_id) AS (`+subquery+`)
DELETE FROM webchat_message_reaction_rev WHERE message_id IN (SELECT message_id FROM target_ids)`, conversationKey); err != nil {
		return 0, err
	}
	if err := execReactionDeleteCount(ctx, tx, &total, "conversation events",
		`WITH target_ids(message_id) AS (`+subquery+`)
DELETE FROM webchat_reaction_event
 WHERE message_id IN (SELECT message_id FROM target_ids)
    OR target_message_id IN (SELECT message_id FROM target_ids)`, conversationKey); err != nil {
		return 0, err
	}
	if err := execReactionDeleteCount(ctx, tx, &total, "conversation recipients",
		`WITH target_ids(message_id) AS (`+subquery+`)
DELETE FROM webchat_message_recipient WHERE message_id IN (SELECT message_id FROM target_ids)`, conversationKey); err != nil {
		return 0, err
	}
	if err := execReactionDeleteCount(ctx, tx, &total, "conversation reactions",
		`DELETE FROM webchat_message_reaction WHERE conversation_key = $1`, conversationKey); err != nil {
		return 0, err
	}

	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("webchat store: delete message reactions for conversation commit: %w", err)
	}
	return total, nil
}

func (s *PgWebChatStore) DeleteMessageReactionsOfUser(ctx context.Context, userID string) (int64, error) {
	if userID == "" {
		return 0, fmt.Errorf("webchat store: delete message reactions for user: %w", store.ErrInvalidInput)
	}

	tx, err := txdiag.BeginTx(ctx, s.db, nil)
	if err != nil {
		return 0, fmt.Errorf("webchat store: delete message reactions for user begin tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	var total int64
	var deletedRx int64
	if err := tx.QueryRowContext(ctx, `
WITH gone AS (
    DELETE FROM webchat_message_reaction
     WHERE actor_kind = 'user' AND actor_id = $1
    RETURNING message_id
),
bumped AS (
    INSERT INTO webchat_message_reaction_rev (message_id, rev)
    SELECT DISTINCT message_id, 1 FROM gone
    ON CONFLICT (message_id) DO UPDATE SET rev = webchat_message_reaction_rev.rev + 1
)
SELECT COUNT(*) FROM gone`, userID).Scan(&deletedRx); err != nil {
		return 0, fmt.Errorf("webchat store: delete user reactions: %w", err)
	}
	total += deletedRx

	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("webchat store: delete message reactions for user commit: %w", err)
	}
	return total, nil
}

func (s *PgWebChatStore) DeleteMessageReactionsOfProject(ctx context.Context, projectID string) (int64, error) {
	if projectID == "" {
		return 0, fmt.Errorf("webchat store: delete message reactions for project: %w", store.ErrInvalidInput)
	}
	// Probe optional Ent tables before starting the transaction (INVARIANT U-TX-1).
	hasMessages, err := s.tableExists(ctx, "messages")
	if err != nil {
		return 0, fmt.Errorf("webchat store: check messages table: %w", err)
	}
	var messagesTable string
	if hasMessages {
		messagesTable, err = s.table(ctx, "messages")
		if err != nil {
			return 0, err
		}
	}

	subquery := `SELECT message_id FROM webchat_message_reaction WHERE project_id = $1`
	if hasMessages {
		subquery += `
UNION
SELECT id::text FROM ` + messagesTable + ` WHERE project_id = ` + pgUUIDText("$1::text")
	}

	tx, err := txdiag.BeginTx(ctx, s.db, nil)
	if err != nil {
		return 0, fmt.Errorf("webchat store: delete message reactions for project begin tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	var total int64
	if err := execReactionDeleteCount(ctx, tx, &total, "project rev",
		`WITH target_ids(message_id) AS (`+subquery+`)
DELETE FROM webchat_message_reaction_rev WHERE message_id IN (SELECT message_id FROM target_ids)`, projectID); err != nil {
		return 0, err
	}
	if err := execReactionDeleteCount(ctx, tx, &total, "project events",
		`WITH target_ids(message_id) AS (`+subquery+`)
DELETE FROM webchat_reaction_event
 WHERE message_id IN (SELECT message_id FROM target_ids)
    OR target_message_id IN (SELECT message_id FROM target_ids)`, projectID); err != nil {
		return 0, err
	}
	if err := execReactionDeleteCount(ctx, tx, &total, "project recipients",
		`WITH target_ids(message_id) AS (`+subquery+`)
DELETE FROM webchat_message_recipient WHERE message_id IN (SELECT message_id FROM target_ids)`, projectID); err != nil {
		return 0, err
	}
	if err := execReactionDeleteCount(ctx, tx, &total, "project reactions",
		`DELETE FROM webchat_message_reaction WHERE project_id = $1`, projectID); err != nil {
		return 0, err
	}

	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("webchat store: delete message reactions for project commit: %w", err)
	}
	return total, nil
}

func (s *PgWebChatStore) RecordMessageRecipients(ctx context.Context, messageID string, recipients []MessageRecipient) error {
	if messageID == "" || len(recipients) == 0 {
		return nil
	}
	const q = `INSERT INTO webchat_message_recipient (message_id, agent_id, via) VALUES ($1, $2, $3) ON CONFLICT (message_id, agent_id) DO NOTHING`
	for _, r := range recipients {
		if r.AgentID == "" {
			continue
		}
		via := r.Via
		if via == "" {
			via = "primary"
		}
		if _, err := s.db.ExecContext(ctx, q, messageID, r.AgentID, via); err != nil {
			return fmt.Errorf("webchat store: record message recipient: %w", err)
		}
	}
	return nil
}

func (s *PgWebChatStore) ListMessageRecipients(ctx context.Context, messageID string) ([]MessageRecipient, error) {
	if messageID == "" {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT message_id, agent_id, via
  FROM webchat_message_recipient
 WHERE message_id = $1
 ORDER BY agent_id ASC`, messageID)
	if err != nil {
		return nil, fmt.Errorf("webchat store: list message recipients: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []MessageRecipient
	for rows.Next() {
		var r MessageRecipient
		if err := rows.Scan(&r.MessageID, &r.AgentID, &r.Via); err != nil {
			return nil, fmt.Errorf("webchat store: scan message recipient: %w", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("webchat store: list message recipients rows: %w", err)
	}
	return out, nil
}
