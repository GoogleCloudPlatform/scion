package pricing

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

const (
	// CatalogSchemaVersion is the current schema version of catalog.json.
	CatalogSchemaVersion = 1

	// PriorityCatalog is the default priority for checked-in LiteLLM catalog rows.
	PriorityCatalog = 10

	// PriorityOverride is the minimum priority for operator override rows,
	// which take precedence over provider-reported cost and catalog rows.
	PriorityOverride = 100

	// ServiceTierDefault is the canonical service tier for standard/default requests.
	ServiceTierDefault = "default"
	// ServiceTierPriority is the canonical service tier for priority-tier requests.
	ServiceTierPriority = "priority"
	// ServiceTierFlex is the canonical service tier for flex-tier requests.
	ServiceTierFlex = "flex"

	// PricingSourceLiteLLM identifies rows derived from LiteLLM's catalog.
	PricingSourceLiteLLM = "litellm"
	// PricingSourceOverride identifies operator-supplied override rows.
	PricingSourceOverride = "operator_override"
)

// Catalog is the checked-in effective-dated pricing catalog (design §5.6 item 4).
type Catalog struct {
	SchemaVersion     int                `json:"schema_version"`
	Source            CatalogSource      `json:"source"`
	Normalization     NormalizationRules `json:"normalization"`
	Prices            []PriceRow         `json:"prices"`
	ModelAliases      map[string]string  `json:"model_aliases"`
	UnpriceableModels []string           `json:"unpriceable_models"`
}

// NormalizationRules exports the model and service-tier normalization rules
// consumed by both the Go Resolver and downstream BigQuery SQL views so both
// share a single data-driven source of truth.
type NormalizationRules struct {
	// StripProviderPrefixes lists first-party provider prefixes (each ending in
	// "/") stripped during fallback model resolution. Reseller prefixes (e.g.
	// "bedrock/", "azure/") must never appear here.
	StripProviderPrefixes []string `json:"strip_provider_prefixes"`
	// StripSuffixes lists model suffixes (e.g. "[1m]") stripped during fallback
	// model resolution.
	StripSuffixes []string `json:"strip_suffixes"`
	// ServiceTierSynonyms maps raw service_tier strings (e.g. "", "standard")
	// to their canonical service_tier value (e.g. "default").
	ServiceTierSynonyms map[string]string `json:"service_tier_synonyms"`
}

// DefaultNormalizationRules returns a fresh copy of the canonical normalization
// rules emitted into catalog.json.
func DefaultNormalizationRules() NormalizationRules {
	return NormalizationRules{
		StripProviderPrefixes: []string{
			"anthropic/",
			"gemini/",
			"google/",
			"meta/",
			"openai/",
			"vertex_ai/",
			"xai/",
		},
		StripSuffixes: []string{
			"[1m]",
		},
		ServiceTierSynonyms: map[string]string{
			"":         ServiceTierDefault,
			"standard": ServiceTierDefault,
		},
	}
}

// CatalogSource records provenance and license attribution for the catalog snapshot.
type CatalogSource struct {
	Name        string `json:"name"`
	Repository  string `json:"repository"`
	File        string `json:"file"`
	CommitSHA   string `json:"commit_sha"`
	RetrievedAt string `json:"retrieved_at"`
	License     string `json:"license"`
	Attribution string `json:"attribution"`
}

// PriceRow is one effective-dated pricing row in USD per 1,000,000 tokens.
// Rates are stored as exact decimal strings so both Go and BigQuery NUMERIC
// consume identical values without float64 precision loss.
type PriceRow struct {
	ModelKey                   string  `json:"model_key"`
	Provider                   string  `json:"provider"`
	ServiceTier                string  `json:"service_tier"`
	ContextTierThresholdTokens int64   `json:"context_tier_threshold_tokens"`
	EffectiveFrom              string  `json:"effective_from"`
	EffectiveTo                *string `json:"effective_to"`
	InputPer1M                 string  `json:"input"`
	OutputPer1M                string  `json:"output"`
	CacheReadPer1M             *string `json:"cache_read"`
	CacheWrite5mPer1M          *string `json:"cache_write_5m"`
	CacheWrite1hPer1M          *string `json:"cache_write_1h"`
	SpeedMultiplier            *string `json:"speed_multiplier,omitempty"`
	PricingSource              string  `json:"pricing_source"`
	Priority                   int     `json:"priority"`
}

// ParseCatalog parses and validates a JSON-encoded Catalog.
func ParseCatalog(data []byte) (*Catalog, error) {
	var c Catalog
	if err := json.Unmarshal(data, &c); err != nil {
		return nil, fmt.Errorf("pricing: unmarshal catalog: %w", err)
	}
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

// Validate checks all structural and semantic invariants of a Catalog:
//   - schema version and provenance metadata are present
//   - all required fields and decimal rates are valid and non-negative
//   - no duplicate keys or overlapping effective ranges for the same
//     (model_key, service_tier, context_tier_threshold_tokens, priority)
//   - every alias resolves to a model_key present in prices and does not collide
//     with unpriceable_models
//   - unpriceable_models has no empty entries, duplicates, or overlap with prices
func (c *Catalog) Validate() error {
	if c == nil {
		return errors.New("pricing: nil catalog")
	}
	if c.SchemaVersion != CatalogSchemaVersion {
		return fmt.Errorf("pricing: unsupported schema_version %d (want %d)", c.SchemaVersion, CatalogSchemaVersion)
	}
	if strings.TrimSpace(c.Source.CommitSHA) == "" {
		return errors.New("pricing: source.commit_sha is required")
	}
	if strings.TrimSpace(c.Source.RetrievedAt) == "" {
		return errors.New("pricing: source.retrieved_at is required")
	}
	if strings.TrimSpace(c.Source.License) == "" {
		return errors.New("pricing: source.license is required")
	}
	if err := validateNormalizationRules(c.Normalization); err != nil {
		return err
	}

	type rangeKey struct {
		modelKey  string
		tier      string
		threshold int64
		priority  int
	}
	type effectiveInterval struct {
		from time.Time
		to   *time.Time
		idx  int
	}

	knownModels := make(map[string]struct{}, len(c.Prices))
	intervalsByKey := make(map[rangeKey][]effectiveInterval, len(c.Prices))

	for i, row := range c.Prices {
		from, to, err := validatePriceRow(row)
		if err != nil {
			return fmt.Errorf("pricing: prices[%d] (%s): %w", i, row.ModelKey, err)
		}
		knownModels[row.ModelKey] = struct{}{}
		k := rangeKey{
			modelKey:  row.ModelKey,
			tier:      row.ServiceTier,
			threshold: row.ContextTierThresholdTokens,
			priority:  row.Priority,
		}
		intervalsByKey[k] = append(intervalsByKey[k], effectiveInterval{
			from: from,
			to:   to,
			idx:  i,
		})
	}

	for k, intervals := range intervalsByKey {
		if len(intervals) < 2 {
			continue
		}
		sort.Slice(intervals, func(i, j int) bool {
			return intervals[i].from.Before(intervals[j].from)
		})
		for i := 1; i < len(intervals); i++ {
			prev := intervals[i-1]
			curr := intervals[i]
			if prev.to == nil || prev.to.After(curr.from) {
				return fmt.Errorf("pricing: overlapping effective ranges for (%s, tier=%s, threshold=%d, priority=%d)",
					k.modelKey, k.tier, k.threshold, k.priority)
			}
		}
	}

	unpriceable := make(map[string]struct{}, len(c.UnpriceableModels))
	for i, m := range c.UnpriceableModels {
		norm := normalizeModelKey(m)
		if norm == "" {
			return fmt.Errorf("pricing: unpriceable_models[%d] is empty", i)
		}
		if norm != m {
			return fmt.Errorf("pricing: unpriceable_models[%d] %q must be normalized (%q)", i, m, norm)
		}
		if _, dup := unpriceable[norm]; dup {
			return fmt.Errorf("pricing: duplicate unpriceable model %q", norm)
		}
		if _, exists := knownModels[norm]; exists {
			return fmt.Errorf("pricing: unpriceable model %q also exists in prices", norm)
		}
		unpriceable[norm] = struct{}{}
	}

	for alias, target := range c.ModelAliases {
		normAlias := normalizeModelKey(alias)
		if normAlias == "" {
			return errors.New("pricing: empty key in model_aliases")
		}
		if normAlias != alias {
			return fmt.Errorf("pricing: alias %q must be normalized (%q)", alias, normAlias)
		}
		if _, isUnpriceable := unpriceable[normAlias]; isUnpriceable {
			return fmt.Errorf("pricing: alias %q conflicts with unpriceable_models", alias)
		}
		if _, ok := knownModels[target]; !ok {
			return fmt.Errorf("pricing: alias %q targets unknown model_key %q", alias, target)
		}
		if normAlias == target {
			return fmt.Errorf("pricing: alias %q is a self-alias", alias)
		}
	}

	return nil
}

func validatePriceRow(row PriceRow) (time.Time, *time.Time, error) {
	if strings.TrimSpace(row.ModelKey) == "" {
		return time.Time{}, nil, errors.New("model_key is required")
	}
	if row.ModelKey != normalizeModelKey(row.ModelKey) {
		return time.Time{}, nil, fmt.Errorf("model_key %q must be lowercase and trimmed", row.ModelKey)
	}
	if strings.TrimSpace(row.Provider) == "" {
		return time.Time{}, nil, errors.New("provider is required")
	}
	if strings.TrimSpace(row.ServiceTier) == "" {
		return time.Time{}, nil, errors.New("service_tier is required")
	}
	if row.ContextTierThresholdTokens < 0 {
		return time.Time{}, nil, fmt.Errorf("context_tier_threshold_tokens %d must be >= 0", row.ContextTierThresholdTokens)
	}
	if strings.TrimSpace(row.PricingSource) == "" {
		return time.Time{}, nil, errors.New("pricing_source is required")
	}
	if row.Priority < 0 {
		return time.Time{}, nil, fmt.Errorf("priority %d must be >= 0", row.Priority)
	}

	from, err := time.Parse(time.RFC3339, row.EffectiveFrom)
	if err != nil {
		return time.Time{}, nil, fmt.Errorf("invalid effective_from %q: %w", row.EffectiveFrom, err)
	}
	var to *time.Time
	if row.EffectiveTo != nil {
		parsedTo, err := time.Parse(time.RFC3339, *row.EffectiveTo)
		if err != nil {
			return time.Time{}, nil, fmt.Errorf("invalid effective_to %q: %w", *row.EffectiveTo, err)
		}
		if !parsedTo.After(from) {
			return time.Time{}, nil, fmt.Errorf("effective_to %q must be after effective_from %q", *row.EffectiveTo, row.EffectiveFrom)
		}
		to = &parsedTo
	}

	if err := validateNonNegativeRate("input", row.InputPer1M); err != nil {
		return time.Time{}, nil, err
	}
	if err := validateNonNegativeRate("output", row.OutputPer1M); err != nil {
		return time.Time{}, nil, err
	}
	if row.CacheReadPer1M != nil {
		if err := validateNonNegativeRate("cache_read", *row.CacheReadPer1M); err != nil {
			return time.Time{}, nil, err
		}
	}
	if row.CacheWrite5mPer1M != nil {
		if err := validateNonNegativeRate("cache_write_5m", *row.CacheWrite5mPer1M); err != nil {
			return time.Time{}, nil, err
		}
	}
	if row.CacheWrite1hPer1M != nil {
		if err := validateNonNegativeRate("cache_write_1h", *row.CacheWrite1hPer1M); err != nil {
			return time.Time{}, nil, err
		}
	}
	if row.SpeedMultiplier != nil {
		r, err := ParseDecimal(*row.SpeedMultiplier)
		if err != nil {
			return time.Time{}, nil, fmt.Errorf("invalid speed_multiplier %q: %w", *row.SpeedMultiplier, err)
		}
		if r.Sign() <= 0 {
			return time.Time{}, nil, fmt.Errorf("speed_multiplier %q must be > 0", *row.SpeedMultiplier)
		}
	}

	return from, to, nil
}

func validateNonNegativeRate(field, val string) error {
	r, err := ParseDecimal(val)
	if err != nil {
		return fmt.Errorf("invalid %s rate %q: %w", field, val, err)
	}
	if r.Sign() < 0 {
		return fmt.Errorf("negative %s rate %q", field, val)
	}
	return nil
}

func normalizeModelKey(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}

func validateNormalizationRules(n NormalizationRules) error {
	seenPrefix := make(map[string]struct{}, len(n.StripProviderPrefixes))
	for i, p := range n.StripProviderPrefixes {
		norm := normalizeModelKey(p)
		if norm == "" || norm != p || !strings.HasSuffix(p, "/") {
			return fmt.Errorf("pricing: normalization.strip_provider_prefixes[%d] %q must be lowercase, trimmed, and end with '/'", i, p)
		}
		if _, dup := seenPrefix[p]; dup {
			return fmt.Errorf("pricing: duplicate normalization.strip_provider_prefixes entry %q", p)
		}
		seenPrefix[p] = struct{}{}
	}

	seenSuffix := make(map[string]struct{}, len(n.StripSuffixes))
	for i, s := range n.StripSuffixes {
		norm := normalizeModelKey(s)
		if norm == "" || norm != s {
			return fmt.Errorf("pricing: normalization.strip_suffixes[%d] %q must be non-empty, lowercase, and trimmed", i, s)
		}
		if _, dup := seenSuffix[s]; dup {
			return fmt.Errorf("pricing: duplicate normalization.strip_suffixes entry %q", s)
		}
		seenSuffix[s] = struct{}{}
	}

	for raw, canon := range n.ServiceTierSynonyms {
		if raw != normalizeModelKey(raw) {
			return fmt.Errorf("pricing: normalization.service_tier_synonyms key %q must be lowercase and trimmed", raw)
		}
		normCanon := normalizeModelKey(canon)
		if normCanon == "" || normCanon != canon {
			return fmt.Errorf("pricing: normalization.service_tier_synonyms[%q] target %q must be non-empty, lowercase, and trimmed", raw, canon)
		}
	}
	return nil
}
