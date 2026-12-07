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

package schedcron

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/cronzone"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/robfig/cron/v3"
)

// CronZonePrefixMessage is the user-facing error for a cron expression that
// carries a zone prefix. The zone is a separate schedule field instead.
const CronZonePrefixMessage = "zone prefixes (CRON_TZ=, TZ=) are not supported in cron expressions — remove the prefix and set the schedule's time zone instead"

// ErrCronZonePrefix is returned by ParseScheduleCron for an expression that
// begins with a CRON_TZ= or TZ= zone prefix.
var ErrCronZonePrefix = errors.New(CronZonePrefixMessage)

// scheduleCronParser is the standard 5-field parser used for every recurring
// schedule. Descriptors (@every, @daily, ...) are not enabled.
var scheduleCronParser = cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow)

// HasCronZonePrefix reports whether expr begins with a zone prefix. The check
// mirrors robfig/cron v3.0.1 Parser.Parse exactly: a case-sensitive
// strings.HasPrefix on the untrimmed expression.
func HasCronZonePrefix(expr string) bool {
	return strings.HasPrefix(expr, "CRON_TZ=") || strings.HasPrefix(expr, "TZ=")
}

// ParseScheduleCron parses a recurring schedule's cron expression. It is the
// only parser for schedule expressions in the hub: every create, update,
// enable, resume and evaluation goes through it.
//
// A zone prefix is rejected with ErrCronZonePrefix; the zone is the
// schedule's separate time zone field. The returned schedule is pinned to
// UTC: cronzone.Next uses it as a naive wall clock and maps the result into
// the schedule's zone (ScheduleNextRun). Pinning also keeps the result
// independent of the process zone: robfig/cron captures time.Local when no
// prefix is given, and a time.Local schedule evaluates in the zone of the
// time passed to Next.
func ParseScheduleCron(expr string) (cron.Schedule, error) {
	if HasCronZonePrefix(expr) {
		return nil, ErrCronZonePrefix
	}
	sched, err := scheduleCronParser.Parse(expr)
	if err != nil {
		return nil, err
	}
	if spec, ok := sched.(*cron.SpecSchedule); ok {
		spec.Location = time.UTC
	}
	return sched, nil
}

// NormalizeScheduleTimeZone validates a schedule time zone name and returns
// the value to store: "" for UTC (an empty name or "UTC"), otherwise the
// name as given. Every error matches cronzone.ErrInvalidZone.
func NormalizeScheduleTimeZone(name string) (string, error) {
	loc, err := cronzone.ValidateZone(name)
	if err != nil {
		return "", err
	}
	if loc == time.UTC {
		return "", nil
	}
	return name, nil
}

// ScheduleNextRun returns the first run of a recurring schedule strictly
// after `after`, as a UTC instant. The expression goes through
// ParseScheduleCron (so zone prefixes stay refused) and is evaluated in the
// schedule's time zone; an empty zone is UTC and gives exactly the UTC-only
// result. The error is a ParseScheduleCron error or a zone error matching
// cronzone.ErrInvalidZone; writeScheduleTimingError writes either.
func ScheduleNextRun(expr, zone string, after time.Time) (time.Time, error) {
	sched, err := ParseScheduleCron(expr)
	if err != nil {
		return time.Time{}, err
	}
	loc, err := cronzone.ValidateZone(zone)
	if err != nil {
		return time.Time{}, err
	}
	return cronzone.Next(sched, loc, after), nil
}

// ErrScheduleQuota refuses another active recurring schedule in a project
// that is at the hub's limit.
var ErrScheduleQuota = errors.New("recurring schedule quota exceeded")

// CronMinGap returns a lower bound on the time between two consecutive
// fires of sched, from its minute and hour fields alone: the smallest gap
// between the times of day it can fire at, including the gap from the last
// one of a day to the first one of the next. Day-of-month, month and
// day-of-week restrictions only remove fires, so the real minimum interval
// is never shorter. The gap is on the schedule's wall clock; a daylight
// saving jump can shorten one fire's interval once. A schedule that is not
// a standard cron spec returns 0.
func CronMinGap(sched cron.Schedule) time.Duration {
	spec, ok := sched.(*cron.SpecSchedule)
	if !ok {
		return 0
	}
	var fires []int // minutes of the day, ascending
	for h := 0; h < 24; h++ {
		if spec.Hour&(1<<uint(h)) == 0 {
			continue
		}
		for m := 0; m < 60; m++ {
			if spec.Minute&(1<<uint(m)) != 0 {
				fires = append(fires, h*60+m)
			}
		}
	}
	if len(fires) == 0 {
		return 0
	}
	// Wrap-around: the last fire of one day to the first of the next.
	minGap := 24*60 - fires[len(fires)-1] + fires[0]
	for i := 1; i < len(fires); i++ {
		if g := fires[i] - fires[i-1]; g < minGap {
			minGap = g
		}
	}
	return time.Duration(minGap) * time.Minute
}

// ScheduleQuotaCheck refuses another active recurring schedule when the
// project already has the hub's maximum (0: no maximum). snap holds the
// project's other active recurring schedules of every kind
// (ActiveSchedulesAllKinds), read under the per-project quota lock.
func ScheduleQuotaCheck(snap store.ScheduledExecQuotaSnapshot, maxActive int) error {
	if maxActive > 0 && snap.ActiveSchedulesAllKinds >= maxActive {
		return fmt.Errorf("%w: at most %d active recurring schedules per project (server.hub.schedules.max_active_per_project)", ErrScheduleQuota, maxActive)
	}
	return nil
}
