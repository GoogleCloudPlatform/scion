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
	"strings"
	"unicode"
)

// VerifyExactTranscript requires the provider-reported transcript of
// synthesized audio to equal the approved text token for token. Case,
// whitespace, harmless punctuation and spoken-number forms are normalized, but
// material symbols are never dropped: a sign, percent, plus, currency or any
// other symbol is a token of its own, with a small table of spoken forms
// ("minus", "percent", "plus", "dollars") folded onto it. An approved text
// that needs a symbol the transcript does not carry (as the symbol or its
// spoken form) is rejected, so "-5" is never confused with "5", "5%" with "5"
// or "C++" with "C". Unlike VerifyTranscript it allows no omissions,
// insertions, swaps or reordering, and unlike VerifyOfferTranscript it does
// not apply the density policy: the approved text is already authorized, the
// question is only whether the provider said all of it. Any reason other than
// VerifyOK means the audio must be withheld.
func VerifyExactTranscript(approved, transcript string) VerifyReason {
	got := exactTokens(transcript)
	if len(got) == 0 {
		return VerifyMissing
	}
	want := exactTokens(approved)
	if len(want) == 0 {
		return VerifyMismatch
	}
	if slices.Equal(want, got) {
		return VerifyOK
	}
	if len(got) < len(want) && isTokenSubsequence(got, want) {
		return VerifyPartial
	}
	return VerifyMismatch
}

// exactTokens tokenizes like tokenize but keeps material symbols as tokens.
func exactTokens(s string) []string {
	rs := []rune(strings.ToLower(stripPrivate(s)))
	isWord := func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }
	var raw []string
	var cur []rune
	flush := func() {
		if len(cur) > 0 {
			raw = append(raw, string(cur))
			cur = cur[:0]
		}
	}
	at := func(i int) rune {
		if i < 0 || i >= len(rs) {
			return 0
		}
		return rs[i]
	}
	for i, r := range rs {
		prev, next := at(i-1), at(i+1)
		switch {
		case isWord(r):
			cur = append(cur, r)
		case (r == '\'' || r == '\u2019' || r == '.') && unicode.IsLetter(prev) && unicode.IsLetter(next):
			// "it's" -> "its", "p.m." -> "pm"
		case r == ',' && unicode.IsDigit(prev) && unicode.IsDigit(next):
			// 1,000 -> 1000
		case r == '.' && unicode.IsDigit(prev) && unicode.IsDigit(next):
			cur = append(cur, r) // decimals stay whole
		case r == '.' && !isWord(prev) && unicode.IsDigit(next):
			flush()
			cur = append(cur, r) // leading decimal: ".5" stays whole
		case r == '!' && bangIsOperator(rs, i):
			flush()
			raw = append(raw, "!") // "!=", prefix negation and "3!" are operators, not emphasis
		case r == '-' && unicode.IsLetter(prev) && unicode.IsLetter(next):
			flush() // "well-known" reads as two words
		case unicode.IsSpace(r) || strings.ContainsRune(".,;:!?\"'()[]{}\u2026\u2013\u2014\u201c\u201d\u2018\u2019`", r):
			flush()
		default:
			flush()
			raw = append(raw, string(r)) // a material symbol is its own token
		}
	}
	flush()
	folded := foldNumbers(raw)
	out := make([]string, 0, len(folded))
	for _, t := range folded {
		if strings.HasPrefix(t, ".") {
			t = "0" + t // ".5" and "0.5" are the same number
		}
		switch t {
		case "minus", "negative":
			t = "-"
		case "percent":
			t = "%"
		case "plus":
			t = "+"
		case "factorial":
			t = "!"
		case "dollar", "dollars":
			t = "$"
		}
		out = append(out, t)
	}
	// "$5" and "5 dollars" are the same amount: put the currency after the number.
	for i := 0; i+1 < len(out); i++ {
		if out[i] == "$" && isNumberToken(out[i+1]) {
			out[i], out[i+1] = out[i+1], out[i]
			i++
		}
	}
	return out
}

// bangIsOperator reports whether the '!' at rs[i] is an operator rather than
// sentence emphasis: "!=" (even spaced), prefix negation before anything that
// is not whitespace or the end of the text ("!x", "!(a)", "!$x", "!-1"), and a
// postfix "!" directly after a digit ("3!"). Trailing emphasis ("it works!",
// "wow! next") is harmless.
func bangIsOperator(rs []rune, i int) bool {
	if i > 0 && unicode.IsDigit(rs[i-1]) {
		return true
	}
	j := i + 1
	for j < len(rs) && unicode.IsSpace(rs[j]) {
		j++
	}
	if j < len(rs) && rs[j] == '=' {
		return true
	}
	prefix := i == 0 || (!unicode.IsLetter(rs[i-1]) && !unicode.IsDigit(rs[i-1]))
	return prefix && i+1 < len(rs) && !unicode.IsSpace(rs[i+1])
}
