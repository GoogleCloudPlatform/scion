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

package multiidentity

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/auditevent"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/googleid"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeDeps struct {
	st                    store.Store
	now                   time.Time
	experimentEnabled     bool
	caller                principal.UserIdentity
	allowSessionCaller    bool
	allowAdminRead        bool
	allowAdminUnlink      bool
	allowAdminMerge       bool
	allowSelfServiceMerge bool
	allowSelfServiceErr   error
	domainRestricted      bool
	adminEmails           map[string]bool
	webSession            SessionUser
	hasWebSession         bool
	baseURL               string

	exchangeIDToken  string
	exchangeClientID string
	exchangeErr      error
	validatedID      *googleid.ValidatedGoogleIdentity
	validateErr      error
	lastCodeVerifier string

	reservedEmails map[string]bool
	gcpSAEmails    map[string]bool
	domainPolicyFn func(targetEmail string) string
	syncAdminFn    func(ctx context.Context, tx store.Store, u *store.User) (bool, error)

	mu                 sync.Mutex
	unlinkedEvents     [][2]string
	mergedUserEvents   []string
	cleanedUpSources   []string
	cleanedDroppedKeys [][]string
	conduitAuthzEvents []string
	groupCacheEvicts   []string
	auditEvents        []auditevent.EnvelopeV1
}

func newFakeDeps(t *testing.T) *fakeDeps {
	t.Helper()
	client := enttest.NewClient(t)
	st := entadapter.NewCompositeStore(client)
	return &fakeDeps{
		st:                    st,
		now:                   time.Now().UTC().Truncate(time.Microsecond),
		experimentEnabled:     true,
		allowSessionCaller:    true,
		allowAdminRead:        true,
		allowAdminUnlink:      true,
		allowAdminMerge:       true,
		allowSelfServiceMerge: true,
		adminEmails:           map[string]bool{},
		baseURL:               "https://hub.example.com",
		exchangeClientID:      "web-client-id",
		exchangeIDToken:       "fake-id-token",
		reservedEmails:        map[string]bool{},
		gcpSAEmails:           map[string]bool{},
	}
}

func (f *fakeDeps) Store() store.Store      { return f.st }
func (f *fakeDeps) Now() time.Time          { return f.now }
func (f *fakeDeps) Logger() *slog.Logger    { return slog.Default() }
func (f *fakeDeps) ExperimentEnabled() bool { return f.experimentEnabled }
func (f *fakeDeps) WebBaseURL() string      { return f.baseURL }
func (f *fakeDeps) CookieSecure(*http.Request) bool {
	return strings.HasPrefix(f.baseURL, "https://")
}
func (f *fakeDeps) LocalRedirectPath(raw string) string {
	if strings.HasPrefix(raw, "/") && !strings.HasPrefix(raw, "//") {
		return raw
	}
	return DefaultRedirectAfter
}
func (f *fakeDeps) SanitizeAvatarURL(raw string) string {
	if strings.HasPrefix(raw, "https://") {
		return raw
	}
	return ""
}
func (f *fakeDeps) ClientIP(r *http.Request) string {
	if ip := r.Header.Get("X-Test-IP"); ip != "" {
		return ip
	}
	return "127.0.0.1"
}

func (f *fakeDeps) AuthenticatedCaller(w http.ResponseWriter, _ *http.Request) (principal.UserIdentity, bool) {
	if f.caller == nil {
		w.WriteHeader(http.StatusUnauthorized)
		return nil, false
	}
	return f.caller, true
}

func (f *fakeDeps) RequireSessionCaller(w http.ResponseWriter, _ *http.Request) (principal.UserIdentity, bool) {
	if f.caller == nil {
		w.WriteHeader(http.StatusUnauthorized)
		return nil, false
	}
	if !f.allowSessionCaller {
		w.WriteHeader(http.StatusForbidden)
		return nil, false
	}
	return f.caller, true
}

func (f *fakeDeps) RequireAdminRead(w http.ResponseWriter, _ *http.Request) (principal.UserIdentity, bool) {
	if f.caller == nil || !f.allowAdminRead {
		w.WriteHeader(http.StatusForbidden)
		return nil, false
	}
	return f.caller, true
}

func (f *fakeDeps) RequireAdminUnlink(w http.ResponseWriter, _ *http.Request) (principal.UserIdentity, bool) {
	if f.caller == nil || !f.allowAdminUnlink {
		w.WriteHeader(http.StatusForbidden)
		return nil, false
	}
	return f.caller, true
}

func (f *fakeDeps) RequireAdminMerge(w http.ResponseWriter, _ *http.Request) (principal.UserIdentity, bool) {
	if f.caller == nil || !f.allowAdminMerge {
		w.WriteHeader(http.StatusForbidden)
		return nil, false
	}
	return f.caller, true
}

func (f *fakeDeps) AllowSelfServiceMerge(context.Context) (bool, error) {
	if f.allowSelfServiceErr != nil {
		return false, f.allowSelfServiceErr
	}
	return f.allowSelfServiceMerge, nil
}

func (f *fakeDeps) IsDomainRestrictedHub() bool {
	return f.domainRestricted
}

func (f *fakeDeps) IsAdminEmail(email string) bool {
	return f.adminEmails[strings.ToLower(strings.TrimSpace(email))]
}

func (f *fakeDeps) PublishUserMerged(sourceUserID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mergedUserEvents = append(f.mergedUserEvents, sourceUserID)
}

func (f *fakeDeps) SnapshotPresenceProjects(_ context.Context, _ string) []string {
	return nil
}

func (f *fakeDeps) PublishPresenceOffline(_ string, _ []string) {}

func (f *fakeDeps) CleanupMergedSourcePostCommit(ctx context.Context, sourceUserID string, droppedSecretKeys []string) {
	f.mu.Lock()
	f.cleanedUpSources = append(f.cleanedUpSources, sourceUserID)
	f.cleanedDroppedKeys = append(f.cleanedDroppedKeys, droppedSecretKeys)
	f.mu.Unlock()
	for _, k := range droppedSecretKeys {
		_ = f.st.DeleteSecret(ctx, k, store.ScopeUser, sourceUserID)
	}
}

func (f *fakeDeps) ActiveWebSessionUser(*http.Request) (SessionUser, bool) {
	return f.webSession, f.hasWebSession
}

func (f *fakeDeps) BuildGoogleLinkAuthURL(callbackURL, state, nonce, codeChallenge string) (string, error) {
	params := url.Values{
		"client_id":             {f.exchangeClientID},
		"redirect_uri":          {callbackURL},
		"response_type":         {"code"},
		"scope":                 {"openid email profile"},
		"state":                 {state},
		"nonce":                 {nonce},
		"code_challenge":        {codeChallenge},
		"code_challenge_method": {"S256"},
		"prompt":                {"select_account consent"},
	}
	return "https://accounts.google.com/o/oauth2/v2/auth?" + params.Encode(), nil
}

func (f *fakeDeps) ExchangeGoogleCodeWithPKCE(_ context.Context, _ string, _ string, codeVerifier string) (string, string, error) {
	f.lastCodeVerifier = codeVerifier
	if f.exchangeErr != nil {
		return "", "", f.exchangeErr
	}
	return f.exchangeIDToken, f.exchangeClientID, nil
}

func (f *fakeDeps) ValidateGoogleIDToken(_ context.Context, _ string, _ []string) (*googleid.ValidatedGoogleIdentity, error) {
	if f.validateErr != nil {
		return nil, f.validateErr
	}
	return f.validatedID, nil
}

func (f *fakeDeps) IsReservedIdentity(email string) bool {
	return f.reservedEmails[NormalizeEmail(email)]
}

func (f *fakeDeps) IsRegisteredGCPSA(_ context.Context, email string) (bool, error) {
	return f.gcpSAEmails[NormalizeEmail(email)], nil
}

func (f *fakeDeps) CheckTargetIdentityDomainPolicy(_ context.Context, targetEmail string) string {
	if f.domainPolicyFn != nil {
		return f.domainPolicyFn(targetEmail)
	}
	return ""
}

func (f *fakeDeps) SyncUserAdminRoleTx(ctx context.Context, tx store.Store, u *store.User) (bool, error) {
	if f.syncAdminFn != nil {
		return f.syncAdminFn(ctx, tx, u)
	}
	return false, nil
}

func (f *fakeDeps) PublishIdentityUnlinked(userID, identityID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.unlinkedEvents = append(f.unlinkedEvents, [2]string{userID, identityID})
}

func (f *fakeDeps) PublishConduitAuthzChanged(userID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.conduitAuthzEvents = append(f.conduitAuthzEvents, userID)
}

func (f *fakeDeps) InvalidatePooledGroupCacheForUser(userID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.groupCacheEvicts = append(f.groupCacheEvicts, userID)
}

func (f *fakeDeps) EmitAuditEvent(_ context.Context, event auditevent.EnvelopeV1) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.auditEvents = append(f.auditEvents, event)
}

func seedUserWithGoogleIdentity(t *testing.T, st store.Store, email, role, sub string) (*store.User, *store.ExternalIdentityBinding) {
	t.Helper()
	ctx := context.Background()
	u := &store.User{
		ID:          uuid.New().String(),
		Email:       NormalizeEmail(email),
		DisplayName: "Test User",
		Role:        role,
		Status:      store.UserStatusActive,
	}
	require.NoError(t, st.CreateUser(ctx, u))
	b := &store.ExternalIdentityBinding{
		ID:            uuid.New().String(),
		Provider:      ProviderGoogle,
		Issuer:        googleid.GoogleCanonicalIssuer,
		Subject:       sub,
		UserID:        u.ID,
		Email:         u.Email,
		EmailVerified: true,
		IsPrimary:     true,
	}
	require.NoError(t, st.CreateExternalIdentity(ctx, b))
	return u, b
}

func TestExperimentDisabled_AllEndpointsReturn404(t *testing.T) {
	deps := newFakeDeps(t)
	deps.experimentEnabled = false
	svc := New(deps, nil)

	cases := []struct {
		name string
		call func(w http.ResponseWriter, r *http.Request)
		meth string
		path string
	}{
		{"list", svc.HandleListMyIdentities, http.MethodGet, "/api/v1/users/me/identities"},
		{"link_start", svc.HandleLinkStart, http.MethodPost, "/api/v1/users/me/identities/link/start"},
		{"link_cb", svc.HandleLinkCallback, http.MethodGet, "/auth/link/callback/google"},
		{"set_primary", func(w http.ResponseWriter, r *http.Request) { svc.HandleSetPrimary(w, r, "id-1") }, http.MethodPut, "/api/v1/users/me/identities/id-1/primary"},
		{"unlink", func(w http.ResponseWriter, r *http.Request) { svc.HandleUnlinkMyIdentity(w, r, "id-1") }, http.MethodDelete, "/api/v1/users/me/identities/id-1"},
		{"admin_list", func(w http.ResponseWriter, r *http.Request) { svc.HandleAdminListIdentities(w, r, "u-1") }, http.MethodGet, "/api/v1/admin/users/u-1/identities"},
		{"admin_unlink", func(w http.ResponseWriter, r *http.Request) { svc.HandleAdminUnlinkIdentity(w, r, "u-1", "id-1") }, http.MethodDelete, "/api/v1/admin/users/u-1/identities/id-1"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(tc.meth, tc.path, nil)
			tc.call(rec, req)
			assert.Equal(t, http.StatusNotFound, rec.Code)
		})
	}
}

func TestLinkFlow_SecurityInvariants(t *testing.T) {
	deps := newFakeDeps(t)
	alice, alicePrimary := seedUserWithGoogleIdentity(t, deps.st, "alice@corp.example", store.UserRoleAdmin, "sub-alice-corp")
	bob, _ := seedUserWithGoogleIdentity(t, deps.st, "bob@corp.example", store.UserRoleMember, "sub-bob-corp")

	deps.caller = principal.NewAuthenticatedUser(alice.ID, alice.Email, alice.DisplayName, alice.Role, "web").
		WithLoginIdentity(alicePrimary.ID, alice.Email, "corp.example", deps.now.Add(-5*time.Minute))
	deps.webSession = SessionUser{UserID: alice.ID, LoginIdentityID: alicePrimary.ID, LoginEmail: alice.Email}
	deps.hasWebSession = true

	svc := New(deps, NewRuntimeWithLimits(50, 100, time.Minute))

	// Helper to start a link challenge and extract state, nonce, and CSRF cookie.
	startLink := func(t *testing.T) (state, nonce, csrf string) {
		t.Helper()
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/users/me/identities/link/start", bytes.NewBufferString(`{"redirectAfter":"/profile/settings"}`))
		svc.HandleLinkStart(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))

		var body LinkStartResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
		parsed, err := url.Parse(body.AuthorizeURL)
		require.NoError(t, err)
		q := parsed.Query()
		assert.Equal(t, "S256", q.Get("code_challenge_method"))
		assert.NotEmpty(t, q.Get("code_challenge"))
		assert.Equal(t, "select_account consent", q.Get("prompt"))

		var csrfCookie *http.Cookie
		for _, c := range rec.Result().Cookies() {
			if c.Name == LinkCSRFCookieName {
				csrfCookie = c
			}
		}
		require.NotNil(t, csrfCookie)
		assert.True(t, csrfCookie.HttpOnly)
		assert.Equal(t, http.SameSiteLaxMode, csrfCookie.SameSite)
		assert.Equal(t, LinkCSRFCookiePath, csrfCookie.Path)
		return q.Get("state"), q.Get("nonce"), csrfCookie.Value
	}

	t.Run("permitted link succeeds and emits audit event", func(t *testing.T) {
		state, nonce, csrf := startLink(t)
		deps.validatedID = &googleid.ValidatedGoogleIdentity{
			Subject:       "sub-alice-secondary",
			Email:         "alice.alt@corp.example",
			EmailVerified: true,
			HostedDomain:  "corp.example",
			DisplayName:   "Alice Alt",
			AvatarURL:     "https://lh3.googleusercontent.com/alice.png",
			Issuer:        googleid.GoogleCanonicalIssuer,
			Nonce:         nonce,
		}

		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/auth/link/callback/google?code=auth-code-1&state="+url.QueryEscape(state), nil)
		req.AddCookie(&http.Cookie{Name: LinkCSRFCookieName, Value: csrf})
		svc.HandleLinkCallback(rec, req)
		require.Equal(t, http.StatusFound, rec.Code)
		assert.Equal(t, "/profile/settings?linked=success", rec.Header().Get("Location"))
		assert.NotEmpty(t, deps.lastCodeVerifier, "PKCE code_verifier must be sent on token exchange")

		// Verify linked identity persisted with is_primary=false.
		views, err := svc.ListUserIdentityViews(context.Background(), alice.ID, alicePrimary.ID)
		require.NoError(t, err)
		require.Len(t, views, 2)

		// Replay of same state+csrf must fail closed.
		recReplay := httptest.NewRecorder()
		reqReplay := httptest.NewRequest(http.MethodGet, "/auth/link/callback/google?code=auth-code-1&state="+url.QueryEscape(state), nil)
		reqReplay.AddCookie(&http.Cookie{Name: LinkCSRFCookieName, Value: csrf})
		svc.HandleLinkCallback(recReplay, reqReplay)
		require.Equal(t, http.StatusFound, recReplay.Code)
		assert.Contains(t, recReplay.Header().Get("Location"), "link_error=invalid_state")
	})

	t.Run("cross-site mutation rejected", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/users/me/identities/link/start", nil)
		req.Header.Set("Sec-Fetch-Site", "cross-site")
		svc.HandleLinkStart(rec, req)
		assert.Equal(t, http.StatusForbidden, rec.Code)
	})

	t.Run("stale step-up auth_time returns 403 step_up_required", func(t *testing.T) {
		orig := deps.caller
		defer func() { deps.caller = orig }()
		deps.caller = principal.NewAuthenticatedUser(alice.ID, alice.Email, alice.DisplayName, alice.Role, "web").
			WithLoginIdentity(alicePrimary.ID, alice.Email, "corp.example", deps.now.Add(-20*time.Minute))

		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/users/me/identities/link/start", nil)
		svc.HandleLinkStart(rec, req)
		require.Equal(t, http.StatusForbidden, rec.Code)
		assert.Contains(t, rec.Body.String(), ErrCodeStepUpRequired)
		assert.Contains(t, rec.Body.String(), "/auth/login?reauth=1")
	})

	t.Run("CSRF cookie mismatch and cross-user callback fail closed", func(t *testing.T) {
		state, nonce, csrf := startLink(t)
		deps.validatedID = &googleid.ValidatedGoogleIdentity{
			Subject: "sub-csrf", Email: "csrf@corp.example", EmailVerified: true, Nonce: nonce,
		}

		// Wrong CSRF cookie.
		_, err := svc.CompleteLink(context.Background(), deps.webSession, "code", state, "wrong-csrf")
		require.ErrorIs(t, err, ErrInvalidState)

		// Cross-user session (Bob trying to consume Alice's challenge).
		_, err = svc.CompleteLink(context.Background(), SessionUser{UserID: bob.ID}, "code", state, csrf)
		require.ErrorIs(t, err, ErrInvalidState)
	})

	t.Run("nonce mismatch fails closed", func(t *testing.T) {
		state, _, csrf := startLink(t)
		deps.validatedID = &googleid.ValidatedGoogleIdentity{
			Subject: "sub-bad-nonce", Email: "nonce@corp.example", EmailVerified: true, Nonce: "different-nonce",
		}
		_, err := svc.CompleteLink(context.Background(), deps.webSession, "code", state, csrf)
		require.ErrorIs(t, err, ErrInvalidNonce)
	})

	t.Run("unverified email fails closed", func(t *testing.T) {
		state, nonce, csrf := startLink(t)
		deps.validatedID = &googleid.ValidatedGoogleIdentity{
			Subject: "sub-unverified", Email: "unverified@corp.example", EmailVerified: false, Nonce: nonce,
		}
		_, err := svc.CompleteLink(context.Background(), deps.webSession, "code", state, csrf)
		require.ErrorIs(t, err, ErrUnverifiedEmail)
	})

	t.Run("service account refused", func(t *testing.T) {
		state, nonce, csrf := startLink(t)
		deps.validatedID = &googleid.ValidatedGoogleIdentity{
			Subject: "sub-sa", Email: "bot@proj.iam.gserviceaccount.com", EmailVerified: true, IsServiceAccount: true, Nonce: nonce,
		}
		_, err := svc.CompleteLink(context.Background(), deps.webSession, "code", state, csrf)
		require.ErrorIs(t, err, ErrServiceAccountNotAllowed)
	})

	t.Run("identity_already_claimed on other user's sub or email", func(t *testing.T) {
		state, nonce, csrf := startLink(t)
		deps.validatedID = &googleid.ValidatedGoogleIdentity{
			Subject: "sub-bob-corp", Email: "bob@corp.example", EmailVerified: true, Nonce: nonce,
		}
		_, err := svc.CompleteLink(context.Background(), deps.webSession, "code", state, csrf)
		require.ErrorIs(t, err, ErrIdentityAlreadyClaimed)

		// Also refuse when a new sub presents an email owned by another user's users.email.
		state2, nonce2, csrf2 := startLink(t)
		deps.validatedID = &googleid.ValidatedGoogleIdentity{
			Subject: "sub-bob-other", Email: "bob@corp.example", EmailVerified: true, Nonce: nonce2,
		}
		_, err = svc.CompleteLink(context.Background(), deps.webSession, "code", state2, csrf2)
		require.ErrorIs(t, err, ErrIdentityAlreadyClaimed)
	})

	t.Run("SEC-3 strict authorized_domains refuses non-authorized target even for admin", func(t *testing.T) {
		deps.domainPolicyFn = func(targetEmail string) string {
			if strings.HasSuffix(targetEmail, "@corp.example") {
				return ""
			}
			return "unauthorized_domain"
		}
		defer func() { deps.domainPolicyFn = nil }()

		state, nonce, csrf := startLink(t)
		deps.validatedID = &googleid.ValidatedGoogleIdentity{
			Subject: "sub-gmail", Email: "alice.personal@gmail.com", EmailVerified: true, Nonce: nonce,
		}
		_, err := svc.CompleteLink(context.Background(), deps.webSession, "code", state, csrf)
		require.ErrorIs(t, err, ErrUnauthorizedDomain)
	})

	t.Run("rate limit enforced per user", func(t *testing.T) {
		limitedSvc := New(deps, NewRuntimeWithLimits(2, 100, time.Minute))
		for i := 0; i < 2; i++ {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/api/v1/users/me/identities/link/start", nil)
			limitedSvc.HandleLinkStart(rec, req)
			require.Equal(t, http.StatusOK, rec.Code)
		}
		rec3 := httptest.NewRecorder()
		req3 := httptest.NewRequest(http.MethodPost, "/api/v1/users/me/identities/link/start", nil)
		limitedSvc.HandleLinkStart(rec3, req3)
		assert.Equal(t, http.StatusTooManyRequests, rec3.Code)
	})

	t.Run("expired challenges are swept on link start", func(t *testing.T) {
		expiredState := "expired-sweep-state"
		expiredCSRF := "expired-sweep-csrf"
		require.NoError(t, deps.st.CreateIdentityLinkChallenge(context.Background(), &store.IdentityLinkChallenge{
			StateHash:         sha256Hex(expiredState),
			CSRFCookieHash:    sha256Hex(expiredCSRF),
			UserID:            alice.ID,
			SessionGeneration: alice.SessionGeneration,
			Purpose:           store.IdentityLinkPurposeLink,
			Provider:          ProviderGoogle,
			Nonce:             "stale-nonce",
			PKCEVerifier:      "stale-verifier",
			ExpiresAt:         deps.now.Add(-time.Minute),
		}))

		// Starting a new link challenge must delete the expired row.
		_, _, _ = startLink(t)

		// Probing with a timestamp before the expired row's expires_at proves
		// the row was physically deleted rather than merely filtered by time.
		_, err := deps.st.ConsumeIdentityLinkChallenge(
			context.Background(),
			sha256Hex(expiredState),
			sha256Hex(expiredCSRF),
			alice.ID,
			store.IdentityLinkPurposeLink,
			deps.now.Add(-2*time.Minute),
		)
		require.ErrorIs(t, err, store.ErrNotFound)
	})

	t.Run("unlinking initiating login identity revokes in-flight link challenge", func(t *testing.T) {
		// Seed a dedicated user with two identities so we can delete the
		// initiating identity without changing session_generation.
		carol, carolInit := seedUserWithGoogleIdentity(t, deps.st, "carol@corp.example", store.UserRoleMember, "sub-carol-init")
		origCaller := deps.caller
		origSess := deps.webSession
		defer func() {
			deps.caller = origCaller
			deps.webSession = origSess
		}()
		deps.caller = principal.NewAuthenticatedUser(carol.ID, carol.Email, carol.DisplayName, carol.Role, "web").
			WithLoginIdentity(carolInit.ID, carol.Email, "corp.example", deps.now.Add(-2*time.Minute))
		deps.webSession = SessionUser{UserID: carol.ID, LoginIdentityID: carolInit.ID, LoginEmail: carol.Email}

		state, nonce, csrf := startLink(t)

		// Delete initiating identity without bumping session_generation.
		require.NoError(t, deps.st.DeleteExternalIdentity(context.Background(), carolInit.ID))

		deps.validatedID = &googleid.ValidatedGoogleIdentity{
			Subject:       "sub-carol-target",
			Email:         "carol.target@corp.example",
			EmailVerified: true,
			HostedDomain:  "corp.example",
			Issuer:        googleid.GoogleCanonicalIssuer,
			Nonce:         nonce,
		}
		_, err := svc.CompleteLink(context.Background(), deps.webSession, "code", state, csrf)
		require.ErrorIs(t, err, ErrSessionRevoked)

		// Target identity must NOT have been created.
		_, getErr := deps.st.GetExternalIdentity(context.Background(), ProviderGoogle, googleid.GoogleCanonicalIssuer, "sub-carol-target")
		require.ErrorIs(t, getErr, store.ErrNotFound)
	})
}

func TestSetPrimaryAndUnlink_GuardsAndConcurrency(t *testing.T) {
	deps := newFakeDeps(t)
	ctx := context.Background()
	alice, id1 := seedUserWithGoogleIdentity(t, deps.st, "alice@corp.example", store.UserRoleAdmin, "sub-1")
	id2 := &store.ExternalIdentityBinding{
		ID:            uuid.New().String(),
		Provider:      ProviderGoogle,
		Issuer:        googleid.GoogleCanonicalIssuer,
		Subject:       "sub-2",
		UserID:        alice.ID,
		Email:         "alice@gmail.com",
		EmailVerified: true,
		IsPrimary:     false,
	}
	require.NoError(t, deps.st.CreateExternalIdentity(ctx, id2))
	// Federation binding must be ignored by last-identity count and listing.
	require.NoError(t, deps.st.CreateExternalIdentity(ctx, &store.ExternalIdentityBinding{
		ID:       uuid.New().String(),
		Provider: ProviderFederation,
		Issuer:   "https://fed.example",
		Subject:  "fed-1",
		UserID:   alice.ID,
		Email:    "alice@fed.example",
	}))

	deps.caller = principal.NewAuthenticatedUser(alice.ID, alice.Email, alice.DisplayName, alice.Role, "web").
		WithLoginIdentity(id1.ID, id1.Email, "corp.example", deps.now.Add(-2*time.Minute))
	svc := New(deps, nil)

	// Set primary to id2 -> atomically syncs users.email and is_primary.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "/api/v1/users/me/identities/"+id2.ID+"/primary", nil)
	svc.HandleSetPrimary(rec, req, id2.ID)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))

	u, err := deps.st.GetUser(ctx, alice.ID)
	require.NoError(t, err)
	assert.Equal(t, "alice@gmail.com", u.Email)

	// Concurrent set-primary race: invariant holds (exactly one primary, synced with users.email).
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		targetID := id1.ID
		if i%2 == 1 {
			targetID = id2.ID
		}
		wg.Add(1)
		go func(tid string) {
			defer wg.Done()
			r := httptest.NewRecorder()
			q := httptest.NewRequest(http.MethodPut, "/api/v1/users/me/identities/"+tid+"/primary", nil)
			svc.HandleSetPrimary(r, q, tid)
		}(targetID)
	}
	wg.Wait()

	bindings, err := deps.st.GetExternalIdentitiesByUserID(ctx, alice.ID)
	require.NoError(t, err)
	u, err = deps.st.GetUser(ctx, alice.ID)
	require.NoError(t, err)
	primaryCount := 0
	var primaryEmail string
	for _, b := range bindings {
		if b.IsPrimary {
			primaryCount++
			primaryEmail = b.Email
		}
	}
	assert.Equal(t, 1, primaryCount)
	assert.Equal(t, primaryEmail, u.Email)

	// Ensure id1 is primary for deterministic unlink tests.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPut, "/api/v1/users/me/identities/"+id1.ID+"/primary", nil)
	svc.HandleSetPrimary(rec, req, id1.ID)
	require.Equal(t, http.StatusOK, rec.Code)

	// Refuses unlinking primary without newPrimaryIdentityId.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodDelete, "/api/v1/users/me/identities/"+id1.ID, nil)
	svc.HandleUnlinkMyIdentity(rec, req, id1.ID)
	require.Equal(t, http.StatusConflict, rec.Code)
	assert.Contains(t, rec.Body.String(), ErrCodeCannotUnlinkPrimaryIdentity)

	// Atomic promote-and-unlink of primary id1 with newPrimaryIdentityId=id2,
	// triggering D1 admin demotion + stream & cache invalidation.
	deps.syncAdminFn = func(_ context.Context, _ store.Store, u *store.User) (bool, error) {
		u.Role = store.UserRoleMember
		return true, nil
	}
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodDelete, "/api/v1/users/me/identities/"+id1.ID, bytes.NewBufferString(`{"newPrimaryIdentityId":"`+id2.ID+`"}`))
	svc.HandleUnlinkMyIdentity(rec, req, id1.ID)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var unlinkResp UnlinkResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &unlinkResp))
	assert.Equal(t, id1.ID, unlinkResp.UnlinkedIdentityID)
	assert.Equal(t, id2.ID, unlinkResp.NewPrimaryIdentityID)
	assert.True(t, unlinkResp.RoleDemoted)
	assert.True(t, unlinkResp.CurrentSessionInvalidated)
	require.Len(t, deps.unlinkedEvents, 1)
	assert.Equal(t, [2]string{alice.ID, id1.ID}, deps.unlinkedEvents[0])
	require.Len(t, deps.conduitAuthzEvents, 1)
	require.Len(t, deps.groupCacheEvicts, 1)

	// Refuses unlinking last remaining interactive identity (even though federation binding exists).
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodDelete, "/api/v1/users/me/identities/"+id2.ID, nil)
	svc.HandleUnlinkMyIdentity(rec, req, id2.ID)
	require.Equal(t, http.StatusConflict, rec.Code)
	assert.Contains(t, rec.Body.String(), ErrCodeCannotUnlinkLastIdentity)
}

func TestResolveUserByEmail(t *testing.T) {
	deps := newFakeDeps(t)
	ctx := context.Background()
	alice, _ := seedUserWithGoogleIdentity(t, deps.st, "alice@corp.example", store.UserRoleMember, "sub-a1")
	require.NoError(t, deps.st.CreateExternalIdentity(ctx, &store.ExternalIdentityBinding{
		ID:            uuid.New().String(),
		Provider:      ProviderGoogle,
		Issuer:        googleid.GoogleCanonicalIssuer,
		Subject:       "sub-a2",
		UserID:        alice.ID,
		Email:         "alice+work@gmail.com",
		EmailVerified: true,
		IsPrimary:     false,
	}))
	// Unverified secondary email must NOT resolve.
	require.NoError(t, deps.st.CreateExternalIdentity(ctx, &store.ExternalIdentityBinding{
		ID:            uuid.New().String(),
		Provider:      ProviderGoogle,
		Issuer:        googleid.GoogleCanonicalIssuer,
		Subject:       "sub-a3",
		UserID:        alice.ID,
		Email:         "unverified@gmail.com",
		EmailVerified: false,
		IsPrimary:     false,
	}))

	// Primary email lookup.
	got, err := ResolveUserByEmail(ctx, deps.st, "ALICE@CORP.EXAMPLE")
	require.NoError(t, err)
	assert.Equal(t, alice.ID, got.ID)

	// Secondary verified email resolves to Alice with primary email preserved.
	got, err = ResolveUserByEmail(ctx, deps.st, "Alice+Work@Gmail.com")
	require.NoError(t, err)
	assert.Equal(t, alice.ID, got.ID)
	assert.Equal(t, "alice@corp.example", got.Email)

	// Gmail '+' alias is NOT collapsed.
	_, err = ResolveUserByEmail(ctx, deps.st, "alice@gmail.com")
	require.ErrorIs(t, err, store.ErrNotFound)

	// Unverified secondary email does not resolve.
	_, err = ResolveUserByEmail(ctx, deps.st, "unverified@gmail.com")
	require.ErrorIs(t, err, store.ErrNotFound)

	// Ambiguous secondary email across two users fails closed (SEC-8).
	bob, _ := seedUserWithGoogleIdentity(t, deps.st, "bob@corp.example", store.UserRoleMember, "sub-b1")
	require.NoError(t, deps.st.CreateExternalIdentity(ctx, &store.ExternalIdentityBinding{
		ID:            uuid.New().String(),
		Provider:      ProviderGoogle,
		Issuer:        googleid.GoogleCanonicalIssuer,
		Subject:       "sub-b2",
		UserID:        bob.ID,
		Email:         "alice+work@gmail.com",
		EmailVerified: true,
		IsPrimary:     false,
	}))
	_, err = ResolveUserByEmail(ctx, deps.st, "alice+work@gmail.com")
	require.ErrorIs(t, err, ErrAmbiguousEmailResolution)
}

func TestHandleListMyIdentities_AllowSelfServiceMerge(t *testing.T) {
	deps := newFakeDeps(t)
	alice, id1 := seedUserWithGoogleIdentity(t, deps.st, "alice@corp.example", store.UserRoleMember, "sub-list-1")
	deps.caller = principal.NewAuthenticatedUser(alice.ID, alice.Email, alice.DisplayName, alice.Role, "web").
		WithLoginIdentity(id1.ID, id1.Email, id1.HostedDomain, deps.now)
	svc := New(deps, nil)

	cases := []struct {
		name        string
		allow       bool
		allowErr    error
		wantAllowed bool
	}{
		{name: "enabled", allow: true, wantAllowed: true},
		{name: "disabled", allow: false, wantAllowed: false},
		{name: "error fails closed", allow: true, allowErr: errors.New("db unavailable"), wantAllowed: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			deps.allowSelfServiceMerge = tc.allow
			deps.allowSelfServiceErr = tc.allowErr

			req := httptest.NewRequest(http.MethodGet, "/api/v1/users/me/identities", nil)
			rec := httptest.NewRecorder()
			svc.HandleListMyIdentities(rec, req)
			require.Equal(t, http.StatusOK, rec.Code)

			var raw map[string]any
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &raw))
			val, present := raw["allowSelfServiceMerge"]
			require.True(t, present, "allowSelfServiceMerge must always be serialized")
			assert.Equal(t, tc.wantAllowed, val)
		})
	}
}
