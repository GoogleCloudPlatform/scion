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

package scheduler

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/schedcron"
)

// Recurring schedule limits (server.hub.schedules): a minimum interval
// between fires and a per-project cap on active recurring schedules. Both
// apply to every kind of recurring schedule (message, dispatch_agent, exec)
// and to every author, and are checked whenever a schedule is armed: on
// create, on a cron change, and on enable or resume. Schedules that are
// already active are not changed when the settings change.

// CheckScheduleFrequency refuses (400) a cron expression that can fire more
// often than the hub's minimum interval. The expression must already have
// been parsed successfully; a parse failure here is reported the same way.
func (svc Service) CheckScheduleFrequency(w http.ResponseWriter, expr string) bool {
	if svc.d == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "Scheduler service unavailable", nil)
		return false
	}
	minInterval := svc.d.Config().ScheduleMinInterval
	if minInterval <= 0 {
		return true
	}
	sched, err := schedcron.ParseScheduleCron(expr)
	if err != nil {
		writeCronParseError(w, err)
		return false
	}
	if gap := schedcron.CronMinGap(sched); gap < minInterval {
		apierr.ValidationError(w, fmt.Sprintf("cron expression %q can fire every %s; this hub allows recurring schedules at most every %s (server.hub.schedules.min_interval)",
			expr, gap, minInterval), nil)
		return false
	}
	return true
}

// writeScheduleQuotaError writes the 429 for an exec or recurring schedule
// quota refusal and reports whether err was one.
func (svc Service) writeScheduleQuotaError(w http.ResponseWriter, err error) bool {
	if (svc.d != nil && svc.d.IsScheduledExecQuotaError(err)) || errors.Is(err, schedcron.ErrScheduleQuota) {
		apierr.WriteError(w, http.StatusTooManyRequests, apierr.ErrCodeQuotaExceeded, err.Error(), nil)
		return true
	}
	return false
}
