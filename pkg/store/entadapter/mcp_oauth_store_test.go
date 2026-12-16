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
