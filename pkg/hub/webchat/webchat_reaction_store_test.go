//go:build !no_sqlite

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

package webchat

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtestutil"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type reactionStoreEnv struct {
	wcs            WebChatStore
	reactions      MessageReactionStore
	stars          MessageStarStore
	reinit         func(t *testing.T)
	insertRx       func(t *testing.T, msgID, emoji, kind, actorID, actorRef, convKey, convID, projID string, at time.Time)
	setRev         func(t *testing.T, msgID string, rev int64)
	getRev         func(t *testing.T, msgID string) int64
	hasRev         func(t *testing.T, msgID string) bool
	insertEv       func(t *testing.T, rowID, eventID, targetID, emoji, op, kind, actorID string)
	insertRecip    func(t *testing.T, msgID, agentID, via string)
	countRecip     func(t *testing.T, msgID string) int
	countRx        func(t *testing.T, msgID string) int
	countEv        func(t *testing.T, rowID string) int
	insertMsg      func(t *testing.T, id, projID, convID, msgType, body string, created time.Time)
	insertDMMsg    func(t *testing.T, id, dmKey, convID, body string, created time.Time)
	seedDMConv     func(t *testing.T, convID, dmKey string)
	getRxKeys      func(t *testing.T, msgID string) (convKey, convID, projID string)
	failDMDelete   func(t *testing.T) func()
	setBeforeReads func(fn func())
	migCount       func(t *testing.T) int
}

func testMessageReactionStoreContract(t *testing.T, env reactionStoreEnv) {
	ctx := context.Background()
	rs := env.reactions
	require.NotNil(t, rs)

	// Idempotent Init records one migration row.
	env.reinit(t)
	assert.Equal(t, 1, env.migCount(t))

	msg1 := uuid.NewString()
	msg2 := uuid.NewString()
	convID := uuid.NewString()
	projID := uuid.NewString()
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

	// Seed 12 actors on msg1 with 👍 (to verify ReactionSummaryActorCap=10 vs Detail=12)
	// and 1 actor with 🚀 later (to verify ordering by earliest reacted_at).
	for i := 0; i < 12; i++ {
		uid := fmt.Sprintf("user-%02d", i)
		env.insertRx(t, msg1, "👍", "user", uid, "user:"+uid+"@test.com", "topic-1", convID, projID, base.Add(time.Duration(i)*time.Second))
	}
	env.insertRx(t, msg1, "🚀", "user", "user-rocket", "user:rocket@test.com", "topic-1", convID, projID, base.Add(30*time.Second))
	env.setRev(t, msg1, 13)

	// Batch ListMessageReactions: msg1 present, msg2 absent.
	// Passing user-11 (the 12th actor, beyond the 10-actor cap) still sets Mine=true.
	got, err := rs.ListMessageReactions(ctx, []string{msg1, msg2, msg1, ""}, "user", "user-11")
	require.NoError(t, err)
	assert.NotContains(t, got, msg2)
	require.Contains(t, got, msg1)
	assert.Equal(t, int64(13), got[msg1].Rev)
	require.Len(t, got[msg1].Items, 2)
	assert.Equal(t, "👍", got[msg1].Items[0].Emoji)
	assert.Equal(t, "+1", got[msg1].Items[0].Name)
	assert.Equal(t, 12, got[msg1].Items[0].Count)
	assert.True(t, got[msg1].Items[0].Mine)
	assert.Len(t, got[msg1].Items[0].Actors, ReactionSummaryActorCap)
	assert.Equal(t, "user-00", got[msg1].Items[0].Actors[0].ID)
	assert.Equal(t, "🚀", got[msg1].Items[1].Emoji)
	assert.Equal(t, "rocket", got[msg1].Items[1].Name)
	assert.Equal(t, 1, got[msg1].Items[1].Count)
	assert.False(t, got[msg1].Items[1].Mine)

	// Detail returns all 12 actors uncapped.
	detail, err := rs.GetMessageReactionDetail(ctx, msg1, "user", "user-11")
	require.NoError(t, err)
	assert.Equal(t, int64(13), detail.Rev)
	require.Len(t, detail.Items, 2)
	assert.Len(t, detail.Items[0].Actors, 12)
	assert.True(t, detail.Items[0].Mine)

	// ListReactionEvents batch lookup.
	row1 := uuid.NewString()
	row2 := uuid.NewString()
	env.insertEv(t, row1, row1, msg1, "👍", "add", "user", "user-00")
	env.insertEv(t, row2, row2, msg1, "👍", "remove", "user", "user-00")
	evs, err := rs.ListReactionEvents(ctx, []string{row1, row2, uuid.NewString()})
	require.NoError(t, err)
	assert.Len(t, evs, 2)
	assert.Equal(t, msg1, evs[row1].TargetMessageID)
	assert.Equal(t, "add", evs[row1].Op)
	assert.Equal(t, "remove", evs[row2].Op)

	// Writer #2: MarkMessageDeletedAndClearDependents clears reactions and bumps rev atomically,
	// while preserving webchat_reaction_event rows. ListMessageReactions still returns {rev, items: []}
	// for msg1 (which has a rev row) while omitting never-reacted msg2.
	_, clearedRev, err := env.stars.MarkMessageDeletedAndClearDependents(ctx, msg1, base.Add(time.Minute))
	require.NoError(t, err)
	assert.Equal(t, int64(14), clearedRev, "MarkMessageDeletedAndClearDependents must return the bumped reaction rev")
	afterDel, err := rs.ListMessageReactions(ctx, []string{msg1, msg2}, "user", "user-11")
	require.NoError(t, err)
	assert.NotContains(t, afterDel, msg2, "never-reacted message must remain omitted")
	require.Contains(t, afterDel, msg1, "message with rev row must return empty items so clients clear stale chips")
	assert.Equal(t, int64(14), afterDel[msg1].Rev)
	assert.NotNil(t, afterDel[msg1].Items)
	assert.Empty(t, afterDel[msg1].Items)
	assert.Equal(t, int64(14), env.getRev(t, msg1))
	evsAfter, err := rs.ListReactionEvents(ctx, []string{row1})
	require.NoError(t, err)
	assert.Len(t, evsAfter, 1)

	// SearchChatMessages excludes hub-minted reaction and reaction-notice rows
	// on both SQLite and Postgres while still returning matching ordinary messages.
	searchTopicID := uuid.NewString()
	searchConvID := uuid.NewString()
	require.NoError(t, env.wcs.CreateTopic(ctx, WebChatTopic{
		ID:             searchTopicID,
		ProjectID:      projID,
		Name:           "search-reactions",
		ConversationID: searchConvID,
		CreatedBy:      "user-00",
		CreatedAt:      base,
		LastActivityAt: base,
	}))
	chatMsgID := uuid.NewString()
	rxRowID := uuid.NewString()
	rxNoticeID := uuid.NewString()
	env.insertMsg(t, chatMsgID, projID, searchConvID, "chat", "Alice shipped the release", base)
	env.insertMsg(t, rxRowID, projID, searchConvID, messages.TypeReaction, "Alice reacted 👍 (+1)", base.Add(time.Second))
	env.insertMsg(t, rxNoticeID, projID, searchConvID, messages.TypeReactionNotice, "Alice reacted 👍 (+1) to your message", base.Add(2*time.Second))

	resAlice, _, err := env.wcs.SearchChatMessages(ctx, ChatSearchFilter{
		Query:           "Alice",
		ConversationKey: searchTopicID,
		Limit:           20,
	})
	require.NoError(t, err)
	require.Len(t, resAlice, 1, "search must return only the ordinary chat message")
	assert.Equal(t, chatMsgID, resAlice[0].MessageID)

	resReacted, _, err := env.wcs.SearchChatMessages(ctx, ChatSearchFilter{
		Query:           "reacted",
		ConversationKey: searchTopicID,
		Limit:           20,
	})
	require.NoError(t, err)
	assert.Empty(t, resReacted, "search must never return reaction or reaction-notice rows")

	// PromoteDM re-keys surviving reaction rows to the new topic's
	// conversation_key, conversation_id, and project_id in the same
	// transaction, and rolls back if a later promotion step fails.
	dmUserID := uuid.NewString()
	dmAgentID := uuid.NewString()
	dmKey := fmt.Sprintf("dm:agent:%s:user:%s", dmAgentID, dmUserID)
	dmConvID := uuid.NewString()
	env.seedDMConv(t, dmConvID, dmKey)
	require.NoError(t, env.wcs.UpsertDM(ctx, WebChatDM{
		ConversationKey: dmKey,
		ParticipantID:   dmUserID,
		PeerID:          dmAgentID,
		PeerKind:        "agent",
		LastActivityAt:  base,
	}))
	dmMsgLive := uuid.NewString()
	dmMsgDel := uuid.NewString()
	env.insertDMMsg(t, dmMsgLive, dmKey, dmConvID, "live dm message", base)
	env.insertDMMsg(t, dmMsgDel, dmKey, dmConvID, "deleted dm message", base.Add(time.Second))
	env.insertRx(t, dmMsgLive, "👍", "user", dmUserID, "user:dm@test.com", dmKey, dmConvID, "", base)
	env.insertRx(t, dmMsgDel, "🚀", "user", dmUserID, "user:dm@test.com", dmKey, dmConvID, "", base)
	_, dmClearedRev, err := env.stars.MarkMessageDeletedAndClearDependents(ctx, dmMsgDel, base.Add(2*time.Second))
	require.NoError(t, err)
	assert.Equal(t, int64(1), dmClearedRev)

	promotedTopicID := "promoted-rx-" + uuid.NewString()[:8]
	promoted, err := env.wcs.PromoteDM(ctx, WebChatTopic{
		ID:        promotedTopicID,
		ProjectID: projID,
		Name:      "Promoted Reactions",
		CreatedBy: dmUserID,
	}, PromoteKeys{
		DMKey:                dmKey,
		DirectConversationID: dmConvID,
	})
	require.NoError(t, err)
	require.NotNil(t, promoted)
	gotKey, gotConvID, gotProjID := env.getRxKeys(t, dmMsgLive)
	assert.Equal(t, promoted.ID, gotKey, "promoted reaction must carry new topic conversation_key")
	assert.Equal(t, promoted.ConversationID, gotConvID, "promoted reaction must carry new topic conversation_id")
	assert.Equal(t, projID, gotProjID, "promoted reaction must carry new topic project_id")

	// Forced failure at Step 4 (DELETE FROM webchat_dm) must roll back the
	// reaction key update atomically.
	dmKey2 := fmt.Sprintf("dm:agent:%s:user:%s", uuid.NewString(), dmUserID)
	dmConvID2 := uuid.NewString()
	env.seedDMConv(t, dmConvID2, dmKey2)
	require.NoError(t, env.wcs.UpsertDM(ctx, WebChatDM{
		ConversationKey: dmKey2,
		ParticipantID:   dmUserID,
		PeerID:          dmAgentID,
		PeerKind:        "agent",
		LastActivityAt:  base,
	}))
	dmMsg2 := uuid.NewString()
	env.insertDMMsg(t, dmMsg2, dmKey2, dmConvID2, "rollback dm message", base)
	env.insertRx(t, dmMsg2, "👀", "user", dmUserID, "user:dm@test.com", dmKey2, dmConvID2, "", base)
	unfail := env.failDMDelete(t)
	_, err = env.wcs.PromoteDM(ctx, WebChatTopic{
		ID:        "promoted-rollback-" + uuid.NewString()[:8],
		ProjectID: projID,
		Name:      "Promoted Rollback",
		CreatedBy: dmUserID,
	}, PromoteKeys{
		DMKey:                dmKey2,
		DirectConversationID: dmConvID2,
	})
	unfail()
	require.Error(t, err)
	gotKey2, gotConvID2, gotProjID2 := env.getRxKeys(t, dmMsg2)
	assert.Equal(t, dmKey2, gotKey2, "failed PromoteDM must roll back reaction conversation_key")
	assert.Equal(t, dmConvID2, gotConvID2, "failed PromoteDM must roll back reaction conversation_id")
	assert.Empty(t, gotProjID2, "failed PromoteDM must roll back reaction project_id")

	// Rev-before-rows read ordering: a write committed between reading rev and
	// reading reaction rows must never pair older items with a newer rev.
	skewMsg := uuid.NewString()
	env.insertRx(t, skewMsg, "👍", "user", "u1", "user:u1@test.com", "topic-skew", convID, projID, base)
	env.setRev(t, skewMsg, 1)

	injected := false
	env.setBeforeReads(func() {
		if injected {
			return
		}
		injected = true
		env.insertRx(t, skewMsg, "🚀", "user", "u2", "user:u2@test.com", "topic-skew", convID, projID, base.Add(time.Second))
		env.setRev(t, skewMsg, 2)
	})
	skewList, err := rs.ListMessageReactions(ctx, []string{skewMsg}, "user", "u1")
	env.setBeforeReads(nil)
	require.NoError(t, err)
	require.Contains(t, skewList, skewMsg)
	assert.Equal(t, int64(1), skewList[skewMsg].Rev, "ListMessageReactions must read rev before rows so items are at least as new as rev")
	assert.Len(t, skewList[skewMsg].Items, 2)

	// Same invariant for GetMessageReactionDetail.
	injected = false
	env.setBeforeReads(func() {
		if injected {
			return
		}
		injected = true
		env.insertRx(t, skewMsg, "🎉", "user", "u3", "user:u3@test.com", "topic-skew", convID, projID, base.Add(2*time.Second))
		env.setRev(t, skewMsg, 3)
	})
	skewDetail, err := rs.GetMessageReactionDetail(ctx, skewMsg, "user", "u1")
	env.setBeforeReads(nil)
	require.NoError(t, err)
	assert.Equal(t, int64(2), skewDetail.Rev, "GetMessageReactionDetail must read rev before rows so items are at least as new as rev")
	assert.Len(t, skewDetail.Items, 3)

	// webchat_message_recipient: insert-only with ON CONFLICT DO NOTHING, ordered by agent_id.
	recipMsg := uuid.NewString()
	agA := "agent-a-" + uuid.NewString()[:8]
	agB := "agent-b-" + uuid.NewString()[:8]
	require.NoError(t, rs.RecordMessageRecipients(ctx, recipMsg, []MessageRecipient{
		{MessageID: recipMsg, AgentID: agB, Via: "mention"},
		{MessageID: recipMsg, AgentID: agA, Via: "default-agent"},
		{MessageID: recipMsg, AgentID: "", Via: "primary"},
	}))
	// Duplicate insert for agA with a different via is a no-op (ON CONFLICT DO NOTHING).
	require.NoError(t, rs.RecordMessageRecipients(ctx, recipMsg, []MessageRecipient{
		{MessageID: recipMsg, AgentID: agA, Via: "mention"},
	}))
	recips, err := rs.ListMessageRecipients(ctx, recipMsg)
	require.NoError(t, err)
	require.Len(t, recips, 2)
	assert.Equal(t, agA, recips[0].AgentID)
	assert.Equal(t, "default-agent", recips[0].Via)
	assert.Equal(t, agB, recips[1].AgentID)
	assert.Equal(t, "mention", recips[1].Via)

	testMessageReactionCleanupContract(t, env)
}

func testMessageReactionCleanupContract(t *testing.T, env reactionStoreEnv) {
	ctx := context.Background()
	rs := env.reactions
	base := time.Date(2026, 12, 2, 1, 0, 0, 0, time.UTC)

	// Empty ID validation on all three cleanup methods.
	for _, fn := range []func(context.Context, string) (int64, error){
		rs.DeleteMessageReactionsOfConversation,
		rs.DeleteMessageReactionsOfUser,
		rs.DeleteMessageReactionsOfProject,
	} {
		_, err := fn(ctx, "")
		require.ErrorIs(t, err, store.ErrInvalidInput)
	}

	// --- #3: DeleteMessageReactionsOfConversation (topic + DM) ---
	projA := uuid.NewString()
	convTopicA := uuid.NewString()
	convTopicB := uuid.NewString()
	topicA := "topic-cleanup-a"
	topicB := "topic-cleanup-b"
	require.NoError(t, env.wcs.CreateTopic(ctx, WebChatTopic{
		ID: topicA, ProjectID: projA, Name: "Cleanup A", ConversationID: convTopicA, CreatedBy: "u1", CreatedAt: base,
	}))
	require.NoError(t, env.wcs.CreateTopic(ctx, WebChatTopic{
		ID: topicB, ProjectID: projA, Name: "Cleanup B", ConversationID: convTopicB, CreatedBy: "u1", CreatedAt: base,
	}))

	// Topic A has:
	//   - msgA1: active reaction + rev + event + recipient
	//   - msgA2: no active reaction, only rev + event (reactions were removed earlier)
	//   - msgA3: only webchat_message_recipient (never reacted to)
	// Topic B has msgB1 with all 4 rows (must remain untouched).
	msgA1, msgA2, msgA3 := uuid.NewString(), uuid.NewString(), uuid.NewString()
	evA1, evA2 := uuid.NewString(), uuid.NewString()
	msgB1, evB1 := uuid.NewString(), uuid.NewString()
	env.insertMsg(t, msgA1, projA, convTopicA, "chat", "a1", base)
	env.insertMsg(t, msgA2, projA, convTopicA, "chat", "a2", base.Add(time.Second))
	env.insertMsg(t, msgA3, projA, convTopicA, "chat", "a3", base.Add(2*time.Second))
	env.insertMsg(t, evA1, projA, convTopicA, messages.TypeReaction, "reacted", base.Add(3*time.Second))
	env.insertMsg(t, evA2, projA, convTopicA, messages.TypeReaction, "removed", base.Add(4*time.Second))
	env.insertMsg(t, msgB1, projA, convTopicB, "chat", "b1", base)
	env.insertMsg(t, evB1, projA, convTopicB, messages.TypeReaction, "reacted", base.Add(time.Second))

	env.insertRx(t, msgA1, "👍", "user", "u1", "user:u1@test.com", topicA, convTopicA, projA, base)
	env.setRev(t, msgA1, 1)
	env.insertEv(t, evA1, evA1, msgA1, "👍", "add", "user", "u1")
	env.insertRecip(t, msgA1, "agent-1", "primary")

	env.setRev(t, msgA2, 2)
	env.insertEv(t, evA2, evA2, msgA2, "🚀", "remove", "user", "u1")
	env.insertRecip(t, msgA3, "agent-2", "mention")

	env.insertRx(t, msgB1, "🎉", "user", "u1", "user:u1@test.com", topicB, convTopicB, projA, base)
	env.setRev(t, msgB1, 1)
	env.insertEv(t, evB1, evB1, msgB1, "🎉", "add", "user", "u1")
	env.insertRecip(t, msgB1, "agent-1", "primary")

	// Soft-delete topicA first (production order), then run cleanup.
	require.NoError(t, env.wcs.DeleteTopic(ctx, topicA))
	n, err := rs.DeleteMessageReactionsOfConversation(ctx, topicA)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, n, int64(7), "must delete rx, 2 revs, 2 events, and 2 recipients")

	assert.Equal(t, 0, env.countRx(t, msgA1))
	assert.False(t, env.hasRev(t, msgA1))
	assert.False(t, env.hasRev(t, msgA2))
	assert.Equal(t, 0, env.countEv(t, evA1))
	assert.Equal(t, 0, env.countEv(t, evA2))
	assert.Equal(t, 0, env.countRecip(t, msgA1))
	assert.Equal(t, 0, env.countRecip(t, msgA3))

	// Topic B must be untouched.
	assert.Equal(t, 1, env.countRx(t, msgB1))
	assert.True(t, env.hasRev(t, msgB1))
	assert.Equal(t, 1, env.countEv(t, evB1))
	assert.Equal(t, 1, env.countRecip(t, msgB1))

	// DM conversation delete: after SoftDeleteDM, cleanup clears DM rows too.
	dmKey := "dm:user:u1:user:u2"
	dmConvID := uuid.NewString()
	env.seedDMConv(t, dmConvID, dmKey)
	dmMsg := uuid.NewString()
	dmEv := uuid.NewString()
	env.insertDMMsg(t, dmMsg, dmKey, dmConvID, "hi dm", base)
	env.insertRx(t, dmMsg, "👀", "user", "u1", "user:u1@test.com", dmKey, dmConvID, "", base)
	env.setRev(t, dmMsg, 1)
	env.insertEv(t, dmEv, dmEv, dmMsg, "👀", "add", "user", "u1")
	env.insertRecip(t, dmMsg, "agent-dm", "direct")
	_, err = env.wcs.SoftDeleteDM(ctx, dmKey, dmConvID, nil)
	require.NoError(t, err)
	n, err = rs.DeleteMessageReactionsOfConversation(ctx, dmKey)
	require.NoError(t, err)
	assert.Equal(t, int64(4), n)
	assert.Equal(t, 0, env.countRx(t, dmMsg))
	assert.False(t, env.hasRev(t, dmMsg))
	assert.Equal(t, 0, env.countEv(t, dmEv))
	assert.Equal(t, 0, env.countRecip(t, dmMsg))

	// --- #4: DeleteMessageReactionsOfUser (actor_kind='user' only) ---
	sharedActorID := "actor-shared-id"
	otherUserID := "user-other"
	uMsg := uuid.NewString()
	uEvDel := uuid.NewString()
	uEvAgent := uuid.NewString()
	uEvOther := uuid.NewString()
	env.insertMsg(t, uMsg, projA, convTopicB, "chat", "u-msg", base)
	env.insertRx(t, uMsg, "👍", "user", sharedActorID, "user:del@test.com", topicB, convTopicB, projA, base)
	env.insertRx(t, uMsg, "❤️", "user", sharedActorID, "user:del@test.com", topicB, convTopicB, projA, base.Add(500*time.Millisecond))
	env.insertRx(t, uMsg, "👍", "agent", sharedActorID, "agent:same-id", topicB, convTopicB, projA, base.Add(time.Second))
	env.insertRx(t, uMsg, "🚀", "user", otherUserID, "user:other@test.com", topicB, convTopicB, projA, base.Add(2*time.Second))
	env.setRev(t, uMsg, 3)
	env.insertEv(t, uEvDel, uEvDel, uMsg, "👍", "add", "user", sharedActorID)
	env.insertEv(t, uEvAgent, uEvAgent, uMsg, "👍", "add", "agent", sharedActorID)
	env.insertEv(t, uEvOther, uEvOther, uMsg, "🚀", "add", "user", otherUserID)
	env.insertRecip(t, uMsg, "agent-keep", "primary")

	n, err = rs.DeleteMessageReactionsOfUser(ctx, sharedActorID)
	require.NoError(t, err)
	assert.Equal(t, int64(2), n, "both current user reaction rows should be removed")
	// Agent reaction with same ID and other user's reaction remain.
	assert.Equal(t, 2, env.countRx(t, uMsg))
	// Reaction event rows follow the lifetime of their history messages and
	// must survive user delete so surviving history rows retain enrichment.
	assert.Equal(t, 1, env.countEv(t, uEvDel), "user reaction event must survive when its history message survives")
	evsAfter, err := rs.ListReactionEvents(ctx, []string{uEvDel})
	require.NoError(t, err)
	require.Contains(t, evsAfter, uEvDel)
	assert.Equal(t, uMsg, evsAfter[uEvDel].TargetMessageID)
	assert.Equal(t, "👍", evsAfter[uEvDel].Emoji)
	assert.Equal(t, "add", evsAfter[uEvDel].Op)
	assert.Equal(t, 1, env.countEv(t, uEvAgent), "agent event with same actor_id must survive")
	assert.Equal(t, 1, env.countEv(t, uEvOther), "other user event must survive")
	assert.Equal(t, int64(4), env.getRev(t, uMsg), "rev must be preserved and bumped once per affected message")
	assert.Equal(t, 1, env.countRecip(t, uMsg), "message recipients must not be removed on user delete")

	// --- #5: DeleteMessageReactionsOfProject ---
	projDel := uuid.NewString()
	projKeep := uuid.NewString()
	convDel := uuid.NewString()
	convKeep := uuid.NewString()
	pDelMsg1, pDelMsg2 := uuid.NewString(), uuid.NewString()
	pDelEv1 := uuid.NewString()
	pKeepMsg, pKeepEv := uuid.NewString(), uuid.NewString()
	crossDMMsg, crossDMEv := uuid.NewString(), uuid.NewString()

	env.insertMsg(t, pDelMsg1, projDel, convDel, "chat", "del1", base)
	env.insertMsg(t, pDelMsg2, projDel, convDel, "chat", "del2", base)
	env.insertRx(t, pDelMsg1, "👍", "user", "u1", "user:u1@test.com", "topic-del", convDel, projDel, base)
	env.setRev(t, pDelMsg1, 1)
	env.insertEv(t, pDelEv1, pDelEv1, pDelMsg1, "👍", "add", "user", "u1")
	env.insertRecip(t, pDelMsg1, "agent-del", "primary")
	env.insertRecip(t, pDelMsg2, "agent-del2", "mention") // no reaction row, only recipient + messages join

	env.insertMsg(t, pKeepMsg, projKeep, convKeep, "chat", "keep", base)
	env.insertRx(t, pKeepMsg, "❤️", "user", "u1", "user:u1@test.com", "topic-keep", convKeep, projKeep, base)
	env.setRev(t, pKeepMsg, 1)
	env.insertEv(t, pKeepEv, pKeepEv, pKeepMsg, "❤️", "add", "user", "u1")
	env.insertRecip(t, pKeepMsg, "agent-keep", "primary")

	// Cross-project DM (project_id IS NULL) must not be touched by project delete.
	env.insertDMMsg(t, crossDMMsg, "dm:user:a:user:b", uuid.NewString(), "cross", base)
	env.insertRx(t, crossDMMsg, "🎉", "user", "u1", "user:u1@test.com", "dm:user:a:user:b", uuid.NewString(), "", base)
	env.setRev(t, crossDMMsg, 1)
	env.insertEv(t, crossDMEv, crossDMEv, crossDMMsg, "🎉", "add", "user", "u1")
	env.insertRecip(t, crossDMMsg, "agent-cross", "direct")

	n, err = rs.DeleteMessageReactionsOfProject(ctx, projDel)
	require.NoError(t, err)
	assert.Equal(t, int64(5), n, "must delete rx, rev, event, and both recipients for projDel")
	assert.Equal(t, 0, env.countRx(t, pDelMsg1))
	assert.False(t, env.hasRev(t, pDelMsg1))
	assert.Equal(t, 0, env.countEv(t, pDelEv1))
	assert.Equal(t, 0, env.countRecip(t, pDelMsg1))
	assert.Equal(t, 0, env.countRecip(t, pDelMsg2))

	// projKeep and cross-project DM remain untouched.
	assert.Equal(t, 1, env.countRx(t, pKeepMsg))
	assert.True(t, env.hasRev(t, pKeepMsg))
	assert.Equal(t, 1, env.countEv(t, pKeepEv))
	assert.Equal(t, 1, env.countRecip(t, pKeepMsg))

	assert.Equal(t, 1, env.countRx(t, crossDMMsg))
	assert.True(t, env.hasRev(t, crossDMMsg))
	assert.Equal(t, 1, env.countEv(t, crossDMEv))
	assert.Equal(t, 1, env.countRecip(t, crossDMMsg))
}

func TestMessageReactionStore_SQLite(t *testing.T) {
	db := hubtestutil.OpenTestMemorySQLite(t, "sqlite")

	_, err := db.Exec(`CREATE TABLE messages (id TEXT PRIMARY KEY, project_id TEXT, created TEXT, channel TEXT, thread_id TEXT, conversation_id TEXT, type TEXT, msg TEXT, sender TEXT, sender_id TEXT, recipient TEXT, recipient_id TEXT)`)
	require.NoError(t, err)
	_, err = db.Exec(`CREATE TABLE conversations (id TEXT PRIMARY KEY, project_id TEXT, kind TEXT, surface TEXT, external_ref TEXT, parent_ref TEXT, display_name TEXT, default_agent_id TEXT, drift_state TEXT, last_activity_at TEXT, last_message_seq BIGINT NOT NULL DEFAULT 0, created_at TEXT, deleted_at TEXT)`)
	require.NoError(t, err)

	wcs := NewWebChatStore(db, "sqlite")
	require.NoError(t, wcs.Init())

	env := reactionStoreEnv{
		wcs:       wcs,
		reactions: MessageReactionStoreFrom(wcs),
		stars:     MessageStarStoreFrom(wcs),
		reinit:    func(t *testing.T) { require.NoError(t, NewWebChatStore(db, "sqlite").Init()) },
		insertRx: func(t *testing.T, msgID, emoji, kind, actorID, actorRef, convKey, convID, projID string, at time.Time) {
			_, err := db.Exec(`INSERT INTO webchat_message_reaction (message_id, emoji, actor_kind, actor_id, actor_ref, conversation_key, conversation_id, project_id, reacted_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				msgID, emoji, kind, actorID, actorRef, convKey, convID, NullableString(projID), SqliteStarTime(at))
			require.NoError(t, err)
		},
		setRev: func(t *testing.T, msgID string, rev int64) {
			_, err := db.Exec(`INSERT INTO webchat_message_reaction_rev (message_id, rev) VALUES (?, ?) ON CONFLICT (message_id) DO UPDATE SET rev = excluded.rev`, msgID, rev)
			require.NoError(t, err)
		},
		getRev: func(t *testing.T, msgID string) int64 {
			var rev int64
			require.NoError(t, db.QueryRow(`SELECT rev FROM webchat_message_reaction_rev WHERE message_id = ?`, msgID).Scan(&rev))
			return rev
		},
		hasRev: func(t *testing.T, msgID string) bool {
			var n int
			require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM webchat_message_reaction_rev WHERE message_id = ?`, msgID).Scan(&n))
			return n > 0
		},
		insertEv: func(t *testing.T, rowID, eventID, targetID, emoji, op, kind, actorID string) {
			_, err := db.Exec(`INSERT INTO webchat_reaction_event (message_id, event_id, target_message_id, emoji, op, actor_kind, actor_id) VALUES (?, ?, ?, ?, ?, ?, ?)`,
				rowID, eventID, targetID, emoji, op, kind, actorID)
			require.NoError(t, err)
		},
		insertRecip: func(t *testing.T, msgID, agentID, via string) {
			_, err := db.Exec(`INSERT INTO webchat_message_recipient (message_id, agent_id, via) VALUES (?, ?, ?)`, msgID, agentID, via)
			require.NoError(t, err)
		},
		countRecip: func(t *testing.T, msgID string) int {
			var n int
			require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM webchat_message_recipient WHERE message_id = ?`, msgID).Scan(&n))
			return n
		},
		countRx: func(t *testing.T, msgID string) int {
			var n int
			require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM webchat_message_reaction WHERE message_id = ?`, msgID).Scan(&n))
			return n
		},
		countEv: func(t *testing.T, rowID string) int {
			var n int
			require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM webchat_reaction_event WHERE message_id = ?`, rowID).Scan(&n))
			return n
		},
		insertMsg: func(t *testing.T, id, projID, convID, msgType, body string, created time.Time) {
			_, err := db.Exec(`INSERT INTO messages (id, project_id, created, channel, conversation_id, type, msg, sender, sender_id, recipient) VALUES (?, ?, ?, 'web', ?, ?, ?, 'user:alice@test.com', 'user-00', 'thread:t')`,
				id, projID, created.UTC().Format(time.RFC3339Nano), convID, msgType, body)
			require.NoError(t, err)
		},
		insertDMMsg: func(t *testing.T, id, dmKey, convID, body string, created time.Time) {
			_, err := db.Exec(`INSERT INTO messages (id, created, channel, thread_id, conversation_id, type, msg, sender, sender_id, recipient) VALUES (?, ?, 'web', ?, ?, 'chat', ?, 'user:dm@test.com', 'u-dm', ?)`,
				id, created.UTC().Format(time.RFC3339Nano), dmKey, convID, body, dmKey)
			require.NoError(t, err)
		},
		seedDMConv: func(t *testing.T, convID, dmKey string) {
			_, err := db.Exec(`INSERT INTO conversations (id, kind, surface, external_ref, drift_state, last_activity_at, created_at) VALUES (?, 'direct', 'native', ?, 'active', ?, ?)`,
				convID, dmKey, time.Now().UTC().Format(time.RFC3339Nano), time.Now().UTC().Format(time.RFC3339Nano))
			require.NoError(t, err)
		},
		getRxKeys: func(t *testing.T, msgID string) (string, string, string) {
			var k, cid, pid string
			require.NoError(t, db.QueryRow(`SELECT conversation_key, conversation_id, COALESCE(project_id, '') FROM webchat_message_reaction WHERE message_id = ? LIMIT 1`, msgID).Scan(&k, &cid, &pid))
			return k, cid, pid
		},
		failDMDelete: func(t *testing.T) func() {
			_, err := db.Exec(`CREATE TRIGGER rx_promote_fails BEFORE DELETE ON webchat_dm BEGIN SELECT RAISE(ABORT, 'dm delete refused'); END`)
			require.NoError(t, err)
			return func() {
				_, err := db.Exec(`DROP TRIGGER rx_promote_fails`)
				require.NoError(t, err)
			}
		},
		setBeforeReads: func(fn func()) {
			wcs.(*SqliteWebChatStore).beforeReactionRowsRead = fn
		},
		migCount: func(t *testing.T) int {
			var n int
			require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM webchat_migrations WHERE name = ?`, messageReactionTablesMigration).Scan(&n))
			return n
		},
	}
	testMessageReactionStoreContract(t, env)
}

// TestMessageReactionStore_SQLite_DeleteUserWriteFirstUnderWAL verifies that
// DeleteMessageReactionsOfUser acquires the SQLite write lock on its first
// statement (DELETE ... RETURNING) rather than doing a deferred read-before-
// write upgrade. A second connection holds BEGIN IMMEDIATE and commits after
// 50ms while DeleteMessageReactionsOfUser runs: a read-before-write deferred
// tx would read during the hold and fail immediately on upgrade with
// SQLITE_BUSY_SNAPSHOT (517), whereas a write-first tx waits on busy_timeout
// and succeeds cleanly once the other writer commits.
func TestMessageReactionStore_SQLite_DeleteUserWriteFirstUnderWAL(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "reactions-wal.db")
	db, err := sql.Open("sqlite", dbPath+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)")
	require.NoError(t, err)
	db.SetMaxOpenConns(4)
	t.Cleanup(func() { _ = db.Close() })

	wcs := NewWebChatStore(db, "sqlite")
	require.NoError(t, wcs.Init())
	rs := MessageReactionStoreFrom(wcs)
	require.NotNil(t, rs)

	ctx := context.Background()
	now := time.Date(2026, 12, 2, 4, 0, 0, 0, time.UTC)
	msgID := uuid.NewString()
	_, err = db.ExecContext(ctx,
		`INSERT INTO webchat_message_reaction (message_id, emoji, actor_kind, actor_id, actor_ref, conversation_key, conversation_id, project_id, reacted_at) VALUES (?, '👍', 'user', 'wal-user', 'user:w', 'topic-wal', 'conv-wal', 'proj-wal', ?)`,
		msgID, SqliteStarTime(now))
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `INSERT INTO webchat_message_reaction_rev (message_id, rev) VALUES (?, 1)`, msgID)
	require.NoError(t, err)

	// Hold an IMMEDIATE write transaction on a separate connection so a
	// concurrent read-before-write tx would snapshot before our commit and
	// fail on write upgrade with SQLITE_BUSY_SNAPSHOT (517).
	writerTx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	require.NoError(t, err)
	_, err = writerTx.ExecContext(ctx, `INSERT INTO webchat_message_reaction_rev (message_id, rev) VALUES (?, 1)`, uuid.NewString())
	require.NoError(t, err)

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		time.Sleep(50 * time.Millisecond)
		_ = writerTx.Commit()
	}()

	n, err := rs.DeleteMessageReactionsOfUser(ctx, "wal-user")
	wg.Wait()
	require.NoError(t, err, "write-first DELETE ... RETURNING must wait on busy_timeout and not fail with SQLITE_BUSY_SNAPSHOT")
	assert.Equal(t, int64(1), n)

	var remaining int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT COUNT(*) FROM webchat_message_reaction WHERE message_id = ?`, msgID).Scan(&remaining))
	assert.Equal(t, 0, remaining)
	var rev int64
	require.NoError(t, db.QueryRowContext(ctx, `SELECT rev FROM webchat_message_reaction_rev WHERE message_id = ?`, msgID).Scan(&rev))
	assert.Equal(t, int64(2), rev)
}

func TestMessageReactionStore_Postgres(t *testing.T) {
	dsn := hubtestutil.RequirePostgresDSN(t)
	ctx := context.Background()
	schema := "rx_" + uuid.NewString()[:8]
	cfg, err := pgx.ParseConfig(dsn)
	require.NoError(t, err)
	cfg.RuntimeParams["search_path"] = schema + ",public"
	db := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { _ = db.Close() })

	_, err = db.ExecContext(ctx, "CREATE SCHEMA "+schema)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = db.Exec("DROP SCHEMA " + schema + " CASCADE") })

	_, err = db.ExecContext(ctx, `CREATE TABLE messages (id uuid PRIMARY KEY, project_id uuid, created timestamptz NOT NULL, channel text, thread_id text, conversation_id uuid, conversation_seq bigint, type text, msg text, sender text, sender_id text, recipient text, recipient_id text)`)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `CREATE TABLE conversations (id uuid PRIMARY KEY, project_id uuid, kind text, surface text, external_ref text, parent_ref text, display_name text, default_agent_id uuid, drift_state text, last_activity_at timestamptz, last_message_seq bigint NOT NULL DEFAULT 0, created_at timestamptz, deleted_at timestamptz)`)
	require.NoError(t, err)

	wcs := NewWebChatStore(db, "postgres")
	require.NoError(t, wcs.Init())

	env := reactionStoreEnv{
		wcs:       wcs,
		reactions: MessageReactionStoreFrom(wcs),
		stars:     MessageStarStoreFrom(wcs),
		reinit:    func(t *testing.T) { require.NoError(t, NewWebChatStore(db, "postgres").Init()) },
		insertRx: func(t *testing.T, msgID, emoji, kind, actorID, actorRef, convKey, convID, projID string, at time.Time) {
			_, err := db.Exec(`INSERT INTO webchat_message_reaction (message_id, emoji, actor_kind, actor_id, actor_ref, conversation_key, conversation_id, project_id, reacted_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
				msgID, emoji, kind, actorID, actorRef, convKey, convID, NullableString(projID), at.UTC().Truncate(StarTimePrecision))
			require.NoError(t, err)
		},
		setRev: func(t *testing.T, msgID string, rev int64) {
			_, err := db.Exec(`INSERT INTO webchat_message_reaction_rev (message_id, rev) VALUES ($1, $2) ON CONFLICT (message_id) DO UPDATE SET rev = EXCLUDED.rev`, msgID, rev)
			require.NoError(t, err)
		},
		getRev: func(t *testing.T, msgID string) int64 {
			var rev int64
			require.NoError(t, db.QueryRow(`SELECT rev FROM webchat_message_reaction_rev WHERE message_id = $1`, msgID).Scan(&rev))
			return rev
		},
		hasRev: func(t *testing.T, msgID string) bool {
			var n int
			require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM webchat_message_reaction_rev WHERE message_id = $1`, msgID).Scan(&n))
			return n > 0
		},
		insertEv: func(t *testing.T, rowID, eventID, targetID, emoji, op, kind, actorID string) {
			_, err := db.Exec(`INSERT INTO webchat_reaction_event (message_id, event_id, target_message_id, emoji, op, actor_kind, actor_id) VALUES ($1, $2, $3, $4, $5, $6, $7)`,
				rowID, eventID, targetID, emoji, op, kind, actorID)
			require.NoError(t, err)
		},
		insertRecip: func(t *testing.T, msgID, agentID, via string) {
			_, err := db.Exec(`INSERT INTO webchat_message_recipient (message_id, agent_id, via) VALUES ($1, $2, $3)`, msgID, agentID, via)
			require.NoError(t, err)
		},
		countRecip: func(t *testing.T, msgID string) int {
			var n int
			require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM webchat_message_recipient WHERE message_id = $1`, msgID).Scan(&n))
			return n
		},
		countRx: func(t *testing.T, msgID string) int {
			var n int
			require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM webchat_message_reaction WHERE message_id = $1`, msgID).Scan(&n))
			return n
		},
		countEv: func(t *testing.T, rowID string) int {
			var n int
			require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM webchat_reaction_event WHERE message_id = $1`, rowID).Scan(&n))
			return n
		},
		insertMsg: func(t *testing.T, id, projID, convID, msgType, body string, created time.Time) {
			_, err := db.Exec(`INSERT INTO messages (id, project_id, created, channel, conversation_id, type, msg, sender, sender_id, recipient) VALUES ($1, $2, $3, 'web', $4, $5, $6, 'user:alice@test.com', 'user-00', 'thread:t')`,
				id, projID, created.UTC(), convID, msgType, body)
			require.NoError(t, err)
		},
		insertDMMsg: func(t *testing.T, id, dmKey, convID, body string, created time.Time) {
			_, err := db.Exec(`INSERT INTO messages (id, created, channel, thread_id, conversation_id, type, msg, sender, sender_id, recipient) VALUES ($1, $2, 'web', $3, $4, 'chat', $5, 'user:dm@test.com', 'u-dm', $3)`,
				id, created.UTC(), dmKey, convID, body)
			require.NoError(t, err)
		},
		seedDMConv: func(t *testing.T, convID, dmKey string) {
			_, err := db.Exec(`INSERT INTO conversations (id, kind, surface, external_ref, drift_state, last_activity_at, created_at) VALUES ($1, 'direct', 'native', $2, 'active', NOW(), NOW())`,
				convID, dmKey)
			require.NoError(t, err)
		},
		getRxKeys: func(t *testing.T, msgID string) (string, string, string) {
			var k, cid, pid string
			require.NoError(t, db.QueryRow(`SELECT conversation_key, conversation_id, COALESCE(project_id, '') FROM webchat_message_reaction WHERE message_id = $1 LIMIT 1`, msgID).Scan(&k, &cid, &pid))
			return k, cid, pid
		},
		failDMDelete: func(t *testing.T) func() {
			_, err := db.Exec(`CREATE FUNCTION rx_promote_fails() RETURNS trigger AS $f$ BEGIN RAISE EXCEPTION 'dm delete refused'; END $f$ LANGUAGE plpgsql;
CREATE TRIGGER rx_promote_fails BEFORE DELETE ON webchat_dm FOR EACH ROW EXECUTE FUNCTION rx_promote_fails()`)
			require.NoError(t, err)
			return func() {
				_, err := db.Exec(`DROP TRIGGER rx_promote_fails ON webchat_dm; DROP FUNCTION rx_promote_fails()`)
				require.NoError(t, err)
			}
		},
		setBeforeReads: func(fn func()) {
			wcs.(*PgWebChatStore).beforeReactionRowsRead = fn
		},
		migCount: func(t *testing.T) int {
			var n int
			require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM webchat_migrations WHERE name = $1`, messageReactionTablesMigration).Scan(&n))
			return n
		},
	}
	testMessageReactionStoreContract(t, env)
}
