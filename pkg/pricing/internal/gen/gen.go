package gen

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/pricing"
)

const (
	// LiteLLMRepository is the canonical upstream repository URL.
	LiteLLMRepository = "https://github.com/BerriAI/litellm"
	// LiteLLMFile is the upstream JSON filename.
	LiteLLMFile = "model_prices_and_context_window.json"
	// LiteLLMLicense is the upstream license identifier.
	LiteLLMLicense = "MIT"
	// LiteLLMAttribution is the verbatim license attribution recorded in each snapshot.
	LiteLLMAttribution = "Derived from BerriAI/litellm model_prices_and_context_window.json — Copyright (c) 2023 Berri AI (MIT License)"
)

// Options controls deterministic standalone snapshot generation from a LiteLLM JSON payload.
type Options struct {
	CommitSHA   string
	RetrievedAt string
	// EffectiveDate is the YYYY-MM-DD effective date of the snapshot (defaults
	// to RetrievedAt when empty). Must match the snapshot filename <YYYY-MM-DD>.json.
	EffectiveDate string
}

// ProviderRule defines one first-party provider in precedence order.
type ProviderRule struct {
	// LiteLLMProvider is the exact litellm_provider value in LiteLLM JSON.
	LiteLLMProvider string
	// CanonicalProvider is the provider string recorded in the snapshot.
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

// harnessModelAliases maps Scion harness effort-suffixed IDs, display-name
// variants (lowercase trimmed), and known internal Antigravity protobuf model
// IDs (verified in pkg/trajectory/agydecode/models.go) to their underlying
// canonical model_key when that model_key is present in the generated snapshot.
var harnessModelAliases = map[string]string{
	// Effort-suffixed Gemini model IDs emitted by Antigravity.
	"gemini-3.7-flash-low":     "gemini-3.7-flash",
	"gemini-3.7-flash-medium":  "gemini-3.7-flash",
	"gemini-3.7-flash-high":    "gemini-3.7-flash",
	"gemini-3.8-flash-low":     "gemini-3.8-flash",
	"gemini-3.8-flash-medium":  "gemini-3.8-flash",
	"gemini-3.8-flash-high":    "gemini-3.8-flash",
	"gemini-4-argon-low":       "gemini-4-argon",
	"gemini-4-argon-medium":    "gemini-4-argon",
	"gemini-4-argon-high":      "gemini-4-argon",
	"gemini-4-carbon-low":      "gemini-4-carbon",
	"gemini-4-carbon-medium":   "gemini-4-carbon",
	"gemini-4-carbon-high":     "gemini-4-carbon",
	"gemini-4-hydrogen-low":    "gemini-4-hydrogen",
	"gemini-4-hydrogen-medium": "gemini-4-hydrogen",
	"gemini-4-hydrogen-high":   "gemini-4-hydrogen",
	"gemini-4-neon-low":        "gemini-4-neon",
	"gemini-4-neon-medium":     "gemini-4-neon",
	"gemini-4-neon-high":       "gemini-4-neon",
	"gemini-helium-low":        "gemini-helium",
	"gemini-helium-medium":     "gemini-helium",
	"gemini-helium-high":       "gemini-helium",
	"gemini-helium-xhigh":      "gemini-helium",

	// Display-name variants (lowercase trimmed; Resolver and usage_priced
	// normalize input case and outer whitespace before alias lookup).
	"gemini 3.7 flash":           "gemini-3.7-flash",
	"gemini 3.7 flash (low)":     "gemini-3.7-flash",
	"gemini 3.7 flash (medium)":  "gemini-3.7-flash",
	"gemini 3.7 flash (high)":    "gemini-3.7-flash",
	"gemini 3.8 flash":           "gemini-3.8-flash",
	"gemini 3.8 flash (low)":     "gemini-3.8-flash",
	"gemini 3.8 flash (medium)":  "gemini-3.8-flash",
	"gemini 3.8 flash (high)":    "gemini-3.8-flash",
	"gemini 4 argon":             "gemini-4-argon",
	"gemini 4 argon (low)":       "gemini-4-argon",
	"gemini 4 argon (medium)":    "gemini-4-argon",
	"gemini 4 argon (high)":      "gemini-4-argon",
	"gemini 4 carbon":            "gemini-4-carbon",
	"gemini 4 carbon (low)":      "gemini-4-carbon",
	"gemini 4 carbon (medium)":   "gemini-4-carbon",
	"gemini 4 carbon (high)":     "gemini-4-carbon",
	"gemini 4 hydrogen":          "gemini-4-hydrogen",
	"gemini 4 hydrogen (low)":    "gemini-4-hydrogen",
	"gemini 4 hydrogen (medium)": "gemini-4-hydrogen",
	"gemini 4 hydrogen (high)":   "gemini-4-hydrogen",
	"gemini 4 neon":              "gemini-4-neon",
	"gemini 4 neon (low)":        "gemini-4-neon",
	"gemini 4 neon (medium)":     "gemini-4-neon",
	"gemini 4 neon (high)":       "gemini-4-neon",
	"gemini helium":              "gemini-helium",
	"gemini helium (low)":        "gemini-helium",
	"gemini helium (medium)":     "gemini-helium",
	"gemini helium (high)":       "gemini-helium",
	"gemini helium (extra high)": "gemini-helium",
	"gemini helium (xhigh)":      "gemini-helium",

	// Antigravity numeric fallback ID (pkg/trajectory/agydecode/models.go: 1466 -> gemini-4-neon).
	"antigravity-model-1466": "gemini-4-neon",
}

var (
	// Matches LiteLLM token-cost keys for supported metrics, optional context-tier
	// threshold (_above_<N>k_tokens), and optional interactive service tier
	// (_priority or _flex). Non-interactive tiers (_batches, _decisions, _ultrafast,
	// _balanced) and 12hr cache write are intentionally excluded.
	costKeyPattern = regexp.MustCompile(
		`^(input_cost_per_token|output_cost_per_token|cache_read_input_token_cost|cache_creation_input_token_cost_above_1hr|cache_creation_input_token_cost)(?:_above_(\d+)k_tokens)?(?:_(priority|flex))?$`,
	)

	// Matches claude-<family>-<major>-<minor> with 1-2 digit minor versions
	// (e.g. claude-haiku-4-5, NOT dated keys like claude-opus-4-20250514) so we
	// can emit dot-versioned aliases (claude-haiku-4.5) used by Copilot CLI.
	claudeDashVersionPattern = regexp.MustCompile(`^(claude-[a-z]+-\d+)-(\d{1,2})$`)

	// Matches dated Claude model keys ending in -YYYYMMDD (e.g.
	// claude-haiku-4-5-20251001) so we can emit Vertex AI @YYYYMMDD aliases
	// (claude-haiku-4-5@20251001 -> claude-haiku-4-5-20251001).
	claudeDatedVersionPattern = regexp.MustCompile(`^(claude-[a-z0-9-]+)-(\d{8})$`)

	snapshotFilePattern = regexp.MustCompile(`^(\d{4}-\d{2}-\d{2})\.json$`)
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
// into a validated, deterministically sorted standalone pricing.Snapshot.
func Generate(litellmJSON []byte, opts Options) (*pricing.Snapshot, error) {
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
	effectiveDate := strings.TrimSpace(opts.EffectiveDate)
	if effectiveDate == "" {
		effectiveDate = retrievedAt
	}
	if _, err := time.Parse("2006-01-02", effectiveDate); err != nil {
		return nil, fmt.Errorf("pricinggen: invalid EffectiveDate %q (want YYYY-MM-DD): %w", effectiveDate, err)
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
		rows, err := extractRows(cand)
		if err != nil {
			return nil, fmt.Errorf("pricinggen: entry %q (%s): %w", cand.rawKey, canon, err)
		}
		if len(rows) == 0 {
			continue
		}
		prices = append(prices, rows...)

		// Emit dot-versioned Claude alias (e.g. claude-haiku-4.5 -> claude-haiku-4-5)
		// only if the dot-versioned name is not itself a real model in this snapshot.
		if m := claudeDashVersionPattern.FindStringSubmatch(canon); m != nil {
			dotAlias := m[1] + "." + m[2]
			if _, existsAsModel := selected[dotAlias]; !existsAsModel {
				aliases[dotAlias] = canon
			}
		}

		// Emit Vertex AI @YYYYMMDD alias for dated Claude models
		// (e.g. claude-haiku-4-5@20251001 -> claude-haiku-4-5-20251001)
		// only if the @-dated name is not itself a real model in this snapshot.
		if m := claudeDatedVersionPattern.FindStringSubmatch(canon); m != nil {
			vertexAlias := m[1] + "@" + m[2]
			if _, existsAsModel := selected[vertexAlias]; !existsAsModel {
				aliases[vertexAlias] = canon
			}
		}
	}

	// Add explicit [1m] aliases from LiteLLM keys when target exists and alias does not shadow a real model.
	for alias, target := range explicit1MAliases {
		if _, ok := selected[target]; ok {
			if _, existsAsModel := selected[alias]; !existsAsModel {
				aliases[alias] = target
			}
		}
	}

	// Add harness effort-suffixed, display-name, and internal Antigravity ID
	// aliases when target exists and alias does not shadow a real model.
	for alias, target := range harnessModelAliases {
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
		return a.ContextTierThresholdTokens < b.ContextTierThresholdTokens
	})

	unpriceable := make([]string, len(DefaultUnpriceableModels))
	copy(unpriceable, DefaultUnpriceableModels)
	sort.Strings(unpriceable)

	snap := &pricing.Snapshot{
		SchemaVersion: pricing.CatalogSchemaVersion,
		EffectiveDate: effectiveDate,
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

	if err := snap.Validate(); err != nil {
		return nil, fmt.Errorf("pricinggen: generated snapshot failed validation: %w", err)
	}
	return snap, nil
}

// MarshalSnapshot formats a Snapshot as deterministic, 2-space-indented JSON
// with a trailing newline.
func MarshalSnapshot(snap *pricing.Snapshot) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(snap); err != nil {
		return nil, fmt.Errorf("pricinggen: marshal snapshot: %w", err)
	}
	return buf.Bytes(), nil
}

// WriteSnapshot writes snap to <dir>/<snap.EffectiveDate>.json.
// It refuses to overwrite an existing snapshot file and refuses to write a
// snapshot whose EffectiveDate is <= the latest existing snapshot in dir.
func WriteSnapshot(dir string, snap *pricing.Snapshot) (string, error) {
	if err := snap.Validate(); err != nil {
		return "", err
	}
	newDate, err := snap.EffectiveAt()
	if err != nil {
		return "", err
	}

	outPath := filepath.Join(dir, snap.EffectiveDate+".json")

	if entries, err := os.ReadDir(dir); err == nil {
		var latestDate time.Time
		var latestStr string
		for _, de := range entries {
			if de.IsDir() {
				continue
			}
			m := snapshotFilePattern.FindStringSubmatch(de.Name())
			if m == nil {
				continue
			}
			d, parseErr := time.Parse("2006-01-02", m[1])
			if parseErr != nil {
				continue
			}
			if m[1] == snap.EffectiveDate {
				return "", fmt.Errorf("pricinggen: snapshot %s already exists (snapshots are immutable)", outPath)
			}
			if latestStr == "" || d.After(latestDate) {
				latestDate = d
				latestStr = m[1]
			}
		}
		if latestStr != "" && !newDate.After(latestDate) {
			return "", fmt.Errorf("pricinggen: new snapshot date %s must be strictly after latest existing snapshot %s",
				snap.EffectiveDate, latestStr)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("pricinggen: read snapshots dir %s: %w", dir, err)
	}

	outBytes, err := MarshalSnapshot(snap)
	if err != nil {
		return "", err
	}

	// Verify any existing SHA256SUMS manifest BEFORE creating the new snapshot
	// file so a tampered tree never leaves an orphan snapshot file on disk.
	filename := snap.EffectiveDate + ".json"
	existingManifest, err := verifyExistingSHA256Sums(dir, filename)
	if err != nil {
		return "", err
	}

	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("pricinggen: create snapshots dir %s: %w", dir, err)
	}

	f, err := os.OpenFile(outPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return "", fmt.Errorf("pricinggen: create %s: %w", outPath, err)
	}
	if _, err := f.Write(outBytes); err != nil {
		_ = f.Close()
		return "", fmt.Errorf("pricinggen: write %s: %w", outPath, err)
	}
	if err := f.Close(); err != nil {
		return "", fmt.Errorf("pricinggen: close %s: %w", outPath, err)
	}

	if err := writeAppendedSHA256Sums(dir, existingManifest, filename, outBytes); err != nil {
		return "", err
	}
	return outPath, nil
}

// verifyExistingSHA256Sums checks every existing entry in <dir>/SHA256SUMS
// against files on disk (enforcing append-only immutability) and returns the
// existing manifest bytes (nil if SHA256SUMS does not yet exist).
func verifyExistingSHA256Sums(dir, newFilename string) ([]byte, error) {
	manifestPath := filepath.Join(dir, "SHA256SUMS")
	raw, err := os.ReadFile(manifestPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("pricinggen: read %s: %w", manifestPath, err)
	}
	for lineNum, line := range strings.Split(strings.TrimRight(string(raw), "\n"), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		parts := strings.SplitN(line, "  ", 2)
		if len(parts) != 2 {
			return nil, fmt.Errorf("pricinggen: invalid SHA256SUMS line %d: %q", lineNum+1, line)
		}
		wantSum, name := parts[0], parts[1]
		if name == newFilename {
			return nil, fmt.Errorf("pricinggen: SHA256SUMS already contains %q", newFilename)
		}
		fileBytes, readErr := os.ReadFile(filepath.Join(dir, name))
		if readErr != nil {
			return nil, fmt.Errorf("pricinggen: SHA256SUMS references missing file %q: %w", name, readErr)
		}
		actualSum := sha256.Sum256(fileBytes)
		if hex.EncodeToString(actualSum[:]) != wantSum {
			return nil, fmt.Errorf("pricinggen: existing snapshot %q checksum mismatch against SHA256SUMS", name)
		}
	}
	return raw, nil
}

func writeAppendedSHA256Sums(dir string, existing []byte, filename string, content []byte) error {
	manifestPath := filepath.Join(dir, "SHA256SUMS")
	sum := sha256.Sum256(content)
	newLine := fmt.Sprintf("%s  %s\n", hex.EncodeToString(sum[:]), filename)

	var buf bytes.Buffer
	buf.Write(existing)
	if len(existing) > 0 && existing[len(existing)-1] != '\n' {
		buf.WriteByte('\n')
	}
	buf.WriteString(newLine)
	if err := os.WriteFile(manifestPath, buf.Bytes(), 0o644); err != nil {
		return fmt.Errorf("pricinggen: write %s: %w", manifestPath, err)
	}
	return nil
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

func extractRows(cand rawCandidate) ([]pricing.PriceRow, error) {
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
