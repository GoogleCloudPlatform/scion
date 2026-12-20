package discord

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/integration/lockloop"

	_ "modernc.org/sqlite"
)

// AdvisoryLockHandle is an alias for the shared lockloop type.
type AdvisoryLockHandle = lockloop.AdvisoryLockHandle

// NewAdvisoryLockHandle constructs an AdvisoryLockHandle (delegates to lockloop).
var NewAdvisoryLockHandle = lockloop.NewAdvisoryLockHandle

// Store defines the persistence interface for the Discord broker plugin.
type Store interface {
	// Channel links (Discord channel <-> Scion project)
	CreateChannelLink(ctx context.Context, link *ChannelLink) error
	GetChannelLink(ctx context.Context, channelID string) (*ChannelLink, error)
	GetChannelLinksForProject(ctx context.Context, projectID string) ([]*ChannelLink, error)
	GetAllChannelLinks(ctx context.Context) ([]*ChannelLink, error)
	UpdateChannelLink(ctx context.Context, link *ChannelLink) error
	DeactivateLinksForGuild(ctx context.Context, guildID string) error
	UpdateGuildName(ctx context.Context, guildID, name string) error
	DeleteChannelLink(ctx context.Context, channelID string) error

	// Thread defaults — per-thread agent overrides
	GetThreadDefault(ctx context.Context, channelID, threadID string) (string, error)
	GetAllThreadDefaults(ctx context.Context) ([]*ThreadDefault, error)
	SetThreadDefault(ctx context.Context, channelID, threadID, agentSlug string) error
	DeleteThreadDefault(ctx context.Context, channelID, threadID string) error
	DeleteThreadDefaultsForChannel(ctx context.Context, channelID string) error

	// User mappings (Discord user <-> Scion identity)
	CreateUserMapping(ctx context.Context, mapping *DiscordUserMapping) error
	GetUserMapping(ctx context.Context, discordUserID string) (*DiscordUserMapping, error)
	GetUserMappingByEmail(ctx context.Context, email string) (*DiscordUserMapping, error)
	GetUserMappingByScionUserID(ctx context.Context, userID string) (*DiscordUserMapping, error)
	GetAllUserMappings(ctx context.Context) ([]*DiscordUserMapping, error)
	DeleteUserMapping(ctx context.Context, discordUserID string) error

	// Conversation context
	SetConversationContext(ctx context.Context, cc *ConversationContext) error
	GetConversationContext(ctx context.Context, discordUserID, projectID, agentSlug string) (*ConversationContext, error)
	GetLatestConversationContext(ctx context.Context, discordUserID, projectID string) (*ConversationContext, error)
	GetAllConversationContexts(ctx context.Context) ([]*ConversationContext, error)

	// Agent cache
	// ProjectAgents cache, per user and project. Entries older than
	// agentCacheRetention are never returned and are evicted on save.
	SetProjectAgents(ctx context.Context, pa *ProjectAgents) error
	GetProjectAgents(ctx context.Context, user, projectID string) (*ProjectAgents, error)

	// Pending ask-user requests
	CreatePendingAskUser(ctx context.Context, req *PendingAskUser) error
	GetPendingAskUser(ctx context.Context, requestID string) (*PendingAskUser, error)
	MarkAskUserResponded(ctx context.Context, requestID string) error
	DeleteExpiredAskUsers(ctx context.Context) (int, error)

	// Callback lookup
	CreateCallbackLookup(ctx context.Context, lookup *CallbackLookup) error
	GetCallbackLookup(ctx context.Context, shortID string) (*CallbackLookup, error)
	DeleteExpiredCallbacks(ctx context.Context) (int, error)

	// Notification preferences
	SetNotificationPref(ctx context.Context, pref *NotificationPref) error
	GetNotificationPrefs(ctx context.Context, discordUserID, projectID string) ([]*NotificationPref, error)
	GetAllNotificationPrefs(ctx context.Context) ([]*NotificationPref, error)

	// Advisory locks (HA singleton coordination).
	// On Postgres, acquires a session-scoped lock on a dedicated connection.
	// The returned handle MUST be Released when the lock is no longer needed.
	TryAdvisoryLock(ctx context.Context, key int64) (acquired bool, handle *AdvisoryLockHandle, err error)

	// Lifecycle
	Close() error
}

// ChannelLink represents a Discord channel linked to a Scion project.
type ChannelLink struct {
	ChannelID        string
	GuildID          string
	GuildName        string // populated at link time, refreshed on GuildCreate
	ProjectID        string
	ProjectSlug      string
	DefaultAgent     string
	LinkedBy         string // Discord user ID who ran /setup
	LinkedAt         time.Time
	Active           bool
	ShowAgentToAgent bool
	ShowStateChanges bool
	NotifyInGroup    bool
	ChatOnly         bool
}

// ThreadDefault represents a per-thread default agent override.
type ThreadDefault struct {
	ChannelID string
	ThreadID  string
	AgentSlug string
}

// DiscordUserMapping links a Discord user to a Scion user identity.
type DiscordUserMapping struct {
	DiscordUserID   string
	DiscordUsername string
	ScionUserID     string
	ScionEmail      string
	LinkedAt        time.Time
}

// ConversationContext tracks the last chat context for a user+project+agent tuple.
type ConversationContext struct {
	DiscordUserID string
	ProjectID     string
	AgentSlug     string
	LastChannelID string
	LastMessageAt time.Time
}

// agentCacheRetention bounds how long a cached agent list is kept: older
// entries are never returned and are evicted when any list is saved. It
// must stay at least three times the agent-cache TTL (agent_cache_ttl,
// clamped to maxAgentCacheTTL), so a fresh entry is never dropped before its
// TTL and a stale one can still cover a hub outage for a while.
const agentCacheRetention = time.Hour

// maxAgentCacheTTL is the longest accepted agent_cache_ttl; longer values
// are clamped (see agentCacheRetention).
const maxAgentCacheTTL = agentCacheRetention / 3

// ProjectAgents caches the list of agents of a project as fetched by one
// linked user.
type ProjectAgents struct {
	// User is the linked-user principal the list was fetched as. A cached
	// list is only ever served to that user.
	User        string
	ProjectID   string
	AgentSlugs  []string
	RefreshedAt time.Time
}

// PendingAskUser represents an ask-user callback awaiting a Discord user response.
type PendingAskUser struct {
	RequestID          string
	MessageID          string // Discord message snowflake
	ChannelID          string
	AgentSlug          string
	ProjectID          string
	Choices            []string
	ExpiresAt          time.Time
	Responded          bool
	IsDM               bool
	RecipientDiscordID string
}

// CallbackLookup maps a short callback ID to its full data payload.
type CallbackLookup struct {
	ShortID   string
	FullData  string
	ExpiresAt time.Time
}

// NotificationPref stores per-user, per-agent notification subscription state.
type NotificationPref struct {
	DiscordUserID string
	ProjectID     string
	AgentSlug     string
	Enabled       bool
	UpdatedAt     time.Time
}

// sqliteStore implements Store using SQLite via modernc.org/sqlite.
type sqliteStore struct {
	db *sql.DB
}

// NewSQLiteStore opens (or creates) a SQLite database at dbPath and
// initialises the schema. The returned Store must be closed when no
// longer needed.
func NewSQLiteStore(dbPath string) (Store, error) {
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, fmt.Errorf("open sqlite database: %w", err)
	}

	// Enable WAL mode for concurrent read performance.
	if _, err := db.Exec("PRAGMA journal_mode=WAL"); err != nil {
		db.Close()
		return nil, fmt.Errorf("set WAL mode: %w", err)
	}

	// Set busy timeout to avoid SQLITE_BUSY errors under contention.
	if _, err := db.Exec("PRAGMA busy_timeout=5000"); err != nil {
		db.Close()
		return nil, fmt.Errorf("set busy timeout: %w", err)
	}

	s := &sqliteStore{db: db}
	if err := s.createSchema(); err != nil {
		db.Close()
		return nil, fmt.Errorf("create schema: %w", err)
	}
	return s, nil
}

// NewSQLiteStoreReadOnly opens an existing SQLite database in strict read-only
// mode without running schema DDL or changing the journal mode. It is intended
// for migrating data out of a SQLite file without modifying it.
func NewSQLiteStoreReadOnly(dbPath string) (Store, error) {
	dsn, err := sqliteReadOnlyDSN(dbPath)
	if err != nil {
		return nil, err
	}

	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite database read-only: %w", err)
	}
	db.SetMaxOpenConns(1)

	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("open sqlite database read-only: %w", err)
	}

	var queryOnly int
	if err := db.QueryRow("PRAGMA query_only").Scan(&queryOnly); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("verify sqlite query_only pragma: %w", err)
	}
	if queryOnly != 1 {
		_ = db.Close()
		return nil, fmt.Errorf("verify sqlite query_only pragma: got %d, want 1", queryOnly)
	}

	return &sqliteStore{db: db}, nil
}

// sqliteReadOnlyDSN normalizes a bare file path, sqlite:// URL, or file: URI
// into a modernc.org/sqlite read-only URI with mode=ro and query_only(1).
func sqliteReadOnlyDSN(dbPath string) (string, error) {
	p := strings.TrimSpace(dbPath)
	if p == "" {
		return "", errors.New("sqlite database path is required")
	}

	p = strings.TrimPrefix(p, "sqlite://")

	var filePath string
	var query url.Values
	if strings.HasPrefix(p, "file:") {
		rest := strings.TrimPrefix(p, "file:")
		if idx := strings.IndexByte(rest, '?'); idx >= 0 {
			filePath = rest[:idx]
			var err error
			query, err = url.ParseQuery(rest[idx+1:])
			if err != nil {
				return "", fmt.Errorf("parse sqlite uri query: %w", err)
			}
		} else {
			filePath = rest
			query = url.Values{}
		}
	} else {
		filePath = p
		query = url.Values{}
	}

	if filePath == "" {
		return "", errors.New("sqlite database path is required")
	}
	if filePath != ":memory:" {
		info, err := os.Stat(filePath)
		if err != nil {
			return "", fmt.Errorf("stat sqlite database %q: %w", filePath, err)
		}
		if info.IsDir() {
			return "", fmt.Errorf("sqlite database path %q is a directory", filePath)
		}
	}

	query.Set("mode", "ro")
	hasQueryOnly := false
	for _, v := range query["_pragma"] {
		if strings.EqualFold(v, "query_only(1)") || strings.EqualFold(v, "query_only(on)") {
			hasQueryOnly = true
			break
		}
	}
	if !hasQueryOnly {
		query.Add("_pragma", "query_only(1)")
	}

	escapedPath := strings.NewReplacer("?", "%3F", "#", "%23").Replace(filePath)
	return "file:" + escapedPath + "?" + query.Encode(), nil
}

func (s *sqliteStore) createSchema() error {
	const ddl = `
CREATE TABLE IF NOT EXISTS channel_links (
	channel_id TEXT PRIMARY KEY,
	guild_id TEXT NOT NULL,
	project_id TEXT NOT NULL,
	project_slug TEXT NOT NULL DEFAULT '',
	default_agent TEXT NOT NULL DEFAULT '',
	linked_by TEXT NOT NULL DEFAULT '',
	linked_at TEXT NOT NULL,
	active INTEGER NOT NULL DEFAULT 1,
	show_agent_to_agent INTEGER NOT NULL DEFAULT 0,
	show_state_changes INTEGER NOT NULL DEFAULT 0,
	notify_in_group INTEGER NOT NULL DEFAULT 1,
	chat_only INTEGER NOT NULL DEFAULT 0
);

CREATE INDEX IF NOT EXISTS idx_channel_links_project ON channel_links(project_id);
CREATE INDEX IF NOT EXISTS idx_channel_links_guild ON channel_links(guild_id);

CREATE TABLE IF NOT EXISTS user_mappings (
	discord_user_id TEXT PRIMARY KEY,
	discord_username TEXT NOT NULL DEFAULT '',
	scion_user_id TEXT NOT NULL DEFAULT '',
	scion_email TEXT NOT NULL DEFAULT '',
	linked_at TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_user_mappings_email ON user_mappings(scion_email);
CREATE INDEX IF NOT EXISTS idx_user_mappings_scion_id ON user_mappings(scion_user_id);

CREATE TABLE IF NOT EXISTS conversation_context (
	discord_user_id TEXT NOT NULL,
	project_id TEXT NOT NULL,
	agent_slug TEXT NOT NULL,
	last_channel_id TEXT NOT NULL,
	last_message_at TEXT NOT NULL,
	PRIMARY KEY (discord_user_id, project_id, agent_slug)
);

-- The agent-list cache was keyed by project only; it is now keyed by user
-- and project. The old table only held a cache, so it is dropped.
-- TODO: remove this DROP one release after the per-user cache ships.
DROP TABLE IF EXISTS project_agents;

CREATE TABLE IF NOT EXISTS user_project_agents (
	user_principal TEXT NOT NULL,
	project_id TEXT NOT NULL,
	agent_slugs TEXT NOT NULL DEFAULT '[]',
	refreshed_at TEXT NOT NULL,
	PRIMARY KEY (user_principal, project_id)
);

CREATE INDEX IF NOT EXISTS idx_user_project_agents_refreshed ON user_project_agents(refreshed_at);

CREATE TABLE IF NOT EXISTS pending_ask_users (
	request_id TEXT PRIMARY KEY,
	message_id TEXT NOT NULL,
	channel_id TEXT NOT NULL,
	agent_slug TEXT NOT NULL DEFAULT '',
	project_id TEXT NOT NULL DEFAULT '',
	choices TEXT NOT NULL DEFAULT '[]',
	expires_at TEXT NOT NULL,
	responded INTEGER NOT NULL DEFAULT 0,
	is_dm INTEGER NOT NULL DEFAULT 0,
	recipient_discord_id TEXT NOT NULL DEFAULT ''
);

CREATE TABLE IF NOT EXISTS callback_lookups (
	short_id TEXT PRIMARY KEY,
	full_data TEXT NOT NULL,
	expires_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS notification_prefs (
	discord_user_id TEXT NOT NULL,
	project_id TEXT NOT NULL,
	agent_slug TEXT NOT NULL,
	enabled INTEGER NOT NULL DEFAULT 1,
	updated_at TEXT NOT NULL,
	PRIMARY KEY (discord_user_id, project_id, agent_slug)
);

CREATE TABLE IF NOT EXISTS thread_defaults (
	channel_id TEXT NOT NULL,
	thread_id  TEXT NOT NULL,
	agent_slug TEXT NOT NULL,
	PRIMARY KEY (channel_id, thread_id)
);
`
	_, err := s.db.Exec(ddl)
	if err != nil {
		return err
	}
	s.migrateSchema()
	return nil
}

func (s *sqliteStore) migrateSchema() {
	migrations := []string{
		`ALTER TABLE channel_links ADD COLUMN show_state_changes INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE channel_links ADD COLUMN guild_name TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE pending_ask_users ADD COLUMN is_dm INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE pending_ask_users ADD COLUMN recipient_discord_id TEXT NOT NULL DEFAULT ''`,
	}
	for _, m := range migrations {
		if _, err := s.db.Exec(m); err != nil {
			if !strings.Contains(err.Error(), "duplicate column name") {
				slog.Warn("Failed to run migration", "migration", m, "error", err)
			}
		}
	}
}

// Close closes the underlying database connection.
func (s *sqliteStore) Close() error {
	return s.db.Close()
}

// --- ChannelLink CRUD ---

func (s *sqliteStore) CreateChannelLink(ctx context.Context, link *ChannelLink) error {
	const q = `
INSERT INTO channel_links (channel_id, guild_id, guild_name, project_id, project_slug, default_agent, linked_by, linked_at, active, show_agent_to_agent, show_state_changes, notify_in_group, chat_only)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(channel_id) DO UPDATE SET
	guild_id=excluded.guild_id, guild_name=excluded.guild_name,
	project_id=excluded.project_id, project_slug=excluded.project_slug,
	default_agent=excluded.default_agent, linked_by=excluded.linked_by, linked_at=excluded.linked_at,
	active=excluded.active, show_agent_to_agent=excluded.show_agent_to_agent,
	show_state_changes=excluded.show_state_changes,
	notify_in_group=excluded.notify_in_group, chat_only=excluded.chat_only`
	_, err := s.db.ExecContext(ctx, q,
		link.ChannelID, link.GuildID, link.GuildName, link.ProjectID, link.ProjectSlug,
		link.DefaultAgent, link.LinkedBy, link.LinkedAt.UTC().Format(time.RFC3339),
		boolToInt(link.Active), boolToInt(link.ShowAgentToAgent),
		boolToInt(link.ShowStateChanges),
		boolToInt(link.NotifyInGroup), boolToInt(link.ChatOnly))
	return err
}

func (s *sqliteStore) GetChannelLink(ctx context.Context, channelID string) (*ChannelLink, error) {
	const q = `SELECT channel_id, guild_id, guild_name, project_id, project_slug, default_agent, linked_by, linked_at, active, show_agent_to_agent, show_state_changes, notify_in_group, chat_only FROM channel_links WHERE channel_id = ?`
	row := s.db.QueryRowContext(ctx, q, channelID)
	return scanChannelLink(row)
}

func (s *sqliteStore) GetChannelLinksForProject(ctx context.Context, projectID string) ([]*ChannelLink, error) {
	const q = `SELECT channel_id, guild_id, guild_name, project_id, project_slug, default_agent, linked_by, linked_at, active, show_agent_to_agent, show_state_changes, notify_in_group, chat_only FROM channel_links WHERE project_id = ?`
	rows, err := s.db.QueryContext(ctx, q, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanChannelLinks(rows)
}

func (s *sqliteStore) GetAllChannelLinks(ctx context.Context) ([]*ChannelLink, error) {
	hasGuildName, err := s.hasColumn(ctx, "channel_links", "guild_name")
	if err != nil {
		return nil, err
	}
	hasShowStateChanges, err := s.hasColumn(ctx, "channel_links", "show_state_changes")
	if err != nil {
		return nil, err
	}

	guildNameExpr := "guild_name"
	if !hasGuildName {
		guildNameExpr = "'' AS guild_name"
	}
	showStateExpr := "show_state_changes"
	if !hasShowStateChanges {
		showStateExpr = "0 AS show_state_changes"
	}

	q := fmt.Sprintf(
		`SELECT channel_id, guild_id, %s, project_id, project_slug, default_agent, linked_by, linked_at, active, show_agent_to_agent, %s, notify_in_group, chat_only FROM channel_links`,
		guildNameExpr, showStateExpr,
	)
	rows, err := s.db.QueryContext(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanChannelLinks(rows)
}

func (s *sqliteStore) hasColumn(ctx context.Context, table, column string) (bool, error) {
	// table is always an internal constant.
	rows, err := s.db.QueryContext(ctx, fmt.Sprintf("PRAGMA table_info(%s)", table))
	if err != nil {
		return false, err
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var cid int
		var name, colType string
		var notNull int
		var dfltValue sql.NullString
		var pk int
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dfltValue, &pk); err != nil {
			return false, err
		}
		if name == column {
			return true, nil
		}
	}
	return false, rows.Err()
}

func (s *sqliteStore) UpdateChannelLink(ctx context.Context, link *ChannelLink) error {
	const q = `
UPDATE channel_links SET
	guild_id=?, guild_name=?, project_id=?, project_slug=?, default_agent=?, linked_by=?, linked_at=?,
	active=?, show_agent_to_agent=?, show_state_changes=?,
	notify_in_group=?, chat_only=?
WHERE channel_id=?`
	_, err := s.db.ExecContext(ctx, q,
		link.GuildID, link.GuildName, link.ProjectID, link.ProjectSlug,
		link.DefaultAgent, link.LinkedBy, link.LinkedAt.UTC().Format(time.RFC3339),
		boolToInt(link.Active), boolToInt(link.ShowAgentToAgent),
		boolToInt(link.ShowStateChanges),
		boolToInt(link.NotifyInGroup), boolToInt(link.ChatOnly),
		link.ChannelID)
	return err
}

func (s *sqliteStore) DeactivateLinksForGuild(ctx context.Context, guildID string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE channel_links SET active = 0 WHERE guild_id = ?`, guildID)
	return err
}

func (s *sqliteStore) UpdateGuildName(ctx context.Context, guildID, name string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE channel_links SET guild_name = ? WHERE guild_id = ?`, name, guildID)
	return err
}

func (s *sqliteStore) DeleteChannelLink(ctx context.Context, channelID string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM thread_defaults WHERE channel_id = ?`, channelID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM channel_links WHERE channel_id = ?`, channelID); err != nil {
		return err
	}
	return tx.Commit()
}

// --- Thread defaults ---

func (s *sqliteStore) GetThreadDefault(ctx context.Context, channelID, threadID string) (string, error) {
	const q = `SELECT agent_slug FROM thread_defaults WHERE channel_id = ? AND thread_id = ?`
	var slug string
	err := s.db.QueryRowContext(ctx, q, channelID, threadID).Scan(&slug)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return slug, err
}

func (s *sqliteStore) GetAllThreadDefaults(ctx context.Context) ([]*ThreadDefault, error) {
	const q = `SELECT channel_id, thread_id, agent_slug FROM thread_defaults`
	rows, err := s.db.QueryContext(ctx, q)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var defaults []*ThreadDefault
	for rows.Next() {
		var td ThreadDefault
		if err := rows.Scan(&td.ChannelID, &td.ThreadID, &td.AgentSlug); err != nil {
			return nil, err
		}
		defaults = append(defaults, &td)
	}
	return defaults, rows.Err()
}

func (s *sqliteStore) SetThreadDefault(ctx context.Context, channelID, threadID, agentSlug string) error {
	const q = `INSERT INTO thread_defaults (channel_id, thread_id, agent_slug)
               VALUES (?, ?, ?)
               ON CONFLICT(channel_id, thread_id) DO UPDATE SET agent_slug=excluded.agent_slug`
	_, err := s.db.ExecContext(ctx, q, channelID, threadID, agentSlug)
	return err
}

func (s *sqliteStore) DeleteThreadDefault(ctx context.Context, channelID, threadID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM thread_defaults WHERE channel_id = ? AND thread_id = ?`, channelID, threadID)
	return err
}

func (s *sqliteStore) DeleteThreadDefaultsForChannel(ctx context.Context, channelID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM thread_defaults WHERE channel_id = ?`, channelID)
	return err
}

// --- User mappings ---

func (s *sqliteStore) CreateUserMapping(ctx context.Context, mapping *DiscordUserMapping) error {
	const q = `
INSERT INTO user_mappings (discord_user_id, discord_username, scion_user_id, scion_email, linked_at)
VALUES (?, ?, ?, ?, ?)
ON CONFLICT(discord_user_id) DO UPDATE SET
	discord_username=excluded.discord_username, scion_user_id=excluded.scion_user_id,
	scion_email=excluded.scion_email, linked_at=excluded.linked_at`
	_, err := s.db.ExecContext(ctx, q,
		mapping.DiscordUserID, mapping.DiscordUsername,
		mapping.ScionUserID, mapping.ScionEmail,
		mapping.LinkedAt.UTC().Format(time.RFC3339))
	return err
}

func (s *sqliteStore) GetUserMapping(ctx context.Context, discordUserID string) (*DiscordUserMapping, error) {
	const q = `SELECT discord_user_id, discord_username, scion_user_id, scion_email, linked_at FROM user_mappings WHERE discord_user_id = ?`
	row := s.db.QueryRowContext(ctx, q, discordUserID)
	return scanUserMapping(row)
}

func (s *sqliteStore) GetUserMappingByEmail(ctx context.Context, email string) (*DiscordUserMapping, error) {
	const q = `SELECT discord_user_id, discord_username, scion_user_id, scion_email, linked_at FROM user_mappings WHERE scion_email = ?`
	row := s.db.QueryRowContext(ctx, q, email)
	return scanUserMapping(row)
}

func (s *sqliteStore) GetUserMappingByScionUserID(ctx context.Context, userID string) (*DiscordUserMapping, error) {
	const q = `SELECT discord_user_id, discord_username, scion_user_id, scion_email, linked_at FROM user_mappings WHERE scion_user_id = ?`
	row := s.db.QueryRowContext(ctx, q, userID)
	return scanUserMapping(row)
}

func (s *sqliteStore) GetAllUserMappings(ctx context.Context) ([]*DiscordUserMapping, error) {
	const q = `SELECT discord_user_id, discord_username, scion_user_id, scion_email, linked_at FROM user_mappings`
	rows, err := s.db.QueryContext(ctx, q)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var mappings []*DiscordUserMapping
	for rows.Next() {
		var m DiscordUserMapping
		var linkedAt string
		if err := rows.Scan(&m.DiscordUserID, &m.DiscordUsername, &m.ScionUserID, &m.ScionEmail, &linkedAt); err != nil {
			return nil, err
		}
		m.LinkedAt, err = time.Parse(time.RFC3339, linkedAt)
		if err != nil {
			return nil, fmt.Errorf("parse linked_at: %w", err)
		}
		mappings = append(mappings, &m)
	}
	return mappings, rows.Err()
}

func (s *sqliteStore) DeleteUserMapping(ctx context.Context, discordUserID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM user_mappings WHERE discord_user_id = ?`, discordUserID)
	return err
}

// --- ConversationContext ---

func (s *sqliteStore) SetConversationContext(ctx context.Context, cc *ConversationContext) error {
	const q = `
INSERT INTO conversation_context (discord_user_id, project_id, agent_slug, last_channel_id, last_message_at)
VALUES (?, ?, ?, ?, ?)
ON CONFLICT(discord_user_id, project_id, agent_slug) DO UPDATE SET
	last_channel_id=excluded.last_channel_id, last_message_at=excluded.last_message_at`
	_, err := s.db.ExecContext(ctx, q,
		cc.DiscordUserID, cc.ProjectID, cc.AgentSlug,
		cc.LastChannelID, cc.LastMessageAt.UTC().Format(time.RFC3339))
	return err
}

func (s *sqliteStore) GetConversationContext(ctx context.Context, discordUserID, projectID, agentSlug string) (*ConversationContext, error) {
	const q = `SELECT discord_user_id, project_id, agent_slug, last_channel_id, last_message_at FROM conversation_context WHERE discord_user_id = ? AND project_id = ? AND agent_slug = ?`
	row := s.db.QueryRowContext(ctx, q, discordUserID, projectID, agentSlug)

	var cc ConversationContext
	var lastMessageAt string
	err := row.Scan(&cc.DiscordUserID, &cc.ProjectID, &cc.AgentSlug, &cc.LastChannelID, &lastMessageAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	cc.LastMessageAt, err = time.Parse(time.RFC3339, lastMessageAt)
	if err != nil {
		return nil, fmt.Errorf("parse last_message_at: %w", err)
	}
	return &cc, nil
}

func (s *sqliteStore) GetLatestConversationContext(ctx context.Context, discordUserID, projectID string) (*ConversationContext, error) {
	const q = `SELECT discord_user_id, project_id, agent_slug, last_channel_id, last_message_at
FROM conversation_context
WHERE discord_user_id = ? AND project_id = ?
ORDER BY last_message_at DESC LIMIT 1`
	row := s.db.QueryRowContext(ctx, q, discordUserID, projectID)

	var cc ConversationContext
	var lastMessageAt string
	err := row.Scan(&cc.DiscordUserID, &cc.ProjectID, &cc.AgentSlug, &cc.LastChannelID, &lastMessageAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	cc.LastMessageAt, err = time.Parse(time.RFC3339, lastMessageAt)
	if err != nil {
		return nil, fmt.Errorf("parse last_message_at: %w", err)
	}
	return &cc, nil
}

func (s *sqliteStore) GetAllConversationContexts(ctx context.Context) ([]*ConversationContext, error) {
	const q = `SELECT discord_user_id, project_id, agent_slug, last_channel_id, last_message_at FROM conversation_context`
	rows, err := s.db.QueryContext(ctx, q)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var contexts []*ConversationContext
	for rows.Next() {
		var cc ConversationContext
		var lastMessageAt string
		if err := rows.Scan(&cc.DiscordUserID, &cc.ProjectID, &cc.AgentSlug, &cc.LastChannelID, &lastMessageAt); err != nil {
			return nil, err
		}
		cc.LastMessageAt, err = time.Parse(time.RFC3339, lastMessageAt)
		if err != nil {
			return nil, fmt.Errorf("parse last_message_at: %w", err)
		}
		contexts = append(contexts, &cc)
	}
	return contexts, rows.Err()
}

// --- ProjectAgents ---

func (s *sqliteStore) SetProjectAgents(ctx context.Context, pa *ProjectAgents) error {
	if pa.User == "" {
		return errors.New("save agent cache: user is required")
	}
	slugsJSON, err := json.Marshal(pa.AgentSlugs)
	if err != nil {
		return fmt.Errorf("marshal agent_slugs: %w", err)
	}
	const q = `
INSERT INTO user_project_agents (user_principal, project_id, agent_slugs, refreshed_at)
VALUES (?, ?, ?, ?)
ON CONFLICT(user_principal, project_id) DO UPDATE SET
	agent_slugs=excluded.agent_slugs, refreshed_at=excluded.refreshed_at`
	if _, err := s.db.ExecContext(ctx, q, pa.User, pa.ProjectID, string(slugsJSON), pa.RefreshedAt.UTC().Format(time.RFC3339)); err != nil {
		return err
	}
	cutoff := time.Now().Add(-agentCacheRetention).UTC().Format(time.RFC3339)
	if _, err := s.db.ExecContext(ctx, `DELETE FROM user_project_agents WHERE refreshed_at < ?`, cutoff); err != nil {
		// The list is saved; old rows are retried on the next save and are
		// never served meanwhile.
		slog.Warn("Failed to evict expired agent-cache entries", "error", err)
	}
	return nil
}

func (s *sqliteStore) GetProjectAgents(ctx context.Context, user, projectID string) (*ProjectAgents, error) {
	if user == "" {
		return nil, nil
	}
	const q = `SELECT user_principal, project_id, agent_slugs, refreshed_at FROM user_project_agents WHERE user_principal = ? AND project_id = ? AND refreshed_at >= ?`
	cutoff := time.Now().Add(-agentCacheRetention).UTC().Format(time.RFC3339)
	row := s.db.QueryRowContext(ctx, q, user, projectID, cutoff)

	var pa ProjectAgents
	var slugsJSON, refreshedAt string
	err := row.Scan(&pa.User, &pa.ProjectID, &slugsJSON, &refreshedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(slugsJSON), &pa.AgentSlugs); err != nil {
		return nil, fmt.Errorf("unmarshal agent_slugs: %w", err)
	}
	pa.RefreshedAt, err = time.Parse(time.RFC3339, refreshedAt)
	if err != nil {
		return nil, fmt.Errorf("parse refreshed_at: %w", err)
	}
	return &pa, nil
}

// --- PendingAskUser ---

func (s *sqliteStore) CreatePendingAskUser(ctx context.Context, req *PendingAskUser) error {
	choicesJSON, err := json.Marshal(req.Choices)
	if err != nil {
		return fmt.Errorf("marshal choices: %w", err)
	}
	const q = `
INSERT INTO pending_ask_users (request_id, message_id, channel_id, agent_slug, project_id, choices, expires_at, responded, is_dm, recipient_discord_id)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(request_id) DO UPDATE SET
	message_id=excluded.message_id, channel_id=excluded.channel_id, agent_slug=excluded.agent_slug,
	project_id=excluded.project_id, choices=excluded.choices, expires_at=excluded.expires_at,
	responded=excluded.responded, is_dm=excluded.is_dm, recipient_discord_id=excluded.recipient_discord_id`
	_, err = s.db.ExecContext(ctx, q,
		req.RequestID, req.MessageID, req.ChannelID,
		req.AgentSlug, req.ProjectID, string(choicesJSON),
		req.ExpiresAt.UTC().Format(time.RFC3339), boolToInt(req.Responded),
		boolToInt(req.IsDM), req.RecipientDiscordID)
	return err
}

func (s *sqliteStore) GetPendingAskUser(ctx context.Context, requestID string) (*PendingAskUser, error) {
	const q = `SELECT request_id, message_id, channel_id, agent_slug, project_id, choices, expires_at, responded, is_dm, recipient_discord_id FROM pending_ask_users WHERE request_id = ?`
	row := s.db.QueryRowContext(ctx, q, requestID)

	var p PendingAskUser
	var choicesJSON, expiresAt string
	var responded, isDM int
	err := row.Scan(&p.RequestID, &p.MessageID, &p.ChannelID, &p.AgentSlug, &p.ProjectID, &choicesJSON, &expiresAt, &responded, &isDM, &p.RecipientDiscordID)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(choicesJSON), &p.Choices); err != nil {
		return nil, fmt.Errorf("unmarshal choices: %w", err)
	}
	p.ExpiresAt, err = time.Parse(time.RFC3339, expiresAt)
	if err != nil {
		return nil, fmt.Errorf("parse expires_at: %w", err)
	}
	p.Responded = responded != 0
	p.IsDM = isDM != 0
	return &p, nil
}

func (s *sqliteStore) MarkAskUserResponded(ctx context.Context, requestID string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE pending_ask_users SET responded = 1 WHERE request_id = ?`, requestID)
	return err
}

func (s *sqliteStore) DeleteExpiredAskUsers(ctx context.Context) (int, error) {
	result, err := s.db.ExecContext(ctx, `DELETE FROM pending_ask_users WHERE expires_at < ?`, time.Now().UTC().Format(time.RFC3339))
	if err != nil {
		return 0, err
	}
	n, err := result.RowsAffected()
	return int(n), err
}

// --- CallbackLookup ---

func (s *sqliteStore) CreateCallbackLookup(ctx context.Context, lookup *CallbackLookup) error {
	const q = `
INSERT INTO callback_lookups (short_id, full_data, expires_at)
VALUES (?, ?, ?)
ON CONFLICT(short_id) DO UPDATE SET
	full_data=excluded.full_data, expires_at=excluded.expires_at`
	_, err := s.db.ExecContext(ctx, q,
		lookup.ShortID, lookup.FullData,
		lookup.ExpiresAt.UTC().Format(time.RFC3339))
	return err
}

func (s *sqliteStore) GetCallbackLookup(ctx context.Context, shortID string) (*CallbackLookup, error) {
	const q = `SELECT short_id, full_data, expires_at FROM callback_lookups WHERE short_id = ?`
	row := s.db.QueryRowContext(ctx, q, shortID)

	var cl CallbackLookup
	var expiresAt string
	err := row.Scan(&cl.ShortID, &cl.FullData, &expiresAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	cl.ExpiresAt, err = time.Parse(time.RFC3339, expiresAt)
	if err != nil {
		return nil, fmt.Errorf("parse expires_at: %w", err)
	}
	return &cl, nil
}

func (s *sqliteStore) DeleteExpiredCallbacks(ctx context.Context) (int, error) {
	result, err := s.db.ExecContext(ctx, `DELETE FROM callback_lookups WHERE expires_at < ?`, time.Now().UTC().Format(time.RFC3339))
	if err != nil {
		return 0, err
	}
	n, err := result.RowsAffected()
	return int(n), err
}

// --- NotificationPref ---

func (s *sqliteStore) SetNotificationPref(ctx context.Context, pref *NotificationPref) error {
	const q = `
INSERT INTO notification_prefs (discord_user_id, project_id, agent_slug, enabled, updated_at)
VALUES (?, ?, ?, ?, ?)
ON CONFLICT(discord_user_id, project_id, agent_slug) DO UPDATE SET
	enabled=excluded.enabled, updated_at=excluded.updated_at`
	_, err := s.db.ExecContext(ctx, q,
		pref.DiscordUserID, pref.ProjectID, pref.AgentSlug,
		boolToInt(pref.Enabled), pref.UpdatedAt.UTC().Format(time.RFC3339))
	return err
}

func (s *sqliteStore) GetNotificationPrefs(ctx context.Context, discordUserID, projectID string) ([]*NotificationPref, error) {
	const q = `SELECT discord_user_id, project_id, agent_slug, enabled, updated_at FROM notification_prefs WHERE discord_user_id = ? AND project_id = ?`
	rows, err := s.db.QueryContext(ctx, q, discordUserID, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var prefs []*NotificationPref
	for rows.Next() {
		var p NotificationPref
		var enabled int
		var updatedAt string
		if err := rows.Scan(&p.DiscordUserID, &p.ProjectID, &p.AgentSlug, &enabled, &updatedAt); err != nil {
			return nil, err
		}
		p.Enabled = enabled != 0
		p.UpdatedAt, err = time.Parse(time.RFC3339, updatedAt)
		if err != nil {
			return nil, fmt.Errorf("parse updated_at: %w", err)
		}
		prefs = append(prefs, &p)
	}
	return prefs, rows.Err()
}

func (s *sqliteStore) GetAllNotificationPrefs(ctx context.Context) ([]*NotificationPref, error) {
	const q = `SELECT discord_user_id, project_id, agent_slug, enabled, updated_at FROM notification_prefs`
	rows, err := s.db.QueryContext(ctx, q)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var prefs []*NotificationPref
	for rows.Next() {
		var p NotificationPref
		var enabled int
		var updatedAt string
		if err := rows.Scan(&p.DiscordUserID, &p.ProjectID, &p.AgentSlug, &enabled, &updatedAt); err != nil {
			return nil, err
		}
		p.Enabled = enabled != 0
		p.UpdatedAt, err = time.Parse(time.RFC3339, updatedAt)
		if err != nil {
			return nil, fmt.Errorf("parse updated_at: %w", err)
		}
		prefs = append(prefs, &p)
	}
	return prefs, rows.Err()
}

func (s *sqliteStore) countTable(ctx context.Context, logicalTable string) (int, error) {
	var q string
	switch logicalTable {
	case "channel_links":
		q = `SELECT COUNT(*) FROM channel_links`
	case "user_mappings":
		q = `SELECT COUNT(*) FROM user_mappings`
	case "thread_defaults":
		q = `SELECT COUNT(*) FROM thread_defaults`
	case "notification_prefs":
		q = `SELECT COUNT(*) FROM notification_prefs`
	case "conversation_context":
		q = `SELECT COUNT(*) FROM conversation_context`
	default:
		return 0, fmt.Errorf("unsupported sqlite migration table %q", logicalTable)
	}
	var n int
	if err := s.db.QueryRowContext(ctx, q).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

// --- scan helpers ---

func scanChannelLink(row *sql.Row) (*ChannelLink, error) {
	var link ChannelLink
	var linkedAt string
	var active, showA2A, showStateChanges, notifyInGroup, chatOnly int
	err := row.Scan(&link.ChannelID, &link.GuildID, &link.GuildName, &link.ProjectID, &link.ProjectSlug,
		&link.DefaultAgent, &link.LinkedBy, &linkedAt, &active, &showA2A,
		&showStateChanges, &notifyInGroup, &chatOnly)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	link.LinkedAt, err = time.Parse(time.RFC3339, linkedAt)
	if err != nil {
		return nil, fmt.Errorf("parse linked_at: %w", err)
	}
	link.Active = active != 0
	link.ShowAgentToAgent = showA2A != 0
	link.ShowStateChanges = showStateChanges != 0
	link.NotifyInGroup = notifyInGroup != 0
	link.ChatOnly = chatOnly != 0
	return &link, nil
}

func scanChannelLinks(rows *sql.Rows) ([]*ChannelLink, error) {
	var links []*ChannelLink
	for rows.Next() {
		var link ChannelLink
		var linkedAt string
		var active, showA2A, showStateChanges, notifyInGroup, chatOnly int
		err := rows.Scan(&link.ChannelID, &link.GuildID, &link.GuildName, &link.ProjectID, &link.ProjectSlug,
			&link.DefaultAgent, &link.LinkedBy, &linkedAt, &active, &showA2A,
			&showStateChanges, &notifyInGroup, &chatOnly)
		if err != nil {
			return nil, err
		}
		link.LinkedAt, err = time.Parse(time.RFC3339, linkedAt)
		if err != nil {
			return nil, fmt.Errorf("parse linked_at: %w", err)
		}
		link.Active = active != 0
		link.ShowAgentToAgent = showA2A != 0
		link.ShowStateChanges = showStateChanges != 0
		link.NotifyInGroup = notifyInGroup != 0
		link.ChatOnly = chatOnly != 0
		links = append(links, &link)
	}
	return links, rows.Err()
}

func scanUserMapping(row *sql.Row) (*DiscordUserMapping, error) {
	var m DiscordUserMapping
	var linkedAt string
	err := row.Scan(&m.DiscordUserID, &m.DiscordUsername, &m.ScionUserID, &m.ScionEmail, &linkedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	m.LinkedAt, err = time.Parse(time.RFC3339, linkedAt)
	if err != nil {
		return nil, fmt.Errorf("parse linked_at: %w", err)
	}
	return &m, nil
}

// --- Advisory locks (SQLite stub — single-node, no contention) ---

func (s *sqliteStore) TryAdvisoryLock(_ context.Context, _ int64) (bool, *AdvisoryLockHandle, error) {
	return true, NewAdvisoryLockHandle(
		func() error { return nil },
		func(_ context.Context) error { return nil },
	), nil
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
