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

//go:build !no_sqlite

package schedcron

import (
	"testing"
	"time"
	_ "time/tzdata" // zones below must not depend on the host's zoneinfo

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseScheduleCron(t *testing.T) {
	prefixedExprs := []string{
		"CRON_TZ=Asia/Tokyo 0 9 * * *",
		"TZ=Asia/Tokyo 0 9 * * *",
	}
	for _, expr := range prefixedExprs {
		_, err := ParseScheduleCron(expr)
		assert.ErrorIs(t, err, ErrCronZonePrefix, expr)
	}

	// robfig's own prefix check is case-sensitive; a lowercase prefix is not
	// a zone prefix, just an invalid expression.
	_, err := ParseScheduleCron("cron_tz=Asia/Tokyo 0 9 * * *")
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrCronZonePrefix)

	// Descriptors have never been enabled at the hub parse sites; that is
	// unchanged.
	for _, expr := range []string{"@every 1h", "@daily"} {
		_, err := ParseScheduleCron(expr)
		require.Error(t, err, expr)
		assert.NotErrorIs(t, err, ErrCronZonePrefix, expr)
		assert.Contains(t, err.Error(), "parser does not accept descriptors", expr)
	}

	// Plain expressions evaluate in UTC whatever the zone of the time passed
	// to Next (robfig would otherwise use that zone for a time.Local spec).
	sched, err := ParseScheduleCron("0 9 * * *")
	require.NoError(t, err)
	for _, zone := range []string{"UTC", "Asia/Tokyo", "Asia/Kathmandu", "America/New_York"} {
		loc, err := time.LoadLocation(zone)
		require.NoError(t, err)
		from := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC).In(loc)
		next := sched.Next(from).UTC()
		assert.Equal(t, time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC), next, zone)
	}
}

func TestCronMinGap(t *testing.T) {
	for _, tc := range []struct {
		expr string
		want time.Duration
	}{
		{"* * * * *", time.Minute},
		{"*/5 * * * *", 5 * time.Minute},
		{"*/7 * * * *", 4 * time.Minute}, // :56 -> :00 of the next hour
		{"0,1 * * * *", time.Minute},
		{"0 * * * *", time.Hour},
		{"0 */6 * * *", 6 * time.Hour},
		{"0 9 * * 1-5", 24 * time.Hour},
		{"0,55 0,23 * * *", 5 * time.Minute}, // 23:55 -> 00:00
		{"30 2 1 1 *", 24 * time.Hour},       // lower bound: day fields ignored
	} {
		sched, err := ParseScheduleCron(tc.expr)
		require.NoError(t, err, tc.expr)
		assert.Equal(t, tc.want, CronMinGap(sched), tc.expr)
	}
}
