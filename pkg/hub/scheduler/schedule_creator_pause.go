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
	"context"
	"encoding/json"
	"errors"
	"log/slog"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/firepayload"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// A recurring schedule runs under the authority recorded on it
// (InitiatorAttribution): the last authorizing mutator, not CreatedBy. When
// that authority is an agent that is deleted, or a user that is deleted or
// being deleted, every fire would be refused, so the schedule is paused
// with status reason creator_deleted instead (ptone/scion#5403,
// ptone/scion#2143). Resuming re-records the authority to the resumer and
// clears the reason.
//
// Three paths pause such a schedule: the agent delete engine pauses the
// schedules of the agent it deleted (PauseSchedulesAuthoredByAgent), a user
// delete pauses the schedules of the user (PauseSchedulesAuthoredByUser,
// after a plain delete and after a forced delete's revoke), and the
// schedule evaluator pauses one whose authority is gone when it comes due
// (executeSchedule, via ScheduleAuthorityGone), for any delete path that
// did not.

// ScheduleCreatorPausePageSize is the page size for scanning the active
// schedules whose authority is a deleted principal.
const ScheduleCreatorPausePageSize = 200

var ErrSchedulerStoreUnavailable = errors.New("scheduler store unavailable")

// ScheduleAuthorityPrincipal returns the principal the schedule's recorded
// authority resolves to, or the zero value for legacy attribution with no
// recorded principal.
func (svc Service) ScheduleAuthorityPrincipal(sched store.Schedule) store.ScheduleAuthorityPrincipal {
	if svc.d == nil {
		return store.ScheduleAuthorityPrincipal{}
	}
	initiator := svc.d.ScheduledInitiator(sched.InitiatorAttribution)
	if initiator.LegacyUnknown || initiator.PrincipalID == "" {
		return store.ScheduleAuthorityPrincipal{}
	}
	return store.ScheduleAuthorityPrincipal{Kind: initiator.PrincipalKind, ID: initiator.PrincipalID}
}

// ScheduleAuthorityGone reports whether the schedule's authority is an
// agent whose row is gone or soft-deleted, or a user whose row is gone or
// whose status is deleting. Any other authority (a live
// principal, a suspended user, legacy attribution) is not gone: the fire
// goes ahead and fire-time authority decides. A lookup error is returned as
// is; the caller then fires as usual.
func (svc Service) ScheduleAuthorityGone(ctx context.Context, sched store.Schedule) (bool, error) {
	if svc.d == nil {
		return false, ErrSchedulerStoreUnavailable
	}
	st := svc.d.Store()
	if st == nil {
		return false, ErrSchedulerStoreUnavailable
	}
	p := svc.ScheduleAuthorityPrincipal(sched)
	switch p.Kind {
	case store.DelegationPrincipalAgent:
		agent, err := st.GetAgent(ctx, p.ID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return true, nil
			}
			return false, err
		}
		return agent == nil || !agent.DeletedAt.IsZero(), nil
	case store.DelegationPrincipalUser:
		user, err := st.GetUser(ctx, p.ID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return true, nil
			}
			return false, err
		}
		return user == nil || user.Status == store.UserStatusDeleting, nil
	}
	return false, nil
}

// PauseScheduleWithReason pauses sched with a system status reason. The
// write is conditioned on the authorization revision sched was read with,
// so it does not land once a resume (which re-records the authority and
// bumps the revision) has landed first; that case returns
// store.ErrRevisionConflict.
func (svc Service) PauseScheduleWithReason(ctx context.Context, sched store.Schedule, reason string) error {
	if svc.d == nil {
		return ErrSchedulerStoreUnavailable
	}
	st := svc.d.Store()
	if st == nil {
		return ErrSchedulerStoreUnavailable
	}
	prevRevision := sched.AuthorizationRevision
	prevRevisionKnown := sched.AuthorizationRevision != 0
	sched.Status = store.ScheduleStatusPaused
	sched.StatusReason = reason
	fields := store.ScheduleFieldMask{Status: true}
	return st.UpdateSchedule(ctx, &sched, fields, prevRevision, prevRevisionKnown, nil)
}

// PauseSchedulesAuthoredByAgent pauses, with status reason creator_deleted,
// every active schedule in the agent's project whose recorded authority is
// the agent. It is best effort: failures are logged, and the evaluator
// backstop pauses any schedule left active when it comes due.
func (svc Service) PauseSchedulesAuthoredByAgent(ctx context.Context, agent *store.Agent) {
	if agent == nil || agent.ID == "" || agent.ProjectID == "" || svc.d == nil || svc.d.Store() == nil {
		return
	}
	svc.PauseSchedulesWithAuthority(ctx, agent.ProjectID,
		store.ScheduleAuthorityPrincipal{Kind: store.DelegationPrincipalAgent, ID: agent.ID},
		svc.logger().With("agent_id", agent.ID, "project_id", agent.ProjectID))
}

// messagePayloadTarget extracts agentId and agentName from a message
// schedule's JSON payload. Invalid JSON returns empty strings.
func messagePayloadTarget(raw string) (agentID, agentName string) {
	var p firepayload.MessageEventPayload
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		return "", ""
	}
	return p.AgentID, p.AgentName
}

// scheduleTargetsAgent reports whether a schedule's payload targets agent.
// Exec schedules match strictly by resolved agentId (never by agentName/slug).
// Message schedules match by agentId across any project, or by same-project
// agentName (slug) when agentId is absent.
func scheduleTargetsAgent(sched store.Schedule, agent *store.Agent) bool {
	if agent == nil || agent.ID == "" {
		return false
	}
	switch sched.EventType {
	case firepayload.ScheduledEventTypeExec:
		targetID := firepayload.ExecPayloadTarget(sched.Payload)
		return targetID != "" && targetID == agent.ID
	case "message":
		targetID, targetName := messagePayloadTarget(sched.Payload)
		if targetID != "" {
			return targetID == agent.ID
		}
		return sched.ProjectID == agent.ProjectID &&
			agent.Slug != "" &&
			targetName != "" &&
			targetName == agent.Slug
	default:
		return false
	}
}

// ScheduleTargetGone reports whether an exec or message schedule's target
// agent row is missing or soft-deleted.
func (svc Service) ScheduleTargetGone(ctx context.Context, sched store.Schedule) (bool, error) {
	if svc.d == nil {
		return false, ErrSchedulerStoreUnavailable
	}
	st := svc.d.Store()
	if st == nil {
		return false, ErrSchedulerStoreUnavailable
	}
	var (
		target *store.Agent
		err    error
	)
	switch sched.EventType {
	case firepayload.ScheduledEventTypeExec:
		targetID := firepayload.ExecPayloadTarget(sched.Payload)
		if targetID == "" {
			return false, nil
		}
		target, err = st.GetAgent(ctx, targetID)
	case "message":
		targetID, targetName := messagePayloadTarget(sched.Payload)
		switch {
		case targetID != "":
			target, err = st.GetAgent(ctx, targetID)
		case targetName != "" && sched.ProjectID != "":
			target, err = st.GetAgentBySlug(ctx, sched.ProjectID, targetName)
		default:
			return false, nil
		}
	default:
		return false, nil
	}
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return true, nil
		}
		return false, err
	}
	return target == nil || !target.DeletedAt.IsZero(), nil
}

// PauseSchedulesTargetingAgent pauses, with status reason target_deleted,
// every active exec schedule in the agent's project and every active message
// schedule (in any project, covering cross-project message schedules) whose
// payload targets agent (ptone/scion#7884, ptone/scion#8927). It runs before
// PauseSchedulesAuthoredByAgent so self-targeted schedules record
// target_deleted.
func (svc Service) PauseSchedulesTargetingAgent(ctx context.Context, agent *store.Agent) {
	if agent == nil || agent.ID == "" || svc.d == nil {
		return
	}
	st := svc.d.Store()
	if st == nil {
		return
	}
	log := svc.logger().With("agent_id", agent.ID, "project_id", agent.ProjectID)

	filters := make([]store.ScheduleFilter, 0, 2)
	if agent.ProjectID != "" {
		filters = append(filters, store.ScheduleFilter{
			ProjectID: agent.ProjectID,
			Status:    store.ScheduleStatusActive,
			EventType: firepayload.ScheduledEventTypeExec,
		})
	}
	filters = append(filters, store.ScheduleFilter{
		Status:    store.ScheduleStatusActive,
		EventType: "message",
	})

	// Collect first, then pause: pausing removes rows from the active set
	// being paged.
	var matches []store.Schedule
	for _, filter := range filters {
		opts := store.ListOptions{Limit: ScheduleCreatorPausePageSize, SkipTotalCount: true}
		for {
			page, err := st.ListSchedules(ctx, filter, opts)
			if err != nil {
				log.Warn("Failed to list schedules targeting deleted agent",
					"event_type", filter.EventType, "error", err)
				break
			}
			for _, sched := range page.Items {
				if scheduleTargetsAgent(sched, agent) {
					matches = append(matches, sched)
				}
			}
			if page.NextCursor == "" || page.NextCursor == opts.Cursor {
				break
			}
			opts.Cursor = page.NextCursor
		}
	}

	paused := 0
	for i, sched := range matches {
		if err := ctx.Err(); err != nil {
			log.Warn("Stopped pausing schedules targeting deleted agent: context done",
				"unpaused", len(matches)-i, "error", err)
			break
		}
		err := svc.PauseScheduleWithReason(ctx, sched, store.ScheduleStatusReasonTargetDeleted)
		switch {
		case err == nil:
			paused++
		case errors.Is(err, store.ErrRevisionConflict), errors.Is(err, store.ErrNotFound):
			// Edited/resumed or deleted since it was listed.
		default:
			log.Warn("Failed to pause schedule targeting deleted agent",
				"schedule_id", sched.ID, "event_type", sched.EventType, "error", err)
		}
	}
	if paused > 0 {
		log.Info("Paused schedules targeting deleted agent",
			"paused", paused, "status_reason", store.ScheduleStatusReasonTargetDeleted)
	}
}

// PauseScheduleIfTargetGone is the evaluator backstop for exec and message
// schedules whose target agent was deleted by a path that did not pause them.
func (svc Service) PauseScheduleIfTargetGone(ctx context.Context, sched store.Schedule, log *slog.Logger) bool {
	if log == nil {
		log = svc.logger()
	}
	gone, err := svc.ScheduleTargetGone(ctx, sched)
	if err != nil {
		log.Warn("schedule-evaluator: target agent lookup failed; firing as usual", "error", err)
		return false
	}
	if !gone {
		return false
	}
	err = svc.PauseScheduleWithReason(ctx, sched, store.ScheduleStatusReasonTargetDeleted)
	switch {
	case err == nil:
		log.Warn("schedule paused: its target agent was deleted; edit its target and resume",
			"status_reason", store.ScheduleStatusReasonTargetDeleted)
	case errors.Is(err, store.ErrRevisionConflict), errors.Is(err, store.ErrNotFound):
		log.Info("schedule-evaluator: schedule changed since listed; skipping this tick", "error", err)
	default:
		log.Error("schedule-evaluator: failed to pause schedule whose target agent was deleted", "error", err)
		return false
	}
	return true
}

// PauseSchedulesAuthoredByUser pauses, with status reason creator_deleted,
// every active schedule in any project whose recorded authority is the
// user (ptone/scion#2143): the schedules do not block the user's
// delete. It runs after a plain user delete commits (afterUserDeleted) and
// after a forced delete's revoke commits. It is best effort: failures are
// logged, and the evaluator backstop pauses any schedule left active when
// it comes due.
func (svc Service) PauseSchedulesAuthoredByUser(ctx context.Context, userID string) {
	if userID == "" || svc.d == nil || svc.d.Store() == nil {
		return
	}
	svc.PauseSchedulesWithAuthority(ctx, "",
		store.ScheduleAuthorityPrincipal{Kind: store.DelegationPrincipalUser, ID: userID},
		slog.Default().With("subsystem", "scheduler", "user_id", userID))
}

// PauseSchedulesWithAuthority pauses, with status reason creator_deleted,
// every active schedule whose recorded authority is principal, in projectID
// or, when projectID is empty, in every project. Each listed row is checked
// again against principal before it is paused. A schedule resumed (and so
// re-attributed) or deleted since it was listed is skipped.
func (svc Service) PauseSchedulesWithAuthority(ctx context.Context, projectID string, principal store.ScheduleAuthorityPrincipal, log *slog.Logger) {
	if svc.d == nil {
		return
	}
	st := svc.d.Store()
	if st == nil {
		return
	}
	if log == nil {
		log = svc.logger()
	}
	log = log.With("principal_kind", principal.Kind)

	// Collect first, then pause: pausing removes rows from the active set
	// being paged.
	var matches []store.Schedule
	opts := store.ListOptions{Limit: ScheduleCreatorPausePageSize, SkipTotalCount: true}
	for {
		page, err := st.ListSchedules(ctx, store.ScheduleFilter{
			ProjectID:          projectID,
			Status:             store.ScheduleStatusActive,
			AuthorityPrincipal: principal,
		}, opts)
		if err != nil {
			log.Warn("Failed to list schedules whose authority is a deleted principal", "error", err)
			break
		}
		for _, sched := range page.Items {
			if svc.ScheduleAuthorityPrincipal(sched) == principal {
				matches = append(matches, sched)
			}
		}
		if page.NextCursor == "" || page.NextCursor == opts.Cursor {
			break
		}
		opts.Cursor = page.NextCursor
	}

	paused := 0
	for i, sched := range matches {
		// Stop once the step's context is done (cancelled, or past the
		// step timeout): every further write would fail and log. The
		// schedules left active are paused by the evaluator backstop
		// (PauseScheduleIfAuthorityGone) when they come due.
		if err := ctx.Err(); err != nil {
			log.Warn("Stopped pausing schedules whose authority is a deleted principal: context done",
				"unpaused", len(matches)-i, "error", err)
			break
		}
		err := svc.PauseScheduleWithReason(ctx, sched, store.ScheduleStatusReasonCreatorDeleted)
		switch {
		case err == nil:
			paused++
		case errors.Is(err, store.ErrRevisionConflict), errors.Is(err, store.ErrNotFound):
			// Resumed (re-attributed) or deleted since it was read.
		default:
			log.Warn("Failed to pause schedule whose authority is a deleted principal",
				"schedule_id", sched.ID, "error", err)
		}
	}
	if paused > 0 {
		log.Info("Paused schedules whose authority is a deleted principal",
			"paused", paused, "status_reason", store.ScheduleStatusReasonCreatorDeleted)
	}
}

// PauseScheduleIfAuthorityGone is the evaluator backstop: it pauses a due
// schedule whose authority is gone (ScheduleAuthorityGone), with status
// reason creator_deleted. It returns true when the schedule must not fire
// this tick: it was paused, or it changed since it was listed.
func (svc Service) PauseScheduleIfAuthorityGone(ctx context.Context, sched store.Schedule, log *slog.Logger) bool {
	if log == nil {
		log = svc.logger()
	}
	gone, err := svc.ScheduleAuthorityGone(ctx, sched)
	if err != nil {
		log.Warn("schedule-evaluator: authority principal lookup failed; firing as usual", "error", err)
		return false
	}
	if !gone {
		return false
	}
	err = svc.PauseScheduleWithReason(ctx, sched, store.ScheduleStatusReasonCreatorDeleted)
	switch {
	case err == nil:
		log.Warn("schedule paused: the principal its authority resolves to was deleted; resume it to re-record authority",
			"status_reason", store.ScheduleStatusReasonCreatorDeleted)
	case errors.Is(err, store.ErrRevisionConflict), errors.Is(err, store.ErrNotFound):
		// Resumed (re-attributed) or deleted since it was listed: skip
		// this tick; the next one sees the current row.
		log.Info("schedule-evaluator: schedule changed since listed; skipping this tick", "error", err)
	default:
		// Fall back to firing: the fire is refused and recorded as today,
		// and next_run_at advances, so the pause is retried next run
		// rather than every tick.
		log.Error("schedule-evaluator: failed to pause schedule whose authority principal was deleted", "error", err)
		return false
	}
	return true
}
