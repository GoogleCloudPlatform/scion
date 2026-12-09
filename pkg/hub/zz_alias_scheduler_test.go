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
	"context"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/firepayload"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/scheduler"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func buildScheduleResponse(p0 firepayload.Revealer, p1 store.Schedule) scheduler.ScheduleResponse {
	return scheduler.BuildScheduleResponse(p0, p1)
}

func buildScheduledEventResponse(p0 firepayload.Revealer, p1 store.ScheduledEvent, p2 map[string]store.ScheduledExecRun) scheduler.ScheduledEventResponse {
	return scheduler.BuildScheduledEventResponse(p0, p1, p2)
}

func scheduleRowView(p0 *store.Schedule) firepayload.ScheduledRowView {
	return scheduler.ScheduleRowView(p0)
}

func visibleScheduledRows[T any](p0 context.Context, p1 scheduler.Service, p2 string, p3 []T, p4 int, p5 func(*T) firepayload.ScheduledRowView) ([]T, int) {
	return scheduler.VisibleScheduledRows[T](p0, p1, p2, p3, p4, p5)
}
