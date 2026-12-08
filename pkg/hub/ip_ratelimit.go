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
	"container/list"
	"context"
	"math"
	"net"
	"net/http"
	"net/netip"
	"sync"
	"time"
)

const (
	// defaultIPRateLimiterMaxEntries is the default maximum number of tracked
	// client keys. Under high key cardinality, this bounds memory to
	// O(maxEntries). When full, bounded clock probes evict only refilled or
	// stale entries; if none qualify, new keys share a bounded overflow bucket
	// rather than failing closed or passing unlimited.
	defaultIPRateLimiterMaxEntries = 10000

	// defaultIPRateLimiterEvictProbes bounds the number of LRU-tail entries
	// inspected per insertion when at capacity so Allow stays O(1).
	defaultIPRateLimiterEvictProbes = 8

	// defaultIPRateLimiterOverflowRateMultiplier and
	// defaultIPRateLimiterOverflowBurstMultiplier size the shared overflow
	// bucket relative to the per-key budget when overflowRate/overflowBurst are
	// not explicitly set (matching the ~25x rate / 10x burst ratio used in
	// pkg/hub/trigger/ratelimit.go) so new or evicted callers share a bounded
	// hub-wide overflow budget rather than competing for a single client's
	// budget.
	defaultIPRateLimiterOverflowRateMultiplier  = 25.0
	defaultIPRateLimiterOverflowBurstMultiplier = 10

	// defaultIPRateLimiterMaxAge is the maximum age of a limiter entry before
	// it is eligible for cleanup. Entries older than this are evicted even if
	// the bucket has remaining tokens.
	defaultIPRateLimiterMaxAge = 30 * time.Minute

	// defaultIPRateLimiterCleanupInterval is how often the background goroutine
	// sweeps stale entries.
	defaultIPRateLimiterCleanupInterval = 5 * time.Minute
)

// ipRateLimiter is a bounded per-client-IP (or per-key) token bucket rate
// limiter. It tracks at most maxEntries keys, with O(1) conditional eviction
// of refilled/stale entries, a shared overflow bucket when all probed entries
// are active, and periodic expiry of stale entries via StartCleanup.
type ipRateLimiter struct {
	mu      sync.Mutex
	buckets map[string]*ipRateBucket
	order   list.List // front = most recently used, back = least recently used
	// Shared overflow bucket used when the table is at capacity and bounded
	// probing finds no refilled or stale entry to evict.
	overflowInit      bool
	overflowTokens    float64
	overflowLastCheck time.Time
	// Configured at construction; mutable in same-package tests.
	rate          float64
	burst         int
	overflowRate  float64
	overflowBurst int
	maxEntries    int
	maxAge        time.Duration
	nowFunc       func() time.Time
	// cleanupInterval is how often StartCleanup's background goroutine sweeps
	// stale entries. Defaults to defaultIPRateLimiterCleanupInterval in
	// newIPRateLimiter; overridable (same package only) so a test can observe
	// the cleanup goroutine running without waiting on the production interval.
	cleanupInterval time.Duration
}

type ipRateBucket struct {
	key       string
	tokens    float64
	lastCheck time.Time
	elem      *list.Element
}

// rateLimitClientKey normalizes a client key for per-IP rate limiting:
//   - IPv4 and IPv4-mapped IPv6 addresses return canonical IPv4.
//   - Pure IPv6 addresses are grouped by their /64 prefix.
//   - Non-IP keys (such as "*" or already-formatted prefixes) are returned unchanged.
func rateLimitClientKey(ip string) string {
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return ip
	}
	if addr.Is4() || addr.Is4In6() {
		return addr.Unmap().String()
	}
	return netip.PrefixFrom(addr.WithZone(""), 64).Masked().String()
}

// newIPRateLimiter creates a bounded per-IP token bucket rate limiter
// configured explicitly with the given sustained refill rate (tokens/second)
// and burst.
func newIPRateLimiter(rate float64, burst int) *ipRateLimiter {
	return &ipRateLimiter{
		buckets:         make(map[string]*ipRateBucket),
		rate:            rate,
		burst:           burst,
		maxEntries:      defaultIPRateLimiterMaxEntries,
		maxAge:          defaultIPRateLimiterMaxAge,
		nowFunc:         time.Now,
		cleanupInterval: defaultIPRateLimiterCleanupInterval,
	}
}

// Allow checks whether the given client IP (or key) is within the rate limit.
// Returns (allowed bool, retryAfterSeconds int).
// IPv6 addresses are grouped by /64; IPv4 and IPv4-mapped IPv6 addresses
// use their canonical IPv4 string. When the limiter is at capacity
// (maxEntries), bounded clock probes evict only refilled or stale entries;
// if none qualify, new keys share a bounded overflow bucket rather than
// failing closed or passing unlimited while memory stays bounded.
func (l *ipRateLimiter) Allow(clientIP string) (bool, int) {
	if l == nil {
		return true, 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	key := rateLimitClientKey(clientIP)
	now := l.nowFunc()
	b, ok := l.buckets[key]
	if !ok {
		if l.maxEntries <= 0 {
			return l.allowOverflowLocked(now)
		}
		if len(l.buckets) >= l.maxEntries {
			cutoff := now.Add(-l.maxAge)
			limit := min(defaultIPRateLimiterEvictProbes, len(l.buckets))
			for range limit {
				oldest := l.order.Back()
				if oldest == nil {
					break
				}
				ob, ok := oldest.Value.(*ipRateBucket)
				if !ok {
					l.order.Remove(oldest)
					continue
				}
				if ob.lastCheck.Before(cutoff) || l.isRefilledLocked(ob, now) {
					l.order.Remove(oldest)
					delete(l.buckets, ob.key)
					break
				}
				// Clock / second-chance: rotate active entry to front so
				// subsequent inserts advance across the table in O(1).
				l.order.MoveToFront(oldest)
			}
			if len(l.buckets) >= l.maxEntries {
				return l.allowOverflowLocked(now)
			}
		}
		nb := &ipRateBucket{
			key:       key,
			tokens:    float64(l.burst) - 1,
			lastCheck: now,
		}
		nb.elem = l.order.PushFront(nb)
		l.buckets[key] = nb
		return true, 0
	}

	if b.elem != nil {
		l.order.MoveToFront(b.elem)
	}

	// Refill tokens.
	elapsed := now.Sub(b.lastCheck).Seconds()
	if elapsed > 0 {
		b.tokens += elapsed * l.rate
		if b.tokens > float64(l.burst) {
			b.tokens = float64(l.burst)
		}
		b.lastCheck = now
	}

	if b.tokens >= 1 {
		b.tokens--
		return true, 0
	}

	// Compute Retry-After: time until 1 token refills.
	if l.rate <= 0 {
		return false, 1
	}
	deficit := 1.0 - b.tokens
	retrySeconds := int(math.Ceil(deficit / l.rate))
	if retrySeconds < 1 {
		retrySeconds = 1
	}
	return false, retrySeconds
}

// CheckBlocked reports whether clientIP has already exhausted its bucket (or,
// when the per-IP table is saturated with active entries, the shared overflow
// bucket) without consuming a token.
func (l *ipRateLimiter) CheckBlocked(clientIP string) (blocked bool, retryAfterSeconds int) {
	if l == nil {
		return false, 0
	}
	key := rateLimitClientKey(clientIP)
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.nowFunc()
	b, ok := l.buckets[key]
	if !ok {
		if l.maxEntries > 0 && len(l.buckets) < l.maxEntries {
			return false, 0
		}
		// Table is at capacity (or maxEntries <= 0): probe up to
		// defaultIPRateLimiterEvictProbes oldest entries read-only to check
		// whether Allow would evict one; if none qualify, check the shared
		// overflow bucket.
		if l.maxEntries > 0 {
			cutoff := now.Add(-l.maxAge)
			elem := l.order.Back()
			for probes := 0; probes < defaultIPRateLimiterEvictProbes && elem != nil; probes++ {
				if ob, ok := elem.Value.(*ipRateBucket); ok {
					if ob.lastCheck.Before(cutoff) || l.isRefilledLocked(ob, now) {
						return false, 0
					}
				}
				elem = elem.Prev()
			}
		}
		return l.checkOverflowBlockedLocked(now)
	}
	elapsed := now.Sub(b.lastCheck).Seconds()
	tokens := b.tokens
	if elapsed > 0 {
		tokens = math.Min(float64(l.burst), tokens+elapsed*l.rate)
	}
	if tokens >= 1.0 {
		return false, 0
	}
	if l.rate <= 0 {
		return true, 1
	}
	retry := int(math.Ceil((1.0 - tokens) / l.rate))
	if retry < 1 {
		retry = 1
	}
	return true, retry
}

// checkOverflowBlockedLocked evaluates the shared overflow bucket without
// consuming a token. Caller holds l.mu.
func (l *ipRateLimiter) checkOverflowBlockedLocked(now time.Time) (bool, int) {
	rate := l.overflowRate
	if rate <= 0 {
		rate = l.rate * defaultIPRateLimiterOverflowRateMultiplier
	}
	burst := l.overflowBurst
	if burst <= 0 {
		burst = l.burst * defaultIPRateLimiterOverflowBurstMultiplier
	}
	if burst < 1 {
		return true, 1
	}
	if !l.overflowInit {
		return false, 0
	}
	tokens := l.overflowTokens
	if elapsed := now.Sub(l.overflowLastCheck).Seconds(); elapsed > 0 {
		tokens = math.Min(float64(burst), tokens+elapsed*rate)
	}
	if tokens >= 1.0 {
		return false, 0
	}
	if rate <= 0 {
		return true, 1
	}
	retry := int(math.Ceil((1.0 - tokens) / rate))
	if retry < 1 {
		retry = 1
	}
	return true, retry
}

// isRefilledLocked reports whether b has refilled to full burst at now.
// Dropping a fully refilled bucket changes no admission decision for any
// timestamp >= now. Caller holds l.mu.
func (l *ipRateLimiter) isRefilledLocked(b *ipRateBucket, now time.Time) bool {
	if l.burst <= 0 {
		return true
	}
	tokens := b.tokens
	if elapsed := now.Sub(b.lastCheck).Seconds(); elapsed > 0 && l.rate > 0 {
		tokens += elapsed * l.rate
	}
	return tokens >= float64(l.burst)
}

// allowOverflowLocked charges a shared overflow token bucket for keys that do
// not fit in the bounded per-key table. Caller holds l.mu.
func (l *ipRateLimiter) allowOverflowLocked(now time.Time) (bool, int) {
	rate := l.overflowRate
	if rate <= 0 {
		rate = l.rate * defaultIPRateLimiterOverflowRateMultiplier
	}
	burst := l.overflowBurst
	if burst <= 0 {
		burst = l.burst * defaultIPRateLimiterOverflowBurstMultiplier
	}
	if burst < 1 {
		return false, 1
	}
	if !l.overflowInit {
		l.overflowInit = true
		l.overflowTokens = float64(burst) - 1
		l.overflowLastCheck = now
		return true, 0
	}
	elapsed := now.Sub(l.overflowLastCheck).Seconds()
	if elapsed > 0 {
		l.overflowTokens += elapsed * rate
		if l.overflowTokens > float64(burst) {
			l.overflowTokens = float64(burst)
		}
		l.overflowLastCheck = now
	}
	if l.overflowTokens >= 1 {
		l.overflowTokens--
		return true, 0
	}
	if rate <= 0 {
		return false, 1
	}
	deficit := 1.0 - l.overflowTokens
	retrySeconds := int(math.Ceil(deficit / rate))
	if retrySeconds < 1 {
		retrySeconds = 1
	}
	return false, retrySeconds
}

// Cleanup removes entries older than maxAge.
func (l *ipRateLimiter) Cleanup(now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()

	cutoff := now.Add(-l.maxAge)
	for key, b := range l.buckets {
		if b.lastCheck.Before(cutoff) {
			if b.elem != nil {
				l.order.Remove(b.elem)
			}
			delete(l.buckets, key)
		}
	}
}

// Len returns the number of tracked keys (for testing).
func (l *ipRateLimiter) Len() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.buckets)
}

// StartCleanup runs the background cleanup goroutine that evicts stale entries
// until ctx is cancelled. Call this once during server startup.
func (l *ipRateLimiter) StartCleanup(ctx context.Context) {
	if l == nil {
		return
	}
	interval := l.cleanupInterval
	if interval <= 0 {
		interval = defaultIPRateLimiterCleanupInterval
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case t := <-ticker.C:
				l.Cleanup(t)
			}
		}
	}()
}

// requestIPRateLimiter combines an ipRateLimiter with a parsed trusted-proxy
// list so HTTP endpoints can rate-limit requests directly by trustedClientIP.
type requestIPRateLimiter struct {
	buckets     *ipRateLimiter
	trustedNets []*net.IPNet
}

// newRequestIPRateLimiter creates a request-level per-client-IP rate limiter
// with the given rate, burst, and trusted proxy CIDRs. trustedProxies is parsed
// once at construction.
func newRequestIPRateLimiter(rate float64, burst int, trustedProxies []string) *requestIPRateLimiter {
	return &requestIPRateLimiter{
		buckets:     newIPRateLimiter(rate, burst),
		trustedNets: parseTrustedProxies(trustedProxies),
	}
}

// Allow reports whether r's client IP is within budget. retryAfterSeconds is
// meaningful only when allowed is false.
func (l *requestIPRateLimiter) Allow(r *http.Request) (allowed bool, retryAfterSeconds int) {
	if l == nil || l.buckets == nil {
		return true, 0
	}
	return l.buckets.Allow(trustedClientIP(r, l.trustedNets))
}

// StartCleanup runs the background goroutine that evicts stale per-IP buckets,
// exiting when ctx is cancelled.
func (l *requestIPRateLimiter) StartCleanup(ctx context.Context) {
	if l == nil {
		return
	}
	l.buckets.StartCleanup(ctx)
}
