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

// errResumePRClosedPrecondition is returned by resumePRClosedTrigger when the
// candidate trigger does not satisfy the fixed paused(pr_closed) and
// revision-CAS precondition.
var errResumePRClosedPrecondition = errors.New("resume pr_closed trigger precondition failed")

// resumePRClosedTrigger resumes a single pr_closed trigger to active, clearing
// status_reason, conditioned on the revision tr was read with so a concurrent
// edit or user pause is never clobbered. It self-enforces the fixed
// paused(pr_closed) + revision-CAS precondition before mutating the store.
func (svc Service) resumePRClosedTrigger(ctx context.Context, ts store.TriggerStore, tr store.Trigger) error {
	if tr.Status != store.TriggerStatusPaused ||
		tr.StatusReason != store.TriggerStatusReasonPRClosed ||
		tr.Revision <= 0 {
		return errResumePRClosedPrecondition
	}
	st, ok := ts.(store.Store)
	if !ok || st == nil {
		if svc.d != nil {
			st = svc.d.Store()
		}
	}
	if st == nil {
		return errors.New("resume pr_closed trigger: store unavailable")
	}
	prevRev := tr.Revision
	return st.WithTx(ctx, func(tx store.Store) error {
		newRev, err := tx.UpdateTriggerStatus(ctx, tr.ID, store.TriggerStatusActive, store.TriggerStatusReasonNone, prevRev)
		if err != nil {
			return err
		}
		tr.Status = store.TriggerStatusActive
		tr.StatusReason = store.TriggerStatusReasonNone
		tr.Revision = newRev
		return WriteTriggerAuthoringAudit(ctx, tx, TriggerMutationTypeResume, nil, TriggerAuthoringAuditInput{
			Trigger:        &tr,
			ChangedFields:  []string{TriggerAuditFieldStatus},
			RevisionBefore: prevRev,
			RevisionAfter:  newRev,
			SystemActor:    true,
			Reattributed:   false,
		})
	})
}

// resumeTriggerWithRetry attempts to resume tr using revision CAS, retrying up
// to TriggerAutoPauseMaxAttempts times on ErrRevisionConflict. On conflict it
// re-reads the row and re-checks stillMatches so a concurrent user pause,
// other system pause, MatchForm edit, or delete is never overwritten.
func (svc Service) resumeTriggerWithRetry(
	ctx context.Context,
	ts store.TriggerStore,
	tr store.Trigger,
	stillMatches func(store.Trigger) bool,
	log *slog.Logger,
	failMsg string,
) bool {
	for attempt := 1; attempt <= TriggerAutoPauseMaxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			log.Warn(failMsg, "trigger_id", tr.ID, "error", err)
			return false
		}
		err := svc.resumePRClosedTrigger(ctx, ts, tr)
		switch {
		case err == nil:
			return true
		case errors.Is(err, store.ErrNotFound):
			return false
		case errors.Is(err, store.ErrRevisionConflict):
			if attempt == TriggerAutoPauseMaxAttempts {
				log.Warn(failMsg+": revision conflict retry limit exhausted",
					"trigger_id", tr.ID, "attempts", attempt, "error", err)
				return false
			}
			fresh, gErr := ts.GetTrigger(ctx, tr.ID)
			if errors.Is(gErr, store.ErrNotFound) {
				return false
			}
			if gErr != nil {
				log.Warn(failMsg, "trigger_id", tr.ID, "error", gErr)
				return false
			}
			if fresh == nil || !stillMatches(*fresh) {
				return false
			}
			tr = *fresh
		default:
			log.Warn(failMsg, "trigger_id", tr.ID, "error", err)
			return false
		}
	}
	return false
}

// ResumeCIPresetTriggersForReopenedPR resumes every trigger in projectID for
// sourceKind that is paused specifically with status reason pr_closed, authored
// via presetID with MatchForm fields.pr pinned to prRef, and whose SourceID is
// either empty or matches sourceID. User-paused triggers and triggers paused
// for any other system reason are never touched.
//
// Errors are logged and never returned so a webhook ingress caller is never
// failed by cleanup.
func (svc Service) ResumeCIPresetTriggersForReopenedPR(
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
		return cur.Status == store.TriggerStatusPaused &&
			cur.StatusReason == store.TriggerStatusReasonPRClosed &&
			(cur.SourceID == "" || cur.SourceID == sourceID) &&
			ciPresetTriggerPinsPR(cur, presetID, prRef)
	}

	resumed := 0
	opts := store.ListOptions{Limit: triggerCreatorPausePageSize, SkipTotalCount: true}
	filter := store.TriggerFilter{
		ProjectID:        projectID,
		SourceKind:       sourceKind,
		Status:           store.TriggerStatusPaused,
		SystemPausedOnly: true,
	}
	for {
		if err := ctx.Err(); err != nil {
			log.Warn("Stopped resuming triggers for reopened pull request: context done",
				"resumed", resumed, "error", err)
			break
		}
		page, err := ts.ListTriggers(ctx, filter, opts)
		if err != nil {
			log.Warn("Failed to list triggers for reopened pull request", "error", err)
			break
		}
		stopped := false
		for _, tr := range page.Items {
			if !stillMatches(tr) {
				continue
			}
			if err := ctx.Err(); err != nil {
				log.Warn("Stopped resuming triggers for reopened pull request: context done",
					"resumed", resumed, "error", err)
				stopped = true
				break
			}
			if svc.resumeTriggerWithRetry(ctx, ts, tr, stillMatches, log,
				"Failed to resume trigger for reopened pull request") {
				resumed++
			}
		}
		if stopped || page.NextCursor == "" || page.NextCursor == opts.Cursor {
			break
		}
		opts.Cursor = page.NextCursor
	}

	log.Info("Processed PR-reopen trigger resume",
		"resumed", resumed,
		"status_reason", store.TriggerStatusReasonPRClosed,
	)
	return resumed
}
