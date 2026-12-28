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
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/ent/voiceplaybackattempt"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/voiceproactiverateevent"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func seedPendingUpdate(t *testing.T, ps *VoiceProactiveStore, ownerID string, createdAt time.Time) *store.VoiceProactiveUpdate {
	t.Helper()
	msgID := uuid.NewString()
	u, err := ps.CreateUpdate(context.Background(), &store.VoiceProactiveUpdate{
		OwnerUserID:          ownerID,
		SourceKey:            "message:" + msgID,
		SourceMessageID:      msgID,
		SourceConversationID: uuid.NewString(),
		ProjectID:            uuid.NewString(),
		SenderAgentID:        uuid.NewString(),
		SenderAgentSlug:      "build",
		ProjectSlug:          "atlas",
		Category:             store.VoiceProactiveCategoryBlocker,
		TopicState:           store.VoiceProactiveTopicOpen,
		TopicRevision:        1,
		Summary:              "The release is blocked on a failing test.",
		DeliveryStatus:       store.VoiceProactiveStatusPending,
		AttemptState:         store.VoiceProactiveAttemptNone,
		CreatedAt:            createdAt,
		ExpiresAt:            createdAt.Add(store.VoiceProactiveDefaultExpiry),
	})
	require.NoError(t, err)
	return u
}

func TestVoiceProactiveStore_ClaimForSpeech_AtomicLeaseAndRateLimits(t *testing.T) {
	ctx := context.Background()
	client := newTestEntClient(t)
	ps := NewVoiceProactiveStore(client)
	cs := NewVoiceContinuityStore(client)

	ownerID := uuid.NewString()
	deviceID := "vd_phone_1"
	now := time.Now().UTC().Truncate(time.Microsecond)

	// 1. Without a live lease, ClaimForSpeech fails with ErrVoicePlaybackLeaseLost.
	u1 := seedPendingUpdate(t, ps, ownerID, now)
	_, err := ps.ClaimForSpeech(ctx, store.VoiceProactiveSpeechClaimInput{
		OwnerUserID:     ownerID,
		UpdateID:        u1.ID,
		DeviceID:        deviceID,
		LeaseGeneration: 1,
		Now:             now,
	})
	require.ErrorIs(t, err, store.ErrVoicePlaybackLeaseLost)

	// Verify zero mutation on failed claim.
	unchanged, err := ps.GetUpdate(ctx, ownerID, u1.ID)
	require.NoError(t, err)
	require.Equal(t, store.VoiceProactiveStatusPending, unchanged.DeliveryStatus)
	require.Equal(t, store.VoiceProactiveAttemptNone, unchanged.AttemptState)

	// 2. Acquire live #12550 playback lease and claim u1 atomically.
	cont, err := cs.AttachOrCreateContinuation(ctx, ownerID, "", deviceID, "hub-1", time.Hour)
	require.NoError(t, err)
	lease, err := cs.ClaimPlaybackLease(ctx, ownerID, deviceID, cont.Continuation.ID, "hub-1", 15*time.Second, true)
	require.NoError(t, err)
	require.True(t, lease.Acquired)

	claim1, err := ps.ClaimForSpeech(ctx, store.VoiceProactiveSpeechClaimInput{
		OwnerUserID:     ownerID,
		UpdateID:        u1.ID,
		DeviceID:        deviceID,
		LeaseGeneration: lease.Generation,
		Now:             now,
	})
	require.NoError(t, err)
	require.Equal(t, store.VoiceProactiveStatusClaiming, claim1.Update.DeliveryStatus)
	require.Equal(t, store.VoiceProactiveAttemptStarted, claim1.Update.AttemptState)
	require.Equal(t, lease.Generation, claim1.Update.ClaimedLeaseGen)
	require.NotEmpty(t, claim1.AttemptID)
	require.Greater(t, claim1.Update.CursorSeq, u1.CursorSeq)

	// Verify generalized voice_playback_attempts row was inserted.
	attCount, err := client.VoicePlaybackAttempt.Query().
		Where(
			voiceplaybackattempt.ItemKindEQ(voiceplaybackattempt.ItemKindProactiveUpdate),
			voiceplaybackattempt.StateEQ(voiceplaybackattempt.StateStarted),
		).Count(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, attCount)

	// 3. CheckRateBudget reports false while 1/min budget is exhausted, and
	// second claim within 60s hits 1/min rate budget.
	allowed, err := ps.CheckRateBudget(ctx, ownerID)
	require.NoError(t, err)
	require.False(t, allowed)

	u2 := seedPendingUpdate(t, ps, ownerID, now)
	_, err = ps.ClaimForSpeech(ctx, store.VoiceProactiveSpeechClaimInput{
		OwnerUserID:     ownerID,
		UpdateID:        u2.ID,
		DeviceID:        deviceID,
		LeaseGeneration: lease.Generation,
		Now:             now,
	})
	require.ErrorIs(t, err, store.ErrVoiceProactiveRateLimited)

	// 4. Seed 3 rate events older than 60s but within 600s -> CheckRateBudget
	// reports false and ClaimForSpeech hits 3/10min limit.
	ownerUID := uuid.MustParse(ownerID)
	_, err = client.VoiceProactiveRateEvent.Delete().Where(voiceproactiverateevent.OwnerUserIDEQ(ownerUID)).Exec(ctx)
	require.NoError(t, err)
	allowed, err = ps.CheckRateBudget(ctx, ownerID)
	require.NoError(t, err)
	require.True(t, allowed)
	dbNowMs := time.Now().UTC().UnixMilli()
	for i := 0; i < 3; i++ {
		_, err = client.VoiceProactiveRateEvent.Create().
			SetOwnerUserID(ownerUID).
			SetKind(voiceproactiverateevent.KindSingleUpdate).
			SetLeaseGeneration(lease.Generation).
			SetClaimedAtMs(dbNowMs - int64(120_000+i*60_000)).
			Save(ctx)
		require.NoError(t, err)
	}
	allowed, err = ps.CheckRateBudget(ctx, ownerID)
	require.NoError(t, err)
	require.False(t, allowed)
	_, err = ps.ClaimForSpeech(ctx, store.VoiceProactiveSpeechClaimInput{
		OwnerUserID:     ownerID,
		UpdateID:        u2.ID,
		DeviceID:        deviceID,
		LeaseGeneration: lease.Generation,
		Now:             now,
	})
	require.ErrorIs(t, err, store.ErrVoiceProactiveRateLimited)

	// 5. Settle claim1 -> CompleteSpeechAttempt transitions to spoken/completed.
	settled, err := ps.CompleteSpeechAttempt(ctx, ownerID, u1.ID, claim1.AttemptID, lease.Generation, now.Add(time.Second))
	require.NoError(t, err)
	require.Equal(t, store.VoiceProactiveStatusSpoken, settled.DeliveryStatus)
	require.Equal(t, store.VoiceProactiveAttemptCompleted, settled.AttemptState)
}

func TestVoiceProactiveStore_ClaimForSpeech_ConcurrentRateAndSingleClaim(t *testing.T) {
	ctx := context.Background()
	client := newTestEntClient(t)
	ps := NewVoiceProactiveStore(client)
	cs := NewVoiceContinuityStore(client)

	ownerID := uuid.NewString()
	deviceID := "vd_laptop_1"
	now := time.Now().UTC().Truncate(time.Microsecond)

	cont, err := cs.AttachOrCreateContinuation(ctx, ownerID, "", deviceID, "hub-1", time.Hour)
	require.NoError(t, err)
	lease, err := cs.ClaimPlaybackLease(ctx, ownerID, deviceID, cont.Continuation.ID, "hub-1", 15*time.Second, true)
	require.NoError(t, err)

	u1 := seedPendingUpdate(t, ps, ownerID, now)
	u2 := seedPendingUpdate(t, ps, ownerID, now)

	var winners atomic.Int32
	var wg sync.WaitGroup
	for _, uid := range []string{u1.ID, u1.ID, u2.ID, u2.ID} {
		wg.Add(1)
		go func(targetID string) {
			defer wg.Done()
			_, cErr := ps.ClaimForSpeech(ctx, store.VoiceProactiveSpeechClaimInput{
				OwnerUserID:     ownerID,
				UpdateID:        targetID,
				DeviceID:        deviceID,
				LeaseGeneration: lease.Generation,
				Now:             now,
			})
			if cErr == nil {
				winners.Add(1)
			}
		}(uid)
	}
	wg.Wait()
	require.Equal(t, int32(1), winners.Load(), "at most one concurrent claim may win the 1/min rate budget")
}

func TestVoiceProactiveStore_AbandonCatchUpPruneAndTouchLastSeen(t *testing.T) {
	ctx := context.Background()
	client := newTestEntClient(t)
	ps := NewVoiceProactiveStore(client)
	cs := NewVoiceContinuityStore(client)

	ownerID := uuid.NewString()
	deviceID := "vd_phone_2"
	now := time.Now().UTC().Truncate(time.Microsecond)

	cont, err := cs.AttachOrCreateContinuation(ctx, ownerID, "", deviceID, "hub-1", time.Hour)
	require.NoError(t, err)
	lease, err := cs.ClaimPlaybackLease(ctx, ownerID, deviceID, cont.Continuation.ID, "hub-1", 15*time.Second, true)
	require.NoError(t, err)

	// Claim u1, then simulate device loss -> AbandonStaleSpeechAttempt(gen+1).
	u1 := seedPendingUpdate(t, ps, ownerID, now)
	_, err = ps.ClaimForSpeech(ctx, store.VoiceProactiveSpeechClaimInput{
		OwnerUserID:     ownerID,
		UpdateID:        u1.ID,
		DeviceID:        deviceID,
		LeaseGeneration: lease.Generation,
		Now:             now,
	})
	require.NoError(t, err)

	abandoned, err := ps.AbandonStaleSpeechAttempt(ctx, ownerID, lease.Generation+1, now.Add(5*time.Second))
	require.NoError(t, err)
	require.Equal(t, 1, abandoned)
	afterAbandon, err := ps.GetUpdate(ctx, ownerID, u1.ID)
	require.NoError(t, err)
	require.Equal(t, store.VoiceProactiveStatusInterrupted, afterAbandon.DeliveryStatus)
	require.Equal(t, store.VoiceProactiveAttemptAbandoned, afterAbandon.AttemptState)

	// 2-minute MoveExpiredPendingToCatchUp moves old pending, leaves fresh pending.
	oldUpdate := seedPendingUpdate(t, ps, ownerID, now.Add(-3*time.Minute))
	freshUpdate := seedPendingUpdate(t, ps, ownerID, now.Add(-30*time.Second))
	moved, err := ps.MoveExpiredPendingToCatchUp(ctx, ownerID, now.Add(-2*time.Minute), now)
	require.NoError(t, err)
	require.Equal(t, 1, moved)

	gotOld, err := ps.GetUpdate(ctx, ownerID, oldUpdate.ID)
	require.NoError(t, err)
	require.Equal(t, store.VoiceProactiveStatusCatchUp, gotOld.DeliveryStatus)
	gotFresh, err := ps.GetUpdate(ctx, ownerID, freshUpdate.ID)
	require.NoError(t, err)
	require.Equal(t, store.VoiceProactiveStatusPending, gotFresh.DeliveryStatus)

	// PruneRateEvents prunes events older than 15m.
	pruned, err := ps.PruneRateEvents(ctx, time.Now().UTC().Add(20*time.Minute))
	require.NoError(t, err)
	require.Equal(t, 1, pruned)

	// TouchDeviceLastSeen updates last_seen_at without bumping revision.
	perm, err := ps.SaveDevicePermission(ctx, &store.VoiceDevicePermission{
		OwnerUserID:        ownerID,
		InstallationID:     "vi_test_install",
		DeviceLabel:        "This laptop",
		AllowAnnouncements: true,
		Muted:              false,
	}, 0)
	require.NoError(t, err)
	require.Equal(t, int64(1), perm.Revision)

	later := now.Add(time.Minute)
	require.NoError(t, ps.TouchDeviceLastSeen(ctx, ownerID, "vi_test_install", later))
	permAfter, err := ps.GetDevicePermission(ctx, ownerID, "vi_test_install")
	require.NoError(t, err)
	require.Equal(t, int64(1), permAfter.Revision, "TouchDeviceLastSeen must not bump revision")
	require.Equal(t, later, permAfter.LastSeenAt.UTC())

	// MarkUpdateCardOnly on a claiming row settles both update.AttemptState and
	// the matching voice_playback_attempts row to interrupted.
	uCard := seedPendingUpdate(t, ps, ownerID, now)
	claimCard, err := ps.ClaimForSpeech(ctx, store.VoiceProactiveSpeechClaimInput{
		OwnerUserID:     ownerID,
		UpdateID:        uCard.ID,
		DeviceID:        deviceID,
		LeaseGeneration: lease.Generation,
		Now:             now,
	})
	require.NoError(t, err)
	cardOnly, err := ps.MarkUpdateCardOnly(ctx, ownerID, uCard.ID, now.Add(time.Second))
	require.NoError(t, err)
	require.Equal(t, store.VoiceProactiveStatusCardOnly, cardOnly.DeliveryStatus)
	require.Equal(t, store.VoiceProactiveAttemptInterrupted, cardOnly.AttemptState)
	attRow, err := client.VoicePlaybackAttempt.Get(ctx, uuid.MustParse(claimCard.AttemptID))
	require.NoError(t, err)
	require.Equal(t, voiceplaybackattempt.StateInterrupted, attRow.State)
	require.NotNil(t, attRow.EndedAt)
}

func TestVoiceProactiveStore_DigestOfferClaimAndSettle(t *testing.T) {
	ctx := context.Background()
	client := newTestEntClient(t)
	ps := NewVoiceProactiveStore(client)
	cs := NewVoiceContinuityStore(client)

	ownerID := uuid.NewString()
	deviceID := "vd_digest_device"
	now := time.Now().UTC().Truncate(time.Microsecond)

	cont, err := cs.AttachOrCreateContinuation(ctx, ownerID, "", deviceID, "hub-1", time.Hour)
	require.NoError(t, err)
	lease, err := cs.ClaimPlaybackLease(ctx, ownerID, deviceID, cont.Continuation.ID, "hub-1", 30*time.Second, true)
	require.NoError(t, err)
	require.True(t, lease.Acquired)

	// Seed 1 pending and 1 catch_up update -> both returned by ListUpdatesForDigest.
	uPending := seedPendingUpdate(t, ps, ownerID, now)
	uOld := seedPendingUpdate(t, ps, ownerID, now.Add(-5*time.Minute))
	moved, err := ps.MoveExpiredPendingToCatchUp(ctx, ownerID, now.Add(-2*time.Minute), now)
	require.NoError(t, err)
	require.Equal(t, 1, moved)

	digestRows, err := ps.ListUpdatesForDigest(ctx, ownerID, 50)
	require.NoError(t, err)
	require.Len(t, digestRows, 2)
	require.Equal(t, uOld.ID, digestRows[0].ID)
	require.Equal(t, uPending.ID, digestRows[1].ID)

	// ClaimDigestOffer succeeds once, records proactive_digest attempt + digest_offer rate event (nil update_id).
	res, err := ps.ClaimDigestOffer(ctx, store.VoiceProactiveDigestClaimInput{
		OwnerUserID:     ownerID,
		DeviceID:        deviceID,
		LeaseGeneration: lease.Generation,
		Now:             now,
	})
	require.NoError(t, err)
	require.NotEmpty(t, res.DigestID)
	require.NotEmpty(t, res.AttemptID)

	// Second immediate ClaimDigestOffer is blocked by the 1/min rate budget.
	_, err = ps.ClaimDigestOffer(ctx, store.VoiceProactiveDigestClaimInput{
		OwnerUserID:     ownerID,
		DeviceID:        deviceID,
		LeaseGeneration: lease.Generation,
		Now:             now.Add(time.Second),
	})
	require.ErrorIs(t, err, store.ErrVoiceProactiveRateLimited)

	// Wrong lease generation is rejected by VerifyLeaseInTx.
	_, err = ps.ClaimDigestOffer(ctx, store.VoiceProactiveDigestClaimInput{
		OwnerUserID:     ownerID,
		DeviceID:        deviceID,
		LeaseGeneration: lease.Generation + 99,
		Now:             now,
	})
	require.ErrorIs(t, err, store.ErrVoicePlaybackLeaseLost)

	// SettleDigestAttempt marks the proactive_digest attempt completed.
	require.NoError(t, ps.SettleDigestAttempt(ctx, ownerID, res.AttemptID, true, now.Add(2*time.Second)))
	att, err := client.VoicePlaybackAttempt.Get(ctx, uuid.MustParse(res.AttemptID))
	require.NoError(t, err)
	require.Equal(t, voiceplaybackattempt.ItemKindProactiveDigest, att.ItemKind)
	require.Equal(t, voiceplaybackattempt.StateCompleted, att.State)
	require.NotNil(t, att.EndedAt)
}

func seedUpdateWithDeliveryStatus(t *testing.T, ps *VoiceProactiveStore, ownerID, status string, now time.Time) *store.VoiceProactiveUpdate {
	t.Helper()
	var dismissedAt *time.Time
	if status == store.VoiceProactiveStatusDismissed {
		ts := now
		dismissedAt = &ts
	}
	topicState := store.VoiceProactiveTopicOpen
	switch status {
	case store.VoiceProactiveStatusResolved:
		topicState = store.VoiceProactiveTopicResolved
	case store.VoiceProactiveStatusSuperseded:
		topicState = store.VoiceProactiveTopicSuperseded
	}
	expiresAt := now.Add(24 * time.Hour)
	if status == store.VoiceProactiveStatusExpired {
		expiresAt = now.Add(-time.Minute)
	}
	u, err := ps.CreateUpdate(context.Background(), &store.VoiceProactiveUpdate{
		OwnerUserID:          ownerID,
		SourceKey:            "message:" + uuid.NewString(),
		SourceMessageID:      uuid.NewString(),
		SourceConversationID: uuid.NewString(),
		ProjectID:            uuid.NewString(),
		SenderAgentID:        uuid.NewString(),
		SenderAgentSlug:      "Build",
		ProjectSlug:          "Atlas",
		Category:             store.VoiceProactiveCategoryBlocker,
		Topic:                "manual-" + uuid.NewString()[:8],
		TopicRevision:        1,
		TopicState:           topicState,
		Summary:              "Synthetic manual claim item",
		DeliveryStatus:       status,
		AttemptState:         store.VoiceProactiveAttemptNone,
		DismissedAt:          dismissedAt,
		CreatedAt:            now,
		UpdatedAt:            now,
		ExpiresAt:            expiresAt,
	})
	require.NoError(t, err)
	return u
}

func TestVoiceProactiveStore_ClaimForManualSpeech_StatusesRevisionLeaseAndNoRateBudget(t *testing.T) {
	ctx := context.Background()
	client := newTestEntClient(t)
	ps := NewVoiceProactiveStore(client)
	cs := NewVoiceContinuityStore(client)

	ownerID := uuid.NewString()
	deviceID := "vd_manual_device"
	now := time.Now().UTC().Truncate(time.Microsecond)

	cont, err := cs.AttachOrCreateContinuation(ctx, ownerID, "", deviceID, "hub-1", time.Hour)
	require.NoError(t, err)
	lease, err := cs.ClaimPlaybackLease(ctx, ownerID, deviceID, cont.Continuation.ID, "hub-1", 30*time.Second, true)
	require.NoError(t, err)
	require.True(t, lease.Acquired)

	// Exhaust the automatic rate budget (1/min) first via ClaimForSpeech.
	uAuto := seedUpdateWithDeliveryStatus(t, ps, ownerID, store.VoiceProactiveStatusPending, now)
	_, err = ps.ClaimForSpeech(ctx, store.VoiceProactiveSpeechClaimInput{
		OwnerUserID:     ownerID,
		UpdateID:        uAuto.ID,
		DeviceID:        deviceID,
		LeaseGeneration: lease.Generation,
		Now:             now,
	})
	require.NoError(t, err)
	rateAllowed, err := ps.CheckRateBudget(ctx, ownerID)
	require.NoError(t, err)
	require.False(t, rateAllowed, "automatic rate budget should be exhausted")

	rateCountBefore, err := client.VoiceProactiveRateEvent.Query().Count(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, rateCountBefore)

	// All claimable statuses succeed with matching ExpectedRevision even while
	// automatic rate budget is exhausted, and write zero rate_events rows.
	claimable := []string{
		store.VoiceProactiveStatusCardOnly,
		store.VoiceProactiveStatusCatchUp,
		store.VoiceProactiveStatusPending,
		store.VoiceProactiveStatusSnoozed,
		store.VoiceProactiveStatusSpoken,
		store.VoiceProactiveStatusInterrupted,
	}
	for _, st := range claimable {
		u := seedUpdateWithDeliveryStatus(t, ps, ownerID, st, now)
		// Missing ExpectedRevision (0) fails closed.
		_, err := ps.ClaimForManualSpeech(ctx, store.VoiceProactiveSpeechClaimInput{
			OwnerUserID:      ownerID,
			UpdateID:         u.ID,
			DeviceID:         deviceID,
			LeaseGeneration:  lease.Generation,
			ExpectedRevision: 0,
			Now:              now,
		})
		require.ErrorIs(t, err, store.ErrVoiceProactiveNotClaimable, "status=%s zero rev", st)

		// Stale ExpectedRevision fails closed.
		_, err = ps.ClaimForManualSpeech(ctx, store.VoiceProactiveSpeechClaimInput{
			OwnerUserID:      ownerID,
			UpdateID:         u.ID,
			DeviceID:         deviceID,
			LeaseGeneration:  lease.Generation,
			ExpectedRevision: u.Revision + 1,
			Now:              now,
		})
		require.ErrorIs(t, err, store.ErrVoiceProactiveNotClaimable, "status=%s stale rev", st)

		// Wrong lease generation fails closed with ErrVoicePlaybackLeaseLost.
		_, err = ps.ClaimForManualSpeech(ctx, store.VoiceProactiveSpeechClaimInput{
			OwnerUserID:      ownerID,
			UpdateID:         u.ID,
			DeviceID:         deviceID,
			LeaseGeneration:  lease.Generation + 1,
			ExpectedRevision: u.Revision,
			Now:              now,
		})
		require.ErrorIs(t, err, store.ErrVoicePlaybackLeaseLost, "status=%s wrong lease", st)

		// Matching ExpectedRevision + live lease succeeds!
		res, err := ps.ClaimForManualSpeech(ctx, store.VoiceProactiveSpeechClaimInput{
			OwnerUserID:      ownerID,
			UpdateID:         u.ID,
			DeviceID:         deviceID,
			LeaseGeneration:  lease.Generation,
			ExpectedRevision: u.Revision,
			Now:              now,
		})
		require.NoError(t, err, "status=%s", st)
		require.Equal(t, store.VoiceProactiveStatusClaiming, res.Update.DeliveryStatus)
		require.Equal(t, store.VoiceProactiveAttemptStarted, res.Update.AttemptState)
		require.Equal(t, u.Revision+1, res.Update.Revision)
		require.NotEmpty(t, res.AttemptID)

		// Second claim while claiming is rejected.
		_, err = ps.ClaimForManualSpeech(ctx, store.VoiceProactiveSpeechClaimInput{
			OwnerUserID:      ownerID,
			UpdateID:         u.ID,
			DeviceID:         deviceID,
			LeaseGeneration:  lease.Generation,
			ExpectedRevision: res.Update.Revision,
			Now:              now,
		})
		require.ErrorIs(t, err, store.ErrVoiceProactiveNotClaimable, "status=%s claiming", st)
	}

	// Non-claimable statuses are rejected atomically.
	nonClaimable := []string{
		store.VoiceProactiveStatusClaiming,
		store.VoiceProactiveStatusDismissed,
		store.VoiceProactiveStatusResolved,
		store.VoiceProactiveStatusSuperseded,
		store.VoiceProactiveStatusExpired,
	}
	for _, st := range nonClaimable {
		u := seedUpdateWithDeliveryStatus(t, ps, ownerID, st, now)
		_, err := ps.ClaimForManualSpeech(ctx, store.VoiceProactiveSpeechClaimInput{
			OwnerUserID:      ownerID,
			UpdateID:         u.ID,
			DeviceID:         deviceID,
			LeaseGeneration:  lease.Generation,
			ExpectedRevision: u.Revision,
			Now:              now,
		})
		require.ErrorIs(t, err, store.ErrVoiceProactiveNotClaimable, "non-claimable status=%s", st)
	}

	// Zero additional voice_proactive_rate_events rows written.
	rateCountAfter, err := client.VoiceProactiveRateEvent.Query().Count(ctx)
	require.NoError(t, err)
	require.Equal(t, rateCountBefore, rateCountAfter, "ClaimForManualSpeech must not consume automatic rate budget")
}

func TestVoiceProactiveStore_ClaimForManualSpeech_ConcurrentSingleWinner(t *testing.T) {
	ctx := context.Background()
	client := newTestEntClient(t)
	ps := NewVoiceProactiveStore(client)
	cs := NewVoiceContinuityStore(client)

	ownerID := uuid.NewString()
	deviceID := "vd_manual_race"
	now := time.Now().UTC().Truncate(time.Microsecond)

	cont, err := cs.AttachOrCreateContinuation(ctx, ownerID, "", deviceID, "hub-1", time.Hour)
	require.NoError(t, err)
	lease, err := cs.ClaimPlaybackLease(ctx, ownerID, deviceID, cont.Continuation.ID, "hub-1", 30*time.Second, true)
	require.NoError(t, err)

	u := seedUpdateWithDeliveryStatus(t, ps, ownerID, store.VoiceProactiveStatusCardOnly, now)

	const workers = 6
	var wg sync.WaitGroup
	var winners, rejected int
	var mu sync.Mutex
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, cErr := ps.ClaimForManualSpeech(ctx, store.VoiceProactiveSpeechClaimInput{
				OwnerUserID:      ownerID,
				UpdateID:         u.ID,
				DeviceID:         deviceID,
				LeaseGeneration:  lease.Generation,
				ExpectedRevision: u.Revision,
				Now:              now,
			})
			mu.Lock()
			if cErr == nil {
				winners++
			} else if errors.Is(cErr, store.ErrVoiceProactiveNotClaimable) {
				rejected++
			}
			mu.Unlock()
		}()
	}
	wg.Wait()
	require.Equal(t, 1, winners, "exactly one concurrent manual claim may win")
	require.Equal(t, workers-1, rejected)
}
