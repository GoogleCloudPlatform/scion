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

package hub

import (
	"context"
	"time"
)

// GCPTokenEventType defines the type of GCP token event.
type GCPTokenEventType string

const (
	GCPTokenEventAccessToken   GCPTokenEventType = "gcp_access_token"
	GCPTokenEventIdentityToken GCPTokenEventType = "gcp_identity_token"
	GCPTokenEventMintSA        GCPTokenEventType = "gcp_mint_service_account"
	// GCPTokenEventWIBinding audits one Workload Identity grant made, or
	// skipped, at GCP service account mint.
	GCPTokenEventWIBinding GCPTokenEventType = "gcp_sa.wi_binding"
)

// GCPTokenEvent represents an auditable GCP token generation event.
type GCPTokenEvent struct {
	EventType           GCPTokenEventType `json:"eventType"`
	AgentID             string            `json:"agentId"`
	ProjectID           string            `json:"projectId"`
	ServiceAccountEmail string            `json:"serviceAccountEmail"`
	ServiceAccountID    string            `json:"serviceAccountId"`
	// Audience is the requested OIDC target audience for identity token
	// events (GCPTokenEventIdentityToken).
	Audience string `json:"audience,omitempty"`
	// Member is the IAM member of a Workload Identity binding event
	// (GCPTokenEventWIBinding), e.g. serviceAccount:<pool>[<ns>/<ksa>].
	Member     string    `json:"member,omitempty"`
	Success    bool      `json:"success"`
	FailReason string    `json:"failReason,omitempty"`
	Timestamp  time.Time `json:"timestamp"`
}

// GCSLinkFetchReason enumerates why a gs:// link fetch was allowed or denied.
// Exactly one is recorded per request, alongside Decision.
type GCSLinkFetchReason string

const (
	GCSLinkReasonFeatureOff         GCSLinkFetchReason = "feature_off"
	GCSLinkReasonNotUser            GCSLinkFetchReason = "not_user"
	GCSLinkReasonBadRequest         GCSLinkFetchReason = "bad_request"
	GCSLinkReasonRateLimited        GCSLinkFetchReason = "rate_limited"
	GCSLinkReasonMessageNotFound    GCSLinkFetchReason = "message_not_found"
	GCSLinkReasonMessageNotReadable GCSLinkFetchReason = "message_not_readable"
	GCSLinkReasonURINotInBody       GCSLinkFetchReason = "uri_not_in_body"
	GCSLinkReasonSenderNotAgent     GCSLinkFetchReason = "sender_not_agent"
	GCSLinkReasonNoSA               GCSLinkFetchReason = "no_sa"
	GCSLinkReasonSANotAdmissible    GCSLinkFetchReason = "sa_not_admissible"
	GCSLinkReasonSALookupFailed     GCSLinkFetchReason = "sa_lookup_failed"
	GCSLinkReasonSAUseNotAuthorized GCSLinkFetchReason = "sa_use_not_authorized"
	GCSLinkReasonNativeIdentity     GCSLinkFetchReason = "native_identity"
	GCSLinkReasonMintFailed         GCSLinkFetchReason = "mint_failed"
	GCSLinkReasonGCSNotFound        GCSLinkFetchReason = "gcs_not_found"
	GCSLinkReasonGCSDenied          GCSLinkFetchReason = "gcs_denied"
	GCSLinkReasonTooLarge           GCSLinkFetchReason = "too_large"
	GCSLinkReasonUpstreamError      GCSLinkFetchReason = "upstream_error"
	GCSLinkReasonOK                 GCSLinkFetchReason = "ok"
)

// GCSLinkFetchEvent is the single auditable event emitted for every
// GET /api/v1/gcs/object request, allow or deny. Fields not resolved by the time the request was
// denied (e.g. SAEmail before step 9) are left at their zero value.
type GCSLinkFetchEvent struct {
	ViewerUserID   string             `json:"viewerUserId"`
	MessageID      string             `json:"messageId"`
	ConversationID string             `json:"conversationId,omitempty"`
	SenderAgentID  string             `json:"senderAgentId,omitempty"`
	SAEmail        string             `json:"saEmail,omitempty"`
	Bucket         string             `json:"bucket,omitempty"`
	Object         string             `json:"object,omitempty"`
	Decision       string             `json:"decision"` // "allow" or "deny"
	Reason         GCSLinkFetchReason `json:"reason"`
	Status         int                `json:"status"`
	Bytes          int64              `json:"bytes,omitempty"`
	Generation     int64              `json:"generation,omitempty"`
	DurationMS     int64              `json:"durationMs"`
	Timestamp      time.Time          `json:"timestamp"`
}

// GCPAuditActor is the value-copy actor/credential snapshot recorded on
// GCPServiceAccountAuditEvent. It mirrors the four actor fields of hub's
// AuditActor so G3 does not depend on hub's unmoved AuditActor type.
type GCPAuditActor struct {
	PrincipalKind  string
	PrincipalID    string
	CredentialKind string
	CredentialID   string
}

// GCPTokenEventLogger is the narrow sink accepted by LogGCPTokenGeneration and
// LogGCPIdentityTokenGeneration. Both AuditLogger and GCPAuditSink satisfy it.
type GCPTokenEventLogger interface {
	LogGCPTokenEvent(ctx context.Context, event *GCPTokenEvent) error
}

// GCPAuditSink is the narrow audit boundary exposed to gcpService via
// gcpServiceDeps.Audit().
type GCPAuditSink interface {
	LogGCPTokenEvent(ctx context.Context, e *GCPTokenEvent) error
	LogGCSLinkFetchEvent(ctx context.Context, e *GCSLinkFetchEvent) error
	LogGCPServiceAccountEvent(ctx context.Context, e *GCPServiceAccountAuditEvent) error
	ActorFromContext(ctx context.Context) GCPAuditActor
}

// LogGCPTokenGeneration logs a GCP token generation event.
func LogGCPTokenGeneration(ctx context.Context, logger GCPTokenEventLogger, eventType GCPTokenEventType, agentID, projectID, saEmail, saID string, success bool, failReason string) {
	if logger == nil {
		return
	}

	event := &GCPTokenEvent{
		EventType:           eventType,
		AgentID:             agentID,
		ProjectID:           projectID,
		ServiceAccountEmail: saEmail,
		ServiceAccountID:    saID,
		Success:             success,
		FailReason:          failReason,
		Timestamp:           time.Now(),
	}

	_ = logger.LogGCPTokenEvent(ctx, event)
}

// LogGCPIdentityTokenGeneration logs a GCP OIDC identity token generation
// event, recording the requested audience without logging any token material.
func LogGCPIdentityTokenGeneration(ctx context.Context, logger GCPTokenEventLogger, agentID, projectID, saEmail, saID, audience string, success bool, failReason string) {
	if logger == nil {
		return
	}

	event := &GCPTokenEvent{
		EventType:           GCPTokenEventIdentityToken,
		AgentID:             agentID,
		ProjectID:           projectID,
		ServiceAccountEmail: saEmail,
		ServiceAccountID:    saID,
		Audience:            audience,
		Success:             success,
		FailReason:          failReason,
		Timestamp:           time.Now(),
	}

	_ = logger.LogGCPTokenEvent(ctx, event)
}
