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

package voice

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
	_ "time/tzdata" // zones below must not depend on the host's zoneinfo

	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func qhPrefs(enabled bool, tz string, start, end *int) *store.VoiceProactivePreferences {
	return &store.VoiceProactivePreferences{
		QuietHoursEnabled: enabled,
		QuietTimezone:     tz,
		QuietStartMinute:  start,
		QuietEndMinute:    end,
	}
}

func qhInt(v int) *int { return &v }

func qhMin(h, m int) int { return h*60 + m }

// qhReference is an independent oracle written from the spec: wall-clock
// minute-of-day in the saved zone, [start,end) with overnight wrap, and
// fail-closed on any invalid configuration. It does not call IsInQuietHours or
// IsVerifiedTimezone.
func qhReference(enabled bool, tz string, start, end *int, now time.Time) bool {
	if !enabled {
		return false
	}
	name := strings.TrimSpace(tz)
	if name == "" || len(name) > 64 || strings.EqualFold(name, "local") {
		return true
	}
	loc, err := time.LoadLocation(name)
	if err != nil || start == nil || end == nil {
		return true
	}
	if *start < 0 || *start > 1439 || *end < 0 || *end > 1439 || *start == *end {
		return true
	}
	l := now.In(loc)
	cur := l.Hour()*60 + l.Minute()
	if *start < *end {
		return cur >= *start && cur < *end
	}
	return cur >= *start || cur < *end
}

func qhMustLoad(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	require.NoError(t, err)
	return loc
}

// qhAt builds an instant from a wall-clock reading in the named zone.
func qhAt(t *testing.T, zone string, y int, mo time.Month, d, h, mi, s, ns int) time.Time {
	t.Helper()
	return time.Date(y, mo, d, h, mi, s, ns, qhMustLoad(t, zone))
}

func TestQuietHoursMatrix_FailClosedConfiguration(t *testing.T) {
	now := time.Date(2027, 6, 15, 12, 0, 0, 0, time.UTC) // midday: outside every valid 22-07 window
	longZone := "America/New_York" + strings.Repeat("x", 49)
	require.Greater(t, len(longZone), maxProactiveTimezoneLen)

	cases := []struct {
		name  string
		prefs *store.VoiceProactivePreferences
	}{
		{"A1_empty_zone", qhPrefs(true, "", qhInt(qhMin(22, 0)), qhInt(qhMin(7, 0)))},
		{"A2_whitespace_zone", qhPrefs(true, "   \t", qhInt(qhMin(22, 0)), qhInt(qhMin(7, 0)))},
		{"A3_Local", qhPrefs(true, "Local", qhInt(qhMin(22, 0)), qhInt(qhMin(7, 0)))},
		{"A3_local", qhPrefs(true, "local", qhInt(qhMin(22, 0)), qhInt(qhMin(7, 0)))},
		{"A3_padded_LOCAL", qhPrefs(true, " LOCAL ", qhInt(qhMin(22, 0)), qhInt(qhMin(7, 0)))},
		{"A4_unknown_zone", qhPrefs(true, "Not/AZone", qhInt(qhMin(22, 0)), qhInt(qhMin(7, 0)))},
		{"A5_overlong_zone", qhPrefs(true, longZone, qhInt(qhMin(22, 0)), qhInt(qhMin(7, 0)))},
		{"A6_UTC_plus_5", qhPrefs(true, "UTC+5", qhInt(qhMin(22, 0)), qhInt(qhMin(7, 0)))},
		{"A6_GMT_minus_8", qhPrefs(true, "GMT-8", qhInt(qhMin(22, 0)), qhInt(qhMin(7, 0)))},
		{"A7_start_nil", qhPrefs(true, "UTC", nil, qhInt(qhMin(7, 0)))},
		{"A8_end_nil", qhPrefs(true, "UTC", qhInt(qhMin(22, 0)), nil)},
		{"A9_start_negative", qhPrefs(true, "UTC", qhInt(-1), qhInt(qhMin(7, 0)))},
		{"A10_start_1440", qhPrefs(true, "UTC", qhInt(1440), qhInt(qhMin(7, 0)))},
		{"A11_end_negative", qhPrefs(true, "UTC", qhInt(qhMin(22, 0)), qhInt(-1))},
		{"A12_end_1440", qhPrefs(true, "UTC", qhInt(qhMin(22, 0)), qhInt(1440))},
		{"A13_start_eq_end_zero", qhPrefs(true, "UTC", qhInt(0), qhInt(0))},
		{"A13_start_eq_end_600", qhPrefs(true, "UTC", qhInt(600), qhInt(600))},
		{"A13_start_eq_end_new_york", qhPrefs(true, "America/New_York", qhInt(600), qhInt(600))},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.True(t, IsInQuietHours(tc.prefs, now), "must fail closed outside any valid window")
			require.True(t, IsInQuietHours(tc.prefs, now.Add(11*time.Hour)), "fail-closed is independent of the instant")
		})
	}

	t.Run("A_nil_prefs_never_quiet", func(t *testing.T) {
		require.False(t, IsInQuietHours(nil, now))
	})

	t.Run("A14_disabled_never_quiet_even_when_invalid", func(t *testing.T) {
		for _, p := range []*store.VoiceProactivePreferences{
			qhPrefs(false, "", nil, nil),
			qhPrefs(false, "Not/AZone", qhInt(5), qhInt(5)),
			qhPrefs(false, "UTC", qhInt(0), qhInt(1439)),
		} {
			require.False(t, IsInQuietHours(p, now))
			require.False(t, IsInQuietHours(p, now.Add(11*time.Hour)))
		}
	})

	t.Run("fixed_offset_strings_are_not_verified", func(t *testing.T) {
		// Pin the observed LoadLocation result: these names are not in the
		// tzdata, so they are unverified rather than parsed as offsets.
		for _, tz := range []string{"UTC+5", "GMT-8", "+05:00", "UTC-03:00"} {
			_, err := time.LoadLocation(tz)
			require.Error(t, err, tz)
			require.False(t, IsVerifiedTimezone(tz), tz)
		}
	})

	t.Run("overlong_zone_is_unverified", func(t *testing.T) {
		require.False(t, IsVerifiedTimezone(longZone))
		require.False(t, IsVerifiedTimezone(strings.Repeat("a", maxProactiveTimezoneLen+1)))
	})
}

func TestQuietHoursMatrix_ZoneWhitespaceTrimParity(t *testing.T) {
	require.True(t, IsVerifiedTimezone(" America/New_York "))
	p := qhPrefs(true, " America/New_York ", qhInt(qhMin(22, 0)), qhInt(qhMin(7, 0)))
	// 23:00 New York (EDT, -4) = 03:00Z next day: quiet in New York.
	require.True(t, IsInQuietHours(p, time.Date(2027, 6, 16, 3, 0, 0, 0, time.UTC)))
	// 08:00Z is 04:00 in New York (quiet) but 08:00 in UTC (not quiet).
	require.True(t, IsInQuietHours(p, time.Date(2027, 6, 16, 8, 0, 0, 0, time.UTC)), "evaluated in New York, not UTC")
	require.False(t, IsInQuietHours(qhPrefs(true, "UTC", qhInt(qhMin(22, 0)), qhInt(qhMin(7, 0))), time.Date(2027, 6, 16, 8, 0, 0, 0, time.UTC)))
}

func TestQuietHoursMatrix_WindowEdges(t *testing.T) {
	type probe struct {
		h, m, s, ns int
		want        bool
	}
	windows := []struct {
		name       string
		start, end int
		probes     []probe
	}{
		{"overnight_22_07", qhMin(22, 0), qhMin(7, 0), []probe{
			{21, 59, 59, 999999999, false}, {22, 0, 0, 0, true}, {6, 59, 59, 999999999, true}, {7, 0, 0, 0, false},
			{21, 59, 0, 0, false}, {6, 59, 0, 0, true},
		}},
		{"same_day_09_17", qhMin(9, 0), qhMin(17, 0), []probe{
			{8, 59, 0, 0, false}, {9, 0, 0, 0, true}, {16, 59, 0, 0, true}, {17, 0, 0, 0, false},
		}},
		{"midnight_2330_0030", qhMin(23, 30), qhMin(0, 30), []probe{
			{23, 29, 0, 0, false}, {23, 30, 0, 0, true}, {0, 0, 0, 0, true}, {0, 29, 0, 0, true}, {0, 30, 0, 0, false},
		}},
		{"one_minute_0000_0001", 0, 1, []probe{{0, 0, 0, 0, true}, {0, 0, 59, 0, true}, {0, 1, 0, 0, false}}},
		{"last_minute_2359_0000", 1439, 0, []probe{{23, 58, 0, 0, false}, {23, 59, 0, 0, true}, {0, 0, 0, 0, false}}},
	}
	for _, zone := range []string{"UTC", "America/New_York"} {
		for _, w := range windows {
			t.Run(zone+"/"+w.name, func(t *testing.T) {
				p := qhPrefs(true, zone, qhInt(w.start), qhInt(w.end))
				for _, pr := range w.probes {
					// 2027-06-15 has no transition in either zone.
					at := qhAt(t, zone, 2027, time.June, 15, pr.h, pr.m, pr.s, pr.ns)
					require.Equal(t, pr.want, IsInQuietHours(p, at), "%02d:%02d:%02d.%09d", pr.h, pr.m, pr.s, pr.ns)
					require.Equal(t, pr.want, qhReference(true, zone, p.QuietStartMinute, p.QuietEndMinute, at))
				}
			})
		}
	}
}

// qhQuietSamples counts 15-minute elapsed-time samples that are quiet between
// local noon on (y,mo,d) and local noon on the next day, checking each against
// the independent reference.
func qhQuietSamples(t *testing.T, zone string, p *store.VoiceProactivePreferences, y int, mo time.Month, d int) (quiet int, elapsed time.Duration) {
	t.Helper()
	from := qhAt(t, zone, y, mo, d, 12, 0, 0, 0)
	to := qhAt(t, zone, y, mo, d+1, 12, 0, 0, 0)
	for at := from; at.Before(to); at = at.Add(15 * time.Minute) {
		got := IsInQuietHours(p, at)
		require.Equal(t, qhReference(true, zone, p.QuietStartMinute, p.QuietEndMinute, at), got, at.String())
		if got {
			quiet++
		}
	}
	return quiet, to.Sub(from)
}

func TestQuietHoursMatrix_DSTElapsedHoursNewYork(t *testing.T) {
	const zone = "America/New_York"
	p := qhPrefs(true, zone, qhInt(qhMin(22, 0)), qhInt(qhMin(7, 0)))

	// Derive the transition dates from the zone rules rather than by hand.
	_, springOff := qhAt(t, zone, 2027, time.March, 14, 12, 0, 0, 0).Zone()
	_, preSpringOff := qhAt(t, zone, 2027, time.March, 13, 12, 0, 0, 0).Zone()
	require.Equal(t, -5*3600, preSpringOff, "EST before spring-forward")
	require.Equal(t, -4*3600, springOff, "EDT after spring-forward")
	_, preFallOff := qhAt(t, zone, 2027, time.November, 6, 12, 0, 0, 0).Zone()
	_, fallOff := qhAt(t, zone, 2027, time.November, 7, 12, 0, 0, 0).Zone()
	require.Equal(t, -4*3600, preFallOff, "EDT before fall-back")
	require.Equal(t, -5*3600, fallOff, "EST after fall-back")

	cases := []struct {
		name         string
		mo           time.Month
		day          int
		wantQuiet    int
		wantElapsed  time.Duration
		wantQuietDur time.Duration
	}{
		{"spring_forward_8h", time.March, 13, 32, 23 * time.Hour, 8 * time.Hour},
		{"fall_back_10h", time.November, 6, 40, 25 * time.Hour, 10 * time.Hour},
		{"ordinary_9h", time.June, 15, 36, 24 * time.Hour, 9 * time.Hour},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			quiet, elapsed := qhQuietSamples(t, zone, p, 2027, tc.mo, tc.day)
			require.Equal(t, tc.wantElapsed, elapsed)
			require.Equal(t, tc.wantQuiet, quiet)
			require.Equal(t, tc.wantQuietDur, time.Duration(quiet)*15*time.Minute)
		})
	}
}

func TestQuietHoursMatrix_DSTWallClockSemantics(t *testing.T) {
	const zone = "America/New_York"
	utc := func(mo time.Month, d, h, m int) time.Time { return time.Date(2027, mo, d, h, m, 0, 0, time.UTC) }

	t.Run("spring_forward_gap_has_no_0200_wall_reading", func(t *testing.T) {
		// 06:59Z = 01:59 EST; 07:00Z = 03:00 EDT.
		a, b := utc(time.March, 14, 6, 59).In(qhMustLoad(t, zone)), utc(time.March, 14, 7, 0).In(qhMustLoad(t, zone))
		require.Equal(t, [2]int{1, 59}, [2]int{a.Hour(), a.Minute()})
		require.Equal(t, [2]int{3, 0}, [2]int{b.Hour(), b.Minute()})

		p := qhPrefs(true, zone, qhInt(qhMin(1, 30)), qhInt(qhMin(3, 30)))
		require.True(t, IsInQuietHours(p, utc(time.March, 14, 6, 59)))
		require.True(t, IsInQuietHours(p, utc(time.March, 14, 7, 0)))
		require.True(t, IsInQuietHours(p, utc(time.March, 14, 7, 29)))
		require.False(t, IsInQuietHours(p, utc(time.March, 14, 7, 30)), "03:30 EDT is the exclusive end")
		require.False(t, IsInQuietHours(p, utc(time.March, 14, 6, 29)), "01:29 EST precedes start")
	})

	t.Run("window_inside_spring_gap_is_never_quiet_that_day", func(t *testing.T) {
		// Current semantics, flagged for policy review: wall minutes 02:00-02:30
		// are never observed on 2027-03-14, so this window is skipped that day.
		p := qhPrefs(true, zone, qhInt(qhMin(2, 0)), qhInt(qhMin(2, 30)))
		for at := utc(time.March, 14, 5, 0); at.Before(utc(time.March, 15, 4, 0)); at = at.Add(time.Minute) {
			require.False(t, IsInQuietHours(p, at), at.String())
		}
		// The same window is quiet on an ordinary day.
		require.True(t, IsInQuietHours(p, utc(time.March, 15, 6, 15)), "02:15 EDT on 2027-03-15")
	})

	t.Run("start_inside_gap_begins_at_0300_wall", func(t *testing.T) {
		p := qhPrefs(true, zone, qhInt(qhMin(2, 30)), qhInt(qhMin(4, 0)))
		require.False(t, IsInQuietHours(p, utc(time.March, 14, 6, 59)), "01:59 EST")
		require.True(t, IsInQuietHours(p, utc(time.March, 14, 7, 0)), "03:00 EDT already past 02:30")
		require.False(t, IsInQuietHours(p, utc(time.March, 14, 8, 0)), "04:00 EDT")
	})

	t.Run("end_inside_gap_ends_at_0300_wall", func(t *testing.T) {
		// 01:30-02:30 on 2027-03-14: quiet 01:30-01:59 EST, then 07:00Z jumps
		// to 03:00 EDT (curMin=180 >= 150), ending quiet hours after 30 elapsed min.
		p := qhPrefs(true, zone, qhInt(qhMin(1, 30)), qhInt(qhMin(2, 30)))
		require.False(t, IsInQuietHours(p, utc(time.March, 14, 6, 29)), "01:29 EST precedes start")
		require.True(t, IsInQuietHours(p, utc(time.March, 14, 6, 30)), "01:30 EST inclusive start")
		require.True(t, IsInQuietHours(p, utc(time.March, 14, 6, 59)), "01:59 EST last minute before gap")
		require.False(t, IsInQuietHours(p, utc(time.March, 14, 7, 0)), "03:00 EDT past end inside gap")
		quiet := 0
		for at := utc(time.March, 14, 5, 0); at.Before(utc(time.March, 14, 9, 0)); at = at.Add(time.Minute) {
			got := IsInQuietHours(p, at)
			require.Equal(t, qhReference(true, zone, p.QuietStartMinute, p.QuietEndMinute, at), got, at.String())
			if got {
				quiet++
			}
		}
		require.Equal(t, 30, quiet, "01:30-02:30 spans 30 elapsed minutes across the spring-forward gap")
	})

	t.Run("fall_back_repeated_hour_is_quiet_twice", func(t *testing.T) {
		// 05:30Z = 01:30 EDT; 06:30Z = 01:30 EST (same wall reading twice).
		first, second := utc(time.November, 7, 5, 30), utc(time.November, 7, 6, 30)
		for _, at := range []time.Time{first, second} {
			l := at.In(qhMustLoad(t, zone))
			require.Equal(t, [2]int{1, 30}, [2]int{l.Hour(), l.Minute()})
		}
		require.True(t, IsInQuietHours(qhPrefs(true, zone, qhInt(qhMin(1, 30)), qhInt(qhMin(2, 30))), first))
		require.True(t, IsInQuietHours(qhPrefs(true, zone, qhInt(qhMin(1, 30)), qhInt(qhMin(2, 30))), second))

		p := qhPrefs(true, zone, qhInt(qhMin(1, 0)), qhInt(qhMin(1, 30)))
		quiet := 0
		for at := utc(time.November, 7, 4, 0); at.Before(utc(time.November, 7, 8, 0)); at = at.Add(time.Minute) {
			if IsInQuietHours(p, at) {
				quiet++
			}
		}
		require.Equal(t, 60, quiet, "a 30-minute wall window spans 60 elapsed minutes on the repeated hour")

		p = qhPrefs(true, zone, qhInt(0), qhInt(qhMin(1, 30)))
		require.True(t, IsInQuietHours(p, utc(time.November, 7, 5, 10)), "01:10 EDT")
		require.True(t, IsInQuietHours(p, utc(time.November, 7, 6, 10)), "01:10 EST")
		require.False(t, IsInQuietHours(p, utc(time.November, 7, 6, 30)), "01:30 EST is the exclusive end")
	})

	t.Run("fall_back_window_inside_repeated_hour_has_non_quiet_interlude", func(t *testing.T) {
		// 01:00-01:30 on 2027-11-07: quiet 01:00-01:29 EDT, non-quiet 01:30-01:59 EDT,
		// then re-enters quiet hours at 01:00-01:29 EST before ending at 01:30 EST.
		p := qhPrefs(true, zone, qhInt(qhMin(1, 0)), qhInt(qhMin(1, 30)))
		require.False(t, IsInQuietHours(p, utc(time.November, 7, 4, 59)), "00:59 EDT")
		require.True(t, IsInQuietHours(p, utc(time.November, 7, 5, 0)), "01:00 EDT first entry")
		require.True(t, IsInQuietHours(p, utc(time.November, 7, 5, 29)), "01:29 EDT")
		require.False(t, IsInQuietHours(p, utc(time.November, 7, 5, 30)), "01:30 EDT temporary non-quiet interlude starts")
		require.False(t, IsInQuietHours(p, utc(time.November, 7, 5, 59)), "01:59 EDT temporary non-quiet interlude continues")
		require.True(t, IsInQuietHours(p, utc(time.November, 7, 6, 0)), "01:00 EST re-enters quiet hours")
		require.True(t, IsInQuietHours(p, utc(time.November, 7, 6, 29)), "01:29 EST")
		require.False(t, IsInQuietHours(p, utc(time.November, 7, 6, 30)), "01:30 EST final exclusive end")
	})

	t.Run("fall_back_end_inside_repeated_hour_reenters_on_standard_time", func(t *testing.T) {
		// 00:00-01:30 on 2027-11-07: exits at 01:30 EDT, stays non-quiet through
		// 01:59 EDT, then re-enters quiet hours at 01:00 EST until 01:30 EST.
		p := qhPrefs(true, zone, qhInt(0), qhInt(qhMin(1, 30)))
		require.True(t, IsInQuietHours(p, utc(time.November, 7, 5, 29)), "01:29 EDT")
		require.False(t, IsInQuietHours(p, utc(time.November, 7, 5, 30)), "01:30 EDT temporary non-quiet interlude")
		require.False(t, IsInQuietHours(p, utc(time.November, 7, 5, 59)), "01:59 EDT still non-quiet before fallback")
		require.True(t, IsInQuietHours(p, utc(time.November, 7, 6, 0)), "01:00 EST re-enters quiet hours")
		require.True(t, IsInQuietHours(p, utc(time.November, 7, 6, 29)), "01:29 EST")
		require.False(t, IsInQuietHours(p, utc(time.November, 7, 6, 30)), "01:30 EST final exclusive end")
	})

	t.Run("fall_back_start_inside_repeated_hour_exits_temporarily_at_0100_est", func(t *testing.T) {
		// 01:30-03:00 on 2027-11-07: quiet 01:30-01:59 EDT, exits at 01:00-01:29 EST,
		// then re-enters at 01:30 EST until 03:00 EST.
		p := qhPrefs(true, zone, qhInt(qhMin(1, 30)), qhInt(qhMin(3, 0)))
		require.False(t, IsInQuietHours(p, utc(time.November, 7, 5, 29)), "01:29 EDT precedes start")
		require.True(t, IsInQuietHours(p, utc(time.November, 7, 5, 30)), "01:30 EDT first entry")
		require.True(t, IsInQuietHours(p, utc(time.November, 7, 5, 59)), "01:59 EDT")
		require.False(t, IsInQuietHours(p, utc(time.November, 7, 6, 0)), "01:00 EST temporary non-quiet interlude")
		require.False(t, IsInQuietHours(p, utc(time.November, 7, 6, 29)), "01:29 EST still non-quiet")
		require.True(t, IsInQuietHours(p, utc(time.November, 7, 6, 30)), "01:30 EST re-enters quiet hours")
		require.True(t, IsInQuietHours(p, utc(time.November, 7, 7, 59)), "02:59 EST")
		require.False(t, IsInQuietHours(p, utc(time.November, 7, 8, 0)), "03:00 EST exclusive end")
	})
}

func TestQuietHoursMatrix_FractionalOffsetAndSecondZones(t *testing.T) {
	t.Run("Asia_Kolkata_wall_minutes", func(t *testing.T) {
		p := qhPrefs(true, "Asia/Kolkata", qhInt(qhMin(22, 0)), qhInt(qhMin(7, 0)))
		// 16:29Z = 21:59 IST; 16:30Z = 22:00 IST; 01:29Z = 06:59 IST; 01:30Z = 07:00 IST.
		require.False(t, IsInQuietHours(p, time.Date(2027, 6, 15, 16, 29, 0, 0, time.UTC)))
		require.True(t, IsInQuietHours(p, time.Date(2027, 6, 15, 16, 30, 0, 0, time.UTC)))
		require.True(t, IsInQuietHours(p, time.Date(2027, 6, 16, 1, 29, 0, 0, time.UTC)))
		require.False(t, IsInQuietHours(p, time.Date(2027, 6, 16, 1, 30, 0, 0, time.UTC)))
	})

	t.Run("Australia_Lord_Howe_30_minute_dst_shift", func(t *testing.T) {
		const zone = "Australia/Lord_Howe"
		_, jan := qhAt(t, zone, 2027, time.January, 15, 12, 0, 0, 0).Zone()
		_, jul := qhAt(t, zone, 2027, time.July, 15, 12, 0, 0, 0).Zone()
		require.Equal(t, 30*60, jan-jul, "Lord Howe DST shifts by 30 minutes")
		p := qhPrefs(true, zone, qhInt(qhMin(22, 0)), qhInt(qhMin(7, 0)))
		for _, day := range []struct {
			mo time.Month
			d  int
		}{{time.January, 15}, {time.July, 15}} {
			require.False(t, IsInQuietHours(p, qhAt(t, zone, 2027, day.mo, day.d, 21, 59, 0, 0)))
			require.True(t, IsInQuietHours(p, qhAt(t, zone, 2027, day.mo, day.d, 22, 0, 0, 0)))
			require.True(t, IsInQuietHours(p, qhAt(t, zone, 2027, day.mo+0, day.d+1, 6, 59, 0, 0)))
			require.False(t, IsInQuietHours(p, qhAt(t, zone, 2027, day.mo, day.d+1, 7, 0, 0, 0)))
		}
	})

	t.Run("Australia_Sydney_southern_hemisphere_elapsed_hours", func(t *testing.T) {
		const zone = "Australia/Sydney"
		p := qhPrefs(true, zone, qhInt(qhMin(22, 0)), qhInt(qhMin(7, 0)))
		// 2027 AU: DST ends Sun 2027-04-04 03:00->02:00 (fall-back, 10h night);
		// begins Sun 2027-10-03 02:00->03:00 (spring-forward, 8h night).
		_, preEnd := qhAt(t, zone, 2027, time.April, 3, 12, 0, 0, 0).Zone()
		_, postEnd := qhAt(t, zone, 2027, time.April, 4, 12, 0, 0, 0).Zone()
		require.Equal(t, 11*3600, preEnd)
		require.Equal(t, 10*3600, postEnd)
		quiet, _ := qhQuietSamples(t, zone, p, 2027, time.April, 3)
		require.Equal(t, 40, quiet, "10 elapsed hours on the repeated-hour night")
		_, preStart := qhAt(t, zone, 2027, time.October, 2, 12, 0, 0, 0).Zone()
		_, postStart := qhAt(t, zone, 2027, time.October, 3, 12, 0, 0, 0).Zone()
		require.Equal(t, 10*3600, preStart)
		require.Equal(t, 11*3600, postStart)
		quiet, _ = qhQuietSamples(t, zone, p, 2027, time.October, 2)
		require.Equal(t, 32, quiet, "8 elapsed hours on the gap night")
	})
}

func TestQuietHoursMatrix_SavedZoneDecidesSameInstant(t *testing.T) {
	at := time.Date(2027, 6, 16, 3, 0, 0, 0, time.UTC) // 03:00 UTC = 23:00 EDT previous day
	start, end := qhInt(qhMin(22, 0)), qhInt(qhMin(7, 0))
	require.True(t, IsInQuietHours(qhPrefs(true, "UTC", start, end), at), "03:00 UTC is inside 22-07")
	require.True(t, IsInQuietHours(qhPrefs(true, "America/New_York", start, end), at), "23:00 EDT is inside 22-07")

	// An instant where the two saved zones disagree: 08:00Z is 08:00 UTC
	// (outside) but 04:00 EDT (inside).
	at = time.Date(2027, 6, 16, 8, 0, 0, 0, time.UTC)
	require.False(t, IsInQuietHours(qhPrefs(true, "UTC", start, end), at))
	require.True(t, IsInQuietHours(qhPrefs(true, "America/New_York", start, end), at))
	// And the opposite direction: 23:00Z is 23:00 UTC (inside) but 19:00 EDT (outside).
	at = time.Date(2027, 6, 15, 23, 0, 0, 0, time.UTC)
	require.True(t, IsInQuietHours(qhPrefs(true, "UTC", start, end), at))
	require.False(t, IsInQuietHours(qhPrefs(true, "America/New_York", start, end), at))
}

// qhHostZoneEnv tells a re-executed test binary which host zone its parent
// set in TZ, so the helper can confirm the runtime actually adopted it.
const qhHostZoneEnv = "QH_PRECEDENCE_HOST_ZONE"

func TestQuietHoursMatrix_PrecedenceSavedZoneOnly(t *testing.T) {
	// IsInQuietHours takes only the saved preferences and an instant, so no
	// browser-detected or negotiated conversational zone can reach it. These
	// cases additionally pin that the host zone (time.Local) never substitutes.
	// time.Local is process-global and read concurrently by the runtime (for
	// example os.Stat in the package memory guard), so each host zone runs in
	// its own test process with TZ set before the Go runtime starts.
	for _, host := range []string{"UTC", "America/New_York", "Asia/Tokyo"} {
		t.Run(host, func(t *testing.T) {
			cmd := exec.Command(os.Args[0],
				"-test.run=^TestQuietHoursMatrix_PrecedenceHostZoneHelper$",
				"-test.count=1", "-test.v", "-test.timeout=120s")
			env := make([]string, 0, len(os.Environ())+2)
			for _, kv := range os.Environ() {
				if strings.HasPrefix(kv, "TZ=") || strings.HasPrefix(kv, qhHostZoneEnv+"=") {
					continue
				}
				env = append(env, kv)
			}
			cmd.Env = append(env, "TZ="+host, qhHostZoneEnv+"="+host)
			out, err := cmd.CombinedOutput()
			require.NoError(t, err, "host zone helper failed; output:\n%s", out)
			require.Contains(t, string(out), "qh-observed-host-zone="+host+"\n",
				"helper did not observe host zone %s; output:\n%s", host, out)
			require.Contains(t, string(out), "--- PASS: TestQuietHoursMatrix_PrecedenceHostZoneHelper",
				"helper did not run and pass; output:\n%s", out)
		})
	}
}

// TestQuietHoursMatrix_PrecedenceHostZoneHelper runs only when re-executed by
// TestQuietHoursMatrix_PrecedenceSavedZoneOnly with TZ already set.
func TestQuietHoursMatrix_PrecedenceHostZoneHelper(t *testing.T) {
	host := os.Getenv(qhHostZoneEnv)
	if host == "" {
		t.Skip("helper process for TestQuietHoursMatrix_PrecedenceSavedZoneOnly")
	}
	at := time.Date(2027, 6, 16, 8, 0, 0, 0, time.UTC) // 04:00 EDT, 08:00 UTC, 17:00 Tokyo

	// Fail loudly unless the runtime adopted the requested host zone, by name
	// and by offset at the probe instant.
	require.Equal(t, host, time.Local.String(), "TZ=%s was not adopted as time.Local", host)
	_, wantOff := at.In(qhMustLoad(t, host)).Zone()
	_, gotOff := at.In(time.Local).Zone()
	require.Equal(t, wantOff, gotOff, "time.Local offset does not match %s", host)
	fmt.Printf("qh-observed-host-zone=%s\n", time.Local.String())

	start, end := qhInt(qhMin(22, 0)), qhInt(qhMin(7, 0))
	require.False(t, IsInQuietHours(qhPrefs(true, "UTC", start, end), at), "saved UTC wins; host=%s", host)
	require.True(t, IsInQuietHours(qhPrefs(true, "America/New_York", start, end), at), "saved NY wins; host=%s", host)
	require.False(t, IsInQuietHours(qhPrefs(true, "Asia/Tokyo", start, end), at), "saved Tokyo wins; host=%s", host)
	// Unset stays unset: no fallback to the host zone, UTC or anywhere else.
	require.True(t, IsInQuietHours(qhPrefs(true, "", start, end), at), "unset fails closed; host=%s", host)
	require.True(t, IsInQuietHours(qhPrefs(true, "Local", start, end), at), "Local fails closed; host=%s", host)
}

func TestQuietHoursMatrix_DifferentialOracle(t *testing.T) {
	zones := []string{
		"UTC", "America/New_York", "Europe/London", "Australia/Sydney", "Asia/Kolkata",
		"Australia/Lord_Howe", " America/New_York ", "", "Local", "Not/AZone", "UTC+5",
	}
	bounds := []*int{nil, qhInt(-1), qhInt(0), qhInt(1), qhInt(qhMin(7, 0)), qhInt(qhMin(9, 0)), qhInt(qhMin(17, 0)),
		qhInt(qhMin(22, 0)), qhInt(qhMin(23, 30)), qhInt(1439), qhInt(1440)}
	// Instants around both 2027 US transitions plus ordinary days, every 37
	// minutes so wall minutes and offsets are well mixed.
	var instants []time.Time
	for _, base := range []time.Time{
		time.Date(2027, 3, 13, 0, 0, 0, 0, time.UTC),
		time.Date(2027, 6, 15, 0, 0, 0, 0, time.UTC),
		time.Date(2027, 11, 6, 0, 0, 0, 0, time.UTC),
	} {
		for at := base; at.Before(base.Add(48 * time.Hour)); at = at.Add(37 * time.Minute) {
			instants = append(instants, at)
		}
	}
	checked := 0
	for _, enabled := range []bool{true, false} {
		for _, zone := range zones {
			for _, s := range bounds {
				for _, e := range bounds {
					p := qhPrefs(enabled, zone, s, e)
					for _, at := range instants {
						want := qhReference(enabled, zone, s, e, at)
						if got := IsInQuietHours(p, at); got != want {
							t.Fatalf("enabled=%v zone=%q start=%s end=%s at=%s: got %v want %v",
								enabled, zone, qhFmt(s), qhFmt(e), at.Format(time.RFC3339), got, want)
						}
						checked++
					}
				}
			}
		}
	}
	require.Greater(t, checked, 100000)
}

func qhFmt(v *int) string {
	if v == nil {
		return "nil"
	}
	return fmt.Sprint(*v)
}
