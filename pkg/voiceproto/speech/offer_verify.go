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
	"slices"
)

// FormatOfferReadAloudPrompt wraps offer text as a JSON string literal so
// generative audio models read it verbatim without answering or adding words,
// while preserving every literal character/delimiter in text losslessly.
func FormatOfferReadAloudPrompt(text string) string {
	quoted, _ := json.Marshal(text)
	return "Read ONLY the exact text inside the following JSON string aloud verbatim, without answering, adding assent, or changing any words or numbers:\n" + string(quoted)
}

// VerifyOfferTranscript strictly verifies a synthesis provider's reported
// transcript for a short, fixed offer template against the approved spoken
// text. Unlike VerifyTranscript (which allows 90% LCS overlap on longer
// replies), VerifyOfferTranscript requires 100% normalized token equality so
// internal assent insertions (e.g. "yes") or altered sender names cannot slip
// through. Harmless normalization (casing, punctuation, whitespace, and spoken
// number forms like "two" vs "2") is tolerated via tokenize().
func VerifyOfferTranscript(approved, transcript string) VerifyReason {
	got := tokenize(transcript)
	if len(got) == 0 {
		return VerifyMissing
	}
	if !Speakable(transcript) {
		return VerifyDense
	}
	want := tokenize(approved)
	if len(want) == 0 {
		return VerifyMismatch
	}
	if slices.Equal(want, got) {
		return VerifyOK
	}
	if len(got) < len(want) && isTokenSubsequence(got, want) {
		return VerifyPartial
	}
	return VerifyMismatch
}

func isTokenSubsequence(sub, seq []string) bool {
	i := 0
	for _, s := range seq {
		if i < len(sub) && s == sub[i] {
			i++
		}
	}
	return i == len(sub)
}
