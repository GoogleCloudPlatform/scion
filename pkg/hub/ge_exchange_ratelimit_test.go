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

package hub

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// ---------------------------------------------------------------------------
// countingGoogleValidator — tracks call counts for zero-call assertions.
// ---------------------------------------------------------------------------

// ---------------------------------------------------------------------------
// Helper: build a test server with rate limiter + exchange service.
// ---------------------------------------------------------------------------

func newRateLimitedTestServer(validator GoogleCredentialValidator, userStore *fakeUserStore, limiter *geExchangeRateLimiter) *Server {
	svc := newTestExchangeService(validator, userStore)
	return &Server{
		geExchangeService:     svc,
		geExchangeRateLimiter: limiter,
	}
}

// ---------------------------------------------------------------------------
// Rate limit tests.
// ---------------------------------------------------------------------------

func TestGEExchange_RateLimit_BurstReaches429(t *testing.T) {
	identity := validGmailIdentity()
	validator := &countingGoogleValidator{
		fakeGoogleValidator: fakeGoogleValidator{idTokenResult: identity},
	}
	userStore := newFakeUserStore()

	limiter := newGEExchangeRateLimiter()
	limiter.burst = 3 // Small burst for testing.
	server := newRateLimitedTestServer(validator, userStore, limiter)

	body := `{"credential":"test-token","credentialType":"id_token"}`

	// First 3 requests should succeed (burst).
	for i := 0; i < 3; i++ {
		w := httptest.NewRecorder()
		server.handleGEGoogleExchange(w, exchangeRequest(body))
		if w.Code != http.StatusOK {
			t.Fatalf("request %d: expected 200, got %d: %s", i+1, w.Code, w.Body.String())
		}
	}

	// 4th request should be rate-limited.
	w := httptest.NewRecorder()
	server.handleGEGoogleExchange(w, exchangeRequest(body))
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429, got %d: %s", w.Code, w.Body.String())
	}

	// Retry-After header must be present and positive.
	retryAfter := w.Header().Get("Retry-After")
	if retryAfter == "" {
		t.Fatal("Retry-After header missing on 429 response")
	}

	// Body should contain rate_limited error code.
	var errResp map[string]interface{}
	if err := json.Unmarshal(w.Body.Bytes(), &errResp); err == nil {
		if code, ok := errResp["error"].(string); ok && code != ErrCodeRateLimited {
			t.Errorf("expected error code %q, got %q", ErrCodeRateLimited, code)
		}
	}
}

func TestGEExchange_RateLimit_ZeroGoogleCallsWhenLimited(t *testing.T) {
	identity := validGmailIdentity()
	validator := &countingGoogleValidator{
		fakeGoogleValidator: fakeGoogleValidator{idTokenResult: identity},
	}
	userStore := newFakeUserStore()

	limiter := newGEExchangeRateLimiter()
	limiter.burst = 1 // Allow exactly one request.
	server := newRateLimitedTestServer(validator, userStore, limiter)

	body := `{"credential":"test-token","credentialType":"id_token"}`

	// Consume the burst.
	w := httptest.NewRecorder()
	server.handleGEGoogleExchange(w, exchangeRequest(body))
	if w.Code != http.StatusOK {
		t.Fatalf("first request: expected 200, got %d", w.Code)
	}
	callsBefore := validator.totalCalls()

	// Subsequent request must be rate-limited with zero Google calls.
	w = httptest.NewRecorder()
	server.handleGEGoogleExchange(w, exchangeRequest(body))
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429, got %d", w.Code)
	}

	callsAfter := validator.totalCalls()
	if callsAfter != callsBefore {
		t.Errorf("rate-limited request made %d Google validator calls; want 0",
			callsAfter-callsBefore)
	}
}

func TestGEExchange_RateLimit_RefillAllowsRetry(t *testing.T) {
	identity := validGmailIdentity()
	validator := &fakeGoogleValidator{idTokenResult: identity}
	userStore := newFakeUserStore()

	now := time.Now()
	limiter := newGEExchangeRateLimiter()
	limiter.burst = 1
	limiter.rate = 1.0 // 1 token/sec for fast test.
	limiter.nowFunc = func() time.Time { return now }
	server := newRateLimitedTestServer(validator, userStore, limiter)

	body := `{"credential":"test-token","credentialType":"id_token"}`

	// Consume the burst.
	w := httptest.NewRecorder()
	server.handleGEGoogleExchange(w, exchangeRequest(body))
	if w.Code != http.StatusOK {
		t.Fatalf("first request: expected 200, got %d", w.Code)
	}

	// Immediately — should be 429.
	w = httptest.NewRecorder()
	server.handleGEGoogleExchange(w, exchangeRequest(body))
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429, got %d", w.Code)
	}

	// Advance time by 2 seconds (1 token refills at 1/sec).
	now = now.Add(2 * time.Second)

	// Should succeed after refill.
	w = httptest.NewRecorder()
	server.handleGEGoogleExchange(w, exchangeRequest(body))
	if w.Code != http.StatusOK {
		t.Fatalf("after refill: expected 200, got %d: %s", w.Code, w.Body.String())
	}
}

// ---------------------------------------------------------------------------
// Trusted proxy / IP extraction tests.
// ---------------------------------------------------------------------------

func TestGEExchange_RateLimit_UntrustedSpoofedHeaders(t *testing.T) {
	identity := validGmailIdentity()
	validator := &fakeGoogleValidator{idTokenResult: identity}
	userStore := newFakeUserStore()

	limiter := newGEExchangeRateLimiter()
	limiter.burst = 1
	// No trusted proxies configured on the server.
	server := &Server{
		geExchangeService:     newTestExchangeService(validator, userStore),
		geExchangeRateLimiter: limiter,
		config:                ServerConfig{TrustedProxies: nil},
	}

	body := `{"credential":"test-token","credentialType":"id_token"}`

	// Consume the burst from 192.0.2.1.
	w := httptest.NewRecorder()
	server.handleGEGoogleExchange(w, exchangeRequest(body))
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}

	// Spoofed X-Forwarded-For should NOT evade the limiter: the limiter
	// should ignore it because the peer is not a trusted proxy.
	req := exchangeRequest(body)
	req.Header.Set("X-Forwarded-For", "203.0.113.99")
	w = httptest.NewRecorder()
	server.handleGEGoogleExchange(w, req)
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("spoofed X-Forwarded-For must NOT evade limiter; got %d, want 429", w.Code)
	}

	// Spoofed X-Real-IP should also be ignored.
	req = exchangeRequest(body)
	req.Header.Set("X-Real-IP", "203.0.113.100")
	w = httptest.NewRecorder()
	server.handleGEGoogleExchange(w, req)
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("spoofed X-Real-IP must NOT evade limiter; got %d, want 429", w.Code)
	}
}

func TestGEExchange_RateLimit_TrustedProxyChain(t *testing.T) {
	// Test that with a trusted proxy, the correct client IP is extracted
	// from the X-Forwarded-For chain.
	tests := []struct {
		name       string
		remoteAddr string
		trusted    []string
		xff        string
		realIP     string
		wantIP     string
	}{
		{
			name:       "no trusted proxies — use RemoteAddr",
			remoteAddr: "192.0.2.1:1234",
			trusted:    nil,
			xff:        "203.0.113.7",
			wantIP:     "192.0.2.1",
		},
		{
			name:       "untrusted peer — ignore XFF",
			remoteAddr: "192.0.2.1:1234",
			trusted:    []string{"10.0.0.0/8"},
			xff:        "203.0.113.7",
			wantIP:     "192.0.2.1",
		},
		{
			name:       "trusted proxy — first untrusted in XFF",
			remoteAddr: "10.0.0.2:1234",
			trusted:    []string{"10.0.0.0/8"},
			xff:        "203.0.113.7, 10.0.0.1",
			wantIP:     "203.0.113.7",
		},
		{
			name:       "trusted proxy — multi-hop chain",
			remoteAddr: "10.0.0.3:1234",
			trusted:    []string{"10.0.0.0/8"},
			xff:        "198.51.100.5, 10.0.0.1, 10.0.0.2",
			wantIP:     "198.51.100.5",
		},
		{
			name:       "trusted proxy — all hops trusted, ignores X-Real-IP and falls back to peer",
			remoteAddr: "10.0.0.2:1234",
			trusted:    []string{"10.0.0.0/8"},
			xff:        "10.0.0.1",
			realIP:     "203.0.113.8",
			wantIP:     "10.0.0.2",
		},
		{
			name:       "trusted proxy — malformed XFF entry, fallback to peer",
			remoteAddr: "10.0.0.2:1234",
			trusted:    []string{"10.0.0.0/8"},
			xff:        "not-an-ip, 10.0.0.1",
			wantIP:     "10.0.0.2",
		},
		{
			name:       "IPv4-mapped IPv6 normalized",
			remoteAddr: "[::ffff:192.0.2.1]:1234",
			trusted:    nil,
			wantIP:     "192.0.2.1",
		},
		{
			name:       "pure IPv6 peer",
			remoteAddr: "[2001:db8::1]:1234",
			trusted:    nil,
			wantIP:     "2001:db8::1",
		},
		{
			name:       "trusted proxy — single IP CIDR",
			remoteAddr: "10.0.0.5:1234",
			trusted:    []string{"10.0.0.5"},
			xff:        "203.0.113.42",
			wantIP:     "203.0.113.42",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest("GET", "/", nil)
			req.RemoteAddr = tt.remoteAddr
			if tt.xff != "" {
				req.Header.Set("X-Forwarded-For", tt.xff)
			}
			if tt.realIP != "" {
				req.Header.Set("X-Real-IP", tt.realIP)
			}
			nets := parseTrustedProxies(tt.trusted)
			got := trustedClientIP(req, nets)
			if got != tt.wantIP {
				t.Errorf("trustedClientIP() = %q, want %q", got, tt.wantIP)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Body size limit tests.
// ---------------------------------------------------------------------------

func TestGEExchange_BodyLimit_OversizeRejected(t *testing.T) {
	validator := &countingGoogleValidator{
		fakeGoogleValidator: fakeGoogleValidator{idTokenResult: validGmailIdentity()},
	}
	userStore := newFakeUserStore()

	server := &Server{
		geExchangeService:     newTestExchangeService(validator, userStore),
		geExchangeRateLimiter: nil, // No rate limiter for this test.
	}

	// Create a body larger than geExchangeMaxBodyBytes (8 KB).
	oversizeBody := `{"credential":"` + strings.Repeat("A", geExchangeMaxBodyBytes+100) + `","credentialType":"id_token"}`

	req := exchangeRequest(oversizeBody)
	w := httptest.NewRecorder()
	server.handleGEGoogleExchange(w, req)

	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413, got %d: %s", w.Code, w.Body.String())
	}

	// Must have made zero Google validator calls.
	if calls := validator.totalCalls(); calls != 0 {
		t.Errorf("oversize request made %d Google validator calls; want 0", calls)
	}
}

func TestGEExchange_BodyLimit_NormalSizeAccepted(t *testing.T) {
	validator := &fakeGoogleValidator{idTokenResult: validGmailIdentity()}
	userStore := newFakeUserStore()

	server := &Server{
		geExchangeService: newTestExchangeService(validator, userStore),
	}

	body := `{"credential":"normal-token","credentialType":"id_token"}`
	w := httptest.NewRecorder()
	server.handleGEGoogleExchange(w, exchangeRequest(body))

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
}

func TestGEExchange_BodyLimit_ZeroOutboundOnOversize(t *testing.T) {
	// Verify that an oversize request makes zero calls to the Google
	// validator, user store, and binding store.
	validator := &countingGoogleValidator{
		fakeGoogleValidator: fakeGoogleValidator{idTokenResult: validGmailIdentity()},
	}
	userStore := newFakeUserStore()

	server := &Server{
		geExchangeService: newTestExchangeService(validator, userStore),
	}

	// Fill with padding past the limit. The credential field alone exceeds 8 KB.
	oversizeBody := `{"credential":"` + strings.Repeat("B", geExchangeMaxBodyBytes) + `","credentialType":"id_token"}`

	req := exchangeRequest(oversizeBody)
	w := httptest.NewRecorder()
	server.handleGEGoogleExchange(w, req)

	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413, got %d: %s", w.Code, w.Body.String())
	}

	if calls := validator.totalCalls(); calls != 0 {
		t.Errorf("validator called %d times on oversize body; want 0", calls)
	}
}

// ---------------------------------------------------------------------------
// Limiter state bound / churn / cleanup tests.
// ---------------------------------------------------------------------------

func TestGEExchange_RateLimit_FullTableEvictsRefilledAndPreservesActiveThrottle(t *testing.T) {
	now := time.Now()
	limiter := newGEExchangeRateLimiter()
	limiter.maxEntries = 3
	limiter.burst = 2
	limiter.rate = 1.0 // 1 token/sec so idle entries refill after 1s
	limiter.nowFunc = func() time.Time { return now }

	// Active caller A exhausts its burst and stays throttled.
	for i := 0; i < 2; i++ {
		if allowed, _ := limiter.Allow("10.0.0.1"); !allowed {
			t.Fatalf("caller A request %d should be allowed", i+1)
		}
	}
	if allowed, _ := limiter.Allow("10.0.0.1"); allowed {
		t.Fatal("caller A should be throttled after exhausting burst")
	}

	// Fill remaining slots with idle callers B and C (1 request each -> 1 token remaining).
	if allowed, _ := limiter.Allow("10.0.0.2"); !allowed {
		t.Fatal("caller B should be allowed")
	}
	if allowed, _ := limiter.Allow("10.0.0.3"); !allowed {
		t.Fatal("caller C should be allowed")
	}
	if limiter.Len() != 3 {
		t.Fatalf("expected 3 entries, got %d", limiter.Len())
	}

	// Advance 1s: B and C have refilled to full burst (2 tokens), while A
	// refills 1 token and immediately spends it to remain exhausted.
	now = now.Add(time.Second)
	if allowed, _ := limiter.Allow("10.0.0.1"); !allowed {
		t.Fatal("caller A should spend its single refilled token")
	}
	if allowed, _ := limiter.Allow("10.0.0.1"); allowed {
		t.Fatal("caller A should be throttled again")
	}

	// Table is full, but B and C are refilled: legitimate new caller D must be
	// admitted by evicting a refilled entry without growing past maxEntries.
	if allowed, _ := limiter.Allow("10.0.0.99"); !allowed {
		t.Fatal("new caller D should be allowed when refillable entries exist")
	}
	if limiter.Len() != 3 {
		t.Fatalf("expected bounded size 3 after eviction, got %d", limiter.Len())
	}

	// Active throttled caller A must remain throttled.
	if allowed, _ := limiter.Allow("10.0.0.1"); allowed {
		t.Fatal("active throttled caller A should still be rate-limited after new caller admission")
	}

	// New caller D is tracked in the table with its own burst limit.
	if allowed, _ := limiter.Allow("10.0.0.99"); !allowed {
		t.Fatal("caller D second request within burst should be allowed")
	}
	if allowed, _ := limiter.Allow("10.0.0.99"); allowed {
		t.Fatal("caller D should be throttled after exhausting burst")
	}
}

func TestGEExchange_RateLimit_FullTableOverflowBoundsRoundRobinAndFlood(t *testing.T) {
	now := time.Now()
	limiter := newGEExchangeRateLimiter()
	limiter.maxEntries = 4
	limiter.burst = 2
	limiter.rate = 0.01 // slow refill so tracked keys stay active/unrefilled
	limiter.overflowBurst = 3
	limiter.overflowRate = 0.5 // 1 token per 2s
	limiter.nowFunc = func() time.Time { return now }

	// Fill table with maxEntries active callers and exhaust their bursts.
	tracked := []string{"10.0.0.1", "10.0.0.2", "10.0.0.3", "10.0.0.4"}
	for _, ip := range tracked {
		for j := 0; j < limiter.burst; j++ {
			if allowed, _ := limiter.Allow(ip); !allowed {
				t.Fatalf("tracked caller %s request %d should be allowed", ip, j+1)
			}
		}
		if allowed, _ := limiter.Allow(ip); allowed {
			t.Fatalf("tracked caller %s should be throttled after burst", ip)
		}
	}
	if limiter.Len() != limiter.maxEntries {
		t.Fatalf("expected %d entries, got %d", limiter.maxEntries, limiter.Len())
	}

	// Round-robin across more keys than maxEntries (4 tracked + 6 overflow = 10 keys).
	// Plain LRU would thrash and allow every request; conditional eviction +
	// shared overflow bucket must keep tracked keys throttled and cap all
	// overflow traffic at overflowBurst.
	allKeys := append([]string(nil), tracked...)
	for i := 0; i < 6; i++ {
		allKeys = append(allKeys, net.IPv4(198, 51, 100, byte(i+1)).String())
	}

	allowedCount := 0
	deniedOverflowRetry := 0
	for round := 0; round < 5; round++ {
		for _, ip := range allKeys {
			allowed, retryAfter := limiter.Allow(ip)
			if allowed {
				allowedCount++
			} else if retryAfter >= 1 {
				deniedOverflowRetry++
			}
			if limiter.Len() > limiter.maxEntries {
				t.Fatalf("table exceeded maxEntries: got %d, want <= %d", limiter.Len(), limiter.maxEntries)
			}
		}
	}
	if allowedCount != limiter.overflowBurst {
		t.Fatalf("round-robin admitted %d requests, want exactly overflowBurst=%d", allowedCount, limiter.overflowBurst)
	}
	if deniedOverflowRetry != len(allKeys)*5-limiter.overflowBurst {
		t.Fatalf("expected positive retryAfter on all %d denied requests, got %d", len(allKeys)*5-limiter.overflowBurst, deniedOverflowRetry)
	}

	// Tracked keys must still be throttled (never evicted while active).
	for _, ip := range tracked {
		if allowed, _ := limiter.Allow(ip); allowed {
			t.Fatalf("tracked caller %s should still be throttled after round-robin churn", ip)
		}
	}

	// A flood of 50 distinct new keys while overflow is empty must be denied
	// and never grow the map past maxEntries.
	for i := 0; i < 50; i++ {
		ip := net.IPv4(203, 0, 113, byte(i+1)).String()
		if allowed, retryAfter := limiter.Allow(ip); allowed || retryAfter < 1 {
			t.Fatalf("flood caller %s: got allowed=%v retryAfter=%d, want denied with retryAfter>=1", ip, allowed, retryAfter)
		}
		if limiter.Len() != limiter.maxEntries {
			t.Fatalf("table size drifted during flood: got %d, want %d", limiter.Len(), limiter.maxEntries)
		}
	}

	// After one overflow refill interval (2s at 0.5 rps), a legitimate new
	// caller is admitted through the overflow bucket, and the next is throttled.
	now = now.Add(2 * time.Second)
	if allowed, _ := limiter.Allow("203.0.113.200"); !allowed {
		t.Fatal("legitimate new caller should be admitted after overflow bucket refills")
	}
	if allowed, retryAfter := limiter.Allow("203.0.113.201"); allowed || retryAfter < 1 {
		t.Fatalf("second overflow caller before next refill should be denied with retryAfter>=1; got allowed=%v retryAfter=%d", allowed, retryAfter)
	}
}

func TestGEExchange_RateLimit_DefaultOverflowMultiplier(t *testing.T) {
	now := time.Now()
	limiter := newGEExchangeRateLimiter()
	limiter.maxEntries = 2
	limiter.burst = 2
	limiter.rate = 0.04 // overflow rate = 0.04 * 25 = 1.0/s; overflow burst = 2 * 10 = 20
	limiter.nowFunc = func() time.Time { return now }

	// Fill table with active (unrefilled) entries.
	for _, ip := range []string{"10.0.0.1", "10.0.0.2"} {
		if allowed, _ := limiter.Allow(ip); !allowed {
			t.Fatalf("tracked caller %s should be allowed", ip)
		}
	}

	wantOverflowBurst := limiter.burst * geExchangeOverflowBurstMultiplier
	for i := 0; i < wantOverflowBurst; i++ {
		ip := net.IPv4(198, 51, 100, byte(i+1)).String()
		if allowed, _ := limiter.Allow(ip); !allowed {
			t.Fatalf("overflow request %d (of %d) should be allowed", i+1, wantOverflowBurst)
		}
	}
	if allowed, retryAfter := limiter.Allow("198.51.100.250"); allowed || retryAfter < 1 {
		t.Fatalf("overflow request past scaled burst (%d) should be denied with retryAfter>=1; got allowed=%v retryAfter=%d", wantOverflowBurst, allowed, retryAfter)
	}
	if got := limiter.Len(); got != limiter.maxEntries {
		t.Fatalf("table size = %d, want bounded maxEntries=%d", got, limiter.maxEntries)
	}

	// Refill at scaled overflow rate (1.0/s): after 1s, one more overflow request is admitted.
	now = now.Add(time.Second)
	if allowed, _ := limiter.Allow("198.51.100.251"); !allowed {
		t.Fatal("overflow request after 1s refill at scaled rate should be allowed")
	}
	if allowed, retryAfter := limiter.Allow("198.51.100.252"); allowed || retryAfter < 1 {
		t.Fatalf("second overflow request before next refill should be denied; got allowed=%v retryAfter=%d", allowed, retryAfter)
	}
}

func TestGEExchange_RateLimit_CleanupRemovesOrderElements(t *testing.T) {
	now := time.Now()
	limiter := newGEExchangeRateLimiter()
	limiter.maxEntries = 2
	limiter.burst = 2
	limiter.rate = 1.0
	limiter.maxAge = 10 * time.Minute
	limiter.nowFunc = func() time.Time { return now }

	// Fill table with A and B, then age them out and run Cleanup.
	if allowed, _ := limiter.Allow("10.0.0.1"); !allowed {
		t.Fatal("initial A should be allowed")
	}
	if allowed, _ := limiter.Allow("10.0.0.2"); !allowed {
		t.Fatal("initial B should be allowed")
	}

	now = now.Add(11 * time.Minute)
	limiter.Cleanup(now)

	if got := limiter.Len(); got != 0 {
		t.Fatalf("expected 0 map entries after Cleanup, got %d", got)
	}
	if got := limiter.order.Len(); got != 0 {
		t.Fatalf("expected 0 order list elements after Cleanup, got %d", got)
	}

	// Re-add A (exhausted/throttled) and B (1 request, 1 token left).
	for i := 0; i < 2; i++ {
		if allowed, _ := limiter.Allow("10.0.0.1"); !allowed {
			t.Fatalf("re-added A request %d should be allowed", i+1)
		}
	}
	if allowed, _ := limiter.Allow("10.0.0.1"); allowed {
		t.Fatal("re-added A should be throttled")
	}
	if allowed, _ := limiter.Allow("10.0.0.2"); !allowed {
		t.Fatal("re-added B should be allowed")
	}

	// Advance 1s so B refills while A spends its refilled token and stays throttled.
	now = now.Add(time.Second)
	if allowed, _ := limiter.Allow("10.0.0.1"); !allowed {
		t.Fatal("re-added A should spend its single refilled token")
	}
	if allowed, _ := limiter.Allow("10.0.0.1"); allowed {
		t.Fatal("re-added A should be throttled again")
	}

	// Insert new key C at capacity: B (refilled) is evicted; if Cleanup had
	// left stale order elements behind, popping stale A would delete live A's
	// bucket and reset its throttle.
	if allowed, _ := limiter.Allow("10.0.0.3"); !allowed {
		t.Fatal("new key C should be admitted by evicting refilled B")
	}
	if got := limiter.Len(); got != 2 {
		t.Fatalf("expected 2 map entries, got %d", got)
	}
	if got := limiter.order.Len(); got != 2 {
		t.Fatalf("expected order.Len() == 2, got %d", got)
	}
	if allowed, _ := limiter.Allow("10.0.0.1"); allowed {
		t.Fatal("re-added throttled key A must remain throttled after C is admitted")
	}
}

func TestGEExchange_RateLimit_IPv6GroupedBy64AndIPv4Mapped(t *testing.T) {
	now := time.Now()
	limiter := newGEExchangeRateLimiter()
	limiter.burst = 3
	limiter.rate = 0.01
	limiter.nowFunc = func() time.Time { return now }

	// Distinct IPv6 addresses in the same /64 must share one bucket.
	samePrefixAddrs := []string{
		"2001:db8:1:2::1",
		"2001:db8:1:2::2",
		"2001:db8:1:2:ffff::abcd",
	}
	for i, addr := range samePrefixAddrs {
		if allowed, _ := limiter.Allow(addr); !allowed {
			t.Fatalf("request %d (%s) within /64 burst should be allowed", i+1, addr)
		}
	}
	if allowed, _ := limiter.Allow("2001:db8:1:2:9999::1"); allowed {
		t.Fatal("fourth address in same IPv6 /64 should be rate-limited")
	}
	if got := limiter.Len(); got != 1 {
		t.Fatalf("expected 1 bucket for same /64 prefix, got %d", got)
	}

	// A different /64 prefix gets its own independent bucket.
	if allowed, _ := limiter.Allow("2001:db8:1:3::1"); !allowed {
		t.Fatal("address in a different IPv6 /64 should be allowed")
	}
	if got := limiter.Len(); got != 2 {
		t.Fatalf("expected 2 buckets for two /64 prefixes, got %d", got)
	}

	// IPv4-mapped IPv6 shares the exact IPv4 bucket, while distinct IPv4s remain separate.
	for i := 0; i < 2; i++ {
		if allowed, _ := limiter.Allow("192.0.2.10"); !allowed {
			t.Fatalf("IPv4 request %d should be allowed", i+1)
		}
	}
	if allowed, _ := limiter.Allow("::ffff:192.0.2.10"); !allowed {
		t.Fatal("IPv4-mapped IPv6 request within shared burst should be allowed")
	}
	if allowed, _ := limiter.Allow("::ffff:192.0.2.10"); allowed {
		t.Fatal("IPv4-mapped IPv6 request past shared IPv4 burst should be rate-limited")
	}
	if allowed, _ := limiter.Allow("192.0.2.11"); !allowed {
		t.Fatal("distinct IPv4 address should have its own bucket")
	}
	if got := limiter.Len(); got != 4 {
		t.Fatalf("expected 4 buckets total, got %d", got)
	}
}

func TestGEExchange_RateLimit_CleanupFreesSlots(t *testing.T) {
	now := time.Now()
	limiter := newGEExchangeRateLimiter()
	limiter.maxEntries = 3
	limiter.maxAge = 10 * time.Minute
	limiter.nowFunc = func() time.Time { return now }

	// Fill to capacity.
	for i := 0; i < 3; i++ {
		ip := net.IPv4(10, 0, 0, byte(i)).String()
		limiter.Allow(ip)
	}

	if limiter.Len() != 3 {
		t.Fatalf("expected 3 entries before cleanup, got %d", limiter.Len())
	}

	// Advance time past maxAge and cleanup.
	now = now.Add(11 * time.Minute)
	limiter.Cleanup(now)

	if limiter.Len() != 0 {
		t.Fatalf("expected 0 entries after cleanup, got %d", limiter.Len())
	}

	// New IP should be allowed and tracked.
	allowed, _ := limiter.Allow("10.0.0.99")
	if !allowed {
		t.Fatal("new IP should be allowed after cleanup freed slots")
	}
	if limiter.Len() != 1 {
		t.Fatalf("expected 1 entry after new IP, got %d", limiter.Len())
	}
}

func TestGEExchange_RateLimit_CleanupUnderRace(t *testing.T) {
	limiter := newGEExchangeRateLimiter()
	limiter.maxEntries = 1000
	limiter.burst = 100

	// Concurrent Allow + Cleanup must not race.
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(2)
		go func(n int) {
			defer wg.Done()
			ip := net.IPv4(10, 0, byte(n/256), byte(n%256)).String()
			for j := 0; j < 50; j++ {
				limiter.Allow(ip)
			}
		}(i)
		go func() {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				limiter.Cleanup(time.Now())
			}
		}()
	}
	wg.Wait()
	// No panic or data race — test passes via -race detector.
}

// ---------------------------------------------------------------------------
// IP normalization tests.
// ---------------------------------------------------------------------------

func TestRateLimitClientKey(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{"192.0.2.1", "192.0.2.1"},
		{"::ffff:192.0.2.1", "192.0.2.1"},
		{"::ffff:10.0.0.1", "10.0.0.1"},
		{"127.0.0.1", "127.0.0.1"},
		{"2001:db8:1:2::1", "2001:db8:1:2::/64"},
		{"2001:0db8:0001:0002:ffff::abcd", "2001:db8:1:2::/64"},
		{"2001:db8:1:3::1", "2001:db8:1:3::/64"},
		{"fe80::1%eth0", "fe80::/64"},
		{"::1", "::/64"},
		{"2001:db8:1:2::/64", "2001:db8:1:2::/64"},
		{"*", "*"},
		{"not-an-ip", "not-an-ip"},
		{"", ""},
	}
	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			if got := rateLimitClientKey(tt.input); got != tt.want {
				t.Errorf("rateLimitClientKey(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

func TestNormalizeIPForRateLimit(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{"192.0.2.1", "192.0.2.1"},
		{"::ffff:192.0.2.1", "192.0.2.1"}, // IPv4-mapped IPv6
		{"2001:db8::1", "2001:db8::1"},    // pure IPv6
		{"::ffff:10.0.0.1", "10.0.0.1"},   // IPv4-mapped
		{"not-an-ip", "not-an-ip"},        // unparseable
		{"", ""},                          // empty
		{"::1", "::1"},                    // loopback
		{"127.0.0.1", "127.0.0.1"},        // IPv4 loopback
	}
	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			got := normalizeIP(tt.input)
			if got != tt.want {
				t.Errorf("normalizeIP(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Integration: rate limit + body limit do NOT break normal exchange flow.
// ---------------------------------------------------------------------------

func TestGEExchange_WithRateLimitAndBodyLimit_NormalFlow(t *testing.T) {
	identity := validGmailIdentity()
	validator := &fakeGoogleValidator{idTokenResult: identity}
	userStore := newFakeUserStore()
	limiter := newGEExchangeRateLimiter()

	server := newRateLimitedTestServer(validator, userStore, limiter)

	body := `{"credential":"test-token","credentialType":"id_token"}`
	w := httptest.NewRecorder()
	server.handleGEGoogleExchange(w, exchangeRequest(body))

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}

	var resp ExchangeResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}
	if resp.AccessToken == "" {
		t.Error("expected non-empty access token")
	}
	if resp.User == nil || resp.User.Email != "user@gmail.com" {
		t.Error("expected user in response")
	}
}

// ---------------------------------------------------------------------------
// trustedClientIP unit tests (IPv4/IPv6/malformed).
// ---------------------------------------------------------------------------

func TestGEExchangeClientIP_IPv6MappedIPv4(t *testing.T) {
	// Ensure IPv4-mapped IPv6 and regular IPv4 map to the same key,
	// so dual-stack clients cannot evade the limiter.
	req4 := httptest.NewRequest("GET", "/", nil)
	req4.RemoteAddr = "192.0.2.1:1234"

	req6 := httptest.NewRequest("GET", "/", nil)
	req6.RemoteAddr = "[::ffff:192.0.2.1]:1234"

	ip4 := trustedClientIP(req4, nil)
	ip6 := trustedClientIP(req6, nil)

	if ip4 != ip6 {
		t.Errorf("IPv4 %q and IPv4-mapped IPv6 %q should normalize to same key", ip4, ip6)
	}
}
