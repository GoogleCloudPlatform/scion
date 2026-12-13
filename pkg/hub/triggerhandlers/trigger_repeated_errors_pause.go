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

package triggerhandlers

import (
	"context"
	"errors"
	"log/slog"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// TriggerAutoPauseThreshold and TriggerAutoPauseWindow define the default
// repeated-error auto-pause policy (ptone/scion#8587). Kept as single constants
// so the default can be adjusted in one place.
const (
	TriggerAutoPauseThreshold = 5
	TriggerAutoPauseWindow    = store.TriggerAutoPauseWindow
)

// PauseTriggerForRepeatedErrors re-reads the trigger and pauses it with
// repeated_errors when it is active and its consecutive error run has reached
// threshold. System cascade: no principal or request parameters.
func (svc Service) PauseTriggerForRepeatedErrors(ctx context.Context, triggerID string, threshold int, log *slog.Logger) (paused bool) {
	if svc.d == nil || triggerID == "" || threshold <= 0 {
		return false
	}
	ts, ok := svc.d.Store().(store.TriggerStore)
	if !ok || ts == nil {
		return false
	}
	if log == nil {
		log = svc.Logger()
	}

	tr, err := ts.GetTrigger(ctx, triggerID)
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			log.Warn("Failed to read trigger for repeated-error auto-pause",
				"trigger_id", triggerID, "error", err)
		}
		return false
	}
	if tr == nil || tr.Status != store.TriggerStatusActive || tr.ConsecutiveErrorCount < threshold {
		return false
	}

	stillMatches := func(cur store.Trigger) bool {
		return cur.Status == store.TriggerStatusActive && cur.ConsecutiveErrorCount >= threshold
	}
	if !svc.pauseTriggerWithRetry(
		ctx,
		ts,
		*tr,
		store.TriggerStatusReasonRepeatedErrors,
		stillMatches,
		log,
		"Failed to auto-pause trigger after repeated errors",
	) {
		return false
	}

	log.Info("trigger auto-paused",
		"trigger_id", tr.ID,
		"project_id", tr.ProjectID,
		"status_reason", store.TriggerStatusReasonRepeatedErrors,
		"consecutive_errors", tr.ConsecutiveErrorCount,
		"last_fire_status", tr.LastFireStatus,
	)
	return true
}
