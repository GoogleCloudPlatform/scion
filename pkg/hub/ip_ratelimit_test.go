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
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestIPRateLimiter_ExplicitConfigAndIndependence(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	a := newIPRateLimiter(2.0, 3)
	a.nowFunc = func() time.Time { return now }
	b := newIPRateLimiter(0.5, 5)
	b.nowFunc = func() time.Time { return now }

	if a.rate != 2.0 || a.burst != 3 {
		t.Fatalf("limiter a = (%v, %d), want (2.0, 3)", a.rate, a.burst)
	}
	if b.rate != 0.5 || b.burst != 5 {
		t.Fatalf("limiter b = (%v, %d), want (0.5, 5)", b.rate, b.burst)
	}

	// Exhaust a's burst (3); b's burst (5) must remain independent.
	for i := 0; i < 3; i++ {
		if ok, _ := a.Allow("198.51.100.1"); !ok {
			t.Fatalf("a request %d should be allowed", i+1)
		}
	}
	if ok, retry := a.Allow("198.51.100.1"); ok || retry < 1 {
		t.Fatalf("a 4th request = (%v, %d), want (false, >=1)", ok, retry)
	}

	for i := 0; i < 5; i++ {
		if ok, _ := b.Allow("198.51.100.1"); !ok {
			t.Fatalf("b request %d should be allowed", i+1)
		}
	}
	if ok, retry := b.Allow("198.51.100.1"); ok || retry < 1 {
		t.Fatalf("b 6th request = (%v, %d), want (false, >=1)", ok, retry)
	}

	// After 500ms, a (2 rps) refills 1 token while b (0.5 rps) is still empty.
	now = now.Add(500 * time.Millisecond)
	if ok, _ := a.Allow("198.51.100.1"); !ok {
		t.Error("a should allow after 500ms refill at 2 rps")
	}
	if ok, _ := b.Allow("198.51.100.1"); ok {
		t.Error("b should still deny after 500ms at 0.5 rps")
	}

	// After another 1.5s (2s total), b refills 1 token.
	now = now.Add(1500 * time.Millisecond)
	if ok, _ := b.Allow("198.51.100.1"); !ok {
		t.Error("b should allow after 2s refill at 0.5 rps")
	}
}

func TestIPRateLimiter_StartCleanupLifecycle(t *testing.T) {
	// Nil receivers must be safe no-ops.
	var nilIP *ipRateLimiter
	var nilReq *requestIPRateLimiter
	nilIP.StartCleanup(context.Background())
	nilReq.StartCleanup(context.Background())
	if ok, retry := nilIP.Allow("198.51.100.99"); !ok || retry != 0 {
		t.Fatalf("nil ipRateLimiter.Allow = (%v, %d), want (true, 0)", ok, retry)
	}
	if blocked, retry := nilIP.CheckBlocked("198.51.100.99"); blocked || retry != 0 {
		t.Fatalf("nil ipRateLimiter.CheckBlocked = (%v, %d), want (false, 0)", blocked, retry)
	}
	nilTestReq := httptest.NewRequest(http.MethodGet, "/", nil)
	if ok, retry := nilReq.Allow(nilTestReq); !ok || retry != 0 {
		t.Fatalf("nil requestIPRateLimiter.Allow = (%v, %d), want (true, 0)", ok, retry)
	}
	if ok, retry := (&requestIPRateLimiter{}).Allow(nilTestReq); !ok || retry != 0 {
		t.Fatalf("uninitialized requestIPRateLimiter.Allow = (%v, %d), want (true, 0)", ok, retry)
	}

	l := newIPRateLimiter(1.0, 5)
	l.cleanupInterval = 5 * time.Millisecond
	l.maxAge = 10 * time.Millisecond

	if ok, _ := l.Allow("198.51.100.99"); !ok {
		t.Fatal("initial request should be allowed")
	}
	if got := l.Len(); got != 1 {
		t.Fatalf("Len() = %d, want 1", got)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	l.StartCleanup(ctx)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if l.Len() == 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("stale entry was not evicted by StartCleanup within 2s")
}

func TestGEExchangeRateLimiter_ConfiguredLimits(t *testing.T) {
	l := newGEExchangeRateLimiter()
	if l.rate != geExchangeRatePerSecond || l.burst != geExchangeBurst {
		t.Fatalf("got (rate=%v, burst=%d), want (rate=%v, burst=%d)",
			l.rate, l.burst, geExchangeRatePerSecond, geExchangeBurst)
	}

	now := time.Unix(1_700_000_000, 0)
	l.nowFunc = func() time.Time { return now }

	for i := 0; i < geExchangeBurst; i++ {
		if ok, _ := l.Allow("198.51.100.10"); !ok {
			t.Fatalf("request %d of %d burst denied", i+1, geExchangeBurst)
		}
	}
	if ok, retry := l.Allow("198.51.100.10"); ok || retry < 1 {
		t.Fatalf("post-burst Allow = (%v, %d), want (false, >=1)", ok, retry)
	}

	// Refill 1 token at 10 req/min (6s per token).
	now = now.Add(6 * time.Second)
	if ok, _ := l.Allow("198.51.100.10"); !ok {
		t.Error("expected request to be allowed after 6s refill")
	}
}

func TestExternalBearerRateLimiter_ConfiguredLimits(t *testing.T) {
	l := newExternalBearerRateLimiter(nil)
	if l.buckets.rate != externalBearerRatePerSecond || l.buckets.burst != externalBearerBurst {
		t.Fatalf("got (rate=%v, burst=%d), want (rate=%v, burst=%d)",
			l.buckets.rate, l.buckets.burst, externalBearerRatePerSecond, externalBearerBurst)
	}

	now := time.Unix(1_700_000_000, 0)
	l.buckets.nowFunc = func() time.Time { return now }

	req := func() *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", nil)
		r.RemoteAddr = "198.51.100.20:1234"
		return r
	}

	for i := 0; i < externalBearerBurst; i++ {
		if ok, _ := l.Allow(req()); !ok {
			t.Fatalf("request %d of %d burst denied", i+1, externalBearerBurst)
		}
	}
	if ok, retry := l.Allow(req()); ok || retry < 1 {
		t.Fatalf("post-burst Allow = (%v, %d), want (false, >=1)", ok, retry)
	}

	// Refill 1 token at 5 rps (200ms per token).
	now = now.Add(200 * time.Millisecond)
	if ok, _ := l.Allow(req()); !ok {
		t.Error("expected request to be allowed after 200ms refill")
	}
}

func TestCSPReportLimiter_ConfiguredLimits(t *testing.T) {
	l := newCSPReportLimiter(nil)
	if l.read.rate != cspReportReadRatePerSecond || l.read.burst != cspReportReadBurst {
		t.Fatalf("read = (rate=%v, burst=%d), want (%v, %d)",
			l.read.rate, l.read.burst, cspReportReadRatePerSecond, cspReportReadBurst)
	}
	if l.perIP.rate != cspReportRatePerSecond || l.perIP.burst != cspReportBurst {
		t.Fatalf("perIP = (rate=%v, burst=%d), want (%v, %d)",
			l.perIP.rate, l.perIP.burst, cspReportRatePerSecond, cspReportBurst)
	}
	if l.global.rate != cspReportGlobalRatePerSecond || l.global.burst != cspReportGlobalBurst {
		t.Fatalf("global = (rate=%v, burst=%d), want (%v, %d)",
			l.global.rate, l.global.burst, cspReportGlobalRatePerSecond, cspReportGlobalBurst)
	}

	now := time.Unix(1_700_000_000, 0)
	l.read.nowFunc = func() time.Time { return now }
	l.perIP.nowFunc = func() time.Time { return now }
	l.global.nowFunc = func() time.Time { return now }

	req := func() *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/api/v1/csp-reports", nil)
		r.RemoteAddr = "198.51.100.30:443"
		return r
	}

	for i := 0; i < cspReportReadBurst; i++ {
		if !l.AllowRead(req()) {
			t.Fatalf("read %d of %d burst denied", i+1, cspReportReadBurst)
		}
	}
	if l.AllowRead(req()) {
		t.Fatal("read past burst should be denied")
	}

	for i := 0; i < cspReportBurst; i++ {
		if !l.Allow(req()) {
			t.Fatalf("perIP %d of %d burst denied", i+1, cspReportBurst)
		}
	}
	if l.Allow(req()) {
		t.Fatal("perIP past burst should be denied")
	}

	for i := 0; i < cspReportGlobalBurst; i++ {
		if !l.AllowRecord() {
			t.Fatalf("global %d of %d burst denied", i+1, cspReportGlobalBurst)
		}
	}
	if l.AllowRecord() {
		t.Fatal("global past burst should be denied")
	}

	// Refill read (50ms at 20 rps), global (100ms at 10 rps), perIP (2s at 0.5 rps).
	now = now.Add(50 * time.Millisecond)
	if !l.AllowRead(req()) {
		t.Error("read should refill after 50ms")
	}
	now = now.Add(50 * time.Millisecond) // 100ms total
	if !l.AllowRecord() {
		t.Error("global should refill after 100ms")
	}
	now = now.Add(1900 * time.Millisecond) // 2s total
	if !l.Allow(req()) {
		t.Error("perIP should refill after 2s")
	}
}

func TestGitHubAppSetupRateLimiter_ConfiguredLimits(t *testing.T) {
	l := newGitHubAppSetupRateLimiter(nil)
	if l.buckets.rate != githubAppSetupRatePerSecond || l.buckets.burst != githubAppSetupBurst {
		t.Fatalf("got (rate=%v, burst=%d), want (rate=%v, burst=%d)",
			l.buckets.rate, l.buckets.burst, githubAppSetupRatePerSecond, githubAppSetupBurst)
	}

	now := time.Unix(1_700_000_000, 0)
	l.buckets.nowFunc = func() time.Time { return now }

	req := func() *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/github-app/setup", nil)
		r.RemoteAddr = "198.51.100.40:5000"
		return r
	}

	for i := 0; i < githubAppSetupBurst; i++ {
		if ok, _ := l.Allow(req()); !ok {
			t.Fatalf("request %d of %d burst denied", i+1, githubAppSetupBurst)
		}
	}
	if ok, retry := l.Allow(req()); ok || retry < 1 {
		t.Fatalf("post-burst Allow = (%v, %d), want (false, >=1)", ok, retry)
	}

	// Refill 1 token at 5 req/min (12s per token).
	now = now.Add(12 * time.Second)
	if ok, _ := l.Allow(req()); !ok {
		t.Error("expected request to be allowed after 12s refill")
	}
}

func TestSSHKeyScanRateLimiter_ConfiguredLimits(t *testing.T) {
	l := newSSHKeyScanRateLimiter()
	if l.projectBuckets.rate != sshKeyScanProjectRatePerSecond || l.projectBuckets.burst != sshKeyScanProjectBurst {
		t.Fatalf("project = (rate=%v, burst=%d), want (%v, %d)",
			l.projectBuckets.rate, l.projectBuckets.burst, sshKeyScanProjectRatePerSecond, sshKeyScanProjectBurst)
	}
	if l.userBuckets.rate != sshKeyScanUserRatePerSecond || l.userBuckets.burst != sshKeyScanUserBurst {
		t.Fatalf("user = (rate=%v, burst=%d), want (%v, %d)",
			l.userBuckets.rate, l.userBuckets.burst, sshKeyScanUserRatePerSecond, sshKeyScanUserBurst)
	}

	now := time.Unix(1_700_000_000, 0)
	l.projectBuckets.nowFunc = func() time.Time { return now }
	l.userBuckets.nowFunc = func() time.Time { return now }

	// Exhaust per-project burst (3) using distinct users so the user bucket does not cap first.
	for i := 0; i < sshKeyScanProjectBurst; i++ {
		rel, ok, _ := l.Acquire("proj-1", fmt.Sprintf("user-%d", i))
		if !ok {
			t.Fatalf("project request %d of %d burst denied", i+1, sshKeyScanProjectBurst)
		}
		rel()
	}
	if _, ok, retry := l.Acquire("proj-1", "user-extra"); ok || retry < 1 {
		t.Fatalf("post-burst project Acquire = (%v, %d), want (false, >=1)", ok, retry)
	}

	// Exhaust per-user burst (5) across distinct projects so the project bucket does not cap first.
	for i := 0; i < sshKeyScanUserBurst; i++ {
		rel, ok, _ := l.Acquire(fmt.Sprintf("proj-u-%d", i), "heavy-user")
		if !ok {
			t.Fatalf("user request %d of %d burst denied", i+1, sshKeyScanUserBurst)
		}
		rel()
	}
	if _, ok, retry := l.Acquire("proj-u-extra", "heavy-user"); ok || retry < 1 {
		t.Fatalf("post-burst user Acquire = (%v, %d), want (false, >=1)", ok, retry)
	}

	// Refill user (1s at 1 rps) and project (2s at 0.5 rps).
	now = now.Add(time.Second)
	rel, ok, _ := l.Acquire("proj-u-refill", "heavy-user")
	if !ok {
		t.Error("user bucket should refill after 1s")
	} else {
		rel()
	}
	now = now.Add(time.Second) // 2s total
	rel, ok, _ = l.Acquire("proj-1", "user-refill")
	if !ok {
		t.Error("project bucket should refill after 2s")
	} else {
		rel()
	}
}

func TestSCIMRateLimiter_ConfiguredLimits(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	l := newSCIMRateLimiter(nil, func() time.Time { return now })
	if l.authFail.rate != scimAuthFailureRatePerSecond || l.authFail.burst != scimAuthFailureBurst {
		t.Fatalf("authFail = (rate=%v, burst=%d), want (%v, %d)",
			l.authFail.rate, l.authFail.burst, scimAuthFailureRatePerSecond, scimAuthFailureBurst)
	}

	const ip = "198.51.100.50"
	for i := 0; i < scimAuthFailureBurst; i++ {
		if ok, _ := l.AllowAuthFailure(ip); !ok {
			t.Fatalf("failure %d of %d burst denied", i+1, scimAuthFailureBurst)
		}
	}
	if blocked, retry := l.CheckAuthFailureBlocked(ip); !blocked || retry < 1 {
		t.Fatalf("CheckAuthFailureBlocked = (%v, %d), want (true, >=1)", blocked, retry)
	}
	if ok, retry := l.AllowAuthFailure(ip); ok || retry < 1 {
		t.Fatalf("post-burst AllowAuthFailure = (%v, %d), want (false, >=1)", ok, retry)
	}

	// Refill 1 token at 10 req/min (6s per token).
	now = now.Add(6 * time.Second)
	if blocked, _ := l.CheckAuthFailureBlocked(ip); blocked {
		t.Error("CheckAuthFailureBlocked should report unblocked after 6s refill")
	}
	if ok, _ := l.AllowAuthFailure(ip); !ok {
		t.Error("AllowAuthFailure should allow after 6s refill")
	}
}
