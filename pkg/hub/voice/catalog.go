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

package voice

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/gemini"
	"golang.org/x/sync/singleflight"
)

const (
	// CatalogStatusReady indicates a fresh positive catalog result.
	CatalogStatusReady = "ready"
	// CatalogStatusStaleCached indicates an upstream failure while serving a
	// retained compatible cached voice list for the same key.
	CatalogStatusStaleCached = "stale_cached"
	// CatalogStatusMissingCredentials indicates provider credentials are not configured.
	CatalogStatusMissingCredentials = "missing_credentials"
	// CatalogStatusProviderUnconfigured indicates no supported voice provider is configured.
	CatalogStatusProviderUnconfigured = "provider_unconfigured"
	// CatalogStatusFetchFailed indicates upstream discovery failed with no cached fallback.
	CatalogStatusFetchFailed = "fetch_failed"

	// Closed sanitized error code enum.
	CatalogErrMissingCredentials   = "missing_credentials"
	CatalogErrProviderUnconfigured = "provider_unconfigured"
	CatalogErrProviderFetchFailed  = "provider_fetch_failed"
	CatalogErrRateLimited          = "rate_limited"
	CatalogErrUnsupportedProvider  = "unsupported_provider"

	// Effective voice source values.
	EffectiveVoiceSourceUser            = "user"
	EffectiveVoiceSourceHub             = "hub"
	EffectiveVoiceSourceProviderDefault = "provider_default"

	// Default VoiceCatalog cache, timeout, backoff, and rate-limit bounds.
	DefaultCatalogCacheTTL                = 15 * time.Minute
	DefaultCatalogMaxEntries              = 16
	DefaultCatalogFetchTimeout            = 20 * time.Second
	DefaultCatalogMinRefreshInterval      = 30 * time.Second
	DefaultCatalogNegBackoffInitial       = 30 * time.Second
	DefaultCatalogNegBackoffMax           = 5 * time.Minute
	DefaultCatalogHubFetchRatePerMin      = 2.0
	DefaultCatalogHubFetchBurst           = 2.0
	DefaultCatalogCallerReadRatePerMin    = 30.0
	DefaultCatalogCallerReadBurst         = 10.0
	DefaultCatalogCallerRefreshRatePerMin = 4.0
	DefaultCatalogCallerRefreshBurst      = 2.0
	DefaultCatalogMaxCallerBuckets        = 1024
	DefaultCatalogCallerIdleTTL           = 10 * time.Minute

	// MaxVoiceSearchQueryRunes bounds in-memory catalog search queries.
	MaxVoiceSearchQueryRunes = 128
)

// ErrCatalogRateLimited is returned when a caller or Hub-wide refresh cooldown is active.
var ErrCatalogRateLimited = errors.New("voice catalog rate limit exceeded")

// CredentialRevision uniquely identifies the effective provider credential
// configuration for cache keying without ever holding secret plaintext.
type CredentialRevision struct {
	SectionRevision  int64  // ops.SectionRevision(opsettings.VoiceSectionName)
	CredentialSource string // "system_secret" | "hub_secret" | "environment" | "unconfigured"
	SecretID         string // SecretMeta.ID for Hub/system secrets; empty otherwise
	SecretVersion    int    // SecretMeta.Version for Hub/system secrets; 0 otherwise
	BackendVersion   string // SecretMeta.BackendVersion when backed by external secret manager
}

// String returns a deterministic non-secret cache-key representation.
func (r CredentialRevision) String() string {
	return fmt.Sprintf("rev=%d|src=%s|id=%s|ver=%d|bver=%s",
		r.SectionRevision, r.CredentialSource, r.SecretID, r.SecretVersion, r.BackendVersion)
}

// CredentialMeta describes non-secret credential availability and revision.
type CredentialMeta struct {
	Source     string // "system_secret" | "hub_secret" | "environment" | "unconfigured"
	Configured bool
	Revision   CredentialRevision
}

// PresetVoice is a provider-agnostic normalized preset voice option.
type PresetVoice struct {
	ID          string `json:"id"`
	DisplayName string `json:"display_name"`
	Description string `json:"description,omitempty"`
	Locale      string `json:"locale,omitempty"`
	Gender      string `json:"gender,omitempty"`
}

// EffectiveVoiceResolution captures deterministic preset voice resolution
// (compatible personal choice -> compatible Hub choice -> provider default)
// without deleting incompatible saved preferences.
type EffectiveVoiceResolution struct {
	Provider            string `json:"provider"`
	Model               string `json:"model"`
	UserVoice           string `json:"user_voice"`
	HubDefaultVoice     string `json:"hub_default_voice"`
	EffectiveVoice      string `json:"effective_voice"`
	EffectiveSource     string `json:"effective_source"`
	UserVoiceCompatible bool   `json:"user_voice_compatible"`
	HubVoiceCompatible  bool   `json:"hub_voice_compatible"`
	UnavailableReason   string `json:"unavailable_reason,omitempty"`
}

// VoiceCatalogKey uniquely scopes cached preset voices by provider, model,
// and non-secret credential revision.
type VoiceCatalogKey struct {
	Provider ProviderMode
	Model    string
	Revision CredentialRevision
}

// String returns a deterministic singleflight key string.
func (k VoiceCatalogKey) String() string {
	return fmt.Sprintf("%s|%s|%s", k.Provider, k.Model, k.Revision.String())
}

// CatalogResult is the normalized output of VoiceCatalog.Get and Refresh.
type CatalogResult struct {
	Provider     string
	Model        string
	Status       string
	Stale        bool
	ErrorCode    string
	ErrorMessage string
	FetchedAt    time.Time
	Voices       []PresetVoice
	TotalCount   int
	RetryAfter   time.Duration
}

// CatalogFetcher retrieves available preset voices for a provider and model.
type CatalogFetcher interface {
	FetchVoices(ctx context.Context, provider ProviderMode, model string) ([]PresetVoice, error)
}

// GeminiVoiceFetcher adapts *gemini.VoiceListClient to CatalogFetcher.
type GeminiVoiceFetcher struct {
	Client *gemini.VoiceListClient
}

// FetchVoices fetches prebuilt voices from the pinned Gemini REST client.
func (f *GeminiVoiceFetcher) FetchVoices(ctx context.Context, _ ProviderMode, _ string) ([]PresetVoice, error) {
	if f == nil || f.Client == nil {
		return nil, gemini.ErrVoiceFetchFailed
	}
	raw, err := f.Client.ListPrebuiltVoices(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]PresetVoice, 0, len(raw))
	for _, v := range raw {
		out = append(out, PresetVoice{
			ID:          v.ID,
			DisplayName: v.DisplayName,
			Description: v.Description,
			Locale:      v.Locale,
			Gender:      v.Gender,
		})
	}
	return out, nil
}

// StaticCatalogProvider supplies a versioned, model-compatible static list of
// preset voices for providers without dynamic discovery (and for offline simulator mode).
type StaticCatalogProvider struct {
	Version       string
	ByModel       map[string][]PresetVoice
	DefaultVoices []PresetVoice
}

// FetchVoices returns a defensive copy of the static voices matching model (or DefaultVoices).
func (p *StaticCatalogProvider) FetchVoices(_ context.Context, _ ProviderMode, model string) ([]PresetVoice, error) {
	if p == nil {
		return nil, nil
	}
	src := p.DefaultVoices
	if len(p.ByModel) > 0 {
		if list, ok := p.ByModel[strings.TrimSpace(model)]; ok {
			src = list
		}
	}
	return cloneVoices(src), nil
}

// NewSimulatorCatalogProvider returns deterministic offline simulator voices.
func NewSimulatorCatalogProvider() *StaticCatalogProvider {
	return &StaticCatalogProvider{
		Version: "sim-v1",
		DefaultVoices: []PresetVoice{
			{ID: "SimNeutral", DisplayName: "Sim Neutral", Description: "Deterministic offline simulator voice", Locale: "en-US", Gender: "NEUTRAL"},
			{ID: "SimWarm", DisplayName: "Sim Warm", Description: "Warm deterministic offline simulator voice", Locale: "en-US", Gender: "FEMALE"},
		},
	}
}

// NewOpenAICatalogProvider returns the static curated OpenAI Realtime preset
// voice catalog without making any upstream network call.
func NewOpenAICatalogProvider() *StaticCatalogProvider {
	return &StaticCatalogProvider{
		Version: "openai-realtime-v1",
		DefaultVoices: []PresetVoice{
			{ID: "alloy", DisplayName: "Alloy", Description: "Neutral and balanced OpenAI Realtime voice"},
			{ID: "ash", DisplayName: "Ash", Description: "Clear and steady OpenAI Realtime voice"},
			{ID: "ballad", DisplayName: "Ballad", Description: "Warm and expressive OpenAI Realtime voice"},
			{ID: "coral", DisplayName: "Coral", Description: "Bright and conversational OpenAI Realtime voice"},
			{ID: "echo", DisplayName: "Echo", Description: "Smooth and resonant OpenAI Realtime voice"},
			{ID: "sage", DisplayName: "Sage", Description: "Calm and measured OpenAI Realtime voice"},
			{ID: "shimmer", DisplayName: "Shimmer", Description: "Crisp and upbeat OpenAI Realtime voice"},
			{ID: "verse", DisplayName: "Verse", Description: "Versatile and dynamic OpenAI Realtime voice"},
			{ID: "marin", DisplayName: "Marin", Description: "Natural and articulate OpenAI Realtime voice"},
			{ID: "cedar", DisplayName: "Cedar", Description: "Grounded and natural OpenAI Realtime voice"},
		},
	}
}

// VoiceCatalogConfig configures a Hub-wide bounded VoiceCatalog.
type VoiceCatalogConfig struct {
	Fetchers                map[ProviderMode]CatalogFetcher
	CacheTTL                time.Duration
	MaxCacheEntries         int
	FetchTimeout            time.Duration
	MinRefreshInterval      time.Duration
	NegBackoffInitial       time.Duration
	NegBackoffMax           time.Duration
	HubFetchRatePerMin      float64
	HubFetchBurst           float64
	CallerReadRatePerMin    float64
	CallerReadBurst         float64
	CallerRefreshRatePerMin float64
	CallerRefreshBurst      float64
	MaxCallerBuckets        int
	CallerIdleTTL           time.Duration
	Clock                   func() time.Time
}

type catalogEntry struct {
	key           VoiceCatalogKey
	voices        []PresetVoice
	fetchedAt     time.Time
	expiresAt     time.Time
	lastRefreshAt time.Time
	negUntil      time.Time
	negFailures   int
	lastAccessed  time.Time
}

type callerBucketEntry struct {
	bucket   *tokenBucket
	lastSeen time.Time
}

type fetchOutcome struct {
	voices    []PresetVoice
	fetchedAt time.Time
	err       error
}

// VoiceCatalog caches discovered preset voices keyed by (provider, model,
// CredentialRevision) with singleflight coalescing, bounded LRU eviction,
// negative-cache backoff, stale-cache retention, rate limits, and immediate
// invalidation.
type VoiceCatalog struct {
	fetchers                map[ProviderMode]CatalogFetcher
	cacheTTL                time.Duration
	maxCacheEntries         int
	fetchTimeout            time.Duration
	minRefreshInterval      time.Duration
	negBackoffInitial       time.Duration
	negBackoffMax           time.Duration
	callerReadRatePerSec    float64
	callerReadBurst         float64
	callerRefreshRatePerSec float64
	callerRefreshBurst      float64
	maxCallerBuckets        int
	callerIdleTTL           time.Duration
	clock                   func() time.Time

	sf singleflight.Group

	mu             sync.Mutex
	generation     uint64
	entries        map[VoiceCatalogKey]*catalogEntry
	hubFetchBucket *tokenBucket
	readBuckets    map[string]*callerBucketEntry
	refreshBuckets map[string]*callerBucketEntry
}

// NewVoiceCatalog constructs a VoiceCatalog with safe production defaults.
func NewVoiceCatalog(cfg VoiceCatalogConfig) *VoiceCatalog {
	clock := cfg.Clock
	if clock == nil {
		clock = time.Now
	}
	cacheTTL := cfg.CacheTTL
	if cacheTTL <= 0 {
		cacheTTL = DefaultCatalogCacheTTL
	}
	maxEntries := cfg.MaxCacheEntries
	if maxEntries <= 0 {
		maxEntries = DefaultCatalogMaxEntries
	}
	fetchTimeout := cfg.FetchTimeout
	if fetchTimeout <= 0 {
		fetchTimeout = DefaultCatalogFetchTimeout
	}
	minRefresh := cfg.MinRefreshInterval
	if minRefresh <= 0 {
		minRefresh = DefaultCatalogMinRefreshInterval
	}
	negInitial := cfg.NegBackoffInitial
	if negInitial <= 0 {
		negInitial = DefaultCatalogNegBackoffInitial
	}
	negMax := cfg.NegBackoffMax
	if negMax <= 0 {
		negMax = DefaultCatalogNegBackoffMax
	}
	hubRate := cfg.HubFetchRatePerMin
	if hubRate <= 0 {
		hubRate = DefaultCatalogHubFetchRatePerMin
	}
	hubBurst := cfg.HubFetchBurst
	if hubBurst <= 0 {
		hubBurst = DefaultCatalogHubFetchBurst
	}
	readRate := cfg.CallerReadRatePerMin
	if readRate <= 0 {
		readRate = DefaultCatalogCallerReadRatePerMin
	}
	readBurst := cfg.CallerReadBurst
	if readBurst <= 0 {
		readBurst = DefaultCatalogCallerReadBurst
	}
	refreshRate := cfg.CallerRefreshRatePerMin
	if refreshRate <= 0 {
		refreshRate = DefaultCatalogCallerRefreshRatePerMin
	}
	refreshBurst := cfg.CallerRefreshBurst
	if refreshBurst <= 0 {
		refreshBurst = DefaultCatalogCallerRefreshBurst
	}
	maxCallers := cfg.MaxCallerBuckets
	if maxCallers <= 0 {
		maxCallers = DefaultCatalogMaxCallerBuckets
	}
	idleTTL := cfg.CallerIdleTTL
	if idleTTL <= 0 {
		idleTTL = DefaultCatalogCallerIdleTTL
	}

	fetchers := make(map[ProviderMode]CatalogFetcher, len(cfg.Fetchers)+2)
	for k, v := range cfg.Fetchers {
		if v != nil {
			fetchers[k] = v
		}
	}
	if _, ok := fetchers[ProviderModeSimulator]; !ok {
		fetchers[ProviderModeSimulator] = NewSimulatorCatalogProvider()
	}
	if _, ok := fetchers[ProviderModeOpenAI]; !ok {
		fetchers[ProviderModeOpenAI] = NewOpenAICatalogProvider()
	}

	now := clock()
	return &VoiceCatalog{
		fetchers:                fetchers,
		cacheTTL:                cacheTTL,
		maxCacheEntries:         maxEntries,
		fetchTimeout:            fetchTimeout,
		minRefreshInterval:      minRefresh,
		negBackoffInitial:       negInitial,
		negBackoffMax:           negMax,
		callerReadRatePerSec:    readRate / 60.0,
		callerReadBurst:         readBurst,
		callerRefreshRatePerSec: refreshRate / 60.0,
		callerRefreshBurst:      refreshBurst,
		maxCallerBuckets:        maxCallers,
		callerIdleTTL:           idleTTL,
		clock:                   clock,
		entries:                 make(map[VoiceCatalogKey]*catalogEntry),
		hubFetchBucket:          newTokenBucket(hubRate/60.0, hubBurst, now),
		readBuckets:             make(map[string]*callerBucketEntry),
		refreshBuckets:          make(map[string]*callerBucketEntry),
	}
}

// AllowCallerRead enforces the per-caller read rate limit (30/min, burst 10)
// using a bounded map with idle eviction.
func (c *VoiceCatalog) AllowCallerRead(callerID string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.allowCallerLocked(c.readBuckets, callerID, c.callerReadRatePerSec, c.callerReadBurst)
}

// AllowCallerRefresh enforces the per-caller admin refresh rate limit (4/min, burst 2)
// using a bounded map with idle eviction.
func (c *VoiceCatalog) AllowCallerRefresh(callerID string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.allowCallerLocked(c.refreshBuckets, callerID, c.callerRefreshRatePerSec, c.callerRefreshBurst)
}

func (c *VoiceCatalog) allowCallerLocked(buckets map[string]*callerBucketEntry, callerID string, ratePerSec, burst float64) bool {
	now := c.clock()
	key := strings.TrimSpace(callerID)
	if key == "" {
		key = "_anonymous"
	}
	if entry, ok := buckets[key]; ok {
		entry.lastSeen = now
		return entry.bucket.Allow(now)
	}
	// Evict idle buckets before inserting when at capacity.
	if len(buckets) >= c.maxCallerBuckets {
		for k, v := range buckets {
			if now.Sub(v.lastSeen) >= c.callerIdleTTL {
				delete(buckets, k)
			}
		}
	}
	// If still at capacity, evict the oldest-seen caller bucket.
	if len(buckets) >= c.maxCallerBuckets {
		var oldestKey string
		var oldestTime time.Time
		for k, v := range buckets {
			if oldestKey == "" || v.lastSeen.Before(oldestTime) {
				oldestKey = k
				oldestTime = v.lastSeen
			}
		}
		if oldestKey != "" {
			delete(buckets, oldestKey)
		}
	}
	entry := &callerBucketEntry{
		bucket:   newTokenBucket(ratePerSec, burst, now),
		lastSeen: now,
	}
	buckets[key] = entry
	return entry.bucket.Allow(now)
}

// InvalidateAll immediately clears all cached voice lists and negative-cache
// backoff state. Any in-flight fetches started prior to invalidation will not
// repopulate the cache upon completion.
func (c *VoiceCatalog) InvalidateAll() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.generation++
	c.entries = make(map[VoiceCatalogKey]*catalogEntry)
}

// LookupCached returns any retained positive cached voice list for the given
// (provider, model, credMeta) without making an upstream call. Returns
// (nil, false) when unconfigured, missing credentials, or cold.
func (c *VoiceCatalog) LookupCached(provider ProviderMode, model string, credMeta CredentialMeta) ([]PresetVoice, bool) {
	if provider == ProviderModeUnconfigured {
		return nil, false
	}
	if provider == ProviderModeGemini && isMissingCredentials(credMeta) {
		return nil, false
	}
	key := VoiceCatalogKey{
		Provider: provider,
		Model:    strings.TrimSpace(model),
		Revision: credMeta.Revision,
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok || len(entry.voices) == 0 {
		return nil, false
	}
	entry.lastAccessed = c.clock()
	return cloneVoices(entry.voices), true
}

// Get returns preset voices for (provider, model, credMeta), serving from the
// positive cache when fresh, respecting negative-cache backoff on outages,
// coalescing concurrent cache misses via singleflight, and filtering by query
// strictly in memory.
func (c *VoiceCatalog) Get(ctx context.Context, provider ProviderMode, model string, credMeta CredentialMeta, query string) (CatalogResult, error) {
	return c.fetchOrServe(ctx, provider, model, credMeta, query, false)
}

// Refresh forces a cache refresh for (provider, model, credMeta) subject to
// the per-key minimum refresh interval (30s) and Hub-wide upstream token bucket.
// On upstream failure, any compatible cached entry for the same key is retained
// and returned as stale_cached.
func (c *VoiceCatalog) Refresh(ctx context.Context, provider ProviderMode, model string, credMeta CredentialMeta, query string) (CatalogResult, error) {
	return c.fetchOrServe(ctx, provider, model, credMeta, query, true)
}

func (c *VoiceCatalog) fetchOrServe(
	ctx context.Context,
	provider ProviderMode,
	model string,
	credMeta CredentialMeta,
	query string,
	forceRefresh bool,
) (CatalogResult, error) {
	model = strings.TrimSpace(model)
	base := CatalogResult{
		Provider: string(provider),
		Model:    model,
	}

	if provider == ProviderModeUnconfigured {
		base.Status = CatalogStatusProviderUnconfigured
		base.ErrorCode = CatalogErrProviderUnconfigured
		base.ErrorMessage = "Voice provider is not configured."
		return base, nil
	}

	fetcher, ok := c.fetchers[provider]
	if !ok {
		base.Status = CatalogStatusProviderUnconfigured
		base.ErrorCode = CatalogErrUnsupportedProvider
		base.ErrorMessage = "Voice provider is not supported."
		return base, nil
	}

	if provider == ProviderModeGemini && isMissingCredentials(credMeta) {
		base.Status = CatalogStatusMissingCredentials
		base.ErrorCode = CatalogErrMissingCredentials
		base.ErrorMessage = "Provider credentials are not configured."
		return base, nil
	}

	key := VoiceCatalogKey{
		Provider: provider,
		Model:    model,
		Revision: credMeta.Revision,
	}

	c.mu.Lock()
	now := c.clock()
	entry := c.entries[key]

	if !forceRefresh && entry != nil {
		// Fresh positive cache hit.
		if entry.voices != nil && now.Before(entry.expiresAt) {
			entry.lastAccessed = now
			voices := FilterVoices(entry.voices, query)
			total := len(entry.voices)
			fetchedAt := entry.fetchedAt
			c.mu.Unlock()
			base.Status = CatalogStatusReady
			base.FetchedAt = fetchedAt
			base.Voices = voices
			base.TotalCount = total
			return base, nil
		}
		// Negative-cache backoff active: serve stale cached if available, else fail fast.
		if !entry.negUntil.IsZero() && now.Before(entry.negUntil) {
			entry.lastAccessed = now
			if entry.voices != nil {
				voices := FilterVoices(entry.voices, query)
				total := len(entry.voices)
				fetchedAt := entry.fetchedAt
				c.mu.Unlock()
				base.Status = CatalogStatusStaleCached
				base.Stale = true
				base.ErrorCode = CatalogErrProviderFetchFailed
				base.ErrorMessage = "Unable to refresh preset voices from provider; showing cached options."
				base.FetchedAt = fetchedAt
				base.Voices = voices
				base.TotalCount = total
				return base, nil
			}
			c.mu.Unlock()
			base.Status = CatalogStatusFetchFailed
			base.ErrorCode = CatalogErrProviderFetchFailed
			base.ErrorMessage = "Unable to load preset voices from provider."
			return base, nil
		}
	}

	if forceRefresh && entry != nil && !entry.lastRefreshAt.IsZero() {
		elapsed := now.Sub(entry.lastRefreshAt)
		if elapsed < c.minRefreshInterval {
			retryAfter := c.minRefreshInterval - elapsed
			c.mu.Unlock()
			base.Status = CatalogStatusFetchFailed
			base.ErrorCode = CatalogErrRateLimited
			base.ErrorMessage = "Voice list refresh is temporarily rate limited."
			base.RetryAfter = retryAfter
			return base, ErrCatalogRateLimited
		}
	}

	startGen := c.generation
	c.mu.Unlock()

	// Coalesce concurrent upstream fetches with singleflight.DoChan and a
	// detached timeout context so one cancelled caller cannot abort other
	// waiters while each waiter still honors its own ctx.Done().
	// Charge the Hub-wide upstream fetch bucket inside the singleflight leader
	// so coalesced followers share the single in-flight fetch without consuming
	// extra tokens.
	sfKey := key.String()
	ch := c.sf.DoChan(sfKey, func() (any, error) {
		c.mu.Lock()
		fetchNow := c.clock()
		if !forceRefresh {
			if e := c.entries[key]; e != nil && e.voices != nil && fetchNow.Before(e.expiresAt) {
				e.lastAccessed = fetchNow
				cachedVoices := cloneVoices(e.voices)
				fetchedAt := e.fetchedAt
				c.mu.Unlock()
				return fetchOutcome{voices: cachedVoices, fetchedAt: fetchedAt}, nil
			}
		}
		if provider != ProviderModeSimulator && provider != ProviderModeOpenAI && !c.hubFetchBucket.Allow(fetchNow) {
			c.mu.Unlock()
			return fetchOutcome{err: ErrCatalogRateLimited}, nil
		}
		c.mu.Unlock()

		fetchCtx, cancel := context.WithTimeout(context.Background(), c.fetchTimeout)
		defer cancel()

		voices, err := fetcher.FetchVoices(fetchCtx, provider, model)
		finishNow := c.clock()

		c.mu.Lock()
		defer c.mu.Unlock()
		if c.generation != startGen {
			// Cache was invalidated while this fetch was in flight; do not populate.
			return fetchOutcome{voices: voices, fetchedAt: finishNow, err: err}, nil
		}

		e := c.getOrCreateEntryLocked(key, finishNow)
		e.lastRefreshAt = finishNow
		e.lastAccessed = finishNow

		if err != nil {
			e.negFailures++
			backoff := c.computeBackoff(e.negFailures)
			e.negUntil = finishNow.Add(backoff)
			return fetchOutcome{fetchedAt: e.fetchedAt, err: err}, nil
		}

		e.voices = cloneVoices(voices)
		e.fetchedAt = finishNow
		e.expiresAt = finishNow.Add(c.cacheTTL)
		e.negFailures = 0
		e.negUntil = time.Time{}
		return fetchOutcome{voices: cloneVoices(e.voices), fetchedAt: finishNow}, nil
	})

	select {
	case <-ctx.Done():
		return base, ctx.Err()
	case res := <-ch:
		outcome, _ := res.Val.(fetchOutcome)
		if outcome.err != nil {
			if errors.Is(outcome.err, ErrCatalogRateLimited) {
				if !forceRefresh {
					c.mu.Lock()
					var cached []PresetVoice
					var total int
					var fetchedAt time.Time
					hasCached := false
					if c.generation == startGen {
						if e := c.entries[key]; e != nil && e.voices != nil {
							e.lastAccessed = c.clock()
							cached = FilterVoices(e.voices, query)
							total = len(e.voices)
							fetchedAt = e.fetchedAt
							hasCached = true
						}
					}
					c.mu.Unlock()
					if hasCached {
						base.Status = CatalogStatusStaleCached
						base.Stale = true
						base.ErrorCode = CatalogErrRateLimited
						base.ErrorMessage = "Voice list refresh is temporarily rate limited; showing cached options."
						base.FetchedAt = fetchedAt
						base.Voices = cached
						base.TotalCount = total
						return base, nil
					}
				}
				base.Status = CatalogStatusFetchFailed
				base.ErrorCode = CatalogErrRateLimited
				base.ErrorMessage = "Voice list refresh is temporarily rate limited."
				base.RetryAfter = c.minRefreshInterval
				return base, ErrCatalogRateLimited
			}
			if errors.Is(outcome.err, gemini.ErrMissingCredentials) {
				base.Status = CatalogStatusMissingCredentials
				base.ErrorCode = CatalogErrMissingCredentials
				base.ErrorMessage = "Provider credentials are not configured."
				return base, nil
			}
			// Check if a compatible positive cached entry exists for this key.
			c.mu.Lock()
			var cached []PresetVoice
			var fetchedAt time.Time
			if c.generation == startGen {
				if e := c.entries[key]; e != nil && e.voices != nil {
					cached = FilterVoices(e.voices, query)
					fetchedAt = e.fetchedAt
				}
			}
			c.mu.Unlock()
			if cached != nil {
				base.Status = CatalogStatusStaleCached
				base.Stale = true
				base.ErrorCode = CatalogErrProviderFetchFailed
				base.ErrorMessage = "Unable to refresh preset voices from provider; showing cached options."
				base.FetchedAt = fetchedAt
				base.Voices = cached
				base.TotalCount = len(cached)
				// Preserve full unfiltered count when search filter is active.
				c.mu.Lock()
				if c.generation == startGen {
					if e := c.entries[key]; e != nil && e.voices != nil {
						base.TotalCount = len(e.voices)
					}
				}
				c.mu.Unlock()
				return base, nil
			}
			base.Status = CatalogStatusFetchFailed
			base.ErrorCode = CatalogErrProviderFetchFailed
			base.ErrorMessage = "Unable to load preset voices from provider."
			return base, nil
		}

		base.Status = CatalogStatusReady
		base.FetchedAt = outcome.fetchedAt
		base.TotalCount = len(outcome.voices)
		base.Voices = FilterVoices(outcome.voices, query)
		return base, nil
	}
}

func (c *VoiceCatalog) getOrCreateEntryLocked(key VoiceCatalogKey, now time.Time) *catalogEntry {
	if e, ok := c.entries[key]; ok {
		return e
	}
	if len(c.entries) >= c.maxCacheEntries {
		var oldestKey VoiceCatalogKey
		var oldestTime time.Time
		first := true
		for k, v := range c.entries {
			if first || v.lastAccessed.Before(oldestTime) {
				oldestKey = k
				oldestTime = v.lastAccessed
				first = false
			}
		}
		if !first {
			delete(c.entries, oldestKey)
		}
	}
	e := &catalogEntry{
		key:          key,
		lastAccessed: now,
	}
	c.entries[key] = e
	return e
}

func (c *VoiceCatalog) computeBackoff(failures int) time.Duration {
	if failures <= 1 {
		return c.negBackoffInitial
	}
	d := c.negBackoffInitial
	for i := 1; i < failures; i++ {
		if d >= c.negBackoffMax/2 {
			return c.negBackoffMax
		}
		d *= 2
	}
	if d > c.negBackoffMax {
		return c.negBackoffMax
	}
	return d
}

// CacheLen returns the current number of cached entries (primarily for tests/diagnostics).
func (c *VoiceCatalog) CacheLen() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}

func isMissingCredentials(meta CredentialMeta) bool {
	return !meta.Configured ||
		meta.Source == "" ||
		meta.Source == "unconfigured" ||
		meta.Revision.CredentialSource == "unconfigured"
}

// FilterVoices filters a cached preset voice slice in memory by query (trimmed,
// capped to MaxVoiceSearchQueryRunes). Never forwards anything upstream.
func FilterVoices(voices []PresetVoice, query string) []PresetVoice {
	q := strings.TrimSpace(query)
	if q == "" {
		return cloneVoices(voices)
	}
	if utf8.RuneCountInString(q) > MaxVoiceSearchQueryRunes {
		q = string([]rune(q)[:MaxVoiceSearchQueryRunes])
	}
	qLower := strings.ToLower(q)
	out := make([]PresetVoice, 0, len(voices))
	for _, v := range voices {
		if strings.Contains(strings.ToLower(v.ID), qLower) ||
			strings.Contains(strings.ToLower(v.DisplayName), qLower) ||
			strings.Contains(strings.ToLower(v.Description), qLower) ||
			strings.Contains(strings.ToLower(v.Locale), qLower) ||
			strings.Contains(strings.ToLower(v.Gender), qLower) {
			out = append(out, v)
		}
	}
	return out
}

// ResolveEffectiveVoice computes the effective preset voice following:
// compatible personal choice -> compatible Hub choice -> provider default ("").
// Saved choices are preserved (never erased); incompatible choices set
// UserVoiceCompatible/HubVoiceCompatible to false with a clear UnavailableReason.
// When catalogKnown is false (e.g. cold cache at session start), valid saved
// choices pass through non-blockingly in the same precedence order.
func ResolveEffectiveVoice(
	provider string,
	model string,
	userVoice string,
	hubVoice string,
	catalogVoices []PresetVoice,
	catalogKnown bool,
) EffectiveVoiceResolution {
	userVoice = strings.Trim(userVoice, " ")
	hubVoice = strings.Trim(hubVoice, " ")

	res := EffectiveVoiceResolution{
		Provider:            strings.TrimSpace(provider),
		Model:               strings.TrimSpace(model),
		UserVoice:           userVoice,
		HubDefaultVoice:     hubVoice,
		EffectiveVoice:      "",
		EffectiveSource:     EffectiveVoiceSourceProviderDefault,
		UserVoiceCompatible: true,
		HubVoiceCompatible:  true,
	}

	if !catalogKnown {
		if userVoice != "" && opsettings.IsValidVoiceID(userVoice) {
			res.EffectiveVoice = userVoice
			res.EffectiveSource = EffectiveVoiceSourceUser
			return res
		}
		if hubVoice != "" && opsettings.IsValidVoiceID(hubVoice) {
			res.EffectiveVoice = hubVoice
			res.EffectiveSource = EffectiveVoiceSourceHub
			return res
		}
		return res
	}

	inCatalog := make(map[string]struct{}, len(catalogVoices))
	for _, v := range catalogVoices {
		inCatalog[v.ID] = struct{}{}
	}

	_, userInCatalog := inCatalog[userVoice]
	_, hubInCatalog := inCatalog[hubVoice]
	userOK := userVoice != "" && userInCatalog
	hubOK := hubVoice != "" && hubInCatalog

	if userVoice != "" && !userOK {
		res.UserVoiceCompatible = false
	}
	if hubVoice != "" && !hubOK {
		res.HubVoiceCompatible = false
	}

	switch {
	case userOK:
		res.EffectiveVoice = userVoice
		res.EffectiveSource = EffectiveVoiceSourceUser
	case hubOK:
		res.EffectiveVoice = hubVoice
		res.EffectiveSource = EffectiveVoiceSourceHub
	default:
		res.EffectiveVoice = ""
		res.EffectiveSource = EffectiveVoiceSourceProviderDefault
	}

	if !res.UserVoiceCompatible {
		fallback := "provider default"
		if res.EffectiveSource == EffectiveVoiceSourceHub {
			fallback = fmt.Sprintf("Hub default (%s)", res.EffectiveVoice)
		}
		res.UnavailableReason = fmt.Sprintf(
			"Your saved voice %q is not available for the active provider/model; using %s. Your saved choice is preserved.",
			userVoice, fallback,
		)
	} else if !res.HubVoiceCompatible && res.EffectiveSource == EffectiveVoiceSourceProviderDefault {
		res.UnavailableReason = fmt.Sprintf(
			"The Hub default voice %q is not available for the active provider/model; using provider default.",
			hubVoice,
		)
	}

	return res
}

func cloneVoices(in []PresetVoice) []PresetVoice {
	if in == nil {
		return nil
	}
	out := make([]PresetVoice, len(in))
	copy(out, in)
	return out
}
