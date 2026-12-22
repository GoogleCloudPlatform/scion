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
	lowerQuoted := strings.ToLower(quotedAll)
	for _, w := range completionRE.FindAllString(text, -1) {
		stem := completionStem(strings.ToLower(w))
		if stem == "" || !strings.Contains(lowerQuoted, stem) {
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
// of an empty allowed set): every clock time, day word and duration in the
// answer must come from the cited records.
func validateTimes(answer string, facts Facts, quotedAll string, gc GroundingContext) []Violation {
	var out []Violation

	var allowedClocks []clock
	allowedClocks = append(allowedClocks, clocksIn(quotedAll)...)
	for _, f := range facts.Facts {
		for _, m := range f.Mentions {
			allowedClocks = append(allowedClocks, clocksIn(m)...)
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
	for _, c := range clocksIn(answer) {
		ok := false
		for _, a := range allowedClocks {
			if c.matches(a) {
				ok = true
				break
			}
		}
		if !ok {
			out = append(out, Violation{"V1", fmt.Sprintf("unsupported time %d:%02d %s", c.Hour12, c.Min, c.Meridiem)})
		}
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

	// Durations: verbatim in a record, or the guard-computed difference of two
	// supported clock times, or the documented search window.
	allowedDur := map[int]bool{}
	for _, d := range durationRE.FindAllString(quotedAll, -1) {
		if n, ok := durationMinutes(d); ok {
			allowedDur[n] = true
		}
	}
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
	for _, d := range durationRE.FindAllString(answer, -1) {
		n, ok := durationMinutes(d)
		if !ok || !allowedDur[n] {
			out = append(out, Violation{"V1", "unsupported duration " + fmt.Sprintf("%q", d)})
			break
		}
	}
	return out
}

func normalizeSpace(s string) string {
	return strings.Join(strings.Fields(strings.ToLower(s)), " ")
}
