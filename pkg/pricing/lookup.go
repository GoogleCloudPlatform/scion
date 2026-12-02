package pricing

import (
	"errors"
	"fmt"
	"math/big"
	"sort"
	"strings"
	"time"
)

// LookupStatus classifies the outcome of a model pricing lookup.
type LookupStatus string

const (
	// LookupStatusMatched indicates a matching effective-dated PriceRow was found.
	LookupStatusMatched LookupStatus = "matched"
	// LookupStatusUnpriceable indicates the model is explicitly listed in
	// unpriceable_models (e.g. bare family names like "opus" or "sonnet").
	LookupStatusUnpriceable LookupStatus = "unpriceable"
	// LookupStatusNotFound indicates no matching model, service tier, context
	// tier, or effective date range was found.
	LookupStatusNotFound LookupStatus = "not_found"
)

// LookupRequest specifies the lookup key for effective-dated pricing resolution.
type LookupRequest struct {
	// Model is the raw model string from a usage record (may include aliases,
	// [1m] suffix, or a first-party provider prefix).
	Model string
	// ServiceTier is the requested service tier; empty or "standard" normalizes
	// to ServiceTierDefault ("default").
	ServiceTier string
	// ContextInputTotal is the request's total prompt context tokens
	// (input + cache_read + cache_write) used to match context-tiered rows
	// (threshold == 0 || *ContextInputTotal > threshold). When nil, only base
	// tier (threshold == 0) rows match.
	ContextInputTotal *int64
	// At is the event timestamp (event_ts) matched against [effective_from, effective_to).
	At time.Time
}

// LookupResult is the outcome of Resolver.Lookup.
type LookupResult struct {
	Status         LookupStatus
	CanonicalModel string
	Row            *PriceRow
}

// ResolverOption configures a Resolver.
type ResolverOption func(*resolverConfig)

type resolverConfig struct {
	overrides []PriceRow
	aliases   map[string]string
}

// WithOverrides adds operator override rows (typically Priority >= PriorityOverride)
// on top of the base catalog.
func WithOverrides(rows []PriceRow) ResolverOption {
	return func(cfg *resolverConfig) {
		cfg.overrides = append(cfg.overrides, rows...)
	}
}

// WithAliases adds or overrides model aliases (alias -> canonical model_key).
func WithAliases(aliases map[string]string) ResolverOption {
	return func(cfg *resolverConfig) {
		if cfg.aliases == nil {
			cfg.aliases = make(map[string]string, len(aliases))
		}
		for k, v := range aliases {
			cfg.aliases[k] = v
		}
	}
}

type compiledRow struct {
	row             PriceRow
	effectiveFrom   time.Time
	effectiveTo     *time.Time
	inputPer1M      *big.Rat
	outputPer1M     *big.Rat
	cacheReadPer1M  *big.Rat
	cacheWrite5m1M  *big.Rat
	cacheWrite1h1M  *big.Rat
	speedMultiplier *big.Rat
}

// Resolver performs effective-dated, context-tiered, priority-aware pricing
// lookups and cost calculations over an immutable Catalog plus optional
// operator overrides and aliases. All model and service-tier normalization
// rules are read directly from catalog.Normalization.
type Resolver struct {
	rowsByModel         map[string][]compiledRow
	aliases             map[string]string
	unpriceable         map[string]struct{}
	stripPrefixes       []string
	stripSuffixes       []string
	serviceTierSynonyms map[string]string
}

// NewDefaultResolver constructs a Resolver over the embedded catalog.json.
func NewDefaultResolver(opts ...ResolverOption) (*Resolver, error) {
	cat, err := DefaultCatalog()
	if err != nil {
		return nil, err
	}
	return NewResolver(cat, opts...)
}

// NewResolver validates catalog and any supplied overrides/aliases, pre-compiling
// all rates and timestamps for deterministic lookup and cost evaluation.
func NewResolver(catalog *Catalog, opts ...ResolverOption) (*Resolver, error) {
	if catalog == nil {
		return nil, errors.New("pricing: nil catalog")
	}
	if err := catalog.Validate(); err != nil {
		return nil, err
	}

	var cfg resolverConfig
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	unpriceable := make(map[string]struct{}, len(catalog.UnpriceableModels))
	for _, m := range catalog.UnpriceableModels {
		unpriceable[normalizeModelKey(m)] = struct{}{}
	}

	rowsByModel := make(map[string][]compiledRow, len(catalog.Prices))
	addRow := func(row PriceRow) error {
		cr, err := compileRow(row)
		if err != nil {
			return err
		}
		rowsByModel[row.ModelKey] = append(rowsByModel[row.ModelKey], cr)
		return nil
	}

	for _, row := range catalog.Prices {
		if err := addRow(row); err != nil {
			return nil, fmt.Errorf("pricing: catalog row %s: %w", row.ModelKey, err)
		}
	}
	for i, row := range cfg.overrides {
		if _, isUnpriceable := unpriceable[normalizeModelKey(row.ModelKey)]; isUnpriceable {
			return nil, fmt.Errorf("pricing: override[%d] (%s): targets unpriceable model", i, row.ModelKey)
		}
		if err := addRow(row); err != nil {
			return nil, fmt.Errorf("pricing: override[%d] (%s): %w", i, row.ModelKey, err)
		}
	}

	// Verify no overlapping effective ranges within the combined rows for the
	// same (model_key, service_tier, context_tier_threshold_tokens, priority).
	if err := checkOverlaps(rowsByModel); err != nil {
		return nil, err
	}

	aliases := make(map[string]string, len(catalog.ModelAliases)+len(cfg.aliases))
	for k, v := range catalog.ModelAliases {
		aliases[normalizeModelKey(k)] = normalizeModelKey(v)
	}
	for k, v := range cfg.aliases {
		nk := normalizeModelKey(k)
		nv := normalizeModelKey(v)
		if nk == "" || nv == "" {
			return nil, fmt.Errorf("pricing: invalid override alias %q -> %q", k, v)
		}
		if _, exists := rowsByModel[nv]; !exists {
			return nil, fmt.Errorf("pricing: override alias %q targets unknown model_key %q", k, v)
		}
		aliases[nk] = nv
	}

	stripPrefixes := make([]string, len(catalog.Normalization.StripProviderPrefixes))
	copy(stripPrefixes, catalog.Normalization.StripProviderPrefixes)

	stripSuffixes := make([]string, len(catalog.Normalization.StripSuffixes))
	copy(stripSuffixes, catalog.Normalization.StripSuffixes)

	tierSynonyms := make(map[string]string, len(catalog.Normalization.ServiceTierSynonyms))
	for k, v := range catalog.Normalization.ServiceTierSynonyms {
		tierSynonyms[k] = v
	}

	return &Resolver{
		rowsByModel:         rowsByModel,
		aliases:             aliases,
		unpriceable:         unpriceable,
		stripPrefixes:       stripPrefixes,
		stripSuffixes:       stripSuffixes,
		serviceTierSynonyms: tierSynonyms,
	}, nil
}

// Lookup resolves req.Model (handling unpriceable models, aliases, [1m] suffix,
// and first-party provider prefixes) and returns the highest-priority matching
// PriceRow for req.ServiceTier, req.ContextInputTotal, and req.At.
func (r *Resolver) Lookup(req LookupRequest) LookupResult {
	res, _ := r.lookupCompiled(req, -1, -1)
	return res
}

func (r *Resolver) lookupCompiled(req LookupRequest, minPriority, maxPriority int) (LookupResult, *compiledRow) {
	canonical, status := r.resolveModel(req.Model)
	if status != LookupStatusMatched {
		return LookupResult{
			Status:         status,
			CanonicalModel: canonical,
		}, nil
	}

	tier := r.normalizeServiceTier(req.ServiceTier)
	candidates := r.rowsByModel[canonical]

	var best *compiledRow
	for i := range candidates {
		c := &candidates[i]
		if minPriority >= 0 && c.row.Priority < minPriority {
			continue
		}
		if maxPriority >= 0 && c.row.Priority > maxPriority {
			continue
		}
		if c.row.ServiceTier != tier {
			continue
		}
		if req.At.Before(c.effectiveFrom) {
			continue
		}
		if c.effectiveTo != nil && !req.At.Before(*c.effectiveTo) {
			continue
		}
		if c.row.ContextTierThresholdTokens > 0 {
			if req.ContextInputTotal == nil || *req.ContextInputTotal <= c.row.ContextTierThresholdTokens {
				continue
			}
		}
		if best == nil || compiledRowBetter(c, best) {
			best = c
		}
	}

	if best == nil {
		return LookupResult{
			Status:         LookupStatusNotFound,
			CanonicalModel: canonical,
		}, nil
	}

	// Guard against silent long-context fallback on a service tier that lacks a
	// high-context row: if any row of this model at the winning priority (in any
	// service tier, effective at req.At) has a threshold T > 0 triggered by
	// ContextInputTotal > T, the requested tier must have a row with
	// threshold >= T; otherwise return not_found (unpriced).
	if req.ContextInputTotal != nil {
		var maxTriggeredThreshold int64
		for i := range candidates {
			c := &candidates[i]
			if c.row.Priority != best.row.Priority {
				continue
			}
			if req.At.Before(c.effectiveFrom) {
				continue
			}
			if c.effectiveTo != nil && !req.At.Before(*c.effectiveTo) {
				continue
			}
			if c.row.ContextTierThresholdTokens > 0 && *req.ContextInputTotal > c.row.ContextTierThresholdTokens {
				if c.row.ContextTierThresholdTokens > maxTriggeredThreshold {
					maxTriggeredThreshold = c.row.ContextTierThresholdTokens
				}
			}
		}
		if best.row.ContextTierThresholdTokens < maxTriggeredThreshold {
			return LookupResult{
				Status:         LookupStatusNotFound,
				CanonicalModel: canonical,
			}, nil
		}
	}

	rowCopy := clonePriceRow(best.row)
	return LookupResult{
		Status:         LookupStatusMatched,
		CanonicalModel: canonical,
		Row:            &rowCopy,
	}, best
}

// hasActiveContextTiers reports whether canonical has any row with
// ContextTierThresholdTokens > 0 effective at at within [minPriority, maxPriority].
func (r *Resolver) hasActiveContextTiers(canonical string, at time.Time, minPriority, maxPriority int) bool {
	for i := range r.rowsByModel[canonical] {
		c := &r.rowsByModel[canonical][i]
		if minPriority >= 0 && c.row.Priority < minPriority {
			continue
		}
		if maxPriority >= 0 && c.row.Priority > maxPriority {
			continue
		}
		if at.Before(c.effectiveFrom) {
			continue
		}
		if c.effectiveTo != nil && !at.Before(*c.effectiveTo) {
			continue
		}
		if c.row.ContextTierThresholdTokens > 0 {
			return true
		}
	}
	return false
}

func (r *Resolver) resolveModel(raw string) (string, LookupStatus) {
	norm := normalizeModelKey(raw)
	if norm == "" {
		return "", LookupStatusNotFound
	}

	if canonical, status, ok := r.tryResolveExact(norm); ok {
		return canonical, status
	}

	// Try stripping catalog-declared suffixes (e.g. "[1m]").
	for _, suf := range r.stripSuffixes {
		if stripped, ok := strings.CutSuffix(norm, suf); ok {
			if canonical, status, found := r.tryResolveExact(stripped); found {
				return canonical, status
			}
		}
	}

	// Try stripping catalog-declared first-party provider prefixes (and optional suffixes).
	for _, p := range r.stripPrefixes {
		if after, ok := strings.CutPrefix(norm, p); ok {
			if canonical, status, found := r.tryResolveExact(after); found {
				return canonical, status
			}
			for _, suf := range r.stripSuffixes {
				if stripped, hasSuf := strings.CutSuffix(after, suf); hasSuf {
					if canonical, status, found := r.tryResolveExact(stripped); found {
						return canonical, status
					}
				}
			}
		}
	}

	return "", LookupStatusNotFound
}

func (r *Resolver) tryResolveExact(name string) (string, LookupStatus, bool) {
	if _, isUnpriceable := r.unpriceable[name]; isUnpriceable {
		return name, LookupStatusUnpriceable, true
	}
	if target, ok := r.aliases[name]; ok {
		if _, hasRows := r.rowsByModel[target]; hasRows {
			return target, LookupStatusMatched, true
		}
	}
	if _, hasRows := r.rowsByModel[name]; hasRows {
		return name, LookupStatusMatched, true
	}
	return "", LookupStatusNotFound, false
}

func (r *Resolver) normalizeServiceTier(tier string) string {
	t := strings.ToLower(strings.TrimSpace(tier))
	if mapped, ok := r.serviceTierSynonyms[t]; ok {
		return mapped
	}
	if t == "" {
		return ServiceTierDefault
	}
	return t
}

func compiledRowBetter(a, b *compiledRow) bool {
	if a.row.Priority != b.row.Priority {
		return a.row.Priority > b.row.Priority
	}
	if a.row.ContextTierThresholdTokens != b.row.ContextTierThresholdTokens {
		return a.row.ContextTierThresholdTokens > b.row.ContextTierThresholdTokens
	}
	return a.effectiveFrom.After(b.effectiveFrom)
}

func compileRow(row PriceRow) (compiledRow, error) {
	from, to, err := validatePriceRow(row)
	if err != nil {
		return compiledRow{}, err
	}
	inRat, err := ParseDecimal(row.InputPer1M)
	if err != nil {
		return compiledRow{}, err
	}
	outRat, err := ParseDecimal(row.OutputPer1M)
	if err != nil {
		return compiledRow{}, err
	}
	cr := compiledRow{
		row:           clonePriceRow(row),
		effectiveFrom: from,
		effectiveTo:   to,
		inputPer1M:    inRat,
		outputPer1M:   outRat,
	}
	if row.CacheReadPer1M != nil {
		v, err := ParseDecimal(*row.CacheReadPer1M)
		if err != nil {
			return compiledRow{}, err
		}
		cr.cacheReadPer1M = v
	}
	if row.CacheWrite5mPer1M != nil {
		v, err := ParseDecimal(*row.CacheWrite5mPer1M)
		if err != nil {
			return compiledRow{}, err
		}
		cr.cacheWrite5m1M = v
	}
	if row.CacheWrite1hPer1M != nil {
		v, err := ParseDecimal(*row.CacheWrite1hPer1M)
		if err != nil {
			return compiledRow{}, err
		}
		cr.cacheWrite1h1M = v
	}
	if row.SpeedMultiplier != nil {
		v, err := ParseDecimal(*row.SpeedMultiplier)
		if err != nil {
			return compiledRow{}, err
		}
		cr.speedMultiplier = v
	}
	return cr, nil
}

func checkOverlaps(rowsByModel map[string][]compiledRow) error {
	type key struct {
		tier      string
		threshold int64
		priority  int
	}
	for model, rows := range rowsByModel {
		grouped := make(map[key][]compiledRow)
		for _, r := range rows {
			k := key{
				tier:      r.row.ServiceTier,
				threshold: r.row.ContextTierThresholdTokens,
				priority:  r.row.Priority,
			}
			grouped[k] = append(grouped[k], r)
		}
		for k, list := range grouped {
			if len(list) < 2 {
				continue
			}
			sort.Slice(list, func(i, j int) bool {
				return list[i].effectiveFrom.Before(list[j].effectiveFrom)
			})
			for i := 1; i < len(list); i++ {
				prev := list[i-1]
				curr := list[i]
				if prev.effectiveTo == nil || prev.effectiveTo.After(curr.effectiveFrom) {
					return fmt.Errorf("pricing: overlapping effective ranges for (%s, tier=%s, threshold=%d, priority=%d)",
						model, k.tier, k.threshold, k.priority)
				}
			}
		}
	}
	return nil
}

func clonePriceRow(r PriceRow) PriceRow {
	out := r
	out.EffectiveTo = cloneStringPtr(r.EffectiveTo)
	out.CacheReadPer1M = cloneStringPtr(r.CacheReadPer1M)
	out.CacheWrite5mPer1M = cloneStringPtr(r.CacheWrite5mPer1M)
	out.CacheWrite1hPer1M = cloneStringPtr(r.CacheWrite1hPer1M)
	out.SpeedMultiplier = cloneStringPtr(r.SpeedMultiplier)
	return out
}

func cloneStringPtr(p *string) *string {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}
