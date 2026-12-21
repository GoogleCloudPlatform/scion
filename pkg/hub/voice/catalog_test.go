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
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeCatalogFetcher struct {
	mu    sync.Mutex
	calls int
	fn    func(ctx context.Context, provider ProviderMode, model string) ([]PresetVoice, error)
}

func (f *fakeCatalogFetcher) FetchVoices(ctx context.Context, provider ProviderMode, model string) ([]PresetVoice, error) {
	f.mu.Lock()
	f.calls++
	fn := f.fn
	f.mu.Unlock()
	return fn(ctx, provider, model)
}

func (f *fakeCatalogFetcher) CallCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func testCredMeta(rev int64, secretVer int) CredentialMeta {
	return CredentialMeta{
		Source:     "hub_secret",
		Configured: true,
		Revision: CredentialRevision{
			SectionRevision:  rev,
			CredentialSource: "hub_secret",
			SecretID:         "sec_1",
			SecretVersion:    secretVer,
		},
	}
}

func TestVoiceCatalog_PositiveCacheTTLAndInMemorySearch(t *testing.T) {
	now := time.Date(2026, 12, 21, 1, 0, 0, 0, time.UTC)
	fetcher := &fakeCatalogFetcher{
		fn: func(context.Context, ProviderMode, string) ([]PresetVoice, error) {
			return []PresetVoice{
				{ID: "Aoede", DisplayName: "Aoede", Description: "Breezy, middle pitch", Locale: "en-US", Gender: "FEMALE"},
				{ID: "Puck", DisplayName: "Puck", Description: "Upbeat and energetic", Locale: "en-GB", Gender: "MALE"},
			}, nil
		},
	}

	cat := NewVoiceCatalog(VoiceCatalogConfig{
		Fetchers: map[ProviderMode]CatalogFetcher{ProviderModeGemini: fetcher},
		CacheTTL: 15 * time.Minute,
		Clock:    func() time.Time { return now },
	})

	meta := testCredMeta(1, 1)
	res, err := cat.Get(context.Background(), ProviderModeGemini, "gemini-4-live", meta, "")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if res.Status != CatalogStatusReady || res.Stale || res.TotalCount != 2 || len(res.Voices) != 2 {
		t.Fatalf("unexpected Get result: %+v", res)
	}
	if fetcher.CallCount() != 1 {
		t.Fatalf("calls = %d, want 1", fetcher.CallCount())
	}

	// In-memory search filters cached list without calling upstream.
	res, err = cat.Get(context.Background(), ProviderModeGemini, "gemini-4-live", meta, "breezy")
	if err != nil {
		t.Fatalf("Get(q=breezy): %v", err)
	}
	if len(res.Voices) != 1 || res.Voices[0].ID != "Aoede" || res.TotalCount != 2 {
		t.Fatalf("unexpected search result: %+v", res)
	}
	if fetcher.CallCount() != 1 {
		t.Fatalf("search triggered upstream fetch: calls = %d", fetcher.CallCount())
	}

	// After TTL expiry, next read refetches.
	now = now.Add(16 * time.Minute)
	res, err = cat.Get(context.Background(), ProviderModeGemini, "gemini-4-live", meta, "")
	if err != nil {
		t.Fatalf("Get after TTL: %v", err)
	}
	if res.Status != CatalogStatusReady || fetcher.CallCount() != 2 {
		t.Fatalf("expected refetch after TTL: status=%s calls=%d", res.Status, fetcher.CallCount())
	}
}

func TestVoiceCatalog_SingleflightCoalescingAndDetachedCancel(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32

	fetcher := &fakeCatalogFetcher{
		fn: func(ctx context.Context, _ ProviderMode, _ string) ([]PresetVoice, error) {
			if calls.Add(1) == 1 {
				close(started)
			}
			select {
			case <-release:
				return []PresetVoice{{ID: "Aoede", DisplayName: "Aoede"}}, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		},
	}

	cat := NewVoiceCatalog(VoiceCatalogConfig{
		Fetchers:     map[ProviderMode]CatalogFetcher{ProviderModeGemini: fetcher},
		FetchTimeout: 5 * time.Second,
	})

	meta := testCredMeta(1, 1)

	// Caller 1 starts the fetch and then cancels its own context.
	ctx1, cancel1 := context.WithCancel(context.Background())
	errCh1 := make(chan error, 1)
	go func() {
		_, err := cat.Get(ctx1, ProviderModeGemini, "gemini-4-live", meta, "")
		errCh1 <- err
	}()

	<-started

	// Caller 2 joins the same singleflight call.
	resCh2 := make(chan CatalogResult, 1)
	errCh2 := make(chan error, 1)
	go func() {
		res, err := cat.Get(context.Background(), ProviderModeGemini, "gemini-4-live", meta, "")
		resCh2 <- res
		errCh2 <- err
	}()

	// Give caller 2 a moment to attach to singleflight, then cancel caller 1.
	time.Sleep(25 * time.Millisecond)
	cancel1()
	if err := <-errCh1; !errors.Is(err, context.Canceled) {
		t.Fatalf("caller 1 err = %v, want context.Canceled", err)
	}

	// Release upstream; caller 2 must succeed because the fetch uses a detached context.
	close(release)
	if err := <-errCh2; err != nil {
		t.Fatalf("caller 2 err = %v, want nil", err)
	}
	res2 := <-resCh2
	if res2.Status != CatalogStatusReady || len(res2.Voices) != 1 || res2.Voices[0].ID != "Aoede" {
		t.Fatalf("caller 2 result = %+v", res2)
	}
	if calls.Load() != 1 {
		t.Fatalf("upstream calls = %d, want 1 (coalesced)", calls.Load())
	}
}

func TestVoiceCatalog_ConcurrentColdGetCoalescesSingleHubFetchToken(t *testing.T) {
	const numCallers = 6
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32

	voices := []PresetVoice{
		{ID: "Aoede", DisplayName: "Aoede", Locale: "en-US", Gender: "FEMALE"},
		{ID: "Puck", DisplayName: "Puck", Locale: "en-GB", Gender: "MALE"},
	}
	fetcher := &fakeCatalogFetcher{
		fn: func(ctx context.Context, _ ProviderMode, _ string) ([]PresetVoice, error) {
			if calls.Add(1) == 1 {
				close(started)
			}
			select {
			case <-release:
				return voices, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		},
	}

	cat := NewVoiceCatalog(VoiceCatalogConfig{
		Fetchers:           map[ProviderMode]CatalogFetcher{ProviderModeGemini: fetcher},
		FetchTimeout:       5 * time.Second,
		HubFetchRatePerMin: DefaultCatalogHubFetchRatePerMin,
		HubFetchBurst:      DefaultCatalogHubFetchBurst,
	})

	meta := testCredMeta(1, 1)

	type callResult struct {
		res CatalogResult
		err error
	}
	results := make([]callResult, numCallers)
	var wg sync.WaitGroup
	wg.Add(numCallers)
	for i := 0; i < numCallers; i++ {
		go func(idx int) {
			defer wg.Done()
			res, err := cat.Get(context.Background(), ProviderModeGemini, "gemini-4-live", meta, "")
			results[idx] = callResult{res: res, err: err}
		}(i)
	}

	<-started
	// Give coalesced followers time to reach singleflight before releasing the upstream fetch.
	time.Sleep(30 * time.Millisecond)
	close(release)
	wg.Wait()

	if got := calls.Load(); got != 1 {
		t.Fatalf("upstream calls = %d, want 1", got)
	}
	for i, r := range results {
		if r.err != nil {
			t.Fatalf("caller %d err = %v, want nil (res=%+v)", i, r.err, r.res)
		}
		if r.res.Status != CatalogStatusReady {
			t.Fatalf("caller %d status = %q, want %q (res=%+v)", i, r.res.Status, CatalogStatusReady, r.res)
		}
		if r.res.TotalCount != len(voices) || len(r.res.Voices) != len(voices) {
			t.Fatalf("caller %d voices = %d (total=%d), want %d", i, len(r.res.Voices), r.res.TotalCount, len(voices))
		}
	}
}

func TestVoiceCatalog_SequentialDistinctKeyColdGetsHitHubFetchRateLimit(t *testing.T) {
	now := time.Date(2026, 12, 21, 1, 0, 0, 0, time.UTC)
	fetcher := &fakeCatalogFetcher{
		fn: func(_ context.Context, _ ProviderMode, model string) ([]PresetVoice, error) {
			return []PresetVoice{{ID: "V_" + model, DisplayName: model}}, nil
		},
	}

	cat := NewVoiceCatalog(VoiceCatalogConfig{
		Fetchers:           map[ProviderMode]CatalogFetcher{ProviderModeGemini: fetcher},
		CacheTTL:           5 * time.Second,
		HubFetchRatePerMin: 2,
		HubFetchBurst:      2,
		Clock:              func() time.Time { return now },
	})

	meta := testCredMeta(1, 1)

	for i := 1; i <= 2; i++ {
		model := fmt.Sprintf("gemini-model-%d", i)
		res, err := cat.Get(context.Background(), ProviderModeGemini, model, meta, "")
		if err != nil {
			t.Fatalf("Get(%s) err = %v, want nil", model, err)
		}
		if res.Status != CatalogStatusReady || len(res.Voices) != 1 {
			t.Fatalf("Get(%s) = %+v, want ready with 1 voice", model, res)
		}
	}

	// 3rd distinct cold key exhausts the Hub-wide burst=2 bucket.
	res, err := cat.Get(context.Background(), ProviderModeGemini, "gemini-model-3", meta, "")
	if !errors.Is(err, ErrCatalogRateLimited) {
		t.Fatalf("3rd distinct cold Get err = %v, want ErrCatalogRateLimited", err)
	}
	if res.Status != CatalogStatusFetchFailed || res.ErrorCode != CatalogErrRateLimited || res.RetryAfter <= 0 {
		t.Fatalf("3rd distinct cold Get res = %+v, want fetch_failed/rate_limited", res)
	}
	if fetcher.CallCount() != 2 {
		t.Fatalf("upstream calls = %d, want 2", fetcher.CallCount())
	}

	// When an existing entry expires while the Hub-wide bucket is still depleted,
	// Get falls back to stale_cached rather than failing with ErrCatalogRateLimited.
	now = now.Add(6 * time.Second)
	res, err = cat.Get(context.Background(), ProviderModeGemini, "gemini-model-1", meta, "")
	if err != nil {
		t.Fatalf("stale fallback Get err = %v, want nil", err)
	}
	if res.Status != CatalogStatusStaleCached || !res.Stale || res.ErrorCode != CatalogErrRateLimited || len(res.Voices) != 1 {
		t.Fatalf("stale fallback Get res = %+v, want stale_cached/rate_limited with 1 voice", res)
	}
	if fetcher.CallCount() != 2 {
		t.Fatalf("upstream calls after stale fallback = %d, want 2", fetcher.CallCount())
	}
}

func TestVoiceCatalog_NegativeCacheBackoffAndStaleRetention(t *testing.T) {
	now := time.Date(2026, 12, 21, 1, 0, 0, 0, time.UTC)
	failUpstream := false
	fetcher := &fakeCatalogFetcher{
		fn: func(context.Context, ProviderMode, string) ([]PresetVoice, error) {
			if failUpstream {
				return nil, errors.New("upstream 503")
			}
			return []PresetVoice{{ID: "Aoede", DisplayName: "Aoede"}}, nil
		},
	}

	cat := NewVoiceCatalog(VoiceCatalogConfig{
		Fetchers:           map[ProviderMode]CatalogFetcher{ProviderModeGemini: fetcher},
		CacheTTL:           15 * time.Minute,
		MinRefreshInterval: 30 * time.Second,
		NegBackoffInitial:  30 * time.Second,
		NegBackoffMax:      5 * time.Minute,
		HubFetchRatePerMin: 60, // generous so we isolate negative-cache backoff
		HubFetchBurst:      10,
		Clock:              func() time.Time { return now },
	})

	meta := testCredMeta(1, 1)
	// Seed positive cache.
	res, err := cat.Get(context.Background(), ProviderModeGemini, "gemini-4-live", meta, "")
	if err != nil || res.Status != CatalogStatusReady {
		t.Fatalf("initial Get = (%+v, %v)", res, err)
	}

	// Expire cache and simulate upstream outage -> retains stale_cached and enters 30s backoff.
	failUpstream = true
	now = now.Add(20 * time.Minute)
	res, err = cat.Get(context.Background(), ProviderModeGemini, "gemini-4-live", meta, "")
	if err != nil {
		t.Fatalf("Get during outage: %v", err)
	}
	if res.Status != CatalogStatusStaleCached || !res.Stale || res.ErrorCode != CatalogErrProviderFetchFailed || len(res.Voices) != 1 {
		t.Fatalf("expected stale_cached fallback, got %+v", res)
	}
	if fetcher.CallCount() != 2 {
		t.Fatalf("calls = %d, want 2", fetcher.CallCount())
	}

	// Within 30s backoff, reads serve stale_cached without hitting upstream.
	now = now.Add(15 * time.Second)
	res, err = cat.Get(context.Background(), ProviderModeGemini, "gemini-4-live", meta, "")
	if err != nil || res.Status != CatalogStatusStaleCached {
		t.Fatalf("during backoff expected stale_cached, got (%+v, %v)", res, err)
	}
	if fetcher.CallCount() != 2 {
		t.Fatalf("backoff did not suppress upstream call: calls = %d", fetcher.CallCount())
	}

	// After 30s backoff expires, second failure escalates backoff to 60s.
	now = now.Add(20 * time.Second)
	res, err = cat.Get(context.Background(), ProviderModeGemini, "gemini-4-live", meta, "")
	if err != nil || res.Status != CatalogStatusStaleCached || fetcher.CallCount() != 3 {
		t.Fatalf("expected 2nd failure attempt: res=%+v calls=%d", res, fetcher.CallCount())
	}

	// 45s later (still inside 60s backoff) -> suppressed.
	now = now.Add(45 * time.Second)
	_, _ = cat.Get(context.Background(), ProviderModeGemini, "gemini-4-live", meta, "")
	if fetcher.CallCount() != 3 {
		t.Fatalf("60s backoff did not suppress upstream call: calls = %d", fetcher.CallCount())
	}

	// After 60s backoff expires and upstream recovers -> resets backoff and returns ready.
	failUpstream = false
	now = now.Add(20 * time.Second)
	res, err = cat.Get(context.Background(), ProviderModeGemini, "gemini-4-live", meta, "")
	if err != nil || res.Status != CatalogStatusReady || res.Stale {
		t.Fatalf("recovery expected ready, got (%+v, %v)", res, err)
	}
}

func TestVoiceCatalog_RefreshCooldownAndRateLimits(t *testing.T) {
	now := time.Date(2026, 12, 21, 1, 0, 0, 0, time.UTC)
	fetcher := &fakeCatalogFetcher{
		fn: func(context.Context, ProviderMode, string) ([]PresetVoice, error) {
			return []PresetVoice{{ID: "Puck", DisplayName: "Puck"}}, nil
		},
	}

	cat := NewVoiceCatalog(VoiceCatalogConfig{
		Fetchers:                map[ProviderMode]CatalogFetcher{ProviderModeGemini: fetcher},
		MinRefreshInterval:      30 * time.Second,
		HubFetchRatePerMin:      2,
		HubFetchBurst:           2,
		CallerReadRatePerMin:    30,
		CallerReadBurst:         2,
		CallerRefreshRatePerMin: 4,
		CallerRefreshBurst:      2,
		MaxCallerBuckets:        4,
		Clock:                   func() time.Time { return now },
	})

	meta := testCredMeta(1, 1)
	if _, err := cat.Refresh(context.Background(), ProviderModeGemini, "gemini-4-live", meta, ""); err != nil {
		t.Fatalf("first Refresh failed: %v", err)
	}

	// Immediate second refresh within 30s cooldown is rate limited.
	res, err := cat.Refresh(context.Background(), ProviderModeGemini, "gemini-4-live", meta, "")
	if !errors.Is(err, ErrCatalogRateLimited) || res.ErrorCode != CatalogErrRateLimited || res.RetryAfter <= 0 {
		t.Fatalf("expected cooldown rate limit, got (%+v, %v)", res, err)
	}

	// After 31s, second refresh succeeds (consumes 2nd burst token).
	now = now.Add(31 * time.Second)
	if _, err := cat.Refresh(context.Background(), ProviderModeGemini, "gemini-4-live", meta, ""); err != nil {
		t.Fatalf("second Refresh after cooldown failed: %v", err)
	}

	// Per-caller read limiter: burst=2 allows 2, denies 3rd.
	for i := 0; i < 2; i++ {
		if !cat.AllowCallerRead("user-1") {
			t.Fatalf("expected burst caller read %d to be allowed", i+1)
		}
	}
	if cat.AllowCallerRead("user-1") {
		t.Fatal("expected 3rd burst caller read to be rate limited")
	}

	// Per-caller refresh limiter: burst=2 allows 2, denies 3rd.
	for i := 0; i < 2; i++ {
		if !cat.AllowCallerRefresh("admin-1") {
			t.Fatalf("expected burst caller refresh %d to be allowed", i+1)
		}
	}
	if cat.AllowCallerRefresh("admin-1") {
		t.Fatal("expected 3rd burst caller refresh to be rate limited")
	}
}

func TestVoiceCatalog_BoundedLRUAndInvalidation(t *testing.T) {
	now := time.Date(2026, 12, 21, 1, 0, 0, 0, time.UTC)
	fetcher := &fakeCatalogFetcher{
		fn: func(_ context.Context, _ ProviderMode, model string) ([]PresetVoice, error) {
			return []PresetVoice{{ID: "V_" + model, DisplayName: model}}, nil
		},
	}

	cat := NewVoiceCatalog(VoiceCatalogConfig{
		Fetchers:           map[ProviderMode]CatalogFetcher{ProviderModeGemini: fetcher},
		MaxCacheEntries:    3,
		HubFetchRatePerMin: 600,
		HubFetchBurst:      100,
		Clock:              func() time.Time { return now },
	})

	for i := 1; i <= 5; i++ {
		now = now.Add(time.Second)
		meta := testCredMeta(int64(i), i)
		if _, err := cat.Get(context.Background(), ProviderModeGemini, fmt.Sprintf("model-%d", i), meta, ""); err != nil {
			t.Fatalf("Get model-%d: %v", i, err)
		}
	}
	if cat.CacheLen() != 3 {
		t.Fatalf("CacheLen = %d, want 3 (bounded LRU)", cat.CacheLen())
	}

	// InvalidateAll clears all entries immediately.
	cat.InvalidateAll()
	if cat.CacheLen() != 0 {
		t.Fatalf("CacheLen after InvalidateAll = %d, want 0", cat.CacheLen())
	}

	// Unconfigured / revoked credentials short-circuit to missing_credentials and never serve cached data.
	res, err := cat.Get(context.Background(), ProviderModeGemini, "model-5", CredentialMeta{
		Source:     "unconfigured",
		Configured: false,
		Revision:   CredentialRevision{CredentialSource: "unconfigured"},
	}, "")
	if err != nil {
		t.Fatalf("Get unconfigured: %v", err)
	}
	if res.Status != CatalogStatusMissingCredentials || res.ErrorCode != CatalogErrMissingCredentials || len(res.Voices) != 0 {
		t.Fatalf("expected missing_credentials, got %+v", res)
	}
}

func TestVoiceCatalog_SimulatorStaticProvider(t *testing.T) {
	cat := NewVoiceCatalog(VoiceCatalogConfig{})
	res, err := cat.Get(context.Background(), ProviderModeSimulator, "sim", CredentialMeta{}, "")
	if err != nil {
		t.Fatalf("Get simulator: %v", err)
	}
	if res.Status != CatalogStatusReady || len(res.Voices) < 2 {
		t.Fatalf("expected deterministic simulator voices, got %+v", res)
	}
}

func TestResolveEffectiveVoice_PrecedenceCompatibilityAndColdFallback(t *testing.T) {
	catalog := []PresetVoice{
		{ID: "Aoede", DisplayName: "Aoede"},
		{ID: "Puck", DisplayName: "Puck"},
	}

	// 1. Compatible personal choice wins over Hub default.
	r := ResolveEffectiveVoice("gemini", "gemini-4-live", "Aoede", "Puck", catalog, true)
	if r.EffectiveVoice != "Aoede" || r.EffectiveSource != EffectiveVoiceSourceUser || !r.UserVoiceCompatible || !r.HubVoiceCompatible || r.UnavailableReason != "" {
		t.Fatalf("case 1 unexpected: %+v", r)
	}

	// 2. Incompatible personal choice falls back to compatible Hub default, preserving UserVoice and setting UnavailableReason.
	r = ResolveEffectiveVoice("gemini", "gemini-4-live", "OldVoice", "Puck", catalog, true)
	if r.EffectiveVoice != "Puck" || r.EffectiveSource != EffectiveVoiceSourceHub || r.UserVoice != "OldVoice" || r.UserVoiceCompatible || !r.HubVoiceCompatible || r.UnavailableReason == "" {
		t.Fatalf("case 2 unexpected: %+v", r)
	}

	// 3. Both personal and Hub choices incompatible -> provider default (""), both preserved.
	r = ResolveEffectiveVoice("gemini", "gemini-4-live", "OldUser", "OldHub", catalog, true)
	if r.EffectiveVoice != "" || r.EffectiveSource != EffectiveVoiceSourceProviderDefault || r.UserVoice != "OldUser" || r.HubDefaultVoice != "OldHub" || r.UserVoiceCompatible || r.HubVoiceCompatible || r.UnavailableReason == "" {
		t.Fatalf("case 3 unexpected: %+v", r)
	}

	// 4. Empty personal choice + compatible Hub choice -> Hub default.
	r = ResolveEffectiveVoice("gemini", "gemini-4-live", "", "Puck", catalog, true)
	if r.EffectiveVoice != "Puck" || r.EffectiveSource != EffectiveVoiceSourceHub || !r.UserVoiceCompatible || !r.HubVoiceCompatible || r.UnavailableReason != "" {
		t.Fatalf("case 4 unexpected: %+v", r)
	}

	// 5. Cold/unknown catalog at session start -> non-blocking fallback by precedence for valid IDs.
	r = ResolveEffectiveVoice("gemini", "gemini-4-live", "Aoede", "Puck", nil, false)
	if r.EffectiveVoice != "Aoede" || r.EffectiveSource != EffectiveVoiceSourceUser || !r.UserVoiceCompatible || !r.HubVoiceCompatible {
		t.Fatalf("case 5 unexpected: %+v", r)
	}
	r = ResolveEffectiveVoice("gemini", "gemini-4-live", "", "Puck", nil, false)
	if r.EffectiveVoice != "Puck" || r.EffectiveSource != EffectiveVoiceSourceHub {
		t.Fatalf("case 5b unexpected: %+v", r)
	}
}
