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

// Package apiratelimit implements per-replica in-memory continuous token-bucket
// rate limiting for Hub HTTP API requests (/api/v1/*) at project and Hub-wide
// scopes (ptone/scion#302, ptone/scion#13348).
package apiratelimit

import (
	"container/list"
	"math"
	"sync"
	"time"
)

const (
	// ScopeHub identifies a Hub-wide API rate limit refusal.
	ScopeHub = "hub"
	// ScopeProject identifies a per-project API rate limit refusal.
	ScopeProject = "project"

	// LimitHub is the structured limit identifier for Hub-wide API refusals.
	LimitHub = "hub_api_requests_per_minute"
	// LimitProject is the structured limit identifier for per-project API refusals.
	LimitProject = "project_api_requests_per_minute"

	// DefaultMaxProjectEntries bounds the per-project token-bucket table to O(1)
	// memory under high project cardinality.
	DefaultMaxProjectEntries = 10000

	// DefaultIdleTTL is how long an untouched per-project bucket is retained
	// before becoming eligible for LRU eviction.
	DefaultIdleTTL = 10 * time.Minute

	defaultEvictProbes = 8

	// Overflow bucket sizing matches pkg/hub/ip_ratelimit.go and
	// pkg/hub/trigger/ratelimit.go: when all probed LRU-tail entries are active,
	// new projects share a bounded overflow bucket rather than failing closed
	// or passing unlimited.
	defaultOverflowRateMultiplier  = 25.0
	defaultOverflowBurstMultiplier = 10

	refillEpsilon = 1e-9
)

// Config holds the resolved runtime API rate-limit settings for a Hub replica.
// Zero (or negative) values mean unlimited for that scope (except burst, where
// zero defaults to the effective requests-per-minute value).
type Config struct {
	HubRequestsPerMinute            int
	HubBurst                        int
	DefaultProjectRequestsPerMinute int
	DefaultProjectBurst             int
	MaxProjectRequestsPerMinute     int
}

// EffectiveHubLimit returns the effective (requestsPerMinute, burst) for the
// Hub-wide bucket. Both are 0 when Hub-wide rate limiting is disabled.
func (c Config) EffectiveHubLimit() (rpm, burst int) {
	if c.HubRequestsPerMinute <= 0 {
		return 0, 0
	}
	rpm = c.HubRequestsPerMinute
	burst = c.HubBurst
	if burst <= 0 {
		burst = rpm
	}
	if burst < 1 {
		burst = 1
	}
	return rpm, burst
}

// EffectiveDefaultProjectLimit returns the effective (requestsPerMinute, burst)
// for a project using the Hub default, applying the ceiling consistency rule:
// when MaxProjectRequestsPerMinute > 0, the effective project RPM is clamped
// to MaxProjectRequestsPerMinute even if DefaultProjectRequestsPerMinute == 0.
func (c Config) EffectiveDefaultProjectLimit() (rpm, burst int) {
	if c.MaxProjectRequestsPerMinute > 0 {
		if c.DefaultProjectRequestsPerMinute <= 0 || c.DefaultProjectRequestsPerMinute > c.MaxProjectRequestsPerMinute {
			rpm = c.MaxProjectRequestsPerMinute
		} else {
			rpm = c.DefaultProjectRequestsPerMinute
		}
	} else {
		if c.DefaultProjectRequestsPerMinute <= 0 {
			return 0, 0
		}
		rpm = c.DefaultProjectRequestsPerMinute
	}
	burst = c.DefaultProjectBurst
	if burst <= 0 {
		burst = rpm
	}
	if burst < 1 {
		burst = 1
	}
	return rpm, burst
}

// Result is the outcome of a synchronous rate-limit evaluation.
type Result struct {
	Allowed           bool
	Scope             string // ScopeProject or ScopeHub (empty when Allowed)
	ScopeID           string // project UUID for ScopeProject; empty for ScopeHub
	Limit             string // LimitProject or LimitHub (empty when Allowed)
	RequestsPerMinute int
	Burst             int
	RetryAfterSeconds int
}

type tokenBucket struct {
	init      bool
	tokens    float64
	lastCheck time.Time
}

func (b *tokenBucket) refill(now time.Time, rate, capacity float64) {
	if !b.init {
		b.tokens = capacity
		b.lastCheck = now
		b.init = true
		return
	}
	elapsed := now.Sub(b.lastCheck).Seconds()
	if elapsed > 0 {
		b.tokens += elapsed * rate
		if b.tokens > capacity {
			b.tokens = capacity
		}
		b.lastCheck = now
	}
}

type projectBucket struct {
	key       string
	tokens    float64
	lastCheck time.Time
	elem      *list.Element
}

// Option configures a Limiter at construction time.
type Option func(*Limiter)

// WithClock overrides the clock used for token refill and idle expiry.
func WithClock(now func() time.Time) Option {
	return func(l *Limiter) {
		if now != nil {
			l.now = now
		}
	}
}

// WithMaxProjectEntries overrides the bounded per-project map size.
func WithMaxProjectEntries(n int) Option {
	return func(l *Limiter) {
		l.maxEntries = n
	}
}

// WithIdleTTL overrides the idle expiration duration for per-project buckets.
func WithIdleTTL(d time.Duration) Option {
	return func(l *Limiter) {
		if d > 0 {
			l.idleTTL = d
		}
	}
}

// WithOverflowMultipliers overrides the shared overflow bucket rate and burst
// multipliers relative to the per-project bucket (useful for deterministic
// saturation tests).
func WithOverflowMultipliers(rateMult float64, burstMult int) Option {
	return func(l *Limiter) {
		if rateMult > 0 {
			l.overflowRateMult = rateMult
		}
		if burstMult > 0 {
			l.overflowBurstMult = burstMult
		}
	}
}

// Limiter enforces Hub-wide and per-project continuous token-bucket rate limits
// in memory with atomic two-scope evaluation. Safe for concurrent use.
type Limiter struct {
	mu                sync.Mutex
	cfg               Config
	hub               tokenBucket
	projects          map[string]*projectBucket
	order             list.List // front = MRU, back = LRU
	overflow          tokenBucket
	maxEntries        int
	idleTTL           time.Duration
	overflowRateMult  float64
	overflowBurstMult int
	now               func() time.Time
}

// NewLimiter creates a Limiter with the initial Config and optional overrides.
func NewLimiter(cfg Config, opts ...Option) *Limiter {
	l := &Limiter{
		cfg:               cfg,
		projects:          make(map[string]*projectBucket),
		maxEntries:        DefaultMaxProjectEntries,
		idleTTL:           DefaultIdleTTL,
		overflowRateMult:  defaultOverflowRateMultiplier,
		overflowBurstMult: defaultOverflowBurstMultiplier,
		now:               time.Now,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(l)
		}
	}
	return l
}

// Config returns a copy of the currently active Config.
func (l *Limiter) Config() Config {
	if l == nil {
		return Config{}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.cfg
}

// UpdateConfig hot-reloads the limiter configuration in place. Existing
// buckets are refilled at the old rate up to now and clamped to the new
// capacity rather than reset to full burst.
func (l *Limiter) UpdateConfig(next Config) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	now := l.now()

	oldHubRPM, oldHubBurst := l.cfg.EffectiveHubLimit()
	newHubRPM, newHubBurst := next.EffectiveHubLimit()
	if newHubRPM <= 0 {
		l.hub = tokenBucket{}
	} else if oldHubRPM > 0 && l.hub.init {
		l.hub.refill(now, float64(oldHubRPM)/60.0, float64(oldHubBurst))
		if newCap := float64(newHubBurst); l.hub.tokens > newCap {
			l.hub.tokens = newCap
		}
	}

	oldProjRPM, oldProjBurst := l.cfg.EffectiveDefaultProjectLimit()
	newProjRPM, newProjBurst := next.EffectiveDefaultProjectLimit()
	if newProjRPM <= 0 {
		// Clearing project limits drops tracked project state so re-enabling
		// starts cleanly with fresh capacity.
		clear(l.projects)
		l.order.Init()
		l.overflow = tokenBucket{}
	} else if oldProjRPM > 0 {
		oldRate := float64(oldProjRPM) / 60.0
		oldCap := float64(oldProjBurst)
		newCap := float64(newProjBurst)
		for _, b := range l.projects {
			elapsed := now.Sub(b.lastCheck).Seconds()
			if elapsed > 0 {
				b.tokens += elapsed * oldRate
				if b.tokens > oldCap {
					b.tokens = oldCap
				}
				b.lastCheck = now
			}
			if b.tokens > newCap {
				b.tokens = newCap
			}
		}
		if l.overflow.init {
			oldOverRate := oldRate * l.overflowRateMult
			oldOverCap := math.Max(1, float64(oldProjBurst*l.overflowBurstMult))
			newOverCap := math.Max(1, float64(newProjBurst*l.overflowBurstMult))
			l.overflow.refill(now, oldOverRate, oldOverCap)
			if l.overflow.tokens > newOverCap {
				l.overflow.tokens = newOverCap
			}
		}
	}

	l.cfg = next
}

// Allow atomically evaluates applicable project and Hub-wide buckets at a
// single timestamp. On refusal, no token is deducted from any bucket.
// Precedence: project scope is evaluated before Hub scope so a noisy neighbor
// cannot drain the Hub bucket with rejected traffic.
func (l *Limiter) Allow(projectID string) Result {
	if l == nil {
		return Result{Allowed: true}
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	hubRPM, hubBurst := l.cfg.EffectiveHubLimit()
	projRPM, projBurst := l.cfg.EffectiveDefaultProjectLimit()
	checkProj := projectID != "" && projRPM > 0
	checkHub := hubRPM > 0

	if !checkProj && !checkHub {
		return Result{Allowed: true}
	}

	now := l.now()

	// Phase 1: check project bucket (if applicable) without deducting tokens.
	type projTarget int
	const (
		projNone projTarget = iota
		projExisting
		projNew
		projOverflow
	)
	var target projTarget
	var existing *projectBucket

	if checkProj {
		projRate := float64(projRPM) / 60.0
		projCap := float64(projBurst)

		if b, ok := l.projects[projectID]; ok {
			elapsed := now.Sub(b.lastCheck).Seconds()
			if elapsed > 0 {
				b.tokens += elapsed * projRate
				if b.tokens > projCap {
					b.tokens = projCap
				}
				b.lastCheck = now
			}
			if b.tokens < 1.0 {
				return Result{
					Allowed:           false,
					Scope:             ScopeProject,
					ScopeID:           projectID,
					Limit:             LimitProject,
					RequestsPerMinute: projRPM,
					Burst:             projBurst,
					RetryAfterSeconds: retryAfterSeconds(b.tokens, projRate),
				}
			}
			target = projExisting
			existing = b
		} else if l.ensureProjectSlotLocked(now, projRate, projCap) {
			// Fresh bucket has projCap >= 1 tokens, so project allows.
			target = projNew
		} else {
			overRate := projRate * l.overflowRateMult
			overCap := math.Max(1, float64(projBurst*l.overflowBurstMult))
			l.overflow.refill(now, overRate, overCap)
			if l.overflow.tokens < 1.0 {
				return Result{
					Allowed:           false,
					Scope:             ScopeProject,
					ScopeID:           projectID,
					Limit:             LimitProject,
					RequestsPerMinute: projRPM,
					Burst:             projBurst,
					RetryAfterSeconds: retryAfterSeconds(l.overflow.tokens, overRate),
				}
			}
			target = projOverflow
		}
	}

	// Phase 2: check Hub-wide bucket (if applicable) without deducting tokens.
	if checkHub {
		hubRate := float64(hubRPM) / 60.0
		hubCap := float64(hubBurst)
		l.hub.refill(now, hubRate, hubCap)
		if l.hub.tokens < 1.0 {
			return Result{
				Allowed:           false,
				Scope:             ScopeHub,
				Limit:             LimitHub,
				RequestsPerMinute: hubRPM,
				Burst:             hubBurst,
				RetryAfterSeconds: retryAfterSeconds(l.hub.tokens, hubRate),
			}
		}
	}

	// Phase 3: both scopes allow — commit token deductions atomically.
	switch target {
	case projExisting:
		existing.tokens -= 1.0
		if existing.elem != nil {
			l.order.MoveToFront(existing.elem)
		}
	case projNew:
		nb := &projectBucket{
			key:       projectID,
			tokens:    float64(projBurst) - 1.0,
			lastCheck: now,
		}
		nb.elem = l.order.PushFront(nb)
		l.projects[projectID] = nb
	case projOverflow:
		l.overflow.tokens -= 1.0
	}

	if checkHub {
		l.hub.tokens -= 1.0
	}

	return Result{Allowed: true}
}

// TrackedProjects returns the current number of entries in the per-project
// bucket map. Primarily for observability and testing.
func (l *Limiter) TrackedProjects() int {
	if l == nil {
		return 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.projects)
}

// ensureProjectSlotLocked checks whether a new project entry can be inserted
// into l.projects, performing bounded clock/second-chance LRU eviction probes
// when at capacity. Returns true when len(l.projects) < l.maxEntries.
func (l *Limiter) ensureProjectSlotLocked(now time.Time, projRate, projCap float64) bool {
	if l.maxEntries <= 0 {
		return false
	}
	if len(l.projects) < l.maxEntries {
		return true
	}
	cutoff := now.Add(-l.idleTTL)
	probes := min(defaultEvictProbes, len(l.projects))
	for range probes {
		oldest := l.order.Back()
		if oldest == nil {
			break
		}
		ob, ok := oldest.Value.(*projectBucket)
		if !ok {
			l.order.Remove(oldest)
			continue
		}
		elapsed := now.Sub(ob.lastCheck).Seconds()
		refilled := ob.tokens >= projCap-refillEpsilon || (elapsed > 0 && ob.tokens+elapsed*projRate >= projCap-refillEpsilon)
		if ob.lastCheck.Before(cutoff) || refilled {
			l.order.Remove(oldest)
			delete(l.projects, ob.key)
			return true
		}
		l.order.MoveToFront(oldest)
	}
	return len(l.projects) < l.maxEntries
}

func retryAfterSeconds(tokens, rate float64) int {
	if rate <= 0 {
		return 1
	}
	deficit := 1.0 - tokens
	secs := int(math.Ceil(deficit / rate))
	if secs < 1 {
		secs = 1
	}
	return secs
}
