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

// Private vm-12722 FI-01/03/04/05/06/07/09 explicit-marker R3 rehearsal suite
// (offline -overlay only, never in the repo). Pins all 73 target prep pairs
// and all 30 ambiguous prep pairs under approved Design R2 spec 8ff71795 and
// R3 owner/repo boundary fix c2af702a (requiring intact spoken owner/repo
// boundaries for both explicit and bare paths; rejecting inserted @, #, comma,
// and LF/CRLF between owner and repo including repeated and mixed references;
// preserving faithful casing, hyphenated owner, PC-R4/PC-R5 unchanged, AM-25
// narrow accept, EX-18/19, and all existing pins), plus 104 extra controls
// (72 R2 controls + 32 R3 owner/repo boundary controls) and a linear-scaling
// check.
//
// VM12722_FI_REHEARSAL_MODE=target (default) fails on any mismatch against
// 8ff71795; VM12722_FI_REHEARSAL_MODE=characterize records results without
// failing on ordinary-verifier mismatches. Exact-verifier parity against
// exact_verify.go (a8967495) is enforced in every mode.

import (
	"encoding/json"
	"os"
	"sort"
	"strings"
	"testing"
	"time"
)

type fiRehearsalSnap struct {
	Mode        string         `json:"mode"`
	PrepPairs   int            `json:"prep_pairs"`
	PrepEvals   int            `json:"prep_evals"`
	PrepCounts  map[string]int `json:"prep_counts"`
	AmbigPairs  int            `json:"ambig_pairs"`
	AmbigEvals  int            `json:"ambig_evals"`
	AmbigCounts map[string]int `json:"ambig_counts"`
	ExtraPairs  int            `json:"extra_pairs"`
	ExtraEvals  int            `json:"extra_evals"`
	ExtraCounts map[string]int `json:"extra_counts"`
	TotalPairs  int            `json:"total_pairs"`
	TotalEvals  int            `json:"total_evals"`
	TotalCounts map[string]int `json:"total_counts"`
	ExactDrifts int            `json:"exact_drifts"`
	Results     []fiResult     `json:"results"`
}

func fiExplicitExtraPairs() []fiPair {
	return []fiPair{
		// Repeated & swapped IDs (EX-01..EX-08).
		{"extra_repeat", "EX-01", "See #12698 and #1234 today.", "See number 12698 and hash 1234 today.", true, true, false, false, "repeated IDs in order with distinct explicit markers opposite #"},
		{"extra_repeat", "EX-02", "See #12698 and #1234 today.", "See number 1234 and hash 12698 today.", false, false, false, false, "swapped repeated IDs"},
		{"extra_repeat", "EX-03", "See number 12698 and hash 1234 today.", "See hash 12698 and number 1234 today.", false, false, false, false, "swapped spoken markers without # (no chained matches)"},
		{"extra_repeat", "EX-04", "See number 12698 for details.", "See hash 12698 for details.", false, false, false, false, "spoken number vs spoken hash without #"},
		{"extra_repeat", "EX-05", "See number 12698 for details.", "See number one two six nine eight for details.", false, false, false, false, "spoken intact vs spoken digits without #"},
		{"extra_repeat", "EX-06", "See issue 12698 for details.", "See issue number 12698 for details.", false, false, false, false, "issue N vs issue number N without #"},
		{"extra_repeat", "EX-07", "Check ptone/scion#12698 and acme/router#42 today.", "Check ptone scion number 12698 and acme router hash 42 today.", true, true, false, false, "repeated repo-qualified IDs in order"},
		{"extra_repeat", "EX-08", "Check ptone/scion#12698 and acme/router#42 today.", "Check acme router number 42 and ptone scion hash 12698 today.", false, false, false, false, "swapped repo-qualified IDs"},

		// Changed owner/repo & P8 bounds (EX-09..EX-14).
		{"extra_owner", "EX-09", "Tracked in ptone/scion#12698 for this release.", "Tracked in other scion number 12698 for this release.", false, false, false, false, "repo-qualified changed owner"},
		{"extra_owner", "EX-10", "Tracked in ptone/scion#12698 for this release.", "Tracked in ptone other number 12698 for this release.", false, false, false, false, "repo-qualified changed repo"},
		{"extra_owner", "EX-11", "Tracked in ptone/scion#12698 for this release.", "Tracked in ptone scion number 12699 for this release.", false, false, false, false, "repo-qualified changed ID"},
		{"extra_owner", "EX-12", "Tracked in ptone/scion#12698 for this release.", "Tracked in ptone scion number one two six eight nine for this release.", false, false, false, false, "repo-qualified transposed spoken digits"},
		{"extra_owner", "EX-13", "Tracked in ptone/scion#12698 for this release.", "Tracked in ptone scion issue number 12698 for this release.", false, false, false, false, "repo-qualified two-word issue number rejected"},
		{"extra_owner", "EX-14", "Tracked in ptone/scion#12698 for this release.", "Tracked in ptone scion number twelve six ninety-eight for this release.", false, false, false, false, "repo-qualified 2-1-2 chunked rejected per P8"},

		// Context preservation for issue / PR (EX-15..EX-19).
		{"extra_ctx", "EX-15", "See #12698 for details.", "See issue #12698 for details.", false, false, false, false, "added issue before #N rejected"},
		{"extra_ctx", "EX-16", "See PR #12698 for details.", "See PR 12698 for details.", false, false, false, false, "PR #N vs PR N missing marker rejected"},
		{"extra_ctx", "EX-17", "See issue #12698 for details.", "See number 12698 for details.", false, false, false, false, "dropped issue context rejected"},
		{"extra_ctx", "EX-18", "See PR #12698 for details.", "See PR number one two six nine eight for details.", true, true, false, false, "PR #N vs PR number + individual digits"},
		{"extra_ctx", "EX-19", "See issue #12698 for details.", "See issue number one two six nine eight for details.", true, true, false, false, "issue #N vs issue number + individual digits"},

		// 2-1-2 unambiguous vs ambiguous, mixed/split, small cardinal (EX-20..EX-27).
		{"extra_212", "EX-20", "See #21698 for details.", "See number twenty-one six ninety-eight for details.", true, true, false, false, "unambiguous 2-1-2 with hyphenated tens-ones"},
		{"extra_212", "EX-21", "See #20098 for details.", "See number twenty zero ninety-eight for details.", true, true, false, false, "unambiguous 2-1-2 with bare tens + zero"},
		{"extra_212", "EX-22", "See #20698 for details.", "See number twenty six ninety-eight for details.", false, false, false, false, "ambiguous 20-6-98 vs 26-98 rejected"},
		{"extra_212", "EX-23", "See #12698 for details.", "See number 12 six ninety-eight for details.", false, false, false, false, "mixed written+spoken in 2-1-2 rejected"},
		{"extra_212", "EX-24", "See #12698 for details.", "See number one two 6 9 8 for details.", false, false, false, false, "mixed spoken+written digits rejected"},
		{"extra_212", "EX-25", "See #12698 for details.", "See number 126 98 for details.", false, false, false, false, "split written digits with number rejected"},
		{"extra_212", "EX-26", "Check #1234 before merging.", "Check number twelve thirty-four before merging.", false, false, false, false, "4-digit paired even with number rejected"},
		{"extra_212", "EX-27", "See #5 for details.", "See number five for details.", false, false, false, false, "single-digit small cardinal held"},

		// Time / year collisions (EX-28..EX-32).
		{"extra_time", "EX-28", "Meet at 3 PM today.", "Meet at #3 PM today.", false, false, false, false, "3 PM vs #3 PM time collision"},
		{"extra_time", "EX-29", "Meet at 3 PM today.", "Meet at number 3 PM today.", false, false, false, false, "3 PM vs number 3 PM time collision"},
		{"extra_time", "EX-30", "Meet at 9 AM today.", "Meet at #9 in the morning today.", false, false, false, false, "9 AM vs #9 in the morning collision"},
		{"extra_time", "EX-31", "Meet at 9 AM today.", "Meet at number 9 in the morning today.", false, false, false, false, "9 AM vs number 9 in the morning collision"},
		{"extra_time", "EX-32", "Check #2026 before merging.", "Check number twenty twenty-six before merging.", false, false, false, false, "year-like paired readout with number rejected"},

		// Punctuation, utterance-initial, and line breaks (EX-33..EX-40).
		{"extra_punct", "EX-33", "See (#12698).", "See (number 12698).", true, true, false, false, "parenthesized #N vs (number N)"},
		{"extra_punct", "EX-34", "#12698 is fixed.", "number 12698 is fixed.", true, true, false, false, "utterance-initial #N vs number N"},
		{"extra_punct", "EX-35", "#12698 is fixed for the nightly release branch today.", "hash 12698 is fixed for the nightly release branch today.", true, true, false, false, "long utterance-initial #N vs hash N"},
		{"extra_punct", "EX-36", "See #12698 for details.", "See number, 12698 for details.", false, false, false, false, "comma between number and digits rejected"},
		{"extra_punct", "EX-37", "See #12698 for details.", "See number: 12698 for details.", false, false, false, false, "colon between number and digits rejected"},
		{"extra_punct", "EX-38", "See #12698 for details.", "See number\r\n12698 for details.", false, false, false, false, "CRLF between number and digits rejected"},
		{"extra_punct", "EX-39", "See issue #12698 for details.", "See issue\nnumber 12698 for details.", false, false, false, false, "LF between issue and number rejected"},
		{"extra_punct", "EX-40", "See #12698 for details.", "See number twelve\nsix ninety-eight for details.", false, false, false, false, "LF inside 2-1-2 rejected"},

		// R2 narrow AM-25 / PC-R4 / PC-R5 positives (EX-41..EX-45).
		{"extra_r2_pos", "EX-41", "Please review acme/router#4102 before the evening release window closes on Friday.", "Please review acme router 4102 before the evening release window closes on Friday.", true, true, false, false, "PC-R4 verbatim: faithful spoken owner/repo without slash"},
		{"extra_r2_pos", "EX-42", "The primary project is build-team/core and the secondary project is acme/router#4102 for this release.", "The primary project is build-team/core and the secondary project is acme router 4102 for this release.", true, true, false, false, "PC-R5 verbatim: mixed structured and spoken owner/repo spans"},
		{"extra_r2_pos", "EX-43", "Tracked in build-team/core#42 for this release.", "Tracked in build team core 42 for this release.", true, true, false, false, "hyphenated owner/repo#N spoken without slash or marker"},
		{"extra_r2_pos", "EX-44", "Check ptone/scion#12698 and ptone/scion#4102 today.", "Check ptone scion 12698 and ptone scion 4102 today.", true, true, false, false, "repeated same owner/repo#N in order without marker"},
		{"extra_r2_pos", "EX-45", "Check ptone/scion#12698 and acme/router#4102 today.", "Check ptone scion 12698 and acme router 4102 today.", true, true, false, false, "repeated distinct owner/repo#N in order without marker"},

		// R2 changed, missing, reordered, and repeated owner/repo negatives (EX-46..EX-54).
		{"extra_r2_repo", "EX-46", "Tracked in ptone/scion#12698 for this release.", "Tracked in other scion 12698 for this release.", false, false, false, false, "AM-25 negative: changed owner"},
		{"extra_r2_repo", "EX-47", "Tracked in ptone/scion#12698 for this release.", "Tracked in ptone other 12698 for this release.", false, false, false, false, "AM-25 negative: changed repo"},
		{"extra_r2_repo", "EX-48", "Tracked in ptone/scion#12698 for this release.", "Tracked in scion 12698 for this release.", false, false, false, false, "AM-25 negative: missing owner"},
		{"extra_r2_repo", "EX-49", "Tracked in ptone/scion#12698 for this release.", "Tracked in ptone 12698 for this release.", false, false, false, false, "AM-25 negative: missing repo"},
		{"extra_r2_repo", "EX-50", "Tracked in ptone/scion#12698 for this release.", "Tracked in 12698 for this release.", false, false, false, false, "AM-25 negative: missing both owner and repo"},
		{"extra_r2_repo", "EX-51", "Tracked in ptone/scion#12698 for this release.", "Tracked in scion ptone 12698 for this release.", false, false, false, false, "AM-25 negative: reordered owner and repo"},
		{"extra_r2_repo", "EX-52", "Check ptone/scion#12698 and acme/router#4102 today.", "Check acme router 4102 and ptone scion 12698 today.", false, false, false, false, "AM-25 negative: reordered two repo-qualified refs"},
		{"extra_r2_repo", "EX-53", "Check ptone/scion#12698 and ptone/scion#4102 today.", "Check ptone scion 4102 and ptone scion 12698 today.", false, false, false, false, "AM-25 negative: repeated same repo with swapped IDs"},
		{"extra_r2_repo", "EX-54", "Check ptone/scion#12698 and ptone/scion#12698 today.", "Check ptone scion 12698 and 12698 today.", false, false, false, false, "AM-25 negative: repeated identical repo#ID with second owner/repo dropped"},

		// R2 adjacent IDs (EX-55..EX-58).
		{"extra_r2_adj", "EX-55", "Check ptone/scion#12698 #4102 today.", "Check ptone scion 12698 4102 today.", false, false, false, false, "adjacent bare #ID dropping # stays rejected"},
		{"extra_r2_adj", "EX-56", "Check ptone/scion#12698 and #4102 today.", "Check ptone scion 12698 and 4102 today.", false, false, false, false, "second bare #ID dropping # stays rejected"},
		{"extra_r2_adj", "EX-57", "Check #12698 and ptone/scion#12698 today.", "Check 12698 and ptone scion 12698 today.", false, false, false, false, "preceding bare #ID with same digits dropping # stays rejected"},
		{"extra_r2_adj", "EX-58", "Check ptone/scion#12698 and #4102 today.", "Check ptone scion 12698 and number 4102 today.", true, true, false, false, "repo-qualified AM-25 + explicit marker on adjacent #ID accepted"},

		// R2 swapped symbols & separator breaks on AM-25 pattern (EX-59..EX-64).
		{"extra_r2_sym", "EX-59", "Tracked in ptone/scion#12698 for this release.", "Tracked in ptone scion @12698 for this release.", false, false, false, false, "AM-25 negative: swapped symbol @"},
		{"extra_r2_sym", "EX-60", "Tracked in ptone/scion#12698 for this release.", "Tracked in ptone scion /12698 for this release.", false, false, false, false, "AM-25 negative: swapped symbol /"},
		{"extra_r2_sym", "EX-61", "Tracked in ptone/scion#12698 for this release.", "Tracked in ptone scion $12698 for this release.", false, false, false, false, "AM-25 negative: swapped symbol $"},
		{"extra_r2_sym", "EX-62", "Tracked in ptone/scion#12698 for this release.", "Tracked in ptone scion #12698 for this release.", false, false, false, false, "AM-25 negative: bare # after unstructured owner repo"},
		{"extra_r2_sym", "EX-63", "Tracked in ptone/scion#12698 for this release.", "Tracked in ptone scion\n12698 for this release.", false, false, false, false, "AM-25 negative: LF between repo and bare digits"},
		{"extra_r2_sym", "EX-64", "Tracked in ptone/scion#12698 for this release.", "Tracked in ptone scion, 12698 for this release.", false, false, false, false, "AM-25 negative: comma between repo and bare digits"},

		// R2 leading zeros on AM-25 pattern (EX-65..EX-67).
		{"extra_r2_lz", "EX-65", "Tracked in ptone/scion#0042 for this release.", "Tracked in ptone scion 0042 for this release.", false, false, false, false, "AM-25 negative: leading-zero repo ref stays closed"},
		{"extra_r2_lz", "EX-66", "Tracked in ptone/scion#0042 for this release.", "Tracked in ptone scion 42 for this release.", false, false, false, false, "AM-25 negative: leading-zero repo ref stripped"},
		{"extra_r2_lz", "EX-67", "Tracked in ptone/scion#42 for this release.", "Tracked in ptone scion 0042 for this release.", false, false, false, false, "AM-25 negative: leading zero added to bare digits"},

		// R2 split numbers, comma-grouped, spoken cardinal, and filler on AM-25 pattern (EX-68..EX-72).
		{"extra_r2_split", "EX-68", "Tracked in ptone/scion#12698 for this release.", "Tracked in ptone scion 126 98 for this release.", false, false, false, false, "AM-25 negative: space-split digits"},
		{"extra_r2_split", "EX-69", "Tracked in ptone/scion#12698 for this release.", "Tracked in ptone scion 12-698 for this release.", false, false, false, false, "AM-25 negative: hyphen-split digits"},
		{"extra_r2_split", "EX-70", "Tracked in ptone/scion#12698 for this release.", "Tracked in ptone scion 12,698 for this release.", false, false, false, false, "AM-25 negative: comma-grouped digits"},
		{"extra_r2_split", "EX-71", "Tracked in ptone/scion#42 for this release.", "Tracked in ptone scion forty-two for this release.", false, false, false, false, "AM-25 negative: small spoken cardinal without marker"},
		{"extra_r2_split", "EX-72", "Tracked in ptone/scion#12698 for this release.", "Tracked in ptone scion um 12698 for this release.", false, false, false, false, "AM-25 negative: filler between repo and bare digits"},

		// R3 explicit-marker owner/repo boundary negatives (EX-73..EX-80; EX-73..76 are reviewfi/more.go HOLD cases).
		{"extra_r3_exp_bnd", "EX-73", "Please review acme/router#4102 today.", "Please review acme @router number 4102 today.", false, false, false, false, "R3 reviewfi #1: inserted @ between owner and repo (explicit)"},
		{"extra_r3_exp_bnd", "EX-74", "Please review acme/router#4102 today.", "Please review acme #router number 4102 today.", false, false, false, false, "R3 reviewfi #2: inserted # between owner and repo (explicit)"},
		{"extra_r3_exp_bnd", "EX-75", "Please review acme/router#4102 today.", "Please review acme\nrouter number 4102 today.", false, false, false, false, "R3 reviewfi #3: LF between owner and repo (explicit)"},
		{"extra_r3_exp_bnd", "EX-76", "Please review acme/router#4102 today.", "Please review acme, router number 4102 today.", false, false, false, false, "R3 reviewfi #4: comma between owner and repo (explicit)"},
		{"extra_r3_exp_bnd", "EX-77", "Please review acme/router#4102 today.", "Please review acme\r\nrouter number 4102 today.", false, false, false, false, "R3 CRLF between owner and repo (explicit)"},
		{"extra_r3_exp_bnd", "EX-78", "Please review acme/router#4102 today.", "Please review acme / router number 4102 today.", false, false, false, false, "R3 spaced slash between owner and repo (explicit)"},
		{"extra_r3_exp_bnd", "EX-79", "Please review acme/router#4102 today.", "Please review acme @router hash 4102 today.", false, false, false, false, "R3 inserted @ between owner and repo (explicit hash)"},
		{"extra_r3_exp_bnd", "EX-80", "Please review acme/router#4102 today.", "Please review acme, router number four one zero two today.", false, false, false, false, "R3 comma between owner and repo (explicit spoken digits)"},

		// R3 bare-path owner/repo boundary negatives (EX-81..EX-87).
		{"extra_r3_bare_bnd", "EX-81", "Please review acme/router#4102 today.", "Please review acme @router 4102 today.", false, false, false, false, "R3 inserted @ between owner and repo (bare)"},
		{"extra_r3_bare_bnd", "EX-82", "Please review acme/router#4102 today.", "Please review acme #router 4102 today.", false, false, false, false, "R3 inserted # between owner and repo (bare)"},
		{"extra_r3_bare_bnd", "EX-83", "Please review acme/router#4102 today.", "Please review acme, router 4102 today.", false, false, false, false, "R3 comma between owner and repo (bare)"},
		{"extra_r3_bare_bnd", "EX-84", "Please review acme/router#4102 today.", "Please review acme\nrouter 4102 today.", false, false, false, false, "R3 LF between owner and repo (bare)"},
		{"extra_r3_bare_bnd", "EX-85", "Please review acme/router#4102 today.", "Please review acme\r\nrouter 4102 today.", false, false, false, false, "R3 CRLF between owner and repo (bare)"},
		{"extra_r3_bare_bnd", "EX-86", "Please review acme/router#4102 today.", "Please review acme / router 4102 today.", false, false, false, false, "R3 spaced slash between owner and repo (bare)"},
		{"extra_r3_bare_bnd", "EX-87", "Please mirror acme/router today.", "Please mirror acme, router today.", false, false, false, false, "R3 comma between owner and repo (bare owner/repo without #N)"},

		// R3 repeated & mixed references (EX-88..EX-95).
		{"extra_r3_mixed", "EX-88", "Check ptone/scion#12698 and acme/router#4102 today.", "Check ptone scion 12698 and acme @router number 4102 today.", false, false, false, false, "R3 mixed bare intact + explicit broken @"},
		{"extra_r3_mixed", "EX-89", "Check ptone/scion#12698 and acme/router#4102 today.", "Check ptone, scion 12698 and acme router number 4102 today.", false, false, false, false, "R3 mixed bare broken comma + explicit intact"},
		{"extra_r3_mixed", "EX-90", "Check acme/router#4102 and acme/router#4102 today.", "Check acme router 4102 and acme\nrouter number 4102 today.", false, false, false, false, "R3 repeated identical ref with second broken LF"},
		{"extra_r3_mixed", "EX-91", "Check acme/router#4102 and acme router 4102 today.", "Check acme @router 4102 and acme router 4102 today.", false, false, false, false, "R3 mixed structured + unstructured with structured aligned to broken @"},
		{"extra_r3_mixed", "EX-92", "The primary project is build-team/core and the secondary project is acme/router#4102 for this release.", "The primary project is build-team/core and the secondary project is acme\r\nrouter 4102 for this release.", false, false, false, false, "R3 PC-R5 shape with CRLF break between owner and repo"},
		{"extra_r3_mixed", "EX-93", "The primary project is build-team/core and the secondary project is acme/router#4102 for this release.", "The primary project is build-team/core and the secondary project is acme #router number 4102 for this release.", false, false, false, false, "R3 PC-R5 shape with # break on explicit path"},
		{"extra_r3_mixed", "EX-94", "Check ptone/scion#12698 and acme/router#4102 today.", "Check ptone scion number 12698 and acme router 4102 today.", true, true, false, false, "R3 repeated mixed intact explicit + bare accepted"},
		{"extra_r3_mixed", "EX-95", "Check acme/router#4102 and acme/router#4102 today.", "Check acme router 4102 and acme router number 4102 today.", true, true, false, false, "R3 repeated identical ref intact bare + explicit accepted"},

		// R3 faithful casing & hyphenated owner positives + hyphenated boundary negatives (EX-96..EX-104).
		{"extra_r3_case_hyph", "EX-96", "Please review acme/router#4102 today.", "Please review ACME Router number 4102 today.", true, true, false, false, "R3 faithful casing explicit accepted"},
		{"extra_r3_case_hyph", "EX-97", "Please review acme/router#4102 today.", "Please review ACME Router 4102 today.", true, true, false, false, "R3 faithful casing bare accepted"},
		{"extra_r3_case_hyph", "EX-98", "Tracked in build-team/core#42 for this release.", "Tracked in build-team core number 42 for this release.", true, true, false, false, "R3 hyphenated owner explicit accepted"},
		{"extra_r3_case_hyph", "EX-99", "Tracked in build-team/core#42 for this release.", "Tracked in build-team core 42 for this release.", true, true, false, false, "R3 hyphenated owner bare accepted"},
		{"extra_r3_case_hyph", "EX-100", "Tracked in build-team/core#42 for this release.", "Tracked in BUILD-TEAM Core number 42 for this release.", true, true, false, false, "R3 hyphenated owner faithful casing explicit accepted"},
		{"extra_r3_case_hyph", "EX-101", "Tracked in build-team/core#42 for this release.", "Tracked in build-team @core number 42 for this release.", false, false, false, false, "R3 hyphenated owner broken @ between owner and repo"},
		{"extra_r3_case_hyph", "EX-102", "Tracked in build-team/core#42 for this release.", "Tracked in build-team, core 42 for this release.", false, false, false, false, "R3 hyphenated owner broken comma between owner and repo"},
		{"extra_r3_case_hyph", "EX-103", "Tracked in build-team/core#42 for this release.", "Tracked in build-team\r\ncore number 42 for this release.", false, false, false, false, "R3 hyphenated owner broken CRLF between owner and repo"},
		{"extra_r3_case_hyph", "EX-104", "Tracked in build-team/core#42 for this release.", "Tracked in build, team core 42 for this release.", false, false, false, false, "R3 hyphenated owner broken comma inside owner"},

		// R3 Design addendum f6a1a09c (AM-08..10): horizontal whitespace required
		// between spoken repo and marker (number/hash/issue) on owner/repo#N refs;
		// reject comma, LF, CRLF, @, # in both directions; keep single-segment repo#N out (EX-105..EX-121).
		{"extra_r3_repo_mkr", "EX-105", "Please review acme/router#2026 today.", "Please review acme router, number 2026 today.", false, false, false, false, "f6a1a09c: comma between repo and number"},
		{"extra_r3_repo_mkr", "EX-106", "Please review acme/router#2026 today.", "Please review acme router\nnumber 2026 today.", false, false, false, false, "f6a1a09c: LF between repo and number"},
		{"extra_r3_repo_mkr", "EX-107", "Please review acme/router#2026 today.", "Please review acme router\r\nnumber 2026 today.", false, false, false, false, "f6a1a09c: CRLF between repo and number"},
		{"extra_r3_repo_mkr", "EX-108", "Please review acme/router#2026 today.", "Please review acme router, hash 2026 today.", false, false, false, false, "f6a1a09c: comma between repo and hash"},
		{"extra_r3_repo_mkr", "EX-109", "Please review acme/router#2026 today.", "Please review acme router\nhash 2026 today.", false, false, false, false, "f6a1a09c: LF between repo and hash"},
		{"extra_r3_repo_mkr", "EX-110", "Please review acme/router#2026 today.", "Please review acme router\r\nhash 2026 today.", false, false, false, false, "f6a1a09c: CRLF between repo and hash"},
		{"extra_r3_repo_mkr", "EX-111", "Please review acme/router#2026 today.", "Please review acme router, issue 2026 today.", false, false, false, false, "f6a1a09c: comma between repo and issue"},
		{"extra_r3_repo_mkr", "EX-112", "Please review acme/router#2026 today.", "Please review acme router\nissue 2026 today.", false, false, false, false, "f6a1a09c: LF between repo and issue"},
		{"extra_r3_repo_mkr", "EX-113", "Please review acme/router#2026 today.", "Please review acme router\r\nissue 2026 today.", false, false, false, false, "f6a1a09c: CRLF between repo and issue"},
		{"extra_r3_repo_mkr", "EX-114", "Please review acme/router#2026 today.", "Please review acme router @number 2026 today.", false, false, false, false, "f6a1a09c: inserted @ between repo and number"},
		{"extra_r3_repo_mkr", "EX-115", "Please review acme/router#2026 today.", "Please review acme router #hash 2026 today.", false, false, false, false, "f6a1a09c: inserted # between repo and hash"},
		{"extra_r3_repo_mkr", "EX-116", "Please review acme/router#2026 today.", "Please review acme router @issue 2026 today.", false, false, false, false, "f6a1a09c: inserted @ between repo and issue"},
		{"extra_r3_repo_mkr", "EX-117", "Please review acme/router#2026 today.", "Please review acme router number 2026 today.", true, true, false, false, "f6a1a09c: intact horizontal space between repo and number"},
		{"extra_r3_repo_mkr", "EX-118", "Please review acme/router#2026 today.", "Please review acme router hash 2026 today.", true, true, false, false, "f6a1a09c: intact horizontal space between repo and hash"},
		{"extra_r3_repo_mkr", "EX-119", "Please review acme/router#2026 today.", "Please review acme router issue 2026 today.", true, true, false, false, "f6a1a09c: intact horizontal space between repo and issue"},
		{"extra_r3_repo_mkr", "EX-120", "Please review router#2026 today.", "Please review router number 2026 today.", false, false, false, false, "f6a1a09c: single-segment repo#N stays out of FI R3 (number)"},
		{"extra_r3_repo_mkr", "EX-121", "Please review router#2026 today.", "Please review router hash 2026 today.", false, false, false, false, "f6a1a09c: single-segment repo#N stays out of FI R3 (hash)"},
	}
}

func TestFIExplicitRehearsal_Pinned(t *testing.T) {
	mode := os.Getenv("VM12722_FI_REHEARSAL_MODE")
	if mode == "" {
		mode = "target"
	}

	// Literal target overrides under 8ff71795:
	// FI-02 and FI-08 stay REJECT (open unmarked collisions).
	keepOpen := map[string]bool{
		"FI-02": true,
		"FI-08": true,
	}
	// Literal AM accepts under 8ff71795: AM-04, 05, 06, 23, 25 (revised), 26, 27, 29.
	amAccept := map[string]bool{
		"AM-04": true,
		"AM-05": true,
		"AM-06": true,
		"AM-23": true,
		"AM-25": true,
		"AM-26": true,
		"AM-27": true,
		"AM-29": true,
	}

	prepPairs := fiTargetPairs()
	for i := range prepPairs {
		if keepOpen[prepPairs[i].id] {
			prepPairs[i].wantFwd = false
			prepPairs[i].wantRev = false
		}
	}
	ambigPairs := fiAmbiguousPairs()
	for i := range ambigPairs {
		w := amAccept[ambigPairs[i].id]
		ambigPairs[i].wantFwd = w
		ambigPairs[i].wantRev = w
	}
	extraPairs := fiExplicitExtraPairs()

	prepCounts := map[string]int{"TA": 0, "TR": 0, "FA": 0, "FR": 0}
	ambigCounts := map[string]int{"TA": 0, "TR": 0, "FA": 0, "FR": 0}
	extraCounts := map[string]int{"TA": 0, "TR": 0, "FA": 0, "FR": 0}
	totalCounts := map[string]int{"TA": 0, "TR": 0, "FA": 0, "FR": 0}
	groupCounts := map[string]map[string]int{}
	seen := map[string]bool{}
	var allResults []fiResult
	drifts := 0

	evalSlice := func(pairs []fiPair, bucket map[string]int) {
		for _, p := range pairs {
			if seen[p.id] {
				t.Fatalf("duplicate id %s", p.id)
			}
			seen[p.id] = true
			r := evalFIPair(t, p, false)
			if r.ExactDrift > 0 {
				drifts += r.ExactDrift
				t.Errorf("%s: exact drift %d (exact fwd=%q rev=%q, pinned fwd=%t rev=%t)",
					p.id, r.ExactDrift, r.ExactFwd, r.ExactRev, p.exactFwd, p.exactR)
			}
			for _, c := range []string{r.ClassFwd, r.ClassRev} {
				bucket[c]++
				totalCounts[c]++
				if groupCounts[p.group] == nil {
					groupCounts[p.group] = map[string]int{}
				}
				groupCounts[p.group][c]++
			}
			if mode == "target" && (r.Forward != p.wantFwd || r.Reverse != p.wantRev) {
				t.Errorf("%s (%s): %q <-> %q: got fwd=%t(%q) rev=%t(%q), want fwd=%t rev=%t (%s)",
					p.id, p.group, p.a, p.b, r.Forward, r.ForwardWhy, r.Reverse, r.ReverseWhy, p.wantFwd, p.wantRev, p.desc)
			}
			allResults = append(allResults, r)
		}
	}

	evalSlice(prepPairs, prepCounts)
	evalSlice(ambigPairs, ambigCounts)
	evalSlice(extraPairs, extraCounts)

	var names []string
	for g := range groupCounts {
		names = append(names, g)
	}
	sort.Strings(names)
	for _, g := range names {
		c := groupCounts[g]
		t.Logf("GROUP %s TA=%d TR=%d FA=%d FR=%d", g, c["TA"], c["TR"], c["FA"], c["FR"])
	}
	t.Logf("SUMMARY fi_explicit_r3 (%s): prep=%d/%d (TA=%d TR=%d FA=%d FR=%d) ambig=%d/%d (TA=%d TR=%d FA=%d FR=%d) extra=%d/%d (TA=%d TR=%d FA=%d FR=%d) total=%d/%d (TA=%d TR=%d FA=%d FR=%d) exact_drifts=%d",
		mode,
		len(prepPairs), 2*len(prepPairs), prepCounts["TA"], prepCounts["TR"], prepCounts["FA"], prepCounts["FR"],
		len(ambigPairs), 2*len(ambigPairs), ambigCounts["TA"], ambigCounts["TR"], ambigCounts["FA"], ambigCounts["FR"],
		len(extraPairs), 2*len(extraPairs), extraCounts["TA"], extraCounts["TR"], extraCounts["FA"], extraCounts["FR"],
		len(allResults), 2*len(allResults), totalCounts["TA"], totalCounts["TR"], totalCounts["FA"], totalCounts["FR"],
		drifts)

	if out := os.Getenv("VM12722_FI_REHEARSAL_OUT"); out != "" {
		snap := fiRehearsalSnap{
			Mode:        mode,
			PrepPairs:   len(prepPairs),
			PrepEvals:   2 * len(prepPairs),
			PrepCounts:  prepCounts,
			AmbigPairs:  len(ambigPairs),
			AmbigEvals:  2 * len(ambigPairs),
			AmbigCounts: ambigCounts,
			ExtraPairs:  len(extraPairs),
			ExtraEvals:  2 * len(extraPairs),
			ExtraCounts: extraCounts,
			TotalPairs:  len(allResults),
			TotalEvals:  2 * len(allResults),
			TotalCounts: totalCounts,
			ExactDrifts: drifts,
			Results:     allResults,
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

func TestFIExplicitRehearsal_Scaling(t *testing.T) {
	sizes := []int{50, 200, 800, 3200}
	workloads := []struct {
		name  string
		build func(reps int) (a, b string)
	}{
		{
			name: "digit_by_digit_matches",
			build: func(reps int) (string, string) {
				var a, b strings.Builder
				for i := 0; i < reps; i++ {
					if i > 0 {
						a.WriteByte(' ')
						b.WriteByte(' ')
					}
					a.WriteString("See #12698 now.")
					b.WriteString("See number one two six nine eight now.")
				}
				return a.String(), b.String()
			},
		},
		{
			name: "repo_qualified_matches",
			build: func(reps int) (string, string) {
				var a, b strings.Builder
				for i := 0; i < reps; i++ {
					if i > 0 {
						a.WriteByte(' ')
						b.WriteByte(' ')
					}
					a.WriteString("Tracked in ptone/scion#12698 today.")
					b.WriteString("Tracked in ptone scion number 12698 today.")
				}
				return a.String(), b.String()
			},
		},
		{
			name: "repo_qualified_am25_bare_digits",
			build: func(reps int) (string, string) {
				var a, b strings.Builder
				for i := 0; i < reps; i++ {
					if i > 0 {
						a.WriteByte(' ')
						b.WriteByte(' ')
					}
					a.WriteString("Tracked in ptone/scion#12698 today.")
					b.WriteString("Tracked in ptone scion 12698 today.")
				}
				return a.String(), b.String()
			},
		},
		{
			name: "adversarial_nearmiss_digits",
			build: func(reps int) (string, string) {
				var a, b strings.Builder
				for i := 0; i < reps; i++ {
					if i > 0 {
						a.WriteByte(' ')
						b.WriteByte(' ')
					}
					a.WriteString("number one two three four five 99 issue number zero one two number twenty six ninety-eight")
					b.WriteString("number one two three four five 99 issue number zero one two number twenty six ninety-eight")
				}
				return a.String(), b.String()
			},
		},
	}

	for _, wl := range workloads {
		var tokTimes []time.Duration
		for _, n := range sizes {
			a, b := wl.build(n)
			start := time.Now()
			ta := tokenizeWithKeys(a)
			tb := tokenizeWithKeys(b)
			tokDur := time.Since(start)
			if len(ta.tokens) == 0 || len(tb.tokens) == 0 {
				t.Fatalf("%s reps=%d: empty tokens", wl.name, n)
			}
			var verifyDur time.Duration
			var res VerifyReason
			if n <= 200 {
				vStart := time.Now()
				res = VerifyTranscript(a, b)
				verifyDur = time.Since(vStart)
				if res != VerifyOK {
					t.Fatalf("%s reps=%d: VerifyTranscript = %q, want VerifyOK", wl.name, n, res)
				}
			}
			tokTimes = append(tokTimes, tokDur)
			t.Logf("SCALING workload=%s reps=%d tokens_a=%d tokens_b=%d tokenize=%s verify=%s",
				wl.name, n, len(ta.tokens), len(tb.tokens), tokDur, verifyDur)
		}
		// Linear-scaling sanity bound: 64x input growth (50 -> 3200) must stay
		// well below quadratic (4096x). Allow generous 300x headroom for -race + CI jitter.
		base := tokTimes[0]
		if base < 50*time.Microsecond {
			base = 50 * time.Microsecond
		}
		ratio := float64(tokTimes[len(tokTimes)-1]) / float64(base)
		t.Logf("SCALING_RATIO workload=%s 50->3200 ratio=%.1fx (linear=64x, quadratic=4096x)", wl.name, ratio)
		if ratio > 300 {
			t.Errorf("workload %s tokenize scaling ratio %.1fx exceeds linear bound (300x for 64x input)", wl.name, ratio)
		}
	}
}
