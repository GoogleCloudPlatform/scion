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
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestChatTriggerBindingStore_CRUDAndDeleteCascades(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)

	now := time.Now().UTC()
	owner := &store.User{
		ID:          uuid.NewString(),
		Email:       "owner-bind@example.com",
		DisplayName: "Owner",
		Role:        store.UserRoleMember,
		Status:      "active",
		Created:     now,
	}
	require.NoError(t, cs.CreateUser(ctx, owner))

	proj := &store.Project{
		ID:      uuid.NewString(),
		Name:    "Chat Trigger Proj",
		Slug:    "chat-trigger-proj",
		OwnerID: owner.ID,
	}
	require.NoError(t, cs.CreateProject(ctx, proj))

	conv := &store.Conversation{
		ID:          uuid.NewString(),
		Kind:        "group",
		Surface:     "native",
		ExternalRef: "thread:" + proj.ID + ":ops",
		ProjectID:   &proj.ID,
		DriftState:  "active",
	}
	require.NoError(t, cs.CreateConversation(ctx, conv))

	// Create binding.
	b := &store.ChatTriggerBinding{
		ProjectID:      proj.ID,
		ConversationID: conv.ID,
		BoundBy:        owner.ID,
	}
	require.NoError(t, cs.CreateChatTriggerBinding(ctx, b))
	require.NotEmpty(t, b.ID)

	// Duplicate binding for same (project, conversation) fails.
	dup := &store.ChatTriggerBinding{
		ProjectID:      proj.ID,
		ConversationID: conv.ID,
		BoundBy:        owner.ID,
	}
	require.ErrorIs(t, cs.CreateChatTriggerBinding(ctx, dup), store.ErrAlreadyExists)

	// Get by ID, get by conversation ID, list.
	gotByID, err := cs.GetChatTriggerBinding(ctx, proj.ID, b.ID)
	require.NoError(t, err)
	assert.Equal(t, conv.ID, gotByID.ConversationID)

	gotByConv, err := cs.GetChatTriggerBindingByConversation(ctx, conv.ID)
	require.NoError(t, err)
	assert.Equal(t, b.ID, gotByConv.ID)

	listed, err := cs.ListChatTriggerBindings(ctx, proj.ID)
	require.NoError(t, err)
	require.Len(t, listed, 1)

	// Create a chat trigger with IncludeAgentMessages=true, an event with Facts+Origin, and a fire row.
	tr := &store.Trigger{
		ID:                   uuid.NewString(),
		ProjectID:            proj.ID,
		Name:                 "chat-rule",
		SourceKind:           store.TriggerSourceKindChat,
		SourceID:             conv.ID,
		MatchTypes:           []string{"chat.message.text"},
		ActionType:           store.TriggerActionMessage,
		ActionPayload:        `{"targetAgentId":"a1","message":"hi"}`,
		IncludeAgentMessages: true,
		Status:               store.TriggerStatusActive,
	}
	require.NoError(t, cs.CreateTrigger(ctx, tr))
	loadedTr, err := cs.GetTrigger(ctx, tr.ID)
	require.NoError(t, err)
	assert.True(t, loadedTr.IncludeAgentMessages)

	// Oversized facts snapshot (> 16 KiB) rejected.
	oversizedEv := &store.TriggerEvent{
		ID:         uuid.NewString(),
		ProjectID:  proj.ID,
		SourceKind: store.TriggerSourceKindChat,
		SourceID:   conv.ID,
		Type:       "chat.message.text",
		Subject:    "chat:" + conv.ID,
		DedupKey:   "msg-oversized",
		Facts:      strings.Repeat("x", store.MaxTriggerEventFactsBytes+1),
		Origin:     "user",
	}
	require.ErrorIs(t, cs.CreateTriggerEvent(ctx, oversizedEv), store.ErrInvalidInput)

	ev := &store.TriggerEvent{
		ID:         uuid.NewString(),
		ProjectID:  proj.ID,
		SourceKind: store.TriggerSourceKindChat,
		SourceID:   conv.ID,
		Type:       "chat.message.text",
		Subject:    "chat:" + conv.ID,
		DedupKey:   "msg-1",
		Facts:      `{"message":{"kind":"text"}}`,
		Origin:     "agent",
	}
	require.NoError(t, cs.CreateTriggerEvent(ctx, ev))
	loadedEv, err := cs.GetTriggerEvent(ctx, ev.ID)
	require.NoError(t, err)
	assert.Equal(t, `{"message":{"kind":"text"}}`, loadedEv.Facts)
	assert.Equal(t, "agent", loadedEv.Origin)

	fire := &store.TriggerFire{
		ID:          uuid.NewString(),
		TriggerID:   tr.ID,
		EventID:     ev.ID,
		ProjectID:   proj.ID,
		ActionIndex: 0,
		ActionType:  store.TriggerActionMessage,
		Subject:     ev.Subject,
		Status:      store.TriggerFireStatusFired,
		LeaseUntil:  now.Add(time.Minute),
	}
	claimed, _, err := cs.ClaimTriggerFire(ctx, fire)
	require.NoError(t, err)
	require.True(t, claimed)

	// DeleteConversation must explicitly delete binding, chat trigger_events, AND their trigger_fires in one tx (no orphan fires, D4).
	require.NoError(t, cs.DeleteConversation(ctx, conv.ID))

	_, err = cs.GetChatTriggerBindingByConversation(ctx, conv.ID)
	assert.ErrorIs(t, err, store.ErrNotFound)

	_, err = cs.GetTriggerEvent(ctx, ev.ID)
	assert.ErrorIs(t, err, store.ErrNotFound)

	fires, err := cs.ListTriggerFires(ctx, store.TriggerFireFilter{TriggerID: tr.ID}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	assert.Empty(t, fires.Items, "DeleteConversation must leave zero orphan trigger_fires for deleted chat events")

	// Also verify DeleteProject cascade for a second bound conversation.
	conv2 := &store.Conversation{
		ID:          uuid.NewString(),
		Kind:        "group",
		Surface:     "native",
		ExternalRef: "thread:" + proj.ID + ":ops2",
		ProjectID:   &proj.ID,
		DriftState:  "active",
	}
	require.NoError(t, cs.CreateConversation(ctx, conv2))
	require.NoError(t, cs.CreateChatTriggerBinding(ctx, &store.ChatTriggerBinding{
		ProjectID:      proj.ID,
		ConversationID: conv2.ID,
		BoundBy:        owner.ID,
	}))
	ev2 := &store.TriggerEvent{
		ID:         uuid.NewString(),
		ProjectID:  proj.ID,
		SourceKind: store.TriggerSourceKindChat,
		SourceID:   conv2.ID,
		Type:       "chat.message.text",
		Subject:    "chat:" + conv2.ID,
		DedupKey:   "msg-2",
		Facts:      `{"message":{"kind":"text"}}`,
		Origin:     "user",
	}
	require.NoError(t, cs.CreateTriggerEvent(ctx, ev2))
	require.NoError(t, cs.DeleteProject(ctx, proj.ID))

	_, err = cs.GetChatTriggerBindingByConversation(ctx, conv2.ID)
	assert.ErrorIs(t, err, store.ErrNotFound)
	_, err = cs.GetTriggerEvent(ctx, ev2.ID)
	assert.ErrorIs(t, err, store.ErrNotFound)
}

func TestDeleteChatTriggerDataForConversation_IdempotentAndOrphanList(t *testing.T) {
	cs := newTestCompositeStore(t)
	ctx := context.Background()
	now := time.Now().UTC()

	owner := &store.User{
		ID:          uuid.NewString(),
		Email:       "owner-h2@example.com",
		DisplayName: "Owner H2",
		Role:        store.UserRoleMember,
		Status:      "active",
		Created:     now,
	}
	require.NoError(t, cs.CreateUser(ctx, owner))
	proj := &store.Project{
		ID:      uuid.NewString(),
		Name:    "Proj H2",
		Slug:    "proj-h2",
		OwnerID: owner.ID,
	}
	require.NoError(t, cs.CreateProject(ctx, proj))

	convLive := &store.Conversation{
		ID:          uuid.NewString(),
		Kind:        "group",
		Surface:     "native",
		ExternalRef: "thread:" + proj.ID + ":live",
		ProjectID:   &proj.ID,
		DriftState:  "active",
	}
	require.NoError(t, cs.CreateConversation(ctx, convLive))
	require.NoError(t, cs.CreateChatTriggerBinding(ctx, &store.ChatTriggerBinding{
		ProjectID:      proj.ID,
		ConversationID: convLive.ID,
		BoundBy:        owner.ID,
	}))

	// Binding for a conversation ID that does not exist (orphan).
	missingConvID := uuid.NewString()
	require.NoError(t, cs.CreateChatTriggerBinding(ctx, &store.ChatTriggerBinding{
		ProjectID:      proj.ID,
		ConversationID: missingConvID,
		BoundBy:        owner.ID,
	}))
	tr := &store.Trigger{
		ID:            uuid.NewString(),
		ProjectID:     proj.ID,
		Name:          "h2-rule",
		SourceKind:    store.TriggerSourceKindChat,
		SourceID:      missingConvID,
		MatchTypes:    []string{"chat.message.text"},
		ActionType:    store.TriggerActionMessage,
		ActionPayload: `{"targetAgentId":"a1","message":"hi"}`,
		Status:        store.TriggerStatusActive,
	}
	require.NoError(t, cs.CreateTrigger(ctx, tr))
	ev := &store.TriggerEvent{
		ID:         uuid.NewString(),
		ProjectID:  proj.ID,
		SourceKind: store.TriggerSourceKindChat,
		SourceID:   missingConvID,
		Type:       "chat.message.text",
		Subject:    "chat:" + missingConvID,
		DedupKey:   "msg-orphan",
		Facts:      `{"message":{"kind":"text"}}`,
		Origin:     "user",
	}
	require.NoError(t, cs.CreateTriggerEvent(ctx, ev))
	fire := &store.TriggerFire{
		ID:          uuid.NewString(),
		TriggerID:   tr.ID,
		EventID:     ev.ID,
		ProjectID:   proj.ID,
		ActionIndex: 0,
		ActionType:  store.TriggerActionMessage,
		Subject:     ev.Subject,
		Status:      store.TriggerFireStatusFired,
		LeaseUntil:  now.Add(time.Minute),
	}
	claimed, _, err := cs.ClaimTriggerFire(ctx, fire)
	require.NoError(t, err)
	require.True(t, claimed)

	orphans, err := cs.ListOrphanChatTriggerBindingConversationIDs(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{missingConvID}, orphans, "only missing/soft-deleted conversation bindings must be reported as orphans")

	// First call deletes 1 binding, 1 event, 1 fire.
	bDel, eDel, fDel, err := cs.DeleteChatTriggerDataForConversation(ctx, missingConvID)
	require.NoError(t, err)
	assert.Equal(t, 1, bDel)
	assert.Equal(t, 1, eDel)
	assert.Equal(t, 1, fDel)

	// Second call is idempotent: deletes 0, 0, 0 with nil error.
	bDel, eDel, fDel, err = cs.DeleteChatTriggerDataForConversation(ctx, missingConvID)
	require.NoError(t, err)
	assert.Equal(t, 0, bDel)
	assert.Equal(t, 0, eDel)
	assert.Equal(t, 0, fDel)

	// Live conversation binding remains intact.
	orphans, err = cs.ListOrphanChatTriggerBindingConversationIDs(ctx)
	require.NoError(t, err)
	assert.Empty(t, orphans)
	liveB, err := cs.GetChatTriggerBindingByConversation(ctx, convLive.ID)
	require.NoError(t, err)
	assert.Equal(t, convLive.ID, liveB.ConversationID)
}

func TestChatTriggerDirectOptInStore_CRUDPurgeAndProjectDelete(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)
	now := time.Now().UTC().Truncate(time.Microsecond)

	owner := &store.User{
		ID:          uuid.NewString(),
		Email:       "direct-optin-owner@example.com",
		DisplayName: "Owner",
		Role:        store.UserRoleMember,
		Status:      "active",
		Created:     now,
	}
	require.NoError(t, cs.CreateUser(ctx, owner))

	projA := &store.Project{ID: uuid.NewString(), Name: "Direct Proj A", Slug: "direct-proj-a", OwnerID: owner.ID}
	projB := &store.Project{ID: uuid.NewString(), Name: "Direct Proj B", Slug: "direct-proj-b", OwnerID: owner.ID}
	require.NoError(t, cs.CreateProject(ctx, projA))
	require.NoError(t, cs.CreateProject(ctx, projB))

	// Invalid input rejected.
	require.ErrorIs(t, cs.CreateChatTriggerDirectOptIn(ctx, &store.ChatTriggerDirectOptIn{ProjectID: projA.ID}), store.ErrInvalidInput)

	// Not found before creation.
	_, err := cs.GetChatTriggerDirectOptIn(ctx, projA.ID)
	require.ErrorIs(t, err, store.ErrNotFound)

	// Create opt-in for projA and projB.
	optA := &store.ChatTriggerDirectOptIn{ProjectID: projA.ID, EnabledBy: owner.ID, CreatedAt: now}
	require.NoError(t, cs.CreateChatTriggerDirectOptIn(ctx, optA))
	require.NotEmpty(t, optA.ID)

	// Duplicate for same project fails with ErrAlreadyExists (UNIQUE project_id).
	require.ErrorIs(t, cs.CreateChatTriggerDirectOptIn(ctx, &store.ChatTriggerDirectOptIn{
		ProjectID: projA.ID, EnabledBy: owner.ID,
	}), store.ErrAlreadyExists)

	gotA, err := cs.GetChatTriggerDirectOptIn(ctx, projA.ID)
	require.NoError(t, err)
	assert.Equal(t, optA.ID, gotA.ID)
	assert.Equal(t, projA.ID, gotA.ProjectID)
	assert.Equal(t, owner.ID, gotA.EnabledBy)
	assert.True(t, gotA.CreatedAt.Equal(now))

	optB := &store.ChatTriggerDirectOptIn{ProjectID: projB.ID, EnabledBy: owner.ID}
	require.NoError(t, cs.CreateChatTriggerDirectOptIn(ctx, optB))

	// Seed conversations in projA: one bound group, one live DM, one soft-deleted DM.
	groupConv := &store.Conversation{
		ID: uuid.NewString(), Kind: "group", Surface: "native",
		ExternalRef: "thread:" + projA.ID + ":grp", ProjectID: &projA.ID, DriftState: "active",
	}
	require.NoError(t, cs.CreateConversation(ctx, groupConv))
	require.NoError(t, cs.CreateChatTriggerBinding(ctx, &store.ChatTriggerBinding{
		ProjectID: projA.ID, ConversationID: groupConv.ID, BoundBy: owner.ID,
	}))

	dmLive := &store.Conversation{
		ID: uuid.NewString(), Kind: "direct", Surface: "native",
		ExternalRef: "dm:agent:" + uuid.NewString() + ":user:" + owner.ID, DriftState: "active",
	}
	require.NoError(t, cs.CreateConversation(ctx, dmLive))

	deletedAt := now.Add(-time.Minute)
	dmDeleted := &store.Conversation{
		ID: uuid.NewString(), Kind: "direct", Surface: "native",
		ExternalRef: "dm:agent:" + uuid.NewString() + ":user:" + owner.ID, DriftState: "active",
		DeletedAt: &deletedAt,
	}
	require.NoError(t, cs.CreateConversation(ctx, dmDeleted))

	trA := &store.Trigger{
		ID: uuid.NewString(), ProjectID: projA.ID, Name: "react-dm",
		SourceKind: store.TriggerSourceKindChat, MatchTypes: []string{"chat.message.text"},
		ActionType: store.TriggerActionReact, ActionPayload: `{"emoji":"👍","emojiName":"thumbs_up"}`,
		Status: store.TriggerStatusActive,
	}
	require.NoError(t, cs.CreateTrigger(ctx, trA))

	addEventAndFire := func(projectID, convID, dedupKey string, attrs map[string]string, payloadRef string) (string, string) {
		ev := &store.TriggerEvent{
			ID: uuid.NewString(), ProjectID: projectID, SourceKind: store.TriggerSourceKindChat,
			SourceID: convID, Type: "chat.message.text", Subject: "chat:" + convID,
			DedupKey: dedupKey, OccurredAt: now, ReceivedAt: now,
			Attributes: attrs, Payload: `{"body":"hi"}`, PayloadRef: payloadRef,
			Facts: `{"message":{"kind":"text","body":"hi"}}`, Origin: "user",
			Status: store.TriggerEventStatusProcessed, CreatedAt: now,
		}
		require.NoError(t, cs.CreateTriggerEvent(ctx, ev))
		fire := &store.TriggerFire{
			ID: uuid.NewString(), ProjectID: projectID, TriggerID: trA.ID, EventID: ev.ID,
			ActionIndex: 0, ActionType: store.TriggerActionReact,
			Subject: ev.Subject, Status: store.TriggerFireStatusFired,
			LeaseUntil: now.Add(time.Minute), RuleTrace: "{}", CreatedAt: now,
		}
		claimed, _, fErr := cs.ClaimTriggerFire(ctx, fire)
		require.NoError(t, fErr)
		require.True(t, claimed)
		return ev.ID, fire.ID
	}

	// Group events (2) must survive direct purge.
	grpEv1, _ := addEventAndFire(projA.ID, groupConv.ID, "grp-1", map[string]string{"conversation_kind": "group"}, "overflow/grp-1")
	grpEv2, _ := addEventAndFire(projA.ID, groupConv.ID, "grp-2", map[string]string{"conversation_kind": "group"}, "")

	// Direct events (3): two live DM events (one with overflow ref), one soft-deleted DM event
	// with empty attributes (exercises backstop conversation-kind join including soft-deleted convs).
	dmEv1, _ := addEventAndFire(projA.ID, dmLive.ID, "dm-1", map[string]string{"conversation_kind": "direct"}, "overflow/dm-1")
	dmEv2, _ := addEventAndFire(projA.ID, dmLive.ID, "dm-2", map[string]string{"conversation_kind": "direct"}, "")
	dmEv3, _ := addEventAndFire(projA.ID, dmDeleted.ID, "dm-3", map[string]string{}, "overflow/dm-3")

	// ProjB DM event must survive projA purge.
	projBDMConv := &store.Conversation{
		ID: uuid.NewString(), Kind: "direct", Surface: "native",
		ExternalRef: "dm:agent:" + uuid.NewString() + ":user:" + owner.ID, DriftState: "active",
	}
	require.NoError(t, cs.CreateConversation(ctx, projBDMConv))
	projBEv := &store.TriggerEvent{
		ID: uuid.NewString(), ProjectID: projB.ID, SourceKind: store.TriggerSourceKindChat,
		SourceID: projBDMConv.ID, Type: "chat.message.text", Subject: "chat:" + projBDMConv.ID,
		DedupKey: "projb-dm-1", OccurredAt: now, ReceivedAt: now,
		Attributes: map[string]string{"conversation_kind": "direct"}, Payload: `{"body":"b"}`,
		Facts: `{"message":{"kind":"text","body":"b"}}`, Origin: "user",
		Status: store.TriggerEventStatusProcessed, CreatedAt: now,
	}
	require.NoError(t, cs.CreateTriggerEvent(ctx, projBEv))

	// Execute R-P3-5 purge on projA.
	optIns, events, fires, payloadRefs, err := cs.DeleteChatTriggerDirectDataForProject(ctx, projA.ID)
	require.NoError(t, err)
	assert.Equal(t, 1, optIns)
	assert.Equal(t, 3, events)
	assert.Equal(t, 3, fires)
	assert.ElementsMatch(t, []string{"overflow/dm-1", "overflow/dm-3"}, payloadRefs)

	// Opt-in row removed, all 3 DM events gone.
	_, err = cs.GetChatTriggerDirectOptIn(ctx, projA.ID)
	require.ErrorIs(t, err, store.ErrNotFound)
	for _, id := range []string{dmEv1, dmEv2, dmEv3} {
		_, err = cs.GetTriggerEvent(ctx, id)
		require.ErrorIs(t, err, store.ErrNotFound)
	}

	// Bound group binding, events, and fires in projA are completely preserved.
	gotGroupBinding, err := cs.GetChatTriggerBindingByConversation(ctx, groupConv.ID)
	require.NoError(t, err)
	assert.Equal(t, groupConv.ID, gotGroupBinding.ConversationID)
	for _, id := range []string{grpEv1, grpEv2} {
		_, err = cs.GetTriggerEvent(ctx, id)
		require.NoError(t, err)
	}
	groupFires, err := cs.ListTriggerFires(ctx, store.TriggerFireFilter{ProjectID: projA.ID}, store.ListOptions{Limit: 20})
	require.NoError(t, err)
	assert.Len(t, groupFires.Items, 2)

	// ProjB opt-in and DM event untouched.
	_, err = cs.GetChatTriggerDirectOptIn(ctx, projB.ID)
	require.NoError(t, err)
	_, err = cs.GetTriggerEvent(ctx, projBEv.ID)
	require.NoError(t, err)

	// Idempotent second call on projA and unknown project ID.
	optIns, events, fires, payloadRefs, err = cs.DeleteChatTriggerDirectDataForProject(ctx, projA.ID)
	require.NoError(t, err)
	assert.Equal(t, 0, optIns)
	assert.Equal(t, 0, events)
	assert.Equal(t, 0, fires)
	assert.Empty(t, payloadRefs)

	optIns, events, fires, payloadRefs, err = cs.DeleteChatTriggerDirectDataForProject(ctx, uuid.NewString())
	require.NoError(t, err)
	assert.Equal(t, 0, optIns)
	assert.Equal(t, 0, events)
	assert.Equal(t, 0, fires)
	assert.Empty(t, payloadRefs)

	// Project delete removes chat_trigger_direct_opt_ins row (R-P3-5 / SEC3-7.3).
	require.NoError(t, cs.DeleteProject(ctx, projB.ID))
	_, err = cs.GetChatTriggerDirectOptIn(ctx, projB.ID)
	require.ErrorIs(t, err, store.ErrNotFound)

	// Orphan opt-in detection (project_id with no matching project row).
	orphanProjID := uuid.NewString()
	require.NoError(t, cs.CreateChatTriggerDirectOptIn(ctx, &store.ChatTriggerDirectOptIn{
		ProjectID: orphanProjID, EnabledBy: owner.ID,
	}))
	orphanProjs, err := cs.ListOrphanChatTriggerDirectOptInProjectIDs(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{orphanProjID}, orphanProjs)

	optIns, _, _, _, err = cs.DeleteChatTriggerDirectDataForProject(ctx, orphanProjID)
	require.NoError(t, err)
	assert.Equal(t, 1, optIns)
	orphanProjs, err = cs.ListOrphanChatTriggerDirectOptInProjectIDs(ctx)
	require.NoError(t, err)
	assert.Empty(t, orphanProjs)
}
