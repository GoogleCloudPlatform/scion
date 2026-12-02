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
	"fmt"
	"math"
	"net/http"
	"sort"
	"strconv"
	"sync"
	"time"
)

// Per-user guard for GET /api/v1/chat/dms (#10481).
//
// Listing DMs runs batched conversation, latest-message, peer, and read-state
// queries; on a SQLite hub a misbehaving or looping client polling /chat/dms
// repeatedly can saturate the database and stall unrelated writes (heartbeats,
// status updates, project reads). This limiter applies both a per-user token
// bucket (sustained rate + short burst) and a per-user in-flight concurrency
// cap before handleChatDMs touches the store.
const (
	// chatDMsRatePerMinute is the sustained GET /api/v1/chat/dms allowance per
	// user (1 req/s, well above normal active usage of ~27/min while stopping
	// runaway refetch loops).
	chatDMsRatePerMinute = 60

	// chatDMsBurst is the token bucket capacity per user, allowing short
	// startup or navigation bursts without false positives.
	chatDMsBurst = 20

	// chatDMsMaxInFlightPerUser caps concurrent handleChatDMs executions per
	// user so one client cannot pile up parallel latestMessagesPerGroup queries,
	// while still accommodating normal multi-tab/multi-device SSE fan-out.
	chatDMsMaxInFlightPerUser = 4

	// chatDMsLimiterIdleTTL is how long an untouched bucket is kept before
	// being evicted.
	chatDMsLimiterIdleTTL = 10 * time.Minute

	// chatDMsLimiterMaxBuckets caps the tracked users so the map cannot grow
	// without bound.
	chatDMsLimiterMaxBuckets = 10000
)

type chatDMsBucket struct {
	tokens     float64
	lastRefill time.Time
	lastSeen   time.Time
	inFlight   int
}

type chatDMsDecision struct {
	Allowed    bool
	RetryAfter time.Duration
	Reason     string
}

// chatDMsLimiter is a per-user token-bucket and concurrency limiter for
// GET /api/v1/chat/dms. It is safe for concurrent use.
type chatDMsLimiter struct {
	mu            sync.Mutex
	buckets       map[string]*chatDMsBucket
	lastSweep     time.Time
	ratePerMinute float64
	burst         float64
	maxInFlight   int
	now           func() time.Time
}

func newChatDMsLimiter() *chatDMsLimiter {
	return newChatDMsLimiterWithParams(chatDMsRatePerMinute, chatDMsBurst, chatDMsMaxInFlightPerUser, time.Now)
}

func newChatDMsLimiterWithParams(ratePerMinute, burst float64, maxInFlight int, now func() time.Time) *chatDMsLimiter {
	if now == nil {
		now = time.Now
	}
	return &chatDMsLimiter{
		buckets:       make(map[string]*chatDMsBucket),
		lastSweep:     now(),
		ratePerMinute: ratePerMinute,
		burst:         burst,
		maxInFlight:   maxInFlight,
		now:           now,
	}
}

// Acquire checks both the per-user in-flight concurrency cap and token bucket.
// When allowed, the caller must invoke the returned release function when the
// request finishes. A nil limiter allows everything (matching chatSendLimiter).
func (l *chatDMsLimiter) Acquire(userID string) (func(), chatDMsDecision) {
	if l == nil || userID == "" {
		return func() {}, chatDMsDecision{Allowed: true}
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	now := l.now()
	l.sweepLocked(now)

	b := l.refillLocked(userID, now)
	if l.maxInFlight > 0 && b.inFlight >= l.maxInFlight {
		return func() {}, chatDMsDecision{
			Allowed:    false,
			RetryAfter: time.Second,
			Reason:     "concurrency",
		}
	}
	if l.ratePerMinute > 0 && b.tokens < 1 {
		wait := time.Duration((1 - b.tokens) / (l.ratePerMinute / 60) * float64(time.Second))
		if wait < time.Second {
			wait = time.Second
		}
		return func() {}, chatDMsDecision{
			Allowed:    false,
			RetryAfter: wait,
			Reason:     "rate",
		}
	}

	if l.ratePerMinute > 0 {
		b.tokens--
	}
	b.inFlight++

	var once sync.Once
	release := func() {
		once.Do(func() {
			l.mu.Lock()
			defer l.mu.Unlock()
			if b.inFlight > 0 {
				b.inFlight--
			}
			b.lastSeen = l.now()
		})
	}
	return release, chatDMsDecision{Allowed: true}
}

func (l *chatDMsLimiter) refillLocked(userID string, now time.Time) *chatDMsBucket {
	capacity := math.Max(1, l.burst)
	b, ok := l.buckets[userID]
	if !ok {
		b = &chatDMsBucket{tokens: capacity, lastRefill: now, lastSeen: now}
		l.buckets[userID] = b
		return b
	}
	if l.ratePerMinute > 0 {
		elapsed := now.Sub(b.lastRefill).Seconds()
		if elapsed > 0 {
			b.tokens = math.Min(capacity, b.tokens+elapsed*l.ratePerMinute/60)
		}
	}
	b.lastRefill = now
	b.lastSeen = now
	return b
}

func (l *chatDMsLimiter) sweepLocked(now time.Time) {
	atCap := len(l.buckets) >= chatDMsLimiterMaxBuckets
	if !atCap && now.Sub(l.lastSweep) < chatDMsLimiterIdleTTL {
		return
	}
	l.lastSweep = now

	for k, b := range l.buckets {
		if b.inFlight == 0 && now.Sub(b.lastSeen) >= chatDMsLimiterIdleTTL {
			delete(l.buckets, k)
		}
	}
	if len(l.buckets) < chatDMsLimiterMaxBuckets {
		return
	}

	keys := make([]string, 0, len(l.buckets))
	for k, b := range l.buckets {
		if b.inFlight == 0 {
			keys = append(keys, k)
		}
	}
	sort.Slice(keys, func(i, j int) bool {
		return l.buckets[keys[i]].lastSeen.Before(l.buckets[keys[j]].lastSeen)
	})
	for _, k := range keys[:len(keys)/2] {
		delete(l.buckets, k)
	}
}

// allowChatDMs enforces the per-user rate and concurrency guard for
// GET /api/v1/chat/dms. On rejection it writes 429 with Retry-After and returns
// false so the caller stops before querying the store.
func (s *Server) allowChatDMs(w http.ResponseWriter, userID string) (func(), bool) {
	release, decision := s.chatDMsLimiter.Acquire(userID)
	if decision.Allowed {
		return release, true
	}

	seconds := int(math.Ceil(decision.RetryAfter.Seconds()))
	if seconds < 1 {
		seconds = 1
	}
	w.Header().Set("Retry-After", strconv.Itoa(seconds))
	msg := fmt.Sprintf("DM list rate limit exceeded; retry in %ds", seconds)
	if decision.Reason == "concurrency" {
		msg = fmt.Sprintf("too many concurrent DM list requests; retry in %ds", seconds)
	}
	writeError(w, http.StatusTooManyRequests, ErrCodeRateLimited, msg, nil)
	return nil, false
}
