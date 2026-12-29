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

// Every pair below is checked in both directions by runWholePairs: time
// folding must be symmetric, so a line break on either side is covered as both
// an approved-side and a transcript-side input.

// TestVerifyTime_OnTheHourAndOhMinute pins that an on-the-hour ":00" time and
// an "o'clock" time equal the hour-only spoken time, and that a spoken
// "<hour> oh <digit>" minute equals the zero-padded written minute, when a
// matching meridiem confirms the time.
func TestVerifyTime_OnTheHourAndOhMinute(t *testing.T) {
	runWholePairs(t, []wholePair{
		{"FT-07 :00 vs spoken hour", "The deploy window opens at 3:00 PM today.", "The deploy window opens at three p.m. today.", true},
		{"FT-08 :00 vs o'clock", "The deploy window opens at 3:00 PM today.", "The deploy window opens at three o'clock p.m. today.", true},
		{"FT-13 oh minute", "The backup runs at 9:05 AM today.", "The backup runs at nine oh five a.m. today.", true},
		{"dotted meridiem both sides", "The deploy window opens at 3:00 p.m. today.", "The deploy window opens at three p.m. today.", true},
		{"o'clock plain PM", "The deploy window opens at 3:00 PM today.", "The deploy window opens at three o'clock PM today.", true},
		{"two-digit hour", "The deploy window opens at 11:00 AM today.", "The deploy window opens at eleven a.m. today.", true},
		{"two-digit hour oh minute", "The alert fired at 10:07 PM today.", "The alert fired at ten oh seven p.m. today.", true},
		{"sentence-final punctuation", "The deploy window opens at 3:00 PM.", "The deploy window opens at three p.m.", true},
		{"parenthesized oh minute", "The backup runs (9:05 AM) today.", "The backup runs (nine oh five a.m.) today.", true},
		{"comma after o'clock meridiem", "The deploy window opens at 3:00 PM, then closes.", "The deploy window opens at three o'clock p.m., then closes.", true},
		{"zone kept", "The release cuts at 3:00 PM UTC today.", "The release cuts at three o'clock p.m. UTC today.", true},
		{"zone kept oh minute", "The release cuts at 9:05 AM PT today.", "The release cuts at nine oh five a.m. PT today.", true},
		{"zone changed", "The release cuts at 3:00 PM UTC today.", "The release cuts at three p.m. PST today.", false},
		{"zone dropped", "The release cuts at 3:00 PM UTC today.", "The release cuts at three o'clock p.m. today.", false},
		{"anchor 3:15 PM spoken", "Review by 3:15 PM today.", "Review by three fifteen p.m. today.", true},
		{"anchor 24h spoken", "The cutoff is 14:30 today.", "The cutoff is fourteen thirty today.", true},
	})
}

// TestVerifyTime_DigitSideOnTheHour pins that ":00" with a matching meridiem
// equals the hour-only written time in spaced, joined and dotted forms, and
// that a numeric hour followed by "o'clock" and a meridiem does too.
func TestVerifyTime_DigitSideOnTheHour(t *testing.T) {
	runWholePairs(t, []wholePair{
		{"DC-01 spaced hour", "The deploy window opens at 3:00 PM today.", "The deploy window opens at 3 PM today.", true},
		{"DC-02 joined hour", "The deploy window opens at 3:00 PM today.", "The deploy window opens at 3pm today.", true},
		{"joined :00 vs joined hour", "The meeting is at 3:00pm today.", "The meeting is at 3pm today.", true},
		{"joined :00 vs spaced hour", "The meeting is at 3:00pm today.", "The meeting is at 3 PM today.", true},
		{"joined :00 vs spaced letters", "The meeting is at 3:00pm today.", "The meeting is at three p m today.", true},
		{"joined uppercase :00", "The meeting is at 3:00PM today.", "The meeting is at three p.m. today.", true},
		{"joined dotted :00", "The meeting is at 3:00p.m. today.", "The meeting is at 3 p.m. today.", true},
		{"spaced-letter :00", "The meeting is at 3:00 p m today.", "The meeting is at 3pm today.", true},
		{"MN-19 numeric o'clock PM", "The meeting is at 3:00 PM today.", "The meeting is at 3 o'clock PM today.", true},
		{"ID-17 joined minute meridiem", "The backup runs at 9:05AM today.", "The backup runs at nine oh five a.m. today.", true},
		{"nonzero minute dropped", "The meeting is at 3:15pm today.", "The meeting is at 3pm today.", false},
		{"nonzero 05 dropped", "The meeting is at 3:05pm today.", "The meeting is at 3pm today.", false},
		{"nonzero 30 dropped", "The meeting is at 3:30 PM today.", "The meeting is at three p.m. today.", false},
		{":00 without meridiem", "The meeting is at 3:00 today.", "The meeting is at 3 today.", false},
		{"meridiem dropped", "The meeting is at 3:00pm today.", "The meeting is at 3 today.", false},
		{"colon dropped", "The meeting is at 3:00 PM today.", "The meeting is at 3 00 PM today.", false},
		{"o'clock without meridiem", "The meeting is at 3:00 PM today.", "The meeting is at 3 o'clock today.", false},
	})
}

// TestVerifyTime_OClockSpelling pins that only "o'clock" with a straight or
// curly (U+2019) apostrophe is folded, in any casing.
func TestVerifyTime_OClockSpelling(t *testing.T) {
	runWholePairs(t, []wholePair{
		{"curly apostrophe", "The deploy window opens at 3:00 PM today.", "The deploy window opens at three o\u2019clock p.m. today.", true},
		{"casing only", "The deploy window opens at 3:00 PM today.", "The deploy window opens at three O'Clock P.M. today.", true},
		{"spaced-letter meridiem", "The deploy window opens at 3:00 PM today.", "The deploy window opens at three o'clock p m today.", true},
		{"curly numeric o'clock", "The meeting is at 3:00 PM today.", "The meeting is at 3 o\u2019clock PM today.", true},
		{"no apostrophe", "The deploy window opens at 3:00 PM today.", "The deploy window opens at three oclock p.m. today.", false},
		{"backtick", "The deploy window opens at 3:00 PM today.", "The deploy window opens at three o`clock p.m. today.", false},
		{"split o' clock", "The deploy window opens at 3:00 PM today.", "The deploy window opens at three o' clock p.m. today.", false},
		{"left single quote", "The deploy window opens at 3:00 PM today.", "The deploy window opens at three o\u2018clock p.m. today.", false},
		{"hyphen before o'clock", "The deploy window opens at 3:00 PM today.", "The deploy window opens at three-o'clock p.m. today.", false},
		{"o'clock joined to meridiem", "The deploy window opens at 3:00 PM today.", "The deploy window opens at three o'clockpm today.", false},
		{"comma before meridiem", "The deploy window opens at 3:00 PM today.", "The deploy window opens at three o'clock, p.m. today.", false},
		{"repeated o'clock", "The deploy window opens at 3:00 PM today.", "The deploy window opens at three o'clock o'clock p.m. today.", false},
		{"o'clock after minutes", "The deploy window opens at 3:15 PM today.", "The deploy window opens at three fifteen o'clock p.m. today.", false},
	})
}

// TestVerifyTime_ChangedHoursMinutesAndMeridiems pins that a folded time
// still compares its hour, minute and period.
func TestVerifyTime_ChangedHoursMinutesAndMeridiems(t *testing.T) {
	runWholePairs(t, []wholePair{
		{"PM vs a.m.", "The deploy window opens at 3:00 PM today.", "The deploy window opens at three a.m. today.", false},
		{"PM vs o'clock a.m.", "The deploy window opens at 3:00 PM today.", "The deploy window opens at three o'clock a.m. today.", false},
		{"AM vs oh p.m.", "The backup runs at 9:05 AM today.", "The backup runs at nine oh five p.m. today.", false},
		{"mismatched period joined", "The meeting is at 3:00pm today.", "The meeting is at 3am today.", false},
		{"mismatched period spaced", "The meeting is at 3:00 PM today.", "The meeting is at 3 AM today.", false},
		{"mismatched period both :00", "The meeting is at 3:00pm today.", "The meeting is at 3:00am today.", false},
		{"meridiem changed zone kept", "The release cuts at 3:00 PM UTC today.", "The release cuts at three o'clock a.m. UTC today.", false},
		{"oh meridiem dropped", "The backup runs at 9:05 AM today.", "The backup runs at nine oh five today.", false},
		{"oh without meridiem", "The backup runs at 9:05 today.", "The backup runs at nine oh five today.", false},
		{"o'clock both without meridiem", "The deploy window opens at 3:00 today.", "The deploy window opens at three o'clock today.", false},
		{"hour changed", "The deploy window opens at 3:00 PM today.", "The deploy window opens at four p.m. today.", false},
		{"hour changed o'clock", "The deploy window opens at 3:00 PM today.", "The deploy window opens at four o'clock p.m. today.", false},
		{"hour changed joined", "The meeting is at 3:00pm today.", "The meeting is at 4pm today.", false},
		{"minute 00 vs oh five", "The deploy window opens at 3:00 PM today.", "The deploy window opens at three oh five p.m. today.", false},
		{"minute 00 vs fifteen", "The deploy window opens at 3:00 PM today.", "The deploy window opens at three fifteen p.m. today.", false},
		{"nonzero minute vs o'clock", "Review by 3:15 PM today.", "Review by three o'clock p.m. today.", false},
		{"oh hour changed", "The backup runs at 9:05 AM today.", "The backup runs at ten oh five a.m. today.", false},
		{"oh minute changed", "The backup runs at 9:05 AM today.", "The backup runs at nine oh six a.m. today.", false},
		{"05 vs fifty", "The backup runs at 9:05 AM today.", "The backup runs at nine fifty a.m. today.", false},
		{"50 vs oh five", "The backup runs at 9:50 AM today.", "The backup runs at nine oh five a.m. today.", false},
		{"oh minute vs o'clock", "The backup runs at 9:05 AM today.", "The backup runs at nine o'clock a.m. today.", false},
		{"extra spoken digit", "The backup runs at 9:05 AM today.", "The backup runs at nine oh five oh a.m. today.", false},
		{"oh missing", "The backup runs at 9:05 AM today.", "The backup runs at nine five a.m. today.", false},
		{"dangling oh", "The backup runs at 9:00 AM today.", "The backup runs at nine oh a.m. today.", false},
		{"oh before two-digit minute", "The backup runs at 9:10 AM today.", "The backup runs at nine oh ten a.m. today.", false},
		{"digit hour with spoken oh", "The backup runs at 9 oh five a.m. today.", "The backup runs at 9:05 AM today.", false},
	})
}

// TestVerifyTime_TwelveAMVersusPM pins that hour 12 folds and that 12 AM and
// 12 PM stay distinct.
func TestVerifyTime_TwelveAMVersusPM(t *testing.T) {
	runWholePairs(t, []wholePair{
		{"12:00 PM spoken", "The deploy window opens at 12:00 PM today.", "The deploy window opens at twelve p.m. today.", true},
		{"12:00 AM spoken", "The freeze starts at 12:00 AM today.", "The freeze starts at twelve a.m. today.", true},
		{"12:00 PM joined", "The freeze starts at 12:00 PM today.", "The freeze starts at 12pm today.", true},
		{"12 o'clock a.m.", "The freeze starts at 12:00 AM today.", "The freeze starts at twelve o'clock a.m. today.", true},
		{"12 oh five", "The freeze starts at 12:05 AM today.", "The freeze starts at twelve oh five a.m. today.", true},
		{"12 AM vs 12 PM", "The freeze starts at 12:00 AM today.", "The freeze starts at twelve p.m. today.", false},
		{"12 AM vs 12 PM digits", "The freeze starts at 12:00 AM today.", "The freeze starts at 12 PM today.", false},
		{"12 PM vs o'clock a.m.", "The freeze starts at 12:00 PM today.", "The freeze starts at twelve o'clock a.m. today.", false},
		{"12:05 PM vs a.m.", "The freeze starts at 12:05 PM today.", "The freeze starts at twelve oh five a.m. today.", false},
		{"0:00 is not a 12h hour", "The freeze starts at 0:00 AM today.", "The freeze starts at twelve a.m. today.", false},
	})
}

// TestVerifyTime_RepeatedAndAdjacentTimes pins that each time in a sequence
// folds independently and keeps its own position and period.
func TestVerifyTime_RepeatedAndAdjacentTimes(t *testing.T) {
	runWholePairs(t, []wholePair{
		{"repeated :00", "Support hours are 9:00 AM to 3:00 PM today.", "Support hours are nine a.m. to three p.m. today.", true},
		{"repeated o'clock", "Support hours are 9:00 AM to 3:00 PM today.", "Support hours are nine o'clock a.m. to three o'clock p.m. today.", true},
		{"repeated :00 vs joined", "Support hours are 9:00 AM to 3:00 PM today.", "Support hours are 9am to 3pm today.", true},
		{"repeated oh", "Support hours are 9:05 AM to 3:05 PM today.", "Support hours are nine oh five a.m. to three oh five p.m. today.", true},
		{"adjacent times", "The window is 3:00 PM 4:00 PM today.", "The window is three p.m. four p.m. today.", true},
		{"adjacent repeated oh", "The window is 9:05 AM 9:05 AM today.", "The window is nine oh five a.m. nine oh five a.m. today.", true},
		{"two times swapped", "The deploy window opens at 3:00 PM and 4:00 PM today.", "The deploy window opens at four p.m. and three p.m. today.", false},
		{"repeated periods swapped", "Support hours are 9:00 AM to 3:00 PM today.", "Support hours are nine p.m. to three a.m. today.", false},
		{"repeated second meridiem dropped", "Support hours are 9:00 AM to 3:00 PM today.", "Support hours are nine a.m. to three today.", false},
		{"repeated minute changed", "Support hours are 9:05 AM to 9:50 AM today.", "Support hours are nine oh five a.m. to nine oh five a.m. today.", false},
		{"repeated nonzero minute dropped", "Support hours are 9:00 AM to 3:15 PM today.", "Support hours are nine a.m. to three p.m. today.", false},
		{"adjacent swapped", "The window is 3:00 PM 4:00 PM today.", "The window is four p.m. three p.m. today.", false},
		{"adjacent duplicate dropped", "The window is 9:05 AM 9:05 AM today.", "The window is nine oh five a.m. today.", false},
	})
}

// TestVerifyTime_PaddingWidthsAndSeparators pins that zero-padded hours,
// malformed widths, dot separators and 24-hour conversions are not folded.
// Zero-padded hours (PD-01..03) are deferred to a separate rule and stay
// rejected here.
func TestVerifyTime_PaddingWidthsAndSeparators(t *testing.T) {
	runWholePairs(t, []wholePair{
		{"PD-01 padded hour vs oh", "The backup runs at 09:05 AM today.", "The backup runs at nine oh five a.m. today.", false},
		{"PD-02 padded vs unpadded digits", "The backup runs at 09:05 AM today.", "The backup runs at 9:05 AM today.", false},
		{"PD-03 padded :00 hour", "The deploy window opens at 03:00 PM today.", "The deploy window opens at three p.m. today.", false},
		{"00 hour vs twelve", "The backup runs at 00:05 AM today.", "The backup runs at twelve oh five a.m. today.", false},
		{"one-digit minute", "The backup runs at 9:5 AM today.", "The backup runs at nine oh five a.m. today.", false},
		{"three-digit minute", "The backup runs at 9:005 AM today.", "The backup runs at nine oh five a.m. today.", false},
		{"three-digit hour", "The backup runs at 009:05 AM today.", "The backup runs at nine oh five a.m. today.", false},
		{"one-digit :0", "The deploy window opens at 3:0 PM today.", "The deploy window opens at three p.m. today.", false},
		{"three-digit :000", "The deploy window opens at 3:000 PM today.", "The deploy window opens at three p.m. today.", false},
		{"one-digit :0 joined", "The deploy window opens at 3:0pm today.", "The deploy window opens at 3pm today.", false},
		{"three-digit :000 joined", "The deploy window opens at 3:000pm today.", "The deploy window opens at 3pm today.", false},
		{"13 is not a 12h hour", "The deploy window opens at 13:00 PM today.", "The deploy window opens at one p.m. today.", false},
		{"seconds field dropped", "The deploy window opens at 3:00:00 PM today.", "The deploy window opens at three p.m. today.", false},
		{"dot separator", "The deploy window opens at 3.00 PM today.", "The deploy window opens at three p.m. today.", false},
		{"dot separator oh", "The backup runs at 9.05 AM today.", "The backup runs at nine oh five a.m. today.", false},
		{"dot separator joined", "The deploy window opens at 3.00pm today.", "The deploy window opens at 3pm today.", false},
		{"dot before meridiem", "The deploy window opens at 3:00.PM today.", "The deploy window opens at 3 PM today.", false},
		{"colon before meridiem", "The deploy window opens at 3:00:PM today.", "The deploy window opens at 3 PM today.", false},
		{"spaced colon", "The backup runs at 9 : 05 AM today.", "The backup runs at nine oh five a.m. today.", false},
		{"24h vs spoken 12h", "The deploy window opens at 15:00 today.", "The deploy window opens at three p.m. today.", false},
		{"24h vs 12h digits", "The deploy window opens at 15:00 today.", "The deploy window opens at 3 PM today.", false},
		{"15:00 PM malformed", "The deploy window opens at 15:00 PM today.", "The deploy window opens at 3 PM today.", false},
		{"24h vs oh p.m.", "The backup runs at 21:05 today.", "The backup runs at nine oh five p.m. today.", false},
	})
}

// TestVerifyTime_RawLineBreaksNeverJoin pins that a time split by a raw line
// break is not folded, whichever side carries the break.
func TestVerifyTime_RawLineBreaksNeverJoin(t *testing.T) {
	runWholePairs(t, []wholePair{
		{"break before meridiem digit side", "The deploy window opens at 3:00\nPM today.", "The deploy window opens at three p.m. today.", false},
		{"break before meridiem spoken side", "The deploy window opens at 3:00 PM today.", "The deploy window opens at three\np.m. today.", false},
		{"break after o'clock", "The deploy window opens at 3:00 PM today.", "The deploy window opens at three o'clock\np.m. today.", false},
		{"break before o'clock", "The deploy window opens at 3:00 PM today.", "The deploy window opens at three\no'clock p.m. today.", false},
		{"CRLF after curly o'clock", "The deploy window opens at 3:00 PM today.", "The deploy window opens at three o\u2019clock\r\np.m. today.", false},
		{"break inside oh minute", "The backup runs at 9:05 AM today.", "The backup runs at nine oh\nfive a.m. today.", false},
		{"break before oh", "The backup runs at 9:05 AM today.", "The backup runs at nine\noh five a.m. today.", false},
		{"CRLF inside oh minute", "The backup runs at 9:05 AM today.", "The backup runs at nine oh\r\nfive a.m. today.", false},
		{"break before oh meridiem", "The backup runs at 9:05\nAM today.", "The backup runs at nine oh five a.m. today.", false},
		{"break inside clock digits", "The backup runs at 9:\n05 AM today.", "The backup runs at nine oh five a.m. today.", false},
		{"break before joined :00 meridiem", "The meeting is at 3:00\npm today.", "The meeting is at 3pm today.", false},
	})
}

// TestVerifyTime_IdentifierAndSignBoundaries pins that times attached to
// identifiers or wrapped in signs are not folded.
func TestVerifyTime_IdentifierAndSignBoundaries(t *testing.T) {
	runWholePairs(t, []wholePair{
		{"v prefix split", "The tag is v9:05 AM today.", "The tag is v nine oh five a.m. today.", false},
		{"v prefix dropped", "The tag is v9:05 AM today.", "The tag is nine oh five a.m. today.", false},
		{"underscore identifier", "The key is pkg_9:05 AM today.", "The key is pkg nine oh five a.m. today.", false},
		{"hash prefix", "The ticket is #9:05 AM today.", "The ticket is nine oh five a.m. today.", false},
		{"dash identifier", "The ref is req-3:00 PM today.", "The ref is req three p.m. today.", false},
		{"underscore suffix", "The build is 3:00 PM_v2 today.", "The build is three p.m. v2 today.", false},
		{"port prefix", "The port is 8080:3:00 PM today.", "The port is 8080 three p.m. today.", false},
		{"dash range", "The deploy window opens at 3:00 PM-4:00 PM today.", "The deploy window opens at three p.m. four p.m. today.", false},
		{"underscore suffix joined :00", "The meeting is at 3:00pm_v2 today.", "The meeting is at 3pm today.", false},
		{"identifier prefix joined :00", "The meeting is at v3:00pm today.", "The meeting is at 3pm today.", false},
		{"unary minus", "The backup runs at -9:05 AM today.", "The backup runs at nine oh five a.m. today.", false},
		{"unary plus :00", "The deploy window opens at +3:00 PM today.", "The deploy window opens at three p.m. today.", false},
		{"negated parens :00", "The deploy window opens at -(3:00 PM) today.", "The deploy window opens at three p.m. today.", false},
	})
}

// TestVerifyTime_SpacedCanNotHeld pins that time folding does not change the
// spaced "can not" hold.
func TestVerifyTime_SpacedCanNotHeld(t *testing.T) {
	runWholePairs(t, []wholePair{
		{"cannot vs can not", "The build cannot run on staging today.", "The build can not run on staging today.", false},
		{"beside a :00 fold", "The deploy cannot open at 3:00 PM today.", "The deploy can not open at three p.m. today.", false},
		{"beside an oh fold", "The backup can't run at 9:05 AM today.", "The backup can not run at nine oh five a.m. today.", false},
	})
}
