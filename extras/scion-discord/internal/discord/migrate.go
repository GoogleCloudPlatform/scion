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
	"fmt"
	"log/slog"
)

// TableMigrationCount holds the verified source and target row counts for a
// single migrated table.
type TableMigrationCount struct {
	SourceTable string
	TargetTable string
	SourceCount int
	TargetCount int
}

// SkippedTable records an ephemeral table intentionally omitted from migration.
type SkippedTable struct {
	SourceTable string
	TargetTable string
	Reason      string
}

// MigrationReport summarizes the outcome of a SQLite-to-Postgres migration.
type MigrationReport struct {
	Tables  []TableMigrationCount
	Skipped []SkippedTable
}

type tableCounter interface {
	Store
	countTable(ctx context.Context, logicalTable string) (int, error)
}

type migrationTableSpec struct {
	logical string
	srcName string
	dstName string
}

var migratedTables = []migrationTableSpec{
	{logical: "channel_links", srcName: "channel_links", dstName: "discord_channel_links"},
	{logical: "user_mappings", srcName: "user_mappings", dstName: "discord_user_mappings"},
	{logical: "thread_defaults", srcName: "thread_defaults", dstName: "discord_thread_defaults"},
	{logical: "notification_prefs", srcName: "notification_prefs", dstName: "discord_notification_prefs"},
	{logical: "conversation_context", srcName: "conversation_context", dstName: "discord_conversation_context"},
}

var skippedEphemeralTables = []SkippedTable{
	{
		SourceTable: "user_project_agents",
		TargetTable: "discord_user_project_agents",
		Reason:      "ephemeral 1h agent-list cache (repopulated automatically from hub)",
	},
	{
		SourceTable: "pending_ask_users",
		TargetTable: "discord_pending_ask_users",
		Reason:      "short-lived TTL-expiring interactive ask-user state",
	},
	{
		SourceTable: "callback_lookups",
		TargetTable: "discord_callback_lookups",
		Reason:      "short-lived TTL-expiring button callback lookup state",
	},
}

// MigrateSQLiteToPostgres copies durable Discord plugin state and routing
// context from a SQLite database into a Postgres database, then verifies
// per-table COUNT(*) equality between source and target.
//
// The source SQLite file is opened strictly read-only (mode=ro, query_only=1)
// and is never modified. Writes to Postgres use ON CONFLICT DO UPDATE upsert
// semantics, so re-running against the same target is idempotent.
//
// Ephemeral cache and TTL-expiring tables (user_project_agents,
// pending_ask_users, callback_lookups) are intentionally skipped and reported
// in MigrationReport.Skipped.
func MigrateSQLiteToPostgres(ctx context.Context, sqlitePath, postgresURL string, log *slog.Logger) (*MigrationReport, error) {
	if log == nil {
		log = slog.Default()
	}

	srcStore, err := NewSQLiteStoreReadOnly(sqlitePath)
	if err != nil {
		return nil, fmt.Errorf("open source sqlite: %w", err)
	}
	defer func() { _ = srcStore.Close() }()

	dstStore, err := NewPostgresStore(postgresURL)
	if err != nil {
		return nil, fmt.Errorf("open target postgres: %w", err)
	}
	defer func() { _ = dstStore.Close() }()

	src, ok := srcStore.(tableCounter)
	if !ok {
		return nil, fmt.Errorf("source store does not support table row counting")
	}
	dst, ok := dstStore.(tableCounter)
	if !ok {
		return nil, fmt.Errorf("target store does not support table row counting")
	}

	return migrateStores(ctx, src, dst, log)
}

func migrateStores(ctx context.Context, src, dst tableCounter, log *slog.Logger) (*MigrationReport, error) {
	if log == nil {
		log = slog.Default()
	}

	// 1. Channel links (durable)
	links, err := src.GetAllChannelLinks(ctx)
	if err != nil {
		return nil, fmt.Errorf("read channel_links: %w", err)
	}
	for _, link := range links {
		if err := dst.CreateChannelLink(ctx, link); err != nil {
			return nil, fmt.Errorf("write channel_link channel_id=%s: %w", link.ChannelID, err)
		}
	}

	// 2. User mappings (durable)
	mappings, err := src.GetAllUserMappings(ctx)
	if err != nil {
		return nil, fmt.Errorf("read user_mappings: %w", err)
	}
	for _, m := range mappings {
		if err := dst.CreateUserMapping(ctx, m); err != nil {
			return nil, fmt.Errorf("write user_mapping discord_user_id=%s: %w", m.DiscordUserID, err)
		}
	}

	// 3. Thread defaults (durable)
	threadDefaults, err := src.GetAllThreadDefaults(ctx)
	if err != nil {
		return nil, fmt.Errorf("read thread_defaults: %w", err)
	}
	for _, td := range threadDefaults {
		if err := dst.SetThreadDefault(ctx, td.ChannelID, td.ThreadID, td.AgentSlug); err != nil {
			return nil, fmt.Errorf("write thread_default channel_id=%s thread_id=%s: %w", td.ChannelID, td.ThreadID, err)
		}
	}

	// 4. Notification preferences (durable)
	prefs, err := src.GetAllNotificationPrefs(ctx)
	if err != nil {
		return nil, fmt.Errorf("read notification_prefs: %w", err)
	}
	for _, p := range prefs {
		if err := dst.SetNotificationPref(ctx, p); err != nil {
			return nil, fmt.Errorf("write notification_pref discord_user_id=%s project_id=%s agent_slug=%s: %w",
				p.DiscordUserID, p.ProjectID, p.AgentSlug, err)
		}
	}

	// 5. Conversation context (semi-ephemeral routing context)
	contexts, err := src.GetAllConversationContexts(ctx)
	if err != nil {
		return nil, fmt.Errorf("read conversation_context: %w", err)
	}
	for _, cc := range contexts {
		if err := dst.SetConversationContext(ctx, cc); err != nil {
			return nil, fmt.Errorf("write conversation_context discord_user_id=%s project_id=%s agent_slug=%s: %w",
				cc.DiscordUserID, cc.ProjectID, cc.AgentSlug, err)
		}
	}

	// Log explicitly skipped ephemeral/transient tables.
	skipped := make([]SkippedTable, len(skippedEphemeralTables))
	copy(skipped, skippedEphemeralTables)
	for _, s := range skipped {
		log.Info("Skipping ephemeral table",
			"source_table", s.SourceTable,
			"target_table", s.TargetTable,
			"reason", s.Reason)
	}

	// Verify COUNT(*) on source and target for every copied table.
	report := &MigrationReport{
		Tables:  make([]TableMigrationCount, 0, len(migratedTables)),
		Skipped: skipped,
	}
	for _, tbl := range migratedTables {
		srcCount, err := src.countTable(ctx, tbl.logical)
		if err != nil {
			return nil, fmt.Errorf("count source table %s: %w", tbl.srcName, err)
		}
		dstCount, err := dst.countTable(ctx, tbl.logical)
		if err != nil {
			return nil, fmt.Errorf("count target table %s: %w", tbl.dstName, err)
		}
		report.Tables = append(report.Tables, TableMigrationCount{
			SourceTable: tbl.srcName,
			TargetTable: tbl.dstName,
			SourceCount: srcCount,
			TargetCount: dstCount,
		})
		if srcCount != dstCount {
			return report, fmt.Errorf("row count mismatch for %s -> %s: source=%d target=%d",
				tbl.srcName, tbl.dstName, srcCount, dstCount)
		}
	}

	return report, nil
}
