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
	"net/netip"
	"sync"
	"time"
)

// ---------------------------------------------------------------------------
// GE exchange endpoint rate limiter — per-client-IP token bucket.
//
// Constants are chosen for a pre-auth public endpoint that bridges a handful
// of Google Enterprise replicas to the Hub. Normal workload: a few exchanges
// per minute per bridge replica. The limiter defends against brute-force
// credential stuffing and outbound Google API amplification.
//
// Cache/exchange metrics (INFO-2) are NOT implemented here because #1620
// harness already records explicit per-replica cache hit/miss/exchange
// counters at the bridge layer, which is the correct observation point.
// ---------------------------------------------------------------------------

const (
	// geExchangeRatePerSecond is the sustained token refill rate per IP.
	// 10 requests/minute ≈ 0.167/s — generous enough for several bridge
	// replicas behind the same egress IP, tight enough to bound outbound
	// Google calls under abuse.
	geExchangeRatePerSecond = 10.0 / 60.0

	// geExchangeBurst is the maximum burst allowed per IP before the
	// sustained rate kicks in. Covers cold-start bursts from multiple
	// bridge replicas simultaneously initializing.
	geExchangeBurst = 20

	// geExchangeLimiterMaxEntries is the maximum number of tracked client
	// keys. Under high key cardinality, this bounds memory to O(maxEntries).
	// When full, bounded clock probes evict only refilled or stale entries;
	// if none qualify, new keys share a bounded overflow bucket rather than
	// failing closed or passing unlimited.
	geExchangeLimiterMaxEntries = 10000

	// geExchangeEvictProbes bounds the number of LRU-tail entries inspected
	// per insertion when at capacity so Allow stays O(1).
	geExchangeEvictProbes = 8

	// geExchangeOverflowRateMultiplier and geExchangeOverflowBurstMultiplier
	// size the shared overflow bucket relative to the per-key budget when
	// overflowRate/overflowBurst are not explicitly set (matching the ~25x
	// rate / 10x burst ratio used in pkg/hub/trigger/ratelimit.go) so new or
	// evicted callers share a bounded hub-wide overflow budget rather than
	// competing for a single client's budget.
	geExchangeOverflowRateMultiplier  = 25.0
	geExchangeOverflowBurstMultiplier = 10

	// geExchangeLimiterMaxAge is the maximum age of a limiter entry before
	// it is eligible for cleanup. Entries older than this are evicted even
	// if the bucket has remaining tokens.
	geExchangeLimiterMaxAge = 30 * time.Minute

	// geExchangeCleanupInterval is how often the background goroutine
	// sweeps stale entries.
	geExchangeCleanupInterval = 5 * time.Minute

	// geExchangeMaxBodyBytes is the maximum request body size for the
	// exchange endpoint. Google ID tokens are typically 800-1200 bytes;
	// access tokens are ~170 bytes. The JSON envelope adds ~50 bytes.
	// 8 KB provides generous headroom without accepting unbounded bodies.
	geExchangeMaxBodyBytes = 8 * 1024
)

// geExchangeRateLimiter is a per-client-IP token bucket rate limiter.
// It is bounded in size: at most maxEntries keys are tracked, with O(1)
// conditional eviction of refilled/stale entries, a shared overflow bucket
// when all probed entries are active, and periodic expiry of stale entries.
type geExchangeRateLimiter struct {
	mu      sync.Mutex
	buckets map[string]*geExchangeBucket
	order   list.List // front = most recently used, back = least recently used
	// Shared overflow bucket used when the table is at capacity and bounded
	// probing finds no refilled or stale entry to evict.
	overflowInit      bool
	overflowTokens    float64
	overflowLastCheck time.Time
	// Configurable for testing.
	rate          float64
	burst         int
	overflowRate  float64
	overflowBurst int
	maxEntries    int
	maxAge        time.Duration
	nowFunc       func() time.Time
	// cleanupInterval is how often StartCleanup's background goroutine
	// sweeps stale entries. Defaults to geExchangeCleanupInterval in
	// newGEExchangeRateLimiter; overridable (same package only) so a test can
	// observe the cleanup goroutine actually running without waiting on the
	// production interval.
	cleanupInterval time.Duration
}

type geExchangeBucket struct {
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

// newGEExchangeRateLimiter creates a new rate limiter with production defaults.
func newGEExchangeRateLimiter() *geExchangeRateLimiter {
	return &geExchangeRateLimiter{
		buckets:         make(map[string]*geExchangeBucket),
		rate:            geExchangeRatePerSecond,
		burst:           geExchangeBurst,
		maxEntries:      geExchangeLimiterMaxEntries,
		maxAge:          geExchangeLimiterMaxAge,
		nowFunc:         time.Now,
		cleanupInterval: geExchangeCleanupInterval,
	}
}

// Allow checks whether the given client IP is within the rate limit.
// Returns (allowed bool, retryAfterSeconds int).
// IPv6 addresses are grouped by /64; IPv4 and IPv4-mapped IPv6 addresses
// use their canonical IPv4 string. When the limiter is at capacity
// (maxEntries), bounded clock probes evict only refilled or stale entries;
// if none qualify, new keys share a bounded overflow bucket rather than
// failing closed or passing unlimited while memory stays bounded.
func (l *geExchangeRateLimiter) Allow(clientIP string) (bool, int) {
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
			limit := min(geExchangeEvictProbes, len(l.buckets))
			for range limit {
				oldest := l.order.Back()
				if oldest == nil {
					break
				}
				ob, ok := oldest.Value.(*geExchangeBucket)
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
		nb := &geExchangeBucket{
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

// isRefilledLocked reports whether b has refilled to full burst at now.
// Dropping a fully refilled bucket changes no admission decision for any
// timestamp >= now. Caller holds l.mu.
func (l *geExchangeRateLimiter) isRefilledLocked(b *geExchangeBucket, now time.Time) bool {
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
func (l *geExchangeRateLimiter) allowOverflowLocked(now time.Time) (bool, int) {
	rate := l.overflowRate
	if rate <= 0 {
		rate = l.rate * geExchangeOverflowRateMultiplier
	}
	burst := l.overflowBurst
	if burst <= 0 {
		burst = l.burst * geExchangeOverflowBurstMultiplier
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
func (l *geExchangeRateLimiter) Cleanup(now time.Time) {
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

// Len returns the number of tracked IPs (for testing).
func (l *geExchangeRateLimiter) Len() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.buckets)
}

// StartCleanup runs the background cleanup goroutine. It exits when ctx is
// cancelled. Call this once during server startup.
func (l *geExchangeRateLimiter) StartCleanup(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(l.cleanupInterval)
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
