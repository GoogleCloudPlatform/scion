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

//go:build !no_sqlite

package webchat

import (
	"database/sql"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtestutil"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/require"
)

// sqliteIndexExists checks whether a named index exists in the database.
func sqliteIndexExists(db *sql.DB, indexName string) bool {
	var count int
	err := db.QueryRow(
		"SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name=?",
		indexName,
	).Scan(&count)
	return err == nil && count > 0
}

// pgIndexExists checks whether a named index exists in the current schema
// (Postgres).
func pgIndexExists(db *sql.DB, indexName string) bool {
	var count int
	err := db.QueryRow(
		"SELECT COUNT(*) FROM pg_indexes WHERE schemaname=current_schema() AND indexname=$1",
		indexName,
	).Scan(&count)
	return err == nil && count > 0
}

// pgDropWebchatTables drops all webchat_* tables so each test starts clean.
func pgDropWebchatTables(t *testing.T, db *sql.DB) {
	t.Helper()
	tables := []string{
		"webchat_reaction_event",
		"webchat_message_recipient",
		"webchat_message_reaction_rev",
		"webchat_message_reaction",
		"webchat_mention",
		"webchat_message_star",
		"webchat_scheduled_message",
		"webchat_message_ext",
		"webchat_message_attachment",
		"webchat_attachment",
		"webchat_migrations",
		"webchat_dm",
		"webchat_user_prefs",
		"webchat_read_state",
		"webchat_topic",
		"webchat_thread_prefs",
		"webchat_conversation_context",
		"webchat_thread",
	}
	for _, tbl := range tables {
		_, _ = db.Exec("DROP TABLE IF EXISTS " + tbl + " CASCADE")
	}
}

// newEntWebChatStore opens a webchat store on the ent-migrated test store's
// database, as the hub does in production.
func newEntWebChatStore(t *testing.T) (*SqliteWebChatStore, store.Store, *sql.DB) {
	t.Helper()
	s, err := hubtestutil.OpenMigratedTestStore(t)
	if err != nil {
		t.Fatalf("failed to create test store: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	dbp, ok := s.(interface{ DB() *sql.DB })
	require.True(t, ok, "test store must expose DB()")
	db := dbp.DB()
	wcs := NewWebChatStore(db, "sqlite").(*SqliteWebChatStore)
	require.NoError(t, wcs.Init())
	return wcs, s, db
}
