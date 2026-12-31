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

// Private vm-12722 CMP-POS-10 / compound-decimal boundary controls (offline
// -overlay only, never in the repo). Characterizes the #8227 decimal verifier
// (verify.go sha256 050b1362...) against the target behaviour of the held
// compound-decimal follow-up:
//
//   - compound integer parts before "point" ("one hundred fifty point five"
//     <-> "150.5"), including CMP-POS-10 verbatim;
//   - pre-existing mixed digit/word compound forms ("100 point 5" <->
//     "one hundred point five") compared against CS-31;
//   - adversarial boundary negatives (signs, integer/fraction digits,
//     trailing zeros, multi-dot, cross-scale "and", identifiers, raw line
//     breaks, spaced "can not");
//   - exact-verifier parity: VerifyExactTranscript verdicts are pinned as
//     literals (cmpPos10ExactAccept). exactTokens shares foldNumbers with
//     verify.go, so exact folds per-token spoken numbers by design ("five" ->
//     "5", "one hundred" -> "100"); a pair that differs only that way, or in
//     whitespace, is exact-accepted. Any other exact accept is drift.
//
// Every expectation is a literal. Rows with decision=true carry a provisional
// want that needs a Design decision before the follow-up is built.
//
// VM12722_CMPPOS10_MODE=characterize (default) records mismatches without
// failing; VM12722_CMPPOS10_MODE=target fails on any mismatch (use against a
// candidate fix). Exact-verifier drift fails in every mode.

import (
	"encoding/json"
	"os"
	"sort"
	"testing"
)

type cmpPos10Result struct {
	Group      string `json:"group"`
	ID         string `json:"id"`
	SideA      string `json:"side_a"`
	SideB      string `json:"side_b"`
	Want       bool   `json:"want"`
	Decision   bool   `json:"decision"`
	Forward    bool   `json:"forward_accept"`
	Reverse    bool   `json:"reverse_accept"`
	ForwardWhy string `json:"forward_reason"`
	ReverseWhy string `json:"reverse_reason"`
	ClassFwd   string `json:"class_forward"`
	ClassRev   string `json:"class_reverse"`
	ExactFwd   string `json:"exact_forward"`
	ExactRev   string `json:"exact_reverse"`
	ExactDrift int    `json:"exact_drift"`
	Desc       string `json:"description"`
}

type cmpPos10Pair struct {
	group, id, a, b string
	want, decision  bool
	desc            string
}

func cmpPos10Pairs() []cmpPos10Pair {
	const D = true // provisional want, Design decision needed
	return []cmpPos10Pair{
		// 1. Compound integer part before "point" (target positives).
		{"cmppos", "CMP-POS-10", "Average took 150.5 seconds.", "Average took one hundred fifty point five seconds.", true, false, "compound-prep fixture verbatim"},
		{"cmppos", "CP-01", "Latency was 100.5 seconds.", "Latency was one hundred point five seconds.", true, false, "bare hundred"},
		{"cmppos", "CP-02", "Latency was 150.5 seconds.", "Latency was one hundred fifty point five seconds.", true, false, "hundred plus tens"},
		{"cmppos", "CP-03", "Processed 1,250.5 units.", "Processed one thousand two hundred fifty point five units.", true, false, "grouped thousand"},
		{"cmppos", "CP-04", "Latency was 200.05 seconds.", "Latency was two hundred point zero five seconds.", true, false, "leading zero in fraction"},
		{"cmppos", "CP-05", "Processed 1,000.5 units.", "Processed one thousand point five units.", true, false, "bare thousand"},
		{"cmppos", "CP-06", "Latency was 105.25 seconds.", "Latency was one hundred five point two five seconds.", true, false, "hundred plus ones, two fraction digits"},
		{"cmppos", "CP-07", "Latency was 125.5 seconds.", "Latency was one hundred twenty-five point five seconds.", true, false, "hyphenated tens-ones tail"},
		{"cmppos", "CP-08", "Offset is -150.5 milliseconds.", "Offset is -one hundred fifty point five milliseconds.", true, false, "sign kept"},
		{"cmppos", "CP-09", "Latency was 100.50 seconds.", "Latency was one hundred point five zero seconds.", true, false, "trailing zero spoken"},
		{"cmppos", "CP-10", "Average took 150.5.", "Average took one hundred fifty point five.", true, false, "utterance-final"},
		{"cmppos", "CP-11", "150.5 seconds elapsed.", "One hundred fifty point five seconds elapsed.", true, false, "utterance-initial, capitalized"},
		{"cmppos", "CP-12", "Processed 2,000.0 units.", "Processed two thousand point zero units.", true, false, "zero fraction spoken"},
		{"cmppos", "CP-13", "Processed 1250.5 units.", "Processed one thousand two hundred fifty point five units.", true, false, "ungrouped thousand"},
		{"cmppos", "CP-14", "Ran 150.5 and 150.5 seconds.", "Ran one hundred fifty point five and one hundred fifty point five seconds.", true, false, "repeated value"},
		{"cmppos", "CP-15", "Step 3, 150.5 seconds elapsed.", "Step 3, one hundred fifty point five seconds elapsed.", true, false, "independent number before"},

		// Non-compound controls that must stay accepted (regression guard).
		{"control", "CT-01", "It took 150 seconds total.", "It took one hundred fifty seconds total.", true, false, "whole R2 compound"},
		{"control", "CT-02", "Processed 1,250 units.", "Processed one thousand two hundred fifty units.", true, false, "whole R2 grouped compound"},
		{"control", "CT-03", "Latency is 3.5 seconds.", "Latency is three point five seconds.", true, false, "simple decimal"},
		{"control", "CT-04", "Latency is 25.5 seconds.", "Latency is twenty-five point five seconds.", true, false, "tens-ones decimal"},
		{"control", "CT-05", "Latency is 2.04 seconds.", "Latency is two point zero four seconds.", true, false, "CMP-POS-04"},
		{"control", "CT-06", "Latency is 100.5 seconds.", "Latency is 100.5 seconds.", true, false, "identical literal"},
		{"control", "CT-07", "Latency is one hundred point five seconds.", "Latency is one hundred point five seconds.", true, false, "identical spoken"},

		// 2. Mixed digit/word forms vs CS-31.
		{"cs31", "CS-31", "two hundred, and three point five", "200, and 3 point 5", false, false, "approved pin"},
		{"cs31", "CS-31-S1", "Latency is three point five seconds.", "Latency is 3 point 5 seconds.", false, false, "approved pin"},
		{"cs31", "CS-31-S3", "Latency is 3 point 5 seconds.", "Latency is 3 point 5 seconds.", true, false, "identical mixed form, approved"},
		{"cs31", "CS-31-M1", "Latency is 3 point 5 seconds.", "Latency is three point 5 seconds.", false, D, "simple analogue of MX-03 (word int, digit fraction)"},
		{"mixed", "MX-01", "Latency is 100 point 5 seconds.", "Latency is one hundred point five seconds.", false, D, "compound analogue of CS-31-S1"},
		{"mixed", "MX-02", "Latency is 150 point 5 seconds.", "Latency is one hundred fifty point five seconds.", false, D, "compound analogue of CS-31-S1"},
		{"mixed", "MX-03", "Latency is 100 point 5 seconds.", "Latency is one hundred point 5 seconds.", false, D, "word compound int, digit fraction"},
		{"mixed", "MX-04", "Latency is 100.5 seconds.", "Latency is 100 point 5 seconds.", false, false, "mixed never folds to the literal (CS-31-S2 analogue)"},
		{"mixed", "MX-05", "Latency is 100.5 seconds.", "Latency is one hundred point 5 seconds.", false, false, "half-spoken never folds to the literal"},
		{"mixed", "MX-06", "Processed 1,250 point 5 units.", "Processed one thousand two hundred fifty point five units.", false, D, "grouped thousand mixed"},
		{"mixed", "MX-07", "Latency is 100 point 5 seconds.", "Latency is 100 point 5 seconds.", true, false, "identical mixed form"},
		{"mixed", "MX-08", "Latency is 150 point 5 seconds.", "Latency is one hundred fifteen point five seconds.", false, false, "mixed, altered integer"},
		{"mixed", "MX-09", "Latency is 100 point 5 seconds.", "Latency is one hundred point six seconds.", false, false, "mixed, altered fraction"},
		{"mixed", "MX-10", "Latency is 100 point 5 seconds.", "Latency is one hundred point five zero seconds.", false, false, "mixed, extra zero"},

		// 3. Adversarial negatives.
		{"sign", "NS-01", "Offset is -100.5 ms.", "Offset is one hundred point five ms.", false, false, "sign dropped"},
		{"sign", "NS-02", "Offset is 100.5 ms.", "Offset is -one hundred point five ms.", false, false, "sign added"},
		{"sign", "NS-03", "Offset is -150.5 ms.", "Offset is +one hundred fifty point five ms.", false, false, "sign flipped"},
		{"sign", "NS-04", "Offset is 100.5 ms.", "Offset is one hundred point -five ms.", false, false, "sign inside fraction"},
		{"sign", "NS-05", "Offset is 150.5 ms.", "Offset is one hundred -fifty point five ms.", false, false, "sign inside integer"},
		{"intdig", "NI-01", "Latency was 100.5 seconds.", "Latency was two hundred point five seconds.", false, false, "hundreds digit"},
		{"intdig", "NI-02", "Latency was 150.5 seconds.", "Latency was one hundred fifteen point five seconds.", false, false, "fifty vs fifteen"},
		{"intdig", "NI-03", "Latency was 150.5 seconds.", "Latency was one hundred five point five seconds.", false, false, "dropped tens"},
		{"intdig", "NI-04", "Processed 1,250.5 units.", "Processed one thousand two hundred fifteen point five units.", false, false, "thousand tail"},
		{"intdig", "NI-05", "Processed 1,250.5 units.", "Processed two hundred fifty point five units.", false, false, "dropped thousand"},
		{"intdig", "NI-06", "Latency was 150.5 seconds.", "Latency was fifty point five seconds.", false, false, "dropped hundred"},
		{"intdig", "NI-07", "Latency was 150.5 seconds.", "Latency was one fifty point five seconds.", false, false, "colloquial one fifty"},
		{"fracdig", "NF-01", "Latency was 100.5 seconds.", "Latency was one hundred point six seconds.", false, false, "fraction digit"},
		{"fracdig", "NF-02", "Latency was 200.05 seconds.", "Latency was two hundred point five seconds.", false, false, "dropped fraction zero"},
		{"fracdig", "NF-03", "Latency was 150.25 seconds.", "Latency was one hundred fifty point five two seconds.", false, false, "fraction order"},
		{"fracdig", "NF-04", "Latency was 150.5 seconds.", "Latency was one hundred fifty point fifty seconds.", false, false, "multi-digit fraction word"},
		{"fracdig", "NF-05", "Latency was 150.5 seconds.", "Latency was one hundred fifty seconds.", false, false, "dropped fraction"},
		{"zeros", "NZ-01", "Latency was 100.50 seconds.", "Latency was one hundred point five seconds.", false, false, "dropped trailing zero"},
		{"zeros", "NZ-02", "Latency was 100.5 seconds.", "Latency was one hundred point five zero seconds.", false, false, "extra spoken zero"},
		{"zeros", "NZ-03", "Latency was 100.50 seconds.", "Latency was 100.5 seconds.", false, false, "literal trailing zero"},
		{"zeros", "NZ-04", "Latency was 200.0 seconds.", "Latency was two hundred seconds.", false, false, "zero fraction dropped"},
		{"multidot", "NM-01", "Version 1.2.3 shipped.", "Version one point two point three shipped.", false, false, "version string"},
		{"multidot", "NM-02", "Version 100.5.1 shipped.", "Version one hundred point five point one shipped.", false, false, "compound version"},
		{"multidot", "NM-03", "Version 150.5 shipped.", "Version one hundred fifty point five point five shipped.", false, false, "chained point"},
		{"multidot", "NM-04", "Version 100..5 shipped.", "Version one hundred point five shipped.", false, false, "double dot"},
		{"multidot", "NM-05", "Version 1,250.5.0 shipped.", "Version one thousand two hundred fifty point five point zero shipped.", false, false, "grouped version"},
		{"andscale", "NA-01", "two hundred and three point five", "203.5", false, D, "under-100 and tail before point (R2: compound before point is one number)"},
		{"andscale", "NA-02", "two hundred and three point five", "200 and 3.5", false, false, "split reading of and tail"},
		{"andscale", "NA-03", "Took one hundred and fifty point five seconds.", "Took 150.5 seconds.", false, D, "and plus tens tail before point"},
		{"andscale", "NA-04", "two thousand and three point five", "2003.5", false, D, "thousand and tail"},
		{"andscale", "NA-05", "two hundred and three thousand point five", "203000.5", false, false, "cross-scale ambiguous chain"},
		{"andscale", "NA-06", "two hundred and three thousand point five", "200 and 3000.5", false, false, "cross-scale split"},
		{"andscale", "NA-07", "one thousand and one hundred point five", "1,100.5", false, false, "additive cross-scale"},
		{"andscale", "NA-08", "one thousand and one hundred point five", "1000 and 100.5", false, false, "additive cross-scale split"},
		{"andscale", "NA-09", "two hundred, and three point five", "203.5", false, false, "comma separates"},
		{"ident", "ND-01", "Request req-100.5 failed.", "Request req-one hundred point five failed.", false, false, "attached id"},
		{"ident", "ND-02", "Request req-100.5 failed.", "Request req one hundred point five failed.", false, false, "attached vs spaced spoken"},
		{"ident", "ND-03", "Package pkg_150.5 failed.", "Package pkg_one hundred fifty point five failed.", false, false, "underscore id"},
		{"ident", "ND-04", "Package pkg_150.5 failed.", "Package pkg one hundred fifty point five failed.", false, false, "underscore vs spaced spoken"},
		{"ident", "ND-05", "Tag v1.2.3 shipped.", "Tag v one point two point three shipped.", false, false, "semver"},
		{"ident", "ND-06", "Tag v100.5 shipped.", "Tag v one hundred point five shipped.", false, false, "v-prefixed compound"},
		{"ident", "ND-07", "Build 100.5-rc1 shipped.", "Build one hundred point five-rc1 shipped.", false, false, "suffix-attached"},
		{"ident", "ND-08", "Host 10.0.0.150 is down.", "Host ten point zero point zero point one hundred fifty is down.", false, false, "dotted quad"},
		{"linebreak", "NL-01", "Latency was one hundred\npoint five seconds.", "Latency was 100.5 seconds.", false, false, "break before point"},
		{"linebreak", "NL-02", "Latency was one hundred fifty point\nfive seconds.", "Latency was 150.5 seconds.", false, false, "break after point"},
		{"linebreak", "NL-03", "Latency was one\nhundred point five seconds.", "Latency was 100.5 seconds.", false, false, "break inside integer"},
		{"linebreak", "NL-04", "Processed one thousand two hundred\r\nfifty point five units.", "Processed 1,250.5 units.", false, false, "CRLF inside integer"},
		{"linebreak", "NL-05", "Latency was 100\npoint 5 seconds.", "Latency was one hundred point five seconds.", false, false, "mixed form with break"},
		{"held", "NH-01", "The job cannot finish in 150.5 seconds.", "The job can not finish in one hundred fifty point five seconds.", false, false, "spaced can not held"},
		{"held", "NH-02", "The job can't finish in 100.5 seconds.", "The job can not finish in one hundred point five seconds.", false, false, "spaced can not held, can't"},
	}
}

// cmpPos10ExactAccept lists the only pairs VerifyExactTranscript accepts (both
// directions). The first four are byte-identical; the rest differ only in
// per-token spoken-number spelling or whitespace.
var cmpPos10ExactAccept = map[string]bool{
	"CT-06": true, "CT-07": true, "CS-31-S3": true, "MX-07": true,
	"CS-31": true, "CS-31-S1": true, "CS-31-M1": true, "MX-01": true, "MX-03": true, "NL-05": true,
}

func cmpPos10Class(want, got bool) string {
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

func TestCmpPos10Prep_Controls(t *testing.T) {
	mode := os.Getenv("VM12722_CMPPOS10_MODE")
	if mode == "" {
		mode = "characterize"
	}
	pairs := cmpPos10Pairs()
	seen := map[string]bool{}
	var results []cmpPos10Result
	counts := map[string]int{}
	group := map[string]map[string]int{}
	drifts, identical, exactOK := 0, 0, 0
	for _, p := range pairs {
		if seen[p.id] {
			t.Fatalf("duplicate id %s", p.id)
		}
		seen[p.id] = true
		fwd := VerifyTranscript(p.a, p.b)
		rev := VerifyTranscript(p.b, p.a)
		exF := VerifyExactTranscript(p.a, p.b)
		exR := VerifyExactTranscript(p.b, p.a)
		r := cmpPos10Result{
			Group: p.group, ID: p.id, SideA: p.a, SideB: p.b, Want: p.want, Decision: p.decision,
			Forward: fwd == VerifyOK, Reverse: rev == VerifyOK,
			ForwardWhy: string(fwd), ReverseWhy: string(rev),
			ExactFwd: string(exF), ExactRev: string(exR), Desc: p.desc,
		}
		r.ClassFwd = cmpPos10Class(p.want, r.Forward)
		r.ClassRev = cmpPos10Class(p.want, r.Reverse)
		// Exact parity: verdict must match the literal pin.
		if p.a == p.b {
			identical++
		}
		for _, ex := range []VerifyReason{exF, exR} {
			if ex == VerifyOK {
				exactOK++
			}
			if (ex == VerifyOK) != cmpPos10ExactAccept[p.id] {
				r.ExactDrift++
			}
		}
		if r.ExactDrift > 0 {
			drifts += r.ExactDrift
			t.Errorf("%s: exact drift %d (exact fwd=%q rev=%q, pinned accept=%t)", p.id, r.ExactDrift, exF, exR, cmpPos10ExactAccept[p.id])
		}
		for _, c := range []string{r.ClassFwd, r.ClassRev} {
			counts[c]++
			if group[p.group] == nil {
				group[p.group] = map[string]int{}
			}
			group[p.group][c]++
		}
		if mode == "target" && (r.Forward != p.want || r.Reverse != p.want) {
			t.Errorf("%s: %q <-> %q: got fwd=%t rev=%t, want %t (%s)", p.id, p.a, p.b, r.Forward, r.Reverse, p.want, p.desc)
		}
		t.Logf("cmppos10 %s %s want=%t decision=%t got=%t/%t class=%s/%s why=%q/%q %q <-> %q",
			p.group, p.id, p.want, p.decision, r.Forward, r.Reverse, r.ClassFwd, r.ClassRev, fwd, rev, p.a, p.b)
		results = append(results, r)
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
	t.Logf("SUMMARY cmppos10 (%s): pairs=%d directed=%d TA=%d TR=%d FA=%d FR=%d exact_evals=%d exact_accepts=%d identical_pairs=%d exact_drifts=%d",
		mode, len(pairs), 2*len(pairs), counts["TA"], counts["TR"], counts["FA"], counts["FR"], 2*len(pairs), exactOK, identical, drifts)
	if out := os.Getenv("VM12722_CMPPOS10_OUT"); out != "" {
		b, err := json.MarshalIndent(results, "", "  ")
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		if err := os.WriteFile(out, append(b, '\n'), 0o644); err != nil {
			t.Fatalf("write %s: %v", out, err)
		}
	}
}
