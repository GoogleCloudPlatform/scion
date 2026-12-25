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
	"container/list"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
)

const (
	maxDCRBodyBytes            = 16 << 10 // 16 KiB
	maxDCRClientNameLength     = 200
	defaultDCRRatePerMin       = 10.0
	defaultDCRBurst            = 20
	defaultDCRLimiterMaxIPs    = 10000
	defaultMaxActiveDCRClients = 5000
)

// HandleRegister implements RFC 7591 Dynamic Client Registration
// (POST /oauth/register) for public OAuth 2.1 MCP clients.
func (s *Service) HandleRegister(w http.ResponseWriter, r *http.Request) {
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

	now := s.now()
	clientIP := s.extractClientIP(r)
	if s.rt != nil && s.rt.dcrLimiter != nil && !s.rt.dcrLimiter.allow(clientIP, now) {
		w.Header().Set("Retry-After", "6")
		writeOAuthError(w, http.StatusTooManyRequests, "invalid_request", "dynamic client registration rate limit exceeded")
		return
	}

	if !isJSONContentType(r) {
		writeOAuthError(w, http.StatusUnsupportedMediaType, "invalid_client_metadata", "Content-Type must be application/json")
		return
	}

	rawBody, err := io.ReadAll(io.LimitReader(r.Body, maxDCRBodyBytes+1))
	if err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_client_metadata", "failed to read request body")
		return
	}
	if len(rawBody) > maxDCRBodyBytes {
		writeOAuthError(w, http.StatusRequestEntityTooLarge, "invalid_client_metadata", "request body exceeds 16 KiB limit")
		return
	}

	var req oauthex.ClientRegistrationMetadata
	if err := json.Unmarshal(rawBody, &req); err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_client_metadata", "invalid JSON client metadata")
		return
	}

	authMethod := strings.TrimSpace(req.TokenEndpointAuthMethod)
	if authMethod == "" {
		authMethod = "none"
	}
	if authMethod != "none" {
		writeOAuthError(w, http.StatusBadRequest, "invalid_client_metadata", "only public clients with token_endpoint_auth_method \"none\" are supported")
		return
	}

	grantTypes, ok := validateDCRGrantTypes(req.GrantTypes)
	if !ok {
		writeOAuthError(w, http.StatusBadRequest, "invalid_client_metadata", "grant_types must be a subset of [authorization_code, refresh_token]")
		return
	}

	responseTypes, ok := validateDCRResponseTypes(req.ResponseTypes)
	if !ok {
		writeOAuthError(w, http.StatusBadRequest, "invalid_client_metadata", "response_types must be [code]")
		return
	}

	redirectURIs, ok := validateDCRRedirectURIs(req.RedirectURIs)
	if !ok {
		writeOAuthError(w, http.StatusBadRequest, "invalid_redirect_uri", "redirect_uris must be a non-empty list of valid HTTPS or RFC 8252 loopback URIs")
		return
	}

	clientName := strings.TrimSpace(req.ClientName)
	if len(clientName) > maxDCRClientNameLength {
		writeOAuthError(w, http.StatusBadRequest, "invalid_client_metadata", "client_name exceeds maximum length")
		return
	}

	registeredScopes, scopeRestricted := FilterRegisteredScopes(req.Scope, s.artifactsAppsEnabled())
	if scopeRestricted && len(registeredScopes) == 0 {
		writeOAuthError(w, http.StatusBadRequest, "invalid_client_metadata", "scope contains no supported Scion OAuth scopes")
		return
	}

	st := s.deps.Store()
	if st == nil {
		writeOAuthError(w, http.StatusServiceUnavailable, "server_error", "store unavailable")
		return
	}

	maxClients := defaultMaxActiveDCRClients
	if s.rt != nil && s.rt.maxDCRClients > 0 {
		maxClients = s.rt.maxDCRClients
	}
	activeCount, err := st.CountActiveMCPOAuthClients(r.Context(), now)
	if err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to check client registration capacity")
		return
	}
	if activeCount >= maxClients {
		writeOAuthError(w, http.StatusTooManyRequests, "invalid_request", "dynamic client registration capacity reached")
		return
	}

	clientID := store.MCPOAuthDCRClientPrefix + uuid.NewString()
	expiresAt := now.Add(dcrClientTTL)
	ipHash := ""
	if clientIP != "" {
		ipHash = sha256Hex(clientIP)
	}

	row := &store.MCPOAuthClient{
		ID:                 uuid.NewString(),
		ClientID:           clientID,
		ClientName:         clientName,
		RedirectURIs:       redirectURIs,
		AllowedScopes:      registeredScopes,
		RegistrationIPHash: ipHash,
		CreatedAt:          now,
		ExpiresAt:          &expiresAt,
	}
	if err := st.CreateMCPOAuthClient(r.Context(), row); err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to persist dynamically registered client")
		return
	}

	s.deps.EmitAuditEvent(r.Context(), "mcp_oauth.dcr_client_registered", "", map[string]any{
		"client_id":   clientID,
		"client_name": clientName,
	})

	resp := &oauthex.ClientRegistrationResponse{
		ClientRegistrationMetadata: oauthex.ClientRegistrationMetadata{
			ClientName:              clientName,
			RedirectURIs:            redirectURIs,
			GrantTypes:              grantTypes,
			ResponseTypes:           responseTypes,
			TokenEndpointAuthMethod: "none",
			Scope:                   strings.Join(registeredScopes, " "),
		},
		ClientID:         clientID,
		ClientIDIssuedAt: now,
	}
	writeJSONResponse(w, http.StatusCreated, resp)
}

func (s *Service) extractClientIP(r *http.Request) string {
	if s.deps != nil {
		if ip := strings.TrimSpace(s.deps.ClientIP(r)); ip != "" {
			return ip
		}
	}
	if r == nil {
		return ""
	}
	remote := strings.TrimSpace(r.RemoteAddr)
	if host, _, err := net.SplitHostPort(remote); err == nil && host != "" {
		return host
	}
	return remote
}

func validateDCRGrantTypes(in []string) ([]string, bool) {
	if len(in) == 0 {
		return []string{"authorization_code"}, true
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, g := range in {
		g = strings.TrimSpace(g)
		if g != "authorization_code" && g != "refresh_token" {
			return nil, false
		}
		if _, dup := seen[g]; !dup {
			seen[g] = struct{}{}
			out = append(out, g)
		}
	}
	if len(out) == 0 {
		return nil, false
	}
	return out, true
}

func validateDCRResponseTypes(in []string) ([]string, bool) {
	if len(in) == 0 {
		return []string{"code"}, true
	}
	if len(in) != 1 || strings.TrimSpace(in[0]) != "code" {
		return nil, false
	}
	return []string{"code"}, true
}

func validateDCRRedirectURIs(in []string) ([]string, bool) {
	if len(in) == 0 || len(in) > maxRegisteredRedirectURIs {
		return nil, false
	}
	out := make([]string, 0, len(in))
	for _, raw := range in {
		if len(raw) > maxRedirectURILength {
			return nil, false
		}
		if _, ok := parseValidRedirectURI(raw); !ok {
			return nil, false
		}
		out = append(out, raw)
	}
	return out, true
}

type ipBucket struct {
	key      string
	tokens   float64
	lastTime time.Time
}

// ipRateLimiter is a bounded LRU token-bucket rate limiter keyed by client IP
// (exact address for IPv4; /64 prefix for IPv6).
type ipRateLimiter struct {
	mu           sync.Mutex
	ratePerSec   float64
	burst        float64
	maxEntries   int
	ll           *list.List
	bucketsByKey map[string]*list.Element
}

func newIPRateLimiter(perMinute float64, burst int, maxEntries int) *ipRateLimiter {
	if perMinute <= 0 {
		perMinute = defaultDCRRatePerMin
	}
	if burst <= 0 {
		burst = defaultDCRBurst
	}
	if maxEntries <= 0 {
		maxEntries = defaultDCRLimiterMaxIPs
	}
	return &ipRateLimiter{
		ratePerSec:   perMinute / 60.0,
		burst:        float64(burst),
		maxEntries:   maxEntries,
		ll:           list.New(),
		bucketsByKey: make(map[string]*list.Element),
	}
}

// rateLimitIPKey normalizes a client IP into a rate-limiter bucket key:
// exact IPv4 address for IPv4 (including IPv4-mapped IPv6), and the /64 prefix
// for IPv6 so clients within a single /64 allocation share one bucket.
func rateLimitIPKey(rawIP string) string {
	ip := strings.TrimSpace(rawIP)
	if ip == "" {
		return "unknown"
	}
	if host, _, err := net.SplitHostPort(ip); err == nil && host != "" {
		ip = host
	}
	if strings.HasPrefix(ip, "[") && strings.HasSuffix(ip, "]") {
		ip = ip[1 : len(ip)-1]
	}
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return ip
	}
	addr = addr.Unmap()
	if addr.Is4() {
		return addr.String()
	}
	if pfx, err := addr.Prefix(64); err == nil {
		return pfx.Masked().String()
	}
	return addr.String()
}

func (l *ipRateLimiter) allow(ip string, now time.Time) bool {
	key := rateLimitIPKey(ip)
	l.mu.Lock()
	defer l.mu.Unlock()

	if elem, ok := l.bucketsByKey[key]; ok {
		b := elem.Value.(*ipBucket)
		l.ll.MoveToFront(elem)
		if now.After(b.lastTime) {
			elapsed := now.Sub(b.lastTime).Seconds()
			b.tokens += elapsed * l.ratePerSec
			if b.tokens > l.burst {
				b.tokens = l.burst
			}
			b.lastTime = now
		}
		if b.tokens < 1.0 {
			return false
		}
		b.tokens -= 1.0
		return true
	}

	b := &ipBucket{
		key:      key,
		tokens:   l.burst - 1.0,
		lastTime: now,
	}
	elem := l.ll.PushFront(b)
	l.bucketsByKey[key] = elem
	for l.ll.Len() > l.maxEntries {
		back := l.ll.Back()
		if back == nil {
			break
		}
		evicted := back.Value.(*ipBucket)
		l.ll.Remove(back)
		delete(l.bucketsByKey, evicted.key)
	}
	return true
}
