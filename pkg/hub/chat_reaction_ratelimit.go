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
	"math"
	"net/http"
	"strconv"
	"time"
)

const (
	// reactionWriteRatePerSecond and reactionWriteBurst implement the per-actor
	// reaction write budget (60 writes per minute, design §3.2) as an
	// in-process token bucket per replica.
	reactionWriteRatePerSecond = 1.0
	reactionWriteBurst         = 60.0
)

// newReactionWriteLimiter creates the default per-actor reaction write limiter
// using the production wall clock.
func newReactionWriteLimiter() *keysRateLimiter {
	return newKeysRateLimiter(reactionWriteRatePerSecond, reactionWriteBurst)
}

// newReactionWriteLimiterWithClock creates a per-actor reaction write limiter
// backed by an injectable clock for deterministic unit/handler tests.
func newReactionWriteLimiterWithClock(now func() time.Time) *keysRateLimiter {
	return newKeysRateLimiterWithClock(reactionWriteRatePerSecond, reactionWriteBurst, now)
}

// reactionWriteRateLimitKey builds the composite bucket key for any actor kind
// ("user", "agent", etc.) so human and agent principals never share a bucket.
func reactionWriteRateLimitKey(actorKind, actorID string) string {
	return actorKind + ":" + actorID
}

// allowReactionWrite consumes one write token for (actorKind, actorID).
// A nil limiter allows everything (matching keysRateLimiter's nil-safety).
func (s *Server) allowReactionWrite(actorKind, actorID string) (bool, time.Duration) {
	if s == nil || s.reactionWriteLimiter == nil {
		return true, 0
	}
	return s.reactionWriteLimiter.Allow(reactionWriteRateLimitKey(actorKind, actorID))
}

// enforceReactionWriteRateLimit enforces the per-actor reaction write rate
// limit and writes 429 rate_limited with Retry-After when exceeded.
func (s *Server) enforceReactionWriteRateLimit(w http.ResponseWriter, actorKind, actorID string) bool {
	allowed, retryAfter := s.allowReactionWrite(actorKind, actorID)
	if allowed {
		return true
	}
	secs := int(math.Ceil(retryAfter.Seconds()))
	if secs < 1 {
		secs = 1
	}
	w.Header().Set("Retry-After", strconv.Itoa(secs))
	writeError(w, http.StatusTooManyRequests, ErrCodeRateLimited,
		"too many reaction writes; try again shortly", nil)
	return false
}
