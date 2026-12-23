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
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"entgo.io/ent/dialect"
	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/entc"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/voicememoryentry"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/voicememorystate"
	"github.com/GoogleCloudPlatform/scion/pkg/observability/txdiag"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/voicememory"
)

const (
	voiceMemoryAuditTargetType = "voice_memory"

	voiceMemoryMutationCreate  = "voice.memory.create"
	voiceMemoryMutationReplace = "voice.memory.replace"
	voiceMemoryMutationUpdate  = "voice.memory.update"
	voiceMemoryMutationDelete  = "voice.memory.delete"
	voiceMemoryMutationClear   = "voice.memory.clear"
	voiceMemoryMutationPause   = "voice.memory.pause"
	voiceMemoryMutationResume  = "voice.memory.resume"
)

// VoiceMemoryStore is the Ent-backed voicememory.Store over
// voice_memory_entries and voice_memory_states. Every write runs inside a
// txdiag.BeginTx transaction that locks and increments voice_memory_states
// first, enforces per-owner invariants, and writes a content-free
// MutationAuditRecord in the same transaction.
type VoiceMemoryStore struct {
	client *ent.Client
}

var _ voicememory.Store = (*VoiceMemoryStore)(nil)

// NewVoiceMemoryStore constructs a VoiceMemoryStore backed by client.
func NewVoiceMemoryStore(client *ent.Client) *VoiceMemoryStore {
	return &VoiceMemoryStore{client: client}
}

// VoiceMemory returns the Voice Mode personal memory store sharing this
// composite store's client.
func (c *CompositeStore) VoiceMemory() *VoiceMemoryStore {
	return NewVoiceMemoryStore(c.client)
}

func (s *VoiceMemoryStore) isPG() bool {
	return s.client.Driver().Dialect() == dialect.Postgres
}

func (s *VoiceMemoryStore) ph(n int) string {
	if s.isPG() {
		return fmt.Sprintf("$%d", n)
	}
	return "?"
}

type voiceMemoryTx struct {
	tx     *sql.Tx
	client *ent.Client
	done   bool
}

func (t *voiceMemoryTx) commit() error {
	t.done = true
	return t.tx.Commit()
}

func (t *voiceMemoryTx) rollback() {
	if t.done {
		return
	}
	t.done = true
	_ = t.tx.Rollback()
}

func (s *VoiceMemoryStore) begin(ctx context.Context, readOnly bool) (*voiceMemoryTx, error) {
	drv, ok := entc.SQLDriver(s.client.Driver())
	if !ok || drv.DB() == nil {
		return nil, errors.New("voice memory store: not backed by a *sql.DB")
	}
	dialectName := drv.Dialect()
	var opts *sql.TxOptions
	if readOnly && dialectName == dialect.Postgres {
		opts = &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}
	}
	tx, err := txdiag.BeginTx(ctx, drv.DB(), opts)
	if err != nil {
		return nil, fmt.Errorf("voice memory store: begin transaction: %w", err)
	}
	return &voiceMemoryTx{tx: tx, client: newTxClient(dialectName, tx)}, nil
}

func truncateMicro(t time.Time) time.Time {
	if t.IsZero() {
		return time.Now().UTC().Truncate(time.Microsecond)
	}
	return t.UTC().Truncate(time.Microsecond)
}

func truncateMicroPtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	v := t.UTC().Truncate(time.Microsecond)
	return &v
}

// bumpStateLocked upserts and locks the owner's voice_memory_states row,
// atomically incrementing memory_version and returning the new version and
// current paused status.
func (s *VoiceMemoryStore) bumpStateLocked(ctx context.Context, t *voiceMemoryTx, ownerUID uuid.UUID, now time.Time) (int64, bool, *time.Time, error) {
	q := fmt.Sprintf(`INSERT INTO voice_memory_states
  (id, owner_user_id, memory_version, paused, paused_at, updated_at)
VALUES (%s, %s, 1, %s, NULL, %s)
ON CONFLICT (owner_user_id) DO UPDATE SET
  memory_version = voice_memory_states.memory_version + 1,
  updated_at = excluded.updated_at
RETURNING memory_version, paused, paused_at`, s.ph(1), s.ph(2), s.ph(3), s.ph(4))

	var (
		ver      int64
		paused   bool
		pausedAt sql.NullTime
	)
	if err := t.tx.QueryRowContext(ctx, q, uuid.New().String(), ownerUID.String(), false, now).Scan(&ver, &paused, &pausedAt); err != nil {
		return 0, false, nil, fmt.Errorf("voice memory store: bump state: %w", err)
	}
	var pausedAtPtr *time.Time
	if pausedAt.Valid {
		pt := pausedAt.Time.UTC().Truncate(time.Microsecond)
		pausedAtPtr = &pt
	}
	return ver, paused, pausedAtPtr, nil
}

// setPausedStateLocked upserts and locks the owner's voice_memory_states row,
// atomically incrementing memory_version and updating paused/paused_at.
func (s *VoiceMemoryStore) setPausedStateLocked(ctx context.Context, t *voiceMemoryTx, ownerUID uuid.UUID, paused bool, pausedAt *time.Time, now time.Time) (int64, error) {
	q := fmt.Sprintf(`INSERT INTO voice_memory_states
  (id, owner_user_id, memory_version, paused, paused_at, updated_at)
VALUES (%s, %s, 1, %s, %s, %s)
ON CONFLICT (owner_user_id) DO UPDATE SET
  memory_version = voice_memory_states.memory_version + 1,
  paused = excluded.paused,
  paused_at = excluded.paused_at,
  updated_at = excluded.updated_at
RETURNING memory_version`, s.ph(1), s.ph(2), s.ph(3), s.ph(4), s.ph(5))

	var pausedAtArg any
	if pausedAt != nil {
		pausedAtArg = *pausedAt
	}
	var ver int64
	if err := t.tx.QueryRowContext(ctx, q, uuid.New().String(), ownerUID.String(), paused, pausedAtArg, now).Scan(&ver); err != nil {
		return 0, fmt.Errorf("voice memory store: set paused state: %w", err)
	}
	return ver, nil
}

func entVoiceMemoryEntryToDomain(row *ent.VoiceMemoryEntry) voicememory.Entry {
	e := voicememory.Entry{
		ID:              row.ID.String(),
		OwnerUserID:     row.OwnerUserID.String(),
		ScopeKey:        row.ScopeKey,
		Kind:            voicememory.Kind(row.Kind),
		NormalizedKey:   row.NormalizedKey,
		DisplayText:     row.DisplayText,
		NormalizedValue: row.NormalizedValue,
		RefKind:         voicememory.RefKind(row.RefKind),
		SourceKind:      voicememory.SourceKind(row.SourceKind),
		Pinned:          row.Pinned,
		Revision:        row.Revision,
		CreatedAt:       row.CreatedAt.UTC().Truncate(time.Microsecond),
		UpdatedAt:       row.UpdatedAt.UTC().Truncate(time.Microsecond),
	}
	if row.ProjectID != nil {
		e.ProjectID = row.ProjectID.String()
	}
	if row.RefID != nil {
		e.RefID = row.RefID.String()
	}
	if row.ExpiresAt != nil {
		t := row.ExpiresAt.UTC().Truncate(time.Microsecond)
		e.ExpiresAt = &t
	}
	return e
}

func queryLiveEntries(ctx context.Context, client *ent.Client, ownerUID uuid.UUID, now time.Time) ([]voicememory.Entry, error) {
	rows, err := client.VoiceMemoryEntry.Query().
		Where(
			voicememoryentry.OwnerUserIDEQ(ownerUID),
			voicememoryentry.Or(
				voicememoryentry.ExpiresAtIsNil(),
				voicememoryentry.ExpiresAtGT(now),
			),
		).
		Order(
			ent.Desc(voicememoryentry.FieldPinned),
			ent.Desc(voicememoryentry.FieldUpdatedAt),
			ent.Asc(voicememoryentry.FieldID),
		).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("voice memory store: list entries: %w", err)
	}
	out := make([]voicememory.Entry, 0, len(rows))
	for _, row := range rows {
		out = append(out, entVoiceMemoryEntryToDomain(row))
	}
	return out, nil
}

// contentFreeEntrySummary serializes strictly metadata-only fields for audit
// logs. It NEVER includes display_text, normalized_key, or normalized_value.
type contentFreeEntrySummary struct {
	Scope         string `json:"scope"`
	Kind          string `json:"kind"`
	Revision      int64  `json:"revision"`
	MemoryVersion int64  `json:"memory_version"`
	Pinned        bool   `json:"pinned"`
	HasExpiry     bool   `json:"has_expiry"`
	RefKind       string `json:"ref_kind"`
	SourceKind    string `json:"source_kind"`
}

func marshalEntrySummary(e voicememory.Entry, memVer int64) (string, error) {
	b, err := json.Marshal(contentFreeEntrySummary{
		Scope:         e.Scope(),
		Kind:          string(e.Kind),
		Revision:      e.Revision,
		MemoryVersion: memVer,
		Pinned:        e.Pinned,
		HasExpiry:     e.ExpiresAt != nil,
		RefKind:       string(e.RefKind),
		SourceKind:    string(e.SourceKind),
	})
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func writeVoiceMemoryAudit(ctx context.Context, txClient *ent.Client, actor voicememory.AuditActor, mutationType, targetID, beforeSummary, afterSummary string, now time.Time) error {
	principalKind := actor.PrincipalKind
	principalID := actor.PrincipalID
	if principalKind == "" {
		principalKind = "user"
	}
	rec := &store.MutationAuditRecord{
		Timestamp:           now,
		MutationType:        mutationType,
		ActorPrincipalKind:  principalKind,
		ActorPrincipalID:    principalID,
		ActorCredentialID:   actor.CredentialID,
		ActorCredentialType: actor.CredentialType,
		TargetType:          voiceMemoryAuditTargetType,
		TargetID:            targetID,
		BeforeSummary:       beforeSummary,
		AfterSummary:        afterSummary,
		CorrelationID:       actor.CorrelationID,
		ExecutorKind:        actor.ExecutorKind,
		ExecutorID:          actor.ExecutorID,
	}
	if err := NewMutationAuditStore(txClient).CreateMutationAudit(ctx, rec); err != nil {
		return fmt.Errorf("voice memory store: create audit record: %w", err)
	}
	return nil
}

// GetVoiceMemoryVersion returns the owner's current memory_version and pause
// state. When no state row exists yet, it returns MemoryVersion 0, Paused false.
func (s *VoiceMemoryStore) GetVoiceMemoryVersion(ctx context.Context, ownerUserID string) (voicememory.State, error) {
	ownerUID, err := parseUUID(ownerUserID)
	if err != nil {
		return voicememory.State{}, fmt.Errorf("voice memory store: invalid owner_user_id: %w", err)
	}
	row, err := s.client.VoiceMemoryState.Query().
		Where(voicememorystate.OwnerUserIDEQ(ownerUID)).
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return voicememory.State{
				OwnerUserID:   ownerUID.String(),
				MemoryVersion: 0,
				Paused:        false,
			}, nil
		}
		return voicememory.State{}, fmt.Errorf("voice memory store: get state: %w", err)
	}
	st := voicememory.State{
		OwnerUserID:   row.OwnerUserID.String(),
		MemoryVersion: row.MemoryVersion,
		Paused:        row.Paused,
		UpdatedAt:     row.UpdatedAt.UTC().Truncate(time.Microsecond),
	}
	if row.PausedAt != nil {
		pt := row.PausedAt.UTC().Truncate(time.Microsecond)
		st.PausedAt = &pt
	}
	return st, nil
}

// ListVoiceMemory returns a consistent snapshot of the owner's state and
// non-expired entries.
func (s *VoiceMemoryStore) ListVoiceMemory(ctx context.Context, ownerUserID string, now time.Time) (voicememory.ListResult, error) {
	ownerUID, err := parseUUID(ownerUserID)
	if err != nil {
		return voicememory.ListResult{}, fmt.Errorf("voice memory store: invalid owner_user_id: %w", err)
	}
	now = truncateMicro(now)

	t, err := s.begin(ctx, true)
	if err != nil {
		return voicememory.ListResult{}, err
	}
	defer t.rollback()

	st := voicememory.State{
		OwnerUserID:   ownerUID.String(),
		MemoryVersion: 0,
		Paused:        false,
	}
	row, err := t.client.VoiceMemoryState.Query().
		Where(voicememorystate.OwnerUserIDEQ(ownerUID)).
		Only(ctx)
	if err != nil && !ent.IsNotFound(err) {
		return voicememory.ListResult{}, fmt.Errorf("voice memory store: get state: %w", err)
	}
	if row != nil {
		st.MemoryVersion = row.MemoryVersion
		st.Paused = row.Paused
		st.UpdatedAt = row.UpdatedAt.UTC().Truncate(time.Microsecond)
		if row.PausedAt != nil {
			pt := row.PausedAt.UTC().Truncate(time.Microsecond)
			st.PausedAt = &pt
		}
	}

	entries, err := queryLiveEntries(ctx, t.client, ownerUID, now)
	if err != nil {
		return voicememory.ListResult{}, err
	}
	if err := t.commit(); err != nil {
		return voicememory.ListResult{}, fmt.Errorf("voice memory store: list commit: %w", err)
	}
	return voicememory.ListResult{
		State:   st,
		Entries: entries,
	}, nil
}

// CreateVoiceMemoryEntry atomically verifies !paused, purges expired entries,
// optionally replaces an existing entry by (replace_entry_id, replace_revision),
// enforces MaxSavedEntries and owner-scoped uniqueness, inserts the new entry
// with revision=1, writes a content-free audit record, and increments
// memory_version.
func (s *VoiceMemoryStore) CreateVoiceMemoryEntry(ctx context.Context, in voicememory.CreateInput, now time.Time) (voicememory.MutationResult, error) {
	ownerUID, err := parseUUID(in.OwnerUserID)
	if err != nil {
		return voicememory.MutationResult{}, fmt.Errorf("voice memory store: invalid owner_user_id: %w", err)
	}
	var projectUID *uuid.UUID
	scopeKey := ""
	if in.ProjectID != "" {
		pid, err := parseUUID(in.ProjectID)
		if err != nil {
			return voicememory.MutationResult{}, fmt.Errorf("voice memory store: invalid project_id: %w", err)
		}
		projectUID = &pid
		scopeKey = pid.String()
	}
	refKind := in.RefKind
	if refKind == "" {
		refKind = voicememory.RefKindNone
	}
	var refUID *uuid.UUID
	if refKind != voicememory.RefKindNone && in.RefID != "" {
		rid, err := parseUUID(in.RefID)
		if err != nil {
			return voicememory.MutationResult{}, fmt.Errorf("voice memory store: invalid ref_id: %w", err)
		}
		refUID = &rid
	}
	var replaceUID uuid.UUID
	if in.ReplaceEntryID != "" {
		if in.ReplaceRevision == nil {
			return voicememory.MutationResult{}, voicememory.ErrReplaceRevisionRequired
		}
		replaceUID, err = parseUUID(in.ReplaceEntryID)
		if err != nil {
			return voicememory.MutationResult{}, fmt.Errorf("voice memory store: invalid replace_entry_id: %w", err)
		}
	}

	now = truncateMicro(now)
	expiresAt := truncateMicroPtr(in.ExpiresAt)

	t, err := s.begin(ctx, false)
	if err != nil {
		return voicememory.MutationResult{}, err
	}
	defer t.rollback()

	memVer, paused, _, err := s.bumpStateLocked(ctx, t, ownerUID, now)
	if err != nil {
		return voicememory.MutationResult{}, err
	}
	if paused {
		return voicememory.MutationResult{}, voicememory.ErrMemoryPaused
	}
	if in.ExpectedMemoryVersion != nil && (memVer-1) != *in.ExpectedMemoryVersion {
		return voicememory.MutationResult{}, voicememory.ErrProposalInvalidated
	}

	// Opportunistically purge expired rows for this owner so they never count
	// against the 20-entry cap or block key reuse.
	if _, err := t.client.VoiceMemoryEntry.Delete().
		Where(
			voicememoryentry.OwnerUserIDEQ(ownerUID),
			voicememoryentry.ExpiresAtNotNil(),
			voicememoryentry.ExpiresAtLTE(now),
		).
		Exec(ctx); err != nil {
		return voicememory.MutationResult{}, fmt.Errorf("voice memory store: purge expired: %w", err)
	}

	mutationType := voiceMemoryMutationCreate
	beforeSummary := ""

	if in.ReplaceEntryID != "" {
		mutationType = voiceMemoryMutationReplace
		n, err := t.client.VoiceMemoryEntry.Delete().
			Where(
				voicememoryentry.IDEQ(replaceUID),
				voicememoryentry.OwnerUserIDEQ(ownerUID),
				voicememoryentry.RevisionEQ(*in.ReplaceRevision),
			).
			Exec(ctx)
		if err != nil {
			return voicememory.MutationResult{}, fmt.Errorf("voice memory store: conditional replace delete: %w", err)
		}
		if n == 0 {
			existingRow, qErr := t.client.VoiceMemoryEntry.Query().
				Where(
					voicememoryentry.IDEQ(replaceUID),
					voicememoryentry.OwnerUserIDEQ(ownerUID),
				).
				Only(ctx)
			if qErr != nil && !ent.IsNotFound(qErr) {
				return voicememory.MutationResult{}, fmt.Errorf("voice memory store: inspect replace target: %w", qErr)
			}
			candidates, cErr := queryLiveEntries(ctx, t.client, ownerUID, now)
			if cErr != nil {
				return voicememory.MutationResult{}, cErr
			}
			if existingRow != nil {
				cur := entVoiceMemoryEntryToDomain(existingRow)
				return voicememory.MutationResult{}, &voicememory.VersionConflictError{
					CurrentEntry: &cur,
					Candidates:   candidates,
				}
			}
			return voicememory.MutationResult{}, &voicememory.ReplaceTargetNotFoundError{
				Candidates: candidates,
			}
		}
		bs, err := json.Marshal(struct {
			ReplacedEntryID  string `json:"replaced_entry_id"`
			ReplacedRevision int64  `json:"replaced_revision"`
		}{
			ReplacedEntryID:  replaceUID.String(),
			ReplacedRevision: *in.ReplaceRevision,
		})
		if err != nil {
			return voicememory.MutationResult{}, err
		}
		beforeSummary = string(bs)
	}

	// Enforce 20-entry cap on remaining non-expired entries.
	count, err := t.client.VoiceMemoryEntry.Query().
		Where(voicememoryentry.OwnerUserIDEQ(ownerUID)).
		Count(ctx)
	if err != nil {
		return voicememory.MutationResult{}, fmt.Errorf("voice memory store: count entries: %w", err)
	}
	if count >= voicememory.MaxSavedEntries {
		candidates, cErr := queryLiveEntries(ctx, t.client, ownerUID, now)
		if cErr != nil {
			return voicememory.MutationResult{}, cErr
		}
		return voicememory.MutationResult{}, &voicememory.MemoryLimitReachedError{
			Limit:      voicememory.MaxSavedEntries,
			Candidates: candidates,
		}
	}

	// Check unique key (owner_user_id, scope_key, kind, normalized_key).
	dup, err := t.client.VoiceMemoryEntry.Query().
		Where(
			voicememoryentry.OwnerUserIDEQ(ownerUID),
			voicememoryentry.ScopeKeyEQ(scopeKey),
			voicememoryentry.KindEQ(voicememoryentry.Kind(in.Kind)),
			voicememoryentry.NormalizedKeyEQ(in.NormalizedKey),
		).
		Only(ctx)
	if err != nil && !ent.IsNotFound(err) {
		return voicememory.MutationResult{}, fmt.Errorf("voice memory store: check duplicate key: %w", err)
	}
	if dup != nil {
		return voicememory.MutationResult{}, &voicememory.AlreadyExistsError{
			Existing: entVoiceMemoryEntryToDomain(dup),
		}
	}

	builder := t.client.VoiceMemoryEntry.Create().
		SetOwnerUserID(ownerUID).
		SetScopeKey(scopeKey).
		SetKind(voicememoryentry.Kind(in.Kind)).
		SetNormalizedKey(in.NormalizedKey).
		SetDisplayText(in.DisplayText).
		SetNormalizedValue(in.NormalizedValue).
		SetRefKind(voicememoryentry.RefKind(refKind)).
		SetSourceKind(voicememoryentry.SourceKind(in.SourceKind)).
		SetPinned(in.Pinned).
		SetRevision(1).
		SetCreatedAt(now).
		SetUpdatedAt(now)
	if projectUID != nil {
		builder.SetProjectID(*projectUID)
	}
	if refUID != nil {
		builder.SetRefID(*refUID)
	}
	if expiresAt != nil {
		builder.SetExpiresAt(*expiresAt)
	}

	created, err := builder.Save(ctx)
	if err != nil {
		if ent.IsConstraintError(err) {
			return voicememory.MutationResult{}, voicememory.ErrAlreadyExists
		}
		return voicememory.MutationResult{}, fmt.Errorf("voice memory store: create entry: %w", err)
	}

	entry := entVoiceMemoryEntryToDomain(created)
	afterSummary, err := marshalEntrySummary(entry, memVer)
	if err != nil {
		return voicememory.MutationResult{}, err
	}
	if err := writeVoiceMemoryAudit(ctx, t.client, in.Actor, mutationType, entry.ID, beforeSummary, afterSummary, now); err != nil {
		return voicememory.MutationResult{}, err
	}

	if err := t.commit(); err != nil {
		return voicememory.MutationResult{}, fmt.Errorf("voice memory store: create commit: %w", err)
	}
	return voicememory.MutationResult{
		Entry:         entry,
		MemoryVersion: memVer,
	}, nil
}

// UpdateVoiceMemoryEntry performs an optimistic-concurrency conditional update
// on expected_revision, incrementing revision and memory_version, and writes a
// content-free MutationAuditRecord in the same transaction.
func (s *VoiceMemoryStore) UpdateVoiceMemoryEntry(ctx context.Context, in voicememory.UpdateInput, now time.Time) (voicememory.MutationResult, error) {
	ownerUID, err := parseUUID(in.OwnerUserID)
	if err != nil {
		return voicememory.MutationResult{}, fmt.Errorf("voice memory store: invalid owner_user_id: %w", err)
	}
	entryUID, err := parseUUID(in.ID)
	if err != nil {
		return voicememory.MutationResult{}, fmt.Errorf("voice memory store: invalid entry id: %w", err)
	}
	now = truncateMicro(now)

	t, err := s.begin(ctx, false)
	if err != nil {
		return voicememory.MutationResult{}, err
	}
	defer t.rollback()

	memVer, _, _, err := s.bumpStateLocked(ctx, t, ownerUID, now)
	if err != nil {
		return voicememory.MutationResult{}, err
	}

	currentRow, err := t.client.VoiceMemoryEntry.Query().
		Where(
			voicememoryentry.IDEQ(entryUID),
			voicememoryentry.OwnerUserIDEQ(ownerUID),
			voicememoryentry.Or(
				voicememoryentry.ExpiresAtIsNil(),
				voicememoryentry.ExpiresAtGT(now),
			),
		).
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return voicememory.MutationResult{}, voicememory.ErrNotFound
		}
		return voicememory.MutationResult{}, fmt.Errorf("voice memory store: load entry for update: %w", err)
	}

	current := entVoiceMemoryEntryToDomain(currentRow)
	if current.Revision != in.ExpectedRevision {
		return voicememory.MutationResult{}, &voicememory.VersionConflictError{
			CurrentEntry: &current,
		}
	}

	beforeSummary, err := marshalEntrySummary(current, memVer-1)
	if err != nil {
		return voicememory.MutationResult{}, err
	}

	newKey := current.NormalizedKey
	if in.HasKey {
		newKey = in.NormalizedKey
	}
	newScopeKey := current.ScopeKey
	var newProjectUID *uuid.UUID
	if currentRow.ProjectID != nil {
		pid := *currentRow.ProjectID
		newProjectUID = &pid
	}
	if in.HasScope {
		if in.ProjectID == "" {
			newScopeKey = ""
			newProjectUID = nil
		} else {
			pid, err := parseUUID(in.ProjectID)
			if err != nil {
				return voicememory.MutationResult{}, fmt.Errorf("voice memory store: invalid project_id: %w", err)
			}
			newScopeKey = pid.String()
			newProjectUID = &pid
		}
	}

	// Check for duplicate key against any other live entry for this owner.
	if newKey != current.NormalizedKey || newScopeKey != current.ScopeKey {
		// Purge expired rows for this owner first so an expired row never blocks
		// renaming into that key.
		if _, err := t.client.VoiceMemoryEntry.Delete().
			Where(
				voicememoryentry.OwnerUserIDEQ(ownerUID),
				voicememoryentry.ExpiresAtNotNil(),
				voicememoryentry.ExpiresAtLTE(now),
			).
			Exec(ctx); err != nil {
			return voicememory.MutationResult{}, fmt.Errorf("voice memory store: purge expired on update: %w", err)
		}
		dup, err := t.client.VoiceMemoryEntry.Query().
			Where(
				voicememoryentry.IDNEQ(entryUID),
				voicememoryentry.OwnerUserIDEQ(ownerUID),
				voicememoryentry.ScopeKeyEQ(newScopeKey),
				voicememoryentry.KindEQ(currentRow.Kind),
				voicememoryentry.NormalizedKeyEQ(newKey),
			).
			Only(ctx)
		if err != nil && !ent.IsNotFound(err) {
			return voicememory.MutationResult{}, fmt.Errorf("voice memory store: check duplicate on update: %w", err)
		}
		if dup != nil {
			return voicememory.MutationResult{}, &voicememory.AlreadyExistsError{
				Existing: entVoiceMemoryEntryToDomain(dup),
			}
		}
	}

	upd := t.client.VoiceMemoryEntry.Update().
		Where(
			voicememoryentry.IDEQ(entryUID),
			voicememoryentry.OwnerUserIDEQ(ownerUID),
			voicememoryentry.RevisionEQ(in.ExpectedRevision),
		).
		SetRevision(in.ExpectedRevision + 1).
		SetUpdatedAt(now)

	if in.HasKey {
		upd.SetNormalizedKey(in.NormalizedKey)
	}
	if in.HasValue {
		upd.SetNormalizedValue(in.NormalizedValue)
	}
	if in.HasDisplayText {
		upd.SetDisplayText(in.DisplayText)
	}
	if in.HasScope {
		upd.SetScopeKey(newScopeKey)
		if newProjectUID == nil {
			upd.ClearProjectID()
		} else {
			upd.SetProjectID(*newProjectUID)
		}
	}
	if in.HasRef {
		rk := in.RefKind
		if rk == "" {
			rk = voicememory.RefKindNone
		}
		upd.SetRefKind(voicememoryentry.RefKind(rk))
		if rk == voicememory.RefKindNone || in.RefID == "" {
			upd.ClearRefID()
		} else {
			rid, err := parseUUID(in.RefID)
			if err != nil {
				return voicememory.MutationResult{}, fmt.Errorf("voice memory store: invalid ref_id: %w", err)
			}
			upd.SetRefID(rid)
		}
	}
	if in.HasPinned {
		upd.SetPinned(in.Pinned)
	}
	if in.HasExpiresAt {
		if in.ExpiresAt == nil {
			upd.ClearExpiresAt()
		} else {
			upd.SetExpiresAt(*truncateMicroPtr(in.ExpiresAt))
		}
	}

	n, err := upd.Save(ctx)
	if err != nil {
		if ent.IsConstraintError(err) {
			return voicememory.MutationResult{}, voicememory.ErrAlreadyExists
		}
		return voicememory.MutationResult{}, fmt.Errorf("voice memory store: update entry: %w", err)
	}
	if n == 0 {
		latestRow, qErr := t.client.VoiceMemoryEntry.Query().
			Where(
				voicememoryentry.IDEQ(entryUID),
				voicememoryentry.OwnerUserIDEQ(ownerUID),
			).
			Only(ctx)
		if qErr != nil {
			if ent.IsNotFound(qErr) {
				return voicememory.MutationResult{}, voicememory.ErrNotFound
			}
			return voicememory.MutationResult{}, fmt.Errorf("voice memory store: reload after update conflict: %w", qErr)
		}
		cur := entVoiceMemoryEntryToDomain(latestRow)
		return voicememory.MutationResult{}, &voicememory.VersionConflictError{
			CurrentEntry: &cur,
		}
	}

	updatedRow, err := t.client.VoiceMemoryEntry.Get(ctx, entryUID)
	if err != nil {
		return voicememory.MutationResult{}, fmt.Errorf("voice memory store: fetch updated entry: %w", err)
	}
	updated := entVoiceMemoryEntryToDomain(updatedRow)
	afterSummary, err := marshalEntrySummary(updated, memVer)
	if err != nil {
		return voicememory.MutationResult{}, err
	}
	if err := writeVoiceMemoryAudit(ctx, t.client, in.Actor, voiceMemoryMutationUpdate, updated.ID, beforeSummary, afterSummary, now); err != nil {
		return voicememory.MutationResult{}, err
	}

	if err := t.commit(); err != nil {
		return voicememory.MutationResult{}, fmt.Errorf("voice memory store: update commit: %w", err)
	}
	return voicememory.MutationResult{
		Entry:         updated,
		MemoryVersion: memVer,
	}, nil
}

// DeleteVoiceMemoryEntry removes a single entry owned by ownerUserID,
// increments memory_version, and records a content-free audit record.
func (s *VoiceMemoryStore) DeleteVoiceMemoryEntry(ctx context.Context, ownerUserID, entryID string, actor voicememory.AuditActor, now time.Time) (voicememory.DeleteResult, error) {
	ownerUID, err := parseUUID(ownerUserID)
	if err != nil {
		return voicememory.DeleteResult{}, fmt.Errorf("voice memory store: invalid owner_user_id: %w", err)
	}
	entryUID, err := parseUUID(entryID)
	if err != nil {
		return voicememory.DeleteResult{}, fmt.Errorf("voice memory store: invalid entry id: %w", err)
	}
	now = truncateMicro(now)

	t, err := s.begin(ctx, false)
	if err != nil {
		return voicememory.DeleteResult{}, err
	}
	defer t.rollback()

	memVer, _, _, err := s.bumpStateLocked(ctx, t, ownerUID, now)
	if err != nil {
		return voicememory.DeleteResult{}, err
	}

	existingRow, err := t.client.VoiceMemoryEntry.Query().
		Where(
			voicememoryentry.IDEQ(entryUID),
			voicememoryentry.OwnerUserIDEQ(ownerUID),
		).
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return voicememory.DeleteResult{}, voicememory.ErrNotFound
		}
		return voicememory.DeleteResult{}, fmt.Errorf("voice memory store: load entry for delete: %w", err)
	}

	n, err := t.client.VoiceMemoryEntry.Delete().
		Where(
			voicememoryentry.IDEQ(entryUID),
			voicememoryentry.OwnerUserIDEQ(ownerUID),
		).
		Exec(ctx)
	if err != nil {
		return voicememory.DeleteResult{}, fmt.Errorf("voice memory store: delete entry: %w", err)
	}
	if n == 0 {
		return voicememory.DeleteResult{}, voicememory.ErrNotFound
	}

	beforeSummary, err := marshalEntrySummary(entVoiceMemoryEntryToDomain(existingRow), memVer-1)
	if err != nil {
		return voicememory.DeleteResult{}, err
	}
	afterBytes, err := json.Marshal(struct {
		MemoryVersion int64 `json:"memory_version"`
	}{MemoryVersion: memVer})
	if err != nil {
		return voicememory.DeleteResult{}, err
	}
	if err := writeVoiceMemoryAudit(ctx, t.client, actor, voiceMemoryMutationDelete, entryUID.String(), beforeSummary, string(afterBytes), now); err != nil {
		return voicememory.DeleteResult{}, err
	}

	if err := t.commit(); err != nil {
		return voicememory.DeleteResult{}, fmt.Errorf("voice memory store: delete commit: %w", err)
	}
	return voicememory.DeleteResult{
		DeletedID:     entryUID.String(),
		MemoryVersion: memVer,
	}, nil
}

// ClearVoiceMemory removes all saved memory entries for ownerUserID,
// increments memory_version, and records a content-free audit record with the
// deleted count only.
func (s *VoiceMemoryStore) ClearVoiceMemory(ctx context.Context, ownerUserID string, actor voicememory.AuditActor, now time.Time) (voicememory.ClearResult, error) {
	ownerUID, err := parseUUID(ownerUserID)
	if err != nil {
		return voicememory.ClearResult{}, fmt.Errorf("voice memory store: invalid owner_user_id: %w", err)
	}
	now = truncateMicro(now)

	t, err := s.begin(ctx, false)
	if err != nil {
		return voicememory.ClearResult{}, err
	}
	defer t.rollback()

	memVer, _, _, err := s.bumpStateLocked(ctx, t, ownerUID, now)
	if err != nil {
		return voicememory.ClearResult{}, err
	}

	deleted, err := t.client.VoiceMemoryEntry.Delete().
		Where(voicememoryentry.OwnerUserIDEQ(ownerUID)).
		Exec(ctx)
	if err != nil {
		return voicememory.ClearResult{}, fmt.Errorf("voice memory store: clear entries: %w", err)
	}

	afterBytes, err := json.Marshal(struct {
		DeletedCount  int   `json:"deleted_count"`
		MemoryVersion int64 `json:"memory_version"`
	}{
		DeletedCount:  deleted,
		MemoryVersion: memVer,
	})
	if err != nil {
		return voicememory.ClearResult{}, err
	}
	if err := writeVoiceMemoryAudit(ctx, t.client, actor, voiceMemoryMutationClear, ownerUID.String(), "", string(afterBytes), now); err != nil {
		return voicememory.ClearResult{}, err
	}

	if err := t.commit(); err != nil {
		return voicememory.ClearResult{}, fmt.Errorf("voice memory store: clear commit: %w", err)
	}
	return voicememory.ClearResult{
		DeletedCount:  deleted,
		MemoryVersion: memVer,
	}, nil
}

// SetVoiceMemoryPaused toggles the owner's paused state, increments
// memory_version, and writes a content-free audit record.
func (s *VoiceMemoryStore) SetVoiceMemoryPaused(ctx context.Context, ownerUserID string, paused bool, actor voicememory.AuditActor, now time.Time) (voicememory.PauseResult, error) {
	ownerUID, err := parseUUID(ownerUserID)
	if err != nil {
		return voicememory.PauseResult{}, fmt.Errorf("voice memory store: invalid owner_user_id: %w", err)
	}
	now = truncateMicro(now)
	var pausedAt *time.Time
	if paused {
		pt := now
		pausedAt = &pt
	}

	t, err := s.begin(ctx, false)
	if err != nil {
		return voicememory.PauseResult{}, err
	}
	defer t.rollback()

	memVer, err := s.setPausedStateLocked(ctx, t, ownerUID, paused, pausedAt, now)
	if err != nil {
		return voicememory.PauseResult{}, err
	}

	mutationType := voiceMemoryMutationResume
	if paused {
		mutationType = voiceMemoryMutationPause
	}
	afterBytes, err := json.Marshal(struct {
		Paused        bool  `json:"paused"`
		MemoryVersion int64 `json:"memory_version"`
	}{
		Paused:        paused,
		MemoryVersion: memVer,
	})
	if err != nil {
		return voicememory.PauseResult{}, err
	}
	if err := writeVoiceMemoryAudit(ctx, t.client, actor, mutationType, ownerUID.String(), "", string(afterBytes), now); err != nil {
		return voicememory.PauseResult{}, err
	}

	if err := t.commit(); err != nil {
		return voicememory.PauseResult{}, fmt.Errorf("voice memory store: set paused commit: %w", err)
	}
	return voicememory.PauseResult{
		Paused:        paused,
		PausedAt:      pausedAt,
		MemoryVersion: memVer,
	}, nil
}
