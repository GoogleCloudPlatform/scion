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

//go:build !no_sqlite

package hub

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// ---------------------------------------------------------------------------
// The external-bearer rate limiter's stale entries are cleaned up by the
// background goroutine started in server.go's Start (StartBackgroundServices),
// alongside geExchangeRateLimiter's; when full it evicts only refilled/stale
// entries and routes remaining new callers through a bounded overflow bucket.
// ---------------------------------------------------------------------------

func newTestBearerRequest(remoteAddr string) *http.Request {
	req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", nil)
	req.RemoteAddr = remoteAddr
	return req
}

// TestExternalBearerRateLimiter_CleanupAdmitsNewIPAfterMaxAge proves that
// a full limiter admits a new IP without growing past maxEntries, and that
// Cleanup evicts aged-out entries once past maxAge.
func TestExternalBearerRateLimiter_CleanupAdmitsNewIPAfterMaxAge(t *testing.T) {
	limiter := newExternalBearerRateLimiter(nil)
	limiter.buckets.maxEntries = 2 // small, so filling it is cheap
	now := time.Now()
	limiter.buckets.nowFunc = func() time.Time { return now }

	if allowed, _ := limiter.Allow(newTestBearerRequest("198.51.100.1:1")); !allowed {
		t.Fatal("first IP should be allowed")
	}
	if allowed, _ := limiter.Allow(newTestBearerRequest("198.51.100.2:1")); !allowed {
		t.Fatal("second IP should be allowed")
	}
	// The limiter is now full (maxEntries=2): a third, never-seen IP is
	// admitted via the shared overflow bucket without growing past maxEntries.
	if allowed, _ := limiter.Allow(newTestBearerRequest("198.51.100.3:1")); !allowed {
		t.Fatal("third IP should be admitted via overflow when limiter is at capacity")
	}
	if got := limiter.buckets.Len(); got != 2 {
		t.Fatalf("bucket count = %d, want 2 (bounded at maxEntries)", got)
	}

	// Advance past maxAge and run Cleanup directly — this is exactly what
	// the background goroutine started by StartCleanup does periodically.
	limiter.buckets.Cleanup(now.Add(limiter.buckets.maxAge + time.Second))

	if got := limiter.buckets.Len(); got != 0 {
		t.Errorf("bucket count after Cleanup = %d, want 0", got)
	}
	if allowed, _ := limiter.Allow(newTestBearerRequest("198.51.100.4:1")); !allowed {
		t.Error("a new IP should be admitted after Cleanup")
	}
}

// TestServer_ExternalBearerRateLimiter_CleanupRunsInBackground proves
// StartBackgroundServices
// (called from Server.Start) actually invokes externalBearerRateLimiter.StartCleanup,
// not just that the field is non-nil. It shrinks the limiter's cleanup
// interval and maxAge so the background goroutine's eviction is
// observable within the test's lifetime, instead of waiting on the
// production 5-minute interval.
func TestServer_ExternalBearerRateLimiter_CleanupRunsInBackground(t *testing.T) {
	s, err := newTestStore(t, ":memory:")
	if err != nil {
		t.Fatalf("failed to create test store: %v", err)
	}

	cfg := DefaultServerConfig()
	srv, err := newTestHubServer(t, cfg, s)
	if err != nil {
		t.Fatalf("New() failed: %v", err)
	}

	if srv.externalBearerRateLimiter == nil {
		t.Fatal("expected srv.externalBearerRateLimiter to be set")
	}
	srv.externalBearerRateLimiter.buckets.cleanupInterval = 5 * time.Millisecond
	srv.externalBearerRateLimiter.buckets.maxEntries = 1
	srv.externalBearerRateLimiter.buckets.maxAge = 10 * time.Millisecond

	if allowed, _ := srv.externalBearerRateLimiter.Allow(newTestBearerRequest("198.51.100.9:1")); !allowed {
		t.Fatal("first IP should be allowed")
	}
	if got := srv.externalBearerRateLimiter.buckets.Len(); got != 1 {
		t.Fatalf("bucket count = %d, want 1", got)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv.StartBackgroundServices(ctx) // this must start externalBearerRateLimiter.StartCleanup

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if srv.externalBearerRateLimiter.buckets.Len() == 0 {
			return // success: the background cleanup ran and evicted the aged-out entry
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("stale bucket was not evicted after 2s of waiting for background cleanup; " +
		"StartBackgroundServices does not appear to run externalBearerRateLimiter.StartCleanup")
}

// ---------------------------------------------------------------------------
// Pin the limiter defaults (5 rps / burst 20): the access-token rate-limit
// tests (auth_external_bearer_access_token_test.go) override burst to small
// test values, so without this a change to the production constants (e.g.
// 500 rps / burst 200) would survive the suite.
// ---------------------------------------------------------------------------

func TestExternalBearerRateLimiter_DefaultsPinned(t *testing.T) {
	limiter := newExternalBearerRateLimiter(nil)
	if limiter.buckets.rate != externalBearerRatePerSecond {
		t.Errorf("rate = %v, want %v (5 rps)", limiter.buckets.rate, externalBearerRatePerSecond)
	}
	if limiter.buckets.burst != externalBearerBurst {
		t.Errorf("burst = %v, want %v (burst 20)", limiter.buckets.burst, externalBearerBurst)
	}
	if limiter.buckets.rate != 5.0 {
		t.Errorf("rate = %v, want the literal default value 5.0", limiter.buckets.rate)
	}
	if limiter.buckets.burst != 20 {
		t.Errorf("burst = %v, want the literal default value 20", limiter.buckets.burst)
	}
}

// TestExternalBearerRateLimiter_DefaultBurstExhaustion exercises the
// unmodified production defaults end to end (unlike the access-token
// rate-limit tests in auth_external_bearer_access_token_test.go, which
// shrink burst for speed): 20 requests from one IP succeed, the 21st is
// refused. This fails if the burst constant is ever widened (e.g. to 200)
// without a corresponding, deliberate test change.
func TestExternalBearerRateLimiter_DefaultBurstExhaustion(t *testing.T) {
	limiter := newExternalBearerRateLimiter(nil)

	for i := 0; i < externalBearerBurst; i++ {
		if allowed, _ := limiter.Allow(newTestBearerRequest("198.51.100.42:1")); !allowed {
			t.Fatalf("request %d (of %d burst) should be allowed", i+1, externalBearerBurst)
		}
	}
	if allowed, _ := limiter.Allow(newTestBearerRequest("198.51.100.42:1")); allowed {
		t.Errorf("request %d should be refused: the default burst (%d) is exhausted", externalBearerBurst+1, externalBearerBurst)
	}
}

// ---------------------------------------------------------------------------
// The limiter's X-Forwarded-For spoof resistance depends on its own wiring:
// it reuses trustedClientIP, and server.go passes the same
// cfg.TrustedProxies the middleware itself uses. If the constructor were
// changed to trust every proxy
// (parseTrustedProxies([]string{"0.0.0.0/0", "::/0"})), any untrusted peer
// could rotate X-Forwarded-For to get a fresh bucket per request and bypass
// the rate limit entirely, reviving the "make the Hub call Google for every
// random string" amplification the limiter exists to stop.
// ---------------------------------------------------------------------------

func TestExternalBearerRateLimiter_HonoursXForwardedForOnlyFromTrustedProxy(t *testing.T) {
	limiter := newExternalBearerRateLimiter([]string{"10.0.0.0/8"})

	// From an UNTRUSTED peer, X-Forwarded-For must be ignored — every
	// request is keyed by the peer address itself, so a rotating XFF header
	// cannot manufacture a fresh bucket per request.
	for i := 0; i < externalBearerBurst; i++ {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", nil)
		req.RemoteAddr = "203.0.113.5:1"
		req.Header.Set("X-Forwarded-For", fmt.Sprintf("198.51.100.%d", i))
		if allowed, _ := limiter.Allow(req); !allowed {
			t.Fatalf("request %d (of %d burst) from the untrusted peer should be allowed", i+1, externalBearerBurst)
		}
	}
	beyondBurst := httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", nil)
	beyondBurst.RemoteAddr = "203.0.113.5:1"
	beyondBurst.Header.Set("X-Forwarded-For", "198.51.100.250")
	if allowed, _ := limiter.Allow(beyondBurst); allowed {
		t.Error("a request beyond the burst from the untrusted peer must be refused, even with a fresh X-Forwarded-For each time (spoof resistance)")
	}

	// From a TRUSTED peer, X-Forwarded-For IS honoured, and the bucket is
	// keyed by the XFF client, not the shared trusted peer address: two
	// distinct XFF clients behind the same trusted proxy each get their own
	// full burst.
	for _, client := range []string{"198.51.100.10", "198.51.100.20"} {
		for i := 0; i < externalBearerBurst; i++ {
			req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", nil)
			req.RemoteAddr = "10.0.0.1:1"
			req.Header.Set("X-Forwarded-For", client)
			if allowed, _ := limiter.Allow(req); !allowed {
				t.Fatalf("client %s: request %d (of %d burst) via the trusted proxy should be allowed", client, i+1, externalBearerBurst)
			}
		}
	}
}

func TestExternalBearerRateLimiter_MultiLineXFFAndIgnoresXRealIP(t *testing.T) {
	limiter := newExternalBearerRateLimiter([]string{"10.0.0.0/8"})

	// Multiple X-Forwarded-For header lines are joined in order and read right
	// to left: varying the earlier line must not grant a fresh bucket for the
	// same rightmost untrusted hop.
	for i := 0; i < externalBearerBurst; i++ {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", nil)
		req.RemoteAddr = "10.0.0.1:1"
		req.Header.Add("X-Forwarded-For", fmt.Sprintf("198.51.100.%d", i))
		req.Header.Add("X-Forwarded-For", "203.0.113.40, 10.0.0.2")
		if allowed, _ := limiter.Allow(req); !allowed {
			t.Fatalf("request %d (of %d burst) should be allowed", i+1, externalBearerBurst)
		}
	}
	over := httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", nil)
	over.RemoteAddr = "10.0.0.1:1"
	over.Header.Add("X-Forwarded-For", "198.51.100.250")
	over.Header.Add("X-Forwarded-For", "203.0.113.40")
	if allowed, _ := limiter.Allow(over); allowed {
		t.Error("request beyond burst for the rightmost untrusted hop must be refused")
	}

	// X-Real-IP alone is ignored even from a trusted peer: requests share the
	// peer bucket.
	for i := 0; i < externalBearerBurst; i++ {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", nil)
		req.RemoteAddr = "10.0.0.9:1"
		req.Header.Set("X-Real-IP", fmt.Sprintf("198.51.100.%d", i))
		if allowed, _ := limiter.Allow(req); !allowed {
			t.Fatalf("X-Real-IP request %d (of %d burst) should be allowed", i+1, externalBearerBurst)
		}
	}
	overRealIP := httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", nil)
	overRealIP.RemoteAddr = "10.0.0.9:1"
	overRealIP.Header.Set("X-Real-IP", "198.51.100.250")
	if allowed, _ := limiter.Allow(overRealIP); allowed {
		t.Error("request beyond burst with only X-Real-IP must share the peer bucket and be refused")
	}
}
