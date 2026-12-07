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

package hub

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/GoogleCloudPlatform/scion/pkg/cronzone"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/schedcron"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// zonePrefixPassBatchSize is the number of rows pauseZonePrefixedSchedules
// fetches per batch. It is a variable so tests can force several batches.
var zonePrefixPassBatchSize = 200

// pauseZonePrefixedSchedules pauses every active schedule whose cron
// expression carries a zone prefix (CRON_TZ=, TZ=). Such expressions are no
// longer supported; pausing makes the change visible and reversible (the user
// edits the expression to UTC and resumes it) instead of silently shifting
// the fire time. It runs once per process before the scheduler starts and
// logs one warning per paused schedule. It is idempotent: a second run finds
// no active prefixed rows.
//
// The pass does not page through ListSchedules: that keyset is on created,
// and on SQLite legacy timestamps written in a non-UTC zone can make it skip
// rows or stop advancing. Instead it repeatedly fetches a batch of active
// prefixed rows and pauses them, which removes them from the next fetch.
// Rows that are fetched but not paused (the pause failed, or the store's
// prefix match was looser than hasCronZonePrefix) are excluded from later
// fetches. Every ID is handled at most once: a batch that contains no ID
// the pass has not already handled (for example because a pause reported
// success without taking effect) stops the loop with an error. Each
// iteration therefore handles at least one new row or ends the pass, so it
// terminates after at most one iteration per candidate row. Errors are
// logged, not returned; the evaluator backstop in executeSchedule covers any
// row this pass misses.
func (s *Server) pauseZonePrefixedSchedules(ctx context.Context) {
	log := slog.With("subsystem", "scheduler")
	// seen holds every ID this pass has handled (paused, failed or not a
	// zone prefix). Only failed and non-prefix IDs go to the store as
	// excludeIDs, keeping its parameter list small; paused rows drop out
	// of the query on their own.
	seen := make(map[string]struct{})
	var excludeIDs []string
	paused, failed := 0, 0
	for {
		batch, err := s.store.ListActiveZonePrefixedSchedules(ctx, zonePrefixPassBatchSize, excludeIDs)
		if err != nil {
			log.Error("schedule zone-prefix check: failed to list active schedules", "error", err)
			return
		}
		if len(batch) == 0 {
			break
		}
		progressed := false
		for _, sched := range batch {
			if _, ok := seen[sched.ID]; ok {
				continue
			}
			progressed = true
			seen[sched.ID] = struct{}{}
			if !hasCronZonePrefix(sched.CronExpr) {
				excludeIDs = append(excludeIDs, sched.ID)
				continue
			}
			if err := s.store.UpdateScheduleStatus(ctx, sched.ID, store.ScheduleStatusPaused, store.ScheduleStatusReasonCronZoneUnsupported); err != nil {
				log.Error("schedule zone-prefix check: failed to pause schedule",
					"schedule_id", sched.ID, "project_id", sched.ProjectID,
					"cron_expr", sched.CronExpr, "error", err)
				failed++
				excludeIDs = append(excludeIDs, sched.ID)
				continue
			}
			paused++
			log.Warn("schedule paused: cron zone prefixes are not supported; remove the prefix, set the schedule's time zone, and resume",
				"schedule_id", sched.ID, "project_id", sched.ProjectID,
				"cron_expr", sched.CronExpr)
		}
		if !progressed {
			// The store returned only rows already handled, for example
			// a pause that reported success but did not take effect.
			// Stop rather than spin at startup.
			log.Error("schedule zone-prefix check: stopped, the store returned no new rows; "+
				"check store health, and on a SQLite hub upgraded from a non-UTC zone restart the hub "+
				"so the startup utc-timestamp-normalize pass can complete", "paused", paused)
			break
		}
	}
	if paused > 0 {
		log.Warn("schedule zone-prefix check: paused schedules with unsupported zone prefixes", "count", paused)
	}
	if failed > 0 {
		log.Error("schedule zone-prefix check: some prefixed schedules could not be paused; "+
			"the evaluator pauses them when they next fall due", "count", failed)
	}
}

// startScheduler pauses zone-prefixed schedules and then starts the
// scheduler, so the evaluator's first tick never sees an active prefixed row.
func (s *Server) startScheduler(ctx context.Context) {
	s.pauseZonePrefixedSchedules(ctx)
	s.recoverAbandonedDetachedFiresOnStart(ctx)
	s.scheduler.Start(ctx)
}

// writeScheduleTimingError writes the 400 response for an error from
// scheduleNextRun or normalizeScheduleTimeZone.
func writeScheduleTimingError(w http.ResponseWriter, err error) {
	if errors.Is(err, cronzone.ErrInvalidZone) {
		ValidationError(w, err.Error(), map[string]interface{}{"field": "timeZone"})
		return
	}
	writeCronParseError(w, err)
}

// writeCronParseError writes the 400 response for a cron expression that
// parseScheduleCron rejected.
func writeCronParseError(w http.ResponseWriter, err error) {
	if errors.Is(err, schedcron.ErrCronZonePrefix) {
		ValidationError(w, cronZonePrefixMessage, nil)
		return
	}
	ValidationError(w, fmt.Sprintf("invalid cron expression: %v", err), nil)
}
