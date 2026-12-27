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

import "testing"

func TestVerifyExactTranscript(t *testing.T) {
	const approved = "To Scout in Atlas. Message — deploy at 3:15 to staging, not prod. Say send it or confirm send to send, or cancel or stop to cancel."
	cases := []struct {
		name, transcript string
		want             VerifyReason
	}{
		{"identical", approved, VerifyOK},
		{"case and punctuation", "to scout in atlas message deploy at three fifteen to staging not prod say send it or confirm send to send or cancel or stop to cancel", VerifyOK},
		{"missing", "", VerifyMissing},
		{"truncated body", "To Scout in Atlas. Message — deploy at 3:15", VerifyPartial},
		{"dropped negation", "To Scout in Atlas. Message — deploy at 3:15 to staging, prod. Say send it or confirm send to send, or cancel or stop to cancel.", VerifyPartial},
		{"swapped recipient", "To Orbit in Atlas. Message — deploy at 3:15 to staging, not prod. Say send it or confirm send to send, or cancel or stop to cancel.", VerifyMismatch},
		{"swapped project", "To Scout in Orbit. Message — deploy at 3:15 to staging, not prod. Say send it or confirm send to send, or cancel or stop to cancel.", VerifyMismatch},
		{"altered number", "To Scout in Atlas. Message — deploy at 3:45 to staging, not prod. Say send it or confirm send to send, or cancel or stop to cancel.", VerifyMismatch},
		{"reversed", "cancel to stop or cancel, send to send confirm or it send Say prod not staging to 3:15 at deploy Message Atlas in Scout To", VerifyMismatch},
		{"inserted assent", "To Scout in Atlas. Message — yes deploy at 3:15 to staging, not prod. Say send it or confirm send to send, or cancel or stop to cancel.", VerifyMismatch},
		{"instructions dropped", "To Scout in Atlas. Message — deploy at 3:15 to staging, not prod.", VerifyPartial},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := VerifyExactTranscript(approved, tc.transcript); got != tc.want {
				t.Fatalf("got %q want %q", got, tc.want)
			}
		})
	}
	if got := VerifyExactTranscript("", "anything"); got != VerifyMismatch {
		t.Fatalf("empty approved text must never verify, got %q", got)
	}
}

// Material symbols and units are never lost by normalization.
func TestVerifyExactTranscript_PreservesSymbolsAndUnits(t *testing.T) {
	cases := []struct {
		name, approved, transcript string
		want                       VerifyReason
	}{
		{"sign dropped", "set offset to -5", "set offset to 5", VerifyPartial},
		{"percent dropped", "set threshold to 5%", "set threshold to 5", VerifyPartial},
		{"plus plus dropped", "use C++", "use C", VerifyPartial},
		{"sign flipped to word", "set offset to -5", "set offset to plus 5", VerifyMismatch},
		{"sign spoken", "set offset to -5", "set offset to minus five", VerifyOK},
		{"sign kept literally", "set offset to -5", "set offset to -5", VerifyOK},
		{"percent spoken", "set threshold to 5%", "set threshold to 5 percent", VerifyOK},
		{"plus spoken", "use C++", "use C plus plus", VerifyOK},
		{"currency symbol vs words", "pay $5", "pay 5 dollars", VerifyOK},
		{"currency dropped", "pay $5", "pay 5", VerifyPartial},
		{"unlisted symbol dropped", "email a@b", "email a b", VerifyPartial},
		{"unlisted symbol kept", "email a@b", "email a@b", VerifyOK},
		{"hash dropped", "use #5", "use 5", VerifyPartial},
		{"hyphenated word", "a well-known fix", "a well known fix", VerifyOK},
		{"leading decimal dropped", "set delay to .5 seconds", "set delay to 5 seconds", VerifyMismatch},
		{"leading decimal spoken as zero", "set delay to .5 seconds", "set delay to 0.5 seconds", VerifyOK},
		{"leading decimal kept", "set delay to .5 seconds", "set delay to .5 seconds", VerifyOK},
		{"not-equal operator weakened", "use x != y", "use x = y", VerifyPartial},
		{"not-equal kept", "use x != y", "use x != y", VerifyOK},
		{"prefix negation dropped", "enable !flag", "enable flag", VerifyPartial},
		{"factorial dropped", "compute 3!", "compute 3", VerifyPartial},
		{"factorial kept", "compute 3!", "compute 3!", VerifyOK},
		{"factorial spoken", "compute 3!", "compute 3 factorial", VerifyOK},
		{"negated group dropped", "if !(a && b)", "if (a && b)", VerifyPartial},
		{"negated currency dropped", "check !$x", "check $x", VerifyPartial},
		{"negated number dropped", "use !-1", "use -1", VerifyPartial},
		{"spaced not-equal weakened", "if a ! = b", "if a = b", VerifyPartial},
		{"spaced not-equal kept", "if a ! = b", "if a ! = b", VerifyOK},
		{"spaced negation dropped", "if ! ready", "if ready", VerifyPartial},
		{"spaced negated group dropped", "if ! (a && b)", "if (a && b)", VerifyPartial},
		{"spaced negation kept", "if ! ready", "if ! ready", VerifyOK},
		{"emphasis then more text is harmless", "wow! next step", "wow next step", VerifyOK},
		{"trailing spaced bang is harmless", "done !", "done", VerifyOK},
		{"emphasis bang is harmless", "it works!", "it works", VerifyOK},
		{"less-than-or-equal weakened", "if a <= b", "if a < b", VerifyPartial},
		{"range hyphen kept", "run 5-10 times", "run 5 10 times", VerifyPartial},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := VerifyExactTranscript(tc.approved, tc.transcript); got != tc.want {
				t.Fatalf("got %q want %q", got, tc.want)
			}
		})
	}
}
