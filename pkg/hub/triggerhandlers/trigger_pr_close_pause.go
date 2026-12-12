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
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// ciPresetMatchForm captures the subset of a stored trigger's MatchForm JSON
// needed to identify a per-PR preset trigger without parsing CEL.
type ciPresetMatchForm struct {
	Preset string         `json:"preset"`
	Fields map[string]any `json:"fields"`
}

// ciPresetTriggerPinsPR reports whether tr was authored via presetID and pins
// fields.pr to prRef. Any absent or malformed MatchForm returns false.
func ciPresetTriggerPinsPR(tr store.Trigger, presetID, prRef string) bool {
	if presetID == "" || prRef == "" || strings.TrimSpace(tr.MatchForm) == "" {
		return false
	}
	var form ciPresetMatchForm
	if err := json.Unmarshal([]byte(tr.MatchForm), &form); err != nil {
		return false
	}
	if form.Preset != presetID {
		return false
	}
	rawPR, ok := form.Fields["pr"]
	if !ok {
		return false
	}
	pr, ok := rawPR.(string)
	if !ok || pr == "" {
		return false
	}
	return pr == prRef
}

// PauseCIPresetTriggersForClosedPR pauses, with status reason pr_closed, every
// active trigger in projectID for sourceKind authored via presetID whose
// MatchForm pins fields.pr to prRef and whose SourceID is either empty (source
// kinds with MatchesAnySourceID) or matches sourceID.
//
// Errors are logged and never returned so a webhook ingress caller is never
// failed by cleanup.
func (svc Service) PauseCIPresetTriggersForClosedPR(
	ctx context.Context,
	projectID, sourceKind, sourceID, presetID, prRef string,
) int {
	if svc.d == nil || projectID == "" || sourceKind == "" || presetID == "" || prRef == "" {
		return 0
	}
	ts, ok := svc.d.Store().(store.TriggerStore)
	if !ok || ts == nil {
		return 0
	}

	log := svc.Logger().With("project_id", projectID, "source_id", sourceID, "pr", prRef)
	stillMatches := func(cur store.Trigger) bool {
		return cur.Status == store.TriggerStatusActive &&
			(cur.SourceID == "" || cur.SourceID == sourceID) &&
			ciPresetTriggerPinsPR(cur, presetID, prRef)
	}

	paused := 0
	opts := store.ListOptions{Limit: triggerCreatorPausePageSize, SkipTotalCount: true}
	filter := store.TriggerFilter{
		ProjectID:  projectID,
		SourceKind: sourceKind,
		Status:     store.TriggerStatusActive,
	}
	for {
		if err := ctx.Err(); err != nil {
			log.Warn("Stopped pausing triggers for closed pull request: context done",
				"paused", paused, "error", err)
			break
		}
		page, err := ts.ListTriggers(ctx, filter, opts)
		if err != nil {
			log.Warn("Failed to list triggers for closed pull request", "error", err)
			break
		}
		stopped := false
		for _, tr := range page.Items {
			if !stillMatches(tr) {
				continue
			}
			if err := ctx.Err(); err != nil {
				log.Warn("Stopped pausing triggers for closed pull request: context done",
					"paused", paused, "error", err)
				stopped = true
				break
			}
			if svc.pauseTriggerWithRetry(ctx, ts, tr, store.TriggerStatusReasonPRClosed, stillMatches, log,
				"Failed to pause trigger for closed pull request") {
				paused++
			}
		}
		if stopped || page.NextCursor == "" || page.NextCursor == opts.Cursor {
			break
		}
		opts.Cursor = page.NextCursor
	}

	log.Info("Processed PR-close trigger pause",
		"paused", paused,
		"status_reason", store.TriggerStatusReasonPRClosed,
	)
	return paused
}
