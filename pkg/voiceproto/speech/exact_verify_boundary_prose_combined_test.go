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

package speech

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestVerifyExactTranscript_Combined336_337_HundredCompoundsAndCrossFeature(t *testing.T) {
	accepts := []struct {
		name string
		a, b string
	}{
		// Row 13 and narrow ones-hyphen-hundred grammar in plain, signed, currency, percent, factorial contexts.
		{"row13_bare_three_hundred", "Ship 300", "Ship three-hundred"},
		{"row13_one_hundred", "Ship 100", "Ship one-hundred"},
		{"row13_nineteen_hundred", "Ship 1900", "Ship nineteen-hundred"},
		{"row13_currency_300", "Pay $300", "Pay three-hundred dollars"},
		{"row13_currency_300_spaced", "Pay $300", "Pay three hundred dollars"},
		{"row13_signed_currency_minus", "Pay -$300", "Pay minus three-hundred dollars"},
		{"row13_signed_currency_negative", "Pay -$300", "Pay negative three-hundred dollars"},
		{"row13_signed_currency_plus", "Pay +$300", "Pay plus three-hundred dollars"},
		{"row13_signed_percent_minus", "Change by -300%", "Change by minus three-hundred percent"},
		{"row13_signed_percent_plus", "Change by +300%", "Change by plus three-hundred percent"},
		{"row13_percent_300", "Set limit to 300%", "Set limit to three-hundred percent"},
		{"row13_factorial_300", "Compute 300!", "Compute three-hundred factorial"},
		{"row13_repeated_currency", "Pay $300, $100 today.", "Pay three-hundred dollars, one-hundred dollars today."},

		// Cross-feature: clocks + prose-fold + hyphenated compounds in the same utterance.
		{"cross_clock_and_signed_currency", "Deploy at 3:15 PM, pay -$300 today.", "Deploy at three fifteen PM, pay minus three-hundred dollars today."},
		{"cross_compact_range_pm_hyphen", "Check 3:15 PM-4:30 PM", "Check 3:15 PM - 4:30 PM"},
		{"cross_clock_and_cpp_and_compound", "At 3:35 PM use C++ for $25 and 300 units.", "At three thirty-five PM use C plus plus for twenty-five dollars and three-hundred units."},
	}

	for _, tc := range accepts {
		t.Run("accept/"+tc.name, func(t *testing.T) {
			if got := VerifyExactTranscript(tc.a, tc.a); got != VerifyOK {
				t.Errorf("self-match A: %q = %q, want VerifyOK", tc.a, got)
			}
			if got := VerifyExactTranscript(tc.b, tc.b); got != VerifyOK {
				t.Errorf("self-match B: %q = %q, want VerifyOK", tc.b, got)
			}
			if got := VerifyExactTranscript(tc.a, tc.b); got != VerifyOK {
				t.Errorf("fwd (%q, %q) = %q, want VerifyOK", tc.a, tc.b, got)
			}
			if got := VerifyExactTranscript(tc.b, tc.a); got != VerifyOK {
				t.Errorf("rev (%q, %q) = %q, want VerifyOK", tc.b, tc.a, got)
			}
		})
	}

	rejects := []struct {
		name string
		a, b string
	}{
		// Punctuation / newline breaks on three-hundred
		{"split_comma_300", "Ship 300", "Ship three, hundred"},
		{"split_lf_300", "Ship 300", "Ship three\nhundred"},
		{"split_crlf_300", "Ship 300", "Ship three\r\nhundred"},
		{"split_period_300", "Ship 300", "Ship three. hundred"},
		{"split_semi_300", "Ship 300", "Ship three; hundred"},
		{"split_colon_300", "Ship 300", "Ship three: hundred"},
		{"split_comma_currency_300", "Pay $300", "Pay three, hundred dollars"},
		{"split_lf_currency_300", "Pay $300", "Pay three\nhundred dollars"},

		// Unrelated hyphen boundaries around three-hundred stay intact
		{"hyphen_minus_three_hundred", "Pay -$300", "Pay minus-three-hundred dollars"},
		{"hyphen_negative_three_hundred", "Set offset to -300", "Set offset to negative-three-hundred"},
		{"hyphen_three_hundred_dollars", "Pay $300", "Pay three-hundred-dollars"},
		{"hyphen_three_hundred_percent", "Change by -300%", "Change by minus three-hundred-percent"},
		{"double_hyphen_three_hundred", "Ship 300", "Ship three--hundred"},
		{"endash_three_hundred", "Ship 300", "Ship three\u2013hundred"},
		{"apostrophe_three_hundred", "Ship 300", "Ship three-hundred's"},

		// Split or moved values with three-hundred
		{"split_digits_3_100", "Use 3 100", "Use three-hundred"},
		{"currency_migrate_300_shares", "Pay three-hundred dollars, 10 shares", "Pay 300, $10 shares"},
		{"currency_migrate_300_rev", "Pay $300, 10 shares", "Pay three-hundred, $10 shares"},

		// Cross-feature clock + symbol folding rejections
		{"cross_clock_range_pm_vs_minus", "Check 3:15 PM-4:30 PM", "Check 3:15 PM minus 4:30 PM"},
		{"cross_clock_broken_with_good_currency", "Deploy at 3:15 PM, pay -$300 today.", "Deploy at 3 15 PM, pay minus three-hundred dollars today."},
		{"cross_good_clock_with_broken_sign", "Deploy at 3:15 PM, pay -$300 today.", "Deploy at three fifteen PM, pay minus, 300 dollars today."},
		{"cross_clock_min_not_percent_operand", "Check 3:15 percent", "Check 3:15%"},
		{"cross_clock_min_not_dollar_operand", "Check 3:15 dollars", "Check 3:$15"},
	}

	for _, tc := range rejects {
		t.Run("reject/"+tc.name, func(t *testing.T) {
			if got := VerifyExactTranscript(tc.a, tc.a); got != VerifyOK {
				t.Errorf("self-match A: %q = %q, want VerifyOK", tc.a, got)
			}
			if got := VerifyExactTranscript(tc.b, tc.b); got != VerifyOK {
				t.Errorf("self-match B: %q = %q, want VerifyOK", tc.b, got)
			}
			if got := VerifyExactTranscript(tc.a, tc.b); got == VerifyOK {
				t.Errorf("fwd (%q, %q) = %q, want reject", tc.a, tc.b, got)
			}
			if got := VerifyExactTranscript(tc.b, tc.a); got == VerifyOK {
				t.Errorf("rev (%q, %q) = %q, want reject", tc.b, tc.a, got)
			}
		})
	}
}

func TestVerifyExactTranscript_Combined336_337_LinearScaling(t *testing.T) {
	const maxDuration = 15 * time.Second
	sizes := []int{500, 2000, 8000, 32000}
	var prevElapsed time.Duration
	for _, n := range sizes {
		t.Run(fmt.Sprintf("n_%d", n), func(t *testing.T) {
			unitA := "At 3:15–4:30 PM pay -$300, use C++, delta -25%, ship 300, slots 3:15,4:30. "
			unitB := "At 3:15 – 4:30 PM pay minus three-hundred dollars, use C plus plus, delta minus twenty-five percent, ship three-hundred, slots 3:15,4:30. "
			unitBad := "At 3:15–4 30 PM pay minus three-hundred dollars, use C plus plus, delta minus twenty-five percent, ship three-hundred, slots 3:15,4:30. "
			a := strings.Repeat(unitA, n)
			b := strings.Repeat(unitB, n)
			bad := strings.Repeat(unitBad, n)

			start := time.Now()
			gotOK := VerifyExactTranscript(a, b)
			gotBad := VerifyExactTranscript(a, bad)
			elapsed := time.Since(start)

			if gotOK != VerifyOK {
				t.Fatalf("n=%d: valid match = %q, want VerifyOK", n, gotOK)
			}
			if gotBad != VerifyMismatch {
				t.Fatalf("n=%d: combined mismatch = %q, want VerifyMismatch", n, gotBad)
			}
			ratio := 0.0
			if prevElapsed > 0 {
				ratio = float64(elapsed) / float64(prevElapsed)
			}
			prevElapsed = elapsed
			t.Logf("COMBINED_SCALE n=%d runes_a=%d elapsed=%s ratio_vs_prev=%.2f", n, len(a), elapsed, ratio)
			if elapsed > maxDuration {
				t.Fatalf("n=%d took %s, exceeds %s ceiling", n, elapsed, maxDuration)
			}
		})
	}
}
