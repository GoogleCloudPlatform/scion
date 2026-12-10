package pricing

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	// CatalogSchemaVersion is the current schema version of snapshot JSON files.
	CatalogSchemaVersion = 1

	// PriorityCatalog is the default priority for checked-in LiteLLM snapshot rows.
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

// Snapshot is one immutable, dated pricing catalog snapshot stored at
// pkg/pricing/snapshots/<YYYY-MM-DD>.json (design §5.6 item 4).
//
// Effective-dated history is derived across ordered snapshots rather than
// mutating prior snapshots: rows inside a snapshot carry no effective_from or
// effective_to fields. Operator overrides carry their own explicit effective
// date bounds.
type Snapshot struct {
	SchemaVersion     int                `json:"schema_version"`
	EffectiveDate     string             `json:"effective_date"`
	Source            CatalogSource      `json:"source"`
	Normalization     NormalizationRules `json:"normalization"`
	Prices            []PriceRow         `json:"prices"`
	ModelAliases      map[string]string  `json:"model_aliases"`
	UnpriceableModels []string           `json:"unpriceable_models"`
}

// CatalogSource records provenance and license attribution for one snapshot.
type CatalogSource struct {
	Name        string `json:"name"`
	Repository  string `json:"repository"`
	File        string `json:"file"`
	CommitSHA   string `json:"commit_sha"`
	RetrievedAt string `json:"retrieved_at"`
	License     string `json:"license"`
	Attribution string `json:"attribution"`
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
// rules emitted into every snapshot.
func DefaultNormalizationRules() NormalizationRules {
	return NormalizationRules{
		StripProviderPrefixes: []string{
			"anthropic/",
			"gemini/",
			"google-vertex/",
			"google/",
			"meta/",
			"openai/",
			"vertex_ai/",
			"xai/",
		},
		StripSuffixes: []string{
			"@default",
			"[1m]",
		},
		ServiceTierSynonyms: map[string]string{
			"":         ServiceTierDefault,
			"standard": ServiceTierDefault,
		},
	}
}

// PriceRow is one pricing row in USD per 1,000,000 tokens. Rates are stored as
// exact decimal strings so both Go and BigQuery NUMERIC consume identical values
// without float64 precision loss.
//
// In immutable snapshot JSON files, EffectiveFrom and EffectiveTo are omitted
// (derived from the ordered snapshot dates). On operator overrides passed to
// WithOverrides, EffectiveFrom is required and EffectiveTo is an optional
// exclusive RFC3339 upper bound.
type PriceRow struct {
	ModelKey                   string  `json:"model_key"`
	Provider                   string  `json:"provider"`
	ServiceTier                string  `json:"service_tier"`
	ContextTierThresholdTokens int64   `json:"context_tier_threshold_tokens"`
	EffectiveFrom              string  `json:"effective_from,omitempty"`
	EffectiveTo                *string `json:"effective_to,omitempty"`
	InputPer1M                 string  `json:"input"`
	OutputPer1M                string  `json:"output"`
	CacheReadPer1M             *string `json:"cache_read"`
	CacheWrite5mPer1M          *string `json:"cache_write_5m"`
	CacheWrite1hPer1M          *string `json:"cache_write_1h"`
	SpeedMultiplier            *string `json:"speed_multiplier,omitempty"`
	PricingSource              string  `json:"pricing_source"`
	Priority                   int     `json:"priority"`
}

// ParseSnapshot parses and validates a JSON-encoded Snapshot.
func ParseSnapshot(data []byte) (*Snapshot, error) {
	var s Snapshot
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, fmt.Errorf("pricing: unmarshal snapshot: %w", err)
	}
	if err := s.Validate(); err != nil {
		return nil, err
	}
	return &s, nil
}

// EffectiveAt parses s.EffectiveDate ("YYYY-MM-DD") as midnight UTC.
func (s *Snapshot) EffectiveAt() (time.Time, error) {
	if s == nil {
		return time.Time{}, errors.New("pricing: nil snapshot")
	}
	t, err := time.Parse("2006-01-02", s.EffectiveDate)
	if err != nil {
		return time.Time{}, fmt.Errorf("pricing: invalid effective_date %q: %w", s.EffectiveDate, err)
	}
	return t.UTC(), nil
}

// Validate checks all structural and semantic invariants of a Snapshot:
//   - schema version, effective_date, provenance metadata, and normalization rules are valid
//   - snapshot rows carry no per-row effective_from/effective_to
//   - all required fields and decimal rates are valid and non-negative
//   - no duplicate (model_key, service_tier, context_tier_threshold_tokens, priority) keys
//   - every alias resolves to a model_key present in prices and does not collide
//     with any model_key in prices or unpriceable_models
//   - unpriceable_models has no empty entries, duplicates, or overlap with prices
func (s *Snapshot) Validate() error {
	if s == nil {
		return errors.New("pricing: nil snapshot")
	}
	if s.SchemaVersion != CatalogSchemaVersion {
		return fmt.Errorf("pricing: unsupported schema_version %d (want %d)", s.SchemaVersion, CatalogSchemaVersion)
	}
	if _, err := time.Parse("2006-01-02", s.EffectiveDate); err != nil {
		return fmt.Errorf("pricing: invalid effective_date %q (want YYYY-MM-DD): %w", s.EffectiveDate, err)
	}
	if strings.TrimSpace(s.Source.CommitSHA) == "" {
		return errors.New("pricing: source.commit_sha is required")
	}
	if strings.TrimSpace(s.Source.RetrievedAt) == "" {
		return errors.New("pricing: source.retrieved_at is required")
	}
	if strings.TrimSpace(s.Source.License) == "" {
		return errors.New("pricing: source.license is required")
	}
	if err := validateNormalizationRules(s.Normalization); err != nil {
		return err
	}

	type rowKey struct {
		modelKey  string
		tier      string
		threshold int64
		priority  int
	}

	knownModels := make(map[string]struct{}, len(s.Prices))
	seenRows := make(map[rowKey]struct{}, len(s.Prices))

	for i, row := range s.Prices {
		if row.EffectiveFrom != "" || row.EffectiveTo != nil {
			return fmt.Errorf("pricing: prices[%d] (%s): snapshot rows must not set effective_from or effective_to", i, row.ModelKey)
		}
		if err := validatePriceRowFields(row); err != nil {
			return fmt.Errorf("pricing: prices[%d] (%s): %w", i, row.ModelKey, err)
		}
		k := rowKey{
			modelKey:  row.ModelKey,
			tier:      row.ServiceTier,
			threshold: row.ContextTierThresholdTokens,
			priority:  row.Priority,
		}
		if _, dup := seenRows[k]; dup {
			return fmt.Errorf("pricing: duplicate row key (%s, tier=%s, threshold=%d, priority=%d)",
				k.modelKey, k.tier, k.threshold, k.priority)
		}
		seenRows[k] = struct{}{}
		knownModels[row.ModelKey] = struct{}{}
	}

	unpriceable := make(map[string]struct{}, len(s.UnpriceableModels))
	for i, m := range s.UnpriceableModels {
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

	for alias, target := range s.ModelAliases {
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
		if _, isRealModel := knownModels[normAlias]; isRealModel {
			return fmt.Errorf("pricing: alias %q shadows existing model_key in prices", alias)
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

func validateOverrideRow(row PriceRow) (time.Time, *time.Time, error) {
	if err := validatePriceRowFields(row); err != nil {
		return time.Time{}, nil, err
	}
	if row.Priority < PriorityOverride {
		return time.Time{}, nil, fmt.Errorf("override priority %d must be >= %d", row.Priority, PriorityOverride)
	}
	normTier := strings.ToLower(strings.TrimSpace(row.ServiceTier))
	if row.ServiceTier != normTier || normTier == "standard" {
		return time.Time{}, nil, fmt.Errorf("override service_tier %q must be canonical lowercase (use %q instead of %q)", row.ServiceTier, ServiceTierDefault, "standard")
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
	return from, to, nil
}

func validatePriceRowFields(row PriceRow) error {
	if strings.TrimSpace(row.ModelKey) == "" {
		return errors.New("model_key is required")
	}
	if row.ModelKey != normalizeModelKey(row.ModelKey) {
		return fmt.Errorf("model_key %q must be lowercase and trimmed", row.ModelKey)
	}
	if strings.TrimSpace(row.Provider) == "" {
		return errors.New("provider is required")
	}
	if strings.TrimSpace(row.ServiceTier) == "" {
		return errors.New("service_tier is required")
	}
	if row.ContextTierThresholdTokens < 0 {
		return fmt.Errorf("context_tier_threshold_tokens %d must be >= 0", row.ContextTierThresholdTokens)
	}
	if strings.TrimSpace(row.PricingSource) == "" {
		return errors.New("pricing_source is required")
	}
	if row.Priority < 0 {
		return fmt.Errorf("priority %d must be >= 0", row.Priority)
	}

	if err := validateNonNegativeRate("input", row.InputPer1M); err != nil {
		return err
	}
	if err := validateNonNegativeRate("output", row.OutputPer1M); err != nil {
		return err
	}
	if row.CacheReadPer1M != nil {
		if err := validateNonNegativeRate("cache_read", *row.CacheReadPer1M); err != nil {
			return err
		}
	}
	if row.CacheWrite5mPer1M != nil {
		if err := validateNonNegativeRate("cache_write_5m", *row.CacheWrite5mPer1M); err != nil {
			return err
		}
	}
	if row.CacheWrite1hPer1M != nil {
		if err := validateNonNegativeRate("cache_write_1h", *row.CacheWrite1hPer1M); err != nil {
			return err
		}
	}
	if row.SpeedMultiplier != nil {
		r, err := ParseDecimal(*row.SpeedMultiplier)
		if err != nil {
			return fmt.Errorf("invalid speed_multiplier %q: %w", *row.SpeedMultiplier, err)
		}
		if r.Sign() <= 0 {
			return fmt.Errorf("speed_multiplier %q must be > 0", *row.SpeedMultiplier)
		}
	}

	return nil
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

func validateSnapshotSequence(snapshots []*Snapshot) error {
	if len(snapshots) == 0 {
		return errors.New("pricing: at least one snapshot is required")
	}
	var prevDate time.Time
	var prevDateStr string
	for i, s := range snapshots {
		if err := s.Validate(); err != nil {
			return fmt.Errorf("pricing: snapshot[%d]: %w", i, err)
		}
		dt, err := s.EffectiveAt()
		if err != nil {
			return fmt.Errorf("pricing: snapshot[%d]: %w", i, err)
		}
		if i > 0 && !dt.After(prevDate) {
			return fmt.Errorf("pricing: snapshot dates must be strictly increasing (%s followed by %s)", prevDateStr, s.EffectiveDate)
		}
		prevDate = dt
		prevDateStr = s.EffectiveDate
	}
	return nil
}
