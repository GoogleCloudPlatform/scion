package gen

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/pricing"
)

const (
	// DefaultEffectiveFrom is the epoch timestamp used for baseline snapshot rows
	// so historical and current usage events match until superseded by dated rows.
	DefaultEffectiveFrom = "1970-01-01T00:00:00Z"

	// LiteLLMRepository is the canonical upstream repository URL.
	LiteLLMRepository = "https://github.com/BerriAI/litellm"
	// LiteLLMFile is the upstream JSON filename.
	LiteLLMFile = "model_prices_and_context_window.json"
	// LiteLLMLicense is the upstream license identifier.
	LiteLLMLicense = "MIT"
	// LiteLLMAttribution is the verbatim license attribution recorded in catalog.json.
	LiteLLMAttribution = "Derived from BerriAI/litellm model_prices_and_context_window.json — Copyright (c) 2023 Berri AI (MIT License)"
)

// Options controls deterministic catalog generation from a LiteLLM JSON payload.
type Options struct {
	CommitSHA   string
	RetrievedAt string
	// Previous, when non-nil, merges the new snapshot onto an existing catalog
	// to preserve effective-dated price history.
	//
	// Piecewise-equality invariant: over every snapshot k's validity window
	// [D_k, D_{k+1}), lookups against the merged catalog equal lookups against
	// the standalone catalog of snapshot k. The sole documented exception is a
	// model absent entirely from a later snapshot (zero rows for model_key),
	// whose last open series stay open with their last rates until the model
	// reappears. Any series that is new or re-added when Previous != nil starts
	// at D_k (TransitionAt, never 1970-01-01T00:00:00Z); 1970 applies only to
	// the initial snapshot (Previous == nil).
	Previous *pricing.Catalog
	// TransitionAt is the optional RFC3339 UTC timestamp used when closing prior
	// open rows and opening changed rows against Previous. Ignored when Previous
	// is nil; defaults to RetrievedAt + "T00:00:00Z".
	TransitionAt string
}

// ProviderRule defines one first-party provider in precedence order.
type ProviderRule struct {
	// LiteLLMProvider is the exact litellm_provider value in LiteLLM JSON.
	LiteLLMProvider string
	// CanonicalProvider is the provider string recorded in catalog.json.
	CanonicalProvider string
	// StripPrefix is an optional provider prefix stripped from LiteLLM keys.
	StripPrefix string
	// ModelPrefixes is the explicit allowlist of canonical model_key prefixes.
	ModelPrefixes []string
}

// DefaultProviderRules is the explicit, ordered first-party include list scoped
// to models used by Scion harnesses. Earlier entries win when multiple providers
// define the same canonical model_key (e.g. gemini over vertex_ai).
//
// Resellers and third-party aggregators (bedrock*, azure*, vertex_ai-anthropic_models,
// openrouter, fireworks_ai, together_ai, github_copilot, etc.) are excluded.
var DefaultProviderRules = []ProviderRule{
	{
		LiteLLMProvider:   "anthropic",
		CanonicalProvider: "anthropic",
		StripPrefix:       "anthropic/",
		ModelPrefixes:     []string{"claude-"},
	},
	{
		LiteLLMProvider:   "openai",
		CanonicalProvider: "openai",
		StripPrefix:       "openai/",
		ModelPrefixes:     []string{"gpt-", "o1", "o3", "o4", "codex"},
	},
	{
		LiteLLMProvider:   "gemini",
		CanonicalProvider: "gemini",
		StripPrefix:       "gemini/",
		ModelPrefixes:     []string{"gemini-"},
	},
	{
		LiteLLMProvider:   "vertex_ai",
		CanonicalProvider: "vertex_ai",
		StripPrefix:       "vertex_ai/",
		ModelPrefixes:     []string{"gemini-"},
	},
	{
		LiteLLMProvider:   "vertex_ai-language-models",
		CanonicalProvider: "vertex_ai",
		StripPrefix:       "vertex_ai/",
		ModelPrefixes:     []string{"gemini-"},
	},
	{
		LiteLLMProvider:   "xai",
		CanonicalProvider: "xai",
		StripPrefix:       "xai/",
		ModelPrefixes:     []string{"grok-"},
	},
	{
		LiteLLMProvider:   "meta",
		CanonicalProvider: "meta",
		StripPrefix:       "meta/",
		ModelPrefixes:     []string{"muse-"},
	},
}

// ExcludedKeySubstrings filters out non-text-coding modalities (audio, image,
// realtime/live streaming, TTS, transcription, search-api) that are not priced
// via standard text token accounting in Scion harnesses.
var ExcludedKeySubstrings = []string{
	"audio",
	"realtime",
	"tts",
	"transcribe",
	"image",
	"live",
	"whisper",
	"search-api",
}

// DefaultUnpriceableModels lists bare family names and size aliases that cannot
// be honestly mapped to a single model's token rates.
var DefaultUnpriceableModels = []string{
	"auto",
	"claude",
	"claude-fable",
	"claude-haiku",
	"claude-mythos",
	"claude-opus",
	"claude-sonnet",
	"codex",
	"default",
	"extra-large",
	"flash",
	"gemini",
	"gemini-flash",
	"gemini-pro",
	"gpt",
	"grok",
	"haiku",
	"large",
	"medium",
	"muse",
	"opus",
	"pro",
	"small",
	"sonnet",
}

// harnessEffortAliases maps Scion harness effort-suffixed model IDs (e.g. from
// harnesses/antigravity/config.yaml) to their underlying canonical model_key
// when that model_key is present in the generated catalog.
var harnessEffortAliases = map[string]string{
	"gemini-4-hydrogen-low":    "gemini-4-hydrogen",
	"gemini-4-hydrogen-medium": "gemini-4-hydrogen",
	"gemini-4-hydrogen-high":   "gemini-4-hydrogen",
	"gemini-4-neon-low":        "gemini-4-neon",
	"gemini-4-neon-medium":     "gemini-4-neon",
	"gemini-4-neon-high":       "gemini-4-neon",
}

var (
	// Matches LiteLLM token-cost keys for supported metrics, optional context-tier
	// threshold (_above_<N>k_tokens), and optional interactive service tier
	// (_priority or _flex). Non-interactive tiers (_batches, _decisions, _ultrafast,
	// _balanced) and 12hr cache write are intentionally excluded.
	costKeyPattern = regexp.MustCompile(
		`^(input_cost_per_token|output_cost_per_token|cache_read_input_token_cost|cache_creation_input_token_cost_above_1hr|cache_creation_input_token_cost)(?:_above_(\d+)k_tokens)?(?:_(priority|flex))?$`,
	)

	// Matches claude-<family>-<major>-<minor> (e.g. claude-haiku-4-5) so we can
	// emit dot-versioned aliases (claude-haiku-4.5) used by Copilot CLI.
	claudeDashVersionPattern = regexp.MustCompile(`^(claude-[a-z]+-\d+)-(\d+)$`)
)

type rawCandidate struct {
	rawKey       string
	canonicalKey string
	providerRank int
	provider     string
	had1MSuffix  bool
	hadPrefix    bool
	fields       map[string]any
}

type tierKey struct {
	serviceTier string
	threshold   int64
}

type tierRates struct {
	input        string
	hasInput     bool
	output       string
	hasOutput    bool
	cacheRead    *string
	cacheWrite5m *string
	cacheWrite1h *string
}

// Generate transforms raw LiteLLM model_prices_and_context_window.json bytes
// into a validated, deterministically sorted pricing.Catalog.
func Generate(litellmJSON []byte, opts Options) (*pricing.Catalog, error) {
	if strings.TrimSpace(opts.CommitSHA) == "" {
		return nil, errors.New("pricinggen: CommitSHA is required")
	}
	retrievedAt := strings.TrimSpace(opts.RetrievedAt)
	if retrievedAt == "" {
		return nil, errors.New("pricinggen: RetrievedAt is required")
	}
	if _, err := time.Parse("2006-01-02", retrievedAt); err != nil {
		return nil, fmt.Errorf("pricinggen: invalid RetrievedAt %q (want YYYY-MM-DD): %w", retrievedAt, err)
	}
	var transitionAt string
	var transitionTime time.Time
	if opts.Previous != nil {
		if err := opts.Previous.Validate(); err != nil {
			return nil, fmt.Errorf("pricinggen: invalid previous catalog: %w", err)
		}
		transitionAt = strings.TrimSpace(opts.TransitionAt)
		if transitionAt == "" {
			transitionAt = retrievedAt + "T00:00:00Z"
		}
		var err error
		transitionTime, err = time.Parse(time.RFC3339, transitionAt)
		if err != nil {
			return nil, fmt.Errorf("pricinggen: invalid TransitionAt %q: %w", transitionAt, err)
		}
		transitionAt = transitionTime.UTC().Format(time.RFC3339)
	}
	effectiveFrom := DefaultEffectiveFrom

	rawTop := make(map[string]json.RawMessage)
	if err := json.Unmarshal(litellmJSON, &rawTop); err != nil {
		return nil, fmt.Errorf("pricinggen: parse LiteLLM JSON: %w", err)
	}

	rulesByProvider := make(map[string]struct {
		rank int
		rule ProviderRule
	}, len(DefaultProviderRules))
	for i, r := range DefaultProviderRules {
		rulesByProvider[r.LiteLLMProvider] = struct {
			rank int
			rule ProviderRule
		}{rank: i, rule: r}
	}

	// Deterministic iteration over raw keys.
	rawKeys := make([]string, 0, len(rawTop))
	for k := range rawTop {
		rawKeys = append(rawKeys, k)
	}
	sort.Strings(rawKeys)

	selected := make(map[string]rawCandidate)
	explicit1MAliases := make(map[string]string)

	for _, rawKey := range rawKeys {
		rawVal := rawTop[rawKey]
		trimmed := bytes.TrimSpace(rawVal)
		if len(trimmed) == 0 || trimmed[0] != '{' {
			continue
		}

		dec := json.NewDecoder(bytes.NewReader(trimmed))
		dec.UseNumber()
		fields := make(map[string]any)
		if err := dec.Decode(&fields); err != nil {
			return nil, fmt.Errorf("pricinggen: decode entry %q: %w", rawKey, err)
		}

		provStr, _ := fields["litellm_provider"].(string)
		ruleInfo, ok := rulesByProvider[provStr]
		if !ok {
			continue
		}

		modeStr, _ := fields["mode"].(string)
		if modeStr != "" && modeStr != "chat" && modeStr != "responses" {
			continue
		}

		if _, hasIn := fields["input_cost_per_token"]; !hasIn {
			continue
		}
		if _, hasOut := fields["output_cost_per_token"]; !hasOut {
			continue
		}

		canon, hadPrefix, had1M := canonicalizeKey(rawKey, ruleInfo.rule.StripPrefix)
		if canon == "" || !matchesRule(canon, ruleInfo.rule) {
			continue
		}

		if had1M {
			explicit1MAliases[canon+"[1m]"] = canon
		}

		cand := rawCandidate{
			rawKey:       rawKey,
			canonicalKey: canon,
			providerRank: ruleInfo.rank,
			provider:     ruleInfo.rule.CanonicalProvider,
			had1MSuffix:  had1M,
			hadPrefix:    hadPrefix,
			fields:       fields,
		}

		prev, exists := selected[canon]
		if !exists || candidateBetter(cand, prev) {
			selected[canon] = cand
		}
	}

	prices := make([]pricing.PriceRow, 0, len(selected)*2)
	aliases := make(map[string]string)

	canonKeys := make([]string, 0, len(selected))
	for k := range selected {
		canonKeys = append(canonKeys, k)
	}
	sort.Strings(canonKeys)

	for _, canon := range canonKeys {
		cand := selected[canon]
		rows, err := extractRows(cand, effectiveFrom)
		if err != nil {
			return nil, fmt.Errorf("pricinggen: entry %q (%s): %w", cand.rawKey, canon, err)
		}
		if len(rows) == 0 {
			continue
		}
		prices = append(prices, rows...)

		// Emit dot-versioned Claude alias (e.g. claude-haiku-4.5 -> claude-haiku-4-5).
		if m := claudeDashVersionPattern.FindStringSubmatch(canon); m != nil {
			dotAlias := m[1] + "." + m[2]
			if _, existsAsModel := selected[dotAlias]; !existsAsModel {
				aliases[dotAlias] = canon
			}
		}
	}

	// Add explicit [1m] aliases from LiteLLM keys when target exists.
	for alias, target := range explicit1MAliases {
		if _, ok := selected[target]; ok {
			aliases[alias] = target
		}
	}

	// Add harness effort-suffixed aliases when target exists.
	for alias, target := range harnessEffortAliases {
		if _, ok := selected[target]; ok {
			if _, existsAsModel := selected[alias]; !existsAsModel {
				aliases[alias] = target
			}
		}
	}

	if opts.Previous != nil {
		var err error
		prices, aliases, err = mergeWithPrevious(opts.Previous, prices, aliases, transitionAt, transitionTime)
		if err != nil {
			return nil, err
		}
	}

	sort.Slice(prices, func(i, j int) bool {
		a, b := prices[i], prices[j]
		if a.ModelKey != b.ModelKey {
			return a.ModelKey < b.ModelKey
		}
		if a.Priority != b.Priority {
			return a.Priority < b.Priority
		}
		if a.ServiceTier != b.ServiceTier {
			return a.ServiceTier < b.ServiceTier
		}
		if a.ContextTierThresholdTokens != b.ContextTierThresholdTokens {
			return a.ContextTierThresholdTokens < b.ContextTierThresholdTokens
		}
		return a.EffectiveFrom < b.EffectiveFrom
	})

	unpriceable := make([]string, len(DefaultUnpriceableModels))
	copy(unpriceable, DefaultUnpriceableModels)
	sort.Strings(unpriceable)

	cat := &pricing.Catalog{
		SchemaVersion: pricing.CatalogSchemaVersion,
		Source: pricing.CatalogSource{
			Name:        "LiteLLM",
			Repository:  LiteLLMRepository,
			File:        LiteLLMFile,
			CommitSHA:   strings.TrimSpace(opts.CommitSHA),
			RetrievedAt: retrievedAt,
			License:     LiteLLMLicense,
			Attribution: LiteLLMAttribution,
		},
		Normalization:     pricing.DefaultNormalizationRules(),
		Prices:            prices,
		ModelAliases:      aliases,
		UnpriceableModels: unpriceable,
	}

	if err := cat.Validate(); err != nil {
		return nil, fmt.Errorf("pricinggen: generated catalog failed validation: %w", err)
	}
	return cat, nil
}

// MarshalCatalog formats a Catalog as deterministic, 2-space-indented JSON
// with a trailing newline.
func MarshalCatalog(cat *pricing.Catalog) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(cat); err != nil {
		return nil, fmt.Errorf("pricinggen: marshal catalog: %w", err)
	}
	return buf.Bytes(), nil
}

func canonicalizeKey(rawKey, stripPrefix string) (canon string, hadPrefix, had1M bool) {
	s := strings.ToLower(strings.TrimSpace(rawKey))
	if stripPrefix != "" && strings.HasPrefix(s, stripPrefix) {
		s = strings.TrimPrefix(s, stripPrefix)
		hadPrefix = true
	}
	if strings.HasSuffix(s, "[1m]") {
		s = strings.TrimSuffix(s, "[1m]")
		had1M = true
	}
	return s, hadPrefix, had1M
}

func matchesRule(canon string, rule ProviderRule) bool {
	if strings.HasPrefix(canon, "ft:") {
		return false
	}
	// Reject any remaining nested provider path (e.g. vertex_ai/meta/muse-...).
	if strings.Contains(canon, "/") {
		return false
	}
	for _, sub := range ExcludedKeySubstrings {
		if strings.Contains(canon, sub) {
			return false
		}
	}
	for _, p := range rule.ModelPrefixes {
		if strings.HasPrefix(canon, p) {
			return true
		}
	}
	return false
}

func candidateBetter(a, b rawCandidate) bool {
	if a.providerRank != b.providerRank {
		return a.providerRank < b.providerRank
	}
	if a.had1MSuffix != b.had1MSuffix {
		return !a.had1MSuffix
	}
	if a.hadPrefix != b.hadPrefix {
		return !a.hadPrefix
	}
	return a.rawKey < b.rawKey
}

func extractRows(cand rawCandidate, effectiveFrom string) ([]pricing.PriceRow, error) {
	tiers := make(map[tierKey]*tierRates)

	fieldKeys := make([]string, 0, len(cand.fields))
	for k := range cand.fields {
		fieldKeys = append(fieldKeys, k)
	}
	sort.Strings(fieldKeys)

	for _, fk := range fieldKeys {
		m := costKeyPattern.FindStringSubmatch(fk)
		if m == nil {
			continue
		}
		metric := m[1]
		thresholdStr := m[2]
		serviceTier := m[3]
		if serviceTier == "" {
			serviceTier = pricing.ServiceTierDefault
		}

		var threshold int64
		if thresholdStr != "" {
			n, err := strconv.ParseInt(thresholdStr, 10, 64)
			if err != nil {
				return nil, fmt.Errorf("parse threshold in %q: %w", fk, err)
			}
			threshold = n * 1000
		}

		rawVal := cand.fields[fk]
		if rawVal == nil {
			continue
		}
		num, ok := rawVal.(json.Number)
		if !ok {
			continue
		}
		per1M, err := pricing.PerTokenToPer1M(num.String())
		if err != nil {
			return nil, fmt.Errorf("convert %q=%q: %w", fk, num.String(), err)
		}

		tk := tierKey{serviceTier: serviceTier, threshold: threshold}
		tr := tiers[tk]
		if tr == nil {
			tr = &tierRates{}
			tiers[tk] = tr
		}

		switch metric {
		case "input_cost_per_token":
			tr.input = per1M
			tr.hasInput = true
		case "output_cost_per_token":
			tr.output = per1M
			tr.hasOutput = true
		case "cache_read_input_token_cost":
			v := per1M
			tr.cacheRead = &v
		case "cache_creation_input_token_cost":
			v := per1M
			tr.cacheWrite5m = &v
		case "cache_creation_input_token_cost_above_1hr":
			v := per1M
			tr.cacheWrite1h = &v
		}
	}

	rows := make([]pricing.PriceRow, 0, len(tiers))
	for tk, tr := range tiers {
		if tr.hasInput != tr.hasOutput {
			return nil, fmt.Errorf("incomplete rate pair for tier=%s threshold=%d (has_input=%t, has_output=%t)",
				tk.serviceTier, tk.threshold, tr.hasInput, tr.hasOutput)
		}
		if !tr.hasInput {
			continue
		}
		rows = append(rows, pricing.PriceRow{
			ModelKey:                   cand.canonicalKey,
			Provider:                   cand.provider,
			ServiceTier:                tk.serviceTier,
			ContextTierThresholdTokens: tk.threshold,
			EffectiveFrom:              effectiveFrom,
			EffectiveTo:                nil,
			InputPer1M:                 tr.input,
			OutputPer1M:                tr.output,
			CacheReadPer1M:             tr.cacheRead,
			CacheWrite5mPer1M:          tr.cacheWrite5m,
			CacheWrite1hPer1M:          tr.cacheWrite1h,
			PricingSource:              pricing.PricingSourceLiteLLM,
			Priority:                   pricing.PriorityCatalog,
		})
	}
	return rows, nil
}

type seriesKey struct {
	modelKey  string
	tier      string
	threshold int64
	priority  int
}

type seriesTimeline struct {
	closed          []pricing.PriceRow
	open            *pricing.PriceRow
	latestClosedEnd time.Time
}

// mergeWithPrevious reconciles each logical series (model_key, service_tier,
// context_tier_threshold_tokens, priority) as an explicit timeline so the
// merged catalog satisfies the piecewise-equality invariant:
//   - Closed historical rows are always preserved verbatim.
//   - An open row whose rates match nextRows stays open and byte-identical.
//   - An open row whose rates changed closes at transitionAt and opens a new
//     row at transitionAt.
//   - An open row absent from nextRows is closed at transitionAt when its
//     model_key is still present in nextRows, or stays open when the whole
//     model is absent (the sole documented exception).
//   - A series with no open row in prev (either brand-new or re-added after a
//     closed gap) opens at transitionAt (never 1970) after verifying
//     transitionAt >= latestClosedEnd.
func mergeWithPrevious(
	prev *pricing.Catalog,
	nextRows []pricing.PriceRow,
	nextAliases map[string]string,
	transitionAt string,
	transitionTime time.Time,
) ([]pricing.PriceRow, map[string]string, error) {
	timelines := make(map[seriesKey]*seriesTimeline, len(prev.Prices))
	allKeys := make(map[seriesKey]struct{}, len(prev.Prices)+len(nextRows))

	for _, pr := range prev.Prices {
		k := seriesKey{
			modelKey:  pr.ModelKey,
			tier:      pr.ServiceTier,
			threshold: pr.ContextTierThresholdTokens,
			priority:  pr.Priority,
		}
		tl := timelines[k]
		if tl == nil {
			tl = &seriesTimeline{}
			timelines[k] = tl
		}
		allKeys[k] = struct{}{}

		if pr.EffectiveTo != nil {
			endTime, err := time.Parse(time.RFC3339, *pr.EffectiveTo)
			if err != nil {
				return nil, nil, fmt.Errorf("pricinggen: parse previous effective_to %q for %s: %w", *pr.EffectiveTo, pr.ModelKey, err)
			}
			if endTime.After(tl.latestClosedEnd) {
				tl.latestClosedEnd = endTime
			}
			tl.closed = append(tl.closed, cloneRow(pr))
			continue
		}
		rowCopy := cloneRow(pr)
		tl.open = &rowCopy
	}

	nextBySeries := make(map[seriesKey]pricing.PriceRow, len(nextRows))
	nextModels := make(map[string]bool, len(nextRows))
	for _, r := range nextRows {
		k := seriesKey{
			modelKey:  r.ModelKey,
			tier:      r.ServiceTier,
			threshold: r.ContextTierThresholdTokens,
			priority:  r.Priority,
		}
		nextBySeries[k] = r
		nextModels[r.ModelKey] = true
		allKeys[k] = struct{}{}
	}

	sortedKeys := make([]seriesKey, 0, len(allKeys))
	for k := range allKeys {
		sortedKeys = append(sortedKeys, k)
	}
	sort.Slice(sortedKeys, func(i, j int) bool {
		a, b := sortedKeys[i], sortedKeys[j]
		if a.modelKey != b.modelKey {
			return a.modelKey < b.modelKey
		}
		if a.priority != b.priority {
			return a.priority < b.priority
		}
		if a.tier != b.tier {
			return a.tier < b.tier
		}
		return a.threshold < b.threshold
	})

	merged := make([]pricing.PriceRow, 0, len(prev.Prices)+len(nextRows))

	for _, k := range sortedKeys {
		tl := timelines[k]
		nr, existsInNext := nextBySeries[k]

		if tl != nil {
			// Always preserve already-closed historical rows verbatim.
			merged = append(merged, tl.closed...)
		}

		var openRow *pricing.PriceRow
		var latestClosedEnd time.Time
		if tl != nil {
			openRow = tl.open
			latestClosedEnd = tl.latestClosedEnd
		}

		switch {
		case openRow != nil && existsInNext:
			if priceRowRatesEqual(*openRow, nr) {
				merged = append(merged, cloneRow(*openRow))
				continue
			}
			prevFrom, err := time.Parse(time.RFC3339, openRow.EffectiveFrom)
			if err != nil {
				return nil, nil, fmt.Errorf("pricinggen: parse previous effective_from %q for %s: %w", openRow.EffectiveFrom, openRow.ModelKey, err)
			}
			if !transitionTime.After(prevFrom) {
				return nil, nil, fmt.Errorf("pricinggen: transition_at %q must be after prior effective_from %q for (%s, tier=%s, threshold=%d)",
					transitionAt, openRow.EffectiveFrom, openRow.ModelKey, openRow.ServiceTier, openRow.ContextTierThresholdTokens)
			}
			closed := cloneRow(*openRow)
			effTo := transitionAt
			closed.EffectiveTo = &effTo
			merged = append(merged, closed)

			opened := cloneRow(nr)
			opened.EffectiveFrom = transitionAt
			opened.EffectiveTo = nil
			merged = append(merged, opened)

		case openRow != nil && !existsInNext:
			if !nextModels[k.modelKey] {
				// Sole documented exception: whole model absent from next snapshot stays open.
				merged = append(merged, cloneRow(*openRow))
				continue
			}
			prevFrom, err := time.Parse(time.RFC3339, openRow.EffectiveFrom)
			if err != nil {
				return nil, nil, fmt.Errorf("pricinggen: parse previous effective_from %q for %s: %w", openRow.EffectiveFrom, openRow.ModelKey, err)
			}
			if !transitionTime.After(prevFrom) {
				return nil, nil, fmt.Errorf("pricinggen: transition_at %q must be after prior effective_from %q for (%s, tier=%s, threshold=%d)",
					transitionAt, openRow.EffectiveFrom, openRow.ModelKey, openRow.ServiceTier, openRow.ContextTierThresholdTokens)
			}
			closed := cloneRow(*openRow)
			effTo := transitionAt
			closed.EffectiveTo = &effTo
			merged = append(merged, closed)

		case openRow == nil && existsInNext:
			// New series (brand-new model or newly added tier) or re-added series
			// after a closed gap: always starts at transitionAt (never 1970).
			if !latestClosedEnd.IsZero() && transitionTime.Before(latestClosedEnd) {
				return nil, nil, fmt.Errorf("pricinggen: transition_at %q precedes prior closed effective_to %q for (%s, tier=%s, threshold=%d)",
					transitionAt, latestClosedEnd.UTC().Format(time.RFC3339), k.modelKey, k.tier, k.threshold)
			}
			opened := cloneRow(nr)
			opened.EffectiveFrom = transitionAt
			opened.EffectiveTo = nil
			merged = append(merged, opened)
		}
	}

	// Preserve previous aliases whose target still exists in merged prices, then
	// overlay new aliases.
	knownModels := make(map[string]struct{}, len(merged))
	for _, r := range merged {
		knownModels[r.ModelKey] = struct{}{}
	}
	mergedAliases := make(map[string]string, len(prev.ModelAliases)+len(nextAliases))
	for alias, target := range prev.ModelAliases {
		if _, ok := knownModels[target]; ok {
			mergedAliases[alias] = target
		}
	}
	for alias, target := range nextAliases {
		if _, ok := knownModels[target]; ok {
			mergedAliases[alias] = target
		}
	}

	return merged, mergedAliases, nil
}

func priceRowRatesEqual(a, b pricing.PriceRow) bool {
	return a.Provider == b.Provider &&
		a.InputPer1M == b.InputPer1M &&
		a.OutputPer1M == b.OutputPer1M &&
		strPtrEqual(a.CacheReadPer1M, b.CacheReadPer1M) &&
		strPtrEqual(a.CacheWrite5mPer1M, b.CacheWrite5mPer1M) &&
		strPtrEqual(a.CacheWrite1hPer1M, b.CacheWrite1hPer1M) &&
		strPtrEqual(a.SpeedMultiplier, b.SpeedMultiplier) &&
		a.PricingSource == b.PricingSource
}

func strPtrEqual(a, b *string) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func cloneRow(r pricing.PriceRow) pricing.PriceRow {
	out := r
	out.EffectiveTo = cloneStrPtr(r.EffectiveTo)
	out.CacheReadPer1M = cloneStrPtr(r.CacheReadPer1M)
	out.CacheWrite5mPer1M = cloneStrPtr(r.CacheWrite5mPer1M)
	out.CacheWrite1hPer1M = cloneStrPtr(r.CacheWrite1hPer1M)
	out.SpeedMultiplier = cloneStrPtr(r.SpeedMultiplier)
	return out
}

func cloneStrPtr(p *string) *string {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}
