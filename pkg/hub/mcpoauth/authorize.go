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
	"mime"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
)

const (
	maxConsentBodyBytes           = 16 << 10
	defaultAuthorizeRatePerMin    = 30.0
	defaultAuthorizeBurst         = 60
	defaultAuthorizeLimiterMaxIPs = 10000
)

// HandleAuthorize handles GET /oauth/authorize on the Web origin.
// Any failure in client_id or redirect_uri renders an error directly without
// redirecting (open-redirect protection).
func (s *Service) HandleAuthorize(w http.ResponseWriter, r *http.Request) {
	if !s.enabled() {
		s.refuseNotFound(w, r, RefusalEndpointAuthorize, RefusalReasonFeatureDisabled)
		return
	}
	ep, ok := s.canonicalEndpoints()
	if !ok {
		s.refuseNotFound(w, r, RefusalEndpointAuthorize, RefusalReasonEndpointsUnconfigured)
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		s.refuseDirect(w, r, RefusalEndpointAuthorize, http.StatusMethodNotAllowed, "invalid_request", RefusalReasonMethodNotAllowed, "", "Method not allowed.")
		return
	}

	now := s.now()
	if s.rt != nil && s.rt.authorizeLimiter != nil && !s.rt.authorizeLimiter.allow(s.extractClientIP(r), now) {
		w.Header().Set("Retry-After", "2")
		s.refuseDirect(w, r, RefusalEndpointAuthorize, http.StatusTooManyRequests, "temporarily_unavailable", RefusalReasonRateLimited, "", "Too many authorization requests. Please try again shortly.")
		return
	}

	q := r.URL.Query()
	clientID := strings.TrimSpace(q.Get("client_id"))
	redirectURI := strings.TrimSpace(q.Get("redirect_uri"))
	state := q.Get("state")

	client, found := s.ResolveClient(r.Context(), clientID)
	if !found {
		s.refuseDirect(w, r, RefusalEndpointAuthorize, http.StatusBadRequest, "invalid_client", RefusalReasonUnknownClient, clientID, "Unknown or invalid OAuth client_id.")
		return
	}
	if !ValidateRedirectURI(client.RedirectURIs, redirectURI) {
		s.refuseDirect(w, r, RefusalEndpointAuthorize, http.StatusBadRequest, "invalid_request", RefusalReasonBadRedirect, client.ClientID, "Invalid or unregistered redirect_uri.")
		return
	}

	// client_id and redirect_uri are verified; protocol errors may now redirect.
	responseType := strings.TrimSpace(q.Get("response_type"))
	if responseType != "code" {
		s.refuseRedirect(w, r, RefusalEndpointAuthorize, redirectURI, "unsupported_response_type", "response_type must be code", state, RefusalReasonUnsupportedResponseType, client.ClientID)
		return
	}

	codeChallengeMethod := strings.TrimSpace(q.Get("code_challenge_method"))
	codeChallenge := strings.TrimSpace(q.Get("code_challenge"))
	if codeChallengeMethod != "S256" || !isValidPKCEChallenge(codeChallenge) {
		s.refuseRedirect(w, r, RefusalEndpointAuthorize, redirectURI, "invalid_request", "PKCE S256 code_challenge is required", state, RefusalReasonInvalidPKCE, client.ClientID)
		return
	}

	resource := strings.TrimSpace(q.Get("resource"))
	if resource != ep.ResourceURL {
		s.refuseRedirect(w, r, RefusalEndpointAuthorize, redirectURI, "invalid_target", "resource must match the canonical MCP server URL", state, RefusalReasonResourceMismatch, client.ClientID)
		return
	}

	scopes, err := ValidateAndNormalizeScopesWithPolicy(q.Get("scope"), q.Has("scope"), client.AllowedScopes, client.ScopeRestricted, s.artifactsAppsEnabled())
	if err != nil {
		s.refuseRedirect(w, r, RefusalEndpointAuthorize, redirectURI, "invalid_scope", err.Error(), state, scopeErrorReason(err), client.ClientID)
		return
	}

	st := s.deps.Store()
	if st == nil {
		s.refuseDirect(w, r, RefusalEndpointAuthorize, http.StatusServiceUnavailable, "server_error", RefusalReasonStoreUnavailable, client.ClientID, "Authorization server storage unavailable.")
		return
	}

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
		s.refuseDirect(w, r, RefusalEndpointAuthorize, http.StatusInternalServerError, "server_error", RefusalReasonStoreError, client.ClientID, "Failed to persist authorization request.")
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
	Decision              string `json:"decision"`
	BoundaryKind          string `json:"boundary_kind,omitempty"`
	ProjectID             string `json:"project_id,omitempty"`
	ApproveArtifactInvoke *bool  `json:"approve_artifact_invoke,omitempty"`
}

// ConsentDecisionResponse is returned by POST /api/v1/oauth/consent/{id}.
type ConsentDecisionResponse struct {
	RedirectURL string `json:"redirect_url"`
}

// HandleConsent dispatches GET and POST /api/v1/oauth/consent/{id}.
func (s *Service) HandleConsent(w http.ResponseWriter, r *http.Request, requestID string) {
	if !s.enabled() {
		s.refuseNotFound(w, r, RefusalEndpointConsent, RefusalReasonFeatureDisabled)
		return
	}
	if _, ok := s.canonicalEndpoints(); !ok {
		s.refuseNotFound(w, r, RefusalEndpointConsent, RefusalReasonEndpointsUnconfigured)
		return
	}
	switch r.Method {
	case http.MethodGet:
		s.handleConsentGet(w, r, requestID)
	case http.MethodPost:
		s.handleConsentPost(w, r, requestID)
	default:
		w.Header().Set("Allow", "GET, POST")
		s.refuseJSON(w, r, RefusalEndpointConsent, http.StatusMethodNotAllowed, "invalid_request", "method not allowed", RefusalReasonMethodNotAllowed, "")
	}
}

func (s *Service) handleConsentGet(w http.ResponseWriter, r *http.Request, requestID string) {
	if _, err := s.deps.InteractiveHumanCaller(r); err != nil {
		s.refuseCallerAuth(w, r, RefusalEndpointConsent, err)
		return
	}
	st := s.deps.Store()
	if st == nil {
		s.refuseJSON(w, r, RefusalEndpointConsent, http.StatusServiceUnavailable, "server_error", "store unavailable", RefusalReasonStoreUnavailable, "")
		return
	}
	authReq, err := st.GetMCPOAuthAuthRequest(r.Context(), requestID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidInput) {
			s.refuseJSON(w, r, RefusalEndpointConsent, http.StatusNotFound, "not_found", "authorization request not found", RefusalReasonAuthRequestNotFound, "")
			return
		}
		s.refuseJSON(w, r, RefusalEndpointConsent, http.StatusInternalServerError, "server_error", "failed to load authorization request", RefusalReasonStoreError, "")
		return
	}
	now := s.now()
	if authReq.ConsumedAt != nil || !now.Before(authReq.ExpiresAt) {
		s.refuseJSON(w, r, RefusalEndpointConsent, http.StatusGone, "invalid_request", "authorization request has expired or was already used", RefusalReasonAuthRequestExpired, authReq.ClientID)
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
	if isCrossSiteConsentRequest(r) {
		s.refuseJSON(w, r, RefusalEndpointConsent, http.StatusForbidden, "access_denied", "cross-site request rejected", RefusalReasonCrossSiteRequest, "")
		return
	}
	if !isJSONContentType(r) {
		s.refuseJSON(w, r, RefusalEndpointConsent, http.StatusUnsupportedMediaType, "invalid_request", "Content-Type must be application/json", RefusalReasonInvalidContentType, "")
		return
	}
	user, err := s.deps.InteractiveHumanCaller(r)
	if err != nil {
		s.refuseCallerAuth(w, r, RefusalEndpointConsent, err)
		return
	}
	st := s.deps.Store()
	if st == nil {
		s.refuseJSON(w, r, RefusalEndpointConsent, http.StatusServiceUnavailable, "server_error", "store unavailable", RefusalReasonStoreUnavailable, "")
		return
	}

	var body ConsentDecisionRequest
	dec := json.NewDecoder(io.LimitReader(r.Body, maxConsentBodyBytes+1))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		s.refuseJSON(w, r, RefusalEndpointConsent, http.StatusBadRequest, "invalid_request", "invalid JSON request body", RefusalReasonInvalidBody, "")
		return
	}
	decision := strings.TrimSpace(strings.ToLower(body.Decision))
	if decision != "approve" && decision != "deny" {
		s.refuseJSON(w, r, RefusalEndpointConsent, http.StatusBadRequest, "invalid_request", "decision must be approve or deny", RefusalReasonInvalidDecision, "")
		return
	}

	authReq, err := st.GetMCPOAuthAuthRequest(r.Context(), requestID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidInput) {
			s.refuseJSON(w, r, RefusalEndpointConsent, http.StatusNotFound, "not_found", "authorization request not found", RefusalReasonAuthRequestNotFound, "")
			return
		}
		s.refuseJSON(w, r, RefusalEndpointConsent, http.StatusInternalServerError, "server_error", "failed to load authorization request", RefusalReasonStoreError, "")
		return
	}

	now := s.now()
	if authReq.ConsumedAt != nil || !now.Before(authReq.ExpiresAt) {
		s.refuseJSON(w, r, RefusalEndpointConsent, http.StatusConflict, "invalid_request", "authorization request has expired or was already used", RefusalReasonAuthRequestExpired, authReq.ClientID)
		return
	}

	if decision == "deny" {
		consumed, err := st.ConsumeMCPOAuthAuthRequest(r.Context(), authReq.ID, now)
		if err != nil {
			s.refuseJSON(w, r, RefusalEndpointConsent, http.StatusInternalServerError, "server_error", "failed to consume authorization request", RefusalReasonStoreError, authReq.ClientID)
			return
		}
		if !consumed {
			s.refuseJSON(w, r, RefusalEndpointConsent, http.StatusConflict, "invalid_request", "authorization request has expired or was already used", RefusalReasonAuthRequestExpired, authReq.ClientID)
			return
		}
		s.logRefusal(r.Context(), RefusalEndpointConsent, http.StatusOK, "access_denied", RefusalReasonUserDenied, authReq.ClientID)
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
		s.refuseJSON(w, r, RefusalEndpointConsent, http.StatusBadRequest, "invalid_request", "invalid boundary_kind or project_id", RefusalReasonInvalidBoundary, authReq.ClientID)
		return
	}
	if boundaryKind == string(permissions.BoundaryKindProject) {
		if _, err := uuid.Parse(projectID); err != nil {
			s.refuseJSON(w, r, RefusalEndpointConsent, http.StatusBadRequest, "invalid_request", "project_id must be a valid UUID", RefusalReasonInvalidBoundary, authReq.ClientID)
			return
		}
		allowed, err := s.deps.CanAccessProject(r.Context(), user, projectID)
		if err != nil {
			s.refuseJSON(w, r, RefusalEndpointConsent, http.StatusInternalServerError, "server_error", "failed to verify project membership", RefusalReasonStoreError, authReq.ClientID)
			return
		}
		if !allowed {
			s.refuseJSON(w, r, RefusalEndpointConsent, http.StatusForbidden, "access_denied", "caller cannot access the selected project", RefusalReasonProjectAccessDenied, authReq.ClientID)
			return
		}
	}

	ep, ok := s.canonicalEndpoints()
	if !ok || authReq.Resource != ep.ResourceURL {
		s.refuseJSON(w, r, RefusalEndpointConsent, http.StatusBadRequest, "invalid_target", "authorization request resource does not match this MCP server", RefusalReasonResourceMismatch, authReq.ClientID)
		return
	}

	// Recheck feature eligibility, scope pairing, explicit invoke selection,
	// and live client ceiling before issuing a pending grant. The original
	// authReq.Scopes stays immutable; omitting approve_artifact_invoke or
	// setting it to false drops only mcp:artifact:invoke, and attempts to add
	// unrequested mcp:artifact:invoke are rejected.
	if HasUnpairedArtifactInvoke(authReq.Scopes) {
		s.refuseJSON(w, r, RefusalEndpointConsent, http.StatusBadRequest, "invalid_scope", "scope \"mcp:artifact:invoke\" requires \"mcp:artifact:read\"", RefusalReasonScopeDependency, authReq.ClientID)
		return
	}
	requestedInvoke := slices.Contains(authReq.Scopes, ScopeArtifactInvoke)
	if !requestedInvoke && body.ApproveArtifactInvoke != nil && *body.ApproveArtifactInvoke {
		s.refuseJSON(w, r, RefusalEndpointConsent, http.StatusBadRequest, "invalid_scope", "cannot add unrequested scope \"mcp:artifact:invoke\"", RefusalReasonScopeEscalation, authReq.ClientID)
		return
	}
	approvedScopes := slices.Clone(authReq.Scopes)
	if requestedInvoke && (body.ApproveArtifactInvoke == nil || !*body.ApproveArtifactInvoke) {
		approvedScopes = slices.DeleteFunc(approvedScopes, func(sc string) bool {
			return sc == ScopeArtifactInvoke
		})
	}
	if len(approvedScopes) == 0 {
		s.refuseJSON(w, r, RefusalEndpointConsent, http.StatusBadRequest, "invalid_scope", "no approved scopes remaining", RefusalReasonEmptyScope, authReq.ClientID)
		return
	}
	if HasArtifactAppsScope(approvedScopes) && !s.artifactsAppsEnabled() {
		s.refuseJSON(w, r, RefusalEndpointConsent, http.StatusBadRequest, "invalid_scope", "artifact app scopes are not enabled", RefusalReasonFeatureDisabled, authReq.ClientID)
		return
	}
	activeClient, err := s.isActiveClientForScopes(r.Context(), st, authReq.ClientKind, authReq.ClientID, approvedScopes)
	if err != nil {
		s.refuseJSON(w, r, RefusalEndpointConsent, http.StatusServiceUnavailable, "server_error", "failed to verify client registration", RefusalReasonStoreError, authReq.ClientID)
		return
	}
	if !activeClient {
		s.refuseJSON(w, r, RefusalEndpointConsent, http.StatusBadRequest, "invalid_scope", "client is not eligible for the approved scopes", RefusalReasonIneligibleClient, authReq.ClientID)
		return
	}

	ceiling, ok := CeilingForScopes(approvedScopes)
	if !ok {
		s.refuseJSON(w, r, RefusalEndpointConsent, http.StatusBadRequest, "invalid_scope", "failed to compute permission ceiling for approved scopes", RefusalReasonInvalidCeiling, authReq.ClientID)
		return
	}

	rawCode, codeHash, err := generateRandomSecret("")
	if err != nil {
		s.refuseJSON(w, r, RefusalEndpointConsent, http.StatusInternalServerError, "server_error", "failed to generate authorization code", RefusalReasonInternalError, authReq.ClientID)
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
		Scopes:                  approvedScopes,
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
		Scopes:        approvedScopes,
		ExpiresAt:     now.Add(authCodeTTL),
		CreatedAt:     now,
	}

	approved, err := st.ApproveMCPOAuthConsent(r.Context(), authReq.ID, now, grant, codeRow)
	if err != nil {
		s.refuseJSON(w, r, RefusalEndpointConsent, http.StatusInternalServerError, "server_error", "failed to record consent approval", RefusalReasonStoreError, authReq.ClientID)
		return
	}
	if !approved {
		s.refuseJSON(w, r, RefusalEndpointConsent, http.StatusConflict, "invalid_request", "authorization request has expired or was already used", RefusalReasonAuthRequestExpired, authReq.ClientID)
		return
	}

	s.deps.EmitAuditEvent(r.Context(), "mcp_oauth.consent_approved", user.ID(), map[string]any{
		"grant_id":      grantID,
		"client_id":     authReq.ClientID,
		"boundary_kind": boundaryKind,
		"project_id":    projectID,
		"scopes":        append([]string(nil), approvedScopes...),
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

// isCrossSiteConsentRequest rejects cross-site, null-origin, and cross-origin
// same-site browser mutations on POST /api/v1/oauth/consent/{id}, while
// permitting same-origin browser requests and header-less API requests.
func isCrossSiteConsentRequest(r *http.Request) bool {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if strings.EqualFold(origin, "null") {
		return true
	}
	switch strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")) {
	case "cross-site":
		return true
	case "same-origin", "none":
		if origin != "" {
			return !originMatchesRequest(origin, r)
		}
		return false
	case "same-site":
		return !originMatchesRequest(origin, r)
	case "":
		if origin == "" {
			return false
		}
		return !originMatchesRequest(origin, r)
	default:
		return true
	}
}

// isJSONContentType reports whether r declares an application/json media type.
func isJSONContentType(r *http.Request) bool {
	ct := strings.TrimSpace(r.Header.Get("Content-Type"))
	if ct == "" {
		return false
	}
	mt, _, err := mime.ParseMediaType(ct)
	if err != nil {
		return false
	}
	return strings.EqualFold(mt, "application/json")
}

// isHTTPSRequest reports whether r arrived over HTTPS (directly via TLS, an
// https request URL, or an X-Forwarded-Proto: https proxy header).
func isHTTPSRequest(r *http.Request) bool {
	if r == nil {
		return false
	}
	if r.TLS != nil {
		return true
	}
	if r.URL != nil && strings.EqualFold(r.URL.Scheme, "https") {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), "https")
}

// originMatchesRequest reports whether the Origin header names the same host
// (and non-default port) as the request's Host header, and uses https when the
// request itself is HTTPS.
func originMatchesRequest(origin string, r *http.Request) bool {
	if r == nil {
		return false
	}
	return originMatchesHost(origin, r.Host, isHTTPSRequest(r))
}

// originMatchesHost reports whether the Origin header names the same host (and
// non-default port) as host. When requireHTTPS is true, only https:// origins
// are accepted.
func originMatchesHost(origin, host string, requireHTTPS bool) bool {
	if origin == "" || host == "" || strings.EqualFold(origin, "null") {
		return false
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "https" && scheme != "http" {
		return false
	}
	if requireHTTPS && scheme != "https" {
		return false
	}
	originHost, originPort, ok := splitHostAndPort(u.Host)
	if !ok {
		return false
	}
	reqHost, reqPort, ok := splitHostAndPort(host)
	if !ok {
		return false
	}
	if defaultPort := defaultPortForScheme(u.Scheme); defaultPort != "" {
		if originPort == defaultPort {
			originPort = ""
		}
		if reqPort == defaultPort {
			reqPort = ""
		}
	}
	return strings.EqualFold(originHost, reqHost) && originPort == reqPort
}

func defaultPortForScheme(scheme string) string {
	switch strings.ToLower(scheme) {
	case "https":
		return "443"
	case "http":
		return "80"
	default:
		return ""
	}
}

func splitHostAndPort(hostport string) (host, port string, ok bool) {
	if hostport == "" {
		return "", "", false
	}
	if strings.HasPrefix(hostport, "[") {
		if strings.HasSuffix(hostport, "]") {
			h := hostport[1 : len(hostport)-1]
			if h == "" || strings.ContainsAny(h, "[]") {
				return "", "", false
			}
			return h, "", true
		}
		h, p, err := net.SplitHostPort(hostport)
		if err != nil || h == "" || p == "" {
			return "", "", false
		}
		return h, p, true
	}
	if strings.Contains(hostport, ":") {
		h, p, err := net.SplitHostPort(hostport)
		if err != nil || h == "" || p == "" {
			return "", "", false
		}
		return h, p, true
	}
	return hostport, "", true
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
		if !isBase64URLChar(s[i]) {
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
		if !isBase64URLChar(c) && c != '.' && c != '~' {
			return false
		}
	}
	return true
}

func isBase64URLChar(c byte) bool {
	return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_'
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
