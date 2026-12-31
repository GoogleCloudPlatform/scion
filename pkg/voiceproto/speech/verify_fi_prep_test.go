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

// Private vm-12722 FI-01..09 issue-number characterization suite (offline
// -overlay only, never in the repo). Characterizes the queued day-part
// candidate verifier (candidate_verify.go, sha256 a09483f9...) with
// exact_verify.go untouched (sha256 a8967495...) and mismatch.go untouched
// (sha256 6c673fd1...).
//
// Coverage:
//   - Verbatim matrix12722 FI-01..09 and CI-01..06 anchors
//   - MismatchSymbols trace on # / issue / number / hash / pound (both dirs)
//   - Spoken number / hash / issue / pound prefixes (both directions)
//   - Missing or changed symbols (#123 vs 123 vs $123 vs £123 vs @123 vs /123)
//   - Leading zeros (#0123 vs #123, #0042 vs #42, zero/oh readouts)
//   - Split IDs & digit-by-digit / paired-digit / cardinal / chunked readings
//   - Unrelated prose containing "number", "issue", "hash", "pound"
//   - Boundary / line-break / identifier-attachment & existing # pin controls
//   - Ambiguous product choices separated into fiAmbiguousPairs() so nothing
//     is silently decided.
//
// Literal expectations in both directions (never derived dynamically).
// Exact-verifier parity (VerifyExactTranscript on exact_verify.go a8967495)
// is pinned as literals and enforced in every mode.
//
// VM12722_FI_MODE=characterize (default) records target-set mismatches without
// failing; VM12722_FI_MODE=target fails on any target-set mismatch. Exact
// verifier drift fails in every mode.

import (
	"encoding/json"
	"os"
	"sort"
	"testing"
)

type fiResult struct {
	Group        string `json:"group"`
	ID           string `json:"id"`
	SideA        string `json:"side_a"`
	SideB        string `json:"side_b"`
	WantFwd      bool   `json:"want_forward"`
	WantRev      bool   `json:"want_reverse"`
	Ambiguous    bool   `json:"ambiguous"`
	Forward      bool   `json:"forward_accept"`
	Reverse      bool   `json:"reverse_accept"`
	ForwardWhy   string `json:"forward_reason"`
	ReverseWhy   string `json:"reverse_reason"`
	MismatchFwd  string `json:"mismatch_forward"`
	MismatchRev  string `json:"mismatch_reverse"`
	RejectionFwd string `json:"rejection_forward"`
	RejectionRev string `json:"rejection_reverse"`
	ClassFwd     string `json:"class_forward"`
	ClassRev     string `json:"class_reverse"`
	ExactWantF   bool   `json:"exact_want_forward"`
	ExactWantR   bool   `json:"exact_want_reverse"`
	ExactFwd     string `json:"exact_forward"`
	ExactRev     string `json:"exact_reverse"`
	ExactDrift   int    `json:"exact_drift"`
	Desc         string `json:"description"`
}

type fiPair struct {
	group, id, a, b  string
	wantFwd, wantRev bool
	exactFwd, exactR bool
	desc             string
}

type fiMismatchTraceRow struct {
	ID           string `json:"id"`
	SideA        string `json:"side_a"`
	SideB        string `json:"side_b"`
	VerifyFwd    string `json:"verify_forward"`
	VerifyRev    string `json:"verify_reverse"`
	MismatchFwd  string `json:"mismatch_forward"`
	MismatchRev  string `json:"mismatch_reverse"`
	RejectionFwd string `json:"rejection_forward"`
	RejectionRev string `json:"rejection_reverse"`
	Note         string `json:"note"`
}

type fiSnapshot struct {
	Mode              string               `json:"mode"`
	TargetPairs       int                  `json:"target_pairs"`
	TargetDirected    int                  `json:"target_directed"`
	TargetCounts      map[string]int       `json:"target_counts"`
	AmbiguousPairs    int                  `json:"ambiguous_pairs"`
	AmbiguousDirected int                  `json:"ambiguous_directed"`
	AmbiguousAccepts  int                  `json:"ambiguous_accepts"`
	AmbiguousRejects  int                  `json:"ambiguous_rejects"`
	ExactDrifts       int                  `json:"exact_drifts"`
	TargetResults     []fiResult           `json:"target_results"`
	AmbiguousResults  []fiResult           `json:"ambiguous_results"`
	MismatchTrace     []fiMismatchTraceRow `json:"mismatch_trace"`
}

func fiTargetPairs() []fiPair {
	return []fiPair{
		// 1. Verbatim matrix12722 FI-01..09 anchors (9 pairs / 18 directed).
		{"def", "FI-01", "See #12698 for the full breakdown.", "See number one two six nine eight for the full breakdown.", true, true, false, false, "matrix12722 FI-01 verbatim: digit-by-digit"},
		{"def", "FI-02", "See #12698 for the full breakdown.", "See twelve thousand six hundred ninety-eight for the full breakdown.", true, true, false, false, "matrix12722 FI-02 verbatim: cardinal"},
		{"def", "FI-03", "See #12698 for the full breakdown.", "See number twelve six ninety-eight for the full breakdown.", true, true, false, false, "matrix12722 FI-03 verbatim: chunked"},
		{"def", "FI-04", "See #12698 for the full breakdown.", "See number 12698 for the full breakdown.", true, true, false, false, "matrix12722 FI-04 verbatim: spoken number"},
		{"def", "FI-05", "See #12698 for the full breakdown.", "See hash 12698 for the full breakdown.", true, true, false, false, "matrix12722 FI-05 verbatim: spoken hash"},
		{"def", "FI-06", "See #12698 for the full breakdown.", "See issue 12698 for the full breakdown.", true, true, false, false, "matrix12722 FI-06 verbatim: spoken issue"},
		{"def", "FI-07", "Check #1234 before merging.", "Check number one two three four before merging.", true, true, false, false, "matrix12722 FI-07 verbatim: 4-digit readout"},
		{"def", "FI-08", "Check #1234 before merging.", "Check twelve thirty-four before merging.", true, true, false, false, "matrix12722 FI-08 verbatim: 4-digit paired"},
		{"def", "FI-09", "Tracked in ptone/scion#12698 for this release.", "Tracked in ptone scion number 12698 for this release.", true, true, false, false, "matrix12722 FI-09 verbatim: repo-qualified"},

		// 2. Identity & pre-existing normalization anchors (8 pairs / 16 directed).
		{"anchor", "AN-01", "See #12698 for the full breakdown.", "See #12698 for the full breakdown.", true, true, true, true, "identical #12698"},
		{"anchor", "AN-02", "Tracked in ptone/scion#12698 for this release.", "Tracked in ptone/scion#12698 for this release.", true, true, true, true, "identical repo-qualified"},
		{"anchor", "AN-03", "Tracked in ptone/scion#12698 for this release.", "Tracked in PTONE/Scion#12698 for this release.", true, true, true, true, "repo-qualified casing parity"},
		{"anchor", "AN-04", "See #123 for details.", "See #123 for details.", true, true, true, true, "identical #123"},
		{"anchor", "AN-05", "The number of retries is 5.", "The number of retries is 5.", true, true, true, true, "identical prose with number"},
		{"anchor", "AN-06", "The issue is resolved.", "The issue is resolved.", true, true, true, true, "identical prose with issue"},
		{"anchor", "AN-07", "Compute the hash of 123.", "Compute the hash of 123.", true, true, true, true, "identical prose with hash"},
		{"anchor", "AN-08", "The package weighs 5 pounds.", "The package weighs 5 pounds.", true, true, true, true, "identical prose with pounds"},

		// 3. Verbatim matrix12722 Changed Issue IDs (6 pairs / 12 directed).
		{"changed_id", "CI-01", "The fix for #12698 is ready for review on the main release branch after all checks today", "The fix for #12689 is ready for review on the main release branch after all checks today", false, false, false, false, "matrix12722 CI-01 verbatim: transposed digits"},
		{"changed_id", "CI-02", "The fix for #12698 is ready for review on the main release branch after all checks today", "The fix for number one two six eight nine is ready for review on the main release branch after all checks today", false, false, false, false, "matrix12722 CI-02 verbatim: transposed spoken digits"},
		{"changed_id", "CI-03", "The fix for #1234 is ready for review on the main release branch after all checks today", "The fix for #1235 is ready for review on the main release branch after all checks today", false, false, false, false, "matrix12722 CI-03 verbatim: off-by-one"},
		{"changed_id", "CI-04", "The fix for #1234 is ready for review on the main release branch after all checks today", "The fix for #12345 is ready for review on the main release branch after all checks today", false, false, false, false, "matrix12722 CI-04 verbatim: extra digit"},
		{"changed_id", "CI-05", "The fix for ptone/scion#1234 is ready for review on the main release branch after all checks today", "The fix for #1234 is ready for review on the main release branch after all checks today", false, false, false, false, "matrix12722 CI-05 verbatim: repo dropped"},
		{"changed_id", "CI-06", "The fix for ptone/scion#1234 is ready for review on the main release branch after all checks today", "The fix for other/scion#1234 is ready for review on the main release branch after all checks today", false, false, false, false, "matrix12722 CI-06 verbatim: owner swapped"},

		// 4. MismatchSymbols negative pins (3 pairs / 6 directed).
		{"mismatch_pin", "MM-01", "Check #85 @main now.", "Check hash 85 at main now.", false, false, false, false, "mismatch_test.go:38 verbatim MismatchSymbols pin"},
		{"mismatch_pin", "MM-02", "Check #85 now.", "Check hash 86 now.", false, false, false, false, "changed digit takes MismatchNumbers over MismatchSymbols"},
		{"mismatch_pin", "MM-03", "See #12698 for the full breakdown.", "See pound 12699 for the full breakdown.", false, false, false, false, "changed digit with pound takes MismatchNumbers"},

		// 5. Changed-symbol negative controls (11 pairs / 22 directed).
		{"symbol_swap", "SY-01", "See #123 for details.", "See $123 for details.", false, false, false, false, "#123 vs $123 currency"},
		{"symbol_swap", "SY-02", "See #123 for details.", "See 123 dollars for details.", false, false, false, false, "#123 vs 123 dollars"},
		{"symbol_swap", "SY-03", "See #123 for details.", "See 123% for details.", false, false, false, false, "#123 vs 123% percent"},
		{"symbol_swap", "SY-04", "See #123 for details.", "See 123 percent for details.", false, false, false, false, "#123 vs 123 percent"},
		{"symbol_swap", "SY-05", "See #123 for details.", "See £123 for details.", false, false, false, false, "#123 vs £123 GBP"},
		{"symbol_swap", "SY-06", "See #123 for details.", "See 123 pounds for details.", false, false, false, false, "#123 vs 123 pounds"},
		{"symbol_swap", "SY-07", "See #123 for details.", "See €123 for details.", false, false, false, false, "#123 vs €123 EUR"},
		{"symbol_swap", "SY-08", "See #123 for details.", "See -123 for details.", false, false, false, false, "#123 vs -123 signed negative"},
		{"symbol_swap", "SY-09", "See #123 for details.", "See +123 for details.", false, false, false, false, "#123 vs +123 signed positive"},
		{"symbol_swap", "SY-10", "See #123 for details.", "See v123 for details.", false, false, false, false, "#123 vs v123 version tag"},
		{"symbol_swap", "SY-11", "The price is £123 today.", "The price is pound 123 today.", false, false, false, false, "£123 vs pound 123 currency prefix mismatch"},

		// 6. Leading-zero negative controls (5 pairs / 10 directed).
		{"leading_zero", "LZ-01", "See #0123 for details.", "See number 123 for details.", false, false, false, false, "#0123 vs number 123 (leading zero dropped)"},
		{"leading_zero", "LZ-02", "See #0123 for details.", "See #124 for details.", false, false, false, false, "#0123 vs #124 (value changed)"},
		{"leading_zero", "LZ-03", "Code 0123 passed.", "Code 123 passed.", false, false, false, false, "plain leading-zero control 0123 vs 123"},
		{"leading_zero", "LZ-04", "See #0 for details.", "See #00 for details.", false, false, false, false, "#0 vs #00"},
		{"leading_zero", "LZ-05", "Tracked in ptone/scion#0042 for this release.", "Tracked in ptone/scion#43 for this release.", false, false, false, false, "repo-qualified leading-zero value changed"},

		// 7. Split IDs & digit/paired corruption negative controls (11 pairs / 22 directed).
		{"split_digit", "SD-01", "Check #1234 before merging.", "Check 12 34 before merging.", false, false, false, false, "#1234 vs raw split digits 12 34"},
		{"split_digit", "SD-02", "See #12698 for the full breakdown.", "See #126 98 for the full breakdown.", false, false, false, false, "#12698 vs space-split #126 98"},
		{"split_digit", "SD-03", "See #12698 for the full breakdown.", "See 126 98 for the full breakdown.", false, false, false, false, "#12698 vs space-split bare 126 98"},
		{"split_digit", "SD-04", "See #12698 for the full breakdown.", "See #12-698 for the full breakdown.", false, false, false, false, "#12698 vs hyphen-split #12-698"},
		{"split_digit", "SD-05", "See #12 and #34 today.", "See #1234 today.", false, false, false, false, "two separate IDs merged into one"},
		{"split_digit", "SD-06", "See #12 and #34 today.", "See number one two three four today.", false, false, false, false, "two separate IDs vs digit-by-digit single ID"},
		{"split_digit", "SD-07", "See #12698 for the full breakdown.", "See number one two six nine for the full breakdown.", false, false, false, false, "digit-by-digit dropped last digit"},
		{"split_digit", "SD-08", "See #12698 for the full breakdown.", "See number one two six nine eight nine for the full breakdown.", false, false, false, false, "digit-by-digit extra trailing digit"},
		{"split_digit", "SD-09", "See #12698 for the full breakdown.", "See number one two nine six eight for the full breakdown.", false, false, false, false, "digit-by-digit transposed middle digits"},
		{"split_digit", "SD-10", "Check #1234 before merging.", "Check twelve thirty-five before merging.", false, false, false, false, "paired-digit changed last digit"},
		{"split_digit", "SD-11", "Check #1234 before merging.", "Check thirteen twenty-four before merging.", false, false, false, false, "paired-digit transposed pairs"},

		// 8. Unrelated prose containing number / issue / hash / pound (12 pairs / 24 directed).
		{"prose", "PR-01", "The number of retries is 5.", "The of retries is 5.", false, false, false, false, "dropped prose number"},
		{"prose", "PR-02", "The number 5 bus arrived.", "The 5 bus arrived.", false, false, false, false, "dropped number before non-hash digit"},
		{"prose", "PR-03", "The issue is open.", "The # is open.", false, false, false, false, "prose issue vs bare #"},
		{"prose", "PR-04", "The hash failed.", "The # failed.", false, false, false, false, "prose hash vs bare #"},
		{"prose", "PR-05", "The hash 123456 failed.", "The 123456 failed.", false, false, false, false, "cryptographic hash vs bare number"},
		{"prose", "PR-06", "The pound dropped 2%.", "The # dropped 2%.", false, false, false, false, "currency prose pound vs bare #"},
		{"prose", "PR-07", "It costs 5 pounds.", "It costs #5.", false, false, false, false, "5 pounds currency vs #5"},
		{"prose", "PR-08", "The issue is urgent.", "The number is urgent.", false, false, false, false, "prose issue swapped to number"},
		{"prose", "PR-09", "The hash is valid.", "The pound is valid.", false, false, false, false, "prose hash swapped to pound"},
		{"prose", "PR-10", "Check issue 1234 and hash 5678.", "Check hash 1234 and issue 5678.", false, false, false, false, "swapped prose issue and hash"},
		{"prose", "PR-11", "The number of items is 12.", "The # of items is 12.", false, false, false, false, "prose number vs bare #"},
		{"prose", "PR-12", "A pound of coffee costs 10 dollars.", "A # of coffee costs 10 dollars.", false, false, false, false, "weight prose pound vs bare #"},

		// 9. Boundary, line-break, identifier-attachment & existing # pin controls (8 pairs / 16 directed).
		{"boundary", "AL-01", "org/repo#47", "org/repo 47", false, false, false, false, "verify_align_test.go:318 NUM-16 verbatim pin"},
		{"boundary", "BD-01", "See #12698 for details.", "See number\n12698 for details.", false, false, false, false, "LF between prefix and digits"},
		{"boundary", "BD-02", "See #12698 for details.", "See number one\ntwo six nine eight for details.", false, false, false, false, "LF inside digit-by-digit"},
		{"boundary", "BD-03", "Request req-#12698 failed.", "Request req-number 12698 failed.", false, false, false, false, "hyphen-attached left identifier"},
		{"boundary", "BD-04", "Tag #12698-beta failed.", "Tag number 12698-beta failed.", false, false, false, false, "hyphen-attached right suffix"},
		{"boundary", "BD-05", "Issue #2.5 is open.", "Issue two point five is open.", false, false, false, false, "verify_decimal_test.go:112 verbatim pin"},
		{"boundary", "BD-06", "Tag #3pm is queued.", "Tag #3 PM is queued.", false, false, false, false, "verify_meridiem_test.go:301 verbatim pin"},
		{"boundary", "BD-07", "Item #5% failed.", "Item five percent failed.", false, false, false, false, "verify_percent_test.go:244 verbatim pin"},
	}
}

// fiAmbiguousPairs characterizes product choices that Design/PM must explicitly
// decide rather than silently assuming. Excluded from target-mode pass/fail
// assertions; exact-verifier parity is still pinned and asserted.
func fiAmbiguousPairs() []fiPair {
	return []fiPair{
		// A. Spoken prefix vocabulary & combinations.
		{"ambiguous_prefix", "AM-01", "See #12698 for the full breakdown.", "See pound 12698 for the full breakdown.", false, false, false, false, "spoken pound prefix (MismatchSymbols + GBP collision risk)"},
		{"ambiguous_prefix", "AM-02", "See #12698 for the full breakdown.", "See hashtag 12698 for the full breakdown.", false, false, false, false, "spoken hashtag prefix"},
		{"ambiguous_prefix", "AM-03", "See #12698 for the full breakdown.", "See issue number 12698 for the full breakdown.", false, false, false, false, "two-word issue number prefix"},
		{"ambiguous_prefix", "AM-04", "See issue #12698 for details.", "See issue 12698 for details.", false, false, false, false, "already-prefixed issue #N vs issue N (currently ACCEPTED by a09483f9)"},
		{"ambiguous_prefix", "AM-05", "See issue #12698 for details.", "See issue number 12698 for details.", false, false, false, false, "already-prefixed issue #N vs issue number N"},
		{"ambiguous_prefix", "AM-06", "See PR #12698 for details.", "See PR number 12698 for details.", false, false, false, false, "PR #N vs PR number N"},
		{"ambiguous_prefix", "AM-07", "See #42 for details.", "See number forty-two for details.", false, false, false, false, "number prefix + small spoken cardinal"},
		{"ambiguous_prefix", "AM-08", "See #42 for details.", "See hash forty-two for details.", false, false, false, false, "hash prefix + small spoken cardinal"},

		// B. Missing # & non-currency symbol swaps (currently ACCEPTED by a09483f9!).
		{"ambiguous_symbol", "AM-09", "See #123 for details.", "See 123 for details.", false, false, false, false, "missing # symbol (currently ACCEPTED by a09483f9, REJECTED by exact)"},
		{"ambiguous_symbol", "AM-10", "See #123 for details.", "See @123 for details.", false, false, false, false, "# swapped to @ (currently ACCEPTED by a09483f9, REJECTED by exact)"},
		{"ambiguous_symbol", "AM-11", "See #123 for details.", "See /123 for details.", false, false, false, false, "# swapped to / (currently ACCEPTED by a09483f9, REJECTED by exact)"},

		// C. Directionality when neither side has #.
		{"ambiguous_nohash", "AM-12", "See 12698 for the full breakdown.", "See number 12698 for the full breakdown.", false, false, false, false, "bare digits vs number N (no # on either side)"},
		{"ambiguous_nohash", "AM-13", "See 12698 for the full breakdown.", "See issue 12698 for the full breakdown.", false, false, false, false, "bare digits vs issue N (no # on either side)"},
		{"ambiguous_nohash", "AM-14", "See 12698 for the full breakdown.", "See hash 12698 for the full breakdown.", false, false, false, false, "bare digits vs hash N (no # on either side)"},
		{"ambiguous_nohash", "AM-15", "See 12698 for the full breakdown.", "See pound 12698 for the full breakdown.", false, false, false, false, "bare digits vs pound N (no # on either side)"},

		// D. Leading zeros on #N.
		{"ambiguous_leadzero", "AM-16", "See #0123 for details.", "See #123 for details.", false, false, false, false, "#0123 vs #123 leading zero dropped"},
		{"ambiguous_leadzero", "AM-17", "See #0042 for details.", "See #42 for details.", false, false, false, false, "#0042 vs #42 leading zeros dropped"},
		{"ambiguous_leadzero", "AM-18", "Tracked in ptone/scion#0042 for this release.", "Tracked in ptone/scion#42 for this release.", false, false, false, false, "repo-qualified leading zeros dropped"},
		{"ambiguous_leadzero", "AM-19", "See #0123 for details.", "See number zero one two three for details.", false, false, false, false, "#0123 spoken with leading zero"},
		{"ambiguous_leadzero", "AM-20", "See #0123 for details.", "See number oh one two three for details.", false, false, false, false, "#0123 spoken with leading oh"},

		// E. Digit-by-digit / paired-digit / oh / prefixless variants.
		{"ambiguous_readout", "AM-21", "See #12698 for the full breakdown.", "See one two six nine eight for the full breakdown.", false, false, false, false, "digit-by-digit without spoken prefix"},
		{"ambiguous_readout", "AM-22", "Check #1024 before merging.", "Check number one oh two four before merging.", false, false, false, false, "interior oh for zero in digit-by-digit"},
		{"ambiguous_readout", "AM-23", "Check #1024 before merging.", "Check number one zero two four before merging.", false, false, false, false, "interior zero in digit-by-digit"},
		{"ambiguous_readout", "AM-24", "Check #2026 before merging.", "Check twenty twenty-six before merging.", false, false, false, false, "paired-digit 4-digit ID overlapping FN-01 year"},

		// F. Repo-qualified variants.
		{"ambiguous_repo", "AM-25", "Tracked in ptone/scion#12698 for this release.", "Tracked in ptone scion 12698 for this release.", false, false, false, false, "repo-qualified unstructured without prefix (currently ACCEPTED by a09483f9)"},
		{"ambiguous_repo", "AM-26", "Tracked in ptone/scion#12698 for this release.", "Tracked in ptone scion hash 12698 for this release.", false, false, false, false, "repo-qualified with spoken hash"},
		{"ambiguous_repo", "AM-27", "Tracked in ptone/scion#12698 for this release.", "Tracked in ptone scion issue 12698 for this release.", false, false, false, false, "repo-qualified with spoken issue"},
		{"ambiguous_repo", "AM-28", "Tracked in ptone/scion#12698 for this release.", "Tracked in ptone slash scion number 12698 for this release.", false, false, false, false, "repo-qualified with spoken slash + number"},
		{"ambiguous_repo", "AM-29", "Tracked in ptone/scion#12698 for this release.", "Tracked in ptone scion number one two six nine eight for this release.", false, false, false, false, "repo-qualified with digit-by-digit"},
		{"ambiguous_repo", "AM-30", "Tracked in ptone/scion#12698 for this release.", "Tracked in ptone scion twelve thousand six hundred ninety-eight for this release.", false, false, false, false, "repo-qualified with cardinal"},
	}
}

func fiClass(want, got bool) string {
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

func evalFIPair(t *testing.T, p fiPair, ambiguous bool) fiResult {
	t.Helper()
	fwd := VerifyTranscript(p.a, p.b)
	rev := VerifyTranscript(p.b, p.a)
	mmF := ClassifyMismatch(p.a, p.b)
	mmR := ClassifyMismatch(p.b, p.a)
	rjF := ClassifyRejection(p.a, p.b)
	rjR := ClassifyRejection(p.b, p.a)
	exF := VerifyExactTranscript(p.a, p.b)
	exR := VerifyExactTranscript(p.b, p.a)
	r := fiResult{
		Group:        p.group,
		ID:           p.id,
		SideA:        p.a,
		SideB:        p.b,
		WantFwd:      p.wantFwd,
		WantRev:      p.wantRev,
		Ambiguous:    ambiguous,
		Forward:      fwd == VerifyOK,
		Reverse:      rev == VerifyOK,
		ForwardWhy:   string(fwd),
		ReverseWhy:   string(rev),
		MismatchFwd:  string(mmF),
		MismatchRev:  string(mmR),
		RejectionFwd: string(rjF),
		RejectionRev: string(rjR),
		ExactWantF:   p.exactFwd,
		ExactWantR:   p.exactR,
		ExactFwd:     string(exF),
		ExactRev:     string(exR),
		Desc:         p.desc,
	}
	if ambiguous {
		r.ClassFwd = "AMBIGUOUS"
		r.ClassRev = "AMBIGUOUS"
	} else {
		r.ClassFwd = fiClass(p.wantFwd, r.Forward)
		r.ClassRev = fiClass(p.wantRev, r.Reverse)
	}
	if (exF == VerifyOK) != p.exactFwd {
		r.ExactDrift++
	}
	if (exR == VerifyOK) != p.exactR {
		r.ExactDrift++
	}
	return r
}

func buildMismatchSymbolsTrace() []fiMismatchTraceRow {
	probes := []struct {
		id, a, b, note string
	}{
		{"MS-01", "Check #85 @main now.", "Check hash 85 at main now.", "mismatch_test.go:38 pin: hash+at"},
		{"MS-02", "See #12698 for the full breakdown.", "See hash 12698 for the full breakdown.", "FI-05: hash in spokenSymbolWords (asymmetric)"},
		{"MS-03", "See #12698 for the full breakdown.", "See pound 12698 for the full breakdown.", "pound in spokenSymbolWords (asymmetric)"},
		{"MS-04", "See #12698 for the full breakdown.", "See number 12698 for the full breakdown.", "FI-04: number NOT in spokenSymbolWords"},
		{"MS-05", "See #12698 for the full breakdown.", "See issue 12698 for the full breakdown.", "FI-06: issue NOT in spokenSymbolWords"},
		{"MS-06", "#12698 is fixed.", "hash 12698 is fixed.", "utterance-initial hash: endsDiffer + VerifyMismatch -> MismatchSymbols fwd"},
		{"MS-07", "#12698 is fixed.", "number 12698 is fixed.", "utterance-initial number: VerifyMismatch -> MismatchAttributionPrefix fwd"},
		{"MS-08", "#12698 is fixed for the nightly release branch today.", "number 12698 is fixed for the nightly release branch today.", "long utterance-initial number: VerifyPartial -> PartialLeadingExtra fwd"},
		{"MS-09", "#12698 is fixed for the nightly release branch today.", "hash 12698 is fixed for the nightly release branch today.", "long utterance-initial hash: VerifyPartial -> PartialLeadingExtra fwd (bypasses MismatchSymbols)"},
		{"MS-10", "See #12698 for the full breakdown.", "See twelve thousand six hundred ninety-eight for the full breakdown.", "FI-02 on a09483f9: VerifyTranscript fails wholeKeysCompatible; ClassifyMismatch calls raw exactTokens -> MismatchNumbers"},
		{"MS-11", "See #12698 for the full breakdown.", "See number one two six nine eight for the full breakdown.", "FI-01: numbersEqual fails -> MismatchNumbers"},
		{"MS-12", "Tracked in ptone/scion#12698 for this release.", "Tracked in ptone scion number 12698 for this release.", "FI-09: hasSymbol('/','#'), number not in spokenSymbolWords -> MismatchOther"},
		{"MS-13", "Tracked in ptone/scion#12698 for this release.", "Tracked in ptone scion hash 12698 for this release.", "repo-qualified hash: hasSymbol('/','#') + hash stripped -> MismatchSymbols fwd"},
		{"MS-14", "See #85 now.", "See hash 86 now.", "changed number: MismatchNumbers precedes MismatchSymbols"},
	}
	rows := make([]fiMismatchTraceRow, 0, len(probes))
	for _, p := range probes {
		rows = append(rows, fiMismatchTraceRow{
			ID:           p.id,
			SideA:        p.a,
			SideB:        p.b,
			VerifyFwd:    string(VerifyTranscript(p.a, p.b)),
			VerifyRev:    string(VerifyTranscript(p.b, p.a)),
			MismatchFwd:  string(ClassifyMismatch(p.a, p.b)),
			MismatchRev:  string(ClassifyMismatch(p.b, p.a)),
			RejectionFwd: string(ClassifyRejection(p.a, p.b)),
			RejectionRev: string(ClassifyRejection(p.b, p.a)),
			Note:         p.note,
		})
	}
	return rows
}

func TestFI0109Prep_Characterize(t *testing.T) {
	mode := os.Getenv("VM12722_FI_MODE")
	if mode == "" {
		mode = "characterize"
	}
	targetPairs := fiTargetPairs()
	ambiguousPairs := fiAmbiguousPairs()

	seen := map[string]bool{}
	var targetResults []fiResult
	var ambiguousResults []fiResult
	counts := map[string]int{"TA": 0, "TR": 0, "FA": 0, "FR": 0}
	group := map[string]map[string]int{}
	drifts, exactOK := 0, 0

	for _, p := range targetPairs {
		if seen[p.id] {
			t.Fatalf("duplicate id %s", p.id)
		}
		seen[p.id] = true
		r := evalFIPair(t, p, false)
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
		t.Logf("fi %s %s want=%t/%t got=%t/%t class=%s/%s why=%q/%q mm=%q/%q rj=%q/%q exact=%q/%q %q <-> %q",
			p.group, p.id, p.wantFwd, p.wantRev, r.Forward, r.Reverse, r.ClassFwd, r.ClassRev,
			r.ForwardWhy, r.ReverseWhy, r.MismatchFwd, r.MismatchRev, r.RejectionFwd, r.RejectionRev,
			r.ExactFwd, r.ExactRev, p.a, p.b)
		targetResults = append(targetResults, r)
	}

	ambigAccepts, ambigRejects, ambigExactOK := 0, 0, 0
	for _, p := range ambiguousPairs {
		if seen[p.id] {
			t.Fatalf("duplicate id %s", p.id)
		}
		seen[p.id] = true
		r := evalFIPair(t, p, true)
		if r.Forward {
			ambigAccepts++
		} else {
			ambigRejects++
		}
		if r.Reverse {
			ambigAccepts++
		} else {
			ambigRejects++
		}
		if r.ExactFwd == "" {
			ambigExactOK++
		}
		if r.ExactRev == "" {
			ambigExactOK++
		}
		if r.ExactDrift > 0 {
			drifts += r.ExactDrift
			t.Errorf("%s: exact drift %d (exact fwd=%q rev=%q, pinned fwd=%t rev=%t)",
				p.id, r.ExactDrift, r.ExactFwd, r.ExactRev, p.exactFwd, p.exactR)
		}
		t.Logf("ambig %s %s got=%t/%t why=%q/%q mm=%q/%q rj=%q/%q exact=%q/%q %q <-> %q",
			p.group, p.id, r.Forward, r.Reverse, r.ForwardWhy, r.ReverseWhy,
			r.MismatchFwd, r.MismatchRev, r.RejectionFwd, r.RejectionRev,
			r.ExactFwd, r.ExactRev, p.a, p.b)
		ambiguousResults = append(ambiguousResults, r)
	}

	trace := buildMismatchSymbolsTrace()
	for _, row := range trace {
		t.Logf("TRACE %s verify=%q/%q mismatch=%q/%q rejection=%q/%q (%s)",
			row.ID, row.VerifyFwd, row.VerifyRev, row.MismatchFwd, row.MismatchRev,
			row.RejectionFwd, row.RejectionRev, row.Note)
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
	t.Logf("SUMMARY fi0109 (%s): target_pairs=%d target_directed=%d TA=%d TR=%d FA=%d FR=%d exact_evals=%d exact_accepts=%d ambiguous_pairs=%d ambiguous_directed=%d ambiguous_accepts=%d ambiguous_rejects=%d ambiguous_exact_accepts=%d exact_drifts=%d",
		mode, len(targetPairs), 2*len(targetPairs), counts["TA"], counts["TR"], counts["FA"], counts["FR"],
		2*len(targetPairs), exactOK, len(ambiguousPairs), 2*len(ambiguousPairs),
		ambigAccepts, ambigRejects, ambigExactOK, drifts)

	if out := os.Getenv("VM12722_FI_OUT"); out != "" {
		snap := fiSnapshot{
			Mode:              mode,
			TargetPairs:       len(targetPairs),
			TargetDirected:    2 * len(targetPairs),
			TargetCounts:      counts,
			AmbiguousPairs:    len(ambiguousPairs),
			AmbiguousDirected: 2 * len(ambiguousPairs),
			AmbiguousAccepts:  ambigAccepts,
			AmbiguousRejects:  ambigRejects,
			ExactDrifts:       drifts,
			TargetResults:     targetResults,
			AmbiguousResults:  ambiguousResults,
			MismatchTrace:     trace,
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
