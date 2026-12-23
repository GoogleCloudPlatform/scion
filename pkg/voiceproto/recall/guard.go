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
	"sort"
	"strconv"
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
)

// attributionVerbs are the verbs that may follow a speaker label in the
// attribution frame ("The designer said ...").
var attributionVerbs = []string{"said", "says", "replied", "replies", "wrote", "writes"}

// offerFrame is the one sentence an answer may add after the quote. It makes
// no claim: it offers a check the user must ask for.
const offerFrame = "want me to check with them?"

// foldExact is the whole normalization used to compare an answer with a reply:
// NFC, runs of whitespace collapsed to one space, and case folded. No rune is
// dropped or re-split, so signs, currency, percent, separators and every
// punctuation mark are part of what an answer must repeat.
func foldExact(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(norm.NFC.String(s)), " "))
}

// ungroundedRune finds a rune that is not a letter, number, mark, space or one
// of a few plain punctuation marks (after NFC) and that the cited reply does
// not itself contain. It stops symbols and emoji (a check mark, a thumbs up)
// from carrying a claim the words do not make.
func ungroundedRune(answer string, facts Facts) (rune, bool) {
	citedRunes := map[rune]bool{}
	for _, f := range facts.Facts {
		if f.Kind != FactReply && f.Kind != FactSent {
			continue
		}
		for _, src := range append([]string{f.QuotedText}, f.Mentions...) {
			for _, r := range norm.NFC.String(src) {
				citedRunes[r] = true
			}
		}
	}
	if facts.Projects != nil {
		for _, name := range facts.Projects.Names {
			for _, r := range norm.NFC.String(name) {
				citedRunes[r] = true
			}
		}
	}
	for _, r := range norm.NFC.String(answer) {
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
// NFC does not fold them.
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

	// V1 attributed whole-reply quote, or grounded project summary when the
	// read returned a project summary without reply facts.
	if r, bad := ungroundedRune(text, facts); bad {
		out = append(out, Violation{"V1", "symbol not in the cited facts " + fmt.Sprintf("%q", r)})
	}
	if facts.Projects != nil && len(facts.Facts) == 0 {
		if !isGroundedProjectSummary(foldExact(text), facts.Projects) {
			out = append(out, Violation{"V1", "answer does not match verified project summary"})
		}
	} else if facts.Projects != nil && len(facts.Facts) > 0 {
		out = append(out, validateMixedProjectsAndFacts(foldExact(text), facts)...)
	} else if hasNonReplyFacts(facts) {
		out = append(out, validateS3Grounded(foldExact(text), facts)...)
	} else if !isAttributedQuote(foldExact(text), facts) {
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
// "<speaker> said <whole reply>" segments separated by single spaces,
// optionally followed by the offer.
func isAttributedQuote(answer string, facts Facts) bool {
	rest, segments := answer, 0
	for rest != "" {
		next, ok := consumeSegment(rest, facts)
		if !ok {
			break
		}
		rest, segments = next, segments+1
		if rest != "" {
			rest = strings.TrimPrefix(rest, " ")
		}
	}
	return segments > 0 && (rest == "" || rest == offerFrame)
}

// consumeSegment removes one attribution frame and the whole reply of one cited
// fact from the front of s, and returns what follows (which then starts with a
// space, or is empty).
func consumeSegment(s string, facts Facts) (string, bool) {
	for _, f := range facts.Facts {
		quote, speaker := foldExact(f.QuotedText), foldExact(f.Speaker)
		if f.Kind != FactReply || f.Truncated || quote == "" || speaker == "" {
			continue
		}
		rest := strings.TrimPrefix(s, "the ")
		if !strings.HasPrefix(rest, speaker) {
			continue
		}
		rest = strings.TrimPrefix(rest[len(speaker):], " agent")
		rest = strings.TrimPrefix(rest, " ")
		verb := ""
		for _, v := range attributionVerbs {
			if strings.HasPrefix(rest, v) {
				verb = v
				break
			}
		}
		if verb == "" {
			continue
		}
		rest = strings.TrimPrefix(rest[len(verb):], ":")
		rest = strings.TrimPrefix(rest, ",")
		rest = strings.TrimPrefix(rest, " ")
		if rest == quote || strings.HasPrefix(rest, quote+" ") {
			return rest[len(quote):], true
		}
	}
	return "", false
}

var (
	integerTokenRE = regexp.MustCompile(`\b\d+\b`)
	wordTokenRE    = regexp.MustCompile(`\b[a-z]+\b`)
)

var englishSmallNumbers = map[string]int{
	"zero": 0, "one": 1, "two": 2, "three": 3, "four": 4, "five": 5,
	"six": 6, "seven": 7, "eight": 8, "nine": 9, "ten": 10,
	"eleven": 11, "twelve": 12, "thirteen": 13, "fourteen": 14, "fifteen": 15,
	"sixteen": 16, "seventeen": 17, "eighteen": 18, "nineteen": 19, "twenty": 20,
}

var englishCompoundOrLargeNumberWords = map[string]bool{
	"thirty": true, "forty": true, "fifty": true, "sixty": true,
	"seventy": true, "eighty": true, "ninety": true,
	"hundred": true, "hundreds": true,
	"thousand": true, "thousands": true,
	"million": true, "millions": true,
	"billion": true, "billions": true,
	"trillion": true, "trillions": true,
	"dozen": true, "dozens": true,
}

var zeroProjectPhrases = []string{
	"no projects",
	"zero projects",
	"don't have any projects",
	"do not have any projects",
	"don’t have any projects",
	"have no projects",
	"access to no projects",
}

// isGroundedProjectSummary checks that a folded answer about the caller's
// projects names "project"/"projects", states the exact TotalCount (or an
// explicit zero-projects phrase when TotalCount == 0), and introduces no
// conflicting integer or small number word outside the listed project names.
func isGroundedProjectSummary(answer string, summary *ProjectSummary) bool {
	if summary == nil || summary.TotalCount < 0 {
		return false
	}
	if !strings.Contains(answer, "project") {
		return false
	}

	// Strip known project names (longest first, whole-word boundaries only) so
	// digits or number words inside project names (e.g. "project-2", "alpha one")
	// are not treated as project counts, without allowing a short numeric name
	// like "2" or "3" to strip digits from "12" or "30".
	scrubbed := answer
	if len(summary.Names) > 0 {
		targetStr := strconv.Itoa(summary.TotalCount)
		names := make([]string, 0, len(summary.Names))
		for _, n := range summary.Names {
			if fn := foldExact(n); fn != "" && fn != targetStr {
				names = append(names, fn)
			}
		}
		sort.Slice(names, func(i, j int) bool { return len(names[i]) > len(names[j]) })
		for _, n := range names {
			scrubbed = replaceWholeWord(scrubbed, n, " ")
		}
	}

	matchedTarget := false
	for _, tok := range integerTokenRE.FindAllString(scrubbed, -1) {
		val, err := strconv.Atoi(tok)
		if err != nil || val != summary.TotalCount {
			return false
		}
		matchedTarget = true
	}
	for _, tok := range wordTokenRE.FindAllString(scrubbed, -1) {
		if englishCompoundOrLargeNumberWords[tok] {
			return false
		}
		if val, ok := englishSmallNumbers[tok]; ok {
			if val != summary.TotalCount {
				return false
			}
			matchedTarget = true
		}
	}
	if matchedTarget {
		return true
	}
	if summary.TotalCount == 0 {
		for _, phrase := range zeroProjectPhrases {
			if strings.Contains(scrubbed, phrase) {
				return true
			}
		}
	}
	return false
}

// replaceWholeWord replaces occurrences of needle in haystack only when bounded
// on both sides by non-word runes (or string boundaries).
func replaceWholeWord(haystack, needle, replacement string) string {
	if needle == "" {
		return haystack
	}
	isWordRune := func(r rune) bool { return unicode.IsLetter(r) || unicode.IsNumber(r) }
	var b strings.Builder
	for start := 0; start < len(haystack); {
		idx := strings.Index(haystack[start:], needle)
		if idx < 0 {
			b.WriteString(haystack[start:])
			break
		}
		pos := start + idx
		end := pos + len(needle)
		before, _ := utf8.DecodeLastRuneInString(haystack[:pos])
		after, _ := utf8.DecodeRuneInString(haystack[end:])
		if (pos == 0 || !isWordRune(before)) && (end == len(haystack) || !isWordRune(after)) {
			b.WriteString(haystack[start:pos])
			b.WriteString(replacement)
			start = end
			continue
		}
		_, size := utf8.DecodeRuneInString(haystack[pos:])
		b.WriteString(haystack[start : pos+size])
		start = pos + size
	}
	return b.String()
}
