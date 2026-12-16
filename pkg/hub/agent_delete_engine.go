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
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// Backend-driven agent delete: the claim, the detached engine and the
// request-side wait (design ptone/scion#2483 §2.1, §2.3, §2.4).
//
// A DELETE claims a leased, sticky marker on the agent row
// (UpdateAgentDeletion), publishes status{deletion:deleting}, and starts
// runAgentDeletion on a context detached from the request. The handler then
// waits up to deleteSyncWait on the engine's in-process completion channel:
// a fast delete answers 204/502/409 as before (503 when the broker does not
// have the agent's runtime available), a slow one answers 202 and
// its outcome arrives as events. A concurrent DELETE joins the live one.

// Timing knobs. Variables, not constants, so tests can shrink them.
var (
	// deleteSyncWait is how long a DELETE waits for the outcome before
	// answering 202. "Prefer: wait=N" may only lower it.
	deleteSyncWait = 20 * time.Second
	// deleteDispatchBudget bounds the broker dispatch, including the
	// deferred (cross-node) wait, which gets the remainder as its budget.
	deleteDispatchBudget = 120 * time.Second
	// deleteLease is the lease the engine holds; it only has to outlive a
	// dead engine because the live one renews it.
	deleteLease = 60 * time.Second
	// deleteLeaseRenewInterval is how often the live engine renews.
	deleteLeaseRenewInterval = 20 * time.Second
	// deleteJoinPollInterval is the joiner's row-poll tick: events only wake
	// a joiner, the row decides.
	deleteJoinPollInterval = 1 * time.Second

	deleteRenewTimeout   = 5 * time.Second  // per renewal write
	deleteShortStep      = 5 * time.Second  // ports, finalizing CAS, classification
	deleteStepTimeout    = 10 * time.Second // revoke attempt, events, notifications, finish, topic
	deleteRevokeAttempts = 3

	// deleteClock is the engine's clock for the claim's lease, its renewals
	// and the dispatch deadline (notAfter, ptone/scion#2906). A seam so
	// tests can use a fake clock.
	deleteClock = time.Now
)

var (
	// errDeletionLost is the engine ctx cause when the engine no longer holds
	// its claim (a renewal or a CAS affected 0 rows).
	errDeletionLost = errors.New("delete engine lost its claim")
	// errDeletionLeaseLapsing is the engine ctx cause when renewals kept
	// failing and the lease would lapse before the next tick, so a re-claim
	// may already be legal.
	errDeletionLeaseLapsing = errors.New("delete engine could not renew its lease")
)

// deletionOutcomeKind is the terminal result an engine reports.
type deletionOutcomeKind int

const (
	deletionOutcomeDeleted deletionOutcomeKind = iota + 1
	deletionOutcomeFailed
	deletionOutcomeLost
	deletionOutcomeHeld
)

// deletionOutcome is sent exactly once on the engine's completion channel.
type deletionOutcome struct {
	kind       deletionOutcomeKind
	code       string // failed: the deletion code
	message    string // failed: the stored error message
	retryAfter string // failed with runtime_unavailable: the Retry-After to send
	// refusal is set when the delete failed because the agent's saved
	// placement is inconsistent (rollbackPlacement): the answer carries its
	// code, guidance and details instead of the plain conflict.
	refusal *RuntimeTargetRefusal
}

// deletionRetryAfter remembers, per agent, the Retry-After of the latest
// runtime_unavailable delete failure classified by this hub process, so a
// request that joins that delete answers with the same value. A joiner on
// another hub process (or after a restart) has no entry and falls back to
// defaultBrokerRuntimeRetryAfter. One entry per agent, replaced on the next
// such failure and removed when a delete of the agent completes.
var deletionRetryAfter sync.Map // agent ID -> deletionRetryAfterEntry

type deletionRetryAfterEntry struct {
	claim int64
	value string
}

// deletionPlacementRefusals remembers, per agent, the placement refusal of
// the latest delete this hub process failed for an inconsistent saved
// placement (rollbackPlacement), so a request that joins that delete
// answers with the same specific code as the request that ran it. As for
// deletionRetryAfter, a joiner on another hub process (or after a restart)
// has no entry and answers the plain 409 conflict the stored deletion code
// gives. One entry per agent, replaced on the next such failure and
// removed when a delete of the agent completes.
var deletionPlacementRefusals sync.Map // agent ID -> deletionPlacementRefusalEntry

type deletionPlacementRefusalEntry struct {
	claim   int64
	refusal *RuntimeTargetRefusal
}

// deletionPlacementRefusalFor returns the remembered placement refusal for
// the agent's failed delete at claim, or nil if this process has none.
func deletionPlacementRefusalFor(agentID string, claim int64) *RuntimeTargetRefusal {
	if v, ok := deletionPlacementRefusals.Load(agentID); ok {
		if e := v.(deletionPlacementRefusalEntry); e.claim == claim {
			return e.refusal
		}
	}
	return nil
}

// deletionRetryAfterFor returns the remembered Retry-After for the agent's
// failed delete at claim, or "" if this process has none.
func deletionRetryAfterFor(agentID string, claim int64) string {
	if v, ok := deletionRetryAfter.Load(agentID); ok {
		if e := v.(deletionRetryAfterEntry); e.claim == claim {
			return e.value
		}
	}
	return ""
}

// agentDeletionPlan is what the engine needs from the claim.
type agentDeletionPlan struct {
	claim    int64
	snapshot *store.Agent // the row as read right after the claim
	req      store.DeletionRequestInfo
	prior    store.DeletionPriorState
	// skipDispatch: a re-claim of a lease-expired finalizing row. Teardown
	// already ran, so the engine goes straight to finalize.
	skipDispatch bool
	// fallback: req was derived because the finalizing row had no usable
	// stored request, so what its teardown kept is unknown.
	fallback bool
	// retriedRun: the runs of a delete intent that succeeded after it
	// deleted the run the broker reported holding (finalizeInDoubtDelete),
	// for the soft finish to record. Nil otherwise.
	retriedRun *retriedRunIDs
	// wasHeld: true when this claim took over a row that was in
	// DeletionStateHeld (P6.2 H3/O3). Non-forced retries on a held row stay
	// held on generic broker errors instead of rolling back to failed/running.
	wasHeld          bool
	priorHoldSummary string
	// forceAuditWritten: true only after the H4 force gate authorized
	// project.trajectory.force_delete and synchronously wrote the
	// MutationAudit + terminal capture_gap row (P6.2 R1). The engine grants
	// store.DeletionHoldExitForce only when this flag is set.
	forceAuditWritten bool
}

// agentDeleteParams are the caller's request parameters.
type agentDeleteParams struct {
	deleteFiles  bool
	removeBranch bool
	force        bool
	requestedBy  string
	// hard always removes the row, whatever the soft-delete retention,
	// without force's skipping of broker failures. Exception: a finalizing
	// re-claim with a stored request keeps that request
	// (ptone/scion#4183). Only the test identity purge (fixture_purge.go)
	// sets it; no request parameter maps to it.
	hard bool
}

// deleteClaimStopping reports whether a claim moves a's phase to stopping
// (design §2.1): an active phase, or an in-flight T1 launch (C1) — BeginLaunch
// leaves a created row created, and neither ApplyLaunchReport nor the reaper
// passes through Guard 0c, so the stopping write is what makes the launch's
// next report answer 409 stopped.
func deleteClaimStopping(a *store.Agent) bool {
	switch state.Phase(a.Phase) {
	case state.PhaseProvisioning, state.PhaseCloning, state.PhaseStarting, state.PhaseRunning:
		return true
	case state.PhaseCreated:
		return a.LaunchState == store.LaunchStateActive
	}
	return false
}

// deleteNeverProvisioned reports whether a is a create the broker refused
// before it created any container. It is an allowlist; all of these hold:
//   - a is an incomplete create (store.Agent.IsIncompleteCreate) in phase
//     error;
//   - its launch ended with end reason failed. For an error row, a
//     broker's failed launch report writes it (launch_report.go:
//     failedReportEndUpdate, and the error-phase branch for a failed
//     report); the error-phase branch also writes it for a non-failed
//     report, always with agent_error (excluded below). A stop during the
//     launch (launch_stopped, phase stopped or stopping), the reaper's
//     timed_out and lost ends (launch_timeout, broker_lost) and the
//     dispatcher's not_launched end (dispatch_failed, including a broker
//     that acknowledged a different launch) never pass;
//   - its launch error is a broker refusal raised before Runtime.Run
//     (store.IsBrokerPreContainerLaunchRefusal). agent_error, which the
//     error-phase branch writes for a non-failed report and as the default
//     of a failed report with no code, never passes.
//
// Any other row may have a container on the broker, so its delete keeps
// the mandatory dispatch. The broker may still hold the refused launch's
// files, so the delete still sends a best-effort dispatch to remove them,
// as for a created row (deleteSkipsBrokerCheck).
func deleteNeverProvisioned(a *store.Agent) bool {
	return a.IsIncompleteCreate() &&
		a.Phase == string(state.PhaseError) &&
		a.LaunchState == store.LaunchStateEnded &&
		a.LaunchEndReason == store.LaunchEndReasonFailed &&
		store.IsBrokerPreContainerLaunchRefusal(a.LaunchError)
}

// deleteSkipsBrokerCheck reports whether a delete of a skips the Runtime
// Broker reachability check before its claim, because the engine's dispatch
// for it is best-effort: a created row with no launch in flight
// (ptone/scion#2635), or a create the broker refused before it created any
// container (deleteNeverProvisioned).
func deleteSkipsBrokerCheck(a *store.Agent) bool {
	createdNoLaunch := a.Phase == string(state.PhaseCreated) && a.LaunchState != store.LaunchStateActive
	return createdNoLaunch || deleteNeverProvisioned(a)
}

// claimAgentDeletion runs the claim (design §2.1, without phase 2b's
// live-force branch):
//
//	deleted_at IS NULL AND (
//	   state IN ('', 'failed')                               -- fresh attempt
//	OR (state IN ('deleting','finalizing') AND lease_at < now)) -- abandoned
//
// It returns the plan when this request now holds the claim, or nil when the
// claim affected no row (the caller re-reads to decide).
func (s *Server) claimAgentDeletion(ctx context.Context, agentID string, p agentDeleteParams) (*agentDeletionPlan, error) {
	// Flat placement pre-check (requirePinnedPlacement), before the claim
	// writes anything: an agent whose saved placement is inconsistent is
	// refused with a *PlacementConflictError (409), force or not, and its
	// row and accounting are kept. A failed check is not observed absence.
	if err := s.deletePlacementPreCheck(ctx, agentID); err != nil {
		return nil, err
	}
	now := deleteClock()
	lease := now.Add(deleteLease)
	deleting := store.DeletionStateDeleting
	empty := ""
	// The soft-delete settings are read per delete, so a saved change
	// applies to the next delete (ptone/scion#3904). They are read here,
	// before the store call, so the Derive callback below does not take
	// s.mu inside the claim transaction.
	retention, retainFiles := s.softDeleteSettings()

	var (
		claim            int64
		oldState         string
		wasHeld          bool
		priorHoldSummary string
		req              store.DeletionRequestInfo
		// fallback: req was derived because a finalizing row had no
		// usable stored request (logged once the claim is confirmed).
		fallback bool
	)
	set := store.DeletionFields{
		State:         &deleting,
		BumpClaim:     true,
		LeaseAt:       &lease,
		StartedAt:     &now,
		Code:          &empty,
		Error:         &empty,
		ClearFailedAt: true,
		Derive: func(cur *store.Agent, f *store.DeletionFields) {
			claim = cur.DeletionClaim + 1
			oldState = cur.DeletionState
			wasHeld = cur.IsUnderCaptureHold()
			if wasHeld {
				priorHoldSummary = cur.DeletionError
			} else {
				priorHoldSummary = ""
			}
			fallback = false
			// Capture prior once per delete attempt: a re-claim of an
			// abandoned row keeps the original prior.
			if cur.DeletionState == store.DeletionStateNone || cur.DeletionState == store.DeletionStateFailed {
				prior := store.DeletionPriorState{
					Phase:     cur.Phase,
					Activity:  cur.Activity,
					RunIntent: string(cur.RunIntent),
				}
				if cur.LaunchState == store.LaunchStateActive {
					prior.LaunchID = cur.LaunchID
				}
				if b, err := json.Marshal(prior); err == nil {
					ps := string(b)
					f.Prior = &ps
				}
			}
			post := *cur
			if cur.DeletionState == store.DeletionStateFinalizing {
				// A re-claim of an abandoned finalizing row: teardown
				// already ran (skipDispatch). Keep it finalizing so it
				// keeps holding the row (DeletionHoldsRow) even if this
				// engine dies too, and leave the phase alone
				// (ptone/scion#2890).
				finalizing := store.DeletionStateFinalizing
				f.State = &finalizing
				post.DeletionState = store.DeletionStateFinalizing
			} else {
				f.State = &deleting
				post.DeletionState = store.DeletionStateDeleting
				if deleteClaimStopping(cur) {
					stopping := string(state.PhaseStopping)
					f.Phase = &stopping
					post.Phase = stopping
				}
			}
			// writeRequest stores a newly derived request.
			writeRequest := func() {
				if b, err := json.Marshal(req); err == nil {
					rs := string(b)
					f.Request = &rs
				}
			}
			if cur.DeletionState == store.DeletionStateFinalizing {
				if stored, ok := storedDeletionRequest(cur); ok {
					// Teardown ran under the stored request, so the
					// finish keeps its soft/hard decision (and the whole
					// request), whatever this retry asked for and
					// whatever retention says now (ptone/scion#4183), as
					// the in_doubt re-claim does; even a hard (purge)
					// claim keeps it. The column is left untouched.
					req = stored
				} else {
					// No usable stored request: decide from the current
					// configuration and p.hard only, never from this
					// retry's force, deleteFiles or removeBranch (the
					// dispatch is skipped).
					fallback = true
					req = store.DeletionRequestInfo{
						RequestedBy: p.requestedBy,
						Soft:        retention > 0 && !p.hard && !post.IsIncompleteCreate(),
					}
					writeRequest()
				}
			} else if cur.IsUnderCaptureHold() && !p.force {
				// Re-claim of a custody-held delete (retry singleton, plain
				// DELETE retry, or crash-expired held retry): replay the
				// stored deletion_request and keep DeletionRetryCount so
				// exponential backoff advances if the broker still answers
				// 409 capture_pending (P6.2 H3/H3a).
				if stored, ok := storedDeletionRequest(cur); ok {
					req = stored
				} else {
					req = store.DeletionRequestInfo{
						DeleteFiles:  p.deleteFiles,
						RemoveBranch: p.removeBranch,
						Force:        false,
						RequestedBy:  p.requestedBy,
						Soft:         false,
					}
					writeRequest()
				}
			} else {
				// Soft unless force, hard, no retention, or an incomplete
				// async create (T1 §0c, evaluated on the post-claim row):
				// those are always hard-deleted so the name can be reused.
				req = store.DeletionRequestInfo{
					DeleteFiles:  p.deleteFiles,
					RemoveBranch: p.removeBranch,
					Force:        p.force,
					RequestedBy:  p.requestedBy,
					Soft:         retention > 0 && !p.force && !p.hard && !post.IsIncompleteCreate(),
				}
				if req.Soft && retainFiles {
					req.DeleteFiles = false
				}
				writeRequest()
				zero := 0
				f.RetryCount = &zero
				f.ClearNextRetryAt = true
			}
		},
	}

	preds := []store.DeletionPredicate{
		{States: []string{store.DeletionStateNone, store.DeletionStateFailed, store.DeletionStateHeld}, DeletedAtNull: true},
		{States: []string{store.DeletionStateDeleting, store.DeletionStateFinalizing}, DeletedAtNull: true, LeaseExpiredBefore: &now},
	}
	for _, pred := range preds {
		n, err := s.store.UpdateAgentDeletion(ctx, agentID, pred, set)
		if err != nil {
			return nil, err
		}
		if n == 0 {
			continue
		}
		row, err := s.store.GetAgent(ctx, agentID)
		if err != nil {
			return nil, err
		}
		if row.DeletionClaim != claim {
			// Re-claimed by someone else already (only possible after our
			// lease expired); treat as not claimed.
			return nil, nil
		}
		if fallback {
			s.agentLifecycleLog.Warn("delete claim: finalizing row has no stored request; using the current retention setting",
				"agent_id", agentID, "claim", claim)
		}
		s.expireHeldMessagesForAgent(ctx, agentID, holdFailReasonAgentStopped)
		return &agentDeletionPlan{
			claim:            claim,
			snapshot:         row,
			req:              req,
			prior:            row.ParseDeletionPrior(),
			skipDispatch:     oldState == store.DeletionStateFinalizing,
			fallback:         fallback,
			wasHeld:          wasHeld,
			priorHoldSummary: priorHoldSummary,
		}, nil
	}
	return nil, nil
}

// deletePlacementPreCheck is claimAgentDeletion's placement check on the
// current row. It is skipped where the delete reaches no Runtime Broker or
// has already torn down: a managed runtime, a soft-deleted row (the claim
// does not match it), and a finalizing row (its re-claim skips the
// dispatch, ptone/scion#2890). A deleting row is skipped too: it reaches
// the claim only once its lease has expired (an abandoned engine), and the
// re-claim's dispatch check then refuses it with a rollback that restores
// its prior phase and run intent (ptone/scion#4961), where a refusal here
// would leave it stuck in deleting and stopping. A row that is gone is left to the claim,
// which then affects nothing. An unpinned agent with no Runtime Broker
// passes, as before (checkAgentPinnedPlacement).
func (s *Server) deletePlacementPreCheck(ctx context.Context, agentID string) error {
	row, err := s.store.GetAgent(ctx, agentID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return s.deletePlacementPreCheckRow(ctx, row)
}

// deletePlacementPreCheckRow is deletePlacementPreCheck on an already-read
// row, with the same skip list. The delete handler runs it on the row it
// loaded before its Runtime Broker availability check, so an offline
// Runtime Broker does not hide the placement refusal (ptone/scion#4959).
func (s *Server) deletePlacementPreCheckRow(ctx context.Context, row *store.Agent) error {
	return agentDeletePlacementCheck(ctx, s.store, row)
}

// agentDeletePlacementCheck is the agent delete's placement pre-check of
// row on st: nil for a row the check skips (see deletePlacementPreCheck),
// otherwise checkAgentPinnedPlacement's answer. The project delete's
// refusal uses it to flag the agents an agent delete would refuse
// (checkProjectAgentsDeletedTx).
func agentDeletePlacementCheck(ctx context.Context, st store.Store, row *store.Agent) error {
	if isManagedAgentRuntime(row.Runtime) || !row.DeletedAt.IsZero() ||
		row.DeletionState == store.DeletionStateFinalizing || row.DeletionState == store.DeletionStateDeleting {
		return nil
	}
	_, err := checkAgentPinnedPlacement(ctx, st, row)
	return err
}

// storedDeletionRequest decodes a's stored delete request. ok is false when
// it is missing or unreadable; unlike Agent.ParseDeletionRequest, that is
// never read as the zero (hard) request.
func storedDeletionRequest(a *store.Agent) (store.DeletionRequestInfo, bool) {
	var req store.DeletionRequestInfo
	if a.DeletionRequest == "" || json.Unmarshal([]byte(a.DeletionRequest), &req) != nil {
		return store.DeletionRequestInfo{}, false
	}
	return req, true
}

// runAgentDeletion starts the engine for plan on a context detached from
// the request (design §2.3) and returns its completion channel. Exactly one
// outcome is sent, from a defer, on every exit including a panic.
func (s *Server) runAgentDeletion(reqCtx context.Context, plan *agentDeletionPlan) <-chan deletionOutcome {
	done := make(chan deletionOutcome, 1)
	base := context.WithoutCancel(reqCtx)
	engineCtx, cancel := context.WithCancelCause(base)
	e := &deletionEngine{s: s, plan: plan, base: base, ctx: engineCtx, cancel: cancel, retriedRun: plan.retriedRun}
	if plan.snapshot.DeletionLeaseAt != nil {
		e.leaseUntil = *plan.snapshot.DeletionLeaseAt
	}
	go func() {
		var out deletionOutcome
		defer func() {
			if rec := recover(); rec != nil {
				s.agentLifecycleLog.Error("delete engine panicked",
					"agent_id", plan.snapshot.ID, "claim", plan.claim, "finished", e.finished, "panic_type", fmt.Sprintf("%T", rec))
				if e.finished {
					// The delete committed: report it, never "retry".
					out = deletionOutcome{kind: deletionOutcomeDeleted}
				} else {
					out = e.abandonOutcome()
				}
			}
			if out.kind == deletionOutcomeDeleted {
				// The agent is gone: drop any remembered Retry-After and
				// placement refusal.
				deletionRetryAfter.Delete(plan.snapshot.ID)
				deletionPlacementRefusals.Delete(plan.snapshot.ID)
			}
			e.stopRenewal()
			cancel(nil)
			// A forced user deletion that lists this agent records the
			// outcome and moves on (ptone/scion#2143). Non-blocking.
			s.noteUserDeletionAgentFinished(plan, out)
			done <- out
		}()
		out = e.run()
	}()
	return done
}

// deletionEngine is one run of runAgentDeletion.
type deletionEngine struct {
	s    *Server
	plan *agentDeletionPlan
	base context.Context // detached from the request, never cancelled
	ctx  context.Context // base, cancelled with a cause on lost claim
	// cancel cancels ctx with a cause.
	cancel context.CancelCauseFunc

	renewOnce sync.Once
	renewStop chan struct{}
	renewDone chan struct{}

	// finished is set once finish() has committed the soft or hard delete.
	// Only the engine goroutine touches it.
	finished bool

	// teardownConfirmed is set when the broker confirmed the agent's
	// teardown (its delete dispatch succeeded, or a re-claimed finalizing
	// row whose teardown already ran). A forced continuation after a broker
	// failure, an unreachable best-effort broker, or no broker leaves it
	// false. It decides the reason the agent storage cleanup gives for an
	// agent directory it keeps. Only the engine goroutine touches it.
	teardownConfirmed bool

	// retriedRun are the runs of the delete that removed the run the
	// broker reported holding instead of the recorded one
	// (retryReportedRunDelete, or the plan's for a re-claim after such a
	// delete's intent succeeded), or nil. A soft finish records them on
	// the row. Only the engine goroutine touches it.
	retriedRun *retriedRunIDs

	// The run intent dispatch recorded (stopped, at intentAt) and the
	// intent it replaced, so a rollback can restore the prior intent.
	intentRecorded bool
	priorIntent    store.RunIntent
	intentAt       time.Time

	// leaseUntil is the lease expiry this engine last wrote (at the claim,
	// then on each renewal that took). It bounds the dispatch deadline.
	leaseMu    sync.Mutex
	leaseUntil time.Time
}

// currentLease returns the lease expiry this engine last wrote.
func (e *deletionEngine) currentLease() time.Time {
	e.leaseMu.Lock()
	defer e.leaseMu.Unlock()
	return e.leaseUntil
}

func (e *deletionEngine) setLease(t time.Time) {
	e.leaseMu.Lock()
	defer e.leaseMu.Unlock()
	e.leaseUntil = t
}

// tailStep runs one best-effort step after the delete committed, recovering
// a panic so the remaining steps (quota release, topic clear) still run and
// the outcome stays deleted.
func (e *deletionEngine) tailStep(name string, fn func()) {
	defer func() {
		if rec := recover(); rec != nil {
			e.s.agentLifecycleLog.Error("delete engine: post-finish step panicked",
				"agent_id", e.agentID(), "step", name, "panic_type", fmt.Sprintf("%T", rec))
		}
	}()
	fn()
}

func (e *deletionEngine) agentID() string { return e.plan.snapshot.ID }

// claimPred pins a write to this engine's claim.
func (e *deletionEngine) claimPred(states ...string) store.DeletionPredicate {
	claim := e.plan.claim
	return store.DeletionPredicate{Claim: &claim, States: states}
}

// step returns a context for one step with its own budget.
func (e *deletionEngine) step(d time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(e.ctx, d)
}

// lost returns the outcome for an engine that no longer holds its claim. It
// publishes nothing and rolls nothing back (design §2.1 "Losing engine").
func (e *deletionEngine) lost() deletionOutcome {
	e.s.agentLifecycleLog.Info("delete engine lost its claim",
		"agent_id", e.agentID(), "claim", e.plan.claim, "cause", context.Cause(e.ctx))
	return deletionOutcome{kind: deletionOutcomeLost}
}

// isLost reports whether the engine ctx was cancelled because the claim is
// gone (or about to be).
func (e *deletionEngine) isLost() bool {
	c := context.Cause(e.ctx)
	return errors.Is(c, errDeletionLost) || errors.Is(c, errDeletionLeaseLapsing)
}

// startRenewal renews the lease every deleteLeaseRenewInterval (design §2.1
// "Lease"). A renewal that affects 0 rows means the claim is gone: the engine
// stops. A renewal that errors is retried on the next tick; two consecutive
// misses abort, because the lease would lapse before the next tick.
func (e *deletionEngine) startRenewal() {
	e.renewStop = make(chan struct{})
	e.renewDone = make(chan struct{})
	go func() {
		defer close(e.renewDone)
		defer func() {
			if rec := recover(); rec != nil {
				// Without renewal the lease lapses; stop the engine rather
				// than let it act on a claim it may no longer hold.
				e.s.agentLifecycleLog.Error("delete engine: lease renewal panicked",
					"agent_id", e.agentID(), "claim", e.plan.claim, "panic_type", fmt.Sprintf("%T", rec))
				e.cancel(errDeletionLeaseLapsing)
			}
		}()
		ticker := time.NewTicker(deleteLeaseRenewInterval)
		defer ticker.Stop()
		misses := 0
		for {
			select {
			case <-e.renewStop:
				return
			case <-ticker.C:
			}
			lease := deleteClock().Add(deleteLease)
			ctx, cancel := context.WithTimeout(e.base, deleteRenewTimeout)
			pred := e.claimPred(store.DeletionStateDeleting, store.DeletionStateFinalizing)
			pred.DeletedAtNull = true
			n, err := e.s.store.UpdateAgentDeletion(ctx, e.agentID(), pred,
				store.DeletionFields{LeaseAt: &lease, KeepUpdated: true})
			switch {
			case err != nil:
				misses++
				e.s.agentLifecycleLog.Warn("delete engine: lease renewal failed",
					"agent_id", e.agentID(), "claim", e.plan.claim, "misses", misses, "error", err)
				if misses >= 2 {
					cancel()
					e.cancel(errDeletionLeaseLapsing)
					return
				}
			case n == 0:
				cancel()
				e.cancel(errDeletionLost)
				return
			default:
				misses = 0
				e.setLease(lease)
				e.publishStatus(ctx)
			}
			cancel()
		}
	}()
}

// stopRenewal stops the renewal goroutine and waits for it, so no renewal
// can land after a terminal write. Safe to call more than once.
func (e *deletionEngine) stopRenewal() {
	e.renewOnce.Do(func() {
		if e.renewStop == nil {
			return
		}
		close(e.renewStop)
		<-e.renewDone
	})
}

// publishStatus re-reads the row and publishes its status (with the current
// deletion view). Nothing is published for a row that is gone or
// soft-deleted.
func (e *deletionEngine) publishStatus(ctx context.Context) {
	row, err := e.s.store.GetAgent(ctx, e.agentID())
	if err != nil || !row.DeletedAt.IsZero() {
		return
	}
	e.s.events.PublishAgentStatus(ctx, row)
}

// abandon marks the claim abandoned at once (lease_at = now), so the row
// reads failed/abandoned without waiting out the lease. Best effort: if this
// write fails too, the lease still lapses on its own.
func (e *deletionEngine) abandon() {
	ctx, cancel := context.WithTimeout(e.base, deleteShortStep)
	defer cancel()
	now := deleteClock()
	n, err := e.s.store.UpdateAgentDeletion(ctx, e.agentID(),
		e.claimPred(store.DeletionStateDeleting, store.DeletionStateFinalizing),
		store.DeletionFields{LeaseAt: &now})
	if err != nil || n == 0 {
		return
	}
	e.publishStatus(ctx)
}

// abandonOutcome abandons the claim (see abandon) and returns the outcome a
// requester sees for it: failed{abandoned}, the code the view shows for a
// lease-expired row with no stored code. Used after a panic and when a
// terminal write (finalizing, rollback, in_doubt) errors, so the row does not
// keep blocking start until the lease lapses.
func (e *deletionEngine) abandonOutcome() deletionOutcome {
	return e.abandonWith("the delete engine stopped unexpectedly; retry the delete")
}

// staleDispatchMessage is the abandoned outcome's message when the broker
// (or the executing hub node) refused the dispatch as stale.
const staleDispatchMessage = "the broker received the delete after its deadline and did nothing; retry the delete"

// managedDeleteFailedPrefix starts the runtime_error message of a managed
// delete whose cloud cleanup failed; the backend error follows.
const managedDeleteFailedPrefix = "Failed to delete managed agent cloud resources: "

// abandonWith abandons the claim (see abandon) and returns failed{abandoned}
// with msg, or held{capture_pending} when the row is under trajectory capture
// custody hold (the store choke point restores held on abandon).
func (e *deletionEngine) abandonWith(msg string) deletionOutcome {
	e.stopRenewal()
	e.abandon()
	if e.plan.wasHeld {
		return deletionOutcome{kind: deletionOutcomeHeld, code: store.DeletionCodeCapturePending, message: msg}
	}
	return deletionOutcome{kind: deletionOutcomeFailed, code: store.DeletionCodeAbandoned, message: msg}
}

// run executes the engine steps (design §2.3 table).
func (e *deletionEngine) run() deletionOutcome {
	s := e.s
	agent := e.plan.snapshot
	e.startRenewal()

	// clearExposedPorts: the agent is being deleted, its ports are unreachable.
	func() {
		ctx, cancel := e.step(deleteShortStep)
		defer cancel()
		s.clearExposedPortsForAgent(ctx, agent.ID)
	}()

	if !e.plan.skipDispatch {
		if out, ok := e.dispatch(); !ok {
			return out
		}
	} else {
		e.teardownConfirmed = true
	}

	// CAS deleting → finalizing.
	{
		ctx, cancel := e.step(deleteShortStep)
		finalizing := store.DeletionStateFinalizing
		holdExit := store.DeletionHoldExitNone
		switch {
		case e.plan.req.Force:
			// Only an explicitly authorized force that synchronously wrote
			// its MutationAudit + terminal capture_gap row may exit a hold
			// (P6.2 H3a/R1). An unaudited force never exits hold.
			if e.plan.forceAuditWritten {
				holdExit = store.DeletionHoldExitForce
			}
		case e.teardownConfirmed:
			holdExit = store.DeletionHoldExitCompleted
		}
		n, err := s.store.UpdateAgentDeletion(ctx, agent.ID,
			e.claimPred(store.DeletionStateDeleting, store.DeletionStateFinalizing),
			store.DeletionFields{State: &finalizing, HoldExit: holdExit})
		cancel()
		if err != nil {
			s.agentLifecycleLog.Error("delete engine: finalizing write failed",
				"agent_id", agent.ID, "error", err)
			// Without the finalizing write we cannot safely continue. Mark
			// the claim abandoned now so the row reads failed at once and a
			// retry can re-claim it without waiting out the lease.
			return e.abandonOutcome()
		}
		if n == 0 {
			return e.lost()
		}
	}

	// Revoke credentials: does not finalize on failure (security).
	if err := e.revoke(); err != nil {
		if e.isLost() {
			return e.lost()
		}
		msg := "Failed to revoke agent credentials: " + err.Error()
		return e.failFinalizing(store.DeletionCodeRevokeFailed, msg)
	}
	func() {
		ctx, cancel := e.step(deleteStepTimeout)
		defer cancel()
		record := &store.MutationAuditRecord{
			MutationType: "agent_credential_revoke",
			TargetType:   "agent_credential",
			TargetID:     agent.ID,
		}
		auditActorFromContext(ctx).ApplyActor(record)
		applyHubActorFallback(record)
		s.emitMutationAudit(ctx, record)
	}()

	// Cancel pending scheduled events targeting or created by the agent.
	func() {
		ctx, cancel := e.step(deleteStepTimeout)
		defer cancel()
		s.cancelScheduledEventsForAgent(ctx, agent)
	}()

	// Resolve DELETED notifications from the snapshot (DB reads only).
	var pending []pendingDeletedNotification
	if nd := s.notificationDispatcher; nd != nil {
		ctx, cancel := e.step(deleteStepTimeout)
		pending = nd.ResolveDeletedNotifications(ctx, agent)
		cancel()
	}

	if out, ok := e.finish(); !ok {
		return out
	}

	// Pass the deleted agent's live project artifacts to its nearest live
	// eligible ancestor agent so parents can immediately request reviews and
	// publish new versions without waiting for the maintenance pass
	// (ptone/scion#9846).
	e.tailStep("artifact succession", func() {
		ctx, cancel := context.WithTimeout(e.base, artifactSuccessionTimeout)
		defer cancel()
		s.succeedAgentArtifacts(ctx, agent, artifacts.SuccessionTriggerAgentDelete)
	})

	// A hard delete that deletes the agent's files also removes the
	// agent's storage the hub owns (its agents/<slug> directory on the
	// shared project storage and its object-storage prefix), in the
	// background and audited (ptone/scion#5835). A soft delete keeps it
	// until the retained-files purge.
	if agentStorageOnDelete(e.plan.req) {
		e.tailStep("remove agent storage", func() { s.startAgentStorageCleanup(agent, e.teardownConfirmed) })
	}

	// Persist and deliver only after the row change succeeded. Each tail
	// step recovers on its own: the delete has committed.
	if nd := s.notificationDispatcher; nd != nil && len(pending) > 0 {
		e.tailStep("deliver notifications", func() { nd.DeliverDeletedNotifications(e.base, pending) })
	}

	// Release quotas and the topic default binding (each bounded).
	e.tailStep("release quotas", func() { s.releaseAgentQuotas(e.base, agent.ID, agent.RuntimeBrokerID) })
	// Close the agent's conduit sessions and drop its registry rows (a
	// no-op when no relay runs).
	e.tailStep("forget conduit sessions", func() {
		ctx, cancel := context.WithTimeout(e.base, deleteStepTimeout)
		defer cancel()
		s.conduitForgetAgent(ctx, agent.ID)
	})
	e.tailStep("clear topic default", func() {
		ctx, cancel := context.WithTimeout(e.base, deleteStepTimeout)
		defer cancel()
		s.ClearTopicDefaultAgent(ctx, agent.ID, agent.Slug, agent.ProjectID)
	})
	// Release webhook endpoint bindings for this agent (Stage 2 §4.2, S23):
	// agent-lifetime endpoints (and their secret rows and the agent's own rules)
	// are deleted while other authors' rules pause source_deleted; persistent
	// endpoints are unbound so subsequent pauseTriggersTargetingAgent pauses
	// their target rules with target_deleted. Idempotent on retry.
	e.tailStep("release trigger bindings", func() {
		ctx, cancel := context.WithTimeout(e.base, deleteStepTimeout)
		defer cancel()
		s.releaseTriggerBindingsForAgent(ctx, agent)
	})
	// Pause recurring exec and message schedules and triggers targeting this
	// agent with target_deleted (ptone/scion#7884, ptone/scion#8927,
	// Stage 1 §5.6) before pausing definitions authored by this agent, so
	// self-targeted schedules and triggers record target_deleted.
	e.tailStep("pause targeted schedules", func() {
		ctx, cancel := context.WithTimeout(e.base, deleteStepTimeout)
		defer cancel()
		s.pauseSchedulesTargetingAgent(ctx, agent)
	})
	e.tailStep("pause targeted triggers", func() {
		ctx, cancel := context.WithTimeout(e.base, deleteStepTimeout)
		defer cancel()
		s.pauseTriggersTargetingAgent(ctx, agent)
	})
	// Pause the schedules and triggers whose authority is this agent, with
	// status reason creator_deleted (ptone/scion#5403, Stage 1 §5.6). Each
	// runs in its own tail step with an independent budget so schedules cannot
	// starve trigger pausing; the schedule evaluator and trigger fire-time
	// standing check remain the backstops.
	e.tailStep("pause authored schedules", func() {
		ctx, cancel := context.WithTimeout(e.base, deleteStepTimeout)
		defer cancel()
		s.pauseSchedulesAuthoredByAgent(ctx, agent)
	})
	e.tailStep("pause authored triggers", func() {
		ctx, cancel := context.WithTimeout(e.base, deleteStepTimeout)
		defer cancel()
		s.pauseTriggersAuthoredByAgent(ctx, agent)
	})
	// Release active trigger subject claims bound to this agent (Stage 2 §4.2, §5.6).
	// Idempotent on retry; hourly trigger maintenance also sweeps claims for deleted agents.
	e.tailStep("release trigger subject claims", func() {
		ctx, cancel := context.WithTimeout(e.base, deleteStepTimeout)
		defer cancel()
		if n, err := s.store.ReleaseTriggerSubjectClaimsForAgent(ctx, agent.ID, time.Now().UTC()); err != nil {
			s.agentLifecycleLog.Warn("Failed to release trigger subject claims for deleted agent",
				"agent_id", agent.ID, "error", err)
		} else if n > 0 {
			m := serverTriggerMetrics{srv: s}
			m.RecordSubjectClaim(SubjectClaimStateActive, -int64(n))
			m.RecordSubjectClaim(SubjectClaimStateReleased, int64(n))
		}
	})

	return deletionOutcome{kind: deletionOutcomeDeleted}
}

// dispatch runs the broker (or managed-runtime) teardown. ok=false means the
// engine is done and out is its outcome.
func (e *deletionEngine) dispatch() (out deletionOutcome, ok bool) {
	s := e.s
	agent := e.plan.snapshot
	req := e.plan.req

	ctx, cancel := context.WithTimeout(e.ctx, deleteDispatchBudget)
	defer cancel()

	// A delete is a stop: record it before anything is dispatched. The
	// claim already holds the row, so a failed write is logged rather than
	// failing the delete. A rollback restores the intent this replaced (see
	// rollback). The start claim held when the stop was recorded is
	// released once the dispatch succeeds: the delete superseded it.
	supersededClaim := agent.StartClaimID
	if prior, at, err := s.swapRunIntent(ctx, agent, store.RunIntentStopped); err != nil {
		s.agentLifecycleLog.Warn("Failed to record run intent for agent delete",
			"agent_id", agent.ID, "error", err)
	} else {
		e.intentRecorded, e.priorIntent, e.intentAt = true, prior, at
	}
	defer func() {
		if ok && e.intentRecorded {
			s.releaseSupersededClaim(e.base, agent.ID, supersededClaim, e.intentAt)
		}
	}()

	// Managed agent: clean up cloud resources directly, skip the broker.
	// A failure (including no managed backend on this hub) fails the delete
	// and restores the prior phase, as a broker error does; force=true logs
	// it and continues (ptone/scion#2883).
	if isManagedAgentRuntime(agent.Runtime) {
		err := s.managedAgentDelete(ctx, agent)
		if e.isLost() {
			return e.lost(), false
		}
		if err == nil {
			return deletionOutcome{}, true
		}
		if req.Force {
			s.agentLifecycleLog.Warn("Failed to delete managed agent cloud resources (force=true, continuing)",
				"agent_id", agent.ID, "error", err)
			return deletionOutcome{}, true
		}
		s.agentLifecycleLog.Error("Failed to delete managed agent cloud resources", "agent_id", agent.ID, "error", err)
		return e.rollback(store.DeletionCodeRuntimeError, managedDeleteFailedPrefix+err.Error()), false
	}

	// Placement check on the claimed snapshot, before the shortcuts below:
	// the best-effort path finalizes without a dispatch when the Runtime
	// Broker looks unreachable, so the dispatcher's backstop would never
	// run for it, and an abandoned deleting row reaches here without the
	// claim's pre-check. A refusal is handled as the backstop's would be
	// (see below). For a pinned agent, a check that could not read the
	// Runtime Broker row fails the delete too: force and best-effort
	// finalize on a dispatch error, and a failed check is not evidence of
	// teardown. An unpinned agent's store failure is left to the dispatch,
	// as before.
	if _, err := checkAgentPinnedPlacement(ctx, s.store, agent); err != nil {
		if refusal, ok := placementRefusalOf(err); ok {
			s.agentLifecycleLog.Warn("delete engine: agent placement is inconsistent; not dispatching, not finalizing",
				"agent_id", agent.ID, "claim", e.plan.claim, "code", refusal.Code, "force", req.Force)
			return e.rollbackPlacement(refusal), false
		}
		if agent.IsPinned() {
			s.agentLifecycleLog.Error("delete engine: could not check the pinned agent's placement; not dispatching, not finalizing",
				"agent_id", agent.ID, "claim", e.plan.claim, "force", req.Force, "error", err)
			return e.rollback(store.DeletionCodeRuntimeError, "Failed to check the agent's saved placement: "+err.Error()), false
		}
	}

	dispatcher := s.GetDispatcher()
	if dispatcher == nil || agent.RuntimeBrokerID == "" {
		return deletionOutcome{}, true
	}

	// A created row with no launch in flight at claim (provision-only, or a
	// sync start whose request timed out): the dispatch is best-effort —
	// only when the broker looks reachable, and an error does not block
	// removing the record (ptone/scion#2635). A created row WITH an active
	// launch (T1, C1) takes the mandatory path below. A create the broker
	// refused before it created any container is best-effort too
	// (deleteNeverProvisioned, read from the claim snapshot: the claim
	// leaves an error row's phase and its launch fields alone).
	bestEffort := (e.plan.prior.Phase == string(state.PhaseCreated) && e.plan.prior.LaunchID == "") ||
		deleteNeverProvisioned(agent)
	if bestEffort && !s.brokerReachable(ctx, agent) {
		if e.plan.wasHeld && !req.Force {
			return e.holdRetryError(errors.New("broker_unreachable")), false
		}
		e.clearNativeCloudRunBestEffort()
		return deletionOutcome{}, true
	}

	if deadline, has := ctx.Deadline(); has {
		ctx = withDeleteWaitBudget(ctx, time.Until(deadline))
	}
	startedAt := time.Now()
	if agent.DeletionStartedAt != nil {
		startedAt = *agent.DeletionStartedAt
	}
	// Fence the dispatch (ptone/scion#2906): the broker refuses it once
	// past notAfter, after which this claim may have lapsed and the user
	// started the agent again. A cross-node dispatch carries the claim
	// instead and gets its deadline where it is sent. The one deadline
	// covers the previous-run deletes too (see deletePreviousRuns).
	now := deleteClock()
	notAfter := deleteNotAfter(now, e.currentLease())
	ctx = withDeleteDispatchFence(ctx, deleteDispatchFence{claim: e.plan.claim, notAfter: notAfter})
	if req.Force {
		ctx = api.ContextWithForceDelete(ctx)
	}
	if api.DeleteRemovesAgentFiles(req.DeleteFiles, req.Soft, req.Soft && !req.DeleteFiles, false, false) && s.shouldCaptureHold(ctx, agent, req.Force) {
		ctx = withCaptureHold(ctx)
	}
	if captureHoldFrom(ctx) {
		if err := s.checkBrokerCaptureHoldCapability(ctx, agent); err != nil {
			if e.plan.wasHeld && !req.Force {
				s.agentLifecycleLog.Warn("delete engine: held-delete retry refused because broker lacks captureHold capability; keeping row held with bumped backoff",
					"agent_id", agent.ID, "claim", e.plan.claim, "broker_id", agent.RuntimeBrokerID, "error", err)
				return e.holdRetryError(err), false
			}
			var refusal *RuntimeTargetRefusal
			if errors.As(err, &refusal) && refusal != nil {
				s.agentLifecycleLog.Warn("delete engine: broker lacks captureHold capability; nothing was dispatched, not finalizing",
					"agent_id", agent.ID, "claim", e.plan.claim, "broker_id", agent.RuntimeBrokerID, "code", refusal.Code)
				return e.rollbackPlacement(refusal), false
			}
			return e.rollback(store.DeletionCodeRuntimeError, "Failed to verify broker captureHold capability: "+err.Error()), false
		}
	}
	s.agentLifecycleLog.Debug("delete engine: dispatching fenced delete",
		"agent_id", agent.ID, "claim", e.plan.claim, "not_after", notAfter.UTC().Format(time.RFC3339),
		"capture_hold", captureHoldFrom(ctx))
	err := dispatcher.DispatchAgentDelete(ctx, agent, req.DeleteFiles, req.RemoveBranch, req.Soft, startedAt)
	if err == nil {
		e.teardownConfirmed = true
		return deletionOutcome{}, true
	}
	if e.isLost() {
		return e.lost(), false
	}
	if info, ok := capturePendingDetails(err); ok {
		return e.holdCapturePending(info), false
	}
	if isStaleDeleteDispatch(err) {
		if req.Force {
			// A force delete may finalize past a stale refusal while the claim
			// is still held (!e.isLost(), checked above; the finalize CAS is
			// claim-pinned, ptone/scion#3010). The broker did nothing, so this
			// produces the usual force orphan.
			s.agentLifecycleLog.Warn("delete engine: dispatch refused as stale (force=true, continuing)",
				"agent_id", agent.ID, "claim", e.plan.claim, "not_after", notAfter.UTC().Format(time.RFC3339), "error", err)
			return deletionOutcome{}, true
		}
		if e.plan.wasHeld {
			s.agentLifecycleLog.Warn("delete engine: held-delete retry refused as stale; keeping row held with bumped backoff",
				"agent_id", agent.ID, "claim", e.plan.claim, "not_after", notAfter.UTC().Format(time.RFC3339), "error", err)
			return e.holdRetryError(err), false
		}
		// The broker (or the executing node) did nothing: the dispatch was
		// past its deadline. Without force, never finalize from it (not even
		// on a best-effort dispatch); abandon the claim so the row reads
		// failed/abandoned and a retry re-claims it, as when an engine dies.
		s.agentLifecycleLog.Warn("delete engine: dispatch refused as stale; abandoning the claim",
			"agent_id", agent.ID, "claim", e.plan.claim, "not_after", notAfter.UTC().Format(time.RFC3339), "error", err)
		return e.abandonWith(staleDispatchMessage), false
	}
	if refusal, ok := placementRefusalOf(err); ok {
		// The dispatcher's placement backstop refused the delete before
		// sending anything: the agent's saved placement is inconsistent
		// (requirePinnedPlacement). As for a run mismatch, finalizing
		// could orphan a running workload and release its capacity with
		// no evidence of teardown, so the delete fails as a conflict and
		// restores the prior phase, under force and best-effort too.
		s.agentLifecycleLog.Warn("delete engine: agent placement is inconsistent; nothing was dispatched, not finalizing",
			"agent_id", agent.ID, "claim", e.plan.claim, "code", refusal.Code,
			"force", req.Force, "best_effort", bestEffort)
		return e.rollbackPlacement(refusal), false
	}
	var refused *DeleteRunMismatchError
	if errors.As(err, &refused) {
		if retry, why := retryReportedRun(req.Force, agent, refused); retry {
			// Delete the run the broker reported holding, once
			// (ptone/scion#5016): see retryReportedRun.
			return e.retryReportedRunDelete(ctx, refused, why, startedAt, bestEffort)
		}
		if refuseDeleteRunMismatch(req.Force, bestEffort) {
			// The broker holds a different run of the agent than the row
			// records, and deleted nothing (ptone/scion#3080): finalizing
			// would leave that run's container running with no row. Fail
			// the delete as a conflict and restore the prior phase, as for
			// a broker 409. A plain retry sends the same run and is
			// refused again until the row and the broker agree on the
			// run; a force delete deletes the reported run
			// (retryReportedRun) when it is a valid run ID.
			s.agentLifecycleLog.Warn("delete engine: broker holds a different run than the hub recorded; not finalizing",
				"agent_id", agent.ID, "claim", e.plan.claim, "hub_run_id", refused.RequestedRunID,
				"broker_run_id", refused.CurrentRunID, "force", req.Force, "best_effort", bestEffort)
			return e.rollback(store.DeletionCodeConflict, engineRunMismatchMessage(refused, req.Force)), false
		}
	}
	switch {
	case bestEffort:
		if e.plan.wasHeld && !req.Force {
			s.agentLifecycleLog.Warn("delete engine: held-delete best-effort dispatch failed; keeping row held with bumped backoff",
				"agent_id", agent.ID, "claim", e.plan.claim, "error", err)
			return e.holdRetryError(err), false
		}
		s.agentLifecycleLog.Warn("Failed to dispatch best-effort agent delete to broker (continuing)",
			"agent_id", agent.ID, "prior_phase", e.plan.prior.Phase, "phase", agent.Phase, "error", err)
		e.clearNativeCloudRunBestEffort()
		return deletionOutcome{}, true
	case req.Force:
		s.agentLifecycleLog.Warn("Failed to dispatch agent delete to broker (force=true, continuing)",
			"agent_id", agent.ID, "error", err)
		return deletionOutcome{}, true
	}

	if e.plan.wasHeld && !req.Force {
		s.agentLifecycleLog.Warn("delete engine: held-delete retry failed on broker; keeping row held with bumped backoff",
			"agent_id", agent.ID, "claim", e.plan.claim, "error", err)
		return e.holdRetryError(err), false
	}

	s.agentLifecycleLog.Error("Failed to dispatch agent delete to broker", "agent_id", agent.ID, "error", err)
	return e.classifyDispatchFailure(err, startedAt)
}

// clearNativeCloudRunBestEffort removes the agent's recorded native Cloud
// Run decision when the engine finalizes a best-effort delete without a
// confirmed dispatch (ptone/scion#7620): the broker looked unreachable, or
// its delete failed. A best-effort delete is of an agent the hub has no
// record of the broker provisioning (a created row with no launch in
// flight, or a create the broker refused before any container:
// deleteNeverProvisioned). That is not proof that no instance exists: a
// sync start whose request timed out may have created one after the hub
// stopped waiting. The engine finalizes the record anyway, and the
// confirmed-delete clear in the dispatcher never ran. It runs before the
// finalize, while the row is still live (the store clears only a live
// row), so a soft delete does not keep the decision and a restore does
// not bring it back.
// A failure is logged and leaves it set (fail closed). A force continuation
// after a failed mandatory dispatch never clears it: that agent may still
// run.
func (e *deletionEngine) clearNativeCloudRunBestEffort() {
	ctx, cancel := e.step(deleteShortStep)
	defer cancel()
	clearRecordedCloudRunNative(ctx, e.s.store, e.s.agentLifecycleLog, e.plan.snapshot, "a best-effort delete")
}

// refuseDeleteRunMismatch reports whether the delete engine refuses to
// finalize when the broker answers its dispatch with ErrDeleteRunMismatch
// (ptone/scion#3080), given the request's force flag and whether the
// dispatch was best-effort (a created row with no launch in flight). By
// ptone's decision on ptone/scion#3080 it refuses in every case, under
// force and best-effort too: the other run's container is on the broker
// either way, and finalizing would leave it running with no row. Were it
// to return false, the refusal would fall through to the force or
// best-effort handling, which finalizes as for any other dispatch error.
//
// It is asked only about a refusal the engine did not answer by deleting
// the reported run instead (retryReportedRun, ptone/scion#5016); that
// delete removes the other run's container, so it orphans nothing. The
// env-gather recreate and the create-failure cleanup never delete the
// reported run.
//
// Every hub delete caller that can finalize or remove an agent's row after
// a broker delete (the engine here, env-gather recreate and the
// create-failure cleanup) asks this one function (ptone/scion#2550 P5), so
// the force and best-effort answer is a change to deleteRunMismatchPolicy
// alone.
func refuseDeleteRunMismatch(force, bestEffort bool) bool {
	return deleteRunMismatchPolicy(force, bestEffort)
}

// deleteRunMismatchPolicy is refuseDeleteRunMismatch's rule. It is a
// variable only so tests can flip it and check that every caller follows.
var deleteRunMismatchPolicy = func(force, bestEffort bool) bool {
	_, _ = force, bestEffort
	return true
}

// deleteRunMismatchMessage is the failed delete's message when the broker
// refused it because it holds a different run (ptone/scion#3080).
func deleteRunMismatchMessage(refused *DeleteRunMismatchError) string {
	return fmt.Sprintf("The runtime broker holds run %s of this agent, not run %s that the hub recorded; nothing was deleted",
		refused.CurrentRunID, refused.RequestedRunID)
}

// Why the delete engine deletes the run the broker reported holding
// (retryReportedRun).
const (
	retryReportedRunForce    = "force"
	retryReportedRunPrevious = "previous_run"
)

// retryReportedRun decides whether the delete engine, refused because the
// broker holds run refused.CurrentRunID of the agent rather than the run
// its row records (ptone/scion#3080), deletes that reported run instead
// (ptone/scion#5016). It does when the reported run is a valid run ID and
// either:
//   - the delete is forced: the caller asked for the agent to be removed,
//     and deleting exactly the run the broker reports holding orphans no
//     container; or
//   - the reported run is one of the claim snapshot's previous runs
//     (store.Agent.PreviousRunIDs): a run the hub itself started, which
//     deletePreviousRuns deletes on any successful delete (ptone/scion#3097).
//     A failed start or restart can leave the broker holding it while the
//     row records the new run.
//
// A reported run that is not a valid run ID is never sent: the broker
// would answer 400, and under force that error would otherwise count as
// finalizable. A created row's best-effort dispatch is no consent on its
// own: without force or membership, the refusal stands. The reason is
// returned for logging.
func retryReportedRun(force bool, snapshot *store.Agent, refused *DeleteRunMismatchError) (bool, string) {
	if !reportedRunDeletable(refused) {
		return false, ""
	}
	if force {
		return true, retryReportedRunForce
	}
	if slices.Contains(snapshot.PreviousRunIDs, refused.CurrentRunID) {
		return true, retryReportedRunPrevious
	}
	return false, ""
}

// reportedRunDeletable reports whether the run the broker reported holding
// can be named in a run-scoped delete: set, other than the run the refused
// delete named, and a valid run ID (the broker's own check).
func reportedRunDeletable(refused *DeleteRunMismatchError) bool {
	current := refused.CurrentRunID
	return current != "" && current != refused.RequestedRunID && runtime.ValidateRunID(current) == nil
}

// engineRunMismatchMessage is the delete engine's message when it refuses
// a run mismatch without having deleted the reported run. It adds that a
// force delete removes the reported run only when one would
// (retryReportedRun): never after a forced delete, and never for a
// reported run that is not a valid run ID.
func engineRunMismatchMessage(refused *DeleteRunMismatchError, force bool) string {
	msg := deleteRunMismatchMessage(refused)
	if !force && reportedRunDeletable(refused) {
		msg += ". Force delete removes run " + refused.CurrentRunID + " that the broker holds, then the agent"
	}
	return msg
}

// retriedRunMismatchMessage is the failed delete's message when the
// broker refused the delete of the run it had reported holding, because
// yet another run holds the agent now.
func retriedRunMismatchMessage(first, second *DeleteRunMismatchError) string {
	return fmt.Sprintf("The runtime broker held run %s of this agent, not run %s that the hub recorded, and then refused the delete of run %s because it now holds run %s; nothing more was deleted. Retry the delete",
		first.CurrentRunID, first.RequestedRunID, second.RequestedRunID, second.CurrentRunID)
}

// retryReportedRunDelete sends the delete of the run the broker reported
// holding (first.CurrentRunID) once, after retryReportedRun allowed it,
// and decides the engine's outcome from it. The dispatch is the claim
// snapshot with only its runs changed: the reported run is the current
// one, and the run the row records joins the previous runs
// (retryPreviousRunIDs), so deletePreviousRuns then deletes the recorded
// run's files, which the broker keeps with the reported run's container
// when its run-owner record names the recorded run. The context is the
// first dispatch's, with the same fence and budget; a cross-node dispatch
// pins the runs (DeleteDispatchArgs).
//
//   - nil: the engine finalizes. A soft finish records the reported run on
//     the row (see finish).
//   - a stale dispatch: abandon, as for the first dispatch.
//   - a placement refusal: rollbackPlacement, as for the first dispatch.
//     The stored code is placement_conflict, and the answer carries the
//     refusal's own code and details.
//   - another run mismatch, whichever run it names: conflict. There is
//     no second retry, so a run that keeps changing cannot loop the
//     engine; the next delete starts over.
//   - any other error: classifyDispatchFailure, never the force or
//     best-effort finalize. The broker has just reported an entry of that
//     run, so finalizing after its delete failed would leave it running
//     with no row (ptone/scion#3080).
func (e *deletionEngine) retryReportedRunDelete(ctx context.Context, first *DeleteRunMismatchError, why string, startedAt time.Time, bestEffort bool) (deletionOutcome, bool) {
	s := e.s
	agent := e.plan.snapshot
	req := e.plan.req
	retry := *agent
	retry.RunID = first.CurrentRunID
	retry.PreviousRunIDs = retryPreviousRunIDs(agent.PreviousRunIDs, agent.RunID, first.CurrentRunID)
	s.agentLifecycleLog.Warn("delete engine: broker holds a different run than the hub recorded; deleting the run it holds",
		"agent_id", agent.ID, "claim", e.plan.claim, "hub_run_id", first.RequestedRunID,
		"broker_run_id", first.CurrentRunID, "reason", why, "force", req.Force, "best_effort", bestEffort)
	if req.Force {
		ctx = api.ContextWithForceDelete(ctx)
	}
	err := s.GetDispatcher().DispatchAgentDelete(ctx, &retry, req.DeleteFiles, req.RemoveBranch, req.Soft, startedAt)
	if err == nil {
		e.teardownConfirmed = true
		e.retriedRun = &retriedRunIDs{runID: retry.RunID, previous: retry.PreviousRunIDs}
		s.agentLifecycleLog.Info("delete engine: deleted the run the broker held",
			"agent_id", agent.ID, "claim", e.plan.claim, "hub_run_id", first.RequestedRunID, "broker_run_id", first.CurrentRunID)
		return deletionOutcome{}, true
	}
	if e.isLost() {
		return e.lost(), false
	}
	if info, ok := capturePendingDetails(err); ok {
		return e.holdCapturePending(info), false
	}
	if isStaleDeleteDispatch(err) {
		s.agentLifecycleLog.Warn("delete engine: delete of the run the broker held refused as stale; abandoning the claim",
			"agent_id", agent.ID, "claim", e.plan.claim, "broker_run_id", first.CurrentRunID, "error", err)
		return e.abandonWith(staleDispatchMessage), false
	}
	if refusal, ok := placementRefusalOf(err); ok {
		s.agentLifecycleLog.Warn("delete engine: agent placement is inconsistent; the run the broker held was not deleted, not finalizing",
			"agent_id", agent.ID, "claim", e.plan.claim, "code", refusal.Code, "force", req.Force)
		return e.rollbackPlacement(refusal), false
	}
	var second *DeleteRunMismatchError
	if errors.As(err, &second) {
		s.agentLifecycleLog.Warn("delete engine: broker refused the delete of the run it held; another run holds the agent; not finalizing",
			"agent_id", agent.ID, "claim", e.plan.claim, "hub_run_id", first.RequestedRunID,
			"broker_run_id", first.CurrentRunID, "now_run_id", second.CurrentRunID)
		return e.rollback(store.DeletionCodeConflict, retriedRunMismatchMessage(first, second)), false
	}
	s.agentLifecycleLog.Error("Failed to delete the run the broker held",
		"agent_id", agent.ID, "broker_run_id", first.CurrentRunID, "error", err)
	return e.classifyDispatchFailure(err, startedAt)
}

// retryPreviousRunIDs is the previous-run list of the delete of the run
// the broker reported holding (current), after the delete of requested
// (the run the row records) was refused: prev in order without current,
// then requested, each run once and no empty run. It is not capped at
// store.MaxPreviousRunIDs, unlike store.AppendPreviousRunID: the refused
// delete sent none of prev, so a run dropped here would never be deleted
// and the finalize would leave its entry with no row.
func retryPreviousRunIDs(prev []string, requested, current string) []string {
	out := make([]string, 0, len(prev)+1)
	for _, r := range append(slices.Clone(prev), requested) {
		if r != "" && r != current && !slices.Contains(out, r) {
			out = append(out, r)
		}
	}
	return out
}

// retriedRunIDs are the runs a delete named after it deleted the run the
// broker reported holding instead of the recorded one (ptone/scion#5016):
// runID is the reported run and previous the retry's previous runs.
type retriedRunIDs struct {
	runID    string
	previous []string
}

// classifyDispatchFailure decides a non-force dispatch error from the
// dispatch table, whichever wait exit fired (design §2.3.1):
//   - a delete intent still outstanding → failed/in_doubt, phase not restored;
//   - an intent that reached done at or after DeletionStartedAt → success;
//   - neither → rollback with runtime_error (conflict for a broker 409);
//   - the check itself errors → in_doubt (the safe side).
func (e *deletionEngine) classifyDispatchFailure(dispatchErr error, since time.Time) (deletionOutcome, bool) {
	s := e.s
	agentID := e.agentID()

	ctx, cancel := context.WithTimeout(e.base, deleteShortStep)
	outstanding, oErr := s.store.HasOutstandingBrokerDispatch(ctx, agentID, brokerDispatchOpDelete)
	var completed bool
	var cErr error
	if oErr == nil && !outstanding {
		completed, cErr = s.store.HasCompletedBrokerDispatchSince(ctx, agentID, brokerDispatchOpDelete, since)
	}
	cancel()

	switch {
	case oErr != nil || cErr != nil || outstanding:
		if oErr != nil || cErr != nil {
			s.agentLifecycleLog.Error("delete engine: dispatch-table check failed; treating as in doubt",
				"agent_id", agentID, "outstanding_err", oErr, "completed_err", cErr)
		}
		return e.failInDoubt(), false
	case completed:
		s.agentLifecycleLog.Info("delete engine: deferred delete completed after the wait exited",
			"agent_id", agentID, "dispatch_error", dispatchErr)
		e.teardownConfirmed = true
		return deletionOutcome{}, true
	}

	code := store.DeletionCodeRuntimeError
	msg := "Failed to delete agent on runtime broker: " + dispatchErr.Error()
	var se *brokerStatusError
	if errors.As(dispatchErr, &se) && se.StatusCode == http.StatusConflict {
		// The broker returns 409 for more than one reason: the target is
		// ambiguous (several agents match in the project), or, for a
		// record-less substrate actor, its identity could not be verified
		// (agent_identity_unknown, the fail-closed RecordlessActorProber
		// case). Either way this is a conflict for the caller to resolve,
		// not a gateway failure.
		code = store.DeletionCodeConflict
		msg = "Failed to delete agent on runtime broker: " + se.brokerErrorMessage()
	} else if errors.As(dispatchErr, &se) && se.StatusCode == http.StatusInternalServerError &&
		se.brokerErrorCode() == ErrCodeRuntimeError &&
		se.brokerErrorDetails()["cause"] == api.BrokerRuntimeCauseFileOwnershipMismatch {
		// The broker could not delete the agent directory because it contains
		// files owned by a different host UID (ptone/scion#10032). Relay a
		// fixed, path-free remediation message rather than an opaque 500.
		msg = "Failed to delete agent on runtime broker: agent directory contains files not owned by the broker user; fix ownership of the agent directory on the broker host and retry"
	} else if isBrokerRuntimeUnavailable(dispatchErr) {
		// The broker does not have the agent's recorded runtime available
		// (ptone/scion#2748): nothing ran there and the agent may still be
		// running, so restore it; the caller may retry, and force=true
		// still removes the record.
		code = store.DeletionCodeRuntimeUnavailable
		msg = brokerRuntimeUnavailableMessage(e.plan.snapshot.Runtime)
		retryAfter := brokerRuntimeRetryAfter(dispatchErr)
		// Stored before the rollback publishes, so a joiner woken by that
		// event already finds it.
		deletionRetryAfter.Store(agentID, deletionRetryAfterEntry{claim: e.plan.claim, value: retryAfter})
		out := e.rollback(code, msg)
		out.retryAfter = retryAfter
		return out, false
	}
	return e.rollback(code, msg), false
}

// rollback fails the delete and restores the prior phase and activity
// (design §2.3.1). Exception (T1, C2): if the prior carried a launch that has
// since ended (or been replaced), restore stopped with the activity cleared —
// the launch's report path already answered stopped and the broker removed
// the pod, and restoring provisioning would strand the row.
func (e *deletionEngine) rollback(code, msg string) deletionOutcome {
	e.stopRenewal()
	ctx, cancel := context.WithTimeout(e.base, deleteStepTimeout)
	defer cancel()
	now := deleteClock()
	failed := store.DeletionStateFailed
	prior := e.plan.prior
	var (
		keepStoppedIntent     bool
		observedRunningIntent *time.Time
	)
	set := store.DeletionFields{
		State:    &failed,
		FailedAt: &now,
		Code:     &code,
		Error:    &msg,
		Derive: func(cur *store.Agent, f *store.DeletionFields) {
			keepStoppedIntent = false
			observedRunningIntent = nil
			var restoredPhase string
			switch {
			case prior.LaunchID != "" && (cur.LaunchState != store.LaunchStateActive || cur.LaunchID != prior.LaunchID):
				// C2: the launch has ended, so the phase=stopped this
				// restores is published as a real transition, and a stopped
				// lifecycle hook firing on this failed delete is intended
				// (ptone/scion#2891).
				stopped := string(state.PhaseStopped)
				noActivity := ""
				f.Phase = &stopped
				f.Activity = &noActivity
				restoredPhase = stopped
			case prior.Phase == string(state.PhaseStarting) && startNotInFlight(e.s, cur):
				// A delete that claimed the row during a start dispatch
				// captured the "starting" that beginStartDispatch wrote
				// (ptone/scion#2014). With no start still in flight (no active
				// launch, run intent not running, no lifecycle op on this
				// replica), restoring starting would leave a counted phase with
				// no container that nothing moves on; restore stopped instead,
				// which a heartbeat corrects if a container exists. A stopped
				// hook firing on this failed delete is intended, as for the
				// launch exception above.
				stopped := string(state.PhaseStopped)
				noActivity := ""
				f.Phase = &stopped
				f.Activity = &noActivity
				restoredPhase = stopped
			case prior.Phase != "":
				phase, activity := prior.Phase, prior.Activity
				f.Phase = &phase
				f.Activity = &activity
				restoredPhase = phase
			default:
				restoredPhase = cur.Phase
			}
			if rollbackKeepsStoppedIntent(e.s, cur, restoredPhase) {
				keepStoppedIntent = true
				if cur.RunIntent == store.RunIntentRunning && cur.RunIntentAt != nil {
					t := *cur.RunIntentAt
					observedRunningIntent = &t
				}
			}
		},
	}
	// The run intent dispatch recorded (stopped) is put back to the pre-delete
	// intent stored in DeletionPriorState (falling back to what this engine's
	// dispatch replaced when a legacy prior carries no runIntent,
	// ptone/scion#4961), with a compare-and-set on the time dispatch wrote, so
	// an agent restored to a live phase keeps a matching intent (the hub stops
	// an agent that runs with intent stopped) and a newer start or stop
	// recorded meanwhile wins. Exception (ptone/scion#5497): when the locked
	// row is still stop_queued with no live start, restoring running would
	// strand it holding capacity out of reach of settleQueuedStops and the
	// intent-stop backstop; keep run_intent stopped instead.
	n, err := e.s.store.UpdateAgentDeletion(ctx, e.agentID(), e.claimPred(store.DeletionStateDeleting), set)
	if err != nil {
		e.s.agentLifecycleLog.Error("delete engine: rollback write failed",
			"agent_id", e.agentID(), "code", code, "error", err)
		return e.abandonOutcome()
	}
	if n == 0 {
		return e.lost()
	}
	if e.plan.wasHeld {
		// The store choke point (EnforceDeletionHoldSurvival) kept this row
		// in deletion_state=held and dropped the phase/activity rollback.
		// Do not revert run_intent back to running on a held row.
		e.publishStatus(ctx)
		return deletionOutcome{kind: deletionOutcomeHeld, code: store.DeletionCodeCapturePending, message: msg}
	}
	if keepStoppedIntent {
		if !e.intentRecorded && observedRunningIntent != nil {
			if _, err := e.s.store.RevertRunIntent(ctx, e.agentID(), store.RunIntentRunning, *observedRunningIntent, store.RunIntentStopped); err != nil {
				e.s.agentLifecycleLog.Warn("delete engine: restoring stopped run intent for queued stop failed",
					"agent_id", e.agentID(), "error", err)
			}
		}
	} else {
		restoreIntent := e.priorIntent
		if priorIntent := store.RunIntent(prior.RunIntent); priorIntent.Valid() {
			restoreIntent = priorIntent
		}
		if e.intentRecorded && restoreIntent.Valid() && restoreIntent != store.RunIntentStopped {
			if _, err := e.s.store.RevertRunIntent(ctx, e.agentID(), store.RunIntentStopped, e.intentAt, restoreIntent); err != nil {
				e.s.agentLifecycleLog.Warn("delete engine: restoring the run intent failed",
					"agent_id", e.agentID(), "error", err)
			}
		}
	}
	e.publishStatus(ctx)
	return deletionOutcome{kind: deletionOutcomeFailed, code: code, message: msg}
}

// rollbackKeepsStoppedIntent reports whether a failed delete rolling back on
// the locked row cur (restoring restoredPhase) must keep run_intent stopped
// instead of restoring a pre-delete running intent (ptone/scion#5497).
//
// Evaluated inside UpdateAgentDeletion's Derive callback on the locked row
// cur so the decision is atomic with releasing the delete hold. Fails closed:
// any non-stop_queued row, live restored phase, active launch, non-stop start
// claim, or local lifecycle op returns false so a live or starting agent keeps
// its running intent and capacity slot.
func rollbackKeepsStoppedIntent(s *Server, cur *store.Agent, restoredPhase string) bool {
	if cur == nil || cur.ContainerStatus != containerStatusStopQueued {
		return false
	}
	if restoredPhase != string(state.PhaseStopped) {
		return false
	}
	if cur.LaunchState == store.LaunchStateActive {
		return false
	}
	if cur.StartClaimID != "" && cur.StartClaimKind != store.StartClaimStop {
		return false
	}
	if s != nil && s.lifecycleOps.active(cur.ID) {
		return false
	}
	return true
}

// rollbackPlacement fails the delete for a placement refusal (the claimed
// snapshot's check, the dispatcher's backstop on the first dispatch, or its
// backstop on the delete of the run the broker reported holding,
// retryReportedRunDelete): nothing was deleted, so it rolls back with
// placement_conflict (force does not override it, ptone/scion#4844) and
// restores the prior phase. The outcome carries the refusal, so the answer
// names the specific placement code, as the claim's pre-check does
// (writeDeletionFailureWithRefusal). The refusal is remembered for this
// claim before the rollback publishes, so a joiner on this hub process
// woken by that event already finds it (deletionPlacementRefusals).
func (e *deletionEngine) rollbackPlacement(refusal *RuntimeTargetRefusal) deletionOutcome {
	deletionPlacementRefusals.Store(e.agentID(), deletionPlacementRefusalEntry{claim: e.plan.claim, refusal: refusal})
	out := e.rollback(store.DeletionCodePlacementConflict, refusal.Message)
	if out.kind == deletionOutcomeFailed {
		out.refusal = refusal
	}
	return out
}

// startNotInFlight reports, for the delete rollback, whether no start of cur
// can still bring a container up: the row reads stopping or starting, has no
// active launch and no running intent, and this replica holds no lifecycle
// op for it (replica-local). Under a live claim only the lifecycle-op and
// launch checks do any work: the row reads stopping (the claim wrote it, and
// a start's IfPhase restore cannot overwrite it), and the run intent stays
// stopped (the engine records it before dispatching, and a running intent
// cannot be recorded under the claim since ptone/scion#2550); the starting
// and intent checks are defensive. lifecycleOps is per replica, so a start
// still in flight on another replica passes this check; the rollback then
// writes stopped, and the next heartbeat (or that start's own status write)
// corrects stopped -> running if that start brings a container up.
func startNotInFlight(s *Server, cur *store.Agent) bool {
	switch state.Phase(cur.Phase) {
	case state.PhaseStopping, state.PhaseStarting:
	default:
		return false
	}
	return cur.LaunchState != store.LaunchStateActive &&
		cur.RunIntent != store.RunIntentRunning &&
		!s.lifecycleOps.active(cur.ID)
}

// deleteInDoubtMessage is the in_doubt banner text.
const deleteInDoubtMessage = "teardown may still complete on the broker; retry or force is safe"

// failInDoubt fails the delete with in_doubt without restoring a live phase:
// the hub does not know whether the container still exists. Start stays
// blocked while the intent is outstanding (deleteBlocksStart).
// If the intent completed meanwhile, recheckInDoubt deletes again and its
// outcome is returned instead.
func (e *deletionEngine) failInDoubt() deletionOutcome {
	e.stopRenewal()
	ctx, cancel := context.WithTimeout(e.base, deleteStepTimeout)
	defer cancel()
	now := deleteClock()
	failed := store.DeletionStateFailed
	code := store.DeletionCodeInDoubt
	msg := deleteInDoubtMessage
	n, err := e.s.store.UpdateAgentDeletion(ctx, e.agentID(), e.claimPred(store.DeletionStateDeleting),
		store.DeletionFields{State: &failed, FailedAt: &now, Code: &code, Error: &msg})
	if err != nil {
		e.s.agentLifecycleLog.Error("delete engine: in_doubt write failed",
			"agent_id", e.agentID(), "error", err)
		return e.abandonOutcome()
	}
	if n == 0 {
		return e.lost()
	}
	if e.plan.wasHeld {
		// The store choke point kept this row in deletion_state=held.
		e.publishStatus(ctx)
		return deletionOutcome{kind: deletionOutcomeHeld, code: store.DeletionCodeCapturePending, message: msg}
	}
	if h := inDoubtWrittenHook; h != nil {
		h(e.agentID())
	}
	if out, ok := e.recheckInDoubt(); ok {
		// No in_doubt status: watchers see the re-claim's delete instead.
		return out
	}
	pctx, pcancel := context.WithTimeout(e.base, deleteStepTimeout)
	defer pcancel()
	e.publishStatus(pctx)
	return deletionOutcome{kind: deletionOutcomeFailed, code: code, message: msg}
}

// failFinalizing records a failure after teardown (revoke_failed,
// finalize_failed). The row stays finalizing, with lease_at = now so it reads
// failed at once and never expires from view; only a retry or force lifts it.
func (e *deletionEngine) failFinalizing(code, msg string) deletionOutcome {
	e.stopRenewal()
	ctx, cancel := context.WithTimeout(e.base, deleteStepTimeout)
	defer cancel()
	now := deleteClock()
	n, err := e.s.store.UpdateAgentDeletion(ctx, e.agentID(), e.claimPred(store.DeletionStateFinalizing),
		store.DeletionFields{LeaseAt: &now, FailedAt: &now, Code: &code, Error: &msg})
	if err != nil {
		e.s.agentLifecycleLog.Error("delete engine: failure write failed",
			"agent_id", e.agentID(), "code", code, "error", err)
		return e.abandonOutcome()
	}
	if n == 0 {
		return e.lost()
	}
	e.publishStatus(ctx)
	return deletionOutcome{kind: deletionOutcomeFailed, code: code, message: msg}
}

// revoke revokes every credential for the agent, each attempt with its own
// budget.
func (e *deletionEngine) revoke() error {
	var err error
	for attempt := 0; attempt < deleteRevokeAttempts; attempt++ {
		ctx, cancel := e.step(deleteStepTimeout)
		err = revokeAgentCredentials(ctx, e.s.store, e.agentID(), agentCredentialRevokeReasonDeleted)
		cancel()
		if err == nil || e.isLost() {
			return err
		}
	}
	return err
}

// finish removes the agent: soft (a predicate write that sets DeletedAt) or
// hard (publish deleted, then DeleteAgent). R1: the soft finish publishes only
// deleted, never a stopped status. ok=false means the engine is done.
func (e *deletionEngine) finish() (deletionOutcome, bool) {
	s := e.s
	agent := e.plan.snapshot
	pred := e.claimPred(store.DeletionStateFinalizing)
	pred.DeletedAtNull = true

	if e.plan.req.Soft {
		ctx, cancel := e.step(deleteStepTimeout)
		defer cancel()
		now := time.Now()
		stopped := string(state.PhaseStopped)
		none := store.DeletionStateNone
		empty := ""
		// The soft finish clears the whole marker (the claim epoch is kept),
		// so a restored agent carries no stale banner.
		zeroRetry := 0
		set := store.DeletionFields{
			State: &none, Phase: &stopped, DeletedAt: &now,
			Code: &empty, Error: &empty, Prior: &empty, Request: &empty,
			RetryCount: &zeroRetry, ClearNextRetryAt: true,
			ClearLeaseAt: true, ClearStartedAt: true, ClearFailedAt: true,
		}
		if r := e.retriedRun; r != nil {
			// The dispatch deleted the run the broker held, not the one
			// the row recorded (ptone/scion#5016): record that run, with
			// the recorded one among the previous runs, so the retained
			// files purge names the broker's run first and the recorded
			// one after it, whichever the run-owner record assigns the
			// files to. Only a plain delete is soft, and its retry
			// deletes one of the previous runs, so the list stays within
			// store.MaxPreviousRunIDs. A lease-expired re-claim of a
			// finalizing row skips the dispatch and keeps the row's runs.
			runID := r.runID
			prev := slices.Clone(r.previous)
			if prev == nil {
				prev = []string{}
			}
			set.SoftFinishRunID = &runID
			set.SoftFinishPreviousRunIDs = &prev
		}
		e.stopRenewal()
		n, err := s.finalizeAgentDeletion(ctx, agent.ID, pred, store.DeletionFinalizeSoft, set)
		if err != nil {
			if e.isLost() {
				return e.lost(), false
			}
			s.agentLifecycleLog.Error("delete engine: soft finish failed", "agent_id", agent.ID, "error", err)
			return e.failFinalizing(store.DeletionCodeFinalizeFailed, "Failed to finalize agent delete: "+err.Error()), false
		}
		if n == 0 {
			return e.lost(), false
		}
		e.finished = true
		e.tailStep("publish deleted", func() { s.events.PublishAgentDeleted(e.base, agent.ID, agent.ProjectID) })
		return deletionOutcome{}, true
	}

	// Hard delete: publish deleted BEFORE removing the record (the documented
	// order), then delete, retried once. Post-commit external (GCP) cleanup of
	// agent-scope secrets runs structurally inside finalizeAgentDeletion.
	e.stopRenewal()
	s.events.PublishAgentDeleted(e.base, agent.ID, agent.ProjectID)
	var err error
	for attempt := 0; attempt < 2; attempt++ {
		ctx, cancel := e.step(deleteStepTimeout)
		var n int
		n, err = s.finalizeAgentDeletion(ctx, agent.ID, pred, store.DeletionFinalizeHard, store.DeletionFields{})
		cancel()
		if err == nil {
			if n == 1 || e.rowGone() {
				e.finished = true
				return deletionOutcome{}, true
			}
			return e.lost(), false
		}
		if e.isLost() {
			return e.lost(), false
		}
	}
	s.agentLifecycleLog.Error("delete engine: hard delete failed", "agent_id", agent.ID, "error", err)
	return e.failFinalizing(store.DeletionCodeFinalizeFailed, "Failed to finalize agent delete: "+err.Error()), false
}

// rowGone reports whether the agent row no longer exists (a concurrent
// hard delete got there first).
func (e *deletionEngine) rowGone() bool {
	ctx, cancel := e.step(deleteShortStep)
	defer cancel()
	_, err := e.s.store.GetAgent(ctx, e.agentID())
	return errors.Is(err, store.ErrNotFound)
}

// agentDeletionFinalizeSeam is a test seam. It runs inside the finalize
// transaction (soft and hard, including the hard delete of an incomplete
// create), with a transaction-scoped store, before the Server's lifecycle
// finalize (agentFinalizeHook). A non-nil error rolls the finalize back, and
// the engine fails with finalize_failed. Production code leaves it a no-op.
var agentDeletionFinalizeSeam store.DeletionFinalizeHook = func(context.Context, store.Store, *store.Agent, store.DeletionFinalizeMode) error {
	return nil
}

// finalizeAgentDeletion is the delete engine's single terminal write: one
// store transaction that re-checks the claim, applies the soft or hard
// delete, and runs s.agentFinalizeHook before commit (the
// agentDeletionFinalizeSeam var first, then the Server's lifecycle finalize,
// agent_lifecycle_tx.go).
func (s *Server) finalizeAgentDeletion(ctx context.Context, agentID string, pred store.DeletionPredicate, mode store.DeletionFinalizeMode, set store.DeletionFields) (int, error) {
	run := func(txCtx context.Context) (int, error) {
		return s.store.FinalizeAgentDeletion(txCtx, agentID, pred, mode, set, s.agentFinalizeHook)
	}
	if mode == store.DeletionFinalizeHard {
		return s.withAgentSecretCleanup(ctx, agentID, run)
	}
	var withdrawnCmds []*store.CommandRequest
	txCtx := store.WithWithdrawnCommandRequestsCollector(ctx, &withdrawnCmds)
	n, err := run(txCtx)
	if err == nil && n > 0 && len(withdrawnCmds) > 0 {
		s.emitPostCommitDeletedAgentCommandRequests(ctx, withdrawnCmds)
	}
	return n, err
}

// --- Request side (design §2.4) ---

// agentDeleteAcceptedResponse is the 202 body.
type agentDeleteAcceptedResponse struct {
	AgentID  string              `json:"agentId"`
	Deletion *store.DeletionInfo `json:"deletion"`
}

// deleteSyncWaitFor returns the sync wait for r: deleteSyncWait, lowered
// (never raised) by "Prefer: wait=N" (seconds).
func deleteSyncWaitFor(r *http.Request) time.Duration {
	wait := deleteSyncWait
	for _, pref := range r.Header.Values("Prefer") {
		for _, part := range strings.Split(pref, ",") {
			k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
			if !ok || !strings.EqualFold(strings.TrimSpace(k), "wait") {
				continue
			}
			n, err := strconv.Atoi(strings.TrimSpace(v))
			if err != nil || n < 0 {
				continue
			}
			if d := time.Duration(n) * time.Second; d < wait {
				wait = d
			}
		}
	}
	return wait
}

// writeDeletionFailure writes the HTTP answer for a failed delete: 409 for a
// broker conflict, a retryable 503 when the broker does not have the agent's
// runtime available, 502 otherwise (today's codes on the fast path).
// retryAfter is the 503's Retry-After; "" means defaultBrokerRuntimeRetryAfter.
//
// The status, the API error code and Retry-After are the same for every
// caller. The deletion code and the failure message (often broker or store
// error text) are detail for platform admins only (ptone/scion#3122): for
// any other caller (isAdmin false) the body carries a generic message and
// no deletionCode.
func writeDeletionFailure(w http.ResponseWriter, agentID, code, message, retryAfter string, isAdmin bool) {
	writeDeletionFailureWithRefusal(w, agentID, code, message, retryAfter, nil, isAdmin)
}

// writeDeletionFailureWithRefusal is writeDeletionFailure for a failure that
// may carry a placement refusal (deletionOutcome.refusal, or the joiner's
// remembered one). A conflict with a refusal answers as the claim's
// pre-check does: the refusal's status (409), code, guidance message and
// details, to every caller, as every other placement refusal is written
// (writeRuntimeTargetRefusal); details also carry agentId, and
// deletionCode for platform admins only. Any other failure is
// writeDeletionFailure's answer.
func writeDeletionFailureWithRefusal(w http.ResponseWriter, agentID, code, message, retryAfter string, refusal *RuntimeTargetRefusal, isAdmin bool) {
	if refusal != nil && (code == store.DeletionCodePlacementConflict || code == store.DeletionCodeConflict) {
		slog.Warn("agent delete failed", "agent_id", agentID, "deletion_code", code,
			"placement_code", refusal.Code, "message", refusal.Message)
		details := map[string]interface{}{}
		for k, v := range refusal.Details {
			details[k] = v
		}
		details["agentId"] = agentID
		if isAdmin {
			details["deletionCode"] = code
		}
		writeError(w, refusal.Status, refusal.Code, refusal.Message, details)
		return
	}
	// The operator log keeps the full failure for every caller; writeError
	// below logs only the message the caller receives.
	slog.Warn("agent delete failed", "agent_id", agentID, "deletion_code", code,
		"message", message, "body_redacted", !isAdmin)
	details := map[string]interface{}{"agentId": agentID}
	if isAdmin {
		if message == "" {
			message = "agent delete failed (" + code + ")"
		}
		details["deletionCode"] = code
	} else {
		message = genericDeleteFailedMessage
	}
	if code == store.DeletionCodeConflict || code == store.DeletionCodePlacementConflict {
		writeError(w, http.StatusConflict, ErrCodeConflict, message, details)
		return
	}
	if code == store.DeletionCodeRuntimeUnavailable {
		if retryAfter == "" {
			retryAfter = defaultBrokerRuntimeRetryAfter
		}
		w.Header().Set("Retry-After", retryAfter)
		writeError(w, http.StatusServiceUnavailable, brokerCodeRuntimeUnavailable, message, details)
		return
	}
	writeError(w, http.StatusBadGateway, ErrCodeRuntimeError, message, details)
}

// writeDeleteAccepted writes 202 with the agent's current deletion view,
// redacted for callers who are not platform admins (preserving held
// capture_pending code/summary for project owners/admins and holders of
// project.trajectory.force_delete).
func (s *Server) writeDeleteAccepted(w http.ResponseWriter, reqCtx context.Context, agentID string, isAdmin bool) {
	var view *store.DeletionInfo
	ctx, cancel := context.WithTimeout(context.Background(), deleteShortStep)
	defer cancel()
	if row, err := s.store.GetAgent(ctx, agentID); err == nil {
		view = s.agentDeletionViewForCaller(reqCtx, row, time.Now(), isAdmin)
	}
	writeJSON(w, http.StatusAccepted, agentDeleteAcceptedResponse{AgentID: agentID, Deletion: view})
}

// joinAgentDeletion waits for a delete owned by another request (or by an
// engine that reported lost) and writes its outcome (design §2.4). It
// subscribes first, then re-reads the row on every wake-up and on a 1s poll;
// events are only a wake-up signal, the row decides:
//   - row gone, or DeletedAt set → 204;
//   - failed (or lease expired) at a claim >= observedClaim → the answer for
//     the code the view shows: 409 for a conflict, a retryable 503 with
//     Retry-After for runtime_unavailable, 502 otherwise;
//   - deadline → 202.
//
// isAdmin is callerSeesDeletionDetail for the request, evaluated once by
// the caller; it decides whether the failure body and the 202 body carry
// the deletion detail.
func (s *Server) joinAgentDeletion(w http.ResponseWriter, r *http.Request, agentID string, observedClaim int64, deadline time.Time, isAdmin bool) {
	evCh, unsub := s.events.Subscribe("agent."+agentID+".deleted", "agent."+agentID+".status")
	defer unsub()

	ticker := time.NewTicker(deleteJoinPollInterval)
	defer ticker.Stop()
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()

	for first := true; ; first = false {
		if s.resolveJoinFromRow(w, r.Context(), agentID, observedClaim, isAdmin) {
			return
		}
		if first && joinAgentDeletionHook != nil {
			joinAgentDeletionHook(agentID)
		}
		select {
		case _, ok := <-evCh:
			if !ok {
				evCh = nil // closed: keep polling
			}
		case <-ticker.C:
		case <-timer.C:
			if s.resolveJoinFromRow(w, r.Context(), agentID, observedClaim, isAdmin) {
				return
			}
			s.writeDeleteAccepted(w, r.Context(), agentID, isAdmin)
			return
		case <-r.Context().Done():
			return
		}
	}
}

// joinAgentDeletionHook, when set by a test, runs once per join after the
// joiner has subscribed and its first re-read left the outcome undecided.
var joinAgentDeletionHook func(agentID string)

// resolveJoinFromRow reads the row and, when it decides the outcome, writes
// the response and returns true.
func (s *Server) resolveJoinFromRow(w http.ResponseWriter, ctx context.Context, agentID string, observedClaim int64, isAdmin bool) bool {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), deleteShortStep)
	defer cancel()
	row, err := s.store.GetAgent(rctx, agentID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			w.WriteHeader(http.StatusNoContent)
			return true
		}
		return false // transient: try again on the next tick
	}
	if !row.DeletedAt.IsZero() {
		w.WriteHeader(http.StatusNoContent)
		return true
	}
	if row.DeletionClaim < observedClaim {
		return false
	}
	now := time.Now()
	if row.DeletionActive(now) {
		return false
	}
	if row.DeletionState == store.DeletionStateHeld {
		s.writeDeleteAccepted(w, ctx, agentID, isAdmin)
		return true
	}
	if code := row.DeletionEffectiveCode(now); code != "" {
		writeDeletionFailureWithRefusal(w, agentID, code, row.DeletionError, deletionRetryAfterFor(agentID, row.DeletionClaim),
			deletionPlacementRefusalFor(agentID, row.DeletionClaim), isAdmin)
		return true
	}
	if row.DeletionState == store.DeletionStateNone && row.DeletionClaim >= observedClaim {
		// The marker was cleared after a failure (a successful start or stop
		// clears it): the delete did not complete.
		writeDeletionFailure(w, agentID, store.DeletionCodeRuntimeError, "agent delete did not complete", "", isAdmin)
		return true
	}
	return false
}
