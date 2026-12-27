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

package mcpoauth

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
)

type scopeValidationError struct {
	reason RefusalReason
	msg    string
}

func (e *scopeValidationError) Error() string { return e.msg }

func newScopeError(reason RefusalReason, format string, args ...any) error {
	return &scopeValidationError{
		reason: reason,
		msg:    fmt.Sprintf(format, args...),
	}
}

func scopeErrorReason(err error) RefusalReason {
	var se *scopeValidationError
	if errors.As(err, &se) {
		return sanitizeRefusalReason(se.reason)
	}
	return refusalReasonUnknown
}

const (
	// ScopeMessagingRead grants read-only MCP messaging access.
	ScopeMessagingRead = "mcp:messaging:read"
	// ScopeMessaging grants full MCP messaging access (read + send).
	ScopeMessaging = "mcp:messaging"
	// ScopeArtifactRead grants read-only access to permitted artifacts and
	// interactive app previews (sole selector: artifact:read).
	ScopeArtifactRead = "mcp:artifact:read"
	// ScopeArtifactInvoke grants interactive artifact app action invocation
	// and viewer-scoped request history/wait (sole selector: artifact_app:invoke).
	// Must always be paired with ScopeArtifactRead; never grants general messaging.
	ScopeArtifactInvoke = "mcp:artifact:invoke"
)

var (
	messagingReadSelectors = []string{
		"project:read",
		"project:list",
		"agent:read",
		"agent:list",
		"inbox:read",
	}
	messagingWriteSelectors = []string{
		"project:read",
		"project:list",
		"agent:read",
		"agent:list",
		"inbox:read",
		"agent:message",
		"inbox:write",
	}
	artifactReadSelectors = []string{
		"artifact:read",
	}
	artifactInvokeSelectors = []string{
		"artifact_app:invoke",
	}

	// allKnownScopes defines the canonical order of all recognized OAuth scope
	// names, kept separate from currently advertised scopes so existing grants
	// remain recognizable during refresh/rollback even when a feature flag is off.
	allKnownScopes = []string{
		ScopeMessagingRead,
		ScopeMessaging,
		ScopeArtifactRead,
		ScopeArtifactInvoke,
	}
)

// SupportedScopes returns the baseline list of OAuth scopes advertised when
// optional feature-gated scopes are disabled.
func SupportedScopes() []string {
	return SupportedScopesFor(false)
}

// SupportedScopesFor returns the canonical list of OAuth scopes advertised in
// RFC 9728 PRM and RFC 8414 AS metadata for the given feature-flag state.
func SupportedScopesFor(artifactsAppsEnabled bool) []string {
	if artifactsAppsEnabled {
		return []string{ScopeMessagingRead, ScopeMessaging, ScopeArtifactRead, ScopeArtifactInvoke}
	}
	return []string{ScopeMessagingRead, ScopeMessaging}
}

func isKnownScope(scope string) bool {
	return scope == ScopeMessagingRead || scope == ScopeMessaging || scope == ScopeArtifactRead || scope == ScopeArtifactInvoke
}

func isAdvertisedScope(scope string, artifactsAppsEnabled bool) bool {
	switch scope {
	case ScopeMessagingRead, ScopeMessaging:
		return true
	case ScopeArtifactRead, ScopeArtifactInvoke:
		return artifactsAppsEnabled
	default:
		return false
	}
}

// HasArtifactAppsScope reports whether scopes includes any scope gated on
// hub.artifacts_apps (mcp:artifact:read or mcp:artifact:invoke).
func HasArtifactAppsScope(scopes []string) bool {
	return slices.Contains(scopes, ScopeArtifactRead) || slices.Contains(scopes, ScopeArtifactInvoke)
}

// HasUnpairedArtifactInvoke reports whether scopes includes mcp:artifact:invoke
// without its required companion scope mcp:artifact:read.
func HasUnpairedArtifactInvoke(scopes []string) bool {
	return slices.Contains(scopes, ScopeArtifactInvoke) && !slices.Contains(scopes, ScopeArtifactRead)
}

// FilterNonArtifactAppsScopes returns the subset of scopes that do not depend
// on hub.artifacts_apps, preserving canonical order.
func FilterNonArtifactAppsScopes(scopes []string) []string {
	var out []string
	for _, s := range scopes {
		if s == ScopeArtifactRead || s == ScopeArtifactInvoke {
			continue
		}
		if isKnownScope(s) {
			out = append(out, s)
		}
	}
	return out
}

// IntersectCeiling returns the intersection of two valid CeilingVersionV1
// ceilings (permissions allowed by both a and b).
func IntersectCeiling(a, b permissions.FrozenPermissionCeiling) permissions.FrozenPermissionCeiling {
	if a.Version != permissions.CeilingVersionV1 || b.Version != permissions.CeilingVersionV1 {
		return permissions.FrozenPermissionCeiling{Version: permissions.CeilingVersionV1, PermissionIDs: []string{}}
	}
	out := make([]string, 0, len(a.PermissionIDs))
	for _, permID := range a.PermissionIDs {
		if b.Allows(permID) {
			out = append(out, permID)
		}
	}
	return permissions.FrozenPermissionCeiling{
		Version:       permissions.CeilingVersionV1,
		PermissionIDs: out,
	}
}

// FilterRegisteredScopes parses an optional space-delimited scope string from
// DCR or CIMD client registration metadata (RFC 7591 §2). An empty string
// returns (nil, false), meaning no client-level scope ceiling was registered.
// When non-empty, only recognized and currently advertised Scion scope names
// are kept in canonical order (unpaired mcp:artifact:invoke without
// mcp:artifact:read is dropped), and foreign/unadvertised tokens are ignored,
// with restricted=true so callers never treat an empty intersection as
// unrestricted. Registration alone never grants access; user consent is still
// required for every scope.
func FilterRegisteredScopes(raw string, artifactsAppsEnabled bool) (scopes []string, restricted bool) {
	fields := strings.Fields(raw)
	if len(fields) == 0 {
		return nil, false
	}
	seen := make(map[string]bool, len(fields))
	for _, s := range fields {
		if isAdvertisedScope(s, artifactsAppsEnabled) {
			seen[s] = true
		}
	}
	if seen[ScopeArtifactInvoke] && !seen[ScopeArtifactRead] {
		delete(seen, ScopeArtifactInvoke)
	}
	supported := SupportedScopesFor(artifactsAppsEnabled)
	out := make([]string, 0, len(seen))
	for _, canonical := range supported {
		if seen[canonical] {
			out = append(out, canonical)
		}
	}
	return out, true
}

// ValidateAndNormalizeScopes parses a space-delimited OAuth scope string with
// optional feature-gated scopes disabled.
func ValidateAndNormalizeScopes(raw string, allowedScopes []string) ([]string, error) {
	return ValidateAndNormalizeScopesFor(raw, allowedScopes, false)
}

// ValidateAndNormalizeScopesFor parses a space-delimited OAuth scope string and
// verifies every requested scope is currently supported and permitted by
// allowedScopes (if non-empty).
func ValidateAndNormalizeScopesFor(raw string, allowedScopes []string, artifactsAppsEnabled bool) ([]string, error) {
	return ValidateAndNormalizeScopesWithPolicy(raw, raw != "", allowedScopes, len(allowedScopes) > 0, artifactsAppsEnabled)
}

// ValidateAndNormalizeScopesWithPolicy parses a space-delimited OAuth scope
// string and enforces client scope ceilings and feature-flag gating.
//
// When explicit is true (the client supplied a scope query parameter) and raw
// contains no scope tokens (e.g., blank or whitespace-only), an error is
// returned rather than falling back to the omitted-scope default.
//
// When explicit is false and raw is empty (omitted scope on fresh
// authorization):
//   - If client policy restricts scopes and forbids mcp:messaging (including an
//     empty intersection from scopeRestricted=true with len(allowedScopes)==0),
//     an explicit allowed scope request is required (returns an error rather
//     than inferring broader access).
//   - Otherwise, starts with mcp:messaging and adds mcp:artifact:read when
//     artifactsAppsEnabled is true and client policy permits it.
//
// When raw contains explicit scopes, only the explicitly requested scopes are
// validated and returned; mcp:artifact:read is never appended.
func ValidateAndNormalizeScopesWithPolicy(raw string, explicit bool, allowedScopes []string, scopeRestricted bool, artifactsAppsEnabled bool) ([]string, error) {
	var allowedSet map[string]bool
	if scopeRestricted || len(allowedScopes) > 0 {
		allowedSet = make(map[string]bool, len(allowedScopes))
		for _, s := range allowedScopes {
			allowedSet[s] = true
		}
	}

	fields := strings.Fields(raw)
	if len(fields) == 0 {
		if explicit {
			return nil, newScopeError(RefusalReasonEmptyScope, "scope parameter must not be empty")
		}
		if allowedSet != nil && !allowedSet[ScopeMessaging] {
			return nil, newScopeError(RefusalReasonIneligibleClient, "scope %q is not allowed for this client", ScopeMessaging)
		}
		fields = []string{ScopeMessaging}
		if artifactsAppsEnabled && (allowedSet == nil || allowedSet[ScopeArtifactRead]) {
			fields = append(fields, ScopeArtifactRead)
		}
	}

	seen := make(map[string]bool, len(fields))
	for _, s := range fields {
		if !isAdvertisedScope(s, artifactsAppsEnabled) {
			if isKnownScope(s) {
				return nil, newScopeError(RefusalReasonFeatureDisabled, "unsupported scope %q", s)
			}
			return nil, newScopeError(RefusalReasonUnknownScope, "unsupported scope %q", s)
		}
		if allowedSet != nil && !allowedSet[s] {
			return nil, newScopeError(RefusalReasonIneligibleClient, "scope %q is not allowed for this client", s)
		}
		seen[s] = true
	}
	if seen[ScopeArtifactInvoke] && !seen[ScopeArtifactRead] {
		return nil, newScopeError(RefusalReasonScopeDependency, "scope %q requires %q", ScopeArtifactInvoke, ScopeArtifactRead)
	}

	out := make([]string, 0, len(seen))
	for _, canonical := range SupportedScopesFor(artifactsAppsEnabled) {
		if seen[canonical] {
			out = append(out, canonical)
		}
	}
	return out, nil
}

// ResolveRefreshScopes resolves the optional space-delimited scope parameter
// for a grant_type=refresh_token request against grantScopes. When raw is
// empty, grantScopes are preserved verbatim (in canonical order). When raw is
// non-empty, every requested scope must be a recognized scope and permitted by
// grantScopes (allowing down-scoping from mcp:messaging to mcp:messaging:read
// or dropping scopes from a multi-scope grant, while rejecting up-scoping or
// unknown scopes). Recognition of stored scope names is intentionally decoupled
// from currently advertised scopes so rollbacks never break existing grants.
func ResolveRefreshScopes(raw string, grantScopes []string) ([]string, error) {
	if HasUnpairedArtifactInvoke(grantScopes) {
		return nil, newScopeError(RefusalReasonScopeDependency, "grant contains unpaired scope %q without %q", ScopeArtifactInvoke, ScopeArtifactRead)
	}
	allowed := make(map[string]bool, len(grantScopes)+1)
	for _, s := range grantScopes {
		if !isKnownScope(s) {
			return nil, newScopeError(RefusalReasonUnknownScope, "grant contains unsupported scope %q", s)
		}
		allowed[s] = true
		if s == ScopeMessaging {
			allowed[ScopeMessagingRead] = true
		}
	}
	if len(allowed) == 0 {
		return nil, newScopeError(RefusalReasonEmptyScope, "grant has no valid scopes")
	}

	fields := strings.Fields(raw)
	if len(fields) == 0 {
		out := make([]string, 0, len(grantScopes))
		grantSet := make(map[string]bool, len(grantScopes))
		for _, s := range grantScopes {
			grantSet[s] = true
		}
		for _, canonical := range allKnownScopes {
			if grantSet[canonical] {
				out = append(out, canonical)
			}
		}
		return out, nil
	}

	seen := make(map[string]bool, len(fields))
	for _, s := range fields {
		if !isKnownScope(s) {
			return nil, newScopeError(RefusalReasonUnknownScope, "unsupported scope %q", s)
		}
		if !allowed[s] {
			return nil, newScopeError(RefusalReasonScopeEscalation, "requested scope %q exceeds granted scopes", s)
		}
		seen[s] = true
	}
	if seen[ScopeArtifactInvoke] && !seen[ScopeArtifactRead] {
		return nil, newScopeError(RefusalReasonScopeDependency, "scope %q requires %q", ScopeArtifactInvoke, ScopeArtifactRead)
	}

	out := make([]string, 0, len(seen))
	for _, canonical := range allKnownScopes {
		if seen[canonical] {
			out = append(out, canonical)
		}
	}
	return out, nil
}

// CeilingForScopes computes the frozen CeilingVersionV1 permission ceiling for
// a validated set of OAuth scopes.
func CeilingForScopes(scopes []string) (permissions.FrozenPermissionCeiling, bool) {
	if len(scopes) == 0 || HasUnpairedArtifactInvoke(scopes) {
		return permissions.FrozenPermissionCeiling{}, false
	}
	seen := make(map[string]bool)
	selectors := make([]string, 0, len(messagingWriteSelectors)+len(artifactReadSelectors)+len(artifactInvokeSelectors))
	addAll := func(items []string) {
		for _, item := range items {
			if !seen[item] {
				seen[item] = true
				selectors = append(selectors, item)
			}
		}
	}
	for _, sc := range scopes {
		switch sc {
		case ScopeMessagingRead:
			addAll(messagingReadSelectors)
		case ScopeMessaging:
			addAll(messagingWriteSelectors)
		case ScopeArtifactRead:
			addAll(artifactReadSelectors)
		case ScopeArtifactInvoke:
			addAll(artifactInvokeSelectors)
		default:
			return permissions.FrozenPermissionCeiling{}, false
		}
	}
	return permissions.BuildCeilingFromSelectors(selectors)
}

// CeilingAllowsAll reports whether parent is a valid CeilingVersionV1 ceiling
// that permits every permission ID in child.
func CeilingAllowsAll(parent, child permissions.FrozenPermissionCeiling) bool {
	if parent.Version != permissions.CeilingVersionV1 || child.Version != permissions.CeilingVersionV1 {
		return false
	}
	for _, permID := range child.PermissionIDs {
		if !parent.Allows(permID) {
			return false
		}
	}
	return true
}
