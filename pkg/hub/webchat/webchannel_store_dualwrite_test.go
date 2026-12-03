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
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtestutil"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// countConversations returns the number of rows in the conversations table.
func countConversations(t *testing.T, db *sql.DB) int {
	t.Helper()
	var n int
	require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM conversations").Scan(&n))
	return n
}

// ---------------------------------------------------------------------------
// TestCreateTopic_DualWrite_WritesConversation
// ---------------------------------------------------------------------------

func TestCreateTopic_DualWrite_WritesConversation(t *testing.T) {
	s, db := newTestWebChatStoreWithConversations(t)
	defer db.Close() //nolint:errcheck

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	convID := uuid.New().String()
	topic := WebChatTopic{
		ID:             "topic-dw-1",
		ProjectID:      "proj-1",
		Name:           "dual-write-test",
		ConversationID: convID,
		CreatedBy:      "user-1",
		CreatedAt:      time.Now().UTC().Truncate(time.Second),
	}
	require.NoError(t, s.CreateTopic(ctx, topic))

	// Assert topic row has conversation_id.
	require.Equal(t, convID, hubtestutil.GetTopicConvID(t, db, "topic-dw-1"))

	// Assert conversation row exists with correct fields.
	c := getConversation(t, db, convID)
	require.NotNil(t, c, "conversations row should exist")
	require.Equal(t, "proj-1", c.projectID)
	require.Equal(t, "group", c.kind)
	require.Equal(t, "native", c.surface)
	require.Equal(t, "dual-write-test", c.displayName)
	require.Equal(t, "active", c.driftState)

	// Verify GetTopic returns ConversationID.
	got, err := s.GetTopic(ctx, "topic-dw-1")
	require.NoError(t, err)
	require.Equal(t, convID, got.ConversationID)
}

func TestCreateTopic_DualWrite_Atomicity(t *testing.T) {
	s, db := newTestWebChatStoreWithConversations(t)
	defer db.Close() //nolint:errcheck

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	convID := uuid.New().String()

	// Insert a conversation row first to cause a duplicate ID conflict.
	_, err := db.Exec(
		`INSERT INTO conversations (id, project_id, kind, surface, display_name, drift_state)
		 VALUES (?, 'proj-x', 'group', 'native', 'pre-existing', 'active')`, convID)
	require.NoError(t, err)

	// CreateTopic with the same convID should fail on the conversation INSERT.
	err = s.CreateTopic(ctx, WebChatTopic{
		ID:             "topic-dw-atomic",
		ProjectID:      "proj-1",
		Name:           "should-rollback",
		ConversationID: convID,
		CreatedBy:      "user-1",
		CreatedAt:      time.Now().UTC(),
	})
	require.Error(t, err, "duplicate conversation_id should cause an error")

	// Neither the topic nor a second conversation should be committed.
	got, err := s.GetTopic(ctx, "topic-dw-atomic")
	require.NoError(t, err)
	require.Nil(t, got, "topic should not exist after rollback")

	// Only the pre-existing conversation should remain.
	require.Equal(t, 1, countConversations(t, db))
}

func TestCreateTopic_DualWrite_RequiresProjectID(t *testing.T) {
	s, db := newTestWebChatStoreWithConversations(t)
	defer db.Close() //nolint:errcheck

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := s.CreateTopic(ctx, WebChatTopic{
		ID:             "topic-no-proj",
		ConversationID: uuid.New().String(),
		Name:           "test",
		CreatedBy:      "user-1",
		CreatedAt:      time.Now().UTC(),
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "project_id is required")
}

// TestCreateTopic_AutoGeneratesConversation verifies that when no
// ConversationID is provided but the conversations table exists, CreateTopic
// generates one and atomically creates the conversation row (DEF-89).
func TestCreateTopic_AutoGeneratesConversation(t *testing.T) {
	s, db := newTestWebChatStoreWithConversations(t)
	defer db.Close() //nolint:errcheck

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	require.NoError(t, s.CreateTopic(ctx, WebChatTopic{
		ID:        "topic-autogen",
		ProjectID: "proj-1",
		Name:      "auto-conv",
		CreatedBy: "user-1",
		CreatedAt: time.Now().UTC(),
	}))

	// Topic should have an auto-generated conversation_id.
	convID := hubtestutil.GetTopicConvID(t, db, "topic-autogen")
	require.NotEmpty(t, convID, "topic should have auto-generated conversation_id")

	// Conversation row should exist with correct fields.
	c := getConversation(t, db, convID)
	require.NotNil(t, c, "conversations row should exist")
	require.Equal(t, "proj-1", c.projectID)
	require.Equal(t, "group", c.kind)
	require.Equal(t, "native", c.surface)
	require.Equal(t, "auto-conv", c.displayName)
	require.Equal(t, "active", c.driftState)
}

// TestCreateTopic_NoConversationsTable_Fails verifies that CreateTopic no
// longer falls back to an unlinked legacy insert when the conversations table
// is absent — it fails explicitly instead of creating a topic without a linked
// conversation.
func TestCreateTopic_NoConversationsTable_Fails(t *testing.T) {
	db := hubtestutil.OpenTestMemorySQLite(t, "sqlite")
	defer db.Close() //nolint:errcheck

	s := NewWebChatStore(db, "sqlite")
	require.NoError(t, s.Init())

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	err := s.CreateTopic(ctx, WebChatTopic{
		ID:        "topic-legacy",
		ProjectID: "proj-1",
		Name:      "no-conv",
		CreatedBy: "user-1",
		CreatedAt: time.Now().UTC(),
	})
	require.Error(t, err, "CreateTopic must fail when conversations table is absent")
}

// ---------------------------------------------------------------------------
// TestEnsureGeneralTopic_DualWrite_WritesConversation
// ---------------------------------------------------------------------------

func TestEnsureGeneralTopic_DualWrite_WritesConversation(t *testing.T) {
	s, db := newTestWebChatStoreWithConversations(t)
	defer db.Close() //nolint:errcheck

	ctx := context.Background()
	id, created, err := s.EnsureGeneralTopic(ctx, "proj-1", "user-1")
	require.NoError(t, err)
	require.True(t, created)
	require.NotEmpty(t, id)

	// Assert the topic has a conversation_id.
	convID := hubtestutil.GetTopicConvID(t, db, id)
	require.NotEmpty(t, convID, "general topic should have conversation_id")

	// Assert conversations row.
	c := getConversation(t, db, convID)
	require.NotNil(t, c)
	require.Equal(t, "proj-1", c.projectID)
	require.Equal(t, "group", c.kind)
	require.Equal(t, "native", c.surface)
	require.Equal(t, "general", c.displayName)
}

func TestEnsureGeneralTopic_DualWrite_Idempotent(t *testing.T) {
	s, db := newTestWebChatStoreWithConversations(t)
	defer db.Close() //nolint:errcheck

	ctx := context.Background()
	id1, created1, err := s.EnsureGeneralTopic(ctx, "proj-1", "user-1")
	require.NoError(t, err)
	require.True(t, created1)

	id2, created2, err := s.EnsureGeneralTopic(ctx, "proj-1", "user-2")
	require.NoError(t, err)
	require.False(t, created2)
	require.Equal(t, id1, id2)

	// Only one conversation row should exist.
	require.Equal(t, 1, countConversations(t, db))
}

// ---------------------------------------------------------------------------
// TestPromoteDM_DualWrite_WritesConversation
// ---------------------------------------------------------------------------

func TestPromoteDM_DualWrite_WritesConversation(t *testing.T) {
	s, db := newPromoteTestStoreWithConversations(t)
	defer db.Close() //nolint:errcheck

	ctx := context.Background()
	dmKey := "dm:agent:agent-1:user:user-1"

	// Seed DM data.
	_, err := db.Exec(`
INSERT INTO messages (id, project_id, sender, sender_id, recipient, recipient_id, channel, thread_id, msg, created)
VALUES
    ('msg-1', 'proj-1', 'user:alice', 'user-1', 'agent:coder', 'agent-1', 'web', ?, 'hello', '2026-08-22T10:00:00Z'),
    ('msg-2', 'proj-1', 'agent:coder', 'agent-1', 'user:alice', 'user-1', 'web', ?, 'hi back', '2026-08-22T10:01:00Z')
`, dmKey, dmKey)
	require.NoError(t, err)

	require.NoError(t, s.UpsertDM(ctx, WebChatDM{
		ConversationKey: dmKey,
		ParticipantID:   "user-1",
		PeerID:          "agent-1",
		PeerKind:        "agent",
	}))

	convID := uuid.New().String()
	now := time.Now().UTC().Truncate(time.Second)
	topic := WebChatTopic{
		ID:             "promoted-topic",
		ProjectID:      "proj-1",
		Name:           "Promoted Thread",
		ConversationID: convID,
		CreatedBy:      "user-1",
		CreatedAt:      now,
		LastActivityAt: now,
	}

	result, err := s.PromoteDM(ctx, topic, PromoteKeys{DMKey: dmKey})
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Equal(t, 2, result.MessageCount)

	// Assert topic has conversation_id.
	require.Equal(t, convID, hubtestutil.GetTopicConvID(t, db, "promoted-topic"))

	// Assert conversations row.
	c := getConversation(t, db, convID)
	require.NotNil(t, c)
	require.Equal(t, "proj-1", c.projectID)
	require.Equal(t, "group", c.kind)
	require.Equal(t, "native", c.surface)
	require.Equal(t, "Promoted Thread", c.displayName)
}

// TestPromoteDM_DualWrite_SetsConversationDefaultAgentID is review round 1
// finding #4: PromoteDM was a missed F1 writer. DM->thread promotion sets
// topic.DefaultAgent to the DM agent's UUID, but the linked conversation
// INSERT left out default_agent_id — a promoted thread started with its
// topic default set and its conversation default NULL, the exact drift
// this PR exists to eliminate.
func TestPromoteDM_DualWrite_SetsConversationDefaultAgentID(t *testing.T) {
	s, db := newPromoteTestStoreWithConversations(t)
	defer db.Close() //nolint:errcheck

	ctx := context.Background()
	dmKey := "dm:agent:agent-2:user:user-2"
	agentID := uuid.New().String()

	_, err := db.Exec(`
INSERT INTO messages (id, project_id, sender, sender_id, recipient, recipient_id, channel, thread_id, msg, created)
VALUES
    ('msg-da-1', 'proj-1', 'user:alice', 'user-2', 'agent:coder', ?, 'web', ?, 'hello', '2026-08-22T10:00:00Z')
`, agentID, dmKey)
	require.NoError(t, err)

	require.NoError(t, s.UpsertDM(ctx, WebChatDM{
		ConversationKey: dmKey,
		ParticipantID:   "user-2",
		PeerID:          agentID,
		PeerKind:        "agent",
	}))

	convID := uuid.New().String()
	now := time.Now().UTC().Truncate(time.Second)
	topic := WebChatTopic{
		ID:             "promoted-topic-da",
		ProjectID:      "proj-1",
		Name:           "Promoted Thread With Default",
		ConversationID: convID,
		CreatedBy:      "user-2",
		CreatedAt:      now,
		LastActivityAt: now,
		DefaultAgent:   agentID,
		DefaultAgentID: agentID,
	}

	result, err := s.PromoteDM(ctx, topic, PromoteKeys{DMKey: dmKey})
	require.NoError(t, err)
	require.NotNil(t, result)

	require.Equal(t, agentID, getConversationDefaultAgentID(t, db, convID),
		"finding #4: the promoted conversation's default_agent_id must match the topic's DefaultAgentID")
}

// ---------------------------------------------------------------------------
// TestPromoteDM_DualWrite_RePointsConversationID — when ConversationID is
// supplied, the re-key UPDATE must set conversation_id on every moved message.
// ---------------------------------------------------------------------------

func TestPromoteDM_DualWrite_RePointsConversationID(t *testing.T) {
	s, db := newPromoteTestStoreWithConversations(t)
	defer db.Close() //nolint:errcheck

	ctx := context.Background()
	dmKey := "dm:agent:agent-3:user:user-3"
	oldConvID := "old-direct-conv-id"

	// Seed messages with a pre-existing conversation_id (simulating the
	// write-switch stamping the direct conversation's id).
	_, err := db.Exec(`
INSERT INTO messages (id, project_id, sender, sender_id, recipient, recipient_id, channel, thread_id, conversation_id, msg, created)
VALUES
    ('msg-rp-1', 'proj-1', 'user:carol', 'user-3', 'agent:bot', 'agent-3', 'web', ?, ?, 'first', '2026-08-22T10:00:00Z'),
    ('msg-rp-2', 'proj-1', 'agent:bot', 'agent-3', 'user:carol', 'user-3', 'web', ?, ?, 'second', '2026-08-22T10:01:00Z')
`, dmKey, oldConvID, dmKey, oldConvID)
	require.NoError(t, err)

	require.NoError(t, s.UpsertDM(ctx, WebChatDM{
		ConversationKey: dmKey,
		ParticipantID:   "user-3",
		PeerID:          "agent-3",
		PeerKind:        "agent",
	}))

	newConvID := uuid.New().String()
	now := time.Now().UTC().Truncate(time.Second)
	topic := WebChatTopic{
		ID:             "promoted-repoint",
		ProjectID:      "proj-1",
		Name:           "RePoint Thread",
		ConversationID: newConvID,
		CreatedBy:      "user-3",
		CreatedAt:      now,
		LastActivityAt: now,
	}

	result, err := s.PromoteDM(ctx, topic, PromoteKeys{
		DMKey:                dmKey,
		DirectConversationID: oldConvID,
	})
	require.NoError(t, err)
	require.Equal(t, 2, result.MessageCount)

	// Assert: every moved message now has the NEW conversation_id, and
	// thread_id was not overwritten (P5e stops writing messages.thread_id).
	rows, err := db.Query(
		`SELECT id, conversation_id FROM messages WHERE conversation_id = ? ORDER BY id`, newConvID)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var count int
	for rows.Next() {
		var msgID, cid string
		require.NoError(t, rows.Scan(&msgID, &cid))
		require.Equal(t, newConvID, cid, "message %s should have new conversation_id", msgID)
		count++
	}
	require.NoError(t, rows.Err())
	require.Equal(t, 2, count)
}

// ---------------------------------------------------------------------------
// TestPromoteDM_EmptyConversationID_PreservesExisting — when ConversationID
// is empty (no conversations table), the re-key must NOT blank conversation_id
// on moved messages. This is the C2a guard (design §3.1 C2a).
// ---------------------------------------------------------------------------

func TestPromoteDM_EmptyConversationID_PreservesExisting(t *testing.T) {
	// Use a store WITHOUT the conversations table so ConversationID stays empty.
	db := hubtestutil.OpenTestMemorySQLite(t, "sqlite")

	// Messages table WITH conversation_id column.
	_, err := db.Exec(`
CREATE TABLE IF NOT EXISTS messages (
    id TEXT PRIMARY KEY,
    project_id TEXT NOT NULL DEFAULT '',
    sender TEXT NOT NULL,
    sender_id TEXT NOT NULL DEFAULT '',
    recipient TEXT NOT NULL,
    recipient_id TEXT NOT NULL DEFAULT '',
    channel TEXT,
    thread_id TEXT,
    conversation_id TEXT NOT NULL DEFAULT '',
    msg TEXT NOT NULL DEFAULT '',
    type TEXT NOT NULL DEFAULT 'chat',
    dispatch_state TEXT NOT NULL DEFAULT 'dispatched',
    created TEXT NOT NULL DEFAULT ''
)
`)
	require.NoError(t, err)

	// NO conversations table — hasConversationsTable() will return false.
	s := NewWebChatStore(db, "sqlite")
	require.NoError(t, s.Init())

	ctx := context.Background()
	dmKey := "dm:agent:agent-4:user:user-4"
	existingConvID := "pre-existing-conv-id"

	// Seed a message that already carries a conversation_id.
	_, err = db.Exec(`
INSERT INTO messages (id, project_id, sender, sender_id, recipient, recipient_id, channel, thread_id, conversation_id, msg, created)
VALUES ('msg-guard-1', 'proj-1', 'user:dave', 'user-4', 'agent:helper', 'agent-4', 'web', ?, ?, 'guarded', '2026-08-22T10:00:00Z')
`, dmKey, existingConvID)
	require.NoError(t, err)

	require.NoError(t, s.UpsertDM(ctx, WebChatDM{
		ConversationKey: dmKey,
		ParticipantID:   "user-4",
		PeerID:          "agent-4",
		PeerKind:        "agent",
	}))

	now := time.Now().UTC().Truncate(time.Second)
	result, err := s.PromoteDM(ctx, WebChatTopic{
		ID:             "promoted-guard",
		ProjectID:      "proj-1",
		Name:           "Guard Thread",
		CreatedBy:      "user-4",
		CreatedAt:      now,
		LastActivityAt: now,
		// ConversationID intentionally empty — no conversations table.
	}, PromoteKeys{DMKey: dmKey, DirectConversationID: existingConvID})
	require.NoError(t, err)
	// Without a conversations table, topic.ConversationID is empty so P5e
	// performs no messages UPDATE (neither thread_id nor conversation_id).
	require.Equal(t, 0, result.MessageCount)

	// Assert: the message's conversation_id is PRESERVED, not blanked.
	var cid string
	err = db.QueryRow(
		`SELECT conversation_id FROM messages WHERE id = 'msg-guard-1'`).Scan(&cid)
	require.NoError(t, err)
	require.Equal(t, existingConvID, cid,
		"conversation_id must be preserved when ConversationID is empty (C2a guard)")
}

func TestPromoteDM_NoConversationID_SkipsDualWrite(t *testing.T) {
	// NOTE: After P2 (DEF-96), the empty-ConversationID case is no longer
	// reachable from the handler — PromoteDM now mints a ConversationID in
	// the store when hasConversationsTable() is true (DEF-89 pattern). This
	// test pins the store contract for the remaining case: when the
	// conversations table is ABSENT, ConversationID stays empty and no
	// conversation row is created. A future reader should not infer that
	// production takes this path.
	db := hubtestutil.OpenTestMemorySQLite(t, "sqlite")

	// Messages table only — NO conversations table.
	_, err := db.Exec(`
CREATE TABLE IF NOT EXISTS messages (
    id TEXT PRIMARY KEY,
    project_id TEXT NOT NULL DEFAULT '',
    sender TEXT NOT NULL,
    sender_id TEXT NOT NULL DEFAULT '',
    recipient TEXT NOT NULL,
    recipient_id TEXT NOT NULL DEFAULT '',
    channel TEXT,
    thread_id TEXT,
    conversation_id TEXT NOT NULL DEFAULT '',
    msg TEXT NOT NULL DEFAULT '',
    type TEXT NOT NULL DEFAULT 'chat',
    dispatch_state TEXT NOT NULL DEFAULT 'dispatched',
    created TEXT NOT NULL DEFAULT ''
)
`)
	require.NoError(t, err)

	s := NewWebChatStore(db, "sqlite")
	require.NoError(t, s.Init())

	ctx := context.Background()
	dmKey := "dm:agent:agent-2:user:user-2"

	_, err = db.Exec(`
INSERT INTO messages (id, project_id, sender, sender_id, recipient, recipient_id, channel, thread_id, msg, created)
VALUES ('msg-10', 'proj-1', 'user:bob', 'user-2', 'agent:helper', 'agent-2', 'web', ?, 'test', '2026-08-22T10:00:00Z')
`, dmKey)
	require.NoError(t, err)

	require.NoError(t, s.UpsertDM(ctx, WebChatDM{
		ConversationKey: dmKey,
		ParticipantID:   "user-2",
		PeerID:          "agent-2",
		PeerKind:        "agent",
	}))

	now := time.Now().UTC().Truncate(time.Second)
	result, err := s.PromoteDM(ctx, WebChatTopic{
		ID:             "promoted-no-conv",
		ProjectID:      "proj-1",
		Name:           "No Conv Thread",
		CreatedBy:      "user-2",
		CreatedAt:      now,
		LastActivityAt: now,
	}, PromoteKeys{DMKey: dmKey})
	require.NoError(t, err)
	require.NotNil(t, result)

	// ConversationID should remain empty — no conversations table.
	require.Empty(t, result.ConversationID,
		"ConversationID should stay empty when conversations table is absent")
}

// ---------------------------------------------------------------------------
// TestBackfillTopicConversations
// ---------------------------------------------------------------------------

func TestBackfillTopicConversations_CreatesConversations(t *testing.T) {
	db := hubtestutil.OpenTestMemorySQLite(t, "sqlite")

	// Create conversations table first.
	_, err := db.Exec(hubtestutil.ConversationsTableDDL)
	require.NoError(t, err)

	s := NewWebChatStore(db, "sqlite")
	require.NoError(t, s.Init())

	now := time.Now().UTC().Truncate(time.Second).Format(time.RFC3339Nano)

	// Insert topics directly (bypassing CreateTopic) to simulate pre-existing
	// data created before the conversations table existed. DEF-89 changed
	// CreateTopic to auto-generate ConversationIDs, so raw SQL is the only
	// way to create topics without one when the conversations table exists.
	for _, name := range []string{"alpha", "beta", "gamma"} {
		_, err = db.Exec(
			`INSERT INTO webchat_topic (id, project_id, name, is_general, created_by, created_at)
			 VALUES (?, 'proj-1', ?, 0, 'user-1', ?)`,
			"topic-"+name, name, now)
		require.NoError(t, err)
	}

	// Verify no conversation_id set yet.
	for _, name := range []string{"alpha", "beta", "gamma"} {
		require.Empty(t, hubtestutil.GetTopicConvID(t, db, "topic-"+name))
	}

	// Reset the migration marker so backfill re-runs.
	_, err = db.Exec("DELETE FROM webchat_migrations WHERE name = 'topic_conversation_backfill'")
	require.NoError(t, err)

	// Re-init triggers migrations including backfill.
	s2 := NewWebChatStore(db, "sqlite")
	require.NoError(t, s2.Init())

	// Verify all topics now have conversation_id and matching conversation rows.
	for _, name := range []string{"alpha", "beta", "gamma"} {
		convID := hubtestutil.GetTopicConvID(t, db, "topic-"+name)
		require.NotEmpty(t, convID, "topic %s should have conversation_id after backfill", name)

		c := getConversation(t, db, convID)
		require.NotNil(t, c, "conversation row should exist for topic %s", name)
		require.Equal(t, "proj-1", c.projectID)
		require.Equal(t, "group", c.kind)
		require.Equal(t, "native", c.surface)
		require.Equal(t, name, c.displayName)
	}
}

func TestBackfillTopicConversations_Idempotent(t *testing.T) {
	db := hubtestutil.OpenTestMemorySQLite(t, "sqlite")

	_, err := db.Exec(hubtestutil.ConversationsTableDDL)
	require.NoError(t, err)

	s := NewWebChatStore(db, "sqlite")
	require.NoError(t, s.Init())

	now := time.Now().UTC().Truncate(time.Second).Format(time.RFC3339Nano)

	// Insert topic directly (bypassing CreateTopic) to simulate pre-existing
	// data without a conversation_id — see DEF-89 note in the
	// CreatesConversations sibling test.
	_, err = db.Exec(
		`INSERT INTO webchat_topic (id, project_id, name, is_general, created_by, created_at)
		 VALUES ('topic-idem', 'proj-1', 'idempotent-test', 0, 'user-1', ?)`, now)
	require.NoError(t, err)

	// Reset migration marker and re-run.
	_, err = db.Exec("DELETE FROM webchat_migrations WHERE name = 'topic_conversation_backfill'")
	require.NoError(t, err)
	s2 := NewWebChatStore(db, "sqlite")
	require.NoError(t, s2.Init())

	convID1 := hubtestutil.GetTopicConvID(t, db, "topic-idem")
	require.NotEmpty(t, convID1)
	count1 := countConversations(t, db)

	// Reset and run again — should produce no duplicates.
	_, err = db.Exec("DELETE FROM webchat_migrations WHERE name = 'topic_conversation_backfill'")
	require.NoError(t, err)
	s3 := NewWebChatStore(db, "sqlite")
	require.NoError(t, s3.Init())

	convID2 := hubtestutil.GetTopicConvID(t, db, "topic-idem")
	require.Equal(t, convID1, convID2, "conversation_id should not change on re-run")
	require.Equal(t, count1, countConversations(t, db), "no duplicate conversations")
}

func TestBackfillTopicConversations_SkipsWithoutConversationsTable(t *testing.T) {
	// Without the conversations table, backfill should succeed (no-op).
	db := hubtestutil.OpenTestMemorySQLite(t, "sqlite")
	defer db.Close() //nolint:errcheck

	s := NewWebChatStore(db, "sqlite")
	require.NoError(t, s.Init())

	// Seed an unlinked legacy topic directly (CreateTopic now requires conversations).
	_, err := db.Exec(
		`INSERT INTO webchat_topic (id, project_id, name, is_general, created_by, created_at)
		 VALUES ('topic-no-conv-table', 'proj-1', 'test', 0, 'user-1', ?)`,
		time.Now().UTC().Format(time.RFC3339Nano))
	require.NoError(t, err)

	// Reset and re-run — should not fail even without conversations table.
	_, err = db.Exec("DELETE FROM webchat_migrations WHERE name = 'topic_conversation_backfill'")
	require.NoError(t, err)
	s2 := NewWebChatStore(db, "sqlite")
	require.NoError(t, s2.Init())

	// Topic should still have no conversation_id.
	require.Empty(t, hubtestutil.GetTopicConvID(t, db, "topic-no-conv-table"))
}

// ---------------------------------------------------------------------------
// TestGetTopicConversationID
// ---------------------------------------------------------------------------

func TestGetTopicConversationID(t *testing.T) {
	s, db := newTestWebChatStoreWithConversations(t)
	defer db.Close() //nolint:errcheck

	ctx := context.Background()
	convID := uuid.New().String()

	// Create topic with conversation_id.
	require.NoError(t, s.CreateTopic(ctx, WebChatTopic{
		ID:             "topic-conv-lookup",
		ProjectID:      "proj-1",
		Name:           "conv-lookup-test",
		ConversationID: convID,
		CreatedBy:      "user-1",
		CreatedAt:      time.Now().UTC(),
	}))

	// GetTopicConversationID returns the correct ID.
	got, err := s.GetTopicConversationID(ctx, "topic-conv-lookup")
	require.NoError(t, err)
	require.Equal(t, convID, got)

	// Non-existent topic returns store.ErrNotFound.
	_, err = s.GetTopicConversationID(ctx, "nonexistent")
	require.ErrorIs(t, err, store.ErrNotFound)
}

func TestGetTopicConversationID_NoConversationID(t *testing.T) {
	// Seed a legacy unlinked topic row (conversation_id IS NULL) directly to
	// pin GetTopicConversationID's behavior on pre-link rows.
	s, db := newTestWebChatStoreV2(t)
	defer db.Close() //nolint:errcheck

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	_, err := db.Exec(
		`INSERT INTO webchat_topic (id, project_id, name, is_general, created_by, created_at)
		 VALUES ('topic-no-conv', 'proj-1', 'no-conv', 0, 'user-1', ?)`,
		time.Now().UTC().Format(time.RFC3339Nano))
	require.NoError(t, err)

	// Should return empty string, no error.
	got, err := s.GetTopicConversationID(ctx, "topic-no-conv")
	require.NoError(t, err)
	require.Empty(t, got)
}

func TestGetTopicConversationID_SoftDeleted(t *testing.T) {
	s, db := newTestWebChatStoreWithConversations(t)
	defer db.Close() //nolint:errcheck

	ctx := context.Background()
	convID := uuid.New().String()
	now := time.Now().UTC()

	// Create a second topic so the one we delete is not the last thread.
	require.NoError(t, s.CreateTopic(ctx, WebChatTopic{
		ID:        "topic-keeper",
		ProjectID: "proj-1",
		Name:      "keeper",
		CreatedBy: "user-1",
		CreatedAt: now,
	}))
	require.NoError(t, s.CreateTopic(ctx, WebChatTopic{
		ID:             "topic-soft-del",
		ProjectID:      "proj-1",
		Name:           "will-be-deleted",
		ConversationID: convID,
		CreatedBy:      "user-1",
		CreatedAt:      now,
	}))

	// Soft-delete the topic.
	require.NoError(t, s.DeleteTopic(ctx, "topic-soft-del"))

	// GetTopicConversationID should return ErrNotFound for deleted topic.
	_, err := s.GetTopicConversationID(ctx, "topic-soft-del")
	require.ErrorIs(t, err, store.ErrNotFound)

	// GetTopicConversationIDIncludingDeleted should still return the ID.
	got, err := s.GetTopicConversationIDIncludingDeleted(ctx, "topic-soft-del")
	require.NoError(t, err)
	require.Equal(t, convID, got)
}

func TestGetTopicConversationIDIncludingDeleted_NotFound(t *testing.T) {
	s, db := newTestWebChatStoreWithConversations(t)
	defer db.Close() //nolint:errcheck

	_, err := s.GetTopicConversationIDIncludingDeleted(context.Background(), "totally-nonexistent")
	require.ErrorIs(t, err, store.ErrNotFound)
}

// ---------------------------------------------------------------------------
// TestCreateTopic_DualWrite_UTX1_NoDeadlock
// ---------------------------------------------------------------------------

func TestCreateTopic_DualWrite_UTX1_NoDeadlock(t *testing.T) {
	// openTestMemorySQLite pins MaxOpenConns=1, the production SQLite pool
	// constraint. If hasConversationsTable() were called inside a tx, this
	// would deadlock.
	db := hubtestutil.OpenTestMemorySQLite(t, "sqlite")

	_, err := db.Exec(hubtestutil.ConversationsTableDDL)
	require.NoError(t, err)

	s := NewWebChatStore(db, "sqlite")
	require.NoError(t, s.Init())

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	convID := uuid.New().String()
	err = s.CreateTopic(ctx, WebChatTopic{
		ID:             "topic-utx1",
		ProjectID:      "proj-1",
		Name:           "deadlock-test",
		ConversationID: convID,
		CreatedBy:      "user-1",
		CreatedAt:      time.Now().UTC(),
	})
	require.NoError(t, err, "CreateTopic should complete without deadlock")
}

// TestCreateTopic_AutoGen_UTX1_NoDeadlock verifies that the DEF-89
// auto-generation path does not deadlock at MaxOpenConns=1.
// hasConversationsTable() is called twice (auto-gen check + shouldDualWrite)
// but both precede BeginTx, so no ambient-pool contention under the tx.
func TestCreateTopic_AutoGen_UTX1_NoDeadlock(t *testing.T) {
	db := hubtestutil.OpenTestMemorySQLite(t, "sqlite") // MaxOpenConns=1

	_, err := db.Exec(hubtestutil.ConversationsTableDDL)
	require.NoError(t, err)

	s := NewWebChatStore(db, "sqlite")
	require.NoError(t, s.Init())

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// No ConversationID — exercises the DEF-89 auto-generation path.
	err = s.CreateTopic(ctx, WebChatTopic{
		ID:        "topic-utx1-autogen",
		ProjectID: "proj-1",
		Name:      "autogen-deadlock-test",
		CreatedBy: "user-1",
		CreatedAt: time.Now().UTC(),
	})
	require.NoError(t, err, "CreateTopic (auto-gen) should complete without deadlock")

	// Verify the conversation was actually created.
	convID := hubtestutil.GetTopicConvID(t, db, "topic-utx1-autogen")
	require.NotEmpty(t, convID, "auto-generated conversation_id should be set")
	require.NotNil(t, getConversation(t, db, convID), "conversation row should exist")
}

func TestEnsureGeneralTopic_DualWrite_UTX1_NoDeadlock(t *testing.T) {
	db := hubtestutil.OpenTestMemorySQLite(t, "sqlite") // MaxOpenConns=1

	_, err := db.Exec(hubtestutil.ConversationsTableDDL)
	require.NoError(t, err)

	s := NewWebChatStore(db, "sqlite")
	require.NoError(t, s.Init())

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	_, _, err = s.EnsureGeneralTopic(ctx, "proj-1", "user-1")
	require.NoError(t, err, "EnsureGeneralTopic should complete without deadlock")
}

func TestPromoteDM_DualWrite_UTX1_NoDeadlock(t *testing.T) {
	db := hubtestutil.OpenTestMemorySQLite(t, "sqlite") // MaxOpenConns=1

	_, err := db.Exec(hubtestutil.ConversationsTableDDL)
	require.NoError(t, err)

	// Create the messages table too — PromoteDM needs it.
	_, err = db.Exec(`
CREATE TABLE IF NOT EXISTS messages (
    id TEXT PRIMARY KEY,
    project_id TEXT NOT NULL DEFAULT '',
    sender TEXT NOT NULL,
    sender_id TEXT NOT NULL DEFAULT '',
    recipient TEXT NOT NULL,
    recipient_id TEXT NOT NULL DEFAULT '',
    channel TEXT,
    thread_id TEXT,
    conversation_id TEXT NOT NULL DEFAULT '',
    msg TEXT NOT NULL DEFAULT '',
    type TEXT NOT NULL DEFAULT 'chat',
    dispatch_state TEXT NOT NULL DEFAULT 'dispatched',
    created TEXT NOT NULL DEFAULT ''
)
`)
	require.NoError(t, err)

	s := NewWebChatStore(db, "sqlite")
	require.NoError(t, s.Init())

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	dmKey := "dm:agent:a1:user:u1"
	require.NoError(t, s.UpsertDM(ctx, WebChatDM{
		ConversationKey: dmKey,
		ParticipantID:   "u1",
		PeerID:          "a1",
		PeerKind:        "agent",
	}))

	convID := uuid.New().String()
	now := time.Now().UTC().Truncate(time.Second)
	_, err = s.PromoteDM(ctx, WebChatTopic{
		ID:             "topic-utx1-promote",
		ProjectID:      "proj-1",
		Name:           "Promote Deadlock Test",
		ConversationID: convID,
		CreatedBy:      "u1",
		CreatedAt:      now,
		LastActivityAt: now,
	}, PromoteKeys{DMKey: dmKey})
	require.NoError(t, err, "PromoteDM should complete without deadlock")
}

// ---------------------------------------------------------------------------
// TestListTopics_ReturnsConversationID
// ---------------------------------------------------------------------------

func TestListTopics_ReturnsConversationID(t *testing.T) {
	s, db := newTestWebChatStoreWithConversations(t)
	defer db.Close() //nolint:errcheck

	ctx := context.Background()
	convID := uuid.New().String()

	require.NoError(t, s.CreateTopic(ctx, WebChatTopic{
		ID:             "topic-list-conv",
		ProjectID:      "proj-list",
		Name:           "with-conv",
		ConversationID: convID,
		CreatedBy:      "user-1",
		CreatedAt:      time.Now().UTC(),
	}))

	topics, err := s.ListTopics(ctx, "proj-list")
	require.NoError(t, err)
	var found bool
	for _, tp := range topics {
		if tp.ID == "topic-list-conv" {
			require.Equal(t, convID, tp.ConversationID)
			found = true
		}
	}
	require.True(t, found, "topic-list-conv should appear in ListTopics")
}

// ---------------------------------------------------------------------------
// TestMigration_UniqueIndexExists
// ---------------------------------------------------------------------------

// TestMigration_UniqueIndexExists verifies that the addTopicConversationID
// migration creates the unique partial index on webchat_topic(conversation_id).
// Without this index a concurrent backfill could silently assign the same
// conversation to two topics — the constraint is the last line of defence.
func TestMigration_UniqueIndexExists(t *testing.T) {
	_, db := newTestWebChatStoreWithConversations(t)
	defer db.Close() //nolint:errcheck

	var count int
	err := db.QueryRow(
		`SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name='idx_webchat_topic_conversation'`,
	).Scan(&count)
	require.NoError(t, err)
	require.Equal(t, 1, count, "unique index idx_webchat_topic_conversation must exist after migration")
}

// ---------------------------------------------------------------------------
// TestMigration_UniqueIndexRejectsDuplicateConversationID
// ---------------------------------------------------------------------------

// TestMigration_UniqueIndexRejectsDuplicateConversationID proves the unique
// index actually enforces one-topic-per-conversation by inserting two topics
// with the same conversation_id and expecting a constraint violation on the
// second insert.
func TestMigration_UniqueIndexRejectsDuplicateConversationID(t *testing.T) {
	_, db := newTestWebChatStoreWithConversations(t)
	defer db.Close() //nolint:errcheck

	now := time.Now().UTC().Format(time.RFC3339Nano)
	sharedConvID := "conv-dup-test"

	// First topic with conversation_id succeeds.
	_, err := db.Exec(
		`INSERT INTO webchat_topic (id, project_id, name, conversation_id, created_by, created_at, last_activity_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		"topic-a", "proj-dup", "Topic A", sharedConvID, "user-1", now, now)
	require.NoError(t, err, "first insert should succeed")

	// Second topic with the SAME conversation_id must fail.
	_, err = db.Exec(
		`INSERT INTO webchat_topic (id, project_id, name, conversation_id, created_by, created_at, last_activity_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		"topic-b", "proj-dup", "Topic B", sharedConvID, "user-1", now, now)
	require.Error(t, err, "second insert with duplicate conversation_id must be rejected by unique index")
	require.Contains(t, err.Error(), "UNIQUE constraint failed", "error should be a constraint violation")
}

// ---------------------------------------------------------------------------
// TestPromoteDM_WildcardGuard_UnresolvedDirectConversation — AC-96-1b.
//
// When the direct conversation does not resolve (legacy hub, no conversation
// stamping), directConvID is "". Without the `? <> ''` guard on the
// conversation_id arm of the WHERE clause, `conversation_id = ''` degenerates
// into matching every unstamped message on the hub — a single UPDATE rewrites
// thread_id and conversation_id on unrelated data.
//
// This test drives that exact scenario:
//   - directConvID = "" (unresolved)
//   - DM messages carry thread_id = dmKey (legacy path, matched by arm 2)
//   - An unrelated message has conversation_id = '' (genuinely unstamped)
//   - The unrelated message must NOT move
// ---------------------------------------------------------------------------

func TestPromoteDM_WildcardGuard_UnresolvedDirectConversation(t *testing.T) {
	s, db := newPromoteTestStoreWithConversations(t)
	defer db.Close() //nolint:errcheck

	ctx := context.Background()
	dmKey := "dm:agent:agent-wg:user:user-wg"

	// Seed two DM messages — legacy style, thread_id set, conversation_id empty.
	_, err := db.Exec(`
INSERT INTO messages (id, project_id, sender, sender_id, recipient, recipient_id, channel, thread_id, conversation_id, msg, created)
VALUES
    ('msg-wg-1', 'proj-wg', 'user:alice', 'user-wg', 'agent:bot', 'agent-wg', 'web', ?, '', 'hello', '2026-08-22T10:00:00Z'),
    ('msg-wg-2', 'proj-wg', 'agent:bot', 'agent-wg', 'user:alice', 'user-wg', 'web', ?, '', 'reply', '2026-08-22T10:01:00Z')
`, dmKey, dmKey)
	require.NoError(t, err)

	// Seed an unrelated unstamped message — conversation_id is genuinely empty.
	// This is the row the wildcard guard must protect.
	_, err = db.Exec(`
INSERT INTO messages (id, project_id, sender, sender_id, recipient, recipient_id, channel, thread_id, conversation_id, msg, created)
VALUES ('msg-wg-bystander', 'proj-other', 'user:bob', 'user-other', 'agent:other', 'agent-other', 'web', 'unrelated-thread', '', 'innocent bystander', '2026-08-22T09:00:00Z')
`)
	require.NoError(t, err)

	require.NoError(t, s.UpsertDM(ctx, WebChatDM{
		ConversationKey: dmKey,
		ParticipantID:   "user-wg",
		PeerID:          "agent-wg",
		PeerKind:        "agent",
	}))

	now := time.Now().UTC().Truncate(time.Second)
	topic := WebChatTopic{
		ID:             "promoted-wg",
		ProjectID:      "proj-wg",
		Name:           "Wildcard Guard Thread",
		CreatedBy:      "user-wg",
		CreatedAt:      now,
		LastActivityAt: now,
	}

	// DirectConversationID is empty — the unresolved case.
	result, err := s.PromoteDM(ctx, topic, PromoteKeys{
		DMKey:                dmKey,
		DirectConversationID: "",
	})
	require.NoError(t, err)
	require.Equal(t, 2, result.MessageCount, "should move exactly the 2 DM messages")

	// The DM messages should have moved to the new topic's conversation_id.
	var movedCount int
	require.NoError(t, db.QueryRow(
		`SELECT COUNT(*) FROM messages WHERE conversation_id = ?`, result.ConversationID).Scan(&movedCount))
	require.Equal(t, 2, movedCount, "DM messages should be re-pointed to new topic conversation")

	// The bystander message must NOT have moved — its thread_id and
	// conversation_id must be unchanged.
	var bystanderThreadID, bystanderConvID string
	err = db.QueryRow(
		`SELECT thread_id, conversation_id FROM messages WHERE id = 'msg-wg-bystander'`).
		Scan(&bystanderThreadID, &bystanderConvID)
	require.NoError(t, err)
	require.Equal(t, "unrelated-thread", bystanderThreadID,
		"bystander thread_id must be unchanged — wildcard guard failed")
	require.Equal(t, "", bystanderConvID,
		"bystander conversation_id must be unchanged — wildcard guard failed")
}

// ---------------------------------------------------------------------------
// TestUpdateTopic_DefaultAgentID_* — Phase 2 (conv-default-mention, F1
// write-time convergence, design doc §3.1): UpdateTopic's DefaultAgentID
// companion field converges the linked conversation's default_agent_id in
// the same transaction as the topic UPDATE.
// ---------------------------------------------------------------------------

// getConversationDefaultAgentID reads default_agent_id directly from the
// conversations table, returning "" for SQL NULL.
func getConversationDefaultAgentID(t *testing.T, db *sql.DB, convID string) string {
	t.Helper()
	var id string
	err := db.QueryRow(
		"SELECT COALESCE(default_agent_id, '') FROM conversations WHERE id = ?", convID).Scan(&id)
	require.NoError(t, err)
	return id
}

func TestUpdateTopic_DefaultAgentID_SetsLinkedConversation(t *testing.T) {
	s, db := newTestWebChatStoreWithConversations(t)
	defer db.Close() //nolint:errcheck

	ctx := context.Background()
	convID := uuid.New().String()
	require.NoError(t, s.CreateTopic(ctx, WebChatTopic{
		ID: "topic-da-set", ProjectID: "proj-1", Name: "da-set",
		ConversationID: convID, CreatedBy: "user-1", CreatedAt: time.Now().UTC(),
	}))
	require.Empty(t, getConversationDefaultAgentID(t, db, convID), "sanity: starts unset")

	agentID := uuid.New().String()
	require.NoError(t, s.UpdateTopic(ctx, "topic-da-set", TopicUpdate{DefaultAgentID: &agentID}))

	require.Equal(t, agentID, getConversationDefaultAgentID(t, db, convID))
}

// TestUpdateTopic_DefaultAgentID_EmptyClearsToNull covers the reviewer's
// point 3: DefaultAgentID: "" (pointer to empty string) must clear the
// column to SQL NULL, not write a literal empty string.
func TestUpdateTopic_DefaultAgentID_EmptyClearsToNull(t *testing.T) {
	s, db := newTestWebChatStoreWithConversations(t)
	defer db.Close() //nolint:errcheck

	ctx := context.Background()
	convID := uuid.New().String()
	require.NoError(t, s.CreateTopic(ctx, WebChatTopic{
		ID: "topic-da-clear", ProjectID: "proj-1", Name: "da-clear",
		ConversationID: convID, CreatedBy: "user-1", CreatedAt: time.Now().UTC(),
	}))

	agentID := uuid.New().String()
	require.NoError(t, s.UpdateTopic(ctx, "topic-da-clear", TopicUpdate{DefaultAgentID: &agentID}))
	require.Equal(t, agentID, getConversationDefaultAgentID(t, db, convID))

	empty := ""
	require.NoError(t, s.UpdateTopic(ctx, "topic-da-clear", TopicUpdate{DefaultAgentID: &empty}))

	var isNull bool
	require.NoError(t, db.QueryRow(
		"SELECT default_agent_id IS NULL FROM conversations WHERE id = ?", convID).Scan(&isNull))
	require.True(t, isNull, "DefaultAgentID: \"\" must set the column to SQL NULL, not an empty string")
}

// TestUpdateTopic_DefaultAgentID_NilLeavesConversationUntouched covers the
// reviewer's point 3: DefaultAgentID left nil (as opposed to a pointer to
// empty string) must not touch the conversation row at all — verified here
// via a Name-only update that leaves an already-set default agent in place.
func TestUpdateTopic_DefaultAgentID_NilLeavesConversationUntouched(t *testing.T) {
	s, db := newTestWebChatStoreWithConversations(t)
	defer db.Close() //nolint:errcheck

	ctx := context.Background()
	convID := uuid.New().String()
	require.NoError(t, s.CreateTopic(ctx, WebChatTopic{
		ID: "topic-da-untouched", ProjectID: "proj-1", Name: "da-untouched",
		ConversationID: convID, CreatedBy: "user-1", CreatedAt: time.Now().UTC(),
	}))

	agentID := uuid.New().String()
	require.NoError(t, s.UpdateTopic(ctx, "topic-da-untouched", TopicUpdate{DefaultAgentID: &agentID}))
	require.Equal(t, agentID, getConversationDefaultAgentID(t, db, convID))

	newName := "renamed"
	require.NoError(t, s.UpdateTopic(ctx, "topic-da-untouched", TopicUpdate{Name: &newName}))

	require.Equal(t, agentID, getConversationDefaultAgentID(t, db, convID),
		"a nil DefaultAgentID must leave the conversation's default_agent_id untouched")
}

// TestUpdateTopic_DefaultAgentID_UnlinkedTopicNoError covers the reviewer's
// point 3: a topic whose conversation_id is NULL (a legacy unlinked topic)
// must not error — the subquery naturally matches no conversation row.
func TestUpdateTopic_DefaultAgentID_UnlinkedTopicNoError(t *testing.T) {
	s, db := newTestWebChatStoreWithConversations(t)
	defer db.Close() //nolint:errcheck

	ctx := context.Background()
	require.NoError(t, s.CreateTopic(ctx, WebChatTopic{
		ID: "topic-da-unlinked", ProjectID: "proj-1", Name: "da-unlinked",
		CreatedBy: "user-1", CreatedAt: time.Now().UTC(),
	}))
	// CreateTopic auto-generates a conversation_id whenever the conversations
	// table exists (DEF-89), so force the legacy unlinked state directly.
	_, err := db.Exec("UPDATE webchat_topic SET conversation_id = NULL WHERE id = ?", "topic-da-unlinked")
	require.NoError(t, err)

	agentID := uuid.New().String()
	require.NoError(t, s.UpdateTopic(ctx, "topic-da-unlinked", TopicUpdate{DefaultAgentID: &agentID}),
		"UpdateTopic must not error when the topic has no linked conversation")
}

// TestUpdateTopic_DefaultAgentID_SoftDeletedTopicNoOp covers the reviewer's
// point 1: the linked-conversation UPDATE's subquery must itself filter
// deleted_at IS NULL on webchat_topic, not rely solely on the outer
// conversations.deleted_at filter — otherwise a soft-deleted topic would
// still resolve its (still-live) conversation_id and change a conversation
// the topic no longer represents.
func TestUpdateTopic_DefaultAgentID_SoftDeletedTopicNoOp(t *testing.T) {
	s, db := newTestWebChatStoreWithConversations(t)
	defer db.Close() //nolint:errcheck

	ctx := context.Background()
	convID := uuid.New().String()
	require.NoError(t, s.CreateTopic(ctx, WebChatTopic{
		ID: "topic-da-deleted", ProjectID: "proj-1", Name: "da-deleted",
		ConversationID: convID, CreatedBy: "user-1", CreatedAt: time.Now().UTC(),
	}))
	// Soft-delete the topic directly (bypassing DeleteTopic's last-thread
	// guard, which isn't the concern of this test).
	_, err := db.Exec("UPDATE webchat_topic SET deleted_at = ? WHERE id = ?",
		time.Now().UTC().Format(time.RFC3339Nano), "topic-da-deleted")
	require.NoError(t, err)

	agentID := uuid.New().String()
	require.NoError(t, s.UpdateTopic(ctx, "topic-da-deleted", TopicUpdate{DefaultAgentID: &agentID}))

	require.Empty(t, getConversationDefaultAgentID(t, db, convID),
		"a soft-deleted topic's linked conversation must not change")
}
