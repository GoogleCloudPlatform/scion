package discord

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
)

type postgresStore struct {
	db *sql.DB
}

// DefaultPostgresMaxOpenConns is the default database/sql MaxOpenConns cap for
// the Discord Postgres store (1 connection may be held by the HA advisory lock
// plus concurrent queries).
const DefaultPostgresMaxOpenConns = 5

func parsePostgresMaxOpenConns(config map[string]string) int {
	if v, ok := config["database_max_open_conns"]; ok && v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return 0
}

func applyPostgresPoolCaps(db *sql.DB, maxOpenConns int) {
	// Treat <= 1 as unset: in HA mode TryAdvisoryLock pins one connection for
	// the primary's lifetime, so a 1-connection pool self-deadlocks on queries.
	if maxOpenConns <= 1 {
		maxOpenConns = DefaultPostgresMaxOpenConns
	}
	db.SetMaxOpenConns(maxOpenConns)
	db.SetMaxIdleConns(min(2, maxOpenConns))
	db.SetConnMaxLifetime(30 * time.Minute)
	db.SetConnMaxIdleTime(5 * time.Minute)
}

func NewPostgresStore(databaseURL string) (Store, error) {
	return NewPostgresStoreWithMaxConns(databaseURL, 0)
}

func NewPostgresStoreWithMaxConns(databaseURL string, maxOpenConns int) (Store, error) {
	db, err := sql.Open("pgx", databaseURL)
	if err != nil {
		return nil, fmt.Errorf("open postgres database: %w", err)
	}
	applyPostgresPoolCaps(db, maxOpenConns)

	if err := db.Ping(); err != nil {
		db.Close()
		return nil, fmt.Errorf("ping postgres: %w", err)
	}

	s := &postgresStore{db: db}
	if err := s.createSchema(); err != nil {
		db.Close()
		return nil, fmt.Errorf("create schema: %w", err)
	}
	return s, nil
}

func (s *postgresStore) createSchema() error {
	const ddl = `
CREATE TABLE IF NOT EXISTS discord_channel_links (
	channel_id TEXT PRIMARY KEY,
	guild_id TEXT NOT NULL,
	project_id TEXT NOT NULL,
	project_slug TEXT NOT NULL DEFAULT '',
	default_agent TEXT NOT NULL DEFAULT '',
	linked_by TEXT NOT NULL DEFAULT '',
	linked_at TIMESTAMPTZ NOT NULL,
	active BOOLEAN NOT NULL DEFAULT TRUE,
	show_agent_to_agent BOOLEAN NOT NULL DEFAULT FALSE,
	show_state_changes BOOLEAN NOT NULL DEFAULT FALSE,
	notify_in_group BOOLEAN NOT NULL DEFAULT TRUE,
	chat_only BOOLEAN NOT NULL DEFAULT FALSE
);

CREATE INDEX IF NOT EXISTS idx_discord_channel_links_project ON discord_channel_links(project_id);
CREATE INDEX IF NOT EXISTS idx_discord_channel_links_guild ON discord_channel_links(guild_id);

CREATE TABLE IF NOT EXISTS discord_user_mappings (
	discord_user_id TEXT PRIMARY KEY,
	discord_username TEXT NOT NULL DEFAULT '',
	scion_user_id TEXT NOT NULL DEFAULT '',
	scion_email TEXT NOT NULL DEFAULT '',
	linked_at TIMESTAMPTZ NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_discord_user_mappings_email ON discord_user_mappings(scion_email);
CREATE INDEX IF NOT EXISTS idx_discord_user_mappings_scion_id ON discord_user_mappings(scion_user_id);

CREATE TABLE IF NOT EXISTS discord_conversation_context (
	discord_user_id TEXT NOT NULL,
	project_id TEXT NOT NULL,
	agent_slug TEXT NOT NULL,
	last_channel_id TEXT NOT NULL,
	last_message_at TIMESTAMPTZ NOT NULL,
	PRIMARY KEY (discord_user_id, project_id, agent_slug)
);

-- The agent-list cache was keyed by project only; it is now keyed by user
-- and project. The old table only held a cache, so it is dropped.
-- TODO: remove this DROP one release after the per-user cache ships.
DROP TABLE IF EXISTS discord_project_agents;

CREATE TABLE IF NOT EXISTS discord_user_project_agents (
	user_principal TEXT NOT NULL,
	project_id TEXT NOT NULL,
	agent_slugs TEXT NOT NULL DEFAULT '[]',
	refreshed_at TIMESTAMPTZ NOT NULL,
	PRIMARY KEY (user_principal, project_id)
);

CREATE INDEX IF NOT EXISTS idx_discord_user_project_agents_refreshed ON discord_user_project_agents(refreshed_at);

CREATE TABLE IF NOT EXISTS discord_pending_ask_users (
	request_id TEXT PRIMARY KEY,
	message_id TEXT NOT NULL,
	channel_id TEXT NOT NULL,
	agent_slug TEXT NOT NULL DEFAULT '',
	project_id TEXT NOT NULL DEFAULT '',
	choices TEXT NOT NULL DEFAULT '[]',
	expires_at TIMESTAMPTZ NOT NULL,
	responded BOOLEAN NOT NULL DEFAULT FALSE,
	is_dm BOOLEAN NOT NULL DEFAULT FALSE,
	recipient_discord_id TEXT NOT NULL DEFAULT ''
);

CREATE TABLE IF NOT EXISTS discord_callback_lookups (
	short_id TEXT PRIMARY KEY,
	full_data TEXT NOT NULL,
	expires_at TIMESTAMPTZ NOT NULL
);

CREATE TABLE IF NOT EXISTS discord_notification_prefs (
	discord_user_id TEXT NOT NULL,
	project_id TEXT NOT NULL,
	agent_slug TEXT NOT NULL,
	enabled BOOLEAN NOT NULL DEFAULT TRUE,
	updated_at TIMESTAMPTZ NOT NULL,
	PRIMARY KEY (discord_user_id, project_id, agent_slug)
);

CREATE TABLE IF NOT EXISTS discord_thread_defaults (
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

func (s *postgresStore) migrateSchema() {
	migrations := []string{
		`ALTER TABLE discord_channel_links ADD COLUMN IF NOT EXISTS guild_name TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE discord_pending_ask_users ADD COLUMN IF NOT EXISTS is_dm BOOLEAN NOT NULL DEFAULT FALSE`,
		`ALTER TABLE discord_pending_ask_users ADD COLUMN IF NOT EXISTS recipient_discord_id TEXT NOT NULL DEFAULT ''`,
	}
	for _, m := range migrations {
		if _, err := s.db.Exec(m); err != nil {
			slog.Warn("Failed to run Postgres migration", "migration", m, "error", err)
		}
	}
}

func (s *postgresStore) Close() error {
	return s.db.Close()
}

// --- ChannelLink CRUD ---

func (s *postgresStore) CreateChannelLink(ctx context.Context, link *ChannelLink) error {
	const q = `
INSERT INTO discord_channel_links (channel_id, guild_id, guild_name, project_id, project_slug, default_agent, linked_by, linked_at, active, show_agent_to_agent, show_state_changes, notify_in_group, chat_only)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
ON CONFLICT(channel_id) DO UPDATE SET
	guild_id=EXCLUDED.guild_id, guild_name=EXCLUDED.guild_name,
	project_id=EXCLUDED.project_id, project_slug=EXCLUDED.project_slug,
	default_agent=EXCLUDED.default_agent, linked_by=EXCLUDED.linked_by, linked_at=EXCLUDED.linked_at,
	active=EXCLUDED.active, show_agent_to_agent=EXCLUDED.show_agent_to_agent,
	show_state_changes=EXCLUDED.show_state_changes,
	notify_in_group=EXCLUDED.notify_in_group, chat_only=EXCLUDED.chat_only`
	_, err := s.db.ExecContext(ctx, q,
		link.ChannelID, link.GuildID, link.GuildName, link.ProjectID, link.ProjectSlug,
		link.DefaultAgent, link.LinkedBy, link.LinkedAt.UTC(),
		link.Active, link.ShowAgentToAgent,
		link.ShowStateChanges,
		link.NotifyInGroup, link.ChatOnly)
	return err
}

func (s *postgresStore) GetChannelLink(ctx context.Context, channelID string) (*ChannelLink, error) {
	const q = `SELECT channel_id, guild_id, guild_name, project_id, project_slug, default_agent, linked_by, linked_at, active, show_agent_to_agent, show_state_changes, notify_in_group, chat_only FROM discord_channel_links WHERE channel_id = $1`
	row := s.db.QueryRowContext(ctx, q, channelID)
	return pgScanChannelLink(row)
}

func (s *postgresStore) GetChannelLinksForProject(ctx context.Context, projectID string) ([]*ChannelLink, error) {
	const q = `SELECT channel_id, guild_id, guild_name, project_id, project_slug, default_agent, linked_by, linked_at, active, show_agent_to_agent, show_state_changes, notify_in_group, chat_only FROM discord_channel_links WHERE project_id = $1`
	rows, err := s.db.QueryContext(ctx, q, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return pgScanChannelLinks(rows)
}

func (s *postgresStore) GetAllChannelLinks(ctx context.Context) ([]*ChannelLink, error) {
	const q = `SELECT channel_id, guild_id, guild_name, project_id, project_slug, default_agent, linked_by, linked_at, active, show_agent_to_agent, show_state_changes, notify_in_group, chat_only FROM discord_channel_links`
	rows, err := s.db.QueryContext(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return pgScanChannelLinks(rows)
}

func (s *postgresStore) UpdateChannelLink(ctx context.Context, link *ChannelLink) error {
	const q = `
UPDATE discord_channel_links SET
	guild_id=$1, guild_name=$2, project_id=$3, project_slug=$4, default_agent=$5, linked_by=$6, linked_at=$7,
	active=$8, show_agent_to_agent=$9, show_state_changes=$10,
	notify_in_group=$11, chat_only=$12
WHERE channel_id=$13`
	_, err := s.db.ExecContext(ctx, q,
		link.GuildID, link.GuildName, link.ProjectID, link.ProjectSlug,
		link.DefaultAgent, link.LinkedBy, link.LinkedAt.UTC(),
		link.Active, link.ShowAgentToAgent,
		link.ShowStateChanges,
		link.NotifyInGroup, link.ChatOnly,
		link.ChannelID)
	return err
}

func (s *postgresStore) DeactivateLinksForGuild(ctx context.Context, guildID string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE discord_channel_links SET active = FALSE WHERE guild_id = $1`, guildID)
	return err
}

func (s *postgresStore) UpdateGuildName(ctx context.Context, guildID, name string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE discord_channel_links SET guild_name = $1 WHERE guild_id = $2`, name, guildID)
	return err
}

func (s *postgresStore) DeleteChannelLink(ctx context.Context, channelID string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM discord_thread_defaults WHERE channel_id = $1`, channelID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM discord_channel_links WHERE channel_id = $1`, channelID); err != nil {
		return err
	}
	return tx.Commit()
}

// --- Thread defaults ---

func (s *postgresStore) GetThreadDefault(ctx context.Context, channelID, threadID string) (string, error) {
	const q = `SELECT agent_slug FROM discord_thread_defaults WHERE channel_id = $1 AND thread_id = $2`
	var slug string
	err := s.db.QueryRowContext(ctx, q, channelID, threadID).Scan(&slug)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return slug, err
}

func (s *postgresStore) GetAllThreadDefaults(ctx context.Context) ([]*ThreadDefault, error) {
	const q = `SELECT channel_id, thread_id, agent_slug FROM discord_thread_defaults`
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

func (s *postgresStore) SetThreadDefault(ctx context.Context, channelID, threadID, agentSlug string) error {
	const q = `INSERT INTO discord_thread_defaults (channel_id, thread_id, agent_slug)
               VALUES ($1, $2, $3)
               ON CONFLICT(channel_id, thread_id) DO UPDATE SET agent_slug=EXCLUDED.agent_slug`
	_, err := s.db.ExecContext(ctx, q, channelID, threadID, agentSlug)
	return err
}

func (s *postgresStore) DeleteThreadDefault(ctx context.Context, channelID, threadID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM discord_thread_defaults WHERE channel_id = $1 AND thread_id = $2`, channelID, threadID)
	return err
}

func (s *postgresStore) DeleteThreadDefaultsForChannel(ctx context.Context, channelID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM discord_thread_defaults WHERE channel_id = $1`, channelID)
	return err
}

// --- User mappings ---

func (s *postgresStore) CreateUserMapping(ctx context.Context, mapping *DiscordUserMapping) error {
	const q = `
INSERT INTO discord_user_mappings (discord_user_id, discord_username, scion_user_id, scion_email, linked_at)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT(discord_user_id) DO UPDATE SET
	discord_username=EXCLUDED.discord_username, scion_user_id=EXCLUDED.scion_user_id,
	scion_email=EXCLUDED.scion_email, linked_at=EXCLUDED.linked_at`
	_, err := s.db.ExecContext(ctx, q,
		mapping.DiscordUserID, mapping.DiscordUsername,
		mapping.ScionUserID, mapping.ScionEmail,
		mapping.LinkedAt.UTC())
	return err
}

func (s *postgresStore) GetUserMapping(ctx context.Context, discordUserID string) (*DiscordUserMapping, error) {
	const q = `SELECT discord_user_id, discord_username, scion_user_id, scion_email, linked_at FROM discord_user_mappings WHERE discord_user_id = $1`
	row := s.db.QueryRowContext(ctx, q, discordUserID)
	return pgScanUserMapping(row)
}

func (s *postgresStore) GetUserMappingByEmail(ctx context.Context, email string) (*DiscordUserMapping, error) {
	const q = `SELECT discord_user_id, discord_username, scion_user_id, scion_email, linked_at FROM discord_user_mappings WHERE scion_email = $1`
	row := s.db.QueryRowContext(ctx, q, email)
	return pgScanUserMapping(row)
}

func (s *postgresStore) GetUserMappingByScionUserID(ctx context.Context, userID string) (*DiscordUserMapping, error) {
	const q = `SELECT discord_user_id, discord_username, scion_user_id, scion_email, linked_at FROM discord_user_mappings WHERE scion_user_id = $1`
	row := s.db.QueryRowContext(ctx, q, userID)
	return pgScanUserMapping(row)
}

func (s *postgresStore) GetAllUserMappings(ctx context.Context) ([]*DiscordUserMapping, error) {
	const q = `SELECT discord_user_id, discord_username, scion_user_id, scion_email, linked_at FROM discord_user_mappings`
	rows, err := s.db.QueryContext(ctx, q)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var mappings []*DiscordUserMapping
	for rows.Next() {
		var m DiscordUserMapping
		if err := rows.Scan(&m.DiscordUserID, &m.DiscordUsername, &m.ScionUserID, &m.ScionEmail, &m.LinkedAt); err != nil {
			return nil, err
		}
		mappings = append(mappings, &m)
	}
	return mappings, rows.Err()
}

func (s *postgresStore) DeleteUserMapping(ctx context.Context, discordUserID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM discord_user_mappings WHERE discord_user_id = $1`, discordUserID)
	return err
}

// --- ConversationContext ---

func (s *postgresStore) SetConversationContext(ctx context.Context, cc *ConversationContext) error {
	const q = `
INSERT INTO discord_conversation_context (discord_user_id, project_id, agent_slug, last_channel_id, last_message_at)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT(discord_user_id, project_id, agent_slug) DO UPDATE SET
	last_channel_id=EXCLUDED.last_channel_id, last_message_at=EXCLUDED.last_message_at`
	_, err := s.db.ExecContext(ctx, q,
		cc.DiscordUserID, cc.ProjectID, cc.AgentSlug,
		cc.LastChannelID, cc.LastMessageAt.UTC())
	return err
}

func (s *postgresStore) GetConversationContext(ctx context.Context, discordUserID, projectID, agentSlug string) (*ConversationContext, error) {
	const q = `SELECT discord_user_id, project_id, agent_slug, last_channel_id, last_message_at FROM discord_conversation_context WHERE discord_user_id = $1 AND project_id = $2 AND agent_slug = $3`
	row := s.db.QueryRowContext(ctx, q, discordUserID, projectID, agentSlug)

	var cc ConversationContext
	err := row.Scan(&cc.DiscordUserID, &cc.ProjectID, &cc.AgentSlug, &cc.LastChannelID, &cc.LastMessageAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &cc, nil
}

func (s *postgresStore) GetLatestConversationContext(ctx context.Context, discordUserID, projectID string) (*ConversationContext, error) {
	const q = `SELECT discord_user_id, project_id, agent_slug, last_channel_id, last_message_at
FROM discord_conversation_context
WHERE discord_user_id = $1 AND project_id = $2
ORDER BY last_message_at DESC LIMIT 1`
	row := s.db.QueryRowContext(ctx, q, discordUserID, projectID)

	var cc ConversationContext
	err := row.Scan(&cc.DiscordUserID, &cc.ProjectID, &cc.AgentSlug, &cc.LastChannelID, &cc.LastMessageAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &cc, nil
}

func (s *postgresStore) GetAllConversationContexts(ctx context.Context) ([]*ConversationContext, error) {
	const q = `SELECT discord_user_id, project_id, agent_slug, last_channel_id, last_message_at FROM discord_conversation_context`
	rows, err := s.db.QueryContext(ctx, q)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var contexts []*ConversationContext
	for rows.Next() {
		var cc ConversationContext
		if err := rows.Scan(&cc.DiscordUserID, &cc.ProjectID, &cc.AgentSlug, &cc.LastChannelID, &cc.LastMessageAt); err != nil {
			return nil, err
		}
		contexts = append(contexts, &cc)
	}
	return contexts, rows.Err()
}

// --- ProjectAgents ---

func (s *postgresStore) SetProjectAgents(ctx context.Context, pa *ProjectAgents) error {
	if pa.User == "" {
		return errors.New("save agent cache: user is required")
	}
	slugsJSON, err := json.Marshal(pa.AgentSlugs)
	if err != nil {
		return fmt.Errorf("marshal agent_slugs: %w", err)
	}
	const q = `
INSERT INTO discord_user_project_agents (user_principal, project_id, agent_slugs, refreshed_at)
VALUES ($1, $2, $3, $4)
ON CONFLICT(user_principal, project_id) DO UPDATE SET
	agent_slugs=EXCLUDED.agent_slugs, refreshed_at=EXCLUDED.refreshed_at`
	if _, err := s.db.ExecContext(ctx, q, pa.User, pa.ProjectID, string(slugsJSON), pa.RefreshedAt.UTC()); err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM discord_user_project_agents WHERE refreshed_at < $1`, time.Now().Add(-agentCacheRetention).UTC()); err != nil {
		// The list is saved; old rows are retried on the next save and are
		// never served meanwhile.
		slog.Warn("Failed to evict expired agent-cache entries", "error", err)
	}
	return nil
}

func (s *postgresStore) GetProjectAgents(ctx context.Context, user, projectID string) (*ProjectAgents, error) {
	if user == "" {
		return nil, nil
	}
	const q = `SELECT user_principal, project_id, agent_slugs, refreshed_at FROM discord_user_project_agents WHERE user_principal = $1 AND project_id = $2 AND refreshed_at >= $3`
	row := s.db.QueryRowContext(ctx, q, user, projectID, time.Now().Add(-agentCacheRetention).UTC())

	var pa ProjectAgents
	var slugsJSON string
	err := row.Scan(&pa.User, &pa.ProjectID, &slugsJSON, &pa.RefreshedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(slugsJSON), &pa.AgentSlugs); err != nil {
		return nil, fmt.Errorf("unmarshal agent_slugs: %w", err)
	}
	return &pa, nil
}

// --- PendingAskUser ---

func (s *postgresStore) CreatePendingAskUser(ctx context.Context, req *PendingAskUser) error {
	choicesJSON, err := json.Marshal(req.Choices)
	if err != nil {
		return fmt.Errorf("marshal choices: %w", err)
	}
	const q = `
INSERT INTO discord_pending_ask_users (request_id, message_id, channel_id, agent_slug, project_id, choices, expires_at, responded, is_dm, recipient_discord_id)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
ON CONFLICT(request_id) DO UPDATE SET
	message_id=EXCLUDED.message_id, channel_id=EXCLUDED.channel_id, agent_slug=EXCLUDED.agent_slug,
	project_id=EXCLUDED.project_id, choices=EXCLUDED.choices, expires_at=EXCLUDED.expires_at,
	responded=EXCLUDED.responded, is_dm=EXCLUDED.is_dm, recipient_discord_id=EXCLUDED.recipient_discord_id`
	_, err = s.db.ExecContext(ctx, q,
		req.RequestID, req.MessageID, req.ChannelID,
		req.AgentSlug, req.ProjectID, string(choicesJSON),
		req.ExpiresAt.UTC(), req.Responded,
		req.IsDM, req.RecipientDiscordID)
	return err
}

func (s *postgresStore) GetPendingAskUser(ctx context.Context, requestID string) (*PendingAskUser, error) {
	const q = `SELECT request_id, message_id, channel_id, agent_slug, project_id, choices, expires_at, responded, is_dm, recipient_discord_id FROM discord_pending_ask_users WHERE request_id = $1`
	row := s.db.QueryRowContext(ctx, q, requestID)

	var p PendingAskUser
	var choicesJSON string
	err := row.Scan(&p.RequestID, &p.MessageID, &p.ChannelID, &p.AgentSlug, &p.ProjectID, &choicesJSON, &p.ExpiresAt, &p.Responded, &p.IsDM, &p.RecipientDiscordID)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(choicesJSON), &p.Choices); err != nil {
		return nil, fmt.Errorf("unmarshal choices: %w", err)
	}
	return &p, nil
}

func (s *postgresStore) MarkAskUserResponded(ctx context.Context, requestID string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE discord_pending_ask_users SET responded = TRUE WHERE request_id = $1`, requestID)
	return err
}

func (s *postgresStore) DeleteExpiredAskUsers(ctx context.Context) (int, error) {
	result, err := s.db.ExecContext(ctx, `DELETE FROM discord_pending_ask_users WHERE expires_at < NOW()`)
	if err != nil {
		return 0, err
	}
	n, err := result.RowsAffected()
	return int(n), err
}

// --- CallbackLookup ---

func (s *postgresStore) CreateCallbackLookup(ctx context.Context, lookup *CallbackLookup) error {
	const q = `
INSERT INTO discord_callback_lookups (short_id, full_data, expires_at)
VALUES ($1, $2, $3)
ON CONFLICT(short_id) DO UPDATE SET
	full_data=EXCLUDED.full_data, expires_at=EXCLUDED.expires_at`
	_, err := s.db.ExecContext(ctx, q,
		lookup.ShortID, lookup.FullData,
		lookup.ExpiresAt.UTC())
	return err
}

func (s *postgresStore) GetCallbackLookup(ctx context.Context, shortID string) (*CallbackLookup, error) {
	const q = `SELECT short_id, full_data, expires_at FROM discord_callback_lookups WHERE short_id = $1`
	row := s.db.QueryRowContext(ctx, q, shortID)

	var cl CallbackLookup
	err := row.Scan(&cl.ShortID, &cl.FullData, &cl.ExpiresAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &cl, nil
}

func (s *postgresStore) DeleteExpiredCallbacks(ctx context.Context) (int, error) {
	result, err := s.db.ExecContext(ctx, `DELETE FROM discord_callback_lookups WHERE expires_at < NOW()`)
	if err != nil {
		return 0, err
	}
	n, err := result.RowsAffected()
	return int(n), err
}

// --- NotificationPref ---

func (s *postgresStore) SetNotificationPref(ctx context.Context, pref *NotificationPref) error {
	const q = `
INSERT INTO discord_notification_prefs (discord_user_id, project_id, agent_slug, enabled, updated_at)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT(discord_user_id, project_id, agent_slug) DO UPDATE SET
	enabled=EXCLUDED.enabled, updated_at=EXCLUDED.updated_at`
	_, err := s.db.ExecContext(ctx, q,
		pref.DiscordUserID, pref.ProjectID, pref.AgentSlug,
		pref.Enabled, pref.UpdatedAt.UTC())
	return err
}

func (s *postgresStore) GetNotificationPrefs(ctx context.Context, discordUserID, projectID string) ([]*NotificationPref, error) {
	const q = `SELECT discord_user_id, project_id, agent_slug, enabled, updated_at FROM discord_notification_prefs WHERE discord_user_id = $1 AND project_id = $2`
	rows, err := s.db.QueryContext(ctx, q, discordUserID, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var prefs []*NotificationPref
	for rows.Next() {
		var p NotificationPref
		if err := rows.Scan(&p.DiscordUserID, &p.ProjectID, &p.AgentSlug, &p.Enabled, &p.UpdatedAt); err != nil {
			return nil, err
		}
		prefs = append(prefs, &p)
	}
	return prefs, rows.Err()
}

func (s *postgresStore) GetAllNotificationPrefs(ctx context.Context) ([]*NotificationPref, error) {
	const q = `SELECT discord_user_id, project_id, agent_slug, enabled, updated_at FROM discord_notification_prefs`
	rows, err := s.db.QueryContext(ctx, q)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var prefs []*NotificationPref
	for rows.Next() {
		var p NotificationPref
		if err := rows.Scan(&p.DiscordUserID, &p.ProjectID, &p.AgentSlug, &p.Enabled, &p.UpdatedAt); err != nil {
			return nil, err
		}
		prefs = append(prefs, &p)
	}
	return prefs, rows.Err()
}

func (s *postgresStore) countTable(ctx context.Context, logicalTable string) (int, error) {
	var q string
	switch logicalTable {
	case "channel_links":
		q = `SELECT COUNT(*) FROM discord_channel_links`
	case "user_mappings":
		q = `SELECT COUNT(*) FROM discord_user_mappings`
	case "thread_defaults":
		q = `SELECT COUNT(*) FROM discord_thread_defaults`
	case "notification_prefs":
		q = `SELECT COUNT(*) FROM discord_notification_prefs`
	case "conversation_context":
		q = `SELECT COUNT(*) FROM discord_conversation_context`
	default:
		return 0, fmt.Errorf("unsupported postgres migration table %q", logicalTable)
	}
	var n int
	if err := s.db.QueryRowContext(ctx, q).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

// --- scan helpers ---

func pgScanChannelLink(row *sql.Row) (*ChannelLink, error) {
	var link ChannelLink
	err := row.Scan(&link.ChannelID, &link.GuildID, &link.GuildName, &link.ProjectID, &link.ProjectSlug,
		&link.DefaultAgent, &link.LinkedBy, &link.LinkedAt, &link.Active, &link.ShowAgentToAgent,
		&link.ShowStateChanges, &link.NotifyInGroup, &link.ChatOnly)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &link, nil
}

func pgScanChannelLinks(rows *sql.Rows) ([]*ChannelLink, error) {
	var links []*ChannelLink
	for rows.Next() {
		var link ChannelLink
		err := rows.Scan(&link.ChannelID, &link.GuildID, &link.GuildName, &link.ProjectID, &link.ProjectSlug,
			&link.DefaultAgent, &link.LinkedBy, &link.LinkedAt, &link.Active, &link.ShowAgentToAgent,
			&link.ShowStateChanges, &link.NotifyInGroup, &link.ChatOnly)
		if err != nil {
			return nil, err
		}
		links = append(links, &link)
	}
	return links, rows.Err()
}

// --- Advisory locks ---

// TryAdvisoryLock acquires a session-scoped advisory lock on a dedicated
// connection pinned from the pool. The lock stays alive as long as the
// connection lives. Mirrors the hub pattern in pkg/store/entadapter/locking.go.
func (s *postgresStore) TryAdvisoryLock(ctx context.Context, key int64) (bool, *AdvisoryLockHandle, error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return false, nil, fmt.Errorf("advisory lock: acquiring connection: %w", err)
	}

	var acquired bool
	if err := conn.QueryRowContext(ctx, "SELECT pg_try_advisory_lock($1)", key).Scan(&acquired); err != nil {
		conn.Close()
		return false, nil, fmt.Errorf("advisory lock: pg_try_advisory_lock(%d): %w", key, err)
	}

	if !acquired {
		conn.Close()
		return false, nil, nil
	}

	handle := NewAdvisoryLockHandle(
		func() error {
			unlockCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, unlockErr := conn.ExecContext(unlockCtx, "SELECT pg_advisory_unlock($1)", key)
			closeErr := conn.Close()
			if unlockErr != nil {
				return fmt.Errorf("advisory lock: pg_advisory_unlock(%d): %w", key, unlockErr)
			}
			return closeErr
		},
		func(ctx context.Context) error {
			return conn.PingContext(ctx)
		},
	)
	return true, handle, nil
}

func pgScanUserMapping(row *sql.Row) (*DiscordUserMapping, error) {
	var m DiscordUserMapping
	err := row.Scan(&m.DiscordUserID, &m.DiscordUsername, &m.ScionUserID, &m.ScionEmail, &m.LinkedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &m, nil
}
