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

// Native chat emoji reactions storage (ptone/scion#1039, design §3.3 & §3.9).
//
// DDL for all four additive tables (webchat_message_reaction,
// webchat_message_reaction_rev, webchat_reaction_event, and
// webchat_message_recipient) lives here and in its Postgres twin
// (webchat_reaction_store_postgres.go). Atomic reaction writes run in
// pkg/store/entadapter/reaction_store.go so they share one Ent transaction
// with conversation_seq allocation; read helpers live here.

const (
	messageReactionTablesMigration = "webchat_message_reactions_v1"

	// ReactionSummaryActorCap is the maximum number of actors included per
	// emoji in summary views (ListMessageReactions); GetMessageReactionDetail
	// returns all actors.
	ReactionSummaryActorCap = store.ReactionSummaryActorCap

	// reactionQueryChunkSize keeps IN-list parameter counts well below SQLite's
	// default bind limit.
	reactionQueryChunkSize = 200
)

// ReactionEventRecord is one row from webchat_reaction_event.
type ReactionEventRecord struct {
	MessageID       string
	EventID         string
	TargetMessageID string
	Emoji           string
	Op              string
	ActorKind       string
	ActorID         string
	Source          string
}

// MessageRecipient is one row from webchat_message_recipient, recording an
// agent that a native-conversation message was routed to (design §3.9).
type MessageRecipient struct {
	MessageID string
	AgentID   string
	Via       string // "primary" | "mention" | "default-agent" | "direct"
}

// MessageReactionStore reads reaction state and reaction event metadata, and
// records/reads message routing recipients for reaction push scoping.
// Both webchat store dialects implement it; obtain it with
// MessageReactionStoreFrom.
type MessageReactionStore interface {
	// ListMessageReactions batch-loads reaction summaries (capped at
	// ReactionSummaryActorCap actors per emoji) for messageIDs. When viewerKind
	// and viewerID are non-empty, Mine is set across all actors before applying
	// the display cap. Messages with at least one current reaction, or with a
	// webchat_message_reaction_rev row (e.g. after all reactions were removed),
	// appear in the returned map; never-reacted messages are omitted.
	ListMessageReactions(ctx context.Context, messageIDs []string, viewerKind, viewerID string) (map[string]store.MessageReactions, error)

	// GetMessageReactionDetail loads the full uncapped reaction breakdown and
	// current rev for one message.
	GetMessageReactionDetail(ctx context.Context, messageID, viewerKind, viewerID string) (store.MessageReactions, error)

	// ListReactionEvents batch-loads webchat_reaction_event rows keyed by the
	// reaction history/notice message_id.
	ListReactionEvents(ctx context.Context, rowIDs []string) (map[string]ReactionEventRecord, error)

	// DeleteMessageReactionsOfConversation deletes reaction state, rev,
	// reaction-event, and message-recipient rows belonging to conversationKey
	// (a topic ID or DM key).
	DeleteMessageReactionsOfConversation(ctx context.Context, conversationKey string) (int64, error)

	// DeleteMessageReactionsOfUser deletes current reaction rows authored by
	// userID (actor_kind = 'user' only) and bumps rev on affected messages.
	// Reaction event rows follow the lifetime of their history messages and
	// are preserved so surviving history rows retain their enrichment.
	DeleteMessageReactionsOfUser(ctx context.Context, userID string) (int64, error)

	// DeleteMessageReactionsOfProject deletes reaction state, rev,
	// reaction-event, and message-recipient rows stored under projectID.
	DeleteMessageReactionsOfProject(ctx context.Context, projectID string) (int64, error)
	// RecordMessageRecipients inserts one webchat_message_recipient row per
	// recipient (ON CONFLICT DO NOTHING), keyed by the conversation-visible
	// primary messageID.
	RecordMessageRecipients(ctx context.Context, messageID string, recipients []MessageRecipient) error

	// ListMessageRecipients returns all recorded agent recipients for messageID.
	ListMessageRecipients(ctx context.Context, messageID string) ([]MessageRecipient, error)
}

// MessageReactionStoreFrom returns the reaction store behind a webchat store,
// or nil when wcs does not implement it.
func MessageReactionStoreFrom(wcs WebChatStore) MessageReactionStore {
	if rs, ok := wcs.(MessageReactionStore); ok {
		return rs
	}
	return nil
}

// ---------------------------------------------------------------------------
// SQLite timestamp helper
// ---------------------------------------------------------------------------

func parseSQLiteReactionTime(s string) (time.Time, error) {
	if t, err := time.Parse(sqliteStarTimeLayout, s); err == nil {
		return t.UTC(), nil
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UTC().Truncate(StarTimePrecision), nil
	}
	return time.Time{}, fmt.Errorf("webchat store: parse reacted_at %q", s)
}

// ---------------------------------------------------------------------------
// SQLite DDL & implementation
// ---------------------------------------------------------------------------

const sqliteMessageReactionDDL = `
CREATE TABLE IF NOT EXISTS webchat_message_reaction (
    message_id       TEXT NOT NULL,
    emoji            TEXT NOT NULL,
    actor_kind       TEXT NOT NULL,
    actor_id         TEXT NOT NULL,
    actor_ref        TEXT NOT NULL,
    conversation_key TEXT NOT NULL,
    conversation_id  TEXT NOT NULL,
    project_id       TEXT,
    reacted_at       TEXT NOT NULL,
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
func (s *SqliteWebChatStore) initMessageReactions() error {
	if _, err := s.db.Exec(sqliteMessageReactionDDL); err != nil {
		return fmt.Errorf("webchat store: create message reaction tables: %w", err)
	}
	for _, stmt := range []string{
		`ALTER TABLE webchat_message_reaction ADD COLUMN source TEXT`,
		`ALTER TABLE webchat_reaction_event ADD COLUMN source TEXT`,
	} {
		if _, err := s.db.Exec(stmt); err != nil && !strings.Contains(err.Error(), "duplicate column") {
			return fmt.Errorf("webchat store: add reaction source column: %w", err)
		}
	}
	const query = `INSERT INTO webchat_migrations (name, completed_at) VALUES (?, ?) ON CONFLICT (name) DO NOTHING`
	if _, err := s.db.Exec(query, messageReactionTablesMigration, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		return fmt.Errorf("webchat store: record message reaction migration: %w", err)
	}
	return nil
}

func (s *SqliteWebChatStore) ListMessageReactions(ctx context.Context, messageIDs []string, viewerKind, viewerID string) (map[string]store.MessageReactions, error) {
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
		ph := strings.Repeat("?,", len(chunk))
		ph = ph[:len(ph)-1]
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
			var rawTime string
			if err := rows.Scan(&r.MessageID, &r.Emoji, &r.ActorKind, &r.ActorID, &r.ActorRef, &rawTime, &r.Source); err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("webchat store: scan message reaction: %w", err)
			}
			t, err := parseSQLiteReactionTime(rawTime)
			if err != nil {
				_ = rows.Close()
				return nil, err
			}
			r.ReactedAt = t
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

func (s *SqliteWebChatStore) GetMessageReactionDetail(ctx context.Context, messageID, viewerKind, viewerID string) (store.MessageReactions, error) {
	if messageID == "" {
		return store.MessageReactions{Items: []store.ReactionSummary{}}, nil
	}
	// Read rev before reaction rows so items are always at least as new as rev.
	var rev int64
	if err := s.db.QueryRowContext(ctx, `SELECT rev FROM webchat_message_reaction_rev WHERE message_id = ?`, messageID).Scan(&rev); err != nil && err != sql.ErrNoRows {
		return store.MessageReactions{}, fmt.Errorf("webchat store: get message reaction rev: %w", err)
	}
	if s.beforeReactionRowsRead != nil {
		s.beforeReactionRowsRead()
	}

	rows, err := s.db.QueryContext(ctx, `
SELECT message_id, emoji, actor_kind, actor_id, actor_ref, reacted_at, COALESCE(source, '')
  FROM webchat_message_reaction
 WHERE message_id = ?
 ORDER BY reacted_at ASC, emoji ASC, actor_kind ASC, actor_id ASC`, messageID)
	if err != nil {
		return store.MessageReactions{}, fmt.Errorf("webchat store: get message reaction detail: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var raw []store.ReactionRow
	for rows.Next() {
		var r store.ReactionRow
		var rawTime string
		if err := rows.Scan(&r.MessageID, &r.Emoji, &r.ActorKind, &r.ActorID, &r.ActorRef, &rawTime, &r.Source); err != nil {
			return store.MessageReactions{}, fmt.Errorf("webchat store: scan message reaction detail: %w", err)
		}
		t, err := parseSQLiteReactionTime(rawTime)
		if err != nil {
			return store.MessageReactions{}, err
		}
		r.ReactedAt = t
		raw = append(raw, r)
	}
	if err := rows.Err(); err != nil {
		return store.MessageReactions{}, fmt.Errorf("webchat store: get message reaction detail rows: %w", err)
	}

	return store.BuildReactionSummary(messageID, raw, rev, 0, viewerKind, viewerID, ReactionEmojiName), nil
}

func (s *SqliteWebChatStore) ListReactionEvents(ctx context.Context, rowIDs []string) (map[string]ReactionEventRecord, error) {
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
		ph := strings.Repeat("?,", len(chunk))
		ph = ph[:len(ph)-1]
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

func (s *SqliteWebChatStore) DeleteMessageReactionsOfConversation(ctx context.Context, conversationKey string) (int64, error) {
	if conversationKey == "" {
		return 0, fmt.Errorf("webchat store: delete message reactions for conversation: %w", store.ErrInvalidInput)
	}
	// Probe optional Ent tables before starting the transaction (INVARIANT U-TX-1).
	hasMessages := s.hasTable("messages")
	hasConv := s.hasConversationsTable()

	subquery := `SELECT message_id FROM webchat_message_reaction WHERE conversation_key = ?`
	subArgs := []any{conversationKey}
	if hasMessages {
		subquery += `
UNION
SELECT id FROM messages
 WHERE conversation_id IN (
        SELECT conversation_id FROM webchat_topic
         WHERE id = ? AND conversation_id IS NOT NULL AND conversation_id != ''
    )
    OR conversation_id IN (
        SELECT DISTINCT conversation_id FROM webchat_message_reaction
         WHERE conversation_key = ? AND conversation_id != ''
    )`
		subArgs = append(subArgs, conversationKey, conversationKey)
		if hasConv {
			subquery += `
    OR conversation_id IN (
        SELECT id FROM conversations WHERE external_ref = ?
    )`
			subArgs = append(subArgs, conversationKey)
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
DELETE FROM webchat_message_reaction_rev WHERE message_id IN (SELECT message_id FROM target_ids)`, subArgs...); err != nil {
		return 0, err
	}
	if err := execReactionDeleteCount(ctx, tx, &total, "conversation events",
		`WITH target_ids(message_id) AS (`+subquery+`)
DELETE FROM webchat_reaction_event
 WHERE message_id IN (SELECT message_id FROM target_ids)
    OR target_message_id IN (SELECT message_id FROM target_ids)`, subArgs...); err != nil {
		return 0, err
	}
	if err := execReactionDeleteCount(ctx, tx, &total, "conversation recipients",
		`WITH target_ids(message_id) AS (`+subquery+`)
DELETE FROM webchat_message_recipient WHERE message_id IN (SELECT message_id FROM target_ids)`, subArgs...); err != nil {
		return 0, err
	}
	if err := execReactionDeleteCount(ctx, tx, &total, "conversation reactions",
		`DELETE FROM webchat_message_reaction WHERE conversation_key = ?`, conversationKey); err != nil {
		return 0, err
	}

	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("webchat store: delete message reactions for conversation commit: %w", err)
	}
	return total, nil
}

func (s *SqliteWebChatStore) DeleteMessageReactionsOfUser(ctx context.Context, userID string) (int64, error) {
	if userID == "" {
		return 0, fmt.Errorf("webchat store: delete message reactions for user: %w", store.ErrInvalidInput)
	}

	tx, err := txdiag.BeginTx(ctx, s.db, nil)
	if err != nil {
		return 0, fmt.Errorf("webchat store: delete message reactions for user begin tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	// Write-first: DELETE ... RETURNING acquires SQLite's write lock as the
	// first statement of the transaction, avoiding a deferred read-to-write
	// upgrade that would fail immediately with SQLITE_BUSY_SNAPSHOT under WAL
	// when another connection commits in between.
	rows, err := tx.QueryContext(ctx,
		`DELETE FROM webchat_message_reaction WHERE actor_kind = 'user' AND actor_id = ? RETURNING message_id`, userID)
	if err != nil {
		return 0, fmt.Errorf("webchat store: delete user reactions: %w", err)
	}
	var total int64
	seen := make(map[string]struct{})
	var affected []string
	for rows.Next() {
		var mid string
		if err := rows.Scan(&mid); err != nil {
			_ = rows.Close()
			return 0, fmt.Errorf("webchat store: scan deleted user reaction message_id: %w", err)
		}
		total++
		if _, ok := seen[mid]; !ok {
			seen[mid] = struct{}{}
			affected = append(affected, mid)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, fmt.Errorf("webchat store: delete user reactions rows: %w", err)
	}
	if err := rows.Close(); err != nil {
		return 0, fmt.Errorf("webchat store: close deleted user reactions rows: %w", err)
	}

	for _, mid := range affected {
		if _, err := tx.ExecContext(ctx, `
INSERT INTO webchat_message_reaction_rev (message_id, rev) VALUES (?, 1)
ON CONFLICT (message_id) DO UPDATE SET rev = webchat_message_reaction_rev.rev + 1`, mid); err != nil {
			return 0, fmt.Errorf("webchat store: bump reaction rev on user delete: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("webchat store: delete message reactions for user commit: %w", err)
	}
	return total, nil
}

func (s *SqliteWebChatStore) DeleteMessageReactionsOfProject(ctx context.Context, projectID string) (int64, error) {
	if projectID == "" {
		return 0, fmt.Errorf("webchat store: delete message reactions for project: %w", store.ErrInvalidInput)
	}
	// Probe optional Ent tables before starting the transaction (INVARIANT U-TX-1).
	hasMessages := s.hasTable("messages")

	subquery := `SELECT message_id FROM webchat_message_reaction WHERE project_id = ?`
	subArgs := []any{projectID}
	if hasMessages {
		subquery += `
UNION
SELECT id FROM messages WHERE project_id = ?`
		subArgs = append(subArgs, projectID)
	}

	tx, err := txdiag.BeginTx(ctx, s.db, nil)
	if err != nil {
		return 0, fmt.Errorf("webchat store: delete message reactions for project begin tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	var total int64
	if err := execReactionDeleteCount(ctx, tx, &total, "project rev",
		`WITH target_ids(message_id) AS (`+subquery+`)
DELETE FROM webchat_message_reaction_rev WHERE message_id IN (SELECT message_id FROM target_ids)`, subArgs...); err != nil {
		return 0, err
	}
	if err := execReactionDeleteCount(ctx, tx, &total, "project events",
		`WITH target_ids(message_id) AS (`+subquery+`)
DELETE FROM webchat_reaction_event
 WHERE message_id IN (SELECT message_id FROM target_ids)
    OR target_message_id IN (SELECT message_id FROM target_ids)`, subArgs...); err != nil {
		return 0, err
	}
	if err := execReactionDeleteCount(ctx, tx, &total, "project recipients",
		`WITH target_ids(message_id) AS (`+subquery+`)
DELETE FROM webchat_message_recipient WHERE message_id IN (SELECT message_id FROM target_ids)`, subArgs...); err != nil {
		return 0, err
	}
	if err := execReactionDeleteCount(ctx, tx, &total, "project reactions",
		`DELETE FROM webchat_message_reaction WHERE project_id = ?`, projectID); err != nil {
		return 0, err
	}

	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("webchat store: delete message reactions for project commit: %w", err)
	}
	return total, nil
}

func execReactionDeleteCount(ctx context.Context, tx *sql.Tx, total *int64, what, query string, args ...any) error {
	res, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("webchat store: delete %s: %w", what, err)
	}
	if n, err := res.RowsAffected(); err == nil {
		*total += n
	}
	return nil
}

func (s *SqliteWebChatStore) RecordMessageRecipients(ctx context.Context, messageID string, recipients []MessageRecipient) error {
	if messageID == "" || len(recipients) == 0 {
		return nil
	}
	const q = `INSERT INTO webchat_message_recipient (message_id, agent_id, via) VALUES (?, ?, ?) ON CONFLICT (message_id, agent_id) DO NOTHING`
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

func (s *SqliteWebChatStore) ListMessageRecipients(ctx context.Context, messageID string) ([]MessageRecipient, error) {
	if messageID == "" {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT message_id, agent_id, via
  FROM webchat_message_recipient
 WHERE message_id = ?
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
