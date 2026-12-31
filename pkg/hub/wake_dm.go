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
	"net/http"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/gcp"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// ---------------------------------------------------------------------------
// Shared wake helper for agent DM delivery (#1691)
// ---------------------------------------------------------------------------
//
// wakeAgentForDM implements the resume-before-delivery lifecycle for agent DMs.
// Both the outbound handler (deliveryAgentDM path) and the structured/inbound
// handler (agent-to-agent path) call this helper through ExecuteAgentDM so that
// every agent DM observes the same wake behavior.
//
// The helper runs AFTER all admission checks (rate limit, message length,
// authorization, attachment rejection) so that denied requests cannot
// resume an agent (AC-2).

// WakeOutcome enumerates the possible outcomes of a wake attempt.
type WakeOutcome string

const (
	// WakeNotRequested indicates wake was not requested by the caller.
	WakeNotRequested WakeOutcome = "not_requested"

	// WakeAlreadyRunning indicates the target agent was already running.
	// No resume was invoked.
	WakeAlreadyRunning WakeOutcome = "already_running"

	// WakeResumed indicates the target agent was suspended and has been
	// successfully resumed and is now ready for message delivery.
	WakeResumed WakeOutcome = "resumed"
	// WakeDeferred indicates another start of the target agent was already
	// in progress (it holds the agent's start claim): the message is kept,
	// deferred, and the sender gets no error.
	WakeDeferred WakeOutcome = "deferred"
)

// WakeResult is the typed result of a wake attempt.
type WakeResult struct {
	// Outcome is the wake result state.
	Outcome WakeOutcome
	// StillInitializing is true when waitForAgentReady timed out with
	// errStillInitializing (the agent is running/initializing, not yet ready
	// to accept input). Callers hold the message with hold_kind=ready instead
	// of dispatching into broker memory (ptone/scion#10319).
	StillInitializing bool
}

// wakeReadyTimeout bounds a wake's wait for the resumed agent's first
// activity (its readiness signal); a caller deadline that ends sooner
// shortens it.
//
// It is a variable only as a test seam. Tests that change it must not use
// t.Parallel and must restore the original value (t.Cleanup).
var wakeReadyTimeout = 30 * time.Second

// wakeDeleteWonError is the 409 delete_in_progress answer to a DM wake that
// lost to a delete after its resume landed: the same code, message and
// details.agentId as a start or restart that lost after landing
// (writeDeleteWon with deletedWhileStartingMessage).
func wakeDeleteWonError(agentID string) *AgentDMError {
	return &AgentDMError{
		Code:       ErrCodeDeleteInProgress,
		Message:    deletedWhileStartingMessage,
		HTTPStatus: http.StatusConflict,
		Details:    map[string]interface{}{"agentId": agentID},
	}
}

// wakeAgentForDM resumes a suspended target agent before DM delivery.
// It validates the agent's lifecycle phase and runtime, dispatches a resume
// command, and waits for the agent to become ready.
//
// Returns (*WakeResult, nil) on success or (nil, *AgentDMError) on failure.
// On failure, no message should be dispatched (AC-4).
func (s *Server) wakeAgentForDM(ctx context.Context, agent *store.Agent) (*WakeResult, *AgentDMError) {
	return s.wakeAgentForDMAuthorized(ctx, agent, nil)
}

// explicitWakeAuthorize returns a post-settle authorization callback for
// wakeAgentForDMAuthorized on explicit --wake paths. After waiting for an
// in-flight hub auto-suspend to settle and refreshing the target row, it
// re-checks deletion, holds, and lifecycle permission on the freshly settled
// row so a sender who could not wake the settled target cannot bypass those
// checks across the settle window.
func (s *Server) explicitWakeAuthorize(ctx context.Context, identity Identity) func(*store.Agent) *AgentDMError {
	return func(settled *store.Agent) *AgentDMError {
		if settled == nil {
			return nil
		}
		if !settled.DeletedAt.IsZero() {
			return agentDeletedRefusal(settled.ID).dmError()
		}
		if deletionActive(settled) {
			return deleteInProgressRefusal(settled.ID).dmError()
		}
		if dmErr := s.heldTargetRefusal(ctx, settled); dmErr != nil {
			return dmErr
		}
		if denial := s.wakeResumeDenial(ctx, identity, settled); denial != nil {
			return denial
		}
		return nil
	}
}

// wakeAgentForDMAuthorized is wakeAgentForDM with an optional post-settle
// authorize callback invoked on the freshly re-read row whenever
// waitForHubAutoSuspendToSettle runs. Explicit --wake callers pass
// s.explicitWakeAuthorize so lifecycle permission, holds, and deletions are
// enforced after any settle wait.
func (s *Server) wakeAgentForDMAuthorized(ctx context.Context, agent *store.Agent, authorize func(*store.Agent) *AgentDMError) (*WakeResult, *AgentDMError) {
	if isShellAgent(agent) {
		return nil, shellAgentNotMessageableError(agent)
	}
	if s.isHubAutoSuspending(agent) || (agent != nil && agent.IdleSuspendClaimUntil != nil && !deletionActive(agent) && !reincarnationInFlight(agent)) {
		if err := s.waitForHubAutoSuspendToSettle(ctx, agent); err != nil {
			return nil, startInProgressDMError(agent, err)
		}
		if authorize != nil {
			if dmErr := authorize(agent); dmErr != nil {
				return nil, dmErr
			}
		}
	}
	// The effective resting phase (ptone/scion#4669): an error row that
	// remembers the suspended phase a failed asynchronous resume began from
	// wakes as a suspended agent; a local only, agent.Phase is unchanged.
	rest := store.EffectiveRestingPhase(agent)
	phase := state.Phase(rest)

	// A create launch in flight or left incomplete skips the wake in any
	// phase. The answer comes from the start gate, so a delete in progress
	// still wins over the launch refusal.
	if launchStartRefusal(agent, time.Now()).refuses() {
		if ref := s.startGate(ctx, agent, startEntryWake); ref.refuses() {
			s.messageLog.Info("wake: skipped by the start gate",
				"agent_id", agent.ID, "code", ref.Code)
			return nil, ref.dmError()
		}
	}

	switch phase {
	case state.PhaseSuspended:
		// Start gate (design ptone/scion#2483 §2.1): a delete in progress,
		// an incomplete create or an in-flight launch skips the wake before
		// any quota reservation or start dispatch, so the message is not
		// delivered either (AC-4). The sender's DM authz already ran.
		if ref := s.startGate(ctx, agent, startEntryWake); ref.refuses() {
			s.messageLog.Info("wake: skipped by the start gate",
				"agent_id", agent.ID, "code", ref.Code)
			return nil, ref.dmError()
		}

		// Managed runtimes do not support the suspend/resume lifecycle.
		// Return an explicit error rather than silently pretending to resume.
		if isManagedAgentRuntime(agent.Runtime) {
			return nil, &AgentDMError{
				Code:       ErrCodeUnsupportedCapability,
				Message:    "wake is not supported for managed agent runtimes; the target agent's runtime does not support suspend/resume",
				HTTPStatus: http.StatusUnprocessableEntity,
				Details: map[string]interface{}{
					"agent_id": agent.ID,
					"runtime":  agent.Runtime,
				},
			}
		}

		dispatcher := waitForDispatcher(ctx, s)
		if dispatcher == nil {
			return nil, &AgentDMError{
				Code:       ErrCodeUnavailable,
				Message:    "dispatch not available — server may still be starting up",
				HTTPStatus: http.StatusServiceUnavailable,
			}
		}
		if agent.RuntimeBrokerID == "" {
			return nil, &AgentDMError{
				Code:       ErrCodeUnavailable,
				Message:    "agent has no runtime broker assigned",
				HTTPStatus: http.StatusServiceUnavailable,
			}
		}

		// Flat placement pre-check, before the start claim, the
		// reservation and the run intent: a stale pin is refused with its
		// own status and details.
		if err := s.checkPinnedPlacement(agent); err != nil {
			return nil, runtimeTargetDMError(err)
		}
		// Admin-managed broker policy pre-check (ptone/scion#7829 §4.3.D):
		// refused wake leaves the agent suspended with a non-retryable 403.
		if err := s.checkBrokerPolicyForStart(ctx, agent); err != nil {
			if dmErr := brokerPolicyDMError(ctx, err); dmErr != nil {
				return nil, dmErr
			}
			return nil, &AgentDMError{
				Code:       ErrCodeInternalError,
				Message:    "Failed to wake agent: " + err.Error(),
				HTTPStatus: http.StatusInternalServerError,
			}
		}
		// GCP service account admissibility pre-check (ptone/scion#3177):
		// refuse waking an agent whose assigned service account would be
		// refused at token mint, log the refusal, and record the error phase
		// and reason on the agent row so non-interactive callers (auto-wake,
		// scheduled messages) leave a clear reason.
		if err := s.checkAgentGCPIdentityStartAdmissible(ctx, agent, "resume"); err != nil {
			var refusal *gcp.GCPIdentityStartRefusalError
			if !errors.As(err, &refusal) {
				s.messageLog.Error("wake: GCP identity admissibility check failed",
					"agent_id", agent.ID, "error", err)
				return nil, &AgentDMError{
					Code:       ErrCodeInternalError,
					Message:    "Failed to wake agent: " + err.Error(),
					HTTPStatus: http.StatusInternalServerError,
				}
			}
			s.messageLog.Warn("wake: refused, GCP identity assignment is not admissible",
				"agent_id", agent.ID, "sa_id", refusal.ServiceAccountID, "reason", refusal.Reason)
			var statusResult store.AgentStatusResult
			if uerr := s.store.UpdateAgentStatus(ctx, agent.ID, store.AgentStatusUpdate{
				Phase:   string(state.PhaseError),
				Message: refusal.Message,
				Result:  &statusResult,
			}); uerr != nil {
				s.messageLog.Warn("wake: failed to record GCP identity refusal on agent",
					"agent_id", agent.ID, "error", uerr)
			} else {
				agent.Phase = string(state.PhaseError)
				agent.Message = refusal.Message
				s.publishAgentStatusFresh(ctx, agent, statusResult.PriorActivity)
			}
			return nil, &AgentDMError{
				Code:       refusal.Code,
				Message:    refusal.Message,
				HTTPStatus: refusal.HTTPStatus,
			}
		}

		// Resume the suspended agent (continue=true restores its prior
		// session) under a start claim of kind wake, which records run
		// intent running. startAgentCore re-reserves the broker capacity
		// released at suspend and marks the agent starting for the dispatch
		// (beginStartDispatch; rolled back if the start fails), and the
		// claim is held until the readiness wait ends. A readiness timeout
		// releases the claim like a success: the start itself was accepted.
		var statusErr *AgentDMError
		var readyErr error
		// readyActivity is the activity the readiness wait last saw. It is
		// copied to the caller's agent, so a following dispatch decides
		// interrupt vs buffered delivery (effectiveInterrupt) on the woken
		// run's activity, not on the stale pre-suspend one.
		var readyActivity state.Activity
		// From here the resume no longer follows the sender's request
		// (ptone/scion#3471, as ptone/scion#1961 did for the other
		// synchronous launches): a sender that disconnects or gives up must
		// not cancel the broker launch, the readiness wait, the status
		// writes or the rollback of a failed start. The admission checks
		// and the start gate above stay on the request. What the sender
		// sees is unchanged: a sender still connected gets the same answer,
		// and a gone sender gets none.
		//
		// The resume dispatch is bounded by syncDispatchTimeout
		// (SyncDispatchBound) and, when the caller has a deadline, by that
		// deadline too (KeepCallerDeadline; the earlier wins). The caller's
		// deadline also shortens the readiness wait below. This path is
		// shared by the user and agent direct messages (whose callers pass a
		// detached context bounded by dmWakeWriteBudget, or a tighter caller
		// deadline, ptone/scion#9757) and the live and scheduled chat wakes
		// (whose callers carry their resume budget deadline).
		//
		// A wake request that already ended (cancelled, or its time budget
		// ran out) during the admission checks or the start gate gets no
		// resume. Direct-message callers also pre-check ctx.Err() before
		// detaching from client cancellation, and scheduled-chat wakes
		// persist on the caller's context after the wake; the live chat wake
		// persists on a detached context (DetachWake) but answers the sender
		// with an error once its wake budget is spent. Either way the resume
		// would serve nobody. Nothing is claimed, dispatched or written.
		if err := ctx.Err(); err != nil {
			s.messageLog.Info("wake: skipped, the wake request ended or its time budget ran out before the resume",
				"agent_id", agent.ID, "error", err)
			return nil, requestEndedRefusal().dmError()
		}
		launchCtx, cancelLaunch := detachLaunchKeepDeadline(ctx)
		defer cancelLaunch()
		callerDeadline, hasCallerDeadline := launchCtx.Deadline()
		var stillInitializing bool
		err := s.startAgentCore(launchCtx, agent, StartOpts{Kind: store.StartClaimWake, Resume: true, KeepCallerDeadline: true, SyncDispatchBound: true, AfterStart: func(ctx context.Context, st startedState) error {
			// deleteWon reports whether a delete won after the resume
			// landed (the dispatch has already removed the landed run,
			// compensateLandedRun) and, if so, sets the 409 answer, as
			// start and restart answer (ptone/scion#3528). The message is
			// not delivered. A refused start write returns nil (the store
			// only neutralises it), so the wake checks for the delete
			// itself at each stage.
			deleteWon := func(stage string) bool {
				if !s.deleteWonAfterLanding(ctx, agent.ID) {
					return false
				}
				s.messageLog.Info("wake: agent was deleted while it was waking; message not delivered",
					"agent_id", agent.ID, "stage", stage)
				statusErr = wakeDeleteWonError(agent.ID)
				return true
			}
			// Re-assert 'starting' (beginStartDispatch already wrote it) and
			// clear the previous generation's leftovers while the lifecycle
			// op is still held: a heartbeat guarded during the dispatch may
			// have stored the old container's exit message, exit fields and
			// container status. Clearing them now, before the readiness
			// wait, leaves alone anything the new container posts later
			// (its first status, which is the readiness signal).
			// StartWrite: a start's own write keeps the phase of a row a
			// delete holds, a finalizing row with an expired lease included
			// (ptone/scion#3528). The store neutralises such a write and
			// returns nil, so the delete-won check below is what notices.
			statusUpdate := store.AgentStatusUpdate{
				Phase:                 string(state.PhaseStarting),
				ClearTerminalRemnants: true,
				ContainerStatus:       agent.ContainerStatus,
				StartWrite:            true,
			}
			if err := s.store.UpdateAgentStatus(ctx, agent.ID, statusUpdate); err != nil {
				s.messageLog.Error("wake: failed to update agent phase to starting",
					"agent_id", agent.ID, "error", err)
				statusErr = &AgentDMError{
					Code:       ErrCodeInternalError,
					Message:    "failed to update agent status after resume",
					HTTPStatus: http.StatusInternalServerError,
				}
				return nil
			}
			// A delete that won during the resume: answer at once rather
			// than wait for readiness.
			if deleteWon("resume") {
				return nil
			}
			preWakeActivity := agent.Activity
			agent.Phase = string(state.PhaseStarting)
			agent.Activity = ""
			// The dispatch leg is over. End the lifecycle op so the
			// readiness wait sees a heartbeat-reported exit. Residual (as
			// before ptone/scion#2014): a heartbeat gathered before the
			// resume that reports the suspended container stopped, landing
			// after this point, moves the row to stopped and releases the
			// slot while the new container is up; the running write below
			// does not re-reserve, so the count stays low until the hourly
			// backfill.
			st.EndOp()
			// Publish from a re-read: a delete that claimed the row meanwhile
			// must not be painted over (design ptone/scion#2483 note F).
			s.publishAgentStatusFresh(ctx, agent, preWakeActivity)
			// Wait for the agent to report its first activity (readiness signal).
			wait := wakeReadyTimeout
			if hasCallerDeadline {
				if left := time.Until(callerDeadline); left < wait {
					wait = left
				}
			}
			readyActivity, readyErr = s.waitForAgentReady(ctx, agent.ID, wait)
			if errors.Is(readyErr, errStillInitializing) {
				stillInitializing = true
				readyErr = nil
			} else if readyErr != nil {
				// A delete that wins during the wait usually ends it with
				// an unexpected phase (its claim writes stopping) or a
				// gone row. That is the delete's answer, not a runtime
				// error, and the row is the delete's: no readiness-failure
				// message is written to it.
				if deleteWon("readiness") {
					readyErr = nil
				}
				return nil
			}
			// Agent is ready — transition to 'running', still under the
			// claim, so a stop or start recorded meanwhile is never painted
			// over. A plain phase write: the message, stalled marker and
			// exit fields on the row now belong to the new generation.
			if err := s.store.UpdateAgentStatus(ctx, agent.ID, store.AgentStatusUpdate{Phase: string(state.PhaseRunning), StartWrite: true}); err != nil {
				s.messageLog.Error("wake: failed to update agent phase to running",
					"agent_id", agent.ID, "error", err)
				statusErr = &AgentDMError{
					Code:       ErrCodeInternalError,
					Message:    "failed to update agent status after readiness",
					HTTPStatus: http.StatusInternalServerError,
				}
				return nil
			}
			// A delete that won after the agent turned ready, or whose row
			// a heartbeat kept looking ready: the running write above kept
			// the delete's phase. Answer 409 rather than WakeResumed.
			if deleteWon("running") {
				return nil
			}
			agent.Phase = string(state.PhaseRunning)
			agent.Activity = string(readyActivity)
			agent.SuspendReason = ""
			return nil
		}})
		if err != nil {
			if dmErr := tokenBudgetAdmissionDMError(err); dmErr != nil {
				return nil, dmErr
			}
			if dmErr := brokerPolicyDMError(launchCtx, err); dmErr != nil {
				return nil, dmErr
			}
			var quotaErr *startQuotaError
			if errors.As(err, &quotaErr) {
				var conflict *ReservationScopeConflictError
				if errors.As(err, &conflict) {
					return nil, &AgentDMError{
						Code: ErrCodeBrokerReservationScopeConflict,
						Message: fmt.Sprintf("agent %s already holds capacity on Runtime Broker %s; it cannot be admitted on %s",
							conflict.ResourceID, conflict.HeldScopeID, conflict.RequestedScopeID),
						HTTPStatus: http.StatusConflict,
					}
				}
				if errors.Is(err, store.ErrQuotaExceeded) {
					message, details := quotaRefusal(store.LimitMaxAgentsPerBroker, err)
					if details == nil {
						details = map[string]interface{}{}
					}
					details["limitName"] = store.LimitMaxAgentsPerBroker
					return nil, &AgentDMError{
						Code:       ErrCodeQuotaExceeded,
						Message:    message,
						HTTPStatus: http.StatusTooManyRequests,
						Details:    details,
					}
				}
				return nil, &AgentDMError{
					Code:       ErrCodeRuntimeError,
					Message:    "quota check failed: " + err.Error(),
					HTTPStatus: http.StatusInternalServerError,
				}
			}
			var held *store.ClaimHeldError
			if errors.As(err, &held) {
				// Another start holds the agent's claim: it is already
				// starting. The message is kept (deferred) and the sender
				// gets no error.
				s.messageLog.Info("wake: another start or a stop holds the agent; message deferred",
					"agent_id", agent.ID, "holder", string(held.Kind))
				agent.StartClaimKind = held.Kind // for the delivery note
				return &WakeResult{Outcome: WakeDeferred}, nil
			}
			if errors.Is(err, errStartingWrite) && deleteClaimedDuringDispatch(err, agent.ID) == nil {
				if errors.Is(err, store.ErrPhaseMismatch) {
					// The agent left suspended after it was read: nothing
					// was dispatched.
					return nil, &AgentDMError{
						Code:       ErrCodeConflict,
						Message:    "Failed to wake agent: its phase changed; retry",
						HTTPStatus: http.StatusConflict,
					}
				}
				return nil, &AgentDMError{
					Code:       ErrCodeRuntimeError,
					Message:    "Failed to wake agent: " + err.Error(),
					HTTPStatus: http.StatusInternalServerError,
				}
			}
			// A delete claimed the row after the start gate passed: the
			// start was refused (ptone/scion#2550).
			if ref := deleteClaimedDuringDispatch(err, agent.ID); ref != nil {
				return nil, ref.dmError()
			}
			if refusal := s.launchRefusalFromError(launchCtx, agent.ID, err); refusal != nil {
				s.messageLog.Info("wake: skipped, agent create is launching or incomplete",
					"agent_id", agent.ID, "code", refusal.Code)
				return nil, refusal.dmError()
			}
			if dmErr := runtimeTargetDMErrorIfAny(err); dmErr != nil {
				// A flat Runtime Broker refusal is a definite start
				// failure: record it on the agent.
				s.settleRuntimeTargetRefusal(ctx, agent, err)
				return nil, dmErr
			}
			var secretErr *secretResolutionError
			if errors.As(err, &secretErr) {
				// The agent's secrets could not be resolved, or its stored
				// env settings could not be read; nothing was sent to the
				// broker. Only the fixed message is returned.
				return nil, &AgentDMError{
					Code:       ErrCodeUnavailable,
					Message:    secretErr.Error(),
					HTTPStatus: http.StatusServiceUnavailable,
				}
			}
			if isUnsupportedWorkspaceModeError(err) {
				// Fail closed like the other dispatch sites (design #2703 D3, ptone/scion#7865).
				return nil, &AgentDMError{
					Code:       ErrCodeUnsupportedCapability,
					Message:    "Failed to wake agent: " + err.Error(),
					HTTPStatus: http.StatusPreconditionFailed,
				}
			}
			var se *brokerStatusError
			if errors.As(err, &se) && se.StatusCode == http.StatusPreconditionFailed && se.brokerErrorCode() == api.BrokerErrCodeUnsupportedCapability {
				return nil, &AgentDMError{
					Code:       ErrCodeUnsupportedCapability,
					Message:    "Failed to wake agent: " + se.brokerErrorMessage(),
					HTTPStatus: http.StatusPreconditionFailed,
				}
			}
			if status, code, msg, ok := brokerProjectStorageRefusal(err); ok {
				// The broker does not see the project storage share: its
				// status and code, and only a known path-free message.
				return nil, &AgentDMError{Code: code, Message: msg, HTTPStatus: status}
			}
			if status, code, msg, ok := brokerSharedDirStorageRefusal(err); ok {
				return nil, &AgentDMError{Code: code, Message: msg, HTTPStatus: status}
			}
			return nil, &AgentDMError{
				Code:       ErrCodeRuntimeError,
				Message:    "Failed to wake agent: " + err.Error(),
				HTTPStatus: http.StatusBadGateway,
			}
		}
		if statusErr != nil {
			return nil, statusErr
		}

		if err := readyErr; err != nil {
			// A readiness timeout does not mean the container has exited —
			// the harness may just be slow, or hung, while still occupying
			// the broker slot. Leave Phase unset (a no-op field on
			// UpdateAgentStatus) rather than transitioning to
			// state.PhaseError: error is an uncounted phase for
			// max_agents_per_broker (isBrokerQuotaCountedPhase), so writing
			// it here would let both this write's own bookkeeping and the
			// periodic ReconcileStaleBrokerQuotaReservations sweep release
			// the reservation while the container may still be running
			// (ptone/scion#1984). Staying in "starting" keeps the slot
			// counted; the real release happens once the runtime broker
			// reports a confirmed exit over heartbeat, which drives
			// reconcileBrokerQuotaAfterPhaseWrite the normal way. The Message
			// field is still recorded for visibility.
			//
			// Use a context without the caller's deadline so this cleanup
			// write succeeds even after the wake budget ran out.
			cleanupCtx, cleanupCancel := context.WithTimeout(context.WithoutCancel(launchCtx), 5*time.Second)
			_ = s.store.UpdateAgentStatus(cleanupCtx, agent.ID, store.AgentStatusUpdate{
				Message: "Failed to become ready after wake",
			})
			cleanupCancel()
			return nil, &AgentDMError{
				Code:       ErrCodeRuntimeError,
				Message:    "Agent resumed but did not become ready; message was not delivered: " + err.Error(),
				HTTPStatus: http.StatusBadGateway,
			}
		}

		// Agent is ready — transition to 'running'.
		// The running write ran under the claim (above); publish from a
		// re-read: a delete that claimed the row meanwhile
		// must not be painted over (design ptone/scion#2483 note F). On the
		// launch context: a sender that left must not suppress it.
		s.publishAgentStatusFresh(launchCtx, agent, "")
		s.onAgentResumedForMessage(launchCtx, agent, wakeResumeCauseFromContext(ctx))

		return &WakeResult{Outcome: WakeResumed, StillInitializing: stillInitializing}, nil

	case state.PhaseRunning:
		// Already running — no-op. Do not restart.
		return &WakeResult{Outcome: WakeAlreadyRunning}, nil

	case state.PhaseStopped:
		return nil, &AgentDMError{
			Code:       ErrCodeValidationError,
			Message:    "Agent is stopped, not suspended — use 'scion resume' to restart it with its previous state",
			HTTPStatus: http.StatusBadRequest,
		}

	case state.PhaseError:
		return nil, &AgentDMError{
			Code:       ErrCodeValidationError,
			Message:    "Agent is in error state — use 'scion resume' to restart",
			HTTPStatus: http.StatusBadRequest,
		}

	case state.PhaseHalted:
		return nil, &AgentDMError{
			Code:       ErrCodeValidationError,
			Message:    "Agent was halted by the platform — use 'scion resume' to restart it",
			HTTPStatus: http.StatusBadRequest,
		}

	default:
		return nil, &AgentDMError{
			Code:       ErrCodeValidationError,
			Message:    fmt.Sprintf("Agent is not yet running (phase: %s) — wait for it to reach running state", rest),
			HTTPStatus: http.StatusBadRequest,
		}
	}
}

// validateGroupMemberDeliverable is validateAgentDeliverable for a group[]
// member. Group messages never wake agents, so a suspended member gets a
// reason that points the sender at a direct, waking message instead of the
// generic "use --wake" hint (which group sends do not accept).
func validateGroupMemberDeliverable(agent *store.Agent) *AgentDMError {
	err := validateAgentDeliverable(agent)
	if err != nil && state.Phase(store.EffectiveRestingPhase(agent)) == state.PhaseSuspended {
		err.Message = fmt.Sprintf("agent %q is suspended; group messages do not wake agents — message it directly with --wake", agent.Slug)
	}
	return err
}

// groupMemberDeliverableError is validateGroupMemberDeliverable aware of
// server-side auto-wake: when shouldAutoWake(agent) holds (lifecycle.idle_suspend
// enabled and suspend_reason is idle or stalled), a direct message wakes the
// agent automatically without --wake, so the hint omits "--wake".
func (s *Server) groupMemberDeliverableError(agent *store.Agent) *AgentDMError {
	err := s.validateAgentDeliverable(agent)
	claimSuspending := s.isHubAutoSuspending(agent)
	if err != nil && (state.Phase(store.EffectiveRestingPhase(agent)) == state.PhaseSuspended || claimSuspending) {
		err.Message = fmt.Sprintf("agent %q is suspended; group messages do not wake agents — message it directly with --wake", agent.Slug)
	}
	if err != nil && (s.shouldAutoWake(agent) || (claimSuspending && s != nil && s.experimentEnabled(experiments.IdleSuspend))) {
		err.Message = fmt.Sprintf("agent %q is suspended; group messages do not wake agents — message it directly to wake and deliver", agent.Slug)
	}
	return err
}

// validateAgentDeliverable checks target deliverability, always honouring an
// active idle-suspend claim or in-flight hub auto-suspend on this replica
// regardless of current settings.
func (s *Server) validateAgentDeliverable(agent *store.Agent) *AgentDMError {
	if isShellAgent(agent) {
		return shellAgentNotMessageableError(agent)
	}
	if agent != nil && s != nil && s.autoSuspending.isActive(agent.ID) {
		return &AgentDMError{
			Code:       ErrCodeAgentNotRunning,
			Message:    fmt.Sprintf("agent %q is suspending; use --wake to resume and deliver", agentTargetLabel(agent)),
			HTTPStatus: http.StatusConflict,
		}
	}
	return validateAgentDeliverable(agent)
}

func agentTargetLabel(agent *store.Agent) string {
	if agent == nil {
		return ""
	}
	if agent.Slug != "" {
		return agent.Slug
	}
	if agent.Name != "" {
		return agent.Name
	}
	return agent.ID
}

// validateAgentDeliverable checks that the target agent can accept message
// delivery when wake was NOT requested. Shell execution containers are always
// refused with ErrCodeAgentNotMessageable (ptone/scion#8812 §3.4 S5).
// Returns nil when the agent is running and messageable, or a typed error.
func validateAgentDeliverable(agent *store.Agent) *AgentDMError {
	if isShellAgent(agent) {
		return shellAgentNotMessageableError(agent)
	}
	return validateAgentRunning(agent)
}

// validateAgentRunning checks only whether the target agent is in a running
// phase (not suspended, stopped, etc.), without applying messageability rules.
// Used by validateAgentDeliverable and by exec-action preflight (which is
// allowed to target shell execution containers when authored by a human).
func validateAgentRunning(agent *store.Agent) *AgentDMError {
	if agent == nil {
		return &AgentDMError{
			Code:       ErrCodeAgentNotRunning,
			Message:    "agent is not running",
			HTTPStatus: http.StatusConflict,
		}
	}
	label := agentTargetLabel(agent)
	if agent.IdleSuspendClaimActive {
		return &AgentDMError{
			Code:       ErrCodeAgentNotRunning,
			Message:    fmt.Sprintf("agent %q is suspended; use --wake to resume and deliver", label),
			HTTPStatus: http.StatusConflict,
		}
	}
	rest := store.EffectiveRestingPhase(agent)
	phase := state.Phase(rest)
	switch phase {
	case state.PhaseRunning:
		return nil
	case state.PhaseSuspended:
		return &AgentDMError{
			Code:       ErrCodeAgentNotRunning,
			Message:    fmt.Sprintf("agent %q is suspended; use --wake to resume and deliver", label),
			HTTPStatus: http.StatusConflict,
		}
	case state.PhaseStopped:
		return &AgentDMError{
			Code:       ErrCodeAgentNotRunning,
			Message:    fmt.Sprintf("agent %q is stopped; use 'scion resume' to restart it with its previous state", label),
			HTTPStatus: http.StatusConflict,
		}
	case state.PhaseError:
		return &AgentDMError{
			Code:       ErrCodeAgentNotRunning,
			Message:    fmt.Sprintf("agent %q is in error state; use 'scion resume' to restart", label),
			HTTPStatus: http.StatusConflict,
		}
	case state.PhaseHalted:
		return &AgentDMError{
			Code:       ErrCodeAgentNotRunning,
			Message:    fmt.Sprintf("agent %q is halted; use 'scion resume' to restart it", label),
			HTTPStatus: http.StatusConflict,
		}
	default:
		return &AgentDMError{
			Code:       ErrCodeAgentNotRunning,
			Message:    fmt.Sprintf("agent %q is not yet running (phase: %s); wait for it to reach running state", label, rest),
			HTTPStatus: http.StatusConflict,
		}
	}
}

// deferredReason is the note a deferred delivery reports: a migrating
// recipient, or another start of the recipient already in progress.
func (s *Server) deferredReason(agent *store.Agent) string {
	if reincarnationInFlight(agent) {
		return "agent is reincarnating"
	}
	if s.isHubAutoSuspending(agent) {
		return "agent is suspending"
	}
	if agent != nil && agent.StartClaimKind == store.StartClaimStop {
		return "a stop is in progress for the agent"
	}
	return "agent is already starting"
}
