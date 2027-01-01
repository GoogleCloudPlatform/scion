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
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/sessionstall"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/versionskew"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
)

func (s *Server) updateAgentStatus(w http.ResponseWriter, r *http.Request, id string) {
	ctx := r.Context()
	identity := GetIdentityFromContext(ctx)

	// before is the row as read ahead of the write, for the
	// limits_exceeded stop, error phase log, and visible-change publish check
	// below; nil when neither authorization nor the guards read it.
	var before *store.Agent

	// Every identity kind is handled explicitly; there is no fall-through.
	// Agents may update only their own status and need the status scope.
	// Any other caller must be authorized to update the agent itself.
	switch ident := identity.(type) {
	case nil:
		Unauthorized(w)
		return
	case AgentIdentity:
		if ident.ID() != id {
			writeError(w, http.StatusForbidden, ErrCodeForbidden, "Agents can only update their own status", nil)
			return
		}
		if !ident.HasScope(ScopeAgentStatusUpdate) {
			writeError(w, http.StatusForbidden, ErrCodeForbidden, "Missing required scope: agent:status:update", nil)
			return
		}
	default:
		agent, err := s.store.GetAgent(ctx, id)
		if err != nil {
			writeErrorFromErr(w, err, "")
			return
		}
		// SECURITY-GATE: CheckAccess — non-agent callers need update access
		// to this specific agent.
		if !s.authorize(w, r, agentResource(agent), ActionUpdate) {
			return
		}
		before = agent
	}

	// The body is a store.AgentStatusUpdate plus sshHostKey, which is
	// recorded on its own (recordAgentSSHHostKey) and never reaches the
	// status write.
	var body struct {
		store.AgentStatusUpdate
		SSHHostKey string `json:"sshHostKey,omitempty"`
	}
	if err := readJSON(r, &body); err != nil {
		BadRequest(w, "Invalid request body: "+err.Error())
		return
	}
	status := body.AgentStatusUpdate
	if body.SSHHostKey != "" {
		s.recordAgentSSHHostKey(r, id, body.SSHHostKey)
	}

	// Validate ExitReason before passing to the store: only known
	// state.ExitReason values are valid. Silently drop invalid values
	// rather than rejecting the entire status update.
	if status.ExitReason != "" && !isValidExitReason(status.ExitReason) {
		status.ExitReason = "" // silently drop invalid values
	}

	// Sanitize agent-reported startup provenance and warnings at the Hub
	// boundary before persisting.
	if status.ReportedRuntime != nil {
		status.ReportedRuntime = versionskew.SanitizeReportedRuntime(status.ReportedRuntime)
	}
	if status.StartupWarnings != nil {
		status.StartupWarnings = versionskew.SanitizeStartupWarnings(status.StartupWarnings)
	}

	// Observability only: sciontool init reports elapsed-since-process-start
	// via Metadata["startup_ms"] on its first running status report. Log the
	// parsed value only — never the rest of the Metadata map — so start-time
	// attribution does not depend on persisting a new column.
	if raw, ok := status.Metadata["startup_ms"]; ok {
		if ms, parseErr := strconv.ParseInt(raw, 10, 64); parseErr == nil {
			s.agentLifecycleLog.Info("agent reported startup timing", "agent_id", id, "startup_ms", ms)
		}
	}

	// Guard against phase regressions and auto-correct phase from activity.
	// The guards run whenever the update touches a field they own —
	// Phase/Activity/Message/ExitCode/ExitReason — so a message-only or
	// exit-only POST is subject to the same reincarnation-sticky Guard 0b as
	// a phase report (ptone/scion#2267). Fields the guards never touch
	// (heartbeat, tool name, task summary, limits, ...) skip the extra read.
	//
	// The report descriptor is set first, from the caller's identity (never
	// from the body), so the restart-window guard below and the store read
	// the same values. The report is the agent's own: it is subject to the
	// run check and to suspended's and halted's stickiness, and never halts.
	// ReportRunID is the run of the token that sent it (the store drops a
	// report of another run, ptone/scion#4853). Only the agent's own token
	// marks a run-less report as an agent's: a user or service with update
	// access sends no run either. statusUpdateIsEmpty ignores all three.
	status.ReportSource = store.StatusReportSourceAgent
	status.ReportRunID = presentedAgentTokenRunID(ctx)
	_, status.ReportAgentToken = identity.(AgentIdentity)
	var sessionStalled bool
	if statusUpdateTouchesGuardedFields(status) {
		agent, err := s.store.GetAgent(ctx, id)
		if err != nil {
			writeErrorFromErr(w, err, "")
			return
		}
		before = agent

		// Observability only: start-time attribution from agent.Created to
		// init-ready and harness-ready status reports. A no-auth/drop-to-shell
		// agent never runs a harness session, so it never emits SessionStart
		// and only ever reaches the first case below (see ptone/scion#2519):
		//
		//  - "Agent started" (activity=initializing): sciontool init's own
		//    report, right after the supervised child process starts (same
		//    request that carries Metadata["startup_ms"] above; activity
		//    changed from working to initializing in ptone/scion#4483). Fires
		//    for every agent, including no-auth/drop-to-shell ones. This is
		//    the dispatch-to-init-ready number.
		//  - "Session started" (activity=working): the harness's SessionStart
		//    hook (see ReportState's one call site for EventSessionStart in
		//    pkg/sciontool/hooks/handlers/hub.go). Only fires once a real
		//    harness session starts, i.e. when credentials are configured.
		//    This is the dispatch-to-harness-ready number.
		//  - "Harness ready" / "Harness started" (activity=working or idle):
		//    watchHarnessReady's transition out of initializing once the hook
		//    marker or settle window completes (cmd/sciontool/commands/init_ready_watch.go).
		//
		// Logging every time a matching report arrives, rather than tracking
		// a persisted "first report" flag — testers take the earliest line
		// per agent and source as the number.
		if status.Phase == string(state.PhaseRunning) && !agent.Created.IsZero() {
			switch {
			case status.Activity == string(state.ActivityInitializing) && status.Message == "Agent started":
				s.agentLifecycleLog.Info("dispatch ready: Agent started status received",
					"agent_id", id, "since_create_ms", time.Since(agent.Created).Milliseconds())
			case status.Activity == string(state.ActivityWorking) && status.Message == "Session started":
				s.agentLifecycleLog.Info("harness ready: SessionStart status received",
					"agent_id", id, "since_create_ms", time.Since(agent.Created).Milliseconds())
			case (status.Activity == string(state.ActivityWorking) || status.Activity == string(state.ActivityIdle)) && status.Message == "Harness ready":
				s.agentLifecycleLog.Info("harness ready: Harness ready status received",
					"agent_id", id, "since_create_ms", time.Since(agent.Created).Milliseconds())
			case (status.Activity == string(state.ActivityWorking) || status.Activity == string(state.ActivityIdle)) && status.Message == "Harness started":
				s.agentLifecycleLog.Info("harness ready: Harness started status received",
					"agent_id", id, "since_create_ms", time.Since(agent.Created).Milliseconds())
			}
		}

		terminalGuarded := guardAgentPhaseTransition(agent, &status)
		// Guard 0f applies to the agent's own reports only; a user or
		// service with update access is not a container of some run.
		startLaunchGuarded := false
		restartWindowGuarded := false
		if status.ReportAgentToken {
			startLaunchGuarded = guardStartLaunchSelfReport(agent, &status, status.ReportRunID)
			// Restart window: the store drops these fields on the locked
			// row (store.RestartPreMint, store.RunlessAgentTokenReport);
			// dropped here too so an all-dropped report can return
			// applied=false below without an unnecessary write.
			restartWindowGuarded = guardRestartWindowReport(agent, &status, status)
		}
		// If any guard blanked Activity/Phase on a readiness-failure report,
		// also drop the readiness-failure qualifiers so guarded no-op checks
		// treat the report as empty.
		if status.Activity == "" && (status.ReadinessFailed || status.ReadinessReason != "") {
			status.ReadinessFailed = false
			status.ReadinessReason = ""
		}
		// Guarded no-op: when a guard that owns the agent's status (Guard 0c,
		// a delete in progress or a soft-deleted row; Guard 0b, an in-flight
		// `scion reincarnate` migration) has blanked the report and nothing
		// is left to persist, skip the store write and tell the caller the
		// report was not applied, so a dropped report is distinguishable from
		// an accepted one. 200 (not an error) keeps `sciontool status`
		// succeeding; it ignores the body today.
		//
		// Partial apply: if the report also carries fields those guards do
		// not own (heartbeat, toolName, taskSummary, limits, metadata, ...),
		// those are still written and the response is {"applied":true} even
		// though the guarded fields were dropped.
		//
		// Best effort: {"applied":true} means "not guarded when the handler
		// read the agent". A delete or reincarnation claimed between that
		// read and the write can make it inaccurate. The persisted state is
		// still correct: the store repeats Guard 0c, and Guard 0b for a
		// report marked GuardReincarnation, inside the UpdateAgentStatus
		// transaction.
		if reason := statusGuardNoopReason(agent); reason != "" && statusUpdateIsEmpty(status) {
			writeJSON(w, http.StatusOK, statusUpdateResult{Applied: false, Reason: reason})
			return
		}
		if terminalGuarded && statusUpdateIsEmpty(status) {
			writeJSON(w, http.StatusOK, statusUpdateResult{Applied: false, Reason: "terminal_phase"})
			return
		}

		// The same for Guard 0f: a report from a container other than the
		// one an active start launch is launching, with nothing else to
		// persist, is answered as not applied (ptone/scion#4669).
		if startLaunchGuarded && statusUpdateIsEmpty(status) {
			writeJSON(w, http.StatusOK, statusUpdateResult{Applied: false, Reason: statusUpdateReasonStartLaunchOtherRun})
			return
		}
		// The same for the restart window: a report the window dropped,
		// with nothing else to persist, is answered as not applied.
		if restartWindowGuarded && statusUpdateIsEmpty(status) {
			writeJSON(w, http.StatusOK, statusUpdateResult{Applied: false, Reason: statusUpdateReasonRestartWindow})
			return
		}

		// Session-start stall detection (ptone/scion#13099): translate a
		// hook-mode readiness-timeout report into Hub-set ActivityStalled,
		// ignore late-arrival races once SessionConfirmedAt is set, and mark
		// session confirmation on SessionStart / Harness ready / turn hooks.
		if stalled, ignored := sessionstall.ApplyStatusUpdate(agent, &status, s.experimentEnabled(experiments.SessionStartStallDetection)); stalled {
			sessionStalled = true
			reason := ""
			if status.StallReason != nil {
				reason = *status.StallReason
			}
			s.agentLifecycleLog.Info("harness session-start timeout: transitioning agent to stalled",
				"agent_id", id, "stall_reason", reason)
		} else if ignored && statusUpdateIsEmpty(status) {
			writeJSON(w, http.StatusOK, statusUpdateResult{Applied: false, Reason: "session_already_confirmed"})
			return
		}
	}

	// A reincarnation that starts after the read above must still win: the
	// store re-checks Guard 0b on the row it locks (ptone/scion#2887).
	status.GuardReincarnation = true
	if status.BackgroundWork != nil || (status.LiveWork != nil && status.LiveWork.Kind == store.LiveWorkKindBackground) {
		caps := s.backgroundLivenessCaps()
		status.BackgroundLivenessCaps = &caps
	}
	var result store.AgentStatusResult
	status.Result = &result
	status.CapturePriorAgent = true
	if err := s.store.UpdateAgentStatus(ctx, id, status); err != nil {
		writeErrorFromErr(w, err, "")
		return
	}
	// Reconcile the max_agents_per_broker and max_agents_per_project
	// reservations against the phase the store actually persisted on the
	// locked row (ptone/scion#1963, ptone/scion#5788). If a store-level
	// guard (Guard 0b reincarnation, Guard 0c delete hold, run check,
	// restart window, sticky suspended/halted) dropped the phase,
	// WrittenPhase is empty and reservations are left untouched.
	if before != nil && result.WrittenPhase != "" && result.WrittenPhase != result.PriorPhase {
		reconcileAgent := *before
		reconcileAgent.RunID = result.RunID
		s.reconcileBrokerQuotaAfterPhaseWrite(ctx, &reconcileAgent, result.PriorPhase, result.WrittenPhase)
		s.reconcileProjectQuotaAfterPhaseWrite(ctx, &reconcileAgent, result.PriorPhase, result.WrittenPhase)
	}
	// A report moving the current run to limits_exceeded ends that run on
	// its runtime (ptone/scion#7928).
	s.stopRunOnLimitsExceeded(ctx, before, status)
	if status.Phase != "" && !heldMessageTargetPhaseEligible(status.Phase) {
		s.expireHeldMessagesForAgent(ctx, id, holdFailReasonAgentStopped)
	}

	// A heartbeat-only report writes only last_seen, which no status event
	// carries, so it publishes nothing and skips the re-read
	// (ptone/scion#5233). Freshness reaches clients with the next real
	// change, a resync, or the agent list's own refresh. A heartbeat whose
	// live work un-stalled the agent changed its activity, so it publishes
	// (ptone/scion#7855).
	if statusUpdateIsHeartbeatOnly(status) && !result.Unstalled {
		writeJSON(w, http.StatusOK, statusUpdateResult{Applied: true})
		return
	}

	// Publish status event (best-effort: fetch agent for ProjectID). A
	// soft-deleted row publishes nothing: its deletion was already announced,
	// and a late report from its container must not resurrect it in clients.
	// Only a write that changed a field subscribers see publishes, matching
	// broker heartbeat handling (ptone/scion#12489).
	if agent, err := s.store.GetAgent(ctx, id); err == nil {
		if agent.DeletedAt.IsZero() {
			prior := result.PriorAgent
			if prior == nil {
				prior = before
			}
			if agentStatusVisiblyChanged(prior, agent) ||
				(result.PriorActivity == string(state.ActivityWaitingForInput) && agent.Activity != string(state.ActivityWaitingForInput)) {
				publishCtx := withPriorAgentActivity(ctx, result.PriorActivity)
				if shouldSuppressIdleSuspendStoppedNotification(result, agent) {
					publishCtx = withSuppressIdleSuspendStopped(publishCtx)
				}
				s.events.PublishAgentStatus(publishCtx, agent)
			}
			s.logAgentErrorPhaseEntry(before, agent, errorPhaseSourceAgentStatus)
			if sessionStalled && sessionstall.IsSessionStalled(agent) {
				s.expireHeldMessagesForAgent(ctx, id, sessionstall.ReasonSessionStartTimeout, store.MessageHoldKindReady)
			}
			if agentShouldRedriveOnStatusChange(before, agent) {
				s.clearNotReadyBackoff(agent.ID)
				s.scheduleHeldMessageRedrive(agent.ID)
			}
		}
	} else {
		s.agentLifecycleLog.Warn("Failed to fetch agent for status event", "agent_id", id, "error", err)
	}

	writeJSON(w, http.StatusOK, statusUpdateResult{Applied: true})
}

// statusUpdateResult.Reason values for a status report dropped because a
// guard owns the agent's status.
const (
	// statusUpdateReasonDeleteInProgress: a delete holds the agent, or the
	// row is soft-deleted (Guard 0c).
	statusUpdateReasonDeleteInProgress = "delete_in_progress"
	// statusUpdateReasonReincarnationInFlight: a reincarnation owns the
	// agent (Guard 0b).
	statusUpdateReasonReincarnationInFlight = "reincarnation_in_flight"
	// statusUpdateReasonStartLaunchOtherRun: an asynchronous start or
	// restart launch is active and the report's agent token names no run,
	// or another run than the one being launched (Guard 0f).
	statusUpdateReasonStartLaunchOtherRun = "start_launch_other_run"
	// statusUpdateReasonRestartWindow: the report falls in the restart
	// window (store.RestartPreMint, store.RunlessAgentTokenReport): it is of
	// the run being replaced, or an agent token naming no run on a row with
	// a recorded run.
	statusUpdateReasonRestartWindow = "restart_window"
)

// statusGuardNoopReason returns the statusUpdateResult.Reason for the guard
// that blanks every guarded field (Phase/Activity/Message/ExitCode/
// ExitReason) of agent's status reports, or "" when none does. It mirrors
// guardAgentPhaseTransition's order: Guard 0c (delete) takes precedence
// over Guard 0b (reincarnation), and both run before Guard 0 (suspended).
// Guard 0 blanks only Phase/Activity, so it never yields a no-op on its
// own and has no reason here.
func statusGuardNoopReason(agent *store.Agent) string {
	switch {
	case deleteOwnsStatus(agent) || !agent.DeletedAt.IsZero():
		return statusUpdateReasonDeleteInProgress
	case reincarnationInFlight(agent):
		return statusUpdateReasonReincarnationInFlight
	}
	return ""
}

// statusUpdateResult is the response body of POST /agents/{id}/status.
// Applied is false when the hub accepted the request but persisted nothing
// (see Reason).
type statusUpdateResult struct {
	Applied bool   `json:"applied"`
	Reason  string `json:"reason,omitempty"`
}

// statusUpdateTouchesGuardedFields reports whether the update sets any field
// guardAgentPhaseTransition may blank or rewrite. The internal ClearExit,
// ClearActivity, and ClearMessageIf (json:"-") are never set on a decoded
// status POST, so they do not trigger the guards here; statusUpdateIsEmpty
// still counts them.
func statusUpdateTouchesGuardedFields(su store.AgentStatusUpdate) bool {
	return su.Phase != "" || su.Activity != "" || su.Message != "" ||
		su.ExitCode != nil || su.ExitReason != "" ||
		su.ReadinessFailed || su.ReadinessReason != ""
}

// statusUpdateIsEmpty reports whether the update carries nothing for the
// store to persist (beyond the Updated/LastSeen bump every write does).
// Every field counts, including the internal json:"-" ones a decoded status
// POST never sets (ClearExit, ClearActivity, ClearMessageIf,
// ClearTerminalRemnants): erring towards "not empty" only means the store
// write runs.
// The exceptions are the preconditions IfPhase, IfNotTerminalPhase, IfRunID,
// IfIdleSuspendCommit, IfIdleSuspendRecover, IfNoStartClaim,
// IfNoActiveIdleClaim, IfAutoWakeReason, StartWrite,
// SkipContainerStatusIfDeleteHeld, GuardReincarnation, ContainerStatusIf,
// RuntimeStateIf, ReportSource, ReportRunID, ReportAgentToken, Restore,
// SuspendReason, RetainedActivity, RetainedMessage, BackgroundLivenessCaps and PreserveLastSeen,
// and the output Result: they only condition or qualify a write or report on
// it, and persist nothing themselves, so they deliberately do not count.
// TestStatusUpdateIsEmpty_EveryFieldCounts catches a field missing here.
func statusUpdateIsEmpty(su store.AgentStatusUpdate) bool {
	return !statusUpdateTouchesGuardedFields(su) &&
		su.ToolName == "" && su.ConnectionState == "" && su.ContainerStatus == "" &&
		su.RuntimeState == "" && su.TaskSummary == "" && !su.Heartbeat &&
		len(su.Metadata) == 0 && su.CurrentTurns == nil && su.CurrentModelCalls == nil &&
		su.StartedAt == "" && !su.ClearExit && !su.ClearActivity && su.ClearMessageIf == "" &&
		!su.ClearTerminalRemnants && su.LiveWork == nil && su.BackgroundWork == nil &&
		su.ReportedRuntime == nil && su.StartupWarnings == nil &&
		su.StalledFromActivity == "" && su.StallReason == nil &&
		!su.ConfirmSession && !su.ClearSessionConfirmed
}

// statusUpdateIsHeartbeatOnly reports whether su carries the heartbeat flag
// and nothing else statusUpdateIsEmpty counts: the agent's periodic
// heartbeat report. It publishes no status event (ptone/scion#5233). The
// heartbeat's live work (ptone/scion#7855) and background work
// (ptone/scion#9751) keep it heartbeat-only: they write only the live-work
// timestamps, which no status event carries.
func statusUpdateIsHeartbeatOnly(su store.AgentStatusUpdate) bool {
	if !su.Heartbeat {
		return false
	}
	su.Heartbeat = false
	su.LiveWork = nil
	su.BackgroundWork = nil
	return statusUpdateIsEmpty(su)
}

// guardAgentPhaseTransition applies snapshot guards and reports whether it
// discarded an explicit transition away from stopped or error. Phase ordering
// and activity-driven promotion use the row locked by UpdateAgentStatus.
func guardAgentPhaseTransition(agent *store.Agent, status *store.AgentStatusUpdate) bool {
	currentPhase := state.Phase(agent.Phase)

	// Guard 0c: a delete in progress (design ptone/scion#2483 §2.1) or a
	// custody-held delete (P6.2 H3) owns the agent's Phase/Activity/ExitCode/
	// ExitReason/Message, exactly like a reincarnation (Guard 0b): a dying
	// container's report must not revive a row the delete engine is tearing
	// down or holding for capture harvest. A soft-deleted row is done — no
	// report changes it. The store repeats this check inside the
	// UpdateAgentStatus transaction, so a delete claim that lands between
	// this read and that write is still honored.
	if deleteOwnsStatus(agent) || !agent.DeletedAt.IsZero() {
		status.Phase = ""
		status.Activity = ""
		status.ExitCode = nil
		status.ExitReason = ""
		status.Message = ""
		// The store copy of this guard also drops ClearExit and ClearActivity;
		// mirror them so the two stay the same predicate (reports never set them: json:"-").
		status.ClearExit = false
		status.ClearActivity = false
		return false
	}

	// Guard 0b: a `scion reincarnate` migration in flight is sticky like a
	// delete — the reincarnation worker owns Phase/Activity/ExitCode/ExitReason/
	// Message for the agent until it completes or fails, so an async
	// sciontool /status POST from the OLD container racing the migration
	// (e.g. a crash report from the generation the worker is in the middle of
	// tearing down and replacing) must not surface as the agent's live status.
	// ContainerStatus, heartbeat and the other non-status fields are not
	// owned by the worker (reincarnationStepUpdate never writes them), so
	// they are left as reported (partial apply; see updateAgentStatus). It
	// runs before Guard 0 (suspended) because it blanks a
	// superset of Guard 0's fields: a suspended agent with a reincarnation
	// pending (the worker has not yet written its first step) must have a
	// message- or exit-only report dropped too (ptone/scion#2267).
	if reincarnationInFlight(agent) {
		status.Phase = ""
		status.Activity = ""
		status.ExitCode = nil
		status.ExitReason = ""
		status.Message = ""
		return false
	}

	// Guard 0: suspended is sticky against async status updates. When an agent
	// is suspended, its container is being torn down, and the dying container's
	// async sciontool /status POST (e.g. phase=stopped, activity=crashed) must
	// not clobber the suspended phase — otherwise a subsequent /start would not
	// see suspended and would skip the harness --continue (resume) flag.
	// Only explicit start/stop lifecycle actions may leave the suspended phase,
	// and those write phase directly without going through this guard. This is
	// the handler-side fast path; UpdateAgentStatus repeats the check on the
	// locked row so a suspend recorded between the read and the write still
	// wins (ptone/scion#8256).
	if currentPhase == state.PhaseSuspended {
		status.Phase = ""
		status.Activity = ""
		if store.IsGenericShutdownMessage(status.Message) && !store.IsGenericShutdownMessage(agent.Message) {
			status.Message = ""
		}
		return false
	}

	// Guard 0e: halted is sticky against the agent's own reports
	// (ptone/scion#4853). The platform ended the run; only a start or a stop
	// leaves halted. The one exception is a starting/running report (with
	// its activity) while a start claim is held: that is the new run of a
	// start whose outcome was in doubt, restored to halted by its rollback.
	// The store applies the same rule on the locked row. The agent's own
	// report never changes why the run ended either: its exit reason and
	// code are dropped (only the agent runtime's report may refine them).
	if currentPhase == state.PhaseHalted {
		p := state.Phase(status.Phase)
		if agent.StartClaimID != "" && (p == state.PhaseStarting || p == state.PhaseRunning) {
			return false
		}
		status.Phase = ""
		status.Activity = ""
		status.ExitReason = ""
		status.ExitCode = nil
		return false
	}

	if store.GuardTerminalSelfReport(agent, status, status.ExitCode != nil || status.ExitReason != "") {
		return true
	}

	// Guard 0d: a Kubernetes disruption (preempted/evicted) already recorded
	// by a broker heartbeat settles the phase (stopped when the workspace
	// survives the pod, error otherwise; see k8sDisruptionPhase in
	// pkg/runtime). The dying container's own shutdown reports (stopping,
	// then a plain stopped) often arrive after that heartbeat and must not
	// replace it: stopping would leave the agent waiting for a final report
	// that may never come, and stopped would hide an error. A start clears
	// the recorded reason (ClearExit), so a new generation is not affected.
	if disruptionSettled(agent) {
		if p := state.Phase(status.Phase); p == state.PhaseStopping || p == state.PhaseStopped {
			status.Phase = ""
			status.Activity = ""
			if isGenericStopMessage(status.Message) || status.Message == "Agent shutting down" {
				status.Message = ""
			}
		}
	}

	return false
}

// guardRestartWindowReport drops status's Phase, Activity, ExitCode,
// ExitReason and Message when the report (described by report: its source,
// agent-token flag and run) falls in the restart window on agent's
// snapshot: a report of the current run, or of none, while a restart has
// not yet recorded its new run (store.RestartPreMint), or a run-less agent
// token against a row with a minted run (store.RunlessAgentTokenReport).
// It mirrors the store's check on the locked row, which stays
// authoritative, and reports whether it dropped the fields.
func guardRestartWindowReport(agent *store.Agent, status *store.AgentStatusUpdate, report store.AgentStatusUpdate) bool {
	preMint := store.RestartPreMint(agent.StartClaimID != "", agent.StartClaimKind, agent.RunID, agent.RunIDUpdatedAt, agent.StartClaimAt)
	if (preMint && store.RestartPreMintReport(report, agent.RunID)) || store.RunlessAgentTokenReport(report, agent.RunIDUpdatedAt) {
		store.DropReportedStatus(status)
		return true
	}
	return false
}

// guardStartLaunchSelfReport is Guard 0f (design wave 3 D-e, there named
// "Guard 0d"; renamed because 0d and 0e were taken), applied to the
// agent's own status report after guardAgentPhaseTransition: while an
// asynchronous start or restart launch is active on the row, a report whose
// agent token names no run, or a run other than the row's (the run the hub
// recorded for the new start before sending it), comes from the previous
// container, not the one being launched. Its Phase, Activity, ExitCode,
// ExitReason and Message are dropped, as Guards 0b and 0c drop them, so an
// old container's "stopped" cannot end the launch as stopped during
// launch. Other fields apply. A report from the new run's container passes.
// The store already drops any report of another run (the run check in
// UpdateAgentStatus); this guard adds the run-less token, and keeps the
// quota reconcile from acting on such a report. Once the launch has ended
// it no longer applies. It reports whether it applied (blanked the
// report's guarded fields), so a report with nothing else is answered as
// not applied.
func guardStartLaunchSelfReport(agent *store.Agent, status *store.AgentStatusUpdate, tokenRunID string) bool {
	if agent.LaunchState != store.LaunchStateActive ||
		(agent.LaunchKind != store.LaunchKindStart && agent.LaunchKind != store.LaunchKindRestart) {
		return false
	}
	if tokenRunID != "" && tokenRunID == agent.RunID {
		return false
	}
	status.Phase = ""
	status.Activity = ""
	status.ExitCode = nil
	status.ExitReason = ""
	status.Message = ""
	return true
}

// disruptionSettled reports whether agent is stopped or in error with a
// Kubernetes disruption (preempted/evicted) recorded as its exit reason.
func disruptionSettled(agent *store.Agent) bool {
	r := state.ExitReason(agent.ExitReason)
	if r != state.ExitReasonPreempted && r != state.ExitReasonEvicted {
		return false
	}
	return agent.Phase == string(state.PhaseStopped) || agent.Phase == string(state.PhaseError)
}

// errHarnessNoResume is returned by suspendAgent when the agent's harness does
// not support session resume, so suspending would strand it. The wrapped reason
// carries harness-supplied context for the caller's error message.
type errHarnessNoResume struct {
	reason string
}

func (e *errHarnessNoResume) Error() string {
	if e.reason != "" {
		return e.reason
	}
	return "harness does not support session resume"
}

// harnessSupportsResume reports whether the agent's harness supports resuming
// a session, with the harness type it judged and, when unsupported, the
// harness's reason. It delegates directly to resolveAgentHarnessCapabilities
// (stamped harness at create first, else live config resolution via
// effectiveAgentHarnessType, with unnamed agents reporting Resume.Support =
// SupportYes; ptone/scion#7922, ptone/scion#8227) so GET, full-view list,
// manual suspend, auto-suspend and membership-loss suspend always agree.
func (s *Server) harnessSupportsResume(ctx context.Context, agent *store.Agent) (supported bool, harnessType, reason string) {
	return s.harnessSupportsResumeMemo(ctx, agent, nil)
}

func (s *Server) harnessSupportsResumeMemo(ctx context.Context, agent *store.Agent, memo *harnessTypeMemo) (supported bool, harnessType, reason string) {
	if agent != nil && isManagedAgentRuntime(agent.Runtime) {
		return false, agent.Runtime, "managed agent runtimes do not support suspend"
	}
	harnessType = s.effectiveAgentHarnessTypeMemo(ctx, agent, memo)
	caps := agentHarnessCapabilities(agent, harnessType)
	if caps.Resume.Support == api.SupportNo {
		return false, harnessType, caps.Resume.Reason
	}
	return true, harnessType, ""
}

const mutationTypeAgentSuspendForced = "agent.suspend.forced"

// errAgentNeverSuspend is returned by suspendAgent when the agent has an active
// never-suspend policy and the request did not carry force=true.
type errAgentNeverSuspend struct {
	agentName string
}

func (e *errAgentNeverSuspend) Error() string {
	return fmt.Sprintf("agent %q has suspend policy \"never\"; pass force=true to suspend it", e.agentName)
}

// errForceSuspendForbidden is returned by suspendAgent and
// convertHubSuspendToUser when a non-human principal attempts to force-suspend
// a never-suspend agent; only allowlisted human principals may override
// never-suspend.
type errForceSuspendForbidden struct{}

func (e *errForceSuspendForbidden) Error() string {
	return "only human principals may force-suspend a never-suspend agent"
}

// isHumanForceSuspendPrincipal reports whether identity is an allowlisted
// human principal permitted to force-suspend a never-suspend agent.
// Allowlists PrincipalKindUser (interactive session and scoped UAT) and
// PrincipalKindDev only, matching agent.lifecycle.control's admitted human
// credentials and failing closed on nil, agent, delegated-agent, broker,
// federated, visitor, or unclassified identities.
func isHumanForceSuspendPrincipal(identity Identity) bool {
	switch principalContextForIdentity(identity).Kind {
	case PrincipalKindUser, PrincipalKindDev:
		return true
	default:
		return false
	}
}

// neverSuspendOverride evaluates whether a manual suspend of agent is blocked
// by an active never-suspend policy or requires a human force override.
// When neverSuspendActive(agent) is false (experiment off or policy != "never"),
// force is accepted and ignored and (ctx, false, nil) is returned.
func (s *Server) neverSuspendOverride(ctx context.Context, agent *store.Agent) (context.Context, bool, error) {
	if !s.neverSuspendActive(agent) {
		return ctx, false, nil
	}
	if !lifecycleSuspendForceFromContext(ctx) {
		return ctx, false, &errAgentNeverSuspend{agentName: agent.Name}
	}
	if !isHumanForceSuspendPrincipal(GetIdentityFromContext(ctx)) {
		return ctx, false, &errForceSuspendForbidden{}
	}
	return withLifecycleSuspendForced(ctx), true, nil
}

// emitForcedSuspendAudit writes the agent.suspend.forced mutation audit record
// after a forced manual suspend (or auto-wake conversion) succeeds.
func (s *Server) emitForcedSuspendAudit(ctx context.Context, agent *store.Agent, prePhase, preActivity, newPhase string) {
	rec := &store.MutationAuditRecord{
		MutationType:  mutationTypeAgentSuspendForced,
		TargetType:    "agent",
		TargetID:      agent.ID,
		BeforeSummary: fmt.Sprintf("phase=%s activity=%s suspend_policy=%s", prePhase, preActivity, agent.SuspendPolicy),
		AfterSummary:  fmt.Sprintf("phase=%s suspend_reason=%s forced=true", newPhase, state.SuspendReasonUser),
	}
	auditActorFromContext(ctx).ApplyActor(rec)
	applyHubActorFallback(rec)
	s.emitMutationAudit(ctx, rec)
}

// writeNeverSuspendError writes the HTTP 409/403 response for a never-suspend
// refusal returned by neverSuspendOverride / suspendAgent.
func writeNeverSuspendError(w http.ResponseWriter, agentID string, err error) bool {
	var neverSuspend *errAgentNeverSuspend
	if errors.As(err, &neverSuspend) {
		writeError(w, http.StatusConflict, ErrCodeAgentNeverSuspend,
			neverSuspend.Error(), map[string]interface{}{"agentId": agentID})
		return true
	}
	var forceForbidden *errForceSuspendForbidden
	if errors.As(err, &forceForbidden) {
		writeError(w, http.StatusForbidden, ErrCodeForceSuspendForbidden,
			forceForbidden.Error(), map[string]interface{}{"agentId": agentID})
		return true
	}
	return false
}

// suspendReasonForCaller returns SuspendReasonSelf when the authenticated
// caller on ctx is the agent being suspended, and SuspendReasonUser otherwise
// (users, other agents, or internal callers without an agent identity).
func suspendReasonForCaller(ctx context.Context, agentID string) state.SuspendReason {
	if agentID != "" {
		if caller := GetAgentIdentityFromContext(ctx); caller != nil && caller.ID() == agentID {
			return state.SuspendReasonSelf
		}
	}
	return state.SuspendReasonUser
}

// suspendAgent performs the core SUSPEND action for the HTTP lifecycle
// handler (the auto-suspend scheduler runs its own inline copy of these
// steps): it enforces the never-suspend policy, validates harness resume
// support, syncs the workspace on stop, dispatches the container stop to the
// runtime broker, persists phase=suspended (container_status=stopped, retained
// activity preserved or non-retained activity cleared), emits the forced
// suspend audit when overriding never-suspend, and publishes the resulting
// status event. It returns *errAgentNeverSuspend (409),
// *errForceSuspendForbidden (403), or *errHarnessNoResume (400) when the
// request is declined.
// The run intent is set to stopped before the dispatch. The handler passes
// a ctx detached from the client (detachStopFromClient).
func (s *Server) suspendAgent(ctx context.Context, agent *store.Agent) error {
	// Enforce never-suspend before any run-intent or broker mutation.
	// When the experiment is off or the agent is unflagged, neverSuspendActive
	// is false and any force flag is accepted and ignored.
	ctx, forced, err := s.neverSuspendOverride(ctx, agent)
	if err != nil {
		return err
	}
	if ok, _, reason := s.harnessSupportsResume(ctx, agent); !ok {
		return &errHarnessNoResume{reason: reason}
	}
	preActionPhase, preActionSuspendReason, preActionActivity := agent.Phase, agent.SuspendReason, agent.Activity

	// The container is stopped before phase=suspended is written; see
	// beginLifecycleOp.
	defer s.beginLifecycleOp(agent.ID)()

	supersedes := agent.StartClaimID
	intentAt, err := s.recordRunIntent(ctx, agent, store.RunIntentStopped)
	if err != nil {
		return err
	}

	dispatcher := s.GetDispatcher()
	stopRunID := agent.RunID
	preStopRetained := string(state.RetainedSuspendActivity(
		state.Activity(agent.Activity),
		state.Activity(agent.StalledFromActivity),
	))
	preStopMessage := agent.Message
	var (
		captured       *capturedScreen
		suspendOutcome = stopOutcome()
	)
	if dispatcher != nil && agent.RuntimeBrokerID != "" {
		// Run the ephemeral workspace check (ptone/scion#3819) and pre-suspend
		// terminal screen capture (ptone/scion#8530) concurrently before stop.
		captured = s.preSuspendProbes(ctx, dispatcher, agent, true)
		// As for stop, the dispatch is bounded by syncDispatch.
		if err := syncDispatch(ctx, func(dctx context.Context) error {
			var (
				outcome SuspendOutcome
				derr    error
			)
			if sd := s.suspendDispatcher(dispatcher); sd != nil {
				outcome, derr = sd.DispatchAgentSuspend(dctx, agent)
			} else {
				outcome, derr = stopOutcome(), dispatcher.DispatchAgentStop(dctx, agent)
			}
			if derr == nil {
				suspendOutcome = outcome
				slog.Info("Suspend dispatched", "agent_id", agent.ID, "suspend_mode", outcome.Mode)
			}
			return derr
		}); err != nil {
			s.logStopRunMismatch(agent, "suspend", err)
			s.clearWorkspaceAtStop(ctx, agent)
			return err
		}
		// The superseded start claim is released last, after the
		// suspension's status write and quota release: released earlier, a
		// new start could take the claim and then lose its status and
		// reservation to them.
		defer s.releaseSupersededClaim(ctx, agent.ID, supersedes, intentAt)
	}

	// Record the suspension only while the row still holds the run the stop
	// was dispatched for; a newer run keeps its state, credentials and
	// reservation (ptone/scion#2550).
	newPhase := string(state.PhaseSuspended)
	suspendReason := string(suspendReasonForCaller(ctx, agent.ID))
	var stopResult store.AgentStatusResult
	recorded, err := s.recordStopStatus(ctx, agent.ID, stopRunID, "suspend", store.AgentStatusUpdate{
		Phase:                 newPhase,
		ContainerStatus:       "stopped",
		Activity:              "",
		RetainedActivity:      preStopRetained,
		RetainedMessage:       preStopMessage,
		SuspendReason:         suspendReason,
		ClearSessionConfirmed: suspendOutcome.Mode != suspendModeNative,
		Result:                &stopResult,
	})
	if err != nil {
		// The container is stopped but the write failed. Revoke the
		// credentials anyway while the row still holds the stopped run (a
		// check, not a lock), so a stopped container's credentials do not
		// outlive it; a newer run's are left alone.
		if s.stopRunStillCurrent(ctx, agent.ID, stopRunID, "suspend (credential revoke)") {
			s.revokeSuspendedCredentials(ctx, agent.ID)
		}
		return err
	}
	if !recorded {
		return nil
	}

	if forced {
		s.emitForcedSuspendAudit(ctx, agent, preActionPhase, preActionActivity, newPhase)
	}

	s.revokeSuspendedCredentials(ctx, agent.ID)
	// The agent's delegation grants end with the suspension, best effort:
	// exchange and use already deny a suspended agent
	// (.design/agent-delegation.md §16.3). A newer run started since the
	// status write keeps its own grants (ptone/scion#6403).
	s.revokeSuspendedRunDelegationGrantsBestEffort(ctx, agent.ID, stopRunID)

	// syncAgentAfterStopRecord and getAgentBestEffort align the in-memory
	// struct for the HTTP response/event on a detached, bounded context with
	// panic recovery so a refresh fault cannot skip quota or claim releases.
	s.syncAgentAfterStopRecord(ctx, agent, newPhase, suspendReason)
	s.persistSuspendScreen(ctx, agent.ID, captured)
	if fresh := s.getAgentBestEffort(ctx, agent.ID, "suspend"); fresh != nil {
		agent.Activity = fresh.Activity
	}
	// A suspended agent has no running container: release its
	// max_agents_per_broker reservation so it stops consuming broker
	// capacity until it is resumed (ptone/scion#1963), and its
	// max_agents_per_project one (ptone/scion#6033). Guarded on the
	// suspended run, no start-kind claim, and a non-counted phase so a
	// concurrent start keeps its slots (when supersedes != "", deferred
	// releaseSupersededClaim frees the idle slots once the claim clears).
	cond := store.AgentReleaseCond{
		ExpectedRunID:    stopRunID,
		NoStartKindClaim: true,
		NotCounted:       true,
	}
	_, _ = s.releaseBrokerQuotaIf(ctx, agent, cond)
	_, _ = s.releaseProjectQuotaIf(ctx, agent, cond)
	// Defensive guard: handleAgentLifecycle currently admits only running
	// agents or an idle-suspend claim, so this is always true in production,
	// but keeps the dedup invariant local. Synchronous resolution/persistence
	// runs best-effort with detached bounded context and panic recovery, and
	// delivery runs in a detached panic-recovered goroutine; PublishAgentStatus
	// is a non-blocking in-memory publish.
	if isRealThirdPartyLifecycleTransition(preActionPhase, preActionSuspendReason, api.AgentActionSuspend) {
		s.notifyThirdPartyLifecycleAction(ctx, agent, api.AgentActionSuspend, lifecycleStopReasonFromContext(ctx))
	}
	priorActivity := stopResult.PriorActivity
	if stopResult.PriorPhase == "" {
		priorActivity = preActionActivity
	}
	s.events.PublishAgentStatus(withPriorAgentActivity(ctx, priorActivity), agent)
	return nil
}

// revokeSuspendedCredentials revokes every credential of a suspended agent
// (best-effort, Phase 1H). It detaches from ctx's cancellation (preserving
// context values such as the suspending actor for audit attribution) with a
// dedicated timeout so an expiring lifecycle budget cannot cut the revoke
// short and a slow store cannot hang the suspend sequence (ptone/scion#7658).
// A panic inside the store call is recovered and logged so the rest of the
// suspend sequence (delegation grant revoke, quota and claim release) still
// runs (ptone/scion#7659). The agent_credential_revoke mutation audit is
// recorded only after the revoke succeeds: a failed or panicked revoke is
// logged and leaves no record claiming the credentials were revoked
// (ptone/scion#2403).
func (s *Server) revokeSuspendedCredentials(ctx context.Context, agentID string) {
	if s == nil || s.store == nil {
		slog.Warn("Skipping agent credential revoke on suspend: no store configured", "agent_id", agentID)
		return
	}
	_ = runBestEffortCleanupStep(ctx, agentCredentialRevokeTimeout, nil,
		"revoke_suspended_credentials", "Recovered panic revoking agent credentials on suspend",
		[]any{"agent_id", agentID},
		func(revokeCtx context.Context) error {
			if _, err := s.store.RevokeAgentCredentialsByAgent(revokeCtx, agentID, "system", "agent_suspended"); err != nil {
				slog.Warn("Failed to revoke agent credentials on suspend", "agent_id", agentID, "error", err)
				return nil
			}
			record := &store.MutationAuditRecord{
				MutationType: "agent_credential_revoke",
				TargetType:   "agent_credential",
				TargetID:     agentID,
			}
			auditActorFromContext(revokeCtx).ApplyActor(record)
			if record.ActorPrincipalKind == "" {
				// The scheduler's auto-suspend runs with no request principal; the
				// record needs an actor, as for a hub-initiated mint.
				record.ActorPrincipalKind = mintAuditSystemActorKind
				record.ActorPrincipalID = mintAuditSystemActorID
			}
			s.emitMutationAudit(revokeCtx, record)
			return nil
		})
}

// recordRunIntent sets the agent's run intent in the store and mirrors the
// stored value on agent. Every lifecycle path that dispatches a start, stop,
// restart, create or delete records the intent first (see
// TestLifecycleDispatchCallsRecordRunIntent).
func (s *Server) recordRunIntent(ctx context.Context, agent *store.Agent, intent store.RunIntent) (time.Time, error) {
	_, at, err := s.swapRunIntent(ctx, agent, intent)
	return at, err
}

// swapRunIntent is recordRunIntent that also returns the intent the agent
// held before the write ("" for none). A system-initiated stop uses it to
// put back only an intent it actually replaced.
func (s *Server) swapRunIntent(ctx context.Context, agent *store.Agent, intent store.RunIntent) (store.RunIntent, time.Time, error) {
	prior, at, err := s.store.SwapRunIntent(ctx, agent.ID, intent)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("record run intent %s: %w", intent, err)
	}
	agent.RunIntent = intent
	stored := at
	agent.RunIntentAt = &stored
	return prior, at, nil
}

// swapSystemRunIntent records a hub-initiated (non-user) run-intent transition,
// yielding with store.ErrIdleSuspendPrecondition when an active idle-suspend
// claim already owns the agent's shutdown.
func (s *Server) swapSystemRunIntent(ctx context.Context, agent *store.Agent, intent store.RunIntent) (store.RunIntent, time.Time, error) {
	prior, at, err := s.store.SwapSystemRunIntent(ctx, agent.ID, intent)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("record system run intent %s: %w", intent, err)
	}
	agent.RunIntent = intent
	stored := at
	agent.RunIntentAt = &stored
	return prior, at, nil
}

// swapAutoSuspendRunIntent records the stalled auto-suspend run-intent
// transition, yielding with store.ErrIdleSuspendPrecondition when an active
// idle-suspend claim owns shutdown and with store.ErrAgentNeverSuspend when
// requireSuspendPolicyAuto is true and suspend_policy == "never".
func (s *Server) swapAutoSuspendRunIntent(ctx context.Context, agent *store.Agent, intent store.RunIntent, requireSuspendPolicyAuto bool) (store.RunIntent, time.Time, error) {
	prior, at, err := s.store.SwapAutoSuspendRunIntent(ctx, agent.ID, intent, requireSuspendPolicyAuto)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("record auto-suspend run intent %s: %w", intent, err)
	}
	agent.RunIntent = intent
	stored := at
	agent.RunIntentAt = &stored
	return prior, at, nil
}

// userStartIdleSettleWait bounds how long a user start/resume waits for an
// active idle-suspend claim to commit before preempting it directly.
var userStartIdleSettleWait = 2 * time.Second

func (s *Server) waitForIdleSuspendBeforeUserStart(ctx context.Context, agent *store.Agent) {
	budget := userStartIdleSettleWait
	if idleSuspendSettleTimeoutOverride > 0 && idleSuspendSettleTimeoutOverride < budget {
		budget = idleSuspendSettleTimeoutOverride
	}
	wctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	for {
		fresh, err := s.store.GetAgent(wctx, agent.ID)
		if err != nil || fresh == nil {
			return
		}
		*agent = *fresh
		if !fresh.IdleSuspendClaimActive {
			return
		}
		select {
		case <-wctx.Done():
			return
		case <-time.After(scheduledWakePollInterval):
		}
	}
}

// claimIdleSuspend atomically checks the idle-suspend guards on the locked
// agent row, swaps run_intent to stopped, and records an idle-suspend claim
// lease before DispatchAgentStop runs.
func (s *Server) claimIdleSuspend(ctx context.Context, agent *store.Agent, cond store.IdleSuspendCondition) (store.RunIntent, time.Time, time.Time, error) {
	prior, at, claimUntil, err := s.store.ClaimIdleSuspend(ctx, agent.ID, cond)
	if err != nil {
		return "", time.Time{}, time.Time{}, err
	}
	agent.RunIntent = store.RunIntentStopped
	stored := at
	agent.RunIntentAt = &stored
	return prior, at, claimUntil, nil
}

// claimStalledSuspend atomically checks the stalled-suspend guards on the
// locked agent row, swaps run_intent to stopped, and records an auto-suspend
// claim lease with reason "stalled" before DispatchAgentStop runs
// (ptone/scion#9593).
func (s *Server) claimStalledSuspend(ctx context.Context, agent *store.Agent, cond store.StalledSuspendCondition) (store.RunIntent, time.Time, time.Time, error) {
	prior, at, claimUntil, err := s.store.ClaimStalledSuspend(ctx, agent.ID, cond)
	if err != nil {
		return "", time.Time{}, time.Time{}, err
	}
	agent.RunIntent = store.RunIntentStopped
	stored := at
	agent.RunIntentAt = &stored
	return prior, at, claimUntil, nil
}

// AgentLifecycleStartRequest is the optional JSON body for the "start"
// lifecycle action. It is empty for a normal start; ForceResume is only
// meaningful when the agent is in phase=error, where it requests a
// best-effort resume of the interrupted harness session instead of a fresh
// one. See resumeInPlaceDecision for the equivalent semantics on the
// create-agent resume path. AcceptAsyncLaunch opts in to an asynchronous
// start (ptone/scion#4669): when every live hub instance supports async start
// and the broker supports it, the hub answers as soon as the broker accepts the
// start, with the agent in phase starting and an active launch. The
// "restart" action reads the same body for AcceptAsyncLaunch only.
type AgentLifecycleStartRequest struct {
	ForceResume       bool   `json:"forceResume,omitempty"`
	AcceptAsyncLaunch bool   `json:"acceptAsyncLaunch,omitempty"`
	ResumeOnly        bool   `json:"resumeOnly,omitempty"`
	ExpectedAgentID   string `json:"expectedAgentId,omitempty"`
}

func (s *Server) handleAgentLifecycle(w http.ResponseWriter, r *http.Request, id, action string) {
	ctx := r.Context()

	agent, err := s.store.GetAgent(ctx, id)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}
	preActionPhase, preActionSuspendReason, preActionActivity := agent.Phase, agent.SuspendReason, agent.Activity

	// Start gate (design ptone/scion#2483 §2.1). Authz already ran in the
	// caller. This runs before the managed-runtime branch so managed agents
	// get the same answers. Restart is checked here, before its stop leg,
	// so a launching agent is not stopped; the dispatcher guard is the
	// backstop for the start leg. An in-flight launch is answered with 200
	// and the current agent.
	switch action {
	case api.AgentActionStart, api.AgentActionRestart:
		entry := startEntryStart
		if action == api.AgentActionRestart {
			entry = startEntryRestart
		}
		if ref := s.startGate(ctx, agent, entry); ref.refuses() {
			if !ref.InFlight {
				ref.write(w)
				return
			}
			var warnings []string
			if action == api.AgentActionRestart {
				warnings = []string{launchRestartNotPerformedWarning}
			} else if lifecycleStartHasInputs(r) {
				warnings = []string{launchInFlightInputsWarning}
			}
			s.writeLaunchingAgent(ctx, w, agent, warnings)
			return
		}
		// Fail fast on a GCP identity the token-mint gate would refuse.
		// Checked before restart's stop leg, so a refused restart leaves
		// the running agent alone. Stop and suspend are never gated.
		if s.gcpIdentityStartRefusal(ctx, w, agent, action) {
			return
		}
	case api.AgentActionStop, api.AgentActionSuspend:
		// The agent is already going down: stop (and suspend, which would
		// otherwise race the delete's teardown on the broker) is a no-op
		// success.
		if deleteStopNoop(agent) {
			respAgent := *agent
			respAgent.AppliedConfig, respAgent.PendingConfig = s.redactAgentConfigsForResponse(agent.AppliedConfig, agent.PendingConfig, canViewAgentEnv(ctx, s, agent))
			respAgent.Deletion = s.agentDeletionViewForCaller(ctx, agent, time.Now(), callerSeesDeletionDetail(ctx))
			writeJSON(w, http.StatusOK, &respAgent)
			return
		}
	}

	if action == api.AgentActionStop || action == api.AgentActionSuspend {
		stopReq := parseLifecycleStopRequest(r)
		if stopReq.Reason != "" {
			ctx = withLifecycleStopReason(ctx, stopReq.Reason)
			r = r.WithContext(ctx)
		}
		if action == api.AgentActionSuspend && stopReq.Force {
			ctx = withLifecycleSuspendForce(ctx)
			r = r.WithContext(ctx)
		}
	}

	var startReq AgentLifecycleStartRequest
	if action == api.AgentActionStart {
		if !decodeOptionalJSON(w, r, &startReq) {
			return
		}
		if startReq.ExpectedAgentID != "" && agent.ID != startReq.ExpectedAgentID {
			writeError(w, http.StatusConflict, ErrCodeConflict,
				"agent identity does not match expected owner", nil)
			return
		}
		if startReq.ResumeOnly && !agent.IdleSuspendClaimActive &&
			store.EffectiveRestingPhase(agent) != string(state.PhaseSuspended) {
			writeError(w, http.StatusConflict, ErrCodeConflict,
				"agent is not suspended and cannot be resumed", nil)
			return
		}
	}

	// Managed agent lifecycle: handle directly without broker dispatch.
	if isManagedAgentRuntime(agent.Runtime) {
		if action == api.AgentActionStart && startReq.ResumeOnly {
			writeError(w, http.StatusConflict, ErrCodeConflict,
				"agent is not suspended and cannot be resumed", nil)
			return
		}
		s.handleManagedAgentLifecycle(w, r, agent, action)
		return
	}

	// An agent already in phase=suspended is handled in place without broker
	// dispatch (idempotent 200 OK; converts idle/stalled or unheld legacy empty
	// suspend_reason to user).
	if action == api.AgentActionSuspend && s.convertHubSuspendToUser(ctx, w, agent) {
		return
	}

	// Flat placement pre-check for stop and suspend (requirePinnedPlacement),
	// before the stop intent, the offline-stop queue (queueOfflineStop) and
	// any dispatch: a refused stop writes nothing, so no stop_queued state
	// is recorded and the agent's capacity is untouched.
	if action == api.AgentActionStop || action == api.AgentActionSuspend {
		if _, err := s.pinnedPlacementBroker(ctx, agent); err != nil {
			if !writeRuntimeTargetRefusal(w, err) {
				writeErrorFromErr(w, err, "")
			}
			return
		}
	}

	// The start claim a stop supersedes: the one held when the stop is
	// recorded. It is released once the stop's dispatch succeeds.
	stopSupersedes := agent.StartClaimID
	var stopIntentAt time.Time
	if action == api.AgentActionStop {
		// A stop is recorded before the broker check, so it holds even when
		// the broker is offline: the stop is then queued for the broker's
		// reconnect.
		//
		// From the intent write on, the stop no longer follows the client
		// (ptone/scion#4211): a client that gives up must not cancel the
		// stop dispatch or the stopped status write after it. The whole
		// stop is bounded by its write budget; the response is still
		// written on the request.
		stopCtx, cancelStop := detachStopFromClient(ctx, stopWriteBudget())
		defer cancelStop()
		ctx = stopCtx
		intentAt, err := s.recordRunIntent(ctx, agent, store.RunIntentStopped)
		if err != nil {
			writeErrorFromErr(w, err, "")
			return
		}
		stopIntentAt = intentAt
		if !s.brokerReachable(ctx, agent) {
			s.queueOfflineStop(ctx, w, agent, intentAt)
			return
		}
	} else if !s.checkBrokerAvailability(w, r, agent) {
		return
	}

	// While this lifecycle action runs, the agent's container may be
	// legitimately absent with the row still in phase running (for example
	// between the stop and the start of a restart); keep the heartbeat
	// missing-container reconcile away from it until the final status write.
	defer s.beginLifecycleOp(agent.ID)()

	var newPhase string
	var dispatchErr error
	// startStatusWritten: startAgentCore wrote the started status.
	var startStatusWritten bool
	// startFromRest: a start of an agent in an uncounted phase, which
	// startAgentCore marked starting (a new generation).
	var startFromRest bool
	// startDispatched: a start's dispatch through startAgentCore reached the
	// broker successfully (its status write may have failed).
	var startDispatched bool
	// stopRunID is the run a stop is dispatched for; the stopped status is
	// recorded only while the row still holds it (ptone/scion#2550).
	var stopRunID string
	// launchAccepted: a start or restart's start leg was accepted as an
	// asynchronous launch (ptone/scion#4669); the launch's end writes the
	// outcome, so the handler answers with the launching agent and writes
	// no status of its own.
	var launchAccepted bool
	onLaunchAccepted := func(context.Context, *store.Agent) { launchAccepted = true }

	// Collect warnings the start leg raises (hub-side TZ drops and the
	// broker's hub-only env warnings) so the start and restart responses
	// carry them.
	ctx, dispatchWarns := withDispatchWarnings(ctx)

	// If a dispatcher is available, dispatch the operation to the runtime broker
	dispatcher := s.GetDispatcher()

	// sd holds the broker slot across a start or restart's start leg
	// (beginStartDispatch); the final status write below settles it.
	var sd *startDispatch

	switch action {
	case api.AgentActionStart:
		newPhase = string(state.PhaseRunning)
		if dispatcher == nil || agent.RuntimeBrokerID == "" {
			writeError(w, http.StatusBadRequest, ErrCodeValidationError,
				"cannot start agent: no runtime broker available", nil)
			return
		}
		// Resume the harness session when the agent was suspended. An
		// error-phase agent can also request a best-effort resume of its
		// interrupted session by sending forceResume in the request body
		// (mirrors resumeInPlaceDecision's forcedRecovery case for the
		// create-agent resume path). This never applies to any other
		// phase: a running agent must not be recreated out from under
		// itself, and a stopped or halted agent restarts fresh even if
		// asked to resume, matching the create-agent path's behavior.
		if agent.IdleSuspendClaimActive {
			s.waitForIdleSuspendBeforeUserStart(ctx, agent)
		}
		// rest is the effective resting phase (ptone/scion#4669): an error
		// row that remembers the phase a failed asynchronous start began
		// from resumes as that phase would (a suspended memory resumes
		// its session). It is a local only; agent.Phase is not changed.
		rest := store.EffectiveRestingPhase(agent)
		if startReq.ResumeOnly && rest != string(state.PhaseSuspended) && !agent.IdleSuspendClaimActive {
			writeError(w, http.StatusConflict, ErrCodeConflict,
				"agent is not suspended and cannot be resumed", nil)
			return
		}
		forcedRecovery := agent.Phase == string(state.PhaseError) && rest == string(state.PhaseError) && startReq.ForceResume
		if forcedRecovery {
			s.agentLifecycleLog.Warn("Force-resuming agent from error phase via lifecycle start",
				"agent_id", agent.ID, "agent", agent.Name, "container_status", agent.ContainerStatus)
		}
		resume := rest == string(state.PhaseSuspended) || forcedRecovery || agent.IdleSuspendClaimActive
		// Flat placement pre-check: a stale pin is refused before the
		// reservation, the run intent and any credential or run-ID
		// write.
		if err := s.checkPinnedPlacement(agent); err != nil {
			if !writeRuntimeTargetRefusal(w, err) {
				writeErrorFromErr(w, err, "")
			}
			return
		}
		if err := s.checkBrokerPolicyForStart(ctx, agent); err != nil {
			if !writeBrokerPolicyError(w, r, err) {
				writeErrorFromErr(w, err, "")
			}
			return
		}
		// Raw-token budget & unmeasured-harness admission gate (Tokenomics P3.2 B1)
		// before acquiring start claims or capacity so a refused start leaves the agent untouched.
		if err := s.checkTokenBudgetAdmission(ctx, agent, nil); err != nil {
			if !writeTokenBudgetAdmissionError(w, err) {
				writeErrorFromErr(w, err, "")
			}
			return
		}
		// From here the start no longer follows the client
		// (ptone/scion#1961): a client that gives up must not cancel the
		// broker launch, the rollback or the final status write. The
		// dispatch is bounded by syncDispatch (SyncDispatchBound).
		ctx = detachLaunchFromClient(ctx)
		// The response waits on that dispatch for up to
		// syncDispatchTimeout: extend this request's write deadline to
		// cover it (ptone/scion#3890, as ptone/scion#3850 did for create).
		extendWriteDeadlineForSyncDispatch(ctx, w, s.config.WriteTimeout)
		// The start runs under a start claim, which records run intent
		// running (it stays running if the dispatch fails: a failed
		// start is still a start the user asked for). startAgentCore
		// re-reserves the per-broker ceiling before dispatch, exactly
		// as create does (ptone/scion#1963), marks an uncounted agent
		// starting so the quota reconcile keeps the slot
		// (ptone/scion#2014), rolls back the phase and a reservation it
		// made when the start fails (ptone/scion#1978), and writes the
		// started status while the claim is held.
		startFromRest = !isBrokerQuotaCountedPhase(agent.Phase)
		dispatchErr = s.startAgentCore(ctx, agent, StartOpts{Kind: store.StartClaimUser, Resume: resume, SyncDispatchBound: true,
			BudgetChecked: true, AcceptAsyncLaunch: startReq.AcceptAsyncLaunch, OnLaunchAccepted: onLaunchAccepted})
		if dispatchErr == nil && launchAccepted {
			s.writeLaunchAccepted(ctx, w, agent, dispatchWarns.Warnings())
			return
		}
		startDispatched = dispatchErr == nil || errors.Is(dispatchErr, errStartedStatusWrite)
		if dispatchErr == nil {
			startStatusWritten = true
			newPhase = agent.Phase
		} else if errors.Is(dispatchErr, errStartedStatusWrite) {
			// The start succeeded; only its status write failed. The
			// handler's own status write below runs and answers as
			// before if it fails too.
			dispatchErr = nil
		}
	case api.AgentActionStop:
		newPhase = string(state.PhaseStopped)
		// Clear exposed ports — the agent is stopping so its ports are unreachable.
		s.clearExposedPortsForAgent(ctx, agent.ID)
		stopRunID = agent.RunID
		if dispatcher != nil && agent.RuntimeBrokerID != "" {
			// The response waits on the ephemeral workspace check and the
			// stop dispatch: extend this request's
			// write deadline to cover them (ptone/scion#4178).
			extendWriteDeadline(ctx, w, s.config.WriteTimeout, stopWriteBudget())
			// Claim phase=stopping and publish once before broker teardown
			// (ptone/scion#2880); roll back on a failed dispatch if still stopping.
			priorPhase, claimedStopping := s.claimStopStopping(ctx, agent, stopRunID)
			// Warn (never block) when an ephemeral workspace holds work
			// the stop is about to discard (ptone/scion#3819).
			s.checkEphemeralWorkspaceBeforeStop(ctx, dispatcher, agent, true)
			// The dispatch is bounded by syncDispatch, so the stopped
			// status write after it keeps its share of the stop's budget.
			dispatchErr = syncDispatch(ctx, func(dctx context.Context) error {
				return dispatcher.DispatchAgentStop(dctx, agent)
			})
			s.logStopRunMismatch(agent, "stop", dispatchErr)
			if dispatchErr != nil {
				if claimedStopping {
					s.rollbackStopStopping(ctx, agent.ID, priorPhase, stopRunID)
				}
				s.clearWorkspaceAtStop(ctx, agent)
			}
		}
		// The max_agents_per_broker reservation is released once the
		// stopped status is recorded below, for the run that was stopped.
		if dispatchErr == nil {
			// Released last, after the stopped status write and the quota
			// release below (see suspendAgent).
			defer s.releaseSupersededClaim(ctx, agent.ID, stopSupersedes, stopIntentAt)
		}
	case api.AgentActionSuspend:
		// Only running agents (or an agent currently stopping under an active
		// idle auto-suspend claim, which a user suspend converts into a user
		// suspension) can be suspended via the HTTP lifecycle handler.
		idleSuspending := agent.IdleSuspendClaimActive
		if agent.Phase != string(state.PhaseRunning) && !idleSuspending {
			writeError(w, http.StatusBadRequest, ErrCodeValidationError,
				fmt.Sprintf("Cannot suspend agent in phase %q. Only running agents can be suspended.", agent.Phase), nil)
			return
		}
		// Suspend is fully handled by the shared suspendAgent helper, which
		// validates harness resume support, dispatches the stop, persists
		// phase=suspended, and publishes the status event.
		//
		// As for stop, from here the suspend no longer follows the client
		// (ptone/scion#4211), and is bounded by the stop's write budget.
		suspendCtx, cancelSuspend := detachStopFromClient(ctx, stopWriteBudget())
		defer cancelSuspend()
		ctx = suspendCtx
		// The response waits on the same broker work as a stop: extend
		// this request's write deadline to cover it (ptone/scion#4178).
		// Done here because suspendAgent has no ResponseWriter.
		if dispatcher != nil && agent.RuntimeBrokerID != "" {
			extendWriteDeadline(ctx, w, s.config.WriteTimeout, stopWriteBudget())
		}
		if err := s.suspendAgent(ctx, agent); err != nil {
			if writeNeverSuspendError(w, agent.ID, err) {
				return
			}
			var noResume *errHarnessNoResume
			if errors.As(err, &noResume) {
				writeError(w, http.StatusBadRequest, ErrCodeValidationError,
					fmt.Sprintf("Cannot suspend agent: %s. Use 'stop' instead.", noResume.Error()), nil)
				return
			}
			if writeBrokerRuntimeUnavailable(w, err, agent.Runtime) {
				return
			}
			RuntimeError(w, "Failed to dispatch to runtime broker: "+err.Error())
			return
		}
		if agent.Phase != string(state.PhaseSuspended) {
			// The row moved to a newer run while the stop was in flight,
			// so nothing was recorded: answer with the current row, as a
			// stop does.
			if current, gerr := s.store.GetAgent(ctx, agent.ID); gerr == nil {
				agent = current
			}
		}
		respAgent := *agent
		respAgent.AppliedConfig, respAgent.PendingConfig = s.redactAgentConfigsForResponse(agent.AppliedConfig, agent.PendingConfig, canViewAgentEnv(ctx, s, agent))
		writeJSON(w, http.StatusOK, agentLifecycleResponse{Agent: &respAgent, Warnings: dispatchWarns.Warnings()})
		return
	case api.AgentActionRestart:
		newPhase = string(state.PhaseRunning)
		if dispatcher == nil || agent.RuntimeBrokerID == "" {
			writeError(w, http.StatusBadRequest, ErrCodeValidationError,
				"cannot restart agent: no runtime broker available", nil)
			return
		}
		// The optional body's AcceptAsyncLaunch opts the start leg in to
		// an asynchronous start (ptone/scion#4669). A restart never
		// rejected a body, so one that cannot be decoded is ignored, as
		// before.
		var restartReq AgentLifecycleStartRequest
		if err := readOptionalJSON(r, &restartReq); err != nil {
			restartReq = AgentLifecycleStartRequest{}
		}
		var restartClaim *startClaimRun
		// As for start: from here the restart no longer follows the
		// client (ptone/scion#1961). Each leg is bounded by
		// syncDispatch.
		ctx = detachLaunchFromClient(ctx)
		// The response waits on both legs: extend this request's write
		// deadline to cover them (ptone/scion#3890).
		extendWriteDeadline(ctx, w, s.config.WriteTimeout, restartWriteBudget())
		// Refuse before the stop leg: otherwise a broker that cannot run
		// the project's workspace sharing mode would have the agent
		// stopped and then the start refused (design #2703 D3).
		if !s.requireWorkspaceModeBrokerCapabilityForAgent(ctx, w, agent) {
			return
		}
		// Flat placement pre-check, before the broker cap check, the
		// start claim, the run intent and the stop leg: a refused
		// restart never stops the agent.
		if err := s.checkPinnedPlacement(agent); err != nil {
			if !writeRuntimeTargetRefusal(w, err) {
				writeErrorFromErr(w, err, "")
			}
			return
		}
		if err := s.checkBrokerPolicyForStart(ctx, agent); err != nil {
			if !writeBrokerPolicyError(w, r, err) {
				writeErrorFromErr(w, err, "")
			}
			return
		}
		// Raw-token budget & unmeasured-harness admission gate (Tokenomics P3.2 B1)
		// before the stop leg so a refused restart leaves the running agent untouched.
		if err := s.checkTokenBudgetAdmission(ctx, agent, nil); err != nil {
			if !writeTokenBudgetAdmissionError(w, err) {
				writeErrorFromErr(w, err, "")
			}
			return
		}
		// Check the broker cap before the start claim, the run intent
		// write and the stop leg (ptone/scion#2010): a restart refused
		// at the cap must leave the agent as it was, with its container
		// up and its run intent untouched, not stopped and then
		// answered with 429. The reservation is held across both legs
		// (ptone/scion#1978): releasing it after the stop leg and
		// re-reserving before the start leg would let another start
		// take the slot in between. This reserve is a no-op for an
		// agent that already holds one, and applies the cap to an
		// agent that does not (for example, a stopped agent), which
		// is also marked starting until the start leg settles, so the
		// quota reconcile keeps the slot (ptone/scion#2014).
		var err error
		if sd, err = s.reserveStartCapacity(ctx, agent); err != nil {
			if !s.writeStartClaimError(ctx, w, err, agent.ID) && !writeStartQuotaError(w, err) {
				writeErrorFromErr(w, err, "")
			}
			return
		}
		// A restart leaves the agent running. Its start claim (which
		// records that intent) is taken before the stop leg, so no
		// other start runs between the stop and the start. A refused
		// claim undoes the capacity hold.
		if s.startClaimsEnabled() {
			run, err := s.acquireStartClaim(ctx, agent, store.StartClaimRestart)
			if err != nil {
				sd.rollback(ctx)
				if !s.writeStartClaimError(ctx, w, err, agent.ID) {
					writeErrorFromErr(w, err, "")
				}
				return
			}
			restartClaim = run
			// Released on every return that does not reach the start leg.
			defer func() {
				if restartClaim != nil {
					restartClaim.finish(startReleased)
				}
			}()
		}
		// A restart leaves the agent running: record that before the stop
		// leg (with start claims, the restart's claim recorded it).
		if restartClaim == nil {
			if _, err := s.recordRunIntent(ctx, agent, store.RunIntentRunning); err != nil {
				sd.rollback(ctx)
				writeRunIntentError(w, err, agent.ID)
				return
			}
		}
		// Pre-stop env check (ptone/scion#6109): verify Hub-side secret/env
		// resolution (503) and broker-side required env completeness (422)
		// BEFORE DispatchAgentStop so a failing restart leaves the running
		// agent untouched, with its capacity reservation and start claim
		// rolled back cleanly.
		if checker, ok := dispatcher.(startEnvCheckDispatcher); ok {
			ctx = withSeededReprovisionGatheredEnv(ctx, agent)
			previewAgent := previewPendingConfigForRestart(ctx, s, agent)
			checkErr := syncDispatch(ctx, func(dctx context.Context) error {
				return checker.CheckStartEnv(dctx, previewAgent)
			})
			if checkErr != nil {
				sd.rollback(ctx)
				if writeSecretResolutionError(w, checkErr) {
					return
				}
				if writeEnvStillMissingError(ctx, s, w, agent, checkErr) {
					return
				}
				if relayBrokerRefusal(w, checkErr) {
					return
				}
				RuntimeError(w, "Failed to verify restart environment: "+dispatchFailureText(checkErr))
				return
			}
		}
		{
			// Restart is implemented as stop + start so that env vars
			// (API keys, secrets) are re-resolved from Hub storage.
			// The broker already answers a stop of an exited or absent
			// container with success (runtimebroker stopAgent), so the
			// start leg only runs once the old instance is known to be
			// down (ptone/scion#2710).
			//
			// The stop leg records the ephemeral workspace check without
			// warning; the start leg reports the result once
			// (ptone/scion#3819).
			s.checkEphemeralWorkspaceBeforeStop(ctx, dispatcher, agent, false)
			stopErr := syncDispatch(ctx, func(dctx context.Context) error {
				return dispatcher.DispatchAgentStop(dctx, agent)
			})
			// The broker has no runtime of the agent's recorded type
			// registered (ptone/scion#2748): the agent may still be
			// running there, so do not start it anywhere else.
			if writeBrokerRuntimeUnavailable(w, stopErr, agent.Runtime) {
				slog.Warn("Restart: agent's runtime not available on broker, not starting",
					"agent_id", id, "runtime", agent.Runtime)
				s.clearWorkspaceAtStop(ctx, agent)
				sd.rollback(ctx)
				return
			}
			if stopErr != nil {
				if !isRestartStopTolerable(stopErr) {
					// The old instance may still be running (for example,
					// the broker could not reach or resolve it), and a
					// start now could leave two instances. Abort before
					// the start leg. The rollback restores the pre-restart
					// phase and undoes only a reservation this call made,
					// so a running agent keeps the slot it already held.
					slog.Warn("Restart: stop dispatch failed, not starting",
						"agent_id", id, "error", stopErr)
					s.clearWorkspaceAtStop(ctx, agent)
					sd.rollback(ctx)
					writeRestartStopFailed(w, stopErr)
					return
				}
				// The broker reports no running instance: the stop's goal
				// is met, so continue as after a clean stop.
				slog.Info("Restart: agent not running on broker, proceeding with start",
					"agent_id", id, "error", stopErr)
			}
			// The stop leg is confirmed: close the old run's lifecycle
			// segment before the start leg mints the next run (WP1 r5 B1).
			s.recordRestartStopLeg(ctx, agent.ID, agent.RunID)
			// The dying container's own status report (phase stopped)
			// may have released the slot during the stop leg; the restart
			// held it throughout, so put it back without the cap check.
			sd.reassertReservation(ctx)
			// Restart is stop + start: a fresh harness session, not a resume.
			// The start leg runs under the claim taken before the stop leg,
			// with the capacity hold taken before it; its dispatch is bounded
			// by syncDispatch (SyncDispatchBound).
			existing := restartClaim
			restartClaim = nil
			dispatchErr = s.startAgentCore(ctx, agent, StartOpts{Kind: store.StartClaimRestart, Existing: existing, Dispatch: sd, NewGeneration: true, SyncDispatchBound: true,
				BudgetChecked: true, AcceptAsyncLaunch: restartReq.AcceptAsyncLaunch, OnLaunchAccepted: onLaunchAccepted})
			if dispatchErr == nil && launchAccepted {
				// The start leg was accepted as an asynchronous restart
				// launch: its end records running or stopped, keeps or
				// releases the slot and settles the restart's claim.
				s.writeLaunchAccepted(ctx, w, agent, dispatchWarns.Warnings())
				return
			}
			if dispatchErr == nil {
				startStatusWritten = true
				newPhase = agent.Phase
			} else if errors.Is(dispatchErr, errStartedStatusWrite) {
				// The start leg succeeded; only its status write failed:
				// keep the reservation and let the write below run.
				dispatchErr = nil
			}
			if dispatchErr != nil {
				if errors.Is(dispatchErr, errStartClaimLost) {
					// The claim was lost while the start leg ran (a stop
					// superseded it): the container may be up, so no
					// stopped state is recorded and the slot is not
					// released. When the dispatch outcome is unknown,
					// startAgentCore kept the hold's reservation, and a phase
					// the hold marked starting rests at stopped; otherwise it
					// undid only what its hold created. Whoever took the
					// claim settles the slot.
				} else if errors.Is(dispatchErr, store.ErrDeleteInProgress) {
					// A delete claimed the row between the legs
					// (ptone/scion#2550, round 5 N3). The delete engine
					// owns the row now: leave its phase and the
					// reservation it held to the engine, and undo only a
					// reservation this call created. The phase restore
					// is conditional on the row still reading starting,
					// so it leaves the engine's phase alone.
					sd.rollback(ctx)
				} else if startOutcomeOf(dispatchErr) == startUnconfirmed {
					// The start leg may have reached the runtime
					// (ptone/scion#5143, erratum E-33c-1): nothing is
					// recorded stopped and nothing is released. The restart
					// claim stays unconfirmed, startAgentCore kept the hold's
					// reservation and rests the agent at stopped, and the
					// start-claim reaper settles both once a fresh inventory
					// shows the outcome (then the idle release frees the
					// slot of an agent that is not running). A stop_queued
					// status is replaced: the stop leg stopped the old
					// container, so the queued stop is done.
					s.replaceQueuedStop(ctx, agent, "stopped")
					s.publishAgentRow(context.WithoutCancel(ctx), agent.ID, preActionActivity)
				} else {
					// The start leg only runs after the stop leg succeeded
					// or reported no running instance (any other stop error
					// returns above), so the container is down: release the
					// slot and record the stopped state as an explicit stop
					// would, so the agent does not keep showing its
					// pre-restart phase until the next heartbeat.
					sd.settle()
					// Guard on the run this restart left on the row: the
					// failed start leg may keep the run it minted (or the
					// broker's), and the dispatcher keeps agent.RunID in
					// step with it. A run from another caller still misses.
					if restartStoppedRecordable(agent.RunID) && s.recordRestartStopped(ctx, agent.ID, agent.RunID) {
						cond := store.AgentReleaseCond{
							ExpectedRunID:    agent.RunID,
							NoStartKindClaim: true,
							NotCounted:       true,
						}
						_, _ = s.releaseBrokerQuotaIf(ctx, agent, cond)
						_, _ = s.releaseProjectQuotaIf(ctx, agent, cond)
					}
				}
			}
		}
	}

	// If dispatch failed, return error. A required-skill resolution failure
	// keeps the broker's status and code; anything else is a 502.
	if dispatchErr != nil {
		if writeTokenBudgetAdmissionError(w, dispatchErr) {
			return
		}
		if writeBrokerPolicyError(w, r, dispatchErr) {
			return
		}
		if writeAgentTokenRecordError(w, dispatchErr) {
			return
		}
		if s.writeStartClaimError(ctx, w, dispatchErr, agent.ID) || writeStartQuotaError(w, dispatchErr) {
			return
		}
		if ref := deleteClaimedDuringDispatch(dispatchErr, agent.ID); ref != nil {
			ref.write(w)
			return
		}
		// A launch that began after the entry check is caught by the
		// dispatcher guard; answer as the entry check does.
		if refusal := s.launchRefusalFromError(ctx, agent.ID, dispatchErr); refusal != nil {
			if !refusal.InFlight {
				refusal.write(w)
				return
			}
			var warnings []string
			if action == api.AgentActionRestart {
				warnings = []string{launchRestartNotPerformedWarning}
			}
			s.writeLaunchingAgent(ctx, w, agent, warnings)
			return
		}
		if writeBrokerRuntimeUnavailable(w, dispatchErr, agent.Runtime) {
			return
		}
		if writeAgentTokenIssueError(w, dispatchErr) {
			return
		}
		if writeSecretResolutionError(w, dispatchErr) {
			return
		}
		if writeEnvStillMissingError(ctx, s, w, agent, dispatchErr) {
			return
		}
		if writeWorkspaceModeCapabilityError(w, dispatchErr) {
			return
		}
		// A flat Runtime Broker refusal is a definite start failure that no
		// retry can fix: settle it by recording the refusal message on the
		// agent, then relay the refusal.
		s.settleRuntimeTargetRefusal(ctx, agent, dispatchErr)
		if relayDispatchRefusal(w, dispatchErr) {
			return
		}
		if relayIdentityMappingError(w, dispatchErr) {
			return
		}
		if s.relayProjectPathRefusal(ctx, w, agent, dispatchErr) {
			return
		}
		if relayBrokerRefusal(w, dispatchErr) {
			return
		}
		RuntimeError(w, "Failed to dispatch to runtime broker: "+dispatchFailureText(dispatchErr))
		return
	}

	statusUpdate := store.AgentStatusUpdate{
		Phase: newPhase,
	}
	// When stopping, also update container status so the hub immediately
	// reflects the stopped state without waiting for the next heartbeat.
	// (Suspend is handled earlier via suspendAgent and returns before here.)
	if action == api.AgentActionStop {
		statusUpdate.ContainerStatus = "stopped"
		statusUpdate.Activity = ""
		zero := 0
		statusUpdate.ExitCode = &zero
	}
	// When starting or restarting, propagate container status from broker
	// response, and clear any exit reason/code from the prior generation —
	// including a disruption reason recorded while the agent was still
	// running (state.ExitReasonPreempted/ExitReasonEvicted), which the
	// phase-transition clear in UpdateAgentStatus does not catch when the
	// agent was already running (not stopped/error) at dispatch time.
	if action == api.AgentActionStart || action == api.AgentActionRestart {
		freshBrokerCreated := agent.ContainerStatus == "created"
		if freshBrokerCreated {
			if agent.Phase == string(state.PhaseProvisioning) {
				statusUpdate.Phase = agent.Phase
			} else {
				statusUpdate.Phase = string(state.PhaseCreated)
			}
			newPhase = statusUpdate.Phase
			statusUpdate.Restore = true
		}
		if agent.ContainerStatus != "" {
			statusUpdate.ContainerStatus = agent.ContainerStatus
		}
		statusUpdate.ClearExit = true
		statusUpdate.StartWrite = true
		// A new generation: clear the prior one's message and stalled
		// marker too, whatever the row reads now (beginStartDispatch wrote
		// starting, or a restart's stop leg ran, and a heartbeat guarded
		// mid-dispatch may have stored the old container's exit message).
		// A start on an agent that was already running is not a new
		// generation and keeps its live status.
		statusUpdate.ClearTerminalRemnants = action == api.AgentActionRestart || sd.wroteStarting() || startFromRest
	}
	// A start or restart whose broker start landed after a delete won
	// (ptone/scion#3255): the dispatch has already deleted the landed run
	// again (compensateLandedRun), so answer 409 delete_in_progress as the
	// mid-dispatch case does, rather than writing the status and answering
	// 200 (delete-claimed or soft-deleted row) or 404 (row gone). The
	// delete engine owns the row and its reservation. A start through
	// startAgentCore has already written its started status, under its
	// claim, through UpdateAgentStatus: on a delete-held row the store's
	// delete guard keeps the delete's phase and marker (and a row that is
	// gone takes no write), so that write is harmless. Nothing more is
	// written or published here. Reached only after a successful dispatch
	// (dispatchErr == nil above). A restart's start leg holds sd; a start
	// dispatched through startAgentCore sets startDispatched.
	landed := (sd != nil || startDispatched) && (action == api.AgentActionStart || action == api.AgentActionRestart)
	if landed {
		if s.deleteWonAfterLanding(ctx, id) {
			writeDeleteWon(w, id, deletedWhileStartingMessage, dispatchWarns.Warnings())
			return
		}
	}
	var statusResult store.AgentStatusResult
	statusUpdate.Result = &statusResult
	if action == api.AgentActionStop {
		// Only while the row still holds the stopped run: a newer run keeps
		// its state and reservation (ptone/scion#2550).
		recorded, err := s.recordStopStatus(ctx, id, stopRunID, "stop", statusUpdate)
		if err != nil {
			writeErrorFromErr(w, err, "")
			return
		}
		if !recorded {
			current, gerr := s.store.GetAgent(ctx, id)
			if gerr != nil {
				writeErrorFromErr(w, gerr, "")
				return
			}
			respAgent := *current
			respAgent.AppliedConfig, respAgent.PendingConfig = s.redactAgentConfigsForResponse(current.AppliedConfig, current.PendingConfig, canViewAgentEnv(ctx, s, current))
			respAgent.Deletion = s.agentDeletionViewForCaller(ctx, current, time.Now(), callerSeesDeletionDetail(ctx))
			writeJSON(w, http.StatusOK, agentLifecycleResponse{Agent: &respAgent, Warnings: dispatchWarns.Warnings()})
			return
		}
		// A stopped agent has no running container: release its
		// max_agents_per_broker reservation (ptone/scion#1963) and its
		// max_agents_per_project one (ptone/scion#6033), guarded on the
		// stopped run, no start-kind claim, and a non-counted phase (when
		// stopSupersedes != "", deferred releaseSupersededClaim frees the
		// idle slots once the claim clears).
		cond := store.AgentReleaseCond{
			ExpectedRunID:    stopRunID,
			NoStartKindClaim: true,
			NotCounted:       true,
		}
		_, _ = s.releaseBrokerQuotaIf(ctx, agent, cond)
		_, _ = s.releaseProjectQuotaIf(ctx, agent, cond)
	} else if !startStatusWritten {
		// A start or restart run by startAgentCore wrote its status while
		// its claim was held.
		if err := s.store.UpdateAgentStatus(ctx, id, statusUpdate); err != nil {
			// The row was hard-deleted before this write (after the
			// re-read above, or, with no broker, after the start's run
			// intent was recorded): the same delete_in_progress answer
			// (ptone/scion#3697), by deleteWonAfterLanding's rule. Only a
			// start or restart reaches this write today (a stop records its
			// status above), so the action test is always true here; it is
			// kept as a guard should another action reach it. Any other
			// write error is not a delete and answers as before.
			if (action == api.AgentActionStart || action == api.AgentActionRestart) && deleteWonOnRead(nil, err) {
				writeDeleteWon(w, id, deletedWhileStartingMessage, dispatchWarns.Warnings())
				return
			}
			writeErrorFromErr(w, err, "")
			return
		}
	}

	// A successful start/stop/restart clears a failed delete marker
	// (design ptone/scion#2483 §2.1); publish and respond from the stored
	// row, which a racing delete claim may have kept off newPhase.
	reloadErr := s.settleLifecycleWrite(ctx, agent, newPhase)
	reloaded := reloadErr == nil
	// A start or restart whose row a delete holds by now answers 409
	// delete_in_progress, as the landed case above does
	// (ptone/scion#3546): a delete that claimed the row after that re-read
	// either made the store's delete guard neutralise the final write
	// above (which then returns nil), or met no further write at all (a
	// start through startAgentCore wrote its status before the re-read).
	// The check runs on the row settleLifecycleWrite reloaded, with
	// deleteWonAfterLanding's rule: a failed delete, or a deleting row
	// whose lease expired, is a live agent and still answers 200; a row
	// gone by the reload is a delete that won; any other reload error
	// answers as before. Nothing is published and no reservation is
	// re-asserted: the delete engine owns the row, its reservation and the
	// teardown of the run. A delete that claims the row after this reload
	// can still answer 200: a start that completed and then a delete is a
	// valid order.
	if (action == api.AgentActionStart || action == api.AgentActionRestart) && deleteWonOnRead(agent, reloadErr) {
		writeDeleteWon(w, id, deletedWhileStartingMessage, dispatchWarns.Warnings())
		return
	}
	// A stopped report about the old container (its own status POST still
	// in flight, or a heartbeat handled by another replica) can land after
	// the restart's post-stop re-assert and release the slot during the
	// start leg. Re-assert once more now that the final write landed, if the
	// reloaded row is counted and no delete holds it (skipped when the
	// reload failed: the gate would decide on stale columns). A report after
	// this point heals itself: the next running heartbeat re-reserves on
	// stopped -> running (best-effort, with the cap check; at the cap the
	// hourly backfill records it).
	if action == api.AgentActionRestart && sd != nil && reloaded &&
		agentHoldsBrokerCapacityAt(agent, s.quotaStoreNow(ctx), !s.launchCommitQuotaAllowed(ctx)) &&
		agent.DeletedAt.IsZero() && !deletionActive(agent) {
		s.reassertBrokerReservation(ctx, agent)
		s.reassertProjectReservation(ctx, agent, backstopSiteRestart)
	}
	if action == api.AgentActionStop && agent.DeletedAt.IsZero() &&
		isRealThirdPartyLifecycleTransition(preActionPhase, preActionSuspendReason, api.AgentActionStop) {
		s.notifyThirdPartyLifecycleAction(ctx, agent, api.AgentActionStop, lifecycleStopReasonFromContext(ctx))
	}
	priorActivity := statusResult.PriorActivity
	if statusResult.PriorPhase == "" {
		priorActivity = preActionActivity
	}
	s.events.PublishAgentStatus(withPriorAgentActivity(ctx, priorActivity), agent)

	respAgent := *agent
	respAgent.AppliedConfig, respAgent.PendingConfig = s.redactAgentConfigsForResponse(agent.AppliedConfig, agent.PendingConfig, canViewAgentEnv(ctx, s, agent))
	respAgent.Deletion = s.agentDeletionViewForCaller(ctx, agent, time.Now(), callerSeesDeletionDetail(ctx))
	writeJSON(w, http.StatusOK, agentLifecycleResponse{Agent: &respAgent, Warnings: dispatchWarns.Warnings()})
}

// Offline stop: the container status and message an agent gets when its
// stop is queued for an offline broker.
const (
	containerStatusStopQueued = store.ContainerStatusStopQueued
	offlineStopMessage        = "Stop queued: broker offline; it will be applied when the broker reconnects."
)

// queueOfflineStop handles a stop for an agent whose broker is offline. The
// stop intent is already recorded at intentAt. It queues a durable stop
// dispatch carrying intentAt, which the broker's reconnect drain applies only
// if no newer start or stop has been recorded since (see execDispatchStop),
// marks the agent stopped with container status stop_queued, and responds
// 202 Accepted with a warning.
//
// ctx is the stop's ctx, detached from the client (detachStopFromClient), so
// a client that gives up does not cancel the queued dispatch or the
// stop_queued status write (ptone/scion#4211).
func (s *Server) queueOfflineStop(ctx context.Context, w http.ResponseWriter, agent *store.Agent, intentAt time.Time) {
	at := intentAt
	argsJSON, err := MarshalDispatchArgs(StopDispatchArgs{IntentAt: &at, SupersedesClaim: agent.StartClaimID, RunID: agent.RunID})
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}
	dispatch := &store.BrokerDispatch{
		ID:        uuid.NewString(),
		BrokerID:  agent.RuntimeBrokerID,
		AgentID:   agent.ID,
		AgentSlug: agent.Slug,
		ProjectID: agent.ProjectID,
		Op:        "stop",
		Args:      argsJSON,
	}
	setBrokerDispatchInitiator(ctx, dispatch)
	if err := s.store.InsertBrokerDispatch(ctx, dispatch); err != nil {
		writeErrorFromErr(w, err, "")
		return
	}

	s.clearExposedPortsForAgent(ctx, agent.ID)
	newPhase := string(state.PhaseStopped)
	if err := s.store.UpdateAgentStatus(ctx, agent.ID, store.AgentStatusUpdate{
		Phase:           newPhase,
		ContainerStatus: containerStatusStopQueued,
		Activity:        "",
		Message:         offlineStopMessage,
	}); err != nil {
		writeErrorFromErr(w, err, "")
		return
	}
	s.agentLifecycleLog.Info("Stop queued for offline broker",
		"agent_id", agent.ID, "broker_id", agent.RuntimeBrokerID, "dispatch_id", dispatch.ID)

	preActionPhase, preActionSuspendReason, preActionActivity := agent.Phase, agent.SuspendReason, agent.Activity
	agent.Phase = newPhase
	agent.ContainerStatus = containerStatusStopQueued
	agent.Activity = ""
	agent.Message = offlineStopMessage
	s.expireHeldMessagesForAgent(ctx, agent.ID, holdFailReasonAgentStopped)
	if isRealThirdPartyLifecycleTransition(preActionPhase, preActionSuspendReason, api.AgentActionStop) {
		s.notifyThirdPartyLifecycleAction(ctx, agent, api.AgentActionStop, lifecycleStopReasonFromContext(ctx))
	}
	s.events.PublishAgentStatus(withPriorAgentActivity(ctx, preActionActivity), agent)

	// The broker may have reconnected after the reachability check, in which
	// case its reconnect drain already ran and missed this row.
	s.wakeBrokerDrain(ctx, agent.RuntimeBrokerID)

	respAgent := *agent
	respAgent.AppliedConfig, respAgent.PendingConfig = s.redactAgentConfigsForResponse(agent.AppliedConfig, agent.PendingConfig, canViewAgentEnv(ctx, s, agent))
	writeJSON(w, http.StatusAccepted, agentLifecycleResponse{Agent: &respAgent, Warnings: []string{offlineStopMessage}})
}

// wakeBrokerDrain asks the node that holds brokerID's control channel to
// drain its pending broker_dispatch rows. It sends a best-effort command-bus
// signal (other nodes) and, when this node holds the channel, starts a local
// drain. Both are wakeups only: the row is durable, and a reconnect drains
// it as well. The drain is CAS-gated, so a duplicate wakeup is harmless.
func (s *Server) wakeBrokerDrain(ctx context.Context, brokerID string) {
	if brokerID == "" {
		return
	}
	if s.commandBus != nil {
		if err := s.commandBus.SignalBrokerCmd(ctx, brokerID); err != nil {
			s.agentLifecycleLog.Warn("Broker drain signal failed; the row drains on reconnect",
				"broker_id", brokerID, "error", err)
		}
	}
	if s.controlChannel != nil && s.controlChannel.IsConnected(brokerID) {
		// Tracked broker work: shutdown joins it before the store closes,
		// and it is skipped once shutdown has started (ptone/scion#4869).
		s.brokerWork.goTracked(func(workCtx context.Context) {
			dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), brokerDrainWakeTimeout)
			defer cancel()
			stop := context.AfterFunc(workCtx, cancel)
			defer stop()
			s.reconcileBroker(dctx, brokerID)
		})
	}
}

// brokerDrainWakeTimeout bounds the local drain wakeBrokerDrain starts. A
// drain cut short leaves its unclaimed rows queued for the next drain; the
// row in flight at the deadline stays in progress until ReapStuckDispatch
// requeues it.
const brokerDrainWakeTimeout = 5 * time.Minute

// agentLifecycleResponse is the lifecycle action response: the agent, plus
// any warnings the dispatch raised. Warnings is omitted when empty, so the
// body is unchanged for clients that only read the agent.
type agentLifecycleResponse struct {
	*store.Agent
	Warnings []string `json:"warnings,omitempty"`
}

// stopAllResult represents the outcome of stopping a single agent.
type stopAllResult struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Status string `json:"status"`
	Error  string `json:"error,omitempty"`
	// Warnings are the warnings a single stop of this agent would answer
	// with, such as work an ephemeral workspace discards. Omitted when
	// empty.
	Warnings []string `json:"warnings,omitempty"`
}

// recordRestartStopped records a restart whose stop leg succeeded but whose
// start leg failed the way an explicit stop is recorded: phase and container
// status stopped, exposed ports cleared, and a status event published, so
// clients do not keep showing the pre-restart state until the next
// heartbeat. Failures are logged; the caller still reports the start error.
//
// The stopped state is recorded only while the row still holds runID, the
// run this restart left on the row after its failed start leg
// (ptone/scion#2550); it reports
// whether it was recorded, and the caller releases the reservation only
// then.
// restartStoppedRecordable reports whether a restart whose start leg failed
// records the stopped state, given the run the failed start left on the row
// (agent.RunID). An empty run is not recorded (ptone/scion#2550, review N-a
// of GoogleCloudPlatform/scion#2506): with no run to guard on, the write
// would be unconditional, and the failed start may have swapped the row to
// "" (the broker reported no single current run) just before another caller
// minted a run, which the write would then record stopped. The status write,
// the quota release and the publish are all skipped; the agent's next
// heartbeat settles its state. This includes a row with no run ID at all
// (one not dispatched since run IDs existed), which today's code recorded
// unguarded.
func restartStoppedRecordable(runID string) bool {
	return runID != ""
}

func (s *Server) recordRestartStopped(ctx context.Context, id, runID string) bool {
	zero := 0
	var result store.AgentStatusResult
	recorded, err := s.recordStopStatus(lifecycleRestartFailed(ctx), id, runID, "restart", store.AgentStatusUpdate{
		Phase:           string(state.PhaseStopped),
		ContainerStatus: "stopped",
		ExitCode:        &zero,
		Result:          &result,
	})
	if err != nil {
		slog.Warn("Restart: failed to record stopped state after start leg failed",
			"agent_id", id, "error", err)
		return false
	}
	if !recorded {
		return false
	}
	s.clearExposedPortsForAgent(ctx, id)
	stored, err := s.store.GetAgent(ctx, id)
	if err != nil {
		slog.Warn("Restart: failed to fetch agent for status event", "agent_id", id, "error", err)
		return true
	}
	if stored.DeletedAt.IsZero() {
		s.events.PublishAgentStatus(withPriorAgentActivity(ctx, result.PriorActivity), stored)
	}
	return true
}

// StopAllAgentsResponse is the response from the stop-all endpoint.
type StopAllAgentsResponse struct {
	Stopped int `json:"stopped"`
	Failed  int `json:"failed"`
	// StopRecorded counts agents whose start was in flight: their intent
	// is now stopped, but the start was not interrupted.
	StopRecorded int             `json:"stopRecorded,omitempty"`
	Total        int             `json:"total"`
	Scope        string          `json:"scope,omitempty"` // "all" or "own"
	Results      []stopAllResult `json:"results"`
}

// stopAllStatusStopRecorded is the stop-all result status for an agent whose
// start was in flight: the stop intent is recorded and nothing is dispatched.
const stopAllStatusStopRecorded = "stop_recorded"

// stopAllStatusRunChanged is the stop-all result status for an agent whose
// row moved to a newer run while its stop was dispatched: the old run was
// stopped, and the newer run's state is left as it is (ptone/scion#2550).
const stopAllStatusRunChanged = "run_changed"

// stopAllMaxConcurrency caps how many per-agent stops handleStopAllAgents
// runs at once, matching the CLI's maxFanOutConcurrency (ptone/scion#8563).
const stopAllMaxConcurrency = 6

// stopAllDeadlineSkippedErr is the per-agent error recorded when the stop-all
// op deadline is reached before an agent's stop begins (ptone/scion#8563).
const stopAllDeadlineSkippedErr = "stop-all deadline reached before this agent's stop began"

// startInFlightPhase reports whether phase is one a start passes through
// before the agent is running.
func startInFlightPhase(phase string) bool {
	switch state.Phase(phase) {
	case state.PhaseProvisioning, state.PhaseCloning, state.PhaseStarting:
		return true
	}
	return false
}

// handleStopAllAgents stops all running agents, optionally scoped to a project.
// Global (projectID=="") requires agent.stop_all on the hub. Project-scoped
// allows any project member: holders of agent.stop_all on the project
// (project owners/admins, hub admins) stop all agents; other members, by
// active direct or group-derived role binding, stop only their own.
//
// A user access token is admitted with the agent:stop_all selector: the
// global form on a hub boundary only, the project form on a hub boundary
// or a boundary for that project.
func (s *Server) handleStopAllAgents(w http.ResponseWriter, r *http.Request, projectID string) {
	if r.Method != http.MethodPost {
		MethodNotAllowed(w, http.MethodPost)
		return
	}

	ctx := r.Context()

	userIdent := GetUserIdentityFromContext(ctx)
	if userIdent == nil {
		writeError(w, http.StatusUnauthorized, ErrCodeUnauthorized,
			"Authentication required", nil)
		return
	}

	// Determine authorization and scope
	scope := "all"
	// Running agents, plus any agent whose recorded intent is still running
	// (for example one in phase error), so stop-all leaves no agent
	// intended to run.
	filter := store.AgentFilter{
		ProjectID:         projectID,
		Phase:             string(state.PhaseRunning),
		OrRunIntent:       string(store.RunIntentRunning),
		OrActiveIdleClaim: s.experimentEnabled(experiments.IdleSuspend),
	}

	// agent.stop_all is decided against the hub for global stop-all and
	// against the project-scoped agent collection for a project, so
	// project-owner and project-admin role bindings count. This is the
	// same resource the project's stop_all scope capability is computed on.
	// The hub target carries an explicit system parent, so it resolves to
	// the hub for a token's boundary check.
	resource := hubScopedResource("agent", "hub")
	if projectID != "" {
		resource = Resource{Type: "agent", ParentType: "project", ParentID: projectID}
	}
	canStopAll := s.authzService.Decide(ctx, AuthzRequest{
		Principal:  principalContextForIdentity(userIdent),
		Credential: credentialContextForIdentity(userIdent),
		Resource:   resource,
		Action:     ActionStopAll,
		Permission: "agent.stop_all",
	}).Allowed
	if !canStopAll {
		if projectID == "" {
			writeError(w, http.StatusForbidden, ErrCodeForbidden,
				"Only admins can stop all agents", nil)
			return
		}
		// Other project members stop only their own agents. Membership is the
		// effective project role: direct or group-derived role bindings that
		// are currently active. Only the built-in roles count: a custom
		// project role ranks 0 in higherProjectRole, the same as no role, so
		// a caller holding only a custom role gets 403, not scope "own".
		// A store failure is a 500 rather than a misleading 403. That
		// includes a binding whose role definition is missing: the store
		// refuses to delete a role definition that still has bindings, so
		// that is a data integrity fault, and failing closed is correct.
		// A nil membership service is a wiring fault, also a 500, matching
		// the other membership handlers.
		if s.membershipService == nil {
			s.agentLifecycleLog.Error("stop-all: membership service unavailable",
				"project_id", projectID, "user_id", userIdent.ID())
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
				"membership service unavailable", nil)
			return
		}
		role, err := s.membershipService.projectEffectiveRoleFromStore(ctx, s.store, userIdent.ID(), projectID)
		if err != nil {
			s.agentLifecycleLog.Error("stop-all: failed to resolve project membership",
				"project_id", projectID, "user_id", userIdent.ID(), "error", err)
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
				"failed to resolve project membership", nil)
			return
		}
		if role == "" {
			writeError(w, http.StatusForbidden, ErrCodeForbidden,
				"You are not a member of this project", nil)
			return
		}
		filter.OwnerID = userIdent.ID()
		scope = "own"
	}

	result, err := s.store.ListAgents(ctx, filter, store.ListOptions{
		Limit: 1000, // reasonable upper bound
	})
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}

	agents := result.Items
	if scope == "own" && len(agents) > 0 {
		// Members stop the agents the per-agent lifecycle rule allows.
		identity := GetIdentityFromContext(ctx)
		allowed := make([]store.Agent, 0, len(agents))
		for i := range agents {
			if s.agentLifecycleAllowed(ctx, identity, &agents[i]) {
				allowed = append(allowed, agents[i])
			}
		}
		if len(allowed) == 0 {
			writeError(w, http.StatusForbidden, ErrCodeForbidden,
				"Not authorized to stop these agents", nil)
			return
		}
		agents = allowed
	}

	// Skip agents a delete is taking down: their stop would race the
	// delete's teardown on the broker, and a stop is a no-op for them
	// anyway (design ptone/scion#2483 §2.1).
	live := make([]store.Agent, 0, len(agents))
	for i := range agents {
		if !deleteStopNoop(&agents[i]) {
			live = append(live, agents[i])
		}
	}
	agents = live
	if len(agents) == 0 {
		writeJSON(w, http.StatusOK, StopAllAgentsResponse{
			Scope:   scope,
			Results: []stopAllResult{},
		})
		return
	}

	stopReason := parseLifecycleStopReason(r)
	dispatcher := s.GetDispatcher()

	// From here the stops no longer follow the client (ptone/scion#2661):
	// a client that disconnects or gives up must not cancel the stops in
	// flight, leaving some agents stopped and others still running with
	// their intent set to stopped. Each agent's stop runs on this detached
	// ctx, its broker work bounded by stopAllAgentOpTimeout, and the whole
	// stop-all by its wave-scaled write budget. The response is still written
	// on the request.
	opBudget := stopAllOpBudget(len(agents))
	writeBudget := stopAllWriteBudget(len(agents))
	stopCtx, cancelStops := detachStopFromClient(ctx, writeBudget)
	defer cancelStops()
	ctx = stopCtx

	// The agents are stopped in bounded waves of stopAllMaxConcurrency, each
	// agent's broker work bounded by stopAllAgentOpTimeout and the whole
	// stop-all by opBudget (capped at stopAllMaxBudgetWaves waves). Extend
	// this request's write deadline to cover them (ptone/scion#4212,
	// ptone/scion#8563).
	if dispatcher != nil {
		extendWriteDeadline(ctx, w, s.config.WriteTimeout, writeBudget)
	}
	// Total deadline for the stop-all's broker work, taken with the detach.
	// For a single wave (<= stopAllMaxConcurrency agents), every agent shares
	// this deadline so a slow pre-dispatch store write takes broker time, not
	// status-write slack. Agents whose stop would begin past opDeadline are
	// skipped without touching their intent or state and reported as errors.
	opDeadline := time.Now().Add(opBudget)
	waitCtx, cancelWait := context.WithDeadline(ctx, opDeadline)
	defer cancelWait()

	var (
		mu      sync.Mutex
		wg      sync.WaitGroup
		sem     = make(chan struct{}, stopAllMaxConcurrency)
		results = make([]stopAllResult, 0, len(agents))
	)
	recordSkipped := func(agent *store.Agent) {
		errMsg := stopAllDeadlineSkippedErr
		if ctx.Err() != nil {
			errMsg = ctx.Err().Error()
		}
		mu.Lock()
		results = append(results, stopAllResult{
			ID:     agent.ID,
			Name:   agent.Name,
			Status: "error",
			Error:  errMsg,
		})
		mu.Unlock()
	}

	for i := range agents {
		agent := &agents[i]
		if waitCtx.Err() != nil {
			recordSkipped(agent)
			continue
		}
		select {
		case sem <- struct{}{}:
		case <-waitCtx.Done():
			recordSkipped(agent)
			continue
		}
		wg.Add(1)
		go func(agent *store.Agent) {
			defer wg.Done()
			defer func() { <-sem }()
			defer func() {
				if r := recover(); r != nil {
					s.lifecycleLogger().Error("stop-all: recovered panic stopping agent",
						"agent_id", agent.ID, "panic_type", fmt.Sprintf("%T", r))
					mu.Lock()
					results = append(results, stopAllResult{
						ID:     agent.ID,
						Name:   agent.Name,
						Status: "error",
						Error:  "internal error stopping agent",
					})
					mu.Unlock()
				}
			}()

			// The filter above used the list snapshot; re-read so a delete
			// that claimed the row since is skipped the same way (a stop is
			// a no-op for it). A delete claiming after this read is still
			// harmless: the broker stop is idempotent, and the delete's own
			// teardown follows.
			if fresh, err := s.store.GetAgent(ctx, agent.ID); err == nil {
				if deleteStopNoop(fresh) || !fresh.DeletedAt.IsZero() {
					return
				}
				agent = fresh
			}

			// Do not touch the agent (no intent or state write) if the
			// stop-all deadline passed before this agent's stop began
			// (ptone/scion#8563).
			if waitCtx.Err() != nil {
				recordSkipped(agent)
				return
			}

			res := stopAllResult{
				ID:   agent.ID,
				Name: agent.Name,
			}

			// Flat placement pre-check, as for a single stop: before the
			// stop intent, so a refused agent is left exactly as it is.
			if _, err := s.pinnedPlacementBroker(ctx, agent); err != nil {
				res.Status = "error"
				res.Error = err.Error()
				mu.Lock()
				results = append(results, res)
				mu.Unlock()
				return
			}

			supersedes := agent.StartClaimID
			wasIdleSuspending := agent.IdleSuspendClaimActive
			intentAt, err := s.recordRunIntent(ctx, agent, store.RunIntentStopped)
			if err != nil {
				res.Status = "error"
				res.Error = err.Error()
				mu.Lock()
				results = append(results, res)
				mu.Unlock()
				return
			}
			// An agent that is not running only had its intent left at
			// running: recording the stop intent is all it needs. For an
			// agent whose start is still in flight, the start is not
			// interrupted: the agent may still come up running, with
			// intent stopped (as after a user stop whose dispatch failed).
			// It is reported as stop_recorded rather than stopped. An agent
			// mid-idle-suspend whose container already posted stopping/stopped
			// still runs DispatchAgentStop and recordStopStatus so the user's
			// stop wins over the idle suspension.
			if agent.Phase != string(state.PhaseRunning) && !wasIdleSuspending {
				res.Status = "stopped"
				if startInFlightPhase(agent.Phase) {
					res.Status = stopAllStatusStopRecorded
				}
				mu.Lock()
				results = append(results, res)
				mu.Unlock()
				return
			}

			// Dispatch stop to broker
			var dispatchErr error
			var warnings []string
			stopRunID := agent.RunID
			if dispatcher != nil && agent.RuntimeBrokerID != "" {
				agentDeadline := time.Now().Add(stopAllAgentOpTimeout)
				if opDeadline.Before(agentDeadline) {
					agentDeadline = opDeadline
				}
				opCtx, cancel := context.WithDeadline(ctx, agentDeadline)
				defer cancel()
				// Each agent collects its own warnings, reported on its
				// result as a single stop reports them on its response.
				opCtx, agentWarns := withDispatchWarnings(opCtx)
				// Claim phase=stopping and publish once before broker teardown
				// (ptone/scion#2880); roll back on a failed dispatch if still stopping.
				priorPhase, claimedStopping := s.claimStopStopping(opCtx, agent, stopRunID)
				// As for a single stop: warn about, and record, work in an
				// ephemeral workspace that the stop discards
				// (ptone/scion#3819, ptone/scion#4246). The check runs
				// within this agent's broker-work deadline.
				s.checkEphemeralWorkspaceBeforeStop(opCtx, dispatcher, agent, true)
				dispatchErr = dispatcher.DispatchAgentStop(opCtx, agent)
				if dispatchErr != nil {
					if claimedStopping {
						s.rollbackStopStopping(ctx, agent.ID, priorPhase, stopRunID)
					}
					// The agent may still be running: what the check
					// found is not the state of a stopped workspace.
					s.clearWorkspaceAtStop(ctx, agent)
				} else {
					warnings = agentWarns.Warnings()
					// Released last, after this agent's stopped status
					// write and quota release (see suspendAgent).
					defer s.releaseSupersededClaim(ctx, agent.ID, supersedes, intentAt)
				}
			}

			if dispatchErr != nil {
				res.Status = "error"
				res.Error = dispatchErr.Error()
				s.lifecycleLogger().Warn("stop-all: failed to stop agent",
					"agent_id", agent.ID, "error", dispatchErr)
			} else {
				// Update agent status in store
				zero := 0
				statusUpdate := store.AgentStatusUpdate{
					Phase:           string(state.PhaseStopped),
					ContainerStatus: "stopped",
					Activity:        "",
					ExitCode:        &zero,
				}
				var stopResult store.AgentStatusResult
				statusUpdate.Result = &stopResult
				recorded, updateErr := s.recordStopStatus(ctx, agent.ID, stopRunID, "stop-all", statusUpdate)
				if updateErr != nil {
					res.Status = "error"
					res.Error = updateErr.Error()
				} else if !recorded {
					res.Status = stopAllStatusRunChanged
				} else {
					res.Status = "stopped"
					res.Warnings = warnings
					// Release the per-broker and per-project reservations
					// before settling the lifecycle write, matching single
					// explicit stop (ptone/scion#1963, ptone/scion#6033,
					// ptone/scion#8862). Guarded conditionally so a racing
					// start keeps its slots (when supersedes != "", deferred
					// releaseSupersededClaim frees the idle slots once the
					// claim clears).
					cond := store.AgentReleaseCond{
						ExpectedRunID:    stopRunID,
						NoStartKindClaim: true,
						NotCounted:       true,
					}
					_, _ = s.releaseBrokerQuotaIf(ctx, agent, cond)
					_, _ = s.releaseProjectQuotaIf(ctx, agent, cond)
					// Clear a failed delete marker, as a single stop does,
					// and publish the row as stored.
					// Runs through runBestEffortCleanupStep inside
					// settleLifecycleWrite; the stop's result stands.
					_ = s.settleLifecycleWrite(ctx, agent, string(state.PhaseStopped))
					// settleLifecycleWrite reloaded DeletedAt: a delete that
					// soft-finished meanwhile gets no stale stopped status.
					if agent.DeletedAt.IsZero() {
						s.notifyThirdPartyLifecycleAction(ctx, agent, api.AgentActionStop, stopReason)
						s.events.PublishAgentStatus(withPriorAgentActivity(ctx, stopResult.PriorActivity), agent)
					}
				}
			}

			mu.Lock()
			results = append(results, res)
			mu.Unlock()
		}(agent)
	}

	wg.Wait()

	stopped := 0
	failed := 0
	recorded := 0
	for _, r := range results {
		switch r.Status {
		case "stopped":
			stopped++
		case stopAllStatusStopRecorded:
			recorded++
		default:
			failed++
		}
	}

	writeJSON(w, http.StatusOK, StopAllAgentsResponse{
		Stopped:      stopped,
		Failed:       failed,
		StopRecorded: recorded,
		Total:        len(results),
		Scope:        scope,
		Results:      results,
	})
}

// writeEnvStillMissingError maps *ErrEnvStillMissing and
// ErrBrokerRequestedBlockedGitHubEnv from start/restart dispatch to HTTP 422
// missing_env_vars (carrying structured envGather details) or HTTP 502
// runtime_error, matching submitAgentEnv (ptone/scion#6101, ptone/scion#6109).
func writeEnvStillMissingError(ctx context.Context, s *Server, w http.ResponseWriter, agent *store.Agent, err error) bool {
	if errors.Is(err, ErrBrokerRequestedBlockedGitHubEnv) {
		writeError(w, http.StatusBadGateway, ErrCodeRuntimeError, ErrBrokerRequestedBlockedGitHubEnv.Error(), nil)
		return true
	}
	var stillMissing *ErrEnvStillMissing
	if !errors.As(err, &stillMissing) || stillMissing == nil {
		return false
	}
	if stillMissing.Requirements != nil {
		filteredNeeds := filterInstallationEnvGatherKeys(agent, stillMissing.Requirements.Needs)
		if len(stillMissing.Requirements.Needs) > 0 && len(filteredNeeds) == 0 {
			writeError(w, http.StatusBadGateway, ErrCodeRuntimeError, ErrBrokerRequestedBlockedGitHubEnv.Error(), nil)
			return true
		}
		hubEnvGather := s.buildEnvGatherResponse(ctx, agent, stillMissing.Requirements)
		MissingEnvVars(w, hubEnvGather.Needs, hubEnvGather)
		return true
	}
	MissingEnvVars(w, nil, nil)
	return true
}
