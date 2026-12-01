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
	"strings"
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
	wcs, _, db := newEntWebChatStore(t)
	testTopicArchiveAndDeleteParity(t, wcs, db, false)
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

func testTopicReadsMalformedConversationIDParity(t *testing.T, wcs WebChatStore, db *sql.DB, isPostgres bool) {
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

	projA := uuid.NewString()
	projB := uuid.NewString()
	userID := uuid.NewString()
	now := time.Now().UTC().Truncate(time.Microsecond)
	archTime := now.Add(-30 * time.Minute)
	oldActivity := now.Add(-2 * time.Hour)

	insertGroupConv := func(id, projID, topicID string, archivedAt *time.Time) {
		_, err := db.ExecContext(ctx, rebind(`
			INSERT INTO conversations (id, project_id, kind, surface, external_ref, parent_ref, display_name, drift_state, last_activity_at, last_message_seq, created_at, archived_at)
			VALUES (?, ?, 'group', 'native', ?, '', '', 'active', ?, 0, ?, ?)
		`), id, projID, fmt.Sprintf("thread:%s:%s", projID, topicID), oldActivity, oldActivity, archivedAt)
		require.NoError(t, err)
	}

	// Project A topics:
	// 1. Valid active conversation
	activeTopicID := uuid.NewString()
	activeConvID := uuid.NewString()
	insertGroupConv(activeConvID, projA, activeTopicID, nil)
	require.NoError(t, wcs.CreateTopic(ctx, WebChatTopic{
		ID:             activeTopicID,
		ProjectID:      projA,
		Name:           "active",
		IsGeneral:      true,
		ConversationID: activeConvID,
		CreatedBy:      userID,
		CreatedAt:      oldActivity,
		LastActivityAt: oldActivity,
	}))

	// 2. Valid archived conversation
	archivedTopicID := uuid.NewString()
	archivedConvID := uuid.NewString()
	insertGroupConv(archivedConvID, projA, archivedTopicID, &archTime)
	require.NoError(t, wcs.CreateTopic(ctx, WebChatTopic{
		ID:             archivedTopicID,
		ProjectID:      projA,
		Name:           "archived",
		ConversationID: archivedConvID,
		CreatedBy:      userID,
		CreatedAt:      oldActivity,
		LastActivityAt: oldActivity,
	}))

	// 3. Empty conversation_id (unlinked legacy topic, inserted directly as CreateTopic mints a conversation)
	emptyTopicID := uuid.NewString()
	_, err := db.ExecContext(ctx, rebind(`
		INSERT INTO webchat_topic (id, project_id, name, is_general, conversation_id, created_by, created_at, last_activity_at)
		VALUES (?, ?, 'empty-conv', ?, '', ?, ?, ?)
	`), emptyTopicID, projA, false, userID, oldActivity, oldActivity)
	require.NoError(t, err)

	// 4. Malformed (non-UUID) conversation_id (simulating a corrupted stored row)
	badTopicID := uuid.NewString()
	_, err = db.ExecContext(ctx, rebind(`
		INSERT INTO webchat_topic (id, project_id, name, is_general, conversation_id, created_by, created_at, last_activity_at)
		VALUES (?, ?, 'malformed-conv', ?, 'not-a-uuid', ?, ?, ?)
	`), badTopicID, projA, false, userID, oldActivity, oldActivity)
	require.NoError(t, err)

	// 5. On Postgres, also verify uppercase canonical UUID still matches conversations.id.
	var upperTopicID, upperConvID string
	if isPostgres {
		upperTopicID = uuid.NewString()
		upperConvID = uuid.NewString()
		insertGroupConv(upperConvID, projA, upperTopicID, &archTime)
		_, err = db.ExecContext(ctx, rebind(`
			INSERT INTO webchat_topic (id, project_id, name, is_general, conversation_id, created_by, created_at, last_activity_at)
			VALUES (?, ?, 'upper-uuid', ?, ?, ?, ?, ?)
		`), upperTopicID, projA, false, strings.ToUpper(upperConvID), userID, oldActivity, oldActivity)
		require.NoError(t, err)
	}

	// Project B topic (valid active conversation, sibling project in batch read).
	siblingTopicID := uuid.NewString()
	siblingConvID := uuid.NewString()
	insertGroupConv(siblingConvID, projB, siblingTopicID, nil)
	require.NoError(t, wcs.CreateTopic(ctx, WebChatTopic{
		ID:             siblingTopicID,
		ProjectID:      projB,
		Name:           "sibling-general",
		IsGeneral:      true,
		ConversationID: siblingConvID,
		CreatedBy:      userID,
		CreatedAt:      oldActivity,
		LastActivityAt: oldActivity,
	}))

	// 0. Startup migration reconcileTopicConversations must tolerate malformed
	// conversation_id rows (and still reconcile valid and uppercase rows)
	// rather than failing wcs.Init() with SQLSTATE 22P02.
	_, err = db.ExecContext(ctx, rebind(`DELETE FROM webchat_migrations WHERE name = ?`), "topic_conversation_reconcile")
	require.NoError(t, err)
	require.NoError(t, wcs.Init(), "Init must tolerate malformed conversation_id during reconcileTopicConversations")

	var activeDisplayName string
	require.NoError(t, db.QueryRowContext(ctx, rebind(`SELECT display_name FROM conversations WHERE id = ?`), activeConvID).Scan(&activeDisplayName))
	assert.Equal(t, "active", activeDisplayName, "reconcileTopicConversations must still converge valid rows")
	if isPostgres {
		var upperDisplayName string
		require.NoError(t, db.QueryRowContext(ctx, rebind(`SELECT display_name FROM conversations WHERE id = ?`), upperConvID).Scan(&upperDisplayName))
		assert.Equal(t, "upper-uuid", upperDisplayName, "reconcileTopicConversations must still converge uppercase canonical UUID rows on Postgres")
	}

	// 1. GetTopic on malformed, empty, valid active, valid archived (and uppercase on Postgres).
	gotBad, err := wcs.GetTopic(ctx, badTopicID)
	require.NoError(t, err, "GetTopic must tolerate malformed conversation_id")
	require.NotNil(t, gotBad)
	assert.Equal(t, "not-a-uuid", gotBad.ConversationID)
	assert.Nil(t, gotBad.ArchivedAt)

	gotEmpty, err := wcs.GetTopic(ctx, emptyTopicID)
	require.NoError(t, err)
	require.NotNil(t, gotEmpty)
	assert.Empty(t, gotEmpty.ConversationID)
	assert.Nil(t, gotEmpty.ArchivedAt)

	gotActive, err := wcs.GetTopic(ctx, activeTopicID)
	require.NoError(t, err)
	require.NotNil(t, gotActive)
	assert.Nil(t, gotActive.ArchivedAt)

	gotArchived, err := wcs.GetTopic(ctx, archivedTopicID)
	require.NoError(t, err)
	require.NotNil(t, gotArchived)
	require.NotNil(t, gotArchived.ArchivedAt)
	assert.True(t, gotArchived.ArchivedAt.Equal(archTime))

	if isPostgres {
		gotUpper, err := wcs.GetTopic(ctx, upperTopicID)
		require.NoError(t, err)
		require.NotNil(t, gotUpper)
		require.NotNil(t, gotUpper.ArchivedAt, "uppercase canonical UUID must still match conversations.id on Postgres")
		assert.True(t, gotUpper.ArchivedAt.Equal(archTime))
	}

	// 2. ListTopics / ListTopicsWithFilter on project A (contains malformed row).
	wantProjATotal := 4
	wantProjAArchived := 1
	if isPostgres {
		wantProjATotal = 5
		wantProjAArchived = 2
	}

	listedAll, err := wcs.ListTopics(ctx, projA)
	require.NoError(t, err, "ListTopics must tolerate malformed conversation_id")
	assert.Len(t, listedAll, wantProjATotal)

	listedActive, err := wcs.ListTopicsWithFilter(ctx, projA, store.ArchivedExclude)
	require.NoError(t, err, "ListTopicsWithFilter(ArchivedExclude) must tolerate malformed conversation_id")
	assert.Len(t, listedActive, 3) // active + empty + malformed

	listedArchived, err := wcs.ListTopicsWithFilter(ctx, projA, store.ArchivedOnly)
	require.NoError(t, err, "ListTopicsWithFilter(ArchivedOnly) must tolerate malformed conversation_id")
	assert.Len(t, listedArchived, wantProjAArchived)

	// 3. ListTopicsByProjects / ListTopicsByProjectsWithFilter across projA + projB
	// (malformed row in projA must not break sibling project projB).
	byProjAll, err := wcs.ListTopicsByProjects(ctx, []string{projA, projB})
	require.NoError(t, err, "ListTopicsByProjects must tolerate malformed conversation_id")
	assert.Len(t, byProjAll, wantProjATotal+1)

	byProjActive, err := wcs.ListTopicsByProjectsWithFilter(ctx, []string{projA, projB}, store.ArchivedExclude)
	require.NoError(t, err, "ListTopicsByProjectsWithFilter(ArchivedExclude) must tolerate malformed conversation_id")
	assert.Len(t, byProjActive, 4) // 3 in projA + 1 in projB

	byProjArchived, err := wcs.ListTopicsByProjectsWithFilter(ctx, []string{projA, projB}, store.ArchivedOnly)
	require.NoError(t, err, "ListTopicsByProjectsWithFilter(ArchivedOnly) must tolerate malformed conversation_id")
	assert.Len(t, byProjArchived, wantProjAArchived)

	// 4. ArchiveTopicGuarded active-thread count query tolerates malformed sibling row.
	archiveNow := now.Add(-5 * time.Minute)
	require.NoError(t, wcs.ArchiveTopicGuarded(ctx, activeTopicID, &archiveNow, nil),
		"ArchiveTopicGuarded must tolerate sibling topic with malformed conversation_id")

	// Unarchive so we can also test DeleteTopicWithOptions(ArchivedAware: true)
	// against the same project containing the malformed sibling row.
	require.NoError(t, wcs.ArchiveTopicGuarded(ctx, activeTopicID, nil, nil))

	// 5. DeleteTopicWithOptions(ArchivedAware: true) active-thread count query tolerates malformed sibling row.
	require.NoError(t, wcs.DeleteTopicWithOptions(ctx, activeTopicID, DeleteTopicOptions{ArchivedAware: true}),
		"DeleteTopicWithOptions(ArchivedAware) must tolerate sibling topic with malformed conversation_id")
}

func TestTopicReads_MalformedConversationID_SQLite(t *testing.T) {
	wcs, _, db := newEntWebChatStore(t)
	testTopicReadsMalformedConversationIDParity(t, wcs, db, false)
}

func TestTopicReads_MalformedConversationID_Postgres(t *testing.T) {
	dsn := hubtestutil.RequirePostgresDSN(t)
	ctx := context.Background()
	schema := fmt.Sprintf("test_topic_malformed_conv_%d", time.Now().UnixNano())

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

	testTopicReadsMalformedConversationIDParity(t, wcs, db, true)
}

// TestTopicActiveCount_UppercaseArchivedSibling_Postgres verifies that the
// lower() normalization in pgUUIDText("lower(t.conversation_id)") is preserved
// at both active-thread count sites (ArchiveTopicGuarded and
// DeleteTopicWithOptions). If lower() were dropped, an archived sibling topic
// whose conversation_id is stored in uppercase would fail the LEFT JOIN,
// appear with c.archived_at IS NULL, and be miscounted as active—allowing the
// last active thread to be archived or deleted instead of returning
// ErrLastThread.
//
// Postgres-only: SQLite stores conversation_id as case-sensitive TEXT without
// UUID normalization.
func TestTopicActiveCount_UppercaseArchivedSibling_Postgres(t *testing.T) {
	dsn := hubtestutil.RequirePostgresDSN(t)
	ctx := context.Background()
	schema := fmt.Sprintf("test_topic_upper_active_%d", time.Now().UnixNano())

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

	projID := uuid.NewString()
	userID := uuid.NewString()
	now := time.Now().UTC().Truncate(time.Microsecond)
	archTime := now.Add(-30 * time.Minute)
	oldActivity := now.Add(-2 * time.Hour)

	insertGroupConv := func(id, topicID string, archivedAt *time.Time) {
		_, execErr := db.ExecContext(ctx, `
			INSERT INTO conversations (id, project_id, kind, surface, external_ref, parent_ref, display_name, drift_state, last_activity_at, last_message_seq, created_at, archived_at)
			VALUES ($1, $2, 'group', 'native', $3, '', '', 'active', $4, 0, $5, $6)
		`, id, projID, fmt.Sprintf("thread:%s:%s", projID, topicID), oldActivity, oldActivity, archivedAt)
		require.NoError(t, execErr)
	}

	// Only active topic in the project.
	activeTopicID := uuid.NewString()
	activeConvID := uuid.NewString()
	insertGroupConv(activeConvID, activeTopicID, nil)
	require.NoError(t, wcs.CreateTopic(ctx, WebChatTopic{
		ID:             activeTopicID,
		ProjectID:      projID,
		Name:           "active",
		IsGeneral:      true,
		ConversationID: activeConvID,
		CreatedBy:      userID,
		CreatedAt:      oldActivity,
		LastActivityAt: oldActivity,
	}))

	// Only other topic in the project: an archived conversation stored with an
	// UPPERCASE canonical UUID in webchat_topic.conversation_id.
	upperArchivedTopicID := uuid.NewString()
	upperArchivedConvID := uuid.NewString()
	insertGroupConv(upperArchivedConvID, upperArchivedTopicID, &archTime)
	_, err = db.ExecContext(ctx, `
		INSERT INTO webchat_topic (id, project_id, name, is_general, conversation_id, created_by, created_at, last_activity_at)
		VALUES ($1, $2, 'upper-archived', $3, $4, $5, $6, $7)
	`, upperArchivedTopicID, projID, false, strings.ToUpper(upperArchivedConvID), userID, oldActivity, oldActivity)
	require.NoError(t, err)

	// Archiving the active topic must return ErrLastThread because the uppercase
	// sibling is archived and must not count as active.
	archiveNow := now.Add(-5 * time.Minute)
	require.ErrorIs(t, wcs.ArchiveTopicGuarded(ctx, activeTopicID, &archiveNow, nil), ErrLastThread,
		"ArchiveTopicGuarded must recognize uppercase archived sibling as archived")

	// Deleting the active topic with ArchivedAware must also return ErrLastThread.
	require.ErrorIs(t, wcs.DeleteTopicWithOptions(ctx, activeTopicID, DeleteTopicOptions{ArchivedAware: true}), ErrLastThread,
		"DeleteTopicWithOptions(ArchivedAware) must recognize uppercase archived sibling as archived")

	// Confirm the active topic remains intact and unarchived.
	got, err := wcs.GetTopic(ctx, activeTopicID)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Nil(t, got.ArchivedAt)
}
