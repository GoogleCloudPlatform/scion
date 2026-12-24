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

package ground

import "testing"

// TestDecide_PunctuationNeverAuthorizesDelivery pairs polite requests with and
// without a terminal question mark against genuine status questions with and
// without one. Delivery intent comes from the verified request grammar; a
// question mark or its absence alone never turns a no-send into a draft.
func TestDecide_PunctuationNeverAuthorizesDelivery(t *testing.T) {
	dir := testDirectory()
	decide := func(transcript string) Verdict {
		return Decide(Input{
			Evidence:  finalEvidence(transcript),
			Call:      ProposedCall{TargetHint: "build", ProjectHint: "atlas", Body: "check the build"},
			Resolved:  resolvedBuildAtlas(MatchExact),
			Directory: dir,
			Origin:    OriginSpeech,
		})
	}

	// Polite request without a question mark is a grounded draft.
	if v := decide("Could you ask Build in Atlas to check the build"); v.Kind != VerdictDraft || v.Reason != ReasonVerbatimMatch {
		t.Fatalf("polite request without ? = %+v, want Draft/verbatim_match", v)
	}
	// The same words with a question mark never become a draft or send.
	if v := decide("Could you ask Build in Atlas to check the build?"); v.Kind == VerdictDraft || v.Kind == VerdictSend {
		t.Fatalf("polite request with ? = %+v, must never Draft or Send", v)
	}

	// Genuine status questions never authorize delivery, with or without ?.
	for _, q := range []string{
		"Did Build in Atlas check the build",
		"Did Build in Atlas check the build?",
		"What is the status of the build in Atlas",
		"What is the status of the build in Atlas?",
		"Has Build in Atlas finished checking the build",
		"Has Build in Atlas finished checking the build?",
	} {
		v := decide(q)
		if v.Kind == VerdictDraft || v.Kind == VerdictSend {
			t.Fatalf("status question %q = %+v, must never Draft or Send", q, v)
		}
	}
}
