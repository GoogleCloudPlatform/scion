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
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/ent/entc"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/voiceplaybackattempt"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/voiceplaybacklease"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/voiceproactiverateevent"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func recapKeysFor(items ...*store.VoiceProactiveUpdate) []store.VoiceProactiveRecapItemKey {
	out := make([]store.VoiceProactiveRecapItemKey, 0, len(items))
	for _, u := range items {
		out = append(out, store.VoiceProactiveRecapItemKey{
			OwnerUserID:   u.OwnerUserID,
			UpdateID:      u.ID,
			SourceKey:     u.SourceKey,
			TopicRevision: u.TopicRevision,
		})
	}
	return out
}

func seedRecapUpdate(
	t *testing.T,
	ps *VoiceProactiveStore,
	ownerID, projectID, senderID, topic string,
	topicRev int64,
	createdAt time.Time,
	summary string,
) *store.VoiceProactiveUpdate {
	t.Helper()
	msgID := uuid.NewString()
	created := createdAt.UTC().Truncate(time.Microsecond)
	u, err := ps.CreateUpdate(context.Background(), &store.VoiceProactiveUpdate{
		OwnerUserID:          ownerID,
		SourceKey:            "message:" + msgID,
		SourceMessageID:      msgID,
		SourceConversationID: uuid.NewString(),
		ProjectID:            projectID,
		SenderAgentID:        senderID,
		SenderAgentSlug:      "scout",
		ProjectSlug:          "atlas",
		Category:             store.VoiceProactiveCategoryBlocker,
		Topic:                topic,
		TopicState:           store.VoiceProactiveTopicOpen,
		TopicRevision:        topicRev,
		Summary:              summary,
		DeliveryStatus:       store.VoiceProactiveStatusPending,
		AttemptState:         store.VoiceProactiveAttemptNone,
		CreatedAt:            created,
		ExpiresAt:            created.Add(store.VoiceProactiveDefaultExpiry),
	})
	require.NoError(t, err)
	return u
}

func acquireTestLease(t *testing.T, cs *VoiceContinuityStore, ownerID, deviceID string, force bool) int64 {
	t.Helper()
	ctx := context.Background()
	cont, err := cs.AttachOrCreateContinuation(ctx, ownerID, "", deviceID, "hub-1", time.Hour)
	require.NoError(t, err)
	lease, err := cs.ClaimPlaybackLease(ctx, ownerID, deviceID, cont.Continuation.ID, "hub-1", 30*time.Second, force)
	require.NoError(t, err)
	require.True(t, lease.Acquired)
	return lease.Generation
}

// TestVoiceProactiveStore_CatchupRecap_PriorRowMigrationAndDefaults verifies
// that the actual generated entc.AutoMigrate upgrades a pre-existing
// voice_proactive_updates table lacking the 7 recap_* columns and 2 indexes,
// preserving existing rows with expected defaults and making them immediately
// usable by ListUpdatesForCatchupRecap and ClaimCatchupRecap.
func TestVoiceProactiveStore_CatchupRecap_PriorRowMigrationAndDefaults(t *testing.T) {
	ctx := context.Background()
	client := newTestEntClient(t)
	drv, ok := entc.SQLDriver(client.Driver())
	require.True(t, ok)
	db := drv.DB()

	// Drop the new recap indexes and columns to simulate a pre-upgrade DB.
	for _, idx := range []string{
		"voice_proactive_update_owner_recap_state_idx",
		"voice_proactive_update_owner_recap_claim_idx",
	} {
		_, err := db.ExecContext(ctx, "DROP INDEX IF EXISTS "+idx)
		require.NoError(t, err)
	}
	for _, col := range []string{
		"recap_state",
		"recap_claim_id",
		"recap_attempt_id",
		"recap_lease_gen",
		"recap_claimed_at",
		"recap_settled_at",
		"recap_outcome",
	} {
		_, err := db.ExecContext(ctx, "ALTER TABLE voice_proactive_updates DROP COLUMN "+col)
		require.NoError(t, err)
	}

	// Insert two legacy rows into the pre-upgrade schema.
	ownerID := uuid.New()
	now := time.Now().UTC().Truncate(time.Microsecond)
	created1 := now.Add(-20 * time.Second)
	created2 := now.Add(-10 * time.Second)
	expires := now.Add(24 * time.Hour)
	legacyID1, legacyID2 := uuid.New(), uuid.New()
	msgID1, msgID2 := uuid.New(), uuid.New()
	convID, projID, agentID := uuid.New(), uuid.New(), uuid.New()

	isPG := drv.Dialect() == dialect.Postgres
	valuesClause := "VALUES (?, ?, ?, ?, ?, ?, ?, 'scout', 'atlas', 'blocker', '', 1, 'open', ?, 'pending', false, 0, 'none', ?, 1, ?, ?, ?)"
	if isPG {
		valuesClause = "VALUES ($1, $2, $3, $4, $5, $6, $7, 'scout', 'atlas', 'blocker', '', 1, 'open', $8, 'pending', false, 0, 'none', $9, 1, $10, $11, $12)"
	}
	insertLegacy := `INSERT INTO voice_proactive_updates (
		id, owner_user_id, source_key, source_message_id, source_conversation_id,
		project_id, sender_agent_id, sender_agent_slug, project_slug, category,
		topic, topic_revision, topic_state, summary, delivery_status,
		snooze_next_session, claimed_lease_gen, attempt_state, cursor_seq,
		revision, created_at, updated_at, expires_at
	) ` + valuesClause

	_, err := db.ExecContext(ctx, insertLegacy, legacyID1, ownerID, "message:"+msgID1.String(), msgID1, convID, projID, agentID, "Legacy blocker 1.", 1, created1, created1, expires)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, insertLegacy, legacyID2, ownerID, "message:"+msgID2.String(), msgID2, convID, projID, agentID, "Legacy blocker 2.", 2, created2, created2, expires)
	require.NoError(t, err)

	// Run the actual generated Ent AutoMigrate.
	require.NoError(t, entc.AutoMigrate(ctx, client))

	// Verify both new indexes were created by AutoMigrate.
	var idxCount int
	idxQuery := `
		SELECT COUNT(*) FROM sqlite_master
		WHERE type = 'index' AND tbl_name = 'voice_proactive_updates'
		  AND name IN (
			'voice_proactive_update_owner_recap_state_idx',
			'voice_proactive_update_owner_recap_claim_idx'
		  )
	`
	if isPG {
		idxQuery = `
			SELECT COUNT(*) FROM pg_indexes
			WHERE schemaname = current_schema()
			  AND tablename = 'voice_proactive_updates'
			  AND indexname IN (
				'voice_proactive_update_owner_recap_state_idx',
				'voice_proactive_update_owner_recap_claim_idx'
			  )
		`
	}
	err = db.QueryRowContext(ctx, idxQuery).Scan(&idxCount)
	require.NoError(t, err)
	require.Equal(t, 2, idxCount, "AutoMigrate must create both recap indexes")

	// Verify prior-row defaults via store readback.
	ps := NewVoiceProactiveStore(client)
	cs := NewVoiceContinuityStore(client)
	got1, err := ps.GetUpdate(ctx, ownerID.String(), legacyID1.String())
	require.NoError(t, err)
	require.Equal(t, store.VoiceProactiveRecapNone, got1.RecapState)
	require.Empty(t, got1.RecapClaimID)
	require.Empty(t, got1.RecapAttemptID)
	require.Equal(t, int64(0), got1.RecapLeaseGen)
	require.Nil(t, got1.RecapClaimedAt)
	require.Nil(t, got1.RecapSettledAt)
	require.Empty(t, got1.RecapOutcome)
	require.Equal(t, store.VoiceProactiveStatusPending, got1.DeliveryStatus)
	require.Equal(t, int64(1), got1.Revision)

	// Verify migrated prior rows are immediately eligible and claimable.
	eligible, err := ps.ListUpdatesForCatchupRecap(ctx, ownerID.String(), now, 50)
	require.NoError(t, err)
	require.Len(t, eligible, 2)

	leaseGen := acquireTestLease(t, cs, ownerID.String(), "vd_migrated", true)
	claim, err := ps.ClaimCatchupRecap(ctx, store.VoiceProactiveRecapClaimInput{
		OwnerUserID:     ownerID.String(),
		DeviceID:        "vd_migrated",
		LeaseGeneration: leaseGen,
		ConnectCutoffAt: now,
		Items:           recapKeysFor(eligible...),
	})
	require.NoError(t, err)
	require.Len(t, claim.ClaimedIDs, 2)
}

// TestVoiceProactiveStore_CatchupRecap_ConcurrentSlotContention verifies that
// digest, single-update, and catch-up recap contend atomically for the last
// user-wide proactive slot, with strictly one winner and one rate event written.
func TestVoiceProactiveStore_CatchupRecap_ConcurrentSlotContention(t *testing.T) {
	ctx := context.Background()

	t.Run("DigestVsSingleVsRecap_LastProactiveSlot", func(t *testing.T) {
		client := newTestEntClient(t)
		ps := NewVoiceProactiveStore(client)
		cs := NewVoiceContinuityStore(client)

		ownerID := uuid.NewString()
		deviceID := "vd_contention"
		projID, agentID := uuid.NewString(), uuid.NewString()
		now := time.Now().UTC().Truncate(time.Microsecond)
		leaseGen := acquireTestLease(t, cs, ownerID, deviceID, true)

		// Pre-consume 2 slots in the 10-minute window (> 60s ago) so strictly 1
		// proactive slot remains across the entire 3/10min allowance.
		ownerUID := uuid.MustParse(ownerID)
		for _, age := range []time.Duration{4 * time.Minute, 2 * time.Minute} {
			_, err := client.VoiceProactiveRateEvent.Create().
				SetOwnerUserID(ownerUID).
				SetKind(voiceproactiverateevent.KindSingleUpdate).
				SetLeaseGeneration(leaseGen).
				SetClaimedAtMs(now.Add(-age).UnixMilli()).
				Save(ctx)
			require.NoError(t, err)
		}

		uRecap1 := seedRecapUpdate(t, ps, ownerID, projID, agentID, "", 1, now.Add(-30*time.Second), "Recap item 1.")
		uRecap2 := seedRecapUpdate(t, ps, ownerID, projID, agentID, "", 1, now.Add(-20*time.Second), "Recap item 2.")
		uSingle := seedRecapUpdate(t, ps, ownerID, projID, agentID, "", 1, now.Add(-5*time.Second), "Single item.")

		start := make(chan struct{})
		var (
			wg        sync.WaitGroup
			wins      atomic.Int32
			rateLim   atomic.Int32
			otherErrs atomic.Int32
		)

		wg.Add(3)
		go func() {
			defer wg.Done()
			<-start
			_, err := ps.ClaimCatchupRecap(ctx, store.VoiceProactiveRecapClaimInput{
				OwnerUserID:     ownerID,
				DeviceID:        deviceID,
				LeaseGeneration: leaseGen,
				ConnectCutoffAt: now,
				Items:           recapKeysFor(uRecap1, uRecap2),
			})
			switch {
			case err == nil:
				wins.Add(1)
			case errors.Is(err, store.ErrVoiceProactiveRateLimited):
				rateLim.Add(1)
			default:
				otherErrs.Add(1)
			}
		}()
		go func() {
			defer wg.Done()
			<-start
			_, err := ps.ClaimDigestOffer(ctx, store.VoiceProactiveDigestClaimInput{
				OwnerUserID:     ownerID,
				DeviceID:        deviceID,
				LeaseGeneration: leaseGen,
				Now:             now,
			})
			switch {
			case err == nil:
				wins.Add(1)
			case errors.Is(err, store.ErrVoiceProactiveRateLimited):
				rateLim.Add(1)
			default:
				otherErrs.Add(1)
			}
		}()
		go func() {
			defer wg.Done()
			<-start
			_, err := ps.ClaimForSpeech(ctx, store.VoiceProactiveSpeechClaimInput{
				OwnerUserID:     ownerID,
				UpdateID:        uSingle.ID,
				DeviceID:        deviceID,
				LeaseGeneration: leaseGen,
				Now:             now,
			})
			switch {
			case err == nil:
				wins.Add(1)
			case errors.Is(err, store.ErrVoiceProactiveRateLimited):
				rateLim.Add(1)
			default:
				otherErrs.Add(1)
			}
		}()

		close(start)
		wg.Wait()

		require.Equal(t, int32(1), wins.Load(), "strictly one contender may win the last slot")
		require.Equal(t, int32(2), rateLim.Load(), "both losing contenders must get ErrVoiceProactiveRateLimited")
		require.Equal(t, int32(0), otherErrs.Load())

		totalRates, err := client.VoiceProactiveRateEvent.Query().
			Where(voiceproactiverateevent.OwnerUserIDEQ(ownerUID)).
			Count(ctx)
		require.NoError(t, err)
		require.Equal(t, 3, totalRates, "exactly 1 new rate event written on top of 2 prior")
	})

	t.Run("ConcurrentSameLeaseAndCrossTabRecapRace", func(t *testing.T) {
		client := newTestEntClient(t)
		ps := NewVoiceProactiveStore(client)
		cs := NewVoiceContinuityStore(client)

		ownerID := uuid.NewString()
		projID, agentID := uuid.NewString(), uuid.NewString()
		now := time.Now().UTC().Truncate(time.Microsecond)

		// Tab A acquires gen=1, then Tab B takes over gen=2.
		genA := acquireTestLease(t, cs, ownerID, "vd_tab_a", true)
		genB := acquireTestLease(t, cs, ownerID, "vd_tab_b", true)
		require.Greater(t, genB, genA)

		u1 := seedRecapUpdate(t, ps, ownerID, projID, agentID, "", 1, now.Add(-20*time.Second), "Item 1.")
		u2 := seedRecapUpdate(t, ps, ownerID, projID, agentID, "", 1, now.Add(-10*time.Second), "Item 2.")
		keys := recapKeysFor(u1, u2)

		// Stale Tab A + 3 concurrent goroutines on live Tab B race the same batch.
		start := make(chan struct{})
		var (
			wg         sync.WaitGroup
			wins       atomic.Int32
			leaseLost  atomic.Int32
			losers     atomic.Int32
			unexpected atomic.Int32
		)

		wg.Add(4)
		go func() {
			defer wg.Done()
			<-start
			_, err := ps.ClaimCatchupRecap(ctx, store.VoiceProactiveRecapClaimInput{
				OwnerUserID:     ownerID,
				DeviceID:        "vd_tab_a",
				LeaseGeneration: genA,
				ConnectCutoffAt: now,
				Items:           keys,
			})
			if errors.Is(err, store.ErrVoicePlaybackLeaseLost) {
				leaseLost.Add(1)
			} else {
				unexpected.Add(1)
			}
		}()
		for range 3 {
			go func() {
				defer wg.Done()
				<-start
				_, err := ps.ClaimCatchupRecap(ctx, store.VoiceProactiveRecapClaimInput{
					OwnerUserID:     ownerID,
					DeviceID:        "vd_tab_b",
					LeaseGeneration: genB,
					ConnectCutoffAt: now,
					Items:           keys,
				})
				switch {
				case err == nil:
					wins.Add(1)
				case errors.Is(err, store.ErrVoiceProactiveRateLimited) || errors.Is(err, store.ErrVoiceProactiveNotClaimable):
					losers.Add(1)
				default:
					unexpected.Add(1)
				}
			}()
		}

		close(start)
		wg.Wait()

		require.Equal(t, int32(1), wins.Load())
		require.Equal(t, int32(1), leaseLost.Load())
		require.Equal(t, int32(2), losers.Load())
		require.Equal(t, int32(0), unexpected.Load())

		ownerUID := uuid.MustParse(ownerID)
		attCount, err := client.VoicePlaybackAttempt.Query().
			Where(
				voiceplaybackattempt.OwnerUserIDEQ(ownerUID),
				voiceplaybackattempt.ItemKindEQ(voiceplaybackattempt.ItemKindProactiveCatchupRecap),
			).
			Count(ctx)
		require.NoError(t, err)
		require.Equal(t, 1, attCount)

		rateRows, err := client.VoiceProactiveRateEvent.Query().
			Where(voiceproactiverateevent.OwnerUserIDEQ(ownerUID)).
			All(ctx)
		require.NoError(t, err)
		require.Len(t, rateRows, 1)
		require.Equal(t, voiceproactiverateevent.KindDigestOffer, rateRows[0].Kind)
		require.Nil(t, rateRows[0].UpdateID)
	})
}

// TestVoiceProactiveStore_CatchupRecap_ZeroSlotsOnFailure verifies that failed
// eligibility, lease, budget, partial claim, and pre-commit synthesis failures
// consume zero proactive slots and leave all rows untouched.
func TestVoiceProactiveStore_CatchupRecap_ZeroSlotsOnFailure(t *testing.T) {
	ctx := context.Background()
	client := newTestEntClient(t)
	ps := NewVoiceProactiveStore(client)
	cs := NewVoiceContinuityStore(client)

	ownerID := uuid.NewString()
	otherOwnerID := uuid.NewString()
	deviceID := "vd_zero_slots"
	projID, agentID := uuid.NewString(), uuid.NewString()
	now := time.Now().UTC().Truncate(time.Microsecond)
	ownerUID := uuid.MustParse(ownerID)

	u1 := seedRecapUpdate(t, ps, ownerID, projID, agentID, "build", 1, now.Add(-30*time.Second), "Blocker 1.")
	u2 := seedRecapUpdate(t, ps, ownerID, projID, agentID, "deploy", 1, now.Add(-20*time.Second), "Blocker 2.")
	uPostCutoff := seedRecapUpdate(t, ps, ownerID, projID, agentID, "", 1, now.Add(5*time.Second), "Post-connect arrival.")
	uOtherOwner := seedRecapUpdate(t, ps, otherOwnerID, projID, agentID, "", 1, now.Add(-25*time.Second), "Other owner.")
	uExpired := seedUpdateWithDeliveryStatus(t, ps, ownerID, store.VoiceProactiveStatusExpired, now.Add(-2*time.Minute))
	uCardOnly := seedUpdateWithDeliveryStatus(t, ps, ownerID, store.VoiceProactiveStatusCardOnly, now.Add(-2*time.Minute))

	assertZeroSideEffects := func(msg string) {
		t.Helper()
		rateCount, err := client.VoiceProactiveRateEvent.Query().
			Where(voiceproactiverateevent.OwnerUserIDEQ(ownerUID)).
			Count(ctx)
		require.NoError(t, err)
		require.Equal(t, 0, rateCount, "%s: must consume 0 proactive slots", msg)

		attCount, err := client.VoicePlaybackAttempt.Query().
			Where(voiceplaybackattempt.OwnerUserIDEQ(ownerUID)).
			Count(ctx)
		require.NoError(t, err)
		require.Equal(t, 0, attCount, "%s: must insert 0 playback attempts", msg)

		got1, err := ps.GetUpdate(ctx, ownerID, u1.ID)
		require.NoError(t, err)
		require.Equal(t, store.VoiceProactiveRecapNone, got1.RecapState, "%s: u1 recap_state must stay none", msg)
	}

	// 1. Failed lease (no lease acquired yet).
	_, err := ps.ClaimCatchupRecap(ctx, store.VoiceProactiveRecapClaimInput{
		OwnerUserID:     ownerID,
		DeviceID:        deviceID,
		LeaseGeneration: 1,
		ConnectCutoffAt: now,
		Items:           recapKeysFor(u1, u2),
	})
	require.ErrorIs(t, err, store.ErrVoicePlaybackLeaseLost)
	assertZeroSideEffects("missing lease")

	leaseGen := acquireTestLease(t, cs, ownerID, deviceID, true)

	// 2. Stale lease generation.
	_, err = ps.ClaimCatchupRecap(ctx, store.VoiceProactiveRecapClaimInput{
		OwnerUserID:     ownerID,
		DeviceID:        deviceID,
		LeaseGeneration: leaseGen + 10,
		ConnectCutoffAt: now,
		Items:           recapKeysFor(u1, u2),
	})
	require.ErrorIs(t, err, store.ErrVoicePlaybackLeaseLost)
	assertZeroSideEffects("wrong lease gen")

	// 3. Failed eligibility: < 2 items, duplicate item IDs, cross-owner item.
	_, err = ps.ClaimCatchupRecap(ctx, store.VoiceProactiveRecapClaimInput{
		OwnerUserID:     ownerID,
		DeviceID:        deviceID,
		LeaseGeneration: leaseGen,
		ConnectCutoffAt: now,
		Items:           recapKeysFor(u1),
	})
	require.ErrorIs(t, err, store.ErrVoiceProactiveNotClaimable)
	assertZeroSideEffects("single item")

	_, err = ps.ClaimCatchupRecap(ctx, store.VoiceProactiveRecapClaimInput{
		OwnerUserID:     ownerID,
		DeviceID:        deviceID,
		LeaseGeneration: leaseGen,
		ConnectCutoffAt: now,
		Items:           recapKeysFor(u1, u1),
	})
	require.ErrorIs(t, err, store.ErrVoiceProactiveNotClaimable)
	assertZeroSideEffects("duplicate item")

	_, err = ps.ClaimCatchupRecap(ctx, store.VoiceProactiveRecapClaimInput{
		OwnerUserID:     ownerID,
		DeviceID:        deviceID,
		LeaseGeneration: leaseGen,
		ConnectCutoffAt: now,
		Items:           recapKeysFor(u1, uOtherOwner),
	})
	require.ErrorIs(t, err, store.ErrVoiceProactiveNotClaimable)
	assertZeroSideEffects("cross-owner item")

	// 4. Partial claim failures (u1 valid, second item invalid -> full rollback).
	badKeySource := recapKeysFor(u1, u2)
	badKeySource[1].SourceKey = "message:wrong"
	_, err = ps.ClaimCatchupRecap(ctx, store.VoiceProactiveRecapClaimInput{
		OwnerUserID:     ownerID,
		DeviceID:        deviceID,
		LeaseGeneration: leaseGen,
		ConnectCutoffAt: now,
		Items:           badKeySource,
	})
	require.ErrorIs(t, err, store.ErrVoiceProactiveNotClaimable)
	assertZeroSideEffects("partial wrong source_key")

	badKeyRev := recapKeysFor(u1, u2)
	badKeyRev[1].TopicRevision = 99
	_, err = ps.ClaimCatchupRecap(ctx, store.VoiceProactiveRecapClaimInput{
		OwnerUserID:     ownerID,
		DeviceID:        deviceID,
		LeaseGeneration: leaseGen,
		ConnectCutoffAt: now,
		Items:           badKeyRev,
	})
	require.ErrorIs(t, err, store.ErrVoiceProactiveNotClaimable)
	assertZeroSideEffects("partial wrong topic_revision")

	_, err = ps.ClaimCatchupRecap(ctx, store.VoiceProactiveRecapClaimInput{
		OwnerUserID:     ownerID,
		DeviceID:        deviceID,
		LeaseGeneration: leaseGen,
		ConnectCutoffAt: now,
		Items:           recapKeysFor(u1, uPostCutoff),
	})
	require.ErrorIs(t, err, store.ErrVoiceProactiveNotClaimable)
	assertZeroSideEffects("partial post-cutoff item")

	_, err = ps.ClaimCatchupRecap(ctx, store.VoiceProactiveRecapClaimInput{
		OwnerUserID:     ownerID,
		DeviceID:        deviceID,
		LeaseGeneration: leaseGen,
		ConnectCutoffAt: now,
		Items:           recapKeysFor(u1, uExpired),
	})
	require.ErrorIs(t, err, store.ErrVoiceProactiveNotClaimable)
	assertZeroSideEffects("partial expired item")

	_, err = ps.ClaimCatchupRecap(ctx, store.VoiceProactiveRecapClaimInput{
		OwnerUserID:     ownerID,
		DeviceID:        deviceID,
		LeaseGeneration: leaseGen,
		ConnectCutoffAt: now,
		Items:           recapKeysFor(u1, uCardOnly),
	})
	require.ErrorIs(t, err, store.ErrVoiceProactiveNotClaimable)
	assertZeroSideEffects("partial card_only item")

	// 5. Pre-commit synthesis failure: ListUpdatesForCatchupRecap runs,
	// synthesis fails before onBeforeFrames (ClaimCatchupRecap never called) ->
	// 0 slots consumed and both items remain eligible on reconnect.
	eligible, err := ps.ListUpdatesForCatchupRecap(ctx, ownerID, now, 50)
	require.NoError(t, err)
	require.Len(t, eligible, 2)
	assertZeroSideEffects("pre-commit synthesis failure")

	// 6. Failed budget: exhaust 1/min slot via ClaimDigestOffer -> recap fails
	// with ErrVoiceProactiveRateLimited, consumes 0 extra slots, leaves u1/u2 none.
	_, err = ps.ClaimDigestOffer(ctx, store.VoiceProactiveDigestClaimInput{
		OwnerUserID:     ownerID,
		DeviceID:        deviceID,
		LeaseGeneration: leaseGen,
		Now:             now,
	})
	require.NoError(t, err)

	_, err = ps.ClaimCatchupRecap(ctx, store.VoiceProactiveRecapClaimInput{
		OwnerUserID:     ownerID,
		DeviceID:        deviceID,
		LeaseGeneration: leaseGen,
		ConnectCutoffAt: now,
		Items:           recapKeysFor(u1, u2),
	})
	require.ErrorIs(t, err, store.ErrVoiceProactiveRateLimited)

	rateCount, err := client.VoiceProactiveRateEvent.Query().
		Where(voiceproactiverateevent.OwnerUserIDEQ(ownerUID)).
		Count(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, rateCount, "failed budget check must not add a second rate event")

	recapAttCount, err := client.VoicePlaybackAttempt.Query().
		Where(
			voiceplaybackattempt.OwnerUserIDEQ(ownerUID),
			voiceplaybackattempt.ItemKindEQ(voiceplaybackattempt.ItemKindProactiveCatchupRecap),
		).
		Count(ctx)
	require.NoError(t, err)
	require.Equal(t, 0, recapAttCount)

	got1, err := ps.GetUpdate(ctx, ownerID, u1.ID)
	require.NoError(t, err)
	require.Equal(t, store.VoiceProactiveRecapNone, got1.RecapState)
}

// TestVoiceProactiveStore_CatchupRecap_PostCommitStopDisconnectNoRefundNoReoffer
// verifies that post-commit barge-in, stop, or disconnect settles terminal
// recap_state='interrupted', does not refund the proactive rate slot, and does
// not re-offer the batch on reconnect.
func TestVoiceProactiveStore_CatchupRecap_PostCommitStopDisconnectNoRefundNoReoffer(t *testing.T) {
	ctx := context.Background()

	for _, outcome := range []string{"barge_in", "stopped", "disconnected"} {
		t.Run(outcome, func(t *testing.T) {
			client := newTestEntClient(t)
			ps := NewVoiceProactiveStore(client)
			cs := NewVoiceContinuityStore(client)

			ownerID := uuid.NewString()
			ownerUID := uuid.MustParse(ownerID)
			deviceID := "vd_interrupt_" + outcome
			projID, agentID := uuid.NewString(), uuid.NewString()
			now := time.Now().UTC().Truncate(time.Microsecond)
			leaseGen := acquireTestLease(t, cs, ownerID, deviceID, true)

			u1 := seedRecapUpdate(t, ps, ownerID, projID, agentID, "", 1, now.Add(-20*time.Second), "Item 1.")
			u2 := seedRecapUpdate(t, ps, ownerID, projID, agentID, "", 1, now.Add(-10*time.Second), "Item 2.")

			claim, err := ps.ClaimCatchupRecap(ctx, store.VoiceProactiveRecapClaimInput{
				OwnerUserID:     ownerID,
				DeviceID:        deviceID,
				LeaseGeneration: leaseGen,
				ConnectCutoffAt: now,
				Items:           recapKeysFor(u1, u2),
			})
			require.NoError(t, err)

			// Settle interrupted (stop/disconnect/barge_in).
			settled, err := ps.SettleCatchupRecap(ctx, ownerID, claim.ClaimID, claim.AttemptID, leaseGen, false, outcome, now.Add(2*time.Second))
			require.NoError(t, err)
			require.Equal(t, int64(2), settled)

			// No refund: rate slot remains consumed and budget remains exhausted.
			allowed, err := ps.CheckRateBudget(ctx, ownerID)
			require.NoError(t, err)
			require.False(t, allowed, "post-commit interruption must not refund proactive rate slot")

			rateCount, err := client.VoiceProactiveRateEvent.Query().
				Where(voiceproactiverateevent.OwnerUserIDEQ(ownerUID)).
				Count(ctx)
			require.NoError(t, err)
			require.Equal(t, 1, rateCount)

			// Attempt row settled to interrupted.
			att, err := client.VoicePlaybackAttempt.Get(ctx, uuid.MustParse(claim.AttemptID))
			require.NoError(t, err)
			require.Equal(t, voiceplaybackattempt.ItemKindProactiveCatchupRecap, att.ItemKind)
			require.Equal(t, voiceplaybackattempt.StateInterrupted, att.State)
			require.NotNil(t, att.EndedAt)

			// No re-offer on reconnect.
			eligible, err := ps.ListUpdatesForCatchupRecap(ctx, ownerID, now.Add(time.Minute), 50)
			require.NoError(t, err)
			require.Empty(t, eligible)

			for _, id := range []string{u1.ID, u2.ID} {
				got, err := ps.GetUpdate(ctx, ownerID, id)
				require.NoError(t, err)
				require.Equal(t, store.VoiceProactiveRecapInterrupted, got.RecapState)
				require.Equal(t, outcome, got.RecapOutcome)
				require.NotNil(t, got.RecapSettledAt)
				require.Equal(t, store.VoiceProactiveStatusPending, got.DeliveryStatus)
			}
		})
	}
}

// TestVoiceProactiveStore_CatchupRecap_StaleACK_Supersession_And_Abandonment
// verifies settlement fencing against stale/duplicate ACKs, eligibility of new
// topic revisions after supersession, and lease-generation abandonment recovery.
func TestVoiceProactiveStore_CatchupRecap_StaleACK_Supersession_And_Abandonment(t *testing.T) {
	ctx := context.Background()
	client := newTestEntClient(t)
	ps := NewVoiceProactiveStore(client)
	cs := NewVoiceContinuityStore(client)

	ownerID := uuid.NewString()
	ownerUID := uuid.MustParse(ownerID)
	projID, agentID := uuid.NewString(), uuid.NewString()
	now := time.Now().UTC().Truncate(time.Microsecond)

	// Acquire gen=1 on Tab A and claim [u1_v1, u2].
	gen1 := acquireTestLease(t, cs, ownerID, "vd_tab_a", true)
	u1v1 := seedRecapUpdate(t, ps, ownerID, projID, agentID, "release-gate", 1, now.Add(-30*time.Second), "Gate failing rev 1.")
	u2 := seedRecapUpdate(t, ps, ownerID, projID, agentID, "docs-check", 1, now.Add(-20*time.Second), "Docs check failing.")

	claim1, err := ps.ClaimCatchupRecap(ctx, store.VoiceProactiveRecapClaimInput{
		OwnerUserID:     ownerID,
		DeviceID:        "vd_tab_a",
		LeaseGeneration: gen1,
		ConnectCutoffAt: now,
		Items:           recapKeysFor(u1v1, u2),
	})
	require.NoError(t, err)

	// Stale ACK checks while still claimed: wrong claim_id, wrong attempt_id, wrong lease_gen -> 0-row no-op.
	n, err := ps.SettleCatchupRecap(ctx, ownerID, uuid.NewString(), claim1.AttemptID, gen1, true, "completed", now.Add(time.Second))
	require.NoError(t, err)
	require.Equal(t, int64(0), n)

	n, err = ps.SettleCatchupRecap(ctx, ownerID, claim1.ClaimID, uuid.NewString(), gen1, true, "completed", now.Add(time.Second))
	require.NoError(t, err)
	require.Equal(t, int64(0), n)

	n, err = ps.SettleCatchupRecap(ctx, ownerID, claim1.ClaimID, claim1.AttemptID, gen1+1, true, "completed", now.Add(time.Second))
	require.NoError(t, err)
	require.Equal(t, int64(0), n)

	// Verify rows are still claimed after rejected stale ACKs.
	gotStillClaimed, err := ps.GetUpdate(ctx, ownerID, u1v1.ID)
	require.NoError(t, err)
	require.Equal(t, store.VoiceProactiveRecapClaimed, gotStillClaimed.RecapState)

	// Tab A crashes before ACK; Tab B takes over gen=2 and runs AbandonStaleRecapClaims.
	gen2 := acquireTestLease(t, cs, ownerID, "vd_tab_b", true)
	require.Greater(t, gen2, gen1)

	abandoned, err := ps.AbandonStaleRecapClaims(ctx, ownerID, gen2, now.Add(3*time.Second))
	require.NoError(t, err)
	require.Equal(t, int64(2), abandoned)

	att1, err := client.VoicePlaybackAttempt.Get(ctx, uuid.MustParse(claim1.AttemptID))
	require.NoError(t, err)
	require.Equal(t, voiceplaybackattempt.StateAbandoned, att1.State)
	require.NotNil(t, att1.EndedAt)

	for _, id := range []string{u1v1.ID, u2.ID} {
		got, err := ps.GetUpdate(ctx, ownerID, id)
		require.NoError(t, err)
		require.Equal(t, store.VoiceProactiveRecapAbandoned, got.RecapState)
		require.Equal(t, store.VoiceProactiveRecapAbandoned, got.RecapOutcome)
		require.NotNil(t, got.RecapSettledAt)
	}

	// Late completed ACK from crashed Tab A must be a 0-row no-op and never overwrite abandoned.
	n, err = ps.SettleCatchupRecap(ctx, ownerID, claim1.ClaimID, claim1.AttemptID, gen1, true, "completed", now.Add(4*time.Second))
	require.NoError(t, err)
	require.Equal(t, int64(0), n)
	gotAfterLateACK, err := ps.GetUpdate(ctx, ownerID, u1v1.ID)
	require.NoError(t, err)
	require.Equal(t, store.VoiceProactiveRecapAbandoned, gotAfterLateACK.RecapState)

	// Supersede topic "release-gate" and create topic_revision=2 plus a new item u3.
	require.NoError(t, ps.SupersedeTopicUpdates(ctx, ownerID, projID, agentID, "release-gate", store.VoiceProactiveTopicSuperseded, now.Add(5*time.Second)))
	u1v2 := seedRecapUpdate(t, ps, ownerID, projID, agentID, "release-gate", 2, now.Add(6*time.Second), "Gate failing rev 2.")
	u3 := seedRecapUpdate(t, ps, ownerID, projID, agentID, "lint-check", 1, now.Add(7*time.Second), "Lint check failing.")

	// Next reconnect cutoff sees strictly [u1v2, u3] (not abandoned u1v1/u2).
	reconnectCutoff := now.Add(10 * time.Second)
	eligible, err := ps.ListUpdatesForCatchupRecap(ctx, ownerID, reconnectCutoff, 50)
	require.NoError(t, err)
	require.Len(t, eligible, 2)
	require.Equal(t, u1v2.ID, eligible[0].ID)
	require.Equal(t, u3.ID, eligible[1].ID)

	// Clear old rate event (simulate > 60s elapsed) and claim + complete [u1v2, u3] on gen2.
	_, err = client.VoiceProactiveRateEvent.Delete().
		Where(voiceproactiverateevent.OwnerUserIDEQ(ownerUID)).
		Exec(ctx)
	require.NoError(t, err)

	claim2, err := ps.ClaimCatchupRecap(ctx, store.VoiceProactiveRecapClaimInput{
		OwnerUserID:     ownerID,
		DeviceID:        "vd_tab_b",
		LeaseGeneration: gen2,
		ConnectCutoffAt: reconnectCutoff,
		Items:           recapKeysFor(u1v2, u3),
	})
	require.NoError(t, err)

	settled, err := ps.SettleCatchupRecap(ctx, ownerID, claim2.ClaimID, claim2.AttemptID, gen2, true, "completed", now.Add(12*time.Second))
	require.NoError(t, err)
	require.Equal(t, int64(2), settled)

	// Duplicate completed ACK is a 0-row no-op.
	dup, err := ps.SettleCatchupRecap(ctx, ownerID, claim2.ClaimID, claim2.AttemptID, gen2, true, "completed", now.Add(13*time.Second))
	require.NoError(t, err)
	require.Equal(t, int64(0), dup)
}

// TestVoiceProactiveStore_CatchupRecap_PreservesPendingAndManualPlay verifies
// that recap claim/settlement never mutates delivery_status, attempt_state,
// claimed_lease_gen, revision, or cursor_seq, preserving CountActionableUpdates
// and explicit manual Play (ClaimForManualSpeech with original ExpectedRevision).
func TestVoiceProactiveStore_CatchupRecap_PreservesPendingAndManualPlay(t *testing.T) {
	ctx := context.Background()
	client := newTestEntClient(t)
	ps := NewVoiceProactiveStore(client)
	cs := NewVoiceContinuityStore(client)

	ownerID := uuid.NewString()
	deviceID := "vd_manual_preserve"
	projID, agentID := uuid.NewString(), uuid.NewString()
	now := time.Now().UTC().Truncate(time.Microsecond)
	leaseGen := acquireTestLease(t, cs, ownerID, deviceID, true)

	u1 := seedRecapUpdate(t, ps, ownerID, projID, agentID, "", 1, now.Add(-3*time.Minute), "Older blocker.")
	u2 := seedRecapUpdate(t, ps, ownerID, projID, agentID, "", 1, now.Add(-20*time.Second), "Recent blocker.")

	actionableBefore, err := ps.CountActionableUpdates(ctx, ownerID)
	require.NoError(t, err)
	require.Equal(t, 2, actionableBefore)

	claim, err := ps.ClaimCatchupRecap(ctx, store.VoiceProactiveRecapClaimInput{
		OwnerUserID:     ownerID,
		DeviceID:        deviceID,
		LeaseGeneration: leaseGen,
		ConnectCutoffAt: now,
		Items:           recapKeysFor(u1, u2),
	})
	require.NoError(t, err)

	// Verify card columns are strictly untouched after claim.
	for _, orig := range []*store.VoiceProactiveUpdate{u1, u2} {
		got, err := ps.GetUpdate(ctx, ownerID, orig.ID)
		require.NoError(t, err)
		require.Equal(t, store.VoiceProactiveRecapClaimed, got.RecapState)
		require.Equal(t, orig.DeliveryStatus, got.DeliveryStatus)
		require.Equal(t, orig.AttemptState, got.AttemptState)
		require.Equal(t, orig.ClaimedLeaseGen, got.ClaimedLeaseGen)
		require.Equal(t, orig.Revision, got.Revision)
		require.Equal(t, orig.CursorSeq, got.CursorSeq)
	}

	settled, err := ps.SettleCatchupRecap(ctx, ownerID, claim.ClaimID, claim.AttemptID, leaseGen, true, "completed", now.Add(time.Second))
	require.NoError(t, err)
	require.Equal(t, int64(2), settled)

	// Verify card columns and CountActionableUpdates remain untouched after settlement.
	actionableAfter, err := ps.CountActionableUpdates(ctx, ownerID)
	require.NoError(t, err)
	require.Equal(t, 2, actionableAfter)

	got2, err := ps.GetUpdate(ctx, ownerID, u2.ID)
	require.NoError(t, err)
	require.Equal(t, store.VoiceProactiveRecapCompleted, got2.RecapState)
	require.Equal(t, store.VoiceProactiveStatusPending, got2.DeliveryStatus)
	require.Equal(t, store.VoiceProactiveAttemptNone, got2.AttemptState)
	require.Equal(t, int64(0), got2.ClaimedLeaseGen)
	require.Equal(t, u2.Revision, got2.Revision)
	require.Equal(t, u2.CursorSeq, got2.CursorSeq)

	// Background MoveExpiredPendingToCatchUp bumps revision/cursor_seq on u1,
	// but u1 remains completed (never re-eligible for recap).
	moved, err := ps.MoveExpiredPendingToCatchUp(ctx, ownerID, now.Add(-2*time.Minute), now.Add(2*time.Second))
	require.NoError(t, err)
	require.Equal(t, 1, moved)

	eligibleAfterMove, err := ps.ListUpdatesForCatchupRecap(ctx, ownerID, now.Add(time.Minute), 50)
	require.NoError(t, err)
	require.Empty(t, eligibleAfterMove)

	// Explicit manual Play on u2 with original ExpectedRevision still succeeds
	// even while automatic rate budget is exhausted.
	manual, err := ps.ClaimForManualSpeech(ctx, store.VoiceProactiveSpeechClaimInput{
		OwnerUserID:      ownerID,
		UpdateID:         u2.ID,
		DeviceID:         deviceID,
		LeaseGeneration:  leaseGen,
		ExpectedRevision: u2.Revision,
		Now:              now.Add(3 * time.Second),
	})
	require.NoError(t, err)
	require.Equal(t, store.VoiceProactiveStatusClaiming, manual.Update.DeliveryStatus)
	require.Equal(t, u2.Revision+1, manual.Update.Revision)
}

// TestVoiceContinuityStore_ProactiveCatchupRecapItemKind exercises both
// item-kind validators in VoiceContinuityStore (StartPlaybackAttempt and
// ListReplayOfferedItemIDs) for store.VoicePlaybackItemProactiveCatchupRecap.
func TestVoiceContinuityStore_ProactiveCatchupRecapItemKind(t *testing.T) {
	ctx := context.Background()
	client := newTestEntClient(t)
	cs := NewVoiceContinuityStore(client)

	ownerID := uuid.NewString()
	deviceID := "vd_continuity_recap"
	leaseGen := acquireTestLease(t, cs, ownerID, deviceID, true)

	recapClaimID := uuid.NewString()
	att, err := cs.StartPlaybackAttempt(ctx, store.StartPlaybackAttemptInput{
		OwnerUserID:     ownerID,
		ItemKind:        store.VoicePlaybackItemProactiveCatchupRecap,
		ItemID:          recapClaimID,
		DeviceID:        deviceID,
		LeaseGeneration: leaseGen,
	})
	require.NoError(t, err)
	require.Equal(t, store.VoicePlaybackItemProactiveCatchupRecap, att.ItemKind)
	require.Equal(t, recapClaimID, att.ItemID)
	require.Equal(t, store.VoicePlaybackAttemptStarted, att.State)

	ok, err := cs.FinishPlaybackAttempt(ctx, ownerID, att.ID, store.VoicePlaybackAttemptInterrupted)
	require.NoError(t, err)
	require.True(t, ok)

	offeredRecap, err := cs.ListReplayOfferedItemIDs(ctx, ownerID, store.VoicePlaybackItemProactiveCatchupRecap)
	require.NoError(t, err)
	require.Equal(t, []string{recapClaimID}, offeredRecap)

	// Isolated from proactive_digest and proactive_update queries.
	offeredDigest, err := cs.ListReplayOfferedItemIDs(ctx, ownerID, store.VoicePlaybackItemProactiveDigest)
	require.NoError(t, err)
	require.Empty(t, offeredDigest)
}

// TestVoiceProactiveUpdate_JSONOmitsRecapFields pins that none of the 7
// internal recap_* fields leak onto HTTP JSON wire responses for either
// default untouched rows or populated claimed/settled rows.
func TestVoiceProactiveUpdate_JSONOmitsRecapFields(t *testing.T) {
	ctx := context.Background()
	client := newTestEntClient(t)
	ps := NewVoiceProactiveStore(client)
	cs := NewVoiceContinuityStore(client)

	ownerID := uuid.NewString()
	deviceID := "vd_json_pin"
	projID, agentID := uuid.NewString(), uuid.NewString()
	now := time.Now().UTC().Truncate(time.Microsecond)
	leaseGen := acquireTestLease(t, cs, ownerID, deviceID, true)

	u1 := seedRecapUpdate(t, ps, ownerID, projID, agentID, "", 1, now.Add(-20*time.Second), "Untouched blocker 1.")
	u2 := seedRecapUpdate(t, ps, ownerID, projID, agentID, "", 1, now.Add(-10*time.Second), "Untouched blocker 2.")

	forbiddenKeys := []string{
		"recap_state",
		"recap_claim_id",
		"recap_attempt_id",
		"recap_lease_gen",
		"recap_claimed_at",
		"recap_settled_at",
		"recap_outcome",
	}

	assertNoRecapJSON := func(label string, u *store.VoiceProactiveUpdate) {
		t.Helper()
		raw, err := json.Marshal(u)
		require.NoError(t, err)
		var decoded map[string]any
		require.NoError(t, json.Unmarshal(raw, &decoded))
		for _, k := range forbiddenKeys {
			_, present := decoded[k]
			require.False(t, present, "%s: JSON wire payload must not expose internal key %q (payload=%s)", label, k, string(raw))
		}
	}

	// 1. Default untouched row (RecapState == "none").
	require.Equal(t, store.VoiceProactiveRecapNone, u1.RecapState)
	assertNoRecapJSON("default untouched row", u1)

	// 2. Populated claimed + settled row (all 7 recap_* fields non-zero).
	claim, err := ps.ClaimCatchupRecap(ctx, store.VoiceProactiveRecapClaimInput{
		OwnerUserID:     ownerID,
		DeviceID:        deviceID,
		LeaseGeneration: leaseGen,
		ConnectCutoffAt: now,
		Items:           recapKeysFor(u1, u2),
	})
	require.NoError(t, err)
	settled, err := ps.SettleCatchupRecap(ctx, ownerID, claim.ClaimID, claim.AttemptID, leaseGen, true, "completed", now.Add(time.Second))
	require.NoError(t, err)
	require.Equal(t, int64(2), settled)

	populated, err := ps.GetUpdate(ctx, ownerID, u1.ID)
	require.NoError(t, err)
	require.Equal(t, store.VoiceProactiveRecapCompleted, populated.RecapState)
	require.NotEmpty(t, populated.RecapClaimID)
	require.NotEmpty(t, populated.RecapAttemptID)
	require.Equal(t, leaseGen, populated.RecapLeaseGen)
	require.NotNil(t, populated.RecapClaimedAt)
	require.NotNil(t, populated.RecapSettledAt)
	require.Equal(t, "completed", populated.RecapOutcome)
	assertNoRecapJSON("populated settled row", populated)
}

// TestVoiceProactiveStore_CatchupRecap_LateGen1ACKAfterGen2TakeoverBeforeAbandonment
// verifies that once gen2 takes over the playback lease, a late gen1 completed
// ACK arriving BEFORE AbandonStaleRecapClaims runs is rejected as a 0-row
// no-op, leaving the rows claimed until AbandonStaleRecapClaims transitions
// them to abandoned.
func TestVoiceProactiveStore_CatchupRecap_LateGen1ACKAfterGen2TakeoverBeforeAbandonment(t *testing.T) {
	ctx := context.Background()
	client := newTestEntClient(t)
	ps := NewVoiceProactiveStore(client)
	cs := NewVoiceContinuityStore(client)

	ownerID := uuid.NewString()
	projID, agentID := uuid.NewString(), uuid.NewString()
	now := time.Now().UTC().Truncate(time.Microsecond)

	// Tab A acquires gen1 and claims [u1, u2].
	gen1 := acquireTestLease(t, cs, ownerID, "vd_tab_a", true)
	u1 := seedRecapUpdate(t, ps, ownerID, projID, agentID, "", 1, now.Add(-20*time.Second), "Item 1.")
	u2 := seedRecapUpdate(t, ps, ownerID, projID, agentID, "", 1, now.Add(-10*time.Second), "Item 2.")

	claim1, err := ps.ClaimCatchupRecap(ctx, store.VoiceProactiveRecapClaimInput{
		OwnerUserID:     ownerID,
		DeviceID:        "vd_tab_a",
		LeaseGeneration: gen1,
		ConnectCutoffAt: now,
		Items:           recapKeysFor(u1, u2),
	})
	require.NoError(t, err)

	// Tab B takes over the playback lease at gen2 (AbandonStaleRecapClaims has
	// NOT run yet).
	gen2 := acquireTestLease(t, cs, ownerID, "vd_tab_b", true)
	require.Greater(t, gen2, gen1)

	// Late gen1 completed ACK arrives in the pre-abandonment window -> must be
	// rejected as a 0-row no-op.
	n, err := ps.SettleCatchupRecap(ctx, ownerID, claim1.ClaimID, claim1.AttemptID, gen1, true, "completed", now.Add(time.Second))
	require.NoError(t, err)
	require.Equal(t, int64(0), n, "late gen1 completed ACK after gen2 takeover must be fenced out even before abandonment")

	// Attempt remains started and rows remain claimed until abandonment runs.
	att, err := client.VoicePlaybackAttempt.Get(ctx, uuid.MustParse(claim1.AttemptID))
	require.NoError(t, err)
	require.Equal(t, voiceplaybackattempt.StateStarted, att.State)
	for _, id := range []string{u1.ID, u2.ID} {
		got, err := ps.GetUpdate(ctx, ownerID, id)
		require.NoError(t, err)
		require.Equal(t, store.VoiceProactiveRecapClaimed, got.RecapState)
		require.Empty(t, got.RecapOutcome)
		require.Nil(t, got.RecapSettledAt)
	}

	// AbandonStaleRecapClaims on gen2 now cleanly abandons the stale gen1 claim.
	abandoned, err := ps.AbandonStaleRecapClaims(ctx, ownerID, gen2, now.Add(2*time.Second))
	require.NoError(t, err)
	require.Equal(t, int64(2), abandoned)

	attAfter, err := client.VoicePlaybackAttempt.Get(ctx, uuid.MustParse(claim1.AttemptID))
	require.NoError(t, err)
	require.Equal(t, voiceplaybackattempt.StateAbandoned, attAfter.State)
	for _, id := range []string{u1.ID, u2.ID} {
		got, err := ps.GetUpdate(ctx, ownerID, id)
		require.NoError(t, err)
		require.Equal(t, store.VoiceProactiveRecapAbandoned, got.RecapState)
		require.Equal(t, store.VoiceProactiveRecapAbandoned, got.RecapOutcome)
		require.NotNil(t, got.RecapSettledAt)
	}
}

// TestVoiceProactiveStore_CatchupRecap_ExpiredLeaseBlocksCompletionPreservesInterrupt
// pins that once a playback lease has expired in DB time, a late completed ACK
// settles 0 rows (no completion credit), while explicit disconnect/interrupt
// settlement on the same un-superseded generation and subsequent abandonment
// recovery remain intact.
func TestVoiceProactiveStore_CatchupRecap_ExpiredLeaseBlocksCompletionPreservesInterrupt(t *testing.T) {
	ctx := context.Background()
	client := newTestEntClient(t)
	ps := NewVoiceProactiveStore(client)
	cs := NewVoiceContinuityStore(client)

	ownerID := uuid.NewString()
	ownerUID := uuid.MustParse(ownerID)
	projID, agentID := uuid.NewString(), uuid.NewString()
	now := time.Now().UTC().Truncate(time.Microsecond)

	gen1 := acquireTestLease(t, cs, ownerID, "vd_tab_a", true)
	u1 := seedRecapUpdate(t, ps, ownerID, projID, agentID, "", 1, now.Add(-20*time.Second), "Item 1.")
	u2 := seedRecapUpdate(t, ps, ownerID, projID, agentID, "", 1, now.Add(-10*time.Second), "Item 2.")

	claim1, err := ps.ClaimCatchupRecap(ctx, store.VoiceProactiveRecapClaimInput{
		OwnerUserID:     ownerID,
		DeviceID:        "vd_tab_a",
		LeaseGeneration: gen1,
		ConnectCutoffAt: now,
		Items:           recapKeysFor(u1, u2),
	})
	require.NoError(t, err)

	// Force lease expiry in DB time (expires_at_ms in the past, same generation).
	past := now.Add(-5 * time.Second)
	_, err = client.VoicePlaybackLease.Update().
		Where(voiceplaybacklease.IDEQ(ownerUID)).
		SetExpiresAt(past).
		SetExpiresAtMs(past.UnixMilli()).
		Save(ctx)
	require.NoError(t, err)

	// Late completed ACK on expired lease must settle 0 rows (no completion credit).
	n, err := ps.SettleCatchupRecap(ctx, ownerID, claim1.ClaimID, claim1.AttemptID, gen1, true, "completed", time.Time{})
	require.NoError(t, err)
	require.Equal(t, int64(0), n, "expired lease must block completion credit")

	att, err := client.VoicePlaybackAttempt.Get(ctx, uuid.MustParse(claim1.AttemptID))
	require.NoError(t, err)
	require.Equal(t, voiceplaybackattempt.StateStarted, att.State)
	got1, err := ps.GetUpdate(ctx, ownerID, u1.ID)
	require.NoError(t, err)
	require.Equal(t, store.VoiceProactiveRecapClaimed, got1.RecapState)

	// Interruption teardown on the same un-superseded generation still succeeds.
	interrupted, err := ps.SettleCatchupRecap(ctx, ownerID, claim1.ClaimID, claim1.AttemptID, gen1, false, "disconnected", time.Time{})
	require.NoError(t, err)
	require.Equal(t, int64(2), interrupted)

	attAfter, err := client.VoicePlaybackAttempt.Get(ctx, uuid.MustParse(claim1.AttemptID))
	require.NoError(t, err)
	require.Equal(t, voiceplaybackattempt.StateInterrupted, attAfter.State)
	got1After, err := ps.GetUpdate(ctx, ownerID, u1.ID)
	require.NoError(t, err)
	require.Equal(t, store.VoiceProactiveRecapInterrupted, got1After.RecapState)
	require.Equal(t, "disconnected", got1After.RecapOutcome)
}
