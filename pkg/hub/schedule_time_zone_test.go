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

package hub

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"
	_ "time/tzdata" // the zones below must not depend on the host's zoneinfo

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Per-schedule time zones (ptone/scion#6771). The wall-clock and daylight
// saving rules are tested in pkg/cronzone; these tests cover the hub
// surfaces: validation, storage, the update semantics, re-attribution, and
// that every next-run computation uses the stored zone.

// createZonedSchedule creates a message schedule through the API and
// returns the decoded response.
func createZonedSchedule(t *testing.T, srv *Server, projectID, name, cronExpr, zone string) store.Schedule {
	t.Helper()
	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+projectID+"/schedules",
		CreateScheduleRequest{
			Name: name, CronExpr: cronExpr, TimeZone: zone, EventType: "message",
			AgentName: "worker", Message: "hello",
		})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var created store.Schedule
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&created))
	return created
}

// assertLocalRun checks that next is a UTC instant at hh:mm local time in zone.
func assertLocalRun(t *testing.T, next *time.Time, zone string, hh, mm int) {
	t.Helper()
	require.NotNil(t, next)
	loc, err := time.LoadLocation(zone)
	require.NoError(t, err)
	local := next.In(loc)
	assert.Equal(t, hh, local.Hour(), "local hour of %v in %s", next, zone)
	assert.Equal(t, mm, local.Minute(), "local minute of %v in %s", next, zone)
	assert.True(t, next.After(time.Now().Add(-time.Minute)), "next run %v is in the future", next)
}

// Reclassified W (stays in pkg/hub): directly exercises layer-C (*Server).executeSchedule.
func TestScheduleTimeZone_Evaluator(t *testing.T) {
	srv, s, projectID := setupScheduleTest(t)
	ctx := context.Background()

	// A due zoned schedule: the evaluator computes the next run in its zone.
	created := createZonedSchedule(t, srv, projectID, "zoned-eval", "20 8 * * *", "Europe/Berlin")
	row, err := s.GetSchedule(ctx, created.ID)
	require.NoError(t, err)
	srv.executeSchedule(ctx, *row, time.Now().UTC())
	srv.scheduledDetachedFires.wg.Wait()
	got, err := s.GetSchedule(ctx, created.ID)
	require.NoError(t, err)
	assertLocalRun(t, got.NextRunAt, "Europe/Berlin", 8, 20)
	assert.NotContains(t, got.LastRunError, "time zone")

	// A stored zone that no longer resolves records an error instead of
	// firing, the same way an invalid expression does.
	// The row is created through the API (so its authority is recorded) and
	// the zone is then written straight to the store, bypassing validation.
	badCreated := createZonedSchedule(t, srv, projectID, "bad-zone", "0 * * * *", "")
	bad, err := s.GetSchedule(ctx, badCreated.ID)
	require.NoError(t, err)
	bad.TimeZone = "Gone/Away"
	require.NoError(t, s.UpdateSchedule(ctx, bad, store.ScheduleFieldMask{TimeZone: true},
		bad.AuthorizationRevision, bad.AuthorizationRevision != 0, nil))
	bad, err = s.GetSchedule(ctx, badCreated.ID)
	require.NoError(t, err)
	require.Equal(t, "Gone/Away", bad.TimeZone)
	srv.executeSchedule(ctx, *bad, time.Now().UTC())
	got, err = s.GetSchedule(ctx, bad.ID)
	require.NoError(t, err)
	assert.Contains(t, got.LastRunError, `invalid schedule time zone: unknown time zone "Gone/Away"`)
	events, err := s.ListScheduledEvents(ctx, store.ScheduledEventFilter{ProjectID: projectID, ScheduleID: bad.ID}, store.ListOptions{})
	require.NoError(t, err)
	assert.Empty(t, events.Items, "no event is materialized for an invalid zone")
}
