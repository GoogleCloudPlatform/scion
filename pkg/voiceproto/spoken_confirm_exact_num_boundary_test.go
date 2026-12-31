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

package voiceproto

import (
	"testing"
)

func r2GuardedRangePairs() []sepTracePair {
	return []sepTracePair{
		// review337/range.go rows 19-21, 25-28: compact ranges & lists (mismatches -> 0 frames / 0 windows / 0 sends)
		{
			id: "R2-row19_endash_both_lost", category: "r2_compact_mismatch",
			a: "Check 3:15–4:30", b: "Check 3 15–4 30",
			fromTok: "3:15–4:30", toTok: "3 15–4 30",
		},
		{
			id: "R2-row20_hyphen_both_lost", category: "r2_compact_mismatch",
			a: "Check 3:15-4:30", b: "Check 3 15-4 30",
			fromTok: "3:15-4:30", toTok: "3 15-4 30",
		},
		{
			id: "R2-row21_hyphen_right_lost", category: "r2_compact_mismatch",
			a: "Check 3:15-4:30", b: "Check 3:15-4 30",
			fromTok: "3:15-4:30", toTok: "3:15-4 30",
		},
		{
			id: "R2-row25_endash_right_lost", category: "r2_compact_mismatch",
			a: "Meet 3:15–4:30", b: "Meet 3:15–4 30",
			fromTok: "3:15–4:30", toTok: "3:15–4 30",
		},
		{
			id: "R2-row26_hyphen_left_lost", category: "r2_compact_mismatch",
			a: "Meet 3:15-4:30", b: "Meet 3 15-4:30",
			fromTok: "3:15-4:30", toTok: "3 15-4:30",
		},
		{
			id: "R2-row27_endash_both_lost_spaces", category: "r2_compact_mismatch",
			a: "Meet 3:15–4:30", b: "Meet 3 15 4 30",
			fromTok: "3:15–4:30", toTok: "3 15 4 30",
		},
		{
			id: "R2-row28_comma_both_lost", category: "r2_compact_mismatch",
			a: "Meet 3:15,4:30", b: "Meet 3 15,4 30",
			fromTok: "3:15,4:30", toTok: "3 15,4 30",
		},
		{
			id: "R2-comma_left_lost", category: "r2_compact_mismatch",
			a: "Meet 3:15,4:30", b: "Meet 3 15,4:30",
			fromTok: "3:15,4:30", toTok: "3 15,4:30",
		},
		{
			id: "R2-comma_right_lost", category: "r2_compact_mismatch",
			a: "Meet 3:15,4:30", b: "Meet 3:15,4 30",
			fromTok: "3:15,4:30", toTok: "3:15,4 30",
		},
		{
			id: "R2-changed_value_endash", category: "r2_compact_mismatch",
			a: "Check 3:15–4:30", b: "Check 3:15–4:45",
			fromTok: "3:15–4:30", toTok: "3:15–4:45",
		},
		{
			id: "R2-reversed_hyphen", category: "r2_compact_mismatch",
			a: "Check 3:15-4:30", b: "Check 4:30-3:15",
			fromTok: "3:15-4:30", toTok: "4:30-3:15",
		},
		{
			id: "R2-repeated_second_right_lost", category: "r2_compact_mismatch",
			a: "Slots 3:15–4:30 and 3:15–4:30", b: "Slots 3:15–4:30 and 3:15–4 30",
			fromTok: "and 3:15–4:30", toTok: "and 3:15–4 30",
		},
		{
			id: "R2-row29_narrower_comma_spaced", category: "r2_narrower_mismatch",
			a: "Meet 3:15,4:30", b: "Meet 3:15, 4:30",
			fromTok: "3:15,4:30", toTok: "3:15, 4:30",
		},

		// Spaced controls (rows 30-31) and literal identity -> accepted
		{
			id: "R2-row30_endash_spaced_control", category: "r2_spaced_control",
			a: "Check 3:15–4:30", b: "Check 3:15 – 4:30",
			fromTok: "3:15–4:30", toTok: "3:15 – 4:30",
		},
		{
			id: "R2-row31_hyphen_spaced_control", category: "r2_spaced_control",
			a: "Check 3:15-4:30", b: "Check 3:15 - 4:30",
			fromTok: "3:15-4:30", toTok: "3:15 - 4:30",
		},
		{
			id: "R2-identity_endash", category: "r2_identity_control",
			a: "Check 3:15–4:30", b: "Check 3:15–4:30",
			fromTok: "", toTok: "",
		},
		{
			id: "R2-identity_comma", category: "r2_identity_control",
			a: "Meet 3:15,4:30", b: "Meet 3:15,4:30",
			fromTok: "", toTok: "",
		},

		// Row 23 characterization (HH:MM:SS seconds outside HH:MM scope)
		{
			id: "R2-row23_seconds_char", category: "r2_row23_char",
			a: "Check 3:15:20", b: "Check 3 15 20",
			fromTok: "3:15:20", toTok: "3 15 20",
		},
	}
}

func TestVM13337R2_GuardedCompactRangeMatrix(t *testing.T) {
	for _, p := range r2GuardedRangePairs() {
		t.Run(p.id+"/fwd", func(t *testing.T) {
			row := runOneDirectedSepTrace(t, "exact-chain", p.id, "fwd", p.category, p.a, p.b, p.fromTok, p.toTok)
			if p.category == "r2_compact_mismatch" || p.category == "r2_narrower_mismatch" || p.category == "r2_row23_char" {
				if row.ExactOK || row.ReadbackFrames != 0 || row.WindowsOpened != 0 || row.Dispatched != 0 {
					t.Fatalf("%s/fwd: want exact reject + 0f/0w/0s, got exact=%v f=%d w=%d d=%d",
						p.id, row.ExactOK, row.ReadbackFrames, row.WindowsOpened, row.Dispatched)
				}
			}
		})
		t.Run(p.id+"/rev", func(t *testing.T) {
			row := runOneDirectedSepTrace(t, "exact-chain", p.id, "rev", p.category, p.b, p.a, p.toTok, p.fromTok)
			if p.category == "r2_compact_mismatch" || p.category == "r2_narrower_mismatch" || p.category == "r2_row23_char" {
				if row.ExactOK || row.ReadbackFrames != 0 || row.WindowsOpened != 0 || row.Dispatched != 0 {
					t.Fatalf("%s/rev: want exact reject + 0f/0w/0s, got exact=%v f=%d w=%d d=%d",
						p.id, row.ExactOK, row.ReadbackFrames, row.WindowsOpened, row.Dispatched)
				}
			}
		})
	}
}
