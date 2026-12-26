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

package presence

import (
	"sync"
	"time"
)

const (
	// DefaultRateBurst is the per-user burst capacity for presence writes.
	DefaultRateBurst = 10
	// DefaultRateInterval is the sustained refill interval (1 req / 5 s per user).
	DefaultRateInterval = 5 * time.Second
	// rateEvictAfter bounds in-memory map size by pruning idle buckets.
	rateEvictAfter = 15 * time.Minute
)

type rateBucket struct {
	tokens   float64
	lastFill time.Time
}

// UserRateLimiter enforces a per-user token bucket on presence write routes
// (SEC-6).
type UserRateLimiter struct {
	mu       sync.Mutex
	burst    float64
	perSec   float64
	buckets  map[string]*rateBucket
	lastPrun time.Time
}

// NewUserRateLimiter creates a per-user token-bucket limiter.
func NewUserRateLimiter(burst int, refillInterval time.Duration) *UserRateLimiter {
	if burst <= 0 {
		burst = DefaultRateBurst
	}
	if refillInterval <= 0 {
		refillInterval = DefaultRateInterval
	}
	return &UserRateLimiter{
		burst:   float64(burst),
		perSec:  1.0 / refillInterval.Seconds(),
		buckets: make(map[string]*rateBucket),
	}
}

// Allow reports whether userID is permitted to perform a presence write at now.
// When denied, retryAfter gives a positive duration until the next token.
func (l *UserRateLimiter) Allow(userID string, now time.Time) (allowed bool, retryAfter time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if now.Sub(l.lastPrun) > rateEvictAfter {
		for k, b := range l.buckets {
			if now.Sub(b.lastFill) > rateEvictAfter {
				delete(l.buckets, k)
			}
		}
		l.lastPrun = now
	}

	b, ok := l.buckets[userID]
	if !ok {
		l.buckets[userID] = &rateBucket{
			tokens:   l.burst - 1.0,
			lastFill: now,
		}
		return true, 0
	}

	elapsed := now.Sub(b.lastFill).Seconds()
	if elapsed > 0 {
		b.tokens += elapsed * l.perSec
		if b.tokens > l.burst {
			b.tokens = l.burst
		}
		b.lastFill = now
	}

	if b.tokens >= 1.0 {
		b.tokens -= 1.0
		return true, 0
	}

	need := 1.0 - b.tokens
	waitSec := need / l.perSec
	retry := time.Duration(waitSec * float64(time.Second))
	if retry < time.Second {
		retry = time.Second
	}
	return false, retry
}
