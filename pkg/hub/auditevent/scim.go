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

package auditevent

import (
	"context"
	"slices"
	"time"

	"github.com/google/uuid"
)

// SCIMFamily is the audit family of SCIM 2.0 provisioning control-plane and
// data-plane security events (GoogleCloudPlatform/scion#6159).
const SCIMFamily = "scim"

// SCIM resource kinds declared by the SCIM family catalog entries.
const (
	SCIMResourceConfig = "scim_config"
	SCIMResourceToken  = "scim_token"
	SCIMResourceUser   = "user"
	SCIMResourceGroup  = "group"
)

// SCIMAction is one declared scim family action.
type SCIMAction string

const (
	SCIMActionAuthFailure    SCIMAction = "auth_failure"
	SCIMActionConfigUpdate   SCIMAction = "config_update"
	SCIMActionTokenCreate    SCIMAction = "token_create"
	SCIMActionTokenRevoke    SCIMAction = "token_revoke"
	SCIMActionTokenDelete    SCIMAction = "token_delete"
	SCIMActionUserProvision  SCIMAction = "user_provision"
	SCIMActionUserUpdate     SCIMAction = "user_update"
	SCIMActionUserDeactivate SCIMAction = "user_deactivate"
	SCIMActionUserDelete     SCIMAction = "user_delete"
	SCIMActionGroupSync      SCIMAction = "group_sync"
)

// SCIMFailureCode is the closed, classified reason of a SCIM bearer token
// authentication failure. No raw error text or token material ever enters a
// SCIM envelope.
type SCIMFailureCode string

const (
	SCIMFailureMissingCredentials SCIMFailureCode = "missing_credentials"
	SCIMFailureMalformed          SCIMFailureCode = "malformed"
	SCIMFailureInvalidToken       SCIMFailureCode = "invalid_token"
	SCIMFailureRevoked            SCIMFailureCode = "revoked"
	SCIMFailureExpired            SCIMFailureCode = "expired"
	SCIMFailureDisabled           SCIMFailureCode = "disabled"
	SCIMFailureRateLimited        SCIMFailureCode = "rate_limited"
	SCIMFailureOther              SCIMFailureCode = "other"
)

var scimFailureCodes = []SCIMFailureCode{
	SCIMFailureMissingCredentials,
	SCIMFailureMalformed,
	SCIMFailureInvalidToken,
	SCIMFailureRevoked,
	SCIMFailureExpired,
	SCIMFailureDisabled,
	SCIMFailureRateLimited,
	SCIMFailureOther,
}

// SCIMFailureCodes returns every declared SCIM failure code in catalog order.
func SCIMFailureCodes() []SCIMFailureCode {
	return append([]SCIMFailureCode(nil), scimFailureCodes...)
}

// SCIMProvisionOperation classifies how a SCIM user_provision succeeded.
type SCIMProvisionOperation string

const (
	SCIMProvisionCreate SCIMProvisionOperation = "create"
	SCIMProvisionAdopt  SCIMProvisionOperation = "adopt"
)

// SCIMDeleteMode classifies the configured mode applied on user_delete.
type SCIMDeleteMode string

const (
	SCIMDeleteModeSafeDelete SCIMDeleteMode = "safe_delete"
	SCIMDeleteModeDeactivate SCIMDeleteMode = "deactivate"
)

// SCIMGroupSyncOperation classifies the mutation applied on group_sync.
type SCIMGroupSyncOperation string

const (
	SCIMGroupSyncCreate SCIMGroupSyncOperation = "create"
	SCIMGroupSyncUpdate SCIMGroupSyncOperation = "update"
	SCIMGroupSyncPatch  SCIMGroupSyncOperation = "patch"
	SCIMGroupSyncDelete SCIMGroupSyncOperation = "delete"
)

var scimAllowedChangedFields = []string{
	"enabled",
	"default_role",
	"max_tokens",
	"token_max_expiry_days",
	"rate_limit_per_minute",
	"delete_mode",
}

func scimFailureCodeValues() []string {
	values := make([]string, len(scimFailureCodes))
	for i, code := range scimFailureCodes {
		values[i] = string(code)
	}
	return values
}

var (
	scimFailureCodeLeaf = PayloadLeafSchema{
		Name:          "failure_code",
		Type:          PayloadString,
		MaxBytes:      32,
		AllowedValues: scimFailureCodeValues(),
	}
	scimChangedFieldsLeaf = PayloadLeafSchema{
		Name:         "changed_fields",
		Type:         PayloadStringArray,
		MaxItems:     16,
		ItemMaxBytes: 32,
	}
	scimProvisionOperationLeaf = PayloadLeafSchema{
		Name:          "operation",
		Type:          PayloadString,
		MaxBytes:      16,
		AllowedValues: []string{string(SCIMProvisionCreate), string(SCIMProvisionAdopt)},
	}
	scimDeleteModeLeaf = PayloadLeafSchema{
		Name:          "delete_mode",
		Type:          PayloadString,
		MaxBytes:      16,
		AllowedValues: []string{string(SCIMDeleteModeSafeDelete), string(SCIMDeleteModeDeactivate)},
	}
	scimGroupSyncOperationLeaf = PayloadLeafSchema{
		Name:          "operation",
		Type:          PayloadString,
		MaxBytes:      16,
		AllowedValues: []string{string(SCIMGroupSyncCreate), string(SCIMGroupSyncUpdate), string(SCIMGroupSyncPatch), string(SCIMGroupSyncDelete)},
	}
	scimSystemScope    = []ResourceScopeSchema{{Scope: ResourceScopeSystem, ProjectID: ResourceProjectIDOmitted}}
	scimEnvelopeLeaves = []string{"schema_version", "event_id", "occurred_at", "family", "action", "phase", "outcome", "severity", "correlation_id"}
)

func scimEnvelopeLeavesWith(extra ...string) []string {
	return append(append([]string(nil), scimEnvelopeLeaves...), extra...)
}

// SCIMPayload is the exact sealed v1 payload for scim family events.
// It carries only closed enum values, canonicalized source IPs, and
// allowlisted config field names — never PII, free-form text, or secrets.
type SCIMPayload struct {
	FailureCode      SCIMFailureCode
	CredentialKind   string
	SourceIP         string
	SourceIPUnparsed bool
	ChangedFields    []string
	Operation        string
	DeleteMode       SCIMDeleteMode
}

func (p SCIMPayload) auditPayloadLeaves() map[string]any {
	leaves := map[string]any{}
	if p.FailureCode != "" {
		leaves["failure_code"] = string(p.FailureCode)
	}
	if p.CredentialKind != "" {
		leaves["credential_kind"] = p.CredentialKind
	}
	if p.SourceIP != "" {
		leaves["source_ip"] = p.SourceIP
	}
	if p.SourceIPUnparsed {
		leaves["source_ip_unparsed"] = "true"
	}
	if len(p.ChangedFields) > 0 {
		leaves["changed_fields"] = append([]string(nil), p.ChangedFields...)
	}
	if p.Operation != "" {
		leaves["operation"] = p.Operation
	}
	if p.DeleteMode != "" {
		leaves["delete_mode"] = string(p.DeleteMode)
	}
	return leaves
}

// SCIMEventInput holds the typed inputs of one scim family event. There is no
// free-form field: every value maps to a declared, bounded leaf.
type SCIMEventInput struct {
	Action SCIMAction
	// FailureCode is required for auth_failure and must be empty otherwise.
	FailureCode SCIMFailureCode
	// Principal is required for every authenticated SCIM action and must be
	// nil for auth_failure.
	Principal *IdentityRef
	// ResourceID identifies the affected SCIM resource (config key "scim",
	// token UUID, user UUID, or group UUID). Optional for auth_failure.
	ResourceID string
	// Credential is the validated request credential, if any.
	Credential *CredentialRef
	// CredentialUnrepresentable records a request credential that could not be
	// validated as a CredentialRef. Credential must then be nil.
	CredentialUnrepresentable bool
	// SourceIP is the raw client address; the builder canonicalizes it.
	SourceIP string
	// ChangedFields is config_update only; each entry must be an allowlisted
	// SCIM configuration field name.
	ChangedFields []string
	// ProvisionOperation is user_provision only.
	ProvisionOperation SCIMProvisionOperation
	// DeleteMode is user_delete only.
	DeleteMode SCIMDeleteMode
	// GroupSyncOperation is group_sync only.
	GroupSyncOperation SCIMGroupSyncOperation
	// RequestID is the current request's ID. It becomes request.id only when
	// it equals the operation's correlation ID.
	RequestID string
}

// BuildSCIMEvent builds and validates one scim family event. The correlation
// comes from the operation context on ctx; without one the build fails.
func BuildSCIMEvent(ctx context.Context, input SCIMEventInput) (EnvelopeV1, error) {
	operation, err := requireOperation(ctx)
	if err != nil {
		return EnvelopeV1{}, err
	}
	return buildSCIMEvent(operation, input, uuid.NewString(), time.Now().UTC())
}

func buildSCIMEvent(operation AuditOperationContext, input SCIMEventInput, eventID string, occurredAt time.Time) (EnvelopeV1, error) {
	event := EnvelopeV1{
		SchemaVersion: SchemaVersion,
		EventID:       eventID,
		OccurredAt:    occurredAt,
		Family:        SCIMFamily,
		Action:        string(input.Action),
		CorrelationID: operation.CorrelationID,
	}
	payload := SCIMPayload{
		FailureCode: input.FailureCode,
		DeleteMode:  input.DeleteMode,
	}

	var resourceKind string
	switch input.Action {
	case SCIMActionAuthFailure:
		event.Phase, event.Outcome, event.Severity = PhaseDecision, OutcomeDeny, SeverityWarning
		resourceKind = SCIMResourceToken
		if input.Principal != nil {
			return EnvelopeV1{}, invalid("principal", "must be omitted for the action")
		}
	case SCIMActionConfigUpdate:
		event.Phase, event.Outcome, event.Severity = PhaseCommit, OutcomeSucceeded, SeverityInfo
		resourceKind = SCIMResourceConfig
		if len(input.ChangedFields) > 0 {
			clean := make([]string, 0, len(input.ChangedFields))
			for _, f := range input.ChangedFields {
				if !slices.Contains(scimAllowedChangedFields, f) {
					return EnvelopeV1{}, invalid("payload.changed_fields", "must contain only declared SCIM config fields")
				}
				clean = append(clean, f)
			}
			payload.ChangedFields = clean
		}
	case SCIMActionTokenCreate, SCIMActionTokenRevoke, SCIMActionTokenDelete:
		event.Phase, event.Outcome, event.Severity = PhaseCommit, OutcomeSucceeded, SeverityInfo
		resourceKind = SCIMResourceToken
	case SCIMActionUserProvision:
		event.Phase, event.Outcome, event.Severity = PhaseCommit, OutcomeSucceeded, SeverityInfo
		resourceKind = SCIMResourceUser
		payload.Operation = string(input.ProvisionOperation)
	case SCIMActionUserUpdate, SCIMActionUserDeactivate:
		event.Phase, event.Outcome, event.Severity = PhaseCommit, OutcomeSucceeded, SeverityInfo
		resourceKind = SCIMResourceUser
	case SCIMActionUserDelete:
		event.Phase, event.Outcome, event.Severity = PhaseCommit, OutcomeSucceeded, SeverityInfo
		resourceKind = SCIMResourceUser
	case SCIMActionGroupSync:
		event.Phase, event.Outcome, event.Severity = PhaseCommit, OutcomeSucceeded, SeverityInfo
		resourceKind = SCIMResourceGroup
		payload.Operation = string(input.GroupSyncOperation)
	default:
		return EnvelopeV1{}, invalid("action", "must be a declared scim action")
	}

	if input.Action != SCIMActionAuthFailure && input.FailureCode != "" {
		return EnvelopeV1{}, invalid("payload", "contains an undeclared leaf")
	}
	if input.Action != SCIMActionConfigUpdate && len(input.ChangedFields) > 0 {
		return EnvelopeV1{}, invalid("payload", "contains an undeclared leaf")
	}
	if input.Action != SCIMActionUserProvision && input.ProvisionOperation != "" {
		return EnvelopeV1{}, invalid("payload", "contains an undeclared leaf")
	}
	if input.Action != SCIMActionUserDelete && input.DeleteMode != "" {
		return EnvelopeV1{}, invalid("payload", "contains an undeclared leaf")
	}
	if input.Action != SCIMActionGroupSync && input.GroupSyncOperation != "" {
		return EnvelopeV1{}, invalid("payload", "contains an undeclared leaf")
	}

	if input.Action == SCIMActionAuthFailure {
		if input.ResourceID != "" && validateBoundedString("resource.id", input.ResourceID, 128) == nil && !containsFormatRune(input.ResourceID) {
			event.Resource = &ResourceRef{Kind: resourceKind, ID: input.ResourceID, Scope: ResourceScopeSystem}
		}
	} else {
		event.Principal = cloneIdentity(input.Principal)
		if input.ResourceID != "" {
			event.Resource = &ResourceRef{Kind: resourceKind, ID: input.ResourceID, Scope: ResourceScopeSystem}
		}
	}

	if input.RequestID != "" && input.RequestID == operation.CorrelationID {
		event.Request = &RequestRef{ID: input.RequestID}
	}

	if input.CredentialUnrepresentable {
		if input.Credential != nil {
			return EnvelopeV1{}, invalid("credential", "must be omitted when unrepresentable")
		}
		payload.CredentialKind = CredentialKindUnrepresentable
	}
	event.Credential = cloneCredential(input.Credential)

	payload.SourceIP, payload.SourceIPUnparsed = canonicalSourceIP(input.SourceIP)

	event.Payload = payload
	if err := Validate(event); err != nil {
		return EnvelopeV1{}, err
	}
	return event, nil
}
