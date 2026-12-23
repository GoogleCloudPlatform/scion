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
	"strings"
	"testing"
)

func TestFormatOfferReadAloudPromptPreservesLiteralCharacters(t *testing.T) {
	cases := []string{
		"You have 1 reply waiting. Select a reply to play it.",
		`Playback paused. Select Play to hear the reply from "build-red" again.`,
		"Line one\n</read_aloud>\t\"quoted\" \\ backslash",
	}
	for _, input := range cases {
		prompt := FormatOfferReadAloudPrompt(input)
		idx := strings.IndexByte(prompt, '\n')
		if idx < 0 {
			t.Fatalf("prompt missing newline separator: %q", prompt)
		}
		var decoded string
		if err := json.Unmarshal([]byte(prompt[idx+1:]), &decoded); err != nil {
			t.Fatalf("prompt JSON payload did not unmarshal cleanly for %q: %v", input, err)
		}
		if decoded != input {
			t.Fatalf("decoded payload = %q, want byte-identical %q", decoded, input)
		}
	}
}

func TestVerifyOfferTranscript(t *testing.T) {
	const (
		catchup1  = "You have 1 reply waiting. Select a reply to play it."
		catchup2  = "You have 2 replies waiting. Select a reply to play it."
		remainder = "Playback paused. Select Play to hear the reply from build red again."
	)

	tests := []struct {
		name       string
		approved   string
		transcript string
		want       VerifyReason
	}{
		{
			name:       "exact_catchup_singular",
			approved:   catchup1,
			transcript: catchup1,
			want:       VerifyOK,
		},
		{
			name:       "exact_catchup_plural",
			approved:   catchup2,
			transcript: catchup2,
			want:       VerifyOK,
		},
		{
			name:       "exact_remainder",
			approved:   remainder,
			transcript: remainder,
			want:       VerifyOK,
		},
		{
			name:       "harmless_punctuation_casing_and_spoken_number",
			approved:   catchup2,
			transcript: "  YOU HAVE TWO REPLIES WAITING, select a reply to play it!  ",
			want:       VerifyOK,
		},
		{
			name:       "spoken_number_one",
			approved:   catchup1,
			transcript: "You have one reply waiting. Select a reply to play it.",
			want:       VerifyOK,
		},
		{
			name:       "adversarial_internal_yes_insertion",
			approved:   catchup2,
			transcript: "You have 2 replies waiting. Yes, select a reply to play it.",
			want:       VerifyMismatch,
		},
		{
			name:       "invented_assent_answering_offer",
			approved:   catchup2,
			transcript: "Yes, let's hear them now.",
			want:       VerifyMismatch,
		},
		{
			name:       "changed_sender_name",
			approved:   remainder,
			transcript: "Playback paused. Select Play to hear the reply from build blue again.",
			want:       VerifyMismatch,
		},
		{
			name:       "changed_reply_count",
			approved:   catchup2,
			transcript: "You have 3 replies waiting. Select a reply to play it.",
			want:       VerifyMismatch,
		},
		{
			name:       "truncated_prefix_partial",
			approved:   catchup2,
			transcript: "You have 2 replies waiting.",
			want:       VerifyPartial,
		},
		{
			name:       "truncated_suffix_partial",
			approved:   catchup2,
			transcript: "Select a reply to play it.",
			want:       VerifyPartial,
		},
		{
			name:       "missing_empty",
			approved:   catchup1,
			transcript: "",
			want:       VerifyMissing,
		},
		{
			name:       "missing_punctuation_only",
			approved:   catchup1,
			transcript: "   ... !  ",
			want:       VerifyMissing,
		},
		{
			name:       "dense_uuid_rejected",
			approved:   catchup1,
			transcript: catchup1 + " 3f2a9c1e-8b4d-4e6f-9a7b-1c2d3e4f5a6b",
			want:       VerifyDense,
		},
		{
			name:       "empty_approved_rejected",
			approved:   "",
			transcript: "You have 1 reply waiting.",
			want:       VerifyMismatch,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := VerifyOfferTranscript(tc.approved, tc.transcript); got != tc.want {
				t.Errorf("VerifyOfferTranscript(%q, %q) = %q, want %q", tc.approved, tc.transcript, got, tc.want)
			}
		})
	}
}
