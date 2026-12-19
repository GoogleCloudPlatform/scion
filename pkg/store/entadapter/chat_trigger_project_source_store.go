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
	"github.com/GoogleCloudPlatform/scion/pkg/ent/chattriggerprojectsource"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/conversation"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/triggerevent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/triggerfire"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
)

var _ store.ChatTriggerProjectSourceStore = (*TriggerStore)(nil)
var _ store.ChatTriggerProjectSourceStore = (*CompositeStore)(nil)

func entChatTriggerProjectSourceToStore(e *ent.ChatTriggerProjectSource) *store.ChatTriggerProjectSource {
	return &store.ChatTriggerProjectSource{
		ID:            e.ID.String(),
		ProjectID:     e.ProjectID.String(),
		GroupEnabled:  e.GroupEnabled,
		DirectEnabled: e.DirectEnabled,
		UpdatedBy:     e.UpdatedBy,
		UpdatedAt:     e.UpdatedAt,
	}
}

func (s *TriggerStore) GetChatTriggerProjectSource(ctx context.Context, projectID string) (*store.ChatTriggerProjectSource, error) {
	pid, err := parseGetID(projectID)
	if err != nil {
		return nil, err
	}
	row, err := s.client.ChatTriggerProjectSource.Query().
		Where(chattriggerprojectsource.ProjectIDEQ(pid)).
		Only(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	return entChatTriggerProjectSourceToStore(row), nil
}

func (s *TriggerStore) UpsertChatTriggerProjectSource(ctx context.Context, src *store.ChatTriggerProjectSource) error {
	if src == nil || src.ProjectID == "" || strings.TrimSpace(src.UpdatedBy) == "" {
		return store.ErrInvalidInput
	}
	pid, err := parseUUID(src.ProjectID)
	if err != nil {
		return err
	}
	uid := uuid.New()
	if src.ID != "" {
		uid, err = parseUUID(src.ID)
		if err != nil {
			return err
		}
	}
	updatedBy := strings.TrimSpace(src.UpdatedBy)
	now := time.Now().UTC().Truncate(time.Microsecond)
	if !src.UpdatedAt.IsZero() {
		now = src.UpdatedAt.UTC().Truncate(time.Microsecond)
	}

	var saved *ent.ChatTriggerProjectSource
	err = runInEntTx(ctx, s.client, s.inTx, func(c *ent.Client) error {
		existing, qErr := c.ChatTriggerProjectSource.Query().
			Where(chattriggerprojectsource.ProjectIDEQ(pid)).
			Only(ctx)
		if qErr != nil {
			if !ent.IsNotFound(qErr) {
				return qErr
			}
			created, cErr := c.ChatTriggerProjectSource.Create().
				SetID(uid).
				SetProjectID(pid).
				SetGroupEnabled(src.GroupEnabled).
				SetDirectEnabled(src.DirectEnabled).
				SetUpdatedBy(updatedBy).
				SetUpdatedAt(now).
				Save(ctx)
			if cErr != nil {
				return cErr
			}
			saved = created
			return nil
		}
		updated, uErr := existing.Update().
			SetGroupEnabled(src.GroupEnabled).
			SetDirectEnabled(src.DirectEnabled).
			SetUpdatedBy(updatedBy).
			SetUpdatedAt(now).
			Save(ctx)
		if uErr != nil {
			return uErr
		}
		saved = updated
		return nil
	})
	if err != nil {
		return mapError(err)
	}
	*src = *entChatTriggerProjectSourceToStore(saved)
	return nil
}

func (s *TriggerStore) DeleteChatTriggerProjectSource(ctx context.Context, projectID string) error {
	pid, err := parseGetID(projectID)
	if err != nil {
		if err == store.ErrNotFound {
			return nil
		}
		return err
	}
	if _, err := s.client.ChatTriggerProjectSource.Delete().
		Where(chattriggerprojectsource.ProjectIDEQ(pid)).
		Exec(ctx); err != nil {
		return mapError(err)
	}
	return nil
}

// DeleteChatTriggerDataForConversation idempotently deletes the conversation's
// chat trigger_events (carrying facts snapshots) and trigger_fires in its own
// ent transaction (R4-1 [D4] + triggers-arch H2 ruling).
func (s *TriggerStore) DeleteChatTriggerDataForConversation(ctx context.Context, conversationID string) (events, fires int, err error) {
	cid, parseErr := parseGetID(conversationID)
	if parseErr != nil {
		if parseErr == store.ErrNotFound {
			return 0, 0, nil
		}
		return 0, 0, parseErr
	}
	err = runInEntTx(ctx, s.client, s.inTx, func(c *ent.Client) error {
		var txErr error
		events, fires, txErr = deleteChatTriggerDataForConversation(ctx, c, cid)
		return txErr
	})
	if err != nil {
		return 0, 0, mapError(err)
	}
	return events, fires, nil
}

// deleteChatTriggerDataForConversation removes the conversation's chat
// trigger_events rows (carrying facts snapshots) and all trigger_fires rows
// referencing those event_ids in the caller's transaction
// (R4-1 [D4] + triggers-arch GO #4: no orphan fires).
func deleteChatTriggerDataForConversation(ctx context.Context, c *ent.Client, convID uuid.UUID) (events, fires int, err error) {
	eventIDs, err := c.TriggerEvent.Query().
		Where(
			triggerevent.SourceKindEQ(store.TriggerSourceKindChat),
			triggerevent.SourceIDEQ(convID.String()),
		).
		IDs(ctx)
	if err != nil {
		return 0, 0, err
	}
	if len(eventIDs) > 0 {
		fires, err = c.TriggerFire.Delete().
			Where(triggerfire.EventIDIn(eventIDs...)).
			Exec(ctx)
		if err != nil {
			return 0, 0, err
		}
		events, err = c.TriggerEvent.Delete().
			Where(triggerevent.IDIn(eventIDs...)).
			Exec(ctx)
		if err != nil {
			return 0, 0, err
		}
	}
	return events, fires, nil
}

// DeleteChatTriggerDirectDataForProject idempotently deletes all
// direct-conversation chat trigger_events (including soft-deleted
// conversations) and their trigger_fires for projectID in a single ent
// transaction, leaving group conversations' events/fires and the project source
// row untouched (ptone/scion#12066 Rev 4 Addendum A, R-P3-5).
func (s *TriggerStore) DeleteChatTriggerDirectDataForProject(ctx context.Context, projectID string) (events, fires int, payloadRefs []string, err error) {
	pid, parseErr := parseGetID(projectID)
	if parseErr != nil {
		if parseErr == store.ErrNotFound {
			return 0, 0, nil, nil
		}
		return 0, 0, nil, parseErr
	}
	err = runInEntTx(ctx, s.client, s.inTx, func(c *ent.Client) error {
		var txErr error
		events, fires, payloadRefs, txErr = deleteChatTriggerDirectDataForProject(ctx, c, pid)
		return txErr
	})
	if err != nil {
		return 0, 0, nil, mapError(err)
	}
	return events, fires, payloadRefs, nil
}

func deleteChatTriggerDirectDataForProject(ctx context.Context, c *ent.Client, projectID uuid.UUID) (events, fires int, payloadRefs []string, err error) {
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
		return 0, 0, nil, err
	}
	if len(chatEvents) == 0 {
		return 0, 0, nil, nil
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
			return 0, 0, nil, convErr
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
			return 0, 0, nil, err
		}
		events, err = c.TriggerEvent.Delete().
			Where(triggerevent.IDIn(directEventIDs...)).
			Exec(ctx)
		if err != nil {
			return 0, 0, nil, err
		}
	}
	return events, fires, payloadRefs, nil
}

// DeleteChatTriggerDataForProject idempotently deletes the project's
// chat_trigger_project_sources row and all chat trigger_events (both group and
// direct) and their trigger_fires in a single transaction, returning any
// non-empty overflow payload_ref paths for post-commit object cleanup
// (ptone/scion#12066 Rev 4 §1).
func (s *TriggerStore) DeleteChatTriggerDataForProject(ctx context.Context, projectID string) (sources, events, fires int, payloadRefs []string, err error) {
	pid, parseErr := parseGetID(projectID)
	if parseErr != nil {
		if parseErr == store.ErrNotFound {
			return 0, 0, 0, nil, nil
		}
		return 0, 0, 0, nil, parseErr
	}
	err = runInEntTx(ctx, s.client, s.inTx, func(c *ent.Client) error {
		var txErr error
		sources, events, fires, payloadRefs, txErr = deleteChatTriggerDataForProject(ctx, c, pid)
		return txErr
	})
	if err != nil {
		return 0, 0, 0, nil, mapError(err)
	}
	return sources, events, fires, payloadRefs, nil
}

func deleteChatTriggerDataForProject(ctx context.Context, c *ent.Client, projectID uuid.UUID) (sources, events, fires int, payloadRefs []string, err error) {
	sources, err = c.ChatTriggerProjectSource.Delete().
		Where(chattriggerprojectsource.ProjectIDEQ(projectID)).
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
			triggerevent.FieldPayloadRef,
		).
		All(ctx)
	if err != nil {
		return 0, 0, 0, nil, err
	}
	if len(chatEvents) > 0 {
		eventIDs := make([]uuid.UUID, 0, len(chatEvents))
		seenRef := make(map[string]struct{})
		for _, ev := range chatEvents {
			eventIDs = append(eventIDs, ev.ID)
			if ref := strings.TrimSpace(ev.PayloadRef); ref != "" {
				if _, ok := seenRef[ref]; !ok {
					seenRef[ref] = struct{}{}
					payloadRefs = append(payloadRefs, ref)
				}
			}
		}
		fires, err = c.TriggerFire.Delete().
			Where(triggerfire.EventIDIn(eventIDs...)).
			Exec(ctx)
		if err != nil {
			return 0, 0, 0, nil, err
		}
		events, err = c.TriggerEvent.Delete().
			Where(triggerevent.IDIn(eventIDs...)).
			Exec(ctx)
		if err != nil {
			return 0, 0, 0, nil, err
		}
	}
	return sources, events, fires, payloadRefs, nil
}

// deleteProjectChatTriggerData removes the chat_trigger_project_sources row,
// chat trigger_events (carrying facts snapshots), and their trigger_fires for
// a deleted project inside CompositeStore.DeleteProject (R4-1 [D4], Rev 4 §1).
func deleteProjectChatTriggerData(ctx context.Context, c *ent.Client, projectID uuid.UUID) error {
	_, _, _, _, err := deleteChatTriggerDataForProject(ctx, c, projectID)
	return err
}
