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

package voice

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/sourceref"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const (
	// ProactiveRecipientPrefix is the routing prefix for agent-to-user
	// proactive updates (ptone/scion#12549). Only UUID suffixes are accepted.
	ProactiveRecipientPrefix = "voice-delegate:"

	// ProactiveSourceKeyMessagePrefix is the canonical source_key prefix for
	// agent-sent proactive updates, shared with held ptone/scion#12575 for
	// duplicate suppression.
	ProactiveSourceKeyMessagePrefix = "message:"

	maxProactiveTopicRunes      = 128
	maxProactiveIdempotencyLen  = 128
	maxProactiveInstallationLen = 128
	maxProactiveDeviceLabelLen  = 64
	maxProactiveTimezoneLen     = 64
)

// Proactive service sentinel errors.
var (
	ErrProactiveExperimentDisabled = errors.New("voice mode experiment disabled")
	ErrProactiveAddrMalformed      = errors.New("malformed voice-delegate recipient address")
	ErrProactiveInvalidInput       = errors.New("invalid proactive update input")
	ErrProactiveIneligible         = errors.New("proactive update recipient ineligible")
	ErrProactiveInvalidDecision    = errors.New("invalid or non-pending decision reference")
	ErrProactiveInvalidAction      = errors.New("invalid proactive update action")
	ErrProactiveActionConflict     = errors.New("proactive update action conflict")
)

// ProactiveUpdateInput is the typed payload carried on OutboundMessageRequest
// when addressing voice-delegate:<user-id>.
type ProactiveUpdateInput struct {
	Kind             string `json:"kind"`                        // "blocker" | "completion" | "decision"
	Topic            string `json:"topic,omitempty"`             // optional; empty => standalone
	State            string `json:"state"`                       // "open" | "resolved" | "superseded"
	PreviousRevision *int64 `json:"previous_revision,omitempty"` // required when updating existing topic
	Summary          string `json:"summary"`                     // required, <= 180 runes, plain text
	DecisionID       string `json:"decision_id,omitempty"`       // required & verified when kind == "decision"
	IdempotencyKey   string `json:"idempotency_key,omitempty"`   // optional, <= 128 chars
}

// ProactiveUpdateOutcome is returned on OutboundMessageResult for proactive
// update submissions without leaking device presence, mute, quiet hours, or
// playback state.
type ProactiveUpdateOutcome struct {
	Status        string `json:"status"` // "recorded" | "duplicate" | "unsupported" | "suppressed"
	UpdateID      string `json:"update_id,omitempty"`
	TopicRevision int64  `json:"topic_revision,omitempty"`
}

// ProactiveEligibilityRequest is the body of
// POST /api/v1/agents/{id}/proactive-eligibility.
type ProactiveEligibilityRequest struct {
	Recipient string `json:"recipient"`
	Category  string `json:"category"`
}

// ProactiveEligibilityResponse is the strictly boolean response of
// POST /api/v1/agents/{id}/proactive-eligibility.
type ProactiveEligibilityResponse struct {
	Eligible bool `json:"eligible"`
}

// ProactiveWakeEvent is a content-free invalidation hint published on
// user.<ownerID>.voice.proactive after transaction commit.
type ProactiveWakeEvent struct {
	Kind            string `json:"kind"` // "update_changed" | "prefs_changed" | "device_changed"
	Action          string `json:"action,omitempty"`
	UpdateID        string `json:"update_id,omitempty"`
	Revision        int64  `json:"revision,omitempty"`
	PlayToken       string `json:"play_token,omitempty"`
	Reason          string `json:"reason,omitempty"`
	CursorSeq       int64  `json:"cursor_seq,omitempty"`
	TopicState      string `json:"topic_state,omitempty"`
	InstallationID  string `json:"installation_id,omitempty"`
	DeviceID        string `json:"device_id,omitempty"`
	SessionID       string `json:"session_id,omitempty"`
	SessionEpoch    uint64 `json:"session_epoch,omitempty"`
	LeaseGeneration int64  `json:"lease_generation,omitempty"`
}

// SourceAccessResult reports live authorization and source verification for a
// proactive update row on human read/action. FullBodyAuthorized and
// SourceMessageBody carry json:"-" and must never be logged, placed on cards,
// or emitted in diagnostics. An unset Sensitive bool is NOT evidence of
// full-body permission: FullBodyAuthorized must be explicitly true before any
// source body may be passed to a renderer or speech provider.
type SourceAccessResult struct {
	Allowed            bool
	SenderAgentSlug    string
	ProjectSlug        string
	DecisionStatus     string
	Sensitive          bool
	SourceRef          *sourceref.View
	FullBodyAuthorized bool   `json:"-"`
	SourceMessageBody  string `json:"-"`
}

// ProactiveDeps bridges Hub server capabilities into the proactive updates
// service without importing pkg/hub.
type ProactiveDeps interface {
	ExperimentEnabled() bool
	Store() ProactiveStore
	WithTx(ctx context.Context, fn func(txStore store.Store, txProactive ProactiveStore) error) error
	AdmitUserRequest(r *http.Request) AdmitResult
	CheckOrigin(r *http.Request) bool
	PublishWake(ctx context.Context, ownerUserID string, evt ProactiveWakeEvent)

	CheckAgentCanMessageUser(ctx context.Context, agent *store.Agent, userID string) (bool, error)
	VerifyPendingDecision(ctx context.Context, decisionID, projectID, senderAgentID, conversationID, ownerUserID string) (bool, error)
	EnsurePersonalDelegate(ctx context.Context, ownerUserID string) (*store.PersonalDelegate, error)
	VerifyUpdateSourceAccess(ctx context.Context, snap AuthSnapshot, u *store.VoiceProactiveUpdate) (SourceAccessResult, error)
}

// ProactiveService owns eligibility checks, topic state machine validation,
// atomic submission, and human-side preference/device/update operations.
type ProactiveService struct {
	deps ProactiveDeps
}

// NewProactiveService constructs a ProactiveService.
func NewProactiveService(deps ProactiveDeps) *ProactiveService {
	return &ProactiveService{deps: deps}
}

// ParseProactiveRecipient parses "voice-delegate:<user-id>" and validates that
// <user-id> is a canonical UUID.
func ParseProactiveRecipient(recipient string) (string, error) {
	if !strings.HasPrefix(recipient, ProactiveRecipientPrefix) {
		return "", ErrProactiveAddrMalformed
	}
	rawID := strings.TrimPrefix(recipient, ProactiveRecipientPrefix)
	uid, err := uuid.Parse(rawID)
	if err != nil {
		return "", ErrProactiveAddrMalformed
	}
	return uid.String(), nil
}

// IsValidProactiveCategory reports whether c is one of the v1 categories.
func IsValidProactiveCategory(c string) bool {
	switch c {
	case store.VoiceProactiveCategoryBlocker,
		store.VoiceProactiveCategoryCompletion,
		store.VoiceProactiveCategoryDecision:
		return true
	default:
		return false
	}
}

// IsValidProactiveTopicState reports whether st is a valid topic state.
func IsValidProactiveTopicState(st string) bool {
	switch st {
	case store.VoiceProactiveTopicOpen,
		store.VoiceProactiveTopicResolved,
		store.VoiceProactiveTopicSuperseded:
		return true
	default:
		return false
	}
}

func stripControlAndFormatRunes(raw string, replaceNewlines bool) string {
	var b strings.Builder
	b.Grow(len(raw))
	for _, r := range raw {
		if unicode.Is(unicode.Co, r) || unicode.Is(unicode.Cf, r) {
			continue
		}
		if r == '\n' || r == '\r' || r == '\t' {
			if replaceNewlines {
				b.WriteByte(' ')
			}
			continue
		}
		if unicode.IsControl(r) {
			continue
		}
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}

// SanitizeProactiveSummary strips control, format (bidi/zero-width), and
// private-use runes, normalizes whitespace, and validates the 1..180 rune bound.
func SanitizeProactiveSummary(raw string) (string, error) {
	cleaned := stripControlAndFormatRunes(raw, true)
	n := utf8.RuneCountInString(cleaned)
	if n == 0 || n > store.VoiceProactiveMaxSummaryRunes {
		return "", fmt.Errorf("%w: summary must be 1..%d characters", ErrProactiveInvalidInput, store.VoiceProactiveMaxSummaryRunes)
	}
	return cleaned, nil
}

// ValidateProactiveInput normalizes and validates a ProactiveUpdateInput.
func ValidateProactiveInput(in *ProactiveUpdateInput) (*ProactiveUpdateInput, error) {
	if in == nil {
		return nil, fmt.Errorf("%w: update payload is required", ErrProactiveInvalidInput)
	}
	if !IsValidProactiveCategory(in.Kind) {
		return nil, fmt.Errorf("%w: invalid kind %q", ErrProactiveInvalidInput, in.Kind)
	}
	if !IsValidProactiveTopicState(in.State) {
		return nil, fmt.Errorf("%w: invalid state %q", ErrProactiveInvalidInput, in.State)
	}
	summary, err := SanitizeProactiveSummary(in.Summary)
	if err != nil {
		return nil, err
	}
	topic := stripControlAndFormatRunes(in.Topic, false)
	if utf8.RuneCountInString(topic) > maxProactiveTopicRunes {
		return nil, fmt.Errorf("%w: topic exceeds %d characters", ErrProactiveInvalidInput, maxProactiveTopicRunes)
	}
	idemKey := strings.TrimSpace(in.IdempotencyKey)
	if len(idemKey) > maxProactiveIdempotencyLen {
		return nil, fmt.Errorf("%w: idempotency_key exceeds %d bytes", ErrProactiveInvalidInput, maxProactiveIdempotencyLen)
	}
	decID := strings.TrimSpace(in.DecisionID)
	if in.Kind == store.VoiceProactiveCategoryDecision {
		if decID == "" {
			return nil, fmt.Errorf("%w: decision_id is required when kind is decision", ErrProactiveInvalidDecision)
		}
		uid, err := uuid.Parse(decID)
		if err != nil {
			return nil, fmt.Errorf("%w: decision_id must be a valid UUID", ErrProactiveInvalidDecision)
		}
		decID = uid.String()
	} else if decID != "" {
		return nil, fmt.Errorf("%w: decision_id is only allowed when kind is decision", ErrProactiveInvalidInput)
	}

	out := &ProactiveUpdateInput{
		Kind:           in.Kind,
		Topic:          topic,
		State:          in.State,
		Summary:        summary,
		DecisionID:     decID,
		IdempotencyKey: idemKey,
	}
	if in.PreviousRevision != nil {
		v := *in.PreviousRevision
		out.PreviousRevision = &v
	}
	return out, nil
}

// IsVerifiedTimezone reports whether tz is a non-empty valid IANA time zone.
func IsVerifiedTimezone(tz string) bool {
	tz = strings.TrimSpace(tz)
	if tz == "" || len(tz) > maxProactiveTimezoneLen || strings.EqualFold(tz, "Local") {
		return false
	}
	_, err := time.LoadLocation(tz)
	return err == nil
}

// EvaluatePreferencesEligibility checks whether account preferences permit
// agent to send a proactive update of category.
func EvaluatePreferencesEligibility(prefs *store.VoiceProactivePreferences, agent *store.Agent, category string) bool {
	if prefs == nil || agent == nil || !prefs.Enabled {
		return false
	}
	if !IsValidProactiveCategory(category) || !slices.Contains(prefs.AllowedCategories, category) {
		return false
	}
	if slices.Contains(prefs.MutedAgentIDs, agent.ID) {
		return false
	}
	switch prefs.ProjectScope {
	case store.VoiceProactiveProjectScopeAll:
		// All projects allowed.
	case store.VoiceProactiveProjectScopeSelected:
		if agent.ProjectID == "" || !slices.Contains(prefs.AllowedProjectIDs, agent.ProjectID) {
			return false
		}
	default:
		// "none" or unrecognized scope fails closed.
		return false
	}
	switch prefs.AgentScope {
	case store.VoiceProactiveAgentScopeAllInProjects:
		return true
	case store.VoiceProactiveAgentScopeSelected:
		return slices.Contains(prefs.AllowedAgentIDs, agent.ID)
	default:
		return false
	}
}

// CheckEligibility evaluates POST /api/v1/agents/{id}/proactive-eligibility.
// Returns strictly (eligible, nil) or a validation/experiment error. Never
// exposes subscriber lists, ineligibility reasons, or device presence.
func (s *ProactiveService) CheckEligibility(ctx context.Context, agent *store.Agent, recipient, category string) (bool, error) {
	if !s.deps.ExperimentEnabled() {
		return false, ErrProactiveExperimentDisabled
	}
	userID, err := ParseProactiveRecipient(recipient)
	if err != nil {
		return false, err
	}
	if !IsValidProactiveCategory(category) {
		return false, fmt.Errorf("%w: invalid category %q", ErrProactiveInvalidInput, category)
	}
	canMsg, err := s.deps.CheckAgentCanMessageUser(ctx, agent, userID)
	if err != nil {
		return false, err
	}
	if !canMsg {
		return false, nil
	}
	prefs, err := s.deps.Store().GetPreferences(ctx, userID)
	if err != nil {
		return false, err
	}
	return EvaluatePreferencesEligibility(prefs, agent, category), nil
}

// SubmitUpdateInput carries the validated components for an atomic proactive
// update submission inside deliveryProactiveUpdate.
type SubmitUpdateInput struct {
	OwnerUserID    string
	Agent          *store.Agent
	ProjectSlug    string
	ConversationID string
	StoreMsg       *store.Message
	Update         *ProactiveUpdateInput
}

// SubmitUpdateResult reports the persisted or deduplicated outcome.
type SubmitUpdateResult struct {
	MessageID string
	Outcome   ProactiveUpdateOutcome
	Update    *store.VoiceProactiveUpdate
}

// SubmitUpdate executes the zero-write / zero-fallback eligibility, decision,
// topic-revision, and idempotency checks, then atomically persists the single
// source message and voice_proactive_updates row in one transaction.
func (s *ProactiveService) SubmitUpdate(ctx context.Context, in SubmitUpdateInput) (*SubmitUpdateResult, error) {
	if !s.deps.ExperimentEnabled() {
		return nil, ErrProactiveExperimentDisabled
	}
	cleanUpdate, err := ValidateProactiveInput(in.Update)
	if err != nil {
		return nil, err
	}

	canMsg, err := s.deps.CheckAgentCanMessageUser(ctx, in.Agent, in.OwnerUserID)
	if err != nil {
		return nil, err
	}
	if !canMsg {
		return nil, ErrProactiveIneligible
	}

	// Verify decision reference before opening write transaction.
	if cleanUpdate.Kind == store.VoiceProactiveCategoryDecision {
		ok, err := s.deps.VerifyPendingDecision(ctx, cleanUpdate.DecisionID, in.Agent.ProjectID, in.Agent.ID, in.ConversationID, in.OwnerUserID)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, ErrProactiveInvalidDecision
		}
	}

	// Resolve user's personal delegate internally without creating a delegate DM.
	if _, err := s.deps.EnsurePersonalDelegate(ctx, in.OwnerUserID); err != nil {
		return nil, err
	}

	var result *SubmitUpdateResult
	err = s.deps.WithTx(ctx, func(txStore store.Store, txProactive ProactiveStore) error {
		// Acquire the per-owner lock before reading preferences or checking
		// duplicates so concurrent opt-out or duplicate submissions serialize
		// cleanly under Postgres READ COMMITTED.
		if err := txProactive.LockOwner(ctx, in.OwnerUserID); err != nil {
			return err
		}

		// Re-verify account preferences inside the transaction to prevent
		// TOCTOU writes after revocation or mute_source.
		prefs, err := txProactive.GetPreferences(ctx, in.OwnerUserID)
		if err != nil {
			return err
		}
		if !EvaluatePreferencesEligibility(prefs, in.Agent, cleanUpdate.Kind) {
			return ErrProactiveIneligible
		}

		// Re-verify pending decision status inside the transaction so a
		// decision answered or withdrawn concurrently cannot be recorded.
		if cleanUpdate.Kind == store.VoiceProactiveCategoryDecision {
			dec, decErr := txStore.GetDecision(ctx, cleanUpdate.DecisionID)
			if decErr != nil {
				if errors.Is(decErr, store.ErrNotFound) {
					return ErrProactiveInvalidDecision
				}
				return decErr
			}
			if dec.Status != store.DecisionStatusPending ||
				dec.ProjectID != in.Agent.ProjectID ||
				dec.AskerAgentID != in.Agent.ID {
				return ErrProactiveInvalidDecision
			}
		}

		// Idempotency check (caller key or exact retry).
		dup, err := txProactive.FindDuplicateUpdate(
			ctx,
			in.OwnerUserID,
			in.Agent.ProjectID,
			in.Agent.ID,
			cleanUpdate.Kind,
			cleanUpdate.IdempotencyKey,
			cleanUpdate.Topic,
			cleanUpdate.PreviousRevision,
			cleanUpdate.State,
			cleanUpdate.Summary,
		)
		if err != nil {
			return err
		}
		if dup != nil {
			DefaultProactiveMetrics().RecordRefusal(ProactiveRefusalDuplicateSubmission)
			result = &SubmitUpdateResult{
				MessageID: dup.SourceMessageID,
				Outcome: ProactiveUpdateOutcome{
					Status:        "duplicate",
					UpdateID:      dup.ID,
					TopicRevision: dup.TopicRevision,
				},
				Update: dup,
			}
			return nil
		}

		now := time.Now().UTC().Truncate(time.Microsecond)
		topicRev := int64(1)
		deliveryStatus := store.VoiceProactiveStatusPending

		if cleanUpdate.Topic == "" {
			if cleanUpdate.PreviousRevision != nil && *cleanUpdate.PreviousRevision != 0 {
				return store.ErrStaleTopicRevision
			}
			if cleanUpdate.State != store.VoiceProactiveTopicOpen {
				return store.ErrIllegalTopicTransition
			}
		} else {
			latest, err := txProactive.GetLatestTopicUpdate(ctx, in.OwnerUserID, in.Agent.ProjectID, in.Agent.ID, cleanUpdate.Topic)
			if err != nil {
				return err
			}
			if latest == nil {
				if cleanUpdate.PreviousRevision != nil && *cleanUpdate.PreviousRevision != 0 {
					return store.ErrStaleTopicRevision
				}
				if cleanUpdate.State != store.VoiceProactiveTopicOpen {
					return store.ErrIllegalTopicTransition
				}
				topicRev = 1
			} else {
				// Transitions out of resolved or superseded are always illegal.
				if latest.TopicState != store.VoiceProactiveTopicOpen {
					return store.ErrIllegalTopicTransition
				}
				if cleanUpdate.PreviousRevision == nil || *cleanUpdate.PreviousRevision != latest.TopicRevision {
					return store.ErrStaleTopicRevision
				}
				topicRev = latest.TopicRevision + 1

				priorStatus := store.VoiceProactiveStatusSuperseded
				switch cleanUpdate.State {
				case store.VoiceProactiveTopicResolved:
					priorStatus = store.VoiceProactiveStatusResolved
					deliveryStatus = store.VoiceProactiveStatusResolved
				case store.VoiceProactiveTopicSuperseded:
					priorStatus = store.VoiceProactiveStatusSuperseded
					deliveryStatus = store.VoiceProactiveStatusSuperseded
				}
				if err := txProactive.SupersedeTopicUpdates(ctx, in.OwnerUserID, in.Agent.ProjectID, in.Agent.ID, cleanUpdate.Topic, priorStatus, now); err != nil {
					return err
				}
			}
		}

		// Persist the single ordinary user-addressed source message.
		if err := txStore.CreateMessage(ctx, in.StoreMsg); err != nil {
			return err
		}

		updateRow := &store.VoiceProactiveUpdate{
			OwnerUserID:          in.OwnerUserID,
			SourceKey:            ProactiveSourceKeyMessagePrefix + in.StoreMsg.ID,
			SourceMessageID:      in.StoreMsg.ID,
			SourceConversationID: in.ConversationID,
			ProjectID:            in.Agent.ProjectID,
			SenderAgentID:        in.Agent.ID,
			SenderAgentSlug:      in.Agent.Slug,
			ProjectSlug:          in.ProjectSlug,
			Category:             cleanUpdate.Kind,
			Topic:                cleanUpdate.Topic,
			TopicRevision:        topicRev,
			TopicState:           cleanUpdate.State,
			Summary:              cleanUpdate.Summary,
			DecisionID:           cleanUpdate.DecisionID,
			IdempotencyKey:       cleanUpdate.IdempotencyKey,
			DeliveryStatus:       deliveryStatus,
			AttemptState:         store.VoiceProactiveAttemptNone,
			CreatedAt:            now,
			ExpiresAt:            now.Add(store.VoiceProactiveDefaultExpiry),
		}
		created, err := txProactive.CreateUpdate(ctx, updateRow)
		if err != nil {
			return err
		}

		result = &SubmitUpdateResult{
			MessageID: in.StoreMsg.ID,
			Outcome: ProactiveUpdateOutcome{
				Status:        "recorded",
				UpdateID:      created.ID,
				TopicRevision: created.TopicRevision,
			},
			Update: created,
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, store.ErrAlreadyExists) {
			dup, dupErr := s.deps.Store().FindDuplicateUpdate(
				ctx,
				in.OwnerUserID,
				in.Agent.ProjectID,
				in.Agent.ID,
				cleanUpdate.Kind,
				cleanUpdate.IdempotencyKey,
				cleanUpdate.Topic,
				cleanUpdate.PreviousRevision,
				cleanUpdate.State,
				cleanUpdate.Summary,
			)
			if dupErr == nil && dup != nil {
				DefaultProactiveMetrics().RecordRefusal(ProactiveRefusalDuplicateSubmission)
				return &SubmitUpdateResult{
					MessageID: dup.SourceMessageID,
					Outcome: ProactiveUpdateOutcome{
						Status:        "duplicate",
						UpdateID:      dup.ID,
						TopicRevision: dup.TopicRevision,
					},
					Update: dup,
				}, nil
			}
			return nil, store.ErrStaleTopicRevision
		}
		return nil, err
	}

	// Publish content-free wake event after transaction commit.
	if result != nil && result.Outcome.Status == "recorded" && result.Update != nil {
		s.deps.PublishWake(ctx, in.OwnerUserID, ProactiveWakeEvent{
			Kind:       "update_changed",
			CursorSeq:  result.Update.CursorSeq,
			TopicState: result.Update.TopicState,
		})
	}
	return result, nil
}
