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

// Private vm-12722 FN-01 paired-year R2 rehearsal suite (offline -overlay only,
// never in the repo). Pins all 96 prep pairs under approved R2 revisions
// 44cfc911 over R1 defa24bc/42e68f73 (74 target pairs + UD-19 accepted +
// UD-01..18, UD-20..22 rejected = 68 TA / 124 TR directed) plus 54 extra
// controls exercising:
//   - nearby times & preserved 24-hour HH:MM colon clocks (EX-03/04, EX-29..41)
//   - counts & trailing scale/decimal/percent/sign guards (EX-06..12)
//   - repeated & swapped values (EX-13..16)
//   - punctuation & newlines (EX-17..20)
//   - identifier & port boundaries with no prose blacklist (EX-21..28)
//   - suffix money terms & spaced prefix currency symbols (EX-42..54)
//
// VM12722_FN01_REHEARSAL_MODE=characterize (default) records TA/TR/FA/FR and
// fails only on exact-verifier drift.
// VM12722_FN01_REHEARSAL_MODE=target fails on any mismatch against literal
// expectations as well as any exact-verifier drift.

import (
	"encoding/json"
	"os"
	"sort"
	"testing"
)

type fn01RehearsalResult struct {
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

type fn01RehearsalSnapshot struct {
	Mode        string                `json:"mode"`
	PrepPairs   int                   `json:"prep_pairs"`
	PrepCounts  map[string]int        `json:"prep_counts"`
	ExtraPairs  int                   `json:"extra_pairs"`
	ExtraCounts map[string]int        `json:"extra_counts"`
	TotalPairs  int                   `json:"total_pairs"`
	TotalCounts map[string]int        `json:"total_counts"`
	ExactDrifts int                   `json:"exact_drifts"`
	Results     []fn01RehearsalResult `json:"results"`
}

// fn01All96PrepPairs returns all 96 prep pairs with literal R2 (44cfc911) wants:
// 74 target pairs from fn01TargetPairs(), UD-19 updated to accept both ways
// (dropping isPortPreceded / zero prose blacklist), and UD-01..18, UD-20..22
// pinned to reject both ways (preserving all exact-verifier literals, including
// the 8 exact accepts on UD-01..04).
func fn01All96PrepPairs() []fn01Pair {
	pairs := append([]fn01Pair(nil), fn01TargetPairs()...)
	for _, p := range fn01UndecidedPairs() {
		if p.id == "UD-19" {
			p.wantFwd = true
			p.wantRev = true
		} else {
			p.wantFwd = false
			p.wantRev = false
		}
		pairs = append(pairs, p)
	}
	return pairs
}

// fn01ExtraControlPairs adds 54 controls exercising nearby times, preserved
// 24-hour HH:MM colon clocks, counts, repeated & swapped values, punctuation,
// newlines, identifier & port boundaries, and suffix/prefix currency guards.
func fn01ExtraControlPairs() []fn01Pair {
	return []fn01Pair{
		// Nearby times & preserved 24-hour HH:MM clocks.
		{"extra_times", "EX-01", "Deploy on March 15, 2026 at 9:30 AM EST.", "Deploy on March 15, twenty twenty-six at nine thirty AM EST.", true, true, false, false, "year + hour:min time + timezone"},
		{"extra_times", "EX-02", "Deploy in 2026 at 9 in the morning.", "Deploy in twenty twenty-six at 9 AM.", true, true, false, false, "year + day-part time"},
		{"extra_times", "EX-03", "The 19:30 train leaves on time.", "The nineteen thirty train leaves on time.", true, true, true, true, "24-hour clock 19:30 vs spoken nineteen thirty preserved (R2)"},
		{"extra_times", "EX-04", "The 20:15 build finished cleanly.", "The twenty fifteen build finished cleanly.", true, true, true, true, "24-hour clock 20:15 vs spoken twenty fifteen preserved (R2)"},
		{"extra_times", "EX-05", "Meet at 2010 PM sharp.", "Meet at twenty ten PM sharp.", false, false, false, false, "meridiem after spoken twenty ten blocks paired-year fold"},

		// Counts & trailing scale/decimal/percent/sign guards.
		{"extra_counts", "EX-06", "Tickets 20 26 passed verification today.", "Tickets 20 26 passed verification today.", true, true, true, true, "identical split numbers 20 26 preserved"},
		{"extra_counts", "EX-07", "We processed 20 26000 records today.", "We processed twenty twenty-six thousand records today.", true, true, false, false, "trailing thousand prevents paired-year from stealing twenty-six"},
		{"extra_counts", "EX-08", "Score 20 25.5 on the benchmark.", "Score twenty twenty-five point five on the benchmark.", true, true, false, false, "trailing point prevents paired-year from stealing twenty-five"},
		{"extra_counts", "EX-09", "Target 2025% growth is impossible.", "Target twenty twenty-five percent growth is impossible.", false, false, false, false, "percent suffix excluded from paired year"},
		{"extra_counts", "EX-10", "Offset -2026 in the table.", "Offset -twenty twenty-six in the table.", false, false, false, false, "unary minus excludes paired year"},
		{"extra_counts", "EX-11", "The 2026 budget covers 15 teams and 300 services.", "The twenty twenty-six budget covers 15 teams and three hundred services.", true, true, false, false, "year composed with nearby counts and compound whole"},
		{"extra_counts", "EX-12", "The 2026 budget covers 15 teams and 300 services.", "The twenty twenty-six budget covers 16 teams and three hundred services.", false, false, false, false, "changed nearby count rejected"},

		// Repeated & swapped values.
		{"extra_repeated", "EX-13", "Between 1999 and 2026 we shipped 2026 milestones.", "Between nineteen ninety-nine and twenty twenty-six we shipped twenty twenty-six milestones.", true, true, false, false, "repeated and distinct years in order"},
		{"extra_repeated", "EX-14", "Between 1999 and 2026 we shipped 1999 milestones.", "Between nineteen ninety-nine and twenty twenty-six we shipped twenty twenty-six milestones.", false, false, false, false, "repeated year replaced by other year rejected"},
		{"extra_repeated", "EX-15", "Archive 2010, 2020, and 2099 cleanly.", "Archive twenty ten, twenty twenty, and twenty ninety-nine cleanly.", true, true, false, false, "three boundary years with commas in order"},
		{"extra_repeated", "EX-16", "Archive 2010, 2020, and 2099 cleanly.", "Archive twenty ten, twenty ninety-nine, and twenty twenty cleanly.", false, false, false, false, "swapped two of three years rejected"},

		// Punctuation & newlines.
		{"extra_punct", "EX-17", "Target: [2026]; status: green!", "Target: [twenty twenty-six]; status: green!", true, true, false, false, "bracketed year with semicolon"},
		{"extra_punct", "EX-18", "She said \"2026\" clearly.", "She said \"twenty twenty-six\" clearly.", true, true, false, false, "quoted standalone year"},
		{"extra_punct", "EX-19", "In 1999:\nwe started.", "In nineteen ninety-nine:\nwe started.", true, true, false, false, "newline after trailing colon allowed"},
		{"extra_punct", "EX-20", "In 1999 we started.", "In nineteen\nninety-nine we started.", false, false, false, false, "LF inside 1999 rejected"},

		// Identifier & port boundaries (R2: no prose blacklist; structural boundaries only).
		{"extra_ident", "EX-21", "Bind ports 2026 and 2027 locally.", "Bind ports twenty twenty-six and twenty twenty-seven locally.", true, true, false, false, "plural ports + standalone four digits allowed (R2 drops isPortPreceded)"},
		{"extra_ident", "EX-22", "Host app:2026 is healthy.", "Host app:twenty twenty-six is healthy.", false, false, false, false, "colon-attached identifier rejected"},
		{"extra_ident", "EX-23", "See user@2026 for details.", "See user@twenty twenty-six for details.", false, false, false, false, "at-attached identifier rejected"},
		{"extra_ident", "EX-24", "See ptone/scion#2026 in 2026.", "See ptone/scion#2026 in twenty twenty-six.", true, true, false, false, "intact owner/repo#2026 adjacent to standalone 2026"},
		{"extra_ident", "EX-25", "Listen on port: 2026 locally.", "Listen on port: twenty twenty-six locally.", true, true, false, false, "port: 2026 with whitespace allowed (R2)"},
		{"extra_ident", "EX-26", "Listen on port 2026 locally.", "Listen on port twenty twenty-seven locally.", false, false, false, false, "changed port value rejected"},
		{"extra_ident", "EX-27", "Bind ports 2026 and 2027 locally.", "Bind ports twenty twenty-seven and twenty twenty-six locally.", false, false, false, false, "swapped port values rejected"},
		{"extra_ident", "EX-28", "Listen on port 20 26 locally.", "Listen on port twenty twenty-six locally.", false, false, true, true, "split digits 20 26 after port rejected (exact accepts)"},

		// R2 clock-colon invariants: actual colon required, clock vs year rejected,
		// invalid minutes, changed times, mixed clock/year repeats & swaps.
		{"extra_clock", "EX-29", "The 20 15 build finished cleanly.", "The twenty fifteen build finished cleanly.", false, false, true, true, "spaced 20 15 vs twenty fifteen rejected (UD-01..04 tightening; exact accepts)"},
		{"extra_clock", "EX-30", "The 2015 build finished cleanly.", "The 20:15 build finished cleanly.", false, false, false, false, "2015 vs 20:15 rejected (year vs clock)"},
		{"extra_clock", "EX-31", "The 19:30 train leaves on time.", "The 19 30 train leaves on time.", false, false, true, true, "19:30 vs 19 30 rejected (actual colon required; exact accepts)"},
		{"extra_clock", "EX-32", "The 19:60 train leaves on time.", "The nineteen sixty train leaves on time.", false, false, true, true, "invalid minute 19:60 rejected (exact accepts)"},
		{"extra_clock", "EX-33", "The 20:99 build finished cleanly.", "The twenty ninety-nine build finished cleanly.", false, false, true, true, "invalid minute 20:99 rejected (exact accepts)"},
		{"extra_clock", "EX-34", "The 20:5 build finished cleanly.", "The twenty five build finished cleanly.", false, false, false, false, "single-digit minute 20:5 rejected"},
		{"extra_clock", "EX-35", "The 19:30 train leaves on time.", "The nineteen thirty-one train leaves on time.", false, false, false, false, "changed clock minute rejected"},
		{"extra_clock", "EX-36", "The 19:30 train leaves on time.", "The twenty thirty train leaves on time.", false, false, false, false, "changed clock hour rejected"},
		{"extra_clock", "EX-37", "In 2015 the 20:15 train departed.", "In twenty fifteen the twenty fifteen train departed.", true, true, false, false, "mixed year 2015 + clock 20:15 in order accepted"},
		{"extra_clock", "EX-38", "At 20:15 in 2015 we shipped.", "At 2015 in 20:15 we shipped.", false, false, false, false, "swapped clock 20:15 and year 2015 rejected"},
		{"extra_clock", "EX-39", "At 19:30 in 2015 we shipped.", "At twenty fifteen in nineteen thirty we shipped.", false, false, false, false, "swapped mixed clock/year values rejected"},
		{"extra_clock", "EX-40", "The 19:30 EST train leaves on time.", "The nineteen thirty EST train leaves on time.", true, true, true, true, "24-hour clock 19:30 + timezone preserved"},
		{"extra_clock", "EX-41", "The 19:30:00 train leaves on time.", "The nineteen thirty train leaves on time.", false, false, false, false, "no new HH:MM:SS clock format"},

		// R2 suffix money exclusions, spaced prefix currency symbols, & preserved forms.
		{"extra_currency", "EX-42", "The invoice is 2026 dollars total.", "The invoice is twenty twenty-six dollars total.", false, false, false, false, "suffix dollars excluded from paired-year conversion"},
		{"extra_currency", "EX-43", "The invoice is 2026 euros total.", "The invoice is twenty twenty-six euros total.", false, false, false, false, "suffix euros excluded from paired-year conversion"},
		{"extra_currency", "EX-44", "The invoice is 2026 pounds total.", "The invoice is twenty twenty-six pounds total.", false, false, false, false, "suffix pounds excluded from paired-year conversion"},
		{"extra_currency", "EX-45", "The invoice is 2026 yen total.", "The invoice is twenty twenty-six yen total.", false, false, false, false, "suffix yen excluded from paired-year conversion"},
		{"extra_currency", "EX-46", "The fee is 2026 cents total.", "The fee is twenty twenty-six cents total.", false, false, false, false, "suffix cents excluded from paired-year conversion"},
		{"extra_currency", "EX-47", "The cost is $ 2026 total.", "The cost is $ twenty twenty-six total.", false, false, false, false, "spaced prefix $ 2026 excluded from paired-year conversion"},
		{"extra_currency", "EX-48", "The cost is € 2026 total.", "The cost is € twenty twenty-six total.", false, false, false, false, "spaced prefix € 2026 excluded from paired-year conversion"},
		{"extra_currency", "EX-49", "The invoice is 2026 dollars total.", "The invoice is 2026 dollars total.", true, true, true, true, "identical suffix currency amount preserved"},
		{"extra_currency", "EX-50", "The invoice is 2026 dollars total.", "The invoice is two thousand twenty-six dollars total.", true, true, false, false, "ordinary cardinal currency preserved"},
		{"extra_currency", "EX-51", "The cost is $ 2026 total.", "The cost is $ 2026 total.", true, true, true, true, "identical spaced prefix currency preserved"},
		{"extra_currency", "EX-52", "The cost is $ 2026 total.", "The cost is $ two thousand twenty-six total.", true, true, false, false, "spaced prefix + ordinary cardinal currency preserved"},
		{"extra_currency", "EX-53", "In 2026, dollars rose sharply.", "In twenty twenty-six, dollars rose sharply.", true, true, false, false, "comma-separated prose dollars does not block year"},
		{"extra_currency", "EX-54", "In 2026 $50 was spent on tools.", "In twenty twenty-six $50 was spent on tools.", true, true, false, false, "adjacent $50 does not block year"},
	}
}

func TestFN01Rehearsal_Pinned(t *testing.T) {
	mode := os.Getenv("VM12722_FN01_REHEARSAL_MODE")
	if mode == "" {
		mode = "characterize"
	}
	prepPairs := fn01All96PrepPairs()
	extraPairs := fn01ExtraControlPairs()

	seen := map[string]bool{}
	prepCounts := map[string]int{"TA": 0, "TR": 0, "FA": 0, "FR": 0}
	extraCounts := map[string]int{"TA": 0, "TR": 0, "FA": 0, "FR": 0}
	totalCounts := map[string]int{"TA": 0, "TR": 0, "FA": 0, "FR": 0}
	groupCounts := map[string]map[string]int{}
	var results []fn01RehearsalResult
	drifts := 0

	runSet := func(setName string, pairs []fn01Pair, setCounts map[string]int) {
		for _, p := range pairs {
			if seen[p.id] {
				t.Fatalf("duplicate id %s", p.id)
			}
			seen[p.id] = true
			r := evalFN01Pair(t, p, false)
			row := fn01RehearsalResult{
				Set:        setName,
				Group:      r.Group,
				ID:         r.ID,
				SideA:      r.SideA,
				SideB:      r.SideB,
				WantFwd:    r.WantFwd,
				WantRev:    r.WantRev,
				Forward:    r.Forward,
				Reverse:    r.Reverse,
				ForwardWhy: r.ForwardWhy,
				ReverseWhy: r.ReverseWhy,
				ClassFwd:   r.ClassFwd,
				ClassRev:   r.ClassRev,
				ExactWantF: r.ExactWantF,
				ExactWantR: r.ExactWantR,
				ExactFwd:   r.ExactFwd,
				ExactRev:   r.ExactRev,
				ExactDrift: r.ExactDrift,
				Desc:       r.Desc,
			}
			if row.ExactDrift > 0 {
				drifts += row.ExactDrift
				t.Errorf("%s: exact drift %d (exact fwd=%q rev=%q, pinned fwd=%t rev=%t)",
					p.id, row.ExactDrift, row.ExactFwd, row.ExactRev, p.exactFwd, p.exactR)
			}
			for _, c := range []string{row.ClassFwd, row.ClassRev} {
				setCounts[c]++
				totalCounts[c]++
				if groupCounts[p.group] == nil {
					groupCounts[p.group] = map[string]int{}
				}
				groupCounts[p.group][c]++
			}
			if mode == "target" && (row.Forward != p.wantFwd || row.Reverse != p.wantRev) {
				t.Errorf("%s (%s): %q <-> %q: got fwd=%t rev=%t, want fwd=%t rev=%t (%s)",
					p.id, setName, p.a, p.b, row.Forward, row.Reverse, p.wantFwd, p.wantRev, p.desc)
			}
			t.Logf("fn01_reh %s %s %s want=%t/%t got=%t/%t class=%s/%s why=%q/%q exact=%q/%q %q <-> %q",
				setName, p.group, p.id, p.wantFwd, p.wantRev, row.Forward, row.Reverse,
				row.ClassFwd, row.ClassRev, row.ForwardWhy, row.ReverseWhy,
				row.ExactFwd, row.ExactRev, p.a, p.b)
			results = append(results, row)
		}
	}

	runSet("prep96", prepPairs, prepCounts)
	runSet("extra54", extraPairs, extraCounts)

	var groups []string
	for g := range groupCounts {
		groups = append(groups, g)
	}
	sort.Strings(groups)
	for _, g := range groups {
		c := groupCounts[g]
		t.Logf("GROUP %s TA=%d TR=%d FA=%d FR=%d", g, c["TA"], c["TR"], c["FA"], c["FR"])
	}
	t.Logf("SUMMARY fn01_rehearsal (%s): prep96_pairs=%d TA=%d TR=%d FA=%d FR=%d | extra54_pairs=%d TA=%d TR=%d FA=%d FR=%d | total_pairs=%d directed=%d TA=%d TR=%d FA=%d FR=%d exact_drifts=%d",
		mode,
		len(prepPairs), prepCounts["TA"], prepCounts["TR"], prepCounts["FA"], prepCounts["FR"],
		len(extraPairs), extraCounts["TA"], extraCounts["TR"], extraCounts["FA"], extraCounts["FR"],
		len(results), 2*len(results), totalCounts["TA"], totalCounts["TR"], totalCounts["FA"], totalCounts["FR"], drifts)

	if out := os.Getenv("VM12722_FN01_REHEARSAL_OUT"); out != "" {
		snap := fn01RehearsalSnapshot{
			Mode:        mode,
			PrepPairs:   len(prepPairs),
			PrepCounts:  prepCounts,
			ExtraPairs:  len(extraPairs),
			ExtraCounts: extraCounts,
			TotalPairs:  len(results),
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
