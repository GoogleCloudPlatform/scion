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
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/delegatependingreply"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
)

func TestPersonalDelegateStore_LifecycleAndBoundedQueue(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	s := NewCompositeStore(client)

	ownerA := uuid.NewString()
	ownerB := uuid.NewString()

	// One stable personal delegate per owning user.
	delA1, err := s.GetOrCreatePersonalDelegate(ctx, ownerA)
	require.NoError(t, err)
	require.NotEmpty(t, delA1.ID)
	assert.Equal(t, ownerA, delA1.OwnerUserID)
	assert.Equal(t, store.PersonalDelegateKindLiveAgent, delA1.Kind)

	delA2, err := s.GetOrCreatePersonalDelegate(ctx, ownerA)
	require.NoError(t, err)
	assert.Equal(t, delA1.ID, delA2.ID, "same owner must always receive the same stable delegate")

	delB, err := s.GetOrCreatePersonalDelegate(ctx, ownerB)
	require.NoError(t, err)
	assert.NotEqual(t, delA1.ID, delB.ID)

	gotByID, err := s.GetPersonalDelegate(ctx, delA1.ID)
	require.NoError(t, err)
	assert.Equal(t, delA1.ID, gotByID.ID)
	assert.Equal(t, ownerA, gotByID.OwnerUserID)

	gotByOwner, err := s.GetPersonalDelegateByOwner(ctx, ownerA)
	require.NoError(t, err)
	assert.Equal(t, delA1.ID, gotByOwner.ID)

	// Bounded pending reply queue per delegate.
	convID := uuid.NewString()
	agentID := uuid.NewString()
	projectID := uuid.NewString()
	t0 := time.Now().UTC().Truncate(time.Microsecond)

	r1 := &store.DelegatePendingReply{
		DelegateID:      delA1.ID,
		OwnerUserID:     ownerA,
		ConversationID:  convID,
		MessageID:       uuid.NewString(),
		SenderAgentID:   agentID,
		SenderAgentSlug: "build-agent",
		ProjectID:       projectID,
		CreatedAt:       t0,
	}
	r2 := &store.DelegatePendingReply{
		DelegateID:      delA1.ID,
		OwnerUserID:     ownerA,
		ConversationID:  convID,
		MessageID:       uuid.NewString(),
		SenderAgentID:   agentID,
		SenderAgentSlug: "build-agent",
		ProjectID:       projectID,
		CreatedAt:       t0.Add(time.Second),
	}
	r3 := &store.DelegatePendingReply{
		DelegateID:      delA1.ID,
		OwnerUserID:     ownerA,
		ConversationID:  convID,
		MessageID:       uuid.NewString(),
		SenderAgentID:   agentID,
		SenderAgentSlug: "build-agent",
		ProjectID:       projectID,
		CreatedAt:       t0.Add(2 * time.Second),
	}

	require.NoError(t, s.EnqueueDelegateReply(ctx, r1, 2))
	require.NoError(t, s.EnqueueDelegateReply(ctx, r2, 2))
	err = s.EnqueueDelegateReply(ctx, r3, 2)
	assert.True(t, errors.Is(err, store.ErrDelegateReplyQueueFull), "expected ErrDelegateReplyQueueFull, got %v", err)

	// Other user's delegate has an independent queue.
	rB := &store.DelegatePendingReply{
		DelegateID:      delB.ID,
		OwnerUserID:     ownerB,
		ConversationID:  uuid.NewString(),
		MessageID:       uuid.NewString(),
		SenderAgentID:   agentID,
		SenderAgentSlug: "build-agent",
		ProjectID:       projectID,
		CreatedAt:       t0,
	}
	require.NoError(t, s.EnqueueDelegateReply(ctx, rB, 2))

	// List returns arrival order.
	list, err := s.ListDelegatePendingReplies(ctx, delA1.ID, 10)
	require.NoError(t, err)
	require.Len(t, list, 2)
	assert.Equal(t, r1.ID, list[0].ID)
	assert.Equal(t, r2.ID, list[1].ID)

	// Present + Ack frees capacity for r3.
	require.NoError(t, s.MarkDelegateReplyPresented(ctx, r1.ID, t0.Add(3*time.Second)))
	require.NoError(t, s.MarkDelegateReplyPresented(ctx, r1.ID, t0.Add(4*time.Second))) // idempotent
	require.NoError(t, s.AckDelegateReply(ctx, r1.ID, t0.Add(5*time.Second), store.DelegateReplyAckReasonCompleted))
	require.NoError(t, s.AckDelegateReply(ctx, r1.ID, t0.Add(6*time.Second), store.DelegateReplyAckReasonCompleted)) // idempotent

	require.NoError(t, s.EnqueueDelegateReply(ctx, r3, 2))
	list, err = s.ListDelegatePendingReplies(ctx, delA1.ID, 10)
	require.NoError(t, err)
	require.Len(t, list, 2)
	assert.Equal(t, r2.ID, list[0].ID)
	assert.Equal(t, r3.ID, list[1].ID)

	// Purge on owner suspension/deletion clears ownerA only.
	purged, err := s.PurgeDelegateRepliesByOwner(ctx, ownerA)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, purged, 2)

	listA, err := s.ListDelegatePendingReplies(ctx, delA1.ID, 10)
	require.NoError(t, err)
	assert.Empty(t, listA)

	listB, err := s.ListDelegatePendingReplies(ctx, delB.ID, 10)
	require.NoError(t, err)
	assert.Len(t, listB, 1)

	// Delete delegate on owner deletion.
	require.NoError(t, s.DeletePersonalDelegateByOwner(ctx, ownerA))
	_, err = s.GetPersonalDelegateByOwner(ctx, ownerA)
	assert.True(t, errors.Is(err, store.ErrNotFound))
}

func TestDelegateParticipantAndAddresseeEnum(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	s := NewCompositeStore(client)

	agentID := uuid.NewString()
	delegateID := uuid.NewString()
	dmKey, err := messages.DMConversationKey("agent", agentID, "delegate", delegateID)
	require.NoError(t, err)
	assert.Equal(t, "dm:agent:"+agentID+":delegate:"+delegateID, dmKey)

	conv, err := s.UpsertConversationByExternalRef(ctx, &store.Conversation{
		Kind:        "direct",
		Surface:     "native",
		ExternalRef: dmKey,
	})
	require.NoError(t, err)

	require.NoError(t, s.EnsureParticipant(ctx, &store.ConversationParticipant{
		ConversationID: conv.ID,
		PrincipalKind:  "agent",
		PrincipalID:    agentID,
	}))
	require.NoError(t, s.EnsureParticipant(ctx, &store.ConversationParticipant{
		ConversationID: conv.ID,
		PrincipalKind:  "delegate",
		PrincipalID:    delegateID,
	}))

	parts, err := s.ListParticipants(ctx, conv.ID)
	require.NoError(t, err)
	require.Len(t, parts, 2)

	// Before delegate sends, ConversationHasDelegateMessage is false.
	hasMsg, err := s.ConversationHasDelegateMessage(ctx, conv.ID, delegateID)
	require.NoError(t, err)
	assert.False(t, hasMsg)

	// Persist a delegate-sent message and addressee with principal_kind="delegate".
	msg := &store.Message{
		ID:             uuid.NewString(),
		ProjectID:      uuid.NewString(),
		ConversationID: conv.ID,
		Sender:         "delegate:" + delegateID,
		SenderID:       delegateID,
		Recipient:      "agent:build",
		RecipientID:    agentID,
		AgentID:        agentID,
		Msg:            "What failed?",
		Type:           "instruction",
	}
	require.NoError(t, s.CreateMessage(ctx, msg))

	hasMsg, err = s.ConversationHasDelegateMessage(ctx, conv.ID, delegateID)
	require.NoError(t, err)
	assert.True(t, hasMsg)

	addr := &store.MessageAddressee{
		MessageID:     msg.ID,
		PrincipalKind: "delegate",
		PrincipalID:   delegateID,
		Via:           "direct",
		DeliveryState: "pending",
	}
	require.NoError(t, s.AddAddressee(ctx, addr))
	addrs, err := s.ListAddressees(ctx, msg.ID)
	require.NoError(t, err)
	require.Len(t, addrs, 1)
	assert.Equal(t, "delegate", addrs[0].PrincipalKind)
	assert.Equal(t, delegateID, addrs[0].PrincipalID)
}

func TestPersonalDelegateStore_TTLExpiryAndRetentionSweep(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	s := NewCompositeStore(client)

	ownerID := uuid.NewString()
	del, err := s.GetOrCreatePersonalDelegate(ctx, ownerID)
	require.NoError(t, err)

	convID := uuid.NewString()
	agentID := uuid.NewString()
	now := time.Now().UTC().Truncate(time.Microsecond)

	// Enqueue an old pending reply beyond DefaultDelegatePendingReplyTTL (25h ago).
	stale := &store.DelegatePendingReply{
		DelegateID:      del.ID,
		OwnerUserID:     ownerID,
		ConversationID:  convID,
		MessageID:       uuid.NewString(),
		SenderAgentID:   agentID,
		SenderAgentSlug: "old-agent",
		CreatedAt:       now.Add(-store.DefaultDelegatePendingReplyTTL - time.Hour),
	}
	require.NoError(t, s.EnqueueDelegateReply(ctx, stale, 1))

	// ListDelegatePendingReplies excludes expired pending replies.
	listed, err := s.ListDelegatePendingReplies(ctx, del.ID, 10)
	require.NoError(t, err)
	assert.Empty(t, listed, "expired pending replies must not be listed")

	// Enqueuing a fresh reply at maxPending=1 succeeds because the stale row is
	// automatically swept to revoked inside the enqueue transaction.
	fresh := &store.DelegatePendingReply{
		DelegateID:      del.ID,
		OwnerUserID:     ownerID,
		ConversationID:  convID,
		MessageID:       uuid.NewString(),
		SenderAgentID:   agentID,
		SenderAgentSlug: "live-agent",
		CreatedAt:       now,
	}
	require.NoError(t, s.EnqueueDelegateReply(ctx, fresh, 1))

	gotStale, err := s.GetDelegatePendingReply(ctx, stale.ID)
	require.NoError(t, err)
	assert.Equal(t, store.DelegateReplyStateRevoked, gotStale.State)

	// Seed an old acknowledged reply beyond DefaultDelegateSettledReplyRetention (8d ago).
	oldAck := &store.DelegatePendingReply{
		DelegateID:      del.ID,
		OwnerUserID:     ownerID,
		ConversationID:  convID,
		MessageID:       uuid.NewString(),
		SenderAgentID:   agentID,
		SenderAgentSlug: "old-agent",
		CreatedAt:       now.Add(-store.DefaultDelegateSettledReplyRetention - 24*time.Hour),
	}
	require.NoError(t, s.EnqueueDelegateReply(ctx, oldAck, 10))
	require.NoError(t, s.AckDelegateReply(ctx, oldAck.ID, now.Add(-store.DefaultDelegateSettledReplyRetention), store.DelegateReplyAckReasonCompleted))

	// Sweep prunes the old acknowledged row while retaining the fresh pending row.
	_, pruned, err := s.SweepDelegateReplies(ctx, del.ID, now, store.DefaultDelegatePendingReplyTTL, store.DefaultDelegateSettledReplyRetention)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, pruned, 1)

	_, err = s.GetDelegatePendingReply(ctx, oldAck.ID)
	assert.True(t, errors.Is(err, store.ErrNotFound), "aged acknowledged reply must be pruned")

	gotFresh, err := s.GetDelegatePendingReply(ctx, fresh.ID)
	require.NoError(t, err)
	assert.Equal(t, store.DelegateReplyStatePending, gotFresh.State)
}

func TestPersonalDelegateStore_AckReasonPrecedenceRacesAndCompletedList(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	s := NewCompositeStore(client)

	ownerID := uuid.NewString()
	del, err := s.GetOrCreatePersonalDelegate(ctx, ownerID)
	require.NoError(t, err)

	convID := uuid.NewString()
	agentID := uuid.NewString()
	base := time.Now().UTC().Truncate(time.Microsecond)

	enqueue := func(id string, createdAt time.Time) *store.DelegatePendingReply {
		r := &store.DelegatePendingReply{
			ID:              id,
			DelegateID:      del.ID,
			OwnerUserID:     ownerID,
			ConversationID:  convID,
			MessageID:       uuid.NewString(),
			SenderAgentID:   agentID,
			SenderAgentSlug: "agent-a",
			CreatedAt:       createdAt,
		}
		require.NoError(t, s.EnqueueDelegateReply(ctx, r, 100))
		return r
	}

	// 1. completed -> dismissed: first completion is write-once and NEVER overwritten by dismissal.
	rCompThenDismiss := enqueue(uuid.NewString(), base.Add(-10*time.Minute))
	compAt := base.Add(-9 * time.Minute)
	compRes, err := s.AckDelegateReplyWithResult(ctx, rCompThenDismiss.ID, compAt, store.DelegateReplyAckReasonCompleted)
	require.NoError(t, err)
	assert.Equal(t, store.DelegateReplyAckOutcomeCompleted, compRes.Outcome)
	assert.True(t, compRes.Mutated)
	require.NotNil(t, compRes.FirstCompletedAt)
	assert.True(t, compRes.FirstCompletedAt.Equal(compAt))

	got, err := s.GetDelegatePendingReply(ctx, rCompThenDismiss.ID)
	require.NoError(t, err)
	assert.Equal(t, store.DelegateReplyStateAcknowledged, got.State)
	assert.Equal(t, store.DelegateReplyAckReasonCompleted, got.AckReason)
	require.NotNil(t, got.FirstCompletedAt)
	assert.True(t, got.FirstCompletedAt.Equal(compAt))

	dismissRes, err := s.AckDelegateReplyWithResult(ctx, rCompThenDismiss.ID, base.Add(-8*time.Minute), store.DelegateReplyAckReasonDismissed)
	require.NoError(t, err)
	assert.Equal(t, store.DelegateReplyAckOutcomeAlreadyCompleted, dismissRes.Outcome)
	assert.False(t, dismissRes.Mutated)
	require.NotNil(t, dismissRes.FirstCompletedAt)
	assert.True(t, dismissRes.FirstCompletedAt.Equal(compAt))

	got, err = s.GetDelegatePendingReply(ctx, rCompThenDismiss.ID)
	require.NoError(t, err)
	assert.Equal(t, store.DelegateReplyStateAcknowledged, got.State)
	assert.Equal(t, store.DelegateReplyAckReasonCompleted, got.AckReason)
	require.NotNil(t, got.FirstCompletedAt)
	assert.True(t, got.FirstCompletedAt.Equal(compAt))

	// Duplicate dismissal on a dismissed row is idempotent.
	rDismissedOnly := enqueue(uuid.NewString(), base.Add(-9*time.Minute-30*time.Second))
	d1, err := s.AckDelegateReplyWithResult(ctx, rDismissedOnly.ID, base.Add(-8*time.Minute), store.DelegateReplyAckReasonDismissed)
	require.NoError(t, err)
	assert.Equal(t, store.DelegateReplyAckOutcomeDismissed, d1.Outcome)
	assert.True(t, d1.Mutated)
	d2, err := s.AckDelegateReplyWithResult(ctx, rDismissedOnly.ID, base.Add(-7*time.Minute), store.DelegateReplyAckReasonDismissed)
	require.NoError(t, err)
	assert.Equal(t, store.DelegateReplyAckOutcomeAlreadyDismissed, d2.Outcome)
	assert.False(t, d2.Mutated)
	got, err = s.GetDelegatePendingReply(ctx, rDismissedOnly.ID)
	require.NoError(t, err)
	assert.Equal(t, store.DelegateReplyAckReasonDismissed, got.AckReason)
	assert.Nil(t, got.FirstCompletedAt)

	// 2. dismissed -> completed: completed NEVER overwrites dismissed.
	rDismissThenComp := enqueue(uuid.NewString(), base.Add(-9*time.Minute))
	require.NoError(t, s.AckDelegateReply(ctx, rDismissThenComp.ID, base.Add(-8*time.Minute), store.DelegateReplyAckReasonDismissed))
	require.NoError(t, s.AckDelegateReply(ctx, rDismissThenComp.ID, base.Add(-7*time.Minute), store.DelegateReplyAckReasonCompleted))
	got, err = s.GetDelegatePendingReply(ctx, rDismissThenComp.ID)
	require.NoError(t, err)
	assert.Equal(t, store.DelegateReplyStateAcknowledged, got.State)
	assert.Equal(t, store.DelegateReplyAckReasonDismissed, got.AckReason)

	// 3. Legacy/unspecified ack (null ack_reason) is hidden from completed list,
	// and can still be superseded by explicit dismissal.
	rLegacyNull := enqueue(uuid.NewString(), base.Add(-8*time.Minute))
	require.NoError(t, s.AckDelegateReply(ctx, rLegacyNull.ID, base.Add(-7*time.Minute), ""))
	got, err = s.GetDelegatePendingReply(ctx, rLegacyNull.ID)
	require.NoError(t, err)
	assert.Equal(t, store.DelegateReplyStateAcknowledged, got.State)
	assert.Equal(t, "", got.AckReason)

	// 4. Revoked row is NEVER overwritten by completed or dismissed.
	rRevoked := enqueue(uuid.NewString(), base.Add(-store.DefaultDelegatePendingReplyTTL-time.Hour))
	_, _, err = s.SweepDelegateReplies(ctx, del.ID, base, store.DefaultDelegatePendingReplyTTL, store.DefaultDelegateSettledReplyRetention)
	require.NoError(t, err)
	err = s.AckDelegateReply(ctx, rRevoked.ID, base, store.DelegateReplyAckReasonCompleted)
	assert.True(t, errors.Is(err, store.ErrNotFound))
	err = s.AckDelegateReply(ctx, rRevoked.ID, base, store.DelegateReplyAckReasonDismissed)
	assert.True(t, errors.Is(err, store.ErrNotFound))
	got, err = s.GetDelegatePendingReply(ctx, rRevoked.ID)
	require.NoError(t, err)
	assert.Equal(t, store.DelegateReplyStateRevoked, got.State)
	assert.Equal(t, "", got.AckReason)

	// Invalid reason rejected.
	err = s.AckDelegateReply(ctx, rLegacyNull.ID, base, "bogus")
	assert.True(t, errors.Is(err, store.ErrInvalidInput))

	// 5. Concurrent race between completed and dismissed: whichever commits first
	// wins cleanly without corrupting state; completed preserves first_completed_at.
	for i := 0; i < 8; i++ {
		rRace := enqueue(uuid.NewString(), base.Add(-time.Duration(300+i)*time.Second))
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			_ = s.AckDelegateReply(ctx, rRace.ID, base, store.DelegateReplyAckReasonCompleted)
		}()
		go func() {
			defer wg.Done()
			_ = s.AckDelegateReply(ctx, rRace.ID, base, store.DelegateReplyAckReasonDismissed)
		}()
		wg.Wait()
		gotRace, gErr := s.GetDelegatePendingReply(ctx, rRace.ID)
		require.NoError(t, gErr)
		assert.Equal(t, store.DelegateReplyStateAcknowledged, gotRace.State)
		assert.Contains(t, []string{store.DelegateReplyAckReasonCompleted, store.DelegateReplyAckReasonDismissed}, gotRace.AckReason)
		if gotRace.AckReason == store.DelegateReplyAckReasonCompleted {
			assert.NotNil(t, gotRace.FirstCompletedAt, "completed winner must persist first_completed_at")
		} else {
			assert.Nil(t, gotRace.FirstCompletedAt, "dismissed winner must not set first_completed_at")
		}
	}

	// 6. ListDelegateCompletedReplies: explicit completed only, newest first with stable ID tie-break, respects since & limit.
	sameTS := base.Add(-2 * time.Minute)
	lowID := "00000000-0000-4000-8000-000000000001"
	highID := "00000000-0000-4000-8000-000000000002"
	rLow := enqueue(lowID, sameTS)
	rHigh := enqueue(highID, sameTS)
	rNewest := enqueue(uuid.NewString(), base.Add(-1*time.Minute))
	rStillPending := enqueue(uuid.NewString(), base)
	// Enqueue and ack the >7d old row last so a subsequent enqueue's TTL sweep
	// does not expire it while still pending.
	rOldOutsideWindow := enqueue(uuid.NewString(), base.Add(-8*24*time.Hour))

	require.NoError(t, s.AckDelegateReply(ctx, rLow.ID, base, store.DelegateReplyAckReasonCompleted))
	require.NoError(t, s.AckDelegateReply(ctx, rHigh.ID, base, store.DelegateReplyAckReasonCompleted))
	require.NoError(t, s.AckDelegateReply(ctx, rNewest.ID, base, store.DelegateReplyAckReasonCompleted))
	require.NoError(t, s.AckDelegateReply(ctx, rOldOutsideWindow.ID, base, store.DelegateReplyAckReasonCompleted))
	_ = rStillPending

	completed, err := s.ListDelegateCompletedReplies(ctx, del.ID, base.Add(-7*24*time.Hour), 30)
	require.NoError(t, err)
	// rNewest, rHigh, rLow, rCompThenDismiss (plus any completed winners from rRace).
	require.GreaterOrEqual(t, len(completed), 4, "completed replies within 7d window must include rCompThenDismiss")
	assert.Equal(t, rNewest.ID, completed[0].ID)
	assert.Equal(t, rHigh.ID, completed[1].ID, "equal created_at must tie-break by ID DESC")
	assert.Equal(t, rLow.ID, completed[2].ID)
	var foundCompThenDismiss bool
	for _, c := range completed {
		if c.ID == rCompThenDismiss.ID {
			foundCompThenDismiss = true
		}
		assert.NotEqual(t, rDismissedOnly.ID, c.ID)
		assert.NotEqual(t, rDismissThenComp.ID, c.ID)
		assert.NotEqual(t, rLegacyNull.ID, c.ID)
		assert.NotEqual(t, rOldOutsideWindow.ID, c.ID)
	}
	assert.True(t, foundCompThenDismiss, "completed->dismissed row must remain in completed list")

	// Limit respected.
	capped, err := s.ListDelegateCompletedReplies(ctx, del.ID, base.Add(-7*24*time.Hour), 2)
	require.NoError(t, err)
	require.Len(t, capped, 2)
	assert.Equal(t, rNewest.ID, capped[0].ID)
	assert.Equal(t, rHigh.ID, capped[1].ID)
}

func TestPersonalDelegateStore_BulkDismissAndClearPlayed(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	s := NewCompositeStore(client)

	aliceID := uuid.NewString()
	bobID := uuid.NewString()
	delAlice, err := s.GetOrCreatePersonalDelegate(ctx, aliceID)
	require.NoError(t, err)
	delBob, err := s.GetOrCreatePersonalDelegate(ctx, bobID)
	require.NoError(t, err)

	convAlice := uuid.NewString()
	convBob := uuid.NewString()
	agentID := uuid.NewString()
	base := time.Now().UTC().Truncate(time.Microsecond)

	enqueue := func(delID, ownerID, convID string, createdAt time.Time) *store.DelegatePendingReply {
		r := &store.DelegatePendingReply{
			DelegateID:      delID,
			OwnerUserID:     ownerID,
			ConversationID:  convID,
			MessageID:       uuid.NewString(),
			SenderAgentID:   agentID,
			SenderAgentSlug: "agent-a",
			CreatedAt:       createdAt,
		}
		require.NoError(t, s.EnqueueDelegateReply(ctx, r, 100))
		return r
	}

	// Enqueue 3 replies for Alice and 1 for Bob.
	r1 := enqueue(delAlice.ID, aliceID, convAlice, base.Add(-5*time.Minute))
	r2 := enqueue(delAlice.ID, aliceID, convAlice, base.Add(-4*time.Minute))
	r3 := enqueue(delAlice.ID, aliceID, convAlice, base.Add(-3*time.Minute))
	rBob := enqueue(delBob.ID, bobID, convBob, base.Add(-3*time.Minute))

	assert.Greater(t, r1.CreatedRevision, int64(0))
	assert.Greater(t, r2.CreatedRevision, r1.CreatedRevision)
	assert.Greater(t, r3.CreatedRevision, r2.CreatedRevision)

	// Capture snapshot revision at r3.
	delSnap, err := s.GetPersonalDelegateByOwner(ctx, aliceID)
	require.NoError(t, err)
	asOfRev := delSnap.ReplyStateRevision
	assert.Equal(t, r3.CreatedRevision, asOfRev)

	// Concurrent first completion of r2 before bulk dismiss commits.
	compAt := base.Add(-2 * time.Minute)
	compRes, err := s.AckDelegateReplyWithResult(ctx, r2.ID, compAt, store.DelegateReplyAckReasonCompleted)
	require.NoError(t, err)
	assert.Equal(t, store.DelegateReplyAckOutcomeCompleted, compRes.Outcome)

	// Fresh arrival r4 AFTER snapshot revision.
	r4 := enqueue(delAlice.ID, aliceID, convAlice, base.Add(-1*time.Minute))
	assert.Greater(t, r4.CreatedRevision, asOfRev)

	// Snapshot bulk dismiss at asOfRev (even passing Bob's ID in KnownReplyIDs).
	bulkRes, err := s.BulkDismissDelegateReplies(ctx, store.BulkDismissDelegateRepliesInput{
		OwnerUserID:   aliceID,
		DelegateID:    delAlice.ID,
		AsOfRevision:  asOfRev,
		KnownReplyIDs: []string{r1.ID, r2.ID, rBob.ID}, // r3 is offscreen/unlisted, still <= asOfRev
		At:            base,
	})
	require.NoError(t, err)
	assert.Greater(t, bulkRes.Revision, r4.CreatedRevision)
	assert.ElementsMatch(t, []string{r1.ID, r3.ID}, bulkRes.DismissedIDs, "offscreen r3 <= asOfRev must be dismissed; later arrival r4 must be protected")
	assert.ElementsMatch(t, []string{r1.MessageID, r3.MessageID}, bulkRes.DismissedMessageIDs)
	assert.Equal(t, []string{r2.ID}, bulkRes.AlreadyCompletedIDs, "concurrently completed r2 must be preserved")
	assert.Equal(t, []string{r2.MessageID}, bulkRes.AlreadyCompletedMessageIDs)

	// Verify r4 and Bob's reply remain pending.
	alicePending, err := s.ListDelegatePendingReplies(ctx, delAlice.ID, 100)
	require.NoError(t, err)
	require.Len(t, alicePending, 1)
	assert.Equal(t, r4.ID, alicePending[0].ID)

	bobPending, err := s.ListDelegatePendingReplies(ctx, delBob.ID, 100)
	require.NoError(t, err)
	require.Len(t, bobPending, 1)
	assert.Equal(t, rBob.ID, bobPending[0].ID)

	// Retry of identical snapshot is idempotent and does not bump revision or touch r4.
	retryRes, err := s.BulkDismissDelegateReplies(ctx, store.BulkDismissDelegateRepliesInput{
		OwnerUserID:   aliceID,
		DelegateID:    delAlice.ID,
		AsOfRevision:  asOfRev,
		KnownReplyIDs: []string{r1.ID, r2.ID},
		At:            base.Add(time.Second),
	})
	require.NoError(t, err)
	assert.Equal(t, bulkRes.Revision, retryRes.Revision)
	assert.Empty(t, retryRes.DismissedIDs)
	assert.Equal(t, []string{r2.ID}, retryRes.AlreadyCompletedIDs)
	assert.Equal(t, []string{r1.ID}, retryRes.AlreadyDismissedIDs)

	// ClearPlayed snapshot at bulkRes.Revision: clears r2, leaves r4 (pending) untouched.
	// First enqueue and complete r5 AFTER bulkRes.Revision to verify snapshot boundary protects r5.
	r5 := enqueue(delAlice.ID, aliceID, convAlice, base.Add(2*time.Second))
	_, err = s.AckDelegateReplyWithResult(ctx, r5.ID, base.Add(3*time.Second), store.DelegateReplyAckReasonCompleted)
	require.NoError(t, err)

	clearRes, err := s.ClearPlayedDelegateReplies(ctx, store.ClearPlayedDelegateRepliesInput{
		OwnerUserID:  aliceID,
		DelegateID:   delAlice.ID,
		AsOfRevision: bulkRes.Revision,
		At:           base.Add(4 * time.Second),
	})
	require.NoError(t, err)
	assert.Equal(t, []string{r2.ID}, clearRes.ClearedIDs, "only completed rows with updated_revision <= asOfRevision cleared")
	assert.Equal(t, []string{r2.MessageID}, clearRes.ClearedMessageIDs)

	// ListDelegateCompletedReplies now excludes r2, keeps r5.
	completed, err := s.ListDelegateCompletedReplies(ctx, delAlice.ID, base.Add(-time.Hour), 30)
	require.NoError(t, err)
	require.Len(t, completed, 1)
	assert.Equal(t, r5.ID, completed[0].ID)

	// Recall still sees r2 with FirstCompletedAt intact!
	recallRows, err := s.ListDelegateRepliesForRecall(ctx, delAlice.ID, "", base.Add(-time.Hour), 30)
	require.NoError(t, err)
	var foundR2 *store.DelegatePendingReply
	for i := range recallRows {
		if recallRows[i].ID == r2.ID {
			foundR2 = &recallRows[i]
			break
		}
	}
	require.NotNil(t, foundR2)
	require.NotNil(t, foundR2.FirstCompletedAt)
	assert.True(t, foundR2.FirstCompletedAt.Equal(compAt))
	require.NotNil(t, foundR2.VoiceHistoryClearedAt)
	assert.Equal(t, store.DelegateReplyAckReasonCompleted, foundR2.AckReason)

	// Pending r4 still intact after ClearPlayed.
	alicePending, err = s.ListDelegatePendingReplies(ctx, delAlice.ID, 100)
	require.NoError(t, err)
	require.Len(t, alicePending, 1)
	assert.Equal(t, r4.ID, alicePending[0].ID)
}

func TestPersonalDelegateStore_AckRaceNoPhantomRevisionAndConcurrentBatchRereads(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	s := NewCompositeStore(client)

	ownerID := uuid.NewString()
	del, err := s.GetOrCreatePersonalDelegate(ctx, ownerID)
	require.NoError(t, err)
	convID := uuid.NewString()
	agentID := uuid.NewString()
	base := time.Now().UTC().Truncate(time.Microsecond)

	enqueue := func(offset time.Duration) *store.DelegatePendingReply {
		r := &store.DelegatePendingReply{
			DelegateID:      del.ID,
			OwnerUserID:     ownerID,
			ConversationID:  convID,
			MessageID:       uuid.NewString(),
			SenderAgentID:   agentID,
			SenderAgentSlug: "agent-a",
			CreatedAt:       base.Add(offset),
		}
		require.NoError(t, s.EnqueueDelegateReply(ctx, r, 100))
		return r
	}

	// 1. AckDelegateReplyWithResult n==0 path: when the conditional UPDATE
	//    affects 0 rows, the uncommitted revision bump is rolled back and the
	//    persisted revision (never phantom R+1) is returned.
	rAckRace := enqueue(-5 * time.Minute)
	delBefore, err := s.GetPersonalDelegateByOwner(ctx, ownerID)
	require.NoError(t, err)
	preRev := delBefore.ReplyStateRevision

	rAckUID := uuid.MustParse(rAckRace.ID)
	s.PersonalDelegateStore.testBeforeAckUpdate = func(txClient *ent.Client) {
		s.PersonalDelegateStore.testBeforeAckUpdate = nil
		_, uErr := txClient.DelegatePendingReply.UpdateOneID(rAckUID).
			SetState(delegatependingreply.StateAcknowledged).
			SetAckReason(store.DelegateReplyAckReasonCompleted).
			SetFirstCompletedAt(base).
			Save(ctx)
		require.NoError(t, uErr)
	}
	raceRes, err := s.AckDelegateReplyWithResult(ctx, rAckRace.ID, base.Add(time.Second), store.DelegateReplyAckReasonDismissed)
	require.NoError(t, err)
	assert.False(t, raceRes.Mutated)
	delAfter, err := s.GetPersonalDelegateByOwner(ctx, ownerID)
	require.NoError(t, err)
	assert.Equal(t, preRev, delAfter.ReplyStateRevision, "uncommitted revision bump must be rolled back on n==0")
	assert.Equal(t, preRev, raceRes.Revision, "n==0 result must return persisted revision, never phantom R+1")

	// 2. BulkDismissDelegateReplies concurrent re-read branch (updatedTotal != len(toDismissRows)).
	rBulk1 := enqueue(-4 * time.Minute)
	rBulk2 := enqueue(-3 * time.Minute)
	rBulk2UID := uuid.MustParse(rBulk2.ID)
	s.PersonalDelegateStore.testBeforeBulkUpdate = func(txClient *ent.Client) {
		s.PersonalDelegateStore.testBeforeBulkUpdate = nil
		_, uErr := txClient.DelegatePendingReply.UpdateOneID(rBulk2UID).
			SetState(delegatependingreply.StateAcknowledged).
			SetAckReason(store.DelegateReplyAckReasonCompleted).
			SetFirstCompletedAt(base).
			Save(ctx)
		require.NoError(t, uErr)
	}
	bulkRes, err := s.BulkDismissDelegateReplies(ctx, store.BulkDismissDelegateRepliesInput{
		OwnerUserID:  ownerID,
		DelegateID:   del.ID,
		AsOfRevision: rBulk2.CreatedRevision,
		At:           base,
	})
	require.NoError(t, err)
	assert.Contains(t, bulkRes.DismissedIDs, rBulk1.ID)
	assert.NotContains(t, bulkRes.DismissedIDs, rBulk2.ID)
	assert.Equal(t, []string{rBulk2.ID}, bulkRes.AlreadyCompletedIDs)

	// 3. ClearPlayedDelegateReplies concurrent re-read branch (n != len(candidates)).
	rClr1 := enqueue(-2 * time.Minute)
	rClr2 := enqueue(-1 * time.Minute)
	_, err = s.AckDelegateReplyWithResult(ctx, rClr1.ID, base, store.DelegateReplyAckReasonCompleted)
	require.NoError(t, err)
	clr2Ack, err := s.AckDelegateReplyWithResult(ctx, rClr2.ID, base, store.DelegateReplyAckReasonCompleted)
	require.NoError(t, err)
	rClr2UID := uuid.MustParse(rClr2.ID)
	s.PersonalDelegateStore.testBeforeClearUpdate = func(txClient *ent.Client) {
		s.PersonalDelegateStore.testBeforeClearUpdate = nil
		_, uErr := txClient.DelegatePendingReply.UpdateOneID(rClr2UID).
			SetVoiceHistoryClearedAt(base).
			Save(ctx)
		require.NoError(t, uErr)
	}
	clrRes, err := s.ClearPlayedDelegateReplies(ctx, store.ClearPlayedDelegateRepliesInput{
		OwnerUserID:  ownerID,
		DelegateID:   del.ID,
		AsOfRevision: clr2Ack.Revision,
		At:           base.Add(time.Second),
	})
	require.NoError(t, err)
	assert.Contains(t, clrRes.ClearedIDs, rClr1.ID)
	assert.NotContains(t, clrRes.ClearedIDs, rClr2.ID)
}

func TestPersonalDelegateStore_MarkDelegateRepliesRecapped(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	s := NewPersonalDelegateStore(client)

	ownerID := uuid.NewString()
	del, err := s.GetOrCreatePersonalDelegate(ctx, ownerID)
	require.NoError(t, err)

	base := time.Now().UTC().Truncate(time.Microsecond)
	convID := uuid.NewString()
	agentID := uuid.NewString()

	enqueue := func(at time.Time) *store.DelegatePendingReply {
		r := &store.DelegatePendingReply{
			ID:              uuid.NewString(),
			DelegateID:      del.ID,
			OwnerUserID:     ownerID,
			ConversationID:  convID,
			MessageID:       uuid.NewString(),
			SenderAgentID:   agentID,
			SenderAgentSlug: "garden-planner",
			CreatedAt:       at,
		}
		require.NoError(t, s.EnqueueDelegateReply(ctx, r, 100))
		return r
	}

	rPending := enqueue(base.Add(-4 * time.Minute))
	rPresented := enqueue(base.Add(-3 * time.Minute))
	require.NoError(t, s.MarkDelegateReplyPresented(ctx, rPresented.ID, base.Add(-2*time.Minute)))
	rStopped := enqueue(base.Add(-2 * time.Minute))
	rAcked := enqueue(base.Add(-1 * time.Minute))
	require.NoError(t, s.AckDelegateReply(ctx, rAcked.ID, base, store.DelegateReplyAckReasonCompleted))

	// Invalid outcome rejected.
	_, err = s.MarkDelegateRepliesRecapped(ctx, []string{rPending.ID}, base, "invalid")
	assert.True(t, errors.Is(err, store.ErrInvalidInput))

	// Empty list is a no-op.
	n, err := s.MarkDelegateRepliesRecapped(ctx, nil, base, store.DelegateReplyRecapOutcomeCompleted)
	require.NoError(t, err)
	assert.Equal(t, 0, n)

	// Mark pending + presented + already-acked: only active rows updated, state & ack_reason untouched.
	recapTime := base.Add(10 * time.Second)
	n, err = s.MarkDelegateRepliesRecapped(ctx, []string{rPending.ID, rPresented.ID, rAcked.ID, rPending.ID}, recapTime, store.DelegateReplyRecapOutcomeCompleted)
	require.NoError(t, err)
	assert.Equal(t, 2, n)

	// Idempotent retry: recapped_at already set -> 0 rows updated, outcome preserved.
	n, err = s.MarkDelegateRepliesRecapped(ctx, []string{rPending.ID, rPresented.ID}, recapTime.Add(time.Minute), store.DelegateReplyRecapOutcomeStopped)
	require.NoError(t, err)
	assert.Equal(t, 0, n)

	// Explicit stopped outcome recorded separately.
	n, err = s.MarkDelegateRepliesRecapped(ctx, []string{rStopped.ID}, recapTime, store.DelegateReplyRecapOutcomeStopped)
	require.NoError(t, err)
	assert.Equal(t, 1, n)

	// ListDelegatePendingReplies still returns all 3 active rows with recapped_at & recap_outcome populated.
	listed, err := s.ListDelegatePendingReplies(ctx, del.ID, 50)
	require.NoError(t, err)
	require.Len(t, listed, 3)

	byID := make(map[string]store.DelegatePendingReply, len(listed))
	for _, r := range listed {
		byID[r.ID] = r
	}
	assert.Equal(t, store.DelegateReplyStatePending, byID[rPending.ID].State)
	assert.Equal(t, "", byID[rPending.ID].AckReason)
	require.NotNil(t, byID[rPending.ID].RecappedAt)
	assert.Equal(t, store.DelegateReplyRecapOutcomeCompleted, byID[rPending.ID].RecapOutcome)

	assert.Equal(t, store.DelegateReplyStatePresented, byID[rPresented.ID].State)
	require.NotNil(t, byID[rPresented.ID].RecappedAt)
	assert.Equal(t, store.DelegateReplyRecapOutcomeCompleted, byID[rPresented.ID].RecapOutcome)

	assert.Equal(t, store.DelegateReplyStatePending, byID[rStopped.ID].State)
	require.NotNil(t, byID[rStopped.ID].RecappedAt)
	assert.Equal(t, store.DelegateReplyRecapOutcomeStopped, byID[rStopped.ID].RecapOutcome)

	// MarkDelegateReplyPresented preserves recapped_at and recap_outcome.
	require.NoError(t, s.MarkDelegateReplyPresented(ctx, rPending.ID, recapTime.Add(5*time.Second)))
	gotPending, err := s.GetDelegatePendingReply(ctx, rPending.ID)
	require.NoError(t, err)
	assert.Equal(t, store.DelegateReplyStatePresented, gotPending.State)
	require.NotNil(t, gotPending.RecappedAt)
	assert.Equal(t, store.DelegateReplyRecapOutcomeCompleted, gotPending.RecapOutcome)

	// Acknowledged row was not touched by MarkDelegateRepliesRecapped.
	gotAcked, err := s.GetDelegatePendingReply(ctx, rAcked.ID)
	require.NoError(t, err)
	assert.Nil(t, gotAcked.RecappedAt)
	assert.Equal(t, "", gotAcked.RecapOutcome)

	// Recapped-only rows do NOT appear in ListDelegateCompletedReplies.
	completed, err := s.ListDelegateCompletedReplies(ctx, del.ID, base.Add(-time.Hour), 30)
	require.NoError(t, err)
	require.Len(t, completed, 1)
	assert.Equal(t, rAcked.ID, completed[0].ID)
}
