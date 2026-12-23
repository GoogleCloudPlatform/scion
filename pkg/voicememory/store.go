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

// Package voicememory defines the narrow domain types, error contracts, and
// Store interface for Voice Mode sparse long-term user memory
// (ptone/scion#12551). Keeping this leaf package free of pkg/hub and
// pkg/store/entadapter imports allows both pkg/store/entadapter and
// pkg/hub/voice to share one contract without import cycles.
package voicememory

import (
	"context"
	"errors"
	"fmt"
	"time"
)

const (
	// MaxSavedEntries is the hard per-owner cap on non-expired saved memory
	// entries.
	MaxSavedEntries = 20

	// DefaultStartupLimit is the default maximum number of entries hydrated
	// into a Voice Mode session at startup.
	DefaultStartupLimit = 5
)

// Kind classifies the type of a saved personal memory entry.
type Kind string

const (
	KindAlias      Kind = "alias"
	KindPreference Kind = "preference"
	KindFact       Kind = "fact"
)

// Valid reports whether k is a supported memory entry kind.
func (k Kind) Valid() bool {
	switch k {
	case KindAlias, KindPreference, KindFact:
		return true
	default:
		return false
	}
}

// RefKind classifies an optional Hub resource reference attached to an entry.
type RefKind string

const (
	RefKindNone    RefKind = "none"
	RefKindProject RefKind = "project"
	RefKindAgent   RefKind = "agent"
)

// Valid reports whether r is a supported reference kind.
func (r RefKind) Valid() bool {
	switch r {
	case RefKindNone, RefKindProject, RefKindAgent:
		return true
	default:
		return false
	}
}

// SourceKind records the server-derived provenance of a memory entry.
// Clients never supply SourceKind.
type SourceKind string

const (
	SourceKindVoiceConfirmed SourceKind = "voice_confirmed"
	SourceKindWebManual      SourceKind = "web_manual"
)

// Valid reports whether s is a supported provenance value.
func (s SourceKind) Valid() bool {
	switch s {
	case SourceKindVoiceConfirmed, SourceKindWebManual:
		return true
	default:
		return false
	}
}

// Entry is a persisted personal memory entry owned by a single human user.
type Entry struct {
	ID              string
	OwnerUserID     string
	ProjectID       string // empty when global scope
	ScopeKey        string // "" when global; ProjectID when project-scoped
	Kind            Kind
	NormalizedKey   string
	DisplayText     string
	NormalizedValue string
	RefKind         RefKind
	RefID           string // empty when RefKind == RefKindNone
	SourceKind      SourceKind
	Pinned          bool
	ExpiresAt       *time.Time
	Revision        int64
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

// Scope returns "project" when ProjectID is set, otherwise "global".
func (e Entry) Scope() string {
	if e.ProjectID != "" {
		return "project"
	}
	return "global"
}

// State captures per-owner monotonic memory_version and pause state.
type State struct {
	OwnerUserID   string
	MemoryVersion int64
	Paused        bool
	PausedAt      *time.Time
	UpdatedAt     time.Time
}

// ListResult returns a consistent snapshot of an owner's memory state and
// non-expired entries.
type ListResult struct {
	State   State
	Entries []Entry
}

// AuditActor carries the authenticated actor metadata persisted on the
// transactional MutationAuditRecord.
type AuditActor struct {
	PrincipalKind  string
	PrincipalID    string
	CredentialID   string
	CredentialType string
	CorrelationID  string
	ExecutorKind   string
	ExecutorID     string
}

// CreateInput holds the validated fields for CreateVoiceMemoryEntry.
type CreateInput struct {
	OwnerUserID           string
	ProjectID             string // empty for global scope
	Kind                  Kind
	NormalizedKey         string
	DisplayText           string
	NormalizedValue       string
	RefKind               RefKind
	RefID                 string
	SourceKind            SourceKind
	Pinned                bool
	ExpiresAt             *time.Time
	ReplaceEntryID        string
	ReplaceRevision       *int64
	ExpectedMemoryVersion *int64
	Actor                 AuditActor
}

// UpdateInput holds the validated patch fields for UpdateVoiceMemoryEntry.
type UpdateInput struct {
	ID               string
	OwnerUserID      string
	ExpectedRevision int64

	HasKey          bool
	NormalizedKey   string
	HasValue        bool
	NormalizedValue string
	HasDisplayText  bool
	DisplayText     string
	HasScope        bool
	ProjectID       string // empty for global scope
	HasRef          bool
	RefKind         RefKind
	RefID           string
	HasPinned       bool
	Pinned          bool
	HasExpiresAt    bool
	ExpiresAt       *time.Time

	Actor AuditActor
}

// MutationResult is returned by CreateVoiceMemoryEntry and UpdateVoiceMemoryEntry.
type MutationResult struct {
	Entry         Entry
	MemoryVersion int64
}

// DeleteResult is returned by DeleteVoiceMemoryEntry.
type DeleteResult struct {
	DeletedID     string
	MemoryVersion int64
}

// ClearResult is returned by ClearVoiceMemory.
type ClearResult struct {
	DeletedCount  int
	MemoryVersion int64
}

// PauseResult is returned by SetVoiceMemoryPaused.
type PauseResult struct {
	Paused        bool
	PausedAt      *time.Time
	MemoryVersion int64
}

// Sentinel errors returned by Store implementations.
var (
	ErrNotFound                = errors.New("voice memory entry not found")
	ErrVersionConflict         = errors.New("voice memory version conflict")
	ErrMemoryLimitReached      = errors.New("voice memory entry limit reached")
	ErrAlreadyExists           = errors.New("voice memory entry already exists")
	ErrMemoryPaused            = errors.New("voice memory is paused")
	ErrProposalInvalidated     = errors.New("voice memory proposal invalidated")
	ErrReplaceTargetNotFound   = errors.New("voice memory replace target not found")
	ErrReplaceRevisionRequired = errors.New("replace_revision is required when replace_entry_id is set")
)

// VersionConflictError is returned on optimistic concurrency mismatches.
// On UpdateVoiceMemoryEntry, CurrentEntry holds the latest persisted entry.
// On CreateVoiceMemoryEntry replacement conflicts, Candidates holds refreshed
// non-expired entries for the owner.
type VersionConflictError struct {
	CurrentEntry *Entry
	Candidates   []Entry
}

func (e *VersionConflictError) Error() string {
	return ErrVersionConflict.Error()
}

func (e *VersionConflictError) Unwrap() error {
	return ErrVersionConflict
}

// ReplaceTargetNotFoundError is returned when replace_entry_id does not match
// a live entry owned by the caller.
type ReplaceTargetNotFoundError struct {
	Candidates []Entry
}

func (e *ReplaceTargetNotFoundError) Error() string {
	return ErrReplaceTargetNotFound.Error()
}

func (e *ReplaceTargetNotFoundError) Unwrap() error {
	return ErrReplaceTargetNotFound
}

// MemoryLimitReachedError is returned when CreateVoiceMemoryEntry would exceed
// MaxSavedEntries without a valid replacement target.
type MemoryLimitReachedError struct {
	Limit      int
	Candidates []Entry
}

func (e *MemoryLimitReachedError) Error() string {
	return fmt.Sprintf("%s (limit %d)", ErrMemoryLimitReached.Error(), e.Limit)
}

func (e *MemoryLimitReachedError) Unwrap() error {
	return ErrMemoryLimitReached
}

// AlreadyExistsError is returned when an entry with the same
// (owner_user_id, scope_key, kind, normalized_key) already exists.
type AlreadyExistsError struct {
	Existing Entry
}

func (e *AlreadyExistsError) Error() string {
	return ErrAlreadyExists.Error()
}

func (e *AlreadyExistsError) Unwrap() error {
	return ErrAlreadyExists
}

// Store defines the narrow persistence interface for Voice Mode personal memory.
type Store interface {
	GetVoiceMemoryVersion(ctx context.Context, ownerUserID string) (State, error)
	ListVoiceMemory(ctx context.Context, ownerUserID string, now time.Time) (ListResult, error)
	CreateVoiceMemoryEntry(ctx context.Context, in CreateInput, now time.Time) (MutationResult, error)
	UpdateVoiceMemoryEntry(ctx context.Context, in UpdateInput, now time.Time) (MutationResult, error)
	DeleteVoiceMemoryEntry(ctx context.Context, ownerUserID, entryID string, actor AuditActor, now time.Time) (DeleteResult, error)
	ClearVoiceMemory(ctx context.Context, ownerUserID string, actor AuditActor, now time.Time) (ClearResult, error)
	SetVoiceMemoryPaused(ctx context.Context, ownerUserID string, paused bool, actor AuditActor, now time.Time) (PauseResult, error)
}
