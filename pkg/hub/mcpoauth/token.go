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

package mcpoauth

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
)

const maxTokenBodyBytes = 64 << 10

// TokenResponse is the OAuth 2.1 token endpoint JSON response.
type TokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token,omitempty"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int64  `json:"expires_in"`
	Scope        string `json:"scope,omitempty"`
}

// HandleToken handles POST /oauth/token for authorization_code and
// refresh_token grants.
func (s *Service) HandleToken(w http.ResponseWriter, r *http.Request) {
	if !s.enabled() {
		http.NotFound(w, r)
		return
	}
	if _, ok := s.canonicalEndpoints(); !ok {
		http.NotFound(w, r)
		return
	}

	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")

	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeOAuthError(w, http.StatusMethodNotAllowed, "invalid_request", "method not allowed")
		return
	}

	form, ok := parseOAuthFormBody(w, r)
	if !ok {
		return
	}

	grantType := strings.TrimSpace(form.Get("grant_type"))
	switch grantType {
	case "authorization_code":
		s.handleAuthorizationCodeGrant(w, r, form)
	case "refresh_token":
		s.handleRefreshTokenGrant(w, r, form)
	default:
		writeOAuthError(w, http.StatusBadRequest, "unsupported_grant_type", "supported grant_types are authorization_code and refresh_token")
	}
}

func parseOAuthFormBody(w http.ResponseWriter, r *http.Request) (url.Values, bool) {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || !strings.EqualFold(mediaType, "application/x-www-form-urlencoded") {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "Content-Type must be application/x-www-form-urlencoded")
		return nil, false
	}

	rawBody, err := io.ReadAll(io.LimitReader(r.Body, maxTokenBodyBytes+1))
	if err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "failed to read request body")
		return nil, false
	}
	if len(rawBody) > maxTokenBodyBytes {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "request body too large")
		return nil, false
	}
	form, err := url.ParseQuery(string(rawBody))
	if err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "invalid form-encoded body")
		return nil, false
	}
	return form, true
}

func (s *Service) handleAuthorizationCodeGrant(w http.ResponseWriter, r *http.Request, form url.Values) {

	code := strings.TrimSpace(form.Get("code"))
	clientID := strings.TrimSpace(form.Get("client_id"))
	redirectURI := strings.TrimSpace(form.Get("redirect_uri"))
	codeVerifier := strings.TrimSpace(form.Get("code_verifier"))
	resource := strings.TrimSpace(form.Get("resource"))

	if code == "" || clientID == "" || redirectURI == "" || codeVerifier == "" {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "code, client_id, redirect_uri, and code_verifier are required")
		return
	}

	st := s.deps.Store()
	if st == nil {
		writeOAuthError(w, http.StatusServiceUnavailable, "server_error", "store unavailable")
		return
	}

	codeRow, err := st.GetMCPOAuthAuthCodeByHash(r.Context(), sha256Hex(code))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "invalid authorization code")
			return
		}
		slog.WarnContext(r.Context(), "mcp oauth auth code exchange: failed to load authorization code",
			"client_id", clientID,
			"error", err,
		)
		writeOAuthError(w, http.StatusServiceUnavailable, "server_error", "failed to load authorization code")
		return
	}

	now := s.now()
	if codeRow.ConsumedAt != nil {
		// Replay detected: revoke the entire grant family and emit security audit event.
		if err := st.RevokeMCPOAuthGrantFamily(r.Context(), codeRow.GrantID, now); err != nil {
			slog.WarnContext(r.Context(), "mcp oauth auth code replay: failed to revoke grant family",
				"grant_id", codeRow.GrantID,
				"client_id", codeRow.ClientID,
				"error", err,
			)
			s.deps.EmitAuditEvent(r.Context(), "mcp_oauth.auth_code_replay", codeRow.UserID, map[string]any{
				"grant_id":      codeRow.GrantID,
				"client_id":     codeRow.ClientID,
				"revoke_failed": true,
			})
			writeOAuthError(w, http.StatusServiceUnavailable, "server_error", "failed to revoke compromised grant family")
			return
		}
		s.deps.EmitAuditEvent(r.Context(), "mcp_oauth.auth_code_replay", codeRow.UserID, map[string]any{
			"grant_id":  codeRow.GrantID,
			"client_id": codeRow.ClientID,
		})
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "authorization code has already been used")
		return
	}

	if !now.Before(codeRow.ExpiresAt) {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "authorization code has expired")
		return
	}
	if clientID != codeRow.ClientID || redirectURI != codeRow.RedirectURI {
		// Burn the grant so mismatched client_id / redirect_uri attempts cannot
		// be replayed indefinitely against an intercepted authorization code.
		if err := st.RevokeMCPOAuthGrantFamily(r.Context(), codeRow.GrantID, now); err != nil {
			slog.WarnContext(r.Context(), "mcp oauth auth code binding mismatch: failed to revoke grant family",
				"grant_id", codeRow.GrantID,
				"client_id", codeRow.ClientID,
				"error", err,
			)
			s.deps.EmitAuditEvent(r.Context(), "mcp_oauth.auth_code_verification_failed", codeRow.UserID, map[string]any{
				"grant_id":      codeRow.GrantID,
				"client_id":     codeRow.ClientID,
				"reason":        "client_or_redirect_mismatch",
				"revoke_failed": true,
			})
			writeOAuthError(w, http.StatusServiceUnavailable, "server_error", "failed to invalidate authorization code")
			return
		}
		s.deps.EmitAuditEvent(r.Context(), "mcp_oauth.auth_code_verification_failed", codeRow.UserID, map[string]any{
			"grant_id":  codeRow.GrantID,
			"client_id": codeRow.ClientID,
			"reason":    "client_or_redirect_mismatch",
		})
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "client_id or redirect_uri mismatch")
		return
	}
	if resource != "" && resource != codeRow.Resource {
		writeOAuthError(w, http.StatusBadRequest, "invalid_target", "resource mismatch")
		return
	}
	if resource == "" {
		writeOAuthError(w, http.StatusBadRequest, "invalid_target", "resource parameter is required")
		return
	}
	if !verifyPKCES256(codeVerifier, codeRow.CodeChallenge) {
		// Burn the grant on PKCE verification failure so the authorization code
		// cannot be brute-forced or replayed after a failed verifier attempt.
		if err := st.RevokeMCPOAuthGrantFamily(r.Context(), codeRow.GrantID, now); err != nil {
			slog.WarnContext(r.Context(), "mcp oauth auth code PKCE failure: failed to revoke grant family",
				"grant_id", codeRow.GrantID,
				"client_id", codeRow.ClientID,
				"error", err,
			)
			s.deps.EmitAuditEvent(r.Context(), "mcp_oauth.auth_code_verification_failed", codeRow.UserID, map[string]any{
				"grant_id":      codeRow.GrantID,
				"client_id":     codeRow.ClientID,
				"reason":        "pkce_failed",
				"revoke_failed": true,
			})
			writeOAuthError(w, http.StatusServiceUnavailable, "server_error", "failed to invalidate authorization code")
			return
		}
		s.deps.EmitAuditEvent(r.Context(), "mcp_oauth.auth_code_verification_failed", codeRow.UserID, map[string]any{
			"grant_id":  codeRow.GrantID,
			"client_id": codeRow.ClientID,
			"reason":    "pkce_failed",
		})
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "PKCE code_verifier verification failed")
		return
	}

	grant, err := st.GetMCPOAuthGrant(r.Context(), codeRow.GrantID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "grant is no longer valid")
			return
		}
		slog.WarnContext(r.Context(), "mcp oauth auth code exchange: failed to load grant",
			"grant_id", codeRow.GrantID,
			"client_id", codeRow.ClientID,
			"error", err,
		)
		writeOAuthError(w, http.StatusServiceUnavailable, "server_error", "failed to load grant")
		return
	}
	if grant == nil || grant.Revoked || grant.ValidateBoundary() != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "grant is no longer valid")
		return
	}
	if HasUnpairedArtifactInvoke(grant.Scopes) || HasUnpairedArtifactInvoke(codeRow.Scopes) {
		writeOAuthError(w, http.StatusBadRequest, "invalid_scope", "scope \"mcp:artifact:invoke\" requires \"mcp:artifact:read\"")
		return
	}
	if (HasArtifactAppsScope(grant.Scopes) || HasArtifactAppsScope(codeRow.Scopes)) && !s.artifactsAppsEnabled() {
		writeOAuthError(w, http.StatusBadRequest, "invalid_scope", "artifact app scopes are not enabled")
		return
	}
	if (slices.Contains(grant.Scopes, ScopeArtifactInvoke) || slices.Contains(codeRow.Scopes, ScopeArtifactInvoke)) && !s.IsClientTrustedForArtifactInvoke(grant.ClientID) {
		writeOAuthError(w, http.StatusBadRequest, "invalid_scope", "client is not trusted for scope \"mcp:artifact:invoke\"")
		return
	}
	if expectedCeiling, ok := CeilingForScopes(grant.Scopes); !ok || !CeilingAllowsAll(grant.NormalizedCeiling(), expectedCeiling) {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "grant permission ceiling is invalid")
		return
	}

	user, err := st.GetUser(r.Context(), codeRow.UserID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "user account is not eligible")
			return
		}
		slog.WarnContext(r.Context(), "mcp oauth auth code exchange: failed to load user",
			"grant_id", codeRow.GrantID,
			"user_id", codeRow.UserID,
			"error", err,
		)
		writeOAuthError(w, http.StatusServiceUnavailable, "server_error", "failed to load user")
		return
	}
	if !isEligibleOAuthUser(user, s.deps.IsReservedIdentity) {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "user account is not eligible")
		return
	}

	rawToken, keyHash, err := generateRandomSecret(store.MCPOAuthAccessTokenPrefix)
	if err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to generate access token")
		return
	}
	rawRefresh, refreshHash, err := generateRandomSecret(store.MCPOAuthRefreshTokenPrefix)
	if err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to generate refresh token")
		return
	}
	prefix := rawToken
	if len(prefix) > 16 {
		prefix = prefix[:16]
	}

	tokenRow := &store.MCPOAuthAccessToken{
		ID:                      uuid.NewString(),
		GrantID:                 grant.ID,
		UserID:                  user.ID,
		ClientID:                grant.ClientID,
		KeyHash:                 keyHash,
		Prefix:                  prefix,
		Resource:                grant.Resource,
		BoundaryKind:            grant.BoundaryKind,
		ProjectID:               grant.ProjectID,
		Scopes:                  grant.Scopes,
		CeilingVersion:          grant.CeilingVersion,
		CeilingPermissionIDs:    grant.CeilingPermissionIDs,
		CeilingPermissionIDsSet: grant.CeilingPermissionIDsSet,
		ExpiresAt:               now.Add(accessTokenTTL),
		CreatedAt:               now,
	}

	refreshRow := &store.MCPOAuthRefreshToken{
		ID:        uuid.NewString(),
		GrantID:   grant.ID,
		UserID:    user.ID,
		ClientID:  grant.ClientID,
		TokenHash: refreshHash,
		Resource:  grant.Resource,
		ExpiresAt: minTime(now.Add(refreshTokenIdleTTL), grant.CreatedAt.Add(refreshTokenAbsoluteTTL)),
		CreatedAt: now,
	}

	minted, err := st.ConsumeMCPOAuthAuthCodeAndMintTokens(r.Context(), codeRow.ID, now, tokenRow, refreshRow)
	if err != nil {
		slog.WarnContext(r.Context(), "mcp oauth auth code exchange: failed to consume code and mint tokens",
			"grant_id", codeRow.GrantID,
			"client_id", codeRow.ClientID,
			"error", err,
		)
		writeOAuthError(w, http.StatusServiceUnavailable, "server_error", "failed to exchange authorization code")
		return
	}
	if !minted {
		// Concurrent replay detected on atomic CAS.
		if err := st.RevokeMCPOAuthGrantFamily(r.Context(), codeRow.GrantID, now); err != nil {
			slog.WarnContext(r.Context(), "mcp oauth concurrent auth code replay: failed to revoke grant family",
				"grant_id", codeRow.GrantID,
				"client_id", codeRow.ClientID,
				"error", err,
			)
			s.deps.EmitAuditEvent(r.Context(), "mcp_oauth.auth_code_replay", codeRow.UserID, map[string]any{
				"grant_id":      codeRow.GrantID,
				"client_id":     codeRow.ClientID,
				"concurrent":    true,
				"revoke_failed": true,
			})
			writeOAuthError(w, http.StatusServiceUnavailable, "server_error", "failed to revoke compromised grant family")
			return
		}
		s.deps.EmitAuditEvent(r.Context(), "mcp_oauth.auth_code_replay", codeRow.UserID, map[string]any{
			"grant_id":   codeRow.GrantID,
			"client_id":  codeRow.ClientID,
			"concurrent": true,
		})
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "authorization code has already been used")
		return
	}

	s.deps.EmitAuditEvent(r.Context(), "mcp_oauth.token_issued", user.ID, map[string]any{
		"grant_id":  grant.ID,
		"token_id":  tokenRow.ID,
		"client_id": grant.ClientID,
		"scopes":    append([]string(nil), tokenRow.Scopes...),
	})

	writeJSONResponse(w, http.StatusOK, TokenResponse{
		AccessToken:  rawToken,
		RefreshToken: rawRefresh,
		TokenType:    "Bearer",
		ExpiresIn:    int64(accessTokenTTL.Seconds()),
		Scope:        strings.Join(tokenRow.Scopes, " "),
	})
}

func (s *Service) handleRefreshTokenGrant(w http.ResponseWriter, r *http.Request, form url.Values) {
	refreshToken := strings.TrimSpace(form.Get("refresh_token"))
	clientID := strings.TrimSpace(form.Get("client_id"))
	resource := strings.TrimSpace(form.Get("resource"))
	rawScope := strings.TrimSpace(form.Get("scope"))

	if refreshToken == "" || clientID == "" {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "refresh_token and client_id are required")
		return
	}

	st := s.deps.Store()
	if st == nil {
		writeOAuthError(w, http.StatusServiceUnavailable, "server_error", "store unavailable")
		return
	}

	rt, err := st.GetMCPOAuthRefreshTokenByHash(r.Context(), sha256Hex(refreshToken))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "invalid refresh token")
			return
		}
		slog.WarnContext(r.Context(), "mcp oauth refresh token exchange: failed to load refresh token",
			"client_id", clientID,
			"error", err,
		)
		writeOAuthError(w, http.StatusServiceUnavailable, "server_error", "failed to load refresh token")
		return
	}

	now := s.now()
	if rt.RotatedAt != nil || rt.Revoked {
		// Reuse detected: atomically revoke the entire grant family.
		if err := st.RevokeMCPOAuthGrantFamily(r.Context(), rt.GrantID, now); err != nil {
			slog.WarnContext(r.Context(), "mcp oauth refresh token reuse: failed to revoke grant family",
				"grant_id", rt.GrantID,
				"token_id", rt.ID,
				"client_id", rt.ClientID,
				"error", err,
			)
			s.deps.EmitAuditEvent(r.Context(), "mcp_oauth.refresh_token_reuse", rt.UserID, map[string]any{
				"grant_id":      rt.GrantID,
				"token_id":      rt.ID,
				"client_id":     rt.ClientID,
				"revoke_failed": true,
			})
			writeOAuthError(w, http.StatusServiceUnavailable, "server_error", "failed to revoke compromised grant family")
			return
		}
		s.deps.EmitAuditEvent(r.Context(), "mcp_oauth.refresh_token_reuse", rt.UserID, map[string]any{
			"grant_id":  rt.GrantID,
			"token_id":  rt.ID,
			"client_id": rt.ClientID,
		})
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "refresh token has already been used or revoked")
		return
	}

	if !now.Before(rt.ExpiresAt) {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "refresh token has expired")
		return
	}
	if clientID != rt.ClientID {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "client_id mismatch")
		return
	}

	grant, err := st.GetMCPOAuthGrant(r.Context(), rt.GrantID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "grant is no longer valid")
			return
		}
		slog.WarnContext(r.Context(), "mcp oauth refresh token exchange: failed to load grant",
			"grant_id", rt.GrantID,
			"client_id", clientID,
			"error", err,
		)
		writeOAuthError(w, http.StatusServiceUnavailable, "server_error", "failed to load grant")
		return
	}
	if grant == nil || grant.Revoked || grant.ValidateBoundary() != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "grant is no longer valid")
		return
	}
	if clientID != grant.ClientID || rt.Resource != grant.Resource {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "refresh token does not match grant")
		return
	}

	grantMaxExpiry := grant.CreatedAt.Add(refreshTokenAbsoluteTTL)
	if !now.Before(grantMaxExpiry) {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "grant maximum lifetime exceeded")
		return
	}

	if resource != "" && resource != grant.Resource {
		writeOAuthError(w, http.StatusBadRequest, "invalid_target", "resource mismatch")
		return
	}

	effectiveScopes, err := ResolveRefreshScopes(rawScope, grant.Scopes)
	if err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_scope", err.Error())
		return
	}
	if HasArtifactAppsScope(effectiveScopes) && !s.artifactsAppsEnabled() {
		writeOAuthError(w, http.StatusBadRequest, "invalid_scope", "artifact app scopes are not enabled")
		return
	}
	if slices.Contains(effectiveScopes, ScopeArtifactInvoke) && !s.IsClientTrustedForArtifactInvoke(grant.ClientID) {
		writeOAuthError(w, http.StatusBadRequest, "invalid_scope", "client is not trusted for scope \"mcp:artifact:invoke\"")
		return
	}
	ceiling, ok := CeilingForScopes(effectiveScopes)
	if !ok {
		writeOAuthError(w, http.StatusBadRequest, "invalid_scope", "failed to compute permission ceiling for requested scopes")
		return
	}
	if !CeilingAllowsAll(grant.NormalizedCeiling(), ceiling) {
		writeOAuthError(w, http.StatusBadRequest, "invalid_scope", "requested scopes exceed grant permission ceiling")
		return
	}

	user, err := st.GetUser(r.Context(), rt.UserID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "user account is not eligible")
			return
		}
		slog.WarnContext(r.Context(), "mcp oauth refresh token exchange: failed to load user",
			"grant_id", rt.GrantID,
			"user_id", rt.UserID,
			"error", err,
		)
		writeOAuthError(w, http.StatusServiceUnavailable, "server_error", "failed to load user")
		return
	}
	if !isEligibleOAuthUser(user, s.deps.IsReservedIdentity) {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "user account is not eligible")
		return
	}

	rawAccess, accessHash, err := generateRandomSecret(store.MCPOAuthAccessTokenPrefix)
	if err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to generate access token")
		return
	}
	rawRefresh, refreshHash, err := generateRandomSecret(store.MCPOAuthRefreshTokenPrefix)
	if err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to generate refresh token")
		return
	}
	prefix := rawAccess
	if len(prefix) > 16 {
		prefix = prefix[:16]
	}

	newRefreshRow := &store.MCPOAuthRefreshToken{
		ID:        uuid.NewString(),
		GrantID:   grant.ID,
		ParentID:  rt.ID,
		UserID:    user.ID,
		ClientID:  grant.ClientID,
		TokenHash: refreshHash,
		Resource:  grant.Resource,
		ExpiresAt: minTime(now.Add(refreshTokenIdleTTL), grantMaxExpiry),
		CreatedAt: now,
	}

	newAccessRow := &store.MCPOAuthAccessToken{
		ID:                      uuid.NewString(),
		GrantID:                 grant.ID,
		UserID:                  user.ID,
		ClientID:                grant.ClientID,
		KeyHash:                 accessHash,
		Prefix:                  prefix,
		Resource:                grant.Resource,
		BoundaryKind:            grant.BoundaryKind,
		ProjectID:               grant.ProjectID,
		Scopes:                  effectiveScopes,
		CeilingVersion:          int(ceiling.Version),
		CeilingPermissionIDs:    ceiling.PermissionIDs,
		CeilingPermissionIDsSet: true,
		ExpiresAt:               now.Add(accessTokenTTL),
		CreatedAt:               now,
	}

	rotated, err := st.RotateMCPOAuthRefreshToken(r.Context(), rt.ID, now, newRefreshRow, newAccessRow)
	if err != nil {
		slog.WarnContext(r.Context(), "mcp oauth refresh token exchange: failed to rotate refresh token",
			"grant_id", grant.ID,
			"token_id", rt.ID,
			"client_id", grant.ClientID,
			"error", err,
		)
		writeOAuthError(w, http.StatusServiceUnavailable, "server_error", "failed to rotate refresh token")
		return
	}
	if !rotated {
		// Concurrent reuse or revocation detected on atomic CAS: revoke entire family.
		if err := st.RevokeMCPOAuthGrantFamily(r.Context(), grant.ID, now); err != nil {
			slog.WarnContext(r.Context(), "mcp oauth concurrent refresh token reuse: failed to revoke grant family",
				"grant_id", grant.ID,
				"token_id", rt.ID,
				"client_id", grant.ClientID,
				"error", err,
			)
			s.deps.EmitAuditEvent(r.Context(), "mcp_oauth.refresh_token_reuse", rt.UserID, map[string]any{
				"grant_id":      grant.ID,
				"token_id":      rt.ID,
				"client_id":     grant.ClientID,
				"concurrent":    true,
				"revoke_failed": true,
			})
			writeOAuthError(w, http.StatusServiceUnavailable, "server_error", "failed to revoke compromised grant family")
			return
		}
		s.deps.EmitAuditEvent(r.Context(), "mcp_oauth.refresh_token_reuse", rt.UserID, map[string]any{
			"grant_id":   grant.ID,
			"token_id":   rt.ID,
			"client_id":  grant.ClientID,
			"concurrent": true,
		})
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "refresh token has already been used or revoked")
		return
	}

	s.deps.EmitAuditEvent(r.Context(), "mcp_oauth.token_refreshed", user.ID, map[string]any{
		"grant_id":  grant.ID,
		"token_id":  newAccessRow.ID,
		"client_id": grant.ClientID,
		"scopes":    append([]string(nil), effectiveScopes...),
	})

	writeJSONResponse(w, http.StatusOK, TokenResponse{
		AccessToken:  rawAccess,
		RefreshToken: rawRefresh,
		TokenType:    "Bearer",
		ExpiresIn:    int64(accessTokenTTL.Seconds()),
		Scope:        strings.Join(effectiveScopes, " "),
	})
}

// HandleRevoke handles RFC 7009 POST /oauth/revoke.
func (s *Service) HandleRevoke(w http.ResponseWriter, r *http.Request) {
	if !s.enabled() {
		http.NotFound(w, r)
		return
	}
	if _, ok := s.canonicalEndpoints(); !ok {
		http.NotFound(w, r)
		return
	}

	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")

	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeOAuthError(w, http.StatusMethodNotAllowed, "invalid_request", "method not allowed")
		return
	}

	form, ok := parseOAuthFormBody(w, r)
	if !ok {
		return
	}

	rawToken := strings.TrimSpace(form.Get("token"))
	clientID := strings.TrimSpace(form.Get("client_id"))
	hint := strings.TrimSpace(form.Get("token_type_hint"))
	if rawToken == "" || clientID == "" {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "token and client_id are required")
		return
	}

	st := s.deps.Store()
	if st == nil {
		writeOAuthError(w, http.StatusServiceUnavailable, "server_error", "store unavailable")
		return
	}

	hash := sha256Hex(rawToken)
	now := s.now()

	tryRevokeAccess := func() (bool, error) {
		tok, err := st.GetMCPOAuthAccessTokenByHash(r.Context(), hash)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return false, nil
			}
			return false, err
		}
		if tok == nil {
			return false, nil
		}
		if tok.ClientID != clientID {
			return true, nil
		}
		if !tok.Revoked {
			if err := st.RevokeMCPOAuthAccessToken(r.Context(), tok.ID); err != nil {
				return true, err
			}
			s.deps.EmitAuditEvent(r.Context(), "mcp_oauth.access_token_revoked", tok.UserID, map[string]any{
				"grant_id":   tok.GrantID,
				"token_id":   tok.ID,
				"client_id":  tok.ClientID,
				"token_type": "access_token",
			})
		}
		return true, nil
	}

	tryRevokeRefresh := func() (bool, error) {
		rt, err := st.GetMCPOAuthRefreshTokenByHash(r.Context(), hash)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return false, nil
			}
			return false, err
		}
		if rt == nil {
			return false, nil
		}
		if rt.ClientID != clientID {
			return true, nil
		}
		if err := st.RevokeMCPOAuthGrantFamily(r.Context(), rt.GrantID, now); err != nil {
			return true, err
		}
		s.deps.EmitAuditEvent(r.Context(), "mcp_oauth.grant_revoked_by_refresh_token", rt.UserID, map[string]any{
			"grant_id":   rt.GrantID,
			"token_id":   rt.ID,
			"client_id":  rt.ClientID,
			"token_type": "refresh_token",
		})
		return true, nil
	}

	var revokeErr error
	checkRefreshFirst := hint == "refresh_token" || (hint != "access_token" && strings.HasPrefix(rawToken, store.MCPOAuthRefreshTokenPrefix))
	if checkRefreshFirst {
		found, err := tryRevokeRefresh()
		if err != nil {
			revokeErr = err
		} else if !found {
			_, revokeErr = tryRevokeAccess()
		}
	} else {
		found, err := tryRevokeAccess()
		if err != nil {
			revokeErr = err
		} else if !found {
			_, revokeErr = tryRevokeRefresh()
		}
	}
	if revokeErr != nil {
		slog.WarnContext(r.Context(), "mcp oauth revoke: store operation failed",
			"client_id", clientID,
			"error", revokeErr,
		)
		writeOAuthError(w, http.StatusServiceUnavailable, "server_error", "failed to revoke token")
		return
	}

	// RFC 7009 §2.2: always return 200 OK (no token-existence oracle).
	w.WriteHeader(http.StatusOK)
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

type validatedAccessToken struct {
	user     *store.User
	grant    *store.MCPOAuthGrant
	boundary principal.TokenBoundary
	scopes   []string
	ceiling  permissions.FrozenPermissionCeiling
}

// validateAccessTokenRow runs the shared post-lookup validation for both live
// bearer authentication (ValidateAccessToken) and deferred execution
// revalidation (ValidateAccessTokenForDeferred). Store lookup errors other than
// store.ErrNotFound are returned directly (distinct from ErrInvalidToken /
// ErrUserSuspended) so deferred callers can distinguish transient storage
// failures from confirmed revocation or expiry.
func (s *Service) validateAccessTokenRow(ctx context.Context, st store.Store, tok *store.MCPOAuthAccessToken, touchLastUsed bool) (*validatedAccessToken, error) {
	if tok == nil {
		return nil, ErrInvalidToken
	}
	now := s.now()
	if tok.Revoked || !now.Before(tok.ExpiresAt) {
		return nil, ErrInvalidToken
	}
	if err := tok.ValidateBoundary(); err != nil {
		return nil, ErrInvalidToken
	}
	if HasUnpairedArtifactInvoke(tok.Scopes) {
		return nil, ErrInvalidToken
	}
	ceiling := tok.NormalizedCeiling()
	if ceiling.Version != permissions.CeilingVersionV1 {
		return nil, ErrInvalidToken
	}

	grant, err := st.GetMCPOAuthGrant(ctx, tok.GrantID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, ErrInvalidToken
		}
		return nil, err
	}
	if grant == nil || grant.Revoked || grant.ValidateBoundary() != nil {
		return nil, ErrInvalidToken
	}
	if tok.UserID != grant.UserID || tok.ClientID != grant.ClientID || tok.Resource != grant.Resource ||
		tok.BoundaryKind != grant.BoundaryKind || tok.ProjectID != grant.ProjectID {
		return nil, ErrInvalidToken
	}
	grantCeiling := grant.NormalizedCeiling()
	if grantCeiling.Version != permissions.CeilingVersionV1 || !CeilingAllowsAll(grantCeiling, ceiling) {
		return nil, ErrInvalidToken
	}

	user, err := st.GetUser(ctx, tok.UserID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, ErrInvalidToken
		}
		return nil, err
	}
	if user == nil {
		return nil, ErrInvalidToken
	}
	if user.Status == "suspended" {
		return nil, ErrUserSuspended
	}
	if !isEligibleOAuthUser(user, s.deps.IsReservedIdentity) {
		return nil, ErrInvalidToken
	}

	if touchLastUsed && (tok.LastUsedAt == nil || now.Sub(*tok.LastUsedAt) >= time.Minute) {
		_ = st.TouchMCPOAuthAccessTokenLastUsed(ctx, tok.ID, now)
	}

	boundary := principal.TokenBoundary{
		Kind:      principal.BoundaryKind(tok.BoundaryKind),
		ProjectID: tok.ProjectID,
	}
	if !boundary.Valid() {
		return nil, ErrInvalidToken
	}

	effectiveScopes := slices.Clone(tok.Scopes)
	effectiveCeiling := ceiling
	if !s.artifactsAppsEnabled() && HasArtifactAppsScope(effectiveScopes) {
		remaining := FilterNonArtifactAppsScopes(effectiveScopes)
		if len(remaining) == 0 {
			effectiveScopes = nil
			effectiveCeiling = permissions.FrozenPermissionCeiling{
				Version:       permissions.CeilingVersionV1,
				PermissionIDs: []string{},
			}
		} else if remCeiling, ok := CeilingForScopes(remaining); ok {
			effectiveScopes = remaining
			effectiveCeiling = IntersectCeiling(ceiling, remCeiling)
		} else {
			return nil, ErrInvalidToken
		}
	}

	return &validatedAccessToken{
		user:     user,
		grant:    grant,
		boundary: boundary,
		scopes:   effectiveScopes,
		ceiling:  effectiveCeiling,
	}, nil
}

// ValidateAccessToken validates an opaque scion_oat_* access token and returns
// a *principal.ScopedUserIdentity carrying CredentialKindOAuth, frozen ceiling,
// boundary, resource, and decoration. Fails closed whenever hub.mcp_server or
// hub.mcp_oauth is disabled.
func (s *Service) ValidateAccessToken(ctx context.Context, rawToken string) (*principal.ScopedUserIdentity, error) {
	if !s.enabled() {
		return nil, ErrInvalidToken
	}
	if !strings.HasPrefix(rawToken, store.MCPOAuthAccessTokenPrefix) {
		return nil, ErrInvalidToken
	}
	st := s.deps.Store()
	if st == nil {
		return nil, ErrInvalidToken
	}

	tok, err := st.GetMCPOAuthAccessTokenByHash(ctx, sha256Hex(rawToken))
	if err != nil {
		return nil, ErrInvalidToken
	}

	v, err := s.validateAccessTokenRow(ctx, st, tok, true)
	if err != nil {
		if errors.Is(err, ErrUserSuspended) {
			return nil, ErrUserSuspended
		}
		return nil, ErrInvalidToken
	}

	dec := &principal.CredentialDecoration{
		Kind:      principal.CredentialKindOAuth,
		TokenID:   tok.ID,
		TokenName: v.grant.ClientName,
		Boundary: principal.DecorationBoundary{
			Kind:      tok.BoundaryKind,
			ProjectID: tok.ProjectID,
		},
		ClientID: tok.ClientID,
		GrantID:  tok.GrantID,
		Resource: tok.Resource,
	}

	baseUser := principal.NewAuthenticatedUser(v.user.ID, v.user.Email, v.user.DisplayName, v.user.Role, "oauth")
	return principal.NewOAuthScopedUserIdentity(baseUser, v.boundary, v.scopes, tok.ID, v.ceiling, tok.Resource, dec), nil
}

// DeferredAccessTokenCheck specifies the expected bindings for revalidating a
// persisted OAuth access token row during deferred execution (such as
// interactive artifact app dispatch, owner fetch, and response).
type DeferredAccessTokenCheck struct {
	AccessTokenID       string
	GrantID             string
	UserID              string
	ClientID            string
	Audience            string
	ProjectID           string
	RequiredScopes      []string
	RequiredPermissions []string
	// BaseUser optionally overrides the wrapped AuthenticatedUser (for example
	// with view-as-member context applied by the caller). When nil, a fresh
	// AuthenticatedUser is constructed from the loaded store.User.
	BaseUser principal.UserIdentity
}

// ValidateAccessTokenForDeferred revalidates an OAuth access token by its
// persisted row ID using the shared post-lookup validation in token.go.
// It returns ErrInvalidToken / ErrUserSuspended on confirmed revocation,
// expiry, feature-flag disablement, or binding mismatch, and a distinct error
// on transient storage failures.
func (s *Service) ValidateAccessTokenForDeferred(ctx context.Context, req DeferredAccessTokenCheck) (*principal.ScopedUserIdentity, error) {
	if !s.enabled() || !s.artifactsAppsEnabled() {
		return nil, ErrInvalidToken
	}
	if req.AccessTokenID == "" || req.GrantID == "" || req.UserID == "" || req.ClientID == "" || req.Audience == "" || req.ProjectID == "" {
		return nil, ErrInvalidToken
	}
	ep, ok := s.canonicalEndpoints()
	if !ok || ep.ResourceURL != req.Audience {
		return nil, ErrInvalidToken
	}
	st := s.deps.Store()
	if st == nil {
		return nil, errors.New("mcpoauth: store unavailable")
	}

	tok, err := st.GetMCPOAuthAccessToken(ctx, req.AccessTokenID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, ErrInvalidToken
		}
		return nil, err
	}

	v, err := s.validateAccessTokenRow(ctx, st, tok, false)
	if err != nil {
		return nil, err
	}

	if tok.UserID != req.UserID || tok.GrantID != req.GrantID || tok.ClientID != req.ClientID || tok.Resource != req.Audience {
		return nil, ErrInvalidToken
	}
	if HasUnpairedArtifactInvoke(v.grant.Scopes) {
		return nil, ErrInvalidToken
	}
	if v.boundary.Kind == principal.BoundaryKindProject && v.boundary.ProjectID != req.ProjectID {
		return nil, ErrInvalidToken
	}

	for _, sc := range req.RequiredScopes {
		if !slices.Contains(v.scopes, sc) || !slices.Contains(v.grant.Scopes, sc) {
			return nil, ErrInvalidToken
		}
	}
	grantCeiling := v.grant.NormalizedCeiling()
	for _, permID := range req.RequiredPermissions {
		if !v.ceiling.Allows(permID) || !grantCeiling.Allows(permID) {
			return nil, ErrInvalidToken
		}
	}

	active, clientErr := s.isActiveClientForScopes(ctx, st, v.grant.ClientKind, tok.ClientID, req.RequiredScopes)
	if clientErr != nil {
		return nil, clientErr
	}
	if !active {
		return nil, ErrInvalidToken
	}

	baseUser := req.BaseUser
	if baseUser == nil {
		baseUser = principal.NewAuthenticatedUser(v.user.ID, v.user.Email, v.user.DisplayName, v.user.Role, "app-deferred")
	}
	return principal.NewOAuthScopedUserIdentityForDeferred(baseUser, v.boundary, v.scopes, tok.ID, v.ceiling, tok.Resource), nil
}

// IsClientTrustedForArtifactInvoke reports whether clientID is an
// operator-configured static client whose AllowedScopes explicitly include both
// mcp:artifact:read and mcp:artifact:invoke. Fail-closed: DCR, CIMD, unknown,
// and unrestricted static clients (empty AllowedScopes) return false.
func (s *Service) IsClientTrustedForArtifactInvoke(clientID string) bool {
	if s == nil || s.deps == nil || strings.TrimSpace(clientID) == "" {
		return false
	}
	for _, sc := range s.deps.StaticClients() {
		if sc.ClientID == clientID {
			return len(sc.AllowedScopes) > 0 &&
				slices.Contains(sc.AllowedScopes, ScopeArtifactRead) &&
				slices.Contains(sc.AllowedScopes, ScopeArtifactInvoke)
		}
	}
	return false
}

func (s *Service) isActiveClientForScopes(ctx context.Context, st store.Store, clientKind, clientID string, requiredScopes []string) (bool, error) {
	requiresInvoke := slices.Contains(requiredScopes, ScopeArtifactInvoke)
	switch clientKind {
	case store.MCPOAuthClientKindStatic:
		for _, sc := range s.deps.StaticClients() {
			if sc.ClientID == clientID {
				if requiresInvoke {
					// Fail closed: interactive app invocation requires explicit
					// operator host trust (non-empty AllowedScopes naming both
					// mcp:artifact:read and mcp:artifact:invoke). Unrestricted
					// static clients remain preview-only.
					if len(sc.AllowedScopes) == 0 ||
						!slices.Contains(sc.AllowedScopes, ScopeArtifactRead) ||
						!slices.Contains(sc.AllowedScopes, ScopeArtifactInvoke) {
						return false, nil
					}
				}
				if len(sc.AllowedScopes) > 0 {
					for _, reqScope := range requiredScopes {
						if !slices.Contains(sc.AllowedScopes, reqScope) {
							return false, nil
						}
					}
				}
				return true, nil
			}
		}
		return false, nil
	case store.MCPOAuthClientKindDCR:
		if requiresInvoke {
			return false, nil
		}
		c, err := st.GetMCPOAuthClientByClientID(ctx, clientID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return false, nil
			}
			return false, err
		}
		if c == nil {
			return false, nil
		}
		if c.ExpiresAt != nil && !s.now().Before(*c.ExpiresAt) {
			return false, nil
		}
		if len(c.AllowedScopes) > 0 {
			for _, reqScope := range requiredScopes {
				if !slices.Contains(c.AllowedScopes, reqScope) {
					return false, nil
				}
			}
		}
		return true, nil
	case store.MCPOAuthClientKindCIMD:
		if requiresInvoke {
			return false, nil
		}
		resolved, ok := s.resolveCIMDClient(ctx, clientID)
		if !ok || resolved == nil {
			return false, nil
		}
		if resolved.ScopeRestricted {
			for _, reqScope := range requiredScopes {
				if !slices.Contains(resolved.AllowedScopes, reqScope) {
					return false, nil
				}
			}
		}
		return true, nil
	default:
		return false, nil
	}
}

func verifyPKCES256(verifier, expectedChallenge string) bool {
	if !isValidPKCEVerifier(verifier) || !isValidPKCEChallenge(expectedChallenge) {
		return false
	}
	sum := sha256.Sum256([]byte(verifier))
	computed := base64.RawURLEncoding.EncodeToString(sum[:])
	return subtle.ConstantTimeCompare([]byte(computed), []byte(expectedChallenge)) == 1
}

func isEligibleOAuthUser(user *store.User, isReserved func(string) bool) bool {
	if user == nil || user.Status != "active" || !user.IsHumanKind() {
		return false
	}
	if isReserved != nil && isReserved(user.Email) {
		return false
	}
	return true
}

// IsErrUserSuspended reports whether err indicates a suspended user account.
func IsErrUserSuspended(err error) bool {
	return errors.Is(err, ErrUserSuspended)
}
