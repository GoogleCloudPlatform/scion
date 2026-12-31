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
	"strings"
	"testing"
	"time"
)

func TestVM13338_HMS_SeparatorLossAndReplacement(t *testing.T) {
	hugeHour := strings.Repeat("9", 40) // far beyond int64/uint64 max
	hugeHourLeadingZero := "0" + strings.Repeat("9", 40)

	rejects := []struct {
		name string
		a, b string
	}{
		// Row 23 anchors
		{"row23_anchor_prose", "Check 3:15:20", "Check 3 15 20"},
		{"row23_anchor_bare", "3:15:20", "3 15 20"},

		// Missing first colon (all clock & duration shapes, incl. MM > 23)
		{"mfc_bare", "3:15:20", "3 15:20"},
		{"mfc_prose", "Check 3:15:20", "Check 3 15:20"},
		{"mfc_leading_zero", "Check 03:15:20", "Check 03 15:20"},
		{"mfc_mm_gt_23", "Check 12:34:56", "Check 12 34:56"},
		{"mfc_duration_25h", "Check 25:10:05", "Check 25 10:05"},
		{"mfc_duration_100h", "Check 100:02:03", "Check 100 02:03"},
		{"mfc_huge_hour_overflow", "Duration " + hugeHour + ":02:03", "Duration " + hugeHour + " 02:03"},

		// Missing second colon (all clock & duration shapes, incl. H > 23)
		{"msc_bare", "3:15:20", "3:15 20"},
		{"msc_prose", "Check 3:15:20", "Check 3:15 20"},
		{"msc_leading_zero", "Check 03:15:20", "Check 03:15 20"},
		{"msc_12h", "Check 12:34:56", "Check 12:34 56"},
		{"msc_duration_25h", "Check 25:10:05", "Check 25:10 05"},
		{"msc_duration_100h", "Check 100:02:03", "Check 100:02 03"},
		{"msc_huge_hour_overflow", "Duration " + hugeHour + ":02:03", "Duration " + hugeHour + ":02 03"},

		// Missing both colons across clock & duration shapes
		{"mbc_leading_zero", "Check 03:15:20", "Check 03 15 20"},
		{"mbc_zero_padded_mm_ss", "Check 1:02:03", "Check 1 02 03"},
		{"mbc_12_34_56", "Check 12:34:56", "Check 12 34 56"},
		{"mbc_zero_hour", "Check 0:45:10", "Check 0 45 10"},
		{"mbc_all_zeros", "Check 0:00:00", "Check 0 00 00"},
		{"mbc_double_zero_hour", "Check 00:00:00", "Check 00 00 00"},
		{"mbc_duration_25h", "Check 25:10:05", "Check 25 10 05"},
		{"mbc_duration_100h", "Check 100:02:03", "Check 100 02 03"},
		{"mbc_duration_99999h", "Check 99999:59:59", "Check 99999 59 59"},
		{"mbc_huge_hour_overflow", "Duration " + hugeHour + ":02:03", "Duration " + hugeHour + " 02 03"},
		{"mbc_huge_hour_leading_zero", "Duration " + hugeHourLeadingZero + ":02:03", "Duration " + hugeHourLeadingZero + " 02 03"},

		// Replaced separators (all 14 trace variants)
		{"rep_both_semi", "Check 3:15:20", "Check 3;15;20"},
		{"rep_both_semi_space", "Check 3:15:20", "Check 3; 15; 20"},
		{"rep_both_comma_tight", "Check 3:15:20", "Check 3,15,20"},
		{"rep_both_comma_space", "Check 3:15:20", "Check 3, 15, 20"},
		{"rep_both_dot_tight", "Check 3:15:20", "Check 3.15.20"},
		{"rep_both_dot_space", "Check 3:15:20", "Check 3. 15. 20"},
		{"rep_both_lf", "Check 3:15:20", "Check 3\n15\n20"},
		{"rep_second_semi", "Check 3:15:20", "Check 3:15;20"},
		{"rep_first_semi", "Check 3:15:20", "Check 3;15:20"},
		{"rep_second_comma_tight", "Check 3:15:20", "Check 3:15,20"},
		{"rep_second_dot_tight", "Check 3:15:20", "Check 3:15.20"},
		{"rep_second_lf", "Check 3:15:20", "Check 3:15\n20"},
		{"rep_first_lf", "Check 3:15:20", "Check 3\n15:20"},
		{"rep_spaced_colons", "Check 3:15:20", "Check 3: 15: 20"},
		{"rep_parens_broken", "Check (3:15:20)", "Check (3) 15 20"},

		// Changed values & literal leading-zero preservation
		{"chg_hour", "Check 3:15:20", "Check 4:15:20"},
		{"chg_minute", "Check 3:15:20", "Check 3:16:20"},
		{"chg_second", "Check 3:15:20", "Check 3:15:21"},
		{"chg_leading_zero_hour", "Check 3:15:20", "Check 03:15:20"},
		{"chg_leading_zero_mm_ss", "Check 1:02:03", "Check 1:2:3"},
		{"chg_leading_zero_zero_hour", "Check 0:45:10", "Check 00:45:10"},
		{"chg_20_vs_02", "Check 3:15:20", "Check 3:15:02"},
		{"chg_duration_leading_zero", "Check 100:02:03", "Check 0100:02:03"},
		{"chg_huge_hour_leading_zero", "Duration " + hugeHour + ":02:03", "Duration " + hugeHourLeadingZero + ":02:03"},

		// Meridiem, AM/PM identity, CD-04, CD-05, seconds-never-hour
		{"cd01_joined_pm_lost_colons", "Check 3:15:20pm", "Check 3 15 20pm"},
		{"cd01_joined_pm_sec05_lost_colons", "Check 3:15:05pm", "Check 3 15 05pm"},
		{"cd01_joined_am_lost_colons", "Check 03:15:20am", "Check 03 15 20am"},
		{"cd01_joined_dotted_pm_lost_colons", "Check 3:15:20p.m.", "Check 3 15 20p.m."},
		{"cd02_spaced_pm_sec20_lost_colons", "Check 3:15:20 PM", "Check 3 15 20 PM"},
		{"cd03_spaced_pm_sec05_lost_colons", "Check 3:15:05 PM", "Check 3 15 05 PM"},
		{"cd03_spaced_pm_sec05_lost_first", "Check 3:15:05 PM", "Check 3 15:05 PM"},
		{"cd03_spaced_pm_sec05_lost_second", "Check 3:15:05 PM", "Check 3:15 05 PM"},
		{"cd03_spaced_pm_newline_before_pm", "Check 3:15:05 PM", "Check 3:15:05\nPM"},
		{"cd02_spaced_pm_newline_before_pm", "Check 3:15:20 PM", "Check 3:15:20\nPM"},
		{"cd02_spaced_pm_comma_before_pm", "Check 3:15:20 PM", "Check 3:15:20, PM"},
		{"cd04_joined_vs_spaced_pm", "Check 3:15:20pm", "Check 3:15:20 PM"},
		{"cd04_joined_vs_spaced_am", "Check 3:15:05am", "Check 3:15:05 AM"},
		{"am_vs_pm_spaced", "Check 3:15:20 AM", "Check 3:15:20 PM"},
		{"am_vs_pm_joined", "Check 3:15:20am", "Check 3:15:20pm"},
		{"duration_gt12_with_trailing_pm_sec05", "Check 25:10:05 PM", "Check 25 10 05 PM"},
		{"duration_gt12_with_trailing_pm_sec20", "Check 25:10:20 PM", "Check 25 10 20 PM"},
		{"cd05_spoken_three_fifteen_twenty", "Check 3:15:20", "Check three fifteen twenty"},
		{"cd06_spoken_zero_padded", "Check 1:02:03", "Check one zero two zero three"},

		// Spaced suffixes (timezone/unit) still protect both colons
		{"suffix_spaced_utc", "Check 3:15:20 UTC", "Check 3 15 20 UTC"},
		{"suffix_spaced_elapsed", "Duration 100:02:03 elapsed", "Duration 100 02 03 elapsed"},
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
}

func TestVM13338_HMS_RepeatedAdjacentAndCompactRangesLists(t *testing.T) {
	rejects := []struct {
		name string
		a, b string
	}{
		// Repeated
		{"repeated_second_both_lost", "Window 3:15:20 to 3:15:20.", "Window 3:15:20 to 3 15 20."},
		{"repeated_first_both_lost", "Window 3:15:20 to 3:15:20.", "Window 3 15 20 to 3:15:20."},
		{"repeated_second_second_lost", "Window 3:15:20 to 3:15:20.", "Window 3:15:20 to 3:15 20."},
		{"swapped_intact_and_broken", "At 3:15:20 then 3 15 20.", "At 3 15 20 then 3:15:20."},

		// Adjacent
		{"adjacent_second_both_lost", "Slots 3:15:20 4:30:40.", "Slots 3:15:20 4 30 40."},
		{"adjacent_first_both_lost", "Slots 3:15:20 4:30:40.", "Slots 3 15 20 4:30:40."},
		{"adjacent_second_pm_lost", "Slots 3:15:05 PM 4:30:05 PM.", "Slots 3:15:05 PM 4 30 05 PM."},

		// Compact ranges (hyphen, en-dash, em-dash, durations, meridiem, parens)
		{"compact_hyphen_right_lost", "Range 3:15:20-4:30:40.", "Range 3:15:20-4 30 40."},
		{"compact_hyphen_left_lost", "Range 3:15:20-4:30:40.", "Range 3 15 20-4:30:40."},
		{"compact_hyphen_both_lost", "Range 3:15:20-4:30:40.", "Range 3 15 20-4 30 40."},
		{"compact_endash_right_lost", "Range 3:15:20–4:30:40.", "Range 3:15:20–4 30 40."},
		{"compact_emdash_left_lost", "Range 3:15:20—4:30:40.", "Range 3 15 20—4:30:40."},
		{"compact_duration_range_right_lost", "Range 100:02:03-105:04:05.", "Range 100:02:03-105 04 05."},
		{"compact_duration_range_left_lost", "Range 100:02:03-105:04:05.", "Range 100 02 03-105:04:05."},
		{"compact_joined_pm_range_right_lost", "Range 3:15:20pm-4:30:40pm.", "Range 3:15:20pm-4 30 40pm."},
		{"compact_spaced_pm_range_right_lost", "Range 3:15:20 PM–4:30:40 PM.", "Range 3:15:20 PM–4 30 40 PM."},
		{"compact_parens_range_right_lost", "Range (3:15:20-4:30:40).", "Range (3:15:20-4 30 40)."},

		// Compact comma lists
		{"compact_comma_both_lost", "Meet 3:15:20,4:30:40.", "Meet 3 15 20,4 30 40."},
		{"compact_comma_left_lost", "Meet 3:15:20,4:30:40.", "Meet 3 15 20,4:30:40."},
		{"compact_comma_right_lost", "Meet 3:15:20,4:30:40.", "Meet 3:15:20,4 30 40."},
		{"compact_comma_swapped_lost", "Meet 3:15:20,4 30 40.", "Meet 3 15 20,4:30:40."},
		{"compact_comma_three_middle_lost", "Meet 3:15:20,4:30:40,5:45:50.", "Meet 3:15:20,4 30 40,5:45:50."},
		{"compact_comma_joined_pm_right_lost", "Meet 3:15:20pm,4:30:40pm.", "Meet 3:15:20pm,4 30 40pm."},
		{"compact_comma_vs_spaced_narrower", "Meet 3:15:20,4:30:40.", "Meet 3:15:20, 4:30:40."},
		{"compact_comma_mixed_hms_hm_right_lost", "Meet 3:15:20,4:30.", "Meet 3:15:20,4 30."},
		{"compact_comma_mixed_hm_hms_left_lost", "Meet 3:15,4:30:40.", "Meet 3 15,4:30:40."},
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
}

func TestVM13338_HMS_ControlsRatiosIDsAndSelfMatches(t *testing.T) {
	hugeHour := strings.Repeat("9", 40)

	accepts := []struct {
		name string
		a, b string
	}{
		// Self-matches & harmless case/punctuation
		{"self_bare", "3:15:20", "3:15:20"},
		{"self_prose", "Check 3:15:20 in the logs.", "Check 3:15:20 in the logs."},
		{"self_case_and_punct", "Check 3:15:20 in the logs.", "check 3:15:20 in the logs"},
		{"self_duration_100h", "Duration 100:02:03 elapsed.", "Duration 100:02:03 elapsed."},
		{"self_huge_hour_overflow", "Duration " + hugeHour + ":02:03.", "Duration " + hugeHour + ":02:03."},
		{"self_joined_pm", "Check 3:15:20pm.", "Check 3:15:20pm."},
		{"self_joined_dotted_vs_plain_pm", "Check 3:15:20p.m.", "Check 3:15:20pm"},
		{"self_spaced_pm_case", "Check 3:15:05 PM.", "check 3:15:05 pm"},
		{"self_spaced_dotted_vs_plain_pm", "Check 3:15:05 p.m.", "Check 3:15:05 PM"},
		{"self_repeated", "Window 3:15:20 to 3:15:20.", "Window 3:15:20 to 3:15:20."},
		{"self_adjacent", "Slots 3:15:20 4:30:40.", "Slots 3:15:20 4:30:40."},
		{"self_compact_range", "Range 3:15:20-4:30:40.", "Range 3:15:20-4:30:40."},
		{"self_compact_comma", "Meet 3:15:20,4:30:40.", "Meet 3:15:20,4:30:40."},
		{"compact_vs_spaced_hyphen_range", "Range 3:15:20-4:30:40.", "Range 3:15:20 - 4:30:40."},
		{"compact_vs_spaced_endash_range", "Range 3:15:20–4:30:40.", "Range 3:15:20 – 4:30:40."},
		{"compact_vs_spaced_duration_range", "Range 100:02:03-105:04:05.", "Range 100:02:03 - 105:04:05."},
		{"compact_vs_spaced_joined_pm_range", "Range 3:15:20pm-4:30:40pm.", "Range 3:15:20pm - 4:30:40pm."},
		{"compact_vs_spaced_joined_pm_comma", "Meet 3:15:20pm,4:30:40pm.", "Meet 3:15:20pm, 4:30:40pm."},
		{"compact_vs_spaced_parens_range", "Range (3:15:20-4:30:40).", "Range (3:15:20 - 4:30:40)."},

		// Two-part HH:MM controls preserved
		{"two_part_spoken_equiv", "Deploy at 3:15.", "Deploy at three fifteen."},
		{"two_part_spoken_pm_equiv", "Deploy at 3:15 PM", "Deploy at three fifteen PM"},
		{"two_part_compact_range_spaced", "Check 3:15-4:30", "Check 3:15 - 4:30"},

		// Non-timestamp ratios, out-of-range MM/SS, 4-part tuples, IDs, and suffixes stay untagged (no global ':' rule)
		{"ratio_1_2_3", "Ratio 1:2:3", "Ratio 1 2 3"},
		{"ratio_1_02_3", "Ratio 1:02:3", "Ratio 1 02 3"},
		{"ratio_1_2_03", "Ratio 1:2:03", "Ratio 1 2 03"},
		{"out_of_range_mm_60", "Code 3:60:00", "Code 3 60 00"},
		{"out_of_range_ss_60", "Code 3:15:60", "Code 3 15 60"},
		{"four_part_colon_tuple", "Frame 1:02:03:04", "Frame 1 02 03 04"},
		{"id_prefix_letter", "Build v1:02:03", "Build v1 02 03"},
		{"id_prefix_hyphen", "Item req-3:15:20", "Item req-3 15 20"},
		{"id_prefix_v2_hyphen", "Item v2-3:15:20", "Item v2-3 15 20"},
		{"id_suffix_letter", "Tag 3:15:20x", "Tag 3 15 20x"},
		{"id_suffix_ms", "Elapsed 3:15:20ms", "Elapsed 3 15 20ms"},
		{"id_suffix_hyphen_v2", "Build 3:15:20-v2", "Build 3 15 20-v2"},
		{"id_suffix_hyphen_numeric_tail", "Code 3:15:20-12345", "Code 3 15 20-12345"},
		{"unary_minus_not_compact_hms", "Offset -3:15:20", "Offset -3 15 20"},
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

func TestVM13338_HMS_OrdinaryVerifyPreserved(t *testing.T) {
	// Ordinary VerifyTranscript (verify.go) and exactTokens(harden=false) must
	// remain completely untouched by #13338 exact-verifier hardening.
	cases := []struct {
		a, b string
		want VerifyReason
	}{
		{"Check 3:15:20", "Check 3 15 20", VerifyOK},
		{"Check 12:34:56", "Check 12 34:56", VerifyOK},
		{"Check 25:10:05", "Check 25:10 05", VerifyOK},
		{"Check 3:15:20pm", "Check 3:15:20 PM", VerifyMismatch},
		{"Check 3:15:20", "Check three fifteen twenty", VerifyOK},
	}
	for _, tc := range cases {
		if got := VerifyTranscript(tc.a, tc.b); got != tc.want {
			t.Errorf("VerifyTranscript(%q, %q) = %q, want %q", tc.a, tc.b, got, tc.want)
		}
	}
}

func TestVM13338_HMS_AnomalousMeridiemAndHourWidths(t *testing.T) {
	hugeHour := strings.Repeat("9", 40)
	hours := []struct {
		label, val string
	}{
		{"0", "0"},
		{"00", "00"},
		{"4", "4"},
		{"13", "13"},
		{"25", "25"},
		{"100", "100"},
		{"1234", "1234"},
		{"0001", "0001"},
		{"huge40", hugeHour},
	}

	// Standalone matrix: first, second, and both colons missing across hour widths
	// and attached/spaced/dotted meridiem suffixes (both directions).
	standaloneSuffixes := []struct {
		label, val string
	}{
		{"bare", ""},
		{"spaced_PM", " PM"},
		{"joined_pm", "pm"},
		{"spaced_AM", " AM"},
		{"joined_am", "am"},
		{"spaced_p_dot_m", " p.m."},
		{"joined_p_dot_m", "p.m."},
		{"spaced_a_dot_m", " a.m."},
		{"joined_a_dot_m", "a.m."},
	}

	t.Run("standalone_colon_loss", func(t *testing.T) {
		for _, h := range hours {
			for _, suf := range standaloneSuffixes {
				intact := "Check " + h.val + ":30:40" + suf.val
				variants := []struct {
					mode, text string
				}{
					{"mbc", "Check " + h.val + " 30 40" + suf.val},
					{"msc", "Check " + h.val + ":30 40" + suf.val},
					{"mfc", "Check " + h.val + " 30:40" + suf.val},
				}
				for _, v := range variants {
					if got := VerifyExactTranscript(intact, v.text); got != VerifyMismatch {
						t.Errorf("h=%s suf=%s %s fwd: VerifyExactTranscript(%q, %q) = %q, want %q",
							h.label, suf.label, v.mode, intact, v.text, got, VerifyMismatch)
					}
					if got := VerifyExactTranscript(v.text, intact); got != VerifyMismatch {
						t.Errorf("h=%s suf=%s %s rev: VerifyExactTranscript(%q, %q) = %q, want %q",
							h.label, suf.label, v.mode, v.text, intact, got, VerifyMismatch)
					}
				}
			}
		}
	})

	// Ranges and lists matrix (covers review338/check.go and extends to 0/00/13/huge40 and dotted suffixes).
	rangeSeps := []struct {
		label, val string
	}{
		{"comma", ","},
		{"hyphen", "-"},
		{"endash", "–"},
		{"emdash", "—"},
		{"to", " to "},
	}
	rangeSuffixes := []struct {
		label, val string
	}{
		{"bare", ""},
		{"spaced_PM", " PM"},
		{"joined_pm", "pm"},
		{"joined_p_dot_m", "p.m."},
		{"joined_a_dot_m", "a.m."},
	}

	t.Run("range_and_list_colon_loss", func(t *testing.T) {
		for _, sep := range rangeSeps {
			for _, h := range hours {
				for _, suf := range rangeSuffixes {
					prefix := "Check 3:15:20" + suf.val + sep.val
					intact := prefix + h.val + ":30:40" + suf.val
					variants := []struct {
						mode, text string
					}{
						{"right_mbc", prefix + h.val + " 30 40" + suf.val},
						{"right_msc", prefix + h.val + ":30 40" + suf.val},
						{"right_mfc", prefix + h.val + " 30:40" + suf.val},
						{"left_mbc", strings.Replace(intact, "3:15:20", "3 15 20", 1)},
					}
					for _, v := range variants {
						if got := VerifyExactTranscript(intact, v.text); got != VerifyMismatch {
							t.Errorf("sep=%s h=%s suf=%s %s fwd: VerifyExactTranscript(%q, %q) = %q, want %q",
								sep.label, h.label, suf.label, v.mode, intact, v.text, got, VerifyMismatch)
						}
						if got := VerifyExactTranscript(v.text, intact); got != VerifyMismatch {
							t.Errorf("sep=%s h=%s suf=%s %s rev: VerifyExactTranscript(%q, %q) = %q, want %q",
								sep.label, h.label, suf.label, v.mode, v.text, intact, got, VerifyMismatch)
						}
					}
				}
			}
		}
	})

	// Literal identity, CD-04/CD-05 rejection, and no invalid-clock-time aliasing.
	aliasRejects := []struct {
		name string
		a, b string
	}{
		{"cd04_zero_hour_pm", "Check 0:30:40pm", "Check 0:30:40 PM"},
		{"cd04_double_zero_hour_am", "Check 00:30:40am", "Check 00:30:40 AM"},
		{"cd04_13h_pm", "Check 13:30:40pm", "Check 13:30:40 PM"},
		{"cd04_25h_pm", "Check 25:30:40pm", "Check 25:30:40 PM"},
		{"cd04_100h_dotted_pm", "Check 100:30:40p.m.", "Check 100:30:40 p.m."},
		{"cd04_padded_0001_am", "Check 0001:30:40am", "Check 0001:30:40 AM"},
		{"cd04_huge_hour_pm", "Check " + hugeHour + ":30:40pm", "Check " + hugeHour + ":30:40 PM"},
		{"am_vs_pm_zero_hour", "Check 0:30:40am", "Check 0:30:40pm"},
		{"am_vs_pm_25h_dotted", "Check 25:30:40a.m.", "Check 25:30:40p.m."},
		{"am_vs_pm_padded_0001", "Check 0001:30:40am", "Check 0001:30:40pm"},
		{"literal_0_vs_00_pm", "Check 0:30:40pm", "Check 00:30:40pm"},
		{"literal_0001_vs_1_pm", "Check 0001:30:40pm", "Check 1:30:40pm"},
		{"no_alias_13_vs_1_pm", "Check 13:30:40pm", "Check 1:30:40pm"},
		{"no_alias_25pm_vs_bare", "Check 25:30:40pm", "Check 25:30:40"},
		{"cd05_spoken_25h_pm", "Check 25:30:40pm", "Check twenty five thirty forty pm"},
		{"cd05_spoken_zero_hour_pm", "Check 0:30:40pm", "Check zero thirty forty pm"},
		{"sec05_zero_hour_mfc", "Check 0:05:10pm", "Check 0 05:10pm"},
		{"sec05_25h_mfc", "Check 25:05:10pm", "Check 25 05:10pm"},
		{"both_anomalous_range_right_lost", "Check 25:30:40pm-100:30:40pm", "Check 25:30:40pm-100 30 40pm"},
		{"both_anomalous_comma_right_lost", "Check 25:30:40pm,100:30:40pm", "Check 25:30:40pm,100 30 40pm"},
		{"mixed_comma_bridge_anomalous_pm_right_lost", "Check 3:15:20,25:30:40pm", "Check 3:15:20,25 30 40pm"},
	}

	for _, tc := range aliasRejects {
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

	// Self-match and compact-vs-spaced controls for anomalous meridiem forms.
	controls := []struct {
		name string
		a, b string
	}{
		{"self_zero_hour_pm", "Check 0:30:40pm.", "Check 0:30:40pm."},
		{"self_13h_pm", "Check 13:30:40pm.", "Check 13:30:40pm."},
		{"self_25h_pm", "Check 25:30:40pm.", "Check 25:30:40pm."},
		{"self_100h_dotted_pm", "Check 100:30:40p.m.", "Check 100:30:40p.m."},
		{"self_0001_dotted_am", "Check 0001:30:40a.m.", "Check 0001:30:40a.m."},
		{"self_huge_hour_pm", "Check " + hugeHour + ":30:40pm.", "Check " + hugeHour + ":30:40pm."},
		{"compact_vs_spaced_range_anomalous_pm", "Check 3:15:20pm-25:30:40pm.", "Check 3:15:20pm - 25:30:40pm."},
		{"compact_vs_spaced_comma_anomalous_pm", "Check 3:15:20pm,25:30:40pm.", "Check 3:15:20pm, 25:30:40pm."},
		{"compact_vs_spaced_both_anomalous_pm", "Check 25:30:40pm-100:30:40pm.", "Check 25:30:40pm - 100:30:40pm."},
	}

	for _, tc := range controls {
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

func TestVM13338_HMS_LinearScaling(t *testing.T) {
	sizes := []int{500, 2000, 8000, 32000}
	workloads := []struct {
		name  string
		build func(n int) (string, string)
		want  VerifyReason
	}{
		{
			name: "repeated_hms_last_corrupted",
			build: func(n int) (string, string) {
				var a, b strings.Builder
				for i := 0; i < n-1; i++ {
					a.WriteString("3:15:20 ")
					b.WriteString("3:15:20 ")
				}
				a.WriteString("3:15:20")
				b.WriteString("3 15 20")
				return a.String(), b.String()
			},
			want: VerifyMismatch,
		},
		{
			name: "repeated_hms_compact_ranges_last_corrupted",
			build: func(n int) (string, string) {
				var a, b strings.Builder
				for i := 0; i < n-1; i++ {
					a.WriteString("100:02:03-105:04:05 ")
					b.WriteString("100:02:03-105:04:05 ")
				}
				a.WriteString("100:02:03-105:04:05")
				b.WriteString("100:02:03-105 04 05")
				return a.String(), b.String()
			},
			want: VerifyMismatch,
		},
		{
			name: "repeated_hms_comma_lists_last_corrupted",
			build: func(n int) (string, string) {
				var a, b strings.Builder
				for i := 0; i < n-1; i++ {
					a.WriteString("3:15:20,4:30:40 ")
					b.WriteString("3:15:20,4:30:40 ")
				}
				a.WriteString("3:15:20,4:30:40")
				b.WriteString("3:15:20,4 30 40")
				return a.String(), b.String()
			},
			want: VerifyMismatch,
		},
		{
			name: "huge_hour_digits_scaling",
			build: func(n int) (string, string) {
				h := strings.Repeat("9", n)
				return h + ":02:03", h + " 02 03"
			},
			want: VerifyMismatch,
		},
	}

	for _, wl := range workloads {
		t.Run(wl.name, func(t *testing.T) {
			var nsPerOp []float64
			for _, n := range sizes {
				a, b := wl.build(n)
				start := time.Now()
				got := VerifyExactTranscript(a, b)
				dur := time.Since(start)
				if got != wl.want {
					t.Fatalf("n=%d: VerifyExactTranscript = %q, want %q", n, got, wl.want)
				}
				perOp := float64(dur.Nanoseconds()) / float64(n)
				nsPerOp = append(nsPerOp, perOp)
				t.Logf("SCALING workload=%s n=%d dur=%v ns_per_item=%.1f", wl.name, n, dur, perOp)
			}
			// Guard against superlinear blowup (64x n should stay well under 10x ns/item).
			ratio := nsPerOp[len(nsPerOp)-1] / nsPerOp[0]
			if ratio > 10.0 {
				t.Errorf("%s: superlinear scaling detected (ns/item ratio %.2fx over 64x n)", wl.name, ratio)
			}
		})
	}
}
