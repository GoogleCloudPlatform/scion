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
	"slices"
	"testing"
)

type meridiemTestCase struct {
	name       string
	sideA      string
	sideB      string
	wantAccept bool
}

func assertMeridiemTokenKeysAligned(t *testing.T, label, s string) {
	t.Helper()
	wt := tokenizeWithKeys(s)
	if len(wt.tokens) != len(wt.spanKeys) ||
		len(wt.tokens) != len(wt.homographKeys) ||
		len(wt.tokens) != len(wt.signKeys) ||
		len(wt.tokens) != len(wt.negKeys) ||
		len(wt.tokens) != len(wt.meridiemKeys) ||
		len(numericSignsOf(s)) != len(numbersOf(wt.tokens)) {
		t.Errorf("%s: token/key length misalignment on %q: tokens=%d span=%d hom=%d sign=%d neg=%d merid=%d numSigns=%d nums=%d",
			label, s, len(wt.tokens), len(wt.spanKeys), len(wt.homographKeys), len(wt.signKeys), len(wt.negKeys), len(wt.meridiemKeys),
			len(numericSignsOf(s)), len(numbersOf(wt.tokens)))
	}
}

func runMeridiemBidirectionalCases(t *testing.T, cases []meridiemTestCase) {
	t.Helper()
	for _, tc := range cases {
		assertMeridiemTokenKeysAligned(t, tc.name+"/sideA", tc.sideA)
		assertMeridiemTokenKeysAligned(t, tc.name+"/sideB", tc.sideB)

		dirs := []struct {
			dir        string
			approved   string
			transcript string
		}{
			{"A->B", tc.sideA, tc.sideB},
			{"B->A", tc.sideB, tc.sideA},
		}
		for _, d := range dirs {
			reason := VerifyTranscript(d.approved, d.transcript)
			gotAccept := reason == VerifyOK
			if gotAccept != tc.wantAccept {
				t.Errorf("%s (%s): VerifyTranscript(%q, %q) = %q (accept=%t), want accept=%t",
					tc.name, d.dir, d.approved, d.transcript, reason, gotAccept, tc.wantAccept)
			}
		}
	}
}

func TestVerifyTranscript_MeridiemSpacingAndJoining(t *testing.T) {
	cases := []meridiemTestCase{
		// Faithful positives: core 12-hour meridiem spacing and joining.
		{"3 PM <-> three p m",
			"The meeting is at 3 PM today.",
			"The meeting is at three p m today.", true},
		{"3 PM <-> 3pm",
			"The meeting is at 3 PM today.",
			"The meeting is at 3pm today.", true},
		{"3pm <-> three p m",
			"The meeting is at 3pm today.",
			"The meeting is at three p m today.", true},
		{"9 AM <-> nine a m",
			"The standup starts at 9 AM today.",
			"The standup starts at nine a m today.", true},
		{"9 AM <-> 9am",
			"The standup starts at 9 AM today.",
			"The standup starts at 9am today.", true},
		{"9am <-> nine a m",
			"The standup starts at 9am today.",
			"The standup starts at nine a m today.", true},
		{"3:15 PM <-> three fifteen p m",
			"Review by 3:15 PM today.",
			"Review by three fifteen p m today.", true},
		{"3:15 PM <-> 3:15pm",
			"Review by 3:15 PM today.",
			"Review by 3:15pm today.", true},
		{"3:15pm <-> three fifteen p m",
			"Review by 3:15pm today.",
			"Review by three fifteen p m today.", true},

		// Dotted meridiems, minutes, bounds, positions, wrappers, whitespace, timezones, repeated times.
		{"3p.m. <-> 3 PM",
			"The meeting is at 3p.m. today.",
			"The meeting is at 3 PM today.", true},
		{"9a.m. <-> nine a. m.",
			"The standup starts at 9a.m. today.",
			"The standup starts at nine a. m. today.", true},
		{"3:15p.m. <-> 3:15 p. m.",
			"Review by 3:15p.m. today.",
			"Review by 3:15 p. m. today.", true},
		{"9:05am <-> 9:05 AM",
			"The backup runs at 9:05am today.",
			"The backup runs at 9:05 AM today.", true},
		{"9:05am <-> 9:05 a m",
			"The backup runs at 9:05am today.",
			"The backup runs at 9:05 a m today.", true},
		{"12:00pm <-> 12:00 PM",
			"The freeze starts at 12:00pm today.",
			"The freeze starts at 12:00 PM today.", true},
		{"12:00am <-> 12:00 a m",
			"The window opens at 12:00am today.",
			"The window opens at 12:00 a m today.", true},
		{"3:45pm <-> three forty-five p m",
			"Deploy finishes at 3:45pm today.",
			"Deploy finishes at three forty-five p m today.", true},
		{"3:45 PM <-> three forty five p m",
			"Deploy finishes at 3:45 PM today.",
			"Deploy finishes at three forty five p m today.", true},
		{"1am <-> one a m",
			"Maintenance starts at 1am today.",
			"Maintenance starts at one a m today.", true},
		{"12pm <-> twelve p m",
			"The freeze starts at 12pm today.",
			"The freeze starts at twelve p m today.", true},
		{"utterance-initial 3pm <-> 3 PM",
			"3pm is the cutoff for main.",
			"3 PM is the cutoff for main.", true},
		{"utterance-final 3pm. <-> three p m.",
			"The meeting is at 3pm.",
			"The meeting is at three p m.", true},
		{"parenthesized (3pm) <-> (3 PM)",
			"The meeting (3pm) is confirmed.",
			"The meeting (3 PM) is confirmed.", true},
		{"quoted \"9am\" <-> \"nine a m\"",
			"She said \"9am\" for standup.",
			"She said \"nine a m\" for standup.", true},
		{"narrow NBSP 3\\u202fPM <-> 3pm",
			"The meeting is at 3\u202fPM today.",
			"The meeting is at 3pm today.", true},
		{"NBSP nine\\u00a0a\\u00a0m <-> 9am",
			"The standup starts at nine\u00a0a\u00a0m today.",
			"The standup starts at 9am today.", true},
		{"3pm UTC <-> 3 PM UTC",
			"The release cuts at 3pm UTC today.",
			"The release cuts at 3 PM UTC today.", true},
		{"three p m UTC <-> 3 PM UTC",
			"The release cuts at three p m UTC today.",
			"The release cuts at 3 PM UTC today.", true},
		{"3pm PT <-> three p m PT",
			"The release cuts at 3pm PT today.",
			"The release cuts at three p m PT today.", true},
		{"repeated 9am to 3pm <-> nine a m to three p m",
			"Support hours are 9am to 3pm today.",
			"Support hours are nine a m to three p m today.", true},

		// Negative controls: switched periods (AM <-> PM) and timezones.
		{"3am vs 3pm",
			"The meeting is at 3am today.",
			"The meeting is at 3pm today.", false},
		{"3pm vs 3 AM",
			"The meeting is at 3pm today.",
			"The meeting is at 3 AM today.", false},
		{"3am vs three p m",
			"The meeting is at 3am today.",
			"The meeting is at three p m today.", false},
		{"9 a.m. vs 9 p.m.",
			"The standup starts at 9 a.m. today.",
			"The standup starts at 9 p.m. today.", false},
		{"9am vs nine p m",
			"The standup starts at 9am today.",
			"The standup starts at nine p m today.", false},
		{"3:15pm vs 3:15am",
			"Review by 3:15pm today.",
			"Review by 3:15am today.", false},
		{"3:15 PM vs three fifteen a m",
			"Review by 3:15 PM today.",
			"Review by three fifteen a m today.", false},
		{"12am vs 12pm",
			"The freeze starts at 12am today.",
			"The freeze starts at 12pm today.", false},
		{"repeated swap 9am..3pm vs 9pm..3am",
			"Support hours are 9am to 3pm today.",
			"Support hours are 9pm to 3am today.", false},
		{"timezone swap 3pm UTC vs 3pm PST",
			"The release cuts at 3pm UTC today.",
			"The release cuts at 3pm PST today.", false},
		{"timezone swap 3pm PT vs three p m ET",
			"The release cuts at 3pm PT today.",
			"The release cuts at three p m ET today.", false},

		// Negative controls: changed hours, minutes, or dropped meridiem.
		{"3:00pm vs 3pm (standalone :00 with matching meridiem)",
			"The meeting is at 3:00pm today.",
			"The meeting is at 3pm today.", true},
		{"3:15pm vs 3pm (nonzero minutes dropped)",
			"The meeting is at 3:15pm today.",
			"The meeting is at 3pm today.", false},
		{"3:00pm vs 3am (mismatched period)",
			"The meeting is at 3:00pm today.",
			"The meeting is at 3am today.", false},
		{"3:15pm vs 3:51pm (minutes swapped)",
			"Review by 3:15pm today.",
			"Review by 3:51pm today.", false},
		{"3:15pm vs 3:50pm",
			"Review by 3:15pm today.",
			"Review by 3:50pm today.", false},
		{"9:05am vs 9:50am",
			"The backup runs at 9:05am today.",
			"The backup runs at 9:50am today.", false},
		{"3pm vs 4pm",
			"The meeting is at 3pm today.",
			"The meeting is at 4pm today.", false},
		{"3pm vs 3 (dropped meridiem)",
			"The meeting is at 3pm today.",
			"The meeting is at 3 today.", false},

		// Negative controls: invalid 12-hour hours or minutes.
		{"0pm vs 0 PM (0 invalid in 12h)",
			"The alert fired at 0pm today.",
			"The alert fired at 0 PM today.", false},
		{"0pm vs zero p m",
			"The alert fired at 0pm today.",
			"The alert fired at zero p m today.", false},
		{"00pm vs 00 PM",
			"The alert fired at 00pm today.",
			"The alert fired at 00 PM today.", false},
		{"13pm vs 13 PM",
			"The alert fired at 13pm today.",
			"The alert fired at 13 PM today.", false},
		{"13pm vs thirteen p m",
			"The alert fired at 13pm today.",
			"The alert fired at thirteen p m today.", false},
		{"25:00pm vs 25:00 PM",
			"The cutoff is 25:00pm today.",
			"The cutoff is 25:00 PM today.", false},
		{"25:00 vs 25:00pm",
			"The cutoff is 25:00 today.",
			"The cutoff is 25:00pm today.", false},
		{"13:00pm vs 13:00 PM",
			"The cutoff is 13:00pm today.",
			"The cutoff is 13:00 PM today.", false},
		{"0:30pm vs 0:30 PM",
			"The cutoff is 0:30pm today.",
			"The cutoff is 0:30 PM today.", false},
		{"3:60pm vs 3:60 PM",
			"The cutoff is 3:60pm today.",
			"The cutoff is 3:60 PM today.", false},
		{"3:60pm vs three sixty p m",
			"The cutoff is 3:60pm today.",
			"The cutoff is three sixty p m today.", false},
		{"9:99am vs 9:99 AM",
			"The cutoff is 9:99am today.",
			"The cutoff is 9:99 AM today.", false},
		{"9:99am vs nine ninety-nine a m",
			"The cutoff is 9:99am today.",
			"The cutoff is nine ninety-nine a m today.", false},
		{"3:5pm vs 3:5 PM (single-digit min)",
			"The cutoff is 3:5pm today.",
			"The cutoff is 3:5 PM today.", false},
		{"003pm vs 003 PM (3-digit hour)",
			"The cutoff is 003pm today.",
			"The cutoff is 003 PM today.", false},
		{"3:15:00pm vs 3:15:00 PM (seconds)",
			"The cutoff is 3:15:00pm today.",
			"The cutoff is 3:15:00 PM today.", false},
		{"3:10:05pm vs 3:10:05 PM (seconds with 1..12 min)",
			"The cutoff is 3:10:05pm today.",
			"The cutoff is 3:10:05 PM today.", false},
		{"3.5pm vs 3.5 PM (decimal hour)",
			"The cutoff is 3.5pm today.",
			"The cutoff is 3.5 PM today.", false},

		// Negative controls: identifiers, versions, commit SHAs, and signed prefixes.
		{"req-3pm vs req-3 PM",
			"Check ticket req-3pm before merge.",
			"Check ticket req-3 PM before merge.", false},
		{"req-3pm vs req 3 p m",
			"Check ticket req-3pm before merge.",
			"Check ticket req 3 p m before merge.", false},
		{"3pm_v2 vs 3 PM v2",
			"Deploy tag 3pm_v2 on staging.",
			"Deploy tag 3 PM v2 on staging.", false},
		{"3pm_v2 vs 3 pm_v2",
			"Deploy tag 3pm_v2 on staging.",
			"Deploy tag 3 pm_v2 on staging.", false},
		{"abc3pm vs abc 3 PM",
			"Check worker abc3pm on staging.",
			"Check worker abc 3 PM on staging.", false},
		{"3pm:8080 vs 3 PM 8080",
			"Bind host 3pm:8080 on staging.",
			"Bind host 3 PM 8080 on staging.", false},
		{"3pm:8080 vs 3 pm:8080",
			"Bind host 3pm:8080 on staging.",
			"Bind host 3 pm:8080 on staging.", false},
		{"v1.3pm vs v1 3 PM",
			"Release v1.3pm is queued.",
			"Release v1 3 PM is queued.", false},
		{"#3pm vs #3 PM",
			"Tag #3pm is queued.",
			"Tag #3 PM is queued.", false},
		{"@3pm vs @3 PM",
			"Handle @3pm is queued.",
			"Handle @3 PM is queued.", false},
		{"org/3pm vs org/3 PM",
			"Repo org/3pm is queued.",
			"Repo org/3 PM is queued.", false},
		{"3pm/4pm vs 3 PM 4 PM",
			"Slots 3pm/4pm are open.",
			"Slots 3 PM 4 PM are open.", false},
		{"3pm-4pm vs 3 PM 4 PM",
			"Slots 3pm-4pm are open.",
			"Slots 3 PM 4 PM are open.", false},
		{"3pm.com vs 3 PM com",
			"Host 3pm.com is unreachable.",
			"Host 3 PM com is unreachable.", false},
		{"commit SHA-like 3pmdeadbeef vs 3 PM deadbeef",
			"Commit 3pmdeadbeef landed on main.",
			"Commit 3 PM deadbeef landed on main.", false},
		{"commit SHA-like a1b2c3pm vs a1b2c 3 PM",
			"Commit a1b2c3pm landed on main.",
			"Commit a1b2c 3 PM landed on main.", false},
		{"signed -3pm vs -3 PM",
			"Offset -3pm is invalid.",
			"Offset -3 PM is invalid.", false},
		{"signed +3pm vs +3 PM",
			"Offset +3pm is invalid.",
			"Offset +3 PM is invalid.", false},
		{"signed wrapper -(3pm) vs -(3 PM)",
			"Offset -(3pm) is invalid.",
			"Offset -(3 PM) is invalid.", false},
		{"3pm% vs 3 PM %",
			"Metric 3pm% is invalid.",
			"Metric 3 PM % is invalid.", false},

		// Negative controls: line breaks across hour/minute/meridiem components.
		{"3\\npm vs 3 PM",
			"The meeting is at 3\npm today.",
			"The meeting is at 3 PM today.", false},
		{"3\\npm vs 3pm",
			"The meeting is at 3\npm today.",
			"The meeting is at 3pm today.", false},
		{"3\\npm vs three p m",
			"The meeting is at 3\npm today.",
			"The meeting is at three p m today.", false},
		{"3\\r\\npm vs 3pm",
			"The meeting is at 3\r\npm today.",
			"The meeting is at 3pm today.", false},
		{"nine\\na m vs 9 AM",
			"The standup starts at nine\na m today.",
			"The standup starts at 9 AM today.", false},
		{"nine\\na m vs 9am",
			"The standup starts at nine\na m today.",
			"The standup starts at 9am today.", false},
		{"nine a\\nm vs 9 AM",
			"The standup starts at nine a\nm today.",
			"The standup starts at 9 AM today.", false},
		{"nine a\\nm vs 9am",
			"The standup starts at nine a\nm today.",
			"The standup starts at 9am today.", false},
		{"three\\np m vs 3 PM",
			"The meeting is at three\np m today.",
			"The meeting is at 3 PM today.", false},
		{"3:15\\npm vs 3:15pm",
			"Review by 3:15\npm today.",
			"Review by 3:15pm today.", false},
		{"three\\nfifteen p m vs 3:15 PM",
			"Review by three\nfifteen p m today.",
			"Review by 3:15 PM today.", false},
		{"nine\\u2028a m vs 9 AM",
			"The standup starts at nine\u2028a m today.",
			"The standup starts at 9 AM today.", false},

		// Negative controls: broken punctuation and held spaced "can not".
		{"3, pm vs 3pm",
			"The meeting is at 3, pm today.",
			"The meeting is at 3pm today.", false},
		{"3. pm vs 3pm",
			"The meeting is at 3. pm today.",
			"The meeting is at 3pm today.", false},
		{"3 p, m vs 3 PM",
			"The meeting is at 3 p, m today.",
			"The meeting is at 3 PM today.", false},
		{"3 p-m vs 3 PM",
			"The meeting is at 3 p-m today.",
			"The meeting is at 3 PM today.", false},
		{"3p'm vs 3 PM",
			"The meeting is at 3p'm today.",
			"The meeting is at 3 PM today.", false},
		{"3 p'm vs 3 PM",
			"The meeting is at 3 p'm today.",
			"The meeting is at 3 PM today.", false},
		{"3 p.m (missing dot) vs 3pm",
			"The meeting is at 3 p.m today.",
			"The meeting is at 3pm today.", false},
		{"th.ree p m vs 3 PM",
			"The meeting is at th.ree p m today.",
			"The meeting is at 3 PM today.", false},
		{"spaced can not held vs can't (with 3pm)",
			"We can not ship at 3pm today.",
			"We can't ship at 3pm today.", false},
		{"spaced can not held vs cannot (with 3pm)",
			"We can not ship at 3pm today.",
			"We cannot ship at 3pm today.", false},
	}

	runMeridiemBidirectionalCases(t, cases)
}

func TestVerifyTranscript_MeridiemWholeTimeGrouping(t *testing.T) {
	cases := []meridiemTestCase{
		// Whole-time grouping boundaries: malformed numeric separators, line breaks, punctuation, and positives.
		{"3:10pm vs 3 10 PM (malformed numeric sep)", "3:10pm", "3 10 PM", false},
		{"3:11pm vs 3\\n11 PM (line break)", "3:11pm", "3\n11 PM", false},
		{"3:12pm vs three, twelve PM (punctuation)", "3:12pm", "three, twelve PM", false},
		{"3:10pm vs three\\nten p m (line break)", "3:10pm", "three\nten p m", false},
		{"3:10pm <-> three ten p m", "3:10pm", "three ten p m", true},
		{"3:10pm <-> 3:10 PM", "3:10pm", "3:10 PM", true},
		{"3pm <-> 3 PM", "3pm", "3 PM", true},
		{"3pm vs 3 a m", "3pm", "3 a m", false},
		{"3:11pm vs 3: 11 PM (malformed numeric sep)", "3:11pm", "3: 11 PM", false},
		{"3:11pm vs 3. 11 pm (punctuation)", "3:11pm", "3. 11 pm", false},
		{"3:11pm vs 3; 11pm (grouping mismatch)", "3:11pm", "3; 11pm", false},
		{"3:11pm vs 3:1,1 PM", "3:11pm", "3:1,1 PM", false},
		{"3:10pm vs 3, 10pm (grouping mismatch)", "3:10pm", "3, 10pm", false},
		{"3:10pm vs 3:10am", "3:10pm", "3:10am", false},
		{"3:30pm vs three th.irty pm", "3:30pm", "three th.irty pm", false},
		{"3pm vs - (3 PM)", "3pm", "- (3 PM)", false},
		{"3pm vs 3 p m:#", "3pm", "3 p m:#", false},
		{"3pm vs 3pm UTC", "3pm", "3pm UTC", false},
		{"3pm <-> 3 pm.", "3pm", "3 pm.", true},
		{"3:11pm vs three. eleven p m (punctuation)", "3:11pm", "three. eleven p m", false},
		{"3:12pm <-> three twelve pm", "3:12pm", "three twelve pm", true},
		{"3:12pm vs 3\\r\\n12pm (line break grouping mismatch)", "3:12pm", "3\r\n12pm", false},
		{"3:15pm <-> 3:15 pm", "3:15pm", "3:15 pm", true},
		{"3:15pm <-> three fifteen p m", "3:15pm", "three fifteen p m", true},
		{"3:15pm vs 3 15 p m", "3:15pm", "3 15 p m", false},
		{"3:15pm <-> 3:15 p.m.", "3:15pm", "3:15 p.m.", true},

		// Independent number + valid separate hour-only time on both sides, plus spoken 10/11/12-minute times.
		{"Room 3, 10pm <-> Room 3, 10 PM",
			"Room 3, 10pm is booked.", "Room 3, 10 PM is booked.", true},
		{"Room 3, 10pm <-> Room three, ten p m",
			"Room 3, 10pm is booked.", "Room three, ten p m is booked.", true},
		{"Step 3\\n11 PM <-> Step 3\\n11pm",
			"Step 3\n11 PM cutoff.", "Step 3\n11pm cutoff.", true},
		{"Step 3\\n11 PM <-> Step three\\neleven p m",
			"Step 3\n11 PM cutoff.", "Step three\neleven p m cutoff.", true},
		{"Item 3: 11 PM <-> Item 3: 11pm",
			"Item 3: 11 PM cutoff.", "Item 3: 11pm cutoff.", true},
		{"3; 11pm <-> 3; 11 PM",
			"Slot 3; 11pm is open.", "Slot 3; 11 PM is open.", true},
		{"3\\r\\n12pm <-> 3\\r\\n12 PM",
			"Batch 3\r\n12pm run.", "Batch 3\r\n12 PM run.", true},
		{"3. 11 pm <-> 3. 11pm",
			"Point 3. 11 pm start.", "Point 3. 11pm start.", true},
		{"3 10 PM <-> 3 10pm",
			"3 10 PM", "3 10pm", true},
		{"1:11pm <-> one eleven p m",
			"Call at 1:11pm today.", "Call at one eleven p m today.", true},
		{"11:12pm <-> eleven twelve p m",
			"Call at 11:12pm today.", "Call at eleven twelve p m today.", true},
		{"12:10am <-> twelve ten a m",
			"Call at 12:10am today.", "Call at twelve ten a m today.", true},

		// Grouping mismatches across mixed spoken/digit forms and non-standalone structures.
		{"3:10pm vs three 10 PM (mixed)", "3:10pm", "three 10 PM", false},
		{"3:10pm vs 3 ten PM (mixed)", "3:10pm", "3 ten PM", false},
		{"three ten p m vs 3 10 PM", "three ten p m", "3 10 PM", false},
		{"11:12pm vs 11 12 PM", "11:12pm", "11 12 PM", false},
		{"11:12pm vs eleven, twelve PM", "11:12pm", "eleven, twelve PM", false},
		{"10:11pm vs 10\\n11 PM", "10:11pm", "10\n11 PM", false},
		{"10:11:12pm vs 10:11:12 PM (seconds)", "10:11:12pm", "10:11:12 PM", false},
		{"three:10pm vs 3:10pm", "three:10pm", "3:10pm", false},
		{"3:10pm vs 3:10:pm", "3:10pm", "3:10:pm", false},
		{"(3) 10pm vs (3:10pm)", "(3) 10pm", "(3:10pm)", false},
	}

	runMeridiemBidirectionalCases(t, cases)
}

func TestTokenizeWithKeys_MeridiemKeyGrouping(t *testing.T) {
	tests := []struct {
		input    string
		wantToks []string
		wantKeys []string
	}{
		{
			input:    "3pm",
			wantToks: []string{"3", "pm"},
			wantKeys: []string{"h", "m"},
		},
		{
			input:    "3 PM",
			wantToks: []string{"3", "pm"},
			wantKeys: []string{"h", "m"},
		},
		{
			input:    "three p m",
			wantToks: []string{"3", "pm"},
			wantKeys: []string{"h", "m"},
		},
		{
			input:    "3:10pm",
			wantToks: []string{"3", "10", "pm"},
			wantKeys: []string{"hm_h", "hm_m", "hm_p"},
		},
		{
			input:    "3:10 PM",
			wantToks: []string{"3", "10", "pm"},
			wantKeys: []string{"hm_h", "hm_m", "hm_p"},
		},
		{
			input:    "three ten p m",
			wantToks: []string{"3", "10", "pm"},
			wantKeys: []string{"hm_h", "hm_m", "hm_p"},
		},
		{
			input:    "3 10 PM",
			wantToks: []string{"3", "10", "pm"},
			wantKeys: []string{"", "h", "m"},
		},
		{
			input:    "3\n11 PM",
			wantToks: []string{"3", "11", "pm"},
			wantKeys: []string{"", "h", "m"},
		},
		{
			input:    "three, twelve PM",
			wantToks: []string{"3", "12", "pm"},
			wantKeys: []string{"", "h", "m"},
		},
		{
			input:    "three\nten p m",
			wantToks: []string{"3", "10", "pm"},
			wantKeys: []string{"", "h", "m"},
		},
		{
			input:    "3: 11 PM",
			wantToks: []string{"3", "11", "pm"},
			wantKeys: []string{"", "h", "m"},
		},
		{
			input:    "3. 11 pm",
			wantToks: []string{"3", "11", "pm"},
			wantKeys: []string{"", "h", "m"},
		},
		{
			input:    "3; 11pm",
			wantToks: []string{"3", "11", "pm"},
			wantKeys: []string{"", "h", "m"},
		},
		{
			input:    "3, 10pm",
			wantToks: []string{"3", "10", "pm"},
			wantKeys: []string{"", "h", "m"},
		},
		{
			input:    "3\r\n12pm",
			wantToks: []string{"3", "12", "pm"},
			wantKeys: []string{"", "h", "m"},
		},
		{
			input:    "three. eleven p m",
			wantToks: []string{"3", "11", "pm"},
			wantKeys: []string{"", "h", "m"},
		},
		{
			input:    "Room 3, 10pm",
			wantToks: []string{"room", "3", "10", "pm"},
			wantKeys: []string{"", "", "h", "m"},
		},
		{
			input:    "Room three, ten p m",
			wantToks: []string{"room", "3", "10", "pm"},
			wantKeys: []string{"", "", "h", "m"},
		},
		{
			input:    "I am at 3:15pm",
			wantToks: []string{"i", "am", "at", "3", "15", "pm"},
			wantKeys: []string{"", "", "", "hm_h", "hm_m", "hm_p"},
		},
	}

	for _, tc := range tests {
		wt := tokenizeWithKeys(tc.input)
		if len(wt.tokens) != len(wt.meridiemKeys) {
			t.Errorf("%q: tokens=%d != meridiemKeys=%d", tc.input, len(wt.tokens), len(wt.meridiemKeys))
		}
		if !slices.Equal(wt.tokens, tc.wantToks) {
			t.Errorf("%q: tokens=%v, want %v", tc.input, wt.tokens, tc.wantToks)
		}
		if !slices.Equal(wt.meridiemKeys, tc.wantKeys) {
			t.Errorf("%q: meridiemKeys=%v, want %v", tc.input, wt.meridiemKeys, tc.wantKeys)
		}
	}
}

func TestVerifyExactTranscript_MeridiemStrictnessPreserved(t *testing.T) {
	strictRejects := []struct {
		a, b string
	}{
		{"The meeting is at 3 PM today.", "The meeting is at 3pm today."},
		{"The meeting is at 3 PM today.", "The meeting is at three p m today."},
		{"The standup starts at 9 AM today.", "The standup starts at 9am today."},
		{"The standup starts at 9 AM today.", "The standup starts at nine a m today."},
		{"Review by 3:15 PM today.", "Review by three fifteen p m today."},
	}
	for _, tc := range strictRejects {
		if got := VerifyExactTranscript(tc.a, tc.b); got == VerifyOK {
			t.Errorf("VerifyExactTranscript(%q, %q) = VerifyOK, want rejection", tc.a, tc.b)
		}
		if got := VerifyExactTranscript(tc.b, tc.a); got == VerifyOK {
			t.Errorf("VerifyExactTranscript(%q, %q) = VerifyOK, want rejection", tc.b, tc.a)
		}
	}
}
