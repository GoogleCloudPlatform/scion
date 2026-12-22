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

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
)

func TestPersonalDelegateStore_ListDelegateRepliesForRecall(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	s := NewCompositeStore(client)

	ownerID := uuid.NewString()
	del, err := s.GetOrCreatePersonalDelegate(ctx, ownerID)
	require.NoError(t, err)
	otherDel, err := s.GetOrCreatePersonalDelegate(ctx, uuid.NewString())
	require.NoError(t, err)

	convID := uuid.NewString()
	agentA, agentB := uuid.NewString(), uuid.NewString()
	base := time.Now().UTC().Truncate(time.Microsecond)

	enqueue := func(d *store.PersonalDelegate, agent string, createdAt time.Time) *store.DelegatePendingReply {
		r := &store.DelegatePendingReply{
			DelegateID: d.ID, OwnerUserID: d.OwnerUserID, ConversationID: convID,
			MessageID: uuid.NewString(), SenderAgentID: agent, SenderAgentSlug: "agent", CreatedAt: createdAt,
		}
		require.NoError(t, s.EnqueueDelegateReply(ctx, r, 100))
		return r
	}

	completed := enqueue(del, agentA, base.Add(-5*time.Hour))
	dismissed := enqueue(del, agentA, base.Add(-4*time.Hour))
	unheard := enqueue(del, agentA, base.Add(-3*time.Hour))
	presented := enqueue(del, agentA, base.Add(-2*time.Hour))
	otherAgent := enqueue(del, agentB, base.Add(-1*time.Hour))
	foreign := enqueue(otherDel, agentA, base.Add(-30*time.Minute))
	require.NoError(t, s.AckDelegateReply(ctx, completed.ID, base, store.DelegateReplyAckReasonCompleted))
	require.NoError(t, s.AckDelegateReply(ctx, dismissed.ID, base, store.DelegateReplyAckReasonDismissed))
	require.NoError(t, s.MarkDelegateReplyPresented(ctx, presented.ID, base))
	_ = unheard

	// Expired-unheard: pending beyond the TTL is swept to revoked with no ack_reason.
	expired := enqueue(del, agentA, base.Add(-store.DefaultDelegatePendingReplyTTL-time.Hour))
	// Enqueue triggers the sweep for this delegate; one more enqueue after the
	// stale row guarantees it ran.
	enqueue(del, agentB, base)
	got, err := s.GetDelegatePendingReply(ctx, expired.ID)
	require.NoError(t, err)
	require.Equal(t, store.DelegateReplyStateRevoked, got.State)
	require.Equal(t, "", got.AckReason)

	since := base.Add(-7 * 24 * time.Hour)
	all, err := s.ListDelegateRepliesForRecall(ctx, del.ID, "", since, 30)
	require.NoError(t, err)
	ids := map[string]string{}
	for _, r := range all {
		ids[r.ID] = r.State + "/" + r.AckReason
		assert.Equal(t, del.ID, r.DelegateID, "must never return another delegate's rows")
	}
	assert.NotContains(t, ids, foreign.ID)
	assert.Equal(t, "acknowledged/completed", ids[completed.ID])
	assert.Equal(t, "acknowledged/dismissed", ids[dismissed.ID])
	assert.Equal(t, "pending/", ids[unheard.ID])
	assert.Equal(t, "presented/", ids[presented.ID])
	assert.Equal(t, "revoked/", ids[expired.ID])
	for i := 1; i < len(all); i++ {
		assert.False(t, all[i].CreatedAt.After(all[i-1].CreatedAt), "newest first")
	}

	onlyA, err := s.ListDelegateRepliesForRecall(ctx, del.ID, agentA, since, 30)
	require.NoError(t, err)
	for _, r := range onlyA {
		assert.Equal(t, agentA, r.SenderAgentID)
	}
	assert.NotContains(t, func() []string {
		var out []string
		for _, r := range onlyA {
			out = append(out, r.ID)
		}
		return out
	}(), otherAgent.ID)

	limited, err := s.ListDelegateRepliesForRecall(ctx, del.ID, "", since, 2)
	require.NoError(t, err)
	assert.Len(t, limited, 2)

	// since excludes older rows.
	recent, err := s.ListDelegateRepliesForRecall(ctx, del.ID, "", base.Add(-90*time.Minute), 30)
	require.NoError(t, err)
	for _, r := range recent {
		assert.False(t, r.CreatedAt.Before(base.Add(-90*time.Minute)))
	}

	// Read-only: states are unchanged by listing.
	after, err := s.GetDelegatePendingReply(ctx, unheard.ID)
	require.NoError(t, err)
	assert.Equal(t, store.DelegateReplyStatePending, after.State)
	assert.Nil(t, after.PresentedAt)

	// Malformed ids fail instead of widening the query.
	_, err = s.ListDelegateRepliesForRecall(ctx, del.ID, "not-a-uuid", since, 30)
	assert.Error(t, err)
}
