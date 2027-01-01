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
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type iapSATestLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *iapSATestLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *iapSATestLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestIAPServiceAccount_AdminEmailsExcludedAndSupportedPromotion verifies the
// end-to-end IAP authentication and provisioning path for Google service
// accounts and human principals against server.hub.admin_emails:
//   - GCP service accounts (*.gserviceaccount.com) are intentionally excluded
//     from admin_emails auto-promotion (provisioned as member, admin endpoints
//     return 403), whether listed in admin_emails or not.
//   - Human principals matching admin_emails (case-insensitively) are
//     provisioned as admin (admin endpoints return 200); non-matching human
//     principals stay member (403).
//   - Promoting an active service-account user through PATCH /api/v1/users/{id}
//     creates a protected admin-api binding that grants admin access and
//     survives subsequent IAP requests and startup reconciliation.
//   - Startup reconciliation logs a warning when admin_emails contains a
//     service account and does not promote an unpromoted service account.
func TestIAPServiceAccount_AdminEmailsExcludedAndSupportedPromotion(t *testing.T) {
	const (
		testAudience = "/projects/000000000/locations/us-central1/services/example-iap"
		listedSA     = "sa@example.iam.gserviceaccount.com"
		unlistedSA   = "other-sa@example.iam.gserviceaccount.com"
		listedHuman  = "admin@example.com"
		memberHuman  = "member@example.com"
	)

	srv, st := testServer(t)
	ops := NewOperationalSettings(st, emptyKoanf(), emptyKoanf())
	_, err := ops.Refresh(context.Background())
	require.NoError(t, err)
	srv.SetOperationalSettings(ops)
	srv.config.AdminEmails = []string{listedSA, listedHuman}
	srv.config.DefaultUserRole = store.UserRoleMember
	srv.config.AuthMode = "proxy"

	kp := newTestKeyPair(t, "iap-sa-test-kid")
	jwks := startJWKSServer(t, kp.jwksJSON(t))
	srv.authConfig.ProxyAuthenticator = &IAPAuthenticator{
		Audience: testAudience,
		JWKSURL:  jwks.URL,
	}
	srv.authConfig.ProxyUserProvisioner = MakeProxyUserProvisioner(srv)

	doIAPRequest := func(t *testing.T, sub, rawEmail string) *httptest.ResponseRecorder {
		t.Helper()
		now := time.Now()
		token := kp.signJWT(t, makeTestClaims(
			"accounts.google.com:"+sub,
			"accounts.google.com:"+rawEmail,
			DefaultIAPIssuer,
			testAudience,
			now.Add(-time.Minute),
			now.Add(5*time.Minute),
		))
		req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/experiments", nil)
		req.Header.Set(IAPAssertionHeader, token)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}

	ctx := context.Background()

	t.Run("IAP service account listed in admin_emails is provisioned as member and gets 403 on admin endpoint", func(t *testing.T) {
		rec := doIAPRequest(t, "sub-listed-sa", "SA@Example.IAM.GServiceAccount.com")
		assert.Equal(t, http.StatusForbidden, rec.Code, "body=%s", rec.Body.String())

		u, err := st.GetUserByEmail(ctx, listedSA)
		require.NoError(t, err)
		assert.Equal(t, store.UserRoleMember, u.Role)
	})

	t.Run("IAP service account not in admin_emails is provisioned as member and gets 403 on admin endpoint", func(t *testing.T) {
		rec := doIAPRequest(t, "sub-unlisted-sa", unlistedSA)
		assert.Equal(t, http.StatusForbidden, rec.Code, "body=%s", rec.Body.String())

		u, err := st.GetUserByEmail(ctx, unlistedSA)
		require.NoError(t, err)
		assert.Equal(t, store.UserRoleMember, u.Role)
	})

	t.Run("IAP human listed in admin_emails is provisioned as admin and gets 200 on admin endpoint", func(t *testing.T) {
		rec := doIAPRequest(t, "sub-listed-human", "Admin@Example.COM")
		assert.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())

		u, err := st.GetUserByEmail(ctx, listedHuman)
		require.NoError(t, err)
		assert.Equal(t, store.UserRoleAdmin, u.Role)
	})

	t.Run("IAP human not in admin_emails is provisioned as member and gets 403 on admin endpoint", func(t *testing.T) {
		rec := doIAPRequest(t, "sub-member-human", memberHuman)
		assert.Equal(t, http.StatusForbidden, rec.Code, "body=%s", rec.Body.String())

		u, err := st.GetUserByEmail(ctx, memberHuman)
		require.NoError(t, err)
		assert.Equal(t, store.UserRoleMember, u.Role)
	})

	t.Run("supported promotion path grants admin to active SA and survives reconciliation and next IAP request", func(t *testing.T) {
		adminUser, err := st.GetUserByEmail(ctx, listedHuman)
		require.NoError(t, err)
		saUser, err := st.GetUserByEmail(ctx, listedSA)
		require.NoError(t, err)

		promoteRec := doRequestAsUser(t, srv, adminUser, http.MethodPatch, "/api/v1/users/"+saUser.ID, map[string]any{
			"role": store.UserRoleAdmin,
		})
		require.Equal(t, http.StatusOK, promoteRec.Code, "body=%s", promoteRec.Body.String())

		// Clear proxy cache so the next IAP request re-evaluates role against the store.
		srv.ensureProxyUserCache().Clear()

		rec := doIAPRequest(t, "sub-listed-sa", listedSA)
		assert.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())

		// Startup reconciliation keeps the promoted SA admin (protected admin-api
		// binding), leaves the unpromoted SA as member, and logs a warning for the
		// ignored service account entry in admin_emails.
		var logBuf iapSATestLogBuffer
		origSlog := slog.Default()
		origLogWriter := log.Default().Writer()
		origLogFlags := log.Default().Flags()
		slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn})))
		defer func() {
			slog.SetDefault(origSlog)
			log.Default().SetOutput(origLogWriter)
			log.Default().SetFlags(origLogFlags)
		}()

		demotionSafe, err := ReconcileSuperAdminBindings(ctx, st, []string{listedSA, unlistedSA, listedHuman}, store.UserRoleMember)
		require.NoError(t, err)
		assert.True(t, demotionSafe)
		assert.Contains(t, logBuf.String(), "admin_emails contains Google service account entries that are ignored for admin promotion")
		assert.Contains(t, logBuf.String(), "ignored_service_account_count=2")
		assert.NotContains(t, logBuf.String(), listedSA, "warning must not log specific email addresses")

		promotedSA, err := st.GetUserByEmail(ctx, listedSA)
		require.NoError(t, err)
		assert.Equal(t, store.UserRoleAdmin, promotedSA.Role)

		stillMemberSA, err := st.GetUserByEmail(ctx, unlistedSA)
		require.NoError(t, err)
		assert.Equal(t, store.UserRoleMember, stillMemberSA.Role)

		srv.ensureProxyUserCache().Clear()
		recAfterReconcile := doIAPRequest(t, "sub-listed-sa", listedSA)
		assert.Equal(t, http.StatusOK, recAfterReconcile.Code, "body=%s", recAfterReconcile.Body.String())
	})
}

func TestReconcileSuperAdminBindings_ServiceAccountDomainVariants(t *testing.T) {
	_, st := testServer(t)
	ctx := context.Background()

	const (
		cloudbuildSA   = "123456@cloudbuild.gserviceaccount.com"
		trailingDotSA  = "sa@example.iam.gserviceaccount.com."
		mixedCaseSA    = "SA@CloudServices.GServiceAccount.COM."
		lookalikeHuman = "admin@notgserviceaccount.com"
	)

	uCB := &store.User{ID: api.NewUUID(), Email: cloudbuildSA, DisplayName: "CloudBuild SA", Role: store.UserRoleMember, Status: store.UserStatusActive}
	uDot := &store.User{ID: api.NewUUID(), Email: trailingDotSA, DisplayName: "TrailingDot SA", Role: store.UserRoleMember, Status: store.UserStatusActive}
	uBound := &store.User{ID: api.NewUUID(), Email: "member@example.org", DisplayName: "Bound SA", Role: store.UserRoleMember, Status: store.UserStatusActive}
	uHuman := &store.User{ID: api.NewUUID(), Email: lookalikeHuman, DisplayName: "Lookalike Human", Role: store.UserRoleMember, Status: store.UserStatusActive}
	users := []*store.User{uCB, uDot, uBound, uHuman}
	for _, u := range users {
		require.NoError(t, st.CreateUser(ctx, u))
	}
	require.NoError(t, st.CreateExternalIdentity(ctx, &store.ExternalIdentityBinding{
		ID:            api.NewUUID(),
		UserID:        uBound.ID,
		Provider:      "google",
		Issuer:        "https://accounts.google.com",
		Subject:       "sub-sa-variant",
		Email:         mixedCaseSA,
		EmailVerified: true,
	}))

	adminEmails := []string{cloudbuildSA, trailingDotSA, mixedCaseSA, lookalikeHuman}
	adminSet := map[string]bool{
		cloudbuildSA:                            true,
		trailingDotSA:                           true,
		"sa@cloudservices.gserviceaccount.com.": true,
		lookalikeHuman:                          true,
	}

	for _, u := range users[:3] {
		matched, err := userMatchesAdminSet(ctx, st, u, adminSet)
		require.NoError(t, err)
		assert.False(t, matched, "service account variant %s (%s) must not match adminSet", u.ID, u.Email)
	}
	matchedHuman, err := userMatchesAdminSet(ctx, st, users[3], adminSet)
	require.NoError(t, err)
	assert.True(t, matchedHuman, "human lookalike domain %s must match adminSet", lookalikeHuman)

	var logBuf iapSATestLogBuffer
	origSlog := slog.Default()
	origLogWriter := log.Default().Writer()
	origLogFlags := log.Default().Flags()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	defer func() {
		slog.SetDefault(origSlog)
		log.Default().SetOutput(origLogWriter)
		log.Default().SetFlags(origLogFlags)
	}()

	demotionSafe, err := ReconcileSuperAdminBindings(ctx, st, adminEmails, store.UserRoleMember)
	require.NoError(t, err)
	assert.True(t, demotionSafe)
	assert.Contains(t, logBuf.String(), "ignored_service_account_count=3")
	assert.NotContains(t, logBuf.String(), cloudbuildSA)
	assert.NotContains(t, logBuf.String(), trailingDotSA)

	for _, u := range users[:3] {
		got, err := st.GetUser(ctx, u.ID)
		require.NoError(t, err)
		assert.Equal(t, store.UserRoleMember, got.Role, "user %s must remain member", u.ID)
	}
	gotHuman, err := st.GetUser(ctx, uHuman.ID)
	require.NoError(t, err)
	assert.Equal(t, store.UserRoleAdmin, gotHuman.Role, "lookalike human must be promoted to admin")
}
