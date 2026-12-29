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

// Every pair below is checked in both directions by runWholePairs: decimal
// folding must be symmetric.

// TestVerifyDecimal_SpokenSingleDigitDecimals pins that a standalone written
// decimal matches its faithful spoken form "<int> point <digit>+", where the
// fraction is spoken one digit at a time.
func TestVerifyDecimal_SpokenSingleDigitDecimals(t *testing.T) {
	runWholePairs(t, []wholePair{
		{"single fraction digit", "Latency dropped to 2.5 seconds.", "Latency dropped to two point five seconds.", true},
		{"two fraction digits", "Use 3.14 as the approximation.", "Use three point one four as the approximation.", true},
		{"zero integer part", "Error rate is 0.5 today.", "Error rate is zero point five today.", true},
		{"decimal percent", "Failure rate is 0.5% today.", "Failure rate is zero point five percent today.", true},
		{"two-digit integer percent", "Latency budget is 12.5% today.", "Latency budget is twelve point five percent today.", true},
		{"hyphenated integer part", "Latency dropped to 25.5 seconds.", "Latency dropped to twenty-five point five seconds.", true},
		{"leading fractional zero", "Latency dropped to 2.04 seconds.", "Latency dropped to two point zero four seconds.", true},
		{"utterance-final decimal", "Latency dropped to 2.5.", "Latency dropped to two point five.", true},
		{"parenthesized decimal", "Latency (2.5) was recorded.", "Latency (two point five) was recorded.", true},
		{"coexists with meridiem", "Latency hit 2.5 seconds at 3pm.", "Latency hit two point five seconds at three p m.", true},
		{"repeated values", "Processed 2.5 and 2.5 units.", "Processed two point five and two point five units.", true},
		{"repeated value changed", "Processed 2.5 and 3.5 units.", "Processed two point five and two point five units.", false},
		{"values swapped", "Ran 2.5 then 3.5 seconds.", "Ran three point five then two point five seconds.", false},
		{"multi-digit fraction word", "Use 3.14 as the approximation.", "Use three point fourteen as the approximation.", false},
		{"missing integer part", "Error rate is 0.5 today.", "Error rate is point five today.", false},
	})
}

// TestVerifyDecimal_MixedDigitWordStaysUnfolded pins that "3 point 5" (digits
// joined by a spoken "point") is never a decimal: it matches only itself,
// while the canonical "3.5" matches the fully spoken form.
func TestVerifyDecimal_MixedDigitWordStaysUnfolded(t *testing.T) {
	runWholePairs(t, []wholePair{
		{"CS-31 mixed form after whole", "two hundred, and three point five", "200, and 3 point 5", false},
		{"CS-32 canonical form after whole", "two hundred, and three point five", "200, and 3.5", true},
		{"spoken vs mixed", "Latency is three point five seconds.", "Latency is 3 point 5 seconds.", false},
		{"spoken vs canonical", "Latency is three point five seconds.", "Latency is 3.5 seconds.", true},
		{"mixed vs canonical", "Latency is 3 point 5 seconds.", "Latency is 3.5 seconds.", false},
		{"identical mixed form", "Latency is 3 point 5 seconds.", "Latency is 3 point 5 seconds.", true},
	})
}

// TestVerifyDecimal_SignsDigitsAndTrailingZeros pins that folding preserves
// the exact sign, digits and precision of the written decimal.
func TestVerifyDecimal_SignsDigitsAndTrailingZeros(t *testing.T) {
	runWholePairs(t, []wholePair{
		{"sign kept", "Delta is -2.5 degrees.", "Delta is -two point five degrees.", true},
		{"unicode minus kept", "Delta is \u22122.5 degrees.", "Delta is \u2212two point five degrees.", true},
		{"sign dropped", "Delta is -2.5 degrees.", "Delta is two point five degrees.", false},
		{"sign flipped", "Delta is -2.5 degrees.", "Delta is +two point five degrees.", false},
		{"sign inside fraction", "Latency was two point -five seconds.", "Latency was 2.5 seconds.", false},
		{"altered fraction digit", "Latency was 2.5 seconds.", "Latency was two point six seconds.", false},
		{"altered integer digit", "Latency was 2.5 seconds.", "Latency was three point five seconds.", false},
		{"digit order changed", "Use 3.14 and 3.41 again.", "Use three point one four and three point one four again.", false},
		{"inserted fractional zero", "Latency was 1.5 seconds.", "Latency was 1.05 seconds.", false},
		{"dropped fractional zero", "Latency was two point zero four seconds.", "Latency was 2.4 seconds.", false},
		{"trailing zero spoken", "Latency was 1.50 seconds.", "Latency was one point five zero seconds.", true},
		{"zero fraction spoken", "Latency was 2.0 seconds.", "Latency was two point zero seconds.", true},
		{"extra spoken trailing zero", "Latency was 1.5 seconds.", "Latency was one point five zero seconds.", false},
		{"dropped spoken trailing zero", "Latency was 2.50 seconds.", "Latency was two point five seconds.", false},
		{"written trailing zero dropped", "Latency was 2.50 seconds.", "Latency was 2.5 seconds.", false},
		{"zero fraction dropped", "Latency was 2.0 seconds.", "Latency was two seconds.", false},
	})
}

// TestVerifyDecimal_MultiDotAndNounBoundaries pins that dotted chains are not
// folded piecewise and that the English noun "point" is not a decimal point.
func TestVerifyDecimal_MultiDotAndNounBoundaries(t *testing.T) {
	runWholePairs(t, []wholePair{
		{"semver with prefix", "Deploy v1.2.3 to staging.", "Deploy v one point two point three to staging.", false},
		{"bare semver", "Deploy 1.2.3 to staging.", "Deploy one point two point three to staging.", false},
		{"chained point guard", "Deploy one point two point three to staging.", "Deploy one point 2.3 to staging.", false},
		{"ipv4 address", "Connect to 10.0.0.1 now.", "Connect to ten point zero point zero point one now.", false},
		{"noun point before comma", "Good point, five tests remain.", "Good 0.5 tests remain.", false},
		{"noun point", "Good point five tests remain.", "Good 0.5 tests remain.", false},
		{"noun phrase at this point", "At this point five checks failed.", "At this 0.5 checks failed.", false},
	})
}

// TestVerifyDecimal_IdentifierBoundaries pins that decimals attached to
// identifiers stay literal: identical text still matches, but the attached
// form never matches a spoken decimal.
func TestVerifyDecimal_IdentifierBoundaries(t *testing.T) {
	runWholePairs(t, []wholePair{
		{"identical underscore id", "Upgrade pkg_2.5 before deploying.", "Upgrade pkg_2.5 before deploying.", true},
		{"identical at-tag", "Tag @2.5 is ready on main.", "Tag @2.5 is ready on main.", true},
		{"identical rate", "Rate is 2.5/sec on main.", "Rate is 2.5/sec on main.", true},
		{"identical semver", "Deploy v1.2.3 to staging.", "Deploy v1.2.3 to staging.", true},
		{"identical ipv4", "Connect to 10.0.0.1 now.", "Connect to 10.0.0.1 now.", true},
		{"identical version", "Upgrade to v2.5 before Friday.", "Upgrade to v2.5 before Friday.", true},
		{"identical negated parens", "Offset is -(2.5) seconds.", "Offset is -(2.5) seconds.", true},
		{"underscore id vs spoken", "Upgrade pkg_2.5 before deploying.", "Upgrade pkg two point five before deploying.", false},
		{"at-tag vs spoken", "Tag @2.5 is ready on main.", "Tag two point five is ready on main.", false},
		{"rate vs spoken rate", "Rate is 2.5/sec on main.", "Rate is two point five/sec on main.", false},
		{"version vs spoken", "Upgrade to v2.5 before Friday.", "Upgrade to v two point five before Friday.", false},
		{"hash id vs spoken", "Issue #2.5 is open.", "Issue two point five is open.", false},
		{"negated parens vs spoken", "Offset is -(2.5) seconds.", "Offset is two point five seconds.", false},
		{"spoken negated parens vs written", "Offset is -(two point five) seconds.", "Offset is 2.5 seconds.", false},
		{"leading-zero group vs mixed", "Value is 0,150.5 today.", "Value is 150 point five today.", false},
	})
}

// TestVerifyDecimal_RawLineBreaksNeverJoin pins that a spoken decimal split by
// a raw line break is not folded, whichever side carries the break: the
// verifier never joins lines.
func TestVerifyDecimal_RawLineBreaksNeverJoin(t *testing.T) {
	runWholePairs(t, []wholePair{
		{"break around point", "Latency dropped to two\npoint\nfive seconds.", "Latency dropped to 2.5 seconds.", false},
		{"break after point", "Latency dropped to two point\nfive seconds.", "Latency dropped to 2.5 seconds.", false},
		{"break before point", "Latency dropped to two\npoint five seconds.", "Latency dropped to 2.5 seconds.", false},
		{"crlf break", "Latency dropped to two point\r\nfive seconds.", "Latency dropped to 2.5 seconds.", false},
		{"dotted point spelling", "Latency dropped to two po.int five seconds.", "Latency dropped to 2.5 seconds.", false},
		{"dotted integer spelling", "Latency dropped to tw.o point five seconds.", "Latency dropped to 2.5 seconds.", false},
		{"dotted fraction spelling", "Latency dropped to two point fi.ve seconds.", "Latency dropped to 2.5 seconds.", false},
	})
}

// TestVerifyDecimal_SpacedCanNotHeld pins that decimal folding does not change
// the spaced "can not" hold.
func TestVerifyDecimal_SpacedCanNotHeld(t *testing.T) {
	runWholePairs(t, []wholePair{
		{"cannot vs can not", "The build cannot run on staging today.", "The build can not run on staging today.", false},
		{"can't vs can not beside a decimal", "The build can't run at 2.5 seconds.", "The build can not run at two point five seconds.", false},
		{"can not on both sides beside a decimal", "The build can not run at 2.5 seconds.", "The build can not run at two point five seconds.", true},
	})
}
