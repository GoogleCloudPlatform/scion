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
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/multiidentity"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMultiIdentityP2_ExperimentOff_Returns404(t *testing.T) {
	ctx := context.Background()
	srv, st := testServer(t)
	setServerExperimentDefault(t, srv, experiments.HubMultiIdentity, false)

	admin := &store.User{
		ID:          uuid.NewString(),
		Email:       "admin@corp.example",
		DisplayName: "Admin",
		Role:        store.UserRoleAdmin,
		Status:      store.UserStatusActive,
	}
	require.NoError(t, st.CreateUser(ctx, admin))
	ensureSuperAdminRoleBinding(ctx, st, admin.ID)
	tok, _, err := srv.userTokenService.MintAccessToken(UserTokenSubject{
		UserID:      admin.ID,
		Email:       admin.Email,
		DisplayName: admin.DisplayName,
		Role:        admin.Role,
		ClientType:  ClientTypeWeb,
		AuthTime:    time.Now().UTC().Unix(),
	})
	require.NoError(t, err)

	routes := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/v1/users/me/identities"},
		{http.MethodPost, "/api/v1/users/me/identities/link/start"},
		{http.MethodPut, "/api/v1/users/me/identities/" + uuid.NewString() + "/primary"},
		{http.MethodDelete, "/api/v1/users/me/identities/" + uuid.NewString()},
		{http.MethodGet, "/api/v1/admin/users/" + admin.ID + "/identities"},
		{http.MethodDelete, "/api/v1/admin/users/" + admin.ID + "/identities/" + uuid.NewString()},
	}
	for _, rt := range routes {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(rt.method, rt.path, nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		srv.Handler().ServeHTTP(rec, req)
		assert.Equal(t, http.StatusNotFound, rec.Code, "%s %s must 404 when experiment is off", rt.method, rt.path)
	}
}

func TestMultiIdentityP2_ListSetPrimaryUnlink_ImmediateSessionInvalidationAndD1Demotion(t *testing.T) {
	ctx := context.Background()
	srv, st := testServer(t)
	setServerExperimentDefault(t, srv, experiments.HubMultiIdentity, true)
	srv.config.AdminEmails = []string{"alice@corp.example"}
	srv.demotionSafe.Store(true)

	ep := NewChannelEventPublisher()
	defer ep.Close()
	srv.SetEventPublisher(ep)

	alice := &store.User{
		ID:          uuid.NewString(),
		Email:       "alice@corp.example",
		DisplayName: "Alice",
		Role:        store.UserRoleAdmin,
		Status:      store.UserStatusActive,
	}
	require.NoError(t, st.CreateUser(ctx, alice))
	ensureSuperAdminRoleBinding(ctx, st, alice.ID)

	workID := uuid.NewString()
	personalID := uuid.NewString()
	require.NoError(t, st.CreateExternalIdentity(ctx, &store.ExternalIdentityBinding{
		ID:            workID,
		Provider:      "google",
		Issuer:        googleCanonicalIssuer,
		Subject:       "sub-alice-work",
		UserID:        alice.ID,
		Email:         "alice@corp.example",
		EmailVerified: true,
		HostedDomain:  "corp.example",
		IsPrimary:     true,
	}))
	require.NoError(t, st.CreateExternalIdentity(ctx, &store.ExternalIdentityBinding{
		ID:            personalID,
		Provider:      "google",
		Issuer:        googleCanonicalIssuer,
		Subject:       "sub-alice-personal",
		UserID:        alice.ID,
		Email:         "alice@gmail.com",
		EmailVerified: true,
		IsPrimary:     false,
	}))

	// Mint two interactive sessions: one authenticated via workID, one via personalID.
	authTime := time.Now().UTC().Add(-2 * time.Minute).Unix()
	tokWork, _, err := srv.userTokenService.MintAccessToken(UserTokenSubject{
		UserID:            alice.ID,
		Email:             alice.Email,
		DisplayName:       alice.DisplayName,
		Role:              store.UserRoleAdmin,
		ClientType:        ClientTypeWeb,
		LoginIdentityID:   workID,
		LoginEmail:        "alice@corp.example",
		LoginHostedDomain: "corp.example",
		AuthTime:          authTime,
	})
	require.NoError(t, err)

	tokPersonal, _, err := srv.userTokenService.MintAccessToken(UserTokenSubject{
		UserID:          alice.ID,
		Email:           alice.Email,
		DisplayName:     alice.DisplayName,
		Role:            store.UserRoleAdmin,
		ClientType:      ClientTypeWeb,
		LoginIdentityID: personalID,
		LoginEmail:      "alice@gmail.com",
		AuthTime:        authTime,
	})
	require.NoError(t, err)

	// Mint a profile-scoped PAT (D5: must survive unlinking an identity).
	aliceCtx := contextWithCredentialContext(
		contextWithIdentity(ctx, NewAuthenticatedUser(alice.ID, alice.Email, alice.DisplayName, store.UserRoleAdmin, string(ClientTypeWeb))),
		CredentialContext{Kind: CredentialKindInteractive},
	)
	patValue, _, err := srv.uatService.CreateTokenWithParams(aliceCtx, CreateTokenParams{
		UserID:   alice.ID,
		Name:     "ci-token",
		Boundary: TokenBoundary{Kind: BoundaryKindHub},
		Scopes:   []string{"user:read"},
	})
	require.NoError(t, err)

	// Subscribe to membership-changed events to verify SEC-4 SSE invalidation signal.
	membershipCh, unsub := subscribeMembershipChanged(ep, alice.ID)
	defer unsub()

	// 1. GET /api/v1/users/me/identities marks isPrimary and isCurrentSession.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/users/me/identities", nil)
	req.Header.Set("Authorization", "Bearer "+tokPersonal)
	srv.Handler().ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
	var listResp multiidentity.ListIdentitiesResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &listResp))
	require.Len(t, listResp.Identities, 2)

	// 2. GET /api/v1/users/{id} returns linkedIdentities for Hub admin.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/v1/users/"+alice.ID, nil)
	req.Header.Set("Authorization", "Bearer "+tokWork)
	srv.Handler().ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var userResp UserWithCapabilities
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &userResp))
	require.Len(t, userResp.LinkedIdentities, 2)

	// 3. PAT is refused on session-only mutation (PUT .../primary).
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPut, "/api/v1/users/me/identities/"+personalID+"/primary", nil)
	req.Header.Set("Authorization", "Bearer "+patValue)
	srv.Handler().ServeHTTP(rec, req)
	assert.Equal(t, http.StatusForbidden, rec.Code)

	// 4. Promote personalID to primary via interactive session.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPut, "/api/v1/users/me/identities/"+personalID+"/primary", nil)
	req.Header.Set("Authorization", "Bearer "+tokPersonal)
	srv.Handler().ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	liveAlice, err := st.GetUser(ctx, alice.ID)
	require.NoError(t, err)
	assert.Equal(t, "alice@gmail.com", liveAlice.Email)

	// 5. Unlink workID (the sole admin_emails identity) using tokPersonal.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodDelete, "/api/v1/users/me/identities/"+workID, nil)
	req.Header.Set("Authorization", "Bearer "+tokPersonal)
	srv.Handler().ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var unlinkResp multiidentity.UnlinkResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &unlinkResp))
	assert.Equal(t, workID, unlinkResp.UnlinkedIdentityID)
	assert.True(t, unlinkResp.RoleDemoted, "unlinking sole admin_emails identity must demote profile role (D1)")

	// Verify SEC-4 SSE invalidation event published for workID.
	select {
	case evt := <-membershipCh:
		gotID, ok := membershipChangedUnlinkedIdentity(evt)
		require.True(t, ok)
		assert.Equal(t, workID, gotID)
	case <-time.After(2 * time.Second):
		t.Fatal("expected identity_unlinked event on membershipCh")
	}

	// 6. Session authenticated via workID is IMMEDIATELY rejected with 401.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", nil)
	req.Header.Set("Authorization", "Bearer "+tokWork)
	srv.Handler().ServeHTTP(rec, req)
	assert.Equal(t, http.StatusUnauthorized, rec.Code)

	// 7. Session authenticated via personalID stays active and immediately observes demoted role.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", nil)
	req.Header.Set("Authorization", "Bearer "+tokPersonal)
	srv.Handler().ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var meResp UserResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &meResp))
	assert.Equal(t, "alice@gmail.com", meResp.Email)
	assert.NotEqual(t, store.UserRoleAdmin, meResp.Role, "live role overlay must reflect D1 demotion immediately")

	// 8. Profile-scoped PAT (D5) remains valid after unlink.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/v1/users/me/identities", nil)
	req.Header.Set("Authorization", "Bearer "+patValue)
	srv.Handler().ServeHTTP(rec, req)
	assert.Equal(t, http.StatusOK, rec.Code)
}

func TestMultiIdentityP2_SEC3_TargetOnlyDomainBypassAndSecondaryEmailResolution(t *testing.T) {
	ctx := context.Background()
	srv, st := testServer(t)
	setServerExperimentDefault(t, srv, experiments.HubMultiIdentity, true)
	srv.config.AuthorizedDomains = []string{"corp.example"}
	srv.config.AdminEmails = []string{"boss@corp.example"}
	srv.config.UserAccessMode = "domain_restricted"

	// Target-only domain check (SEC-3): boss@corp.example is in admin_emails,
	// but linking personal@gmail.com must STILL be denied!
	deps := multiIdentityDeps{s: srv}
	assert.NotEmpty(t, deps.CheckTargetIdentityDomainPolicy(ctx, "personal@gmail.com"),
		"SEC-3: non-authorized target domain must be denied even when caller is admin")
	assert.Empty(t, deps.CheckTargetIdentityDomainPolicy(ctx, "boss.alt@corp.example"),
		"authorized target domain must be allowed")
	assert.Empty(t, deps.CheckTargetIdentityDomainPolicy(ctx, "boss@corp.example"),
		"target email itself in admin_emails must be allowed")

	// Secondary email resolution prevents duplicate invites & duplicate Google bootstrap.
	alice := &store.User{
		ID:          uuid.NewString(),
		Email:       "alice@corp.example",
		DisplayName: "Alice",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
	}
	require.NoError(t, st.CreateUser(ctx, alice))
	ensureSuperAdminRoleBinding(ctx, st, alice.ID)
	require.NoError(t, st.CreateExternalIdentity(ctx, &store.ExternalIdentityBinding{
		ID:            uuid.NewString(),
		Provider:      "google",
		Issuer:        googleCanonicalIssuer,
		Subject:       "sub-alice-secondary",
		UserID:        alice.ID,
		Email:         "alice.secondary@corp.example",
		EmailVerified: true,
		IsPrimary:     false,
	}))

	// ResolveUserByEmail via Server helper returns Alice with primary email.
	resolved, err := srv.resolveUserByEmail(ctx, "ALICE.SECONDARY@CORP.EXAMPLE")
	require.NoError(t, err)
	assert.Equal(t, alice.ID, resolved.ID)
	assert.Equal(t, "alice@corp.example", resolved.Email)

	// lookupPendingUser detects existing active profile for secondary email.
	existing, outcome, err := lookupPendingUser(ctx, st, "alice.secondary@corp.example", PendingUserSpec{Email: "alice.secondary@corp.example"})
	require.NoError(t, err)
	assert.Equal(t, alice.ID, existing.ID)
	assert.Equal(t, PendingExistingActive, outcome)

	// GoogleIdentityResolver refuses provisioning a duplicate user when a new
	// Google sub presents Alice's secondary verified email.
	resolver := NewGoogleIdentityResolver(st, st, func(context.Context, string) bool { return true }, nil, nil)
	_, _, err = resolver.ResolveWithBinding(ctx, &ValidatedGoogleIdentity{
		Subject:       "sub-different-person",
		Email:         "alice.secondary@corp.example",
		EmailVerified: true,
		HostedDomain:  "corp.example",
		Issuer:        googleCanonicalIssuer,
	}, ResolvePolicy{DisallowServiceAccounts: true})
	require.ErrorIs(t, err, errBindingConflict)
}

func TestMultiIdentityP2_AdminEndpoints_AuthzAndUnlink(t *testing.T) {
	ctx := context.Background()
	srv, st := testServer(t)
	setServerExperimentDefault(t, srv, experiments.HubMultiIdentity, true)

	admin := &store.User{
		ID:          uuid.NewString(),
		Email:       "admin@corp.example",
		DisplayName: "Admin",
		Role:        store.UserRoleAdmin,
		Status:      store.UserStatusActive,
	}
	member := &store.User{
		ID:          uuid.NewString(),
		Email:       "bob@corp.example",
		DisplayName: "Bob",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
	}
	require.NoError(t, st.CreateUser(ctx, admin))
	require.NoError(t, st.CreateUser(ctx, member))
	ensureSuperAdminRoleBinding(ctx, st, admin.ID)

	bobID1 := uuid.NewString()
	bobID2 := uuid.NewString()
	require.NoError(t, st.CreateExternalIdentity(ctx, &store.ExternalIdentityBinding{
		ID:            bobID1,
		Provider:      "google",
		Issuer:        googleCanonicalIssuer,
		Subject:       "sub-bob-1",
		UserID:        member.ID,
		Email:         "bob@corp.example",
		EmailVerified: true,
		IsPrimary:     true,
	}))
	require.NoError(t, st.CreateExternalIdentity(ctx, &store.ExternalIdentityBinding{
		ID:            bobID2,
		Provider:      "google",
		Issuer:        googleCanonicalIssuer,
		Subject:       "sub-bob-2",
		UserID:        member.ID,
		Email:         "bob@gmail.com",
		EmailVerified: true,
		IsPrimary:     false,
	}))

	tokAdmin, _, err := srv.userTokenService.MintAccessToken(UserTokenSubject{
		UserID:      admin.ID,
		Email:       admin.Email,
		DisplayName: admin.DisplayName,
		Role:        store.UserRoleAdmin,
		ClientType:  ClientTypeWeb,
		AuthTime:    time.Now().UTC().Unix(),
	})
	require.NoError(t, err)

	tokMember, _, err := srv.userTokenService.MintAccessToken(UserTokenSubject{
		UserID:      member.ID,
		Email:       member.Email,
		DisplayName: member.DisplayName,
		Role:        store.UserRoleMember,
		ClientType:  ClientTypeWeb,
		AuthTime:    time.Now().UTC().Unix(),
	})
	require.NoError(t, err)

	// Non-admin cannot list or unlink another user's identities.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/users/"+member.ID+"/identities", nil)
	req.Header.Set("Authorization", "Bearer "+tokMember)
	srv.Handler().ServeHTTP(rec, req)
	assert.Equal(t, http.StatusForbidden, rec.Code)

	// Admin lists Bob's identities.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/v1/admin/users/"+member.ID+"/identities", nil)
	req.Header.Set("Authorization", "Bearer "+tokAdmin)
	srv.Handler().ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var listResp multiidentity.ListIdentitiesResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &listResp))
	require.Len(t, listResp.Identities, 2)

	// Admin unlinks Bob's secondary identity.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodDelete, "/api/v1/admin/users/"+member.ID+"/identities/"+bobID2, bytes.NewBufferString(`{}`))
	req.Header.Set("Authorization", "Bearer "+tokAdmin)
	srv.Handler().ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	// Admin cannot unlink Bob's last remaining identity.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodDelete, "/api/v1/admin/users/"+member.ID+"/identities/"+bobID1, nil)
	req.Header.Set("Authorization", "Bearer "+tokAdmin)
	srv.Handler().ServeHTTP(rec, req)
	assert.Equal(t, http.StatusConflict, rec.Code)
}

func TestMultiIdentityP2_ServerInitializesGoogleLinkValidatorAndPropagatesSyncRoleError(t *testing.T) {
	ctx := context.Background()
	srv, st := testServer(t)
	assert.NotNil(t, srv.googleLinkValidator, "New must initialize googleLinkValidator with the shared JWKS validator")

	srv.config.AdminEmails = []string{"admin@corp.example"}
	srv.demotionSafe.Store(true)

	admin := &store.User{
		ID:          uuid.NewString(),
		Email:       "admin@gmail.com",
		DisplayName: "Admin",
		Role:        store.UserRoleAdmin,
		Status:      store.UserStatusActive,
	}
	require.NoError(t, st.CreateUser(ctx, admin))

	injectedErr := errors.New("simulated external identity lookup failure")
	faultStore := &hubstorefakes.HookStore{
		Store: st,
		OnGetExternalIdentitiesByUserID: func(context.Context, string) ([]*store.ExternalIdentityBinding, error) {
			return nil, injectedErr
		},
	}

	demoted, err := (multiIdentityDeps{s: srv}).SyncUserAdminRoleTx(ctx, faultStore, admin)
	require.ErrorIs(t, err, injectedErr)
	assert.False(t, demoted)
	assert.Equal(t, store.UserRoleAdmin, admin.Role, "store error must not demote an admin user")
}
