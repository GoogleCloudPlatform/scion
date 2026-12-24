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
	"context"
	"database/sql"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTopicCreatedByKind_RoundTripAndNormalization(t *testing.T) {
	st, db := newTestWebChatStoreV2(t)
	defer db.Close() //nolint:errcheck

	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	cases := []struct {
		id       string
		name     string
		inKind   string
		wantKind string
	}{
		{"t-agent", "agent-thread", TopicCreatorAgent, TopicCreatorAgent},
		{"t-user", "user-thread", TopicCreatorUser, TopicCreatorUser},
		{"t-empty", "empty-thread", "", TopicCreatorUnknown},
		{"t-bogus", "bogus-thread", "admin", TopicCreatorUnknown},
	}
	for _, tc := range cases {
		require.NoError(t, st.CreateTopic(ctx, WebChatTopic{
			ID:             tc.id,
			ProjectID:      "proj-1",
			Name:           tc.name,
			CreatedBy:      "creator-" + tc.id,
			CreatedByKind:  tc.inKind,
			CreatedAt:      now,
			LastActivityAt: now,
		}))
	}

	// Verify GetTopic, GetTopicIncludingDeleted, ListTopics, ListTopicsIncludingDeleted,
	// ListTopicsIncludingDeletedForProjects, and ListTopicsByProjects all scan created_by_kind.
	for _, tc := range cases {
		got, err := st.GetTopic(ctx, tc.id)
		require.NoError(t, err)
		require.NotNil(t, got)
		assert.Equal(t, tc.wantKind, got.CreatedByKind, "GetTopic %s", tc.id)

		gotInc, err := st.GetTopicIncludingDeleted(ctx, tc.id)
		require.NoError(t, err)
		require.NotNil(t, gotInc)
		assert.Equal(t, tc.wantKind, gotInc.CreatedByKind, "GetTopicIncludingDeleted %s", tc.id)
	}

	listed, err := st.ListTopics(ctx, "proj-1")
	require.NoError(t, err)
	require.Len(t, listed, len(cases))
	byID := make(map[string]WebChatTopic, len(listed))
	for _, item := range listed {
		byID[item.ID] = item
	}
	for _, tc := range cases {
		assert.Equal(t, tc.wantKind, byID[tc.id].CreatedByKind, "ListTopics %s", tc.id)
	}

	listedInc, err := st.ListTopicsIncludingDeleted(ctx, "proj-1")
	require.NoError(t, err)
	require.Len(t, listedInc, len(cases))
	for _, item := range listedInc {
		assert.Equal(t, byID[item.ID].CreatedByKind, item.CreatedByKind, "ListTopicsIncludingDeleted %s", item.ID)
	}

	byProjMap, err := st.ListTopicsIncludingDeletedForProjects(ctx, []string{"proj-1"})
	require.NoError(t, err)
	require.Len(t, byProjMap["proj-1"], len(cases))
	for _, item := range byProjMap["proj-1"] {
		assert.Equal(t, byID[item.ID].CreatedByKind, item.CreatedByKind, "ListTopicsIncludingDeletedForProjects %s", item.ID)
	}

	byProjs, err := st.ListTopicsByProjects(ctx, []string{"proj-1"})
	require.NoError(t, err)
	require.Len(t, byProjs, len(cases))
	for _, item := range byProjs {
		assert.Equal(t, byID[item.ID].CreatedByKind, item.CreatedByKind, "ListTopicsByProjects %s", item.ID)
	}
}

func TestTopicCreatedByKind_EnsureGeneralTopicAndPromoteDM(t *testing.T) {
	st, db := newTestWebChatStoreV2(t)
	defer db.Close() //nolint:errcheck

	ctx := context.Background()

	// EnsureGeneralTopic with a user ID writes "user".
	genUserID, created, err := st.EnsureGeneralTopic(ctx, "proj-user", "user-123")
	require.NoError(t, err)
	require.True(t, created)
	genUser, err := st.GetTopic(ctx, genUserID)
	require.NoError(t, err)
	require.NotNil(t, genUser)
	assert.Equal(t, TopicCreatorUser, genUser.CreatedByKind)

	// EnsureGeneralTopic with "system" or empty writes "unknown".
	genSysID, created, err := st.EnsureGeneralTopic(ctx, "proj-sys", "system")
	require.NoError(t, err)
	require.True(t, created)
	genSys, err := st.GetTopic(ctx, genSysID)
	require.NoError(t, err)
	require.NotNil(t, genSys)
	assert.Equal(t, TopicCreatorUnknown, genSys.CreatedByKind)

	// PromoteDM re-keys rows in messages, so seed a minimal messages table.
	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS messages (
		id TEXT PRIMARY KEY,
		conversation_id TEXT,
		conversation_key TEXT,
		project_id TEXT
	)`)
	require.NoError(t, err)

	// PromoteDM persists CreatedByKind (normalized).
	now := time.Now().UTC().Truncate(time.Second)
	promoted, err := st.PromoteDM(ctx, WebChatTopic{
		ID:             "topic-promoted",
		ProjectID:      "proj-user",
		Name:           "promoted-dm",
		CreatedBy:      "user-123",
		CreatedByKind:  TopicCreatorUser,
		CreatedAt:      now,
		LastActivityAt: now,
	}, PromoteKeys{DMKey: "dm:agent:a1:user:user-123"})
	require.NoError(t, err)
	assert.Equal(t, TopicCreatorUser, promoted.CreatedByKind)

	gotPromoted, err := st.GetTopic(ctx, "topic-promoted")
	require.NoError(t, err)
	require.NotNil(t, gotPromoted)
	assert.Equal(t, TopicCreatorUser, gotPromoted.CreatedByKind)
}

func TestTopicCreatedByKind_SQLiteUpgradeMigrationDefaultsExistingRowsToUnknown(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	require.NoError(t, err)
	defer db.Close() //nolint:errcheck
	db.SetMaxOpenConns(1)

	// Create a legacy webchat_topic table without the created_by_kind column.
	_, err = db.Exec(`
CREATE TABLE webchat_topic (
    id              TEXT PRIMARY KEY,
    project_id      TEXT NOT NULL,
    name            TEXT NOT NULL,
    is_general      INTEGER NOT NULL DEFAULT 0,
    default_agent   TEXT,
    conversation_id TEXT,
    created_by      TEXT NOT NULL,
    created_at      TEXT NOT NULL,
    last_message_id TEXT,
    last_activity_at TEXT,
    deleted_at      TEXT
);
`)
	require.NoError(t, err)

	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err = db.Exec(
		`INSERT INTO webchat_topic (id, project_id, name, is_general, created_by, created_at) VALUES (?, ?, ?, 0, ?, ?)`,
		"legacy-topic-1", "proj-legacy", "old-thread", "agent-uuid-legacy", now,
	)
	require.NoError(t, err)

	// Initialize store — runs addTopicCreatedByKind migration.
	st := NewWebChatStore(db, "sqlite")
	require.NoError(t, st.Init())

	got, err := st.GetTopic(context.Background(), "legacy-topic-1")
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "agent-uuid-legacy", got.CreatedBy)
	assert.Equal(t, TopicCreatorUnknown, got.CreatedByKind, "pre-upgrade row must default to unknown")

	// Re-running Init must be idempotent.
	require.NoError(t, st.Init())
}

func TestTopicCreatedByKind_PostgresDDLAndQueryParity(t *testing.T) {
	srcBytes, err := os.ReadFile("webchannel_store_postgres.go")
	require.NoError(t, err)
	src := string(srcBytes)

	assert.Contains(t, src, "created_by_kind TEXT NOT NULL DEFAULT 'unknown'",
		"Postgres DDL must define created_by_kind NOT NULL DEFAULT 'unknown'")
	assert.Contains(t, src, "ALTER TABLE webchat_topic ADD COLUMN IF NOT EXISTS created_by_kind TEXT NOT NULL DEFAULT 'unknown'",
		"Postgres migration must add created_by_kind idempotently")
	// All 9 topic SELECT statements (6 unaliased + 3 t.-aliased) and all 3 INSERT statements must include created_by_kind alongside created_by.
	assert.Equal(t, 12, strings.Count(src, "created_by, created_by_kind, created_at")+strings.Count(src, "t.created_by, t.created_by_kind, t.created_at"),
		"all 9 Postgres webchat_topic SELECTs and 3 INSERTs must include created_by_kind")
	// No SELECT or INSERT should still have created_by immediately followed by created_at.
	assert.Equal(t, 0, strings.Count(src, "created_by, created_at")+strings.Count(src, "t.created_by, t.created_at"),
		"no Postgres webchat_topic query should omit created_by_kind")
}
