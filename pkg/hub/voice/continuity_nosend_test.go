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

package voice

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
)

type noSendFixture struct {
	h        *Handler
	rec      *SessionRecord
	snap     AuthSnapshot
	st       ContinuityStore
	userID   string
	contID   string
	epoch    int64
	token    string
	commitFn func(reqID string) store.VoiceSendIntent
}

func newNoSendFixture(t *testing.T) *noSendFixture {
	t.Helper()
	ctx := context.Background()
	st := entadapter.NewCompositeStore(enttest.NewClient(t)).VoiceContinuity()
	userID := uuid.NewString()
	cont, err := st.AttachOrCreateContinuation(ctx, userID, "", "vd_a", "hub-a", time.Hour)
	require.NoError(t, err)
	rec := &SessionRecord{SessionID: "sess", OwnerUserID: userID}
	rec.continuityState().Set(cont.Continuation, false)
	f := &noSendFixture{
		h:      &Handler{cfg: Config{ContinuityStore: st}},
		rec:    rec,
		snap:   AuthSnapshot{UserID: userID},
		st:     st,
		userID: userID,
		contID: cont.Continuation.ID,
		epoch:  cont.Continuation.TransportEpoch,
		token:  cont.Continuation.ContinuationToken,
	}
	f.commitFn = func(reqID string) store.VoiceSendIntent {
		it, err := st.CommitSendIntent(ctx, store.CommitSendIntentInput{
			OwnerUserID:     userID,
			ContinuationID:  f.contID,
			RequestID:       reqID,
			OwnerGeneration: f.epoch,
			ReconcileWindow: 30 * time.Second,
		})
		require.NoError(t, err)
		return it
	}
	return f
}

func (f *noSendFixture) stage(t *testing.T, reqID string) store.VoiceSendIntentStage {
	t.Helper()
	got, err := f.st.GetSendIntent(context.Background(), f.userID, reqID)
	require.NoError(t, err)
	return got.Stage
}

// A read-only turn that finishes after a resume bumped transport_epoch must
// still persist its no-send settlement.
func TestSettleNonDispatchedTurn_PersistsAfterResumeEpochBump(t *testing.T) {
	f := newNoSendFixture(t)
	f.commitFn("req_readonly")

	re, err := f.st.AttachOrCreateContinuation(context.Background(), f.userID, f.token, "vd_a", "hub-a", time.Hour)
	require.NoError(t, err)
	require.Greater(t, re.Continuation.TransportEpoch, f.epoch)
	f.rec.continuityState().Set(re.Continuation, true)

	f.h.settleNonDispatchedTurn(context.Background(), f.rec, f.snap, "req_readonly")
	assert.Equal(t, store.VoiceSendIntentDenied, f.stage(t, "req_readonly"))
}

// Teardown cancelling the connection context must not drop the settlement of a
// turn that already finished without dispatching.
func TestSettleNonDispatchedTurn_PersistsWhenConnContextCancelled(t *testing.T) {
	f := newNoSendFixture(t)
	f.commitFn("req_readonly")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	f.h.settleNonDispatchedTurn(ctx, f.rec, f.snap, "req_readonly")
	assert.Equal(t, store.VoiceSendIntentDenied, f.stage(t, "req_readonly"))
}

// Settlement and the dispatch claim race on the same committed row: exactly one
// wins, and a settlement never overwrites a claimed (possibly sent) intent.
func TestSettleNonDispatchedTurn_NeverOverwritesDispatchClaim(t *testing.T) {
	f := newNoSendFixture(t)
	ctx := context.Background()
	f.commitFn("req_claimed")
	_, won, err := f.st.ClaimIntentForDispatch(ctx, f.userID, "req_claimed", f.epoch, store.VoiceSendIntentTarget{AgentSlug: "atlas"})
	require.NoError(t, err)
	require.True(t, won)
	f.h.settleNonDispatchedTurn(ctx, f.rec, f.snap, "req_claimed")
	assert.Equal(t, store.VoiceSendIntentDispatching, f.stage(t, "req_claimed"))

	f.commitFn("req_settled_first")
	f.h.settleNonDispatchedTurn(ctx, f.rec, f.snap, "req_settled_first")
	_, won, err = f.st.ClaimIntentForDispatch(ctx, f.userID, "req_settled_first", f.epoch, store.VoiceSendIntentTarget{AgentSlug: "atlas"})
	require.NoError(t, err)
	assert.False(t, won, "no dispatch after a non-send settlement: zero resend")
}

// A read-only turn settles only its own request; an older unresolved send is
// untouched and still ages to unconfirmed at its deadline.
func TestSettleNonDispatchedTurn_LeavesOlderUnresolvedSend(t *testing.T) {
	f := newNoSendFixture(t)
	ctx := context.Background()
	older := f.commitFn("req_older_send")
	_, won, err := f.st.ClaimIntentForDispatch(ctx, f.userID, "req_older_send", f.epoch, store.VoiceSendIntentTarget{AgentSlug: "atlas"})
	require.NoError(t, err)
	require.True(t, won)
	f.commitFn("req_readonly")

	f.h.settleNonDispatchedTurn(ctx, f.rec, f.snap, "req_readonly")
	assert.Equal(t, store.VoiceSendIntentDenied, f.stage(t, "req_readonly"))
	assert.Equal(t, store.VoiceSendIntentDispatching, f.stage(t, "req_older_send"))

	unresolved, err := f.st.ListUnresolvedSendIntents(ctx, f.userID, 10)
	require.NoError(t, err)
	require.Len(t, unresolved, 1)
	assert.Equal(t, older.RequestID, unresolved[0].RequestID)
}
