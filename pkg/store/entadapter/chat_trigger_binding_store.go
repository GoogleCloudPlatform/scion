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

package entadapter

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/chattriggerbinding"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/chattriggerdirectoptin"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/conversation"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/project"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/triggerevent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/triggerfire"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
)

var _ store.ChatTriggerBindingStore = (*TriggerStore)(nil)
var _ store.ChatTriggerBindingStore = (*CompositeStore)(nil)

func entChatTriggerBindingToStore(e *ent.ChatTriggerBinding) *store.ChatTriggerBinding {
	return &store.ChatTriggerBinding{
		ID:             e.ID.String(),
		ProjectID:      e.ProjectID.String(),
		ConversationID: e.ConversationID.String(),
		BoundBy:        e.BoundBy,
		CreatedAt:      e.CreatedAt,
	}
}

func (s *TriggerStore) CreateChatTriggerBinding(ctx context.Context, b *store.ChatTriggerBinding) error {
	if b == nil || b.ProjectID == "" || b.ConversationID == "" || strings.TrimSpace(b.BoundBy) == "" {
		return store.ErrInvalidInput
	}
	pid, err := parseUUID(b.ProjectID)
	if err != nil {
		return err
	}
	cid, err := parseUUID(b.ConversationID)
	if err != nil {
		return err
	}
	uid := uuid.New()
	if b.ID != "" {
		uid, err = parseUUID(b.ID)
		if err != nil {
			return err
		}
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	if !b.CreatedAt.IsZero() {
		now = b.CreatedAt.UTC().Truncate(time.Microsecond)
	}
	created, err := s.client.ChatTriggerBinding.Create().
		SetID(uid).
		SetProjectID(pid).
		SetConversationID(cid).
		SetBoundBy(strings.TrimSpace(b.BoundBy)).
		SetCreatedAt(now).
		Save(ctx)
	if err != nil {
		return mapError(err)
	}
	*b = *entChatTriggerBindingToStore(created)
	return nil
}

func (s *TriggerStore) GetChatTriggerBinding(ctx context.Context, projectID, idOrConversationID string) (*store.ChatTriggerBinding, error) {
	pid, err := parseGetID(projectID)
	if err != nil {
		return nil, err
	}
	targetID, err := parseGetID(idOrConversationID)
	if err != nil {
		return nil, err
	}
	row, err := s.client.ChatTriggerBinding.Query().
		Where(
			chattriggerbinding.ProjectIDEQ(pid),
			chattriggerbinding.Or(
				chattriggerbinding.IDEQ(targetID),
				chattriggerbinding.ConversationIDEQ(targetID),
			),
		).
		Only(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	return entChatTriggerBindingToStore(row), nil
}

func (s *TriggerStore) GetChatTriggerBindingByConversation(ctx context.Context, conversationID string) (*store.ChatTriggerBinding, error) {
	cid, err := parseGetID(conversationID)
	if err != nil {
		return nil, err
	}
	row, err := s.client.ChatTriggerBinding.Query().
		Where(chattriggerbinding.ConversationIDEQ(cid)).
		Only(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	return entChatTriggerBindingToStore(row), nil
}

func (s *TriggerStore) ListChatTriggerBindings(ctx context.Context, projectID string) ([]store.ChatTriggerBinding, error) {
	pid, err := parseGetID(projectID)
	if err != nil {
		return nil, err
	}
	rows, err := s.client.ChatTriggerBinding.Query().
		Where(chattriggerbinding.ProjectIDEQ(pid)).
		Order(ent.Asc(chattriggerbinding.FieldCreatedAt), ent.Asc(chattriggerbinding.FieldID)).
		All(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	out := make([]store.ChatTriggerBinding, 0, len(rows))
	for _, r := range rows {
		out = append(out, *entChatTriggerBindingToStore(r))
	}
	return out, nil
}

func (s *TriggerStore) DeleteChatTriggerBinding(ctx context.Context, projectID, idOrConversationID string) error {
	pid, err := parseGetID(projectID)
	if err != nil {
		return err
	}
	targetID, err := parseGetID(idOrConversationID)
	if err != nil {
		return err
	}
	n, err := s.client.ChatTriggerBinding.Delete().
		Where(
			chattriggerbinding.ProjectIDEQ(pid),
			chattriggerbinding.Or(
				chattriggerbinding.IDEQ(targetID),
				chattriggerbinding.ConversationIDEQ(targetID),
			),
		).
		Exec(ctx)
	if err != nil {
		return mapError(err)
	}
	if n == 0 {
		return store.ErrNotFound
	}
	return nil
}

// DeleteChatTriggerDataForConversation idempotently deletes the conversation's
// chat_trigger_bindings, chat trigger_events (carrying facts snapshots), and
// trigger_fires in its own ent transaction (R4-1 [D4] + triggers-arch H2 ruling).
func (s *TriggerStore) DeleteChatTriggerDataForConversation(ctx context.Context, conversationID string) (bindings, events, fires int, err error) {
	cid, parseErr := parseGetID(conversationID)
	if parseErr != nil {
		if parseErr == store.ErrNotFound {
			return 0, 0, 0, nil
		}
		return 0, 0, 0, parseErr
	}
	err = runInEntTx(ctx, s.client, s.inTx, func(c *ent.Client) error {
		var txErr error
		bindings, events, fires, txErr = deleteChatTriggerDataForConversation(ctx, c, cid)
		return txErr
	})
	if err != nil {
		return 0, 0, 0, mapError(err)
	}
	return bindings, events, fires, nil
}

// ListOrphanChatTriggerBindingConversationIDs returns distinct conversation IDs
// referenced by chat_trigger_bindings whose conversation is missing or soft-deleted.
func (s *TriggerStore) ListOrphanChatTriggerBindingConversationIDs(ctx context.Context) ([]string, error) {
	bindings, err := s.client.ChatTriggerBinding.Query().All(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	if len(bindings) == 0 {
		return nil, nil
	}
	seen := make(map[uuid.UUID]struct{}, len(bindings))
	convIDs := make([]uuid.UUID, 0, len(bindings))
	for _, b := range bindings {
		if _, ok := seen[b.ConversationID]; !ok {
			seen[b.ConversationID] = struct{}{}
			convIDs = append(convIDs, b.ConversationID)
		}
	}
	liveIDs, err := s.client.Conversation.Query().
		Where(
			conversation.IDIn(convIDs...),
			conversation.DeletedAtIsNil(),
		).
		IDs(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	liveSet := make(map[uuid.UUID]struct{}, len(liveIDs))
	for _, id := range liveIDs {
		liveSet[id] = struct{}{}
	}
	var orphans []string
	for _, id := range convIDs {
		if _, ok := liveSet[id]; !ok {
			orphans = append(orphans, id.String())
		}
	}
	return orphans, nil
}

// deleteChatTriggerDataForConversation removes the conversation's chat trigger
// binding, its chat trigger_events rows (carrying facts snapshots), and all
// trigger_fires rows referencing those event_ids in the caller's transaction
// (R4-1 [D4] + triggers-arch GO #4: no orphan fires).
func deleteChatTriggerDataForConversation(ctx context.Context, c *ent.Client, convID uuid.UUID) (bindings, events, fires int, err error) {
	bindings, err = c.ChatTriggerBinding.Delete().
		Where(chattriggerbinding.ConversationIDEQ(convID)).
		Exec(ctx)
	if err != nil {
		return 0, 0, 0, err
	}
	eventIDs, err := c.TriggerEvent.Query().
		Where(
			triggerevent.SourceKindEQ(store.TriggerSourceKindChat),
			triggerevent.SourceIDEQ(convID.String()),
		).
		IDs(ctx)
	if err != nil {
		return 0, 0, 0, err
	}
	if len(eventIDs) > 0 {
		fires, err = c.TriggerFire.Delete().
			Where(triggerfire.EventIDIn(eventIDs...)).
			Exec(ctx)
		if err != nil {
			return 0, 0, 0, err
		}
		events, err = c.TriggerEvent.Delete().
			Where(triggerevent.IDIn(eventIDs...)).
			Exec(ctx)
		if err != nil {
			return 0, 0, 0, err
		}
	}
	return bindings, events, fires, nil
}

// deleteProjectChatTriggerData removes chat trigger bindings, direct opt-ins,
// chat trigger_events (carrying facts snapshots), and their trigger_fires for
// a deleted project inside CompositeStore.DeleteProject (R4-1 [D4], R-P3-5).
func deleteProjectChatTriggerData(ctx context.Context, c *ent.Client, projectID uuid.UUID) error {
	if _, err := c.ChatTriggerBinding.Delete().
		Where(chattriggerbinding.ProjectIDEQ(projectID)).
		Exec(ctx); err != nil {
		return err
	}
	if _, err := c.ChatTriggerDirectOptIn.Delete().
		Where(chattriggerdirectoptin.ProjectIDEQ(projectID)).
		Exec(ctx); err != nil {
		return err
	}
	eventIDs, err := c.TriggerEvent.Query().
		Where(
			triggerevent.ProjectIDEQ(projectID),
			triggerevent.SourceKindEQ(store.TriggerSourceKindChat),
		).
		IDs(ctx)
	if err != nil {
		return err
	}
	if len(eventIDs) > 0 {
		if _, err := c.TriggerFire.Delete().
			Where(triggerfire.EventIDIn(eventIDs...)).
			Exec(ctx); err != nil {
			return err
		}
		if _, err := c.TriggerEvent.Delete().
			Where(triggerevent.IDIn(eventIDs...)).
			Exec(ctx); err != nil {
			return err
		}
	}
	return nil
}

func entChatTriggerDirectOptInToStore(e *ent.ChatTriggerDirectOptIn) *store.ChatTriggerDirectOptIn {
	return &store.ChatTriggerDirectOptIn{
		ID:        e.ID.String(),
		ProjectID: e.ProjectID.String(),
		EnabledBy: e.EnabledBy,
		CreatedAt: e.CreatedAt,
	}
}

func (s *TriggerStore) CreateChatTriggerDirectOptIn(ctx context.Context, optIn *store.ChatTriggerDirectOptIn) error {
	if optIn == nil || optIn.ProjectID == "" || strings.TrimSpace(optIn.EnabledBy) == "" {
		return store.ErrInvalidInput
	}
	pid, err := parseUUID(optIn.ProjectID)
	if err != nil {
		return err
	}
	uid := uuid.New()
	if optIn.ID != "" {
		uid, err = parseUUID(optIn.ID)
		if err != nil {
			return err
		}
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	if !optIn.CreatedAt.IsZero() {
		now = optIn.CreatedAt.UTC().Truncate(time.Microsecond)
	}
	created, err := s.client.ChatTriggerDirectOptIn.Create().
		SetID(uid).
		SetProjectID(pid).
		SetEnabledBy(strings.TrimSpace(optIn.EnabledBy)).
		SetCreatedAt(now).
		Save(ctx)
	if err != nil {
		return mapError(err)
	}
	*optIn = *entChatTriggerDirectOptInToStore(created)
	return nil
}

func (s *TriggerStore) GetChatTriggerDirectOptIn(ctx context.Context, projectID string) (*store.ChatTriggerDirectOptIn, error) {
	pid, err := parseGetID(projectID)
	if err != nil {
		return nil, err
	}
	row, err := s.client.ChatTriggerDirectOptIn.Query().
		Where(chattriggerdirectoptin.ProjectIDEQ(pid)).
		Only(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	return entChatTriggerDirectOptInToStore(row), nil
}

// DeleteChatTriggerDirectDataForProject idempotently deletes the project's
// chat_trigger_direct_opt_ins row and all direct-conversation chat
// trigger_events (including soft-deleted conversations) and their trigger_fires
// in a single ent transaction, leaving bound group conversations' bindings,
// events, and fires untouched (ptone/scion#12066, R-P3-5).
func (s *TriggerStore) DeleteChatTriggerDirectDataForProject(ctx context.Context, projectID string) (optIns, events, fires int, payloadRefs []string, err error) {
	pid, parseErr := parseGetID(projectID)
	if parseErr != nil {
		if parseErr == store.ErrNotFound {
			return 0, 0, 0, nil, nil
		}
		return 0, 0, 0, nil, parseErr
	}
	err = runInEntTx(ctx, s.client, s.inTx, func(c *ent.Client) error {
		var txErr error
		optIns, events, fires, payloadRefs, txErr = deleteChatTriggerDirectDataForProject(ctx, c, pid)
		return txErr
	})
	if err != nil {
		return 0, 0, 0, nil, mapError(err)
	}
	return optIns, events, fires, payloadRefs, nil
}

func deleteChatTriggerDirectDataForProject(ctx context.Context, c *ent.Client, projectID uuid.UUID) (optIns, events, fires int, payloadRefs []string, err error) {
	optIns, err = c.ChatTriggerDirectOptIn.Delete().
		Where(chattriggerdirectoptin.ProjectIDEQ(projectID)).
		Exec(ctx)
	if err != nil {
		return 0, 0, 0, nil, err
	}

	chatEvents, err := c.TriggerEvent.Query().
		Where(
			triggerevent.ProjectIDEQ(projectID),
			triggerevent.SourceKindEQ(store.TriggerSourceKindChat),
		).
		Select(
			triggerevent.FieldID,
			triggerevent.FieldSourceID,
			triggerevent.FieldAttributes,
			triggerevent.FieldPayloadRef,
		).
		All(ctx)
	if err != nil {
		return 0, 0, 0, nil, err
	}
	if len(chatEvents) == 0 {
		return optIns, 0, 0, nil, nil
	}

	directEventIDs := make([]uuid.UUID, 0, len(chatEvents))
	seenRef := make(map[string]struct{})
	addDirectEvent := func(ev *ent.TriggerEvent) {
		directEventIDs = append(directEventIDs, ev.ID)
		if ref := strings.TrimSpace(ev.PayloadRef); ref != "" {
			if _, ok := seenRef[ref]; !ok {
				seenRef[ref] = struct{}{}
				payloadRefs = append(payloadRefs, ref)
			}
		}
	}

	candidateByConv := make(map[uuid.UUID][]*ent.TriggerEvent)
	var candidateConvIDs []uuid.UUID
	for _, ev := range chatEvents {
		isDirect := false
		if strings.TrimSpace(ev.Attributes) != "" {
			var attrs map[string]string
			if jsonErr := json.Unmarshal([]byte(ev.Attributes), &attrs); jsonErr == nil {
				if strings.EqualFold(strings.TrimSpace(attrs["conversation_kind"]), "direct") {
					isDirect = true
				}
			}
		}
		if isDirect {
			addDirectEvent(ev)
			continue
		}
		if cid, parseErr := uuid.Parse(strings.TrimSpace(ev.SourceID)); parseErr == nil {
			if _, exists := candidateByConv[cid]; !exists {
				candidateConvIDs = append(candidateConvIDs, cid)
			}
			candidateByConv[cid] = append(candidateByConv[cid], ev)
		}
	}

	// Backstop check: join on conversation kind (including soft-deleted conversations)
	// in case any direct-conversation event row lacked the conversation_kind attribute.
	if len(candidateConvIDs) > 0 {
		directConvIDs, convErr := c.Conversation.Query().
			Where(
				conversation.IDIn(candidateConvIDs...),
				conversation.KindIn("direct", "dm"),
			).
			IDs(ctx)
		if convErr != nil {
			return 0, 0, 0, nil, convErr
		}
		for _, cid := range directConvIDs {
			for _, ev := range candidateByConv[cid] {
				addDirectEvent(ev)
			}
		}
	}

	if len(directEventIDs) > 0 {
		fires, err = c.TriggerFire.Delete().
			Where(triggerfire.EventIDIn(directEventIDs...)).
			Exec(ctx)
		if err != nil {
			return 0, 0, 0, nil, err
		}
		events, err = c.TriggerEvent.Delete().
			Where(triggerevent.IDIn(directEventIDs...)).
			Exec(ctx)
		if err != nil {
			return 0, 0, 0, nil, err
		}
	}
	return optIns, events, fires, payloadRefs, nil
}

// ListOrphanChatTriggerDirectOptInProjectIDs returns distinct project IDs
// referenced by chat_trigger_direct_opt_ins whose project no longer exists.
func (s *TriggerStore) ListOrphanChatTriggerDirectOptInProjectIDs(ctx context.Context) ([]string, error) {
	rows, err := s.client.ChatTriggerDirectOptIn.Query().All(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	if len(rows) == 0 {
		return nil, nil
	}
	seen := make(map[uuid.UUID]struct{}, len(rows))
	projIDs := make([]uuid.UUID, 0, len(rows))
	for _, r := range rows {
		if _, ok := seen[r.ProjectID]; !ok {
			seen[r.ProjectID] = struct{}{}
			projIDs = append(projIDs, r.ProjectID)
		}
	}
	liveIDs, err := s.client.Project.Query().
		Where(project.IDIn(projIDs...)).
		IDs(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	liveSet := make(map[uuid.UUID]struct{}, len(liveIDs))
	for _, id := range liveIDs {
		liveSet[id] = struct{}{}
	}
	var orphans []string
	for _, id := range projIDs {
		if _, ok := liveSet[id]; !ok {
			orphans = append(orphans, id.String())
		}
	}
	return orphans, nil
}
