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
	"fmt"
	"log/slog"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/firepayload"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// WakeFailureNotifyCooldown is the durable per-schedule deduplication window
// for recurring schedule final-failure notifications (ptone/scion#12075).
const WakeFailureNotifyCooldown = time.Hour

const wakeFailureLabelMaxRunes = 120

// WakeFailureUserNotice carries the fields required to emit a Hub user
// notification via Server.writeUserNotification without coupling
// pkg/hub/scheduler to unexported pkg/hub types.
type WakeFailureUserNotice struct {
	Kind             string
	ResourceType     string
	ResourceID       string
	Status           string
	ProjectID        string
	SubscriberUserID string
	AgentID          string
	Message          string
}

// WakeRetryNotifyDeps supplies the store and hub callbacks used by
// WakeRetryNotifier to deliver final-failure notifications.
type WakeRetryNotifyDeps struct {
	Store                     store.Store
	ResolveCreatorUser        func(ctx context.Context, createdBy string) *store.User
	WriteUserNotification     func(ctx context.Context, n WakeFailureUserNotice) error
	DispatchAgentNotification func(ctx context.Context, creatorAgent *store.Agent, targetAgent *store.Agent, targetSlug string, evt store.ScheduledEvent, message string)
	Now                       func() time.Time
	Logger                    *slog.Logger
}

// WakeRetryNotifier handles final-failure notifications when a capacity-blocked
// scheduled wake reaches a capacity-exhaustion terminal state (30m deadline
// reached, queue drop, or superseded by the next recurring tick).
type WakeRetryNotifier struct {
	store                     store.Store
	resolveCreatorUser        func(ctx context.Context, createdBy string) *store.User
	writeUserNotification     func(ctx context.Context, n WakeFailureUserNotice) error
	dispatchAgentNotification func(ctx context.Context, creatorAgent *store.Agent, targetAgent *store.Agent, targetSlug string, evt store.ScheduledEvent, message string)
	now                       func() time.Time
	logger                    *slog.Logger
}

// NewWakeRetryNotifier constructs a WakeRetryNotifier from deps.
func NewWakeRetryNotifier(deps WakeRetryNotifyDeps) *WakeRetryNotifier {
	nowFn := deps.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	logger := deps.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &WakeRetryNotifier{
		store:                     deps.Store,
		resolveCreatorUser:        deps.ResolveCreatorUser,
		writeUserNotification:     deps.WriteUserNotification,
		dispatchAgentNotification: deps.DispatchAgentNotification,
		now:                       nowFn,
		logger:                    logger,
	}
}

// Notify implements WakeRetryExhaustedHook. It enforces the 1-hour per-schedule
// cooldown for recurring schedules, emits a content-free Hub user notification
// to the creator's owning user (falling back to the target agent's owner), and
// dispatches a structured system notification to a live creating agent distinct
// from the target. Errors are logged at WARN and never propagate to callers.
func (n *WakeRetryNotifier) Notify(ctx context.Context, evt store.ScheduledEvent, sched *store.Schedule, failureReason string) {
	if n == nil || n.store == nil {
		return
	}
	now := n.now().UTC().Truncate(time.Microsecond)

	// Cooldown gate (recurring schedules only). One-shot events always notify once.
	if evt.ScheduleID != "" {
		claimed, err := n.store.ClaimScheduleWakeFailureNotifyCooldown(ctx, evt.ScheduleID, now, WakeFailureNotifyCooldown)
		if err != nil {
			n.logger.Warn("scheduler: failed to claim wake-failure notification cooldown",
				"scheduleID", evt.ScheduleID, "eventID", evt.ID, "error", err)
			return
		}
		if !claimed {
			n.logger.Info("scheduler: skipping wake-failure notification",
				"scheduleID", evt.ScheduleID, "eventID", evt.ID, "reason", "cooldown_active")
			return
		}
	}

	var payload firepayload.MessageEventPayload
	if evt.Payload != "" {
		_ = json.Unmarshal([]byte(evt.Payload), &payload)
	}

	targetAgent := n.resolveTargetAgent(ctx, evt.ProjectID, payload)
	targetSlug := resolveTargetSlug(targetAgent, payload)
	msg := FormatWakeFailureMessage(evt, sched, targetSlug, failureReason)

	// Step A — Owning User Hub Notification.
	n.notifyOwningUser(ctx, evt, targetAgent, msg)

	// Step B — Live Creating Agent Notification.
	n.notifyCreatingAgent(ctx, evt, payload, targetAgent, targetSlug, msg)
}

func (n *WakeRetryNotifier) resolveTargetAgent(ctx context.Context, projectID string, p firepayload.MessageEventPayload) *store.Agent {
	if p.AgentID != "" {
		if a, err := n.store.GetAgent(ctx, p.AgentID); err == nil && a != nil {
			return a
		}
	}
	if p.AgentName != "" && projectID != "" {
		if a, err := n.store.GetAgentBySlug(ctx, projectID, p.AgentName); err == nil && a != nil {
			return a
		}
	}
	return nil
}

func resolveTargetSlug(targetAgent *store.Agent, p firepayload.MessageEventPayload) string {
	if targetAgent != nil {
		if s := sanitizeWakeNoticeLabel(targetAgent.Slug); s != "" {
			return s
		}
	}
	if s := sanitizeWakeNoticeLabel(p.AgentName); s != "" {
		return s
	}
	if s := sanitizeWakeNoticeLabel(p.AgentID); s != "" {
		return s
	}
	return "unknown"
}

func (n *WakeRetryNotifier) notifyOwningUser(ctx context.Context, evt store.ScheduledEvent, targetAgent *store.Agent, msg string) {
	if n.writeUserNotification == nil {
		return
	}
	var recipient *store.User
	if n.resolveCreatorUser != nil && evt.CreatedBy != "" {
		recipient = n.resolveCreatorUser(ctx, evt.CreatedBy)
	}
	if recipient == nil {
		recipient = n.resolveTargetOwnerUser(ctx, targetAgent)
	}
	if recipient == nil {
		return
	}
	targetAgentID := ""
	if targetAgent != nil {
		targetAgentID = targetAgent.ID
	}
	err := n.writeUserNotification(ctx, WakeFailureUserNotice{
		Kind:             store.NotificationKindScheduleWakeFailed,
		ResourceType:     store.NotificationResourceScheduledEvent,
		ResourceID:       evt.ID,
		Status:           store.NotificationStatusScheduleWakeFailed,
		ProjectID:        evt.ProjectID,
		SubscriberUserID: recipient.ID,
		AgentID:          targetAgentID,
		Message:          msg,
	})
	if err != nil {
		n.logger.Warn("scheduler: failed to write wake-failure user notification",
			"scheduleID", evt.ScheduleID, "eventID", evt.ID, "userID", recipient.ID, "error", err)
	}
}

func (n *WakeRetryNotifier) resolveTargetOwnerUser(ctx context.Context, targetAgent *store.Agent) *store.User {
	if targetAgent == nil {
		return nil
	}
	candidates := make([]string, 0, 2)
	if targetAgent.OwnerID != "" {
		candidates = append(candidates, targetAgent.OwnerID)
	}
	if len(targetAgent.Ancestry) > 0 && targetAgent.Ancestry[0] != "" {
		candidates = append(candidates, targetAgent.Ancestry[0])
	}
	for _, id := range candidates {
		if id == targetAgent.ID {
			continue
		}
		u, err := n.store.GetUser(ctx, id)
		if err == nil && u != nil {
			return u
		}
		if err != nil && !errors.Is(err, store.ErrNotFound) && !errors.Is(err, store.ErrInvalidInput) {
			n.logger.Warn("scheduler: failed to look up target agent owner for wake-failure notification",
				"agentID", targetAgent.ID, "candidateUserID", id, "error", err)
		}
	}
	return nil
}

func (n *WakeRetryNotifier) notifyCreatingAgent(
	ctx context.Context,
	evt store.ScheduledEvent,
	payload firepayload.MessageEventPayload,
	targetAgent *store.Agent,
	targetSlug string,
	msg string,
) {
	if n.dispatchAgentNotification == nil || evt.CreatedBy == "" {
		return
	}
	creatorAgent, err := n.store.GetAgent(ctx, evt.CreatedBy)
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) && !errors.Is(err, store.ErrInvalidInput) {
			n.logger.Warn("scheduler: failed to look up creating agent for wake-failure notification",
				"eventID", evt.ID, "createdBy", evt.CreatedBy, "error", err)
		}
		return
	}
	if creatorAgent == nil || !creatorAgent.DeletedAt.IsZero() {
		return
	}
	if creatorAgent.ProjectID != evt.ProjectID {
		return
	}
	if isTerminalAgentPhase(creatorAgent.Phase) {
		return
	}
	// Skip self-callback schedules where the creator is the target that failed to wake.
	if targetAgent != nil && creatorAgent.ID == targetAgent.ID {
		return
	}
	if payload.AgentID != "" && creatorAgent.ID == payload.AgentID {
		return
	}
	n.dispatchAgentNotification(ctx, creatorAgent, targetAgent, targetSlug, evt, msg)
}

func isTerminalAgentPhase(phase string) bool {
	switch state.Phase(phase) {
	case state.PhaseStopped, state.PhaseError, state.PhaseHalted:
		return true
	default:
		return false
	}
}

// FormatWakeFailureMessage formats the fixed, content-free notification text
// for a capacity-exhausted or superseded scheduled wake. It never includes the
// scheduled message body.
func FormatWakeFailureMessage(evt store.ScheduledEvent, sched *store.Schedule, targetSlug string, failureReason string) string {
	slug := sanitizeWakeNoticeLabel(targetSlug)
	if slug == "" {
		slug = "unknown"
	}
	if evt.ScheduleID != "" {
		name := ""
		if sched != nil {
			name = sanitizeWakeNoticeLabel(sched.Name)
		}
		if name == "" {
			name = sanitizeWakeNoticeLabel(evt.Name)
		}
		if name == "" {
			name = shortEventID(evt.ScheduleID)
		}
		if failureReason == store.ScheduledEventFailureReasonSuperseded {
			return fmt.Sprintf("Schedule %q could not wake agent %q (superseded by the next run while waiting for broker capacity).", name, slug)
		}
		return fmt.Sprintf("Schedule %q could not wake agent %q after %d retries (broker at max_agents_per_broker capacity).", name, slug, evt.RetryCount)
	}
	nameOrID := sanitizeWakeNoticeLabel(evt.Name)
	if nameOrID == "" {
		nameOrID = shortEventID(evt.ID)
	}
	return fmt.Sprintf("Scheduled event %q could not wake agent %q after %d retries (broker at max_agents_per_broker capacity).", nameOrID, slug, evt.RetryCount)
}

func shortEventID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	if id == "" {
		return "unknown"
	}
	return id
}

// sanitizeWakeNoticeLabel strips control/format runes, collapses whitespace to
// single spaces, and caps length so labels render safely on one line.
func sanitizeWakeNoticeLabel(s string) string {
	var b strings.Builder
	n := 0
	space := false
	for _, r := range s {
		switch {
		case r == utf8.RuneError, r == '\u2028', r == '\u2029',
			unicode.Is(unicode.Cc, r), unicode.Is(unicode.Cf, r):
			continue
		case unicode.IsSpace(r):
			space = n > 0
			continue
		}
		need := 1
		if space {
			need = 2
		}
		if n+need > wakeFailureLabelMaxRunes {
			break
		}
		if space {
			b.WriteByte(' ')
			space = false
		}
		b.WriteRune(r)
		n += need
	}
	return b.String()
}
