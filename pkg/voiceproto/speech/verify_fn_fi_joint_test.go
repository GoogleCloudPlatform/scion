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

// Private vm-12722 joint FN-01 (paired-digit years) + FI (explicit-marker
// issue numbers) fixture suite (offline -overlay only, never in the repo).
//
// Exercises the interaction boundary between:
//   - FN-01 paired-year R2 (3d31d374 / 73130df6)
//   - FI-01/03/04/05/06/07/09 explicit-marker issue numbers (ready for FI R3)
//   - exact_verify.go untouched (a8967495): 0 exact drift enforced in every mode
//
// Coverage (94 target pairs / 188 directed evals + 12 ambiguous probes / 24
// directed evals = 106 pairs / 212 directed evals):
//   - anchor (6): identical joint utterances & pre-existing 2026 anchors
//   - issue_2026 (8): #2026 vs number/hash/issue/digit-by-digit & issue/PR #2026
//   - repo_2026 (16): acme/router#2026 spoken forms + @/#/,/LF/CRLF boundaries
//     + NUM-16 & paired-year cross-collisions
//   - year_clock_2026 (12): standalone 2026 & clock 20:26 (colon required;
//     2026 vs 20:26 rejected; non-transitivity)
//   - cross_collision (18): #2026 vs twenty twenty-six / 2026 / 20:26 / markers
//     / swapped symbols; bare 2026 & 20:26 vs spoken issue markers
//   - swapped_repeated (18): "#2026 in 2026 at 20:26" in-order joint positives
//     and swapped/dropped/duplicated negatives
//   - currency_2026 (16): "$2026", "$ 2026", "2026 dollars" alongside #2026
//     and 2026 (both intact-currency positives and exclusion/swap negatives)
//   - ambiguous (12): separately characterized product-choice probes excluded
//     from target pass/fail assertions (single-segment repo#2026, delimiter
//     before spoken marker on owner/repo, adjacent #2026 2026 / 2026 20:26)
//
// Literal expectations in both directions (never derived dynamically).
//
// VM12722_JOINT_MODE=characterize (default) records mismatches without failing;
// VM12722_JOINT_MODE=target fails on any target-set mismatch (never on
// ambiguous probes). Exact-verifier drift fails in every mode.

import (
	"encoding/json"
	"os"
	"sort"
	"testing"
)

type jointResult struct {
	Group      string `json:"group"`
	ID         string `json:"id"`
	SideA      string `json:"side_a"`
	SideB      string `json:"side_b"`
	WantFwd    bool   `json:"want_forward"`
	WantRev    bool   `json:"want_reverse"`
	Ambiguous  bool   `json:"ambiguous"`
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

type jointPair struct {
	group, id, a, b  string
	wantFwd, wantRev bool
	exactFwd, exactR bool
	desc             string
}

type jointSnapshot struct {
	Mode              string         `json:"mode"`
	TargetPairs       int            `json:"target_pairs"`
	TargetDirected    int            `json:"target_directed"`
	TargetCounts      map[string]int `json:"target_counts"`
	AmbiguousPairs    int            `json:"ambiguous_pairs"`
	AmbiguousDirected int            `json:"ambiguous_directed"`
	ExactDrifts       int            `json:"exact_drifts"`
	TargetResults     []jointResult  `json:"target_results"`
	AmbiguousResults  []jointResult  `json:"ambiguous_results"`
}

func jointTargetPairs() []jointPair {
	return []jointPair{
		// 1. Anchors: identities and pre-existing 2026 normalization anchors (6 pairs).
		{"anchor", "JA-01", "Fix #2026 in 2026 at 20:26.", "Fix #2026 in 2026 at 20:26.", true, true, true, true, "identical joint #2026 + 2026 + 20:26"},
		{"anchor", "JA-02", "Fix acme/router#2026 in 2026 at 20:26.", "Fix acme/router#2026 in 2026 at 20:26.", true, true, true, true, "identical joint acme/router#2026 + 2026 + 20:26"},
		{"anchor", "JA-03", "The release targets 2026 milestones.", "The release targets two thousand twenty-six milestones.", true, true, false, false, "pre-existing FN-02 cardinal 2026 anchor"},
		{"anchor", "JA-04", "The release targets 2026 milestones.", "The release targets two thousand and twenty-six milestones.", true, true, false, false, "pre-existing FN-03 cardinal+and 2026 anchor"},
		{"anchor", "JA-05", "The release targets twenty twenty-six milestones.", "The release targets twenty twenty six milestones.", true, true, true, true, "hyphenated vs unhyphenated spoken twenty twenty-six"},
		{"anchor", "JA-06", "Issue #2026 costs $2026 in 2026.", "Issue #2026 costs $2026 in 2026.", true, true, true, true, "identical joint #2026 + $2026 + 2026"},

		// 2. Issue #2026 vs explicit spoken markers (8 pairs).
		{"issue_2026", "JI-01", "See #2026 for details.", "See number 2026 for details.", true, true, false, false, "#2026 <-> number 2026"},
		{"issue_2026", "JI-02", "See #2026 for details.", "See hash 2026 for details.", true, true, false, false, "#2026 <-> hash 2026"},
		{"issue_2026", "JI-03", "See #2026 for details.", "See issue 2026 for details.", true, true, false, false, "#2026 <-> issue 2026"},
		{"issue_2026", "JI-04", "See #2026 for details.", "See number two zero two six for details.", true, true, false, false, "#2026 <-> number two zero two six (digit-by-digit)"},
		{"issue_2026", "JI-05", "See issue #2026 for details.", "See issue number 2026 for details.", true, true, false, false, "issue #2026 <-> issue number 2026"},
		{"issue_2026", "JI-06", "See issue #2026 for details.", "See issue number two zero two six for details.", true, true, false, false, "issue #2026 <-> issue number two zero two six"},
		{"issue_2026", "JI-07", "See issue #2026 for details.", "See issue 2026 for details.", true, true, false, false, "issue #2026 <-> issue 2026"},
		{"issue_2026", "JI-08", "See PR #2026 for details.", "See PR number 2026 for details.", true, true, false, false, "PR #2026 <-> PR number 2026"},

		// 3. Repo-qualified acme/router#2026 spoken forms & boundary rejections (16 pairs).
		{"repo_2026", "JR-01", "Tracked in acme/router#2026 for review.", "Tracked in acme router number 2026 for review.", true, true, false, false, "acme/router#2026 <-> acme router number 2026"},
		{"repo_2026", "JR-02", "Tracked in acme/router#2026 for review.", "Tracked in acme router hash 2026 for review.", true, true, false, false, "acme/router#2026 <-> acme router hash 2026"},
		{"repo_2026", "JR-03", "Tracked in acme/router#2026 for review.", "Tracked in acme router issue 2026 for review.", true, true, false, false, "acme/router#2026 <-> acme router issue 2026"},
		{"repo_2026", "JR-04", "Tracked in acme/router#2026 for review.", "Tracked in acme router number two zero two six for review.", true, true, false, false, "acme/router#2026 <-> acme router number two zero two six"},
		{"repo_2026", "JR-05", "Tracked in acme/router#2026 for review.", "Tracked in acme router 2026 for review.", true, true, false, false, "acme/router#2026 <-> acme router 2026 (narrow AM-25/PC-R4)"},
		{"repo_2026", "JR-06", "Tracked in acme/router#2026 for review.", "Tracked in acme router @2026 for review.", false, false, false, false, "boundary rejection: swapped @ before 2026"},
		{"repo_2026", "JR-07", "Tracked in acme/router#2026 for review.", "Tracked in acme router #2026 for review.", false, false, false, false, "boundary rejection: bare # after unstructured owner repo"},
		{"repo_2026", "JR-08", "Tracked in acme/router#2026 for review.", "Tracked in acme router, 2026 for review.", false, false, false, false, "boundary rejection: comma before bare 2026"},
		{"repo_2026", "JR-09", "Tracked in acme/router#2026 for review.", "Tracked in acme router\n2026 for review.", false, false, false, false, "boundary rejection: LF before bare 2026"},
		{"repo_2026", "JR-10", "Tracked in acme/router#2026 for review.", "Tracked in acme router\r\n2026 for review.", false, false, false, false, "boundary rejection: CRLF before bare 2026"},
		{"repo_2026", "JR-11", "Tracked in acme/router#2026 for review.", "Tracked in acme router number, 2026 for review.", false, false, false, false, "boundary rejection: comma between number and 2026"},
		{"repo_2026", "JR-12", "Tracked in acme/router#2026 for review.", "Tracked in acme router number\n2026 for review.", false, false, false, false, "boundary rejection: LF between number and 2026"},
		{"repo_2026", "JR-13", "Tracked in acme/router#2026 for review.", "Tracked in acme router number\r\n2026 for review.", false, false, false, false, "boundary rejection: CRLF between number and 2026"},
		{"repo_2026", "JR-14", "Tracked in acme/router#2026 for review.", "Tracked in acme/router 2026 for review.", false, false, false, false, "boundary rejection: NUM-16 slash retained without #"},
		{"repo_2026", "JR-15", "Tracked in acme/router#2026 for review.", "Tracked in acme router twenty twenty-six for review.", false, false, false, false, "cross-collision: acme/router#2026 vs spoken paired year"},
		{"repo_2026", "JR-16", "Tracked in repo#2026 for review.", "Tracked in repo twenty twenty-six for review.", false, false, false, false, "cross-collision: single-segment repo#2026 vs spoken paired year"},

		// 4. Standalone year 2026 & clock time 20:26 (12 pairs).
		{"year_clock_2026", "JY-01", "The release ships in 2026.", "The release ships in twenty twenty-six.", true, true, false, false, "standalone 2026 <-> twenty twenty-six"},
		{"year_clock_2026", "JY-02", "The release ships in 2026.", "The release ships in twenty twenty six.", true, true, false, false, "standalone 2026 <-> twenty twenty six"},
		{"year_clock_2026", "JY-03", "The window opens at 20:26.", "The window opens at twenty twenty-six.", true, true, true, true, "clock 20:26 <-> twenty twenty-six"},
		{"year_clock_2026", "JY-04", "The window opens at 20:26.", "The window opens at twenty twenty six.", true, true, true, true, "clock 20:26 <-> twenty twenty six"},
		{"year_clock_2026", "JY-05", "The window opens at 20:26 EST.", "The window opens at twenty twenty-six EST.", true, true, true, true, "clock 20:26 EST <-> twenty twenty-six EST"},
		{"year_clock_2026", "JY-06", "The window opens at 20:26.", "The window opens at 2026.", false, false, false, false, "clock 20:26 vs standalone year 2026 rejected"},
		{"year_clock_2026", "JY-07", "The window opens at 20:26.", "The window opens at 20 26.", false, false, false, false, "clock 20:26 requires colon (20 26 rejected in ordinary and exact)"},
		{"year_clock_2026", "JY-08", "The release ships in 2026.", "The release ships in 20 26.", false, false, false, false, "standalone 2026 vs space-split 20 26 rejected"},
		{"year_clock_2026", "JY-09", "The release ships in 20 26.", "The release ships in twenty twenty-six.", false, false, false, false, "space-split 20 26 vs twenty twenty-six rejected in ordinary and exact"},
		{"year_clock_2026", "JY-10", "The window opens at 20:26.", "The window opens at 20:25.", false, false, false, false, "clock changed minute 20:26 -> 20:25"},
		{"year_clock_2026", "JY-11", "The window opens at 20:26.", "The window opens at 19:26.", false, false, false, false, "clock changed hour 20:26 -> 19:26"},
		{"year_clock_2026", "JY-12", "The release ships in twenty twenty-six.", "The release ships in two thousand twenty-six.", false, false, false, false, "paired year vs cardinal non-transitivity rejected"},

		// 5. Cross-collisions around #2026, 2026, 20:26, and spoken markers (18 pairs).
		{"cross_collision", "JX-01", "Check #2026 before merging.", "Check twenty twenty-six before merging.", false, false, false, false, "#2026 vs twenty twenty-six rejected"},
		{"cross_collision", "JX-02", "Check #2026 before merging.", "Check twenty twenty six before merging.", false, false, false, false, "#2026 vs twenty twenty six rejected"},
		{"cross_collision", "JX-03", "Check #2026 before merging.", "Check 2026 before merging.", false, false, false, false, "#2026 vs bare 2026 rejected"},
		{"cross_collision", "JX-04", "Check #2026 before merging.", "Check 20:26 before merging.", false, false, false, false, "#2026 vs clock 20:26 rejected"},
		{"cross_collision", "JX-05", "Check #2026 before merging.", "Check number twenty twenty-six before merging.", false, false, false, false, "#2026 vs number + paired year rejected"},
		{"cross_collision", "JX-06", "Check #2026 before merging.", "Check hash twenty twenty-six before merging.", false, false, false, false, "#2026 vs hash + paired year rejected"},
		{"cross_collision", "JX-07", "Check #2026 before merging.", "Check issue twenty twenty-six before merging.", false, false, false, false, "#2026 vs issue + paired year rejected"},
		{"cross_collision", "JX-08", "Check #2026 before merging.", "Check #twenty twenty-six before merging.", false, false, false, false, "#2026 vs # + paired year rejected"},
		{"cross_collision", "JX-09", "Check #2026 before merging.", "Check @2026 before merging.", false, false, false, false, "#2026 vs @2026 symbol swap rejected"},
		{"cross_collision", "JX-10", "Check #2026 before merging.", "Check /2026 before merging.", false, false, false, false, "#2026 vs /2026 symbol swap rejected"},
		{"cross_collision", "JX-11", "Check #2026 before merging.", "Check two thousand twenty-six before merging.", false, false, false, false, "#2026 vs cardinal year rejected (FI-02 held open)"},
		{"cross_collision", "JX-12", "The release ships in 2026.", "The release ships in number 2026.", false, false, false, false, "bare 2026 vs number 2026 rejected"},
		{"cross_collision", "JX-13", "The release ships in 2026.", "The release ships in hash 2026.", false, false, false, false, "bare 2026 vs hash 2026 rejected"},
		{"cross_collision", "JX-14", "The release ships in 2026.", "The release ships in issue 2026.", false, false, false, false, "bare 2026 vs issue 2026 rejected"},
		{"cross_collision", "JX-15", "The release ships in 2026.", "The release ships in number two zero two six.", false, false, false, false, "bare 2026 vs number two zero two six rejected"},
		{"cross_collision", "JX-16", "The window opens at 20:26.", "The window opens at number 2026.", false, false, false, false, "clock 20:26 vs number 2026 rejected"},
		{"cross_collision", "JX-17", "The window opens at 20:26.", "The window opens at number two zero two six.", false, false, false, false, "clock 20:26 vs number two zero two six rejected"},
		{"cross_collision", "JX-18", "See number 2026 for details.", "See hash 2026 for details.", false, false, false, false, "cross-marker swap number 2026 vs hash 2026 rejected"},

		// 6. Swapped & repeated values around "#2026 in 2026 at 20:26" (18 pairs).
		{"swapped_repeated", "JS-01", "Fix #2026 in 2026 at 20:26.", "Fix number 2026 in twenty twenty-six at twenty twenty-six.", true, true, false, false, "joint in-order: number 2026 + paired year + paired clock"},
		{"swapped_repeated", "JS-02", "Fix #2026 in 2026 at 20:26.", "Fix hash 2026 in twenty twenty-six at 20:26.", true, true, false, false, "joint in-order: hash 2026 + paired year + literal clock"},
		{"swapped_repeated", "JS-03", "Fix #2026 in 2026 at 20:26.", "Fix issue 2026 in twenty twenty six at twenty twenty six.", true, true, false, false, "joint in-order: issue 2026 + unhyphenated year + clock"},
		{"swapped_repeated", "JS-04", "Fix #2026 in 2026 at 20:26.", "Fix number two zero two six in twenty twenty-six at twenty twenty-six.", true, true, false, false, "joint in-order: digit-by-digit issue + paired year + clock"},
		{"swapped_repeated", "JS-05", "Fix acme/router#2026 in 2026 at 20:26.", "Fix acme router number 2026 in twenty twenty-six at twenty twenty-six.", true, true, false, false, "joint in-order: repo#2026 spoken marker + year + clock"},
		{"swapped_repeated", "JS-06", "Fix acme/router#2026 in 2026 at 20:26.", "Fix acme router 2026 in twenty twenty-six at twenty twenty-six.", true, true, false, false, "joint in-order: repo#2026 AM-25 + year + clock"},
		{"swapped_repeated", "JS-07", "Track #2026 and #2026 in 2026.", "Track number 2026 and hash 2026 in twenty twenty-six.", true, true, false, false, "repeated #2026 with distinct valid markers + year"},
		{"swapped_repeated", "JS-08", "Track #2025 in 2026 and #2026 in 2025.", "Track number 2025 in twenty twenty-six and number 2026 in twenty twenty-five.", true, true, false, false, "distinct issue/year pairs in exact order"},
		{"swapped_repeated", "JS-09", "Fix #2026 in 2026 at 20:26.", "Fix 2026 in #2026 at 20:26.", false, false, false, false, "swapped #2026 and 2026 positions rejected"},
		{"swapped_repeated", "JS-10", "Fix #2026 in 2026 at 20:26.", "Fix #2026 in 20:26 at 2026.", false, false, false, false, "swapped 2026 and 20:26 positions rejected"},
		{"swapped_repeated", "JS-11", "Fix #2026 in 2026 at 20:26.", "Fix 20:26 in 2026 at #2026.", false, false, false, false, "swapped #2026 and 20:26 positions rejected"},
		{"swapped_repeated", "JS-12", "Fix #2026 in 2026 at 20:26.", "Fix twenty twenty-six in number 2026 at twenty twenty-six.", false, false, false, false, "swapped spoken issue and spoken year rejected"},
		{"swapped_repeated", "JS-13", "Fix #2026 in 2026 at 20:26.", "Fix twenty twenty-six in twenty twenty-six at number 2026.", false, false, false, false, "issue marker moved to clock slot rejected"},
		{"swapped_repeated", "JS-14", "Fix #2026 in 2026 at 20:26.", "Fix 2026 in twenty twenty-six at twenty twenty-six.", false, false, false, false, "dropped # on #2026 alongside spoken year + clock rejected"},
		{"swapped_repeated", "JS-15", "Fix #2026 in 2026 at 20:26.", "Fix number 2026 in number 2026 at 20:26.", false, false, false, false, "year replaced with spoken issue marker rejected"},
		{"swapped_repeated", "JS-16", "Track #2025 in 2026 and #2026 in 2025.", "Track number 2026 in twenty twenty-five and number 2025 in twenty twenty-six.", false, false, false, false, "swapped repeated issue/year pairs rejected"},
		{"swapped_repeated", "JS-17", "Fix acme/router#2026 in 2026 at 20:26.", "Fix acme router 2026 in 20:26 at 2026.", false, false, false, false, "repo#2026 intact but year and clock swapped rejected"},
		{"swapped_repeated", "JS-18", "Fix #2026 and acme/router#2026 in 2026.", "Fix 2026 and acme router 2026 in twenty twenty-six.", false, false, false, false, "bare #2026 dropped # adjacent to valid AM-25 + year rejected"},

		// 7. Currency ("$2026", "$ 2026", "2026 dollars") alongside #2026 and 2026 (16 pairs).
		{"currency_2026", "JC-01", "Issue #2026 costs $2026 in 2026.", "Issue number 2026 costs $2026 in twenty twenty-six.", true, true, false, false, "intact $2026 alongside issue #2026 and year 2026"},
		{"currency_2026", "JC-02", "See #2026 for the $ 2026 budget in 2026.", "See number 2026 for the $ 2026 budget in twenty twenty-six.", true, true, false, false, "intact spaced $ 2026 alongside #2026 and year 2026"},
		{"currency_2026", "JC-03", "See #2026 for the 2026 dollars budget in 2026.", "See number 2026 for the 2026 dollars budget in twenty twenty-six.", true, true, false, false, "intact 2026 dollars alongside #2026 and year 2026"},
		{"currency_2026", "JC-04", "See #2026 for the 2026 dollars budget in 2026.", "See hash 2026 for the two thousand twenty-six dollars budget in twenty twenty-six.", true, true, false, false, "cardinal currency alongside #2026 and paired year 2026"},
		{"currency_2026", "JC-05", "In 2026, dollars rose after #2026 landed.", "In twenty twenty-six, dollars rose after number 2026 landed.", true, true, false, false, "comma-separated dollars prose does not block FN-01 + FI"},
		{"currency_2026", "JC-06", "The invoice is $2026 today.", "The invoice is $twenty twenty-six today.", false, false, false, false, "prefix $2026 excluded from paired-year fold"},
		{"currency_2026", "JC-07", "The invoice is $ 2026 today.", "The invoice is $ twenty twenty-six today.", false, false, false, false, "spaced prefix $ 2026 excluded from paired-year fold"},
		{"currency_2026", "JC-08", "The invoice is 2026 dollars today.", "The invoice is twenty twenty-six dollars today.", false, false, false, false, "suffix 2026 dollars excluded from paired-year fold"},
		{"currency_2026", "JC-09", "See #2026 for details.", "See $2026 for details.", false, false, false, false, "#2026 vs $2026 symbol swap rejected"},
		{"currency_2026", "JC-10", "See #2026 for details.", "See $ 2026 for details.", false, false, false, false, "#2026 vs $ 2026 symbol swap rejected"},
		{"currency_2026", "JC-11", "See #2026 for details.", "See 2026 dollars for details.", false, false, false, false, "#2026 vs 2026 dollars rejected"},
		{"currency_2026", "JC-12", "The invoice is $2026 today.", "The invoice is number 2026 today.", false, false, false, false, "$2026 vs number 2026 rejected"},
		{"currency_2026", "JC-13", "The invoice is 2026 dollars today.", "The invoice is number 2026 today.", false, false, false, false, "2026 dollars vs number 2026 rejected"},
		{"currency_2026", "JC-14", "Issue #2026 costs $2026 in 2026.", "Issue $2026 costs #2026 in 2026.", false, false, false, false, "swapped #2026 and $2026 positions rejected"},
		{"currency_2026", "JC-15", "Issue #2026 costs 2026 dollars in 2026.", "Issue number 2026 costs twenty twenty-six dollars in twenty twenty-six.", false, false, false, false, "2026 dollars folded to paired year alongside valid #2026 + 2026 rejected"},
		{"currency_2026", "JC-16", "Tracked in acme/router#2026 for review.", "Tracked in acme router $2026 for review.", false, false, false, false, "acme/router#2026 vs acme router $2026 rejected"},
	}
}

func jointAmbiguousPairs() []jointPair {
	return []jointPair{
		// Axis 1: Single-segment repo#2026 (no owner/ slash; parseOwnerRepoField ignores it).
		{"ambig_single_repo", "AM-01", "Tracked in repo#2026 for review.", "Tracked in repo number 2026 for review.", false, false, false, false, "single-segment repo#2026 <-> repo number 2026"},
		{"ambig_single_repo", "AM-02", "Tracked in repo#2026 for review.", "Tracked in repo hash 2026 for review.", false, false, false, false, "single-segment repo#2026 <-> repo hash 2026"},
		{"ambig_single_repo", "AM-03", "Tracked in repo#2026 for review.", "Tracked in repo number two zero two six for review.", false, false, false, false, "single-segment repo#2026 <-> repo number two zero two six"},
		{"ambig_single_repo", "AM-04", "Tracked in repo#2026 for review.", "Tracked in repo 2026 for review.", false, false, false, false, "single-segment repo#2026 <-> repo 2026 (currently accepts via # strip)"},
		{"ambig_single_repo", "AM-05", "Tracked in repo#2026 for review.", "Tracked in repo@2026 for review.", false, false, false, false, "single-segment repo#2026 <-> repo@2026 (currently accepts via symbol strip)"},
		{"ambig_single_repo", "AM-06", "Tracked in repo#2026 for review.", "Tracked in repo, 2026 for review.", false, false, false, false, "single-segment repo#2026 <-> repo, 2026 (comma boundary)"},
		{"ambig_single_repo", "AM-07", "Tracked in repo#2026 for review.", "Tracked in repo\n2026 for review.", false, false, false, false, "single-segment repo#2026 <-> repo LF 2026 (newline boundary)"},

		// Axis 2: Delimiter between owner/repo and explicit spoken marker.
		{"ambig_repo_delim", "AM-08", "Tracked in acme/router#2026 for review.", "Tracked in acme router, number 2026 for review.", false, false, false, false, "comma between repo and spoken marker number 2026"},
		{"ambig_repo_delim", "AM-09", "Tracked in acme/router#2026 for review.", "Tracked in acme router\nnumber 2026 for review.", false, false, false, false, "LF between repo and spoken marker number 2026"},
		{"ambig_repo_delim", "AM-10", "Tracked in acme/router#2026 for review.", "Tracked in acme router\r\nnumber 2026 for review.", false, false, false, false, "CRLF between repo and spoken marker number 2026"},

		// Axis 3: Directly adjacent #2026 2026 (hasTrailingIssueConflict vs FN-01 "twenty").
		{"ambig_adjacent", "AM-11", "Check #2026 2026 before merging.", "Check number 2026 twenty twenty-six before merging.", false, false, false, false, "adjacent #2026 + 2026 with no intervening word (hasTrailingIssueConflict)"},

		// Axis 4: Directly adjacent 2026 20:26 with no intervening word.
		{"ambig_adjacent", "AM-12", "Check 2026 20:26 before merging.", "Check twenty twenty-six twenty twenty-six before merging.", false, false, false, false, "adjacent 2026 + 20:26 with no intervening word"},
	}
}

func jointEvalClass(want, got bool) string {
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

func TestJointFN01FI_Controls(t *testing.T) {
	mode := os.Getenv("VM12722_JOINT_MODE")
	if mode == "" {
		mode = "characterize"
	}
	if mode != "characterize" && mode != "target" {
		t.Fatalf("unsupported VM12722_JOINT_MODE=%q", mode)
	}

	target := jointTargetPairs()
	ambig := jointAmbiguousPairs()

	counts := map[string]int{"TA": 0, "TR": 0, "FA": 0, "FR": 0}
	groupCounts := map[string]map[string]int{}
	exactDrifts := 0
	targetResults := make([]jointResult, 0, len(target))
	ambigResults := make([]jointResult, 0, len(ambig))

	evalPair := func(p jointPair, isAmbig bool) jointResult {
		fwdWhy := VerifyTranscript(p.a, p.b)
		revWhy := VerifyTranscript(p.b, p.a)
		fwdOK := fwdWhy == VerifyOK
		revOK := revWhy == VerifyOK

		exFwdWhy := VerifyExactTranscript(p.a, p.b)
		exRevWhy := VerifyExactTranscript(p.b, p.a)
		exFwdOK := exFwdWhy == VerifyOK
		exRevOK := exRevWhy == VerifyOK
		drift := 0
		if exFwdOK != p.exactFwd {
			drift++
			t.Errorf("EXACT DRIFT [%s/%s] fwd: want=%v got=%v (%s) | A=%q B=%q", p.group, p.id, p.exactFwd, exFwdOK, exFwdWhy, p.a, p.b)
		}
		if exRevOK != p.exactR {
			drift++
			t.Errorf("EXACT DRIFT [%s/%s] rev: want=%v got=%v (%s) | A=%q B=%q", p.group, p.id, p.exactR, exRevOK, exRevWhy, p.a, p.b)
		}
		exactDrifts += drift

		res := jointResult{
			Group:      p.group,
			ID:         p.id,
			SideA:      p.a,
			SideB:      p.b,
			WantFwd:    p.wantFwd,
			WantRev:    p.wantRev,
			Ambiguous:  isAmbig,
			Forward:    fwdOK,
			Reverse:    revOK,
			ForwardWhy: string(fwdWhy),
			ReverseWhy: string(revWhy),
			ExactWantF: p.exactFwd,
			ExactWantR: p.exactR,
			ExactFwd:   string(exFwdWhy),
			ExactRev:   string(exRevWhy),
			ExactDrift: drift,
			Desc:       p.desc,
		}
		if !isAmbig {
			cf := jointEvalClass(p.wantFwd, fwdOK)
			cr := jointEvalClass(p.wantRev, revOK)
			res.ClassFwd = cf
			res.ClassRev = cr
			counts[cf]++
			counts[cr]++
			if groupCounts[p.group] == nil {
				groupCounts[p.group] = map[string]int{}
			}
			groupCounts[p.group][cf]++
			groupCounts[p.group][cr]++
			if mode == "target" {
				if fwdOK != p.wantFwd {
					t.Errorf("TARGET FAIL [%s/%s] fwd: want=%v got=%v (%s) | A=%q B=%q", p.group, p.id, p.wantFwd, fwdOK, fwdWhy, p.a, p.b)
				}
				if revOK != p.wantRev {
					t.Errorf("TARGET FAIL [%s/%s] rev: want=%v got=%v (%s) | A=%q B=%q", p.group, p.id, p.wantRev, revOK, revWhy, p.a, p.b)
				}
			}
		} else {
			res.ClassFwd = "AMBIG"
			res.ClassRev = "AMBIG"
		}
		return res
	}

	for _, p := range target {
		res := evalPair(p, false)
		targetResults = append(targetResults, res)
		t.Logf("TARGET %-16s %-5s want=(%v,%v) got=(%v,%v) class=(%s,%s) why=(%s,%s) exact=(%s,%s) %s",
			p.group, p.id, p.wantFwd, p.wantRev, res.Forward, res.Reverse, res.ClassFwd, res.ClassRev, res.ForwardWhy, res.ReverseWhy, res.ExactFwd, res.ExactRev, p.desc)
	}

	ambigOrdAccepts := 0
	ambigExactAccepts := 0
	for _, p := range ambig {
		res := evalPair(p, true)
		ambigResults = append(ambigResults, res)
		if res.Forward {
			ambigOrdAccepts++
		}
		if res.Reverse {
			ambigOrdAccepts++
		}
		if res.ExactFwd == string(VerifyOK) {
			ambigExactAccepts++
		}
		if res.ExactRev == string(VerifyOK) {
			ambigExactAccepts++
		}
		t.Logf("AMBIG  %-18s %-5s got=(%v,%v) why=(%s,%s) exact=(%s,%s) %s",
			p.group, p.id, res.Forward, res.Reverse, res.ForwardWhy, res.ReverseWhy, res.ExactFwd, res.ExactRev, p.desc)
	}

	groups := make([]string, 0, len(groupCounts))
	for g := range groupCounts {
		groups = append(groups, g)
	}
	sort.Strings(groups)
	for _, g := range groups {
		c := groupCounts[g]
		t.Logf("GROUP %-16s TA=%d TR=%d FA=%d FR=%d", g, c["TA"], c["TR"], c["FA"], c["FR"])
	}
	t.Logf("SUMMARY joint_fn_fi (%s): target=%d/%d (TA=%d TR=%d FA=%d FR=%d) ambiguous=%d/%d (ord_accepts=%d exact_accepts=%d) exact_drifts=%d",
		mode, len(target), 2*len(target), counts["TA"], counts["TR"], counts["FA"], counts["FR"],
		len(ambig), 2*len(ambig), ambigOrdAccepts, ambigExactAccepts, exactDrifts)

	if out := os.Getenv("VM12722_JOINT_OUT"); out != "" {
		snap := jointSnapshot{
			Mode:              mode,
			TargetPairs:       len(target),
			TargetDirected:    2 * len(target),
			TargetCounts:      counts,
			AmbiguousPairs:    len(ambig),
			AmbiguousDirected: 2 * len(ambig),
			ExactDrifts:       exactDrifts,
			TargetResults:     targetResults,
			AmbiguousResults:  ambigResults,
		}
		b, err := json.MarshalIndent(snap, "", "  ")
		if err != nil {
			t.Fatalf("marshal snapshot: %v", err)
		}
		if err := os.WriteFile(out, append(b, '\n'), 0o644); err != nil {
			t.Fatalf("write snapshot %s: %v", out, err)
		}
	}
}
