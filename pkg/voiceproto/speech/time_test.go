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
	"strings"
	"testing"
	"time"
)

func mustLoad(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatal(err)
	}
	return loc
}

func fixedClock(t time.Time) func() time.Time { return func() time.Time { return t } }

func utc(t *testing.T, s string) time.Time {
	t.Helper()
	v, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestValidZone(t *testing.T) {
	for _, ok := range []string{"America/Los_Angeles", "UTC", "Europe/Berlin"} {
		if _, valid := ValidZone(ok); !valid {
			t.Errorf("ValidZone(%q) = false", ok)
		}
	}
	for _, bad := range []string{"", "Local", "local", "Mars/Olympus", "PST8PDT\x00", strings.Repeat("a", MaxTimeZoneLen+1), "../etc/passwd"} {
		if _, valid := ValidZone(bad); valid {
			t.Errorf("ValidZone(%q) = true", bad)
		}
	}
}

func TestResolveZonePrecedence(t *testing.T) {
	tests := []struct {
		name, pref, browser, want string
	}{
		{"preference wins", "America/New_York", "America/Los_Angeles", "America/New_York"},
		{"auto uses browser", "", "America/Los_Angeles", "America/Los_Angeles"},
		{"invalid preference falls to browser", "Nope/Zone", "Europe/Berlin", "Europe/Berlin"},
		{"invalid browser ignored", "", "Nope/Zone", ""},
		{"both invalid", "Nope", "Nope", ""},
		{"neither", "", "", ""},
		{"Local never accepted", "Local", "", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			loc := ResolveZone(tc.pref, tc.browser)
			if tc.want == "" {
				if loc != nil {
					t.Fatalf("zone = %v, want nil (never UTC)", loc)
				}
				return
			}
			if loc == nil || loc.String() != tc.want {
				t.Fatalf("zone = %v, want %s", loc, tc.want)
			}
		})
	}
}

func TestEventSentenceNoZoneIsNaturalAndNeverUTC(t *testing.T) {
	c := Context{Now: fixedClock(utc(t, "2026-12-22T03:07:00Z"))}
	event := utc(t, "2026-12-22T03:06:35Z")
	want := "The record was updated. The details are on the card."
	if got := c.EventSentence("The record", "updated", event); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	// Unknown event time with a known zone must not substitute anything.
	c.Zone = mustLoad(t, "America/Los_Angeles")
	if got := c.EventSentence("The record", "updated", time.Time{}); got != want {
		t.Fatalf("unknown event: got %q, want %q", got, want)
	}
	for _, bad := range []string{"UTC", "03:06", "Record the ID", "the time on the card"} {
		if strings.Contains(want, bad) {
			t.Errorf("fallback contains %q", bad)
		}
	}
}

func TestEventSentenceRegression0306UTC(t *testing.T) {
	la := mustLoad(t, "America/Los_Angeles")
	event := utc(t, "2026-12-22T03:06:35Z")
	card := "Created 2026-12-22T03:06:35Z id 58693418-aaaa-bbbb-cccc-1234567890ab"
	cardCopy := strings.Clone(card)

	// Played immediately: Dec 21 19:07 local.
	c := Context{Zone: la, Now: fixedClock(utc(t, "2026-12-22T03:07:10Z"))}
	got := c.EventSentence("The test record", "created", event)
	if want := "The test record was created at seven oh six this evening. The details are on the card."; got != want {
		t.Fatalf("immediate: got %q, want %q", got, want)
	}

	// Replayed later (Dec 23 local noon): correct local date, no raw timestamp or UUID.
	c.Now = fixedClock(utc(t, "2026-12-23T20:00:00Z"))
	got = c.EventSentence("The test record", "created", event)
	if want := "The test record was created at seven oh six on Monday evening. The details are on the card."; got != want {
		t.Fatalf("replay: got %q, want %q", got, want)
	}
	// Much later replay names the local date, not the UTC date (Dec 21).
	c.Now = fixedClock(utc(t, "2027-02-01T20:00:00Z"))
	got = c.EventSentence("The test record", "created", event)
	if want := "The test record was created at seven oh six on December 21st, 2026 in the evening. The details are on the card."; got != want {
		t.Fatalf("old replay: got %q, want %q", got, want)
	}
	if strings.Contains(got, "T03:06") || strings.Contains(got, "58693418") {
		t.Fatalf("raw timestamp or UUID in %q", got)
	}
	if card != cardCopy {
		t.Fatal("card text mutated")
	}
}

func TestEventTimeDST(t *testing.T) {
	la := mustLoad(t, "America/Los_Angeles")
	tests := []struct{ event, now, want string }{
		{"2026-07-21T18:00:00Z", "2026-07-21T20:00:00Z", "eleven this morning"},
		{"2026-12-21T18:00:00Z", "2026-12-21T21:00:00Z", "ten this morning"},
		{"2026-12-21T01:15:00Z", "2026-12-21T21:00:00Z", "five fifteen yesterday afternoon"},
		// Spring forward 2026-03-08 10:00Z is 03:00 PDT; fall back 2026-11-01 09:30Z is 01:30 PST.
		{"2026-03-08T10:00:00Z", "2026-03-08T20:00:00Z", "three this morning"},
		{"2026-11-01T09:30:00Z", "2026-11-01T20:00:00Z", "one thirty this morning"},
	}
	for _, tc := range tests {
		c := Context{Zone: la, Now: fixedClock(utc(t, tc.now))}
		got, ok := c.EventTime(utc(t, tc.event))
		if !ok || got != tc.want {
			t.Errorf("EventTime(%s) = %q,%v want %q", tc.event, got, ok, tc.want)
		}
	}
}

func TestEventTimeMidnightRollover(t *testing.T) {
	la := mustLoad(t, "America/Los_Angeles")
	event := utc(t, "2026-12-22T07:30:00Z") // Dec 21 23:30 local
	before := Context{Zone: la, Now: fixedClock(utc(t, "2026-12-22T07:50:00Z"))}
	after := Context{Zone: la, Now: fixedClock(utc(t, "2026-12-22T08:10:00Z"))} // Dec 22 00:10 local
	if got, _ := before.EventTime(event); got != "eleven thirty tonight" {
		t.Errorf("before midnight: %q", got)
	}
	if got, _ := after.EventTime(event); got != "eleven thirty last night" {
		t.Errorf("after midnight: %q", got)
	}
	if got, _ := after.EventTime(utc(t, "2026-12-22T20:00:00Z")); got != "noon today" {
		t.Errorf("noon: %q", got)
	}
	if got, _ := after.EventTime(utc(t, "2026-12-22T08:00:00Z")); got != "midnight today" {
		t.Errorf("midnight: %q", got)
	}
	// Different zones decide "today" independently.
	tokyo := Context{Zone: mustLoad(t, "Asia/Tokyo"), Now: fixedClock(utc(t, "2026-12-22T07:50:00Z"))}
	if got, _ := tokyo.EventTime(event); got != "four thirty this afternoon" {
		t.Errorf("tokyo: %q", got)
	}
}

func TestEventTimeOlderAndNoZone(t *testing.T) {
	la := mustLoad(t, "America/Los_Angeles")
	c := Context{Zone: la, Now: fixedClock(utc(t, "2026-12-22T20:00:00Z"))}
	if got, _ := c.EventTime(utc(t, "2026-12-19T23:00:00Z")); got != "three on Saturday afternoon" {
		t.Errorf("weekday: %q", got)
	}
	if got, ok := (Context{}).EventTime(utc(t, "2026-12-19T23:00:00Z")); ok || got != "" {
		t.Errorf("no zone converted: %q", got)
	}
}

func TestContextZeroValueConservative(t *testing.T) {
	var c Context
	if c.Zone != nil || c.ParentSnippet != "" || c.Focus != FocusUnknown {
		t.Fatalf("zero context not conservative: %+v", c)
	}
	if c.now().IsZero() {
		t.Fatal("zero context has no clock")
	}
}

func TestEventTimeJustAfterMidnightSameDay(t *testing.T) {
	la := mustLoad(t, "America/Los_Angeles")
	event := utc(t, "2026-12-22T08:15:00Z") // Dec 22 00:15 local
	soon := Context{Zone: la, Now: fixedClock(utc(t, "2026-12-22T08:30:00Z"))}
	if got, _ := soon.EventTime(event); got != "twelve fifteen tonight" {
		t.Errorf("now 00:30: %q", got)
	}
	later := Context{Zone: la, Now: fixedClock(utc(t, "2026-12-22T14:30:00Z"))}
	if got, _ := later.EventTime(event); got != "twelve fifteen last night" {
		t.Errorf("now 06:30: %q", got)
	}
}
