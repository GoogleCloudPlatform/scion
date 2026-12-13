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

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/firepayload"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// triggerCreatorPausePageSize is the page size for scanning active triggers
// during creator/target deletion cascades (matches scheduleCreatorPausePageSize).
const triggerCreatorPausePageSize = 200

// PauseTriggersAuthoredByAgent pauses, with status reason creator_deleted,
// every active trigger in the agent's project whose recorded authority is the
// agent (§5.6). Runs in its own step/budget separate from schedule pausing;
// the fire-time standing check remains the backstop.
func (svc Service) PauseTriggersAuthoredByAgent(ctx context.Context, agent *store.Agent) {
	if agent == nil || agent.ID == "" || agent.ProjectID == "" || svc.d == nil {
		return
	}
	svc.PauseTriggersWithAuthority(ctx, agent.ProjectID,
		store.ScheduleAuthorityPrincipal{Kind: store.DelegationPrincipalAgent, ID: agent.ID},
		svc.Logger().With("agent_id", agent.ID, "project_id", agent.ProjectID))
}

// PauseTriggersAuthoredByUser pauses, with status reason creator_deleted,
// every active trigger in any project whose recorded authority is the user
// (§5.6). Runs separately from schedule pausing; the fire-time standing check
// remains the backstop.
func (svc Service) PauseTriggersAuthoredByUser(ctx context.Context, userID string) {
	if userID == "" || svc.d == nil {
		return
	}
	svc.PauseTriggersWithAuthority(ctx, "",
		store.ScheduleAuthorityPrincipal{Kind: store.DelegationPrincipalUser, ID: userID},
		slog.Default().With("subsystem", "triggers", "user_id", userID))
}

// TriggerAuthorityPrincipal returns the principal the trigger's recorded
// authority resolves to, or the zero value for legacy attribution with no
// recorded principal.
func (svc Service) TriggerAuthorityPrincipal(tr store.Trigger) store.ScheduleAuthorityPrincipal {
	if svc.d == nil {
		return store.ScheduleAuthorityPrincipal{}
	}
	initiator := svc.d.ScheduledInitiator(tr.InitiatorAttribution)
	if initiator.LegacyUnknown || initiator.PrincipalID == "" {
		return store.ScheduleAuthorityPrincipal{}
	}
	return store.ScheduleAuthorityPrincipal{Kind: initiator.PrincipalKind, ID: initiator.PrincipalID}
}

const TriggerAutoPauseMaxAttempts = 3

// PauseTriggerWithReason pauses tr with a system status reason, conditioned on
// the revision tr was read with so a concurrent resume or edit is never clobbered.
func (svc Service) PauseTriggerWithReason(ctx context.Context, ts store.TriggerStore, tr store.Trigger, reason string) error {
	tr.Status = store.TriggerStatusPaused
	tr.StatusReason = reason
	fields := store.TriggerFieldMask{Status: true}
	return ts.UpdateTrigger(ctx, &tr, fields, tr.Revision, nil)
}

// pauseTriggerWithRetry attempts to pause tr with reason using revision CAS,
// retrying up to TriggerAutoPauseMaxAttempts times on ErrRevisionConflict.
// On conflict it re-reads the row and re-checks stillMatches: it skips silently
// only when the row was deleted or the predicate no longer holds (e.g. already
// paused, re-attributed to a live principal, or retargeted). Exhausting the
// retry bound logs a Warn with trigger_id.
func (svc Service) pauseTriggerWithRetry(
	ctx context.Context,
	ts store.TriggerStore,
	tr store.Trigger,
	reason string,
	stillMatches func(store.Trigger) bool,
	log *slog.Logger,
	failMsg string,
) bool {
	for attempt := 1; attempt <= TriggerAutoPauseMaxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			log.Warn(failMsg, "trigger_id", tr.ID, "error", err)
			return false
		}
		err := svc.PauseTriggerWithReason(ctx, ts, tr, reason)
		switch {
		case err == nil:
			return true
		case errors.Is(err, store.ErrNotFound):
			// Deleted since it was listed or re-read.
			return false
		case errors.Is(err, store.ErrRevisionConflict):
			if attempt == TriggerAutoPauseMaxAttempts {
				log.Warn(failMsg+": revision conflict retry limit exhausted",
					"trigger_id", tr.ID, "attempts", attempt, "error", err)
				return false
			}
			fresh, gErr := ts.GetTrigger(ctx, tr.ID)
			if errors.Is(gErr, store.ErrNotFound) {
				// Deleted concurrently before re-read.
				return false
			}
			if gErr != nil {
				log.Warn(failMsg, "trigger_id", tr.ID, "error", gErr)
				return false
			}
			if fresh == nil || !stillMatches(*fresh) {
				// No longer active or no longer satisfies the pause predicate.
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

// PauseTriggersWithAuthority pauses, with status reason creator_deleted, every
// active trigger whose recorded authority is principal, and re-reasons any
// trigger already paused with pr_closed to creator_deleted, in projectID or,
// when projectID is empty, in every project (§5.6). Uses the same page size
// and revision-CAS pattern as pauseSchedulesWithAuthority.
func (svc Service) PauseTriggersWithAuthority(ctx context.Context, projectID string, principal store.ScheduleAuthorityPrincipal, log *slog.Logger) {
	if principal.IsZero() || principal.Kind == "" || principal.ID == "" {
		return
	}
	if svc.d == nil {
		return
	}
	ts, ok := svc.d.Store().(store.TriggerStore)
	if !ok || ts == nil {
		return
	}
	if log == nil {
		log = svc.Logger()
	}

	var matches []store.Trigger
	opts := store.ListOptions{Limit: triggerCreatorPausePageSize, SkipTotalCount: true}
	for {
		page, err := ts.ListTriggers(ctx, store.TriggerFilter{
			ProjectID:          projectID,
			Status:             store.TriggerStatusActive,
			AuthorityPrincipal: principal,
		}, opts)
		if err != nil {
			log.Warn("Failed to list triggers whose authority is a deleted principal", "error", err)
			break
		}
		for _, tr := range page.Items {
			if svc.TriggerAuthorityPrincipal(tr) == principal {
				matches = append(matches, tr)
			}
		}
		if page.NextCursor == "" || page.NextCursor == opts.Cursor {
			break
		}
		opts.Cursor = page.NextCursor
	}

	stillMatches := func(cur store.Trigger) bool {
		return cur.Status == store.TriggerStatusActive && svc.TriggerAuthorityPrincipal(cur) == principal
	}

	paused := 0
	for i, tr := range matches {
		if err := ctx.Err(); err != nil {
			log.Warn("Stopped pausing triggers whose authority is a deleted principal: context done",
				"unpaused", len(matches)-i, "error", err)
			break
		}
		if svc.pauseTriggerWithRetry(ctx, ts, tr, store.TriggerStatusReasonCreatorDeleted, stillMatches, log,
			"Failed to pause trigger whose authority is a deleted principal") {
			paused++
		}
	}

	// Second paged pass: re-reason paused(pr_closed) rows to creator_deleted so
	// a later pull_request.reopened never resumes an orphaned trigger.
	stillMatchesPRClosed := func(cur store.Trigger) bool {
		return cur.Status == store.TriggerStatusPaused &&
			cur.StatusReason == store.TriggerStatusReasonPRClosed &&
			svc.TriggerAuthorityPrincipal(cur) == principal
	}

	var prClosedMatches []store.Trigger
	prClosedOpts := store.ListOptions{Limit: triggerCreatorPausePageSize, SkipTotalCount: true}
	for {
		if err := ctx.Err(); err != nil {
			log.Warn("Stopped listing pr_closed triggers whose authority is a deleted principal: context done",
				"error", err)
			break
		}
		page, err := ts.ListTriggers(ctx, store.TriggerFilter{
			ProjectID:          projectID,
			Status:             store.TriggerStatusPaused,
			SystemPausedOnly:   true,
			AuthorityPrincipal: principal,
		}, prClosedOpts)
		if err != nil {
			log.Warn("Failed to list pr_closed triggers whose authority is a deleted principal", "error", err)
			break
		}
		for _, tr := range page.Items {
			if stillMatchesPRClosed(tr) {
				prClosedMatches = append(prClosedMatches, tr)
			}
		}
		if page.NextCursor == "" || page.NextCursor == prClosedOpts.Cursor {
			break
		}
		prClosedOpts.Cursor = page.NextCursor
	}

	reReasoned := 0
	for i, tr := range prClosedMatches {
		if err := ctx.Err(); err != nil {
			log.Warn("Stopped re-reasoning pr_closed triggers whose authority is a deleted principal: context done",
				"remaining", len(prClosedMatches)-i, "error", err)
			break
		}
		if svc.pauseTriggerWithRetry(ctx, ts, tr, store.TriggerStatusReasonCreatorDeleted, stillMatchesPRClosed, log,
			"Failed to re-reason pr_closed trigger whose authority is a deleted principal") {
			reReasoned++
		}
	}

	if paused > 0 || reReasoned > 0 {
		log.Info("Paused triggers whose authority is a deleted principal",
			"paused", paused, "re_reasoned_pr_closed", reReasoned, "status_reason", store.TriggerStatusReasonCreatorDeleted)
	}
}

// triggerTargetsAgent reports whether any of a trigger's actions targets
// agentID strictly by resolved agentId (never by agentName/slug).
func triggerTargetsAgent(tr store.Trigger, agentID string) bool {
	if agentID == "" {
		return false
	}
	actions, err := trigger.Actions(tr)
	if err != nil {
		return false
	}
	for _, act := range actions {
		switch act.Type {
		case store.TriggerActionMessage:
			if trigger.ActionIsDispatchClass(act) {
				continue
			}
			var p firepayload.MessageEventPayload
			if err := json.Unmarshal([]byte(act.Payload), &p); err != nil {
				continue
			}
			if p.AgentID != "" && p.AgentID == agentID {
				return true
			}
		case store.TriggerActionExec:
			targetID := firepayload.ExecPayloadTarget(act.Payload)
			if targetID != "" && targetID == agentID {
				return true
			}
		}
	}
	return false
}

// PauseTriggersTargetingAgent pauses, with status reason target_deleted, every
// active trigger (in any project, covering cross-project message triggers)
// whose action payload targets agent.ID (§5.6). It runs before
// PauseTriggersAuthoredByAgent so self-targeted triggers record target_deleted.
//
// Queries are filtered in SQL by active status, target-bearing action types,
// and target agent ID with SkipTotalCount, and matching rows are paused page by
// page so keyset pagination stays stable and progress is never lost on timeout.
func (svc Service) PauseTriggersTargetingAgent(ctx context.Context, agent *store.Agent) {
	if agent == nil || agent.ID == "" || svc.d == nil {
		return
	}
	ts, ok := svc.d.Store().(store.TriggerStore)
	if !ok || ts == nil {
		return
	}
	log := svc.Logger().With("agent_id", agent.ID, "project_id", agent.ProjectID)
	stillMatches := func(cur store.Trigger) bool {
		return cur.Status == store.TriggerStatusActive && triggerTargetsAgent(cur, agent.ID)
	}

	paused := 0
	opts := store.ListOptions{Limit: triggerCreatorPausePageSize, SkipTotalCount: true}
	filter := store.TriggerFilter{
		Status:        store.TriggerStatusActive,
		ActionTypes:   []string{store.TriggerActionMessage, store.TriggerActionExec},
		TargetAgentID: agent.ID,
	}
	for {
		if err := ctx.Err(); err != nil {
			log.Warn("Stopped pausing triggers targeting deleted agent: context done",
				"paused", paused, "error", err)
			break
		}
		page, err := ts.ListTriggers(ctx, filter, opts)
		if err != nil {
			log.Warn("Failed to list triggers targeting deleted agent", "error", err)
			break
		}
		stopped := false
		for _, tr := range page.Items {
			if !triggerTargetsAgent(tr, agent.ID) {
				continue
			}
			if err := ctx.Err(); err != nil {
				log.Warn("Stopped pausing triggers targeting deleted agent: context done",
					"paused", paused, "error", err)
				stopped = true
				break
			}
			if svc.pauseTriggerWithRetry(ctx, ts, tr, store.TriggerStatusReasonTargetDeleted, stillMatches, log,
				"Failed to pause trigger targeting deleted agent") {
				paused++
			}
		}
		if stopped || page.NextCursor == "" || page.NextCursor == opts.Cursor {
			break
		}
		opts.Cursor = page.NextCursor
	}

	// Second paged pass: re-reason paused(pr_closed) rows to target_deleted so
	// a later pull_request.reopened never resumes an orphaned trigger.
	stillMatchesPRClosed := func(cur store.Trigger) bool {
		return cur.Status == store.TriggerStatusPaused &&
			cur.StatusReason == store.TriggerStatusReasonPRClosed &&
			triggerTargetsAgent(cur, agent.ID)
	}

	reReasoned := 0
	prClosedOpts := store.ListOptions{Limit: triggerCreatorPausePageSize, SkipTotalCount: true}
	prClosedFilter := store.TriggerFilter{
		Status:           store.TriggerStatusPaused,
		SystemPausedOnly: true,
		ActionTypes:      []string{store.TriggerActionMessage, store.TriggerActionExec},
		TargetAgentID:    agent.ID,
	}
	for {
		if err := ctx.Err(); err != nil {
			log.Warn("Stopped re-reasoning pr_closed triggers targeting deleted agent: context done",
				"re_reasoned_pr_closed", reReasoned, "error", err)
			break
		}
		page, err := ts.ListTriggers(ctx, prClosedFilter, prClosedOpts)
		if err != nil {
			log.Warn("Failed to list pr_closed triggers targeting deleted agent", "error", err)
			break
		}
		stopped := false
		for _, tr := range page.Items {
			if !stillMatchesPRClosed(tr) {
				continue
			}
			if err := ctx.Err(); err != nil {
				log.Warn("Stopped re-reasoning pr_closed triggers targeting deleted agent: context done",
					"re_reasoned_pr_closed", reReasoned, "error", err)
				stopped = true
				break
			}
			if svc.pauseTriggerWithRetry(ctx, ts, tr, store.TriggerStatusReasonTargetDeleted, stillMatchesPRClosed, log,
				"Failed to re-reason pr_closed trigger targeting deleted agent") {
				reReasoned++
			}
		}
		if stopped || page.NextCursor == "" || page.NextCursor == prClosedOpts.Cursor {
			break
		}
		prClosedOpts.Cursor = page.NextCursor
	}

	if paused > 0 || reReasoned > 0 {
		log.Info("Paused triggers targeting deleted agent",
			"paused", paused, "re_reasoned_pr_closed", reReasoned, "status_reason", store.TriggerStatusReasonTargetDeleted)
	}
}
