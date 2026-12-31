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

func TestVM13337_ExactNumericBoundary_BidirectionalRejects(t *testing.T) {
	cases := []struct {
		name string
		a, b string
	}{
		// SEP-01..10: Clock separator / grouping loss
		{"SEP-01 bare colon vs semicolon", "3:11pm", "3; 11pm"},
		{"SEP-02 sent colon vs semicolon", "Deploy at 3:11pm today.", "Deploy at 3; 11pm today."},
		{"SEP-03 colon vs comma", "Deploy at 3:10pm today.", "Deploy at 3, 10pm today."},
		{"SEP-04 colon vs CRLF", "Deploy at 3:12pm today.", "Deploy at 3\r\n12pm today."},
		{"SEP-05 colon vs LF", "Deploy at 3:11pm today.", "Deploy at 3\n11pm today."},
		{"SEP-06 colon vs space", "Deploy at 3:00 PM today.", "Deploy at 3 00 PM today."},
		{"SEP-07 colon vs colon+space", "Deploy at 3:11pm today.", "Deploy at 3: 11pm today."},
		{"SEP-08 colon vs period+space", "Deploy at 3:11pm today.", "Deploy at 3. 11pm today."},
		{"SEP-09 parens grouping", "Run (3) 10pm today.", "Run (3:10pm) today."},
		{"SEP-10 spoken LF vs colon", "Deploy at 3:15 today.", "Deploy at three\nfifteen today."},

		// Additional clock separator variants
		{"clock bare 3:15 vs 3 15", "Deploy at 3:15 today.", "Deploy at 3 15 today."},
		{"clock bare 3:15 vs 3; 15", "Deploy at 3:15 today.", "Deploy at 3; 15 today."},
		{"clock bare 3:15 vs 3, 15", "Deploy at 3:15 today.", "Deploy at 3, 15 today."},
		{"clock bare 3:15 vs 3\n15", "Deploy at 3:15 today.", "Deploy at 3\n15 today."},
		{"clock spoken comma vs colon", "Deploy at 3:15 today.", "Deploy at three, fifteen today."},
		{"clock spoken semicolon vs colon", "Deploy at 3:15 today.", "Deploy at three; fifteen today."},
		{"clock spoken CRLF vs colon", "Deploy at 3:15 today.", "Deploy at three\r\nfifteen today."},
		{"clock 3:15 PM vs 3:15 LF pm", "Deploy at 3:15 PM today.", "Deploy at 3:15\npm today."},
		{"clock 3:15 PM vs 3:15 comma pm", "Deploy at 3:15 PM today.", "Deploy at 3:15, pm today."},
		{"clock 3:15 PM vs three fifteen LF pm", "Deploy at 3:15 PM today.", "Deploy at three fifteen\npm today."},
		{"clock mixed 3 fifteen vs 3:15", "Deploy at 3:15 today.", "Deploy at 3 fifteen today."},
		{"clock mixed three 15 vs 3:15", "Deploy at 3:15 today.", "Deploy at three 15 today."},

		// NL-01..07: Spoken compound split by newline / punctuation
		{"NL-01 bare three LF hundred vs 300", "three\nhundred", "300"},
		{"NL-02 sent three LF hundred vs 300", "Ship three\nhundred units today.", "Ship 300 units today."},
		{"NL-03 three CRLF hundred vs 300", "Ship three\r\nhundred units today.", "Ship 300 units today."},
		{"NL-04 three period hundred vs 300", "Ship three. hundred units today.", "Ship 300 units today."},
		{"NL-05 three semicolon hundred vs 300", "Ship three; hundred units today.", "Ship 300 units today."},
		{"NL-06 three comma hundred vs 300", "Ship three, hundred units today.", "Ship 300 units today."},
		{"NL-07 three colon hundred vs 300", "Ship three: hundred units today.", "Ship 300 units today."},
		{"tens+ones LF forty LF seven vs 47", "Ship forty\nseven units today.", "Ship 47 units today."},
		{"tens+ones comma forty, seven vs 47", "Ship forty, seven units today.", "Ship 47 units today."},
		{"tens+ones colon forty: seven vs 47", "Ship forty: seven units today.", "Ship 47 units today."},
		{"tens+ones period forty. seven vs 47", "Ship forty. seven units today.", "Ship 47 units today."},
		{"tens+ones semicolon forty; seven vs 47", "Ship forty; seven units today.", "Ship 47 units today."},

		// NL-08..10: Split meridiem & spoken decimal LF
		{"NL-08 hour LF meridiem", "Deploy at 3\npm today.", "Deploy at 3 PM today."},
		{"NL-09 hour CRLF meridiem", "Deploy at 3\r\npm today.", "Deploy at 3 PM today."},
		{"NL-10 spoken decimal LF", "Latency is two\npoint\nfive seconds.", "Latency is 2.5 seconds."},
		{"hour comma meridiem", "Deploy at 3, pm today.", "Deploy at 3 PM today."},
		{"hour semicolon meridiem", "Deploy at 3; pm today.", "Deploy at 3 PM today."},
		{"hour period meridiem", "Deploy at 3. pm today.", "Deploy at 3 PM today."},
		{"hour colon meridiem", "Deploy at 3: pm today.", "Deploy at 3 PM today."},
		{"spoken hour LF meridiem", "Deploy at three\npm today.", "Deploy at three PM today."},
		{"parens split (3) PM vs (3 PM)", "Run (3) PM today.", "Run (3 PM) today."},
	}

	for _, tc := range cases {
		t.Run(tc.name+"/fwd", func(t *testing.T) {
			if got := VerifyExactTranscript(tc.a, tc.b); got != VerifyMismatch {
				t.Errorf("VerifyExactTranscript(%q, %q) = %q, want %q", tc.a, tc.b, got, VerifyMismatch)
			}
		})
		t.Run(tc.name+"/rev", func(t *testing.T) {
			if got := VerifyExactTranscript(tc.b, tc.a); got != VerifyMismatch {
				t.Errorf("VerifyExactTranscript(%q, %q) = %q, want %q", tc.b, tc.a, got, VerifyMismatch)
			}
		})
	}
}

func TestVM13337_ExactNumericBoundary_CompactRangesAndLists(t *testing.T) {
	rejects := []struct {
		name string
		a, b string
	}{
		// review337/range.go rows 19-21, 25-28: compact ranges & lists with lost colons
		{"row19_endash_both_lost", "Check 3:15–4:30", "Check 3 15–4 30"},
		{"row20_hyphen_both_lost", "Check 3:15-4:30", "Check 3 15-4 30"},
		{"row21_hyphen_right_lost", "Check 3:15-4:30", "Check 3:15-4 30"},
		{"row25_endash_right_lost", "Meet 3:15–4:30", "Meet 3:15–4 30"},
		{"row26_hyphen_left_lost", "Meet 3:15-4:30", "Meet 3 15-4:30"},
		{"row27_endash_both_lost_spaces", "Meet 3:15–4:30", "Meet 3 15 4 30"},
		{"row28_comma_both_lost", "Meet 3:15,4:30", "Meet 3 15,4 30"},

		// Each lost endpoint separately (en-dash, hyphen, em-dash, comma, meridiem)
		{"endash_left_only_lost", "Meet 3:15–4:30", "Meet 3 15–4:30"},
		{"endash_right_only_lost_vs_both_lost", "Meet 3:15–4 30", "Meet 3 15–4 30"},
		{"endash_left_only_lost_vs_both_lost", "Meet 3 15–4:30", "Meet 3 15–4 30"},
		{"hyphen_right_only_lost_vs_both_lost", "Check 3:15-4 30", "Check 3 15-4 30"},
		{"hyphen_left_only_lost_vs_both_lost", "Meet 3 15-4:30", "Meet 3 15-4 30"},
		{"emdash_left_lost", "Check 3:15—4:30", "Check 3 15—4:30"},
		{"emdash_right_lost", "Check 3:15—4:30", "Check 3:15—4 30"},
		{"emdash_both_lost", "Check 3:15—4:30", "Check 3 15—4 30"},
		{"comma_left_only_lost", "Meet 3:15,4:30", "Meet 3 15,4:30"},
		{"comma_right_only_lost", "Meet 3:15,4:30", "Meet 3:15,4 30"},
		{"comma_left_only_vs_both_lost", "Meet 3 15,4:30", "Meet 3 15,4 30"},
		{"comma_right_only_vs_both_lost", "Meet 3:15,4 30", "Meet 3 15,4 30"},
		{"comma_swapped_lost_endpoint", "Meet 3:15,4 30", "Meet 3 15,4:30"},
		{"comma_three_items_middle_lost", "Meet 3:15,4:30,5:45", "Meet 3:15,4 30,5:45"},
		{"comma_three_items_last_lost", "Meet 3:15,4:30,5:45", "Meet 3:15,4:30,5 45"},
		{"joined_pm_hyphen_left_lost", "Check 3:15pm-4:30pm", "Check 3 15pm-4:30pm"},
		{"joined_pm_hyphen_right_lost", "Check 3:15pm-4:30pm", "Check 3:15pm-4 30pm"},
		{"joined_pm_endash_both_lost", "Check 3:15pm–4:30pm", "Check 3 15pm–4 30pm"},
		{"joined_pm_comma_right_lost", "Meet 3:15pm,4:30pm", "Meet 3:15pm,4 30pm"},
		{"separate_pm_endash_right_lost", "Check 3:15 PM–4:30 PM", "Check 3:15 PM–4 30 PM"},
		{"parens_endash_right_lost", "Check (3:15–4:30)", "Check (3:15–4 30)"},
		{"parens_comma_right_lost", "Meet (3:15,4:30)", "Meet (3:15,4 30)"},

		// Changed values in compact ranges & lists
		{"changed_value_endash_right", "Check 3:15–4:30", "Check 3:15–4:45"},
		{"changed_value_hyphen_left", "Check 3:15-4:30", "Check 3:25-4:30"},
		{"changed_value_comma_right", "Meet 3:15,4:30", "Meet 3:15,4:45"},

		// Reversed endpoints in compact ranges & lists
		{"reversed_endash", "Check 3:15–4:30", "Check 4:30–3:15"},
		{"reversed_hyphen", "Check 3:15-4:30", "Check 4:30-3:15"},
		{"reversed_comma", "Meet 3:15,4:30", "Meet 4:30,3:15"},

		// Repeated compact ranges & lists (one intact, one corrupted, or swapped)
		{"repeated_endash_second_right_lost", "Slots 3:15–4:30 and 3:15–4:30", "Slots 3:15–4:30 and 3:15–4 30"},
		{"repeated_hyphen_first_left_lost", "Slots 3:15-4:30 and 3:15-4:30", "Slots 3 15-4:30 and 3:15-4:30"},
		{"repeated_comma_second_right_lost", "Slots 3:15,4:30 and 3:15,4:30", "Slots 3:15,4:30 and 3:15,4 30"},
		{"swapped_corrupted_endpoint_hyphen", "At 3:15-4 30 then 3 15-4:30", "At 3 15-4:30 then 3:15-4 30"},
		{"swapped_corrupted_endpoint_endash", "At 3:15–4 30 then 3 15–4:30", "At 3 15–4:30 then 3:15–4 30"},

		// Preserved narrower behavior (rows 11 & 29) — comma grouping NOT relaxed
		{"row11_narrower_joined_vs_spoken", "Deploy at 3:15pm", "Deploy at three fifteen pm"},
		{"row29_narrower_compact_comma_vs_spaced", "Meet 3:15,4:30", "Meet 3:15, 4:30"},
		{"malformed_comma_grouping_still_rejected", "Ship 1,23 units", "Ship 123 units"},
		{"malformed_comma_3digits_not_clock_bridge", "Check 1:23,456", "Check 1:23, 456"},
	}

	for _, tc := range rejects {
		t.Run("reject/"+tc.name+"/fwd", func(t *testing.T) {
			if got := VerifyExactTranscript(tc.a, tc.b); got != VerifyMismatch {
				t.Errorf("VerifyExactTranscript(%q, %q) = %q, want %q", tc.a, tc.b, got, VerifyMismatch)
			}
		})
		t.Run("reject/"+tc.name+"/rev", func(t *testing.T) {
			if got := VerifyExactTranscript(tc.b, tc.a); got != VerifyMismatch {
				t.Errorf("VerifyExactTranscript(%q, %q) = %q, want %q", tc.b, tc.a, got, VerifyMismatch)
			}
		})
	}

	accepts := []struct {
		name string
		a, b string
	}{
		// Spaced controls (rows 30-31 and equivalents)
		{"row30_endash_compact_vs_spaced", "Check 3:15–4:30", "Check 3:15 – 4:30"},
		{"row31_hyphen_compact_vs_spaced", "Check 3:15-4:30", "Check 3:15 - 4:30"},
		{"emdash_compact_vs_spaced", "Check 3:15—4:30", "Check 3:15 — 4:30"},
		{"joined_pm_endash_compact_vs_spaced", "Check 3:15pm–4:30pm", "Check 3:15pm – 4:30pm"},
		{"joined_pm_hyphen_compact_vs_spaced", "Check 3:15pm-4:30pm", "Check 3:15pm - 4:30pm"},
		{"joined_pm_comma_compact_vs_spaced", "Meet 3:15pm,4:30pm", "Meet 3:15pm, 4:30pm"},
		{"separate_pm_endash_compact_vs_spaced", "Check 3:15 PM–4:30 PM", "Check 3:15 PM – 4:30 PM"},
		{"endash_24h_compact_vs_spaced", "Check 14:30–16:45", "Check 14:30 – 16:45"},
		{"endash_compact_vs_spoken", "Check 3:15–4:30", "Check three fifteen four thirty"},
		{"parens_endash_compact_vs_spaced", "Check (3:15–4:30)", "Check (3:15 – 4:30)"},

		// Literal identity for compact ranges, lists, and corrupted forms
		{"identity_endash_intact", "Check 3:15–4:30", "Check 3:15–4:30"},
		{"identity_hyphen_intact", "Check 3:15-4:30", "Check 3:15-4:30"},
		{"identity_comma_intact", "Meet 3:15,4:30", "Meet 3:15,4:30"},
		{"identity_comma_three_intact", "Meet 3:15,4:30,5:45", "Meet 3:15,4:30,5:45"},
		{"identity_comma_left_lost", "Meet 3 15,4:30", "Meet 3 15,4:30"},
		{"identity_comma_right_lost", "Meet 3:15,4 30", "Meet 3:15,4 30"},
		{"identity_hyphen_right_lost", "Check 3:15-4 30", "Check 3:15-4 30"},

		// Non-clock colons & identifier-prefixed hyphens are NOT made material
		{"non_clock_ratio_range", "Ratio 3:1-4:1", "Ratio 3 1-4 1"},
		{"non_clock_out_of_range_hours", "Code 99:15-88:30", "Code 99 15-88 30"},
		{"identifier_prefix_hyphen_not_clock", "Item v2-3:15", "Item v2-3 15"},
		{"identifier_suffix_hyphen_not_clock", "Build 3:15-v2", "Build 3 15-v2"},
		{"unary_minus_not_compact_clock", "Offset -3:15", "Offset -3 15"},

		// Row 23 characterization: HH:MM:SS seconds stays untagged (outside HH:MM scope)
		{"row23_seconds_unchanged_characterization", "Check 3:15:20", "Check 3 15 20"},
	}

	for _, tc := range accepts {
		t.Run("accept/"+tc.name+"/fwd", func(t *testing.T) {
			if got := VerifyExactTranscript(tc.a, tc.b); got != VerifyOK {
				t.Errorf("VerifyExactTranscript(%q, %q) = %q, want VerifyOK", tc.a, tc.b, got)
			}
		})
		t.Run("accept/"+tc.name+"/rev", func(t *testing.T) {
			if got := VerifyExactTranscript(tc.b, tc.a); got != VerifyOK {
				t.Errorf("VerifyExactTranscript(%q, %q) = %q, want VerifyOK", tc.b, tc.a, got)
			}
		})
	}
}

func TestVM13337_ExactNumericBoundary_ClockPositions(t *testing.T) {
	rejects := []struct {
		name string
		a, b string
	}{
		// Repeated clocks: one intact, one corrupted
		{"repeated_second_corrupted_joined", "Meet at 3:11pm and 3:11pm today.", "Meet at 3:11pm and 3; 11pm today."},
		{"repeated_first_corrupted_joined", "Meet at 3:11pm and 3:11pm today.", "Meet at 3; 11pm and 3:11pm today."},
		{"repeated_second_corrupted_colon", "Meet at 3:15 and 3:15 today.", "Meet at 3:15 and 3 15 today."},
		{"repeated_second_corrupted_meridiem", "Meet at 3 PM and 3 PM today.", "Meet at 3 PM and 3\npm today."},

		// Moved / swapped clock structure between identical token sequences
		{"swapped_joined_clocks", "At 3:11pm check 3; 11pm.", "At 3; 11pm check 3:11pm."},
		{"swapped_colon_clocks", "At 3:15 check 3 15.", "At 3 15 check 3:15."},
		{"swapped_meridiem_clocks", "At 3 PM check 3\npm.", "At 3\npm check 3 PM."},
		{"moved_colon_in_three_clocks", "Slots 3:15 3 15 3 15.", "Slots 3 15 3:15 3 15."},

		// Adjacent clocks (no intervening words)
		{"adjacent_second_corrupted_colon", "3:15 4:30", "3:15 4 30"},
		{"adjacent_first_corrupted_colon", "3:15 4:30", "3 15 4:30"},
		{"adjacent_second_corrupted_joined", "3:11pm 4:22pm", "3:11pm 4; 22pm"},
		{"adjacent_second_corrupted_pm", "3:15 PM 4:30 PM", "3:15 PM 4 30 PM"},
		{"adjacent_newline_inside_first_clock", "3:15\n4:30", "3\n15 4:30"},
		{"adjacent_swapped_spoken_and_broken", "three fifteen three\nfifteen", "three\nfifteen three fifteen"},
	}
	for _, tc := range rejects {
		t.Run("reject/"+tc.name+"/fwd", func(t *testing.T) {
			if got := VerifyExactTranscript(tc.a, tc.b); got != VerifyMismatch {
				t.Errorf("VerifyExactTranscript(%q, %q) = %q, want %q", tc.a, tc.b, got, VerifyMismatch)
			}
		})
		t.Run("reject/"+tc.name+"/rev", func(t *testing.T) {
			if got := VerifyExactTranscript(tc.b, tc.a); got != VerifyMismatch {
				t.Errorf("VerifyExactTranscript(%q, %q) = %q, want %q", tc.b, tc.a, got, VerifyMismatch)
			}
		})
	}

	accepts := []struct {
		name string
		a, b string
	}{
		{"adjacent_intact_vs_spoken", "3:15 4:30", "three fifteen four thirty"},
		{"adjacent_intact_comma_vs_space", "3:15, 4:30", "3:15 4:30"},
		{"adjacent_intact_lf_vs_space", "3:15\n4:30", "3:15 4:30"},
		{"adjacent_intact_pm_vs_dotted", "3:15 PM 4:30 PM", "3:15 p.m. 4:30 p.m."},
		{"adjacent_intact_joined_self", "3:11pm 4:22pm", "3:11pm 4:22pm"},
		{"repeated_intact_vs_spoken", "Meet at 3:15 and 3:15 today.", "Meet at three fifteen and three fifteen today."},
		{"spoken_thirty_five_clock", "Deploy at 3:35 PM today.", "Deploy at three thirty five PM today."},
		{"spoken_thirty_five_hyphen_clock", "Deploy at 3:35 PM today.", "Deploy at three thirty-five PM today."},
	}
	for _, tc := range accepts {
		t.Run("accept/"+tc.name+"/fwd", func(t *testing.T) {
			if got := VerifyExactTranscript(tc.a, tc.b); got != VerifyOK {
				t.Errorf("VerifyExactTranscript(%q, %q) = %q, want VerifyOK", tc.a, tc.b, got)
			}
		})
		t.Run("accept/"+tc.name+"/rev", func(t *testing.T) {
			if got := VerifyExactTranscript(tc.b, tc.a); got != VerifyOK {
				t.Errorf("VerifyExactTranscript(%q, %q) = %q, want VerifyOK", tc.b, tc.a, got)
			}
		})
	}
}

func TestVM13337_ExactNumericBoundary_PreservedControls(t *testing.T) {
	accepts := []struct {
		name string
		a, b string
	}{
		// Literal self-matches (including corrupted forms matching themselves)
		{"self_3_semi_11pm", "3; 11pm", "3; 11pm"},
		{"self_three_lf_hundred", "three\nhundred", "three\nhundred"},
		{"self_3_lf_pm", "Deploy at 3\npm today.", "Deploy at 3\npm today."},
		{"self_3_00_pm_space", "Deploy at 3 00 PM today.", "Deploy at 3 00 PM today."},

		// CRLF / LF equivalence
		{"crlf_lf_multiline_prose", "Ship build 300\r\nCheck logs", "Ship build 300\nCheck logs"},
		{"crlf_lf_split_compound", "Ship three\r\nhundred units.", "Ship three\nhundred units."},
		{"crlf_lf_split_meridiem", "Deploy at 3\r\npm today.", "Deploy at 3\npm today."},

		// Ordinary prose punctuation and line wrapping (PR-01..03 & multiline)
		{"PR-01 lf vs semicolon prose", "Check staging\nRestart worker", "Check staging; Restart worker"},
		{"PR-02 crlf vs comma prose", "Check staging\r\nRestart worker", "Check staging, Restart worker"},
		{"PR-03 lf vs colon prose", "Status\nReady for deploy", "Status: Ready for deploy"},
		{"multiline_lf_vs_space", "Ship build 300\nCheck logs", "Ship build 300 Check logs"},
		{"prose_colon_step", "Step 1: check logs", "Step 1 check logs"},
		{"prose_ratio_non_clock", "Ratio 3:1 today", "Ratio 3 1 today"},

		// Lists & valid thousands
		{"list_1_2_3", "Check 1, 2, 3", "Check 1 2 3"},
		{"valid_thousands_1000", "Ship 1,000 units.", "Ship 1000 units."},
		{"spoken_three_hundred", "Ship three hundred units.", "Ship 300 units."},
		{"spoken_forty_seven", "Ship forty-seven units.", "Ship 47 units."},

		// Intact clocks & dotted meridiem
		{"clock_3_15_vs_three_fifteen", "3:15", "three fifteen"},
		{"clock_3_15_PM_vs_three_fifteen_PM", "Review by 3:15 PM today.", "Review by three fifteen PM today."},
		{"clock_3_15_PM_vs_dotted", "Review by 3:15 PM today.", "Review by 3:15 p.m. today."},
		{"clock_3_15_AM_vs_dotted", "Review by 3:15 AM today.", "Review by 3:15 a.m. today."},
		{"clock_3_15_PM_vs_spoken_dotted", "Review by 3:15 PM today.", "Review by three fifteen p.m. today."},
		{"clock_3_PM_vs_dotted", "Deploy at 3 PM today.", "Deploy at 3 p.m. today."},
		{"clock_3_PM_vs_three_PM", "Deploy at 3 PM today.", "Deploy at three PM today."},
		{"clock_3_11pm_vs_3_11p.m.", "Deploy at 3:11pm today.", "Deploy at 3:11p.m. today."},
	}

	for _, tc := range accepts {
		t.Run(tc.name+"/fwd", func(t *testing.T) {
			if got := VerifyExactTranscript(tc.a, tc.b); got != VerifyOK {
				t.Errorf("VerifyExactTranscript(%q, %q) = %q, want VerifyOK", tc.a, tc.b, got)
			}
		})
		t.Run(tc.name+"/rev", func(t *testing.T) {
			if got := VerifyExactTranscript(tc.b, tc.a); got != VerifyOK {
				t.Errorf("VerifyExactTranscript(%q, %q) = %q, want VerifyOK", tc.b, tc.a, got)
			}
		})
	}
}

func TestVM13337_ExactNumericBoundary_LinearScaling(t *testing.T) {
	sizes := []int{500, 2000, 8000, 32000}
	workloads := []struct {
		name string
		make func(n int) (a, b string, want VerifyReason)
	}{
		{
			name: "repeated_clocks_last_corrupted",
			make: func(n int) (string, string, VerifyReason) {
				prefix := strings.Repeat("3:11pm ", n-1)
				return prefix + "3:11pm", prefix + "3; 11pm", VerifyMismatch
			},
		},
		{
			name: "repeated_spoken_vs_digit_clocks",
			make: func(n int) (string, string, VerifyReason) {
				return strings.Repeat("3:15 ", n), strings.Repeat("three fifteen ", n), VerifyOK
			},
		},
		{
			name: "repeated_split_compounds",
			make: func(n int) (string, string, VerifyReason) {
				return strings.Repeat("three\nhundred ", n), strings.Repeat("300 ", n), VerifyMismatch
			},
		},
		{
			name: "repeated_split_meridiems",
			make: func(n int) (string, string, VerifyReason) {
				return strings.Repeat("3 PM ", n), strings.Repeat("3\npm ", n), VerifyMismatch
			},
		},
		{
			name: "repeated_compact_ranges_last_corrupted",
			make: func(n int) (string, string, VerifyReason) {
				prefix := strings.Repeat("3:15–4:30 ", n-1)
				return prefix + "3:15–4:30", prefix + "3:15–4 30", VerifyMismatch
			},
		},
		{
			name: "repeated_compact_comma_lists_last_corrupted",
			make: func(n int) (string, string, VerifyReason) {
				prefix := strings.Repeat("3:15,4:30 ", n-1)
				return prefix + "3:15,4:30", prefix + "3:15,4 30", VerifyMismatch
			},
		},
	}

	const maxCaseDuration = 5 * time.Second
	for _, wl := range workloads {
		t.Run(wl.name, func(t *testing.T) {
			for _, n := range sizes {
				a, b, want := wl.make(n)
				start := time.Now()
				got := VerifyExactTranscript(a, b)
				elapsed := time.Since(start)
				if got != want {
					t.Fatalf("n=%d got %q want %q", n, got, want)
				}
				nsPerItem := float64(elapsed.Nanoseconds()) / float64(n)
				t.Logf("SCALE workload=%s n=%d elapsed=%s ns_per_item=%.1f", wl.name, n, elapsed, nsPerItem)
				if elapsed > maxCaseDuration {
					t.Fatalf("n=%d took %s, exceeds %s guard", n, elapsed, maxCaseDuration)
				}
			}
		})
	}

	// Pathological delimiter runs around clocks stay O(n).
	t.Run("long_parens_and_dots_around_clock", func(t *testing.T) {
		a := strings.Repeat("(", 100_000) + "3:15" + strings.Repeat(")", 100_000)
		b := strings.Repeat("(", 100_000) + "3 15" + strings.Repeat(")", 100_000)
		start := time.Now()
		got := VerifyExactTranscript(a, b)
		elapsed := time.Since(start)
		if got != VerifyMismatch {
			t.Fatalf("got %q want VerifyMismatch", got)
		}
		t.Logf("SCALE workload=long_parens_100k elapsed=%s", elapsed)
		if elapsed > maxCaseDuration {
			t.Fatalf("long_parens_100k took %s, exceeds %s guard", elapsed, maxCaseDuration)
		}
		_ = fmt.Sprint(elapsed)
	})

	// Long comma-bridged clock chain stays O(n).
	t.Run("long_comma_clock_chain_16k", func(t *testing.T) {
		const n = 16_000
		a := strings.Repeat("3:15,", n) + "4:30"
		b := strings.Repeat("3:15,", n) + "4 30"
		start := time.Now()
		got := VerifyExactTranscript(a, b)
		elapsed := time.Since(start)
		if got != VerifyMismatch {
			t.Fatalf("got %q want VerifyMismatch", got)
		}
		t.Logf("SCALE workload=long_comma_clock_chain_16k elapsed=%s", elapsed)
		if elapsed > maxCaseDuration {
			t.Fatalf("long_comma_clock_chain_16k took %s, exceeds %s guard", elapsed, maxCaseDuration)
		}
	})
}
