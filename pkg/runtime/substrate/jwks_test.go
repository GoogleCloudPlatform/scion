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
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
)

func mustECDSAKey(t *testing.T, curve elliptic.Curve) *ecdsa.PrivateKey {
	t.Helper()
	k, err := ecdsa.GenerateKey(curve, rand.Reader)
	if err != nil {
		t.Fatalf("generate ecdsa key: %v", err)
	}
	return k
}

func mustRSAKey(t *testing.T, bits int) *rsa.PrivateKey {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, bits)
	if err != nil {
		t.Fatalf("generate rsa key (%d bits): %v", bits, err)
	}
	return k
}

func mustMarshalJWKS(t *testing.T, keys ...jose.JSONWebKey) []byte {
	t.Helper()
	raw, err := json.Marshal(jose.JSONWebKeySet{Keys: keys})
	if err != nil {
		t.Fatalf("marshal JWKS: %v", err)
	}
	return raw
}

func TestValidateBootstrapAuth(t *testing.T) {
	valid := []string{
		"",
		config.SubstrateBootstrapAuthActorJWT,
		config.SubstrateBootstrapAuthFirstWins,
	}
	for _, mode := range valid {
		if err := ValidateBootstrapAuth(mode); err != nil {
			t.Errorf("ValidateBootstrapAuth(%q) unexpected error: %v", mode, err)
		}
	}

	invalid := []string{
		"none",
		"ACTOR_JWT",
		"actor-jwt",
		"first_bootstrap_wins ",
		"static",
	}
	for _, mode := range invalid {
		if err := ValidateBootstrapAuth(mode); err == nil {
			t.Errorf("ValidateBootstrapAuth(%q) = nil, want error", mode)
		}
	}
}

func TestEffectiveBootstrapAuth(t *testing.T) {
	if got := EffectiveBootstrapAuth(config.V1SubstrateConfig{}); got != config.SubstrateBootstrapAuthActorJWT {
		t.Errorf("EffectiveBootstrapAuth(empty) = %q, want %q", got, config.SubstrateBootstrapAuthActorJWT)
	}
	if got := EffectiveBootstrapAuth(config.V1SubstrateConfig{BootstrapAuth: config.SubstrateBootstrapAuthFirstWins}); got != config.SubstrateBootstrapAuthFirstWins {
		t.Errorf("EffectiveBootstrapAuth(first_bootstrap_wins) = %q, want %q", got, config.SubstrateBootstrapAuthFirstWins)
	}
}

func TestValidateActorJWTIssuer(t *testing.T) {
	valid := []string{
		"",
		"https://idp.ate-system.svc",
		"https://idp.ate-system.svc:8443",
		"https://issuer.example.com",
		"https://127.0.0.1:4443",
	}
	for _, iss := range valid {
		if err := ValidateActorJWTIssuer(iss); err != nil {
			t.Errorf("ValidateActorJWTIssuer(%q) unexpected error: %v", iss, err)
		}
	}

	invalid := []string{
		"http://idp.ate-system.svc",
		"https://idp.ate-system.svc/",
		"https://idp.ate-system.svc/oidc",
		"https://idp.ate-system.svc?foo=bar",
		"https://idp.ate-system.svc#frag",
		"https://user:pass@idp.ate-system.svc",
		"https://idp.ate-system.svc:",
		"https://idp.ate-system.svc:0",
		"https://idp.ate-system.svc:65536",
		"https://idp.ate-system.svc:0443",
		"https://",
		" https://idp.ate-system.svc",
		"idp.ate-system.svc",
	}
	for _, iss := range invalid {
		if err := ValidateActorJWTIssuer(iss); err == nil {
			t.Errorf("ValidateActorJWTIssuer(%q) = nil, want error", iss)
		}
	}
}

func TestResolveActorJWTIssuer(t *testing.T) {
	cases := []struct {
		name    string
		sc      *config.V1SubstrateConfig
		want    string
		wantErr string
	}{
		{
			name:    "nil config",
			sc:      nil,
			wantErr: "no substrate configuration",
		},
		{
			name: "explicit issuer wins over api_endpoint",
			sc: &config.V1SubstrateConfig{
				APIEndpoint:    "custom.example.com:443",
				ActorJWTIssuer: "https://idp.example.com",
			},
			want: "https://idp.example.com",
		},
		{
			name: "explicit invalid issuer rejected",
			sc: &config.V1SubstrateConfig{
				APIEndpoint:    "api.ate-system.svc:443",
				ActorJWTIssuer: "http://idp.ate-system.svc",
			},
			wantErr: "must be https://",
		},
		{
			name: "infer from api.<ns>.svc:443",
			sc: &config.V1SubstrateConfig{
				APIEndpoint: "api.ate-system.svc:443",
			},
			want: "https://idp.ate-system.svc",
		},
		{
			name: "infer from api.<ns>.svc.cluster.local:443",
			sc: &config.V1SubstrateConfig{
				APIEndpoint: "api.custom-ate.svc.cluster.local:443",
			},
			want: "https://idp.custom-ate.svc",
		},
		{
			name: "infer from dns:///api.<ns>.svc:443",
			sc: &config.V1SubstrateConfig{
				APIEndpoint: "dns:///api.ate-system.svc:443",
			},
			want: "https://idp.ate-system.svc",
		},
		{
			name: "infer from trailing dot and mixed case",
			sc: &config.V1SubstrateConfig{
				APIEndpoint: "API.ATE-SYSTEM.SVC.CLUSTER.LOCAL.:443",
			},
			want: "https://idp.ate-system.svc",
		},
		{
			name: "cannot infer from non-svc host",
			sc: &config.V1SubstrateConfig{
				APIEndpoint: "api.example.com:443",
			},
			wantErr: "cannot infer actor_jwt_issuer",
		},
		{
			name: "cannot infer from non-api service name",
			sc: &config.V1SubstrateConfig{
				APIEndpoint: "ateapi.ate-system.svc:443",
			},
			wantErr: "cannot infer actor_jwt_issuer",
		},
		{
			name: "cannot infer from multi-label namespace",
			sc: &config.V1SubstrateConfig{
				APIEndpoint: "api.a.b.svc:443",
			},
			wantErr: "cannot infer actor_jwt_issuer",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ResolveActorJWTIssuer(tc.sc)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("ResolveActorJWTIssuer() err = %v, want substring %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("ResolveActorJWTIssuer() unexpected err: %v", err)
			}
			if got != tc.want {
				t.Errorf("ResolveActorJWTIssuer() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestCanonicalizeJWKS_DeterministicAndStrict(t *testing.T) {
	kA := mustECDSAKey(t, elliptic.P256())
	kB := mustECDSAKey(t, elliptic.P384())
	kRSA := mustRSAKey(t, 2048)

	// Input keys out of kid order, mixed with a skipped enc key and a skipped
	// keyless entry; CanonicalizeJWKS must sort by kid and normalize fields.
	raw1 := mustMarshalJWKS(t,
		jose.JSONWebKey{Key: &kB.PublicKey, KeyID: "kid-b"},
		jose.JSONWebKey{Key: &kA.PublicKey, KeyID: "kid-a", Use: "enc"}, // skipped
		jose.JSONWebKey{Key: &kA.PublicKey, KeyID: ""},                  // skipped
		jose.JSONWebKey{Key: &kRSA.PublicKey, KeyID: "kid-c", Algorithm: string(jose.RS256), Use: "sig"},
		jose.JSONWebKey{Key: &kA.PublicKey, KeyID: "kid-a", Use: "sig"},
	)
	raw2 := mustMarshalJWKS(t,
		jose.JSONWebKey{Key: &kA.PublicKey, KeyID: "kid-a", Algorithm: string(jose.ES256)},
		jose.JSONWebKey{Key: &kRSA.PublicKey, KeyID: "kid-c", Algorithm: string(jose.RS256)},
		jose.JSONWebKey{Key: &kB.PublicKey, KeyID: "kid-b", Algorithm: string(jose.ES384), Use: "sig"},
	)

	c1, kids1, err := CanonicalizeJWKS(raw1)
	if err != nil {
		t.Fatalf("CanonicalizeJWKS(raw1) err: %v", err)
	}
	c2, kids2, err := CanonicalizeJWKS(raw2)
	if err != nil {
		t.Fatalf("CanonicalizeJWKS(raw2) err: %v", err)
	}
	if !bytes.Equal(c1, c2) {
		t.Errorf("canonical JWKS differs across key orderings:\nc1=%s\nc2=%s", c1, c2)
	}
	for _, kid := range []string{"kid-a", "kid-b", "kid-c"} {
		if !kids1[kid] || !kids2[kid] {
			t.Errorf("missing expected kid %q in returned map", kid)
		}
		if !JWKSContainsKeyID(c1, kid) {
			t.Errorf("JWKSContainsKeyID(%q) = false, want true", kid)
		}
	}
	if JWKSContainsKeyID(c1, "unknown") || JWKSContainsKeyID(c1, "") {
		t.Errorf("JWKSContainsKeyID unexpectedly returned true")
	}

	var parsed jose.JSONWebKeySet
	if err := json.Unmarshal(c1, &parsed); err != nil {
		t.Fatalf("unmarshal canonical JWKS: %v", err)
	}
	if len(parsed.Keys) != 3 {
		t.Fatalf("got %d keys, want 3", len(parsed.Keys))
	}
	if parsed.Keys[0].KeyID != "kid-a" || parsed.Keys[1].KeyID != "kid-b" || parsed.Keys[2].KeyID != "kid-c" {
		t.Errorf("keys not sorted by kid: %q, %q, %q", parsed.Keys[0].KeyID, parsed.Keys[1].KeyID, parsed.Keys[2].KeyID)
	}
}

func TestCanonicalizeJWKS_RejectsUnsafeInputs(t *testing.T) {
	ecKey := mustECDSAKey(t, elliptic.P256())
	weakRSA := mustRSAKey(t, 1024)

	cases := []struct {
		name    string
		raw     []byte
		wantErr string
	}{
		{
			name: "canonical JWKS exceeding 32 KiB EnvVar.value cap rejected",
			raw: func() []byte {
				var keys []jose.JSONWebKey
				for i := 0; i < 200; i++ {
					keys = append(keys, jose.JSONWebKey{
						Key:   &ecKey.PublicKey,
						KeyID: fmt.Sprintf("kid-overflow-%03d", i),
						Use:   "sig",
					})
				}
				return mustMarshalJWKS(t, keys...)
			}(),
			wantErr: "exceeds",
		},
		{
			name:    "invalid json",
			raw:     []byte(`not json`),
			wantErr: "decode JWKS",
		},
		{
			name:    "empty key set",
			raw:     []byte(`{"keys":[]}`),
			wantErr: "no keys",
		},
		{
			name:    "private EC key rejected",
			raw:     mustMarshalJWKS(t, jose.JSONWebKey{Key: ecKey, KeyID: "priv-1", Use: "sig"}),
			wantErr: "not a public key",
		},
		{
			name:    "symmetric oct key rejected",
			raw:     mustMarshalJWKS(t, jose.JSONWebKey{Key: []byte("super-secret-hmac-key"), KeyID: "oct-1", Algorithm: string(jose.HS256)}),
			wantErr: "not a public key",
		},
		{
			name: "duplicate kid rejected",
			raw: mustMarshalJWKS(t,
				jose.JSONWebKey{Key: &ecKey.PublicKey, KeyID: "dup"},
				jose.JSONWebKey{Key: &ecKey.PublicKey, KeyID: "dup"},
			),
			wantErr: "duplicate key ID",
		},
		{
			name:    "weak 1024-bit RSA key unusable",
			raw:     mustMarshalJWKS(t, jose.JSONWebKey{Key: &weakRSA.PublicKey, KeyID: "weak-rsa", Algorithm: string(jose.RS256)}),
			wantErr: "no usable asymmetric public signing keys",
		},
		{
			name:    "mismatched curve and alg unusable",
			raw:     mustMarshalJWKS(t, jose.JSONWebKey{Key: &ecKey.PublicKey, KeyID: "bad-alg", Algorithm: string(jose.ES384)}),
			wantErr: "no usable asymmetric public signing keys",
		},
		{
			name:    "only enc keys unusable",
			raw:     mustMarshalJWKS(t, jose.JSONWebKey{Key: &ecKey.PublicKey, KeyID: "enc-only", Use: "enc"}),
			wantErr: "no usable asymmetric public signing keys",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := CanonicalizeJWKS(tc.raw); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("CanonicalizeJWKS() err = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}

func TestActorJWKSClient_DiscoveryCachingRotationAndStaleFallback(t *testing.T) {
	k1 := mustECDSAKey(t, elliptic.P256())
	k2 := mustECDSAKey(t, elliptic.P256())

	var (
		mu         sync.Mutex
		activeJWKS = mustMarshalJWKS(t, jose.JSONWebKey{Key: &k1.PublicKey, KeyID: "key-1", Use: "sig"})
		failMode   bool
		totalHits  atomic.Int32
		discHits   atomic.Int32
		jwksHits   atomic.Int32
	)

	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		totalHits.Add(1)
		mu.Lock()
		fail := failMode
		body := activeJWKS
		mu.Unlock()
		if fail {
			http.Error(w, "upstream down", http.StatusServiceUnavailable)
			return
		}
		switch r.URL.Path {
		case oidcDiscoveryPath:
			discHits.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]string{
				"issuer":   srv.URL,
				"jwks_uri": srv.URL + "/jwks.json",
			})
		case "/jwks.json":
			jwksHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(body)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client, err := NewActorJWKSClientWithHTTPClient(srv.URL, srv.Client())
	if err != nil {
		t.Fatalf("NewActorJWKSClientWithHTTPClient: %v", err)
	}
	var clockMu sync.Mutex
	curTime := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	client.now = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curTime
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		curTime = curTime.Add(d)
		clockMu.Unlock()
	}

	ctx := context.Background()

	// 1. Cold fetch succeeds and caches for jwksCacheTTL.
	iss, jwks1, err := client.JWKS(ctx)
	if err != nil {
		t.Fatalf("first JWKS() err: %v", err)
	}
	if iss != srv.URL {
		t.Errorf("issuer = %q, want %q", iss, srv.URL)
	}
	if !JWKSContainsKeyID(jwks1, "key-1") {
		t.Fatalf("expected key-1 in JWKS: %s", jwks1)
	}
	if discHits.Load() != 1 || jwksHits.Load() != 1 {
		t.Fatalf("hits = (%d, %d), want (1, 1)", discHits.Load(), jwksHits.Load())
	}

	// 2. Second call within TTL hits cache (no extra network call).
	advance(1 * time.Minute)
	_, jwksCached, err := client.JWKS(ctx)
	if err != nil {
		t.Fatalf("cached JWKS() err: %v", err)
	}
	if !bytes.Equal(jwks1, jwksCached) {
		t.Errorf("cached JWKS mutated")
	}
	if discHits.Load() != 1 {
		t.Errorf("expected cached hit, got discHits=%d", discHits.Load())
	}

	// 3. Key rotation: forced Refresh fetches key-2 immediately.
	mu.Lock()
	activeJWKS = mustMarshalJWKS(t,
		jose.JSONWebKey{Key: &k1.PublicKey, KeyID: "key-1", Use: "sig"},
		jose.JSONWebKey{Key: &k2.PublicKey, KeyID: "key-2", Use: "sig"},
	)
	mu.Unlock()

	_, jwksRotated, err := client.Refresh(ctx)
	if err != nil {
		t.Fatalf("Refresh() err: %v", err)
	}
	if !JWKSContainsKeyID(jwksRotated, "key-2") {
		t.Fatalf("expected key-2 after Refresh, got %s", jwksRotated)
	}
	if discHits.Load() != 2 {
		t.Errorf("discHits = %d, want 2", discHits.Load())
	}

	// 4. Immediate second Refresh is rate-limited by jwksForcedRefreshMinInterval.
	advance(5 * time.Second)
	_, _, err = client.Refresh(ctx)
	if err != nil {
		t.Fatalf("rate-limited Refresh() err: %v", err)
	}
	if discHits.Load() != 2 {
		t.Errorf("expected rate-limited Refresh not to hit network, discHits=%d", discHits.Load())
	}

	// 5. After TTL expires while issuer is down, JWKS serves stale cache up to
	// jwksMaxStale, whereas forced Refresh MUST return the fetch error rather
	// than silently succeeding with stale keys.
	mu.Lock()
	failMode = true
	mu.Unlock()
	advance(jwksCacheTTL + time.Minute)
	_, jwksStale, err := client.JWKS(ctx)
	if err != nil {
		t.Fatalf("stale fallback JWKS() unexpected err: %v", err)
	}
	if !JWKSContainsKeyID(jwksStale, "key-2") {
		t.Errorf("expected stale fallback to return cached key-2")
	}
	advance(jwksForcedRefreshMinInterval + time.Second)
	hitsBeforeFailedRefresh := totalHits.Load()
	if _, _, err := client.Refresh(ctx); err == nil {
		t.Fatalf("Refresh() during issuer outage returned nil error (silently served stale), want error")
	}
	if totalHits.Load() != hitsBeforeFailedRefresh+1 {
		t.Fatalf("expected failed Refresh to attempt one fetch, got totalHits=%d want %d", totalHits.Load(), hitsBeforeFailedRefresh+1)
	}
	// A second consecutive Refresh within jwksForcedRefreshMinInterval MUST also
	// fail closed (rate-limited without hammering upstream or returning stale keys).
	advance(5 * time.Second)
	if _, _, err := client.Refresh(ctx); err == nil {
		t.Fatalf("second Refresh() within rate-limit window after outage returned nil error (silently served stale), want error")
	}
	if totalHits.Load() != hitsBeforeFailedRefresh+1 {
		t.Fatalf("expected rate-limited failed Refresh not to hit network, totalHits=%d want %d", totalHits.Load(), hitsBeforeFailedRefresh+1)
	}
	// Non-forced JWKS still serves stale cache within jwksMaxStale after failed Refresh.
	_, jwksStillStale, err := client.JWKS(ctx)
	if err != nil || !JWKSContainsKeyID(jwksStillStale, "key-2") {
		t.Fatalf("JWKS() after failed Refresh = (%s, %v), want cached key-2", jwksStillStale, err)
	}

	// 6. Beyond jwksMaxStale while issuer stays down, both JWKS and consecutive
	// Refresh calls fail closed (never serving expired keys).
	advance(jwksMaxStale + time.Minute)
	if _, _, err := client.JWKS(ctx); err == nil {
		t.Fatalf("JWKS() past jwksMaxStale succeeded while issuer is down, want error")
	}
	if _, _, err := client.Refresh(ctx); err == nil {
		t.Fatalf("Refresh() #1 past jwksMaxStale succeeded while issuer is down, want error")
	}
	advance(5 * time.Second)
	if _, _, err := client.Refresh(ctx); err == nil {
		t.Fatalf("Refresh() #2 within rate-limit window past jwksMaxStale returned expired cached keys, want error")
	}

	// 7. Once the issuer recovers and the forced-refresh interval passes, Refresh
	// succeeds again and clears the cached refresh error.
	mu.Lock()
	failMode = false
	mu.Unlock()
	advance(jwksForcedRefreshMinInterval + time.Second)
	if _, jwksRecovered, err := client.Refresh(ctx); err != nil || !JWKSContainsKeyID(jwksRecovered, "key-2") {
		t.Fatalf("Refresh() after recovery = (%s, %v), want key-2", jwksRecovered, err)
	}
}

func TestActorJWKSClient_DiscoveryValidationErrors(t *testing.T) {
	k := mustECDSAKey(t, elliptic.P256())
	validJWKS := mustMarshalJWKS(t, jose.JSONWebKey{Key: &k.PublicKey, KeyID: "k1"})

	t.Run("issuer mismatch rejected", func(t *testing.T) {
		var srv *httptest.Server
		srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]string{
				"issuer":   "https://evil.example.com",
				"jwks_uri": srv.URL + "/jwks.json",
			})
		}))
		defer srv.Close()

		c, err := NewActorJWKSClientWithHTTPClient(srv.URL, srv.Client())
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := c.JWKS(context.Background()); err == nil || !strings.Contains(err.Error(), "does not match expected") {
			t.Fatalf("err = %v, want issuer mismatch", err)
		}
	})

	t.Run("non-https jwks_uri rejected", func(t *testing.T) {
		var srv *httptest.Server
		srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]string{
				"issuer":   srv.URL,
				"jwks_uri": "http://127.0.0.1/jwks.json",
			})
		}))
		defer srv.Close()

		c, err := NewActorJWKSClientWithHTTPClient(srv.URL, srv.Client())
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := c.JWKS(context.Background()); err == nil || !strings.Contains(err.Error(), "invalid jwks_uri") {
			t.Fatalf("err = %v, want invalid jwks_uri", err)
		}
	})

	t.Run("in-cluster requireSameJWKSHost rejects cross-host jwks_uri", func(t *testing.T) {
		var srv *httptest.Server
		srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]string{
				"issuer":   srv.URL,
				"jwks_uri": "https://other-host.example.com/jwks.json",
			})
		}))
		defer srv.Close()

		c, err := NewActorJWKSClientWithHTTPClient(srv.URL, srv.Client())
		if err != nil {
			t.Fatal(err)
		}
		c.requireSameJWKSHost = true
		if _, _, err := c.JWKS(context.Background()); err == nil || !strings.Contains(err.Error(), "does not match in-cluster issuer") {
			t.Fatalf("err = %v, want cross-host rejection", err)
		}
	})

	t.Run("in-cluster requireSameJWKSHost rejects port mismatch", func(t *testing.T) {
		var srv *httptest.Server
		srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]string{
				"issuer":   srv.URL,
				"jwks_uri": "https://127.0.0.1:9999/jwks.json",
			})
		}))
		defer srv.Close()

		c, err := NewActorJWKSClientWithHTTPClient(srv.URL, srv.Client())
		if err != nil {
			t.Fatal(err)
		}
		c.requireSameJWKSHost = true
		if _, _, err := c.JWKS(context.Background()); err == nil || !strings.Contains(err.Error(), "does not match in-cluster issuer") {
			t.Fatalf("err = %v, want port mismatch rejection", err)
		}
	})

	t.Run("fragment in jwks_uri rejected", func(t *testing.T) {
		var srv *httptest.Server
		srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]string{
				"issuer":   srv.URL,
				"jwks_uri": srv.URL + "/jwks.json#frag",
			})
		}))
		defer srv.Close()

		c, err := NewActorJWKSClientWithHTTPClient(srv.URL, srv.Client())
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := c.JWKS(context.Background()); err == nil || !strings.Contains(err.Error(), "invalid jwks_uri") {
			t.Fatalf("err = %v, want invalid jwks_uri", err)
		}
	})

	t.Run("external issuer cross-origin SSRF jwks_uri rejected", func(t *testing.T) {
		for _, evilURI := range []string{
			"https://api.ate-system.svc/jwks.json",
			"https://169.254.169.254/jwks.json",
			"https://kubernetes.default.svc.cluster.local/jwks.json",
			"https://*.example.com/jwks.json",
		} {
			var srv *httptest.Server
			srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewEncoder(w).Encode(map[string]string{
					"issuer":   srv.URL,
					"jwks_uri": evilURI,
				})
			}))
			c, err := NewActorJWKSClientWithHTTPClient(srv.URL, srv.Client())
			if err != nil {
				srv.Close()
				t.Fatal(err)
			}
			_, _, err = c.JWKS(context.Background())
			srv.Close()
			if err == nil || !strings.Contains(err.Error(), "cross-origin jwks_uri host") {
				t.Fatalf("jwks_uri %q: err = %v, want cross-origin SSRF rejection", evilURI, err)
			}
		}
	})

	t.Run("jwks_uri with invalid port rejected", func(t *testing.T) {
		for _, badURI := range []string{
			"https://127.0.0.1:/jwks.json",
			"https://127.0.0.1:0/jwks.json",
			"https://127.0.0.1:99999/jwks.json",
		} {
			var srv *httptest.Server
			srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewEncoder(w).Encode(map[string]string{
					"issuer":   srv.URL,
					"jwks_uri": badURI,
				})
			}))
			c, err := NewActorJWKSClientWithHTTPClient(srv.URL, srv.Client())
			if err != nil {
				srv.Close()
				t.Fatal(err)
			}
			_, _, err = c.JWKS(context.Background())
			srv.Close()
			if err == nil || !strings.Contains(err.Error(), "invalid jwks_uri") {
				t.Fatalf("jwks_uri %q: err = %v, want invalid jwks_uri", badURI, err)
			}
		}
	})

	t.Run("NewActorJWKSClientWithHTTPClient enforces same-host for .svc issuers", func(t *testing.T) {
		c, err := NewActorJWKSClientWithHTTPClient("https://idp.ate-system.svc", http.DefaultClient)
		if err != nil {
			t.Fatal(err)
		}
		if !c.requireSameJWKSHost {
			t.Fatalf("requireSameJWKSHost = false for .svc issuer, want true")
		}
	})

	t.Run("redirect refused when client rejects redirects", func(t *testing.T) {
		var srv *httptest.Server
		srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == oidcDiscoveryPath {
				http.Redirect(w, r, srv.URL+"/other", http.StatusFound)
				return
			}
			_, _ = w.Write(validJWKS)
		}))
		defer srv.Close()

		httpClient := srv.Client()
		httpClient.CheckRedirect = func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}
		c, err := NewActorJWKSClientWithHTTPClient(srv.URL, httpClient)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := c.JWKS(context.Background()); err == nil || !strings.Contains(err.Error(), "HTTP status 302") {
			t.Fatalf("err = %v, want redirect 302 rejection", err)
		}
	})
}

func TestExtractJWTHeaderKeyID(t *testing.T) {
	k := mustECDSAKey(t, elliptic.P256())
	signer, err := jose.NewSigner(
		jose.SigningKey{Algorithm: jose.ES256, Key: k},
		(&jose.SignerOptions{}).WithHeader("kid", "kid-rotate-99"),
	)
	if err != nil {
		t.Fatal(err)
	}
	obj, err := signer.Sign([]byte(`{"sub":"actor/a/b"}`))
	if err != nil {
		t.Fatal(err)
	}
	tok, err := obj.CompactSerialize()
	if err != nil {
		t.Fatal(err)
	}
	if got := ExtractJWTHeaderKeyID(tok); got != "kid-rotate-99" {
		t.Errorf("ExtractJWTHeaderKeyID() = %q, want %q", got, "kid-rotate-99")
	}
	if got := ExtractJWTHeaderKeyID("not-a-jwt"); got != "" {
		t.Errorf("ExtractJWTHeaderKeyID(invalid) = %q, want empty", got)
	}
}

func TestStaticActorJWKSProvider(t *testing.T) {
	k := mustECDSAKey(t, elliptic.P256())
	raw := mustMarshalJWKS(t, jose.JSONWebKey{Key: &k.PublicKey, KeyID: "static-1"})
	p, err := NewStaticActorJWKSProvider("https://idp.ate-system.svc", raw)
	if err != nil {
		t.Fatalf("NewStaticActorJWKSProvider: %v", err)
	}
	iss, got, err := p.JWKS(context.Background())
	if err != nil {
		t.Fatalf("JWKS: %v", err)
	}
	if iss != "https://idp.ate-system.svc" || !JWKSContainsKeyID(got, "static-1") {
		t.Fatalf("unexpected static JWKS result: iss=%q jwks=%s", iss, got)
	}
	// Mutating the returned slice must not corrupt provider state.
	got[0] = 'X'
	_, got2, err := p.Refresh(context.Background())
	if err != nil || got2[0] == 'X' {
		t.Fatalf("provider state mutated or Refresh failed: err=%v jwks=%s", err, got2)
	}
}

func TestCanonicalizeJWKS_SkipsUnsupportedPublicKeysAndNonVerifyKeyOps(t *testing.T) {
	k := mustECDSAKey(t, elliptic.P256())
	validEntry, err := json.Marshal(jose.JSONWebKey{Key: &k.PublicKey, KeyID: "ec-valid", Algorithm: string(jose.ES256), Use: "sig"})
	if err != nil {
		t.Fatal(err)
	}

	// Mix valid ES256 key with RFC 7517 §5 unsupported public key types/curves
	// and non-verify key_ops entries.
	raw := []byte(`{"keys":[` +
		`{"kty":"OKP","crv":"X25519","kid":"x25519-enc","x":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"},` +
		`{"kty":"ML-DSA","kid":"future-pqc","pub":"AAAA"},` +
		`{"kty":"EC","crv":"secp256k1","kid":"unsupported-curve","x":"AAAA","y":"BBBB"},` +
		`{"kty":"EC","crv":"P-256","kid":"keyops-enc","key_ops":["encrypt"],"x":"AAAA","y":"BBBB"},` +
		`{"kty":"EC","crv":"P-256","kid":"keyops-empty","key_ops":[],"x":"AAAA","y":"BBBB"},` +
		string(validEntry) +
		`]}`)

	canon, kids, err := CanonicalizeJWKS(raw)
	if err != nil {
		t.Fatalf("CanonicalizeJWKS() err = %v, want unsupported public keys skipped", err)
	}
	if len(kids) != 1 || !kids["ec-valid"] || !JWKSContainsKeyID(canon, "ec-valid") {
		t.Fatalf("unexpected canonical JWKS: kids=%v jwks=%s", kids, canon)
	}

	// Private OKP key ("d" present) must still fail closed even though OKP is unsupported.
	privOKP := []byte(`{"keys":[{"kty":"OKP","crv":"X25519","kid":"priv-okp","x":"AAAA","d":"BBBB"},` + string(validEntry) + `]}`)
	if _, _, err := CanonicalizeJWKS(privOKP); err == nil || !strings.Contains(err.Error(), "not a public key") {
		t.Fatalf("CanonicalizeJWKS(private OKP) err = %v, want not a public key", err)
	}
}

func TestActorJWKSClient_SingleflightCoalescingAndCancelIsolation(t *testing.T) {
	k := mustECDSAKey(t, elliptic.P256())
	validJWKS := mustMarshalJWKS(t, jose.JSONWebKey{Key: &k.PublicKey, KeyID: "sf-key"})

	release := make(chan struct{})
	started := make(chan struct{}, 1)
	var discHits atomic.Int32

	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case oidcDiscoveryPath:
			discHits.Add(1)
			select {
			case started <- struct{}{}:
			default:
			}
			<-release
			_ = json.NewEncoder(w).Encode(map[string]string{
				"issuer":   srv.URL,
				"jwks_uri": srv.URL + "/jwks.json",
			})
		case "/jwks.json":
			_, _ = w.Write(validJWKS)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c, err := NewActorJWKSClientWithHTTPClient(srv.URL, srv.Client())
	if err != nil {
		t.Fatal(err)
	}

	// Caller 1 starts the fetch, then cancels its own context while in-flight.
	ctx1, cancel1 := context.WithCancel(context.Background())
	errCh1 := make(chan error, 1)
	go func() {
		_, _, err := c.JWKS(ctx1)
		errCh1 <- err
	}()
	<-started

	// Launch 5 concurrent waiters joining the same singleflight.
	const waiters = 5
	var wg sync.WaitGroup
	errs := make(chan error, waiters)
	for range waiters {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, jwks, err := c.JWKS(context.Background())
			if err != nil {
				errs <- err
				return
			}
			if !JWKSContainsKeyID(jwks, "sf-key") {
				errs <- context.DeadlineExceeded
			}
		}()
	}

	// Cancel caller 1 before releasing the upstream server; the shared fetch
	// must NOT be cancelled for the remaining waiters.
	cancel1()
	if err := <-errCh1; err == nil {
		t.Errorf("cancelled caller 1 got nil error, want context.Canceled")
	}

	close(release)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("concurrent waiter failed after caller 1 cancelled: %v", err)
	}
	if got := discHits.Load(); got != 1 {
		t.Errorf("discovery hits = %d, want 1 (singleflight coalescing)", got)
	}
}
