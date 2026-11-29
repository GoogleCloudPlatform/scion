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
	"fmt"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/entc"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtestutil"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func testSoftDeleteDMParity(t *testing.T, wcs WebChatStore, db *sql.DB, isPostgres bool) {
	t.Helper()
	ctx := context.Background()

	rebind := func(q string) string {
		if !isPostgres {
			return q
		}
		var out []byte
		arg := 1
		for i := 0; i < len(q); i++ {
			if q[i] == '?' {
				out = append(out, fmt.Sprintf("$%d", arg)...)
				arg++
			} else {
				out = append(out, q[i])
			}
		}
		return string(out)
	}

	userA := uuid.NewString()
	agentA := uuid.NewString()
	dmKey := fmt.Sprintf("dm:agent:%s:user:%s", agentA, userA)
	otherKey := fmt.Sprintf("dm:agent:%s:user:%s", uuid.NewString(), userA)

	convID := uuid.NewString()
	otherConvID := uuid.NewString()
	nonNativeConvID := uuid.NewString()
	now := time.Now().UTC().Truncate(time.Microsecond)
	oldActivity := now.Add(-48 * time.Hour)

	insertConv := func(id, surface, extRef string, lastAct time.Time) {
		_, err := db.ExecContext(ctx, rebind(`
			INSERT INTO conversations (id, kind, surface, external_ref, parent_ref, display_name, drift_state, last_activity_at, last_message_seq, created_at)
			VALUES (?, 'direct', ?, ?, '', '', 'active', ?, 0, ?)
		`), id, surface, extRef, lastAct, lastAct)
		require.NoError(t, err)
	}
	insertConv(convID, "native", dmKey, oldActivity)
	insertConv(otherConvID, "native", otherKey, oldActivity)
	insertConv(nonNativeConvID, "slack", dmKey, oldActivity)

	// Seed thread_group_members row for convID.
	groupID := uuid.NewString()
	projID := uuid.NewString()
	_, err := db.ExecContext(ctx, rebind(`
		INSERT INTO thread_group_members (id, group_id, project_id, conversation_id, added_by, added_at)
		VALUES (?, ?, ?, ?, ?, ?)
	`), uuid.NewString(), groupID, projID, convID, userA, now)
	require.NoError(t, err)

	// Seed webchat_dm rows for both participants + another DM.
	require.NoError(t, wcs.UpsertDM(ctx, WebChatDM{
		ConversationKey: dmKey,
		ParticipantID:   userA,
		PeerID:          agentA,
		PeerKind:        "agent",
		LastActivityAt:  oldActivity,
	}))
	require.NoError(t, wcs.UpsertDM(ctx, WebChatDM{
		ConversationKey: dmKey,
		ParticipantID:   agentA,
		PeerID:          userA,
		PeerKind:        "user",
		LastActivityAt:  oldActivity,
	}))
	require.NoError(t, wcs.UpsertDM(ctx, WebChatDM{
		ConversationKey: otherKey,
		ParticipantID:   userA,
		PeerID:          uuid.NewString(),
		PeerKind:        "agent",
		LastActivityAt:  oldActivity,
	}))

	// Seed webchat_read_state (pinned & muted) and webchat_mention.
	require.NoError(t, wcs.SetPinned(ctx, userA, dmKey, true))
	require.NoError(t, wcs.SetMuted(ctx, userA, dmKey, true))
	require.NoError(t, wcs.RecordMentions(ctx, dmKey, uuid.NewString(), []string{userA}))

	// 1. Predicate that does NOT match (cutoff older than last_activity_at) -> ErrLifecycleSkipped and rollback.
	tooOldCutoff := oldActivity.Add(-time.Hour)
	gotID, err := wcs.SoftDeleteDM(ctx, dmKey, convID, &tooOldCutoff)
	require.ErrorIs(t, err, ErrLifecycleSkipped)
	assert.Empty(t, gotID)

	// Everything must still be intact after rollback.
	dms, err := wcs.ListDMs(ctx, userA)
	require.NoError(t, err)
	assert.Len(t, dms, 2)
	rs, err := wcs.GetReadState(ctx, userA, dmKey)
	require.NoError(t, err)
	require.NotNil(t, rs)
	assert.True(t, rs.Pinned)
	assert.True(t, rs.Muted)

	// 2. Predicate that DOES match (cutoff newer than last_activity_at) -> soft-deleted.
	matchingCutoff := oldActivity.Add(time.Hour)
	gotID, err = wcs.SoftDeleteDM(ctx, dmKey, convID, &matchingCutoff)
	require.NoError(t, err)
	assert.Equal(t, convID, gotID)

	// Native conversation has deleted_at set; non-native and other DM are untouched.
	var deletedAt sql.NullTime
	require.NoError(t, db.QueryRowContext(ctx, rebind(`SELECT deleted_at FROM conversations WHERE id = ?`), convID).Scan(&deletedAt))
	assert.True(t, deletedAt.Valid, "native DM conversation must be soft-deleted")

	var otherDeletedAt sql.NullTime
	require.NoError(t, db.QueryRowContext(ctx, rebind(`SELECT deleted_at FROM conversations WHERE id = ?`), otherConvID).Scan(&otherDeletedAt))
	assert.False(t, otherDeletedAt.Valid, "other DM must remain live")

	var slackDeletedAt sql.NullTime
	require.NoError(t, db.QueryRowContext(ctx, rebind(`SELECT deleted_at FROM conversations WHERE id = ?`), nonNativeConvID).Scan(&slackDeletedAt))
	assert.False(t, slackDeletedAt.Valid, "non-native conversation with same external_ref must not be touched")

	// Thread-group membership removed.
	var tgmCount int
	require.NoError(t, db.QueryRowContext(ctx, rebind(`SELECT COUNT(*) FROM thread_group_members WHERE conversation_id = ?`), convID).Scan(&tgmCount))
	assert.Zero(t, tgmCount)

	// Both participants' webchat_dm rows removed; otherKey remains.
	dms, err = wcs.ListDMs(ctx, userA)
	require.NoError(t, err)
	require.Len(t, dms, 1)
	assert.Equal(t, otherKey, dms[0].ConversationKey)
	agentDMs, err := wcs.ListDMs(ctx, agentA)
	require.NoError(t, err)
	assert.Empty(t, agentDMs)

	// Read state and mentions removed.
	rs, err = wcs.GetReadState(ctx, userA, dmKey)
	require.NoError(t, err)
	assert.Nil(t, rs)
	var mentionCount int
	require.NoError(t, db.QueryRowContext(ctx, rebind(`SELECT COUNT(*) FROM webchat_mention WHERE conversation_key = ?`), dmKey).Scan(&mentionCount))
	assert.Zero(t, mentionCount)

	// 3. Stale-ID race guard: convID is tombstoned; mint conv2 for the same dmKey
	// with fresh webchat_dm rows, then call SoftDeleteDM addressed to convID.
	// It must return store.ErrNotFound and leave conv2 and its registry intact.
	conv2ID := uuid.NewString()
	insertConv(conv2ID, "native", dmKey, now)
	require.NoError(t, wcs.UpsertDM(ctx, WebChatDM{
		ConversationKey: dmKey,
		ParticipantID:   userA,
		PeerID:          agentA,
		PeerKind:        "agent",
		LastActivityAt:  now,
	}))
	require.NoError(t, wcs.UpsertDM(ctx, WebChatDM{
		ConversationKey: dmKey,
		ParticipantID:   agentA,
		PeerID:          userA,
		PeerKind:        "user",
		LastActivityAt:  now,
	}))
	staleGotID, err := wcs.SoftDeleteDM(ctx, dmKey, convID, nil)
	require.ErrorIs(t, err, store.ErrNotFound)
	assert.Empty(t, staleGotID)

	var conv2DeletedAt sql.NullTime
	require.NoError(t, db.QueryRowContext(ctx, rebind(`SELECT deleted_at FROM conversations WHERE id = ?`), conv2ID).Scan(&conv2DeletedAt))
	assert.False(t, conv2DeletedAt.Valid, "fresh conv2 must remain live when delete targets tombstoned conv1")
	dms, err = wcs.ListDMs(ctx, userA)
	require.NoError(t, err)
	assert.Len(t, dms, 2, "conv2 webchat_dm row must remain intact")
	agentDMs, err = wcs.ListDMs(ctx, agentA)
	require.NoError(t, err)
	assert.Len(t, agentDMs, 1, "agent's conv2 webchat_dm row must remain intact")

	// 4. Legacy DM (registry rows only, no live conversation row):
	legacyKey := fmt.Sprintf("dm:agent:%s:user:%s", uuid.NewString(), userA)
	require.NoError(t, wcs.UpsertDM(ctx, WebChatDM{
		ConversationKey: legacyKey,
		ParticipantID:   userA,
		PeerID:          "legacy-agent",
		PeerKind:        "agent",
		LastActivityAt:  oldActivity,
	}))
	// With predicate -> ErrLifecycleSkipped (no live conversation matched).
	_, err = wcs.SoftDeleteDM(ctx, legacyKey, "", &matchingCutoff)
	require.ErrorIs(t, err, ErrLifecycleSkipped)
	// Without predicate or expectConvID -> clears registry and returns "".
	gotID, err = wcs.SoftDeleteDM(ctx, legacyKey, "", nil)
	require.NoError(t, err)
	assert.Empty(t, gotID)
	dms, err = wcs.ListDMs(ctx, userA)
	require.NoError(t, err)
	assert.Len(t, dms, 2)
}

func TestSoftDeleteDM_SQLite(t *testing.T) {
	wcs, _, db := newEntWebChatStore(t)
	testSoftDeleteDMParity(t, wcs, db, false)
}

func TestSoftDeleteDM_Postgres(t *testing.T) {
	dsn := hubtestutil.RequirePostgresDSN(t)
	ctx := context.Background()
	schema := fmt.Sprintf("test_soft_delete_dm_%d", time.Now().UnixNano())

	cfg, err := pgx.ParseConfig(dsn)
	require.NoError(t, err)
	cfg.RuntimeParams["search_path"] = schema
	db := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { _ = db.Close() })

	_, err = db.ExecContext(ctx, "CREATE SCHEMA "+schema)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = db.ExecContext(context.Background(), "DROP SCHEMA IF EXISTS "+schema+" CASCADE") })

	drv := entsql.OpenDB(dialect.Postgres, db)
	client := ent.NewClient(ent.Driver(drv))
	require.NoError(t, entc.AutoMigrate(ctx, client))

	wcs := NewWebChatStore(db, "postgres")
	require.NoError(t, wcs.Init())

	testSoftDeleteDMParity(t, wcs, db, true)
}

func testTopicArchiveAndDeleteParity(t *testing.T, wcs WebChatStore, db *sql.DB, isPostgres bool) {
	t.Helper()
	ctx := context.Background()

	rebind := func(q string) string {
		if !isPostgres {
			return q
		}
		var out []byte
		arg := 1
		for i := 0; i < len(q); i++ {
			if q[i] == '?' {
				out = append(out, fmt.Sprintf("$%d", arg)...)
				arg++
			} else {
				out = append(out, q[i])
			}
		}
		return string(out)
	}

	projID := uuid.NewString()
	userID := uuid.NewString()
	now := time.Now().UTC().Truncate(time.Microsecond)
	oldActivity := now.Add(-24 * time.Hour)

	insertGroupConv := func(id, topicID string, lastAct time.Time) {
		_, err := db.ExecContext(ctx, rebind(`
			INSERT INTO conversations (id, project_id, kind, surface, external_ref, parent_ref, display_name, drift_state, last_activity_at, last_message_seq, created_at)
			VALUES (?, ?, 'group', 'native', ?, '', '', 'active', ?, 0, ?)
		`), id, projID, fmt.Sprintf("thread:%s:%s", projID, topicID), lastAct, lastAct)
		require.NoError(t, err)
	}

	// Create #general (topicGen) and topicB, both linked to conversations.
	topicGenID := uuid.NewString()
	convGenID := uuid.NewString()
	insertGroupConv(convGenID, topicGenID, oldActivity)
	require.NoError(t, wcs.CreateTopic(ctx, WebChatTopic{
		ID:             topicGenID,
		ProjectID:      projID,
		Name:           "general",
		IsGeneral:      true,
		ConversationID: convGenID,
		CreatedBy:      userID,
		CreatedAt:      oldActivity,
		LastActivityAt: oldActivity,
	}))

	topicBID := uuid.NewString()
	convBID := uuid.NewString()
	insertGroupConv(convBID, topicBID, oldActivity)
	require.NoError(t, wcs.CreateTopic(ctx, WebChatTopic{
		ID:             topicBID,
		ProjectID:      projID,
		Name:           "design",
		ConversationID: convBID,
		CreatedBy:      userID,
		CreatedAt:      oldActivity,
		LastActivityAt: oldActivity,
	}))

	// 1. Inactivity predicate mismatch -> ErrLifecycleSkipped.
	tooOld := oldActivity.Add(-time.Hour)
	err := wcs.ArchiveTopicGuarded(ctx, topicGenID, &now, &tooOld)
	require.ErrorIs(t, err, ErrLifecycleSkipped)

	// 2. Archive #general while topicB is active -> allowed.
	archTime1 := now.Add(-10 * time.Minute)
	require.NoError(t, wcs.ArchiveTopicGuarded(ctx, topicGenID, &archTime1, nil))

	gotGen, err := wcs.GetTopic(ctx, topicGenID)
	require.NoError(t, err)
	require.NotNil(t, gotGen)
	require.NotNil(t, gotGen.ArchivedAt)
	assert.True(t, gotGen.ArchivedAt.Equal(archTime1), "GetTopic must return persisted archivedAt")

	// 3. Idempotent archive preserves original archivedAt.
	archTime2 := now
	require.NoError(t, wcs.ArchiveTopicGuarded(ctx, topicGenID, &archTime2, nil))
	gotGenAgain, err := wcs.GetTopic(ctx, topicGenID)
	require.NoError(t, err)
	require.NotNil(t, gotGenAgain.ArchivedAt)
	assert.True(t, gotGenAgain.ArchivedAt.Equal(archTime1), "idempotent archive must preserve original archivedAt")

	// 4. ListTopics / ListTopicsByProjects return all non-deleted topics (including archived);
	// ListTopicsWithFilter / ListTopicsByProjectsWithFilter honour exclude / only / include.
	allTopics, err := wcs.ListTopics(ctx, projID)
	require.NoError(t, err)
	assert.Len(t, allTopics, 2, "ListTopics must include archived topics")

	activeOnly, err := wcs.ListTopicsWithFilter(ctx, projID, store.ArchivedExclude)
	require.NoError(t, err)
	require.Len(t, activeOnly, 1)
	assert.Equal(t, topicBID, activeOnly[0].ID)
	assert.Nil(t, activeOnly[0].ArchivedAt)

	archivedOnly, err := wcs.ListTopicsWithFilter(ctx, projID, store.ArchivedOnly)
	require.NoError(t, err)
	require.Len(t, archivedOnly, 1)
	assert.Equal(t, topicGenID, archivedOnly[0].ID)
	require.NotNil(t, archivedOnly[0].ArchivedAt)

	included, err := wcs.ListTopicsWithFilter(ctx, projID, store.ArchivedInclude)
	require.NoError(t, err)
	assert.Len(t, included, 2)

	byProjAll, err := wcs.ListTopicsByProjects(ctx, []string{projID})
	require.NoError(t, err)
	assert.Len(t, byProjAll, 2, "ListTopicsByProjects must include archived topics")

	byProjActive, err := wcs.ListTopicsByProjectsWithFilter(ctx, []string{projID}, store.ArchivedExclude)
	require.NoError(t, err)
	require.Len(t, byProjActive, 1)
	assert.Equal(t, topicBID, byProjActive[0].ID)

	byProjArchived, err := wcs.ListTopicsByProjectsWithFilter(ctx, []string{projID}, store.ArchivedOnly)
	require.NoError(t, err)
	require.Len(t, byProjArchived, 1)
	assert.Equal(t, topicGenID, byProjArchived[0].ID)
	require.NotNil(t, byProjArchived[0].ArchivedAt)

	// 5. Last-active-thread rule: topicGen is archived, topicB is the only active thread.
	// Archiving topicB -> ErrLastThread.
	require.ErrorIs(t, wcs.ArchiveTopicGuarded(ctx, topicBID, &now, nil), ErrLastThread)
	// Deleting topicB with ArchivedAware=true -> ErrLastThread.
	require.ErrorIs(t, wcs.DeleteTopicWithOptions(ctx, topicBID, DeleteTopicOptions{ArchivedAware: true}), ErrLastThread)

	// 6. Unarchive #general -> now both are active; deleting #general succeeds.
	require.NoError(t, wcs.ArchiveTopicGuarded(ctx, topicGenID, nil, nil))
	gotGenUnarch, err := wcs.GetTopic(ctx, topicGenID)
	require.NoError(t, err)
	assert.Nil(t, gotGenUnarch.ArchivedAt)

	// Delete #general with ArchivedAware=true -> succeeds because topicB is active.
	require.NoError(t, wcs.DeleteTopicWithOptions(ctx, topicGenID, DeleteTopicOptions{ArchivedAware: true}))
	// Deleting an already-deleted topic via DeleteTopicWithOptions returns store.ErrNotFound.
	require.ErrorIs(t, wcs.DeleteTopicWithOptions(ctx, topicGenID, DeleteTopicOptions{ArchivedAware: true}), store.ErrNotFound)
	// Now topicB is the last thread -> delete refused.
	require.ErrorIs(t, wcs.DeleteTopicWithOptions(ctx, topicBID, DeleteTopicOptions{ArchivedAware: true}), ErrLastThread)

	// 7. Unlinked topic (no conversation_id) -> ArchiveTopicGuarded returns ErrConversationNotLinked.
	unlinkedID := uuid.NewString()
	_, err = db.ExecContext(ctx, rebind(`
		INSERT INTO webchat_topic (id, project_id, name, is_general, conversation_id, created_by, created_at, last_activity_at)
		VALUES (?, ?, 'unlinked', ?, '', ?, ?, ?)
	`), unlinkedID, projID, false, userID, oldActivity, oldActivity)
	require.NoError(t, err)
	require.ErrorIs(t, wcs.ArchiveTopicGuarded(ctx, unlinkedID, &now, nil), ErrConversationNotLinked)
}

func TestTopicArchiveAndDelete_SQLite(t *testing.T) {
	_, s := testServer(t)
	type dbProvider interface {
		DB() *sql.DB
	}
	p, ok := s.(dbProvider)
	require.True(t, ok)

	wcs := NewWebChatStore(p.DB(), "sqlite")
	require.NoError(t, wcs.Init())

	testTopicArchiveAndDeleteParity(t, wcs, p.DB(), false)
}

func TestTopicArchiveAndDelete_Postgres(t *testing.T) {
	dsn := hubtestutil.RequirePostgresDSN(t)
	ctx := context.Background()
	schema := fmt.Sprintf("test_topic_archive_%d", time.Now().UnixNano())

	cfg, err := pgx.ParseConfig(dsn)
	require.NoError(t, err)
	cfg.RuntimeParams["search_path"] = schema
	db := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { _ = db.Close() })

	_, err = db.ExecContext(ctx, "CREATE SCHEMA "+schema)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = db.ExecContext(context.Background(), "DROP SCHEMA IF EXISTS "+schema+" CASCADE") })

	drv := entsql.OpenDB(dialect.Postgres, db)
	client := ent.NewClient(ent.Driver(drv))
	require.NoError(t, entc.AutoMigrate(ctx, client))

	wcs := NewWebChatStore(db, "postgres")
	require.NoError(t, wcs.Init())

	testTopicArchiveAndDeleteParity(t, wcs, db, true)
}
