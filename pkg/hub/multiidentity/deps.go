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

// Package multiidentity implements multi-identity user profile operations:
// interactive Google identity linking (PKCE + OIDC nonce + dual-token CSRF +
// step-up), primary identity selection, safe unlinking with immediate session
// and stream invalidation, admin identity inspection/unlinking, and secondary
// email resolution.
package multiidentity

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/auditevent"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/googleid"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const (
	// ProviderGoogle is the v1 supported interactive multi-identity provider.
	ProviderGoogle = "google"
	// ProviderFederation identifies federated bindings excluded from multi-identity.
	ProviderFederation = "federation"

	// MaxLinkStepUpAge is the maximum age of session auth_time allowed to start
	// linking or unlinking an identity.
	MaxLinkStepUpAge = 15 * time.Minute

	// LinkChallengeTTL is the lifetime of a single-use OAuth link challenge.
	LinkChallengeTTL = 5 * time.Minute

	// LinkCSRFCookieName is the HttpOnly SameSite=Lax cookie binding a link
	// callback to the browser that initiated it.
	LinkCSRFCookieName = "scion_link_csrf"

	// LinkCSRFCookiePath scopes the CSRF cookie strictly to link callbacks.
	LinkCSRFCookiePath = "/auth/link/callback"

	// DefaultRedirectAfter is the default local path after completing linking.
	DefaultRedirectAfter = "/profile/settings"

	// DefaultPerUserRateLimit is the default per-user requests/minute cap on
	// link start and callback endpoints.
	DefaultPerUserRateLimit = 10

	// DefaultPerIPRateLimit is the default per-IP requests/minute cap on link
	// start and callback endpoints.
	DefaultPerIPRateLimit = 30
)

// Domain error codes returned by the multi-identity API and link callback.
const (
	ErrCodeStepUpRequired              = "step_up_required"
	ErrCodeIdentityAlreadyClaimed      = "identity_already_claimed"
	ErrCodeUnauthorizedDomain          = "unauthorized_domain"
	ErrCodeCannotUnlinkLastIdentity    = "cannot_unlink_last_identity"
	ErrCodeCannotUnlinkPrimaryIdentity = "cannot_unlink_primary_identity"
	ErrCodeInvalidNonce                = "invalid_nonce"
	ErrCodeUnverifiedEmail             = "unverified_email"
	ErrCodeInvalidState                = "invalid_state"
	ErrCodeSessionRevoked              = "session_revoked"
	ErrCodeServiceAccountNotAllowed    = "service_account_not_allowed"
	ErrCodeReservedIdentity            = "reserved_identity"
	ErrCodeOAuthDenied                 = "oauth_denied"
	ErrCodeOAuthNotConfigured          = "oauth_not_configured"
	ErrCodeOAuthExchangeFailed         = "oauth_exchange_failed"
	ErrCodeRateLimitExceeded           = "rate_limit_exceeded"
)

// Sentinel errors returned by internal operations.
var (
	ErrIdentityAlreadyClaimed      = errors.New("identity already claimed by another profile")
	ErrUnauthorizedDomain          = errors.New("target identity domain is not authorized")
	ErrCannotUnlinkLastIdentity    = errors.New("cannot unlink the last remaining identity")
	ErrCannotUnlinkPrimaryIdentity = errors.New("cannot unlink the primary identity without promoting another")
	ErrInvalidNonce                = errors.New("oidc nonce mismatch")
	ErrUnverifiedEmail             = errors.New("email is not verified")
	ErrServiceAccountNotAllowed    = errors.New("service account identities are not allowed")
	ErrReservedIdentity            = errors.New("reserved identity is not allowed")
	ErrSessionRevoked              = errors.New("session was revoked during link flow")
	ErrInvalidState                = errors.New("invalid, expired, or replayed link state")
	ErrAmbiguousEmailResolution    = errors.New("ambiguous email resolution across multiple profiles")
)

// SessionUser captures the active web session user for OAuth link callbacks.
type SessionUser struct {
	UserID          string
	LoginIdentityID string
	LoginEmail      string
}

// IdentityView is the API representation of a linked external identity.
type IdentityView struct {
	ID               string     `json:"id"`
	Provider         string     `json:"provider"`
	Email            string     `json:"email"`
	EmailVerified    bool       `json:"emailVerified"`
	HostedDomain     string     `json:"hostedDomain,omitempty"`
	DisplayName      string     `json:"displayName,omitempty"`
	AvatarURL        string     `json:"avatarUrl,omitempty"`
	IsPrimary        bool       `json:"isPrimary"`
	IsCurrentSession bool       `json:"isCurrentSession,omitempty"`
	CreatedAt        time.Time  `json:"createdAt"`
	LastLoginAt      *time.Time `json:"lastLoginAt,omitempty"`
}

// ListIdentitiesResponse is the JSON body for listing linked identities.
type ListIdentitiesResponse struct {
	Identities []IdentityView `json:"identities"`
}

// LinkStartRequest is the optional JSON body for POST /api/v1/users/me/identities/link/start.
type LinkStartRequest struct {
	RedirectAfter string `json:"redirectAfter,omitempty"`
}

// LinkStartResponse is the JSON body for POST /api/v1/users/me/identities/link/start.
type LinkStartResponse struct {
	AuthorizeURL string `json:"authorizeUrl"`
}

// UnlinkRequest is the optional JSON body for DELETE .../identities/{id}.
type UnlinkRequest struct {
	NewPrimaryIdentityID string `json:"newPrimaryIdentityId,omitempty"`
}

// UnlinkResponse is the JSON body for DELETE .../identities/{id}.
type UnlinkResponse struct {
	UnlinkedIdentityID        string `json:"unlinkedIdentityId"`
	NewPrimaryIdentityID      string `json:"newPrimaryIdentityId,omitempty"`
	RoleDemoted               bool   `json:"roleDemoted,omitempty"`
	CurrentSessionInvalidated bool   `json:"currentSessionInvalidated,omitempty"`
}

// Deps abstracts the Hub server capabilities required by the multiidentity area.
type Deps interface {
	Store() store.Store
	Now() time.Time
	Logger() *slog.Logger
	ExperimentEnabled() bool

	// AuthenticatedCaller returns the authenticated user identity from r (for
	// read-only endpoints that admit interactive sessions or PATs).
	AuthenticatedCaller(w http.ResponseWriter, r *http.Request) (principal.UserIdentity, bool)

	// RequireSessionCaller enforces session-only interactive human credentials
	// (refusing PATs, agent tokens, MCP OAuth tokens, broker on-behalf-of, and
	// test identities) and writes the appropriate HTTP error on failure.
	RequireSessionCaller(w http.ResponseWriter, r *http.Request) (principal.UserIdentity, bool)

	// RequireAdminRead enforces Hub admin user.read authorization.
	RequireAdminRead(w http.ResponseWriter, r *http.Request) (principal.UserIdentity, bool)

	// RequireAdminUnlink enforces Hub admin user.update authorization,
	// session-only credential, and testAdminPolicyDeny (refusing test admins).
	RequireAdminUnlink(w http.ResponseWriter, r *http.Request) (principal.UserIdentity, bool)

	// ActiveWebSessionUser extracts the authenticated user from the web
	// session cookie on browser callback routes (/auth/link/callback/google).
	ActiveWebSessionUser(r *http.Request) (SessionUser, bool)

	// WebBaseURL returns the public base URL of the Hub web server (e.g.
	// "https://hub.example.com", no trailing slash) used to build OAuth
	// callback URLs.
	WebBaseURL() string

	// CookieSecure reports whether cookies on r should set the Secure flag.
	CookieSecure(r *http.Request) bool

	// LocalRedirectPath validates a redirect target is a safe local path on
	// this server, returning DefaultRedirectAfter (or "/") if not.
	LocalRedirectPath(raw string) string

	// SanitizeAvatarURL validates an avatar URL for safe storage and display.
	SanitizeAvatarURL(raw string) string

	// ClientIP returns the caller's resolved client IP for rate limiting.
	ClientIP(r *http.Request) string

	// BuildGoogleLinkAuthURL builds the Google OAuth/OIDC authorization URL
	// with PKCE (S256), nonce, and prompt=select_account consent.
	BuildGoogleLinkAuthURL(callbackURL, state, nonce, codeChallenge string) (string, error)

	// ExchangeGoogleCodeWithPKCE exchanges an authorization code using PKCE
	// code_verifier and returns the raw OIDC id_token and configured client ID.
	ExchangeGoogleCodeWithPKCE(ctx context.Context, code, callbackURL, codeVerifier string) (idToken string, clientID string, err error)

	// ValidateGoogleIDToken cryptographically verifies a Google OIDC id_token
	// against Google JWKS, checking signature, iss, aud, exp, sub, and
	// email_verified == true, and returns the validated identity (with Nonce).
	ValidateGoogleIDToken(ctx context.Context, idToken string, allowedClientIDs []string) (*googleid.ValidatedGoogleIdentity, error)

	// IsReservedIdentity reports whether email is a reserved transport or test
	// identity that may never be linked.
	IsReservedIdentity(email string) bool

	// IsRegisteredGCPSA reports whether email matches a registered project or
	// agent GCP service account in the store.
	IsRegisteredGCPSA(ctx context.Context, email string) (bool, error)

	// CheckTargetIdentityDomainPolicy enforces D3 / SEC-3 strict
	// authorized_domains checking on targetEmail ONLY (never inheriting an
	// admin_emails bypass from the initiating user's existing identities).
	// Returns "" if allowed, or a non-empty denial code if denied.
	CheckTargetIdentityDomainPolicy(ctx context.Context, targetEmail string) string

	// SyncUserAdminRoleTx re-evaluates D1 admin_emails across all verified
	// linked Google identities of user inside tx (respecting UI-promoted
	// bindings and demotion safety). Returns roleDemoted == true when the
	// user's role was demoted from admin to a non-admin role.
	SyncUserAdminRoleTx(ctx context.Context, tx store.Store, user *store.User) (roleDemoted bool, err error)

	// PublishIdentityUnlinked notifies open SSE streams for userID that
	// unlinkedIdentityID was unlinked so matching streams close immediately.
	PublishIdentityUnlinked(userID, unlinkedIdentityID string)

	// PublishConduitAuthzChanged notifies conduit streams for userID to
	// re-check authorization.
	PublishConduitAuthzChanged(userID string)

	// InvalidatePooledGroupCacheForUser evicts userID from the pooled group
	// membership cache (called on role demotion).
	InvalidatePooledGroupCacheForUser(userID string)

	// EmitAuditEvent emits a validated auditevent envelope.
	EmitAuditEvent(ctx context.Context, event auditevent.EnvelopeV1)
}

// Runtime holds process-scoped mutable state shared across requests (such as
// per-user and per-IP rate limiters).
type Runtime struct {
	userLimiter *slidingWindowLimiter
	ipLimiter   *slidingWindowLimiter
}

// NewRuntime creates a Runtime with the default per-user and per-IP rate limits.
func NewRuntime() *Runtime {
	return NewRuntimeWithLimits(DefaultPerUserRateLimit, DefaultPerIPRateLimit, time.Minute)
}

// NewRuntimeWithLimits creates a Runtime with explicit rate-limit parameters.
func NewRuntimeWithLimits(perUser, perIP int, window time.Duration) *Runtime {
	return &Runtime{
		userLimiter: newSlidingWindowLimiter(perUser, window),
		ipLimiter:   newSlidingWindowLimiter(perIP, window),
	}
}

type slidingWindowLimiter struct {
	mu     sync.Mutex
	limit  int
	window time.Duration
	hits   map[string][]time.Time
}

func newSlidingWindowLimiter(limit int, window time.Duration) *slidingWindowLimiter {
	return &slidingWindowLimiter{
		limit:  limit,
		window: window,
		hits:   make(map[string][]time.Time),
	}
}

func (l *slidingWindowLimiter) Allow(key string, now time.Time) bool {
	if l == nil || l.limit <= 0 || key == "" {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	cutoff := now.Add(-l.window)
	prev := l.hits[key]
	kept := prev[:0]
	for _, ts := range prev {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	if len(kept) >= l.limit {
		l.hits[key] = kept
		return false
	}
	kept = append(kept, now)
	l.hits[key] = kept
	// Periodic map pruning to bound memory under high-cardinality keys.
	if len(l.hits) > 4096 {
		for k, v := range l.hits {
			if len(v) == 0 || !v[len(v)-1].After(cutoff) {
				delete(l.hits, k)
			}
		}
	}
	return true
}
