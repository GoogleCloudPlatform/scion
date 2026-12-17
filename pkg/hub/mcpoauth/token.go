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
	"mime"
	"net/http"
	"net/url"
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
	AccessToken string `json:"access_token"`
	TokenType   string `json:"token_type"`
	ExpiresIn   int64  `json:"expires_in"`
	Scope       string `json:"scope,omitempty"`
}

// HandleToken handles POST /oauth/token (grant_type=authorization_code in P1).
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

	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || !strings.EqualFold(mediaType, "application/x-www-form-urlencoded") {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "Content-Type must be application/x-www-form-urlencoded")
		return
	}

	rawBody, err := io.ReadAll(io.LimitReader(r.Body, maxTokenBodyBytes+1))
	if err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "failed to read request body")
		return
	}
	if len(rawBody) > maxTokenBodyBytes {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "request body too large")
		return
	}
	form, err := url.ParseQuery(string(rawBody))
	if err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "invalid form-encoded body")
		return
	}

	grantType := strings.TrimSpace(form.Get("grant_type"))
	if grantType != "authorization_code" {
		writeOAuthError(w, http.StatusBadRequest, "unsupported_grant_type", "only authorization_code grant_type is supported")
		return
	}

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
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "invalid authorization code")
		return
	}

	now := s.now()
	if codeRow.ConsumedAt != nil {
		// Replay detected: revoke the entire grant family and emit security audit event.
		_ = st.RevokeMCPOAuthGrantFamily(r.Context(), codeRow.GrantID, now)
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
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "PKCE code_verifier verification failed")
		return
	}

	grant, err := st.GetMCPOAuthGrant(r.Context(), codeRow.GrantID)
	if err != nil || grant.Revoked || grant.ValidateBoundary() != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "grant is no longer valid")
		return
	}

	user, err := st.GetUser(r.Context(), codeRow.UserID)
	if err != nil || !isEligibleOAuthUser(user, s.deps.IsReservedIdentity) {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "user account is not eligible")
		return
	}

	rawToken, keyHash, err := generateRandomSecret(store.MCPOAuthAccessTokenPrefix)
	if err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to generate access token")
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

	minted, err := st.ConsumeMCPOAuthAuthCodeAndMintAccessToken(r.Context(), codeRow.ID, now, tokenRow)
	if err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to exchange authorization code")
		return
	}
	if !minted {
		// Concurrent replay detected on atomic CAS.
		_ = st.RevokeMCPOAuthGrantFamily(r.Context(), codeRow.GrantID, now)
		s.deps.EmitAuditEvent(r.Context(), "mcp_oauth.auth_code_replay", codeRow.UserID, map[string]any{
			"grant_id":  codeRow.GrantID,
			"client_id": codeRow.ClientID,
		})
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "authorization code has already been used")
		return
	}

	s.deps.EmitAuditEvent(r.Context(), "mcp_oauth.token_issued", user.ID, map[string]any{
		"grant_id":  grant.ID,
		"token_id":  tokenRow.ID,
		"client_id": grant.ClientID,
	})

	writeJSONResponse(w, http.StatusOK, TokenResponse{
		AccessToken: rawToken,
		TokenType:   "Bearer",
		ExpiresIn:   int64(accessTokenTTL.Seconds()),
		Scope:       strings.Join(tokenRow.Scopes, " "),
	})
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

	now := s.now()
	if tok.Revoked || !now.Before(tok.ExpiresAt) {
		return nil, ErrInvalidToken
	}
	if err := tok.ValidateBoundary(); err != nil {
		return nil, ErrInvalidToken
	}
	ceiling := tok.NormalizedCeiling()
	if ceiling.Version != permissions.CeilingVersionV1 {
		return nil, ErrInvalidToken
	}

	grant, err := st.GetMCPOAuthGrant(ctx, tok.GrantID)
	if err != nil || grant.Revoked {
		return nil, ErrInvalidToken
	}

	user, err := st.GetUser(ctx, tok.UserID)
	if err != nil {
		return nil, ErrInvalidToken
	}
	if user.Status == "suspended" {
		return nil, ErrUserSuspended
	}
	if !isEligibleOAuthUser(user, s.deps.IsReservedIdentity) {
		return nil, ErrInvalidToken
	}

	if tok.LastUsedAt == nil || now.Sub(*tok.LastUsedAt) >= time.Minute {
		_ = st.TouchMCPOAuthAccessTokenLastUsed(ctx, tok.ID, now)
	}

	boundary := principal.TokenBoundary{
		Kind:      principal.BoundaryKind(tok.BoundaryKind),
		ProjectID: tok.ProjectID,
	}
	if !boundary.Valid() {
		return nil, ErrInvalidToken
	}

	dec := &principal.CredentialDecoration{
		Kind:      principal.CredentialKindOAuth,
		TokenID:   tok.ID,
		TokenName: grant.ClientName,
		Boundary: principal.DecorationBoundary{
			Kind:      tok.BoundaryKind,
			ProjectID: tok.ProjectID,
		},
		ClientID: tok.ClientID,
		GrantID:  tok.GrantID,
		Resource: tok.Resource,
	}

	baseUser := principal.NewAuthenticatedUser(user.ID, user.Email, user.DisplayName, user.Role, "oauth")
	return principal.NewOAuthScopedUserIdentity(baseUser, boundary, tok.Scopes, tok.ID, ceiling, tok.Resource, dec), nil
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
