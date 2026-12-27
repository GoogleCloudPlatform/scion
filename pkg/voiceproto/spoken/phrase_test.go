// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
package spoken

import "testing"

func TestMatch(t *testing.T) {
	cases := []struct {
		in   string
		want Decision
	}{
		{"send it", DecisionConfirm},
		{"Send it.", DecisionConfirm},
		{"  CONFIRM SEND!  ", DecisionConfirm},
		{"confirm   send", DecisionConfirm},
		{"Send it,", DecisionConfirm},
		{"cancel", DecisionCancel},
		{"Stop.", DecisionCancel},
		{"yes", DecisionOther},
		{"yes send it", DecisionOther},
		{"send it please", DecisionOther},
		{"send it but change the date", DecisionOther},
		{"send it?", DecisionOther},
		{"\"send it\"", DecisionOther},
		{"he said send it", DecisionOther},
		{"don't send it", DecisionCancel},
		{"do not send it", DecisionCancel},
		{"send it, cancel", DecisionCancel},
		{"no send it", DecisionCancel},
		{"send it send it", DecisionOther},
		{"sendit", DecisionOther},
		{"change passed to failed", DecisionOther},
		{"", DecisionNone},
		{"   ", DecisionNone},
		{"...", DecisionOther},
	}
	for _, tc := range cases {
		if got := Match(tc.in); got != tc.want {
			t.Errorf("Match(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

func TestMatchNeverConfirmsSubstring(t *testing.T) {
	for _, in := range []string{
		"please send it now", "I'd say send it", "send it and confirm send", "confirm send send it",
		"it send", "send", "confirm",
	} {
		if Match(in) == DecisionConfirm {
			t.Errorf("Match(%q) confirmed", in)
		}
	}
}
