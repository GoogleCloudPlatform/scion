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

func TestVerifyTranscript_NegativeContraction17Forms(t *testing.T) {
	forms := []struct {
		name       string
		contracted string
		expanded   string
	}{
		{"didn't", "didn't", "did not"},
		{"don't", "don't", "do not"},
		{"doesn't", "doesn't", "does not"},
		{"isn't", "isn't", "is not"},
		{"aren't", "aren't", "are not"},
		{"wasn't", "wasn't", "was not"},
		{"weren't", "weren't", "were not"},
		{"hasn't", "hasn't", "has not"},
		{"haven't", "haven't", "have not"},
		{"hadn't", "hadn't", "had not"},
		{"won't", "won't", "will not"},
		{"can't", "can't", "cannot"},
		{"wouldn't", "wouldn't", "would not"},
		{"couldn't", "couldn't", "could not"},
		{"shouldn't", "shouldn't", "should not"},
		{"mustn't", "mustn't", "must not"},
		{"needn't", "needn't", "need not"},
	}

	if len(forms) != len(negativeContractionExpansions) {
		t.Fatalf("test covers %d forms, negativeContractionExpansions has %d", len(forms), len(negativeContractionExpansions))
	}

	for _, tc := range forms {
		t.Run(tc.name, func(t *testing.T) {
			a := "The staging check " + tc.contracted + " block the release branch today."
			b := "The staging check " + tc.expanded + " block the release branch today."

			if got := VerifyTranscript(a, b); got != VerifyOK {
				t.Errorf("VerifyTranscript(%q, %q) = %q, want VerifyOK", a, b, got)
			}
			if got := VerifyTranscript(b, a); got != VerifyOK {
				t.Errorf("VerifyTranscript(%q, %q) = %q, want VerifyOK", b, a, got)
			}
			// Exact transcript verifier remains strict and must reject contraction/expansion pairs.
			if got := VerifyExactTranscript(a, b); got == VerifyOK {
				t.Errorf("VerifyExactTranscript(%q, %q) = VerifyOK, want rejection", a, b)
			}
			if got := VerifyExactTranscript(b, a); got == VerifyOK {
				t.Errorf("VerifyExactTranscript(%q, %q) = VerifyOK, want rejection", b, a)
			}

			// Curly apostrophe (U+2019) variant must also be accepted bidirectionally.
			curly := "The staging check " + replaceASCIIApostrophe(tc.contracted) + " block the release branch today."
			if got := VerifyTranscript(curly, b); got != VerifyOK {
				t.Errorf("VerifyTranscript(curly %q, %q) = %q, want VerifyOK", curly, b, got)
			}
			if got := VerifyTranscript(b, curly); got != VerifyOK {
				t.Errorf("VerifyTranscript(%q, curly %q) = %q, want VerifyOK", b, curly, got)
			}
		})
	}
}

func replaceASCIIApostrophe(s string) string {
	rs := []rune(s)
	for i, r := range rs {
		if r == '\'' {
			rs[i] = '\u2019'
		}
	}
	return string(rs)
}

func TestVerifyTranscript_NegativeContractionProseAndEdgeAccepts(t *testing.T) {
	accepts := []struct {
		name string
		a, b string
	}{
		{
			name: "curly can't vs cannot",
			a:    "The update for can\u2019t was recorded on the release branch today",
			b:    "The update for cannot was recorded on the release branch today",
		},
		{
			name: "straight didn't vs did not",
			a:    "The update for didn't was recorded on the release branch today",
			b:    "The update for did not was recorded on the release branch today",
		},
		{
			name: "will not only go vs won't only go (no 'not only' ban)",
			a:    "The update for will not only go was recorded on the release branch today",
			b:    "The update for won't only go was recorded on the release branch today",
		},
		{
			name: "we won't just test vs we will not just test",
			a:    "The update for we won't just test was recorded on the release branch today",
			b:    "The update for we will not just test was recorded on the release branch today",
		},
		{
			name: "expanded-side terminal period (can't vs cannot.)",
			a:    "The update for can't was recorded on the release branch today",
			b:    "The update for cannot. was recorded on the release branch today",
		},
		{
			name: "expanded-side terminal colon (can't vs cannot:)",
			a:    "The update for can't was recorded on the release branch today",
			b:    "The update for cannot: was recorded on the release branch today",
		},
		{
			name: "horizontal tab between auxiliary and not",
			a:    "The update for didn't was recorded on the release branch today",
			b:    "The update for did\tnot was recorded on the release branch today",
		},
		{
			name: "multiple horizontal spaces between auxiliary and not",
			a:    "The update for didn't was recorded on the release branch today",
			b:    "The update for did  not was recorded on the release branch today",
		},
		{
			name: "outer prose parens and period on expanded side",
			a:    "The update for didn't was recorded on the release branch today",
			b:    "The update for (did not.) was recorded on the release branch today",
		},
		{
			name: "prose sentence-final period on both sides",
			a:    "I asked if it can merge, and it cannot.",
			b:    "I asked if it can merge, and it can't.",
		},
		{
			name: "prose clause comma",
			a:    "It did not, however, touch the production cluster.",
			b:    "It didn't, however, touch the production cluster.",
		},
		{
			name: "prose colon and space",
			a:    "Here is what it will not: drop any staging data.",
			b:    "Here is what it won't: drop any staging data.",
		},
		{
			name: "prose semicolon, question, exclamation, ellipsis",
			a:    "It should not; is not? Cannot! Do not...",
			b:    "It shouldn't; isn't? Can't! Don't...",
		},
		{
			name: "prose parens and nested quotes",
			a:    "The check (did not) pass (\"cannot.\") on main today.",
			b:    "The check (didn't) pass (\"can't.\") on main today.",
		},
		{
			name: "double-quoted prose",
			a:    `Alice said "do not merge" before checks finished.`,
			b:    `Alice said "don't merge" before checks finished.`,
		},
		{
			name: "single-quoted prose",
			a:    "Alice said 'do not' when asked to force push.",
			b:    "Alice said 'don't' when asked to force push.",
		},
		{
			name: "curly-quoted prose",
			a:    "The log says \u201ccannot reach staging\u201d right now.",
			b:    "The log says \u201ccan\u2019t reach staging\u201d right now.",
		},
		{
			name: "ALL CAPS contractions",
			a:    "THE BUILD DID NOT PASS, CANNOT MERGE, AND WILL NOT RETRY.",
			b:    "THE BUILD DIDN'T PASS, CAN'T MERGE, AND WON'T RETRY.",
		},
		{
			name: "mixed case and curly apostrophes",
			a:    "The agent cannot reach staging and need not retry.",
			b:    "The agent CaN\u2019t reach staging and NeEdN\u2019t retry.",
		},
		{
			name: "multiple distinct contractions and mixed partial expansion",
			a:    "The build didn't pass, the upload will not retry, the agent cannot merge, and the operator needn't wait.",
			b:    "The build did not pass, the upload won't retry, the agent can't merge, and the operator need not wait.",
		},
		{
			name: "prose contraction adjacent to owner/repo#N",
			a:    "ptone/scion#12722 did not pass and acme/api#42 cannot merge yet.",
			b:    "ptone/scion#12722 didn't pass and acme/api#42 can't merge yet.",
		},
		{
			name: "faithful contraction with unary minus number",
			a:    "The temperature was not -5 degrees on the sensor.",
			b:    "The temperature wasn't -5 degrees on the sensor.",
		},
		{
			name: "faithful contraction with spoken number fold",
			a:    "The operator need not wait 27 seconds for the queue.",
			b:    "The operator needn't wait twenty seven seconds for the queue.",
		},
	}

	for _, tc := range accepts {
		t.Run(tc.name, func(t *testing.T) {
			if got := VerifyTranscript(tc.a, tc.b); got != VerifyOK {
				t.Errorf("VerifyTranscript(a, b) = %q, want VerifyOK\n  a: %q\n  b: %q", got, tc.a, tc.b)
			}
			if got := VerifyTranscript(tc.b, tc.a); got != VerifyOK {
				t.Errorf("VerifyTranscript(b, a) = %q, want VerifyOK\n  b: %q\n  a: %q", got, tc.b, tc.a)
			}
			if got := VerifyExactTranscript(tc.a, tc.b); got == VerifyOK {
				t.Errorf("VerifyExactTranscript(a, b) = VerifyOK, want rejection")
			}
			if got := VerifyExactTranscript(tc.b, tc.a); got == VerifyOK {
				t.Errorf("VerifyExactTranscript(b, a) = VerifyOK, want rejection")
			}
		})
	}
}

func TestVerifyTranscript_NegativeContractionGuards(t *testing.T) {
	rejects := []struct {
		name string
		a, b string
	}{
		// Spaced "can not" hold.
		{
			name: "spaced can not vs can't",
			a:    "The update for can't was recorded on the release branch today",
			b:    "The update for can not was recorded on the release branch today",
		},
		{
			name: "spaced can not vs cannot",
			a:    "The agent can not reach the staging cluster right now.",
			b:    "The agent cannot reach the staging cluster right now.",
		},
		{
			name: "affirmative can not only ... but also vs can't only",
			a:    "The service can not only build the artifact but also publish the release notes on main today.",
			b:    "The service can't only build the artifact but also publish the release notes on main today.",
		},

		// Contraction-side identifier and corrupted-dot contexts.
		{
			name: "leading @ on contraction (@can't vs @cannot)",
			a:    "The update for @can't was recorded on the release branch today",
			b:    "The update for @cannot was recorded on the release branch today",
		},
		{
			name: "leading # on contraction (#can't vs #cannot)",
			a:    "The update for #can't was recorded on the release branch today",
			b:    "The update for #cannot was recorded on the release branch today",
		},
		{
			name: "trailing #123 on contraction (can't#123 vs cannot#123)",
			a:    "The update for can't#123 was recorded on the release branch today",
			b:    "The update for cannot#123 was recorded on the release branch today",
		},
		{
			name: "trailing @host on contraction (can't@host vs cannot@host)",
			a:    "The update for can't@host was recorded on the release branch today",
			b:    "The update for cannot@host was recorded on the release branch today",
		},
		{
			name: "colon-joined identifier (can't:job vs cannot:job)",
			a:    "The update for can\u2019t:job was recorded on the release branch today",
			b:    "The update for cannot:job was recorded on the release branch today",
		},
		{
			name: "slash-joined identifier (won't/ship vs will not/ship)",
			a:    "The update for won't/ship was recorded on the release branch today",
			b:    "The update for will not/ship was recorded on the release branch today",
		},
		{
			name: "corrupted dot can.t vs can't",
			a:    "The update for can.t was recorded on the release branch today",
			b:    "The update for can't was recorded on the release branch today",
		},
		{
			name: "corrupted dot-apostrophe can.'t vs can't",
			a:    "The update for can.'t was recorded on the release branch today",
			b:    "The update for can't was recorded on the release branch today",
		},
		{
			name: "internal dot in contraction (do.n't vs do not)",
			a:    "The update for do.n't was recorded on the release branch today",
			b:    "The update for do not was recorded on the release branch today",
		},
		{
			name: "plus-joined identifier (can't+build vs cannot+build)",
			a:    "The update for can't+build was recorded on the release branch today",
			b:    "The update for cannot+build was recorded on the release branch today",
		},
		{
			name: "dot-number identifier (can't.1 vs cannot.1)",
			a:    "The update for can't.1 was recorded on the release branch today",
			b:    "The update for cannot.1 was recorded on the release branch today",
		},
		{
			name: "equals-joined identifier (can't=1 vs cannot=1)",
			a:    "The update for can't=1 was recorded on the release branch today",
			b:    "The update for cannot=1 was recorded on the release branch today",
		},
		{
			name: "hyphenated identifier (don't-merge vs do not merge)",
			a:    "Set the don't-merge label on the staging pull request.",
			b:    "Set the do not merge label on the staging pull request.",
		},
		{
			name: "underscore identifier (don't_retry vs do not retry)",
			a:    "Set don't_retry on the staging worker before running checks.",
			b:    "Set do not retry on the staging worker before running checks.",
		},
		{
			name: "repo slash identifier (ptone/can't vs ptone/cannot)",
			a:    "Check ptone/cannot on the main branch today.",
			b:    "Check ptone/can't on the main branch today.",
		},
		{
			name: "backtick code span (`can't` vs `cannot`)",
			a:    "The update for `can't` was recorded on the release branch today",
			b:    "The update for `cannot` was recorded on the release branch today",
		},
		{
			name: "member access (foo.can't vs foo.cannot)",
			a:    "The update for foo.can't was recorded on the release branch today",
			b:    "The update for foo.cannot was recorded on the release branch today",
		},

		// Expanded-side non-standalone, punctuation, and vertical-whitespace contexts.
		{
			name: "expanded-side leading @ (can't vs @cannot)",
			a:    "The update for can't was recorded on the release branch today",
			b:    "The update for @cannot was recorded on the release branch today",
		},
		{
			name: "expanded-side trailing # (can't vs cannot#)",
			a:    "The update for can't was recorded on the release branch today",
			b:    "The update for cannot# was recorded on the release branch today",
		},
		{
			name: "expanded-side internal dot (can't vs can.not)",
			a:    "The update for can't was recorded on the release branch today",
			b:    "The update for can.not was recorded on the release branch today",
		},
		{
			name: "expanded-side hyphen (didn't vs did-not)",
			a:    "The update for didn't was recorded on the release branch today",
			b:    "The update for did-not was recorded on the release branch today",
		},
		{
			name: "expanded-side leading # on not (didn't vs did #not)",
			a:    "The update for didn't was recorded on the release branch today",
			b:    "The update for did #not was recorded on the release branch today",
		},
		{
			name: "expanded-side internal dot in not (didn't vs did n.ot)",
			a:    "The update for didn't was recorded on the release branch today",
			b:    "The update for did n.ot was recorded on the release branch today",
		},
		{
			name: "expanded-side LF vertical whitespace (didn't vs did\\nnot)",
			a:    "The update for didn't was recorded on the release branch today",
			b:    "The update for did\nnot was recorded on the release branch today",
		},
		{
			name: "expanded-side CRLF vertical whitespace (didn't vs did\\r\\nnot)",
			a:    "The update for didn't was recorded on the release branch today",
			b:    "The update for did\r\nnot was recorded on the release branch today",
		},
		{
			name: "expanded-side slash (didn't vs did/not)",
			a:    "The update for didn't was recorded on the release branch today",
			b:    "The update for did/not was recorded on the release branch today",
		},
		{
			name: "expanded-side underscore (won't vs will_not)",
			a:    "The update for won't was recorded on the release branch today",
			b:    "The update for will_not was recorded on the release branch today",
		},
		{
			name: "expanded-side intervening comma (didn't vs did, not)",
			a:    "The update for didn't was recorded on the release branch today",
			b:    "The update for did, not was recorded on the release branch today",
		},
		{
			name: "expanded-side intervening period (didn't vs did. not)",
			a:    "The update for didn't was recorded on the release branch today",
			b:    "The update for did. not was recorded on the release branch today",
		},
		{
			name: "expanded-side intervening colon (didn't vs did: not)",
			a:    "The update for didn't was recorded on the release branch today",
			b:    "The update for did: not was recorded on the release branch today",
		},
		{
			name: "expanded-side intervening paren (didn't vs did (not))",
			a:    "The update for didn't was recorded on the release branch today",
			b:    "The update for did (not) was recorded on the release branch today",
		},
		{
			name: "expanded-side intervening em-dash (didn't vs did — not)",
			a:    "The update for didn't was recorded on the release branch today",
			b:    "The update for did \u2014 not was recorded on the release branch today",
		},
		{
			name: "expanded-side leading @ on auxiliary (didn't vs @did not)",
			a:    "The update for didn't was recorded on the release branch today",
			b:    "The update for @did not was recorded on the release branch today",
		},
		{
			name: "expanded-side internal dot in auxiliary (didn't vs d.id not)",
			a:    "The update for didn't was recorded on the release branch today",
			b:    "The update for d.id not was recorded on the release branch today",
		},
		{
			name: "expanded-side trailing # on not (didn't vs did not#)",
			a:    "The update for didn't was recorded on the release branch today",
			b:    "The update for did not# was recorded on the release branch today",
		},
		{
			name: "expanded-side internal apostrophe (can't vs can'not)",
			a:    "The update for can't was recorded on the release branch today",
			b:    "The update for can'not was recorded on the release branch today",
		},

		// Polarity flips: dropped, inserted, and moved negation.
		{
			name: "dropped negation (didn't pass vs did pass)",
			a:    "The deployment finished and the build didn't pass for the main branch after running all of the checks today.",
			b:    "The deployment finished and the build did pass for the main branch after running all of the checks today.",
		},
		{
			name: "dropped negation (can't reach vs can reach)",
			a:    "The agent can't reach the staging cluster after the maintenance window closed on main today.",
			b:    "The agent can reach the staging cluster after the maintenance window closed on main today.",
		},
		{
			name: "dropped negation (won't retry vs will retry)",
			a:    "The rollout won't retry the primary service after the canary checks completed on staging today.",
			b:    "The rollout will retry the primary service after the canary checks completed on staging today.",
		},
		{
			name: "dropped negation (needn't restart vs need restart)",
			a:    "The operator needn't restart the primary service on the main branch after running all checks today.",
			b:    "The operator need restart the primary service on the main branch after running all checks today.",
		},
		{
			name: "inserted negation (is ready vs isn't ready)",
			a:    "The staging deploy is ready for production traffic after all verification gates passed cleanly today.",
			b:    "The staging deploy isn't ready for production traffic after all verification gates passed cleanly today.",
		},
		{
			name: "repeated contraction drops second negation",
			a:    "The build didn't pass and the canary didn't pass on the main branch after running all checks today.",
			b:    "The build did not pass and the canary did pass on the main branch after running all checks today.",
		},
		{
			name: "cross-clause moved negation",
			a:    "The build did not pass and the upload finished cleanly on the main branch today.",
			b:    "The build passed and the upload didn't finish cleanly on the main branch today.",
		},
		{
			name: "cross-clause modal swap",
			a:    "The build did not pass and the job will not retry on the main branch today.",
			b:    "The build won't pass and the job didn't retry on the main branch today.",
		},
		{
			name: "cross-clause deontic swap (needn't vs mustn't)",
			a:    "The operator need not restart staging and must not skip the lint gate today.",
			b:    "The operator mustn't restart staging and needn't skip the lint gate today.",
		},

		// Bare homographs and non-apostrophe words must not match contractions.
		{
			name: "bare cant vs can't",
			a:    "The reviewer flagged the cant in the release notes today.",
			b:    "The reviewer flagged the can't in the release notes today.",
		},
		{
			name: "bare wont vs won't",
			a:    "As was their usual wont, the team reviewed the staging logs today.",
			b:    "As was their usual won't, the team reviewed the staging logs today.",
		},
		{
			name: "bare dont vs don't",
			a:    "The config literal is dont on the main branch today.",
			b:    "The config literal is don't on the main branch today.",
		},
		{
			name: "bare neednt vs needn't",
			a:    "The operator neednt restart the service today.",
			b:    "The operator needn't restart the service today.",
		},
		{
			name: "homograph preservation: weren't vs we're not",
			a:    "The archived logs weren't deleted during cleanup.",
			b:    "The archived logs we're not deleted during cleanup.",
		},

		// Adjacent unary sign guard stays intact alongside contractions.
		{
			name: "dropped unary minus alongside contraction",
			a:    "The temperature was not -5 degrees on the staging sensor during the nightly check today.",
			b:    "The temperature wasn't 5 degrees on the staging sensor during the nightly check today.",
		},
	}

	for _, tc := range rejects {
		t.Run(tc.name, func(t *testing.T) {
			if got := VerifyTranscript(tc.a, tc.b); got == VerifyOK {
				t.Errorf("VerifyTranscript(a, b) = VerifyOK, want rejection\n  a: %q\n  b: %q", tc.a, tc.b)
			}
			if got := VerifyTranscript(tc.b, tc.a); got == VerifyOK {
				t.Errorf("VerifyTranscript(b, a) = VerifyOK, want rejection\n  b: %q\n  a: %q", tc.b, tc.a)
			}
		})
	}
}

func TestNegKeys_AlignmentAndFailClosed(t *testing.T) {
	samples := []string{
		"The build didn't pass, can't merge, and won't retry.",
		"The build did not pass, cannot merge, and will not retry.",
		"The operator needn't wait twenty seven seconds for ptone/scion#12722.",
		"The temperature wasn't -5 degrees and didn't reach +3.2.",
		"The update for did\nnot and can.not and @can't was logged.",
	}
	for _, s := range samples {
		tt := tokenizeWithKeys(s)
		if len(tt.negKeys) != len(tt.tokens) {
			t.Errorf("tokenizeWithKeys(%q): len(negKeys)=%d != len(tokens)=%d", s, len(tt.negKeys), len(tt.tokens))
		}
	}

	want := []string{"did", "not", "pass"}
	got := []string{"did", "not", "pass"}
	okEmpty := []string{"", "", ""}
	okNeg := []string{negKeyContracted, negKeyContracted, ""}

	if !editsAllowedWithNeg(want, got, okEmpty, okEmpty, okEmpty, okEmpty, okEmpty, okEmpty, okNeg, []string{negKeyExpanded, negKeyExpanded, ""}) {
		t.Fatal("editsAllowedWithNeg(aligned contracted vs expanded) = false, want true")
	}
	if editsAllowedWithNeg(want, got, okEmpty, okEmpty, okEmpty, okEmpty, okEmpty, okEmpty, okNeg, okEmpty) {
		t.Fatal("editsAllowedWithNeg(contracted vs unannotated) = true, want false")
	}
	if editsAllowedWithNeg(want, got, okEmpty, okEmpty, okEmpty, okEmpty, okEmpty, okEmpty, okNeg[:2], okEmpty) {
		t.Fatal("editsAllowedWithNeg(wantNegKeys shorter) = true, want false (fail-closed)")
	}
	if editsAllowedWithNeg(want, got, okEmpty, okEmpty, okEmpty, okEmpty, okEmpty, okEmpty, okNeg, okEmpty[:2]) {
		t.Fatal("editsAllowedWithNeg(gotNegKeys shorter) = true, want false (fail-closed)")
	}
	if toks, _, _, _, negs := foldTokensWithNegKeys(want, okEmpty, okEmpty, okEmpty, okNeg[:2]); toks != nil || negs != nil {
		t.Fatalf("foldTokensWithNegKeys(mismatched negKeys) = (%v, %v), want (nil, nil)", toks, negs)
	}
}
