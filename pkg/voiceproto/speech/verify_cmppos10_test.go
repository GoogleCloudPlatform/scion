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

// Private vm-12722 CMP-POS-10 rehearsal extra controls (offline -overlay
// only, never in the repo). Literal wants for the approved D1/D2/D3 decisions
// beyond the 87-pair prep fixture:
//
//   - identical half-spoken and mixed forms stay accepted (MX-07 family);
//   - half-spoken conversions are rejected against the mixed digit form and
//     the written decimal, in both simple and compound shapes;
//   - D3: an "and" tail before "point" matches neither 203.5, 200 and 3.5,
//     nor the mixed 203 point 5, but matches itself;
//   - ordinary whole-number "and" and the comma-separated CS-32 positive;
//   - every fractional digit, including final zeros, is preserved.
//
// VM12722_CMPPOS10X_MODE=candidate fails on any want mismatch; the default
// (characterize) only records. Exact verdicts are written to the JSON
// snapshot and compared base vs candidate (differential oracle).

import (
	"encoding/json"
	"os"
	"testing"
)

type cmpPos10XPair struct {
	group, id, a, b string
	want            bool
	desc            string
}

func cmpPos10XPairs() []cmpPos10XPair {
	return []cmpPos10XPair{
		// Identical forms (must stay accepted).
		{"ident", "XI-01", "Latency is three point 5 seconds.", "Latency is three point 5 seconds.", true, "identical simple half-spoken"},
		{"ident", "XI-02", "Latency is one hundred point 5 seconds.", "Latency is one hundred point 5 seconds.", true, "identical compound half-spoken"},
		{"ident", "XI-03", "Latency is twenty-five point 5 seconds.", "Latency is twenty-five point 5 seconds.", true, "identical tens-ones half-spoken"},
		{"ident", "XI-04", "Processed 1,250 point 5 units.", "Processed 1,250 point 5 units.", true, "identical grouped mixed"},
		{"ident", "XI-05", "two hundred and three point five", "two hundred and three point five", true, "identical D3 ambiguous"},
		{"ident", "XI-06", "two hundred and three point 5", "two hundred and three point 5", true, "identical D3 half-spoken"},
		{"ident", "XI-07", "Latency is one hundred fifty point five seconds.", "Latency is one hundred fifty point five seconds.", true, "identical compound spoken"},
		{"ident", "XI-08", "Latency is 100 point five seconds.", "Latency is 100 point five seconds.", true, "identical digit int, spoken fraction"},

		// Half-spoken conversions (D2: reject).
		{"half", "XH-01", "Latency is 3.5 seconds.", "Latency is three point 5 seconds.", false, "simple half-spoken vs literal"},
		{"half", "XH-02", "Latency is three point five seconds.", "Latency is three point 5 seconds.", false, "spoken vs half-spoken"},
		{"half", "XH-03", "Latency is one hundred point five seconds.", "Latency is one hundred point 5 seconds.", false, "compound spoken vs half-spoken"},
		{"half", "XH-04", "Latency is 125 point 5 seconds.", "Latency is one hundred twenty-five point 5 seconds.", false, "hyphen compound half-spoken vs mixed"},
		{"half", "XH-05", "Processed 1,250 point 5 units.", "Processed one thousand two hundred fifty point 5 units.", false, "grouped half-spoken vs mixed"},
		{"half", "XH-06", "Latency is 25 point 5 seconds.", "Latency is twenty-five point 5 seconds.", false, "tens-ones half-spoken vs mixed"},
		{"half", "XH-07", "Latency is 0 point 5 seconds.", "Latency is zero point 5 seconds.", false, "zero half-spoken vs mixed"},
		{"half", "XH-08", "Latency is 3 point 05 seconds.", "Latency is three point 05 seconds.", false, "multi-digit literal fraction"},

		// D1: mixed compound conversions (reject).
		{"mixed", "XM-01", "Processed 1000 point 5 units.", "Processed one thousand point five units.", false, "bare thousand mixed"},
		{"mixed", "XM-02", "Latency is 200 point 05 seconds.", "Latency is two hundred point zero five seconds.", false, "mixed leading-zero fraction"},
		{"mixed", "XM-03", "Latency is 100 point 5 seconds.", "Latency is 100.5 seconds.", false, "mixed vs literal"},

		// D3: "and" tail before point (reject conversions).
		{"andscale", "XA-01", "two hundred and three point five", "203 point 5", false, "D3 vs mixed"},
		{"andscale", "XA-02", "two hundred and three point 5", "203.5", false, "D3 half-spoken vs literal"},
		{"andscale", "XA-03", "two hundred and three point 5", "203 point 5", false, "D3 half-spoken vs mixed"},
		{"andscale", "XA-04", "two hundred and three point five", "two hundred three point five", false, "D3 vs no-and compound"},
		{"andscale", "XA-05", "Took one hundred and fifty point five seconds.", "Took 100 and 50.5 seconds.", false, "D3 split tens"},

		// Ordinary whole "and" and CS-32 (accept).
		{"whole", "XW-01", "two hundred and fifty", "250", true, "whole and tail"},
		{"whole", "XW-02", "It took one hundred and five seconds.", "It took 105 seconds.", true, "whole and ones tail"},
		{"whole", "XW-03", "two thousand and twenty-six", "2026", true, "thousand and tail"},
		{"whole", "XW-04", "two hundred, and three point five", "200, and 3.5", true, "CS-32 comma-separated positive"},
		{"whole", "XW-05", "Latency is two hundred fifty point five seconds, then three point five.", "Latency is 250.5 seconds, then 3.5.", true, "compound then simple decimal"},
		{"whole", "XW-06", "It took one hundred fifty seconds, about 3 point 5 percent.", "It took 150 seconds, about 3 point 5 percent.", true, "whole then identical mixed"},

		// Final zeros preserved.
		{"zeros", "XZ-01", "Latency was 100.500 seconds.", "Latency was one hundred point five zero zero seconds.", true, "two final zeros"},
		{"zeros", "XZ-02", "Latency was 100.500 seconds.", "Latency was one hundred point five zero seconds.", false, "one final zero dropped"},
		{"zeros", "XZ-03", "Processed 1,000.0 units.", "Processed one thousand point zero units.", true, "zero fraction thousand"},
		{"zeros", "XZ-04", "Processed 1,000.00 units.", "Processed one thousand point zero units.", false, "zero fraction digit dropped"},
		{"zeros", "XZ-05", "Latency was 150.05 seconds.", "Latency was one hundred fifty point zero five seconds.", true, "leading fraction zero"},
		{"zeros", "XZ-06", "Latency was 150.5 seconds.", "Latency was one hundred fifty point zero five seconds.", false, "leading fraction zero added"},
	}
}

type cmpPos10XResult struct {
	Group      string `json:"group"`
	ID         string `json:"id"`
	SideA      string `json:"side_a"`
	SideB      string `json:"side_b"`
	Want       bool   `json:"want"`
	Forward    bool   `json:"forward_accept"`
	Reverse    bool   `json:"reverse_accept"`
	ForwardWhy string `json:"forward_reason"`
	ReverseWhy string `json:"reverse_reason"`
	ClassFwd   string `json:"class_forward"`
	ClassRev   string `json:"class_reverse"`
	ExactFwd   string `json:"exact_forward"`
	ExactRev   string `json:"exact_reverse"`
	Desc       string `json:"description"`
}

func TestCmpPos10Rehearsal_Extra(t *testing.T) {
	mode := os.Getenv("VM12722_CMPPOS10X_MODE")
	if mode == "" {
		mode = "characterize"
	}
	seen := map[string]bool{}
	counts := map[string]int{}
	var results []cmpPos10XResult
	pairs := cmpPos10XPairs()
	for _, p := range pairs {
		if seen[p.id] {
			t.Fatalf("duplicate id %s", p.id)
		}
		seen[p.id] = true
		fwd := VerifyTranscript(p.a, p.b)
		rev := VerifyTranscript(p.b, p.a)
		r := cmpPos10XResult{
			Group: p.group, ID: p.id, SideA: p.a, SideB: p.b, Want: p.want,
			Forward: fwd == VerifyOK, Reverse: rev == VerifyOK,
			ForwardWhy: string(fwd), ReverseWhy: string(rev),
			ExactFwd: string(VerifyExactTranscript(p.a, p.b)), ExactRev: string(VerifyExactTranscript(p.b, p.a)),
			Desc: p.desc,
		}
		r.ClassFwd = cmpPos10Class(p.want, r.Forward)
		r.ClassRev = cmpPos10Class(p.want, r.Reverse)
		counts[r.ClassFwd]++
		counts[r.ClassRev]++
		if mode == "candidate" && (r.Forward != p.want || r.Reverse != p.want) {
			t.Errorf("%s: %q <-> %q: got fwd=%t rev=%t, want %t (%s)", p.id, p.a, p.b, r.Forward, r.Reverse, p.want, p.desc)
		}
		t.Logf("cmppos10x %s %s want=%t got=%t/%t class=%s/%s why=%q/%q exact=%q/%q", p.group, p.id, p.want, r.Forward, r.Reverse, r.ClassFwd, r.ClassRev, fwd, rev, r.ExactFwd, r.ExactRev)
		results = append(results, r)
	}
	t.Logf("SUMMARY cmppos10x (%s): pairs=%d directed=%d TA=%d TR=%d FA=%d FR=%d", mode, len(pairs), 2*len(pairs), counts["TA"], counts["TR"], counts["FA"], counts["FR"])
	if out := os.Getenv("VM12722_CMPPOS10X_OUT"); out != "" {
		b, err := json.MarshalIndent(results, "", "  ")
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		if err := os.WriteFile(out, append(b, '\n'), 0o644); err != nil {
			t.Fatalf("write %s: %v", out, err)
		}
	}
}
