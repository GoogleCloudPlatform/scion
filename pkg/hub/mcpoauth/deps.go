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

// Package mcpoauth implements the Scion Hub-as-Authorization-Server OAuth 2.1
// protocol surface for the MCP server (ptone/scion#698 Increment 2).
package mcpoauth

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

var (
	// ErrInvalidToken indicates an opaque OAuth access token failed validation.
	ErrInvalidToken = errors.New("mcpoauth: invalid access token")
	// ErrUserSuspended indicates the token holder's user account is suspended.
	ErrUserSuspended = errors.New("mcpoauth: user account is suspended")
	// ErrCallerUnauthenticated indicates no authenticated user is present.
	ErrCallerUnauthenticated = errors.New("mcpoauth: authentication required")
	// ErrCallerForbidden indicates the caller is not an eligible human interactive session.
	ErrCallerForbidden = errors.New("mcpoauth: interactive human web session required")
)

const (
	authRequestTTL          = 10 * time.Minute
	authCodeTTL             = 60 * time.Second
	accessTokenTTL          = time.Hour
	dcrClientTTL            = 30 * 24 * time.Hour
	refreshTokenIdleTTL     = 30 * 24 * time.Hour
	refreshTokenAbsoluteTTL = 90 * 24 * time.Hour
)

// Deps supplies live-read Hub dependencies to mcpoauth.Service. Every getter
// must read live server state rather than snapshotting at construction time.
type Deps interface {
	Store() store.Store
	ExperimentEnabled(name string) bool
	MCPListenerEnabled() bool
	MCPPublicURL() string
	MCPPath() string
	WebPublicURL() string
	StaticClients() []config.MCPOAuthStaticClientConfig
	HasActiveWebSession(r *http.Request) bool
	InteractiveHumanCaller(r *http.Request) (principal.UserIdentity, error)
	IsReservedIdentity(email string) bool
	CanAccessProject(ctx context.Context, user principal.UserIdentity, projectID string) (bool, error)
	EmitAuditEvent(ctx context.Context, eventType string, actorUserID string, details map[string]any)
	ClientIP(r *http.Request) string
	Now() time.Time
}

// RuntimeOption customizes a mcpoauth.Runtime (primarily for deterministic testing).
type RuntimeOption func(*Runtime)

// Runtime holds per-server bounded in-memory state shared across requests
// (CIMD LRU cache, DCR per-IP rate limiter, and /oauth/authorize per-IP rate limiter).
type Runtime struct {
	cimdCache        *cimdCache
	cimdClient       *http.Client
	dcrLimiter       *ipRateLimiter
	authorizeLimiter *ipRateLimiter
	maxDCRClients    int
	logger           *slog.Logger
}

// NewRuntime constructs a Runtime with production defaults (256-entry CIMD LRU
// cache, SSRF-hardened 5s CIMD HTTP client, 10/min burst 20 bounded DCR IP
// rate limiter, 30/min burst 60 bounded /oauth/authorize IP rate limiter, and
// 5,000 active DCR client cap).
func NewRuntime(opts ...RuntimeOption) *Runtime {
	rt := &Runtime{
		cimdCache:        newCIMDCache(cimdCacheMaxEntries),
		cimdClient:       newSSRFHardenedHTTPClient(nil),
		dcrLimiter:       newIPRateLimiter(defaultDCRRatePerMin, defaultDCRBurst, defaultDCRLimiterMaxIPs),
		authorizeLimiter: newIPRateLimiter(defaultAuthorizeRatePerMin, defaultAuthorizeBurst, defaultAuthorizeLimiterMaxIPs),
		maxDCRClients:    defaultMaxActiveDCRClients,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(rt)
		}
	}
	return rt
}

// WithCIMDCacheSize overrides the maximum number of cached CIMD documents.
func WithCIMDCacheSize(maxEntries int) RuntimeOption {
	return func(rt *Runtime) {
		rt.cimdCache = newCIMDCache(maxEntries)
	}
}

// WithCIMDResolver overrides the DNS resolver used by the SSRF-hardened CIMD dialer.
func WithCIMDResolver(resolver IPResolver) RuntimeOption {
	return func(rt *Runtime) {
		rt.cimdClient = newSSRFHardenedHTTPClient(resolver)
	}
}

// WithCIMDTransport overrides the HTTP RoundTripper used to fetch CIMD documents
// while preserving the 5s timeout and no-redirect policy.
func WithCIMDTransport(transport http.RoundTripper) RuntimeOption {
	return func(rt *Runtime) {
		rt.cimdClient = &http.Client{
			Timeout:       cimdFetchTimeout,
			Transport:     transport,
			CheckRedirect: disallowCIMDRedirect,
		}
	}
}

// WithDCRRateLimit overrides the per-IP DCR rate limiter parameters.
func WithDCRRateLimit(perMinute float64, burst int, maxIPs int) RuntimeOption {
	return func(rt *Runtime) {
		rt.dcrLimiter = newIPRateLimiter(perMinute, burst, maxIPs)
	}
}

// WithAuthorizeRateLimit overrides the per-IP /oauth/authorize rate limiter parameters.
func WithAuthorizeRateLimit(perMinute float64, burst int, maxIPs int) RuntimeOption {
	return func(rt *Runtime) {
		rt.authorizeLimiter = newIPRateLimiter(perMinute, burst, maxIPs)
	}
}

// WithMaxActiveDCRClients overrides the global active DCR client cap.
func WithMaxActiveDCRClients(maxClients int) RuntimeOption {
	return func(rt *Runtime) {
		rt.maxDCRClients = maxClients
	}
}

// WithLogger overrides the structured logger used by mcpoauth.Service.
// When unset, slog.Default() is used.
func WithLogger(logger *slog.Logger) RuntimeOption {
	return func(rt *Runtime) {
		rt.logger = logger
	}
}

// Service implements stateless OAuth 2.1 Hub-as-AS handlers and token validation
// over live Deps and an optional shared Runtime.
type Service struct {
	deps Deps
	rt   *Runtime
}

// New constructs a mcpoauth.Service over live Deps with a fresh default Runtime.
func New(deps Deps) *Service {
	return NewWithRuntime(deps, nil)
}

// NewWithRuntime constructs a mcpoauth.Service over live Deps and a shared Runtime.
func NewWithRuntime(deps Deps, rt *Runtime) *Service {
	if rt == nil {
		rt = NewRuntime()
	}
	return &Service{deps: deps, rt: rt}
}

func (s *Service) now() time.Time {
	if s.deps != nil {
		if t := s.deps.Now(); !t.IsZero() {
			return t.UTC().Truncate(time.Microsecond)
		}
	}
	return time.Now().UTC().Truncate(time.Microsecond)
}

func (s *Service) enabled() bool {
	if s.deps == nil {
		return false
	}
	return s.deps.ExperimentEnabled(experiments.MCPServer) && s.deps.ExperimentEnabled(experiments.MCPOAuth)
}

func (s *Service) artifactsAppsEnabled() bool {
	if s.deps == nil {
		return false
	}
	return s.deps.ExperimentEnabled(experiments.ArtifactsApps)
}

// CanonicalEndpoints describes the validated canonical URLs derived from
// server.mcp.public_url and server.hub.public_url.
type CanonicalEndpoints struct {
	ResourceURL           string
	IssuerURL             string
	PRMURL                string
	AuthorizationEndpoint string
	TokenEndpoint         string
	RegistrationEndpoint  string
	RevocationEndpoint    string
}

// ResolveCanonicalEndpoints validates server.mcp.public_url and derives the
// RFC 9728 / RFC 8414 / RFC 8707 endpoints. Returns false (fail closed) if
// public_url is unset, malformed, or non-HTTPS outside loopback.
func ResolveCanonicalEndpoints(publicURL, mcpPath, webPublicURL string) (CanonicalEndpoints, bool) {
	raw := strings.TrimSpace(publicURL)
	if raw == "" {
		return CanonicalEndpoints{}, false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return CanonicalEndpoints{}, false
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return CanonicalEndpoints{}, false
	}
	if scheme != "https" {
		if scheme != "http" || !isLoopbackHost(host) {
			return CanonicalEndpoints{}, false
		}
	}
	authority := formatAuthority(host, u.Port())
	issuerURL := scheme + "://" + authority

	path := u.Path
	if path == "" || path == "/" {
		p := strings.TrimSpace(mcpPath)
		if p == "" {
			p = "/mcp"
		}
		if !strings.HasPrefix(p, "/") {
			p = "/" + p
		}
		path = p
	}
	path = strings.TrimRight(path, "/")
	if path == "" {
		path = "/mcp"
	}

	resourceURL := issuerURL + path
	prmURL := issuerURL + "/.well-known/oauth-protected-resource" + path

	webBase := normalizeWebOrigin(webPublicURL)
	if webBase == "" {
		webBase = issuerURL
	}

	return CanonicalEndpoints{
		ResourceURL:           resourceURL,
		IssuerURL:             issuerURL,
		PRMURL:                prmURL,
		AuthorizationEndpoint: webBase + "/oauth/authorize",
		TokenEndpoint:         issuerURL + "/oauth/token",
		RegistrationEndpoint:  issuerURL + "/oauth/register",
		RevocationEndpoint:    issuerURL + "/oauth/revoke",
	}, true
}

func (s *Service) canonicalEndpoints() (CanonicalEndpoints, bool) {
	if s.deps == nil {
		return CanonicalEndpoints{}, false
	}
	return ResolveCanonicalEndpoints(s.deps.MCPPublicURL(), s.deps.MCPPath(), s.deps.WebPublicURL())
}

func normalizeWebOrigin(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "https" && scheme != "http" {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return ""
	}
	return scheme + "://" + formatAuthority(host, u.Port())
}

func formatAuthority(host, port string) string {
	if port != "" {
		return net.JoinHostPort(host, port)
	}
	if strings.Contains(host, ":") {
		return "[" + host + "]"
	}
	return host
}

func isLoopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
