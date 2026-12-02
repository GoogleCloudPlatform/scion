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

//go:build !no_sqlite

package hub

import (
	"context"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// TestRuleAuthorDirectPermission_SuperAdminCannotBindToAgentAndCustomRoleAllowed
// pins that:
//  1. The role-binding validator refuses binding the system-scoped super-admin
//     role (which holds all non-reserved permissions, including
//     rule.author_direct) to an agent principal.
//  2. rule.author_direct is grantable via a custom project role definition.
func TestRuleAuthorDirectPermission_SuperAdminCannotBindToAgentAndCustomRoleAllowed(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	superAdmin, err := s.GetRoleDefinitionByName(ctx, store.SystemRoleSuperAdmin, store.RoleScopeSystem)
	require.NoError(t, err)
	require.Equal(t, store.RoleScopeSystem, superAdmin.ScopeType)

	// Attempting to bind hub super-admin to an agent principal must be refused.
	rec := doRequest(t, srv, http.MethodPost, "/api/v1/admin/role-bindings", createRoleBindingRequest{
		RoleDefinitionID: superAdmin.ID,
		PrincipalType:    store.RoleBindingPrincipalAgent,
		PrincipalID:      uuid.NewString(),
		ScopeType:        store.RoleScopeSystem,
	})
	assert.Equal(t, http.StatusBadRequest, rec.Code, "body: %s", rec.Body.String())
	assert.Contains(t, rec.Body.String(), "agent principals are project-bound and cannot hold system-scoped role bindings")

	// Creating a custom project role carrying rule.author_direct must succeed.
	recRole := doRequest(t, srv, http.MethodPost, "/api/v1/admin/roles", createRoleDefinitionRequest{
		Name:        "custom-direct-rule-author",
		Description: "Allows direct rule authoring for bound agents",
		ScopeType:   store.RoleScopeProject,
		Permissions: []string{"rule.author_direct"},
	})
	assert.Equal(t, http.StatusCreated, recRole.Code, "body: %s", recRole.Body.String())
}
