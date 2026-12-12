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

package substrate

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-jose/go-jose/v4"
	"k8s.io/client-go/kubernetes"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
)

const (
	// oidcDiscoveryPath is the fixed OpenID Connect discovery path served by
	// Substrate's ate-idp-server (agent-substrate/substrate docs/guides/actor-jwts.md).
	oidcDiscoveryPath = "/.well-known/openid-configuration"

	// maxOIDCResponseBytes bounds OIDC discovery and JWKS HTTP responses so a
	// misbehaving endpoint cannot exhaust broker memory.
	maxOIDCResponseBytes = 1 * 1024 * 1024

	// maxCanonicalJWKSBytes bounds the canonicalized public JWKS JSON embedded
	// in ActorTemplate container Env. Matches ateapi.proto EnvVar.value's
	// +k8s:maxLength=32768 limit so oversized JWKS payloads fail locally with
	// a clear error instead of during CreateActorTemplate.
	maxCanonicalJWKSBytes = 32 * 1024

	// minRSAModulusBits enforces a minimum RSA public-key modulus size when
	// accepting keys from a JWKS.
	minRSAModulusBits = 2048
)

var (
	// jwksCacheTTL is how long a fetched JWKS is reused before re-fetching
	// from the OIDC issuer. Package var so tests can shorten it.
	jwksCacheTTL = 5 * time.Minute

	// jwksMaxStale bounds how long a previously fetched JWKS may be served
	// while refreshes fail.
	jwksMaxStale = time.Hour

	// jwksForcedRefreshMinInterval rate-limits Refresh calls (for example
	// triggered by an unrecognized kid) so invalid/rotated traffic cannot
	// hammer ate-idp-server.
	jwksForcedRefreshMinInterval = 30 * time.Second

	// jwksFetchTimeout bounds one OIDC discovery + JWKS HTTP round-trip.
	jwksFetchTimeout = 15 * time.Second
)

// ValidateBootstrapAuth checks V1SubstrateConfig.BootstrapAuth. Empty defaults
// to "actor_jwt"; the only supported values are "actor_jwt" and
// "first_bootstrap_wins".
func ValidateBootstrapAuth(mode string) error {
	switch mode {
	case "", config.SubstrateBootstrapAuthActorJWT, config.SubstrateBootstrapAuthFirstWins:
		return nil
	default:
		return fmt.Errorf("bootstrap_auth %q is not supported; use %q (default) or %q",
			mode, config.SubstrateBootstrapAuthActorJWT, config.SubstrateBootstrapAuthFirstWins)
	}
}

// ValidateActorJWTIssuer validates V1SubstrateConfig.ActorJWTIssuer when set.
// Matches Substrate's actoridjwt.ValidateIssuer rule: https://<host>[:<port>]
// with no path, query, fragment, userinfo, or surrounding whitespace.
func ValidateActorJWTIssuer(raw string) error {
	if raw == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid actor_jwt_issuer %q: %w", raw, err)
	}
	if u.Hostname() == "" || raw != "https://"+u.Host {
		return fmt.Errorf("actor_jwt_issuer %q must be https://<host>[:<port>] with no path, query, or fragment", raw)
	}
	if err := validateOptionalURLPort(u); err != nil {
		return fmt.Errorf("invalid actor_jwt_issuer %q: %w", raw, err)
	}
	return nil
}

func validateOptionalURLPort(u *url.URL) error {
	if strings.HasSuffix(u.Host, ":") {
		return errors.New("empty port")
	}
	p := u.Port()
	if p == "" {
		return nil
	}
	if p[0] == '0' {
		return fmt.Errorf("invalid port %q", p)
	}
	for i := 0; i < len(p); i++ {
		if p[i] < '0' || p[i] > '9' {
			return fmt.Errorf("invalid port %q", p)
		}
	}
	port, err := strconv.Atoi(p)
	if err != nil || port < 1 || port > 65535 {
		return fmt.Errorf("port %q out of range 1..65535", p)
	}
	return nil
}

// EffectiveBootstrapAuth returns the normalized bootstrap authentication mode
// for sc, defaulting an empty setting to SubstrateBootstrapAuthActorJWT.
func EffectiveBootstrapAuth(sc config.V1SubstrateConfig) string {
	if sc.BootstrapAuth == "" {
		return config.SubstrateBootstrapAuthActorJWT
	}
	return sc.BootstrapAuth
}

// ResolveActorJWTIssuer returns the trusted OIDC issuer URL for Substrate
// actor JWTs. When sc.ActorJWTIssuer is set it is validated and returned as-is;
// otherwise it is inferred as "https://idp.<namespace>.svc" from
// sc.APIEndpoint when the API host has the standard in-cluster form
// "api.<namespace>.svc" (or "api.<namespace>.svc.cluster.local").
func ResolveActorJWTIssuer(sc *config.V1SubstrateConfig) (string, error) {
	if sc == nil {
		return "", errors.New("substrate: no substrate configuration")
	}
	if sc.ActorJWTIssuer != "" {
		if err := ValidateActorJWTIssuer(sc.ActorJWTIssuer); err != nil {
			return "", fmt.Errorf("substrate: %w", err)
		}
		return sc.ActorJWTIssuer, nil
	}

	host := strings.ToLower(strings.TrimSuffix(endpointHost(sc.APIEndpoint), "."))
	trimmed := strings.TrimSuffix(host, ".cluster.local")
	if rest, ok := strings.CutPrefix(trimmed, "api."); ok {
		if ns, ok := strings.CutSuffix(rest, ".svc"); ok && ns != "" && !strings.Contains(ns, ".") && egressAllowLabelPattern.MatchString(ns) {
			return "https://idp." + ns + ".svc", nil
		}
	}
	return "", fmt.Errorf("substrate: cannot infer actor_jwt_issuer from api_endpoint %q (expected api.<namespace>.svc[:port]); set runtimes.<name>.substrate.actor_jwt_issuer explicitly", sc.APIEndpoint)
}

// isClusterServiceHost reports whether host targets an in-cluster Kubernetes
// Service DNS name (*.svc or *.svc.cluster.local), whose serving certificate
// is verified against Substrate's servicedns CA rather than public WebPKI.
func isClusterServiceHost(host string) bool {
	h := strings.ToLower(strings.TrimSuffix(host, "."))
	return strings.HasSuffix(h, ".svc") || strings.HasSuffix(h, ".svc.cluster.local")
}

// ActorJWKSProvider supplies the trusted issuer URL and canonical public JWKS
// JSON used to verify MintActorJwt bootstrap tokens inside actors.
type ActorJWKSProvider interface {
	// JWKS returns the issuer URL and canonical public JWKS JSON, fetching
	// from OIDC discovery if the cache is empty or expired.
	JWKS(ctx context.Context) (issuer string, jwksJSON []byte, err error)
	// Refresh attempts a rate-limited refresh of the JWKS (for example after
	// observing an unknown kid during key rotation) and returns the latest
	// issuer URL and canonical public JWKS JSON.
	Refresh(ctx context.Context) (issuer string, jwksJSON []byte, err error)
}

// StaticActorJWKSProvider implements ActorJWKSProvider from a fixed issuer URL
// and JWKS JSON payload, primarily for tests.
type StaticActorJWKSProvider struct {
	issuer   string
	jwksJSON []byte
}

// NewStaticActorJWKSProvider validates issuer and canonicalizes jwksJSON into an
// ActorJWKSProvider that never performs network I/O.
func NewStaticActorJWKSProvider(issuer string, jwksJSON []byte) (*StaticActorJWKSProvider, error) {
	if issuer == "" {
		return nil, errors.New("substrate: actor JWT issuer must not be empty")
	}
	if err := ValidateActorJWTIssuer(issuer); err != nil {
		return nil, fmt.Errorf("substrate: %w", err)
	}
	canon, _, err := CanonicalizeJWKS(jwksJSON)
	if err != nil {
		return nil, fmt.Errorf("substrate: canonicalize static JWKS: %w", err)
	}
	return &StaticActorJWKSProvider{
		issuer:   issuer,
		jwksJSON: canon,
	}, nil
}

// JWKS returns the static issuer and canonical JWKS copy.
func (p *StaticActorJWKSProvider) JWKS(context.Context) (string, []byte, error) {
	out := make([]byte, len(p.jwksJSON))
	copy(out, p.jwksJSON)
	return p.issuer, out, nil
}

// Refresh returns the static issuer and canonical JWKS copy.
func (p *StaticActorJWKSProvider) Refresh(ctx context.Context) (string, []byte, error) {
	return p.JWKS(ctx)
}

type jwksFlight struct {
	done      chan struct{}
	forced    bool
	freshJSON []byte
	staleJSON []byte
	err       error
}

// ActorJWKSClient fetches and caches public verification keys for Substrate
// actor JWTs via OpenID Connect Discovery (<issuer>/.well-known/openid-configuration
// -> jwks_uri). Concurrent callers share a single in-flight fetch so mutexes
// are never held across network RPCs.
type ActorJWKSClient struct {
	issuer              string
	issuerHost          string
	issuerPort          string
	requireSameJWKSHost bool
	httpClient          *http.Client
	now                 func() time.Time

	mu                   sync.Mutex
	cached               []byte
	fetchedAt            time.Time
	nextRefresh          time.Time
	lastForcedRefresh    time.Time
	lastForcedRefreshErr error
	inflight             *jwksFlight
}

func normalizedHTTPSPort(u *url.URL) string {
	if u == nil {
		return "443"
	}
	if p := u.Port(); p != "" {
		return p
	}
	return "443"
}

// NewActorJWKSClient builds an ActorJWKSClient for sc. For in-cluster
// *.svc / *.svc.cluster.local issuers (such as the default
// https://idp.ate-system.svc), TLS verification uses Substrate's servicedns CA
// trust source (cluster_trust_bundle / ca_file / live ClusterTrustBundles),
// reloaded dynamically on rotation; for external federated HTTPS issuers, TLS
// verification uses the system WebPKI root pool. InsecureSkipVerify is never
// set and HTTP redirects are refused.
func NewActorJWKSClient(ctx context.Context, k8s kubernetes.Interface, sc *config.V1SubstrateConfig) (*ActorJWKSClient, error) {
	issuer, err := ResolveActorJWTIssuer(sc)
	if err != nil {
		return nil, err
	}
	issuerURL, err := url.Parse(issuer)
	if err != nil {
		return nil, fmt.Errorf("substrate: parse actor_jwt_issuer %q: %w", issuer, err)
	}
	issuerHost := issuerURL.Hostname()
	issuerPort := normalizedHTTPSPort(issuerURL)

	var transport *http.Transport
	var requireSameHost bool
	if isClusterServiceHost(issuerHost) {
		tlsSrc, err := newTLSSource(ctx, k8s, tlsSourceOptions{
			serverName:         issuerHost,
			caFile:             sc.CAFile,
			caField:            "ca_file",
			clusterTrustBundle: sc.ClusterTrustBundle,
			what:               "ate-idp-server",
		})
		if err != nil {
			return nil, err
		}
		transport = &http.Transport{
			Proxy:                 nil,
			DialTLSContext:        tlsSrc.DialTLSContext,
			DialContext:           func(context.Context, string, string) (net.Conn, error) { return nil, errPlaintextDialRefused },
			MaxIdleConnsPerHost:   4,
			IdleConnTimeout:       90 * time.Second,
			ResponseHeaderTimeout: jwksFetchTimeout,
		}
		requireSameHost = true
	} else {
		transport = &http.Transport{
			Proxy: http.ProxyFromEnvironment,
			TLSClientConfig: &tls.Config{
				MinVersion: tls.VersionTLS12,
			},
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: jwksFetchTimeout,
			IdleConnTimeout:       90 * time.Second,
			MaxIdleConnsPerHost:   4,
		}
	}

	client := &http.Client{
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return &ActorJWKSClient{
		issuer:              issuer,
		issuerHost:          issuerHost,
		issuerPort:          issuerPort,
		requireSameJWKSHost: requireSameHost,
		httpClient:          client,
		now:                 time.Now,
	}, nil
}

// NewActorJWKSClientWithHTTPClient builds an ActorJWKSClient backed by a
// caller-supplied *http.Client (for tests using httptest.NewTLSServer).
func NewActorJWKSClientWithHTTPClient(issuer string, httpClient *http.Client) (*ActorJWKSClient, error) {
	if issuer == "" {
		return nil, errors.New("substrate: actor JWT issuer must not be empty")
	}
	if err := ValidateActorJWTIssuer(issuer); err != nil {
		return nil, fmt.Errorf("substrate: %w", err)
	}
	if httpClient == nil {
		return nil, errors.New("substrate: HTTP client must not be nil")
	}
	issuerURL, err := url.Parse(issuer)
	if err != nil {
		return nil, fmt.Errorf("substrate: parse actor_jwt_issuer %q: %w", issuer, err)
	}
	issuerHost := issuerURL.Hostname()
	return &ActorJWKSClient{
		issuer:              issuer,
		issuerHost:          issuerHost,
		issuerPort:          normalizedHTTPSPort(issuerURL),
		requireSameJWKSHost: isClusterServiceHost(issuerHost),
		httpClient:          httpClient,
		now:                 time.Now,
	}, nil
}

// JWKS returns the issuer URL and cached canonical public JWKS, refreshing via
// OIDC discovery when the cache is empty or expired.
func (c *ActorJWKSClient) JWKS(ctx context.Context) (string, []byte, error) {
	return c.get(ctx, false)
}

// Refresh attempts a rate-limited refresh from the OIDC issuer and returns the
// latest canonical public JWKS.
func (c *ActorJWKSClient) Refresh(ctx context.Context) (string, []byte, error) {
	return c.get(ctx, true)
}

func (c *ActorJWKSClient) get(ctx context.Context, force bool) (string, []byte, error) {
	c.mu.Lock()
	now := c.now()
	if !force && c.cached != nil && now.Before(c.nextRefresh) {
		out := append([]byte(nil), c.cached...)
		c.mu.Unlock()
		return c.issuer, out, nil
	}
	if err := ctx.Err(); err != nil {
		c.mu.Unlock()
		return "", nil, err
	}
	flight := c.inflight
	if flight != nil {
		if force {
			flight.forced = true
		}
		c.mu.Unlock()
	} else if force && !c.lastForcedRefresh.IsZero() && now.Sub(c.lastForcedRefresh) < jwksForcedRefreshMinInterval {
		if c.lastForcedRefreshErr != nil {
			err := c.lastForcedRefreshErr
			c.mu.Unlock()
			return "", nil, err
		}
		if c.cached != nil && now.Sub(c.fetchedAt) < jwksMaxStale {
			out := append([]byte(nil), c.cached...)
			c.mu.Unlock()
			return c.issuer, out, nil
		}
		// Cached entry has aged past jwksMaxStale; fall through to start a live fetch.
		flight = &jwksFlight{done: make(chan struct{}), forced: true}
		c.inflight = flight
		c.mu.Unlock()
		c.startFetch(ctx, flight)
	} else {
		flight = &jwksFlight{done: make(chan struct{}), forced: force}
		c.inflight = flight
		c.mu.Unlock()
		c.startFetch(ctx, flight)
	}

	select {
	case <-flight.done:
		if flight.freshJSON != nil {
			return c.issuer, append([]byte(nil), flight.freshJSON...), nil
		}
		if !force && flight.staleJSON != nil {
			return c.issuer, append([]byte(nil), flight.staleJSON...), nil
		}
		return "", nil, flight.err
	case <-ctx.Done():
		return "", nil, ctx.Err()
	}
}

func (c *ActorJWKSClient) startFetch(ctx context.Context, flight *jwksFlight) {
	go func() {
		defer close(flight.done)
		fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), jwksFetchTimeout)
		defer cancel()
		jwks, err := c.fetch(fetchCtx)

		c.mu.Lock()
		defer c.mu.Unlock()
		c.inflight = nil
		doneAt := c.now()
		if err == nil {
			c.cached = jwks
			c.fetchedAt = doneAt
			c.nextRefresh = doneAt.Add(jwksCacheTTL)
			c.lastForcedRefreshErr = nil
			if flight.forced {
				c.lastForcedRefresh = doneAt
			}
			flight.freshJSON = append([]byte(nil), jwks...)
			return
		}
		flight.err = err
		if flight.forced {
			c.lastForcedRefresh = doneAt
			c.lastForcedRefreshErr = err
		}
		if c.cached != nil && doneAt.Sub(c.fetchedAt) < jwksMaxStale {
			next := doneAt.Add(jwksForcedRefreshMinInterval)
			if staleEnd := c.fetchedAt.Add(jwksMaxStale); next.After(staleEnd) {
				next = staleEnd
			}
			c.nextRefresh = next
			flight.staleJSON = append([]byte(nil), c.cached...)
		}
	}()
}

type oidcDiscoveryDocument struct {
	Issuer  string `json:"issuer"`
	JWKSURI string `json:"jwks_uri"`
}

func (c *ActorJWKSClient) fetch(ctx context.Context) ([]byte, error) {
	discURL := c.issuer + oidcDiscoveryPath
	rawDisc, err := c.httpGetBounded(ctx, discURL)
	if err != nil {
		return nil, fmt.Errorf("substrate: fetch OIDC discovery %s: %w", discURL, err)
	}
	var doc oidcDiscoveryDocument
	if err := json.Unmarshal(rawDisc, &doc); err != nil {
		return nil, fmt.Errorf("substrate: decode OIDC discovery %s: %w", discURL, err)
	}
	if doc.Issuer != c.issuer {
		return nil, fmt.Errorf("substrate: OIDC discovery issuer %q does not match expected %q", doc.Issuer, c.issuer)
	}
	jwksURL, err := url.Parse(doc.JWKSURI)
	if err != nil || jwksURL.Scheme != "https" || jwksURL.Hostname() == "" || jwksURL.User != nil || jwksURL.Fragment != "" || jwksURL.Opaque != "" {
		return nil, fmt.Errorf("substrate: OIDC discovery returned invalid jwks_uri %q (must be an https:// URL)", doc.JWKSURI)
	}
	if err := validateOptionalURLPort(jwksURL); err != nil {
		return nil, fmt.Errorf("substrate: OIDC discovery returned invalid jwks_uri %q: %w", doc.JWKSURI, err)
	}
	if c.requireSameJWKSHost {
		if !strings.EqualFold(jwksURL.Hostname(), c.issuerHost) || normalizedHTTPSPort(jwksURL) != c.issuerPort {
			return nil, fmt.Errorf("substrate: OIDC discovery jwks_uri origin %q:%s does not match in-cluster issuer %q:%s",
				jwksURL.Hostname(), normalizedHTTPSPort(jwksURL), c.issuerHost, c.issuerPort)
		}
	} else if !strings.EqualFold(jwksURL.Hostname(), c.issuerHost) {
		if strings.Contains(jwksURL.Hostname(), "*") {
			return nil, fmt.Errorf("substrate: OIDC discovery cross-origin jwks_uri host %q rejected: wildcard hostnames are not permitted", jwksURL.Hostname())
		}
		if err := ValidateEgressAllow([]string{jwksURL.Hostname()}); err != nil {
			return nil, fmt.Errorf("substrate: OIDC discovery cross-origin jwks_uri host %q rejected: %w", jwksURL.Hostname(), err)
		}
	}

	rawJWKS, err := c.httpGetBounded(ctx, doc.JWKSURI)
	if err != nil {
		return nil, fmt.Errorf("substrate: fetch JWKS %s: %w", doc.JWKSURI, err)
	}
	canon, _, err := CanonicalizeJWKS(rawJWKS)
	if err != nil {
		return nil, fmt.Errorf("substrate: validate JWKS from %s: %w", doc.JWKSURI, err)
	}
	return canon, nil
}

func (c *ActorJWKSClient) httpGetBounded(ctx context.Context, rawURL string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected HTTP status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxOIDCResponseBytes+1))
	if err != nil {
		return nil, err
	}
	if len(body) > maxOIDCResponseBytes {
		return nil, fmt.Errorf("response exceeds %d bytes", maxOIDCResponseBytes)
	}
	return body, nil
}

type rawJWKSEnvelope struct {
	Keys []json.RawMessage `json:"keys"`
}

type rawJWKMetadata struct {
	Kty    string          `json:"kty"`
	Kid    string          `json:"kid"`
	Use    string          `json:"use"`
	Crv    string          `json:"crv"`
	KeyOps json.RawMessage `json:"key_ops"`
	K      json.RawMessage `json:"k"`
	D      json.RawMessage `json:"d"`
	P      json.RawMessage `json:"p"`
	Q      json.RawMessage `json:"q"`
	DP     json.RawMessage `json:"dp"`
	DQ     json.RawMessage `json:"dq"`
	QI     json.RawMessage `json:"qi"`
	Oth    json.RawMessage `json:"oth"`
}

func isJSONPresent(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null"))
}

func rawJWKHasNonPublicMaterial(m rawJWKMetadata) bool {
	if strings.EqualFold(m.Kty, "oct") {
		return true
	}
	for _, f := range []json.RawMessage{m.K, m.D, m.P, m.Q, m.DP, m.DQ, m.QI, m.Oth} {
		if isJSONPresent(f) {
			return true
		}
	}
	return false
}

func rawJWKAllowsVerify(m rawJWKMetadata) bool {
	if m.Use != "" && m.Use != "sig" {
		return false
	}
	if isJSONPresent(m.KeyOps) {
		var ops []string
		if err := json.Unmarshal(m.KeyOps, &ops); err != nil {
			return false
		}
		if !slices.Contains(ops, "verify") {
			return false
		}
	}
	return true
}

func isSupportedAsymmetricJWKHeader(kty, crv string) bool {
	switch kty {
	case "EC":
		return crv == "P-256" || crv == "P-384" || crv == "P-521"
	case "RSA":
		return true
	default:
		return false
	}
}

// CanonicalizeJWKS parses raw JWKS JSON, enforces that only asymmetric public
// signing keys with unique non-empty key IDs are kept, and serializes a
// deterministic, minimal JSON representation sorted by kid alongside the set
// of accepted key IDs. Unsupported public key types/curves (such as X25519 or
// future algorithms) are skipped per RFC 7517 §5, while any non-public
// (private or symmetric) key or duplicate kid fails closed.
func CanonicalizeJWKS(raw []byte) ([]byte, map[string]bool, error) {
	var env rawJWKSEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, nil, fmt.Errorf("decode JWKS JSON: %w", err)
	}
	if len(env.Keys) == 0 {
		return nil, nil, errors.New("JWKS contains no keys")
	}

	accepted := make([]jose.JSONWebKey, 0, len(env.Keys))
	seen := make(map[string]bool, len(env.Keys))
	for _, rawKey := range env.Keys {
		var meta rawJWKMetadata
		if err := json.Unmarshal(rawKey, &meta); err != nil {
			return nil, nil, fmt.Errorf("decode JWKS key entry: %w", err)
		}
		if rawJWKHasNonPublicMaterial(meta) {
			return nil, nil, fmt.Errorf("JWKS key %q is not a public key", meta.Kid)
		}
		if meta.Kid == "" {
			continue
		}
		if !rawJWKAllowsVerify(meta) {
			continue
		}
		if !isSupportedAsymmetricJWKHeader(meta.Kty, meta.Crv) {
			continue
		}
		var k jose.JSONWebKey
		if err := json.Unmarshal(rawKey, &k); err != nil {
			if errors.Is(err, jose.ErrUnsupportedKeyType) {
				continue
			}
			return nil, nil, fmt.Errorf("decode JWKS key %q: %w", meta.Kid, err)
		}
		if !k.IsPublic() {
			return nil, nil, fmt.Errorf("JWKS key %q is not a public key", k.KeyID)
		}
		alg, ok := normalizePublicSigningKey(k.Key, k.Algorithm)
		if !ok {
			continue
		}
		if seen[k.KeyID] {
			return nil, nil, fmt.Errorf("JWKS contains duplicate key ID %q", k.KeyID)
		}
		seen[k.KeyID] = true
		accepted = append(accepted, jose.JSONWebKey{
			Key:       k.Key,
			KeyID:     k.KeyID,
			Algorithm: alg,
			Use:       "sig",
		})
	}
	if len(accepted) == 0 {
		return nil, nil, errors.New("JWKS contains no usable asymmetric public signing keys")
	}
	sort.Slice(accepted, func(i, j int) bool { return accepted[i].KeyID < accepted[j].KeyID })

	canon, err := json.Marshal(jose.JSONWebKeySet{Keys: accepted})
	if err != nil {
		return nil, nil, fmt.Errorf("marshal canonical JWKS: %w", err)
	}
	if len(canon) > maxCanonicalJWKSBytes {
		return nil, nil, fmt.Errorf("canonical JWKS size %d exceeds limit of %d bytes", len(canon), maxCanonicalJWKSBytes)
	}
	return canon, seen, nil
}

// normalizePublicSigningKey checks that key is a supported asymmetric public
// key (ECDSA P-256/P-384/P-521 or RSA >= 2048 bits) compatible with declaredAlg
// (if non-empty) and returns the canonical JWS algorithm name (or "" for RSA
// keys that omit alg in the JWK).
func normalizePublicSigningKey(key any, declaredAlg string) (string, bool) {
	switch pub := key.(type) {
	case *ecdsa.PublicKey:
		var wantAlg string
		switch pub.Curve {
		case elliptic.P256():
			wantAlg = string(jose.ES256)
		case elliptic.P384():
			wantAlg = string(jose.ES384)
		case elliptic.P521():
			wantAlg = string(jose.ES512)
		default:
			return "", false
		}
		if declaredAlg != "" && declaredAlg != wantAlg {
			return "", false
		}
		return wantAlg, true
	case *rsa.PublicKey:
		if pub.N == nil || pub.N.BitLen() < minRSAModulusBits || pub.E < 3 || pub.E%2 == 0 || pub.E > 1<<31-1 {
			return "", false
		}
		switch declaredAlg {
		case "", string(jose.RS256), string(jose.RS384), string(jose.RS512):
			return declaredAlg, true
		default:
			return "", false
		}
	default:
		return "", false
	}
}

// JWKSContainsKeyID reports whether canonical JWKS JSON contains a key with
// the given non-empty kid.
func JWKSContainsKeyID(jwksJSON []byte, kid string) bool {
	if kid == "" || len(jwksJSON) == 0 {
		return false
	}
	var set struct {
		Keys []struct {
			KeyID string `json:"kid"`
		} `json:"keys"`
	}
	if err := json.Unmarshal(jwksJSON, &set); err != nil {
		return false
	}
	for _, k := range set.Keys {
		if k.KeyID == kid {
			return true
		}
	}
	return false
}

// ExtractJWTHeaderKeyID decodes the unverified JOSE header of a compact JWT
// and returns its "kid" field, or "" if malformed or absent. Used only for
// cache-staleness detection on the broker side after MintActorJwt, never for
// authorization.
func ExtractJWTHeaderKeyID(token string) string {
	hdrB64, _, ok := strings.Cut(token, ".")
	if !ok || hdrB64 == "" {
		return ""
	}
	raw, err := base64.RawURLEncoding.DecodeString(hdrB64)
	if err != nil {
		return ""
	}
	var hdr struct {
		KeyID string `json:"kid"`
	}
	if err := json.Unmarshal(raw, &hdr); err != nil {
		return ""
	}
	return hdr.KeyID
}
