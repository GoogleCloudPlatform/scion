package pricing

import (
	"math"
	"math/big"
	"testing"
	"time"
)

func int64Ptr(v int64) *int64   { return &v }
func strPtr(s string) *string   { return &s }
func ratStr(r *big.Rat) string  { s, _ := FormatExactDecimal(r); return s }
func mustRat(s string) *big.Rat { r, _ := ParseDecimal(s); return r }

func testSnapshots() []*Snapshot {
	return []*Snapshot{
		{
			SchemaVersion: CatalogSchemaVersion,
			EffectiveDate: "2026-01-01",
			Source: CatalogSource{
				Name:        "LiteLLM",
				CommitSHA:   "1111111111111111111111111111111111111111",
				RetrievedAt: "2026-01-01",
				License:     "MIT",
				Attribution: "test",
			},
			Normalization: DefaultNormalizationRules(),
			Prices: []PriceRow{
				{
					ModelKey:                   "model-a",
					Provider:                   "anthropic",
					ServiceTier:                ServiceTierDefault,
					ContextTierThresholdTokens: 0,
					InputPer1M:                 "10",
					OutputPer1M:                "30",
					CacheReadPer1M:             strPtr("1"),
					CacheWrite5mPer1M:          strPtr("12.5"),
					CacheWrite1hPer1M:          strPtr("20"),
					PricingSource:              PricingSourceLiteLLM,
					Priority:                   PriorityCatalog,
				},
				{
					ModelKey:                   "model-nocache",
					Provider:                   "openai",
					ServiceTier:                ServiceTierDefault,
					ContextTierThresholdTokens: 0,
					InputPer1M:                 "2",
					OutputPer1M:                "8",
					CacheReadPer1M:             strPtr("0.5"),
					CacheWrite5mPer1M:          nil,
					CacheWrite1hPer1M:          nil,
					PricingSource:              PricingSourceLiteLLM,
					Priority:                   PriorityCatalog,
				},
			},
			ModelAliases: map[string]string{
				"model-a[1m]": "model-a",
			},
			UnpriceableModels: []string{"opus", "sonnet"},
		},
		{
			SchemaVersion: CatalogSchemaVersion,
			EffectiveDate: "2026-06-01",
			Source: CatalogSource{
				Name:        "LiteLLM",
				CommitSHA:   "2222222222222222222222222222222222222222",
				RetrievedAt: "2026-06-01",
				License:     "MIT",
				Attribution: "test",
			},
			Normalization: DefaultNormalizationRules(),
			Prices: []PriceRow{
				{
					ModelKey:                   "model-a",
					Provider:                   "anthropic",
					ServiceTier:                ServiceTierDefault,
					ContextTierThresholdTokens: 0,
					InputPer1M:                 "5",
					OutputPer1M:                "25",
					CacheReadPer1M:             strPtr("0.5"),
					CacheWrite5mPer1M:          strPtr("6.25"),
					CacheWrite1hPer1M:          strPtr("10"),
					PricingSource:              PricingSourceLiteLLM,
					Priority:                   PriorityCatalog,
				},
				{
					ModelKey:                   "model-a",
					Provider:                   "anthropic",
					ServiceTier:                ServiceTierDefault,
					ContextTierThresholdTokens: 200000,
					InputPer1M:                 "10",
					OutputPer1M:                "50",
					CacheReadPer1M:             strPtr("1"),
					CacheWrite5mPer1M:          strPtr("12.5"),
					CacheWrite1hPer1M:          strPtr("20"),
					PricingSource:              PricingSourceLiteLLM,
					Priority:                   PriorityCatalog,
				},
				{
					ModelKey:                   "model-nocache",
					Provider:                   "openai",
					ServiceTier:                ServiceTierDefault,
					ContextTierThresholdTokens: 0,
					InputPer1M:                 "2",
					OutputPer1M:                "8",
					CacheReadPer1M:             strPtr("0.5"),
					CacheWrite5mPer1M:          nil,
					CacheWrite1hPer1M:          nil,
					PricingSource:              PricingSourceLiteLLM,
					Priority:                   PriorityCatalog,
				},
			},
			ModelAliases: map[string]string{
				"model-a[1m]": "model-a",
			},
			UnpriceableModels: []string{"opus", "sonnet"},
		},
	}
}

func TestResolver_EffectiveDateAndContextTier(t *testing.T) {
	res, err := NewResolver(testSnapshots())
	if err != nil {
		t.Fatalf("NewResolver: %v", err)
	}

	// Event before the first snapshot (2025-06-01 < 2026-01-01) uses first snapshot.
	preFirst := time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC)
	gotPre := res.Lookup(LookupRequest{Model: "model-a", At: preFirst})
	if gotPre.Status != LookupStatusMatched || gotPre.Row.InputPer1M != "10" || gotPre.SnapshotDate != "2026-01-01" {
		t.Fatalf("pre-first lookup = %+v, want input=10 from 2026-01-01", gotPre)
	}

	// Before 2026-06-01 -> snapshot 2026-01-01 (input 10, no 200k tier).
	before := time.Date(2026, 5, 31, 23, 59, 59, 0, time.UTC)
	gotBefore := res.Lookup(LookupRequest{Model: "model-a", At: before, ContextInputTotal: int64Ptr(300_000)})
	if gotBefore.Status != LookupStatusMatched || gotBefore.Row.InputPer1M != "10" || gotBefore.Row.ContextTierThresholdTokens != 0 {
		t.Fatalf("before boundary = %+v, want input=10 threshold=0", gotBefore)
	}

	// At exact 2026-06-01T00:00:00Z -> snapshot 2026-06-01 (5 / 25 at <=200k).
	atBoundary := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	gotAt := res.Lookup(LookupRequest{Model: "model-a[1m]", At: atBoundary, ContextInputTotal: int64Ptr(200000)})
	if gotAt.Status != LookupStatusMatched || gotAt.Row.InputPer1M != "5" || gotAt.Row.ContextTierThresholdTokens != 0 {
		t.Fatalf("at 200000 tokens = %+v, want base tier input=5", gotAt)
	}

	// Strictly above 200k (200001) -> 200k tier (10 / 50).
	gotAbove := res.Lookup(LookupRequest{Model: "model-a", At: atBoundary, ContextInputTotal: int64Ptr(200001)})
	if gotAbove.Status != LookupStatusMatched || gotAbove.Row.InputPer1M != "10" || gotAbove.Row.ContextTierThresholdTokens != 200000 {
		t.Fatalf("at 200001 tokens = %+v, want 200k tier input=10", gotAbove)
	}
}

func TestResolver_DerivedHistoryScenarios(t *testing.T) {
	// 3 snapshots covering:
	// - rev4 R1: alias-vs-real-model (claude-haiku-4.5 alias in s1 -> real model in s2;
	//   effort alias gemini-4-neon-medium in s1 -> real model in s2)
	// - dropped tier in s2, re-added tier in s3 (priority on claude-opus-4-6)
	// - dropped 200k tier in s2, new 200k tier on gpt-5.4 in s2
	// - whole-model drop (grok-4.6 absent in s2 -> falls back to s1; re-added in s3)
	s1 := &Snapshot{
		SchemaVersion: CatalogSchemaVersion,
		EffectiveDate: "2026-01-01",
		Source:        CatalogSource{CommitSHA: "1111111111111111111111111111111111111111", RetrievedAt: "2026-01-01", License: "MIT"},
		Normalization: DefaultNormalizationRules(),
		Prices: []PriceRow{
			{ModelKey: "claude-haiku-4-5", Provider: "anthropic", ServiceTier: ServiceTierDefault, InputPer1M: "1", OutputPer1M: "5", PricingSource: PricingSourceLiteLLM, Priority: PriorityCatalog},
			{ModelKey: "gemini-4-neon", Provider: "gemini", ServiceTier: ServiceTierDefault, InputPer1M: "3", OutputPer1M: "15", PricingSource: PricingSourceLiteLLM, Priority: PriorityCatalog},
			{ModelKey: "claude-opus-4-6", Provider: "anthropic", ServiceTier: ServiceTierDefault, InputPer1M: "5", OutputPer1M: "25", PricingSource: PricingSourceLiteLLM, Priority: PriorityCatalog},
			{ModelKey: "claude-opus-4-6", Provider: "anthropic", ServiceTier: ServiceTierDefault, ContextTierThresholdTokens: 200000, InputPer1M: "10", OutputPer1M: "50", PricingSource: PricingSourceLiteLLM, Priority: PriorityCatalog},
			{ModelKey: "claude-opus-4-6", Provider: "anthropic", ServiceTier: ServiceTierPriority, InputPer1M: "8", OutputPer1M: "40", PricingSource: PricingSourceLiteLLM, Priority: PriorityCatalog},
			{ModelKey: "gpt-5.4", Provider: "openai", ServiceTier: ServiceTierDefault, InputPer1M: "2.5", OutputPer1M: "15", PricingSource: PricingSourceLiteLLM, Priority: PriorityCatalog},
			{ModelKey: "grok-4.6", Provider: "xai", ServiceTier: ServiceTierDefault, InputPer1M: "2", OutputPer1M: "6", PricingSource: PricingSourceLiteLLM, Priority: PriorityCatalog},
		},
		ModelAliases: map[string]string{
			"claude-haiku-4.5":     "claude-haiku-4-5",
			"gemini-4-neon-medium": "gemini-4-neon",
		},
	}

	s2 := &Snapshot{
		SchemaVersion: CatalogSchemaVersion,
		EffectiveDate: "2026-02-01",
		Source:        CatalogSource{CommitSHA: "2222222222222222222222222222222222222222", RetrievedAt: "2026-02-01", License: "MIT"},
		Normalization: DefaultNormalizationRules(),
		Prices: []PriceRow{
			{ModelKey: "claude-haiku-4-5", Provider: "anthropic", ServiceTier: ServiceTierDefault, InputPer1M: "1", OutputPer1M: "5", PricingSource: PricingSourceLiteLLM, Priority: PriorityCatalog},
			{ModelKey: "claude-haiku-4.5", Provider: "anthropic", ServiceTier: ServiceTierDefault, InputPer1M: "7", OutputPer1M: "35", PricingSource: PricingSourceLiteLLM, Priority: PriorityCatalog},
			{ModelKey: "gemini-4-neon", Provider: "gemini", ServiceTier: ServiceTierDefault, InputPer1M: "3", OutputPer1M: "15", PricingSource: PricingSourceLiteLLM, Priority: PriorityCatalog},
			{ModelKey: "gemini-4-neon-medium", Provider: "gemini", ServiceTier: ServiceTierDefault, InputPer1M: "4", OutputPer1M: "20", PricingSource: PricingSourceLiteLLM, Priority: PriorityCatalog},
			// claude-opus-4-6 drops both 200k and priority tiers in s2.
			{ModelKey: "claude-opus-4-6", Provider: "anthropic", ServiceTier: ServiceTierDefault, InputPer1M: "5", OutputPer1M: "25", PricingSource: PricingSourceLiteLLM, Priority: PriorityCatalog},
			// gpt-5.4 adds 200k tier in s2.
			{ModelKey: "gpt-5.4", Provider: "openai", ServiceTier: ServiceTierDefault, InputPer1M: "2.5", OutputPer1M: "15", PricingSource: PricingSourceLiteLLM, Priority: PriorityCatalog},
			{ModelKey: "gpt-5.4", Provider: "openai", ServiceTier: ServiceTierDefault, ContextTierThresholdTokens: 200000, InputPer1M: "5", OutputPer1M: "22.5", PricingSource: PricingSourceLiteLLM, Priority: PriorityCatalog},
			// grok-4.6 is absent entirely from s2.
		},
	}

	s3 := &Snapshot{
		SchemaVersion: CatalogSchemaVersion,
		EffectiveDate: "2026-03-01",
		Source:        CatalogSource{CommitSHA: "3333333333333333333333333333333333333333", RetrievedAt: "2026-03-01", License: "MIT"},
		Normalization: DefaultNormalizationRules(),
		Prices: []PriceRow{
			{ModelKey: "claude-haiku-4-5", Provider: "anthropic", ServiceTier: ServiceTierDefault, InputPer1M: "1", OutputPer1M: "5", PricingSource: PricingSourceLiteLLM, Priority: PriorityCatalog},
			{ModelKey: "claude-haiku-4.5", Provider: "anthropic", ServiceTier: ServiceTierDefault, InputPer1M: "7", OutputPer1M: "35", PricingSource: PricingSourceLiteLLM, Priority: PriorityCatalog},
			// claude-opus-4-6 re-adds priority tier at new rate 9.
			{ModelKey: "claude-opus-4-6", Provider: "anthropic", ServiceTier: ServiceTierDefault, InputPer1M: "5", OutputPer1M: "25", PricingSource: PricingSourceLiteLLM, Priority: PriorityCatalog},
			{ModelKey: "claude-opus-4-6", Provider: "anthropic", ServiceTier: ServiceTierPriority, InputPer1M: "9", OutputPer1M: "45", PricingSource: PricingSourceLiteLLM, Priority: PriorityCatalog},
			// grok-4.6 reappears at new rate 3.
			{ModelKey: "grok-4.6", Provider: "xai", ServiceTier: ServiceTierDefault, InputPer1M: "3", OutputPer1M: "9", PricingSource: PricingSourceLiteLLM, Priority: PriorityCatalog},
		},
	}

	res, err := NewResolver([]*Snapshot{s1, s2, s3})
	if err != nil {
		t.Fatalf("NewResolver: %v", err)
	}

	t1 := time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 2, 15, 0, 0, 0, 0, time.UTC)
	t3 := time.Date(2026, 3, 15, 0, 0, 0, 0, time.UTC)
	ctx300k := int64(300_000)

	// 1. rev4 R1: alias -> real model transitions cleanly at s2 (no shadowing!).
	if got := res.Lookup(LookupRequest{Model: "claude-haiku-4.5", At: t1}); got.Status != LookupStatusMatched || got.CanonicalModel != "claude-haiku-4-5" || got.Row.InputPer1M != "1" {
		t.Errorf("s1 claude-haiku-4.5 = %+v, want alias -> claude-haiku-4-5 @ 1", got)
	}
	if got := res.Lookup(LookupRequest{Model: "claude-haiku-4.5", At: t2}); got.Status != LookupStatusMatched || got.CanonicalModel != "claude-haiku-4.5" || got.Row.InputPer1M != "7" {
		t.Errorf("s2 claude-haiku-4.5 = %+v, want real claude-haiku-4.5 @ 7", got)
	}
	if got := res.Lookup(LookupRequest{Model: "gemini-4-neon-medium", At: t1}); got.Status != LookupStatusMatched || got.CanonicalModel != "gemini-4-neon" || got.Row.InputPer1M != "3" {
		t.Errorf("s1 gemini-4-neon-medium = %+v, want alias -> gemini-4-neon @ 3", got)
	}
	if got := res.Lookup(LookupRequest{Model: "gemini-4-neon-medium", At: t2}); got.Status != LookupStatusMatched || got.CanonicalModel != "gemini-4-neon-medium" || got.Row.InputPer1M != "4" {
		t.Errorf("s2 gemini-4-neon-medium = %+v, want real gemini-4-neon-medium @ 4", got)
	}

	// 2. Dropped tier in s2, re-added tier in s3:
	if got := res.Lookup(LookupRequest{Model: "claude-opus-4-6", ContextInputTotal: &ctx300k, At: t1}); got.Status != LookupStatusMatched || got.Row.InputPer1M != "10" {
		t.Errorf("s1 opus@300k = %+v, want 200k tier @ 10", got)
	}
	if got := res.Lookup(LookupRequest{Model: "claude-opus-4-6", ContextInputTotal: &ctx300k, At: t2}); got.Status != LookupStatusMatched || got.Row.InputPer1M != "5" || got.Row.ContextTierThresholdTokens != 0 {
		t.Errorf("s2 opus@300k = %+v, want base tier @ 5", got)
	}
	if got := res.Lookup(LookupRequest{Model: "claude-opus-4-6", ServiceTier: ServiceTierPriority, At: t2}); got.Status != LookupStatusNotFound {
		t.Errorf("s2 opus priority (dropped) = %+v, want not_found", got)
	}
	if got := res.Lookup(LookupRequest{Model: "claude-opus-4-6", ServiceTier: ServiceTierPriority, At: t3}); got.Status != LookupStatusMatched || got.Row.InputPer1M != "9" {
		t.Errorf("s3 opus priority (re-added) = %+v, want input=9", got)
	}

	// 3. New tier added in s2 starts at s2 (not backdated to s1):
	if got := res.Lookup(LookupRequest{Model: "gpt-5.4", ContextInputTotal: &ctx300k, At: t1}); got.Status != LookupStatusMatched || got.Row.InputPer1M != "2.5" || got.Row.ContextTierThresholdTokens != 0 {
		t.Errorf("s1 gpt-5.4@300k = %+v, want base @ 2.5", got)
	}
	if got := res.Lookup(LookupRequest{Model: "gpt-5.4", ContextInputTotal: &ctx300k, At: t2}); got.Status != LookupStatusMatched || got.Row.InputPer1M != "5" || got.Row.ContextTierThresholdTokens != 200000 {
		t.Errorf("s2 gpt-5.4@300k = %+v, want 200k @ 5", got)
	}

	// 4. Whole-model drop in s2 falls back to s1, then reappears in s3:
	if got := res.Lookup(LookupRequest{Model: "grok-4.6", At: t2}); got.Status != LookupStatusMatched || got.Row.InputPer1M != "2" || got.SnapshotDate != "2026-01-01" {
		t.Errorf("s2 grok-4.6 (whole-model fallback) = %+v, want input=2 from 2026-01-01", got)
	}
	if got := res.Lookup(LookupRequest{Model: "grok-4.6", At: t3}); got.Status != LookupStatusMatched || got.Row.InputPer1M != "3" || got.SnapshotDate != "2026-03-01" {
		t.Errorf("s3 grok-4.6 (re-added) = %+v, want input=3 from 2026-03-01", got)
	}
}

func TestResolver_Price_5mVs1hCacheAndCacheSavings(t *testing.T) {
	res, err := NewResolver(testSnapshots())
	if err != nil {
		t.Fatalf("NewResolver: %v", err)
	}
	at := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)

	p := res.Price(UsageInput{
		Model:        "model-a",
		ServiceTier:  "standard",
		EventTS:      at,
		Input:        int64Ptr(100_000),
		Output:       int64Ptr(20_000),
		CacheRead:    int64Ptr(50_000),
		CacheWrite:   int64Ptr(40_000),
		CacheWrite1h: int64Ptr(10_000),
	})

	if p.CostSource != CostSourceCatalog {
		t.Fatalf("CostSource = %s, want catalog (reason=%s)", p.CostSource, p.UnpricedReason)
	}
	if got := ratStr(p.TotalCostUSD); got != "1.3125" {
		t.Errorf("TotalCostUSD = %s, want 1.3125", got)
	}
	if got := ratStr(p.CacheWrite5mCostUSD); got != "0.1875" {
		t.Errorf("CacheWrite5mCostUSD = %s, want 0.1875", got)
	}
	if got := ratStr(p.CacheWrite1hCostUSD); got != "0.1" {
		t.Errorf("CacheWrite1hCostUSD = %s, want 0.1", got)
	}
	if got := ratStr(p.CacheSavingsUSD); got != "0.225" {
		t.Errorf("CacheSavingsUSD = %s, want 0.225", got)
	}
	if p.SummableTokens != 210_000 {
		t.Errorf("SummableTokens = %d, want 210000", p.SummableTokens)
	}
}

func TestResolver_Price_NoSilentCacheFallback(t *testing.T) {
	res, err := NewResolver(testSnapshots())
	if err != nil {
		t.Fatalf("NewResolver: %v", err)
	}
	at := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)

	okPriced := res.Price(UsageInput{
		Model:      "model-nocache",
		EventTS:    at,
		Input:      int64Ptr(1_000_000),
		Output:     int64Ptr(500_000),
		CacheWrite: int64Ptr(0),
	})
	if okPriced.CostSource != CostSourceCatalog || ratStr(okPriced.TotalCostUSD) != "6" {
		t.Fatalf("zero cache_write = (%s, %v), want (catalog, 6)", okPriced.CostSource, okPriced.TotalCostUSD)
	}

	unpriced := res.Price(UsageInput{
		Model:      "model-nocache",
		EventTS:    at,
		Input:      int64Ptr(1_000_000),
		Output:     int64Ptr(500_000),
		CacheWrite: int64Ptr(1000),
	})
	if unpriced.CostSource != CostSourceUnpriced || unpriced.TotalCostUSD != nil {
		t.Fatalf("non-zero cache_write with nil rate = (%s, %v), want unpriced", unpriced.CostSource, unpriced.TotalCostUSD)
	}
	if unpriced.UnpricedReason != "missing_cache_write_5m_rate" {
		t.Errorf("UnpricedReason = %q, want missing_cache_write_5m_rate", unpriced.UnpricedReason)
	}
	if unpriced.UnpricedTokens != 1_501_000 {
		t.Errorf("UnpricedTokens = %d, want 1501000", unpriced.UnpricedTokens)
	}
}

func TestResolver_Price_PrecedenceOverrideReportedCatalogNull(t *testing.T) {
	overrideRow := PriceRow{
		ModelKey:                   "model-a",
		Provider:                   "anthropic",
		ServiceTier:                ServiceTierDefault,
		ContextTierThresholdTokens: 0,
		EffectiveFrom:              "2026-06-01T00:00:00Z",
		InputPer1M:                 "1",
		OutputPer1M:                "2",
		CacheReadPer1M:             strPtr("0.1"),
		CacheWrite5mPer1M:          strPtr("1.25"),
		CacheWrite1hPer1M:          strPtr("2"),
		PricingSource:              PricingSourceOverride,
		Priority:                   PriorityOverride,
	}

	at := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)

	// 1. Operator override beats BOTH reported cost and catalog (even at 1M context > 200k).
	resWithOverride, err := NewResolver(testSnapshots(), WithOverrides([]PriceRow{overrideRow}))
	if err != nil {
		t.Fatalf("NewResolver with override: %v", err)
	}
	pOverride := resWithOverride.Price(UsageInput{
		Model:                "model-a",
		EventTS:              at,
		Input:                int64Ptr(1_000_000),
		Output:               int64Ptr(1_000_000),
		ReportedCostMicros:   int64Ptr(99_000_000),
		ReportedCostCurrency: "USD",
	})
	if pOverride.CostSource != CostSourceOverride || ratStr(pOverride.TotalCostUSD) != "3" {
		t.Fatalf("override precedence = (%s, %v), want (override, 3)", pOverride.CostSource, pOverride.TotalCostUSD)
	}

	// 2. Without override, reported USD beats catalog AND scales category costs proportionally.
	resNoOverride, err := NewResolver(testSnapshots())
	if err != nil {
		t.Fatalf("NewResolver: %v", err)
	}
	pReported := resNoOverride.Price(UsageInput{
		Model:                "model-a",
		EventTS:              at,
		Input:                int64Ptr(100_000),
		Output:               int64Ptr(100_000),
		ReportedCostMicros:   int64Ptr(6_000_000),
		ReportedCostCurrency: "USD",
	})
	if pReported.CostSource != CostSourceReported || ratStr(pReported.TotalCostUSD) != "6" {
		t.Fatalf("reported precedence = (%s, %v), want (reported, 6)", pReported.CostSource, pReported.TotalCostUSD)
	}
	if ratStr(pReported.InputCostUSD) != "1" || ratStr(pReported.OutputCostUSD) != "5" {
		t.Errorf("scaled categories = (%s, %s), want (1, 5)", ratStr(pReported.InputCostUSD), ratStr(pReported.OutputCostUSD))
	}

	// Non-USD reported cost falls through to catalog ($0.50 + $2.50 = $3).
	pNonUSD := resNoOverride.Price(UsageInput{
		Model:                "model-a",
		EventTS:              at,
		Input:                int64Ptr(100_000),
		Output:               int64Ptr(100_000),
		ReportedCostMicros:   int64Ptr(6_000_000),
		ReportedCostCurrency: "EUR",
	})
	if pNonUSD.CostSource != CostSourceCatalog || ratStr(pNonUSD.TotalCostUSD) != "3" {
		t.Fatalf("non-USD fallthrough = (%s, %v), want (catalog, 3)", pNonUSD.CostSource, pNonUSD.TotalCostUSD)
	}

	// Context-tier auto-derivation: 1M input (> 200k) automatically hits 200k tier ($10/$50 -> $60).
	pHighCtx := resNoOverride.Price(UsageInput{
		Model:   "model-a",
		EventTS: at,
		Input:   int64Ptr(1_000_000),
		Output:  int64Ptr(1_000_000),
	})
	if pHighCtx.CostSource != CostSourceCatalog || ratStr(pHighCtx.TotalCostUSD) != "60" {
		t.Fatalf("high context tier = (%s, %v), want (catalog, 60)", pHighCtx.CostSource, pHighCtx.TotalCostUSD)
	}

	// 3. Unpriceable model without override/reported -> unpriced.
	pUnpriceable := resNoOverride.Price(UsageInput{
		Model:   "opus",
		EventTS: at,
		Input:   int64Ptr(1000),
		Output:  int64Ptr(500),
	})
	if pUnpriceable.CostSource != CostSourceUnpriced || pUnpriceable.TotalCostUSD != nil || pUnpriceable.UnpricedReason != "unpriceable_model" {
		t.Fatalf("unpriceable = %+v, want unpriced/unpriceable_model", pUnpriceable)
	}
}

func TestAggregateGroup_AllOrNothingHonestyAndMalformedPoison(t *testing.T) {
	res, err := NewResolver(testSnapshots())
	if err != nil {
		t.Fatalf("NewResolver: %v", err)
	}
	at := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)

	priced1 := res.Price(UsageInput{
		Model:     "model-a",
		EventTS:   at,
		Input:     int64Ptr(100_000),
		Output:    int64Ptr(0),
		CacheRead: int64Ptr(100_000),
	})
	zeroTokenUnpriced := res.Price(UsageInput{
		Model:   "opus",
		EventTS: at,
	})
	tokenBearingUnpriced := res.Price(UsageInput{
		Model:   "opus",
		EventTS: at,
		Input:   int64Ptr(400),
		Output:  int64Ptr(100),
	})

	// Valid zero-token unpriced row does NOT poison TotalCostUSD.
	clean := AggregateGroup([]PricedUsage{priced1, zeroTokenUnpriced})
	if clean.TotalCostUSD == nil || clean.TotalCostUSD.Cmp(mustRat("0.55")) != 0 {
		t.Fatalf("clean group TotalCostUSD = %v, want 0.55", clean.TotalCostUSD)
	}
	if clean.CacheSavingsUSD.Cmp(mustRat("0.45")) != 0 {
		t.Errorf("clean group CacheSavingsUSD = %v, want 0.45", clean.CacheSavingsUSD)
	}
	if clean.UnpricedTokens != 0 || clean.UnpricedRows != 0 {
		t.Errorf("clean group unpriced = (%d tokens, %d rows), want (0, 0)", clean.UnpricedTokens, clean.UnpricedRows)
	}

	// Token-bearing unpriced row poisons TotalCostUSD.
	mixed := AggregateGroup([]PricedUsage{priced1, tokenBearingUnpriced})
	if mixed.TotalCostUSD != nil || mixed.UnpricedTokens != 500 || mixed.UnpricedRows != 1 {
		t.Fatalf("mixed group = (total=%v, unpricedTokens=%d, unpricedRows=%d), want (nil, 500, 1)",
			mixed.TotalCostUSD, mixed.UnpricedTokens, mixed.UnpricedRows)
	}

	// rev4 O2: Malformed rows (negative calls or negative tokens) ALWAYS poison TotalCostUSD.
	negCalls := res.Price(UsageInput{
		Model:   "model-a",
		EventTS: at,
		Calls:   -1,
		Output:  int64Ptr(1_000_000),
	})
	negTokens := res.Price(UsageInput{
		Model:   "model-a",
		EventTS: at,
		Input:   int64Ptr(-1),
		Output:  int64Ptr(1_000_000),
	})
	negCallsZeroTok := res.Price(UsageInput{
		Model:   "model-a",
		EventTS: at,
		Calls:   -1,
	})

	for name, bad := range map[string]PricedUsage{
		"negative_calls":           negCalls,
		"negative_tokens":          negTokens,
		"negative_calls_zero_toks": negCallsZeroTok,
	} {
		grp := AggregateGroup([]PricedUsage{priced1, bad})
		if grp.TotalCostUSD != nil || grp.UnpricedRows != 1 {
			t.Errorf("group with %s = (total=%v, unpricedRows=%d), want (nil, 1)", name, grp.TotalCostUSD, grp.UnpricedRows)
		}
	}
	grpBoth := AggregateGroup([]PricedUsage{priced1, negCalls, negTokens})
	if grpBoth.TotalCostUSD != nil || grpBoth.UnpricedRows != 2 || grpBoth.UnpricedTokens != 2_000_000 {
		t.Errorf("group with negCalls+negTokens = (total=%v, rows=%d, tokens=%d), want (nil, 2, 2000000)",
			grpBoth.TotalCostUSD, grpBoth.UnpricedRows, grpBoth.UnpricedTokens)
	}
}

func TestResolver_ServiceTierAboveContextThresholdNoSilentFallback(t *testing.T) {
	snap := &Snapshot{
		SchemaVersion: CatalogSchemaVersion,
		EffectiveDate: "2026-01-01",
		Source:        CatalogSource{CommitSHA: "0123456789abcdef0123456789abcdef01234567", RetrievedAt: "2026-01-01", License: "MIT"},
		Normalization: DefaultNormalizationRules(),
		Prices: []PriceRow{
			{ModelKey: "tiered-model", Provider: "openai", ServiceTier: ServiceTierDefault, ContextTierThresholdTokens: 0, InputPer1M: "2.5", OutputPer1M: "15", PricingSource: PricingSourceLiteLLM, Priority: PriorityCatalog},
			{ModelKey: "tiered-model", Provider: "openai", ServiceTier: ServiceTierDefault, ContextTierThresholdTokens: 272000, InputPer1M: "5", OutputPer1M: "22.5", PricingSource: PricingSourceLiteLLM, Priority: PriorityCatalog},
			{ModelKey: "tiered-model", Provider: "openai", ServiceTier: ServiceTierPriority, ContextTierThresholdTokens: 0, InputPer1M: "5", OutputPer1M: "30", PricingSource: PricingSourceLiteLLM, Priority: PriorityCatalog},
			{ModelKey: "tiered-model", Provider: "openai", ServiceTier: ServiceTierFlex, ContextTierThresholdTokens: 0, InputPer1M: "1.25", OutputPer1M: "7.5", PricingSource: PricingSourceLiteLLM, Priority: PriorityCatalog},
			{ModelKey: "tiered-model", Provider: "openai", ServiceTier: ServiceTierFlex, ContextTierThresholdTokens: 272000, InputPer1M: "2.5", OutputPer1M: "11.25", PricingSource: PricingSourceLiteLLM, Priority: PriorityCatalog},
		},
	}

	res, err := NewResolver([]*Snapshot{snap})
	if err != nil {
		t.Fatalf("NewResolver: %v", err)
	}
	at := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)

	prio300k := res.Price(UsageInput{Model: "tiered-model", ServiceTier: ServiceTierPriority, EventTS: at, Input: int64Ptr(300_000), Output: int64Ptr(10_000)})
	if prio300k.CostSource != CostSourceUnpriced || prio300k.TotalCostUSD != nil || prio300k.UnpricedReason != "no_matching_tier" {
		t.Fatalf("priority@300k = (%s, %v, %q), want (unpriced, nil, no_matching_tier)", prio300k.CostSource, prio300k.TotalCostUSD, prio300k.UnpricedReason)
	}

	prio100k := res.Price(UsageInput{Model: "tiered-model", ServiceTier: ServiceTierPriority, EventTS: at, Input: int64Ptr(100_000), Output: int64Ptr(10_000)})
	if prio100k.CostSource != CostSourceCatalog || ratStr(prio100k.TotalCostUSD) != "0.8" {
		t.Fatalf("priority@100k = (%s, %v), want (catalog, 0.8)", prio100k.CostSource, prio100k.TotalCostUSD)
	}

	flex300k := res.Price(UsageInput{Model: "tiered-model", ServiceTier: ServiceTierFlex, EventTS: at, Input: int64Ptr(300_000), Output: int64Ptr(10_000)})
	if flex300k.CostSource != CostSourceCatalog || ratStr(flex300k.TotalCostUSD) != "0.8625" || flex300k.MatchedRow.ContextTierThresholdTokens != 272000 {
		t.Fatalf("flex@300k = (%s, %v, %+v), want (catalog, 0.8625, 272000)", flex300k.CostSource, flex300k.TotalCostUSD, flex300k.MatchedRow)
	}
}

func TestResolver_Price_AggregatedMultiCallOnTieredModel(t *testing.T) {
	res, err := NewResolver(testSnapshots())
	if err != nil {
		t.Fatalf("NewResolver: %v", err)
	}
	at := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)

	agg := res.Price(UsageInput{Model: "model-a", EventTS: at, Calls: 5, Input: int64Ptr(300_000), Output: int64Ptr(10_000)})
	if agg.CostSource != CostSourceUnpriced || agg.UnpricedReason != "aggregated_calls_on_tiered_model" {
		t.Fatalf("aggregated tiered = (%s, %q), want (unpriced, aggregated_calls_on_tiered_model)", agg.CostSource, agg.UnpricedReason)
	}

	withCtx := res.Price(UsageInput{Model: "model-a", EventTS: at, Calls: 5, Input: int64Ptr(300_000), Output: int64Ptr(10_000), ContextInputTotal: int64Ptr(60_000)})
	if withCtx.CostSource != CostSourceCatalog || withCtx.MatchedRow.ContextTierThresholdTokens != 0 {
		t.Fatalf("aggregated with explicit context = (%s, %+v), want catalog@0", withCtx.CostSource, withCtx.MatchedRow)
	}

	untiered := res.Price(UsageInput{Model: "model-nocache", EventTS: at, Calls: 5, Input: int64Ptr(300_000), Output: int64Ptr(10_000)})
	if untiered.CostSource != CostSourceCatalog {
		t.Fatalf("aggregated untiered = (%s, %q), want catalog", untiered.CostSource, untiered.UnpricedReason)
	}

	tieredOverrides := []PriceRow{
		{ModelKey: "model-nocache", Provider: "openai", ServiceTier: ServiceTierDefault, ContextTierThresholdTokens: 0, EffectiveFrom: "2026-01-01T00:00:00Z", InputPer1M: "1", OutputPer1M: "2", PricingSource: PricingSourceOverride, Priority: PriorityOverride},
		{ModelKey: "model-nocache", Provider: "openai", ServiceTier: ServiceTierDefault, ContextTierThresholdTokens: 200000, EffectiveFrom: "2026-01-01T00:00:00Z", InputPer1M: "2", OutputPer1M: "4", PricingSource: PricingSourceOverride, Priority: PriorityOverride},
	}
	resTieredOv, err := NewResolver(testSnapshots(), WithOverrides(tieredOverrides))
	if err != nil {
		t.Fatalf("NewResolver tiered overrides: %v", err)
	}
	aggOv := resTieredOv.Price(UsageInput{Model: "model-nocache", EventTS: at, Calls: 5, Input: int64Ptr(300_000), Output: int64Ptr(10_000)})
	if aggOv.CostSource != CostSourceUnpriced || aggOv.UnpricedReason != "aggregated_calls_on_tiered_model" {
		t.Fatalf("aggregated tiered override = (%s, %q), want (unpriced, aggregated_calls_on_tiered_model)", aggOv.CostSource, aggOv.UnpricedReason)
	}

	aggReported := res.Price(UsageInput{Model: "model-a", EventTS: at, Calls: 5, Input: int64Ptr(300_000), Output: int64Ptr(10_000), ReportedCostMicros: int64Ptr(5_000_000), ReportedCostCurrency: "USD"})
	if aggReported.CostSource != CostSourceReported || ratStr(aggReported.TotalCostUSD) != "5" {
		t.Fatalf("aggregated reported = (%s, %v), want (reported, 5)", aggReported.CostSource, aggReported.TotalCostUSD)
	}
	if aggReported.InputCostUSD != nil || aggReported.OutputCostUSD != nil || aggReported.CacheReadCostUSD != nil || aggReported.CacheSavingsUSD != nil {
		t.Errorf("aggregated reported must leave category breakdown nil")
	}
}

func TestResolver_NormalizationDrivenByCatalogData(t *testing.T) {
	at := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)

	resWithNorm, err := NewResolver(testSnapshots())
	if err != nil {
		t.Fatalf("NewResolver with normalization: %v", err)
	}
	if got := resWithNorm.Lookup(LookupRequest{Model: "model-nocache[1m]", At: at}); got.Status != LookupStatusMatched {
		t.Errorf("model-nocache[1m] with StripSuffixes = %s, want matched", got.Status)
	}
	if got := resWithNorm.Lookup(LookupRequest{Model: "google/model-nocache", At: at}); got.Status != LookupStatusMatched {
		t.Errorf("google/model-nocache with StripProviderPrefixes = %s, want matched", got.Status)
	}
	if got := resWithNorm.Lookup(LookupRequest{Model: "model-nocache", ServiceTier: "standard", At: at}); got.Status != LookupStatusMatched {
		t.Errorf("service_tier=standard with ServiceTierSynonyms = %s, want matched", got.Status)
	}

	snapsNoNorm := testSnapshots()
	for _, s := range snapsNoNorm {
		s.Normalization = NormalizationRules{}
	}
	resNoNorm, err := NewResolver(snapsNoNorm)
	if err != nil {
		t.Fatalf("NewResolver without normalization: %v", err)
	}
	if got := resNoNorm.Lookup(LookupRequest{Model: "model-nocache[1m]", At: at}); got.Status != LookupStatusNotFound {
		t.Errorf("model-nocache[1m] without StripSuffixes = %s, want not_found", got.Status)
	}
	if got := resNoNorm.Lookup(LookupRequest{Model: "google/model-nocache", At: at}); got.Status != LookupStatusNotFound {
		t.Errorf("google/model-nocache without StripProviderPrefixes = %s, want not_found", got.Status)
	}
	if got := resNoNorm.Lookup(LookupRequest{Model: "model-nocache", ServiceTier: "standard", At: at}); got.Status != LookupStatusNotFound {
		t.Errorf("service_tier=standard without ServiceTierSynonyms = %s, want not_found", got.Status)
	}
}

func TestResolver_Price_TokenCountOverflow(t *testing.T) {
	res, err := NewResolver(testSnapshots())
	if err != nil {
		t.Fatalf("NewResolver: %v", err)
	}
	at := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)

	overflow := res.Price(UsageInput{Model: "model-nocache", EventTS: at, Input: int64Ptr(math.MaxInt64), Output: int64Ptr(1)})
	if overflow.CostSource != CostSourceUnpriced || overflow.UnpricedReason != "token_count_overflow" || overflow.TotalCostUSD != nil {
		t.Fatalf("overflow = (%s, %q, %v), want (unpriced, token_count_overflow, nil)", overflow.CostSource, overflow.UnpricedReason, overflow.TotalCostUSD)
	}

	priced := res.Price(UsageInput{Model: "model-nocache", EventTS: at, Input: int64Ptr(1_000_000)})
	group := AggregateGroup([]PricedUsage{priced, overflow})
	if group.TotalCostUSD != nil || group.UnpricedRows != 1 {
		t.Fatalf("group with overflow row = (total=%v, unpricedRows=%d), want (nil, 1)", group.TotalCostUSD, group.UnpricedRows)
	}
}

func TestResolver_Price_PartialOverrideFallsThroughToReported(t *testing.T) {
	partialOverride := PriceRow{
		ModelKey:       "model-a",
		Provider:       "anthropic",
		ServiceTier:    ServiceTierDefault,
		EffectiveFrom:  "2026-06-01T00:00:00Z",
		InputPer1M:     "1",
		OutputPer1M:    "2",
		CacheReadPer1M: nil,
		PricingSource:  PricingSourceOverride,
		Priority:       PriorityOverride,
	}
	res, err := NewResolver(testSnapshots(), WithOverrides([]PriceRow{partialOverride}))
	if err != nil {
		t.Fatalf("NewResolver: %v", err)
	}
	at := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)

	withReported := res.Price(UsageInput{Model: "model-a", EventTS: at, Input: int64Ptr(100_000), CacheRead: int64Ptr(50_000), ReportedCostMicros: int64Ptr(2_500_000), ReportedCostCurrency: "USD"})
	if withReported.CostSource != CostSourceReported || ratStr(withReported.TotalCostUSD) != "2.5" {
		t.Fatalf("partial override + reported = (%s, %v), want (reported, 2.5)", withReported.CostSource, withReported.TotalCostUSD)
	}

	noReported := res.Price(UsageInput{Model: "model-a", EventTS: at, Input: int64Ptr(100_000), CacheRead: int64Ptr(50_000)})
	if noReported.CostSource != CostSourceUnpriced || noReported.UnpricedReason != "missing_cache_read_rate" {
		t.Fatalf("partial override without reported = (%s, %q), want (unpriced, missing_cache_read_rate)", noReported.CostSource, noReported.UnpricedReason)
	}
}

func TestResolver_Price_InconsistentCacheWrite1hExceedsTotal(t *testing.T) {
	res, err := NewResolver(testSnapshots())
	if err != nil {
		t.Fatalf("NewResolver: %v", err)
	}
	at := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)

	got := res.Price(UsageInput{Model: "model-a", EventTS: at, Input: int64Ptr(100), CacheWrite: int64Ptr(50), CacheWrite1h: int64Ptr(200)})
	if got.CostSource != CostSourceUnpriced || got.UnpricedReason != "inconsistent_cache_write" || got.TotalCostUSD != nil {
		t.Fatalf("inconsistent cache_write = (%s, %q, %v), want (unpriced, inconsistent_cache_write, nil)", got.CostSource, got.UnpricedReason, got.TotalCostUSD)
	}
	if got.SummableTokens != 150 || got.UnpricedTokens != 150 {
		t.Errorf("inconsistent cache_write tokens = (summable=%d, unpriced=%d), want (150, 150)", got.SummableTokens, got.UnpricedTokens)
	}
}

func TestNewResolver_RejectsUnpriceableOverride(t *testing.T) {
	ov := PriceRow{
		ModelKey:      "opus",
		Provider:      "anthropic",
		ServiceTier:   ServiceTierDefault,
		EffectiveFrom: "2026-01-01T00:00:00Z",
		InputPer1M:    "5",
		OutputPer1M:   "25",
		PricingSource: PricingSourceOverride,
		Priority:      PriorityOverride,
	}
	if _, err := NewResolver(testSnapshots(), WithOverrides([]PriceRow{ov})); err == nil {
		t.Fatal("expected NewResolver to reject override targeting unpriceable model")
	}
}

func TestNewResolver_RejectsInvalidOverrides(t *testing.T) {
	cases := []struct {
		name string
		row  PriceRow
	}{
		{
			name: "priority below PriorityOverride",
			row: PriceRow{
				ModelKey:      "model-a",
				Provider:      "anthropic",
				ServiceTier:   ServiceTierDefault,
				EffectiveFrom: "2026-01-01T00:00:00Z",
				InputPer1M:    "1",
				OutputPer1M:   "2",
				PricingSource: PricingSourceOverride,
				Priority:      50,
			},
		},
		{
			name: "non-lowercase service_tier",
			row: PriceRow{
				ModelKey:      "model-a",
				Provider:      "anthropic",
				ServiceTier:   "Priority",
				EffectiveFrom: "2026-01-01T00:00:00Z",
				InputPer1M:    "1",
				OutputPer1M:   "2",
				PricingSource: PricingSourceOverride,
				Priority:      PriorityOverride,
			},
		},
		{
			name: "synonym service_tier standard",
			row: PriceRow{
				ModelKey:      "model-a",
				Provider:      "anthropic",
				ServiceTier:   "standard",
				EffectiveFrom: "2026-01-01T00:00:00Z",
				InputPer1M:    "1",
				OutputPer1M:   "2",
				PricingSource: PricingSourceOverride,
				Priority:      PriorityOverride,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := NewResolver(testSnapshots(), WithOverrides([]PriceRow{tc.row})); err == nil {
				t.Fatalf("expected NewResolver to reject invalid override (%s)", tc.name)
			}
		})
	}
}

func TestResolver_OverrideCrossTierContextGuard(t *testing.T) {
	// Overrides define default@0, default@200000, and priority@0 (no priority@200000).
	overrides := []PriceRow{
		{
			ModelKey:                   "ov-tiered",
			Provider:                   "openai",
			ServiceTier:                ServiceTierDefault,
			ContextTierThresholdTokens: 0,
			EffectiveFrom:              "2026-01-01T00:00:00Z",
			InputPer1M:                 "2",
			OutputPer1M:                "10",
			PricingSource:              PricingSourceOverride,
			Priority:                   PriorityOverride,
		},
		{
			ModelKey:                   "ov-tiered",
			Provider:                   "openai",
			ServiceTier:                ServiceTierDefault,
			ContextTierThresholdTokens: 200000,
			EffectiveFrom:              "2026-01-01T00:00:00Z",
			InputPer1M:                 "4",
			OutputPer1M:                "20",
			PricingSource:              PricingSourceOverride,
			Priority:                   PriorityOverride,
		},
		{
			ModelKey:                   "ov-tiered",
			Provider:                   "openai",
			ServiceTier:                ServiceTierPriority,
			ContextTierThresholdTokens: 0,
			EffectiveFrom:              "2026-01-01T00:00:00Z",
			InputPer1M:                 "5",
			OutputPer1M:                "25",
			PricingSource:              PricingSourceOverride,
			Priority:                   PriorityOverride,
		},
	}

	res, err := NewResolver(testSnapshots(), WithOverrides(overrides))
	if err != nil {
		t.Fatalf("NewResolver: %v", err)
	}
	at := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)

	// Priority at 300k context MUST NOT fall back to priority@0 -> not_found / unpriced.
	ctx300k := int64(300_000)
	if got := res.Lookup(LookupRequest{Model: "ov-tiered", ServiceTier: ServiceTierPriority, ContextInputTotal: &ctx300k, At: at}); got.Status != LookupStatusNotFound {
		t.Fatalf("override priority@300k = %+v, want not_found", got)
	}

	// Priority at 100k context matches priority@0 cleanly.
	ctx100k := int64(100_000)
	if got := res.Lookup(LookupRequest{Model: "ov-tiered", ServiceTier: ServiceTierPriority, ContextInputTotal: &ctx100k, At: at}); got.Status != LookupStatusMatched || got.Row.InputPer1M != "5" {
		t.Fatalf("override priority@100k = %+v, want matched input=5", got)
	}
}

func TestResolver_MutantKillers_CacheRead1hExclusiveEndAndNegativeTokens(t *testing.T) {
	closedEnd := "2026-06-01T00:00:00Z"
	snap := &Snapshot{
		SchemaVersion: CatalogSchemaVersion,
		EffectiveDate: "2026-01-01",
		Source:        CatalogSource{CommitSHA: "0123456789abcdef0123456789abcdef01234567", RetrievedAt: "2026-01-01", License: "MIT"},
		Normalization: DefaultNormalizationRules(),
		Prices: []PriceRow{
			{ModelKey: "nocache-model", Provider: "openai", ServiceTier: ServiceTierDefault, InputPer1M: "2", OutputPer1M: "8", CacheReadPer1M: nil, CacheWrite5mPer1M: strPtr("2.5"), CacheWrite1hPer1M: nil, PricingSource: PricingSourceLiteLLM, Priority: PriorityCatalog},
		},
	}
	closedOverride := PriceRow{
		ModelKey:      "closed-ov",
		Provider:      "openai",
		ServiceTier:   ServiceTierDefault,
		EffectiveFrom: "2026-01-01T00:00:00Z",
		EffectiveTo:   &closedEnd,
		InputPer1M:    "1",
		OutputPer1M:   "2",
		PricingSource: PricingSourceOverride,
		Priority:      PriorityOverride,
	}

	res, err := NewResolver([]*Snapshot{snap}, WithOverrides([]PriceRow{closedOverride}))
	if err != nil {
		t.Fatalf("NewResolver: %v", err)
	}
	inRange := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)

	noRead := res.Price(UsageInput{Model: "nocache-model", EventTS: inRange, Input: int64Ptr(1000), CacheRead: int64Ptr(500)})
	if noRead.CostSource != CostSourceUnpriced || noRead.UnpricedReason != "missing_cache_read_rate" {
		t.Errorf("missing cache_read = (%s, %q), want (unpriced, missing_cache_read_rate)", noRead.CostSource, noRead.UnpricedReason)
	}

	no1h := res.Price(UsageInput{Model: "nocache-model", EventTS: inRange, Input: int64Ptr(1000), CacheWrite: int64Ptr(500), CacheWrite1h: int64Ptr(200)})
	if no1h.CostSource != CostSourceUnpriced || no1h.UnpricedReason != "missing_cache_write_1h_rate" {
		t.Errorf("missing cache_write_1h = (%s, %q), want (unpriced, missing_cache_write_1h_rate)", no1h.CostSource, no1h.UnpricedReason)
	}

	// Exclusive effective_to on override with NO successor: lookup at exact effective_to -> not_found.
	atEnd := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	if gotEnd := res.Lookup(LookupRequest{Model: "closed-ov", At: atEnd}); gotEnd.Status != LookupStatusNotFound {
		t.Errorf("override lookup at exact effective_to = %s, want not_found", gotEnd.Status)
	}

	negTok := res.Price(UsageInput{Model: "nocache-model", EventTS: inRange, Input: int64Ptr(-100)})
	if negTok.CostSource != CostSourceUnpriced || negTok.UnpricedReason != "negative_tokens" {
		t.Errorf("negative tokens = (%s, %q), want (unpriced, negative_tokens)", negTok.CostSource, negTok.UnpricedReason)
	}
}

func TestDefaultResolver_Claude56Priced(t *testing.T) {
	res, err := NewDefaultResolver()
	if err != nil {
		t.Fatalf("NewDefaultResolver: %v", err)
	}
	at := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)

	tests := []struct {
		query         string
		wantCanonical string
		wantInput     string
		wantOutput    string
		wantCacheRead string
		wantCW5m      string
		wantCW1h      string
		// Cost for 1000 input + 500 output + 2000 cache_read + 400 cache_write_5m + 100 cache_write_1h
		// Sonnet 5.6: (1000*2 + 500*10 + 2000*0.1 + 400*2.5 + 100*4) / 1e6 = (2000 + 5000 + 200 + 1000 + 400) / 1e6 = 8600 / 1e6 = 43/5000
		// Opus 5.6:   (1000*4 + 500*20 + 2000*0.2 + 400*5   + 100*8) / 1e6 = (4000 + 10000 + 400 + 2000 + 800) / 1e6 = 17200 / 1e6 = 43/2500
		wantTotalRat string
	}{
		{
			query:         "claude-sonnet-5-6",
			wantCanonical: "claude-sonnet-5-6",
			wantInput:     "2",
			wantOutput:    "10",
			wantCacheRead: "0.1",
			wantCW5m:      "2.5",
			wantCW1h:      "4",
			wantTotalRat:  "43/5000",
		},
		{
			query:         "claude-sonnet-5.6",
			wantCanonical: "claude-sonnet-5-6",
			wantInput:     "2",
			wantOutput:    "10",
			wantCacheRead: "0.1",
			wantCW5m:      "2.5",
			wantCW1h:      "4",
			wantTotalRat:  "43/5000",
		},
		{
			query:         "anthropic/claude-sonnet-5-6",
			wantCanonical: "claude-sonnet-5-6",
			wantInput:     "2",
			wantOutput:    "10",
			wantCacheRead: "0.1",
			wantCW5m:      "2.5",
			wantCW1h:      "4",
			wantTotalRat:  "43/5000",
		},
		{
			query:         "claude-sonnet-5-6[1m]",
			wantCanonical: "claude-sonnet-5-6",
			wantInput:     "2",
			wantOutput:    "10",
			wantCacheRead: "0.1",
			wantCW5m:      "2.5",
			wantCW1h:      "4",
			wantTotalRat:  "43/5000",
		},
		{
			query:         "claude-opus-5-6",
			wantCanonical: "claude-opus-5-6",
			wantInput:     "4",
			wantOutput:    "20",
			wantCacheRead: "0.2",
			wantCW5m:      "5",
			wantCW1h:      "8",
			wantTotalRat:  "43/2500",
		},
		{
			query:         "claude-opus-5.6",
			wantCanonical: "claude-opus-5-6",
			wantInput:     "4",
			wantOutput:    "20",
			wantCacheRead: "0.2",
			wantCW5m:      "5",
			wantCW1h:      "8",
			wantTotalRat:  "43/2500",
		},
		{
			query:         "anthropic/claude-opus-5-6",
			wantCanonical: "claude-opus-5-6",
			wantInput:     "4",
			wantOutput:    "20",
			wantCacheRead: "0.2",
			wantCW5m:      "5",
			wantCW1h:      "8",
			wantTotalRat:  "43/2500",
		},
		{
			query:         "claude-opus-5-6[1m]",
			wantCanonical: "claude-opus-5-6",
			wantInput:     "4",
			wantOutput:    "20",
			wantCacheRead: "0.2",
			wantCW5m:      "5",
			wantCW1h:      "8",
			wantTotalRat:  "43/2500",
		},
	}

	for _, tc := range tests {
		t.Run(tc.query, func(t *testing.T) {
			lr := res.Lookup(LookupRequest{Model: tc.query, At: at})
			if lr.Status != LookupStatusMatched || lr.Row == nil {
				t.Fatalf("Lookup(%q) = (%s, %v), want matched", tc.query, lr.Status, lr.Row)
			}
			if lr.CanonicalModel != tc.wantCanonical {
				t.Errorf("CanonicalModel = %q, want %q", lr.CanonicalModel, tc.wantCanonical)
			}
			if lr.Row.InputPer1M != tc.wantInput || lr.Row.OutputPer1M != tc.wantOutput {
				t.Errorf("InputPer1M/OutputPer1M = (%q, %q), want (%q, %q)", lr.Row.InputPer1M, lr.Row.OutputPer1M, tc.wantInput, tc.wantOutput)
			}
			if lr.Row.CacheReadPer1M == nil || *lr.Row.CacheReadPer1M != tc.wantCacheRead {
				t.Errorf("CacheReadPer1M = %v, want %q", lr.Row.CacheReadPer1M, tc.wantCacheRead)
			}
			if lr.Row.CacheWrite5mPer1M == nil || *lr.Row.CacheWrite5mPer1M != tc.wantCW5m {
				t.Errorf("CacheWrite5mPer1M = %v, want %q", lr.Row.CacheWrite5mPer1M, tc.wantCW5m)
			}
			if lr.Row.CacheWrite1hPer1M == nil || *lr.Row.CacheWrite1hPer1M != tc.wantCW1h {
				t.Errorf("CacheWrite1hPer1M = %v, want %q", lr.Row.CacheWrite1hPer1M, tc.wantCW1h)
			}

			priced := res.Price(UsageInput{
				Model:        tc.query,
				EventTS:      at,
				Input:        int64Ptr(1000),
				Output:       int64Ptr(500),
				CacheRead:    int64Ptr(2000),
				CacheWrite:   int64Ptr(500),
				CacheWrite1h: int64Ptr(100),
			})
			if priced.CostSource != CostSourceCatalog {
				t.Fatalf("CostSource = %s (reason=%q), want catalog", priced.CostSource, priced.UnpricedReason)
			}
			if priced.TotalCostUSD == nil || priced.TotalCostUSD.RatString() != tc.wantTotalRat {
				t.Errorf("TotalCostUSD = %v, want %s", priced.TotalCostUSD, tc.wantTotalRat)
			}
			if priced.UnpricedTokens != 0 {
				t.Errorf("UnpricedTokens = %d, want 0", priced.UnpricedTokens)
			}
		})
	}
}

func TestDefaultResolver_UnknownModelUnpricedNil(t *testing.T) {
	res, err := NewDefaultResolver()
	if err != nil {
		t.Fatalf("NewDefaultResolver: %v", err)
	}
	at := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)

	const model = "claude-unknown-99-9"
	lr := res.Lookup(LookupRequest{Model: model, At: at})
	if lr.Status != LookupStatusNotFound {
		t.Fatalf("Lookup(%q) = %s, want not_found", model, lr.Status)
	}

	// Without provider-reported cost: explicitly unpriced (nil, never zero).
	unpriced := res.Price(UsageInput{
		Model:   model,
		EventTS: at,
		Input:   int64Ptr(1000),
		Output:  int64Ptr(500),
	})
	if unpriced.CostSource != CostSourceUnpriced {
		t.Errorf("CostSource = %s, want unpriced", unpriced.CostSource)
	}
	if unpriced.TotalCostUSD != nil {
		t.Errorf("TotalCostUSD = %v, want nil", unpriced.TotalCostUSD)
	}
	if unpriced.UnpricedTokens != 1500 {
		t.Errorf("UnpricedTokens = %d, want 1500", unpriced.UnpricedTokens)
	}

	// With provider-reported USD cost: falls back to reported cost cleanly.
	reportedMicros := int64(12500) // $0.0125
	reported := res.Price(UsageInput{
		Model:                model,
		EventTS:              at,
		Input:                int64Ptr(1000),
		Output:               int64Ptr(500),
		ReportedCostMicros:   &reportedMicros,
		ReportedCostCurrency: "USD",
	})
	if reported.CostSource != CostSourceReported {
		t.Errorf("CostSource = %s, want reported", reported.CostSource)
	}
	if reported.TotalCostUSD == nil || reported.TotalCostUSD.RatString() != "1/80" {
		t.Errorf("TotalCostUSD = %v, want 1/80 ($0.0125)", reported.TotalCostUSD)
	}
}
