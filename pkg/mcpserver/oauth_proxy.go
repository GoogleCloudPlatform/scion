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
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/transportauth"
)

const (
	oauthAccessTokenPrefix = "scion_oat_"
	oauthScopeMessaging    = "mcp:messaging"
)

// ProxyOAuth forwards a non-browser OAuth 2.1 AS/PRM request from the MCP
// listener to the Hub's internal /api/v1/mcp-oauth/* endpoint over the
// configured RoundTripper (InProcessTransport in embedded mode; transportauth
// HTTP in standalone mode).
func (b *hubBackend) ProxyOAuth(ctx context.Context, method, hubPath string, headers http.Header, body io.Reader) (*http.Response, error) {
	if b.transportAuthErr != nil {
		return nil, b.transportAuthErr
	}
	targetURL := strings.TrimRight(b.baseURL, "/") + hubPath
	req, err := http.NewRequestWithContext(ctx, method, targetURL, body)
	if err != nil {
		return nil, err
	}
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
			return nil, fmt.Errorf("mcpserver: acquire transport auth token: %w", err)
		}
	}
	return b.newHTTPClient().Do(req)
}

// handleOAuthProxy mounts a non-browser OAuth endpoint on the MCP listener and
// proxies it to hubPath on the Hub.
func (s *Server) handleOAuthProxy(hubPath string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.shuttingDown.Load() {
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
			s.logger.Warn("MCP OAuth proxy request failed", "hub_path", hubPath, "error", err)
			writeJSONError(w, http.StatusBadGateway, "upstream_unavailable", "unable to reach Hub OAuth endpoint")
			return
		}
		defer func() { _ = resp.Body.Close() }()

		for _, h := range []string{"Content-Type", "Cache-Control", "Pragma", "Allow", "Retry-After"} {
			if v := resp.Header.Get(h); v != "" {
				w.Header().Set(h, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, io.LimitReader(resp.Body, MaxRequestBodyBytes))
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
	return err == nil && enabled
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
