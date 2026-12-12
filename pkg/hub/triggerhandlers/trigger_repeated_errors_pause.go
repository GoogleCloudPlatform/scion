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
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// TriggerAutoPauseThreshold and TriggerAutoPauseWindow define the default
// repeated-error auto-pause policy (ptone/scion#8587). Kept as single constants
// so the default can be adjusted in one place.
const (
	TriggerAutoPauseThreshold    = 5
	TriggerAutoPauseWindow       = store.TriggerAutoPauseWindow
	TriggerMutationTypeAutoPause = "trigger_auto_paused"
)

// PauseTriggerForRepeatedErrors re-reads the trigger and pauses it with
// repeated_errors when it is active and its consecutive error run has reached
// threshold, writing a content-free trigger_auto_paused mutation audit in the
// same transaction as the CAS status write. System cascade: no principal or
// request parameters. Returns the post-CAS trigger snapshot when paused.
func (svc Service) PauseTriggerForRepeatedErrors(ctx context.Context, triggerID string, threshold int, log *slog.Logger) (*store.Trigger, bool) {
	if svc.d == nil || triggerID == "" || threshold <= 0 {
		return nil, false
	}
	st := svc.d.Store()
	if st == nil {
		return nil, false
	}
	if log == nil {
		log = svc.Logger()
	}

	tr, err := st.GetTrigger(ctx, triggerID)
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			log.Warn("Failed to read trigger for repeated-error auto-pause",
				"trigger_id", triggerID, "error", err)
		}
		return nil, false
	}
	if tr == nil || tr.Status != store.TriggerStatusActive || tr.ConsecutiveErrorCount < threshold {
		return nil, false
	}

	stillMatches := func(cur store.Trigger) bool {
		return cur.Status == store.TriggerStatusActive && cur.ConsecutiveErrorCount >= threshold
	}
	pausedTr, ok := svc.pauseRepeatedErrorWithAudit(
		ctx,
		st,
		*tr,
		threshold,
		stillMatches,
		log,
		"Failed to auto-pause trigger after repeated errors",
	)
	if !ok || pausedTr == nil {
		return nil, false
	}

	log.Info("trigger auto-paused",
		"trigger_id", pausedTr.ID,
		"project_id", pausedTr.ProjectID,
		"status_reason", store.TriggerStatusReasonRepeatedErrors,
		"consecutive_errors", pausedTr.ConsecutiveErrorCount,
		"last_fire_status", pausedTr.LastFireStatus,
	)
	return pausedTr, true
}

func (svc Service) pauseRepeatedErrorWithAudit(
	ctx context.Context,
	st store.Store,
	tr store.Trigger,
	threshold int,
	stillMatches func(store.Trigger) bool,
	log *slog.Logger,
	failMsg string,
) (*store.Trigger, bool) {
	for attempt := 1; attempt <= TriggerAutoPauseMaxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			log.Warn(failMsg, "trigger_id", tr.ID, "error", err)
			return nil, false
		}
		audit := svc.d.NewTriggerAudit(ctx, TriggerMutationTypeAutoPause, tr.ID)
		if audit == nil {
			log.Warn(failMsg+": failed to construct mutation audit", "trigger_id", tr.ID)
			return nil, false
		}
		afterBytes, _ := json.Marshal(map[string]any{
			"trigger_id":         tr.ID,
			"trigger_name":       tr.Name,
			"project_id":         tr.ProjectID,
			"status_reason":      store.TriggerStatusReasonRepeatedErrors,
			"consecutive_errors": tr.ConsecutiveErrorCount,
			"last_fire_status":   tr.LastFireStatus,
			"threshold":          threshold,
			"window_seconds":     int(TriggerAutoPauseWindow / time.Second),
		})
		audit.AfterSummary = string(afterBytes)

		err := st.WithTx(ctx, func(tx store.Store) error {
			if pErr := svc.PauseTriggerWithReason(ctx, tx, tr, store.TriggerStatusReasonRepeatedErrors); pErr != nil {
				return pErr
			}
			return tx.CreateMutationAudit(ctx, audit)
		})
		switch {
		case err == nil:
			paused := tr
			paused.Status = store.TriggerStatusPaused
			paused.StatusReason = store.TriggerStatusReasonRepeatedErrors
			paused.Revision = tr.Revision + 1
			return &paused, true
		case errors.Is(err, store.ErrNotFound):
			return nil, false
		case errors.Is(err, store.ErrRevisionConflict):
			if attempt == TriggerAutoPauseMaxAttempts {
				log.Warn(failMsg+": revision conflict retry limit exhausted",
					"trigger_id", tr.ID, "attempts", attempt, "error", err)
				return nil, false
			}
			fresh, gErr := st.GetTrigger(ctx, tr.ID)
			if errors.Is(gErr, store.ErrNotFound) {
				return nil, false
			}
			if gErr != nil {
				log.Warn(failMsg, "trigger_id", tr.ID, "error", gErr)
				return nil, false
			}
			if fresh == nil || !stillMatches(*fresh) {
				return nil, false
			}
			tr = *fresh
		default:
			log.Warn(failMsg, "trigger_id", tr.ID, "error", err)
			return nil, false
		}
	}
	return nil, false
}
