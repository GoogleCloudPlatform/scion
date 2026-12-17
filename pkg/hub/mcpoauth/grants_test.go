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

package mcpoauth_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/ent/mcpoauthrefreshtoken"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/mcpoauth"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGrants_ListAndDeleteLifecycle(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	st := entadapter.NewCompositeStore(client)
	now := time.Date(2026, 12, 16, 15, 0, 0, 0, time.UTC)

	aliceID := uuid.NewString()
	bobID := uuid.NewString()
	projID := uuid.NewString()
	require.NoError(t, st.CreateUser(ctx, &store.User{
		ID:          aliceID,
		Email:       "alice@example.com",
		DisplayName: "Alice",
		Role:        store.UserRoleMember,
		Status:      "active",
		Kind:        store.UserKindHuman,
	}))
	require.NoError(t, st.CreateUser(ctx, &store.User{
		ID:          bobID,
		Email:       "bob@example.com",
		DisplayName: "Bob",
		Role:        store.UserRoleMember,
		Status:      "active",
		Kind:        store.UserKindHuman,
	}))

	aliceCaller := principal.NewAuthenticatedUser(aliceID, "alice@example.com", "Alice", store.UserRoleMember, "session")
	bobCaller := principal.NewAuthenticatedUser(bobID, "bob@example.com", "Bob", store.UserRoleMember, "session")

	deps := &fakeDeps{
		st: st,
		exps: map[string]bool{
			experiments.MCPServer: true,
			experiments.MCPOAuth:  true,
		},
		mcpPublicURL: "https://mcp.example.com/mcp",
		mcpPath:      "/mcp",
		webPublicURL: "https://hub.example.com",
		caller:       aliceCaller,
		now:          now,
	}
	svc := mcpoauth.New(deps)

	// 1. Empty list returns {"grants":[]} with no-store headers.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/users/me/oauth-grants", nil)
	svc.HandleListGrants(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
	assert.Equal(t, "no-cache", rec.Header().Get("Pragma"))
	assert.JSONEq(t, `{"grants":[]}`, rec.Body.String())

	// Seed two grants for Alice (hub + project) and one grant for Bob, plus
	// access and refresh tokens for Alice's hub grant.
	seedGrant := func(userID, clientID, clientName, clientKind, boundaryKind, projectID string, scopes []string) (string, string, string) {
		reqID := uuid.NewString()
		require.NoError(t, st.CreateMCPOAuthAuthRequest(ctx, &store.MCPOAuthAuthRequest{
			ID:            reqID,
			ClientID:      clientID,
			ClientName:    clientName,
			ClientKind:    clientKind,
			RedirectURI:   "http://127.0.0.1:4321/cb",
			CodeChallenge: pkceS256("verifier-seed-0123456789012345678901234567890123"),
			Resource:      "https://mcp.example.com/mcp",
			Scopes:        scopes,
			ExpiresAt:     now.Add(10 * time.Minute),
			CreatedAt:     now,
		}))
		grantID := uuid.NewString()
		codeID := uuid.NewString()
		ceiling, ok := mcpoauth.CeilingForScopes(scopes)
		require.True(t, ok)
		approved, err := st.ApproveMCPOAuthConsent(ctx, reqID, now, &store.MCPOAuthGrant{
			ID:                      grantID,
			UserID:                  userID,
			ClientID:                clientID,
			ClientName:              clientName,
			ClientKind:              clientKind,
			Resource:                "https://mcp.example.com/mcp",
			BoundaryKind:            boundaryKind,
			ProjectID:               projectID,
			Scopes:                  scopes,
			CeilingVersion:          int(ceiling.Version),
			CeilingPermissionIDs:    ceiling.PermissionIDs,
			CeilingPermissionIDsSet: true,
			CreatedAt:               now,
			UpdatedAt:               now,
		}, &store.MCPOAuthAuthCode{
			ID:            codeID,
			CodeHash:      "codehash-" + grantID,
			GrantID:       grantID,
			UserID:        userID,
			ClientID:      clientID,
			RedirectURI:   "http://127.0.0.1:4321/cb",
			CodeChallenge: pkceS256("verifier-seed-0123456789012345678901234567890123"),
			Resource:      "https://mcp.example.com/mcp",
			Scopes:        scopes,
			ExpiresAt:     now.Add(time.Minute),
			CreatedAt:     now,
		})
		require.NoError(t, err)
		require.True(t, approved)

		tokHash := "tokhash-" + grantID
		minted, err := st.ConsumeMCPOAuthAuthCodeAndMintAccessToken(ctx, codeID, now, &store.MCPOAuthAccessToken{
			ID:                      uuid.NewString(),
			GrantID:                 grantID,
			UserID:                  userID,
			ClientID:                clientID,
			KeyHash:                 tokHash,
			Prefix:                  "scion_oat_123456",
			Resource:                "https://mcp.example.com/mcp",
			BoundaryKind:            boundaryKind,
			ProjectID:               projectID,
			Scopes:                  scopes,
			CeilingVersion:          int(ceiling.Version),
			CeilingPermissionIDs:    ceiling.PermissionIDs,
			CeilingPermissionIDsSet: true,
			ExpiresAt:               now.Add(time.Hour),
			CreatedAt:               now,
		})
		require.NoError(t, err)
		require.True(t, minted)

		refreshID := uuid.New()
		_, err = client.MCPOAuthRefreshToken.Create().
			SetID(refreshID).
			SetGrantID(uuid.MustParse(grantID)).
			SetUserID(uuid.MustParse(userID)).
			SetClientID(clientID).
			SetTokenHash("rtokhash-" + grantID).
			SetResource("https://mcp.example.com/mcp").
			SetRevoked(false).
			SetExpiresAt(now.Add(30 * 24 * time.Hour)).
			SetCreatedAt(now).
			Save(ctx)
		require.NoError(t, err)

		return grantID, tokHash, refreshID.String()
	}

	aliceHubGrantID, aliceHubTokHash, aliceHubRefreshID := seedGrant(
		aliceID, "https://claude.ai/oauth/client.json", "Claude", store.MCPOAuthClientKindCIMD,
		string(permissions.BoundaryKindHub), "", []string{"mcp:messaging"},
	)
	aliceProjGrantID, _, _ := seedGrant(
		aliceID, "scion_dcr_123", "MCP Inspector", store.MCPOAuthClientKindDCR,
		string(permissions.BoundaryKindProject), projID, []string{"mcp:messaging:read"},
	)
	bobGrantID, _, _ := seedGrant(
		bobID, "scion-static", "Bob Client", store.MCPOAuthClientKindStatic,
		string(permissions.BoundaryKindHub), "", []string{"mcp:messaging"},
	)

	// 2. GET lists only Alice's 2 grants and contains only sanitized projection fields.
	rec = httptest.NewRecorder()
	svc.HandleListGrants(rec, httptest.NewRequest(http.MethodGet, "/api/v1/users/me/oauth-grants", nil))
	require.Equal(t, http.StatusOK, rec.Code)

	var rawEnvelope map[string][]map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &rawEnvelope))
	require.Len(t, rawEnvelope["grants"], 2)

	allowedKeys := map[string]bool{
		"id": true, "client_id": true, "client_name": true, "client_kind": true,
		"scopes": true, "boundary_kind": true, "project_id": true,
		"created_at": true, "last_used_at": true,
	}
	foundIDs := map[string]bool{}
	for _, g := range rawEnvelope["grants"] {
		for k := range g {
			assert.True(t, allowedKeys[k], "unexpected field in grant projection: %q", k)
		}
		assert.NotContains(t, g, "key_hash")
		assert.NotContains(t, g, "token_hash")
		assert.NotContains(t, g, "prefix")
		assert.NotContains(t, g, "ceiling_permission_ids")
		foundIDs[g["id"].(string)] = true
	}
	assert.True(t, foundIDs[aliceHubGrantID])
	assert.True(t, foundIDs[aliceProjGrantID])
	assert.False(t, foundIDs[bobGrantID], "must not leak another user's grants")

	// 3. Cross-user DELETE returns 404 and leaves Bob's grant active.
	rec = httptest.NewRecorder()
	svc.HandleDeleteGrant(rec, httptest.NewRequest(http.MethodDelete, "/api/v1/users/me/oauth-grants/"+bobGrantID, nil), bobGrantID)
	assert.Equal(t, http.StatusNotFound, rec.Code)
	bobGrant, err := st.GetMCPOAuthGrant(ctx, bobGrantID)
	require.NoError(t, err)
	assert.False(t, bobGrant.Revoked)

	// 4. Invalid UUID DELETE returns 404.
	rec = httptest.NewRecorder()
	svc.HandleDeleteGrant(rec, httptest.NewRequest(http.MethodDelete, "/api/v1/users/me/oauth-grants/not-a-uuid", nil), "not-a-uuid")
	assert.Equal(t, http.StatusNotFound, rec.Code)

	// 5. CSRF guard on DELETE rejects cross-site, null origin, and mismatched origin.
	for _, tc := range []struct {
		name         string
		secFetchSite string
		origin       string
		host         string
	}{
		{name: "cross_site", secFetchSite: "cross-site", origin: "https://evil.example", host: "hub.example.com"},
		{name: "null_origin", secFetchSite: "same-origin", origin: "null", host: "hub.example.com"},
		{name: "cross_origin_same_site", secFetchSite: "same-site", origin: "https://other.example.com", host: "hub.example.com"},
	} {
		t.Run("csrf_"+tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			r := httptest.NewRequest(http.MethodDelete, "https://"+tc.host+"/api/v1/users/me/oauth-grants/"+aliceHubGrantID, nil)
			r.Host = tc.host
			r.Header.Set("Sec-Fetch-Site", tc.secFetchSite)
			r.Header.Set("Origin", tc.origin)
			svc.HandleDeleteGrant(rec, r, aliceHubGrantID)
			assert.Equal(t, http.StatusForbidden, rec.Code)
		})
	}

	// 6. Same-origin DELETE atomically revokes grant + access tokens + refresh tokens.
	rec = httptest.NewRecorder()
	delReq := httptest.NewRequest(http.MethodDelete, "https://hub.example.com/api/v1/users/me/oauth-grants/"+aliceHubGrantID, nil)
	delReq.Host = "hub.example.com"
	delReq.Header.Set("Sec-Fetch-Site", "same-origin")
	delReq.Header.Set("Origin", "https://hub.example.com")
	svc.HandleDeleteGrant(rec, delReq, aliceHubGrantID)
	require.Equal(t, http.StatusNoContent, rec.Code)
	assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
	assert.Contains(t, deps.auditEvents, "mcp_oauth.grant_revoked")

	revokedGrant, err := st.GetMCPOAuthGrant(ctx, aliceHubGrantID)
	require.NoError(t, err)
	assert.True(t, revokedGrant.Revoked)
	assert.NotNil(t, revokedGrant.RevokedAt)

	revokedAccessTok, err := st.GetMCPOAuthAccessTokenByHash(ctx, aliceHubTokHash)
	require.NoError(t, err)
	assert.True(t, revokedAccessTok.Revoked, "access token must be revoked atomically with grant")

	revokedRefreshTok, err := client.MCPOAuthRefreshToken.Query().
		Where(mcpoauthrefreshtoken.ID(uuid.MustParse(aliceHubRefreshID))).
		Only(ctx)
	require.NoError(t, err)
	assert.True(t, revokedRefreshTok.Revoked, "refresh token must be revoked atomically with grant")

	// 7. Re-deleting an already revoked grant returns 404.
	rec = httptest.NewRecorder()
	svc.HandleDeleteGrant(rec, httptest.NewRequest(http.MethodDelete, "/api/v1/users/me/oauth-grants/"+aliceHubGrantID, nil), aliceHubGrantID)
	assert.Equal(t, http.StatusNotFound, rec.Code)

	// 8. List now shows only the remaining unrevoked grant for Alice.
	rec = httptest.NewRecorder()
	svc.HandleListGrants(rec, httptest.NewRequest(http.MethodGet, "/api/v1/users/me/oauth-grants", nil))
	require.Equal(t, http.StatusOK, rec.Code)
	var listResp mcpoauth.ListGrantsResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &listResp))
	require.Len(t, listResp.Grants, 1)
	assert.Equal(t, aliceProjGrantID, listResp.Grants[0].ID)

	// 9. Bob still sees his own grant.
	deps.caller = bobCaller
	rec = httptest.NewRecorder()
	svc.HandleListGrants(rec, httptest.NewRequest(http.MethodGet, "/api/v1/users/me/oauth-grants", nil))
	require.Equal(t, http.StatusOK, rec.Code)
	var bobResp mcpoauth.ListGrantsResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &bobResp))
	require.Len(t, bobResp.Grants, 1)
	assert.Equal(t, bobGrantID, bobResp.Grants[0].ID)
}

func TestGrants_AuthAndExperimentGates(t *testing.T) {
	deps := &fakeDeps{
		exps: map[string]bool{
			experiments.MCPServer: true,
			experiments.MCPOAuth:  false,
		},
	}
	svc := mcpoauth.New(deps)

	// Experiment off -> 404 on GET and DELETE.
	rec := httptest.NewRecorder()
	svc.HandleListGrants(rec, httptest.NewRequest(http.MethodGet, "/api/v1/users/me/oauth-grants", nil))
	assert.Equal(t, http.StatusNotFound, rec.Code)

	rec = httptest.NewRecorder()
	svc.HandleDeleteGrant(rec, httptest.NewRequest(http.MethodDelete, "/api/v1/users/me/oauth-grants/"+uuid.NewString(), nil), uuid.NewString())
	assert.Equal(t, http.StatusNotFound, rec.Code)

	// Enable both experiments; test unauthenticated (401) and non-session (403).
	deps.exps[experiments.MCPOAuth] = true
	deps.callerErr = mcpoauth.ErrCallerUnauthenticated

	rec = httptest.NewRecorder()
	svc.HandleListGrants(rec, httptest.NewRequest(http.MethodGet, "/api/v1/users/me/oauth-grants", nil))
	assert.Equal(t, http.StatusUnauthorized, rec.Code)

	rec = httptest.NewRecorder()
	svc.HandleDeleteGrant(rec, httptest.NewRequest(http.MethodDelete, "/api/v1/users/me/oauth-grants/"+uuid.NewString(), nil), uuid.NewString())
	assert.Equal(t, http.StatusUnauthorized, rec.Code)

	deps.callerErr = mcpoauth.ErrCallerForbidden

	rec = httptest.NewRecorder()
	svc.HandleListGrants(rec, httptest.NewRequest(http.MethodGet, "/api/v1/users/me/oauth-grants", nil))
	assert.Equal(t, http.StatusForbidden, rec.Code)

	rec = httptest.NewRecorder()
	svc.HandleDeleteGrant(rec, httptest.NewRequest(http.MethodDelete, "/api/v1/users/me/oauth-grants/"+uuid.NewString(), nil), uuid.NewString())
	assert.Equal(t, http.StatusForbidden, rec.Code)
}
