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

//go:build integration

package discord

import (
	"context"
	"database/sql"
	"io"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func cleanDiscordPostgresTables(t *testing.T, pgURL string) {
	t.Helper()
	// Ensure tables exist via NewPostgresStore before truncating.
	st, err := NewPostgresStore(pgURL)
	require.NoError(t, err)
	require.NoError(t, st.Close())

	db, err := sql.Open("pgx", pgURL)
	require.NoError(t, err)
	defer func() { _ = db.Close() }()

	tables := []string{
		"discord_channel_links",
		"discord_user_mappings",
		"discord_thread_defaults",
		"discord_notification_prefs",
		"discord_conversation_context",
		"discord_user_project_agents",
		"discord_pending_ask_users",
		"discord_callback_lookups",
	}
	for _, tbl := range tables {
		_, err := db.Exec("DELETE FROM " + tbl)
		require.NoError(t, err, "clean table %s", tbl)
	}
}

func TestMigrateSQLiteToPostgres(t *testing.T) {
	pgURL := testPostgresURL(t)
	ctx := context.Background()

	// Seed a throwaway SQLite database with all copied and skipped tables.
	sqlitePath := filepath.Join(t.TempDir(), "discord_migrate_test.db")
	src, err := NewSQLiteStore(sqlitePath)
	require.NoError(t, err)

	now := time.Now().UTC().Truncate(time.Second)

	require.NoError(t, src.CreateChannelLink(ctx, &ChannelLink{
		ChannelID:        "1001",
		GuildID:          "g-1",
		GuildName:        "Engineering",
		ProjectID:        "proj-1",
		ProjectSlug:      "core",
		DefaultAgent:     "coder",
		LinkedBy:         "u-1",
		LinkedAt:         now,
		Active:           true,
		ShowAgentToAgent: true,
		ShowStateChanges: true,
		NotifyInGroup:    false,
		ChatOnly:         true,
	}))
	require.NoError(t, src.CreateChannelLink(ctx, &ChannelLink{
		ChannelID: "1002",
		GuildID:   "g-2",
		ProjectID: "proj-2",
		LinkedAt:  now,
		Active:    false,
	}))

	require.NoError(t, src.CreateUserMapping(ctx, &DiscordUserMapping{
		DiscordUserID:   "u-1",
		DiscordUsername: "alice",
		ScionUserID:     "scion-1",
		ScionEmail:      "alice@example.com",
		LinkedAt:        now,
	}))
	require.NoError(t, src.CreateUserMapping(ctx, &DiscordUserMapping{
		DiscordUserID:   "u-2",
		DiscordUsername: "bob",
		ScionUserID:     "scion-2",
		ScionEmail:      "bob@example.com",
		LinkedAt:        now,
	}))

	require.NoError(t, src.SetThreadDefault(ctx, "1001", "thread-1", "reviewer"))
	require.NoError(t, src.SetThreadDefault(ctx, "1001", "thread-2", "planner"))

	require.NoError(t, src.SetNotificationPref(ctx, &NotificationPref{
		DiscordUserID: "u-1",
		ProjectID:     "proj-1",
		AgentSlug:     "coder",
		Enabled:       true,
		UpdatedAt:     now,
	}))
	require.NoError(t, src.SetNotificationPref(ctx, &NotificationPref{
		DiscordUserID: "u-1",
		ProjectID:     "proj-1",
		AgentSlug:     "reviewer",
		Enabled:       false,
		UpdatedAt:     now,
	}))

	require.NoError(t, src.SetConversationContext(ctx, &ConversationContext{
		DiscordUserID: "u-1",
		ProjectID:     "proj-1",
		AgentSlug:     "coder",
		LastChannelID: "1001",
		LastMessageAt: now,
	}))

	// Seed ephemeral tables to verify they are skipped.
	require.NoError(t, src.SetProjectAgents(ctx, &ProjectAgents{
		User:        "alice@example.com",
		ProjectID:   "proj-1",
		AgentSlugs:  []string{"coder"},
		RefreshedAt: now,
	}))
	require.NoError(t, src.CreatePendingAskUser(ctx, &PendingAskUser{
		RequestID: "ask-1",
		MessageID: "msg-1",
		ChannelID: "1001",
		AgentSlug: "coder",
		ProjectID: "proj-1",
		Choices:   []string{"ok"},
		ExpiresAt: now.Add(time.Hour),
	}))
	require.NoError(t, src.CreateCallbackLookup(ctx, &CallbackLookup{
		ShortID:   "short-1",
		FullData:  "data",
		ExpiresAt: now.Add(time.Hour),
	}))
	require.NoError(t, src.Close())

	cleanDiscordPostgresTables(t, pgURL)
	t.Cleanup(func() { cleanDiscordPostgresTables(t, pgURL) })

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	report, err := MigrateSQLiteToPostgres(ctx, sqlitePath, pgURL, log)
	require.NoError(t, err)

	assert.Equal(t, []TableMigrationCount{
		{SourceTable: "channel_links", TargetTable: "discord_channel_links", SourceCount: 2, TargetCount: 2},
		{SourceTable: "user_mappings", TargetTable: "discord_user_mappings", SourceCount: 2, TargetCount: 2},
		{SourceTable: "thread_defaults", TargetTable: "discord_thread_defaults", SourceCount: 2, TargetCount: 2},
		{SourceTable: "notification_prefs", TargetTable: "discord_notification_prefs", SourceCount: 2, TargetCount: 2},
		{SourceTable: "conversation_context", TargetTable: "discord_conversation_context", SourceCount: 1, TargetCount: 1},
	}, report.Tables)
	assert.Len(t, report.Skipped, 3)

	// Spot-check data in Postgres.
	dst, err := NewPostgresStore(pgURL)
	require.NoError(t, err)
	defer func() { _ = dst.Close() }()

	link, err := dst.GetChannelLink(ctx, "1001")
	require.NoError(t, err)
	require.NotNil(t, link)
	assert.Equal(t, "Engineering", link.GuildName)
	assert.Equal(t, "core", link.ProjectSlug)
	assert.Equal(t, "coder", link.DefaultAgent)
	assert.True(t, link.Active)
	assert.True(t, link.ShowAgentToAgent)
	assert.True(t, link.ShowStateChanges)
	assert.False(t, link.NotifyInGroup)
	assert.True(t, link.ChatOnly)
	assert.True(t, link.LinkedAt.Equal(now))

	mapping, err := dst.GetUserMappingByEmail(ctx, "alice@example.com")
	require.NoError(t, err)
	require.NotNil(t, mapping)
	assert.Equal(t, "u-1", mapping.DiscordUserID)
	assert.Equal(t, "alice", mapping.DiscordUsername)
	assert.Equal(t, "scion-1", mapping.ScionUserID)
	assert.True(t, mapping.LinkedAt.Equal(now))

	td, err := dst.GetThreadDefault(ctx, "1001", "thread-1")
	require.NoError(t, err)
	assert.Equal(t, "reviewer", td)

	allTDs, err := dst.GetAllThreadDefaults(ctx)
	require.NoError(t, err)
	assert.Len(t, allTDs, 2)

	allPrefs, err := dst.GetAllNotificationPrefs(ctx)
	require.NoError(t, err)
	assert.Len(t, allPrefs, 2)

	cc, err := dst.GetConversationContext(ctx, "u-1", "proj-1", "coder")
	require.NoError(t, err)
	require.NotNil(t, cc)
	assert.Equal(t, "1001", cc.LastChannelID)
	assert.True(t, cc.LastMessageAt.Equal(now))

	// Ephemeral tables must remain empty.
	pa, err := dst.GetProjectAgents(ctx, "alice@example.com", "proj-1")
	require.NoError(t, err)
	assert.Nil(t, pa)
	ask, err := dst.GetPendingAskUser(ctx, "ask-1")
	require.NoError(t, err)
	assert.Nil(t, ask)
	cb, err := dst.GetCallbackLookup(ctx, "short-1")
	require.NoError(t, err)
	assert.Nil(t, cb)

	// Idempotency: running migration a second time succeeds with identical counts.
	report2, err := MigrateSQLiteToPostgres(ctx, sqlitePath, pgURL, log)
	require.NoError(t, err)
	assert.Equal(t, report.Tables, report2.Tables)

	// Row-count verification failure: inserting an extra row in Postgres causes
	// source vs target COUNT(*) mismatch.
	require.NoError(t, dst.CreateChannelLink(ctx, &ChannelLink{
		ChannelID: "9999",
		GuildID:   "g-extra",
		ProjectID: "proj-extra",
		LinkedAt:  now,
		Active:    true,
	}))
	_, err = MigrateSQLiteToPostgres(ctx, sqlitePath, pgURL, log)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "row count mismatch")
	assert.Contains(t, err.Error(), "discord_channel_links")
}
