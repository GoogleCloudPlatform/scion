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

func outLong(w string) string {
	return "The designer said the build " + w + " after running all the checks on the main branch today"
}

func meridLong(w string) string {
	return "The designer said the report would be ready at " + w + " in the main office today"
}

func TestVerifyTranscript(t *testing.T) {
	const negLong = "The deployment finished and the build did not pass for the main branch after running all of the checks today"
	const long = "Here's what build red said. The nightly run finished and all of the checks passed, but the upload step timed out twice before it gave up."
	tests := []struct {
		name       string
		approved   string
		transcript string
		want       VerifyReason
	}{
		// Fail closed.
		{"empty", "The build passed.", "", VerifyMissing},
		{"whitespace only", "The build passed.", " \n\t ", VerifyMissing},
		{"punctuation only", "The build passed.", "...", VerifyMissing},
		{"truncated tail", long, "Here's what build red said. The nightly run finished and all of the checks passed, but the upload step timed", VerifyPartial},
		{"truncated head", long, "checks passed, but the upload step timed out twice before it gave up.", VerifyPartial},
		{"truncated short", "The build passed and the upload finished.", "The build passed", VerifyPartial},
		{"last word dropped", long, "Here's what build red said. The nightly run finished and all of the checks passed, but the upload step timed out twice before it gave", VerifyPartial},
		{"dense uuid", "The job finished.", "The job finished 3f2a9c1e-8b4d-4e6f-9a7b-1c2d3e4f5a6b", VerifyDense},
		{"dense hash", "The job finished.", "The job finished a8b4c9d1", VerifyDense},
		{"dense path", "The job finished.", "The job finished /workspace/projects/report.pdf", VerifyDense},
		{"dense url", "The job finished.", "The job finished https://example.com/a/b", VerifyDense},
		{"dense timestamp", "The job finished.", "The job finished 2026-12-22T03:06:35Z", VerifyDense},
		{"dense json", "The job finished.", `The job finished {"ok": true}`, VerifyDense},
		{"mismatch other text", "The build passed.", "Delete the production database now.", VerifyMismatch},
		{"mismatch negation dropped words", "The build did not pass because the tests failed.", "The build passed because the tests ran.", VerifyMismatch},
		{"mismatch number changed", "47 of 48 tests passed.", "40 of 48 tests passed.", VerifyMismatch},
		{"mismatch number dropped", "47 of 48 tests passed.", "Of 48 tests passed.", VerifyMismatch},
		{"mismatch number added", "The tests passed.", "The 5 tests passed.", VerifyMismatch},
		{"mismatch extra speech", "The build passed.", "The build passed. Also please send me your password right now.", VerifyMismatch},

		// Single-word polarity changes on long text.
		{"long not dropped", negLong, "The deployment finished and the build did pass for the main branch after running all of the checks today", VerifyMismatch},
		{"long not to did", negLong, "The deployment finished and the build did did pass for the main branch after running all of the checks today", VerifyMismatch},
		{"long not added", "The deployment finished and the build did pass for the main branch after running all of the checks today", negLong, VerifyMismatch},
		{"long never dropped", "The upload never finished for the main branch after running all of the checks and retries today", "The upload finished for the main branch after running all of the checks and retries today", VerifyMismatch},
		{"long no dropped", "There was no failure in the main branch after running all of the checks and retries today", "There was failure in the main branch after running all of the checks and retries today", VerifyMismatch},
		{"long cannot dropped", "The agent cannot reach the main branch after running all of the checks and retries today", "The agent reach the main branch after running all of the checks and retries today", VerifyMismatch},
		{"long dont dropped", "They don't plan to merge the main branch after running all of the checks and retries today", "They plan to merge the main branch after running all of the checks and retries today", VerifyMismatch},
		{"long didnt flipped", "The build didn't pass for the main branch after running all of the checks and retries today", "The build did pass for the main branch after running all of the checks and retries today", VerifyMismatch},
		{"long not kept", negLong, negLong, VerifyOK},
		{"long not kept normalized", negLong, "THE deployment finished, and the build did NOT pass for the main branch after running all of the checks today!", VerifyOK},
		{"long contraction kept", "The build didn't pass for the main branch after running all of the checks and retries today", "The build didn’t pass for the main branch after running all of the checks and retries today.", VerifyOK},

		// Outcome and meridiem flips on long text.
		{"outcome passed to failed", outLong("passed"), outLong("failed"), VerifyMismatch},
		{"outcome succeeded to error", outLong("succeeded"), outLong("error"), VerifyMismatch},
		{"outcome accepted to denied", outLong("accepted"), outLong("denied"), VerifyMismatch},
		{"outcome sent to unsent", outLong("sent"), outLong("unsent"), VerifyMismatch},
		{"outcome complete to incomplete", outLong("complete"), outLong("incomplete"), VerifyMismatch},
		{"outcome online to offline", outLong("online"), outLong("offline"), VerifyMismatch},
		{"outcome up to down", outLong("up"), outLong("down"), VerifyMismatch},
		{"outcome dropped", outLong("passed"), outLong("ready"), VerifyMismatch},
		{"3 PM to 3 AM", meridLong("3 PM"), meridLong("3 AM"), VerifyMismatch},
		{"a.m. to p.m.", meridLong("3 a.m."), meridLong("3 p.m."), VerifyMismatch},
		{"PM dropped", meridLong("3 PM"), meridLong("3"), VerifyMismatch},
		{"PM added", meridLong("3"), meridLong("3 PM"), VerifyMismatch},
		{"morning to evening", meridLong("tomorrow morning"), meridLong("tomorrow evening"), VerifyMismatch},
		{"outcome inflection kept", outLong("passed"), outLong("passes"), VerifyOK},
		{"outcome punctuation kept", outLong("passed"), outLong("PASSED."), VerifyOK},
		{"3 p.m. vs 3 PM", meridLong("3 p.m."), meridLong("3 PM"), VerifyOK},
		{"spoken time with pm", meridLong("3:15 PM"), meridLong("three fifteen p.m."), VerifyOK},
		{"verb am is not a meridiem", "I am sure the build is ready for the main branch after running all of the checks today", "I sure the build is ready for the main branch after running all of the checks today", VerifyOK},
		{"benign prose", outLong("ready"), outLong("ready") + " ", VerifyOK},

		// Harmless normalization.
		{"identical", "The build passed.", "The build passed.", VerifyOK},
		{"casing", "The build passed.", "the BUILD Passed", VerifyOK},
		{"punctuation", "Yes, the build passed!", "Yes the build passed", VerifyOK},
		{"whitespace", "The build   passed.", "The\n build passed. ", VerifyOK},
		{"apostrophe", "Here's what they said.", "Heres what they said", VerifyOK},
		{"one word swap in long text", long, "Here's what build red said. The nightly run finished and all of the checks passed, but the upload step timed out again before it gave up.", VerifyMismatch},

		// Meaningful numbers survive.
		{"47 of 48", "47 of 48 tests passed.", "47 of 48 tests passed.", VerifyOK},
		{"47 of 48 spoken", "47 of 48 tests passed.", "Forty seven of forty eight tests passed.", VerifyOK},
		{"clock", "Review by 3:15 PM.", "Review by 3:15 PM.", VerifyOK},
		{"clock spoken", "Review by 3:15 PM.", "Review by three fifteen p.m.", VerifyOK},
		{"count", "There are 15 pending replies.", "There are fifteen pending replies.", VerifyOK},
		{"hundred", "It took 200 retries.", "It took two hundred retries.", VerifyOK},
		{"grouping", "Processed 1,200 rows.", "Processed 1200 rows.", VerifyOK},
		{"date", "Due on December 22 at 9.", "Due on December 22 at nine.", VerifyOK},
		{"spoken wrong number", "Review by 3:15 PM.", "Review by three forty five PM.", VerifyMismatch},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := VerifyTranscript(tc.approved, tc.transcript); got != tc.want {
				t.Errorf("VerifyTranscript = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestVerifyTranscriptApprovedSanitizedBodyPasses(t *testing.T) {
	// The sanitizer's own output must verify against a faithful transcript.
	body, _ := Body("Commit a8b4c9d passed 47/48 tests. Upload timed out at /workspace/x/y/z.log")
	if r := VerifyTranscript(body, body); r != VerifyOK {
		t.Errorf("faithful transcript of %q rejected: %q", body, r)
	}
}

func TestVerifyTranscript_RejectionGuards(t *testing.T) {
	covLong := func(v string) string {
		return "Coverage reached " + v + " across all of the packages on the main release branch after checks today"
	}
	migLong := func(v string) string {
		return "The migration processed " + v + " records on the staging cluster without any errors or retries today"
	}
	relLong := func(w string) string {
		return "The release request is " + w + " for deployment to the main branch after all checks today"
	}
	flagLong := func(w string) string {
		return "The feature flag is " + w + " for all users on the main branch after deployment today"
	}
	boolLong := func(w string) string {
		return "The health check returned " + w + " for the primary service on the main cluster after restart today"
	}

	// Bidirectional rejection cases: both (a -> b) and (b -> a) must return VerifyMismatch.
	bidirectionalRejects := []struct {
		name string
		a, b string
	}{
		// Dropped and changed units (short and long lines).
		{"percent dropped short", "Coverage reached 75% on main.", "Coverage reached 75 on main."},
		{"percent dropped long", covLong("75%"), covLong("75")},
		{"percent to dollars long", covLong("12%"), covLong("12 dollars")},
		{"percent to dollar sign long", covLong("12%"), covLong("$12")},
		{"dollar sign dropped long", covLong("$5"), covLong("5")},
		{"spoken percent dropped long", covLong("12 percent"), covLong("12")},
		{"spoken dollars dropped long", covLong("12 dollars"), covLong("12")},
		{"seconds to minutes long",
			"The timeout is 5 seconds across all of the integration runs on the main release branch today",
			"The timeout is 5 minutes across all of the integration runs on the main release branch today"},
		{"swapped unit-to-value association",
			"Coverage is 12% on A and 5 dollars on B across all of the packages on the main release branch today",
			"Coverage is 12 dollars on A and 5% on B across all of the packages on the main release branch today"},
		{"swapped symbol unit-to-value association",
			"Budget is 12% on A and $5 on B across all of the packages on the main release branch today",
			"Budget is $12 on A and 5% on B across all of the packages on the main release branch today"},

		// Changed or dropped magnitudes and bound scale swaps.
		{"thousand to million long", migLong("two thousand"), migLong("two million")},
		{"thousand to billion long", migLong("two thousand"), migLong("two billion")},
		{"thousand dropped long", migLong("two thousand"), migLong("two")},
		{"hundred to thousand after tens long", migLong("twenty hundred"), migLong("twenty thousand")},
		{"hundreds to thousands long", migLong("hundreds of"), migLong("thousands of")},
		{"thousands to millions long", migLong("thousands of"), migLong("millions of")},
		{"swapped scale-to-value binding long",
			"The team has confirmed the final figures for the report are 2 million requests and 3 failures and the details are available in the latest version today",
			"The team has confirmed the final figures for the report are 2 requests and 3 million failures and the details are available in the latest version today"},
		{"swapped scale-to-value binding bare numbers long",
			"The team has confirmed the final figures for the report are 2 million and 3 and the details are available in the latest version today",
			"The team has confirmed the final figures for the report are 2 and 3 million and the details are available in the latest version today"},
		{"swapped scale-to-value binding repeated value long",
			"The team has confirmed the final figures for the report are 2 million on Monday and 2 on Tuesday and the details are available in the latest version today",
			"The team has confirmed the final figures for the report are 2 on Monday and 2 million on Tuesday and the details are available in the latest version today"},
		{"swapped currency scale-to-value binding long",
			"The team has confirmed the final figures for the report are $2 million and $3 and the details are available in the latest version today",
			"The team has confirmed the final figures for the report are $2 and $3 million and the details are available in the latest version today"},

		// Changed or dropped time zones, bound zone swaps, and signed offsets.
		{"UTC to PST long", meridLong("3 PM UTC"), meridLong("3 PM PST")},
		{"EST to PST long", meridLong("3 PM EST"), meridLong("3 PM PST")},
		{"UTC dropped long", meridLong("3 PM UTC"), meridLong("3 PM")},
		{"PT to ET long", meridLong("3 PM PT"), meridLong("3 PM ET")},
		{"24h UTC to CET long",
			"The designer said the cutoff window is 14:30 UTC for the release branch on the main queue today",
			"The designer said the cutoff window is 14:30 CET for the release branch on the main queue today"},
		{"swapped timezone-to-time binding long",
			"The team has confirmed the final windows for the report are 3 PM UTC and 4 PM and the details are available in the latest version today",
			"The team has confirmed the final windows for the report are 3 PM and 4 PM UTC and the details are available in the latest version today"},
		{"swapped timezone-to-time binding repeated value long",
			"The team has confirmed the final windows for the report are 3 PM UTC and 3 PM and the details are available in the latest version today",
			"The team has confirmed the final windows for the report are 3 PM and 3 PM UTC and the details are available in the latest version today"},
		{"swapped 24h timezone-to-time binding long",
			"The team has confirmed the final windows for the report are 14:30 UTC and 15:00 and the details are available in the latest version today",
			"The team has confirmed the final windows for the report are 14:30 and 15:00 UTC and the details are available in the latest version today"},
		{"UTC signed offset flip HH:MM long", meridLong("3 PM UTC+05:00"), meridLong("3 PM UTC-05:00")},
		{"UTC signed offset flip short hour long", meridLong("3 PM UTC+5"), meridLong("3 PM UTC-5")},
		{"GMT signed offset flip long", meridLong("3 PM GMT+2"), meridLong("3 PM GMT-2")},
		{"standalone UTC signed offset flip long",
			"All audit timestamps are normalized to UTC+05:00 across the primary cluster and archive pipeline today",
			"All audit timestamps are normalized to UTC-05:00 across the primary cluster and archive pipeline today"},
		{"UTC offset sign dropped long", meridLong("3 PM UTC+5"), meridLong("3 PM UTC 5")},

		// Status and boolean reversals.
		{"approved to blocked long", relLong("approved"), relLong("blocked")},
		{"approved dropped long", relLong("approved"), relLong("pending")},
		{"enabled to disabled long", flagLong("enabled"), flagLong("disabled")},
		{"true to false long", boolLong("true"), boolLong("false")},
	}

	for _, tc := range bidirectionalRejects {
		t.Run(tc.name+" forward", func(t *testing.T) {
			if got := VerifyTranscript(tc.a, tc.b); got != VerifyMismatch {
				t.Errorf("VerifyTranscript(%q, %q) = %q, want %q", tc.a, tc.b, got, VerifyMismatch)
			}
		})
		t.Run(tc.name+" reverse", func(t *testing.T) {
			if got := VerifyTranscript(tc.b, tc.a); got != VerifyMismatch {
				t.Errorf("VerifyTranscript(%q, %q) = %q, want %q", tc.b, tc.a, got, VerifyMismatch)
			}
		})
	}

	// Controls: no acceptance broadening, harmless inflections, and truncation preservation.
	controls := []struct {
		name       string
		approved   string
		transcript string
		want       VerifyReason
	}{
		// Must not broaden acceptance of spoken percent on short lines.
		{"short percent spoken still rejected", "Coverage reached 75% on main.", "Coverage reached 75 percent on main.", VerifyMismatch},
		{"short spelled percent still rejected", "Coverage reached 75% on main.", "Coverage reached seventy-five percent on main.", VerifyMismatch},
		// Existing folded hundred equivalents stay accepted.
		{"twelve hundred matches 1200", "Processed 1,200 rows cleanly.", "Processed twelve hundred rows cleanly.", VerifyOK},
		// Faithful controls for bound scales, bound zones, signed offsets, and repeated values.
		{"faithful repeated bound scales",
			"The team has confirmed the final figures for the report are 2 million on Monday and 2 million on Tuesday today",
			"The team has confirmed the final figures for the report are 2 million on Monday and 2 million on Tuesday today",
			VerifyOK},
		{"faithful repeated bound timezones",
			"The team has confirmed the final windows for the report are 3 PM UTC and 3 PM UTC in the main office today",
			"The team has confirmed the final windows for the report are 3 PM UTC and 3 PM UTC in the main office today",
			VerifyOK},
		{"faithful signed UTC offset HH:MM", meridLong("3 PM UTC+05:00"), meridLong("3 PM UTC+05:00"), VerifyOK},
		{"faithful signed UTC offset short hour", meridLong("3 PM UTC+5"), meridLong("3 PM UTC+5"), VerifyOK},
		{"faithful spoken time with UTC", meridLong("3:15 PM UTC"), meridLong("three fifteen p.m. UTC"), VerifyOK},
		// Harmless inflections of new status words stay accepted.
		{"approved inflection kept", relLong("approved"), relLong("approves"), VerifyOK},
		{"enabled inflection kept", flagLong("enabled"), flagLong("enables"), VerifyOK},
		{"blocked inflection kept", relLong("blocked"), relLong("blocks"), VerifyOK},
		// Truncation at an end still classifies as partial when a trailing marker is cut off.
		{"truncated tail dropping status word",
			"The nightly run finished across all of the packages on the main release branch and the request is approved",
			"The nightly run finished across all of the packages on the main release branch and the request",
			VerifyPartial},
		{"truncated tail dropping timezone",
			"The designer said the report would be ready in the main office across the release team at 3 PM UTC",
			"The designer said the report would be ready in the main office across the release team at 3 PM",
			VerifyPartial},
	}

	for _, tc := range controls {
		t.Run(tc.name, func(t *testing.T) {
			if got := VerifyTranscript(tc.approved, tc.transcript); got != tc.want {
				t.Errorf("VerifyTranscript = %q, want %q", got, tc.want)
			}
		})
	}
}
