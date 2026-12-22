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

// functionWords is the whole closed list of words an answer may use without
// the cited reply saying them. It holds only grammar and the frames for
// attributing a reply ("The designer said ...") and for the one offer the
// instruction allows ("Want me to check with them?"). It deliberately has no
// copula or auxiliary of state (is, are, was, be, has, have, had, will): a claim
// about the state of work needs those words in the reply itself. Every other
// word, including every time, day, number and status word, must come from the
// cited reply.
var functionWords = setOf(
	// Articles, demonstratives and pronouns.
	"a", "an", "the", "this", "that", "these", "those", "it", "its", "they", "them", "their",
	"he", "she", "him", "his", "her", "you", "your",
	// Attribution frames.
	"said", "says", "say", "replied", "replies", "reply", "wrote", "writes", "write",
	"asked", "told", "agent", "project",
	// Prepositions and conjunctions.
	"of", "to", "in", "on", "at", "by", "for", "from", "with", "about", "than", "and", "or", "but", "so",
	// The offer frame.
	"want", "me", "check",
)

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
	s = norm.NFKC.String(s)
	s = strings.ToLower(strings.NewReplacer("\u2019", "'", "\u2018", "'", "\u02bc", "'").Replace(s))
	s = meridiemDotsRE.ReplaceAllString(s, "${1}m")
	return wordRE.FindAllString(s, -1)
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

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// ValidateGrounded checks a spoken answer against the facts the Hub built for
// this turn. It is extractive and closed: every word of the answer must come
// from the cited replies and their mentions, from the agent and project labels
// of the facts, or from functionWords. A word outside those sets, or a word
// with a non-ASCII character that the reply does not itself contain, breaks V1.
// There are no deny-lists, so an invented time, date, number, status or name
// fails because it is not in the reply, however it is spelled. It is lexical
// grounding, not entailment: an answer built from the reply's own words can
// still misstate it, which the source chips and the deterministic fallback
// cover. An empty result means the answer may be played.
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

	// V1 extractive words.
	cited := map[string]bool{}
	allowed := map[string]bool{}
	for w := range functionWords {
		allowed[w] = true
	}
	for _, f := range facts.Facts {
		if f.Kind != FactReply {
			continue
		}
		for _, w := range foldWords(f.QuotedText) {
			cited[w] = true
		}
		for _, m := range f.Mentions {
			for _, w := range foldWords(m) {
				cited[w] = true
			}
		}
	}
	for w := range cited {
		allowed[w] = true
	}
	for label := range facts.Participants() {
		for _, w := range foldWords(label) {
			if isASCII(w) {
				allowed[w] = true
			}
		}
	}
	if r, bad := ungroundedRune(text, facts); bad {
		out = append(out, Violation{"V1", "symbol not in the cited reply " + fmt.Sprintf("%q", r)})
	}
	for _, w := range foldWords(text) {
		if !isASCII(w) {
			if !cited[w] {
				out = append(out, Violation{"V1", "non-ASCII word not in the cited reply " + fmt.Sprintf("%q", w)})
				break
			}
			continue
		}
		if !allowed[w] {
			out = append(out, Violation{"V1", "word not in the cited reply " + fmt.Sprintf("%q", w)})
			break
		}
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
	re, err := regexp.Compile(`(?:^|[^\p{L}\p{N}])` + regexp.QuoteMeta(needle) + `(?:$|[^\p{L}\p{N}])`)
	return err == nil && re.MatchString(haystack)
}
