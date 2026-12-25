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
	client                *ent.Client
	testBeforeAckUpdate   func(txClient *ent.Client)
	testBeforeBulkUpdate  func(txClient *ent.Client)
	testBeforeClearUpdate func(txClient *ent.Client)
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
		ID:                 e.ID.String(),
		OwnerUserID:        e.OwnerUserID.String(),
		Kind:               string(e.Kind),
		DisplayName:        e.DisplayName,
		Config:             cfg,
		ReplyStateRevision: e.ReplyStateRevision,
		CreatedAt:          e.CreatedAt,
		UpdatedAt:          e.UpdatedAt,
	}
}

func entDelegateReplyToStore(e *ent.DelegatePendingReply) store.DelegatePendingReply {
	out := store.DelegatePendingReply{
		ID:                    e.ID.String(),
		DelegateID:            e.DelegateID.String(),
		OwnerUserID:           e.OwnerUserID.String(),
		ConversationID:        e.ConversationID.String(),
		MessageID:             e.MessageID.String(),
		SenderAgentID:         e.SenderAgentID.String(),
		SenderAgentSlug:       e.SenderAgentSlug,
		State:                 string(e.State),
		CreatedAt:             e.CreatedAt,
		PresentedAt:           e.PresentedAt,
		AcknowledgedAt:        e.AcknowledgedAt,
		RecappedAt:            e.RecappedAt,
		FirstCompletedAt:      e.FirstCompletedAt,
		VoiceHistoryClearedAt: e.VoiceHistoryClearedAt,
		CreatedRevision:       e.CreatedRevision,
		UpdatedRevision:       e.UpdatedRevision,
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

	rev, err := bumpDelegateReplyStateRevisionTx(ctx, txClient, delegateUID)
	if err != nil {
		return mapError(err)
	}

	create := txClient.DelegatePendingReply.Create().
		SetDelegateID(delegateUID).
		SetOwnerUserID(ownerUID).
		SetConversationID(convUID).
		SetMessageID(msgUID).
		SetSenderAgentID(agentUID).
		SetSenderAgentSlug(reply.SenderAgentSlug).
		SetState(delegatependingreply.StatePending).
		SetCreatedAt(now).
		SetCreatedRevision(rev).
		SetUpdatedRevision(rev)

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
	reply.CreatedRevision = created.CreatedRevision
	reply.UpdatedRevision = created.UpdatedRevision
	return nil
}

func bumpDelegateReplyStateRevisionTx(ctx context.Context, txClient *ent.Client, delegateUID uuid.UUID) (int64, error) {
	updated, err := txClient.PersonalDelegate.UpdateOneID(delegateUID).
		AddReplyStateRevision(1).
		Save(ctx)
	if err != nil {
		return 0, err
	}
	return updated.ReplyStateRevision, nil
}

func readDelegateReplyStateRevision(ctx context.Context, client *ent.Client, delegateUID uuid.UUID) (int64, error) {
	del, err := client.PersonalDelegate.Get(ctx, delegateUID)
	if err != nil {
		return 0, err
	}
	return del.ReplyStateRevision, nil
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

// ListDelegateCompletedReplies returns settled replies for delegateID that
// have been completed (first_completed_at IS NOT NULL or legacy
// state == "acknowledged" and ack_reason == "completed") and have not been
// cleared from Voice history (voice_history_cleared_at IS NULL), created at or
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
			delegatependingreply.VoiceHistoryClearedAtIsNil(),
			delegatependingreply.Or(
				delegatependingreply.FirstCompletedAtNotNil(),
				delegatependingreply.And(
					delegatependingreply.StateEQ(delegatependingreply.StateAcknowledged),
					delegatependingreply.AckReasonEQ(store.DelegateReplyAckReasonCompleted),
				),
			),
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

// GetDelegatePendingReplyByMessageID returns the single delegate reply row
// matching (delegateID, messageID), or store.ErrNotFound if absent. Uses the
// unique message_id index and performs no writes.
func (s *PersonalDelegateStore) GetDelegatePendingReplyByMessageID(ctx context.Context, delegateID, messageID string) (*store.DelegatePendingReply, error) {
	delegateUID, err := parseUUID(delegateID)
	if err != nil {
		return nil, err
	}
	msgUID, err := parseUUID(messageID)
	if err != nil {
		return nil, err
	}
	e, err := s.client.DelegatePendingReply.Query().
		Where(
			delegatependingreply.DelegateIDEQ(delegateUID),
			delegatependingreply.MessageIDEQ(msgUID),
		).
		Only(ctx)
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
	switch e.State {
	case delegatependingreply.StatePresented, delegatependingreply.StateAcknowledged:
		// Already presented, or already settled: a late or duplicate
		// presented write is a no-op and never moves the row backwards.
		return nil
	case delegatependingreply.StatePending:
	default:
		// Revoked: the reply expired unheard and never completed.
		return store.ErrNotFound
	}
	if at.IsZero() {
		at = time.Now().UTC()
	}
	at = at.UTC().Truncate(time.Microsecond)
	// The state predicate makes the transition atomic: an ack that lands
	// between the read above and this write is not overwritten.
	n, err := s.client.DelegatePendingReply.Update().
		Where(
			delegatependingreply.IDEQ(uid),
			delegatependingreply.StateEQ(delegatependingreply.StatePending),
		).
		SetState(delegatependingreply.StatePresented).
		SetPresentedAt(at).
		Save(ctx)
	if err != nil {
		return mapError(err)
	}
	if n == 0 {
		// Lost a race: re-read and classify the row's current state.
		cur, err := s.client.DelegatePendingReply.Get(ctx, uid)
		if err != nil {
			return mapError(err)
		}
		if cur.State == delegatependingreply.StateRevoked {
			return store.ErrNotFound
		}
	}
	return nil
}

// AckDelegateReply transitions a pending or presented reply to acknowledged
// with an optional ack_reason ("completed" or "dismissed").
// First completion (first_completed_at / completed) is never overwritten by
// dismissal; completed never overwrites dismissed; revoked rows are never
// overwritten and return store.ErrNotFound.
func (s *PersonalDelegateStore) AckDelegateReply(ctx context.Context, replyID string, at time.Time, reason string) error {
	_, err := s.AckDelegateReplyWithResult(ctx, replyID, at, reason)
	return err
}

// AckDelegateReplyWithResult transitions a pending or presented reply to
// acknowledged and returns the resulting outcome, first_completed_at, and
// monotonic delegate reply_state_revision.
func (s *PersonalDelegateStore) AckDelegateReplyWithResult(ctx context.Context, replyID string, at time.Time, reason string) (*store.DelegateReplyAckResult, error) {
	uid, err := parseUUID(replyID)
	if err != nil {
		return nil, err
	}
	if reason != "" && reason != store.DelegateReplyAckReasonCompleted && reason != store.DelegateReplyAckReasonDismissed {
		return nil, fmt.Errorf("invalid ack reason %q: %w", reason, store.ErrInvalidInput)
	}
	if at.IsZero() {
		at = time.Now().UTC()
	}
	at = at.UTC().Truncate(time.Microsecond)

	var (
		txClient *ent.Client
		tx       *ent.Tx
		ownTx    bool
	)
	tx, txErr := s.client.Tx(ctx)
	if errors.Is(txErr, ent.ErrTxStarted) {
		txClient = s.client
	} else if txErr != nil {
		return nil, mapError(txErr)
	} else {
		txClient = tx.Client()
		ownTx = true
		defer func() { _ = tx.Rollback() }()
	}

	e, err := txClient.DelegatePendingReply.Get(ctx, uid)
	if err != nil {
		return nil, mapError(err)
	}
	if e.State == delegatependingreply.StateRevoked {
		return nil, store.ErrNotFound
	}

	nonMutatedResultWithClient := func(client *ent.Client, cur *ent.DelegatePendingReply) (*store.DelegateReplyAckResult, error) {
		if cur.State == delegatependingreply.StateRevoked {
			return nil, store.ErrNotFound
		}
		rep := entDelegateReplyToStore(cur)
		rev, rErr := readDelegateReplyStateRevision(ctx, client, cur.DelegateID)
		if rErr != nil {
			return nil, mapError(rErr)
		}
		outcome := store.DelegateReplyAckOutcomeAcknowledged
		if rep.EffectiveFirstCompletedAt() != nil {
			outcome = store.DelegateReplyAckOutcomeAlreadyCompleted
		} else if rep.State == store.DelegateReplyStateAcknowledged && rep.AckReason == store.DelegateReplyAckReasonDismissed {
			outcome = store.DelegateReplyAckOutcomeAlreadyDismissed
		}
		return &store.DelegateReplyAckResult{
			ReplyID:          rep.ID,
			MessageID:        rep.MessageID,
			State:            rep.State,
			Outcome:          outcome,
			FirstCompletedAt: rep.EffectiveFirstCompletedAt(),
			Revision:         rev,
			Mutated:          false,
		}, nil
	}

	rep := entDelegateReplyToStore(e)
	if rep.EffectiveFirstCompletedAt() != nil {
		return nonMutatedResultWithClient(txClient, e)
	}
	if e.State == delegatependingreply.StateAcknowledged {
		return nonMutatedResultWithClient(txClient, e)
	}

	if s.testBeforeAckUpdate != nil {
		s.testBeforeAckUpdate(txClient)
	}

	// Row is pending or presented and has never been completed.
	rev, err := bumpDelegateReplyStateRevisionTx(ctx, txClient, e.DelegateID)
	if err != nil {
		return nil, mapError(err)
	}

	var n int
	switch reason {
	case store.DelegateReplyAckReasonDismissed:
		upd := txClient.DelegatePendingReply.Update().
			Where(
				delegatependingreply.IDEQ(uid),
				delegatependingreply.StateIn(
					delegatependingreply.StatePending,
					delegatependingreply.StatePresented,
				),
				delegatependingreply.FirstCompletedAtIsNil(),
			).
			SetState(delegatependingreply.StateAcknowledged).
			SetAckReason(store.DelegateReplyAckReasonDismissed).
			SetAcknowledgedAt(at).
			SetUpdatedRevision(rev)
		if e.PresentedAt == nil {
			upd.SetPresentedAt(at)
		}
		n, err = upd.Save(ctx)
	case store.DelegateReplyAckReasonCompleted:
		upd := txClient.DelegatePendingReply.Update().
			Where(
				delegatependingreply.IDEQ(uid),
				delegatependingreply.StateIn(
					delegatependingreply.StatePending,
					delegatependingreply.StatePresented,
				),
				delegatependingreply.FirstCompletedAtIsNil(),
			).
			SetState(delegatependingreply.StateAcknowledged).
			SetAckReason(store.DelegateReplyAckReasonCompleted).
			SetAcknowledgedAt(at).
			SetFirstCompletedAt(at).
			SetUpdatedRevision(rev)
		if e.PresentedAt == nil {
			upd.SetPresentedAt(at)
		}
		n, err = upd.Save(ctx)
	default:
		upd := txClient.DelegatePendingReply.Update().
			Where(
				delegatependingreply.IDEQ(uid),
				delegatependingreply.StateIn(
					delegatependingreply.StatePending,
					delegatependingreply.StatePresented,
				),
			).
			SetState(delegatependingreply.StateAcknowledged).
			SetAcknowledgedAt(at).
			SetUpdatedRevision(rev)
		if e.PresentedAt == nil {
			upd.SetPresentedAt(at)
		}
		n, err = upd.Save(ctx)
	}
	if err != nil {
		return nil, mapError(err)
	}
	if n == 0 {
		// Concurrent transition settled the row before our conditional UPDATE.
		// Roll back the uncommitted revision bump before reading the persisted
		// state and revision so callers never observe a phantom revision.
		readClient := txClient
		if ownTx {
			_ = tx.Rollback()
			readClient = s.client
		}
		cur, gErr := readClient.DelegatePendingReply.Get(ctx, uid)
		if gErr != nil {
			return nil, mapError(gErr)
		}
		return nonMutatedResultWithClient(readClient, cur)
	}

	if ownTx {
		if err := tx.Commit(); err != nil {
			return nil, mapError(err)
		}
	}

	outcome := store.DelegateReplyAckOutcomeAcknowledged
	var firstCompleted *time.Time
	switch reason {
	case store.DelegateReplyAckReasonCompleted:
		outcome = store.DelegateReplyAckOutcomeCompleted
		t := at
		firstCompleted = &t
	case store.DelegateReplyAckReasonDismissed:
		outcome = store.DelegateReplyAckOutcomeDismissed
	}
	return &store.DelegateReplyAckResult{
		ReplyID:          rep.ID,
		MessageID:        rep.MessageID,
		State:            store.DelegateReplyStateAcknowledged,
		Outcome:          outcome,
		FirstCompletedAt: firstCompleted,
		Revision:         rev,
		Mutated:          true,
	}, nil
}

func parseUniqueUUIDs(ids []string) ([]uuid.UUID, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	out := make([]uuid.UUID, 0, len(ids))
	seen := make(map[uuid.UUID]struct{}, len(ids))
	for _, id := range ids {
		uid, err := parseUUID(id)
		if err != nil {
			return nil, err
		}
		if _, dup := seen[uid]; dup {
			continue
		}
		seen[uid] = struct{}{}
		out = append(out, uid)
	}
	return out, nil
}

// BulkDismissDelegateReplies dismisses authorized pending/presented replies
// within a snapshot (created_revision <= as_of_revision OR id IN known_reply_ids)
// or explicit retry set without touching already-completed rows or later arrivals.
func (s *PersonalDelegateStore) BulkDismissDelegateReplies(ctx context.Context, in store.BulkDismissDelegateRepliesInput) (*store.BulkDismissDelegateRepliesResult, error) {
	ownerUID, err := parseUUID(in.OwnerUserID)
	if err != nil {
		return nil, err
	}
	delegateUID, err := parseUUID(in.DelegateID)
	if err != nil {
		return nil, err
	}
	knownUIDs, err := parseUniqueUUIDs(in.KnownReplyIDs)
	if err != nil {
		return nil, err
	}
	explicitUIDs, err := parseUniqueUUIDs(in.ExplicitReplyIDs)
	if err != nil {
		return nil, err
	}
	var allowedUIDs []uuid.UUID
	hasAllowedFilter := in.AllowedReplyIDs != nil
	if hasAllowedFilter {
		allowedUIDs, err = parseUniqueUUIDs(in.AllowedReplyIDs)
		if err != nil {
			return nil, err
		}
	}

	at := in.At
	if at.IsZero() {
		at = time.Now().UTC()
	}
	at = at.UTC().Truncate(time.Microsecond)

	var (
		txClient *ent.Client
		tx       *ent.Tx
		ownTx    bool
	)
	tx, txErr := s.client.Tx(ctx)
	if errors.Is(txErr, ent.ErrTxStarted) {
		txClient = s.client
	} else if txErr != nil {
		return nil, mapError(txErr)
	} else {
		txClient = tx.Client()
		ownTx = true
		defer func() { _ = tx.Rollback() }()
	}

	res := &store.BulkDismissDelegateRepliesResult{
		DismissedIDs:               []string{},
		DismissedMessageIDs:        []string{},
		AlreadyCompletedIDs:        []string{},
		AlreadyCompletedMessageIDs: []string{},
		AlreadyDismissedIDs:        []string{},
	}

	if hasAllowedFilter && len(allowedUIDs) == 0 {
		rev, rErr := readDelegateReplyStateRevision(ctx, txClient, delegateUID)
		if rErr != nil {
			return nil, mapError(rErr)
		}
		res.Revision = rev
		return res, nil
	}

	q := txClient.DelegatePendingReply.Query().
		Where(
			delegatependingreply.OwnerUserIDEQ(ownerUID),
			delegatependingreply.DelegateIDEQ(delegateUID),
		)
	if hasAllowedFilter {
		q = q.Where(delegatependingreply.IDIn(allowedUIDs...))
	}
	if len(explicitUIDs) > 0 {
		q = q.Where(delegatependingreply.IDIn(explicitUIDs...))
	} else {
		pendingInSnapshot := delegatependingreply.And(
			delegatependingreply.StateIn(
				delegatependingreply.StatePending,
				delegatependingreply.StatePresented,
			),
			delegatependingreply.CreatedRevisionLTE(in.AsOfRevision),
		)
		if len(knownUIDs) > 0 {
			q = q.Where(delegatependingreply.Or(
				pendingInSnapshot,
				delegatependingreply.IDIn(knownUIDs...),
			))
		} else {
			q = q.Where(pendingInSnapshot)
		}
	}

	candidates, err := q.Order(ent.Asc(delegatependingreply.FieldCreatedAt), ent.Asc(delegatependingreply.FieldID)).All(ctx)
	if err != nil {
		return nil, mapError(err)
	}

	var (
		toDismissNoPresented   []uuid.UUID
		toDismissWithPresented []uuid.UUID
		toDismissRows          []*ent.DelegatePendingReply
	)
	for _, e := range candidates {
		rep := entDelegateReplyToStore(e)
		if rep.EffectiveFirstCompletedAt() != nil {
			res.AlreadyCompletedIDs = append(res.AlreadyCompletedIDs, rep.ID)
			res.AlreadyCompletedMessageIDs = append(res.AlreadyCompletedMessageIDs, rep.MessageID)
			continue
		}
		if e.State == delegatependingreply.StateAcknowledged && e.AckReason != nil && *e.AckReason == store.DelegateReplyAckReasonDismissed {
			res.AlreadyDismissedIDs = append(res.AlreadyDismissedIDs, rep.ID)
			continue
		}
		if e.State == delegatependingreply.StatePending || e.State == delegatependingreply.StatePresented {
			toDismissRows = append(toDismissRows, e)
			if e.PresentedAt == nil {
				toDismissNoPresented = append(toDismissNoPresented, e.ID)
			} else {
				toDismissWithPresented = append(toDismissWithPresented, e.ID)
			}
		}
	}

	if len(toDismissRows) == 0 {
		rev, rErr := readDelegateReplyStateRevision(ctx, txClient, delegateUID)
		if rErr != nil {
			return nil, mapError(rErr)
		}
		res.Revision = rev
		return res, nil
	}

	if s.testBeforeBulkUpdate != nil {
		s.testBeforeBulkUpdate(txClient)
	}

	rev, err := bumpDelegateReplyStateRevisionTx(ctx, txClient, delegateUID)
	if err != nil {
		return nil, mapError(err)
	}

	updatedTotal := 0
	if len(toDismissNoPresented) > 0 {
		n, uErr := txClient.DelegatePendingReply.Update().
			Where(
				delegatependingreply.IDIn(toDismissNoPresented...),
				delegatependingreply.OwnerUserIDEQ(ownerUID),
				delegatependingreply.DelegateIDEQ(delegateUID),
				delegatependingreply.StateIn(
					delegatependingreply.StatePending,
					delegatependingreply.StatePresented,
				),
				delegatependingreply.FirstCompletedAtIsNil(),
			).
			SetState(delegatependingreply.StateAcknowledged).
			SetAckReason(store.DelegateReplyAckReasonDismissed).
			SetPresentedAt(at).
			SetAcknowledgedAt(at).
			SetUpdatedRevision(rev).
			Save(ctx)
		if uErr != nil {
			return nil, mapError(uErr)
		}
		updatedTotal += n
	}
	if len(toDismissWithPresented) > 0 {
		n, uErr := txClient.DelegatePendingReply.Update().
			Where(
				delegatependingreply.IDIn(toDismissWithPresented...),
				delegatependingreply.OwnerUserIDEQ(ownerUID),
				delegatependingreply.DelegateIDEQ(delegateUID),
				delegatependingreply.StateIn(
					delegatependingreply.StatePending,
					delegatependingreply.StatePresented,
				),
				delegatependingreply.FirstCompletedAtIsNil(),
			).
			SetState(delegatependingreply.StateAcknowledged).
			SetAckReason(store.DelegateReplyAckReasonDismissed).
			SetAcknowledgedAt(at).
			SetUpdatedRevision(rev).
			Save(ctx)
		if uErr != nil {
			return nil, mapError(uErr)
		}
		updatedTotal += n
	}

	if updatedTotal == len(toDismissRows) {
		for _, e := range toDismissRows {
			res.DismissedIDs = append(res.DismissedIDs, e.ID.String())
			res.DismissedMessageIDs = append(res.DismissedMessageIDs, e.MessageID.String())
		}
	} else {
		// Concurrent race settled one or more rows between SELECT and UPDATE.
		// Re-read the batch to classify every row accurately.
		allIDs := make([]uuid.UUID, 0, len(toDismissRows))
		for _, e := range toDismissRows {
			allIDs = append(allIDs, e.ID)
		}
		reread, rErr := txClient.DelegatePendingReply.Query().
			Where(delegatependingreply.IDIn(allIDs...)).
			Order(ent.Asc(delegatependingreply.FieldCreatedAt), ent.Asc(delegatependingreply.FieldID)).
			All(ctx)
		if rErr != nil {
			return nil, mapError(rErr)
		}
		for _, e := range reread {
			rep := entDelegateReplyToStore(e)
			switch {
			case rep.EffectiveFirstCompletedAt() != nil:
				res.AlreadyCompletedIDs = append(res.AlreadyCompletedIDs, rep.ID)
				res.AlreadyCompletedMessageIDs = append(res.AlreadyCompletedMessageIDs, rep.MessageID)
			case e.State == delegatependingreply.StateAcknowledged && e.AckReason != nil && *e.AckReason == store.DelegateReplyAckReasonDismissed && e.UpdatedRevision == rev:
				res.DismissedIDs = append(res.DismissedIDs, rep.ID)
				res.DismissedMessageIDs = append(res.DismissedMessageIDs, rep.MessageID)
			case e.State == delegatependingreply.StateAcknowledged && e.AckReason != nil && *e.AckReason == store.DelegateReplyAckReasonDismissed:
				res.AlreadyDismissedIDs = append(res.AlreadyDismissedIDs, rep.ID)
			}
		}
	}

	if ownTx {
		if err := tx.Commit(); err != nil {
			return nil, mapError(err)
		}
	}
	res.Revision = rev
	return res, nil
}

// ClearPlayedDelegateReplies hides already-completed replies from Voice history
// by setting voice_history_cleared_at without modifying messages,
// first_completed_at, state, ack_reason, or pending/presented rows.
func (s *PersonalDelegateStore) ClearPlayedDelegateReplies(ctx context.Context, in store.ClearPlayedDelegateRepliesInput) (*store.ClearPlayedDelegateRepliesResult, error) {
	ownerUID, err := parseUUID(in.OwnerUserID)
	if err != nil {
		return nil, err
	}
	delegateUID, err := parseUUID(in.DelegateID)
	if err != nil {
		return nil, err
	}
	knownUIDs, err := parseUniqueUUIDs(in.KnownReplyIDs)
	if err != nil {
		return nil, err
	}
	explicitUIDs, err := parseUniqueUUIDs(in.ExplicitReplyIDs)
	if err != nil {
		return nil, err
	}
	var allowedUIDs []uuid.UUID
	hasAllowedFilter := in.AllowedReplyIDs != nil
	if hasAllowedFilter {
		allowedUIDs, err = parseUniqueUUIDs(in.AllowedReplyIDs)
		if err != nil {
			return nil, err
		}
	}

	at := in.At
	if at.IsZero() {
		at = time.Now().UTC()
	}
	at = at.UTC().Truncate(time.Microsecond)

	var (
		txClient *ent.Client
		tx       *ent.Tx
		ownTx    bool
	)
	tx, txErr := s.client.Tx(ctx)
	if errors.Is(txErr, ent.ErrTxStarted) {
		txClient = s.client
	} else if txErr != nil {
		return nil, mapError(txErr)
	} else {
		txClient = tx.Client()
		ownTx = true
		defer func() { _ = tx.Rollback() }()
	}

	res := &store.ClearPlayedDelegateRepliesResult{
		ClearedIDs:        []string{},
		ClearedMessageIDs: []string{},
	}

	if hasAllowedFilter && len(allowedUIDs) == 0 {
		rev, rErr := readDelegateReplyStateRevision(ctx, txClient, delegateUID)
		if rErr != nil {
			return nil, mapError(rErr)
		}
		res.Revision = rev
		return res, nil
	}

	completedPred := delegatependingreply.Or(
		delegatependingreply.FirstCompletedAtNotNil(),
		delegatependingreply.And(
			delegatependingreply.StateEQ(delegatependingreply.StateAcknowledged),
			delegatependingreply.AckReasonEQ(store.DelegateReplyAckReasonCompleted),
		),
	)

	q := txClient.DelegatePendingReply.Query().
		Where(
			delegatependingreply.OwnerUserIDEQ(ownerUID),
			delegatependingreply.DelegateIDEQ(delegateUID),
			delegatependingreply.VoiceHistoryClearedAtIsNil(),
			completedPred,
		)
	if hasAllowedFilter {
		q = q.Where(delegatependingreply.IDIn(allowedUIDs...))
	}
	if len(explicitUIDs) > 0 {
		q = q.Where(delegatependingreply.IDIn(explicitUIDs...))
	} else if len(knownUIDs) > 0 {
		q = q.Where(delegatependingreply.Or(
			delegatependingreply.UpdatedRevisionLTE(in.AsOfRevision),
			delegatependingreply.IDIn(knownUIDs...),
		))
	} else {
		q = q.Where(delegatependingreply.UpdatedRevisionLTE(in.AsOfRevision))
	}

	candidates, err := q.Order(ent.Desc(delegatependingreply.FieldCreatedAt), ent.Desc(delegatependingreply.FieldID)).All(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	if len(candidates) == 0 {
		rev, rErr := readDelegateReplyStateRevision(ctx, txClient, delegateUID)
		if rErr != nil {
			return nil, mapError(rErr)
		}
		res.Revision = rev
		return res, nil
	}

	if s.testBeforeClearUpdate != nil {
		s.testBeforeClearUpdate(txClient)
	}

	rev, err := bumpDelegateReplyStateRevisionTx(ctx, txClient, delegateUID)
	if err != nil {
		return nil, mapError(err)
	}

	candidateIDs := make([]uuid.UUID, 0, len(candidates))
	for _, e := range candidates {
		candidateIDs = append(candidateIDs, e.ID)
	}

	n, err := txClient.DelegatePendingReply.Update().
		Where(
			delegatependingreply.IDIn(candidateIDs...),
			delegatependingreply.OwnerUserIDEQ(ownerUID),
			delegatependingreply.DelegateIDEQ(delegateUID),
			delegatependingreply.VoiceHistoryClearedAtIsNil(),
			completedPred,
		).
		SetVoiceHistoryClearedAt(at).
		SetUpdatedRevision(rev).
		Save(ctx)
	if err != nil {
		return nil, mapError(err)
	}

	if n == len(candidates) {
		for _, e := range candidates {
			res.ClearedIDs = append(res.ClearedIDs, e.ID.String())
			res.ClearedMessageIDs = append(res.ClearedMessageIDs, e.MessageID.String())
		}
	} else if n > 0 {
		reread, rErr := txClient.DelegatePendingReply.Query().
			Where(
				delegatependingreply.IDIn(candidateIDs...),
				delegatependingreply.UpdatedRevisionEQ(rev),
				delegatependingreply.VoiceHistoryClearedAtNotNil(),
			).
			Order(ent.Desc(delegatependingreply.FieldCreatedAt), ent.Desc(delegatependingreply.FieldID)).
			All(ctx)
		if rErr != nil {
			return nil, mapError(rErr)
		}
		for _, e := range reread {
			res.ClearedIDs = append(res.ClearedIDs, e.ID.String())
			res.ClearedMessageIDs = append(res.ClearedMessageIDs, e.MessageID.String())
		}
	}

	if ownTx {
		if err := tx.Commit(); err != nil {
			return nil, mapError(err)
		}
	}
	res.Revision = rev
	return res, nil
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
	var (
		txClient *ent.Client
		tx       *ent.Tx
		ownTx    bool
	)
	tx, txErr := s.client.Tx(ctx)
	if errors.Is(txErr, ent.ErrTxStarted) {
		txClient = s.client
	} else if txErr != nil {
		return 0, mapError(txErr)
	} else {
		txClient = tx.Client()
		ownTx = true
		defer func() { _ = tx.Rollback() }()
	}

	n, err := txClient.DelegatePendingReply.Delete().
		Where(delegatependingreply.OwnerUserIDEQ(ownerUID)).
		Exec(ctx)
	if err != nil {
		return 0, mapError(err)
	}
	if n > 0 {
		if del, gErr := txClient.PersonalDelegate.Query().
			Where(personaldelegate.OwnerUserIDEQ(ownerUID)).
			Only(ctx); gErr == nil && del != nil {
			if _, bErr := bumpDelegateReplyStateRevisionTx(ctx, txClient, del.ID); bErr != nil {
				return 0, mapError(bErr)
			}
		}
	}
	if ownTx {
		if err := tx.Commit(); err != nil {
			return 0, mapError(err)
		}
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
