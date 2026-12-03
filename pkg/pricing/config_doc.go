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
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"
)

const (
	// ConfigFormat is the required top-level "format" identifier for portable
	// Scion pricing configuration documents.
	ConfigFormat = "scion.pricing-config"

	// ConfigVersion is the current supported schema version for portable
	// pricing configuration documents.
	ConfigVersion = 1

	// MaxConfigDocumentBytes caps the raw JSON size of a portable pricing
	// configuration document (2 MiB).
	MaxConfigDocumentBytes = 2 << 20

	// MaxConfigOverrides caps the number of override entries in one document.
	MaxConfigOverrides = 2000

	// MaxConfigAliases caps the number of alias entries in one document.
	MaxConfigAliases = 2000

	// Field length bounds aligned with Hub admin pricing handlers.
	MaxConfigDecimalFieldLen = 64
	MaxConfigModelKeyLen     = 256
	MaxConfigProviderLen     = 128
	MaxConfigNotesLen        = 2000
)

// ErrConfigDocumentTooLarge is returned when a raw pricing configuration
// document exceeds MaxConfigDocumentBytes.
var ErrConfigDocumentTooLarge = errors.New("pricing config document exceeds maximum size")

// ConfigSource is optional read-only provenance metadata emitted on export
// and ignored on import.
type ConfigSource struct {
	HubRevision int64  `json:"hub_revision"`
	ExportedAt  string `json:"exported_at"`
	ConfigValid *bool  `json:"config_valid,omitempty"`
	ConfigError string `json:"config_error,omitempty"`
}

// ConfigOverride represents one user-authored operator pricing override in the
// portable v1 format. It carries no database IDs, timestamps, or actor metadata.
type ConfigOverride struct {
	ModelKey                   string  `json:"model_key"`
	Provider                   string  `json:"provider"`
	ServiceTier                string  `json:"service_tier,omitempty"`
	ContextTierThresholdTokens int64   `json:"context_tier_threshold_tokens"`
	EffectiveFrom              string  `json:"effective_from"`
	EffectiveTo                *string `json:"effective_to,omitempty"`
	InputPer1M                 string  `json:"input_per_1m"`
	OutputPer1M                string  `json:"output_per_1m"`
	CacheReadPer1M             *string `json:"cache_read_per_1m,omitempty"`
	CacheWrite5mPer1M          *string `json:"cache_write_5m_per_1m,omitempty"`
	CacheWrite1hPer1M          *string `json:"cache_write_1h_per_1m,omitempty"`
	SpeedMultiplier            *string `json:"speed_multiplier,omitempty"`
	Priority                   *int    `json:"priority,omitempty"`
	PricingSource              string  `json:"pricing_source,omitempty"`
	Notes                      string  `json:"notes,omitempty"`
}

// ConfigAlias represents one user-authored operator model alias in the
// portable v1 format. It carries no database IDs, timestamps, or actor metadata.
type ConfigAlias struct {
	Alias    string `json:"alias"`
	ModelKey string `json:"model_key"`
	Notes    string `json:"notes,omitempty"`
}

// ConfigDocument is the portable JSON v1 representation of Hub operator
// pricing configuration (overrides and aliases).
type ConfigDocument struct {
	Format    string           `json:"format"`
	Version   int              `json:"version"`
	Source    *ConfigSource    `json:"source,omitempty"`
	Overrides []ConfigOverride `json:"overrides"`
	Aliases   []ConfigAlias    `json:"aliases"`
}

// ConfigProblem describes a single validation issue at a JSON Pointer
// (RFC 6901) location inside a ConfigDocument.
type ConfigProblem struct {
	Location string `json:"location"`
	Message  string `json:"message"`
}

// ConfigValidationError aggregates one or more ConfigProblems produced while
// parsing or validating a portable pricing configuration document.
type ConfigValidationError struct {
	Problems []ConfigProblem
}

func (e *ConfigValidationError) Error() string {
	if len(e.Problems) == 0 {
		return "pricing config validation failed"
	}
	if len(e.Problems) == 1 {
		p := e.Problems[0]
		if p.Location == "" {
			return p.Message
		}
		return fmt.Sprintf("%s: %s", p.Location, p.Message)
	}
	first := e.Problems[0]
	if first.Location == "" {
		return fmt.Sprintf("%s (and %d more problem(s))", first.Message, len(e.Problems)-1)
	}
	return fmt.Sprintf("%s: %s (and %d more problem(s))", first.Location, first.Message, len(e.Problems)-1)
}

// CanonicalOverride is a validated, canonicalized override ready for storage
// or resolver construction.
type CanonicalOverride struct {
	ModelKey                   string
	Provider                   string
	ServiceTier                string
	ContextTierThresholdTokens int64
	EffectiveFrom              time.Time
	EffectiveTo                *time.Time
	InputPer1M                 string
	OutputPer1M                string
	CacheReadPer1M             *string
	CacheWrite5mPer1M          *string
	CacheWrite1hPer1M          *string
	SpeedMultiplier            *string
	Priority                   int
	PricingSource              string
	Notes                      string
}

// ToPriceRow converts a CanonicalOverride to a PriceRow for Resolver construction.
func (o CanonicalOverride) ToPriceRow() PriceRow {
	var effTo *string
	if o.EffectiveTo != nil {
		s := o.EffectiveTo.UTC().Format(time.RFC3339)
		effTo = &s
	}
	return PriceRow{
		ModelKey:                   o.ModelKey,
		Provider:                   o.Provider,
		ServiceTier:                o.ServiceTier,
		ContextTierThresholdTokens: o.ContextTierThresholdTokens,
		EffectiveFrom:              o.EffectiveFrom.UTC().Format(time.RFC3339),
		EffectiveTo:                effTo,
		InputPer1M:                 o.InputPer1M,
		OutputPer1M:                o.OutputPer1M,
		CacheReadPer1M:             o.CacheReadPer1M,
		CacheWrite5mPer1M:          o.CacheWrite5mPer1M,
		CacheWrite1hPer1M:          o.CacheWrite1hPer1M,
		SpeedMultiplier:            o.SpeedMultiplier,
		PricingSource:              o.PricingSource,
		Priority:                   o.Priority,
	}
}

// CanonicalConfig is the fully validated, canonicalized result of parsing and
// validating a portable ConfigDocument.
type CanonicalConfig struct {
	Overrides []CanonicalOverride
	Aliases   []ConfigAlias
}

// wireConfigDocument is used for strict decoding so that unknown fields at
// top-level, in overrides, or in aliases are rejected while the read-only
// "source" object is ignored on import.
type wireConfigDocument struct {
	Format    *string          `json:"format"`
	Version   *int             `json:"version"`
	Source    json.RawMessage  `json:"source,omitempty"`
	Overrides []ConfigOverride `json:"overrides"`
	Aliases   []ConfigAlias    `json:"aliases"`
}

// ParseConfigDocument strictly decodes a portable pricing configuration JSON
// document, enforcing MaxConfigDocumentBytes, disallowing unknown fields and
// trailing tokens, checking format/version and entry count limits, and
// discarding the read-only source block.
func ParseConfigDocument(data []byte) (*ConfigDocument, error) {
	if len(data) > MaxConfigDocumentBytes {
		return nil, fmt.Errorf("%w (%d bytes > limit %d bytes)", ErrConfigDocumentTooLarge, len(data), MaxConfigDocumentBytes)
	}
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, &ConfigValidationError{
			Problems: []ConfigProblem{{Location: "", Message: "document is empty"}},
		}
	}
	if trimmed[0] != '{' {
		return nil, &ConfigValidationError{
			Problems: []ConfigProblem{{Location: "", Message: "document must be a JSON object"}},
		}
	}

	var wire wireConfigDocument
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&wire); err != nil {
		return nil, &ConfigValidationError{
			Problems: []ConfigProblem{{Location: "", Message: fmt.Sprintf("invalid JSON: %v", err)}},
		}
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return nil, &ConfigValidationError{
			Problems: []ConfigProblem{{Location: "", Message: "unexpected trailing data after JSON document"}},
		}
	}

	var problems []ConfigProblem
	if wire.Format == nil || strings.TrimSpace(*wire.Format) == "" {
		problems = append(problems, ConfigProblem{
			Location: "/format",
			Message:  fmt.Sprintf("format is required and must be %q", ConfigFormat),
		})
	} else if *wire.Format != ConfigFormat {
		problems = append(problems, ConfigProblem{
			Location: "/format",
			Message:  fmt.Sprintf("unsupported format %q (expected %q)", *wire.Format, ConfigFormat),
		})
	}

	if wire.Version == nil {
		problems = append(problems, ConfigProblem{
			Location: "/version",
			Message:  fmt.Sprintf("version is required and must be %d", ConfigVersion),
		})
	} else if *wire.Version != ConfigVersion {
		problems = append(problems, ConfigProblem{
			Location: "/version",
			Message:  fmt.Sprintf("unsupported version %d (expected %d)", *wire.Version, ConfigVersion),
		})
	}

	if len(wire.Source) > 0 {
		srcTrimmed := bytes.TrimSpace(wire.Source)
		if !bytes.Equal(srcTrimmed, []byte("null")) && (len(srcTrimmed) == 0 || srcTrimmed[0] != '{') {
			problems = append(problems, ConfigProblem{
				Location: "/source",
				Message:  "source must be a JSON object or null",
			})
		}
	}

	if len(wire.Overrides) > MaxConfigOverrides {
		problems = append(problems, ConfigProblem{
			Location: "/overrides",
			Message:  fmt.Sprintf("overrides count %d exceeds maximum of %d", len(wire.Overrides), MaxConfigOverrides),
		})
	}
	if len(wire.Aliases) > MaxConfigAliases {
		problems = append(problems, ConfigProblem{
			Location: "/aliases",
			Message:  fmt.Sprintf("aliases count %d exceeds maximum of %d", len(wire.Aliases), MaxConfigAliases),
		})
	}

	if len(problems) > 0 {
		return nil, &ConfigValidationError{Problems: problems}
	}

	overrides := wire.Overrides
	if overrides == nil {
		overrides = []ConfigOverride{}
	}
	aliases := wire.Aliases
	if aliases == nil {
		aliases = []ConfigAlias{}
	}

	return &ConfigDocument{
		Format:    *wire.Format,
		Version:   *wire.Version,
		Source:    nil, // source is read-only and ignored on import
		Overrides: overrides,
		Aliases:   aliases,
	}, nil
}

// ParseAndValidateConfigDocument parses and fully validates data against the
// embedded default pricing snapshots.
func ParseAndValidateConfigDocument(data []byte) (*CanonicalConfig, error) {
	doc, err := ParseConfigDocument(data)
	if err != nil {
		return nil, err
	}
	return ValidateConfigDocumentDefault(doc)
}

// ValidateConfigDocumentDefault validates doc against the embedded default
// pricing snapshots.
func ValidateConfigDocumentDefault(doc *ConfigDocument) (*CanonicalConfig, error) {
	snaps, err := DefaultSnapshots()
	if err != nil {
		return nil, err
	}
	return ValidateConfigDocument(doc, snaps)
}

// ValidateConfigDocument validates every override and alias in doc against
// snapshots, reporting all problems found with JSON Pointer locations. It
// finishes with a full NewResolver check as a fail-closed safety net.
func ValidateConfigDocument(doc *ConfigDocument, snapshots []*Snapshot) (*CanonicalConfig, error) {
	if doc == nil {
		return nil, &ConfigValidationError{
			Problems: []ConfigProblem{{Location: "", Message: "document is nil"}},
		}
	}
	if err := validateSnapshotSequence(snapshots); err != nil {
		return nil, err
	}

	var problems []ConfigProblem
	if doc.Format != ConfigFormat {
		problems = append(problems, ConfigProblem{
			Location: "/format",
			Message:  fmt.Sprintf("unsupported format %q (expected %q)", doc.Format, ConfigFormat),
		})
	}
	if doc.Version != ConfigVersion {
		problems = append(problems, ConfigProblem{
			Location: "/version",
			Message:  fmt.Sprintf("unsupported version %d (expected %d)", doc.Version, ConfigVersion),
		})
	}
	if len(doc.Overrides) > MaxConfigOverrides {
		problems = append(problems, ConfigProblem{
			Location: "/overrides",
			Message:  fmt.Sprintf("overrides count %d exceeds maximum of %d", len(doc.Overrides), MaxConfigOverrides),
		})
	}
	if len(doc.Aliases) > MaxConfigAliases {
		problems = append(problems, ConfigProblem{
			Location: "/aliases",
			Message:  fmt.Sprintf("aliases count %d exceeds maximum of %d", len(doc.Aliases), MaxConfigAliases),
		})
	}
	if len(problems) > 0 {
		return nil, &ConfigValidationError{Problems: problems}
	}

	// Build snapshot lookup tables matching NewResolver.
	allKnownModels := make(map[string]struct{})
	allUnpriceable := make(map[string]struct{})
	allSnapshotAliases := make(map[string]map[string]struct{})
	compiledSnaps := make([]compiledSnapshot, len(snapshots))

	for i, s := range snapshots {
		cs := compiledSnapshot{
			effectiveDate: s.EffectiveDate,
			stripPrefixes: append([]string(nil), s.Normalization.StripProviderPrefixes...),
			stripSuffixes: append([]string(nil), s.Normalization.StripSuffixes...),
		}
		for _, row := range s.Prices {
			allKnownModels[row.ModelKey] = struct{}{}
		}
		for k, v := range s.ModelAliases {
			nk := normalizeModelKey(k)
			nv := normalizeModelKey(v)
			targets, ok := allSnapshotAliases[nk]
			if !ok {
				targets = make(map[string]struct{}, 1)
				allSnapshotAliases[nk] = targets
			}
			targets[nv] = struct{}{}
		}
		for _, m := range s.UnpriceableModels {
			allUnpriceable[normalizeModelKey(m)] = struct{}{}
		}
		compiledSnaps[i] = cs
	}

	type indexedOverride struct {
		idx int
		ov  CanonicalOverride
	}
	canonicalOverrides := make([]CanonicalOverride, 0, len(doc.Overrides))
	validOverrides := make([]indexedOverride, 0, len(doc.Overrides))

	for i, ov := range doc.Overrides {
		prefix := fmt.Sprintf("/overrides/%d", i)
		entryProblems := 0
		addProb := func(field, msg string) {
			entryProblems++
			loc := prefix
			if field != "" {
				loc = prefix + "/" + field
			}
			problems = append(problems, ConfigProblem{Location: loc, Message: msg})
		}

		// model_key
		if strings.TrimSpace(ov.ModelKey) == "" {
			addProb("model_key", "model_key is required")
		} else if len(ov.ModelKey) > MaxConfigModelKeyLen {
			addProb("model_key", fmt.Sprintf("model_key exceeds maximum length of %d bytes", MaxConfigModelKeyLen))
		} else if norm := normalizeModelKey(ov.ModelKey); ov.ModelKey != norm {
			addProb("model_key", fmt.Sprintf("model_key %q must be lowercase and trimmed (%q)", ov.ModelKey, norm))
		} else if _, isUnpriceable := allUnpriceable[norm]; isUnpriceable {
			addProb("model_key", fmt.Sprintf("model_key %q targets an unpriceable model", ov.ModelKey))
		}

		// provider
		if strings.TrimSpace(ov.Provider) == "" {
			addProb("provider", "provider is required")
		} else if len(ov.Provider) > MaxConfigProviderLen {
			addProb("provider", fmt.Sprintf("provider exceeds maximum length of %d bytes", MaxConfigProviderLen))
		}

		// service_tier
		serviceTier := ov.ServiceTier
		if serviceTier == "" {
			serviceTier = ServiceTierDefault
		}
		if len(serviceTier) > MaxConfigProviderLen {
			addProb("service_tier", fmt.Sprintf("service_tier exceeds maximum length of %d bytes", MaxConfigProviderLen))
		} else {
			normTier := strings.ToLower(strings.TrimSpace(serviceTier))
			if serviceTier != normTier || normTier == "standard" {
				addProb("service_tier", fmt.Sprintf("service_tier %q must be canonical lowercase (use %q instead of %q)", serviceTier, ServiceTierDefault, "standard"))
			}
		}

		// context_tier_threshold_tokens
		if ov.ContextTierThresholdTokens < 0 {
			addProb("context_tier_threshold_tokens", fmt.Sprintf("context_tier_threshold_tokens %d must be >= 0", ov.ContextTierThresholdTokens))
		}

		// effective_from / effective_to
		var effFrom time.Time
		effFromOK := false
		if strings.TrimSpace(ov.EffectiveFrom) == "" {
			addProb("effective_from", "effective_from is required (RFC3339)")
		} else {
			parsed, err := time.Parse(time.RFC3339, ov.EffectiveFrom)
			if err != nil {
				addProb("effective_from", fmt.Sprintf("invalid effective_from %q: %v", ov.EffectiveFrom, err))
			} else if parsed.Truncate(time.Second) != parsed {
				addProb("effective_from", fmt.Sprintf("effective_from %q must be whole-second RFC3339 without fractional seconds", ov.EffectiveFrom))
			} else {
				effFrom = parsed.UTC()
				effFromOK = true
			}
		}

		var effTo *time.Time
		if ov.EffectiveTo != nil {
			parsedTo, err := time.Parse(time.RFC3339, *ov.EffectiveTo)
			if err != nil {
				addProb("effective_to", fmt.Sprintf("invalid effective_to %q: %v", *ov.EffectiveTo, err))
			} else if parsedTo.Truncate(time.Second) != parsedTo {
				addProb("effective_to", fmt.Sprintf("effective_to %q must be whole-second RFC3339 without fractional seconds", *ov.EffectiveTo))
			} else {
				t := parsedTo.UTC()
				if effFromOK && !t.After(effFrom) {
					addProb("effective_to", fmt.Sprintf("effective_to %q must be after effective_from %q", *ov.EffectiveTo, ov.EffectiveFrom))
				} else {
					effTo = &t
				}
			}
		}

		// priority
		priority := PriorityOverride
		if ov.Priority != nil {
			priority = *ov.Priority
		}
		if priority < PriorityOverride {
			addProb("priority", fmt.Sprintf("priority %d must be >= %d", priority, PriorityOverride))
		}

		// pricing_source
		pricingSource := PricingSourceOverride
		if ov.PricingSource != "" && ov.PricingSource != PricingSourceOverride {
			addProb("pricing_source", fmt.Sprintf("pricing_source must be %q", PricingSourceOverride))
		}

		// notes
		notes := strings.TrimSpace(ov.Notes)
		if len(notes) > MaxConfigNotesLen {
			addProb("notes", fmt.Sprintf("notes exceeds maximum length of %d bytes", MaxConfigNotesLen))
		}

		// decimal rates
		inputPer1M, err := canonicalizeConfigDecimal("input_per_1m", ov.InputPer1M, true)
		if err != nil {
			addProb("input_per_1m", err.Error())
		}
		outputPer1M, err := canonicalizeConfigDecimal("output_per_1m", ov.OutputPer1M, true)
		if err != nil {
			addProb("output_per_1m", err.Error())
		}
		cacheRead, err := canonicalizeOptionalConfigDecimal("cache_read_per_1m", ov.CacheReadPer1M, true)
		if err != nil {
			addProb("cache_read_per_1m", err.Error())
		}
		cacheWrite5m, err := canonicalizeOptionalConfigDecimal("cache_write_5m_per_1m", ov.CacheWrite5mPer1M, true)
		if err != nil {
			addProb("cache_write_5m_per_1m", err.Error())
		}
		cacheWrite1h, err := canonicalizeOptionalConfigDecimal("cache_write_1h_per_1m", ov.CacheWrite1hPer1M, true)
		if err != nil {
			addProb("cache_write_1h_per_1m", err.Error())
		}
		speedMult, err := canonicalizeOptionalConfigDecimal("speed_multiplier", ov.SpeedMultiplier, false)
		if err != nil {
			addProb("speed_multiplier", err.Error())
		}

		if entryProblems == 0 {
			co := CanonicalOverride{
				ModelKey:                   ov.ModelKey,
				Provider:                   ov.Provider,
				ServiceTier:                serviceTier,
				ContextTierThresholdTokens: ov.ContextTierThresholdTokens,
				EffectiveFrom:              effFrom,
				EffectiveTo:                effTo,
				InputPer1M:                 inputPer1M,
				OutputPer1M:                outputPer1M,
				CacheReadPer1M:             cacheRead,
				CacheWrite5mPer1M:          cacheWrite5m,
				CacheWrite1hPer1M:          cacheWrite1h,
				SpeedMultiplier:            speedMult,
				Priority:                   priority,
				PricingSource:              pricingSource,
				Notes:                      notes,
			}
			canonicalOverrides = append(canonicalOverrides, co)
			validOverrides = append(validOverrides, indexedOverride{idx: i, ov: co})
			allKnownModels[co.ModelKey] = struct{}{}
		}
	}

	// Check effective-window overlaps across valid override rows.
	type overlapKey struct {
		modelKey  string
		tier      string
		threshold int64
		priority  int
	}
	groups := make(map[overlapKey][]indexedOverride)
	for _, item := range validOverrides {
		k := overlapKey{
			modelKey:  item.ov.ModelKey,
			tier:      item.ov.ServiceTier,
			threshold: item.ov.ContextTierThresholdTokens,
			priority:  item.ov.Priority,
		}
		groups[k] = append(groups[k], item)
	}
	// Deterministic key order for stable error reporting.
	keys := make([]overlapKey, 0, len(groups))
	for k := range groups {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].modelKey != keys[j].modelKey {
			return keys[i].modelKey < keys[j].modelKey
		}
		if keys[i].tier != keys[j].tier {
			return keys[i].tier < keys[j].tier
		}
		if keys[i].threshold != keys[j].threshold {
			return keys[i].threshold < keys[j].threshold
		}
		return keys[i].priority > keys[j].priority
	})
	for _, k := range keys {
		list := groups[k]
		if len(list) < 2 {
			continue
		}
		sort.Slice(list, func(i, j int) bool {
			if !list[i].ov.EffectiveFrom.Equal(list[j].ov.EffectiveFrom) {
				return list[i].ov.EffectiveFrom.Before(list[j].ov.EffectiveFrom)
			}
			return list[i].idx < list[j].idx
		})
		for j := 1; j < len(list); j++ {
			prev := list[j-1]
			curr := list[j]
			if prev.ov.EffectiveTo == nil || curr.ov.EffectiveFrom.Before(*prev.ov.EffectiveTo) {
				reportIdx := curr.idx
				otherIdx := prev.idx
				if reportIdx < otherIdx {
					reportIdx, otherIdx = otherIdx, reportIdx
				}
				problems = append(problems, ConfigProblem{
					Location: fmt.Sprintf("/overrides/%d", reportIdx),
					Message: fmt.Sprintf(
						"overlapping effective window with /overrides/%d for (%s, service_tier=%s, context_tier_threshold_tokens=%d, priority=%d)",
						otherIdx, k.modelKey, k.tier, k.threshold, k.priority,
					),
				})
			}
		}
	}

	// Validate aliases.
	seenAliases := make(map[string]int, len(doc.Aliases))
	canonicalAliases := make([]ConfigAlias, 0, len(doc.Aliases))
	for i, al := range doc.Aliases {
		prefix := fmt.Sprintf("/aliases/%d", i)
		entryProblems := 0
		addProb := func(field, msg string) {
			entryProblems++
			problems = append(problems, ConfigProblem{Location: prefix + "/" + field, Message: msg})
		}

		aliasValid := false
		nk := normalizeModelKey(al.Alias)
		if nk == "" {
			addProb("alias", "alias is required")
		} else if len(al.Alias) > MaxConfigModelKeyLen {
			addProb("alias", fmt.Sprintf("alias exceeds maximum length of %d bytes", MaxConfigModelKeyLen))
		} else if al.Alias != nk {
			addProb("alias", fmt.Sprintf("alias %q must be lowercase and trimmed (%q)", al.Alias, nk))
		} else {
			aliasValid = true
		}

		targetValid := false
		nv := normalizeModelKey(al.ModelKey)
		if nv == "" {
			addProb("model_key", "model_key is required")
		} else if len(al.ModelKey) > MaxConfigModelKeyLen {
			addProb("model_key", fmt.Sprintf("model_key exceeds maximum length of %d bytes", MaxConfigModelKeyLen))
		} else if al.ModelKey != nv {
			addProb("model_key", fmt.Sprintf("model_key %q must be lowercase and trimmed (%q)", al.ModelKey, nv))
		} else {
			targetValid = true
		}

		notes := strings.TrimSpace(al.Notes)
		if len(notes) > MaxConfigNotesLen {
			addProb("notes", fmt.Sprintf("notes exceeds maximum length of %d bytes", MaxConfigNotesLen))
		}

		if aliasValid {
			if firstIdx, dup := seenAliases[nk]; dup {
				addProb("alias", fmt.Sprintf("duplicate alias %q (first defined at /aliases/%d)", al.Alias, firstIdx))
			} else {
				seenAliases[nk] = i
			}
			if targetValid && nk == nv {
				addProb("alias", fmt.Sprintf("alias %q is a self-alias", al.Alias))
			}
			if _, isUnpriceable := allUnpriceable[nk]; isUnpriceable {
				addProb("alias", fmt.Sprintf("alias %q conflicts with unpriceable_models", al.Alias))
			}
			if _, isRealModel := allKnownModels[nk]; isRealModel {
				addProb("alias", fmt.Sprintf("alias %q shadows existing model_key", al.Alias))
			}
			if targetValid {
				if snapTargets, isSnapAlias := allSnapshotAliases[nk]; isSnapAlias {
					for snapTarget := range snapTargets {
						if snapTarget != nv {
							addProb("alias", fmt.Sprintf("alias %q conflicts with snapshot alias targeting %q", al.Alias, snapTarget))
							break
						}
					}
				}
			}
			shadowed := false
			for sIdx := range compiledSnaps {
				if shadowed {
					break
				}
				for _, form := range normalisedAliasForms(&compiledSnaps[sIdx], nk) {
					if _, isUnpriceable := allUnpriceable[form]; isUnpriceable {
						addProb("alias", fmt.Sprintf("alias %q normalizes to unpriceable model %q", al.Alias, form))
						shadowed = true
						break
					}
					if _, isRealModel := allKnownModels[form]; isRealModel {
						addProb("alias", fmt.Sprintf("alias %q normalizes to existing model_key %q", al.Alias, form))
						shadowed = true
						break
					}
					if _, isSnapAlias := allSnapshotAliases[form]; isSnapAlias {
						addProb("alias", fmt.Sprintf("alias %q normalizes to snapshot alias %q", al.Alias, form))
						shadowed = true
						break
					}
				}
			}
		}

		if targetValid {
			if _, targetIsSnapAlias := allSnapshotAliases[nv]; targetIsSnapAlias {
				addProb("model_key", fmt.Sprintf("model_key %q is a snapshot alias (alias chains are forbidden)", al.ModelKey))
			} else if _, exists := allKnownModels[nv]; !exists {
				addProb("model_key", fmt.Sprintf("model_key %q is not a known model in snapshots or overrides", al.ModelKey))
			}
		}

		if entryProblems == 0 {
			canonicalAliases = append(canonicalAliases, ConfigAlias{
				Alias:    al.Alias,
				ModelKey: al.ModelKey,
				Notes:    notes,
			})
		}
	}

	if len(problems) > 0 {
		return nil, &ConfigValidationError{Problems: problems}
	}

	// Fail-closed safety net: verify the canonical candidate builds a valid
	// Resolver through the single canonical NewResolver path.
	rows := make([]PriceRow, len(canonicalOverrides))
	for i, ov := range canonicalOverrides {
		rows[i] = ov.ToPriceRow()
	}
	aliasMap := make(map[string]string, len(canonicalAliases))
	for _, al := range canonicalAliases {
		aliasMap[al.Alias] = al.ModelKey
	}
	if _, err := NewResolver(snapshots, WithOverrides(rows), WithAliases(aliasMap)); err != nil {
		return nil, &ConfigValidationError{
			Problems: []ConfigProblem{{Location: "", Message: err.Error()}},
		}
	}

	return &CanonicalConfig{
		Overrides: canonicalOverrides,
		Aliases:   canonicalAliases,
	}, nil
}

func canonicalizeConfigDecimal(field, raw string, allowZero bool) (string, error) {
	if strings.TrimSpace(raw) == "" {
		return "", fmt.Errorf("%s is required", field)
	}
	if len(raw) > MaxConfigDecimalFieldLen {
		return "", fmt.Errorf("%s exceeds maximum length of %d bytes", field, MaxConfigDecimalFieldLen)
	}
	r, err := ParseDecimal(raw)
	if err != nil {
		return "", fmt.Errorf("invalid %s: %v", field, err)
	}
	if allowZero {
		if r.Sign() < 0 {
			return "", fmt.Errorf("negative %s rate %q", field, raw)
		}
	} else {
		if r.Sign() <= 0 {
			return "", fmt.Errorf("%s %q must be > 0", field, raw)
		}
	}
	canon, err := FormatExactDecimal(r)
	if err != nil {
		return "", fmt.Errorf("invalid %s: %v", field, err)
	}
	return canon, nil
}

func canonicalizeOptionalConfigDecimal(field string, raw *string, allowZero bool) (*string, error) {
	if raw == nil {
		return nil, nil
	}
	canon, err := canonicalizeConfigDecimal(field, *raw, allowZero)
	if err != nil {
		return nil, err
	}
	return &canon, nil
}
