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

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// pauseTriggersAuthoredByAgent pauses, with status reason creator_deleted,
// every active trigger in the agent's project whose recorded authority is the
// agent (§5.6). Runs in its own step/budget separate from schedule pausing;
// the fire-time standing check remains the backstop.
func (s *Server) pauseTriggersAuthoredByAgent(ctx context.Context, agent *store.Agent) {
	if agent == nil || agent.ID == "" || agent.ProjectID == "" {
		return
	}
	s.pauseTriggersWithAuthority(ctx, agent.ProjectID,
		store.ScheduleAuthorityPrincipal{Kind: store.DelegationPrincipalAgent, ID: agent.ID},
		s.agentLifecycleLog.With("agent_id", agent.ID, "project_id", agent.ProjectID))
}

// pauseTriggersAuthoredByUser pauses, with status reason creator_deleted,
// every active trigger in any project whose recorded authority is the user
// (§5.6). Runs separately from schedule pausing; the fire-time standing check
// remains the backstop.
func (s *Server) pauseTriggersAuthoredByUser(ctx context.Context, userID string) {
	if userID == "" {
		return
	}
	s.pauseTriggersWithAuthority(ctx, "",
		store.ScheduleAuthorityPrincipal{Kind: store.DelegationPrincipalUser, ID: userID},
		slog.Default().With("subsystem", "triggers", "user_id", userID))
}

// triggerAuthorityPrincipal returns the principal the trigger's recorded
// authority resolves to, or the zero value for legacy attribution with no
// recorded principal.
func (s *Server) triggerAuthorityPrincipal(tr store.Trigger) store.ScheduleAuthorityPrincipal {
	initiator := s.scheduledInitiator(tr.InitiatorAttribution)
	if initiator.LegacyUnknown || initiator.PrincipalID == "" {
		return store.ScheduleAuthorityPrincipal{}
	}
	return store.ScheduleAuthorityPrincipal{Kind: initiator.PrincipalKind, ID: initiator.PrincipalID}
}

// pauseTriggerWithReason pauses tr with a system status reason, conditioned on
// the authorization revision tr was read with so a concurrent resume or edit
// is never clobbered.
func (s *Server) pauseTriggerWithReason(ctx context.Context, ts store.TriggerStore, tr store.Trigger, reason string) error {
	prevRevision := tr.AuthorizationRevision
	prevRevisionKnown := tr.AuthorizationRevision != 0
	tr.Status = store.TriggerStatusPaused
	tr.StatusReason = reason
	fields := store.TriggerFieldMask{Status: true}
	return ts.UpdateTrigger(ctx, &tr, fields, prevRevision, prevRevisionKnown, nil)
}

// pauseTriggersWithAuthority pauses, with status reason creator_deleted, every
// active trigger whose recorded authority is principal, in projectID or, when
// projectID is empty, in every project (§5.6). Uses the same page size and
// revision-CAS pattern as pauseSchedulesWithAuthority.
func (s *Server) pauseTriggersWithAuthority(ctx context.Context, projectID string, principal store.ScheduleAuthorityPrincipal, log *slog.Logger) {
	ts, ok := s.store.(store.TriggerStore)
	if !ok || ts == nil {
		return
	}

	var matches []store.Trigger
	opts := store.ListOptions{Limit: scheduleCreatorPausePageSize, SkipTotalCount: true}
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
			if s.triggerAuthorityPrincipal(tr) == principal {
				matches = append(matches, tr)
			}
		}
		if page.NextCursor == "" || page.NextCursor == opts.Cursor {
			break
		}
		opts.Cursor = page.NextCursor
	}

	paused := 0
	for i, tr := range matches {
		if err := ctx.Err(); err != nil {
			log.Warn("Stopped pausing triggers whose authority is a deleted principal: context done",
				"unpaused", len(matches)-i, "error", err)
			break
		}
		err := s.pauseTriggerWithReason(ctx, ts, tr, store.TriggerStatusReasonCreatorDeleted)
		switch {
		case err == nil:
			paused++
		case errors.Is(err, store.ErrRevisionConflict), errors.Is(err, store.ErrNotFound):
			// Resumed (re-attributed) or deleted since it was read.
		default:
			log.Warn("Failed to pause trigger whose authority is a deleted principal",
				"trigger_id", tr.ID, "error", err)
		}
	}
	if paused > 0 {
		log.Info("Paused triggers whose authority is a deleted principal",
			"paused", paused, "status_reason", store.TriggerStatusReasonCreatorDeleted)
	}
}

// triggerTargetsAgent reports whether any of a trigger's actions targets
// agentID strictly by resolved agentId (never by agentName/slug).
func triggerTargetsAgent(tr store.Trigger, agentID string) bool {
	if agentID == "" {
		return false
	}
	actions, err := triggerActions(tr)
	if err != nil {
		return false
	}
	for _, act := range actions {
		switch act.Type {
		case store.TriggerActionMessage:
			if trigger.ActionIsDispatchClass(act) {
				continue
			}
			var p MessageEventPayload
			if err := json.Unmarshal([]byte(act.Payload), &p); err != nil {
				continue
			}
			if p.AgentID != "" && p.AgentID == agentID {
				return true
			}
		case store.TriggerActionExec:
			targetID := execPayloadTarget(act.Payload)
			if targetID != "" && targetID == agentID {
				return true
			}
		}
	}
	return false
}

// pauseTriggersTargetingAgent pauses, with status reason target_deleted, every
// active trigger (in any project, covering cross-project message triggers)
// whose action payload targets agent.ID (§5.6). It runs before
// pauseTriggersAuthoredByAgent so self-targeted triggers record target_deleted.
//
// Queries are filtered in SQL by active status, target-bearing action types,
// and target agent ID with SkipTotalCount, and matching rows are paused page by
// page so keyset pagination stays stable and progress is never lost on timeout.
func (s *Server) pauseTriggersTargetingAgent(ctx context.Context, agent *store.Agent) {
	if agent == nil || agent.ID == "" {
		return
	}
	ts, ok := s.store.(store.TriggerStore)
	if !ok || ts == nil {
		return
	}
	log := s.agentLifecycleLog.With("agent_id", agent.ID, "project_id", agent.ProjectID)

	paused := 0
	opts := store.ListOptions{Limit: scheduleCreatorPausePageSize, SkipTotalCount: true}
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
			pErr := s.pauseTriggerWithReason(ctx, ts, tr, store.TriggerStatusReasonTargetDeleted)
			switch {
			case pErr == nil:
				paused++
			case errors.Is(pErr, store.ErrRevisionConflict), errors.Is(pErr, store.ErrNotFound):
				// Edited/resumed or deleted since it was listed.
			default:
				log.Warn("Failed to pause trigger targeting deleted agent",
					"trigger_id", tr.ID, "error", pErr)
			}
		}
		if stopped || page.NextCursor == "" || page.NextCursor == opts.Cursor {
			break
		}
		opts.Cursor = page.NextCursor
	}

	if paused > 0 {
		log.Info("Paused triggers targeting deleted agent",
			"paused", paused, "status_reason", store.TriggerStatusReasonTargetDeleted)
	}
}
