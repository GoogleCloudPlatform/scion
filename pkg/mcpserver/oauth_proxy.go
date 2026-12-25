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

package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/transportauth"
)

const (
	oauthAccessTokenPrefix     = "scion_oat_"
	oauthScopeMessagingRead    = "mcp:messaging:read"
	oauthScopeMessaging        = "mcp:messaging"
	oauthScopeArtifactRead     = "mcp:artifact:read"
	oauthScopeArtifactInvoke   = "mcp:artifact:invoke"
	oauthScopeArtifactInteract = oauthScopeArtifactRead + " " + oauthScopeArtifactInvoke
)

var errOAuthProxyTransportAuth = errors.New("mcpserver: bridge transport auth failed")

// ProxyOAuth forwards a non-browser OAuth 2.1 AS/PRM request from the MCP
// listener to the Hub's internal /api/v1/mcp-oauth/* endpoint over the
// configured RoundTripper (InProcessTransport in embedded mode; transportauth
// HTTP in standalone mode).
func (b *hubBackend) ProxyOAuth(ctx context.Context, method, hubPath string, headers http.Header, body io.Reader) (*http.Response, error) {
	if b.transportAuthErr != nil {
		return nil, fmt.Errorf("%w: %v", errOAuthProxyTransportAuth, b.transportAuthErr)
	}
	targetURL := strings.TrimRight(b.baseURL, "/") + hubPath
	req, err := http.NewRequestWithContext(ctx, method, targetURL, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set(HeaderScionClient, ClientHeaderValue)
	if headers != nil {
		if ct := headers.Get("Content-Type"); ct != "" {
			req.Header.Set("Content-Type", ct)
		}
		if acc := headers.Get("Accept"); acc != "" {
			req.Header.Set("Accept", acc)
		}
	}
	if b.transportAuthSrc != nil {
		if err := transportauth.ApplyHeaders(req.Header, b.transportAuthSrc, b.transportAuthMode); err != nil {
			return nil, fmt.Errorf("%w: acquire transport auth token: %v", errOAuthProxyTransportAuth, err)
		}
	}
	return b.newHTTPClient().Do(req)
}

// isJSONMediaType reports whether the Content-Type header declares JSON
// (application/json or any +json structured syntax suffix).
func isJSONMediaType(contentType string) bool {
	ct := strings.TrimSpace(contentType)
	if ct == "" {
		return false
	}
	mt, _, err := mime.ParseMediaType(ct)
	if err != nil {
		return false
	}
	mt = strings.ToLower(mt)
	return mt == "application/json" || strings.HasSuffix(mt, "+json")
}

// handleOAuthProxy mounts a non-browser OAuth endpoint on the MCP listener and
// proxies it to hubPath on the Hub.
func (s *Server) handleOAuthProxy(hubPath string) http.HandlerFunc {
	requireNoStore := strings.HasPrefix(hubPath, "/api/v1/mcp-oauth/token") ||
		strings.HasPrefix(hubPath, "/api/v1/mcp-oauth/register") ||
		strings.HasPrefix(hubPath, "/api/v1/mcp-oauth/revoke")

	return func(w http.ResponseWriter, r *http.Request) {
		if s.shuttingDown.Load() {
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Pragma", "no-cache")
			writeJSONError(w, http.StatusServiceUnavailable, "service_unavailable", "MCP server is shutting down")
			return
		}
		ctx := withTransportMeta(r.Context(), transportMeta{
			RemoteAddr:   r.RemoteAddr,
			ClientName:   r.Header.Get("User-Agent"),
			ForwardedFor: append([]string(nil), r.Header.Values("X-Forwarded-For")...),
		})
		resp, err := s.backend.ProxyOAuth(ctx, r.Method, hubPath, r.Header, io.LimitReader(r.Body, MaxRequestBodyBytes))
		if err != nil {
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Pragma", "no-cache")
			if errors.Is(err, errOAuthProxyTransportAuth) {
				s.logger.Warn("MCP OAuth proxy transport auth failed", "hub_path", hubPath, "error", err)
				writeJSONError(w, http.StatusServiceUnavailable, "upstream_auth_failed", "upstream Hub proxy rejected bridge transport credentials")
				return
			}
			s.logger.Warn("MCP OAuth proxy request failed", "hub_path", hubPath, "error", err)
			writeJSONError(w, http.StatusBadGateway, "upstream_unavailable", "unable to reach Hub OAuth endpoint")
			return
		}
		defer func() { _ = resp.Body.Close() }()

		bodyBytes, err := io.ReadAll(io.LimitReader(resp.Body, MaxRequestBodyBytes))
		if err != nil {
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Pragma", "no-cache")
			s.logger.Warn("MCP OAuth proxy failed reading Hub response", "hub_path", hubPath, "error", err)
			writeJSONError(w, http.StatusBadGateway, "upstream_unavailable", "failed to read Hub OAuth response")
			return
		}

		// Preserve standalone upstream_auth_failed semantics: non-JSON 401/403
		// responses come from an upstream proxy (IAP or Cloud Run invoker IAM)
		// rejecting the bridge's transport credentials rather than Hub OAuth
		// RFC 6749 JSON errors.
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			if !isJSONMediaType(resp.Header.Get("Content-Type")) || !json.Valid(bodyBytes) {
				s.logger.Warn("MCP OAuth proxy upstream rejected bridge transport credentials",
					"hub_path", hubPath,
					"status", resp.StatusCode,
				)
				w.Header().Set("Cache-Control", "no-store")
				w.Header().Set("Pragma", "no-cache")
				writeJSONError(w, http.StatusServiceUnavailable, "upstream_auth_failed", "upstream Hub proxy rejected bridge transport credentials")
				return
			}
		}
		for _, h := range []string{"Content-Type", "Cache-Control", "Pragma", "Allow", "Retry-After"} {
			if v := resp.Header.Get(h); v != "" {
				w.Header().Set(h, v)
			}
		}
		if requireNoStore {
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Pragma", "no-cache")
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(bodyBytes)
	}
}

// canonicalResourceAndPRMURL validates opts.PublicURL and derives the canonical
// RFC 8707 resource URL and RFC 9728 PRM URL. Returns ok=false if PublicURL is
// unset, malformed, or non-HTTPS outside loopback.
func canonicalResourceAndPRMURL(publicURL, mcpPath string) (resourceURL, prmURL string, ok bool) {
	raw := strings.TrimSpace(publicURL)
	if raw == "" {
		return "", "", false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", "", false
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return "", "", false
	}
	if scheme != "https" {
		if scheme != "http" || !isLoopbackHostname(host) {
			return "", "", false
		}
	}
	authority := host
	if port := u.Port(); port != "" {
		authority = net.JoinHostPort(host, port)
	} else if strings.Contains(host, ":") {
		authority = "[" + host + "]"
	}
	origin := scheme + "://" + authority

	path := u.Path
	if path == "" || path == "/" {
		p := strings.TrimSpace(mcpPath)
		if p == "" {
			p = DefaultPath
		}
		if !strings.HasPrefix(p, "/") {
			p = "/" + p
		}
		path = p
	}
	path = strings.TrimRight(path, "/")
	if path == "" {
		path = DefaultPath
	}

	resourceURL = origin + path
	prmURL = origin + "/.well-known/oauth-protected-resource" + path
	return resourceURL, prmURL, true
}

func isLoopbackHostname(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (s *Server) oauthExperimentEnabled(ctx context.Context, cred Credential) bool {
	enabled, err := s.backend.ExperimentEnabled(ctx, cred, experiments.MCPOAuth)
	if err == nil {
		return enabled
	}
	// In standalone mode, unauthenticated POST /mcp requests arrive with an
	// empty Credential before any OAuth token exists. Fall back to probing the
	// Hub's unauthenticated PRM endpoint over ProxyOAuth (which uses configured
	// bridge transportauth and returns 200 iff hub.mcp_server && hub.mcp_oauth
	// && valid PublicURL, or 404 when disabled), cached for 30s.
	if cred.Bearer != "" || cred.Federation != "" {
		return false
	}
	if s.oauthProbeCache != nil {
		if val, ok := s.oauthProbeCache.get(experiments.MCPOAuth); ok {
			return val
		}
	}
	resp, probeErr := s.backend.ProxyOAuth(ctx, http.MethodGet, "/api/v1/mcp-oauth/protected-resource-metadata", nil, nil)
	if probeErr != nil || resp == nil {
		return false
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		if s.oauthProbeCache != nil {
			s.oauthProbeCache.set(experiments.MCPOAuth, true)
		}
		return true
	case http.StatusNotFound:
		if s.oauthProbeCache != nil {
			s.oauthProbeCache.set(experiments.MCPOAuth, false)
		}
		return false
	default:
		return false
	}
}

// buildWWWAuthenticate formats the RFC 9728 / RFC 6750 WWW-Authenticate header.
// When hub.mcp_oauth is enabled and PublicURL is valid, resource_metadata is
// included. Optional errCode (e.g. "invalid_token", "insufficient_scope") and
// scope are appended when non-empty.
func (s *Server) buildWWWAuthenticate(ctx context.Context, cred Credential, errCode, scope string) string {
	var b strings.Builder
	b.WriteString(wwwAuthenticateHeader)
	if s.oauthExperimentEnabled(ctx, cred) {
		if _, prmURL, ok := canonicalResourceAndPRMURL(s.opts.PublicURL, s.opts.Path); ok {
			b.WriteString(`, resource_metadata="`)
			b.WriteString(prmURL)
			b.WriteByte('"')
		}
	}
	if errCode != "" {
		b.WriteString(`, error="`)
		b.WriteString(errCode)
		b.WriteByte('"')
	}
	if scope != "" {
		b.WriteString(`, scope="`)
		b.WriteString(scope)
		b.WriteByte('"')
	}
	return b.String()
}
