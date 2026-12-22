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
	"strconv"
	"strings"
)

// This file is the single recognizer of time-like phrases. The grounding guard
// (V1), the allowed-set builder and ExtractMentions all read spans from
// timeSpans, so what the guard accepts and what a mention records cannot drift
// apart. V1 fails closed: a phrase that looks like time but cannot be parsed is
// an unparsed span, which the guard rejects unless the cited text has the same
// words. The forms covered are listed in the time-forms audit for this change.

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

type spanKind int

const (
	spanClock spanKind = iota + 1
	spanDuration
	spanDay
	spanDate
	spanUnparsed
)

// timeSpan is one time-like phrase. start and end are byte offsets into the
// text given to timeSpans.
type timeSpan struct {
	kind       spanKind
	start, end int
	raw        string // the text as written
	norm       string // lower-cased, single-spaced; used for verbatim matching
	clocks     []clock
	minutes    int  // spanDuration
	durOK      bool // spanDuration: minutes is a computable value
}

type recognizer struct {
	re     *regexp.Regexp
	handle func(g []string) (timeSpan, bool)
}

var recognizers = buildRecognizers()

func rx(p string) *regexp.Regexp { return regexp.MustCompile(`(?i)` + p) }

func buildRecognizers() []recognizer {
	kindOnly := func(k spanKind) func([]string) (timeSpan, bool) {
		return func([]string) (timeSpan, bool) { return timeSpan{kind: k}, true }
	}
	return []recognizer{
		// Calendar dates and relative dates: only ever allowed verbatim.
		{rx(`\b\d{4}-\d{2}-\d{2}\b|\b\d{1,2}/\d{1,2}(?:/\d{2,4})?\b`), kindOnly(spanDate)},
		{rx(`\b` + monthExpr + `\.?\s+\d{1,2}(?:st|nd|rd|th)?\b|\b\d{1,2}(?:st|nd|rd|th)?\s+(?:of\s+)?` + monthExpr + `\b|\b(?:january|february|march|april|june|july|august|september|october|november|december)\b`), kindOnly(spanDate)},
		{rx(`\b(?:next|last|this|every|each|early|late)\s+(?:week|weekend|month|year|night|quarter|` + weekdays + `)\b|\b(?:end\s+of\s+(?:the\s+)?(?:day|week|month)|eod|eow|cob|weekends?|weekdays?|overnight)\b`), kindOnly(spanDate)},
		// "half past four", "quarter to five", "ten past four", "ten minutes to five".
		{rx(`\b(half|a\s+quarter|quarter|` + numWord + `|\d{1,2})(?:\s+minutes?)?\s+(past|after|to|till|until|before|of)\s+(` + hourWord + `|\d{1,2}|noon|midnight)\b`), relationalClock},
		// Military HHMM ("by 1530", "1530 hours") before durations so "1530 hours" is a time.
		{rx(`\b(?:(?:` + timePrep + `)\s+)?\d{4}\s?(?:hours|hrs)\b|\b(?:` + timePrep + `)\s+\d{4}\b`), hhmmClock},
		// Durations, before prepositioned clocks so "around 2 hours" is a duration.
		{rx(`\b(?:in\s+|for\s+|within\s+|over\s+)?(?:about\s+|around\s+|another\s+|roughly\s+|nearly\s+|almost\s+)?(?:half\s+an?\s+hour|an?\s+hour\s+and\s+a\s+half|(?:\d+(?:\.\d+)?|` + numWord + `|an?|couple\s+of|a\s+couple\s+of|a\s+few|few|several|some|many)\s+(?:and\s+a\s+half\s+)?` + unitExpr + `)(?:\s+(?:later|earlier|ago|from\s+now))?\b`), durationSpan},
		// Prepositioned clock: "by three", "at 15", "until noon", with an optional day part.
		{rx(`\b(?:` + timePrep + `)\s+` + clockExpr + `(?:\s+(?:` + dayPart + `))?\b`), prepClock},
		// 24-hour and 12-hour digit forms.
		{rx(`\b\d{1,2}:\d{2}(?::\d{2})?(?:\s?` + meridiem + `)?`), digitClock},
		{rx(`\b\d{1,2}\s?` + meridiem), digitClock},
		{rx(`\b(?:\d{1,2}|` + hourWord + `)\s+o['’]?clock\b`), wordClockSpan},
		// Bare hour + minutes, hour + meridiem, and noon/midnight anywhere.
		{rx(`\b` + hourWord + `\s+` + minExpr + `(?:\s+o['’]?clock)?(?:\s?` + meridiem + `)?`), wordClockSpan},
		{rx(`\b` + hourWord + `\s?` + meridiem), wordClockSpan},
		{rx(`\b(?:noon|midnight|midday)\b`), wordClockSpan},
		// Day words (judged by the day rule in the guard).
		{rx(`\b(?:tonight|yesterday|today|tomorrow(?:\s+(?:morning|afternoon|evening|night))?|this\s+(?:morning|afternoon|evening)|` + weekdays + `(?:\s+(?:morning|afternoon|evening))?)\b`), kindOnly(spanDay)},
		// Catch-all: time-like leftovers that no form above parsed.
		{rx(`\b(?:by|at|around|about|until|till|before|after|since|within)\s+(?:[a-z']+\s+)?(?:\d+|` + numWord + `|noon|midnight)\b`), unparsedSpan},
		{rx(`\bo['’]?clock\b|\bp\.m\.|\ba\.m\.|\bpm\b|\b\d{1,2}:\d{2}\b`), unparsedSpan},
	}
}

func unparsedSpan([]string) (timeSpan, bool) { return timeSpan{kind: spanUnparsed}, true }

// timeSpans returns every time-like span in text, in order of appearance.
func timeSpans(text string) []timeSpan {
	work := []byte(asciiLower(text))
	var spans []timeSpan
	for _, r := range recognizers {
		for _, loc := range r.re.FindAllSubmatchIndex(work, -1) {
			start, end := loc[0], loc[1]
			groups := make([]string, len(loc)/2)
			for i := range groups {
				if loc[2*i] >= 0 {
					groups[i] = string(work[loc[2*i]:loc[2*i+1]])
				}
			}
			sp, ok := r.handle(groups)
			if !ok {
				sp = timeSpan{kind: spanUnparsed}
			}
			sp.start, sp.end = start, end
			sp.raw = strings.TrimSpace(text[start:end])
			sp.norm = strings.Join(strings.Fields(string(work[start:end])), " ")
			spans = append(spans, sp)
			for i := start; i < end; i++ {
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

// clock is a parsed clock time. Meridiem is "" when the text gave none.
type clock struct {
	Hour12   int
	Min      int
	Meridiem string
}

var wordVals = map[string]int{
	"zero": 0, "one": 1, "two": 2, "three": 3, "four": 4, "five": 5, "six": 6, "seven": 7,
	"eight": 8, "nine": 9, "ten": 10, "eleven": 11, "twelve": 12, "thirteen": 13,
	"fourteen": 14, "fifteen": 15, "sixteen": 16, "seventeen": 17, "eighteen": 18,
	"nineteen": 19, "twenty": 20, "thirty": 30, "forty": 40, "fifty": 50,
	"sixty": 60, "seventy": 70, "eighty": 80, "ninety": 90,
}

// wordNumber parses "seven", "twenty", "twenty five".
func wordNumber(s string) (int, bool) {
	f := strings.Fields(strings.ToLower(s))
	if len(f) == 0 || len(f) > 2 {
		return 0, false
	}
	v, ok := wordVals[f[0]]
	if !ok {
		return 0, false
	}
	if len(f) == 2 {
		u, ok := wordVals[f[1]]
		if !ok || v < 20 || v%10 != 0 || u < 1 || u > 9 {
			return 0, false
		}
		v += u
	}
	return v, true
}

// minuteValue parses a minute expression: "fifteen", "twenty three", "oh five".
func minuteValue(s string) (int, bool) {
	s = strings.TrimSpace(strings.ToLower(s))
	if rest, ok := strings.CutPrefix(s, "oh "); ok {
		s = rest
	}
	n, ok := wordNumber(s)
	if !ok || n > 59 {
		return 0, false
	}
	return n, true
}

var (
	digitClockRE = regexp.MustCompile(`^(\d{1,2})(?::(\d{2}))?(?::\d{2})?\s?(a|p)?\.?m?\.?$`)
	wordClockRE  = regexp.MustCompile(`^(` + hourWord + `|\d{1,2})(?:\s+(` + minExpr + `))?(?:\s+o['’]?clock)?(?:\s?(am|pm|a\.m\.|p\.m\.))?$`)
)

// parseClock parses one clock expression without a preposition. 24-hour times
// are converted ("16:00" is 4:00 pm); anything out of range is not parsed.
func parseClock(expr string) (clock, bool) {
	e := strings.ToLower(strings.TrimSpace(expr))
	switch e {
	case "noon", "midday":
		return clock{12, 0, "pm"}, true
	case "midnight":
		return clock{12, 0, "am"}, true
	}
	if m := digitClockRE.FindStringSubmatch(e); m != nil {
		h, _ := strconv.Atoi(m[1])
		min := 0
		if m[2] != "" {
			min, _ = strconv.Atoi(m[2])
		}
		return buildClock(h, min, m[3])
	}
	if m := wordClockRE.FindStringSubmatch(e); m != nil {
		h, ok := wordVals[m[1]]
		if !ok {
			h, _ = strconv.Atoi(m[1])
		}
		min := 0
		if m[2] != "" {
			var ok bool
			if min, ok = minuteValue(m[2]); !ok {
				return clock{}, false
			}
		}
		mer := ""
		if m[3] != "" {
			mer = m[3][:1]
		}
		return buildClock(h, min, mer)
	}
	return clock{}, false
}

// buildClock builds a clock from an hour (possibly 24-hour), minute and "a",
// "p" or "" for the meridiem.
func buildClock(h, min int, mer string) (clock, bool) {
	if min < 0 || min > 59 || h < 0 || h > 23 {
		return clock{}, false
	}
	switch mer {
	case "a", "p":
		if h < 1 || h > 12 {
			return clock{}, false
		}
		if mer == "a" {
			return clock{h, min, "am"}, true
		}
		return clock{h, min, "pm"}, true
	}
	switch {
	case h == 0:
		return clock{12, min, "am"}, true
	case h > 12:
		return clock{h - 12, min, "pm"}, true
	}
	return clock{h, min, ""}, true
}

func clockSpanOf(expr string) (timeSpan, bool) {
	c, ok := parseClock(expr)
	if !ok {
		return timeSpan{}, false
	}
	return timeSpan{kind: spanClock, clocks: []clock{c}}, true
}

func digitClock(g []string) (timeSpan, bool) { return clockSpanOf(g[0]) }

func wordClockSpan(g []string) (timeSpan, bool) { return clockSpanOf(g[0]) }

func hhmmClock(g []string) (timeSpan, bool) {
	digits := fourDigitsRE.FindString(g[0])
	h, _ := strconv.Atoi(digits[:2])
	m, _ := strconv.Atoi(digits[2:])
	c, ok := buildClock(h, m, "")
	if !ok {
		return timeSpan{}, false
	}
	return timeSpan{kind: spanClock, clocks: []clock{c}}, true
}

var fourDigitsRE = regexp.MustCompile(`\d{4}`)

var (
	prepPrefixRE = regexp.MustCompile(`^(?:` + timePrep + `)\s+`)
	daySuffixRE  = regexp.MustCompile(`\s+(?:` + dayPart + `)$`)
)

func prepClock(g []string) (timeSpan, bool) {
	m := strings.TrimSpace(g[0])
	m = prepPrefixRE.ReplaceAllString(m, "")
	m = daySuffixRE.ReplaceAllString(m, "")
	return clockSpanOf(m)
}

func relationalClock(g []string) (timeSpan, bool) {
	amount := strings.ReplaceAll(g[1], "  ", " ")
	var n int
	switch {
	case amount == "half":
		n = 30
	case strings.HasSuffix(amount, "quarter"):
		n = 15
	default:
		if v, err := strconv.Atoi(amount); err == nil {
			n = v
		} else if v, ok := wordNumber(amount); ok {
			n = v
		} else {
			return timeSpan{}, false
		}
	}
	if n < 1 || n > 59 {
		return timeSpan{}, false
	}
	var h int
	mer := ""
	switch g[3] {
	case "noon":
		h, mer = 12, "p"
	case "midnight":
		h, mer = 12, "a"
	default:
		if v, ok := wordVals[g[3]]; ok {
			h = v
		} else {
			h, _ = strconv.Atoi(g[3])
		}
		if h < 1 || h > 12 {
			return timeSpan{}, false
		}
	}
	min := n
	switch g[2] {
	case "past", "after":
	default: // to, till, until, before, of
		min = 60 - n
		h--
		if h == 0 {
			h = 12
		}
		if mer == "p" || mer == "a" { // noon/midnight: the hour before
			if mer == "p" {
				mer = "a"
			} else {
				mer = "p"
			}
		}
	}
	c, ok := buildClock(h%24, min, mer)
	if !ok {
		return timeSpan{}, false
	}
	return timeSpan{kind: spanClock, clocks: []clock{c}}, true
}

var durationPartsRE = regexp.MustCompile(`^(?:in |for |within |over )?(?:about |around |another |roughly |nearly |almost )?(.*?)(?: later| earlier| ago| from now)?$`)

// durationSpan parses a duration phrase. Vague or non-minute units are spans
// that are never computable, so they match only verbatim.
func durationSpan(g []string) (timeSpan, bool) {
	body := strings.Join(strings.Fields(g[0]), " ")
	if m := durationPartsRE.FindStringSubmatch(body); m != nil {
		body = strings.TrimSpace(m[1])
	}
	sp := timeSpan{kind: spanDuration}
	switch body {
	case "half an hour", "half a hour":
		sp.minutes, sp.durOK = 30, true
		return sp, true
	case "an hour and a half", "a hour and a half":
		sp.minutes, sp.durOK = 90, true
		return sp, true
	}
	half := strings.Contains(body, " and a half ")
	if half {
		body = strings.Replace(body, " and a half ", " ", 1)
	}
	f := strings.Fields(body)
	if len(f) < 2 {
		return sp, true
	}
	unit := f[len(f)-1]
	qty := strings.Join(f[:len(f)-1], " ")
	var n float64
	switch qty {
	case "a", "an":
		n = 1
	default:
		if v, err := strconv.ParseFloat(qty, 64); err == nil {
			n = v
		} else if v, ok := wordNumber(qty); ok {
			n = float64(v)
		} else {
			return sp, true // few, several, couple of, ...
		}
	}
	if half {
		n += 0.5
	}
	per := 0
	switch {
	case strings.HasPrefix(unit, "min"):
		per = 1
	case strings.HasPrefix(unit, "h"):
		per = 60
	case strings.HasPrefix(unit, "day"):
		per = 24 * 60
	case strings.HasPrefix(unit, "week"):
		per = 7 * 24 * 60
	default: // seconds, months, years: not computable
		return sp, true
	}
	if m := n * float64(per); m == float64(int(m)) {
		sp.minutes, sp.durOK = int(m), true
	}
	return sp, true
}

// matches reports whether an answer clock is supported by an allowed clock.
func (c clock) matches(allowed clock) bool {
	if c.Hour12 != allowed.Hour12 || c.Min != allowed.Min {
		return false
	}
	return c.Meridiem == "" || allowed.Meridiem == "" || c.Meridiem == allowed.Meridiem
}

// minutesOfDay returns minutes after midnight, assuming pm when no meridiem is
// given for hours 1-6 and am otherwise, which only feeds duration differences.
func (c clock) minutesOfDay() int {
	h := c.Hour12 % 12
	switch c.Meridiem {
	case "pm":
		h += 12
	case "":
		if c.Hour12 >= 1 && c.Hour12 <= 6 {
			h += 12
		}
	}
	return h*60 + c.Min
}
