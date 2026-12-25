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

	"github.com/GoogleCloudPlatform/scion/pkg/ent/delegatependingreply"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
)

func newPresentedAfterAckReply(t *testing.T, s store.Store, delegateID, owner string) *store.DelegatePendingReply {
	t.Helper()
	r := &store.DelegatePendingReply{
		DelegateID:      delegateID,
		OwnerUserID:     owner,
		ConversationID:  uuid.NewString(),
		MessageID:       uuid.NewString(),
		SenderAgentID:   uuid.NewString(),
		SenderAgentSlug: "agent-a",
		ProjectID:       uuid.NewString(),
		CreatedAt:       time.Now().UTC().Truncate(time.Microsecond),
	}
	require.NoError(t, s.EnqueueDelegateReply(context.Background(), r, 10))
	return r
}

func TestMarkDelegateReplyPresented_AfterAck(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	s := NewCompositeStore(client)
	owner := uuid.NewString()
	del, err := s.GetOrCreatePersonalDelegate(ctx, owner)
	require.NoError(t, err)

	for _, reason := range []string{store.DelegateReplyAckReasonCompleted, store.DelegateReplyAckReasonDismissed} {
		t.Run(reason, func(t *testing.T) {
			r := newPresentedAfterAckReply(t, s, del.ID, owner)
			ackAt := time.Now().UTC().Truncate(time.Microsecond)
			require.NoError(t, s.AckDelegateReply(ctx, r.ID, ackAt, reason))
			before, err := s.GetDelegatePendingReply(ctx, r.ID)
			require.NoError(t, err)

			// Late and duplicate presented writes are no-op successes.
			for i := 0; i < 3; i++ {
				require.NoError(t, s.MarkDelegateReplyPresented(ctx, r.ID, ackAt.Add(time.Duration(i+1)*time.Second)))
			}

			after, err := s.GetDelegatePendingReply(ctx, r.ID)
			require.NoError(t, err)
			assert.Equal(t, store.DelegateReplyStateAcknowledged, after.State)
			assert.Equal(t, reason, after.AckReason)
			assert.Equal(t, before.PresentedAt, after.PresentedAt)
			assert.Equal(t, before.AcknowledgedAt, after.AcknowledgedAt)
			assert.Equal(t, before.UpdatedRevision, after.UpdatedRevision)

			// Reconnect: the settled reply is never replayed as pending.
			pending, err := s.ListDelegatePendingReplies(ctx, del.ID, 10)
			require.NoError(t, err)
			for _, p := range pending {
				assert.NotEqual(t, r.ID, p.ID, "settled reply reappeared as pending")
			}
		})
	}
}

func TestMarkDelegateReplyPresented_DuplicateIdempotent(t *testing.T) {
	ctx := context.Background()
	s := NewCompositeStore(enttest.NewClient(t))
	owner := uuid.NewString()
	del, err := s.GetOrCreatePersonalDelegate(ctx, owner)
	require.NoError(t, err)
	r := newPresentedAfterAckReply(t, s, del.ID, owner)

	at := time.Now().UTC().Truncate(time.Microsecond)
	require.NoError(t, s.MarkDelegateReplyPresented(ctx, r.ID, at))
	require.NoError(t, s.MarkDelegateReplyPresented(ctx, r.ID, at.Add(time.Second)))
	got, err := s.GetDelegatePendingReply(ctx, r.ID)
	require.NoError(t, err)
	assert.Equal(t, store.DelegateReplyStatePresented, got.State)
	require.NotNil(t, got.PresentedAt)
	assert.True(t, got.PresentedAt.Equal(at), "duplicate write must keep first presented_at")
}

func TestMarkDelegateReplyPresented_NeverCompletedAndStorageErrorsVisible(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	s := NewCompositeStore(client)
	owner := uuid.NewString()
	del, err := s.GetOrCreatePersonalDelegate(ctx, owner)
	require.NoError(t, err)

	// Revoked (expired unheard): never completed, so no false success.
	r := newPresentedAfterAckReply(t, s, del.ID, owner)
	uid, err := parseUUID(r.ID)
	require.NoError(t, err)
	_, err = client.DelegatePendingReply.UpdateOneID(uid).SetState(delegatependingreply.StateRevoked).Save(ctx)
	require.NoError(t, err)
	assert.ErrorIs(t, s.MarkDelegateReplyPresented(ctx, r.ID, time.Now()), store.ErrNotFound)
	got, err := s.GetDelegatePendingReply(ctx, r.ID)
	require.NoError(t, err)
	assert.Equal(t, store.DelegateReplyStateRevoked, got.State)

	// Unknown reply.
	assert.ErrorIs(t, s.MarkDelegateReplyPresented(ctx, uuid.NewString(), time.Now()), store.ErrNotFound)

	// Genuine storage failure surfaces and is not mapped to success.
	live := newPresentedAfterAckReply(t, s, del.ID, owner)
	require.NoError(t, client.Close())
	err = s.MarkDelegateReplyPresented(ctx, live.ID, time.Now())
	require.Error(t, err)
	assert.NotErrorIs(t, err, store.ErrNotFound)
}
