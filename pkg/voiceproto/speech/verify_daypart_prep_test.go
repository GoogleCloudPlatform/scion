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

// Private vm-12722 FT-02/04/14 day-part time fixture suite (offline -overlay
// only, never in the repo). Characterizes fe76_combined_verify.go (sha256
// e8724e3c...) with exact_verify.go unchanged (sha256 a8967495...) against the
// approved day-part fixture rules (4752c13b):
//
//   - Explicit standalone whole hours paired with matching AM/PM:
//     - morning:   1..11 (excluding 12)
//     - afternoon: 1..5  (excluding 12)
//     - evening:   6..11 (excluding 12)
//   - "5 in the evening" is characterized separately as undecided
//     (TestDayPartPrep_UndecidedFiveEvening) and excluded from the pass/fail
//     target set.
//   - Literal expectations in both directions (never derived dynamically).
//   - Exact-verifier parity (VerifyExactTranscript on exact_verify.go a8967495)
//     is pinned as literals (dayPartExactAccept) and enforced in every mode.
//   - FT-12/15, FN-11, and issue-prefix policy remain deferred.
//
// VM12722_DAYPART_MODE=characterize (default) records mismatches without
// failing; VM12722_DAYPART_MODE=target fails on any target-set mismatch (use
// against a candidate fix). Exact-verifier drift fails in every mode.

import (
	"encoding/json"
	"os"
	"sort"
	"testing"
)

type dayPartResult struct {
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

type dayPartPair struct {
	group, id, a, b  string
	wantFwd, wantRev bool
	exactFwd, exactR bool
	desc             string
}

type dayPartSnapshot struct {
	Mode           string          `json:"mode"`
	TargetPairs    int             `json:"target_pairs"`
	TargetDirected int             `json:"target_directed"`
	TargetCounts   map[string]int  `json:"target_counts"`
	UndecidedPairs int             `json:"undecided_pairs"`
	ExactDrifts    int             `json:"exact_drifts"`
	TargetResults  []dayPartResult `json:"target_results"`
	UndecidedRows  []dayPartResult `json:"undecided_results"`
}

func dayPartTargetPairs() []dayPartPair {
	return []dayPartPair{
		// 1. Matrix anchors (verbatim from vm-12722-matrix.md).
		{"def", "FT-02", "The meeting is at 3 PM today.", "The meeting is at three in the afternoon today.", true, true, false, false, "matrix12722 FT-02 verbatim"},
		{"def", "FT-04", "The standup starts at 9 AM today.", "The standup starts at nine in the morning today.", true, true, false, false, "matrix12722 FT-04 verbatim"},
		{"def", "FT-14", "The alert fired at 8 PM today.", "The alert fired at eight in the evening today.", true, true, false, false, "matrix12722 FT-14 verbatim"},

		// 2. Identity and pre-existing normalization anchors (regression guard).
		{"anchor", "AN-01", "The meeting is at 3 PM today.", "The meeting is at 3 PM today.", true, true, true, true, "identical numeric meridiem"},
		{"anchor", "AN-02", "The meeting is at three in the afternoon today.", "The meeting is at three in the afternoon today.", true, true, true, true, "identical spoken day-part"},
		{"anchor", "AN-03", "The standup starts at 9 AM today.", "The standup starts at 9 a.m. today.", true, true, true, true, "AM vs a.m. parity"},
		{"anchor", "AN-04", "The alert fired at 8 PM today.", "The alert fired at eight p.m. today.", true, true, true, true, "digit PM vs spoken p.m."},
		{"anchor", "AN-05", "The meeting is at 3 in the afternoon today.", "The meeting is at three in the afternoon today.", true, true, true, true, "digit vs spoken hour in identical day-part"},

		// 3. Valid day-part variants (morning 1..11, afternoon 1..5, evening 6..11).
		{"posvar", "PV-01", "The train leaves at 1 AM today.", "The train leaves at one in the morning today.", true, true, false, false, "morning lower bound 1"},
		{"posvar", "PV-02", "The brunch starts at 11 AM today.", "The brunch starts at eleven in the morning today.", true, true, false, false, "morning upper bound 11"},
		{"posvar", "PV-03", "The standup starts at 9 a.m. today.", "The standup starts at nine in the morning today.", true, true, false, false, "morning dotted a.m."},
		{"posvar", "PV-04", "The standup starts at 9am today.", "The standup starts at nine in the morning today.", true, true, false, false, "morning joined 9am"},
		{"posvar", "PV-05", "The standup starts at 9 a m today.", "The standup starts at nine in the morning today.", true, true, false, false, "morning spaced a m"},
		{"posvar", "PV-06", "The standup starts at 10 AM today.", "The standup starts at 10 in the morning today.", true, true, false, false, "morning digit hour + day-part"},
		{"posvar", "PV-07", "The call starts at 1 PM today.", "The call starts at one in the afternoon today.", true, true, false, false, "afternoon lower bound 1"},
		{"posvar", "PV-08", "The review starts at 5 PM today.", "The review starts at five in the afternoon today.", true, true, false, false, "afternoon upper bound 5"},
		{"posvar", "PV-09", "The meeting is at 3 p.m. today.", "The meeting is at three in the afternoon today.", true, true, false, false, "afternoon dotted p.m."},
		{"posvar", "PV-10", "The meeting is at 3pm today.", "The meeting is at three in the afternoon today.", true, true, false, false, "afternoon joined 3pm"},
		{"posvar", "PV-11", "The meeting is at 3 p m today.", "The meeting is at three in the afternoon today.", true, true, false, false, "afternoon spaced p m"},
		{"posvar", "PV-12", "The meeting is at 4 PM today.", "The meeting is at 4 in the afternoon today.", true, true, false, false, "afternoon digit hour + day-part"},
		{"posvar", "PV-13", "Dinner starts at 6 PM today.", "Dinner starts at six in the evening today.", true, true, false, false, "evening lower bound 6"},
		{"posvar", "PV-14", "The job runs at 11 PM today.", "The job runs at eleven in the evening today.", true, true, false, false, "evening upper bound 11"},
		{"posvar", "PV-15", "The alert fired at 8 p.m. today.", "The alert fired at eight in the evening today.", true, true, false, false, "evening dotted p.m."},
		{"posvar", "PV-16", "The alert fired at 8pm today.", "The alert fired at eight in the evening today.", true, true, false, false, "evening joined 8pm"},
		{"posvar", "PV-17", "Start at 9 AM.", "Start at nine in the morning.", true, true, false, false, "utterance-final with period"},
		{"posvar", "PV-18", "3 PM is the cutoff.", "Three in the afternoon is the cutoff.", true, true, false, false, "utterance-initial capitalized"},
		{"posvar", "PV-19", "Window (3 PM) is open.", "Window (three in the afternoon) is open.", true, true, false, false, "parenthesized"},
		{"posvar", "PV-20", "Sync at 9 AM and wrap at 3 PM today.", "Sync at nine in the morning and wrap at three in the afternoon today.", true, true, false, false, "two valid day-part times in order"},
		{"posvar", "PV-21", "Check at 3 PM and again at 8 PM today.", "Check at three in the afternoon and again at eight in the evening today.", true, true, false, false, "afternoon and evening in order"},

		// 4. Changed hour negatives.
		{"hourchange", "CH-01", "The standup starts at 9 AM today.", "The standup starts at eight in the morning today.", false, false, false, false, "morning hour changed 9->8"},
		{"hourchange", "CH-02", "The meeting is at 3 PM today.", "The meeting is at four in the afternoon today.", false, false, false, false, "afternoon hour changed 3->4"},
		{"hourchange", "CH-03", "The alert fired at 8 PM today.", "The alert fired at nine in the evening today.", false, false, false, false, "evening hour changed 8->9"},
		{"hourchange", "CH-04", "The standup starts at 10 AM today.", "The standup starts at eleven in the morning today.", false, false, false, false, "two-digit morning hour changed 10->11"},
		{"hourchange", "CH-05", "The meeting is at 3 PM today.", "The meeting is at three fifteen in the afternoon today.", false, false, false, false, "added minutes in day-part"},
		{"hourchange", "CH-06", "The meeting is at 3:15 PM today.", "The meeting is at three in the afternoon today.", false, false, false, false, "dropped nonzero minutes"},

		// 5. Opposite meridiem and wrong day-part flips (including CT-05 verbatim).
		{"meridiemflip", "CT-05", "The designer said the report would be ready at 9 AM in the main office today", "The designer said the report would be ready at nine in the evening in the main office today", false, false, false, false, "matrix12722 CT-05 verbatim"},
		{"meridiemflip", "MF-01", "The meeting is at 3 PM today.", "The meeting is at three in the morning today.", false, false, false, false, "PM vs morning"},
		{"meridiemflip", "MF-02", "The standup starts at 9 AM today.", "The standup starts at nine in the afternoon today.", false, false, false, false, "AM vs afternoon (also out of range)"},
		{"meridiemflip", "MF-03", "The standup starts at 3 AM today.", "The standup starts at three in the afternoon today.", false, false, false, false, "AM vs afternoon (valid afternoon hour)"},
		{"meridiemflip", "MF-04", "The alert fired at 8 PM today.", "The alert fired at eight in the morning today.", false, false, false, false, "PM vs morning (evening hour)"},
		{"meridiemflip", "MF-05", "The alert fired at 8 AM today.", "The alert fired at eight in the evening today.", false, false, false, false, "AM vs evening"},
		{"meridiemflip", "MF-06", "The call starts at 6 PM today.", "The call starts at six in the afternoon today.", false, false, false, false, "afternoon out-of-range hour 6"},
		{"meridiemflip", "MF-07", "The call starts at 4 PM today.", "The call starts at four in the evening today.", false, false, false, false, "evening out-of-range hour 4"},
		{"meridiemflip", "MF-08", "The call starts at 3 PM today.", "The call starts at three at night today.", false, false, false, false, "unapproved day-part at night"},
		{"meridiemflip", "MF-09", "The call starts at 3 PM today.", "The call starts at three today.", false, false, false, false, "dropped meridiem/day-part"},
		{"meridiemflip", "MF-10", "The call starts at three in the afternoon today.", "The call starts at three in the morning today.", false, false, false, false, "afternoon vs morning"},
		{"meridiemflip", "MF-11", "The call starts at six in the evening today.", "The call starts at six in the afternoon today.", false, false, false, false, "evening vs afternoon same hour"},

		// 6. Swapped repeated times.
		{"swapped", "SW-01", "Sync at 9 AM and wrap at 3 PM today.", "Sync at three in the afternoon and wrap at nine in the morning today.", false, false, false, false, "swapped morning and afternoon"},
		{"swapped", "SW-02", "Check at 3 PM and again at 8 PM today.", "Check at eight in the evening and again at three in the afternoon today.", false, false, false, false, "swapped afternoon and evening"},
		{"swapped", "SW-03", "Sync at 9 AM and wrap at 9 PM today.", "Sync at nine in the evening and wrap at nine in the morning today.", false, false, false, false, "same hour, swapped AM/PM"},
		{"swapped", "SW-04", "Runs at 3 PM and 4 PM today.", "Runs at four in the afternoon and three in the afternoon today.", false, false, false, false, "same day-part, swapped hours"},

		// 7. Bare day-part phrases (including FC-16, FC-17 verbatim).
		{"bare", "FC-16", "The designer said the report would be ready at tomorrow morning in the main office today", "The designer said the report would be ready at tomorrow evening in the main office today", false, false, false, false, "matrix12722 FC-16 verbatim"},
		{"bare", "FC-17", "The designer said the report would be ready at tomorrow morning in the main office today", "The designer said the report would be ready at tomorrow afternoon in the main office today", false, false, false, false, "matrix12722 FC-17 verbatim"},
		{"bare", "BR-01", "Let us meet in the morning.", "Let us meet AM.", false, false, false, false, "bare in the morning vs AM"},
		{"bare", "BR-02", "Let us meet in the afternoon.", "Let us meet PM.", false, false, false, false, "bare in the afternoon vs PM"},
		{"bare", "BR-03", "Let us meet in the evening.", "Let us meet PM.", false, false, false, false, "bare in the evening vs PM"},

		// 8. 12 and out-of-range hour boundary exclusions.
		{"twelve", "TW-01", "The job runs at 12 AM today.", "The job runs at twelve in the morning today.", false, false, false, false, "12 AM excluded from morning"},
		{"twelve", "TW-02", "The job runs at 12 PM today.", "The job runs at twelve in the morning today.", false, false, false, false, "12 PM excluded from morning"},
		{"twelve", "TW-03", "The job runs at 12 PM today.", "The job runs at twelve in the afternoon today.", false, false, false, false, "12 PM excluded from afternoon"},
		{"twelve", "TW-04", "The job runs at 12 PM today.", "The job runs at twelve in the evening today.", false, false, false, false, "12 PM excluded from evening"},
		{"twelve", "TW-05", "The job runs at 12 AM today.", "The job runs at twelve in the evening today.", false, false, false, false, "12 AM excluded from evening"},
		{"twelve", "TW-06", "The job runs at 0 AM today.", "The job runs at zero in the morning today.", false, false, false, false, "0 excluded from morning"},
		{"twelve", "TW-07", "The job runs at 13 PM today.", "The job runs at thirteen in the afternoon today.", false, false, false, false, "13 excluded from afternoon"},

		// 9. Line breaks and identifier boundaries.
		{"boundary", "LB-01", "The meeting is at 3 PM today.", "The meeting is at three\nin the afternoon today.", false, false, false, false, "LF after hour"},
		{"boundary", "LB-02", "The meeting is at 3 PM today.", "The meeting is at three in\nthe afternoon today.", false, false, false, false, "LF after in"},
		{"boundary", "LB-03", "The meeting is at 3 PM today.", "The meeting is at three in the\nafternoon today.", false, false, false, false, "LF after the"},
		{"boundary", "LB-04", "The standup starts at 9 AM today.", "The standup starts at nine\r\nin the morning today.", false, false, false, false, "CRLF after hour"},
		{"boundary", "LB-05", "The alert fired at 8 PM today.", "The alert fired at eight in the\r\nevening today.", false, false, false, false, "CRLF before evening"},
		{"boundary", "ID-01", "Request req-3 PM failed.", "Request req-three in the afternoon failed.", false, false, false, false, "hyphen-attached prefix"},
		{"boundary", "ID-02", "Package pkg_9 AM failed.", "Package pkg_nine in the morning failed.", false, false, false, false, "underscore-attached prefix"},
		{"boundary", "ID-03", "Issue #8 PM closed.", "Issue #eight in the evening closed.", false, false, false, false, "hash-attached prefix"},
		{"boundary", "ID-04", "Slot 3/afternoon opened.", "Slot 3 PM opened.", false, false, false, false, "slash-attached day-part"},
		{"boundary", "ID-05", "The meeting is at 3 PM today.", "The meeting is at three, in the afternoon today.", false, false, false, false, "comma breaks day-part phrase"},
		{"boundary", "ID-06", "The meeting is at 3 PM-slot today.", "The meeting is at three in the afternoon-slot today.", false, false, false, false, "suffix-attached identifier"},
		{"boundary", "ID-07", "The meeting is at 3 PM today.", "The meeting is at three in the after.noon today.", false, false, false, false, "internal punctuation in day-part"},

		// 10. Existing holds and deferred policy guards.
		{"held", "HD-01", "The job cannot start at 3 PM today.", "The job can not start at three in the afternoon today.", false, false, false, false, "spaced can not held adjacent to day-part"},
		{"held", "HD-02", "The job can't start at 9 AM today.", "The job can not start at nine in the morning today.", false, false, false, false, "spaced can not held with can't"},
		{"held", "PD-01", "The backup runs at 09:05 AM today.", "The backup runs at nine oh five a.m. today.", false, false, false, false, "deferred PD-01 zero-padded hour hold"},
		{"held", "HD-03", "The meeting is at 03 PM today.", "The meeting is at three in the afternoon today.", false, false, false, false, "zero-padded whole hour hold"},
		{"held", "HD-04", "The freeze starts at 12 PM today.", "The freeze starts at noon today.", false, false, false, false, "deferred FT-15 noon guard"},
	}
}

// dayPartUndecidedPairs characterizes "5 in the evening" separately from the
// pass/fail target set. It is never scored as TA/TR/FA/FR in target mode; only
// exact-verifier parity is asserted.
func dayPartUndecidedPairs() []dayPartPair {
	return []dayPartPair{
		{"undecided_5pm_evening", "UD-01", "The call starts at 5 PM today.", "The call starts at five in the evening today.", false, false, false, false, "5 PM vs five in the evening (undecided)"},
		{"undecided_5pm_evening", "UD-02", "The call starts at 5 p.m. today.", "The call starts at five in the evening today.", false, false, false, false, "5 p.m. vs five in the evening (undecided)"},
		{"undecided_5pm_evening", "UD-03", "The call starts at 5pm today.", "The call starts at five in the evening today.", false, false, false, false, "5pm vs five in the evening (undecided)"},
		{"undecided_5pm_evening", "UD-04", "The call starts at 5 PM today.", "The call starts at 5 in the evening today.", false, false, false, false, "5 PM vs 5 in the evening (undecided)"},
		{"undecided_5pm_evening", "UD-05", "The call starts at five in the evening today.", "The call starts at five in the afternoon today.", false, false, false, false, "five in the evening vs five in the afternoon (transitivity probe)"},
	}
}

func dayPartClass(want, got bool) string {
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

func evalDayPartPair(t *testing.T, p dayPartPair, undecided bool) dayPartResult {
	t.Helper()
	fwd := VerifyTranscript(p.a, p.b)
	rev := VerifyTranscript(p.b, p.a)
	exF := VerifyExactTranscript(p.a, p.b)
	exR := VerifyExactTranscript(p.b, p.a)
	r := dayPartResult{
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
		r.ClassFwd = dayPartClass(p.wantFwd, r.Forward)
		r.ClassRev = dayPartClass(p.wantRev, r.Reverse)
	}
	if (exF == VerifyOK) != p.exactFwd {
		r.ExactDrift++
	}
	if (exR == VerifyOK) != p.exactR {
		r.ExactDrift++
	}
	return r
}

func TestDayPartPrep_Controls(t *testing.T) {
	mode := os.Getenv("VM12722_DAYPART_MODE")
	if mode == "" {
		mode = "characterize"
	}
	targetPairs := dayPartTargetPairs()
	undecidedPairs := dayPartUndecidedPairs()

	seen := map[string]bool{}
	var targetResults []dayPartResult
	var undecidedResults []dayPartResult
	counts := map[string]int{"TA": 0, "TR": 0, "FA": 0, "FR": 0}
	group := map[string]map[string]int{}
	drifts, exactOK := 0, 0

	for _, p := range targetPairs {
		if seen[p.id] {
			t.Fatalf("duplicate id %s", p.id)
		}
		seen[p.id] = true
		r := evalDayPartPair(t, p, false)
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
		t.Logf("daypart %s %s want=%t/%t got=%t/%t class=%s/%s why=%q/%q exact=%q/%q %q <-> %q",
			p.group, p.id, p.wantFwd, p.wantRev, r.Forward, r.Reverse, r.ClassFwd, r.ClassRev,
			r.ForwardWhy, r.ReverseWhy, r.ExactFwd, r.ExactRev, p.a, p.b)
		targetResults = append(targetResults, r)
	}

	undecidedExactOK := 0
	for _, p := range undecidedPairs {
		if seen[p.id] {
			t.Fatalf("duplicate id %s", p.id)
		}
		seen[p.id] = true
		r := evalDayPartPair(t, p, true)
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
	t.Logf("SUMMARY daypart (%s): target_pairs=%d target_directed=%d TA=%d TR=%d FA=%d FR=%d exact_evals=%d exact_accepts=%d undecided_pairs=%d undecided_directed=%d undecided_exact_accepts=%d exact_drifts=%d",
		mode, len(targetPairs), 2*len(targetPairs), counts["TA"], counts["TR"], counts["FA"], counts["FR"],
		2*len(targetPairs), exactOK, len(undecidedPairs), 2*len(undecidedPairs), undecidedExactOK, drifts)

	if out := os.Getenv("VM12722_DAYPART_OUT"); out != "" {
		snap := dayPartSnapshot{
			Mode:           mode,
			TargetPairs:    len(targetPairs),
			TargetDirected: 2 * len(targetPairs),
			TargetCounts:   counts,
			UndecidedPairs: len(undecidedPairs),
			ExactDrifts:    drifts,
			TargetResults:  targetResults,
			UndecidedRows:  undecidedResults,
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
