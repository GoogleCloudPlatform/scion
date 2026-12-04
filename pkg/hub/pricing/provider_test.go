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

//go:build !no_sqlite

package pricing

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	pricingpkg "github.com/GoogleCloudPlatform/scion/pkg/pricing"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestCompositeStore(t *testing.T) *entadapter.CompositeStore {
	t.Helper()
	client := enttest.NewClient(t)
	return entadapter.NewCompositeStore(client)
}

func int64Ptr(v int64) *int64 { return &v }

func TestProvider_RevisionChangeRebuildAndTTL(t *testing.T) {
	ctx := context.Background()
	st := newTestCompositeStore(t)

	var mu sync.Mutex
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	prov := NewProvider(st, WithClock(clock), WithRefreshInterval(30*time.Second))

	// Initial load at revision 0 uses catalog pricing.
	r0, rev0, err := prov.Current(ctx)
	require.NoError(t, err)
	require.NotNil(t, r0)
	assert.Equal(t, int64(0), rev0)

	priced0, _, err := prov.PriceUsage(ctx, pricingpkg.UsageInput{
		Model:   "claude-sonnet-4-6",
		EventTS: now,
		Calls:   1,
		Input:   int64Ptr(1_000_000),
		Output:  int64Ptr(0),
	})
	require.NoError(t, err)
	assert.Equal(t, pricingpkg.CostSourceCatalog, priced0.CostSource)

	// Simulate another replica inserting an override (bumps revision to 1).
	_, err = st.CreatePricingOverride(ctx, &store.PricingOverride{
		ModelKey:      "claude-sonnet-4-6",
		Provider:      "anthropic",
		ServiceTier:   pricingpkg.ServiceTierDefault,
		EffectiveFrom: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		InputPer1M:    "1.25",
		OutputPer1M:   "6.25",
		Priority:      100,
		PricingSource: pricingpkg.PricingSourceOverride,
	})
	require.NoError(t, err)

	// Within the 30s refresh interval, cached revision 0 is still served.
	advance(10 * time.Second)
	rCached, revCached, err := prov.Current(ctx)
	require.NoError(t, err)
	assert.Equal(t, int64(0), revCached)
	assert.Same(t, r0, rCached)

	// Once refreshInterval elapses, revision change triggers rebuild.
	advance(25 * time.Second)
	r1, rev1, err := prov.Current(ctx)
	require.NoError(t, err)
	require.NotNil(t, r1)
	assert.Equal(t, int64(1), rev1)
	assert.NotSame(t, r0, r1)

	priced1, revPriced, err := prov.PriceUsage(ctx, pricingpkg.UsageInput{
		Model:   "claude-sonnet-4-6",
		EventTS: now,
		Calls:   1,
		Input:   int64Ptr(1_000_000),
		Output:  int64Ptr(0),
	})
	require.NoError(t, err)
	assert.Equal(t, int64(1), revPriced)
	assert.Equal(t, pricingpkg.CostSourceOverride, priced1.CostSource)
	gotUSD, fmtErr := pricingpkg.FormatExactDecimal(priced1.TotalCostUSD)
	require.NoError(t, fmtErr)
	assert.Equal(t, "1.25", gotUSD)

	// Local write + Refresh() is visible immediately without advancing clock.
	_, err = st.CreatePricingAlias(ctx, &store.PricingAlias{
		Alias:    "corp-sonnet-fast",
		ModelKey: "claude-sonnet-4-6",
	})
	require.NoError(t, err)
	r2, rev2, err := prov.Refresh(ctx)
	require.NoError(t, err)
	assert.Equal(t, int64(2), rev2)
	lookup := r2.Lookup(pricingpkg.LookupRequest{Model: "corp-sonnet-fast", At: now})
	assert.Equal(t, pricingpkg.LookupStatusMatched, lookup.Status)
	assert.Equal(t, "claude-sonnet-4-6", lookup.CanonicalModel)
}

func TestProvider_InvalidStoredRowFailsClosedNoCatalogFallback(t *testing.T) {
	ctx := context.Background()
	st := newTestCompositeStore(t)

	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	prov := NewProvider(st, WithClock(func() time.Time { return now }))

	// Start healthy.
	r0, rev0, err := prov.Current(ctx)
	require.NoError(t, err)
	require.NotNil(t, r0)
	assert.Equal(t, int64(0), rev0)

	// Corrupt stored config by inserting an override targeting an unpriceable model
	// directly in the store (bypassing write-time HTTP validation).
	corrupt, err := st.CreatePricingOverride(ctx, &store.PricingOverride{
		ModelKey:      "opus",
		Provider:      "anthropic",
		ServiceTier:   pricingpkg.ServiceTierDefault,
		EffectiveFrom: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		InputPer1M:    "1",
		OutputPer1M:   "2",
		Priority:      100,
		PricingSource: pricingpkg.PricingSourceOverride,
	})
	require.NoError(t, err)

	// Refresh fails closed: resolver is nil, ErrConfigInvalid is returned.
	rBad, revBad, err := prov.Refresh(ctx)
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrConfigInvalid), "expected ErrConfigInvalid, got: %v", err)
	assert.Nil(t, rBad)
	assert.Equal(t, int64(1), revBad)

	// Subsequent Current() within TTL also returns ErrConfigInvalid (never falls back).
	rStillBad, _, err := prov.Current(ctx)
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrConfigInvalid))
	assert.Nil(t, rStillBad)

	// PriceUsage for a completely valid catalog model MUST return unpriced with
	// pricing_config_invalid — never silently falling back to catalog pricing.
	priced, _, priceErr := prov.PriceUsage(ctx, pricingpkg.UsageInput{
		Model:   "claude-sonnet-4-6",
		EventTS: now,
		Calls:   1,
		Input:   int64Ptr(1_000_000),
		Output:  int64Ptr(0),
	})
	require.Error(t, priceErr)
	assert.Equal(t, pricingpkg.CostSourceUnpriced, priced.CostSource)
	assert.Equal(t, UnpricedReasonConfigInvalid, priced.UnpricedReason)
	assert.Nil(t, priced.TotalCostUSD)

	// Repair the corrupt row: provider recovers on next refresh.
	require.NoError(t, st.DeletePricingOverrideIfMatch(ctx, corrupt.ID, corrupt.UpdatedAt))
	rRecovered, revRecovered, err := prov.Refresh(ctx)
	require.NoError(t, err)
	require.NotNil(t, rRecovered)
	assert.Equal(t, int64(2), revRecovered)

	pricedOK, _, err := prov.PriceUsage(ctx, pricingpkg.UsageInput{
		Model:   "claude-sonnet-4-6",
		EventTS: now,
		Calls:   1,
		Input:   int64Ptr(1_000_000),
		Output:  int64Ptr(0),
	})
	require.NoError(t, err)
	assert.Equal(t, pricingpkg.CostSourceCatalog, pricedOK.CostSource)
	assert.NotNil(t, pricedOK.TotalCostUSD)
}

type flakyPricingStore struct {
	store.PricingConfigStore
	mu      sync.Mutex
	failErr error
}

func (f *flakyPricingStore) setErr(err error) {
	f.mu.Lock()
	f.failErr = err
	f.mu.Unlock()
}

func (f *flakyPricingStore) GetPricingConfigRevision(ctx context.Context) (int64, error) {
	f.mu.Lock()
	err := f.failErr
	f.mu.Unlock()
	if err != nil {
		return 0, err
	}
	return f.PricingConfigStore.GetPricingConfigRevision(ctx)
}

func TestProvider_StoreReadErrorKeepsCachedResolverAndColdStartReturnsUnavailable(t *testing.T) {
	ctx := context.Background()
	base := newTestCompositeStore(t)
	flaky := &flakyPricingStore{PricingConfigStore: base}

	var mu sync.Mutex
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	// 1. Cold-start store error returns ErrPricingUnavailable (not ErrConfigInvalid).
	flaky.setErr(errors.New("db connection refused"))
	coldProv := NewProvider(flaky, WithClock(clock))
	rCold, _, errCold := coldProv.Current(ctx)
	require.Error(t, errCold)
	assert.True(t, errors.Is(errCold, ErrPricingUnavailable))
	assert.False(t, errors.Is(errCold, ErrConfigInvalid))
	assert.Nil(t, rCold)

	pricedCold, _, _ := coldProv.PriceUsage(ctx, pricingpkg.UsageInput{
		Model:   "claude-sonnet-4-6",
		EventTS: now,
		Calls:   1,
		Input:   int64Ptr(1_000_000),
	})
	assert.Equal(t, pricingpkg.CostSourceUnpriced, pricedCold.CostSource)
	assert.Equal(t, UnpricedReasonUnavailable, pricedCold.UnpricedReason)

	// 2. After store recovers and cold backoff elapses, coldProv loads normally; a subsequent transient store
	//    error after TTL keeps serving the last good resolver without advancing lastChecked.
	flaky.setErr(nil)
	advance(3 * time.Second)
	rGood, revGood, errGood := coldProv.Current(ctx)
	require.NoError(t, errGood)
	require.NotNil(t, rGood)
	assert.Equal(t, int64(0), revGood)

	// Insert an override in DB while store reads fail for the provider.
	_, err := base.CreatePricingOverride(ctx, &store.PricingOverride{
		ModelKey:      "claude-sonnet-4-6",
		Provider:      "anthropic",
		ServiceTier:   pricingpkg.ServiceTierDefault,
		EffectiveFrom: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		InputPer1M:    "1.25",
		OutputPer1M:   "6.25",
		Priority:      100,
		PricingSource: pricingpkg.PricingSourceOverride,
	})
	require.NoError(t, err)

	flaky.setErr(errors.New("transient db blip"))
	advance(35 * time.Second)
	rKept, revKept, errKept := coldProv.Current(ctx)
	require.NoError(t, errKept)
	assert.Same(t, rGood, rKept)
	assert.Equal(t, int64(0), revKept)

	// Because lastChecked was not advanced on error, recovery is picked up immediately
	// on the next Current() without waiting another 30s.
	flaky.setErr(nil)
	rRecovered, revRecovered, errRecovered := coldProv.Current(ctx)
	require.NoError(t, errRecovered)
	assert.Equal(t, int64(1), revRecovered)
	assert.NotSame(t, rGood, rRecovered)

	// 3. A cancelled caller context does not abort the detached refresh.
	advance(35 * time.Second)
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	rDetached, revDetached, errDetached := coldProv.Current(cancelledCtx)
	require.NoError(t, errDetached)
	require.NotNil(t, rDetached)
	assert.Equal(t, int64(1), revDetached)
}

type tornReadStore struct {
	store.PricingConfigStore
	once    sync.Once
	onFirst func(ctx context.Context) error
}

func (s *tornReadStore) ListPricingOverrides(ctx context.Context) ([]*store.PricingOverride, error) {
	rows, err := s.PricingConfigStore.ListPricingOverrides(ctx)
	if err != nil {
		return nil, err
	}
	var hookErr error
	s.once.Do(func() {
		if s.onFirst != nil {
			hookErr = s.onFirst(ctx)
		}
	})
	if hookErr != nil {
		return nil, hookErr
	}
	return rows, nil
}

func TestProvider_TornReadInterleavingRetriesAndNeverReturnsConfigInvalid(t *testing.T) {
	ctx := context.Background()
	base := newTestCompositeStore(t)
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)

	// Simulate another replica committing override + alias targeting it right
	// between ListPricingOverrides and ListPricingAliases on the first read.
	torn := &tornReadStore{
		PricingConfigStore: base,
		onFirst: func(ctx context.Context) error {
			if _, err := base.CreatePricingOverride(ctx, &store.PricingOverride{
				ModelKey:      "custom-torn-x",
				Provider:      "custom",
				ServiceTier:   pricingpkg.ServiceTierDefault,
				EffectiveFrom: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
				InputPer1M:    "1",
				OutputPer1M:   "2",
				Priority:      100,
				PricingSource: pricingpkg.PricingSourceOverride,
			}); err != nil {
				return err
			}
			_, err := base.CreatePricingAlias(ctx, &store.PricingAlias{
				Alias:    "torn-x-fast",
				ModelKey: "custom-torn-x",
			})
			return err
		},
	}

	prov := NewProvider(torn, WithClock(func() time.Time { return now }))

	res, rev, err := prov.Current(ctx)
	require.NoError(t, err, "torn read must retry and never return ErrConfigInvalid")
	require.NotNil(t, res)
	assert.Equal(t, int64(2), rev)

	// Both catalog models and the newly committed alias price cleanly.
	priced, _, priceErr := prov.PriceUsage(ctx, pricingpkg.UsageInput{
		Model:   "claude-sonnet-4-6",
		EventTS: now,
		Calls:   1,
		Input:   int64Ptr(1_000_000),
	})
	require.NoError(t, priceErr)
	assert.Equal(t, pricingpkg.CostSourceCatalog, priced.CostSource)

	lookup := res.Lookup(pricingpkg.LookupRequest{Model: "torn-x-fast", At: now})
	assert.Equal(t, pricingpkg.LookupStatusMatched, lookup.Status)
	assert.Equal(t, "custom-torn-x", lookup.CanonicalModel)
}

type blockingPricingStore struct {
	store.PricingConfigStore
	mu         sync.Mutex
	blockNext  bool
	entered    chan struct{}
	release    chan struct{}
	revCalls   int
	failRevErr error
}

func (b *blockingPricingStore) GetPricingConfigRevision(ctx context.Context) (int64, error) {
	b.mu.Lock()
	b.revCalls++
	block := b.blockNext
	if block {
		b.blockNext = false
	}
	failErr := b.failRevErr
	b.mu.Unlock()

	if block {
		close(b.entered)
		<-b.release
	}
	if failErr != nil {
		return 0, failErr
	}
	return b.PricingConfigStore.GetPricingConfigRevision(ctx)
}

func TestProvider_FreshCacheReaderNotBlockedByStuckRefreshAndColdStartBackoff(t *testing.T) {
	ctx := context.Background()
	base := newTestCompositeStore(t)

	var clockMu sync.Mutex
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	// Part A: fresh-cache reader must not block while Refresh is stuck in store I/O.
	blocking := &blockingPricingStore{
		PricingConfigStore: base,
		entered:            make(chan struct{}),
		release:            make(chan struct{}),
	}
	prov := NewProvider(blocking, WithClock(clock), WithRefreshInterval(30*time.Second))

	r0, rev0, err := prov.Current(ctx)
	require.NoError(t, err)
	require.NotNil(t, r0)
	assert.Equal(t, int64(0), rev0)

	blocking.mu.Lock()
	blocking.blockNext = true
	blocking.mu.Unlock()

	refreshDone := make(chan error, 1)
	go func() {
		_, _, rErr := prov.Refresh(ctx)
		refreshDone <- rErr
	}()

	<-blocking.entered

	// Fresh-cache Current() must return immediately while Refresh is blocked in store.
	readDone := make(chan struct{})
	var rFast *pricingpkg.Resolver
	var fastErr error
	go func() {
		rFast, _, fastErr = prov.Current(ctx)
		close(readDone)
	}()

	select {
	case <-readDone:
		require.NoError(t, fastErr)
		assert.Same(t, r0, rFast)
	case <-time.After(1 * time.Second):
		close(blocking.release)
		t.Fatal("fresh-cache Current() blocked on in-flight Refresh store I/O")
	}

	close(blocking.release)
	require.NoError(t, <-refreshDone)

	// Part B: cold-start failure applies backoff so repeated calls do not hammer the store.
	coldStore := &blockingPricingStore{
		PricingConfigStore: base,
		failRevErr:         errors.New("db down"),
	}
	coldProv := NewProvider(coldStore, WithClock(clock), WithColdBackoff(2*time.Second))

	_, _, err1 := coldProv.Current(ctx)
	require.ErrorIs(t, err1, ErrPricingUnavailable)
	_, _, err2 := coldProv.Current(ctx)
	require.ErrorIs(t, err2, ErrPricingUnavailable)

	coldStore.mu.Lock()
	callsDuringBackoff := coldStore.revCalls
	coldStore.mu.Unlock()
	assert.Equal(t, 1, callsDuringBackoff, "second cold-start call within backoff must not hit store")

	advance(3 * time.Second)
	_, _, err3 := coldProv.Current(ctx)
	require.ErrorIs(t, err3, ErrPricingUnavailable)

	coldStore.mu.Lock()
	callsAfterBackoff := coldStore.revCalls
	coldStore.mu.Unlock()
	assert.Equal(t, 2, callsAfterBackoff, "call after backoff elapsed should retry store")
}

type hookRevStore struct {
	store.PricingConfigStore
	mu     sync.Mutex
	calls  int
	onCall func(callNum int, ctx context.Context) error
}

func (h *hookRevStore) GetPricingConfigRevision(ctx context.Context) (int64, error) {
	h.mu.Lock()
	h.calls++
	n := h.calls
	fn := h.onCall
	h.mu.Unlock()

	if fn != nil {
		if err := fn(n, ctx); err != nil {
			return 0, err
		}
	}
	return h.PricingConfigStore.GetPricingConfigRevision(ctx)
}

func TestProvider_RefreshDoesNotJoinStaleInFlightRefresh(t *testing.T) {
	const callTimeout = 5 * time.Second

	ctx := context.Background()
	base := newTestCompositeStore(t)
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)

	f1Paused := make(chan struct{})
	f1Release := make(chan struct{})
	var releaseOnce sync.Once
	releaseF1 := func() { releaseOnce.Do(func() { close(f1Release) }) }
	t.Cleanup(releaseF1)

	// Pause F1 right after LoadConfigSnapshot reads revAfter == 0, while F1 is
	// still in flight and has not yet published.
	postRevStore := &postRevPauseStore{
		PricingConfigStore: base,
		pauseOnCall:        2,
		paused:             f1Paused,
		release:            f1Release,
	}
	prov := NewProvider(postRevStore, WithClock(func() time.Time { return now }), WithRefreshInterval(30*time.Second))

	f1Done := make(chan int64, 1)
	go func() {
		_, rev, err := prov.Refresh(ctx)
		if err != nil {
			f1Done <- -1
			return
		}
		f1Done <- rev
	}()

	// Wait until F1 has read revBefore=0, lists, and revAfter=0 and is paused
	// before publishing rev 0.
	select {
	case <-f1Paused:
	case <-time.After(callTimeout):
		t.Fatalf("timed out waiting for first Refresh (F1) to pause")
	}

	// Writer B commits a new override (rev 1) and calls Refresh while F1 is still in flight.
	_, err := base.CreatePricingOverride(ctx, &store.PricingOverride{
		ModelKey:      "claude-sonnet-4-6",
		Provider:      "anthropic",
		ServiceTier:   pricingpkg.ServiceTierDefault,
		EffectiveFrom: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		InputPer1M:    "1.5",
		OutputPer1M:   "7.5",
		Priority:      100,
		PricingSource: pricingpkg.PricingSourceOverride,
	})
	require.NoError(t, err)

	type refreshRes struct {
		res *pricingpkg.Resolver
		rev int64
		err error
	}
	bDone := make(chan refreshRes, 1)
	go func() {
		r, rev, err := prov.Refresh(ctx)
		bDone <- refreshRes{res: r, rev: rev, err: err}
	}()

	var bOut refreshRes
	select {
	case bOut = <-bDone:
	case <-time.After(callTimeout):
		t.Fatalf("timed out waiting for second Refresh (Writer B): Refresh appears to have joined stale in-flight F1")
	}
	require.NoError(t, bOut.err)
	require.NotNil(t, bOut.res)
	assert.Equal(t, int64(1), bOut.rev, "forced Refresh after commit must observe committed revision 1, not join stale flight at rev 0")

	// Release F1 and verify it cannot regress the cache back to rev 0.
	releaseF1()
	select {
	case <-f1Done:
	case <-time.After(callTimeout):
		t.Fatalf("timed out waiting for F1 to finish after release")
	}

	rCur, revCur, errCur := prov.Current(ctx)
	require.NoError(t, errCur)
	require.NotNil(t, rCur)
	assert.Equal(t, int64(1), revCur, "Current() must stay at rev 1 after earlier flight completes")
}

type postRevPauseStore struct {
	store.PricingConfigStore
	mu          sync.Mutex
	calls       int
	pauseOnCall int
	paused      chan struct{}
	release     chan struct{}
}

func (s *postRevPauseStore) GetPricingConfigRevision(ctx context.Context) (int64, error) {
	rev, err := s.PricingConfigStore.GetPricingConfigRevision(ctx)
	if err != nil {
		return 0, err
	}
	s.mu.Lock()
	s.calls++
	shouldPause := s.calls == s.pauseOnCall
	s.mu.Unlock()
	if shouldPause {
		close(s.paused)
		<-s.release
	}
	return rev, nil
}

func TestProvider_StaleBuildFailureNotCachedWhenRevisionAdvances(t *testing.T) {
	ctx := context.Background()
	base := newTestCompositeStore(t)
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)

	// Seed an invalid stored row at rev 1.
	corrupt, err := base.CreatePricingOverride(ctx, &store.PricingOverride{
		ModelKey:      "opus",
		Provider:      "anthropic",
		ServiceTier:   pricingpkg.ServiceTierDefault,
		EffectiveFrom: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		InputPer1M:    "1",
		OutputPer1M:   "2",
		Priority:      100,
		PricingSource: pricingpkg.PricingSourceOverride,
	})
	require.NoError(t, err)

	// On call 3 to GetPricingConfigRevision (the post-build revCheck after
	// LoadConfigSnapshot read revBefore=1, revAfter=1 and NewDefaultResolver
	// failed), repair the DB to rev 2 so revCheck sees rev 2 != snap.Revision (1).
	wrapped := &hookRevStore{
		PricingConfigStore: base,
		onCall: func(callNum int, ctx context.Context) error {
			if callNum == 3 {
				return base.DeletePricingOverrideIfMatch(ctx, corrupt.ID, corrupt.UpdatedAt)
			}
			return nil
		},
	}

	prov := NewProvider(wrapped, WithClock(func() time.Time { return now }))

	res, rev, err := prov.Current(ctx)
	require.NoError(t, err, "stale build failure at rev 1 must not be cached when rev 2 already exists")
	require.NotNil(t, res)
	assert.Equal(t, int64(2), rev)

	// Subsequent Current() serves the valid cached resolver at rev 2.
	res2, rev2, err2 := prov.Current(ctx)
	require.NoError(t, err2)
	assert.Same(t, res, res2)
	assert.Equal(t, int64(2), rev2)
}

func TestCheckStartupAliases_LogsConflictingAliasesOnSnapshotUpgrade(t *testing.T) {
	ctx := context.Background()
	st := newTestCompositeStore(t)

	// Seed admin aliases that are valid against the current embedded snapshots.
	alModel, err := st.CreatePricingAlias(ctx, &store.PricingAlias{
		Alias:     "future-model-key",
		ModelKey:  "claude-sonnet-4-6",
		CreatedBy: "admin-1",
	})
	require.NoError(t, err)
	alUnpriceable, err := st.CreatePricingAlias(ctx, &store.PricingAlias{
		Alias:     "future-unpriceable-key",
		ModelKey:  "claude-sonnet-4-6",
		CreatedBy: "admin-1",
	})
	require.NoError(t, err)
	_, err = st.CreatePricingAlias(ctx, &store.PricingAlias{
		Alias:     "unaffected-alias",
		ModelKey:  "claude-sonnet-4-6",
		CreatedBy: "admin-1",
	})
	require.NoError(t, err)

	// Against current embedded snapshots: zero conflicts and quiet log.
	var okBuf bytes.Buffer
	okLogger := slog.New(slog.NewTextHandler(&okBuf, &slog.HandlerOptions{Level: slog.LevelWarn}))
	conflicts := CheckStartupAliases(ctx, st, okLogger)
	assert.Empty(t, conflicts)
	assert.Empty(t, okBuf.String())

	// Simulate a future snapshot upgrade that adds a real model_key equal to
	// "future-model-key" and an unpriceable_models entry equal to
	// "future-unpriceable-key".
	defaultSnaps, err := pricingpkg.DefaultSnapshots()
	require.NoError(t, err)
	upgradedSnap := &pricingpkg.Snapshot{
		SchemaVersion: pricingpkg.CatalogSchemaVersion,
		EffectiveDate: "2099-01-01",
		Source: pricingpkg.CatalogSource{
			Name:        "upgrade-test",
			CommitSHA:   "deadbeef",
			RetrievedAt: "2099-01-01",
			License:     "MIT",
		},
		Normalization: pricingpkg.DefaultNormalizationRules(),
		Prices: []pricingpkg.PriceRow{
			{
				ModelKey:      "future-model-key",
				Provider:      "anthropic",
				ServiceTier:   pricingpkg.ServiceTierDefault,
				InputPer1M:    "3",
				OutputPer1M:   "15",
				PricingSource: pricingpkg.PricingSourceLiteLLM,
				Priority:      pricingpkg.PriorityCatalog,
			},
		},
		UnpriceableModels: []string{"future-unpriceable-key"},
	}
	upgradedSnaps := append(append([]*pricingpkg.Snapshot(nil), defaultSnaps...), upgradedSnap)

	var errBuf bytes.Buffer
	errLogger := slog.New(slog.NewTextHandler(&errBuf, &slog.HandlerOptions{Level: slog.LevelWarn}))
	conflicts = checkStartupAliases(ctx, st, upgradedSnaps, errLogger)
	require.Len(t, conflicts, 2)
	assert.Equal(t, "future-model-key", conflicts[0].Alias)
	assert.Equal(t, "future-unpriceable-key", conflicts[1].Alias)

	logged := errBuf.String()
	assert.Contains(t, logged, "level=ERROR")
	assert.Contains(t, logged, "alias=future-model-key")
	assert.Contains(t, logged, "alias_id="+alModel.ID)
	assert.Contains(t, logged, "alias=future-unpriceable-key")
	assert.Contains(t, logged, "alias_id="+alUnpriceable.ID)
	assert.Contains(t, logged, "pricing_config_invalid")
	assert.NotContains(t, logged, "unaffected-alias")
}
