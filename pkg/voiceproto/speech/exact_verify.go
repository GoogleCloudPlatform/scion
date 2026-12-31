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
	"strconv"
	"strings"
	"unicode"
)

// clockTag records the position-specific clock/meridiem structure of a token
// produced by exactVerifyTaggedTokens so VerifyExactTranscript distinguishes
// intact clock and H+:MM:SS timestamp/duration expressions ("3:11pm", "3:15",
// "3:15:20", "100:02:03", "3:15:20 PM", "three fifteen", "3 PM", "3:15 p.m.",
// "3:15–4:30", "3:15-4:30", "3:15,4:30", "3:15:20-4:30:40", "3:15:20,4:30:40")
// from separator-corrupted or newline-split forms ("3; 11pm", "3 00 PM",
// "3 15 20", "3:15 20", "3 15:20", "3;15;20", "three\nfifteen", "3\npm",
// "3 15–4 30", "3:15-4 30", "3 15,4 30") without making arbitrary prose colons
// or line breaks material and without relaxing comma grouping.
type clockTag uint8

const (
	clockTagNone           clockTag = iota
	clockTagHour                    // hour of HH:MM or spoken "three fifteen"
	clockTagMin                     // minute of HH:MM or spoken "three fifteen"
	clockTagMinAndHour              // compact comma bridge "MM,HH" (or "SS,HH") where both endpoints are intact
	clockTagMinMeridiem             // joined minute+meridiem of HH:MMpm / HH:MMp.m.
	clockTagMeridiem                // separate meridiem after HH:MM ("3:15 PM", "three fifteen p.m.")
	clockTagHourOnly                // hour of "3 PM" / "three p.m."
	clockTagHourMeridiem            // meridiem of "3 PM" / "three p.m."
	clockTagHMSHour                 // hour of 3-part H+:MM:SS timestamp/duration
	clockTagHMSMin                  // minute of 3-part H+:MM:SS timestamp/duration
	clockTagHMSSec                  // second of 3-part H+:MM:SS timestamp/duration
	clockTagHMSSecAndHour           // compact comma bridge "SS,H+" (or "MM,H+") where both endpoints are intact
	clockTagHMSSecMeridiem          // joined second+meridiem of H+:MM:SSpm / H+:MM:SSp.m.
	clockTagHMSMeridiem             // separate meridiem after H+:MM:SS ("3:15:20 PM", "3:15:05 p.m.")
)

type exactToken struct {
	text string
	tag  clockTag
}

type exactRawToken struct {
	text  string
	seg   int
	start int
	end   int
}

type exactFoldedToken struct {
	text       string
	seg        int
	start      int
	end        int
	spokenNum  bool
	spokenVal  int
	hadHundred bool
	tag        clockTag
}

// VerifyExactTranscript requires the provider-reported transcript of
// synthesized audio to equal the approved text token for token. Case,
// whitespace, harmless punctuation and spoken-number forms are normalized, but
// material symbols are never dropped: a sign, percent, plus, currency or any
// other symbol is a token of its own, with spoken forms folded only within
// intact local spans (no punctuation or line breaks between trigger and
// operand) in unambiguous numeric contexts (unary signed numbers/amounts/
// percentages, single-bound currency amounts, numeric postfixes for percent/
// factorial, and the narrow "C++" pin) so prose words ("negative", "minus",
// "plus", "dollar"/"dollars", "percent", "factorial") stay literal. Spoken
// number compounds only fold across horizontal whitespace or a single hyphen
// in narrow numeric-compound grammar, and intact clock/meridiem expressions
// carry position-specific structure tags. An approved text that needs a symbol
// the transcript does not carry (as the symbol or its spoken form) is
// rejected, so "-5" is never confused with "5", "5%" with "5" or "C++" with
// "C". Unlike VerifyTranscript it allows no omissions, insertions, swaps or
// reordering, and unlike VerifyOfferTranscript it does not apply the density
// policy: the approved text is already authorized, the question is only
// whether the provider said all of it. Any reason other than VerifyOK means
// the audio must be withheld.
func VerifyExactTranscript(approved, transcript string) VerifyReason {
	got := exactVerifyTaggedTokens(transcript)
	if len(got) == 0 {
		return VerifyMissing
	}
	want := exactVerifyTaggedTokens(approved)
	if len(want) == 0 {
		return VerifyMismatch
	}
	if slices.Equal(want, got) {
		return VerifyOK
	}
	if len(got) < len(want) && isExactTokenSubsequence(got, want) {
		return VerifyPartial
	}
	return VerifyMismatch
}

func isExactTokenSubsequence(needle, haystack []exactToken) bool {
	i := 0
	for _, h := range haystack {
		if i < len(needle) && needle[i] == h {
			i++
		}
	}
	return i == len(needle)
}

// exactTokens tokenizes like tokenize but keeps material symbols as tokens.
// VerifyTranscript and ClassifyMismatch use this helper for unit/timezone
// binding; VerifyExactTranscript uses exactVerifyTaggedTokens so exact-verifier
// hardening stays isolated from ordinary VerifyTranscript normalization.
func exactTokens(s string) []string {
	toks := exactTokensInternal(s, false)
	out := make([]string, len(toks))
	for i, t := range toks {
		out[i] = t.text
	}
	return out
}

// exactVerifyTokens projects exactVerifyTaggedTokens to token text strings for
// tests inspecting hardened token text without clock tags.
func exactVerifyTokens(s string) []string {
	toks := exactVerifyTaggedTokens(s)
	out := make([]string, len(toks))
	for i, t := range toks {
		out[i] = t.text
	}
	return out
}

// exactVerifyTaggedTokens tokenizes for VerifyExactTranscript, preserving a
// normalized ASCII apostrophe for apostropheHomographWords, keeping commas
// inside malformed digit groupings while still stripping valid ASCII thousands
// commas (^[1-9]\d{0,2}(,\d{3})+(\.\d+)?$), restricting symbol-word folding to
// intact local spans in unambiguous numeric contexts (plus the narrow "C++"
// pin) so prose words stay literal and currency binds once to its original
// amount, refusing to fold spoken number compounds across newlines or
// non-hyphen punctuation, and tagging intact clock/meridiem structures at each
// position (including compact range and list endpoints).
func exactVerifyTaggedTokens(s string) []exactToken {
	return exactTokensInternal(s, true)
}

func exactTokensInternal(s string, harden bool) []exactToken {
	rs := []rune(strings.ToLower(stripPrivate(s)))
	isWord := func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }
	initCap := len(rs) / 4
	var raw []string
	var rawH []exactRawToken
	if harden {
		rawH = make([]exactRawToken, 0, initCap)
	} else {
		raw = make([]string, 0, initCap)
	}
	segID := 0
	var cur []rune
	var curApos []rune
	curStart := -1
	appendRaw := func(tok string, start, end int) {
		if harden {
			rawH = append(rawH, exactRawToken{text: tok, seg: segID, start: start, end: end})
		} else {
			raw = append(raw, tok)
		}
	}
	flush := func(end int) {
		if len(cur) > 0 {
			tok := string(cur)
			if harden && len(curApos) != len(cur) && apostropheHomographWords[tok] {
				tok = string(curApos)
			}
			appendRaw(tok, curStart, end)
			cur = cur[:0]
			curApos = curApos[:0]
			curStart = -1
		}
	}
	// Cache the last validated maximal numeric span and multi-comma run so
	// long comma-grouped numbers and repeated comma runs stay O(n) total time.
	validSpanEnd := -1
	validSpanOK := false
	commaRunEnd := -1
	commaRunBetweenDigits := false
	nRS := len(rs)
	for i, r := range rs {
		var prev, next rune
		if i > 0 {
			prev = rs[i-1]
		}
		if i+1 < nRS {
			next = rs[i+1]
		}
		switch {
		case isWord(r):
			if len(cur) == 0 {
				curStart = i
			}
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
				flush(i)
				segID++
			}
		case r == '.' && unicode.IsDigit(prev) && unicode.IsDigit(next):
			cur = append(cur, r) // decimals stay whole
			if harden {
				curApos = append(curApos, r)
			}
		case r == '.' && !isWord(prev) && unicode.IsDigit(next) && (!harden || !isProseEllipsisDot(rs, i)):
			flush(i)
			curStart = i
			cur = append(cur, r) // leading decimal: ".5" stays whole; prose ellipsis "Wait...1,000" flushes
			if harden {
				curApos = append(curApos, r)
			}
		case r == '!' && bangIsOperator(rs, i):
			flush(i)
			if harden && unicode.IsDigit(prev) && next != '=' {
				appendRaw("!fact", i, i+1)
			} else {
				appendRaw("!", i, i+1) // "!=", prefix negation and "3!" are operators, not emphasis
			}
		case r == '-' && unicode.IsLetter(prev) && unicode.IsLetter(next):
			flush(i) // "well-known" reads as two words; narrow numeric compounds stay in-span
			if harden && !isSingleHyphenNumericCompound(rs, i) {
				segID++
			}
		case unicode.IsSpace(r) || isExactHarmlessPunct(r):
			flush(i)
			if harden && !isHorizontalSpace(r) {
				segID++
			}
		default:
			flush(i)
			appendRaw(string(r), i, i+1) // a material symbol is its own token
		}
	}
	flush(len(rs))

	if harden {
		folded := foldExactNumbers(rawH, rs)
		tagExactClocks(folded, rs)
		out := make([]exactToken, 0, len(folded))
		for start := 0; start < len(folded); {
			end := start + 1
			for end < len(folded) && folded[end].seg == folded[start].seg {
				end++
			}
			for i := start; i < end; i++ {
				if strings.HasPrefix(folded[i].text, ".") {
					folded[i].text = "0" + folded[i].text // ".5" and "0.5" are the same number
				}
			}
			out = appendHardenedSegment(out, folded[start:end])
			start = end
		}
		return out
	}

	folded := foldNumbers(raw)
	out := make([]exactToken, 0, len(folded))
	for _, t := range folded {
		out = append(out, exactToken{text: normalizeExactSymbolToken(t)})
	}
	// "$5" and "5 dollars" are the same amount: put the currency after the number.
	for i := 0; i+1 < len(out); i++ {
		if out[i].text == "$" && isNumberToken(out[i+1].text) {
			out[i], out[i+1] = out[i+1], out[i]
			i++
		}
	}
	return out
}

func isExactHarmlessPunct(r rune) bool {
	switch r {
	case '.', ',', ';', ':', '!', '?', '"', '\'', '(', ')', '[', ']', '{', '}',
		'\u2026', '\u2013', '\u2014', '\u201c', '\u201d', '\u2018', '\u2019', '`':
		return true
	}
	return false
}

func normalizeExactSymbolToken(t string) string {
	if strings.HasPrefix(t, ".") {
		t = "0" + t // ".5" and "0.5" are the same number
	}
	switch t {
	case "minus", "negative":
		return "-"
	case "percent":
		return "%"
	case "plus":
		return "+"
	case "factorial":
		return "!"
	case "dollar", "dollars":
		return "$"
	default:
		return t
	}
}

// isSingleHyphenNumericCompound reports whether the '-' at rs[i] joins a
// narrow single-hyphen spoken numeric compound matching foldExactNumbers'
// compound grammar (twenty..ninety '-' one..nine, or zero..nineteen '-'
// "hundred") with no intra-word apostrophe or dot attached to either side.
// Keeping only this grammar inside the same intact local span lets
// "twenty-five" and "three-hundred" fold before symbol/segment boundaries
// (including signed and currency contexts) while preserving hyphen boundaries
// on all other compounds (e.g. "C-plus-plus", "minus-twenty-five",
// "minus-three-hundred", "twenty-five-percent", "three-hundred-dollars").
func isSingleHyphenNumericCompound(rs []rune, i int) bool {
	// Longest onesWords entry ("seventeen") is 9 runes; longest tensWords entry
	// ("seventy") is 7 runes. Longest right-hand entry ("hundred") is 7 runes;
	// longest 1..9 word ("three"/"seven"/"eight") is 5 runes.
	leftStart := i
	for leftStart > 0 && (unicode.IsLetter(rs[leftStart-1]) || unicode.IsDigit(rs[leftStart-1])) {
		leftStart--
		if i-leftStart > 9 {
			return false
		}
	}
	if leftStart == i {
		return false
	}
	if leftStart >= 2 && (rs[leftStart-1] == '\'' || rs[leftStart-1] == '\u2019' || rs[leftStart-1] == '.') && unicode.IsLetter(rs[leftStart-2]) {
		return false
	}
	rightEnd := i + 1
	for rightEnd < len(rs) && (unicode.IsLetter(rs[rightEnd]) || unicode.IsDigit(rs[rightEnd])) {
		rightEnd++
		if rightEnd-(i+1) > 7 {
			return false
		}
	}
	if rightEnd == i+1 {
		return false
	}
	if rightEnd+1 < len(rs) && (rs[rightEnd] == '\'' || rs[rightEnd] == '\u2019' || rs[rightEnd] == '.') && unicode.IsLetter(rs[rightEnd+1]) {
		return false
	}
	left := string(rs[leftStart:i])
	right := string(rs[i+1 : rightEnd])
	if _, ok := tensWords[left]; ok {
		u, ok := onesWords[right]
		return ok && u >= 1 && u <= 9
	}
	if _, ok := onesWords[left]; ok {
		return right == "hundred"
	}
	return false
}

// appendHardenedSegment folds symbol words and their symbolic counterparts
// symmetrically within a single intact local span (no intervening punctuation
// or line breaks). Bound forms use internal tokens ("-sgn", "+sgn", "$amt",
// "%unit", "!fact", "+cpp") that raw tokenization cannot emit, so unbound
// symbols or words separated by punctuation never collide with bound forms and
// currency binds once to its original amount without migrating to a later
// number. Position-specific clock tags from tagExactClocks are preserved and
// prevent clock endpoints/meridiems from participating in unary/unit symbol
// folding (for example, a range hyphen in "3:15 PM-4:30 PM").
func appendHardenedSegment(out []exactToken, seg []exactFoldedToken) []exactToken {
	segStart := len(out)
	prevOutIsPureNumber := func() bool {
		if len(out) <= segStart {
			return false
		}
		prev := out[len(out)-1]
		return prev.tag == clockTagNone && isPureNumberToken(prev.text)
	}
	for i := 0; i < len(seg); i++ {
		t := seg[i].text
		tag := seg[i].tag
		switch t {
		case "-", "minus", "negative":
			if isSignedNumericStart(seg, i) {
				t = "-sgn"
			}
		case "+", "plus":
			if isCPPPlusPlus(seg, i) {
				out = append(out, exactToken{text: "+cpp"}, exactToken{text: "+cpp"})
				i++
				continue
			}
			if isSignedNumericStart(seg, i) {
				t = "+sgn"
			}
		case "%", "percent":
			if prevOutIsPureNumber() {
				t = "%unit"
			}
		case "factorial":
			if prevOutIsPureNumber() {
				t = "!fact"
			}
		case "$":
			if i+1 < len(seg) && seg[i+1].tag == clockTagNone && isPureNumberToken(seg[i+1].text) {
				out = append(out, exactToken{text: seg[i+1].text}, exactToken{text: "$amt"})
				i++
				continue
			}
		case "dollar", "dollars":
			if prevOutIsPureNumber() {
				t = "$amt"
			}
		}
		out = append(out, exactToken{text: t, tag: tag})
	}
	return out
}

// isSignedNumericStart reports whether seg[i] ("-", "+", "minus", "negative",
// or "plus") introduces an unambiguous unary signed numeric value within its
// intact local span such as "-5", "+3.2", "-5%", "+5%", "-$12", or "+$5".
// Binary/range forms preceded in the same span by a number, clock meridiem, or
// numeric postfix ("5 minus 10", "5% minus 3%", "5 dollars minus 3 dollars",
// "3! - 1", "3:15 PM-4:30 PM") and stacked signs ("minus -5", "minus minus 5")
// are excluded. Prefix logical-not ("!-1") is allowed so dropping "!" remains
// VerifyPartial.
func isSignedNumericStart(seg []exactFoldedToken, i int) bool {
	if i > 0 {
		prev := seg[i-1]
		if prev.tag != clockTagNone || isNumberToken(prev.text) {
			return false
		}
		switch prev.text {
		case "%", "$", "!fact", "-", "+",
			"percent", "dollar", "dollars", "factorial",
			"minus", "negative", "plus":
			return false
		}
	}
	if i+1 < len(seg) && seg[i+1].tag == clockTagNone && isPureNumberToken(seg[i+1].text) {
		return true
	}
	if i+2 < len(seg) && seg[i+1].text == "$" && seg[i+2].tag == clockTagNone && isPureNumberToken(seg[i+2].text) {
		return true
	}
	return false
}

// isCPPPlusPlus reports whether seg[i] begins the committed "C++" / "C plus
// plus" alias within an intact local span (token "c" immediately followed by
// either two "+" tokens or two "plus" tokens, not followed by another "+" or
// "plus").
func isCPPPlusPlus(seg []exactFoldedToken, i int) bool {
	if i == 0 || seg[i-1].text != "c" || i+1 >= len(seg) {
		return false
	}
	if !((seg[i].text == "plus" && seg[i+1].text == "plus") || (seg[i].text == "+" && seg[i+1].text == "+")) {
		return false
	}
	if i+2 < len(seg) && (seg[i+2].text == "plus" || seg[i+2].text == "+") {
		return false
	}
	return true
}

// foldExactNumbers performs the same tens+ones and ones+"hundred" folding as
// foldNumbers, but only combines adjacent spoken number words when their raw
// spellings are contiguous and separated by a valid compound number gap
// (horizontal whitespace or a single hyphen — never line breaks or other
// punctuation such as "three\nhundred", "three, hundred", "three. hundred",
// "three; hundred", or "three: hundred"). Runs in O(n) time.
func foldExactNumbers(raw []exactRawToken, rs []rune) []exactFoldedToken {
	out := make([]exactFoldedToken, 0, len(raw))
	for i := 0; i < len(raw); i++ {
		rt := raw[i]
		w := rt.text
		if len(w) >= 3 && len(w) <= 9 && w[0] >= 'a' && w[0] <= 'z' {
			if len(w) >= 5 && len(w) <= 7 {
				if n, ok := tensWords[w]; ok && hasContiguousRawSpelling(rs, rt.start, rt.end, w) {
					start := rt.start
					end := rt.end
					if i+1 < len(raw) && raw[i+1].seg == rt.seg {
						nxt := raw[i+1]
						if u, ok := onesWords[nxt.text]; ok && u >= 1 && u <= 9 &&
							isValidCompoundNumberGap(rs, rt.end, nxt.start) &&
							hasContiguousRawSpelling(rs, nxt.start, nxt.end, nxt.text) {
							n += u
							end = nxt.end
							i++
						}
					}
					out = append(out, exactFoldedToken{
						text:      strconv.Itoa(n),
						seg:       rt.seg,
						start:     start,
						end:       end,
						spokenNum: true,
						spokenVal: n,
					})
					continue
				}
			}
			if n, ok := onesWords[w]; ok && hasContiguousRawSpelling(rs, rt.start, rt.end, w) {
				start := rt.start
				end := rt.end
				hadHundred := false
				if i+1 < len(raw) && raw[i+1].seg == rt.seg && raw[i+1].text == "hundred" {
					nxt := raw[i+1]
					if isValidCompoundNumberGap(rs, rt.end, nxt.start) &&
						hasContiguousRawSpelling(rs, nxt.start, nxt.end, "hundred") {
						n *= 100
						end = nxt.end
						hadHundred = true
						i++
					}
				}
				out = append(out, exactFoldedToken{
					text:       strconv.Itoa(n),
					seg:        rt.seg,
					start:      start,
					end:        end,
					spokenNum:  true,
					spokenVal:  n,
					hadHundred: hadHundred,
				})
				continue
			}
		}
		out = append(out, exactFoldedToken{
			text:  w,
			seg:   rt.seg,
			start: rt.start,
			end:   rt.end,
		})
	}
	return out
}

func isCompactRangeDash(r rune) bool {
	return r == '-' || r == '\u2013' || r == '\u2014'
}

// endsWithClockMeridiem reports whether rs[:end] ends with an uncorrupted
// meridiem suffix ("am", "pm", "a.m.", "p.m.") preceded by either horizontal
// whitespace (e.g. "3:15 PM-4:30 PM") or 1-2 ASCII digits not preceded by a
// letter or digit (e.g. "3:15pm-4:30pm", "3:15p.m.-4:30p.m."). Runs in O(1)
// time.
func endsWithClockMeridiem(rs []rune, end int) bool {
	var mStart int
	if end >= 4 && rs[end-1] == '.' && rs[end-2] == 'm' && rs[end-3] == '.' &&
		(rs[end-4] == 'a' || rs[end-4] == 'p') {
		mStart = end - 4
	} else if end >= 2 && rs[end-1] == 'm' && (rs[end-2] == 'a' || rs[end-2] == 'p') {
		mStart = end - 2
	} else {
		return false
	}
	if mStart <= 0 {
		return false
	}
	if isHorizontalSpace(rs[mStart-1]) {
		return true
	}
	if rs[mStart-1] >= '0' && rs[mStart-1] <= '9' {
		dStart := mStart - 1
		if dStart > 0 && rs[dStart-1] >= '0' && rs[dStart-1] <= '9' {
			dStart--
		}
		return dStart == 0 || (!unicode.IsLetter(rs[dStart-1]) && !unicode.IsDigit(rs[dStart-1]))
	}
	return false
}

// startsWithCompactClockHour reports whether rs[pos:] begins with a 1-2 ASCII
// digit hour (0..23) immediately followed by end-of-text, ':', horizontal
// whitespace, or a meridiem suffix ("am", "pm", "a.m.", "p.m."). Rejects
// identifier tails like "3:15-foo", "3:15-4x", "3:15-99:30", and "3:15-12345".
// Runs in O(1) time.
func startsWithCompactClockHour(rs []rune, pos int) bool {
	if pos >= len(rs) || rs[pos] < '0' || rs[pos] > '9' {
		return false
	}
	dEnd := pos + 1
	if dEnd < len(rs) && rs[dEnd] >= '0' && rs[dEnd] <= '9' {
		dEnd++
	}
	if _, ok := parseASCIIBoundedInt(rs, pos, dEnd, 1, 2, 0, 23); !ok {
		return false
	}
	if dEnd == len(rs) || rs[dEnd] == ':' || isHorizontalSpace(rs[dEnd]) {
		return true
	}
	// Allow joined meridiem endpoint such as "3:15-4pm" or "3:15-4p.m.".
	if dEnd+4 <= len(rs) && (rs[dEnd] == 'a' || rs[dEnd] == 'p') &&
		rs[dEnd+1] == '.' && rs[dEnd+2] == 'm' && rs[dEnd+3] == '.' {
		return dEnd+4 == len(rs) || (!unicode.IsLetter(rs[dEnd+4]) && !unicode.IsDigit(rs[dEnd+4]))
	}
	if dEnd+2 <= len(rs) && (rs[dEnd] == 'a' || rs[dEnd] == 'p') && rs[dEnd+1] == 'm' {
		return dEnd+2 == len(rs) || (!unicode.IsLetter(rs[dEnd+2]) && !unicode.IsDigit(rs[dEnd+2]))
	}
	return false
}

// hasExactClockLeftBoundary reports whether a clock starting at rs[start] has
// a standalone left boundary or sits immediately after a compact range/list
// separator ('-', '–', '—' after 1-2 digits or a meridiem, or ',' after a
// meridiem). Rejects unary signs ("-3:15") and identifier prefixes ("req-3:15",
// "v2-3:15"). Runs in O(1) time.
func hasExactClockLeftBoundary(rs []rune, start int) bool {
	if hasStandaloneTimeLeftBoundary(rs, start) {
		return true
	}
	if start < 2 {
		return false
	}
	sep := rs[start-1]
	if !isCompactRangeDash(sep) && sep != ',' {
		return false
	}
	prevEnd := start - 1
	if isCompactRangeDash(sep) && rs[prevEnd-1] >= '0' && rs[prevEnd-1] <= '9' {
		dStart := prevEnd - 1
		if dStart > 0 && rs[dStart-1] >= '0' && rs[dStart-1] <= '9' {
			dStart--
		}
		return dStart == 0 || (!unicode.IsLetter(rs[dStart-1]) && !unicode.IsDigit(rs[dStart-1]))
	}
	return endsWithClockMeridiem(rs, prevEnd)
}

// hasExactClockRightBoundary reports whether a clock ending at rs[end] has a
// standalone right boundary or sits immediately before a compact range/list
// separator ('-', '–', '—', or ',' after a meridiem) followed by a compact
// clock hour. Rejects "3:15:20", "3:15-foo", "3:15-v2", and "3:15-12345".
// Runs in O(1) time.
func hasExactClockRightBoundary(rs []rune, end int) bool {
	if end >= len(rs) || unicode.IsSpace(rs[end]) {
		return true
	}
	sep := rs[end]
	if (isCompactRangeDash(sep) || (sep == ',' && endsWithClockMeridiem(rs, end))) &&
		startsWithCompactClockHour(rs, end+1) {
		return true
	}
	return hasStandaloneTimeRightBoundary(rs, end)
}

// isASCIIAllDigitRunes reports whether rs[start:end] is a non-empty run of ASCII
// digits ('0'..'9') without parsing into a fixed-width integer (avoiding
// overflow on arbitrarily long duration hour strings).
func isASCIIAllDigitRunes(rs []rune, start, end int) bool {
	if start < 0 || end <= start || end > len(rs) {
		return false
	}
	for i := start; i < end; i++ {
		if rs[i] < '0' || rs[i] > '9' {
			return false
		}
	}
	return true
}

// isExactClock12HourSpan reports whether rs[start:end] is a 1-2 ASCII digit
// 12-hour value (1..12). Strings longer than 2 runes fail in O(1) without
// integer parsing.
func isExactClock12HourSpan(rs []rune, start, end int) bool {
	_, ok := parseASCIIBoundedInt(rs, start, end, 1, 2, 1, 12)
	return ok
}

// startsWithCompactHMS reports whether rs[pos:] begins with an intact
// H+:MM:SS span (1+ ASCII digits, ':', 2-digit 00..59, ':', 2-digit 00..59).
// Because it is only called immediately after a compact range/list separator
// following a validated H+:MM:SS endpoint, each digit run is scanned at most
// once, keeping total work O(n).
func startsWithCompactHMS(rs []rune, pos int) bool {
	if pos >= len(rs) || rs[pos] < '0' || rs[pos] > '9' {
		return false
	}
	hEnd := pos
	for hEnd < len(rs) && rs[hEnd] >= '0' && rs[hEnd] <= '9' {
		hEnd++
	}
	if hEnd+6 > len(rs) || rs[hEnd] != ':' || rs[hEnd+3] != ':' {
		return false
	}
	if _, ok := parseASCIIBoundedInt(rs, hEnd+1, hEnd+3, 2, 2, 0, 59); !ok {
		return false
	}
	if _, ok := parseASCIIBoundedInt(rs, hEnd+4, hEnd+6, 2, 2, 0, 59); !ok {
		return false
	}
	return true
}

// hasExactHMSRightBoundary reports whether a 3-part H+:MM:SS ending at rs[end]
// has a standalone right boundary or sits immediately before a compact
// range/list separator ('-', '–', '—', or ',' after a meridiem) followed by
// a compact clock hour or another H+:MM:SS span. Rejects 4-part colon tuples
// ("1:02:03:04") and identifier/numeric tails ("3:15:20-foo", "3:15:20-12345").
func hasExactHMSRightBoundary(rs []rune, end int) bool {
	if end >= len(rs) || unicode.IsSpace(rs[end]) {
		return true
	}
	sep := rs[end]
	if (isCompactRangeDash(sep) || (sep == ',' && endsWithClockMeridiem(rs, end))) &&
		(startsWithCompactClockHour(rs, end+1) || startsWithCompactHMS(rs, end+1)) {
		return true
	}
	return hasStandaloneTimeRightBoundary(rs, end)
}

// parseExactMeridiemSuffix checks whether rs[start:end] (with required trailing
// '.' at rs[end] for "a.m." / "p.m.") is a clean meridiem spelling followed by
// a valid exact clock (or H+:MM:SS when allowHMSRange is true) right boundary.
func parseExactMeridiemSuffix(rs []rune, start, end int, allowHMSRange bool) (period string, meridiemEnd int, ok bool) {
	if start < 0 || end <= start || end > len(rs) {
		return "", 0, false
	}
	switch end - start {
	case 2:
		if rs[start] == 'a' && rs[start+1] == 'm' {
			period = "am"
			meridiemEnd = end
		} else if rs[start] == 'p' && rs[start+1] == 'm' {
			period = "pm"
			meridiemEnd = end
		} else {
			return "", 0, false
		}
	case 3:
		if rs[start+1] != '.' || rs[start+2] != 'm' || end >= len(rs) || rs[end] != '.' {
			return "", 0, false
		}
		switch rs[start] {
		case 'a':
			period = "am"
		case 'p':
			period = "pm"
		default:
			return "", 0, false
		}
		meridiemEnd = end + 1
	default:
		return "", 0, false
	}
	if allowHMSRange {
		if !hasExactHMSRightBoundary(rs, meridiemEnd) {
			return "", 0, false
		}
	} else if !hasExactClockRightBoundary(rs, meridiemEnd) {
		return "", 0, false
	}
	return period, meridiemEnd, true
}

// parseExactJoinedMeridiemToken splits a raw joined minute/second+meridiem
// token such as "15pm" or "20p.m." when followed by a valid exact right
// boundary.
func parseExactJoinedMeridiemToken(rs []rune, start, end int, allowHMSRange bool) (digitEnd int, ok bool) {
	if start < 0 || end <= start || end > len(rs) {
		return 0, false
	}
	dEnd := start
	for dEnd < end && rs[dEnd] >= '0' && rs[dEnd] <= '9' {
		dEnd++
	}
	dLen := dEnd - start
	if dLen < 1 || dLen > 2 || dEnd >= end {
		return 0, false
	}
	if _, _, ok := parseExactMeridiemSuffix(rs, dEnd, end, allowHMSRange); !ok {
		return 0, false
	}
	return dEnd, true
}

// parseCompactHMSCommaBridge reports whether rs[start:end] is a single-comma
// digit bridge "<SS>,<H+>" produced by preserving malformed comma grouping
// between two compact endpoints (e.g. "20,4" inside "3:15:20,4:30:40" or
// "03,100" inside "1:02:03,100:04:05"), where <SS> is a 2-digit 00..59 value
// and <H+> is 1+ ASCII digits without fixed-width integer overflow.
func parseCompactHMSCommaBridge(rs []rune, start, end int) (hourStart int, hour12 bool, ok bool) {
	if end-start < 4 || rs[start+2] != ',' {
		return 0, false, false
	}
	if _, okS := parseASCIIBoundedInt(rs, start, start+2, 2, 2, 0, 59); !okS {
		return 0, false, false
	}
	hStart := start + 3
	if !isASCIIAllDigitRunes(rs, hStart, end) {
		return 0, false, false
	}
	return hStart, isExactClock12HourSpan(rs, hStart, end), true
}

// parseCompactClockCommaBridge reports whether rs[start:end] is a single-comma
// digit bridge "<MM>,<HH>" produced by preserving malformed comma grouping
// between two compact clock endpoints (e.g. "15,4" inside "3:15,4:30",
// "3:15,4 30", or "3 15,4:30"), where <MM> is a 2-digit minute (00..59) and
// <HH> is a 1-2 digit hour (0..23). Runs in O(1) time without relaxing comma
// grouping.
func parseCompactClockCommaBridge(rs []rune, start, end int) (hourStart int, hour12 bool, ok bool) {
	n := end - start
	if n != 4 && n != 5 {
		return 0, false, false
	}
	if rs[start+2] != ',' {
		return 0, false, false
	}
	if _, okM := parseASCIIBoundedInt(rs, start, start+2, 2, 2, 0, 59); !okM {
		return 0, false, false
	}
	hStart := start + 3
	h, okH := parseASCIIBoundedInt(rs, hStart, end, 1, 2, 0, 23)
	if !okH {
		return 0, false, false
	}
	return hStart, h >= 1 && h <= 12, true
}

// tagExactClocks marks intact clock and hour+meridiem structures at each token
// position in a single O(n) left-to-right pass:
//   - Digit clock with joined meridiem: "3:11pm", "3:11p.m.", "(3:10pm)", "3:15pm-4:30pm"
//   - Digit clock with tight colon: "3:15", "14:30", "3:00 PM", "3:15 p.m.",
//     and compact range/list endpoints ("3:15–4:30", "3:15-4:30", "3:15,4:30")
//   - Faithful spoken clock: "three fifteen", "three fifteen PM", "three fifteen p.m."
//   - Hour-only meridiem: "3 PM", "3 p.m.", "three PM", "three p.m."
//
// Corrupted separators ("3; 11pm", "3, 10pm", "3 00 PM", "3: 11pm", "3. 11pm",
// "(3) 10pm", "3\n11pm", "three\nfifteen", "3\npm", "3 15–4 30", "3:15-4 30",
// "3 15,4 30") fail the raw gap/boundary checks and remain untagged at the
// corrupted endpoint, so VerifyExactTranscript rejects them symmetrically at
// every position (including repeated, moved, swapped, adjacent, and compact
// range/list clocks).
func tagExactClocks(folded []exactFoldedToken, rs []rune) {
	hasStandaloneMeridiemAfter := func(prevEnd int, idx int, allowHMSRange bool) bool {
		if idx >= len(folded) {
			return false
		}
		if folded[idx].text != "am" && folded[idx].text != "pm" {
			return false
		}
		if !isHorizontalSpaceRange(rs, prevEnd, folded[idx].start) {
			return false
		}
		period, _, ok := parseExactMeridiemSuffix(rs, folded[idx].start, folded[idx].end, allowHMSRange)
		return ok && period == folded[idx].text
	}

	markHourTag := func(idx int) {
		if folded[idx].tag == clockTagMin || folded[idx].tag == clockTagHMSSec {
			folded[idx].tag = clockTagMinAndHour
		} else {
			folded[idx].tag = clockTagHour
		}
	}

	markHMSHourTag := func(idx int) {
		if folded[idx].tag == clockTagHMSSec || folded[idx].tag == clockTagMin {
			folded[idx].tag = clockTagHMSSecAndHour
		} else {
			folded[idx].tag = clockTagHMSHour
		}
	}

	for i := 0; i < len(folded); {
		// 0. 3-part H+:MM:SS timestamp/duration with two tight colons, evaluated
		// ahead of 2-part HH:MM so both colons are protected uniformly with or
		// without trailing meridiem and seconds are never interpreted as an hour.
		if i+2 < len(folded) &&
			!folded[i].spokenNum && !folded[i+1].spokenNum && !folded[i+2].spokenNum &&
			folded[i].end+1 == folded[i+1].start && rs[folded[i].end] == ':' &&
			folded[i+1].end+1 == folded[i+2].start && rs[folded[i+1].end] == ':' {
			hStart := folded[i].start
			hEnd := folded[i].end
			hourOK := false
			hour12 := false
			if _, b12, okB := parseCompactHMSCommaBridge(rs, hStart, hEnd); okB {
				hourOK = true
				hour12 = b12
			} else if hasExactClockLeftBoundary(rs, hStart) && isASCIIAllDigitRunes(rs, hStart, hEnd) {
				hourOK = true
				hour12 = isExactClock12HourSpan(rs, hStart, hEnd)
			}

			if hourOK && isValidClockMinuteSpan(rs, folded[i+1].start, folded[i+1].end) {
				// 0a. Joined second+meridiem: "3:15:20pm", "3:15:05p.m.", "3:15:20pm-4:30:40pm",
				// and non-12h hours ("0:30:40pm", "13:30:40pm", "25:30:40pm", "100:30:40pm",
				// "0001:30:40p.m."). Do not gate on hour12 so an attached meridiem never
				// erases H+:MM:SS numeric boundaries.
				if dEnd, ok := parseExactJoinedMeridiemToken(rs, folded[i+2].start, folded[i+2].end, true); ok &&
					isValidClockMinuteSpan(rs, folded[i+2].start, dEnd) {
					markHMSHourTag(i)
					folded[i+1].tag = clockTagHMSMin
					folded[i+2].tag = clockTagHMSSecMeridiem
					i += 3
					continue
				}
				// 0b. Second is the left half of a compact comma bridge ("3:15:20,4..." -> "20,4"):
				// advance by 2 so the next iteration evaluates the bridge's right half.
				if _, _, okB := parseCompactHMSCommaBridge(rs, folded[i+2].start, folded[i+2].end); okB {
					markHMSHourTag(i)
					folded[i+1].tag = clockTagHMSMin
					folded[i+2].tag = clockTagHMSSec
					i += 2
					continue
				}
				// 0c. Plain 2-digit second with optional separate meridiem.
				if hasExactHMSRightBoundary(rs, folded[i+2].end) &&
					isValidClockMinuteSpan(rs, folded[i+2].start, folded[i+2].end) {
					markHMSHourTag(i)
					folded[i+1].tag = clockTagHMSMin
					folded[i+2].tag = clockTagHMSSec
					if hour12 && hasStandaloneMeridiemAfter(folded[i+2].end, i+3, true) {
						folded[i+3].tag = clockTagHMSMeridiem
						i += 4
						continue
					}
					i += 3
					continue
				}
			}
		}

		// 1 & 2. Digit clock with tight colon (standalone, compact range, or
		// compact comma-bridge endpoint):
		//   "3:11pm", "3:15", "14:30", "3:00 PM", "3:15–4:30", "3:15-4:30", "3:15,4:30"
		if i+1 < len(folded) && !folded[i].spokenNum && !folded[i+1].spokenNum &&
			folded[i].end+1 == folded[i+1].start && rs[folded[i].end] == ':' {
			hStart := folded[i].start
			hEnd := folded[i].end
			hourOK := false
			hour12 := false
			if bStart, b12, okB := parseCompactClockCommaBridge(rs, hStart, hEnd); okB {
				// Right half of a compact comma bridge ("15,4" before ":30").
				hourOK = true
				hour12 = b12
				_ = bStart
			} else if hasExactClockLeftBoundary(rs, hStart) {
				if h, okH := parseASCIIBoundedInt(rs, hStart, hEnd, 1, 2, 0, 23); okH {
					hourOK = true
					hour12 = h >= 1 && h <= 12
				}
			}

			if hourOK {
				// 1a. Joined minute+meridiem: "3:11pm", "3:11p.m.", "3:15pm-4:30pm", "3:15,4:30pm"
				if hour12 {
					if dEnd, ok := parseExactJoinedMeridiemToken(rs, folded[i+1].start, folded[i+1].end, false); ok &&
						isValidClockMinuteSpan(rs, folded[i+1].start, dEnd) {
						markHourTag(i)
						folded[i+1].tag = clockTagMinMeridiem
						i += 2
						continue
					}
				}
				// 1b. Minute is the left half of a compact comma bridge ("3:15,4..." -> "15,4"):
				// advance by 1 so the next iteration can evaluate the bridge's right half ("4:30").
				if _, _, okB := parseCompactClockCommaBridge(rs, folded[i+1].start, folded[i+1].end); okB {
					markHourTag(i)
					folded[i+1].tag = clockTagMin
					i++
					continue
				}
				// 2. Plain 2-digit minute with optional separate meridiem.
				if hasExactClockRightBoundary(rs, folded[i+1].end) {
					if _, okM := parseASCIIBoundedInt(rs, folded[i+1].start, folded[i+1].end, 2, 2, 0, 59); okM {
						markHourTag(i)
						folded[i+1].tag = clockTagMin
						if hour12 && hasStandaloneMeridiemAfter(folded[i+1].end, i+2, false) {
							folded[i+2].tag = clockTagMeridiem
							i += 3
							continue
						}
						i += 2
						continue
					}
				}
			}
		}

		// 3. Faithful spoken clock: "three fifteen", "three fifteen PM", "three thirty five"
		if i+1 < len(folded) &&
			folded[i].spokenNum && !folded[i].hadHundred &&
			folded[i].spokenVal >= 0 && folded[i].spokenVal <= 23 &&
			folded[i+1].spokenNum && !folded[i+1].hadHundred &&
			folded[i+1].spokenVal >= 10 && folded[i+1].spokenVal <= 59 &&
			hasStandaloneTimeLeftBoundary(rs, folded[i].start) &&
			isHorizontalSpaceRange(rs, folded[i].end, folded[i+1].start) &&
			hasStandaloneTimeRightBoundary(rs, folded[i+1].end) {
			folded[i].tag = clockTagHour
			folded[i+1].tag = clockTagMin
			if folded[i].spokenVal >= 1 && folded[i].spokenVal <= 12 &&
				hasStandaloneMeridiemAfter(folded[i+1].end, i+2, false) {
				folded[i+2].tag = clockTagMeridiem
				i += 3
				continue
			}
			i += 2
			continue
		}

		// 4. Hour-only meridiem: "3 PM", "3 p.m.", "three PM", "three p.m."
		if i+1 < len(folded) && (folded[i+1].text == "am" || folded[i+1].text == "pm") &&
			hasStandaloneTimeLeftBoundary(rs, folded[i].start) {
			hourOK := false
			if !folded[i].spokenNum {
				hourOK = isValidClockHourSpan(rs, folded[i].start, folded[i].end)
			} else if !folded[i].hadHundred && folded[i].spokenVal >= 1 && folded[i].spokenVal <= 12 {
				hourOK = true
			}
			if hourOK && hasStandaloneMeridiemAfter(folded[i].end, i+1, false) {
				folded[i].tag = clockTagHourOnly
				folded[i+1].tag = clockTagHourMeridiem
				i += 2
				continue
			}
		}

		i++
	}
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
