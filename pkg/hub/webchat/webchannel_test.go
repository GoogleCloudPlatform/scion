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
	"log/slog"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtestutil"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/messages"
)

// newTestWebChatStore creates a WebChatStore backed by an in-memory SQLite DB
// for testing. The caller should close the returned *sql.DB when done.
func newTestWebChatStore(t *testing.T) (WebChatStore, *sql.DB) {
	t.Helper()
	db := hubtestutil.OpenTestMemorySQLite(t, "sqlite")

	store := NewWebChatStore(db, "sqlite")
	require.NoError(t, store.Init())

	return store, db
}

// --- WebChatStore tests ---

func TestWebChatStore_Init_CreatesTables(t *testing.T) {
	store, db := newTestWebChatStore(t)
	defer db.Close() //nolint:errcheck
	_ = store

	// Verify tables exist by querying them.
	for _, table := range []string{"webchat_thread", "webchat_conversation_context", "webchat_thread_prefs"} {
		var count int
		err := db.QueryRow("SELECT COUNT(*) FROM " + table).Scan(&count)
		require.NoError(t, err, "table %s should exist", table)
		require.Equal(t, 0, count)
	}
}

func TestWebChatStore_Init_Idempotent(t *testing.T) {
	_, db := newTestWebChatStore(t)
	defer db.Close() //nolint:errcheck

	// Init again should not fail.
	store2 := NewWebChatStore(db, "sqlite")
	require.NoError(t, store2.Init())
}

func TestWebChatStore_TouchThread_Insert(t *testing.T) {
	store, db := newTestWebChatStore(t)
	defer db.Close() //nolint:errcheck

	ctx := context.Background()
	now := time.Now().Truncate(time.Second)
	err := store.TouchThread(ctx, "user1", "proj1", "agent1", "msg-123", now)
	require.NoError(t, err)

	// Verify the row was inserted. SQLite stores timestamps as TEXT, so
	// scan into a string rather than time.Time.
	var userID, projectID, agentID, messageID, activityAt string
	err = db.QueryRow(`SELECT user_id, project_id, agent_id, last_message_id, last_activity_at
		FROM webchat_thread WHERE user_id = 'user1'`).Scan(&userID, &projectID, &agentID, &messageID, &activityAt)
	require.NoError(t, err)
	require.Equal(t, "user1", userID)
	require.Equal(t, "proj1", projectID)
	require.Equal(t, "agent1", agentID)
	require.Equal(t, "msg-123", messageID)
	require.NotEmpty(t, activityAt)
}

func TestWebChatStore_TouchThread_Upsert(t *testing.T) {
	store, db := newTestWebChatStore(t)
	defer db.Close() //nolint:errcheck

	ctx := context.Background()
	t1 := time.Now().Truncate(time.Second)
	t2 := t1.Add(5 * time.Minute)

	err := store.TouchThread(ctx, "user1", "proj1", "agent1", "msg-1", t1)
	require.NoError(t, err)

	// Upsert with a newer message.
	err = store.TouchThread(ctx, "user1", "proj1", "agent1", "msg-2", t2)
	require.NoError(t, err)

	// Verify only one row exists and it has the updated values.
	var count int
	err = db.QueryRow(`SELECT COUNT(*) FROM webchat_thread WHERE user_id = 'user1'`).Scan(&count)
	require.NoError(t, err)
	require.Equal(t, 1, count)

	var messageID string
	err = db.QueryRow(`SELECT last_message_id FROM webchat_thread WHERE user_id = 'user1'`).Scan(&messageID)
	require.NoError(t, err)
	require.Equal(t, "msg-2", messageID)
}

func TestWebChatStore_RecordChannel_Insert(t *testing.T) {
	store, db := newTestWebChatStore(t)
	defer db.Close() //nolint:errcheck

	ctx := context.Background()
	now := time.Now().Truncate(time.Second)
	err := store.RecordChannel(ctx, "user1", "proj1", "agent1", "web", now)
	require.NoError(t, err)

	var channel string
	err = db.QueryRow(`SELECT last_channel FROM webchat_conversation_context
		WHERE user_id = 'user1' AND project_id = 'proj1' AND agent_id = 'agent1'`).Scan(&channel)
	require.NoError(t, err)
	require.Equal(t, "web", channel)
}

func TestWebChatStore_RecordChannel_Upsert(t *testing.T) {
	store, db := newTestWebChatStore(t)
	defer db.Close() //nolint:errcheck

	ctx := context.Background()
	t1 := time.Now().Truncate(time.Second)
	t2 := t1.Add(5 * time.Minute)

	err := store.RecordChannel(ctx, "user1", "proj1", "agent1", "web", t1)
	require.NoError(t, err)

	err = store.RecordChannel(ctx, "user1", "proj1", "agent1", "discord", t2)
	require.NoError(t, err)

	var channel string
	var count int
	err = db.QueryRow(`SELECT COUNT(*) FROM webchat_conversation_context
		WHERE user_id = 'user1' AND project_id = 'proj1' AND agent_id = 'agent1'`).Scan(&count)
	require.NoError(t, err)
	require.Equal(t, 1, count)

	err = db.QueryRow(`SELECT last_channel FROM webchat_conversation_context
		WHERE user_id = 'user1' AND project_id = 'proj1' AND agent_id = 'agent1'`).Scan(&channel)
	require.NoError(t, err)
	require.Equal(t, "discord", channel)
}

// --- WebChannelBus tests ---

func TestWebChannelBus_Subscribe_DiscardsHandler(t *testing.T) {
	store, db := newTestWebChatStore(t)
	defer db.Close() //nolint:errcheck

	log := slog.Default()
	bus := NewWebChannelBus(log, store)

	handlerCalled := false
	handler := func(_ context.Context, _ string, _ *messages.StructuredMessage) {
		handlerCalled = true
	}

	sub, err := bus.Subscribe("scion.project.*.agent.*.messages", handler)
	require.NoError(t, err)
	require.NotNil(t, sub)

	// The handler should never be called — it is discarded.
	require.False(t, handlerCalled)

	// Unsubscribe should be a no-op.
	require.NoError(t, sub.Unsubscribe())
}

func TestWebChannelBus_Publish_UpdatesState(t *testing.T) {
	store, db := newTestWebChatStore(t)
	defer db.Close() //nolint:errcheck

	log := slog.Default()
	bus := NewWebChannelBus(log, store)

	ctx := context.Background()
	// Simulate an agent→user message on a user topic.
	topic := "scion.project.proj1.user.user1.messages"
	msg := &messages.StructuredMessage{
		Version:   messages.Version,
		Sender:    "agent:coder",
		SenderID:  "agent-uuid-1",
		Recipient: "user:alice",
		Msg:       "Hello from the agent",
		Type:      messages.TypeInstruction,
		Channel:   "web",
	}

	err := bus.Publish(ctx, topic, msg)
	require.NoError(t, err)

	// Verify webchat_thread was updated.
	var userID, projectID, agentID string
	err = db.QueryRow(`SELECT user_id, project_id, agent_id FROM webchat_thread`).Scan(&userID, &projectID, &agentID)
	require.NoError(t, err)
	require.Equal(t, "user1", userID)
	require.Equal(t, "proj1", projectID)
	require.Equal(t, "agent-uuid-1", agentID)

	// An agent's own outbound reply must not record reply affinity.
	var count int
	err = db.QueryRow(`SELECT COUNT(*) FROM webchat_conversation_context`).Scan(&count)
	require.NoError(t, err)
	require.Equal(t, 0, count, "agent web publish must not record affinity")
}

func TestWebChannelBus_Publish_AgentReplyKeepsUserAffinity(t *testing.T) {
	store, db := newTestWebChatStore(t)
	defer db.Close() //nolint:errcheck

	ctx := context.Background()
	require.NoError(t, store.RecordChannel(ctx, "user1", "proj1", "agent-uuid-1", "telegram", time.Now().UTC()))

	bus := NewWebChannelBus(slog.Default(), store)
	err := bus.Publish(ctx, "scion.project.proj1.user.user1.messages", &messages.StructuredMessage{
		Version:   messages.Version,
		Sender:    "agent:coder",
		SenderID:  "agent-uuid-1",
		Recipient: "user:alice",
		Msg:       "reply",
		Type:      messages.TypeInstruction,
		Channel:   "web",
	})
	require.NoError(t, err)

	ch, err := store.GetLastChannel(ctx, "user1", "proj1", "agent-uuid-1")
	require.NoError(t, err)
	require.Equal(t, "telegram", ch)
}

func TestWebChannelBus_Publish_UserWebMessageRecordsAffinity(t *testing.T) {
	store, db := newTestWebChatStore(t)
	defer db.Close() //nolint:errcheck

	ctx := context.Background()
	require.NoError(t, store.RecordChannel(ctx, "alice-uuid", "proj1", "coder-uuid", "telegram", time.Now().UTC()))

	bus := NewWebChannelBus(slog.Default(), store)
	err := bus.Publish(ctx, "scion.project.proj1.agent.coder.messages", &messages.StructuredMessage{
		Version:     messages.Version,
		Sender:      "user:alice",
		SenderID:    "alice-uuid",
		Recipient:   "agent:coder",
		RecipientID: "coder-uuid",
		Msg:         "hi",
		Type:        messages.TypeInstruction,
		Channel:     "web",
	})
	require.NoError(t, err)

	ch, err := store.GetLastChannel(ctx, "alice-uuid", "proj1", "coder-uuid")
	require.NoError(t, err)
	require.Equal(t, "web", ch)
}

func TestWebChannelBus_Publish_NilMessage(t *testing.T) {
	store, db := newTestWebChatStore(t)
	defer db.Close() //nolint:errcheck

	log := slog.Default()
	bus := NewWebChannelBus(log, store)

	// Nil message should not panic and should return nil.
	err := bus.Publish(context.Background(), "scion.project.proj1.user.user1.messages", nil)
	require.NoError(t, err)
}

func TestWebChannelBus_Publish_ObserverOnlyIgnored(t *testing.T) {
	store, db := newTestWebChatStore(t)
	defer db.Close() //nolint:errcheck

	log := slog.Default()
	bus := NewWebChannelBus(log, store)

	msg := &messages.StructuredMessage{
		Version:      messages.Version,
		Sender:       "agent:coder",
		SenderID:     "agent-uuid-1",
		Recipient:    "agent:reviewer",
		RecipientID:  "agent-uuid-2",
		Msg:          "agent-to-agent observation",
		Type:         messages.TypeInstruction,
		ObserverOnly: true,
	}
	err := bus.Publish(context.Background(), "scion.project.proj1.user.user1.messages", msg)
	require.NoError(t, err)

	var count int
	err = db.QueryRow("SELECT COUNT(*) FROM webchat_thread").Scan(&count)
	require.NoError(t, err)
	require.Equal(t, 0, count, "ObserverOnly messages must not create webchat_thread rows")
}

func TestWebChannelBus_Publish_BroadcastIgnored(t *testing.T) {
	store, db := newTestWebChatStore(t)
	defer db.Close() //nolint:errcheck

	log := slog.Default()
	bus := NewWebChannelBus(log, store)

	// Broadcast topic should be silently ignored (not conversation-scoped).
	msg := &messages.StructuredMessage{
		Version: messages.Version,
		Sender:  "system",
		Msg:     "broadcast",
		Type:    messages.TypeSystem,
	}
	err := bus.Publish(context.Background(), "scion.project.proj1.broadcast", msg)
	require.NoError(t, err)

	var count int
	err = db.QueryRow(`SELECT COUNT(*) FROM webchat_thread`).Scan(&count)
	require.NoError(t, err)
	require.Equal(t, 0, count)
}

func TestWebChannelBus_Publish_AgentTopic(t *testing.T) {
	store, db := newTestWebChatStore(t)
	defer db.Close() //nolint:errcheck

	log := slog.Default()
	bus := NewWebChannelBus(log, store)

	ctx := context.Background()
	// Simulate a user→agent message on an agent topic.
	topic := "scion.project.proj1.agent.coder.messages"
	msg := &messages.StructuredMessage{
		Version:     messages.Version,
		Sender:      "user:alice",
		SenderID:    "alice-uuid",
		Recipient:   "agent:coder",
		RecipientID: "coder-uuid",
		Msg:         "Hello from user",
		Type:        messages.TypeInstruction,
		Channel:     "web",
	}

	err := bus.Publish(ctx, topic, msg)
	require.NoError(t, err)

	// Phase 6 (O1 fix): for an agent topic, agentID is msg.RecipientID (UUID)
	// when available, not the slug from the topic. This normalizes both
	// directions to the same identifier form and prevents duplicate rows.
	var userID, agentID string
	err = db.QueryRow(`SELECT user_id, agent_id FROM webchat_thread`).Scan(&userID, &agentID)
	require.NoError(t, err)
	require.Equal(t, "alice-uuid", userID)
	require.Equal(t, "coder-uuid", agentID)
}

func TestWebChannelBus_Close(t *testing.T) {
	store, db := newTestWebChatStore(t)
	defer db.Close() //nolint:errcheck

	log := slog.Default()
	bus := NewWebChannelBus(log, store)
	require.NoError(t, bus.Close())
}

// --- Wave-2 WebChannelBus re-key tests ---

func TestWebChannelBus_Publish_TopicThread(t *testing.T) {
	store, db := newTestWebChatStore(t)
	defer db.Close() //nolint:errcheck

	// Pre-create a topic so TouchTopicActivity has a row to update.
	ctx := context.Background()
	topicID := "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	_, err := db.ExecContext(ctx,
		`INSERT INTO webchat_topic (id, project_id, name, is_general, created_by, created_at)
		 VALUES (?, 'proj1', 'design', 0, 'user1', datetime('now'))`,
		topicID)
	require.NoError(t, err)

	log := slog.Default()
	bus := NewWebChannelBus(log, store)

	// Publish a message with a topic conversation_id (matched by id or conversation_id).
	topic := "scion.project.proj1.user.user1.messages"
	msg := &messages.StructuredMessage{
		Version:        messages.Version,
		Sender:         "agent:coder",
		SenderID:       "agent-uuid-1",
		Recipient:      "user:alice",
		Msg:            "topic message",
		Type:           messages.TypeInstruction,
		Channel:        "web",
		ConversationID: topicID,
		Conversation: &messages.Conversation{
			Surface: "native",
			Kind:    "group",
		},
	}

	err = bus.Publish(ctx, topic, msg)
	require.NoError(t, err)

	// Verify webchat_topic was updated (last_activity_at is non-NULL).
	var activityAt string
	err = db.QueryRow(`SELECT last_activity_at FROM webchat_topic WHERE id = ?`, topicID).Scan(&activityAt)
	require.NoError(t, err)
	require.NotEmpty(t, activityAt, "TouchTopicActivity should have updated last_activity_at")

	// Verify webchat_thread was NOT updated (thread_id path takes precedence).
	var count int
	err = db.QueryRow(`SELECT COUNT(*) FROM webchat_thread`).Scan(&count)
	require.NoError(t, err)
	require.Equal(t, 0, count, "topic thread_id should NOT touch webchat_thread")
}

func TestWebChannelBus_Publish_DMThread(t *testing.T) {
	store, db := newTestWebChatStore(t)
	defer db.Close() //nolint:errcheck

	ctx := context.Background()
	agentUUID := "11111111-1111-4111-8111-111111111111"
	userUUID := "22222222-2222-4222-8222-222222222222"
	dmKey := "dm:agent:" + agentUUID + ":user:" + userUUID

	// Pre-create DM rows so TouchDMActivity has rows to update.
	for _, pid := range []string{userUUID, agentUUID} {
		_, err := db.ExecContext(ctx,
			`INSERT INTO webchat_dm (conversation_key, participant_id, peer_id, peer_kind)
			 VALUES (?, ?, 'peer', 'user')`, dmKey, pid)
		require.NoError(t, err)
	}

	log := slog.Default()
	bus := NewWebChannelBus(log, store)

	topic := "scion.project.proj1.user." + userUUID + ".messages"
	msg := &messages.StructuredMessage{
		Version:     messages.Version,
		Sender:      "agent:coder",
		SenderID:    agentUUID,
		Recipient:   "user:alice",
		RecipientID: userUUID,
		Msg:         "DM message",
		Type:        messages.TypeInstruction,
		Channel:     "web",
		Conversation: &messages.Conversation{
			Surface: "native",
			Kind:    "direct",
		},
	}

	err := bus.Publish(ctx, topic, msg)
	require.NoError(t, err)

	// Verify webchat_dm was updated (last_activity_at is non-NULL).
	var activityAt sql.NullString
	err = db.QueryRow(`SELECT last_activity_at FROM webchat_dm WHERE participant_id = ?`, userUUID).Scan(&activityAt)
	require.NoError(t, err)
	require.True(t, activityAt.Valid, "TouchDMActivity should have updated last_activity_at")

	// Verify webchat_thread was NOT updated (DM conversation path takes precedence).
	var count int
	err = db.QueryRow(`SELECT COUNT(*) FROM webchat_thread`).Scan(&count)
	require.NoError(t, err)
	require.Equal(t, 0, count, "DM conversation should NOT touch webchat_thread")
}

// When an agent is the first to speak in a DM, no webchat_dm rows exist yet.
// TouchDMActivity is a plain UPDATE, so Publish must register the participants
// first or the DM never appears in the rail and never shows as unread.
func TestWebChannelBus_Publish_DMThread_RegistersMissingRows(t *testing.T) {
	store, db := newTestWebChatStore(t)
	defer db.Close() //nolint:errcheck

	ctx := context.Background()
	agentUUID := "11111111-1111-4111-8111-111111111111"
	userUUID := "22222222-2222-4222-8222-222222222222"

	bus := NewWebChannelBus(slog.Default(), store)

	msg := &messages.StructuredMessage{
		Version:     messages.Version,
		Sender:      "agent:coder",
		SenderID:    agentUUID,
		Recipient:   "user:alice",
		RecipientID: userUUID,
		Msg:         "agent speaks first",
		Type:        messages.TypeInstruction,
		Channel:     "web",
		Conversation: &messages.Conversation{
			Surface: "native",
			Kind:    "direct",
		},
	}

	require.NoError(t, bus.Publish(ctx, "scion.project.proj1.user."+userUUID+".messages", msg))

	// Both participant rows must exist, each pointing at the other peer.
	dms, err := store.ListDMs(ctx, userUUID)
	require.NoError(t, err)
	require.Len(t, dms, 1, "user side of the DM should be registered")
	require.Equal(t, agentUUID, dms[0].PeerID)
	require.Equal(t, "agent", dms[0].PeerKind)

	dms, err = store.ListDMs(ctx, agentUUID)
	require.NoError(t, err)
	require.Len(t, dms, 1, "agent side of the DM should be registered")
	require.Equal(t, userUUID, dms[0].PeerID)
	require.Equal(t, "user", dms[0].PeerKind)
}

func TestWebChannelBus_Publish_LegacyAgentThread(t *testing.T) {
	store, db := newTestWebChatStore(t)
	defer db.Close() //nolint:errcheck

	log := slog.Default()
	bus := NewWebChannelBus(log, store)

	ctx := context.Background()
	// Message with no Conversation or ConversationID falls through to the
	// (userID, projectID, agentID) path and touches webchat_thread.
	topic := "scion.project.proj1.user.user1.messages"
	msg := &messages.StructuredMessage{
		Version:   messages.Version,
		Sender:    "agent:coder",
		SenderID:  "agent-uuid-1",
		Recipient: "user:alice",
		Msg:       "legacy message",
		Type:      messages.TypeInstruction,
		Channel:   "web",
	}

	err := bus.Publish(ctx, topic, msg)
	require.NoError(t, err)

	// Verify webchat_thread WAS updated (legacy path).
	var userID, projectID, agentID string
	err = db.QueryRow(`SELECT user_id, project_id, agent_id FROM webchat_thread`).Scan(&userID, &projectID, &agentID)
	require.NoError(t, err)
	require.Equal(t, "user1", userID)
	require.Equal(t, "proj1", projectID)
	require.Equal(t, "agent-uuid-1", agentID)
}

// --- Wave-2 TouchTopicActivity / TouchDMActivity empty messageID tests ---

func TestTouchTopicActivity_EmptyMessageID(t *testing.T) {
	store, db := newTestWebChatStore(t)
	defer db.Close() //nolint:errcheck

	ctx := context.Background()
	topicID := "topic-1"
	_, err := db.ExecContext(ctx,
		`INSERT INTO webchat_topic (id, project_id, name, is_general, created_by, created_at, last_message_id)
		 VALUES (?, 'proj1', 'test', 0, 'user1', datetime('now'), 'original-msg')`, topicID)
	require.NoError(t, err)

	// Touch with empty messageID — should update last_activity_at but NOT last_message_id.
	err = store.TouchTopicActivity(ctx, topicID, "")
	require.NoError(t, err)

	var lastMsgID string
	var activityAt string
	err = db.QueryRow(`SELECT last_message_id, last_activity_at FROM webchat_topic WHERE id = ?`, topicID).Scan(&lastMsgID, &activityAt)
	require.NoError(t, err)
	require.Equal(t, "original-msg", lastMsgID, "empty messageID should not overwrite last_message_id")
	require.NotEmpty(t, activityAt)
}

func TestTouchTopicActivity_WithMessageID(t *testing.T) {
	store, db := newTestWebChatStore(t)
	defer db.Close() //nolint:errcheck

	ctx := context.Background()
	topicID := "topic-2"
	_, err := db.ExecContext(ctx,
		`INSERT INTO webchat_topic (id, project_id, name, is_general, created_by, created_at)
		 VALUES (?, 'proj1', 'test2', 0, 'user1', datetime('now'))`, topicID)
	require.NoError(t, err)

	err = store.TouchTopicActivity(ctx, topicID, "msg-42")
	require.NoError(t, err)

	var lastMsgID string
	err = db.QueryRow(`SELECT last_message_id FROM webchat_topic WHERE id = ?`, topicID).Scan(&lastMsgID)
	require.NoError(t, err)
	require.Equal(t, "msg-42", lastMsgID)
}

func TestTouchDMActivity_EmptyMessageID(t *testing.T) {
	store, db := newTestWebChatStore(t)
	defer db.Close() //nolint:errcheck

	ctx := context.Background()
	dmKey := "dm:user:a:user:b"
	_, err := db.ExecContext(ctx,
		`INSERT INTO webchat_dm (conversation_key, participant_id, peer_id, peer_kind, last_message_id)
		 VALUES (?, 'a', 'b', 'user', 'old-msg')`, dmKey)
	require.NoError(t, err)

	err = store.TouchDMActivity(ctx, dmKey, "")
	require.NoError(t, err)

	var lastMsgID string
	var activityAt sql.NullString
	err = db.QueryRow(`SELECT last_message_id, last_activity_at FROM webchat_dm WHERE conversation_key = ?`, dmKey).Scan(&lastMsgID, &activityAt)
	require.NoError(t, err)
	require.Equal(t, "old-msg", lastMsgID, "empty messageID should not overwrite last_message_id")
	require.True(t, activityAt.Valid, "last_activity_at should be set")
}

func TestWebChannelBus_Publish_UntaggedFanout_SkipsAffinity(t *testing.T) {
	store, db := newTestWebChatStore(t)
	defer db.Close() //nolint:errcheck

	bus := NewWebChannelBus(slog.Default(), store)

	msg := &messages.StructuredMessage{
		Version:   messages.Version,
		Sender:    "agent:coder",
		SenderID:  "agent-uuid-1",
		Recipient: "user:alice",
		Msg:       "Hello",
		Type:      messages.TypeInstruction,
		Channel:   "", // untagged fan-out — must not record web affinity
	}

	err := bus.Publish(context.Background(), "scion.project.proj1.user.user1.messages", msg)
	require.NoError(t, err)

	var count int
	err = db.QueryRow(`SELECT COUNT(*) FROM webchat_conversation_context`).Scan(&count)
	require.NoError(t, err)
	require.Equal(t, 0, count, "untagged fan-out must not record web affinity")
}
