package pricing

import (
	"math"
	"math/big"
	"strings"
	"time"
)

// CostSource identifies which tier of the pricing precedence produced a cost.
type CostSource string

const (
	// CostSourceOverride indicates an operator override row (priority >= 100)
	// priced the event (highest precedence, above provider-reported cost).
	CostSourceOverride CostSource = "override"
	// CostSourceReported indicates provider-reported USD cost was used.
	CostSourceReported CostSource = "reported"
	// CostSourceCatalog indicates the checked-in LiteLLM-derived catalog priced
	// the event.
	CostSourceCatalog CostSource = "catalog"
	// CostSourceUnpriced indicates the event could not be honestly priced
	// (TotalCostUSD is nil).
	CostSourceUnpriced CostSource = "unpriced"
)

// UsageInput is a single LLM usage observation to price against a Resolver.
// Token semantics match pkg/telemetrycontract: CacheWrite is total cache write
// tokens (5m + 1h), and CacheWrite1h is the 1-hour TTL subset of CacheWrite.
//
// Per-call precondition: context-tier pricing (e.g. >200k tokens) is defined
// per LLM API call. Calls <= 1 (including omitted 0) is treated as a single
// call, where ContextInputTotal defaults to input + cache_read + cache_write
// when omitted. When Calls > 1 (an aggregated multi-call record) and
// ContextInputTotal is nil, summed tokens cannot distinguish per-call context
// size, so pricing a context-tiered model via the catalog returns unpriced
// (UnpricedReason: "aggregated_calls_on_tiered_model"). Untiered models and
// records with an explicit per-call ContextInputTotal still price normally.
type UsageInput struct {
	Model                string
	ServiceTier          string
	EventTS              time.Time
	Calls                int64
	Input                *int64
	Output               *int64
	CacheRead            *int64
	CacheWrite           *int64
	CacheWrite1h         *int64
	ContextInputTotal    *int64
	ReportedCostMicros   *int64
	ReportedCostCurrency string
}

// PricedUsage is the reference oracle output for a single UsageInput.
// All USD values are exact *big.Rat rationals (nil when unpriced or unavailable).
type PricedUsage struct {
	CostSource          CostSource
	CanonicalModel      string
	MatchedRow          *PriceRow
	SummableTokens      int64
	UnpricedTokens      int64
	UnpricedReason      string
	Malformed           bool
	TotalCostUSD        *big.Rat
	InputCostUSD        *big.Rat
	OutputCostUSD       *big.Rat
	CacheReadCostUSD    *big.Rat
	CacheWrite5mCostUSD *big.Rat
	CacheWrite1hCostUSD *big.Rat
	CacheSavingsUSD     *big.Rat
}

// GroupCost is the all-or-nothing aggregate cost over a group of PricedUsage rows
// (design §5.6 item 4): TotalCostUSD is nil whenever any token-bearing or
// malformed row in the group is unpriced, while PricedSubtotalUSD,
// UnpricedTokens, and CacheSavingsUSD are always populated.
type GroupCost struct {
	TotalCostUSD      *big.Rat
	PricedSubtotalUSD *big.Rat
	UnpricedTokens    int64
	UnpricedRows      int64
	PricedRows        int64
	CacheSavingsUSD   *big.Rat
}

type tokenBreakdown struct {
	input                  int64
	output                 int64
	cacheRead              int64
	cacheWrite5m           int64
	cacheWrite1h           int64
	summable               int64
	contextTotal           *int64
	negativeTokens         bool
	overflow               bool
	inconsistentCacheWrite bool
}

// Price computes the exact cost of a single usage observation implementing the
// precedence:
//
//	Operator Override (priority >= 100) > Provider-Reported USD > Catalog Price > Unpriced (nil)
func (r *Resolver) Price(u UsageInput) PricedUsage {
	if u.Calls < 0 {
		nonNeg := sumNonNegativeTokens(u)
		return PricedUsage{
			CostSource:     CostSourceUnpriced,
			SummableTokens: nonNeg,
			UnpricedTokens: nonNeg,
			UnpricedReason: "negative_calls",
			Malformed:      true,
		}
	}
	tb := extractTokens(u)
	if tb.negativeTokens {
		nonNeg := sumNonNegativeTokens(u)
		return PricedUsage{
			CostSource:     CostSourceUnpriced,
			SummableTokens: nonNeg,
			UnpricedTokens: nonNeg,
			UnpricedReason: "negative_tokens",
			Malformed:      true,
		}
	}
	if tb.overflow {
		return PricedUsage{
			CostSource:     CostSourceUnpriced,
			SummableTokens: math.MaxInt64,
			UnpricedTokens: math.MaxInt64,
			UnpricedReason: "token_count_overflow",
			Malformed:      true,
		}
	}
	if tb.inconsistentCacheWrite {
		return PricedUsage{
			CostSource:     CostSourceUnpriced,
			SummableTokens: tb.summable,
			UnpricedTokens: tb.summable,
			UnpricedReason: "inconsistent_cache_write",
			Malformed:      true,
		}
	}

	aggregatedWithoutContext := u.Calls > 1 && u.ContextInputTotal == nil
	lookupCtx := tb.contextTotal
	if aggregatedWithoutContext {
		// Do not pass summed multi-call tokens as a single-call context size.
		lookupCtx = nil
	}

	req := LookupRequest{
		Model:             u.Model,
		ServiceTier:       u.ServiceTier,
		ContextInputTotal: lookupCtx,
		At:                u.EventTS,
	}

	hasReportedUSD := u.ReportedCostMicros != nil && *u.ReportedCostMicros >= 0 && isUSDCurrency(u.ReportedCostCurrency)

	// Tier 1: Operator Override (priority >= PriorityOverride).
	ovRes, ovRow := r.lookupOverride(req)
	if ovRes.Status == LookupStatusMatched && ovRow != nil {
		if aggregatedWithoutContext && r.hasActiveOverrideContextTiers(ovRes.CanonicalModel, u.EventTS) {
			if !hasReportedUSD {
				return PricedUsage{
					CostSource:     CostSourceUnpriced,
					CanonicalModel: ovRes.CanonicalModel,
					SummableTokens: tb.summable,
					UnpricedTokens: tb.summable,
					UnpricedReason: "aggregated_calls_on_tiered_model",
				}
			}
		} else {
			ovPriced := priceFromRow(ovRow, ovRes.CanonicalModel, tb, CostSourceOverride)
			if ovPriced.CostSource == CostSourceOverride || !hasReportedUSD {
				return ovPriced
			}
			// Partial override could not price the row (missing_*_rate): fall
			// through to Tier 2 (provider-reported USD) when available.
		}
	}

	// Tier 2: Provider-Reported USD cost (proportionally scaling category costs
	// when a catalog row produces a positive breakdown).
	if hasReportedUSD {
		reportedUSD := new(big.Rat).SetFrac64(*u.ReportedCostMicros, 1_000_000)
		catRes, catRow := r.lookupSnapshot(req)

		out := PricedUsage{
			CostSource:     CostSourceReported,
			CanonicalModel: catRes.CanonicalModel,
			SummableTokens: tb.summable,
			TotalCostUSD:   reportedUSD,
		}
		canScale := catRes.Status == LookupStatusMatched && catRow != nil &&
			(!aggregatedWithoutContext || !r.hasSnapshotContextTiers(catRes.SnapshotDate, catRes.CanonicalModel))
		if canScale {
			rowCopy := clonePriceRow(catRow.row)
			out.MatchedRow = &rowCopy
			catPriced := priceFromRow(catRow, catRes.CanonicalModel, tb, CostSourceCatalog)
			if catPriced.CostSource == CostSourceCatalog && catPriced.TotalCostUSD != nil && catPriced.TotalCostUSD.Sign() > 0 {
				scale := new(big.Rat).Quo(reportedUSD, catPriced.TotalCostUSD)
				out.InputCostUSD = mulRat(catPriced.InputCostUSD, scale)
				out.OutputCostUSD = mulRat(catPriced.OutputCostUSD, scale)
				out.CacheReadCostUSD = mulRat(catPriced.CacheReadCostUSD, scale)
				out.CacheWrite5mCostUSD = mulRat(catPriced.CacheWrite5mCostUSD, scale)
				out.CacheWrite1hCostUSD = mulRat(catPriced.CacheWrite1hCostUSD, scale)
				if catPriced.CacheSavingsUSD != nil {
					out.CacheSavingsUSD = mulRat(catPriced.CacheSavingsUSD, scale)
				}
			}
		}
		return out
	}

	// Tier 3: Catalog Price (derived from immutable snapshots).
	catRes, catRow := r.lookupSnapshot(req)
	if catRes.Status == LookupStatusMatched && catRow != nil {
		if aggregatedWithoutContext && r.hasSnapshotContextTiers(catRes.SnapshotDate, catRes.CanonicalModel) {
			return PricedUsage{
				CostSource:     CostSourceUnpriced,
				CanonicalModel: catRes.CanonicalModel,
				SummableTokens: tb.summable,
				UnpricedTokens: tb.summable,
				UnpricedReason: "aggregated_calls_on_tiered_model",
			}
		}
		return priceFromRow(catRow, catRes.CanonicalModel, tb, CostSourceCatalog)
	}

	// Tier 4: Unpriced.
	reason := "model_not_found"
	if catRes.Status == LookupStatusUnpriceable {
		reason = "unpriceable_model"
	} else if catRes.CanonicalModel != "" {
		reason = "no_matching_tier"
	}
	return PricedUsage{
		CostSource:     CostSourceUnpriced,
		CanonicalModel: catRes.CanonicalModel,
		SummableTokens: tb.summable,
		UnpricedTokens: tb.summable,
		UnpricedReason: reason,
	}
}

// AggregateGroup computes all-or-nothing group cost honesty over items:
//   - TotalCostUSD is nil if any token-bearing (SummableTokens > 0) or malformed
//     row is unpriced; otherwise TotalCostUSD equals PricedSubtotalUSD.
//   - Valid zero-token unpriced rows do not poison TotalCostUSD.
//   - PricedSubtotalUSD, UnpricedTokens, and CacheSavingsUSD are always computed.
func AggregateGroup(items []PricedUsage) GroupCost {
	subtotal := new(big.Rat)
	cacheSavings := new(big.Rat)
	var unpricedTokens int64
	var unpricedRows int64
	var pricedRows int64

	for _, item := range items {
		if item.CostSource != CostSourceUnpriced && item.TotalCostUSD != nil {
			subtotal.Add(subtotal, item.TotalCostUSD)
			pricedRows++
			if item.CacheSavingsUSD != nil {
				cacheSavings.Add(cacheSavings, item.CacheSavingsUSD)
			}
			continue
		}
		if item.SummableTokens > 0 || item.Malformed {
			unpricedRows++
			if item.SummableTokens > 0 {
				if sum, ok := addInt64Checked(unpricedTokens, item.SummableTokens); ok {
					unpricedTokens = sum
				} else {
					unpricedTokens = math.MaxInt64
				}
			}
		}
	}

	var total *big.Rat
	if unpricedRows == 0 {
		total = new(big.Rat).Set(subtotal)
	}

	return GroupCost{
		TotalCostUSD:      total,
		PricedSubtotalUSD: subtotal,
		UnpricedTokens:    unpricedTokens,
		UnpricedRows:      unpricedRows,
		PricedRows:        pricedRows,
		CacheSavingsUSD:   cacheSavings,
	}
}

func priceFromRow(cr *compiledRow, canonical string, tb tokenBreakdown, source CostSource) PricedUsage {
	rowCopy := clonePriceRow(cr.row)

	// Enforce zero silent cache fallback: non-zero cache tokens require an
	// explicit non-nil rate on the matched price row.
	if tb.cacheRead > 0 && cr.cacheReadPer1M == nil {
		return PricedUsage{
			CostSource:     CostSourceUnpriced,
			CanonicalModel: canonical,
			MatchedRow:     &rowCopy,
			SummableTokens: tb.summable,
			UnpricedTokens: tb.summable,
			UnpricedReason: "missing_cache_read_rate",
		}
	}
	if tb.cacheWrite5m > 0 && cr.cacheWrite5m1M == nil {
		return PricedUsage{
			CostSource:     CostSourceUnpriced,
			CanonicalModel: canonical,
			MatchedRow:     &rowCopy,
			SummableTokens: tb.summable,
			UnpricedTokens: tb.summable,
			UnpricedReason: "missing_cache_write_5m_rate",
		}
	}
	if tb.cacheWrite1h > 0 && cr.cacheWrite1h1M == nil {
		return PricedUsage{
			CostSource:     CostSourceUnpriced,
			CanonicalModel: canonical,
			MatchedRow:     &rowCopy,
			SummableTokens: tb.summable,
			UnpricedTokens: tb.summable,
			UnpricedReason: "missing_cache_write_1h_rate",
		}
	}

	inCost := tokenCost(tb.input, cr.inputPer1M, cr.speedMultiplier)
	outCost := tokenCost(tb.output, cr.outputPer1M, cr.speedMultiplier)
	cacheReadCost := tokenCost(tb.cacheRead, cr.cacheReadPer1M, cr.speedMultiplier)
	cacheWrite5mCost := tokenCost(tb.cacheWrite5m, cr.cacheWrite5m1M, cr.speedMultiplier)
	cacheWrite1hCost := tokenCost(tb.cacheWrite1h, cr.cacheWrite1h1M, cr.speedMultiplier)

	total := new(big.Rat)
	total.Add(total, inCost)
	total.Add(total, outCost)
	total.Add(total, cacheReadCost)
	total.Add(total, cacheWrite5mCost)
	total.Add(total, cacheWrite1hCost)

	cacheSavings := new(big.Rat)
	if tb.cacheRead > 0 && cr.cacheReadPer1M != nil {
		diff := new(big.Rat).Sub(cr.inputPer1M, cr.cacheReadPer1M)
		if diff.Sign() > 0 {
			cacheSavings = tokenCost(tb.cacheRead, diff, cr.speedMultiplier)
		}
	}

	return PricedUsage{
		CostSource:          source,
		CanonicalModel:      canonical,
		MatchedRow:          &rowCopy,
		SummableTokens:      tb.summable,
		TotalCostUSD:        total,
		InputCostUSD:        inCost,
		OutputCostUSD:       outCost,
		CacheReadCostUSD:    cacheReadCost,
		CacheWrite5mCostUSD: cacheWrite5mCost,
		CacheWrite1hCostUSD: cacheWrite1hCost,
		CacheSavingsUSD:     cacheSavings,
	}
}

func extractTokens(u UsageInput) tokenBreakdown {
	var tb tokenBreakdown
	for _, p := range []*int64{u.Input, u.Output, u.CacheRead, u.CacheWrite, u.CacheWrite1h, u.ContextInputTotal} {
		if p != nil && *p < 0 {
			tb.negativeTokens = true
			return tb
		}
	}
	if u.Input != nil {
		tb.input = *u.Input
	}
	if u.Output != nil {
		tb.output = *u.Output
	}
	if u.CacheRead != nil {
		tb.cacheRead = *u.CacheRead
	}
	var cacheWriteTotal int64
	if u.CacheWrite != nil {
		cacheWriteTotal = *u.CacheWrite
	}
	if u.CacheWrite1h != nil {
		tb.cacheWrite1h = *u.CacheWrite1h
	}

	// SummableTokens matches pkg/telemetrycontract: input + output + cache_read +
	// cache_write (cache_write_1h is a subset of cache_write and never added).
	sum, ok := addInt64Checked(tb.input, tb.output)
	if ok {
		sum, ok = addInt64Checked(sum, tb.cacheRead)
	}
	if ok {
		sum, ok = addInt64Checked(sum, cacheWriteTotal)
	}
	if !ok {
		tb.overflow = true
		return tb
	}
	tb.summable = sum

	if u.CacheWrite != nil && u.CacheWrite1h != nil && *u.CacheWrite1h > *u.CacheWrite {
		tb.inconsistentCacheWrite = true
		return tb
	}
	if cacheWriteTotal >= tb.cacheWrite1h {
		tb.cacheWrite5m = cacheWriteTotal - tb.cacheWrite1h
	} else {
		tb.cacheWrite5m = 0
	}

	if u.ContextInputTotal != nil {
		v := *u.ContextInputTotal
		tb.contextTotal = &v
	} else if u.Input != nil || u.CacheRead != nil || u.CacheWrite != nil || u.CacheWrite1h != nil {
		ctxSum, ok := addInt64Checked(tb.input, tb.cacheRead)
		if ok {
			ctxSum, ok = addInt64Checked(ctxSum, cacheWriteTotal)
		}
		if !ok {
			tb.overflow = true
			return tb
		}
		tb.contextTotal = &ctxSum
	}

	return tb
}

func sumNonNegativeTokens(u UsageInput) int64 {
	var total int64
	for _, p := range []*int64{u.Input, u.Output, u.CacheRead, u.CacheWrite} {
		if p != nil && *p > 0 {
			if sum, ok := addInt64Checked(total, *p); ok {
				total = sum
			} else {
				return math.MaxInt64
			}
		}
	}
	return total
}

func addInt64Checked(a, b int64) (int64, bool) {
	if b > 0 && a > math.MaxInt64-b {
		return 0, false
	}
	return a + b, true
}

func tokenCost(tokens int64, ratePer1M *big.Rat, speedMultiplier *big.Rat) *big.Rat {
	if tokens == 0 || ratePer1M == nil {
		return new(big.Rat)
	}
	// cost = tokens * ratePer1M / 1_000_000
	tokFrac := new(big.Rat).SetFrac64(tokens, 1_000_000)
	cost := new(big.Rat).Mul(tokFrac, ratePer1M)
	if speedMultiplier != nil {
		cost.Mul(cost, speedMultiplier)
	}
	return cost
}

func mulRat(a, b *big.Rat) *big.Rat {
	if a == nil || b == nil {
		return nil
	}
	return new(big.Rat).Mul(a, b)
}

func isUSDCurrency(currency string) bool {
	c := strings.TrimSpace(currency)
	return c == "" || strings.EqualFold(c, "USD")
}
