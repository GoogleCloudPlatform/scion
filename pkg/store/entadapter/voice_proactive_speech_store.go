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
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"entgo.io/ent/dialect"
	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/entc"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/voiceplaybackattempt"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/voiceproactiverateevent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/voiceproactiveupdate"
	"github.com/GoogleCloudPlatform/scion/pkg/observability/txdiag"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const (
	proactiveRateWindowShortMs = int64(60_000)  // 1 per minute
	proactiveRateWindowLongMs  = int64(600_000) // 3 per 10 minutes
	proactiveRateMaxShort      = 1
	proactiveRateMaxLong       = 3
	proactiveRatePruneWindowMs = int64(900_000) // 15 minutes
)

func (s *VoiceProactiveStore) isPG() bool {
	return s.client.Driver().Dialect() == dialect.Postgres
}

func (s *VoiceProactiveStore) dbNowMsQuery() string {
	if s.isPG() {
		return "SELECT CAST(FLOOR(EXTRACT(EPOCH FROM clock_timestamp()) * 1000) AS BIGINT)"
	}
	return "SELECT CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)"
}

func (s *VoiceProactiveStore) beginSQLTx(ctx context.Context) (*sql.Tx, *ent.Client, error) {
	drv, ok := entc.SQLDriver(s.client.Driver())
	if !ok || drv.DB() == nil {
		return nil, nil, errors.New("voice proactive store: not backed by a *sql.DB")
	}
	tx, err := txdiag.BeginTx(ctx, drv.DB(), nil)
	if err != nil {
		return nil, nil, fmt.Errorf("voice proactive store: begin transaction: %w", err)
	}
	return tx, newTxClient(drv.Dialect(), tx), nil
}

// ListPendingUpdatesForSpeech returns pending, open proactive updates for
// ownerUserID ordered oldest-first so automatic speech processes items fairly
// within the 2-minute window.
func (s *VoiceProactiveStore) ListPendingUpdatesForSpeech(ctx context.Context, ownerUserID string, limit int) ([]*store.VoiceProactiveUpdate, error) {
	ownerUID, err := parseUUID(ownerUserID)
	if err != nil {
		return nil, err
	}
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	rows, err := s.client.VoiceProactiveUpdate.Query().
		Where(
			voiceproactiveupdate.OwnerUserIDEQ(ownerUID),
			voiceproactiveupdate.DeliveryStatusEQ(voiceproactiveupdate.DeliveryStatusPending),
			voiceproactiveupdate.TopicStateEQ(voiceproactiveupdate.TopicStateOpen),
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

// ListUpdatesForDigest returns open, non-dismissed, non-snoozed proactive
// updates in pending or catch_up delivery status eligible for grouped catch-up
// digest candidate collection (ptone/scion#12549 §4.4).
func (s *VoiceProactiveStore) ListUpdatesForDigest(ctx context.Context, ownerUserID string, limit int) ([]*store.VoiceProactiveUpdate, error) {
	ownerUID, err := parseUUID(ownerUserID)
	if err != nil {
		return nil, err
	}
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	rows, err := s.client.VoiceProactiveUpdate.Query().
		Where(
			voiceproactiveupdate.OwnerUserIDEQ(ownerUID),
			voiceproactiveupdate.DeliveryStatusIn(
				voiceproactiveupdate.DeliveryStatusPending,
				voiceproactiveupdate.DeliveryStatusCatchUp,
			),
			voiceproactiveupdate.TopicStateEQ(voiceproactiveupdate.TopicStateOpen),
			voiceproactiveupdate.DismissedAtIsNil(),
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

// CountActionableUpdates returns the number of non-archived, open/actionable
// updates for ownerUserID (used for session.ready.proactive_pending_count).
func (s *VoiceProactiveStore) CountActionableUpdates(ctx context.Context, ownerUserID string) (int, error) {
	ownerUID, err := parseUUID(ownerUserID)
	if err != nil {
		return 0, err
	}
	n, err := s.client.VoiceProactiveUpdate.Query().
		Where(
			voiceproactiveupdate.OwnerUserIDEQ(ownerUID),
			voiceproactiveupdate.DeliveryStatusIn(
				voiceproactiveupdate.DeliveryStatusPending,
				voiceproactiveupdate.DeliveryStatusClaiming,
				voiceproactiveupdate.DeliveryStatusCatchUp,
				voiceproactiveupdate.DeliveryStatusCardOnly,
				voiceproactiveupdate.DeliveryStatusInterrupted,
			),
		).
		Count(ctx)
	return n, mapError(err)
}

// CheckRateBudget performs a read-only DB-clock check against
// voice_proactive_rate_events (< 1 in last 60s AND < 3 in last 600s) so the
// scheduler can skip provider TTS synthesis when the user's speech rate budget
// is already exhausted. ClaimForSpeech remains the authoritative in-tx gate.
func (s *VoiceProactiveStore) CheckRateBudget(ctx context.Context, ownerUserID string) (bool, error) {
	ownerUID, err := parseUUID(ownerUserID)
	if err != nil {
		return false, err
	}
	drv, ok := entc.SQLDriver(s.client.Driver())
	if !ok || drv.DB() == nil {
		return false, errors.New("voice proactive store: not backed by a *sql.DB")
	}
	var dbNowMs int64
	if err := drv.DB().QueryRowContext(ctx, s.dbNowMsQuery()).Scan(&dbNowMs); err != nil {
		return false, fmt.Errorf("voice proactive store: read db clock: %w", err)
	}
	events, err := s.client.VoiceProactiveRateEvent.Query().
		Where(
			voiceproactiverateevent.OwnerUserIDEQ(ownerUID),
			voiceproactiverateevent.ClaimedAtMsGT(dbNowMs-proactiveRateWindowLongMs),
		).
		All(ctx)
	if err != nil {
		return false, mapError(err)
	}
	shortCount := 0
	for _, ev := range events {
		if ev.ClaimedAtMs > dbNowMs-proactiveRateWindowShortMs {
			shortCount++
		}
	}
	if shortCount >= proactiveRateMaxShort {
		return false, nil
	}
	return len(events) < proactiveRateMaxLong, nil
}

// ClaimForSpeech atomically claims a pending proactive update for automatic
// speech inside a single write transaction:
//  1. Calls ContinuityStore.VerifyLeaseInTx (FOR UPDATE on Postgres; RESERVED
//     write lock on SQLite) to verify live playback lease ownership.
//  2. Evaluates voice_proactive_rate_events against the authoritative DB clock
//     (< 1 in last 60s AND < 3 in last 600s).
//  3. Re-verifies the update is delivery_status='pending' && topic_state='open'
//     and transitions it atomically to delivery_status='claiming',
//     claimed_lease_gen=gen, attempt_state='started', revision=revision+1,
//     bumping cursor_seq.
//  4. Inserts a generalized voice_playback_attempts row (item_kind:
//     proactive_update, state: started).
//  5. Inserts a voice_proactive_rate_events row (kind: single_update).
func (s *VoiceProactiveStore) ClaimForSpeech(
	ctx context.Context,
	in store.VoiceProactiveSpeechClaimInput,
) (*store.VoiceProactiveSpeechClaimResult, error) {
	ownerUID, err := parseUUID(in.OwnerUserID)
	if err != nil {
		return nil, err
	}
	updateUID, err := parseUUID(in.UpdateID)
	if err != nil {
		return nil, err
	}
	deviceID := trimToMaxLen(strings.TrimSpace(in.DeviceID), maxVoiceDeviceIDLen)
	if deviceID == "" {
		return nil, errors.New("voice proactive store: device_id is required")
	}
	rateKind := in.RateKind
	if rateKind == "" {
		rateKind = store.VoiceProactiveRateSingleUpdate
	}
	now := in.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	now = now.UTC().Truncate(time.Microsecond)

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

	// 1. Verify live playback lease and acquire per-owner lease lock.
	contStore := NewVoiceContinuityStore(s.client)
	if err := contStore.VerifyLeaseInTx(ctx, tx, in.OwnerUserID, deviceID, in.LeaseGeneration); err != nil {
		return nil, err
	}

	// 2. Evaluate authoritative DB clock and user-wide rate budget.
	var dbNowMs int64
	if err := tx.QueryRowContext(ctx, s.dbNowMsQuery()).Scan(&dbNowMs); err != nil {
		return nil, fmt.Errorf("voice proactive store: read db clock: %w", err)
	}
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

	// 3. Serialize cursor_seq and atomically transition pending -> claiming.
	if err := lockOwnerPrefsRow(ctx, txClient, ownerUID); err != nil {
		return nil, err
	}
	row, err := txClient.VoiceProactiveUpdate.Query().
		Where(
			voiceproactiveupdate.IDEQ(updateUID),
			voiceproactiveupdate.OwnerUserIDEQ(ownerUID),
		).
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, store.ErrVoiceProactiveNotClaimable
		}
		return nil, mapError(err)
	}
	if row.DeliveryStatus != voiceproactiveupdate.DeliveryStatusPending ||
		row.TopicState != voiceproactiveupdate.TopicStateOpen ||
		!row.ExpiresAt.After(now) {
		return nil, store.ErrVoiceProactiveNotClaimable
	}

	nextSeq, err := nextCursorSeq(ctx, txClient, ownerUID)
	if err != nil {
		return nil, err
	}

	n, err := txClient.VoiceProactiveUpdate.Update().
		Where(
			voiceproactiveupdate.IDEQ(updateUID),
			voiceproactiveupdate.OwnerUserIDEQ(ownerUID),
			voiceproactiveupdate.DeliveryStatusEQ(voiceproactiveupdate.DeliveryStatusPending),
			voiceproactiveupdate.TopicStateEQ(voiceproactiveupdate.TopicStateOpen),
			voiceproactiveupdate.RevisionEQ(row.Revision),
		).
		SetDeliveryStatus(voiceproactiveupdate.DeliveryStatusClaiming).
		SetClaimedLeaseGen(in.LeaseGeneration).
		SetAttemptState(voiceproactiveupdate.AttemptStateStarted).
		SetRevision(row.Revision + 1).
		SetCursorSeq(nextSeq).
		SetUpdatedAt(now).
		Save(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	if n == 0 {
		return nil, store.ErrVoiceProactiveNotClaimable
	}

	// 4. Record generalized voice_playback_attempts row.
	itemKind := voiceplaybackattempt.ItemKindProactiveUpdate
	if rateKind == store.VoiceProactiveRateDigestOffer {
		itemKind = voiceplaybackattempt.ItemKindProactiveDigest
	}
	attRow, err := txClient.VoicePlaybackAttempt.Create().
		SetOwnerUserID(ownerUID).
		SetItemKind(itemKind).
		SetItemID(updateUID).
		SetLeaseGeneration(in.LeaseGeneration).
		SetDeviceID(deviceID).
		SetState(voiceplaybackattempt.StateStarted).
		SetStartedAt(now).
		Save(ctx)
	if err != nil {
		return nil, mapError(err)
	}

	// 5. Record voice_proactive_rate_events row.
	if _, err := txClient.VoiceProactiveRateEvent.Create().
		SetOwnerUserID(ownerUID).
		SetKind(voiceproactiverateevent.Kind(rateKind)).
		SetUpdateID(updateUID).
		SetLeaseGeneration(in.LeaseGeneration).
		SetClaimedAtMs(dbNowMs).
		Save(ctx); err != nil {
		return nil, mapError(err)
	}

	updatedRow, err := txClient.VoiceProactiveUpdate.Get(ctx, updateUID)
	if err != nil {
		return nil, mapError(err)
	}
	if err := tx.Commit(); err != nil {
		return nil, mapError(err)
	}
	committed = true

	return &store.VoiceProactiveSpeechClaimResult{
		Update:      entVoiceProactiveUpdateToStore(updatedRow),
		AttemptID:   attRow.ID.String(),
		ClaimedAtMs: dbNowMs,
	}, nil
}

func isManualSpeechClaimableStatus(status voiceproactiveupdate.DeliveryStatus) bool {
	switch status {
	case voiceproactiveupdate.DeliveryStatusPending,
		voiceproactiveupdate.DeliveryStatusCatchUp,
		voiceproactiveupdate.DeliveryStatusCardOnly,
		voiceproactiveupdate.DeliveryStatusSnoozed,
		voiceproactiveupdate.DeliveryStatusSpoken,
		voiceproactiveupdate.DeliveryStatusInterrupted:
		return true
	default:
		return false
	}
}

// ClaimForManualSpeech atomically claims a specific revision of an open,
// unexpired, non-dismissed proactive update for explicit user-initiated manual
// Play inside a single write transaction:
//  1. Calls ContinuityStore.VerifyLeaseInTx to enforce live playback lease
//     ownership.
//  2. Does NOT check or consume voice_proactive_rate_events (automatic
//     anti-spam rate budget never blocks or is burned by explicit Play).
//  3. Verifies topic_state='open', expires_at > now, dismissed_at IS NULL,
//     revision == ExpectedRevision, and delivery_status is in
//     {pending, catch_up, card_only, snoozed, spoken, interrupted} (rejecting
//     claiming, dismissed, resolved, superseded, expired).
//  4. Transitions atomically to delivery_status='claiming',
//     claimed_lease_gen=gen, attempt_state='started', revision=revision+1,
//     bumping cursor_seq.
//  5. Inserts a voice_playback_attempts row (item_kind: proactive_update,
//     state: started) so CompleteSpeechAttempt / InterruptSpeechAttempt settle
//     it identically to automatic speech.
func (s *VoiceProactiveStore) ClaimForManualSpeech(
	ctx context.Context,
	in store.VoiceProactiveSpeechClaimInput,
) (*store.VoiceProactiveSpeechClaimResult, error) {
	ownerUID, err := parseUUID(in.OwnerUserID)
	if err != nil {
		return nil, err
	}
	updateUID, err := parseUUID(in.UpdateID)
	if err != nil {
		return nil, err
	}
	deviceID := trimToMaxLen(strings.TrimSpace(in.DeviceID), maxVoiceDeviceIDLen)
	if deviceID == "" {
		return nil, errors.New("voice proactive store: device_id is required")
	}
	if in.ExpectedRevision <= 0 {
		return nil, store.ErrVoiceProactiveNotClaimable
	}
	now := in.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	now = now.UTC().Truncate(time.Microsecond)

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

	// 1. Verify live playback lease and acquire per-owner lease lock.
	contStore := NewVoiceContinuityStore(s.client)
	if err := contStore.VerifyLeaseInTx(ctx, tx, in.OwnerUserID, deviceID, in.LeaseGeneration); err != nil {
		return nil, err
	}

	var dbNowMs int64
	if err := tx.QueryRowContext(ctx, s.dbNowMsQuery()).Scan(&dbNowMs); err != nil {
		return nil, fmt.Errorf("voice proactive store: read db clock: %w", err)
	}

	// 2. Serialize cursor_seq and atomically verify revision + claimable state.
	if err := lockOwnerPrefsRow(ctx, txClient, ownerUID); err != nil {
		return nil, err
	}
	row, err := txClient.VoiceProactiveUpdate.Query().
		Where(
			voiceproactiveupdate.IDEQ(updateUID),
			voiceproactiveupdate.OwnerUserIDEQ(ownerUID),
		).
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, store.ErrVoiceProactiveNotClaimable
		}
		return nil, mapError(err)
	}
	if row.TopicState != voiceproactiveupdate.TopicStateOpen ||
		!row.ExpiresAt.After(now) ||
		row.DismissedAt != nil ||
		row.Revision != in.ExpectedRevision ||
		!isManualSpeechClaimableStatus(row.DeliveryStatus) {
		return nil, store.ErrVoiceProactiveNotClaimable
	}

	nextSeq, err := nextCursorSeq(ctx, txClient, ownerUID)
	if err != nil {
		return nil, err
	}

	n, err := txClient.VoiceProactiveUpdate.Update().
		Where(
			voiceproactiveupdate.IDEQ(updateUID),
			voiceproactiveupdate.OwnerUserIDEQ(ownerUID),
			voiceproactiveupdate.DeliveryStatusEQ(row.DeliveryStatus),
			voiceproactiveupdate.TopicStateEQ(voiceproactiveupdate.TopicStateOpen),
			voiceproactiveupdate.DismissedAtIsNil(),
			voiceproactiveupdate.RevisionEQ(in.ExpectedRevision),
		).
		SetDeliveryStatus(voiceproactiveupdate.DeliveryStatusClaiming).
		SetClaimedLeaseGen(in.LeaseGeneration).
		SetAttemptState(voiceproactiveupdate.AttemptStateStarted).
		SetRevision(row.Revision + 1).
		SetCursorSeq(nextSeq).
		SetUpdatedAt(now).
		Save(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	if n == 0 {
		return nil, store.ErrVoiceProactiveNotClaimable
	}

	// 3. Record generalized voice_playback_attempts row (zero rate_events).
	attRow, err := txClient.VoicePlaybackAttempt.Create().
		SetOwnerUserID(ownerUID).
		SetItemKind(voiceplaybackattempt.ItemKindProactiveUpdate).
		SetItemID(updateUID).
		SetLeaseGeneration(in.LeaseGeneration).
		SetDeviceID(deviceID).
		SetState(voiceplaybackattempt.StateStarted).
		SetStartedAt(now).
		Save(ctx)
	if err != nil {
		return nil, mapError(err)
	}

	updatedRow, err := txClient.VoiceProactiveUpdate.Get(ctx, updateUID)
	if err != nil {
		return nil, mapError(err)
	}
	if err := tx.Commit(); err != nil {
		return nil, mapError(err)
	}
	committed = true

	return &store.VoiceProactiveSpeechClaimResult{
		Update:      entVoiceProactiveUpdateToStore(updatedRow),
		AttemptID:   attRow.ID.String(),
		ClaimedAtMs: dbNowMs,
	}, nil
}

// ClaimDigestOffer atomically claims 1 digest_offer slot from the user's rate
// budget (1/min, 3/10min) under #12550's live playback lease (VerifyLeaseInTx)
// and records a generalized voice_playback_attempts row (item_kind:
// proactive_digest, state: started) before proactive.digest or audio frames
// are released.
func (s *VoiceProactiveStore) ClaimDigestOffer(
	ctx context.Context,
	in store.VoiceProactiveDigestClaimInput,
) (*store.VoiceProactiveDigestClaimResult, error) {
	ownerUID, err := parseUUID(in.OwnerUserID)
	if err != nil {
		return nil, err
	}
	var digestUID uuid.UUID
	if strings.TrimSpace(in.DigestID) != "" {
		digestUID, err = parseUUID(in.DigestID)
		if err != nil {
			return nil, err
		}
	} else {
		digestUID = uuid.New()
	}
	deviceID := trimToMaxLen(strings.TrimSpace(in.DeviceID), maxVoiceDeviceIDLen)
	if deviceID == "" {
		return nil, errors.New("voice proactive store: device_id is required")
	}
	now := in.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	now = now.UTC().Truncate(time.Microsecond)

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

	// 1. Verify live playback lease and acquire per-owner lease lock.
	contStore := NewVoiceContinuityStore(s.client)
	if err := contStore.VerifyLeaseInTx(ctx, tx, in.OwnerUserID, deviceID, in.LeaseGeneration); err != nil {
		return nil, err
	}

	// 2. Evaluate authoritative DB clock and user-wide rate budget.
	var dbNowMs int64
	if err := tx.QueryRowContext(ctx, s.dbNowMsQuery()).Scan(&dbNowMs); err != nil {
		return nil, fmt.Errorf("voice proactive store: read db clock: %w", err)
	}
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

	// 3. Record generalized voice_playback_attempts row (proactive_digest).
	attRow, err := txClient.VoicePlaybackAttempt.Create().
		SetOwnerUserID(ownerUID).
		SetItemKind(voiceplaybackattempt.ItemKindProactiveDigest).
		SetItemID(digestUID).
		SetLeaseGeneration(in.LeaseGeneration).
		SetDeviceID(deviceID).
		SetState(voiceplaybackattempt.StateStarted).
		SetStartedAt(now).
		Save(ctx)
	if err != nil {
		return nil, mapError(err)
	}

	// 4. Record voice_proactive_rate_events row (digest_offer, null update_id).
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

	return &store.VoiceProactiveDigestClaimResult{
		DigestID:    digestUID.String(),
		AttemptID:   attRow.ID.String(),
		ClaimedAtMs: dbNowMs,
	}, nil
}

// SettleDigestAttempt marks a started proactive_digest playback attempt as
// completed or interrupted.
func (s *VoiceProactiveStore) SettleDigestAttempt(
	ctx context.Context,
	ownerUserID, attemptID string,
	completed bool,
	now time.Time,
) error {
	if strings.TrimSpace(attemptID) == "" {
		return nil
	}
	ownerUID, err := parseUUID(ownerUserID)
	if err != nil {
		return err
	}
	attUID, err := parseUUID(attemptID)
	if err != nil {
		return err
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	ts := now.UTC().Truncate(time.Microsecond)
	targetState := voiceplaybackattempt.StateInterrupted
	if completed {
		targetState = voiceplaybackattempt.StateCompleted
	}
	_, err = s.client.VoicePlaybackAttempt.Update().
		Where(
			voiceplaybackattempt.IDEQ(attUID),
			voiceplaybackattempt.OwnerUserIDEQ(ownerUID),
			voiceplaybackattempt.ItemKindEQ(voiceplaybackattempt.ItemKindProactiveDigest),
			voiceplaybackattempt.StateEQ(voiceplaybackattempt.StateStarted),
		).
		SetState(targetState).
		SetEndedAt(ts).
		Save(ctx)
	return mapError(err)
}

// CompleteSpeechAttempt settles a claimed update to spoken/completed and
// finishes the corresponding voice_playback_attempts row.
func (s *VoiceProactiveStore) CompleteSpeechAttempt(
	ctx context.Context,
	ownerUserID, updateID, attemptID string,
	leaseGen int64,
	now time.Time,
) (*store.VoiceProactiveUpdate, error) {
	return s.settleSpeechAttempt(
		ctx,
		ownerUserID,
		updateID,
		attemptID,
		leaseGen,
		voiceproactiveupdate.DeliveryStatusSpoken,
		voiceproactiveupdate.AttemptStateCompleted,
		voiceplaybackattempt.StateCompleted,
		now,
	)
}

// InterruptSpeechAttempt settles a claimed update to interrupted/interrupted
// and finishes the corresponding voice_playback_attempts row.
func (s *VoiceProactiveStore) InterruptSpeechAttempt(
	ctx context.Context,
	ownerUserID, updateID, attemptID string,
	leaseGen int64,
	now time.Time,
) (*store.VoiceProactiveUpdate, error) {
	return s.settleSpeechAttempt(
		ctx,
		ownerUserID,
		updateID,
		attemptID,
		leaseGen,
		voiceproactiveupdate.DeliveryStatusInterrupted,
		voiceproactiveupdate.AttemptStateInterrupted,
		voiceplaybackattempt.StateInterrupted,
		now,
	)
}

func (s *VoiceProactiveStore) settleSpeechAttempt(
	ctx context.Context,
	ownerUserID, updateID, attemptID string,
	leaseGen int64,
	targetDelivery voiceproactiveupdate.DeliveryStatus,
	targetAttempt voiceproactiveupdate.AttemptState,
	targetPlaybackState voiceplaybackattempt.State,
	now time.Time,
) (*store.VoiceProactiveUpdate, error) {
	ownerUID, err := parseUUID(ownerUserID)
	if err != nil {
		return nil, err
	}
	updateUID, err := parseUUID(updateID)
	if err != nil {
		return nil, err
	}
	var attUID *uuid.UUID
	if attemptID != "" {
		u, err := parseUUID(attemptID)
		if err != nil {
			return nil, err
		}
		attUID = &u
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	ts := now.UTC().Truncate(time.Microsecond)

	var result *ent.VoiceProactiveUpdate
	if err := s.withOwnerCursorLock(ctx, ownerUID, func(client *ent.Client) error {
		if attUID != nil {
			if _, err := client.VoicePlaybackAttempt.Update().
				Where(
					voiceplaybackattempt.IDEQ(*attUID),
					voiceplaybackattempt.OwnerUserIDEQ(ownerUID),
					voiceplaybackattempt.StateEQ(voiceplaybackattempt.StateStarted),
				).
				SetState(targetPlaybackState).
				SetEndedAt(ts).
				Save(ctx); err != nil {
				return mapError(err)
			}
		}

		row, err := client.VoiceProactiveUpdate.Query().
			Where(
				voiceproactiveupdate.IDEQ(updateUID),
				voiceproactiveupdate.OwnerUserIDEQ(ownerUID),
			).
			Only(ctx)
		if err != nil {
			return mapError(err)
		}
		if row.DeliveryStatus != voiceproactiveupdate.DeliveryStatusClaiming ||
			(leaseGen > 0 && row.ClaimedLeaseGen != leaseGen) {
			// Already resolved, superseded, dismissed, or settled by a newer path.
			result = row
			return nil
		}
		nextSeq, err := nextCursorSeq(ctx, client, ownerUID)
		if err != nil {
			return err
		}
		n, err := client.VoiceProactiveUpdate.Update().
			Where(
				voiceproactiveupdate.IDEQ(updateUID),
				voiceproactiveupdate.OwnerUserIDEQ(ownerUID),
				voiceproactiveupdate.DeliveryStatusEQ(voiceproactiveupdate.DeliveryStatusClaiming),
				voiceproactiveupdate.RevisionEQ(row.Revision),
			).
			SetDeliveryStatus(targetDelivery).
			SetAttemptState(targetAttempt).
			SetRevision(row.Revision + 1).
			SetCursorSeq(nextSeq).
			SetUpdatedAt(ts).
			Save(ctx)
		if err != nil {
			return mapError(err)
		}
		if n == 0 {
			return store.ErrRevisionConflict
		}
		updated, err := client.VoiceProactiveUpdate.Get(ctx, updateUID)
		if err != nil {
			return mapError(err)
		}
		result = updated
		return nil
	}); err != nil {
		return nil, err
	}
	return entVoiceProactiveUpdateToStore(result), nil
}

// AbandonStaleSpeechAttempt transitions stale claiming/started proactive
// updates (with claimed_lease_gen < beforeLeaseGen, or all when <= 0) to
// delivery_status='interrupted', attempt_state='abandoned' so returning
// devices offer "Play again" without automatic replay.
func (s *VoiceProactiveStore) AbandonStaleSpeechAttempt(
	ctx context.Context,
	ownerUserID string,
	beforeLeaseGen int64,
	now time.Time,
) (int, error) {
	ownerUID, err := parseUUID(ownerUserID)
	if err != nil {
		return 0, err
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	ts := now.UTC().Truncate(time.Microsecond)

	abandoned := 0
	if err := s.withOwnerCursorLock(ctx, ownerUID, func(client *ent.Client) error {
		attUpd := client.VoicePlaybackAttempt.Update().
			Where(
				voiceplaybackattempt.OwnerUserIDEQ(ownerUID),
				voiceplaybackattempt.ItemKindIn(
					voiceplaybackattempt.ItemKindProactiveUpdate,
					voiceplaybackattempt.ItemKindProactiveDigest,
				),
				voiceplaybackattempt.StateEQ(voiceplaybackattempt.StateStarted),
			)
		if beforeLeaseGen > 0 {
			attUpd = attUpd.Where(voiceplaybackattempt.LeaseGenerationLT(beforeLeaseGen))
		}
		if _, err := attUpd.
			SetState(voiceplaybackattempt.StateAbandoned).
			SetEndedAt(ts).
			Save(ctx); err != nil {
			return mapError(err)
		}

		q := client.VoiceProactiveUpdate.Query().
			Where(
				voiceproactiveupdate.OwnerUserIDEQ(ownerUID),
				voiceproactiveupdate.DeliveryStatusEQ(voiceproactiveupdate.DeliveryStatusClaiming),
				voiceproactiveupdate.AttemptStateEQ(voiceproactiveupdate.AttemptStateStarted),
			)
		if beforeLeaseGen > 0 {
			q = q.Where(voiceproactiveupdate.ClaimedLeaseGenLT(beforeLeaseGen))
		}
		rows, err := q.All(ctx)
		if err != nil {
			return mapError(err)
		}
		if len(rows) == 0 {
			return nil
		}
		nextSeq, err := nextCursorSeq(ctx, client, ownerUID)
		if err != nil {
			return err
		}
		for _, r := range rows {
			n, err := client.VoiceProactiveUpdate.Update().
				Where(
					voiceproactiveupdate.IDEQ(r.ID),
					voiceproactiveupdate.OwnerUserIDEQ(ownerUID),
					voiceproactiveupdate.RevisionEQ(r.Revision),
				).
				SetDeliveryStatus(voiceproactiveupdate.DeliveryStatusInterrupted).
				SetAttemptState(voiceproactiveupdate.AttemptStateAbandoned).
				SetRevision(r.Revision + 1).
				SetCursorSeq(nextSeq).
				SetUpdatedAt(ts).
				Save(ctx)
			if err != nil {
				return mapError(err)
			}
			if n == 1 {
				abandoned++
				nextSeq++
			}
		}
		return nil
	}); err != nil {
		return 0, err
	}
	return abandoned, nil
}

// MarkUpdateCardOnly transitions a pending (or claiming) update to card_only
// after synthesis failure or transcript verification rejection so no automatic
// retry occurs.
func (s *VoiceProactiveStore) MarkUpdateCardOnly(
	ctx context.Context,
	ownerUserID, updateID string,
	now time.Time,
) (*store.VoiceProactiveUpdate, error) {
	ownerUID, err := parseUUID(ownerUserID)
	if err != nil {
		return nil, err
	}
	updateUID, err := parseUUID(updateID)
	if err != nil {
		return nil, err
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	ts := now.UTC().Truncate(time.Microsecond)

	var result *ent.VoiceProactiveUpdate
	if err := s.withOwnerCursorLock(ctx, ownerUID, func(client *ent.Client) error {
		row, err := client.VoiceProactiveUpdate.Query().
			Where(
				voiceproactiveupdate.IDEQ(updateUID),
				voiceproactiveupdate.OwnerUserIDEQ(ownerUID),
			).
			Only(ctx)
		if err != nil {
			return mapError(err)
		}
		if row.DeliveryStatus != voiceproactiveupdate.DeliveryStatusPending &&
			row.DeliveryStatus != voiceproactiveupdate.DeliveryStatusClaiming {
			result = row
			return nil
		}
		if row.DeliveryStatus == voiceproactiveupdate.DeliveryStatusClaiming {
			if _, err := client.VoicePlaybackAttempt.Update().
				Where(
					voiceplaybackattempt.OwnerUserIDEQ(ownerUID),
					voiceplaybackattempt.ItemKindEQ(voiceplaybackattempt.ItemKindProactiveUpdate),
					voiceplaybackattempt.ItemIDEQ(updateUID),
					voiceplaybackattempt.StateEQ(voiceplaybackattempt.StateStarted),
				).
				SetState(voiceplaybackattempt.StateInterrupted).
				SetEndedAt(ts).
				Save(ctx); err != nil {
				return mapError(err)
			}
		}
		nextSeq, err := nextCursorSeq(ctx, client, ownerUID)
		if err != nil {
			return err
		}
		upd := client.VoiceProactiveUpdate.Update().
			Where(
				voiceproactiveupdate.IDEQ(updateUID),
				voiceproactiveupdate.OwnerUserIDEQ(ownerUID),
				voiceproactiveupdate.RevisionEQ(row.Revision),
			).
			SetDeliveryStatus(voiceproactiveupdate.DeliveryStatusCardOnly).
			SetRevision(row.Revision + 1).
			SetCursorSeq(nextSeq).
			SetUpdatedAt(ts)
		if row.DeliveryStatus == voiceproactiveupdate.DeliveryStatusClaiming {
			upd = upd.SetAttemptState(voiceproactiveupdate.AttemptStateInterrupted)
		}
		n, err := upd.Save(ctx)
		if err != nil {
			return mapError(err)
		}
		if n == 0 {
			return store.ErrRevisionConflict
		}
		updated, err := client.VoiceProactiveUpdate.Get(ctx, updateUID)
		if err != nil {
			return mapError(err)
		}
		result = updated
		return nil
	}); err != nil {
		return nil, err
	}
	return entVoiceProactiveUpdateToStore(result), nil
}

// MoveExpiredPendingToCatchUp transitions pending open updates created on or
// before cutoff (typically now - 2m) to delivery_status='catch_up' so old
// items are never automatically spoken individually.
func (s *VoiceProactiveStore) MoveExpiredPendingToCatchUp(
	ctx context.Context,
	ownerUserID string,
	cutoff time.Time,
	now time.Time,
) (int, error) {
	ownerUID, err := parseUUID(ownerUserID)
	if err != nil {
		return 0, err
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	ts := now.UTC().Truncate(time.Microsecond)
	cut := cutoff.UTC().Truncate(time.Microsecond)

	moved := 0
	if err := s.withOwnerCursorLock(ctx, ownerUID, func(client *ent.Client) error {
		rows, err := client.VoiceProactiveUpdate.Query().
			Where(
				voiceproactiveupdate.OwnerUserIDEQ(ownerUID),
				voiceproactiveupdate.DeliveryStatusEQ(voiceproactiveupdate.DeliveryStatusPending),
				voiceproactiveupdate.TopicStateEQ(voiceproactiveupdate.TopicStateOpen),
				voiceproactiveupdate.CreatedAtLTE(cut),
			).
			All(ctx)
		if err != nil {
			return mapError(err)
		}
		if len(rows) == 0 {
			return nil
		}
		nextSeq, err := nextCursorSeq(ctx, client, ownerUID)
		if err != nil {
			return err
		}
		for _, r := range rows {
			n, err := client.VoiceProactiveUpdate.Update().
				Where(
					voiceproactiveupdate.IDEQ(r.ID),
					voiceproactiveupdate.OwnerUserIDEQ(ownerUID),
					voiceproactiveupdate.DeliveryStatusEQ(voiceproactiveupdate.DeliveryStatusPending),
					voiceproactiveupdate.RevisionEQ(r.Revision),
				).
				SetDeliveryStatus(voiceproactiveupdate.DeliveryStatusCatchUp).
				SetRevision(r.Revision + 1).
				SetCursorSeq(nextSeq).
				SetUpdatedAt(ts).
				Save(ctx)
			if err != nil {
				return mapError(err)
			}
			if n == 1 {
				moved++
				nextSeq++
			}
		}
		return nil
	}); err != nil {
		return 0, err
	}
	return moved, nil
}

// PruneRateEvents deletes voice_proactive_rate_events older than 15 minutes.
func (s *VoiceProactiveStore) PruneRateEvents(ctx context.Context, now time.Time) (int, error) {
	var cutoffMs int64
	if !now.IsZero() {
		cutoffMs = now.UTC().UnixMilli() - proactiveRatePruneWindowMs
	} else {
		tx, _, err := s.beginSQLTx(ctx)
		if err != nil {
			return 0, err
		}
		var dbNowMs int64
		err = tx.QueryRowContext(ctx, s.dbNowMsQuery()).Scan(&dbNowMs)
		_ = tx.Rollback()
		if err != nil {
			return 0, fmt.Errorf("voice proactive store: read db clock for prune: %w", err)
		}
		cutoffMs = dbNowMs - proactiveRatePruneWindowMs
	}
	n, err := s.client.VoiceProactiveRateEvent.Delete().
		Where(voiceproactiverateevent.ClaimedAtMsLT(cutoffMs)).
		Exec(ctx)
	return n, mapError(err)
}

// SweepExpiredUpdates marks non-terminal proactive updates whose expires_at
// has passed as delivery_status='expired'.
func (s *VoiceProactiveStore) SweepExpiredUpdates(
	ctx context.Context,
	ownerUserID string,
	now time.Time,
) (int, error) {
	ownerUID, err := parseUUID(ownerUserID)
	if err != nil {
		return 0, err
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	ts := now.UTC().Truncate(time.Microsecond)

	swept := 0
	if err := s.withOwnerCursorLock(ctx, ownerUID, func(client *ent.Client) error {
		rows, err := client.VoiceProactiveUpdate.Query().
			Where(
				voiceproactiveupdate.OwnerUserIDEQ(ownerUID),
				voiceproactiveupdate.ExpiresAtLTE(ts),
				voiceproactiveupdate.DeliveryStatusNotIn(
					voiceproactiveupdate.DeliveryStatusExpired,
					voiceproactiveupdate.DeliveryStatusDismissed,
					voiceproactiveupdate.DeliveryStatusResolved,
					voiceproactiveupdate.DeliveryStatusSuperseded,
				),
			).
			All(ctx)
		if err != nil {
			return mapError(err)
		}
		if len(rows) == 0 {
			return nil
		}
		nextSeq, err := nextCursorSeq(ctx, client, ownerUID)
		if err != nil {
			return err
		}
		for _, r := range rows {
			n, err := client.VoiceProactiveUpdate.Update().
				Where(
					voiceproactiveupdate.IDEQ(r.ID),
					voiceproactiveupdate.OwnerUserIDEQ(ownerUID),
					voiceproactiveupdate.RevisionEQ(r.Revision),
				).
				SetDeliveryStatus(voiceproactiveupdate.DeliveryStatusExpired).
				SetRevision(r.Revision + 1).
				SetCursorSeq(nextSeq).
				SetUpdatedAt(ts).
				Save(ctx)
			if err != nil {
				return mapError(err)
			}
			if n == 1 {
				swept++
				nextSeq++
			}
		}
		return nil
	}); err != nil {
		return 0, err
	}
	return swept, nil
}
