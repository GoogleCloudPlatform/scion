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

package transportauth

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	// EnvTransportSA is the service account email used to mint in-memory
	// transport tokens through the IAM Credentials API (signJwt or
	// generateIdToken).
	EnvTransportSA = "SCION_TRANSPORT_SA"

	// EnvTransportIAPMethod selects how IAP transport tokens are minted when
	// SCION_TRANSPORT_SA is configured: "signjwt" (Cloud Run Direct IAP via
	// iam.serviceAccounts.signJwt) or "idtoken" (Load Balancer / custom OAuth
	// IAP via generateIdToken). When empty, inferred from the audience.
	EnvTransportIAPMethod = "SCION_TRANSPORT_IAP_METHOD"

	// IAPMethodSignJWT mints a self-signed service account JWT via IAM
	// Credentials signJwt (Cloud Run Direct IAP, aud = service URL).
	IAPMethodSignJWT = "signjwt"

	// IAPMethodIDToken mints a Google OIDC ID token via IAM Credentials
	// generateIdToken (Load Balancer / custom OAuth IAP, aud = OAuth client ID).
	IAPMethodIDToken = "idtoken"
)

// AccessTokenProviderConstructor creates an AccessTokenProvider (typically
// backed by Application Default Credentials in pkg/transportauth/adcsource)
// without pulling Google API client libraries into pkg/transportauth.
type AccessTokenProviderConstructor func() (AccessTokenProvider, error)

// DefaultAccessTokenProvider is the optional default ADC access token provider
// constructor. Packages that link Google API client libraries (such as
// pkg/transportauth/adcsource) register it at init time, keeping lean binaries
// like sciontool free of those dependencies.
var DefaultAccessTokenProvider AccessTokenProviderConstructor

// ResolveIAPMethod validates an explicit IAP method ("signjwt" or "idtoken")
// or infers one from mode and audience when method is empty:
//   - mode "cloudrun_invoker" infers "idtoken" (Cloud Run IAM invoker requires
//     Google-signed OIDC ID tokens).
//   - Otherwise, an empty audience or an http(s):// URL audience infers
//     "signjwt" (Cloud Run Direct IAP).
//   - Any other non-empty audience (e.g. an OAuth client ID) infers "idtoken".
func ResolveIAPMethod(mode, method, audience string) (string, error) {
	m := strings.ToLower(strings.TrimSpace(method))
	isCloudRunInvoker := strings.EqualFold(strings.TrimSpace(mode), "cloudrun_invoker")
	switch m {
	case IAPMethodSignJWT:
		if isCloudRunInvoker {
			return "", errors.New(`IAP method "signjwt" cannot be used with transport mode "cloudrun_invoker" (use "idtoken")`)
		}
		return m, nil
	case IAPMethodIDToken:
		return m, nil
	case "":
		if isCloudRunInvoker {
			return IAPMethodIDToken, nil
		}
		aud := strings.TrimSpace(audience)
		if aud == "" || isHTTPURL(aud) {
			return IAPMethodSignJWT, nil
		}
		return IAPMethodIDToken, nil
	default:
		return "", fmt.Errorf("invalid IAP method %q: must be %q or %q", method, IAPMethodSignJWT, IAPMethodIDToken)
	}
}

func isHTTPURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	return scheme == "https" || scheme == "http"
}

// DefaultSignJWTAudience normalizes a hub endpoint URL for use as the default
// signJwt aud claim (lowercase scheme and host, default port stripped, path
// without trailing slash, query, or fragment). Returns "" when raw is not a
// valid http(s) URL or contains user info.
func DefaultSignJWTAudience(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || strings.Contains(raw, "@") {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil {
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
	port := u.Port()
	if (scheme == "https" && port == "443") || (scheme == "http" && port == "80") {
		port = ""
	}
	hostport := host
	if port != "" {
		hostport = net.JoinHostPort(host, port)
	} else if strings.Contains(host, ":") {
		hostport = "[" + host + "]"
	}
	path := strings.TrimRight(u.EscapedPath(), "/")
	return scheme + "://" + hostport + path
}

// ValidateTargetServiceAccount validates a GCP service account email for IAM
// Credentials calls: exactly one '@', non-empty local part, dotted domain,
// and no whitespace, URL delimiters, or control characters.
func ValidateTargetServiceAccount(sa string) error {
	if sa == "" || strings.ContainsAny(sa, "/?#%: \t\r\n") {
		return fmt.Errorf("invalid target service account %q", sa)
	}
	for _, r := range sa {
		if r <= ' ' || r == 0x7f {
			return fmt.Errorf("invalid target service account %q", sa)
		}
	}
	local, domain, ok := strings.Cut(sa, "@")
	if !ok || local == "" || domain == "" || strings.Contains(domain, "@") ||
		!strings.Contains(domain, ".") || strings.HasPrefix(domain, ".") || strings.HasSuffix(domain, ".") {
		return fmt.Errorf("invalid target service account %q", sa)
	}
	return nil
}

// ValidateTokenAudience validates that aud is non-empty and free of whitespace
// or control characters.
func ValidateTokenAudience(aud string) error {
	if aud == "" {
		return errors.New("a transport token audience is required")
	}
	for _, r := range aud {
		if r <= ' ' || r == 0x7f {
			return errors.New("invalid transport token audience: must not contain whitespace or control characters")
		}
	}
	return nil
}

func computeRefreshAt(now, expiry time.Time) time.Time {
	remaining := expiry.Sub(now)
	if remaining > RefreshMargin {
		return expiry.Add(-RefreshMargin)
	}
	return now.Add(remaining / 2)
}

// IAMSignJWTSource is a thread-safe, in-memory TokenSource that mints
// self-signed service account JWTs for Cloud Run Direct IAP via the IAM
// Credentials API (iam.serviceAccounts.signJwt). It caches each signed JWT in
// memory, deduplicates concurrent refreshes, refreshes before expiry, and
// never writes tokens to disk or leaks token material in errors.
type IAMSignJWTSource struct {
	targetSA   string
	audience   string
	access     AccessTokenProvider
	iamBaseURL string
	httpClient *http.Client
	now        func() time.Time
	ttl        time.Duration

	mu        sync.RWMutex
	token     string
	expiresAt time.Time
	refreshAt time.Time
}

// IAMSignJWTOption configures an IAMSignJWTSource.
type IAMSignJWTOption func(*IAMSignJWTSource)

// WithSignJWTIAMCredentialsURL overrides the IAM Credentials base URL (tests).
func WithSignJWTIAMCredentialsURL(u string) IAMSignJWTOption {
	return func(s *IAMSignJWTSource) { s.iamBaseURL = strings.TrimRight(u, "/") }
}

// WithSignJWTClock overrides the clock (tests).
func WithSignJWTClock(now func() time.Time) IAMSignJWTOption {
	return func(s *IAMSignJWTSource) { s.now = now }
}

// WithSignJWTHTTPClient overrides the HTTP client used for IAM Credentials calls.
func WithSignJWTHTTPClient(hc *http.Client) IAMSignJWTOption {
	return func(s *IAMSignJWTSource) {
		if hc != nil {
			s.httpClient = hc
		}
	}
}

// WithSignJWTTTL overrides the requested JWT lifetime (default 1h, capped at 1h).
func WithSignJWTTTL(d time.Duration) IAMSignJWTOption {
	return func(s *IAMSignJWTSource) {
		if d > 0 && d <= DefaultTTL {
			s.ttl = d
		}
	}
}

// NewIAMSignJWTSource returns a TokenSource minting self-signed JWTs as
// targetSA for audience through IAM Credentials signJwt.
func NewIAMSignJWTSource(targetSA, audience string, access AccessTokenProvider, opts ...IAMSignJWTOption) (*IAMSignJWTSource, error) {
	targetSA = strings.TrimSpace(targetSA)
	audience = strings.TrimSpace(audience)
	if err := ValidateTargetServiceAccount(targetSA); err != nil {
		return nil, err
	}
	if err := ValidateTokenAudience(audience); err != nil {
		return nil, err
	}
	if access == nil {
		return nil, errors.New("an access token provider is required")
	}
	s := &IAMSignJWTSource{
		targetSA:   targetSA,
		audience:   audience,
		access:     access,
		iamBaseURL: DefaultIAMCredentialsURL,
		httpClient: &http.Client{Timeout: iamFetchTimeout},
		now:        time.Now,
		ttl:        DefaultTTL,
	}
	for _, o := range opts {
		o(s)
	}
	return s, nil
}

// Token returns a valid signed JWT, minting a new one when the cached token is
// absent or within RefreshMargin of expiry. Concurrent callers share a single
// refresh. Any failure is returned without falling back.
func (s *IAMSignJWTSource) Token() (string, error) {
	s.mu.RLock()
	if s.token != "" && s.now().Before(s.refreshAt) {
		tok := s.token
		s.mu.RUnlock()
		return tok, nil
	}
	s.mu.RUnlock()

	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.now()
	if s.token != "" && now.Before(s.refreshAt) {
		return s.token, nil
	}

	access, err := s.access.AccessToken()
	if err != nil {
		return "", err
	}

	claimsPayload, err := json.Marshal(map[string]any{
		"iss":   s.targetSA,
		"sub":   s.targetSA,
		"email": s.targetSA,
		"aud":   s.audience,
		"iat":   now.Unix(),
		"exp":   now.Add(s.ttl).Unix(),
	})
	if err != nil {
		return "", fmt.Errorf("signJwt as %s: encode claims: %w", s.targetSA, err)
	}
	reqBody, err := json.Marshal(map[string]string{
		"payload": string(claimsPayload),
	})
	if err != nil {
		return "", fmt.Errorf("signJwt as %s: encode request: %w", s.targetSA, err)
	}

	endpoint := s.iamBaseURL + "/v1/projects/-/serviceAccounts/" + url.PathEscape(s.targetSA) + ":signJwt"
	req, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(reqBody))
	if err != nil {
		return "", fmt.Errorf("signJwt as %s: build request: %w", s.targetSA, err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+access)

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("signJwt as %s: IAM Credentials unreachable: %w", s.targetSA, scrubURLError(err))
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxTokenResponseBytes))
	if err != nil {
		return "", fmt.Errorf("signJwt as %s: read response: %w", s.targetSA, err)
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("signJwt as %s: IAM Credentials returned %d%s", s.targetSA, resp.StatusCode, iamErrorStatus(body))
	}

	var tr struct {
		KeyID     string `json:"keyId"`
		SignedJWT string `json:"signedJwt"`
	}
	if err := json.Unmarshal(body, &tr); err != nil || tr.SignedJWT == "" {
		return "", fmt.Errorf("signJwt as %s: malformed response", s.targetSA)
	}

	claims, err := DecodeIDTokenClaims(tr.SignedJWT)
	if err != nil {
		return "", fmt.Errorf("signJwt as %s: %w", s.targetSA, err)
	}
	if !claims.HasAudience(s.audience) {
		return "", fmt.Errorf("signJwt as %s: token audience does not match the requested audience", s.targetSA)
	}
	if !strings.EqualFold(claims.Email, s.targetSA) {
		return "", fmt.Errorf("signJwt as %s: token email does not match the service account", s.targetSA)
	}
	if !strings.EqualFold(claims.Issuer, s.targetSA) {
		return "", fmt.Errorf("signJwt as %s: token issuer does not match the service account", s.targetSA)
	}
	if !strings.EqualFold(claims.Subject, s.targetSA) {
		return "", fmt.Errorf("signJwt as %s: token subject does not match the service account", s.targetSA)
	}
	postNow := s.now()
	if claims.Expiry.IsZero() || !claims.Expiry.After(postNow) {
		return "", fmt.Errorf("signJwt as %s: token has no future expiry", s.targetSA)
	}

	s.token = tr.SignedJWT
	s.expiresAt = claims.Expiry.UTC()
	s.refreshAt = computeRefreshAt(postNow, s.expiresAt)
	return s.token, nil
}

// SetToken replaces the cached token and expiry.
func (s *IAMSignJWTSource) SetToken(token string, expiry time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.token = token
	s.expiresAt = expiry
	if !expiry.IsZero() {
		s.refreshAt = computeRefreshAt(s.now(), expiry)
	} else {
		s.refreshAt = time.Time{}
	}
}

// Expiry returns the cached token's expiry (zero before the first mint).
func (s *IAMSignJWTSource) Expiry() time.Time {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.expiresAt
}

// TargetServiceAccount returns the service account JWTs are signed as.
func (s *IAMSignJWTSource) TargetServiceAccount() string { return s.targetSA }

// Audience returns the audience JWTs are signed for.
func (s *IAMSignJWTSource) Audience() string { return s.audience }

func (s *IAMSignJWTSource) failClosed() bool { return true }

// NewIAMTransportSource creates an in-memory IAM Credentials TokenSource
// (IAMSignJWTSource or IAMIDTokenSource) for targetSA using accessNew (or
// DefaultAccessTokenProvider when nil). For signjwt, an empty audience falls
// back to DefaultSignJWTAudience(defaultEndpoint).
func NewIAMTransportSource(mode, targetSA, iapMethod, audience, defaultEndpoint string, accessNew AccessTokenProviderConstructor) (TokenSource, error) {
	targetSA = strings.TrimSpace(targetSA)
	if err := ValidateTargetServiceAccount(targetSA); err != nil {
		return nil, err
	}
	aud := strings.TrimSpace(audience)
	method, err := ResolveIAPMethod(mode, iapMethod, aud)
	if err != nil {
		return nil, err
	}
	if aud == "" && method == IAPMethodSignJWT {
		aud = DefaultSignJWTAudience(defaultEndpoint)
	}
	if aud == "" {
		if method == IAPMethodIDToken {
			return nil, fmt.Errorf("IAM generateIdToken transport auth requires an OAuth client ID audience (%s)", EnvTransportAudience)
		}
		return nil, fmt.Errorf("IAM signJwt transport auth requires a target service URL audience (%s)", EnvTransportAudience)
	}
	if accessNew == nil {
		accessNew = DefaultAccessTokenProvider
	}
	if accessNew == nil {
		return nil, fmt.Errorf("ADC access token provider is not available for %s=%s", EnvTransportSA, targetSA)
	}
	access, err := accessNew()
	if err != nil {
		return nil, fmt.Errorf("ADC access token for %s: %w (run 'gcloud auth application-default login' or configure GOOGLE_APPLICATION_CREDENTIALS)", targetSA, err)
	}
	switch method {
	case IAPMethodSignJWT:
		return NewIAMSignJWTSource(targetSA, aud, access)
	case IAPMethodIDToken:
		return NewIAMIDTokenSource(targetSA, aud, access)
	default:
		return nil, fmt.Errorf("unsupported IAP method %q", method)
	}
}
