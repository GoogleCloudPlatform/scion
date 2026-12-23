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
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/ent/entc"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/voicecontinuation"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/voiceplaybackattempt"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/voicesendintent"
	"github.com/GoogleCloudPlatform/scion/pkg/observability/txdiag"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
)

func newTestVoiceContinuityStore(t *testing.T) (*VoiceContinuityStore, *CompositeStore) {
	t.Helper()
	client := enttest.NewClient(t)
	comp := NewCompositeStore(client)
	return comp.VoiceContinuity(), comp
}

func TestVoiceContinuityStore_AttachOrCreateContinuation_NonOracleAndMonotonicEpoch(t *testing.T) {
	ctx := context.Background()
	st, comp := newTestVoiceContinuityStore(t)

	userA := uuid.NewString()
	userB := uuid.NewString()

	// 1. Missing token mints a fresh continuation with Verified == false.
	res1, err := st.AttachOrCreateContinuation(ctx, userA, "", "vd_tab1", "hub-a", time.Hour)
	require.NoError(t, err)
	assert.False(t, res1.Verified)
	assert.True(t, strings.HasPrefix(res1.Continuation.ContinuationToken, "vc_"))
	assert.Equal(t, int64(1), res1.Continuation.TransportEpoch)
	assert.Equal(t, int64(1), res1.Continuation.Revision)
	assert.Equal(t, "hub-a", res1.Continuation.OwnerHubInstance)
	assert.Equal(t, "vd_tab1", res1.Continuation.ActiveDeviceID)

	// 2. Valid unexpired owner-matched token re-attaches and bumps transport_epoch + revision.
	res2, err := st.AttachOrCreateContinuation(ctx, userA, res1.Continuation.ContinuationToken, "vd_tab1", "hub-b", time.Hour)
	require.NoError(t, err)
	assert.True(t, res2.Verified)
	assert.Equal(t, res1.Continuation.ID, res2.Continuation.ID)
	assert.Equal(t, res1.Continuation.ContinuationToken, res2.Continuation.ContinuationToken)
	assert.Equal(t, int64(2), res2.Continuation.TransportEpoch)
	assert.Equal(t, int64(2), res2.Continuation.Revision)
	assert.Equal(t, "hub-b", res2.Continuation.OwnerHubInstance)

	// 3. Cross-user token produces identical neutral fresh mint (no existence oracle)
	//    and leaves User A's continuation untouched.
	resCross, err := st.AttachOrCreateContinuation(ctx, userB, res1.Continuation.ContinuationToken, "vd_b", "hub-b", time.Hour)
	require.NoError(t, err)
	assert.False(t, resCross.Verified)
	assert.NotEqual(t, res1.Continuation.ID, resCross.Continuation.ID)
	assert.NotEqual(t, res1.Continuation.ContinuationToken, resCross.Continuation.ContinuationToken)
	assert.Equal(t, int64(1), resCross.Continuation.TransportEpoch)

	// User A's continuation is still at epoch 2.
	resA3, err := st.AttachOrCreateContinuation(ctx, userA, res1.Continuation.ContinuationToken, "vd_tab1", "hub-b", time.Hour)
	require.NoError(t, err)
	assert.True(t, resA3.Verified)
	assert.Equal(t, int64(3), resA3.Continuation.TransportEpoch)

	// 4. Unknown token produces identical neutral fresh mint.
	resUnknown, err := st.AttachOrCreateContinuation(ctx, userA, "vc_nonexistent_token", "vd_tab2", "hub-a", time.Hour)
	require.NoError(t, err)
	assert.False(t, resUnknown.Verified)
	assert.Equal(t, int64(1), resUnknown.Continuation.TransportEpoch)

	// 5. Expired token produces identical neutral fresh mint.
	contID := uuid.MustParse(resUnknown.Continuation.ID)
	_, err = comp.client.VoiceContinuation.Update().
		Where(voicecontinuation.ID(contID)).
		SetExpiresAt(time.Now().UTC().Add(-time.Minute)).
		Save(ctx)
	require.NoError(t, err)

	resExpired, err := st.AttachOrCreateContinuation(ctx, userA, resUnknown.Continuation.ContinuationToken, "vd_tab2", "hub-a", time.Hour)
	require.NoError(t, err)
	assert.False(t, resExpired.Verified)
	assert.NotEqual(t, resUnknown.Continuation.ID, resExpired.Continuation.ID)
	assert.Equal(t, int64(1), resExpired.Continuation.TransportEpoch)
}

func TestVoiceContinuityStore_UpdateContinuationFocus_Fenced(t *testing.T) {
	ctx := context.Background()
	st, _ := newTestVoiceContinuityStore(t)

	userA := uuid.NewString()
	res, err := st.AttachOrCreateContinuation(ctx, userA, "", "vd_1", "hub-a", time.Hour)
	require.NoError(t, err)

	convID := uuid.NewString()
	projID := uuid.NewString()

	// Valid epoch + revision succeeds.
	newRev, err := st.UpdateContinuationFocus(ctx, userA, res.Continuation.ID, 1, 1, convID, projID)
	require.NoError(t, err)
	assert.Equal(t, int64(2), newRev)

	// Stale revision fails with ErrVoiceContinuityStale.
	_, err = st.UpdateContinuationFocus(ctx, userA, res.Continuation.ID, 1, 1, uuid.NewString(), "")
	assert.ErrorIs(t, err, store.ErrVoiceContinuityStale)

	// Stale transport_epoch fails with ErrVoiceContinuityStale.
	_, err = st.UpdateContinuationFocus(ctx, userA, res.Continuation.ID, 99, 2, uuid.NewString(), "")
	assert.ErrorIs(t, err, store.ErrVoiceContinuityStale)

	// Re-attaching returns the saved focus fields.
	reattached, err := st.AttachOrCreateContinuation(ctx, userA, res.Continuation.ContinuationToken, "vd_1", "hub-b", time.Hour)
	require.NoError(t, err)
	assert.True(t, reattached.Verified)
	assert.Equal(t, convID, reattached.Continuation.FocusedConversationID)
	assert.Equal(t, projID, reattached.Continuation.FocusedProjectID)
}

func TestVoiceContinuityStore_SendIntent_OpaqueRequestIDsAndConcurrentCAS(t *testing.T) {
	ctx := context.Background()
	st, _ := newTestVoiceContinuityStore(t)

	userA := uuid.NewString()
	userB := uuid.NewString()
	cont, err := st.AttachOrCreateContinuation(ctx, userA, "", "vd_1", "hub-a", time.Hour)
	require.NoError(t, err)

	// C1: Non-UUID opaque request_id formats used by #12555 G3b (drf_*, cmp_req_*)
	// as well as standard UUIDs must all persist and reconcile cleanly.
	reqIDs := []string{
		uuid.NewString(),
		"drf_0123456789abcdef0123456789abcdef",
		"cmp_req_0123456789abcdef01234567",
	}
	for i, reqID := range reqIDs {
		intent, err := st.CommitSendIntent(ctx, store.CommitSendIntentInput{
			OwnerUserID:     userA,
			ContinuationID:  cont.Continuation.ID,
			RequestID:       reqID,
			UtteranceID:     "utt_" + string(rune('a'+i)),
			OwnerGeneration: cont.Continuation.TransportEpoch,
			ReconcileWindow: 30 * time.Second,
		})
		require.NoError(t, err, "request_id=%s", reqID)
		assert.Equal(t, reqID, intent.RequestID)
		assert.Equal(t, store.VoiceSendIntentCommitted, intent.Stage)
		assert.Equal(t, int64(1), intent.Revision)

		// Cross-user lookup must not find User A's intent.
		_, err = st.GetSendIntent(ctx, userB, reqID)
		assert.ErrorIs(t, err, store.ErrNotFound)
	}

	// Concurrent ClaimIntentForDispatch race: 2 goroutines compete, exactly 1 wins.
	raceReqID := reqIDs[1]
	target := store.VoiceSendIntentTarget{
		AgentID:     uuid.NewString(),
		AgentSlug:   "atlas",
		ProjectID:   uuid.NewString(),
		ProjectSlug: "release",
	}
	var winners atomic.Int32
	start := make(chan struct{})
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			claimed, won, claimErr := st.ClaimIntentForDispatch(ctx, userA, raceReqID, cont.Continuation.TransportEpoch, target)
			if claimErr == nil && won {
				winners.Add(1)
				assert.Equal(t, store.VoiceSendIntentDispatching, claimed.Stage)
				assert.Equal(t, "atlas", claimed.TargetAgentSlug)
				assert.Equal(t, "release", claimed.TargetProjectSlug)
			}
		}()
	}
	close(start)
	wg.Wait()
	assert.Equal(t, int32(1), winners.Load(), "exactly one writer must win committed -> dispatching CAS")

	// Stale owner_generation cannot claim a committed intent.
	_, wonStale, err := st.ClaimIntentForDispatch(ctx, userA, reqIDs[0], cont.Continuation.TransportEpoch+1, target)
	require.NoError(t, err)
	assert.False(t, wonStale)
}

func TestVoiceContinuityStore_SendIntent_StagePrecedenceAndGenerationFence(t *testing.T) {
	ctx := context.Background()
	st, _ := newTestVoiceContinuityStore(t)

	userA := uuid.NewString()
	cont, err := st.AttachOrCreateContinuation(ctx, userA, "", "vd_1", "hub-a", time.Hour)
	require.NoError(t, err)

	reqID := "drf_abcdef0123456789abcdef01234567"
	_, err = st.CommitSendIntent(ctx, store.CommitSendIntentInput{
		OwnerUserID:     userA,
		ContinuationID:  cont.Continuation.ID,
		RequestID:       reqID,
		UtteranceID:     "utt_1",
		OwnerGeneration: 1,
		ReconcileWindow: 30 * time.Second,
	})
	require.NoError(t, err)

	// Stale generation cannot settle when RequireOwnerGeneration is set.
	_, ok, err := st.SettleSendIntent(ctx, store.SettleSendIntentInput{
		OwnerUserID:            userA,
		RequestID:              reqID,
		Stage:                  store.VoiceSendIntentUnconfirmed,
		OutcomeReason:          "deadline_exceeded",
		RequireOwnerGeneration: 2,
	})
	require.NoError(t, err)
	assert.False(t, ok)

	// Reconciler (RequireOwnerGeneration == 0) transitions committed -> unconfirmed.
	settled, ok, err := st.SettleSendIntent(ctx, store.SettleSendIntentInput{
		OwnerUserID:   userA,
		RequestID:     reqID,
		Stage:         store.VoiceSendIntentUnconfirmed,
		OutcomeReason: "deadline_exceeded",
	})
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, store.VoiceSendIntentUnconfirmed, settled.Stage)
	require.NotNil(t, settled.SettledAt)

	// Late reconciliation can upgrade unconfirmed -> accepted.
	msgID := uuid.NewString()
	upgraded, ok, err := st.SettleSendIntent(ctx, store.SettleSendIntentInput{
		OwnerUserID:       userA,
		RequestID:         reqID,
		Stage:             store.VoiceSendIntentAccepted,
		MessageID:         msgID,
		TargetAgentSlug:   "atlas",
		TargetProjectSlug: "release",
	})
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, store.VoiceSendIntentAccepted, upgraded.Stage)
	assert.Equal(t, msgID, upgraded.MessageID)

	// Terminal stage (accepted) is never overwritten by failed, denied, or unconfirmed.
	for _, nextStage := range []store.VoiceSendIntentStage{
		store.VoiceSendIntentFailed,
		store.VoiceSendIntentDenied,
		store.VoiceSendIntentUnconfirmed,
	} {
		_, overwritten, err := st.SettleSendIntent(ctx, store.SettleSendIntentInput{
			OwnerUserID: userA,
			RequestID:   reqID,
			Stage:       nextStage,
		})
		require.NoError(t, err)
		assert.False(t, overwritten, "terminal accepted intent must not transition to %s", nextStage)
	}
}

func TestVoiceContinuityStore_PlaybackLease_DBClockTakeoverRenewReleaseAndExpiry(t *testing.T) {
	ctx := context.Background()
	st, _ := newTestVoiceContinuityStore(t)

	userA := uuid.NewString()
	cont, err := st.AttachOrCreateContinuation(ctx, userA, "", "vd_a", "hub-a", time.Hour)
	require.NoError(t, err)

	// 1. Device A claims lease (gen=1).
	c1, err := st.ClaimPlaybackLease(ctx, userA, "vd_a", cont.Continuation.ID, "hub-a", 10*time.Second, true)
	require.NoError(t, err)
	assert.True(t, c1.Acquired)
	assert.Equal(t, int64(1), c1.Generation)
	assert.Greater(t, c1.ExpiresAtMs, int64(0))

	// 2. Device B passive claim (forceTakeover=false) fails while A's lease is live.
	c2, err := st.ClaimPlaybackLease(ctx, userA, "vd_b", "", "hub-b", 10*time.Second, false)
	require.NoError(t, err)
	assert.False(t, c2.Acquired)
	assert.Equal(t, int64(1), c2.Generation)

	// Status reports Owner for A, ActiveElsewhere for B.
	stA, err := st.GetPlaybackLeaseStatus(ctx, userA, "vd_a")
	require.NoError(t, err)
	assert.True(t, stA.Owner)
	assert.False(t, stA.ActiveElsewhere)
	assert.Equal(t, int64(1), stA.Generation)

	stB, err := st.GetPlaybackLeaseStatus(ctx, userA, "vd_b")
	require.NoError(t, err)
	assert.False(t, stB.Owner)
	assert.True(t, stB.ActiveElsewhere)
	assert.Equal(t, int64(1), stB.Generation)

	// 3. Multi-tick renewal on Device A (>= 2 ticks) extends expiry without bumping generation.
	exp1, err := st.RenewPlaybackLease(ctx, userA, "vd_a", 1, 10*time.Second)
	require.NoError(t, err)
	time.Sleep(15 * time.Millisecond)
	exp2, err := st.RenewPlaybackLease(ctx, userA, "vd_a", 1, 10*time.Second)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, exp2, exp1)

	// 4. Device B explicit takeover (forceTakeover=true) bumps generation to 2.
	c3, err := st.ClaimPlaybackLease(ctx, userA, "vd_b", "", "hub-b", 10*time.Second, true)
	require.NoError(t, err)
	assert.True(t, c3.Acquired)
	assert.Equal(t, int64(2), c3.Generation)

	// Device A's gen=1 is now rejected by Verify and Renew.
	okA, err := st.VerifyPlaybackLease(ctx, userA, "vd_a", 1)
	require.NoError(t, err)
	assert.False(t, okA)
	_, err = st.RenewPlaybackLease(ctx, userA, "vd_a", 1, 10*time.Second)
	assert.ErrorIs(t, err, store.ErrVoicePlaybackLeaseLost)

	// 5. Device B releases lease: expires_at_ms zeroed, generation preserved -> next claim gets gen=3.
	require.NoError(t, st.ReleasePlaybackLease(ctx, userA, "vd_b", 2))
	okB, err := st.VerifyPlaybackLease(ctx, userA, "vd_b", 2)
	require.NoError(t, err)
	assert.False(t, okB)

	// 6. Short TTL lease expires in DB time and allows passive claim with gen=4.
	c4, err := st.ClaimPlaybackLease(ctx, userA, "vd_a", "", "hub-a", 60*time.Millisecond, false)
	require.NoError(t, err)
	assert.True(t, c4.Acquired)
	assert.Equal(t, int64(3), c4.Generation)

	time.Sleep(120 * time.Millisecond)
	okExpired, err := st.VerifyPlaybackLease(ctx, userA, "vd_a", 3)
	require.NoError(t, err)
	assert.False(t, okExpired)

	c5, err := st.ClaimPlaybackLease(ctx, userA, "vd_b", "", "hub-b", 10*time.Second, false)
	require.NoError(t, err)
	assert.True(t, c5.Acquired)
	assert.Equal(t, int64(4), c5.Generation)
}

func TestVoiceContinuityStore_PlaybackAttempts_FencedAndReplayOffered(t *testing.T) {
	ctx := context.Background()
	st, _ := newTestVoiceContinuityStore(t)

	userA := uuid.NewString()
	reply1 := uuid.NewString()
	msg1 := uuid.NewString()
	reply2 := uuid.NewString()
	msg2 := uuid.NewString()
	digestID := uuid.NewString()

	// Starting an attempt without a valid lease fails with ErrVoicePlaybackLeaseLost.
	_, err := st.StartPlaybackAttempt(ctx, store.StartPlaybackAttemptInput{
		OwnerUserID:     userA,
		ItemKind:        store.VoicePlaybackItemReply,
		ItemID:          reply1,
		ReplyID:         reply1,
		MessageID:       msg1,
		DeviceID:        "vd_a",
		LeaseGeneration: 1,
	})
	assert.ErrorIs(t, err, store.ErrVoicePlaybackLeaseLost)

	// Claim gen=1 and start reply attempts plus a proactive_digest attempt with nil reply_id/message_id (#12549 Ask 3).
	lease1, err := st.ClaimPlaybackLease(ctx, userA, "vd_a", "", "hub-a", 10*time.Second, true)
	require.NoError(t, err)

	att1, err := st.StartPlaybackAttempt(ctx, store.StartPlaybackAttemptInput{
		OwnerUserID:     userA,
		ItemKind:        store.VoicePlaybackItemReply,
		ItemID:          reply1,
		ReplyID:         reply1,
		MessageID:       msg1,
		DeviceID:        "vd_a",
		LeaseGeneration: lease1.Generation,
	})
	require.NoError(t, err)
	assert.Equal(t, store.VoicePlaybackAttemptStarted, att1.State)
	assert.Equal(t, store.VoicePlaybackItemReply, att1.ItemKind)
	assert.Equal(t, reply1, att1.ItemID)

	att2, err := st.StartPlaybackAttempt(ctx, store.StartPlaybackAttemptInput{
		OwnerUserID:     userA,
		ItemKind:        store.VoicePlaybackItemReply,
		ItemID:          reply2,
		ReplyID:         reply2,
		MessageID:       msg2,
		DeviceID:        "vd_a",
		LeaseGeneration: lease1.Generation,
	})
	require.NoError(t, err)

	attDigest, err := st.StartPlaybackAttempt(ctx, store.StartPlaybackAttemptInput{
		OwnerUserID:     userA,
		ItemKind:        store.VoicePlaybackItemProactiveDigest,
		ItemID:          digestID,
		DeviceID:        "vd_a",
		LeaseGeneration: lease1.Generation,
	})
	require.NoError(t, err)
	assert.Equal(t, store.VoicePlaybackItemProactiveDigest, attDigest.ItemKind)
	assert.Equal(t, digestID, attDigest.ItemID)
	assert.Empty(t, attDigest.ReplyID)
	assert.Empty(t, attDigest.MessageID)

	// Finish att2 as completed; second finish is a no-op (returns false).
	done, err := st.FinishPlaybackAttempt(ctx, userA, att2.ID, store.VoicePlaybackAttemptCompleted)
	require.NoError(t, err)
	assert.True(t, done)
	doneAgain, err := st.FinishPlaybackAttempt(ctx, userA, att2.ID, store.VoicePlaybackAttemptInterrupted)
	require.NoError(t, err)
	assert.False(t, doneAgain)

	// Take over on Device B (gen=2) and abandon stale attempts from gen < 2 (att1 + attDigest).
	lease2, err := st.ClaimPlaybackLease(ctx, userA, "vd_b", "", "hub-b", 10*time.Second, true)
	require.NoError(t, err)
	abandoned, err := st.AbandonStalePlaybackAttempts(ctx, userA, lease2.Generation)
	require.NoError(t, err)
	assert.Equal(t, 2, abandoned)

	// reply1 is offered for replay; reply2 (completed) is not; digestID is offered under proactive_digest.
	replayIDs, err := st.ListReplayOfferedReplyIDs(ctx, userA)
	require.NoError(t, err)
	assert.Equal(t, []string{reply1}, replayIDs)

	digestReplayIDs, err := st.ListReplayOfferedItemIDs(ctx, userA, store.VoicePlaybackItemProactiveDigest)
	require.NoError(t, err)
	assert.Equal(t, []string{digestID}, digestReplayIDs)

	// Completing a new attempt for reply1 removes it from replay-offered list.
	att1Retry, err := st.StartPlaybackAttempt(ctx, store.StartPlaybackAttemptInput{
		OwnerUserID:     userA,
		ItemKind:        store.VoicePlaybackItemReply,
		ItemID:          reply1,
		ReplyID:         reply1,
		MessageID:       msg1,
		DeviceID:        "vd_b",
		LeaseGeneration: lease2.Generation,
	})
	require.NoError(t, err)
	done, err = st.FinishPlaybackAttempt(ctx, userA, att1Retry.ID, store.VoicePlaybackAttemptCompleted)
	require.NoError(t, err)
	assert.True(t, done)

	replayIDs, err = st.ListReplayOfferedReplyIDs(ctx, userA)
	require.NoError(t, err)
	assert.Empty(t, replayIDs)

	// Unknown item_kind is rejected by the allowlist.
	_, err = st.ListReplayOfferedItemIDs(ctx, userA, store.VoicePlaybackItemKind("unknown_kind"))
	assert.Error(t, err)
}

func TestVoiceContinuityStore_PruneAndClearOwner(t *testing.T) {
	ctx := context.Background()
	st, comp := newTestVoiceContinuityStore(t)

	userA := uuid.NewString()
	contProtected, err := st.AttachOrCreateContinuation(ctx, userA, "", "vd_a", "hub-a", time.Hour)
	require.NoError(t, err)
	contExpired, err := st.AttachOrCreateContinuation(ctx, userA, "", "vd_b", "hub-a", time.Hour)
	require.NoError(t, err)

	oldTime := time.Now().UTC().Add(-10 * 24 * time.Hour)

	// Unresolved intent protects contProtected and must NEVER be pruned.
	unresolved, err := st.CommitSendIntent(ctx, store.CommitSendIntentInput{
		OwnerUserID:     userA,
		ContinuationID:  contProtected.Continuation.ID,
		RequestID:       "req_unresolved",
		OwnerGeneration: 1,
	})
	require.NoError(t, err)
	_, err = comp.client.VoiceSendIntent.Update().
		Where(voicesendintent.ID(uuid.MustParse(unresolved.ID))).
		SetUpdatedAt(oldTime).
		Save(ctx)
	require.NoError(t, err)

	// Settled old intent on contExpired SHOULD be pruned along with contExpired.
	settled, err := st.CommitSendIntent(ctx, store.CommitSendIntentInput{
		OwnerUserID:     userA,
		ContinuationID:  contExpired.Continuation.ID,
		RequestID:       "req_settled_old",
		OwnerGeneration: 1,
	})
	require.NoError(t, err)
	_, ok, err := st.SettleSendIntent(ctx, store.SettleSendIntentInput{
		OwnerUserID: userA,
		RequestID:   "req_settled_old",
		Stage:       store.VoiceSendIntentAccepted,
		MessageID:   uuid.NewString(),
	})
	require.NoError(t, err)
	require.True(t, ok)
	_, err = comp.client.VoiceSendIntent.Update().
		Where(voicesendintent.ID(uuid.MustParse(settled.ID))).
		SetUpdatedAt(oldTime).
		Save(ctx)
	require.NoError(t, err)

	// Backdate both continuations past the 1h prune grace period after intents were committed.
	for _, cid := range []string{contProtected.Continuation.ID, contExpired.Continuation.ID} {
		_, err := comp.client.VoiceContinuation.Update().
			Where(voicecontinuation.ID(uuid.MustParse(cid))).
			SetExpiresAt(oldTime).
			Save(ctx)
		require.NoError(t, err)
	}

	// Old playback attempt SHOULD be pruned, while playback lease stays for monotonicity.
	lease, err := st.ClaimPlaybackLease(ctx, userA, "vd_a", "", "hub-a", 10*time.Second, true)
	require.NoError(t, err)
	replyID := uuid.New()
	_, err = comp.client.VoicePlaybackAttempt.Create().
		SetOwnerUserID(uuid.MustParse(userA)).
		SetItemKind(voiceplaybackattempt.ItemKindReply).
		SetItemID(replyID).
		SetReplyID(replyID).
		SetMessageID(uuid.New()).
		SetLeaseGeneration(lease.Generation).
		SetDeviceID("vd_a").
		SetState(voiceplaybackattempt.StateCompleted).
		SetStartedAt(oldTime).
		Save(ctx)
	require.NoError(t, err)

	counts, err := st.PruneVoiceContinuity(ctx, time.Now().UTC(), 7*24*time.Hour)
	require.NoError(t, err)
	assert.Equal(t, 1, counts.Continuations, "only continuation without unresolved intents is pruned")
	assert.Equal(t, 1, counts.SendIntents, "only old settled intent is pruned")
	assert.Equal(t, 1, counts.PlaybackAttempts, "old attempt is pruned")

	// Unresolved intent is still intact.
	stillThere, err := st.GetSendIntent(ctx, userA, "req_unresolved")
	require.NoError(t, err)
	assert.Equal(t, store.VoiceSendIntentCommitted, stillThere.Stage)

	// ClearOwnerVoiceContinuity deletes continuations and expires lease while preserving generation.
	require.NoError(t, st.ClearOwnerVoiceContinuity(ctx, userA))
	leaseStatus, err := st.GetPlaybackLeaseStatus(ctx, userA, "vd_a")
	require.NoError(t, err)
	assert.False(t, leaseStatus.Owner)
	assert.False(t, leaseStatus.ActiveElsewhere)
	assert.Equal(t, int64(1), leaseStatus.Generation)
}

func TestVoiceContinuityStore_VerifyLeaseInTx(t *testing.T) {
	ctx := context.Background()
	st, _ := newTestVoiceContinuityStore(t)

	userA := uuid.NewString()
	userB := uuid.NewString()

	lease, err := st.ClaimPlaybackLease(ctx, userA, "vd_a", "", "hub-a", 15*time.Second, true)
	require.NoError(t, err)
	require.True(t, lease.Acquired)

	// Open a real SQLite write transaction (BEGIN IMMEDIATE) via st.begin and verify VerifyLeaseInTx.
	t1, err := st.begin(ctx, false)
	require.NoError(t, err)
	err = st.VerifyLeaseInTx(ctx, t1.tx, userA, "vd_a", lease.Generation)
	require.NoError(t, err)
	// Wrong device, stale generation, and wrong owner must fail with ErrVoicePlaybackLeaseLost.
	assert.ErrorIs(t, st.VerifyLeaseInTx(ctx, t1.tx, userA, "vd_other", lease.Generation), store.ErrVoicePlaybackLeaseLost)
	assert.ErrorIs(t, st.VerifyLeaseInTx(ctx, t1.tx, userA, "vd_a", lease.Generation+1), store.ErrVoicePlaybackLeaseLost)
	assert.ErrorIs(t, st.VerifyLeaseInTx(ctx, t1.tx, userB, "vd_a", lease.Generation), store.ErrVoicePlaybackLeaseLost)
	require.NoError(t, t1.commit())

	// After release, VerifyLeaseInTx returns ErrVoicePlaybackLeaseLost.
	require.NoError(t, st.ReleasePlaybackLease(ctx, userA, "vd_a", lease.Generation))
	t2, err := st.begin(ctx, false)
	require.NoError(t, err)
	assert.ErrorIs(t, st.VerifyLeaseInTx(ctx, t2.tx, userA, "vd_a", lease.Generation), store.ErrVoicePlaybackLeaseLost)
	require.NoError(t, t2.commit())
}

func TestVoiceContinuityStore_CommitAndClaim_RejectsStaleContinuationEpoch(t *testing.T) {
	ctx := context.Background()
	st, _ := newTestVoiceContinuityStore(t)

	userA := uuid.NewString()
	cont1, err := st.AttachOrCreateContinuation(ctx, userA, "", "vd_1", "hub-a", time.Hour)
	require.NoError(t, err)
	assert.Equal(t, int64(1), cont1.Continuation.TransportEpoch)

	// Commit one intent at epoch 1.
	intent1, err := st.CommitSendIntent(ctx, store.CommitSendIntentInput{
		OwnerUserID:     userA,
		ContinuationID:  cont1.Continuation.ID,
		RequestID:       "req_epoch_1",
		UtteranceID:     "utt_1",
		OwnerGeneration: 1,
	})
	require.NoError(t, err)
	assert.Equal(t, store.VoiceSendIntentCommitted, intent1.Stage)

	// Duplicate (owner, request_id) maps to ErrVoiceIntentExists.
	_, err = st.CommitSendIntent(ctx, store.CommitSendIntentInput{
		OwnerUserID:     userA,
		ContinuationID:  cont1.Continuation.ID,
		RequestID:       "req_epoch_1",
		OwnerGeneration: 1,
	})
	assert.ErrorIs(t, err, store.ErrVoiceIntentExists)

	// Re-attach bumps transport_epoch to 2.
	cont2, err := st.AttachOrCreateContinuation(ctx, userA, cont1.Continuation.ContinuationToken, "vd_2", "hub-b", time.Hour)
	require.NoError(t, err)
	assert.True(t, cont2.Verified)
	assert.Equal(t, int64(2), cont2.Continuation.TransportEpoch)

	// Stale epoch 1 commit must be refused with ErrVoiceContinuityStale and insert no row.
	_, err = st.CommitSendIntent(ctx, store.CommitSendIntentInput{
		OwnerUserID:     userA,
		ContinuationID:  cont1.Continuation.ID,
		RequestID:       "req_stale_commit",
		OwnerGeneration: 1,
	})
	assert.ErrorIs(t, err, store.ErrVoiceContinuityStale)
	_, err = st.GetSendIntent(ctx, userA, "req_stale_commit")
	assert.ErrorIs(t, err, store.ErrNotFound)

	// Stale epoch 1 claim on the previously committed intent must also be refused.
	_, won, err := st.ClaimIntentForDispatch(ctx, userA, "req_epoch_1", 1, store.VoiceSendIntentTarget{AgentSlug: "atlas"})
	require.NoError(t, err)
	assert.False(t, won, "stale epoch 1 must not claim intent after continuation bumped to epoch 2")
}

func TestVoiceContinuityStore_VerifyContinuationToken_NonOracle(t *testing.T) {
	ctx := context.Background()
	st, _ := newTestVoiceContinuityStore(t)

	userA := uuid.NewString()
	userB := uuid.NewString()
	cont, err := st.AttachOrCreateContinuation(ctx, userA, "", "vd_1", "hub-a", time.Hour)
	require.NoError(t, err)

	ok, err := st.VerifyContinuationToken(ctx, userA, cont.Continuation.ContinuationToken)
	require.NoError(t, err)
	assert.True(t, ok)

	// Cross-user, unknown, and empty tokens return false uniformly.
	for _, tc := range []struct {
		user  string
		token string
	}{
		{userB, cont.Continuation.ContinuationToken},
		{userA, "vc_nonexistent"},
		{userA, ""},
	} {
		got, err := st.VerifyContinuationToken(ctx, tc.user, tc.token)
		require.NoError(t, err)
		assert.False(t, got)
	}
}

func TestVoiceContinuityStore_UTF8SafeTrimToMaxLen(t *testing.T) {
	// "é" is 2 bytes (0xC3 0xA9); "🚀" is 4 bytes.
	got := trimToMaxLen("aé🚀b", 4)
	assert.Equal(t, "aé", got, "must not split 4-byte rune at byte 4")
	assert.Equal(t, "a", trimToMaxLen("aé", 2), "must not split 2-byte rune at byte 2")
	assert.Equal(t, "", trimToMaxLen("🚀", 3))
}

func TestVoiceContinuityStore_SQLiteConcurrentWriteTxNoBusy(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "voice_continuity_concurrent.db")
	dsn := "file:" + dbPath + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"
	client, err := entc.OpenSQLite(dsn, entc.PoolConfig{MaxOpenConns: 4, MaxIdleConns: 4})
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	require.NoError(t, entc.AutoMigrate(ctx, client))

	st := NewVoiceContinuityStore(client)
	drv, ok := entc.SQLDriver(client.Driver())
	require.True(t, ok)

	userA := uuid.NewString()
	userB := uuid.NewString()
	contA, err := st.AttachOrCreateContinuation(ctx, userA, "", "vd_a", "hub-a", time.Hour)
	require.NoError(t, err)
	leaseA, err := st.ClaimPlaybackLease(ctx, userA, "vd_a", contA.Continuation.ID, "hub-a", 30*time.Second, true)
	require.NoError(t, err)
	require.True(t, leaseA.Acquired)

	const iters = 25
	errCh := make(chan error, iters*4)
	var wg sync.WaitGroup

	// Goroutine 1: repeated StartPlaybackAttempt (SELECT lease + INSERT attempt) on userA.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := range iters {
			iterCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			replyID := uuid.NewString()
			_, err := st.StartPlaybackAttempt(iterCtx, store.StartPlaybackAttemptInput{
				OwnerUserID:     userA,
				ItemKind:        store.VoicePlaybackItemReply,
				ItemID:          replyID,
				ReplyID:         replyID,
				MessageID:       uuid.NewString(),
				DeviceID:        "vd_a",
				LeaseGeneration: leaseA.Generation,
			})
			cancel()
			if err != nil {
				errCh <- fmt.Errorf("StartPlaybackAttempt[%d]: %w", i, err)
			}
		}
	}()

	// Goroutine 2: repeated ClaimPlaybackLease on userB (contending writer).
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := range iters {
			iterCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			_, err := st.ClaimPlaybackLease(iterCtx, userB, "vd_b", "", "hub-a", 15*time.Second, true)
			cancel()
			if err != nil {
				errCh <- fmt.Errorf("ClaimPlaybackLease[%d]: %w", i, err)
			}
		}
	}()

	// Goroutine 3: repeated CommitSendIntent (SELECT continuation + INSERT intent) on userA.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := range iters {
			iterCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			_, err := st.CommitSendIntent(iterCtx, store.CommitSendIntentInput{
				OwnerUserID:     userA,
				ContinuationID:  contA.Continuation.ID,
				RequestID:       fmt.Sprintf("req_conc_%d", i),
				OwnerGeneration: contA.Continuation.TransportEpoch,
			})
			cancel()
			if err != nil {
				errCh <- fmt.Errorf("CommitSendIntent[%d]: %w", i, err)
			}
		}
	}()

	// Goroutine 4: caller-owned txdiag.BeginTx calling VerifyLeaseInTx then writing.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := range iters {
			iterCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			tx, txErr := txdiag.BeginTx(iterCtx, drv.DB(), nil)
			if txErr != nil {
				cancel()
				errCh <- fmt.Errorf("BeginTx[%d]: %w", i, txErr)
				continue
			}
			vErr := st.VerifyLeaseInTx(iterCtx, tx, userA, "vd_a", leaseA.Generation)
			if vErr != nil {
				_ = tx.Rollback()
				cancel()
				errCh <- fmt.Errorf("VerifyLeaseInTx[%d]: %w", i, vErr)
				continue
			}
			// Simulate a subsequent write inside the same caller-owned tx (#12549 seam).
			if _, wErr := tx.ExecContext(iterCtx, `UPDATE voice_playback_leases SET renewed_at = ? WHERE owner_user_id = ?`, voiceNowUTC(), uuid.MustParse(userA)); wErr != nil {
				_ = tx.Rollback()
				cancel()
				errCh <- fmt.Errorf("callerWriteAfterVerify[%d]: %w", i, wErr)
				continue
			}
			if cErr := tx.Commit(); cErr != nil {
				cancel()
				errCh <- fmt.Errorf("Commit[%d]: %w", i, cErr)
				continue
			}
			cancel()
		}
	}()

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Errorf("concurrent SQLite write-tx error (must not hit SQLITE_BUSY): %v", err)
	}
}
