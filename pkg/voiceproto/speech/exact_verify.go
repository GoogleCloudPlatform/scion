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

import "slices"

// VerifyExactTranscript requires the provider-reported transcript of
// synthesized audio to equal the approved text token for token (case,
// punctuation, whitespace and spoken-number forms are normalized). Unlike
// VerifyTranscript it allows no omissions, insertions, swaps or reordering,
// and unlike VerifyOfferTranscript it does not apply the density policy: the
// approved text is already authorized, the question is only whether the
// provider said all of it. Any reason other than VerifyOK means the audio must
// be withheld.
func VerifyExactTranscript(approved, transcript string) VerifyReason {
	got := tokenize(transcript)
	if len(got) == 0 {
		return VerifyMissing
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
