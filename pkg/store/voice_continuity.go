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

package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// Sentinel errors returned by VoiceContinuityStore.
var (
	// ErrVoiceContinuityStale is returned when a conditional update fails
	// because a continuation epoch/revision or intent generation was superseded.
	ErrVoiceContinuityStale = errors.New("voice continuity state superseded")
	// ErrVoicePlaybackLeaseLost is returned when a playback lease renewal or
	// fenced operation fails because the lease expired or was taken over.
	ErrVoicePlaybackLeaseLost = errors.New("voice playback lease lost")
	// ErrVoiceIntentExists is returned when committing a send intent with a
	// (owner_user_id, request_id) that already exists.
	ErrVoiceIntentExists = errors.New("voice send intent already exists")
)

// VoiceSendIntentStage is the lifecycle stage of a voice_send_intents row.
type VoiceSendIntentStage string

const (
	VoiceSendIntentCommitted   VoiceSendIntentStage = "committed"
	VoiceSendIntentDispatching VoiceSendIntentStage = "dispatching"
	VoiceSendIntentAccepted    VoiceSendIntentStage = "accepted"
	VoiceSendIntentFailed      VoiceSendIntentStage = "failed"
	VoiceSendIntentUnconfirmed VoiceSendIntentStage = "unconfirmed"
	VoiceSendIntentDenied      VoiceSendIntentStage = "denied"
)

// IsTerminal reports whether the stage is final and cannot be overwritten.
func (s VoiceSendIntentStage) IsTerminal() bool {
	return s == VoiceSendIntentAccepted || s == VoiceSendIntentFailed || s == VoiceSendIntentDenied
}

// VoicePlaybackAttemptState is the lifecycle state of a voice_playback_attempts row.
type VoicePlaybackAttemptState string

const (
	VoicePlaybackAttemptStarted     VoicePlaybackAttemptState = "started"
	VoicePlaybackAttemptCompleted   VoicePlaybackAttemptState = "completed"
	VoicePlaybackAttemptInterrupted VoicePlaybackAttemptState = "interrupted"
	VoicePlaybackAttemptAbandoned   VoicePlaybackAttemptState = "abandoned"
)

// VoicePlaybackItemKind classifies the spoken item tracked by voice_playback_attempts.
type VoicePlaybackItemKind string

const (
	VoicePlaybackItemReply                 VoicePlaybackItemKind = "reply"
	VoicePlaybackItemProactiveUpdate       VoicePlaybackItemKind = "proactive_update"
	VoicePlaybackItemProactiveDigest       VoicePlaybackItemKind = "proactive_digest"
	VoicePlaybackItemProactiveCatchupRecap VoicePlaybackItemKind = "proactive_catchup_recap"
)

// VoiceContinuation is a minimal durable Voice Mode continuation checkpoint
// scoped to an authenticated owner and opaque token.
type VoiceContinuation struct {
	ID                    string
	OwnerUserID           string
	ContinuationToken     string
	TransportEpoch        int64
	OwnerHubInstance      string
	ActiveDeviceID        string
	FocusedConversationID string
	FocusedProjectID      string
	Revision              int64
	CreatedAt             time.Time
	UpdatedAt             time.Time
	ExpiresAt             time.Time
}

// AttachContinuationResult is returned by AttachOrCreateContinuation.
type AttachContinuationResult struct {
	Continuation VoiceContinuation
	// Verified is true only when an existing unexpired continuation owned by
	// ownerUserID was re-attached. Missing, expired, unknown, and cross-user
	// tokens all mint a fresh continuation with Verified == false.
	Verified bool
}

// VoiceSendIntent is a pre-dispatch Voice Mode send-intent reference.
// Never stores audio, prompts, or message bodies.
type VoiceSendIntent struct {
	ID                  string
	OwnerUserID         string
	ContinuationID      string
	RequestID           string
	UtteranceID         string
	Stage               VoiceSendIntentStage
	OwnerGeneration     int64
	Revision            int64
	TargetAgentID       string
	TargetAgentSlug     string
	TargetProjectID     string
	TargetProjectSlug   string
	MessageID           string
	OutcomeReason       string
	CreatedAt           time.Time
	UpdatedAt           time.Time
	ReconcileDeadlineAt time.Time
	SettledAt           *time.Time
}

// CommitSendIntentInput describes a pre-dispatch intent to persist on commit.
type CommitSendIntentInput struct {
	OwnerUserID     string
	ContinuationID  string
	RequestID       string
	UtteranceID     string
	OwnerGeneration int64
	ReconcileWindow time.Duration
}

// VoiceSendIntentTarget carries optional resolved target metadata recorded
// when claiming an intent for dispatch.
type VoiceSendIntentTarget struct {
	AgentID     string
	AgentSlug   string
	ProjectID   string
	ProjectSlug string
}

// SettleSendIntentInput describes a post-dispatch or reconciliation outcome.
type SettleSendIntentInput struct {
	OwnerUserID            string
	RequestID              string
	Stage                  VoiceSendIntentStage
	MessageID              string
	TargetAgentSlug        string
	TargetProjectSlug      string
	OutcomeReason          string
	RequireOwnerGeneration int64
	// OnlyFromCommitted restricts the conditional update to rows still in stage
	// "committed" (used to settle turns that finished without dispatching a
	// delegate message without disturbing an active "dispatching" row).
	OnlyFromCommitted bool
}

// VoicePlaybackLease is the single-device automatic speech ownership lease for
// one human user.
type VoicePlaybackLease struct {
	OwnerUserID    string
	DeviceID       string
	ContinuationID string
	HubInstanceID  string
	Generation     int64
	AcquiredAt     time.Time
	RenewedAt      time.Time
	ExpiresAt      time.Time
	ExpiresAtMs    int64
}

// ClaimPlaybackLeaseResult is returned by ClaimPlaybackLease.
type ClaimPlaybackLeaseResult struct {
	Acquired    bool
	Generation  int64
	ExpiresAtMs int64
}

// VoicePlaybackLeaseStatus summarizes the current lease state for a user/device.
type VoicePlaybackLeaseStatus struct {
	Owner           bool
	ActiveElsewhere bool
	Generation      int64
	ExpiresAtMs     int64
}

// VoicePlaybackAttempt records one presentation attempt for a spoken item
// fenced by a playback lease generation.
type VoicePlaybackAttempt struct {
	ID              string
	OwnerUserID     string
	ItemKind        VoicePlaybackItemKind
	ItemID          string
	ReplyID         string
	MessageID       string
	LeaseGeneration int64
	DeviceID        string
	State           VoicePlaybackAttemptState
	StartedAt       time.Time
	EndedAt         *time.Time
}

// StartPlaybackAttemptInput describes a fenced presentation attempt to start.
type StartPlaybackAttemptInput struct {
	OwnerUserID     string
	ItemKind        VoicePlaybackItemKind
	ItemID          string
	ReplyID         string
	MessageID       string
	DeviceID        string
	LeaseGeneration int64
}

// VoiceContinuityPruneCounts reports rows removed by PruneVoiceContinuity.
type VoiceContinuityPruneCounts struct {
	Continuations    int
	SendIntents      int
	PlaybackAttempts int
}

// VoiceContinuityStore defines the narrow cross-dialect persistence contract
// for Voice Mode DB-backed continuity (ptone/scion#12550).
type VoiceContinuityStore interface {
	AttachOrCreateContinuation(ctx context.Context, ownerUserID, requestedToken, deviceID, hubInstanceID string, ttl time.Duration) (AttachContinuationResult, error)
	VerifyContinuationToken(ctx context.Context, ownerUserID, token string) (bool, error)
	UpdateContinuationFocus(ctx context.Context, ownerUserID, continuationID string, transportEpoch, expectedRevision int64, focusedConversationID, focusedProjectID string) (int64, error)

	CommitSendIntent(ctx context.Context, in CommitSendIntentInput) (VoiceSendIntent, error)
	ClaimIntentForDispatch(ctx context.Context, ownerUserID, requestID string, ownerGeneration int64, target VoiceSendIntentTarget) (VoiceSendIntent, bool, error)
	SettleSendIntent(ctx context.Context, in SettleSendIntentInput) (VoiceSendIntent, bool, error)
	GetSendIntent(ctx context.Context, ownerUserID, requestID string) (*VoiceSendIntent, error)
	ListUnresolvedSendIntents(ctx context.Context, ownerUserID string, limit int) ([]VoiceSendIntent, error)
	ListRecentSendIntents(ctx context.Context, ownerUserID string, since time.Time, limit int) ([]VoiceSendIntent, error)

	ClaimPlaybackLease(ctx context.Context, ownerUserID, deviceID, continuationID, hubInstanceID string, ttl time.Duration, forceTakeover bool) (ClaimPlaybackLeaseResult, error)
	RenewPlaybackLease(ctx context.Context, ownerUserID, deviceID string, generation int64, ttl time.Duration) (int64, error)
	VerifyPlaybackLease(ctx context.Context, ownerUserID, deviceID string, generation int64) (bool, error)
	// VerifyLeaseInTx verifies that (ownerUserID, deviceID, generation) holds a
	// live playback lease inside a caller-owned SQL transaction. On PostgreSQL
	// it takes a FOR UPDATE row lock; on SQLite the caller must open tx as a
	// write transaction (BEGIN IMMEDIATE). Returns ErrVoicePlaybackLeaseLost if
	// the lease is missing, expired, or superseded.
	VerifyLeaseInTx(ctx context.Context, tx *sql.Tx, ownerUserID, deviceID string, generation int64) error
	ReleasePlaybackLease(ctx context.Context, ownerUserID, deviceID string, generation int64) error
	GetPlaybackLeaseStatus(ctx context.Context, ownerUserID, deviceID string) (VoicePlaybackLeaseStatus, error)

	StartPlaybackAttempt(ctx context.Context, in StartPlaybackAttemptInput) (VoicePlaybackAttempt, error)
	FinishPlaybackAttempt(ctx context.Context, ownerUserID, attemptID string, state VoicePlaybackAttemptState) (bool, error)
	AbandonStalePlaybackAttempts(ctx context.Context, ownerUserID string, beforeGeneration int64) (int, error)
	ListReplayOfferedItemIDs(ctx context.Context, ownerUserID string, itemKind VoicePlaybackItemKind) ([]string, error)
	ListReplayOfferedReplyIDs(ctx context.Context, ownerUserID string) ([]string, error)

	PruneVoiceContinuity(ctx context.Context, now time.Time, settledRetention time.Duration) (VoiceContinuityPruneCounts, error)
	ClearOwnerVoiceContinuity(ctx context.Context, ownerUserID string) error
}
