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

package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/authzop"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/googleid"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/util/urlredact"
	"github.com/google/uuid"
)

// AuthLoginRequest is the request body for /api/v1/auth/login.
type AuthLoginRequest struct {
	Provider      string `json:"provider"`      // "google", "github", etc.
	ProviderToken string `json:"providerToken"` // OAuth access token from provider
	Email         string `json:"email"`         // From OAuth payload
	Name          string `json:"name"`          // Display name
	Avatar        string `json:"avatar"`        // Avatar URL
}

// AuthLoginResponse is the response for /api/v1/auth/login.
type AuthLoginResponse struct {
	User         *UserResponse `json:"user"`
	AccessToken  string        `json:"accessToken"`
	RefreshToken string        `json:"refreshToken"`
	ExpiresIn    int64         `json:"expiresIn"` // Seconds until access token expires
}

// UserResponse is the user info returned in auth responses.
type UserResponse struct {
	ID            string `json:"id"`
	Email         string `json:"email"`
	DisplayName   string `json:"displayName"`
	Role          string `json:"role"`
	AvatarURL     string `json:"avatarUrl,omitempty"`
	ViewAsMember  bool   `json:"viewAsMember,omitempty"`
	PrincipalKind string `json:"principalKind,omitempty"`

	// Preferences is populated only by handleAuthMe, from a live store read.
	Preferences *store.UserPreferences `json:"preferences,omitempty"`

	// CredentialKind and CredentialScope are populated only by handleAuthMe,
	// describing the presenting credential as seen by the hub. They never
	// carry secret material, token hashes, or token IDs.
	CredentialKind  string `json:"credentialKind,omitempty"`
	CredentialScope string `json:"credentialScope,omitempty"`

	// HubPublicURL is the Hub's user-facing public web URL
	// (server.hub.public_url / HubEndpoints().Public, trailing slash trimmed),
	// populated only by handleAuthMe so non-admin CLI callers can build
	// browser-reachable web links even when connecting via an internal alias.
	HubPublicURL string `json:"hubPublicUrl,omitempty"`

	// OAuthResource is the RFC 8707 resource identifier bound to an MCP OAuth
	// 2.1 access token, populated only by handleAuthMe for CredentialKindOAuth.
	OAuthResource string `json:"oauth_resource,omitempty"`

	// OAuthScopes lists the granted OAuth 2.1 scope names on an MCP OAuth
	// access token, populated only by handleAuthMe for CredentialKindOAuth.
	OAuthScopes []string `json:"oauth_scopes,omitempty"`

	// LoginIdentity describes the specific linked identity that authenticated
	// the current session, populated by handleAuthMe when present.
	LoginIdentity *LoginIdentityResponse `json:"loginIdentity,omitempty"`
}

// LoginIdentityResponse describes the linked identity that authenticated a session.
type LoginIdentityResponse struct {
	ID           string     `json:"id,omitempty"`
	Provider     string     `json:"provider,omitempty"`
	Email        string     `json:"email,omitempty"`
	HostedDomain string     `json:"hostedDomain,omitempty"`
	AuthTime     *time.Time `json:"authTime,omitempty"`
}

// AuthTokenRequest is the request body for /api/v1/auth/token.
type AuthTokenRequest struct {
	Provider     string `json:"provider"` // "google", "github", etc.
	Code         string `json:"code"`
	RedirectURI  string `json:"redirectUri"`
	GrantType    string `json:"grantType"`    // "authorization_code"
	CodeVerifier string `json:"codeVerifier"` // PKCE
	ClientType   string `json:"clientType"`   // "web", "cli" - determines token lifetime
}

// AuthTokenResponse is the response for /api/v1/auth/token.
type AuthTokenResponse struct {
	AccessToken  string        `json:"accessToken"`
	RefreshToken string        `json:"refreshToken"`
	ExpiresIn    int64         `json:"expiresIn"`
	TokenType    string        `json:"tokenType"` // "Bearer"
	User         *UserResponse `json:"user"`
}

// AuthRefreshRequest is the request body for /api/v1/auth/refresh.
type AuthRefreshRequest struct {
	RefreshToken string `json:"refreshToken"`
}

// AuthRefreshResponse is the response for /api/v1/auth/refresh.
type AuthRefreshResponse struct {
	AccessToken  string `json:"accessToken"`
	RefreshToken string `json:"refreshToken"`
	ExpiresIn    int64  `json:"expiresIn"`
}

// AuthValidateRequest is the request body for /api/v1/auth/validate.
type AuthValidateRequest struct {
	Token string `json:"token"`
}

// AuthValidateResponse is the response for /api/v1/auth/validate.
type AuthValidateResponse struct {
	Valid      bool          `json:"valid"`
	User       *UserResponse `json:"user,omitempty"`
	ExpiresAt  *time.Time    `json:"expiresAt,omitempty"`
	TokenType  string        `json:"tokenType,omitempty"`
	ClientType string        `json:"clientType,omitempty"`
}

// AuthLogoutRequest is the request body for /api/v1/auth/logout.
type AuthLogoutRequest struct {
	RefreshToken string `json:"refreshToken,omitempty"` // Optional: revoke specific token
}

// AuthLogoutResponse is the response for /api/v1/auth/logout.
type AuthLogoutResponse struct {
	Success bool `json:"success"`
}

// CLIAuthAuthorizeRequest is the request body for /api/v1/auth/cli/authorize.
type CLIAuthAuthorizeRequest struct {
	CallbackURL string `json:"callbackUrl"`
	State       string `json:"state"`
	Provider    string `json:"provider,omitempty"` // "google" (default) or "github"
}

// CLIAuthProvidersResponse is the response for GET /api/v1/auth/providers.
type CLIAuthProvidersResponse struct {
	ClientType string   `json:"clientType"`
	Providers  []string `json:"providers"`
}

// CLIAuthAuthorizeResponse is the response for /api/v1/auth/cli/authorize.
type CLIAuthAuthorizeResponse struct {
	URL string `json:"url"`
}

// CLIAuthTokenRequest is the request body for /api/v1/auth/cli/token.
type CLIAuthTokenRequest struct {
	Code        string `json:"code"`
	CallbackURL string `json:"callbackUrl"`
	Provider    string `json:"provider,omitempty"` // "google" (default) or "github"
}

// CLIAuthTokenResponse is the response for /api/v1/auth/cli/token.
type CLIAuthTokenResponse struct {
	AccessToken  string        `json:"accessToken"`
	RefreshToken string        `json:"refreshToken,omitempty"`
	ExpiresIn    int64         `json:"expiresIn"` // seconds
	User         *UserResponse `json:"user,omitempty"`
}

// TokenCreateRequest is the request body for creating a user access token.
//
// The token boundary is named by exactly one of two forms:
//   - Boundary, the explicit form: {"kind":"project","projectId":...} or
//     {"kind":"hub"}.
//   - ProjectID, the project-boundary shorthand.
//
// A request that names neither is rejected; it is never read as a hub
// boundary. A request that uses both forms must name the same project
// boundary in each. A hub boundary with any project ID is rejected.
type TokenCreateRequest struct {
	Name      string                `json:"name"`
	ProjectID string                `json:"projectId"`
	Boundary  *TokenBoundaryRequest `json:"boundary,omitempty"`
	Scopes    []string              `json:"scopes"`
	ExpiresAt *time.Time            `json:"expiresAt,omitempty"`

	// E.1 descriptive credential metadata: optional, bounded, immutable
	// after issuance (there is no update endpoint).
	Purpose string            `json:"purpose,omitempty"`
	Labels  map[string]string `json:"labels,omitempty"`
}

// TokenBoundaryRequest is the explicit boundary form of a token create
// request.
type TokenBoundaryRequest struct {
	Kind      string `json:"kind"`
	ProjectID string `json:"projectId,omitempty"`
}

// TokenBoundaryResponse is the boundary a token was issued under.
type TokenBoundaryResponse struct {
	Kind      string `json:"kind"`
	ProjectID string `json:"projectId,omitempty"`
}

// TokenCreateResponse is the response for creating a user access token.
type TokenCreateResponse struct {
	Token       string         `json:"token"` // Full token, only shown once
	AccessToken *TokenResponse `json:"accessToken"`
}

// TokenResponse is the access token info (without the actual token value).
//
// Boundary is the authoritative boundary. ProjectID is set for project
// tokens and omitted for hub tokens; clients read Boundary.Kind to tell
// the two apart.
type TokenResponse struct {
	ID        string                `json:"id"`
	Name      string                `json:"name"`
	Prefix    string                `json:"prefix"`
	Boundary  TokenBoundaryResponse `json:"boundary"`
	ProjectID string                `json:"projectId,omitempty"`
	Scopes    []string              `json:"scopes"`
	Revoked   bool                  `json:"revoked"`
	ExpiresAt *time.Time            `json:"expiresAt,omitempty"`
	LastUsed  *time.Time            `json:"lastUsed,omitempty"`
	Created   time.Time             `json:"created"`

	// E.1 descriptive credential metadata: empty for tokens created before
	// E.1 or without metadata supplied at issuance.
	Purpose string            `json:"purpose,omitempty"`
	Labels  map[string]string `json:"labels,omitempty"`
}

// ExternalUserInfo carries the provider-verified identity fields needed to
// provision a user. It is a subset of OAuthUserInfo, decoupled from the
// OAuth layer so that provisionUser can serve both OAuth and proxy callers.
type ExternalUserInfo struct {
	Email       string
	DisplayName string
	AvatarURL   string
}

// ErrAccessDenied is returned by provisionUser when the user's email is not
// authorized to log in (domain restriction, invite-only, etc.).
var ErrAccessDenied = errors.New("access denied")

// ErrInviteRequired is returned by provisionUser when the hub is
// invite-only and the email has no invite or active account. It wraps
// ErrAccessDenied, so errors.Is(err, ErrAccessDenied) still matches.
var ErrInviteRequired = fmt.Errorf("%w: invite required", ErrAccessDenied)

// Error codes for a denied sign-in, used in API error responses and in
// the web login redirect (/login?error=<code>).
const (
	signInDeniedDomain     = "unauthorized_domain"
	signInDeniedInviteOnly = "invite_only"
)

// Audit reasons recorded for a denied sign-in (InviteAuditLoginDenied).
const (
	signInAuditReasonDomain     = "domain_not_authorized"
	signInAuditReasonInviteOnly = "not_on_allow_list"
)

// signInDenialAuditReason returns the audit reason for a denied sign-in,
// derived from the checkSignInDenial code so the record says why the
// sign-in was denied. A code without a mapped reason is recorded as
// itself. accessMode is used only when the code is empty (the decision
// came from a bool-only authorize check that returns no code).
func signInDenialAuditReason(denial, accessMode string) string {
	switch denial {
	case signInDeniedDomain:
		return signInAuditReasonDomain
	case signInDeniedInviteOnly:
		return signInAuditReasonInviteOnly
	case "":
		// No code: fall back to the access mode below.
	default:
		return denial
	}
	if accessMode == "invite_only" {
		return signInAuditReasonInviteOnly
	}
	return signInAuditReasonDomain
}

// writeSignInDenied writes the 403 response for a provisionUser access
// denial, using the invite-only code when that is the reason.
func writeSignInDenied(w http.ResponseWriter, err error) {
	if errors.Is(err, ErrInviteRequired) {
		writeError(w, http.StatusForbidden, signInDeniedInviteOnly,
			"this hub is invite-only; ask an administrator for an invite", nil)
		return
	}
	writeError(w, http.StatusForbidden, signInDeniedDomain,
		"your email domain is not authorized", nil)
}

// handleAuthLogin handles POST /api/v1/auth/login.
// This endpoint exchanges an OAuth provider token for Hub-issued tokens.
func (s *Server) handleAuthLogin(w http.ResponseWriter, r *http.Request) {
	var req AuthLoginRequest
	if err := readJSON(r, &req); err != nil {
		BadRequest(w, "invalid request body")
		return
	}

	// Validate required fields
	if req.Provider == "" || req.ProviderToken == "" {
		ValidationError(w, "missing required fields", map[string]interface{}{
			"required": []string{"provider", "providerToken"},
		})
		return
	}

	provider := strings.ToLower(strings.TrimSpace(req.Provider))
	if !hubclient.IsKnownOAuthProvider(provider) {
		writeError(w, http.StatusBadRequest, "invalid_provider",
			"unsupported OAuth provider", nil)
		return
	}

	if s.oauthService == nil {
		writeError(w, http.StatusNotImplemented, "not_implemented",
			"OAuth is not configured on this server", nil)
		return
	}

	// Validate provider token with upstream provider and derive identity from
	// verified provider response (never trust request-supplied email/profile).
	userInfo, err := s.getDeviceFlowUserInfo(r.Context(), provider, req.ProviderToken)
	if err != nil {
		writeError(w, http.StatusUnauthorized, "invalid_provider_token",
			"failed to validate provider token", nil)
		return
	}

	// Provision user (subject-first for Google OAuth when hub.multi_identity is
	// enabled, email fallback otherwise)
	ctx := r.Context()
	user, binding, err := provisionInteractiveOAuthUser(ctx, s, userInfo)
	if err != nil {
		if writeInteractiveOAuthProvisionError(w, err) {
			return
		}
		InternalError(w)
		return
	}

	// Generate tokens
	if s.userTokenService == nil {
		InternalError(w)
		return
	}

	loginID, loginEmail, loginHD := loginIdentityFieldsFromBinding(binding, userInfo.Email)
	accessToken, refreshToken, expiresIn, err := s.userTokenService.MintTokenPair(UserTokenSubject{
		UserID:            user.ID,
		Email:             user.Email,
		DisplayName:       user.DisplayName,
		Role:              user.Role,
		SessionGeneration: user.SessionGeneration,
		ClientType:        ClientTypeWeb,
		LoginIdentityID:   loginID,
		LoginEmail:        loginEmail,
		LoginHostedDomain: loginHD,
		AuthTime:          time.Now().UTC().Unix(),
	})
	if err != nil {
		InternalError(w)
		return
	}

	writeJSON(w, http.StatusOK, AuthLoginResponse{
		User: &UserResponse{
			ID:          user.ID,
			Email:       user.Email,
			DisplayName: user.DisplayName,
			Role:        user.Role,
			AvatarURL:   user.AvatarURL,
		},
		AccessToken:  accessToken,
		RefreshToken: refreshToken,
		ExpiresIn:    expiresIn,
	})
}

// handleAuthToken handles POST /api/v1/auth/token.
// This endpoint exchanges an OAuth authorization code for tokens.
func (s *Server) handleAuthToken(w http.ResponseWriter, r *http.Request) {
	var req AuthTokenRequest
	if err := readJSON(r, &req); err != nil {
		BadRequest(w, "invalid request body")
		return
	}

	// Validate required fields
	if req.Code == "" || req.RedirectURI == "" || req.GrantType == "" {
		ValidationError(w, "missing required fields", map[string]interface{}{
			"required": []string{"code", "redirectUri", "grantType"},
		})
		return
	}

	if req.GrantType != "authorization_code" {
		BadRequest(w, "unsupported grant type")
		return
	}

	// Default provider if not specified in request
	provider := req.Provider
	if provider == "" {
		if strings.Contains(req.RedirectURI, "github") {
			provider = "github"
		} else if s.oauthService != nil {
			provider = s.oauthService.DefaultProviderForClient(OAuthClientTypeWeb)
		} else {
			provider = "google"
		}
		slog.Debug("OAuth provider inferred", "provider", provider)
	}

	// Validate provider is a known value
	if !hubclient.IsKnownOAuthProvider(provider) {
		writeError(w, http.StatusBadRequest, "invalid_provider",
			"unsupported OAuth provider", nil)
		return
	}

	// Map client type string to internal type
	clientType := ClientTypeCLI
	oauthClientType := OAuthClientTypeCLI
	if strings.ToLower(req.ClientType) == "web" {
		clientType = ClientTypeWeb
		oauthClientType = OAuthClientTypeWeb
	}

	// Check if OAuth service is configured
	if s.oauthService == nil {
		writeError(w, http.StatusNotImplemented, "not_implemented",
			"OAuth is not configured on this server", nil)
		return
	}

	// Exchange code for user info
	ctx := r.Context()
	userInfo, err := s.oauthService.ExchangeCodeForClient(ctx, oauthClientType, provider, req.Code, req.RedirectURI)
	if err != nil {
		slog.Error("OAuth code exchange failed", "provider", provider, "error", err)
		writeError(w, http.StatusBadRequest, "oauth_error",
			"failed to exchange authorization code", nil)
		return
	}

	// Provision user (subject-first for Google OAuth when hub.multi_identity is
	// enabled, email fallback otherwise)
	user, binding, err := provisionInteractiveOAuthUser(ctx, s, userInfo)
	if err != nil {
		if writeInteractiveOAuthProvisionError(w, err) {
			return
		}
		InternalError(w)
		return
	}

	// Generate tokens
	if s.userTokenService == nil {
		InternalError(w)
		return
	}

	loginID, loginEmail, loginHD := loginIdentityFieldsFromBinding(binding, userInfo.Email)
	accessToken, refreshToken, expiresIn, err := s.userTokenService.MintTokenPair(UserTokenSubject{
		UserID:            user.ID,
		Email:             user.Email,
		DisplayName:       user.DisplayName,
		Role:              user.Role,
		SessionGeneration: user.SessionGeneration,
		ClientType:        clientType,
		LoginIdentityID:   loginID,
		LoginEmail:        loginEmail,
		LoginHostedDomain: loginHD,
		AuthTime:          time.Now().UTC().Unix(),
	})
	if err != nil {
		InternalError(w)
		return
	}

	writeJSON(w, http.StatusOK, AuthTokenResponse{
		AccessToken:  accessToken,
		RefreshToken: refreshToken,
		ExpiresIn:    expiresIn,
		TokenType:    "Bearer",
		User: &UserResponse{
			ID:          user.ID,
			Email:       user.Email,
			DisplayName: user.DisplayName,
			Role:        user.Role,
			AvatarURL:   user.AvatarURL,
		},
	})
}

// handleAuthRefresh handles POST /api/v1/auth/refresh.
func (s *Server) handleAuthRefresh(w http.ResponseWriter, r *http.Request) {
	var req AuthRefreshRequest
	if err := readJSON(r, &req); err != nil {
		BadRequest(w, "invalid request body")
		return
	}

	if req.RefreshToken == "" {
		BadRequest(w, "refresh token required")
		return
	}

	if s.userTokenService == nil {
		InternalError(w)
		return
	}

	claims, err := s.userTokenService.ValidateRefreshToken(req.RefreshToken)
	if err != nil {
		writeError(w, http.StatusUnauthorized, ErrCodeUnauthorized,
			"invalid refresh token", nil)
		return
	}

	// See isReservedPlatformIdentity: every path that provisions a user or
	// mints/re-mints a hub token checks this, including an already-issued
	// refresh token for the configured service account.
	if s.isTransportIdentity(claims.Email) {
		writeError(w, http.StatusUnauthorized, ErrCodeUnauthorized,
			"invalid refresh token", nil)
		return
	}
	// Test identities are never issued refresh tokens; refuse any refresh
	// token for the reserved test-identity domain.
	if isReservedTestIdentityEmail(claims.Email) {
		writeError(w, http.StatusUnauthorized, ErrCodeUnauthorized,
			"invalid refresh token", nil)
		return
	}

	// Re-evaluate admin status on token refresh. The stored role is the source
	// of truth for UI-granted promotions; admin_emails can only add to it.
	//
	// Look up strictly by claims.UserID (never claims.Email) so a primary-email
	// switch or email recycling cannot silently bind a refresh token to a
	// different user record.
	role := claims.Role
	storedRole := ""
	var user *store.User
	if s.store != nil {
		u, err := checkUserAccount(r.Context(), s.store, PrincipalContext{Kind: PrincipalKindUser, ID: claims.UserID})
		switch refusal := classifyUserAccount(u, err); refusal {
		case accountAllowed:
			user = u
			storedRole = u.Role
		case accountLookupFault:
			slog.Error("Refresh rejected: user lookup failed",
				"user_id", claims.UserID, "error", err)
			writeError(w, http.StatusServiceUnavailable, "store_error",
				"unable to verify user status", nil)
			return
		case accountSuspended:
			slog.Warn("Refresh rejected: user is suspended", "user_id", claims.UserID)
			writeError(w, http.StatusForbidden, ErrCodeForbidden,
				"user account is suspended", nil)
			return
		default:
			slog.Warn("Refresh rejected: user is not active",
				"user_id", claims.UserID, "reason", accountRefusalReason(refusal))
			writeError(w, http.StatusUnauthorized, ErrCodeUnauthorized,
				"invalid refresh token", nil)
			return
		}
		if s.isTransportIdentity(user.Email) || isReservedTestIdentityEmail(user.Email) || !user.IsHumanKind() {
			writeError(w, http.StatusUnauthorized, ErrCodeUnauthorized,
				"invalid refresh token", nil)
			return
		}
		if claims.LoginIdentityID != "" {
			binding, bErr := s.store.GetExternalIdentityByID(r.Context(), claims.LoginIdentityID)
			switch {
			case errors.Is(bErr, store.ErrNotFound) || (bErr == nil && (binding == nil || binding.UserID != user.ID)):
				slog.Warn("Refresh rejected: login identity unlinked",
					"user_id", user.ID, "login_identity_id", claims.LoginIdentityID)
				writeError(w, http.StatusUnauthorized, ErrCodeUnauthorized,
					"invalid refresh token", nil)
				return
			case bErr != nil:
				slog.Error("Refresh rejected: login identity lookup failed",
					"user_id", user.ID, "login_identity_id", claims.LoginIdentityID, "error", bErr)
				writeError(w, http.StatusServiceUnavailable, "store_error",
					"unable to verify login identity", nil)
				return
			}
		}
	}
	// The refresh token's session generation must equal the users row's
	// (any difference refuses; a missing claim reads as 0). With no store
	// there is no row to compare; the new pair still carries the claim's
	// generation and the bearer arm checks it on use.
	if user != nil {
		if reason := sessionGenerationRefusal(claims.SessionGeneration, user.SessionGeneration); reason != "" {
			logSessionGenerationRefusal(r.Context(), slog.Default(), "auth_refresh", user.ID, claims.SessionGeneration, user.SessionGeneration, reason)
			writeError(w, http.StatusUnauthorized, ErrCodeUnauthorized,
				"invalid refresh token", nil)
			return
		}
	}
	refreshUserID := ""
	refreshEmail := claims.Email
	if user != nil {
		refreshUserID = user.ID
		refreshEmail = user.Email
	}
	if newRole := s.getUserRole(r.Context(), refreshEmail, storedRole, refreshUserID); role != newRole {
		logUserID := claims.UserID
		if user != nil {
			logUserID = user.ID
		}
		slog.Info("User role changed on token refresh", "user_id", logUserID, "old_role", role, "new_role", newRole)
		role = newRole
		// Persist the role change, then bring the super-admin binding and
		// the hub role grants in line with it (mirrors provisionUser). Grant
		// changes are applied only after UpdateUser succeeds so they never
		// diverge from the stored role; grant failures are logged and the
		// refresh continues.
		if user != nil && user.Role != role {
			oldRole := user.Role
			user.Role = role
			if err := s.store.UpdateUser(r.Context(), user); err != nil {
				slog.Error("Failed to persist role change on token refresh",
					"user_id", user.ID, "error", err)
			} else {
				if oldRole == store.UserRoleAdmin {
					s.deleteSuperAdminBinding(r.Context(), user.ID)
					if err := applyDefaultUserRoleGrants(r.Context(), s.store, user.ID, role, s.DefaultUserRole(), s.CustomDefaultRoleEnabled()); err != nil {
						slog.Warn("failed to apply default user role grants on token refresh",
							"user_id", user.ID, "role", role, "error", err)
					}
				} else {
					if role == store.UserRoleAdmin {
						s.ensureSuperAdminBinding(r.Context(), user.ID)
					}
					if err := syncHubRoleGrants(r.Context(), s.store, user.ID, role, store.SystemReconcileCreatedBy); err != nil {
						slog.Warn("failed to sync hub role grants on token refresh",
							"user_id", user.ID, "role", role, "error", err)
					}
				}
				s.InvalidatePooledGroupCacheForUser(user.ID)
				s.publishConduitAuthzChanged(conduitAuthzMatch{UserID: user.ID})
			}
		}
	}

	// Prefer the freshly-read user's Email and DisplayName so primary-email
	// switches and display-name renames take effect on refresh.
	userID := claims.UserID
	email := claims.Email
	displayName := claims.DisplayName
	if user != nil {
		userID = user.ID
		email = user.Email
		displayName = user.DisplayName
	}

	// The new pair carries the presented refresh token's own session
	// generation and login-identity metadata (never bumping auth_time).
	accessToken, refreshToken, expiresIn, err := s.userTokenService.MintTokenPair(UserTokenSubject{
		UserID:            userID,
		Email:             email,
		DisplayName:       displayName,
		Role:              role,
		SessionGeneration: claims.SessionGeneration,
		ClientType:        claims.ClientType,
		ViewAsMember:      claims.ViewAsMember && claims.ClientType == ClientTypeWeb,
		LoginIdentityID:   claims.LoginIdentityID,
		LoginEmail:        claims.LoginEmail,
		LoginHostedDomain: claims.LoginHostedDomain,
		AuthTime:          claims.AuthTime,
	})
	if err != nil {
		InternalError(w)
		return
	}

	writeJSON(w, http.StatusOK, AuthRefreshResponse{
		AccessToken:  accessToken,
		RefreshToken: refreshToken,
		ExpiresIn:    expiresIn,
	})
}

// handleAuthValidate handles POST /api/v1/auth/validate.
func (s *Server) handleAuthValidate(w http.ResponseWriter, r *http.Request) {
	var req AuthValidateRequest
	if err := readJSON(r, &req); err != nil {
		BadRequest(w, "invalid request body")
		return
	}

	if req.Token == "" {
		BadRequest(w, "token required")
		return
	}

	if s.userTokenService == nil {
		writeJSON(w, http.StatusOK, AuthValidateResponse{Valid: false})
		return
	}

	claims, err := s.userTokenService.ValidateUserToken(req.Token)
	if err != nil {
		writeJSON(w, http.StatusOK, AuthValidateResponse{Valid: false})
		return
	}

	// See isReservedPlatformIdentity: a token for the reserved identity must
	// not be reported valid, matching the same token's rejection at the
	// UnifiedAuthMiddleware choke point.
	if s.isTransportIdentity(claims.Email) {
		writeJSON(w, http.StatusOK, AuthValidateResponse{Valid: false})
		return
	}

	// Apply the same user-record check as UnifiedAuthMiddleware: a token
	// whose subject has no user record, or whose user is not active
	// (suspended, merged, deleting, invited), is not reported valid. A store
	// failure is reported as 503 store_error, as the middleware does.
	respEmail := claims.Email
	respDisplayName := claims.DisplayName
	respRole := claims.Role
	if s.store != nil {
		u, uErr := s.store.GetUser(r.Context(), claims.UserID)
		switch {
		case errors.Is(uErr, store.ErrNotFound):
			writeJSON(w, http.StatusOK, AuthValidateResponse{Valid: false})
			return
		case uErr != nil:
			slog.Error("Auth validate: user store lookup failed",
				"user_id", claims.UserID, "error", uErr)
			writeError(w, http.StatusServiceUnavailable, "store_error",
				"unable to verify user status", nil)
			return
		case u == nil:
			// No user record and no error: treated as not found.
			writeJSON(w, http.StatusOK, AuthValidateResponse{Valid: false})
			return
		case !userAccountActive(u):
			writeJSON(w, http.StatusOK, AuthValidateResponse{Valid: false})
			return
		}
		respEmail = u.Email
		respDisplayName = u.DisplayName
		respRole = u.Role
		if testFixtureRejection(u, s.testIdentities.enabled, s.testIdentities.clock()) != "" {
			// Same test-identity rule as the middleware's row block.
			writeJSON(w, http.StatusOK, AuthValidateResponse{Valid: false})
			return
		}
		if claims.LoginIdentityID != "" {
			binding, bErr := s.store.GetExternalIdentityByID(r.Context(), claims.LoginIdentityID)
			switch {
			case errors.Is(bErr, store.ErrNotFound) || (bErr == nil && (binding == nil || binding.UserID != claims.UserID)):
				writeJSON(w, http.StatusOK, AuthValidateResponse{Valid: false})
				return
			case bErr != nil:
				slog.Error("Auth validate: login identity lookup failed",
					"user_id", claims.UserID, "login_identity_id", claims.LoginIdentityID, "error", bErr)
				writeError(w, http.StatusServiceUnavailable, "store_error",
					"unable to verify login identity", nil)
				return
			}
		}
		// Same session generation rule as the middleware's row block: any
		// difference between the token's claim and the row is not valid.
		if reason := sessionGenerationRefusal(claims.SessionGeneration, u.SessionGeneration); reason != "" {
			logSessionGenerationRefusal(r.Context(), slog.Default(), "auth_validate", claims.UserID, claims.SessionGeneration, u.SessionGeneration, reason)
			writeJSON(w, http.StatusOK, AuthValidateResponse{Valid: false})
			return
		}
		// Same admin-kind rule as the middleware's row block.
		_, reason, kErr := testAdminRowRejection(r.Context(), s.kindForPrincipal,
			func(kind string) bool { return s.testAdminTierEnabled(testAdminKind(kind)) },
			u, claims.Role, s.testIdentities.clock())
		if kErr != nil {
			slog.Error("Auth validate: user kind lookup failed",
				"user_id", claims.UserID, "error", kErr)
			writeError(w, http.StatusServiceUnavailable, "store_error",
				"unable to verify user status", nil)
			return
		}
		if reason != "" {
			writeJSON(w, http.StatusOK, AuthValidateResponse{Valid: false})
			return
		}
	} else if isReservedTestIdentityEmail(claims.Email) {
		// No row to check: a reserved-domain token is not reported valid.
		writeJSON(w, http.StatusOK, AuthValidateResponse{Valid: false})
		return
	}

	var expiresAt *time.Time
	if claims.Expiry != nil {
		t := claims.Expiry.Time()
		expiresAt = &t
	}

	writeJSON(w, http.StatusOK, AuthValidateResponse{
		Valid: true,
		User: &UserResponse{
			ID:          claims.UserID,
			Email:       respEmail,
			DisplayName: respDisplayName,
			Role:        respRole,
		},
		ExpiresAt:  expiresAt,
		TokenType:  string(claims.TokenType),
		ClientType: string(claims.ClientType),
	})
}

// maxAuthLogoutBodyBytes bounds POST /api/v1/auth/logout, a public route
// (RoutePublic) that accepts at most an optional refreshToken JSON object.
const maxAuthLogoutBodyBytes int64 = 4 << 10

// handleAuthLogout handles POST /api/v1/auth/logout.
// In proxy mode, this is a no-op (the proxy owns the session).
func (s *Server) handleAuthLogout(w http.ResponseWriter, r *http.Request) {
	// In proxy mode, the hub does not own the session.
	if s.config.AuthMode == "proxy" {
		writeJSON(w, http.StatusOK, AuthLogoutResponse{Success: true})
		return
	}

	var req AuthLogoutRequest
	if r.Body != nil {
		r.Body = http.MaxBytesReader(w, r.Body, maxAuthLogoutBodyBytes)
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil && isMaxBytesError(err) {
			writeError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "request body exceeds maximum size", nil)
			return
		}
		// Empty or non-JSON body is fine for logout.
	}

	// TODO: In production, add the refresh token to a blacklist
	// For now, just acknowledge the logout

	writeJSON(w, http.StatusOK, AuthLogoutResponse{Success: true})
}

// handleAuthMe handles GET /api/v1/auth/me. Only the credentials the
// user.self.profile catalog operation declares are admitted (an
// interactive session, a dev credential, a user access token, an agent
// JWT and a visitor's federated user credential); any token reads its
// holder's own profile, and a visitor reads its own federated account.
func (s *Server) handleAuthMe(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		MethodNotAllowed(w, http.MethodGet)
		return
	}
	identity := GetIdentityFromContext(r.Context())
	if identity == nil {
		Unauthorized(w)
		return
	}
	token, ok := selfReadCredential(r.Context(), identity, "user.self.profile")
	if !ok {
		refuseSelfReadCredential(w, r, identity, "user")
		return
	}
	credKind, credScope := authMeCredentialMeta(r.Context(), identity, token)
	hubPublicURL := normalizeAuthMePublicURL(s.HubEndpoints().Public)
	// Check for agent identity first — agent tokens don't implement UserIdentity
	// but should still be recognized as authenticated callers.
	if agentIdent := GetAgentIdentityFromContext(r.Context()); agentIdent != nil {
		writeJSON(w, http.StatusOK, UserResponse{
			ID:              agentIdent.ID(),
			DisplayName:     "agent:" + agentIdent.ID(),
			Role:            "agent",
			PrincipalKind:   identity.Type(),
			CredentialKind:  credKind,
			CredentialScope: credScope,
			HubPublicURL:    hubPublicURL,
		})
		return
	}

	user := GetUserIdentityFromContext(r.Context())
	if user == nil {
		Unauthorized(w)
		return
	}

	displayName := user.DisplayName()
	var prefs *store.UserPreferences
	if profile, ok := loadUserProfile(r.Context(), s.store, user.ID()); ok {
		displayName = profile.DisplayName
		prefs = profile.Preferences
	}

	var oauthResource string
	var oauthScopes []string
	if token != nil && token.CredentialKind() == CredentialKindOAuth {
		oauthResource = token.OAuthResource()
		oauthScopes = append([]string(nil), token.ScopedScopes()...)
	}

	var loginIdent *LoginIdentityResponse
	if au, ok := user.(*AuthenticatedUser); ok && (au.LoginIdentityID() != "" || au.LoginEmail() != "" || !au.AuthTime().IsZero()) {
		var authTimePtr *time.Time
		if !au.AuthTime().IsZero() {
			t := au.AuthTime().UTC()
			authTimePtr = &t
		}
		provider := ""
		if au.LoginIdentityID() != "" {
			provider = "google"
		}
		loginIdent = &LoginIdentityResponse{
			ID:           au.LoginIdentityID(),
			Provider:     provider,
			Email:        au.LoginEmail(),
			HostedDomain: au.LoginHostedDomain(),
			AuthTime:     authTimePtr,
		}
	}

	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, UserResponse{
		ID:              user.ID(),
		Email:           user.Email(),
		DisplayName:     displayName,
		Role:            user.Role(),
		ViewAsMember:    authUserViewAsMember(user),
		PrincipalKind:   identity.Type(),
		Preferences:     prefs,
		CredentialKind:  credKind,
		CredentialScope: credScope,
		HubPublicURL:    hubPublicURL,
		OAuthResource:   oauthResource,
		OAuthScopes:     oauthScopes,
		LoginIdentity:   loginIdent,
	})
}

// normalizeAuthMePublicURL normalizes raw to a bare http or https origin
// (scheme://host[:port]) with no userinfo, path, query, or fragment. It
// returns "" when raw is empty or cannot be normalized to an HTTP(S) origin.
func normalizeAuthMePublicURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, ok := urlredact.HostAndPath(raw)
	if !ok || u.Opaque != "" || u.Host == "" || strings.HasSuffix(u.Host, ":") {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	if host == "" || strings.Contains(host, "%") {
		return ""
	}
	if net.ParseIP(host) == nil {
		for i := 0; i < len(host); i++ {
			if !isLowerHostnameByte(host[i]) {
				return ""
			}
		}
	}
	authority := host
	if portStr := u.Port(); portStr != "" {
		port, err := strconv.Atoi(portStr)
		if err != nil || port < 1 || port > 65535 {
			return ""
		}
		authority = net.JoinHostPort(host, strconv.Itoa(port))
	} else if strings.Contains(host, ":") {
		authority = "[" + host + "]"
	}
	return scheme + "://" + authority
}

func isLowerHostnameByte(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '.' || c == '-' || c == '_'
}

// authMeCredentialMeta derives the non-secret credential kind and scope for
// GET /api/v1/auth/me from the authenticated request context and identity.
func authMeCredentialMeta(ctx context.Context, identity Identity, token *ScopedUserIdentity) (kind, scope string) {
	credKind := requestCredentialKind(ctx, identity)
	kind = string(credKind)
	switch credKind {
	case CredentialKindInteractive, CredentialKindDev:
		scope = string(BoundaryKindHub)
	case CredentialKindUAT, CredentialKindOAuth:
		if token != nil {
			b := token.Boundary()
			if b.Valid() {
				switch b.Kind {
				case BoundaryKindHub:
					scope = string(BoundaryKindHub)
				case BoundaryKindProject:
					scope = string(BoundaryKindProject) + ":" + b.ProjectID
				}
			}
		}
	case CredentialKindAgentJWT:
		if agentIdent := GetAgentIdentityFromContext(ctx); agentIdent != nil && agentIdent.ProjectID() != "" {
			scope = string(BoundaryKindProject) + ":" + agentIdent.ProjectID()
		}
	}
	return kind, scope
}

// AdminStatusResponse is the response for GET /api/v1/auth/admin-status.
type AdminStatusResponse struct {
	IsAdmin      bool     `json:"isAdmin"`
	IsSuperAdmin bool     `json:"isSuperAdmin"`
	Permissions  []string `json:"permissions"`
	ViewAsMember bool     `json:"viewAsMember"`
}

// handleAuthAdminStatus handles GET /api/v1/auth/admin-status.
// Returns whether the current user is a hub admin or super admin, along with
// their effective system-scoped permission IDs. isAdmin is true only for hub
// admins and super admins; a member holding system-scoped permissions through
// another role gets isAdmin=false with those permissions listed. The frontend
// decides which admin sections and routes to show from the permissions list.
//
// For a user access token the permissions list holds only the permissions
// the token may use: those its ceiling allows that are eligible for its
// boundary kind, and isAdmin and isSuperAdmin are false. Only the
// credentials the user.self.adminstatus catalog operation declares are
// admitted.
func (s *Server) handleAuthAdminStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		MethodNotAllowed(w, http.MethodGet)
		return
	}

	user := GetUserIdentityFromContext(r.Context())
	if user == nil {
		Unauthorized(w)
		return
	}
	token, ok := selfReadCredential(r.Context(), user, "user.self.adminstatus")
	if !ok {
		refuseSelfReadCredential(w, r, user, "user")
		return
	}

	isSuperAdmin := IsUnscopedLocalPlatformAdmin(user)
	isAdmin := isSuperAdmin

	var perms []string
	if isSuperAdmin {
		// Super-admin has all permissions — populate from registry so the
		// frontend shows all UI elements without a separate code path.
		perms = allPermissionIDs()
	} else if s.authzService != nil {
		// Resolve effective permissions from all system-scoped role bindings
		// for this user. This handles both the built-in hub-admin role and
		// any custom roles with partial permissions.
		effective, err := s.authzService.GetEffectivePermissions(
			r.Context(),
			store.RoleBindingPrincipalUser, user.ID(),
			store.RoleScopeSystem, "",
		)
		if err != nil {
			slog.Error("failed to resolve effective permissions for admin-status",
				"user_id", user.ID(), "error", err)
			InternalError(w)
			return
		}
		perms = effective
		isAdmin = s.authzService.IsSystemAdmin(r.Context(), user.ID()) ||
			s.authzService.IsHubAdmin(r.Context(), user.ID())
	}

	if token != nil {
		perms = filterPermissionsForToken(token, perms)
		// A token reports no admin status: isAdmin and isSuperAdmin
		// describe an unscoped caller.
		isAdmin = false
	}

	// Ensure JSON serializes as [] rather than null when there are no permissions.
	if perms == nil {
		perms = []string{}
	} else {
		sort.Strings(perms)
	}

	writeJSON(w, http.StatusOK, AdminStatusResponse{
		IsAdmin:      isAdmin,
		IsSuperAdmin: isSuperAdmin,
		Permissions:  perms,
		ViewAsMember: authUserViewAsMember(user),
	})
}

// requireSessionCredential enforces the A1 credential caveat: only interactive
// session or dev credentials may perform token-management operations.
//
// The guard uses the CredentialContext recorded by authentication middleware
// (not identity type), so broker-on-behalf-of, federation, UAT, and agent JWT
// credentials are all rejected even when they present a valid UserIdentity.
// An empty or unknown credential kind is also rejected (fail closed).
func requireSessionCredential(ctx context.Context) error {
	// Fail closed: empty, unknown, UAT, agent_jwt, federation, broker.
	if !sessionCredentialAllowed(ctx) {
		return ErrUATCredentialDenied
	}
	return nil
}

// denyTokenManagement logs and writes the standard 403 for a token-management
// request from a non-session credential — exactly the case where a UAT (or
// other non-interactive credential) attempting to manage access tokens would
// show up (plan §3.4, item 4). Token management is session-only with the
// CREDENTIAL_MANAGEMENT reason (session_only_gate.go).
func denyTokenManagement(w http.ResponseWriter, r *http.Request, identity Identity, err error) {
	logAuthzDenial(r, identity, Resource{Type: "user_access_token"}, ActionManage, err.Error())
	writeSessionOnlyDenial(w, ErrCodeForbidden, err.Error(), authzop.ReasonCredentialManagement)
}

// refuseNonSessionCredentialIssuance writes the refusal of a request to the
// credential-issuing endpoint from an authenticated caller that is not a
// user holding an interactive session or dev credential, and reports
// whether it did. The refusal is the same for every such caller, whatever
// its identity type, credential kind (known, unknown or empty) or
// requested target: 403 with the fixed ErrUATCredentialDenied message and
// the CREDENTIAL_MANAGEMENT session-only reason. It reads nothing but the
// request context. A request with no identity is left to the caller (401).
func refuseNonSessionCredentialIssuance(w http.ResponseWriter, r *http.Request) bool {
	identity := GetIdentityFromContext(r.Context())
	if isNilIdentity(identity) {
		return false
	}
	if _, ok := identity.(UserIdentity); ok && sessionCredentialAllowed(r.Context()) {
		return false
	}
	denyTokenManagement(w, r, identity, ErrUATCredentialDenied)
	return true
}

// handleTokens routes user access token requests.
func (s *Server) handleTokens(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		s.handleListTokens(w, r)
	case http.MethodPost:
		s.handleCreateToken(w, r)
	default:
		MethodNotAllowed(w, http.MethodGet, http.MethodPost)
	}
}

// handleTokenByID routes user access token requests by ID.
func (s *Server) handleTokenByID(w http.ResponseWriter, r *http.Request) {
	// Check for /revoke suffix
	path := r.URL.Path
	base := "/api/v1/auth/tokens/"

	remaining := strings.TrimPrefix(path, base)
	if remaining == "" {
		s.handleTokens(w, r)
		return
	}

	// Check for {id}/revoke pattern
	if parts := strings.SplitN(remaining, "/", 2); len(parts) == 2 && parts[1] == "revoke" {
		if r.Method == http.MethodPost {
			s.handleRevokeToken(w, r, parts[0])
		} else {
			MethodNotAllowed(w, http.MethodPost)
		}
		return
	}

	id := remaining

	switch r.Method {
	case http.MethodGet:
		s.handleGetToken(w, r, id)
	case http.MethodDelete:
		s.handleDeleteToken(w, r, id)
	default:
		MethodNotAllowed(w, http.MethodGet, http.MethodDelete)
	}
}

// handleListTokens handles GET /api/v1/auth/tokens.
func (s *Server) handleListTokens(w http.ResponseWriter, r *http.Request) {
	user := GetUserIdentityFromContext(r.Context())
	if user == nil {
		Unauthorized(w)
		return
	}

	// B4/A1: Credential caveat — only session/dev credentials may manage tokens.
	if err := requireSessionCredential(r.Context()); err != nil {
		denyTokenManagement(w, r, user, err)
		return
	}

	tokens, err := s.uatService.ListTokens(r.Context(), user.ID())
	if err != nil {
		InternalError(w)
		return
	}

	items := make([]TokenResponse, 0, len(tokens))
	for _, t := range tokens {
		items = append(items, tokenToResponse(t))
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{"items": items})
}

// handleCreateToken handles POST /api/v1/auth/tokens.
func (s *Server) handleCreateToken(w http.ResponseWriter, r *http.Request) {
	if isNilIdentity(GetIdentityFromContext(r.Context())) {
		Unauthorized(w)
		return
	}

	// B4/A1: Credential caveat — only session/dev credentials of a user may
	// create tokens. Every other authenticated caller gets one refusal,
	// before the body is read or any target is resolved.
	if refuseNonSessionCredentialIssuance(w, r) {
		return
	}
	// Non-nil: refuseNonSessionCredentialIssuance admitted only a user.
	user := GetUserIdentityFromContext(r.Context())

	var req TokenCreateRequest
	if err := readJSON(r, &req); err != nil {
		BadRequest(w, "invalid request body")
		return
	}

	boundary, err := tokenCreateBoundary(req)
	if err != nil {
		writeTokenBoundaryError(w, err)
		return
	}
	resolvedBoundary, _ := resolveTokenBoundary(boundary, req.ProjectID)

	key, token, err := s.uatService.CreateTokenWithParams(r.Context(), CreateTokenParams{
		UserID: user.ID(), Name: req.Name, Boundary: boundary, ProjectID: req.ProjectID, Scopes: req.Scopes, ExpiresAt: req.ExpiresAt,
		Metadata: TokenMetadata{Purpose: req.Purpose, Labels: req.Labels},
	})
	if err != nil {
		var metadataErr *ErrInvalidUATMetadata
		switch {
		case errors.Is(err, ErrUATLimitExceeded):
			writeError(w, http.StatusConflict, "limit_exceeded", err.Error(), nil)
		case errors.Is(err, ErrInvalidUATScope):
			ValidationError(w, err.Error(), nil)
		case errors.Is(err, ErrUATExpiryTooLong):
			ValidationError(w, err.Error(), nil)
		case errors.Is(err, ErrUATExpiryPast):
			ValidationError(w, err.Error(), nil)
		case errors.Is(err, ErrUATNameRequired):
			ValidationError(w, err.Error(), nil)
		case errors.Is(err, ErrUATBoundaryRequired), errors.Is(err, ErrUATBoundaryInvalid):
			writeTokenBoundaryError(w, err)
		case errors.Is(err, ErrUATScopeEmpty):
			ValidationError(w, err.Error(), nil)
		case errors.Is(err, ErrUATScopeViolation):
			msg := err.Error()
			var details map[string]interface{}
			var violation *UATScopeViolationError
			if errors.As(err, &violation) {
				details = map[string]interface{}{
					"selector": violation.Selector,
					"reason":   string(violation.Reason),
				}
				if violation.Reason == MintDenialFlatRoleInsufficient &&
					resolvedBoundary.Kind == BoundaryKindProject &&
					isHubOrSystemAdmin(r.Context(), s.authzService, user.ID()) {
					if member, _, mErr := s.authzService.ProjectMembershipEvidence(r.Context(), principalContextForIdentity(user), resolvedBoundary.ProjectID); mErr == nil && !member {
						msg = fmt.Sprintf("%s; %s", msg, uatAdminProjectRoleHint)
					}
				}
			}
			writeError(w, http.StatusForbidden, "scope_violation", msg, details)
		case errors.Is(err, ErrUATProjectForbidden):
			msg := "forbidden"
			if resolvedBoundary.Kind == BoundaryKindProject && isHubOrSystemAdmin(r.Context(), s.authzService, user.ID()) {
				msg = "forbidden: " + uatAdminProjectRoleHint
			}
			writeError(w, http.StatusForbidden, ErrCodeForbidden, msg, nil)
		case errors.Is(err, ErrUATTestIdentityDenied):
			writeError(w, http.StatusForbidden, ErrCodeForbidden, err.Error(),
				map[string]interface{}{"reason": "test_identity_cannot_create_tokens"})
		case errors.As(err, &metadataErr):
			// E.1: bounded metadata validation failure. The error message
			// names the field/rule only; it never echoes the offending
			// value (see ErrInvalidUATMetadata).
			ValidationError(w, err.Error(), nil)
		default:
			InternalError(w)
		}
		return
	}

	writeJSON(w, http.StatusCreated, TokenCreateResponse{
		Token:       key,
		AccessToken: tokenResponsePtr(token),
	})
}

// handleGetToken handles GET /api/v1/auth/tokens/{id}.
func (s *Server) handleGetToken(w http.ResponseWriter, r *http.Request, id string) {
	user := GetUserIdentityFromContext(r.Context())
	if user == nil {
		Unauthorized(w)
		return
	}

	// B4/A1: Credential caveat — only session/dev credentials may manage tokens.
	if err := requireSessionCredential(r.Context()); err != nil {
		denyTokenManagement(w, r, user, err)
		return
	}

	token, err := s.uatService.GetToken(r.Context(), user.ID(), id)
	if err != nil {
		NotFound(w, "access token")
		return
	}

	resp := tokenToResponse(*token)
	writeJSON(w, http.StatusOK, resp)
}

// handleRevokeToken handles POST /api/v1/auth/tokens/{id}/revoke.
func (s *Server) handleRevokeToken(w http.ResponseWriter, r *http.Request, id string) {
	user := GetUserIdentityFromContext(r.Context())
	if user == nil {
		Unauthorized(w)
		return
	}

	// B4/A1: Credential caveat — only session/dev credentials may manage tokens.
	if err := requireSessionCredential(r.Context()); err != nil {
		denyTokenManagement(w, r, user, err)
		return
	}

	if err := s.uatService.RevokeToken(r.Context(), user.ID(), id); err != nil {
		NotFound(w, "access token")
		return
	}
	s.publishConduitAuthzChanged(conduitAuthzMatch{UserID: user.ID()})

	// Audit is now atomic inside the service (B3/G4).
	w.WriteHeader(http.StatusNoContent)
}

// handleDeleteToken handles DELETE /api/v1/auth/tokens/{id}.
func (s *Server) handleDeleteToken(w http.ResponseWriter, r *http.Request, id string) {
	user := GetUserIdentityFromContext(r.Context())
	if user == nil {
		Unauthorized(w)
		return
	}

	// B4/A1: Credential caveat — only session/dev credentials may manage tokens.
	if err := requireSessionCredential(r.Context()); err != nil {
		denyTokenManagement(w, r, user, err)
		return
	}

	if err := s.uatService.DeleteToken(r.Context(), user.ID(), id); err != nil {
		NotFound(w, "access token")
		return
	}
	s.publishConduitAuthzChanged(conduitAuthzMatch{UserID: user.ID()})

	// Audit is now atomic inside the service (B3/G4).
	w.WriteHeader(http.StatusNoContent)
}

func tokenToResponse(t store.UserAccessToken) TokenResponse {
	resp := TokenResponse{
		ID:        t.ID,
		Name:      t.Name,
		Prefix:    t.Prefix,
		Boundary:  TokenBoundaryResponse{Kind: t.BoundaryKind, ProjectID: t.ProjectID},
		ProjectID: t.ProjectID,
		Scopes:    t.Scopes,
		Revoked:   t.Revoked,
		ExpiresAt: t.ExpiresAt,
		LastUsed:  t.LastUsed,
		Created:   t.Created,
	}
	// E.1 descriptive credential metadata.
	if t.Purpose != nil {
		resp.Purpose = *t.Purpose
	}
	if len(t.Labels) > 0 {
		resp.Labels = t.Labels
	}
	return resp
}

// uatAdminProjectRoleHint is included in project-token 403 responses for Hub
// admins who lack an explicit project-scoped role binding.
const uatAdminProjectRoleHint = "add yourself a project role to create a token for this project"

// isHubOrSystemAdmin reports whether userID holds an active system-scoped
// super-admin or hub-admin role binding. Returns false on nil authz or lookup
// failure (fail closed).
func isHubOrSystemAdmin(ctx context.Context, authz *AuthzService, userID string) bool {
	if authz == nil || userID == "" {
		return false
	}
	return authz.IsSystemAdmin(ctx, userID) || authz.IsHubAdmin(ctx, userID)
}

// tokenCreateBoundary returns the explicit boundary named by req, or the
// zero boundary when req uses only the project ID shorthand. A boundary
// object without a kind is rejected. CreateTokenWithParams applies the
// remaining rules (a request naming no boundary, a blank project ID in
// either form, disagreeing forms, invalid boundaries).
func tokenCreateBoundary(req TokenCreateRequest) (TokenBoundary, error) {
	if req.Boundary == nil {
		return TokenBoundary{}, nil
	}
	if req.Boundary.Kind == "" {
		return TokenBoundary{}, ErrUATBoundaryInvalid
	}
	return TokenBoundary{Kind: BoundaryKind(req.Boundary.Kind), ProjectID: req.Boundary.ProjectID}, nil
}

// writeTokenBoundaryError writes the 400 response for a token request
// whose boundary is missing or invalid.
func writeTokenBoundaryError(w http.ResponseWriter, err error) {
	reason := "boundary_invalid"
	if errors.Is(err, ErrUATBoundaryRequired) {
		reason = "boundary_required"
	}
	ValidationError(w, err.Error(), map[string]interface{}{"field": "boundary", "reason": reason})
}

func tokenResponsePtr(t *store.UserAccessToken) *TokenResponse {
	resp := tokenToResponse(*t)
	return &resp
}

// handleCLIAuthAuthorize handles POST /api/v1/auth/cli/authorize.
// This endpoint generates an OAuth authorization URL for CLI login.
func (s *Server) handleCLIAuthAuthorize(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		MethodNotAllowed(w, http.MethodPost)
		return
	}

	var req CLIAuthAuthorizeRequest
	if err := readJSON(r, &req); err != nil {
		BadRequest(w, "invalid request body")
		return
	}

	// Validate required fields
	if req.CallbackURL == "" || req.State == "" {
		ValidationError(w, "missing required fields", map[string]interface{}{
			"required": []string{"callbackUrl", "state"},
		})
		return
	}

	// Default provider if not specified
	provider := req.Provider
	if provider == "" {
		if s.oauthService != nil {
			provider = s.oauthService.DefaultProviderForClient(OAuthClientTypeCLI)
		} else {
			provider = "google"
		}
	}

	// Check if OAuth service is configured
	if s.oauthService == nil {
		if s.config.Debug {
			slog.Debug("CLI auth authorize request failed: OAuth service is nil", "provider", provider)
			slog.Debug("Check environment variables SCION_SERVER_OAUTH_CLI_*_CLIENTID/CLIENTSECRET")
		}
		writeError(w, http.StatusNotImplemented, "not_implemented",
			"OAuth is not configured on this server", nil)
		return
	}

	// Check if the requested provider is configured for CLI
	if !s.oauthService.IsProviderConfiguredForClient(OAuthClientTypeCLI, provider) {
		writeError(w, http.StatusBadRequest, ErrCodeValidationError,
			"OAuth provider not configured for CLI: "+provider, nil)
		return
	}

	// Generate authorization URL using CLI OAuth client
	authURL, err := s.oauthService.GetAuthorizationURLForClient(OAuthClientTypeCLI, provider, req.CallbackURL, req.State)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "oauth_error",
			"failed to generate authorization URL: "+err.Error(), nil)
		return
	}

	writeJSON(w, http.StatusOK, CLIAuthAuthorizeResponse{
		URL: authURL,
	})
}

// handleCLIAuthProviders handles GET /api/v1/auth/providers.
// This endpoint returns configured OAuth providers for a given client type.
func (s *Server) handleCLIAuthProviders(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		MethodNotAllowed(w, http.MethodGet)
		return
	}

	clientTypeParam := strings.TrimSpace(r.URL.Query().Get("clientType"))
	if clientTypeParam == "" {
		ValidationError(w, "missing required query parameter: clientType", map[string]interface{}{
			"required": []string{"clientType"},
		})
		return
	}

	var clientType OAuthClientType
	switch clientTypeParam {
	case string(OAuthClientTypeWeb):
		clientType = OAuthClientTypeWeb
	case string(OAuthClientTypeCLI):
		clientType = OAuthClientTypeCLI
	case string(OAuthClientTypeDevice):
		clientType = OAuthClientTypeDevice
	default:
		ValidationError(w, "invalid clientType", map[string]interface{}{
			"allowed": []string{string(OAuthClientTypeWeb), string(OAuthClientTypeCLI), string(OAuthClientTypeDevice)},
		})
		return
	}

	resp := CLIAuthProvidersResponse{
		ClientType: clientTypeParam,
		Providers:  []string{},
	}
	// In proxy mode, no OAuth providers are available.
	if s.config.AuthMode != "proxy" && s.oauthService != nil {
		resp.Providers = s.oauthService.ConfiguredProvidersForClient(clientType)
	}

	writeJSON(w, http.StatusOK, resp)
}

// handleCLIAuthToken handles POST /api/v1/auth/cli/token.
// This endpoint exchanges an OAuth authorization code for Hub tokens.
func (s *Server) handleCLIAuthToken(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		MethodNotAllowed(w, http.MethodPost)
		return
	}

	var req CLIAuthTokenRequest
	if err := readJSON(r, &req); err != nil {
		BadRequest(w, "invalid request body")
		return
	}

	// Validate required fields
	if req.Code == "" || req.CallbackURL == "" {
		ValidationError(w, "missing required fields", map[string]interface{}{
			"required": []string{"code", "callbackUrl"},
		})
		return
	}

	// Default provider if not specified
	provider := req.Provider
	if provider == "" {
		if s.oauthService != nil {
			provider = s.oauthService.DefaultProviderForClient(OAuthClientTypeCLI)
		} else {
			provider = "google"
		}
	}

	// Check if OAuth service is configured
	if s.oauthService == nil {
		if s.config.Debug {
			slog.Debug("CLI auth token exchange failed: OAuth service is nil", "provider", provider)
		}
		writeError(w, http.StatusNotImplemented, "not_implemented",
			"OAuth is not configured on this server", nil)
		return
	}

	// Exchange code for user info using CLI OAuth client
	ctx := r.Context()
	userInfo, err := s.oauthService.ExchangeCodeForClient(ctx, OAuthClientTypeCLI, provider, req.Code, req.CallbackURL)
	if err != nil {
		slog.Error("CLI OAuth code exchange failed", "provider", provider, "error", err)
		writeError(w, http.StatusBadRequest, "oauth_error",
			"failed to exchange authorization code", nil)
		return
	}

	// Provision user (subject-first for Google OAuth when hub.multi_identity is
	// enabled, email fallback otherwise)
	user, binding, err := provisionInteractiveOAuthUser(ctx, s, userInfo)
	if err != nil {
		if writeInteractiveOAuthProvisionError(w, err) {
			return
		}
		InternalError(w)
		return
	}

	// Generate Hub tokens (CLI type for longer duration)
	if s.userTokenService == nil {
		InternalError(w)
		return
	}

	loginID, loginEmail, loginHD := loginIdentityFieldsFromBinding(binding, userInfo.Email)
	accessToken, refreshToken, expiresIn, err := s.userTokenService.MintTokenPair(UserTokenSubject{
		UserID:            user.ID,
		Email:             user.Email,
		DisplayName:       user.DisplayName,
		Role:              user.Role,
		SessionGeneration: user.SessionGeneration,
		ClientType:        ClientTypeCLI,
		LoginIdentityID:   loginID,
		LoginEmail:        loginEmail,
		LoginHostedDomain: loginHD,
		AuthTime:          time.Now().UTC().Unix(),
	})
	if err != nil {
		InternalError(w)
		return
	}

	writeJSON(w, http.StatusOK, CLIAuthTokenResponse{
		AccessToken:  accessToken,
		RefreshToken: refreshToken,
		ExpiresIn:    expiresIn,
		User: &UserResponse{
			ID:          user.ID,
			Email:       user.Email,
			DisplayName: user.DisplayName,
			Role:        user.Role,
			AvatarURL:   user.AvatarURL,
		},
	})
}

// CLIDeviceAuthorizeRequest is the request body for /api/v1/auth/cli/device.
type CLIDeviceAuthorizeRequest struct {
	Provider string `json:"provider,omitempty"`
}

// CLIDeviceAuthorizeResponse is the response for /api/v1/auth/cli/device.
type CLIDeviceAuthorizeResponse struct {
	DeviceCode              string `json:"deviceCode"`
	UserCode                string `json:"userCode"`
	VerificationURL         string `json:"verificationUrl"`
	VerificationURLComplete string `json:"verificationUrlComplete,omitempty"`
	ExpiresIn               int    `json:"expiresIn"`
	Interval                int    `json:"interval"`
}

// CLIDeviceTokenRequest is the request body for /api/v1/auth/cli/device/token.
type CLIDeviceTokenRequest struct {
	DeviceCode string `json:"deviceCode"`
	Provider   string `json:"provider,omitempty"`
}

// CLIDeviceTokenResponse is the response for /api/v1/auth/cli/device/token.
type CLIDeviceTokenResponse struct {
	// Pending/error states:
	Status   string `json:"status,omitempty"`
	Interval int    `json:"interval,omitempty"`
	// Success (same shape as CLIAuthTokenResponse):
	AccessToken  string        `json:"accessToken,omitempty"`
	RefreshToken string        `json:"refreshToken,omitempty"`
	ExpiresIn    int64         `json:"expiresIn,omitempty"`
	User         *UserResponse `json:"user,omitempty"`
}

// handleCLIDeviceAuthorize handles POST /api/v1/auth/cli/device.
// This endpoint initiates the device authorization flow.
func (s *Server) handleCLIDeviceAuthorize(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		MethodNotAllowed(w, http.MethodPost)
		return
	}

	var req CLIDeviceAuthorizeRequest
	if err := readJSON(r, &req); err != nil {
		BadRequest(w, "invalid request body")
		return
	}

	provider := req.Provider
	if provider == "" {
		if s.oauthService != nil {
			provider = s.oauthService.DefaultProviderForClient(OAuthClientTypeDevice)
		} else {
			provider = "google"
		}
	}

	if s.oauthService == nil {
		writeError(w, http.StatusNotImplemented, "not_implemented",
			"OAuth is not configured on this server", nil)
		return
	}

	if !s.oauthService.IsProviderConfiguredForClient(OAuthClientTypeDevice, provider) {
		writeError(w, http.StatusBadRequest, ErrCodeValidationError,
			"OAuth provider not configured for device flow: "+provider, nil)
		return
	}

	codeResp, err := s.oauthService.RequestDeviceCode(r.Context(), OAuthClientTypeDevice, provider)
	if err != nil {
		slog.Error("Device code request failed", "provider", provider, "error", err)
		writeError(w, http.StatusInternalServerError, "oauth_error",
			"failed to request device code", nil)
		return
	}

	writeJSON(w, http.StatusOK, CLIDeviceAuthorizeResponse{
		DeviceCode:              codeResp.DeviceCode,
		UserCode:                codeResp.UserCode,
		VerificationURL:         codeResp.VerificationURI,
		VerificationURLComplete: codeResp.VerificationURIComplete,
		ExpiresIn:               codeResp.ExpiresIn,
		Interval:                codeResp.Interval,
	})
}

// handleCLIDeviceToken handles POST /api/v1/auth/cli/device/token.
// This endpoint polls for the device authorization result.
func (s *Server) handleCLIDeviceToken(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		MethodNotAllowed(w, http.MethodPost)
		return
	}

	var req CLIDeviceTokenRequest
	if err := readJSON(r, &req); err != nil {
		BadRequest(w, "invalid request body")
		return
	}

	if req.DeviceCode == "" {
		ValidationError(w, "missing required field: deviceCode", nil)
		return
	}

	provider := req.Provider
	if provider == "" {
		if s.oauthService != nil {
			provider = s.oauthService.DefaultProviderForClient(OAuthClientTypeDevice)
		} else {
			provider = "google"
		}
	}

	if s.oauthService == nil {
		writeError(w, http.StatusNotImplemented, "not_implemented",
			"OAuth is not configured on this server", nil)
		return
	}

	ctx := r.Context()
	tokenResp, err := s.oauthService.PollDeviceToken(ctx, OAuthClientTypeDevice, provider, req.DeviceCode)
	if err != nil {
		// Check if it's a device auth error (pending, slow_down, expired)
		if authErr, ok := err.(*DeviceAuthError); ok {
			switch authErr.Code {
			case "authorization_pending":
				writeJSON(w, http.StatusAccepted, CLIDeviceTokenResponse{
					Status: "authorization_pending",
				})
				return
			case "expired_token":
				writeJSON(w, http.StatusGone, CLIDeviceTokenResponse{
					Status: "expired_token",
				})
				return
			case "slow_down":
				writeJSON(w, http.StatusTooManyRequests, CLIDeviceTokenResponse{
					Status:   "slow_down",
					Interval: authErr.Interval,
				})
				return
			}
		}
		slog.Error("Device token poll failed", "provider", provider, "error", err)
		writeError(w, http.StatusBadRequest, "oauth_error",
			"failed to poll device token", nil)
		return
	}

	// Success — get user info from provider and complete login
	userInfo, err := s.getDeviceFlowUserInfo(ctx, provider, tokenResp.AccessToken)
	if err != nil {
		slog.Error("Failed to get user info from device flow token", "provider", provider, "error", err)
		writeError(w, http.StatusInternalServerError, "oauth_error",
			"failed to get user info", nil)
		return
	}

	s.completeOAuthLogin(w, r, userInfo)
}

// getDeviceFlowUserInfo retrieves user info from the provider using an access token.
func (s *Server) getDeviceFlowUserInfo(ctx context.Context, provider, accessToken string) (*OAuthUserInfo, error) {
	switch provider {
	case "google":
		return s.oauthService.getGoogleUserInfo(ctx, accessToken)
	case "github":
		return s.oauthService.getGitHubUserInfo(ctx, accessToken)
	default:
		return nil, fmt.Errorf("unsupported provider: %s", provider)
	}
}

// completeOAuthLogin is the shared logic for completing an OAuth login
// after user info has been obtained from the provider.
func (s *Server) completeOAuthLogin(w http.ResponseWriter, r *http.Request, userInfo *OAuthUserInfo) {
	ctx := r.Context()

	// Provision user (subject-first for Google OAuth when hub.multi_identity is
	// enabled, email fallback otherwise)
	user, binding, err := provisionInteractiveOAuthUser(ctx, s, userInfo)
	if err != nil {
		if writeInteractiveOAuthProvisionError(w, err) {
			return
		}
		InternalError(w)
		return
	}

	// Generate Hub tokens (CLI type for longer duration)
	if s.userTokenService == nil {
		InternalError(w)
		return
	}

	loginID, loginEmail, loginHD := loginIdentityFieldsFromBinding(binding, userInfo.Email)
	accessToken, refreshToken, expiresIn, err := s.userTokenService.MintTokenPair(UserTokenSubject{
		UserID:            user.ID,
		Email:             user.Email,
		DisplayName:       user.DisplayName,
		Role:              user.Role,
		SessionGeneration: user.SessionGeneration,
		ClientType:        ClientTypeCLI,
		LoginIdentityID:   loginID,
		LoginEmail:        loginEmail,
		LoginHostedDomain: loginHD,
		AuthTime:          time.Now().UTC().Unix(),
	})
	if err != nil {
		InternalError(w)
		return
	}

	writeJSON(w, http.StatusOK, CLIAuthTokenResponse{
		AccessToken:  accessToken,
		RefreshToken: refreshToken,
		ExpiresIn:    expiresIn,
		User: &UserResponse{
			ID:          user.ID,
			Email:       user.Email,
			DisplayName: user.DisplayName,
			Role:        user.Role,
			AvatarURL:   user.AvatarURL,
		},
	})
}

// ErrUserSuspended is returned by provisionUser when the user's account is suspended.
var ErrUserSuspended = errors.New("user account is suspended")

// provisionUser authorizes the external user, then finds or creates the
// corresponding store.User. It returns ErrAccessDenied when the email is not
// authorized, or ErrUserSuspended when the user is suspended.
// On success it also ensures hub-members group membership.
func (s *Server) provisionUser(ctx context.Context, info *ExternalUserInfo) (*store.User, error) {
	// The hub does not create or authenticate user accounts for a transport
	// identity (its configured transport service account or a proxy driver
	// principal). Checked before authorization and
	// before find-or-create so this covers both a brand-new identity and an
	// already-existing user row for that email.
	if s.isTransportIdentity(info.Email) {
		return nil, ErrAccessDenied
	}
	// The reserved test-identity domain is created only by the issuance
	// endpoint and authenticates only through its own hub-issued token.
	// Checked before find-or-create, like the check above, so it refuses
	// both a new identity and an existing test-fixture row.
	if isReservedTestIdentityEmail(info.Email) {
		return nil, ErrAccessDenied
	}

	// Authorization check
	if denial := s.signInDenial(ctx, info.Email); denial != "" {
		LogInviteAuditFailure(ctx, s.auditLogger, InviteAuditLoginDenied, info.Email,
			signInDenialAuditReason(denial, s.UserAccessMode()))
		if denial == signInDeniedInviteOnly {
			return nil, ErrInviteRequired
		}
		return nil, ErrAccessDenied
	}

	// Find or create user
	user, err := s.store.GetUserByEmail(ctx, info.Email)
	if err != nil {
		// Create new user
		user = &store.User{
			ID:          generateID(),
			Email:       info.Email,
			DisplayName: info.DisplayName,
			AvatarURL:   sanitizeAvatarURL(info.AvatarURL),
			Role:        s.getUserRole(ctx, info.Email, "", ""),
			Status:      "active",
			Created:     time.Now(),
			LastLogin:   time.Now(),
		}
		if err := s.store.CreateUser(ctx, user); err != nil {
			return nil, fmt.Errorf("create user: %w", err)
		}
		// Cold-start fix: when a new user is provisioned as admin,
		// immediately create the system-scoped super-admin RoleBinding.
		// ReconcileSuperAdminBindings already ran at startup against an
		// empty store and won't run again until the next restart.
		if user.Role == "admin" {
			s.ensureSuperAdminBinding(ctx, user.ID)
		}
		// Apply initial default role grants (built-in or custom) now, so the
		// user's first request already has the right hub permissions.
		// Best-effort: a grant write failure degrades the session but must not
		// fail the login; the startup backfill repairs built-in grants.
		if err := applyDefaultUserRoleGrants(ctx, s.store, user.ID, user.Role, s.DefaultUserRole(), s.CustomDefaultRoleEnabled()); err != nil {
			slog.Warn("failed to apply default user role grants on login", "user_id", user.ID, "role", user.Role, "error", err)
		}
		return user, nil
	}

	// Existing record: apply the same live sign-in policy and account-state
	// handling every sign-in path shares (see applyLiveSignInPolicy in
	// sign_in_policy.go). The sign-in policy was already checked above for
	// both branches of this function, so preAuthorized=true here — the
	// helper still enforces suspension unconditionally.
	user, err = applyLiveSignInPolicy(ctx, s.signInPolicyDeps(), user, info.DisplayName, info.AvatarURL, true, signInPolicyPersistOpts{AlwaysPersist: true})
	if err != nil {
		return nil, err
	}
	return user, nil
}

// signInPolicyDeps returns the applyLiveSignInPolicy callbacks backed by
// this Server's config and store. Used by provisionUser for the
// existing-record case; kept faithful to provisionUser's pre-refactor
// inline logic field for field.
func (s *Server) signInPolicyDeps() signInPolicyDeps {
	return signInPolicyDeps{
		authorize:    s.isUserAuthorized,
		signInDenial: s.signInDenial,
		activationRole: func(ctx context.Context, email, currentRole, userID string) string {
			// The stored role on an invited row is a placeholder (invites
			// carry no role), so evaluate as a brand-new user: admin if in
			// admin_emails, otherwise the current default_user_role. The one
			// carve-out is a pending invite that was already promoted
			// through the admin UI; keep that admin.
			activation := ""
			uiPromoted := currentRole == store.UserRoleAdmin && hasUIPromotedBinding(ctx, s.store, userID)
			if uiPromoted {
				activation = currentRole
			}
			if s.experimentEnabled(experiments.HubMultiIdentity) {
				emails, complete := collectVerifiedUserEmails(ctx, s.store, userID, email)
				return determineUserRoleForEmails(emails, s.AdminEmails(), activation, s.demotionSafe.Load() && complete, uiPromoted, s.DefaultUserRole())
			}
			return determineUserRole(email, s.AdminEmails(), activation, s.demotionSafe.Load(), uiPromoted, s.DefaultUserRole())
		},
		roleFor: func(ctx context.Context, email, currentRole, userID string) string {
			// Re-evaluate admin status on every sign-in.
			// D11-fix2: when demotion actually happens (admin → non-admin),
			// also delete the super-admin binding so IsSystemAdmin
			// immediately agrees with IsUnscopedLocalPlatformAdmin. The
			// empty-list guard is inherited: determineUserRole refuses to
			// demote when AdminEmails is nil/empty.
			return s.getUserRole(ctx, email, currentRole, userID)
		},
		withTx:                  s.store.WithTx,
		UpdateUser:              s.store.UpdateUser,
		ensureSuperAdminBinding: s.ensureSuperAdminBinding,
		deleteSuperAdminBinding: s.deleteSuperAdminBinding,
		syncGrants: func(ctx context.Context, userID, role string) error {
			err := syncHubRoleGrants(ctx, s.store, userID, role, store.SystemReconcileCreatedBy)
			if err == nil {
				s.InvalidatePooledGroupCacheForUser(userID)
			}
			return err
		},
		applyDefaultGrants: func(ctx context.Context, userID, role string) error {
			return applyDefaultUserRoleGrants(ctx, s.store, userID, role, s.DefaultUserRole(), s.CustomDefaultRoleEnabled())
		},
		auditActivated: func(ctx context.Context, email, userID string) {
			LogInviteAudit(ctx, s.auditLogger, InviteAuditUserActivated, email, "", userID, email, nil)
		},
		// auditDenied records the denial code the decision returned (see
		// signInDenial above), mapped the same way provisionUser maps it.
		// provisionUser calls the helper with preAuthorized=true, so this
		// only fires from a caller (the resolver) that passes
		// preAuthorized=false and fails the authorize check — provisionUser
		// itself already audited its denial before ever reaching the helper,
		// so there is no double-audit for that path.
		//
		// Volume note: the external-bearer path validates a cached credential
		// on every request, so a token that keeps failing the sign-in policy
		// writes one denial record per request for as long as the caller
		// keeps presenting it. That is accepted deliberately: a policy
		// denial is exactly the kind of event the audit trail exists to
		// capture, an unauthorized caller retrying is expected to stop or be
		// blocked at a layer above this one, and de-duplicating here would
		// mean dropping legitimate repeat-denial records.
		auditDenied: func(ctx context.Context, email, denial string) {
			LogInviteAuditFailure(ctx, s.auditLogger, InviteAuditLoginDenied, email,
				signInDenialAuditReason(denial, s.UserAccessMode()))
		},
	}
}

// generateID generates a new UUID.
func generateID() string {
	return uuid.New().String()
}

// isUserAuthorized checks whether a user is permitted to log in based on
// admin_emails, authorized_domains, and user_access_mode (allow list).
func (s *Server) isUserAuthorized(ctx context.Context, email string) bool {
	return s.signInDenial(ctx, email) == ""
}

// signInDenial returns "" when the user may sign in, otherwise the
// sign-in denial error code (see checkSignInDenial).
func (s *Server) signInDenial(ctx context.Context, email string) string {
	return checkSignInDenial(ctx, email, s.AuthorizedDomains(), s.AdminEmails(), s.UserAccessMode(), s.store)
}

// checkUserAuthorized is a package-level authorization check used by both
// Server and WebServer to enforce admin bypass, domain, and access mode rules.
func checkUserAuthorized(ctx context.Context, email string, authorizedDomains, adminEmails []string, accessMode string, st store.Store) bool {
	return checkSignInDenial(ctx, email, authorizedDomains, adminEmails, accessMode, st) == ""
}

// checkSignInDenial applies the same rules as checkUserAuthorized and
// returns "" when the user is allowed, or the denial error code:
// signInDeniedDomain when the email domain is not allowed, or
// signInDeniedInviteOnly when the hub is invite-only and the email has
// no invite or active account.
func checkSignInDenial(ctx context.Context, email string, authorizedDomains, adminEmails []string, accessMode string, st store.Store) string {
	emailLower := strings.ToLower(email)

	// Admin emails always bypass all checks
	for _, admin := range adminEmails {
		if strings.ToLower(admin) == emailLower {
			return ""
		}
	}

	// Domain check (applies when authorized_domains is configured)
	if len(authorizedDomains) > 0 {
		if !isEmailInDomains(emailLower, authorizedDomains) {
			return signInDeniedDomain
		}
	}

	// Access mode check
	switch accessMode {
	case "invite_only":
		if st == nil {
			slog.Error("user authorization check failed: store is nil")
			return signInDeniedInviteOnly
		}
		found, err := st.IsUserInvitedOrActive(ctx, emailLower)
		if err != nil {
			slog.Error("user authorization check failed", "error", err)
			return signInDeniedInviteOnly
		}
		if !found {
			return signInDeniedInviteOnly
		}
		return ""
	case "domain_restricted":
		if len(authorizedDomains) == 0 {
			slog.Warn("user_access_mode is domain_restricted but no authorized_domains configured; all users will be blocked")
			return signInDeniedDomain
		}
		return ""
	default: // "open" or empty
		return ""
	}
}

// isEmailInDomains checks if the email's domain matches any authorized domain.
func isEmailInDomains(emailLower string, authorizedDomains []string) bool {
	atIndex := strings.LastIndex(emailLower, "@")
	if atIndex == -1 {
		return false
	}
	domain := emailLower[atIndex+1:]

	for _, authorized := range authorizedDomains {
		authorizedLower := strings.ToLower(authorized)
		if authorizedLower == domain {
			return true
		}
		if strings.HasPrefix(authorizedLower, "*.") {
			suffix := authorizedLower[1:]
			if strings.HasSuffix(domain, suffix) {
				return true
			}
		}
	}
	return false
}

// determineUserRole returns the role for a user based on their email and the
// role they currently hold.
//
// The adminEmails config list is the sole authority for the "admin" role:
//   - Present in adminEmails → always "admin" (promotion).
//   - Absent from adminEmails AND currentRole is "admin" → demoted to
//     defaultRole (D11: removal from AdminEmails is no longer a no-op).
//   - Absent from adminEmails AND currentRole is anything else → preserved
//     verbatim (including "viewer" and any role added in future).
//   - No stored role (new user) → defaultRole (from config; defaults to "member").
//
// This function intentionally does NOT demote non-admin roles: a "viewer" set
// through the admin UI stays "viewer". Only the "admin" role is owned by
// config; all other roles are owned by the database.
//
// demotionSafe gates whether demotion is permitted: it is set to true by the
// startup reconciler only when the intended admin set is non-empty. When false
// (reconciler refused demotions, never ran, or errored), login-time demotion
// is blocked to prevent one-at-a-time admin loss through the interactive path.
//
// currentRole is the user's role as stored in the database; pass "" for a user
// that does not exist yet.
//
// defaultRole is the configured default role for new users (from
// auth.default_user_role). Only "member" and "viewer" are accepted; any other
// value (including "admin") falls back to "member".
func determineUserRole(email string, adminEmails []string, currentRole string, demotionSafe bool, isUIPromoted bool, defaultRole string) string {
	return determineUserRoleForEmails([]string{email}, adminEmails, currentRole, demotionSafe, isUIPromoted, defaultRole)
}

// determineUserRoleForEmails evaluates determineUserRole across all verified
// emails belonging to a user profile (D1 = profile-wide-admin). Non-human GCP
// service accounts (*.gserviceaccount.com) are never eligible for admin_emails
// role promotion.
func determineUserRoleForEmails(emails []string, adminEmails []string, currentRole string, demotionSafe bool, isUIPromoted bool, defaultRole string) string {
	for _, email := range emails {
		if email == "" || isServiceAccountDomainEmail(email) {
			continue
		}
		emailLower := strings.ToLower(email)
		for _, adminEmail := range adminEmails {
			if strings.ToLower(adminEmail) == emailLower {
				return "admin"
			}
		}
	}
	// D11: if the user currently holds "admin" but is no longer in adminEmails,
	// demote to defaultRole. The admin role is owned by config, not by the
	// store. Using defaultRole ensures that when the org configures "viewer"
	// as default, a demoted admin does not land at a higher privilege than
	// new users would receive.
	//
	// UI-promoted guard: admins promoted via the admin API (AdminAPICreatedBy
	// binding) are immune to login-time demotion — their authority comes from
	// an explicit admin action, not from the AdminEmails config.
	//
	// Empty-list safety: when adminEmails is nil or empty, do NOT demote.
	// An empty list is almost always a config load failure, not an instruction
	// to remove every administrator. The reconciliation function has its own
	// empty-list guard, but login-time evaluation must be equally safe.
	//
	// Reconciler guard: when demotionSafe is false (reconciler refused batch
	// demotions because the intended admin set was empty, or reconciler never
	// ran), refuse login-time demotion too — the same condition that prevents
	// mass demotion at startup must prevent one-at-a-time demotion at login.
	if currentRole == "admin" && len(adminEmails) > 0 && demotionSafe && !isUIPromoted {
		return normalizedDefaultRole(defaultRole)
	}
	if currentRole != "" {
		return currentRole
	}
	// New user: use the configured default role. Only "member" and "viewer"
	// are accepted; anything else (including "admin") falls back to "member"
	// to prevent config-driven admin escalation.
	return normalizedDefaultRole(defaultRole)
}

// collectVerifiedUserEmails returns the user's primary email together with the
// emails of all verified Google external_identities rows for userID. complete
// is false when external_identities could not be read, in which case callers
// should suppress demotion to avoid spuriously demoting an admin on a transient
// store error.
func collectVerifiedUserEmails(ctx context.Context, st store.ExternalIdentityStore, userID, primaryEmail string) (emails []string, complete bool) {
	if primaryEmail != "" {
		emails = append(emails, primaryEmail)
	}
	if st == nil || userID == "" {
		return emails, true
	}
	bindings, err := st.GetExternalIdentitiesByUserID(ctx, userID)
	if err != nil {
		return emails, false
	}
	for _, b := range bindings {
		if b.Provider == "google" && b.EmailVerified && b.Email != "" {
			emails = append(emails, b.Email)
		}
	}
	return emails, true
}

// loginIdentityFieldsFromBinding extracts (lid, lemail, lhd) from an optional
// external_identities binding, falling back to fallbackEmail for lemail when
// no binding exists.
func loginIdentityFieldsFromBinding(binding *store.ExternalIdentityBinding, fallbackEmail string) (id, email, hd string) {
	if binding != nil {
		return binding.ID, binding.Email, binding.HostedDomain
	}
	return "", strings.ToLower(strings.TrimSpace(fallbackEmail)), ""
}

// writeInteractiveOAuthProvisionError maps known sign-in and identity-binding
// errors from provisionInteractiveOAuthUser to explicit 4xx HTTP responses.
// Returns true if a response was written.
func writeInteractiveOAuthProvisionError(w http.ResponseWriter, err error) bool {
	switch {
	case errors.Is(err, ErrAccessDenied):
		writeSignInDenied(w, err)
		return true
	case errors.Is(err, ErrUserSuspended):
		writeError(w, http.StatusForbidden, "user_suspended",
			"your account has been suspended", nil)
		return true
	case errors.Is(err, errBindingConflict):
		writeError(w, http.StatusForbidden, "identity_binding_conflict",
			"this Google account conflicts with an existing identity binding", nil)
		return true
	case errors.Is(err, errNonAuthoritativeEmail):
		writeError(w, http.StatusForbidden, "non_authoritative_email",
			"automatic account linkage is not available for this email domain", nil)
		return true
	default:
		return false
	}
}

// provisionInteractiveOAuthUser resolves an interactive OAuth user: for Google
// OAuth with a subject ID when hub.multi_identity is enabled, it performs
// subject-first resolution via GoogleIdentityResolver (refusing
// *.gserviceaccount.com and only auto-creating bindings for authoritative human
// domains); otherwise it falls back to Server.provisionUser so flag-off hubs
// preserve existing interactive sign-in behavior.
func provisionInteractiveOAuthUser(ctx context.Context, s *Server, userInfo *OAuthUserInfo) (*store.User, *store.ExternalIdentityBinding, error) {
	if userInfo == nil {
		return nil, nil, fmt.Errorf("oauth user info is nil")
	}
	if userInfo.Provider == "google" {
		if isGoogleServiceAccount(userInfo.Email) {
			return nil, nil, ErrAccessDenied
		}
		if s.experimentEnabled(experiments.HubMultiIdentity) && userInfo.ID != "" && s.store != nil {
			hasExistingBinding := false
			if _, bErr := s.store.GetExternalIdentity(ctx, "google", googleid.GoogleCanonicalIssuer, userInfo.ID); bErr == nil {
				hasExistingBinding = true
			} else if !errors.Is(bErr, store.ErrNotFound) {
				return nil, nil, fmt.Errorf("check external identity binding: %w", bErr)
			}
			if hasExistingBinding || isAuthoritativeEmailDomain(userInfo.Email, userInfo.HostedDomain) {
				resolver := NewGoogleIdentityResolver(
					s.store,
					s.store,
					s.isUserAuthorized,
					func(ctx context.Context, email string) string {
						return s.getUserRole(ctx, email, "", "")
					},
					slog.Default(),
				)
				resolver.SetSignInDenial(s.signInDenial)
				resolver.SetSignInPolicyDeps(s.signInPolicyDeps())
				resolver.SetPlatformAuthSA(s.platformAuthSA)
				resolver.SetDriverPrincipals(s.proxyDrivers)
				resolver.SetOrphanUserCleanup(s.cleanupOrphanedProvisionedUser)

				validated := &ValidatedGoogleIdentity{
					Subject:      userInfo.ID,
					Issuer:       googleid.GoogleCanonicalIssuer,
					Email:        userInfo.Email,
					HostedDomain: userInfo.HostedDomain,
					DisplayName:  userInfo.DisplayName,
					AvatarURL:    userInfo.AvatarURL,
				}
				return resolver.ResolveWithBinding(ctx, validated, ResolvePolicy{DisallowServiceAccounts: true})
			}
		}
	}

	user, err := s.provisionUser(ctx, &ExternalUserInfo{
		Email:       userInfo.Email,
		DisplayName: userInfo.DisplayName,
		AvatarURL:   userInfo.AvatarURL,
	})
	return user, nil, err
}

// normalizedDefaultRole maps the configured default_user_role to the role a
// user actually gets when it applies (new user, invite activation, or admin
// demotion at login or at startup reconciliation): "viewer" stays "viewer",
// anything else (including "" and "admin") is "member". It is the single
// place this rule lives, so login-time and startup demotion cannot disagree.
func normalizedDefaultRole(defaultRole string) string {
	if defaultRole == store.UserRoleViewer {
		return store.UserRoleViewer
	}
	return store.UserRoleMember
}

// (s *Server) getUserRole is a convenience method to determine role using server config.
// It consults the process-level demotionSafe flag set by the startup reconciler:
// when the reconciler refused demotions (zero intended admins, empty config, or
// reconciler never ran), demotionSafe is false and login-time demotion is blocked
// to prevent one-at-a-time admin loss through the interactive path.
//
// userID may be empty for new users (no bindings to check). When non-empty and
// the current role is "admin", the store is queried for an AdminAPICreatedBy
// super-admin binding to protect UI-promoted admins from demotion.
func (s *Server) getUserRole(ctx context.Context, email, currentRole, userID string) string {
	uiPromoted := false
	if currentRole == "admin" && userID != "" {
		uiPromoted = hasUIPromotedBinding(ctx, s.store, userID)
	}
	if s.experimentEnabled(experiments.HubMultiIdentity) {
		emails, complete := collectVerifiedUserEmails(ctx, s.store, userID, email)
		return determineUserRoleForEmails(emails, s.AdminEmails(), currentRole, s.demotionSafe.Load() && complete, uiPromoted, s.DefaultUserRole())
	}
	return determineUserRole(email, s.AdminEmails(), currentRole, s.demotionSafe.Load(), uiPromoted, s.DefaultUserRole())
}

// hasUIPromotedBinding reports whether the user has a system-scoped super-admin
// role binding created via the admin API (AdminAPICreatedBy). Such users were
// promoted by an admin through the UI and must not be demoted by config changes.
func hasUIPromotedBinding(ctx context.Context, st store.Store, userID string) bool {
	if st == nil {
		return false
	}
	rd, err := st.GetRoleDefinitionByName(ctx, store.SystemRoleSuperAdmin, store.RoleScopeSystem)
	if err != nil {
		return false
	}
	bindings, err := st.ListRoleBindingsForPrincipal(ctx, store.RoleBindingPrincipalUser, userID)
	if err != nil {
		return false
	}
	for _, b := range bindings {
		if b.ScopeType == store.RoleScopeSystem && b.RoleDefinitionID == rd.ID && b.CreatedBy == store.AdminAPICreatedBy {
			return true
		}
	}
	return false
}

// handleInviteRedeem handles POST /api/v1/auth/invite/redeem.
func (s *Server) handleInviteRedeem(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		MethodNotAllowed(w, http.MethodPost)
		return
	}

	user := GetUserIdentityFromContext(r.Context())
	if user == nil {
		writeError(w, http.StatusUnauthorized, ErrCodeUnauthorized, "authentication required", nil)
		return
	}
	// Redeeming an invite joins the hub, which a federated caller does not.
	if !requireProfileWriter(w, r) {
		return
	}
	// Redeeming an invite binds the invitation to the caller's identity:
	// session-only (IDENTITY_BINDING), so a token is refused before the
	// body is read.
	if !requireIdentityBindingCredential(w, r) {
		return
	}

	// Check authorized domains before reading the request body.
	authorizedDomains := s.AuthorizedDomains()
	if len(authorizedDomains) > 0 {
		if !isEmailInDomains(strings.ToLower(user.Email()), authorizedDomains) {
			writeError(w, http.StatusForbidden, "unauthorized_domain",
				"your email domain is not authorized to join this hub", nil)
			return
		}
	}

	var req struct {
		Code string `json:"code"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest, "invalid request body", nil)
		return
	}

	if req.Code == "" {
		writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest, "code is required", nil)
		return
	}

	if s.inviteService == nil {
		InternalError(w)
		return
	}

	invite, err := s.inviteService.RedeemCode(r.Context(), req.Code, user.Email(), user.ID())
	if err != nil {
		switch {
		case errors.Is(err, ErrInviteInvalidFormat):
			writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest, "invalid invite code format", nil)
		case errors.Is(err, ErrInviteNotFound),
			errors.Is(err, ErrInviteExpired),
			errors.Is(err, ErrInviteRevoked),
			errors.Is(err, ErrInviteExhausted):
			writeError(w, http.StatusNotFound, ErrCodeNotFound, "invite code not found or no longer valid", nil)
		default:
			slog.Error("invite redemption failed", "error", err)
			InternalError(w)
		}
		return
	}

	slog.Info("invite code redeemed",
		"invite_id", invite.ID,
		"user_id", user.ID(),
	)
	LogInviteAudit(r.Context(), s.auditLogger, InviteAuditInviteRedeemed, user.Email(), invite.ID, user.ID(), user.Email(), nil)
	s.events.PublishInviteChanged(r.Context(), "redeemed", invite.ID)
	s.events.PublishAllowListChanged(r.Context(), "added", user.Email())

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"message": "You have been added to the hub.",
		"user": map[string]string{
			"id":    user.ID(),
			"email": user.Email(),
		},
	})
}

// TokenBoundaryDTO is the wire shape for a UAT boundary: {"kind":"project",
// "projectId":"..."} for a project boundary, or {"kind":"hub"} (projectId
// omitted) for a hub boundary. This is the shared shape referenced from both
// the scopes-eligibility response below and the token create/response
// boundary field; keep both call sites on this one type rather than two
// independently drifting json structs.
type TokenBoundaryDTO struct {
	Kind      string `json:"kind"`
	ProjectID string `json:"projectId,omitempty"`
}

func tokenBoundaryToDTO(b TokenBoundary) TokenBoundaryDTO {
	dto := TokenBoundaryDTO{Kind: string(b.Kind)}
	if b.Kind == BoundaryKindProject {
		dto.ProjectID = b.ProjectID
	}
	return dto
}

// ScopeEligibility answers, for one selector and one requested boundary,
// only "may the authenticated user select this restriction" -- never a
// capability and never a target list. Eligible is computed fresh from the
// principal's current authority; it is never widened by any credential the
// caller happens to present.
type ScopeEligibility struct {
	Boundary TokenBoundaryDTO `json:"boundary"`
	Eligible bool             `json:"eligible"`
	// Reason is a MintDenialReason code, present only when !Eligible,
	// including "project_access_required": that code appears here
	// whenever at least one OTHER selector in the same request was
	// admitted, since the caller already knows the project exists in that
	// case. It appears ONLY as the request's uniform 403 -- never here --
	// when EVERY evaluated selector was denied for project access; see
	// handleAuthScopes. For a hub boundary a denial is authority_required
	// (or boundary_not_allowed / unknown_selector); the response never
	// collapses.
	Reason string `json:"reason,omitempty"`
	Note   string `json:"note,omitempty"`
	// IneligibleMembers is set only on an alias entry (AuthScopeAlias): the
	// subset of ExpandsTo that is not eligible. An alias is Eligible only
	// when every member is.
	IneligibleMembers []string `json:"ineligibleMembers,omitempty"`
}

// AuthScopeEntry is a single UAT scope in the scopes endpoint response.
type AuthScopeEntry struct {
	ID          string `json:"id"`
	Resource    string `json:"resource"`
	Action      string `json:"action"`
	Description string `json:"description"`

	// PermissionID is the canonical registry permission ID (e.g.
	// "agent.attach") this selector resolves to via
	// permissions.ResolveSelector.
	PermissionID string `json:"permissionId,omitempty"`
	// AllowedBoundaries mirrors permissions.PermissionAllowedBoundaries for
	// this selector: which TokenBoundary kinds may select it at mint time.
	AllowedBoundaries []string `json:"allowedBoundaries,omitempty"`
	// EligibilityKind is "flat_role" (the project role's own flat
	// permission subset, the default for a selector absent from
	// permissions.MintEligibilityRegistry) or "relationship" (also
	// mintable via a declared owner/ancestor relationship candidacy, with
	// no target required to exist yet).
	EligibilityKind string `json:"eligibilityKind,omitempty"`
	// Relationships names the candidate relationship types (e.g. "owner",
	// "ancestor") when EligibilityKind is "relationship".
	Relationships []string `json:"relationships,omitempty"`
	// RequiresExistingTarget is always false today: every published
	// selector, including relationship-eligible ones, may be selected
	// before any matching target exists.
	RequiresExistingTarget bool `json:"requiresExistingTarget,omitempty"`
	// Eligibility is present only when the request named a boundary
	// (?projectId= or ?boundary=).
	Eligibility *ScopeEligibility `json:"eligibility,omitempty"`
}

// AuthScopeAlias is a convenience alias that expands to multiple scopes.
type AuthScopeAlias struct {
	ID          string   `json:"id"`
	Description string   `json:"description"`
	ExpandsTo   []string `json:"expands_to"`

	// Eligibility is present only when the request named a boundary. An
	// alias is eligible only when every member selector is.
	Eligibility *ScopeEligibility `json:"eligibility,omitempty"`
}

// AuthScopesResponse is the response for GET /api/v1/auth/scopes.
type AuthScopesResponse struct {
	Scopes  []AuthScopeEntry `json:"scopes"`
	Aliases []AuthScopeAlias `json:"aliases"`
}

// scopeEligibilityNote returns optional human-readable framing for a
// relationship-kind entry, eligible or not: eligibility here answers only
// "may you select this restriction," and a relationship-eligible selector
// is re-checked against the actual target on every later request.
// agent.port_access also reaches agents in projects where the holder's role
// grants it (the built-in project-owner and project-admin roles do), so its
// note says so.
func scopeEligibilityNote(permissionID string, kind permissions.MintEligibilityKind) string {
	if kind != permissions.MintEligibilityRelationship {
		return ""
	}
	if permissionID == "agent.port_access" {
		return "checked on each target: your own agents and their descendants, plus agents in projects where your role grants agent.port_access (project owners and admins)"
	}
	return "checked on each target: with built-in project roles, your own agents and their descendants (or any agent where a binding grants agent.attach)"
}

// dedupStrings returns ss with duplicates removed, order preserved.
func dedupStrings(ss []string) []string {
	if len(ss) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(ss))
	out := make([]string, 0, len(ss))
	for _, s := range ss {
		if seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

// boundaryKindsToStrings converts registry boundary kinds to their wire
// strings for AuthScopeEntry.AllowedBoundaries.
func boundaryKindsToStrings(kinds []permissions.BoundaryKind) []string {
	if len(kinds) == 0 {
		return nil
	}
	out := make([]string, 0, len(kinds))
	for _, k := range kinds {
		out = append(out, string(k))
	}
	return out
}

// parseAuthScopesBoundary interprets the ?boundary=/?projectId= query
// parameters for GET /api/v1/auth/scopes. A nil *TokenBoundary with
// handled false means "no boundary requested" (the catalog-only response).
// boundary=project needs a projectId and boundary=hub refuses one; both
// mistakes, and an unknown boundary value, are 400.
func parseAuthScopesBoundary(w http.ResponseWriter, r *http.Request) (boundary *TokenBoundary, handled bool) {
	query := r.URL.Query()
	boundaryParam := query.Get("boundary")
	projectID := query.Get("projectId")

	switch boundaryParam {
	case "":
		if projectID == "" {
			return nil, false
		}
		return &TokenBoundary{Kind: BoundaryKindProject, ProjectID: projectID}, false
	case "project":
		if projectID == "" {
			writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest, "projectId is required for boundary=project", nil)
			return nil, true
		}
		return &TokenBoundary{Kind: BoundaryKindProject, ProjectID: projectID}, false
	case "hub":
		// A hub boundary never accepts a projectId.
		if projectID != "" {
			writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest, "boundary=hub does not accept projectId", nil)
			return nil, true
		}
		return &TokenBoundary{Kind: BoundaryKindHub}, false
	default:
		writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest, "unknown boundary", nil)
		return nil, true
	}
}

// handleAuthScopes handles GET /api/v1/auth/scopes.
// Returns all valid UAT scopes from the permissions registry. With
// ?projectId= (or the equivalent ?boundary=project&projectId=), each entry
// additionally reports whether the authenticated user may currently select
// it as a project-boundary restriction (CanMintSelector), computed fresh for
// the principal. With ?boundary=hub, each entry reports the same for a hub
// boundary. Eligibility is answered only for an interactive session or dev
// credential: a user access token reads the catalog alone, and a token
// request naming a boundary or project is refused with 403.
//
// Project-access aggregation: the whole response collapses to the same
// oracle-resistant 403 as token mint ONLY when the batch has at least one
// MintDenialProjectAccessRequired result AND no result is admitted
// (OK=true) -- that combination is indistinguishable from "project does
// not exist" (no membership and no exact-permission system authority for
// anything relevant), so existence stays unobservable in that all-denied
// case. A selector denied for an unrelated, structural reason
// (boundary_not_allowed, unknown_selector -- e.g. a hub-only selector
// requested under a project boundary, true for every principal) neither
// triggers nor blocks the collapse; it is orthogonal to project access and
// always shown per-entry either way. Otherwise the response answers
// per-entry, and an entry denied for project access reports
// eligible=false, reason="project_access_required" verbatim: a caller
// admitted for at least one selector already knows the project exists, so
// seeing which of their own selectors also lack authority is not a new
// oracle. This keeps the listing consistent with mint: a selector the list
// shows eligible must mint, and one it shows ineligible must not. A hub
// boundary names no project, so a hub request always answers per-entry.
func (s *Server) handleAuthScopes(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		MethodNotAllowed(w, http.MethodGet)
		return
	}
	// Only the credentials the user.self.scopes catalog operation declares
	// are admitted: an interactive session, a dev credential and a user
	// access token.
	identity := GetIdentityFromContext(r.Context())
	if identity == nil {
		Unauthorized(w)
		return
	}
	token, ok := selfReadCredential(r.Context(), identity, "user.self.scopes")
	if !ok {
		refuseSelfReadCredential(w, r, identity, "user")
		return
	}
	// A user access token reads the selector catalog only. Mint
	// eligibility is answered for an interactive session or dev
	// credential, the credentials that may mint.
	query := r.URL.Query()
	if token != nil && (query.Has("boundary") || query.Has("projectId")) {
		logAuthzDenial(r, identity, Resource{Type: "user"}, ActionRead, "boundary eligibility requires a session credential")
		writeSessionOnlyDenial(w, ErrCodeForbidden, "boundary eligibility requires an interactive session", authzop.ReasonCredentialManagement)
		return
	}

	boundary, handled := parseAuthScopesBoundary(w, r)
	if handled {
		return
	}

	rawOptions := permissions.UATScopeOptions(false)
	// E2: omit selectors whose permission is gated by a disabled experiment
	// before the CanMintSelector eligibility batch and before returning the
	// response, so disabled selectors never appear or act as an eligibility oracle.
	options := make([]permissions.Permission, 0, len(rawOptions))
	for _, opt := range rawOptions {
		gatedOff := s.uatPermissionGateOff(opt.ID)
		if !gatedOff {
			if mapping, ok := permissions.ResolveSelector(opt.UATScope); ok {
				for _, permID := range mapping.PermissionIDs {
					if s.uatPermissionGateOff(permID) {
						gatedOff = true
						break
					}
				}
			}
		}
		if gatedOff {
			continue
		}
		options = append(options, opt)
	}

	var eligByScope map[string]SelectorEligibility
	if boundary != nil {
		// Eligibility is a per-user computation (CanMintSelector requires a
		// local user principal).
		user := GetUserIdentityFromContext(r.Context())
		if user == nil {
			Unauthorized(w)
			return
		}
		selectors := make([]string, 0, len(options))
		for _, opt := range options {
			selectors = append(selectors, opt.UATScope)
		}
		principal := principalContextForIdentity(user)
		results, err := s.authzService.CanMintSelector(r.Context(), principal, *boundary, selectors)
		if err != nil {
			slog.Warn("auth scopes: CanMintSelector failed",
				"user_id", user.ID(), "project_id", boundary.ProjectID, "error", err)
			// Fail closed, oracle-resistant: identical to mint's forbidden
			// response for an inaccessible or nonexistent project.
			writeError(w, http.StatusForbidden, ErrCodeForbidden, "forbidden", nil)
			return
		}
		// Aggregate across the whole batch. A selector denied for a reason
		// OTHER than project access (boundary_not_allowed, unknown_selector)
		// is a static, principal-independent fact -- e.g. a hub-only
		// selector requested under a project boundary always fails that
		// way, for every principal -- and must not count toward, or
		// against, "every selector lacks project access": it is simply
		// irrelevant to that question. Only project_access_required
		// results and OK=true results inform the aggregate.
		var sawProjectAccessDenial, sawAdmitted bool
		for _, res := range results {
			if res.OK {
				sawAdmitted = true
			}
			if res.Reason == MintDenialProjectAccessRequired {
				sawProjectAccessDenial = true
			}
		}
		if boundary.Kind == BoundaryKindProject && sawProjectAccessDenial && !sawAdmitted {
			// Every selector that reached the project-admission gate was
			// denied for lack of project access, and nothing else was
			// admitted: identical to a nonexistent or wholly inaccessible
			// project. Collapse to mint's uniform 403 rather than confirm
			// "you have zero authority here" per entry.
			writeError(w, http.StatusForbidden, ErrCodeForbidden, "forbidden", nil)
			return
		}
		eligByScope = make(map[string]SelectorEligibility, len(results))
		for _, res := range results {
			eligByScope[res.Selector] = res
		}
	}

	scopes := make([]AuthScopeEntry, 0, len(options))
	for _, opt := range options {
		entry := AuthScopeEntry{
			ID:           opt.UATScope,
			Resource:     opt.Resource,
			Action:       opt.Action,
			Description:  opt.Description,
			PermissionID: opt.ID,
		}
		if mapping, ok := permissions.ResolveSelector(opt.UATScope); ok {
			entry.AllowedBoundaries = boundaryKindsToStrings(mapping.AllowedBoundaries)
		}
		entry.EligibilityKind = string(permissions.MintEligibilityFlatRole)
		if descriptor, ok := permissions.MintEligibilityRegistry[opt.ID]; ok {
			entry.RequiresExistingTarget = descriptor.RequiresExistingTarget
			var relationships []string
			for _, src := range descriptor.Sources {
				if src.Kind == permissions.MintEligibilityRelationship {
					entry.EligibilityKind = string(permissions.MintEligibilityRelationship)
					relationships = append(relationships, src.RelationshipTypes...)
				}
			}
			entry.Relationships = dedupStrings(relationships)
		}
		if boundary != nil {
			if res, ok := eligByScope[opt.UATScope]; ok {
				elig := &ScopeEligibility{
					Boundary: tokenBoundaryToDTO(*boundary),
					Eligible: res.OK,
				}
				if !res.OK {
					elig.Reason = string(res.Reason)
				}
				elig.Note = scopeEligibilityNote(entry.PermissionID, permissions.MintEligibilityKind(entry.EligibilityKind))
				entry.Eligibility = elig
			}
		}
		scopes = append(scopes, entry)
	}

	// Build aliases dynamically from the manage alias registry.
	aliasKeys := make([]string, 0, len(permissions.UATManageAliases))
	for alias := range permissions.UATManageAliases {
		aliasKeys = append(aliasKeys, alias)
	}
	sort.Strings(aliasKeys)
	aliases := make([]AuthScopeAlias, 0, len(aliasKeys))
	for _, alias := range aliasKeys {
		resource := permissions.UATManageAliases[alias]
		expandsTo := permissions.UATManageScopesFor(resource)
		aliasEntry := AuthScopeAlias{
			ID:          alias,
			Description: fmt.Sprintf("All %s management operations", resource),
			ExpandsTo:   expandsTo,
		}
		if boundary != nil {
			elig := &ScopeEligibility{
				Boundary: tokenBoundaryToDTO(*boundary),
				Eligible: true,
			}
			var ineligible []string
			for _, member := range expandsTo {
				res, ok := eligByScope[member]
				if !ok || !res.OK {
					ineligible = append(ineligible, member)
				}
			}
			if len(ineligible) > 0 {
				elig.Eligible = false
				elig.IneligibleMembers = ineligible
			}
			aliasEntry.Eligibility = elig
		}
		aliases = append(aliases, aliasEntry)
	}

	writeJSON(w, http.StatusOK, AuthScopesResponse{
		Scopes:  scopes,
		Aliases: aliases,
	})
}

// deleteSuperAdminBinding removes the system-scoped super-admin role binding for
// a user, if one exists. Called at login time when demotion actually happened
// (D11-fix2, Finding 3) so that IsSystemAdmin immediately agrees with
// IsUnscopedLocalPlatformAdmin. Best-effort: errors are logged but do not fail
// the login — the next startup reconciliation will clean up.
func (s *Server) deleteSuperAdminBinding(ctx context.Context, userID string) {
	deleteSuperAdminRoleBinding(ctx, s.store, userID)
}

// ensureSuperAdminBinding idempotently creates a system-scoped super-admin
// RoleBinding for the given user. This closes the cold-start gap where
// provisionUser assigns Role="admin" but ReconcileSuperAdminBindings has
// already run against an empty user store and will not run again until the
// next restart. Without this, AuthzService.IsSystemAdmin returns false for
// the first admin until the hub is restarted.
func (s *Server) ensureSuperAdminBinding(ctx context.Context, userID string) {
	ensureSuperAdminRoleBinding(ctx, s.store, userID)
}

// deleteSuperAdminRoleBinding removes the system-scoped super-admin role binding
// for a user, if one exists. This is a package-level function so it can be
// called from both Server (API auth) and WebServer (browser auth) login paths.
// Best-effort: errors are logged but do not fail the login — the next startup
// reconciliation will clean up.
func deleteSuperAdminRoleBinding(ctx context.Context, st store.Store, userID string) {
	rd, err := st.GetRoleDefinitionByName(ctx, store.SystemRoleSuperAdmin, store.RoleScopeSystem)
	if err != nil {
		slog.Warn("deleteSuperAdminBinding: super-admin role definition not found", "user_id", userID, "error", err)
		return
	}

	bindings, err := st.ListRoleBindingsForPrincipal(ctx, store.RoleBindingPrincipalUser, userID)
	if err != nil {
		slog.Warn("deleteSuperAdminBinding: failed to list bindings", "user_id", userID, "error", err)
		return
	}

	for _, b := range bindings {
		if b.ScopeType == store.RoleScopeSystem && b.RoleDefinitionID == rd.ID {
			if err := st.DeleteRoleBinding(ctx, b.ID); err != nil {
				slog.Warn("deleteSuperAdminBinding: failed to delete binding",
					"user_id", userID, "binding_id", b.ID, "error", err)
			} else {
				slog.Info("deleted super-admin binding at login-time demotion",
					"user_id", userID, "binding_id", b.ID)
				// The user's system authority ended: re-evaluate the user's
				// project standing (ptone/scion#3433). Best-effort like the
				// delete; the full sweep covers a failure.
				if err := enqueueMembershipLossTx(ctx, st, userID, "", store.MembershipLossTriggerSystemScopeChange, auditActorFromContext(ctx)); err != nil {
					slog.Warn("deleteSuperAdminBinding: membership standing re-evaluation not enqueued", "user_id", userID, "error", err)
				}
			}
		}
	}
}

// ensureSuperAdminRoleBinding idempotently creates a system-scoped super-admin
// RoleBinding for the given user. This is a package-level function so it can be
// called from both Server (API auth) and WebServer (browser auth) login paths.
// It closes the cold-start gap where user provisioning assigns Role="admin" but
// ReconcileSuperAdminBindings has already run against an empty user store and
// will not run again until the next restart.
func ensureSuperAdminRoleBinding(ctx context.Context, st store.Store, userID string) {
	rd, err := st.GetRoleDefinitionByName(ctx, store.SystemRoleSuperAdmin, store.RoleScopeSystem)
	if err != nil {
		slog.Warn("ensureSuperAdminBinding: super-admin role definition not found — "+
			"binding will be created on next restart by ReconcileSuperAdminBindings",
			"user_id", userID, "error", err)
		return
	}
	if rd == nil {
		slog.Error("ensureSuperAdminBinding: GetRoleDefinitionByName returned nil without error — "+
			"binding will be created on next restart by ReconcileSuperAdminBindings",
			"user_id", userID)
		return
	}

	_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: rd.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      userID,
		ScopeType:        store.RoleScopeSystem,
		ScopeID:          "",
		CreatedBy:        store.SystemReconcileCreatedBy,
	})
	if err != nil && !errors.Is(err, store.ErrAlreadyExists) {
		slog.Error("ensureSuperAdminBinding: failed to create super-admin binding",
			"user_id", userID, "error", err)
	} else if err == nil {
		slog.Info("created super-admin binding at login-time provisioning",
			"user_id", userID)
	}
}
