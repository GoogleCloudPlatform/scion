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
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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
	require.NoError(t, s.AckDelegateReply(ctx, r1.ID, t0.Add(5*time.Second)))
	require.NoError(t, s.AckDelegateReply(ctx, r1.ID, t0.Add(6*time.Second))) // idempotent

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
	require.NoError(t, s.AckDelegateReply(ctx, oldAck.ID, now.Add(-store.DefaultDelegateSettledReplyRetention)))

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
