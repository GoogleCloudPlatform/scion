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
	"context"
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

	// DefaultProjectConfigCacheTTL is how long a project's rate-limit override
	// annotations (or negative "inherit Hub default" entry) are cached in memory
	// before refreshing from the store (ptone/scion#302 §3.4).
	DefaultProjectConfigCacheTTL = 30 * time.Second

	// DefaultProjectConfigCacheMaxEntries bounds the per-project config cache
	// to O(1) memory under high project cardinality.
	DefaultProjectConfigCacheMaxEntries = 10000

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

// ProjectRateConfig holds a project's stored API rate-limit override
// annotations (loaded on cache miss).
type ProjectRateConfig struct {
	// CanonicalID is the project's canonical UUID when resolved by the loader
	// (for example, when a request addressed a project by bare slug). When
	// non-empty, it keys the per-project token bucket and is reported as
	// scopeId in 429 details so UUID, {uuid}__{slug}, bare slug, and
	// AgentIdentity requests share one bucket and override.
	CanonicalID string
	// HasRPM reports whether the project explicitly configured
	// api-rate-limit-requests-per-minute. When false, the project inherits
	// the Hub's default_project_requests_per_minute.
	HasRPM bool
	// RPM is the project's configured requests-per-minute when HasRPM is true.
	// 0 with HasRPM==true means explicit unlimited (still clamped by Hub
	// MaxProjectRequestsPerMinute when > 0).
	RPM int
	// HasBurst reports whether the project explicitly configured
	// api-rate-limit-burst.
	HasBurst bool
	// Burst is the project's configured burst when HasBurst is true.
	// 0 means default to effective project RPM.
	Burst int
}

// ProjectConfigLoader fetches a project's stored rate-limit override config on
// cache miss. Returning a zero ProjectRateConfig with nil error caches a
// negative "inherit Hub default" entry for the cache TTL. Returning a non-nil
// error falls back to Hub defaults without caching the error.
type ProjectConfigLoader func(ctx context.Context, projectID string) (ProjectRateConfig, error)

// EffectiveDefaultProjectLimit returns the effective (requestsPerMinute, burst)
// for a project using the Hub default, applying the ceiling consistency rule:
// when MaxProjectRequestsPerMinute > 0, the effective project RPM is clamped
// to MaxProjectRequestsPerMinute even if DefaultProjectRequestsPerMinute == 0.
func (c Config) EffectiveDefaultProjectLimit() (rpm, burst int) {
	return c.EffectiveProjectLimit(ProjectRateConfig{})
}

// EffectiveProjectLimit computes the effective (requestsPerMinute, burst) for
// a project given its stored ProjectRateConfig override and the Hub Config.
//
// Precedence & ceiling rules (§3.6B, §3.6C):
//   - Absent override (HasRPM == false) inherits DefaultProjectRequestsPerMinute.
//   - Explicit RPM == 0 means unlimited unless MaxProjectRequestsPerMinute > 0.
//   - When MaxProjectRequestsPerMinute > 0, effective RPM is clamped to
//     min(projectRPM, MaxProjectRequestsPerMinute) (treating unlimited as +inf),
//     so lowering the Hub ceiling takes effect immediately without migrating
//     existing project annotations.
//   - When RPM > 0: explicit Burst > 0 is used; explicit Burst == 0 defaults to
//     effective RPM; absent Burst inherits DefaultProjectBurst if > 0, else RPM.
func (c Config) EffectiveProjectLimit(override ProjectRateConfig) (rpm, burst int) {
	explicitUnlimited := false
	rawRPM := 0
	if override.HasRPM {
		if override.RPM <= 0 {
			explicitUnlimited = true
		} else {
			rawRPM = override.RPM
		}
	} else {
		if c.DefaultProjectRequestsPerMinute <= 0 {
			explicitUnlimited = true
		} else {
			rawRPM = c.DefaultProjectRequestsPerMinute
		}
	}

	if c.MaxProjectRequestsPerMinute > 0 {
		if explicitUnlimited || rawRPM > c.MaxProjectRequestsPerMinute {
			rpm = c.MaxProjectRequestsPerMinute
		} else {
			rpm = rawRPM
		}
	} else {
		if explicitUnlimited {
			return 0, 0
		}
		rpm = rawRPM
	}

	if override.HasBurst {
		if override.Burst > 0 {
			burst = override.Burst
		} else {
			burst = rpm
		}
	} else if c.DefaultProjectBurst > 0 {
		burst = c.DefaultProjectBurst
	} else {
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
	key              string
	tokens           float64
	lastCheck        time.Time
	lastRate         float64
	lastCap          float64
	hasRPMOverride   bool
	hasBurstOverride bool
	elem             *list.Element
}

type projectConfigCacheEntry struct {
	key       string
	cfg       ProjectRateConfig
	fetchedAt time.Time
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

// WithProjectConfigLoader installs the store-backed loader used on project
// rate-config cache misses.
func WithProjectConfigLoader(fn ProjectConfigLoader) Option {
	return func(l *Limiter) {
		l.projectConfigLoader = fn
	}
}

// WithProjectConfigCacheTTL overrides the TTL for cached per-project rate
// configurations (default 30s).
func WithProjectConfigCacheTTL(d time.Duration) Option {
	return func(l *Limiter) {
		if d > 0 {
			l.cfgCacheTTL = d
		}
	}
}

// WithProjectConfigCacheMaxEntries overrides the maximum number of entries in
// the per-project rate configuration cache (default 10000).
func WithProjectConfigCacheMaxEntries(n int) Option {
	return func(l *Limiter) {
		if n > 0 {
			l.cfgCacheMaxEntries = n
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

	projectConfigLoader ProjectConfigLoader
	cfgCacheMu          sync.Mutex
	cfgCache            map[string]*projectConfigCacheEntry
	cfgCacheOrder       list.List // front = MRU, back = LRU
	cfgAliases          map[string]map[string]struct{}
	cfgCacheGen         uint64
	cfgCacheTTL         time.Duration
	cfgCacheMaxEntries  int
}

// NewLimiter creates a Limiter with the initial Config and optional overrides.
func NewLimiter(cfg Config, opts ...Option) *Limiter {
	l := &Limiter{
		cfg:                cfg,
		projects:           make(map[string]*projectBucket),
		maxEntries:         DefaultMaxProjectEntries,
		idleTTL:            DefaultIdleTTL,
		overflowRateMult:   defaultOverflowRateMultiplier,
		overflowBurstMult:  defaultOverflowBurstMultiplier,
		now:                time.Now,
		cfgCache:           make(map[string]*projectConfigCacheEntry),
		cfgAliases:         make(map[string]map[string]struct{}),
		cfgCacheTTL:        DefaultProjectConfigCacheTTL,
		cfgCacheMaxEntries: DefaultProjectConfigCacheMaxEntries,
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
	if newProjRPM <= 0 && l.projectConfigLoader == nil {
		// Clearing project limits when no per-project overrides are loaded
		// drops tracked project state so re-enabling starts cleanly.
		clear(l.projects)
		l.order.Init()
		l.overflow = tokenBucket{}
	} else {
		newDefaultRate := float64(newProjRPM) / 60.0
		newDefaultCap := float64(newProjBurst)
		for key, b := range l.projects {
			rate := b.lastRate
			capVal := b.lastCap
			if rate <= 0 && oldProjRPM > 0 {
				rate = float64(oldProjRPM) / 60.0
			}
			if capVal <= 0 && oldProjBurst > 0 {
				capVal = float64(oldProjBurst)
			}
			elapsed := now.Sub(b.lastCheck).Seconds()
			if elapsed > 0 && rate > 0 {
				b.tokens += elapsed * rate
				if capVal > 0 && b.tokens > capVal {
					b.tokens = capVal
				}
				b.lastCheck = now
			}
			if !b.hasRPMOverride {
				if newProjRPM <= 0 {
					if b.elem != nil {
						l.order.Remove(b.elem)
					}
					delete(l.projects, key)
					continue
				}
				b.lastRate = newDefaultRate
				if !b.hasBurstOverride {
					if b.tokens > newDefaultCap {
						b.tokens = newDefaultCap
					}
					b.lastCap = newDefaultCap
				}
			} else if next.MaxProjectRequestsPerMinute > 0 {
				maxRate := float64(next.MaxProjectRequestsPerMinute) / 60.0
				if b.lastRate > maxRate {
					b.lastRate = maxRate
				}
				if !b.hasBurstOverride && next.DefaultProjectBurst <= 0 {
					maxCap := float64(next.MaxProjectRequestsPerMinute)
					if b.tokens > maxCap {
						b.tokens = maxCap
					}
					if b.lastCap > maxCap {
						b.lastCap = maxCap
					}
				}
			}
		}
		if newProjRPM <= 0 {
			l.overflow = tokenBucket{}
		} else if oldProjRPM > 0 && l.overflow.init {
			oldOverRate := (float64(oldProjRPM) / 60.0) * l.overflowRateMult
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

func (l *Limiter) addCfgCacheAliasLocked(key, canonicalID string) {
	if canonicalID == "" || canonicalID == key {
		return
	}
	set, ok := l.cfgAliases[canonicalID]
	if !ok {
		set = make(map[string]struct{})
		l.cfgAliases[canonicalID] = set
	}
	set[key] = struct{}{}
}

func (l *Limiter) removeCfgCacheEntryLocked(entry *projectConfigCacheEntry) {
	if entry == nil {
		return
	}
	if entry.elem != nil {
		l.cfgCacheOrder.Remove(entry.elem)
		entry.elem = nil
	}
	delete(l.cfgCache, entry.key)
	if cid := entry.cfg.CanonicalID; cid != "" && cid != entry.key {
		if set, ok := l.cfgAliases[cid]; ok {
			delete(set, entry.key)
			if len(set) == 0 {
				delete(l.cfgAliases, cid)
			}
		}
	}
}

// InvalidateProject evicts projectID (and any slug/alias entries that resolved
// to projectID) from the in-memory project rate-config cache so the next
// request immediately reloads stored annotations from the store. Bumps the
// cache invalidation generation so an in-flight load that started before
// invalidation cannot repopulate stale data. Existing token-bucket state is
// preserved (clamped in place on next evaluation) so saving settings cannot be
// abused to reset a drained bucket.
func (l *Limiter) InvalidateProject(projectID string) {
	if l == nil || projectID == "" {
		return
	}
	l.cfgCacheMu.Lock()
	l.cfgCacheGen++
	if entry, ok := l.cfgCache[projectID]; ok {
		l.removeCfgCacheEntryLocked(entry)
	}
	if aliases, ok := l.cfgAliases[projectID]; ok {
		keys := make([]string, 0, len(aliases))
		for k := range aliases {
			keys = append(keys, k)
		}
		for _, k := range keys {
			l.removeCfgCacheEntryLocked(l.cfgCache[k])
		}
		delete(l.cfgAliases, projectID)
	}
	l.cfgCacheMu.Unlock()
}

// ForgetProject removes projectID (and any cached aliases resolving to it)
// from both the project rate-config cache and the active per-project
// token-bucket table (used on project deletion).
func (l *Limiter) ForgetProject(projectID string) {
	if l == nil || projectID == "" {
		return
	}
	l.InvalidateProject(projectID)
	l.mu.Lock()
	if b, ok := l.projects[projectID]; ok {
		if b.elem != nil {
			l.order.Remove(b.elem)
		}
		delete(l.projects, projectID)
	}
	l.mu.Unlock()
}

func (l *Limiter) getProjectOverride(ctx context.Context, projectID string) ProjectRateConfig {
	if l.projectConfigLoader == nil || projectID == "" {
		return ProjectRateConfig{}
	}
	now := l.now()
	l.cfgCacheMu.Lock()
	if entry, ok := l.cfgCache[projectID]; ok {
		if now.Sub(entry.fetchedAt) < l.cfgCacheTTL {
			if entry.elem != nil {
				l.cfgCacheOrder.MoveToFront(entry.elem)
			}
			cfg := entry.cfg
			l.cfgCacheMu.Unlock()
			return cfg
		}
		l.removeCfgCacheEntryLocked(entry)
	}
	gen := l.cfgCacheGen
	l.cfgCacheMu.Unlock()

	cfg, err := l.projectConfigLoader(ctx, projectID)
	if err != nil {
		return ProjectRateConfig{}
	}

	fetchedAt := l.now()
	l.cfgCacheMu.Lock()
	if l.cfgCacheGen != gen {
		// An invalidation raced with this load; return the loaded config for
		// the current call without caching potentially stale data.
		l.cfgCacheMu.Unlock()
		return cfg
	}
	if existing, ok := l.cfgCache[projectID]; ok {
		if oldCID := existing.cfg.CanonicalID; oldCID != "" && oldCID != existing.key && oldCID != cfg.CanonicalID {
			if set, ok := l.cfgAliases[oldCID]; ok {
				delete(set, existing.key)
				if len(set) == 0 {
					delete(l.cfgAliases, oldCID)
				}
			}
		}
		existing.cfg = cfg
		existing.fetchedAt = fetchedAt
		if existing.elem != nil {
			l.cfgCacheOrder.MoveToFront(existing.elem)
		}
		l.addCfgCacheAliasLocked(projectID, cfg.CanonicalID)
	} else {
		for l.cfgCacheMaxEntries > 0 && len(l.cfgCache) >= l.cfgCacheMaxEntries {
			oldest := l.cfgCacheOrder.Back()
			if oldest == nil {
				break
			}
			if oe, ok := oldest.Value.(*projectConfigCacheEntry); ok {
				l.removeCfgCacheEntryLocked(oe)
			} else {
				l.cfgCacheOrder.Remove(oldest)
			}
		}
		if l.cfgCacheMaxEntries > 0 {
			entry := &projectConfigCacheEntry{
				key:       projectID,
				cfg:       cfg,
				fetchedAt: fetchedAt,
			}
			entry.elem = l.cfgCacheOrder.PushFront(entry)
			l.cfgCache[projectID] = entry
			l.addCfgCacheAliasLocked(projectID, cfg.CanonicalID)
		}
	}
	l.cfgCacheMu.Unlock()
	return cfg
}

// Allow atomically evaluates applicable project and Hub-wide buckets at a
// single timestamp using context.Background(). On refusal, no token is deducted
// from any bucket.
func (l *Limiter) Allow(projectID string) Result {
	return l.AllowWithContext(context.Background(), projectID)
}

// AllowWithContext atomically evaluates applicable project and Hub-wide buckets
// at a single timestamp, resolving per-project rate-limit overrides via the
// bounded TTL config cache. On refusal, no token is deducted from any bucket.
// Precedence: project scope is evaluated before Hub scope so a noisy neighbor
// cannot drain the Hub bucket with rejected traffic.
func (l *Limiter) AllowWithContext(ctx context.Context, projectID string) Result {
	if l == nil {
		return Result{Allowed: true}
	}

	var override ProjectRateConfig
	if projectID != "" && l.projectConfigLoader != nil {
		override = l.getProjectOverride(ctx, projectID)
	}

	bucketKey := projectID
	if override.CanonicalID != "" {
		bucketKey = override.CanonicalID
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	hubRPM, hubBurst := l.cfg.EffectiveHubLimit()
	projRPM, projBurst := l.cfg.EffectiveProjectLimit(override)
	checkProj := bucketKey != "" && projRPM > 0
	checkHub := hubRPM > 0

	if !checkProj && bucketKey != "" {
		if b, ok := l.projects[bucketKey]; ok {
			if b.elem != nil {
				l.order.Remove(b.elem)
			}
			delete(l.projects, bucketKey)
		}
	}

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
	var projRate, projCap float64

	if checkProj {
		projRate = float64(projRPM) / 60.0
		projCap = float64(projBurst)

		if b, ok := l.projects[bucketKey]; ok {
			refillRate := b.lastRate
			refillCap := b.lastCap
			if refillRate <= 0 {
				refillRate = projRate
			}
			if refillCap <= 0 {
				refillCap = projCap
			}
			elapsed := now.Sub(b.lastCheck).Seconds()
			if elapsed > 0 {
				b.tokens += elapsed * refillRate
				if b.tokens > refillCap {
					b.tokens = refillCap
				}
				b.lastCheck = now
			}
			if b.tokens > projCap {
				b.tokens = projCap
			}
			b.lastRate = projRate
			b.lastCap = projCap
			b.hasRPMOverride = override.HasRPM
			b.hasBurstOverride = override.HasBurst
			if b.tokens < 1.0 {
				return Result{
					Allowed:           false,
					Scope:             ScopeProject,
					ScopeID:           bucketKey,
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
					ScopeID:           bucketKey,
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
			key:              bucketKey,
			tokens:           float64(projBurst) - 1.0,
			lastCheck:        now,
			lastRate:         projRate,
			lastCap:          projCap,
			hasRPMOverride:   override.HasRPM,
			hasBurstOverride: override.HasBurst,
		}
		nb.elem = l.order.PushFront(nb)
		l.projects[bucketKey] = nb
	case projOverflow:
		l.overflow.tokens -= 1.0
	}

	if checkHub {
		l.hub.tokens -= 1.0
	}

	return Result{Allowed: true}
}

// CachedProjectConfigs returns the current number of entries in the per-project
// rate-config cache. Primarily for observability and testing.
func (l *Limiter) CachedProjectConfigs() int {
	if l == nil {
		return 0
	}
	l.cfgCacheMu.Lock()
	defer l.cfgCacheMu.Unlock()
	return len(l.cfgCache)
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
