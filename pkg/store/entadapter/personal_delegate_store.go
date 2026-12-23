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
	"errors"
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
		RecappedAt:      e.RecappedAt,
	}
	if e.AckReason != nil {
		out.AckReason = *e.AckReason
	}
	if e.RecapOutcome != nil {
		out.RecapOutcome = *e.RecapOutcome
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
// transactionally sweeping expired/settled rows and enforcing maxPending active
// (pending or presented) replies per delegate.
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

	var (
		txClient *ent.Client
		tx       *ent.Tx
		ownTx    bool
	)
	tx, txErr := s.client.Tx(ctx)
	if errors.Is(txErr, ent.ErrTxStarted) {
		txClient = s.client
	} else if txErr != nil {
		return mapError(txErr)
	} else {
		txClient = tx.Client()
		ownTx = true
		defer func() { _ = tx.Rollback() }()
	}

	now := reply.CreatedAt
	if now.IsZero() {
		now = time.Now().UTC().Truncate(time.Microsecond)
	} else {
		now = now.UTC().Truncate(time.Microsecond)
	}

	// Expire stale pending replies and prune old settled rows before checking
	// queue depth so stale or inaccessible rows cannot permanently wedge the
	// delegate's queue.
	if _, _, sweepErr := sweepDelegateRepliesWithClient(ctx, txClient, &delegateUID, now, store.DefaultDelegatePendingReplyTTL, store.DefaultDelegateSettledReplyRetention); sweepErr != nil {
		return mapError(sweepErr)
	}

	if maxPending > 0 {
		activeCount, err := txClient.DelegatePendingReply.Query().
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

	create := txClient.DelegatePendingReply.Create().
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
	if ownTx {
		if err := tx.Commit(); err != nil {
			return mapError(err)
		}
	}
	reply.ID = created.ID.String()
	reply.State = string(created.State)
	reply.CreatedAt = created.CreatedAt
	return nil
}

// SweepDelegateReplies expires active (pending or presented) replies older than
// pendingTTL to state "revoked" and deletes settled (acknowledged or revoked)
// replies older than settledRetention.
func (s *PersonalDelegateStore) SweepDelegateReplies(ctx context.Context, delegateID string, now time.Time, pendingTTL, settledRetention time.Duration) (int, int, error) {
	var delegateUID *uuid.UUID
	if delegateID != "" {
		uid, err := parseUUID(delegateID)
		if err != nil {
			return 0, 0, err
		}
		delegateUID = &uid
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	expired, pruned, err := sweepDelegateRepliesWithClient(ctx, s.client, delegateUID, now.UTC().Truncate(time.Microsecond), pendingTTL, settledRetention)
	if err != nil {
		return 0, 0, mapError(err)
	}
	return expired, pruned, nil
}

func sweepDelegateRepliesWithClient(ctx context.Context, client *ent.Client, delegateUID *uuid.UUID, now time.Time, pendingTTL, settledRetention time.Duration) (int, int, error) {
	var expired, pruned int
	if pendingTTL > 0 {
		expireCutoff := now.Add(-pendingTTL)
		upd := client.DelegatePendingReply.Update().
			Where(
				delegatependingreply.StateIn(
					delegatependingreply.StatePending,
					delegatependingreply.StatePresented,
				),
				delegatependingreply.CreatedAtLT(expireCutoff),
			).
			SetState(delegatependingreply.StateRevoked)
		if delegateUID != nil {
			upd = upd.Where(delegatependingreply.DelegateIDEQ(*delegateUID))
		}
		n, err := upd.Save(ctx)
		if err != nil {
			return 0, 0, err
		}
		expired = n
	}
	if settledRetention > 0 {
		pruneCutoff := now.Add(-settledRetention)
		del := client.DelegatePendingReply.Delete().
			Where(
				delegatependingreply.StateIn(
					delegatependingreply.StateAcknowledged,
					delegatependingreply.StateRevoked,
				),
				delegatependingreply.CreatedAtLT(pruneCutoff),
			)
		if delegateUID != nil {
			del = del.Where(delegatependingreply.DelegateIDEQ(*delegateUID))
		}
		n, err := del.Exec(ctx)
		if err != nil {
			return expired, 0, err
		}
		pruned = n
	}
	return expired, pruned, nil
}

// ListDelegatePendingReplies returns active, non-expired (pending or presented)
// replies for delegateID in arrival order (created_at ASC).
func (s *PersonalDelegateStore) ListDelegatePendingReplies(ctx context.Context, delegateID string, limit int) ([]store.DelegatePendingReply, error) {
	delegateUID, err := parseUUID(delegateID)
	if err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = store.DefaultMaxDelegatePendingReplies
	}
	expireCutoff := time.Now().UTC().Truncate(time.Microsecond).Add(-store.DefaultDelegatePendingReplyTTL)
	entities, err := s.client.DelegatePendingReply.Query().
		Where(
			delegatependingreply.DelegateIDEQ(delegateUID),
			delegatependingreply.StateIn(
				delegatependingreply.StatePending,
				delegatependingreply.StatePresented,
			),
			delegatependingreply.CreatedAtGTE(expireCutoff),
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

// ListDelegateCompletedReplies returns settled replies for delegateID with
// state == "acknowledged" and explicit ack_reason == "completed" created at or
// after since, ordered newest first (created_at DESC, id DESC).
func (s *PersonalDelegateStore) ListDelegateCompletedReplies(ctx context.Context, delegateID string, since time.Time, limit int) ([]store.DelegatePendingReply, error) {
	delegateUID, err := parseUUID(delegateID)
	if err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 30
	}
	q := s.client.DelegatePendingReply.Query().
		Where(
			delegatependingreply.DelegateIDEQ(delegateUID),
			delegatependingreply.StateEQ(delegatependingreply.StateAcknowledged),
			delegatependingreply.AckReasonEQ(store.DelegateReplyAckReasonCompleted),
		)
	if !since.IsZero() {
		q = q.Where(delegatependingreply.CreatedAtGTE(since.UTC().Truncate(time.Microsecond)))
	}
	entities, err := q.
		Order(ent.Desc(delegatependingreply.FieldCreatedAt), ent.Desc(delegatependingreply.FieldID)).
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

// ListDelegateRepliesForRecall returns replies for delegateID in every state
// created at or after since, newest first, optionally narrowed to one sender
// agent. It performs no writes. It filters on delegate_id (and sender_agent_id)
// and orders by created_at. Only the delegate_id prefix of the
// (delegate_id, state, created_at) index applies, because state is not
// constrained, so created_at ordering is a bounded sort of the delegate's rows
// in the retention window (rows older than 7 days are pruned by the sweep) and
// limit.
func (s *PersonalDelegateStore) ListDelegateRepliesForRecall(ctx context.Context, delegateID, senderAgentID string, since time.Time, limit int) ([]store.DelegatePendingReply, error) {
	delegateUID, err := parseUUID(delegateID)
	if err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 30
	}
	q := s.client.DelegatePendingReply.Query().
		Where(delegatependingreply.DelegateIDEQ(delegateUID))
	if senderAgentID != "" {
		senderUID, perr := parseUUID(senderAgentID)
		if perr != nil {
			return nil, perr
		}
		q = q.Where(delegatependingreply.SenderAgentIDEQ(senderUID))
	}
	if !since.IsZero() {
		q = q.Where(delegatependingreply.CreatedAtGTE(since.UTC().Truncate(time.Microsecond)))
	}
	entities, err := q.
		Order(ent.Desc(delegatependingreply.FieldCreatedAt), ent.Desc(delegatependingreply.FieldID)).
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

// AckDelegateReply transitions a pending or presented reply to acknowledged
// with an optional ack_reason ("completed" or "dismissed").
// Dismissal always wins even when the reply was already acknowledged as
// completed; completed never overwrites dismissed; revoked rows are never
// overwritten and return store.ErrNotFound.
func (s *PersonalDelegateStore) AckDelegateReply(ctx context.Context, replyID string, at time.Time, reason string) error {
	uid, err := parseUUID(replyID)
	if err != nil {
		return err
	}
	if reason != "" && reason != store.DelegateReplyAckReasonCompleted && reason != store.DelegateReplyAckReasonDismissed {
		return fmt.Errorf("invalid ack reason %q: %w", reason, store.ErrInvalidInput)
	}
	if at.IsZero() {
		at = time.Now().UTC()
	}
	at = at.UTC().Truncate(time.Microsecond)

	// Conditional updates avoid TOCTOU races between concurrent completed and
	// dismissed acks and guarantee revoked rows are never modified.
	updNoPresented := s.client.DelegatePendingReply.Update().
		Where(
			delegatependingreply.IDEQ(uid),
			delegatependingreply.StateIn(
				delegatependingreply.StatePending,
				delegatependingreply.StatePresented,
			),
			delegatependingreply.PresentedAtIsNil(),
		).
		SetState(delegatependingreply.StateAcknowledged).
		SetPresentedAt(at).
		SetAcknowledgedAt(at)
	if reason != "" {
		updNoPresented.SetAckReason(reason)
	}
	n, err := updNoPresented.Save(ctx)
	if err != nil {
		return mapError(err)
	}
	if n > 0 {
		return nil
	}

	updWithPresented := s.client.DelegatePendingReply.Update().
		Where(
			delegatependingreply.IDEQ(uid),
			delegatependingreply.StateIn(
				delegatependingreply.StatePending,
				delegatependingreply.StatePresented,
			),
		).
		SetState(delegatependingreply.StateAcknowledged).
		SetAcknowledgedAt(at)
	if reason != "" {
		updWithPresented.SetAckReason(reason)
	}
	n, err = updWithPresented.Save(ctx)
	if err != nil {
		return mapError(err)
	}
	if n > 0 {
		return nil
	}

	// Row is not pending/presented. For dismissal, transition an already-
	// acknowledged row (whether completed, legacy null, or already dismissed)
	// to ack_reason = "dismissed" without ever touching revoked rows.
	if reason == store.DelegateReplyAckReasonDismissed {
		n, err = s.client.DelegatePendingReply.Update().
			Where(
				delegatependingreply.IDEQ(uid),
				delegatependingreply.StateEQ(delegatependingreply.StateAcknowledged),
			).
			SetAckReason(store.DelegateReplyAckReasonDismissed).
			Save(ctx)
		if err != nil {
			return mapError(err)
		}
		if n > 0 {
			return nil
		}
		return store.ErrNotFound
	}

	// For completed or unspecified acks on an already-settled row: idempotent
	// no-op when already acknowledged (never overwriting "dismissed"), and
	// ErrNotFound when absent or revoked.
	e, err := s.client.DelegatePendingReply.Get(ctx, uid)
	if err != nil {
		return mapError(err)
	}
	if e.State == delegatependingreply.StateAcknowledged {
		return nil
	}
	return store.ErrNotFound
}

// MarkDelegateRepliesRecapped records recapped_at and recap_outcome
// ("completed" or "stopped") for active (pending or presented) rows whose
// recapped_at is still NULL. Never modifies state, ack_reason, acknowledged,
// or revoked rows; idempotent on retries.
func (s *PersonalDelegateStore) MarkDelegateRepliesRecapped(ctx context.Context, replyIDs []string, at time.Time, outcome string) (int, error) {
	if outcome != store.DelegateReplyRecapOutcomeCompleted && outcome != store.DelegateReplyRecapOutcomeStopped {
		return 0, fmt.Errorf("invalid recap outcome %q: %w", outcome, store.ErrInvalidInput)
	}
	if len(replyIDs) == 0 {
		return 0, nil
	}
	uids := make([]uuid.UUID, 0, len(replyIDs))
	seen := make(map[uuid.UUID]struct{}, len(replyIDs))
	for _, id := range replyIDs {
		uid, err := parseUUID(id)
		if err != nil {
			return 0, err
		}
		if _, dup := seen[uid]; dup {
			continue
		}
		seen[uid] = struct{}{}
		uids = append(uids, uid)
	}
	if at.IsZero() {
		at = time.Now().UTC()
	}
	at = at.UTC().Truncate(time.Microsecond)

	n, err := s.client.DelegatePendingReply.Update().
		Where(
			delegatependingreply.IDIn(uids...),
			delegatependingreply.StateIn(
				delegatependingreply.StatePending,
				delegatependingreply.StatePresented,
			),
			delegatependingreply.RecappedAtIsNil(),
		).
		SetRecappedAt(at).
		SetRecapOutcome(outcome).
		Save(ctx)
	if err != nil {
		return 0, mapError(err)
	}
	return n, nil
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
