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

package entadapter_test

import (
	"context"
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

func TestMCPOAuthStore_LifecycleAndCAS(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := entadapter.NewCompositeStore(client)

	now := time.Now().UTC().Truncate(time.Microsecond)
	userID := uuid.NewString()
	projectID := uuid.NewString()

	authReq := &store.MCPOAuthAuthRequest{
		ID:            uuid.NewString(),
		ClientID:      "static-client-1",
		ClientName:    "Test Client",
		ClientKind:    store.MCPOAuthClientKindStatic,
		RedirectURI:   "http://127.0.0.1:43210/callback",
		CodeChallenge: "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM",
		Resource:      "https://mcp.example.com/mcp",
		Scopes:        []string{"mcp:messaging"},
		State:         "st-1",
		ExpiresAt:     now.Add(10 * time.Minute),
		CreatedAt:     now,
	}
	require.NoError(t, cs.CreateMCPOAuthAuthRequest(ctx, authReq))

	gotReq, err := cs.GetMCPOAuthAuthRequest(ctx, authReq.ID)
	require.NoError(t, err)
	assert.Equal(t, authReq.ClientID, gotReq.ClientID)
	assert.Equal(t, authReq.Scopes, gotReq.Scopes)
	assert.Nil(t, gotReq.ConsumedAt)

	grant := &store.MCPOAuthGrant{
		ID:                      uuid.NewString(),
		UserID:                  userID,
		ClientID:                authReq.ClientID,
		ClientName:              authReq.ClientName,
		ClientKind:              authReq.ClientKind,
		Resource:                authReq.Resource,
		BoundaryKind:            string(permissions.BoundaryKindProject),
		ProjectID:               projectID,
		Scopes:                  authReq.Scopes,
		CeilingVersion:          int(permissions.CeilingVersionV1),
		CeilingPermissionIDs:    []string{"project:read", "agent:list"},
		CeilingPermissionIDsSet: true,
	}
	code := &store.MCPOAuthAuthCode{
		ID:            uuid.NewString(),
		CodeHash:      "code-hash-1",
		GrantID:       grant.ID,
		UserID:        userID,
		ClientID:      authReq.ClientID,
		RedirectURI:   authReq.RedirectURI,
		CodeChallenge: authReq.CodeChallenge,
		Resource:      authReq.Resource,
		Scopes:        authReq.Scopes,
		ExpiresAt:     now.Add(time.Minute),
	}

	ok, err := cs.ApproveMCPOAuthConsent(ctx, authReq.ID, now, grant, code)
	require.NoError(t, err)
	require.True(t, ok)

	// Re-submitting consent for the same request must fail CAS.
	grant2 := *grant
	grant2.ID = uuid.NewString()
	code2 := *code
	code2.ID = uuid.NewString()
	code2.CodeHash = "code-hash-2"
	ok, err = cs.ApproveMCPOAuthConsent(ctx, authReq.ID, now, &grant2, &code2)
	require.NoError(t, err)
	assert.False(t, ok)

	gotCode, err := cs.GetMCPOAuthAuthCodeByHash(ctx, "code-hash-1")
	require.NoError(t, err)
	assert.Equal(t, grant.ID, gotCode.GrantID)
	assert.Nil(t, gotCode.ConsumedAt)

	tok := &store.MCPOAuthAccessToken{
		ID:                      uuid.NewString(),
		GrantID:                 grant.ID,
		UserID:                  userID,
		ClientID:                authReq.ClientID,
		KeyHash:                 "oat-hash-1",
		Prefix:                  "scion_oat_test",
		Resource:                authReq.Resource,
		BoundaryKind:            grant.BoundaryKind,
		ProjectID:               grant.ProjectID,
		Scopes:                  grant.Scopes,
		CeilingVersion:          grant.CeilingVersion,
		CeilingPermissionIDs:    grant.CeilingPermissionIDs,
		CeilingPermissionIDsSet: true,
		ExpiresAt:               now.Add(time.Hour),
	}
	ok, err = cs.ConsumeMCPOAuthAuthCodeAndMintAccessToken(ctx, code.ID, now, tok)
	require.NoError(t, err)
	require.True(t, ok)

	// Replaying code must fail CAS.
	tok2 := *tok
	tok2.ID = uuid.NewString()
	tok2.KeyHash = "oat-hash-2"
	ok, err = cs.ConsumeMCPOAuthAuthCodeAndMintAccessToken(ctx, code.ID, now, &tok2)
	require.NoError(t, err)
	assert.False(t, ok)

	gotTok, err := cs.GetMCPOAuthAccessTokenByHash(ctx, "oat-hash-1")
	require.NoError(t, err)
	assert.Equal(t, grant.ID, gotTok.GrantID)
	assert.False(t, gotTok.Revoked)
	assert.Equal(t, permissions.CeilingVersionV1, gotTok.NormalizedCeiling().Version)

	require.NoError(t, cs.TouchMCPOAuthAccessTokenLastUsed(ctx, tok.ID, now.Add(5*time.Minute)))

	// Revoke family must revoke both grant and access token.
	require.NoError(t, cs.RevokeMCPOAuthGrantFamily(ctx, grant.ID, now.Add(10*time.Minute)))
	gotGrant, err := cs.GetMCPOAuthGrant(ctx, grant.ID)
	require.NoError(t, err)
	assert.True(t, gotGrant.Revoked)
	assert.NotNil(t, gotGrant.RevokedAt)

	gotTok, err = cs.GetMCPOAuthAccessTokenByHash(ctx, "oat-hash-1")
	require.NoError(t, err)
	assert.True(t, gotTok.Revoked)
}

func TestMCPOAuthStore_BoundaryValidation(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := entadapter.NewCompositeStore(client)
	now := time.Now().UTC().Truncate(time.Microsecond)

	authReq := &store.MCPOAuthAuthRequest{
		ID:            uuid.NewString(),
		ClientID:      "c1",
		ClientKind:    store.MCPOAuthClientKindStatic,
		RedirectURI:   "http://127.0.0.1/cb",
		CodeChallenge: "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM",
		Resource:      "https://mcp.example.com/mcp",
		Scopes:        []string{"mcp:messaging"},
		ExpiresAt:     now.Add(10 * time.Minute),
	}
	require.NoError(t, cs.CreateMCPOAuthAuthRequest(ctx, authReq))

	badGrant := &store.MCPOAuthGrant{
		ID:           uuid.NewString(),
		UserID:       uuid.NewString(),
		ClientID:     "c1",
		ClientKind:   store.MCPOAuthClientKindStatic,
		Resource:     "https://mcp.example.com/mcp",
		BoundaryKind: string(permissions.BoundaryKindProject),
		ProjectID:    "", // invalid: project boundary without project_id
		Scopes:       []string{"mcp:messaging"},
	}
	code := &store.MCPOAuthAuthCode{
		ID:            uuid.NewString(),
		CodeHash:      "h1",
		GrantID:       badGrant.ID,
		UserID:        badGrant.UserID,
		ClientID:      "c1",
		RedirectURI:   "http://127.0.0.1/cb",
		CodeChallenge: authReq.CodeChallenge,
		Resource:      authReq.Resource,
		Scopes:        authReq.Scopes,
		ExpiresAt:     now.Add(time.Minute),
	}
	_, err := cs.ApproveMCPOAuthConsent(ctx, authReq.ID, now, badGrant, code)
	require.ErrorIs(t, err, store.ErrInvalidUATBoundary)
}

func TestMCPOAuthStore_DCRClients(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := entadapter.NewCompositeStore(client)
	now := time.Now().UTC().Truncate(time.Microsecond)

	expActive := now.Add(30 * 24 * time.Hour)
	c1 := &store.MCPOAuthClient{
		ID:                 uuid.NewString(),
		ClientID:           store.MCPOAuthDCRClientPrefix + uuid.NewString(),
		ClientName:         "Active DCR Client",
		RedirectURIs:       []string{"https://app.example.com/cb", "http://127.0.0.1/cb"},
		RegistrationIPHash: "ip-hash-1",
		CreatedAt:          now,
		ExpiresAt:          &expActive,
	}
	require.NoError(t, cs.CreateMCPOAuthClient(ctx, c1))

	// Duplicate client_id must fail.
	cDup := *c1
	cDup.ID = uuid.NewString()
	require.Error(t, cs.CreateMCPOAuthClient(ctx, &cDup))

	// Expired client should not be counted as active.
	expPast := now.Add(-time.Hour)
	c2 := &store.MCPOAuthClient{
		ID:                 uuid.NewString(),
		ClientID:           store.MCPOAuthDCRClientPrefix + uuid.NewString(),
		ClientName:         "Expired DCR Client",
		RedirectURIs:       []string{"https://expired.example.com/cb"},
		RegistrationIPHash: "ip-hash-2",
		CreatedAt:          now.Add(-31 * 24 * time.Hour),
		ExpiresAt:          &expPast,
	}
	require.NoError(t, cs.CreateMCPOAuthClient(ctx, c2))

	count, err := cs.CountActiveMCPOAuthClients(ctx, now)
	require.NoError(t, err)
	assert.Equal(t, 1, count)

	got, err := cs.GetMCPOAuthClientByClientID(ctx, c1.ClientID)
	require.NoError(t, err)
	assert.Equal(t, c1.ID, got.ID)
	assert.Equal(t, c1.ClientName, got.ClientName)
	assert.Equal(t, c1.RedirectURIs, got.RedirectURIs)
	assert.Equal(t, c1.RegistrationIPHash, got.RegistrationIPHash)
	assert.Nil(t, got.LastUsedAt)
	require.NotNil(t, got.ExpiresAt)
	assert.Equal(t, expActive.UTC(), got.ExpiresAt.UTC())

	usedAt := now.Add(2 * time.Hour)
	newExp := usedAt.Add(30 * 24 * time.Hour)
	require.NoError(t, cs.TouchMCPOAuthClientLastUsed(ctx, c1.ID, usedAt, newExp))

	got2, err := cs.GetMCPOAuthClientByClientID(ctx, c1.ClientID)
	require.NoError(t, err)
	require.NotNil(t, got2.LastUsedAt)
	assert.Equal(t, usedAt.UTC(), got2.LastUsedAt.UTC())
	require.NotNil(t, got2.ExpiresAt)
	assert.Equal(t, newExp.UTC(), got2.ExpiresAt.UTC())

	_, err = cs.GetMCPOAuthClientByClientID(ctx, "scion_dcr_missing")
	assert.ErrorIs(t, err, store.ErrNotFound)
}

func TestMCPOAuthStore_RefreshRotationAndUserRevoke(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := entadapter.NewCompositeStore(client)
	now := time.Now().UTC().Truncate(time.Microsecond)

	userA := uuid.NewString()
	userB := uuid.NewString()

	mintForUser := func(uid, suffix string) (*store.MCPOAuthGrant, *store.MCPOAuthAccessToken, *store.MCPOAuthRefreshToken) {
		req := &store.MCPOAuthAuthRequest{
			ID:            uuid.NewString(),
			ClientID:      "client-" + suffix,
			ClientKind:    store.MCPOAuthClientKindStatic,
			RedirectURI:   "http://127.0.0.1/cb",
			CodeChallenge: "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM",
			Resource:      "https://mcp.example.com/mcp",
			Scopes:        []string{"mcp:messaging"},
			ExpiresAt:     now.Add(10 * time.Minute),
		}
		require.NoError(t, cs.CreateMCPOAuthAuthRequest(ctx, req))
		grant := &store.MCPOAuthGrant{
			ID:                      uuid.NewString(),
			UserID:                  uid,
			ClientID:                req.ClientID,
			ClientKind:              req.ClientKind,
			Resource:                req.Resource,
			BoundaryKind:            string(permissions.BoundaryKindHub),
			Scopes:                  req.Scopes,
			CeilingVersion:          int(permissions.CeilingVersionV1),
			CeilingPermissionIDs:    []string{"inbox.read", "inbox.write"},
			CeilingPermissionIDsSet: true,
		}
		code := &store.MCPOAuthAuthCode{
			ID:            uuid.NewString(),
			CodeHash:      "code-hash-" + suffix,
			GrantID:       grant.ID,
			UserID:        uid,
			ClientID:      req.ClientID,
			RedirectURI:   req.RedirectURI,
			CodeChallenge: req.CodeChallenge,
			Resource:      req.Resource,
			Scopes:        req.Scopes,
			ExpiresAt:     now.Add(time.Minute),
		}
		ok, err := cs.ApproveMCPOAuthConsent(ctx, req.ID, now, grant, code)
		require.NoError(t, err)
		require.True(t, ok)

		at := &store.MCPOAuthAccessToken{
			ID:                      uuid.NewString(),
			GrantID:                 grant.ID,
			UserID:                  uid,
			ClientID:                req.ClientID,
			KeyHash:                 "at-hash-" + suffix,
			Prefix:                  "scion_oat_" + suffix,
			Resource:                req.Resource,
			BoundaryKind:            grant.BoundaryKind,
			Scopes:                  grant.Scopes,
			CeilingVersion:          grant.CeilingVersion,
			CeilingPermissionIDs:    grant.CeilingPermissionIDs,
			CeilingPermissionIDsSet: true,
			ExpiresAt:               now.Add(time.Hour),
		}
		rt := &store.MCPOAuthRefreshToken{
			ID:        uuid.NewString(),
			GrantID:   grant.ID,
			UserID:    uid,
			ClientID:  req.ClientID,
			TokenHash: "rt-hash-" + suffix,
			Resource:  req.Resource,
			ExpiresAt: now.Add(30 * 24 * time.Hour),
		}
		ok, err = cs.ConsumeMCPOAuthAuthCodeAndMintTokens(ctx, code.ID, now, at, rt)
		require.NoError(t, err)
		require.True(t, ok)
		return grant, at, rt
	}

	grantA, atA, rtA := mintForUser(userA, "a")
	grantB, atB, rtB := mintForUser(userB, "b")

	// GetMCPOAuthAccessToken by ID works.
	gotAT, err := cs.GetMCPOAuthAccessToken(ctx, atA.ID)
	require.NoError(t, err)
	assert.Equal(t, atA.ID, gotAT.ID)
	assert.False(t, gotAT.Revoked)

	// Rotate refresh token for userA.
	rtA2 := &store.MCPOAuthRefreshToken{
		ID:        uuid.NewString(),
		GrantID:   grantA.ID,
		ParentID:  rtA.ID,
		UserID:    userA,
		ClientID:  grantA.ClientID,
		TokenHash: "rt-hash-a2",
		Resource:  grantA.Resource,
		ExpiresAt: now.Add(31 * 24 * time.Hour),
	}
	atA2 := &store.MCPOAuthAccessToken{
		ID:                      uuid.NewString(),
		GrantID:                 grantA.ID,
		UserID:                  userA,
		ClientID:                grantA.ClientID,
		KeyHash:                 "at-hash-a2",
		Prefix:                  "scion_oat_a2",
		Resource:                grantA.Resource,
		BoundaryKind:            grantA.BoundaryKind,
		Scopes:                  []string{"mcp:messaging:read"},
		CeilingVersion:          int(permissions.CeilingVersionV1),
		CeilingPermissionIDs:    []string{"inbox.read"},
		CeilingPermissionIDsSet: true,
		ExpiresAt:               now.Add(2 * time.Hour),
	}
	rotated, err := cs.RotateMCPOAuthRefreshToken(ctx, rtA.ID, now.Add(time.Minute), rtA2, atA2)
	require.NoError(t, err)
	require.True(t, rotated)

	// Second rotation on already-rotated rtA must fail CAS.
	rtA3 := *rtA2
	rtA3.ID = uuid.NewString()
	rtA3.TokenHash = "rt-hash-a3"
	atA3 := *atA2
	atA3.ID = uuid.NewString()
	atA3.KeyHash = "at-hash-a3"
	rotated2, err := cs.RotateMCPOAuthRefreshToken(ctx, rtA.ID, now.Add(2*time.Minute), &rtA3, &atA3)
	require.NoError(t, err)
	assert.False(t, rotated2)

	// Verify old refresh token has rotated_at set and successor has parent_id set.
	oldRT, err := cs.GetMCPOAuthRefreshTokenByHash(ctx, "rt-hash-a")
	require.NoError(t, err)
	assert.NotNil(t, oldRT.RotatedAt)
	newRT, err := cs.GetMCPOAuthRefreshTokenByHash(ctx, "rt-hash-a2")
	require.NoError(t, err)
	assert.Equal(t, rtA.ID, newRT.ParentID)

	// Revoke single access token.
	require.NoError(t, cs.RevokeMCPOAuthAccessToken(ctx, atA.ID))
	gotAT, err = cs.GetMCPOAuthAccessToken(ctx, atA.ID)
	require.NoError(t, err)
	assert.True(t, gotAT.Revoked)

	// RevokeMCPOAuthForUser revokes all userA grants/tokens and leaves userB untouched.
	n, err := cs.RevokeMCPOAuthForUser(ctx, userA, now.Add(5*time.Minute))
	require.NoError(t, err)
	assert.Equal(t, 1, n)

	gotGrantA, err := cs.GetMCPOAuthGrant(ctx, grantA.ID)
	require.NoError(t, err)
	assert.True(t, gotGrantA.Revoked)
	gotATA2, err := cs.GetMCPOAuthAccessToken(ctx, atA2.ID)
	require.NoError(t, err)
	assert.True(t, gotATA2.Revoked)
	gotRTA2, err := cs.GetMCPOAuthRefreshTokenByHash(ctx, "rt-hash-a2")
	require.NoError(t, err)
	assert.True(t, gotRTA2.Revoked)

	// UserB remains untouched.
	gotGrantB, err := cs.GetMCPOAuthGrant(ctx, grantB.ID)
	require.NoError(t, err)
	assert.False(t, gotGrantB.Revoked)
	gotATB, err := cs.GetMCPOAuthAccessToken(ctx, atB.ID)
	require.NoError(t, err)
	assert.False(t, gotATB.Revoked)
	gotRTB, err := cs.GetMCPOAuthRefreshTokenByHash(ctx, rtB.TokenHash)
	require.NoError(t, err)
	assert.False(t, gotRTB.Revoked)
}
