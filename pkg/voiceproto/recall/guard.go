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

package recall

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// MaxAnswerRunes bounds a grounded spoken answer.
const MaxAnswerRunes = 400

// WindowLimitedNote is the Facts note meaning older records were not searched.
const WindowLimitedNote = "window_limited"

// Violation names one deterministic grounding rule an answer broke. Detail is
// for logs only and is never spoken or sent to the client.
type Violation struct {
	Rule   string
	Detail string
}

func (v Violation) String() string { return v.Rule + ": " + v.Detail }

// GroundingContext carries optional listener context for the guard. S1 does
// not use it: no time is ever derived, so the reply's recorded time is never
// spoken. It is kept so a later slice can add a listener zone without changing
// the signature.
type GroundingContext struct {
	Zone *time.Location
	Now  time.Time
}

var (
	sendClaimRE = regexp.MustCompile(`(?i)\bI(?:'ve|\s+have|\s+just|\s+already)?\s+(?:sent|asked|told|messaged|contacted|emailed|notified|forwarded|pinged)\b|` +
		`\bI(?:'ll|\s+will|\s+am\s+going\s+to)\s+(?:send|ask|tell|message|contact|notify|forward|ping|check\s+with)\b|` +
		`\b(?:let\s+me|I\s+can)\s+(?:send|ask|tell|message|contact|check\s+with)\b|` +
		`\b(?:message|request)\s+(?:was\s+|has\s+been\s+)?sent\b`)

	urlRE = regexp.MustCompile(`(?i)(?:https?://|www\.|\b[a-z0-9-]+\.(?:com|org|net|io|dev|ai|app)\b)`)

	// wordRE splits folded text into words: letters, digits and marks, with
	// inner apostrophes ("i'll"). Everything else separates words.
	wordRE = regexp.MustCompile(`[\p{L}\p{N}\p{M}]+(?:'[\p{L}\p{M}]+)*`)

	// meridiemDotsRE folds "p.m." and "a.m." to "pm" and "am".
	meridiemDotsRE = regexp.MustCompile(`\b([ap])\.m\b\.?`)
)

// apostropheReplacer straightens typographic apostrophes.
var apostropheReplacer = strings.NewReplacer("\u2019", "'", "\u2018", "'", "\u02bc", "'")

// attributionVerbs are the verbs that may follow a speaker label in the
// attribution frame ("The designer said ...").
var attributionVerbs = setOf("said", "says", "replied", "replies", "wrote", "writes")

// offerFrame is the one sentence an answer may add after the quote. It makes
// no claim: it offers a check the user must ask for.
var offerFrame = []string{"want", "me", "to", "check", "with", "them", "?"}

func setOf(words ...string) map[string]bool {
	m := make(map[string]bool, len(words))
	for _, w := range words {
		m[w] = true
	}
	return m
}

// foldWords normalizes text and returns its words: NFKC (so fullwidth and
// compatibility forms fold to plain characters), lower case, typographic
// apostrophes straightened, and dotted meridiems joined.
func foldWords(s string) []string {
	return strings.Fields(foldTokens(s, false))
}

// foldTokens returns the folded words of s separated by single spaces. With
// questions set, a "?" token follows every word that ends a question, so a
// reply's question form is part of what an answer must repeat.
func foldTokens(s string, questions bool) string {
	s = norm.NFKC.String(s)
	s = strings.ToLower(apostropheReplacer.Replace(s))
	s = meridiemDotsRE.ReplaceAllString(s, "${1}m")
	idx := wordRE.FindAllStringIndex(s, -1)
	var b strings.Builder
	for i, loc := range idx {
		if b.Len() > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(s[loc[0]:loc[1]])
		end := len(s)
		if i+1 < len(idx) {
			end = idx[i+1][0]
		}
		if questions && strings.Contains(s[loc[1]:end], "?") {
			b.WriteString(" ?")
		}
	}
	return b.String()
}

// ungroundedRune finds a rune that is not a letter, number, mark, space or one
// of a few plain punctuation marks (after NFKC) and that the cited reply does
// not itself contain. It stops symbols and emoji (a check mark, a thumbs up)
// from carrying a claim the words do not make.
func ungroundedRune(answer string, facts Facts) (rune, bool) {
	citedRunes := map[rune]bool{}
	for _, f := range facts.Facts {
		if f.Kind != FactReply {
			continue
		}
		for _, src := range append([]string{f.QuotedText}, f.Mentions...) {
			for _, r := range norm.NFKC.String(src) {
				citedRunes[r] = true
			}
		}
	}
	for _, r := range norm.NFKC.String(answer) {
		switch {
		case unicode.IsLetter(r) || unicode.IsNumber(r) || unicode.IsMark(r) || unicode.IsSpace(r):
		case strings.ContainsRune(plainPunctuation, r):
		case citedRunes[r]:
		default:
			return r, true
		}
	}
	return 0, false
}

// plainPunctuation is the only non-word characters an answer may use without
// the reply having them. Typographic quotes and dashes are included because
// NFKC does not fold them.
const plainPunctuation = ".,?!'\"-:;\u2019\u2018\u201c\u201d\u2013\u2014"

// ValidateGrounded checks a spoken answer against the facts the Hub built for
// this turn. The rule is structural: the answer must be an attribution frame
// ("<speaker> said", from the Hub's speaker label) followed by the whole cited
// reply, word for word with its question marks in place, and optionally the
// offer frame. Nothing else is accepted, so a model cannot drop a negation or a
// qualification, turn a question into a statement, or add a time, day, number
// or status. Speaker labels are speakable only inside the frame; they do not
// make any other word acceptable. A quote that cannot be repeated whole (a
// truncated or over-long reply) fails, and the Session offers the source card
// without asserting an answer. An empty result means the answer may be played.
func ValidateGrounded(answer string, facts Facts, _ GroundingContext) []Violation {
	var out []Violation
	text := strings.TrimSpace(answer)
	if text == "" {
		return []Violation{{"V6", "empty answer"}}
	}

	// V6 shape.
	if utf8.RuneCountInString(text) > MaxAnswerRunes {
		out = append(out, Violation{"V6", "answer too long"})
	}
	if urlRE.MatchString(text) {
		out = append(out, Violation{"V6", "url in answer"})
	}
	if strings.Contains(text, "```") || strings.Contains(text, "`") {
		out = append(out, Violation{"V6", "code in answer"})
	}

	// V5 send claims.
	if m := sendClaimRE.FindString(text); m != "" {
		out = append(out, Violation{"V5", "send claim " + fmt.Sprintf("%q", m)})
	}

	// V1 attributed whole-reply quote.
	if r, bad := ungroundedRune(text, facts); bad {
		out = append(out, Violation{"V1", "symbol not in the cited reply " + fmt.Sprintf("%q", r)})
	}
	if !isAttributedQuote(foldTokens(text, true), facts) {
		out = append(out, Violation{"V1", "answer is not an attributed quote of the whole cited reply"})
	}

	// V2 names: only participants of the cited facts or candidates.
	participants := facts.Participants()
	for _, name := range facts.KnownNames {
		n := strings.ToLower(strings.TrimSpace(name))
		if utf8.RuneCountInString(n) < 3 || participants[n] {
			continue
		}
		if containsWord(strings.ToLower(text), n) {
			out = append(out, Violation{"V2", "name outside cited facts " + fmt.Sprintf("%q", name)})
			break
		}
	}
	return out
}

func containsWord(haystack, needle string) bool {
	if needle == "" {
		return false
	}
	isWordRune := func(r rune) bool { return unicode.IsLetter(r) || unicode.IsNumber(r) }
	for start := 0; start < len(haystack); {
		idx := strings.Index(haystack[start:], needle)
		if idx < 0 {
			return false
		}
		pos := start + idx
		end := pos + len(needle)
		before, _ := utf8.DecodeLastRuneInString(haystack[:pos])
		after, _ := utf8.DecodeRuneInString(haystack[end:])
		if (pos == 0 || !isWordRune(before)) && (end == len(haystack) || !isWordRune(after)) {
			return true
		}
		_, size := utf8.DecodeRuneInString(haystack[pos:])
		start = pos + size
	}
	return false
}

// isAttributedQuote reports whether the folded answer is one or more
// "<speaker> said <whole reply>" segments, optionally followed by the offer.
func isAttributedQuote(answer string, facts Facts) bool {
	toks := strings.Fields(answer)
	segments := 0
	for len(toks) > 0 {
		rest, ok := consumeSegment(toks, facts)
		if !ok {
			break
		}
		toks, segments = rest, segments+1
	}
	if segments == 0 {
		return false
	}
	return len(toks) == 0 || slices.Equal(toks, offerFrame)
}

// consumeSegment removes one attribution frame and the whole reply of one cited
// fact from the front of toks.
func consumeSegment(toks []string, facts Facts) ([]string, bool) {
	for _, f := range facts.Facts {
		quote := strings.Fields(foldTokens(f.QuotedText, true))
		speaker := foldWords(f.Speaker)
		if f.Kind != FactReply || f.Truncated || len(quote) == 0 || len(speaker) == 0 {
			continue
		}
		rest := toks
		if len(rest) > 0 && rest[0] == "the" {
			rest = rest[1:]
		}
		if !hasPrefix(rest, speaker) {
			continue
		}
		rest = rest[len(speaker):]
		if len(rest) > 0 && rest[0] == "agent" {
			rest = rest[1:]
		}
		if len(rest) == 0 || !attributionVerbs[rest[0]] {
			continue
		}
		rest = rest[1:]
		if hasPrefix(rest, quote) {
			return rest[len(quote):], true
		}
	}
	return nil, false
}

func hasPrefix(s, prefix []string) bool {
	return len(s) >= len(prefix) && slices.Equal(s[:len(prefix)], prefix)
}
