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
	"strconv"
	"strings"
)

const hourWords = `one|two|three|four|five|six|seven|eight|nine|ten|eleven|twelve`

const minuteWords = `oh\s+(?:one|two|three|four|five|six|seven|eight|nine)|ten|fifteen|twenty(?:[ -]five)?|thirty(?:[ -]five)?|forty(?:[ -]five)?|fifty(?:[ -]five)?|quarter`

const timePrep = `by|before|until|till|around|about|at|after`

const dayPart = `tonight|today|tomorrow(?:\s+(?:morning|afternoon|evening|night))?|this\s+(?:morning|afternoon|evening)`

// clockExpr matches a clock time: digits (3, 3pm, 3:30 pm), noon/midnight, or
// hour words optionally followed by minute words or "o'clock".
const clockExpr = `(?:noon|midnight|\d{1,2}(?::\d{2})?\s?(?:a\.?m\.?|p\.?m\.?)?|(?:` + hourWords + `)(?:\s+(?:` + minuteWords + `))?(?:\s+o'?clock)?)`

var (
	// prepClockRE matches "by three", "at 2:30 pm", "until noon" with an
	// optional trailing day part.
	prepClockRE = regexp.MustCompile(`(?i)\b(?:` + timePrep + `)\s+` + clockExpr + `(?:\s+(?:` + dayPart + `))?\b`)
	// bareClockRE matches unambiguous clock forms without a preposition.
	bareClockRE = regexp.MustCompile(`(?i)\b(?:\d{1,2}:\d{2}\s?(?:a\.?m\.?|p\.?m\.?)?|\d{1,2}\s?(?:a\.?m\.?|p\.?m\.?)|(?:` + hourWords + `)(?:\s+(?:` + minuteWords + `))?\s+o'?clock)(?:\b|$)`)
	dayRE       = regexp.MustCompile(`(?i)\b(?:tonight|yesterday|tomorrow(?:\s+(?:morning|afternoon|evening|night))?|this\s+(?:morning|afternoon|evening)|end\s+of\s+(?:the\s+)?day|(?:monday|tuesday|wednesday|thursday|friday|saturday|sunday)(?:\s+(?:morning|afternoon|evening))?)\b`)
	durationRE  = regexp.MustCompile(`(?i)\b(?:in\s+)?(?:about\s+|around\s+|another\s+)?(?:half\s+an?\s+hour|an?\s+(?:hour|minute|day)(?:\s+and\s+a\s+half)?|an?\s+couple\s+of\s+(?:minutes|hours|days)|a\s+few\s+(?:minutes|hours|days)|\d+(?:\.\d+)?\s+(?:minutes?|mins?|hours?|hrs?|days?)|(?:` + hourWords + `|fifteen|twenty|thirty|forty|forty-five)\s+(?:minutes?|hours?|days?))(?:\s+(?:later|earlier|ago|from now))?\b`)
)

// clock is a parsed clock time. Meridiem is "" when the text gave none.
type clock struct {
	Hour12   int
	Min      int
	Meridiem string
}

var wordNum = map[string]int{
	"one": 1, "two": 2, "three": 3, "four": 4, "five": 5, "six": 6, "seven": 7,
	"eight": 8, "nine": 9, "ten": 10, "eleven": 11, "twelve": 12,
}

var minuteNum = map[string]int{
	"ten": 10, "fifteen": 15, "quarter": 15, "twenty": 20, "twenty five": 25, "thirty": 30,
	"thirty five": 35, "forty": 40, "forty five": 45, "fifty": 50, "fifty five": 55,
}

var (
	digitClockRE = regexp.MustCompile(`(?i)^(\d{1,2})(?::(\d{2}))?\s?(a|p)?\.?m?\.?$`)
	wordClockRE  = regexp.MustCompile(`(?i)^(` + hourWords + `)(?:\s+(` + minuteWords + `))?(?:\s+o'?clock)?$`)
)

// parseClock parses one clock expression (no preposition).
func parseClock(expr string) (clock, bool) {
	e := strings.ToLower(strings.TrimSpace(expr))
	switch e {
	case "noon":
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
		if h < 1 || h > 12 || min > 59 {
			if h == 0 || h > 12 {
				return clock{}, false
			}
			return clock{}, false
		}
		mer := ""
		switch m[3] {
		case "a":
			mer = "am"
		case "p":
			mer = "pm"
		}
		return clock{h, min, mer}, true
	}
	if m := wordClockRE.FindStringSubmatch(e); m != nil {
		h := wordNum[m[1]]
		min := 0
		if m[2] != "" {
			mw := strings.Join(strings.FieldsFunc(m[2], func(r rune) bool { return r == ' ' || r == '-' }), " ")
			if strings.HasPrefix(mw, "oh ") {
				min = wordNum[strings.TrimPrefix(mw, "oh ")]
			} else {
				min = minuteNum[mw]
			}
		}
		return clock{h, min, ""}, true
	}
	return clock{}, false
}

// clocksIn returns every clock time spoken or written in text, requiring a
// time preposition or an unambiguous form so plain numbers are not times.
func clocksIn(text string) []clock {
	var out []clock
	seen := map[[2]int]map[string]bool{}
	add := func(c clock) {
		k := [2]int{c.Hour12, c.Min}
		if seen[k] == nil {
			seen[k] = map[string]bool{}
		}
		if seen[k][c.Meridiem] {
			return
		}
		seen[k][c.Meridiem] = true
		out = append(out, c)
	}
	for _, m := range prepClockRE.FindAllString(text, -1) {
		if c, ok := parseClock(stripPrepAndDay(m)); ok {
			add(c)
		}
	}
	for _, m := range bareClockRE.FindAllString(text, -1) {
		if c, ok := parseClock(m); ok {
			add(c)
		}
	}
	return out
}

var (
	prepPrefixRE = regexp.MustCompile(`(?i)^(?:` + timePrep + `)\s+`)
	daySuffixRE  = regexp.MustCompile(`(?i)\s+(?:` + dayPart + `)$`)
)

func stripPrepAndDay(m string) string {
	m = prepPrefixRE.ReplaceAllString(strings.TrimSpace(m), "")
	return daySuffixRE.ReplaceAllString(m, "")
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

// durationMinutes parses a duration phrase to minutes; ok is false for vague
// quantities ("a few hours") that are never accepted as derived values.
func durationMinutes(phrase string) (int, bool) {
	p := strings.ToLower(phrase)
	p = strings.TrimPrefix(p, "in ")
	for _, w := range []string{"about ", "around ", "another "} {
		p = strings.TrimPrefix(p, w)
	}
	for _, w := range []string{" later", " earlier", " ago", " from now"} {
		p = strings.TrimSuffix(p, w)
	}
	p = strings.TrimSpace(p)
	switch {
	case p == "half an hour" || p == "half a hour":
		return 30, true
	case p == "an hour" || p == "a hour":
		return 60, true
	case p == "an hour and a half":
		return 90, true
	case p == "a minute" || p == "an minute":
		return 1, true
	case p == "a day":
		return 24 * 60, true
	}
	fields := strings.Fields(p)
	if len(fields) != 2 {
		return 0, false
	}
	var n float64
	if v, err := strconv.ParseFloat(fields[0], 64); err == nil {
		n = v
	} else if v, ok := wordNum[fields[0]]; ok {
		n = float64(v)
	} else if v, ok := minuteNum[fields[0]]; ok {
		n = float64(v)
	} else {
		return 0, false
	}
	switch {
	case strings.HasPrefix(fields[1], "min"):
		return int(n), true
	case strings.HasPrefix(fields[1], "h"):
		return int(n * 60), true
	case strings.HasPrefix(fields[1], "day"):
		return int(n * 24 * 60), true
	}
	return 0, false
}
