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
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/entc"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/voiceplaybackattempt"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/voiceplaybacklease"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/voiceproactiverateevent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/voiceproactiveupdate"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const maxVoiceRecapOutcomeLen = 32

// ListUpdatesForCatchupRecap returns open, non-dismissed, unexpired proactive
// updates in pending or catch_up status with recap_state='none' created
// strictly before connectCutoffAt (ptone/scion#12731). Uses the authoritative
// database clock for expiry filtering.
func (s *VoiceProactiveStore) ListUpdatesForCatchupRecap(
	ctx context.Context,
	ownerUserID string,
	connectCutoffAt time.Time,
	limit int,
) ([]*store.VoiceProactiveUpdate, error) {
	ownerUID, err := parseUUID(ownerUserID)
	if err != nil {
		return nil, err
	}
	if connectCutoffAt.IsZero() {
		return nil, errors.New("voice proactive store: connect_cutoff_at is required")
	}
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	drv, ok := entc.SQLDriver(s.client.Driver())
	if !ok || drv.DB() == nil {
		return nil, errors.New("voice proactive store: not backed by a *sql.DB")
	}
	var dbNowMs int64
	if err := drv.DB().QueryRowContext(ctx, s.dbNowMsQuery()).Scan(&dbNowMs); err != nil {
		return nil, fmt.Errorf("voice proactive store: read db clock: %w", err)
	}
	dbNow := time.UnixMilli(dbNowMs).UTC()
	cutoff := connectCutoffAt.UTC().Truncate(time.Microsecond)

	rows, err := s.client.VoiceProactiveUpdate.Query().
		Where(
			voiceproactiveupdate.OwnerUserIDEQ(ownerUID),
			voiceproactiveupdate.RecapStateEQ(voiceproactiveupdate.RecapStateNone),
			voiceproactiveupdate.DeliveryStatusIn(
				voiceproactiveupdate.DeliveryStatusPending,
				voiceproactiveupdate.DeliveryStatusCatchUp,
			),
			voiceproactiveupdate.TopicStateEQ(voiceproactiveupdate.TopicStateOpen),
			voiceproactiveupdate.DismissedAtIsNil(),
			voiceproactiveupdate.CreatedAtLT(cutoff),
			voiceproactiveupdate.ExpiresAtGT(dbNow),
		).
		Order(
			ent.Asc(voiceproactiveupdate.FieldCreatedAt),
			ent.Asc(voiceproactiveupdate.FieldCursorSeq),
		).
		Limit(limit).
		All(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	out := make([]*store.VoiceProactiveUpdate, 0, len(rows))
	for _, r := range rows {
		out = append(out, entVoiceProactiveUpdateToStore(r))
	}
	return out, nil
}

type validatedRecapItem struct {
	updateUID     uuid.UUID
	updateID      string
	sourceKey     string
	topicRevision int64
}

// ClaimCatchupRecap atomically claims >= 2 distinct pre-connect proactive
// updates for a grouped catch-up recap inside a single write transaction
// (ptone/scion#12731):
//  1. Verifies live playback lease ownership via ContinuityStore.VerifyLeaseInTx.
//  2. Serializes per-owner concurrent claims via lockOwnerPrefsRow.
//  3. Evaluates the user-wide proactive rate budget (1/min, 3/10min) against
//     the authoritative database clock.
//  4. Inserts 1 voice_playback_attempts row (item_kind: proactive_catchup_recap,
//     state: started).
//  5. Conditionally transitions every exact key tuple
//     (owner_user_id, update_id, source_key, topic_revision) from
//     recap_state='none' to 'claimed' without mutating delivery_status,
//     attempt_state, claimed_lease_gen, revision, or cursor_seq. Any partial
//     mismatch rolls back the entire transaction (0 proactive slots consumed).
//  6. Inserts 1 voice_proactive_rate_events row (kind: digest_offer, null
//     update_id) in the same transaction so recap shares the existing
//     user-wide proactive rate allowance without adding a new budget.
func (s *VoiceProactiveStore) ClaimCatchupRecap(
	ctx context.Context,
	in store.VoiceProactiveRecapClaimInput,
) (*store.VoiceProactiveRecapClaimResult, error) {
	ownerUID, err := parseUUID(in.OwnerUserID)
	if err != nil {
		return nil, err
	}
	deviceID := trimToMaxLen(strings.TrimSpace(in.DeviceID), maxVoiceDeviceIDLen)
	if deviceID == "" {
		return nil, errors.New("voice proactive store: device_id is required")
	}
	if in.ConnectCutoffAt.IsZero() {
		return nil, errors.New("voice proactive store: connect_cutoff_at is required")
	}

	var claimUID uuid.UUID
	if strings.TrimSpace(in.ClaimID) != "" {
		claimUID, err = parseUUID(in.ClaimID)
		if err != nil {
			return nil, err
		}
	} else {
		claimUID = uuid.New()
	}

	if len(in.Items) < 2 {
		return nil, store.ErrVoiceProactiveNotClaimable
	}
	seenIDs := make(map[uuid.UUID]struct{}, len(in.Items))
	items := make([]validatedRecapItem, 0, len(in.Items))
	for _, item := range in.Items {
		if item.OwnerUserID != in.OwnerUserID {
			return nil, store.ErrVoiceProactiveNotClaimable
		}
		if strings.TrimSpace(item.SourceKey) == "" || item.TopicRevision <= 0 {
			return nil, store.ErrVoiceProactiveNotClaimable
		}
		itemUID, parseErr := parseUUID(item.UpdateID)
		if parseErr != nil {
			return nil, store.ErrVoiceProactiveNotClaimable
		}
		if _, dup := seenIDs[itemUID]; dup {
			return nil, store.ErrVoiceProactiveNotClaimable
		}
		seenIDs[itemUID] = struct{}{}
		items = append(items, validatedRecapItem{
			updateUID:     itemUID,
			updateID:      itemUID.String(),
			sourceKey:     item.SourceKey,
			topicRevision: item.TopicRevision,
		})
	}
	if len(items) < 2 {
		return nil, store.ErrVoiceProactiveNotClaimable
	}

	cutoff := in.ConnectCutoffAt.UTC().Truncate(time.Microsecond)

	tx, txClient, err := s.beginSQLTx(ctx)
	if err != nil {
		return nil, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	// 1. Verify live playback lease and acquire per-owner lease lock first
	// (lock order: lease -> prefs).
	contStore := NewVoiceContinuityStore(s.client)
	if err := contStore.VerifyLeaseInTx(ctx, tx, in.OwnerUserID, deviceID, in.LeaseGeneration); err != nil {
		return nil, err
	}

	// 2. Serialize per-owner concurrent claims.
	if err := lockOwnerPrefsRow(ctx, txClient, ownerUID); err != nil {
		return nil, err
	}

	// 3. Read fresh post-lock DB wall clock (clock_timestamp() on Postgres)
	// AFTER both locks are held and recheck lease ownership + expiry so a lock
	// wait on voice_proactive_preferences across expires_at_ms cannot claim
	// updates or charge a proactive slot on an expired lease.
	var dbNowMs int64
	if err := tx.QueryRowContext(ctx, s.dbNowMsQuery()).Scan(&dbNowMs); err != nil {
		return nil, fmt.Errorf("voice proactive store: read db clock: %w", err)
	}
	leaseRow, err := txClient.VoicePlaybackLease.Query().
		Where(voiceplaybacklease.IDEQ(ownerUID)).
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, store.ErrVoicePlaybackLeaseLost
		}
		return nil, mapError(err)
	}
	if leaseRow.DeviceID != deviceID || leaseRow.Generation != in.LeaseGeneration || leaseRow.ExpiresAtMs <= dbNowMs {
		return nil, store.ErrVoicePlaybackLeaseLost
	}
	dbNow := time.UnixMilli(dbNowMs).UTC()

	rateEvents, err := txClient.VoiceProactiveRateEvent.Query().
		Where(
			voiceproactiverateevent.OwnerUserIDEQ(ownerUID),
			voiceproactiverateevent.ClaimedAtMsGT(dbNowMs-proactiveRateWindowLongMs),
		).
		All(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	shortCount := 0
	for _, ev := range rateEvents {
		if ev.ClaimedAtMs > dbNowMs-proactiveRateWindowShortMs {
			shortCount++
		}
	}
	if shortCount >= proactiveRateMaxShort || len(rateEvents) >= proactiveRateMaxLong {
		return nil, store.ErrVoiceProactiveRateLimited
	}

	// 4. Record generalized voice_playback_attempts row (proactive_catchup_recap).
	attRow, err := txClient.VoicePlaybackAttempt.Create().
		SetOwnerUserID(ownerUID).
		SetItemKind(voiceplaybackattempt.ItemKindProactiveCatchupRecap).
		SetItemID(claimUID).
		SetLeaseGeneration(in.LeaseGeneration).
		SetDeviceID(deviceID).
		SetState(voiceplaybackattempt.StateStarted).
		SetStartedAt(dbNow).
		Save(ctx)
	if err != nil {
		return nil, mapError(err)
	}

	// 5. Conditionally transition every exact version key none -> claimed.
	// Never mutates delivery_status, attempt_state, claimed_lease_gen,
	// revision, cursor_seq, or updated_at.
	claimedIDs := make([]string, 0, len(items))
	for _, item := range items {
		n, err := txClient.VoiceProactiveUpdate.Update().
			Where(
				voiceproactiveupdate.OwnerUserIDEQ(ownerUID),
				voiceproactiveupdate.IDEQ(item.updateUID),
				voiceproactiveupdate.SourceKeyEQ(item.sourceKey),
				voiceproactiveupdate.TopicRevisionEQ(item.topicRevision),
				voiceproactiveupdate.RecapStateEQ(voiceproactiveupdate.RecapStateNone),
				voiceproactiveupdate.DeliveryStatusIn(
					voiceproactiveupdate.DeliveryStatusPending,
					voiceproactiveupdate.DeliveryStatusCatchUp,
				),
				voiceproactiveupdate.TopicStateEQ(voiceproactiveupdate.TopicStateOpen),
				voiceproactiveupdate.DismissedAtIsNil(),
				voiceproactiveupdate.ExpiresAtGT(dbNow),
				voiceproactiveupdate.CreatedAtLT(cutoff),
			).
			SetRecapState(voiceproactiveupdate.RecapStateClaimed).
			SetRecapClaimID(claimUID).
			SetRecapAttemptID(attRow.ID).
			SetRecapLeaseGen(in.LeaseGeneration).
			SetRecapClaimedAt(dbNow).
			Save(ctx)
		if err != nil {
			return nil, mapError(err)
		}
		if n != 1 {
			return nil, store.ErrVoiceProactiveNotClaimable
		}
		claimedIDs = append(claimedIDs, item.updateID)
	}

	// 6. Charge ONE existing user-wide proactive slot in the same transaction
	// (digest_offer with null update_id; distinguished in voice_playback_attempts
	// via item_kind='proactive_catchup_recap').
	if _, err := txClient.VoiceProactiveRateEvent.Create().
		SetOwnerUserID(ownerUID).
		SetKind(voiceproactiverateevent.KindDigestOffer).
		SetLeaseGeneration(in.LeaseGeneration).
		SetClaimedAtMs(dbNowMs).
		Save(ctx); err != nil {
		return nil, mapError(err)
	}

	if err := tx.Commit(); err != nil {
		return nil, mapError(err)
	}
	committed = true

	return &store.VoiceProactiveRecapClaimResult{
		ClaimID:     claimUID.String(),
		AttemptID:   attRow.ID.String(),
		ClaimedIDs:  claimedIDs,
		ClaimedAtMs: dbNowMs,
	}, nil
}

// SettleCatchupRecap transitions a claimed catch-up recap batch to completed
// or interrupted, strictly fenced by (owner_user_id, claim_id, attempt_id,
// lease_generation) and recap_state='claimed'. Stale or duplicate ACKs are
// 0-row no-ops. Original card columns remain untouched.
func (s *VoiceProactiveStore) SettleCatchupRecap(
	ctx context.Context,
	ownerUserID, claimID, attemptID string,
	leaseGen int64,
	completed bool,
	outcome string,
	now time.Time,
) (int64, error) {
	ownerUID, err := parseUUID(ownerUserID)
	if err != nil {
		return 0, err
	}
	claimUID, err := parseUUID(claimID)
	if err != nil {
		return 0, err
	}
	attUID, err := parseUUID(attemptID)
	if err != nil {
		return 0, err
	}

	outcome = trimToMaxLen(strings.TrimSpace(outcome), maxVoiceRecapOutcomeLen)
	targetRecapState := voiceproactiveupdate.RecapStateInterrupted
	targetAttState := voiceplaybackattempt.StateInterrupted
	if completed {
		targetRecapState = voiceproactiveupdate.RecapStateCompleted
		targetAttState = voiceplaybackattempt.StateCompleted
		if outcome == "" {
			outcome = store.VoiceProactiveRecapCompleted
		}
	} else if outcome == "" {
		outcome = store.VoiceProactiveRecapInterrupted
	}

	tx, txClient, err := s.beginSQLTx(ctx)
	if err != nil {
		return 0, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	// 1. Acquire both locks in canonical order (lease -> prefs) before reading
	// fresh DB wall-clock time (clock_timestamp() on Postgres) and fencing
	// against playback lease takeover or (for completion) expiry.
	if !s.isPG() {
		if err := acquireSQLiteWriteLock(ctx, tx); err != nil {
			return 0, fmt.Errorf("voice proactive store: acquire sqlite write lock: %w", err)
		}
	}
	leaseQ := txClient.VoicePlaybackLease.Query().
		Where(voiceplaybacklease.IDEQ(ownerUID))
	if s.isPG() {
		leaseQ = leaseQ.ForUpdate()
	}
	leaseRow, err := leaseQ.Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return 0, nil
		}
		return 0, mapError(err)
	}
	if leaseRow.Generation != leaseGen {
		return 0, nil
	}

	if err := lockOwnerPrefsRow(ctx, txClient, ownerUID); err != nil {
		return 0, err
	}

	// Read fresh post-lock DB wall clock AFTER both locks are held and recheck
	// lease generation + expiry so a lock wait on either voice_playback_leases
	// or voice_proactive_preferences across expires_at_ms cannot grant
	// completion credit on an expired lease. Same-generation interruption
	// teardown (completed=false) remains permitted after expiry.
	var dbNowMs int64
	if err := tx.QueryRowContext(ctx, s.dbNowMsQuery()).Scan(&dbNowMs); err != nil {
		return 0, fmt.Errorf("voice proactive store: read db clock: %w", err)
	}
	leaseRow, err = txClient.VoicePlaybackLease.Query().
		Where(voiceplaybacklease.IDEQ(ownerUID)).
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return 0, nil
		}
		return 0, mapError(err)
	}
	if leaseRow.Generation != leaseGen || (completed && leaseRow.ExpiresAtMs <= dbNowMs) {
		return 0, nil
	}

	var ts time.Time
	if now.IsZero() {
		ts = time.UnixMilli(dbNowMs).UTC()
	} else {
		ts = now.UTC().Truncate(time.Microsecond)
	}

	attUpdated, err := txClient.VoicePlaybackAttempt.Update().
		Where(
			voiceplaybackattempt.IDEQ(attUID),
			voiceplaybackattempt.OwnerUserIDEQ(ownerUID),
			voiceplaybackattempt.ItemKindEQ(voiceplaybackattempt.ItemKindProactiveCatchupRecap),
			voiceplaybackattempt.ItemIDEQ(claimUID),
			voiceplaybackattempt.LeaseGenerationEQ(leaseGen),
			voiceplaybackattempt.StateEQ(voiceplaybackattempt.StateStarted),
		).
		SetState(targetAttState).
		SetEndedAt(ts).
		Save(ctx)
	if err != nil {
		return 0, mapError(err)
	}
	if attUpdated == 0 {
		if err := tx.Commit(); err != nil {
			return 0, mapError(err)
		}
		committed = true
		return 0, nil
	}

	n, err := txClient.VoiceProactiveUpdate.Update().
		Where(
			voiceproactiveupdate.OwnerUserIDEQ(ownerUID),
			voiceproactiveupdate.RecapClaimIDEQ(claimUID),
			voiceproactiveupdate.RecapAttemptIDEQ(attUID),
			voiceproactiveupdate.RecapLeaseGenEQ(leaseGen),
			voiceproactiveupdate.RecapStateEQ(voiceproactiveupdate.RecapStateClaimed),
		).
		SetRecapState(targetRecapState).
		SetRecapOutcome(outcome).
		SetRecapSettledAt(ts).
		Save(ctx)
	if err != nil {
		return 0, mapError(err)
	}

	if err := tx.Commit(); err != nil {
		return 0, mapError(err)
	}
	committed = true
	return int64(n), nil
}

// AbandonStaleRecapClaims transitions claimed catch-up recap rows with
// recap_lease_gen < beforeLeaseGen (or all claimed rows when beforeLeaseGen <= 0)
// to recap_state='abandoned' and settles their started proactive_catchup_recap
// attempts to abandoned without mutating delivery_status, attempt_state,
// claimed_lease_gen, revision, or cursor_seq.
func (s *VoiceProactiveStore) AbandonStaleRecapClaims(
	ctx context.Context,
	ownerUserID string,
	beforeLeaseGen int64,
	now time.Time,
) (int64, error) {
	ownerUID, err := parseUUID(ownerUserID)
	if err != nil {
		return 0, err
	}

	tx, txClient, err := s.beginSQLTx(ctx)
	if err != nil {
		return 0, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	if err := lockOwnerPrefsRow(ctx, txClient, ownerUID); err != nil {
		return 0, err
	}

	var ts time.Time
	if now.IsZero() {
		var dbNowMs int64
		if err := tx.QueryRowContext(ctx, s.dbNowMsQuery()).Scan(&dbNowMs); err != nil {
			return 0, fmt.Errorf("voice proactive store: read db clock: %w", err)
		}
		ts = time.UnixMilli(dbNowMs).UTC()
	} else {
		ts = now.UTC().Truncate(time.Microsecond)
	}

	attUpd := txClient.VoicePlaybackAttempt.Update().
		Where(
			voiceplaybackattempt.OwnerUserIDEQ(ownerUID),
			voiceplaybackattempt.ItemKindEQ(voiceplaybackattempt.ItemKindProactiveCatchupRecap),
			voiceplaybackattempt.StateEQ(voiceplaybackattempt.StateStarted),
		)
	if beforeLeaseGen > 0 {
		attUpd = attUpd.Where(voiceplaybackattempt.LeaseGenerationLT(beforeLeaseGen))
	}
	if _, err := attUpd.
		SetState(voiceplaybackattempt.StateAbandoned).
		SetEndedAt(ts).
		Save(ctx); err != nil {
		return 0, mapError(err)
	}

	rowUpd := txClient.VoiceProactiveUpdate.Update().
		Where(
			voiceproactiveupdate.OwnerUserIDEQ(ownerUID),
			voiceproactiveupdate.RecapStateEQ(voiceproactiveupdate.RecapStateClaimed),
		)
	if beforeLeaseGen > 0 {
		rowUpd = rowUpd.Where(voiceproactiveupdate.RecapLeaseGenLT(beforeLeaseGen))
	}
	n, err := rowUpd.
		SetRecapState(voiceproactiveupdate.RecapStateAbandoned).
		SetRecapOutcome(store.VoiceProactiveRecapAbandoned).
		SetRecapSettledAt(ts).
		Save(ctx)
	if err != nil {
		return 0, mapError(err)
	}

	if err := tx.Commit(); err != nil {
		return 0, mapError(err)
	}
	committed = true
	return int64(n), nil
}
