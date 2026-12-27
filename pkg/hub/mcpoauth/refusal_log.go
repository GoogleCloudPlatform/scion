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
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"unicode"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const (
	// Structured log attribute keys for sanitized MCP OAuth refusal logs.
	AttrRefusalEndpoint   = "endpoint"
	AttrRefusalOAuthError = "oauth_error"
	AttrRefusalReason     = "reason"
	AttrRefusalHTTPStatus = "http_status"
	AttrRefusalClientID   = "client_id"

	maxLoggedClientIDLen = 128
)

// RefusalEndpoint identifies the MCP OAuth endpoint that refused a request.
// Values form a strictly bounded, closed enum.
type RefusalEndpoint string

const (
	RefusalEndpointAuthorize RefusalEndpoint = "authorize"
	RefusalEndpointConsent   RefusalEndpoint = "consent"
	RefusalEndpointToken     RefusalEndpoint = "token"
	refusalEndpointUnknown   RefusalEndpoint = "unknown"
)

// RefusalReason classifies why an MCP OAuth authorize, consent, or token
// request was refused. Values form a strictly bounded, closed enum.
type RefusalReason string

const (
	RefusalReasonFeatureDisabled         RefusalReason = "feature_disabled"
	RefusalReasonEndpointsUnconfigured   RefusalReason = "endpoints_unconfigured"
	RefusalReasonMethodNotAllowed        RefusalReason = "method_not_allowed"
	RefusalReasonRateLimited             RefusalReason = "rate_limited"
	RefusalReasonUnknownClient           RefusalReason = "unknown_client"
	RefusalReasonBadRedirect             RefusalReason = "bad_redirect"
	RefusalReasonUnsupportedResponseType RefusalReason = "unsupported_response_type"
	RefusalReasonUnsupportedGrantType    RefusalReason = "unsupported_grant_type"
	RefusalReasonInvalidPKCE             RefusalReason = "invalid_pkce"
	RefusalReasonPKCEFailed              RefusalReason = "pkce_failed"
	RefusalReasonResourceMismatch        RefusalReason = "resource_mismatch"
	RefusalReasonEmptyScope              RefusalReason = "empty_scope"
	RefusalReasonUnknownScope            RefusalReason = "unknown_scope"
	RefusalReasonScopeDependency         RefusalReason = "scope_dependency"
	RefusalReasonScopeEscalation         RefusalReason = "scope_escalation"
	RefusalReasonIneligibleClient        RefusalReason = "ineligible_client"
	RefusalReasonInvalidCeiling          RefusalReason = "invalid_ceiling"
	RefusalReasonStoreUnavailable        RefusalReason = "store_unavailable"
	RefusalReasonStoreError              RefusalReason = "store_error"
	RefusalReasonInternalError           RefusalReason = "internal_error"
	RefusalReasonCallerUnauthenticated   RefusalReason = "caller_unauthenticated"
	RefusalReasonCallerForbidden         RefusalReason = "caller_forbidden"
	RefusalReasonAuthRequestNotFound     RefusalReason = "auth_request_not_found"
	RefusalReasonAuthRequestExpired      RefusalReason = "auth_request_expired"
	RefusalReasonCrossSiteRequest        RefusalReason = "cross_site_request"
	RefusalReasonInvalidContentType      RefusalReason = "invalid_content_type"
	RefusalReasonInvalidBody             RefusalReason = "invalid_body"
	RefusalReasonInvalidDecision         RefusalReason = "invalid_decision"
	RefusalReasonUserDenied              RefusalReason = "user_denied"
	RefusalReasonInvalidBoundary         RefusalReason = "invalid_boundary"
	RefusalReasonProjectAccessDenied     RefusalReason = "project_access_denied"
	RefusalReasonMissingParameter        RefusalReason = "missing_parameter"
	RefusalReasonInvalidAuthCode         RefusalReason = "invalid_auth_code"
	RefusalReasonAuthCodeReplay          RefusalReason = "auth_code_replay"
	RefusalReasonAuthCodeExpired         RefusalReason = "auth_code_expired"
	RefusalReasonBindingMismatch         RefusalReason = "binding_mismatch"
	RefusalReasonInvalidGrant            RefusalReason = "invalid_grant"
	RefusalReasonGrantExpired            RefusalReason = "grant_expired"
	RefusalReasonIneligibleUser          RefusalReason = "ineligible_user"
	RefusalReasonInvalidRefreshToken     RefusalReason = "invalid_refresh_token"
	RefusalReasonRefreshTokenReuse       RefusalReason = "refresh_token_reuse"
	RefusalReasonRefreshTokenExpired     RefusalReason = "refresh_token_expired"
	refusalReasonUnknown                 RefusalReason = "unknown"
)

func sanitizeRefusalEndpoint(ep RefusalEndpoint) RefusalEndpoint {
	switch ep {
	case RefusalEndpointAuthorize, RefusalEndpointConsent, RefusalEndpointToken:
		return ep
	default:
		return refusalEndpointUnknown
	}
}

func sanitizeRefusalReason(reason RefusalReason) RefusalReason {
	switch reason {
	case RefusalReasonFeatureDisabled,
		RefusalReasonEndpointsUnconfigured,
		RefusalReasonMethodNotAllowed,
		RefusalReasonRateLimited,
		RefusalReasonUnknownClient,
		RefusalReasonBadRedirect,
		RefusalReasonUnsupportedResponseType,
		RefusalReasonUnsupportedGrantType,
		RefusalReasonInvalidPKCE,
		RefusalReasonPKCEFailed,
		RefusalReasonResourceMismatch,
		RefusalReasonEmptyScope,
		RefusalReasonUnknownScope,
		RefusalReasonScopeDependency,
		RefusalReasonScopeEscalation,
		RefusalReasonIneligibleClient,
		RefusalReasonInvalidCeiling,
		RefusalReasonStoreUnavailable,
		RefusalReasonStoreError,
		RefusalReasonInternalError,
		RefusalReasonCallerUnauthenticated,
		RefusalReasonCallerForbidden,
		RefusalReasonAuthRequestNotFound,
		RefusalReasonAuthRequestExpired,
		RefusalReasonCrossSiteRequest,
		RefusalReasonInvalidContentType,
		RefusalReasonInvalidBody,
		RefusalReasonInvalidDecision,
		RefusalReasonUserDenied,
		RefusalReasonInvalidBoundary,
		RefusalReasonProjectAccessDenied,
		RefusalReasonMissingParameter,
		RefusalReasonInvalidAuthCode,
		RefusalReasonAuthCodeReplay,
		RefusalReasonAuthCodeExpired,
		RefusalReasonBindingMismatch,
		RefusalReasonInvalidGrant,
		RefusalReasonGrantExpired,
		RefusalReasonIneligibleUser,
		RefusalReasonInvalidRefreshToken,
		RefusalReasonRefreshTokenReuse,
		RefusalReasonRefreshTokenExpired:
		return reason
	default:
		return refusalReasonUnknown
	}
}

func sanitizeOAuthError(code string) string {
	switch code {
	case "invalid_request",
		"invalid_client",
		"invalid_grant",
		"invalid_scope",
		"invalid_target",
		"unsupported_response_type",
		"unsupported_grant_type",
		"access_denied",
		"unauthorized",
		"not_found",
		"temporarily_unavailable",
		"server_error":
		return code
	default:
		return "unknown"
	}
}

// sanitizeClientID scrubs an untrusted or registered client_id for structured
// logging. It strips control characters, redacts token-shaped values, removes
// URL userinfo/query/fragment components from CIMD-style URLs, and bounds
// length to prevent log injection or secret leakage.
func sanitizeClientID(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
	if s == "" {
		return ""
	}

	lower := strings.ToLower(s)
	if strings.HasPrefix(lower, "bearer ") ||
		strings.HasPrefix(s, store.MCPOAuthAccessTokenPrefix) ||
		strings.HasPrefix(s, store.MCPOAuthRefreshTokenPrefix) ||
		strings.HasPrefix(s, "scion_pat_") ||
		strings.HasPrefix(s, "scion_dev_") ||
		strings.HasPrefix(s, "scion_adt_") {
		return "[redacted]"
	}

	if strings.Contains(s, "://") {
		if u, err := url.Parse(s); err == nil && u.Scheme != "" && u.Host != "" {
			u.User = nil
			u.RawQuery = ""
			u.ForceQuery = false
			u.Fragment = ""
			s = u.String()
		} else {
			if idx := strings.IndexAny(s, "?#"); idx >= 0 {
				s = s[:idx]
			}
		}
	}

	runes := []rune(s)
	if len(runes) > maxLoggedClientIDLen {
		return string(runes[:maxLoggedClientIDLen-3]) + "..."
	}
	return s
}

func (s *Service) logger() *slog.Logger {
	if s != nil && s.rt != nil && s.rt.logger != nil {
		return s.rt.logger
	}
	return slog.Default()
}

// logRefusal emits exactly one sanitized structured warning log line for an
// MCP OAuth authorize, consent, or token refusal. It never logs tokens, codes,
// PKCE verifiers/challenges, state values, full redirect URIs, or raw errors.
func (s *Service) logRefusal(ctx context.Context, endpoint RefusalEndpoint, httpStatus int, oauthError string, reason RefusalReason, clientID string) {
	attrs := []any{
		slog.String(AttrRefusalEndpoint, string(sanitizeRefusalEndpoint(endpoint))),
		slog.String(AttrRefusalOAuthError, sanitizeOAuthError(oauthError)),
		slog.String(AttrRefusalReason, string(sanitizeRefusalReason(reason))),
		slog.Int(AttrRefusalHTTPStatus, httpStatus),
	}
	if cid := sanitizeClientID(clientID); cid != "" {
		attrs = append(attrs, slog.String(AttrRefusalClientID, cid))
	}
	s.logger().WarnContext(ctx, "mcp oauth refusal", attrs...)
}

func (s *Service) refuseNotFound(w http.ResponseWriter, r *http.Request, endpoint RefusalEndpoint, reason RefusalReason) {
	s.logRefusal(r.Context(), endpoint, http.StatusNotFound, "not_found", reason, "")
	http.NotFound(w, r)
}

func (s *Service) refuseDirect(w http.ResponseWriter, r *http.Request, endpoint RefusalEndpoint, status int, oauthError string, reason RefusalReason, clientID, msg string) {
	s.logRefusal(r.Context(), endpoint, status, oauthError, reason, clientID)
	renderDirectError(w, status, msg)
}

func (s *Service) refuseRedirect(w http.ResponseWriter, r *http.Request, endpoint RefusalEndpoint, redirectURI, oauthError, desc, state string, reason RefusalReason, clientID string) {
	s.logRefusal(r.Context(), endpoint, http.StatusFound, oauthError, reason, clientID)
	redirectOAuthError(w, r, redirectURI, oauthError, desc, state)
}

func (s *Service) refuseJSON(w http.ResponseWriter, r *http.Request, endpoint RefusalEndpoint, status int, oauthError, desc string, reason RefusalReason, clientID string) {
	s.logRefusal(r.Context(), endpoint, status, oauthError, reason, clientID)
	writeOAuthError(w, status, oauthError, desc)
}

func (s *Service) refuseCallerAuth(w http.ResponseWriter, r *http.Request, endpoint RefusalEndpoint, err error) {
	if errors.Is(err, ErrCallerUnauthenticated) {
		s.refuseJSON(w, r, endpoint, http.StatusUnauthorized, "unauthorized", "authentication required", RefusalReasonCallerUnauthenticated, "")
		return
	}
	s.refuseJSON(w, r, endpoint, http.StatusForbidden, "access_denied", "an active human interactive web session is required", RefusalReasonCallerForbidden, "")
}
