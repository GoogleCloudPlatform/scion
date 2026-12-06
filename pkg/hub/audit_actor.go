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

	"github.com/GoogleCloudPlatform/scion/pkg/hub/authctx"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/util/logging"
)

// ---------------------------------------------------------------------------
// Every mutation-audit writer builds its actor/credential/correlation
// snapshot through auditActorFromContext and applies it with ApplyActor, so
// the extraction logic and the fields it populates exist in exactly one
// place.
// ---------------------------------------------------------------------------

// AuditActor is the consolidated actor/credential/correlation snapshot
// recorded on a mutation audit record. It mirrors (and, via ApplyActor, feeds
// directly into) the actor-shaped fields of store.MutationAuditRecord.
type AuditActor struct {
	PrincipalKind  string
	PrincipalID    string
	CredentialKind string
	CredentialID   string

	// CredentialName/CredentialBoundaryKind/CredentialBoundaryProjectID/
	// CredentialLabels are E.1's descriptive decoration, snapshotted at audit
	// time (not a reference — see plan §3.2 "audits outlive tokens"). Empty
	// for credentials E.1 does not decorate (non-UAT).
	CredentialName              string
	CredentialBoundaryKind      string
	CredentialBoundaryProjectID string
	CredentialLabels            string // bounded JSON object, "" when absent

	// CorrelationID is the request ID shared with the request log and
	// decision audit for the same request (plan §3.1(4)).
	CorrelationID string

	// ExecutorKind/ExecutorID identify what is currently executing, as
	// distinct from the initiating principal/credential above (plan §3.5).
	// Empty for an ordinary live request.
	ExecutorKind string
	ExecutorID   string

	// SessionMode marks a mutation made while the caller's web session was
	// operating in a restricted session mode (e.g. "view_as_member",
	// ptone/scion#8648). Empty for ordinary sessions.
	SessionMode string
}

// auditActorFromContext builds the actor/credential/correlation snapshot for
// mutation audit from request context. This is the single extraction point
// plan §3.3 names; every mutation-audit writer reaches it through
// ApplyActor.
func auditActorFromContext(ctx context.Context) AuditActor {
	var actor AuditActor

	if identity := GetIdentityFromContext(ctx); identity != nil {
		actor.PrincipalKind = identity.Type()
		actor.PrincipalID = identity.ID()
	} else if scimTok, ok := authctx.SCIMToken(ctx); ok {
		actor.PrincipalKind = "system"
		actor.PrincipalID = "scim:" + scimTok.ID
	}

	cred := GetCredentialContextFromContext(ctx)
	if cred.Kind != "" {
		actor.CredentialKind = string(cred.Kind)
		actor.CredentialID = cred.ID
	} else if scimTok, ok := authctx.SCIMToken(ctx); ok {
		actor.CredentialKind = string(CredentialKindSCIM)
		actor.CredentialID = scimTok.ID
	}
	if cred.Decoration != nil {
		actor.CredentialName = sanitizeForLog(cred.Decoration.TokenName, uatMaxNameBytes)
		actor.CredentialBoundaryKind = cred.Decoration.Boundary.Kind
		actor.CredentialBoundaryProjectID = cred.Decoration.Boundary.ProjectID
		actor.CredentialLabels = boundedLabelsJSON(cred.Decoration.Labels)
	}

	actor.CorrelationID = logging.RequestIDFromContext(ctx)

	// Admin-kind test identities (ptone/scion#4240): every mutation under
	// one is labelled with its issuance facts (kind, issuer, the issuer's
	// credential ID, issuance ID, purpose hash) and correlated as
	// issuance_id:request_id. The facts come only from the row the JWT row
	// block read (contextWithTestAdminActor). Such a session carries no
	// credential decoration, so the labels never replace token labels.
	if ta, ok := testAdminActorFromContext(ctx); ok {
		if actor.CredentialLabels == "" {
			actor.CredentialLabels = ta.labels()
		}
		if ta.IssuanceID != "" {
			actor.CorrelationID = ta.IssuanceID + ":" + actor.CorrelationID
		}
	}

	if ec, ok := ExecutorContextFromContext(ctx); ok {
		actor.ExecutorKind = ec.Kind
		actor.ExecutorID = ec.ID
	}

	actor.SessionMode = viewAsMemberSessionModeFor(ctx, actor.PrincipalID)

	// INTEGRATION POINT (D.1 broker on-behalf-of, not yet landed — see the
	// E.2a handoff): D.1's shared hub-attested broker OBO context path will
	// add an identity.go accessor BrokerOnBehalfOfFromContext(ctx)
	// (BrokerOnBehalfOf, bool), set only by the shared broker-auth helper
	// (contextWithBrokerOnBehalfOf, unexported, no request-header path).
	// When present, PrincipalKind/PrincipalID above are already correct (the
	// effective user, still read from GetIdentityFromContext) and
	// CredentialKind/CredentialID above are already the broker's own
	// credential (GetCredentialContextFromContext, Kind "broker") — but that
	// conflates "whose action is this" with "which credential carried it."
	// Once BrokerOnBehalfOfFromContext exists, add a SEPARATE
	// BrokerActorID/BrokerCredentialID pair to AuditActor (and the matching
	// mutation-audit columns) sourced from it, rather than overwriting
	// PrincipalID/CredentialID — the effective user must never be replaced
	// by or merged with the broker's own identity. Do not adopt the name
	// above before D.1 lands it; confirm the final shape with pat-d-lead
	// first.

	return actor
}

// ApplyActor copies the AuditActor snapshot onto a MutationAuditRecord's
// actor/credential/correlation/executor fields, filling only fields the
// caller has not already set explicitly. This preserves existing callers
// that pre-populate specific actor fields (e.g. attributing a mutation to a
// resource's original creator rather than the live request's identity).
//
// Principal and credential are treated as one unit, not filled field by
// field: the credential fields (ID, type, name, boundary, labels) are filled
// only when this call also filled the principal, or when a caller-preset
// principal is exactly this AuditActor's own principal. Otherwise a caller
// that presets the principal to someone other than the live request's actor
// would still inherit the ambient request credential's ID, name, boundary,
// and labels — a record naming principal A with principal B's credential.
// CorrelationID and Executor* are independent of principal/credential and
// are always filled when empty.
func (a AuditActor) ApplyActor(record *store.MutationAuditRecord) {
	principalPreset := record.ActorPrincipalKind != "" || record.ActorPrincipalID != ""
	principalMatchesActor := record.ActorPrincipalKind == a.PrincipalKind && record.ActorPrincipalID == a.PrincipalID

	if record.ActorPrincipalKind == "" {
		record.ActorPrincipalKind = a.PrincipalKind
	}
	if record.ActorPrincipalID == "" {
		record.ActorPrincipalID = a.PrincipalID
	}

	if !principalPreset || principalMatchesActor {
		if record.ActorCredentialID == "" {
			record.ActorCredentialID = a.CredentialID
		}
		if record.ActorCredentialType == "" {
			record.ActorCredentialType = a.CredentialKind
		}
		if record.CredentialName == "" {
			record.CredentialName = a.CredentialName
		}
		if record.CredentialBoundaryKind == "" {
			record.CredentialBoundaryKind = a.CredentialBoundaryKind
		}
		if record.CredentialBoundaryProjectID == "" {
			record.CredentialBoundaryProjectID = a.CredentialBoundaryProjectID
		}
		if record.CredentialLabels == "" {
			record.CredentialLabels = a.CredentialLabels
		}
		if record.SessionMode == "" {
			record.SessionMode = a.SessionMode
		}
	}

	if record.CorrelationID == "" {
		record.CorrelationID = a.CorrelationID
	}
	if record.ExecutorKind == "" {
		record.ExecutorKind = a.ExecutorKind
	}
	if record.ExecutorID == "" {
		record.ExecutorID = a.ExecutorID
	}
}

// maxAuditLabelsBytes, auditLabelsTruncatedMarker, and boundedLabelsJSON live
// in authz_decision_audit.go.
