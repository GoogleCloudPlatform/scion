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

// TestCombinedFN01FI_AM12Probe characterizes AM-12 and its reversed order
// (adjacent identical spoken pairs "2026 20:26" / "20:26 2026" <->
// "twenty twenty-six twenty twenty-six") in both directions for ordinary and
// exact verifiers, without mutating vm12722_fn_fi_joint_test.go.
func TestCombinedFN01FI_AM12Probe(t *testing.T) {
	cases := []struct {
		id   string
		a, b string
	}{
		{
			id: "AM-12-sentence",
			a:  "Check 2026 20:26 before merging.",
			b:  "Check twenty twenty-six twenty twenty-six before merging.",
		},
		{
			id: "AM-12-sentence-reversed",
			a:  "Check 20:26 2026 before merging.",
			b:  "Check twenty twenty-six twenty twenty-six before merging.",
		},
		{
			id: "AM-12-bare",
			a:  "2026 20:26",
			b:  "twenty twenty-six twenty twenty-six",
		},
		{
			id: "AM-12-bare-reversed",
			a:  "20:26 2026",
			b:  "twenty twenty-six twenty twenty-six",
		},
		{
			id: "AM-12-clock-vs-year-control",
			a:  "Check 2026 20:26 before merging.",
			b:  "Check 20:26 2026 before merging.",
		},
	}

	for _, tc := range cases {
		fwd := VerifyTranscript(tc.a, tc.b)
		rev := VerifyTranscript(tc.b, tc.a)
		exFwd := VerifyExactTranscript(tc.a, tc.b)
		exRev := VerifyExactTranscript(tc.b, tc.a)
		t.Logf("AM12_PROBE id=%s fwd=%s(ok=%v) rev=%s(ok=%v) exact_fwd=%s(ok=%v) exact_rev=%s(ok=%v) a=%q b=%q",
			tc.id, fwd, fwd == VerifyOK, rev, rev == VerifyOK,
			exFwd, exFwd == VerifyOK, exRev, exRev == VerifyOK, tc.a, tc.b)
	}
}

// TestCombinedFN01FI_Scaling checks linear tokenize scaling on combined FN-01 + FI workloads.
func TestCombinedFN01FI_Scaling(t *testing.T) {
	sizes := []int{50, 200, 800, 3200}
	workloads := []struct {
		name  string
		build func(reps int) (a, b string)
	}{
		{
			name: "combined_fn01_fi_matches",
			build: func(reps int) (string, string) {
				var a, b strings.Builder
				for i := 0; i < reps; i++ {
					if i > 0 {
						a.WriteByte(' ')
						b.WriteByte(' ')
					}
					a.WriteString("Fix acme/router#2026 in 2026 at 20:26.")
					b.WriteString("Fix acme router number two zero two six in twenty twenty-six at twenty twenty-six.")
				}
				return a.String(), b.String()
			},
		},
		{
			name: "combined_adversarial_nearmiss",
			build: func(reps int) (string, string) {
				var a, b strings.Builder
				for i := 0; i < reps; i++ {
					if i > 0 {
						a.WriteByte(' ')
						b.WriteByte(' ')
					}
					a.WriteString("number twenty twenty-six twenty sixty issue #2026 2026 acme router, number 2026")
					b.WriteString("number twenty twenty-six twenty sixty issue #2026 2026 acme router, number 2026")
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
			if n <= 200 {
				vStart := time.Now()
				res := VerifyTranscript(a, b)
				verifyDur = time.Since(vStart)
				if res != VerifyOK {
					t.Fatalf("%s reps=%d: VerifyTranscript = %q, want VerifyOK", wl.name, n, res)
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
