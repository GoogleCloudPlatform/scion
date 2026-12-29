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

// Package sessionstall implements Hub-side session-start stall detection,
// writer precedence, and retraction rules (ptone/scion#13099).
package sessionstall

import (
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// ReasonSessionStartTimeout is the stall_reason recorded when a hook-mode
// harness does not reach SessionStart within ReadyDeadline.
const ReasonSessionStartTimeout = "session_start_timeout"

// DefaultTimeoutMessage is persisted when a readiness-timeout report carries
// no pane-tail detail.
const DefaultTimeoutMessage = "Harness did not reach SessionStart within readiness deadline"

// ErrTargetSessionStalledMessage is the fire error returned when a scheduled
// message targets an agent that stalled during initialization before reaching
// SessionStart.
const ErrTargetSessionStalledMessage = "target agent harness did not reach SessionStart (stalled during initialization)"

const maxDeliveryFailCooldownEntries = 4096

const maxDetailBytes = 400

// ansiCSIRe strips ANSI CSI/OSC escape sequences from untrusted pane output.
var ansiCSIRe = regexp.MustCompile(`\x1b(?:\[[0-9;?]*[ -/]*[@-~]|\][^\x07\x1b]*(?:\x07|\x1b\\))`)

// IsSessionStalled reports whether agent is currently stalled during
// initialization (before reaching SessionStart).
func IsSessionStalled(agent *store.Agent) bool {
	if agent == nil {
		return false
	}
	return agent.Activity == string(state.ActivityStalled) &&
		agent.StalledFromActivity == string(state.ActivityInitializing)
}

// ConfirmsSession reports whether status proves the harness has reached a
// live session: "Session started", "Harness ready", or any active turn
// progress hook (thinking, executing, working) with a non-pre-hook message.
func ConfirmsSession(status store.AgentStatusUpdate) bool {
	if status.ReadinessFailed {
		return false
	}
	if status.Message == "Session started" || status.Message == "Harness ready" {
		return true
	}
	switch state.Activity(status.Activity) {
	case state.ActivityThinking, state.ActivityExecuting, state.ActivityWorking:
		return !state.IsPreHookStartupMessage(status.Message)
	default:
		return false
	}
}

// ApplyStatusUpdate applies the §3.3 session-stall writer precedence rules to
// a guarded agent status update before persisting it to the store:
//
//   - If status.ReadinessFailed is set and experimentEnabled is true:
//   - If agent.SessionConfirmedAt != nil (late arrival race), the readiness
//     failure is ignored and its status fields are cleared (ignored=true).
//   - If status.Activity == "initializing" (and phase is empty or running),
//     the Hub transitions the update to running/stalled with
//     StalledFromActivity="initializing", StallReason=reason, and a
//     sanitized detail message (stalled=true).
//   - If status.ReadinessFailed is set and experimentEnabled is false:
//   - ReadinessFailed/ReadinessReason are cleared; if the update only
//     carried the readiness failure while initializing, ignored=true.
//   - Otherwise, if ConfirmsSession(*status) is true, status.ConfirmSession is
//     set so the store stamps session_confirmed_at = now and clears any
//     stalled state.
func ApplyStatusUpdate(agent *store.Agent, status *store.AgentStatusUpdate, experimentEnabled bool) (stalled bool, ignored bool) {
	if status == nil {
		return false, false
	}
	if status.ReadinessFailed {
		reason := NormalizeReason(status.ReadinessReason)
		status.ReadinessFailed = false
		status.ReadinessReason = ""

		if !experimentEnabled {
			return false, true
		}
		// Ignore late-arrival races when the session is already confirmed or
		// the stored row is no longer initializing (e.g. pre-existing running
		// rows or mid-run experiment toggles).
		if agent != nil && (agent.SessionConfirmedAt != nil || agent.Activity != string(state.ActivityInitializing)) {
			status.Phase = ""
			status.Activity = ""
			status.Message = ""
			return false, true
		}
		if status.Activity == string(state.ActivityInitializing) &&
			(status.Phase == "" || status.Phase == string(state.PhaseRunning)) {
			status.Phase = string(state.PhaseRunning)
			status.Activity = string(state.ActivityStalled)
			status.StalledFromActivity = string(state.ActivityInitializing)
			status.StallReason = &reason
			status.Message = SanitizeDetail(status.Message)
			return true, false
		}
		return false, false
	}

	if ConfirmsSession(*status) {
		status.ConfirmSession = true
	} else if status.Phase == string(state.PhaseStarting) &&
		(agent == nil || agent.Phase != string(state.PhaseSuspended)) {
		status.ClearSessionConfirmed = true
	}
	return false, false
}

// PreserveHeartbeatMessage prevents a routine broker heartbeat from wiping a
// Hub-persisted stall hint or session-stall pane-tail detail while the agent
// remains stalled.
func PreserveHeartbeatMessage(agent *store.Agent, statusUpdate *store.AgentStatusUpdate, hbPhase state.Phase) {
	if agent == nil || statusUpdate == nil {
		return
	}
	if agent.Activity != string(state.ActivityStalled) || statusUpdate.Activity != "" {
		return
	}
	if hbPhase == state.PhaseStopped || hbPhase == state.PhaseError {
		return
	}
	if agent.Message == state.StalledNoHookActivityHint || IsSessionStalled(agent) {
		statusUpdate.Message = ""
	}
}

// NormalizeReason maps an untrusted readiness failure reason onto the known
// reason allow-list. Currently only ReasonSessionStartTimeout is supported, so
// empty or unrecognised values normalize to it.
func NormalizeReason(_ string) string {
	return ReasonSessionStartTimeout
}

// SanitizeDetail strips ANSI escape sequences, NUL bytes, and ASCII control
// characters from untrusted container pane output, collapses whitespace, and
// caps the result at maxDetailBytes on a valid UTF-8 boundary.
func SanitizeDetail(raw string) string {
	if raw == "" {
		return DefaultTimeoutMessage
	}
	cleaned := ansiCSIRe.ReplaceAllString(raw, "")
	var b strings.Builder
	b.Grow(len(cleaned))
	for _, r := range cleaned {
		if r == 0 || r == 0x7f || (r < 0x20 && r != '\t' && r != '\n' && r != '\r') {
			continue
		}
		if r == '\t' || r == '\n' || r == '\r' {
			b.WriteByte(' ')
			continue
		}
		b.WriteRune(r)
	}
	collapsed := strings.Join(strings.Fields(b.String()), " ")
	if collapsed == "" {
		return DefaultTimeoutMessage
	}
	if len(collapsed) <= maxDetailBytes {
		return collapsed
	}
	// Truncate on a UTF-8 rune boundary.
	cut := maxDetailBytes
	for cut > 0 && !utf8.RuneStart(collapsed[cut]) {
		cut--
	}
	return strings.TrimSpace(collapsed[:cut])
}

// IsScheduleEventCreator reports whether (callerType, callerID) is the exact
// creator of evt. Callers must still enforce project-scope equality
// (evt.ProjectID == msg.ProjectID) and any scoped-token / agent-project
// checks at the authorization boundary.
func IsScheduleEventCreator(evt *store.ScheduledEvent, callerType, callerID string) bool {
	if evt == nil || callerID == "" || evt.CreatedBy == "" {
		return false
	}
	normalizedKind := callerType
	if normalizedKind == "dev" {
		normalizedKind = "user"
	}
	if normalizedKind != "user" && normalizedKind != "agent" {
		return false
	}
	if evt.CreatedBy != callerID {
		return false
	}
	if evt.InitiatorPrincipalID != "" && evt.InitiatorPrincipalID != callerID {
		return false
	}
	if evt.InitiatorPrincipalKind != "" && evt.InitiatorPrincipalKind != normalizedKind {
		return false
	}
	return true
}

// DeliveryFailCooldown gates async DELIVERY_FAILED creator notifications per
// (scheduleKey, targetAgentID) so recurring schedules hitting a stalled target
// do not spam their creator.
type DeliveryFailCooldown struct {
	mu      sync.Mutex
	entries map[string]time.Time
}

// Allow reports whether a DELIVERY_FAILED notice for (scheduleKey,
// targetAgentID) may be sent at now under cooldown. When allowed, it records
// the cooldown window until now+cooldown.
func (c *DeliveryFailCooldown) Allow(scheduleKey, targetAgentID string, now time.Time, cooldown time.Duration) bool {
	if c == nil || scheduleKey == "" || targetAgentID == "" {
		return true
	}
	if cooldown <= 0 {
		return true
	}
	key := scheduleKey + "\x00" + targetAgentID
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[string]time.Time)
	}
	if until, ok := c.entries[key]; ok && now.Before(until) {
		return false
	}
	if len(c.entries) >= maxDeliveryFailCooldownEntries {
		for k, until := range c.entries {
			if !now.Before(until) {
				delete(c.entries, k)
			}
		}
		if len(c.entries) >= maxDeliveryFailCooldownEntries {
			// Evict oldest entry if all are still active.
			var oldestKey string
			var oldestUntil time.Time
			for k, until := range c.entries {
				if oldestKey == "" || until.Before(oldestUntil) {
					oldestKey = k
					oldestUntil = until
				}
			}
			if oldestKey != "" {
				delete(c.entries, oldestKey)
			}
		}
	}
	c.entries[key] = now.Add(cooldown)
	return true
}
