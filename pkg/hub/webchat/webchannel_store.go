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
	"sync/atomic"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/messaging"
	"github.com/GoogleCloudPlatform/scion/pkg/observability/txdiag"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/storedtime"
	"github.com/google/uuid"
)

// WebChatStore is the single access point for all webchat_* tables.
// All webchat state goes through this interface — no scattered raw SQL.
//
// Tables are created with CREATE TABLE IF NOT EXISTS at Init time,
// following the same convention as Discord and Telegram integrations
// (see extras/scion-discord/internal/discord/store.go). They are NOT
// Ent entities — this keeps the Ent migration graph clean and preserves
// the option to extract native chat into a plugin binary later.
//
// Two implementations exist — one per dialect:
//   - SqliteWebChatStore  (this file)       — uses ? placeholders, TEXT/INTEGER DDL
//   - PgWebChatStore      (webchannel_store_postgres.go) — uses $N placeholders, TIMESTAMPTZ/BOOLEAN DDL
//
// This mirrors the Discord store split
// (extras/scion-discord/internal/discord/store.go vs store_postgres.go).
type WebChatStore interface {
	// Init creates the webchat_* tables if they do not exist.
	Init() error

	// TouchThread upserts the thread watermark for (user, project, agent).
	// This is called from Publish on every message that passes through
	// the web spoke, so the rail endpoint (Phase 5) can do a single
	// indexed read instead of an aggregate query.
	TouchThread(ctx context.Context, userID, projectID, agentID, messageID string, activityAt time.Time) error

	// RecordChannel upserts reply-affinity context for (user, project, agent).
	// Records the last channel a message was seen on, so the hub can route
	// untagged replies back to the channel the user last spoke from.
	RecordChannel(ctx context.Context, userID, projectID, agentID, channel string, messageAt time.Time) error

	// GetLastChannel returns the last channel recorded for (user, project, agent),
	// or "" if no row exists. Used for reply affinity: when an agent sends an
	// untagged reply, the hub checks here to route to the channel the user last
	// spoke from.
	GetLastChannel(ctx context.Context, userID, projectID, agentID string) (string, error)

	// GetThreadPrefs returns the display preferences for a (user, project, agent) thread.
	// Returns default prefs (visibility_mode = "conversation") if no row exists.
	GetThreadPrefs(ctx context.Context, userID, projectID, agentID string) (ThreadPrefs, error)

	// SetThreadPrefs upserts the display preferences for a (user, project, agent) thread.
	SetThreadPrefs(ctx context.Context, userID, projectID, agentID string, prefs ThreadPrefs) error

	// GetThreads returns thread watermarks for the given user and project,
	// ordered by last_activity_at descending, limited to `limit` rows.
	// The wave-1 thread-rail route this backed is gone; the remaining
	// caller is a test that reads back TouchThread's watermark write.
	GetThreads(ctx context.Context, userID, projectID string, limit int) ([]WebChatThread, error)

	// --- Wave-2 Topic methods ---

	// GetTopicConversationID returns the conversation_id for a webchat topic.
	// Returns ("", store.ErrNotFound) if the topic does not exist or is soft-deleted.
	// Returns ("", nil) if the topic exists but has no conversation_id yet.
	//
	// Not scoped to a project: do not use it to resolve a caller-supplied
	// thread or key; use GetTopicConversationIDInProject.
	GetTopicConversationID(ctx context.Context, topicID string) (string, error)

	// GetTopicConversationIDIncludingDeleted returns the conversation_id for a
	// webchat topic regardless of its deletion state.
	//
	// Not scoped to a project: do not use it to resolve a caller-supplied
	// thread or key; use GetTopicConversationIDIncludingDeletedInProject.
	GetTopicConversationIDIncludingDeleted(ctx context.Context, topicID string) (string, error)

	// GetTopicConversationIDInProject and
	// GetTopicConversationIDIncludingDeletedInProject are the same lookups
	// for a topic of projectID only (messaging.TopicConversationLookup).
	GetTopicConversationIDInProject(ctx context.Context, projectID, topicID string) (string, error)
	GetTopicConversationIDIncludingDeletedInProject(ctx context.Context, projectID, topicID string) (string, error)

	// CreateTopic inserts a new topic. Returns an error on name conflict
	// within the same project.
	CreateTopic(ctx context.Context, topic WebChatTopic) error

	// GetTopic returns a topic by ID. Returns nil if not found or soft-deleted.
	GetTopic(ctx context.Context, topicID string) (*WebChatTopic, error)

	// GetTopicIncludingDeleted returns a topic by ID regardless of deletion
	// state. Returns nil if not found.
	GetTopicIncludingDeleted(ctx context.Context, topicID string) (*WebChatTopic, error)

	// ListTopics returns all non-deleted topics for a project (including
	// archived topics), ordered by last_activity_at DESC. It creates nothing;
	// EnsureGeneralTopic is what creates a project's #general topic.
	ListTopics(ctx context.Context, projectID string) ([]WebChatTopic, error)

	// ListTopicsWithFilter returns non-deleted topics for a project, filtered
	// by their linked conversation's archived state ("exclude" default |
	// "include" | "only"), ordered by last_activity_at DESC.
	ListTopicsWithFilter(ctx context.Context, projectID string, archived store.ArchivedFilter) ([]WebChatTopic, error)

	// ListTopicsIncludingDeleted returns all topics (including soft-deleted
	// ones) for a project, ordered by last_activity_at DESC.
	ListTopicsIncludingDeleted(ctx context.Context, projectID string) ([]WebChatTopic, error)

	// ListTopicsIncludingDeletedForProjects returns all topics (including
	// soft-deleted ones) for the requested projects, keyed by project ID and
	// ordered within each project by last_activity_at DESC. Queries are chunked
	// at 500 project IDs. Empty projectIDs returns (nil, nil) without querying.
	ListTopicsIncludingDeletedForProjects(ctx context.Context, projectIDs []string) (map[string][]WebChatTopic, error)

	// ListTopicsByProjects returns all non-deleted topics (including archived
	// topics) of every project in projectIDs in one query: the union of
	// ListTopics over those projects, ordered by project_id and then
	// last_activity_at DESC. It creates nothing. Callers bound len(projectIDs)
	// to stay under the driver's bind-parameter limit.
	ListTopicsByProjects(ctx context.Context, projectIDs []string) ([]WebChatTopic, error)

	// ListTopicsByProjectsWithFilter returns non-deleted topics for several
	// projects, filtered by their linked conversation's archived state
	// ("exclude" default | "include" | "only").
	ListTopicsByProjectsWithFilter(ctx context.Context, projectIDs []string, archived store.ArchivedFilter) ([]WebChatTopic, error)

	// UpdateTopic applies partial updates (rename, set/clear default_agent).
	UpdateTopic(ctx context.Context, topicID string, updates TopicUpdate) error

	// DeleteTopic soft-deletes a topic (sets deleted_at). Returns ErrLastThread
	// if it is the last remaining thread in the project.
	DeleteTopic(ctx context.Context, topicID string) error

	// DeleteTopicWithOptions soft-deletes a topic and its linked conversation
	// in one transaction, optionally enforcing the archived-aware last-active-
	// thread rule and an inactivity predicate.
	DeleteTopicWithOptions(ctx context.Context, topicID string, opts DeleteTopicOptions) error

	// ArchiveTopicGuarded sets (at != nil) or clears (at == nil) archived_at on
	// the topic's linked conversation in a transaction holding the project
	// topic lock. Archiving enforces the last-active-thread rule (ErrLastThread)
	// and preserves an existing archived_at timestamp idempotently. Returns
	// ErrConversationNotLinked if the topic has no linked conversation_id.
	ArchiveTopicGuarded(ctx context.Context, topicID string, at *time.Time, inactiveBefore *time.Time) error

	// TouchTopicActivity updates last_message_id and last_activity_at.
	TouchTopicActivity(ctx context.Context, topicID, messageID string) error

	// EnsureGeneralTopic idempotently creates the #general topic for a project.
	// Returns the topic ID (existing or new) and a boolean indicating
	// whether a new topic was actually created (false when the topic
	// already existed and the INSERT was a no-op).
	EnsureGeneralTopic(ctx context.Context, projectID, createdBy string) (string, bool, error)

	// --- Wave-2 Read-state methods ---

	// GetReadState returns the read state for a user+conversation pair.
	// Returns nil if no row exists.
	GetReadState(ctx context.Context, userID, conversationKey string) (*WebChatReadState, error)

	// SetReadState upserts the read watermark for a user+conversation pair.
	SetReadState(ctx context.Context, userID, conversationKey, messageID string) error

	// GetReadStates returns read states for a user across multiple conversations.
	GetReadStates(ctx context.Context, userID string, conversationKeys []string) ([]WebChatReadState, error)

	// SetPinned updates the pinned flag for a user+conversation pair.
	SetPinned(ctx context.Context, userID, conversationKey string, pinned bool) error

	// SetMuted updates the muted flag for a user+conversation pair.
	SetMuted(ctx context.Context, userID, conversationKey string, muted bool) error

	// --- Wave-2 User-prefs methods ---

	// GetUserPrefs returns the user's rail preferences.
	// Returns defaults (activity sort) if no row exists.
	GetUserPrefs(ctx context.Context, userID string) (*WebChatUserPrefs, error)

	// SetUserPrefs upserts the user's rail preferences. When the write
	// changes thread_groups, it also clears thread_groups_migrated_at in the
	// same statement, so the personal groups are migrated again
	// (ptone/scion#4424, design section 5a). ThreadGroupsMigrated is ignored.
	SetUserPrefs(ctx context.Context, userID string, prefs WebChatUserPrefs) error

	// ListUserPrefsPendingThreadGroupMigration returns the rail preferences
	// whose personal thread groups still need the automatic migration to
	// project thread groups: thread_groups is non-empty and
	// thread_groups_migrated_at is NULL. Ordered by user ID.
	ListUserPrefsPendingThreadGroupMigration(ctx context.Context) ([]WebChatUserPrefs, error)

	// MarkUserPrefsThreadGroupsMigrated sets thread_groups_migrated_at and
	// writes newThreadOrder, but only if the row is still unmarked and its
	// thread_groups and thread_order still equal the values the migration
	// read (a compare-and-set). It reports whether the row was written; on
	// false, a concurrent write (a user-prefs PUT or another hub's pass)
	// won and the row is left for the next pass, if still unmarked.
	MarkUserPrefsThreadGroupsMigrated(ctx context.Context, userID, threadGroups, oldThreadOrder, newThreadOrder string) (bool, error)

	// --- Wave-2 DM methods ---

	// UpsertDM upserts a single participant row for a DM conversation.
	// Callers must invoke this once per participant (typically twice per
	// DM — one row per side).
	UpsertDM(ctx context.Context, dm WebChatDM) error

	// ListDMs returns all DM conversations for a participant.
	ListDMs(ctx context.Context, participantID string) ([]WebChatDM, error)

	// TouchDMActivity updates the last_message_id and last_activity_at
	// watermarks for a DM conversation (both participant rows).
	TouchDMActivity(ctx context.Context, conversationKey, messageID string) error

	// --- Wave-2 Search methods ---

	// SearchChatMessages performs a case-insensitive substring search across
	// web-channel messages. Results are ordered by created_at DESC with
	// keyset pagination via (created_at, id) cursor.
	SearchChatMessages(ctx context.Context, filter ChatSearchFilter) ([]ChatSearchResult, string, error)

	// --- Wave-2 Attachment methods (W7) ---

	// CreateAttachment inserts attachment metadata.
	CreateAttachment(ctx context.Context, meta AttachmentMeta) error

	// GetAttachment returns attachment metadata by ID.
	GetAttachment(ctx context.Context, id string) (*AttachmentMeta, error)

	// DeleteAttachment removes attachment metadata by ID.
	DeleteAttachment(ctx context.Context, id string) error

	// GetAttachmentsByMessage returns all attachments linked to a message.
	GetAttachmentsByMessage(ctx context.Context, messageID string) ([]AttachmentMeta, error)

	// GetAttachmentsByMessages returns attachments for multiple messages in a
	// single query, keyed by message ID. Replaces per-message loops in the
	// history endpoint to avoid N+1 queries.
	GetAttachmentsByMessages(ctx context.Context, messageIDs []string) (map[string][]AttachmentMeta, error)

	// LinkAttachmentToMessage associates an attachment with a message.
	//
	// A linked file downloads for every reader of the message
	// (canReadAttachment), so a caller may link only a file that either
	// passed send validation for that message (attachmentUsableIn: the
	// sender's own direct-message upload, or a file of the topic's project)
	// or belongs to the sending agent (hub ingest from its own project, or
	// attachmentOwnedBySender). Do not add a caller without one of these
	// checks.
	LinkAttachmentToMessage(ctx context.Context, messageID, attachmentID string) error
	// ListMessageIDsForAttachment returns up to limit IDs of messages the
	// attachment is linked to.
	ListMessageIDsForAttachment(ctx context.Context, attachmentID string, limit int) ([]string, error)

	// --- Phase-3 Message extension methods ---

	// SetMessageReplyTo records that messageID is a reply to replyToID.
	SetMessageReplyTo(ctx context.Context, messageID, replyToID string) error

	// GetMessageExt returns the extension row for a single message.
	// Returns nil if no row exists.
	GetMessageExt(ctx context.Context, messageID string) (*WebChatMessageExt, error)

	// GetMessageExts returns extension rows for multiple messages in a
	// single query, keyed by message ID. Missing rows are omitted.
	GetMessageExts(ctx context.Context, messageIDs []string) (map[string]*WebChatMessageExt, error)

	// SetMessageEdited marks a message as edited at the given time.
	SetMessageEdited(ctx context.Context, messageID string, editedAt time.Time) error

	// SetMessageDeleted marks a message as soft-deleted at the given time,
	// removing its mentions and stars in the same transaction.
	SetMessageDeleted(ctx context.Context, messageID string, deletedAt time.Time) error

	// UpdateMessageContent updates the content of a message in the Ent
	// messages table. This is used for edit operations.
	UpdateMessageContent(ctx context.Context, messageID, content string) error

	// --- DM-to-Space Promotion methods ---

	// PromoteDM atomically promotes a DM conversation into a space thread.
	// It creates the topic, re-keys messages and read state, and deletes
	// the DM registry rows — all within a single database transaction.
	// The re-key matches messages by conversation_id (modern population) OR by
	// thread_id (legacy arm for pre-stamp rows). Returns the created topic with
	// MessageCount populated.
	PromoteDM(ctx context.Context, topic WebChatTopic, keys PromoteKeys) (*WebChatTopic, error)

	// UpdateThreadID re-keys all messages from oldThreadID to newThreadID.
	// Returns the number of rows affected.
	UpdateThreadID(ctx context.Context, oldThreadID, newThreadID string) (int, error)

	// SoftDeleteDM atomically soft-deletes a native DM's live conversation row
	// (when present), removes its thread-group membership, and clears its
	// webchat_dm, webchat_read_state, and webchat_mention rows.
	//
	// If expectConvID is non-empty, only the live native conversation row with
	// that exact ID is tombstoned; if no live row matches (for example, a
	// concurrent delete already tombstoned it and a new message minted a fresh
	// conversation for the same key), the transaction rolls back and
	// store.ErrNotFound is returned without touching webchat_dm or the new row.
	//
	// If inactiveBefore is non-nil, the delete only proceeds when the live native
	// conversation row has last_activity_at < *inactiveBefore; otherwise the
	// transaction rolls back and ErrLifecycleSkipped is returned.
	//
	// A pre-conversation legacy DM with registry rows but no conversation row
	// (when expectConvID == "" and inactiveBefore == nil) still clears the
	// registry and returns "".
	SoftDeleteDM(ctx context.Context, dmKey, expectConvID string, inactiveBefore *time.Time) (convID string, err error)

	// MigrateReadState re-keys all webchat_read_state rows from oldKey to newKey.
	// Uses UPDATE rather than DELETE+INSERT to preserve pinned/muted flags.
	MigrateReadState(ctx context.Context, oldKey, newKey string) error

	// CountPendingMessages returns the number of messages with dispatch_state='pending'
	// for the given conversation_id. Used to check for in-flight agent dispatches before promotion.
	CountPendingMessages(ctx context.Context, conversationID string) (int, error)

	// CountMessages returns the number of messages for the given conversation_id.
	// Used for idempotency checks during DM promotion.
	CountMessages(ctx context.Context, conversationID string) (int, error)

	// --- Per-recipient mention records ---

	// RecordMentions stores one webchat_mention row per user in userIDs,
	// recording that messageID in conversationKey mentioned that user.
	// Re-recording an existing (user, message) pair is a no-op.
	RecordMentions(ctx context.Context, conversationKey, messageID string, userIDs []string) error

	// UnreadMentionKeys returns the subset of conversationKeys in which
	// userID has at least one recorded mention newer than userID's own
	// read watermark for that conversation, by the messages table's
	// (created, id) order. Only userID's own mention and read-state rows
	// are consulted.
	//
	// A watermark that does not resolve to a stored message (no read-state
	// row, an empty watermark left by mark-unread on a single-message
	// thread, or an ID with no messages row) counts every recorded mention
	// in that conversation as unread. Callers bound this with their own
	// unread check: handleListThreads only reports hasUnreadMention when
	// hasUnread is also true.
	UnreadMentionKeys(ctx context.Context, userID string, conversationKeys []string) (map[string]bool, error)
}

// ThreadPrefs holds per-thread display preferences from webchat_thread_prefs.
type ThreadPrefs struct {
	VisibilityMode string `json:"visibility_mode"`
}

// WebChatThread is a single row from the webchat_thread table,
// returned by GetThreads.
type WebChatThread struct {
	AgentID        string
	LastMessageID  string
	LastActivityAt time.Time
	LastReadAt     *time.Time // nil if never read
}

// ---------------------------------------------------------------------------
// Phase-3 types (new table: webchat_message_ext)
// ---------------------------------------------------------------------------

// WebChatMessageExt holds per-message extension data stored outside the Ent
// messages table. Used for reply-to, edit, soft-delete, and chat-v2 origin metadata.
type WebChatMessageExt struct {
	MessageID string     `json:"messageId"`
	ReplyToID string     `json:"replyToId,omitempty"`
	EditedAt  *time.Time `json:"editedAt,omitempty"`
	DeletedAt *time.Time `json:"deletedAt,omitempty"`
}

// ---------------------------------------------------------------------------
// Wave-2 types (new tables: webchat_topic, webchat_read_state,
// webchat_user_prefs, webchat_dm)
// ---------------------------------------------------------------------------

// WebChatTopic represents a shared thread entity within a space (project).
// One row per thread; the #general topic has IsGeneral = true.
type WebChatTopic struct {
	ID             string     `json:"id"`
	ProjectID      string     `json:"projectId"`
	Name           string     `json:"name"`
	IsGeneral      bool       `json:"isGeneral"`
	DefaultAgent   string     `json:"defaultAgent,omitempty"`   // empty = no default
	ConversationID string     `json:"conversationId,omitempty"` // reverse pointer to conversations.id
	CreatedBy      string     `json:"createdBy"`
	CreatedAt      time.Time  `json:"createdAt"`
	LastMessageID  string     `json:"lastMessageId,omitempty"`
	LastActivityAt time.Time  `json:"lastActivityAt"`
	ArchivedAt     *time.Time `json:"archivedAt,omitempty"`   // nil = active; sourced from conversations.archived_at
	DeletedAt      *time.Time `json:"deletedAt,omitempty"`    // nil = not deleted
	MessageCount   int        `json:"messageCount,omitempty"` // populated by PromoteDM

	// DefaultAgentID is write-only input to CreateTopic (design doc §3.1
	// F1 table, topic-create row): when set and CreateTopic mints a new
	// linked conversation, it seeds that conversation's default_agent_id
	// in the same INSERT. It is not a webchat_topic column — GetTopic and
	// ListTopics never populate it — so it always reads back empty.
	DefaultAgentID string `json:"-"`
}

// PromoteKeys bundles the two keys needed to identify a DM's messages during
// promotion. A struct prevents the two adjacent string parameters from being
// silently swapped — a swap would compile, run, and match nothing, which is the
// exact defect DEF-96 exists to fix.
type PromoteKeys struct {
	DMKey                string // e.g. "dm:agent:<id>:user:<id>"
	DirectConversationID string // "" when unresolved (pre-conversation-model hub)
}

// TopicUpdate carries optional updates for a topic.
// nil pointer fields mean "no change"; a non-nil pointer to an empty string
// means "clear the value".
type TopicUpdate struct {
	Name         *string // nil = no change
	DefaultAgent *string // nil = no change, pointer to empty = clear

	// DefaultAgentID mirrors DefaultAgent onto the linked conversation's
	// owner column (conversations.default_agent_id), in the same
	// transaction as the topic UPDATE (design doc: F1 write-time
	// convergence). nil = don't touch the conversation row; pointer to
	// empty = clear it (SQL NULL); else the agent UUID.
	//
	// This is a companion field, not a replacement for DefaultAgent: the
	// topic column stays the UI-facing projection (slug or ID), while this
	// field always carries the UUID that the conversation column owns.
	DefaultAgentID *string
}

// WebChatReadState holds per-user, per-conversation state.
// conversation_key is a thread UUID or dm:... key from the design doc.
type WebChatReadState struct {
	UserID            string
	ConversationKey   string
	LastReadMessageID string
	LastReadAt        time.Time
	Pinned            bool
	Muted             bool
}

// WebChatUserPrefs holds per-user rail preferences.
// The json tags mirror the field names PUT /api/v1/chat/user-prefs accepts, so
// a client can read back what it wrote instead of translating between a
// camelCase request and a PascalCase response.
type WebChatUserPrefs struct {
	UserID         string `json:"userId"`
	SpaceSortMode  string `json:"spaceSortMode"`          // "activity", "alpha", "custom"
	SpaceOrder     string `json:"spaceOrder"`             // JSON array of project UUIDs
	ThreadSortMode string `json:"threadSortMode"`         // "activity", "alpha", "custom"
	ThreadOrder    string `json:"threadOrder,omitempty"`  // JSON {"projectId": ["threadId1", ...]}
	ThreadGroups   string `json:"threadGroups,omitempty"` // JSON {"projectId": [{"id":"..","name":"..","threadIds":[..]}]}
	// ThreadGroupsMigrated reports whether thread_groups_migrated_at is set:
	// the automatic migration has copied these personal groups into project
	// thread groups (design section 5a). It is read-only and not part of the
	// API.
	ThreadGroupsMigrated bool `json:"-"`
}

// WebChatDM represents one side of a DM conversation.
// Two rows exist per DM — one per participant.
type WebChatDM struct {
	ConversationKey string
	ParticipantID   string
	PeerID          string
	PeerKind        string // "user" or "agent"
	LastMessageID   string
	LastActivityAt  time.Time
}

// ErrInvalidSearchCursor is returned (wrapped) by SearchChatMessages when the
// client-supplied cursor cannot be parsed. Handlers map it to 400.
var ErrInvalidSearchCursor = errors.New("invalid search cursor")

// ChatSearchFilter defines query parameters for searching chat messages.
type ChatSearchFilter struct {
	Query           string   // search text (required, min 2 chars)
	ProjectID       string   // scope to one project (optional)
	ConversationKey string   // scope to one conversation (optional)
	ProjectIDs      []string // scope to visible projects (for "all" search)
	Limit           int      // max results (default 50)
	Cursor          string   // keyset pagination cursor (base64-encoded "timestamp|id")

	// DMParticipantUserID restricts DM threads ("dm:..." keys) when the search
	// is not scoped to a single ConversationKey: a DM is returned only if this
	// user occupies one of its user slots. Empty means no DM threads are
	// returned at all (fail closed). It has no effect when ConversationKey is
	// set, because the caller authorizes that conversation directly.
	DMParticipantUserID string
}

// dmParticipantBounds returns the exact key prefix and suffix that identify
// userID as a participant of a DM key of the form dm:<kind>:<id>:<kind>:<id>.
// They mirror isDMParticipant: the first slot matches the prefix, the second
// slot matches the suffix.
func dmParticipantBounds(userID string) (prefix, suffix string) {
	return "dm:user:" + userID + ":", ":user:" + userID
}

// ChatSearchResult represents a single search result.
type ChatSearchResult struct {
	MessageID       string    `json:"messageId"`
	ConversationKey string    `json:"conversationKey"`
	ThreadName      string    `json:"threadName"`
	SenderName      string    `json:"senderName"`
	Content         string    `json:"content"`
	Snippet         string    `json:"snippet"`
	Timestamp       time.Time `json:"timestamp"`
	ProjectID       string    `json:"projectId"`
}

// NewWebChatStore creates a new WebChatStore backed by the given database.
// The driverName selects the SQL dialect: "postgres" or "pgx" for Postgres,
// anything else (including "" and "sqlite") for SQLite.
func NewWebChatStore(db *sql.DB, driverName string, opts ...WebChatStoreOption) WebChatStore {
	var o webChatStoreOptions
	for _, opt := range opts {
		opt(&o)
	}
	switch driverName {
	case "postgres", "pgx":
		return &PgWebChatStore{db: db}
	default:
		return &SqliteWebChatStore{db: db, searchDB: o.searchDB}
	}
}

// WebChatStoreOption configures a store built by NewWebChatStore.
type WebChatStoreOption func(*webChatStoreOptions)

type webChatStoreOptions struct {
	searchDB *sql.DB
}

// WithSearchDB gives a SQLite store a separate read-only handle for
// SearchChatMessages (ptone/scion#7586), opened by entc.OpenSQLiteSearchReader.
// A slow search then holds a connection of its own, not the main handle's
// single connection that every other request needs. A nil db, or a Postgres
// store, keeps searching on the main handle: Postgres bounds a search with a
// READ ONLY transaction and statement_timeout on its shared pool instead.
func WithSearchDB(db *sql.DB) WebChatStoreOption {
	return func(o *webChatStoreOptions) { o.searchDB = db }
}

// ---------------------------------------------------------------------------
// SQLite implementation
// ---------------------------------------------------------------------------

// SqliteWebChatStore implements WebChatStore for SQLite.
// Uses ? placeholders and SQLite-appropriate DDL types (TEXT, INTEGER).
type SqliteWebChatStore struct {
	db *sql.DB
	// searchDB is the read-only search handle (WithSearchDB), or nil to
	// search on db.
	searchDB *sql.DB
	// hasConversations caches whether the Ent conversations table exists.
	// Sticky once true so hot-path reads (GetTopic, ListTopics) avoid a
	// sqlite_master lookup per call.
	hasConversations atomic.Bool
	// hasConvArchivedAt caches whether conversations.archived_at exists
	// (an isolated test or pre-migration schema may have conversations
	// without archived_at).
	hasConvArchivedAt atomic.Bool
	// beforeReactionRowsRead is a test-only hook invoked between reading
	// webchat_message_reaction_rev and reading webchat_message_reaction.
	beforeReactionRowsRead func()
}

func (s *SqliteWebChatStore) hasConversationsTable() bool {
	if s.hasConversations.Load() {
		return true
	}
	if s.hasTable("conversations") {
		s.hasConversations.Store(true)
		return true
	}
	return false
}

func (s *SqliteWebChatStore) hasConversationArchivedAt() bool {
	if s.hasConvArchivedAt.Load() {
		return true
	}
	if s.hasConversationsTable() && s.hasTableColumn("conversations", "archived_at") {
		s.hasConvArchivedAt.Store(true)
		return true
	}
	return false
}

// SearchDB returns the separate read-only search handle configured via
// WithSearchDB, or nil when searching on the main handle.
func (s *SqliteWebChatStore) SearchDB() *sql.DB {
	return s.searchDB
}

// searchHandle returns the handle SearchChatMessages reads through.
func (s *SqliteWebChatStore) searchHandle() *sql.DB {
	if s.searchDB != nil {
		return s.searchDB
	}
	return s.db
}

// DefaultChatSearchTimeout bounds one search when server config
// hub.chat.search.timeout is unset.
const DefaultChatSearchTimeout = 3 * time.Second

// DefaultMigrationBatchSize is the number of rows updated per batch
// during the thread_id backfill migration.
const DefaultMigrationBatchSize = 1000

// Init creates the webchat_* tables using SQLite DDL conventions,
// then runs any pending idempotent migrations.
func (s *SqliteWebChatStore) Init() error {
	const ddl = `
CREATE TABLE IF NOT EXISTS webchat_thread (
    user_id TEXT NOT NULL,
    project_id TEXT NOT NULL,
    agent_id TEXT NOT NULL,
    last_message_id TEXT,
    last_activity_at TEXT,
    last_read_at TEXT,
    PRIMARY KEY (user_id, project_id, agent_id)
);

CREATE TABLE IF NOT EXISTS webchat_conversation_context (
    user_id TEXT NOT NULL,
    project_id TEXT NOT NULL,
    agent_id TEXT NOT NULL,
    last_channel TEXT,
    last_message_at TEXT,
    PRIMARY KEY (user_id, project_id, agent_id)
);

CREATE TABLE IF NOT EXISTS webchat_thread_prefs (
    user_id TEXT NOT NULL,
    project_id TEXT NOT NULL,
    agent_id TEXT NOT NULL,
    visibility_mode TEXT DEFAULT 'conversation',
    show_state_changes INTEGER DEFAULT 0,
    show_agent_to_agent INTEGER DEFAULT 0,
    muted INTEGER DEFAULT 0,
    PRIMARY KEY (user_id, project_id, agent_id)
);

-- Wave-2 tables

CREATE TABLE IF NOT EXISTS webchat_topic (
    id            TEXT PRIMARY KEY,
    project_id    TEXT NOT NULL,
    name          TEXT NOT NULL,
    is_general    INTEGER NOT NULL DEFAULT 0,
    default_agent TEXT,
    conversation_id TEXT,
    created_by    TEXT NOT NULL,
    created_at    TEXT NOT NULL,
    last_message_id TEXT,
    last_activity_at TEXT,
    deleted_at    TEXT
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
    last_read_at     TEXT,
    pinned           INTEGER NOT NULL DEFAULT 0,
    muted            INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (user_id, conversation_key)
);

CREATE TABLE IF NOT EXISTS webchat_user_prefs (
    user_id         TEXT PRIMARY KEY,
    space_sort_mode TEXT NOT NULL DEFAULT 'activity',
    space_order     TEXT,
    thread_sort_mode TEXT NOT NULL DEFAULT 'activity',
    thread_order    TEXT,
    thread_groups   TEXT,
    thread_groups_migrated_at TEXT
);

CREATE TABLE IF NOT EXISTS webchat_dm (
    conversation_key TEXT NOT NULL,
    participant_id   TEXT NOT NULL,
    peer_id          TEXT NOT NULL,
    peer_kind        TEXT NOT NULL,
    last_message_id  TEXT,
    last_activity_at TEXT,
    PRIMARY KEY (participant_id, conversation_key)
);

CREATE TABLE IF NOT EXISTS webchat_migrations (
    name         TEXT PRIMARY KEY,
    completed_at TEXT
);

-- Wave-2 W7: attachment metadata
CREATE TABLE IF NOT EXISTS webchat_attachment (
    id          TEXT PRIMARY KEY,
    project_id  TEXT NOT NULL,
    filename    TEXT NOT NULL,
    mime_type   TEXT NOT NULL,
    size        INTEGER NOT NULL,
    uploaded_by TEXT NOT NULL,
    created_at  TEXT NOT NULL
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
    edited_at TEXT,
    deleted_at TEXT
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
	_, err := s.db.Exec(ddl)
	if err != nil {
		return fmt.Errorf("webchat store: create tables: %w", err)
	}

	// Create partial unique index for #general (one per project).
	// SQLite supports partial indexes with WHERE.
	const generalIdx = `
CREATE UNIQUE INDEX IF NOT EXISTS idx_webchat_topic_one_general
    ON webchat_topic (project_id) WHERE is_general = 1 AND deleted_at IS NULL;
`
	if _, err := s.db.Exec(generalIdx); err != nil {
		return fmt.Errorf("webchat store: create general index: %w", err)
	}

	// Enforce case-insensitive unique topic name per project (excluding
	// soft-deleted topics). COLLATE NOCASE makes the index compare names
	// case-insensitively, matching the Postgres LOWER(name) index.
	const nameIdx = `
CREATE UNIQUE INDEX IF NOT EXISTS idx_webchat_topic_project_name
    ON webchat_topic (project_id, name COLLATE NOCASE) WHERE deleted_at IS NULL;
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
func (s *SqliteWebChatStore) TouchThread(ctx context.Context, userID, projectID, agentID, messageID string, activityAt time.Time) error {
	const query = `
INSERT INTO webchat_thread (user_id, project_id, agent_id, last_message_id, last_activity_at)
VALUES (?, ?, ?, ?, ?)
ON CONFLICT (user_id, project_id, agent_id)
DO UPDATE SET
    last_message_id = excluded.last_message_id,
    last_activity_at = excluded.last_activity_at
`
	_, err := s.db.ExecContext(ctx, query, userID, projectID, agentID, messageID, activityAt.UTC().Format(time.RFC3339Nano))
	if err != nil {
		return fmt.Errorf("webchat store: touch thread: %w", err)
	}
	return nil
}

// RecordChannel upserts the reply-affinity context for the given (user, project, agent) triple.
func (s *SqliteWebChatStore) RecordChannel(ctx context.Context, userID, projectID, agentID, channel string, messageAt time.Time) error {
	const query = `
INSERT INTO webchat_conversation_context (user_id, project_id, agent_id, last_channel, last_message_at)
VALUES (?, ?, ?, ?, ?)
ON CONFLICT (user_id, project_id, agent_id)
DO UPDATE SET
    last_channel = excluded.last_channel,
    last_message_at = excluded.last_message_at
`
	_, err := s.db.ExecContext(ctx, query, userID, projectID, agentID, channel, messageAt.UTC().Format(time.RFC3339Nano))
	if err != nil {
		return fmt.Errorf("webchat store: record channel: %w", err)
	}
	return nil
}

// GetLastChannel returns the last channel for (user, project, agent), or "" if no row exists.
func (s *SqliteWebChatStore) GetLastChannel(ctx context.Context, userID, projectID, agentID string) (string, error) {
	const query = `SELECT last_channel FROM webchat_conversation_context WHERE user_id = ? AND project_id = ? AND agent_id = ?`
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
func (s *SqliteWebChatStore) GetThreadPrefs(ctx context.Context, userID, projectID, agentID string) (ThreadPrefs, error) {
	const query = `SELECT visibility_mode FROM webchat_thread_prefs WHERE user_id = ? AND project_id = ? AND agent_id = ?`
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
func (s *SqliteWebChatStore) SetThreadPrefs(ctx context.Context, userID, projectID, agentID string, prefs ThreadPrefs) error {
	const query = `
INSERT INTO webchat_thread_prefs (user_id, project_id, agent_id, visibility_mode)
VALUES (?, ?, ?, ?)
ON CONFLICT (user_id, project_id, agent_id)
DO UPDATE SET visibility_mode = excluded.visibility_mode
`
	_, err := s.db.ExecContext(ctx, query, userID, projectID, agentID, prefs.VisibilityMode)
	if err != nil {
		return fmt.Errorf("webchat store: set thread prefs: %w", err)
	}
	return nil
}

// GetThreads returns thread watermarks for the given user and project.
func (s *SqliteWebChatStore) GetThreads(ctx context.Context, userID, projectID string, limit int) ([]WebChatThread, error) {
	const query = `
SELECT agent_id, COALESCE(last_message_id, ''), COALESCE(last_activity_at, ''), last_read_at
  FROM webchat_thread
 WHERE user_id = ? AND project_id = ?
 ORDER BY last_activity_at DESC
 LIMIT ?
`
	rows, err := s.db.QueryContext(ctx, query, userID, projectID, limit)
	if err != nil {
		return nil, fmt.Errorf("webchat store: get threads: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var threads []WebChatThread
	for rows.Next() {
		var t WebChatThread
		var activityStr string
		var readStr *string
		if err := rows.Scan(&t.AgentID, &t.LastMessageID, &activityStr, &readStr); err != nil {
			return nil, fmt.Errorf("webchat store: scan thread: %w", err)
		}
		t.LastActivityAt = parseSQLiteTime(activityStr)
		if readStr != nil {
			if parsed := parseSQLiteTime(*readStr); !parsed.IsZero() {
				t.LastReadAt = &parsed
			}
		}
		threads = append(threads, t)
	}
	return threads, rows.Err()
}

// ---------------------------------------------------------------------------
// Wave-2 Topic methods (SQLite)
// ---------------------------------------------------------------------------

// CreateTopic inserts a new topic and atomically creates a linked conversations
// row inside the same transaction.
func (s *SqliteWebChatStore) CreateTopic(ctx context.Context, topic WebChatTopic) error {
	// DEF-89: generate ConversationID unconditionally when empty so every new
	// topic is atomically linked to a conversations row. DEF-156 P2: the
	// external_ref is derived from (projectID, topicID) via
	// ThreadConversationExternalRef, not ''.
	if topic.ConversationID == "" {
		topic.ConversationID = uuid.New().String()
	}
	if topic.ProjectID == "" {
		return fmt.Errorf("webchat store: project_id is required for topic conversations")
	}

	isGeneral := 0
	if topic.IsGeneral {
		isGeneral = 1
	}

	// DEF-156 P1/P2: derive the canonical external_ref for this topic's
	// conversation so both backfills converge on the same key. topic.ID
	// is the threadID in DeriveConversationKey's case 2.
	extRef, extRefErr := messaging.ThreadConversationExternalRef(topic.ProjectID, topic.ID)
	if extRefErr != nil {
		return fmt.Errorf("webchat store: derive conversation key for topic %s: %w", topic.ID, extRefErr)
	}

	// DEF-156 P2: look up (native, extRef) BEFORE BeginTx — U-TX-1
	// discipline. If a conversation already exists on this key (e.g.
	// the message backfill minted it first), link the topic to it
	// instead of minting a new one.
	var existingConvID string
	err := s.db.QueryRowContext(ctx,
		`SELECT id FROM conversations WHERE surface = 'native' AND external_ref = ? AND deleted_at IS NULL`,
		extRef).Scan(&existingConvID)
	if err != nil && err != sql.ErrNoRows {
		return fmt.Errorf("webchat store: lookup existing conversation for topic %s: %w", topic.ID, err)
	}
	needMint := existingConvID == ""
	if !needMint {
		// Use the existing conversation instead of minting.
		topic.ConversationID = existingConvID
	}

	// Atomic dual-write: topic + conversation in one transaction.
	tx, txErr := txdiag.BeginTx(ctx, s.db, nil)
	if txErr != nil {
		return fmt.Errorf("webchat store: begin create topic tx: %w", txErr)
	}
	defer tx.Rollback() //nolint:errcheck

	_, err = tx.ExecContext(ctx,
		`INSERT INTO webchat_topic (id, project_id, name, is_general, default_agent, conversation_id, created_by, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		topic.ID, topic.ProjectID, topic.Name, isGeneral,
		NullableString(topic.DefaultAgent), topic.ConversationID, topic.CreatedBy,
		topic.CreatedAt.UTC().Format(time.RFC3339Nano))
	if err != nil {
		return fmt.Errorf("webchat store: create topic: %w", err)
	}

	if needMint {
		// DEF-36: group conversations do NOT populate the participant listing index.
		// Group conversation participants are derived from project membership, not
		// from an explicit participant table. The participant table is a listing
		// index, NEVER the access authority (design doc §2.4.2.1).
		// conversations is an ent table: bind a time.Time, not RFC3339 text.
		createdAt := topic.CreatedAt.UTC()
		_, err = tx.ExecContext(ctx,
			`INSERT INTO conversations (id, project_id, kind, surface, external_ref, parent_ref, display_name, default_agent_id, drift_state, last_activity_at, created_at)
			 VALUES (?, ?, 'group', 'native', ?, '', ?, ?, 'active', ?, ?)`,
			topic.ConversationID, topic.ProjectID, extRef, topic.Name, NullableString(topic.DefaultAgentID), createdAt, createdAt)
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
func (s *SqliteWebChatStore) GetTopic(ctx context.Context, topicID string) (*WebChatTopic, error) {
	if s.hasConversationArchivedAt() {
		const query = `
SELECT t.id, t.project_id, t.name, t.is_general, COALESCE(t.default_agent, ''),
       COALESCE(t.conversation_id, ''),
       t.created_by, t.created_at, COALESCE(t.last_message_id, ''),
       COALESCE(t.last_activity_at, ''), t.deleted_at, c.archived_at
  FROM webchat_topic t
  LEFT JOIN conversations c ON c.id = t.conversation_id
 WHERE t.id = ? AND t.deleted_at IS NULL
`
		var t WebChatTopic
		var isGeneral int
		var createdAtStr, activityStr string
		var deletedAtStr *string
		var archivedAtRaw any
		err := s.db.QueryRowContext(ctx, query, topicID).Scan(
			&t.ID, &t.ProjectID, &t.Name, &isGeneral, &t.DefaultAgent,
			&t.ConversationID,
			&t.CreatedBy, &createdAtStr, &t.LastMessageID, &activityStr, &deletedAtStr, &archivedAtRaw)
		if err != nil {
			if err == sql.ErrNoRows {
				return nil, nil
			}
			return nil, fmt.Errorf("webchat store: get topic: %w", err)
		}
		t.IsGeneral = isGeneral != 0
		t.CreatedAt = parseSQLiteTime(createdAtStr)
		t.LastActivityAt = parseSQLiteTime(activityStr)
		if deletedAtStr != nil && *deletedAtStr != "" {
			parsed := parseSQLiteTime(*deletedAtStr)
			t.DeletedAt = &parsed
		}
		if archivedAtRaw != nil {
			if parsed, ok := parseSQLiteTimestamp(archivedAtRaw); ok {
				t.ArchivedAt = &parsed
			}
		}
		return &t, nil
	}

	const query = `
SELECT id, project_id, name, is_general, COALESCE(default_agent, ''),
       COALESCE(conversation_id, ''),
       created_by, created_at, COALESCE(last_message_id, ''),
       COALESCE(last_activity_at, ''), deleted_at
  FROM webchat_topic
 WHERE id = ? AND deleted_at IS NULL
`
	var t WebChatTopic
	var isGeneral int
	var createdAtStr, activityStr string
	var deletedAtStr *string
	err := s.db.QueryRowContext(ctx, query, topicID).Scan(
		&t.ID, &t.ProjectID, &t.Name, &isGeneral, &t.DefaultAgent,
		&t.ConversationID,
		&t.CreatedBy, &createdAtStr, &t.LastMessageID, &activityStr, &deletedAtStr)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, fmt.Errorf("webchat store: get topic: %w", err)
	}
	t.IsGeneral = isGeneral != 0
	t.CreatedAt = parseSQLiteTime(createdAtStr)
	t.LastActivityAt = parseSQLiteTime(activityStr)
	if deletedAtStr != nil && *deletedAtStr != "" {
		parsed := parseSQLiteTime(*deletedAtStr)
		t.DeletedAt = &parsed
	}
	return &t, nil
}

// GetTopicIncludingDeleted returns a topic by ID regardless of deletion state.
// Returns nil if not found.
func (s *SqliteWebChatStore) GetTopicIncludingDeleted(ctx context.Context, topicID string) (*WebChatTopic, error) {
	const query = `
SELECT id, project_id, name, is_general, COALESCE(default_agent, ''),
       COALESCE(conversation_id, ''),
       created_by, created_at, COALESCE(last_message_id, ''),
       COALESCE(last_activity_at, ''), deleted_at
  FROM webchat_topic
 WHERE id = ?
`
	var t WebChatTopic
	var isGeneral int
	var createdAtStr, activityStr string
	var deletedAtStr *string
	err := s.db.QueryRowContext(ctx, query, topicID).Scan(
		&t.ID, &t.ProjectID, &t.Name, &isGeneral, &t.DefaultAgent,
		&t.ConversationID,
		&t.CreatedBy, &createdAtStr, &t.LastMessageID, &activityStr, &deletedAtStr)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, fmt.Errorf("webchat store: get topic including deleted: %w", err)
	}
	t.IsGeneral = isGeneral != 0
	t.CreatedAt = parseSQLiteTime(createdAtStr)
	t.LastActivityAt = parseSQLiteTime(activityStr)
	if deletedAtStr != nil && *deletedAtStr != "" {
		parsed := parseSQLiteTime(*deletedAtStr)
		t.DeletedAt = &parsed
	}
	return &t, nil
}

// topicArchivedWhereClause returns the SQL WHERE suffix for filtering topics
// joined with conversations c on c.archived_at.
func topicArchivedWhereClause(archived store.ArchivedFilter) string {
	switch archived {
	case store.ArchivedInclude:
		return ""
	case store.ArchivedOnly:
		return " AND c.archived_at IS NOT NULL"
	default:
		return " AND c.archived_at IS NULL"
	}
}

// ListTopics returns all non-deleted topics (including archived) for a project, ordered by last_activity_at DESC.
func (s *SqliteWebChatStore) ListTopics(ctx context.Context, projectID string) ([]WebChatTopic, error) {
	return s.ListTopicsWithFilter(ctx, projectID, store.ArchivedInclude)
}

// ListTopicsWithFilter returns non-deleted topics for a project filtered by
// their linked conversation's archived state, ordered by last_activity_at DESC.
func (s *SqliteWebChatStore) ListTopicsWithFilter(ctx context.Context, projectID string, archived store.ArchivedFilter) ([]WebChatTopic, error) {
	return s.listTopics(ctx, projectID, false, archived)
}

const webChatTopicsBatchChunkSize = 500

func dedupeNonEmptyStrings(items []string) []string {
	if len(items) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(items))
	out := make([]string, 0, len(items))
	for _, s := range items {
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

// ListTopicsIncludingDeleted returns all topics (including soft-deleted ones)
// for a project, ordered by last_activity_at DESC.
func (s *SqliteWebChatStore) ListTopicsIncludingDeleted(ctx context.Context, projectID string) ([]WebChatTopic, error) {
	return s.listTopics(ctx, projectID, true, store.ArchivedInclude)
}

// ListTopicsIncludingDeletedForProjects returns all topics (including
// soft-deleted ones) for the requested projects, keyed by project ID and
// ordered within each project by last_activity_at DESC. Queries are chunked
// at 500 project IDs to stay well below SQLite bind-parameter limits.
func (s *SqliteWebChatStore) ListTopicsIncludingDeletedForProjects(ctx context.Context, projectIDs []string) (map[string][]WebChatTopic, error) {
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
			placeholders[i] = "?"
			args[i] = id
		}
		query := fmt.Sprintf(`
SELECT id, project_id, name, is_general, COALESCE(default_agent, ''),
       COALESCE(conversation_id, ''),
       created_by, created_at, COALESCE(last_message_id, ''),
       COALESCE(last_activity_at, ''), deleted_at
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
			var isGeneral int
			var createdAtStr, activityStr string
			var deletedAtStr *string
			if err := rows.Scan(&t.ID, &t.ProjectID, &t.Name, &isGeneral, &t.DefaultAgent,
				&t.ConversationID,
				&t.CreatedBy, &createdAtStr, &t.LastMessageID, &activityStr, &deletedAtStr); err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("webchat store: scan topic: %w", err)
			}
			t.IsGeneral = isGeneral != 0
			t.CreatedAt = parseSQLiteTime(createdAtStr)
			t.LastActivityAt = parseSQLiteTime(activityStr)
			if deletedAtStr != nil && *deletedAtStr != "" {
				parsed := parseSQLiteTime(*deletedAtStr)
				t.DeletedAt = &parsed
			}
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

func (s *SqliteWebChatStore) listTopics(ctx context.Context, projectID string, includeDeleted bool, archived store.ArchivedFilter) ([]WebChatTopic, error) {
	hasConv := s.hasConversationArchivedAt()
	if !hasConv {
		if !includeDeleted && archived == store.ArchivedOnly {
			return nil, nil
		}
		query := `
SELECT id, project_id, name, is_general, COALESCE(default_agent, ''),
       COALESCE(conversation_id, ''),
       created_by, created_at, COALESCE(last_message_id, ''),
       COALESCE(last_activity_at, ''), deleted_at
  FROM webchat_topic
 WHERE project_id = ? AND deleted_at IS NULL
 ORDER BY last_activity_at DESC
`
		if includeDeleted {
			query = `
SELECT id, project_id, name, is_general, COALESCE(default_agent, ''),
       COALESCE(conversation_id, ''),
       created_by, created_at, COALESCE(last_message_id, ''),
       COALESCE(last_activity_at, ''), deleted_at
  FROM webchat_topic
 WHERE project_id = ?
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
			var isGeneral int
			var createdAtStr, activityStr string
			var deletedAtStr *string
			if err := rows.Scan(&t.ID, &t.ProjectID, &t.Name, &isGeneral, &t.DefaultAgent,
				&t.ConversationID,
				&t.CreatedBy, &createdAtStr, &t.LastMessageID, &activityStr, &deletedAtStr); err != nil {
				return nil, fmt.Errorf("webchat store: scan topic: %w", err)
			}
			t.IsGeneral = isGeneral != 0
			t.CreatedAt = parseSQLiteTime(createdAtStr)
			t.LastActivityAt = parseSQLiteTime(activityStr)
			if deletedAtStr != nil && *deletedAtStr != "" {
				parsed := parseSQLiteTime(*deletedAtStr)
				t.DeletedAt = &parsed
			}
			topics = append(topics, t)
		}
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("webchat store: list topics rows: %w", err)
		}
		return topics, nil
	}

	whereClause := "t.project_id = ?"
	if !includeDeleted {
		whereClause += " AND t.deleted_at IS NULL" + topicArchivedWhereClause(archived)
	}
	query := `
SELECT t.id, t.project_id, t.name, t.is_general, COALESCE(t.default_agent, ''),
       COALESCE(t.conversation_id, ''),
       t.created_by, t.created_at, COALESCE(t.last_message_id, ''),
       COALESCE(t.last_activity_at, ''), t.deleted_at, c.archived_at
  FROM webchat_topic t
  LEFT JOIN conversations c ON c.id = t.conversation_id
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
		var isGeneral int
		var createdAtStr, activityStr string
		var deletedAtStr *string
		var archivedAtRaw any
		if err := rows.Scan(&t.ID, &t.ProjectID, &t.Name, &isGeneral, &t.DefaultAgent,
			&t.ConversationID,
			&t.CreatedBy, &createdAtStr, &t.LastMessageID, &activityStr, &deletedAtStr, &archivedAtRaw); err != nil {
			return nil, fmt.Errorf("webchat store: scan topic: %w", err)
		}
		t.IsGeneral = isGeneral != 0
		t.CreatedAt = parseSQLiteTime(createdAtStr)
		t.LastActivityAt = parseSQLiteTime(activityStr)
		if deletedAtStr != nil && *deletedAtStr != "" {
			parsed := parseSQLiteTime(*deletedAtStr)
			t.DeletedAt = &parsed
		}
		if archivedAtRaw != nil {
			if parsed, ok := parseSQLiteTimestamp(archivedAtRaw); ok {
				t.ArchivedAt = &parsed
			}
		}
		topics = append(topics, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("webchat store: list topics rows: %w", err)
	}

	return topics, nil
}

// ListTopicsByProjects returns all non-deleted topics (including archived) for
// several projects in one query, ordered by project_id and then last_activity_at DESC.
func (s *SqliteWebChatStore) ListTopicsByProjects(ctx context.Context, projectIDs []string) ([]WebChatTopic, error) {
	return s.ListTopicsByProjectsWithFilter(ctx, projectIDs, store.ArchivedInclude)
}

// ListTopicsByProjectsWithFilter returns non-deleted topics for several
// projects, filtered by their linked conversation's archived state.
func (s *SqliteWebChatStore) ListTopicsByProjectsWithFilter(ctx context.Context, projectIDs []string, archived store.ArchivedFilter) ([]WebChatTopic, error) {
	if len(projectIDs) == 0 {
		return nil, nil
	}
	hasConv := s.hasConversationArchivedAt()
	if !hasConv && archived == store.ArchivedOnly {
		return nil, nil
	}
	placeholders := make([]string, len(projectIDs))
	args := make([]interface{}, len(projectIDs))
	for i, id := range projectIDs {
		placeholders[i] = "?"
		args[i] = id
	}
	if !hasConv {
		query := fmt.Sprintf(`
SELECT id, project_id, name, is_general, COALESCE(default_agent, ''),
       COALESCE(conversation_id, ''),
       created_by, created_at, COALESCE(last_message_id, ''),
       COALESCE(last_activity_at, ''), deleted_at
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
			var isGeneral int
			var createdAtStr, activityStr string
			var deletedAtStr *string
			if err := rows.Scan(&t.ID, &t.ProjectID, &t.Name, &isGeneral, &t.DefaultAgent,
				&t.ConversationID,
				&t.CreatedBy, &createdAtStr, &t.LastMessageID, &activityStr, &deletedAtStr); err != nil {
				return nil, fmt.Errorf("webchat store: scan topic: %w", err)
			}
			t.IsGeneral = isGeneral != 0
			t.CreatedAt = parseSQLiteTime(createdAtStr)
			t.LastActivityAt = parseSQLiteTime(activityStr)
			topics = append(topics, t)
		}
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("webchat store: list topics by projects rows: %w", err)
		}
		return topics, nil
	}

	query := fmt.Sprintf(`
SELECT t.id, t.project_id, t.name, t.is_general, COALESCE(t.default_agent, ''),
       COALESCE(t.conversation_id, ''),
       t.created_by, t.created_at, COALESCE(t.last_message_id, ''),
       COALESCE(t.last_activity_at, ''), t.deleted_at, c.archived_at
  FROM webchat_topic t
  LEFT JOIN conversations c ON c.id = t.conversation_id
 WHERE t.project_id IN (%s) AND t.deleted_at IS NULL%s
 ORDER BY t.project_id, t.last_activity_at DESC
`, strings.Join(placeholders, ","), topicArchivedWhereClause(archived))
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("webchat store: list topics by projects: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var topics []WebChatTopic
	for rows.Next() {
		var t WebChatTopic
		var isGeneral int
		var createdAtStr, activityStr string
		var deletedAtStr *string
		var archivedAtRaw any
		if err := rows.Scan(&t.ID, &t.ProjectID, &t.Name, &isGeneral, &t.DefaultAgent,
			&t.ConversationID,
			&t.CreatedBy, &createdAtStr, &t.LastMessageID, &activityStr, &deletedAtStr, &archivedAtRaw); err != nil {
			return nil, fmt.Errorf("webchat store: scan topic: %w", err)
		}
		t.IsGeneral = isGeneral != 0
		t.CreatedAt = parseSQLiteTime(createdAtStr)
		t.LastActivityAt = parseSQLiteTime(activityStr)
		if archivedAtRaw != nil {
			if parsed, ok := parseSQLiteTimestamp(archivedAtRaw); ok {
				t.ArchivedAt = &parsed
			}
		}
		topics = append(topics, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("webchat store: list topics by projects rows: %w", err)
	}
	return topics, nil
}

// UpdateTopic applies partial updates to a topic. Identity fields (display_name
// for Name, default_agent_id for DefaultAgentID) are written to the
// authoritative conversations row first and mirrored to webchat_topic in the
// same transaction.
func (s *SqliteWebChatStore) UpdateTopic(ctx context.Context, topicID string, updates TopicUpdate) error {
	var sets []string
	var args []interface{}
	var convSets []string
	var convArgs []interface{}

	if updates.Name != nil {
		sets = append(sets, "name = ?")
		args = append(args, *updates.Name)
		convSets = append(convSets, "display_name = ?")
		convArgs = append(convArgs, *updates.Name)
	}
	if updates.DefaultAgent != nil {
		sets = append(sets, "default_agent = ?")
		args = append(args, NullableString(*updates.DefaultAgent))
	}
	if updates.DefaultAgentID != nil {
		convSets = append(convSets, "default_agent_id = ?")
		convArgs = append(convArgs, NullableString(*updates.DefaultAgentID))
	}
	if len(sets) == 0 && len(convSets) == 0 {
		return nil
	}

	tx, err := txdiag.BeginTx(ctx, s.db, nil)
	if err != nil {
		return fmt.Errorf("webchat store: begin update topic tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	if len(convSets) > 0 {
		// Update authoritative conversations row first, then mirror to
		// webchat_topic below in the same transaction.
		//
		// The subquery naturally no-ops (zero rows affected, not an error)
		// when the topic's conversation_id is NULL — a legacy unlinked
		// topic. Its "AND deleted_at IS NULL" ensures a soft-deleted topic
		// cannot modify a conversation it no longer represents.
		cArgs := append(append([]interface{}{}, convArgs...), topicID)
		convQuery := fmt.Sprintf(
			`UPDATE conversations SET %s
			  WHERE id = (SELECT conversation_id FROM webchat_topic WHERE id = ? AND deleted_at IS NULL)
			    AND deleted_at IS NULL`,
			strings.Join(convSets, ", "))
		if _, err := tx.ExecContext(ctx, convQuery, cArgs...); err != nil {
			return fmt.Errorf("webchat store: update linked conversation: %w", err)
		}
	}

	if len(sets) > 0 {
		topicArgs := append(append([]interface{}{}, args...), topicID)
		query := fmt.Sprintf("UPDATE webchat_topic SET %s WHERE id = ? AND deleted_at IS NULL",
			strings.Join(sets, ", "))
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
func (s *SqliteWebChatStore) DeleteTopic(ctx context.Context, topicID string) error {
	err := s.DeleteTopicWithOptions(ctx, topicID, DeleteTopicOptions{})
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	return err
}

// DeleteTopicWithOptions soft-deletes a topic and its linked conversation in
// the same transaction. Returns store.ErrNotFound if the topic is missing or
// already deleted (including when deleted concurrently before the transaction
// acquires the lock). When opts.ArchivedAware is true, archived threads do
// not count toward the remaining active threads (ErrLastThread if 0 other
// active threads would remain). When opts.InactiveBefore is non-nil, returns
// ErrLifecycleSkipped if the topic's last activity is not strictly before it.
func (s *SqliteWebChatStore) DeleteTopicWithOptions(ctx context.Context, topicID string, opts DeleteTopicOptions) error {
	hasConv := s.hasConversationsTable()
	hasArchivedAt := opts.ArchivedAware && s.hasConversationArchivedAt()

	var projectID string
	err := s.db.QueryRowContext(ctx, "SELECT project_id FROM webchat_topic WHERE id = ? AND deleted_at IS NULL", topicID).Scan(&projectID)
	if err != nil {
		if err == sql.ErrNoRows {
			return store.ErrNotFound
		}
		return fmt.Errorf("webchat store: delete topic check: %w", err)
	}

	// Use LevelSerializable so the SQLite driver starts an IMMEDIATE
	// transaction, preventing the TOCTOU race where two concurrent deletes
	// both read count=2 under a DEFERRED transaction.
	tx, err := txdiag.BeginTx(ctx, s.db, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		return fmt.Errorf("webchat store: delete topic begin tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	var convID sql.NullString
	var topicActivityStr string
	if err := tx.QueryRowContext(ctx,
		"SELECT conversation_id, COALESCE(last_activity_at, '') FROM webchat_topic WHERE id = ? AND deleted_at IS NULL",
		topicID).Scan(&convID, &topicActivityStr); err != nil {
		if err == sql.ErrNoRows {
			return store.ErrNotFound
		}
		return fmt.Errorf("webchat store: delete topic conversation lookup: %w", err)
	}

	if opts.InactiveBefore != nil {
		var lastActivity time.Time
		var ok bool
		if hasConv && convID.Valid && convID.String != "" {
			var rawConvActivity any
			if err := tx.QueryRowContext(ctx,
				`SELECT last_activity_at FROM conversations WHERE id = ? AND deleted_at IS NULL`,
				convID.String).Scan(&rawConvActivity); err == nil {
				lastActivity, ok = parseSQLiteTimestamp(rawConvActivity)
			}
		}
		if !ok && topicActivityStr != "" {
			lastActivity = parseSQLiteTime(topicActivityStr)
			ok = !lastActivity.IsZero()
		}
		if !ok || !lastActivity.Before(*opts.InactiveBefore) {
			return ErrLifecycleSkipped
		}
	}

	// Count other active threads in the project within the transaction.
	var otherActive int
	if hasArchivedAt {
		err = tx.QueryRowContext(ctx, `
SELECT COUNT(*)
  FROM webchat_topic t
  LEFT JOIN conversations c ON c.id = t.conversation_id
 WHERE t.project_id = ? AND t.deleted_at IS NULL AND t.id <> ? AND c.archived_at IS NULL
`, projectID, topicID).Scan(&otherActive)
	} else {
		err = tx.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM webchat_topic WHERE project_id = ? AND deleted_at IS NULL AND id <> ?",
			projectID, topicID).Scan(&otherActive)
	}
	if err != nil {
		return fmt.Errorf("webchat store: delete topic lock: %w", err)
	}
	if otherActive < 1 {
		return ErrLastThread
	}

	now := time.Now().UTC().Truncate(time.Microsecond)
	if hasConv && convID.Valid && convID.String != "" {
		// Soft-delete the authoritative conversations row first.
		// conversations is an Ent table: bind a time.Time, not RFC3339 text.
		if _, err := tx.ExecContext(ctx,
			`UPDATE conversations SET deleted_at = ? WHERE id = ? AND deleted_at IS NULL`,
			now, convID.String); err != nil {
			return fmt.Errorf("webchat store: delete linked conversation: %w", err)
		}
	}

	// Mirror soft-delete to webchat_topic within the same transaction.
	_, err = tx.ExecContext(ctx,
		"UPDATE webchat_topic SET deleted_at = ? WHERE id = ? AND deleted_at IS NULL",
		now.Format(time.RFC3339Nano), topicID)
	if err != nil {
		return fmt.Errorf("webchat store: delete topic: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		"DELETE FROM webchat_mention WHERE conversation_key = ?", topicID); err != nil {
		return fmt.Errorf("webchat store: delete topic mentions: %w", err)
	}

	return tx.Commit()
}

// ArchiveTopicGuarded sets (at != nil) or clears (at == nil) archived_at on
// the topic's linked conversation inside a serializable transaction. Archiving
// enforces the last-active-thread rule and preserves an existing archived_at
// timestamp idempotently.
func (s *SqliteWebChatStore) ArchiveTopicGuarded(ctx context.Context, topicID string, at *time.Time, inactiveBefore *time.Time) error {
	if !s.hasConversationArchivedAt() {
		return ErrConversationNotLinked
	}

	var projectID string
	var convID sql.NullString
	err := s.db.QueryRowContext(ctx,
		"SELECT project_id, conversation_id FROM webchat_topic WHERE id = ? AND deleted_at IS NULL",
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

	tx, err := txdiag.BeginTx(ctx, s.db, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		return fmt.Errorf("webchat store: archive topic begin tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	// Re-read topic inside tx in case it was deleted concurrently.
	if err := tx.QueryRowContext(ctx,
		"SELECT conversation_id FROM webchat_topic WHERE id = ? AND deleted_at IS NULL",
		topicID).Scan(&convID); err != nil {
		if err == sql.ErrNoRows {
			return store.ErrNotFound
		}
		return fmt.Errorf("webchat store: archive topic lookup: %w", err)
	}
	if !convID.Valid || convID.String == "" {
		return ErrConversationNotLinked
	}

	var rawArchivedAt, rawLastActivity any
	if err := tx.QueryRowContext(ctx,
		`SELECT archived_at, last_activity_at FROM conversations WHERE id = ? AND deleted_at IS NULL`,
		convID.String).Scan(&rawArchivedAt, &rawLastActivity); err != nil {
		if err == sql.ErrNoRows {
			return store.ErrNotFound
		}
		return fmt.Errorf("webchat store: archive topic conversation lookup: %w", err)
	}

	if inactiveBefore != nil {
		lastActivity, ok := parseSQLiteTimestamp(rawLastActivity)
		if !ok || !lastActivity.Before(*inactiveBefore) {
			return ErrLifecycleSkipped
		}
	}

	if at != nil {
		if rawArchivedAt != nil {
			// Already archived — idempotent, preserve existing archived_at.
			return tx.Commit()
		}
		var otherActive int
		if err := tx.QueryRowContext(ctx, `
SELECT COUNT(*)
  FROM webchat_topic t
  LEFT JOIN conversations c ON c.id = t.conversation_id
 WHERE t.project_id = ? AND t.deleted_at IS NULL AND t.id <> ? AND c.archived_at IS NULL
`, projectID, topicID).Scan(&otherActive); err != nil {
			return fmt.Errorf("webchat store: archive topic active count: %w", err)
		}
		if otherActive < 1 {
			return ErrLastThread
		}
		ts := at.UTC().Truncate(time.Microsecond)
		if _, err := tx.ExecContext(ctx,
			`UPDATE conversations SET archived_at = ? WHERE id = ? AND deleted_at IS NULL AND archived_at IS NULL`,
			ts, convID.String); err != nil {
			return fmt.Errorf("webchat store: archive topic update: %w", err)
		}
	} else {
		if _, err := tx.ExecContext(ctx,
			`UPDATE conversations SET archived_at = NULL WHERE id = ? AND deleted_at IS NULL`,
			convID.String); err != nil {
			return fmt.Errorf("webchat store: unarchive topic update: %w", err)
		}
	}

	return tx.Commit()
}

// TouchTopicActivity updates last_activity_at and, when messageID is
// non-empty, also updates last_message_id. An empty messageID is
// accepted gracefully — this happens when the spoke receives a
// StructuredMessage (which has no ID) rather than a store.Message.
func (s *SqliteWebChatStore) TouchTopicActivity(ctx context.Context, topicID, messageID string) error {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if messageID != "" {
		const q = `UPDATE webchat_topic SET last_message_id = ?, last_activity_at = ? WHERE id = ? OR conversation_id = ?`
		_, err := s.db.ExecContext(ctx, q, messageID, now, topicID, topicID)
		if err != nil {
			return fmt.Errorf("webchat store: touch topic activity: %w", err)
		}
		return nil
	}
	const q = `UPDATE webchat_topic SET last_activity_at = ? WHERE id = ? OR conversation_id = ?`
	_, err := s.db.ExecContext(ctx, q, now, topicID, topicID)
	if err != nil {
		return fmt.Errorf("webchat store: touch topic activity: %w", err)
	}
	return nil
}

// EnsureGeneralTopic idempotently creates the #general topic for a project.
// Returns the topic ID (existing or new) and whether a new row was inserted.
// When creating a new topic, a linked conversations row is atomically created
// if the conversations table exists (it is Ent-managed and may not exist in
// all environments).
func (s *SqliteWebChatStore) EnsureGeneralTopic(ctx context.Context, projectID, createdBy string) (string, bool, error) {
	newID := uuid.New().String()
	convID := uuid.New().String()
	// nowT is bound into the ent conversations table, now into webchat_topic.
	nowT := time.Now().UTC()
	now := nowT.Format(time.RFC3339Nano)

	// DEF-156: derive the external_ref that will be written on the linked
	// conversation row, using the same derivation as CreateTopic and Route 3.
	extRef, extRefErr := messaging.ThreadConversationExternalRef(projectID, newID)
	if extRefErr != nil {
		return "", false, fmt.Errorf("webchat store: derive conversation key for general topic: %w", extRefErr)
	}

	// INVARIANT U-TX-1: all ambient-pool queries (hasConversationsTable,
	// pre-mint lookup) MUST complete BEFORE BeginTx. At MaxOpenConns=1
	// a s.db call inside the tx deadlocks.
	hasConvTable := s.hasConversationsTable()

	// DEF-156: pre-mint lookup — check whether a conversation with this
	// derived key already exists. If so, link to it instead of minting.
	var existingConvID string
	needMint := true
	if hasConvTable {
		lookupErr := s.db.QueryRow(
			`SELECT id FROM conversations WHERE surface = 'native' AND external_ref = ? AND deleted_at IS NULL`,
			extRef).Scan(&existingConvID)
		if lookupErr != nil && lookupErr != sql.ErrNoRows {
			return "", false, fmt.Errorf("webchat store: pre-mint conversation lookup for general topic: %w", lookupErr)
		}
		if existingConvID != "" {
			needMint = false
			convID = existingConvID
		}
	}

	tx, err := txdiag.BeginTx(ctx, s.db, nil)
	if err != nil {
		return "", false, fmt.Errorf("webchat store: begin ensure general tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	var insert string
	if hasConvTable {
		insert = `INSERT INTO webchat_topic (id, project_id, name, is_general, conversation_id, created_by, created_at)
VALUES (?, ?, 'general', 1, ?, ?, ?)
ON CONFLICT DO NOTHING`
	} else {
		insert = `INSERT INTO webchat_topic (id, project_id, name, is_general, created_by, created_at)
VALUES (?, ?, 'general', 1, ?, ?)
ON CONFLICT DO NOTHING`
	}

	var res sql.Result
	if hasConvTable {
		res, err = tx.ExecContext(ctx, insert, newID, projectID, convID, createdBy, now)
	} else {
		res, err = tx.ExecContext(ctx, insert, newID, projectID, createdBy, now)
	}
	if err != nil {
		return "", false, fmt.Errorf("webchat store: ensure general topic: %w", err)
	}

	inserted, _ := res.RowsAffected()
	if inserted > 0 && hasConvTable && needMint {
		// New topic was created and no pre-existing conversation found —
		// create the linked conversation with the derived external_ref.
		// DEF-36: group conversations do NOT populate the participant listing index.
		// Group conversation participants are derived from project membership, not
		// from an explicit participant table. The participant table is a listing
		// index, NEVER the access authority (design doc §2.4.2.1).
		_, err = tx.ExecContext(ctx,
			`INSERT INTO conversations (id, project_id, kind, surface, external_ref, parent_ref, display_name, drift_state, last_activity_at, created_at)
			 VALUES (?, ?, 'group', 'native', ?, '', 'general', 'active', ?, ?)`,
			convID, projectID, extRef, nowT, nowT)
		if err != nil {
			return "", false, fmt.Errorf("webchat store: create conversation for general topic: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return "", false, fmt.Errorf("webchat store: commit ensure general tx: %w", err)
	}

	// Return the ID of the existing or newly created #general topic.
	const lookup = `SELECT id FROM webchat_topic WHERE project_id = ? AND is_general = 1 AND deleted_at IS NULL`
	var id string
	err = s.db.QueryRowContext(ctx, lookup, projectID).Scan(&id)
	if err != nil {
		return "", false, fmt.Errorf("webchat store: ensure general topic lookup: %w", err)
	}
	return id, id == newID, nil
}

func (s *SqliteWebChatStore) hasTable(name string) bool {
	var count int
	err := s.db.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?", name).Scan(&count)
	return err == nil && count > 0
}

func (s *SqliteWebChatStore) hasTableColumn(table, column string) bool {
	var count int
	err := s.db.QueryRow("SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = ?", table, column).Scan(&count)
	return err == nil && count > 0
}

// ---------------------------------------------------------------------------
// Wave-2 Read-state methods (SQLite)
// ---------------------------------------------------------------------------

// GetReadState returns the read state for a user+conversation pair.
func (s *SqliteWebChatStore) GetReadState(ctx context.Context, userID, conversationKey string) (*WebChatReadState, error) {
	const query = `
SELECT user_id, conversation_key, COALESCE(last_read_message_id, ''),
       COALESCE(last_read_at, ''), pinned, muted
  FROM webchat_read_state
 WHERE user_id = ? AND conversation_key = ?
`
	var rs WebChatReadState
	var lastReadAtStr string
	var pinned, muted int
	err := s.db.QueryRowContext(ctx, query, userID, conversationKey).Scan(
		&rs.UserID, &rs.ConversationKey, &rs.LastReadMessageID,
		&lastReadAtStr, &pinned, &muted)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, fmt.Errorf("webchat store: get read state: %w", err)
	}
	rs.LastReadAt = parseSQLiteTime(lastReadAtStr)
	rs.Pinned = pinned != 0
	rs.Muted = muted != 0
	return &rs, nil
}

// SetReadState upserts the read watermark.
func (s *SqliteWebChatStore) SetReadState(ctx context.Context, userID, conversationKey, messageID string) error {
	const query = `
INSERT INTO webchat_read_state (user_id, conversation_key, last_read_message_id, last_read_at)
VALUES (?, ?, ?, ?)
ON CONFLICT (user_id, conversation_key)
DO UPDATE SET
    last_read_message_id = excluded.last_read_message_id,
    last_read_at = excluded.last_read_at
`
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err := s.db.ExecContext(ctx, query, userID, conversationKey, messageID, now)
	if err != nil {
		return fmt.Errorf("webchat store: set read state: %w", err)
	}
	return nil
}

// GetReadStates returns read states for a user across multiple conversations.
func (s *SqliteWebChatStore) GetReadStates(ctx context.Context, userID string, conversationKeys []string) ([]WebChatReadState, error) {
	if len(conversationKeys) == 0 {
		return nil, nil
	}

	placeholders := make([]string, len(conversationKeys))
	args := make([]interface{}, 0, len(conversationKeys)+1)
	args = append(args, userID)
	for i, key := range conversationKeys {
		placeholders[i] = "?"
		args = append(args, key)
	}

	query := fmt.Sprintf(`
SELECT user_id, conversation_key, COALESCE(last_read_message_id, ''),
       COALESCE(last_read_at, ''), pinned, muted
  FROM webchat_read_state
 WHERE user_id = ? AND conversation_key IN (%s)
`, strings.Join(placeholders, ","))

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("webchat store: get read states: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var states []WebChatReadState
	for rows.Next() {
		var rs WebChatReadState
		var lastReadAtStr string
		var pinned, muted int
		if err := rows.Scan(&rs.UserID, &rs.ConversationKey, &rs.LastReadMessageID,
			&lastReadAtStr, &pinned, &muted); err != nil {
			return nil, fmt.Errorf("webchat store: scan read state: %w", err)
		}
		rs.LastReadAt = parseSQLiteTime(lastReadAtStr)
		rs.Pinned = pinned != 0
		rs.Muted = muted != 0
		states = append(states, rs)
	}
	return states, rows.Err()
}

// SetPinned updates the pinned flag.
func (s *SqliteWebChatStore) SetPinned(ctx context.Context, userID, conversationKey string, pinned bool) error {
	pinnedInt := 0
	if pinned {
		pinnedInt = 1
	}
	const query = `
INSERT INTO webchat_read_state (user_id, conversation_key, pinned)
VALUES (?, ?, ?)
ON CONFLICT (user_id, conversation_key)
DO UPDATE SET pinned = excluded.pinned
`
	_, err := s.db.ExecContext(ctx, query, userID, conversationKey, pinnedInt)
	if err != nil {
		return fmt.Errorf("webchat store: set pinned: %w", err)
	}
	return nil
}

// SetMuted updates the muted flag.
func (s *SqliteWebChatStore) SetMuted(ctx context.Context, userID, conversationKey string, muted bool) error {
	mutedInt := 0
	if muted {
		mutedInt = 1
	}
	const query = `
INSERT INTO webchat_read_state (user_id, conversation_key, muted)
VALUES (?, ?, ?)
ON CONFLICT (user_id, conversation_key)
DO UPDATE SET muted = excluded.muted
`
	_, err := s.db.ExecContext(ctx, query, userID, conversationKey, mutedInt)
	if err != nil {
		return fmt.Errorf("webchat store: set muted: %w", err)
	}
	return nil
}

// ---------------------------------------------------------------------------
// Wave-2 User-prefs methods (SQLite)
// ---------------------------------------------------------------------------

// GetUserPrefs returns the user's rail preferences. Returns defaults if no row.
func (s *SqliteWebChatStore) GetUserPrefs(ctx context.Context, userID string) (*WebChatUserPrefs, error) {
	const query = `
SELECT user_id, space_sort_mode, COALESCE(space_order, ''), thread_sort_mode,
       COALESCE(thread_order, ''), COALESCE(thread_groups, ''),
       thread_groups_migrated_at IS NOT NULL
  FROM webchat_user_prefs
 WHERE user_id = ?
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
func (s *SqliteWebChatStore) SetUserPrefs(ctx context.Context, userID string, prefs WebChatUserPrefs) error {
	const query = `
INSERT INTO webchat_user_prefs (user_id, space_sort_mode, space_order, thread_sort_mode, thread_order, thread_groups)
VALUES (?, ?, ?, ?, ?, ?)
ON CONFLICT (user_id)
DO UPDATE SET
    space_sort_mode = excluded.space_sort_mode,
    space_order = excluded.space_order,
    thread_sort_mode = excluded.thread_sort_mode,
    thread_order = excluded.thread_order,
    thread_groups = excluded.thread_groups,
    thread_groups_migrated_at = CASE
        WHEN webchat_user_prefs.thread_groups IS excluded.thread_groups
        THEN webchat_user_prefs.thread_groups_migrated_at
        ELSE NULL
    END
`
	_, err := s.db.ExecContext(ctx, query, userID, prefs.SpaceSortMode,
		NullableString(prefs.SpaceOrder), prefs.ThreadSortMode,
		NullableString(prefs.ThreadOrder), NullableString(prefs.ThreadGroups))
	if err != nil {
		return fmt.Errorf("webchat store: set user prefs: %w", err)
	}
	return nil
}

// ListUserPrefsPendingThreadGroupMigration returns the rows whose personal
// thread groups are not migrated yet.
func (s *SqliteWebChatStore) ListUserPrefsPendingThreadGroupMigration(ctx context.Context) ([]WebChatUserPrefs, error) {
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
func (s *SqliteWebChatStore) MarkUserPrefsThreadGroupsMigrated(ctx context.Context, userID, threadGroups, oldThreadOrder, newThreadOrder string) (bool, error) {
	const query = `
UPDATE webchat_user_prefs
   SET thread_order = ?, thread_groups_migrated_at = ?
 WHERE user_id = ?
   AND thread_groups_migrated_at IS NULL
   AND COALESCE(thread_groups, '') = ?
   AND COALESCE(thread_order, '') = ?
`
	res, err := s.db.ExecContext(ctx, query, NullableString(newThreadOrder),
		time.Now().UTC().Format(time.RFC3339Nano), userID, threadGroups, oldThreadOrder)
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
// Wave-2 DM methods (SQLite)
// ---------------------------------------------------------------------------

// UpsertDM upserts a participant row for a DM conversation.
//
// An empty LastMessageID means "unknown", not "clear it": registration
// callers (ensureDMRegistered) never carry a message ID, and overwriting the
// stored watermark with NULL would break the unread indicator, which compares
// last_message_id against the reader's watermark.
func (s *SqliteWebChatStore) UpsertDM(ctx context.Context, dm WebChatDM) error {
	const query = `
INSERT INTO webchat_dm (conversation_key, participant_id, peer_id, peer_kind, last_message_id, last_activity_at)
VALUES (?, ?, ?, ?, ?, ?)
ON CONFLICT (participant_id, conversation_key)
DO UPDATE SET
    peer_id = excluded.peer_id,
    peer_kind = excluded.peer_kind,
    last_message_id = COALESCE(excluded.last_message_id, webchat_dm.last_message_id),
    last_activity_at = COALESCE(excluded.last_activity_at, webchat_dm.last_activity_at)
`
	activityAt := ""
	if !dm.LastActivityAt.IsZero() {
		activityAt = dm.LastActivityAt.UTC().Format(time.RFC3339Nano)
	}
	_, err := s.db.ExecContext(ctx, query, dm.ConversationKey, dm.ParticipantID,
		dm.PeerID, dm.PeerKind, NullableString(dm.LastMessageID), NullableString(activityAt))
	if err != nil {
		return fmt.Errorf("webchat store: upsert dm: %w", err)
	}
	return nil
}

// ListDMs returns all DM conversations for a participant.
func (s *SqliteWebChatStore) ListDMs(ctx context.Context, participantID string) ([]WebChatDM, error) {
	const query = `
SELECT conversation_key, participant_id, peer_id, peer_kind,
       COALESCE(last_message_id, ''), COALESCE(last_activity_at, '')
  FROM webchat_dm
 WHERE participant_id = ?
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
		var activityStr string
		if err := rows.Scan(&dm.ConversationKey, &dm.ParticipantID, &dm.PeerID,
			&dm.PeerKind, &dm.LastMessageID, &activityStr); err != nil {
			return nil, fmt.Errorf("webchat store: scan dm: %w", err)
		}
		dm.LastActivityAt = parseSQLiteTime(activityStr)
		dms = append(dms, dm)
	}
	return dms, rows.Err()
}

// TouchDMActivity updates watermarks for a DM conversation (all participant
// rows). When messageID is empty, only last_activity_at is updated.
func (s *SqliteWebChatStore) TouchDMActivity(ctx context.Context, conversationKey, messageID string) error {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if messageID != "" {
		const q = `UPDATE webchat_dm SET last_message_id = ?, last_activity_at = ? WHERE conversation_key = ?`
		_, err := s.db.ExecContext(ctx, q, messageID, now, conversationKey)
		if err != nil {
			return fmt.Errorf("webchat store: touch dm activity: %w", err)
		}
		return nil
	}
	const q = `UPDATE webchat_dm SET last_activity_at = ? WHERE conversation_key = ?`
	_, err := s.db.ExecContext(ctx, q, now, conversationKey)
	if err != nil {
		return fmt.Errorf("webchat store: touch dm activity: %w", err)
	}
	return nil
}

// ---------------------------------------------------------------------------
// Wave-2 Search methods (SQLite)
// ---------------------------------------------------------------------------

// EscapeLikeTerm escapes a search term for a LIKE or ILIKE pattern written
// with ESCAPE '\', so every character of the term matches literally. The
// backslash is escaped FIRST: escaping % or _ first would add backslashes
// that the backslash pass then doubles, turning "\%" back into a wildcard.
// A term ending in a single backslash ("ab\") becomes "ab\\" and so cannot
// escape the pattern's closing %.
func EscapeLikeTerm(term string) string {
	term = strings.ReplaceAll(term, `\`, `\\`)
	term = strings.ReplaceAll(term, `%`, `\%`)
	term = strings.ReplaceAll(term, `_`, `\_`)
	return term
}

// SearchError wraps a search query error. When the search's context has
// ended, the result also matches ctx.Err() (context.DeadlineExceeded or
// context.Canceled) under errors.Is, whatever form the driver reported the
// interrupt in, so the handler can map a timeout to 503 SEARCH_TIMEOUT.
func SearchError(ctx context.Context, step string, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil && !errors.Is(err, ctxErr) {
		return fmt.Errorf("webchat store: %s: %w", step, errors.Join(err, ctxErr))
	}
	return fmt.Errorf("webchat store: %s: %w", step, err)
}

// SearchChatMessages performs a case-insensitive substring search over the
// messages table, scoped to channel='web'. SQLite LIKE is case-insensitive
// for ASCII which covers most search queries.
func (s *SqliteWebChatStore) SearchChatMessages(ctx context.Context, filter ChatSearchFilter) ([]ChatSearchResult, string, error) {
	if filter.Limit <= 0 {
		filter.Limit = 50
	}
	if filter.Limit > 200 {
		filter.Limit = 200
	}

	// Check if the messages table exists, through the search handle, so a
	// search never queues for the main handle's connection (round-2 R2-03).
	var tables int
	if err := s.searchHandle().QueryRowContext(ctx,
		"SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name = 'messages'").Scan(&tables); err != nil {
		return nil, "", SearchError(ctx, "check table messages exists", err)
	}
	if tables == 0 {
		return nil, "", nil
	}

	// Build the query dynamically based on filter.
	var conditions []string
	var args []interface{}

	conditions = append(conditions, "m.channel = 'web'")
	// Hub-minted reaction history and notice rows are never web chat bubbles
	// and must not appear in web chat search results.
	conditions = append(conditions, "m.type NOT IN ('"+messages.TypeReaction+"', '"+messages.TypeReactionNotice+"')")
	// The term is matched literally: EscapeLikeTerm escapes \, % and _, so
	// user input can never widen the pattern (design v3 section 9 item 3).
	conditions = append(conditions, `m.msg LIKE '%' || ? || '%' ESCAPE '\'`)
	args = append(args, EscapeLikeTerm(filter.Query))
	// A soft-deleted message is never a result, even before (or without)
	// the best-effort blanking of its text: the rule the history endpoint
	// applies (design v3 section 9 item 4).
	conditions = append(conditions, "x.deleted_at IS NULL")

	if filter.ConversationKey != "" {
		if strings.HasPrefix(filter.ConversationKey, "dm:") {
			conditions = append(conditions, "c.surface = 'native' AND c.external_ref = ? AND c.deleted_at IS NULL")
			args = append(args, filter.ConversationKey)
		} else {
			conditions = append(conditions, "t.id = ?")
			args = append(args, filter.ConversationKey)
		}
	}

	if filter.ProjectID != "" {
		conditions = append(conditions, "m.project_id = ?")
		args = append(args, filter.ProjectID)
	} else if len(filter.ProjectIDs) > 0 {
		placeholders := make([]string, len(filter.ProjectIDs))
		for i, pid := range filter.ProjectIDs {
			placeholders[i] = "?"
			args = append(args, pid)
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
			conditions = append(conditions, "(c.id IS NOT NULL AND c.kind <> 'direct' AND substr(COALESCE(c.external_ref, ''), 1, 3) <> 'dm:')")
		} else {
			prefix, suffix := dmParticipantBounds(filter.DMParticipantUserID)
			conditions = append(conditions, "(c.id IS NOT NULL AND ((c.kind <> 'direct' AND substr(COALESCE(c.external_ref, ''), 1, 3) <> 'dm:')"+
				" OR substr(COALESCE(c.external_ref, ''), 1, length(?)) = ? OR substr(COALESCE(c.external_ref, ''), -length(?)) = ?))")
			args = append(args, prefix, prefix, suffix, suffix)
		}
	}

	// Keyset pagination cursor: "timestamp|id", the timestamp in RFC3339Nano.
	// messages.created is an ent column, which stores time.Time.String() text,
	// so the cursor is bound as a time.Time: compared as an RFC3339 string the
	// "T" separator sorts after the stored " ", and the cursor never advances.
	if filter.Cursor != "" {
		cursorParts := strings.SplitN(filter.Cursor, "|", 2)
		if len(cursorParts) == 2 {
			cursorAt, err := time.Parse(time.RFC3339Nano, cursorParts[0])
			if err != nil {
				return nil, "", fmt.Errorf("webchat store: search messages: %w: timestamp: %w", ErrInvalidSearchCursor, err)
			}
			cursorAt = cursorAt.UTC()
			conditions = append(conditions, "(m.created < ? OR (m.created = ? AND m.id < ?))")
			args = append(args, cursorAt, cursorAt, cursorParts[1])
		}
	}

	query := fmt.Sprintf(`
SELECT m.id, m.project_id, COALESCE(t.id, CASE WHEN c.kind = 'direct' THEN c.external_ref ELSE '' END, ''), m.sender, m.msg, m.created
  FROM messages m
  LEFT JOIN webchat_message_ext x ON x.message_id = m.id
  LEFT JOIN conversations c ON c.id = m.conversation_id
  LEFT JOIN webchat_topic t ON lower(t.conversation_id) = m.conversation_id AND COALESCE(t.conversation_id, '') <> ''
 WHERE %s
 ORDER BY m.created DESC, m.id DESC
 LIMIT ?
`, strings.Join(conditions, " AND "))
	args = append(args, filter.Limit+1) // fetch one extra to detect next page

	// The read-only search handle (WithSearchDB) keeps a slow search off the
	// main handle. The caller's context deadline interrupts the statement
	// (modernc calls sqlite3_interrupt when the context ends).
	rows, err := s.searchHandle().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, "", SearchError(ctx, "search messages", err)
	}
	defer func() { _ = rows.Close() }()

	var results []ChatSearchResult
	for rows.Next() {
		var r ChatSearchResult
		var createdStr string
		if err := rows.Scan(&r.MessageID, &r.ProjectID, &r.ConversationKey, &r.SenderName, &r.Content, &createdStr); err != nil {
			return nil, "", fmt.Errorf("webchat store: scan search result: %w", err)
		}
		r.Timestamp = parseSQLiteTime(createdStr)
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

// ---------------------------------------------------------------------------
// Wave-2 Migrations (SQLite)
// ---------------------------------------------------------------------------

// GetTopicConversationID returns the conversation_id for a webchat topic.
// Returns ("", error) if the topic does not exist or is soft-deleted.
// Returns ("", nil) if the topic exists but has no conversation_id yet.
func (s *SqliteWebChatStore) GetTopicConversationID(ctx context.Context, topicID string) (string, error) {
	const query = `SELECT COALESCE(conversation_id, '') FROM webchat_topic WHERE id = ? AND deleted_at IS NULL`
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
func (s *SqliteWebChatStore) GetTopicConversationIDInProject(ctx context.Context, projectID, topicID string) (string, error) {
	const query = `SELECT COALESCE(conversation_id, '') FROM webchat_topic WHERE id = ? AND project_id = ? AND deleted_at IS NULL`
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
func (s *SqliteWebChatStore) GetTopicConversationIDIncludingDeletedInProject(ctx context.Context, projectID, topicID string) (string, error) {
	const query = `SELECT COALESCE(conversation_id, '') FROM webchat_topic WHERE id = ? AND project_id = ?`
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
func (s *SqliteWebChatStore) GetTopicConversationIDIncludingDeleted(ctx context.Context, topicID string) (string, error) {
	const query = `SELECT COALESCE(conversation_id, '') FROM webchat_topic WHERE id = ?`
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
func (s *SqliteWebChatStore) runMigrations() error {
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

// addUserPrefsThreadColumns adds thread_order and thread_groups columns to
// webchat_user_prefs for existing databases that lack them.
func (s *SqliteWebChatStore) addUserPrefsThreadColumns() error {
	migrationName := "add_user_prefs_thread_columns"
	done, err := s.migrationCompleted(migrationName)
	if err != nil {
		return err
	}
	if done {
		return nil
	}
	_, err = s.db.Exec("ALTER TABLE webchat_user_prefs ADD COLUMN thread_order TEXT")
	if err != nil {
		// Column may already exist if table was created fresh with the new DDL
		if !strings.Contains(err.Error(), "duplicate column") {
			return err
		}
	}
	_, err = s.db.Exec("ALTER TABLE webchat_user_prefs ADD COLUMN thread_groups TEXT")
	if err != nil {
		if !strings.Contains(err.Error(), "duplicate column") {
			return err
		}
	}
	return s.markMigrationCompleted(migrationName)
}

// addUserPrefsThreadGroupsMigratedAt adds the thread_groups_migrated_at
// column (ptone/scion#4424, design section 5a) to webchat_user_prefs for
// existing databases that lack it.
func (s *SqliteWebChatStore) addUserPrefsThreadGroupsMigratedAt() error {
	migrationName := "add_user_prefs_thread_groups_migrated_at"
	done, err := s.migrationCompleted(migrationName)
	if err != nil {
		return err
	}
	if done {
		return nil
	}
	_, err = s.db.Exec("ALTER TABLE webchat_user_prefs ADD COLUMN thread_groups_migrated_at TEXT")
	if err != nil {
		// The column exists if the table was created fresh with the new DDL.
		if !strings.Contains(err.Error(), "duplicate column") {
			return err
		}
	}
	return s.markMigrationCompleted(migrationName)
}

// addTopicConversationID adds the conversation_id column and unique index
// to the webchat_topic table for existing databases.
func (s *SqliteWebChatStore) addTopicConversationID() error {
	done, err := s.migrationCompleted("topic_conversation_id")
	if err != nil {
		return err
	}
	if done {
		return nil
	}

	// ALTER TABLE ADD COLUMN is idempotent-safe: if the column already exists
	// (DDL ran first), we just skip the error.
	_, err = s.db.Exec(`ALTER TABLE webchat_topic ADD COLUMN conversation_id TEXT`)
	if err != nil && !strings.Contains(err.Error(), "duplicate column") {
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
// INVARIANT U-TX-1: hasConversationsTable() is called BEFORE BeginTx.
func (s *SqliteWebChatStore) backfillTopicConversations() error {
	done, err := s.migrationCompleted("topic_conversation_backfill")
	if err != nil {
		return err
	}
	if done {
		return nil
	}

	// Check for conversations table BEFORE any transaction (U-TX-1).
	if !s.hasConversationsTable() {
		// No conversations table — nothing to backfill; mark as complete.
		return s.markMigrationCompleted("topic_conversation_backfill")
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

			// DEF-156 P2: look up (native, extRef) BEFORE BeginTx — U-TX-1
			// discipline. If the message backfill (Route 3) already minted a
			// conversation on this key, link the topic to it rather than minting.
			var existingConvID string
			lookupErr := s.db.QueryRow(
				`SELECT id FROM conversations WHERE surface = 'native' AND external_ref = ? AND deleted_at IS NULL`,
				extRef).Scan(&existingConvID)
			if lookupErr != nil && lookupErr != sql.ErrNoRows {
				return fmt.Errorf("lookup existing conversation for topic %s: %w", t.id, lookupErr)
			}

			convID := existingConvID
			needMint := convID == ""
			if needMint {
				convID = uuid.New().String()
			}
			// Bound into the ent conversations table: a time.Time, not RFC3339 text.
			now := time.Now().UTC()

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
					`INSERT INTO conversations (id, project_id, kind, surface, external_ref, parent_ref, display_name, drift_state, last_activity_at, created_at)
					 VALUES (?, ?, 'group', 'native', ?, '', ?, 'active', ?, ?)`,
					convID, t.projectID, extRef, t.name, now, now)
				if err != nil {
					return fmt.Errorf("insert conversation for topic %s: %w", t.id, err)
				}
			}

			// UPDATE the topic — WHERE conversation_id IS NULL makes this safe
			// under concurrent runs.
			res, err := tx.Exec(
				`UPDATE webchat_topic SET conversation_id = ? WHERE id = ? AND conversation_id IS NULL`,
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
// still NULL or empty. It only fills in missing values, so it is non-destructive
// and idempotent. DM rows are already covered by messaging/backfill.go.
func (s *SqliteWebChatStore) backfillNativeMessageConversations() error {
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
	var hasConvCol int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('messages') WHERE name = 'conversation_id'`).Scan(&hasConvCol); err != nil {
		return fmt.Errorf("check messages.conversation_id column: %w", err)
	}
	if hasConvCol == 0 {
		slog.Debug("Webchat native message conversation backfill deferred: messages.conversation_id column does not exist yet")
		return nil
	}

	_, err = s.db.Exec(`
UPDATE messages
   SET conversation_id = lower(t.conversation_id)
  FROM webchat_topic t
 WHERE messages.thread_id = t.id
   AND COALESCE(t.conversation_id, '') <> ''
   AND (messages.conversation_id IS NULL OR messages.conversation_id = '')`)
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
// INVARIANT U-TX-1: hasConversationsTable() is called BEFORE BeginTx.
func (s *SqliteWebChatStore) reconcileTopicConversations() error {
	const migrationName = "topic_conversation_reconcile"
	done, err := s.migrationCompleted(migrationName)
	if err != nil {
		return err
	}
	if done {
		return nil
	}

	// conversations is Ent-managed and may not exist in bare test setups.
	// Leave unrecorded so the next Init reconciles once the table exists.
	if !s.hasConversationsTable() {
		return nil
	}

	rows, err := s.db.Query(
		`SELECT t.id, t.conversation_id, t.name, t.deleted_at,
		        COALESCE(c.display_name, ''), c.deleted_at,
		        c.surface, COALESCE(c.external_ref, '')
		   FROM webchat_topic t
		   JOIN conversations c ON c.id = t.conversation_id
		  WHERE t.conversation_id IS NOT NULL AND t.conversation_id <> ''`)
	if err != nil {
		return fmt.Errorf("select linked topics for reconcile: %w", err)
	}

	type reconcileUpdate struct {
		topicID     string
		convID      string
		name        string
		deletedAt   *time.Time
		resurrect   bool
		surface     string
		externalRef string
	}
	var drifted []reconcileUpdate
	for rows.Next() {
		var topicID, convID, topicName, convName, surface, externalRef string
		var topicDeletedRaw, convDeletedRaw any
		if err := rows.Scan(&topicID, &convID, &topicName, &topicDeletedRaw, &convName, &convDeletedRaw, &surface, &externalRef); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan linked topic for reconcile: %w", err)
		}
		tDel := ParseSQLiteNullableTime(topicDeletedRaw)
		cDel := ParseSQLiteNullableTime(convDeletedRaw)
		if convName != topicName || !nullableTimesEqualMicro(tDel, cDel) {
			var normDel *time.Time
			if tDel != nil {
				u := tDel.UTC().Truncate(time.Microsecond)
				normDel = &u
			}
			drifted = append(drifted, reconcileUpdate{
				topicID:     topicID,
				convID:      convID,
				name:        topicName,
				deletedAt:   normDel,
				resurrect:   tDel == nil && cDel != nil,
				surface:     surface,
				externalRef: externalRef,
			})
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate linked topics for reconcile: %w", err)
	}
	_ = rows.Close()

	if len(drifted) > 0 {
		tx, err := txdiag.BeginTx(context.Background(), s.db, nil)
		if err != nil {
			return fmt.Errorf("begin reconcile tx: %w", err)
		}
		defer tx.Rollback() //nolint:errcheck

		for _, u := range drifted {
			if u.resurrect && u.externalRef != "" {
				var conflictID string
				cErr := tx.QueryRow(
					`SELECT id FROM conversations
					  WHERE surface = ? AND external_ref = ? AND deleted_at IS NULL AND id <> ?
					  LIMIT 1`,
					u.surface, u.externalRef, u.convID).Scan(&conflictID)
				if cErr != nil && cErr != sql.ErrNoRows {
					return fmt.Errorf("check reconcile conflict for conversation %s: %w", u.convID, cErr)
				}
				if conflictID != "" {
					slog.Warn("webchat reconcile: skipping conversation resurrection due to live external_ref conflict",
						"topic_id", u.topicID,
						"conversation_id", u.convID,
						"conflicting_conversation_id", conflictID,
						"surface", u.surface,
						"external_ref", u.externalRef)
					continue
				}
			}
			var delArg any
			if u.deletedAt != nil {
				delArg = *u.deletedAt
			}
			if _, err := tx.Exec(
				`UPDATE conversations SET display_name = ?, deleted_at = ? WHERE id = ?`,
				u.name, delArg, u.convID); err != nil {
				return fmt.Errorf("reconcile conversation %s: %w", u.convID, err)
			}
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("commit reconcile tx: %w", err)
		}
	}

	return s.markMigrationCompleted(migrationName)
}

func ParseSQLiteNullableTime(v any) *time.Time {
	switch val := v.(type) {
	case nil:
		return nil
	case time.Time:
		if val.IsZero() {
			return nil
		}
		u := val.UTC()
		return &u
	case string:
		if val == "" {
			return nil
		}
		parsed := parseSQLiteTime(val)
		if parsed.IsZero() {
			return nil
		}
		u := parsed.UTC()
		return &u
	case []byte:
		if len(val) == 0 {
			return nil
		}
		parsed := parseSQLiteTime(string(val))
		if parsed.IsZero() {
			return nil
		}
		u := parsed.UTC()
		return &u
	default:
		return nil
	}
}

func nullableTimesEqualMicro(a, b *time.Time) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return a.UTC().Truncate(time.Microsecond).Equal(b.UTC().Truncate(time.Microsecond))
}

// migrationCompleted checks whether a named migration has already run.
func (s *SqliteWebChatStore) migrationCompleted(name string) (bool, error) {
	var count int
	err := s.db.QueryRow("SELECT COUNT(*) FROM webchat_migrations WHERE name = ?", name).Scan(&count)
	if err != nil {
		return false, err
	}
	return count > 0, nil
}

// markMigrationCompleted records a migration as done.
func (s *SqliteWebChatStore) markMigrationCompleted(name string) error {
	const query = `INSERT INTO webchat_migrations (name, completed_at) VALUES (?, ?)`
	_, err := s.db.Exec(query, name, time.Now().UTC().Format(time.RFC3339Nano))
	return err
}

// migrateThreadIDs backfills thread_id from "agent:<id>" to "dm:agent:<aid>:user:<uid>"
// for web channel messages. Processes in batches to avoid locking.
func (s *SqliteWebChatStore) migrateThreadIDs(batchSize int) error {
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

	for {
		res, err := s.db.Exec(`
UPDATE messages SET thread_id = 'dm:agent:' ||
    CASE
        WHEN sender LIKE 'agent:%' THEN sender_id
        ELSE recipient_id
    END || ':user:' ||
    CASE
        WHEN sender LIKE 'agent:%' THEN
            CASE WHEN recipient_id != '' THEN recipient_id ELSE REPLACE(recipient, 'user:', '') END
        ELSE
            CASE WHEN sender_id != '' THEN sender_id ELSE REPLACE(sender, 'user:', '') END
    END
WHERE channel = 'web'
  AND thread_id LIKE 'agent:%'
  AND rowid IN (
      SELECT rowid FROM messages
       WHERE channel = 'web' AND thread_id LIKE 'agent:%'
       LIMIT ?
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
func (s *SqliteWebChatStore) seedFromWave1() error {
	done, err := s.migrationCompleted("wave1_seed")
	if err != nil {
		return err
	}
	if done {
		return nil
	}

	// Seed webchat_dm entries from webchat_thread rows.
	// Each wave-1 thread represents a user↔agent DM.
	// SQLite requires INSERT OR IGNORE for INSERT...SELECT with conflict handling.
	const seedDM = `
INSERT OR IGNORE INTO webchat_dm (conversation_key, participant_id, peer_id, peer_kind, last_message_id, last_activity_at)
SELECT
    'dm:agent:' || t.agent_id || ':user:' || t.user_id,
    t.user_id,
    t.agent_id,
    'agent',
    t.last_message_id,
    t.last_activity_at
FROM webchat_thread t
`
	if _, err := s.db.Exec(seedDM); err != nil {
		return fmt.Errorf("seed dm (user side): %w", err)
	}

	// Agent side of the DM.
	const seedDMAgent = `
INSERT OR IGNORE INTO webchat_dm (conversation_key, participant_id, peer_id, peer_kind, last_message_id, last_activity_at)
SELECT
    'dm:agent:' || t.agent_id || ':user:' || t.user_id,
    t.agent_id,
    t.user_id,
    'user',
    t.last_message_id,
    t.last_activity_at
FROM webchat_thread t
`
	if _, err := s.db.Exec(seedDMAgent); err != nil {
		return fmt.Errorf("seed dm (agent side): %w", err)
	}

	// Seed webchat_read_state from webchat_thread watermarks.
	const seedReadState = `
INSERT OR IGNORE INTO webchat_read_state (user_id, conversation_key, last_read_at)
SELECT
    t.user_id,
    'dm:agent:' || t.agent_id || ':user:' || t.user_id,
    t.last_read_at
FROM webchat_thread t
WHERE t.last_read_at IS NOT NULL
`
	if _, err := s.db.Exec(seedReadState); err != nil {
		return fmt.Errorf("seed read state: %w", err)
	}

	// Carry muted flag from webchat_thread_prefs into webchat_read_state.
	// For muted, we need to upsert: create the read_state row if it doesn't
	// exist, or update the muted flag if it does. SQLite INSERT OR REPLACE
	// would lose other columns, so we do a two-step approach.
	const seedMutedInsert = `
INSERT OR IGNORE INTO webchat_read_state (user_id, conversation_key, muted)
SELECT
    p.user_id,
    'dm:agent:' || p.agent_id || ':user:' || p.user_id,
    p.muted
FROM webchat_thread_prefs p
WHERE p.muted = 1
`
	if _, err := s.db.Exec(seedMutedInsert); err != nil {
		return fmt.Errorf("seed muted insert: %w", err)
	}

	// Update existing rows to set muted = 1.
	const seedMutedUpdate = `
UPDATE webchat_read_state SET muted = 1
WHERE (user_id, conversation_key) IN (
    SELECT p.user_id, 'dm:agent:' || p.agent_id || ':user:' || p.user_id
    FROM webchat_thread_prefs p
    WHERE p.muted = 1
)
`
	if _, err := s.db.Exec(seedMutedUpdate); err != nil {
		return fmt.Errorf("seed muted update: %w", err)
	}

	return s.markMigrationCompleted("wave1_seed")
}

// ---------------------------------------------------------------------------
// W7: Attachment metadata CRUD (SQLite)
// ---------------------------------------------------------------------------

// CreateAttachment inserts a new attachment metadata row.
func (s *SqliteWebChatStore) CreateAttachment(ctx context.Context, meta AttachmentMeta) error {
	const query = `
INSERT INTO webchat_attachment (id, project_id, filename, mime_type, size, uploaded_by, created_at)
VALUES (?, ?, ?, ?, ?, ?, ?)
`
	_, err := s.db.ExecContext(ctx, query, meta.ID, meta.ProjectID, meta.Filename, meta.MimeType, meta.Size, meta.UploadedBy, meta.CreatedAt.UTC().Format(time.RFC3339Nano))
	if err != nil {
		return fmt.Errorf("webchat store: create attachment: %w", err)
	}
	return nil
}

// GetAttachment returns attachment metadata by ID.
func (s *SqliteWebChatStore) GetAttachment(ctx context.Context, id string) (*AttachmentMeta, error) {
	const query = `
SELECT id, project_id, filename, mime_type, size, uploaded_by, created_at
FROM webchat_attachment WHERE id = ?
`
	var meta AttachmentMeta
	var createdAt string
	err := s.db.QueryRowContext(ctx, query, id).Scan(
		&meta.ID, &meta.ProjectID, &meta.Filename, &meta.MimeType,
		&meta.Size, &meta.UploadedBy, &createdAt,
	)
	if err != nil {
		return nil, fmt.Errorf("webchat store: get attachment: %w", err)
	}
	meta.CreatedAt = parseSQLiteTime(createdAt)
	return &meta, nil
}

// DeleteAttachment removes attachment metadata by ID.
func (s *SqliteWebChatStore) DeleteAttachment(ctx context.Context, id string) error {
	const query = `DELETE FROM webchat_attachment WHERE id = ?`
	_, err := s.db.ExecContext(ctx, query, id)
	if err != nil {
		return fmt.Errorf("webchat store: delete attachment: %w", err)
	}
	return nil
}

// LinkAttachmentToMessage associates an attachment with a message.
func (s *SqliteWebChatStore) LinkAttachmentToMessage(ctx context.Context, messageID, attachmentID string) error {
	const query = `
INSERT OR IGNORE INTO webchat_message_attachment (message_id, attachment_id)
VALUES (?, ?)
`
	_, err := s.db.ExecContext(ctx, query, messageID, attachmentID)
	if err != nil {
		return fmt.Errorf("webchat store: link attachment: %w", err)
	}
	return nil
}

// ListMessageIDsForAttachment returns up to limit IDs of messages the
// attachment is linked to, in ID order.
func (s *SqliteWebChatStore) ListMessageIDsForAttachment(ctx context.Context, attachmentID string, limit int) ([]string, error) {
	const query = `
SELECT message_id FROM webchat_message_attachment
WHERE attachment_id = ?
ORDER BY message_id
LIMIT ?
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
func (s *SqliteWebChatStore) GetAttachmentsByMessage(ctx context.Context, messageID string) ([]AttachmentMeta, error) {
	const query = `
SELECT a.id, a.project_id, a.filename, a.mime_type, a.size, a.uploaded_by, a.created_at
FROM webchat_attachment a
JOIN webchat_message_attachment ma ON ma.attachment_id = a.id
WHERE ma.message_id = ?
`
	rows, err := s.db.QueryContext(ctx, query, messageID)
	if err != nil {
		return nil, fmt.Errorf("webchat store: get message attachments: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var result []AttachmentMeta
	for rows.Next() {
		var meta AttachmentMeta
		var createdAt string
		if err := rows.Scan(&meta.ID, &meta.ProjectID, &meta.Filename, &meta.MimeType,
			&meta.Size, &meta.UploadedBy, &createdAt); err != nil {
			return nil, fmt.Errorf("webchat store: scan attachment: %w", err)
		}
		meta.CreatedAt = parseSQLiteTime(createdAt)
		result = append(result, meta)
	}
	return result, rows.Err()
}

// GetAttachmentsByMessages returns attachments for multiple messages in a
// single IN (...) query, keyed by message ID. This replaces per-message
// loops in the history endpoint to avoid N+1 queries.
func (s *SqliteWebChatStore) GetAttachmentsByMessages(ctx context.Context, messageIDs []string) (map[string][]AttachmentMeta, error) {
	if len(messageIDs) == 0 {
		return nil, nil
	}

	placeholders := make([]string, len(messageIDs))
	args := make([]interface{}, len(messageIDs))
	for i, id := range messageIDs {
		placeholders[i] = "?"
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
		var createdAt string
		if err := rows.Scan(&messageID, &meta.ID, &meta.ProjectID, &meta.Filename, &meta.MimeType,
			&meta.Size, &meta.UploadedBy, &createdAt); err != nil {
			return nil, fmt.Errorf("webchat store: scan attachment: %w", err)
		}
		meta.CreatedAt = parseSQLiteTime(createdAt)
		result[messageID] = append(result[messageID], meta)
	}
	return result, rows.Err()
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// parseSQLiteTime parses a timestamp read from a webchat_* TEXT column (or
// scanned as text from an ent column) and returns it in UTC, or the zero time
// when s is empty or unparseable. Current writers store RFC3339Nano in UTC;
// storedtime.Parse covers the legacy layouts, including the Go time.Time.String()
// text the driver wrote for a bound time.Time.
func parseSQLiteTime(s string) time.Time {
	parsed, err := storedtime.Parse(s)
	if err != nil {
		return time.Time{}
	}
	return parsed
}

// NullableString returns nil for empty strings, suitable for nullable TEXT columns.
func NullableString(s string) interface{} {
	if s == "" {
		return nil
	}
	return s
}

// GenerateSnippet extracts a snippet around the first case-insensitive match
// of query in content, with approximately contextLen characters of context.
// The match is wrapped in <mark> tags for client-side highlighting.
func GenerateSnippet(content, query string, contextLen int) string {
	if query == "" || content == "" {
		return truncateSnippet(content, contextLen)
	}

	contentRunes := []rune(content)
	queryRunes := []rune(strings.ToLower(query))
	lowerRunes := []rune(strings.ToLower(content))

	// Find the first match position (rune-based).
	matchStart := -1
	for i := 0; i <= len(lowerRunes)-len(queryRunes); i++ {
		found := true
		for j := 0; j < len(queryRunes); j++ {
			if lowerRunes[i+j] != queryRunes[j] {
				found = false
				break
			}
		}
		if found {
			matchStart = i
			break
		}
	}

	if matchStart < 0 {
		return truncateSnippet(content, contextLen)
	}

	matchEnd := matchStart + len(queryRunes)

	// Calculate window around the match.
	halfCtx := contextLen / 2
	start := matchStart - halfCtx
	if start < 0 {
		start = 0
	}
	end := matchEnd + halfCtx
	if end > len(contentRunes) {
		end = len(contentRunes)
	}

	// Build snippet with <mark> tags.
	var sb strings.Builder
	if start > 0 {
		sb.WriteString("...")
	}
	sb.WriteString(string(contentRunes[start:matchStart]))
	sb.WriteString("<mark>")
	sb.WriteString(string(contentRunes[matchStart:matchEnd]))
	sb.WriteString("</mark>")
	sb.WriteString(string(contentRunes[matchEnd:end]))
	if end < len(contentRunes) {
		sb.WriteString("...")
	}

	return sb.String()
}

// ---------------------------------------------------------------------------
// Phase-3: message extension methods (SQLite)
// ---------------------------------------------------------------------------

// SetMessageReplyTo upserts the reply_to_id for a message.
func (s *SqliteWebChatStore) SetMessageReplyTo(ctx context.Context, messageID, replyToID string) error {
	const query = `
INSERT INTO webchat_message_ext (message_id, reply_to_id)
VALUES (?, ?)
ON CONFLICT (message_id)
DO UPDATE SET reply_to_id = excluded.reply_to_id
`
	_, err := s.db.ExecContext(ctx, query, messageID, replyToID)
	if err != nil {
		return fmt.Errorf("webchat store: set message reply_to: %w", err)
	}
	return nil
}

// GetMessageExt returns the extension row for a single message.
func (s *SqliteWebChatStore) GetMessageExt(ctx context.Context, messageID string) (*WebChatMessageExt, error) {
	const query = `SELECT message_id, reply_to_id, edited_at, deleted_at FROM webchat_message_ext WHERE message_id = ?`
	var ext WebChatMessageExt
	var replyToID, editedAt, deletedAt sql.NullString
	err := s.db.QueryRowContext(ctx, query, messageID).Scan(&ext.MessageID, &replyToID, &editedAt, &deletedAt)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, fmt.Errorf("webchat store: get message ext: %w", err)
	}
	ext.ReplyToID = replyToID.String
	if editedAt.Valid {
		t := parseSQLiteTime(editedAt.String)
		ext.EditedAt = &t
	}
	if deletedAt.Valid {
		t := parseSQLiteTime(deletedAt.String)
		ext.DeletedAt = &t
	}
	return &ext, nil
}

// GetMessageExts returns extension rows for multiple messages in a single query.
func (s *SqliteWebChatStore) GetMessageExts(ctx context.Context, messageIDs []string) (map[string]*WebChatMessageExt, error) {
	if len(messageIDs) == 0 {
		return nil, nil
	}
	placeholders := make([]string, len(messageIDs))
	args := make([]interface{}, len(messageIDs))
	for i, id := range messageIDs {
		placeholders[i] = "?"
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
		var replyToID, editedAt, deletedAt sql.NullString
		if err := rows.Scan(&ext.MessageID, &replyToID, &editedAt, &deletedAt); err != nil {
			return nil, fmt.Errorf("webchat store: scan message ext: %w", err)
		}
		ext.ReplyToID = replyToID.String
		if editedAt.Valid {
			t := parseSQLiteTime(editedAt.String)
			ext.EditedAt = &t
		}
		if deletedAt.Valid {
			t := parseSQLiteTime(deletedAt.String)
			ext.DeletedAt = &t
		}
		result[ext.MessageID] = &ext
	}
	return result, rows.Err()
}

// SetMessageEdited marks a message as edited at the given time.
func (s *SqliteWebChatStore) SetMessageEdited(ctx context.Context, messageID string, editedAt time.Time) error {
	const query = `
INSERT INTO webchat_message_ext (message_id, edited_at)
VALUES (?, ?)
ON CONFLICT (message_id)
DO UPDATE SET edited_at = excluded.edited_at
`
	_, err := s.db.ExecContext(ctx, query, messageID, editedAt.UTC().Format(time.RFC3339Nano))
	if err != nil {
		return fmt.Errorf("webchat store: set message edited: %w", err)
	}
	return nil
}

// SetMessageDeleted marks a message as soft-deleted at the given time,
// removing its mentions and stars in the same transaction
// (markMessageDeletedTx).
func (s *SqliteWebChatStore) SetMessageDeleted(ctx context.Context, messageID string, deletedAt time.Time) error {
	_, _, err := s.markMessageDeletedTx(ctx, messageID, deletedAt)
	return err
}

// UpdateMessageContent updates the content (msg column) of a message in the
// Ent messages table using raw SQL. This bypasses the Ent ORM intentionally
// because the webchat layer must not import the ent package.
func (s *SqliteWebChatStore) UpdateMessageContent(ctx context.Context, messageID, content string) error {
	const query = `UPDATE messages SET msg = ? WHERE id = ?`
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
// DM-to-Space Promotion methods (SQLite)
// ---------------------------------------------------------------------------

// UpdateThreadID re-keys all messages from oldThreadID to newThreadID.
func (s *SqliteWebChatStore) UpdateThreadID(ctx context.Context, oldThreadID, newThreadID string) (int, error) {
	const query = `UPDATE messages SET thread_id = ? WHERE thread_id = ?`
	res, err := s.db.ExecContext(ctx, query, newThreadID, oldThreadID)
	if err != nil {
		return 0, fmt.Errorf("webchat store: update thread_id: %w", err)
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// DeleteTopicOptions configures DeleteTopicWithOptions.
type DeleteTopicOptions struct {
	// ArchivedAware enables the last-active-thread rule (archived threads do
	// not count as active). Enabled when hub.conversation_lifecycle is on.
	ArchivedAware bool
	// InactiveBefore, when non-nil, requires the target's last_activity_at to
	// be strictly before *InactiveBefore (used by bulk delete).
	InactiveBefore *time.Time
}

// ErrLastThread is returned when deleting or archiving a topic would leave the
// project with zero active threads. The error text retains "last thread" for
// compatibility with callers checking that phrase.
var ErrLastThread = errors.New("webchat store: last thread: cannot delete or archive the last active thread")

// ErrConversationNotLinked is returned when a lifecycle action requires a
// linked conversation row but the topic has no conversation_id.
var ErrConversationNotLinked = errors.New("webchat store: topic is not linked to a conversation")

// ErrLifecycleSkipped is returned by predicated lifecycle store writes (such as
// SoftDeleteDM with a non-nil inactiveBefore) when no live conversation matched
// the predicate (for example, it became active concurrently).
var ErrLifecycleSkipped = errors.New("webchat store: conversation did not match lifecycle predicate")

// parseSQLiteTimestamp parses a timestamp value scanned from an Ent or webchat
// SQLite column (which may be a time.Time or an RFC3339/SQLite timestamp string).
func parseSQLiteTimestamp(v any) (time.Time, bool) {
	switch t := v.(type) {
	case time.Time:
		return t.UTC(), !t.IsZero()
	case string:
		for _, layout := range []string{
			time.RFC3339Nano,
			time.RFC3339,
			"2006-01-02 15:04:05.999999999-07:00",
			"2006-01-02 15:04:05.999999999Z07:00",
			"2006-01-02 15:04:05.999999999+00:00",
			"2006-01-02 15:04:05-07:00",
			"2006-01-02 15:04:05",
		} {
			if parsed, err := time.Parse(layout, t); err == nil {
				return parsed.UTC(), true
			}
		}
	case []byte:
		return parseSQLiteTimestamp(string(t))
	}
	return time.Time{}, false
}

// SoftDeleteDM atomically soft-deletes a native DM's live conversation row,
// removes its thread-group membership, and clears its webchat_dm,
// webchat_read_state, and webchat_mention rows.
func (s *SqliteWebChatStore) SoftDeleteDM(ctx context.Context, dmKey, expectConvID string, inactiveBefore *time.Time) (string, error) {
	// Check for optional Ent tables BEFORE starting the transaction to avoid
	// ambient pool access inside the tx (INVARIANT U-TX-1).
	hasConv := s.hasConversationsTable()
	hasTGM := s.hasTable("thread_group_members")

	tx, err := txdiag.BeginTx(ctx, s.db, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		return "", fmt.Errorf("webchat store: soft-delete DM begin tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	var convID string
	if hasConv {
		var id string
		var rawLastActivity any
		var err error
		if expectConvID != "" {
			err = tx.QueryRowContext(ctx,
				`SELECT id, last_activity_at FROM conversations
				  WHERE id = ? AND surface = 'native' AND external_ref = ? AND deleted_at IS NULL
				  LIMIT 1`,
				expectConvID, dmKey).Scan(&id, &rawLastActivity)
		} else {
			err = tx.QueryRowContext(ctx,
				`SELECT id, last_activity_at FROM conversations
				  WHERE surface = 'native' AND external_ref = ? AND deleted_at IS NULL
				  LIMIT 1`,
				dmKey).Scan(&id, &rawLastActivity)
		}
		switch {
		case err == nil:
			if inactiveBefore != nil {
				lastActivity, ok := parseSQLiteTimestamp(rawLastActivity)
				if !ok || !lastActivity.Before(*inactiveBefore) {
					return "", ErrLifecycleSkipped
				}
			}
			now := time.Now().UTC().Truncate(time.Microsecond)
			res, err := tx.ExecContext(ctx,
				`UPDATE conversations SET deleted_at = ? WHERE id = ? AND deleted_at IS NULL`,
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
			`DELETE FROM thread_group_members WHERE conversation_id = ?`, convID); err != nil {
			return "", fmt.Errorf("webchat store: soft-delete DM thread group members: %w", err)
		}
	}

	if _, err := tx.ExecContext(ctx,
		`DELETE FROM webchat_dm WHERE conversation_key = ?`, dmKey); err != nil {
		return "", fmt.Errorf("webchat store: soft-delete DM registry: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM webchat_read_state WHERE conversation_key = ?`, dmKey); err != nil {
		return "", fmt.Errorf("webchat store: soft-delete DM read state: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM webchat_mention WHERE conversation_key = ?`, dmKey); err != nil {
		return "", fmt.Errorf("webchat store: soft-delete DM mentions: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return "", fmt.Errorf("webchat store: soft-delete DM commit: %w", err)
	}
	return convID, nil
}

// MigrateReadState re-keys all webchat_read_state rows from oldKey to newKey.
func (s *SqliteWebChatStore) MigrateReadState(ctx context.Context, oldKey, newKey string) error {
	const query = `UPDATE webchat_read_state SET conversation_key = ? WHERE conversation_key = ?`
	_, err := s.db.ExecContext(ctx, query, newKey, oldKey)
	if err != nil {
		return fmt.Errorf("webchat store: migrate read state: %w", err)
	}
	return nil
}

// PromoteDM atomically promotes a DM conversation into a space thread.
// When ConversationID is set on topic, a linked conversations row is also created.
func (s *SqliteWebChatStore) PromoteDM(ctx context.Context, topic WebChatTopic, keys PromoteKeys) (*WebChatTopic, error) {
	dmKey := keys.DMKey
	directConvID := keys.DirectConversationID
	// Check for conversations table BEFORE starting the transaction to avoid
	// ambient pool access inside the tx (which deadlocks at MaxOpenConns=1).
	// INVARIANT U-TX-1.
	hasConv := s.hasConversationsTable()
	hasMsgSeq := s.hasTableColumn("messages", "conversation_seq")
	hasConvLastSeq := hasConv && s.hasTableColumn("conversations", "last_message_seq")

	// DEF-96 / DEF-89 pattern: when no ConversationID is provided and the
	// conversations table exists, generate one so the conversation is created
	// atomically with the topic. Mirrors CreateTopic at webchannel_store.go:695-698.
	if topic.ConversationID == "" && hasConv {
		topic.ConversationID = uuid.New().String()
	}
	writeConv := topic.ConversationID != "" && hasConv

	// DEF-157: derive the canonical external_ref for the promoted topic's
	// conversation before BeginTx — U-TX-1.
	extRef, err := messaging.ThreadConversationExternalRef(topic.ProjectID, topic.ID)
	if err != nil {
		return nil, fmt.Errorf("webchat store: derive conversation key for promoted topic %s: %w", topic.ID, err)
	}
	tx, err := txdiag.BeginTx(ctx, s.db, nil)
	if err != nil {
		return nil, fmt.Errorf("webchat store: begin promote tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	// Step 1: Create topic
	isGeneral := 0
	if topic.IsGeneral {
		isGeneral = 1
	}
	_, err = tx.ExecContext(ctx,
		`INSERT INTO webchat_topic (id, project_id, name, is_general, default_agent,
		 conversation_id, created_by, created_at, last_activity_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		topic.ID, topic.ProjectID, topic.Name, isGeneral,
		NullableString(topic.DefaultAgent), NullableString(topic.ConversationID),
		topic.CreatedBy,
		topic.CreatedAt.UTC().Format(time.RFC3339Nano),
		topic.LastActivityAt.UTC().Format(time.RFC3339Nano))
	if err != nil {
		return nil, fmt.Errorf("webchat store: create topic in promote: %w", err)
	}

	// Step 1b: Create linked conversation if ConversationID is set
	// and the conversations table exists (checked before tx).
	if writeConv {
		// DEF-36: group conversations do NOT populate the participant listing index.
		// Group conversation participants are derived from project membership, not
		// from an explicit participant table. The participant table is a listing
		// index, NEVER the access authority (design doc §2.4.2.1).
		//
		// Review round 1 finding #4: this INSERT must also seed
		// default_agent_id from topic.DefaultAgentID (NULL when empty), the
		// same as CreateTopic's mint branch — otherwise a promoted DM starts
		// with its topic default set and its conversation default NULL,
		// which is exactly the F1 drift this PR exists to eliminate.
		// conversations is an ent table: bind a time.Time, not RFC3339 text.
		createdAt := topic.CreatedAt.UTC()
		_, err = tx.ExecContext(ctx,
			`INSERT INTO conversations (id, project_id, kind, surface, external_ref, parent_ref, display_name, default_agent_id, drift_state, last_activity_at, created_at)
			 VALUES (?, ?, 'group', 'native', ?, '', ?, ?, 'active', ?, ?)`,
			topic.ConversationID, topic.ProjectID, extRef, topic.Name, NullableString(topic.DefaultAgentID), createdAt, createdAt)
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
	// The ? <> '' guard on arm 1 prevents an empty directConvID from matching
	// every unstamped message on the hub (design §3.1 C2).
	//
	// C2a guard: if topic.ConversationID is empty (hasConversationsTable()
	// returned false), set only thread_id to avoid blanking conversation_id
	// on moved rows (design §3.1 C2a).
	var res sql.Result
	if topic.ConversationID != "" {
		if hasMsgSeq {
			// Clear conversation_seq while moving rows so merged arms never
			// carry duplicate or stale sequences, then immediately re-allocate
			// contiguous seqs in (created, id) order and update
			// conversations.last_message_seq in the same tx (ptone/scion#8136).
			res, err = tx.ExecContext(ctx,
				`UPDATE messages SET thread_id = ?, conversation_id = ?, conversation_seq = NULL
				 WHERE (? <> '' AND conversation_id = ?)
				    OR thread_id = ?`,
				topic.ID, topic.ConversationID,
				directConvID, directConvID,
				dmKey)
			if err != nil {
				return nil, fmt.Errorf("webchat store: re-key messages in promote: %w", err)
			}
			if hasConvLastSeq {
				if _, err = entadapter.BackfillConversationSeqInTx(ctx, tx, false, "messages", "conversations", topic.ConversationID); err != nil {
					return nil, fmt.Errorf("webchat store: re-sequence promoted messages: %w", err)
				}
			}
		} else {
			res, err = tx.ExecContext(ctx,
				`UPDATE messages SET thread_id = ?, conversation_id = ?
				 WHERE (? <> '' AND conversation_id = ?)
				    OR thread_id = ?`,
				topic.ID, topic.ConversationID,
				directConvID, directConvID,
				dmKey)
		}
	} else {
		res, err = tx.ExecContext(ctx,
			`UPDATE messages SET thread_id = ?
			 WHERE (? <> '' AND conversation_id = ?)
			    OR thread_id = ?`,
			topic.ID,
			directConvID, directConvID,
			dmKey)
	}
	if err != nil {
		return nil, fmt.Errorf("webchat store: re-key messages in promote: %w", err)
	}

	// Step 2b: Stars follow the messages actually moved (both arms above):
	// the new topic is the only conversation with thread_id = topic.ID, so
	// this join selects exactly the re-keyed rows. Owner, message and save
	// time stay; access is checked again on every read.
	if _, err = tx.ExecContext(ctx,
		`UPDATE webchat_message_star SET conversation_key = ?, project_id = ?
		 WHERE message_id IN (SELECT id FROM messages WHERE thread_id = ?)`,
		topic.ID, NullableString(topic.ProjectID), topic.ID); err != nil {
		return nil, fmt.Errorf("webchat store: move stars in promote: %w", err)
	}

	// Step 2c: Reactions follow the messages actually moved in the same
	// transaction so denormalized conversation_key, conversation_id, and
	// project_id stay aligned with the promoted topic.
	if _, err = tx.ExecContext(ctx,
		`UPDATE webchat_message_reaction
		 SET conversation_key = ?,
		     conversation_id = CASE WHEN ? <> '' THEN ? ELSE conversation_id END,
		     project_id = ?
		 WHERE message_id IN (SELECT id FROM messages WHERE thread_id = ?)`,
		topic.ID, topic.ConversationID, topic.ConversationID, NullableString(topic.ProjectID), topic.ID); err != nil {
		return nil, fmt.Errorf("webchat store: move reactions in promote: %w", err)
	}

	// Step 3: Migrate read state
	_, err = tx.ExecContext(ctx,
		`UPDATE webchat_read_state SET conversation_key = ? WHERE conversation_key = ?`,
		topic.ID, dmKey)
	if err != nil {
		return nil, fmt.Errorf("webchat store: migrate read state in promote: %w", err)
	}

	// Step 4: Delete DM registry
	_, err = tx.ExecContext(ctx,
		`DELETE FROM webchat_dm WHERE conversation_key = ?`,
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
func (s *SqliteWebChatStore) CountPendingMessages(ctx context.Context, conversationID string) (int, error) {
	if conversationID == "" {
		return 0, nil
	}
	var count int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM messages WHERE conversation_id = ? AND dispatch_state = 'pending'`,
		strings.ToLower(conversationID)).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("webchat store: count pending messages: %w", err)
	}
	return count, nil
}

// CountMessages returns the number of messages for the given conversation_id.
func (s *SqliteWebChatStore) CountMessages(ctx context.Context, conversationID string) (int, error) {
	if conversationID == "" {
		return 0, nil
	}
	var count int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM messages WHERE conversation_id = ?`,
		strings.ToLower(conversationID)).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("webchat store: count messages: %w", err)
	}
	return count, nil
}

// tableExists reports whether the named table exists. A failed check is
// returned as an error, not reported as "absent", so callers that record
// work as done when the table is absent do not do so on a query failure.
func (s *SqliteWebChatStore) tableExists(ctx context.Context, table string) (bool, error) {
	var count int
	err := s.db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name = ?", table).Scan(&count)
	if err != nil {
		return false, fmt.Errorf("webchat store: check table %s exists: %w", table, err)
	}
	return count > 0, nil
}

// addThreadIDIndex creates an index on messages.thread_id for query performance.
func (s *SqliteWebChatStore) addThreadIDIndex() error {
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

	_, err = s.db.Exec(`CREATE INDEX IF NOT EXISTS idx_messages_thread_id ON messages (thread_id)`)
	if err != nil {
		return fmt.Errorf("create thread_id index: %w", err)
	}
	return s.markMigrationCompleted("thread_id_index")
}

// truncateSnippet truncates content to maxLen runes for display.
func truncateSnippet(s string, maxLen int) string {
	runes := []rune(s)
	if len(runes) <= maxLen {
		return s
	}
	return string(runes[:maxLen]) + "..."
}

// RecordMentions stores one mention row per user for messageID.
func (s *SqliteWebChatStore) RecordMentions(ctx context.Context, conversationKey, messageID string, userIDs []string) error {
	if conversationKey == "" || messageID == "" || len(userIDs) == 0 {
		return nil
	}
	const query = `
INSERT INTO webchat_mention (user_id, conversation_key, message_id)
VALUES (?, ?, ?)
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
func (s *SqliteWebChatStore) UnreadMentionKeys(ctx context.Context, userID string, conversationKeys []string) (map[string]bool, error) {
	out := make(map[string]bool)
	if userID == "" || len(conversationKeys) == 0 {
		return out, nil
	}
	placeholders := make([]string, len(conversationKeys))
	args := make([]interface{}, 0, len(conversationKeys)+1)
	args = append(args, userID)
	for i, key := range conversationKeys {
		placeholders[i] = "?"
		args = append(args, key)
	}
	// The watermark row and message are joined on the caller's own user_id,
	// so another user's read state can never satisfy the comparison.
	query := fmt.Sprintf(`
SELECT DISTINCT wm.conversation_key
  FROM webchat_mention wm
  JOIN messages m ON m.id = wm.message_id
  LEFT JOIN webchat_read_state rs
         ON rs.user_id = wm.user_id AND rs.conversation_key = wm.conversation_key
  LEFT JOIN messages lr ON lr.id = rs.last_read_message_id
 WHERE wm.user_id = ? AND wm.conversation_key IN (%s)
   AND (lr.id IS NULL OR m.created > lr.created
        OR (m.created = lr.created AND m.id > lr.id))
`, strings.Join(placeholders, ","))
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

// AttachmentMeta holds metadata about a stored attachment.
type AttachmentMeta struct {
	ID         string    `json:"id"`
	ProjectID  string    `json:"projectId"`
	Filename   string    `json:"name"`
	MimeType   string    `json:"mime"`
	Size       int64     `json:"size"`
	UploadedBy string    `json:"uploadedBy"`
	CreatedAt  time.Time `json:"createdAt"`
}
