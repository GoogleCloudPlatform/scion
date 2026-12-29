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
	"errors"
	"time"
)

// Voice Mode proactive update constants (ptone/scion#12549).
const (
	VoiceProactiveDeliveryCardsOnly = "cards_only"
	VoiceProactiveDeliverySpoken    = "spoken_when_eligible"

	VoiceProactiveProjectScopeNone     = "none"
	VoiceProactiveProjectScopeSelected = "selected"
	VoiceProactiveProjectScopeAll      = "all"

	VoiceProactiveAgentScopeAllInProjects = "all_in_projects"
	VoiceProactiveAgentScopeSelected      = "selected"

	VoiceProactiveCategoryBlocker    = "blocker"
	VoiceProactiveCategoryCompletion = "completion"
	VoiceProactiveCategoryDecision   = "decision"

	VoiceProactiveTopicOpen       = "open"
	VoiceProactiveTopicResolved   = "resolved"
	VoiceProactiveTopicSuperseded = "superseded"

	VoiceProactiveStatusPending     = "pending"
	VoiceProactiveStatusClaiming    = "claiming"
	VoiceProactiveStatusSpoken      = "spoken"
	VoiceProactiveStatusInterrupted = "interrupted"
	VoiceProactiveStatusCatchUp     = "catch_up"
	VoiceProactiveStatusCardOnly    = "card_only"
	VoiceProactiveStatusSnoozed     = "snoozed"
	VoiceProactiveStatusDismissed   = "dismissed"
	VoiceProactiveStatusResolved    = "resolved"
	VoiceProactiveStatusSuperseded  = "superseded"
	VoiceProactiveStatusExpired     = "expired"

	VoiceProactiveAttemptNone        = "none"
	VoiceProactiveAttemptStarted     = "started"
	VoiceProactiveAttemptCompleted   = "completed"
	VoiceProactiveAttemptInterrupted = "interrupted"
	VoiceProactiveAttemptAbandoned   = "abandoned"

	VoiceProactiveRecapNone        = "none"
	VoiceProactiveRecapClaimed     = "claimed"
	VoiceProactiveRecapCompleted   = "completed"
	VoiceProactiveRecapInterrupted = "interrupted"
	VoiceProactiveRecapAbandoned   = "abandoned"

	VoiceProactiveRateSingleUpdate = "single_update"
	VoiceProactiveRateDigestOffer  = "digest_offer"

	VoiceProactiveDefaultExpiry   = 7 * 24 * time.Hour
	VoiceProactiveMaxSummaryRunes = 180
)

// Sentinel errors for Voice Mode proactive update topic state machine and
// atomic speech claim enforcement.
var (
	ErrStaleTopicRevision         = errors.New("stale topic revision")
	ErrIllegalTopicTransition     = errors.New("illegal topic transition")
	ErrVoiceProactiveRateLimited  = errors.New("voice proactive speech rate limit exceeded")
	ErrVoiceProactiveNotClaimable = errors.New("voice proactive update is not claimable for speech")
)

// VoiceProactiveSpeechClaimInput configures an atomic ClaimForSpeech or
// ClaimForManualSpeech transaction.
type VoiceProactiveSpeechClaimInput struct {
	OwnerUserID      string
	UpdateID         string
	DeviceID         string
	LeaseGeneration  int64
	ExpectedRevision int64  // required (> 0) for ClaimForManualSpeech
	RateKind         string // default: VoiceProactiveRateSingleUpdate (automatic only)
	Now              time.Time
}

// VoiceProactiveSpeechClaimResult holds the committed claim state returned by
// ClaimForSpeech before playback.start and audio frames are emitted.
type VoiceProactiveSpeechClaimResult struct {
	Update      *VoiceProactiveUpdate
	AttemptID   string
	ClaimedAtMs int64
}

// VoiceProactiveDigestClaimInput configures an atomic ClaimDigestOffer
// transaction for a grouped catch-up digest offer (ptone/scion#12549 §4.4).
type VoiceProactiveDigestClaimInput struct {
	OwnerUserID     string
	DigestID        string // UUID; generated when empty
	DeviceID        string
	LeaseGeneration int64
	Now             time.Time
}

// VoiceProactiveDigestClaimResult holds the committed claim state returned by
// ClaimDigestOffer before proactive.digest and audio frames are emitted.
type VoiceProactiveDigestClaimResult struct {
	DigestID    string
	AttemptID   string
	ClaimedAtMs int64
}

// VoiceProactiveRecapItemKey pins a grouped catch-up recap claim item to its
// exact owner, update row ID, source_key, and topic_revision (excluding the
// mutable optimistic-concurrency revision counter).
type VoiceProactiveRecapItemKey struct {
	OwnerUserID   string
	UpdateID      string
	SourceKey     string
	TopicRevision int64
}

// VoiceProactiveRecapClaimInput configures an atomic ClaimCatchupRecap
// transaction for a grouped pre-connect catch-up recap (ptone/scion#12731).
type VoiceProactiveRecapClaimInput struct {
	OwnerUserID     string
	ClaimID         string // UUID; generated when empty
	DeviceID        string
	LeaseGeneration int64
	ConnectCutoffAt time.Time
	Items           []VoiceProactiveRecapItemKey
}

// VoiceProactiveRecapClaimResult holds the committed claim state returned by
// ClaimCatchupRecap before playback.start and audio frames are emitted.
type VoiceProactiveRecapClaimResult struct {
	ClaimID     string
	AttemptID   string
	ClaimedIDs  []string
	ClaimedAtMs int64
}

// DefaultVoiceProactiveCategories returns a fresh copy of the default allowed
// proactive update categories.
func DefaultVoiceProactiveCategories() []string {
	return []string{
		VoiceProactiveCategoryBlocker,
		VoiceProactiveCategoryCompletion,
		VoiceProactiveCategoryDecision,
	}
}

// VoiceProactivePreferences holds account-level opt-in, scoping, quiet hours,
// and optimistic-concurrency revisioning for proactive updates.
type VoiceProactivePreferences struct {
	OwnerUserID       string    `json:"owner_user_id"`
	Enabled           bool      `json:"enabled"`
	DeliveryMode      string    `json:"delivery_mode"`
	AllowedProjectIDs []string  `json:"allowed_project_ids"`
	ProjectScope      string    `json:"project_scope"`
	AllowedAgentIDs   []string  `json:"allowed_agent_ids"`
	AgentScope        string    `json:"agent_scope"`
	MutedAgentIDs     []string  `json:"muted_agent_ids"`
	AllowedCategories []string  `json:"allowed_categories"`
	QuietHoursEnabled bool      `json:"quiet_hours_enabled"`
	QuietStartMinute  *int      `json:"quiet_start_minute,omitempty"`
	QuietEndMinute    *int      `json:"quiet_end_minute,omitempty"`
	QuietTimezone     string    `json:"quiet_timezone"`
	Revision          int64     `json:"revision"`
	UpdatedAt         time.Time `json:"updated_at"`
}

// DefaultVoiceProactivePreferences returns the fail-closed default account
// preferences for a user with no persisted row (revision 0).
func DefaultVoiceProactivePreferences(ownerUserID string) *VoiceProactivePreferences {
	return &VoiceProactivePreferences{
		OwnerUserID:       ownerUserID,
		Enabled:           false,
		DeliveryMode:      VoiceProactiveDeliveryCardsOnly,
		AllowedProjectIDs: []string{},
		ProjectScope:      VoiceProactiveProjectScopeNone,
		AllowedAgentIDs:   []string{},
		AgentScope:        VoiceProactiveAgentScopeAllInProjects,
		MutedAgentIDs:     []string{},
		AllowedCategories: DefaultVoiceProactiveCategories(),
		QuietHoursEnabled: false,
		QuietTimezone:     "",
		Revision:          0,
	}
}

// VoiceDevicePermission holds per-browser-profile announcement permission and
// local mute state bound to (owner_user_id, installation_id).
type VoiceDevicePermission struct {
	ID                 string    `json:"id,omitempty"`
	OwnerUserID        string    `json:"owner_user_id"`
	InstallationID     string    `json:"installation_id"`
	DeviceLabel        string    `json:"device_label"`
	AllowAnnouncements bool      `json:"allow_announcements"`
	Muted              bool      `json:"muted"`
	Revision           int64     `json:"revision"`
	LastSeenAt         time.Time `json:"last_seen_at"`
	UpdatedAt          time.Time `json:"updated_at"`
}

// DefaultVoiceDevicePermission returns the fail-closed default device permission
// for an unseen (owner_user_id, installation_id) pair (revision 0).
func DefaultVoiceDevicePermission(ownerUserID, installationID string) *VoiceDevicePermission {
	return &VoiceDevicePermission{
		OwnerUserID:        ownerUserID,
		InstallationID:     installationID,
		DeviceLabel:        "",
		AllowAnnouncements: false,
		Muted:              false,
		Revision:           0,
	}
}

// VoiceProactiveUpdate is a per-recipient reference record keyed by source_key
// pointing to the authoritative source message.
type VoiceProactiveUpdate struct {
	ID                   string     `json:"id"`
	OwnerUserID          string     `json:"owner_user_id"`
	SourceKey            string     `json:"source_key"`
	SourceMessageID      string     `json:"source_message_id"`
	SourceConversationID string     `json:"source_conversation_id"`
	ProjectID            string     `json:"project_id"`
	SenderAgentID        string     `json:"sender_agent_id"`
	SenderAgentSlug      string     `json:"sender_agent_slug"`
	ProjectSlug          string     `json:"project_slug"`
	Category             string     `json:"category"`
	Topic                string     `json:"topic,omitempty"`
	TopicRevision        int64      `json:"topic_revision"`
	TopicState           string     `json:"topic_state"`
	Summary              string     `json:"summary"`
	DecisionID           string     `json:"decision_id,omitempty"`
	IdempotencyKey       string     `json:"idempotency_key,omitempty"`
	DeliveryStatus       string     `json:"delivery_status"`
	SeenAt               *time.Time `json:"seen_at,omitempty"`
	SnoozeUntil          *time.Time `json:"snooze_until,omitempty"`
	SnoozeNextSession    bool       `json:"snooze_next_session"`
	DismissedAt          *time.Time `json:"dismissed_at,omitempty"`
	ActedOnAt            *time.Time `json:"acted_on_at,omitempty"`
	ClaimedLeaseGen      int64      `json:"claimed_lease_gen"`
	AttemptState         string     `json:"attempt_state"`
	RecapState           string     `json:"recap_state,omitempty"`
	RecapClaimID         string     `json:"recap_claim_id,omitempty"`
	RecapAttemptID       string     `json:"recap_attempt_id,omitempty"`
	RecapLeaseGen        int64      `json:"recap_lease_gen,omitempty"`
	RecapClaimedAt       *time.Time `json:"recap_claimed_at,omitempty"`
	RecapSettledAt       *time.Time `json:"recap_settled_at,omitempty"`
	RecapOutcome         string     `json:"recap_outcome,omitempty"`
	CursorSeq            int64      `json:"cursor_seq"`
	Revision             int64      `json:"revision"`
	CreatedAt            time.Time  `json:"created_at"`
	UpdatedAt            time.Time  `json:"updated_at"`
	ExpiresAt            time.Time  `json:"expires_at"`
}

// VoiceProactiveUpdateListOptions configures cursor-paginated listing of
// proactive updates for an owner.
type VoiceProactiveUpdateListOptions struct {
	Cursor          int64
	Limit           int
	IncludeArchived bool
}

// VoiceProactiveRateEvent records one user-wide spoken rate-budget event.
type VoiceProactiveRateEvent struct {
	ID              string `json:"id"`
	OwnerUserID     string `json:"owner_user_id"`
	Kind            string `json:"kind"`
	UpdateID        string `json:"update_id,omitempty"`
	LeaseGeneration int64  `json:"lease_generation"`
	ClaimedAtMs     int64  `json:"claimed_at_ms"`
}
