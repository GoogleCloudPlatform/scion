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
	// LiteLLMAttribution is the license attribution recorded in catalog.json.
	LiteLLMAttribution = "Derived from BerriAI/litellm model_prices_and_context_window.json (MIT License)"
)

// Options controls deterministic catalog generation from a LiteLLM JSON payload.
type Options struct {
	CommitSHA     string
	RetrievedAt   string
	EffectiveFrom string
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
	if strings.TrimSpace(opts.RetrievedAt) == "" {
		return nil, errors.New("pricinggen: RetrievedAt is required")
	}
	effectiveFrom := strings.TrimSpace(opts.EffectiveFrom)
	if effectiveFrom == "" {
		effectiveFrom = DefaultEffectiveFrom
	}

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

		// Emit [1m] alias for 1M-context Claude models (e.g. claude-opus-4-6[1m]).
		if strings.HasPrefix(canon, "claude-") && maxInputTokens(cand.fields) >= 1_000_000 {
			aliases[canon+"[1m]"] = canon
		}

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
			RetrievedAt: strings.TrimSpace(opts.RetrievedAt),
			License:     LiteLLMLicense,
			Attribution: LiteLLMAttribution,
		},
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
		if !tr.hasInput || !tr.hasOutput {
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

func maxInputTokens(fields map[string]any) int64 {
	raw, ok := fields["max_input_tokens"]
	if !ok || raw == nil {
		return 0
	}
	num, ok := raw.(json.Number)
	if !ok {
		return 0
	}
	n, err := num.Int64()
	if err != nil {
		return 0
	}
	return n
}
