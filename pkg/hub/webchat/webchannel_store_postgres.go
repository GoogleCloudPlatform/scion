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
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/messaging"
	"github.com/GoogleCloudPlatform/scion/pkg/observability/txdiag"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// PgWebChatStore implements WebChatStore for Postgres.
// Uses $N placeholders and Postgres-appropriate DDL types (TIMESTAMPTZ, BOOLEAN).
// This mirrors the Discord store split
// (extras/scion-discord/internal/discord/store_postgres.go).
type PgWebChatStore struct {
	db *sql.DB

	// schemaMu guards schema. schema is the connection's current_schema(),
	// resolved once (by Init, or lazily by the first statement that needs
	// it) and then reused; "" means not resolved yet.
	schemaMu sync.Mutex
	schema   string

	// hasConversations caches whether the Ent conversations table exists.
	// Sticky once true so hot-path reads (GetTopic, ListTopics) avoid a
	// catalog query per call.
	hasConversations atomic.Bool
	// beforeReactionRowsRead is a test-only hook invoked between reading
	// webchat_message_reaction_rev and reading webchat_message_reaction.
	beforeReactionRowsRead func()
	// hasConvArchivedAt caches whether conversations.archived_at exists
	// (an isolated test or pre-migration schema may have conversations
	// without archived_at).
	hasConvArchivedAt atomic.Bool
}

func (s *PgWebChatStore) hasConversationsTable(ctx context.Context) (bool, error) {
	if s.hasConversations.Load() {
		return true, nil
	}
	exists, err := s.tableExists(ctx, "conversations")
	if err != nil {
		return false, err
	}
	if exists {
		s.hasConversations.Store(true)
	}
	return exists, nil
}

func (s *PgWebChatStore) hasConversationArchivedAt(ctx context.Context) (bool, error) {
	if s.hasConvArchivedAt.Load() {
		return true, nil
	}
	exists, err := s.columnExists(ctx, "conversations", "archived_at")
	if err != nil {
		return false, err
	}
	if exists {
		s.hasConvArchivedAt.Store(true)
	}
	return exists, nil
}

// pgCurrentSchemaQuery returns the schema unqualified CREATE statements use:
// the first existing schema on the connection's search_path, or NULL if
// none exists.
const pgCurrentSchemaQuery = `SELECT current_schema()`

// currentSchema returns the store's resolved current schema, resolving and
// caching it on first use. A NULL current_schema() (no schema on the
// search_path exists) is an error: the store would have nowhere consistent
// to read or write.
func (s *PgWebChatStore) currentSchema(ctx context.Context) (string, error) {
	s.schemaMu.Lock()
	defer s.schemaMu.Unlock()
	if s.schema != "" {
		return s.schema, nil
	}
	var schema sql.NullString
	if err := s.db.QueryRowContext(ctx, pgCurrentSchemaQuery).Scan(&schema); err != nil {
		return "", fmt.Errorf("webchat store: resolve current schema: %w", err)
	}
	if !schema.Valid || schema.String == "" {
		return "", errors.New("webchat store: resolve current schema: current_schema() is NULL (no schema on search_path exists)")
	}
	s.schema = schema.String
	return s.schema, nil
}

// table returns name qualified with the store's current schema and quoted
// for use in SQL, for example "hub"."messages".
//
// Only tables the store does not create itself go through here: messages
// and conversations are created by the Ent migration, so with a search_path
// such as "own,other" they may be missing from the current schema while a
// same-named table exists in a later schema. An unqualified statement would
// then silently resolve to the other schema's table, while the existence
// check (which is limited to the current schema) reports the table absent.
// The webchat_* tables do not need qualifying: Init creates them with
// unqualified CREATE TABLE IF NOT EXISTS, which always creates in
// current_schema(), and unqualified names then resolve there first.
func (s *PgWebChatStore) table(ctx context.Context, name string) (string, error) {
	schema, err := s.currentSchema(ctx)
	if err != nil {
		return "", err
	}
	return pgx.Identifier{schema, name}.Sanitize(), nil
}

// Init creates the webchat_* tables using Postgres DDL conventions,
// then runs any pending idempotent migrations.
func (s *PgWebChatStore) Init() error {
	const ddl = `
CREATE TABLE IF NOT EXISTS webchat_thread (
    user_id TEXT NOT NULL,
    project_id TEXT NOT NULL,
    agent_id TEXT NOT NULL,
    last_message_id TEXT,
    last_activity_at TIMESTAMPTZ,
    last_read_at TIMESTAMPTZ,
    PRIMARY KEY (user_id, project_id, agent_id)
);

CREATE TABLE IF NOT EXISTS webchat_conversation_context (
    user_id TEXT NOT NULL,
    project_id TEXT NOT NULL,
    agent_id TEXT NOT NULL,
    last_channel TEXT,
    last_message_at TIMESTAMPTZ,
    PRIMARY KEY (user_id, project_id, agent_id)
);

CREATE TABLE IF NOT EXISTS webchat_thread_prefs (
    user_id TEXT NOT NULL,
    project_id TEXT NOT NULL,
    agent_id TEXT NOT NULL,
    visibility_mode TEXT DEFAULT 'conversation',
    show_state_changes BOOLEAN DEFAULT FALSE,
    show_agent_to_agent BOOLEAN DEFAULT FALSE,
    muted BOOLEAN DEFAULT FALSE,
    PRIMARY KEY (user_id, project_id, agent_id)
);

-- Wave-2 tables

CREATE TABLE IF NOT EXISTS webchat_topic (
    id            TEXT PRIMARY KEY,
    project_id    TEXT NOT NULL,
    name          TEXT NOT NULL,
    is_general    BOOLEAN NOT NULL DEFAULT FALSE,
    default_agent TEXT,
    conversation_id TEXT,
    created_by    TEXT NOT NULL,
    created_at    TIMESTAMPTZ NOT NULL,
    last_message_id TEXT,
    last_activity_at TIMESTAMPTZ,
    deleted_at    TIMESTAMPTZ
);

CREATE INDEX IF NOT EXISTS idx_webchat_topic_project_activity
    ON webchat_topic (project_id, deleted_at, last_activity_at);

-- Soft-deleted topics, for the chat retention grace purge.
CREATE INDEX IF NOT EXISTS idx_webchat_topic_deleted
    ON webchat_topic (deleted_at) WHERE deleted_at IS NOT NULL;

CREATE TABLE IF NOT EXISTS webchat_read_state (
    user_id          TEXT NOT NULL,
    conversation_key TEXT NOT NULL,
    last_read_message_id TEXT,
    last_read_at     TIMESTAMPTZ,
    pinned           BOOLEAN NOT NULL DEFAULT FALSE,
    muted            BOOLEAN NOT NULL DEFAULT FALSE,
    PRIMARY KEY (user_id, conversation_key)
);

CREATE TABLE IF NOT EXISTS webchat_user_prefs (
    user_id         TEXT PRIMARY KEY,
    space_sort_mode TEXT NOT NULL DEFAULT 'activity',
    space_order     TEXT,
    thread_sort_mode TEXT NOT NULL DEFAULT 'activity',
    thread_order    TEXT,
    thread_groups   TEXT,
    thread_groups_migrated_at TIMESTAMPTZ
);

CREATE TABLE IF NOT EXISTS webchat_dm (
    conversation_key TEXT NOT NULL,
    participant_id   TEXT NOT NULL,
    peer_id          TEXT NOT NULL,
    peer_kind        TEXT NOT NULL,
    last_message_id  TEXT,
    last_activity_at TIMESTAMPTZ,
    PRIMARY KEY (participant_id, conversation_key)
);

CREATE TABLE IF NOT EXISTS webchat_migrations (
    name         TEXT PRIMARY KEY,
    completed_at TIMESTAMPTZ
);

-- Wave-2 W7: attachment metadata
CREATE TABLE IF NOT EXISTS webchat_attachment (
    id          TEXT PRIMARY KEY,
    project_id  TEXT NOT NULL,
    filename    TEXT NOT NULL,
    mime_type   TEXT NOT NULL,
    size        BIGINT NOT NULL,
    uploaded_by TEXT NOT NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_webchat_attachment_project
    ON webchat_attachment (project_id);

-- Wave-2 W7: message-attachment linkage
CREATE TABLE IF NOT EXISTS webchat_message_attachment (
    message_id    TEXT NOT NULL,
    attachment_id TEXT NOT NULL,
    PRIMARY KEY (message_id, attachment_id)
);

CREATE INDEX IF NOT EXISTS idx_webchat_message_attachment_message
    ON webchat_message_attachment (message_id);

CREATE INDEX IF NOT EXISTS idx_webchat_message_attachment_attachment
    ON webchat_message_attachment (attachment_id);

-- Phase-3: message extension data (reply-to, edit, delete, chat-v2 origin)
CREATE TABLE IF NOT EXISTS webchat_message_ext (
    message_id TEXT PRIMARY KEY,
    reply_to_id TEXT,
    edited_at TIMESTAMPTZ,
    deleted_at TIMESTAMPTZ
);

-- Per-recipient mention records: one row per (message, mentioned user).
-- The primary key serves deletes by message; the (user_id,
-- conversation_key) index serves the thread list's unread-mention read.
CREATE TABLE IF NOT EXISTS webchat_mention (
    user_id          TEXT NOT NULL,
    conversation_key TEXT NOT NULL,
    message_id       TEXT NOT NULL,
    PRIMARY KEY (message_id, user_id)
);

CREATE INDEX IF NOT EXISTS idx_webchat_mention_user_conversation
    ON webchat_mention (user_id, conversation_key);

CREATE INDEX IF NOT EXISTS idx_webchat_mention_conversation
    ON webchat_mention (conversation_key);
`
	// Resolve the current schema before creating anything, so a connection
	// with no usable schema fails here and every later statement uses the
	// same schema the DDL below creates its tables in.
	if _, err := s.currentSchema(context.Background()); err != nil {
		return err
	}

	_, err := s.db.Exec(ddl)
	if err != nil {
		return fmt.Errorf("webchat store: create tables: %w", err)
	}

	// Create partial unique index for #general (one per project).
	const generalIdx = `
CREATE UNIQUE INDEX IF NOT EXISTS idx_webchat_topic_one_general
    ON webchat_topic (project_id) WHERE is_general = TRUE AND deleted_at IS NULL;
`
	if _, err := s.db.Exec(generalIdx); err != nil {
		return fmt.Errorf("webchat store: create general index: %w", err)
	}

	// Enforce case-insensitive unique topic name per project (excluding
	// soft-deleted topics). Postgres uses LOWER() for case-insensitive matching.
	const nameIdx = `
CREATE UNIQUE INDEX IF NOT EXISTS idx_webchat_topic_project_name
    ON webchat_topic (project_id, LOWER(name)) WHERE deleted_at IS NULL;
`
	if _, err := s.db.Exec(nameIdx); err != nil {
		return fmt.Errorf("webchat store: create name uniqueness index: %w", err)
	}

	// Scheduled chat messages (webchat_scheduled_store*.go).
	if err := s.initScheduledMessages(); err != nil {
		return err
	}

	// Starred messages (webchat_star_store*.go).
	if err := s.initMessageStars(); err != nil {
		return err
	}

	// Emoji reactions and message recipients (webchat_reaction_store*.go).
	if err := s.initMessageReactions(); err != nil {
		return err
	}

	// Run idempotent migrations.
	if err := s.runMigrations(); err != nil {
		return fmt.Errorf("webchat store: migrations: %w", err)
	}

	return nil
}

// TouchThread upserts the thread watermark for the given (user, project, agent) triple.
func (s *PgWebChatStore) TouchThread(ctx context.Context, userID, projectID, agentID, messageID string, activityAt time.Time) error {
	const query = `
INSERT INTO webchat_thread (user_id, project_id, agent_id, last_message_id, last_activity_at)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (user_id, project_id, agent_id)
DO UPDATE SET
    last_message_id = EXCLUDED.last_message_id,
    last_activity_at = EXCLUDED.last_activity_at
`
	_, err := s.db.ExecContext(ctx, query, userID, projectID, agentID, messageID, activityAt)
	if err != nil {
		return fmt.Errorf("webchat store: touch thread: %w", err)
	}
	return nil
}

// RecordChannel upserts the reply-affinity context for the given (user, project, agent) triple.
func (s *PgWebChatStore) RecordChannel(ctx context.Context, userID, projectID, agentID, channel string, messageAt time.Time) error {
	const query = `
INSERT INTO webchat_conversation_context (user_id, project_id, agent_id, last_channel, last_message_at)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (user_id, project_id, agent_id)
DO UPDATE SET
    last_channel = EXCLUDED.last_channel,
    last_message_at = EXCLUDED.last_message_at
`
	_, err := s.db.ExecContext(ctx, query, userID, projectID, agentID, channel, messageAt)
	if err != nil {
		return fmt.Errorf("webchat store: record channel: %w", err)
	}
	return nil
}

// GetLastChannel returns the last channel for (user, project, agent), or "" if no row exists.
func (s *PgWebChatStore) GetLastChannel(ctx context.Context, userID, projectID, agentID string) (string, error) {
	const query = `SELECT last_channel FROM webchat_conversation_context WHERE user_id = $1 AND project_id = $2 AND agent_id = $3`
	var channel sql.NullString
	err := s.db.QueryRowContext(ctx, query, userID, projectID, agentID).Scan(&channel)
	if err != nil {
		if err == sql.ErrNoRows {
			return "", nil
		}
		return "", fmt.Errorf("webchat store: get last channel: %w", err)
	}
	return channel.String, nil
}

// GetThreadPrefs returns the display preferences for the given (user, project, agent) triple.
// Returns default prefs (visibility_mode = "conversation") if no row exists.
func (s *PgWebChatStore) GetThreadPrefs(ctx context.Context, userID, projectID, agentID string) (ThreadPrefs, error) {
	const query = `SELECT visibility_mode FROM webchat_thread_prefs WHERE user_id = $1 AND project_id = $2 AND agent_id = $3`
	var mode string
	err := s.db.QueryRowContext(ctx, query, userID, projectID, agentID).Scan(&mode)
	if err != nil {
		if err == sql.ErrNoRows {
			return ThreadPrefs{VisibilityMode: "conversation"}, nil
		}
		return ThreadPrefs{}, fmt.Errorf("webchat store: get thread prefs: %w", err)
	}
	return ThreadPrefs{VisibilityMode: mode}, nil
}

// SetThreadPrefs upserts the display preferences for the given (user, project, agent) triple.
func (s *PgWebChatStore) SetThreadPrefs(ctx context.Context, userID, projectID, agentID string, prefs ThreadPrefs) error {
	const query = `
INSERT INTO webchat_thread_prefs (user_id, project_id, agent_id, visibility_mode)
VALUES ($1, $2, $3, $4)
ON CONFLICT (user_id, project_id, agent_id)
DO UPDATE SET visibility_mode = EXCLUDED.visibility_mode
`
	_, err := s.db.ExecContext(ctx, query, userID, projectID, agentID, prefs.VisibilityMode)
	if err != nil {
		return fmt.Errorf("webchat store: set thread prefs: %w", err)
	}
	return nil
}

// GetThreads returns thread watermarks for the given user and project.
func (s *PgWebChatStore) GetThreads(ctx context.Context, userID, projectID string, limit int) ([]WebChatThread, error) {
	const query = `
SELECT agent_id, COALESCE(last_message_id, ''), last_activity_at, last_read_at
  FROM webchat_thread
 WHERE user_id = $1 AND project_id = $2
 ORDER BY last_activity_at DESC
 LIMIT $3
`
	rows, err := s.db.QueryContext(ctx, query, userID, projectID, limit)
	if err != nil {
		return nil, fmt.Errorf("webchat store: get threads: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var threads []WebChatThread
	for rows.Next() {
		var t WebChatThread
		var activityAt *time.Time
		var readAt *time.Time
		if err := rows.Scan(&t.AgentID, &t.LastMessageID, &activityAt, &readAt); err != nil {
			return nil, fmt.Errorf("webchat store: scan thread: %w", err)
		}
		if activityAt != nil {
			t.LastActivityAt = *activityAt
		}
		t.LastReadAt = readAt
		threads = append(threads, t)
	}
	return threads, rows.Err()
}

// ---------------------------------------------------------------------------
// Wave-2 Topic methods (Postgres)
// ---------------------------------------------------------------------------

// CreateTopic inserts a new topic and, when ConversationID is set, atomically
// creates a linked conversations row inside the same transaction.
func (s *PgWebChatStore) CreateTopic(ctx context.Context, topic WebChatTopic) error {
	// DEF-89: Postgres migrations guarantee the conversations table exists,
	// so generate ConversationID unconditionally when empty — unlike the
	// SQLite store, which gates on hasConversationsTable() for environments
	// where the Ent-managed table may not exist yet.
	//
	// Because generation is unconditional, the legacy no-linkage INSERT
	// path that the SQLite store retains is dead code here and is removed.
	// The SQLite store keeps it because hasConversationsTable() can return
	// false; on Postgres, Init() migrations guarantee the table, so there
	// is no runtime state where the fallback is reachable.
	if topic.ConversationID == "" {
		topic.ConversationID = uuid.New().String()
	}

	// Creating a linked conversation requires project_id. With DEF-89
	// this now also covers the auto-generated case; previously, empty
	// ConversationID + empty ProjectID silently took the legacy path and
	// inserted a topic with no project_id. That is a tightening — the
	// handler always provides ProjectID.
	if topic.ConversationID != "" && topic.ProjectID == "" {
		return fmt.Errorf("webchat store: project_id is required for topic conversations")
	}

	// DEF-156 P1/P2: derive the canonical external_ref for this topic's
	// conversation so both backfills converge on the same key.
	extRef, extRefErr := messaging.ThreadConversationExternalRef(topic.ProjectID, topic.ID)
	if extRefErr != nil {
		return fmt.Errorf("webchat store: derive conversation key for topic %s: %w", topic.ID, extRefErr)
	}

	conversationsTable, err := s.table(ctx, "conversations")
	if err != nil {
		return err
	}

	// DEF-156 P2: look up (native, extRef) BEFORE BeginTx. If a
	// conversation already exists on this key (e.g. the message backfill
	// minted it first), link the topic to it instead of minting.
	var existingConvID string
	lookupErr := s.db.QueryRowContext(ctx,
		`SELECT id FROM `+conversationsTable+` WHERE surface = 'native' AND external_ref = $1 AND deleted_at IS NULL`,
		extRef).Scan(&existingConvID)
	if lookupErr != nil && lookupErr != sql.ErrNoRows {
		return fmt.Errorf("webchat store: lookup existing conversation for topic %s: %w", topic.ID, lookupErr)
	}
	needMint := existingConvID == ""
	if !needMint {
		topic.ConversationID = existingConvID
	}

	var defaultAgent interface{}
	if topic.DefaultAgent != "" {
		defaultAgent = topic.DefaultAgent
	}

	// Atomic dual-write: topic + conversation in one transaction.
	tx, err := txdiag.BeginTx(ctx, s.db, nil)
	if err != nil {
		return fmt.Errorf("webchat store: begin create topic tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	var convID interface{}
	if topic.ConversationID != "" {
		convID = topic.ConversationID
	}
	_, err = tx.ExecContext(ctx,
		`INSERT INTO webchat_topic (id, project_id, name, is_general, default_agent, conversation_id, created_by, created_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
		topic.ID, topic.ProjectID, topic.Name, topic.IsGeneral,
		defaultAgent, convID, topic.CreatedBy, topic.CreatedAt)
	if err != nil {
		return fmt.Errorf("webchat store: create topic: %w", err)
	}

	if needMint {
		// DEF-36: group conversations do NOT populate the participant listing index.
		// Group conversation participants are derived from project membership, not
		// from an explicit participant table. The participant table is a listing
		// index, NEVER the access authority (design doc §2.4.2.1).
		var defaultAgentID interface{}
		if topic.DefaultAgentID != "" {
			defaultAgentID = topic.DefaultAgentID
		}
		_, err = tx.ExecContext(ctx,
			`INSERT INTO `+conversationsTable+` (id, project_id, kind, surface, external_ref, parent_ref, display_name, default_agent_id, drift_state, last_activity_at, created_at)
			 VALUES ($1, $2, 'group', 'native', $3, '', $4, $5, 'active', $6, $7)`,
			topic.ConversationID, topic.ProjectID, extRef, topic.Name, defaultAgentID, topic.CreatedAt, topic.CreatedAt)
		if err != nil {
			return fmt.Errorf("webchat store: create conversation for topic: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("webchat store: commit create topic tx: %w", err)
	}
	return nil
}

// GetTopic returns a topic by ID. Returns nil if not found or soft-deleted.
func (s *PgWebChatStore) GetTopic(ctx context.Context, topicID string) (*WebChatTopic, error) {
	hasConv, err := s.hasConversationArchivedAt(ctx)
	if err != nil {
		return nil, err
	}
	if hasConv {
		conversationsTable, err := s.table(ctx, "conversations")
		if err != nil {
			return nil, err
		}
		query := `
SELECT t.id, t.project_id, t.name, t.is_general, COALESCE(t.default_agent, ''),
       COALESCE(t.conversation_id, ''),
       t.created_by, t.created_at, COALESCE(t.last_message_id, ''),
       t.last_activity_at, t.deleted_at, c.archived_at
  FROM webchat_topic t
  LEFT JOIN ` + conversationsTable + ` c ON c.id = ` + pgUUIDText("lower(t.conversation_id)") + `
 WHERE t.id = $1 AND t.deleted_at IS NULL
`
		var t WebChatTopic
		var activityAt *time.Time
		var deletedAt *time.Time
		var archivedAt *time.Time
		err = s.db.QueryRowContext(ctx, query, topicID).Scan(
			&t.ID, &t.ProjectID, &t.Name, &t.IsGeneral, &t.DefaultAgent,
			&t.ConversationID,
			&t.CreatedBy, &t.CreatedAt, &t.LastMessageID, &activityAt, &deletedAt, &archivedAt)
		if err != nil {
			if err == sql.ErrNoRows {
				return nil, nil
			}
			return nil, fmt.Errorf("webchat store: get topic: %w", err)
		}
		if activityAt != nil {
			t.LastActivityAt = *activityAt
		}
		t.DeletedAt = deletedAt
		t.ArchivedAt = archivedAt
		return &t, nil
	}

	const query = `
SELECT id, project_id, name, is_general, COALESCE(default_agent, ''),
       COALESCE(conversation_id, ''),
       created_by, created_at, COALESCE(last_message_id, ''),
       last_activity_at, deleted_at
  FROM webchat_topic
 WHERE id = $1 AND deleted_at IS NULL
`
	var t WebChatTopic
	var activityAt *time.Time
	var deletedAt *time.Time
	err = s.db.QueryRowContext(ctx, query, topicID).Scan(
		&t.ID, &t.ProjectID, &t.Name, &t.IsGeneral, &t.DefaultAgent,
		&t.ConversationID,
		&t.CreatedBy, &t.CreatedAt, &t.LastMessageID, &activityAt, &deletedAt)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, fmt.Errorf("webchat store: get topic: %w", err)
	}
	if activityAt != nil {
		t.LastActivityAt = *activityAt
	}
	t.DeletedAt = deletedAt
	return &t, nil
}

// GetTopicIncludingDeleted returns a topic by ID regardless of deletion state.
// Returns nil if not found.
func (s *PgWebChatStore) GetTopicIncludingDeleted(ctx context.Context, topicID string) (*WebChatTopic, error) {
	const query = `
SELECT id, project_id, name, is_general, COALESCE(default_agent, ''),
       COALESCE(conversation_id, ''),
       created_by, created_at, COALESCE(last_message_id, ''),
       last_activity_at, deleted_at
  FROM webchat_topic
 WHERE id = $1
`
	var t WebChatTopic
	var activityAt *time.Time
	var deletedAt *time.Time
	err := s.db.QueryRowContext(ctx, query, topicID).Scan(
		&t.ID, &t.ProjectID, &t.Name, &t.IsGeneral, &t.DefaultAgent,
		&t.ConversationID,
		&t.CreatedBy, &t.CreatedAt, &t.LastMessageID, &activityAt, &deletedAt)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, fmt.Errorf("webchat store: get topic including deleted: %w", err)
	}
	if activityAt != nil {
		t.LastActivityAt = *activityAt
	}
	t.DeletedAt = deletedAt
	return &t, nil
}

// ListTopics returns all non-deleted topics (including archived) for a project, ordered by last_activity_at DESC.
func (s *PgWebChatStore) ListTopics(ctx context.Context, projectID string) ([]WebChatTopic, error) {
	return s.ListTopicsWithFilter(ctx, projectID, store.ArchivedInclude)
}

// ListTopicsWithFilter returns non-deleted topics for a project filtered by
// their linked conversation's archived state, ordered by last_activity_at DESC.
func (s *PgWebChatStore) ListTopicsWithFilter(ctx context.Context, projectID string, archived store.ArchivedFilter) ([]WebChatTopic, error) {
	return s.listTopics(ctx, projectID, false, archived)
}

// ListTopicsIncludingDeleted returns all topics (including soft-deleted ones)
// for a project, ordered by last_activity_at DESC.
func (s *PgWebChatStore) ListTopicsIncludingDeleted(ctx context.Context, projectID string) ([]WebChatTopic, error) {
	return s.listTopics(ctx, projectID, true, store.ArchivedInclude)
}

// ListTopicsIncludingDeletedForProjects returns all topics (including
// soft-deleted ones) for the requested projects, keyed by project ID and
// ordered within each project by last_activity_at DESC. Queries are chunked
// at 500 project IDs to stay well below Postgres parameter limits.
func (s *PgWebChatStore) ListTopicsIncludingDeletedForProjects(ctx context.Context, projectIDs []string) (map[string][]WebChatTopic, error) {
	unique := dedupeNonEmptyStrings(projectIDs)
	if len(unique) == 0 {
		return nil, nil
	}
	out := make(map[string][]WebChatTopic, len(unique))
	for start := 0; start < len(unique); start += webChatTopicsBatchChunkSize {
		end := start + webChatTopicsBatchChunkSize
		if end > len(unique) {
			end = len(unique)
		}
		chunk := unique[start:end]
		placeholders := make([]string, len(chunk))
		args := make([]interface{}, len(chunk))
		for i, id := range chunk {
			placeholders[i] = fmt.Sprintf("$%d", i+1)
			args[i] = id
		}
		query := fmt.Sprintf(`
SELECT id, project_id, name, is_general, COALESCE(default_agent, ''),
       COALESCE(conversation_id, ''),
       created_by, created_at, COALESCE(last_message_id, ''),
       last_activity_at, deleted_at
  FROM webchat_topic
 WHERE project_id IN (%s)
 ORDER BY project_id, last_activity_at DESC
`, strings.Join(placeholders, ","))
		rows, err := s.db.QueryContext(ctx, query, args...)
		if err != nil {
			return nil, fmt.Errorf("webchat store: list topics including deleted for projects: %w", err)
		}
		for rows.Next() {
			var t WebChatTopic
			var activityAt *time.Time
			var deletedAt *time.Time
			if err := rows.Scan(&t.ID, &t.ProjectID, &t.Name, &t.IsGeneral, &t.DefaultAgent,
				&t.ConversationID,
				&t.CreatedBy, &t.CreatedAt, &t.LastMessageID, &activityAt, &deletedAt); err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("webchat store: scan topic: %w", err)
			}
			if activityAt != nil {
				t.LastActivityAt = *activityAt
			}
			t.DeletedAt = deletedAt
			out[t.ProjectID] = append(out[t.ProjectID], t)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("webchat store: list topics including deleted for projects rows: %w", err)
		}
		_ = rows.Close()
	}
	return out, nil
}

func (s *PgWebChatStore) listTopics(ctx context.Context, projectID string, includeDeleted bool, archived store.ArchivedFilter) ([]WebChatTopic, error) {
	hasConv, err := s.hasConversationArchivedAt(ctx)
	if err != nil {
		return nil, err
	}
	if !hasConv {
		if !includeDeleted && archived == store.ArchivedOnly {
			return nil, nil
		}
		query := `
SELECT id, project_id, name, is_general, COALESCE(default_agent, ''),
       COALESCE(conversation_id, ''),
       created_by, created_at, COALESCE(last_message_id, ''),
       last_activity_at, deleted_at
  FROM webchat_topic
 WHERE project_id = $1 AND deleted_at IS NULL
 ORDER BY last_activity_at DESC
`
		if includeDeleted {
			query = `
SELECT id, project_id, name, is_general, COALESCE(default_agent, ''),
       COALESCE(conversation_id, ''),
       created_by, created_at, COALESCE(last_message_id, ''),
       last_activity_at, deleted_at
  FROM webchat_topic
 WHERE project_id = $1
 ORDER BY last_activity_at DESC
`
		}
		rows, err := s.db.QueryContext(ctx, query, projectID)
		if err != nil {
			return nil, fmt.Errorf("webchat store: list topics: %w", err)
		}
		defer func() { _ = rows.Close() }()

		var topics []WebChatTopic
		for rows.Next() {
			var t WebChatTopic
			var activityAt *time.Time
			var deletedAt *time.Time
			if err := rows.Scan(&t.ID, &t.ProjectID, &t.Name, &t.IsGeneral, &t.DefaultAgent,
				&t.ConversationID,
				&t.CreatedBy, &t.CreatedAt, &t.LastMessageID, &activityAt, &deletedAt); err != nil {
				return nil, fmt.Errorf("webchat store: scan topic: %w", err)
			}
			if activityAt != nil {
				t.LastActivityAt = *activityAt
			}
			t.DeletedAt = deletedAt
			topics = append(topics, t)
		}
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("webchat store: list topics rows: %w", err)
		}
		return topics, nil
	}

	conversationsTable, err := s.table(ctx, "conversations")
	if err != nil {
		return nil, err
	}
	whereClause := "t.project_id = $1"
	if !includeDeleted {
		whereClause += " AND t.deleted_at IS NULL" + topicArchivedWhereClause(archived)
	}
	query := `
SELECT t.id, t.project_id, t.name, t.is_general, COALESCE(t.default_agent, ''),
       COALESCE(t.conversation_id, ''),
       t.created_by, t.created_at, COALESCE(t.last_message_id, ''),
       t.last_activity_at, t.deleted_at, c.archived_at
  FROM webchat_topic t
  LEFT JOIN ` + conversationsTable + ` c ON c.id = ` + pgUUIDText("lower(t.conversation_id)") + `
 WHERE ` + whereClause + `
 ORDER BY t.last_activity_at DESC
`
	rows, err := s.db.QueryContext(ctx, query, projectID)
	if err != nil {
		return nil, fmt.Errorf("webchat store: list topics: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var topics []WebChatTopic
	for rows.Next() {
		var t WebChatTopic
		var activityAt *time.Time
		var deletedAt *time.Time
		var archivedAt *time.Time
		if err := rows.Scan(&t.ID, &t.ProjectID, &t.Name, &t.IsGeneral, &t.DefaultAgent,
			&t.ConversationID,
			&t.CreatedBy, &t.CreatedAt, &t.LastMessageID, &activityAt, &deletedAt, &archivedAt); err != nil {
			return nil, fmt.Errorf("webchat store: scan topic: %w", err)
		}
		if activityAt != nil {
			t.LastActivityAt = *activityAt
		}
		t.DeletedAt = deletedAt
		t.ArchivedAt = archivedAt
		topics = append(topics, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("webchat store: list topics rows: %w", err)
	}

	return topics, nil
}

// ListTopicsByProjects returns all non-deleted topics (including archived) for
// several projects in one query, ordered by project_id and then last_activity_at DESC.
func (s *PgWebChatStore) ListTopicsByProjects(ctx context.Context, projectIDs []string) ([]WebChatTopic, error) {
	return s.ListTopicsByProjectsWithFilter(ctx, projectIDs, store.ArchivedInclude)
}

// ListTopicsByProjectsWithFilter returns non-deleted topics for several
// projects, filtered by their linked conversation's archived state.
func (s *PgWebChatStore) ListTopicsByProjectsWithFilter(ctx context.Context, projectIDs []string, archived store.ArchivedFilter) ([]WebChatTopic, error) {
	if len(projectIDs) == 0 {
		return nil, nil
	}
	hasConv, err := s.hasConversationArchivedAt(ctx)
	if err != nil {
		return nil, err
	}
	if !hasConv && archived == store.ArchivedOnly {
		return nil, nil
	}
	placeholders := make([]string, len(projectIDs))
	args := make([]interface{}, len(projectIDs))
	for i, id := range projectIDs {
		placeholders[i] = fmt.Sprintf("$%d", i+1)
		args[i] = id
	}
	if !hasConv {
		query := fmt.Sprintf(`
SELECT id, project_id, name, is_general, COALESCE(default_agent, ''),
       COALESCE(conversation_id, ''),
       created_by, created_at, COALESCE(last_message_id, ''),
       last_activity_at, deleted_at
  FROM webchat_topic
 WHERE project_id IN (%s) AND deleted_at IS NULL
 ORDER BY project_id, last_activity_at DESC
`, strings.Join(placeholders, ","))
		rows, err := s.db.QueryContext(ctx, query, args...)
		if err != nil {
			return nil, fmt.Errorf("webchat store: list topics by projects: %w", err)
		}
		defer func() { _ = rows.Close() }()

		var topics []WebChatTopic
		for rows.Next() {
			var t WebChatTopic
			var activityAt *time.Time
			var deletedAt *time.Time
			if err := rows.Scan(&t.ID, &t.ProjectID, &t.Name, &t.IsGeneral, &t.DefaultAgent,
				&t.ConversationID,
				&t.CreatedBy, &t.CreatedAt, &t.LastMessageID, &activityAt, &deletedAt); err != nil {
				return nil, fmt.Errorf("webchat store: scan topic: %w", err)
			}
			if activityAt != nil {
				t.LastActivityAt = *activityAt
			}
			t.DeletedAt = deletedAt
			topics = append(topics, t)
		}
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("webchat store: list topics by projects rows: %w", err)
		}
		return topics, nil
	}

	conversationsTable, err := s.table(ctx, "conversations")
	if err != nil {
		return nil, err
	}
	query := fmt.Sprintf(`
SELECT t.id, t.project_id, t.name, t.is_general, COALESCE(t.default_agent, ''),
       COALESCE(t.conversation_id, ''),
       t.created_by, t.created_at, COALESCE(t.last_message_id, ''),
       t.last_activity_at, t.deleted_at, c.archived_at
  FROM webchat_topic t
  LEFT JOIN %s c ON c.id = %s
 WHERE t.project_id IN (%s) AND t.deleted_at IS NULL%s
 ORDER BY t.project_id, t.last_activity_at DESC
`, conversationsTable, pgUUIDText("lower(t.conversation_id)"), strings.Join(placeholders, ","), topicArchivedWhereClause(archived))
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("webchat store: list topics by projects: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var topics []WebChatTopic
	for rows.Next() {
		var t WebChatTopic
		var activityAt *time.Time
		var deletedAt *time.Time
		var archivedAt *time.Time
		if err := rows.Scan(&t.ID, &t.ProjectID, &t.Name, &t.IsGeneral, &t.DefaultAgent,
			&t.ConversationID,
			&t.CreatedBy, &t.CreatedAt, &t.LastMessageID, &activityAt, &deletedAt, &archivedAt); err != nil {
			return nil, fmt.Errorf("webchat store: scan topic: %w", err)
		}
		if activityAt != nil {
			t.LastActivityAt = *activityAt
		}
		t.DeletedAt = deletedAt
		t.ArchivedAt = archivedAt
		topics = append(topics, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("webchat store: list topics by projects rows: %w", err)
	}
	return topics, nil
}

// UpdateTopic applies partial updates to a topic. The webchat_topic row is
// locked FOR UPDATE first (matching the webchat_topic -> conversations lock
// order used by DeleteTopic and archive transactions to avoid deadlocks), then
// identity fields (display_name for Name, default_agent_id for DefaultAgentID)
// are written to the authoritative conversations row and mirrored to
// webchat_topic in the same transaction.
func (s *PgWebChatStore) UpdateTopic(ctx context.Context, topicID string, updates TopicUpdate) error {
	var sets []string
	var args []interface{}
	argIdx := 1

	var convSets []string
	var convArgs []interface{}
	convIdx := 1

	if updates.Name != nil {
		sets = append(sets, fmt.Sprintf("name = $%d", argIdx))
		args = append(args, *updates.Name)
		argIdx++

		convSets = append(convSets, fmt.Sprintf("display_name = $%d", convIdx))
		convArgs = append(convArgs, *updates.Name)
		convIdx++
	}
	if updates.DefaultAgent != nil {
		sets = append(sets, fmt.Sprintf("default_agent = $%d", argIdx))
		var val interface{}
		if *updates.DefaultAgent != "" {
			val = *updates.DefaultAgent
		}
		args = append(args, val)
		argIdx++
	}
	if updates.DefaultAgentID != nil {
		var val interface{}
		if *updates.DefaultAgentID != "" {
			val = *updates.DefaultAgentID
		}
		convSets = append(convSets, fmt.Sprintf("default_agent_id = $%d", convIdx))
		convArgs = append(convArgs, val)
		convIdx++
	}
	if len(sets) == 0 && len(convSets) == 0 {
		return nil
	}

	conversationsTable, err := s.table(ctx, "conversations")
	if err != nil {
		return err
	}

	tx, err := txdiag.BeginTx(ctx, s.db, nil)
	if err != nil {
		return fmt.Errorf("webchat store: begin update topic tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	// Lock the webchat_topic row first (before touching conversations) to match
	// the webchat_topic -> conversations lock order used by DeleteTopic and
	// archive transactions, preventing lock-order inversion deadlocks.
	//
	// If the topic does not exist or is soft-deleted (including when a
	// concurrent DeleteTopic committed while we waited on the row lock),
	// SELECT ... FOR UPDATE returns sql.ErrNoRows and we no-op cleanly.
	var convID sql.NullString
	err = tx.QueryRowContext(ctx,
		`SELECT conversation_id FROM webchat_topic WHERE id = $1 AND deleted_at IS NULL FOR UPDATE`,
		topicID).Scan(&convID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return fmt.Errorf("webchat store: lock topic for update: %w", err)
	}

	if len(convSets) > 0 && convID.Valid && convID.String != "" {
		// Update authoritative conversations row, then mirror to
		// webchat_topic below in the same transaction.
		//
		// Skipping when convID is NULL/empty preserves legacy unlinked
		// topics as a no-op on conversations.
		//
		// conversations.id is a native Postgres uuid column (Ent field.UUID),
		// while webchat_topic.conversation_id is TEXT, so we cast ::uuid.
		cArgs := append(append([]interface{}{}, convArgs...), convID.String)
		convQuery := fmt.Sprintf(
			`UPDATE `+conversationsTable+` SET %s
			  WHERE id = $%d::uuid
			    AND deleted_at IS NULL`,
			strings.Join(convSets, ", "), convIdx)
		if _, err := tx.ExecContext(ctx, convQuery, cArgs...); err != nil {
			return fmt.Errorf("webchat store: update linked conversation: %w", err)
		}
	}

	if len(sets) > 0 {
		topicArgs := append(append([]interface{}{}, args...), topicID)
		query := fmt.Sprintf("UPDATE webchat_topic SET %s WHERE id = $%d AND deleted_at IS NULL",
			strings.Join(sets, ", "), argIdx)
		if _, err := tx.ExecContext(ctx, query, topicArgs...); err != nil {
			return fmt.Errorf("webchat store: update topic: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("webchat store: commit update topic tx: %w", err)
	}
	return nil
}

// DeleteTopic soft-deletes a topic and its linked conversation in the same
// transaction. Returns ErrLastThread if it is the last thread. Calling
// DeleteTopic on an already-deleted or missing topic is a no-op (returns nil).
func (s *PgWebChatStore) DeleteTopic(ctx context.Context, topicID string) error {
	err := s.DeleteTopicWithOptions(ctx, topicID, DeleteTopicOptions{})
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	return err
}

// DeleteTopicWithOptions soft-deletes a topic and its linked conversation in
// the same transaction using FOR UPDATE row locking on the project's topics.
// Returns store.ErrNotFound if the topic is missing or already deleted
// (including when deleted concurrently before acquiring the row lock).
func (s *PgWebChatStore) DeleteTopicWithOptions(ctx context.Context, topicID string, opts DeleteTopicOptions) error {
	var projectID string
	err := s.db.QueryRowContext(ctx, "SELECT project_id FROM webchat_topic WHERE id = $1 AND deleted_at IS NULL", topicID).Scan(&projectID)
	if err != nil {
		if err == sql.ErrNoRows {
			return store.ErrNotFound
		}
		return fmt.Errorf("webchat store: delete topic check: %w", err)
	}

	hasConv, err := s.hasConversationsTable(ctx)
	if err != nil {
		return err
	}
	var hasArchivedAt bool
	if opts.ArchivedAware && hasConv {
		hasArchivedAt, err = s.hasConversationArchivedAt(ctx)
		if err != nil {
			return err
		}
	}
	var conversationsTable string
	if hasConv {
		conversationsTable, err = s.table(ctx, "conversations")
		if err != nil {
			return err
		}
	}

	tx, err := txdiag.BeginTx(ctx, s.db, nil)
	if err != nil {
		return fmt.Errorf("webchat store: delete topic begin tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	// Lock all active topic rows for this project to prevent concurrent deletes.
	// We SELECT individual rows with FOR UPDATE rather than COUNT(*) because
	// PostgreSQL does not allow FOR UPDATE with aggregate functions or outer joins.
	rows, err := tx.QueryContext(ctx,
		"SELECT id FROM webchat_topic WHERE project_id = $1 AND deleted_at IS NULL FOR UPDATE",
		projectID)
	if err != nil {
		return fmt.Errorf("webchat store: delete topic lock: %w", err)
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return fmt.Errorf("webchat store: delete topic scan: %w", err)
		}
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("webchat store: delete topic rows: %w", err)
	}

	var convID sql.NullString
	var topicActivity sql.NullTime
	if err := tx.QueryRowContext(ctx,
		"SELECT conversation_id, last_activity_at FROM webchat_topic WHERE id = $1 AND deleted_at IS NULL",
		topicID).Scan(&convID, &topicActivity); err != nil {
		if err == sql.ErrNoRows {
			return store.ErrNotFound
		}
		return fmt.Errorf("webchat store: delete topic lookup: %w", err)
	}

	if opts.InactiveBefore != nil {
		var lastActivity time.Time
		var ok bool
		if hasConv && convID.Valid && convID.String != "" {
			var convActivity sql.NullTime
			if err := tx.QueryRowContext(ctx,
				`SELECT last_activity_at FROM `+conversationsTable+` WHERE id = $1::uuid AND deleted_at IS NULL`,
				convID.String).Scan(&convActivity); err == nil && convActivity.Valid {
				lastActivity = convActivity.Time
				ok = true
			}
		}
		if !ok && topicActivity.Valid {
			lastActivity = topicActivity.Time
			ok = true
		}
		if !ok || !lastActivity.Before(*opts.InactiveBefore) {
			return ErrLifecycleSkipped
		}
	}

	var otherActive int
	if hasArchivedAt {
		err = tx.QueryRowContext(ctx, `
SELECT COUNT(*)
  FROM webchat_topic t
  LEFT JOIN `+conversationsTable+` c ON c.id = `+pgUUIDText("lower(t.conversation_id)")+`
 WHERE t.project_id = $1 AND t.deleted_at IS NULL AND t.id <> $2 AND c.archived_at IS NULL
`, projectID, topicID).Scan(&otherActive)
	} else {
		err = tx.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM webchat_topic WHERE project_id = $1 AND deleted_at IS NULL AND id <> $2",
			projectID, topicID).Scan(&otherActive)
	}
	if err != nil {
		return fmt.Errorf("webchat store: delete topic count: %w", err)
	}
	if otherActive < 1 {
		return ErrLastThread
	}

	now := time.Now().UTC().Truncate(time.Microsecond)
	if hasConv && convID.Valid && convID.String != "" {
		// Soft-delete the authoritative conversations row first.
		if _, err := tx.ExecContext(ctx,
			`UPDATE `+conversationsTable+` SET deleted_at = $1
			  WHERE id = $2::uuid AND deleted_at IS NULL`,
			now, convID.String); err != nil {
			return fmt.Errorf("webchat store: delete linked conversation: %w", err)
		}
	}

	// Mirror soft-delete to webchat_topic within the same transaction.
	_, err = tx.ExecContext(ctx,
		"UPDATE webchat_topic SET deleted_at = $1 WHERE id = $2 AND deleted_at IS NULL",
		now, topicID)
	if err != nil {
		return fmt.Errorf("webchat store: delete topic: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		"DELETE FROM webchat_mention WHERE conversation_key = $1", topicID); err != nil {
		return fmt.Errorf("webchat store: delete topic mentions: %w", err)
	}

	return tx.Commit()
}

// ArchiveTopicGuarded sets (at != nil) or clears (at == nil) archived_at on
// the topic's linked conversation inside a transaction holding the project
// topic FOR UPDATE lock.
func (s *PgWebChatStore) ArchiveTopicGuarded(ctx context.Context, topicID string, at *time.Time, inactiveBefore *time.Time) error {
	hasConv, err := s.hasConversationArchivedAt(ctx)
	if err != nil {
		return err
	}
	if !hasConv {
		return ErrConversationNotLinked
	}
	conversationsTable, err := s.table(ctx, "conversations")
	if err != nil {
		return err
	}

	var projectID string
	var convID sql.NullString
	err = s.db.QueryRowContext(ctx,
		"SELECT project_id, conversation_id FROM webchat_topic WHERE id = $1 AND deleted_at IS NULL",
		topicID).Scan(&projectID, &convID)
	if err != nil {
		if err == sql.ErrNoRows {
			return store.ErrNotFound
		}
		return fmt.Errorf("webchat store: archive topic check: %w", err)
	}
	if !convID.Valid || convID.String == "" {
		return ErrConversationNotLinked
	}

	tx, err := txdiag.BeginTx(ctx, s.db, nil)
	if err != nil {
		return fmt.Errorf("webchat store: archive topic begin tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	// Lock all non-deleted topics in the project before checking active count.
	rows, err := tx.QueryContext(ctx,
		"SELECT id FROM webchat_topic WHERE project_id = $1 AND deleted_at IS NULL FOR UPDATE",
		projectID)
	if err != nil {
		return fmt.Errorf("webchat store: archive topic lock: %w", err)
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return fmt.Errorf("webchat store: archive topic scan: %w", err)
		}
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("webchat store: archive topic rows: %w", err)
	}

	if err := tx.QueryRowContext(ctx,
		"SELECT conversation_id FROM webchat_topic WHERE id = $1 AND deleted_at IS NULL",
		topicID).Scan(&convID); err != nil {
		if err == sql.ErrNoRows {
			return store.ErrNotFound
		}
		return fmt.Errorf("webchat store: archive topic lookup: %w", err)
	}
	if !convID.Valid || convID.String == "" {
		return ErrConversationNotLinked
	}

	var archivedAt sql.NullTime
	var lastActivity sql.NullTime
	if err := tx.QueryRowContext(ctx,
		`SELECT archived_at, last_activity_at FROM `+conversationsTable+` WHERE id = $1::uuid AND deleted_at IS NULL FOR UPDATE`,
		convID.String).Scan(&archivedAt, &lastActivity); err != nil {
		if err == sql.ErrNoRows {
			return store.ErrNotFound
		}
		return fmt.Errorf("webchat store: archive topic conversation lookup: %w", err)
	}

	if inactiveBefore != nil {
		if !lastActivity.Valid || !lastActivity.Time.Before(*inactiveBefore) {
			return ErrLifecycleSkipped
		}
	}

	if at != nil {
		if archivedAt.Valid {
			// Already archived — idempotent, preserve existing archived_at.
			return tx.Commit()
		}
		var otherActive int
		if err := tx.QueryRowContext(ctx, `
SELECT COUNT(*)
  FROM webchat_topic t
  LEFT JOIN `+conversationsTable+` c ON c.id = `+pgUUIDText("lower(t.conversation_id)")+`
 WHERE t.project_id = $1 AND t.deleted_at IS NULL AND t.id <> $2 AND c.archived_at IS NULL
`, projectID, topicID).Scan(&otherActive); err != nil {
			return fmt.Errorf("webchat store: archive topic active count: %w", err)
		}
		if otherActive < 1 {
			return ErrLastThread
		}
		ts := at.UTC().Truncate(time.Microsecond)
		if _, err := tx.ExecContext(ctx,
			`UPDATE `+conversationsTable+` SET archived_at = $1 WHERE id = $2::uuid AND deleted_at IS NULL AND archived_at IS NULL`,
			ts, convID.String); err != nil {
			return fmt.Errorf("webchat store: archive topic update: %w", err)
		}
	} else {
		if _, err := tx.ExecContext(ctx,
			`UPDATE `+conversationsTable+` SET archived_at = NULL WHERE id = $1::uuid AND deleted_at IS NULL`,
			convID.String); err != nil {
			return fmt.Errorf("webchat store: unarchive topic update: %w", err)
		}
	}

	return tx.Commit()
}

// TouchTopicActivity updates last_activity_at and, when messageID is
// non-empty, also updates last_message_id. An empty messageID is accepted
// gracefully — this happens when the spoke receives a StructuredMessage
// (which has no ID) rather than a store.Message.
func (s *PgWebChatStore) TouchTopicActivity(ctx context.Context, topicID, messageID string) error {
	if messageID != "" {
		const q = `UPDATE webchat_topic SET last_message_id = $1, last_activity_at = NOW() WHERE id = $2 OR conversation_id = $2`
		_, err := s.db.ExecContext(ctx, q, messageID, topicID)
		if err != nil {
			return fmt.Errorf("webchat store: touch topic activity: %w", err)
		}
		return nil
	}
	const q = `UPDATE webchat_topic SET last_activity_at = NOW() WHERE id = $1 OR conversation_id = $1`
	_, err := s.db.ExecContext(ctx, q, topicID)
	if err != nil {
		return fmt.Errorf("webchat store: touch topic activity: %w", err)
	}
	return nil
}

// EnsureGeneralTopic idempotently creates the #general topic for a project.
// Returns the topic ID (existing or new) and whether a new row was inserted.
// When creating a new topic, a linked conversations row is atomically created.
func (s *PgWebChatStore) EnsureGeneralTopic(ctx context.Context, projectID, createdBy string) (string, bool, error) {
	newID := uuid.New().String()
	convID := uuid.New().String()

	// DEF-156: derive the external_ref that will be written on the linked
	// conversation row, using the same derivation as CreateTopic and Route 3.
	extRef, extRefErr := messaging.ThreadConversationExternalRef(projectID, newID)
	if extRefErr != nil {
		return "", false, fmt.Errorf("webchat store: derive conversation key for general topic: %w", extRefErr)
	}

	conversationsTable, err := s.table(ctx, "conversations")
	if err != nil {
		return "", false, err
	}

	// DEF-156: pre-mint lookup on the ambient pool BEFORE BeginTx.
	// If a conversation with this derived key already exists, link to it
	// instead of minting a new one.
	var existingConvID string
	needMint := true
	lookupErr := s.db.QueryRow(
		`SELECT id FROM `+conversationsTable+` WHERE surface = 'native' AND external_ref = $1 AND deleted_at IS NULL`,
		extRef).Scan(&existingConvID)
	if lookupErr != nil && lookupErr != sql.ErrNoRows {
		return "", false, fmt.Errorf("webchat store: pre-mint conversation lookup for general topic: %w", lookupErr)
	}
	if existingConvID != "" {
		needMint = false
		convID = existingConvID
	}

	tx, err := txdiag.BeginTx(ctx, s.db, nil)
	if err != nil {
		return "", false, fmt.Errorf("webchat store: begin ensure general tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	const insert = `
INSERT INTO webchat_topic (id, project_id, name, is_general, conversation_id, created_by, created_at)
VALUES ($1, $2, 'general', TRUE, $3, $4, NOW())
ON CONFLICT DO NOTHING
`
	res, err := tx.ExecContext(ctx, insert, newID, projectID, convID, createdBy)
	if err != nil {
		return "", false, fmt.Errorf("webchat store: ensure general topic: %w", err)
	}

	inserted, _ := res.RowsAffected()
	if inserted > 0 && needMint {
		// New topic was created and no pre-existing conversation found —
		// create the linked conversation with the derived external_ref.
		// DEF-36: group conversations do NOT populate the participant listing index.
		// Group conversation participants are derived from project membership, not
		// from an explicit participant table. The participant table is a listing
		// index, NEVER the access authority (design doc §2.4.2.1).
		_, err = tx.ExecContext(ctx,
			`INSERT INTO `+conversationsTable+` (id, project_id, kind, surface, external_ref, parent_ref, display_name, drift_state, last_activity_at, created_at)
			 VALUES ($1, $2, 'group', 'native', $3, '', 'general', 'active', NOW(), NOW())`,
			convID, projectID, extRef)
		if err != nil {
			return "", false, fmt.Errorf("webchat store: create conversation for general topic: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return "", false, fmt.Errorf("webchat store: commit ensure general tx: %w", err)
	}

	const lookup = `SELECT id FROM webchat_topic WHERE project_id = $1 AND is_general = TRUE AND deleted_at IS NULL`
	var id string
	err = s.db.QueryRowContext(ctx, lookup, projectID).Scan(&id)
	if err != nil {
		return "", false, fmt.Errorf("webchat store: ensure general topic lookup: %w", err)
	}
	return id, id == newID, nil
}

// ---------------------------------------------------------------------------
// Wave-2 Read-state methods (Postgres)
// ---------------------------------------------------------------------------

// GetReadState returns the read state for a user+conversation pair.
func (s *PgWebChatStore) GetReadState(ctx context.Context, userID, conversationKey string) (*WebChatReadState, error) {
	const query = `
SELECT user_id, conversation_key, COALESCE(last_read_message_id, ''),
       last_read_at, pinned, muted
  FROM webchat_read_state
 WHERE user_id = $1 AND conversation_key = $2
`
	var rs WebChatReadState
	var lastReadAt *time.Time
	err := s.db.QueryRowContext(ctx, query, userID, conversationKey).Scan(
		&rs.UserID, &rs.ConversationKey, &rs.LastReadMessageID,
		&lastReadAt, &rs.Pinned, &rs.Muted)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, fmt.Errorf("webchat store: get read state: %w", err)
	}
	if lastReadAt != nil {
		rs.LastReadAt = *lastReadAt
	}
	return &rs, nil
}

// SetReadState upserts the read watermark.
func (s *PgWebChatStore) SetReadState(ctx context.Context, userID, conversationKey, messageID string) error {
	const query = `
INSERT INTO webchat_read_state (user_id, conversation_key, last_read_message_id, last_read_at)
VALUES ($1, $2, $3, NOW())
ON CONFLICT (user_id, conversation_key)
DO UPDATE SET
    last_read_message_id = EXCLUDED.last_read_message_id,
    last_read_at = EXCLUDED.last_read_at
`
	_, err := s.db.ExecContext(ctx, query, userID, conversationKey, messageID)
	if err != nil {
		return fmt.Errorf("webchat store: set read state: %w", err)
	}
	return nil
}

// GetReadStates returns read states for a user across multiple conversations.
func (s *PgWebChatStore) GetReadStates(ctx context.Context, userID string, conversationKeys []string) ([]WebChatReadState, error) {
	if len(conversationKeys) == 0 {
		return nil, nil
	}

	placeholders := make([]string, len(conversationKeys))
	args := make([]interface{}, 0, len(conversationKeys)+1)
	args = append(args, userID)
	for i, key := range conversationKeys {
		placeholders[i] = fmt.Sprintf("$%d", i+2)
		args = append(args, key)
	}

	query := fmt.Sprintf(`
SELECT user_id, conversation_key, COALESCE(last_read_message_id, ''),
       last_read_at, pinned, muted
  FROM webchat_read_state
 WHERE user_id = $1 AND conversation_key IN (%s)
`, strings.Join(placeholders, ","))

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("webchat store: get read states: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var states []WebChatReadState
	for rows.Next() {
		var rs WebChatReadState
		var lastReadAt *time.Time
		if err := rows.Scan(&rs.UserID, &rs.ConversationKey, &rs.LastReadMessageID,
			&lastReadAt, &rs.Pinned, &rs.Muted); err != nil {
			return nil, fmt.Errorf("webchat store: scan read state: %w", err)
		}
		if lastReadAt != nil {
			rs.LastReadAt = *lastReadAt
		}
		states = append(states, rs)
	}
	return states, rows.Err()
}

// SetPinned updates the pinned flag.
func (s *PgWebChatStore) SetPinned(ctx context.Context, userID, conversationKey string, pinned bool) error {
	const query = `
INSERT INTO webchat_read_state (user_id, conversation_key, pinned)
VALUES ($1, $2, $3)
ON CONFLICT (user_id, conversation_key)
DO UPDATE SET pinned = EXCLUDED.pinned
`
	_, err := s.db.ExecContext(ctx, query, userID, conversationKey, pinned)
	if err != nil {
		return fmt.Errorf("webchat store: set pinned: %w", err)
	}
	return nil
}

// SetMuted updates the muted flag.
func (s *PgWebChatStore) SetMuted(ctx context.Context, userID, conversationKey string, muted bool) error {
	const query = `
INSERT INTO webchat_read_state (user_id, conversation_key, muted)
VALUES ($1, $2, $3)
ON CONFLICT (user_id, conversation_key)
DO UPDATE SET muted = EXCLUDED.muted
`
	_, err := s.db.ExecContext(ctx, query, userID, conversationKey, muted)
	if err != nil {
		return fmt.Errorf("webchat store: set muted: %w", err)
	}
	return nil
}

// ---------------------------------------------------------------------------
// Wave-2 User-prefs methods (Postgres)
// ---------------------------------------------------------------------------

// GetUserPrefs returns the user's rail preferences. Returns defaults if no row.
func (s *PgWebChatStore) GetUserPrefs(ctx context.Context, userID string) (*WebChatUserPrefs, error) {
	const query = `
SELECT user_id, space_sort_mode, COALESCE(space_order, ''), thread_sort_mode,
       COALESCE(thread_order, ''), COALESCE(thread_groups, ''),
       thread_groups_migrated_at IS NOT NULL
  FROM webchat_user_prefs
 WHERE user_id = $1
`
	var p WebChatUserPrefs
	err := s.db.QueryRowContext(ctx, query, userID).Scan(
		&p.UserID, &p.SpaceSortMode, &p.SpaceOrder, &p.ThreadSortMode,
		&p.ThreadOrder, &p.ThreadGroups, &p.ThreadGroupsMigrated)
	if err != nil {
		if err == sql.ErrNoRows {
			return &WebChatUserPrefs{
				UserID:         userID,
				SpaceSortMode:  "activity",
				ThreadSortMode: "activity",
			}, nil
		}
		return nil, fmt.Errorf("webchat store: get user prefs: %w", err)
	}
	return &p, nil
}

// SetUserPrefs upserts the user's rail preferences.
func (s *PgWebChatStore) SetUserPrefs(ctx context.Context, userID string, prefs WebChatUserPrefs) error {
	const query = `
INSERT INTO webchat_user_prefs (user_id, space_sort_mode, space_order, thread_sort_mode, thread_order, thread_groups)
VALUES ($1, $2, $3, $4, $5, $6)
ON CONFLICT (user_id)
DO UPDATE SET
    space_sort_mode = EXCLUDED.space_sort_mode,
    space_order = EXCLUDED.space_order,
    thread_sort_mode = EXCLUDED.thread_sort_mode,
    thread_order = EXCLUDED.thread_order,
    thread_groups = EXCLUDED.thread_groups,
    thread_groups_migrated_at = CASE
        WHEN webchat_user_prefs.thread_groups IS NOT DISTINCT FROM EXCLUDED.thread_groups
        THEN webchat_user_prefs.thread_groups_migrated_at
        ELSE NULL
    END
`
	var spaceOrder interface{}
	if prefs.SpaceOrder != "" {
		spaceOrder = prefs.SpaceOrder
	}
	var threadOrder interface{}
	if prefs.ThreadOrder != "" {
		threadOrder = prefs.ThreadOrder
	}
	var threadGroups interface{}
	if prefs.ThreadGroups != "" {
		threadGroups = prefs.ThreadGroups
	}
	_, err := s.db.ExecContext(ctx, query, userID, prefs.SpaceSortMode,
		spaceOrder, prefs.ThreadSortMode, threadOrder, threadGroups)
	if err != nil {
		return fmt.Errorf("webchat store: set user prefs: %w", err)
	}
	return nil
}

// ListUserPrefsPendingThreadGroupMigration returns the rows whose personal
// thread groups are not migrated yet.
func (s *PgWebChatStore) ListUserPrefsPendingThreadGroupMigration(ctx context.Context) ([]WebChatUserPrefs, error) {
	const query = `
SELECT user_id, space_sort_mode, COALESCE(space_order, ''), thread_sort_mode,
       COALESCE(thread_order, ''), thread_groups
  FROM webchat_user_prefs
 WHERE thread_groups IS NOT NULL AND thread_groups <> ''
   AND thread_groups_migrated_at IS NULL
 ORDER BY user_id
`
	rows, err := s.db.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("webchat store: list user prefs pending thread group migration: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []WebChatUserPrefs
	for rows.Next() {
		var p WebChatUserPrefs
		if err := rows.Scan(&p.UserID, &p.SpaceSortMode, &p.SpaceOrder, &p.ThreadSortMode,
			&p.ThreadOrder, &p.ThreadGroups); err != nil {
			return nil, fmt.Errorf("webchat store: scan user prefs: %w", err)
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("webchat store: list user prefs pending thread group migration: %w", err)
	}
	return out, nil
}

// MarkUserPrefsThreadGroupsMigrated marks a row migrated and writes its new
// thread order if the row is unchanged since it was read.
func (s *PgWebChatStore) MarkUserPrefsThreadGroupsMigrated(ctx context.Context, userID, threadGroups, oldThreadOrder, newThreadOrder string) (bool, error) {
	const query = `
UPDATE webchat_user_prefs
   SET thread_order = $1, thread_groups_migrated_at = NOW()
 WHERE user_id = $2
   AND thread_groups_migrated_at IS NULL
   AND COALESCE(thread_groups, '') = $3
   AND COALESCE(thread_order, '') = $4
`
	var threadOrder interface{}
	if newThreadOrder != "" {
		threadOrder = newThreadOrder
	}
	res, err := s.db.ExecContext(ctx, query, threadOrder, userID, threadGroups, oldThreadOrder)
	if err != nil {
		return false, fmt.Errorf("webchat store: mark thread groups migrated: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("webchat store: mark thread groups migrated: %w", err)
	}
	return n > 0, nil
}

// ---------------------------------------------------------------------------
// Wave-2 DM methods (Postgres)
// ---------------------------------------------------------------------------

// UpsertDM upserts a participant row for a DM conversation.
//
// An empty LastMessageID means "unknown", not "clear it": registration
// callers (ensureDMRegistered) never carry a message ID, and overwriting the
// stored watermark with NULL would break the unread indicator, which compares
// last_message_id against the reader's watermark.
func (s *PgWebChatStore) UpsertDM(ctx context.Context, dm WebChatDM) error {
	const query = `
INSERT INTO webchat_dm (conversation_key, participant_id, peer_id, peer_kind, last_message_id, last_activity_at)
VALUES ($1, $2, $3, $4, $5, $6)
ON CONFLICT (participant_id, conversation_key)
DO UPDATE SET
    peer_id = EXCLUDED.peer_id,
    peer_kind = EXCLUDED.peer_kind,
    last_message_id = COALESCE(EXCLUDED.last_message_id, webchat_dm.last_message_id),
    last_activity_at = COALESCE(EXCLUDED.last_activity_at, webchat_dm.last_activity_at)
`
	var lastMsgID interface{}
	if dm.LastMessageID != "" {
		lastMsgID = dm.LastMessageID
	}
	var activityAt interface{}
	if !dm.LastActivityAt.IsZero() {
		activityAt = dm.LastActivityAt
	}
	_, err := s.db.ExecContext(ctx, query, dm.ConversationKey, dm.ParticipantID,
		dm.PeerID, dm.PeerKind, lastMsgID, activityAt)
	if err != nil {
		return fmt.Errorf("webchat store: upsert dm: %w", err)
	}
	return nil
}

// ListDMs returns all DM conversations for a participant.
func (s *PgWebChatStore) ListDMs(ctx context.Context, participantID string) ([]WebChatDM, error) {
	const query = `
SELECT conversation_key, participant_id, peer_id, peer_kind,
       COALESCE(last_message_id, ''), last_activity_at
  FROM webchat_dm
 WHERE participant_id = $1
 ORDER BY last_activity_at DESC
`
	rows, err := s.db.QueryContext(ctx, query, participantID)
	if err != nil {
		return nil, fmt.Errorf("webchat store: list dms: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var dms []WebChatDM
	for rows.Next() {
		var dm WebChatDM
		var activityAt *time.Time
		if err := rows.Scan(&dm.ConversationKey, &dm.ParticipantID, &dm.PeerID,
			&dm.PeerKind, &dm.LastMessageID, &activityAt); err != nil {
			return nil, fmt.Errorf("webchat store: scan dm: %w", err)
		}
		if activityAt != nil {
			dm.LastActivityAt = *activityAt
		}
		dms = append(dms, dm)
	}
	return dms, rows.Err()
}

// TouchDMActivity updates watermarks for a DM conversation (all participant
// rows). When messageID is empty, only last_activity_at is updated.
func (s *PgWebChatStore) TouchDMActivity(ctx context.Context, conversationKey, messageID string) error {
	if messageID != "" {
		const q = `UPDATE webchat_dm SET last_message_id = $1, last_activity_at = NOW() WHERE conversation_key = $2`
		_, err := s.db.ExecContext(ctx, q, messageID, conversationKey)
		if err != nil {
			return fmt.Errorf("webchat store: touch dm activity: %w", err)
		}
		return nil
	}
	const q = `UPDATE webchat_dm SET last_activity_at = NOW() WHERE conversation_key = $1`
	_, err := s.db.ExecContext(ctx, q, conversationKey)
	if err != nil {
		return fmt.Errorf("webchat store: touch dm activity: %w", err)
	}
	return nil
}

// ---------------------------------------------------------------------------
// Wave-2 Search methods (Postgres)
// ---------------------------------------------------------------------------

// SearchChatMessages performs a case-insensitive substring search over the
// messages table, scoped to channel='web'. Uses ILIKE for case-insensitive
// matching.
func (s *PgWebChatStore) SearchChatMessages(ctx context.Context, filter ChatSearchFilter) ([]ChatSearchResult, string, error) {
	if filter.Limit <= 0 {
		filter.Limit = 50
	}
	if filter.Limit > 200 {
		filter.Limit = 200
	}

	// Check if the messages table exists.
	tableExists, err := s.tableExists(ctx, "messages")
	if err != nil {
		return nil, "", err
	}
	if !tableExists {
		return nil, "", nil
	}
	messagesTable, err := s.table(ctx, "messages")
	if err != nil {
		return nil, "", err
	}

	// Build the query dynamically based on filter.
	var conditions []string
	var args []interface{}
	argIdx := 1

	conditions = append(conditions, "m.channel = 'web'")
	// Hub-minted reaction history and notice rows are never web chat bubbles
	// and must not appear in web chat search results.
	conditions = append(conditions, "m.type NOT IN ('"+messages.TypeReaction+"', '"+messages.TypeReactionNotice+"')")
	// The term is matched literally (EscapeLikeTerm; design v3 section 9 item 3).
	conditions = append(conditions, fmt.Sprintf(`m.msg ILIKE '%%' || $%d || '%%' ESCAPE '\'`, argIdx))
	args = append(args, EscapeLikeTerm(filter.Query))
	argIdx++
	// A soft-deleted message is never a result (design v3 section 9 item 4).
	conditions = append(conditions, "x.deleted_at IS NULL")

	if filter.ConversationKey != "" {
		if strings.HasPrefix(filter.ConversationKey, "dm:") {
			conditions = append(conditions, fmt.Sprintf("c.surface = 'native' AND c.external_ref = $%d AND c.deleted_at IS NULL", argIdx))
			args = append(args, filter.ConversationKey)
			argIdx++
		} else {
			conditions = append(conditions, fmt.Sprintf("t.id = $%d", argIdx))
			args = append(args, filter.ConversationKey)
			argIdx++
		}
	}

	if filter.ProjectID != "" {
		conditions = append(conditions, fmt.Sprintf("m.project_id = $%d", argIdx))
		args = append(args, filter.ProjectID)
		argIdx++
	} else if len(filter.ProjectIDs) > 0 {
		placeholders := make([]string, len(filter.ProjectIDs))
		for i, pid := range filter.ProjectIDs {
			placeholders[i] = fmt.Sprintf("$%d", argIdx)
			args = append(args, pid)
			argIdx++
		}
		conditions = append(conditions, fmt.Sprintf("m.project_id IN (%s)", strings.Join(placeholders, ",")))
	}

	// DM conversations are private to their participants. Unless the search is
	// scoped to one (already authorized) conversation, include a DM only when
	// the caller occupies one of its user slots on conversations.external_ref.
	// Exact prefix/suffix comparison, not LIKE, so IDs are never treated as
	// patterns.
	if filter.ConversationKey == "" {
		if filter.DMParticipantUserID == "" {
			conditions = append(conditions, "(c.id IS NOT NULL AND c.kind <> 'direct' AND left(COALESCE(c.external_ref, ''), 3) <> 'dm:')")
		} else {
			prefix, suffix := dmParticipantBounds(filter.DMParticipantUserID)
			conditions = append(conditions, fmt.Sprintf(
				"(c.id IS NOT NULL AND ((c.kind <> 'direct' AND left(COALESCE(c.external_ref, ''), 3) <> 'dm:') OR left(COALESCE(c.external_ref, ''), length($%d::text)) = $%d::text OR right(COALESCE(c.external_ref, ''), length($%d::text)) = $%d::text))",
				argIdx, argIdx, argIdx+1, argIdx+1))
			args = append(args, prefix, suffix)
			argIdx += 2
		}
	}

	// Keyset pagination cursor: "timestamp|id"
	if filter.Cursor != "" {
		cursorParts := strings.SplitN(filter.Cursor, "|", 2)
		if len(cursorParts) == 2 {
			conditions = append(conditions, fmt.Sprintf("(m.created < $%d OR (m.created = $%d AND m.id < $%d))", argIdx, argIdx+1, argIdx+2))
			args = append(args, cursorParts[0], cursorParts[0], cursorParts[1])
			argIdx += 3
		}
	}

	extTable, err := s.table(ctx, "webchat_message_ext")
	if err != nil {
		return nil, "", err
	}
	conversationsTable, err := s.table(ctx, "conversations")
	if err != nil {
		return nil, "", err
	}
	topicTable, err := s.table(ctx, "webchat_topic")
	if err != nil {
		return nil, "", err
	}
	query := fmt.Sprintf(`
SELECT m.id, m.project_id, COALESCE(t.id, CASE WHEN c.kind = 'direct' THEN c.external_ref ELSE '' END, ''), m.sender, m.msg, m.created
  FROM %s m
  LEFT JOIN %s x ON x.message_id = m.id::text
  LEFT JOIN %s c ON c.id = m.conversation_id
  LEFT JOIN %s t ON %s = m.conversation_id
 WHERE %s
 ORDER BY m.created DESC, m.id DESC
 LIMIT $%d
`, messagesTable, extTable, conversationsTable, topicTable, pgUUIDText("lower(t.conversation_id)"), strings.Join(conditions, " AND "), argIdx)
	args = append(args, filter.Limit+1)

	// A READ ONLY transaction with SET LOCAL statement_timeout: the server
	// cancels a runaway statement (57014) even if the client stops waiting,
	// and SET LOCAL ends with the transaction, so the timeout never leaks to
	// the next user of the pooled connection (design v3 section 6.1).
	tx, err := txdiag.BeginTx(ctx, s.db, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, "", SearchError(ctx, "search begin", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, fmt.Sprintf("SET LOCAL statement_timeout = %d", pgSearchStatementTimeoutMS(ctx))); err != nil {
		return nil, "", SearchError(ctx, "search statement_timeout", err)
	}

	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, "", SearchError(ctx, "search messages", err)
	}
	defer func() { _ = rows.Close() }()

	var results []ChatSearchResult
	for rows.Next() {
		var r ChatSearchResult
		var createdAt *time.Time
		if err := rows.Scan(&r.MessageID, &r.ProjectID, &r.ConversationKey, &r.SenderName, &r.Content, &createdAt); err != nil {
			return nil, "", fmt.Errorf("webchat store: scan search result: %w", err)
		}
		if createdAt != nil {
			r.Timestamp = *createdAt
		}
		r.Snippet = GenerateSnippet(r.Content, filter.Query, 80)
		results = append(results, r)
	}
	if err := rows.Err(); err != nil {
		return nil, "", SearchError(ctx, "search rows", err)
	}

	// Determine next cursor.
	var nextCursor string
	if len(results) > filter.Limit {
		results = results[:filter.Limit]
		last := results[filter.Limit-1]
		nextCursor = last.Timestamp.UTC().Format(time.RFC3339Nano) + "|" + last.MessageID
	}

	return results, nextCursor, nil
}

// pgSearchStatementTimeoutMS returns the statement_timeout, in whole
// milliseconds, for a search under ctx: the time left before ctx's deadline
// (at least 1 ms, since 0 would disable the timeout), or
// DefaultChatSearchTimeout when ctx has no deadline.
func pgSearchStatementTimeoutMS(ctx context.Context) int64 {
	d := DefaultChatSearchTimeout
	if deadline, ok := ctx.Deadline(); ok {
		d = time.Until(deadline)
	}
	ms := d.Milliseconds()
	if ms < 1 {
		ms = 1
	}
	return ms
}

// ---------------------------------------------------------------------------
// Wave-2 Migrations (Postgres)
// ---------------------------------------------------------------------------

// GetTopicConversationID returns the conversation_id for a webchat topic.
// Returns ("", error) if the topic does not exist or is soft-deleted.
// Returns ("", nil) if the topic exists but has no conversation_id yet.
func (s *PgWebChatStore) GetTopicConversationID(ctx context.Context, topicID string) (string, error) {
	const query = `SELECT COALESCE(conversation_id, '') FROM webchat_topic WHERE id = $1 AND deleted_at IS NULL`
	var convID string
	err := s.db.QueryRowContext(ctx, query, topicID).Scan(&convID)
	if err != nil {
		if err == sql.ErrNoRows {
			return "", fmt.Errorf("topic not found %s: %w", topicID, store.ErrNotFound)
		}
		return "", fmt.Errorf("webchat store: get topic conversation_id: %w", err)
	}
	return convID, nil
}

// GetTopicConversationIDInProject is GetTopicConversationID for a topic of
// projectID only: a topic of another project answers store.ErrNotFound.
func (s *PgWebChatStore) GetTopicConversationIDInProject(ctx context.Context, projectID, topicID string) (string, error) {
	const query = `SELECT COALESCE(conversation_id, '') FROM webchat_topic WHERE id = $1 AND project_id = $2 AND deleted_at IS NULL`
	var convID string
	err := s.db.QueryRowContext(ctx, query, topicID, projectID).Scan(&convID)
	if err != nil {
		if err == sql.ErrNoRows {
			return "", fmt.Errorf("topic not found %s: %w", topicID, store.ErrNotFound)
		}
		return "", fmt.Errorf("webchat store: get topic conversation_id in project: %w", err)
	}
	return convID, nil
}

// GetTopicConversationIDIncludingDeletedInProject is
// GetTopicConversationIDIncludingDeleted for a topic of projectID only: a
// topic of another project answers store.ErrNotFound.
func (s *PgWebChatStore) GetTopicConversationIDIncludingDeletedInProject(ctx context.Context, projectID, topicID string) (string, error) {
	const query = `SELECT COALESCE(conversation_id, '') FROM webchat_topic WHERE id = $1 AND project_id = $2`
	var convID string
	err := s.db.QueryRowContext(ctx, query, topicID, projectID).Scan(&convID)
	if err != nil {
		if err == sql.ErrNoRows {
			return "", fmt.Errorf("topic not found %s: %w", topicID, store.ErrNotFound)
		}
		return "", fmt.Errorf("webchat store: get topic conversation_id in project (including deleted): %w", err)
	}
	return convID, nil
}

// GetTopicConversationIDIncludingDeleted returns the conversation_id for a
// webchat topic regardless of its deletion state.
//
// Soft-deletion is not declassification. A tombstoned native topic is still
// a native topic for the purpose of "should I mint." Deletion hides a topic
// from users; it must not make the mint guard forget the topic was ours.
func (s *PgWebChatStore) GetTopicConversationIDIncludingDeleted(ctx context.Context, topicID string) (string, error) {
	const query = `SELECT COALESCE(conversation_id, '') FROM webchat_topic WHERE id = $1`
	var convID string
	err := s.db.QueryRowContext(ctx, query, topicID).Scan(&convID)
	if err != nil {
		if err == sql.ErrNoRows {
			return "", fmt.Errorf("topic not found %s: %w", topicID, store.ErrNotFound)
		}
		return "", fmt.Errorf("webchat store: get topic conversation_id (including deleted): %w", err)
	}
	return convID, nil
}

// runMigrations executes idempotent data migrations.
// A Postgres session-level advisory lock prevents concurrent replicas from
// racing through the check-then-mark migration pattern. A migration whose
// Ent-managed table does not exist yet is left unrecorded, so a later Init
// runs it once the table exists.
func (s *PgWebChatStore) runMigrations() error {
	acquireCtx, cancelAcquire := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelAcquire()

	conn, err := txdiag.Conn(acquireCtx, s.db)
	if err != nil {
		return fmt.Errorf("webchat migration conn: %w", err)
	}
	defer func() { _ = conn.Close() }()

	var acquired bool
	if err := conn.QueryRowContext(acquireCtx,
		"SELECT pg_try_advisory_lock($1)", int64(store.LockWebchatMigration),
	).Scan(&acquired); err != nil {
		return fmt.Errorf("webchat advisory lock: %w", err)
	}
	if !acquired {
		slog.Info("Webchat migration lock held by another replica, skipping")
		return nil
	}
	defer func() {
		unlockCtx, cancelUnlock := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancelUnlock()
		if _, err := conn.ExecContext(unlockCtx,
			"SELECT pg_advisory_unlock($1)", int64(store.LockWebchatMigration)); err != nil {
			slog.Warn("Failed to release webchat migration lock", "error", err)
		}
	}()

	if err := s.migrateThreadIDs(DefaultMigrationBatchSize); err != nil {
		return fmt.Errorf("thread_id backfill: %w", err)
	}
	if err := s.seedFromWave1(); err != nil {
		return fmt.Errorf("wave-1 seed: %w", err)
	}
	if err := s.addThreadIDIndex(); err != nil {
		return fmt.Errorf("thread_id index: %w", err)
	}
	if err := s.addTopicConversationID(); err != nil {
		return fmt.Errorf("topic conversation_id: %w", err)
	}
	if err := s.backfillTopicConversations(); err != nil {
		return fmt.Errorf("topic conversation backfill: %w", err)
	}
	if err := s.backfillNativeMessageConversations(); err != nil {
		return fmt.Errorf("native message conversation backfill: %w", err)
	}
	if err := s.reconcileTopicConversations(); err != nil {
		return fmt.Errorf("topic conversation reconcile: %w", err)
	}
	if err := s.addUserPrefsThreadColumns(); err != nil {
		return fmt.Errorf("user prefs thread columns: %w", err)
	}
	if err := s.addUserPrefsThreadGroupsMigratedAt(); err != nil {
		return fmt.Errorf("user prefs thread_groups_migrated_at column: %w", err)
	}
	return nil
}

// addTopicConversationID adds the conversation_id column and unique index
// to the webchat_topic table for existing databases.
func (s *PgWebChatStore) addTopicConversationID() error {
	done, err := s.migrationCompleted("topic_conversation_id")
	if err != nil {
		return err
	}
	if done {
		return nil
	}

	// ALTER TABLE ADD COLUMN IF NOT EXISTS is Postgres 9.6+.
	_, err = s.db.Exec(`ALTER TABLE webchat_topic ADD COLUMN IF NOT EXISTS conversation_id TEXT`)
	if err != nil {
		return err
	}

	_, err = s.db.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS idx_webchat_topic_conversation ON webchat_topic (conversation_id) WHERE conversation_id IS NOT NULL`)
	if err != nil {
		return err
	}

	return s.markMigrationCompleted("topic_conversation_id")
}

// backfillTopicConversations creates conversation rows for existing webchat_topic
// rows that don't yet have a conversation_id. Each topic is backfilled
// atomically (INSERT conversation + UPDATE topic in one transaction).
// The migration is idempotent: re-running creates no duplicate conversations.
func (s *PgWebChatStore) backfillTopicConversations() error {
	done, err := s.migrationCompleted("topic_conversation_backfill")
	if err != nil {
		return err
	}
	if done {
		return nil
	}
	conversationsTable, err := s.table(context.Background(), "conversations")
	if err != nil {
		return err
	}

	// Find all non-deleted topics without a conversation_id.
	rows, err := s.db.Query(
		`SELECT id, project_id, name FROM webchat_topic WHERE conversation_id IS NULL AND deleted_at IS NULL`)
	if err != nil {
		return fmt.Errorf("select unlinked topics: %w", err)
	}

	type topicRow struct {
		id, projectID, name string
	}
	var topics []topicRow
	for rows.Next() {
		var t topicRow
		if err := rows.Scan(&t.id, &t.projectID, &t.name); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan unlinked topic: %w", err)
		}
		topics = append(topics, t)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate unlinked topics: %w", err)
	}
	_ = rows.Close()

	// Backfill each topic atomically.
	for _, t := range topics {
		if err := func() error {
			// DEF-156 P1/P2: derive the canonical external_ref for this
			// topic's conversation so both backfills converge on the same key.
			extRef, extRefErr := messaging.ThreadConversationExternalRef(t.projectID, t.id)
			if extRefErr != nil {
				return fmt.Errorf("derive conversation key for topic %s: %w", t.id, extRefErr)
			}

			// DEF-156 P2: look up (native, extRef) BEFORE BeginTx. If the
			// message backfill (Route 3) already minted a conversation on
			// this key, link the topic to it rather than minting.
			var existingConvID string
			lookupErr := s.db.QueryRow(
				`SELECT id FROM `+conversationsTable+` WHERE surface = 'native' AND external_ref = $1 AND deleted_at IS NULL`,
				extRef).Scan(&existingConvID)
			if lookupErr != nil && lookupErr != sql.ErrNoRows {
				return fmt.Errorf("lookup existing conversation for topic %s: %w", t.id, lookupErr)
			}

			convID := existingConvID
			needMint := convID == ""
			if needMint {
				convID = uuid.New().String()
			}

			tx, err := txdiag.BeginTx(context.Background(), s.db, nil)
			if err != nil {
				return fmt.Errorf("begin backfill tx for topic %s: %w", t.id, err)
			}
			// Rollback after a successful Commit is a no-op in database/sql.
			// The defer ensures cleanup on ALL exit paths, including commit failure,
			// which previously leaked the transaction (deadlock at MaxOpenConns=1).
			defer tx.Rollback() //nolint:errcheck

			if needMint {
				// DEF-36: group conversations do NOT populate the participant listing index.
				// Group conversation participants are derived from project membership, not
				// from an explicit participant table. The participant table is a listing
				// index, NEVER the access authority (design doc §2.4.2.1).
				_, err = tx.Exec(
					`INSERT INTO `+conversationsTable+` (id, project_id, kind, surface, external_ref, parent_ref, display_name, drift_state, last_activity_at, created_at)
					 VALUES ($1, $2, 'group', 'native', $3, '', $4, 'active', NOW(), NOW())`,
					convID, t.projectID, extRef, t.name)
				if err != nil {
					return fmt.Errorf("insert conversation for topic %s: %w", t.id, err)
				}
			}

			// UPDATE the topic — WHERE conversation_id IS NULL makes this safe
			// under concurrent runs.
			res, err := tx.Exec(
				`UPDATE webchat_topic SET conversation_id = $1 WHERE id = $2 AND conversation_id IS NULL`,
				convID, t.id)
			if err != nil {
				return fmt.Errorf("update topic %s conversation_id: %w", t.id, err)
			}

			// If another process already backfilled this topic, the UPDATE affected
			// 0 rows. Return nil WITHOUT committing — the deferred Rollback will
			// discard the orphan conversation row.
			n, _ := res.RowsAffected()
			if n == 0 {
				return nil
			}

			return tx.Commit()
		}(); err != nil {
			return fmt.Errorf("backfill topic %s: %w", t.id, err)
		}
	}

	return s.markMigrationCompleted("topic_conversation_backfill")
}

// backfillNativeMessageConversations fills messages.conversation_id from
// webchat_topic.conversation_id for native topic rows whose conversation_id is
// still NULL. It only fills in missing values, so it is non-destructive and
// idempotent. DM rows are already covered by messaging/backfill.go.
func (s *PgWebChatStore) backfillNativeMessageConversations() error {
	const migrationName = "messages_native_conversation_backfill"
	done, err := s.migrationCompleted(migrationName)
	if err != nil {
		return err
	}
	if done {
		return nil
	}

	// messages is Ent-managed and may not exist yet. Leave the migration
	// unrecorded when absent so the next Init runs it once messages exists.
	tableExists, err := s.tableExists(context.Background(), "messages")
	if err != nil {
		return err
	}
	if !tableExists {
		slog.Debug("Webchat native message conversation backfill deferred: messages table does not exist yet")
		return nil
	}
	hasConvCol, err := s.columnExists(context.Background(), "messages", "conversation_id")
	if err != nil {
		return fmt.Errorf("check messages.conversation_id column: %w", err)
	}
	if !hasConvCol {
		slog.Debug("Webchat native message conversation backfill deferred: messages.conversation_id column does not exist yet")
		return nil
	}
	messagesTable, err := s.table(context.Background(), "messages")
	if err != nil {
		return err
	}

	convUUID := pgUUIDText("lower(t.conversation_id)")
	_, err = s.db.Exec(`
UPDATE ` + messagesTable + ` m
   SET conversation_id = ` + convUUID + `
  FROM webchat_topic t
 WHERE m.thread_id = t.id
   AND ` + convUUID + ` IS NOT NULL
   AND m.conversation_id IS NULL`)
	if err != nil {
		return fmt.Errorf("backfill native message conversation_id: %w", err)
	}

	return s.markMigrationCompleted(migrationName)
}

// reconcileTopicConversations is a one-time idempotent startup migration that
// copies webchat_topic.name -> conversations.display_name and
// webchat_topic.deleted_at -> conversations.deleted_at wherever linked rows
// have drifted (webchat_topic wins, as it was previously the source of truth
// for topic rename and soft-delete). It only updates values and never rewrites
// them into a new format.
func (s *PgWebChatStore) reconcileTopicConversations() error {
	const migrationName = "topic_conversation_reconcile"
	done, err := s.migrationCompleted(migrationName)
	if err != nil {
		return err
	}
	if done {
		return nil
	}

	ctx := context.Background()
	// conversations is Ent-managed and may not exist in bare test setups.
	// Leave unrecorded so the next Init reconciles once the table exists.
	exists, err := s.hasConversationsTable(ctx)
	if err != nil {
		return err
	}
	if !exists {
		return nil
	}
	conversationsTable, err := s.table(ctx, "conversations")
	if err != nil {
		return err
	}

	// Log any resurrection conflicts where a live topic points at a soft-deleted
	// conversation whose (surface, external_ref) is already held by another live
	// conversation. Skipping those avoids tripping the partial unique index
	// during startup Init().
	convUUID := pgUUIDText("lower(t.conversation_id)")
	conflictRows, err := s.db.QueryContext(ctx,
		`SELECT t.id, c.id::text, other.id::text, c.surface, c.external_ref
		   FROM webchat_topic t
		   JOIN `+conversationsTable+` c ON c.id = `+convUUID+`
		   JOIN `+conversationsTable+` other
		     ON other.surface = c.surface
		    AND other.external_ref = c.external_ref
		    AND other.deleted_at IS NULL
		    AND other.id <> c.id
		  WHERE t.conversation_id IS NOT NULL
		    AND t.conversation_id <> ''
		    AND t.deleted_at IS NULL
		    AND c.deleted_at IS NOT NULL
		    AND c.external_ref <> ''`)
	if err != nil {
		return fmt.Errorf("check reconcile conflicts: %w", err)
	}
	for conflictRows.Next() {
		var topicID, convID, otherID, surface, externalRef string
		if err := conflictRows.Scan(&topicID, &convID, &otherID, &surface, &externalRef); err != nil {
			_ = conflictRows.Close()
			return fmt.Errorf("scan reconcile conflict: %w", err)
		}
		slog.Warn("webchat reconcile: skipping conversation resurrection due to live external_ref conflict",
			"topic_id", topicID,
			"conversation_id", convID,
			"conflicting_conversation_id", otherID,
			"surface", surface,
			"external_ref", externalRef)
	}
	if err := conflictRows.Err(); err != nil {
		_ = conflictRows.Close()
		return fmt.Errorf("iterate reconcile conflicts: %w", err)
	}
	_ = conflictRows.Close()

	if _, err := s.db.ExecContext(ctx,
		`UPDATE `+conversationsTable+` c
		    SET display_name = t.name,
		        deleted_at = t.deleted_at
		   FROM webchat_topic t
		  WHERE t.conversation_id IS NOT NULL
		    AND t.conversation_id <> ''
		    AND c.id = `+convUUID+`
		    AND (
		        c.display_name IS DISTINCT FROM t.name
		        OR c.deleted_at IS DISTINCT FROM t.deleted_at
		    )
		    AND NOT (
		        t.deleted_at IS NULL
		        AND c.deleted_at IS NOT NULL
		        AND c.external_ref <> ''
		        AND EXISTS (
		            SELECT 1 FROM `+conversationsTable+` other
		             WHERE other.surface = c.surface
		               AND other.external_ref = c.external_ref
		               AND other.deleted_at IS NULL
		               AND other.id <> c.id
		        )
		    )`); err != nil {
		return fmt.Errorf("reconcile topic conversations: %w", err)
	}

	return s.markMigrationCompleted(migrationName)
}

// addUserPrefsThreadColumns adds thread_order and thread_groups columns to
// webchat_user_prefs for existing databases that lack them.
func (s *PgWebChatStore) addUserPrefsThreadColumns() error {
	done, err := s.migrationCompleted("user_prefs_thread_columns")
	if err != nil {
		return err
	}
	if done {
		return nil
	}

	_, err = s.db.Exec(`ALTER TABLE webchat_user_prefs ADD COLUMN IF NOT EXISTS thread_order TEXT`)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`ALTER TABLE webchat_user_prefs ADD COLUMN IF NOT EXISTS thread_groups TEXT`)
	if err != nil {
		return err
	}

	return s.markMigrationCompleted("user_prefs_thread_columns")
}

// addUserPrefsThreadGroupsMigratedAt adds the thread_groups_migrated_at
// column (ptone/scion#4424, design section 5a) to webchat_user_prefs for
// existing databases that lack it.
func (s *PgWebChatStore) addUserPrefsThreadGroupsMigratedAt() error {
	done, err := s.migrationCompleted("user_prefs_thread_groups_migrated_at")
	if err != nil {
		return err
	}
	if done {
		return nil
	}
	_, err = s.db.Exec(`ALTER TABLE webchat_user_prefs ADD COLUMN IF NOT EXISTS thread_groups_migrated_at TIMESTAMPTZ`)
	if err != nil {
		return err
	}
	return s.markMigrationCompleted("user_prefs_thread_groups_migrated_at")
}

// migrationCompleted checks whether a named migration has already run.
func (s *PgWebChatStore) migrationCompleted(name string) (bool, error) {
	var count int
	err := s.db.QueryRow("SELECT COUNT(*) FROM webchat_migrations WHERE name = $1", name).Scan(&count)
	if err != nil {
		return false, err
	}
	return count > 0, nil
}

// markMigrationCompleted records a migration as done.
// The ON CONFLICT clause makes this idempotent so concurrent replicas
// cold-starting together do not fail with a primary-key violation.
func (s *PgWebChatStore) markMigrationCompleted(name string) error {
	const query = `INSERT INTO webchat_migrations (name, completed_at) VALUES ($1, NOW()) ON CONFLICT (name) DO NOTHING`
	_, err := s.db.Exec(query, name)
	return err
}

// migrateThreadIDs backfills thread_id from "agent:<id>" to "dm:agent:<aid>:user:<uid>"
// for web channel messages. Processes in batches to avoid locking.
func (s *PgWebChatStore) migrateThreadIDs(batchSize int) error {
	done, err := s.migrationCompleted("thread_id_backfill")
	if err != nil {
		return err
	}
	if done {
		return nil
	}

	// messages is Ent-managed and may not exist yet. With no table there is
	// nothing to backfill, so leave the migration unrecorded: the next Init
	// runs it once the table exists.
	tableExists, err := s.tableExists(context.Background(), "messages")
	if err != nil {
		return err
	}
	if !tableExists {
		slog.Debug("Webchat thread_id backfill deferred: messages table does not exist yet")
		return nil
	}
	messagesTable, err := s.table(context.Background(), "messages")
	if err != nil {
		return err
	}

	for {
		res, err := s.db.Exec(`
UPDATE `+messagesTable+` SET thread_id = 'dm:agent:' ||
    CASE
        WHEN sender LIKE 'agent:%' THEN sender_id
        ELSE recipient_id
    END || ':user:' ||
    CASE
        WHEN sender LIKE 'agent:%' THEN
            CASE WHEN recipient_id IS NOT NULL AND recipient_id != '' THEN recipient_id ELSE REPLACE(recipient, 'user:', '') END
        ELSE
            CASE WHEN sender_id IS NOT NULL AND sender_id != '' THEN sender_id ELSE REPLACE(sender, 'user:', '') END
    END
WHERE id IN (
    SELECT id FROM `+messagesTable+`
     WHERE channel = 'web' AND thread_id LIKE 'agent:%'
     LIMIT $1
)
`, batchSize)
		if err != nil {
			return fmt.Errorf("batch update: %w", err)
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			break
		}
	}

	return s.markMigrationCompleted("thread_id_backfill")
}

// seedFromWave1 populates webchat_dm and webchat_read_state from the wave-1
// webchat_thread and webchat_thread_prefs tables.
func (s *PgWebChatStore) seedFromWave1() error {
	done, err := s.migrationCompleted("wave1_seed")
	if err != nil {
		return err
	}
	if done {
		return nil
	}

	// Seed webchat_dm entries from webchat_thread rows (user side).
	const seedDM = `
INSERT INTO webchat_dm (conversation_key, participant_id, peer_id, peer_kind, last_message_id, last_activity_at)
SELECT
    'dm:agent:' || t.agent_id || ':user:' || t.user_id,
    t.user_id,
    t.agent_id,
    'agent',
    t.last_message_id,
    t.last_activity_at
FROM webchat_thread t
ON CONFLICT (participant_id, conversation_key) DO NOTHING
`
	if _, err := s.db.Exec(seedDM); err != nil {
		return fmt.Errorf("seed dm (user side): %w", err)
	}

	// Agent side of the DM.
	const seedDMAgent = `
INSERT INTO webchat_dm (conversation_key, participant_id, peer_id, peer_kind, last_message_id, last_activity_at)
SELECT
    'dm:agent:' || t.agent_id || ':user:' || t.user_id,
    t.agent_id,
    t.user_id,
    'user',
    t.last_message_id,
    t.last_activity_at
FROM webchat_thread t
ON CONFLICT (participant_id, conversation_key) DO NOTHING
`
	if _, err := s.db.Exec(seedDMAgent); err != nil {
		return fmt.Errorf("seed dm (agent side): %w", err)
	}

	// Seed webchat_read_state from webchat_thread watermarks.
	const seedReadState = `
INSERT INTO webchat_read_state (user_id, conversation_key, last_read_at)
SELECT
    t.user_id,
    'dm:agent:' || t.agent_id || ':user:' || t.user_id,
    t.last_read_at
FROM webchat_thread t
WHERE t.last_read_at IS NOT NULL
ON CONFLICT (user_id, conversation_key) DO NOTHING
`
	if _, err := s.db.Exec(seedReadState); err != nil {
		return fmt.Errorf("seed read state: %w", err)
	}

	// Carry muted flag from webchat_thread_prefs into webchat_read_state.
	const seedMuted = `
INSERT INTO webchat_read_state (user_id, conversation_key, muted)
SELECT
    p.user_id,
    'dm:agent:' || p.agent_id || ':user:' || p.user_id,
    p.muted
FROM webchat_thread_prefs p
WHERE p.muted = TRUE
ON CONFLICT (user_id, conversation_key) DO UPDATE SET muted = EXCLUDED.muted
`
	if _, err := s.db.Exec(seedMuted); err != nil {
		return fmt.Errorf("seed muted: %w", err)
	}

	return s.markMigrationCompleted("wave1_seed")
}

// ---------------------------------------------------------------------------
// W7: Attachment metadata CRUD (Postgres)
// ---------------------------------------------------------------------------

// CreateAttachment inserts a new attachment metadata row.
func (s *PgWebChatStore) CreateAttachment(ctx context.Context, meta AttachmentMeta) error {
	const query = `
INSERT INTO webchat_attachment (id, project_id, filename, mime_type, size, uploaded_by, created_at)
VALUES ($1, $2, $3, $4, $5, $6, $7)
`
	_, err := s.db.ExecContext(ctx, query, meta.ID, meta.ProjectID, meta.Filename, meta.MimeType, meta.Size, meta.UploadedBy, meta.CreatedAt)
	if err != nil {
		return fmt.Errorf("webchat store: create attachment: %w", err)
	}
	return nil
}

// GetAttachment returns attachment metadata by ID.
func (s *PgWebChatStore) GetAttachment(ctx context.Context, id string) (*AttachmentMeta, error) {
	const query = `
SELECT id, project_id, filename, mime_type, size, uploaded_by, created_at
FROM webchat_attachment WHERE id = $1
`
	var meta AttachmentMeta
	err := s.db.QueryRowContext(ctx, query, id).Scan(
		&meta.ID, &meta.ProjectID, &meta.Filename, &meta.MimeType,
		&meta.Size, &meta.UploadedBy, &meta.CreatedAt,
	)
	if err != nil {
		return nil, fmt.Errorf("webchat store: get attachment: %w", err)
	}
	return &meta, nil
}

// DeleteAttachment removes attachment metadata by ID.
func (s *PgWebChatStore) DeleteAttachment(ctx context.Context, id string) error {
	const query = `DELETE FROM webchat_attachment WHERE id = $1`
	_, err := s.db.ExecContext(ctx, query, id)
	if err != nil {
		return fmt.Errorf("webchat store: delete attachment: %w", err)
	}
	return nil
}

// LinkAttachmentToMessage associates an attachment with a message.
func (s *PgWebChatStore) LinkAttachmentToMessage(ctx context.Context, messageID, attachmentID string) error {
	const query = `
INSERT INTO webchat_message_attachment (message_id, attachment_id)
VALUES ($1, $2)
ON CONFLICT (message_id, attachment_id) DO NOTHING
`
	_, err := s.db.ExecContext(ctx, query, messageID, attachmentID)
	if err != nil {
		return fmt.Errorf("webchat store: link attachment: %w", err)
	}
	return nil
}

// ListMessageIDsForAttachment returns up to limit IDs of messages the
// attachment is linked to, in ID order.
func (s *PgWebChatStore) ListMessageIDsForAttachment(ctx context.Context, attachmentID string, limit int) ([]string, error) {
	const query = `
SELECT message_id FROM webchat_message_attachment
WHERE attachment_id = $1
ORDER BY message_id
LIMIT $2
`
	rows, err := s.db.QueryContext(ctx, query, attachmentID, limit)
	if err != nil {
		return nil, fmt.Errorf("webchat store: list messages for attachment: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("webchat store: scan message for attachment: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("webchat store: list messages for attachment: %w", err)
	}
	return ids, nil
}

// GetAttachmentsByMessage returns all attachments linked to a message.
func (s *PgWebChatStore) GetAttachmentsByMessage(ctx context.Context, messageID string) ([]AttachmentMeta, error) {
	const query = `
SELECT a.id, a.project_id, a.filename, a.mime_type, a.size, a.uploaded_by, a.created_at
FROM webchat_attachment a
JOIN webchat_message_attachment ma ON ma.attachment_id = a.id
WHERE ma.message_id = $1
`
	rows, err := s.db.QueryContext(ctx, query, messageID)
	if err != nil {
		return nil, fmt.Errorf("webchat store: get message attachments: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var result []AttachmentMeta
	for rows.Next() {
		var meta AttachmentMeta
		if err := rows.Scan(&meta.ID, &meta.ProjectID, &meta.Filename, &meta.MimeType,
			&meta.Size, &meta.UploadedBy, &meta.CreatedAt); err != nil {
			return nil, fmt.Errorf("webchat store: scan attachment: %w", err)
		}
		result = append(result, meta)
	}
	return result, rows.Err()
}

// GetAttachmentsByMessages returns attachments for multiple messages in a
// single IN (...) query, keyed by message ID. This replaces per-message
// loops in the history endpoint to avoid N+1 queries.
func (s *PgWebChatStore) GetAttachmentsByMessages(ctx context.Context, messageIDs []string) (map[string][]AttachmentMeta, error) {
	if len(messageIDs) == 0 {
		return nil, nil
	}

	placeholders := make([]string, len(messageIDs))
	args := make([]interface{}, len(messageIDs))
	for i, id := range messageIDs {
		placeholders[i] = fmt.Sprintf("$%d", i+1)
		args[i] = id
	}

	query := fmt.Sprintf(`
SELECT ma.message_id, a.id, a.project_id, a.filename, a.mime_type, a.size, a.uploaded_by, a.created_at
FROM webchat_attachment a
JOIN webchat_message_attachment ma ON ma.attachment_id = a.id
WHERE ma.message_id IN (%s)
`, strings.Join(placeholders, ","))

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("webchat store: get messages attachments: %w", err)
	}
	defer func() { _ = rows.Close() }()

	result := make(map[string][]AttachmentMeta)
	for rows.Next() {
		var messageID string
		var meta AttachmentMeta
		if err := rows.Scan(&messageID, &meta.ID, &meta.ProjectID, &meta.Filename, &meta.MimeType,
			&meta.Size, &meta.UploadedBy, &meta.CreatedAt); err != nil {
			return nil, fmt.Errorf("webchat store: scan attachment: %w", err)
		}
		result[messageID] = append(result[messageID], meta)
	}
	return result, rows.Err()
}

// ---------------------------------------------------------------------------
// Phase-3: message extension methods (Postgres)
// ---------------------------------------------------------------------------

// SetMessageReplyTo upserts the reply_to_id for a message.
func (s *PgWebChatStore) SetMessageReplyTo(ctx context.Context, messageID, replyToID string) error {
	const query = `
INSERT INTO webchat_message_ext (message_id, reply_to_id)
VALUES ($1, $2)
ON CONFLICT (message_id)
DO UPDATE SET reply_to_id = EXCLUDED.reply_to_id
`
	_, err := s.db.ExecContext(ctx, query, messageID, replyToID)
	if err != nil {
		return fmt.Errorf("webchat store: set message reply_to: %w", err)
	}
	return nil
}

// GetMessageExt returns the extension row for a single message.
func (s *PgWebChatStore) GetMessageExt(ctx context.Context, messageID string) (*WebChatMessageExt, error) {
	const query = `SELECT message_id, reply_to_id, edited_at, deleted_at FROM webchat_message_ext WHERE message_id = $1`
	var ext WebChatMessageExt
	var replyToID sql.NullString
	var editedAt, deletedAt sql.NullTime
	err := s.db.QueryRowContext(ctx, query, messageID).Scan(&ext.MessageID, &replyToID, &editedAt, &deletedAt)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, fmt.Errorf("webchat store: get message ext: %w", err)
	}
	ext.ReplyToID = replyToID.String
	if editedAt.Valid {
		ext.EditedAt = &editedAt.Time
	}
	if deletedAt.Valid {
		ext.DeletedAt = &deletedAt.Time
	}
	return &ext, nil
}

// GetMessageExts returns extension rows for multiple messages in a single query.
func (s *PgWebChatStore) GetMessageExts(ctx context.Context, messageIDs []string) (map[string]*WebChatMessageExt, error) {
	if len(messageIDs) == 0 {
		return nil, nil
	}
	placeholders := make([]string, len(messageIDs))
	args := make([]interface{}, len(messageIDs))
	for i, id := range messageIDs {
		placeholders[i] = fmt.Sprintf("$%d", i+1)
		args[i] = id
	}
	query := `SELECT message_id, reply_to_id, edited_at, deleted_at FROM webchat_message_ext WHERE message_id IN (` + strings.Join(placeholders, ",") + `)`
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("webchat store: get message exts: %w", err)
	}
	defer func() { _ = rows.Close() }()

	result := make(map[string]*WebChatMessageExt, len(messageIDs))
	for rows.Next() {
		var ext WebChatMessageExt
		var replyToID sql.NullString
		var editedAt, deletedAt sql.NullTime
		if err := rows.Scan(&ext.MessageID, &replyToID, &editedAt, &deletedAt); err != nil {
			return nil, fmt.Errorf("webchat store: scan message ext: %w", err)
		}
		ext.ReplyToID = replyToID.String
		if editedAt.Valid {
			ext.EditedAt = &editedAt.Time
		}
		if deletedAt.Valid {
			ext.DeletedAt = &deletedAt.Time
		}
		result[ext.MessageID] = &ext
	}
	return result, rows.Err()
}

// SetMessageEdited marks a message as edited at the given time.
func (s *PgWebChatStore) SetMessageEdited(ctx context.Context, messageID string, editedAt time.Time) error {
	const query = `
INSERT INTO webchat_message_ext (message_id, edited_at)
VALUES ($1, $2)
ON CONFLICT (message_id)
DO UPDATE SET edited_at = EXCLUDED.edited_at
`
	_, err := s.db.ExecContext(ctx, query, messageID, editedAt)
	if err != nil {
		return fmt.Errorf("webchat store: set message edited: %w", err)
	}
	return nil
}

// SetMessageDeleted marks a message as soft-deleted at the given time,
// removing its mentions and stars in the same transaction
// (markMessageDeletedTx).
func (s *PgWebChatStore) SetMessageDeleted(ctx context.Context, messageID string, deletedAt time.Time) error {
	_, _, err := s.markMessageDeletedTx(ctx, messageID, deletedAt)
	return err
}

// UpdateMessageContent updates the content (msg column) of a message in the
// Ent messages table using raw SQL. This bypasses the Ent ORM intentionally
// because the webchat layer must not import the ent package.
func (s *PgWebChatStore) UpdateMessageContent(ctx context.Context, messageID, content string) error {
	messagesTable, err := s.table(ctx, "messages")
	if err != nil {
		return err
	}
	query := `UPDATE ` + messagesTable + ` SET msg = $1 WHERE id = $2`
	res, err := s.db.ExecContext(ctx, query, content, messageID)
	if err != nil {
		return fmt.Errorf("webchat store: update message content: %w", err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return fmt.Errorf("webchat store: message %s not found", messageID)
	}
	return nil
}

// ---------------------------------------------------------------------------
// DM-to-Space Promotion methods (Postgres)
// ---------------------------------------------------------------------------

// UpdateThreadID re-keys all messages from oldThreadID to newThreadID.
func (s *PgWebChatStore) UpdateThreadID(ctx context.Context, oldThreadID, newThreadID string) (int, error) {
	messagesTable, err := s.table(ctx, "messages")
	if err != nil {
		return 0, err
	}
	query := `UPDATE ` + messagesTable + ` SET thread_id = $1 WHERE thread_id = $2`
	res, err := s.db.ExecContext(ctx, query, newThreadID, oldThreadID)
	if err != nil {
		return 0, fmt.Errorf("webchat store: update thread_id: %w", err)
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// SoftDeleteDM atomically soft-deletes a native DM's live conversation row,
// removes its thread-group membership, and clears its webchat_dm,
// webchat_read_state, and webchat_mention rows.
func (s *PgWebChatStore) SoftDeleteDM(ctx context.Context, dmKey, expectConvID string, inactiveBefore *time.Time) (string, error) {
	hasConv, err := s.hasConversationsTable(ctx)
	if err != nil {
		return "", err
	}
	var conversationsTable string
	if hasConv {
		conversationsTable, err = s.table(ctx, "conversations")
		if err != nil {
			return "", err
		}
	}
	hasTGM, err := s.tableExists(ctx, "thread_group_members")
	if err != nil {
		return "", err
	}
	var tgmTable string
	if hasTGM {
		tgmTable, err = s.table(ctx, "thread_group_members")
		if err != nil {
			return "", err
		}
	}

	tx, err := txdiag.BeginTx(ctx, s.db, nil)
	if err != nil {
		return "", fmt.Errorf("webchat store: soft-delete DM begin tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	var convID string
	if hasConv {
		var id string
		var lastActivity sql.NullTime
		var err error
		if expectConvID != "" {
			err = tx.QueryRowContext(ctx,
				`SELECT id::text, last_activity_at FROM `+conversationsTable+`
				  WHERE id = $1::uuid AND surface = 'native' AND external_ref = $2 AND deleted_at IS NULL
				  FOR UPDATE`,
				expectConvID, dmKey).Scan(&id, &lastActivity)
		} else {
			err = tx.QueryRowContext(ctx,
				`SELECT id::text, last_activity_at FROM `+conversationsTable+`
				  WHERE surface = 'native' AND external_ref = $1 AND deleted_at IS NULL
				  FOR UPDATE`,
				dmKey).Scan(&id, &lastActivity)
		}
		switch {
		case err == nil:
			if inactiveBefore != nil {
				if !lastActivity.Valid || !lastActivity.Time.Before(*inactiveBefore) {
					return "", ErrLifecycleSkipped
				}
			}
			now := time.Now().UTC().Truncate(time.Microsecond)
			res, err := tx.ExecContext(ctx,
				`UPDATE `+conversationsTable+` SET deleted_at = $1 WHERE id = $2::uuid AND deleted_at IS NULL`,
				now, id)
			if err != nil {
				return "", fmt.Errorf("webchat store: soft-delete DM conversation: %w", err)
			}
			if n, _ := res.RowsAffected(); n == 0 {
				if expectConvID != "" {
					return "", store.ErrNotFound
				}
				if inactiveBefore != nil {
					return "", ErrLifecycleSkipped
				}
			}
			convID = id
		case errors.Is(err, sql.ErrNoRows):
			if expectConvID != "" {
				return "", store.ErrNotFound
			}
			if inactiveBefore != nil {
				return "", ErrLifecycleSkipped
			}
		default:
			return "", fmt.Errorf("webchat store: soft-delete DM lookup: %w", err)
		}
	} else {
		if expectConvID != "" {
			return "", store.ErrNotFound
		}
		if inactiveBefore != nil {
			return "", ErrLifecycleSkipped
		}
	}

	if convID != "" && hasTGM {
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM `+tgmTable+` WHERE conversation_id = $1::uuid`, convID); err != nil {
			return "", fmt.Errorf("webchat store: soft-delete DM thread group members: %w", err)
		}
	}

	if _, err := tx.ExecContext(ctx,
		`DELETE FROM webchat_dm WHERE conversation_key = $1`, dmKey); err != nil {
		return "", fmt.Errorf("webchat store: soft-delete DM registry: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM webchat_read_state WHERE conversation_key = $1`, dmKey); err != nil {
		return "", fmt.Errorf("webchat store: soft-delete DM read state: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM webchat_mention WHERE conversation_key = $1`, dmKey); err != nil {
		return "", fmt.Errorf("webchat store: soft-delete DM mentions: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return "", fmt.Errorf("webchat store: soft-delete DM commit: %w", err)
	}
	return convID, nil
}

// MigrateReadState re-keys all webchat_read_state rows from oldKey to newKey.
func (s *PgWebChatStore) MigrateReadState(ctx context.Context, oldKey, newKey string) error {
	const query = `UPDATE webchat_read_state SET conversation_key = $1 WHERE conversation_key = $2`
	_, err := s.db.ExecContext(ctx, query, newKey, oldKey)
	if err != nil {
		return fmt.Errorf("webchat store: migrate read state: %w", err)
	}
	return nil
}

// PromoteDM atomically promotes a DM conversation into a space thread.
// When ConversationID is set on topic, a linked conversations row is also created.
func (s *PgWebChatStore) PromoteDM(ctx context.Context, topic WebChatTopic, keys PromoteKeys) (*WebChatTopic, error) {
	dmKey := keys.DMKey
	directConvID := keys.DirectConversationID
	// DEF-96 / DEF-89 pattern: when no ConversationID is provided, generate one
	// unconditionally. Matches pg CreateTopic at webchannel_store_postgres.go:328-330:
	// Postgres migrations guarantee the conversations table, so the sqlite
	// hasConversationsTable() gate is unnecessary here.
	if topic.ConversationID == "" {
		topic.ConversationID = uuid.New().String()
	}

	// DEF-157: derive the canonical external_ref for the promoted topic's
	// conversation before BeginTx — U-TX-1.
	extRef, err := messaging.ThreadConversationExternalRef(topic.ProjectID, topic.ID)
	if err != nil {
		return nil, fmt.Errorf("webchat store: derive conversation key for promoted topic %s: %w", topic.ID, err)
	}
	conversationsTable, err := s.table(ctx, "conversations")
	if err != nil {
		return nil, err
	}
	messagesTable, err := s.table(ctx, "messages")
	if err != nil {
		return nil, err
	}
	tx, err := txdiag.BeginTx(ctx, s.db, nil)
	if err != nil {
		return nil, fmt.Errorf("webchat store: begin promote tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	// Step 1: Create topic
	var defaultAgent interface{}
	if topic.DefaultAgent != "" {
		defaultAgent = topic.DefaultAgent
	}
	var convID interface{}
	if topic.ConversationID != "" {
		convID = topic.ConversationID
	}
	_, err = tx.ExecContext(ctx,
		`INSERT INTO webchat_topic (id, project_id, name, is_general, default_agent,
		 conversation_id, created_by, created_at, last_activity_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
		topic.ID, topic.ProjectID, topic.Name, topic.IsGeneral,
		defaultAgent, convID, topic.CreatedBy,
		topic.CreatedAt, topic.LastActivityAt)
	if err != nil {
		return nil, fmt.Errorf("webchat store: create topic in promote: %w", err)
	}

	// Step 1b: Create linked conversation if ConversationID is set.
	if topic.ConversationID != "" {
		// DEF-36: group conversations do NOT populate the participant listing index.
		// Group conversation participants are derived from project membership, not
		// from an explicit participant table. The participant table is a listing
		// index, NEVER the access authority (design doc §2.4.2.1).
		//
		// Review round 1 finding #4: also seed default_agent_id from
		// topic.DefaultAgentID (NULL when empty) — same as CreateTopic's mint
		// branch — so a promoted DM doesn't start with a topic default that
		// has no conversation-side counterpart. The bound parameter is
		// inferred as uuid, same as id/project_id above; no cast needed.
		var defaultAgentID interface{}
		if topic.DefaultAgentID != "" {
			defaultAgentID = topic.DefaultAgentID
		}
		_, err = tx.ExecContext(ctx,
			`INSERT INTO `+conversationsTable+` (id, project_id, kind, surface, external_ref, parent_ref, display_name, default_agent_id, drift_state, last_activity_at, created_at)
			 VALUES ($1, $2, 'group', 'native', $3, '', $4, $5, 'active', $6, $7)`,
			topic.ConversationID, topic.ProjectID, extRef, topic.Name, defaultAgentID, topic.CreatedAt, topic.CreatedAt)
		if err != nil {
			return nil, fmt.Errorf("webchat store: create conversation in promote: %w", err)
		}
	}

	// Step 2: Re-key all messages — set thread_id AND conversation_id in a
	// single UPDATE so there is no window where one has moved and the other
	// has not.
	//
	// The WHERE uses two arms:
	//   1. conversation_id = directConvID (modern population — 99.7% of DM rows)
	//   2. thread_id = dmKey (legacy arm — pre-conversation-stamp rows)
	// NULLIF($N, '')::uuid on arm 1 turns an empty directConvID into NULL so it
	// never matches, preventing it from matching every unstamped message on the
	// hub (design §3.1 C2), while keeping the conversation_id uuid comparison
	// sargable for index usage.
	//
	// C2a guard: if topic.ConversationID is empty, set only thread_id to
	// avoid blanking conversation_id on moved rows (design §3.1 C2a).
	var res sql.Result
	if topic.ConversationID != "" {
		// Clear conversation_seq while moving rows so merged arms never
		// carry duplicate or stale sequences, then immediately re-allocate
		// contiguous seqs in (created, id) order and update
		// conversations.last_message_seq in the same tx (ptone/scion#8136).
		res, err = tx.ExecContext(ctx,
			`UPDATE `+messagesTable+` SET thread_id = $1, conversation_id = $2, conversation_seq = NULL
			 WHERE conversation_id = NULLIF($3, '')::uuid
			    OR thread_id = $4`,
			topic.ID, topic.ConversationID,
			directConvID,
			dmKey)
		if err != nil {
			return nil, fmt.Errorf("webchat store: re-key messages in promote: %w", err)
		}
		if _, err = entadapter.BackfillConversationSeqInTx(ctx, tx, true, messagesTable, conversationsTable, topic.ConversationID); err != nil {
			return nil, fmt.Errorf("webchat store: re-sequence promoted messages: %w", err)
		}
	} else {
		res, err = tx.ExecContext(ctx,
			`UPDATE `+messagesTable+` SET thread_id = $1
			 WHERE conversation_id = NULLIF($2, '')::uuid
			    OR thread_id = $3`,
			topic.ID,
			directConvID,
			dmKey)
	}
	if err != nil {
		return nil, fmt.Errorf("webchat store: re-key messages in promote: %w", err)
	}

	// Step 2b: Stars follow the messages actually moved (both arms above):
	// the new topic is the only conversation with thread_id = topic.ID, so
	// this join selects exactly the re-keyed rows. It is a new statement
	// after the re-key, so a star added by a request that held a moved
	// row's lock first (AddMessageStar locks it) is seen and moved too.
	// Owner, message and save time stay; access is checked on every read.
	if _, err = tx.ExecContext(ctx,
		`UPDATE webchat_message_star SET conversation_key = $1, project_id = $2
		 WHERE message_id IN (SELECT id::text FROM `+messagesTable+` WHERE thread_id = $3)`,
		topic.ID, NullableString(topic.ProjectID), topic.ID); err != nil {
		return nil, fmt.Errorf("webchat store: move stars in promote: %w", err)
	}

	// Step 2c: Reactions follow the messages actually moved in the same
	// transaction so denormalized conversation_key, conversation_id, and
	// project_id stay aligned with the promoted topic.
	if _, err = tx.ExecContext(ctx,
		`UPDATE webchat_message_reaction
		 SET conversation_key = $1,
		     conversation_id = CASE WHEN $2 <> '' THEN $2 ELSE conversation_id END,
		     project_id = $3
		 WHERE message_id IN (SELECT id::text FROM `+messagesTable+` WHERE thread_id = $4)`,
		topic.ID, topic.ConversationID, NullableString(topic.ProjectID), topic.ID); err != nil {
		return nil, fmt.Errorf("webchat store: move reactions in promote: %w", err)
	}

	// Step 3: Migrate read state
	_, err = tx.ExecContext(ctx,
		`UPDATE webchat_read_state SET conversation_key = $1 WHERE conversation_key = $2`,
		topic.ID, dmKey)
	if err != nil {
		return nil, fmt.Errorf("webchat store: migrate read state in promote: %w", err)
	}

	// Step 4: Delete DM registry
	_, err = tx.ExecContext(ctx,
		`DELETE FROM webchat_dm WHERE conversation_key = $1`,
		dmKey)
	if err != nil {
		return nil, fmt.Errorf("webchat store: delete DM in promote: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("webchat store: commit promote tx: %w", err)
	}

	// Populate topic with the message count for the response
	n, _ := res.RowsAffected()
	topic.MessageCount = int(n)
	return &topic, nil
}

// CountPendingMessages returns the number of messages with dispatch_state='pending'
// for the given conversation_id.
func (s *PgWebChatStore) CountPendingMessages(ctx context.Context, conversationID string) (int, error) {
	if conversationID == "" {
		return 0, nil
	}
	messagesTable, err := s.table(ctx, "messages")
	if err != nil {
		return 0, err
	}
	var count int
	err = s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM `+messagesTable+` WHERE conversation_id = `+pgUUIDText("$1::text")+` AND dispatch_state = 'pending'`,
		strings.ToLower(conversationID)).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("webchat store: count pending messages: %w", err)
	}
	return count, nil
}

// CountMessages returns the number of messages for the given conversation_id.
func (s *PgWebChatStore) CountMessages(ctx context.Context, conversationID string) (int, error) {
	if conversationID == "" {
		return 0, nil
	}
	messagesTable, err := s.table(ctx, "messages")
	if err != nil {
		return 0, err
	}
	var count int
	err = s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM `+messagesTable+` WHERE conversation_id = `+pgUUIDText("$1::text"),
		strings.ToLower(conversationID)).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("webchat store: count messages: %w", err)
	}
	return count, nil
}

// pgTableExistsQuery reports whether a table exists in the given schema.
// The schema filter matters on databases with more than one schema: a
// same-named table in another schema must not count as present. Callers
// pass the store's resolved current schema, which is where Init creates the
// webchat_* tables, where Ent's schema migration creates its tables (it
// inspects and creates tables in CURRENT_SCHEMA()), and what the store's
// qualified statements (see table) name.
const pgTableExistsQuery = `SELECT EXISTS (
	SELECT 1 FROM information_schema.tables
	WHERE table_schema = $1 AND table_name = $2
)`

// pgTableExists reports whether table exists in schema. All table-existence
// checks in the Postgres web chat store go through here (via
// PgWebChatStore.tableExists) so the schema rule cannot drift between call
// sites. A failed query is returned as an error, never as "absent".
func pgTableExists(ctx context.Context, db *sql.DB, schema, table string) (bool, error) {
	var exists bool
	if err := db.QueryRowContext(ctx, pgTableExistsQuery, schema, table).Scan(&exists); err != nil {
		return false, fmt.Errorf("webchat store: check table %s exists: %w", table, err)
	}
	return exists, nil
}

// tableExists reports whether table exists in the store's current schema.
func (s *PgWebChatStore) tableExists(ctx context.Context, table string) (bool, error) {
	schema, err := s.currentSchema(ctx)
	if err != nil {
		return false, err
	}
	return pgTableExists(ctx, s.db, schema, table)
}

// pgColumnExistsQuery reports whether a column exists on a table in the given
// schema, using the same single-schema rule as pgTableExistsQuery.
const pgColumnExistsQuery = `SELECT EXISTS (
	SELECT 1 FROM information_schema.columns
	WHERE table_schema = $1 AND table_name = $2 AND column_name = $3
)`

// pgTableColumnExists reports whether column exists on table in schema.
func pgTableColumnExists(ctx context.Context, db *sql.DB, schema, table, column string) (bool, error) {
	var exists bool
	if err := db.QueryRowContext(ctx, pgColumnExistsQuery, schema, table, column).Scan(&exists); err != nil {
		return false, fmt.Errorf("webchat store: check column %s.%s exists: %w", table, column, err)
	}
	return exists, nil
}

// columnExists reports whether column exists on table in the store's current schema.
func (s *PgWebChatStore) columnExists(ctx context.Context, table, column string) (bool, error) {
	schema, err := s.currentSchema(ctx)
	if err != nil {
		return false, err
	}
	return pgTableColumnExists(ctx, s.db, schema, table, column)
}

// addThreadIDIndex creates an index on messages.thread_id for query performance.
func (s *PgWebChatStore) addThreadIDIndex() error {
	done, err := s.migrationCompleted("thread_id_index")
	if err != nil {
		return err
	}
	if done {
		return nil
	}

	// As in migrateThreadIDs: with no messages table there is nothing to
	// index, so leave the migration unrecorded for the next Init.
	tableExists, err := s.tableExists(context.Background(), "messages")
	if err != nil {
		return err
	}
	if !tableExists {
		slog.Debug("Webchat thread_id index deferred: messages table does not exist yet")
		return nil
	}
	messagesTable, err := s.table(context.Background(), "messages")
	if err != nil {
		return err
	}

	_, err = s.db.Exec(`CREATE INDEX IF NOT EXISTS idx_messages_thread_id ON ` + messagesTable + ` (thread_id)`)
	if err != nil {
		return fmt.Errorf("create thread_id index: %w", err)
	}
	return s.markMigrationCompleted("thread_id_index")
}

// pgUUIDShapeRegex is a quoted SQL literal for the case-insensitive (~*)
// UUID shape test. Every text-to-uuid cast on webchat columns runs only
// inside a CASE on this test, so a non-UUID value maps to NULL instead of
// failing the query.
const pgUUIDShapeRegex = `'^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'`

// RecordMentions stores one mention row per user for messageID.
func (s *PgWebChatStore) RecordMentions(ctx context.Context, conversationKey, messageID string, userIDs []string) error {
	if conversationKey == "" || messageID == "" || len(userIDs) == 0 {
		return nil
	}
	const query = `
INSERT INTO webchat_mention (user_id, conversation_key, message_id)
VALUES ($1, $2, $3)
ON CONFLICT (message_id, user_id) DO NOTHING
`
	// One transaction for the whole batch: a single commit instead of an
	// implicit one per row, and the batch lands atomically.
	tx, err := txdiag.BeginTx(ctx, s.db, nil)
	if err != nil {
		return fmt.Errorf("webchat store: record mentions begin tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck
	for _, userID := range userIDs {
		if userID == "" {
			continue
		}
		if _, err := tx.ExecContext(ctx, query, userID, conversationKey, messageID); err != nil {
			return fmt.Errorf("webchat store: record mention: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("webchat store: record mentions commit: %w", err)
	}
	return nil
}

// UnreadMentionKeys returns the conversations in conversationKeys where
// userID has a recorded mention after its own read watermark, in one query.
//
// messages.id is a UUID column while the webchat tables hold text. Both
// casts sit inside a CASE on the UUID shape (Postgres does not promise OR
// evaluation order), and the join can still use the messages primary key.
// A non-UUID mention message_id maps to NULL and joins nothing, so the row
// is ignored instead of failing the caller's thread list. Mark-unread may
// leave the watermark empty, and an empty or malformed watermark must read
// as "no watermark", not fail the query.
func (s *PgWebChatStore) UnreadMentionKeys(ctx context.Context, userID string, conversationKeys []string) (map[string]bool, error) {
	out := make(map[string]bool)
	if userID == "" || len(conversationKeys) == 0 {
		return out, nil
	}
	placeholders := make([]string, len(conversationKeys))
	args := make([]interface{}, 0, len(conversationKeys)+1)
	args = append(args, userID)
	for i, key := range conversationKeys {
		placeholders[i] = fmt.Sprintf("$%d", i+2)
		args = append(args, key)
	}
	messagesTable, err := s.table(ctx, "messages")
	if err != nil {
		return nil, err
	}
	query := fmt.Sprintf(`
SELECT DISTINCT wm.conversation_key
  FROM webchat_mention wm
  JOIN %[1]s m ON m.id = (CASE
        WHEN wm.message_id ~* `+pgUUIDShapeRegex+`
        THEN wm.message_id::uuid END)
  LEFT JOIN webchat_read_state rs
         ON rs.user_id = wm.user_id AND rs.conversation_key = wm.conversation_key
  LEFT JOIN %[1]s lr ON lr.id = (CASE
        WHEN rs.last_read_message_id ~* `+pgUUIDShapeRegex+`
        THEN rs.last_read_message_id::uuid END)
 WHERE wm.user_id = $1 AND wm.conversation_key IN (%[2]s)
   AND (lr.id IS NULL OR m.created > lr.created
        OR (m.created = lr.created AND m.id > lr.id))
`, messagesTable, strings.Join(placeholders, ","))
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("webchat store: unread mentions: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return nil, fmt.Errorf("webchat store: scan unread mention: %w", err)
		}
		out[key] = true
	}
	return out, rows.Err()
}
