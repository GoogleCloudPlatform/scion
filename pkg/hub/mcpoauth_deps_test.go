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
	"net/http/httptest"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/mcpoauth"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMCPOAuthDeps_InteractiveHumanCaller(t *testing.T) {
	srv, st := testServer(t)
	srv.config.MCPPublicURL = "https://mcp.example.com/mcp"
	srv.config.MCPPath = "/mcp"
	setMCPOAuthTestExperiments(t, srv, map[string]bool{
		experiments.MCPServer: true,
		experiments.MCPOAuth:  true,
	})

	ctx := context.Background()
	activeUser := &store.User{
		ID:          uuid.NewString(),
		Email:       "interactive-human@example.com",
		DisplayName: "Interactive Human",
		Role:        "member",
		Status:      "active",
	}
	require.NoError(t, st.CreateUser(ctx, activeUser))

	suspendedUser := &store.User{
		ID:          uuid.NewString(),
		Email:       "suspended-human@example.com",
		DisplayName: "Suspended Human",
		Role:        "member",
		Status:      "suspended",
	}
	require.NoError(t, st.CreateUser(ctx, suspendedUser))

	deps := mcpOAuthDeps{s: srv}
	baseUser := NewAuthenticatedUser(activeUser.ID, activeUser.Email, activeUser.DisplayName, activeUser.Role, "session")
	suspendedIdent := NewAuthenticatedUser(suspendedUser.ID, suspendedUser.Email, suspendedUser.DisplayName, suspendedUser.Role, "session")
	reservedIdent := NewAuthenticatedUser(activeUser.ID, "test-admin@"+store.TestHubAdminEmailDomain, "Reserved", "admin", "session")

	ceiling, ok := mcpoauth.CeilingForScopes([]string{mcpoauth.ScopeMessaging})
	require.True(t, ok)

	uatIdent := NewScopedUserIdentityWithBoundary(
		baseUser,
		TokenBoundary{Kind: BoundaryKindHub},
		[]string{"project:read"},
		uuid.NewString(),
		ceiling,
	)
	oauthIdent := principal.NewOAuthScopedUserIdentity(
		baseUser,
		principal.TokenBoundary{Kind: principal.BoundaryKindHub},
		[]string{mcpoauth.ScopeMessaging},
		uuid.NewString(),
		ceiling,
		"https://mcp.example.com/mcp",
		nil,
	)
	federatedIdent := NewFederatedUserIdentity("https://issuer.example.com", "sub-1", activeUser.Email, activeUser.DisplayName, "member", nil)
	agentIdent := &agentIdentityWrapper{&AgentTokenClaims{
		Claims:    jwt.Claims{Subject: uuid.NewString()},
		ProjectID: uuid.NewString(),
	}}

	cases := []struct {
		name       string
		buildReq   func() *http.Request
		wantErr    error
		wantStatus int
	}{
		{
			name: "interactive_human_session_allowed",
			buildReq: func() *http.Request {
				req := httptest.NewRequest(http.MethodGet, "/api/v1/users/me/oauth-grants", nil)
				c := contextWithCredentialContext(contextWithIdentity(req.Context(), baseUser), CredentialContext{Kind: CredentialKindInteractive})
				return req.WithContext(c)
			},
			wantErr:    nil,
			wantStatus: http.StatusOK,
		},
		{
			name: "missing_identity_401",
			buildReq: func() *http.Request {
				return httptest.NewRequest(http.MethodGet, "/api/v1/users/me/oauth-grants", nil)
			},
			wantErr:    mcpoauth.ErrCallerUnauthenticated,
			wantStatus: http.StatusUnauthorized,
		},
		{
			name: "agent_token_403",
			buildReq: func() *http.Request {
				req := httptest.NewRequest(http.MethodGet, "/api/v1/users/me/oauth-grants", nil)
				c := contextWithCredentialContext(contextWithIdentity(req.Context(), agentIdent), CredentialContext{Kind: CredentialKindAgentJWT})
				return req.WithContext(c)
			},
			wantErr:    mcpoauth.ErrCallerForbidden,
			wantStatus: http.StatusForbidden,
		},
		{
			name: "uat_token_403",
			buildReq: func() *http.Request {
				req := httptest.NewRequest(http.MethodGet, "/api/v1/users/me/oauth-grants", nil)
				c := contextWithCredentialContext(contextWithIdentity(req.Context(), uatIdent), CredentialContext{Kind: CredentialKindUAT})
				return req.WithContext(c)
			},
			wantErr:    mcpoauth.ErrCallerForbidden,
			wantStatus: http.StatusForbidden,
		},
		{
			name: "oauth_bearer_token_403",
			buildReq: func() *http.Request {
				req := httptest.NewRequest(http.MethodGet, "/api/v1/users/me/oauth-grants", nil)
				c := contextWithCredentialContext(contextWithIdentity(req.Context(), oauthIdent), CredentialContext{Kind: CredentialKindOAuth})
				return req.WithContext(c)
			},
			wantErr:    mcpoauth.ErrCallerForbidden,
			wantStatus: http.StatusForbidden,
		},
		{
			name: "federated_token_403",
			buildReq: func() *http.Request {
				req := httptest.NewRequest(http.MethodGet, "/api/v1/users/me/oauth-grants", nil)
				c := contextWithCredentialContext(contextWithIdentity(req.Context(), federatedIdent), CredentialContext{Kind: CredentialKindInteractive})
				return req.WithContext(c)
			},
			wantErr:    mcpoauth.ErrCallerForbidden,
			wantStatus: http.StatusForbidden,
		},
		{
			name: "suspended_human_403",
			buildReq: func() *http.Request {
				req := httptest.NewRequest(http.MethodGet, "/api/v1/users/me/oauth-grants", nil)
				c := contextWithCredentialContext(contextWithIdentity(req.Context(), suspendedIdent), CredentialContext{Kind: CredentialKindInteractive})
				return req.WithContext(c)
			},
			wantErr:    mcpoauth.ErrCallerForbidden,
			wantStatus: http.StatusForbidden,
		},
		{
			name: "reserved_identity_403",
			buildReq: func() *http.Request {
				req := httptest.NewRequest(http.MethodGet, "/api/v1/users/me/oauth-grants", nil)
				c := contextWithCredentialContext(contextWithIdentity(req.Context(), reservedIdent), CredentialContext{Kind: CredentialKindInteractive})
				return req.WithContext(c)
			},
			wantErr:    mcpoauth.ErrCallerForbidden,
			wantStatus: http.StatusForbidden,
		},
	}

	// Silence unused import if permissions is only referenced via BoundaryKind/Ceiling types.
	_ = permissions.CeilingVersionV1

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotUser, err := deps.InteractiveHumanCaller(tc.buildReq())
			if tc.wantErr == nil {
				require.NoError(t, err)
				require.NotNil(t, gotUser)
				assert.Equal(t, activeUser.ID, gotUser.ID())
			} else {
				assert.ErrorIs(t, err, tc.wantErr)
				assert.Nil(t, gotUser)
			}

			rec := httptest.NewRecorder()
			srv.handleUserMeOAuthGrants(rec, tc.buildReq())
			assert.Equal(t, tc.wantStatus, rec.Code)
		})
	}
}

func TestDeleteUserRowCascadeTx_RevokesMCPOAuthGrants(t *testing.T) {
	srv, st := testServer(t)
	ctx := context.Background()

	user := &store.User{
		ID:          uuid.NewString(),
		Email:       "plain-delete-oauth@example.com",
		DisplayName: "Plain Delete OAuth",
		Role:        "member",
		Status:      "active",
	}
	require.NoError(t, st.CreateUser(ctx, user))

	_, grant, accessTok, refreshTok := seedTestMCPOAuthTokens(t, st, user.ID, "plain-del", srv.membershipNow().Add(time.Hour))

	err := st.WithTx(ctx, func(tx store.Store) error {
		return deleteUserRowCascadeTx(ctx, tx, user.ID, srv.membershipNow())
	})
	require.NoError(t, err)

	gotGrant, err := st.GetMCPOAuthGrant(ctx, grant.ID)
	require.NoError(t, err)
	assert.True(t, gotGrant.Revoked, "plain user delete must mark MCP OAuth grant revoked")

	gotAT, err := st.GetMCPOAuthAccessToken(ctx, accessTok.ID)
	require.NoError(t, err)
	assert.True(t, gotAT.Revoked, "plain user delete must revoke MCP OAuth access token")

	gotRT, err := st.GetMCPOAuthRefreshTokenByHash(ctx, refreshTok.TokenHash)
	require.NoError(t, err)
	assert.True(t, gotRT.Revoked, "plain user delete must revoke MCP OAuth refresh token")
}
