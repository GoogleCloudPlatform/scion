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
	"slices"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authz"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// Backend-driven agent delete: predicates, the shared start gate, and the
// failed-marker clear (design ptone/scion#2483 §2.1, §2.4).

// brokerDispatchOpDelete is the broker_dispatch op for a cross-node delete.
const brokerDispatchOpDelete = "delete"

// deletionActive reports whether a delete holds a live lease on a
// (state ∈ {deleting, finalizing} && lease_at > now). An expired row is not
// active: it reads as failed in the guards, the view and the claim.
func deletionActive(a *store.Agent) bool {
	return a.DeletionActive(time.Now())
}

// deleteOwnsStatus reports whether a delete owns the agent's status fields
// (Phase/Activity/Message/ExitCode/ExitReason): either a delete holds a live
// lease (deleting/finalizing) or the row is held awaiting trajectory capture
// harvest (P6.2 H3/L1).
func deleteOwnsStatus(a *store.Agent) bool {
	if a == nil {
		return false
	}
	return deletionActive(a) || a.IsUnderCaptureHold()
}

// deleteStopNoop reports whether a stop request is a 200 no-op because the
// agent is already going down: a delete is active, held awaiting trajectory
// capture harvest, or finalizing (teardown has run, even if the lease expired).
func deleteStopNoop(a *store.Agent) bool {
	if a == nil {
		return false
	}
	return deletionActive(a) || a.DeletionState == store.DeletionStateFinalizing || a.IsUnderCaptureHold()
}

// deletedOrDeleteHeld reports whether an agent row that still exists is
// soft-deleted or held by a delete (deleteStopNoop). With a row that is
// gone, it is the "the agent is not live" rule shared by the created
// publish (publishAgentCreatedIfLive), the message-broker subscription on
// created (createdAgentLive) and the compensating delete of a landed run
// (compensateLandedRun). A failed delete, or a deleting row whose lease
// expired, does not count: that delete gave up.
func deletedOrDeleteHeld(a *store.Agent) bool {
	if a == nil {
		return false
	}
	return !a.DeletedAt.IsZero() || deleteStopNoop(a)
}

// deleteBlocksStart is the start-block predicate (design §2.1):
//
//	deletionActive(a)
//	|| a.DeletionState == "finalizing"            -- expired too: only retry/force
//	|| HasOutstandingBrokerDispatch(a.ID, delete) -- pending|in_progress intent
//
// The third term reads broker_dispatch rather than the deletion code, so it
// holds whatever the claim or retry history is, and also covers an engine
// that died before recording anything. It is evaluated only on the start
// entries and the engine's classification, never on list views.
func (s *Server) deleteBlocksStart(ctx context.Context, a *store.Agent) (bool, error) {
	if a == nil {
		return false, nil
	}
	// store.DeletionHoldsRow is deletionActive(a) || finalizing (even
	// expired); SetAgentRunID refuses under the same predicate.
	if a.DeletionHoldsRow(time.Now()) {
		return true, nil
	}
	return s.store.HasOutstandingBrokerDispatch(ctx, a.ID, brokerDispatchOpDelete)
}

// startEntry identifies which entry point is asking the start gate. Step 1
// (delete) answers every entry the same way; later steps (T1 async create,
// ptone/scion#2153) answer per entry.
type startEntry string

const (
	startEntryStart          startEntry = "start"
	startEntryRestart        startEntry = "restart"
	startEntryReincarnate    startEntry = "reincarnate"
	startEntryRestore        startEntry = "restore"
	startEntryCreateExisting startEntry = "create_existing" // POST /agents on an existing agent (resume/recreate)
	startEntryWake           startEntry = "wake"            // DM wake (any phase where a launch refusal applies, else suspended)
)

// startRefusal is the start gate's answer when it has something to say.
//
//   - HTTPStatus != 0: refuse. The entry writes HTTPStatus/Code/Message
//     (and Details) and does nothing else — no quota, no dispatch.
//   - HTTPStatus == 0 with Warnings: allow, and the entry attaches Warnings
//     to its success response (T1's per-entry "200 with Warnings" answer).
//
// A nil *startRefusal means "allowed, nothing to add".
type startRefusal struct {
	HTTPStatus int
	Code       string
	Message    string
	Details    map[string]interface{}
	Warnings   []string
	// InFlight marks the step 3 refusal (409 agent_launching): the agent's
	// create launch is in flight. Entries that answer 200 with the current
	// agent instead check it before writing the refusal.
	InFlight bool
	// launch marks a step 2 or 3 refusal. DM wake reports those in its
	// runtime-error shape.
	launch bool
	// StandingRefused marks the step 1c standing refusal (409 from
	// agentSuspendedRefusal): the agent or an ancestor is held, or its root
	// user is not in good standing.
	StandingRefused bool
}

// refuses reports whether r refuses the start.
func (r *startRefusal) refuses() bool {
	return r != nil && r.HTTPStatus != 0
}

// write writes a refusing r as the HTTP error response.
func (r *startRefusal) write(w http.ResponseWriter) {
	writeError(w, r.HTTPStatus, r.Code, r.Message, r.Details)
}

// dmError converts a refusing r for the DM wake path. Launch refusals
// (steps 2-3) keep wake's runtime-error shape; the delete refusal keeps its
// code.
func (r *startRefusal) dmError() *AgentDMError {
	if r.launch {
		return &AgentDMError{
			Code:       ErrCodeRuntimeError,
			Message:    r.Message,
			HTTPStatus: http.StatusBadGateway,
		}
	}
	return &AgentDMError{
		Code:            r.Code,
		Message:         r.Message,
		HTTPStatus:      r.HTTPStatus,
		Details:         r.Details,
		StandingRefused: r.StandingRefused,
	}
}

// startGate is the shared start gate (design §2.1 "Start gate helper"),
// called after authz by every entry that can start an agent: start, restart
// (before the managed-runtime branch), reincarnate, restore,
// create-with-existing-agent and DM wake. The order is fixed and the first
// match wins:
//
//  1. deleteBlocksStart → 409 delete_in_progress (this design);
//     1b. soft-deleted, on start, restart and wake → 409 "agent is
//     deleted; restore it first";
//     1c. not in good standing (agentStanding: held, held or deleted
//     chain agent, root user inactive or not admitted to the project),
//     on every entry but restore → 409 "This agent is suspended. A
//     hub admin can lift the hold."; a lookup fault → 500;
//  2. IsIncompleteCreate → 409 agent_create_incomplete (T1 P1b-3);
//  3. IsInFlight, before the launch deadline → 409 agent_launching with
//     InFlight set (T1 P1b-3). Start, restart and create-existing answer
//     it with 200 and the current agent (plus Warnings); reincarnate writes
//     the 409; DM wake skips the wake.
//
// Delete comes first because the delete claim writes stopping, which also
// makes IsIncompleteCreate true, and "deleting" is the accurate message.
// Restore runs the same steps, but steps 2-3 never match there: both
// predicates are false on a soft-deleted row.
func (s *Server) startGate(ctx context.Context, a *store.Agent, entry startEntry) *startRefusal {
	// Step 1: delete in progress.
	blocked, err := s.deleteBlocksStart(ctx, a)
	if err != nil && requestEnded(ctx, err) {
		// The caller's own request ended (cancelled, or its time budget ran
		// out): an ordinary outcome, not a store failure.
		s.agentLifecycleLog.Info("start gate: the request ended before the delete check",
			"agent_id", a.ID, "entry", string(entry), "error", err)
		return requestEndedRefusal()
	}
	if err != nil {
		// Fail closed: without the dispatch table we cannot rule out an
		// outstanding cross-node delete intent.
		s.agentLifecycleLog.Error("start gate: delete check failed",
			"agent_id", a.ID, "entry", string(entry), "error", err)
		return &startRefusal{
			HTTPStatus: http.StatusInternalServerError,
			Code:       ErrCodeInternalError,
			Message:    "could not check whether a delete is in progress for this agent",
		}
	}
	if blocked {
		return deleteInProgressRefusal(a.ID)
	}

	// Step 1b: a soft-deleted row is not started or woken in place; only
	// restore brings it back (ptone/scion#2550 P1). Without this the start
	// would pass the gate and fail later at beginRun, whose run-ID write
	// refuses a soft-deleted row, after quota was reserved. It comes after
	// step 1 because a restore is refused while a delete holds the row.
	if !a.DeletedAt.IsZero() && (entry == startEntryStart || entry == startEntryRestart || entry == startEntryWake) {
		return agentDeletedRefusal(a.ID)
	}

	// Step 1c: the agent must be in good standing (ptone/scion#3433): not
	// held, its upward chain live and not held, and its root user active
	// and admitted to the project. Restore is a soft-delete reversal and
	// is not refused here; a start that follows it is. User-initiated
	// reincarnate is also admitted when the standing denial is solely a
	// broken or deleted ancestor chain (chain_broken / chain_agent_deleted),
	// so an authorized user can re-root the agent onto a user-rooted edge
	// (ptone/scion#12572). Lookup faults refuse.
	if entry != startEntryRestore {
		allowDeleted := entry == startEntryReincarnate || entry == startEntryCreateExisting
		if err := s.evaluateStoredAgentStanding(ctx, a.ID, allowDeleted); err != nil {
			if entry == startEntryReincarnate && GetUserIdentityFromContext(ctx) != nil && reincarnateRepairableStanding(err) {
				s.agentLifecycleLog.Info("start gate: allowing user reincarnate to repair broken delegation chain",
					"agent_id", a.ID, "entry", string(entry), "reason", standingReason(err))
			} else {
				if !errors.Is(err, authz.ErrAgentNotInStanding) && requestEnded(ctx, err) {
					s.agentLifecycleLog.Info("start gate: the request ended before the standing check",
						"agent_id", a.ID, "entry", string(entry), "error", err)
					return requestEndedRefusal()
				}
				if !errors.Is(err, authz.ErrAgentNotInStanding) {
					s.agentLifecycleLog.Error("start gate: standing check failed",
						"agent_id", a.ID, "entry", string(entry), "error", err)
				} else {
					s.agentLifecycleLog.Info("start gate: agent not in good standing",
						"agent_id", a.ID, "entry", string(entry), "reason", standingReason(err))
				}
				return operatorChainRefusal(ctx, s, a, err)
			}
		}
	}

	// Steps 2-3: incomplete create, then in flight.
	return launchStartRefusal(a, time.Now())
}

// reincarnateRepairableStanding reports whether err is a standing policy
// denial that a user-initiated reincarnate can repair by replacing the
// agent's delegation edge with a user-rooted edge: a broken ancestor chain
// a soft-deleted ancestor agent, or a hard-deleted one. Direct holds (agent_held), held
// ancestors (chain_agent_held), missing agent/project, root admission
// denials, and lookup faults are never repairable here.
func reincarnateRepairableStanding(err error) bool {
	if !errors.Is(err, authz.ErrAgentNotInStanding) {
		return false
	}
	switch standingReason(err) {
	case standingReasonChainBroken, standingReasonChainDeleted, standingReasonChainAncestorMissing:
		return true
	default:
		return false
	}
}

// agentDeletedRefusal is the 409 answer to starting or waking a
// soft-deleted agent.
func agentDeletedRefusal(agentID string) *startRefusal {
	return &startRefusal{
		HTTPStatus: http.StatusConflict,
		Code:       ErrCodeConflict,
		Message:    "agent is deleted; restore it first",
		Details: map[string]interface{}{
			"agentId": agentID,
		},
	}
}

// requestEnded reports whether err is ctx's own end: ctx was cancelled or
// its deadline passed, and err carries that cause.
func requestEnded(ctx context.Context, err error) bool {
	return ctx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded))
}

// requestEndedRefusal is the answer to a start whose request ended
// (cancelled, or its time budget ran out) before the start began. Nothing
// was claimed, dispatched or written.
func requestEndedRefusal() *startRefusal {
	return &startRefusal{
		HTTPStatus: http.StatusServiceUnavailable,
		Code:       ErrCodeRuntimeError,
		Message:    "not started: the request ended or its time budget ran out before the start",
	}
}

// deleteInProgressRefusal is the 409 delete_in_progress answer.
func deleteInProgressRefusal(agentID string) *startRefusal {
	return &startRefusal{
		HTTPStatus: http.StatusConflict,
		Code:       ErrCodeDeleteInProgress,
		Message:    deleteInProgressMessage,
		Details: map[string]interface{}{
			"agentId": agentID,
		},
	}
}

// deletedDuringCreateMessage is the message of the 409 a synchronous create
// answers when a delete won the race (writeDeletedDuringCreate).
const deletedDuringCreateMessage = "agent was deleted while it was being created"

// writeDeletedDuringCreate writes the 409 delete_in_progress answer to a
// synchronous create whose agent was deleted, or is held by a delete, by the
// time the dispatch returned (ptone/scion#3099). The code is the one start
// and restart answer when they lose to a delete mid-dispatch
// (deleteClaimedDuringDispatch), and is the same whether the delete still
// holds the row or has finished. The body carries no agent; warnings (the
// outcome of the compensating delete of a run that landed) go in details.
func writeDeletedDuringCreate(w http.ResponseWriter, agentID string, warnings []string) {
	writeDeleteWon(w, agentID, deletedDuringCreateMessage, warnings)
}

// deletedWhileStartingMessage is the message of the 409 a synchronous start
// or restart answers when a delete won after the broker start landed
// (deleteWonAfterLanding). The row may be gone or soft-deleted, or only held
// by a delete that has not finished (and may still fail), so the message
// covers both.
const deletedWhileStartingMessage = "agent was deleted, or is being deleted, while it was starting"

// writeDeleteWon writes the 409 delete_in_progress answer to a synchronous
// create, start or restart that lost to a delete after its dispatch: no
// agent body, details.agentId, and details.warnings (the outcome of the
// compensating delete of a run that landed) when there are any.
func writeDeleteWon(w http.ResponseWriter, agentID, message string, warnings []string) {
	details := map[string]interface{}{"agentId": agentID}
	if len(warnings) > 0 {
		details["warnings"] = warnings
	}
	writeError(w, http.StatusConflict, ErrCodeDeleteInProgress, message, details)
}

// deleteClaimedDuringDispatch returns the delete_in_progress refusal when a
// start or restart dispatch failed because a delete claimed the agent after
// the start gate passed: beginRun's run-ID write is refused once a delete
// holds the row (store.ErrDeleteInProgress), so the start fails closed
// before reaching the broker, rather than starting a run the delete's
// snapshot does not name (ptone/scion#2550 P1 round 3).
//
// A queued start or restart refused because the agent is soft-deleted
// (errQueuedStartAgentDeleted) answers agentDeletedRefusal instead, as the
// synchronous start gate does (ptone/scion#4182).
func deleteClaimedDuringDispatch(err error, agentID string) *startRefusal {
	if errors.Is(err, errQueuedStartAgentDeleted) {
		return agentDeletedRefusal(agentID)
	}
	if !errors.Is(err, store.ErrDeleteInProgress) {
		return nil
	}
	return deleteInProgressRefusal(agentID)
}

// deleteWonAfterLanding reports whether a synchronous start or restart's
// broker start landed but a delete won while the broker call was in flight:
// the row is gone, or deletedOrDeleteHeld (the rule compensateLandedRun,
// which has already run inside the dispatch, applied to the same row). The
// caller then answers writeDeleteWon (ptone/scion#3255).
//
// A failed re-read reports false: the caller then writes the status as
// before and answers from the stored row. A failed delete, or a deleting row
// whose lease expired, leaves the agent live, so it reports false too.
func (s *Server) deleteWonAfterLanding(ctx context.Context, agentID string) bool {
	fresh, err := s.store.GetAgent(ctx, agentID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		s.agentLifecycleLog.Warn("failed to re-read agent after the broker started it; cannot check for a delete",
			"agent_id", agentID, "error", err)
	}
	return deleteWonOnRead(fresh, err)
}

// deleteWonOnRead is deleteWonAfterLanding's rule applied to the result of
// a read of the agent's row: the row is gone (store.ErrNotFound), or it is
// deletedOrDeleteHeld. Any other read error reports false, so the caller
// answers as before. A failed delete, or a deleting row whose lease
// expired, leaves the agent live and reports false.
func deleteWonOnRead(a *store.Agent, err error) bool {
	switch {
	case errors.Is(err, store.ErrNotFound):
		return true
	case err != nil:
		return false
	default:
		return deletedOrDeleteHeld(a)
	}
}

// writeRunIntentError answers a failed running-intent write. A refusal
// because a delete holds the row (store.ErrDeleteInProgress) gets the same
// delete_in_progress body, details.agentId included, as every other
// delete_in_progress answer; anything else goes to writeErrorFromErr.
func writeRunIntentError(w http.ResponseWriter, err error, agentID string) {
	if refusal := deleteClaimedDuringDispatch(err, agentID); refusal != nil {
		refusal.write(w)
		return
	}
	writeErrorFromErr(w, err, "")
}

// clearFailedDeletion clears a failed delete marker after a successful
// start, stop, restart or reincarnate (design §2.1). A row that reads as
// failed counts: state=failed, or a deleting row whose lease has expired.
// Only the failed-marker columns are cleared; the claim epoch is kept so it
// stays monotonic. On success the in-memory agent is updated to match, so a
// following publish carries deletion:null. Best-effort: errors are logged.
//
// a must be the agent as loaded before the action: both predicates pin the
// claim observed then, so a newer delete that claimed (and failed) while the
// action ran keeps its marker and banner.
//
// Call it after the action's own writes: it bumps state_version.
func (s *Server) clearFailedDeletion(ctx context.Context, a *store.Agent) {
	if a == nil {
		return
	}
	s.clearFailedDeletionAtClaim(ctx, a, a.DeletionClaim)
}

// clearFailedDeletionAtClaim is clearFailedDeletion with the claim pinned
// explicitly, for callers (the reincarnate worker) whose a was re-read after
// the action and so may already carry a newer claim.
func (s *Server) clearFailedDeletionAtClaim(ctx context.Context, a *store.Agent, claim int64) {
	if a == nil || a.DeletionState == store.DeletionStateNone || a.IsUnderCaptureHold() {
		return
	}
	// Keep the marker (and its banner and force affordance) while an older
	// delete intent is still outstanding: start stays blocked by it, so the
	// view must keep explaining why (in_doubt never expires from view).
	if outstanding, err := s.store.HasOutstandingBrokerDispatch(ctx, a.ID, brokerDispatchOpDelete); err != nil || outstanding {
		if err != nil {
			s.lifecycleLogger().Warn("failed to check delete intents before clearing failed marker",
				"agent_id", a.ID, "error", err)
		}
		return
	}
	now := time.Now()
	none := store.DeletionStateNone
	empty := ""
	set := store.DeletionFields{
		State:          &none,
		Code:           &empty,
		Error:          &empty,
		Prior:          &empty,
		Request:        &empty,
		ClearLeaseAt:   true,
		ClearStartedAt: true,
		ClearFailedAt:  true,
	}
	preds := []store.DeletionPredicate{
		{Claim: &claim, States: []string{store.DeletionStateFailed}},
		// An abandoned deleting row reads as failed. A finalizing row is
		// never cleared here: teardown has run, only retry or force lifts it.
		{Claim: &claim, States: []string{store.DeletionStateDeleting}, LeaseExpiredBefore: &now},
	}
	for _, pred := range preds {
		n, err := s.store.UpdateAgentDeletion(ctx, a.ID, pred, set)
		if err != nil {
			s.lifecycleLogger().Warn("failed to clear failed delete marker",
				"agent_id", a.ID, "error", err)
			return
		}
		if n > 0 {
			a.DeletionState = store.DeletionStateNone
			a.DeletionCode = ""
			a.DeletionError = ""
			a.DeletionPrior = ""
			a.DeletionRequest = ""
			a.DeletionLeaseAt = nil
			a.DeletionStartedAt = nil
			a.DeletionFailedAt = nil
			a.StateVersion++
			return
		}
	}
}

// settleLifecycleWrite runs after a start/stop/restart's UpdateAgentStatus
// succeeds. It clears a failed delete marker (pinned to the claim observed
// at load, see clearFailedDeletion) and then re-reads the row so the publish
// and the response reflect what was actually stored. A delete that claimed
// the row while the action dispatched makes the in-tx guard drop the phase
// write; without the re-read the handler would publish and return the
// requested phase with deletion:null while the row is deleting.
//
// Only the columns the in-tx guard and the clear can change are carried over
// from the re-read; in-memory fields the dispatch set are kept. If the re-read
// fails, a falls back to the requested phase (the pre-guard behaviour) and
// the re-read's error is returned (nil when the re-read succeeded).
func (s *Server) settleLifecycleWrite(ctx context.Context, a *store.Agent, newPhase string) (reloadErr error) {
	if s == nil || s.store == nil || a == nil {
		return nil
	}
	a.Phase = newPhase
	logger := s.lifecycleLogger()
	err := runBestEffortCleanupStep(ctx, finalizationTimeout, logger,
		"settle_lifecycle_write", "Recovered panic settling lifecycle write",
		[]any{"agent_id", a.ID, "phase", newPhase},
		func(stepCtx context.Context) error {
			s.clearFailedDeletion(stepCtx, a)
			if rerr := s.reloadGuardedColumns(stepCtx, a); rerr != nil {
				logger.Warn("failed to re-read agent after lifecycle write",
					"agent_id", a.ID, "error", rerr)
				reloadErr = rerr
			}
			return nil
		})
	if err != nil {
		return err
	}
	return reloadErr
}

// reloadGuardedColumns re-reads a's row and copies the columns a concurrent
// delete (or a guarded store write) may have changed, so a following publish
// reports the row as stored rather than as the caller assumed it.
func (s *Server) reloadGuardedColumns(ctx context.Context, a *store.Agent) error {
	fresh, err := s.store.GetAgent(ctx, a.ID)
	if err != nil {
		return err
	}
	if fresh == nil {
		return store.ErrNotFound
	}
	a.Phase = fresh.Phase
	a.Activity = fresh.Activity
	a.ContainerStatus = fresh.ContainerStatus
	a.ExitCode = fresh.ExitCode
	a.ExitReason = fresh.ExitReason
	a.Message = fresh.Message
	a.StateVersion = fresh.StateVersion
	a.DeletedAt = fresh.DeletedAt
	a.SoftDeleteOpID = fresh.SoftDeleteOpID
	a.DeletionState = fresh.DeletionState
	a.DeletionClaim = fresh.DeletionClaim
	a.DeletionLeaseAt = fresh.DeletionLeaseAt
	a.DeletionStartedAt = fresh.DeletionStartedAt
	a.DeletionFailedAt = fresh.DeletionFailedAt
	a.DeletionCode = fresh.DeletionCode
	a.DeletionError = fresh.DeletionError
	a.DeletionPrior = fresh.DeletionPrior
	a.DeletionRequest = fresh.DeletionRequest
	a.DeletionRetryCount = fresh.DeletionRetryCount
	a.DeletionNextRetryAt = fresh.DeletionNextRetryAt
	return nil
}

// publishAgentStatusFresh publishes a's status from a re-read of its row
// (design note F): a status write that raced a delete must not publish the
// phase it intended over the delete's stopping/deleted. Nothing is published
// when the row is gone or soft-deleted. priorActivity is the agent's activity
// before the caller's transition so cross-replica leave-waiting inbox hints
// fire reliably.
func (s *Server) publishAgentStatusFresh(ctx context.Context, a *store.Agent, priorActivity string) {
	if err := s.reloadGuardedColumns(ctx, a); err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			s.agentLifecycleLog.Warn("failed to re-read agent before status publish",
				"agent_id", a.ID, "error", err)
		}
		return
	}
	if !a.DeletedAt.IsZero() {
		return
	}
	s.events.PublishAgentStatus(withPriorAgentActivity(ctx, priorActivity), a)
}

// claimStopStopping CASes an active-phase agent to phase=stopping before broker
// stop dispatch and publishes the stopping status once (ptone/scion#2880),
// reusing the delete claim's active-phase rule (deleteClaimStopping). It
// returns (priorPhase, true) when this stop moved the row to stopping so the
// caller can roll back on a failed dispatch; otherwise ("", false).
func (s *Server) claimStopStopping(ctx context.Context, agent *store.Agent, runID string) (string, bool) {
	if agent == nil || !deleteClaimStopping(agent) {
		return "", false
	}
	priorPhase := agent.Phase
	err := s.store.UpdateAgentStatus(ctx, agent.ID, store.AgentStatusUpdate{
		Phase:            string(state.PhaseStopping),
		IfPhase:          priorPhase,
		IfRunID:          runID,
		PreserveLastSeen: true,
	})
	if err != nil {
		if !errors.Is(err, store.ErrPhaseMismatch) && !errors.Is(err, store.ErrRunChanged) && !errors.Is(err, store.ErrNotFound) {
			s.agentLifecycleLog.Warn("failed to record stopping phase before stop dispatch",
				"agent_id", agent.ID, "prior_phase", priorPhase, "error", err)
		}
		return "", false
	}
	// Re-read the row before publishing so we never publish a stale phase over
	// a racing delete, and so we only claim rollback ownership when the row
	// actually moved to stopping (Guard 0c drops phase writes on a delete-held
	// or soft-deleted row).
	fresh, err := s.store.GetAgent(ctx, agent.ID)
	if err != nil || !fresh.DeletedAt.IsZero() || deletionActive(fresh) || fresh.Phase != string(state.PhaseStopping) {
		return "", false
	}
	if s.events != nil {
		s.events.PublishAgentStatus(ctx, fresh)
	}
	return priorPhase, true
}

// rollbackStopStopping restores priorPhase after a failed broker stop dispatch
// when the row is still in phase=stopping on the same run (ptone/scion#2880).
// A row already settled by a broker report, moved to a newer run, or claimed
// by a delete is left untouched.
func (s *Server) rollbackStopStopping(ctx context.Context, agentID, priorPhase, runID string) {
	if priorPhase == "" {
		return
	}
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	err := s.store.UpdateAgentStatus(rctx, agentID, store.AgentStatusUpdate{
		Phase:            priorPhase,
		IfPhase:          string(state.PhaseStopping),
		IfRunID:          runID,
		Restore:          true,
		PreserveLastSeen: true,
	})
	if err != nil {
		if !errors.Is(err, store.ErrPhaseMismatch) && !errors.Is(err, store.ErrRunChanged) && !errors.Is(err, store.ErrNotFound) {
			s.agentLifecycleLog.Warn("failed to roll back stopping phase after failed stop dispatch",
				"agent_id", agentID, "prior_phase", priorPhase, "error", err)
		}
		return
	}
	fresh, err := s.store.GetAgent(rctx, agentID)
	if err != nil || !fresh.DeletedAt.IsZero() || deletionActive(fresh) || fresh.Phase != priorPhase {
		return
	}
	if s.events != nil {
		s.events.PublishAgentStatus(rctx, fresh)
	}
}

// errQueuedStartAgentDeleted marks a queued start or restart refused
// because its agent is soft-deleted (ptone/scion#4182). It travels on a
// failed dispatch row's envelope (dispatchFailureEnvelope.AgentDeleted), and
// deleteClaimedDuringDispatch answers it with agentDeletedRefusal, the start
// gate's step 1b answer.
var errQueuedStartAgentDeleted error = queuedStartAgentDeletedError{}

// queuedStartAgentDeletedError is errQueuedStartAgentDeleted's type. Its
// text is internal (the user-facing text comes only from
// agentDeletedRefusal). It unwraps to store.ErrDeleteInProgress so the
// callers that branch on that sentinel treat the refusal as they treat a
// delete: startOutcomeOf classifies it as not acted on (the start claim is
// released), the restart leg leaves the row's phase to the delete, and a
// requesting node that predates the envelope's agentDeleted field still
// answers 409 delete_in_progress.
type queuedStartAgentDeletedError struct{}

func (queuedStartAgentDeletedError) Error() string { return "agent is soft-deleted" }
func (queuedStartAgentDeletedError) Unwrap() error { return store.ErrDeleteInProgress }

// refuseQueuedStartForDelete is the delete check a queued start or restart
// runs when the reconcile drain executes it (ptone/scion#2882): the intent
// was recorded before the delete, so the start gate it passed then no longer
// holds. It applies the start gate's steps 1 and 1b in the same order, and
// the requester answers what the synchronous gate answers:
//   - deleteBlocksStart holds: the error wraps store.ErrDeleteInProgress, so
//     the dispatch row fails with the delete_in_progress sentinel and the
//     requester answers 409 delete_in_progress;
//   - else the row is soft-deleted: the error wraps
//     errQueuedStartAgentDeleted, carried on the row's envelope, so the
//     requester answers 409 conflict "agent is deleted; restore it first"
//     (agentDeletedRefusal; ptone/scion#4182). The sentinel unwraps to
//     store.ErrDeleteInProgress, so callers that branch on a delete (for
//     example to leave the row's phase alone) still do.
//
// A failed delete check also refuses: without the dispatch table an
// outstanding delete intent cannot be ruled out.
func (s *Server) refuseQueuedStartForDelete(ctx context.Context, a *store.Agent, op string) error {
	blocked, err := s.deleteBlocksStart(ctx, a)
	if err != nil {
		return fmt.Errorf("queued %s not applied: could not check for a delete of agent %s: %w", op, a.ID, err)
	}
	if blocked {
		return fmt.Errorf("queued %s not applied: a delete is in progress for agent %s: %w", op, a.ID, store.ErrDeleteInProgress)
	}
	if !a.DeletedAt.IsZero() {
		return fmt.Errorf("queued %s not applied: agent %s: %w", op, a.ID, errQueuedStartAgentDeleted)
	}
	return nil
}

// liveDescendantSummary describes a live agent whose active delegation chain
// runs through an agent being deleted. Fields are intentionally limited to
// non-sensitive identifiers safe for callers authorized to delete the target.
type liveDescendantSummary struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Slug  string `json:"slug"`
	Phase string `json:"phase,omitempty"`
}

const (
	// maxLiveDescendantWalkDepth bounds the BFS depth when checking whether
	// deleting an agent would break live descendants' authority chains.
	maxLiveDescendantWalkDepth = store.DefaultDescendantMaxDepth
	// maxLiveDescendantResults caps how many affected live descendants are
	// included in a single 409 refusal response.
	maxLiveDescendantResults = 100
)

// maxLiveDescendantVisitedNodes bounds the total number of distinct agent IDs
// visited during a live-descendant walk, preventing unbounded store lookups on
// graphs with many soft-deleted or missing delegates. Variable so tests can
// lower it.
var maxLiveDescendantVisitedNodes = 1024

func liveDescendantEdgeMatches(e *store.DelegationEdge, projectID string) bool {
	if e == nil || !e.Active || isMigrationSentinel(e) {
		return false
	}
	return e.DelegateType == store.DelegationPrincipalAgent &&
		e.DelegateID != "" &&
		e.ScopeType == store.RoleScopeProject &&
		e.ScopeID == projectID
}

// findLiveChainDescendants returns live (non-deleted) agents in target's
// project whose active delegation edge chain runs through target. It performs
// a bounded breadth-first walk over active project-scoped agent delegation
// edges, deduplicating visited agent IDs so cycles and diamond graphs
// terminate safely. This check is an advisory pre-claim guard and is not
// atomic with the delete claim. When the walk hits maxLiveDescendantWalkDepth,
// maxLiveDescendantVisitedNodes, or maxLiveDescendantResults with additional
// nodes remaining, truncated is returned as true alongside the descendants
// collected so far.
func findLiveChainDescendants(ctx context.Context, st store.Store, target *store.Agent) ([]liveDescendantSummary, bool, error) {
	if st == nil || target == nil || target.ID == "" || target.ProjectID == "" {
		return nil, false, nil
	}

	visited := map[string]bool{target.ID: true}
	frontier := []string{target.ID}
	var descendants []liveDescendantSummary
	truncated := false

	for depth := 0; len(frontier) > 0; depth++ {
		if depth >= maxLiveDescendantWalkDepth {
			for _, parentID := range frontier {
				edges, err := st.GetDelegationEdgesForDelegator(ctx, store.DelegationPrincipalAgent, parentID)
				if err != nil {
					return nil, false, fmt.Errorf("check live descendants: delegation edge lookup for %s: %w", parentID, err)
				}
				for _, e := range edges {
					if !liveDescendantEdgeMatches(e, target.ProjectID) || visited[e.DelegateID] {
						continue
					}
					if len(visited) >= maxLiveDescendantVisitedNodes {
						return descendants, true, nil
					}
					visited[e.DelegateID] = true
					child, err := st.GetAgent(ctx, e.DelegateID)
					if err != nil {
						if errors.Is(err, store.ErrNotFound) {
							continue
						}
						return nil, false, fmt.Errorf("check live descendants: agent lookup for %s: %w", e.DelegateID, err)
					}
					if child != nil && child.ProjectID == target.ProjectID && child.DeletedAt.IsZero() {
						return descendants, true, nil
					}
				}
			}
			break
		}

		var levelFound []liveDescendantSummary
		var nextFrontier []string

		for _, parentID := range frontier {
			edges, err := st.GetDelegationEdgesForDelegator(ctx, store.DelegationPrincipalAgent, parentID)
			if err != nil {
				return nil, false, fmt.Errorf("check live descendants: delegation edge lookup for %s: %w", parentID, err)
			}
			for _, e := range edges {
				if !liveDescendantEdgeMatches(e, target.ProjectID) || visited[e.DelegateID] {
					continue
				}
				if len(visited) >= maxLiveDescendantVisitedNodes {
					truncated = true
					break
				}
				visited[e.DelegateID] = true

				child, err := st.GetAgent(ctx, e.DelegateID)
				if err != nil {
					if errors.Is(err, store.ErrNotFound) {
						continue
					}
					return nil, false, fmt.Errorf("check live descendants: agent lookup for %s: %w", e.DelegateID, err)
				}
				if child == nil || child.ProjectID != target.ProjectID || !child.DeletedAt.IsZero() {
					continue
				}

				if len(descendants)+len(levelFound) >= maxLiveDescendantResults {
					truncated = true
					break
				}
				levelFound = append(levelFound, liveDescendantSummary{
					ID:    child.ID,
					Name:  child.Name,
					Slug:  child.Slug,
					Phase: child.Phase,
				})
				nextFrontier = append(nextFrontier, child.ID)
			}
			if truncated {
				break
			}
		}

		slices.SortFunc(levelFound, func(a, b liveDescendantSummary) int {
			if a.Slug != b.Slug {
				return strings.Compare(a.Slug, b.Slug)
			}
			return strings.Compare(a.ID, b.ID)
		})
		descendants = append(descendants, levelFound...)
		if truncated {
			break
		}
		frontier = nextFrontier
	}

	return descendants, truncated, nil
}

// writeAgentHasLiveDescendantsRefusal writes the structured 409 Conflict
// refusal when deleting agent without force=true would break the authority
// chain of live descendant agents.
func writeAgentHasLiveDescendantsRefusal(w http.ResponseWriter, agent *store.Agent, descendants []liveDescendantSummary, truncated bool) {
	targetLabel := agent.Slug
	if targetLabel == "" {
		targetLabel = agent.Name
	}
	if targetLabel == "" {
		targetLabel = agent.ID
	}
	const maxNamesInMsg = 5
	names := make([]string, 0, min(len(descendants), maxNamesInMsg))
	for i := 0; i < len(descendants) && i < maxNamesInMsg; i++ {
		d := descendants[i]
		label := d.Slug
		if label == "" {
			label = d.Name
		}
		if label == "" {
			label = d.ID
		}
		names = append(names, label)
	}
	listText := strings.Join(names, ", ")
	if len(descendants) > maxNamesInMsg {
		listText += fmt.Sprintf(", and %d more", len(descendants)-maxNamesInMsg)
	}
	var msg string
	switch {
	case truncated && len(descendants) == 0:
		msg = fmt.Sprintf("Deleting agent %q may break the authority chain of live descendant agents (descendant walk truncated); pass force=true to delete anyway", targetLabel)
	case truncated:
		msg = fmt.Sprintf("Deleting agent %q would break the authority chain of at least %d live descendant agents (including %s); pass force=true to delete anyway", targetLabel, len(descendants), listText)
	case len(descendants) == 1:
		msg = fmt.Sprintf("Deleting agent %q would break the authority chain of 1 live descendant agent (%s); pass force=true to delete anyway", targetLabel, listText)
	default:
		msg = fmt.Sprintf("Deleting agent %q would break the authority chain of %d live descendant agents (%s); pass force=true to delete anyway", targetLabel, len(descendants), listText)
	}
	writeError(w, http.StatusConflict, ErrCodeAgentHasLiveDescendants, msg, map[string]interface{}{
		"agentId":         agent.ID,
		"descendants":     descendants,
		"descendantCount": len(descendants),
		"truncated":       truncated,
	})
}
