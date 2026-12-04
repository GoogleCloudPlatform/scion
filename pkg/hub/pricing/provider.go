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

	"golang.org/x/sync/singleflight"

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

	// DefaultColdBackoff bounds how long a cold-start store failure is cached
	// before retrying so an unreachable database does not stall every caller.
	DefaultColdBackoff = 2 * time.Second

	// defaultRefreshTimeout bounds store reads during a detached refresh so a
	// single cancelled caller request cannot abort the refresh for other waiters.
	defaultRefreshTimeout = 5 * time.Second

	// maxSnapshotReadAttempts bounds retries when concurrent commits change the
	// revision between reading overrides and aliases.
	maxSnapshotReadAttempts = 5
)

// ErrConfigInvalid is wrapped in errors returned by Provider.Current when the
// stored overrides/aliases fail pricing.NewResolver validation.
var ErrConfigInvalid = errors.New(UnpricedReasonConfigInvalid)

// ErrPricingUnavailable is wrapped in errors returned by Provider.Current when
// no resolver has ever been loaded and the store read fails.
var ErrPricingUnavailable = errors.New(UnpricedReasonUnavailable)

// ConfigSnapshot is one consistent point-in-time view of pricing configuration
// loaded through LoadConfigSnapshot.
type ConfigSnapshot struct {
	Revision  int64
	Overrides []*store.PricingOverride
	Aliases   []*store.PricingAlias
}

// LoadConfigSnapshot is the single consistent-read choke point shared by the
// write path and the runtime provider. Because every mutation bumps the
// revision counter inside the same transaction as the row write, reading
// revBefore -> overrides -> aliases -> revAfter and requiring
// revBefore == revAfter guarantees no commit landed between the two lists.
// If a concurrent commit intervenes, it retries up to maxSnapshotReadAttempts
// times before failing with ErrPricingUnavailable.
func LoadConfigSnapshot(ctx context.Context, st store.PricingConfigStore) (ConfigSnapshot, error) {
	for range maxSnapshotReadAttempts {
		revBefore, err := st.GetPricingConfigRevision(ctx)
		if err != nil {
			return ConfigSnapshot{}, err
		}
		overrides, err := st.ListPricingOverrides(ctx)
		if err != nil {
			return ConfigSnapshot{}, err
		}
		aliases, err := st.ListPricingAliases(ctx)
		if err != nil {
			return ConfigSnapshot{}, err
		}
		revAfter, err := st.GetPricingConfigRevision(ctx)
		if err != nil {
			return ConfigSnapshot{}, err
		}
		if revBefore == revAfter {
			return ConfigSnapshot{
				Revision:  revAfter,
				Overrides: overrides,
				Aliases:   aliases,
			}, nil
		}
	}
	return ConfigSnapshot{}, fmt.Errorf("%w: pricing config revision changed concurrently during snapshot read", ErrPricingUnavailable)
}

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

// WithColdBackoff overrides DefaultColdBackoff (2s).
func WithColdBackoff(d time.Duration) ProviderOption {
	return func(p *Provider) {
		if d >= 0 {
			p.coldBackoff = d
		}
	}
}

// WithClock overrides the clock used for refresh and backoff checks (for tests).
func WithClock(now func() time.Time) ProviderOption {
	return func(p *Provider) {
		if now != nil {
			p.now = now
		}
	}
}

type syncResult struct {
	resolver *pricingpkg.Resolver
	revision int64
	err      error
}

// Provider caches one compiled *pricing.Resolver built from the embedded
// pricing snapshots plus Hub DB overrides and aliases. It checks the store's
// monotonic revision counter at most once per refreshInterval (default 30s)
// and immediately on local writes via Refresh.
//
// Store I/O runs outside p.mu under singleflight deduplication so readers with
// a fresh cache never block on in-flight polls or post-write refreshes.
//
// Prospective-only semantics: override and alias edits take effect for usage
// ingested after the save; previously ingested usage events are not repriced.
//
// Fail-closed invariant: if rebuilding the resolver from a current consistent
// snapshot fails (e.g. a corrupted row in the database), the provider stores a
// nil resolver and returns ErrConfigInvalid until the configuration is
// repaired. It never silently falls back to catalog-only pricing, and never
// caches a build failure from a stale revision.
type Provider struct {
	store           store.PricingConfigStore
	refreshInterval time.Duration
	coldBackoff     time.Duration
	now             func() time.Time

	sf singleflight.Group

	mu             sync.RWMutex
	loaded         bool
	lastChecked    time.Time
	coldRetryAfter time.Time
	revision       int64
	resolver       *pricingpkg.Resolver
	configErr      error
}

// NewProvider constructs a cached pricing Resolver provider backed by st.
func NewProvider(st store.PricingConfigStore, opts ...ProviderOption) *Provider {
	p := &Provider{
		store:           st,
		refreshInterval: DefaultRefreshInterval,
		coldBackoff:     DefaultColdBackoff,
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
// first call), it polls the store outside the cache lock via singleflight and
// rebuilds if the revision changed.
//
// If the stored configuration is invalid, Current returns (nil, revision, err)
// where errors.Is(err, ErrConfigInvalid) is true. If no resolver has ever been
// loaded and the store is unreachable, Current returns (nil, 0, err) where
// errors.Is(err, ErrPricingUnavailable) is true (with short backoff).
func (p *Provider) Current(ctx context.Context) (*pricingpkg.Resolver, int64, error) {
	now := p.now()

	p.mu.RLock()
	if p.loaded && now.Sub(p.lastChecked) < p.refreshInterval {
		r, rev, err := p.resolver, p.revision, p.configErr
		p.mu.RUnlock()
		return r, rev, err
	}
	if !p.loaded && !p.coldRetryAfter.IsZero() && now.Before(p.coldRetryAfter) {
		err := p.configErr
		p.mu.RUnlock()
		return nil, 0, err
	}
	p.mu.RUnlock()

	return p.syncSingleflight(ctx, false)
}

// Refresh forces an immediate consistent-snapshot rebuild outside the cache
// lock (called after local admin mutations so changes take effect without
// waiting for refreshInterval). Forgetting any in-flight refresh key before Do
// guarantees a caller that committed after an earlier refresh began starts a
// fresh load instead of joining the pre-commit flight; publish() rejects older
// revisions so the earlier flight cannot regress the cache.
func (p *Provider) Refresh(ctx context.Context) (*pricingpkg.Resolver, int64, error) {
	p.sf.Forget("refresh")
	return p.syncSingleflight(ctx, true)
}

func (p *Provider) syncSingleflight(ctx context.Context, force bool) (*pricingpkg.Resolver, int64, error) {
	key := "poll"
	if force {
		key = "refresh"
	}
	v, _, _ := p.sf.Do(key, func() (any, error) {
		r, rev, err := p.syncOnce(ctx, force)
		return syncResult{resolver: r, revision: rev, err: err}, nil
	})
	res := v.(syncResult)
	return res.resolver, res.revision, res.err
}

func (p *Provider) syncOnce(ctx context.Context, force bool) (*pricingpkg.Resolver, int64, error) {
	now := p.now()
	refreshCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), defaultRefreshTimeout)
	defer cancel()

	// Fast-path revision check when already loaded and not forced.
	if !force {
		p.mu.RLock()
		loaded := p.loaded
		cachedRev := p.revision
		p.mu.RUnlock()

		if loaded {
			rev, err := p.store.GetPricingConfigRevision(refreshCtx)
			if err != nil {
				return p.handleStoreReadError(now, "read revision", err)
			}
			if rev == cachedRev {
				p.mu.Lock()
				if p.loaded && p.revision == rev {
					p.lastChecked = now
				}
				r, curRev, curErr := p.resolver, p.revision, p.configErr
				p.mu.Unlock()
				return r, curRev, curErr
			}
		}
	}

	for attempt := 0; attempt < maxSnapshotReadAttempts; attempt++ {
		snap, err := LoadConfigSnapshot(refreshCtx, p.store)
		if err != nil {
			return p.handleStoreReadError(now, "load snapshot", err)
		}

		rows := OverridesToPriceRows(snap.Overrides)
		aliasMap := AliasesToMap(snap.Aliases)
		res, buildErr := pricingpkg.NewDefaultResolver(
			pricingpkg.WithOverrides(rows),
			pricingpkg.WithAliases(aliasMap),
		)

		if buildErr != nil {
			// Never cache a build failure from a stale revision: confirm the
			// revision has not advanced since the snapshot was read.
			revCheck, checkErr := p.store.GetPricingConfigRevision(refreshCtx)
			if checkErr != nil {
				return p.handleStoreReadError(now, "verify revision after build error", checkErr)
			}
			if revCheck != snap.Revision {
				continue
			}

			cfgErr := fmt.Errorf("%w: %v", ErrConfigInvalid, buildErr)
			slog.Error("pricing provider: invalid pricing configuration; serving no resolver",
				"revision", snap.Revision,
				"error", buildErr,
			)
			p.publish(now, snap.Revision, nil, cfgErr)
			return nil, snap.Revision, cfgErr
		}

		p.publish(now, snap.Revision, res, nil)
		return res, snap.Revision, nil
	}

	return p.handleStoreReadError(now, "rebuild stability check",
		fmt.Errorf("%w: pricing config revision changed concurrently during rebuild", ErrPricingUnavailable))
}

func (p *Provider) publish(now time.Time, rev int64, res *pricingpkg.Resolver, cfgErr error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.loaded && rev < p.revision {
		return
	}
	p.loaded = true
	p.lastChecked = now
	p.coldRetryAfter = time.Time{}
	p.revision = rev
	p.resolver = res
	p.configErr = cfgErr
}

func (p *Provider) handleStoreReadError(now time.Time, op string, err error) (*pricingpkg.Resolver, int64, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.loaded {
		slog.Warn("pricing provider: store read failed; keeping cached state",
			"op", op, "revision", p.revision, "error", err)
		return p.resolver, p.revision, p.configErr
	}

	unavailErr := fmt.Errorf("%w: %s: %v", ErrPricingUnavailable, op, err)
	if errors.Is(err, ErrPricingUnavailable) {
		unavailErr = err
	}
	slog.Error("pricing provider: initial store read failed", "op", op, "error", err)
	p.configErr = unavailErr
	if p.coldBackoff > 0 {
		p.coldRetryAfter = now.Add(p.coldBackoff)
	}
	return nil, 0, unavailErr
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

// CheckStartupAliases inspects stored operator pricing aliases against the
// embedded default pricing snapshots at Hub startup and logs an error for each
// conflicting alias (for example when a newer snapshot adds a model_key or
// unpriceable_models entry matching an existing admin alias).
//
// Non-fatal: startup continues so administrators can repair the configuration
// via the Hub admin pricing API or CLI (export/import or deleting the alias).
func CheckStartupAliases(ctx context.Context, st store.PricingConfigStore, logger *slog.Logger) []pricingpkg.AliasConflict {
	return checkStartupAliases(ctx, st, nil, logger)
}

func checkStartupAliases(ctx context.Context, st store.PricingConfigStore, snapshots []*pricingpkg.Snapshot, logger *slog.Logger) []pricingpkg.AliasConflict {
	if logger == nil {
		logger = slog.Default()
	}
	if st == nil {
		return nil
	}

	snap, err := LoadConfigSnapshot(ctx, st)
	if err != nil {
		logger.Warn("pricing startup check: failed to load pricing configuration", "error", err)
		return nil
	}
	if len(snap.Aliases) == 0 {
		return nil
	}

	rows := OverridesToPriceRows(snap.Overrides)
	aliasMap := AliasesToMap(snap.Aliases)

	var conflicts []pricingpkg.AliasConflict
	if snapshots == nil {
		conflicts, err = pricingpkg.CheckDefaultAliasConflicts(rows, aliasMap)
	} else {
		conflicts, err = pricingpkg.CheckAliasConflicts(snapshots, rows, aliasMap)
	}
	if err != nil {
		logger.Warn("pricing startup check: failed to validate pricing aliases against snapshots",
			"revision", snap.Revision,
			"error", err,
		)
		return nil
	}

	aliasIDByName := make(map[string]string, len(snap.Aliases))
	for _, al := range snap.Aliases {
		aliasIDByName[al.Alias] = al.ID
	}

	for _, c := range conflicts {
		logger.Error("pricing startup check: stored admin alias conflicts with pricing snapshot; pricing will fail closed with pricing_config_invalid until the alias is removed or replaced",
			"alias", c.Alias,
			"alias_id", aliasIDByName[c.Alias],
			"model_key", c.ModelKey,
			"revision", snap.Revision,
			"reason", c.Reason,
		)
	}
	return conflicts
}
