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

// Aliases for symbols moved to
// github.com/GoogleCloudPlatform/scion/pkg/hub/scheduler
// by hack/pkgmove, so existing references in package hub keep compiling.

import (
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/firepayload"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/scheduler"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type (
	CreateScheduleRequest       = scheduler.CreateScheduleRequest
	CreateScheduledEventRequest = scheduler.CreateScheduledEventRequest
	ListScheduledEventsResponse = scheduler.ListScheduledEventsResponse
	ListSchedulesResponse       = scheduler.ListSchedulesResponse
	RunNowOutcome               = scheduler.RunNowOutcome
	RunNowStatus                = scheduler.RunNowStatus
	ScheduleResponse            = scheduler.ScheduleResponse
	ScheduledEventResponse      = scheduler.ScheduledEventResponse
	ScheduledExecOutputResponse = scheduler.ScheduledExecOutputResponse
	SchedulerConfig             = scheduler.SchedulerConfig
	SchedulerEngine             = scheduler.SchedulerEngine
	UpdateScheduleRequest       = scheduler.UpdateScheduleRequest
	schedulerService            = scheduler.Service
	schedulerServiceDeps        = scheduler.Deps
)

const (
	RunNowStatusAccepted         = scheduler.RunNowStatusAccepted
	RunNowStatusCompleted        = scheduler.RunNowStatusCompleted
	RunNowStatusConflict         = scheduler.RunNowStatusConflict
	RunNowStatusStoreError       = scheduler.RunNowStatusStoreError
	RunNowStatusUnavailable      = scheduler.RunNowStatusUnavailable
	ScheduleListScopeCaller      = scheduler.ScheduleListScopeCaller
	scheduleCreatorPausePageSize = scheduler.ScheduleCreatorPausePageSize
)

func newSchedulerService(p0 scheduler.Deps) scheduler.Service {
	return scheduler.New(p0)
}

func scheduleResponses(p0 firepayload.Revealer, p1 []store.Schedule) []scheduler.ScheduleResponse {
	return scheduler.ScheduleResponses(p0, p1)
}
