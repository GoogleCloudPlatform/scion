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
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtestutil"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
)

type reactionStoreEnv struct {
	wcs            WebChatStore
	reactions      MessageReactionStore
	stars          MessageStarStore
	reinit         func(t *testing.T)
	insertRx       func(t *testing.T, msgID, emoji, kind, actorID, actorRef, convKey, convID, projID string, at time.Time)
	setRev         func(t *testing.T, msgID string, rev int64)
	getRev         func(t *testing.T, msgID string) int64
	insertEv       func(t *testing.T, rowID, eventID, targetID, emoji, op, kind, actorID string)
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
	_, err = env.stars.MarkMessageDeletedAndClearDependents(ctx, msg1, base.Add(time.Minute))
	require.NoError(t, err)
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
	_, err = env.stars.MarkMessageDeletedAndClearDependents(ctx, dmMsgDel, base.Add(2*time.Second))
	require.NoError(t, err)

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
}

func TestMessageReactionStore_SQLite(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })

	_, err = db.Exec(`CREATE TABLE messages (id TEXT PRIMARY KEY, project_id TEXT, created TEXT, channel TEXT, thread_id TEXT, conversation_id TEXT, type TEXT, msg TEXT, sender TEXT, sender_id TEXT, recipient TEXT, recipient_id TEXT)`)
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
		insertEv: func(t *testing.T, rowID, eventID, targetID, emoji, op, kind, actorID string) {
			_, err := db.Exec(`INSERT INTO webchat_reaction_event (message_id, event_id, target_message_id, emoji, op, actor_kind, actor_id) VALUES (?, ?, ?, ?, ?, ?, ?)`,
				rowID, eventID, targetID, emoji, op, kind, actorID)
			require.NoError(t, err)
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
		insertEv: func(t *testing.T, rowID, eventID, targetID, emoji, op, kind, actorID string) {
			_, err := db.Exec(`INSERT INTO webchat_reaction_event (message_id, event_id, target_message_id, emoji, op, actor_kind, actor_id) VALUES ($1, $2, $3, $4, $5, $6, $7)`,
				rowID, eventID, targetID, emoji, op, kind, actorID)
			require.NoError(t, err)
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
