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
	"regexp"
	"sort"
	"strings"
)

// This file recognizes time-like phrases for ExtractMentions: the verbatim
// spans a reply wrote ("by three", "tomorrow morning", "in an hour") that the
// model and the client are shown. It does not interpret them. The grounding
// guard (V1) does not use these patterns: it requires literal presence of every
// time-like or number-like word, so nothing here can make an answer acceptable.

const (
	unitWords = `one|two|three|four|five|six|seven|eight|nine`
	teenWords = `ten|eleven|twelve|thirteen|fourteen|fifteen|sixteen|seventeen|eighteen|nineteen`
	tensWords = `twenty|thirty|forty|fifty|sixty|seventy|eighty|ninety`
	hourWord  = `(?:one|two|three|four|five|six|seven|eight|nine|ten|eleven|twelve)`
	numWord   = `(?:(?:` + tensWords + `)(?:\s+(?:` + unitWords + `))?|` + teenWords + `|` + unitWords + `|zero)`
	minExpr   = `(?:oh\s+(?:` + unitWords + `)|(?:` + tensWords + `)(?:\s+(?:` + unitWords + `))?|` + teenWords + `)`
	meridiem  = `(?:a\.m\.|p\.m\.|am\b|pm\b)`
	timePrep  = `by|before|until|till|around|about|at|after`
	dayPart   = `tonight|today|tomorrow(?:\s+(?:morning|afternoon|evening|night))?|this\s+(?:morning|afternoon|evening)`
	unitExpr  = `(?:seconds?|secs?|minutes?|mins?|hours?|hrs?|days?|weeks?|months?|years?)`
	monthExpr = `(?:jan(?:uary)?|feb(?:ruary)?|mar(?:ch)?|apr(?:il)?|may|june?|july?|aug(?:ust)?|sept?(?:ember)?|oct(?:ober)?|nov(?:ember)?|dec(?:ember)?)`
	weekdays  = `(?:monday|tuesday|wednesday|thursday|friday|saturday|sunday)`

	// clockExpr is a clock phrase without a preposition.
	clockExpr = `(?:noon|midnight|midday|\d{1,2}(?::\d{2})?(?::\d{2})?\s?` + meridiem + `?|` +
		hourWord + `(?:\s+` + minExpr + `)?(?:\s+o['’]?clock)?(?:\s?` + meridiem + `)?)`
)

// timeSpan is one time-like phrase. start and end are byte offsets into the
// text given to timeSpans.
type timeSpan struct {
	start, end int
	raw        string
}

// mentionPatterns run most specific first. Each match is masked so no later
// pattern reads the same text again.
var mentionPatterns = []*regexp.Regexp{
	rx(`\b\d{4}-\d{2}-\d{2}\b|\b\d{1,2}/\d{1,2}(?:/\d{2,4})?\b`),
	rx(`\b` + monthExpr + `\.?\s+\d{1,2}(?:st|nd|rd|th)?\b|\b\d{1,2}(?:st|nd|rd|th)?\s+(?:of\s+)?` + monthExpr + `\b|\b(?:january|february|march|april|june|july|august|september|october|november|december)\b`),
	rx(`\b(?:next|last|this|every|each|early|late)\s+(?:week|weekend|month|year|night|quarter|` + weekdays + `)\b|\b(?:end\s+of\s+(?:the\s+)?(?:day|week|month)|eod|eow|cob|weekends?|weekdays?|overnight)\b`),
	rx(`\b(half|a\s+quarter|quarter|` + numWord + `|\d{1,2})(?:\s+minutes?)?\s+(past|after|to|till|until|before|of)\s+(` + hourWord + `|\d{1,2}|noon|midnight)\b`),
	rx(`\b(?:(?:` + timePrep + `)\s+)?\d{4}\s?(?:hours|hrs)\b|\b(?:` + timePrep + `)\s+\d{4}\b`),
	rx(`\b(?:in\s+|for\s+|within\s+|over\s+)?(?:about\s+|around\s+|another\s+|roughly\s+|nearly\s+|almost\s+)?(?:half\s+an?\s+hour|an?\s+hour\s+and\s+a\s+half|(?:\d+(?:\.\d+)?|` + numWord + `|an?|couple\s+of|a\s+couple\s+of|a\s+few|few|several|some|many)\s+(?:and\s+a\s+half\s+)?` + unitExpr + `)(?:\s+(?:later|earlier|ago|from\s+now))?\b`),
	rx(`\b(?:` + timePrep + `)\s+` + clockExpr + `(?:\s+(?:` + dayPart + `))?\b`),
	rx(`\b\d{1,2}:\d{2}(?::\d{2})?(?:\s?` + meridiem + `)?`),
	rx(`\b\d{1,2}\s?` + meridiem),
	rx(`\b(?:\d{1,2}|` + hourWord + `)\s+o['’]?clock\b`),
	rx(`\b` + hourWord + `\s+` + minExpr + `(?:\s+o['’]?clock)?(?:\s?` + meridiem + `)?`),
	rx(`\b` + hourWord + `\s?` + meridiem),
	rx(`\b(?:noon|midnight|midday)\b`),
	rx(`\b(?:tonight|yesterday|today|tomorrow(?:\s+(?:morning|afternoon|evening|night))?|this\s+(?:morning|afternoon|evening)|` + weekdays + `(?:\s+(?:morning|afternoon|evening))?)\b`),
	rx(`\b(?:by|at|around|about|until|till|before|after|since|within)\s+(?:[a-z']+\s+)?(?:\d+|` + numWord + `|noon|midnight)\b`),
	rx(`\bo['’]?clock\b|\bp\.m\.|\ba\.m\.|\bpm\b|\b\d{1,2}:\d{2}\b`),
}

func rx(p string) *regexp.Regexp { return regexp.MustCompile(`(?i)` + p) }

// timeSpans returns every time-like span in text, in order of appearance.
func timeSpans(text string) []timeSpan {
	work := []byte(asciiLower(text))
	var spans []timeSpan
	for _, re := range mentionPatterns {
		for _, loc := range re.FindAllIndex(work, -1) {
			spans = append(spans, timeSpan{start: loc[0], end: loc[1], raw: strings.TrimSpace(text[loc[0]:loc[1]])})
			for i := loc[0]; i < loc[1]; i++ {
				work[i] = ' '
			}
		}
	}
	sort.SliceStable(spans, func(i, j int) bool { return spans[i].start < spans[j].start })
	return spans
}

// asciiLower lower-cases ASCII letters byte for byte (offsets stay valid) and
// turns a hyphen between letters into a space ("four-thirty", "three-ish").
func asciiLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + 32
		}
	}
	for i := 1; i+1 < len(b); i++ {
		if b[i] == '-' && isLetter(b[i-1]) && isLetter(b[i+1]) {
			b[i] = ' '
		}
	}
	return string(b)
}

func isLetter(c byte) bool { return c >= 'a' && c <= 'z' }
