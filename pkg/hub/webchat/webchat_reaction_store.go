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
	"sort"
	"strings"
	"time"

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
	ReactionSummaryActorCap = 10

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
}

// MessageReactionStore reads reaction state and reaction event metadata.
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
// Shared summary assembly
// ---------------------------------------------------------------------------

type rawReactionRow struct {
	MessageID string
	Emoji     string
	ActorKind string
	ActorID   string
	ActorRef  string
	ReactedAt time.Time
}

// buildReactionSummaries groups raw reaction rows by message and emoji,
// ordering emoji groups by their earliest reacted_at (tie-broken by glyph)
// and actors within each group by reacted_at ascending. If actorCap > 0, each
// group's Actors slice is capped at actorCap while Count remains the total.
func buildReactionSummaries(rows []rawReactionRow, revs map[string]int64, actorCap int, viewerKind, viewerID string) map[string]store.MessageReactions {
	type emojiBucket struct {
		emoji   string
		firstAt time.Time
		mine    bool
		actors  []store.ReactionActorView
	}
	byMsg := make(map[string]map[string]*emojiBucket)
	for _, r := range rows {
		m := byMsg[r.MessageID]
		if m == nil {
			m = make(map[string]*emojiBucket)
			byMsg[r.MessageID] = m
		}
		b := m[r.Emoji]
		if b == nil {
			b = &emojiBucket{
				emoji:   r.Emoji,
				firstAt: r.ReactedAt,
			}
			m[r.Emoji] = b
		} else if r.ReactedAt.Before(b.firstAt) {
			b.firstAt = r.ReactedAt
		}
		if viewerKind != "" && viewerID != "" && r.ActorKind == viewerKind && r.ActorID == viewerID {
			b.mine = true
		}
		b.actors = append(b.actors, store.ReactionActorView{
			Kind:      r.ActorKind,
			ID:        r.ActorID,
			Name:      r.ActorRef,
			ReactedAt: r.ReactedAt,
		})
	}

	out := make(map[string]store.MessageReactions, len(byMsg))
	for msgID, buckets := range byMsg {
		ordered := make([]*emojiBucket, 0, len(buckets))
		for _, b := range buckets {
			sort.Slice(b.actors, func(i, j int) bool {
				if !b.actors[i].ReactedAt.Equal(b.actors[j].ReactedAt) {
					return b.actors[i].ReactedAt.Before(b.actors[j].ReactedAt)
				}
				if b.actors[i].Kind != b.actors[j].Kind {
					return b.actors[i].Kind < b.actors[j].Kind
				}
				return b.actors[i].ID < b.actors[j].ID
			})
			ordered = append(ordered, b)
		}
		sort.Slice(ordered, func(i, j int) bool {
			if !ordered[i].firstAt.Equal(ordered[j].firstAt) {
				return ordered[i].firstAt.Before(ordered[j].firstAt)
			}
			return ordered[i].emoji < ordered[j].emoji
		})

		items := make([]store.ReactionSummary, 0, len(ordered))
		for _, b := range ordered {
			total := len(b.actors)
			actors := b.actors
			if actorCap > 0 && len(actors) > actorCap {
				actors = actors[:actorCap]
			}
			items = append(items, store.ReactionSummary{
				Emoji:  b.emoji,
				Name:   ReactionEmojiName(b.emoji),
				Count:  total,
				Mine:   b.mine,
				Actors: actors,
			})
		}
		out[msgID] = store.MessageReactions{
			Rev:   revs[msgID],
			Items: items,
		}
	}
	// Include any requested message that has a reaction rev row even when all
	// reactions have since been removed, so clients holding a stale lower rev
	// can converge to an empty list without dropping never-reacted omitempty.
	for msgID, rev := range revs {
		if _, exists := out[msgID]; !exists {
			out[msgID] = store.MessageReactions{
				Rev:   rev,
				Items: []store.ReactionSummary{},
			}
		}
	}
	return out
}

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
    actor_id          TEXT NOT NULL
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
	var allRows []rawReactionRow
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
SELECT message_id, emoji, actor_kind, actor_id, actor_ref, reacted_at
  FROM webchat_message_reaction
 WHERE message_id IN (`+ph+`)
 ORDER BY reacted_at ASC, emoji ASC, actor_kind ASC, actor_id ASC`, args...)
		if err != nil {
			return nil, fmt.Errorf("webchat store: list message reactions: %w", err)
		}
		for rows.Next() {
			var r rawReactionRow
			var rawTime string
			if err := rows.Scan(&r.MessageID, &r.Emoji, &r.ActorKind, &r.ActorID, &r.ActorRef, &rawTime); err != nil {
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

	return buildReactionSummaries(allRows, revs, ReactionSummaryActorCap, viewerKind, viewerID), nil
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
SELECT message_id, emoji, actor_kind, actor_id, actor_ref, reacted_at
  FROM webchat_message_reaction
 WHERE message_id = ?
 ORDER BY reacted_at ASC, emoji ASC, actor_kind ASC, actor_id ASC`, messageID)
	if err != nil {
		return store.MessageReactions{}, fmt.Errorf("webchat store: get message reaction detail: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var raw []rawReactionRow
	for rows.Next() {
		var r rawReactionRow
		var rawTime string
		if err := rows.Scan(&r.MessageID, &r.Emoji, &r.ActorKind, &r.ActorID, &r.ActorRef, &rawTime); err != nil {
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

	summaries := buildReactionSummaries(raw, map[string]int64{messageID: rev}, 0, viewerKind, viewerID)
	if res, ok := summaries[messageID]; ok {
		return res, nil
	}
	return store.MessageReactions{Rev: rev, Items: []store.ReactionSummary{}}, nil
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
SELECT message_id, event_id, target_message_id, emoji, op, actor_kind, actor_id
  FROM webchat_reaction_event
 WHERE message_id IN (`+ph+`)`, args...)
		if err != nil {
			return nil, fmt.Errorf("webchat store: list reaction events: %w", err)
		}
		for rows.Next() {
			var rec ReactionEventRecord
			if err := rows.Scan(&rec.MessageID, &rec.EventID, &rec.TargetMessageID, &rec.Emoji, &rec.Op, &rec.ActorKind, &rec.ActorID); err != nil {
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
 WHERE thread_id = ?
    OR conversation_id IN (
        SELECT conversation_id FROM webchat_topic
         WHERE id = ? AND conversation_id IS NOT NULL AND conversation_id != ''
    )
    OR conversation_id IN (
        SELECT DISTINCT conversation_id FROM webchat_message_reaction
         WHERE conversation_key = ? AND conversation_id != ''
    )`
		subArgs = append(subArgs, conversationKey, conversationKey, conversationKey)
		if hasConv {
			subquery += `
    OR conversation_id IN (
        SELECT id FROM conversations WHERE external_ref = ?
    )`
			subArgs = append(subArgs, conversationKey)
		}
	}

	tx, err := s.db.BeginTx(ctx, nil)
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

	tx, err := s.db.BeginTx(ctx, nil)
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

	tx, err := s.db.BeginTx(ctx, nil)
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
