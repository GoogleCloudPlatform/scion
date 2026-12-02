package pricing

import (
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
