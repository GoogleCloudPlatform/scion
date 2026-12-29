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
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"entgo.io/ent/dialect"
	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/entc"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/voicecontinuation"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/voiceplaybackattempt"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/voicesendintent"
	"github.com/GoogleCloudPlatform/scion/pkg/observability/txdiag"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const (
	voiceContinuationTokenPrefix = "vc_"
	voiceContinuationTokenBytes  = 32
	maxVoiceRequestIDLen         = 128
	maxVoiceUtteranceIDLen       = 128
	maxVoiceDeviceIDLen          = 128
	maxVoiceHubInstanceIDLen     = 128
	maxVoiceContinuationTokenLen = 96
	maxVoiceSlugLen              = 128
	maxVoiceOutcomeReasonLen     = 256
	defaultReconcileWindow       = 30 * time.Second
	defaultContinuationTTL       = 24 * time.Hour
	defaultPlaybackLeaseTTL      = 15 * time.Second
	continuationPruneGrace       = time.Hour
)

// VoiceContinuityStore is the cross-dialect (PostgreSQL + SQLite) Ent-backed
// implementation of store.VoiceContinuityStore (ptone/scion#12550).
type VoiceContinuityStore struct {
	client *ent.Client
}

var _ store.VoiceContinuityStore = (*VoiceContinuityStore)(nil)

// NewVoiceContinuityStore returns a VoiceContinuityStore backed by client.
func NewVoiceContinuityStore(client *ent.Client) *VoiceContinuityStore {
	return &VoiceContinuityStore{client: client}
}

// VoiceContinuity returns the Voice Mode continuity store sharing this
// composite store's Ent client.
func (c *CompositeStore) VoiceContinuity() *VoiceContinuityStore {
	return NewVoiceContinuityStore(c.client)
}

func (s *VoiceContinuityStore) isPG() bool {
	return s.client.Driver().Dialect() == dialect.Postgres
}

func (s *VoiceContinuityStore) ph(n int) string {
	if s.isPG() {
		return fmt.Sprintf("$%d", n)
	}
	return "?"
}

// dbNowMsExpr returns a SQL expression evaluating the database server's current
// UTC epoch time in milliseconds, avoiding Go wall-clock skew across replicas.
func (s *VoiceContinuityStore) dbNowMsExpr() string {
	if s.isPG() {
		return "CAST(FLOOR(EXTRACT(EPOCH FROM NOW()) * 1000) AS BIGINT)"
	}
	return "CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)"
}

// dbClockNowMsQuery returns a SQL query evaluating fresh database wall-clock
// UTC epoch milliseconds (clock_timestamp() on PostgreSQL rather than NOW() /
// transaction_timestamp(), so post-lock checks reflect post-wait time).
func (s *VoiceContinuityStore) dbClockNowMsQuery() string {
	if s.isPG() {
		return "SELECT CAST(FLOOR(EXTRACT(EPOCH FROM clock_timestamp()) * 1000) AS BIGINT)"
	}
	return "SELECT CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)"
}

type voiceContTx struct {
	tx     *sql.Tx
	client *ent.Client
	done   bool
}

func (t *voiceContTx) commit() error {
	t.done = true
	return t.tx.Commit()
}

func (t *voiceContTx) rollback() {
	if t.done {
		return
	}
	t.done = true
	_ = t.tx.Rollback()
}

func (s *VoiceContinuityStore) begin(ctx context.Context, readOnly bool) (*voiceContTx, error) {
	drv, ok := entc.SQLDriver(s.client.Driver())
	if !ok || drv.DB() == nil {
		return nil, errors.New("voice continuity store: not backed by a *sql.DB")
	}
	dialectName := drv.Dialect()
	var opts *sql.TxOptions
	if readOnly && dialectName == dialect.Postgres {
		opts = &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}
	}
	tx, err := txdiag.BeginTx(ctx, drv.DB(), opts)
	if err != nil {
		return nil, fmt.Errorf("voice continuity store: begin transaction: %w", err)
	}
	if !readOnly && dialectName != dialect.Postgres {
		if err := acquireSQLiteWriteLock(ctx, tx); err != nil {
			_ = tx.Rollback()
			return nil, fmt.Errorf("voice continuity store: acquire sqlite write lock: %w", err)
		}
	}
	return &voiceContTx{tx: tx, client: newTxClient(dialectName, tx)}, nil
}

// acquireSQLiteWriteLock upgrades a fresh SQLite transaction directly from
// UNLOCKED to RESERVED before any SELECT runs so SQLite honors busy_timeout
// instead of failing with SQLITE_BUSY_SNAPSHOT on a later SHARED->RESERVED
// upgrade. Using a parameterized write with an impossible sentinel UUID
// guarantees SQLite enters a write transaction without mutating any row.
func acquireSQLiteWriteLock(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM voice_playback_leases WHERE owner_user_id = ?`, uuid.Nil)
	return err
}

func voiceNowUTC() time.Time {
	return time.Now().UTC().Truncate(time.Microsecond)
}

func mintContinuationToken() (string, error) {
	var raw [voiceContinuationTokenBytes]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("voice continuity store: generate continuation token: %w", err)
	}
	return voiceContinuationTokenPrefix + base64.RawURLEncoding.EncodeToString(raw[:]), nil
}

func trimToMaxLen(s string, maxLen int) string {
	if maxLen <= 0 {
		return ""
	}
	if len(s) <= maxLen {
		return s
	}
	for maxLen > 0 && !utf8.RuneStart(s[maxLen]) {
		maxLen--
	}
	return s[:maxLen]
}

func parseOptionalUUID(raw string) (*uuid.UUID, error) {
	if raw == "" {
		return nil, nil
	}
	u, err := uuid.Parse(raw)
	if err != nil {
		return nil, err
	}
	return &u, nil
}

func entToVoiceContinuation(row *ent.VoiceContinuation) store.VoiceContinuation {
	out := store.VoiceContinuation{
		ID:                row.ID.String(),
		OwnerUserID:       row.OwnerUserID.String(),
		ContinuationToken: row.ContinuationToken,
		TransportEpoch:    row.TransportEpoch,
		Revision:          row.Revision,
		CreatedAt:         row.CreatedAt.UTC(),
		UpdatedAt:         row.UpdatedAt.UTC(),
		ExpiresAt:         row.ExpiresAt.UTC(),
	}
	if row.OwnerHubInstance != nil {
		out.OwnerHubInstance = *row.OwnerHubInstance
	}
	if row.ActiveDeviceID != nil {
		out.ActiveDeviceID = *row.ActiveDeviceID
	}
	if row.FocusedConversationID != nil {
		out.FocusedConversationID = row.FocusedConversationID.String()
	}
	if row.FocusedProjectID != nil {
		out.FocusedProjectID = row.FocusedProjectID.String()
	}
	return out
}

func entToVoiceSendIntent(row *ent.VoiceSendIntent) store.VoiceSendIntent {
	out := store.VoiceSendIntent{
		ID:                  row.ID.String(),
		OwnerUserID:         row.OwnerUserID.String(),
		ContinuationID:      row.ContinuationID.String(),
		RequestID:           row.RequestID,
		UtteranceID:         row.UtteranceID,
		Stage:               store.VoiceSendIntentStage(row.Stage),
		OwnerGeneration:     row.OwnerGeneration,
		Revision:            row.Revision,
		TargetAgentSlug:     row.TargetAgentSlug,
		TargetProjectSlug:   row.TargetProjectSlug,
		OutcomeReason:       row.OutcomeReason,
		CreatedAt:           row.CreatedAt.UTC(),
		UpdatedAt:           row.UpdatedAt.UTC(),
		ReconcileDeadlineAt: row.ReconcileDeadlineAt.UTC(),
	}
	if row.TargetAgentID != nil {
		out.TargetAgentID = row.TargetAgentID.String()
	}
	if row.TargetProjectID != nil {
		out.TargetProjectID = row.TargetProjectID.String()
	}
	if row.MessageID != nil {
		out.MessageID = row.MessageID.String()
	}
	if row.SettledAt != nil {
		ts := row.SettledAt.UTC()
		out.SettledAt = &ts
	}
	return out
}

func entToVoicePlaybackAttempt(row *ent.VoicePlaybackAttempt) store.VoicePlaybackAttempt {
	out := store.VoicePlaybackAttempt{
		ID:              row.ID.String(),
		OwnerUserID:     row.OwnerUserID.String(),
		ItemKind:        store.VoicePlaybackItemKind(row.ItemKind),
		ItemID:          row.ItemID.String(),
		LeaseGeneration: row.LeaseGeneration,
		DeviceID:        row.DeviceID,
		State:           store.VoicePlaybackAttemptState(row.State),
		StartedAt:       row.StartedAt.UTC(),
	}
	if row.ReplyID != nil {
		out.ReplyID = row.ReplyID.String()
	}
	if row.MessageID != nil {
		out.MessageID = row.MessageID.String()
	}
	if row.EndedAt != nil {
		ts := row.EndedAt.UTC()
		out.EndedAt = &ts
	}
	return out
}

// AttachOrCreateContinuation atomically re-attaches an unexpired continuation
// owned by ownerUserID (incrementing transport_epoch and revision), or mints a
// fresh continuation with identical neutral behavior for missing, expired,
// unknown, or cross-user tokens.
func (s *VoiceContinuityStore) AttachOrCreateContinuation(
	ctx context.Context,
	ownerUserID, requestedToken, deviceID, hubInstanceID string,
	ttl time.Duration,
) (store.AttachContinuationResult, error) {
	ownerUUID, err := uuid.Parse(ownerUserID)
	if err != nil {
		return store.AttachContinuationResult{}, fmt.Errorf("voice continuity store: invalid owner_user_id: %w", err)
	}
	if ttl <= 0 {
		ttl = defaultContinuationTTL
	}
	deviceID = trimToMaxLen(strings.TrimSpace(deviceID), maxVoiceDeviceIDLen)
	hubInstanceID = trimToMaxLen(strings.TrimSpace(hubInstanceID), maxVoiceHubInstanceIDLen)
	requestedToken = strings.TrimSpace(requestedToken)

	now := voiceNowUTC()
	expiresAt := now.Add(ttl)

	t, err := s.begin(ctx, false)
	if err != nil {
		return store.AttachContinuationResult{}, err
	}
	defer t.rollback()

	if requestedToken != "" && len(requestedToken) <= maxVoiceContinuationTokenLen {
		upd := t.client.VoiceContinuation.Update().
			Where(
				voicecontinuation.ContinuationToken(requestedToken),
				voicecontinuation.OwnerUserID(ownerUUID),
				voicecontinuation.ExpiresAtGT(now),
			).
			AddTransportEpoch(1).
			AddRevision(1).
			SetUpdatedAt(now).
			SetExpiresAt(expiresAt)
		if hubInstanceID != "" {
			upd = upd.SetOwnerHubInstance(hubInstanceID)
		} else {
			upd = upd.ClearOwnerHubInstance()
		}
		if deviceID != "" {
			upd = upd.SetActiveDeviceID(deviceID)
		} else {
			upd = upd.ClearActiveDeviceID()
		}
		n, err := upd.Save(ctx)
		if err != nil {
			return store.AttachContinuationResult{}, fmt.Errorf("voice continuity store: attach continuation: %w", err)
		}
		if n == 1 {
			row, err := t.client.VoiceContinuation.Query().
				Where(
					voicecontinuation.ContinuationToken(requestedToken),
					voicecontinuation.OwnerUserID(ownerUUID),
				).
				Only(ctx)
			if err != nil {
				return store.AttachContinuationResult{}, fmt.Errorf("voice continuity store: reload attached continuation: %w", err)
			}
			if err := t.commit(); err != nil {
				return store.AttachContinuationResult{}, fmt.Errorf("voice continuity store: attach continuation commit: %w", err)
			}
			return store.AttachContinuationResult{
				Continuation: entToVoiceContinuation(row),
				Verified:     true,
			}, nil
		}
	}

	token, err := mintContinuationToken()
	if err != nil {
		return store.AttachContinuationResult{}, err
	}
	create := t.client.VoiceContinuation.Create().
		SetOwnerUserID(ownerUUID).
		SetContinuationToken(token).
		SetTransportEpoch(1).
		SetRevision(1).
		SetCreatedAt(now).
		SetUpdatedAt(now).
		SetExpiresAt(expiresAt)
	if hubInstanceID != "" {
		create = create.SetOwnerHubInstance(hubInstanceID)
	}
	if deviceID != "" {
		create = create.SetActiveDeviceID(deviceID)
	}
	row, err := create.Save(ctx)
	if err != nil {
		return store.AttachContinuationResult{}, fmt.Errorf("voice continuity store: create continuation: %w", err)
	}
	if err := t.commit(); err != nil {
		return store.AttachContinuationResult{}, fmt.Errorf("voice continuity store: create continuation commit: %w", err)
	}
	return store.AttachContinuationResult{
		Continuation: entToVoiceContinuation(row),
		Verified:     false,
	}, nil
}

// VerifyContinuationToken reports whether token matches an unexpired
// continuation owned by ownerUserID without mutating transport_epoch.
// Missing, expired, unknown, and cross-user tokens all return (false, nil).
func (s *VoiceContinuityStore) VerifyContinuationToken(ctx context.Context, ownerUserID, token string) (bool, error) {
	ownerUUID, err := uuid.Parse(ownerUserID)
	if err != nil {
		return false, fmt.Errorf("voice continuity store: invalid owner_user_id: %w", err)
	}
	token = strings.TrimSpace(token)
	if token == "" || len(token) > maxVoiceContinuationTokenLen {
		return false, nil
	}
	exists, err := s.client.VoiceContinuation.Query().
		Where(
			voicecontinuation.ContinuationToken(token),
			voicecontinuation.OwnerUserID(ownerUUID),
			voicecontinuation.ExpiresAtGT(voiceNowUTC()),
		).
		Exist(ctx)
	if err != nil {
		return false, fmt.Errorf("voice continuity store: verify continuation token: %w", err)
	}
	return exists, nil
}

// UpdateContinuationFocus updates focused_conversation_id and focused_project_id
// fenced by (id, owner_user_id, transport_epoch, revision).
func (s *VoiceContinuityStore) UpdateContinuationFocus(
	ctx context.Context,
	ownerUserID, continuationID string,
	transportEpoch, expectedRevision int64,
	focusedConversationID, focusedProjectID string,
) (int64, error) {
	ownerUUID, err := uuid.Parse(ownerUserID)
	if err != nil {
		return 0, fmt.Errorf("voice continuity store: invalid owner_user_id: %w", err)
	}
	contUUID, err := uuid.Parse(continuationID)
	if err != nil {
		return 0, fmt.Errorf("voice continuity store: invalid continuation_id: %w", err)
	}
	convUUID, err := parseOptionalUUID(focusedConversationID)
	if err != nil {
		return 0, fmt.Errorf("voice continuity store: invalid focused_conversation_id: %w", err)
	}
	projUUID, err := parseOptionalUUID(focusedProjectID)
	if err != nil {
		return 0, fmt.Errorf("voice continuity store: invalid focused_project_id: %w", err)
	}

	now := voiceNowUTC()
	upd := s.client.VoiceContinuation.Update().
		Where(
			voicecontinuation.ID(contUUID),
			voicecontinuation.OwnerUserID(ownerUUID),
			voicecontinuation.TransportEpoch(transportEpoch),
			voicecontinuation.Revision(expectedRevision),
		).
		AddRevision(1).
		SetUpdatedAt(now)
	if convUUID != nil {
		upd = upd.SetFocusedConversationID(*convUUID)
	} else {
		upd = upd.ClearFocusedConversationID()
	}
	if projUUID != nil {
		upd = upd.SetFocusedProjectID(*projUUID)
	} else {
		upd = upd.ClearFocusedProjectID()
	}
	n, err := upd.Save(ctx)
	if err != nil {
		return 0, fmt.Errorf("voice continuity store: update continuation focus: %w", err)
	}
	if n == 0 {
		return 0, store.ErrVoiceContinuityStale
	}
	return expectedRevision + 1, nil
}

// CommitSendIntent persists a pre-dispatch intent row in stage "committed".
// RequestID may be any non-empty opaque string up to 128 bytes (including UUIDs
// and #12555 "drf_*" / "cmp_req_*" keys).
func (s *VoiceContinuityStore) CommitSendIntent(ctx context.Context, in store.CommitSendIntentInput) (store.VoiceSendIntent, error) {
	ownerUUID, err := uuid.Parse(in.OwnerUserID)
	if err != nil {
		return store.VoiceSendIntent{}, fmt.Errorf("voice continuity store: invalid owner_user_id: %w", err)
	}
	contUUID, err := uuid.Parse(in.ContinuationID)
	if err != nil {
		return store.VoiceSendIntent{}, fmt.Errorf("voice continuity store: invalid continuation_id: %w", err)
	}
	reqID := strings.TrimSpace(in.RequestID)
	if reqID == "" || len(reqID) > maxVoiceRequestIDLen {
		return store.VoiceSendIntent{}, fmt.Errorf("voice continuity store: invalid request_id length %d", len(reqID))
	}
	uttID := trimToMaxLen(strings.TrimSpace(in.UtteranceID), maxVoiceUtteranceIDLen)
	ownerGen := in.OwnerGeneration
	if ownerGen <= 0 {
		ownerGen = 1
	}
	window := in.ReconcileWindow
	if window <= 0 {
		window = defaultReconcileWindow
	}
	now := voiceNowUTC()

	t, err := s.begin(ctx, false)
	if err != nil {
		return store.VoiceSendIntent{}, err
	}
	defer t.rollback()

	// Verify the continuation exists, is unexpired, belongs to ownerUUID, and
	// still matches ownerGen (transport_epoch) in the database so a superseded
	// session cannot commit a new intent.
	contCheckQ := fmt.Sprintf(`SELECT 1 FROM voice_continuations
WHERE id = %s
  AND owner_user_id = %s
  AND transport_epoch = %s
  AND expires_at > %s`,
		s.ph(1), s.ph(2), s.ph(3), s.ph(4),
	)
	if s.isPG() {
		contCheckQ += " FOR SHARE"
	}
	var one int
	if err := t.tx.QueryRowContext(ctx, contCheckQ, contUUID, ownerUUID, ownerGen, now).Scan(&one); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return store.VoiceSendIntent{}, store.ErrVoiceContinuityStale
		}
		return store.VoiceSendIntent{}, fmt.Errorf("voice continuity store: verify continuation epoch on commit: %w", err)
	}

	row, err := t.client.VoiceSendIntent.Create().
		SetOwnerUserID(ownerUUID).
		SetContinuationID(contUUID).
		SetRequestID(reqID).
		SetUtteranceID(uttID).
		SetStage(voicesendintent.StageCommitted).
		SetOwnerGeneration(ownerGen).
		SetRevision(1).
		SetCreatedAt(now).
		SetUpdatedAt(now).
		SetReconcileDeadlineAt(now.Add(window)).
		Save(ctx)
	if err != nil {
		if ent.IsConstraintError(err) {
			return store.VoiceSendIntent{}, fmt.Errorf("%w: %v", store.ErrVoiceIntentExists, err)
		}
		return store.VoiceSendIntent{}, fmt.Errorf("voice continuity store: commit send intent: %w", err)
	}
	if err := t.commit(); err != nil {
		return store.VoiceSendIntent{}, fmt.Errorf("voice continuity store: commit send intent tx: %w", err)
	}
	return entToVoiceSendIntent(row), nil
}

// ClaimIntentForDispatch executes the atomic committed -> dispatching CAS
// fenced by owner_user_id, request_id, stage == committed, and owner_generation.
func (s *VoiceContinuityStore) ClaimIntentForDispatch(
	ctx context.Context,
	ownerUserID, requestID string,
	ownerGeneration int64,
	target store.VoiceSendIntentTarget,
) (store.VoiceSendIntent, bool, error) {
	ownerUUID, err := uuid.Parse(ownerUserID)
	if err != nil {
		return store.VoiceSendIntent{}, false, fmt.Errorf("voice continuity store: invalid owner_user_id: %w", err)
	}
	reqID := strings.TrimSpace(requestID)
	if reqID == "" || len(reqID) > maxVoiceRequestIDLen {
		return store.VoiceSendIntent{}, false, fmt.Errorf("voice continuity store: invalid request_id")
	}
	targetAgentUUID, err := parseOptionalUUID(target.AgentID)
	if err != nil {
		return store.VoiceSendIntent{}, false, fmt.Errorf("voice continuity store: invalid target_agent_id: %w", err)
	}
	targetProjectUUID, err := parseOptionalUUID(target.ProjectID)
	if err != nil {
		return store.VoiceSendIntent{}, false, fmt.Errorf("voice continuity store: invalid target_project_id: %w", err)
	}

	now := voiceNowUTC()
	t, err := s.begin(ctx, false)
	if err != nil {
		return store.VoiceSendIntent{}, false, err
	}
	defer t.rollback()

	// Ensure the owning continuation still matches ownerGeneration (transport_epoch)
	// and has not expired in the database before claiming the intent for dispatch.
	epochCheckQ := fmt.Sprintf(`SELECT 1 FROM voice_send_intents i
INNER JOIN voice_continuations c ON c.id = i.continuation_id
WHERE i.owner_user_id = %s
  AND i.request_id = %s
  AND i.stage = 'committed'
  AND i.owner_generation = %s
  AND c.owner_user_id = %s
  AND c.transport_epoch = %s
  AND c.expires_at > %s`,
		s.ph(1), s.ph(2), s.ph(3), s.ph(4), s.ph(5), s.ph(6),
	)
	if s.isPG() {
		epochCheckQ += " FOR UPDATE OF i"
	}
	var one int
	if err := t.tx.QueryRowContext(ctx, epochCheckQ, ownerUUID, reqID, ownerGeneration, ownerUUID, ownerGeneration, now).Scan(&one); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return store.VoiceSendIntent{}, false, nil
		}
		return store.VoiceSendIntent{}, false, fmt.Errorf("voice continuity store: verify continuation epoch on claim: %w", err)
	}

	upd := t.client.VoiceSendIntent.Update().
		Where(
			voicesendintent.OwnerUserID(ownerUUID),
			voicesendintent.RequestID(reqID),
			voicesendintent.StageEQ(voicesendintent.StageCommitted),
			voicesendintent.OwnerGeneration(ownerGeneration),
		).
		SetStage(voicesendintent.StageDispatching).
		AddRevision(1).
		SetUpdatedAt(now)
	if targetAgentUUID != nil {
		upd = upd.SetTargetAgentID(*targetAgentUUID)
	}
	if target.AgentSlug != "" {
		upd = upd.SetTargetAgentSlug(trimToMaxLen(target.AgentSlug, maxVoiceSlugLen))
	}
	if targetProjectUUID != nil {
		upd = upd.SetTargetProjectID(*targetProjectUUID)
	}
	if target.ProjectSlug != "" {
		upd = upd.SetTargetProjectSlug(trimToMaxLen(target.ProjectSlug, maxVoiceSlugLen))
	}

	n, err := upd.Save(ctx)
	if err != nil {
		return store.VoiceSendIntent{}, false, fmt.Errorf("voice continuity store: claim intent for dispatch: %w", err)
	}
	if n == 0 {
		return store.VoiceSendIntent{}, false, nil
	}
	row, err := t.client.VoiceSendIntent.Query().
		Where(
			voicesendintent.OwnerUserID(ownerUUID),
			voicesendintent.RequestID(reqID),
		).
		Only(ctx)
	if err != nil {
		return store.VoiceSendIntent{}, false, fmt.Errorf("voice continuity store: reload claimed intent: %w", err)
	}
	if err := t.commit(); err != nil {
		return store.VoiceSendIntent{}, false, fmt.Errorf("voice continuity store: claim intent commit: %w", err)
	}
	return entToVoiceSendIntent(row), true, nil
}

// SettleSendIntent transitions a send intent to a terminal or unconfirmed stage
// enforcing §3.4 precedence: accepted/failed/denied are terminal and never
// overwritten; unconfirmed may upgrade to accepted/failed/denied.
func (s *VoiceContinuityStore) SettleSendIntent(ctx context.Context, in store.SettleSendIntentInput) (store.VoiceSendIntent, bool, error) {
	ownerUUID, err := uuid.Parse(in.OwnerUserID)
	if err != nil {
		return store.VoiceSendIntent{}, false, fmt.Errorf("voice continuity store: invalid owner_user_id: %w", err)
	}
	reqID := strings.TrimSpace(in.RequestID)
	if reqID == "" || len(reqID) > maxVoiceRequestIDLen {
		return store.VoiceSendIntent{}, false, fmt.Errorf("voice continuity store: invalid request_id")
	}
	var allowedFrom []voicesendintent.Stage
	switch in.Stage {
	case store.VoiceSendIntentUnconfirmed:
		allowedFrom = []voicesendintent.Stage{
			voicesendintent.StageCommitted,
			voicesendintent.StageDispatching,
		}
	case store.VoiceSendIntentAccepted, store.VoiceSendIntentFailed, store.VoiceSendIntentDenied:
		if in.OnlyFromCommitted {
			allowedFrom = []voicesendintent.Stage{voicesendintent.StageCommitted}
		} else {
			allowedFrom = []voicesendintent.Stage{
				voicesendintent.StageCommitted,
				voicesendintent.StageDispatching,
				voicesendintent.StageUnconfirmed,
			}
		}
	default:
		return store.VoiceSendIntent{}, false, fmt.Errorf("voice continuity store: invalid settle stage %q", in.Stage)
	}
	msgUUID, err := parseOptionalUUID(in.MessageID)
	if err != nil {
		return store.VoiceSendIntent{}, false, fmt.Errorf("voice continuity store: invalid message_id: %w", err)
	}

	now := voiceNowUTC()
	t, err := s.begin(ctx, false)
	if err != nil {
		return store.VoiceSendIntent{}, false, err
	}
	defer t.rollback()

	upd := t.client.VoiceSendIntent.Update().
		Where(
			voicesendintent.OwnerUserID(ownerUUID),
			voicesendintent.RequestID(reqID),
			voicesendintent.StageIn(allowedFrom...),
		)
	if in.RequireOwnerGeneration > 0 {
		upd = upd.Where(voicesendintent.OwnerGeneration(in.RequireOwnerGeneration))
	}
	upd = upd.
		SetStage(voicesendintent.Stage(in.Stage)).
		AddRevision(1).
		SetUpdatedAt(now).
		SetSettledAt(now)
	if msgUUID != nil {
		upd = upd.SetMessageID(*msgUUID)
	}
	if in.TargetAgentSlug != "" {
		upd = upd.SetTargetAgentSlug(trimToMaxLen(in.TargetAgentSlug, maxVoiceSlugLen))
	}
	if in.TargetProjectSlug != "" {
		upd = upd.SetTargetProjectSlug(trimToMaxLen(in.TargetProjectSlug, maxVoiceSlugLen))
	}
	if in.OutcomeReason != "" {
		upd = upd.SetOutcomeReason(trimToMaxLen(in.OutcomeReason, maxVoiceOutcomeReasonLen))
	}

	n, err := upd.Save(ctx)
	if err != nil {
		return store.VoiceSendIntent{}, false, fmt.Errorf("voice continuity store: settle send intent: %w", err)
	}
	if n == 0 {
		return store.VoiceSendIntent{}, false, nil
	}
	row, err := t.client.VoiceSendIntent.Query().
		Where(
			voicesendintent.OwnerUserID(ownerUUID),
			voicesendintent.RequestID(reqID),
		).
		Only(ctx)
	if err != nil {
		return store.VoiceSendIntent{}, false, fmt.Errorf("voice continuity store: reload settled intent: %w", err)
	}
	if err := t.commit(); err != nil {
		return store.VoiceSendIntent{}, false, fmt.Errorf("voice continuity store: settle send intent commit: %w", err)
	}
	return entToVoiceSendIntent(row), true, nil
}

// GetSendIntent fetches one intent strictly scoped to ownerUserID.
func (s *VoiceContinuityStore) GetSendIntent(ctx context.Context, ownerUserID, requestID string) (*store.VoiceSendIntent, error) {
	ownerUUID, err := uuid.Parse(ownerUserID)
	if err != nil {
		return nil, fmt.Errorf("voice continuity store: invalid owner_user_id: %w", err)
	}
	row, err := s.client.VoiceSendIntent.Query().
		Where(
			voicesendintent.OwnerUserID(ownerUUID),
			voicesendintent.RequestID(strings.TrimSpace(requestID)),
		).
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, store.ErrNotFound
		}
		return nil, fmt.Errorf("voice continuity store: get send intent: %w", err)
	}
	out := entToVoiceSendIntent(row)
	return &out, nil
}

// ListUnresolvedSendIntents returns intents in committed or dispatching stages
// for ownerUserID ordered oldest-first.
func (s *VoiceContinuityStore) ListUnresolvedSendIntents(ctx context.Context, ownerUserID string, limit int) ([]store.VoiceSendIntent, error) {
	ownerUUID, err := uuid.Parse(ownerUserID)
	if err != nil {
		return nil, fmt.Errorf("voice continuity store: invalid owner_user_id: %w", err)
	}
	q := s.client.VoiceSendIntent.Query().
		Where(
			voicesendintent.OwnerUserID(ownerUUID),
			voicesendintent.StageIn(voicesendintent.StageCommitted, voicesendintent.StageDispatching),
		).
		Order(ent.Asc(voicesendintent.FieldCreatedAt))
	if limit > 0 {
		q = q.Limit(limit)
	}
	rows, err := q.All(ctx)
	if err != nil {
		return nil, fmt.Errorf("voice continuity store: list unresolved send intents: %w", err)
	}
	out := make([]store.VoiceSendIntent, 0, len(rows))
	for _, r := range rows {
		out = append(out, entToVoiceSendIntent(r))
	}
	return out, nil
}

// ListRecentSendIntents returns intents created at or after since for
// ownerUserID ordered newest-first.
func (s *VoiceContinuityStore) ListRecentSendIntents(ctx context.Context, ownerUserID string, since time.Time, limit int) ([]store.VoiceSendIntent, error) {
	ownerUUID, err := uuid.Parse(ownerUserID)
	if err != nil {
		return nil, fmt.Errorf("voice continuity store: invalid owner_user_id: %w", err)
	}
	q := s.client.VoiceSendIntent.Query().
		Where(
			voicesendintent.OwnerUserID(ownerUUID),
			voicesendintent.CreatedAtGTE(since.UTC()),
		).
		Order(ent.Desc(voicesendintent.FieldCreatedAt))
	if limit > 0 {
		q = q.Limit(limit)
	}
	rows, err := q.All(ctx)
	if err != nil {
		return nil, fmt.Errorf("voice continuity store: list recent send intents: %w", err)
	}
	out := make([]store.VoiceSendIntent, 0, len(rows))
	for _, r := range rows {
		out = append(out, entToVoiceSendIntent(r))
	}
	return out, nil
}

// ClaimPlaybackLease atomically claims or takes over the per-user playback
// lease using database server time (expires_at_ms vs dbNowMsExpr).
func (s *VoiceContinuityStore) ClaimPlaybackLease(
	ctx context.Context,
	ownerUserID, deviceID, continuationID, hubInstanceID string,
	ttl time.Duration,
	forceTakeover bool,
) (store.ClaimPlaybackLeaseResult, error) {
	ownerUUID, err := uuid.Parse(ownerUserID)
	if err != nil {
		return store.ClaimPlaybackLeaseResult{}, fmt.Errorf("voice continuity store: invalid owner_user_id: %w", err)
	}
	deviceID = trimToMaxLen(strings.TrimSpace(deviceID), maxVoiceDeviceIDLen)
	if deviceID == "" {
		return store.ClaimPlaybackLeaseResult{}, errors.New("voice continuity store: device_id is required")
	}
	hubInstanceID = trimToMaxLen(strings.TrimSpace(hubInstanceID), maxVoiceHubInstanceIDLen)
	contUUID, err := parseOptionalUUID(continuationID)
	if err != nil {
		return store.ClaimPlaybackLeaseResult{}, fmt.Errorf("voice continuity store: invalid continuation_id: %w", err)
	}
	if ttl <= 0 {
		ttl = defaultPlaybackLeaseTTL
	}
	ttlMs := ttl.Milliseconds()
	if ttlMs <= 0 {
		ttlMs = 1
	}

	now := voiceNowUTC()
	expDiag := now.Add(ttl)
	nowMs := s.dbNowMsExpr()
	forceFlag := 0
	if forceTakeover {
		forceFlag = 1
	}

	q := fmt.Sprintf(`INSERT INTO voice_playback_leases
  (owner_user_id, device_id, continuation_id, hub_instance_id, generation, acquired_at, renewed_at, expires_at, expires_at_ms)
VALUES (%s, %s, %s, %s, 1, %s, %s, %s, %s + %s)
ON CONFLICT (owner_user_id) DO UPDATE SET
  device_id       = excluded.device_id,
  continuation_id = excluded.continuation_id,
  hub_instance_id = excluded.hub_instance_id,
  generation      = voice_playback_leases.generation + 1,
  acquired_at     = CASE
                      WHEN voice_playback_leases.device_id = excluded.device_id
                       AND voice_playback_leases.expires_at_ms > %s
                      THEN voice_playback_leases.acquired_at
                      ELSE excluded.acquired_at
                    END,
  renewed_at      = excluded.renewed_at,
  expires_at      = excluded.expires_at,
  expires_at_ms   = %s + %s
WHERE (%s = 1)
   OR (voice_playback_leases.expires_at_ms <= %s)
   OR (voice_playback_leases.device_id = excluded.device_id)
RETURNING generation, expires_at_ms`,
		s.ph(1), s.ph(2), s.ph(3), s.ph(4), s.ph(5), s.ph(6), s.ph(7), nowMs, s.ph(8),
		nowMs,
		nowMs, s.ph(9),
		s.ph(10), nowMs,
	)

	var contArg any
	if contUUID != nil {
		contArg = *contUUID
	}

	t, err := s.begin(ctx, false)
	if err != nil {
		return store.ClaimPlaybackLeaseResult{}, err
	}
	defer t.rollback()

	var res store.ClaimPlaybackLeaseResult
	err = t.tx.QueryRowContext(ctx, q,
		ownerUUID, deviceID, contArg, hubInstanceID,
		now, now, expDiag, ttlMs,
		ttlMs, forceFlag,
	).Scan(&res.Generation, &res.ExpiresAtMs)
	if err == nil {
		if err := t.commit(); err != nil {
			return store.ClaimPlaybackLeaseResult{}, fmt.Errorf("voice continuity store: claim playback lease commit: %w", err)
		}
		res.Acquired = true
		return res, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return store.ClaimPlaybackLeaseResult{}, fmt.Errorf("voice continuity store: claim playback lease: %w", err)
	}

	// Another device holds an unexpired lease and forceTakeover == false.
	// Read the current generation for fencing without mutating the row.
	selQ := fmt.Sprintf(`SELECT generation, expires_at_ms FROM voice_playback_leases WHERE owner_user_id = %s`, s.ph(1))
	if selErr := t.tx.QueryRowContext(ctx, selQ, ownerUUID).Scan(&res.Generation, &res.ExpiresAtMs); selErr != nil {
		return store.ClaimPlaybackLeaseResult{}, fmt.Errorf("voice continuity store: read competing playback lease: %w", selErr)
	}
	if err := t.commit(); err != nil {
		return store.ClaimPlaybackLeaseResult{}, fmt.Errorf("voice continuity store: read competing playback lease commit: %w", err)
	}
	res.Acquired = false
	return res, nil
}

// RenewPlaybackLease extends an active playback lease fenced by
// (owner_user_id, device_id, generation, expires_at_ms > dbNowMs).
func (s *VoiceContinuityStore) RenewPlaybackLease(
	ctx context.Context,
	ownerUserID, deviceID string,
	generation int64,
	ttl time.Duration,
) (int64, error) {
	ownerUUID, err := uuid.Parse(ownerUserID)
	if err != nil {
		return 0, fmt.Errorf("voice continuity store: invalid owner_user_id: %w", err)
	}
	if ttl <= 0 {
		ttl = defaultPlaybackLeaseTTL
	}
	ttlMs := ttl.Milliseconds()
	if ttlMs <= 0 {
		ttlMs = 1
	}
	now := voiceNowUTC()
	expDiag := now.Add(ttl)
	nowMs := s.dbNowMsExpr()

	q := fmt.Sprintf(`UPDATE voice_playback_leases
SET renewed_at = %s, expires_at = %s, expires_at_ms = %s + %s
WHERE owner_user_id = %s
  AND device_id = %s
  AND generation = %s
  AND expires_at_ms > %s
RETURNING expires_at_ms`,
		s.ph(1), s.ph(2), nowMs, s.ph(3),
		s.ph(4), s.ph(5), s.ph(6), nowMs,
	)

	t, err := s.begin(ctx, false)
	if err != nil {
		return 0, err
	}
	defer t.rollback()

	var newExpMs int64
	if err := t.tx.QueryRowContext(ctx, q, now, expDiag, ttlMs, ownerUUID, deviceID, generation).Scan(&newExpMs); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, store.ErrVoicePlaybackLeaseLost
		}
		return 0, fmt.Errorf("voice continuity store: renew playback lease: %w", err)
	}
	if err := t.commit(); err != nil {
		return 0, fmt.Errorf("voice continuity store: renew playback lease commit: %w", err)
	}
	return newExpMs, nil
}

// VerifyPlaybackLease reports whether (ownerUserID, deviceID, generation)
// currently holds a non-expired lease in database time.
func (s *VoiceContinuityStore) VerifyPlaybackLease(ctx context.Context, ownerUserID, deviceID string, generation int64) (bool, error) {
	ownerUUID, err := uuid.Parse(ownerUserID)
	if err != nil {
		return false, fmt.Errorf("voice continuity store: invalid owner_user_id: %w", err)
	}
	t, err := s.begin(ctx, true)
	if err != nil {
		return false, err
	}
	defer t.rollback()

	ok, err := s.verifyLeaseTx(ctx, t.tx, ownerUUID, deviceID, generation)
	if err != nil {
		return false, err
	}
	if err := t.commit(); err != nil {
		return false, fmt.Errorf("voice continuity store: verify playback lease commit: %w", err)
	}
	return ok, nil
}

// VerifyLeaseInTx verifies that (ownerUserID, deviceID, generation) currently
// holds a live playback lease inside a caller-owned SQL transaction.
// On PostgreSQL it acquires a FOR UPDATE row lock on voice_playback_leases;
// on SQLite it acquires the RESERVED write lock up front so subsequent writes
// in the same transaction do not hit SQLITE_BUSY_SNAPSHOT.
func (s *VoiceContinuityStore) VerifyLeaseInTx(ctx context.Context, tx *sql.Tx, ownerUserID, deviceID string, generation int64) error {
	if tx == nil {
		return errors.New("voice continuity store: tx is required")
	}
	ownerUUID, err := uuid.Parse(ownerUserID)
	if err != nil {
		return fmt.Errorf("voice continuity store: invalid owner_user_id: %w", err)
	}
	if !s.isPG() {
		if err := acquireSQLiteWriteLock(ctx, tx); err != nil {
			return fmt.Errorf("voice continuity store: acquire sqlite write lock in tx: %w", err)
		}
	}
	// Lock the lease row by primary key first, then evaluate fresh DB wall-clock
	// time (clock_timestamp() on Postgres) AFTER the lock is held. Putting
	// expires_at_ms > NOW() in the WHERE clause is unsafe on PostgreSQL because
	// NOW() is frozen at transaction start and LockRows does not re-evaluate
	// WHERE on an unmodified tuple after a lock wait.
	q := fmt.Sprintf(`SELECT device_id, generation, expires_at_ms
FROM voice_playback_leases
WHERE owner_user_id = %s`,
		s.ph(1),
	)
	if s.isPG() {
		q += " FOR UPDATE"
	}
	var (
		gotDevice string
		gotGen    int64
		gotExpMs  int64
	)
	err = tx.QueryRowContext(ctx, q, ownerUUID).Scan(&gotDevice, &gotGen, &gotExpMs)
	if errors.Is(err, sql.ErrNoRows) {
		return store.ErrVoicePlaybackLeaseLost
	}
	if err != nil {
		return fmt.Errorf("voice continuity store: verify playback lease in tx: %w", err)
	}
	var nowMs int64
	if err := tx.QueryRowContext(ctx, s.dbClockNowMsQuery()).Scan(&nowMs); err != nil {
		return fmt.Errorf("voice continuity store: read db clock in tx: %w", err)
	}
	if gotDevice != deviceID || gotGen != generation || gotExpMs <= nowMs {
		return store.ErrVoicePlaybackLeaseLost
	}
	return nil
}

func (s *VoiceContinuityStore) verifyLeaseTx(ctx context.Context, tx *sql.Tx, ownerUUID uuid.UUID, deviceID string, generation int64) (bool, error) {
	q := fmt.Sprintf(`SELECT 1 FROM voice_playback_leases
WHERE owner_user_id = %s
  AND device_id = %s
  AND generation = %s
  AND expires_at_ms > %s`,
		s.ph(1), s.ph(2), s.ph(3), s.dbNowMsExpr(),
	)
	var one int
	err := tx.QueryRowContext(ctx, q, ownerUUID, deviceID, generation).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("voice continuity store: verify playback lease: %w", err)
	}
	return true, nil
}

// ReleasePlaybackLease zeroes expires_at_ms (preserving generation monotonicity)
// when (ownerUserID, deviceID, generation) matches.
func (s *VoiceContinuityStore) ReleasePlaybackLease(ctx context.Context, ownerUserID, deviceID string, generation int64) error {
	ownerUUID, err := uuid.Parse(ownerUserID)
	if err != nil {
		return fmt.Errorf("voice continuity store: invalid owner_user_id: %w", err)
	}
	now := voiceNowUTC()
	q := fmt.Sprintf(`UPDATE voice_playback_leases
SET expires_at_ms = 0, expires_at = %s
WHERE owner_user_id = %s
  AND device_id = %s
  AND generation = %s`,
		s.ph(1), s.ph(2), s.ph(3), s.ph(4),
	)
	t, err := s.begin(ctx, false)
	if err != nil {
		return err
	}
	defer t.rollback()

	if _, err := t.tx.ExecContext(ctx, q, now, ownerUUID, deviceID, generation); err != nil {
		return fmt.Errorf("voice continuity store: release playback lease: %w", err)
	}
	if err := t.commit(); err != nil {
		return fmt.Errorf("voice continuity store: release playback lease commit: %w", err)
	}
	return nil
}

// GetPlaybackLeaseStatus inspects whether deviceID or another device currently
// holds a live playback lease for ownerUserID in database time.
func (s *VoiceContinuityStore) GetPlaybackLeaseStatus(ctx context.Context, ownerUserID, deviceID string) (store.VoicePlaybackLeaseStatus, error) {
	ownerUUID, err := uuid.Parse(ownerUserID)
	if err != nil {
		return store.VoicePlaybackLeaseStatus{}, fmt.Errorf("voice continuity store: invalid owner_user_id: %w", err)
	}
	q := fmt.Sprintf(`SELECT device_id, generation, expires_at_ms, CASE WHEN expires_at_ms > %s THEN 1 ELSE 0 END
FROM voice_playback_leases
WHERE owner_user_id = %s`, s.dbNowMsExpr(), s.ph(1))

	t, err := s.begin(ctx, true)
	if err != nil {
		return store.VoicePlaybackLeaseStatus{}, err
	}
	defer t.rollback()

	var (
		holderDevice string
		gen          int64
		expMs        int64
		active       int
	)
	err = t.tx.QueryRowContext(ctx, q, ownerUUID).Scan(&holderDevice, &gen, &expMs, &active)
	if errors.Is(err, sql.ErrNoRows) {
		_ = t.commit()
		return store.VoicePlaybackLeaseStatus{}, nil
	}
	if err != nil {
		return store.VoicePlaybackLeaseStatus{}, fmt.Errorf("voice continuity store: get playback lease status: %w", err)
	}
	if err := t.commit(); err != nil {
		return store.VoicePlaybackLeaseStatus{}, fmt.Errorf("voice continuity store: get playback lease status commit: %w", err)
	}
	out := store.VoicePlaybackLeaseStatus{
		Generation:  gen,
		ExpiresAtMs: expMs,
	}
	if active == 1 {
		if deviceID != "" && holderDevice == deviceID {
			out.Owner = true
		} else {
			out.ActiveElsewhere = true
		}
	}
	return out, nil
}

// StartPlaybackAttempt records a "started" presentation attempt after verifying
// that (ownerUserID, deviceID, leaseGeneration) holds a live playback lease in
// the same transaction.
func (s *VoiceContinuityStore) StartPlaybackAttempt(
	ctx context.Context,
	in store.StartPlaybackAttemptInput,
) (store.VoicePlaybackAttempt, error) {
	ownerUUID, err := uuid.Parse(in.OwnerUserID)
	if err != nil {
		return store.VoicePlaybackAttempt{}, fmt.Errorf("voice continuity store: invalid owner_user_id: %w", err)
	}
	itemKind := in.ItemKind
	if itemKind == "" {
		itemKind = store.VoicePlaybackItemReply
	}
	switch itemKind {
	case store.VoicePlaybackItemReply,
		store.VoicePlaybackItemProactiveUpdate,
		store.VoicePlaybackItemProactiveDigest,
		store.VoicePlaybackItemProactiveCatchupRecap:
	default:
		return store.VoicePlaybackAttempt{}, fmt.Errorf("voice continuity store: invalid item_kind %q", itemKind)
	}
	rawItemID := strings.TrimSpace(in.ItemID)
	if rawItemID == "" && in.ReplyID != "" {
		rawItemID = strings.TrimSpace(in.ReplyID)
	}
	itemUUID, err := uuid.Parse(rawItemID)
	if err != nil {
		return store.VoicePlaybackAttempt{}, fmt.Errorf("voice continuity store: invalid item_id: %w", err)
	}
	replyUUID, err := parseOptionalUUID(in.ReplyID)
	if err != nil {
		return store.VoicePlaybackAttempt{}, fmt.Errorf("voice continuity store: invalid reply_id: %w", err)
	}
	msgUUID, err := parseOptionalUUID(in.MessageID)
	if err != nil {
		return store.VoicePlaybackAttempt{}, fmt.Errorf("voice continuity store: invalid message_id: %w", err)
	}
	deviceID := trimToMaxLen(strings.TrimSpace(in.DeviceID), maxVoiceDeviceIDLen)
	if deviceID == "" {
		return store.VoicePlaybackAttempt{}, errors.New("voice continuity store: device_id is required")
	}

	t, err := s.begin(ctx, false)
	if err != nil {
		return store.VoicePlaybackAttempt{}, err
	}
	defer t.rollback()

	if err := s.VerifyLeaseInTx(ctx, t.tx, in.OwnerUserID, deviceID, in.LeaseGeneration); err != nil {
		return store.VoicePlaybackAttempt{}, err
	}

	now := voiceNowUTC()
	create := t.client.VoicePlaybackAttempt.Create().
		SetOwnerUserID(ownerUUID).
		SetItemKind(voiceplaybackattempt.ItemKind(itemKind)).
		SetItemID(itemUUID).
		SetLeaseGeneration(in.LeaseGeneration).
		SetDeviceID(deviceID).
		SetState(voiceplaybackattempt.StateStarted).
		SetStartedAt(now)
	if replyUUID != nil {
		create = create.SetReplyID(*replyUUID)
	}
	if msgUUID != nil {
		create = create.SetMessageID(*msgUUID)
	}
	row, err := create.Save(ctx)
	if err != nil {
		return store.VoicePlaybackAttempt{}, fmt.Errorf("voice continuity store: start playback attempt: %w", err)
	}
	if err := t.commit(); err != nil {
		return store.VoicePlaybackAttempt{}, fmt.Errorf("voice continuity store: start playback attempt commit: %w", err)
	}
	return entToVoicePlaybackAttempt(row), nil
}

// FinishPlaybackAttempt transitions a "started" attempt to completed,
// interrupted, or abandoned.
func (s *VoiceContinuityStore) FinishPlaybackAttempt(
	ctx context.Context,
	ownerUserID, attemptID string,
	state store.VoicePlaybackAttemptState,
) (bool, error) {
	ownerUUID, err := uuid.Parse(ownerUserID)
	if err != nil {
		return false, fmt.Errorf("voice continuity store: invalid owner_user_id: %w", err)
	}
	attUUID, err := uuid.Parse(attemptID)
	if err != nil {
		return false, fmt.Errorf("voice continuity store: invalid attempt_id: %w", err)
	}
	switch state {
	case store.VoicePlaybackAttemptCompleted, store.VoicePlaybackAttemptInterrupted, store.VoicePlaybackAttemptAbandoned:
	default:
		return false, fmt.Errorf("voice continuity store: invalid finish attempt state %q", state)
	}
	now := voiceNowUTC()
	n, err := s.client.VoicePlaybackAttempt.Update().
		Where(
			voiceplaybackattempt.ID(attUUID),
			voiceplaybackattempt.OwnerUserID(ownerUUID),
			voiceplaybackattempt.StateEQ(voiceplaybackattempt.StateStarted),
		).
		SetState(voiceplaybackattempt.State(state)).
		SetEndedAt(now).
		Save(ctx)
	if err != nil {
		return false, fmt.Errorf("voice continuity store: finish playback attempt: %w", err)
	}
	return n == 1, nil
}

// AbandonStalePlaybackAttempts marks "started" attempts for ownerUserID with
// lease_generation < beforeGeneration (or all started attempts when
// beforeGeneration <= 0) as "abandoned".
func (s *VoiceContinuityStore) AbandonStalePlaybackAttempts(ctx context.Context, ownerUserID string, beforeGeneration int64) (int, error) {
	ownerUUID, err := uuid.Parse(ownerUserID)
	if err != nil {
		return 0, fmt.Errorf("voice continuity store: invalid owner_user_id: %w", err)
	}
	now := voiceNowUTC()
	upd := s.client.VoicePlaybackAttempt.Update().
		Where(
			voiceplaybackattempt.OwnerUserID(ownerUUID),
			voiceplaybackattempt.StateEQ(voiceplaybackattempt.StateStarted),
		)
	if beforeGeneration > 0 {
		upd = upd.Where(voiceplaybackattempt.LeaseGenerationLT(beforeGeneration))
	}
	n, err := upd.
		SetState(voiceplaybackattempt.StateAbandoned).
		SetEndedAt(now).
		Save(ctx)
	if err != nil {
		return 0, fmt.Errorf("voice continuity store: abandon stale playback attempts: %w", err)
	}
	return n, nil
}

// ListReplayOfferedItemIDs returns distinct item IDs of itemKind owned by
// ownerUserID that have an interrupted or abandoned attempt and no completed
// attempt, bounded by store.DefaultMaxDelegatePendingReplies at the SQL layer.
func (s *VoiceContinuityStore) ListReplayOfferedItemIDs(ctx context.Context, ownerUserID string, itemKind store.VoicePlaybackItemKind) ([]string, error) {
	ownerUUID, err := uuid.Parse(ownerUserID)
	if err != nil {
		return nil, fmt.Errorf("voice continuity store: invalid owner_user_id: %w", err)
	}
	if itemKind == "" {
		itemKind = store.VoicePlaybackItemReply
	}
	switch itemKind {
	case store.VoicePlaybackItemReply,
		store.VoicePlaybackItemProactiveUpdate,
		store.VoicePlaybackItemProactiveDigest,
		store.VoicePlaybackItemProactiveCatchupRecap:
	default:
		return nil, fmt.Errorf("voice continuity store: invalid item_kind %q", itemKind)
	}
	q := fmt.Sprintf(`SELECT DISTINCT a.item_id
FROM voice_playback_attempts a
WHERE a.owner_user_id = %s
  AND a.item_kind = %s
  AND a.state IN ('interrupted', 'abandoned')
  AND NOT EXISTS (
    SELECT 1 FROM voice_playback_attempts c
    WHERE c.owner_user_id = a.owner_user_id
      AND c.item_kind = a.item_kind
      AND c.item_id = a.item_id
      AND c.state = 'completed'
  )
ORDER BY a.item_id
LIMIT %s`,
		s.ph(1), s.ph(2), s.ph(3),
	)
	t, err := s.begin(ctx, true)
	if err != nil {
		return nil, err
	}
	defer t.rollback()

	rows, err := t.tx.QueryContext(ctx, q, ownerUUID, string(itemKind), store.DefaultMaxDelegatePendingReplies)
	if err != nil {
		return nil, fmt.Errorf("voice continuity store: list replay offered items: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []string
	for rows.Next() {
		var itemID uuid.UUID
		if err := rows.Scan(&itemID); err != nil {
			return nil, fmt.Errorf("voice continuity store: scan replay offered item: %w", err)
		}
		out = append(out, itemID.String())
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("voice continuity store: iterate replay offered items: %w", err)
	}
	if err := t.commit(); err != nil {
		return nil, fmt.Errorf("voice continuity store: list replay offered items commit: %w", err)
	}
	return out, nil
}

// ListReplayOfferedReplyIDs returns distinct reply IDs owned by ownerUserID
// that have an interrupted or abandoned attempt and no completed attempt.
func (s *VoiceContinuityStore) ListReplayOfferedReplyIDs(ctx context.Context, ownerUserID string) ([]string, error) {
	return s.ListReplayOfferedItemIDs(ctx, ownerUserID, store.VoicePlaybackItemReply)
}

// PruneVoiceContinuity enforces §3.3 retention rules:
//   - Prunes expired voice_continuations (expires_at < now - 1h) ONLY when no
//     unresolved (committed/dispatching) voice_send_intents reference them.
//   - Prunes terminal & unconfirmed voice_send_intents older than settledRetention
//     (never prunes committed/dispatching rows).
//   - Prunes voice_playback_attempts older than settledRetention.
//   - Retains voice_playback_leases so generation stays strictly monotonic.
func (s *VoiceContinuityStore) PruneVoiceContinuity(
	ctx context.Context,
	now time.Time,
	settledRetention time.Duration,
) (store.VoiceContinuityPruneCounts, error) {
	if now.IsZero() {
		now = voiceNowUTC()
	} else {
		now = now.UTC().Truncate(time.Microsecond)
	}
	if settledRetention <= 0 {
		settledRetention = store.DefaultDelegateSettledReplyRetention
	}
	settledCutoff := now.Add(-settledRetention)
	contCutoff := now.Add(-continuationPruneGrace)

	t, err := s.begin(ctx, false)
	if err != nil {
		return store.VoiceContinuityPruneCounts{}, err
	}
	defer t.rollback()

	var counts store.VoiceContinuityPruneCounts

	// 1. Prune settled/unconfirmed intents older than settledRetention.
	intentDel, err := t.client.VoiceSendIntent.Delete().
		Where(
			voicesendintent.StageIn(
				voicesendintent.StageAccepted,
				voicesendintent.StageFailed,
				voicesendintent.StageDenied,
				voicesendintent.StageUnconfirmed,
			),
			voicesendintent.UpdatedAtLT(settledCutoff),
		).
		Exec(ctx)
	if err != nil {
		return store.VoiceContinuityPruneCounts{}, fmt.Errorf("voice continuity store: prune send intents: %w", err)
	}
	counts.SendIntents = intentDel

	// 2. Prune playback attempts older than settledRetention.
	attDel, err := t.client.VoicePlaybackAttempt.Delete().
		Where(voiceplaybackattempt.StartedAtLT(settledCutoff)).
		Exec(ctx)
	if err != nil {
		return store.VoiceContinuityPruneCounts{}, fmt.Errorf("voice continuity store: prune playback attempts: %w", err)
	}
	counts.PlaybackAttempts = attDel

	// 3. Prune expired continuations only when no unresolved intent references them.
	qCont := fmt.Sprintf(`DELETE FROM voice_continuations
WHERE expires_at < %s
  AND NOT EXISTS (
    SELECT 1 FROM voice_send_intents
    WHERE voice_send_intents.continuation_id = voice_continuations.id
      AND voice_send_intents.stage IN ('committed', 'dispatching')
  )`, s.ph(1))
	res, err := t.tx.ExecContext(ctx, qCont, contCutoff)
	if err != nil {
		return store.VoiceContinuityPruneCounts{}, fmt.Errorf("voice continuity store: prune continuations: %w", err)
	}
	if n, nErr := res.RowsAffected(); nErr == nil {
		counts.Continuations = int(n)
	}

	if err := t.commit(); err != nil {
		return store.VoiceContinuityPruneCounts{}, fmt.Errorf("voice continuity store: prune commit: %w", err)
	}
	return counts, nil
}

// ClearOwnerVoiceContinuity removes active continuations and expires any active
// playback lease for ownerUserID (preserving lease generation) on owner
// suspension or revocation.
func (s *VoiceContinuityStore) ClearOwnerVoiceContinuity(ctx context.Context, ownerUserID string) error {
	ownerUUID, err := uuid.Parse(ownerUserID)
	if err != nil {
		return fmt.Errorf("voice continuity store: invalid owner_user_id: %w", err)
	}
	now := voiceNowUTC()
	t, err := s.begin(ctx, false)
	if err != nil {
		return err
	}
	defer t.rollback()

	if _, err := t.client.VoiceContinuation.Delete().
		Where(voicecontinuation.OwnerUserID(ownerUUID)).
		Exec(ctx); err != nil {
		return fmt.Errorf("voice continuity store: clear owner continuations: %w", err)
	}
	q := fmt.Sprintf(`UPDATE voice_playback_leases SET expires_at_ms = 0, expires_at = %s WHERE owner_user_id = %s`, s.ph(1), s.ph(2))
	if _, err := t.tx.ExecContext(ctx, q, now, ownerUUID); err != nil {
		return fmt.Errorf("voice continuity store: expire owner playback lease: %w", err)
	}
	if err := t.commit(); err != nil {
		return fmt.Errorf("voice continuity store: clear owner continuity commit: %w", err)
	}
	return nil
}
