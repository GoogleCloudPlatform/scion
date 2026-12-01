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
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// TestRuleAuthorDirectPermission_CustomRoleOnlyNoDefaultRoleGrants pins that
// rule.author_direct (ptone/scion#10464) is registered, grantable via custom
// roles, and NOT granted by any default built-in project/hub role (other than
// super-admin's allPermissionIDs set) or any default agent role bundle.
func TestRuleAuthorDirectPermission_CustomRoleOnlyNoDefaultRoleGrants(t *testing.T) {
	var found *permissions.Permission
	for i := range permissions.Registry {
		if permissions.Registry[i].ID == "rule.author_direct" {
			found = &permissions.Registry[i]
			break
		}
	}
	require.NotNil(t, found, "rule.author_direct must be registered in permissions.Registry")
	assert.Equal(t, permissions.ResourceRule, found.Resource)
	assert.Equal(t, permissions.ActionAuthorDirect, found.Action)
	assert.Equal(t, permissions.CapabilityScope, found.CapabilityKind)
	assert.False(t, found.IsReserved(), "rule.author_direct must be non-reserved so custom roles can include it")
	assert.Empty(t, found.UATScope, "rule.author_direct has no UAT scope")
	assert.Empty(t, found.AgentScopes, "rule.author_direct must not map to any default agent scope")

	// Grantable via custom role definitions.
	require.NoError(t, validateRolePermissionIDs([]string{"rule.author_direct"}))

	// Project target applicability is explicitly reviewed true.
	applies, reviewed := permissions.AppliesToExistingProjectTarget("rule.author_direct")
	assert.True(t, reviewed, "rule.author_direct must be reviewed in ProjectTargetApplicability")
	assert.True(t, applies, "rule.author_direct must apply to existing project targets")

	// No default built-in role (project or hub, excluding super-admin's full
	// platform administrator set) may grant rule.author_direct.
	for _, role := range BuiltInRoles() {
		if role.Name == store.SystemRoleSuperAdmin {
			continue
		}
		assert.NotContains(t, role.Permissions, "rule.author_direct",
			"built-in role %q must not grant rule.author_direct", role.Name)
	}

	// No default agent role bundle (none, readonly, baseline, full, federation)
	// may map to rule.author_direct.
	for roleName, scopes := range stockAgentRoleBundles(t) {
		for _, scope := range scopes {
			assert.False(t, slices.Contains(found.AgentScopes, string(scope)),
				"agent role bundle %q scope %q must not grant rule.author_direct", roleName, scope)
		}
	}
}
