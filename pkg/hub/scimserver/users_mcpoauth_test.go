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

package scimserver

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type scimMCPOAuthDeps struct {
	userAdversarialDeps
}

func (d *scimMCPOAuthDeps) ApplyAuditActor(_ context.Context, record *store.MutationAuditRecord) {
	record.ActorPrincipalKind = "scim"
	record.ActorPrincipalID = "scim-test-token"
}

func TestSCIMDeactivateUser_RevokesMCPOAuthGrants(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := entadapter.NewCompositeStore(client)
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	userID := uuid.NewString()
	require.NoError(t, cs.CreateUser(ctx, &store.User{
		ID:          userID,
		Email:       "scim-oauth@example.com",
		DisplayName: "SCIM OAuth User",
		Role:        store.UserRoleMember,
		Status:      "active",
	}))

	// Seed an active MCP OAuth grant, access token, and refresh token for this user.
	reqID := uuid.NewString()
	require.NoError(t, cs.CreateMCPOAuthAuthRequest(ctx, &store.MCPOAuthAuthRequest{
		ID:            reqID,
		ClientID:      "scim-client",
		ClientName:    "SCIM Client",
		ClientKind:    store.MCPOAuthClientKindStatic,
		RedirectURI:   "https://app.example.com/cb",
		CodeChallenge: "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM",
		Resource:      "https://mcp.example.com/mcp",
		Scopes:        []string{"mcp:messaging"},
		ExpiresAt:     now.Add(10 * time.Minute),
		CreatedAt:     now,
	}))
	grantID := uuid.NewString()
	codeID := uuid.NewString()
	approved, err := cs.ApproveMCPOAuthConsent(ctx, reqID, now, &store.MCPOAuthGrant{
		ID:                      grantID,
		UserID:                  userID,
		ClientID:                "scim-client",
		ClientName:              "SCIM Client",
		ClientKind:              store.MCPOAuthClientKindStatic,
		Resource:                "https://mcp.example.com/mcp",
		BoundaryKind:            string(permissions.BoundaryKindHub),
		Scopes:                  []string{"mcp:messaging"},
		CeilingVersion:          int(permissions.CeilingVersionV1),
		CeilingPermissionIDs:    []string{"project:read"},
		CeilingPermissionIDsSet: true,
		CreatedAt:               now,
		UpdatedAt:               now,
	}, &store.MCPOAuthAuthCode{
		ID:            codeID,
		CodeHash:      "scim-code-hash-" + uuid.NewString(),
		GrantID:       grantID,
		UserID:        userID,
		ClientID:      "scim-client",
		RedirectURI:   "https://app.example.com/cb",
		CodeChallenge: "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM",
		Resource:      "https://mcp.example.com/mcp",
		Scopes:        []string{"mcp:messaging"},
		ExpiresAt:     now.Add(time.Minute),
		CreatedAt:     now,
	})
	require.NoError(t, err)
	require.True(t, approved)

	accessTokID := uuid.NewString()
	refreshHash := "scim-rt-hash-" + uuid.NewString()
	minted, err := cs.ConsumeMCPOAuthAuthCodeAndMintTokens(ctx, codeID, now, &store.MCPOAuthAccessToken{
		ID:                      accessTokID,
		GrantID:                 grantID,
		UserID:                  userID,
		ClientID:                "scim-client",
		KeyHash:                 "scim-at-hash-" + uuid.NewString(),
		Prefix:                  "scion_oat_scim",
		Resource:                "https://mcp.example.com/mcp",
		BoundaryKind:            string(permissions.BoundaryKindHub),
		Scopes:                  []string{"mcp:messaging"},
		CeilingVersion:          int(permissions.CeilingVersionV1),
		CeilingPermissionIDs:    []string{"project:read"},
		CeilingPermissionIDsSet: true,
		ExpiresAt:               now.Add(time.Hour),
		CreatedAt:               now,
	}, &store.MCPOAuthRefreshToken{
		ID:        uuid.NewString(),
		GrantID:   grantID,
		UserID:    userID,
		ClientID:  "scim-client",
		TokenHash: refreshHash,
		Resource:  "https://mcp.example.com/mcp",
		ExpiresAt: now.Add(30 * 24 * time.Hour),
		CreatedAt: now,
	})
	require.NoError(t, err)
	require.True(t, minted)

	// Deactivate user via SCIM PATCH active=false.
	h := NewSCIMHandlers(&scimMCPOAuthDeps{userAdversarialDeps: userAdversarialDeps{st: cs}})
	patchBody := `{"schemas":["urn:ietf:params:scim:api:messages:2.0:PatchOp"],"Operations":[{"op":"replace","path":"active","value":false}]}`
	req := httptest.NewRequest(http.MethodPatch, "/scim/v2/Users/"+userID, strings.NewReader(patchBody))
	req.SetPathValue("id", userID)
	req.Header.Set("Content-Type", "application/scim+json")
	rec := httptest.NewRecorder()
	h.HandlePatchUser(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())

	// Verify grant, access token, and refresh token are all revoked so later
	// SCIM reactivation cannot resurrect pre-offboarding MCP OAuth credentials.
	gotGrant, err := cs.GetMCPOAuthGrant(ctx, grantID)
	require.NoError(t, err)
	assert.True(t, gotGrant.Revoked)

	gotAT, err := cs.GetMCPOAuthAccessToken(ctx, accessTokID)
	require.NoError(t, err)
	assert.True(t, gotAT.Revoked)

	gotRT, err := cs.GetMCPOAuthRefreshTokenByHash(ctx, refreshHash)
	require.NoError(t, err)
	assert.True(t, gotRT.Revoked)
}
