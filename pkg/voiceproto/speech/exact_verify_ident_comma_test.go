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

func TestVerifyExactTranscript_IdentCommaRehearsalRejects(t *testing.T) {
	bidirectionalRejects := []struct {
		name string
		a, b string
	}{
		// Core ASCII letter-attached comma pairs (bare & sentence-embedded).
		{"bare v1,000 vs v1000", "v1,000", "v1000"},
		{"sent v1,000 vs v1000", "Please deploy v1,000 to the staging cluster today.", "Please deploy v1000 to the staging cluster today."},
		{"bare 1,000x vs 1000x", "1,000x", "1000x"},
		{"sent 1,000x vs 1000x", "The scale factor is 1,000x on the staging cluster today.", "The scale factor is 1000x on the staging cluster today."},
		{"both sides v1,000x vs v1000x", "v1,000x", "v1000x"},
		{"prefix r2,500 vs r2500", "Use r2,500 today.", "Use r2500 today."},
		{"suffix 1,000ms vs 1000ms", "Timeout is 1,000ms today.", "Timeout is 1000ms today."},
		{"prefix decimal v1,000.50 vs v1000.50", "Build v1,000.50 ready.", "Build v1000.50 ready."},
		{"suffix decimal 1,000.50x vs 1000.50x", "Gain 1,000.50x ready.", "Gain 1000.50x ready."},

		// Unicode letter boundaries (prefix & suffix, multiple scripts).
		{"unicode Greek prefix alpha1,000 vs alpha1000", "\u03b11,000", "\u03b11000"},
		{"unicode Greek suffix 1,000beta vs 1000beta", "1,000\u03b2", "1000\u03b2"},
		{"unicode Greek uppercase suffix 1,000Omega vs 1000Omega", "1,000\u03a9", "1000\u03a9"},
		{"unicode Latin accented prefix e1,000 vs e1000", "\u00e91,000", "\u00e91000"},
		{"unicode Latin accented suffix 1,000e vs 1000e", "1,000\u00e9", "1000\u00e9"},
		{"unicode Cyrillic prefix zhe1,000 vs zhe1000", "\u04361,000", "\u04361000"},
		{"unicode CJK suffix 1,000day vs 1000day", "1,000\u65e5", "1000\u65e5"},

		// Multi-group letter-attached identifiers (full and partial comma strip).
		{"bare multi-group v1,234,567 vs v1234567", "v1,234,567", "v1234567"},
		{"sent multi-group v1,234,567 vs v1234567", "Release v1,234,567 is staged today.", "Release v1234567 is staged today."},
		{"bare multi-group 1,234,567x vs 1234567x", "1,234,567x", "1234567x"},
		{"sent multi-group 1,234,567x vs 1234567x", "Throughput is 1,234,567x baseline today.", "Throughput is 1234567x baseline today."},
		{"multi-group partial strip prefix v1,234,567 vs v1234,567", "v1,234,567", "v1234,567"},
		{"multi-group partial strip suffix v1,234,567 vs v1,234567", "v1,234,567", "v1,234567"},
		{"multi-group partial strip prefix 1,234,567x vs 1234,567x", "1,234,567x", "1234,567x"},
		{"multi-group partial strip suffix 1,234,567x vs 1,234567x", "1,234,567x", "1,234567x"},

		// Repeated tokens and swapped positions.
		{"repeated first changed v1,000 v1,000 vs v1000 v1,000", "v1,000 v1,000", "v1000 v1,000"},
		{"repeated second changed v1,000 v1,000 vs v1,000 v1000", "v1,000 v1,000", "v1,000 v1000"},
		{"repeated swapped v1,000 v1000 vs v1000 v1,000", "v1,000 v1000", "v1000 v1,000"},
		{"repeated suffix first changed 1,000x 1,000x vs 1000x 1,000x", "1,000x 1,000x", "1000x 1,000x"},
		{"repeated suffix swapped 1,000x 1000x vs 1000x 1,000x", "1,000x 1000x", "1000x 1,000x"},
		{"mixed ident and standalone changed", "Deploy v1,000 with 1,000 replicas.", "Deploy v1000 with 1000 replicas."},
	}

	for _, tc := range bidirectionalRejects {
		t.Run(tc.name+"/forward", func(t *testing.T) {
			if got := VerifyExactTranscript(tc.a, tc.b); got != VerifyMismatch {
				t.Errorf("VerifyExactTranscript(%q, %q) = %q, want %q", tc.a, tc.b, got, VerifyMismatch)
			}
		})
		t.Run(tc.name+"/reverse", func(t *testing.T) {
			if got := VerifyExactTranscript(tc.b, tc.a); got != VerifyMismatch {
				t.Errorf("VerifyExactTranscript(%q, %q) = %q, want %q", tc.b, tc.a, got, VerifyMismatch)
			}
		})
	}
}

func TestVerifyExactTranscript_IdentCommaRehearsalPreserves(t *testing.T) {
	bidirectionalAccepts := []struct {
		name string
		a, b string
	}{
		// Identical identifiers preserved.
		{"identical v1,000", "v1,000", "v1,000"},
		{"identical 1,000x", "1,000x", "1,000x"},
		{"identical v1,234,567", "v1,234,567", "v1,234,567"},
		{"identical 1,234,567x", "1,234,567x", "1,234,567x"},
		{"identical unicode alpha1,000", "\u03b11,000", "\u03b11,000"},
		{"identical unicode 1,000beta", "1,000\u03b2", "1,000\u03b2"},
		{"identical repeated v1,000 v1,000", "v1,000 v1,000", "v1,000 v1,000"},
		{"mixed ident preserved and standalone stripped", "Deploy v1,000 with 1,000 replicas.", "Deploy v1,000 with 1000 replicas."},

		// Standalone valid thousands preserved.
		{"standalone 1,000 vs 1000", "1,000", "1000"},
		{"standalone sent 1,000 vs 1000", "The quota limit is 1,000 requests per minute.", "The quota limit is 1000 requests per minute."},
		{"standalone multi-group 1,234,567 vs 1234567", "1,234,567", "1234567"},
		{"standalone decimal 1,000.50 vs 1000.50", "1,000.50", "1000.50"},

		// Currency and signs preserved.
		{"currency $1,000 vs $1000", "$1,000", "$1000"},
		{"currency $1,000 vs 1000 dollars", "Pay $1,000 today.", "Pay 1000 dollars today."},
		{"sign -1,000 vs -1000", "-1,000", "-1000"},
		{"sign -1,000 vs minus 1000", "Offset is -1,000.", "Offset is minus 1000."},
		{"sign +1,000 vs +1000", "+1,000", "+1000"},

		// Existing #13325 R3 controls preserved (incl. prose ellipsis and no blanket dot change).
		{"prose ellipsis Wait...1,000 vs Wait...1000", "Wait...1,000", "Wait...1000"},
		{"prose ellipsis Wait...1,000 vs Wait 1000", "Wait...1,000", "Wait 1000"},
		{"numeric dot run identical 1..5", "1..5", "1..5"},
		{"no blanket dot change 1..5 vs 1 .5", "1..5", "1 .5"},
	}

	for _, tc := range bidirectionalAccepts {
		t.Run(tc.name+"/forward", func(t *testing.T) {
			if got := VerifyExactTranscript(tc.a, tc.b); got != VerifyOK {
				t.Errorf("VerifyExactTranscript(%q, %q) = %q, want VerifyOK", tc.a, tc.b, got)
			}
		})
		t.Run(tc.name+"/reverse", func(t *testing.T) {
			if got := VerifyExactTranscript(tc.b, tc.a); got != VerifyOK {
				t.Errorf("VerifyExactTranscript(%q, %q) = %q, want VerifyOK", tc.b, tc.a, got)
			}
		})
	}

	// Confirm 1..5 vs 1 5 remains rejected (no blanket dot change).
	if got := VerifyExactTranscript("1..5", "1 5"); got != VerifyMismatch {
		t.Errorf("VerifyExactTranscript(%q, %q) = %q, want %q", "1..5", "1 5", got, VerifyMismatch)
	}
	if got := VerifyExactTranscript("1 5", "1..5"); got != VerifyMismatch {
		t.Errorf("VerifyExactTranscript(%q, %q) = %q, want %q", "1 5", "1..5", got, VerifyMismatch)
	}
}

func TestVerifyExactTranscript_IdentCommaRehearsalScaling(t *testing.T) {
	// 8193-char valid thousands span: "1" + 2048 * ",000" = 1 + 8192 = 8193 chars.
	valid8193 := "1" + strings.Repeat(",000", 2048)
	plain8193 := "1" + strings.Repeat("000", 2048)
	if len(valid8193) != 8193 {
		t.Fatalf("valid8193 len = %d, want 8193", len(valid8193))
	}

	// 8193-char malformed-tail span: "1" + 2047 * ",000" + ",0000" = 1 + 8188 + 5 = 8194,
	// or "10" + 2047 * ",000" + ",00" = 2 + 8188 + 3 = 8193 chars.
	malformed8193 := "10" + strings.Repeat(",000", 2047) + ",00"
	malformedPlain := "10" + strings.Repeat("000", 2047) + "00"
	if len(malformed8193) != 8193 {
		t.Fatalf("malformed8193 len = %d, want 8193", len(malformed8193))
	}

	// 8193-char letter-prefixed and letter-suffixed spans.
	identPref8193 := "v" + "1" + strings.Repeat(",000", 2047) + ",000" // 8194 chars
	identPrefPlain := "v" + "1" + strings.Repeat("000", 2048)
	identSuff8193 := "1" + strings.Repeat(",000", 2048) + "x" // 8194 chars
	identSuffPlain := "1" + strings.Repeat("000", 2048) + "x"

	// 80k dot runs (prose ellipsis and numeric dot run).
	proseDots80k := "a" + strings.Repeat(".", 80000) + "5"
	numDots80k := "1" + strings.Repeat(".", 80000) + "5"

	cases := []struct {
		name string
		a, b string
		want VerifyReason
	}{
		{"valid_8193_grouped_vs_plain", valid8193, plain8193, VerifyOK},
		{"malformed_tail_8193_vs_plain", malformed8193, malformedPlain, VerifyMismatch},
		{"ident_prefix_8194_vs_plain", identPref8193, identPrefPlain, VerifyMismatch},
		{"ident_suffix_8194_vs_plain", identSuff8193, identSuffPlain, VerifyMismatch},
		{"prose_dots_80k_vs_a_5", proseDots80k, "a 5", VerifyOK},
		{"num_dots_80k_vs_1_5", numDots80k, "1 5", VerifyMismatch},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			start := time.Now()
			got := VerifyExactTranscript(tc.a, tc.b)
			elapsed := time.Since(start)
			t.Logf("SCALING case=%s len_a=%d len_b=%d got=%q elapsed=%s (%.3fms)",
				tc.name, len(tc.a), len(tc.b), got, elapsed, float64(elapsed.Microseconds())/1000.0)
			if got != tc.want {
				t.Errorf("VerifyExactTranscript(%s) = %q, want %q", tc.name, got, tc.want)
			}
			// Guard against accidental quadratic blowup (linear O(n) is a few ms even under -race).
			if elapsed > 2*time.Second {
				t.Errorf("scaling regression: %s took %s (>2s)", tc.name, elapsed)
			}
		})
	}
	_ = fmt.Sprintf
}
