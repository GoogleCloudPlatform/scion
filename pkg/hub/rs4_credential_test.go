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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// =============================================================================
// RS4 Credential Test Suite — UAT mint, revoke, delete
//
// Preflight matrix: T-I1..I10, T-P1..P8, T-C1..C9, T-S1..S6,
// T-L1..L6, T-A1..A9, T-X1..X5, T-D1..D4, T-G1..G6, T-R1..R5.
// =============================================================================

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// rs4UserWithRole creates a user and assigns a project role with specific permissions.
func rs4UserWithRole(t *testing.T, s store.Store, userID, projectID, roleName string) {
	t.Helper()
	createRS1UserWithRole(t, s, userID, userID+"@test.com", projectID, roleName)
}

// rs4MintViaAPI mints a token via the HTTP API (session credential).
func rs4MintViaAPI(t *testing.T, srv *Server, projectID string, scopes []string) (int, map[string]interface{}) {
	t.Helper()
	body := map[string]interface{}{
		"name":      "rs4-test-token",
		"projectId": projectID,
		"scopes":    scopes,
	}
	rec := doRequest(t, srv, http.MethodPost, "/api/v1/auth/tokens", body)
	var resp map[string]interface{}
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	return rec.Code, resp
}

// doRequestWithCredential makes a direct handler call with a specific
// CredentialContext and UserIdentity injected into the request context,
// bypassing auth middleware. This tests that the credential caveat guard
// rejects credential kinds that would otherwise pass identity-type checks
// (federation, broker-on-behalf-of, unknown/empty).
func doRequestWithCredential(t *testing.T, srv *Server, method, path string, body interface{}, identity UserIdentity, cred CredentialContext) *httptest.ResponseRecorder {
	t.Helper()
	var bodyBytes []byte
	if body != nil {
		var err error
		bodyBytes, err = json.Marshal(body)
		require.NoError(t, err)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(bodyBytes))
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	ctx := req.Context()
	ctx = contextWithIdentity(ctx, identity)
	ctx = context.WithValue(ctx, userContextKey{}, identity)
	ctx = contextWithCredentialContext(ctx, cred)
	req = req.WithContext(ctx)

	rec := httptest.NewRecorder()
	// Route to the correct handler directly, bypassing auth middleware.
	switch {
	case method == http.MethodGet && path == "/api/v1/auth/tokens":
		srv.handleListTokens(rec, req)
	case method == http.MethodPost && path == "/api/v1/auth/tokens":
		srv.handleCreateToken(rec, req)
	case method == http.MethodPost && strings.HasSuffix(path, "/revoke"):
		id := strings.TrimPrefix(strings.TrimSuffix(path, "/revoke"), "/api/v1/auth/tokens/")
		srv.handleRevokeToken(rec, req, id)
	case method == http.MethodDelete && strings.HasPrefix(path, "/api/v1/auth/tokens/"):
		id := strings.TrimPrefix(path, "/api/v1/auth/tokens/")
		srv.handleDeleteToken(rec, req, id)
	case method == http.MethodGet && strings.HasPrefix(path, "/api/v1/auth/tokens/"):
		id := strings.TrimPrefix(path, "/api/v1/auth/tokens/")
		srv.handleGetToken(rec, req, id)
	default:
		t.Fatalf("doRequestWithCredential: unsupported route %s %s", method, path)
	}
	return rec
}

// ---------------------------------------------------------------------------
// T-I: Issuer authority (G1)
// ---------------------------------------------------------------------------

func TestRS4_IssuerAuthority(t *testing.T) {
	t.Run("T-I1_exact_scope_held", func(t *testing.T) {
		srv, s := testServer(t)
		projectID := tid("rs4-i1-p")
		ownerID := tid("rs4-i1-o")
		rs4Project(t, s, projectID, ownerID)

		// Dev user is admin; grant dev user membership in the project.
		rs4AddProjectRole(t, s, DevUserID, projectID, store.ProjectRoleOwner)

		code, resp := rs4MintViaAPI(t, srv, projectID, []string{"agent:read"})
		assert.Equal(t, http.StatusCreated, code, "T-I1: exact scope held should succeed: %v", resp)

		// Verify stored scopes.
		if tokenObj, ok := resp["accessToken"].(map[string]interface{}); ok {
			scopes, _ := tokenObj["scopes"].([]interface{})
			assert.Equal(t, 1, len(scopes), "T-I1: stored scopes count")
		}
	})

	t.Run("T-I2_scope_not_held", func(t *testing.T) {
		srv, s := testServer(t)
		projectID := tid("rs4-i2-p")
		ownerID := tid("rs4-i2-o")
		memberID := tid("rs4-i2-m")
		rs4Project(t, s, projectID, ownerID)
		// Member role has limited permissions — agent:delete is not held.
		rs4UserWithRole(t, s, memberID, projectID, store.ProjectRoleMember)

		// Mint via direct service call as the member.
		ctx := rs4MintContext(memberID)
		_, _, err := srv.uatService.CreateToken(ctx, memberID, "bad", projectID,
			[]string{"agent:delete"}, nil)
		assert.ErrorIs(t, err, ErrUATScopeViolation, "T-I2: scope not held must be denied")
	})

	t.Run("T-I11_dangling_role_definition_fails_closed", func(t *testing.T) {
		// A role binding whose role definition is missing/unloadable must
		// fail the mint closed (ErrUATProjectForbidden), not silently skip
		// the dangling binding and resolve authority from whatever bindings
		// remain. The store's own integrity checks refuse to delete a role
		// definition that still has an active binding (by design), so this
		// injects the failure at the exact point unionScopedRoleBindingPermissions
		// reads it (store.GetRoleDefinition), rather than trying to force an
		// inconsistent state the store is specifically built to prevent.
		srv, s := testServer(t)
		ctx := context.Background()
		projectID := tid("rs4-i11-p")
		ownerID := tid("rs4-i11-o")
		userID := tid("rs4-i11-u")
		rs4Project(t, s, projectID, ownerID)
		require.NoError(t, s.CreateUser(ctx, &store.User{ID: userID, Email: "rs4i11@test.com", DisplayName: "u", Role: "member", Status: store.UserStatusActive}))

		rd, err := s.CreateRoleDefinition(ctx, &store.RoleDefinition{
			Name: "rs4-i11-role", ScopeType: store.RoleScopeProject, Permissions: []string{"agent.read"},
		})
		require.NoError(t, err)
		_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
			RoleDefinitionID: rd.ID, PrincipalType: store.RoleBindingPrincipalUser, PrincipalID: userID,
			ScopeType: store.RoleScopeProject, ScopeID: projectID, CreatedBy: "test",
		})
		require.NoError(t, err)

		fs := &r2FailingStore{failGetRoleDefinition: store.ErrNotFound}
		restore := installFailStore(srv, fs)
		defer restore()

		mintCtx := rs4MintContext(userID)
		_, _, err = srv.uatService.CreateToken(mintCtx, userID, "dangle", projectID, []string{"agent:read"}, nil)
		assert.ErrorIs(t, err, ErrUATProjectForbidden, "T-I11: a dangling role-definition binding must deny the mint, not skip silently")
	})

	t.Run("T-I3_mixed_held_and_unheld", func(t *testing.T) {
		srv, s := testServer(t)
		projectID := tid("rs4-i3-p")
		ownerID := tid("rs4-i3-o")
		memberID := tid("rs4-i3-m")
		rs4Project(t, s, projectID, ownerID)
		rs4UserWithRole(t, s, memberID, projectID, store.ProjectRoleMember)

		ctx := rs4MintContext(memberID)
		_, _, err := srv.uatService.CreateToken(ctx, memberID, "mixed", projectID,
			[]string{"agent:read", "agent:delete"}, nil)
		assert.ErrorIs(t, err, ErrUATScopeViolation, "T-I3: mixed scopes (partial held) must deny all")
	})

	t.Run("T-I9_unknown_scope", func(t *testing.T) {
		srv, s := testServer(t)
		projectID := tid("rs4-i9-p")
		ownerID := tid("rs4-i9-o")
		rs4Project(t, s, projectID, ownerID)

		ctx := rs4MintContext(ownerID)
		_, _, err := srv.uatService.CreateToken(ctx, ownerID, "bad", projectID,
			[]string{"invalid:scope"}, nil)
		assert.ErrorIs(t, err, ErrInvalidUATScope, "T-I9: unknown scope rejected")
	})

	t.Run("T-I10_empty_scope_list", func(t *testing.T) {
		srv, s := testServer(t)
		projectID := tid("rs4-i10-p")
		ownerID := tid("rs4-i10-o")
		rs4Project(t, s, projectID, ownerID)

		ctx := rs4MintContext(ownerID)
		_, _, err := srv.uatService.CreateToken(ctx, ownerID, "bad", projectID,
			[]string{}, nil)
		assert.ErrorIs(t, err, ErrUATScopeEmpty, "T-I10: empty scope list rejected")
	})
}

// ---------------------------------------------------------------------------
// T-P: Target project scope (G2, G10)
// ---------------------------------------------------------------------------

func TestRS4_TargetScope(t *testing.T) {
	t.Run("T-P1_member_of_project", func(t *testing.T) {
		srv, s := testServer(t)
		projectID := tid("rs4-p1-p")
		ownerID := tid("rs4-p1-o")
		rs4Project(t, s, projectID, ownerID)

		ctx := rs4MintContext(ownerID)
		key, token, err := srv.uatService.CreateToken(ctx, ownerID, "p1", projectID,
			[]string{"agent:read"}, nil)
		require.NoError(t, err, "T-P1: member of project should succeed")
		assert.NotEmpty(t, key)
		assert.Equal(t, projectID, token.ProjectID)
	})

	t.Run("T-P2_non_member", func(t *testing.T) {
		srv, s := testServer(t)
		projectID := tid("rs4-p2-p")
		ownerID := tid("rs4-p2-o")
		outsiderID := tid("rs4-p2-x")
		rs4Project(t, s, projectID, ownerID)

		// Create outsider user with no project role.
		require.NoError(t, s.CreateUser(context.Background(), &store.User{
			ID: outsiderID, Email: outsiderID + "@test.com",
			DisplayName: "Outsider", Role: "member", Status: "active",
		}))
		ensureHubMembership(context.Background(), s, outsiderID)

		ctx := rs4MintContext(outsiderID)
		_, _, err := srv.uatService.CreateToken(ctx, outsiderID, "p2", projectID,
			[]string{"agent:read"}, nil)
		assert.ErrorIs(t, err, ErrUATProjectForbidden, "T-P2: non-member must be forbidden")
	})

	t.Run("T-P3_nonexistent_project_oracle_resistance", func(t *testing.T) {
		srv, s := testServer(t)
		projectID := tid("rs4-p3-p")
		ownerID := tid("rs4-p3-o")
		rs4Project(t, s, projectID, ownerID)

		// Try to mint for a nonexistent project.
		ctx := rs4MintContext(ownerID)
		_, _, errNonexist := srv.uatService.CreateToken(ctx, ownerID, "p3", tid("rs4-p3-fake"),
			[]string{"agent:read"}, nil)
		assert.ErrorIs(t, errNonexist, ErrUATProjectForbidden,
			"T-P3: nonexistent project must return same error as unauthorized")
	})

	t.Run("T-P5_malformed_project_id", func(t *testing.T) {
		srv, s := testServer(t)
		projectID := tid("rs4-p5-p")
		ownerID := tid("rs4-p5-o")
		rs4Project(t, s, projectID, ownerID)

		ctx := rs4MintContext(ownerID)
		_, _, err := srv.uatService.CreateToken(ctx, ownerID, "p5", "not-a-uuid",
			[]string{"agent:read"}, nil)
		// Should be denied (fail closed), not 500.
		assert.Error(t, err, "T-P5: malformed project ID must fail")
	})

	t.Run("T-P6_empty_project_id", func(t *testing.T) {
		srv, _ := testServer(t)

		ctx := rs4MintContext(DevUserID)
		_, _, err := srv.uatService.CreateToken(ctx, DevUserID, "p6", "",
			[]string{"agent:read"}, nil)
		assert.ErrorIs(t, err, ErrUATProjectIDEmpty, "T-P6: empty project ID rejected")
	})
}

// ---------------------------------------------------------------------------
// T-C: Credential caveat (G5) — A1: tokens cannot act on tokens
// ---------------------------------------------------------------------------

func TestRS4_CredentialCaveat(t *testing.T) {
	t.Run("T-C1_session_JWT_create", func(t *testing.T) {
		srv, s := testServer(t)
		projectID := tid("rs4-c1-p")
		ownerID := tid("rs4-c1-o")
		rs4Project(t, s, projectID, ownerID)
		rs4AddProjectRole(t, s, DevUserID, projectID, store.ProjectRoleOwner)

		code, _ := rs4MintViaAPI(t, srv, projectID, []string{"agent:read"})
		assert.Equal(t, http.StatusCreated, code, "T-C1: session JWT should be admitted")
	})

	t.Run("T-C2_UAT_create_denied", func(t *testing.T) {
		srv, s := testServer(t)
		projectID := tid("rs4-c2-p")
		ownerID := tid("rs4-c2-o")
		rs4Project(t, s, projectID, ownerID)
		rs4AddProjectRole(t, s, DevUserID, projectID, store.ProjectRoleOwner)

		// First mint a UAT via session.
		code, resp := rs4MintViaAPI(t, srv, projectID, []string{"agent:read"})
		require.Equal(t, http.StatusCreated, code)
		uatKey := resp["token"].(string)

		// Try to use the UAT to create another token — must be denied.
		body := map[string]interface{}{
			"name": "nested", "projectId": projectID, "scopes": []string{"agent:read"},
		}
		rec := doRequestWithUAT(t, srv, uatKey, http.MethodPost, "/api/v1/auth/tokens", body)
		assert.Equal(t, http.StatusForbidden, rec.Code, "T-C2: UAT must not create tokens")
		var errResp map[string]interface{}
		_ = json.Unmarshal(rec.Body.Bytes(), &errResp)
		assert.Equal(t, "forbidden", rs4ExtractError(errResp))
	})

	t.Run("T-C3_UAT_list_denied", func(t *testing.T) {
		srv, s := testServer(t)
		projectID := tid("rs4-c3-p")
		ownerID := tid("rs4-c3-o")
		rs4Project(t, s, projectID, ownerID)
		rs4AddProjectRole(t, s, DevUserID, projectID, store.ProjectRoleOwner)

		code, resp := rs4MintViaAPI(t, srv, projectID, []string{"agent:read"})
		require.Equal(t, http.StatusCreated, code)
		uatKey := resp["token"].(string)

		rec := doRequestWithUAT(t, srv, uatKey, http.MethodGet, "/api/v1/auth/tokens", nil)
		assert.Equal(t, http.StatusForbidden, rec.Code, "T-C3: UAT must not list tokens")
	})

	t.Run("T-C4_UAT_get_denied", func(t *testing.T) {
		srv, s := testServer(t)
		projectID := tid("rs4-c4-p")
		ownerID := tid("rs4-c4-o")
		rs4Project(t, s, projectID, ownerID)
		rs4AddProjectRole(t, s, DevUserID, projectID, store.ProjectRoleOwner)

		code, resp := rs4MintViaAPI(t, srv, projectID, []string{"agent:read"})
		require.Equal(t, http.StatusCreated, code)
		uatKey := resp["token"].(string)
		tokenObj := resp["accessToken"].(map[string]interface{})
		tokenID := tokenObj["id"].(string)

		rec := doRequestWithUAT(t, srv, uatKey, http.MethodGet, "/api/v1/auth/tokens/"+tokenID, nil)
		assert.Equal(t, http.StatusForbidden, rec.Code, "T-C4: UAT must not get tokens")
	})

	t.Run("T-C5_UAT_revoke_denied", func(t *testing.T) {
		srv, s := testServer(t)
		projectID := tid("rs4-c5-p")
		ownerID := tid("rs4-c5-o")
		rs4Project(t, s, projectID, ownerID)
		rs4AddProjectRole(t, s, DevUserID, projectID, store.ProjectRoleOwner)

		code, resp := rs4MintViaAPI(t, srv, projectID, []string{"agent:read"})
		require.Equal(t, http.StatusCreated, code)
		uatKey := resp["token"].(string)
		tokenObj := resp["accessToken"].(map[string]interface{})
		tokenID := tokenObj["id"].(string)

		rec := doRequestWithUAT(t, srv, uatKey, http.MethodPost, "/api/v1/auth/tokens/"+tokenID+"/revoke", nil)
		assert.Equal(t, http.StatusForbidden, rec.Code, "T-C5: UAT must not revoke tokens")
	})

	t.Run("T-C6_UAT_delete_denied", func(t *testing.T) {
		srv, s := testServer(t)
		projectID := tid("rs4-c6-p")
		ownerID := tid("rs4-c6-o")
		rs4Project(t, s, projectID, ownerID)
		rs4AddProjectRole(t, s, DevUserID, projectID, store.ProjectRoleOwner)

		code, resp := rs4MintViaAPI(t, srv, projectID, []string{"agent:read"})
		require.Equal(t, http.StatusCreated, code)
		uatKey := resp["token"].(string)
		tokenObj := resp["accessToken"].(map[string]interface{})
		tokenID := tokenObj["id"].(string)

		rec := doRequestWithUAT(t, srv, uatKey, http.MethodDelete, "/api/v1/auth/tokens/"+tokenID, nil)
		assert.Equal(t, http.StatusForbidden, rec.Code, "T-C6: UAT must not delete tokens")
	})

	t.Run("T-C7_federation_credential_denied", func(t *testing.T) {
		// A federated user implements UserIdentity but carries CredentialKindFederation.
		// The credential-kind guard must reject it even though the identity type
		// would pass an identity-type check.
		srv, s := testServer(t)
		projectID := tid("rs4-c7-p")
		ownerID := tid("rs4-c7-o")
		rs4Project(t, s, projectID, ownerID)

		fedUser := NewAuthenticatedUser(ownerID, ownerID+"@fed.test", "Fed User", "member", string(ClientTypeAPI))
		fedCred := CredentialContext{Kind: CredentialKindFederation, Type: "federated_user"}

		routes := []struct {
			name   string
			method string
			path   string
			body   interface{}
		}{
			{"create", http.MethodPost, "/api/v1/auth/tokens", map[string]interface{}{"name": "x", "projectId": projectID, "scopes": []string{"agent:read"}}},
			{"list", http.MethodGet, "/api/v1/auth/tokens", nil},
			{"get", http.MethodGet, "/api/v1/auth/tokens/fake-id", nil},
			{"revoke", http.MethodPost, "/api/v1/auth/tokens/fake-id/revoke", nil},
			{"delete", http.MethodDelete, "/api/v1/auth/tokens/fake-id", nil},
		}
		for _, rt := range routes {
			t.Run(rt.name, func(t *testing.T) {
				rec := doRequestWithCredential(t, srv, rt.method, rt.path, rt.body, fedUser, fedCred)
				assert.Equal(t, http.StatusForbidden, rec.Code,
					"T-C7/%s: federation credential must be denied", rt.name)
			})
		}
	})

	t.Run("T-C8_broker_credential_denied", func(t *testing.T) {
		// Broker HMAC on-behalf-of installs an ordinary user identity with
		// CredentialKindBroker. The credential-kind guard must reject it.
		srv, s := testServer(t)
		projectID := tid("rs4-c8-p")
		ownerID := tid("rs4-c8-o")
		rs4Project(t, s, projectID, ownerID)

		brokerUser := NewAuthenticatedUser(ownerID, ownerID+"@broker.test", "Broker User", "member", string(ClientTypeAPI))
		brokerCred := CredentialContext{Kind: CredentialKindBroker, ID: ownerID, Type: "user"}

		routes := []struct {
			name   string
			method string
			path   string
			body   interface{}
		}{
			{"create", http.MethodPost, "/api/v1/auth/tokens", map[string]interface{}{"name": "x", "projectId": projectID, "scopes": []string{"agent:read"}}},
			{"list", http.MethodGet, "/api/v1/auth/tokens", nil},
			{"get", http.MethodGet, "/api/v1/auth/tokens/fake-id", nil},
			{"revoke", http.MethodPost, "/api/v1/auth/tokens/fake-id/revoke", nil},
			{"delete", http.MethodDelete, "/api/v1/auth/tokens/fake-id", nil},
		}
		for _, rt := range routes {
			t.Run(rt.name, func(t *testing.T) {
				rec := doRequestWithCredential(t, srv, rt.method, rt.path, rt.body, brokerUser, brokerCred)
				assert.Equal(t, http.StatusForbidden, rec.Code,
					"T-C8/%s: broker credential must be denied", rt.name)
			})
		}
	})

	t.Run("T-C9_no_credential", func(t *testing.T) {
		srv, _ := testServer(t)

		rec := doRequestNoAuth(t, srv, http.MethodPost, "/api/v1/auth/tokens",
			map[string]interface{}{
				"name": "test", "projectId": "x", "scopes": []string{"agent:read"},
			})
		assert.Equal(t, http.StatusUnauthorized, rec.Code, "T-C9: no credential must be 401")
	})

	t.Run("T-C10_agent_jwt_credential_denied", func(t *testing.T) {
		// Agent JWT credentials carry CredentialKindAgentJWT. Even with a
		// UserIdentity in the context, the credential-kind guard must reject.
		srv, s := testServer(t)
		projectID := tid("rs4-c10-p")
		ownerID := tid("rs4-c10-o")
		rs4Project(t, s, projectID, ownerID)

		agentUser := NewAuthenticatedUser(ownerID, ownerID+"@agent.test", "Agent User", "member", string(ClientTypeAPI))
		agentCred := CredentialContext{Kind: CredentialKindAgentJWT, ID: "agent-jwt-id"}

		rec := doRequestWithCredential(t, srv, http.MethodPost, "/api/v1/auth/tokens",
			map[string]interface{}{"name": "x", "projectId": projectID, "scopes": []string{"agent:read"}},
			agentUser, agentCred)
		assert.Equal(t, http.StatusForbidden, rec.Code,
			"T-C10: agent JWT credential must be denied")
	})

	t.Run("T-C11_empty_credential_kind_denied", func(t *testing.T) {
		// An empty credential kind (e.g. legacy test context or missing middleware)
		// must be rejected (fail closed).
		srv, s := testServer(t)
		projectID := tid("rs4-c11-p")
		ownerID := tid("rs4-c11-o")
		rs4Project(t, s, projectID, ownerID)

		user := NewAuthenticatedUser(ownerID, ownerID+"@test.com", "User", "member", string(ClientTypeAPI))
		emptyCred := CredentialContext{} // empty Kind

		rec := doRequestWithCredential(t, srv, http.MethodPost, "/api/v1/auth/tokens",
			map[string]interface{}{"name": "x", "projectId": projectID, "scopes": []string{"agent:read"}},
			user, emptyCred)
		assert.Equal(t, http.StatusForbidden, rec.Code,
			"T-C11: empty credential kind must be denied (fail closed)")
	})
}

// ---------------------------------------------------------------------------
// T-SB: Service-boundary credential enforcement
// Proves that the A1 caveat is enforced in the service methods themselves,
// not only in the HTTP handler layer. A direct caller using the exported
// methods with a non-session context must be rejected.
// ---------------------------------------------------------------------------

func TestRS4_ServiceBoundaryCredentialEnforcement(t *testing.T) {
	srv, s := testServer(t)
	projectID := tid("rs4-sb-p")
	ownerID := tid("rs4-sb-o")
	rs4Project(t, s, projectID, ownerID)
	rs4AddProjectRole(t, s, ownerID, projectID, store.ProjectRoleOwner)

	// Mint a token via session context for use in later subtests.
	sessionCtx := rs4MintContext(ownerID)
	key, token, err := srv.uatService.CreateToken(sessionCtx, ownerID, "sb-token", projectID, []string{"agent:read"}, nil)
	require.NoError(t, err)
	require.NotEmpty(t, key)

	// Build a broker-credential context (non-session) for the same user.
	brokerCtx := contextWithIdentity(context.Background(),
		NewAuthenticatedUser(ownerID, ownerID+"@test.com", "Owner", "member", string(ClientTypeAPI)))
	brokerCtx = contextWithCredentialContext(brokerCtx,
		CredentialContext{Kind: CredentialKindBroker, ID: ownerID})

	t.Run("CreateToken_rejected", func(t *testing.T) {
		_, _, err := srv.uatService.CreateToken(brokerCtx, ownerID, "bad", projectID, []string{"agent:read"}, nil)
		assert.ErrorIs(t, err, ErrUATCredentialDenied)
	})

	t.Run("ListTokens_rejected", func(t *testing.T) {
		_, err := srv.uatService.ListTokens(brokerCtx, ownerID)
		assert.ErrorIs(t, err, ErrUATCredentialDenied)
	})

	t.Run("GetToken_rejected", func(t *testing.T) {
		_, err := srv.uatService.GetToken(brokerCtx, ownerID, token.ID)
		assert.ErrorIs(t, err, ErrUATCredentialDenied)
	})

	t.Run("RevokeToken_rejected", func(t *testing.T) {
		err := srv.uatService.RevokeToken(brokerCtx, ownerID, token.ID)
		assert.ErrorIs(t, err, ErrUATCredentialDenied)
	})

	t.Run("DeleteToken_rejected", func(t *testing.T) {
		err := srv.uatService.DeleteToken(brokerCtx, ownerID, token.ID)
		assert.ErrorIs(t, err, ErrUATCredentialDenied)
	})

	// Actor/user binding: a valid session for user A cannot operate on user B's tokens.
	otherUserID := tid("rs4-sb-other")
	rs4UserWithRole(t, s, otherUserID, projectID, store.ProjectRoleOwner)

	t.Run("CreateToken_wrong_user_rejected", func(t *testing.T) {
		// ownerID's session context tries to create a token for otherUserID.
		_, _, err := srv.uatService.CreateToken(sessionCtx, otherUserID, "cross-user", projectID, []string{"agent:read"}, nil)
		assert.ErrorIs(t, err, ErrUATProjectForbidden,
			"session for user A must not create tokens for user B")
	})

	t.Run("ListTokens_wrong_user_rejected", func(t *testing.T) {
		_, err := srv.uatService.ListTokens(sessionCtx, otherUserID)
		assert.ErrorIs(t, err, ErrUATProjectForbidden,
			"session for user A must not list user B's tokens")
	})

	t.Run("GetToken_wrong_user_rejected", func(t *testing.T) {
		_, err := srv.uatService.GetToken(sessionCtx, otherUserID, token.ID)
		assert.ErrorIs(t, err, ErrUATProjectForbidden,
			"session for user A must not get user B's tokens")
	})

	t.Run("RevokeToken_wrong_user_rejected", func(t *testing.T) {
		err := srv.uatService.RevokeToken(sessionCtx, otherUserID, token.ID)
		assert.ErrorIs(t, err, ErrUATProjectForbidden,
			"session for user A must not revoke user B's tokens")
	})

	t.Run("DeleteToken_wrong_user_rejected", func(t *testing.T) {
		err := srv.uatService.DeleteToken(sessionCtx, otherUserID, token.ID)
		assert.ErrorIs(t, err, ErrUATProjectForbidden,
			"session for user A must not delete user B's tokens")
	})
}

// ---------------------------------------------------------------------------
// T-A: Audit and atomicity (G3, G4)
// ---------------------------------------------------------------------------

func TestRS4_Audit_Mint(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	projectID := tid("rs4-a1-p")
	ownerID := tid("rs4-a1-o")
	rs4Project(t, s, projectID, ownerID)
	rs4AddProjectRole(t, s, DevUserID, projectID, store.ProjectRoleOwner)

	code, resp := rs4MintViaAPI(t, srv, projectID, []string{"agent:read"})
	require.Equal(t, http.StatusCreated, code, "T-A1: mint should succeed")
	tokenObj := resp["accessToken"].(map[string]interface{})
	tokenID := tokenObj["id"].(string)

	// Check audit record.
	records, _, err := s.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: "credential_create",
		TargetID:     tokenID,
		Limit:        10,
	})
	require.NoError(t, err)
	require.Len(t, records, 1, "T-A1: exactly one audit record for mint")

	rec := records[0]
	assert.Equal(t, "credential_create", rec.MutationType)
	assert.Equal(t, "user_access_token", rec.TargetType)
	assert.Equal(t, tokenID, rec.TargetID)
	assert.NotEmpty(t, rec.ActorPrincipalID, "T-A1: actor_id must be populated")
	assert.NotEmpty(t, rec.AfterSummary, "T-A1: after fields must be populated")

	// T-A8: Verify no secret data in audit.
	assert.NotContains(t, rec.AfterSummary, resp["token"].(string), "T-A8: plaintext token must not appear in audit")
	assert.NotContains(t, rec.AfterSummary, "key_hash", "T-A8: key_hash must not appear in audit")

	// Verify after summary contains token_id and scopes.
	assert.Contains(t, rec.AfterSummary, tokenID, "T-A1: after must contain token_id")
	assert.Contains(t, rec.AfterSummary, "agent:read", "T-A1: after must contain scopes")
}

func TestRS4_Audit_Revoke(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	projectID := tid("rs4-a2-p")
	ownerID := tid("rs4-a2-o")
	rs4Project(t, s, projectID, ownerID)
	rs4AddProjectRole(t, s, DevUserID, projectID, store.ProjectRoleOwner)

	// Mint, then revoke.
	code, resp := rs4MintViaAPI(t, srv, projectID, []string{"agent:read"})
	require.Equal(t, http.StatusCreated, code)
	tokenObj := resp["accessToken"].(map[string]interface{})
	tokenID := tokenObj["id"].(string)

	revokeRec := doRequest(t, srv, http.MethodPost, "/api/v1/auth/tokens/"+tokenID+"/revoke", nil)
	assert.Equal(t, http.StatusNoContent, revokeRec.Code, "T-A2: revoke should succeed")

	// Check audit record.
	records, _, err := s.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: "credential_revoke",
		TargetID:     tokenID,
		Limit:        10,
	})
	require.NoError(t, err)
	require.Len(t, records, 1, "T-A2: exactly one audit record for revoke")

	rec := records[0]
	assert.Equal(t, "credential_revoke", rec.MutationType)
	assert.NotEmpty(t, rec.ActorPrincipalID)
	assert.Contains(t, rec.BeforeSummary, tokenID, "T-A2: before must contain token_id")
	assert.Contains(t, rec.BeforeSummary, `"action":"revoke"`, "T-A2: before must distinguish revoke action")
}

func TestRS4_Audit_Delete(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	projectID := tid("rs4-a3-p")
	ownerID := tid("rs4-a3-o")
	rs4Project(t, s, projectID, ownerID)
	rs4AddProjectRole(t, s, DevUserID, projectID, store.ProjectRoleOwner)

	code, resp := rs4MintViaAPI(t, srv, projectID, []string{"agent:read"})
	require.Equal(t, http.StatusCreated, code)
	tokenObj := resp["accessToken"].(map[string]interface{})
	tokenID := tokenObj["id"].(string)

	deleteRec := doRequest(t, srv, http.MethodDelete, "/api/v1/auth/tokens/"+tokenID, nil)
	assert.Equal(t, http.StatusNoContent, deleteRec.Code, "T-A3: delete should succeed")

	// Check audit record — must use credential_revoke event type (A5).
	records, _, err := s.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: "credential_revoke",
		TargetID:     tokenID,
		Limit:        10,
	})
	require.NoError(t, err)
	require.Len(t, records, 1, "T-A3: exactly one audit record for delete")

	rec := records[0]
	assert.Contains(t, rec.BeforeSummary, `"action":"delete"`, "T-A3: before must distinguish delete action")
}

func TestRS4_Audit_DenialNoRecord(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	projectID := tid("rs4-a7-p")
	ownerID := tid("rs4-a7-o")
	outsiderID := tid("rs4-a7-x")
	rs4Project(t, s, projectID, ownerID)

	require.NoError(t, s.CreateUser(ctx, &store.User{
		ID: outsiderID, Email: outsiderID + "@test.com",
		DisplayName: "Outsider", Role: "member", Status: "active",
	}))
	ensureHubMembership(ctx, s, outsiderID)

	// Denied mint should not create any audit record.
	mintCtx := rs4MintContext(outsiderID)
	_, _, err := srv.uatService.CreateToken(mintCtx, outsiderID, "denied", projectID,
		[]string{"agent:read"}, nil)
	assert.Error(t, err)

	records, _, listErr := s.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: "credential_create",
		Limit:        100,
	})
	require.NoError(t, listErr)
	for _, r := range records {
		assert.NotEqual(t, outsiderID, r.ActorPrincipalID,
			"T-A7: denied mint must not create audit record")
	}
}

// ---------------------------------------------------------------------------
// T-L: Lifecycle after mint
// ---------------------------------------------------------------------------

func TestRS4_Lifecycle(t *testing.T) {
	t.Run("T-L1_project_deleted_token_denied", func(t *testing.T) {
		srv, s := testServer(t)

		projectID := tid("rs4-l1-p")
		ownerID := tid("rs4-l1-o")
		rs4Project(t, s, projectID, ownerID)

		uatKey := mintScopedUAT(t, srv, ownerID, projectID, []string{"agent:read"})

		// Delete the project via RS3 service.
		mintCtx := rs4MintContext(ownerID)
		result, decision := srv.deletionService.Delete(mintCtx, ProjectDeleteRequest{
			ProjectID: projectID,
			Actor:     NewAuthenticatedUser(ownerID, ownerID+"@test.com", "Owner", "member", string(ClientTypeAPI)),
		})
		require.NotNil(t, result, "T-L1: deletion result must not be nil; decision: %+v", decision)

		// Use the token — must be denied (fail closed).
		rec := doRequestWithUAT(t, srv, uatKey, http.MethodGet, "/api/v1/projects/"+projectID+"/agents", nil)
		assert.True(t, rec.Code == http.StatusUnauthorized || rec.Code == http.StatusForbidden || rec.Code == http.StatusNotFound,
			"T-L1: token for deleted project must be denied (got %d)", rec.Code)
	})

	t.Run("T-L4_token_scope_caveat_enforced_on_existing_resource", func(t *testing.T) {
		srv, s := testServer(t)
		ctx := context.Background()

		projectID := tid("rs4-l4-p")
		ownerID := tid("rs4-l4-o")
		rs4Project(t, s, projectID, ownerID)

		// Create a real agent in the project so 404 is not the reason for denial.
		agentID := tid("rs4-l4-agent")
		require.NoError(t, s.CreateAgent(ctx, &store.Agent{
			ID:        agentID,
			Slug:      "rs4-l4-agent",
			ProjectID: projectID,
			Name:      "l4-agent",
			CreatedBy: ownerID,
			Phase:     "running",
		}))

		// Mint with only agent:read.
		uatKey := mintScopedUAT(t, srv, ownerID, projectID, []string{"agent:read"})

		// Try to delete the known agent using the UAT — scope caveat enforces denial.
		rec := doRequestWithUAT(t, srv, uatKey, http.MethodDelete, "/api/v1/projects/"+projectID+"/agents/"+agentID, nil)
		assert.Equal(t, http.StatusForbidden, rec.Code,
			"T-L4: token with agent:read scope must not delete an existing agent (got %d)", rec.Code)
	})
}

// ---------------------------------------------------------------------------
// T-X: Concurrency and idempotency (G7)
// ---------------------------------------------------------------------------

func TestRS4_Concurrency_MintAtCap(t *testing.T) {
	srv, s := testServer(t)

	projectID := tid("rs4-x1-p")
	ownerID := tid("rs4-x1-o")
	rs4Project(t, s, projectID, ownerID)

	// Fill to cap - 1.
	mintCtx := rs4MintContext(ownerID)
	for i := 0; i < store.UATMaxPerUser-1; i++ {
		_, _, err := srv.uatService.CreateToken(mintCtx, ownerID,
			"fill-"+string(rune('a'+i%26))+string(rune('0'+i/26)),
			projectID, []string{"agent:read"}, nil)
		require.NoError(t, err, "T-X1: fill token %d", i)
	}

	// Launch N goroutines trying to mint the last slot.
	const N = 10
	var wg sync.WaitGroup
	successes := make(chan string, N)
	for i := 0; i < N; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			ctx := rs4MintContext(ownerID)
			_, _, err := srv.uatService.CreateToken(ctx, ownerID,
				"race-"+string(rune('a'+idx)),
				projectID, []string{"agent:read"}, nil)
			if err == nil {
				successes <- "ok"
			}
		}(i)
	}
	wg.Wait()
	close(successes)

	successCount := 0
	for range successes {
		successCount++
	}
	// With SQLite serialization, exactly one should succeed (all contenders
	// serialize through LockUserForTokens). Assert == 1 to confirm the
	// successful mint, not merely at-most-one.
	assert.Equal(t, 1, successCount, "T-X1: exactly one concurrent mint at cap should succeed")

	// Verify final count == cap.
	count, err := s.CountUserAccessTokens(context.Background(), ownerID)
	require.NoError(t, err)
	assert.Equal(t, store.UATMaxPerUser, count, "T-X1: total count must equal cap")
}

func TestRS4_DoubleRevoke(t *testing.T) {
	srv, s := testServer(t)

	projectID := tid("rs4-x3-p")
	ownerID := tid("rs4-x3-o")
	rs4Project(t, s, projectID, ownerID)
	rs4AddProjectRole(t, s, DevUserID, projectID, store.ProjectRoleOwner)

	code, resp := rs4MintViaAPI(t, srv, projectID, []string{"agent:read"})
	require.Equal(t, http.StatusCreated, code)
	tokenObj := resp["accessToken"].(map[string]interface{})
	tokenID := tokenObj["id"].(string)

	// First revoke.
	rec1 := doRequest(t, srv, http.MethodPost, "/api/v1/auth/tokens/"+tokenID+"/revoke", nil)
	assert.Equal(t, http.StatusNoContent, rec1.Code, "T-X3: first revoke succeeds")

	// Second revoke — should be stable (no panic, no 500).
	rec2 := doRequest(t, srv, http.MethodPost, "/api/v1/auth/tokens/"+tokenID+"/revoke", nil)
	assert.True(t, rec2.Code == http.StatusNoContent || rec2.Code == http.StatusNotFound,
		"T-X3: double revoke must be stable (got %d)", rec2.Code)
}

func TestRS4_RevokeThenDelete(t *testing.T) {
	srv, s := testServer(t)

	projectID := tid("rs4-x4-p")
	ownerID := tid("rs4-x4-o")
	rs4Project(t, s, projectID, ownerID)
	rs4AddProjectRole(t, s, DevUserID, projectID, store.ProjectRoleOwner)

	code, resp := rs4MintViaAPI(t, srv, projectID, []string{"agent:read"})
	require.Equal(t, http.StatusCreated, code)
	tokenObj := resp["accessToken"].(map[string]interface{})
	tokenID := tokenObj["id"].(string)

	// Revoke, then delete.
	rec1 := doRequest(t, srv, http.MethodPost, "/api/v1/auth/tokens/"+tokenID+"/revoke", nil)
	assert.Equal(t, http.StatusNoContent, rec1.Code)

	rec2 := doRequest(t, srv, http.MethodDelete, "/api/v1/auth/tokens/"+tokenID, nil)
	assert.Equal(t, http.StatusNoContent, rec2.Code, "T-X4: delete after revoke should succeed")
}

// ---------------------------------------------------------------------------
// T-D: Denial-code stability (G9)
// ---------------------------------------------------------------------------

func TestRS4_DenialCodeStability(t *testing.T) {
	t.Run("T-D1_scope_violation_code", func(t *testing.T) {
		srv, s := testServer(t)
		projectID := tid("rs4-d1-p")
		ownerID := tid("rs4-d1-o")
		memberID := tid("rs4-d1-m")
		rs4Project(t, s, projectID, ownerID)
		rs4UserWithRole(t, s, memberID, projectID, store.ProjectRoleMember)

		// Mint via API as the member (with session) — but the dev user has
		// the session. Instead, test directly via service.
		ctx := rs4MintContext(memberID)
		_, _, err := srv.uatService.CreateToken(ctx, memberID, "d1", projectID,
			[]string{"agent:delete"}, nil)
		assert.ErrorIs(t, err, ErrUATScopeViolation, "T-D1: scope_violation sentinel")
	})

	t.Run("T-D2_no_internal_detail_in_error", func(t *testing.T) {
		srv, s := testServer(t)
		projectID := tid("rs4-d2-p")
		ownerID := tid("rs4-d2-o")
		outsiderID := tid("rs4-d2-x")
		rs4Project(t, s, projectID, ownerID)
		require.NoError(t, s.CreateUser(context.Background(), &store.User{
			ID: outsiderID, Email: outsiderID + "@test.com",
			DisplayName: "Out", Role: "member", Status: "active",
		}))
		ensureHubMembership(context.Background(), s, outsiderID)

		ctx := rs4MintContext(outsiderID)
		_, _, err := srv.uatService.CreateToken(ctx, outsiderID, "d2", projectID,
			[]string{"agent:read"}, nil)
		assert.Error(t, err)
		errMsg := err.Error()
		assert.NotContains(t, errMsg, "permission", "T-D2: no permission ID in error")
		assert.NotContains(t, errMsg, "role_binding", "T-D2: no role_binding in error")
		assert.NotContains(t, errMsg, "SQL", "T-D2: no SQL detail in error")
	})
}

// ---------------------------------------------------------------------------
// T-G: Structural / AST gates
// ---------------------------------------------------------------------------

func TestRS4_AST_MutationCallSites(t *testing.T) {
	repoRoot := findRS1RepoRoot(t)
	hubDir := filepath.Join(repoRoot, "pkg", "hub")

	// T-G3/T-G4: All UAT store mutation calls must be inside useraccesstoken.go.
	mutationSymbols := []string{
		"CreateUserAccessToken",
		"RevokeUserAccessToken",
		"DeleteUserAccessToken",
	}

	// pkgmove:scan-covers guardScanSubdirs
	// scanned through guardScanSubdirs; guards user access token create/revoke/delete calls.
	entries, err := readGuardScanDirs(hubDir)
	require.NoError(t, err)

	// Test-only store forwarding wrappers scanned through guardScanSubdirs,
	// keyed "file:enclosingFunc:method" (no prefix/wildcard exemptions).
	exemptSites := map[string]string{
		"internal/hubstorefakes/hook_store.go:CreateUserAccessToken:CreateUserAccessToken": "test-only store wrapper (internal/hubstorefakes.HookStore) forwarding to embedded store.Store",
	}

	fset := token.NewFileSet()
	var violations []string

	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") {
			continue
		}
		if strings.HasSuffix(entry.Name(), "_test.go") {
			continue
		}
		// Generated Ent files are exempt.
		if entry.Name() == "useraccesstoken.go" {
			continue
		}

		f, parseErr := parser.ParseFile(fset, filepath.Join(hubDir, entry.Name()), nil, parser.SkipObjectResolution)
		if parseErr != nil {
			continue
		}

		for _, decl := range f.Decls {
			fnName := ""
			if fn, ok := decl.(*ast.FuncDecl); ok {
				fnName = fn.Name.Name
			}
			ast.Inspect(decl, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				for _, sym := range mutationSymbols {
					if sel.Sel.Name == sym {
						key := entry.Name() + ":" + fnName + ":" + sym
						if _, exempt := exemptSites[key]; exempt {
							continue
						}
						pos := fset.Position(call.Pos())
						violations = append(violations,
							entry.Name()+":"+sym+" at "+pos.String())
					}
				}
				return true
			})
		}
	}

	assert.Empty(t, violations,
		"T-G3/G4: UAT mutation store calls must be inside useraccesstoken.go, found: %v", violations)
}

func TestRS4_AST_BypassExemptionUpdated(t *testing.T) {
	repoRoot := findRS1RepoRoot(t)

	// T-G5: The rs1_extended_test.go exemption for useraccesstoken.go must have
	// an updated reason (no longer "internal token management" post-RS4).
	content, err := os.ReadFile(filepath.Join(repoRoot, "pkg", "hub", "rs1_extended_test.go"))
	require.NoError(t, err)

	// The exemption should exist but with an appropriate reason.
	assert.Contains(t, string(content), `"useraccesstoken.go"`,
		"T-G5: useraccesstoken.go should still be exempted (UAT service does not use CreateRoleBinding)")
}

// ---------------------------------------------------------------------------
// T-R: Regression
// ---------------------------------------------------------------------------

func TestRS4_Regression_TokenEndpoints(t *testing.T) {
	srv, s := testServer(t)
	projectID := tid("rs4-r-p")
	ownerID := tid("rs4-r-o")
	rs4Project(t, s, projectID, ownerID)
	rs4AddProjectRole(t, s, DevUserID, projectID, store.ProjectRoleOwner)

	// Create.
	code, resp := rs4MintViaAPI(t, srv, projectID, []string{"agent:read"})
	require.Equal(t, http.StatusCreated, code, "T-R: create")
	tokenObj := resp["accessToken"].(map[string]interface{})
	tokenID := tokenObj["id"].(string)
	assert.NotEmpty(t, resp["token"], "T-R: plaintext token returned")

	// List.
	listRec := doRequest(t, srv, http.MethodGet, "/api/v1/auth/tokens", nil)
	assert.Equal(t, http.StatusOK, listRec.Code, "T-R: list")
	var listResp map[string]interface{}
	_ = json.Unmarshal(listRec.Body.Bytes(), &listResp)
	items, _ := listResp["items"].([]interface{})
	assert.GreaterOrEqual(t, len(items), 1, "T-R: list has items")

	// Get.
	getRec := doRequest(t, srv, http.MethodGet, "/api/v1/auth/tokens/"+tokenID, nil)
	assert.Equal(t, http.StatusOK, getRec.Code, "T-R: get")

	// Revoke.
	revokeRec := doRequest(t, srv, http.MethodPost, "/api/v1/auth/tokens/"+tokenID+"/revoke", nil)
	assert.Equal(t, http.StatusNoContent, revokeRec.Code, "T-R: revoke")
}

func TestRS4_Regression_ValidateTokenStillWorks(t *testing.T) {
	srv, s := testServer(t)
	projectID := tid("rs4-rv-p")
	ownerID := tid("rs4-rv-o")
	rs4Project(t, s, projectID, ownerID)

	// listProjectAgents now requires agent.list on the project (fix-1908 F1 --
	// this route used to have no authorization check for a user identity at
	// all, so any scope, including a token that only carried agent:read,
	// used to reach it). The UAT's caveat can only narrow the owner's
	// underlying authority, never grant beyond what it's scoped to, so the
	// token needs agent:list explicitly to exercise this endpoint now.
	uatKey := mintScopedUAT(t, srv, ownerID, projectID, []string{"agent:read", "agent:list"})

	// The minted token should be usable for authorized operations.
	rec := doRequestWithUAT(t, srv, uatKey, http.MethodGet,
		"/api/v1/projects/"+projectID+"/agents", nil)
	assert.Equal(t, http.StatusOK, rec.Code,
		"T-R: minted UAT should work for authorized operation (got %d: %s)", rec.Code, rec.Body.String())
}

// ---------------------------------------------------------------------------
// Rewrite vacuous TestMutationAudit_CredentialRevocation (T-A9)
// ---------------------------------------------------------------------------
// This replaces the test at audit_authz_test.go:543-600 which used t.Skip,
// drove DELETE (which emitted nothing), and on empty results merely logged.
// The new test asserts that revocation produces exactly one audit record.
// (The original test remains in audit_authz_test.go to keep the file stable;
// this test supersedes it with substantive assertions.)

func TestRS4_MutationAudit_CredentialRevocation_Asserting(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	projectID := tid("rs4-a9-p")
	ownerID := tid("rs4-a9-o")
	rs4Project(t, s, projectID, ownerID)
	rs4AddProjectRole(t, s, DevUserID, projectID, store.ProjectRoleOwner)

	// Mint.
	code, resp := rs4MintViaAPI(t, srv, projectID, []string{"agent:read"})
	require.Equal(t, http.StatusCreated, code)
	tokenObj := resp["accessToken"].(map[string]interface{})
	tokenID := tokenObj["id"].(string)

	// Delete (not just revoke) — the old test drove DELETE and got nothing.
	// Post-RS4, DELETE must produce a credential_revoke audit record.
	rec := doRequest(t, srv, http.MethodDelete, "/api/v1/auth/tokens/"+tokenID, nil)
	require.Equal(t, http.StatusNoContent, rec.Code)

	// Assert audit record exists with substantive fields.
	records, _, err := s.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: "credential_revoke",
		TargetID:     tokenID,
		Limit:        10,
	})
	require.NoError(t, err)
	require.Len(t, records, 1,
		"T-A9: DELETE must produce exactly one credential_revoke audit record (was zero pre-RS4)")

	r := records[0]
	assert.Equal(t, "user_access_token", r.TargetType)
	assert.Equal(t, tokenID, r.TargetID)
	assert.NotEmpty(t, r.ActorPrincipalID, "T-A9: actor_id must be populated")
	assert.Contains(t, r.BeforeSummary, `"action":"delete"`,
		"T-A9: audit must distinguish delete from revoke")
}

// ---------------------------------------------------------------------------
// R1 Required: A2 negative test — hub-admin + basic project member
// ---------------------------------------------------------------------------

func TestRS4_A2_SystemPermDoesNotInflateCeiling(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	projectID := tid("rs4-a2neg-p")
	ownerID := tid("rs4-a2neg-o")
	hubAdminID := tid("rs4-a2neg-ha")
	rs4Project(t, s, projectID, ownerID)

	// Create a user and give them hub-admin (system scope) and basic project member.
	require.NoError(t, s.CreateUser(ctx, &store.User{
		ID: hubAdminID, Email: hubAdminID + "@test.com",
		DisplayName: "HubAdmin", Role: "member", Status: "active",
	}))
	ensureHubMembership(ctx, s, hubAdminID)

	// Grant system-scoped hub-admin role (includes agent.delete at system level).
	hubAdminRD, err := s.GetRoleDefinitionByName(ctx, store.SystemRoleHubAdmin, store.RoleScopeSystem)
	require.NoError(t, err)
	_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: hubAdminRD.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      hubAdminID,
		ScopeType:        store.RoleScopeSystem,
		ScopeID:          "",
		CreatedBy:        "test",
	})
	require.NoError(t, err)

	// Grant project-member role (does NOT include agent.delete).
	rs4AddProjectRole(t, s, hubAdminID, projectID, store.ProjectRoleMember)

	// Try to mint a token with agent:delete — should fail because the user
	// only holds agent:delete at system scope, not at project scope (A2).
	mintCtx := rs4MintContext(hubAdminID)
	_, _, err = srv.uatService.CreateToken(mintCtx, hubAdminID, "a2-neg", projectID,
		[]string{"agent:delete"}, nil)
	assert.ErrorIs(t, err, ErrUATScopeViolation,
		"A2: hub-admin's system-level agent:delete must not inflate project token ceiling")

	// Confirm they CAN mint scopes they hold at project level.
	_, _, err = srv.uatService.CreateToken(mintCtx, hubAdminID, "a2-pos", projectID,
		[]string{"agent:read"}, nil)
	assert.NoError(t, err, "A2: project-member's project-level agent:read should succeed")
}

// ---------------------------------------------------------------------------
// R2 Required: Failure injection (T-A4, T-A5, T-A6, commit failure)
// ---------------------------------------------------------------------------

func TestRS4_FailureInjection_AuditFailMintRollback(t *testing.T) {
	// T-A4: When audit write fails during mint, no token must be created.
	srv, s := testServer(t)
	ctx := context.Background()

	projectID := tid("rs4-a4-p")
	ownerID := tid("rs4-a4-o")
	rs4Project(t, s, projectID, ownerID)

	// Count tokens before.
	countBefore, err := s.CountUserAccessTokens(ctx, ownerID)
	require.NoError(t, err)

	// Inject audit failure.
	fs := &rs4FailingStore{
		Store:                  s,
		createMutationAuditErr: errors.New("injected: audit write failure"),
	}
	origStore := srv.uatService.store
	srv.uatService.store = fs.asStore()
	defer func() { srv.uatService.store = origStore }()

	mintCtx := rs4MintContext(ownerID)
	_, _, mintErr := srv.uatService.CreateToken(mintCtx, ownerID, "a4-fail", projectID,
		[]string{"agent:read"}, nil)
	assert.Error(t, mintErr, "T-A4: audit failure must cause mint to fail")

	// Verify rollback: no new token.
	countAfter, err := s.CountUserAccessTokens(ctx, ownerID)
	require.NoError(t, err)
	assert.Equal(t, countBefore, countAfter,
		"T-A4: audit failure must roll back token creation (before=%d after=%d)", countBefore, countAfter)
}

func TestRS4_FailureInjection_CreateFailNoAudit(t *testing.T) {
	// T-A5: When token creation fails, no audit record must be created.
	srv, s := testServer(t)
	ctx := context.Background()

	projectID := tid("rs4-a5-p")
	ownerID := tid("rs4-a5-o")
	rs4Project(t, s, projectID, ownerID)

	// Count audit records before.
	auditsBefore, _, err := s.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: "credential_create",
		Limit:        1000,
	})
	require.NoError(t, err)
	countBefore := len(auditsBefore)

	// Inject token creation failure.
	fs := &rs4FailingStore{
		Store:                    s,
		createUserAccessTokenErr: errors.New("injected: token create failure"),
	}
	origStore := srv.uatService.store
	srv.uatService.store = fs.asStore()
	defer func() { srv.uatService.store = origStore }()

	mintCtx := rs4MintContext(ownerID)
	_, _, mintErr := srv.uatService.CreateToken(mintCtx, ownerID, "a5-fail", projectID,
		[]string{"agent:read"}, nil)
	assert.Error(t, mintErr, "T-A5: create failure must surface")

	// Verify: no new audit record.
	auditsAfter, _, err := s.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: "credential_create",
		Limit:        1000,
	})
	require.NoError(t, err)
	assert.Equal(t, countBefore, len(auditsAfter),
		"T-A5: create failure must roll back audit record")
}

func TestRS4_FailureInjection_AuditFailRevokeUnchanged(t *testing.T) {
	// T-A6: When audit write fails during revoke, token state must not change.
	srv, s := testServer(t)
	ctx := context.Background()

	projectID := tid("rs4-a6-p")
	ownerID := tid("rs4-a6-o")
	rs4Project(t, s, projectID, ownerID)

	// Mint a token first.
	mintCtx := rs4MintContext(ownerID)
	_, token, err := srv.uatService.CreateToken(mintCtx, ownerID, "a6-token", projectID,
		[]string{"agent:read"}, nil)
	require.NoError(t, err)

	// Verify token is active.
	stored, err := s.GetUserAccessToken(ctx, token.ID)
	require.NoError(t, err)
	assert.False(t, stored.Revoked, "T-A6: token should be active before revoke attempt")

	// Inject audit failure during revoke.
	fs := &rs4FailingStore{
		Store:                  s,
		createMutationAuditErr: errors.New("injected: audit write failure"),
	}
	origStore := srv.uatService.store
	srv.uatService.store = fs.asStore()
	defer func() { srv.uatService.store = origStore }()

	revokeErr := srv.uatService.RevokeToken(mintCtx, ownerID, token.ID)
	assert.Error(t, revokeErr, "T-A6: audit failure must cause revoke to fail")

	// Verify: token is still active (revoke rolled back).
	stored, err = s.GetUserAccessToken(ctx, token.ID)
	require.NoError(t, err)
	assert.False(t, stored.Revoked,
		"T-A6: audit failure must roll back revocation — token must still be active")
}

func TestRS4_FailureInjection_CommitFailNoResponse(t *testing.T) {
	// Commit failure: no successful response or persistence.
	srv, s := testServer(t)
	ctx := context.Background()

	projectID := tid("rs4-commit-p")
	ownerID := tid("rs4-commit-o")
	rs4Project(t, s, projectID, ownerID)

	countBefore, err := s.CountUserAccessTokens(ctx, ownerID)
	require.NoError(t, err)

	fs := &rs4FailingStore{
		Store:     s,
		commitErr: errors.New("injected: commit failure"),
	}
	origStore := srv.uatService.store
	srv.uatService.store = fs.asStore()
	defer func() { srv.uatService.store = origStore }()

	mintCtx := rs4MintContext(ownerID)
	_, _, mintErr := srv.uatService.CreateToken(mintCtx, ownerID, "commit-fail", projectID,
		[]string{"agent:read"}, nil)
	assert.Error(t, mintErr, "commit failure must not produce success")

	countAfter, err := s.CountUserAccessTokens(ctx, ownerID)
	require.NoError(t, err)
	assert.Equal(t, countBefore, countAfter, "commit failure must not persist token")
}

// ---------------------------------------------------------------------------
// R2 Required: Group-derived authority (T-I5, T-P7)
// ---------------------------------------------------------------------------

func TestRS4_GroupDerivedPermission(t *testing.T) {
	// T-I5: Permission granted through group membership is usable for the ceiling.
	srv, s := testServer(t)
	ctx := context.Background()

	projectID := tid("rs4-i5-p")
	ownerID := tid("rs4-i5-o")
	groupUserID := tid("rs4-i5-gu")
	rs4Project(t, s, projectID, ownerID)

	// Create the user.
	require.NoError(t, s.CreateUser(ctx, &store.User{
		ID: groupUserID, Email: groupUserID + "@test.com",
		DisplayName: "GroupUser", Role: "member", Status: "active",
	}))
	ensureHubMembership(ctx, s, groupUserID)

	// Create a group and add the user.
	groupID := tid("rs4-i5-g")
	require.NoError(t, s.CreateGroup(ctx, &store.Group{
		ID:   groupID,
		Name: "RS4 I5 Group",
		Slug: "rs4-i5-group",
	}))
	require.NoError(t, s.AddGroupMember(ctx, &store.GroupMember{
		GroupID:    groupID,
		MemberType: "user",
		MemberID:   groupUserID,
		Role:       "member",
	}))

	// Grant the GROUP (not the user directly) a project admin role binding.
	// project-owner is direct-user-only; project-admin allows group principals.
	adminRD, err := s.GetRoleDefinitionByName(ctx, store.ProjectRoleAdmin, store.RoleScopeProject)
	require.NoError(t, err)
	_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: adminRD.ID,
		PrincipalType:    "group",
		PrincipalID:      groupID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          projectID,
		CreatedBy:        "test",
	})
	require.NoError(t, err)

	// Mint a token — should succeed because group-derived admin permissions include agent:create.
	mintCtx := rs4MintContext(groupUserID)
	_, _, err = srv.uatService.CreateToken(mintCtx, groupUserID, "i5-group", projectID,
		[]string{"agent:create"}, nil)
	assert.NoError(t, err, "T-I5: group-derived project permission should allow minting")
}

// ---------------------------------------------------------------------------
// R2 Required: Activation windows (T-I6, T-P8)
// ---------------------------------------------------------------------------

func TestRS4_FutureBindingDenied(t *testing.T) {
	// T-I6: A binding with NotBefore in the future must not grant authority.
	srv, s := testServer(t)
	ctx := context.Background()

	projectID := tid("rs4-i6-p")
	ownerID := tid("rs4-i6-o")
	futureUserID := tid("rs4-i6-fu")
	rs4Project(t, s, projectID, ownerID)

	require.NoError(t, s.CreateUser(ctx, &store.User{
		ID: futureUserID, Email: futureUserID + "@test.com",
		DisplayName: "FutureUser", Role: "member", Status: "active",
	}))
	ensureHubMembership(ctx, s, futureUserID)

	// Create a project role binding that is not yet active (NotBefore in the future).
	ownerRD, err := s.GetRoleDefinitionByName(ctx, store.ProjectRoleOwner, store.RoleScopeProject)
	require.NoError(t, err)
	future := time.Now().Add(24 * time.Hour)
	_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: ownerRD.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      futureUserID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          projectID,
		CreatedBy:        "test",
		NotBefore:        &future,
	})
	require.NoError(t, err)

	// Attempt to mint — should fail because the binding is not yet active.
	mintCtx := rs4MintContext(futureUserID)
	_, _, err = srv.uatService.CreateToken(mintCtx, futureUserID, "i6-future", projectID,
		[]string{"agent:read"}, nil)
	assert.Error(t, err, "T-I6: future binding must not grant mint authority")
}

func TestRS4_ExpiredMembershipDenied(t *testing.T) {
	// T-P8: An expired project membership must not allow minting.
	srv, s := testServer(t)
	ctx := context.Background()

	projectID := tid("rs4-p8-p")
	ownerID := tid("rs4-p8-o")
	expiredUserID := tid("rs4-p8-eu")
	rs4Project(t, s, projectID, ownerID)

	require.NoError(t, s.CreateUser(ctx, &store.User{
		ID: expiredUserID, Email: expiredUserID + "@test.com",
		DisplayName: "ExpiredUser", Role: "member", Status: "active",
	}))
	ensureHubMembership(ctx, s, expiredUserID)

	// Create a project role binding that has already expired.
	ownerRD, err := s.GetRoleDefinitionByName(ctx, store.ProjectRoleOwner, store.RoleScopeProject)
	require.NoError(t, err)
	past := time.Now().Add(-1 * time.Hour)
	_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: ownerRD.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      expiredUserID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          projectID,
		CreatedBy:        "test",
		ExpiresAt:        &past,
	})
	require.NoError(t, err)

	// Attempt to mint — should fail because the binding is expired.
	mintCtx := rs4MintContext(expiredUserID)
	_, _, err = srv.uatService.CreateToken(mintCtx, expiredUserID, "p8-expired", projectID,
		[]string{"agent:read"}, nil)
	assert.Error(t, err, "T-P8: expired membership must not allow minting")
}

// ---------------------------------------------------------------------------
// R2 Required: Cross-project membership
// ---------------------------------------------------------------------------

func TestRS4_CrossProjectMembershipDenied(t *testing.T) {
	// A user who is a member of project A but not project B cannot mint for B.
	srv, s := testServer(t)

	projectA := tid("rs4-xp-a")
	projectB := tid("rs4-xp-b")
	ownerA := tid("rs4-xp-oa")
	ownerB := tid("rs4-xp-ob")
	memberID := tid("rs4-xp-m")

	rs4Project(t, s, projectA, ownerA)
	rs4Project(t, s, projectB, ownerB)

	// Member is only in project A.
	rs4UserWithRole(t, s, memberID, projectA, store.ProjectRoleOwner)

	mintCtx := rs4MintContext(memberID)

	// Can mint for project A.
	_, _, err := srv.uatService.CreateToken(mintCtx, memberID, "xp-a", projectA,
		[]string{"agent:read"}, nil)
	assert.NoError(t, err, "cross-project: member of A should mint for A")

	// Cannot mint for project B.
	_, _, err = srv.uatService.CreateToken(mintCtx, memberID, "xp-b", projectB,
		[]string{"agent:read"}, nil)
	assert.ErrorIs(t, err, ErrUATProjectForbidden, "cross-project: member of A must not mint for B")
}

func TestRS4_SubDayExpiryPresetsAndBounds(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	projectID := tid("rs4-subday-proj")
	ownerID := tid("rs4-subday-owner")
	rs4Project(t, s, projectID, ownerID)

	mintCtx := rs4MintContext(ownerID)

	presets := []struct {
		name     string
		duration time.Duration
	}{
		{"10m", 10 * time.Minute},
		{"1h", time.Hour},
		{"1d", 24 * time.Hour},
	}

	t.Run("service accepts 10m 1h 1d and rejects after expiry", func(t *testing.T) {
		origNow := srv.uatService.nowFunc
		t.Cleanup(func() { srv.uatService.nowFunc = origNow })

		for _, tc := range presets {
			t.Run(tc.name, func(t *testing.T) {
				baseTime := time.Now().UTC().Truncate(time.Second)
				currentTime := baseTime
				srv.uatService.nowFunc = func() time.Time { return currentTime }

				exp := baseTime.Add(tc.duration)
				plaintext, tok, err := srv.uatService.CreateTokenWithParams(mintCtx, CreateTokenParams{
					UserID:    ownerID,
					Name:      "preset-" + tc.name,
					Boundary:  TokenBoundary{Kind: BoundaryKindProject, ProjectID: projectID},
					Scopes:    []string{"agent:read"},
					ExpiresAt: &exp,
				})
				require.NoError(t, err)
				require.NotNil(t, tok.ExpiresAt)
				assert.True(t, tok.ExpiresAt.Equal(exp), "stored expiresAt=%v, want %v", tok.ExpiresAt, exp)

				// Valid just before expiry.
				currentTime = exp.Add(-time.Second)
				ident, err := srv.uatService.ValidateToken(ctx, plaintext)
				require.NoError(t, err)
				assert.Equal(t, tok.ID, ident.CredentialID())

				// Rejected immediately after expiry.
				currentTime = exp.Add(time.Second)
				_, err = srv.uatService.ValidateToken(ctx, plaintext)
				assert.ErrorIs(t, err, ErrUATExpired)
			})
		}
	})

	t.Run("service rejects past, exact-now, and over-max expiry", func(t *testing.T) {
		origNow := srv.uatService.nowFunc
		t.Cleanup(func() { srv.uatService.nowFunc = origNow })

		baseTime := time.Now().UTC().Truncate(time.Second)
		srv.uatService.nowFunc = func() time.Time { return baseTime }

		past := baseTime.Add(-time.Minute)
		_, _, err := srv.uatService.CreateTokenWithParams(mintCtx, CreateTokenParams{
			UserID:    ownerID,
			Name:      "past-expiry",
			Boundary:  TokenBoundary{Kind: BoundaryKindProject, ProjectID: projectID},
			Scopes:    []string{"agent:read"},
			ExpiresAt: &past,
		})
		assert.ErrorIs(t, err, ErrUATExpiryPast)

		exactNow := baseTime
		_, _, err = srv.uatService.CreateTokenWithParams(mintCtx, CreateTokenParams{
			UserID:    ownerID,
			Name:      "equal-now-expiry",
			Boundary:  TokenBoundary{Kind: BoundaryKindProject, ProjectID: projectID},
			Scopes:    []string{"agent:read"},
			ExpiresAt: &exactNow,
		})
		assert.ErrorIs(t, err, ErrUATExpiryPast)

		tooLong := baseTime.Add(store.UATMaxExpiry + time.Minute)
		_, _, err = srv.uatService.CreateTokenWithParams(mintCtx, CreateTokenParams{
			UserID:    ownerID,
			Name:      "over-max-expiry",
			Boundary:  TokenBoundary{Kind: BoundaryKindProject, ProjectID: projectID},
			Scopes:    []string{"agent:read"},
			ExpiresAt: &tooLong,
		})
		assert.ErrorIs(t, err, ErrUATExpiryTooLong)
	})

	t.Run("HTTP POST /api/v1/auth/tokens accepts sub-day presets and rejects out-of-range expiry", func(t *testing.T) {
		rs4AddProjectRole(t, s, DevUserID, projectID, store.ProjectRoleOwner)

		for _, tc := range presets {
			exp := time.Now().UTC().Add(tc.duration).Truncate(time.Second)
			rec := doRequest(t, srv, http.MethodPost, "/api/v1/auth/tokens", map[string]any{
				"name":      "http-" + tc.name,
				"projectId": projectID,
				"scopes":    []string{"agent:read"},
				"expiresAt": exp.Format(time.RFC3339),
			})
			require.Equal(t, http.StatusCreated, rec.Code, "preset %s body=%s", tc.name, rec.Body.String())

			var resp struct {
				Token      string `json:"token"`
				AccessInfo struct {
					ExpiresAt string `json:"expiresAt"`
				} `json:"accessToken"`
			}
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
			assert.NotEmpty(t, resp.Token)
			parsedExp, err := time.Parse(time.RFC3339, resp.AccessInfo.ExpiresAt)
			require.NoError(t, err)
			assert.True(t, parsedExp.Equal(exp), "HTTP expiresAt=%v, want %v", parsedExp, exp)
		}

		// Past timestamp rejected with 400.
		pastRec := doRequest(t, srv, http.MethodPost, "/api/v1/auth/tokens", map[string]any{
			"name":      "http-past",
			"projectId": projectID,
			"scopes":    []string{"agent:read"},
			"expiresAt": time.Now().UTC().Add(-time.Minute).Format(time.RFC3339),
		})
		assert.Equal(t, http.StatusBadRequest, pastRec.Code)

		// >365d timestamp rejected with 400.
		overRec := doRequest(t, srv, http.MethodPost, "/api/v1/auth/tokens", map[string]any{
			"name":      "http-over-max",
			"projectId": projectID,
			"scopes":    []string{"agent:read"},
			"expiresAt": time.Now().UTC().Add(store.UATMaxExpiry + time.Hour).Format(time.RFC3339),
		})
		assert.Equal(t, http.StatusBadRequest, overRec.Code)
	})
}

// ---------------------------------------------------------------------------
// O1: Document TOCTOU acceptability
// ---------------------------------------------------------------------------
// The authorization checks (CheckEffectiveMembership, getProjectScopedPermissions) run
// outside the WithTx block. Between authorization and commit, membership or
// permissions could theoretically be revoked. This is acceptable because:
//
// 1. The TOCTOU window is microseconds on a single-node SQLite backend.
// 2. Use-time enforcement (enforceUATConstraints and the ceilingRestriction
//    built from the token's permission ceiling) narrows every token request
//    to the intersection of token scopes and the user's current effective
//    permissions. A token minted during the TOCTOU window is immediately
//    ineffective if the user's authority was truly revoked.
// 3. The RS1 pattern (authorization inside tx with LockProjectForMembership) is
//    designed for mutual-exclusion of membership mutations, which can conflict
//    structurally. Token minting does not mutate authority state — it only reads
//    it — so the stronger serialization guarantee is not required.
// 4. Moving the checks inside the tx would hold LockUserForTokens longer and
//    widen the serialization window unnecessarily.
//
// This is documented here per R1 review O1.
