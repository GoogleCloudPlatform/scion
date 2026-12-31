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
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

type am12Case struct {
	group    string
	id       string
	a, b     string
	wantFwd  bool
	wantRev  bool
	exactFwd bool
	exactRev bool
	note     string
}

type am12EvalRecord struct {
	Group     string `json:"group"`
	ID        string `json:"id"`
	Dir       string `json:"dir"`
	Want      bool   `json:"want"`
	Got       bool   `json:"got"`
	Reason    string `json:"reason"`
	Exact     bool   `json:"exact"`
	ExactWant bool   `json:"exact_want"`
	ExactRes  string `json:"exact_reason"`
}

func am12Cases() []am12Case {
	return []am12Case{
		// Equal digits: directly adjacent year+clock / clock+year losing both type cues.
		{"equal_digits", "AM12-EQ-01", "2026 20:26", "twenty twenty-six twenty twenty-six", false, false, false, false, "bare equal-digit year+clock vs consecutive spoken"},
		{"equal_digits", "AM12-EQ-02", "20:26 2026", "twenty twenty-six twenty twenty-six", false, false, false, false, "bare equal-digit clock+year vs consecutive spoken"},
		{"equal_digits", "AM12-EQ-03", "Check 2026 20:26 before merging.", "Check twenty twenty-six twenty twenty-six before merging.", false, false, false, false, "sentence equal-digit year+clock (AM-12)"},
		{"equal_digits", "AM12-EQ-04", "Check 20:26 2026 before merging.", "Check twenty twenty-six twenty twenty-six before merging.", false, false, false, false, "sentence equal-digit clock+year (AM-12 reversed)"},
		{"equal_digits", "AM12-EQ-05", "1930 19:30", "nineteen thirty nineteen thirty", false, false, false, false, "19xx equal-digit year+clock vs consecutive spoken"},
		{"equal_digits", "AM12-EQ-06", "19:30 1930", "nineteen thirty nineteen thirty", false, false, false, false, "19xx equal-digit clock+year vs consecutive spoken"},

		// Distinct digits & reversed order (do NOT rely on equal digits).
		{"distinct_digits", "AM12-DD-01", "2025 20:26", "twenty twenty-five twenty twenty-six", false, false, false, false, "distinct-digit year+clock vs consecutive spoken"},
		{"distinct_digits", "AM12-DD-02", "20:25 2026", "twenty twenty-five twenty twenty-six", false, false, false, false, "distinct-digit clock+year vs consecutive spoken"},
		{"distinct_digits", "AM12-DD-03", "1930 20:26", "nineteen thirty twenty twenty-six", false, false, false, false, "cross-century distinct year+clock"},
		{"distinct_digits", "AM12-DD-04", "19:30 2026", "nineteen thirty twenty twenty-six", false, false, false, false, "cross-century distinct clock+year"},
		{"distinct_digits", "AM12-DD-05", "Log 2025 20:26 now.", "Log twenty twenty-five twenty twenty-six now.", false, false, false, false, "sentence distinct-digit year+clock"},
		{"distinct_digits", "AM12-DD-06", "Log 20:25 2026 now.", "Log twenty twenty-five twenty twenty-six now.", false, false, false, false, "sentence distinct-digit clock+year"},
		{"distinct_digits", "AM12-DD-07", "2025, 20:26", "twenty twenty-five, twenty twenty-six", false, false, false, false, "punctuation-only gap still adjacent in token stream"},
		{"distinct_digits", "AM12-DD-08", "2025 20:26", "twenty twenty-five uh twenty twenty-six", false, false, false, false, "one-sided filler does not bypass AM-12"},
		{"distinct_digits", "AM12-DD-09", "20:25 2026", "twenty twenty-five um twenty twenty-six", false, false, false, false, "one-sided filler reversed does not bypass AM-12"},
		{"distinct_digits", "AM12-DD-10", "Please check the release log for 2025 20:26 before merging the final branch today.", "Please check the release log for twenty twenty-five uh twenty twenty-six before merging the final branch today.", false, false, false, false, "long sentence one-sided filler does not bypass AM-12"},
		{"distinct_digits", "AM12-DD-11", "Please check the release log for 20:25 2026 before merging the final branch today.", "Please check the release log for twenty twenty-five um twenty twenty-six before merging the final branch today.", false, false, false, false, "long sentence one-sided filler reversed does not bypass AM-12"},

		// Repeated values and longer runs (3+ consecutive adjacent pairs).
		{"longer_runs", "AM12-LR-01", "2026 20:26 2026", "twenty twenty-six twenty twenty-six twenty twenty-six", false, false, false, false, "3-run repeated y4+cc+y4"},
		{"longer_runs", "AM12-LR-02", "20:26 2026 20:26", "twenty twenty-six twenty twenty-six twenty twenty-six", false, false, false, false, "3-run repeated cc+y4+cc"},
		{"longer_runs", "AM12-LR-03", "2025 2026 20:27", "twenty twenty-five twenty twenty-six twenty twenty-seven", false, false, false, false, "3-run distinct y4+y4+cc"},
		{"longer_runs", "AM12-LR-04", "20:25 20:26 2027", "twenty twenty-five twenty twenty-six twenty twenty-seven", false, false, false, false, "3-run distinct cc+cc+y4"},
		{"longer_runs", "AM12-LR-05", "2025 20:26 2027", "2025 twenty twenty-six twenty twenty-seven", false, false, false, false, "3-run trailing adjacent cc+y4 both spoken"},
		{"longer_runs", "AM12-LR-06", "2025 20:26 2027", "twenty twenty-five twenty twenty-six 2027", false, false, false, false, "3-run leading adjacent y4+cc both spoken"},
		{"longer_runs", "AM12-LR-07", "2024 2025 20:26 2027", "twenty twenty-four twenty twenty-five twenty twenty-six twenty twenty-seven", false, false, false, false, "4-run containing adjacent y4+cc"},

		// Must preserve: verbatim identity.
		{"preserve_verbatim", "AM12-PR-01", "2026 20:26", "2026 20:26", true, true, true, true, "verbatim identity y4+cc"},
		{"preserve_verbatim", "AM12-PR-02", "20:26 2026", "20:26 2026", true, true, true, true, "verbatim identity cc+y4"},
		{"preserve_verbatim", "AM12-PR-03", "2025 20:26", "2025 20:26", true, true, true, true, "verbatim identity distinct y4+cc"},

		// Must preserve: standalone matches.
		{"preserve_standalone", "AM12-PR-04", "2026", "twenty twenty-six", true, true, false, false, "standalone year 2026"},
		{"preserve_standalone", "AM12-PR-05", "20:26", "twenty twenty-six", true, true, true, true, "standalone clock 20:26"},
		{"preserve_standalone", "AM12-PR-06", "1930", "nineteen thirty", true, true, false, false, "standalone year 1930"},
		{"preserve_standalone", "AM12-PR-07", "19:30", "nineteen thirty", true, true, true, true, "standalone clock 19:30"},

		// Must preserve: separated forms.
		{"preserve_separated", "AM12-PR-08", "2026 at 20:26", "twenty twenty-six at twenty twenty-six", true, true, false, false, "separated by 'at'"},
		{"preserve_separated", "AM12-PR-09", "20:26 in 2026", "twenty twenty-six in twenty twenty-six", true, true, false, false, "separated by 'in'"},
		{"preserve_separated", "AM12-PR-10", "2025 at 20:26", "twenty twenty-five at twenty twenty-six", true, true, false, false, "distinct separated by 'at'"},
		{"preserve_separated", "AM12-PR-11", "2025 and 20:26", "twenty twenty-five and twenty twenty-six", true, true, false, false, "distinct separated by 'and'"},
		{"preserve_separated", "AM12-PR-12", "2025 the 20:26", "twenty twenty-five the twenty twenty-six", true, true, false, false, "matched article on both sides separates"},

		// Must preserve: unchanged explicit clock or year alongside one spoken conversion.
		{"preserve_partial", "AM12-PR-13", "2026 20:26", "twenty twenty-six 20:26", true, true, false, false, "spoken year + explicit clock"},
		{"preserve_partial", "AM12-PR-14", "2026 20:26", "2026 twenty twenty-six", true, true, true, true, "explicit year + spoken clock"},
		{"preserve_partial", "AM12-PR-15", "20:26 2026", "twenty twenty-six 2026", true, true, true, true, "spoken clock + explicit year"},
		{"preserve_partial", "AM12-PR-16", "20:26 2026", "20:26 twenty twenty-six", true, true, false, false, "explicit clock + spoken year"},
		{"preserve_partial", "AM12-PR-17", "2025 20:26", "twenty twenty-five 20:26", true, true, false, false, "distinct spoken year + explicit clock"},
		{"preserve_partial", "AM12-PR-18", "2025 20:26", "2025 twenty twenty-six", true, true, true, true, "distinct explicit year + spoken clock"},
		{"preserve_partial", "AM12-PR-19", "2025 20:26 2027", "twenty twenty-five 20:26 twenty twenty-seven", true, true, false, false, "3-run middle clock explicit"},
		{"preserve_partial", "AM12-PR-20", "2025 20:26 2027", "2025 twenty twenty-six 2027", true, true, true, true, "3-run both years explicit"},
		{"preserve_partial", "AM12-PR-21", "2025 twenty twenty-six", "twenty twenty-five 20:26", true, true, false, false, "cross-side explicit cues preserved"},
		{"preserve_partial", "AM12-PR-22", "2025 20:26", "two thousand twenty-five twenty twenty-six", true, true, false, false, "cardinal spoken year preserves year cue"},

		// Must preserve: explicit typed swaps rejecting.
		{"preserve_swaps", "AM12-SW-01", "2026 20:26", "20:26 2026", false, false, false, false, "explicit equal-digit swap rejected"},
		{"preserve_swaps", "AM12-SW-02", "2025 20:26", "20:25 2026", false, false, false, false, "explicit distinct-digit type swap rejected"},
		{"preserve_swaps", "AM12-SW-03", "2025 20:26", "20:26 2025", false, false, false, false, "explicit value+type swap rejected"},
	}
}

func TestAM12_Suite(t *testing.T) {
	mode := os.Getenv("VM12722_AM12_MODE")
	if mode == "" {
		mode = "target"
	}
	cases := am12Cases()
	var recs []am12EvalRecord
	var ta, tr, fa, fr, exactDrifts int

	for _, tc := range cases {
		for _, dir := range []struct {
			name      string
			a, b      string
			want      bool
			exactWant bool
		}{
			{"fwd", tc.a, tc.b, tc.wantFwd, tc.exactFwd},
			{"rev", tc.b, tc.a, tc.wantRev, tc.exactRev},
		} {
			res := VerifyTranscript(dir.a, dir.b)
			got := res == VerifyOK
			exRes := VerifyExactTranscript(dir.a, dir.b)
			exGot := exRes == VerifyOK
			switch {
			case dir.want && got:
				ta++
			case !dir.want && !got:
				tr++
			case !dir.want && got:
				fa++
			case dir.want && !got:
				fr++
			}
			if exGot != dir.exactWant {
				exactDrifts++
				t.Errorf("%s (%s) exact drift: got=%v (%s) want=%v | a=%q b=%q", tc.id, dir.name, exGot, exRes, dir.exactWant, dir.a, dir.b)
			}
			if mode == "target" && got != dir.want {
				t.Errorf("%s (%s) [%s]: got=%v (%s) want=%v | a=%q b=%q (%s)", tc.id, dir.name, tc.group, got, res, dir.want, dir.a, dir.b, tc.note)
			}
			recs = append(recs, am12EvalRecord{
				Group:     tc.group,
				ID:        tc.id,
				Dir:       dir.name,
				Want:      dir.want,
				Got:       got,
				Reason:    string(res),
				Exact:     exGot,
				ExactWant: dir.exactWant,
				ExactRes:  string(exRes),
			})
		}
	}

	t.Logf("AM12_SUMMARY mode=%s pairs=%d evals=%d TA=%d TR=%d FA=%d FR=%d exact_drifts=%d",
		mode, len(cases), len(recs), ta, tr, fa, fr, exactDrifts)

	if out := os.Getenv("VM12722_AM12_OUT"); out != "" {
		b, err := json.MarshalIndent(recs, "", "  ")
		if err != nil {
			t.Fatalf("marshal json: %v", err)
		}
		if err := os.WriteFile(out, b, 0o644); err != nil {
			t.Fatalf("write %s: %v", out, err)
		}
	}
}

type sameTypeRecord struct {
	ID       string `json:"id"`
	A        string `json:"a"`
	B        string `json:"b"`
	Fwd      bool   `json:"fwd"`
	Rev      bool   `json:"rev"`
	FwdRes   string `json:"fwd_reason"`
	RevRes   string `json:"rev_reason"`
	ExactFwd bool   `json:"exact_fwd"`
	ExactRev bool   `json:"exact_rev"`
}

func TestAM12_SameTypeDoublesCharacterization(t *testing.T) {
	cases := []struct {
		id   string
		a, b string
	}{
		{"ST-01", "2025 2026", "twenty twenty-five twenty twenty-six"},
		{"ST-02", "2026 2026", "twenty twenty-six twenty twenty-six"},
		{"ST-03", "20:25 20:26", "twenty twenty-five twenty twenty-six"},
		{"ST-04", "20:26 20:26", "twenty twenty-six twenty twenty-six"},
		{"ST-05", "1930 1945", "nineteen thirty nineteen forty-five"},
		{"ST-06", "19:30 19:45", "nineteen thirty nineteen forty-five"},
		{"ST-07", "2024 2025 2026", "twenty twenty-four twenty twenty-five twenty twenty-six"},
		{"ST-08", "20:24 20:25 20:26", "twenty twenty-four twenty twenty-five twenty twenty-six"},
	}

	var recs []sameTypeRecord
	for _, tc := range cases {
		f := VerifyTranscript(tc.a, tc.b)
		r := VerifyTranscript(tc.b, tc.a)
		ef := VerifyExactTranscript(tc.a, tc.b)
		er := VerifyExactTranscript(tc.b, tc.a)
		rec := sameTypeRecord{
			ID:       tc.id,
			A:        tc.a,
			B:        tc.b,
			Fwd:      f == VerifyOK,
			Rev:      r == VerifyOK,
			FwdRes:   string(f),
			RevRes:   string(r),
			ExactFwd: ef == VerifyOK,
			ExactRev: er == VerifyOK,
		}
		recs = append(recs, rec)
		t.Logf("SAME_TYPE id=%s fwd=%v(%s) rev=%v(%s) exact_fwd=%v exact_rev=%v a=%q b=%q",
			rec.ID, rec.Fwd, rec.FwdRes, rec.Rev, rec.RevRes, rec.ExactFwd, rec.ExactRev, rec.A, rec.B)
	}

	if out := os.Getenv("VM12722_AM12_SAME_OUT"); out != "" {
		b, err := json.MarshalIndent(recs, "", "  ")
		if err != nil {
			t.Fatalf("marshal json: %v", err)
		}
		if err := os.WriteFile(out, b, 0o644); err != nil {
			t.Fatalf("write %s: %v", out, err)
		}
	}
}

func TestAM12_Scaling(t *testing.T) {
	sizes := []int{50, 200, 800, 3200}
	workloads := []struct {
		name  string
		build func(reps int) (a, b string)
		want  VerifyReason
	}{
		{
			name: "am12_separated_matches",
			build: func(reps int) (string, string) {
				var a, b strings.Builder
				for i := 0; i < reps; i++ {
					if i > 0 {
						a.WriteByte(' ')
						b.WriteByte(' ')
					}
					a.WriteString("In 2025 at 20:26 done.")
					b.WriteString("In twenty twenty-five at twenty twenty-six done.")
				}
				return a.String(), b.String()
			},
			want: VerifyOK,
		},
		{
			name: "am12_adjacent_rejects",
			build: func(reps int) (string, string) {
				var a, b strings.Builder
				for i := 0; i < reps; i++ {
					if i > 0 {
						a.WriteByte(' ')
						b.WriteByte(' ')
					}
					a.WriteString("2025 20:26")
					b.WriteString("twenty twenty-five twenty twenty-six")
				}
				return a.String(), b.String()
			},
			want: VerifyMismatch,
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
			if n <= 200 {
				vStart := time.Now()
				res := VerifyTranscript(a, b)
				verifyDur = time.Since(vStart)
				if res != wl.want {
					t.Fatalf("%s reps=%d: VerifyTranscript = %q, want %q", wl.name, n, res, wl.want)
				}
			}
			tokTimes = append(tokTimes, tokDur)
			t.Logf("SCALING workload=%s reps=%d tokens_a=%d tokens_b=%d tokenize=%s verify=%s",
				wl.name, n, len(ta.tokens), len(tb.tokens), tokDur, verifyDur)
		}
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
