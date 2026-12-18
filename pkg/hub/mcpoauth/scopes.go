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
	"fmt"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
)

const (
	// ScopeMessagingRead grants read-only MCP messaging access.
	ScopeMessagingRead = "mcp:messaging:read"
	// ScopeMessaging grants full MCP messaging access (read + send).
	ScopeMessaging = "mcp:messaging"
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
)

// SupportedScopes returns the canonical list of OAuth scopes advertised in
// RFC 9728 PRM and RFC 8414 AS metadata.
func SupportedScopes() []string {
	return []string{ScopeMessagingRead, ScopeMessaging}
}

func isSupportedScope(scope string) bool {
	return scope == ScopeMessagingRead || scope == ScopeMessaging
}

// ValidateAndNormalizeScopes parses a space-delimited OAuth scope string,
// defaulting to mcp:messaging when empty, and verifies every requested scope
// is supported and permitted by allowedScopes (if non-empty).
func ValidateAndNormalizeScopes(raw string, allowedScopes []string) ([]string, error) {
	fields := strings.Fields(raw)
	if len(fields) == 0 {
		fields = []string{ScopeMessaging}
	}

	var allowedSet map[string]bool
	if len(allowedScopes) > 0 {
		allowedSet = make(map[string]bool, len(allowedScopes))
		for _, s := range allowedScopes {
			allowedSet[s] = true
		}
	}

	seen := make(map[string]bool, len(fields))
	for _, s := range fields {
		if !isSupportedScope(s) {
			return nil, fmt.Errorf("unsupported scope %q", s)
		}
		if allowedSet != nil && !allowedSet[s] {
			return nil, fmt.Errorf("scope %q is not allowed for this client", s)
		}
		seen[s] = true
	}

	out := make([]string, 0, len(seen))
	for _, canonical := range SupportedScopes() {
		if seen[canonical] {
			out = append(out, canonical)
		}
	}
	return out, nil
}

// ResolveRefreshScopes resolves the optional space-delimited scope parameter
// for a grant_type=refresh_token request against grantScopes. When raw is
// empty, grantScopes are preserved verbatim (in canonical order). When raw is
// non-empty, every requested scope must be supported and permitted by
// grantScopes (allowing down-scoping from mcp:messaging to mcp:messaging:read,
// while rejecting up-scoping or unknown scopes).
func ResolveRefreshScopes(raw string, grantScopes []string) ([]string, error) {
	allowed := make(map[string]bool, len(grantScopes)+1)
	for _, s := range grantScopes {
		if !isSupportedScope(s) {
			return nil, fmt.Errorf("grant contains unsupported scope %q", s)
		}
		allowed[s] = true
		if s == ScopeMessaging {
			allowed[ScopeMessagingRead] = true
		}
	}
	if len(allowed) == 0 {
		return nil, fmt.Errorf("grant has no valid scopes")
	}

	fields := strings.Fields(raw)
	if len(fields) == 0 {
		out := make([]string, 0, len(grantScopes))
		grantSet := make(map[string]bool, len(grantScopes))
		for _, s := range grantScopes {
			grantSet[s] = true
		}
		for _, canonical := range SupportedScopes() {
			if grantSet[canonical] {
				out = append(out, canonical)
			}
		}
		return out, nil
	}

	seen := make(map[string]bool, len(fields))
	for _, s := range fields {
		if !isSupportedScope(s) {
			return nil, fmt.Errorf("unsupported scope %q", s)
		}
		if !allowed[s] {
			return nil, fmt.Errorf("requested scope %q exceeds granted scopes", s)
		}
		seen[s] = true
	}

	out := make([]string, 0, len(seen))
	for _, canonical := range SupportedScopes() {
		if seen[canonical] {
			out = append(out, canonical)
		}
	}
	return out, nil
}

// CeilingForScopes computes the frozen CeilingVersionV1 permission ceiling for
// a validated set of OAuth scopes.
func CeilingForScopes(scopes []string) (permissions.FrozenPermissionCeiling, bool) {
	if len(scopes) == 0 {
		return permissions.FrozenPermissionCeiling{}, false
	}
	seen := make(map[string]bool)
	selectors := make([]string, 0, len(messagingWriteSelectors))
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
		default:
			return permissions.FrozenPermissionCeiling{}, false
		}
	}
	return permissions.BuildCeilingFromSelectors(selectors)
}
