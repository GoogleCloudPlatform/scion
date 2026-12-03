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

package pricing

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	pricingpkg "github.com/GoogleCloudPlatform/scion/pkg/pricing"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const (
	// UnpricedReasonConfigInvalid is the UnpricedReason returned when the
	// stored pricing configuration fails to build a valid Resolver. The
	// provider fails closed and never falls back to catalog-only pricing.
	UnpricedReasonConfigInvalid = "pricing_config_invalid"

	// UnpricedReasonUnavailable is the UnpricedReason returned when the
	// provider has never successfully loaded a resolver and the store is
	// unreachable.
	UnpricedReasonUnavailable = "pricing_unavailable"

	// DefaultRefreshInterval bounds how often the provider polls the store's
	// pricing_config_revisions counter to detect mutations from other replicas.
	DefaultRefreshInterval = 30 * time.Second

	// defaultRefreshTimeout bounds store reads during a detached refresh so a
	// single cancelled caller request cannot abort the refresh for other waiters.
	defaultRefreshTimeout = 5 * time.Second
)

// ErrConfigInvalid is wrapped in errors returned by Provider.Current when the
// stored overrides/aliases fail pricing.NewResolver validation.
var ErrConfigInvalid = errors.New(UnpricedReasonConfigInvalid)

// ErrPricingUnavailable is wrapped in errors returned by Provider.Current when
// no resolver has ever been loaded and the store read fails.
var ErrPricingUnavailable = errors.New(UnpricedReasonUnavailable)

// ResolverProvider is the read-only interface consumed by Hub subsystems (such
// as usage ingest pricing) to obtain the active compiled pricing Resolver and
// its monotonic configuration revision.
type ResolverProvider interface {
	Current(ctx context.Context) (*pricingpkg.Resolver, int64, error)
}

// ProviderOption configures a Provider.
type ProviderOption func(*Provider)

// WithRefreshInterval overrides DefaultRefreshInterval (30s).
func WithRefreshInterval(d time.Duration) ProviderOption {
	return func(p *Provider) {
		if d > 0 {
			p.refreshInterval = d
		}
	}
}

// WithClock overrides the clock used for refresh interval checks (for tests).
func WithClock(now func() time.Time) ProviderOption {
	return func(p *Provider) {
		if now != nil {
			p.now = now
		}
	}
}

// Provider caches one compiled *pricing.Resolver built from the embedded
// pricing snapshots plus Hub DB overrides and aliases. It checks the store's
// monotonic revision counter at most once per refreshInterval (default 30s)
// and immediately on local writes via Refresh.
//
// Prospective-only semantics: override and alias edits take effect for usage
// ingested after the save; previously ingested usage events are not repriced.
//
// Fail-closed invariant: if rebuilding the resolver from stored rows fails
// (e.g. a corrupted row in the database), the provider stores a nil resolver
// and returns ErrConfigInvalid until the configuration is repaired. It never
// silently falls back to catalog-only pricing.
type Provider struct {
	store           store.PricingConfigStore
	refreshInterval time.Duration
	now             func() time.Time

	mu          sync.RWMutex
	loaded      bool
	lastChecked time.Time
	revision    int64
	resolver    *pricingpkg.Resolver
	configErr   error
}

// NewProvider constructs a cached pricing Resolver provider backed by st.
func NewProvider(st store.PricingConfigStore, opts ...ProviderOption) *Provider {
	p := &Provider{
		store:           st,
		refreshInterval: DefaultRefreshInterval,
		now:             func() time.Time { return time.Now().UTC() },
	}
	for _, opt := range opts {
		if opt != nil {
			opt(p)
		}
	}
	return p
}

// Current returns the cached *pricing.Resolver and the monotonic configuration
// revision it was built from. When the refresh interval has elapsed (or on
// first call), it checks the store revision and rebuilds if changed.
//
// If the stored configuration is invalid, Current returns (nil, revision, err)
// where errors.Is(err, ErrConfigInvalid) is true.
func (p *Provider) Current(ctx context.Context) (*pricingpkg.Resolver, int64, error) {
	now := p.now()

	p.mu.RLock()
	if p.loaded && now.Sub(p.lastChecked) < p.refreshInterval {
		r, rev, err := p.resolver, p.revision, p.configErr
		p.mu.RUnlock()
		return r, rev, err
	}
	p.mu.RUnlock()

	p.mu.Lock()
	defer p.mu.Unlock()

	// Re-check under write lock in case another goroutine just refreshed.
	now = p.now()
	if p.loaded && now.Sub(p.lastChecked) < p.refreshInterval {
		return p.resolver, p.revision, p.configErr
	}

	return p.syncLocked(ctx, now, false)
}

// Refresh forces an immediate revision check and rebuild (called after local
// admin mutations so changes take effect without waiting for refreshInterval).
func (p *Provider) Refresh(ctx context.Context) (*pricingpkg.Resolver, int64, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.syncLocked(ctx, p.now(), true)
}

func (p *Provider) syncLocked(ctx context.Context, now time.Time, force bool) (*pricingpkg.Resolver, int64, error) {
	refreshCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), defaultRefreshTimeout)
	defer cancel()

	rev, err := p.store.GetPricingConfigRevision(refreshCtx)
	if err != nil {
		if p.loaded {
			slog.Warn("pricing provider: failed to read pricing config revision; keeping cached state",
				"revision", p.revision, "error", err)
			return p.resolver, p.revision, p.configErr
		}
		slog.Error("pricing provider: failed to read initial pricing config revision", "error", err)
		return nil, 0, fmt.Errorf("%w: read revision: %v", ErrPricingUnavailable, err)
	}

	if !force && p.loaded && rev == p.revision {
		p.lastChecked = now
		return p.resolver, p.revision, p.configErr
	}

	overrides, err := p.store.ListPricingOverrides(refreshCtx)
	if err != nil {
		if p.loaded {
			slog.Warn("pricing provider: failed to list pricing overrides; keeping cached state",
				"revision", p.revision, "target_revision", rev, "error", err)
			return p.resolver, p.revision, p.configErr
		}
		slog.Error("pricing provider: failed to list initial pricing overrides", "revision", rev, "error", err)
		return nil, 0, fmt.Errorf("%w: list overrides: %v", ErrPricingUnavailable, err)
	}
	aliases, err := p.store.ListPricingAliases(refreshCtx)
	if err != nil {
		if p.loaded {
			slog.Warn("pricing provider: failed to list pricing aliases; keeping cached state",
				"revision", p.revision, "target_revision", rev, "error", err)
			return p.resolver, p.revision, p.configErr
		}
		slog.Error("pricing provider: failed to list initial pricing aliases", "revision", rev, "error", err)
		return nil, 0, fmt.Errorf("%w: list aliases: %v", ErrPricingUnavailable, err)
	}

	rows := OverridesToPriceRows(overrides)
	aliasMap := AliasesToMap(aliases)

	res, buildErr := pricingpkg.NewDefaultResolver(
		pricingpkg.WithOverrides(rows),
		pricingpkg.WithAliases(aliasMap),
	)

	p.loaded = true
	p.lastChecked = now
	p.revision = rev

	if buildErr != nil {
		// Fail closed: clear resolver and never fall back to catalog-only.
		p.resolver = nil
		p.configErr = fmt.Errorf("%w: %v", ErrConfigInvalid, buildErr)
		slog.Error("pricing provider: invalid pricing configuration; serving no resolver",
			"revision", rev,
			"error", buildErr,
		)
		return nil, rev, p.configErr
	}

	p.resolver = res
	p.configErr = nil
	return res, rev, nil
}

// PriceUsage prices one UsageInput using the current resolver. When the
// provider has no valid resolver, it returns an unpriced PricedUsage with
// UnpricedReason = "pricing_config_invalid" (invalid stored config) or
// "pricing_unavailable" (store unreachable on cold start) and never falls back
// to catalog-only pricing.
func (p *Provider) PriceUsage(ctx context.Context, in pricingpkg.UsageInput) (pricingpkg.PricedUsage, int64, error) {
	res, rev, err := p.Current(ctx)
	if err != nil || res == nil {
		reason := UnpricedReasonConfigInvalid
		if errors.Is(err, ErrPricingUnavailable) {
			reason = UnpricedReasonUnavailable
		}
		return pricingpkg.PricedUsage{
			CostSource:     pricingpkg.CostSourceUnpriced,
			UnpricedReason: reason,
		}, rev, err
	}
	return res.Price(in), rev, nil
}

// OverridesToPriceRows converts store.PricingOverride rows to pkg/pricing.PriceRow.
func OverridesToPriceRows(overrides []*store.PricingOverride) []pricingpkg.PriceRow {
	rows := make([]pricingpkg.PriceRow, 0, len(overrides))
	for _, ov := range overrides {
		rows = append(rows, OverrideToPriceRow(ov))
	}
	return rows
}

// OverrideToPriceRow converts one store.PricingOverride to a pkg/pricing.PriceRow.
func OverrideToPriceRow(ov *store.PricingOverride) pricingpkg.PriceRow {
	var effTo *string
	if ov.EffectiveTo != nil {
		s := ov.EffectiveTo.UTC().Format(time.RFC3339)
		effTo = &s
	}
	return pricingpkg.PriceRow{
		ModelKey:                   ov.ModelKey,
		Provider:                   ov.Provider,
		ServiceTier:                ov.ServiceTier,
		ContextTierThresholdTokens: ov.ContextTierThresholdTokens,
		EffectiveFrom:              ov.EffectiveFrom.UTC().Format(time.RFC3339),
		EffectiveTo:                effTo,
		InputPer1M:                 ov.InputPer1M,
		OutputPer1M:                ov.OutputPer1M,
		CacheReadPer1M:             ov.CacheReadPer1M,
		CacheWrite5mPer1M:          ov.CacheWrite5mPer1M,
		CacheWrite1hPer1M:          ov.CacheWrite1hPer1M,
		SpeedMultiplier:            ov.SpeedMultiplier,
		PricingSource:              ov.PricingSource,
		Priority:                   ov.Priority,
	}
}

// AliasesToMap converts store.PricingAlias rows to a map[alias]model_key.
func AliasesToMap(aliases []*store.PricingAlias) map[string]string {
	m := make(map[string]string, len(aliases))
	for _, al := range aliases {
		m[al.Alias] = al.ModelKey
	}
	return m
}
