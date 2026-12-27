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
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/mcpoauth"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setMCPOAuthTestExperiments(t *testing.T, srv *Server, overrides map[string]bool) {
	t.Helper()
	var active []experiments.Experiment
	for _, e := range srv.experimentRegistry().All() {
		if on, ok := overrides[e.Name]; ok {
			e.Default = on
		}
		active = append(active, e)
	}
	reg, err := experiments.NewRegistry(active, nil)
	require.NoError(t, err)
	srv.experiments = reg
}

func seedTestMCPOAuthTokens(t *testing.T, s store.Store, userID, suffix string, expiresAt time.Time) (rawAccess string, grant *store.MCPOAuthGrant, accessTok *store.MCPOAuthAccessToken, refreshTok *store.MCPOAuthRefreshToken) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)

	req := &store.MCPOAuthAuthRequest{
		ID:            uuid.NewString(),
		ClientID:      "p3-client-" + suffix,
		ClientName:    "P3 Client",
		ClientKind:    store.MCPOAuthClientKindStatic,
		RedirectURI:   "http://127.0.0.1/callback",
		CodeChallenge: "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM",
		Resource:      "https://mcp.example.com/mcp",
		Scopes:        []string{mcpoauth.ScopeMessaging},
		ExpiresAt:     now.Add(10 * time.Minute),
		CreatedAt:     now,
	}
	require.NoError(t, s.CreateMCPOAuthAuthRequest(ctx, req))

	ceiling, ok := mcpoauth.CeilingForScopes([]string{mcpoauth.ScopeMessaging})
	require.True(t, ok)

	grant = &store.MCPOAuthGrant{
		ID:                      uuid.NewString(),
		UserID:                  userID,
		ClientID:                req.ClientID,
		ClientName:              req.ClientName,
		ClientKind:              req.ClientKind,
		Resource:                req.Resource,
		BoundaryKind:            string(permissions.BoundaryKindHub),
		Scopes:                  []string{mcpoauth.ScopeMessaging},
		CeilingVersion:          int(ceiling.Version),
		CeilingPermissionIDs:    ceiling.PermissionIDs,
		CeilingPermissionIDsSet: true,
		CreatedAt:               now,
	}
	code := &store.MCPOAuthAuthCode{
		ID:            uuid.NewString(),
		CodeHash:      "code-hash-" + suffix + "-" + uuid.NewString(),
		GrantID:       grant.ID,
		UserID:        userID,
		ClientID:      req.ClientID,
		RedirectURI:   req.RedirectURI,
		CodeChallenge: req.CodeChallenge,
		Resource:      req.Resource,
		Scopes:        req.Scopes,
		ExpiresAt:     now.Add(time.Minute),
		CreatedAt:     now,
	}
	approved, err := s.ApproveMCPOAuthConsent(ctx, req.ID, now, grant, code)
	require.NoError(t, err)
	require.True(t, approved)

	rawAccess = store.MCPOAuthAccessTokenPrefix + "test_" + suffix + "_" + uuid.NewString()
	sumAT := sha256.Sum256([]byte(rawAccess))
	rawRefresh := store.MCPOAuthRefreshTokenPrefix + "test_" + suffix + "_" + uuid.NewString()
	sumRT := sha256.Sum256([]byte(rawRefresh))

	accessTok = &store.MCPOAuthAccessToken{
		ID:                      uuid.NewString(),
		GrantID:                 grant.ID,
		UserID:                  userID,
		ClientID:                req.ClientID,
		KeyHash:                 hex.EncodeToString(sumAT[:]),
		Prefix:                  rawAccess[:16],
		Resource:                req.Resource,
		BoundaryKind:            grant.BoundaryKind,
		Scopes:                  grant.Scopes,
		CeilingVersion:          grant.CeilingVersion,
		CeilingPermissionIDs:    grant.CeilingPermissionIDs,
		CeilingPermissionIDsSet: true,
		ExpiresAt:               expiresAt,
		CreatedAt:               now,
	}
	refreshTok = &store.MCPOAuthRefreshToken{
		ID:        uuid.NewString(),
		GrantID:   grant.ID,
		UserID:    userID,
		ClientID:  req.ClientID,
		TokenHash: hex.EncodeToString(sumRT[:]),
		Resource:  req.Resource,
		ExpiresAt: now.Add(30 * 24 * time.Hour),
		CreatedAt: now,
	}
	minted, err := s.ConsumeMCPOAuthAuthCodeAndMintTokens(ctx, code.ID, now, accessTok, refreshTok)
	require.NoError(t, err)
	require.True(t, minted)
	return rawAccess, grant, accessTok, refreshTok
}

func TestMCPOAuth_SSEStreamCredentialRecheck(t *testing.T) {
	srv, s := testServer(t)
	ep := NewChannelEventPublisher()
	t.Cleanup(ep.Close)
	srv.SetEventPublisher(ep)
	ctx := context.Background()
	setMCPOAuthTestExperiments(t, srv, map[string]bool{
		experiments.MCPServer: true,
		experiments.MCPOAuth:  true,
	})

	userID := tid("mcpoauth-sse-user")
	email := userID + "@example.com"
	createTestUserWithRole(t, s, userID, email, store.UserRoleMember, store.SystemRoleHubMember)
	ensureHubMembership(ctx, s, userID)

	rawAccess, grant, accessTok, _ := seedTestMCPOAuthTokens(t, s, userID, "sse1", time.Now().UTC().Add(time.Hour))

	ident, err := srv.validateMCPOAuthAccessToken(ctx, rawAccess)
	require.NoError(t, err)
	oauthCtx := contextWithCredentialContext(contextWithIdentity(ctx, ident), credentialContextForIdentity(ident))

	// 1. streamTokenRecheck must return a non-nil ticker for CredentialKindOAuth.
	ch, stop := streamTokenRecheck(oauthCtx)
	require.NotNil(t, ch, "CredentialKindOAuth must trigger periodic SSE credential re-check")
	stop()

	// 2. bearerStillValid matrix for CredentialKindOAuth.
	assert.True(t, srv.bearerStillValid(oauthCtx), "active OAuth token must pass bearerStillValid")

	// Disabling hub.mcp_oauth fails closed immediately.
	setMCPOAuthTestExperiments(t, srv, map[string]bool{
		experiments.MCPServer: true,
		experiments.MCPOAuth:  false,
	})
	assert.False(t, srv.bearerStillValid(oauthCtx), "disabled hub.mcp_oauth must fail bearerStillValid")

	// Re-enabling passes again.
	setMCPOAuthTestExperiments(t, srv, map[string]bool{
		experiments.MCPServer: true,
		experiments.MCPOAuth:  true,
	})
	assert.True(t, srv.bearerStillValid(oauthCtx))

	// Revoking the access token fails bearerStillValid.
	require.NoError(t, s.RevokeMCPOAuthAccessToken(ctx, accessTok.ID))
	assert.False(t, srv.bearerStillValid(oauthCtx), "revoked OAuth access token must fail bearerStillValid")

	// Mint a second token to verify live open SSE stream termination on grant revocation.
	rawAccess2, grant2, _, _ := seedTestMCPOAuthTokens(t, s, userID, "sse2", time.Now().UTC().Add(time.Hour))
	_ = grant

	origInterval := streamCredentialRecheckInterval
	streamCredentialRecheckInterval = 20 * time.Millisecond
	t.Cleanup(func() { streamCredentialRecheckInterval = origInterval })

	streamCtx, cancelStream := context.WithTimeout(ctx, 5*time.Second)
	defer cancelStream()

	req := httptest.NewRequest(http.MethodGet, "/api/v1/users/me/messages/stream", nil).WithContext(streamCtx)
	req.Header.Set("Authorization", "Bearer "+rawAccess2)
	req.Header.Set("Accept", "text/event-stream")
	rec := newSyncFlushingRecorder()

	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.Handler().ServeHTTP(rec, req)
	}()

	// Wait until the SSE stream is open and streaming headers are written.
	require.Eventually(t, func() bool {
		return rec.flushed()
	}, 2*time.Second, 5*time.Millisecond, "SSE stream should open and flush")

	// Revoke the OAuth grant family while the SSE stream is open.
	require.NoError(t, s.RevokeMCPOAuthGrantFamily(ctx, grant2.ID, time.Now().UTC()))

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("open SSE stream using CredentialKindOAuth did not terminate after grant revocation")
	}

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.bodyString(), "stream ended: the credential does not authorize this stream")
}

type syncFlushingRecorder struct {
	*httptest.ResponseRecorder
	mu        sync.Mutex
	flushSeen bool
	buf       bytes.Buffer
}

func newSyncFlushingRecorder() *syncFlushingRecorder {
	return &syncFlushingRecorder{ResponseRecorder: httptest.NewRecorder()}
}

func (r *syncFlushingRecorder) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, _ = r.buf.Write(p)
	return r.ResponseRecorder.Write(p)
}

func (r *syncFlushingRecorder) Flush() {
	r.mu.Lock()
	r.flushSeen = true
	r.mu.Unlock()
	r.ResponseRecorder.Flush()
}

func (r *syncFlushingRecorder) flushed() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.flushSeen
}

func (r *syncFlushingRecorder) bodyString() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.buf.String()
}

func TestMCPOAuth_ForceDeleteUserTxCascade(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	adminID := tid("mcpoauth-del-admin")
	targetID := tid("mcpoauth-del-target")
	otherID := tid("mcpoauth-del-other")

	createTestUserWithRole(t, s, adminID, adminID+"@example.com", store.UserRoleAdmin, store.SystemRoleSuperAdmin)
	createTestUserWithRole(t, s, targetID, targetID+"@example.com", store.UserRoleMember, store.SystemRoleHubMember)
	createTestUserWithRole(t, s, otherID, otherID+"@example.com", store.UserRoleMember, store.SystemRoleHubMember)

	targetUser, err := s.GetUser(ctx, targetID)
	require.NoError(t, err)

	_, targetGrant, targetAT, targetRT := seedTestMCPOAuthTokens(t, s, targetID, "target", time.Now().UTC().Add(time.Hour))
	_, otherGrant, otherAT, otherRT := seedTestMCPOAuthTokens(t, s, otherID, "other", time.Now().UTC().Add(time.Hour))

	actor := NewAuthenticatedUser(adminID, adminID+"@example.com", "Admin", store.UserRoleAdmin, "web")
	var deletion *store.UserDeletion
	err = s.WithTx(ctx, func(tx store.Store) error {
		var joined bool
		var txErr error
		deletion, joined, _, txErr = srv.forceDeleteUserTx(ctx, tx, actor, false, targetUser, map[string]bool{}, AuditActor{
			PrincipalKind:  "user",
			PrincipalID:    adminID,
			CredentialKind: string(CredentialKindInteractive),
		})
		assert.False(t, joined)
		return txErr
	})
	require.NoError(t, err)
	require.NotNil(t, deletion)

	// Target user's grant, access token, and refresh token must all be revoked.
	gotGrant, err := s.GetMCPOAuthGrant(ctx, targetGrant.ID)
	require.NoError(t, err)
	assert.True(t, gotGrant.Revoked)
	assert.NotNil(t, gotGrant.RevokedAt)

	gotAT, err := s.GetMCPOAuthAccessToken(ctx, targetAT.ID)
	require.NoError(t, err)
	assert.True(t, gotAT.Revoked)

	gotRT, err := s.GetMCPOAuthRefreshTokenByHash(ctx, targetRT.TokenHash)
	require.NoError(t, err)
	assert.True(t, gotRT.Revoked)

	// Other user's grant and tokens must remain untouched.
	gotOtherGrant, err := s.GetMCPOAuthGrant(ctx, otherGrant.ID)
	require.NoError(t, err)
	assert.False(t, gotOtherGrant.Revoked)

	gotOtherAT, err := s.GetMCPOAuthAccessToken(ctx, otherAT.ID)
	require.NoError(t, err)
	assert.False(t, gotOtherAT.Revoked)

	gotOtherRT, err := s.GetMCPOAuthRefreshTokenByHash(ctx, otherRT.TokenHash)
	require.NoError(t, err)
	assert.False(t, gotOtherRT.Revoked)
}

func TestMCPOAuth_AuditLoggerWiringAndSecretStripping(t *testing.T) {
	srv, _ := testServer(t)
	var logBuf bytes.Buffer
	customLogger := &LogAuditLogger{
		prefix: "[Hub Audit]",
		log:    slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})),
	}
	srv.SetAuditLogger(customLogger)

	deps := mcpOAuthDeps{s: srv}
	deps.EmitAuditEvent(context.Background(), "mcp_oauth.refresh_token_reuse", "user-123", map[string]any{
		"grant_id":      "grant-abc",
		"token_id":      "tok-xyz",
		"client_id":     "client-1",
		"refresh_token": "scion_ort_MUST_NOT_APPEAR",
		"code_verifier": "verifier_MUST_NOT_APPEAR",
		"access_token":  "scion_oat_MUST_NOT_APPEAR",
	})

	out := logBuf.String()
	assert.Contains(t, out, "[Hub Audit] mcp_oauth audit event")
	assert.Contains(t, out, "mcp_oauth.refresh_token_reuse")
	assert.Contains(t, out, "grant-abc")
	assert.Contains(t, out, "tok-xyz")
	assert.Contains(t, out, "client-1")
	assert.NotContains(t, out, "MUST_NOT_APPEAR")
	assert.False(t, strings.Contains(out, "scion_ort_"))
	assert.False(t, strings.Contains(out, "scion_oat_"))
}
