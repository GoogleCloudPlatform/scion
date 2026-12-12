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
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// startDispatchRollbackTimeout bounds startDispatch.rollback's store writes,
// which run detached from the caller's (possibly canceled) context.
const startDispatchRollbackTimeout = 5 * time.Second

// startDispatch is a start-type dispatch's hold on its agent's
// max_agents_per_broker slot, returned by beginStartDispatch.
type startDispatch struct {
	s     *Server
	agent *store.Agent
	// priorPhase is the agent's phase when beginStartDispatch was called.
	priorPhase string
	// priorActivity is the agent's stored activity when beginStartDispatch
	// was called, so rollback restores a retained suspend activity cleared by
	// the PhaseStarting write.
	priorActivity string
	// priorRestingPhase is the agent's effective resting phase
	// (store.EffectiveRestingPhase) when beginStartDispatch was called: the
	// remembered phase for an error row that remembers the phase a failed
	// asynchronous start began from, else priorPhase. An asynchronous start
	// records it as its launch's prior phase, so the memory carries forward
	// across repeated failures (ptone/scion#4669). rollback restores
	// priorPhase, the stored phase, not this.
	priorRestingPhase string
	// reserved reports whether beginStartDispatch created the broker
	// reservation (as opposed to finding one the agent already held).
	reserved bool
	// projectReserved reports the same for the max_agents_per_project
	// reservation (ptone/scion#6033).
	projectReserved bool
	// marked reports whether beginStartDispatch wrote PhaseStarting.
	marked bool
	// startingWrittenAt records the UTC timestamp immediately before
	// beginStartDispatch wrote PhaseStarting, scoping pre-beginRun ready-hold
	// rebinding to messages held during this start window.
	startingWrittenAt time.Time
	// settled is set once rollback or settle has run.
	settled bool
	// unconfirmed is set by keepForUnknownOutcome: the rollback is the
	// rollback of a start whose outcome is unknown (WP1 r4 N3).
	unconfirmed bool
}

// errStartingWrite marks beginStartDispatch's failure to write PhaseStarting,
// as opposed to a quota reservation error. When the stored phase no longer
// matches the caller's agent.Phase it also wraps store.ErrPhaseMismatch (a
// store.ErrVersionConflict, answered 409 over HTTP).
var errStartingWrite = errors.New("record starting phase before dispatch")

// beginStartDispatch prepares a start-type dispatch (start, restart, resume,
// DM wake) of agent so that its max_agents_per_broker reservation is held for
// the whole dispatch leg (ptone/scion#2014). Contract:
//
//  1. It reserves agent's broker slot with the cap check
//     (checkAndReserveBrokerQuota; idempotent, so an agent that already holds
//     a reservation keeps it, however old), then its project slot the same
//     way (checkAndReserveProjectQuota, ptone/scion#6033). On a reservation
//     error it returns that error (store.ErrQuotaExceeded,
//     ErrQuotaLockContention, ...) and changes nothing: a broker reservation
//     this call created is released when the project reserve fails. In that
//     short window the broker slot is held, so a concurrent start on the
//     same broker can be refused at its cap.
//  2. If agent.Phase (the caller's copy) is not counted toward the cap
//     (isBrokerQuotaCountedPhase: stopped, suspended, error), it writes
//     PhaseStarting with UpdateAgentStatus conditional on the stored phase
//     still being agent.Phase (IfPhase), so the quota reconcile
//     (ReconcileStaleBrokerQuotaReservations) sees a counted phase for as
//     long as the dispatch runs and does not release the slot, whatever the
//     reservation's age. The write does not go through
//     reconcileBrokerQuotaAfterPhaseWrite, which would reserve a second time.
//     An agent already in a counted phase is left as it is. If the write
//     fails, including when the stored phase has moved on from the caller's
//     stale copy (store.ErrPhaseMismatch), a reservation this call created is
//     released, nothing is dispatched, and an error wrapping
//     errStartingWrite is returned. If the mismatch is because a delete now
//     holds the row (or soft-deleted it), the error also wraps
//     store.ErrDeleteInProgress, so callers answer delete_in_progress
//     (deleteClaimedDuringDispatch) as for a refused running intent. A claim
//     on the unchanged row is not a mismatch: the store's delete guard drops
//     the phase, and the caller's running-intent write is then refused
//     (delete_in_progress). marked (wroteStarting) therefore records an
//     attempted write, not an applied one.
//  3. It does NOT change agent.Phase in memory. DispatchAgentStart reads its
//     revoke-on-failure decision (isConfirmedNonRunningPhase) from the
//     in-memory phase, so that decision stays the one the pre-dispatch phase
//     gives. Contrast reincarnate_worker.go, which persists and passes
//     "starting" and so gives up revoke-on-failure.
//
// The caller then dispatches and must, exactly once, either call rollback on
// a dispatch failure (or any early return after this call), or call settle
// once the dispatch has succeeded or the caller has recorded its own failure
// state. Further:
//
//   - The caller's final write must move the row off PhaseStarting. When
//     wroteStarting reports true it should use
//     AgentStatusUpdate.ClearTerminalRemnants (or, for a full-row write,
//     clear the message, stalled marker and exit fields in memory): the
//     store's stopped/error -> running clear no longer fires once the row
//     reads starting.
//   - Clear while the lifecycle op is still held and before the new
//     generation can post its own status: the wake clears on its
//     post-dispatch starting write, before the readiness wait. HTTP start
//     and restart clear on their final write; a status the new container
//     posts between the broker's reply and that write is cleared too (a
//     narrow residual window, accepted).
//   - settle only marks the handle. If the final write fails, the row stays
//     starting with the reservation held, and only a heartbeat corrects it.
//   - A restart re-asserts its reservation twice, without the cap check: the
//     dying container's own status report (phase stopped, through the agent
//     status endpoint, not the heartbeat) releases the slot while the stop
//     leg runs, and the guard below does not cover that path. It calls
//     reassertReservation after the stop leg, and reassertBrokerReservation
//     again after its final write, for a report (a late POST, or a
//     heartbeat on another replica) that lands during the start leg. A
//     report after the final write heals itself: the next running heartbeat
//     re-reserves on stopped -> running (best-effort, with the cap check; at
//     the cap the hourly backfill records it).
//   - rollback restores priorPhase with one conditional write (IfPhase
//     starting), so a phase written meanwhile (a heartbeat from another
//     replica, a launch reaper) is kept. Under a live delete claim the
//     restore is dropped by the store's delete guard; the claim moved the
//     row to stopping, and the delete engine's rollback restores stopped for
//     a prior of starting with no start in flight.
//   - rollback releases the reservation conditionally when this call created
//     it: for pre-claim callers (claimID == ""), guarded on ExpectedRunID +
//     NoStartKindClaim + NotCounted when phase restoration succeeded; for
//     in-claim callers (claimID != ""), guarded on ExpectedRunID +
//     ExpectedClaimID + NotCountedPhase when d.marked and phase restoration
//     succeeded (evaluating the fresh locked DB row's phase while still
//     releasing immediately if the local fence was lost), or ExpectedRunID +
//     ExpectedClaimID + OnlyIfDeleteHeld (evaluated atomically on the locked
//     row) for delete-held PhaseStopping rows. Unmarked (!d.marked) or
//     non-delete-held unrestored (!phaseRestored) in-claim rollbacks never
//     release in-claim.
//
// The caller must hold a lifecycle op (beginLifecycleOp) for agent from
// before this call until its final status write, or until rollback.
// heartbeatPhaseGuarded uses it to keep a heartbeat that reports the old,
// exited container (stopped, suspended or error) from overwriting
// PhaseStarting and releasing the slot mid-dispatch. That guard is a
// best-effort hint on this replica only: the age gate in the reconcile
// (reconcileMinReservationAge) is the backstop.
func (s *Server) beginStartDispatch(ctx context.Context, agent *store.Agent) (*startDispatch, error) {
	needsStarting := !isBrokerQuotaCountedPhase(agent.Phase) ||
		(agent.Phase == string(state.PhaseRunning) && agent.ContainerStatus == "created" && agent.LastSeen.IsZero())
	reserved, err := s.checkAndReserveBrokerQuota(ctx, agent)
	if err != nil {
		return nil, err
	}
	projectReserved, err := s.checkAndReserveProjectQuota(ctx, agent)
	if err != nil {
		// Uniform locked-row rule (ptone/scion#2028 R2/R4): never decide quota
		// release from a stale in-memory snapshot. Pre-claim callers use
		// NoStartKindClaim+NotCounted; in-claim callers use ExpectedClaimID +
		// NotCountedPhase so the store evaluates the fresh locked DB row's
		// phase (protecting against racing PhaseRunning heartbeats while still
		// releasing immediately if the local fence was lost and run.finish()
		// skips ReleaseAgentStart).
		if reserved {
			rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), startDispatchRollbackTimeout)
			countPreDispatch := !s.launchCommitQuotaAllowed(rctx)
			cond := store.AgentReleaseCond{
				ExpectedRunID:      agent.RunID,
				NoStartKindClaim:   true,
				NotCounted:         true,
				LegacyRunningGrace: legacyRunningCreatedGrace,
				CountPreDispatch:   countPreDispatch,
			}
			if claimID := startClaimIDFromContext(ctx); claimID != "" {
				cond = store.AgentReleaseCond{
					ExpectedRunID:      agent.RunID,
					ExpectedClaimID:    claimID,
					NotCountedPhase:    true,
					LegacyRunningGrace: legacyRunningCreatedGrace,
					CountPreDispatch:   countPreDispatch,
				}
			}
			_, _ = s.releaseBrokerQuotaIf(rctx, agent, cond)
			cancel()
		}
		return nil, err
	}
	d := &startDispatch{
		s:                 s,
		agent:             agent,
		priorPhase:        agent.Phase,
		priorActivity:     agent.Activity,
		priorRestingPhase: store.EffectiveRestingPhase(agent),
		reserved:          reserved,
		projectReserved:   projectReserved,
	}
	if needsStarting {
		d.startingWrittenAt = time.Now().UTC()
		if err := s.store.UpdateAgentStatus(ctx, agent.ID, store.AgentStatusUpdate{
			Phase:            string(state.PhaseStarting),
			IfPhase:          agent.Phase,
			PreserveLastSeen: true,
		}); err != nil {
			// Uniform locked-row rule (ptone/scion#2028 R2/R4, ptone/scion#11358):
			// when running under a held start claim (claimID != ""):
			//  - Delete-held PhaseStopping rows (deleteHeld || ErrDeleteInProgress)
			//    release via ExpectedClaimID + OnlyIfDeleteHeld so the store
			//    re-verifies on the locked row that a delete still holds (or
			//    soft-deleted) the row before releasing without NotCountedPhase.
			//  - Non-delete ErrPhaseMismatch (#4853) skips in-claim release and
			//    leaves StartClaimUnconfirmed for the reaper.
			//  - All other errors (lost fence context.Canceled, transient DB
			//    errors) release via ExpectedClaimID + NotCountedPhase so the
			//    store checks the fresh locked DB row's phase (keeping slots if
			//    a PhaseRunning heartbeat landed while still freeing slots
			//    immediately when r.isLost() skips ReleaseAgentStart).
			deleteHeld := errors.Is(err, store.ErrPhaseMismatch) && s.deleteHoldsRow(ctx, agent.ID)
			claimID := startClaimIDFromContext(ctx)
			canRelease := true
			cond := store.AgentReleaseCond{
				ExpectedRunID:    agent.RunID,
				NoStartKindClaim: true,
				NotCounted:       true,
			}
			if claimID != "" {
				if deleteHeld || errors.Is(err, store.ErrDeleteInProgress) {
					cond = store.AgentReleaseCond{
						ExpectedRunID:    agent.RunID,
						ExpectedClaimID:  claimID,
						OnlyIfDeleteHeld: true,
					}
				} else if errors.Is(err, store.ErrPhaseMismatch) {
					canRelease = false
				} else {
					cond = store.AgentReleaseCond{
						ExpectedRunID:   agent.RunID,
						ExpectedClaimID: claimID,
						NotCountedPhase: true,
					}
				}
			} else if deleteHeld || errors.Is(err, store.ErrDeleteInProgress) {
				// Pre-claim caller (e.g. beginStartDispatch / POST /restart)
				// hitting a delete-claimed PhaseStopping row: replace NotCounted
				// with OnlyIfDeleteHeld so the newly created slot is released
				// immediately only if a delete still holds (or soft-deleted) the
				// locked row, while ExpectedRunID + NoStartKindClaim still guard
				// against racing starts.
				cond.NotCounted = false
				cond.OnlyIfDeleteHeld = true
			}
			if canRelease && (reserved || projectReserved) {
				rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), startDispatchRollbackTimeout)
				if cond.NotCounted || cond.NotCountedPhase {
					cond.LegacyRunningGrace = legacyRunningCreatedGrace
					cond.CountPreDispatch = !s.launchCommitQuotaAllowed(rctx)
				}
				if reserved {
					_, _ = s.releaseBrokerQuotaIf(rctx, agent, cond)
				}
				if projectReserved {
					_, _ = s.releaseProjectQuotaIf(rctx, agent, cond)
				}
				cancel()
			}
			if deleteHeld {
				// A delete claimed the row after it moved on from the
				// caller's copy (a claim on an active row moves it to
				// stopping): answer as #2415's running-intent refusal does
				// (delete_in_progress). A claim on the unchanged row never
				// gets here; see the contract, item 2.
				return nil, fmt.Errorf("%w: %w: %w", errStartingWrite, store.ErrDeleteInProgress, err)
			}
			return nil, fmt.Errorf("%w: %w", errStartingWrite, err)
		}
		d.marked = true
	}
	// §4 start double-check: after PhaseStarting is persisted, check whether
	// an active workspace migration claim holds the project. If so, roll back
	// PhaseStarting and the quota reservations so the start aborts cleanly.
	// Wrapping in errStartingWrite ensures reserveStartCapacity passes the
	// error through (instead of wrapping it as a quota error) so HTTP handlers
	// answer 409 workspace_migration_in_progress.
	if err := s.checkWorkspaceMigrationClaim(ctx, agent.ProjectID); err != nil {
		d.rollback(ctx)
		return nil, fmt.Errorf("%w: %w", errStartingWrite, err)
	}
	if err := s.refreshAgentWorkspaceForDispatch(ctx, agent); err != nil {
		d.rollback(ctx)
		return nil, fmt.Errorf("%w: %w", errStartingWrite, err)
	}
	return d, nil
}

// refreshAgentWorkspaceForDispatch re-reads the stored agent row after the
// start/create claim or PhaseStarting write has fenced out new workspace
// migrations and checkWorkspaceMigrationClaim has passed. If the stored
// state_version advanced since the caller loaded agent (for example because
// CommitProjectWorkspaceMigration committed and released its claim in between),
// it refreshes agent.AppliedConfig.{Workspace, Branch, GitClone} from the
// stored row so broker dispatch never combines a post-migration project mode
// with pre-migration workspace fields.
func (s *Server) refreshAgentWorkspaceForDispatch(ctx context.Context, agent *store.Agent) error {
	if s == nil || s.store == nil || agent == nil || agent.ID == "" {
		return nil
	}
	fresh, err := s.store.GetAgent(ctx, agent.ID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		return err
	}
	if fresh.StateVersion == agent.StateVersion {
		return nil
	}
	if fresh.AppliedConfig == nil {
		if agent.AppliedConfig != nil {
			agent.AppliedConfig.Workspace = ""
			agent.AppliedConfig.Branch = ""
			agent.AppliedConfig.GitClone = nil
		}
		return nil
	}
	if agent.AppliedConfig == nil {
		agent.AppliedConfig = &store.AgentAppliedConfig{}
	}
	agent.AppliedConfig.Workspace = fresh.AppliedConfig.Workspace
	agent.AppliedConfig.Branch = fresh.AppliedConfig.Branch
	if fresh.AppliedConfig.GitClone != nil {
		gc := *fresh.AppliedConfig.GitClone
		if fresh.AppliedConfig.GitClone.Depth != nil {
			d := *fresh.AppliedConfig.GitClone.Depth
			gc.Depth = &d
		}
		if len(fresh.AppliedConfig.GitClone.SparsePaths) > 0 {
			gc.SparsePaths = append([]string(nil), fresh.AppliedConfig.GitClone.SparsePaths...)
		}
		agent.AppliedConfig.GitClone = &gc
	} else {
		agent.AppliedConfig.GitClone = nil
	}
	return nil
}

// beginStartDispatchHTTP is beginStartDispatch for HTTP handlers. On false
// it has already written the error response: a reservation error with the
// shape reserveQuotaHTTP uses (429 at the cap), otherwise the store error
// (409 when the stored phase moved on).
func (s *Server) beginStartDispatchHTTP(ctx context.Context, w http.ResponseWriter, agent *store.Agent) (*startDispatch, bool) {
	d, err := s.beginStartDispatch(ctx, agent)
	if err == nil {
		return d, true
	}
	if refusal := deleteClaimedDuringDispatch(err, agent.ID); refusal != nil {
		refusal.write(w)
		return nil, false
	}
	if errors.Is(err, errStartingWrite) || errors.Is(err, store.ErrWorkspaceMigrationInProgress) {
		writeErrorFromErr(w, err, "")
	} else {
		writeQuotaReserveError(w, store.LimitMaxAgentsPerBroker, err)
	}
	return nil, false
}

// deleteHoldsRow reports whether agentID's row is soft-deleted or held by a
// live delete claim. A read error reports false.
func (s *Server) deleteHoldsRow(ctx context.Context, agentID string) bool {
	cur, err := s.store.GetAgent(ctx, agentID)
	if err != nil {
		return false
	}
	return !cur.DeletedAt.IsZero() || cur.DeletionHoldsRow(time.Now())
}

// rollback undoes beginStartDispatch after a failed dispatch or an early
// return: if this dispatch wrote PhaseStarting it restores the prior phase,
// in one write conditional on the row still reading PhaseStarting, and it
// releases the broker and project reservations beginStartDispatch created. Runs detached from
// ctx's cancellation. Only the first rollback or settle on d has any effect.
func (d *startDispatch) rollback(ctx context.Context) {
	if d == nil || d.settled {
		return
	}
	d.settled = true
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), startDispatchRollbackTimeout)
	defer cancel()
	claimID := startClaimIDFromContext(ctx)
	phaseRestored := true
	phaseMismatched := false
	if d.marked {
		rctx := ctx
		if d.unconfirmed {
			rctx = lifecycleStartUnconfirmed(ctx) // WP1 r4 N3: no event, counted
		}
		// Restore lets the prior phase be halted, which no other write
		// may store directly (ptone/scion#4853), and restores any retained
		// suspend activity that the PhaseStarting write cleared.
		su := store.AgentStatusUpdate{
			Phase:            d.priorPhase,
			IfPhase:          string(state.PhaseStarting),
			Restore:          true,
			PreserveLastSeen: true,
		}
		if (d.priorPhase == string(state.PhaseSuspended) && state.Activity(d.priorActivity).IsRetainedOnSuspend()) ||
			((d.priorPhase == string(state.PhaseStopped) || d.priorPhase == string(state.PhaseHalted)) &&
				state.Activity(d.priorActivity).IsRetainedOnStop()) {
			su.Activity = d.priorActivity
		}
		err := d.s.store.UpdateAgentStatus(rctx, d.agent.ID, su)
		if errors.Is(err, store.ErrPhaseMismatch) {
			// The row already moved off PhaseStarting (for example, a fast
			// racing start wrote PhaseRunning): skip quota release unless we
			// still hold the exclusive start claim and a delete took the row
			// (ptone/scion#2028 F4).
			phaseRestored = false
			phaseMismatched = true
		} else if err != nil {
			phaseRestored = false
			d.s.agentLifecycleLog.Warn("start dispatch: failed to restore prior phase after failed dispatch",
				"agent_id", d.agent.ID, "prior_phase", d.priorPhase, "error", err)
		} else if !heldMessageTargetPhaseEligible(d.priorPhase) {
			d.s.expireHeldMessagesForAgent(rctx, d.agent.ID, holdFailReasonAgentStopped)
		}
	}
	// Uniform locked-row rule (ptone/scion#2028 R2/R3/R4, ptone/scion#11358):
	//  - Pre-claim (claimID == ""): release via NoStartKindClaim+NotCounted when
	//    phaseRestored is true.
	//  - In-claim (claimID != ""): on ErrPhaseMismatch (inClaimDeleteRelease),
	//    release via ExpectedClaimID + OnlyIfDeleteHeld so the store atomically
	//    verifies on the locked row that a delete still holds (or soft-deleted)
	//    the row without an unlocked GetAgent TOCTOU; on confirmed atomic
	//    Restore (d.marked && phaseRestored), release via ExpectedClaimID +
	//    NotCountedPhase so the store checks the fresh locked DB row's phase
	//    (protecting against a PhaseRunning heartbeat landing after Restore
	//    while still freeing slots immediately when r.isLost() skips
	//    ReleaseAgentStart). Unmarked (!d.marked) or non-delete-held unrestored
	//    (!phaseRestored) in-claim rollbacks never release in-claim.
	inClaimDeleteRelease := claimID != "" && d.marked && phaseMismatched
	canRelease := (phaseRestored && (claimID == "" || d.marked)) || inClaimDeleteRelease
	if canRelease && (d.reserved || d.projectReserved) {
		cond := store.AgentReleaseCond{
			ExpectedRunID:    d.agent.RunID,
			NoStartKindClaim: true,
			NotCounted:       true,
		}
		if claimID != "" {
			cond = store.AgentReleaseCond{
				ExpectedRunID:    d.agent.RunID,
				ExpectedClaimID:  claimID,
				OnlyIfDeleteHeld: inClaimDeleteRelease,
				NotCountedPhase:  !inClaimDeleteRelease,
			}
		}
		if cond.NotCounted || cond.NotCountedPhase {
			cond.LegacyRunningGrace = legacyRunningCreatedGrace
			cond.CountPreDispatch = !d.s.launchCommitQuotaAllowed(ctx)
		}
		if d.reserved {
			_, _ = d.s.releaseBrokerQuotaIf(ctx, d.agent, cond)
		}
		if d.projectReserved {
			_, _ = d.s.releaseProjectQuotaIf(ctx, d.agent, cond)
		}
	}
}

// reassertReservation re-records the agent's broker and project
// reservations, without the cap check, if it no longer holds them
// (reassertBrokerReservation, reassertProjectReservation). A restart
// calls it after its stop leg: the dying container's own status report
// (phase stopped) can release the slot while the stop leg runs, on any
// replica. A reservation re-created here belongs to this dispatch from then
// on: rollback releases it, and on success it stays held.
func (d *startDispatch) reassertReservation(ctx context.Context) {
	if d == nil {
		return
	}
	if d.s.reassertBrokerReservation(ctx, d.agent) {
		d.reserved = true
	}
	if d.s.reassertProjectReservation(ctx, d.agent, backstopSiteRestart) != "" {
		d.projectReserved = true
	}
}

// wroteStarting reports whether beginStartDispatch attempted the
// PhaseStarting write (the agent's phase was uncounted, pre-dispatch, or
// legacy running+created). The write may have been dropped by the store's
// delete guard; see the contract, item 2.
func (d *startDispatch) wroteStarting() bool {
	return d != nil && d.marked
}

// isRestingPhase reports whether phase is a resting phase from which an
// asynchronous start may begin (stopped, suspended, error, halted). Created
// and provisioning are excluded so a first start of a provisioned agent stays
// synchronous (ptone/scion#2028 CE-2).
func isRestingPhase(phase string) bool {
	switch state.Phase(phase) {
	case state.PhaseStopped, state.PhaseSuspended, state.PhaseError, state.PhaseHalted:
		return true
	default:
		return false
	}
}

// asyncStartEligible reports whether this start began from a resting phase
// and wrote PhaseStarting (decoupled from wroteStarting so writing
// PhaseStarting for created/provisioning never opts them into async start,
// ptone/scion#2028 CE-2).
func (d *startDispatch) asyncStartEligible() bool {
	return d != nil && d.marked && isRestingPhase(d.priorPhase)
}

// restingPhase returns the effective resting phase recorded when the
// dispatch began (priorRestingPhase), or "" for a nil d.
func (d *startDispatch) restingPhase() string {
	if d == nil {
		return ""
	}
	return d.priorRestingPhase
}

// settle marks d as finished without undoing anything: the dispatch
// succeeded, or the caller recorded its own failure state.
func (d *startDispatch) settle() {
	if d != nil {
		d.settled = true
	}
}

// keepForUnknownOutcome prepares d's rollback for a start whose outcome is
// unknown (ptone/scion#5143): the rollback then releases nothing, so the
// broker and project reservations this hold created or re-asserted stay
// held. When overridePriorToStopped is true (restarts whose stop leg already
// stopped the previous container) and this hold wrote starting, rollback
// restores stopped instead of the prior phase (a restored suspended, halted or
// error phase would keep the agent from reading running if the start did land,
// and a suspended one would resume the old session on the next start). When
// overridePriorToStopped is false (non-restart starts), rollback preserves
// priorPhase and any retained suspend/stop activity. The start claim's
// settlement frees the slots: the reaper's release, then the idle releases.
// Nil-safe; a no-op once d is settled.
func (d *startDispatch) keepForUnknownOutcome(overridePriorToStopped bool) {
	if d == nil || d.settled {
		return
	}
	d.reserved = false
	d.projectReserved = false
	d.unconfirmed = true
	if overridePriorToStopped && d.marked {
		d.priorPhase = string(state.PhaseStopped)
		d.priorActivity = ""
	}
}

// heartbeatPhaseGuarded reports whether a broker heartbeat must not write
// hbPhase over agent's stored phase. It does so when hbPhase is not counted
// toward the broker cap (stopped, suspended, error) and a lifecycle op for
// the agent is in flight on this replica, whatever the stored phase: the
// heartbeat's own snapshot of the row may predate beginStartDispatch's
// starting write (or read "running" between a restart's legs), and
// deferring a stopped report over a stopped or suspended row is harmless.
// Such a report usually describes the old container a start is replacing;
// applying it would also release the broker slot mid-dispatch through
// reconcileBrokerQuotaAfterPhaseWrite. The caller drops only the phase (and
// with it that heartbeat's quota reconcile); exit code, exit reason, message
// and container status still apply, so a guarded report can leave e.g.
// "Exited (137)" as the container status until the lifecycle path's final
// write or the next heartbeat replaces it.
//
// lifecycleOps is held by every lifecycle op, not only starts: the HTTP
// lifecycle handler (start, stop, restart, suspend), auto-suspend, the queued
// broker dispatches (execDispatchStart/Stop/Restart), the DM wake's dispatch
// leg and the create-of-an-existing-agent resume branches. The start-type
// sites (beginStartDispatch callers) and HTTP stop/suspend write the final
// phase themselves; the others (a queued dispatch, or the HTTP handler
// returning on a dispatch error) do not, and a guarded phase is then
// applied by the next heartbeat after the op ends. That deferral is
// transient and accepted.
//
// lifecycleOps is a per-replica hint (see lifecycleOpTracker), so on its own
// it only covers ops run by the replica that handles the heartbeat; the quota
// reconcile's age gate is the backstop. It covers only the broker heartbeat:
// the agent's own status report (a dying container reporting stopped during
// a restart's stop leg) still applies, and the restart re-asserts its
// reservation after the stop leg and again after its final write (see
// beginStartDispatch's contract).
//
// A live start claim (heartbeatGuardingClaim) guards the same way on every
// replica: the claim is stored, so a heartbeat handled by a replica other
// than the one running the start still sees it.
func (s *Server) heartbeatPhaseGuarded(agent *store.Agent, hbPhase string) bool {
	if hbPhase == "" || isBrokerQuotaCountedPhase(hbPhase) {
		return false
	}
	return s.lifecycleOps.active(agent.ID) || heartbeatGuardingClaim(agent)
}

// heartbeatGuardingClaim reports whether agent holds a live start claim
// under which a heartbeat's uncounted phase is deferred. A stop-kind claim
// does not guard (a stopped report is what it waits for), nor does a wake's,
// which is held through the readiness wait, where a reported exit must end
// the wait; its dispatch leg is covered by the lifecycle op. An unconfirmed
// claim does not guard: the reaper settles it from observations.
func heartbeatGuardingClaim(agent *store.Agent) bool {
	return agent.StartClaimID != "" && agent.StartClaimState == store.StartClaimLive &&
		agent.StartClaimKind != store.StartClaimStop && agent.StartClaimKind != store.StartClaimWake
}
