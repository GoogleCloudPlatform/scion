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
	"math/rand"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/util/logging"
)

type dryRunPreviewContextKey struct{}

// withDryRunPreview marks ctx as a side-effect-free dry-run preview (such as
// POST /triggers/simulate). Action Preauthorize/Authorize hooks honour
// isDryRunPreview(ctx) by skipping all audit writes, mutation-audit rows,
// scheduled-exec audit logs, and fire-time Warn/Info logs while returning the
// exact same authorization decision.
func withDryRunPreview(ctx context.Context) context.Context {
	return context.WithValue(ctx, dryRunPreviewContextKey{}, true)
}

func isDryRunPreview(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(dryRunPreviewContextKey{}).(bool)
	return v
}

// emitDecisionAudit builds and emits a decision audit record from a Decide call.
func (a *AuthzService) emitDecisionAudit(ctx context.Context, request AuthzRequest, decision Decision) {
	if isDryRunPreview(ctx) {
		return
	}
	// Sampling: always audit deny decisions; sample allow decisions, unless
	// either always-audit marker is set. AuthzRequest.AlwaysAudit is set by
	// the caller before evaluation; Decision.AlwaysAudit is set from inside
	// decide's body by a branch that only learns partway through evaluation
	// that this decision must not be sampled away (e.g. G's delegated-agent
	// branch, routed on identity kind after principal/credential
	// derivation). Either one forces an allow decision to be audited too.
	alwaysAudit := request.AlwaysAudit || decision.AlwaysAudit
	if decision.Allowed && !alwaysAudit && a.DecisionAuditSampleRate < 1.0 {
		if rand.Float64() >= a.DecisionAuditSampleRate {
			return
		}
	}

	record := BuildDecisionAuditRecord(ctx, request, decision)
	record.Sampled = a.DecisionAuditSampleRate < 1.0

	a.decisionAuditEmitter.EmitDecisionAudit(ctx, record)
}

// emitAgentDelegationDecision writes decision through Decide's audit exit
// (the same sampling rule and record builder), for a delegated decision
// made outside Decide.
func (a *AuthzService) emitAgentDelegationDecision(ctx context.Context, request AuthzRequest, decision Decision) {
	if a.decisionAuditEmitter != nil {
		a.emitDecisionAudit(ctx, request, decision)
	}
}

// BuildDecisionAuditRecord builds a *store.DecisionAuditRecord from an
// AuthzRequest/Decision pair, without emitting it or applying sampling. It is
// exported so non-Decide decision-audit paths (e.g. G's aggregated
// list-filter record) can produce schema-consistent records through the same
// field mapping Decide uses, instead of hand-assembling
// store.DecisionAuditRecord themselves. Sampled defaults to false; callers
// that go through Decide's sampling policy should set it explicitly, as
// emitDecisionAudit does.
func BuildDecisionAuditRecord(ctx context.Context, request AuthzRequest, decision Decision) *store.DecisionAuditRecord {
	result := "deny"
	if decision.Allowed {
		result = "allow"
	}

	// On a decorated Decision, PrincipalID is the principal ID Decide
	// evaluated, including an empty ID for an identity that derived none.
	// request.Principal.ID, the caller-supplied AuthzRequest field, is used
	// only for an undecorated Decision (e.g. a non-Decide caller of this
	// function that built a Decision by hand).
	principalID := decision.PrincipalID
	if !decision.principalDecorated {
		principalID = request.Principal.ID
	}

	record := &store.DecisionAuditRecord{
		Timestamp:      time.Now(),
		PrincipalKind:  string(decision.PrincipalKind),
		PrincipalID:    principalID,
		CredentialID:   decision.CredentialID,
		CredentialType: decision.CredentialKind,
		ResourceType:   request.Resource.Type,
		ResourceID:     request.Resource.ID,
		Permission:     string(request.Action),
		PermissionID:   decision.PermissionID,
		Result:         result,
		Reason:         decision.Reason,
		MatchedPolicy:  decision.MatchedPolicy,
		MatchedGrant:   decision.MatchedGrant,
		PolicyID:       decision.BindingID,
		CorrelationID:  logging.RequestIDFromContext(ctx),
		DeniedBy:       string(decision.DeniedBy),

		ResourceParentType:     request.Resource.ParentType,
		ResourceParentID:       request.Resource.ParentID,
		ResourceAncestryLen:    len(request.Resource.Ancestry),
		ResourceScopeKind:      request.Resource.ScopeKind,
		ResourceScopeUserIDSet: request.Resource.ScopeUserID != "",
	}

	if route := routeFromContext(ctx); route != "" {
		record.Route = route
	}

	if decoration, ok := CredentialDecorationFromContext(ctx); ok {
		record.CredentialName = sanitizeForLog(decoration.TokenName, uatMaxNameBytes)
		record.CredentialBoundaryKind = decoration.Boundary.Kind
		record.CredentialBoundaryProjectID = decoration.Boundary.ProjectID
		record.CredentialLabels = boundedLabelsJSON(decoration.Labels)
	}

	if ec, ok := ExecutorContextFromContext(ctx); ok {
		record.ExecutorKind = ec.Kind
		record.ExecutorID = ec.ID
	}

	record.SessionMode = viewAsMemberSessionModeFor(ctx, principalID)

	return record
}
