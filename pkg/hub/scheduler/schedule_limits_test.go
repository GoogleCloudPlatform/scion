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

package scheduler

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func createScheduleReq(name, cron string) CreateScheduleRequest {
	return CreateScheduleRequest{Name: name, CronExpr: cron, EventType: "message", AgentName: "all", Message: "ping"}
}

// TestSchedule_MinIntervalEnforced: a cron expression that can fire more
// often than server.hub.schedules.min_interval is refused on create, on a
// cron change and on resume.
func TestSchedule_MinIntervalEnforced(t *testing.T) {
	f := setupScheduleTest(t)
	f.deps.config.ScheduleMinInterval = 5 * time.Minute

	rec := f.doSchedule(t, f.admin, http.MethodPost, "", createScheduleReq("every-minute", "* * * * *"))
	assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "min_interval")

	rec = f.doSchedule(t, f.admin, http.MethodPost, "", createScheduleReq("burst", "0,1 * * * *"))
	assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())

	rec = f.doSchedule(t, f.admin, http.MethodPost, "", createScheduleReq("every-five", "*/5 * * * *"))
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var created store.Schedule
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&created))

	rec = f.doSchedule(t, f.admin, http.MethodPatch, created.ID, UpdateScheduleRequest{CronExpr: "* * * * *"})
	assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "min_interval")

	// A paused schedule from before the limit cannot be resumed as is.
	rec = f.doSchedule(t, f.admin, http.MethodPost, created.ID+"/pause", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	stored, err := f.store.GetSchedule(context.Background(), created.ID)
	require.NoError(t, err)
	stored.CronExpr = "* * * * *"
	require.NoError(t, f.store.UpdateSchedule(context.Background(), stored, store.ScheduleFieldMask{CronExpr: true}, stored.AuthorizationRevision, stored.AuthorizationRevision != 0, nil))
	rec = f.doSchedule(t, f.admin, http.MethodPost, created.ID+"/resume", nil)
	assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "min_interval")
	rec = f.doSchedule(t, f.admin, http.MethodPatch, created.ID, UpdateScheduleRequest{Status: store.ScheduleStatusActive})
	assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "min_interval")

	// Zero turns the check off.
	f.deps.config.ScheduleMinInterval = 0
	rec = f.doSchedule(t, f.admin, http.MethodPost, "", createScheduleReq("every-minute-ok", "* * * * *"))
	assert.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
}

// TestSchedule_ProjectQuota: server.hub.schedules.max_active_per_project
// caps the active recurring schedules of every kind in one project, on
// create, enable and resume.
func TestSchedule_ProjectQuota(t *testing.T) {
	f := setupScheduleTest(t)
	f.deps.config.ScheduleMaxActivePerProject = 2

	var ids []string
	for _, name := range []string{"q1", "q2"} {
		rec := f.doSchedule(t, f.admin, http.MethodPost, "", createScheduleReq(name, "0 * * * *"))
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		var sc store.Schedule
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&sc))
		ids = append(ids, sc.ID)
	}

	rec := f.doSchedule(t, f.admin, http.MethodPost, "", createScheduleReq("q3", "0 * * * *"))
	assert.Equal(t, http.StatusTooManyRequests, rec.Code, rec.Body.String())
	rec = f.doSchedule(t, f.admin, http.MethodPost, "", CreateScheduleRequest{
		Name: "q3-dispatch", CronExpr: "0 * * * *", EventType: "dispatch_agent", AgentName: "worker-q3",
	})
	assert.Equal(t, http.StatusTooManyRequests, rec.Code, "dispatch_agent schedules count against the same cap: %s", rec.Body.String())

	// Pausing one frees a slot; resuming it while the slot is taken is refused.
	rec = f.doSchedule(t, f.admin, http.MethodPost, ids[0]+"/pause", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	rec = f.doSchedule(t, f.admin, http.MethodPost, "", createScheduleReq("q3", "0 * * * *"))
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	rec = f.doSchedule(t, f.admin, http.MethodPost, ids[0]+"/resume", nil)
	assert.Equal(t, http.StatusTooManyRequests, rec.Code, rec.Body.String())
	rec = f.doSchedule(t, f.admin, http.MethodPatch, ids[0], UpdateScheduleRequest{Status: store.ScheduleStatusActive})
	assert.Equal(t, http.StatusTooManyRequests, rec.Code, rec.Body.String())

	// An edit of an already-active schedule is not refused by the cap.
	rec = f.doSchedule(t, f.admin, http.MethodPatch, ids[1], UpdateScheduleRequest{CronExpr: "30 * * * *"})
	assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
}
