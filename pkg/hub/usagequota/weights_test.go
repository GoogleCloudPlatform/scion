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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func TestEnabled(t *testing.T) {
	all := map[string]bool{
		experiments.TokenomicsUsageLedger:       true,
		experiments.TokenomicsTokenBudgets:      true,
		experiments.TokenomicsOperationalQuotas: true,
	}
	assert.True(t, Enabled(func(k string) bool { return all[k] }))
	assert.False(t, Enabled(nil))

	for _, missing := range []string{
		experiments.TokenomicsUsageLedger,
		experiments.TokenomicsTokenBudgets,
		experiments.TokenomicsOperationalQuotas,
	} {
		t.Run("missing_"+missing, func(t *testing.T) {
			assert.False(t, Enabled(func(k string) bool {
				return all[k] && k != missing
			}))
		})
	}
}

func TestFormatQuotaMillisDecimalAndHuman(t *testing.T) {
	assert.Equal(t, "1.000", FormatQuotaMillisDecimal(1000))
	assert.Equal(t, "5.000", FormatQuotaMillisDecimal(5000))
	assert.Equal(t, "0.050", FormatQuotaMillisDecimal(50))
	assert.Equal(t, "1.250", FormatQuotaMillisDecimal(1250))
	assert.Equal(t, "0.001", FormatQuotaMillisDecimal(1))
	assert.Equal(t, "1000.000", FormatQuotaMillisDecimal(1_000_000))
	assert.Equal(t, "0.000", FormatQuotaMillisDecimal(0))

	assert.Equal(t, "340", FormatQuotaUnitsHuman(340_000))
	assert.Equal(t, "340.5", FormatQuotaUnitsHuman(340_500))
	assert.Equal(t, "0.05", FormatQuotaUnitsHuman(50))
	assert.Equal(t, "0.001", FormatQuotaUnitsHuman(1))
	assert.Equal(t, "0", FormatQuotaUnitsHuman(0))
}

func TestParseQuotaWeightDecimal(t *testing.T) {
	valid := []struct {
		in   string
		want int64
	}{
		{"0.001", 1},
		{"0.05", 50},
		{"0.050", 50},
		{"1", 1000},
		{"1.0", 1000},
		{"1.000", 1000},
		{"1.25", 1250},
		{"1.250", 1250},
		{"5.000", 5000},
		{"1000", 1_000_000},
		{"1000.000", 1_000_000},
	}
	for _, tc := range valid {
		got, err := ParseQuotaWeightDecimal(tc.in)
		require.NoError(t, err, "in=%q", tc.in)
		assert.Equal(t, tc.want, got, "in=%q", tc.in)
	}

	invalid := []string{
		"",
		"0",
		"0.000",
		"-1.000",
		"+1.000",
		" 1.000",
		"1.000 ",
		"1e2",
		"1E2",
		"0.0001",
		"1.2345",
		"1000.001",
		"1001",
		".5",
		"1.",
		"1..0",
		"1,000",
		"abc",
	}
	for _, bad := range invalid {
		_, err := ParseQuotaWeightDecimal(bad)
		assert.Error(t, err, "expected error for %q", bad)
	}
}

func TestValidateQuotaCapSafeInt(t *testing.T) {
	assert.NoError(t, ValidateQuotaCapSafeInt(0))
	assert.NoError(t, ValidateQuotaCapSafeInt(MaxJSSafeInteger))
	assert.Error(t, ValidateQuotaCapSafeInt(-1))
	assert.Error(t, ValidateQuotaCapSafeInt(MaxJSSafeInteger+1))
}

func TestWeightRevisionETagAndIfMatch(t *testing.T) {
	assert.Equal(t, `"1"`, FormatWeightRevisionETag(1))
	assert.Equal(t, `"42"`, FormatWeightRevisionETag(42))

	rev, err := ParseWeightRevisionIfMatch(`"7"`)
	require.NoError(t, err)
	assert.Equal(t, int64(7), rev)

	for _, bad := range []string{"", `W/"1"`, `w/"1"`, "*", "1", `"0"`, `"-1"`, `"rev-1"`, `"abc"`} {
		_, err := ParseWeightRevisionIfMatch(bad)
		assert.Error(t, err, "expected error for If-Match=%q", bad)
	}
}

func TestQuotaUsageRetentionCutoff(t *testing.T) {
	// Tuesday 2026-12-01 12:00 UTC: open week started Monday 2026-11-30 (crosses month boundary!).
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

	// Short ledger retention (7 days) is floored to 35 days -> 2026-10-27.
	got := QuotaUsageRetentionCutoff(now, 7)
	assert.Equal(t, time.Date(2026, 10, 27, 0, 0, 0, 0, time.UTC), got)

	// Long ledger retention (90 days) uses 90 days -> 2026-09-02.
	got = QuotaUsageRetentionCutoff(now, 90)
	assert.Equal(t, time.Date(2026, 9, 2, 0, 0, 0, 0, time.UTC), got)

	// Never exceeds open week start (2026-11-30) even if MinQuotaUsageRetentionDays were 0.
	weekStart, _ := store.UTCWeekWindow(now)
	assert.False(t, got.After(weekStart))
}

func TestWeightedCoverageAndContributions(t *testing.T) {
	eff := time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)

	// Complete coverage when all 4 buckets are known on all non-anomalous events.
	completeSum := &store.QuotaUsageWindowSum{
		TotalWeightedMillis:   340_000,
		EventCount:            2,
		InputKnownEvents:      1,
		OutputKnownEvents:     1,
		CacheReadKnownEvents:  1,
		CacheWriteKnownEvents: 1,
		ExcludedAnomalies:     1,
		Revisions: []store.QuotaUsageRevisionSubtotal{
			{
				WeightRevision:           1,
				EffectiveFrom:            eff,
				InputWeightMillis:        1000,
				OutputWeightMillis:       5000,
				CacheReadWeightMillis:    50,
				CacheWriteWeightMillis:   1250,
				InputTokens:              100,
				OutputTokens:             20,
				CacheReadTokens:          800,
				CacheWriteTokens:         80,
				InputWeightedMillis:      100_000,
				OutputWeightedMillis:     100_000,
				CacheReadWeightedMillis:  40_000,
				CacheWriteWeightedMillis: 100_000,
				SubtotalMillis:           340_000,
				EventCount:               2,
				InputKnownEvents:         1,
				OutputKnownEvents:        1,
				CacheReadKnownEvents:     1,
				CacheWriteKnownEvents:    1,
				ExcludedAnomalies:        1,
			},
		},
	}
	assert.Equal(t, "complete", WeightedCoverage(completeSum))
	contribs := BuildContributions(completeSum)
	require.Len(t, contribs, 1)
	assert.Equal(t, int64(1), contribs[0].Revision)
	assert.Equal(t, "1.000", contribs[0].Weights.Input)
	assert.Equal(t, "5.000", contribs[0].Weights.Output)
	assert.Equal(t, "0.050", contribs[0].Weights.CacheRead)
	assert.Equal(t, "1.250", contribs[0].Weights.CacheWrite)
	require.NotNil(t, contribs[0].Raw.Input)
	assert.Equal(t, int64(100), *contribs[0].Raw.Input)
	assert.Equal(t, int64(340_000), contribs[0].SubtotalMillis)

	// Partial coverage when cache_write is missing (known_events = 0 -> raw.cache_write == nil,
	// whereas known 0 input has input_known_events = 1 -> raw.input == &0).
	partialSum := &store.QuotaUsageWindowSum{
		TotalWeightedMillis:   100_000,
		EventCount:            1,
		InputKnownEvents:      1,
		OutputKnownEvents:     1,
		CacheReadKnownEvents:  1,
		CacheWriteKnownEvents: 0,
		Revisions: []store.QuotaUsageRevisionSubtotal{
			{
				WeightRevision:         1,
				EffectiveFrom:          eff,
				InputWeightMillis:      1000,
				OutputWeightMillis:     5000,
				CacheReadWeightMillis:  50,
				CacheWriteWeightMillis: 1250,
				InputTokens:            0,
				OutputTokens:           20,
				CacheReadTokens:        0,
				OutputWeightedMillis:   100_000,
				SubtotalMillis:         100_000,
				EventCount:             1,
				InputKnownEvents:       1,
				OutputKnownEvents:      1,
				CacheReadKnownEvents:   1,
				CacheWriteKnownEvents:  0,
			},
		},
	}
	assert.Equal(t, "partial", WeightedCoverage(partialSum))
	partialContribs := BuildContributions(partialSum)
	require.Len(t, partialContribs, 1)
	require.NotNil(t, partialContribs[0].Raw.Input, "known zero must be non-nil 0")
	assert.Equal(t, int64(0), *partialContribs[0].Raw.Input)
	assert.Nil(t, partialContribs[0].Raw.CacheWrite, "unknown bucket must serialize as null")

	// Unmetered calls also force partial coverage.
	unmeteredSum := &store.QuotaUsageWindowSum{UnmeteredCalls: 1}
	assert.Equal(t, "partial", WeightedCoverage(unmeteredSum))
}

func TestRuleCanBlockAndEvaluatePoolObservation(t *testing.T) {
	now := time.Date(2026, 12, 29, 18, 0, 0, 0, time.UTC)
	capVal := int64(100_000)
	zero := int64(0)
	future := now.Add(time.Hour)
	past := now.Add(-time.Hour)

	assert.False(t, RuleCanBlock(nil, store.TokenActionPauseNew, nil, now))
	assert.False(t, RuleCanBlock(&zero, store.TokenActionPauseNew, nil, now))
	assert.False(t, RuleCanBlock(&capVal, store.TokenActionNotifyOnly, nil, now))
	assert.True(t, RuleCanBlock(&capVal, store.TokenActionPauseNew, nil, now))
	assert.True(t, RuleCanBlock(&capVal, store.TokenActionSuspendAndPause, nil, now))
	assert.False(t, RuleCanBlock(&capVal, store.TokenActionPauseNew, &future, now))
	assert.True(t, RuleCanBlock(&capVal, store.TokenActionPauseNew, &past, now))

	winStart := time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)
	startedAt, complete, hadGap := EvaluatePoolObservation(nil, winStart)
	assert.Nil(t, startedAt)
	assert.False(t, complete)
	assert.False(t, hadGap)

	// Started mid-window -> collecting (complete=false).
	midStart := winStart.Add(6 * time.Hour)
	startedAt, complete, hadGap = EvaluatePoolObservation(&store.QuotaPoolObservation{
		StartedAt: midStart,
	}, winStart)
	require.NotNil(t, startedAt)
	assert.Equal(t, midStart, *startedAt)
	assert.False(t, complete)
	assert.False(t, hadGap)

	// Started before windowStart -> complete=true.
	earlyStart := winStart.Add(-24 * time.Hour)
	startedAt, complete, hadGap = EvaluatePoolObservation(&store.QuotaPoolObservation{
		StartedAt: earlyStart,
		HadGap:    true,
	}, winStart)
	require.NotNil(t, startedAt)
	assert.Equal(t, earlyStart, *startedAt)
	assert.True(t, complete)
	assert.True(t, hadGap)

	// Ended observation -> complete=false.
	ended := now.Add(-time.Minute)
	_, complete, _ = EvaluatePoolObservation(&store.QuotaPoolObservation{
		StartedAt: earlyStart,
		EndedAt:   &ended,
	}, winStart)
	assert.False(t, complete)
}
