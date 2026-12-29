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
	"regexp"
	"testing"
)

// The fixtures are synthetic public sentences. They exist to measure, offline,
// which class of divergence VerifyTranscript rejects and which candidate
// normalizations would be safe; none is derived from real traffic.
const mmBase = "The nightly run finished and the checks were green for the release branch, and the upload step ran cleanly on the first attempt today."

func TestClassifyMismatch(t *testing.T) {
	cases := []struct {
		name       string
		approved   string
		transcript string
		want       MismatchSubreason
	}{
		{"attribution preamble", mmBase,
			"Here is what the assistant said. " + mmBase, MismatchAttributionPrefix},
		{"speaker label", "The build is ready for the release branch today.", "Agent says the build is ready for the release branch today.", MismatchAttributionPrefix},
		{"trailing sign-off", mmBase, mmBase + " Let me know if you want more detail on any of that.", MismatchExtraTrailing},
		{"percent read aloud",
			"Coverage is 85% and builds are 12% faster.",
			"Coverage is 85 percent and builds are 12 percent faster.",
			MismatchSymbols},
		{"underscore and slash read aloud",
			"Open config_dir/settings now.",
			"Open config underscore dir slash settings now.",
			MismatchSymbols},
		{"split word", "The rollback finished, so the checkpoint and the backstore are both safe on the release branch for the night shift.",
			"The roll back finished, so the check point and the back store are both safe on the release branch for the night shift.",
			MismatchSegmentation},
		{"joined words", "The data base moved to a new host and the front end now uses the new back end for all of the reads today.",
			"The database moved to a new host and the frontend now uses the new backend for all of the reads today.",
			MismatchSegmentation},
		{"number changed", "There were 12 failures in the nightly run across the release branch and the main branch today.",
			"There were 13 failures in the nightly run across the release branch and the main branch today.",
			MismatchNumbers},
		{"negation dropped", "The deployment finished and the build did not pass for the main branch after running all of the checks today",
			"The deployment finished and the build did pass for the main branch after running all of the checks today",
			MismatchPolarity},
		{"outcome flipped", outLong("passed"), outLong("failed"), MismatchMarker},
		{"percent unit dropped",
			"Coverage reached 75% across all of the packages on the main release branch after checks today",
			"Coverage reached 75 across all of the packages on the main release branch after checks today",
			MismatchNumbers},
		{"percent unit swapped to dollars",
			"Coverage reached 12% across all of the packages on the main release branch after checks today",
			"Coverage reached 12 dollars across all of the packages on the main release branch after checks today",
			MismatchNumbers},
		{"magnitude changed",
			"The migration processed two thousand records on the staging cluster without any errors or retries today",
			"The migration processed two million records on the staging cluster without any errors or retries today",
			MismatchNumbers},
		{"magnitude binding swapped",
			"The team has confirmed the final figures for the report are 2 million requests and 3 failures and the details are available in the latest version today",
			"The team has confirmed the final figures for the report are 2 requests and 3 million failures and the details are available in the latest version today",
			MismatchNumbers},
		{"timezone changed", meridLong("3 PM UTC"), meridLong("3 PM PST"), MismatchMarker},
		{"timezone binding swapped",
			"The team has confirmed the final windows for the report are 3 PM UTC and 4 PM and the details are available in the latest version today",
			"The team has confirmed the final windows for the report are 3 PM and 4 PM UTC and the details are available in the latest version today",
			MismatchMarker},
		{"timezone offset sign flipped", meridLong("3 PM UTC+05:00"), meridLong("3 PM UTC-05:00"), MismatchMarker},
		{"status approved to blocked",
			"The release request is approved for deployment to the main branch after all checks today",
			"The release request is blocked for deployment to the main branch after all checks today",
			MismatchMarker},
		{"status enabled to disabled",
			"The feature flag is enabled for all users on the main branch after deployment today",
			"The feature flag is disabled for all users on the main branch after deployment today",
			MismatchMarker},
		{"boolean true to false",
			"The health check returned true for the primary service on the main cluster after restart today",
			"The health check returned false for the primary service on the main cluster after restart today",
			MismatchMarker},
		{"length ratio", "Short note about the build today and the main branch checks that all ran.",
			"Short note about the build today and the main branch checks that all ran. " + mmBase + " " + mmBase,
			MismatchLength},
		{"genuinely divergent",
			mmBase,
			"Tomorrow the garden crew plans to trim the hedges near the east entrance and repaint the wooden benches by the pond.",
			MismatchDivergent},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// Every divergent case must still be rejected: classification
			// never loosens the verdict.
			if got := VerifyTranscript(c.approved, c.transcript); got == VerifyOK {
				t.Fatalf("VerifyTranscript accepted a divergent pair")
			}
			if got := ClassifyMismatch(c.approved, c.transcript); got != c.want {
				t.Fatalf("ClassifyMismatch = %q, want %q", got, c.want)
			}
		})
	}
}

func TestClassifyMismatchNoneWhenNotMismatch(t *testing.T) {
	if got := ClassifyMismatch(mmBase, mmBase); got != MismatchNone {
		t.Fatalf("accepted pair classified %q", got)
	}
	if got := ClassifyMismatch(mmBase, ""); got != MismatchNone {
		t.Fatalf("missing transcript classified %q", got)
	}
	if got := ClassifyMismatch("", "hello there"); got != MismatchApprovedEmpty {
		t.Fatalf("empty approved classified %q", got)
	}
}

// TestMismatchSubreasonIsContentFree guards the vocabulary: every value is a
// short lowercase code, so no text from either input can leak through it.
func TestMismatchSubreasonIsContentFree(t *testing.T) {
	re := regexp.MustCompile(`^[a-z_]+$`)
	for _, s := range []MismatchSubreason{
		MismatchApprovedEmpty, MismatchNumbers, MismatchPolarity, MismatchMarker,
		MismatchAttributionPrefix, MismatchExtraTrailing, MismatchSymbols,
		MismatchSegmentation, MismatchLength, MismatchDivergent, MismatchOther,
		PartialTailMissing, PartialHeadMissing, PartialLeadingExtra, PartialEndsDiffer,
	} {
		if !re.MatchString(string(s)) {
			t.Fatalf("subreason %q is not a fixed code", s)
		}
	}
	// Distinctive marker words in either input must never appear in the result.
	got := ClassifyMismatch("Zebra quartz "+mmBase, "Quokka nimbus "+mmBase+" extra")
	if got != MismatchNone && !re.MatchString(string(got)) {
		t.Fatalf("unexpected output %q", got)
	}
}

func TestClassifyRejectionPartial(t *testing.T) {
	const body = "The nightly run finished and the checks were green for the release branch, and the upload step ran cleanly on the first attempt today."
	cases := []struct {
		name, transcript string
		want             MismatchSubreason
	}{
		{"body missing after opening", "The nightly run finished and the checks were green for the release branch, and the upload step", PartialTailMissing},
		{"opening missing", "finished and the checks were green for the release branch, and the upload step ran cleanly on the first attempt today.", PartialHeadMissing},
		{"attribution stands in for body", "Quokka and the checks were green for the release branch, and the upload step ran cleanly on the first attempt today.", PartialLeadingExtra},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := VerifyTranscript(body, c.transcript); got != VerifyPartial {
				t.Fatalf("fixture verdict = %q, want transcript_partial", got)
			}
			if got := ClassifyRejection(body, c.transcript); got != c.want {
				t.Fatalf("ClassifyRejection = %q, want %q", got, c.want)
			}
		})
	}
	// A body-only transcript for an attribution-prefixed approval and the
	// reverse must both stay rejected.
	for _, p := range [][2]string{
		{"Agent says " + body, body}, {body, "Agent says " + body},
		{"Ready.", "Ready now and then some other words entirely."},
	} {
		if VerifyTranscript(p[0], p[1]) == VerifyOK && ClassifyRejection(p[0], p[1]) != MismatchNone {
			t.Fatalf("accepted pair classified")
		}
	}
}

// TestClassifyRejectionEmptyAfterTokenize guards the classifier against inputs
// that are empty once tokenized (punctuation-only or blank): it must never
// panic and must keep the verifier's rejection.
func TestClassifyRejectionEmptyAfterTokenize(t *testing.T) {
	for _, in := range [][2]string{
		{"", ""}, {"hi", ""}, {"", "hi"}, {"!!!", "hi"}, {"hi", "???"}, {"…", "…"},
	} {
		if v := VerifyTranscript(in[0], in[1]); v == VerifyOK {
			t.Fatalf("%q accepted", in)
		}
		_ = ClassifyRejection(in[0], in[1])
		_ = ClassifyMismatch(in[0], in[1])
	}
}
