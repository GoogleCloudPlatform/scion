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

package authz

import (
	"context"
	"encoding/json"
	"math/rand"
	"sort"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubdeps"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/util/logging"
)

type dryRunPreviewContextKey struct{}

// WithDryRunPreview marks ctx as a side-effect-free dry-run preview (such as
// POST /triggers/simulate). Action Preauthorize/Authorize hooks honour
// IsDryRunPreview(ctx) by skipping all audit writes, mutation-audit rows,
// scheduled-exec audit logs, and fire-time Warn/Info logs while returning the
// exact same authorization decision.
func WithDryRunPreview(ctx context.Context) context.Context {
	return context.WithValue(ctx, dryRunPreviewContextKey{}, true)
}

func IsDryRunPreview(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(dryRunPreviewContextKey{}).(bool)
	return v
}

// EmitDecisionAudit builds and emits a decision audit record from a Decide call.
func (a *AuthzService) EmitDecisionAudit(ctx context.Context, request AuthzRequest, decision Decision) {
	if IsDryRunPreview(ctx) {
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

	record := BuildDecisionAuditRecordWith(ctx, a.callers, request, decision)
	record.Sampled = a.DecisionAuditSampleRate < 1.0

	a.decisionAuditEmitter.EmitDecisionAudit(ctx, record)
}

// EmitAgentDelegationDecision writes decision through Decide's audit exit
// (the same sampling rule and record builder), for a delegated decision
// made outside Decide.
func (a *AuthzService) EmitAgentDelegationDecision(ctx context.Context, request AuthzRequest, decision Decision) {
	if a.decisionAuditEmitter != nil {
		a.EmitDecisionAudit(ctx, request, decision)
	}
}

// BuildDecisionAuditRecordWith builds a *store.DecisionAuditRecord from an
// AuthzRequest/Decision pair using callers for route and view-as-member
// metadata, without emitting it or applying sampling. A nil callers seam leaves
// Route and SessionMode empty (fail closed).
func BuildDecisionAuditRecordWith(ctx context.Context, callers hubdeps.Callers, request AuthzRequest, decision Decision) *store.DecisionAuditRecord {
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

	if callers != nil {
		if route := callers.Route(ctx); route != "" {
			record.Route = route
		}
	}

	if decoration, ok := CredentialDecorationFromContext(ctx); ok {
		record.CredentialName = principal.SanitizeForLog(decoration.TokenName, principal.UatMaxNameBytes)
		record.CredentialBoundaryKind = decoration.Boundary.Kind
		record.CredentialBoundaryProjectID = decoration.Boundary.ProjectID
		record.CredentialLabels = BoundedLabelsJSON(decoration.Labels)
	}

	if ec, ok := principal.ExecutorContextFromContext(ctx); ok {
		record.ExecutorKind = ec.Kind
		record.ExecutorID = ec.ID
	}

	if callers != nil {
		if uid, ok := callers.ViewAsMember(ctx); ok && (principalID == "" || principalID == uid) {
			record.SessionMode = "view_as_member"
		}
	}

	return record
}

// CredentialDecorationFromContext returns the descriptive credential
// decoration recorded on the request's CredentialContext, if any. It always
// returns a deep copy (see clone) so callers cannot mutate shared state.
func CredentialDecorationFromContext(ctx context.Context) (principal.CredentialDecoration, bool) {
	cc := principal.GetCredentialContextFromContext(ctx)
	if cc.Decoration == nil {
		return principal.CredentialDecoration{}, false
	}
	return cc.Decoration.Clone(), true
}

// MaxAuditLabelsBytes is the plan's bound on the serialized credential_labels
// JSON column on both mutation_audit_records and decision_audit_records.
const MaxAuditLabelsBytes = 1024

// AuditLabelsTruncatedMarker is the fixed key added whenever any source
// label was dropped because of the entry-count cap, the byte cap, or a
// post-sanitization key collision. Because it starts with "_", it is never
// accepted as a user-supplied label key by validateUATLabels, so it cannot
// collide with a valid label.
const AuditLabelsTruncatedMarker = "_truncated"

// BoundedLabelsJSON serializes credential decoration labels into a
// deterministic, bounded JSON object for audit storage (E.2). Every key and
// value is sanitized defensively even when labels came from a validated UAT
// row, so a malformed or unvalidated row can never leak control characters
// or unbounded text into an audit column.
//
// The result is capped at uatMaxLabelCount entries (sorted by key, so the
// selection is deterministic) and at MaxAuditLabelsBytes total — JSON
// escaping (e.g. a literal `<` becomes the six-byte escape sequence
// `\u003c`) can widen sanitized content past the per-field
// caps' sum, so the byte cap is a real path, not a defensive no-op. If
// entries are dropped by either cap, AuditLabelsTruncatedMarker is set,
// so the output is always valid, bounded, unambiguously-marked JSON.
func BoundedLabelsJSON(labels map[string]string) string {
	if len(labels) == 0 {
		return ""
	}
	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	countTruncated := len(keys) > principal.UatMaxLabelCount
	if countTruncated {
		keys = keys[:principal.UatMaxLabelCount]
	}

	build := func(keys []string, truncated bool) (string, bool) {
		out := make(map[string]string, len(keys)+1)
		for _, k := range keys {
			renderKey := k
			if !principal.IsValidLabelKeyShape(k) {
				renderKey = principal.SanitizeForLog(k, principal.UatMaxLabelKeyBytes)
			}
			// A source key must never be able to render as the marker key:
			// that would let issuer-supplied content spoof a truncation
			// state that did not occur.
			if renderKey == AuditLabelsTruncatedMarker {
				renderKey = renderKey + "_key"
			}
			// Two distinct source keys can sanitize or get renamed to the
			// same renderKey (for example two differently-invalid keys that
			// both sanitize to the same replacement string, or a legacy key
			// literally named "_truncated" colliding with another key
			// already renamed to "_truncated_key"). Overwriting silently
			// would lose one entry with no sign it happened, so a collision
			// is treated as a dropped entry instead.
			if _, exists := out[renderKey]; exists {
				truncated = true
				continue
			}
			out[renderKey] = principal.SanitizeForLog(labels[k], principal.UatMaxLabelValueBytes)
		}
		if truncated {
			out[AuditLabelsTruncatedMarker] = "true"
		}
		b, err := json.Marshal(out)
		if err != nil {
			return "", false
		}
		return string(b), len(b) <= MaxAuditLabelsBytes
	}

	if out, ok := build(keys, countTruncated); ok {
		return out
	}
	for len(keys) > 0 {
		keys = keys[:len(keys)-1]
		if out, ok := build(keys, true); ok {
			return out
		}
	}
	out, _ := build(nil, true)
	return out
}
