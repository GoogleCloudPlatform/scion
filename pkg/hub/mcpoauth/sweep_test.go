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
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/mcpoauth"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSweepOnce_PurgesPastRetentionAndPreservesActive(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := entadapter.NewCompositeStore(client)

	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	userID := uuid.New()

	// 1. Auth requests: >1h past expiry purged; 30m past expiry & active kept.
	reqOldID := uuid.New()
	reqRecentID := uuid.New()
	reqActiveID := uuid.New()
	for _, tc := range []struct {
		id  uuid.UUID
		exp time.Time
	}{
		{reqOldID, now.Add(-2 * time.Hour)},
		{reqRecentID, now.Add(-30 * time.Minute)},
		{reqActiveID, now.Add(5 * time.Minute)},
	} {
		require.NoError(t, cs.CreateMCPOAuthAuthRequest(ctx, &store.MCPOAuthAuthRequest{
			ID:            tc.id.String(),
			ClientID:      "client-a",
			ClientKind:    store.MCPOAuthClientKindStatic,
			RedirectURI:   "http://127.0.0.1/cb",
			CodeChallenge: "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM",
			Resource:      "https://mcp.example.com/mcp",
			Scopes:        []string{mcpoauth.ScopeMessaging},
			ExpiresAt:     tc.exp,
			CreatedAt:     tc.exp.Add(-10 * time.Minute),
		}))
	}

	// 2. Grants: revoked >30d purged; revoked 15d kept; active kept.
	grantOldRevokedID := uuid.New()
	grantRecentRevokedID := uuid.New()
	grantActiveID := uuid.New()
	_, err := client.MCPOAuthGrant.Create().
		SetID(grantOldRevokedID).SetUserID(userID).SetClientID("client-a").SetClientKind("static").
		SetResource("https://mcp.example.com/mcp").SetBoundaryKind(string(permissions.BoundaryKindHub)).
		SetScopes(`["mcp:messaging"]`).SetCeilingVersion(1).SetRevoked(true).
		SetRevokedAt(now.Add(-31 * 24 * time.Hour)).SetCreatedAt(now.Add(-40 * 24 * time.Hour)).
		Save(ctx)
	require.NoError(t, err)
	_, err = client.MCPOAuthGrant.Create().
		SetID(grantRecentRevokedID).SetUserID(userID).SetClientID("client-a").SetClientKind("static").
		SetResource("https://mcp.example.com/mcp").SetBoundaryKind(string(permissions.BoundaryKindHub)).
		SetScopes(`["mcp:messaging"]`).SetCeilingVersion(1).SetRevoked(true).
		SetRevokedAt(now.Add(-15 * 24 * time.Hour)).SetCreatedAt(now.Add(-20 * 24 * time.Hour)).
		Save(ctx)
	require.NoError(t, err)
	_, err = client.MCPOAuthGrant.Create().
		SetID(grantActiveID).SetUserID(userID).SetClientID("client-a").SetClientKind("static").
		SetResource("https://mcp.example.com/mcp").SetBoundaryKind(string(permissions.BoundaryKindHub)).
		SetScopes(`["mcp:messaging"]`).SetCeilingVersion(1).SetRevoked(false).
		SetCreatedAt(now.Add(-2 * time.Hour)).
		Save(ctx)
	require.NoError(t, err)

	// 3. Auth codes: >24h past expiry purged; 12h past expiry kept.
	codeOldID := uuid.New()
	codeRecentID := uuid.New()
	_, err = client.MCPOAuthAuthCode.Create().
		SetID(codeOldID).SetCodeHash("code-old").SetGrantID(grantActiveID).SetUserID(userID).
		SetClientID("client-a").SetRedirectURI("http://127.0.0.1/cb").SetCodeChallenge("ch").
		SetResource("https://mcp.example.com/mcp").SetScopes(`["mcp:messaging"]`).
		SetExpiresAt(now.Add(-25 * time.Hour)).SetCreatedAt(now.Add(-26 * time.Hour)).
		Save(ctx)
	require.NoError(t, err)
	_, err = client.MCPOAuthAuthCode.Create().
		SetID(codeRecentID).SetCodeHash("code-recent").SetGrantID(grantActiveID).SetUserID(userID).
		SetClientID("client-a").SetRedirectURI("http://127.0.0.1/cb").SetCodeChallenge("ch").
		SetResource("https://mcp.example.com/mcp").SetScopes(`["mcp:messaging"]`).
		SetExpiresAt(now.Add(-12 * time.Hour)).SetCreatedAt(now.Add(-13 * time.Hour)).
		Save(ctx)
	require.NoError(t, err)

	// 4. Access tokens: >24h past expiry purged; 12h past expiry & active kept.
	atOldID := uuid.New()
	atRecentID := uuid.New()
	atActiveID := uuid.New()
	for _, tc := range []struct {
		id   uuid.UUID
		hash string
		exp  time.Time
	}{
		{atOldID, "at-old", now.Add(-25 * time.Hour)},
		{atRecentID, "at-recent", now.Add(-12 * time.Hour)},
		{atActiveID, "at-active", now.Add(30 * time.Minute)},
	} {
		_, err = client.MCPOAuthAccessToken.Create().
			SetID(tc.id).SetGrantID(grantActiveID).SetUserID(userID).SetClientID("client-a").
			SetKeyHash(tc.hash).SetPrefix("scion_oat_test").SetResource("https://mcp.example.com/mcp").
			SetBoundaryKind(string(permissions.BoundaryKindHub)).SetScopes(`["mcp:messaging"]`).
			SetCeilingVersion(1).SetRevoked(false).SetExpiresAt(tc.exp).SetCreatedAt(tc.exp.Add(-time.Hour)).
			Save(ctx)
		require.NoError(t, err)
	}

	// 5. Refresh tokens: rotated >7d purged; expired >7d purged; revoked on grant revoked >7d purged;
	//    rotated 3d kept; active kept.
	rtRotatedOldID := uuid.New()
	rtExpiredOldID := uuid.New()
	rtRevokedOldGrantID := uuid.New()
	rtRotatedRecentID := uuid.New()
	rtActiveID := uuid.New()

	_, err = client.MCPOAuthRefreshToken.Create().
		SetID(rtRotatedOldID).SetGrantID(grantActiveID).SetUserID(userID).SetClientID("client-a").
		SetTokenHash("rt-rot-old").SetResource("https://mcp.example.com/mcp").
		SetRotatedAt(now.Add(-8 * 24 * time.Hour)).SetRevoked(false).
		SetExpiresAt(now.Add(10 * 24 * time.Hour)).SetCreatedAt(now.Add(-10 * 24 * time.Hour)).
		Save(ctx)
	require.NoError(t, err)
	_, err = client.MCPOAuthRefreshToken.Create().
		SetID(rtExpiredOldID).SetGrantID(grantActiveID).SetUserID(userID).SetClientID("client-a").
		SetTokenHash("rt-exp-old").SetResource("https://mcp.example.com/mcp").
		SetRevoked(false).SetExpiresAt(now.Add(-8 * 24 * time.Hour)).SetCreatedAt(now.Add(-40 * 24 * time.Hour)).
		Save(ctx)
	require.NoError(t, err)
	_, err = client.MCPOAuthRefreshToken.Create().
		SetID(rtRevokedOldGrantID).SetGrantID(grantRecentRevokedID).SetUserID(userID).SetClientID("client-a").
		SetTokenHash("rt-rev-old-grant").SetResource("https://mcp.example.com/mcp").
		SetRevoked(true).SetExpiresAt(now.Add(10 * 24 * time.Hour)).SetCreatedAt(now.Add(-20 * 24 * time.Hour)).
		Save(ctx)
	require.NoError(t, err)
	_, err = client.MCPOAuthRefreshToken.Create().
		SetID(rtRotatedRecentID).SetGrantID(grantActiveID).SetUserID(userID).SetClientID("client-a").
		SetTokenHash("rt-rot-recent").SetResource("https://mcp.example.com/mcp").
		SetRotatedAt(now.Add(-3 * 24 * time.Hour)).SetRevoked(false).
		SetExpiresAt(now.Add(20 * 24 * time.Hour)).SetCreatedAt(now.Add(-5 * 24 * time.Hour)).
		Save(ctx)
	require.NoError(t, err)
	_, err = client.MCPOAuthRefreshToken.Create().
		SetID(rtActiveID).SetGrantID(grantActiveID).SetUserID(userID).SetClientID("client-a").
		SetTokenHash("rt-active").SetResource("https://mcp.example.com/mcp").
		SetRevoked(false).SetExpiresAt(now.Add(29 * 24 * time.Hour)).SetCreatedAt(now.Add(-time.Hour)).
		Save(ctx)
	require.NoError(t, err)

	// 6. DCR clients: expires_at < now purged; future expires_at & nil expires_at kept.
	clientOldID := uuid.New()
	clientActiveID := uuid.New()
	clientNoExpID := uuid.New()
	_, err = client.MCPOAuthClient.Create().
		SetID(clientOldID).SetClientID("scion_dcr_old").SetRedirectUris(`["https://a.example/cb"]`).
		SetExpiresAt(now.Add(-time.Minute)).SetCreatedAt(now.Add(-31 * 24 * time.Hour)).
		Save(ctx)
	require.NoError(t, err)
	_, err = client.MCPOAuthClient.Create().
		SetID(clientActiveID).SetClientID("scion_dcr_active").SetRedirectUris(`["https://b.example/cb"]`).
		SetExpiresAt(now.Add(10 * 24 * time.Hour)).SetCreatedAt(now.Add(-time.Hour)).
		Save(ctx)
	require.NoError(t, err)
	_, err = client.MCPOAuthClient.Create().
		SetID(clientNoExpID).SetClientID("scion_dcr_noexp").SetRedirectUris(`["https://c.example/cb"]`).
		SetCreatedAt(now.Add(-time.Hour)).
		Save(ctx)
	require.NoError(t, err)

	svc := mcpoauth.New(&threadSafeFakeDeps{st: cs, now: now})
	res, err := svc.SweepOnce(ctx)
	require.NoError(t, err)

	assert.Equal(t, 1, res.AuthRequestsDeleted)
	assert.Equal(t, 1, res.AuthCodesDeleted)
	assert.Equal(t, 1, res.AccessTokensDeleted)
	assert.Equal(t, 3, res.RefreshTokensDeleted)
	assert.Equal(t, 1, res.GrantsDeleted)
	assert.Equal(t, 1, res.ClientsDeleted)

	// Verify active and within-retention rows survived untouched.
	_, err = cs.GetMCPOAuthAuthRequest(ctx, reqOldID.String())
	assert.ErrorIs(t, err, store.ErrNotFound)
	_, err = cs.GetMCPOAuthAuthRequest(ctx, reqRecentID.String())
	assert.NoError(t, err)
	_, err = cs.GetMCPOAuthAuthRequest(ctx, reqActiveID.String())
	assert.NoError(t, err)

	_, err = cs.GetMCPOAuthAuthCodeByHash(ctx, "code-old")
	assert.ErrorIs(t, err, store.ErrNotFound)
	_, err = cs.GetMCPOAuthAuthCodeByHash(ctx, "code-recent")
	assert.NoError(t, err)

	_, err = cs.GetMCPOAuthAccessToken(ctx, atOldID.String())
	assert.ErrorIs(t, err, store.ErrNotFound)
	_, err = cs.GetMCPOAuthAccessToken(ctx, atRecentID.String())
	assert.NoError(t, err)
	_, err = cs.GetMCPOAuthAccessToken(ctx, atActiveID.String())
	assert.NoError(t, err)

	_, err = cs.GetMCPOAuthRefreshTokenByHash(ctx, "rt-rot-old")
	assert.ErrorIs(t, err, store.ErrNotFound)
	_, err = cs.GetMCPOAuthRefreshTokenByHash(ctx, "rt-exp-old")
	assert.ErrorIs(t, err, store.ErrNotFound)
	_, err = cs.GetMCPOAuthRefreshTokenByHash(ctx, "rt-rev-old-grant")
	assert.ErrorIs(t, err, store.ErrNotFound)
	_, err = cs.GetMCPOAuthRefreshTokenByHash(ctx, "rt-rot-recent")
	assert.NoError(t, err)
	_, err = cs.GetMCPOAuthRefreshTokenByHash(ctx, "rt-active")
	assert.NoError(t, err)

	_, err = cs.GetMCPOAuthGrant(ctx, grantOldRevokedID.String())
	assert.ErrorIs(t, err, store.ErrNotFound)
	_, err = cs.GetMCPOAuthGrant(ctx, grantRecentRevokedID.String())
	assert.NoError(t, err)
	activeGrant, err := cs.GetMCPOAuthGrant(ctx, grantActiveID.String())
	require.NoError(t, err)
	assert.False(t, activeGrant.Revoked, "sweep must never revoke active grants")

	existsOld, err := client.MCPOAuthClient.Get(ctx, clientOldID)
	assert.Error(t, err)
	assert.Nil(t, existsOld)
	_, err = client.MCPOAuthClient.Get(ctx, clientActiveID)
	assert.NoError(t, err)
	_, err = client.MCPOAuthClient.Get(ctx, clientNoExpID)
	assert.NoError(t, err)
}

func TestSweeper_ExitsCleanlyOnCancelAndStop(t *testing.T) {
	client := enttest.NewClient(t)
	cs := entadapter.NewCompositeStore(client)
	deps := &threadSafeFakeDeps{st: cs, now: time.Now().UTC()}

	ctx, cancel := context.WithCancel(context.Background())
	sw := mcpoauth.NewSweeper(deps, 10*time.Millisecond)
	sw.Start(ctx)
	// Second Start is a no-op.
	sw.Start(ctx)

	// Allow at least one tick to run.
	time.Sleep(35 * time.Millisecond)

	cancel()
	done := make(chan struct{})
	go func() {
		sw.Stop()
		// Double Stop is safe.
		sw.Stop()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Sweeper.Stop() did not return promptly after context cancel")
	}

	// Start after Stop must be a no-op.
	sw.Start(context.Background())
}
