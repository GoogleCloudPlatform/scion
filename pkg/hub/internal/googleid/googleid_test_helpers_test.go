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

package googleid

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
)

// Self-contained test helpers for google_credential_validator_test.go,
// google_credential_validator_upstream_text_test.go, and
// google_credential_cache_test.go so they travel with the internal/googleid
// move without separating staying pkg/hub tests from google_helpers_test.go.

type gidCountingBaseValidator struct {
	mu sync.Mutex

	idTokenCalls     int
	accessTokenCalls int

	idTokenResult *ValidatedGoogleIdentity
	idTokenErr    error

	accessTokenResult *ValidatedGoogleIdentity
	accessTokenErr    error

	delay time.Duration
}

func (v *gidCountingBaseValidator) ValidateIDToken(_ context.Context, _ string, _ []string) (*ValidatedGoogleIdentity, error) {
	v.mu.Lock()
	v.idTokenCalls++
	v.mu.Unlock()
	if v.delay > 0 {
		time.Sleep(v.delay)
	}
	return v.idTokenResult, v.idTokenErr
}

func (v *gidCountingBaseValidator) ValidateAccessToken(_ context.Context, _ string, _ []string) (*ValidatedGoogleIdentity, error) {
	v.mu.Lock()
	v.accessTokenCalls++
	v.mu.Unlock()
	if v.delay > 0 {
		time.Sleep(v.delay)
	}
	return v.accessTokenResult, v.accessTokenErr
}

func (v *gidCountingBaseValidator) totalIDTokenCalls() int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.idTokenCalls
}

func (v *gidCountingBaseValidator) totalAccessTokenCalls() int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.accessTokenCalls
}

type gidFakeCacheMetrics struct {
	mu      sync.Mutex
	results []GoogleValidatorCacheResult
}

func (f *gidFakeCacheMetrics) RecordGoogleValidatorCache(result GoogleValidatorCacheResult) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.results = append(f.results, result)
}

func (f *gidFakeCacheMetrics) all() []GoogleValidatorCacheResult {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]GoogleValidatorCacheResult, len(f.results))
	copy(out, f.results)
	return out
}

func (f *gidFakeCacheMetrics) count(result GoogleValidatorCacheResult) int {
	n := 0
	for _, r := range f.all() {
		if r == result {
			n++
		}
	}
	return n
}

type gidTestKeyPair struct {
	key *rsa.PrivateKey
	kid string
}

func newGIDTestKeyPair(kid string) *gidTestKeyPair {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(fmt.Sprintf("generate RSA key: %v", err))
	}
	return &gidTestKeyPair{key: key, kid: kid}
}

func gidJWKSJSON(keys ...*gidTestKeyPair) []byte {
	jwks := jose.JSONWebKeySet{}
	for _, kp := range keys {
		jwks.Keys = append(jwks.Keys, jose.JSONWebKey{
			Key:       &kp.key.PublicKey,
			KeyID:     kp.kid,
			Algorithm: string(jose.RS256),
			Use:       "sig",
		})
	}
	data, err := json.Marshal(jwks)
	if err != nil {
		panic(fmt.Sprintf("marshal JWKS: %v", err))
	}
	return data
}

func gidSignIDToken(kp *gidTestKeyPair, claims map[string]interface{}) string {
	signerOpts := (&jose.SignerOptions{}).WithType("JWT")
	signerOpts.WithHeader("kid", kp.kid)

	signer, err := jose.NewSigner(
		jose.SigningKey{Algorithm: jose.RS256, Key: kp.key},
		signerOpts,
	)
	if err != nil {
		panic(fmt.Sprintf("create signer: %v", err))
	}

	data, err := json.Marshal(claims)
	if err != nil {
		panic(fmt.Sprintf("marshal claims: %v", err))
	}

	obj, err := signer.Sign(data)
	if err != nil {
		panic(fmt.Sprintf("sign JWT: %v", err))
	}

	serialized, err := obj.CompactSerialize()
	if err != nil {
		panic(fmt.Sprintf("serialize JWT: %v", err))
	}
	return serialized
}

func gidValidIDTokenClaims() map[string]interface{} {
	now := time.Now()
	return map[string]interface{}{
		"iss":            GoogleIssuerHTTPS,
		"sub":            "google-sub-test-123",
		"aud":            "test-client-id.apps.googleusercontent.com",
		"email":          "user@gmail.com",
		"email_verified": true,
		"name":           "Test User",
		"picture":        "https://example.com/photo.jpg",
		"exp":            now.Add(30 * time.Minute).Unix(),
		"iat":            now.Unix(),
		"nbf":            now.Add(-1 * time.Minute).Unix(),
	}
}

type gidTestEndpoints struct {
	jwksServer      *httptest.Server
	tokenInfoServer *httptest.Server
	userInfoServer  *httptest.Server
}

func newGIDTestEndpoints(jwksHandler, tokenInfoHandler, userInfoHandler http.Handler) *gidTestEndpoints {
	return &gidTestEndpoints{
		jwksServer:      httptest.NewServer(jwksHandler),
		tokenInfoServer: httptest.NewServer(tokenInfoHandler),
		userInfoServer:  httptest.NewServer(userInfoHandler),
	}
}

func (e *gidTestEndpoints) close() {
	e.jwksServer.Close()
	e.tokenInfoServer.Close()
	e.userInfoServer.Close()
}

func newGIDTestValidator(endpoints *gidTestEndpoints) GoogleCredentialValidator {
	client := &http.Client{
		Timeout: 5 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return fmt.Errorf("redirect not allowed to pinned Google endpoint: %s", req.URL)
		},
		Transport: &gidURLRewriter{
			jwksURL:      endpoints.jwksServer.URL,
			tokenInfoURL: endpoints.tokenInfoServer.URL,
			userInfoURL:  endpoints.userInfoServer.URL,
		},
	}
	return NewGoogleCredentialValidator(client)
}

type gidURLRewriter struct {
	jwksURL      string
	tokenInfoURL string
	userInfoURL  string
	transport    http.RoundTripper
}

func (r *gidURLRewriter) RoundTrip(req *http.Request) (*http.Response, error) {
	url := req.URL.String()
	switch {
	case strings.HasPrefix(url, GoogleJWKSURL):
		req = req.Clone(req.Context())
		req.URL.Scheme = "http"
		req.URL.Host = strings.TrimPrefix(r.jwksURL, "http://")
		req.URL.Path = "/"
	case strings.HasPrefix(url, GoogleTokenInfoURL):
		req = req.Clone(req.Context())
		req.URL.Scheme = "http"
		req.URL.Host = strings.TrimPrefix(r.tokenInfoURL, "http://")
		req.URL.Path = "/"
	case strings.HasPrefix(url, GoogleUserInfoURL):
		req = req.Clone(req.Context())
		req.URL.Scheme = "http"
		req.URL.Host = strings.TrimPrefix(r.userInfoURL, "http://")
		req.URL.Path = "/"
	}
	if r.transport != nil {
		return r.transport.RoundTrip(req)
	}
	return http.DefaultTransport.RoundTrip(req)
}

type gidRoundTripFunc func(*http.Request) (*http.Response, error)

func (f gidRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func gidHTTPJSONResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Status:     http.StatusText(status),
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

const gidUpstreamMarker = "UPSTREAM-MARKER-7504"

var gidUpstreamMarkerBody = gidUpstreamMarker + "\x1b[2J\r\nlevel=INFO msg=forged\u202e" + strings.Repeat("A", 8000)

func gidAssertUpstreamTextRendered(t *testing.T, s string) {
	t.Helper()
	if !strings.Contains(s, gidUpstreamMarker) {
		t.Errorf("text does not carry the upstream marker: %q", s)
	}
	for _, raw := range []string{"\x1b", "\r", "\n", "\u202e"} {
		if strings.Contains(s, raw) {
			t.Errorf("text carries raw %q: %q", raw, s)
		}
	}
	if n := strings.Count(s, "A"); n > 512 {
		t.Errorf("text carries %d bytes of padding, want at most %d", n, 512)
	}
}
