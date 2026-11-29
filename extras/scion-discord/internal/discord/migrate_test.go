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

package discord

import (
	"context"
	"database/sql"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewSQLiteStoreReadOnly(t *testing.T) {
	ctx := context.Background()

	t.Run("missing file fails without creating it", func(t *testing.T) {
		missing := filepath.Join(t.TempDir(), "does-not-exist.db")
		_, err := NewSQLiteStoreReadOnly(missing)
		require.Error(t, err)
		_, statErr := os.Stat(missing)
		assert.True(t, os.IsNotExist(statErr), "read-only open must not create a missing file")
	})

	t.Run("directory path fails", func(t *testing.T) {
		_, err := NewSQLiteStoreReadOnly(t.TempDir())
		require.Error(t, err)
	})

	t.Run("reads data and rejects writes across path formats", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "discord.db")
		rw, err := NewSQLiteStore(dbPath)
		require.NoError(t, err)
		require.NoError(t, rw.SetThreadDefault(ctx, "ch-1", "th-1", "coder"))
		require.NoError(t, rw.Close())

		for _, tc := range []struct {
			name string
			arg  string
		}{
			{name: "bare path", arg: dbPath},
			{name: "sqlite scheme", arg: "sqlite://" + dbPath},
			{name: "file URI", arg: "file:" + dbPath},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ro, err := NewSQLiteStoreReadOnly(tc.arg)
				require.NoError(t, err)
				defer func() { _ = ro.Close() }()

				slug, err := ro.GetThreadDefault(ctx, "ch-1", "th-1")
				require.NoError(t, err)
				assert.Equal(t, "coder", slug)

				err = ro.SetThreadDefault(ctx, "ch-1", "th-2", "reviewer")
				require.Error(t, err, "write on read-only store must fail")
			})
		}
	})
}

func TestMigrateStores_CopiesAllDurableAndContextTables(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	srcPath := filepath.Join(tmpDir, "src.db")
	dstPath := filepath.Join(tmpDir, "dst.db")

	srcRW, err := NewSQLiteStore(srcPath)
	require.NoError(t, err)

	now := time.Now().UTC().Truncate(time.Second)

	// 1. channel_links
	require.NoError(t, srcRW.CreateChannelLink(ctx, &ChannelLink{
		ChannelID:        "ch-1",
		GuildID:          "guild-1",
		GuildName:        "Acme Guild",
		ProjectID:        "proj-1",
		ProjectSlug:      "acme-proj",
		DefaultAgent:     "coder",
		LinkedBy:         "u-1",
		LinkedAt:         now,
		Active:           true,
		ShowAgentToAgent: true,
		ShowStateChanges: true,
		NotifyInGroup:    false,
		ChatOnly:         true,
	}))
	require.NoError(t, srcRW.CreateChannelLink(ctx, &ChannelLink{
		ChannelID: "ch-2",
		GuildID:   "guild-2",
		ProjectID: "proj-2",
		LinkedAt:  now,
		Active:    false,
	}))

	// 2. user_mappings
	require.NoError(t, srcRW.CreateUserMapping(ctx, &DiscordUserMapping{
		DiscordUserID:   "u-1",
		DiscordUsername: "alice",
		ScionUserID:     "scion-1",
		ScionEmail:      "alice@example.com",
		LinkedAt:        now,
	}))
	require.NoError(t, srcRW.CreateUserMapping(ctx, &DiscordUserMapping{
		DiscordUserID:   "u-2",
		DiscordUsername: "bob",
		ScionUserID:     "scion-2",
		ScionEmail:      "bob@example.com",
		LinkedAt:        now,
	}))

	// 3. thread_defaults
	require.NoError(t, srcRW.SetThreadDefault(ctx, "ch-1", "th-1", "reviewer"))

	// 4. notification_prefs
	require.NoError(t, srcRW.SetNotificationPref(ctx, &NotificationPref{
		DiscordUserID: "u-1",
		ProjectID:     "proj-1",
		AgentSlug:     "coder",
		Enabled:       true,
		UpdatedAt:     now,
	}))
	require.NoError(t, srcRW.SetNotificationPref(ctx, &NotificationPref{
		DiscordUserID: "u-1",
		ProjectID:     "proj-1",
		AgentSlug:     "reviewer",
		Enabled:       false,
		UpdatedAt:     now,
	}))

	// 5. conversation_context
	require.NoError(t, srcRW.SetConversationContext(ctx, &ConversationContext{
		DiscordUserID: "u-1",
		ProjectID:     "proj-1",
		AgentSlug:     "coder",
		LastChannelID: "ch-1",
		LastMessageAt: now,
	}))

	// Ephemeral tables that must be skipped.
	require.NoError(t, srcRW.SetProjectAgents(ctx, &ProjectAgents{
		User:        "alice@example.com",
		ProjectID:   "proj-1",
		AgentSlugs:  []string{"coder", "reviewer"},
		RefreshedAt: now,
	}))
	require.NoError(t, srcRW.CreatePendingAskUser(ctx, &PendingAskUser{
		RequestID: "req-1",
		MessageID: "msg-1",
		ChannelID: "ch-1",
		AgentSlug: "coder",
		ProjectID: "proj-1",
		Choices:   []string{"yes", "no"},
		ExpiresAt: now.Add(time.Hour),
	}))
	require.NoError(t, srcRW.CreateCallbackLookup(ctx, &CallbackLookup{
		ShortID:   "cb-1",
		FullData:  "payload",
		ExpiresAt: now.Add(time.Hour),
	}))
	require.NoError(t, srcRW.Close())

	srcRO, err := NewSQLiteStoreReadOnly(srcPath)
	require.NoError(t, err)
	defer func() { _ = srcRO.Close() }()

	dst, err := NewSQLiteStore(dstPath)
	require.NoError(t, err)
	defer func() { _ = dst.Close() }()

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	report, err := migrateStores(ctx, srcRO.(tableCounter), dst.(tableCounter), log)
	require.NoError(t, err)

	require.Len(t, report.Tables, 5)
	assert.Equal(t, []TableMigrationCount{
		{SourceTable: "channel_links", TargetTable: "discord_channel_links", SourceCount: 2, TargetCount: 2},
		{SourceTable: "user_mappings", TargetTable: "discord_user_mappings", SourceCount: 2, TargetCount: 2},
		{SourceTable: "thread_defaults", TargetTable: "discord_thread_defaults", SourceCount: 1, TargetCount: 1},
		{SourceTable: "notification_prefs", TargetTable: "discord_notification_prefs", SourceCount: 2, TargetCount: 2},
		{SourceTable: "conversation_context", TargetTable: "discord_conversation_context", SourceCount: 1, TargetCount: 1},
	}, report.Tables)
	require.Len(t, report.Skipped, 3)

	// Verify copied fields.
	link, err := dst.GetChannelLink(ctx, "ch-1")
	require.NoError(t, err)
	require.NotNil(t, link)
	assert.Equal(t, "Acme Guild", link.GuildName)
	assert.Equal(t, "acme-proj", link.ProjectSlug)
	assert.Equal(t, "coder", link.DefaultAgent)
	assert.True(t, link.Active)
	assert.True(t, link.ShowAgentToAgent)
	assert.True(t, link.ShowStateChanges)
	assert.False(t, link.NotifyInGroup)
	assert.True(t, link.ChatOnly)
	assert.True(t, link.LinkedAt.Equal(now))

	mappings, err := dst.GetAllUserMappings(ctx)
	require.NoError(t, err)
	assert.Len(t, mappings, 2)

	td, err := dst.GetThreadDefault(ctx, "ch-1", "th-1")
	require.NoError(t, err)
	assert.Equal(t, "reviewer", td)

	prefs, err := dst.GetAllNotificationPrefs(ctx)
	require.NoError(t, err)
	assert.Len(t, prefs, 2)

	cc, err := dst.GetConversationContext(ctx, "u-1", "proj-1", "coder")
	require.NoError(t, err)
	require.NotNil(t, cc)
	assert.Equal(t, "ch-1", cc.LastChannelID)
	assert.True(t, cc.LastMessageAt.Equal(now))

	// Verify ephemeral tables were NOT copied.
	pa, err := dst.GetProjectAgents(ctx, "alice@example.com", "proj-1")
	require.NoError(t, err)
	assert.Nil(t, pa)
	ask, err := dst.GetPendingAskUser(ctx, "req-1")
	require.NoError(t, err)
	assert.Nil(t, ask)
	cb, err := dst.GetCallbackLookup(ctx, "cb-1")
	require.NoError(t, err)
	assert.Nil(t, cb)

	// Verify idempotency on re-run.
	report2, err := migrateStores(ctx, srcRO.(tableCounter), dst.(tableCounter), log)
	require.NoError(t, err)
	assert.Equal(t, report.Tables, report2.Tables)
}

func TestMigrateStores_LegacySQLiteSchemaWithoutOptionalColumns(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	srcPath := filepath.Join(tmpDir, "legacy.db")
	dstPath := filepath.Join(tmpDir, "dst.db")

	// Create an older SQLite DB lacking guild_name and show_state_changes on channel_links.
	rawDB, err := sql.Open("sqlite", srcPath)
	require.NoError(t, err)
	now := time.Now().UTC().Truncate(time.Second).Format(time.RFC3339)
	_, err = rawDB.Exec(`
CREATE TABLE channel_links (
	channel_id TEXT PRIMARY KEY,
	guild_id TEXT NOT NULL,
	project_id TEXT NOT NULL,
	project_slug TEXT NOT NULL DEFAULT '',
	default_agent TEXT NOT NULL DEFAULT '',
	linked_by TEXT NOT NULL DEFAULT '',
	linked_at TEXT NOT NULL,
	active INTEGER NOT NULL DEFAULT 1,
	show_agent_to_agent INTEGER NOT NULL DEFAULT 0,
	notify_in_group INTEGER NOT NULL DEFAULT 1,
	chat_only INTEGER NOT NULL DEFAULT 0
);
INSERT INTO channel_links (channel_id, guild_id, project_id, project_slug, default_agent, linked_by, linked_at, active, show_agent_to_agent, notify_in_group, chat_only)
VALUES ('ch-old', 'g-old', 'p-old', 'old-proj', 'agent-a', 'u-old', ?, 1, 0, 1, 0);
CREATE TABLE user_mappings (discord_user_id TEXT PRIMARY KEY, discord_username TEXT NOT NULL DEFAULT '', scion_user_id TEXT NOT NULL DEFAULT '', scion_email TEXT NOT NULL DEFAULT '', linked_at TEXT NOT NULL);
CREATE TABLE thread_defaults (channel_id TEXT NOT NULL, thread_id TEXT NOT NULL, agent_slug TEXT NOT NULL, PRIMARY KEY (channel_id, thread_id));
CREATE TABLE notification_prefs (discord_user_id TEXT NOT NULL, project_id TEXT NOT NULL, agent_slug TEXT NOT NULL, enabled INTEGER NOT NULL DEFAULT 1, updated_at TEXT NOT NULL, PRIMARY KEY (discord_user_id, project_id, agent_slug));
CREATE TABLE conversation_context (discord_user_id TEXT NOT NULL, project_id TEXT NOT NULL, agent_slug TEXT NOT NULL, last_channel_id TEXT NOT NULL, last_message_at TEXT NOT NULL, PRIMARY KEY (discord_user_id, project_id, agent_slug));
`, now)
	require.NoError(t, err)
	require.NoError(t, rawDB.Close())

	srcRO, err := NewSQLiteStoreReadOnly(srcPath)
	require.NoError(t, err)
	defer func() { _ = srcRO.Close() }()

	dst, err := NewSQLiteStore(dstPath)
	require.NoError(t, err)
	defer func() { _ = dst.Close() }()

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	report, err := migrateStores(ctx, srcRO.(tableCounter), dst.(tableCounter), log)
	require.NoError(t, err)
	assert.Equal(t, 1, report.Tables[0].SourceCount)
	assert.Equal(t, 1, report.Tables[0].TargetCount)

	link, err := dst.GetChannelLink(ctx, "ch-old")
	require.NoError(t, err)
	require.NotNil(t, link)
	assert.Equal(t, "", link.GuildName)
	assert.False(t, link.ShowStateChanges)
	assert.Equal(t, "old-proj", link.ProjectSlug)
}

func TestMigrateStores_RowCountMismatchFails(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	srcPath := filepath.Join(tmpDir, "src.db")
	dstPath := filepath.Join(tmpDir, "dst.db")

	srcRW, err := NewSQLiteStore(srcPath)
	require.NoError(t, err)
	require.NoError(t, srcRW.SetThreadDefault(ctx, "ch-1", "th-1", "coder"))
	require.NoError(t, srcRW.Close())

	srcRO, err := NewSQLiteStoreReadOnly(srcPath)
	require.NoError(t, err)
	defer func() { _ = srcRO.Close() }()

	dst, err := NewSQLiteStore(dstPath)
	require.NoError(t, err)
	defer func() { _ = dst.Close() }()

	// Seed an extra row in destination so target COUNT(*) > source COUNT(*).
	require.NoError(t, dst.SetThreadDefault(ctx, "ch-extra", "th-extra", "other"))

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	report, err := migrateStores(ctx, srcRO.(tableCounter), dst.(tableCounter), log)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "row count mismatch")
	assert.Contains(t, err.Error(), "thread_defaults")
	require.NotNil(t, report)
}
