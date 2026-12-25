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

// TestDecide_PunctuationPairs pairs requests and genuine questions with and
// without a terminal question mark. A clear polite or imperative request is
// recognized as a draft either way; a question mark alone never creates
// delivery intent, and genuine questions never draft or send.
func TestDecide_PunctuationPairs(t *testing.T) {
	dir := testDirectory()
	decide := func(transcript, body string, ev func(string) *SealedEvidence) Verdict {
		return Decide(Input{
			Evidence:  ev(transcript),
			Call:      ProposedCall{TargetHint: "build", ProjectHint: "atlas", Body: body},
			Resolved:  resolvedBuildAtlas(MatchExact),
			Directory: dir,
			Origin:    OriginSpeech,
		})
	}

	requests := []struct{ text, body string }{
		{"Could you ask Build in Atlas to check the build", "check the build"},
		{"Can you tell Build in Atlas the test passed", "the test passed"},
		{"Would you tell Build in Atlas to run the tests", "run the tests"},
		{"Please tell Build in Atlas to run the tests", "run the tests"},
		{"Tell Build in Atlas to run the tests", "run the tests"},
		{"Ask Build in Atlas to check the build", "check the build"},
	}
	for _, r := range requests {
		for _, suffix := range []string{"", "?", " ?", "?  "} {
			v := decide(r.text+suffix, r.body, finalEvidence)
			if v.Kind != VerdictDraft {
				t.Errorf("request %q = %+v, want Draft", r.text+suffix, v)
				continue
			}
			if v.DraftBodyEnd > len(r.text+suffix) || r.text+suffix == "" {
				t.Errorf("request %q draft offsets out of range: %+v", r.text+suffix, v)
			}
		}
	}

	noSend := []string{
		"What did Build in Atlas say",
		"What did Build in Atlas say?",
		"Is the build green",
		"Is the build green?",
		"Any pending replies",
		"Any pending replies?",
		"Did you tell Build in Atlas the test passed",
		"Did you tell Build in Atlas the test passed?",
		"Do you want to tell Build in Atlas to run the tests?",
		"Should I tell Build in Atlas to run the tests?",
		"Why did you ask Build in Atlas to check the build?",
		"Can you tell me what Build in Atlas said?",
		"Could you tell Build in Atlas what the status is?",
		"Did Build in Atlas check the build?",
		"Has Build in Atlas finished checking the build?",
		"Don't tell Build in Atlas to run the tests?",
		"?",
		"Tell Build in Atlas to run the tests??",
		"Tell Build in Atlas to run the tests? Tell Build in Atlas to stop?",
	}
	for _, q := range noSend {
		v := decide(q, "run the tests", finalEvidence)
		if v.Kind == VerdictDraft || v.Kind == VerdictSend || v.Kind == VerdictAskRecipient || v.Kind == VerdictAskBody {
			if q[len(q)-1] == '?' || v.Kind == VerdictDraft || v.Kind == VerdictSend {
				// Questions never prompt or deliver; non-question rows are
				// covered by the existing grammar tests.
				t.Errorf("question %q = %+v, must stay quiet/notice", q, v)
			}
		}
	}

	// A question mark never rescues missing, late, or non-final evidence.
	for _, ev := range []*SealedEvidence{
		nil,
		{Text: "Tell Build in Atlas to run the tests?", Final: false},
		{Text: "Tell Build in Atlas to run the tests?", PartialOnly: true},
		{Text: "Tell Build in Atlas to run the tests?", Final: true, Canceled: true},
		{Text: "Tell Build in Atlas to run the tests?", Final: true, Conflicting: true},
	} {
		v := Decide(Input{
			Evidence:  ev,
			Call:      ProposedCall{TargetHint: "build", Body: "run the tests"},
			Resolved:  resolvedBuildAtlas(MatchExact),
			Directory: dir,
			Origin:    OriginSpeech,
		})
		if v.Kind == VerdictDraft || v.Kind == VerdictSend {
			t.Errorf("non-final evidence %+v = %+v, must never Draft or Send", ev, v)
		}
	}

	// Wrong recipient and mismatched body stay blocked despite the request frame.
	for _, tc := range []struct{ text, body string }{
		{"Tell Deploy in Atlas to run the tests?", "run the tests"},
		{"Tell Build in Atlas to run the tests?", "to wipe the database"},
	} {
		if v := decide(tc.text, tc.body, finalEvidence); v.Kind == VerdictDraft || v.Kind == VerdictSend {
			t.Errorf("%q body %q = %+v, must never Draft or Send", tc.text, tc.body, v)
		}
	}
}
