package pricing

import (
	"fmt"
	"math/big"
	"sort"
	"strings"
	"time"
)

// LookupStatus classifies the outcome of a model pricing lookup.
type LookupStatus string

const (
	// LookupStatusMatched indicates a matching PriceRow was found.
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
	// ServiceTier is the requested service tier; normalized via the active
	// snapshot's normalization.service_tier_synonyms (e.g. "" / "standard" -> "default").
	ServiceTier string
	// ContextInputTotal is the request's total prompt context tokens
	// (input + cache_read + cache_write) used to match context-tiered rows
	// (threshold == 0 || *ContextInputTotal > threshold). When nil, only base
	// tier (threshold == 0) rows match.
	ContextInputTotal *int64
	// At is the event timestamp (event_ts) used to select the active snapshot
	// and match operator override [effective_from, effective_to) intervals.
	At time.Time
}

// LookupResult is the outcome of Resolver.Lookup.
type LookupResult struct {
	Status         LookupStatus
	CanonicalModel string
	// SnapshotDate is the YYYY-MM-DD effective_date of the snapshot that
	// satisfied the lookup (empty when matched by an operator override or unmatched).
	SnapshotDate string
	Row          *PriceRow
}

// ResolverOption configures a Resolver.
type ResolverOption func(*resolverConfig)

type resolverConfig struct {
	overrides []PriceRow
	aliases   map[string]string
}

// WithOverrides adds operator override rows on top of the immutable snapshot
// sequence. Every override row must have Priority >= PriorityOverride (100),
// a canonical lowercase ServiceTier (e.g. "default", "priority", "flex", not
// "standard"), and explicit RFC3339 EffectiveFrom (and optional EffectiveTo).
func WithOverrides(rows []PriceRow) ResolverOption {
	return func(cfg *resolverConfig) {
		cfg.overrides = append(cfg.overrides, rows...)
	}
}

// WithAliases adds operator model aliases (alias -> canonical model_key).
// Operator aliases must be lowercase and trimmed, must target a known model_key
// (from snapshots or overrides), must not form alias chains, and must not shadow
// a real model_key, an unpriceable_models entry, or an existing snapshot alias
// with a different target.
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

type compiledSnapshot struct {
	effectiveDate       string
	effectiveAt         time.Time
	rowsByModel         map[string][]compiledRow
	aliases             map[string]string
	unpriceable         map[string]struct{}
	stripPrefixes       []string
	stripSuffixes       []string
	serviceTierSynonyms map[string]string
}

// Resolver performs effective-dated, context-tiered, priority-aware pricing
// lookups and cost calculations over an ordered sequence of immutable dated
// snapshots plus optional operator overrides and aliases.
//
// Derived history rule:
//   - For an event at time t, the active snapshot is the latest snapshot with
//     effective_date <= t (events before the first snapshot use the first snapshot).
//   - If the resolved model is present in the active snapshot, it is priced
//     only from the active snapshot.
//   - If the resolved model is absent from the active snapshot (not in its
//     prices, aliases, or unpriceable_models), lookup falls back to the most
//     recent earlier snapshot containing it.
type Resolver struct {
	snapshots        []compiledSnapshot
	overridesByModel map[string][]compiledRow
	extraAliases     map[string]string
}

// NewDefaultResolver constructs a Resolver over all embedded snapshots in
// pkg/pricing/snapshots/.
func NewDefaultResolver(opts ...ResolverOption) (*Resolver, error) {
	snaps, err := DefaultSnapshots()
	if err != nil {
		return nil, err
	}
	return NewResolver(snaps, opts...)
}

// NewResolver validates snapshots (must be non-empty and strictly ascending by
// EffectiveDate) and any supplied overrides/aliases, pre-compiling all rates
type snapshotIndex struct {
	compiled        []compiledSnapshot
	knownModels     map[string]struct{}
	unpriceable     map[string]struct{}
	snapshotAliases map[string]map[string]struct{}
}

func buildSnapshotIndex(snapshots []*Snapshot) (*snapshotIndex, error) {
	if err := validateSnapshotSequence(snapshots); err != nil {
		return nil, err
	}
	idx := &snapshotIndex{
		compiled:        make([]compiledSnapshot, len(snapshots)),
		knownModels:     make(map[string]struct{}),
		unpriceable:     make(map[string]struct{}),
		snapshotAliases: make(map[string]map[string]struct{}),
	}
	for i, s := range snapshots {
		effAt, err := s.EffectiveAt()
		if err != nil {
			return nil, err
		}
		cs := compiledSnapshot{
			effectiveDate:       s.EffectiveDate,
			effectiveAt:         effAt,
			rowsByModel:         make(map[string][]compiledRow, len(s.Prices)),
			aliases:             make(map[string]string, len(s.ModelAliases)),
			unpriceable:         make(map[string]struct{}, len(s.UnpriceableModels)),
			stripPrefixes:       append([]string(nil), s.Normalization.StripProviderPrefixes...),
			stripSuffixes:       append([]string(nil), s.Normalization.StripSuffixes...),
			serviceTierSynonyms: make(map[string]string, len(s.Normalization.ServiceTierSynonyms)),
		}
		for _, row := range s.Prices {
			cr, err := compileSnapshotRow(row)
			if err != nil {
				return nil, fmt.Errorf("pricing: snapshot %s row %s: %w", s.EffectiveDate, row.ModelKey, err)
			}
			cs.rowsByModel[row.ModelKey] = append(cs.rowsByModel[row.ModelKey], cr)
			idx.knownModels[row.ModelKey] = struct{}{}
		}
		for k, v := range s.ModelAliases {
			nk := normalizeModelKey(k)
			nv := normalizeModelKey(v)
			cs.aliases[nk] = nv
			targets, ok := idx.snapshotAliases[nk]
			if !ok {
				targets = make(map[string]struct{}, 1)
				idx.snapshotAliases[nk] = targets
			}
			targets[nv] = struct{}{}
		}
		for _, m := range s.UnpriceableModels {
			nm := normalizeModelKey(m)
			cs.unpriceable[nm] = struct{}{}
			idx.unpriceable[nm] = struct{}{}
		}
		for k, v := range s.Normalization.ServiceTierSynonyms {
			cs.serviceTierSynonyms[k] = v
		}
		idx.compiled[i] = cs
	}
	return idx, nil
}

// validateAliasRule enforces the single canonical set of operator alias
// semantic rules shared by NewResolver and ValidateConfigDocument. On failure
// it returns the offending field ("alias" or "model_key") and error.
func validateAliasRule(idx *snapshotIndex, allKnownModels map[string]struct{}, k, v string) (string, error) {
	nk := normalizeModelKey(k)
	nv := normalizeModelKey(v)
	if nk == "" {
		return "alias", fmt.Errorf("pricing: invalid override alias %q -> %q", k, v)
	}
	if nv == "" {
		return "model_key", fmt.Errorf("pricing: invalid override alias %q -> %q", k, v)
	}
	if k != nk {
		return "alias", fmt.Errorf("pricing: alias %q must be lowercase and trimmed (%q)", k, nk)
	}
	if v != nv {
		return "model_key", fmt.Errorf("pricing: alias %q target %q must be lowercase and trimmed (%q)", k, v, nv)
	}
	if nk == nv {
		return "alias", fmt.Errorf("pricing: alias %q is a self-alias", k)
	}
	if _, isUnpriceable := idx.unpriceable[nk]; isUnpriceable {
		return "alias", fmt.Errorf("pricing: alias %q conflicts with unpriceable_models", k)
	}
	if _, isRealModel := allKnownModels[nk]; isRealModel {
		return "alias", fmt.Errorf("pricing: alias %q shadows existing model_key", k)
	}
	if snapTargets, isSnapAlias := idx.snapshotAliases[nk]; isSnapAlias {
		for snapTarget := range snapTargets {
			if snapTarget != nv {
				return "alias", fmt.Errorf("pricing: alias %q conflicts with snapshot alias targeting %q", k, snapTarget)
			}
		}
	}
	if _, exists := allKnownModels[nv]; !exists {
		return "model_key", fmt.Errorf("pricing: override alias %q targets unknown model_key %q", k, v)
	}
	if _, targetIsSnapAlias := idx.snapshotAliases[nv]; targetIsSnapAlias {
		return "model_key", fmt.Errorf("pricing: alias %q targets snapshot alias %q (alias chains are forbidden)", k, v)
	}
	// Shadow check over snapshot normalisation forms (provider-prefix and
	// suffix stripping): reject any alias key whose normalised form in any
	// snapshot resolves to a real model_key, an unpriceable entry, or a
	// snapshot alias.
	for i := range idx.compiled {
		for _, form := range normalisedAliasForms(&idx.compiled[i], nk) {
			if _, isUnpriceable := idx.unpriceable[form]; isUnpriceable {
				return "alias", fmt.Errorf("pricing: alias %q normalizes to unpriceable model %q", k, form)
			}
			if _, isRealModel := allKnownModels[form]; isRealModel {
				return "alias", fmt.Errorf("pricing: alias %q normalizes to existing model_key %q", k, form)
			}
			if _, isSnapAlias := idx.snapshotAliases[form]; isSnapAlias {
				return "alias", fmt.Errorf("pricing: alias %q normalizes to snapshot alias %q", k, form)
			}
		}
	}
	return "", nil
}

// for deterministic lookup and cost evaluation.
func NewResolver(snapshots []*Snapshot, opts ...ResolverOption) (*Resolver, error) {
	idx, err := buildSnapshotIndex(snapshots)
	if err != nil {
		return nil, err
	}

	var cfg resolverConfig
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	allKnownModels := make(map[string]struct{}, len(idx.knownModels)+len(cfg.overrides))
	for m := range idx.knownModels {
		allKnownModels[m] = struct{}{}
	}

	overridesByModel := make(map[string][]compiledRow, len(cfg.overrides))
	for i, row := range cfg.overrides {
		if _, isUnpriceable := idx.unpriceable[normalizeModelKey(row.ModelKey)]; isUnpriceable {
			return nil, fmt.Errorf("pricing: override[%d] (%s): targets unpriceable model", i, row.ModelKey)
		}
		cr, err := compileOverrideRow(row)
		if err != nil {
			return nil, fmt.Errorf("pricing: override[%d] (%s): %w", i, row.ModelKey, err)
		}
		overridesByModel[row.ModelKey] = append(overridesByModel[row.ModelKey], cr)
		allKnownModels[row.ModelKey] = struct{}{}
	}
	if err := checkOverlaps(overridesByModel); err != nil {
		return nil, err
	}

	extraAliases := make(map[string]string, len(cfg.aliases))
	for k, v := range cfg.aliases {
		if _, err := validateAliasRule(idx, allKnownModels, k, v); err != nil {
			return nil, err
		}
		extraAliases[k] = v
	}

	return &Resolver{
		snapshots:        idx.compiled,
		overridesByModel: overridesByModel,
		extraAliases:     extraAliases,
	}, nil
}

// ValidateConfig validates a complete candidate set of operator overrides and
// aliases against the embedded default snapshots using the full NewResolver
// validation rules (row fields, unpriceable conflicts, effective-date overlaps,
// and alias shadowing/chain/target checks).
func ValidateConfig(overrides []PriceRow, aliases map[string]string) error {
	_, err := NewDefaultResolver(WithOverrides(overrides), WithAliases(aliases))
	return err
}

// AliasConflict describes one stored operator alias that fails validation
// against the active pricing snapshots and overrides (for example after a
// snapshot upgrade introduces a matching model_key or unpriceable_models entry).
type AliasConflict struct {
	Alias    string
	ModelKey string
	Reason   string
}

// CheckDefaultAliasConflicts checks every operator alias against the embedded
// default snapshots and operator overrides, returning all conflicting aliases
// sorted by alias name.
func CheckDefaultAliasConflicts(overrides []PriceRow, aliases map[string]string) ([]AliasConflict, error) {
	snaps, err := DefaultSnapshots()
	if err != nil {
		return nil, err
	}
	return CheckAliasConflicts(snaps, overrides, aliases)
}

// CheckAliasConflicts checks every operator alias against snapshots and
// overrides using the same validateAliasRule checks enforced by NewResolver,
// collecting all conflicts in deterministic sorted alias order instead of
// stopping on the first error.
func CheckAliasConflicts(snapshots []*Snapshot, overrides []PriceRow, aliases map[string]string) ([]AliasConflict, error) {
	if len(aliases) == 0 {
		return nil, nil
	}
	idx, err := buildSnapshotIndex(snapshots)
	if err != nil {
		return nil, err
	}

	allKnownModels := make(map[string]struct{}, len(idx.knownModels)+len(overrides))
	for m := range idx.knownModels {
		allKnownModels[m] = struct{}{}
	}
	for _, row := range overrides {
		if row.ModelKey == "" {
			continue
		}
		if _, isUnpriceable := idx.unpriceable[normalizeModelKey(row.ModelKey)]; isUnpriceable {
			continue
		}
		allKnownModels[row.ModelKey] = struct{}{}
	}

	keys := make([]string, 0, len(aliases))
	for k := range aliases {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var conflicts []AliasConflict
	for _, k := range keys {
		v := aliases[k]
		if _, err := validateAliasRule(idx, allKnownModels, k, v); err != nil {
			conflicts = append(conflicts, AliasConflict{
				Alias:    k,
				ModelKey: v,
				Reason:   err.Error(),
			})
		}
	}
	return conflicts, nil
}

// SnapshotDates returns the ordered YYYY-MM-DD effective dates of all snapshots
// loaded into the resolver.
func (r *Resolver) SnapshotDates() []string {
	dates := make([]string, len(r.snapshots))
	for i := range r.snapshots {
		dates[i] = r.snapshots[i].effectiveDate
	}
	return dates
}

// ActiveSnapshotDate returns the YYYY-MM-DD effective date of the snapshot
// active at timestamp at.
func (r *Resolver) ActiveSnapshotDate(at time.Time) string {
	if len(r.snapshots) == 0 {
		return ""
	}
	return r.snapshots[r.activeSnapshotIndex(at)].effectiveDate
}

// Lookup resolves req.Model at req.At, checking operator overrides first and
// then derived snapshot history (active snapshot, with whole-model-absent
// fallback to the most recent earlier snapshot containing the model).
func (r *Resolver) Lookup(req LookupRequest) LookupResult {
	if ovRes, ovRow := r.lookupOverride(req); ovRes.Status == LookupStatusMatched && ovRow != nil {
		return ovRes
	}
	snapRes, _ := r.lookupSnapshot(req)
	return snapRes
}

func (r *Resolver) activeSnapshotIndex(at time.Time) int {
	// Latest snapshot with effectiveAt <= at; events before the first snapshot
	// use snapshot 0.
	idx := 0
	for i := 1; i < len(r.snapshots); i++ {
		if !at.Before(r.snapshots[i].effectiveAt) {
			idx = i
		} else {
			break
		}
	}
	return idx
}

func (r *Resolver) lookupOverride(req LookupRequest) (LookupResult, *compiledRow) {
	if len(r.overridesByModel) == 0 {
		return LookupResult{Status: LookupStatusNotFound}, nil
	}
	active := &r.snapshots[r.activeSnapshotIndex(req.At)]
	canonical, status := r.resolveModelIn(active, req.Model, r.overridesByModel)
	if status != LookupStatusMatched {
		return LookupResult{Status: status, CanonicalModel: canonical}, nil
	}

	tier := active.normalizeServiceTier(req.ServiceTier)
	candidates := r.overridesByModel[canonical]

	var best *compiledRow
	for i := range candidates {
		c := &candidates[i]
		if c.row.Priority < PriorityOverride {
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
		return LookupResult{Status: LookupStatusNotFound, CanonicalModel: canonical}, nil
	}

	// Cross-tier context guard within the winning override priority.
	if req.ContextInputTotal != nil {
		var maxTriggered int64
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
				if c.row.ContextTierThresholdTokens > maxTriggered {
					maxTriggered = c.row.ContextTierThresholdTokens
				}
			}
		}
		if best.row.ContextTierThresholdTokens < maxTriggered {
			return LookupResult{Status: LookupStatusNotFound, CanonicalModel: canonical}, nil
		}
	}

	rowCopy := clonePriceRow(best.row)
	return LookupResult{
		Status:         LookupStatusMatched,
		CanonicalModel: canonical,
		Row:            &rowCopy,
	}, best
}

func (r *Resolver) lookupSnapshot(req LookupRequest) (LookupResult, *compiledRow) {
	activeIdx := r.activeSnapshotIndex(req.At)

	// Walk from the active snapshot backward only when the entire model is
	// absent from the active snapshot (whole-model-absent fallback).
	for idx := activeIdx; idx >= 0; idx-- {
		snap := &r.snapshots[idx]
		canonical, status := r.resolveModelIn(snap, req.Model, snap.rowsByModel)
		if status == LookupStatusNotFound {
			continue
		}
		if status == LookupStatusUnpriceable {
			return LookupResult{
				Status:         LookupStatusUnpriceable,
				CanonicalModel: canonical,
				SnapshotDate:   snap.effectiveDate,
			}, nil
		}
		// Model is present in snap: price ONLY from snap (no fallback to earlier snapshots).
		return matchInSnapshot(snap, canonical, req)
	}

	return LookupResult{Status: LookupStatusNotFound}, nil
}

func matchInSnapshot(snap *compiledSnapshot, canonical string, req LookupRequest) (LookupResult, *compiledRow) {
	tier := snap.normalizeServiceTier(req.ServiceTier)
	candidates := snap.rowsByModel[canonical]

	var best *compiledRow
	for i := range candidates {
		c := &candidates[i]
		if c.row.ServiceTier != tier {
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
			SnapshotDate:   snap.effectiveDate,
		}, nil
	}

	// Cross-tier context guard: if any row of this model in this snapshot at the
	// winning priority has threshold T > 0 triggered by ContextInputTotal > T,
	// the requested tier must have a row with threshold >= T; otherwise unpriced.
	if req.ContextInputTotal != nil {
		var maxTriggered int64
		for i := range candidates {
			c := &candidates[i]
			if c.row.Priority != best.row.Priority {
				continue
			}
			if c.row.ContextTierThresholdTokens > 0 && *req.ContextInputTotal > c.row.ContextTierThresholdTokens {
				if c.row.ContextTierThresholdTokens > maxTriggered {
					maxTriggered = c.row.ContextTierThresholdTokens
				}
			}
		}
		if best.row.ContextTierThresholdTokens < maxTriggered {
			return LookupResult{
				Status:         LookupStatusNotFound,
				CanonicalModel: canonical,
				SnapshotDate:   snap.effectiveDate,
			}, nil
		}
	}

	rowCopy := clonePriceRow(best.row)
	return LookupResult{
		Status:         LookupStatusMatched,
		CanonicalModel: canonical,
		SnapshotDate:   snap.effectiveDate,
		Row:            &rowCopy,
	}, best
}

func (r *Resolver) hasActiveOverrideContextTiers(canonical string, at time.Time) bool {
	for i := range r.overridesByModel[canonical] {
		c := &r.overridesByModel[canonical][i]
		if c.row.Priority < PriorityOverride {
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

func (r *Resolver) hasSnapshotContextTiers(snapshotDate, canonical string) bool {
	for i := range r.snapshots {
		if r.snapshots[i].effectiveDate != snapshotDate {
			continue
		}
		for j := range r.snapshots[i].rowsByModel[canonical] {
			if r.snapshots[i].rowsByModel[canonical][j].row.ContextTierThresholdTokens > 0 {
				return true
			}
		}
		return false
	}
	return false
}

func (r *Resolver) resolveModelIn(snap *compiledSnapshot, raw string, rows map[string][]compiledRow) (string, LookupStatus) {
	norm := normalizeModelKey(raw)
	if norm == "" {
		return "", LookupStatusNotFound
	}

	if canonical, status, ok := r.tryResolveExact(snap, norm, rows); ok {
		return canonical, status
	}

	// Try stripping snapshot-declared suffixes (e.g. "[1m]").
	for _, suf := range snap.stripSuffixes {
		if stripped, ok := strings.CutSuffix(norm, suf); ok {
			if canonical, status, found := r.tryResolveExact(snap, stripped, rows); found {
				return canonical, status
			}
		}
	}

	// Try stripping snapshot-declared first-party provider prefixes (and optional suffixes).
	for _, p := range snap.stripPrefixes {
		if after, ok := strings.CutPrefix(norm, p); ok {
			if canonical, status, found := r.tryResolveExact(snap, after, rows); found {
				return canonical, status
			}
			for _, suf := range snap.stripSuffixes {
				if stripped, hasSuf := strings.CutSuffix(after, suf); hasSuf {
					if canonical, status, found := r.tryResolveExact(snap, stripped, rows); found {
						return canonical, status
					}
				}
			}
		}
	}

	return "", LookupStatusNotFound
}

// normalisedAliasForms returns the stripped candidate forms produced by snap's
// suffix and first-party provider-prefix normalisation rules (excluding norm
// itself, which is checked directly).
func normalisedAliasForms(snap *compiledSnapshot, norm string) []string {
	var forms []string
	for _, suf := range snap.stripSuffixes {
		if stripped, ok := strings.CutSuffix(norm, suf); ok && stripped != "" {
			forms = append(forms, stripped)
		}
	}
	for _, p := range snap.stripPrefixes {
		if after, ok := strings.CutPrefix(norm, p); ok && after != "" {
			forms = append(forms, after)
			for _, suf := range snap.stripSuffixes {
				if stripped, hasSuf := strings.CutSuffix(after, suf); hasSuf && stripped != "" {
					forms = append(forms, stripped)
				}
			}
		}
	}
	return forms
}

func (r *Resolver) tryResolveExact(snap *compiledSnapshot, name string, rows map[string][]compiledRow) (string, LookupStatus, bool) {
	if _, isUnpriceable := snap.unpriceable[name]; isUnpriceable {
		return name, LookupStatusUnpriceable, true
	}
	if target, ok := r.extraAliases[name]; ok {
		if _, hasRows := rows[target]; hasRows {
			return target, LookupStatusMatched, true
		}
	}
	if _, hasRows := rows[name]; hasRows {
		return name, LookupStatusMatched, true
	}
	if target, ok := snap.aliases[name]; ok {
		if _, hasRows := rows[target]; hasRows {
			return target, LookupStatusMatched, true
		}
	}
	return "", LookupStatusNotFound, false
}

func (cs *compiledSnapshot) normalizeServiceTier(tier string) string {
	t := strings.ToLower(strings.TrimSpace(tier))
	if mapped, ok := cs.serviceTierSynonyms[t]; ok {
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

func compileSnapshotRow(row PriceRow) (compiledRow, error) {
	if err := validatePriceRowFields(row); err != nil {
		return compiledRow{}, err
	}
	return compileRates(row, time.Time{}, nil)
}

func compileOverrideRow(row PriceRow) (compiledRow, error) {
	from, to, err := validateOverrideRow(row)
	if err != nil {
		return compiledRow{}, err
	}
	return compileRates(row, from, to)
}

func compileRates(row PriceRow, from time.Time, to *time.Time) (compiledRow, error) {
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
