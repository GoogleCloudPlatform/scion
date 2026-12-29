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

package usagequota

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const (
	// MaxJSSafeInteger is Number.MAX_SAFE_INTEGER (2^53 - 1). Weighted quota
	// cap values written through existing integer APIs must fit this range.
	MaxJSSafeInteger int64 = 9007199254740991

	// MinQuotaUsageRetentionDays is the minimum retention floor for
	// quota_usage_daily rows (design: max(ledger_retention, 35 days)).
	MinQuotaUsageRetentionDays = 35
)

// Enabled reports whether operational weighted quotas are active: requires
// tokenomics.usage_ledger, tokenomics.token_budgets, and
// tokenomics.operational_quotas.
func Enabled(expEnabled func(string) bool) bool {
	if expEnabled == nil {
		return false
	}
	return expEnabled(experiments.TokenomicsUsageLedger) &&
		expEnabled(experiments.TokenomicsTokenBudgets) &&
		expEnabled(experiments.TokenomicsOperationalQuotas)
}

// FormatQuotaMillisDecimal formats an integer count of thousandths of a quota
// unit as a fixed 3-decimal string (e.g. 1000 -> "1.000", 50 -> "0.050").
func FormatQuotaMillisDecimal(millis int64) string {
	neg := millis < 0
	var abs uint64
	if neg {
		if millis == math.MinInt64 {
			abs = uint64(math.MaxInt64) + 1
		} else {
			abs = uint64(-millis)
		}
	} else {
		abs = uint64(millis)
	}
	whole := abs / 1000
	frac := abs % 1000
	if neg {
		return fmt.Sprintf("-%d.%03d", whole, frac)
	}
	return fmt.Sprintf("%d.%03d", whole, frac)
}

// FormatQuotaUnitsHuman formats an integer count of thousandths of a quota
// unit for human-readable notifications and refusal messages, trimming trailing
// fractional zeros (e.g. 340000 -> "340", 340500 -> "340.5", 50 -> "0.05").
func FormatQuotaUnitsHuman(millis int64) string {
	s := FormatQuotaMillisDecimal(millis)
	if idx := strings.IndexByte(s, '.'); idx >= 0 {
		trimmed := strings.TrimRight(s[idx+1:], "0")
		if trimmed == "" {
			return s[:idx]
		}
		return s[:idx+1] + trimmed
	}
	return s
}

// ParseQuotaWeightDecimal strictly parses a positive decimal string with at
// most 3 fractional digits in [0.001, 1000.000] into integer thousandths
// [store.MinQuotaWeightMillis, store.MaxQuotaWeightMillis].
// Rejects whitespace, signs, exponents, empty strings, missing leading/trailing
// digits around '.', extra precision (>3 fractional digits), zero, negatives,
// and out-of-range values.
func ParseQuotaWeightDecimal(s string) (int64, error) {
	if s == "" {
		return 0, fmt.Errorf("weight must be a non-empty decimal string")
	}
	dotIdx := -1
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '.' {
			if dotIdx >= 0 {
				return 0, fmt.Errorf("weight %q contains multiple decimal points", s)
			}
			dotIdx = i
			continue
		}
		if c < '0' || c > '9' {
			return 0, fmt.Errorf("weight %q must contain only digits and an optional decimal point", s)
		}
	}

	var wholeStr, fracStr string
	if dotIdx < 0 {
		wholeStr = s
	} else {
		wholeStr = s[:dotIdx]
		fracStr = s[dotIdx+1:]
		if wholeStr == "" || fracStr == "" {
			return 0, fmt.Errorf("weight %q must have digits on both sides of the decimal point", s)
		}
		if len(fracStr) > 3 {
			return 0, fmt.Errorf("weight %q has more than 3 fractional digits", s)
		}
	}

	whole, err := strconv.ParseInt(wholeStr, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("weight %q is out of range", s)
	}
	var frac int64
	if fracStr != "" {
		for len(fracStr) < 3 {
			fracStr += "0"
		}
		frac, err = strconv.ParseInt(fracStr, 10, 64)
		if err != nil {
			return 0, fmt.Errorf("weight %q has invalid fractional part", s)
		}
	}
	if whole > math.MaxInt64/1000 {
		return 0, fmt.Errorf("weight %q is out of range", s)
	}
	millis := whole*1000 + frac
	if millis < store.MinQuotaWeightMillis || millis > store.MaxQuotaWeightMillis {
		return 0, fmt.Errorf("weight %q must be between %s and %s",
			s,
			FormatQuotaMillisDecimal(store.MinQuotaWeightMillis),
			FormatQuotaMillisDecimal(store.MaxQuotaWeightMillis),
		)
	}
	return millis, nil
}

// ValidateQuotaCapSafeInt validates that a quota_millis cap fits in [0, MaxJSSafeInteger].
func ValidateQuotaCapSafeInt(value int64) error {
	if value < 0 {
		return fmt.Errorf("quota cap must be non-negative")
	}
	if value > MaxJSSafeInteger {
		return fmt.Errorf("quota cap %d exceeds maximum safe integer %d", value, MaxJSSafeInteger)
	}
	return nil
}

// FormatWeightRevisionETag returns the strong quoted revision ETag for rev
// (e.g. "\"1\"", never weak "W/...").
func FormatWeightRevisionETag(revision int64) string {
	return fmt.Sprintf("\"%d\"", revision)
}

// ParseWeightRevisionIfMatch parses a strong quoted integer revision ETag from
// an If-Match header. Rejects weak ETags (W/...), wildcards (*), and malformed
// values.
func ParseWeightRevisionIfMatch(raw string) (int64, error) {
	v := strings.TrimSpace(raw)
	if v == "" {
		return 0, fmt.Errorf("If-Match header is empty")
	}
	if strings.HasPrefix(v, "W/") || strings.HasPrefix(v, "w/") {
		return 0, fmt.Errorf("weak ETags are not allowed in If-Match")
	}
	if v == "*" {
		return 0, fmt.Errorf("If-Match must specify a concrete revision ETag")
	}
	if len(v) < 2 || v[0] != '"' || v[len(v)-1] != '"' {
		return 0, fmt.Errorf("invalid If-Match ETag format (expected quoted revision integer)")
	}
	inner := v[1 : len(v)-1]
	rev, err := strconv.ParseInt(inner, 10, 64)
	if err != nil || rev < 1 {
		return 0, fmt.Errorf("invalid If-Match revision number")
	}
	return rev, nil
}

// QuotaUsageRetentionCutoff computes the UTC day cutoff for sweeping closed
// quota_usage_daily rows: max(ledgerRetentionDays, 35 days), clamped to never
// exceed the earlier of the open UTC week start (Monday 00:00 UTC) and open
// UTC month start so an active week crossing a month boundary is never deleted.
func QuotaUsageRetentionCutoff(now time.Time, ledgerRetentionDays int) time.Time {
	days := ledgerRetentionDays
	if days < MinQuotaUsageRetentionDays {
		days = MinQuotaUsageRetentionDays
	}
	dayStart, _ := store.UTCDayWindow(now)
	cutoff := dayStart.AddDate(0, 0, -days)

	weekStart, _ := store.UTCWeekWindow(now)
	monthStart, _ := store.UTCMonthWindow(now)
	openFloor := weekStart
	if monthStart.Before(openFloor) {
		openFloor = monthStart
	}
	if cutoff.After(openFloor) {
		return openFloor
	}
	return cutoff
}

// WeightedCoverage computes the weighted quota coverage status for a window sum:
//   - "partial" when any unmetered calls exist, or when any non-anomalous event
//     is missing one or more of the four token buckets.
//   - "complete" otherwise (pricing-off never degrades weighted coverage).
func WeightedCoverage(sum *store.QuotaUsageWindowSum) string {
	if sum == nil {
		return "complete"
	}
	if sum.UnmeteredCalls > 0 {
		return "partial"
	}
	nonAnomalous := sum.EventCount - sum.ExcludedAnomalies
	if nonAnomalous > 0 {
		if sum.InputKnownEvents < nonAnomalous ||
			sum.OutputKnownEvents < nonAnomalous ||
			sum.CacheReadKnownEvents < nonAnomalous ||
			sum.CacheWriteKnownEvents < nonAnomalous {
			return "partial"
		}
	}
	return "complete"
}

// QuotaWeightRates holds the 4 formatted decimal weight strings for one revision.
type QuotaWeightRates struct {
	Input      string `json:"input"`
	Output     string `json:"output"`
	CacheRead  string `json:"cache_read"`
	CacheWrite string `json:"cache_write"`
}

// QuotaRawCounts holds the 4 raw token bucket totals for one revision.
// Unknown buckets (zero known events for that bucket) serialize as JSON null,
// distinguishing missing measurements from known zero counts.
type QuotaRawCounts struct {
	Input      *int64 `json:"input"`
	Output     *int64 `json:"output"`
	CacheRead  *int64 `json:"cache_read"`
	CacheWrite *int64 `json:"cache_write"`
}

// QuotaWeightedMillis holds the 4 weighted contributions (in thousandths of a
// quota unit) for one revision.
type QuotaWeightedMillis struct {
	Input      int64 `json:"input"`
	Output     int64 `json:"output"`
	CacheRead  int64 `json:"cache_read"`
	CacheWrite int64 `json:"cache_write"`
}

// QuotaWeightedMillisExact holds exact decimal-string int64 companions for the
// 4 weighted contributions (in thousandths of a quota unit) so JavaScript
// clients never lose precision above Number.MAX_SAFE_INTEGER.
type QuotaWeightedMillisExact struct {
	Input      string `json:"input"`
	Output     string `json:"output"`
	CacheRead  string `json:"cache_read"`
	CacheWrite string `json:"cache_write"`
}

// QuotaContribution is one revision's breakdown row inside
// UsageBudgetEntry.Contributions and GroupBudgetItem.Contributions.
type QuotaContribution struct {
	Revision            int64                     `json:"revision"`
	EffectiveFrom       time.Time                 `json:"effective_from"`
	Weights             QuotaWeightRates          `json:"weights"`
	Raw                 QuotaRawCounts            `json:"raw"`
	WeightedMillis      QuotaWeightedMillis       `json:"weighted_millis"`
	WeightedMillisExact *QuotaWeightedMillisExact `json:"weighted_millis_exact,omitempty"`
	SubtotalMillis      int64                     `json:"subtotal_millis"`
	SubtotalExact       string                    `json:"subtotal_exact,omitempty"`
	EventCount          int64                     `json:"event_count"`
	ExcludedAnomalies   int64                     `json:"excluded_anomalies,omitempty"`
	UnmeteredCalls      int64                     `json:"unmetered_calls,omitempty"`
	Saturated           bool                      `json:"saturated,omitempty"`
}

// RuleCanBlock reports whether a budget rule is currently capable of blocking
// launches: it has a finite positive cap, a blocking token_action, and no
// active override at asOf. This is intentionally independent of pool
// collection completeness so clients can distinguish "Collecting usage" from
// whether the rule can currently block launches.
func RuleCanBlock(capVal *int64, tokenAction string, overrideUntil *time.Time, asOf time.Time) bool {
	if capVal == nil || *capVal <= 0 {
		return false
	}
	if overrideUntil != nil && overrideUntil.After(asOf) {
		return false
	}
	return store.IsBlockingTokenAction(tokenAction)
}

// ActionStrengthRank orders budget breach actions from weakest (0) to strongest (3)
// for selecting the strongest currently authorized intervention across
// independent exhausted rules: stop_and_pause > suspend_and_pause > pause_new > notify_only.
func ActionStrengthRank(action string) int {
	switch action {
	case store.TokenActionStopAndPause:
		return 3
	case store.TokenActionSuspendAndPause:
		return 2
	case store.TokenActionPauseNew:
		return 1
	default:
		return 0
	}
}

// IsRunningWorkAction reports whether action targets already-running agents
// (suspend_and_pause or stop_and_pause).
func IsRunningWorkAction(action string) bool {
	return action == store.TokenActionSuspendAndPause || action == store.TokenActionStopAndPause
}

// EvaluatePoolObservation derives API observation fields for a weighted group
// pool in the window starting at windowStartUTC.
// collectionComplete is true once an active (non-ended) observation episode
// began on or before windowStartUTC (covering the entire current window).
func EvaluatePoolObservation(obs *store.QuotaPoolObservation, windowStartUTC time.Time) (startedAt *time.Time, collectionComplete bool, hadGap bool) {
	if obs == nil {
		return nil, false, false
	}
	st := obs.StartedAt.UTC()
	startedAt = &st
	hadGap = obs.HadGap
	collectionComplete = obs.EndedAt == nil && !obs.StartedAt.After(windowStartUTC)
	return startedAt, collectionComplete, hadGap
}

// BuildContributions projects store.QuotaUsageWindowSum revision subtotals into
// the JSON API contributions slice.
func BuildContributions(sum *store.QuotaUsageWindowSum) []QuotaContribution {
	if sum == nil || len(sum.Revisions) == 0 {
		return nil
	}
	out := make([]QuotaContribution, 0, len(sum.Revisions))
	for _, r := range sum.Revisions {
		var rawIn, rawOut, rawCR, rawCW *int64
		if r.InputKnownEvents > 0 {
			v := r.InputTokens
			rawIn = &v
		}
		if r.OutputKnownEvents > 0 {
			v := r.OutputTokens
			rawOut = &v
		}
		if r.CacheReadKnownEvents > 0 {
			v := r.CacheReadTokens
			rawCR = &v
		}
		if r.CacheWriteKnownEvents > 0 {
			v := r.CacheWriteTokens
			rawCW = &v
		}
		out = append(out, QuotaContribution{
			Revision:      r.WeightRevision,
			EffectiveFrom: r.EffectiveFrom.UTC(),
			Weights: QuotaWeightRates{
				Input:      FormatQuotaMillisDecimal(r.InputWeightMillis),
				Output:     FormatQuotaMillisDecimal(r.OutputWeightMillis),
				CacheRead:  FormatQuotaMillisDecimal(r.CacheReadWeightMillis),
				CacheWrite: FormatQuotaMillisDecimal(r.CacheWriteWeightMillis),
			},
			Raw: QuotaRawCounts{
				Input:      rawIn,
				Output:     rawOut,
				CacheRead:  rawCR,
				CacheWrite: rawCW,
			},
			WeightedMillis: QuotaWeightedMillis{
				Input:      r.InputWeightedMillis,
				Output:     r.OutputWeightedMillis,
				CacheRead:  r.CacheReadWeightedMillis,
				CacheWrite: r.CacheWriteWeightedMillis,
			},
			WeightedMillisExact: &QuotaWeightedMillisExact{
				Input:      strconv.FormatInt(r.InputWeightedMillis, 10),
				Output:     strconv.FormatInt(r.OutputWeightedMillis, 10),
				CacheRead:  strconv.FormatInt(r.CacheReadWeightedMillis, 10),
				CacheWrite: strconv.FormatInt(r.CacheWriteWeightedMillis, 10),
			},
			SubtotalMillis:    r.SubtotalMillis,
			SubtotalExact:     strconv.FormatInt(r.SubtotalMillis, 10),
			EventCount:        r.EventCount,
			ExcludedAnomalies: r.ExcludedAnomalies,
			UnmeteredCalls:    r.UnmeteredCalls,
			Saturated:         r.Saturated,
		})
	}
	return out
}
