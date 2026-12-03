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
	"context"
	"errors"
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

	// 2. After store recovers, coldProv loads normally; a subsequent transient store
	//    error after TTL keeps serving the last good resolver without advancing lastChecked.
	flaky.setErr(nil)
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
