// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package auditevent

import (
	"context"
	"time"

	"github.com/google/uuid"
)

// UserIdentityFamily is the audit family for multi-identity profile lifecycle
// events (linking, unlinking, primary selection, and merges).
const UserIdentityFamily = "user_identity"

// User identity lifecycle actions.
const (
	UserIdentityActionLinked                         = "linked"
	UserIdentityActionUnlinked                       = "unlinked"
	UserIdentityActionPrimaryChanged                 = "primary_changed"
	UserIdentityActionMergePreviewed                 = "merge_previewed"
	UserIdentityActionMergeCommitted                 = "merge_committed"
	UserIdentityActionSelfServiceMergeSettingChanged = "self_service_merge_setting_changed"
)

// UserIdentityResourceKind is the resource kind for user-identity audit events.
const UserIdentityResourceKind = "user"

// UserIdentityLinkedPayload is the typed v1 payload for user_identity.linked.
type UserIdentityLinkedPayload struct {
	TargetUserID    string
	IdentityID      string
	Provider        string
	Email           string
	HostedDomain    string
	LoginIdentityID string
	LoginEmail      string
}

func (p UserIdentityLinkedPayload) auditPayloadLeaves() map[string]any {
	leaves := map[string]any{
		"target_user_id": p.TargetUserID,
		"identity_id":    p.IdentityID,
		"provider":       p.Provider,
		"email":          p.Email,
	}
	if p.HostedDomain != "" {
		leaves["hosted_domain"] = p.HostedDomain
	}
	if p.LoginIdentityID != "" {
		leaves["login_identity_id"] = p.LoginIdentityID
	}
	if p.LoginEmail != "" {
		leaves["login_email"] = p.LoginEmail
	}
	return leaves
}

// UserIdentityUnlinkedPayload is the typed v1 payload for user_identity.unlinked.
type UserIdentityUnlinkedPayload struct {
	TargetUserID           string
	UnlinkedIdentityID     string
	UnlinkedProvider       string
	UnlinkedEmail          string
	InvalidatedSessionMode string
	LoginIdentityID        string
	LoginEmail             string
}

func (p UserIdentityUnlinkedPayload) auditPayloadLeaves() map[string]any {
	leaves := map[string]any{
		"target_user_id":           p.TargetUserID,
		"unlinked_identity_id":     p.UnlinkedIdentityID,
		"unlinked_provider":        p.UnlinkedProvider,
		"unlinked_email":           p.UnlinkedEmail,
		"invalidated_session_mode": p.InvalidatedSessionMode,
	}
	if p.LoginIdentityID != "" {
		leaves["login_identity_id"] = p.LoginIdentityID
	}
	if p.LoginEmail != "" {
		leaves["login_email"] = p.LoginEmail
	}
	return leaves
}

// UserIdentityPrimaryChangedPayload is the typed v1 payload for user_identity.primary_changed.
type UserIdentityPrimaryChangedPayload struct {
	TargetUserID    string
	OldPrimaryID    string
	NewPrimaryID    string
	OldEmail        string
	NewEmail        string
	LoginIdentityID string
	LoginEmail      string
}

func (p UserIdentityPrimaryChangedPayload) auditPayloadLeaves() map[string]any {
	leaves := map[string]any{
		"target_user_id": p.TargetUserID,
		"new_primary_id": p.NewPrimaryID,
		"new_email":      p.NewEmail,
	}
	if p.OldPrimaryID != "" {
		leaves["old_primary_id"] = p.OldPrimaryID
	}
	if p.OldEmail != "" {
		leaves["old_email"] = p.OldEmail
	}
	if p.LoginIdentityID != "" {
		leaves["login_identity_id"] = p.LoginIdentityID
	}
	if p.LoginEmail != "" {
		leaves["login_email"] = p.LoginEmail
	}
	return leaves
}

// UserIdentityEventInput carries the common envelope metadata for a
// user_identity audit event.
type UserIdentityEventInput struct {
	TargetUserID string
	Principal    IdentityRef
	Request      *RequestRef
}

func buildUserIdentityEvent(ctx context.Context, action string, input UserIdentityEventInput, payload Payload) (EnvelopeV1, error) {
	operation, ok := OperationFromContext(ctx)
	if !ok {
		corrID := ""
		if input.Request != nil && input.Request.ID != "" {
			corrID = input.Request.ID
		} else {
			corrID = uuid.NewString()
		}
		var err error
		operation, err = NewOperationContext(corrID)
		if err != nil {
			return EnvelopeV1{}, err
		}
	}

	principal := input.Principal
	resource := ResourceRef{
		Kind:  UserIdentityResourceKind,
		ID:    input.TargetUserID,
		Scope: ResourceScopeSystem,
	}
	event := EnvelopeV1{
		SchemaVersion: SchemaVersion,
		EventID:       uuid.NewString(),
		OccurredAt:    time.Now().UTC(),
		Family:        UserIdentityFamily,
		Action:        action,
		Phase:         PhaseCommit,
		Outcome:       OutcomeSucceeded,
		Severity:      SeverityInfo,
		CorrelationID: operation.CorrelationID,
		Request:       input.Request,
		Principal:     &principal,
		Resource:      &resource,
		Payload:       payload,
	}
	if err := Validate(event); err != nil {
		return EnvelopeV1{}, err
	}
	return event, nil
}

// BuildUserIdentityLinkedEvent builds and validates a user_identity.linked audit envelope.
func BuildUserIdentityLinkedEvent(ctx context.Context, input UserIdentityEventInput, payload UserIdentityLinkedPayload) (EnvelopeV1, error) {
	return buildUserIdentityEvent(ctx, UserIdentityActionLinked, input, payload)
}

// BuildUserIdentityUnlinkedEvent builds and validates a user_identity.unlinked audit envelope.
func BuildUserIdentityUnlinkedEvent(ctx context.Context, input UserIdentityEventInput, payload UserIdentityUnlinkedPayload) (EnvelopeV1, error) {
	return buildUserIdentityEvent(ctx, UserIdentityActionUnlinked, input, payload)
}

// BuildUserIdentityPrimaryChangedEvent builds and validates a user_identity.primary_changed audit envelope.
func BuildUserIdentityPrimaryChangedEvent(ctx context.Context, input UserIdentityEventInput, payload UserIdentityPrimaryChangedPayload) (EnvelopeV1, error) {
	return buildUserIdentityEvent(ctx, UserIdentityActionPrimaryChanged, input, payload)
}

// UserMergePreviewedPayload is the typed v1 payload for user_identity.merge_previewed.
type UserMergePreviewedPayload struct {
	SourceUserID    string
	TargetUserID    string
	Mode            string
	PreviewHash     string
	ConflictCount   int
	LoginIdentityID string
	LoginEmail      string
}

func (p UserMergePreviewedPayload) auditPayloadLeaves() map[string]any {
	leaves := map[string]any{
		"source_user_id": p.SourceUserID,
		"target_user_id": p.TargetUserID,
		"mode":           p.Mode,
		"preview_hash":   p.PreviewHash,
		"conflict_count": p.ConflictCount,
	}
	if p.LoginIdentityID != "" {
		leaves["login_identity_id"] = p.LoginIdentityID
	}
	if p.LoginEmail != "" {
		leaves["login_email"] = p.LoginEmail
	}
	return leaves
}

// UserMergeCommittedPayload is the typed v1 payload for user_identity.merge_committed.
type UserMergeCommittedPayload struct {
	MergeID         string
	SourceUserID    string
	TargetUserID    string
	Mode            string
	PreviewHash     string
	ConflictCount   int
	AdminPromoted   bool
	LoginIdentityID string
	LoginEmail      string
}

func (p UserMergeCommittedPayload) auditPayloadLeaves() map[string]any {
	leaves := map[string]any{
		"merge_id":       p.MergeID,
		"source_user_id": p.SourceUserID,
		"target_user_id": p.TargetUserID,
		"mode":           p.Mode,
		"preview_hash":   p.PreviewHash,
		"conflict_count": p.ConflictCount,
		"admin_promoted": p.AdminPromoted,
	}
	if p.LoginIdentityID != "" {
		leaves["login_identity_id"] = p.LoginIdentityID
	}
	if p.LoginEmail != "" {
		leaves["login_email"] = p.LoginEmail
	}
	return leaves
}

// SelfServiceMergeSettingChangedPayload is the typed v1 payload for
// user_identity.self_service_merge_setting_changed.
type SelfServiceMergeSettingChangedPayload struct {
	Operation       string // "update" or "reset"
	PreviousAllowed bool
	NewAllowed      bool
	LoginIdentityID string
	LoginEmail      string
}

func (p SelfServiceMergeSettingChangedPayload) auditPayloadLeaves() map[string]any {
	leaves := map[string]any{
		"operation":        p.Operation,
		"previous_allowed": p.PreviousAllowed,
		"new_allowed":      p.NewAllowed,
	}
	if p.LoginIdentityID != "" {
		leaves["login_identity_id"] = p.LoginIdentityID
	}
	if p.LoginEmail != "" {
		leaves["login_email"] = p.LoginEmail
	}
	return leaves
}

// BuildUserMergePreviewedEvent builds and validates a user_identity.merge_previewed audit envelope.
func BuildUserMergePreviewedEvent(ctx context.Context, input UserIdentityEventInput, payload UserMergePreviewedPayload) (EnvelopeV1, error) {
	return buildUserIdentityEvent(ctx, UserIdentityActionMergePreviewed, input, payload)
}

// BuildUserMergeCommittedEvent builds and validates a user_identity.merge_committed audit envelope.
func BuildUserMergeCommittedEvent(ctx context.Context, input UserIdentityEventInput, payload UserMergeCommittedPayload) (EnvelopeV1, error) {
	return buildUserIdentityEvent(ctx, UserIdentityActionMergeCommitted, input, payload)
}

// BuildSelfServiceMergeSettingChangedEvent builds and validates a
// user_identity.self_service_merge_setting_changed audit envelope.
func BuildSelfServiceMergeSettingChangedEvent(ctx context.Context, input UserIdentityEventInput, payload SelfServiceMergeSettingChangedPayload) (EnvelopeV1, error) {
	return buildUserIdentityEvent(ctx, UserIdentityActionSelfServiceMergeSettingChanged, input, payload)
}
