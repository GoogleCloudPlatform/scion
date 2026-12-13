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
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authz"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// =============================================================================
// Explain API: provenance populated (non-empty trace)
// =============================================================================

// TestExplainAPI_ProvenancePopulated verifies that the explain API returns
// real provenance data, not an empty trace.
func TestExplainAPI_ProvenancePopulated(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	project := &store.Project{
		ID:        tid("explain-prov-project"),
		Name:      "Explain Provenance Test",
		Slug:      "explain-prov",
		CreatedBy: DevUserID,
		OwnerID:   DevUserID,
	}
	require.NoError(t, s.CreateProject(ctx, project))

	body := map[string]interface{}{
		"resource": map[string]interface{}{
			"type":      "project",
			"id":        project.ID,
			"projectId": project.ID,
		},
		"action": "read",
	}

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/authz/explain", body)
	require.Equal(t, http.StatusOK, rec.Code, "unexpected status: %s", rec.Body.String())

	var resp explainResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))

	// The provenance must not be nil — this is the core fix.
	require.NotNil(t, resp.Provenance,
		"explain response must include provenance (not empty trace)")

	// For an admin user, there should be at least one active grant.
	assert.NotEmpty(t, resp.Provenance.Grants,
		"admin user should have at least one active grant in provenance")

	// The permission should be recorded.
	assert.NotEmpty(t, resp.Provenance.Permission,
		"provenance must record the checked permission")
}

// TestExplainAPI_DenyHasProvenance verifies that even deny decisions include
// provenance with deny reasons (not an empty trace).
func TestExplainAPI_DenyHasProvenance(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	memberID := tid("explain-deny-member")
	require.NoError(t, s.CreateUser(ctx, &store.User{
		ID: memberID, Email: "deny-member@test.com",
		DisplayName: "Deny Member", Role: "member", Status: "active",
	}))
	ensureHubMembership(ctx, s, memberID)

	body := map[string]interface{}{
		"resource": map[string]interface{}{
			"type": "settings",
			"id":   "hub",
		},
		"action": "manage",
	}

	bodyBytes, _ := json.Marshal(body)
	req := newRequestWithIdentity(t, http.MethodPost, "/api/v1/authz/explain", bodyBytes,
		NewAuthenticatedUser(memberID, "deny-member@test.com", "Deny Member", "member", "api"))
	rec := httptest.NewRecorder()
	srv.handleAuthzExplain(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)

	var resp explainResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))

	assert.False(t, resp.Allowed, "member should be denied manage on settings")
	require.NotNil(t, resp.Provenance, "deny decision must include provenance")
	assert.NotEmpty(t, resp.Provenance.DenyReasons,
		"deny provenance must include deny reasons, not empty trace")
}

// =============================================================================
// Explain API: cross-principal redaction
// =============================================================================

// TestExplainAPI_CrossPrincipalRedaction verifies that cross-principal
// explain requests redact sensitive fields while preserving causal structure.
func TestExplainAPI_CrossPrincipalRedaction(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	// Create a target user.
	targetID := tid("explain-redact-target")
	require.NoError(t, s.CreateUser(ctx, &store.User{
		ID: targetID, Email: "redact-target@test.com",
		DisplayName: "Sensitive Name", Role: "member", Status: "active",
	}))
	ensureHubMembership(ctx, s, targetID)

	// Create a project for the target.
	project := &store.Project{
		ID:        tid("explain-redact-project"),
		Name:      "Redact Test",
		Slug:      "redact-test",
		CreatedBy: DevUserID,
		OwnerID:   DevUserID,
	}
	require.NoError(t, s.CreateProject(ctx, project))

	// Super-admin (dev user) explains for another user.
	body := map[string]interface{}{
		"resource": map[string]interface{}{
			"type":      "project",
			"id":        project.ID,
			"projectId": project.ID,
		},
		"action":        "read",
		"principalId":   targetID,
		"principalKind": "user",
	}

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/authz/explain", body)
	require.Equal(t, http.StatusOK, rec.Code, "status: %s", rec.Body.String())

	var resp explainResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.NotNil(t, resp.Provenance, "cross-principal explain must include provenance")

	// Verify redaction: principal IDs should be "[redacted]".
	for _, g := range resp.Provenance.Grants {
		assert.Equal(t, "[redacted]", g.PrincipalID,
			"cross-principal grant principal ID must be redacted")
		assert.Nil(t, g.MembershipPath,
			"cross-principal grant membership path must be redacted")
		// Stable identifiers should be preserved.
		assert.NotEmpty(t, g.BindingID, "binding ID should be preserved")
	}

	// Boundary names should be redacted.
	for _, r := range resp.Provenance.Restrictions {
		assert.Equal(t, "[redacted]", r.BoundaryName,
			"boundary name should be redacted in cross-principal explain")
		// Boundary ID should be preserved.
		assert.NotEmpty(t, r.BoundaryID,
			"boundary ID should be preserved as stable identifier")
	}

	// Membership path elements should be redacted.
	for _, mp := range resp.Provenance.MembershipPaths {
		for _, elem := range mp.Path {
			assert.Contains(t, elem, "[redacted]",
				"membership path element should be redacted")
		}
		// Kind should be preserved.
		assert.NotEmpty(t, mp.Kind, "path kind should be preserved")
	}

	// Response body should not contain the target's display name.
	respBody := rec.Body.String()
	assert.NotContains(t, respBody, "Sensitive Name",
		"cross-principal explain must not leak display names")
}

// =============================================================================
// Explain API: JSON error responses
// =============================================================================

// TestExplainAPI_JSONErrors verifies that the explain endpoint returns
// JSON error responses instead of plain text.
func TestExplainAPI_JSONErrors(t *testing.T) {
	srv, _ := testServer(t)

	tests := []struct {
		name      string
		method    string
		body      interface{}
		wantCode  int
		wantField string // Expected field in the JSON error.
	}{
		{
			name:      "wrong method",
			method:    http.MethodGet,
			body:      nil,
			wantCode:  http.StatusMethodNotAllowed,
			wantField: "error",
		},
		{
			name:      "missing resource type",
			method:    http.MethodPost,
			body:      map[string]interface{}{"action": "read", "resource": map[string]interface{}{}},
			wantCode:  http.StatusBadRequest,
			wantField: "error",
		},
		{
			name:      "missing action",
			method:    http.MethodPost,
			body:      map[string]interface{}{"resource": map[string]interface{}{"type": "project"}},
			wantCode:  http.StatusBadRequest,
			wantField: "error",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := doRequest(t, srv, tt.method, "/api/v1/authz/explain", tt.body)
			assert.Equal(t, tt.wantCode, rec.Code)

			// Verify the response is JSON, not plain text.
			contentType := rec.Header().Get("Content-Type")
			assert.Contains(t, contentType, "application/json",
				"error response should be JSON, not plain text")

			var errResp map[string]interface{}
			err := json.Unmarshal(rec.Body.Bytes(), &errResp)
			assert.NoError(t, err, "error response should be valid JSON")
			assert.Contains(t, errResp, tt.wantField,
				"error response should contain %q field", tt.wantField)
		})
	}
}

// TestExplainAPI_MethodNotAllowedSetsAllow verifies that a non-POST request
// gets a 405 with the Allow header RFC 9110 requires (ptone/scion#4056).
func TestExplainAPI_MethodNotAllowedSetsAllow(t *testing.T) {
	srv, _ := testServer(t)

	for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
		t.Run(method, func(t *testing.T) {
			req := httptest.NewRequest(method, "/api/v1/authz/explain", nil)
			rec := httptest.NewRecorder()

			srv.handleAuthzExplain(rec, req)

			assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)
			assert.Equal(t, "POST", rec.Header().Get("Allow"))
		})
	}
}

// =============================================================================
// Explain API: inactive grants with reason
// =============================================================================

// TestExplainAPI_InactiveGrantsInProvenance verifies that grants that
// exist but did not contribute (expired, wrong scope) appear as inactive
// in the explain provenance.
func TestExplainAPI_InactiveGrantsInProvenance(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	// Create a user with an expired role binding.
	userID := tid("explain-inactive-user")
	require.NoError(t, s.CreateUser(ctx, &store.User{
		ID: userID, Email: "inactive@test.com",
		DisplayName: "Inactive Test", Role: "member", Status: "active",
	}))
	ensureHubMembership(ctx, s, userID)

	project := &store.Project{
		ID:        tid("explain-inactive-project"),
		Name:      "Inactive Grant Test",
		Slug:      "inactive-grant",
		CreatedBy: DevUserID,
		OwnerID:   DevUserID,
	}
	require.NoError(t, s.CreateProject(ctx, project))

	// Create a role with agent.read.
	rd, err := s.CreateRoleDefinition(ctx, &store.RoleDefinition{
		Name:        "test-viewer-inactive",
		Description: "Test viewer for inactive grant",
		ScopeType:   store.RoleScopeProject,
		Permissions: []string{"agent.read"},
	})
	require.NoError(t, err)

	// Create an expired binding.
	expired := time.Now().Add(-24 * time.Hour)
	_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: rd.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      userID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          project.ID,
		ExpiresAt:        &expired,
		CreatedBy:        "test",
	})
	require.NoError(t, err)

	// Explain the user's access. The dev user (admin) explains for the target.
	body := map[string]interface{}{
		"resource": map[string]interface{}{
			"type":      "agent",
			"id":        tid("some-agent"),
			"projectId": project.ID,
		},
		"action":        "read",
		"principalId":   userID,
		"principalKind": "user",
	}

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/authz/explain", body)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var resp explainResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.NotNil(t, resp.Provenance)

	// The expired binding should appear as an inactive grant.
	foundExpired := false
	for _, ig := range resp.Provenance.InactiveGrants {
		if ig.InactiveReason != "" {
			foundExpired = true
			break
		}
	}
	assert.True(t, foundExpired,
		"expired binding should appear as inactive grant with reason")
}

// =============================================================================
// Explain API: non-admin cannot explain for others (JSON response)
// =============================================================================

func TestExplainAPI_ForbiddenIsJSON(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	memberID := tid("explain-forbidden-member")
	require.NoError(t, s.CreateUser(ctx, &store.User{
		ID: memberID, Email: "forbidden@test.com",
		DisplayName: "Forbidden", Role: "member", Status: "active",
	}))
	ensureHubMembership(ctx, s, memberID)

	body := map[string]interface{}{
		"resource": map[string]interface{}{
			"type": "project",
			"id":   tid("some-project"),
		},
		"action":      "read",
		"principalId": tid("another-user"),
	}

	bodyBytes, _ := json.Marshal(body)
	req := newRequestWithIdentity(t, http.MethodPost, "/api/v1/authz/explain", bodyBytes,
		NewAuthenticatedUser(memberID, "forbidden@test.com", "Forbidden", "member", "api"))
	rec := httptest.NewRecorder()
	srv.handleAuthzExplain(rec, req)

	assert.Equal(t, http.StatusForbidden, rec.Code)

	// Verify JSON response.
	contentType := rec.Header().Get("Content-Type")
	assert.Contains(t, contentType, "application/json",
		"forbidden response should be JSON")

	var errResp map[string]interface{}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp))
	assert.Contains(t, errResp, "error",
		"forbidden response should contain error field")
}

// =============================================================================
// Explain API: effective permissions mode
// =============================================================================

func TestExplainAPI_EffectivePermissionsMode(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	project := &store.Project{
		ID:        tid("explain-effperm-project"),
		Name:      "Effective Permissions Test",
		Slug:      "effperm-test",
		CreatedBy: DevUserID,
		OwnerID:   DevUserID,
	}
	require.NoError(t, s.CreateProject(ctx, project))

	// Dev user (admin) should have effective permissions.
	body := map[string]interface{}{
		"resource": map[string]interface{}{
			"type":      "project",
			"id":        project.ID,
			"projectId": project.ID,
		},
		"action": "read",
		"mode":   "effective_permissions",
	}

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/authz/explain", body)
	require.Equal(t, http.StatusOK, rec.Code, "status: %s", rec.Body.String())

	var resp explainResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))

	// Admin should have effective permissions.
	assert.NotEmpty(t, resp.EffectivePermissions,
		"admin should have effective permissions in the response")

	// Each permission should have provenance.
	for _, pp := range resp.EffectivePermissions {
		assert.NotEmpty(t, pp.PermissionID,
			"each permission provenance must have a permission ID")
	}
}

// =============================================================================
// Explain API: ComparePrincipalID authorization (C1 fix)
// =============================================================================

// TestExplainAPI_ComparePrincipalID_RequiresAuditRead verifies that a
// non-admin user receives 403 when setting comparePrincipalId in
// effective_permissions mode (C1 fix).
func TestExplainAPI_ComparePrincipalID_RequiresAuditRead(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	// Create a non-admin user.
	memberID := tid("explain-compare-member")
	require.NoError(t, s.CreateUser(ctx, &store.User{
		ID: memberID, Email: "compare-member@test.com",
		DisplayName: "Compare Member", Role: "member", Status: "active",
	}))
	ensureHubMembership(ctx, s, memberID)

	// Non-admin tries to compare their permissions with another principal.
	body := map[string]interface{}{
		"resource": map[string]interface{}{
			"type": "project",
			"id":   tid("some-project"),
		},
		"action":             "read",
		"mode":               "effective_permissions",
		"comparePrincipalId": tid("another-user"),
	}

	bodyBytes, _ := json.Marshal(body)
	req := newRequestWithIdentity(t, http.MethodPost, "/api/v1/authz/explain", bodyBytes,
		NewAuthenticatedUser(memberID, "compare-member@test.com", "Compare Member", "member", "api"))
	rec := httptest.NewRecorder()
	srv.handleAuthzExplain(rec, req)

	assert.Equal(t, http.StatusForbidden, rec.Code,
		"non-admin must be denied comparePrincipalId access")

	// Verify JSON error response.
	var errResp map[string]interface{}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp))
	assert.Contains(t, errResp, "error",
		"forbidden response should contain error field")
}

// TestExplainAPI_ComparePrincipalID_AdminAllowed verifies that an admin
// user can use comparePrincipalId in effective_permissions mode.
func TestExplainAPI_ComparePrincipalID_AdminAllowed(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	// Create a target user for comparison.
	targetID := tid("explain-compare-target")
	require.NoError(t, s.CreateUser(ctx, &store.User{
		ID: targetID, Email: "compare-target@test.com",
		DisplayName: "Compare Target", Role: "member", Status: "active",
	}))
	ensureHubMembership(ctx, s, targetID)

	project := &store.Project{
		ID:        tid("explain-compare-project"),
		Name:      "Compare Test",
		Slug:      "compare-test",
		CreatedBy: DevUserID,
		OwnerID:   DevUserID,
	}
	require.NoError(t, s.CreateProject(ctx, project))

	// Admin (dev user) compares with another user.
	body := map[string]interface{}{
		"resource": map[string]interface{}{
			"type":      "project",
			"id":        project.ID,
			"projectId": project.ID,
		},
		"action":               "read",
		"mode":                 "effective_permissions",
		"comparePrincipalId":   targetID,
		"comparePrincipalKind": "user",
	}

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/authz/explain", body)
	require.Equal(t, http.StatusOK, rec.Code, "admin should be allowed: %s", rec.Body.String())

	var resp explainResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))

	// Comparison result should be present.
	require.NotNil(t, resp.CompareResult,
		"admin comparison should return CompareResult")
}

// =============================================================================
// Explain API: agent identity scopes (issue #1654)
// =============================================================================

func TestExplainAgentIdentity_ScopesAndHasScope(t *testing.T) {
	t.Run("role_derived_scopes", func(t *testing.T) {
		roles := []AgentRole{
			AgentRoleFull,
			AgentRoleBaseline,
			AgentRoleReadOnly,
			AgentRoleNone,
		}
		for _, role := range roles {
			t.Run(string(role), func(t *testing.T) {
				agent := &store.Agent{
					ID:        tid("explain-unit-" + string(role)),
					ProjectID: tid("explain-unit-proj"),
					Ancestry:  []string{tid("explain-unit-owner")},
					AppliedConfig: &store.AgentAppliedConfig{
						AgentRole: string(role),
					},
				}
				ident := newAgentIdentityFromStore(agent)
				want := ScopesForRole(role)
				assert.Equal(t, want, ident.Scopes())
				for _, s := range want {
					assert.True(t, ident.HasScope(s), "role %s must hold scope %s", role, s)
				}
				if role != AgentRoleFull {
					assert.False(t, ident.HasScope(ScopeAgentCreate), "role %s must not hold %s", role, ScopeAgentCreate)
				}
				if role == AgentRoleNone {
					assert.False(t, ident.HasScope(ScopeProjectRead))
				}
			})
		}
	})

	t.Run("empty_unknown_and_nil_config_fail_closed", func(t *testing.T) {
		cases := []struct {
			name  string
			agent *store.Agent
		}{
			{
				name:  "nil_applied_config",
				agent: &store.Agent{ID: tid("explain-nil-cfg"), ProjectID: tid("p")},
			},
			{
				name: "empty_role",
				agent: &store.Agent{
					ID:            tid("explain-empty-role"),
					ProjectID:     tid("p"),
					AppliedConfig: &store.AgentAppliedConfig{AgentRole: ""},
				},
			},
			{
				name: "unknown_role",
				agent: &store.Agent{
					ID:            tid("explain-unknown-role"),
					ProjectID:     tid("p"),
					AppliedConfig: &store.AgentAppliedConfig{AgentRole: "custom-unknown"},
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				ident := newAgentIdentityFromStore(tc.agent)
				assert.Nil(t, ident.Scopes())
				assert.False(t, ident.HasScope(ScopeProjectRead))
				assert.False(t, ident.HasScope(ScopeAgentStatusUpdate))
			})
		}
	})

	t.Run("gcp_identity_additional_scope", func(t *testing.T) {
		saID := "sa-explain-123"
		agent := &store.Agent{
			ID:        tid("explain-gcp-agent"),
			ProjectID: tid("p"),
			AppliedConfig: &store.AgentAppliedConfig{
				AgentRole: string(AgentRoleBaseline),
				GCPIdentity: &store.GCPIdentityConfig{
					MetadataMode:     store.GCPMetadataModeAssign,
					ServiceAccountID: saID,
				},
			},
		}
		ident := newAgentIdentityFromStore(agent)
		gcpScope := GCPTokenScopeForSA(saID)
		assert.Contains(t, ident.Scopes(), gcpScope)
		assert.True(t, ident.HasScope(gcpScope))
		assert.False(t, ident.HasScope(GCPTokenScopeForSA("sa-other")))
		assert.True(t, ident.HasScope(ScopeProjectRead))
		assert.False(t, ident.HasScope(ScopeAgentCreate))
	})

	t.Run("shell_agent_capped_to_runtime_scopes", func(t *testing.T) {
		for _, sig := range []struct {
			name    string
			colHC   string
			applyHC string
		}{
			{"column_only", config.ShellHarnessConfigName, ""},
			{"applied_only", "", config.ShellHarnessConfigName},
		} {
			t.Run(sig.name+"_full_with_gcp", func(t *testing.T) {
				agent := &store.Agent{
					ID:            tid("explain-shell-full-" + sig.name),
					ProjectID:     tid("p"),
					HarnessConfig: sig.colHC,
					AppliedConfig: &store.AgentAppliedConfig{
						HarnessConfig: sig.applyHC,
						AgentRole:     string(AgentRoleFull),
						GCPIdentity: &store.GCPIdentityConfig{
							MetadataMode:     store.GCPMetadataModeAssign,
							ServiceAccountID: "sa-shell-dropped",
						},
					},
				}
				ident := newAgentIdentityFromStore(agent)
				assert.Equal(t, authz.ShellRuntimeScopes, ident.Scopes())
				for _, s := range authz.ShellRuntimeScopes {
					assert.True(t, ident.HasScope(s))
				}
				assert.False(t, ident.HasScope(ScopeProjectRead))
				assert.False(t, ident.HasScope(ScopeAgentCreate))
				assert.False(t, ident.HasScope(ScopeProjectSecretRead))
				assert.False(t, ident.HasScope(GCPTokenScopeForSA("sa-shell-dropped")))
			})
		}

		t.Run("shell_readonly", func(t *testing.T) {
			agent := &store.Agent{
				ID:            tid("explain-shell-ro"),
				ProjectID:     tid("p"),
				HarnessConfig: config.ShellHarnessConfigName,
				AppliedConfig: &store.AgentAppliedConfig{
					AgentRole: string(AgentRoleReadOnly),
				},
			}
			ident := newAgentIdentityFromStore(agent)
			assert.Equal(t, []AgentTokenScope{ScopeAgentStatusUpdate}, ident.Scopes())
			assert.True(t, ident.HasScope(ScopeAgentStatusUpdate))
			assert.False(t, ident.HasScope(ScopeProjectRead))
			assert.False(t, ident.HasScope(ScopeAgentTokenRefresh))
		})

		t.Run("shell_none", func(t *testing.T) {
			agent := &store.Agent{
				ID:            tid("explain-shell-none"),
				ProjectID:     tid("p"),
				HarnessConfig: config.ShellHarnessConfigName,
				AppliedConfig: &store.AgentAppliedConfig{
					AgentRole: string(AgentRoleNone),
				},
			}
			ident := newAgentIdentityFromStore(agent)
			assert.Nil(t, ident.Scopes())
			assert.False(t, ident.HasScope(ScopeAgentStatusUpdate))
		})
	})

	t.Run("defensive_copy_immutability", func(t *testing.T) {
		origAncestry := []string{"user-root", "agent-parent"}
		agent := &store.Agent{
			ID:        tid("explain-immut"),
			ProjectID: tid("p"),
			Ancestry:  origAncestry,
			AppliedConfig: &store.AgentAppliedConfig{
				AgentRole: string(AgentRoleReadOnly),
			},
		}
		ident := newAgentIdentityFromStore(agent)

		gotScopes := ident.Scopes()
		require.NotEmpty(t, gotScopes)
		gotScopes[0] = "tampered:scope"

		assert.Equal(t, ScopesForRole(AgentRoleReadOnly), ident.Scopes(),
			"mutating returned Scopes() slice must not alter identity")
		assert.False(t, ident.HasScope("tampered:scope"))
		assert.True(t, ident.HasScope(ScopeProjectRead))

		origAncestry[0] = "tampered-root"
		gotAncestry := ident.Ancestry()
		require.Equal(t, []string{"user-root", "agent-parent"}, gotAncestry)
		gotAncestry[0] = "tampered-again"
		assert.Equal(t, "user-root", ident.OriginUserID())
	})

	t.Run("no_auth_parity_with_mint_candidates", func(t *testing.T) {
		bareAuthz := &AuthzService{}
		for _, tc := range []struct {
			name  string
			agent *store.Agent
		}{
			{
				name: "role_none_no_auth",
				agent: &store.Agent{
					ID:        tid("explain-noauth-none"),
					ProjectID: tid("p"),
					AppliedConfig: &store.AgentAppliedConfig{
						AgentRole: string(AgentRoleNone),
						NoAuth:    true,
					},
				},
			},
			{
				name: "role_full_no_auth_harness_none",
				agent: &store.Agent{
					ID:        tid("explain-noauth-full"),
					ProjectID: tid("p"),
					AppliedConfig: &store.AgentAppliedConfig{
						AgentRole:   string(AgentRoleFull),
						NoAuth:      true,
						HarnessAuth: "none",
					},
				},
			},
			{
				name: "role_none_with_gcp_assign",
				agent: &store.Agent{
					ID:        tid("explain-none-gcp"),
					ProjectID: tid("p"),
					AppliedConfig: &store.AgentAppliedConfig{
						AgentRole: string(AgentRoleNone),
						GCPIdentity: &store.GCPIdentityConfig{
							MetadataMode:     store.GCPMetadataModeAssign,
							ServiceAccountID: "sa-none-role",
						},
					},
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ident := newAgentIdentityFromStore(tc.agent)
				assert.Equal(t, bareAuthz.MintCandidateScopes(tc.agent), ident.Scopes())
			})
		}
	})

	t.Run("nil_safety", func(t *testing.T) {
		fromNil := newAgentIdentityFromStore(nil)
		assert.Nil(t, fromNil, "newAgentIdentityFromStore(nil) must return untyped nil")
		assert.True(t, fromNil == nil, "newAgentIdentityFromStore(nil) must be true nil interface")

		var typedNil *explainAgentIdentity
		require.NotPanics(t, func() {
			assert.Empty(t, typedNil.ID())
			assert.Equal(t, "agent", typedNil.Type())
			assert.Empty(t, typedNil.ProjectID())
			assert.Nil(t, typedNil.Scopes())
			assert.False(t, typedNil.HasScope(ScopeProjectRead))
			assert.Nil(t, typedNil.Ancestry())
			assert.Empty(t, typedNil.OriginUserID())
			assert.Empty(t, typedNil.TokenID())
		})
	})
}

func TestExplainAPI_CrossPrincipalAgentScopes(t *testing.T) {
	srv, s := testServer(t)
	srv.setTestMintDevAuthOverride(false)
	ctx := context.Background()

	project := &store.Project{
		ID:        tid("explain-agent-proj"),
		Name:      "Explain Agent Scopes",
		Slug:      "explain-agent-scopes",
		CreatedBy: DevUserID,
		OwnerID:   DevUserID,
	}
	require.NoError(t, s.CreateProject(ctx, project))

	otherProject := &store.Project{
		ID:        tid("explain-agent-other-proj"),
		Name:      "Explain Agent Other Project",
		Slug:      "explain-agent-other",
		CreatedBy: DevUserID,
		OwnerID:   DevUserID,
	}
	require.NoError(t, s.CreateProject(ctx, otherProject))

	seedAgentWithEdge := func(name string, role AgentRole, harnessConfig string, ceiling store.EffectCeiling, mutate func(*store.Agent)) *store.Agent {
		t.Helper()
		ag := &store.Agent{
			ID:            tid(name),
			Slug:          name,
			Name:          name,
			ProjectID:     project.ID,
			OwnerID:       DevUserID,
			Ancestry:      []string{DevUserID},
			HarnessConfig: harnessConfig,
			AppliedConfig: &store.AgentAppliedConfig{
				AgentRole:     string(role),
				HarnessConfig: harnessConfig,
			},
		}
		if mutate != nil {
			mutate(ag)
		}
		require.NoError(t, s.CreateAgent(ctx, ag))
		require.NoError(t, s.CreateDelegationEdge(ctx, &store.DelegationEdge{
			DelegatorType: store.DelegationPrincipalUser,
			DelegatorID:   DevUserID,
			DelegateType:  store.DelegationPrincipalAgent,
			DelegateID:    ag.ID,
			ScopeType:     store.RoleScopeProject,
			ScopeID:       project.ID,
			Role:          string(role),
			Active:        true,
			AuthorityProvenance: store.AuthorityProvenance{
				ProvenanceVersion:    1,
				SourcePrincipalKind:  store.DelegationPrincipalUser,
				SourcePrincipalID:    DevUserID,
				SourceCredentialKind: store.SourceCredentialDevLocal,
			},
			EffectCeiling: ceiling,
		}))
		return ag
	}

	principalCeiling := store.EffectCeiling{Kind: store.EffectCeilingPrincipal}
	fullAgent := seedAgentWithEdge("explain-full-agent", AgentRoleFull, "claude", principalCeiling, nil)
	baselineAgent := seedAgentWithEdge("explain-baseline-agent", AgentRoleBaseline, "claude", principalCeiling, nil)
	readonlyAgent := seedAgentWithEdge("explain-readonly-agent", AgentRoleReadOnly, "claude", principalCeiling, nil)
	shellAgent := seedAgentWithEdge("explain-shell-agent", AgentRoleFull, config.ShellHarnessConfigName, principalCeiling, nil)
	noneAgent := seedAgentWithEdge("explain-none-agent", AgentRoleNone, "claude", principalCeiling, nil)
	boundedFullAgent := seedAgentWithEdge(
		"explain-bounded-full-agent",
		AgentRoleFull,
		"claude",
		boundedCeiling(sortedUniqueIDs(agentScopeCoverage(ScopesForRole(AgentRoleReadOnly)))...),
		nil,
	)
	noAuthNoneAgent := seedAgentWithEdge("explain-noauth-none-agent", AgentRoleNone, "claude", principalCeiling, func(ag *store.Agent) {
		ag.AppliedConfig.NoAuth = true
	})
	noAuthFullAgent := seedAgentWithEdge("explain-noauth-full-agent", AgentRoleFull, "claude", principalCeiling, func(ag *store.Agent) {
		ag.AppliedConfig.NoAuth = true
		ag.AppliedConfig.HarnessAuth = "none"
	})
	noneWithUnassignedGCP := seedAgentWithEdge("explain-none-gcp-agent", AgentRoleNone, "claude", principalCeiling, func(ag *store.Agent) {
		ag.AppliedConfig.GCPIdentity = &store.GCPIdentityConfig{
			MetadataMode:     store.GCPMetadataModeAssign,
			ServiceAccountID: "sa-no-active-assignment",
		}
	})

	explainForAgent := func(agentID, resType, resID, projID, action, perm string) explainResponse {
		t.Helper()
		body := map[string]interface{}{
			"resource": map[string]interface{}{
				"type":      resType,
				"id":        resID,
				"projectId": projID,
			},
			"action":        action,
			"principalId":   agentID,
			"principalKind": "agent",
		}
		if perm != "" {
			body["permission"] = perm
		}
		rec := doRequest(t, srv, http.MethodPost, "/api/v1/authz/explain", body)
		require.Equal(t, http.StatusOK, rec.Code, "explain failed for agent %s: %s", agentID, rec.Body.String())
		var resp explainResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		return resp
	}

	hasNoScopesRestriction := func(resp explainResponse) bool {
		if resp.Provenance == nil {
			return false
		}
		for _, sr := range resp.Provenance.StatusRestrictions {
			if sr.Description == "agent JWT has no scopes (fail closed)" {
				return true
			}
		}
		return false
	}

	t.Run("full_agent_allowed_in_own_project_and_denied_in_other_project", func(t *testing.T) {
		resp := explainForAgent(fullAgent.ID, "project", project.ID, project.ID, "read", "")
		assert.True(t, resp.Allowed, "full agent should be allowed project.read in its project; reason=%q", resp.Reason)
		assert.False(t, hasNoScopesRestriction(resp))
		require.NotNil(t, resp.Provenance)
		assert.NotEmpty(t, resp.Provenance.Grants)

		createResp := explainForAgent(fullAgent.ID, "agent", tid("new-child"), project.ID, "create", "")
		assert.True(t, createResp.Allowed, "full agent should be allowed agent.create; reason=%q", createResp.Reason)
		assert.False(t, hasNoScopesRestriction(createResp))

		crossProjResp := explainForAgent(fullAgent.ID, "project", otherProject.ID, otherProject.ID, "read", "")
		assert.False(t, crossProjResp.Allowed, "full agent must be denied project.read on another project")
		assert.False(t, hasNoScopesRestriction(crossProjResp))
	})

	t.Run("baseline_agent_matches_role_scopes", func(t *testing.T) {
		readResp := explainForAgent(baselineAgent.ID, "project", project.ID, project.ID, "read", "")
		assert.True(t, readResp.Allowed, "baseline agent should be allowed project.read; reason=%q", readResp.Reason)
		assert.False(t, hasNoScopesRestriction(readResp))

		artResp := explainForAgent(baselineAgent.ID, "artifact", tid("art-1"), project.ID, "create", "")
		assert.True(t, artResp.Allowed, "baseline agent should be allowed artifact.create; reason=%q", artResp.Reason)

		createResp := explainForAgent(baselineAgent.ID, "agent", tid("new-child"), project.ID, "create", "")
		assert.False(t, createResp.Allowed, "baseline agent must be denied agent.create")
		assert.False(t, hasNoScopesRestriction(createResp), "baseline agent has scopes; denial must not claim zero scopes")
	})

	t.Run("readonly_agent_restricted_role", func(t *testing.T) {
		readResp := explainForAgent(readonlyAgent.ID, "project", project.ID, project.ID, "read", "")
		assert.True(t, readResp.Allowed, "readonly agent should be allowed project.read; reason=%q", readResp.Reason)
		assert.False(t, hasNoScopesRestriction(readResp))

		artReadResp := explainForAgent(readonlyAgent.ID, "artifact", tid("art-ro"), project.ID, "read", "")
		assert.True(t, artReadResp.Allowed, "readonly agent should be allowed artifact.read; reason=%q", artReadResp.Reason)

		artWriteResp := explainForAgent(readonlyAgent.ID, "artifact", tid("art-ro"), project.ID, "create", "")
		assert.False(t, artWriteResp.Allowed, "readonly agent must be denied artifact.create")
		assert.False(t, hasNoScopesRestriction(artWriteResp))

		createResp := explainForAgent(readonlyAgent.ID, "agent", tid("new-child"), project.ID, "create", "")
		assert.False(t, createResp.Allowed, "readonly agent must be denied agent.create")
		assert.False(t, hasNoScopesRestriction(createResp))
	})

	t.Run("shell_agent_capped_to_runtime_scopes", func(t *testing.T) {
		statusResp := explainForAgent(shellAgent.ID, "agent", shellAgent.ID, project.ID, "status_update", "agent.status_update")
		assert.True(t, statusResp.Allowed, "shell agent should be allowed agent.status_update; reason=%q", statusResp.Reason)
		assert.False(t, hasNoScopesRestriction(statusResp))

		readResp := explainForAgent(shellAgent.ID, "project", project.ID, project.ID, "read", "")
		assert.False(t, readResp.Allowed, "shell agent must be denied project.read despite full stored role")
		assert.False(t, hasNoScopesRestriction(readResp))

		createResp := explainForAgent(shellAgent.ID, "agent", tid("new-child"), project.ID, "create", "")
		assert.False(t, createResp.Allowed, "shell agent must be denied agent.create despite full stored role")
		assert.False(t, hasNoScopesRestriction(createResp))
	})

	t.Run("bounded_ceiling_matches_authorize_agent_token", func(t *testing.T) {
		grant, err := srv.AuthorizeAgentToken(ctx, boundedFullAgent)
		require.NoError(t, err)
		ident, err := explainAgentIdentityFromStore(ctx, srv, boundedFullAgent)
		require.NoError(t, err)
		assert.Equal(t, grant.Scopes, ident.Scopes(),
			"explainAgentIdentityFromStore must derive the exact scopes AuthorizeAgentToken issues")

		readResp := explainForAgent(boundedFullAgent.ID, "project", project.ID, project.ID, "read", "")
		assert.True(t, readResp.Allowed, "bounded full agent should be allowed project.read; reason=%q", readResp.Reason)

		createResp := explainForAgent(boundedFullAgent.ID, "agent", tid("new-child"), project.ID, "create", "")
		assert.False(t, createResp.Allowed, "bounded full agent must be denied agent.create outside its ceiling")
		assert.False(t, hasNoScopesRestriction(createResp))
	})

	t.Run("oidc_identity_token_scope_opt_in", func(t *testing.T) {
		// Off by default: baseline agent lacks agent:identity:token.
		offResp := explainForAgent(baselineAgent.ID, "agent", baselineAgent.ID, project.ID, "identity_token", "agent.identity_token")
		assert.False(t, offResp.Allowed, "agent.identity_token must be denied when OIDC identity token scope opt-in is off")

		// Enable server.oidc.agent_identity_tokens on authzService wiring.
		prev := srv.authzService
		w := prev.Wiring()
		w.MintIdentityTokenScope = true
		next := newAuthzServiceWith(s, prev.Logger(), w)
		next.SetDecisionAuditEmitter(prev.DecisionAuditEmitter())
		next.DecisionAuditSampleRate = prev.DecisionAuditSampleRate
		srv.setTestAuthzService(next)
		t.Cleanup(func() { srv.setTestAuthzService(prev) })

		onResp := explainForAgent(baselineAgent.ID, "agent", baselineAgent.ID, project.ID, "identity_token", "agent.identity_token")
		assert.True(t, onResp.Allowed, "agent.identity_token should be allowed when OIDC identity token scope opt-in is on; reason=%q", onResp.Reason)
	})

	t.Run("no_auth_and_none_gcp_match_runtime_token_mint", func(t *testing.T) {
		// role=none + NoAuth: fails closed with zero scopes.
		respNone := explainForAgent(noAuthNoneAgent.ID, "project", project.ID, project.ID, "read", "")
		assert.False(t, respNone.Allowed, "role=none NoAuth agent must fail closed")
		assert.True(t, hasNoScopesRestriction(respNone))

		// role=full + NoAuth (harness auth = none): NoAuth suppresses LLM secrets,
		// not the Hub JWT, matching AuthorizeAgentToken and TestNoAuthAgentTokenScopes_CreateEqualsStart.
		fullGrant, err := srv.AuthorizeAgentToken(ctx, noAuthFullAgent)
		require.NoError(t, err)
		fullIdent, err := explainAgentIdentityFromStore(ctx, srv, noAuthFullAgent)
		require.NoError(t, err)
		assert.Equal(t, fullGrant.Scopes, fullIdent.Scopes())
		respFull := explainForAgent(noAuthFullAgent.ID, "project", project.ID, project.ID, "read", "")
		assert.True(t, respFull.Allowed, "role=full NoAuth agent carries full Hub JWT scopes at runtime; reason=%q", respFull.Reason)

		// role=none + GCPIdentity: explainAgentIdentityFromStore derives the exact
		// same scopes as AuthorizeAgentToken, while explain denies both
		// gcp_service_account.use (no recorded SA assignment) and project.read.
		gcpGrant, err := srv.AuthorizeAgentToken(ctx, noneWithUnassignedGCP)
		require.NoError(t, err)
		gcpIdent, err := explainAgentIdentityFromStore(ctx, srv, noneWithUnassignedGCP)
		require.NoError(t, err)
		assert.Equal(t, gcpGrant.Scopes, gcpIdent.Scopes())
		respGCP := explainForAgent(noneWithUnassignedGCP.ID, "gcp_service_account", "sa-no-active-assignment", project.ID, "use", "gcp_service_account.use")
		assert.False(t, respGCP.Allowed, "role=none agent without active SA assignment must be denied gcp_service_account.use")
		respRead := explainForAgent(noneWithUnassignedGCP.ID, "project", project.ID, project.ID, "read", "")
		assert.False(t, respRead.Allowed, "role=none agent with GCPIdentity must still be denied project.read")
	})

	t.Run("none_role_agent_fails_closed", func(t *testing.T) {
		resp := explainForAgent(noneAgent.ID, "project", project.ID, project.ID, "read", "")
		assert.False(t, resp.Allowed, "role=none agent must fail closed")
		assert.True(t, hasNoScopesRestriction(resp), "role=none agent should report zero scopes fail-closed restriction")
	})

	t.Run("dev_auth_override_matches_runtime", func(t *testing.T) {
		srv.setTestMintDevAuthOverride(true)
		t.Cleanup(func() { srv.setTestMintDevAuthOverride(false) })

		// With MintDevAuthOverride=true, readonly is raised to full at mint time.
		createResp := explainForAgent(readonlyAgent.ID, "agent", tid("dev-child"), project.ID, "create", "")
		assert.True(t, createResp.Allowed, "readonly agent under dev-auth override carries full scopes at runtime; reason=%q", createResp.Reason)

		// Shell agent stays capped to ShellRuntimeScopes even under dev-auth override.
		shellReadResp := explainForAgent(shellAgent.ID, "project", project.ID, project.ID, "read", "")
		assert.False(t, shellReadResp.Allowed, "shell agent must remain capped even under dev-auth override")
	})

	t.Run("structural_provenance_error_fails_closed_as_diagnostic_deny", func(t *testing.T) {
		setBackfillCompleted(t, s)
		orphanAgent := &store.Agent{
			ID:        tid("explain-orphan-agent"),
			Slug:      "explain-orphan-agent",
			Name:      "explain-orphan-agent",
			ProjectID: project.ID,
			OwnerID:   DevUserID,
			Ancestry:  []string{DevUserID},
			AppliedConfig: &store.AgentAppliedConfig{
				AgentRole: string(AgentRoleFull),
			},
		}
		require.NoError(t, s.CreateAgent(ctx, orphanAgent))

		// No delegation edge after backfill triggers ErrProvenanceMissing in
		// CeilingFilteredAgentScopes; explain must return 200 diagnostic deny, not 500.
		resp := explainForAgent(orphanAgent.ID, "project", project.ID, project.ID, "read", "")
		assert.False(t, resp.Allowed, "orphaned agent must fail closed")
		assert.True(t, hasNoScopesRestriction(resp))
	})
}
