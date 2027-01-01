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
	"slices"
	"time"

	"entgo.io/ent/dialect"
	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/voicedevicepermission"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/voiceproactivepreference"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/voiceproactiverateevent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/voiceproactiveupdate"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// VoiceProactiveStore implements voice.ProactiveStore using Ent. It is exposed
// via (*CompositeStore).VoiceProactive() rather than embedded in store.Store.
type VoiceProactiveStore struct {
	client *ent.Client
	inTx   bool
}

// NewVoiceProactiveStore constructs a VoiceProactiveStore bound to client.
func NewVoiceProactiveStore(client *ent.Client) *VoiceProactiveStore {
	return &VoiceProactiveStore{client: client}
}

func cloneStringSlice(in []string) []string {
	if len(in) == 0 {
		return []string{}
	}
	out := make([]string, len(in))
	copy(out, in)
	return out
}

func entVoiceProactivePrefToStore(e *ent.VoiceProactivePreference) *store.VoiceProactivePreferences {
	if e == nil {
		return nil
	}
	cats := cloneStringSlice(e.AllowedCategories)
	if len(cats) == 0 {
		cats = []string{}
	}
	return &store.VoiceProactivePreferences{
		OwnerUserID:       e.ID.String(),
		Enabled:           e.Enabled,
		DeliveryMode:      string(e.DeliveryMode),
		AllowedProjectIDs: cloneStringSlice(e.AllowedProjectIds),
		ProjectScope:      string(e.ProjectScope),
		AllowedAgentIDs:   cloneStringSlice(e.AllowedAgentIds),
		AgentScope:        string(e.AgentScope),
		MutedAgentIDs:     cloneStringSlice(e.MutedAgentIds),
		AllowedCategories: cats,
		QuietHoursEnabled: e.QuietHoursEnabled,
		QuietStartMinute:  e.QuietStartMinute,
		QuietEndMinute:    e.QuietEndMinute,
		QuietTimezone:     e.QuietTimezone,
		Revision:          e.Revision,
		UpdatedAt:         e.UpdatedAt,
	}
}

func entVoiceDevicePermToStore(e *ent.VoiceDevicePermission) *store.VoiceDevicePermission {
	if e == nil {
		return nil
	}
	return &store.VoiceDevicePermission{
		ID:                 e.ID.String(),
		OwnerUserID:        e.OwnerUserID.String(),
		InstallationID:     e.InstallationID,
		DeviceLabel:        e.DeviceLabel,
		AllowAnnouncements: e.AllowAnnouncements,
		Muted:              e.Muted,
		Revision:           e.Revision,
		LastSeenAt:         e.LastSeenAt,
		UpdatedAt:          e.UpdatedAt,
	}
}

func entVoiceProactiveUpdateToStore(e *ent.VoiceProactiveUpdate) *store.VoiceProactiveUpdate {
	if e == nil {
		return nil
	}
	out := &store.VoiceProactiveUpdate{
		ID:                   e.ID.String(),
		OwnerUserID:          e.OwnerUserID.String(),
		SourceKey:            e.SourceKey,
		SourceMessageID:      e.SourceMessageID.String(),
		SourceConversationID: e.SourceConversationID.String(),
		ProjectID:            e.ProjectID.String(),
		SenderAgentID:        e.SenderAgentID.String(),
		SenderAgentSlug:      e.SenderAgentSlug,
		ProjectSlug:          e.ProjectSlug,
		Category:             string(e.Category),
		Topic:                e.Topic,
		TopicRevision:        e.TopicRevision,
		TopicState:           string(e.TopicState),
		Summary:              e.Summary,
		DeliveryStatus:       string(e.DeliveryStatus),
		SeenAt:               e.SeenAt,
		SnoozeUntil:          e.SnoozeUntil,
		SnoozeNextSession:    e.SnoozeNextSession,
		DismissedAt:          e.DismissedAt,
		ActedOnAt:            e.ActedOnAt,
		ClaimedLeaseGen:      e.ClaimedLeaseGen,
		AttemptState:         string(e.AttemptState),
		RecapState:           string(e.RecapState),
		RecapLeaseGen:        e.RecapLeaseGen,
		RecapClaimedAt:       e.RecapClaimedAt,
		RecapSettledAt:       e.RecapSettledAt,
		RecapOutcome:         e.RecapOutcome,
		CursorSeq:            e.CursorSeq,
		Revision:             e.Revision,
		CreatedAt:            e.CreatedAt,
		UpdatedAt:            e.UpdatedAt,
		ExpiresAt:            e.ExpiresAt,
	}
	if e.DecisionID != nil {
		out.DecisionID = e.DecisionID.String()
	}
	if e.IdempotencyKey != nil {
		out.IdempotencyKey = *e.IdempotencyKey
	}
	if e.RecapClaimID != nil {
		out.RecapClaimID = e.RecapClaimID.String()
	}
	if e.RecapAttemptID != nil {
		out.RecapAttemptID = e.RecapAttemptID.String()
	}
	return out
}

// LockOwner acquires the per-owner serialization lock on the owner's
// voice_proactive_preferences row (Postgres FOR UPDATE with idempotent
// revision-0 anchor creation). Call as the first statement inside write
// transactions that read preferences, check duplicates, or allocate cursor_seq.
func (s *VoiceProactiveStore) LockOwner(ctx context.Context, ownerUserID string) error {
	uid, err := parseUUID(ownerUserID)
	if err != nil {
		return err
	}
	return lockOwnerPrefsRow(ctx, s.client, uid)
}

// GetPreferences returns the persisted proactive preferences for ownerUserID,
// or fail-closed defaults with Revision == 0 if no row exists yet.
func (s *VoiceProactiveStore) GetPreferences(ctx context.Context, ownerUserID string) (*store.VoiceProactivePreferences, error) {
	uid, err := parseUUID(ownerUserID)
	if err != nil {
		return nil, err
	}
	row, err := s.client.VoiceProactivePreference.Get(ctx, uid)
	if err != nil {
		if ent.IsNotFound(err) {
			return store.DefaultVoiceProactivePreferences(ownerUserID), nil
		}
		return nil, mapError(err)
	}
	return entVoiceProactivePrefToStore(row), nil
}

// SavePreferences persists account preferences with optimistic-concurrency CAS.
// expectedRevision == 0 creates a new row (failing with ErrRevisionConflict if
// one already exists); expectedRevision > 0 requires an exact revision match.
func (s *VoiceProactiveStore) SavePreferences(ctx context.Context, prefs *store.VoiceProactivePreferences, expectedRevision int64) (*store.VoiceProactivePreferences, error) {
	uid, err := parseUUID(prefs.OwnerUserID)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC().Truncate(time.Microsecond)

	if expectedRevision == 0 {
		// Ensure a revision-0 anchor row idempotently without ever raising a
		// constraint error (which would abort an enclosing Postgres transaction),
		// then promote revision 0 -> 1 with CAS.
		if err := ensureOwnerPrefsAnchor(ctx, s.client, uid, now); err != nil {
			return nil, err
		}
		upd := s.client.VoiceProactivePreference.Update().
			Where(
				voiceproactivepreference.IDEQ(uid),
				voiceproactivepreference.RevisionEQ(0),
			).
			SetEnabled(prefs.Enabled).
			SetDeliveryMode(voiceproactivepreference.DeliveryMode(prefs.DeliveryMode)).
			SetAllowedProjectIds(cloneStringSlice(prefs.AllowedProjectIDs)).
			SetProjectScope(voiceproactivepreference.ProjectScope(prefs.ProjectScope)).
			SetAllowedAgentIds(cloneStringSlice(prefs.AllowedAgentIDs)).
			SetAgentScope(voiceproactivepreference.AgentScope(prefs.AgentScope)).
			SetMutedAgentIds(cloneStringSlice(prefs.MutedAgentIDs)).
			SetAllowedCategories(cloneStringSlice(prefs.AllowedCategories)).
			SetQuietHoursEnabled(prefs.QuietHoursEnabled).
			SetQuietTimezone(prefs.QuietTimezone).
			SetRevision(1).
			SetUpdatedAt(now)
		if prefs.QuietStartMinute != nil {
			upd.SetQuietStartMinute(*prefs.QuietStartMinute)
		} else {
			upd.ClearQuietStartMinute()
		}
		if prefs.QuietEndMinute != nil {
			upd.SetQuietEndMinute(*prefs.QuietEndMinute)
		} else {
			upd.ClearQuietEndMinute()
		}
		n, updErr := upd.Save(ctx)
		if updErr != nil {
			return nil, mapError(updErr)
		}
		if n == 0 {
			return nil, store.ErrRevisionConflict
		}
		row, getErr := s.client.VoiceProactivePreference.Get(ctx, uid)
		if getErr != nil {
			return nil, mapError(getErr)
		}
		return entVoiceProactivePrefToStore(row), nil
	}

	upd := s.client.VoiceProactivePreference.Update().
		Where(
			voiceproactivepreference.IDEQ(uid),
			voiceproactivepreference.RevisionEQ(expectedRevision),
		).
		SetEnabled(prefs.Enabled).
		SetDeliveryMode(voiceproactivepreference.DeliveryMode(prefs.DeliveryMode)).
		SetAllowedProjectIds(cloneStringSlice(prefs.AllowedProjectIDs)).
		SetProjectScope(voiceproactivepreference.ProjectScope(prefs.ProjectScope)).
		SetAllowedAgentIds(cloneStringSlice(prefs.AllowedAgentIDs)).
		SetAgentScope(voiceproactivepreference.AgentScope(prefs.AgentScope)).
		SetMutedAgentIds(cloneStringSlice(prefs.MutedAgentIDs)).
		SetAllowedCategories(cloneStringSlice(prefs.AllowedCategories)).
		SetQuietHoursEnabled(prefs.QuietHoursEnabled).
		SetQuietTimezone(prefs.QuietTimezone).
		SetRevision(expectedRevision + 1).
		SetUpdatedAt(now)
	if prefs.QuietStartMinute != nil {
		upd.SetQuietStartMinute(*prefs.QuietStartMinute)
	} else {
		upd.ClearQuietStartMinute()
	}
	if prefs.QuietEndMinute != nil {
		upd.SetQuietEndMinute(*prefs.QuietEndMinute)
	} else {
		upd.ClearQuietEndMinute()
	}

	n, err := upd.Save(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	if n == 0 {
		return nil, store.ErrRevisionConflict
	}
	row, err := s.client.VoiceProactivePreference.Get(ctx, uid)
	if err != nil {
		return nil, mapError(err)
	}
	return entVoiceProactivePrefToStore(row), nil
}

// MuteAgentSource atomically adds agentID to muted_agent_ids and increments
// the preferences revision.
func (s *VoiceProactiveStore) MuteAgentSource(ctx context.Context, ownerUserID, agentID string) (*store.VoiceProactivePreferences, error) {
	uid, err := parseUUID(ownerUserID)
	if err != nil {
		return nil, err
	}
	if err := lockOwnerPrefsRow(ctx, s.client, uid); err != nil {
		return nil, err
	}
	for range 5 {
		prefs, err := s.GetPreferences(ctx, ownerUserID)
		if err != nil {
			return nil, err
		}
		if !slices.Contains(prefs.MutedAgentIDs, agentID) {
			prefs.MutedAgentIDs = append(prefs.MutedAgentIDs, agentID)
		}
		saved, err := s.SavePreferences(ctx, prefs, prefs.Revision)
		if err == store.ErrRevisionConflict {
			continue
		}
		return saved, err
	}
	return nil, store.ErrRevisionConflict
}

// GetDevicePermission returns the persisted permission for (ownerUserID,
// installationID), or fail-closed defaults with Revision == 0 if unseen.
func (s *VoiceProactiveStore) GetDevicePermission(ctx context.Context, ownerUserID, installationID string) (*store.VoiceDevicePermission, error) {
	uid, err := parseUUID(ownerUserID)
	if err != nil {
		return nil, err
	}
	row, err := s.client.VoiceDevicePermission.Query().
		Where(
			voicedevicepermission.OwnerUserIDEQ(uid),
			voicedevicepermission.InstallationIDEQ(installationID),
		).
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return store.DefaultVoiceDevicePermission(ownerUserID, installationID), nil
		}
		return nil, mapError(err)
	}
	return entVoiceDevicePermToStore(row), nil
}

// SaveDevicePermission persists per-browser-profile permissions with CAS.
func (s *VoiceProactiveStore) SaveDevicePermission(ctx context.Context, perm *store.VoiceDevicePermission, expectedRevision int64) (*store.VoiceDevicePermission, error) {
	uid, err := parseUUID(perm.OwnerUserID)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC().Truncate(time.Microsecond)

	if expectedRevision == 0 {
		created, err := s.client.VoiceDevicePermission.Create().
			SetOwnerUserID(uid).
			SetInstallationID(perm.InstallationID).
			SetDeviceLabel(perm.DeviceLabel).
			SetAllowAnnouncements(perm.AllowAnnouncements).
			SetMuted(perm.Muted).
			SetRevision(1).
			SetLastSeenAt(now).
			SetUpdatedAt(now).
			Save(ctx)
		if err != nil {
			if ent.IsConstraintError(err) {
				return nil, store.ErrRevisionConflict
			}
			return nil, mapError(err)
		}
		return entVoiceDevicePermToStore(created), nil
	}

	n, err := s.client.VoiceDevicePermission.Update().
		Where(
			voicedevicepermission.OwnerUserIDEQ(uid),
			voicedevicepermission.InstallationIDEQ(perm.InstallationID),
			voicedevicepermission.RevisionEQ(expectedRevision),
		).
		SetDeviceLabel(perm.DeviceLabel).
		SetAllowAnnouncements(perm.AllowAnnouncements).
		SetMuted(perm.Muted).
		SetRevision(expectedRevision + 1).
		SetLastSeenAt(now).
		SetUpdatedAt(now).
		Save(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	if n == 0 {
		return nil, store.ErrRevisionConflict
	}
	row, err := s.client.VoiceDevicePermission.Query().
		Where(
			voicedevicepermission.OwnerUserIDEQ(uid),
			voicedevicepermission.InstallationIDEQ(perm.InstallationID),
		).
		Only(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	return entVoiceDevicePermToStore(row), nil
}

// TouchDeviceLastSeen updates last_seen_at without bumping revision.
func (s *VoiceProactiveStore) TouchDeviceLastSeen(ctx context.Context, ownerUserID, installationID string, now time.Time) error {
	uid, err := parseUUID(ownerUserID)
	if err != nil {
		return err
	}
	_, err = s.client.VoiceDevicePermission.Update().
		Where(
			voicedevicepermission.OwnerUserIDEQ(uid),
			voicedevicepermission.InstallationIDEQ(installationID),
		).
		SetLastSeenAt(now.UTC().Truncate(time.Microsecond)).
		Save(ctx)
	return mapError(err)
}

func ensureOwnerPrefsAnchor(ctx context.Context, client *ent.Client, ownerUID uuid.UUID, now time.Time) error {
	// Use CreateBulk (not single-row Create) so Ent does not scan RETURNING id
	// and fail with sql.ErrNoRows when ON CONFLICT DO NOTHING skips the insert.
	row := client.VoiceProactivePreference.Create().
		SetID(ownerUID).
		SetEnabled(false).
		SetDeliveryMode(voiceproactivepreference.DeliveryModeCardsOnly).
		SetAllowedProjectIds([]string{}).
		SetProjectScope(voiceproactivepreference.ProjectScopeNone).
		SetAllowedAgentIds([]string{}).
		SetAgentScope(voiceproactivepreference.AgentScopeAllInProjects).
		SetMutedAgentIds([]string{}).
		SetAllowedCategories(store.DefaultVoiceProactiveCategories()).
		SetQuietHoursEnabled(false).
		SetQuietTimezone("").
		SetRevision(0).
		SetUpdatedAt(now.UTC().Truncate(time.Microsecond))
	return mapError(client.VoiceProactivePreference.CreateBulk(row).
		OnConflictColumns(voiceproactivepreference.FieldID).
		DoNothing().
		Exec(ctx))
}

// lockOwnerPrefsRow acquires an exclusive row lock on the owner's
// voice_proactive_preferences row on Postgres (creating a revision-0 anchor
// row idempotently if absent) so per-owner cursor_seq allocation and
// preference/duplicate checks are strictly serialized until transaction commit.
func lockOwnerPrefsRow(ctx context.Context, client *ent.Client, ownerUID uuid.UUID) error {
	if client.Driver().Dialect() != dialect.Postgres {
		return nil
	}
	if err := ensureOwnerPrefsAnchor(ctx, client, ownerUID, time.Now().UTC()); err != nil {
		return err
	}
	_, err := client.VoiceProactivePreference.Query().
		Where(voiceproactivepreference.IDEQ(ownerUID)).
		ForUpdate().
		Only(ctx)
	return mapError(err)
}

func (s *VoiceProactiveStore) withOwnerCursorLock(ctx context.Context, ownerUID uuid.UUID, fn func(client *ent.Client) error) error {
	if s.inTx {
		if err := lockOwnerPrefsRow(ctx, s.client, ownerUID); err != nil {
			return err
		}
		return fn(s.client)
	}
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return markTransient(mapError(err))
	}
	defer func() {
		_ = tx.Rollback()
	}()
	if err := lockOwnerPrefsRow(ctx, tx.Client(), ownerUID); err != nil {
		return markTransient(err)
	}
	if err := fn(tx.Client()); err != nil {
		return markTransient(err)
	}
	if err := tx.Commit(); err != nil {
		return markTransient(mapError(err))
	}
	return nil
}

func nextCursorSeq(ctx context.Context, client *ent.Client, ownerUID uuid.UUID) (int64, error) {
	row, err := client.VoiceProactiveUpdate.Query().
		Where(voiceproactiveupdate.OwnerUserIDEQ(ownerUID)).
		Order(ent.Desc(voiceproactiveupdate.FieldCursorSeq)).
		First(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return 1, nil
		}
		return 0, mapError(err)
	}
	return row.CursorSeq + 1, nil
}

// FindDuplicateUpdate checks for an idempotent retry by caller-supplied
// idempotency_key or exact (topic, previous_revision, state, summary) retry.
func (s *VoiceProactiveStore) FindDuplicateUpdate(
	ctx context.Context,
	ownerUserID, projectID, senderAgentID, category, idempotencyKey, topic string,
	prevRev *int64,
	topicState, summary string,
) (*store.VoiceProactiveUpdate, error) {
	ownerUID, err := parseUUID(ownerUserID)
	if err != nil {
		return nil, err
	}
	senderUID, err := parseUUID(senderAgentID)
	if err != nil {
		return nil, err
	}

	if idempotencyKey != "" {
		row, err := s.client.VoiceProactiveUpdate.Query().
			Where(
				voiceproactiveupdate.OwnerUserIDEQ(ownerUID),
				voiceproactiveupdate.SenderAgentIDEQ(senderUID),
				voiceproactiveupdate.IdempotencyKeyEQ(idempotencyKey),
			).
			Only(ctx)
		if err == nil {
			return entVoiceProactiveUpdateToStore(row), nil
		}
		if !ent.IsNotFound(err) {
			return nil, mapError(err)
		}
		return nil, nil
	}

	projUID, err := parseUUID(projectID)
	if err != nil {
		return nil, err
	}

	if topic != "" {
		expectedRev := int64(1)
		if prevRev != nil && *prevRev > 0 {
			expectedRev = *prevRev + 1
		}
		row, err := s.client.VoiceProactiveUpdate.Query().
			Where(
				voiceproactiveupdate.OwnerUserIDEQ(ownerUID),
				voiceproactiveupdate.ProjectIDEQ(projUID),
				voiceproactiveupdate.SenderAgentIDEQ(senderUID),
				voiceproactiveupdate.TopicEQ(topic),
				voiceproactiveupdate.TopicRevisionEQ(expectedRev),
				voiceproactiveupdate.CategoryEQ(voiceproactiveupdate.Category(category)),
				voiceproactiveupdate.TopicStateEQ(voiceproactiveupdate.TopicState(topicState)),
				voiceproactiveupdate.SummaryEQ(summary),
			).
			First(ctx)
		if err == nil {
			return entVoiceProactiveUpdateToStore(row), nil
		}
		if !ent.IsNotFound(err) {
			return nil, mapError(err)
		}
		return nil, nil
	}

	// Standalone exact retry without idempotency_key: bound to a short 2-minute
	// retry window and still-pending, unseen rows so deliberate later updates
	// with the same summary are recorded as fresh updates.
	retryCutoff := time.Now().UTC().Add(-2 * time.Minute)
	row, err := s.client.VoiceProactiveUpdate.Query().
		Where(
			voiceproactiveupdate.OwnerUserIDEQ(ownerUID),
			voiceproactiveupdate.ProjectIDEQ(projUID),
			voiceproactiveupdate.SenderAgentIDEQ(senderUID),
			voiceproactiveupdate.TopicEQ(""),
			voiceproactiveupdate.CategoryEQ(voiceproactiveupdate.Category(category)),
			voiceproactiveupdate.TopicStateEQ(voiceproactiveupdate.TopicState(topicState)),
			voiceproactiveupdate.SummaryEQ(summary),
			voiceproactiveupdate.DeliveryStatusEQ(voiceproactiveupdate.DeliveryStatusPending),
			voiceproactiveupdate.SeenAtIsNil(),
			voiceproactiveupdate.CreatedAtGTE(retryCutoff),
		).
		Order(ent.Desc(voiceproactiveupdate.FieldCreatedAt)).
		First(ctx)
	if err == nil {
		return entVoiceProactiveUpdateToStore(row), nil
	}
	if !ent.IsNotFound(err) {
		return nil, mapError(err)
	}
	return nil, nil
}

// GetLatestTopicUpdate returns the highest-revision update for
// (ownerUserID, projectID, senderAgentID, topic), or nil if none exists.
func (s *VoiceProactiveStore) GetLatestTopicUpdate(ctx context.Context, ownerUserID, projectID, senderAgentID, topic string) (*store.VoiceProactiveUpdate, error) {
	ownerUID, err := parseUUID(ownerUserID)
	if err != nil {
		return nil, err
	}
	projUID, err := parseUUID(projectID)
	if err != nil {
		return nil, err
	}
	senderUID, err := parseUUID(senderAgentID)
	if err != nil {
		return nil, err
	}
	row, err := s.client.VoiceProactiveUpdate.Query().
		Where(
			voiceproactiveupdate.OwnerUserIDEQ(ownerUID),
			voiceproactiveupdate.ProjectIDEQ(projUID),
			voiceproactiveupdate.SenderAgentIDEQ(senderUID),
			voiceproactiveupdate.TopicEQ(topic),
		).
		Order(ent.Desc(voiceproactiveupdate.FieldTopicRevision)).
		First(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, nil
		}
		return nil, mapError(err)
	}
	return entVoiceProactiveUpdateToStore(row), nil
}

// SupersedeTopicUpdates transitions every open prior row for a topic to the
// new topic_state ("superseded" or "resolved"):
//   - Active/queued rows (pending, claiming, snoozed, catch_up, card_only)
//     transition both delivery_status and topic_state so queued speech is
//     cancelled on every device.
//   - Already-dismissed, spoken, or interrupted rows preserve their
//     delivery_status while closing topic_state and advancing revision and
//     cursor_seq so clients reconcile.
func (s *VoiceProactiveStore) SupersedeTopicUpdates(ctx context.Context, ownerUserID, projectID, senderAgentID, topic, newStatus string, now time.Time) error {
	ownerUID, err := parseUUID(ownerUserID)
	if err != nil {
		return err
	}
	projUID, err := parseUUID(projectID)
	if err != nil {
		return err
	}
	senderUID, err := parseUUID(senderAgentID)
	if err != nil {
		return err
	}
	ts := now.UTC().Truncate(time.Microsecond)
	return s.withOwnerCursorLock(ctx, ownerUID, func(client *ent.Client) error {
		rows, err := client.VoiceProactiveUpdate.Query().
			Where(
				voiceproactiveupdate.OwnerUserIDEQ(ownerUID),
				voiceproactiveupdate.ProjectIDEQ(projUID),
				voiceproactiveupdate.SenderAgentIDEQ(senderUID),
				voiceproactiveupdate.TopicEQ(topic),
				voiceproactiveupdate.TopicStateEQ(voiceproactiveupdate.TopicStateOpen),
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
			nextDelivery := r.DeliveryStatus
			switch r.DeliveryStatus {
			case voiceproactiveupdate.DeliveryStatusPending,
				voiceproactiveupdate.DeliveryStatusClaiming,
				voiceproactiveupdate.DeliveryStatusSnoozed,
				voiceproactiveupdate.DeliveryStatusCatchUp,
				voiceproactiveupdate.DeliveryStatusCardOnly:
				nextDelivery = voiceproactiveupdate.DeliveryStatus(newStatus)
			}
			n, err := client.VoiceProactiveUpdate.Update().
				Where(
					voiceproactiveupdate.IDEQ(r.ID),
					voiceproactiveupdate.OwnerUserIDEQ(ownerUID),
					voiceproactiveupdate.RevisionEQ(r.Revision),
				).
				SetDeliveryStatus(nextDelivery).
				SetTopicState(voiceproactiveupdate.TopicState(newStatus)).
				SetRevision(r.Revision + 1).
				SetCursorSeq(nextSeq).
				SetUpdatedAt(ts).
				Save(ctx)
			if err != nil {
				return mapError(err)
			}
			if n == 0 {
				return store.ErrRevisionConflict
			}
			nextSeq++
		}
		return nil
	})
}

// CreateUpdate inserts a new voice_proactive_updates row with a serialized
// monotonic per-user cursor_seq.
func (s *VoiceProactiveStore) CreateUpdate(ctx context.Context, u *store.VoiceProactiveUpdate) (*store.VoiceProactiveUpdate, error) {
	ownerUID, err := parseUUID(u.OwnerUserID)
	if err != nil {
		return nil, err
	}
	msgUID, err := parseUUID(u.SourceMessageID)
	if err != nil {
		return nil, err
	}
	convUID, err := parseUUID(u.SourceConversationID)
	if err != nil {
		return nil, err
	}
	projUID, err := parseUUID(u.ProjectID)
	if err != nil {
		return nil, err
	}
	senderUID, err := parseUUID(u.SenderAgentID)
	if err != nil {
		return nil, err
	}

	var idUID uuid.UUID
	if u.ID != "" {
		idUID, err = parseUUID(u.ID)
		if err != nil {
			return nil, err
		}
	}
	var decUID uuid.UUID
	if u.DecisionID != "" {
		decUID, err = parseUUID(u.DecisionID)
		if err != nil {
			return nil, err
		}
	}

	now := u.CreatedAt
	if now.IsZero() {
		now = time.Now().UTC()
	}
	now = now.UTC().Truncate(time.Microsecond)
	expires := u.ExpiresAt
	if expires.IsZero() {
		expires = now.Add(store.VoiceProactiveDefaultExpiry)
	}
	expires = expires.UTC().Truncate(time.Microsecond)

	var created *ent.VoiceProactiveUpdate
	if err := s.withOwnerCursorLock(ctx, ownerUID, func(client *ent.Client) error {
		nextSeq, err := nextCursorSeq(ctx, client, ownerUID)
		if err != nil {
			return err
		}

		create := client.VoiceProactiveUpdate.Create().
			SetOwnerUserID(ownerUID).
			SetSourceKey(u.SourceKey).
			SetSourceMessageID(msgUID).
			SetSourceConversationID(convUID).
			SetProjectID(projUID).
			SetSenderAgentID(senderUID).
			SetSenderAgentSlug(u.SenderAgentSlug).
			SetProjectSlug(u.ProjectSlug).
			SetCategory(voiceproactiveupdate.Category(u.Category)).
			SetTopic(u.Topic).
			SetTopicRevision(u.TopicRevision).
			SetTopicState(voiceproactiveupdate.TopicState(u.TopicState)).
			SetSummary(u.Summary).
			SetDeliveryStatus(voiceproactiveupdate.DeliveryStatus(u.DeliveryStatus)).
			SetSnoozeNextSession(u.SnoozeNextSession).
			SetClaimedLeaseGen(u.ClaimedLeaseGen).
			SetAttemptState(voiceproactiveupdate.AttemptState(u.AttemptState)).
			SetCursorSeq(nextSeq).
			SetRevision(1).
			SetCreatedAt(now).
			SetUpdatedAt(now).
			SetExpiresAt(expires)

		if u.ID != "" {
			create.SetID(idUID)
		}
		if u.DecisionID != "" {
			create.SetDecisionID(decUID)
		}
		if u.IdempotencyKey != "" {
			create.SetIdempotencyKey(u.IdempotencyKey)
		}

		row, err := create.Save(ctx)
		if err != nil {
			return mapError(err)
		}
		created = row
		return nil
	}); err != nil {
		return nil, err
	}
	return entVoiceProactiveUpdateToStore(created), nil
}

// GetUpdate fetches a single proactive update owned by ownerUserID.
func (s *VoiceProactiveStore) GetUpdate(ctx context.Context, ownerUserID, updateID string) (*store.VoiceProactiveUpdate, error) {
	ownerUID, err := parseUUID(ownerUserID)
	if err != nil {
		return nil, err
	}
	idUID, err := parseUUID(updateID)
	if err != nil {
		return nil, err
	}
	row, err := s.client.VoiceProactiveUpdate.Query().
		Where(
			voiceproactiveupdate.IDEQ(idUID),
			voiceproactiveupdate.OwnerUserIDEQ(ownerUID),
		).
		Only(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	return entVoiceProactiveUpdateToStore(row), nil
}

// GetUpdateBySourceMessageID returns the latest proactive update row owned by
// ownerUserID whose backing Live message is sourceMessageID.
func (s *VoiceProactiveStore) GetUpdateBySourceMessageID(ctx context.Context, ownerUserID, sourceMessageID string) (*store.VoiceProactiveUpdate, error) {
	ownerUID, err := parseUUID(ownerUserID)
	if err != nil {
		return nil, err
	}
	msgUID, err := parseUUID(sourceMessageID)
	if err != nil {
		return nil, err
	}
	row, err := s.client.VoiceProactiveUpdate.Query().
		Where(
			voiceproactiveupdate.OwnerUserIDEQ(ownerUID),
			voiceproactiveupdate.SourceMessageIDEQ(msgUID),
		).
		Order(ent.Desc(voiceproactiveupdate.FieldCursorSeq), ent.Desc(voiceproactiveupdate.FieldRevision)).
		First(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	return entVoiceProactiveUpdateToStore(row), nil
}

// ListUpdates returns cursor-paginated proactive updates for ownerUserID.
func (s *VoiceProactiveStore) ListUpdates(ctx context.Context, ownerUserID string, opts store.VoiceProactiveUpdateListOptions) ([]*store.VoiceProactiveUpdate, error) {
	ownerUID, err := parseUUID(ownerUserID)
	if err != nil {
		return nil, err
	}
	limit := opts.Limit
	if limit <= 0 || limit > 200 {
		limit = 50
	}

	q := s.client.VoiceProactiveUpdate.Query().
		Where(
			voiceproactiveupdate.OwnerUserIDEQ(ownerUID),
			voiceproactiveupdate.CursorSeqGT(opts.Cursor),
		)
	if !opts.IncludeArchived {
		q = q.Where(voiceproactiveupdate.DeliveryStatusNotIn(
			voiceproactiveupdate.DeliveryStatusDismissed,
			voiceproactiveupdate.DeliveryStatusSuperseded,
			voiceproactiveupdate.DeliveryStatusExpired,
		))
	}
	rows, err := q.
		Order(ent.Asc(voiceproactiveupdate.FieldCursorSeq)).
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

// UpdateItemCAS updates mutable triage fields of an update row with
// optimistic-concurrency CAS on expectedRevision and serialized cursor_seq.
func (s *VoiceProactiveStore) UpdateItemCAS(ctx context.Context, u *store.VoiceProactiveUpdate, expectedRevision int64) (*store.VoiceProactiveUpdate, error) {
	ownerUID, err := parseUUID(u.OwnerUserID)
	if err != nil {
		return nil, err
	}
	idUID, err := parseUUID(u.ID)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC().Truncate(time.Microsecond)

	var updated *ent.VoiceProactiveUpdate
	if err := s.withOwnerCursorLock(ctx, ownerUID, func(client *ent.Client) error {
		nextSeq, err := nextCursorSeq(ctx, client, ownerUID)
		if err != nil {
			return err
		}

		upd := client.VoiceProactiveUpdate.Update().
			Where(
				voiceproactiveupdate.IDEQ(idUID),
				voiceproactiveupdate.OwnerUserIDEQ(ownerUID),
				voiceproactiveupdate.RevisionEQ(expectedRevision),
			).
			SetDeliveryStatus(voiceproactiveupdate.DeliveryStatus(u.DeliveryStatus)).
			SetSnoozeNextSession(u.SnoozeNextSession).
			SetAttemptState(voiceproactiveupdate.AttemptState(u.AttemptState)).
			SetCursorSeq(nextSeq).
			SetRevision(expectedRevision + 1).
			SetUpdatedAt(now)

		if u.SeenAt != nil {
			upd.SetSeenAt(u.SeenAt.UTC().Truncate(time.Microsecond))
		} else {
			upd.ClearSeenAt()
		}
		if u.SnoozeUntil != nil {
			upd.SetSnoozeUntil(u.SnoozeUntil.UTC().Truncate(time.Microsecond))
		} else {
			upd.ClearSnoozeUntil()
		}
		if u.DismissedAt != nil {
			upd.SetDismissedAt(u.DismissedAt.UTC().Truncate(time.Microsecond))
		} else {
			upd.ClearDismissedAt()
		}
		if u.ActedOnAt != nil {
			upd.SetActedOnAt(u.ActedOnAt.UTC().Truncate(time.Microsecond))
		} else {
			upd.ClearActedOnAt()
		}

		n, err := upd.Save(ctx)
		if err != nil {
			return mapError(err)
		}
		if n == 0 {
			return store.ErrRevisionConflict
		}
		row, err := client.VoiceProactiveUpdate.Get(ctx, idUID)
		if err != nil {
			return mapError(err)
		}
		updated = row
		return nil
	}); err != nil {
		return nil, err
	}
	return entVoiceProactiveUpdateToStore(updated), nil
}

// CancelPendingSpeechForUser moves any pending or claiming updates for
// ownerUserID to card_only when the user disables proactive updates or
// switches delivery_mode to cards_only.
func (s *VoiceProactiveStore) CancelPendingSpeechForUser(ctx context.Context, ownerUserID string, now time.Time) error {
	ownerUID, err := parseUUID(ownerUserID)
	if err != nil {
		return err
	}
	ts := now.UTC().Truncate(time.Microsecond)
	return s.withOwnerCursorLock(ctx, ownerUID, func(client *ent.Client) error {
		rows, err := client.VoiceProactiveUpdate.Query().
			Where(
				voiceproactiveupdate.OwnerUserIDEQ(ownerUID),
				voiceproactiveupdate.DeliveryStatusIn(
					voiceproactiveupdate.DeliveryStatusPending,
					voiceproactiveupdate.DeliveryStatusClaiming,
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
				SetDeliveryStatus(voiceproactiveupdate.DeliveryStatusCardOnly).
				SetRevision(r.Revision + 1).
				SetCursorSeq(nextSeq).
				SetUpdatedAt(ts).
				Save(ctx)
			if err != nil {
				return mapError(err)
			}
			if n == 0 {
				return store.ErrRevisionConflict
			}
			nextSeq++
		}
		return nil
	})
}

// DeleteUserProactiveData removes all proactive update state owned by
// ownerUserID (used during user deletion cleanup).
func (s *VoiceProactiveStore) DeleteUserProactiveData(ctx context.Context, ownerUserID string) error {
	ownerUID, err := parseUUID(ownerUserID)
	if err != nil {
		return err
	}
	if _, err := s.client.VoiceProactiveRateEvent.Delete().
		Where(voiceproactiverateevent.OwnerUserIDEQ(ownerUID)).
		Exec(ctx); err != nil {
		return mapError(err)
	}
	if _, err := s.client.VoiceProactiveUpdate.Delete().
		Where(voiceproactiveupdate.OwnerUserIDEQ(ownerUID)).
		Exec(ctx); err != nil {
		return mapError(err)
	}
	if _, err := s.client.VoiceDevicePermission.Delete().
		Where(voicedevicepermission.OwnerUserIDEQ(ownerUID)).
		Exec(ctx); err != nil {
		return mapError(err)
	}
	if _, err := s.client.VoiceProactivePreference.Delete().
		Where(voiceproactivepreference.IDEQ(ownerUID)).
		Exec(ctx); err != nil {
		return mapError(err)
	}
	return nil
}
