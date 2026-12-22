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
	"unicode/utf8"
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

// GroundingContext carries optional listener context for the guard. When Zone
// is nil the reply's own recorded time cannot be spoken, which is the intended
// behavior until the listener's zone is known.
type GroundingContext struct {
	Zone *time.Location
	Now  time.Time
}

var (
	guardDayRE = regexp.MustCompile(`(?i)\b(today|tonight|yesterday|tomorrow|this\s+(?:morning|afternoon|evening)|monday|tuesday|wednesday|thursday|friday|saturday|sunday)\b`)

	completionStems = []string{"finish", "complet", "done", "ready", "deliver"}
	completionRE    = regexp.MustCompile(`(?i)\b(finish\w*|complet\w*|done|ready|deliver\w*)\b`)

	sendClaimRE = regexp.MustCompile(`(?i)\bI(?:'ve|\s+have|\s+just|\s+already)?\s+(?:sent|asked|told|messaged|contacted|emailed|notified|forwarded|pinged)\b|` +
		`\bI(?:'ll|\s+will|\s+am\s+going\s+to)\s+(?:send|ask|tell|message|contact|notify|forward|ping|check\s+with)\b|` +
		`\b(?:let\s+me|I\s+can)\s+(?:send|ask|tell|message|contact|check\s+with)\b|` +
		`\b(?:message|request)\s+(?:was\s+|has\s+been\s+)?sent\b`)

	urlRE = regexp.MustCompile(`(?i)(?:https?://|www\.|\b[a-z0-9-]+\.(?:com|org|net|io|dev|ai|app)\b)`)
)

// ValidateGrounded checks a spoken answer against the facts the Hub built for
// this turn. It is lexical grounding, not semantic entailment: it rejects
// unsupported tokens (times, days, durations, completion words, agent and
// project names, send claims, URLs) and never accepts one on trust. An empty
// result means the answer may be played.
func ValidateGrounded(answer string, facts Facts, gc GroundingContext) []Violation {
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

	var quoted []string
	for _, f := range facts.Facts {
		if f.Kind == FactReply {
			quoted = append(quoted, f.QuotedText)
		}
	}
	quotedAll := strings.Join(quoted, "\n")

	out = append(out, validateTimes(text, facts, quotedAll, gc)...)

	// V3 completion words need the same stem in a reply's own words.
	// Only a completion word stated as a past or present fact supports it: an
	// estimate such as "I'll have it ready by three" is not completion.
	supported := completionSupport(quotedAll)
	for _, w := range completionRE.FindAllString(text, -1) {
		stem := completionStem(strings.ToLower(w))
		if stem == "" || !supported[stem] {
			out = append(out, Violation{"V3", "unsupported completion word " + fmt.Sprintf("%q", w)})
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

var (
	wordRE = regexp.MustCompile(`[\p{L}\p{N}]+(?:'[\p{L}]+)?`)

	// The closed set of sentence forms that state a completed piece of work.
	// Anything else is not support for a completion claim.
	completionWord  = `(finished|completed|delivered|done)`
	subjectWords    = `[a-z][a-z'-]*(?: [a-z][a-z'-]*){0,4}`
	formBare        = regexp.MustCompile(`^(?:all |yes,? |ok,? |okay,? )?(finished|completed|complete|delivered|done|ready)(?: now| already)?$`)
	formFirstPerson = regexp.MustCompile(`^(?:i|we|they|he|she)(?:'ve| have| has)? (?:just |now |already )?` + completionWord + `(?: (?:with )?[a-z][a-z'-]*(?: [a-z][a-z'-]*){0,5})?$`)
	formStatus      = regexp.MustCompile(`^` + subjectWords + `(?:'s| is| was| has been| have been| are| were)(?: now| all| already| finally)? (finished|completed|complete|delivered|done|ready)$`)

	// cueWords make a sentence a forecast, a negation, a failure, a question,
	// a condition or a hedge rather than a statement that work is complete.
	cueWords = setOf(
		"will", "would", "shall", "should", "could", "can", "cannot", "may", "might", "must",
		"going", "gonna", "soon", "once", "when", "whenever", "if", "unless", "until", "till",
		"by", "before", "after", "as", "while", "since", "because", "never", "not", "no",
		"without", "yet", "almost", "nearly", "about", "around", "approximately", "roughly",
		"still", "then", "next", "later", "tomorrow", "today", "tonight", "tbd", "probably",
		"maybe", "perhaps", "likely", "think", "say", "wonder", "whether", "who", "what",
		"which", "how", "why", "where", "do", "does", "did", "need", "needs", "want", "wants",
		"let", "eta", "due", "deadline", "target", "unable", "in", "within", "for", "after",
	)
	cuePrefixes = []string{"expect", "estimat", "fail", "plan", "hop", "aim", "pend", "await", "wait", "block", "unabl", "tentativ", "propos", "schedul", "notif", "remind", "promis"}
)

func setOf(words ...string) map[string]bool {
	m := make(map[string]bool, len(words))
	for _, w := range words {
		m[w] = true
	}
	return m
}

// sentences splits text at . ! ? (followed by space or the end), ; and newlines.
// A sentence that ends in "?" is reported as a question.
type sentence struct {
	text     string
	question bool
}

func splitSentences(text string) []sentence {
	var out []sentence
	var cur strings.Builder
	rs := []rune(text)
	flush := func(q bool) {
		if t := strings.TrimSpace(cur.String()); t != "" {
			out = append(out, sentence{text: t, question: q})
		}
		cur.Reset()
	}
	for i, r := range rs {
		switch {
		case r == ';' || r == '\n':
			flush(false)
		case (r == '.' || r == '!' || r == '?') && (i+1 == len(rs) || rs[i+1] == ' ' || rs[i+1] == '\n' || rs[i+1] == '?' || rs[i+1] == '!'):
			if r == '?' {
				cur.WriteRune(r)
				flush(true)
			} else {
				flush(false)
			}
		default:
			cur.WriteRune(r)
		}
	}
	flush(false)
	return out
}

// completionSupport returns the completion stems a reply states as done. It
// fails closed: only a sentence that is an explicit past or perfect completion
// statement, with no forecast, negation, failure, question, condition, hedge,
// number or time in it, supports a claim.
func completionSupport(quoted string) map[string]bool {
	out := map[string]bool{}
	for _, s := range splitSentences(quoted) {
		if stem := statedCompletionStem(s); stem != "" {
			out[stem] = true
		}
	}
	return out
}

func statedCompletionStem(s sentence) string {
	if s.question || strings.ContainsAny(s.text, "?0123456789") {
		return ""
	}
	norm := strings.ToLower(strings.ReplaceAll(s.text, "\u2019", "'"))
	norm = strings.Join(strings.Fields(norm), " ")
	norm = strings.TrimRight(norm, " .!")
	for _, w := range wordRE.FindAllString(norm, -1) {
		if cueWords[w] || strings.HasSuffix(w, "'ll") || strings.HasSuffix(w, "n't") || strings.HasSuffix(w, "'d") {
			return ""
		}
		for _, p := range cuePrefixes {
			if strings.HasPrefix(w, p) {
				return ""
			}
		}
	}
	if len(timeSpans(s.text)) > 0 {
		return ""
	}
	for _, re := range []*regexp.Regexp{formBare, formFirstPerson, formStatus} {
		if m := re.FindStringSubmatch(norm); m != nil {
			return completionStem(m[len(m)-1])
		}
	}
	return ""
}

func completionStem(word string) string {
	for _, s := range completionStems {
		if strings.HasPrefix(word, s) {
			return s
		}
	}
	return ""
}

func containsWord(haystack, needle string) bool {
	re, err := regexp.Compile(`(?:^|[^\p{L}\p{N}])` + regexp.QuoteMeta(needle) + `(?:$|[^\p{L}\p{N}])`)
	return err == nil && re.MatchString(haystack)
}

// validateTimes implements V1 (and the empty-evidence rule V7, which falls out
// of an empty allowed set). It fails closed: every time-like span the shared
// recognizer finds in the answer must either parse and match a time, duration
// or day from the cited records, or appear word for word in them. A span that
// is recognized but cannot be parsed is a violation, never ignored.
func validateTimes(answer string, facts Facts, quotedAll string, gc GroundingContext) []Violation {
	var out []Violation

	var allowedClocks []clock
	verbatim := map[string]bool{}
	allowedDur := map[int]bool{}
	learn := func(src string) {
		for _, sp := range timeSpans(src) {
			verbatim[sp.norm] = true
			allowedClocks = append(allowedClocks, sp.clocks...)
			if sp.kind == spanDuration && sp.durOK {
				allowedDur[sp.minutes] = true
			}
		}
	}
	learn(quotedAll)
	for _, f := range facts.Facts {
		for _, m := range f.Mentions {
			learn(m)
		}
		if gc.Zone != nil && !f.RecordedAt.IsZero() {
			t := f.RecordedAt.In(gc.Zone)
			mer := "am"
			if t.Hour() >= 12 {
				mer = "pm"
			}
			h := t.Hour() % 12
			if h == 0 {
				h = 12
			}
			allowedClocks = append(allowedClocks, clock{h, t.Minute(), mer})
		}
	}
	// Durations the guard may state: the difference of two supported clocks, and
	// the documented search window.
	for i := range allowedClocks {
		for j := i + 1; j < len(allowedClocks); j++ {
			diff := allowedClocks[j].minutesOfDay() - allowedClocks[i].minutesOfDay()
			if diff < 0 {
				diff = -diff
			}
			if diff > 0 {
				allowedDur[diff] = true
			}
		}
	}
	for _, n := range facts.Notes {
		if n == WindowLimitedNote || strings.HasPrefix(n, WindowLimitedNote+":") {
			allowedDur[7*24*60] = true
		}
	}

	var reason string
	for _, sp := range timeSpans(answer) {
		if sp.kind == spanDay || verbatim[sp.norm] {
			continue
		}
		ok := false
		switch sp.kind {
		case spanClock:
			for _, c := range sp.clocks {
				for _, a := range allowedClocks {
					if c.matches(a) {
						ok = true
					}
				}
			}
		case spanDuration:
			ok = sp.durOK && allowedDur[sp.minutes]
		}
		if !ok && reason == "" {
			reason = "unsupported or unparsed time phrase " + fmt.Sprintf("%q", sp.raw)
		}
	}
	if reason != "" {
		out = append(out, Violation{"V1", reason})
	}

	// Day words.
	allowedDays := map[string]bool{}
	for _, d := range guardDayRE.FindAllString(quotedAll, -1) {
		allowedDays[normalizeSpace(d)] = true
	}
	if gc.Zone != nil && !gc.Now.IsZero() {
		for _, f := range facts.Facts {
			if f.RecordedAt.IsZero() {
				continue
			}
			y1, m1, d1 := f.RecordedAt.In(gc.Zone).Date()
			y2, m2, d2 := gc.Now.In(gc.Zone).Date()
			switch {
			case y1 == y2 && m1 == m2 && d1 == d2:
				allowedDays["today"] = true
			case y1 == y2 && m1 == m2 && d1 == d2-1:
				allowedDays["yesterday"] = true
			}
		}
	}
	for _, d := range guardDayRE.FindAllString(answer, -1) {
		if !allowedDays[normalizeSpace(d)] {
			out = append(out, Violation{"V1", "unsupported day word " + fmt.Sprintf("%q", d)})
			break
		}
	}
	return out
}

func normalizeSpace(s string) string {
	return strings.Join(strings.Fields(strings.ToLower(s)), " ")
}
