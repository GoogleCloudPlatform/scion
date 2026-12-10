package pricing

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

func TestDefaultSnapshots_Invariants(t *testing.T) {
	entries, err := DefaultSnapshotEntries()
	if err != nil {
		t.Fatalf("DefaultSnapshotEntries failed: %v", err)
	}
	if len(entries) == 0 {
		t.Fatal("expected at least one embedded snapshot")
	}

	const wantCopyright = "Copyright (c) 2023 Berri AI"
	noticeBytes, err := os.ReadFile("NOTICE")
	if err != nil {
		t.Fatalf("read NOTICE: %v", err)
	}
	noticeText := string(noticeBytes)
	if !strings.Contains(noticeText, wantCopyright) || !strings.Contains(noticeText, "Permission is hereby granted, free of charge") {
		t.Errorf("NOTICE must contain verbatim %q and full MIT license text", wantCopyright)
	}

	defNorm := DefaultNormalizationRules()
	for _, p := range defNorm.StripProviderPrefixes {
		for _, forbidden := range []string{"bedrock/", "azure/", "openrouter/", "github_copilot/"} {
			if p == forbidden {
				t.Errorf("DefaultNormalizationRules.StripProviderPrefixes must not contain reseller prefix %q", p)
			}
		}
	}

	shaPattern := regexp.MustCompile(`^[0-9a-f]{40}$`)
	allowedProviders := map[string]bool{
		"anthropic": true,
		"openai":    true,
		"gemini":    true,
		"vertex_ai": true,
		"xai":       true,
		"meta":      true,
	}
	allowedTiers := map[string]bool{
		ServiceTierDefault:  true,
		ServiceTierPriority: true,
		ServiceTierFlex:     true,
	}

	for idx, entry := range entries {
		snap := entry.Snapshot
		if err := snap.Validate(); err != nil {
			t.Fatalf("snapshot[%d] (%s) Validate failed: %v", idx, entry.Filename, err)
		}
		if entry.Filename != snap.EffectiveDate+".json" {
			t.Errorf("snapshot[%d] filename %q != effective_date %q.json", idx, entry.Filename, snap.EffectiveDate)
		}
		if idx > 0 && !entry.EffectiveAt.After(entries[idx-1].EffectiveAt) {
			t.Errorf("snapshot dates not strictly increasing: %s followed by %s",
				entries[idx-1].EffectiveDate, entry.EffectiveDate)
		}
		if len(snap.Prices) == 0 {
			t.Fatalf("snapshot %s has zero price rows", entry.Filename)
		}
		if !shaPattern.MatchString(snap.Source.CommitSHA) {
			t.Errorf("snapshot %s source.commit_sha %q is not a 40-char lowercase hex SHA", entry.Filename, snap.Source.CommitSHA)
		}
		if _, err := time.Parse("2006-01-02", snap.Source.RetrievedAt); err != nil {
			t.Errorf("snapshot %s source.retrieved_at %q is not YYYY-MM-DD: %v", entry.Filename, snap.Source.RetrievedAt, err)
		}
		if snap.Source.License != "MIT" {
			t.Errorf("snapshot %s source.license = %q, want MIT", entry.Filename, snap.Source.License)
		}
		if !strings.Contains(snap.Source.Attribution, wantCopyright) || !strings.Contains(snap.Source.Attribution, "MIT") {
			t.Errorf("snapshot %s source.attribution %q must contain %q and MIT", entry.Filename, snap.Source.Attribution, wantCopyright)
		}
		// Per-snapshot normalization is validated standalone by snap.Validate();
		// equality to the current DefaultNormalizationRules() is enforced only
		// on the latest snapshot so future default additions never require
		// editing older immutable snapshots.
		if idx == len(entries)-1 && !reflect.DeepEqual(snap.Normalization, defNorm) {
			t.Errorf("latest snapshot %s normalization %+v != DefaultNormalizationRules() %+v", entry.Filename, snap.Normalization, defNorm)
		}

		models := make(map[string]bool, len(snap.Prices))
		for i, row := range snap.Prices {
			models[row.ModelKey] = true
			if !allowedProviders[row.Provider] {
				t.Errorf("snapshot %s prices[%d] (%s) has unexpected provider %q", entry.Filename, i, row.ModelKey, row.Provider)
			}
			if !allowedTiers[row.ServiceTier] {
				t.Errorf("snapshot %s prices[%d] (%s) has unexpected service_tier %q", entry.Filename, i, row.ModelKey, row.ServiceTier)
			}
			if strings.Contains(row.ModelKey, "/") {
				t.Errorf("snapshot %s prices[%d] model_key %q must not contain provider prefix", entry.Filename, i, row.ModelKey)
			}
			if strings.HasSuffix(row.ModelKey, "[1m]") {
				t.Errorf("snapshot %s prices[%d] model_key %q must strip [1m] suffix", entry.Filename, i, row.ModelKey)
			}
		}

		for alias, target := range snap.ModelAliases {
			if !models[target] {
				t.Errorf("snapshot %s alias %q targets missing model_key %q", entry.Filename, alias, target)
			}
		}
	}

	// Representative models across all Scion harnesses must resolve.
	res, err := NewDefaultResolver()
	if err != nil {
		t.Fatalf("NewDefaultResolver: %v", err)
	}
	at := time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)

	wantMatched := []struct {
		query     string
		canonical string
	}{
		{"claude-opus-4-6", "claude-opus-4-6"},
		{"claude-opus-4-6[1m]", "claude-opus-4-6"},
		{"anthropic/claude-opus-4-6", "claude-opus-4-6"},
		{"claude-haiku-4.5", "claude-haiku-4-5"},
		{"claude-sonnet-5-5", "claude-sonnet-5-5"},
		{"claude-opus-5-5", "claude-opus-5-5"},
		{"gpt-5.4", "gpt-5.4"},
		{"gpt-6.2-sol", "gpt-6.2-sol"},
		{"gemini-2.5-pro", "gemini-2.5-pro"},
		{"gemini-2.5-flash-preview-09-2025", "gemini-2.5-flash-preview-09-2025"},
		{"gemini-3.5-flash-lite", "gemini-3.5-flash-lite"},
		{"google/gemini-3.5-flash", "gemini-3.5-flash"},
		{"gemini-4-neon-medium", "gemini-4-neon"},
		{"antigravity-model-1466", "gemini-4-neon"},
		{"grok-4.6", "grok-4.6"},
		{"muse-spark-1.2", "muse-spark-1.2"},
	}
	for _, tc := range wantMatched {
		got := res.Lookup(LookupRequest{Model: tc.query, At: at})
		if got.Status != LookupStatusMatched || got.CanonicalModel != tc.canonical || got.Row == nil {
			t.Errorf("Lookup(%q) = (%s, %q), want (matched, %q)", tc.query, got.Status, got.CanonicalModel, tc.canonical)
		}
	}

	// Bare family names and harness size aliases must be unpriceable.
	for _, m := range []string{"opus", "sonnet", "haiku", "anthropic/opus", "claude-sonnet", "small", "medium", "large", "auto"} {
		got := res.Lookup(LookupRequest{Model: m, At: at})
		if got.Status != LookupStatusUnpriceable {
			t.Errorf("Lookup(%q) status = %s, want unpriceable", m, got.Status)
		}
	}

	// Reseller-prefixed models must not match first-party snapshot entries.
	for _, m := range []string{"bedrock/anthropic.claude-opus-4-6", "bedrock/claude-opus-4-6"} {
		gotBedrock := res.Lookup(LookupRequest{Model: m, At: at})
		if gotBedrock.Status != LookupStatusNotFound {
			t.Errorf("Lookup(%q) status = %s, want not_found", m, gotBedrock.Status)
		}
	}

	// Real snapshot check: gpt-5.4 has default/flex @272k but priority @0 only.
	p300k := res.Price(UsageInput{
		Model:       "gpt-5.4",
		ServiceTier: ServiceTierPriority,
		EventTS:     at,
		Input:       int64Ptr(300_000),
		Output:      int64Ptr(10_000),
	})
	if p300k.CostSource != CostSourceUnpriced || p300k.UnpricedReason != "no_matching_tier" {
		t.Errorf("gpt-5.4 priority@300k = (%s, %q), want (unpriced, no_matching_tier)", p300k.CostSource, p300k.UnpricedReason)
	}
	p100k := res.Price(UsageInput{
		Model:       "gpt-5.4",
		ServiceTier: ServiceTierPriority,
		EventTS:     at,
		Input:       int64Ptr(100_000),
		Output:      int64Ptr(10_000),
	})
	if p100k.CostSource != CostSourceCatalog || p100k.MatchedRow == nil || p100k.MatchedRow.ServiceTier != ServiceTierPriority {
		t.Errorf("gpt-5.4 priority@100k = (%s, %+v), want catalog priority@0", p100k.CostSource, p100k.MatchedRow)
	}
	flex300k := res.Price(UsageInput{
		Model:       "gpt-5.4",
		ServiceTier: ServiceTierFlex,
		EventTS:     at,
		Input:       int64Ptr(300_000),
		Output:      int64Ptr(10_000),
	})
	if flex300k.CostSource != CostSourceCatalog || flex300k.MatchedRow == nil || flex300k.MatchedRow.ContextTierThresholdTokens != 272000 {
		t.Errorf("gpt-5.4 flex@300k = (%s, %+v), want catalog flex@272000", flex300k.CostSource, flex300k.MatchedRow)
	}
}

func TestSnapshotValidate_RejectsAliasShadowingRealModel(t *testing.T) {
	snap := &Snapshot{
		SchemaVersion: CatalogSchemaVersion,
		EffectiveDate: "2026-12-02",
		Source: CatalogSource{
			CommitSHA:   "0123456789abcdef0123456789abcdef01234567",
			RetrievedAt: "2026-12-02",
			License:     "MIT",
		},
		Prices: []PriceRow{
			{
				ModelKey:      "claude-haiku-4-5",
				Provider:      "anthropic",
				ServiceTier:   ServiceTierDefault,
				InputPer1M:    "1",
				OutputPer1M:   "5",
				PricingSource: PricingSourceLiteLLM,
				Priority:      PriorityCatalog,
			},
			{
				ModelKey:      "claude-haiku-4.5",
				Provider:      "anthropic",
				ServiceTier:   ServiceTierDefault,
				InputPer1M:    "7",
				OutputPer1M:   "35",
				PricingSource: PricingSourceLiteLLM,
				Priority:      PriorityCatalog,
			},
		},
		ModelAliases: map[string]string{
			"claude-haiku-4.5": "claude-haiku-4-5",
		},
	}

	if err := snap.Validate(); err == nil || !strings.Contains(err.Error(), "shadows") {
		t.Fatalf("expected alias shadowing error, got %v", err)
	}
}

func TestLoadSnapshotsFromFS_RejectsFilenameMismatch(t *testing.T) {
	fsys := fstest.MapFS{
		"snapshots/2026-12-02.json": &fstest.MapFile{
			Data: []byte(`{
				"schema_version": 1,
				"effective_date": "2026-12-03",
				"source": {"commit_sha": "0123456789abcdef0123456789abcdef01234567", "retrieved_at": "2026-12-03", "license": "MIT"},
				"normalization": {},
				"prices": [{"model_key": "m1", "provider": "openai", "service_tier": "default", "context_tier_threshold_tokens": 0, "input": "1", "output": "2", "cache_read": null, "cache_write_5m": null, "cache_write_1h": null, "pricing_source": "litellm", "priority": 10}],
				"model_aliases": {},
				"unpriceable_models": []
			}`),
		},
	}
	if _, err := LoadSnapshotsFromFS(fsys, "snapshots"); err == nil || !strings.Contains(err.Error(), "does not match filename") {
		t.Fatalf("expected filename mismatch error, got %v", err)
	}
}

func TestNewResolver_RejectsOverlappingOverrides(t *testing.T) {
	t2 := "2026-06-01T00:00:00Z"
	overrides := []PriceRow{
		{
			ModelKey:      "model-a",
			Provider:      "anthropic",
			ServiceTier:   ServiceTierDefault,
			EffectiveFrom: "2026-01-01T00:00:00Z",
			EffectiveTo:   &t2,
			InputPer1M:    "3",
			OutputPer1M:   "15",
			PricingSource: PricingSourceOverride,
			Priority:      PriorityOverride,
		},
		{
			ModelKey:      "model-a",
			Provider:      "anthropic",
			ServiceTier:   ServiceTierDefault,
			EffectiveFrom: "2026-05-01T00:00:00Z",
			EffectiveTo:   nil,
			InputPer1M:    "2",
			OutputPer1M:   "10",
			PricingSource: PricingSourceOverride,
			Priority:      PriorityOverride,
		},
	}
	if _, err := NewResolver(testSnapshots(), WithOverrides(overrides)); err == nil {
		t.Fatal("expected NewResolver to reject overlapping override effective ranges")
	}
}

func TestSnapshots_SHA256SUMSManifest(t *testing.T) {
	entries, err := DefaultSnapshotEntries()
	if err != nil {
		t.Fatalf("DefaultSnapshotEntries: %v", err)
	}
	raw, err := os.ReadFile("snapshots/SHA256SUMS")
	if err != nil {
		t.Fatalf("read snapshots/SHA256SUMS: %v", err)
	}

	var manifestLines []struct {
		sum  string
		name string
	}
	for i, line := range strings.Split(strings.TrimRight(string(raw), "\n"), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		parts := strings.SplitN(line, "  ", 2)
		if len(parts) != 2 {
			t.Fatalf("SHA256SUMS line %d invalid format: %q", i+1, line)
		}
		manifestLines = append(manifestLines, struct {
			sum  string
			name string
		}{sum: parts[0], name: parts[1]})
	}

	if len(manifestLines) != len(entries) {
		t.Fatalf("SHA256SUMS has %d entries, want %d matching embedded snapshots", len(manifestLines), len(entries))
	}
	for i, entry := range entries {
		m := manifestLines[i]
		if m.name != entry.Filename {
			t.Errorf("SHA256SUMS[%d] filename = %q, want %q", i, m.name, entry.Filename)
		}
		actual := sha256.Sum256(entry.RawJSON)
		actualHex := hex.EncodeToString(actual[:])
		if m.sum != actualHex {
			t.Errorf("SHA256SUMS[%d] (%s) = %s, want %s (snapshot modified without updating manifest)",
				i, entry.Filename, m.sum, actualHex)
		}
	}
}

func TestNewResolver_RejectsUnsortedOrEqualDateSnapshots(t *testing.T) {
	snaps := testSnapshots() // [2026-01-01, 2026-06-01]

	// Out-of-order (descending) slice must be rejected.
	if _, err := NewResolver([]*Snapshot{snaps[1], snaps[0]}); err == nil || !strings.Contains(err.Error(), "strictly increasing") {
		t.Fatalf("expected strictly increasing error for unsorted snapshots, got %v", err)
	}

	// Equal-date duplicate slice must be rejected.
	if _, err := NewResolver([]*Snapshot{snaps[0], snaps[0]}); err == nil || !strings.Contains(err.Error(), "strictly increasing") {
		t.Fatalf("expected strictly increasing error for equal-date snapshots, got %v", err)
	}
}

func TestDefaultSnapshots_LiveModelAliasesAndDisplayVariants(t *testing.T) {
	res, err := NewDefaultResolver()
	if err != nil {
		t.Fatalf("NewDefaultResolver: %v", err)
	}
	at := time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)

	cases := []struct {
		query     string
		canonical string
	}{
		// Internal Antigravity numeric fallback ID.
		{"antigravity-model-1466", "gemini-4-neon"},
		{"  ANTIGRAVITY-MODEL-1466  ", "gemini-4-neon"},
		{"google/antigravity-model-1466", "gemini-4-neon"},

		// Effort-suffixed Gemini models.
		{"gemini-3.7-flash-low", "gemini-3.7-flash"},
		{"gemini-3.7-flash-medium", "gemini-3.7-flash"},
		{"gemini-3.7-flash-high", "gemini-3.7-flash"},
		{"gemini-3.8-flash-low", "gemini-3.8-flash"},
		{"gemini-3.8-flash-medium", "gemini-3.8-flash"},
		{"gemini-3.8-flash-high", "gemini-3.8-flash"},
		{"gemini-4-argon-low", "gemini-4-argon"},
		{"gemini-4-argon-medium", "gemini-4-argon"},
		{"gemini-4-argon-high", "gemini-4-argon"},
		{"gemini-4-carbon-low", "gemini-4-carbon"},
		{"gemini-4-carbon-medium", "gemini-4-carbon"},
		{"gemini-4-carbon-high", "gemini-4-carbon"},
		{"gemini-4-hydrogen-low", "gemini-4-hydrogen"},
		{"gemini-4-hydrogen-medium", "gemini-4-hydrogen"},
		{"gemini-4-hydrogen-high", "gemini-4-hydrogen"},
		{"gemini-4-neon-low", "gemini-4-neon"},
		{"gemini-4-neon-medium", "gemini-4-neon"},
		{"gemini-4-neon-high", "gemini-4-neon"},

		// Display-name variants (case, spacing, parenthesized effort).
		{"Gemini 3.7 Flash", "gemini-3.7-flash"},
		{"Gemini 3.7 Flash (Low)", "gemini-3.7-flash"},
		{"Gemini 3.7 Flash (Medium)", "gemini-3.7-flash"},
		{"Gemini 3.7 Flash (High)", "gemini-3.7-flash"},
		{"Gemini 3.8 Flash", "gemini-3.8-flash"},
		{"Gemini 3.8 Flash (Low)", "gemini-3.8-flash"},
		{"Gemini 3.8 Flash (Medium)", "gemini-3.8-flash"},
		{"Gemini 3.8 Flash (High)", "gemini-3.8-flash"},
		{"Gemini 4 Argon", "gemini-4-argon"},
		{"Gemini 4 Argon (Low)", "gemini-4-argon"},
		{"Gemini 4 Argon (Medium)", "gemini-4-argon"},
		{"Gemini 4 Argon (High)", "gemini-4-argon"},
		{"Gemini 4 Carbon", "gemini-4-carbon"},
		{"Gemini 4 Carbon (Low)", "gemini-4-carbon"},
		{"Gemini 4 Carbon (Medium)", "gemini-4-carbon"},
		{"Gemini 4 Carbon (High)", "gemini-4-carbon"},
		{"Gemini 4 Hydrogen", "gemini-4-hydrogen"},
		{"Gemini 4 Hydrogen (Low)", "gemini-4-hydrogen"},
		{"Gemini 4 Hydrogen (Medium)", "gemini-4-hydrogen"},
		{"Gemini 4 Hydrogen (High)", "gemini-4-hydrogen"},
		{"Gemini 4 Neon", "gemini-4-neon"},
		{"Gemini 4 Neon (Low)", "gemini-4-neon"},
		{"Gemini 4 Neon (Medium)", "gemini-4-neon"},
		{"Gemini 4 Neon (High)", "gemini-4-neon"},

		// Case, outer whitespace, and first-party provider prefixes.
		{"  Gemini 4 Carbon (Medium)  ", "gemini-4-carbon"},
		{"GEMINI 4 ARGON (MEDIUM)", "gemini-4-argon"},
		{"google/gemini-3.8-flash-medium", "gemini-3.8-flash"},
		{"gemini/gemini-4-carbon-high", "gemini-4-carbon"},
		{"vertex_ai/Gemini 4 Carbon (Medium)", "gemini-4-carbon"},
		{"google/Gemini 3.8 Flash (Medium)", "gemini-3.8-flash"},
	}

	for _, tc := range cases {
		got := res.Lookup(LookupRequest{Model: tc.query, At: at})
		if got.Status != LookupStatusMatched || got.CanonicalModel != tc.canonical || got.Row == nil {
			t.Errorf("Lookup(%q) = (%s, %q, row=%v), want (matched, %q, non-nil)",
				tc.query, got.Status, got.CanonicalModel, got.Row != nil, tc.canonical)
		}
	}

	// Verify antigravity-model-1466 prices identically to canonical gemini-4-neon.
	pAlias := res.Price(UsageInput{
		Model:   "antigravity-model-1466",
		EventTS: at,
		Input:   int64Ptr(1_000_000),
		Output:  int64Ptr(100_000),
	})
	pCanon := res.Price(UsageInput{
		Model:   "gemini-4-neon",
		EventTS: at,
		Input:   int64Ptr(1_000_000),
		Output:  int64Ptr(100_000),
	})
	if pAlias.CostSource != CostSourceCatalog || pAlias.TotalCostUSD == nil || pCanon.TotalCostUSD == nil {
		t.Fatalf("expected catalog pricing for antigravity-model-1466 and gemini-4-neon: alias=%+v canon=%+v", pAlias, pCanon)
	}
	if pAlias.TotalCostUSD.Cmp(pCanon.TotalCostUSD) != 0 {
		t.Errorf("antigravity-model-1466 cost = %s, want %s (gemini-4-neon)",
			pAlias.TotalCostUSD.RatString(), pCanon.TotalCostUSD.RatString())
	}

	// "unknown" remains unpriced.
	if got := res.Lookup(LookupRequest{Model: "unknown", At: at}); got.Status != LookupStatusNotFound {
		t.Errorf("Lookup(unknown) = %s, want not_found", got.Status)
	}
}

func TestDefaultSnapshots_OpenCodeGoogleVertexModels(t *testing.T) {
	res, err := NewDefaultResolver()
	if err != nil {
		t.Fatalf("NewDefaultResolver: %v", err)
	}
	at := time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)

	examples := []struct {
		query     string
		canonical string
	}{
		{"google-vertex/claude-sonnet-4-6@default", "claude-sonnet-4-6"},
		{"google-vertex/claude-haiku-4-5@20251001", "claude-haiku-4-5-20251001"},
	}

	tracks := []struct {
		name              string
		serviceTier       string
		contextInputTotal *int64
	}{
		// Track 1 (OTel usage events): service_tier and context_input_total absent.
		{name: "track1", serviceTier: "", contextInputTotal: nil},
		// Track 2 (transcript usage records): explicit service_tier and per-call context total.
		{name: "track2", serviceTier: ServiceTierDefault, contextInputTotal: int64Ptr(15_000)},
		{name: "track2_standard_synonym", serviceTier: "standard", contextInputTotal: int64Ptr(15_000)},
	}

	for _, ex := range examples {
		for _, tr := range tracks {
			t.Run(tr.name+"/"+ex.query, func(t *testing.T) {
				got := res.Lookup(LookupRequest{
					Model:             ex.query,
					ServiceTier:       tr.serviceTier,
					ContextInputTotal: tr.contextInputTotal,
					At:                at,
				})
				if got.Status != LookupStatusMatched || got.CanonicalModel != ex.canonical || got.Row == nil {
					t.Fatalf("Lookup(%q, %s) = (%s, %q, row=%v), want (matched, %q, non-nil)",
						ex.query, tr.name, got.Status, got.CanonicalModel, got.Row != nil, ex.canonical)
				}

				pQuery := res.Price(UsageInput{
					Model:             ex.query,
					ServiceTier:       tr.serviceTier,
					ContextInputTotal: tr.contextInputTotal,
					EventTS:           at,
					Calls:             1,
					Input:             int64Ptr(10_000),
					Output:            int64Ptr(2_000),
					CacheRead:         int64Ptr(5_000),
				})
				pCanon := res.Price(UsageInput{
					Model:             ex.canonical,
					ServiceTier:       tr.serviceTier,
					ContextInputTotal: tr.contextInputTotal,
					EventTS:           at,
					Calls:             1,
					Input:             int64Ptr(10_000),
					Output:            int64Ptr(2_000),
					CacheRead:         int64Ptr(5_000),
				})
				if pQuery.CostSource != CostSourceCatalog || pQuery.TotalCostUSD == nil || pCanon.TotalCostUSD == nil {
					t.Fatalf("Price(%q, %s) = %+v, canon = %+v; want catalog pricing", ex.query, tr.name, pQuery, pCanon)
				}
				if pQuery.TotalCostUSD.Cmp(pCanon.TotalCostUSD) != 0 {
					t.Errorf("Price(%q, %s) = %s, want %s (%s)",
						ex.query, tr.name, pQuery.TotalCostUSD.RatString(), pCanon.TotalCostUSD.RatString(), ex.canonical)
				}
			})
		}
	}

	// Additional Vertex prefix, @default suffix, and dated Claude @YYYYMMDD variants.
	extraMatched := []struct {
		query     string
		canonical string
	}{
		{"claude-sonnet-4-6@default", "claude-sonnet-4-6"},
		{"vertex_ai/claude-sonnet-4-6@default", "claude-sonnet-4-6"},
		{"google-vertex/claude-sonnet-4.6@default", "claude-sonnet-4-6"},
		{"google-vertex/claude-haiku-4-5@20251001[1m]", "claude-haiku-4-5-20251001"},
		{"google-vertex/claude-opus-4-5@20251101", "claude-opus-4-5-20251101"},
		{"google-vertex/claude-opus-4-6@20260205", "claude-opus-4-6-20260205"},
		{"google-vertex/claude-opus-4-7@20260416", "claude-opus-4-7-20260416"},
		{"google-vertex/claude-sonnet-4-5@20250929", "claude-sonnet-4-5-20250929"},
		{"google-vertex/gemini-2.5-pro", "gemini-2.5-pro"},
	}
	for _, tc := range extraMatched {
		got := res.Lookup(LookupRequest{Model: tc.query, At: at})
		if got.Status != LookupStatusMatched || got.CanonicalModel != tc.canonical || got.Row == nil {
			t.Errorf("Lookup(%q) = (%s, %q, row=%v), want (matched, %q, non-nil)",
				tc.query, got.Status, got.CanonicalModel, got.Row != nil, tc.canonical)
		}
	}

	// Ambiguity and safety guards: unknown @-suffixes, unknown dated versions,
	// reseller prefixes, and empty stripped names must NOT match.
	wantNotFound := []string{
		"google-vertex/claude-haiku-4-5@20990101",
		"google-vertex/claude-sonnet-4-6@beta",
		"bedrock/claude-sonnet-4-6@default",
		"bedrock/claude-haiku-4-5@20251001",
		"google-vertex/@default",
		"@default",
	}
	for _, m := range wantNotFound {
		got := res.Lookup(LookupRequest{Model: m, At: at})
		if got.Status != LookupStatusNotFound {
			t.Errorf("Lookup(%q) = (%s, %q), want not_found", m, got.Status, got.CanonicalModel)
		}
	}

	// Unpriceable bare family names remain unpriceable under google-vertex/ and @default.
	for _, m := range []string{"google-vertex/opus", "google-vertex/opus@default"} {
		got := res.Lookup(LookupRequest{Model: m, At: at})
		if got.Status != LookupStatusUnpriceable {
			t.Errorf("Lookup(%q) = (%s, %q), want unpriceable", m, got.Status, got.CanonicalModel)
		}
	}
}
