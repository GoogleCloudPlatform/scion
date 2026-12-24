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
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestExperimentRegistry_HubMultiIdentityRegistered(t *testing.T) {
	exp, ok := experiments.Default().Lookup(experiments.HubMultiIdentity)
	require.True(t, ok, "hub.multi_identity must be registered")
	assert.False(t, exp.Default, "hub.multi_identity must default to false")
	assert.True(t, exp.HasLayer(experiments.LayerServer))
	assert.True(t, exp.HasLayer(experiments.LayerWeb))
	assert.Equal(t, experiments.StageAlpha, exp.Stage)
}

func TestMultiIdentityP1_UnifiedAuthMiddleware_LiveOverlayAndUnlinkRevocation(t *testing.T) {
	ctx := context.Background()
	srv, st := testServer(t)

	u := &store.User{
		ID:          uuid.NewString(),
		Email:       "alice@gmail.com",
		DisplayName: "Alice Original",
		Role:        store.UserRoleAdmin,
		Status:      store.UserStatusActive,
	}
	require.NoError(t, st.CreateUser(ctx, u))

	primaryID := uuid.NewString()
	workID := uuid.NewString()
	require.NoError(t, st.CreateExternalIdentity(ctx, &store.ExternalIdentityBinding{
		ID:            primaryID,
		Provider:      "google",
		Issuer:        googleCanonicalIssuer,
		Subject:       "sub-alice-personal",
		UserID:        u.ID,
		Email:         "alice@gmail.com",
		EmailVerified: true,
		IsPrimary:     true,
	}))
	require.NoError(t, st.CreateExternalIdentity(ctx, &store.ExternalIdentityBinding{
		ID:            workID,
		Provider:      "google",
		Issuer:        googleCanonicalIssuer,
		Subject:       "sub-alice-work",
		UserID:        u.ID,
		Email:         "alice@corp.example",
		EmailVerified: true,
		HostedDomain:  "corp.example",
		IsPrimary:     false,
	}))

	authTime := time.Now().UTC().Add(-2 * time.Minute).Unix()
	tokWork, _, err := srv.userTokenService.MintAccessToken(UserTokenSubject{
		UserID:            u.ID,
		Email:             u.Email,
		DisplayName:       u.DisplayName,
		Role:              store.UserRoleAdmin,
		SessionGeneration: u.SessionGeneration,
		ClientType:        ClientTypeCLI,
		LoginIdentityID:   workID,
		LoginEmail:        "alice@corp.example",
		LoginHostedDomain: "corp.example",
		AuthTime:          authTime,
	})
	require.NoError(t, err)

	tokPersonal, _, err := srv.userTokenService.MintAccessToken(UserTokenSubject{
		UserID:            u.ID,
		Email:             u.Email,
		DisplayName:       u.DisplayName,
		Role:              store.UserRoleAdmin,
		SessionGeneration: u.SessionGeneration,
		ClientType:        ClientTypeCLI,
		LoginIdentityID:   primaryID,
		LoginEmail:        "alice@gmail.com",
		AuthTime:          authTime,
	})
	require.NoError(t, err)

	// Mutate live users row: switch email, display name, and demote role.
	u.Email = "alice-new@gmail.com"
	u.DisplayName = "Alice Renamed"
	u.Role = store.UserRoleMember
	require.NoError(t, st.UpdateUser(ctx, u))

	// GET /api/v1/auth/me with tokWork must immediately reflect live email,
	// displayName, role, Cache-Control: no-store, and loginIdentity metadata.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", nil)
	req.Header.Set("Authorization", "Bearer "+tokWork)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))

	var meResp UserResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &meResp))
	assert.Equal(t, "alice-new@gmail.com", meResp.Email)
	assert.Equal(t, "Alice Renamed", meResp.DisplayName)
	assert.Equal(t, store.UserRoleMember, meResp.Role)
	require.NotNil(t, meResp.LoginIdentity)
	assert.Equal(t, workID, meResp.LoginIdentity.ID)
	assert.Equal(t, "google", meResp.LoginIdentity.Provider)
	assert.Equal(t, "alice@corp.example", meResp.LoginIdentity.Email)
	assert.Equal(t, "corp.example", meResp.LoginIdentity.HostedDomain)
	require.NotNil(t, meResp.LoginIdentity.AuthTime)
	assert.Equal(t, authTime, meResp.LoginIdentity.AuthTime.Unix())

	// Unlinking workID must immediately reject tokWork with 401 while leaving
	// tokPersonal active.
	require.NoError(t, st.DeleteExternalIdentity(ctx, workID))

	reqUnlinked := httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", nil)
	reqUnlinked.Header.Set("Authorization", "Bearer "+tokWork)
	recUnlinked := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recUnlinked, reqUnlinked)
	assert.Equal(t, http.StatusUnauthorized, recUnlinked.Code)

	reqStillValid := httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", nil)
	reqStillValid.Header.Set("Authorization", "Bearer "+tokPersonal)
	recStillValid := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recStillValid, reqStillValid)
	assert.Equal(t, http.StatusOK, recStillValid.Code)
}

func TestMultiIdentityP1_HandleAuthRefresh_StrictUserID_D1_Unlink_Merged(t *testing.T) {
	ctx := context.Background()
	srv, st := testServer(t)
	setServerExperimentDefault(t, srv, experiments.HubMultiIdentity, true)
	srv.config.AdminEmails = []string{"alice@corp.example"}
	srv.demotionSafe.Store(true)

	u := &store.User{
		ID:          uuid.NewString(),
		Email:       "alice-old@gmail.com",
		DisplayName: "Alice",
		Role:        store.UserRoleAdmin,
		Status:      store.UserStatusActive,
	}
	require.NoError(t, st.CreateUser(ctx, u))

	personalID := uuid.NewString()
	workID := uuid.NewString()
	require.NoError(t, st.CreateExternalIdentity(ctx, &store.ExternalIdentityBinding{
		ID:            personalID,
		Provider:      "google",
		Issuer:        googleCanonicalIssuer,
		Subject:       "sub-refresh-personal",
		UserID:        u.ID,
		Email:         "alice-old@gmail.com",
		EmailVerified: true,
		IsPrimary:     true,
	}))
	require.NoError(t, st.CreateExternalIdentity(ctx, &store.ExternalIdentityBinding{
		ID:            workID,
		Provider:      "google",
		Issuer:        googleCanonicalIssuer,
		Subject:       "sub-refresh-work",
		UserID:        u.ID,
		Email:         "alice@corp.example",
		EmailVerified: true,
		HostedDomain:  "corp.example",
		IsPrimary:     false,
	}))

	origAuthTime := time.Now().UTC().Add(-10 * time.Minute).Unix()
	_, refreshTok, _, err := srv.userTokenService.MintTokenPair(UserTokenSubject{
		UserID:            u.ID,
		Email:             "alice-old@gmail.com",
		DisplayName:       u.DisplayName,
		Role:              store.UserRoleAdmin,
		SessionGeneration: u.SessionGeneration,
		ClientType:        ClientTypeCLI,
		LoginIdentityID:   personalID,
		LoginEmail:        "alice-old@gmail.com",
		LoginHostedDomain: "",
		AuthTime:          origAuthTime,
	})
	require.NoError(t, err)

	// Switch primary email on users row. Refresh must look up strictly by
	// claims.UserID, retain admin role via D1 (verified work identity in
	// admin_emails), update token email to live users.email, and preserve
	// lid/lemail/auth_time verbatim.
	u.Email = "alice-switched@gmail.com"
	require.NoError(t, st.UpdateUser(ctx, u))

	doRefresh := func(tok string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(AuthRefreshRequest{RefreshToken: tok})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/refresh", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}

	rec := doRefresh(refreshTok)
	require.Equal(t, http.StatusOK, rec.Code)
	var resp AuthRefreshResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))

	newClaims, err := srv.userTokenService.ValidateUserToken(resp.AccessToken)
	require.NoError(t, err)
	assert.Equal(t, u.ID, newClaims.UserID)
	assert.Equal(t, "alice-switched@gmail.com", newClaims.Email)
	assert.Equal(t, store.UserRoleAdmin, newClaims.Role, "D1: verified linked admin identity retains admin role")
	assert.Equal(t, personalID, newClaims.LoginIdentityID)
	assert.Equal(t, "alice-old@gmail.com", newClaims.LoginEmail)
	assert.Equal(t, origAuthTime, newClaims.AuthTime, "refresh must not bump auth_time")

	// Unlinking personalID must immediately refuse refresh with 401.
	require.NoError(t, st.DeleteExternalIdentity(ctx, personalID))
	recUnlinked := doRefresh(resp.RefreshToken)
	assert.Equal(t, http.StatusUnauthorized, recUnlinked.Code)

	// Merged user must also be refused on refresh with 401.
	_, refreshTokWork, _, err := srv.userTokenService.MintTokenPair(UserTokenSubject{
		UserID:            u.ID,
		Email:             u.Email,
		DisplayName:       u.DisplayName,
		Role:              store.UserRoleAdmin,
		SessionGeneration: u.SessionGeneration,
		ClientType:        ClientTypeCLI,
		LoginIdentityID:   workID,
		LoginEmail:        "alice@corp.example",
		LoginHostedDomain: "corp.example",
		AuthTime:          origAuthTime,
	})
	require.NoError(t, err)
	require.NoError(t, st.MarkUserMerged(ctx, u.ID))
	recMerged := doRefresh(refreshTokWork)
	assert.Equal(t, http.StatusUnauthorized, recMerged.Code)
}

type miTestGoogleValidator struct {
	identity *ValidatedGoogleIdentity
}

func (v *miTestGoogleValidator) ValidateIDToken(_ context.Context, _ string, _ []string) (*ValidatedGoogleIdentity, error) {
	return v.identity, nil
}

func (v *miTestGoogleValidator) ValidateAccessToken(_ context.Context, _ string, _ []string) (*ValidatedGoogleIdentity, error) {
	return v.identity, nil
}

func TestMultiIdentityP1_V2_1_RefreshHubTokensAndGEExchange(t *testing.T) {
	ctx := context.Background()
	srv, st := testServer(t)

	u := &store.User{
		ID:          uuid.NewString(),
		Email:       "ge-user@gmail.com",
		DisplayName: "GE User",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
	}
	require.NoError(t, st.CreateUser(ctx, u))

	bindingID := uuid.NewString()
	require.NoError(t, st.CreateExternalIdentity(ctx, &store.ExternalIdentityBinding{
		ID:            bindingID,
		Provider:      "google",
		Issuer:        googleCanonicalIssuer,
		Subject:       "sub-ge-v2-1",
		UserID:        u.ID,
		Email:         "ge-user@gmail.com",
		EmailVerified: true,
		HostedDomain:  "",
		IsPrimary:     true,
	}))

	// 1. ws.refreshHubTokens propagates lid/lemail/lhd/auth_time and refuses unlinked lid.
	ws := NewWebServer(WebServerConfig{
		SessionSecret: "test-secret-key-32-bytes-minimum!",
	})
	ws.store = st
	ws.userTokenSvc = srv.userTokenService

	origAuthTime := time.Now().UTC().Add(-5 * time.Minute).Unix()
	_, refreshTok, _, err := srv.userTokenService.MintTokenPair(UserTokenSubject{
		UserID:            u.ID,
		Email:             u.Email,
		DisplayName:       u.DisplayName,
		Role:              u.Role,
		SessionGeneration: u.SessionGeneration,
		ClientType:        ClientTypeWeb,
		LoginIdentityID:   bindingID,
		LoginEmail:        "ge-user@gmail.com",
		LoginHostedDomain: "corp.example",
		AuthTime:          origAuthTime,
	})
	require.NoError(t, err)

	newAccess, _, _, err := ws.refreshHubTokens(ctx, refreshTok)
	require.NoError(t, err)
	claims, err := srv.userTokenService.ValidateUserToken(newAccess)
	require.NoError(t, err)
	assert.Equal(t, bindingID, claims.LoginIdentityID)
	assert.Equal(t, "ge-user@gmail.com", claims.LoginEmail)
	assert.Equal(t, "corp.example", claims.LoginHostedDomain)
	assert.Equal(t, origAuthTime, claims.AuthTime)

	// 2. GEExchangeService.Exchange propagates lid/lemail/lhd and keeps auth_time == 0.
	resolver := NewGoogleIdentityResolver(st, st, func(context.Context, string) bool { return true }, func(context.Context, string) string { return store.UserRoleMember }, nil)
	geSvc := NewGEExchangeService(
		GEGoogleExchangeConfig{
			Enabled:          true,
			AllowedClientIDs: []string{"test-client-id"},
			TokenTTL:         15 * time.Minute,
		},
		&miTestGoogleValidator{identity: &ValidatedGoogleIdentity{
			Subject:        "sub-ge-v2-1",
			Issuer:         googleCanonicalIssuer,
			Email:          "ge-user@gmail.com",
			HostedDomain:   "",
			DisplayName:    "GE User",
			UpstreamExpiry: time.Now().Add(time.Hour),
		}},
		srv.userTokenService,
		resolver,
		nil,
	)
	exResp, status, err := geSvc.Exchange(ctx, &ExchangeRequest{
		CredentialType: "id_token",
		Credential:     "dummy-id-token",
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)
	geClaims, err := srv.userTokenService.ValidateUserToken(exResp.AccessToken)
	require.NoError(t, err)
	assert.Equal(t, bindingID, geClaims.LoginIdentityID)
	assert.Equal(t, "ge-user@gmail.com", geClaims.LoginEmail)
	assert.Equal(t, int64(0), geClaims.AuthTime, "non-interactive GE tokens must leave auth_time unset")

	// Unlinking bindingID causes ws.refreshHubTokens to refuse with errHubRefreshRefused.
	require.NoError(t, st.DeleteExternalIdentity(ctx, bindingID))
	_, _, _, err = ws.refreshHubTokens(ctx, refreshTok)
	assert.ErrorIs(t, err, errHubRefreshRefused)
}

func TestMultiIdentityP1_SEC5_ReconcileSuperAdminBindings_MultiIdentityAndMerged(t *testing.T) {
	ctx := context.Background()
	_, st := testServer(t)

	// Active user whose primary email is personal Gmail, but verified secondary
	// Google identity is in admin_emails.
	adminUser := &store.User{
		ID:          uuid.NewString(),
		Email:       "alice@gmail.com",
		DisplayName: "Alice",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
	}
	require.NoError(t, st.CreateUser(ctx, adminUser))
	require.NoError(t, st.CreateExternalIdentity(ctx, &store.ExternalIdentityBinding{
		ID:            uuid.NewString(),
		Provider:      "google",
		Issuer:        googleCanonicalIssuer,
		Subject:       "sub-reconcile-admin",
		UserID:        adminUser.ID,
		Email:         "alice@corp.example",
		EmailVerified: true,
		HostedDomain:  "corp.example",
		IsPrimary:     false,
	}))

	// Merged user whose email is in admin_emails — must be skipped.
	mergedUser := &store.User{
		ID:          uuid.NewString(),
		Email:       "merged-admin@corp.example",
		DisplayName: "Merged Admin",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
	}
	require.NoError(t, st.CreateUser(ctx, mergedUser))
	require.NoError(t, st.MarkUserMerged(ctx, mergedUser.ID))

	demotionSafe, err := ReconcileSuperAdminBindings(ctx, st, []string{"alice@corp.example", "merged-admin@corp.example"}, store.UserRoleMember)
	require.NoError(t, err)
	assert.True(t, demotionSafe, "verified linked admin identity must count toward intendedAdminCount")

	gotAdmin, err := st.GetUser(ctx, adminUser.ID)
	require.NoError(t, err)
	assert.Equal(t, store.UserRoleAdmin, gotAdmin.Role)

	gotMerged, err := st.GetUser(ctx, mergedUser.ID)
	require.NoError(t, err)
	assert.Equal(t, store.UserStatusMerged, gotMerged.Status)
	assert.Equal(t, store.UserRoleMember, gotMerged.Role, "merged user must not be promoted")
}

func TestMultiIdentityP1_V2_2_MergedRefusalAndSecondaryDriftAndSAExclusion(t *testing.T) {
	ctx := context.Background()
	_, st := testServer(t)

	// 1. Merged user refused by applyLiveSignInPolicy and GoogleIdentityResolver.
	mergedUser := &store.User{
		ID:          uuid.NewString(),
		Email:       "merged-signin@gmail.com",
		DisplayName: "Merged",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
	}
	require.NoError(t, st.CreateUser(ctx, mergedUser))
	require.NoError(t, st.CreateExternalIdentity(ctx, &store.ExternalIdentityBinding{
		ID:            uuid.NewString(),
		Provider:      "google",
		Issuer:        googleCanonicalIssuer,
		Subject:       "sub-merged-user",
		UserID:        mergedUser.ID,
		Email:         "merged-signin@gmail.com",
		EmailVerified: true,
		IsPrimary:     true,
	}))
	require.NoError(t, st.MarkUserMerged(ctx, mergedUser.ID))
	mergedUser.Status = store.UserStatusMerged

	_, err := applyLiveSignInPolicy(ctx, signInPolicyDeps{
		authorize: func(context.Context, string) bool { return true },
	}, mergedUser, "Merged", "", false, signInPolicyPersistOpts{})
	assert.ErrorIs(t, err, ErrAccessDenied)

	resolver := NewGoogleIdentityResolver(st, st, func(context.Context, string) bool { return true }, func(context.Context, string) string { return store.UserRoleMember }, nil)
	_, _, err = resolver.ResolveWithBinding(ctx, &ValidatedGoogleIdentity{
		Subject: "sub-merged-user",
		Issuer:  googleCanonicalIssuer,
		Email:   "merged-signin@gmail.com",
	}, ResolvePolicy{})
	assert.ErrorIs(t, err, ErrAccessDenied)

	// 2. Interactive OAuth (DisallowServiceAccounts=true) refuses *.gserviceaccount.com.
	_, _, err = resolver.ResolveWithBinding(ctx, &ValidatedGoogleIdentity{
		Subject: "sub-sa-1",
		Issuer:  googleCanonicalIssuer,
		Email:   "bot@proj.iam.gserviceaccount.com",
	}, ResolvePolicy{DisallowServiceAccounts: true})
	assert.ErrorIs(t, err, ErrAccessDenied)

	// 3. Secondary identity email drift updates external_identities.email ONLY,
	// leaving users.email (primary) untouched.
	multiUser := &store.User{
		ID:          uuid.NewString(),
		Email:       "primary@gmail.com",
		DisplayName: "Multi User",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
	}
	require.NoError(t, st.CreateUser(ctx, multiUser))
	require.NoError(t, st.CreateExternalIdentity(ctx, &store.ExternalIdentityBinding{
		ID:            uuid.NewString(),
		Provider:      "google",
		Issuer:        googleCanonicalIssuer,
		Subject:       "sub-multi-primary",
		UserID:        multiUser.ID,
		Email:         "primary@gmail.com",
		EmailVerified: true,
		IsPrimary:     true,
	}))
	secID := uuid.NewString()
	require.NoError(t, st.CreateExternalIdentity(ctx, &store.ExternalIdentityBinding{
		ID:            secID,
		Provider:      "google",
		Issuer:        googleCanonicalIssuer,
		Subject:       "sub-multi-secondary",
		UserID:        multiUser.ID,
		Email:         "old-work@corp.example",
		EmailVerified: true,
		HostedDomain:  "corp.example",
		IsPrimary:     false,
	}))

	resolvedUser, resolvedBinding, err := resolver.ResolveWithBinding(ctx, &ValidatedGoogleIdentity{
		Subject:      "sub-multi-secondary",
		Issuer:       googleCanonicalIssuer,
		Email:        "new-work@corp.example",
		HostedDomain: "corp.example",
	}, ResolvePolicy{DisallowServiceAccounts: true})
	require.NoError(t, err)
	assert.Equal(t, multiUser.ID, resolvedUser.ID)
	assert.Equal(t, "primary@gmail.com", resolvedUser.Email, "secondary drift must not overwrite primary users.email")
	assert.Equal(t, secID, resolvedBinding.ID)
	assert.Equal(t, "new-work@corp.example", resolvedBinding.Email)

	storedSec, err := st.GetExternalIdentityByID(ctx, secID)
	require.NoError(t, err)
	assert.Equal(t, "new-work@corp.example", storedSec.Email)
}

func TestMultiIdentityP1_SubjectFirstInteractiveGoogleOAuth(t *testing.T) {
	ctx := context.Background()
	srv, st := testServer(t)
	setServerExperimentDefault(t, srv, experiments.HubMultiIdentity, true)

	// Provision user via first Google identity (authoritative gmail.com).
	u1, b1, err := provisionInteractiveOAuthUser(ctx, srv, &OAuthUserInfo{
		ID:            "sub-oauth-personal",
		Email:         "alice@gmail.com",
		EmailVerified: true,
		DisplayName:   "Alice Personal",
		Provider:      "google",
	})
	require.NoError(t, err)
	require.NotNil(t, b1)
	assert.True(t, b1.IsPrimary)
	assert.Equal(t, "alice@gmail.com", b1.Email)

	// Link a second Google Workspace identity to the same profile.
	b2ID := uuid.NewString()
	require.NoError(t, st.CreateExternalIdentity(ctx, &store.ExternalIdentityBinding{
		ID:            b2ID,
		Provider:      "google",
		Issuer:        googleCanonicalIssuer,
		Subject:       "sub-oauth-work",
		UserID:        u1.ID,
		Email:         "alice@corp.example",
		EmailVerified: true,
		HostedDomain:  "corp.example",
		IsPrimary:     false,
	}))

	// Signing in via Google OAuth with the second identity resolves to the
	// exact same user_id and returns the second binding.
	u2, b2, err := provisionInteractiveOAuthUser(ctx, srv, &OAuthUserInfo{
		ID:            "sub-oauth-work",
		Email:         "alice@corp.example",
		EmailVerified: true,
		HostedDomain:  "corp.example",
		DisplayName:   "Alice Work",
		Provider:      "google",
	})
	require.NoError(t, err)
	assert.Equal(t, u1.ID, u2.ID)
	require.NotNil(t, b2)
	assert.Equal(t, b2ID, b2.ID)
	assert.Equal(t, "alice@corp.example", b2.Email)
	assert.Equal(t, "corp.example", b2.HostedDomain)

	// Interactive Google OAuth refuses *.gserviceaccount.com unconditionally.
	_, _, err = provisionInteractiveOAuthUser(ctx, srv, &OAuthUserInfo{
		ID:            "sub-oauth-sa",
		Email:         "bot@proj.iam.gserviceaccount.com",
		EmailVerified: true,
		Provider:      "google",
	})
	assert.ErrorIs(t, err, ErrAccessDenied)
}

func TestMultiIdentityP1_V2_1_ViewAsMemberPreservesLoginIdentity(t *testing.T) {
	ctx := context.Background()
	srv, st := testServer(t)

	admin := &store.User{
		ID:          uuid.NewString(),
		Email:       "admin@corp.example",
		DisplayName: "Admin",
		Role:        store.UserRoleAdmin,
		Status:      store.UserStatusActive,
	}
	require.NoError(t, st.CreateUser(ctx, admin))
	bindingID := uuid.NewString()
	require.NoError(t, st.CreateExternalIdentity(ctx, &store.ExternalIdentityBinding{
		ID:            bindingID,
		Provider:      "google",
		Issuer:        googleCanonicalIssuer,
		Subject:       "sub-vam-admin",
		UserID:        admin.ID,
		Email:         "admin@corp.example",
		EmailVerified: true,
		HostedDomain:  "corp.example",
		IsPrimary:     true,
	}))

	setServerExperimentDefault(t, srv, experiments.ViewAsMember, true)
	ws := NewWebServer(WebServerConfig{
		SessionSecret: "test-secret-key-32-bytes-minimum!",
	})
	ws.store = st
	ws.userTokenSvc = srv.userTokenService
	ws.SetViewAsMemberHub(srv)

	origAuthTime := time.Now().UTC().Add(-3 * time.Minute).Unix()
	seedReq := httptest.NewRequest(http.MethodGet, "/", nil)
	seedRec := httptest.NewRecorder()
	sess, err := ws.sessionStore.Get(seedReq, webSessionName)
	require.NoError(t, err)
	sess.Values[sessKeyUserID] = admin.ID
	sess.Values[sessKeyUserEmail] = admin.Email
	sess.Values[sessKeyUserName] = admin.DisplayName
	sess.Values[sessKeyUserRole] = admin.Role
	sess.Values[sessKeySessionGeneration] = admin.SessionGeneration
	sess.Values[sessKeyLoginIdentityID] = bindingID
	sess.Values[sessKeyLoginEmail] = "admin@corp.example"
	sess.Values[sessKeyLoginHD] = "corp.example"
	sess.Values[sessKeyAuthTime] = origAuthTime
	require.NoError(t, sess.Save(seedReq, seedRec))

	cookies := seedRec.Result().Cookies()
	require.NotEmpty(t, cookies)

	req := httptest.NewRequest(http.MethodPost, "/auth/view-as-member", bytes.NewReader([]byte(`{"enabled":true}`)))
	req.Header.Set("Content-Type", "application/json")
	for _, c := range cookies {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	ws.handleViewAsMember(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)

	// Read back updated session cookie and verify the re-minted Hub JWT keeps lid/lemail/lhd/auth_time.
	checkReq := httptest.NewRequest(http.MethodGet, "/", nil)
	for _, c := range rec.Result().Cookies() {
		checkReq.AddCookie(c)
	}
	updatedSess, err := ws.sessionStore.Get(checkReq, webSessionName)
	require.NoError(t, err)
	tok, _ := updatedSess.Values[sessKeyHubAccessToken].(string)
	require.NotEmpty(t, tok)
	claims, err := srv.userTokenService.ValidateUserToken(tok)
	require.NoError(t, err)
	assert.True(t, claims.ViewAsMember)
	assert.Equal(t, bindingID, claims.LoginIdentityID)
	assert.Equal(t, "admin@corp.example", claims.LoginEmail)
	assert.Equal(t, "corp.example", claims.LoginHostedDomain)
	assert.Equal(t, origAuthTime, claims.AuthTime)
}

func TestMultiIdentityP1_R2_ExperimentGatingAndBindingConflict(t *testing.T) {
	ctx := context.Background()
	srv, st := testServer(t)

	// Existing user with an existing Google binding for sub-original.
	u := &store.User{
		ID:          uuid.NewString(),
		Email:       "conflict-user@gmail.com",
		DisplayName: "Conflict User",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
	}
	require.NoError(t, st.CreateUser(ctx, u))
	require.NoError(t, st.CreateExternalIdentity(ctx, &store.ExternalIdentityBinding{
		ID:            uuid.NewString(),
		Provider:      "google",
		Issuer:        googleCanonicalIssuer,
		Subject:       "sub-original",
		UserID:        u.ID,
		Email:         "conflict-user@gmail.com",
		EmailVerified: true,
		IsPrimary:     true,
	}))

	differentSubInfo := &OAuthUserInfo{
		ID:            "sub-different",
		Email:         "conflict-user@gmail.com",
		EmailVerified: true,
		DisplayName:   "Conflict User",
		Provider:      "google",
	}

	// Flag OFF (default): legacy email-based path preserves existing behavior
	// and succeeds without creating a conflicting binding.
	gotOff, bindingOff, err := provisionInteractiveOAuthUser(ctx, srv, differentSubInfo)
	require.NoError(t, err)
	assert.Equal(t, u.ID, gotOff.ID)
	assert.Nil(t, bindingOff)

	// Flag ON: subject-first resolver detects conflicting Google sub for this
	// user and returns errBindingConflict, mapped to HTTP 403 (never 500).
	setServerExperimentDefault(t, srv, experiments.HubMultiIdentity, true)
	_, _, err = provisionInteractiveOAuthUser(ctx, srv, differentSubInfo)
	require.ErrorIs(t, err, errBindingConflict)

	rec := httptest.NewRecorder()
	handled := writeInteractiveOAuthProvisionError(rec, err)
	assert.True(t, handled)
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Contains(t, rec.Body.String(), "identity_binding_conflict")
}

func TestMultiIdentityP1_SECM1_ProxyHeaderLoginRefusesMergedUser(t *testing.T) {
	ctx := context.Background()
	_, st := testServer(t)

	merged := &store.User{
		ID:          uuid.NewString(),
		Email:       "proxy-merged@example.com",
		DisplayName: "Proxy Merged",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
	}
	require.NoError(t, st.CreateUser(ctx, merged))
	require.NoError(t, st.MarkUserMerged(ctx, merged.ID))

	ws := newTestWebServer(t, WebServerConfig{
		AuthMode: "proxy",
		ProxyAuthenticator: &mockProxyAuthenticator{user: &ProxyUserInfo{
			Subject:     "sub-proxy-merged",
			Email:       "proxy-merged@example.com",
			DisplayName: "Proxy Merged",
			Domain:      "example.com",
		}},
	})
	ws.SetStore(st)

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	ws.Handler().ServeHTTP(rec, req)
	assert.Equal(t, http.StatusForbidden, rec.Code)
}

type failingExtIDStoreWrapper struct {
	store.Store
	err error
}

func (f *failingExtIDStoreWrapper) GetExternalIdentitiesByUserID(context.Context, string) ([]*store.ExternalIdentityBinding, error) {
	return nil, f.err
}

func TestMultiIdentityP1_SECL1_ReconcileSuppressesDemotionOnExtIDError(t *testing.T) {
	ctx := context.Background()
	_, st := testServer(t)

	admin := &store.User{
		ID:          uuid.NewString(),
		Email:       "personal-admin@gmail.com",
		DisplayName: "Personal Admin",
		Role:        store.UserRoleAdmin,
		Status:      store.UserStatusActive,
	}
	require.NoError(t, st.CreateUser(ctx, admin))

	wrapped := &failingExtIDStoreWrapper{
		Store: st,
		err:   assert.AnError,
	}
	demotionSafe, err := ReconcileSuperAdminBindings(ctx, wrapped, []string{"corp-admin@corp.example"}, store.UserRoleMember)
	require.NoError(t, err)
	assert.False(t, demotionSafe, "transient external_identities lookup error must suppress batch demotions")

	got, err := st.GetUser(ctx, admin.ID)
	require.NoError(t, err)
	assert.Equal(t, store.UserRoleAdmin, got.Role, "admin must not be demoted when external_identities lookup fails")
}
