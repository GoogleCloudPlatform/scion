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

package speech

import (
	"fmt"
	"strings"
	"time"
	_ "time/tzdata" // zone validation must not depend on host tzdata
)

// MaxTimeZoneLen bounds an IANA zone name accepted from a client or preference.
const MaxTimeZoneLen = 64

// Natural fallbacks used when the event time or the listener's zone is not
// reliably known. They never claim a time and never read the card aloud.
const (
	// DetailsOnCard is the second sentence of every event rendition.
	DetailsOnCard = "The details are on the card."
)

// FocusMode is the conservative conversational focus for a reply. It is
// plumbing only: nothing in this package changes wording based on it yet.
type FocusMode int

const (
	// FocusUnknown is the default: do not assume the listener is still on the
	// topic of the verified parent message.
	FocusUnknown FocusMode = iota
	// FocusParent means the listener's current topic is the verified parent.
	FocusParent
)

// Context carries the conversational context available when a reply is
// prepared for playback. The zero value is valid and conservative: no zone,
// no parent snippet, unknown focus, and the real clock.
type Context struct {
	// Now is the injectable playback clock. nil means time.Now.
	Now func() time.Time
	// Zone is the listener's resolved zone, or nil when none is reliably known.
	Zone *time.Location
	// ParentSnippet is an optional, already-verified snippet of the parent
	// message. It is never derived from unverified input.
	ParentSnippet string
	// Focus is the conservative conversational focus.
	Focus FocusMode
}

// NewContext builds a Context resolving the listener's zone with ResolveZone.
func NewContext(now func() time.Time, preference, browser string) Context {
	return Context{Now: now, Zone: ResolveZone(preference, browser)}
}

func (c Context) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

// ValidZone parses an IANA zone name. It rejects empty names, the ambiguous
// "Local" alias, over-long names and anything time.LoadLocation cannot load.
func ValidZone(name string) (*time.Location, bool) {
	if name == "" || len(name) > MaxTimeZoneLen || strings.EqualFold(name, "local") {
		return nil, false
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return nil, false
	}
	return loc, true
}

// ResolveZone applies the listener-zone precedence: a valid saved preference,
// then a validated browser zone, otherwise nil. It never falls back to UTC; a
// nil result means "do not convert".
func ResolveZone(preference, browser string) *time.Location {
	if loc, ok := ValidZone(preference); ok {
		return loc
	}
	if loc, ok := ValidZone(browser); ok {
		return loc
	}
	return nil
}

// EventTime returns spoken wording for a known event instant, decided at
// playback from the context clock in the context zone ("seven oh six this
// evening", "five fifteen yesterday afternoon"). ok is false when the event
// time is unknown or no reliable zone is known; nothing is converted then.
func (c Context) EventTime(event time.Time) (string, bool) {
	if event.IsZero() || c.Zone == nil {
		return "", false
	}
	local := event.In(c.Zone)
	now := c.now().In(c.Zone)
	if h, m := local.Hour(), local.Minute(); m == 0 && (h == 0 || h == 12) {
		return spokenClock(local) + dayWord(local, now), true
	}
	return spokenClock(local) + dayPhrase(local, now), true
}

// EventSentence renders "<subject> was <verb>[ at <time>]. The details are on
// the card." A zero event means the event time is unknown; the message creation
// time must never be passed in its place. Without a known time or reliable
// zone the sentence omits the time instead of guessing.
func (c Context) EventSentence(subject, verb string, event time.Time) string {
	if phrase, ok := c.EventTime(event); ok {
		return fmt.Sprintf("%s was %s at %s. %s", subject, verb, phrase, DetailsOnCard)
	}
	return fmt.Sprintf("%s was %s. %s", subject, verb, DetailsOnCard)
}

type dayPart int

const (
	partNight dayPart = iota
	partMorning
	partAfternoon
	partEvening
)

func partOf(hour int) dayPart {
	switch {
	case hour >= 1 && hour < 12:
		return partMorning
	case hour >= 12 && hour < 18:
		return partAfternoon
	case hour >= 18 && hour < 21:
		return partEvening
	default:
		return partNight
	}
}

func (p dayPart) String() string {
	switch p {
	case partMorning:
		return "morning"
	case partAfternoon:
		return "afternoon"
	case partEvening:
		return "evening"
	default:
		return "night"
	}
}

// calendarDays is the number of local calendar days from a to now (both in
// the same zone); it is DST-safe because it compares civil dates.
func calendarDays(a, now time.Time) int {
	ay, am, ad := a.Date()
	ny, nm, nd := now.Date()
	da := time.Date(ay, am, ad, 0, 0, 0, 0, time.UTC)
	dn := time.Date(ny, nm, nd, 0, 0, 0, 0, time.UTC)
	return int(dn.Sub(da) / (24 * time.Hour))
}

func dayPhrase(local, now time.Time) string {
	part := partOf(local.Hour())
	days := calendarDays(local, now)
	switch {
	case days == 0 && part == partNight:
		if local.Hour() < 5 && now.Hour() >= 5 {
			return " last night"
		}
		return " tonight"
	case days == 0:
		return " this " + part.String()
	case days == 1 && part == partNight:
		return " last night"
	case days == 1:
		return " yesterday " + part.String()
	case days == -1:
		return " tomorrow " + part.String()
	case days > 1 && days < 7:
		return " on " + local.Weekday().String() + " " + part.String()
	}
	return " on " + dateWords(local, now) + " in the " + part.String()
}

// dayWord is the day wording for noon and midnight, which carry no day part.
func dayWord(local, now time.Time) string {
	switch days := calendarDays(local, now); {
	case days == 0:
		return " today"
	case days == 1:
		return " yesterday"
	case days == -1:
		return " tomorrow"
	case days > 1 && days < 7:
		return " on " + local.Weekday().String()
	}
	return " on " + dateWords(local, now)
}

func dateWords(local, now time.Time) string {
	date := local.Format("January ") + ordinal(local.Day())
	if local.Year() != now.Year() {
		date += fmt.Sprintf(", %d", local.Year())
	}
	return date
}

func spokenClock(t time.Time) string {
	h, m := t.Hour(), t.Minute()
	if m == 0 && h == 0 {
		return "midnight"
	}
	if m == 0 && h == 12 {
		return "noon"
	}
	h12 := h % 12
	if h12 == 0 {
		h12 = 12
	}
	switch {
	case m == 0:
		return numberWord(h12)
	case m < 10:
		return numberWord(h12) + " oh " + numberWord(m)
	default:
		return numberWord(h12) + " " + numberWord(m)
	}
}

var (
	ones = []string{"zero", "one", "two", "three", "four", "five", "six", "seven", "eight", "nine",
		"ten", "eleven", "twelve", "thirteen", "fourteen", "fifteen", "sixteen", "seventeen", "eighteen", "nineteen"}
	tens = []string{"", "", "twenty", "thirty", "forty", "fifty"}
)

// numberWord spells 0..59.
func numberWord(n int) string {
	if n < 20 {
		return ones[n]
	}
	if n%10 == 0 {
		return tens[n/10]
	}
	return tens[n/10] + " " + ones[n%10]
}

func ordinal(d int) string {
	switch {
	case d%100 >= 11 && d%100 <= 13:
		return fmt.Sprintf("%dth", d)
	case d%10 == 1:
		return fmt.Sprintf("%dst", d)
	case d%10 == 2:
		return fmt.Sprintf("%dnd", d)
	case d%10 == 3:
		return fmt.Sprintf("%drd", d)
	}
	return fmt.Sprintf("%dth", d)
}
