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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
)

const (
	cimdFetchTimeout          = 5 * time.Second
	maxCIMDBodyBytes          = 64 << 10 // 64 KiB
	maxCIMDClientNameRunes    = 200
	cimdCacheMaxEntries       = 256
	cimdCacheMinTTL           = time.Minute
	cimdCacheDefaultTTL       = 5 * time.Minute
	cimdCacheMaxTTL           = time.Hour
	maxRegisteredRedirectURIs = 20
	maxRedirectURILength      = 2048
)

var (
	errCIMDRedirectDisallowed = errors.New("mcpoauth: CIMD HTTP redirects are not allowed")
	errSSRFBlockedIP          = errors.New("mcpoauth: resolved IP address is blocked by SSRF policy")

	// Additional non-public CIDRs beyond netip.Addr's built-in loopback/private/
	// link-local/multicast/unspecified checks.
	extraBlockedSSRFPrefixes = []netip.Prefix{
		netip.MustParsePrefix("0.0.0.0/8"),          // RFC 1122 "this" network
		netip.MustParsePrefix("100.64.0.0/10"),      // RFC 6598 CGNAT (includes Alibaba 100.100.100.200)
		netip.MustParsePrefix("169.254.169.254/32"), // Cloud instance metadata (explicit)
		netip.MustParsePrefix("192.0.0.0/24"),       // IETF protocol assignments
		netip.MustParsePrefix("192.0.2.0/24"),       // TEST-NET-1
		netip.MustParsePrefix("198.18.0.0/15"),      // Benchmarking
		netip.MustParsePrefix("198.51.100.0/24"),    // TEST-NET-2
		netip.MustParsePrefix("203.0.113.0/24"),     // TEST-NET-3
		netip.MustParsePrefix("240.0.0.0/4"),        // Reserved / broadcast
		netip.MustParsePrefix("100::/64"),           // Discard-only
		netip.MustParsePrefix("64:ff9b::/96"),       // NAT64 well-known
		netip.MustParsePrefix("64:ff9b:1::/48"),     // NAT64 local-use
		netip.MustParsePrefix("2001:db8::/32"),      // IPv6 documentation
		netip.MustParsePrefix("fd00:ec2::254/128"),  // AWS IMDSv2 IPv6 (explicit)
	}
)

// IPResolver resolves a hostname to IP addresses for the SSRF-hardened CIMD dialer.
type IPResolver interface {
	LookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error)
}

// ResolvedClient holds the validated registration metadata for an OAuth client.
type ResolvedClient struct {
	ClientID        string
	ClientName      string
	ClientKind      string
	RedirectURIs    []string
	AllowedScopes   []string
	ScopeRestricted bool
	rawScope        string
}

// TrustedForArtifactInvoke reports whether the client is explicitly trusted by
// Hub operator configuration to request and use mcp:artifact:invoke. Fail-closed:
// only preregistered static clients whose operator-configured AllowedScopes
// explicitly include both mcp:artifact:read and mcp:artifact:invoke are trusted;
// DCR, CIMD, and unrestricted static clients remain preview-only.
func (c *ResolvedClient) TrustedForArtifactInvoke() bool {
	if c == nil || c.ClientKind != store.MCPOAuthClientKindStatic || len(c.AllowedScopes) == 0 {
		return false
	}
	hasRead := false
	hasInvoke := false
	for _, sc := range c.AllowedScopes {
		if sc == ScopeArtifactRead {
			hasRead = true
		}
		if sc == ScopeArtifactInvoke {
			hasInvoke = true
		}
	}
	return hasRead && hasInvoke
}

func (c *ResolvedClient) clone() *ResolvedClient {
	if c == nil {
		return nil
	}
	return &ResolvedClient{
		ClientID:        c.ClientID,
		ClientName:      c.ClientName,
		ClientKind:      c.ClientKind,
		RedirectURIs:    append([]string(nil), c.RedirectURIs...),
		AllowedScopes:   append([]string(nil), c.AllowedScopes...),
		ScopeRestricted: c.ScopeRestricted,
		rawScope:        c.rawScope,
	}
}

// ResolveClient resolves an OAuth client by client_id in strict priority order:
//  1. Preregistered static public clients (server.mcp.oauth.static_clients)
//  2. Dynamically registered clients (scion_dcr_*)
//  3. Client ID Metadata Documents (https://... URLs)
func (s *Service) ResolveClient(ctx context.Context, clientID string) (*ResolvedClient, bool) {
	if s.deps == nil || strings.TrimSpace(clientID) == "" {
		return nil, false
	}

	// 1. Preregistered static clients.
	for _, sc := range s.deps.StaticClients() {
		if sc.ClientID == clientID {
			name := sc.ClientName
			if name == "" {
				name = sc.ClientID
			}
			return &ResolvedClient{
				ClientID:        sc.ClientID,
				ClientName:      name,
				ClientKind:      store.MCPOAuthClientKindStatic,
				RedirectURIs:    append([]string(nil), sc.RedirectURIs...),
				AllowedScopes:   append([]string(nil), sc.AllowedScopes...),
				ScopeRestricted: len(sc.AllowedScopes) > 0,
			}, true
		}
	}

	// 2. Dynamically registered clients (RFC 7591).
	if strings.HasPrefix(clientID, store.MCPOAuthDCRClientPrefix) {
		return s.resolveDCRClient(ctx, clientID)
	}

	// 3. Client ID Metadata Document (CIMD).
	if strings.HasPrefix(clientID, "https://") {
		return s.resolveCIMDClient(ctx, clientID)
	}

	return nil, false
}

func (s *Service) resolveDCRClient(ctx context.Context, clientID string) (*ResolvedClient, bool) {
	st := s.deps.Store()
	if st == nil {
		return nil, false
	}
	c, err := st.GetMCPOAuthClientByClientID(ctx, clientID)
	if err != nil || c == nil {
		return nil, false
	}
	now := s.now()
	if c.ExpiresAt != nil && !now.Before(*c.ExpiresAt) {
		return nil, false
	}
	if len(c.RedirectURIs) == 0 {
		return nil, false
	}
	for _, uri := range c.RedirectURIs {
		if _, ok := parseValidRedirectURI(uri); !ok {
			return nil, false
		}
	}
	_ = st.TouchMCPOAuthClientLastUsed(ctx, c.ID, now, now.Add(dcrClientTTL))

	name := strings.TrimSpace(c.ClientName)
	if name == "" {
		name = c.ClientID
	}
	return &ResolvedClient{
		ClientID:        c.ClientID,
		ClientName:      name,
		ClientKind:      store.MCPOAuthClientKindDCR,
		RedirectURIs:    append([]string(nil), c.RedirectURIs...),
		AllowedScopes:   append([]string(nil), c.AllowedScopes...),
		ScopeRestricted: len(c.AllowedScopes) > 0,
	}, true
}

// ValidateCIMDURL reports whether raw is a syntactically valid CIMD client_id:
//   - https:// scheme only
//   - non-empty, non-root path (no dot segments)
//   - no IPv4 or IPv6 literal host, no zone identifier, no localhost
//   - no userinfo and no fragment
func ValidateCIMDURL(raw string) bool {
	if raw == "" || strings.Contains(raw, "#") || strings.TrimSpace(raw) != raw {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.Fragment != "" {
		return false
	}
	if u.Path == "" || u.Path == "/" {
		return false
	}
	for _, seg := range strings.Split(u.Path, "/") {
		if seg == "." || seg == ".." {
			return false
		}
	}
	host := u.Hostname()
	if host == "" || strings.Contains(host, "%") {
		return false
	}
	lowerHost := strings.ToLower(host)
	if lowerHost == "localhost" || strings.HasSuffix(lowerHost, ".localhost") {
		return false
	}
	if net.ParseIP(host) != nil {
		return false
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return false
	}
	return true
}

type cimdDocument struct {
	ClientID                string   `json:"client_id"`
	ClientName              string   `json:"client_name"`
	RedirectURIs            []string `json:"redirect_uris"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
	Scope                   string   `json:"scope,omitempty"`
}

func (s *Service) resolveCIMDClient(ctx context.Context, clientID string) (*ResolvedClient, bool) {
	if !ValidateCIMDURL(clientID) {
		return nil, false
	}
	now := s.now()
	if s.rt != nil && s.rt.cimdCache != nil {
		if cached, ok := s.rt.cimdCache.get(clientID, now); ok {
			out := cached.clone()
			out.AllowedScopes, out.ScopeRestricted = FilterRegisteredScopes(out.rawScope, s.artifactsAppsEnabled())
			return out, true
		}
	}

	httpClient := s.cimdHTTPClient()
	fetchCtx, cancel := context.WithTimeout(ctx, cimdFetchTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(fetchCtx, http.MethodGet, clientID, nil)
	if err != nil {
		return nil, false
	}
	req.Header.Set("Accept", "application/json")

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, false
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, false
	}
	mt, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || !strings.EqualFold(mt, "application/json") {
		return nil, false
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxCIMDBodyBytes+1))
	if err != nil || len(body) > maxCIMDBodyBytes {
		return nil, false
	}

	var doc cimdDocument
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, false
	}
	// Exact verbatim match required by CIMD spec.
	if doc.ClientID != clientID {
		return nil, false
	}
	if doc.TokenEndpointAuthMethod != "none" {
		return nil, false
	}
	if len(doc.RedirectURIs) == 0 || len(doc.RedirectURIs) > maxRegisteredRedirectURIs {
		return nil, false
	}
	for _, uri := range doc.RedirectURIs {
		if len(uri) > maxRedirectURILength {
			return nil, false
		}
		if _, ok := parseValidRedirectURI(uri); !ok {
			return nil, false
		}
	}

	registeredScopes, scopeRestricted := FilterRegisteredScopes(doc.Scope, s.artifactsAppsEnabled())

	name := sanitizeCIMDClientName(doc.ClientName, doc.ClientID)
	resolved := &ResolvedClient{
		ClientID:        doc.ClientID,
		ClientName:      name,
		ClientKind:      store.MCPOAuthClientKindCIMD,
		RedirectURIs:    append([]string(nil), doc.RedirectURIs...),
		AllowedScopes:   registeredScopes,
		ScopeRestricted: scopeRestricted,
		rawScope:        doc.Scope,
	}

	ttl := parseCIMDCacheTTL(resp.Header.Get("Cache-Control"))
	if s.rt != nil && s.rt.cimdCache != nil {
		s.rt.cimdCache.put(clientID, resolved.clone(), now.Add(ttl))
	}
	return resolved, true
}

// sanitizeCIMDClientName strips control and Unicode bidi/format characters from
// a CIMD client_name, collapses newlines, caps the display name at 200 runes,
// and falls back to fallbackClientID if the sanitized name is empty.
func sanitizeCIMDClientName(raw, fallbackClientID string) string {
	cleaned := util.StripControlChars(raw)
	cleaned = strings.ReplaceAll(cleaned, "\n", " ")
	cleaned = strings.TrimSpace(cleaned)
	if cleaned == "" {
		return fallbackClientID
	}
	runes := []rune(cleaned)
	if len(runes) > maxCIMDClientNameRunes {
		cleaned = strings.TrimSpace(string(runes[:maxCIMDClientNameRunes]))
		if cleaned == "" {
			return fallbackClientID
		}
	}
	return cleaned
}

func (s *Service) cimdHTTPClient() *http.Client {
	if s.rt != nil && s.rt.cimdClient != nil {
		return s.rt.cimdClient
	}
	return newSSRFHardenedHTTPClient(nil)
}

func disallowCIMDRedirect(_ *http.Request, _ []*http.Request) error {
	return errCIMDRedirectDisallowed
}

// IsBlockedSSRFIP reports whether addr is non-public or otherwise disallowed
// for outbound CIMD fetches (loopback, RFC1918, CGNAT, link-local, ULA,
// unspecified, multicast, documentation/reserved, or cloud metadata IPs).
func IsBlockedSSRFIP(addr netip.Addr) bool {
	if !addr.IsValid() {
		return true
	}
	addr = addr.Unmap()
	if addr.IsLoopback() ||
		addr.IsPrivate() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsMulticast() ||
		addr.IsUnspecified() ||
		addr.IsInterfaceLocalMulticast() ||
		!addr.IsGlobalUnicast() {
		return true
	}
	for _, pfx := range extraBlockedSSRFPrefixes {
		if pfx.Contains(addr) {
			return true
		}
	}
	return false
}

// newSSRFHardenedHTTPClient builds an http.Client that resolves DNS once per
// connection, rejects any host resolving to a blocked IP (defeating DNS
// rebinding), dials the validated literal IP directly with a Control guard,
// disallows HTTP redirects, and enforces a 5s timeout.
func newSSRFHardenedHTTPClient(resolver IPResolver) *http.Client {
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	baseDialer := &net.Dialer{
		Timeout:   cimdFetchTimeout,
		KeepAlive: 30 * time.Second,
		Control: func(_, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return fmt.Errorf("mcpoauth: invalid dial address: %w", err)
			}
			addr, err := netip.ParseAddr(host)
			if err != nil || IsBlockedSSRFIP(addr) {
				return errSSRFBlockedIP
			}
			return nil
		},
	}

	dialContext := func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, fmt.Errorf("mcpoauth: invalid target address: %w", err)
		}
		// Reject IP literals directly as defense in depth.
		if _, err := netip.ParseAddr(host); err == nil {
			return nil, errSSRFBlockedIP
		}
		ips, err := resolver.LookupIPAddr(ctx, host)
		if err != nil {
			return nil, err
		}
		if len(ips) == 0 {
			return nil, errors.New("mcpoauth: DNS returned no IP addresses")
		}
		allowed := make([]netip.Addr, 0, len(ips))
		for _, ip := range ips {
			addr, ok := netip.AddrFromSlice(ip.IP)
			if !ok || IsBlockedSSRFIP(addr) {
				return nil, errSSRFBlockedIP
			}
			allowed = append(allowed, addr.Unmap())
		}
		var lastErr error
		for _, addr := range allowed {
			conn, dialErr := baseDialer.DialContext(ctx, network, net.JoinHostPort(addr.String(), port))
			if dialErr == nil {
				return conn, nil
			}
			lastErr = dialErr
		}
		return nil, lastErr
	}

	transport := &http.Transport{
		DialContext:           dialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          16,
		IdleConnTimeout:       30 * time.Second,
		TLSHandshakeTimeout:   cimdFetchTimeout,
		ResponseHeaderTimeout: cimdFetchTimeout,
	}

	return &http.Client{
		Timeout:       cimdFetchTimeout,
		Transport:     transport,
		CheckRedirect: disallowCIMDRedirect,
	}
}

func parseCIMDCacheTTL(cacheControl string) time.Duration {
	if strings.TrimSpace(cacheControl) == "" {
		return cimdCacheDefaultTTL
	}
	for _, part := range strings.Split(cacheControl, ",") {
		part = strings.TrimSpace(part)
		if len(part) < len("max-age=") {
			continue
		}
		if !strings.EqualFold(part[:len("max-age=")], "max-age=") {
			continue
		}
		val := strings.Trim(strings.TrimSpace(part[len("max-age="):]), `"`)
		secs, err := strconv.ParseInt(val, 10, 64)
		if err != nil || secs < 0 {
			continue
		}
		ttl := time.Duration(secs) * time.Second
		if ttl < cimdCacheMinTTL {
			return cimdCacheMinTTL
		}
		if ttl > cimdCacheMaxTTL {
			return cimdCacheMaxTTL
		}
		return ttl
	}
	return cimdCacheDefaultTTL
}

type cimdCacheEntry struct {
	key       string
	client    *ResolvedClient
	expiresAt time.Time
}

type cimdCache struct {
	mu         sync.Mutex
	maxEntries int
	ll         *list.List
	entries    map[string]*list.Element
}

func newCIMDCache(maxEntries int) *cimdCache {
	if maxEntries <= 0 {
		maxEntries = cimdCacheMaxEntries
	}
	return &cimdCache{
		maxEntries: maxEntries,
		ll:         list.New(),
		entries:    make(map[string]*list.Element),
	}
}

func (c *cimdCache) get(key string, now time.Time) (*ResolvedClient, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	elem, ok := c.entries[key]
	if !ok {
		return nil, false
	}
	entry := elem.Value.(*cimdCacheEntry)
	if !now.Before(entry.expiresAt) {
		c.ll.Remove(elem)
		delete(c.entries, key)
		return nil, false
	}
	c.ll.MoveToFront(elem)
	return entry.client, true
}

func (c *cimdCache) put(key string, client *ResolvedClient, expiresAt time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if elem, ok := c.entries[key]; ok {
		entry := elem.Value.(*cimdCacheEntry)
		entry.client = client
		entry.expiresAt = expiresAt
		c.ll.MoveToFront(elem)
		return
	}
	elem := c.ll.PushFront(&cimdCacheEntry{
		key:       key,
		client:    client,
		expiresAt: expiresAt,
	})
	c.entries[key] = elem
	for c.ll.Len() > c.maxEntries {
		back := c.ll.Back()
		if back == nil {
			break
		}
		evicted := back.Value.(*cimdCacheEntry)
		c.ll.Remove(back)
		delete(c.entries, evicted.key)
	}
}

// ValidateRedirectURI validates candidate against registered redirect URIs.
// Rules (inc2-design.md §3.3):
//   - Candidate must parse cleanly, have no fragment (#), and have no userinfo.
//   - Non-loopback URIs must use https://.
//   - Exact string match against registered URIs, EXCEPT RFC 8252 §7.3 loopback
//     native clients: http://127.0.0.1, http://[::1], or http://localhost permit
//     any ephemeral port while scheme, host, path, and query must match exactly.
func ValidateRedirectURI(registered []string, candidate string) bool {
	cand, ok := parseValidRedirectURI(candidate)
	if !ok {
		return false
	}
	candLoopback := isRFC8252Loopback(cand)

	for _, rawReg := range registered {
		reg, regOK := parseValidRedirectURI(rawReg)
		if !regOK {
			continue
		}
		if rawReg == candidate {
			return true
		}
		if candLoopback && isRFC8252Loopback(reg) {
			if strings.EqualFold(reg.Hostname(), cand.Hostname()) &&
				reg.Path == cand.Path &&
				reg.RawQuery == cand.RawQuery {
				return true
			}
		}
	}
	return false
}

func parseValidRedirectURI(raw string) (*url.URL, bool) {
	if raw == "" || strings.Contains(raw, "#") {
		return nil, false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" || u.User != nil || u.Fragment != "" {
		return nil, false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme == "https" {
		return u, true
	}
	if scheme == "http" && isRFC8252Loopback(u) {
		return u, true
	}
	return nil, false
}

func isRFC8252Loopback(u *url.URL) bool {
	if !strings.EqualFold(u.Scheme, "http") {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return host == "127.0.0.1" || host == "::1" || host == "localhost"
}
