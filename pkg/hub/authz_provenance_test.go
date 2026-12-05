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
	"testing"

	"github.com/stretchr/testify/assert"
)

// =============================================================================
// Redaction tests (for hub-owned audit_authz.go helpers)
// =============================================================================

func TestRedactCrossPrincipalProvenance(t *testing.T) {
	dp := &DecisionProvenance{
		Permission: "agent.read",
		Grants: []GrantDetail{
			{
				BindingID:      "bind-1",
				RoleID:         "role-1",
				RoleName:       "editor",
				PrincipalType:  "user",
				PrincipalID:    "secret-user-id",
				MembershipPath: []string{"user:secret-user-id", "group:secret-group"},
				Permissions:    []string{"agent.read"},
			},
		},
		InactiveGrants: []GrantDetail{
			{
				BindingID:      "bind-expired",
				RoleID:         "role-1",
				PrincipalType:  "group",
				PrincipalID:    "secret-group",
				InactiveReason: "expired",
			},
		},
		Restrictions: []RestrictionProvenance{
			{
				Kind:         "access_constraint",
				BoundaryName: "sensitive-boundary-name",
				BoundaryID:   "ac-1",
			},
		},
		MembershipPaths: []MembershipPathDetail{
			{
				TargetID: "group:secret-group",
				Path:     []string{"user:secret-user-id", "group:secret-group"},
				Kind:     "group_membership",
			},
		},
	}

	redacted := redactCrossPrincipalProvenance(dp)

	// Permission and structure should be preserved.
	assert.Equal(t, "agent.read", redacted.Permission)
	assert.Len(t, redacted.Grants, 1)
	assert.Len(t, redacted.InactiveGrants, 1)
	assert.Len(t, redacted.Restrictions, 1)
	assert.Len(t, redacted.MembershipPaths, 1)

	// Principal IDs should be redacted in grants.
	assert.Equal(t, "[redacted]", redacted.Grants[0].PrincipalID,
		"grant principal ID should be redacted")
	assert.Equal(t, "[redacted]", redacted.InactiveGrants[0].PrincipalID,
		"inactive grant principal ID should be redacted")

	// Membership paths in grants should be nil (redacted).
	assert.Nil(t, redacted.Grants[0].MembershipPath,
		"grant membership path should be redacted")

	// Boundary names should be redacted.
	assert.Equal(t, "[redacted]", redacted.Restrictions[0].BoundaryName,
		"boundary name should be redacted")

	// Boundary ID should be preserved (stable identifier).
	assert.Equal(t, "ac-1", redacted.Restrictions[0].BoundaryID,
		"boundary ID should be preserved as stable identifier")

	// Binding and role IDs should be preserved (stable identifiers).
	assert.Equal(t, "bind-1", redacted.Grants[0].BindingID,
		"binding ID should be preserved")
	assert.Equal(t, "role-1", redacted.Grants[0].RoleID,
		"role ID should be preserved")

	// Role names should be preserved (system-defined, not sensitive).
	assert.Equal(t, "editor", redacted.Grants[0].RoleName,
		"role name should be preserved")

	// Permissions should be preserved.
	assert.Equal(t, []string{"agent.read"}, redacted.Grants[0].Permissions,
		"permissions should be preserved")

	// Membership path elements should be redacted.
	assert.Len(t, redacted.MembershipPaths[0].Path, 2)
	assert.Equal(t, "user:[redacted]", redacted.MembershipPaths[0].Path[0])
	assert.Equal(t, "group:[redacted]", redacted.MembershipPaths[0].Path[1])

	// Kind should be preserved.
	assert.Equal(t, "group_membership", redacted.MembershipPaths[0].Kind)
}

func TestRedactPathElement(t *testing.T) {
	tests := []struct {
		input    string
		expected string
	}{
		{"user:alice", "user:[redacted]"},
		{"group:engineers", "group:[redacted]"},
		{"agent:my-agent", "agent:[redacted]"},
		{"dev:dev-user", "dev:[redacted]"},
		{"federated_user:ext-user", "federated_user:[redacted]"},
		{"federated_agent:ext-agent", "federated_agent:[redacted]"},
		{"unknown-format", "[redacted]"},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			assert.Equal(t, tt.expected, redactPathElement(tt.input))
		})
	}
}
