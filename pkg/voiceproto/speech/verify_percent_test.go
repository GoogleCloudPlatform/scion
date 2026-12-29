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
	"strings"
	"testing"
)

func assertTokenKeysAligned(t *testing.T, label, s string) {
	t.Helper()
	wt := tokenizeWithKeys(s)
	if len(wt.tokens) != len(wt.spanKeys) ||
		len(wt.tokens) != len(wt.homographKeys) ||
		len(wt.tokens) != len(wt.signKeys) ||
		len(wt.tokens) != len(wt.negKeys) ||
		len(numericSignsOf(s)) != len(numbersOf(wt.tokens)) {
		t.Errorf("%s: token/key length mismatch on %q: tokens=%d span=%d hom=%d sign=%d neg=%d numSigns=%d nums=%d",
			label, s, len(wt.tokens), len(wt.spanKeys), len(wt.homographKeys), len(wt.signKeys), len(wt.negKeys),
			len(numericSignsOf(s)), len(numbersOf(wt.tokens)))
	}
}

func TestVerifyTranscript_PercentFaithfulAccepts(t *testing.T) {
	cases := []struct {
		name string
		a, b string
	}{
		{"digit percent", "75%", "75 percent"},
		{"spelled single digit", "5%", "five percent"},
		{"spelled compound space", "75%", "seventy five percent"},
		{"spelled compound hyphen", "75%", "seventy-five percent"},
		{"spelled hundred", "100%", "one hundred percent"},
		{"grouped thousands vs plain", "1000%", "1,000 percent"},
		{"grouped millions decimal", "1000000.5%", "1,000,000.5 percent"},
		{"grouped decimal both sides", "1,200.50%", "1200.50 percent"},
		{"signed ascii minus spelled", "-5%", "-five percent"},
		{"unsigned parens", "(5%)", "(five percent)"},
		{"unicode minus pair preserving sign order", "\u22125% and 5%", "\u2212five percent and five percent"},
		{"trailing period", "75%", "75 percent."},
		{"trailing exclamation", "5%", "five percent!"},
		{"trailing colon", "5%", "5 percent:"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			x := "The update for " + tc.a + " was recorded on the release branch today"
			y := "The update for " + tc.b + " was recorded on the release branch today"
			assertTokenKeysAligned(t, tc.name+"/x", x)
			assertTokenKeysAligned(t, tc.name+"/y", y)

			if got := VerifyTranscript(x, y); got != VerifyOK {
				t.Errorf("VerifyTranscript(%q, %q) = %q, want VerifyOK", x, y, got)
			}
			if got := VerifyTranscript(y, x); got != VerifyOK {
				t.Errorf("VerifyTranscript(%q, %q) = %q, want VerifyOK", y, x, got)
			}
		})
	}
}

func TestVerifyTranscript_PercentMixedWithNegativeContractions(t *testing.T) {
	// Representative mixed contraction + percentage positives.
	positives := []struct {
		name string
		a, b string
	}{
		{"can't + 75% vs cannot + 75 percent", "The team can't approve 75% of the changes today.", "The team cannot approve 75 percent of the changes today."},
		{"didn't + 5% vs did not + five percent", "The job didn't finish 5% of the suite on main.", "The job did not finish five percent of the suite on main."},
		{"won't + 1,000% vs will not + 1,000 percent", "The budget won't absorb 1,000% growth this quarter.", "The budget will not absorb 1,000 percent growth this quarter."},
		{"curly won't + -5% vs will not + -five percent", "The team won\u2019t approve -5% of the changes in this release today", "The team will not approve -five percent of the changes in this release today"},
		{"needn't + 75% vs need not + seventy five percent", "The team needn't approve 75% of the changes in this release today", "The team need not approve seventy five percent of the changes in this release today"},
	}

	for _, tc := range positives {
		t.Run(tc.name, func(t *testing.T) {
			assertTokenKeysAligned(t, tc.name+"/a", tc.a)
			assertTokenKeysAligned(t, tc.name+"/b", tc.b)

			if got := VerifyTranscript(tc.a, tc.b); got != VerifyOK {
				t.Errorf("VerifyTranscript(%q, %q) = %q, want VerifyOK", tc.a, tc.b, got)
			}
			if got := VerifyTranscript(tc.b, tc.a); got != VerifyOK {
				t.Errorf("VerifyTranscript(%q, %q) = %q, want VerifyOK", tc.b, tc.a, got)
			}
			if got := VerifyExactTranscript(tc.a, tc.b); got == VerifyOK {
				t.Errorf("VerifyExactTranscript(%q, %q) = VerifyOK, want rejection", tc.a, tc.b)
			}
			if got := VerifyExactTranscript(tc.b, tc.a); got == VerifyOK {
				t.Errorf("VerifyExactTranscript(%q, %q) = VerifyOK, want rejection", tc.b, tc.a)
			}
		})
	}

	// Full 32-pair (64 directed checks) bidirectional mixed.go regression matrix.
	negPairs := [][2]string{
		{"didn't", "did not"},
		{"can't", "cannot"},
		{"won\u2019t", "will not"},
		{"needn't", "need not"},
	}
	pctPairs := []struct {
		w, g string
		ok   bool
	}{
		{"75%", "seventy five percent", true},
		{"-5%", "-five percent", true},
		{"75%", "7,5 percent", false},
		{"-5%", "five percent", false},
		{"5%", "- (five percent)", false},
		{"5%", "five per.cent", false},
		{"5%", "5 percent:#", false},
		{"0,125%", "0125 percent", false},
	}

	for _, n := range negPairs {
		for _, v := range pctPairs {
			x := "The team " + n[0] + " approve " + v.w + " of the changes in this release today"
			y := "The team " + n[1] + " approve " + v.g + " of the changes in this release today"
			assertTokenKeysAligned(t, "mixed/x", x)
			assertTokenKeysAligned(t, "mixed/y", y)

			if (VerifyTranscript(x, y) == VerifyOK) != v.ok || (VerifyTranscript(y, x) == VerifyOK) != v.ok {
				t.Errorf("mixed regression %q <> %q: got (%q, %q), want ok=%t",
					x, y, VerifyTranscript(x, y), VerifyTranscript(y, x), v.ok)
			}
		}
	}
}

func TestVerifyTranscript_PercentMalformedGroupingAndSignNegatives(t *testing.T) {
	rejects := []struct {
		name string
		a, b string
	}{
		// Malformed grouping / decimal comma / internal punctuation.
		{"decimal comma 7,5", "75%", "7,5 percent"},
		{"leading zero comma 0,125", "0,125%", "0125 percent"},
		{"leading double zero comma 00,125", "00,125%", "00125 percent"},
		{"leading triple digit zero comma 001,125", "001,125%", "001125 percent"},
		{"two-digit group 7,50", "7,50%", "750 percent"},
		{"two-digit group 1,00", "1,00%", "100 percent"},
		{"decimal dot 7.5 vs 75", "75%", "7.5 percent"},
		{"apostrophe digit split", "75%", "7'5 percent"},
		{"colon digit split", "75%", "7:5 percent"},
		{"slash digit split", "75%", "7/5 percent"},
		{"underscore digit split", "75%", "7_5 percent"},

		// Altered signs and swapped sign positions.
		{"dropped minus sign", "-5%", "five percent"},
		{"inserted minus sign", "5%", "-five percent"},
		{"unicode minus spaced", "5%", "\u2212 five percent"},
		{"swapped sign across pair", "\u22125% and 5%", "five percent and \u2212five percent"},
		{"swapped percent onto other value", "5% and 5", "5 and 5 percent"},
		{"flipped sign on second value", "5% and 5", "5 percent and -5"},

		// Signed opening wrappers (including extra5 indices 119, 126, 133).
		{"extra5-115 ascii minus double parens", "5%", "- (( 5 percent ))"},
		{"extra5-116 ascii minus nested spaced spelled", "5%", "- ( ( five percent ) )"},
		{"extra5-117 ascii minus paren digit", "5%", "- (5 percent)"},
		{"extra5-118 ascii minus nbsp bracket", "5%", "-\u00a0[ 5 percent ]"},
		{"extra5-119 ascii minus paren percent sign", "5%", "- ( 5% )"},
		{"extra5-120 ascii minus paren spelled", "5%", "- (five percent)"},
		{"extra5-121 ascii minus double paren tight", "5%", "- ((5 percent))"},
		{"extra5-122 unicode minus double parens", "5%", "\u2212 (( 5 percent ))"},
		{"extra5-123 unicode minus nested spaced spelled", "5%", "\u2212 ( ( five percent ) )"},
		{"extra5-124 unicode minus paren digit", "5%", "\u2212 (5 percent)"},
		{"extra5-125 unicode minus nbsp bracket", "5%", "\u2212\u00a0[ 5 percent ]"},
		{"extra5-126 unicode minus paren percent sign", "5%", "\u2212 ( 5% )"},
		{"extra5-127 unicode minus paren spelled", "5%", "\u2212 (five percent)"},
		{"extra5-128 unicode minus double paren tight", "5%", "\u2212 ((5 percent))"},
		{"extra5-129 plus double parens", "5%", "+ (( 5 percent ))"},
		{"extra5-130 plus nested spaced spelled", "5%", "+ ( ( five percent ) )"},
		{"extra5-131 plus paren digit", "5%", "+ (5 percent)"},
		{"extra5-132 plus nbsp bracket", "5%", "+\u00a0[ 5 percent ]"},
		{"extra5-133 plus paren percent sign", "5%", "+ ( 5% )"},
		{"extra5-134 plus paren spelled", "5%", "+ (five percent)"},
		{"extra5-135 plus double paren tight", "5%", "+ ((5 percent))"},

		// Identifier attachments, split words, illegal gaps, trailing non-prose suffixes.
		{"hash prefix", "#5%", "5 percent"},
		{"hyphen prefix", "build-5%", "build 5 percent"},
		{"underscore prefix", "foo_5%", "foo 5 percent"},
		{"newline gap", "5%", "5\npercent"},
		{"line separator gap", "5%", "5\u2028percent"},
		{"hyphen gap", "5%", "5-percent"},
		{"split percent dot", "5%", "five per.cent"},
		{"split percent curly apostrophe", "5%", "5 per\u2019cent"},
		{"trailing colon hash", "5%", "5 percent:#"},
		{"trailing paren hash", "5%", "(5 percent)#"},
		{"trailing zero-width space", "5%", "5 percent\u200b"},
		{"leading dot in parens", "5%", "(.5 percent)"},
		{"split hundred", "100%", "one hun.dred percent"},
	}

	for _, tc := range rejects {
		t.Run(tc.name, func(t *testing.T) {
			x := "The update for " + tc.a + " was recorded on the release branch today"
			y := "The update for " + tc.b + " was recorded on the release branch today"
			assertTokenKeysAligned(t, tc.name+"/x", x)
			assertTokenKeysAligned(t, tc.name+"/y", y)

			if got := VerifyTranscript(x, y); got == VerifyOK {
				t.Errorf("VerifyTranscript(%q, %q) = VerifyOK, want rejection", x, y)
			}
			if got := VerifyTranscript(y, x); got == VerifyOK {
				t.Errorf("VerifyTranscript(%q, %q) = VerifyOK, want rejection", y, x)
			}
		})
	}
}

func TestVerifyTranscript_PercentExtra5All149Regressions(t *testing.T) {
	pairs := [][2]string{
		{"#5%", "5 percent"},
		{"build-5%", "build 5 percent"},
		{"build-5%", "build-five percent"},
		{"-5%", "five percent"},
		{"5%", "-five percent"},
		{"foo_5%", "foo 5 percent"},
		{"5%", "5\npercent"},
		{"5%", "5-percent"},
		{"75%", "75. percent"},
		{"5%", "5_percent"},
		{"5%", "5/percent"},
		{"5%", "5 #percent"},
		{"75%", "75% percent"},
		{"75%", "75 percent"},
		{"5%", "5.percent"},
		{"5%", "5:percent"},
		{"5%", "5 + percent"},
		{"item #5%", "item five percent"},
		{"5%", "five-percent"},
		{"5%", "5, percent"},
		{"build-five%", "build-five percent"},
		{"@can't", "@cannot"},
		{"#can't", "#cannot"},
		{"can't#123", "cannot#123"},
		{"can't@host", "cannot@host"},
		{"can\u2019t:job", "cannot:job"},
		{"won't/ship", "will not/ship"},
		{"can.t", "can't"},
		{"can.'t", "can't"},
		{"do.n't", "do not"},
		{"can\u2019t", "cannot"},
		{"didn't", "did not"},
		{"can't", "can not"},
		{"can't+build", "cannot+build"},
		{"can't.1", "cannot.1"},
		{"can't=1", "cannot=1"},
		{"will not only go", "won't only go"},
		{"can't", "@cannot"},
		{"can't", "cannot#"},
		{"can't", "can.not"},
		{"didn't", "did-not"},
		{"didn't", "did #not"},
		{"didn't", "did n.ot"},
		{"didn't", "did\nnot"},
		{"didn't", "did/not"},
		{"won't", "will_not"},
		{"we won't just test", "we will not just test"},
		{"5%", "fi.ve percent"},
		{"5%", "five per.cent"},
		{"5%", "5 per'cent"},
		{"75%", "7.5 percent"},
		{"75%", "7'5 percent"},
		{"5%", "5 percent.com"},
		{"75%", "seventy five percent"},
		{"5%", "5 percent#"},
		{"5%", "5 percent/yr"},
		{"5%", "5 per:cent"},
		{"5%", "5 per,cent"},
		{"5%", "5 percent@x"},
		{"can't", "cannot."},
		{"can't", "cannot:"},
		{"75%", "7,5 percent"},
		{"75%", "7:5 percent"},
		{"75%", "7/5 percent"},
		{"75%", "7_5 percent"},
		{"75%", "7\u20195 percent"},
		{"75%", "7\u20185 percent"},
		{"75%", "seventy fi.ve percent"},
		{"75%", "seventy-five per.cent"},
		{"75%", "seventy.five percent"},
		{"5%", "5 percent.1"},
		{"5%", "5 percent:#"},
		{"5%", "five percent"},
		{"5%", "5 percent"},
		{"75%", "75 percent."},
		{"we didn't go", "we did not go"},
		{"we didn't go", "we did NOT go"},
		{"we didn't go", "we did /not go"},
		{"we didn't go", "we did not@x go"},
		{"we didn't go", "we did not# go"},
		{"we didn't go", "we did not.1 go"},
		{"we didn't go", "we did.not go"},
		{"we didn't go", "we did NOT! go"},
		{"we didn't go", "we did n't go"},
		{"5%", "5 percent,1"},
		{"75%", "7;5 percent"},
		{"75%", "7!5 percent"},
		{"75%", "7?5 percent"},
		{"1000%", "1,000 percent"},
		{"1000000.5%", "1,000,000.5 percent"},
		{"0,125%", "0125 percent"},
		{"7,50%", "750 percent"},
		{"5% and 5", "5 and 5 percent"},
		{"5% and 5", "5 percent and -5"},
		{"75%", "seventy-five percent"},
		{"100%", "one hundred percent"},
		{"5%", "\u2212 five percent"},
		{"5%", "- (five percent)"},
		{"5%", "-(5 percent)"},
		{"5%", "+ (5 percent)"},
		{"5%", "5 percent)@host"},
		{"5%", "5 percent...#a"},
		{"5%", "5 per.cent"},
		{"5%", "5\u2028percent"},
		{"5%", "five percent!"},
		{"5%", "5 percent:"},
		{"5%", "5 percent/"},
		{"5%", "5 percent\u200b"},
		{"5%", "(.5 percent)"},
		{"5%", "5 percent+"},
		{"5%", "5 percent@"},
		{"5%", "5 percent%"},
		{"5%", "5 percent\u2030"},
		{"5%", "5 percent\u00b2"},
		{"5%", "5 percent:#"},
		{"5%", "- (( 5 percent ))"},
		{"5%", "- ( ( five percent ) )"},
		{"5%", "- (5 percent)"},
		{"5%", "-\u00a0[ 5 percent ]"},
		{"5%", "- ( 5% )"},
		{"5%", "- (five percent)"},
		{"5%", "- ((5 percent))"},
		{"5%", "\u2212 (( 5 percent ))"},
		{"5%", "\u2212 ( ( five percent ) )"},
		{"5%", "\u2212 (5 percent)"},
		{"5%", "\u2212\u00a0[ 5 percent ]"},
		{"5%", "\u2212 ( 5% )"},
		{"5%", "\u2212 (five percent)"},
		{"5%", "\u2212 ((5 percent))"},
		{"5%", "+ (( 5 percent ))"},
		{"5%", "+ ( ( five percent ) )"},
		{"5%", "+ (5 percent)"},
		{"5%", "+\u00a0[ 5 percent ]"},
		{"5%", "+ ( 5% )"},
		{"5%", "+ (five percent)"},
		{"5%", "+ ((5 percent))"},
		{"0,125%", "0125 percent"},
		{"00,125%", "00125 percent"},
		{"001,125%", "001125 percent"},
		{"1,200.50%", "1200.50 percent"},
		{"-5%", "-five percent"},
		{"(5%)", "(five percent)"},
		{"\u22125% and 5%", "five percent and \u2212five percent"},
		{"\u22125% and 5%", "\u2212five percent and five percent"},
		{"5%", "(5 percent)#"},
		{"100%", "one hun.dred percent"},
		{"5%", "5 percent:#"},
		{"5%", "5 per\u2019cent"},
		{"5%", "5 per.cent"},
	}

	wantOK := map[int]bool{
		13: true, 30: true, 31: true, 36: true, 46: true,
		53: true, 59: true, 60: true, 72: true, 73: true,
		74: true, 75: true, 76: true, 82: true, 88: true,
		89: true, 94: true, 95: true, 104: true, 105: true,
		139: true, 140: true, 141: true, 143: true,
	}

	for i, p := range pairs {
		x := "The update for " + p[0] + " was recorded on the release branch today"
		y := "The update for " + p[1] + " was recorded on the release branch today"
		gotXY := VerifyTranscript(x, y) == VerifyOK
		gotYX := VerifyTranscript(y, x) == VerifyOK
		want := wantOK[i]
		if gotXY != want || gotYX != want {
			t.Errorf("extra5[%03d] %q <> %q: got (%t, %t), want (%t, %t)", i, p[0], p[1], gotXY, gotYX, want, want)
		}
	}
}

func TestVerifyTranscript_Percent_NestedDelimiterWrappersAndLongPrefix(t *testing.T) {
	// Attached non-delimiter prefixes before spaced nested opening delimiters
	// must still be rejected in both directions.
	rejected := [][2]string{
		{"#( ( 5% ) )", "5 percent"},
		{"#( ( 5 percent ) )", "5%"},
		{"foo( ( 5% ) )", "foo 5 percent"},
		{"foo( ( 5 percent ) )", "foo 5%"},
		{"foo( ( 5% ) )", "5 percent"},
	}
	for _, p := range rejected {
		x := "The update for " + p[0] + " was recorded on the release branch today"
		y := "The update for " + p[1] + " was recorded on the release branch today"
		if got := VerifyTranscript(x, y); got == VerifyOK {
			t.Errorf("VerifyTranscript(%q, %q) = VerifyOK, want rejection", x, y)
		}
		if got := VerifyTranscript(y, x); got == VerifyOK {
			t.Errorf("VerifyTranscript(%q, %q) = VerifyOK, want rejection", y, x)
		}
	}

	// Space-separated prose before nested unsigned opening delimiters remains accepted.
	accepted := [][2]string{
		{"( ( 5% ) )", "( ( 5 percent ) )"},
		{"foo ( ( 5% ) )", "foo ( ( 5 percent ) )"},
	}
	for _, p := range accepted {
		x := "The update for " + p[0] + " was recorded on the release branch today"
		y := "The update for " + p[1] + " was recorded on the release branch today"
		if got := VerifyTranscript(x, y); got != VerifyOK {
			t.Errorf("VerifyTranscript(%q, %q) = %q, want VerifyOK", x, y, got)
		}
		if got := VerifyTranscript(y, x); got != VerifyOK {
			t.Errorf("VerifyTranscript(%q, %q) = %q, want VerifyOK", y, x, got)
		}
	}

	// Long consecutive opening-delimiter prefixes must run in linear time and
	// preserve exact wrapper classification.
	const n = 50000
	unsigned := []rune(strings.Repeat("(", n) + "5%")
	if hasAmbiguousWrapperBefore(unsigned, n) {
		t.Fatalf("hasAmbiguousWrapperBefore(unsigned %d parens) = true, want false", n)
	}
	prefixed := []rune("#" + strings.Repeat("(", n) + "5%")
	if !hasAmbiguousWrapperBefore(prefixed, n+1) {
		t.Fatalf("hasAmbiguousWrapperBefore(prefixed %d parens) = false, want true", n)
	}
	signed := []rune("- " + strings.Repeat("(", n) + "5%")
	if !hasAmbiguousWrapperBefore(signed, n+2) {
		t.Fatalf("hasAmbiguousWrapperBefore(signed %d parens) = false, want true", n)
	}
}
