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
