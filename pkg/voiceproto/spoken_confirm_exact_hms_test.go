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

package voiceproto

import (
	"strings"
	"testing"
)

func vm13338GuardedPairs() []sepTracePair {
	hugeHour := strings.Repeat("9", 30)
	return []sepTracePair{
		// 1. Row 23 anchor (mismatch)
		{
			id: "G-ROW23-01", category: "hms_mismatch",
			a: "Check 3:15:20", b: "Check 3 15 20",
			fromTok: "3:15:20", toTok: "3 15 20",
		},

		// 2. Missing first colon (incl. MM > 23)
		{
			id: "G-MFC-01", category: "hms_mismatch",
			a: "Check 3:15:20", b: "Check 3 15:20",
			fromTok: "3:15:20", toTok: "3 15:20",
		},
		{
			id: "G-MFC-02", category: "hms_mismatch",
			a: "Check 12:34:56", b: "Check 12 34:56",
			fromTok: "12:34:56", toTok: "12 34:56",
		},
		{
			id: "G-MFC-03", category: "hms_mismatch",
			a: "Check 25:10:05", b: "Check 25 10:05",
			fromTok: "25:10:05", toTok: "25 10:05",
		},

		// 3. Missing second colon (incl. H > 23)
		{
			id: "G-MSC-01", category: "hms_mismatch",
			a: "Check 3:15:20", b: "Check 3:15 20",
			fromTok: "3:15:20", toTok: "3:15 20",
		},
		{
			id: "G-MSC-02", category: "hms_mismatch",
			a: "Check 25:10:05", b: "Check 25:10 05",
			fromTok: "25:10:05", toTok: "25:10 05",
		},
		{
			id: "G-MSC-03", category: "hms_mismatch",
			a: "Check 100:02:03", b: "Check 100:02 03",
			fromTok: "100:02:03", toTok: "100:02 03",
		},

		// 4. Missing both colons across clock & duration (incl. huge hour)
		{
			id: "G-MBC-01", category: "hms_mismatch",
			a: "Check 03:15:20", b: "Check 03 15 20",
			fromTok: "03:15:20", toTok: "03 15 20",
		},
		{
			id: "G-MBC-02", category: "hms_mismatch",
			a: "Check 1:02:03", b: "Check 1 02 03",
			fromTok: "1:02:03", toTok: "1 02 03",
		},
		{
			id: "G-MBC-03", category: "hms_mismatch",
			a: "Check 12:34:56", b: "Check 12 34 56",
			fromTok: "12:34:56", toTok: "12 34 56",
		},
		{
			id: "G-MBC-04", category: "hms_mismatch",
			a: "Check 0:45:10", b: "Check 0 45 10",
			fromTok: "0:45:10", toTok: "0 45 10",
		},
		{
			id: "G-MBC-05", category: "hms_mismatch",
			a: "Check 25:10:05", b: "Check 25 10 05",
			fromTok: "25:10:05", toTok: "25 10 05",
		},
		{
			id: "G-MBC-06", category: "hms_mismatch",
			a: "Check 100:02:03", b: "Check 100 02 03",
			fromTok: "100:02:03", toTok: "100 02 03",
		},
		{
			id: "G-MBC-07", category: "hms_mismatch",
			a: "Duration " + hugeHour + ":02:03", b: "Duration " + hugeHour + " 02 03",
			fromTok: hugeHour + ":02:03", toTok: hugeHour + " 02 03",
		},

		// 5. Replaced separators
		{
			id: "G-REP-01", category: "hms_mismatch",
			a: "Check 3:15:20", b: "Check 3;15;20",
			fromTok: "3:15:20", toTok: "3;15;20",
		},
		{
			id: "G-REP-02", category: "hms_mismatch",
			a: "Check 3:15:20", b: "Check 3,15,20",
			fromTok: "3:15:20", toTok: "3,15,20",
		},
		{
			id: "G-REP-03", category: "hms_mismatch",
			a: "Check 3:15:20", b: "Check 3.15.20",
			fromTok: "3:15:20", toTok: "3.15.20",
		},
		{
			id: "G-REP-04", category: "hms_mismatch",
			a: "Check 3:15:20", b: "Check 3\n15\n20",
			fromTok: "3:15:20", toTok: "3\n15\n20",
		},
		{
			id: "G-REP-05", category: "hms_mismatch",
			a: "Check 3:15:20", b: "Check 3:15;20",
			fromTok: "3:15:20", toTok: "3:15;20",
		},
		{
			id: "G-REP-06", category: "hms_mismatch",
			a: "Check 3:15:20", b: "Check 3;15:20",
			fromTok: "3:15:20", toTok: "3;15:20",
		},
		{
			id: "G-REP-07", category: "hms_mismatch",
			a: "Check 3:15:20", b: "Check 3:15\n20",
			fromTok: "3:15:20", toTok: "3:15\n20",
		},

		// 6. Changed values & leading zeros
		{
			id: "G-CHG-01", category: "hms_mismatch",
			a: "Check 3:15:20", b: "Check 4:15:20",
			fromTok: "3:15:20", toTok: "4:15:20",
		},
		{
			id: "G-CHG-02", category: "hms_mismatch",
			a: "Check 3:15:20", b: "Check 3:15:21",
			fromTok: "3:15:20", toTok: "3:15:21",
		},
		{
			id: "G-CHG-03", category: "hms_mismatch",
			a: "Check 3:15:20", b: "Check 03:15:20",
			fromTok: "3:15:20", toTok: "03:15:20",
		},

		// 7. Meridiem, CD-04, CD-05, AM/PM
		{
			id: "G-CD-01", category: "hms_mismatch",
			a: "Check 3:15:20pm", b: "Check 3 15 20pm",
			fromTok: "3:15:20pm", toTok: "3 15 20pm",
		},
		{
			id: "G-CD-02", category: "hms_mismatch",
			a: "Check 3:15:20 PM", b: "Check 3 15 20 PM",
			fromTok: "3:15:20 PM", toTok: "3 15 20 PM",
		},
		{
			id: "G-CD-03", category: "hms_mismatch",
			a: "Check 3:15:05 PM", b: "Check 3 15 05 PM",
			fromTok: "3:15:05 PM", toTok: "3 15 05 PM",
		},
		{
			id: "G-CD-04", category: "hms_mismatch",
			a: "Check 3:15:20pm", b: "Check 3:15:20 PM",
			fromTok: "3:15:20pm", toTok: "3:15:20 PM",
		},
		{
			id: "G-CD-05", category: "hms_mismatch",
			a: "Check 3:15:20", b: "Check three fifteen twenty",
			fromTok: "3:15:20", toTok: "three fifteen twenty",
		},
		{
			id: "G-CD-06", category: "hms_mismatch",
			a: "Check 3:15:20 AM", b: "Check 3:15:20 PM",
			fromTok: "3:15:20 AM", toTok: "3:15:20 PM",
		},

		// 8. Repeated, adjacent, compact range & comma list mismatches
		{
			id: "G-POS-01", category: "hms_mismatch",
			a: "Window 3:15:20 to 3:15:20.", b: "Window 3:15:20 to 3 15 20.",
			fromTok: "to 3:15:20", toTok: "to 3 15 20",
		},
		{
			id: "G-POS-02", category: "hms_mismatch",
			a: "Slots 3:15:20 4:30:40.", b: "Slots 3:15:20 4 30 40.",
			fromTok: "4:30:40", toTok: "4 30 40",
		},
		{
			id: "G-POS-03", category: "hms_mismatch",
			a: "Range 3:15:20-4:30:40.", b: "Range 3:15:20-4 30 40.",
			fromTok: "3:15:20-4:30:40", toTok: "3:15:20-4 30 40",
		},
		{
			id: "G-POS-04", category: "hms_mismatch",
			a: "Meet 3:15:20,4:30:40.", b: "Meet 3:15:20,4 30 40.",
			fromTok: "3:15:20,4:30:40", toTok: "3:15:20,4 30 40",
		},

		// 8b. R2 anomalous meridiem & wide/zero/padded hour mismatches (standalone, dotted, ranges, lists)
		{
			id: "G-R2-01", category: "hms_mismatch",
			a: "Check 0:30:40pm", b: "Check 0 30 40pm",
			fromTok: "0:30:40pm", toTok: "0 30 40pm",
		},
		{
			id: "G-R2-02", category: "hms_mismatch",
			a: "Check 0:30:40pm", b: "Check 0 30:40pm",
			fromTok: "0:30:40pm", toTok: "0 30:40pm",
		},
		{
			id: "G-R2-03", category: "hms_mismatch",
			a: "Check 00:30:40a.m.", b: "Check 00 30 40a.m.",
			fromTok: "00:30:40a.m.", toTok: "00 30 40a.m.",
		},
		{
			id: "G-R2-04", category: "hms_mismatch",
			a: "Check 13:30:40pm", b: "Check 13 30 40pm",
			fromTok: "13:30:40pm", toTok: "13 30 40pm",
		},
		{
			id: "G-R2-05", category: "hms_mismatch",
			a: "Check 25:30:40pm", b: "Check 25 30 40pm",
			fromTok: "25:30:40pm", toTok: "25 30 40pm",
		},
		{
			id: "G-R2-06", category: "hms_mismatch",
			a: "Check 25:30:40pm", b: "Check 25:30 40pm",
			fromTok: "25:30:40pm", toTok: "25:30 40pm",
		},
		{
			id: "G-R2-07", category: "hms_mismatch",
			a: "Check 25:30:40pm", b: "Check 25 30:40pm",
			fromTok: "25:30:40pm", toTok: "25 30:40pm",
		},
		{
			id: "G-R2-08", category: "hms_mismatch",
			a: "Check 100:30:40p.m.", b: "Check 100 30 40p.m.",
			fromTok: "100:30:40p.m.", toTok: "100 30 40p.m.",
		},
		{
			id: "G-R2-09", category: "hms_mismatch",
			a: "Check 0001:30:40pm", b: "Check 0001 30 40pm",
			fromTok: "0001:30:40pm", toTok: "0001 30 40pm",
		},
		{
			id: "G-R2-10", category: "hms_mismatch",
			a: "Duration " + hugeHour + ":30:40pm", b: "Duration " + hugeHour + " 30 40pm",
			fromTok: hugeHour + ":30:40pm", toTok: hugeHour + " 30 40pm",
		},
		{
			id: "G-R2-11", category: "hms_mismatch",
			a: "Check 25:30:40pm", b: "Check 25:30:40 PM",
			fromTok: "25:30:40pm", toTok: "25:30:40 PM",
		},
		{
			id: "G-R2-12", category: "hms_mismatch",
			a: "Check 3:15:20pm to 25:30:40pm", b: "Check 3:15:20pm to 25 30 40pm",
			fromTok: "25:30:40pm", toTok: "25 30 40pm",
		},
		{
			id: "G-R2-13", category: "hms_mismatch",
			a: "Check 3:15:20pm-100:30:40pm", b: "Check 3:15:20pm-100 30 40pm",
			fromTok: "3:15:20pm-100:30:40pm", toTok: "3:15:20pm-100 30 40pm",
		},
		{
			id: "G-R2-14", category: "hms_mismatch",
			a: "Check 3:15:20pm,0001:30:40pm", b: "Check 3:15:20pm,0001 30 40pm",
			fromTok: "3:15:20pm,0001:30:40pm", toTok: "3:15:20pm,0001 30 40pm",
		},

		// 9. Literal self-match & spaced range controls (accepted)
		{
			id: "G-CTL-01", category: "hms_control",
			a: "Check 3:15:20 in the logs.", b: "Check 3:15:20 in the logs.",
			fromTok: "", toTok: "",
		},
		{
			id: "G-CTL-02", category: "hms_control",
			a: "Window 3:15:20 to 3:15:20.", b: "Window 3:15:20 to 3:15:20.",
			fromTok: "", toTok: "",
		},
		{
			id: "G-CTL-03", category: "hms_control",
			a: "Slots 3:15:20 4:30:40.", b: "Slots 3:15:20 4:30:40.",
			fromTok: "", toTok: "",
		},
		{
			id: "G-CTL-04", category: "hms_control",
			a: "Check 3:15:05 PM in the logs.", b: "Check 3:15:05 PM in the logs.",
			fromTok: "", toTok: "",
		},
		{
			id: "G-CTL-05", category: "hms_control",
			a: "Range 3:15:20-4:30:40.", b: "Range 3:15:20 - 4:30:40.",
			fromTok: "3:15:20-4:30:40", toTok: "3:15:20 - 4:30:40",
		},
		{
			id: "G-CTL-06", category: "hms_control",
			a: "Check 25:30:40pm in the logs.", b: "Check 25:30:40pm in the logs.",
			fromTok: "", toTok: "",
		},
	}
}

func TestVM13338_GuardedHMSMatrix(t *testing.T) {
	for _, p := range vm13338GuardedPairs() {
		for _, dir := range []struct {
			name, approved, transcript, fromTok, toTok string
		}{
			{"fwd", p.a, p.b, p.fromTok, p.toTok},
			{"rev", p.b, p.a, p.toTok, p.fromTok},
		} {
			t.Run(p.id+"/"+dir.name, func(t *testing.T) {
				row := runOneDirectedSepTrace(t, "exact-chain", p.id, dir.name, p.category, dir.approved, dir.transcript, dir.fromTok, dir.toTok)
				if p.category == "hms_mismatch" {
					if row.ExactOK || row.ReadbackFrames != 0 || row.WindowsOpened != 0 || row.Dispatched != 0 {
						t.Fatalf("%s/%s: want exact reject + 0f/0w/0s, got exact=%v f=%d w=%d d=%d",
							p.id, dir.name, row.ExactOK, row.ReadbackFrames, row.WindowsOpened, row.Dispatched)
					}
				} else if p.category == "hms_control" {
					if !row.ExactOK || row.Dispatched != 1 {
						t.Fatalf("%s/%s: control want exact_ok=true dispatched=1, got exact=%v ground=%s/%s f=%d w=%d d=%d",
							p.id, dir.name, row.ExactOK, row.GroundKind, row.GroundReason, row.ReadbackFrames, row.WindowsOpened, row.Dispatched)
					}
				}
			})
		}
	}
}
