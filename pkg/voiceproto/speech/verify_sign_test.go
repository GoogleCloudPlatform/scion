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

import "testing"

func TestVerifyTranscript_NumericSignGuards(t *testing.T) {
	bidirectionalRejects := []struct {
		name string
		a, b string
	}{
		// Tracked percentage anchors (dropped/flipped signs).
		{
			name: "dropped minus on percent (-5% vs 5%)",
			a:    "Latency changed by -5% across all of the services on the main release branch today.",
			b:    "Latency changed by 5% across all of the services on the main release branch today.",
		},
		{
			name: "flipped sign on percent (-5% vs +5%)",
			a:    "Latency changed by -5% across all of the services on the main release branch today.",
			b:    "Latency changed by +5% across all of the services on the main release branch today.",
		},
		{
			name: "dropped minus on percent vs spoken percent (-5% vs 5 percent)",
			a:    "Latency changed by -5% across all of the services on the main release branch today.",
			b:    "Latency changed by 5 percent across all of the services on the main release branch today.",
		},

		// Dropped unary signs across ASCII -, +, and Unicode minus U+2212.
		{
			name: "dropped minus on integer (short)",
			a:    "Temperature delta was -5 degrees.",
			b:    "Temperature delta was 5 degrees.",
		},
		{
			name: "dropped plus on integer (long)",
			a:    "The benchmark delta was +5 points across all of the suites on main today.",
			b:    "The benchmark delta was 5 points across all of the suites on main today.",
		},
		{
			name: "dropped unicode minus on percent",
			a:    "Throughput shifted by \u22125% across all of the workers on main today.",
			b:    "Throughput shifted by 5% across all of the workers on main today.",
		},
		{
			name: "dropped minus on decimal",
			a:    "Clock skew drifted to -3.2 ms on the staging broker.",
			b:    "Clock skew drifted to 3.2 ms on the staging broker.",
		},
		{
			name: "dropped plus on decimal",
			a:    "Clock skew drifted to +3.2 ms on the staging broker.",
			b:    "Clock skew drifted to 3.2 ms on the staging broker.",
		},
		{
			name: "dropped unicode minus on decimal",
			a:    "Clock skew drifted to \u22123.2 ms on the staging broker.",
			b:    "Clock skew drifted to 3.2 ms on the staging broker.",
		},
		{
			name: "dropped minus on leading decimal (-.5 vs .5)",
			a:    "The offset moved to -.5 seconds on the staging broker.",
			b:    "The offset moved to .5 seconds on the staging broker.",
		},
		{
			name: "dropped minus on decimal percent",
			a:    "Memory usage changed by -0.5% after the patch.",
			b:    "Memory usage changed by 0.5% after the patch.",
		},
		{
			name: "dropped minus on spoken percent",
			a:    "Latency changed by -5 percent across the release branch.",
			b:    "Latency changed by 5 percent across the release branch.",
		},
		{
			name: "utterance-initial dropped minus",
			a:    "-5 is the lowest reading recorded today.",
			b:    "5 is the lowest reading recorded today.",
		},
		{
			name: "utterance-final dropped minus",
			a:    "The sensor floor was recorded at -5.",
			b:    "The sensor floor was recorded at 5.",
		},
		{
			name: "parenthesized dropped minus",
			a:    "The delta (-5) stayed within budget.",
			b:    "The delta (5) stayed within budget.",
		},
		{
			name: "currency prefix dropped minus (-$12 vs $12)",
			a:    "Net invoice adjustment was -$12 this cycle.",
			b:    "Net invoice adjustment was $12 this cycle.",
		},
		{
			name: "euro currency prefix dropped minus (-\u20ac12 vs \u20ac12)",
			a:    "Net invoice adjustment was -\u20ac12 this cycle.",
			b:    "Net invoice adjustment was \u20ac12 this cycle.",
		},

		// Flipped unary signs.
		{
			name: "flipped integer sign (-5 vs +5)",
			a:    "The offset measured -5 units on the primary node.",
			b:    "The offset measured +5 units on the primary node.",
		},
		{
			name: "flipped unicode minus vs plus decimal",
			a:    "Clock skew drifted to \u22123.2 ms on the staging broker.",
			b:    "Clock skew drifted to +3.2 ms on the staging broker.",
		},
		{
			name: "flipped unit-attached sign (-12ms vs +12ms)",
			a:    "Jitter changed by -12ms on the staging broker.",
			b:    "Jitter changed by +12ms on the staging broker.",
		},
		{
			name: "flipped currency prefix sign (-$12 vs +$12)",
			a:    "Net invoice adjustment was -$12 this cycle.",
			b:    "Net invoice adjustment was +$12 this cycle.",
		},

		// Moved signs across repeated equal values (per-occurrence, no cross-occurrence vouching).
		{
			name: "moved minus across repeated equal values (-5 and 5 vs 5 and -5)",
			a:    "The two deltas were -5 and 5 across the staging nodes.",
			b:    "The two deltas were 5 and -5 across the staging nodes.",
		},
		{
			name: "moved plus across repeated equal values (+5 and 5 vs 5 and +5)",
			a:    "The two deltas were +5 and 5 across the staging nodes.",
			b:    "The two deltas were 5 and +5 across the staging nodes.",
		},
		{
			name: "swapped minus and plus across repeated equal values",
			a:    "The two deltas were -5 and +5 across the staging nodes.",
			b:    "The two deltas were +5 and -5 across the staging nodes.",
		},
		{
			name: "moved unicode minus across repeated equal values",
			a:    "The two deltas were \u22125 and 5 across the staging nodes.",
			b:    "The two deltas were 5 and \u22125 across the staging nodes.",
		},
		{
			name: "moved minus across three repeated equal values",
			a:    "The three deltas were 5, -5, and 5 across the staging nodes.",
			b:    "The three deltas were -5, 5, and 5 across the staging nodes.",
		},
		{
			name: "moved minus across distinct values (-5 and 10 vs 5 and -10)",
			a:    "The two deltas were -5 and 10 across the staging nodes.",
			b:    "The two deltas were 5 and -10 across the staging nodes.",
		},

		// Horizontal whitespace (space, tab, NBSP U+00A0, narrow NBSP U+202F) between unary sign and digit.
		{
			name: "spaced ASCII minus dropped (- 5% vs 5%)",
			a:    "The measured change is - 5% today.",
			b:    "The measured change is 5% today.",
		},
		{
			name: "spaced unicode minus vs spaced plus (\u2212 5% vs + 5%)",
			a:    "The measured change is \u2212 5% today.",
			b:    "The measured change is + 5% today.",
		},
		{
			name: "NBSP unicode minus dropped (\u2212\\u00a05 vs 5)",
			a:    "The measured change is \u2212\u00a05 today.",
			b:    "The measured change is 5 today.",
		},
		{
			name: "narrow NBSP unicode minus dropped (\u2212\\u202f5 vs 5)",
			a:    "The measured change is \u2212\u202f5 today.",
			b:    "The measured change is 5 today.",
		},
		{
			name: "tab-separated ASCII minus dropped (-\t5% vs 5%)",
			a:    "The measured change is -\t5% today.",
			b:    "The measured change is 5% today.",
		},
		{
			name: "moved spaced minus across repeated equal values (- 5 and 5 vs 5 and - 5)",
			a:    "The two deltas were - 5 and 5 across the staging nodes.",
			b:    "The two deltas were 5 and - 5 across the staging nodes.",
		},
		{
			name: "whitespace after currency prefix (-$ 5 vs $ 5)",
			a:    "The change is -$ 5 today.",
			b:    "The change is $ 5 today.",
		},
		{
			name: "whitespace on both sides of currency prefix (- $ 5 vs + $ 5)",
			a:    "The change is - $ 5 today.",
			b:    "The change is + $ 5 today.",
		},
		{
			name: "NBSP on both sides of currency prefix with unicode minus",
			a:    "The change is \u2212\u00a0$\u00a05 today.",
			b:    "The change is $\u00a05 today.",
		},
		{
			name: "narrow NBSP on both sides of euro prefix with unicode minus",
			a:    "The change is \u2212\u202f\u20ac\u202f5 today.",
			b:    "The change is \u20ac\u202f5 today.",
		},
		{
			name: "alphanumeric label before spaced minus (Q1 - 5% vs Q1 5%)",
			a:    "The change is Q1 - 5% today.",
			b:    "The change is Q1 5% today.",
		},
	}

	for _, tc := range bidirectionalRejects {
		t.Run("reject/"+tc.name+"/fwd", func(t *testing.T) {
			if got := VerifyTranscript(tc.a, tc.b); got != VerifyMismatch {
				t.Errorf("VerifyTranscript(%q, %q) = %q, want %q", tc.a, tc.b, got, VerifyMismatch)
			}
			if sub := ClassifyMismatch(tc.a, tc.b); sub != MismatchNumbers {
				t.Errorf("ClassifyMismatch(%q, %q) = %q, want %q", tc.a, tc.b, sub, MismatchNumbers)
			}
		})
		t.Run("reject/"+tc.name+"/rev", func(t *testing.T) {
			if got := VerifyTranscript(tc.b, tc.a); got != VerifyMismatch {
				t.Errorf("VerifyTranscript(%q, %q) = %q, want %q", tc.b, tc.a, got, VerifyMismatch)
			}
			if sub := ClassifyMismatch(tc.b, tc.a); sub != MismatchNumbers {
				t.Errorf("ClassifyMismatch(%q, %q) = %q, want %q", tc.b, tc.a, sub, MismatchNumbers)
			}
		})
	}

	faithfulControls := []struct {
		name string
		a, b string
	}{
		// Ranges: infix hyphens are not unary minus.
		{
			name: "range hyphen vs en-dash (5-10 vs 5\u201310)",
			a:    "Expect 5-10 minutes for the staging rollout.",
			b:    "Expect 5\u201310 minutes for the staging rollout.",
		},
		{
			name: "range hyphen vs space (5-10 vs 5 10)",
			a:    "Expect 5-10 minutes for the staging rollout.",
			b:    "Expect 5 10 minutes for the staging rollout.",
		},

		// ISO dates: date hyphens are not unary minus.
		{
			name: "ISO date exact",
			a:    "Scheduled for 2026-12-29 on the release calendar.",
			b:    "Scheduled for 2026-12-29 on the release calendar.",
		},
		{
			name: "ISO date hyphen vs space",
			a:    "Scheduled for 2026-12-29 on the release calendar.",
			b:    "Scheduled for 2026 12 29 on the release calendar.",
		},

		// Hyphenated identifiers: letter-preceded hyphens are not unary minus.
		{
			name: "hyphenated agent ID (build-team-1 vs build team 1)",
			a:    "Agent build-team-1 finished the staging check.",
			b:    "Agent build team 1 finished the staging check.",
		},
		{
			name: "hyphenated PR ID (pr-1234 vs pr 1234)",
			a:    "Please review pr-1234 before the cutoff.",
			b:    "Please review pr 1234 before the cutoff.",
		},
		{
			name: "hyphenated owner/repo-2 vs owner repo 2",
			a:    "Updates merged in owner/repo-2 on main today.",
			b:    "Updates merged in owner repo 2 on main today.",
		},

		// UTC/GMT signed offsets.
		{
			name: "UTC+5 exact",
			a:    "Window opens at 14:00 UTC+5 today.",
			b:    "Window opens at 14:00 UTC+5 today.",
		},
		{
			name: "UTC-07:00 ASCII vs unicode minus",
			a:    "Window opens at 14:00 UTC-07:00 today.",
			b:    "Window opens at 14:00 UTC\u221207:00 today.",
		},
		{
			name: "GMT-5 ASCII vs unicode minus",
			a:    "Window opens at 14:00 GMT-5 today.",
			b:    "Window opens at 14:00 GMT\u22125 today.",
		},

		// Matching unary signs, including ASCII minus <-> Unicode minus (U+2212).
		{
			name: "matching negative percent",
			a:    "Latency changed by -5% across all services today.",
			b:    "Latency changed by -5% across all services today.",
		},
		{
			name: "matching positive percent",
			a:    "Latency changed by +5% across all services today.",
			b:    "Latency changed by +5% across all services today.",
		},
		{
			name: "unicode minus vs ASCII minus on percent",
			a:    "Latency changed by \u22125% across all services today.",
			b:    "Latency changed by -5% across all services today.",
		},
		{
			name: "unicode minus vs ASCII minus on decimal",
			a:    "Clock skew drifted to \u22123.2 ms on the staging broker.",
			b:    "Clock skew drifted to -3.2 ms on the staging broker.",
		},
		{
			name: "unicode minus vs ASCII minus with repeated value",
			a:    "The two deltas were \u22125 and 5 across the staging nodes.",
			b:    "The two deltas were -5 and 5 across the staging nodes.",
		},
		{
			name: "signed number alongside owner/repo#N",
			a:    "Issue ptone/scion#12722 tracks the -5% latency regression.",
			b:    "Issue ptone/scion#12722 tracks the \u22125% latency regression.",
		},
		{
			name: "spoken number word before signed digit stays aligned",
			a:    "Two services changed by -5% on the staging cluster.",
			b:    "2 services changed by -5% on the staging cluster.",
		},
		{
			name: "multi-word folded number before signed digit stays aligned",
			a:    "Forty seven workers shifted by -3.2 ms today.",
			b:    "47 workers shifted by -3.2 ms today.",
		},
		{
			name: "matching NBSP unicode minus vs adjacent ASCII minus",
			a:    "The measured change is \u2212\u00a05% today.",
			b:    "The measured change is -5% today.",
		},
		{
			name: "spaced ASCII range hyphen vs en-dash (5 - 10 vs 5\u201310)",
			a:    "Expect 5 - 10 minutes for the staging rollout.",
			b:    "Expect 5\u201310 minutes for the staging rollout.",
		},
		{
			name: "spaced ASCII decimal range vs en-dash (5.5 - 10.5 vs 5.5\u201310.5)",
			a:    "Expect 5.5 - 10.5 minutes for the staging rollout.",
			b:    "Expect 5.5\u201310.5 minutes for the staging rollout.",
		},
		{
			name: "matching currency sign across horizontal whitespace (-$ 5 vs -$5)",
			a:    "The change is -$ 5 today.",
			b:    "The change is -$5 today.",
		},
		{
			name: "matching NBSP currency unicode minus vs adjacent ASCII minus",
			a:    "The change is \u2212\u00a0$\u00a05 today.",
			b:    "The change is -$5 today.",
		},
		{
			name: "sign separated from currency prefix by LF does not bind across lines",
			a:    "The change is -\n\u20ac 5 today.",
			b:    "The change is \u20ac 5 today.",
		},
		{
			name: "currency prefix separated from digit by LF does not bind across lines",
			a:    "The change is - \u20ac\n5 today.",
			b:    "The change is \u20ac 5 today.",
		},
		{
			name: "sign separated by LF line break does not bind across lines",
			a:    "The measured change is -\n5 today.",
			b:    "The measured change is 5 today.",
		},
		{
			name: "sign separated by CRLF line break does not bind across lines",
			a:    "The measured change is -\r\n5 today.",
			b:    "The measured change is 5 today.",
		},
	}

	for _, tc := range faithfulControls {
		t.Run("accept/"+tc.name+"/fwd", func(t *testing.T) {
			if got := VerifyTranscript(tc.a, tc.b); got != VerifyOK {
				t.Errorf("VerifyTranscript(%q, %q) = %q, want %q", tc.a, tc.b, got, VerifyOK)
			}
		})
		t.Run("accept/"+tc.name+"/rev", func(t *testing.T) {
			if got := VerifyTranscript(tc.b, tc.a); got != VerifyOK {
				t.Errorf("VerifyTranscript(%q, %q) = %q, want %q", tc.b, tc.a, got, VerifyOK)
			}
		})
	}
}

func TestOwnerRepoTokenKeysAlignedWithSignInputs(t *testing.T) {
	samples := []string{
		"Latency changed by -5% across all services today.",
		"Latency changed by \u22125% and +3.2 ms on build-team-1.",
		"Expect 5-10 minutes on 2026-12-29 at 14:00 UTC-07:00.",
		"Two services in ptone/scion#12722 shifted by -$12 and (-.5) units.",
		"Forty seven workers reported 5, -5, and +5.",
	}
	for _, s := range samples {
		toks := tokenize(s)
		nums := numbersOf(toks)
		signs := numericSignsOf(s)
		if len(signs) != len(nums) {
			t.Errorf("numericSignsOf(%q) len = %d, want %d (nums=%v signs=%v)", s, len(signs), len(nums), nums, signs)
		}
		spanKeys, _ := ownerRepoTokenKeys(s)
		if len(spanKeys) != len(toks) {
			t.Errorf("ownerRepoTokenKeys(%q) len = %d, want %d", s, len(spanKeys), len(toks))
		}
	}
}

func TestNumericSigns_CurrencyLineBreakBoundaries(t *testing.T) {
	for _, s := range []string{
		"The change is -\n$ 5 today.",
		"The change is - $\n5 today.",
		"The change is -\r\n$ 5 today.",
	} {
		signs := numericSignsOf(s)
		if len(signs) != 1 || signs[0] != "" {
			t.Errorf("numericSignsOf(%q) = %v, want [\"\"]", s, signs)
		}
	}
}
