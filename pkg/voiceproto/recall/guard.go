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

// GroundingContext carries optional listener context for the guard. S1 does
// not use it: no time is ever derived, so the reply's recorded time is never
// spoken. It is kept so a later slice can add a listener zone without changing
// the signature.
type GroundingContext struct {
	Zone *time.Location
	Now  time.Time
}

var (
	// completionRE finds a completion claim. S1 never accepts one (V3): support
	// for completion claims is deferred to the slice that reports delivery
	// status from durable records (S3).
	completionRE = regexp.MustCompile(`(?i)\b(finish\w*|complet\w*|done|ready|deliver\w*)\b`)

	sendClaimRE = regexp.MustCompile(`(?i)\bI(?:'ve|\s+have|\s+just|\s+already)?\s+(?:sent|asked|told|messaged|contacted|emailed|notified|forwarded|pinged)\b|` +
		`\bI(?:'ll|\s+will|\s+am\s+going\s+to)\s+(?:send|ask|tell|message|contact|notify|forward|ping|check\s+with)\b|` +
		`\b(?:let\s+me|I\s+can)\s+(?:send|ask|tell|message|contact|check\s+with)\b|` +
		`\b(?:message|request)\s+(?:was\s+|has\s+been\s+)?sent\b`)

	urlRE = regexp.MustCompile(`(?i)(?:https?://|www\.|\b[a-z0-9-]+\.(?:com|org|net|io|dev|ai|app)\b)`)

	// tokenRE splits text into digit runs and ASCII letter runs, so "3pm" is
	// "3", "pm", "p.m." is "p", "m" and "15:00" is "15", "00". Any non-letter
	// separator (including no-break spaces) ends a token.
	tokenRE = regexp.MustCompile(`\p{Nd}+|[a-z]+`)

	// timeTokenRE is every token that can carry a time, a day, a count of time
	// or a number. V1 requires each one in the answer to appear in the cited
	// text.
	timeTokenRE = regexp.MustCompile(`^(?:\p{Nd}+|zero|one|two|three|four|five|six|seven|eight|nine|ten|eleven|twelve|thirteen|fourteen|fifteen|sixteen|seventeen|eighteen|nineteen|twenty|thirty|forty|fifty|sixty|seventy|eighty|ninety|hundred|thousand|half|quarter|couple|few|several|dozen|` +
		`noon|midnight|midday|am|pm|clock|seconds?|secs?|minutes?|mins?|hours?|hrs?|days?|weeks?|weekends?|weekdays?|months?|years?|` +
		`today|tonight|tomorrow|yesterday|morning|afternoon|evening|night|overnight|lunch|dawn|dusk|eod|eow|cob|soon|shortly|later|earlier|ago|` +
		`monday|tuesday|wednesday|thursday|friday|saturday|sunday|january|february|march|april|june|july|august|september|october|november|december)$`)
)

// ValidateGrounded checks a spoken answer against the facts the Hub built for
// this turn. It is lexical grounding, not semantic entailment, and it accepts
// nothing on trust: the answer may speak a time-like or number-like word only if
// the cited reply says the same word, and may not claim completion at all. An
// empty result means the answer may be played.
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

	// V1 literal presence: no time, day, duration, number or number word that
	// the cited replies (and their mentions) do not contain word for word. No
	// parsing and no equivalence: "3 pm" does not stand for "three pm" or
	// "15:00", and "by three" does not license "three or four".
	var cited []string
	for _, f := range facts.Facts {
		if f.Kind == FactReply {
			cited = append(cited, f.QuotedText)
			cited = append(cited, f.Mentions...)
		}
	}
	citedTokens := map[string]bool{}
	for _, tok := range tokenRE.FindAllString(strings.ToLower(strings.Join(cited, "\n")), -1) {
		citedTokens[tok] = true
	}
	for _, tok := range tokenRE.FindAllString(strings.ToLower(text), -1) {
		if timeTokenRE.MatchString(tok) && !citedTokens[tok] {
			out = append(out, Violation{"V1", "time or number word not in the cited reply " + fmt.Sprintf("%q", tok)})
			break
		}
	}

	// V3 completion claims are not supported in S1: any completion word in the
	// answer is a violation, whatever the cited reply says.
	if w := completionRE.FindString(text); w != "" {
		out = append(out, Violation{"V3", "completion word " + fmt.Sprintf("%q", w)})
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
