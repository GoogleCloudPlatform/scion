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
	"slices"
	"testing"
)

type wholePair struct {
	name string
	a, b string
	want bool
}

// runWholePairs checks every pair in both directions: whole-number folding
// must be symmetric, so a pair either matches both ways or neither way.
func runWholePairs(t *testing.T, pairs []wholePair) {
	t.Helper()
	for _, p := range pairs {
		t.Run(p.name, func(t *testing.T) {
			for _, dir := range [][2]string{{p.a, p.b}, {p.b, p.a}} {
				got := VerifyTranscript(dir[0], dir[1])
				if (got == VerifyOK) != p.want {
					t.Errorf("VerifyTranscript(%q, %q) = %q, want accept=%t", dir[0], dir[1], got, p.want)
				}
			}
		})
	}
}

// TestVerifyWhole_SeparatorAndSpokenTiers pins the two whole-number tiers: a
// written number matches its separator-normalized form ("req-100" vs
// "req 100"), and a standalone written number matches its spoken compound
// ("req 100" vs "req one hundred"), but the two equivalences never chain.
func TestVerifyWhole_SeparatorAndSpokenTiers(t *testing.T) {
	runWholePairs(t, []wholePair{
		{"attached id vs spaced id", "req-100", "req 100", true},
		{"spaced id vs spoken compound", "req 100", "req one hundred", true},
		{"attached id vs spoken compound", "req-100", "req one hundred", false},
		{"repeated values keep per-token tiers", "req-100 and 100", "req 100 and one hundred", true},
		{"no chained equivalence (first value)", "req-100 and 100", "req one hundred and 100", false},
		{"no chained equivalence (both values)", "req-100 and 100", "req one hundred and one hundred", false},
		{"compound split across a line break", "three\nhundred", "300", false},
		{"plain spoken compound", "300", "three hundred", true},
		{"spoken compound with tail", "1,234", "one thousand two hundred thirty-four", true},
		{"and plus under-100 tail", "2,026", "two thousand and twenty six", true},
		{"canonical digit multiplier (SN-09)", "2 thousand", "two thousand", true},
		{"canonical digit multiplier vs grouped digits", "2 thousand", "2,000", true},
	})
}

// TestVerifyWhole_CrossScaleAndIsAmbiguous pins that a spoken compound joined
// to a number of a different scale by "and" is never split into independent
// numbers: "two hundred and three thousand" could mean 203000.
func TestVerifyWhole_CrossScaleAndIsAmbiguous(t *testing.T) {
	runWholePairs(t, []wholePair{
		{"spoken cross-scale vs split digits", "two hundred and three thousand", "200 and 3000", false},
		{"digit-multiplier split vs spoken cross-scale", "200 and 3 thousand", "two hundred and three thousand", false},
		{"additive cross-scale (could mean 1100)", "1,000 and 100", "one thousand and one hundred", false},
		{"spoken cross-scale vs single number", "two hundred and three thousand", "203000", false},
		{"spoken cross-scale vs 110000", "one hundred and ten thousand", "110000", false},
		{"digit-spelled ambiguous phrase vs spoken", "2 hundred and 3 thousand", "two hundred and three thousand", false},
		{"spoken hundred plus digit thousand", "two hundred and 3 thousand", "200 and 3000", false},
		{"additive split thousand and hundred", "2000 and 200", "two thousand and two hundred", false},
		{"cross-scale tail of a chain", "one hundred and two hundred and three thousand", "100 and 200 and 3000", false},
		{"hundred vs million", "two hundred and three million", "200 and three million", false},
		{"thousand vs million", "two thousand and three million", "2000 and three million", false},
		{"unfolded hundred run before and", "twenty three hundred and five thousand", "twenty three hundred and 5000", false},
		{"range wording across scales", "Between two thousand and three hundred rows.", "Between 2000 and 300 rows.", false},
		{"no single-number fold of an ambiguous chain", "two hundred and three thousand items", "203 thousand items", false},
		{"digit thousand plus hundred", "3 thousand and 2 hundred", "3000 and 200", false},
		{"spoken decimal multiplier after and", "two hundred and three point five thousand", "200 and 3 point 5 thousand", false},
		{"written decimal multiplier after spoken hundred", "two hundred and 3.5 thousand", "200 and 3.5 thousand", false},
		{"compound before point is one number", "two hundred and three point five", "200 and 3 point 5", false},
		{"sign preserved on unfolded chain", "-two hundred and three thousand", "two hundred and three thousand", false},
		{"different values in ambiguous chain", "two hundred and three thousand", "two hundred and four thousand", false},
		{"dropped scale in ambiguous chain", "two hundred and three thousand", "two hundred and three", false},
		// The same unfolded chain on both sides still matches, including a
		// digit vs word spelling of a multiplier inside the chain.
		{"identical ambiguous phrase", "two hundred and three thousand", "two hundred and three thousand", true},
		{"same chain with digit vs word multiplier", "two hundred and 3 thousand", "two hundred and three thousand", true},
		{"same-scale head of a chain still folds", "one hundred and two hundred and three thousand", "100 and two hundred and three thousand", true},
	})
}

// TestVerifyWhole_SeparatedAndSameScale pins the forms that stay unambiguous:
// same-scale "and" pairs, quantities separated by punctuation or a line
// break, under-100 "and" tails and compounds without "and".
func TestVerifyWhole_SeparatedAndSameScale(t *testing.T) {
	runWholePairs(t, []wholePair{
		{"same scale thousand", "two thousand and two thousand", "2000 and 2000", true},
		{"same scale hundred", "one hundred and two hundred", "100 and 200", true},
		{"same scale hundred reversed spelling", "100 and 200", "one hundred and two hundred", true},
		{"repeated same value", "100 and 100", "one hundred and one hundred", true},
		{"same top scale hundred thousand", "one hundred thousand and two hundred thousand", "100000 and 200000", true},
		{"comma separated", "200, 3000", "two hundred, three thousand", true},
		{"line-broken and", "200\nand 3000", "two hundred\nand three thousand", true},
		{"sentence punctuation", "two hundred. And three thousand", "200. And 3000", true},
		{"comma before and, mixed digit decimal stays unfolded", "two hundred, and three point five", "200, and 3 point 5", false},
		{"comma before and, canonical decimal", "two hundred, and three point five", "200, and 3.5", true},
		{"comma separated hundreds", "100 200", "one hundred, two hundred", true},
		{"line-separated hundreds", "100 200", "one hundred\ntwo hundred", true},
		{"no and is a single compound", "203000", "two hundred three thousand", true},
		{"and plus twenty six", "one thousand and twenty six", "1026", true},
		{"and plus fifty", "two hundred and fifty", "250", true},
		{"adjacent hundreds without separator", "100 200", "one hundred two hundred", false},
		{"same scale is not a single number", "one hundred and two hundred", "102 hundred", false},
	})
}

// TestVerifyWhole_CanonicalDigitMultiplier pins that "<digits> thousand" folds
// only for canonical 1..999 multipliers; zero-padded multipliers stay literal.
func TestVerifyWhole_CanonicalDigitMultiplier(t *testing.T) {
	runWholePairs(t, []wholePair{
		{"2 thousand", "2000", "2 thousand", true},
		{"3 thousand", "3000", "3 thousand", true},
		{"interior zero", "10 thousand", "10,000", true},
		{"three-digit multiplier", "100 thousand", "one hundred thousand", true},
		{"upper bound", "999 thousand", "999,000", true},
		{"trailing sentence period", "2000", "2 thousand.", true},
		{"identical padded text", "02 thousand", "02 thousand", true},
		{"02 thousand vs 2000", "2000", "02 thousand", false},
		{"002 thousand vs 2000", "2000", "002 thousand", false},
		{"001 thousand vs 1000", "1000", "001 thousand", false},
		{"02 vs 2 thousand", "2 thousand", "02 thousand", false},
		{"002 thousand vs two thousand", "002 thousand", "two thousand", false},
		{"02 thousand vs two thousand", "02 thousand", "two thousand", false},
		{"02 thousand vs 2,000", "02 thousand", "2,000", false},
		{"002 vs 2 thousand", "002 thousand", "2 thousand", false},
		{"001 vs 1 thousand", "1 thousand", "001 thousand", false},
		{"099 thousand", "099 thousand", "99000", false},
		{"09 thousand", "09 thousand", "nine thousand", false},
		{"010 thousand", "010 thousand", "10 thousand", false},
		{"four-digit multiplier", "1000 thousand", "1,000,000", false},
		{"zero multiplier", "0 thousand", "0", false},
	})
}

// TestVerifyWhole_SpacedCanNotHeld pins that whole-number folding does not
// change the spaced "can not" hold.
func TestVerifyWhole_SpacedCanNotHeld(t *testing.T) {
	runWholePairs(t, []wholePair{
		{"can not vs can't", "We can not ship 2 thousand rows today.", "We can't ship two thousand rows today.", false},
		{"can not vs cannot", "We can not ship 2 thousand rows today.", "We cannot ship two thousand rows today.", false},
		{"can not on both sides", "We can not ship 2 thousand rows today.", "We can not ship two thousand rows today.", true},
	})
}

func TestVerifyWhole_AmbiguousWholeKeys(t *testing.T) {
	cases := []struct {
		in         string
		wantTokens []string
		wantWhole  []string
	}{
		{"two hundred and three thousand", []string{"2", "hundred", "and", "3", "thousand"}, []string{"a", "a", "a", "a", "a"}},
		{"200 and 3 thousand", []string{"200", "and", "3000"}, []string{"s", "", "f"}},
		{"2 hundred and 3 thousand", []string{"2", "hundred", "and", "3", "thousand"}, []string{"s", "", "", "a", "a"}},
		{"one hundred and two hundred", []string{"100", "and", "200"}, []string{"f", "", "f"}},
		{"02 thousand", []string{"02", "thousand"}, []string{"s", ""}},
		{"x one thousand and one hundred y", []string{"x", "1", "thousand", "and", "1", "hundred", "y"}, []string{"", "a", "a", "a", "a", "a", ""}},
	}
	for _, tc := range cases {
		got := tokenizeWithKeys(tc.in)
		if !slices.Equal(got.tokens, tc.wantTokens) || !slices.Equal(got.wholeKeys, tc.wantWhole) {
			t.Errorf("tokenizeWithKeys(%q) = tokens %q whole %q, want tokens %q whole %q",
				tc.in, got.tokens, got.wholeKeys, tc.wantTokens, tc.wantWhole)
		}
	}

	// The ambiguous tier matches only itself, in both directions.
	for _, kc := range []struct {
		a, b string
		want bool
	}{
		{"a", "a", true},
		{"a", "s", false}, {"s", "a", false},
		{"a", "f", false}, {"f", "a", false},
		{"a", "", false}, {"", "a", false},
	} {
		if got := wholeKeysCompatible(kc.a, kc.b); got != kc.want {
			t.Errorf("wholeKeysCompatible(%q, %q) = %t, want %t", kc.a, kc.b, got, kc.want)
		}
	}
}
