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

package ground

import (
	"strconv"
	"strings"
	"unicode"
)

var (
	onesWords = map[string]int{
		"zero": 0, "one": 1, "two": 2, "three": 3, "four": 4, "five": 5,
		"six": 6, "seven": 7, "eight": 8, "nine": 9, "ten": 10, "eleven": 11,
		"twelve": 12, "thirteen": 13, "fourteen": 14, "fifteen": 15,
		"sixteen": 16, "seventeen": 17, "eighteen": 18, "nineteen": 19,
	}
	tensWords = map[string]int{
		"twenty": 20, "thirty": 30, "forty": 40, "fifty": 50,
		"sixty": 60, "seventy": 70, "eighty": 80, "ninety": 90,
	}
)

var smartQuoteReplacer = strings.NewReplacer(
	"’", "'",
	"‘", "'",
	"“", "\"",
	"”", "\"",
)

func normalizeQuotes(s string) string {
	return smartQuoteReplacer.Replace(s)
}

// tokenize lowercases text, drops punctuation, keeps decimal numbers and clock
// times intact, folds internal apostrophes/abbreviations ("don't"->"dont",
// "p.m."->"pm"), and folds spoken number words into digits.
func tokenize(s string) []string {
	s = strings.ToLower(normalizeQuotes(s))
	var raw []string
	var cur []rune
	flush := func() {
		if len(cur) > 0 {
			raw = append(raw, string(cur))
			cur = cur[:0]
		}
	}
	rs := []rune(s)
	for i, r := range rs {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			cur = append(cur, r)
		case (r == '\'' || r == '.') && i > 0 && i+1 < len(rs) &&
			unicode.IsLetter(rs[i-1]) && unicode.IsLetter(rs[i+1]):
			// Fold "don't" -> "dont", "p.m." -> "pm", "a.m." -> "am".
		case r == ',' && betweenDigits(rs, i):
			if !isValidThousandsGrouping(rs, i) {
				// Preserve non-thousands comma numbers verbatim (e.g. "3,5")
				// so European decimals never fold into different amounts ("35").
				cur = append(cur, r)
			}
		case (r == '.' || r == ':') && i > 0 && i+1 < len(rs) &&
			unicode.IsDigit(rs[i-1]) && unicode.IsDigit(rs[i+1]):
			// Keep decimals ("3.5") and clock times ("3:15") whole.
			cur = append(cur, r)
		default:
			flush()
		}
	}
	flush()
	return normalizeNumbers(foldNumbers(raw))
}

// foldNumbers turns runs of spoken number words into digit tokens:
// "forty","seven" -> "47"; "two","hundred" -> "200"; "two","hundred","fifty" -> "250".
func foldNumbers(in []string) []string {
	out := make([]string, 0, len(in))
	for i := 0; i < len(in); i++ {
		w := in[i]
		if n, ok := tensWords[w]; ok {
			if i+1 < len(in) {
				if u, ok := onesWords[in[i+1]]; ok && u >= 1 && u <= 9 {
					n += u
					i++
				}
			}
			out = append(out, strconv.Itoa(n))
			continue
		}
		if n, ok := onesWords[w]; ok {
			if i+1 < len(in) && in[i+1] == "hundred" {
				n *= 100
				i++
				if i+1 < len(in) {
					if t, ok := tensWords[in[i+1]]; ok {
						n += t
						i++
						if i+1 < len(in) {
							if u, ok := onesWords[in[i+1]]; ok && u >= 1 && u <= 9 {
								n += u
								i++
							}
						}
					} else if u, ok := onesWords[in[i+1]]; ok && u >= 1 && u <= 19 {
						n += u
						i++
					}
				}
			} else if i+1 < len(in) && in[i+1] == "thousand" {
				n *= 1000
				i++
			}
			out = append(out, strconv.Itoa(n))
			continue
		}
		out = append(out, w)
	}
	return out
}

func normalizeNumbers(in []string) []string {
	out := make([]string, len(in))
	for i, t := range in {
		if isPureIntegerToken(t) {
			if trimmed := strings.TrimLeft(t, "0"); trimmed != "" {
				out[i] = trimmed
			} else {
				out[i] = "0"
			}
			continue
		}
		out[i] = t
	}
	return out
}

func isPureIntegerToken(t string) bool {
	if t == "" {
		return false
	}
	for _, r := range t {
		if !unicode.IsDigit(r) {
			return false
		}
	}
	return true
}

func isNumberToken(t string) bool {
	if t == "" {
		return false
	}
	hasDigit := false
	for _, r := range t {
		if unicode.IsDigit(r) {
			hasDigit = true
		} else if r != '.' && r != ',' {
			return false
		}
	}
	return hasDigit
}

// isValidThousandsGrouping reports whether the comma at rs[commaIdx] belongs
// to a valid ASCII thousands-grouped integer matching ^\d{1,3}(,\d{3})+$.
func isValidThousandsGrouping(rs []rune, commaIdx int) bool {
	start := commaIdx
	for start > 0 && (unicode.IsDigit(rs[start-1]) || rs[start-1] == ',') {
		start--
	}
	end := commaIdx
	for end+1 < len(rs) && (unicode.IsDigit(rs[end+1]) || rs[end+1] == ',') {
		end++
	}
	parts := strings.Split(string(rs[start:end+1]), ",")
	if len(parts) < 2 {
		return false
	}
	if len(parts[0]) < 1 || len(parts[0]) > 3 || !isPureIntegerToken(parts[0]) {
		return false
	}
	for _, p := range parts[1:] {
		if len(p) != 3 || !isPureIntegerToken(p) {
			return false
		}
	}
	return true
}

// tokenizeVerbatim produces case-aware tokens for closed-set near-verbatim
// comparison. Only provably non-material normalizations are applied:
//   - valid thousands grouping ("1,000" -> "1000")
//   - spoken number words ("twelve" -> "12")
//   - meridiem abbreviations ("p.m." -> "pm")
//   - negative contractions ("isn't" -> "is", "not")
//   - ordinary Title-Case prose words folded to lowercase, while ALL-CAPS
//     acronyms ("US"), single uppercase labels ("A"), camelCase, and
//     alphanumeric identifiers ("v2A") preserve exact case.
//
// Question marks ("?") are preserved as explicit tokens.
func tokenizeVerbatim(s string) []string {
	s = normalizeQuotes(s)
	var raw []string
	var cur []rune
	flush := func() {
		if len(cur) > 0 {
			raw = append(raw, normalizeVerbatimWord(string(cur)))
			cur = cur[:0]
		}
	}
	rs := []rune(s)
	for i, r := range rs {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			cur = append(cur, r)
		case r == '?':
			flush()
			raw = append(raw, "?")
		case (r == '\'' || r == '.') && betweenLetters(rs, i):
			// Fold "don't" -> "dont", "p.m." -> "pm", "a.m." -> "am".
		case r == ',' && betweenDigits(rs, i):
			if !isValidThousandsGrouping(rs, i) {
				cur = append(cur, r)
			}
		case (r == '.' || r == ':') && betweenDigits(rs, i):
			cur = append(cur, r)
		default:
			flush()
		}
	}
	flush()
	folded := normalizeNumbers(foldNumbers(raw))
	out := make([]string, 0, len(folded))
	for _, tok := range folded {
		if exp, ok := contractionExpansions[tok]; ok {
			out = append(out, exp...)
			continue
		}
		out = append(out, tok)
	}
	return out
}

func normalizeVerbatimWord(w string) string {
	rs := []rune(w)
	if len(rs) == 0 {
		return w
	}
	hasDigit := false
	upperCount := 0
	for _, r := range rs {
		if unicode.IsDigit(r) {
			hasDigit = true
		}
		if unicode.IsUpper(r) {
			upperCount++
		}
	}
	if upperCount == 0 {
		return w
	}
	// Preserve exact case on alphanumeric identifiers (e.g. "v2A", "P0").
	if hasDigit {
		return w
	}
	// Preserve single-letter uppercase labels ("option A", "plan B"), except "I".
	if len(rs) == 1 {
		if rs[0] == 'I' {
			return "i"
		}
		return w
	}
	// Preserve ALL-CAPS acronyms ("US", "IT", "PR") and internal-uppercase
	// identifiers (camelCase / PascalCase with multiple capitals).
	if upperCount > 1 || !unicode.IsUpper(rs[0]) {
		return w
	}
	// Ordinary Title-Case word (single leading capital, rest lowercase).
	return strings.ToLower(w)
}

// splitVerbatimClauses splits raw text into ordered clauses preserving
// meaningful punctuation ("?") and non-thousands comma numbers ("3,5").
func splitVerbatimClauses(raw string) [][]string {
	s := normalizeQuotes(raw)
	rs := []rune(s)
	var rawClauses []string
	var cur strings.Builder
	flush := func() {
		if part := strings.TrimSpace(cur.String()); part != "" {
			rawClauses = append(rawClauses, part)
		}
		cur.Reset()
	}

	for i, r := range rs {
		switch r {
		case '?':
			cur.WriteRune('?')
			flush()
			continue
		case ';', '!', '\n', '\r', '—', '–', '/':
			flush()
			continue
		case ',':
			if !betweenDigits(rs, i) {
				flush()
				continue
			}
		case '.':
			if !betweenDigits(rs, i) && !betweenLetters(rs, i) {
				flush()
				continue
			}
		case ':':
			if !betweenDigits(rs, i) {
				flush()
				continue
			}
		}
		cur.WriteRune(r)
	}
	flush()

	out := make([][]string, 0, len(rawClauses))
	for _, rc := range rawClauses {
		if toks := tokenizeVerbatim(rc); len(toks) > 0 {
			out = append(out, toks)
		}
	}
	return out
}

func isClockTimeToken(t string) bool {
	parts := strings.Split(t, ":")
	if len(parts) != 2 {
		return false
	}
	return isPureIntegerToken(parts[0]) && isPureIntegerToken(parts[1])
}

// isIdentifierToken matches alphanumeric codes with both letters and digits
// (e.g. "v2.1", "abc123", "p0").
func isIdentifierToken(t string) bool {
	if len(t) < 2 {
		return false
	}
	hasLetter, hasDigit := false, false
	for _, r := range t {
		switch {
		case unicode.IsLetter(r):
			hasLetter = true
		case unicode.IsDigit(r):
			hasDigit = true
		case r == '.':
		default:
			return false
		}
	}
	return hasLetter && hasDigit
}

// splitQuotedSpans separates double- and single-quoted spans from unquoted
// text. Apostrophes inside words (e.g. "don't", "it's") are not treated as
// quotes.
func splitQuotedSpans(raw string) (unquoted string, quoted []string) {
	s := normalizeQuotes(raw)
	rs := []rune(s)
	var out strings.Builder
	var cur strings.Builder
	var quoteChar rune

	for i := 0; i < len(rs); i++ {
		r := rs[i]
		if quoteChar == 0 {
			if r == '"' {
				quoteChar = '"'
				cur.Reset()
				out.WriteRune(' ')
				continue
			}
			if r == '\'' {
				prevIsWord := i > 0 && (unicode.IsLetter(rs[i-1]) || unicode.IsDigit(rs[i-1]))
				if !prevIsWord {
					quoteChar = '\''
					cur.Reset()
					out.WriteRune(' ')
					continue
				}
			}
			out.WriteRune(r)
			continue
		}

		// Inside a quote.
		if r == quoteChar {
			if quoteChar == '\'' {
				prevIsWord := i > 0 && (unicode.IsLetter(rs[i-1]) || unicode.IsDigit(rs[i-1]))
				nextIsWord := i+1 < len(rs) && (unicode.IsLetter(rs[i+1]) || unicode.IsDigit(rs[i+1]))
				if prevIsWord && nextIsWord {
					// Contraction inside single quotes.
					cur.WriteRune(r)
					continue
				}
			}
			if q := strings.TrimSpace(cur.String()); q != "" {
				quoted = append(quoted, q)
			}
			quoteChar = 0
			out.WriteRune(' ')
			continue
		}
		cur.WriteRune(r)
	}
	if quoteChar != 0 {
		if q := strings.TrimSpace(cur.String()); q != "" {
			quoted = append(quoted, q)
		}
	}
	return out.String(), quoted
}

// splitClauses splits text into clauses at punctuation boundaries (preserving
// decimals, digit-grouping commas, clock times, and "a.m."/"p.m.") and then
// splits clauses on coordinating conjunctions ("and", "but", "while",
// "whereas", "then") when both sides carry material tokens.
func splitClauses(raw string) [][]string {
	s := strings.ToLower(normalizeQuotes(raw))
	rs := []rune(s)
	var rawClauses []string
	var cur strings.Builder
	flush := func() {
		if part := strings.TrimSpace(cur.String()); part != "" {
			rawClauses = append(rawClauses, part)
		}
		cur.Reset()
	}

	for i, r := range rs {
		isSep := false
		switch r {
		case ';', '!', '?', '\n', '\r', '—', '–', '/':
			isSep = true
		case ',':
			if !betweenDigits(rs, i) {
				isSep = true
			}
		case '.':
			if !betweenDigits(rs, i) && !betweenLetters(rs, i) {
				isSep = true
			}
		case ':':
			if !betweenDigits(rs, i) {
				isSep = true
			}
		}
		if isSep {
			flush()
			continue
		}
		cur.WriteRune(r)
	}
	flush()

	var clauses [][]string
	for _, rc := range rawClauses {
		toks := tokenize(rc)
		if len(toks) == 0 {
			continue
		}
		clauses = append(clauses, splitOnConjunctions(toks)...)
	}
	return clauses
}

func betweenDigits(rs []rune, i int) bool {
	return i > 0 && i+1 < len(rs) && unicode.IsDigit(rs[i-1]) && unicode.IsDigit(rs[i+1])
}

func betweenLetters(rs []rune, i int) bool {
	return i > 0 && i+1 < len(rs) && unicode.IsLetter(rs[i-1]) && unicode.IsLetter(rs[i+1])
}

var clauseConjunctions = map[string]bool{
	"and":     true,
	"but":     true,
	"while":   true,
	"whereas": true,
	"then":    true,
}

func splitOnConjunctions(toks []string) [][]string {
	var out [][]string
	start := 0
	for i := 0; i < len(toks); i++ {
		if !clauseConjunctions[toks[i]] {
			continue
		}
		left := toks[start:i]
		right := toks[i+1:]
		if len(left) > 0 && len(right) > 0 && hasMaterialMarker(left) && hasMaterialMarker(right) {
			out = append(out, left)
			start = i + 1
		}
	}
	if start < len(toks) {
		out = append(out, toks[start:])
	}
	return out
}

// containsContiguous reports whether needle appears as a whole contiguous token
// sequence inside haystack, and returns its starting index.
func containsContiguous(haystack, needle []string) (int, bool) {
	if len(needle) == 0 || len(needle) > len(haystack) {
		return -1, false
	}
	for i := 0; i <= len(haystack)-len(needle); i++ {
		match := true
		for j := range needle {
			if haystack[i+j] != needle[j] {
				match = false
				break
			}
		}
		if match {
			return i, true
		}
	}
	return -1, false
}

func hasPrefixTokens(toks, prefix []string) bool {
	if len(prefix) == 0 || len(prefix) > len(toks) {
		return false
	}
	for i := range prefix {
		if toks[i] != prefix[i] {
			return false
		}
	}
	return true
}
