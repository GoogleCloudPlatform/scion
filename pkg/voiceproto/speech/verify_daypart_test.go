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

// Private vm-12722 FT-02/04/14 day-part time rehearsal suite (offline -overlay
// only, never in the repo). Pins all 85 prep pairs under approved Design spec
// b59036bc (66 TA / 104 TR directed: 10 anchor + 48 target day-part + 8
// UD-01..04 accepts; 102 target + 2 UD-05 rejects) plus extra repeated-5PM,
// identity, and boundary controls.
//
// VM12722_DAYPART_REHEARSAL_MODE=characterize (default) records TA/TR/FA/FR
// and fails only on exact-verifier drift.
// VM12722_DAYPART_REHEARSAL_MODE=target fails on any mismatch against literal
// expectations as well as any exact-verifier drift.

import (
	"encoding/json"
	"os"
	"sort"
	"testing"
)

type dayPartRehearsalResult struct {
	Set        string `json:"set"`
	Group      string `json:"group"`
	ID         string `json:"id"`
	SideA      string `json:"side_a"`
	SideB      string `json:"side_b"`
	WantFwd    bool   `json:"want_forward"`
	WantRev    bool   `json:"want_reverse"`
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

type dayPartRehearsalSnapshot struct {
	Mode        string                   `json:"mode"`
	PrepPairs   int                      `json:"prep_pairs"`
	PrepCounts  map[string]int           `json:"prep_counts"`
	ExtraPairs  int                      `json:"extra_pairs"`
	ExtraCounts map[string]int           `json:"extra_counts"`
	TotalPairs  int                      `json:"total_pairs"`
	TotalCounts map[string]int           `json:"total_counts"`
	ExactDrifts int                      `json:"exact_drifts"`
	Results     []dayPartRehearsalResult `json:"results"`
}

// dayPartAll85PrepPairs returns all 85 prep pairs with literal b59036bc wants:
// 80 target pairs from dayPartTargetPairs() plus UD-01..04 (accept both ways)
// and UD-05 (reject both ways).
func dayPartAll85PrepPairs() []dayPartPair {
	pairs := append([]dayPartPair(nil), dayPartTargetPairs()...)
	pairs = append(pairs,
		dayPartPair{"five_evening", "UD-01", "The call starts at 5 PM today.", "The call starts at five in the evening today.", true, true, false, false, "b59036bc: 5 PM <-> five in the evening"},
		dayPartPair{"five_evening", "UD-02", "The call starts at 5 p.m. today.", "The call starts at five in the evening today.", true, true, false, false, "b59036bc: 5 p.m. <-> five in the evening"},
		dayPartPair{"five_evening", "UD-03", "The call starts at 5pm today.", "The call starts at five in the evening today.", true, true, false, false, "b59036bc: 5pm <-> five in the evening"},
		dayPartPair{"five_evening", "UD-04", "The call starts at 5 PM today.", "The call starts at 5 in the evening today.", true, true, false, false, "b59036bc: 5 PM <-> 5 in the evening"},
		dayPartPair{"five_evening_reject", "UD-05", "The call starts at five in the evening today.", "The call starts at five in the afternoon today.", false, false, false, false, "b59036bc: five in the evening <-> five in the afternoon rejected"},
	)
	return pairs
}

// dayPartExtraControlPairs adds repeated 5 PM cases with swapped explicit
// parts, identity controls, and boundary/timezone controls (literal wants).
func dayPartExtraControlPairs() []dayPartPair {
	return []dayPartPair{
		// Identity controls for 5 PM day-part expressions.
		{"extra_identity", "EX-01", "The call starts at five in the evening today.", "The call starts at five in the evening today.", true, true, true, true, "identical five in the evening"},
		{"extra_identity", "EX-02", "The call starts at 5 in the evening today.", "The call starts at five in the evening today.", true, true, true, true, "digit vs spoken hour in identical evening phrase"},
		{"extra_identity", "EX-03", "The call starts at five in the afternoon today.", "The call starts at 5 in the afternoon today.", true, true, true, true, "spoken vs digit hour in identical afternoon phrase"},
		{"extra_identity", "EX-04", "Sync at five in the afternoon and five in the evening today.", "Sync at five in the afternoon and five in the evening today.", true, true, true, true, "repeated 5 PM day-parts identical order"},
		{"extra_identity", "EX-05", "Sync at 5 in the evening and five in the afternoon today.", "Sync at five in the evening and 5 in the afternoon today.", true, true, true, true, "repeated 5 PM day-parts digit/spoken identity preserving order"},

		// Repeated 5 PM cases: swapped explicit parts & missing explicit AM/PM counterpart.
		{"extra_rep5_reject", "EX-06", "Sync at five in the afternoon and five in the evening today.", "Sync at five in the evening and five in the afternoon today.", false, false, false, false, "repeated 5 PM swapped explicit day-parts rejected"},
		{"extra_rep5_reject", "EX-07", "Sync at 5 PM and five in the evening today.", "Sync at 5 PM and five in the afternoon today.", false, false, false, false, "second position replaces evening with afternoon without PM counterpart"},
		{"extra_rep5_reject", "EX-08", "Sync at five in the evening and 5 PM today.", "Sync at five in the afternoon and 5 PM today.", false, false, false, false, "first position replaces evening with afternoon without PM counterpart"},
		{"extra_rep5_reject", "EX-09", "The call starts at 5 in the evening today.", "The call starts at 5 in the afternoon today.", false, false, false, false, "digit-hour five in the evening vs five in the afternoon rejected"},
		{"extra_rep5_reject", "EX-10", "Move from five in the evening to 6 PM today.", "Move from five in the afternoon to 6 PM today.", false, false, false, false, "evening vs afternoon rejected with adjacent explicit 6 PM"},
		{"extra_rep5_reject", "EX-11", "Sync at 5 PM and 5 AM today.", "Sync at five in the morning and five in the evening today.", false, false, false, false, "swapped 5 PM and 5 AM with day-parts rejected"},

		// Repeated 5 PM cases with explicit matching AM/PM counterparts at each position.
		{"extra_rep5_accept", "EX-12", "Sync at 5 PM and 5 PM today.", "Sync at five in the afternoon and five in the evening today.", true, true, false, false, "two explicit 5 PM counterparts matching afternoon then evening"},
		{"extra_rep5_accept", "EX-13", "Sync at 5 PM and five in the evening today.", "Sync at five in the afternoon and 5 PM today.", true, true, false, false, "explicit 5 PM counterpart at each position"},
		{"extra_rep5_accept", "EX-14", "Sync at 5 PM and 5 AM today.", "Sync at five in the evening and five in the morning today.", true, true, false, false, "5 PM evening and 5 AM morning in order"},
		{"extra_rep5_accept", "EX-15", "The call starts at 5 p m today.", "The call starts at five in the evening today.", true, true, false, false, "spaced 5 p m <-> five in the evening"},

		// Zero-minute, timezone, and boundary controls.
		{"extra_boundary", "EX-16", "The call starts at 5:00 PM today.", "The call starts at five in the evening today.", true, true, false, false, "5:00 PM (zero minutes) <-> five in the evening"},
		{"extra_boundary", "EX-17", "The call starts at 5:15 PM today.", "The call starts at five in the evening today.", false, false, false, false, "5:15 PM dropped nonzero minutes rejected"},
		{"extra_boundary", "EX-18", "The meeting is at 3:00 in the afternoon today.", "The meeting is at 3 PM today.", false, false, false, false, "colon minute on day-part side rejected"},
		{"extra_boundary", "EX-19", "The meeting is at 3 PM Pacific today.", "The meeting is at three in the afternoon Pacific today.", true, true, false, false, "time-context timezone preserved with day-part"},
		{"extra_boundary", "EX-20", "The meeting is at 3 PM EST today.", "The meeting is at three in the afternoon PST today.", false, false, false, false, "timezone mismatch rejected with day-part"},
		{"extra_boundary", "EX-21", "Offset -3 PM today.", "Offset -three in the afternoon today.", false, false, false, false, "unary sign blocks standalone day-part"},
		{"extra_boundary", "EX-22", "The call starts at five in the evening today.", "The call starts at five in the morning today.", false, false, false, false, "evening vs morning same hour rejected"},
	}
}

func TestDayPartRehearsal_Pinned(t *testing.T) {
	mode := os.Getenv("VM12722_DAYPART_REHEARSAL_MODE")
	if mode == "" {
		mode = "characterize"
	}
	prepPairs := dayPartAll85PrepPairs()
	extraPairs := dayPartExtraControlPairs()

	seen := map[string]bool{}
	prepCounts := map[string]int{"TA": 0, "TR": 0, "FA": 0, "FR": 0}
	extraCounts := map[string]int{"TA": 0, "TR": 0, "FA": 0, "FR": 0}
	totalCounts := map[string]int{"TA": 0, "TR": 0, "FA": 0, "FR": 0}
	groupCounts := map[string]map[string]int{}
	var results []dayPartRehearsalResult
	drifts := 0

	evalSet := func(setName string, pairs []dayPartPair, setCounts map[string]int) {
		for _, p := range pairs {
			if seen[p.id] {
				t.Fatalf("duplicate id %s", p.id)
			}
			seen[p.id] = true
			fwd := VerifyTranscript(p.a, p.b)
			rev := VerifyTranscript(p.b, p.a)
			exF := VerifyExactTranscript(p.a, p.b)
			exR := VerifyExactTranscript(p.b, p.a)
			r := dayPartRehearsalResult{
				Set:        setName,
				Group:      p.group,
				ID:         p.id,
				SideA:      p.a,
				SideB:      p.b,
				WantFwd:    p.wantFwd,
				WantRev:    p.wantRev,
				Forward:    fwd == VerifyOK,
				Reverse:    rev == VerifyOK,
				ForwardWhy: string(fwd),
				ReverseWhy: string(rev),
				ClassFwd:   dayPartClass(p.wantFwd, fwd == VerifyOK),
				ClassRev:   dayPartClass(p.wantRev, rev == VerifyOK),
				ExactWantF: p.exactFwd,
				ExactWantR: p.exactR,
				ExactFwd:   string(exF),
				ExactRev:   string(exR),
				Desc:       p.desc,
			}
			if (exF == VerifyOK) != p.exactFwd {
				r.ExactDrift++
			}
			if (exR == VerifyOK) != p.exactR {
				r.ExactDrift++
			}
			if r.ExactDrift > 0 {
				drifts += r.ExactDrift
				t.Errorf("%s: exact drift %d (exact fwd=%q rev=%q, pinned fwd=%t rev=%t)",
					p.id, r.ExactDrift, r.ExactFwd, r.ExactRev, p.exactFwd, p.exactR)
			}
			for _, c := range []string{r.ClassFwd, r.ClassRev} {
				setCounts[c]++
				totalCounts[c]++
				if groupCounts[p.group] == nil {
					groupCounts[p.group] = map[string]int{}
				}
				groupCounts[p.group][c]++
			}
			if mode == "target" && (r.Forward != p.wantFwd || r.Reverse != p.wantRev) {
				t.Errorf("%s (%s): %q <-> %q: got fwd=%t rev=%t, want fwd=%t rev=%t (%s)",
					p.id, setName, p.a, p.b, r.Forward, r.Reverse, p.wantFwd, p.wantRev, p.desc)
			}
			t.Logf("rehearsal %s %s %s want=%t/%t got=%t/%t class=%s/%s why=%q/%q exact=%q/%q %q <-> %q",
				setName, p.group, p.id, p.wantFwd, p.wantRev, r.Forward, r.Reverse, r.ClassFwd, r.ClassRev,
				r.ForwardWhy, r.ReverseWhy, r.ExactFwd, r.ExactRev, p.a, p.b)
			results = append(results, r)
		}
	}

	evalSet("prep85", prepPairs, prepCounts)
	evalSet("extra22", extraPairs, extraCounts)

	var names []string
	for g := range groupCounts {
		names = append(names, g)
	}
	sort.Strings(names)
	for _, g := range names {
		c := groupCounts[g]
		t.Logf("GROUP %s TA=%d TR=%d FA=%d FR=%d", g, c["TA"], c["TR"], c["FA"], c["FR"])
	}
	t.Logf("SUMMARY prep85 (%s): pairs=%d directed=%d TA=%d TR=%d FA=%d FR=%d",
		mode, len(prepPairs), 2*len(prepPairs), prepCounts["TA"], prepCounts["TR"], prepCounts["FA"], prepCounts["FR"])
	t.Logf("SUMMARY extra22 (%s): pairs=%d directed=%d TA=%d TR=%d FA=%d FR=%d",
		mode, len(extraPairs), 2*len(extraPairs), extraCounts["TA"], extraCounts["TR"], extraCounts["FA"], extraCounts["FR"])
	t.Logf("SUMMARY total (%s): pairs=%d directed=%d TA=%d TR=%d FA=%d FR=%d exact_drifts=%d",
		mode, len(prepPairs)+len(extraPairs), 2*(len(prepPairs)+len(extraPairs)),
		totalCounts["TA"], totalCounts["TR"], totalCounts["FA"], totalCounts["FR"], drifts)

	if out := os.Getenv("VM12722_DAYPART_REHEARSAL_OUT"); out != "" {
		snap := dayPartRehearsalSnapshot{
			Mode:        mode,
			PrepPairs:   len(prepPairs),
			PrepCounts:  prepCounts,
			ExtraPairs:  len(extraPairs),
			ExtraCounts: extraCounts,
			TotalPairs:  len(prepPairs) + len(extraPairs),
			TotalCounts: totalCounts,
			ExactDrifts: drifts,
			Results:     results,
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
