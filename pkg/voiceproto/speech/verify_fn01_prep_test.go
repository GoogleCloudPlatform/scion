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

// Private vm-12722 FN-01 paired-digit year fixture suite (offline -overlay
// only, never in the repo). Characterizes vm-12722-daypart-rehearsal/
// candidate_verify.go (sha256 a09483f9...) with exact_verify.go unchanged
// (sha256 a8967495...) for paired-digit year equivalents (FN-01).
//
// Coverage:
//   - FN-01 anchor & natural paired-digit year variants (1910..1999, 2010..2099)
//   - Pre-existing year & identity regression anchors (FN-02, FN-03, 1900)
//   - Dates & date-adjacent prose (including combined date + day-part time)
//   - Ambiguous two separate numbers (AB-04 "20 26" <-> "2026", commas, "and")
//   - Changed digits & transposed digits negatives (CN-03, CN-04, transpositions)
//   - Identifiers, codes, & issue numbers adjacent/attached to years (FI-08)
//   - Repeated years & swapped positions
//   - Line breaks, malformed raw spellings, & held policy guards
//   - Separately characterized ambiguous product choices (7 axes, 22 pairs)
//     excluded from the pass/fail target set so Design can decide explicitly.
//
// Literal expectations in both directions (never derived dynamically).
// Exact-verifier parity (VerifyExactTranscript on exact_verify.go a8967495)
// is pinned as literals and enforced in every mode.
//
// VM12722_FN01_MODE=characterize (default) records mismatches without failing;
// VM12722_FN01_MODE=target fails on any target-set mismatch (never on undecided
// pairs). Exact-verifier drift fails in every mode.

import (
	"encoding/json"
	"os"
	"sort"
	"testing"
)

type fn01Result struct {
	Group      string `json:"group"`
	ID         string `json:"id"`
	SideA      string `json:"side_a"`
	SideB      string `json:"side_b"`
	WantFwd    bool   `json:"want_forward"`
	WantRev    bool   `json:"want_reverse"`
	Undecided  bool   `json:"undecided"`
	Forward    bool   `json:"forward_accept"`
	Reverse    bool   `json:"reverse_accept"`
	ForwardWhy string `json:"forward_reason"`
	ReverseWhy string `json:"reverse_reason"`
	ClassFwd   string `json:"class_forward"`
	ClassRev   string `json:"class_reverse"`
	ExactWantF bool   `json:"exact_want_forward"`
	ExactWantR bool   `json:"exact_want_reverse"`
	ExactFwd   string `json:"exact_forward"`
	ExactRev   string `json:"exact_reverse"`
	ExactDrift int    `json:"exact_drift"`
	Desc       string `json:"description"`
}

type fn01Pair struct {
	group, id, a, b  string
	wantFwd, wantRev bool
	exactFwd, exactR bool
	desc             string
}

type fn01Snapshot struct {
	Mode              string         `json:"mode"`
	TargetPairs       int            `json:"target_pairs"`
	TargetDirected    int            `json:"target_directed"`
	TargetCounts      map[string]int `json:"target_counts"`
	UndecidedPairs    int            `json:"undecided_pairs"`
	UndecidedDirected int            `json:"undecided_directed"`
	ExactDrifts       int            `json:"exact_drifts"`
	TargetResults     []fn01Result   `json:"target_results"`
	UndecidedRows     []fn01Result   `json:"undecided_results"`
}

func fn01TargetPairs() []fn01Pair {
	return []fn01Pair{
		// 1. Matrix anchor (verbatim from vm-12722-matrix.md).
		{"def", "FN-01", "The release targets 2026 milestones.", "The release targets twenty twenty-six milestones.", true, true, false, false, "matrix12722 FN-01 verbatim"},

		// 2. Identity and pre-existing year normalization anchors (regression guard).
		{"anchor", "AN-01", "The release targets 2026 milestones.", "The release targets 2026 milestones.", true, true, true, true, "identical numeric year"},
		{"anchor", "AN-02", "The release targets twenty twenty-six milestones.", "The release targets twenty twenty-six milestones.", true, true, true, true, "identical spoken paired year"},
		{"anchor", "FN-02", "The release targets 2026 milestones.", "The release targets two thousand twenty-six milestones.", true, true, false, false, "matrix12722 FN-02 verbatim cardinal year"},
		{"anchor", "FN-03", "The release targets 2026 milestones.", "The release targets two thousand and twenty-six milestones.", true, true, false, false, "matrix12722 FN-03 verbatim cardinal+and year"},
		{"anchor", "AN-03", "The archive begins in 1900 today.", "The archive begins in nineteen hundred today.", true, true, true, true, "pre-existing <10..19> hundred fold"},
		{"anchor", "AN-04", "The release targets twenty twenty-six milestones.", "The release targets twenty twenty six milestones.", true, true, true, true, "hyphenated vs unhyphenated spoken paired year"},

		// 3. Natural paired-digit year variants (modern 1910..1999 & 2010..2099).
		{"posvar", "PV-01", "The roadmap targets 2025 milestones.", "The roadmap targets twenty twenty-five milestones.", true, true, false, false, "2025 hyphenated"},
		{"posvar", "PV-02", "The roadmap targets 2020 milestones.", "The roadmap targets twenty twenty milestones.", true, true, false, false, "2020 round decade"},
		{"posvar", "PV-03", "The roadmap targets 2010 milestones.", "The roadmap targets twenty ten milestones.", true, true, false, false, "2010 lower teen bound"},
		{"posvar", "PV-04", "The roadmap targets 2019 milestones.", "The roadmap targets twenty nineteen milestones.", true, true, false, false, "2019 upper teen bound"},
		{"posvar", "PV-05", "The roadmap targets 2030 milestones.", "The roadmap targets twenty thirty milestones.", true, true, false, false, "2030 round decade"},
		{"posvar", "PV-06", "The roadmap targets 2099 milestones.", "The roadmap targets twenty ninety-nine milestones.", true, true, false, false, "2099 upper bound"},
		{"posvar", "PV-07", "The legacy spec dates from 1999 today.", "The legacy spec dates from nineteen ninety-nine today.", true, true, false, false, "1999 hyphenated"},
		{"posvar", "PV-08", "The legacy spec dates from 1984 today.", "The legacy spec dates from nineteen eighty-four today.", true, true, false, false, "1984 hyphenated"},
		{"posvar", "PV-09", "The legacy spec dates from 1910 today.", "The legacy spec dates from nineteen ten today.", true, true, false, false, "1910 lower teen bound"},
		{"posvar", "PV-10", "The legacy spec dates from 1970 today.", "The legacy spec dates from nineteen seventy today.", true, true, false, false, "1970 epoch year"},
		{"posvar", "PV-11", "The release ships in 2026.", "The release ships in twenty twenty-six.", true, true, false, false, "utterance-final with period"},
		{"posvar", "PV-12", "2026 is the target release year.", "Twenty twenty-six is the target release year.", true, true, false, false, "utterance-initial capitalized"},
		{"posvar", "PV-13", "The milestone (2026) is locked.", "The milestone (twenty twenty-six) is locked.", true, true, false, false, "parenthesized year"},
		{"posvar", "PV-14", "The release targets 2026 milestones.", "The release targets twenty twenty six milestones.", true, true, false, false, "unhyphenated twenty twenty six"},
		{"posvar", "PV-15", "The legacy spec dates from 1999 today.", "The legacy spec dates from nineteen ninety nine today.", true, true, false, false, "unhyphenated nineteen ninety nine"},
		{"posvar", "PV-16", "Planned for 2025 and shipped in 2026.", "Planned for twenty twenty-five and shipped in twenty twenty-six.", true, true, false, false, "two distinct years in order"},

		// 4. Dates & date-adjacent prose.
		{"dates", "DT-01", "The release ships on December 30, 2026.", "The release ships on December 30, twenty twenty-six.", true, true, false, false, "Month DD, YYYY standalone year"},
		{"dates", "DT-02", "The conference runs in March 2026.", "The conference runs in March twenty twenty-six.", true, true, false, false, "Month YYYY"},
		{"dates", "DT-03", "The audit covers Q4 2026 deliverables.", "The audit covers Q4 twenty twenty-six deliverables.", true, true, false, false, "Quarter + year"},
		{"dates", "DT-04", "Since January 1999 the format has been frozen.", "Since January nineteen ninety-nine the format has been frozen.", true, true, false, false, "Historical Month YYYY"},
		{"dates", "DT-05", "The freeze starts on July 4, 2026 at 3 PM.", "The freeze starts on July 4, twenty twenty-six at three in the afternoon.", true, true, false, false, "date year composed with day-part time"},
		{"dates", "DT-06", "The release ships on December 30, 2026.", "The release ships on December 30, twenty twenty-five.", false, false, false, false, "date with changed year"},
		{"dates", "DT-07", "The release ships on December 30, 2026.", "The release ships on December 29, twenty twenty-six.", false, false, false, false, "date with changed day"},
		{"dates", "DT-08", "Release cut is scheduled for 2026-12-29 on main.", "Release cut is scheduled for twenty twenty-six-12-29 on main.", false, false, false, false, "ISO date hyphen-attached year"},

		// 5. Ambiguous two separate numbers (digit-pair & delimited spoken-pair negatives).
		{"separate_nums", "AB-04", "Tickets 20 26 passed verification on the staging cluster today.", "Tickets 2026 passed verification on the staging cluster today.", false, false, false, false, "fp05 AB-04 verbatim: 20 26 <-> 2026"},
		{"separate_nums", "SN-01", "The release targets 20 26 milestones.", "The release targets 2026 milestones.", false, false, false, false, "spaced digits 20 26 <-> 2026 in FN-01 frame"},
		{"separate_nums", "SN-02", "The release targets 20, 26 milestones.", "The release targets 2026 milestones.", false, false, false, false, "comma-separated digits 20, 26 <-> 2026"},
		{"separate_nums", "SN-03", "The release targets twenty, twenty-six milestones.", "The release targets 2026 milestones.", false, false, false, false, "comma-separated spoken twenty, twenty-six <-> 2026"},
		{"separate_nums", "SN-04", "The release targets 20 and 26 milestones.", "The release targets 2026 milestones.", false, false, false, false, "20 and 26 <-> 2026"},
		{"separate_nums", "SN-05", "The release targets twenty and twenty-six milestones.", "The release targets 2026 milestones.", false, false, false, false, "twenty and twenty-six <-> 2026"},
		{"separate_nums", "SN-06", "Batch 19 99 passed verification today.", "Batch 1999 passed verification today.", false, false, false, false, "spaced digits 19 99 <-> 1999"},

		// 6. Changed digits & transposed digits negatives (including CN-03, CN-04 verbatim).
		{"changed_digits", "CN-03", "The roadmap targets 2026 for the stable release across all of the supported platforms today", "The roadmap targets 2025 for the stable release across all of the supported platforms today", false, false, false, false, "matrix12722 CN-03 verbatim"},
		{"changed_digits", "CN-04", "The roadmap targets 2026 for the stable release across all of the supported platforms today", "The roadmap targets twenty twenty-five for the stable release across all of the supported platforms today", false, false, false, false, "matrix12722 CN-04 verbatim"},
		{"changed_digits", "CD-01", "The release targets 2026 milestones.", "The release targets twenty twenty-seven milestones.", false, false, false, false, "ones digit changed 2026->2027"},
		{"changed_digits", "CD-02", "The release targets 2026 milestones.", "The release targets twenty thirty-six milestones.", false, false, false, false, "tens digit changed 2026->2036"},
		{"changed_digits", "CD-03", "The release targets 2026 milestones.", "The release targets nineteen twenty-six milestones.", false, false, false, false, "century changed 2026->1926"},
		{"changed_digits", "CD-04", "The release targets 2026 milestones.", "The release targets twenty sixty-two milestones.", false, false, false, false, "transposed last two digits 2026->2062"},
		{"changed_digits", "CD-05", "The release targets 1984 milestones.", "The release targets nineteen forty-eight milestones.", false, false, false, false, "transposed last two digits 1984->1948"},
		{"changed_digits", "CD-06", "The release targets 1984 milestones.", "The release targets eighteen ninety-four milestones.", false, false, false, false, "transposed inner digits 1984->1894"},
		{"changed_digits", "CD-07", "The release targets 2016 milestones.", "The release targets twenty sixty milestones.", false, false, false, false, "teen vs tens confusion 2016->2060"},
		{"changed_digits", "CD-08", "The release targets 2026 milestones.", "The release targets twenty-six milestones.", false, false, false, false, "dropped century 2026->26"},
		{"changed_digits", "CD-09", "The release targets 2026 milestones.", "The release targets twenty milestones.", false, false, false, false, "dropped year pair 2026->20"},
		{"changed_digits", "CD-10", "The release targets 20260 milestones.", "The release targets twenty twenty-six milestones.", false, false, false, false, "extra trailing digit 20260->2026"},

		// 7. Identifiers, codes, and issue numbers adjacent/attached to years.
		{"identifiers", "ID-01", "See #12698 for the 2026 rollout plan.", "See #12698 for the twenty twenty-six rollout plan.", true, true, false, false, "intact issue #12698 adjacent to standalone 2026"},
		{"identifiers", "ID-02", "Tracked in ptone/scion#12698 for 2026.", "Tracked in ptone/scion#12698 for twenty twenty-six.", true, true, false, false, "intact repo-qualified issue adjacent to standalone 2026"},
		{"identifiers", "ID-03", "Release tag v2.4.0 ships in 2026.", "Release tag v2.4.0 ships in twenty twenty-six.", true, true, false, false, "intact semver code adjacent to standalone 2026"},
		{"identifiers", "ID-04", "Issue #2026 is blocked on CI.", "Issue #twenty twenty-six is blocked on CI.", false, false, false, false, "hash-attached #2026 prefix"},
		{"identifiers", "ID-05", "Issue #2026 is blocked on CI.", "Issue twenty twenty-six is blocked on CI.", false, false, false, false, "hash-attached #2026 vs bare spoken"},
		{"identifiers", "ID-06", "Ticket ENG-2026 is ready for review.", "Ticket ENG-twenty twenty-six is ready for review.", false, false, false, false, "hyphen-attached code ENG-2026"},
		{"identifiers", "ID-07", "Artifact build_2026 failed checks.", "Artifact build_twenty twenty-six failed checks.", false, false, false, false, "underscore-attached build_2026"},
		{"identifiers", "ID-08", "Branch release/2026 is frozen.", "Branch release/twenty twenty-six is frozen.", false, false, false, false, "slash-attached release/2026"},
		{"identifiers", "ID-09", "Tag 2026-rc1 is ready.", "Tag twenty twenty-six-rc1 is ready.", false, false, false, false, "suffix-attached 2026-rc1"},
		{"identifiers", "ID-10", "See #12698 for the 2026 rollout plan.", "See #12689 for the twenty twenty-six rollout plan.", false, false, false, false, "transposed adjacent issue #12698->#12689"},
		{"identifiers", "FI-08", "Check #1234 before merging.", "Check twelve thirty-four before merging.", false, false, false, false, "matrix12722 FI-08 verbatim (held for FI-* slice)"},

		// 8. Repeated years & swapped positions.
		{"repeated_swapped", "RS-01", "Compare 2025 with 2026 and 2025 again.", "Compare twenty twenty-five with twenty twenty-six and twenty twenty-five again.", true, true, false, false, "repeated years in exact order"},
		{"repeated_swapped", "RS-02", "Both 2026 and 2026 targets are green.", "Both twenty twenty-six and twenty twenty-six targets are green.", true, true, false, false, "duplicate year in order"},
		{"repeated_swapped", "RS-03", "Planned for 2025 and shipped in 2026.", "Planned for twenty twenty-six and shipped in twenty twenty-five.", false, false, false, false, "swapped two years 2025/2026"},
		{"repeated_swapped", "RS-04", "Compare 1999 with 2026 on main.", "Compare twenty twenty-six with nineteen ninety-nine on main.", false, false, false, false, "swapped centuries 1999/2026"},
		{"repeated_swapped", "RS-05", "Compare 2025 with 2026 and 2025 again.", "Compare twenty twenty-five with twenty twenty-five and twenty twenty-six again.", false, false, false, false, "swapped trailing repeated years"},
		{"repeated_swapped", "RS-06", "Compare 2025 with 2026 on main.", "Compare twenty twenty-five with twenty twenty-five on main.", false, false, false, false, "duplicated year replacing second year"},

		// 9. Line breaks, malformed spellings, and held policy guards.
		{"boundary_held", "BH-01", "The release targets 2026 milestones.", "The release targets twenty\ntwenty-six milestones.", false, false, false, false, "LF between century and year pair"},
		{"boundary_held", "BH-02", "The release targets 2026 milestones.", "The release targets twenty\r\ntwenty-six milestones.", false, false, false, false, "CRLF between century and year pair"},
		{"boundary_held", "BH-03", "The release targets 2026 milestones.", "The release targets twenty twenty\nsix milestones.", false, false, false, false, "LF inside second pair"},
		{"boundary_held", "BH-04", "The release targets 2026 milestones.", "The release targets twen.ty twenty-six milestones.", false, false, false, false, "internal dot breaks raw spelling"},
		{"boundary_held", "BH-05", "The release cannot ship in 2026.", "The release can not ship in twenty twenty-six.", false, false, false, false, "spaced can not held adjacent to year"},
		{"boundary_held", "BH-06", "The release targets 02026 milestones.", "The release targets twenty twenty-six milestones.", false, false, false, false, "zero-padded 02026 rejected"},
		{"boundary_held", "BH-07", "The release targets 2026.0 milestones.", "The release targets twenty twenty-six milestones.", false, false, false, false, "decimal 2026.0 rejected"},
	}
}

// fn01UndecidedPairs characterizes ambiguous product choices separately from
// the pass/fail target set. They are never scored as TA/TR/FA/FR in target
// mode; only exact-verifier parity is asserted.
func fn01UndecidedPairs() []fn01Pair {
	return []fn01Pair{
		// Axis 1: Spoken paired year vs two separate digit numbers ("20 26").
		// On a09483f9, foldNumbers folds "twenty twenty-six" -> ["20","26"], so
		// all four currently ACCEPT in both VerifyTranscript and VerifyExactTranscript.
		// Unconditionally folding "twenty twenty-six" -> "2026" will FLIP these to REJECT.
		{"undecided_two_num_collision", "UD-01", "Tickets 20 26 passed verification on the staging cluster today.", "Tickets twenty twenty-six passed verification on the staging cluster today.", false, false, true, true, "20 26 vs twenty twenty-six (currently ACCEPT on a09483f9)"},
		{"undecided_two_num_collision", "UD-02", "Tickets 20 26 passed verification on the staging cluster today.", "Tickets twenty twenty six passed verification on the staging cluster today.", false, false, true, true, "20 26 vs twenty twenty six (currently ACCEPT on a09483f9)"},
		{"undecided_two_num_collision", "UD-03", "The release targets 20 26 milestones.", "The release targets twenty twenty-six milestones.", false, false, true, true, "FN-01 frame: 20 26 vs twenty twenty-six"},
		{"undecided_two_num_collision", "UD-04", "The release targets 20 26 milestones.", "The release targets twenty twenty six milestones.", false, false, true, true, "FN-01 frame: 20 26 vs twenty twenty six"},

		// Axis 2: Century / year range bounds outside 1910..1999 & 2010..2099.
		{"undecided_century_bounds", "UD-05", "The treaty was signed in 1865.", "The treaty was signed in eighteen sixty-five.", false, false, false, false, "1800s historical year 1865"},
		{"undecided_century_bounds", "UD-06", "The document dates from 1776.", "The document dates from seventeen seventy-six.", false, false, false, false, "1700s historical year 1776"},
		{"undecided_century_bounds", "UD-07", "The archive cites 1492.", "The archive cites fourteen ninety-two.", false, false, false, false, "1400s historical year 1492"},
		{"undecided_century_bounds", "UD-08", "The projection runs to 2125.", "The projection runs to twenty-one twenty-five.", false, false, false, false, "2100s future year 2125"},
		{"undecided_century_bounds", "UD-09", "The batch count is 1150.", "The batch count is eleven fifty.", false, false, false, false, "1150 (collides with 11:50 / price / count)"},

		// Axis 3: Spoken "oh" / "o" single-digit years (1901..1909, 2001..2009).
		{"undecided_oh_years", "UD-10", "The spec shipped in 2005.", "The spec shipped in twenty oh five.", false, false, false, false, "2005 <-> twenty oh five"},
		{"undecided_oh_years", "UD-11", "The archive starts in 1908.", "The archive starts in nineteen oh eight.", false, false, false, false, "1908 <-> nineteen oh eight"},
		{"undecided_oh_years", "UD-12", "The spec shipped in 2009.", "The spec shipped in twenty o nine.", false, false, false, false, "2009 <-> twenty o nine"},

		// Axis 4: "twenty hundred" <-> 2000 (compare pre-existing "nineteen hundred" <-> 1900).
		{"undecided_twenty_hundred", "UD-13", "The epoch rolled over in 2000.", "The epoch rolled over in twenty hundred.", false, false, false, false, "2000 <-> twenty hundred"},

		// Axis 5: Mixed digit + spoken pairs.
		{"undecided_mixed_form", "UD-14", "The release targets 2026 milestones.", "The release targets 20 twenty-six milestones.", false, false, false, false, "mixed digit century + spoken year"},
		{"undecided_mixed_form", "UD-15", "The release targets 2026 milestones.", "The release targets twenty 26 milestones.", false, false, false, false, "mixed spoken century + digit year"},

		// Axis 6: Transitivity between paired-digit (FN-01) and cardinal (FN-02/FN-03).
		{"undecided_transitivity", "UD-16", "The release targets twenty twenty-six milestones.", "The release targets two thousand twenty-six milestones.", false, false, false, false, "FN-01 <-> FN-02 transitivity"},
		{"undecided_transitivity", "UD-17", "The release targets twenty twenty-six milestones.", "The release targets two thousand and twenty-six milestones.", false, false, false, false, "FN-01 <-> FN-03 transitivity"},

		// Axis 7: Comma-grouped quantity, non-year context (port/currency), year range, decade plural.
		{"undecided_non_year_context", "UD-18", "Processed 2,026 rows cleanly.", "Processed twenty twenty-six rows cleanly.", false, false, false, false, "comma-grouped quantity 2,026"},
		{"undecided_non_year_context", "UD-19", "Listen on port 2026 locally.", "Listen on port twenty twenty-six locally.", false, false, false, false, "port number in year range"},
		{"undecided_non_year_context", "UD-20", "The cost is $2026 total.", "The cost is $twenty twenty-six total.", false, false, false, false, "currency-prefixed $2026"},
		{"undecided_non_year_context", "UD-21", "The budget covers 2025-2026 milestones.", "The budget covers twenty twenty-five to twenty twenty-six milestones.", false, false, false, false, "year range (overlaps deferred FN-11)"},
		{"undecided_non_year_context", "UD-22", "The system dates from the 1990s.", "The system dates from the nineteen nineties.", false, false, false, false, "decade plural 1990s <-> nineteen nineties"},
	}
}

func fn01Class(want, got bool) string {
	switch {
	case want && got:
		return "TA"
	case !want && !got:
		return "TR"
	case !want && got:
		return "FA"
	default:
		return "FR"
	}
}

func evalFN01Pair(t *testing.T, p fn01Pair, undecided bool) fn01Result {
	t.Helper()
	fwd := VerifyTranscript(p.a, p.b)
	rev := VerifyTranscript(p.b, p.a)
	exF := VerifyExactTranscript(p.a, p.b)
	exR := VerifyExactTranscript(p.b, p.a)
	r := fn01Result{
		Group:      p.group,
		ID:         p.id,
		SideA:      p.a,
		SideB:      p.b,
		WantFwd:    p.wantFwd,
		WantRev:    p.wantRev,
		Undecided:  undecided,
		Forward:    fwd == VerifyOK,
		Reverse:    rev == VerifyOK,
		ForwardWhy: string(fwd),
		ReverseWhy: string(rev),
		ExactWantF: p.exactFwd,
		ExactWantR: p.exactR,
		ExactFwd:   string(exF),
		ExactRev:   string(exR),
		Desc:       p.desc,
	}
	if undecided {
		r.ClassFwd = "UNDECIDED"
		r.ClassRev = "UNDECIDED"
	} else {
		r.ClassFwd = fn01Class(p.wantFwd, r.Forward)
		r.ClassRev = fn01Class(p.wantRev, r.Reverse)
	}
	if (exF == VerifyOK) != p.exactFwd {
		r.ExactDrift++
	}
	if (exR == VerifyOK) != p.exactR {
		r.ExactDrift++
	}
	return r
}

func TestFN01Prep_Controls(t *testing.T) {
	mode := os.Getenv("VM12722_FN01_MODE")
	if mode == "" {
		mode = "characterize"
	}
	targetPairs := fn01TargetPairs()
	undecidedPairs := fn01UndecidedPairs()

	seen := map[string]bool{}
	var targetResults []fn01Result
	var undecidedResults []fn01Result
	counts := map[string]int{"TA": 0, "TR": 0, "FA": 0, "FR": 0}
	group := map[string]map[string]int{}
	drifts, exactOK := 0, 0

	for _, p := range targetPairs {
		if seen[p.id] {
			t.Fatalf("duplicate id %s", p.id)
		}
		seen[p.id] = true
		r := evalFN01Pair(t, p, false)
		if r.ExactFwd == "" {
			exactOK++
		}
		if r.ExactRev == "" {
			exactOK++
		}
		if r.ExactDrift > 0 {
			drifts += r.ExactDrift
			t.Errorf("%s: exact drift %d (exact fwd=%q rev=%q, pinned fwd=%t rev=%t)",
				p.id, r.ExactDrift, r.ExactFwd, r.ExactRev, p.exactFwd, p.exactR)
		}
		for _, c := range []string{r.ClassFwd, r.ClassRev} {
			counts[c]++
			if group[p.group] == nil {
				group[p.group] = map[string]int{}
			}
			group[p.group][c]++
		}
		if mode == "target" && (r.Forward != p.wantFwd || r.Reverse != p.wantRev) {
			t.Errorf("%s: %q <-> %q: got fwd=%t rev=%t, want fwd=%t rev=%t (%s)",
				p.id, p.a, p.b, r.Forward, r.Reverse, p.wantFwd, p.wantRev, p.desc)
		}
		t.Logf("fn01 %s %s want=%t/%t got=%t/%t class=%s/%s why=%q/%q exact=%q/%q %q <-> %q",
			p.group, p.id, p.wantFwd, p.wantRev, r.Forward, r.Reverse, r.ClassFwd, r.ClassRev,
			r.ForwardWhy, r.ReverseWhy, r.ExactFwd, r.ExactRev, p.a, p.b)
		targetResults = append(targetResults, r)
	}

	undecidedExactOK := 0
	undecidedOrdOK := 0
	for _, p := range undecidedPairs {
		if seen[p.id] {
			t.Fatalf("duplicate id %s", p.id)
		}
		seen[p.id] = true
		r := evalFN01Pair(t, p, true)
		if r.Forward {
			undecidedOrdOK++
		}
		if r.Reverse {
			undecidedOrdOK++
		}
		if r.ExactFwd == "" {
			undecidedExactOK++
		}
		if r.ExactRev == "" {
			undecidedExactOK++
		}
		if r.ExactDrift > 0 {
			drifts += r.ExactDrift
			t.Errorf("%s: exact drift %d (exact fwd=%q rev=%q, pinned fwd=%t rev=%t)",
				p.id, r.ExactDrift, r.ExactFwd, r.ExactRev, p.exactFwd, p.exactR)
		}
		t.Logf("undecided %s %s got=%t/%t why=%q/%q exact=%q/%q %q <-> %q",
			p.group, p.id, r.Forward, r.Reverse, r.ForwardWhy, r.ReverseWhy, r.ExactFwd, r.ExactRev, p.a, p.b)
		undecidedResults = append(undecidedResults, r)
	}

	var names []string
	for g := range group {
		names = append(names, g)
	}
	sort.Strings(names)
	for _, g := range names {
		c := group[g]
		t.Logf("GROUP %s TA=%d TR=%d FA=%d FR=%d", g, c["TA"], c["TR"], c["FA"], c["FR"])
	}
	t.Logf("SUMMARY fn01 (%s): target_pairs=%d target_directed=%d TA=%d TR=%d FA=%d FR=%d exact_evals=%d exact_accepts=%d undecided_pairs=%d undecided_directed=%d undecided_ord_accepts=%d undecided_exact_accepts=%d exact_drifts=%d",
		mode, len(targetPairs), 2*len(targetPairs), counts["TA"], counts["TR"], counts["FA"], counts["FR"],
		2*len(targetPairs), exactOK, len(undecidedPairs), 2*len(undecidedPairs), undecidedOrdOK, undecidedExactOK, drifts)

	if out := os.Getenv("VM12722_FN01_OUT"); out != "" {
		snap := fn01Snapshot{
			Mode:              mode,
			TargetPairs:       len(targetPairs),
			TargetDirected:    2 * len(targetPairs),
			TargetCounts:      counts,
			UndecidedPairs:    len(undecidedPairs),
			UndecidedDirected: 2 * len(undecidedPairs),
			ExactDrifts:       drifts,
			TargetResults:     targetResults,
			UndecidedRows:     undecidedResults,
		}
		b, err := json.MarshalIndent(snap, "", "  ")
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		if err := os.WriteFile(out, append(b, '\n'), 0o644); err != nil {
			t.Fatalf("write %s: %v", out, err)
		}
	}
}
