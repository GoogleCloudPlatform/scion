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
	"fmt"
	"maps"
	"time"

	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/delegatependingreply"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/message"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/personaldelegate"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// PersonalDelegateStore implements store.PersonalDelegateStore using Ent.
type PersonalDelegateStore struct {
	client *ent.Client
}

// NewPersonalDelegateStore constructs a new PersonalDelegateStore.
func NewPersonalDelegateStore(client *ent.Client) *PersonalDelegateStore {
	return &PersonalDelegateStore{client: client}
}

func entPersonalDelegateToStore(e *ent.PersonalDelegate) *store.PersonalDelegate {
	if e == nil {
		return nil
	}
	var cfg map[string]string
	if len(e.Config) > 0 {
		cfg = maps.Clone(e.Config)
	}
	return &store.PersonalDelegate{
		ID:          e.ID.String(),
		OwnerUserID: e.OwnerUserID.String(),
		Kind:        string(e.Kind),
		DisplayName: e.DisplayName,
		Config:      cfg,
		CreatedAt:   e.CreatedAt,
		UpdatedAt:   e.UpdatedAt,
	}
}

func entDelegateReplyToStore(e *ent.DelegatePendingReply) store.DelegatePendingReply {
	out := store.DelegatePendingReply{
		ID:              e.ID.String(),
		DelegateID:      e.DelegateID.String(),
		OwnerUserID:     e.OwnerUserID.String(),
		ConversationID:  e.ConversationID.String(),
		MessageID:       e.MessageID.String(),
		SenderAgentID:   e.SenderAgentID.String(),
		SenderAgentSlug: e.SenderAgentSlug,
		State:           string(e.State),
		CreatedAt:       e.CreatedAt,
		PresentedAt:     e.PresentedAt,
		AcknowledgedAt:  e.AcknowledgedAt,
	}
	if e.ProjectID != nil {
		out.ProjectID = e.ProjectID.String()
	}
	return out
}

// GetOrCreatePersonalDelegate returns the one stable personal delegate owned by
// ownerUserID, creating it idempotently if absent.
func (s *PersonalDelegateStore) GetOrCreatePersonalDelegate(ctx context.Context, ownerUserID string) (*store.PersonalDelegate, error) {
	ownerUID, err := parseUUID(ownerUserID)
	if err != nil {
		return nil, err
	}

	existing, err := s.client.PersonalDelegate.Query().
		Where(personaldelegate.OwnerUserIDEQ(ownerUID)).
		Only(ctx)
	if err == nil {
		return entPersonalDelegateToStore(existing), nil
	}
	if !ent.IsNotFound(err) {
		return nil, mapError(err)
	}

	now := time.Now().UTC().Truncate(time.Microsecond)
	created, err := s.client.PersonalDelegate.Create().
		SetOwnerUserID(ownerUID).
		SetKind(personaldelegate.KindLiveAgent).
		SetDisplayName("Live Agent").
		SetCreatedAt(now).
		SetUpdatedAt(now).
		Save(ctx)
	if err != nil {
		if ent.IsConstraintError(err) {
			// Concurrent creation race: read back the winning row.
			winner, getErr := s.client.PersonalDelegate.Query().
				Where(personaldelegate.OwnerUserIDEQ(ownerUID)).
				Only(ctx)
			if getErr == nil {
				return entPersonalDelegateToStore(winner), nil
			}
		}
		return nil, mapError(err)
	}
	return entPersonalDelegateToStore(created), nil
}

// GetPersonalDelegate returns the personal delegate with the given ID, or
// store.ErrNotFound if absent.
func (s *PersonalDelegateStore) GetPersonalDelegate(ctx context.Context, delegateID string) (*store.PersonalDelegate, error) {
	uid, err := parseUUID(delegateID)
	if err != nil {
		return nil, err
	}
	e, err := s.client.PersonalDelegate.Get(ctx, uid)
	if err != nil {
		return nil, mapError(err)
	}
	return entPersonalDelegateToStore(e), nil
}

// GetPersonalDelegateByOwner returns the personal delegate owned by
// ownerUserID, or store.ErrNotFound if absent.
func (s *PersonalDelegateStore) GetPersonalDelegateByOwner(ctx context.Context, ownerUserID string) (*store.PersonalDelegate, error) {
	ownerUID, err := parseUUID(ownerUserID)
	if err != nil {
		return nil, err
	}
	e, err := s.client.PersonalDelegate.Query().
		Where(personaldelegate.OwnerUserIDEQ(ownerUID)).
		Only(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	return entPersonalDelegateToStore(e), nil
}

// DeletePersonalDelegateByOwner deletes the personal delegate owned by
// ownerUserID (idempotent when absent).
func (s *PersonalDelegateStore) DeletePersonalDelegateByOwner(ctx context.Context, ownerUserID string) error {
	ownerUID, err := parseUUID(ownerUserID)
	if err != nil {
		return err
	}
	_, err = s.client.PersonalDelegate.Delete().
		Where(personaldelegate.OwnerUserIDEQ(ownerUID)).
		Exec(ctx)
	if err != nil {
		return mapError(err)
	}
	return nil
}

// EnqueueDelegateReply durably persists a pending reply for a delegate while
// enforcing maxPending active (pending or presented) replies per delegate.
func (s *PersonalDelegateStore) EnqueueDelegateReply(ctx context.Context, reply *store.DelegatePendingReply, maxPending int) error {
	if reply == nil {
		return fmt.Errorf("reply is required: %w", store.ErrInvalidInput)
	}
	delegateUID, err := parseUUID(reply.DelegateID)
	if err != nil {
		return err
	}
	ownerUID, err := parseUUID(reply.OwnerUserID)
	if err != nil {
		return err
	}
	convUID, err := parseUUID(reply.ConversationID)
	if err != nil {
		return err
	}
	msgUID, err := parseUUID(reply.MessageID)
	if err != nil {
		return err
	}
	agentUID, err := parseUUID(reply.SenderAgentID)
	if err != nil {
		return err
	}

	if maxPending > 0 {
		activeCount, err := s.client.DelegatePendingReply.Query().
			Where(
				delegatependingreply.DelegateIDEQ(delegateUID),
				delegatependingreply.StateIn(
					delegatependingreply.StatePending,
					delegatependingreply.StatePresented,
				),
			).
			Count(ctx)
		if err != nil {
			return mapError(err)
		}
		if activeCount >= maxPending {
			return store.ErrDelegateReplyQueueFull
		}
	}

	now := reply.CreatedAt
	if now.IsZero() {
		now = time.Now().UTC().Truncate(time.Microsecond)
	} else {
		now = now.UTC().Truncate(time.Microsecond)
	}

	create := s.client.DelegatePendingReply.Create().
		SetDelegateID(delegateUID).
		SetOwnerUserID(ownerUID).
		SetConversationID(convUID).
		SetMessageID(msgUID).
		SetSenderAgentID(agentUID).
		SetSenderAgentSlug(reply.SenderAgentSlug).
		SetState(delegatependingreply.StatePending).
		SetCreatedAt(now)

	if reply.ID != "" {
		uid, err := parseUUID(reply.ID)
		if err != nil {
			return err
		}
		create.SetID(uid)
	}
	if reply.ProjectID != "" {
		projUID, err := parseUUID(reply.ProjectID)
		if err != nil {
			return err
		}
		create.SetProjectID(projUID)
	}

	created, err := create.Save(ctx)
	if err != nil {
		return mapError(err)
	}
	reply.ID = created.ID.String()
	reply.State = string(created.State)
	reply.CreatedAt = created.CreatedAt
	return nil
}

// ListDelegatePendingReplies returns active (pending or presented) replies for
// delegateID in arrival order (created_at ASC).
func (s *PersonalDelegateStore) ListDelegatePendingReplies(ctx context.Context, delegateID string, limit int) ([]store.DelegatePendingReply, error) {
	delegateUID, err := parseUUID(delegateID)
	if err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = store.DefaultMaxDelegatePendingReplies
	}
	entities, err := s.client.DelegatePendingReply.Query().
		Where(
			delegatependingreply.DelegateIDEQ(delegateUID),
			delegatependingreply.StateIn(
				delegatependingreply.StatePending,
				delegatependingreply.StatePresented,
			),
		).
		Order(ent.Asc(delegatependingreply.FieldCreatedAt), ent.Asc(delegatependingreply.FieldID)).
		Limit(limit).
		All(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	out := make([]store.DelegatePendingReply, 0, len(entities))
	for _, e := range entities {
		out = append(out, entDelegateReplyToStore(e))
	}
	return out, nil
}

// GetDelegatePendingReply returns a single delegate reply by ID, or
// store.ErrNotFound if absent.
func (s *PersonalDelegateStore) GetDelegatePendingReply(ctx context.Context, replyID string) (*store.DelegatePendingReply, error) {
	uid, err := parseUUID(replyID)
	if err != nil {
		return nil, err
	}
	e, err := s.client.DelegatePendingReply.Get(ctx, uid)
	if err != nil {
		return nil, mapError(err)
	}
	out := entDelegateReplyToStore(e)
	return &out, nil
}

// MarkDelegateReplyPresented transitions a pending reply to presented.
func (s *PersonalDelegateStore) MarkDelegateReplyPresented(ctx context.Context, replyID string, at time.Time) error {
	uid, err := parseUUID(replyID)
	if err != nil {
		return err
	}
	e, err := s.client.DelegatePendingReply.Get(ctx, uid)
	if err != nil {
		return mapError(err)
	}
	if e.State == delegatependingreply.StatePresented {
		return nil
	}
	if e.State != delegatependingreply.StatePending {
		return store.ErrNotFound
	}
	if at.IsZero() {
		at = time.Now().UTC()
	}
	at = at.UTC().Truncate(time.Microsecond)
	_, err = s.client.DelegatePendingReply.UpdateOneID(uid).
		SetState(delegatependingreply.StatePresented).
		SetPresentedAt(at).
		Save(ctx)
	return mapError(err)
}

// AckDelegateReply transitions a pending or presented reply to acknowledged.
func (s *PersonalDelegateStore) AckDelegateReply(ctx context.Context, replyID string, at time.Time) error {
	uid, err := parseUUID(replyID)
	if err != nil {
		return err
	}
	e, err := s.client.DelegatePendingReply.Get(ctx, uid)
	if err != nil {
		return mapError(err)
	}
	if e.State == delegatependingreply.StateAcknowledged {
		return nil
	}
	if e.State == delegatependingreply.StateRevoked {
		return store.ErrNotFound
	}
	if at.IsZero() {
		at = time.Now().UTC()
	}
	at = at.UTC().Truncate(time.Microsecond)
	upd := s.client.DelegatePendingReply.UpdateOneID(uid).
		SetState(delegatependingreply.StateAcknowledged).
		SetAcknowledgedAt(at)
	if e.PresentedAt == nil {
		upd.SetPresentedAt(at)
	}
	_, err = upd.Save(ctx)
	return mapError(err)
}

// PurgeDelegateRepliesByOwner deletes all replies owned by ownerUserID.
func (s *PersonalDelegateStore) PurgeDelegateRepliesByOwner(ctx context.Context, ownerUserID string) (int, error) {
	ownerUID, err := parseUUID(ownerUserID)
	if err != nil {
		return 0, err
	}
	n, err := s.client.DelegatePendingReply.Delete().
		Where(delegatependingreply.OwnerUserIDEQ(ownerUID)).
		Exec(ctx)
	if err != nil {
		return 0, mapError(err)
	}
	return n, nil
}

// ConversationHasDelegateMessage reports whether conversationID contains at
// least one persisted message sent by delegate:<delegateID>.
func (s *PersonalDelegateStore) ConversationHasDelegateMessage(ctx context.Context, conversationID, delegateID string) (bool, error) {
	convUID, err := parseUUID(conversationID)
	if err != nil {
		return false, err
	}
	if _, err := uuid.Parse(delegateID); err != nil {
		return false, fmt.Errorf("invalid delegate ID: %w", store.ErrInvalidInput)
	}
	exists, err := s.client.Message.Query().
		Where(
			message.ConversationIDEQ(convUID),
			message.SenderIDEQ(delegateID),
			message.SenderEQ("delegate:"+delegateID),
		).
		Exist(ctx)
	if err != nil {
		return false, mapError(err)
	}
	return exists, nil
}
