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

func testCatalog() *Catalog {
	mid := "2026-06-01T00:00:00Z"
	return &Catalog{
		SchemaVersion: CatalogSchemaVersion,
		Source: CatalogSource{
			Name:        "LiteLLM",
			CommitSHA:   "0123456789abcdef0123456789abcdef01234567",
			RetrievedAt: "2026-12-02",
			License:     "MIT",
			Attribution: "test",
		},
		Normalization: DefaultNormalizationRules(),
		Prices: []PriceRow{
			// Effective-dated model with old and new rates + 200k context tier.
			{
				ModelKey:                   "model-a",
				Provider:                   "anthropic",
				ServiceTier:                ServiceTierDefault,
				ContextTierThresholdTokens: 0,
				EffectiveFrom:              "2026-01-01T00:00:00Z",
				EffectiveTo:                &mid,
				InputPer1M:                 "10",
				OutputPer1M:                "30",
				CacheReadPer1M:             strPtr("1"),
				CacheWrite5mPer1M:          strPtr("12.5"),
				CacheWrite1hPer1M:          strPtr("20"),
				PricingSource:              PricingSourceLiteLLM,
				Priority:                   PriorityCatalog,
			},
			{
				ModelKey:                   "model-a",
				Provider:                   "anthropic",
				ServiceTier:                ServiceTierDefault,
				ContextTierThresholdTokens: 0,
				EffectiveFrom:              mid,
				EffectiveTo:                nil,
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
				EffectiveFrom:              mid,
				EffectiveTo:                nil,
				InputPer1M:                 "10",
				OutputPer1M:                "50",
				CacheReadPer1M:             strPtr("1"),
				CacheWrite5mPer1M:          strPtr("12.5"),
				CacheWrite1hPer1M:          strPtr("20"),
				PricingSource:              PricingSourceLiteLLM,
				Priority:                   PriorityCatalog,
			},
			// Model with NO cache write rates (to test zero silent fallback).
			{
				ModelKey:                   "model-nocache",
				Provider:                   "openai",
				ServiceTier:                ServiceTierDefault,
				ContextTierThresholdTokens: 0,
				EffectiveFrom:              "2026-01-01T00:00:00Z",
				EffectiveTo:                nil,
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
	}
}

func TestResolver_EffectiveDateAndContextTier(t *testing.T) {
	res, err := NewResolver(testCatalog())
	if err != nil {
		t.Fatalf("NewResolver: %v", err)
	}

	// Before 2026-06-01 -> old rate (10 / 30).
	before := time.Date(2026, 5, 31, 23, 59, 59, 0, time.UTC)
	gotBefore := res.Lookup(LookupRequest{Model: "model-a", At: before})
	if gotBefore.Status != LookupStatusMatched || gotBefore.Row.InputPer1M != "10" {
		t.Fatalf("before boundary = %+v, want input=10", gotBefore)
	}

	// At exact 2026-06-01T00:00:00Z -> new rate (5 / 25), half-open [from, to).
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

func TestResolver_Price_5mVs1hCacheAndCacheSavings(t *testing.T) {
	res, err := NewResolver(testCatalog())
	if err != nil {
		t.Fatalf("NewResolver: %v", err)
	}
	at := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)

	// 100k input ($0.50), 20k output ($0.50), 50k cache_read ($0.025),
	// 40k total cache_write with 10k 1h => 30k 5m ($0.1875) + 10k 1h ($0.10).
	// Total = 0.5 + 0.5 + 0.025 + 0.1875 + 0.1 = $1.3125.
	// Cache savings = 50k * (5 - 0.5) / 1M = $0.225.
	p := res.Price(UsageInput{
		Model:        "model-a",
		ServiceTier:  "standard", // normalizes to "default"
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
	res, err := NewResolver(testCatalog())
	if err != nil {
		t.Fatalf("NewResolver: %v", err)
	}
	at := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)

	// Zero cache_write tokens -> prices cleanly even though cache_write_5m is nil.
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

	// Non-zero cache_write tokens with nil cache_write_5m rate -> MUST be unpriced.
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

	// 1. Operator override beats BOTH reported cost and catalog.
	resWithOverride, err := NewResolver(testCatalog(), WithOverrides([]PriceRow{overrideRow}))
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
	resNoOverride, err := NewResolver(testCatalog())
	if err != nil {
		t.Fatalf("NewResolver: %v", err)
	}
	// 100k input + 100k output has context_input_total = 100k <= 200k (base tier: $5/$25).
	// Catalog would be $0.50 input + $2.50 output = $3.00 (1:5 ratio).
	// Reported is $6.00 (6_000_000 micros) => scaled input=$1, output=$5.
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

func TestAggregateGroup_AllOrNothingHonesty(t *testing.T) {
	res, err := NewResolver(testCatalog())
	if err != nil {
		t.Fatalf("NewResolver: %v", err)
	}
	at := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)

	// 100k input + 100k cache_read = 200k context (base tier: $5 input, $0.50 cache_read).
	// Cost = $0.50 + $0.05 = $0.55; cache savings = 100k * ($5 - $0.50) / 1M = $0.45.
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

	// Group with priced row + zero-token unpriced row -> TotalCostUSD is NOT poisoned.
	clean := AggregateGroup([]PricedUsage{priced1, zeroTokenUnpriced})
	if clean.TotalCostUSD == nil || clean.TotalCostUSD.Cmp(mustRat("0.55")) != 0 {
		t.Fatalf("clean group TotalCostUSD = %v, want 0.55", clean.TotalCostUSD)
	}
	if clean.PricedSubtotalUSD.Cmp(mustRat("0.55")) != 0 {
		t.Errorf("clean group PricedSubtotalUSD = %v, want 0.55", clean.PricedSubtotalUSD)
	}
	if clean.CacheSavingsUSD.Cmp(mustRat("0.45")) != 0 {
		t.Errorf("clean group CacheSavingsUSD = %v, want 0.45", clean.CacheSavingsUSD)
	}
	if clean.UnpricedTokens != 0 || clean.UnpricedRows != 0 {
		t.Errorf("clean group unpriced = (%d tokens, %d rows), want (0, 0)", clean.UnpricedTokens, clean.UnpricedRows)
	}

	// Group with any token-bearing unpriced row -> TotalCostUSD MUST be nil,
	// while PricedSubtotalUSD and UnpricedTokens remain accurate.
	mixed := AggregateGroup([]PricedUsage{priced1, tokenBearingUnpriced})
	if mixed.TotalCostUSD != nil {
		t.Fatalf("mixed group TotalCostUSD = %v, want nil", mixed.TotalCostUSD)
	}
	if mixed.PricedSubtotalUSD.Cmp(mustRat("0.55")) != 0 {
		t.Errorf("mixed group PricedSubtotalUSD = %v, want 0.55", mixed.PricedSubtotalUSD)
	}
	if mixed.UnpricedTokens != 500 || mixed.UnpricedRows != 1 || mixed.PricedRows != 1 {
		t.Errorf("mixed group counts = (unpricedTokens=%d, unpricedRows=%d, pricedRows=%d), want (500, 1, 1)",
			mixed.UnpricedTokens, mixed.UnpricedRows, mixed.PricedRows)
	}
}

func TestResolver_ServiceTierAboveContextThresholdNoSilentFallback(t *testing.T) {
	cat := &Catalog{
		SchemaVersion: CatalogSchemaVersion,
		Source: CatalogSource{
			CommitSHA:   "0123456789abcdef0123456789abcdef01234567",
			RetrievedAt: "2026-12-02",
			License:     "MIT",
		},
		Prices: []PriceRow{
			{
				ModelKey:                   "tiered-model",
				Provider:                   "openai",
				ServiceTier:                ServiceTierDefault,
				ContextTierThresholdTokens: 0,
				EffectiveFrom:              "2026-01-01T00:00:00Z",
				InputPer1M:                 "2.5",
				OutputPer1M:                "15",
				PricingSource:              PricingSourceLiteLLM,
				Priority:                   PriorityCatalog,
			},
			{
				ModelKey:                   "tiered-model",
				Provider:                   "openai",
				ServiceTier:                ServiceTierDefault,
				ContextTierThresholdTokens: 272000,
				EffectiveFrom:              "2026-01-01T00:00:00Z",
				InputPer1M:                 "5",
				OutputPer1M:                "22.5",
				PricingSource:              PricingSourceLiteLLM,
				Priority:                   PriorityCatalog,
			},
			{
				ModelKey:                   "tiered-model",
				Provider:                   "openai",
				ServiceTier:                ServiceTierPriority,
				ContextTierThresholdTokens: 0,
				EffectiveFrom:              "2026-01-01T00:00:00Z",
				InputPer1M:                 "5",
				OutputPer1M:                "30",
				PricingSource:              PricingSourceLiteLLM,
				Priority:                   PriorityCatalog,
			},
			{
				ModelKey:                   "tiered-model",
				Provider:                   "openai",
				ServiceTier:                ServiceTierFlex,
				ContextTierThresholdTokens: 0,
				EffectiveFrom:              "2026-01-01T00:00:00Z",
				InputPer1M:                 "1.25",
				OutputPer1M:                "7.5",
				PricingSource:              PricingSourceLiteLLM,
				Priority:                   PriorityCatalog,
			},
			{
				ModelKey:                   "tiered-model",
				Provider:                   "openai",
				ServiceTier:                ServiceTierFlex,
				ContextTierThresholdTokens: 272000,
				EffectiveFrom:              "2026-01-01T00:00:00Z",
				InputPer1M:                 "2.5",
				OutputPer1M:                "11.25",
				PricingSource:              PricingSourceLiteLLM,
				Priority:                   PriorityCatalog,
			},
		},
	}

	res, err := NewResolver(cat)
	if err != nil {
		t.Fatalf("NewResolver: %v", err)
	}
	at := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)

	// Priority at 300k context MUST be unpriced (must not fall back to priority@0).
	prio300k := res.Price(UsageInput{
		Model:       "tiered-model",
		ServiceTier: ServiceTierPriority,
		EventTS:     at,
		Input:       int64Ptr(300_000),
		Output:      int64Ptr(10_000),
	})
	if prio300k.CostSource != CostSourceUnpriced || prio300k.TotalCostUSD != nil || prio300k.UnpricedReason != "no_matching_tier" {
		t.Fatalf("priority@300k = (%s, %v, %q), want (unpriced, nil, no_matching_tier)",
			prio300k.CostSource, prio300k.TotalCostUSD, prio300k.UnpricedReason)
	}

	// Priority at 100k context prices at priority@0 ($0.50 + $0.30 = $0.80).
	prio100k := res.Price(UsageInput{
		Model:       "tiered-model",
		ServiceTier: ServiceTierPriority,
		EventTS:     at,
		Input:       int64Ptr(100_000),
		Output:      int64Ptr(10_000),
	})
	if prio100k.CostSource != CostSourceCatalog || ratStr(prio100k.TotalCostUSD) != "0.8" {
		t.Fatalf("priority@100k = (%s, %v), want (catalog, 0.8)", prio100k.CostSource, prio100k.TotalCostUSD)
	}

	// Flex with a full tier set prices at flex@272000 (300k*2.5 + 10k*11.25 = 0.75 + 0.1125 = 0.8625).
	flex300k := res.Price(UsageInput{
		Model:       "tiered-model",
		ServiceTier: ServiceTierFlex,
		EventTS:     at,
		Input:       int64Ptr(300_000),
		Output:      int64Ptr(10_000),
	})
	if flex300k.CostSource != CostSourceCatalog || ratStr(flex300k.TotalCostUSD) != "0.8625" || flex300k.MatchedRow.ContextTierThresholdTokens != 272000 {
		t.Fatalf("flex@300k = (%s, %v, threshold=%v), want (catalog, 0.8625, 272000)",
			flex300k.CostSource, flex300k.TotalCostUSD, flex300k.MatchedRow)
	}
}

func TestResolver_Price_AggregatedMultiCallOnTieredModel(t *testing.T) {
	res, err := NewResolver(testCatalog())
	if err != nil {
		t.Fatalf("NewResolver: %v", err)
	}
	at := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)

	// Aggregated Calls > 1 without per-call ContextInputTotal on a tiered model -> unpriced.
	agg := res.Price(UsageInput{
		Model:   "model-a",
		EventTS: at,
		Calls:   5,
		Input:   int64Ptr(300_000),
		Output:  int64Ptr(10_000),
	})
	if agg.CostSource != CostSourceUnpriced || agg.UnpricedReason != "aggregated_calls_on_tiered_model" {
		t.Fatalf("aggregated tiered = (%s, %q), want (unpriced, aggregated_calls_on_tiered_model)", agg.CostSource, agg.UnpricedReason)
	}

	// Same record with explicit per-call ContextInputTotal prices cleanly at base tier.
	withCtx := res.Price(UsageInput{
		Model:             "model-a",
		EventTS:           at,
		Calls:             5,
		Input:             int64Ptr(300_000),
		Output:            int64Ptr(10_000),
		ContextInputTotal: int64Ptr(60_000),
	})
	if withCtx.CostSource != CostSourceCatalog || withCtx.MatchedRow.ContextTierThresholdTokens != 0 {
		t.Fatalf("aggregated with explicit context = (%s, %+v), want catalog@0", withCtx.CostSource, withCtx.MatchedRow)
	}

	// Aggregated Calls > 1 on an untiered model (model-nocache) prices cleanly.
	untiered := res.Price(UsageInput{
		Model:   "model-nocache",
		EventTS: at,
		Calls:   5,
		Input:   int64Ptr(300_000),
		Output:  int64Ptr(10_000),
	})
	if untiered.CostSource != CostSourceCatalog {
		t.Fatalf("aggregated untiered = (%s, %q), want catalog", untiered.CostSource, untiered.UnpricedReason)
	}

	// Negative Calls -> unpriced.
	negCalls := res.Price(UsageInput{
		Model:   "model-a",
		EventTS: at,
		Calls:   -1,
		Input:   int64Ptr(100),
	})
	if negCalls.CostSource != CostSourceUnpriced || negCalls.UnpricedReason != "negative_calls" {
		t.Fatalf("negative calls = (%s, %q), want (unpriced, negative_calls)", negCalls.CostSource, negCalls.UnpricedReason)
	}

	// O1: Override with a context tier + aggregated multi-call without context -> unpriced.
	tieredOverrides := []PriceRow{
		{
			ModelKey:                   "model-nocache",
			Provider:                   "openai",
			ServiceTier:                ServiceTierDefault,
			ContextTierThresholdTokens: 0,
			EffectiveFrom:              "2026-01-01T00:00:00Z",
			InputPer1M:                 "1",
			OutputPer1M:                "2",
			PricingSource:              PricingSourceOverride,
			Priority:                   PriorityOverride,
		},
		{
			ModelKey:                   "model-nocache",
			Provider:                   "openai",
			ServiceTier:                ServiceTierDefault,
			ContextTierThresholdTokens: 200000,
			EffectiveFrom:              "2026-01-01T00:00:00Z",
			InputPer1M:                 "2",
			OutputPer1M:                "4",
			PricingSource:              PricingSourceOverride,
			Priority:                   PriorityOverride,
		},
	}
	resTieredOv, err := NewResolver(testCatalog(), WithOverrides(tieredOverrides))
	if err != nil {
		t.Fatalf("NewResolver tiered overrides: %v", err)
	}
	aggOv := resTieredOv.Price(UsageInput{
		Model:   "model-nocache",
		EventTS: at,
		Calls:   5,
		Input:   int64Ptr(300_000),
		Output:  int64Ptr(10_000),
	})
	if aggOv.CostSource != CostSourceUnpriced || aggOv.UnpricedReason != "aggregated_calls_on_tiered_model" {
		t.Fatalf("aggregated tiered override = (%s, %q), want (unpriced, aggregated_calls_on_tiered_model)", aggOv.CostSource, aggOv.UnpricedReason)
	}

	// O1: Reported USD cost on a tiered catalog model with aggregated calls keeps
	// the reported total but leaves the category breakdown nil.
	aggReported := res.Price(UsageInput{
		Model:                "model-a",
		EventTS:              at,
		Calls:                5,
		Input:                int64Ptr(300_000),
		Output:               int64Ptr(10_000),
		ReportedCostMicros:   int64Ptr(5_000_000),
		ReportedCostCurrency: "USD",
	})
	if aggReported.CostSource != CostSourceReported || ratStr(aggReported.TotalCostUSD) != "5" {
		t.Fatalf("aggregated reported = (%s, %v), want (reported, 5)", aggReported.CostSource, aggReported.TotalCostUSD)
	}
	if aggReported.InputCostUSD != nil || aggReported.OutputCostUSD != nil || aggReported.CacheReadCostUSD != nil || aggReported.CacheSavingsUSD != nil {
		t.Errorf("aggregated reported must leave category breakdown nil, got in=%v out=%v cr=%v sav=%v",
			aggReported.InputCostUSD, aggReported.OutputCostUSD, aggReported.CacheReadCostUSD, aggReported.CacheSavingsUSD)
	}
}

func TestResolver_NormalizationDrivenByCatalogData(t *testing.T) {
	at := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)

	// With DefaultNormalizationRules (no [1m] alias on model-nocache):
	resWithNorm, err := NewResolver(testCatalog())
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

	// With empty NormalizationRules: none of those fallback rules apply, proving
	// Resolver reads normalization solely from catalog.Normalization.
	catNoNorm := testCatalog()
	catNoNorm.Normalization = NormalizationRules{}
	resNoNorm, err := NewResolver(catNoNorm)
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
	res, err := NewResolver(testCatalog())
	if err != nil {
		t.Fatalf("NewResolver: %v", err)
	}
	at := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)

	overflow := res.Price(UsageInput{
		Model:   "model-nocache",
		EventTS: at,
		Input:   int64Ptr(math.MaxInt64),
		Output:  int64Ptr(1),
	})
	if overflow.CostSource != CostSourceUnpriced || overflow.UnpricedReason != "token_count_overflow" || overflow.TotalCostUSD != nil {
		t.Fatalf("overflow = (%s, %q, %v), want (unpriced, token_count_overflow, nil)",
			overflow.CostSource, overflow.UnpricedReason, overflow.TotalCostUSD)
	}
	if overflow.SummableTokens <= 0 {
		t.Fatalf("overflow SummableTokens = %d, want > 0 so it poisons AggregateGroup", overflow.SummableTokens)
	}

	priced := res.Price(UsageInput{
		Model:   "model-nocache",
		EventTS: at,
		Input:   int64Ptr(1_000_000),
	})
	group := AggregateGroup([]PricedUsage{priced, overflow})
	if group.TotalCostUSD != nil || group.UnpricedRows != 1 {
		t.Fatalf("group with overflow row = (total=%v, unpricedRows=%d), want (nil, 1)",
			group.TotalCostUSD, group.UnpricedRows)
	}
}

func TestResolver_Price_PartialOverrideFallsThroughToReported(t *testing.T) {
	// Override lacks cache_read rate; request has cache_read > 0 + reported USD.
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
	res, err := NewResolver(testCatalog(), WithOverrides([]PriceRow{partialOverride}))
	if err != nil {
		t.Fatalf("NewResolver: %v", err)
	}
	at := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)

	// With reported USD cost -> falls through to Tier 2 (reported), not discarded.
	withReported := res.Price(UsageInput{
		Model:                "model-a",
		EventTS:              at,
		Input:                int64Ptr(100_000),
		CacheRead:            int64Ptr(50_000),
		ReportedCostMicros:   int64Ptr(2_500_000),
		ReportedCostCurrency: "USD",
	})
	if withReported.CostSource != CostSourceReported || ratStr(withReported.TotalCostUSD) != "2.5" {
		t.Fatalf("partial override + reported = (%s, %v, %q), want (reported, 2.5)",
			withReported.CostSource, withReported.TotalCostUSD, withReported.UnpricedReason)
	}

	// Without reported USD cost -> remains unpriced (missing_cache_read_rate).
	noReported := res.Price(UsageInput{
		Model:     "model-a",
		EventTS:   at,
		Input:     int64Ptr(100_000),
		CacheRead: int64Ptr(50_000),
	})
	if noReported.CostSource != CostSourceUnpriced || noReported.UnpricedReason != "missing_cache_read_rate" {
		t.Fatalf("partial override without reported = (%s, %q), want (unpriced, missing_cache_read_rate)",
			noReported.CostSource, noReported.UnpricedReason)
	}
}

func TestResolver_Price_InconsistentCacheWrite1hExceedsTotal(t *testing.T) {
	res, err := NewResolver(testCatalog())
	if err != nil {
		t.Fatalf("NewResolver: %v", err)
	}
	at := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)

	got := res.Price(UsageInput{
		Model:        "model-a",
		EventTS:      at,
		Input:        int64Ptr(100),
		CacheWrite:   int64Ptr(50),
		CacheWrite1h: int64Ptr(200),
	})
	if got.CostSource != CostSourceUnpriced || got.UnpricedReason != "inconsistent_cache_write" || got.TotalCostUSD != nil {
		t.Fatalf("inconsistent cache_write = (%s, %q, %v), want (unpriced, inconsistent_cache_write, nil)",
			got.CostSource, got.UnpricedReason, got.TotalCostUSD)
	}
	// SummableTokens must match telemetrycontract: input(100) + cache_write(50) = 150 (1h is a subset).
	if got.SummableTokens != 150 || got.UnpricedTokens != 150 {
		t.Errorf("inconsistent cache_write tokens = (summable=%d, unpriced=%d), want (150, 150)",
			got.SummableTokens, got.UnpricedTokens)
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
	if _, err := NewResolver(testCatalog(), WithOverrides([]PriceRow{ov})); err == nil {
		t.Fatal("expected NewResolver to reject override targeting unpriceable model")
	}
}

func TestResolver_MutantKillers_CacheRead1hExclusiveEndAndNegativeTokens(t *testing.T) {
	closedEnd := "2026-06-01T00:00:00Z"
	cat := &Catalog{
		SchemaVersion: CatalogSchemaVersion,
		Source: CatalogSource{
			CommitSHA:   "0123456789abcdef0123456789abcdef01234567",
			RetrievedAt: "2026-12-02",
			License:     "MIT",
		},
		Prices: []PriceRow{
			{
				ModelKey:          "closed-nocache",
				Provider:          "openai",
				ServiceTier:       ServiceTierDefault,
				EffectiveFrom:     "2026-01-01T00:00:00Z",
				EffectiveTo:       &closedEnd,
				InputPer1M:        "2",
				OutputPer1M:       "8",
				CacheReadPer1M:    nil,
				CacheWrite5mPer1M: strPtr("2.5"),
				CacheWrite1hPer1M: nil,
				PricingSource:     PricingSourceLiteLLM,
				Priority:          PriorityCatalog,
			},
		},
	}

	res, err := NewResolver(cat)
	if err != nil {
		t.Fatalf("NewResolver: %v", err)
	}
	inRange := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)

	// 1. Missing cache_read rate when CacheRead > 0 -> unpriced.
	noRead := res.Price(UsageInput{
		Model:     "closed-nocache",
		EventTS:   inRange,
		Input:     int64Ptr(1000),
		CacheRead: int64Ptr(500),
	})
	if noRead.CostSource != CostSourceUnpriced || noRead.UnpricedReason != "missing_cache_read_rate" {
		t.Errorf("missing cache_read = (%s, %q), want (unpriced, missing_cache_read_rate)", noRead.CostSource, noRead.UnpricedReason)
	}

	// 2. Missing cache_write_1h rate when CacheWrite1h > 0 -> unpriced.
	no1h := res.Price(UsageInput{
		Model:        "closed-nocache",
		EventTS:      inRange,
		Input:        int64Ptr(1000),
		CacheWrite:   int64Ptr(500),
		CacheWrite1h: int64Ptr(200),
	})
	if no1h.CostSource != CostSourceUnpriced || no1h.UnpricedReason != "missing_cache_write_1h_rate" {
		t.Errorf("missing cache_write_1h = (%s, %q), want (unpriced, missing_cache_write_1h_rate)", no1h.CostSource, no1h.UnpricedReason)
	}

	// 3. Exclusive effective_to with NO successor row: lookup at exact effective_to -> not_found.
	atEnd := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	gotEnd := res.Lookup(LookupRequest{Model: "closed-nocache", At: atEnd})
	if gotEnd.Status != LookupStatusNotFound {
		t.Errorf("lookup at exact effective_to = %s, want not_found", gotEnd.Status)
	}

	// 4. Negative tokens -> unpriced (negative_tokens).
	negTok := res.Price(UsageInput{
		Model:   "closed-nocache",
		EventTS: inRange,
		Input:   int64Ptr(-100),
	})
	if negTok.CostSource != CostSourceUnpriced || negTok.UnpricedReason != "negative_tokens" {
		t.Errorf("negative tokens = (%s, %q), want (unpriced, negative_tokens)", negTok.CostSource, negTok.UnpricedReason)
	}
}
