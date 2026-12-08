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
// github.com/GoogleCloudPlatform/scion/pkg/hub/internal/schedcron
// by hack/pkgmove, so existing references in package hub keep compiling.

import (
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/schedcron"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	cron "github.com/robfig/cron/v3"
)

const (
	cronZonePrefixMessage = schedcron.CronZonePrefixMessage
)

func cronMinGap(p0 cron.Schedule) time.Duration {
	return schedcron.CronMinGap(p0)
}

func hasCronZonePrefix(p0 string) bool {
	return schedcron.HasCronZonePrefix(p0)
}

func normalizeScheduleTimeZone(p0 string) (string, error) {
	return schedcron.NormalizeScheduleTimeZone(p0)
}

func parseScheduleCron(p0 string) (cron.Schedule, error) {
	return schedcron.ParseScheduleCron(p0)
}

func scheduleNextRun(p0 string, p1 string, p2 time.Time) (time.Time, error) {
	return schedcron.ScheduleNextRun(p0, p1, p2)
}

func scheduleQuotaCheck(p0 store.ScheduledExecQuotaSnapshot, p1 int) error {
	return schedcron.ScheduleQuotaCheck(p0, p1)
}
