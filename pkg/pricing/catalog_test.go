package pricing

import (
	"os"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestDefaultCatalog_Invariants(t *testing.T) {
	cat, err := DefaultCatalog()
	if err != nil {
		t.Fatalf("DefaultCatalog failed: %v", err)
	}
	if err := cat.Validate(); err != nil {
		t.Fatalf("DefaultCatalog.Validate failed: %v", err)
	}

	if len(cat.Prices) == 0 {
		t.Fatal("catalog has zero price rows")
	}

	shaPattern := regexp.MustCompile(`^[0-9a-f]{40}$`)
	if !shaPattern.MatchString(cat.Source.CommitSHA) {
		t.Errorf("source.commit_sha %q is not a 40-char lowercase hex SHA", cat.Source.CommitSHA)
	}
	if _, err := time.Parse("2006-01-02", cat.Source.RetrievedAt); err != nil {
		t.Errorf("source.retrieved_at %q is not YYYY-MM-DD: %v", cat.Source.RetrievedAt, err)
	}
	if cat.Source.License != "MIT" {
		t.Errorf("source.license = %q, want MIT", cat.Source.License)
	}
	const wantCopyright = "Copyright (c) 2023 Berri AI"
	if !strings.Contains(cat.Source.Attribution, wantCopyright) || !strings.Contains(cat.Source.Attribution, "MIT") {
		t.Errorf("source.attribution %q must contain %q and MIT", cat.Source.Attribution, wantCopyright)
	}
	noticeBytes, err := os.ReadFile("NOTICE")
	if err != nil {
		t.Fatalf("read NOTICE: %v", err)
	}
	noticeText := string(noticeBytes)
	if !strings.Contains(noticeText, wantCopyright) || !strings.Contains(noticeText, "Permission is hereby granted, free of charge") {
		t.Errorf("NOTICE must contain verbatim %q and full MIT license text", wantCopyright)
	}

	// DefaultNormalizationRules must match the embedded catalog and never include
	// reseller prefixes.
	defNorm := DefaultNormalizationRules()
	if !reflect.DeepEqual(cat.Normalization, defNorm) {
		t.Errorf("embedded catalog normalization %+v != DefaultNormalizationRules() %+v", cat.Normalization, defNorm)
	}
	for _, p := range defNorm.StripProviderPrefixes {
		for _, forbidden := range []string{"bedrock/", "azure/", "openrouter/", "github_copilot/"} {
			if p == forbidden {
				t.Errorf("DefaultNormalizationRules.StripProviderPrefixes must not contain reseller prefix %q", p)
			}
		}
	}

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

	models := make(map[string]bool, len(cat.Prices))
	for i, row := range cat.Prices {
		models[row.ModelKey] = true
		if !allowedProviders[row.Provider] {
			t.Errorf("prices[%d] (%s) has unexpected provider %q", i, row.ModelKey, row.Provider)
		}
		if !allowedTiers[row.ServiceTier] {
			t.Errorf("prices[%d] (%s) has unexpected service_tier %q", i, row.ModelKey, row.ServiceTier)
		}
		if strings.Contains(row.ModelKey, "/") {
			t.Errorf("prices[%d] model_key %q must not contain provider prefix", i, row.ModelKey)
		}
		if strings.HasSuffix(row.ModelKey, "[1m]") {
			t.Errorf("prices[%d] model_key %q must strip [1m] suffix into alias", i, row.ModelKey)
		}
	}

	// Every alias must resolve to an existing model_key in prices.
	for alias, target := range cat.ModelAliases {
		if !models[target] {
			t.Errorf("alias %q targets missing model_key %q", alias, target)
		}
	}

	// Representative models across all Scion harnesses must resolve.
	res, err := NewDefaultResolver()
	if err != nil {
		t.Fatalf("NewDefaultResolver: %v", err)
	}
	at := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)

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

	// Reseller-prefixed models must not match first-party catalog entries
	// (including when the suffix after bedrock/ is an exact canonical model_key).
	for _, m := range []string{"bedrock/anthropic.claude-opus-4-6", "bedrock/claude-opus-4-6"} {
		gotBedrock := res.Lookup(LookupRequest{Model: m, At: at})
		if gotBedrock.Status != LookupStatusNotFound {
			t.Errorf("Lookup(%q) status = %s, want not_found", m, gotBedrock.Status)
		}
	}

	// Real catalog R1 check: gpt-5.4 has default/flex @272k but priority @0 only.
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

func TestCatalogValidate_RejectsOverlappingEffectiveRanges(t *testing.T) {
	t2 := "2026-06-01T00:00:00Z"
	cat := &Catalog{
		SchemaVersion: CatalogSchemaVersion,
		Source: CatalogSource{
			CommitSHA:   "0123456789abcdef0123456789abcdef01234567",
			RetrievedAt: "2026-12-02",
			License:     "MIT",
		},
		Prices: []PriceRow{
			{
				ModelKey:      "test-model",
				Provider:      "anthropic",
				ServiceTier:   ServiceTierDefault,
				EffectiveFrom: "2026-01-01T00:00:00Z",
				EffectiveTo:   &t2,
				InputPer1M:    "3",
				OutputPer1M:   "15",
				PricingSource: PricingSourceLiteLLM,
				Priority:      PriorityCatalog,
			},
			{
				ModelKey:      "test-model",
				Provider:      "anthropic",
				ServiceTier:   ServiceTierDefault,
				EffectiveFrom: "2026-05-01T00:00:00Z",
				EffectiveTo:   nil,
				InputPer1M:    "2",
				OutputPer1M:   "10",
				PricingSource: PricingSourceLiteLLM,
				Priority:      PriorityCatalog,
			},
		},
	}

	if err := cat.Validate(); err == nil {
		t.Fatal("expected Validate to reject overlapping effective ranges")
	}
}
