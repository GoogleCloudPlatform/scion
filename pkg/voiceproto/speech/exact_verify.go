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
	got := exactVerifyTokens(transcript)
	if len(got) == 0 {
		return VerifyMissing
	}
	want := exactVerifyTokens(approved)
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
// VerifyTranscript and ClassifyMismatch use this helper for unit/timezone
// binding; VerifyExactTranscript uses exactVerifyTokens so exact-verifier
// hardening stays isolated from ordinary VerifyTranscript normalization.
func exactTokens(s string) []string {
	return exactTokensInternal(s, false)
}

// exactVerifyTokens tokenizes for VerifyExactTranscript, preserving a
// normalized ASCII apostrophe for apostropheHomographWords and keeping commas
// inside malformed digit groupings while still stripping valid ASCII thousands
// commas (^[1-9]\d{0,2}(,\d{3})+(\.\d+)?$).
func exactVerifyTokens(s string) []string {
	return exactTokensInternal(s, true)
}

func exactTokensInternal(s string, harden bool) []string {
	rs := []rune(strings.ToLower(stripPrivate(s)))
	isWord := func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }
	var raw []string
	var cur []rune
	var curApos []rune
	flush := func() {
		if len(cur) > 0 {
			tok := string(cur)
			if harden && apostropheHomographWords[tok] {
				tok = string(curApos)
			}
			raw = append(raw, tok)
			cur = cur[:0]
			curApos = curApos[:0]
		}
	}
	at := func(i int) rune {
		if i < 0 || i >= len(rs) {
			return 0
		}
		return rs[i]
	}
	// Cache the last validated maximal numeric span and multi-comma run so
	// long comma-grouped numbers and repeated comma runs stay O(n) total time.
	validSpanEnd := -1
	validSpanOK := false
	commaRunEnd := -1
	commaRunBetweenDigits := false
	for i, r := range rs {
		prev, next := at(i-1), at(i+1)
		switch {
		case isWord(r):
			cur = append(cur, r)
			if harden {
				curApos = append(curApos, r)
			}
		case (r == '\'' || r == '\u2019') && unicode.IsLetter(prev) && unicode.IsLetter(next):
			// "it's" -> "its" for non-homographs; apostropheHomographWords
			// keep a normalized ASCII apostrophe when hardened.
			if harden {
				curApos = append(curApos, '\'')
			}
		case r == '.' && unicode.IsLetter(prev) && unicode.IsLetter(next):
			// "p.m." -> "pm", "i.d." -> "id" (no apostrophe added, so "I.D." stays distinct from "I'd")
		case r == ',' && unicode.IsDigit(prev) && unicode.IsDigit(next):
			if harden {
				if i >= validSpanEnd {
					validSpanEnd, validSpanOK = validThousandsSpan(rs, i)
				}
				if !validSpanOK {
					cur = append(cur, r)
					curApos = append(curApos, r)
				}
			}
			// Valid thousands grouping: 1,000 -> 1000
		case harden && r == ',' && (prev == ',' || next == ','):
			if i >= commaRunEnd {
				commaRunEnd, commaRunBetweenDigits = isCommaRunBetweenDigits(rs, i)
			}
			if commaRunBetweenDigits {
				cur = append(cur, r)
				curApos = append(curApos, r)
			} else {
				flush()
			}
		case r == '.' && unicode.IsDigit(prev) && unicode.IsDigit(next):
			cur = append(cur, r) // decimals stay whole
			if harden {
				curApos = append(curApos, r)
			}
		case r == '.' && !isWord(prev) && unicode.IsDigit(next) && (!harden || !isProseEllipsisDot(rs, i)):
			flush()
			cur = append(cur, r) // leading decimal: ".5" stays whole; prose ellipsis "Wait...1,000" flushes
			if harden {
				curApos = append(curApos, r)
			}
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

// validThousandsSpan finds the maximal contiguous numeric span containing the
// comma at rs[i] (already known to sit between two digits) and reports its
// exclusive end index and whether the span is a standalone valid ASCII
// thousands-grouped numeric literal (^[1-9]\d{0,2}(,\d{3})+(\.\d+)?$) not
// immediately bounded by a Unicode letter (so identifiers like "v1,000" or
// "1,000x" keep their commas). Comma runs bounded on both sides by digits
// (e.g. "1,000,,234", "1,,234,567") belong to the same span so no
// valid-looking prefix or suffix is stripped. Because adjacent maximal spans
// are strictly disjoint, caching (end, valid) in the caller validates each
// span once in O(n) total time.
func validThousandsSpan(rs []rune, i int) (int, bool) {
	isWord := func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }
	start := i
	for start > 0 {
		prev := rs[start-1]
		switch {
		case unicode.IsDigit(prev):
			start--
		case prev == ',' && unicode.IsDigit(rs[start]):
			k := start - 1
			for k >= 0 && rs[k] == ',' {
				k--
			}
			if k >= 0 && unicode.IsDigit(rs[k]) {
				start = k + 1
			} else {
				goto doneBack
			}
		case prev == '.' && unicode.IsDigit(rs[start]) &&
			(start-1 == 0 || unicode.IsDigit(rs[start-2]) || (!isWord(rs[start-2]) && !isProseEllipsisDot(rs, start-1))):
			start--
		default:
			goto doneBack
		}
	}
doneBack:
	end := i + 1
	for end < len(rs) {
		cur := rs[end]
		switch {
		case unicode.IsDigit(cur):
			end++
		case cur == '.' && end+1 < len(rs) && unicode.IsDigit(rs[end+1]):
			end++
		case cur == ',':
			k := end
			for k < len(rs) && rs[k] == ',' {
				k++
			}
			if k < len(rs) && unicode.IsDigit(rs[k]) {
				end = k
			} else {
				goto doneFwd
			}
		default:
			goto doneFwd
		}
	}
doneFwd:
	if (start > 0 && unicode.IsLetter(rs[start-1])) || (end < len(rs) && unicode.IsLetter(rs[end])) {
		return end, false
	}
	return end, hasValidRawNumericSpan(rs, start, end)
}

// isProseEllipsisDot reports whether rs[i] is the final '.' of a prose
// ellipsis ("...") immediately following a letter (e.g. "Wait...1,000"),
// distinguishing it from numeric or bare dot runs ("1..5", "..5", "1..1,000",
// "1...5").
func isProseEllipsisDot(rs []rune, i int) bool {
	if i < 3 || rs[i] != '.' || rs[i-1] != '.' || rs[i-2] != '.' {
		return false
	}
	k := i - 2
	for k > 0 && rs[k-1] == '.' {
		k--
	}
	return k > 0 && unicode.IsLetter(rs[k-1])
}

// isCommaRunBetweenDigits reports the exclusive end of the contiguous ',' run
// containing rs[i] and whether that run is immediately bounded on both sides
// by digits (e.g. "1,,2", "1,,234"). Caching (end, between) keeps repeated
// comma runs O(n) total time.
func isCommaRunBetweenDigits(rs []rune, i int) (int, bool) {
	start := i
	for start > 0 && rs[start-1] == ',' {
		start--
	}
	end := i + 1
	for end < len(rs) && rs[end] == ',' {
		end++
	}
	between := start > 0 && unicode.IsDigit(rs[start-1]) && end < len(rs) && unicode.IsDigit(rs[end])
	return end, between
}

// bangIsOperator reports whether the '!' at rs[i] is an operator rather than
// sentence emphasis: "!=" (even spaced), prefix negation before any following operand, even
// across spaces ("!x", "! x", "!(a)", "!$x", "!-1"), and a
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
	return prefix && j < len(rs)
}
