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

	// MergeCSRFCookieName is the dedicated HttpOnly SameSite=Lax cookie
	// binding a self-service merge callback to the browser that initiated it.
	MergeCSRFCookieName = "scion_merge_csrf"

	// MergeCSRFCookiePath scopes the merge CSRF cookie strictly to merge callbacks.
	MergeCSRFCookiePath = "/auth/merge/callback"

	// MergeTicketTTL is the lifetime of a single-use verified self-service
	// merge ticket issued after proving OAuth control of the source account.
	MergeTicketTTL = 10 * time.Minute

	// MergePreviewTTL is the advisory expiry window returned on merge previews.
	MergePreviewTTL = 10 * time.Minute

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
	ErrCodeSelfServiceMergeDisabled    = "self_service_merge_disabled"
	ErrCodeMergeBlockedRunningAgents   = "merge_blocked_running_agents"
	ErrCodeMergeFederationConflict     = "merge_federation_conflict"
	ErrCodeStaleMergePreview           = "stale_merge_preview"
	ErrCodeMergePrivilegeEscalation    = "merge_privilege_escalation"
	ErrCodeNoAccountToMerge            = "no_account_to_merge"
	ErrCodeMergeSameUser               = "merge_same_user"
	ErrCodeMergeIneligibleUser         = "merge_ineligible_user"
	ErrCodeMergeDomainRestricted       = "merge_domain_restricted"
	ErrCodeInvalidMergeTicket          = "invalid_merge_ticket"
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
	ErrSelfServiceMergeDisabled    = errors.New("self-service merge is disabled by hub policy")
	ErrMergeBlockedRunningAgents   = errors.New("source user owns running agents")
	ErrMergeFederationConflict     = errors.New("both users hold federation bindings")
	ErrStaleMergePreview           = errors.New("merge preview is stale")
	ErrMergePrivilegeEscalation    = errors.New("self-service merge would escalate privileges")
	ErrNoAccountToMerge            = errors.New("no existing account found to merge")
	ErrMergeSameUser               = errors.New("source and target user must differ")
	ErrMergeIneligibleUser         = errors.New("user is not eligible for merge")
	ErrMergeDomainRestricted       = errors.New("source account holds a non-authorized domain identity")
	ErrInvalidMergeTicket          = errors.New("invalid, expired, or already used merge ticket")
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
	Identities            []IdentityView `json:"identities"`
	AllowSelfServiceMerge bool           `json:"allowSelfServiceMerge"`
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

// MergeUserSummary is the safe summary of a source or target user in merge
// preview responses.
type MergeUserSummary struct {
	ID          string `json:"id"`
	Email       string `json:"email"`
	DisplayName string `json:"displayName,omitempty"`
	Role        string `json:"role"`
	Status      string `json:"status"`
}

// AdminMergePreviewRequest is the JSON body for POST /api/v1/admin/users/merge/preview.
type AdminMergePreviewRequest struct {
	SourceUserID string `json:"sourceUserId"`
	TargetUserID string `json:"targetUserId"`
}

// AdminMergeCommitRequest is the JSON body for POST /api/v1/admin/users/merge/commit.
type AdminMergeCommitRequest struct {
	SourceUserID        string            `json:"sourceUserId"`
	TargetUserID        string            `json:"targetUserId"`
	PreviewHash         string            `json:"previewHash"`
	ConflictResolutions map[string]string `json:"conflictResolutions,omitempty"`
}

// SelfServiceMergeStartRequest is the optional JSON body for POST /api/v1/users/me/merge/start.
type SelfServiceMergeStartRequest struct {
	RedirectAfter string `json:"redirectAfter,omitempty"`
}

// SelfServiceMergeStartResponse is the JSON body for POST /api/v1/users/me/merge/start.
type SelfServiceMergeStartResponse struct {
	AuthorizeURL string `json:"authorizeUrl"`
}

// SelfServiceMergePreviewRequest is the JSON body for POST /api/v1/users/me/merge/preview.
type SelfServiceMergePreviewRequest struct {
	TicketID string `json:"ticketId"`
}

// SelfServiceMergeCommitRequest is the JSON body for POST /api/v1/users/me/merge/commit.
type SelfServiceMergeCommitRequest struct {
	TicketID            string            `json:"ticketId"`
	PreviewHash         string            `json:"previewHash"`
	ConflictResolutions map[string]string `json:"conflictResolutions,omitempty"`
}

// MergePreviewResponse is the structured dry-run preview returned by admin and
// self-service merge preview endpoints.
type MergePreviewResponse struct {
	Source                 MergeUserSummary                   `json:"source"`
	Target                 MergeUserSummary                   `json:"target"`
	CountsByCategory       store.UserMergeCategoryCounts      `json:"countsByCategory"`
	KeyConflicts           []store.UserMergeKeyConflict       `json:"keyConflicts"`
	SingleRowConflicts     []store.UserMergeSingleRowConflict `json:"singleRowConflicts"`
	RunningAgentIDs        []string                           `json:"runningAgentIds,omitempty"`
	AdminPromotionExpected bool                               `json:"adminPromotionExpected,omitempty"`
	ResolutionDefaults     map[string]string                  `json:"resolutionDefaults"`
	PreviewHash            string                             `json:"previewHash"`
	ExpiresAt              time.Time                          `json:"expiresAt"`
}

// MergeCommitResponse is the JSON body returned after committing a merge.
type MergeCommitResponse struct {
	MergeID       string                     `json:"mergeId"`
	SourceUserID  string                     `json:"sourceUserId"`
	TargetUserID  string                     `json:"targetUserId"`
	Mode          string                     `json:"mode"`
	PreviewHash   string                     `json:"previewHash"`
	AdminPromoted bool                       `json:"adminPromoted,omitempty"`
	Manifest      *store.UserMergeExecResult `json:"manifest"`
	MergedAt      time.Time                  `json:"mergedAt"`
}

// ListUserMergesResponse is the JSON body for GET /api/v1/admin/users/merges.
type ListUserMergesResponse struct {
	Merges     []store.UserMerge `json:"merges"`
	NextCursor string            `json:"nextCursor,omitempty"`
	TotalCount int               `json:"totalCount"`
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

	// RequireAdminRead enforces Hub admin user.update authorization.
	RequireAdminRead(w http.ResponseWriter, r *http.Request) (principal.UserIdentity, bool)

	// RequireAdminUnlink enforces Hub admin user.update authorization,
	// session-only credential, and testAdminPolicyDeny (refusing test admins).
	RequireAdminUnlink(w http.ResponseWriter, r *http.Request) (principal.UserIdentity, bool)

	// RequireAdminMerge enforces Hub admin user.merge authorization,
	// session-only credential, and testAdminPolicyDeny (refusing test admins).
	RequireAdminMerge(w http.ResponseWriter, r *http.Request) (principal.UserIdentity, bool)

	// AllowSelfServiceMerge reads the live DB-authoritative
	// allow_self_service_merge setting from store.GetHubSetting(ctx, "access")
	// without going through any in-memory cache. Returns (false, err) on DB
	// errors so callers fail closed.
	AllowSelfServiceMerge(ctx context.Context) (bool, error)

	// IsDomainRestrictedHub reports whether the Hub's user access mode is
	// domain_restricted.
	IsDomainRestrictedHub() bool

	// IsAdminEmail reports whether email matches the Hub's configured
	// admin_emails list.
	IsAdminEmail(email string) bool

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

	// PublishUserMerged notifies all open SSE streams for sourceUserID to
	// close unconditionally after a merge commits.
	PublishUserMerged(sourceUserID string)

	// SnapshotPresenceProjects returns active project IDs for userID if they
	// currently have active or away presence, prior to merge commit.
	SnapshotPresenceProjects(ctx context.Context, userID string) []string

	// PublishPresenceOffline publishes an offline presence transition for
	// userID to projectIDs after merge commit so open UIs clear stale indicators.
	PublishPresenceOffline(userID string, projectIDs []string)

	// CleanupMergedSourcePostCommit performs best-effort post-commit cleanup
	// for a merged source user: deletes dropped keep_target secrets via
	// SecretBackend, releases pending_secrets, and removes scheduled_messages,
	// message_stars, and message_reactions.
	CleanupMergedSourcePostCommit(ctx context.Context, sourceUserID string, droppedSecretKeys []string)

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
	mu         sync.Mutex
	limit      int
	window     time.Duration
	hits       map[string][]time.Time
	lastPruned time.Time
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
	// Periodic map pruning to bound memory under high-cardinality keys,
	// throttled to at most once per minute.
	if len(l.hits) > 4096 && now.Sub(l.lastPruned) > time.Minute {
		l.lastPruned = now
		for k, v := range l.hits {
			if len(v) == 0 || !v[len(v)-1].After(cutoff) {
				delete(l.hits, k)
			}
		}
	}
	return true
}
