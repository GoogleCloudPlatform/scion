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
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestVerifyExactTranscript_ProseFoldCompoundProbes(t *testing.T) {
	rows := []struct {
		row    int
		a, b   string
		wantOK bool
	}{
		{1, "Pay $25", "Pay twenty-five dollars", true},
		{2, "Change by -25%", "Change by minus twenty-five percent", true},
		{3, "Send 21", "Send twenty-one", true},
		{4, "Pay $25", "Pay twenty five dollars", true},
		{5, "Use 20 5", "Use twenty-five", false},
		{6, "Pay $25", "Pay twenty, five dollars", false},
		{7, "Use a well-known fix", "Use a well known fix", true},
	}

	for _, tc := range rows {
		t.Run(fmt.Sprintf("row_%02d", tc.row), func(t *testing.T) {
			if got := VerifyExactTranscript(tc.a, tc.a); got != VerifyOK {
				t.Errorf("self-match A: VerifyExactTranscript(%q, %q) = %q, want VerifyOK", tc.a, tc.a, got)
			}
			if got := VerifyExactTranscript(tc.b, tc.b); got != VerifyOK {
				t.Errorf("self-match B: VerifyExactTranscript(%q, %q) = %q, want VerifyOK", tc.b, tc.b, got)
			}
			fwd := VerifyExactTranscript(tc.a, tc.b)
			rev := VerifyExactTranscript(tc.b, tc.a)
			t.Logf("REVIEW336_COMPOUND row=%d want_ok=%v fwd=%s rev=%s", tc.row, tc.wantOK, fwd, rev)
			if tc.wantOK {
				if fwd != VerifyOK {
					t.Errorf("row %d forward: VerifyExactTranscript(%q, %q) = %q, want VerifyOK", tc.row, tc.a, tc.b, fwd)
				}
				if rev != VerifyOK {
					t.Errorf("row %d reverse: VerifyExactTranscript(%q, %q) = %q, want VerifyOK", tc.row, tc.b, tc.a, rev)
				}
			} else {
				if fwd == VerifyOK {
					t.Errorf("row %d forward: VerifyExactTranscript(%q, %q) = %q, want reject", tc.row, tc.a, tc.b, fwd)
				}
				if rev == VerifyOK {
					t.Errorf("row %d reverse: VerifyExactTranscript(%q, %q) = %q, want reject", tc.row, tc.b, tc.a, rev)
				}
			}
		})
	}
}

func TestVerifyExactTranscript_ProseFoldReview336Probes(t *testing.T) {
	rows := []struct {
		row    int
		a, b   string
		wantOK bool
	}{
		{1, "Pay 5 dollars, 10 tickets", "Pay 5, 10 dollars tickets", false},
		{2, "Pay 5 dollars, 10 shares", "Pay 5, $10 shares", false},
		{3, "Pay $5, 10 shares", "Pay 5 dollars, 10 shares", true},
		{4, "The feedback was negative, 5 reviews", "The feedback was minus, 5 reviews", false},
		{5, "The feedback was negative. 5 reviews", "The feedback was -5 reviews", false},
		{6, "Use C, plus plus", "Use C++", false},
		{7, "Use C++", "Use C plus plus", true},
		{8, "Send 5, dollars rose", "Send 5% dollars rose", false},
		{9, "5, factorial test", "5! test", false},
		{10, "Use 5, percent complete", "Use 5% complete", false},
	}

	for _, tc := range rows {
		t.Run(fmt.Sprintf("row_%02d", tc.row), func(t *testing.T) {
			if got := VerifyExactTranscript(tc.a, tc.a); got != VerifyOK {
				t.Errorf("self-match A: VerifyExactTranscript(%q, %q) = %q, want VerifyOK", tc.a, tc.a, got)
			}
			if got := VerifyExactTranscript(tc.b, tc.b); got != VerifyOK {
				t.Errorf("self-match B: VerifyExactTranscript(%q, %q) = %q, want VerifyOK", tc.b, tc.b, got)
			}
			fwd := VerifyExactTranscript(tc.a, tc.b)
			rev := VerifyExactTranscript(tc.b, tc.a)
			t.Logf("REVIEW336 row=%d want_ok=%v fwd=%s rev=%s", tc.row, tc.wantOK, fwd, rev)
			if tc.wantOK {
				if fwd != VerifyOK {
					t.Errorf("row %d forward: VerifyExactTranscript(%q, %q) = %q, want VerifyOK", tc.row, tc.a, tc.b, fwd)
				}
				if rev != VerifyOK {
					t.Errorf("row %d reverse: VerifyExactTranscript(%q, %q) = %q, want VerifyOK", tc.row, tc.b, tc.a, rev)
				}
			} else {
				if fwd == VerifyOK {
					t.Errorf("row %d forward: VerifyExactTranscript(%q, %q) = %q, want reject", tc.row, tc.a, tc.b, fwd)
				}
				if rev == VerifyOK {
					t.Errorf("row %d reverse: VerifyExactTranscript(%q, %q) = %q, want reject", tc.row, tc.b, tc.a, rev)
				}
			}
		})
	}
}

func TestVerifyExactTranscript_ProseFoldBidirectionalRejects(t *testing.T) {
	cases := []struct {
		name string
		a, b string
	}{
		// 1. Prose negative <-> minus.
		{"prose negative vs minus", "The review feedback was negative on the staging rollout today.", "The review feedback was minus on the staging rollout today."},
		{"prose minus prep vs negative", "Send the invoice minus the discount to staging today.", "Send the invoice negative the discount to staging today."},

		// 2. Prose dash <-> sign word.
		{"prose negative vs dash", "The test returned a negative result on staging today.", "The test returned a - result on staging today."},
		{"prose spaced dash vs minus", "The fix - if approved - ships to staging today.", "The fix minus if approved minus ships to staging today."},

		// 3. Range 5-10 vs arithmetic 5 minus 10 (and binary infix variants).
		{"range 5-10 vs 5 minus 10 sentence", "Wait 5-10 minutes before retrying on staging today.", "Wait 5 minus 10 minutes before retrying on staging today."},
		{"range 5-10 vs 5 minus 10 bare", "5-10", "5 minus 10"},
		{"range 5-10 vs 5 negative 10", "Wait 5-10 minutes today.", "Wait 5 negative 10 minutes today."},
		{"range 5-10% vs 5 minus 10 percent", "Expect 5-10% variance today.", "Expect 5 minus 10 percent variance today."},
		{"range $5-$10 vs 5 dollars minus 10 dollars", "Cost is $5-$10 today.", "Cost is 5 dollars minus 10 dollars today."},
		{"percent subtraction vs minus", "Delta is 5% - 3% today.", "Delta is 5 percent minus 3 percent today."},
		{"binary 5 plus 10 vs 5 + 10", "Compute 5 plus 10 today.", "Compute 5 + 10 today."},

		// 4. Prose singular <-> plural dollar and prose $.
		{"prose dollar vs dollars", "The dollar rose against the euro on the market today.", "The dollars rose against the euro on the market today."},
		{"prose dollar vs $", "The dollar rose against the euro on the market today.", "The $ rose against the euro on the market today."},
		{"prose dollars vs $", "The dollars rose against the euro on the market today.", "The $ rose against the euro on the market today."},

		// 5. Prose + <-> plus (outside narrow C++ pin and unary signed numeric).
		{"prose noun plus vs +", "Fast rollback is a big plus for the release team today.", "Fast rollback is a big + for the release team today."},
		{"prose conjunction plus vs +", "Shipping plus handling is covered for the staging order today.", "Shipping + handling is covered for the staging order today."},
		{"prose double plus non-C", "That earned a plus plus rating today.", "That earned a + + rating today."},
		{"single C plus vs C+", "The module got a C plus grade today.", "The module got a C+ grade today."},
		{"triple C plus plus plus vs C+++", "Avoid C plus plus plus syntax.", "Avoid C+++ syntax."},
		{"mixed C plus + vs C++", "Use C plus + today.", "Use C++ today."},

		// 6. Prose ! <-> factorial and prefix/not-equal ! vs factorial.
		{"prefix !flag vs factorial flag", "Check !flag before starting the staging rollout today.", "Check factorial flag before starting the staging rollout today."},
		{"prose factorial adj vs !", "Use a factorial algorithm for the staging benchmark today.", "Use a ! algorithm for the staging benchmark today."},
		{"spaced prefix ! after number vs factorial", "Check 3 !flag today.", "Check 3 factorial flag today."},
		{"spaced != after number vs factorial =", "Check 3 != 4 today.", "Check 3 factorial = 4 today."},
		{"tight != after number vs factorial =", "Check 3!=4 today.", "Check 3 factorial = 4 today."},

		// 7. AU-08 prose percent <-> % (conservative tightening).
		{"AU08 decl percent vs %", "Check what percent of builds passed on staging today.", "Check what % of builds passed on staging today."},
		{"AU08 interrog percent vs %", "What percent of builds passed today?", "What % of builds passed today?"},
		{"AU08 prose noun percent vs %", "A high percent of retries succeeded on staging today.", "A high % of retries succeeded on staging today."},

		// 8. Non-pure-number tokens and stacked signs must not unlock folding.
		{"ordinal 2nd percent vs %", "The 2nd percent bucket failed.", "The 2nd % bucket failed."},
		{"ordinal 3rd dollar vs $", "The 3rd dollar spent counted.", "The 3rd $ spent counted."},
		{"ordinal 1st factorial vs !", "The 1st factorial test ran.", "The 1st ! test ran."},
		{"ordinal minus 1st vs -1st", "Rank minus 1st today.", "Rank -1st today."},
		{"version 1.2.3 percent vs %", "Release 1.2.3 percent passed.", "Release 1.2.3 % passed."},
		{"bare minus $ vs -$", "Avoid minus $ in labels.", "Avoid -$ in labels."},
		{"stacked minus -5 vs --5", "Check minus -5 today.", "Check --5 today."},
		{"stacked minus minus 5 vs - -5", "Check minus minus 5 today.", "Check - -5 today."},
		{"stacked negative minus 5 vs negative -5", "Check negative minus 5 today.", "Check negative -5 today."},

		// 9. Unfolded prose symbols (~, &, =, /, hyphen) stay rejected.
		{"tilde vs approximately", "Latency is ~50 ms on the staging cluster today.", "Latency is approximately 50 ms on the staging cluster today."},
		{"amp vs and", "Notify build & release teams on staging today.", "Notify build and release teams on staging today."},
		{"eq vs equals", "Set mode = strict on the staging cluster today.", "Set mode equals strict on the staging cluster today."},
		{"slash vs or", "Check pass/fail status on the staging cluster today.", "Check pass or fail status on the staging cluster today."},
		{"hyphen word vs dash", "Use a hyphen between the two words today.", "Use a - between the two words today."},

		// 10. Nearby unrelated numbers must NOT unlock prose folding.
		{"nearby number does not unlock negative vs minus", "All 5 builds had negative feedback today.", "All 5 builds had minus feedback today."},
		{"nearby number does not unlock negative vs dash", "All 5 builds had negative feedback today.", "All 5 builds had - feedback today."},
		{"nearby number does not unlock dollar vs dollars", "After 5 retries the dollar rose today.", "After 5 retries the dollars rose today."},
		{"nearby number does not unlock dollar vs $", "After 5 retries the dollar rose today.", "After 5 retries the $ rose today."},
		{"nearby number does not unlock plus vs +", "With 5 nodes rollback is a big plus today.", "With 5 nodes rollback is a big + today."},
		{"nearby number does not unlock percent vs %", "In 5 runs check what percent passed today.", "In 5 runs check what % passed today."},
		{"nearby number does not unlock factorial vs !", "In 5 runs use a factorial algorithm today.", "In 5 runs use a ! algorithm today."},
		{"C++ elsewhere does not unlock prose plus", "Use C++ and a big plus for 5 teams.", "Use C plus plus and a big + for 5 teams."},

		// 11. Repeated and moved symbols/words.
		{"repeated percent word vs % %", "Threshold 5 percent percent today.", "Threshold 5 % % today."},
		{"repeated dollar word vs $ $", "Amount 5 dollars dollars today.", "Amount 5 $ $ today."},
		{"repeated factorial word vs ! !", "Compute 3! factorial today.", "Compute 3! ! today."},
		{"moved sign prose vs numeric", "The feedback was negative and offset was -5.", "The feedback was - and offset was minus 5."},
		{"moved dollar prose vs amount", "The dollar cost $5 today.", "The $ cost 5 dollars today."},
		{"moved percent prose vs numeric", "A high percent hit 5% today.", "A high % hit 5 percent today."},
		{"moved plus prose vs signed delta", "A big plus was +5% today.", "A big + was plus 5 percent today."},
		{"duplicate currency $5 dollars vs $5", "Pay $5 dollars today.", "Pay $5 today."},

		// 12. R2 currency single-binding & non-migration (comma, adjacent, repeated, unrelated numbers).
		{"R2 currency migrate comma tickets", "Pay 5 dollars, 10 tickets", "Pay 5, 10 dollars tickets"},
		{"R2 currency migrate comma shares", "Pay 5 dollars, 10 shares", "Pay 5, $10 shares"},
		{"R2 currency migrate adjacent no comma", "Pay 5 dollars 10 shares", "Pay 5 $10 shares"},
		{"R2 currency migrate adjacent tickets no comma", "Pay 5 dollars 10 tickets", "Pay 5 10 dollars tickets"},
		{"R2 currency migrate repeated list", "Pay $5, 10, $15 today.", "Pay 5 dollars, 10 dollars, 15 today."},
		{"R2 currency prefix comma break", "Pay $, 5 shares", "Pay 5 dollars shares"},
		{"R2 currency postfix comma break", "Pay 5, dollars shares", "Pay $5 shares"},
		{"R2 currency postfix sentence break", "Pay 5. dollars shares", "Pay $5 shares"},
		{"R2 currency postfix LF break", "Pay 5\ndollars shares", "Pay $5 shares"},
		{"R2 currency postfix CRLF break", "Pay 5\r\ndollars shares", "Pay $5 shares"},
		{"R2 currency prefix LF break", "Pay $\n5 shares", "Pay 5 dollars shares"},
		{"R2 currency prefix CRLF break", "Pay $\r\n5 shares", "Pay 5 dollars shares"},

		// 13. R2 intact local spans for sign (comma, sentence break, LF, CRLF, symbol side, signed currency).
		{"R2 sign comma neg vs minus", "The feedback was negative, 5 reviews", "The feedback was minus, 5 reviews"},
		{"R2 sign comma neg vs -5", "The feedback was negative, 5 reviews", "The feedback was -5 reviews"},
		{"R2 sign comma symbol -, 5 vs minus 5", "The feedback was -, 5 reviews", "The feedback was minus 5 reviews"},
		{"R2 sign comma plus, 5 vs +5", "The delta was plus, 5 points", "The delta was +5 points"},
		{"R2 sign comma symbol +, 5 vs plus 5", "The delta was +, 5 points", "The delta was plus 5 points"},
		{"R2 sign sentence break neg vs -5", "The feedback was negative. 5 reviews", "The feedback was -5 reviews"},
		{"R2 sign sentence break neg vs minus", "The feedback was negative. 5 reviews", "The feedback was minus. 5 reviews"},
		{"R2 sign LF neg vs -5", "The feedback was negative\n5 reviews", "The feedback was -5 reviews"},
		{"R2 sign LF neg vs minus", "The feedback was negative\n5 reviews", "The feedback was minus\n5 reviews"},
		{"R2 sign CRLF neg vs -5", "The feedback was negative\r\n5 reviews", "The feedback was -5 reviews"},
		{"R2 sign CRLF plus vs +5", "The delta was plus\r\n5 points", "The delta was +5 points"},
		{"R2 sign comma before $5", "Pay minus, $5 today.", "Pay -$5 today."},
		{"R2 sign comma between $ and 5", "Pay minus $, 5 today.", "Pay -$5 today."},
		{"R2 sign LF before $5", "Pay minus\n$5 today.", "Pay -$5 today."},
		{"R2 sign CRLF before $5", "Pay minus\r\n$5 today.", "Pay -$5 today."},

		// 14. R2 intact local spans for unit (% / percent).
		{"R2 unit comma percent vs %", "Use 5, percent complete", "Use 5% complete"},
		{"R2 unit comma symbol % vs percent", "Use 5, % complete", "Use 5 percent complete"},
		{"R2 unit sentence break percent vs %", "Use 5. percent complete", "Use 5% complete"},
		{"R2 unit LF percent vs %", "Use 5\npercent complete", "Use 5% complete"},
		{"R2 unit CRLF percent vs %", "Use 5\r\npercent complete", "Use 5% complete"},
		{"R2 unit LF symbol % vs percent", "Use 5\n% complete", "Use 5 percent complete"},

		// 15. R2 intact local spans for factorial (! / factorial).
		{"R2 factorial comma", "5, factorial test", "5! test"},
		{"R2 factorial sentence break", "5. factorial test", "5! test"},
		{"R2 factorial LF", "5\nfactorial test", "5! test"},
		{"R2 factorial CRLF", "5\r\nfactorial test", "5! test"},

		// 16. R2 intact local spans for C++ aliases.
		{"R2 C++ comma after C", "Use C, plus plus", "Use C++"},
		{"R2 C++ comma between plus", "Use C plus, plus", "Use C++"},
		{"R2 C++ comma symbol side after C", "Use C, ++", "Use C plus plus"},
		{"R2 C++ comma symbol side between plus", "Use C+, +", "Use C plus plus"},
		{"R2 C++ sentence break", "Use C. plus plus", "Use C++"},
		{"R2 C++ LF after C", "Use C\nplus plus", "Use C++"},
		{"R2 C++ CRLF between plus", "Use C plus\r\nplus", "Use C++"},
		{"R2 C++ hyphenated", "Use C-plus-plus", "Use C++"},

		// 17. R3 narrow single-hyphen numeric compound boundaries, split values, and punctuation.
		{"R3 split 20 5 vs twenty-five", "Use 20 5", "Use twenty-five"},
		{"R3 split $20 5 vs twenty-five dollars", "Pay $20 5", "Pay twenty-five dollars"},
		{"R3 split repeated 30 7 40 2 vs thirty-seven forty-two", "Use 30 7, 40 2", "Use thirty-seven, forty-two"},
		{"R3 comma breaks twenty-five dollars", "Pay $25", "Pay twenty, five dollars"},
		{"R3 period breaks twenty-five dollars", "Pay $25", "Pay twenty. five dollars"},
		{"R3 LF breaks twenty-five dollars", "Pay $25", "Pay twenty\nfive dollars"},
		{"R3 CRLF breaks twenty-five dollars", "Pay $25", "Pay twenty\r\nfive dollars"},
		{"R3 comma breaks twenty-one", "Send 21", "Send twenty, one"},
		{"R3 comma breaks minus twenty-five percent", "Change by -25%", "Change by minus twenty, five percent"},
		{"R3 hyphenated minus-twenty-five percent", "Change by -25%", "Change by minus-twenty-five percent"},
		{"R3 hyphenated negative-twenty-five", "Set offset to -25", "Set offset to negative-twenty-five"},
		{"R3 hyphenated twenty-five-percent", "Change by -25%", "Change by minus twenty-five-percent"},
		{"R3 hyphenated twenty-five-dollars", "Pay $25", "Pay twenty-five-dollars"},
		{"R3 compound currency migrate shares", "Pay twenty-five dollars, 10 shares", "Pay 25, $10 shares"},
		{"R3 compound currency migrate reverse", "Pay $25, 10 shares", "Pay twenty-five, $10 shares"},
		{"R3 non-grammar twenty-zero", "Send 20", "Send twenty-zero"},
		{"R3 non-grammar twenty-ten", "Send 30", "Send twenty-ten"},
		{"R3 double hyphen twenty--five", "Send 25", "Send twenty--five"},
		{"R3 spaced hyphen twenty - five", "Send 25", "Send twenty - five"},
		{"R3 en-dash twenty–five", "Send 25", "Send twenty\u2013five"},
		{"R3 em-dash twenty—five", "Send 25", "Send twenty\u2014five"},
		{"R3 apostrophe on right twenty-five's", "Send 25", "Send twenty-five's"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := VerifyExactTranscript(tc.a, tc.a); got != VerifyOK {
				t.Errorf("self-match A: VerifyExactTranscript(%q, %q) = %q, want VerifyOK", tc.a, tc.a, got)
			}
			if got := VerifyExactTranscript(tc.b, tc.b); got != VerifyOK {
				t.Errorf("self-match B: VerifyExactTranscript(%q, %q) = %q, want VerifyOK", tc.b, tc.b, got)
			}
			if got := VerifyExactTranscript(tc.a, tc.b); got == VerifyOK {
				t.Errorf("forward: VerifyExactTranscript(%q, %q) = %q, want reject", tc.a, tc.b, got)
			}
			if got := VerifyExactTranscript(tc.b, tc.a); got == VerifyOK {
				t.Errorf("reverse: VerifyExactTranscript(%q, %q) = %q, want reject", tc.b, tc.a, got)
			}
		})
	}
}

func TestVerifyExactTranscript_ProseFoldPreservedControls(t *testing.T) {
	accepts := []struct {
		name string
		a, b string
	}{
		// Narrowly preserved non-numeric pins.
		{"C++ bare", "C++", "C plus plus"},
		{"C++ sentence", "Use C++ for the staging worker today.", "Use C plus plus for the staging worker today."},
		{"C++ with version", "Build with C++ 20 today.", "Build with C plus plus 20 today."},
		{"well-known compound", "Ship the well-known fix to staging today.", "Ship the well known fix to staging today."},
		{"identical range 5-10", "Wait 5-10 minutes before retrying on staging today.", "Wait 5-10 minutes before retrying on staging today."},

		// Existing numeric controls (percentages, signed units, currency, factorial, leading decimal).
		{"5% vs 5 percent", "Set threshold to 5% on the staging cluster today.", "Set threshold to 5 percent on the staging cluster today."},
		{"5% vs five percent", "Set threshold to 5% today.", "Set threshold to five percent today."},
		{"-5% vs minus 5 percent", "Latency changed by -5% on the staging cluster today.", "Latency changed by minus 5 percent on the staging cluster today."},
		{"-5% vs negative 5 percent", "Latency changed by -5% on the staging cluster today.", "Latency changed by negative 5 percent on the staging cluster today."},
		{"+5% vs plus 5 percent", "Throughput changed by +5% on the staging cluster today.", "Throughput changed by plus 5 percent on the staging cluster today."},
		{"-5 ms vs minus five ms", "Set offset to -5 ms on the staging cluster today.", "Set offset to minus five ms on the staging cluster today."},
		{"-5 ms vs negative five ms", "Set offset to -5 ms on the staging cluster today.", "Set offset to negative five ms on the staging cluster today."},
		{"+3.2 ms vs plus 3.2 ms", "Clock skew drifted by +3.2 ms on the staging cluster today.", "Clock skew drifted by plus 3.2 ms on the staging cluster today."},
		{"$5 vs 5 dollars", "Pay $5 for the staging quota today.", "Pay 5 dollars for the staging quota today."},
		{"$1 vs one dollar", "Pay $1 for the test item.", "Pay one dollar for the test item."},
		{"$1,000 vs 1000 dollars", "Pay $1,000 today.", "Pay 1000 dollars today."},
		{"-$12 vs minus 12 dollars", "Net invoice adjustment was -$12 this cycle.", "Net invoice adjustment was minus 12 dollars this cycle."},
		{"-$12 vs minus $12", "Net invoice adjustment was -$12 this cycle.", "Net invoice adjustment was minus $12 this cycle."},
		{"-$12 vs negative 12 dollars", "Net invoice adjustment was -$12 this cycle.", "Net invoice adjustment was negative 12 dollars this cycle."},
		{"-$12 vs negative $12", "Net invoice adjustment was -$12 this cycle.", "Net invoice adjustment was negative $12 this cycle."},
		{"+$5 vs plus 5 dollars", "Credit adjustment was +$5 this cycle.", "Credit adjustment was plus 5 dollars this cycle."},
		{"+$5 vs plus $5", "Credit adjustment was +$5 this cycle.", "Credit adjustment was plus $5 this cycle."},
		{"3! vs 3 factorial", "Compute 3! on the staging worker today.", "Compute 3 factorial on the staging worker today."},
		{"3! = 6 vs 3 factorial = 6", "Check 3! = 6 today.", "Check 3 factorial = 6 today."},
		{"-.5 vs minus 0.5", "Offset is -.5.", "Offset is minus 0.5."},
		{"-.5 vs minus .5", "Offset is -.5.", "Offset is minus .5."},
		{"signed at start of string", "-5 ms", "minus five ms"},
		{"signed in parens", "Delta (-5%) today.", "Delta (minus 5 percent) today."},

		// R2 preserved controls: repeated/adjacent amounts and ordinary prose punctuation away from the fold.
		{"R2 $5, 10 shares vs 5 dollars, 10 shares", "Pay $5, 10 shares", "Pay 5 dollars, 10 shares"},
		{"R2 adjacent $5 10 shares vs 5 dollars 10 shares", "Pay $5 10 shares", "Pay 5 dollars 10 shares"},
		{"R2 repeated adjacent $5 $10", "Pay $5 $10 today.", "Pay 5 dollars 10 dollars today."},
		{"R2 repeated comma $5, $10, $15", "Pay $5, $10, $15 today.", "Pay 5 dollars, 10 dollars, 15 dollars today."},
		{"R2 repeated signed -$5, -$10", "Pay -$5, -$10 today.", "Pay minus 5 dollars, minus 10 dollars today."},
		{"R2 comma before unary signed number", "Values 5, -10 today.", "Values 5, minus 10 today."},
		{"R2 prose punctuation away from currency fold", "Pay $5, then deploy.", "Pay 5 dollars then deploy"},
		{"R2 prose punctuation away from C++ fold", "Use C++, please.", "Use C plus plus please"},
		{"R2 prose punctuation away from factorial fold", "Compute 3!, then stop.", "Compute 3 factorial then stop"},
		{"R2 prose punctuation away from signed pct fold", "Delta (-5%), done.", "Delta minus 5 percent done"},
		{"R2 prose punctuation away from signed currency fold", "Net adjustment: -$12, confirmed.", "Net adjustment minus 12 dollars confirmed"},
		{"R2 LF away from currency fold", "Pay $5,\n10 shares", "Pay 5 dollars,\n10 shares"},
		{"R2 CRLF away from currency fold", "Pay $5,\r\n10 shares", "Pay 5 dollars,\r\n10 shares"},

		// R3 preserved single-hyphen numeric compound controls (all tens, currency, signed, repeated, punctuation away from fold).
		{"R3 21 vs twenty-one", "Send 21", "Send twenty-one"},
		{"R3 32 vs thirty-two", "Send 32", "Send thirty-two"},
		{"R3 43 vs forty-three", "Send 43", "Send forty-three"},
		{"R3 54 vs fifty-four", "Send 54", "Send fifty-four"},
		{"R3 65 vs sixty-five", "Send 65", "Send sixty-five"},
		{"R3 76 vs seventy-six", "Send 76", "Send seventy-six"},
		{"R3 87 vs eighty-seven", "Send 87", "Send eighty-seven"},
		{"R3 99 vs ninety-nine", "Send 99", "Send ninety-nine"},
		{"R3 $25 vs twenty-five dollars", "Pay $25", "Pay twenty-five dollars"},
		{"R3 $25 vs twenty five dollars", "Pay $25", "Pay twenty five dollars"},
		{"R3 -$25 vs minus twenty-five dollars", "Pay -$25", "Pay minus twenty-five dollars"},
		{"R3 -$25 vs negative twenty-five dollars", "Pay -$25", "Pay negative twenty-five dollars"},
		{"R3 +$25 vs plus twenty-five dollars", "Pay +$25", "Pay plus twenty-five dollars"},
		{"R3 -25% vs minus twenty-five percent", "Change by -25%", "Change by minus twenty-five percent"},
		{"R3 -25% vs negative twenty-five percent", "Change by -25%", "Change by negative twenty-five percent"},
		{"R3 +25% vs plus twenty-five percent", "Change by +25%", "Change by plus twenty-five percent"},
		{"R3 repeated comma $25, $25", "Pay $25, $25 today.", "Pay twenty-five dollars, twenty-five dollars today."},
		{"R3 repeated adjacent $25 $35", "Pay $25 $35 today.", "Pay twenty-five dollars thirty-five dollars today."},
		{"R3 repeated signed pct -25% and +42%", "Change by -25% and +42% today.", "Change by minus twenty-five percent and plus forty-two percent today."},
		{"R3 repeated bare 21, 99", "Send 21, 99 today.", "Send twenty-one, ninety-nine today."},
		{"R3 prose punctuation away from compound currency", "Pay $25, then deploy.", "Pay twenty-five dollars then deploy"},
		{"R3 prose punctuation away from compound signed pct", "Delta (-25%), done.", "Delta minus twenty-five percent done"},
		{"R3 well-known preserved", "Use a well-known fix", "Use a well known fix"},
	}

	for _, tc := range accepts {
		t.Run(tc.name, func(t *testing.T) {
			if got := VerifyExactTranscript(tc.a, tc.a); got != VerifyOK {
				t.Errorf("self-match A: VerifyExactTranscript(%q, %q) = %q, want VerifyOK", tc.a, tc.a, got)
			}
			if got := VerifyExactTranscript(tc.b, tc.b); got != VerifyOK {
				t.Errorf("self-match B: VerifyExactTranscript(%q, %q) = %q, want VerifyOK", tc.b, tc.b, got)
			}
			if got := VerifyExactTranscript(tc.a, tc.b); got != VerifyOK {
				t.Errorf("forward: VerifyExactTranscript(%q, %q) = %q, want VerifyOK", tc.a, tc.b, got)
			}
			if got := VerifyExactTranscript(tc.b, tc.a); got != VerifyOK {
				t.Errorf("reverse: VerifyExactTranscript(%q, %q) = %q, want VerifyOK", tc.b, tc.a, got)
			}
		})
	}
}

func TestVerifyExactTranscript_ProseFoldIsolatedFromOrdinaryVerifyAndMismatch(t *testing.T) {
	// Ordinary VerifyTranscript (verify.go) calls exactTokens (harden=false) for
	// unit binding and must remain completely unchanged.
	if got := VerifyTranscript("Set threshold to 5%.", "Set threshold to 5 percent."); got != VerifyOK {
		t.Fatalf("VerifyTranscript numeric percent = %q, want VerifyOK", got)
	}
	if got := VerifyTranscript("The review feedback was negative.", "The review feedback was minus."); got != VerifyMismatch {
		t.Fatalf("VerifyTranscript prose negative vs minus = %q, want VerifyMismatch", got)
	}
	// ClassifyMismatch (mismatch.go) must remain unchanged.
	if got := ClassifyMismatch("Check #85 @main now.", "Check hash 85 at main now."); got != MismatchSymbols {
		t.Fatalf("ClassifyMismatch symbols = %q, want %q", got, MismatchSymbols)
	}
	// exactTokens (harden=false) must preserve its legacy contract for internal callers.
	legacy := exactTokens("The dollar rose")
	wantLegacy := []string{"the", "$", "rose"}
	if len(legacy) != len(wantLegacy) || legacy[1] != "$" {
		t.Fatalf("exactTokens(harden=false) changed: got %v, want %v", legacy, wantLegacy)
	}
	hardened := exactVerifyTokens("The dollar rose")
	if len(hardened) != 3 || hardened[1] != "dollar" {
		t.Fatalf("exactVerifyTokens(harden=true) = %v, want [the dollar rose]", hardened)
	}
}

func TestVerifyExactTranscript_ProseFoldLinearScaling(t *testing.T) {
	const maxDuration = 15 * time.Second
	sizes := []int{2000, 8000, 32000}
	var prevElapsed time.Duration
	for _, n := range sizes {
		t.Run(fmt.Sprintf("n_%d", n), func(t *testing.T) {
			unitA := "The feedback was negative, 5 reviews, pay $25, 10 shares, use C++, offset -25%, credit +$25, compute 3!, send 21, range 5-10. "
			unitB := "The feedback was negative, 5 reviews, pay twenty-five dollars, 10 shares, use C plus plus, offset minus twenty-five percent, credit plus twenty-five dollars, compute 3 factorial, send twenty-one, range 5-10. "
			unitBad := "The feedback was minus, 5 reviews, pay twenty, five dollars, 10 shares, use C, plus plus, offset minus-twenty-five percent, credit plus 25 dollars, compute 3, factorial, send 20 1, range 5 minus 10. "
			a := strings.Repeat(unitA, n)
			b := strings.Repeat(unitB, n)
			bad := strings.Repeat(unitBad, n)

			start := time.Now()
			gotOK := VerifyExactTranscript(a, b)
			gotBad := VerifyExactTranscript(a, bad)
			elapsed := time.Since(start)

			if gotOK != VerifyOK {
				t.Fatalf("n=%d: valid match = %q, want VerifyOK", n, gotOK)
			}
			if gotBad != VerifyMismatch {
				t.Fatalf("n=%d: prose-fold mismatch = %q, want VerifyMismatch", n, gotBad)
			}
			ratio := 0.0
			if prevElapsed > 0 {
				ratio = float64(elapsed) / float64(prevElapsed)
			}
			prevElapsed = elapsed
			t.Logf("SCALING n=%d runes_a=%d elapsed=%s ratio_vs_prev=%.2f", n, len(a), elapsed, ratio)
			if elapsed > maxDuration {
				t.Fatalf("n=%d took %s, exceeds %s ceiling", n, elapsed, maxDuration)
			}
		})
	}
}
