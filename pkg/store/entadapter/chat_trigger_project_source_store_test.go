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
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/ent/entc"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestChatTriggerProjectSourceStore_CRUDPurgeAndProjectDelete(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)

	now := time.Now().UTC().Truncate(time.Microsecond)
	projA := &store.Project{
		ID:        uuid.NewString(),
		Name:      "Chat Source Project A",
		Slug:      "chat-src-a-" + uuid.NewString()[:8],
		Created:   now,
		Updated:   now,
		CreatedBy: uuid.NewString(),
	}
	require.NoError(t, cs.CreateProject(ctx, projA))

	projB := &store.Project{
		ID:        uuid.NewString(),
		Name:      "Chat Source Project B",
		Slug:      "chat-src-b-" + uuid.NewString()[:8],
		Created:   now,
		Updated:   now,
		CreatedBy: uuid.NewString(),
	}
	require.NoError(t, cs.CreateProject(ctx, projB))

	// 1. Missing row returns ErrNotFound (meaning both flags false).
	_, err := cs.GetChatTriggerProjectSource(ctx, projA.ID)
	require.ErrorIs(t, err, store.ErrNotFound)

	// Input validation.
	require.ErrorIs(t, cs.UpsertChatTriggerProjectSource(ctx, nil), store.ErrInvalidInput)
	require.ErrorIs(t, cs.UpsertChatTriggerProjectSource(ctx, &store.ChatTriggerProjectSource{
		ProjectID: projA.ID,
		UpdatedBy: "",
	}), store.ErrInvalidInput)

	// 2. Upsert creates row, then full-replace updates in place preserving ID.
	actor1 := uuid.NewString()
	src := &store.ChatTriggerProjectSource{
		ProjectID:     projA.ID,
		GroupEnabled:  true,
		DirectEnabled: false,
		UpdatedBy:     actor1,
	}
	require.NoError(t, cs.UpsertChatTriggerProjectSource(ctx, src))
	require.NotEmpty(t, src.ID)
	firstID := src.ID

	got, err := cs.GetChatTriggerProjectSource(ctx, projA.ID)
	require.NoError(t, err)
	assert.Equal(t, firstID, got.ID)
	assert.True(t, got.GroupEnabled)
	assert.False(t, got.DirectEnabled)
	assert.Equal(t, actor1, got.UpdatedBy)

	actor2 := uuid.NewString()
	srcUpdate := &store.ChatTriggerProjectSource{
		ProjectID:     projA.ID,
		GroupEnabled:  true,
		DirectEnabled: true,
		UpdatedBy:     actor2,
	}
	require.NoError(t, cs.UpsertChatTriggerProjectSource(ctx, srcUpdate))
	assert.Equal(t, firstID, srcUpdate.ID, "upsert must preserve row ID")

	got, err = cs.GetChatTriggerProjectSource(ctx, projA.ID)
	require.NoError(t, err)
	assert.True(t, got.GroupEnabled)
	assert.True(t, got.DirectEnabled)
	assert.Equal(t, actor2, got.UpdatedBy)

	// 3. Seed group + direct (active, soft-deleted, and backstop-without-attr)
	// conversations, events, and fires in Project A, plus a direct event in Project B.
	groupConv := &store.Conversation{
		ID:          uuid.NewString(),
		Kind:        "group",
		Surface:     "native",
		ExternalRef: "thread:grp-" + uuid.NewString()[:8],
		DriftState:  "active",
		ProjectID:   &projA.ID,
		CreatedAt:   now,
	}
	require.NoError(t, cs.CreateConversation(ctx, groupConv))

	dmLive := &store.Conversation{
		ID:          uuid.NewString(),
		Kind:        "direct",
		Surface:     "native",
		ExternalRef: "dm:agent:" + uuid.NewString() + ":user:" + uuid.NewString(),
		DriftState:  "active",
		CreatedAt:   now,
	}
	require.NoError(t, cs.CreateConversation(ctx, dmLive))

	dmSoftDel := &store.Conversation{
		ID:          uuid.NewString(),
		Kind:        "direct",
		Surface:     "native",
		ExternalRef: "dm:agent:" + uuid.NewString() + ":user:" + uuid.NewString(),
		DriftState:  "active",
		CreatedAt:   now,
	}
	require.NoError(t, cs.CreateConversation(ctx, dmSoftDel))

	dmBackstop := &store.Conversation{
		ID:          uuid.NewString(),
		Kind:        "direct",
		Surface:     "native",
		ExternalRef: "dm:agent:" + uuid.NewString() + ":user:" + uuid.NewString(),
		DriftState:  "active",
		CreatedAt:   now,
	}
	require.NoError(t, cs.CreateConversation(ctx, dmBackstop))

	dmProjB := &store.Conversation{
		ID:          uuid.NewString(),
		Kind:        "direct",
		Surface:     "native",
		ExternalRef: "dm:agent:" + uuid.NewString() + ":user:" + uuid.NewString(),
		DriftState:  "active",
		CreatedAt:   now,
	}
	require.NoError(t, cs.CreateConversation(ctx, dmProjB))

	mkTrigger := func(projID string) string {
		tr := &store.Trigger{
			ID:            uuid.NewString(),
			ProjectID:     projID,
			Name:          "tr-" + uuid.NewString()[:8],
			SourceKind:    store.TriggerSourceKindChat,
			MatchTypes:    []string{"chat.message.text"},
			ActionType:    store.TriggerActionReact,
			ActionPayload: `{"emoji":"👍","emojiName":"+1"}`,
			Status:        store.TriggerStatusActive,
		}
		require.NoError(t, cs.CreateTrigger(ctx, tr))
		return tr.ID
	}
	trA := mkTrigger(projA.ID)
	trB := mkTrigger(projB.ID)

	seedEventAndFire := func(projID, trID, convID, convKind, payloadRef string) (string, string) {
		attrs := map[string]string{}
		if convKind != "" {
			attrs["conversation_kind"] = convKind
		}
		ev := &store.TriggerEvent{
			ID:         uuid.NewString(),
			ProjectID:  projID,
			SourceKind: store.TriggerSourceKindChat,
			SourceID:   convID,
			Type:       "chat.message.text",
			Subject:    "chat:" + convID,
			DedupKey:   uuid.NewString(),
			OccurredAt: now,
			ReceivedAt: now,
			Attributes: attrs,
			Payload:    `{"body":"hello"}`,
			PayloadRef: payloadRef,
			Facts:      `{"message":{"kind":"text","body":"hello"}}`,
			Origin:     "user",
			Status:     store.TriggerEventStatusProcessed,
			CreatedAt:  now,
		}
		require.NoError(t, cs.CreateTriggerEvent(ctx, ev))
		fire := &store.TriggerFire{
			ID:          uuid.NewString(),
			TriggerID:   trID,
			ProjectID:   projID,
			EventID:     ev.ID,
			ActionIndex: 0,
			ActionType:  store.TriggerActionReact,
			Subject:     ev.Subject,
			Status:      store.TriggerFireStatusFired,
			LeaseUntil:  now.Add(time.Minute),
			RuleTrace:   "{}",
			CreatedAt:   now,
		}
		claimed, _, fErr := cs.ClaimTriggerFire(ctx, fire)
		require.NoError(t, fErr)
		require.True(t, claimed)
		return ev.ID, fire.ID
	}

	grpEvID, grpFireID := seedEventAndFire(projA.ID, trA, groupConv.ID, "group", "overflow/grp-a-1")
	dmLiveEvID, dmLiveFireID := seedEventAndFire(projA.ID, trA, dmLive.ID, "direct", "overflow/dm-a-1")
	dmSoftDelEvID, dmSoftDelFireID := seedEventAndFire(projA.ID, trA, dmSoftDel.ID, "direct", "overflow/dm-a-2")
	dmBackstopEvID, dmBackstopFireID := seedEventAndFire(projA.ID, trA, dmBackstop.ID, "", "overflow/dm-a-3")
	dmProjBEvID, _ := seedEventAndFire(projB.ID, trB, dmProjB.ID, "direct", "overflow/dm-b-1")

	// Soft-delete dmSoftDel directly so we prove purge covers soft-deleted DMs too.
	require.NoError(t, client.Conversation.UpdateOneID(uuid.MustParse(dmSoftDel.ID)).SetDeletedAt(now).Exec(ctx))

	// 4. DeleteChatTriggerDirectDataForProject purges direct events/fires/payloadRefs
	// for Project A while leaving group events/fires, Project A's source row, and
	// Project B's direct event intact.
	evDel, fireDel, refs, err := cs.DeleteChatTriggerDirectDataForProject(ctx, projA.ID)
	require.NoError(t, err)
	assert.Equal(t, 3, evDel)
	assert.Equal(t, 3, fireDel)
	assert.ElementsMatch(t, []string{"overflow/dm-a-1", "overflow/dm-a-2", "overflow/dm-a-3"}, refs)

	// Project A's source row is preserved (caller updates/deletes it atomically in WithTx).
	stillRow, err := cs.GetChatTriggerProjectSource(ctx, projA.ID)
	require.NoError(t, err)
	assert.Equal(t, firstID, stillRow.ID)

	// Direct events/fires in Project A are gone.
	for _, evID := range []string{dmLiveEvID, dmSoftDelEvID, dmBackstopEvID} {
		_, gErr := cs.GetTriggerEvent(ctx, evID)
		assert.ErrorIs(t, gErr, store.ErrNotFound)
	}
	for _, fID := range []string{dmLiveFireID, dmSoftDelFireID, dmBackstopFireID} {
		_, fErr := cs.GetTriggerFire(ctx, fID)
		assert.ErrorIs(t, fErr, store.ErrNotFound)
	}
	// Group event/fire in Project A and direct event in Project B remain.
	_, err = cs.GetTriggerEvent(ctx, grpEvID)
	require.NoError(t, err)
	_, err = cs.GetTriggerFire(ctx, grpFireID)
	require.NoError(t, err)
	_, err = cs.GetTriggerEvent(ctx, dmProjBEvID)
	require.NoError(t, err)

	// Idempotent second call.
	evDel, fireDel, refs, err = cs.DeleteChatTriggerDirectDataForProject(ctx, projA.ID)
	require.NoError(t, err)
	assert.Equal(t, 0, evDel)
	assert.Equal(t, 0, fireDel)
	assert.Empty(t, refs)

	// 5. DeleteChatTriggerDataForConversation (2-int signature) deletes group event+fire idempotently.
	cEvDel, cFireDel, err := cs.DeleteChatTriggerDataForConversation(ctx, groupConv.ID)
	require.NoError(t, err)
	assert.Equal(t, 1, cEvDel)
	assert.Equal(t, 1, cFireDel)
	cEvDel, cFireDel, err = cs.DeleteChatTriggerDataForConversation(ctx, groupConv.ID)
	require.NoError(t, err)
	assert.Equal(t, 0, cEvDel)
	assert.Equal(t, 0, cFireDel)

	// 6. DeleteChatTriggerDataForProject removes the source row AND both group+direct chat events/fires.
	seedEventAndFire(projA.ID, trA, groupConv.ID, "group", "overflow/grp-a-2")
	seedEventAndFire(projA.ID, trA, dmLive.ID, "direct", "overflow/dm-a-4")

	sDel, pEvDel, pFireDel, pRefs, err := cs.DeleteChatTriggerDataForProject(ctx, projA.ID)
	require.NoError(t, err)
	assert.Equal(t, 1, sDel)
	assert.Equal(t, 2, pEvDel)
	assert.Equal(t, 2, pFireDel)
	assert.ElementsMatch(t, []string{"overflow/grp-a-2", "overflow/dm-a-4"}, pRefs)

	_, err = cs.GetChatTriggerProjectSource(ctx, projA.ID)
	assert.ErrorIs(t, err, store.ErrNotFound)

	// Idempotent second call.
	sDel, pEvDel, pFireDel, pRefs, err = cs.DeleteChatTriggerDataForProject(ctx, projA.ID)
	require.NoError(t, err)
	assert.Equal(t, 0, sDel)
	assert.Equal(t, 0, pEvDel)
	assert.Equal(t, 0, pFireDel)
	assert.Empty(t, pRefs)

	// 7. DeleteChatTriggerProjectSource is idempotent.
	require.NoError(t, cs.DeleteChatTriggerProjectSource(ctx, projA.ID))

	// 8. CompositeStore.DeleteProject cleans up chat_trigger_project_sources and chat events/fires.
	require.NoError(t, cs.UpsertChatTriggerProjectSource(ctx, &store.ChatTriggerProjectSource{
		ProjectID:     projB.ID,
		GroupEnabled:  true,
		DirectEnabled: true,
		UpdatedBy:     actor1,
	}))
	require.NoError(t, cs.DeleteProject(ctx, projB.ID))
	_, err = cs.GetChatTriggerProjectSource(ctx, projB.ID)
	assert.ErrorIs(t, err, store.ErrNotFound)
	_, err = cs.GetTriggerEvent(ctx, dmProjBEvID)
	assert.ErrorIs(t, err, store.ErrNotFound)
}

// TestAutoMigrate_DropsChatTriggerBindings_FailClosedNoAutoEnable verifies
// SEC3R4-3.2 / Scenario 3R4-3A: on a database containing legacy
// chat_trigger_bindings rows, entc.AutoMigrate drops the table idempotently
// and does NOT auto-enable group_enabled or direct_enabled in
// chat_trigger_project_sources.
func TestAutoMigrate_DropsChatTriggerBindings_FailClosedNoAutoEnable(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)

	now := time.Now().UTC().Truncate(time.Microsecond)
	projA := &store.Project{
		ID:        uuid.NewString(),
		Name:      "Legacy Bindings Project",
		Slug:      "legacy-bind-" + uuid.NewString()[:8],
		Created:   now,
		Updated:   now,
		CreatedBy: uuid.NewString(),
	}
	require.NoError(t, cs.CreateProject(ctx, projA))

	// Simulate a pre-Rev-4 database with a populated chat_trigger_bindings table.
	drv := client.Driver()
	require.NoError(t, drv.Exec(ctx, `CREATE TABLE IF NOT EXISTS chat_trigger_bindings (
		id TEXT PRIMARY KEY,
		project_id TEXT NOT NULL,
		conversation_id TEXT NOT NULL,
		bound_by TEXT NOT NULL,
		created_at TIMESTAMP NOT NULL
	)`, []any{}, nil))
	require.NoError(t, drv.Exec(ctx, `INSERT INTO chat_trigger_bindings (id, project_id, conversation_id, bound_by, created_at) VALUES ('`+uuid.NewString()+`', '`+projA.ID+`', '`+uuid.NewString()+`', '`+uuid.NewString()+`', '2026-12-01T00:00:00Z')`, []any{}, nil))

	// First AutoMigrate drops chat_trigger_bindings without auto-enabling anything.
	require.NoError(t, entc.AutoMigrate(ctx, client))

	// Verify the table is gone (querying it must fail).
	err := drv.Exec(ctx, `SELECT COUNT(*) FROM chat_trigger_bindings`, []any{}, nil)
	require.Error(t, err, "chat_trigger_bindings table must be dropped after AutoMigrate")

	// Verify no row was auto-created in chat_trigger_project_sources (fail closed).
	_, err = cs.GetChatTriggerProjectSource(ctx, projA.ID)
	require.ErrorIs(t, err, store.ErrNotFound, "migration must NOT auto-enable chat_trigger_project_sources")

	// Second AutoMigrate is idempotent.
	require.NoError(t, entc.AutoMigrate(ctx, client))
}
