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

package entadapter

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
)

// initReactionTablesForTest creates the webchat tables ApplyReaction touches
// in the test database (both SQLite and Postgres).
func initReactionTablesForTest(t *testing.T, db *sql.DB, isPG bool) {
	t.Helper()
	tsType := "TEXT"
	if isPG {
		tsType = "TIMESTAMPTZ"
	}
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS webchat_message_ext (
			message_id TEXT PRIMARY KEY,
			reply_to_id TEXT,
			edited_at ` + tsType + `,
			deleted_at ` + tsType + `
		)`,
		`CREATE TABLE IF NOT EXISTS webchat_topic (
			id TEXT PRIMARY KEY,
			project_id TEXT NOT NULL,
			name TEXT NOT NULL,
			deleted_at ` + tsType + `
		)`,
		`CREATE TABLE IF NOT EXISTS webchat_message_reaction (
			message_id       TEXT NOT NULL,
			emoji            TEXT NOT NULL,
			actor_kind       TEXT NOT NULL,
			actor_id         TEXT NOT NULL,
			actor_ref        TEXT NOT NULL,
			conversation_key TEXT NOT NULL,
			conversation_id  TEXT NOT NULL,
			project_id       TEXT,
			reacted_at       ` + tsType + ` NOT NULL,
			source           TEXT,
			PRIMARY KEY (message_id, emoji, actor_kind, actor_id)
		)`,
		`CREATE TABLE IF NOT EXISTS webchat_message_reaction_rev (
			message_id TEXT PRIMARY KEY,
			rev        BIGINT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS webchat_reaction_event (
			message_id        TEXT PRIMARY KEY,
			event_id          TEXT NOT NULL,
			target_message_id TEXT NOT NULL,
			emoji             TEXT NOT NULL,
			op                TEXT NOT NULL,
			actor_kind        TEXT NOT NULL,
			actor_id          TEXT NOT NULL,
			source            TEXT
		)`,
		`CREATE TABLE IF NOT EXISTS webchat_message_recipient (
			message_id TEXT NOT NULL,
			agent_id   TEXT NOT NULL,
			via        TEXT NOT NULL,
			PRIMARY KEY (message_id, agent_id)
		)`,
	}
	for _, q := range stmts {
		_, err := db.Exec(q)
		require.NoError(t, err)
	}
}

func TestApplyReaction_AddRemoveIdempotentAndSeqActivity(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)
	db := clientDB(client)
	isPG := client.Driver().Dialect() == dialect.Postgres
	initReactionTablesForTest(t, db, isPG)

	projID := uuid.NewString()
	require.NoError(t, cs.CreateProject(ctx, &store.Project{
		ID:   projID,
		Name: "react-proj",
		Slug: "react-proj-" + projID[:8],
	}))

	archivedAt := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	lastAct := time.Date(2026, 11, 1, 9, 0, 0, 0, time.UTC)
	convID := uuid.NewString()
	require.NoError(t, cs.CreateConversation(ctx, &store.Conversation{
		ID:             convID,
		ProjectID:      &projID,
		Kind:           "group",
		Surface:        "native",
		ExternalRef:    "topic-1",
		DisplayName:    "general",
		LastActivityAt: lastAct,
		ArchivedAt:     &archivedAt,
	}))

	// Seed a live topic row matching ConversationKey.
	topicID := uuid.NewString()
	if isPG {
		_, err := db.Exec(`INSERT INTO webchat_topic (id, project_id, name) VALUES ($1, $2, 'general')`, topicID, projID)
		require.NoError(t, err)
	} else {
		_, err := db.Exec(`INSERT INTO webchat_topic (id, project_id, name) VALUES (?, ?, 'general')`, topicID, projID)
		require.NoError(t, err)
	}

	target := &store.Message{
		ID:             uuid.NewString(),
		ProjectID:      projID,
		Sender:         "user:alice@example.com",
		SenderID:       uuid.NewString(),
		Recipient:      "thread:" + topicID,
		Msg:            "ship it",
		Type:           messages.TypeChat,
		DispatchState:  store.MessageDispatchNoRecipient,
		Channel:        "web",
		ConversationID: convID,
		CreatedAt:      lastAct,
	}
	require.NoError(t, cs.CreateMessage(ctx, target))
	require.Equal(t, int64(1), target.ConversationSeq)

	// Re-archive the conversation (CreateMessage clears archived_at) so we can
	// verify ApplyReaction leaves archived_at and last_activity_at untouched.
	if isPG {
		_, err := db.Exec(`UPDATE conversations SET archived_at = $1, last_activity_at = $2 WHERE id = $3::uuid`, archivedAt, lastAct, convID)
		require.NoError(t, err)
	} else {
		_, err := db.Exec(`UPDATE conversations SET archived_at = ?, last_activity_at = ? WHERE id = ?`, archivedAt.UTC(), lastAct.UTC(), convID)
		require.NoError(t, err)
	}

	alice := store.ReactionActor{Kind: "user", ID: uuid.NewString(), Ref: "user:alice@example.com"}
	t1 := time.Date(2026, 12, 1, 12, 0, 0, 123456000, time.UTC)

	// 1. Add 👍 -> changed=true, rev=1, history row minted with seq=2, activity/archive untouched.
	ch1, err := cs.ApplyReaction(ctx, store.ApplyReactionInput{
		Op:              store.ReactionOpAdd,
		MessageID:       target.ID,
		ConversationID:  convID,
		ConversationKey: topicID,
		ProjectID:       projID,
		Emoji:           "👍",
		EmojiName:       "+1",
		Actor:           alice,
		HistoryMsgBody:  "alice reacted 👍 (+1)",
		Now:             t1,
	})
	require.NoError(t, err)
	assert.True(t, ch1.Changed)
	assert.Equal(t, int64(1), ch1.Rev)
	require.NotEmpty(t, ch1.HistoryMessageID)
	require.NotNil(t, ch1.HistoryRow)
	assert.Equal(t, messages.TypeReaction, ch1.HistoryRow.Type)
	assert.Equal(t, store.MessageDispatchNoRecipient, ch1.HistoryRow.DispatchState)
	assert.Equal(t, int64(2), ch1.HistoryRow.ConversationSeq)
	// A reaction history row has no recipient by construction; it must not
	// read back as a failed delivery.
	histRead, err := cs.GetMessage(ctx, ch1.HistoryMessageID)
	require.NoError(t, err)
	assert.Equal(t, store.MessageDispatchNoRecipient, histRead.DispatchState)
	assert.Empty(t, histRead.DeliveryStatus)
	targetRead, err := cs.GetMessage(ctx, target.ID)
	require.NoError(t, err)
	assert.Equal(t, store.DeliveryStatusFailed, targetRead.DeliveryStatus, "other message types keep the no_recipient mapping")
	require.Len(t, ch1.Summary.Items, 1)
	assert.Equal(t, "👍", ch1.Summary.Items[0].Emoji)
	assert.Equal(t, 1, ch1.Summary.Items[0].Count)
	assert.Equal(t, int64(1), ch1.Summary.Rev)

	getConvSeq := func() int64 {
		var seq int64
		if isPG {
			require.NoError(t, db.QueryRow(`SELECT last_message_seq FROM conversations WHERE id = $1::uuid`, convID).Scan(&seq))
		} else {
			require.NoError(t, db.QueryRow(`SELECT last_message_seq FROM conversations WHERE id = ?`, convID).Scan(&seq))
		}
		return seq
	}

	// Verify conversation last_activity_at and archived_at are untouched, while last_message_seq advanced to 2.
	convAfter, err := cs.GetConversation(ctx, convID)
	require.NoError(t, err)
	assert.Equal(t, int64(2), getConvSeq())
	assert.True(t, convAfter.LastActivityAt.Equal(lastAct), "last_activity_at changed: got %v want %v", convAfter.LastActivityAt, lastAct)
	require.NotNil(t, convAfter.ArchivedAt, "archived_at should remain set")
	assert.True(t, convAfter.ArchivedAt.Equal(archivedAt))

	// 2. Idempotent add -> changed=false, rev unchanged (1), no history row minted, seq still 2.
	chDup, err := cs.ApplyReaction(ctx, store.ApplyReactionInput{
		Op:              store.ReactionOpAdd,
		MessageID:       target.ID,
		ConversationID:  convID,
		ConversationKey: topicID,
		ProjectID:       projID,
		Emoji:           "👍",
		EmojiName:       "+1",
		Actor:           alice,
		Now:             t1.Add(time.Second),
	})
	require.NoError(t, err)
	assert.False(t, chDup.Changed)
	assert.Equal(t, int64(1), chDup.Rev)
	assert.Empty(t, chDup.HistoryMessageID)
	assert.Nil(t, chDup.HistoryRow)
	require.Len(t, chDup.Summary.Items, 1)
	assert.Equal(t, int64(1), chDup.Summary.Rev)

	assert.Equal(t, int64(2), getConvSeq())

	// 3. Remove 👍 -> changed=true, rev=2, history row minted with seq=3, summary items empty.
	chRem, err := cs.ApplyReaction(ctx, store.ApplyReactionInput{
		Op:              store.ReactionOpRemove,
		MessageID:       target.ID,
		ConversationID:  convID,
		ConversationKey: topicID,
		ProjectID:       projID,
		Emoji:           "👍",
		EmojiName:       "+1",
		Actor:           alice,
		HistoryMsgBody:  "alice removed 👍 (+1)",
		Now:             t1.Add(2 * time.Second),
	})
	require.NoError(t, err)
	assert.True(t, chRem.Changed)
	assert.Equal(t, int64(2), chRem.Rev)
	require.NotEmpty(t, chRem.HistoryMessageID)
	assert.Equal(t, int64(3), chRem.HistoryRow.ConversationSeq)
	assert.Empty(t, chRem.Summary.Items)
	assert.Equal(t, int64(2), chRem.Summary.Rev)

	// 4. Idempotent remove -> changed=false, rev still 2, no history row minted.
	chRemDup, err := cs.ApplyReaction(ctx, store.ApplyReactionInput{
		Op:              store.ReactionOpRemove,
		MessageID:       target.ID,
		ConversationID:  convID,
		ConversationKey: topicID,
		ProjectID:       projID,
		Emoji:           "👍",
		EmojiName:       "+1",
		Actor:           alice,
		Now:             t1.Add(3 * time.Second),
	})
	require.NoError(t, err)
	assert.False(t, chRemDup.Changed)
	assert.Equal(t, int64(2), chRemDup.Rev)
	assert.Empty(t, chRemDup.HistoryMessageID)

	// 5. Reacting to a TypeReaction history row -> ErrReactionInvalidTarget.
	_, err = cs.ApplyReaction(ctx, store.ApplyReactionInput{
		Op:              store.ReactionOpAdd,
		MessageID:       ch1.HistoryMessageID,
		ConversationID:  convID,
		ConversationKey: topicID,
		ProjectID:       projID,
		Emoji:           "👍",
		EmojiName:       "+1",
		Actor:           alice,
	})
	assert.ErrorIs(t, err, store.ErrReactionInvalidTarget)
}

func TestApplyReaction_NoticeMintingFlapThrottleAndFeedExclusion(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)
	db := clientDB(client)
	isPG := client.Driver().Dialect() == dialect.Postgres
	initReactionTablesForTest(t, db, isPG)

	projID := uuid.NewString()
	require.NoError(t, cs.CreateProject(ctx, &store.Project{
		ID:   projID,
		Name: "notice-proj",
		Slug: "notice-proj-" + projID[:8],
	}))
	convID := uuid.NewString()
	topicID := "topic-notice-" + uuid.NewString()[:8]
	t0 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	require.NoError(t, cs.CreateConversation(ctx, &store.Conversation{
		ID:             convID,
		ProjectID:      &projID,
		Kind:           "group",
		Surface:        "native",
		ExternalRef:    "thread:" + projID + ":" + topicID,
		LastActivityAt: t0,
	}))
	if isPG {
		_, err := db.Exec(`INSERT INTO webchat_topic (id, project_id, name) VALUES ($1, $2, 'notice-topic')`, topicID, projID)
		require.NoError(t, err)
	} else {
		_, err := db.Exec(`INSERT INTO webchat_topic (id, project_id, name) VALUES (?, ?, 'notice-topic')`, topicID, projID)
		require.NoError(t, err)
	}

	agentA := uuid.NewString()
	agentB := uuid.NewString()
	alice := store.ReactionActor{Kind: "user", ID: uuid.NewString(), Ref: "user:alice@example.com"}

	target := &store.Message{
		ID:             uuid.NewString(),
		ProjectID:      projID,
		Sender:         "agent:agent-a",
		SenderID:       agentA,
		Recipient:      "thread:" + topicID,
		Msg:            "Plan: ship P4b",
		Type:           messages.TypeChat,
		DispatchState:  store.MessageDispatchNoRecipient,
		Channel:        "web",
		ConversationID: convID,
		CreatedAt:      t0,
	}
	require.NoError(t, cs.CreateMessage(ctx, target))

	recipients := []store.ReactionNoticeRecipient{
		{AgentID: agentA, Recipient: "agent:agent-a", Body: "alice reacted to your message"},
		{AgentID: agentB, Recipient: "agent:agent-b", Body: "alice reacted to a message you received"},
	}

	// 1. Six effective changes within 10 minutes each mint notices for both agents.
	emojis := []string{"👍", "🚀", "🎉"}
	step := 0
	for _, em := range emojis {
		for _, op := range []store.ReactionOp{store.ReactionOpAdd, store.ReactionOpRemove} {
			step++
			ch, err := cs.ApplyReaction(ctx, store.ApplyReactionInput{
				Op:               op,
				MessageID:        target.ID,
				ConversationID:   convID,
				ConversationKey:  topicID,
				ProjectID:        projID,
				Emoji:            em,
				Actor:            alice,
				HistoryMsgBody:   fmt.Sprintf("step %d", step),
				NoticeRecipients: recipients,
				Now:              t0.Add(time.Duration(step) * 30 * time.Second),
			})
			require.NoError(t, err)
			require.True(t, ch.Changed)
			require.NotEmpty(t, ch.HistoryMessageID)
			require.Len(t, ch.NoticeRows, 2, "step %d must mint 2 notices", step)
			assert.Empty(t, ch.ThrottledRecipients)
			for _, nr := range ch.NoticeRows {
				assert.Equal(t, messages.TypeReactionNotice, nr.Type)
				assert.Equal(t, store.MessageDispatchPending, nr.DispatchState)
				assert.NotEmpty(t, nr.RecipientID)
				assert.Equal(t, nr.RecipientID, nr.AgentID)
			}
		}
	}

	// 2. 7th change within 10 minutes: history row minted, notices throttled for both.
	ch7, err := cs.ApplyReaction(ctx, store.ApplyReactionInput{
		Op:               store.ReactionOpAdd,
		MessageID:        target.ID,
		ConversationID:   convID,
		ConversationKey:  topicID,
		ProjectID:        projID,
		Emoji:            "👀",
		Actor:            alice,
		HistoryMsgBody:   "step 7",
		NoticeRecipients: recipients,
		Now:              t0.Add(5 * time.Minute),
	})
	require.NoError(t, err)
	require.True(t, ch7.Changed)
	require.NotEmpty(t, ch7.HistoryMessageID, "7th change must still mint history row")
	assert.Empty(t, ch7.NoticeRows, "7th change within 10m must mint no notices")
	assert.ElementsMatch(t, []string{agentA, agentB}, ch7.ThrottledRecipients)

	// 3. No-op add mints neither history nor notice.
	chNoop, err := cs.ApplyReaction(ctx, store.ApplyReactionInput{
		Op:               store.ReactionOpAdd,
		MessageID:        target.ID,
		ConversationID:   convID,
		ConversationKey:  topicID,
		ProjectID:        projID,
		Emoji:            "👀",
		Actor:            alice,
		NoticeRecipients: recipients,
		Now:              t0.Add(6 * time.Minute),
	})
	require.NoError(t, err)
	assert.False(t, chNoop.Changed)
	assert.Empty(t, chNoop.HistoryMessageID)
	assert.Empty(t, chNoop.NoticeRows)

	// 4. After the 10-minute window passes, notices are minted again.
	chAfter, err := cs.ApplyReaction(ctx, store.ApplyReactionInput{
		Op:               store.ReactionOpRemove,
		MessageID:        target.ID,
		ConversationID:   convID,
		ConversationKey:  topicID,
		ProjectID:        projID,
		Emoji:            "👀",
		Actor:            alice,
		HistoryMsgBody:   "after window",
		NoticeRecipients: []store.ReactionNoticeRecipient{recipients[0]},
		Now:              t0.Add(15 * time.Minute),
	})
	require.NoError(t, err)
	require.True(t, chAfter.Changed)
	require.Len(t, chAfter.NoticeRows, 1)
	assert.Empty(t, chAfter.ThrottledRecipients)

	// 5. Reacting to a TypeReactionNotice row -> ErrReactionInvalidTarget.
	_, err = cs.ApplyReaction(ctx, store.ApplyReactionInput{
		Op:              store.ReactionOpAdd,
		MessageID:       chAfter.NoticeRows[0].ID,
		ConversationID:  convID,
		ConversationKey: topicID,
		ProjectID:       projID,
		Emoji:           "👍",
		Actor:           alice,
		Now:             t0.Add(16 * time.Minute),
	})
	assert.ErrorIs(t, err, store.ErrReactionInvalidTarget)

	// 6. ListConversationFeed excludes TypeReactionNotice rows while keeping
	// target and all 8 TypeReaction history rows.
	feedPage, err := cs.ListConversationFeed(ctx, store.ConversationFeedQuery{
		ConversationID: convID,
		AfterSeq:       0,
		Limit:          50,
		Filter:         store.ConversationFeedFilterAll,
	})
	require.NoError(t, err)
	require.Len(t, feedPage.Messages, 9, "feed must include target + 8 TypeReaction rows and 0 TypeReactionNotice rows")
	for _, m := range feedPage.Messages {
		assert.NotEqual(t, messages.TypeReactionNotice, m.Type)
	}
}

func TestApplyReaction_Guards(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)
	db := clientDB(client)
	isPG := client.Driver().Dialect() == dialect.Postgres
	initReactionTablesForTest(t, db, isPG)

	projID := uuid.NewString()
	require.NoError(t, cs.CreateProject(ctx, &store.Project{
		ID:   projID,
		Name: "guard-proj",
		Slug: "guard-proj-" + projID[:8],
	}))

	alice := store.ReactionActor{Kind: "user", ID: uuid.NewString(), Ref: "user:alice@example.com"}

	// Non-native surface -> ErrReactionUnsupportedSurface.
	extConvID := uuid.NewString()
	require.NoError(t, cs.CreateConversation(ctx, &store.Conversation{
		ID:          extConvID,
		ProjectID:   &projID,
		Kind:        "group",
		Surface:     "discord",
		ExternalRef: "discord-chan-1",
	}))
	extMsg := &store.Message{
		ID:             uuid.NewString(),
		ProjectID:      projID,
		Sender:         alice.Ref,
		SenderID:       alice.ID,
		Recipient:      "thread:discord-chan-1",
		Msg:            "hello discord",
		Type:           messages.TypeChat,
		DispatchState:  store.MessageDispatchNoRecipient,
		Channel:        "discord",
		ConversationID: extConvID,
	}
	require.NoError(t, cs.CreateMessage(ctx, extMsg))

	_, err := cs.ApplyReaction(ctx, store.ApplyReactionInput{
		Op:             store.ReactionOpAdd,
		MessageID:      extMsg.ID,
		ConversationID: extConvID,
		ProjectID:      projID,
		Emoji:          "👍",
		EmojiName:      "+1",
		Actor:          alice,
	})
	assert.ErrorIs(t, err, store.ErrReactionUnsupportedSurface)

	// Native conversation with soft-deleted message -> ErrNotFound.
	natConvID := uuid.NewString()
	require.NoError(t, cs.CreateConversation(ctx, &store.Conversation{
		ID:          natConvID,
		ProjectID:   &projID,
		Kind:        "group",
		Surface:     "native",
		ExternalRef: "topic-del",
	}))
	natMsg := &store.Message{
		ID:             uuid.NewString(),
		ProjectID:      projID,
		Sender:         alice.Ref,
		SenderID:       alice.ID,
		Recipient:      "thread:topic-del",
		Msg:            "to be deleted",
		Type:           messages.TypeChat,
		DispatchState:  store.MessageDispatchNoRecipient,
		Channel:        "web",
		ConversationID: natConvID,
	}
	require.NoError(t, cs.CreateMessage(ctx, natMsg))

	if isPG {
		_, err = db.Exec(`INSERT INTO webchat_message_ext (message_id, deleted_at) VALUES ($1, NOW())`, natMsg.ID)
	} else {
		_, err = db.Exec(`INSERT INTO webchat_message_ext (message_id, deleted_at) VALUES (?, ?)`, natMsg.ID, time.Now().UTC().Format(time.RFC3339Nano))
	}
	require.NoError(t, err)

	_, err = cs.ApplyReaction(ctx, store.ApplyReactionInput{
		Op:             store.ReactionOpAdd,
		MessageID:      natMsg.ID,
		ConversationID: natConvID,
		ProjectID:      projID,
		Emoji:          "👍",
		EmojiName:      "+1",
		Actor:          alice,
	})
	assert.ErrorIs(t, err, store.ErrNotFound)

	// Deleted conversation -> ErrNotFound.
	delConvID := uuid.NewString()
	delAt := time.Now().UTC()
	require.NoError(t, cs.CreateConversation(ctx, &store.Conversation{
		ID:          delConvID,
		ProjectID:   &projID,
		Kind:        "group",
		Surface:     "native",
		ExternalRef: "topic-gone",
		DeletedAt:   &delAt,
	}))
	delConvMsg := &store.Message{
		ID:             uuid.NewString(),
		ProjectID:      projID,
		Sender:         alice.Ref,
		SenderID:       alice.ID,
		Recipient:      "thread:topic-gone",
		Msg:            "in deleted conv",
		Type:           messages.TypeChat,
		DispatchState:  store.MessageDispatchNoRecipient,
		Channel:        "web",
		ConversationID: delConvID,
	}
	require.NoError(t, cs.CreateMessage(ctx, delConvMsg))

	_, err = cs.ApplyReaction(ctx, store.ApplyReactionInput{
		Op:             store.ReactionOpAdd,
		MessageID:      delConvMsg.ID,
		ConversationID: delConvID,
		ProjectID:      projID,
		Emoji:          "👍",
		EmojiName:      "+1",
		Actor:          alice,
	})
	assert.ErrorIs(t, err, store.ErrNotFound)

	// Soft-deleted topic only (conversation and message ext still live) -> ErrNotFound.
	delTopicConvID := uuid.NewString()
	delTopicID := uuid.NewString()
	require.NoError(t, cs.CreateConversation(ctx, &store.Conversation{
		ID:          delTopicConvID,
		ProjectID:   &projID,
		Kind:        "group",
		Surface:     "native",
		ExternalRef: "topic-only-deleted",
	}))
	if isPG {
		_, err = db.Exec(`INSERT INTO webchat_topic (id, project_id, name, deleted_at) VALUES ($1, $2, 'gone-topic', NOW())`, delTopicID, projID)
	} else {
		_, err = db.Exec(`INSERT INTO webchat_topic (id, project_id, name, deleted_at) VALUES (?, ?, 'gone-topic', ?)`, delTopicID, projID, time.Now().UTC().Format(time.RFC3339Nano))
	}
	require.NoError(t, err)
	delTopicMsg := &store.Message{
		ID:             uuid.NewString(),
		ProjectID:      projID,
		Sender:         alice.Ref,
		SenderID:       alice.ID,
		Recipient:      "thread:" + delTopicID,
		Msg:            "in deleted topic",
		Type:           messages.TypeChat,
		DispatchState:  store.MessageDispatchNoRecipient,
		Channel:        "web",
		ConversationID: delTopicConvID,
	}
	require.NoError(t, cs.CreateMessage(ctx, delTopicMsg))

	_, err = cs.ApplyReaction(ctx, store.ApplyReactionInput{
		Op:              store.ReactionOpAdd,
		MessageID:       delTopicMsg.ID,
		ConversationID:  delTopicConvID,
		ConversationKey: delTopicID,
		ProjectID:       projID,
		Emoji:           "👍",
		EmojiName:       "+1",
		Actor:           alice,
	})
	assert.ErrorIs(t, err, store.ErrNotFound)
}

func TestApplyReaction_PopulatesActorViewSource(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)
	db := clientDB(client)
	isPG := client.Driver().Dialect() == dialect.Postgres
	initReactionTablesForTest(t, db, isPG)

	projID := uuid.NewString()
	require.NoError(t, cs.CreateProject(ctx, &store.Project{
		ID:   projID,
		Name: "source-proj",
		Slug: "source-proj-" + projID[:8],
	}))
	convID := uuid.NewString()
	topicID := uuid.NewString()
	require.NoError(t, cs.CreateConversation(ctx, &store.Conversation{
		ID:          convID,
		ProjectID:   &projID,
		Kind:        "group",
		Surface:     "native",
		ExternalRef: "topic-source-test",
	}))
	if isPG {
		_, err := db.Exec(`INSERT INTO webchat_topic (id, project_id, name) VALUES ($1, $2, 'source-topic')`, topicID, projID)
		require.NoError(t, err)
	} else {
		_, err := db.Exec(`INSERT INTO webchat_topic (id, project_id, name) VALUES (?, ?, 'source-topic')`, topicID, projID)
		require.NoError(t, err)
	}

	alice := store.ReactionActor{Kind: "user", ID: uuid.NewString(), Ref: "user:alice@example.com"}
	bot := store.ReactionActor{Kind: "agent", ID: uuid.NewString(), Ref: "agent:helper"}
	msg := &store.Message{
		ID:             uuid.NewString(),
		ProjectID:      projID,
		Sender:         alice.Ref,
		SenderID:       alice.ID,
		Recipient:      "thread:" + topicID,
		Msg:            "hello",
		Type:           messages.TypeChat,
		DispatchState:  store.MessageDispatchNoRecipient,
		Channel:        "web",
		ConversationID: convID,
	}
	require.NoError(t, cs.CreateMessage(ctx, msg))

	t0 := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	selfChange, err := cs.ApplyReaction(ctx, store.ApplyReactionInput{
		Op:              store.ReactionOpAdd,
		MessageID:       msg.ID,
		ConversationID:  convID,
		ConversationKey: topicID,
		ProjectID:       projID,
		Emoji:           "👍",
		EmojiName:       "+1",
		Actor:           alice,
		Now:             t0,
	})
	require.NoError(t, err)
	require.True(t, selfChange.Changed)
	require.Len(t, selfChange.Summary.Items, 1)
	require.Len(t, selfChange.Summary.Items[0].Actors, 1)
	assert.Empty(t, selfChange.Summary.Items[0].Actors[0].Source)

	const trigSource = "trigger:aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	trigChange, err := cs.ApplyReaction(ctx, store.ApplyReactionInput{
		Op:              store.ReactionOpAdd,
		MessageID:       msg.ID,
		ConversationID:  convID,
		ConversationKey: topicID,
		ProjectID:       projID,
		Emoji:           "👍",
		EmojiName:       "+1",
		Actor:           bot,
		Source:          trigSource,
		Now:             t0.Add(time.Second),
	})
	require.NoError(t, err)
	require.True(t, trigChange.Changed)
	require.Len(t, trigChange.Summary.Items, 1)
	require.Len(t, trigChange.Summary.Items[0].Actors, 2)
	assert.Empty(t, trigChange.Summary.Items[0].Actors[0].Source)
	assert.Equal(t, trigSource, trigChange.Summary.Items[0].Actors[1].Source)
}
