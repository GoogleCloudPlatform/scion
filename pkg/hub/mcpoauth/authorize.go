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
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"html"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
)

const maxConsentBodyBytes = 16 << 10

// HandleAuthorize handles GET /oauth/authorize on the Web origin.
// Any failure in client_id or redirect_uri renders an error directly without
// redirecting (open-redirect protection).
func (s *Service) HandleAuthorize(w http.ResponseWriter, r *http.Request) {
	if !s.enabled() {
		http.NotFound(w, r)
		return
	}
	ep, ok := s.canonicalEndpoints()
	if !ok {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		renderDirectError(w, http.StatusMethodNotAllowed, "Method not allowed.")
		return
	}

	q := r.URL.Query()
	clientID := strings.TrimSpace(q.Get("client_id"))
	redirectURI := strings.TrimSpace(q.Get("redirect_uri"))
	state := q.Get("state")

	client, found := s.ResolveClient(r.Context(), clientID)
	if !found {
		renderDirectError(w, http.StatusBadRequest, "Unknown or invalid OAuth client_id.")
		return
	}
	if !ValidateRedirectURI(client.RedirectURIs, redirectURI) {
		renderDirectError(w, http.StatusBadRequest, "Invalid or unregistered redirect_uri.")
		return
	}

	// client_id and redirect_uri are verified; protocol errors may now redirect.
	responseType := strings.TrimSpace(q.Get("response_type"))
	if responseType != "code" {
		redirectOAuthError(w, r, redirectURI, "unsupported_response_type", "response_type must be code", state)
		return
	}

	codeChallengeMethod := strings.TrimSpace(q.Get("code_challenge_method"))
	codeChallenge := strings.TrimSpace(q.Get("code_challenge"))
	if codeChallengeMethod != "S256" || !isValidPKCEChallenge(codeChallenge) {
		redirectOAuthError(w, r, redirectURI, "invalid_request", "PKCE S256 code_challenge is required", state)
		return
	}

	resource := strings.TrimSpace(q.Get("resource"))
	if resource != ep.ResourceURL {
		redirectOAuthError(w, r, redirectURI, "invalid_target", "resource must match the canonical MCP server URL", state)
		return
	}

	scopes, err := ValidateAndNormalizeScopes(q.Get("scope"), client.AllowedScopes)
	if err != nil {
		redirectOAuthError(w, r, redirectURI, "invalid_scope", err.Error(), state)
		return
	}

	st := s.deps.Store()
	if st == nil {
		renderDirectError(w, http.StatusServiceUnavailable, "Authorization server storage unavailable.")
		return
	}

	now := s.now()
	reqID := uuid.NewString()
	authReq := &store.MCPOAuthAuthRequest{
		ID:            reqID,
		ClientID:      client.ClientID,
		ClientName:    client.ClientName,
		ClientKind:    client.ClientKind,
		RedirectURI:   redirectURI,
		CodeChallenge: codeChallenge,
		Resource:      resource,
		Scopes:        scopes,
		State:         state,
		ExpiresAt:     now.Add(authRequestTTL),
		CreatedAt:     now,
	}
	if err := st.CreateMCPOAuthAuthRequest(r.Context(), authReq); err != nil {
		renderDirectError(w, http.StatusInternalServerError, "Failed to persist authorization request.")
		return
	}

	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	consentPath := "/oauth/consent/" + reqID
	if s.deps.HasActiveWebSession(r) {
		http.Redirect(w, r, consentPath, http.StatusFound)
		return
	}
	loginURL := "/auth/login?returnTo=" + url.QueryEscape(consentPath)
	http.Redirect(w, r, loginURL, http.StatusFound)
}

// ConsentViewResponse is the sanitized display payload returned by
// GET /api/v1/oauth/consent/{id}. It never includes code_challenge or hashes.
type ConsentViewResponse struct {
	ID           string    `json:"id"`
	ClientID     string    `json:"client_id"`
	ClientName   string    `json:"client_name"`
	ClientKind   string    `json:"client_kind"`
	RedirectHost string    `json:"redirect_host"`
	Scopes       []string  `json:"scopes"`
	Resource     string    `json:"resource"`
	ExpiresAt    time.Time `json:"expires_at"`
}

// ConsentDecisionRequest is the JSON body for POST /api/v1/oauth/consent/{id}.
type ConsentDecisionRequest struct {
	Decision     string `json:"decision"`
	BoundaryKind string `json:"boundary_kind,omitempty"`
	ProjectID    string `json:"project_id,omitempty"`
}

// ConsentDecisionResponse is returned by POST /api/v1/oauth/consent/{id}.
type ConsentDecisionResponse struct {
	RedirectURL string `json:"redirect_url"`
}

// HandleConsent dispatches GET and POST /api/v1/oauth/consent/{id}.
func (s *Service) HandleConsent(w http.ResponseWriter, r *http.Request, requestID string) {
	if !s.enabled() {
		http.NotFound(w, r)
		return
	}
	if _, ok := s.canonicalEndpoints(); !ok {
		http.NotFound(w, r)
		return
	}
	switch r.Method {
	case http.MethodGet:
		s.handleConsentGet(w, r, requestID)
	case http.MethodPost:
		s.handleConsentPost(w, r, requestID)
	default:
		w.Header().Set("Allow", "GET, POST")
		writeOAuthError(w, http.StatusMethodNotAllowed, "invalid_request", "method not allowed")
	}
}

func (s *Service) handleConsentGet(w http.ResponseWriter, r *http.Request, requestID string) {
	if _, err := s.deps.InteractiveHumanCaller(r); err != nil {
		writeCallerAuthError(w, err)
		return
	}
	st := s.deps.Store()
	if st == nil {
		writeOAuthError(w, http.StatusServiceUnavailable, "server_error", "store unavailable")
		return
	}
	authReq, err := st.GetMCPOAuthAuthRequest(r.Context(), requestID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidInput) {
			writeOAuthError(w, http.StatusNotFound, "not_found", "authorization request not found")
			return
		}
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to load authorization request")
		return
	}
	now := s.now()
	if authReq.ConsumedAt != nil || !now.Before(authReq.ExpiresAt) {
		writeOAuthError(w, http.StatusGone, "invalid_request", "authorization request has expired or was already used")
		return
	}

	redirectHost := ""
	if u, err := url.Parse(authReq.RedirectURI); err == nil {
		redirectHost = u.Host
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	writeJSONResponse(w, http.StatusOK, ConsentViewResponse{
		ID:           authReq.ID,
		ClientID:     authReq.ClientID,
		ClientName:   authReq.ClientName,
		ClientKind:   authReq.ClientKind,
		RedirectHost: redirectHost,
		Scopes:       authReq.Scopes,
		Resource:     authReq.Resource,
		ExpiresAt:    authReq.ExpiresAt,
	})
}

func (s *Service) handleConsentPost(w http.ResponseWriter, r *http.Request, requestID string) {
	user, err := s.deps.InteractiveHumanCaller(r)
	if err != nil {
		writeCallerAuthError(w, err)
		return
	}
	st := s.deps.Store()
	if st == nil {
		writeOAuthError(w, http.StatusServiceUnavailable, "server_error", "store unavailable")
		return
	}

	var body ConsentDecisionRequest
	dec := json.NewDecoder(io.LimitReader(r.Body, maxConsentBodyBytes+1))
	if err := dec.Decode(&body); err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "invalid JSON request body")
		return
	}
	decision := strings.TrimSpace(strings.ToLower(body.Decision))
	if decision != "approve" && decision != "deny" {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "decision must be approve or deny")
		return
	}

	authReq, err := st.GetMCPOAuthAuthRequest(r.Context(), requestID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidInput) {
			writeOAuthError(w, http.StatusNotFound, "not_found", "authorization request not found")
			return
		}
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to load authorization request")
		return
	}

	now := s.now()
	if authReq.ConsumedAt != nil || !now.Before(authReq.ExpiresAt) {
		writeOAuthError(w, http.StatusConflict, "invalid_request", "authorization request has expired or was already used")
		return
	}

	if decision == "deny" {
		consumed, err := st.ConsumeMCPOAuthAuthRequest(r.Context(), authReq.ID, now)
		if err != nil {
			writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to consume authorization request")
			return
		}
		if !consumed {
			writeOAuthError(w, http.StatusConflict, "invalid_request", "authorization request has expired or was already used")
			return
		}
		s.deps.EmitAuditEvent(r.Context(), "mcp_oauth.consent_denied", user.ID(), map[string]any{
			"client_id": authReq.ClientID,
		})
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Pragma", "no-cache")
		writeJSONResponse(w, http.StatusOK, ConsentDecisionResponse{
			RedirectURL: buildOAuthErrorRedirect(authReq.RedirectURI, "access_denied", "user denied the authorization request", authReq.State),
		})
		return
	}

	// Approve path: validate boundary_kind & project_id.
	boundaryKind := strings.TrimSpace(strings.ToLower(body.BoundaryKind))
	projectID := strings.TrimSpace(body.ProjectID)
	if boundaryKind == "" {
		boundaryKind = string(permissions.BoundaryKindHub)
	}
	if !permissions.ValidBoundary(permissions.BoundaryKind(boundaryKind), projectID) {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "invalid boundary_kind or project_id")
		return
	}
	if boundaryKind == string(permissions.BoundaryKindProject) {
		if _, err := uuid.Parse(projectID); err != nil {
			writeOAuthError(w, http.StatusBadRequest, "invalid_request", "project_id must be a valid UUID")
			return
		}
		allowed, err := s.deps.CanAccessProject(r.Context(), user, projectID)
		if err != nil {
			writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to verify project membership")
			return
		}
		if !allowed {
			writeOAuthError(w, http.StatusForbidden, "access_denied", "caller cannot access the selected project")
			return
		}
	}

	ceiling, ok := CeilingForScopes(authReq.Scopes)
	if !ok {
		writeOAuthError(w, http.StatusBadRequest, "invalid_scope", "failed to compute permission ceiling for requested scopes")
		return
	}

	rawCode, codeHash, err := generateRandomSecret("")
	if err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to generate authorization code")
		return
	}

	grantID := uuid.NewString()
	grant := &store.MCPOAuthGrant{
		ID:                      grantID,
		UserID:                  user.ID(),
		ClientID:                authReq.ClientID,
		ClientName:              authReq.ClientName,
		ClientKind:              authReq.ClientKind,
		Resource:                authReq.Resource,
		BoundaryKind:            boundaryKind,
		ProjectID:               projectID,
		Scopes:                  authReq.Scopes,
		CeilingVersion:          int(ceiling.Version),
		CeilingPermissionIDs:    ceiling.PermissionIDs,
		CeilingPermissionIDsSet: true,
		CreatedAt:               now,
		UpdatedAt:               now,
	}
	codeRow := &store.MCPOAuthAuthCode{
		ID:            uuid.NewString(),
		CodeHash:      codeHash,
		GrantID:       grantID,
		UserID:        user.ID(),
		ClientID:      authReq.ClientID,
		RedirectURI:   authReq.RedirectURI,
		CodeChallenge: authReq.CodeChallenge,
		Resource:      authReq.Resource,
		Scopes:        authReq.Scopes,
		ExpiresAt:     now.Add(authCodeTTL),
		CreatedAt:     now,
	}

	approved, err := st.ApproveMCPOAuthConsent(r.Context(), authReq.ID, now, grant, codeRow)
	if err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to record consent approval")
		return
	}
	if !approved {
		writeOAuthError(w, http.StatusConflict, "invalid_request", "authorization request has expired or was already used")
		return
	}

	s.deps.EmitAuditEvent(r.Context(), "mcp_oauth.consent_approved", user.ID(), map[string]any{
		"grant_id":      grantID,
		"client_id":     authReq.ClientID,
		"boundary_kind": boundaryKind,
		"project_id":    projectID,
	})

	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	writeJSONResponse(w, http.StatusOK, ConsentDecisionResponse{
		RedirectURL: buildOAuthCodeRedirect(authReq.RedirectURI, rawCode, authReq.State),
	})
}

func writeCallerAuthError(w http.ResponseWriter, err error) {
	if errors.Is(err, ErrCallerUnauthenticated) {
		writeOAuthError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}
	writeOAuthError(w, http.StatusForbidden, "access_denied", "an active human interactive web session is required")
}

func renderDirectError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, "<!doctype html><html><head><title>OAuth Error</title></head><body><h1>Authorization Error</h1><p>"+html.EscapeString(msg)+"</p></body></html>")
}

func redirectOAuthError(w http.ResponseWriter, r *http.Request, redirectURI, code, desc, state string) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	http.Redirect(w, r, buildOAuthErrorRedirect(redirectURI, code, desc, state), http.StatusFound)
}

func buildOAuthErrorRedirect(redirectURI, code, desc, state string) string {
	u, err := url.Parse(redirectURI)
	if err != nil {
		return redirectURI
	}
	q := u.Query()
	q.Set("error", code)
	if desc != "" {
		q.Set("error_description", desc)
	}
	if state != "" {
		q.Set("state", state)
	}
	u.RawQuery = q.Encode()
	return u.String()
}

func buildOAuthCodeRedirect(redirectURI, code, state string) string {
	u, err := url.Parse(redirectURI)
	if err != nil {
		return redirectURI
	}
	q := u.Query()
	q.Set("code", code)
	if state != "" {
		q.Set("state", state)
	}
	u.RawQuery = q.Encode()
	return u.String()
}

func isValidPKCEChallenge(s string) bool {
	if len(s) < 43 || len(s) > 128 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

func isValidPKCEVerifier(s string) bool {
	if len(s) < 43 || len(s) > 128 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '.' || c == '_' || c == '~') {
			return false
		}
	}
	return true
}

func generateRandomSecret(prefix string) (raw string, hashHex string, err error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", "", err
	}
	raw = prefix + base64.RawURLEncoding.EncodeToString(buf)
	hashHex = sha256Hex(raw)
	return raw, hashHex, nil
}

func sha256Hex(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}
