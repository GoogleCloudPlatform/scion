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
	"strings"
	"sync/atomic"

	"github.com/GoogleCloudPlatform/scion/pkg/agent"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/brokerbudget"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// reincarnationMove describes a cross-broker move carried out by the
// reincarnate worker (`scion reincarnate --broker`, design ptone/scion#2727
// §3.4). A nil *reincarnationMove is a plain, same-broker reincarnation.
type reincarnationMove struct {
	SourceBrokerID string
	TargetBrokerID string
	// SourcePlacement and TargetPlacement snapshot the source and target flat
	// Runtime Broker placements (zero TargetPlacement when the target is a
	// legacy broker; unpinned SourcePlacement when moving legacy -> flat).
	SourcePlacement store.PinnedPlacement
	TargetPlacement store.PinnedPlacement
	ProjectID       string
	// SelfMove is true when the agent asked to move itself: the target
	// already serves the project and no provider link is ever created.
	SelfMove bool
	// AgentDirWorkspace is true when the workspace is the agent's own
	// directory on the export (clone-per-agent, empty-per-agent); false for
	// the project's shared checkout (shared-plain, hub-managed).
	AgentDirWorkspace bool
	// Profile is the profile the move was checked against (explicit, else
	// the project's active profile; "" = the target's default).
	Profile string
	// Force is the request's forceMove: the eligibility re-check runs with
	// it, as the request's check did.
	Force bool
	// TransferMode is the verdict's transfer mode when the move was
	// accepted (MoveTransferModeExport, MoveTransferModeBundle, or
	// MoveTransferModeRecreate; "" is read as export, the only mode before
	// forced moves). The re-check refuses a move whose mode has changed since;
	// recreate and bundle moves (freshTarget) provision a fresh agent
	// directory and roll back with a marker-guarded files delete.
	TransferMode string

	// releasedSourceReservation is set by moveBrokerQuota when TransferBroker
	// moved an existing broker reservation off SourceBrokerID to
	// TargetBrokerID (TransferMoved). Only then may rollbackMove /
	// reconcileFailedMove re-reserve on SourceBrokerID without a cap check
	// (ptone/scion#10732).
	releasedSourceReservation bool
	// createdTargetReservationID records the reservation ID created on
	// TargetBrokerID when moveBrokerQuota observed TransferAbsent (an
	// initially stopped agent that held no source reservation), so
	// releaseFailedReincarnationCapacity can release it on failure.
	createdTargetReservationID string
	// chargedTargetBudget records that moveBrokerQuota charged the agent
	// against TargetBrokerID's shared budget (ptone/scion#12807), so a
	// failed move releases that charge (finishFailReincarnation).
	chargedTargetBudget bool
}

// transferMode is the move's transfer mode, reading "" as export.
func (m *reincarnationMove) transferMode() string {
	if m.TransferMode == "" {
		return MoveTransferModeExport
	}
	return m.TransferMode
}

// freshTarget reports whether the move provisions a fresh agent directory on
// the target (both recreate and bundle moves), so it uses the fresh-agent-dir
// expectation and marker-guarded DispatchAgentDeleteRecreated rollback
// (design §3.6).
func (m *reincarnationMove) freshTarget() bool {
	mode := m.transferMode()
	return mode == MoveTransferModeRecreate || mode == MoveTransferModeBundle
}

// isBundle reports whether the move uses the portable bundle transfer mode.
func (m *reincarnationMove) isBundle() bool {
	return m != nil && m.transferMode() == MoveTransferModeBundle
}

// expectedNFSWorkspace is the moved-agent workspace expectation the target
// broker checks before provisioning: for an export move, the workspace it
// must find on its mount of the export; for a recreate or bundle move, that it
// has nothing for the agent yet.
func (m *reincarnationMove) expectedNFSWorkspace() string {
	if m.freshTarget() {
		return agent.MoveWorkspaceFreshAgentDir
	}
	if m.AgentDirWorkspace {
		return agent.MoveWorkspaceAgentDir
	}
	return agent.MoveWorkspaceProject
}

// recheckMoveEligibility re-runs the move eligibility checks against the
// current agent and broker records, just before the first side effect: the
// facts may have changed since the request was accepted. Caller access was
// decided at request time (the worker has no request identity), so the
// access check re-confirms only that a self-move's target still serves the
// project; the capacity limit is enforced when the slot is reserved. The
// project's workspace facts are read again, as the request read them, and
// the check runs with the request's force flag. A move whose transfer mode
// differs from the one it was accepted with is refused: a move never
// switches between carrying and recreating the workspace. It returns the
// agent it validated, as it is on the source broker.
func (s *Server) recheckMoveEligibility(ctx context.Context, agentID string, mv *reincarnationMove) (*store.Agent, error) {
	a, err := s.store.GetAgent(ctx, agentID)
	if err != nil {
		return nil, fmt.Errorf("load agent: %w", err)
	}
	if a.RuntimeBrokerID != mv.SourceBrokerID {
		return nil, fmt.Errorf("agent is no longer on broker %s", mv.SourceBrokerID)
	}
	src, err := s.store.GetRuntimeBroker(ctx, mv.SourceBrokerID)
	if err != nil {
		return nil, fmt.Errorf("load source broker: %w", err)
	}
	dst, err := s.store.GetRuntimeBroker(ctx, mv.TargetBrokerID)
	if err != nil {
		return nil, fmt.Errorf("load target broker: %w", err)
	}
	project, err := s.store.GetProject(ctx, mv.ProjectID)
	if err != nil {
		return nil, fmt.Errorf("load project: %w", err)
	}
	// The workspace gate is judged again, exactly as the request judged it.
	gate := s.reincarnateWorkspaceGate(ctx, a, project, dst, mv.Force)
	if gate.workspaceModeErr == "" && gate.cloneMode != mv.AgentDirWorkspace {
		return nil, fmt.Errorf("move no longer eligible: the agent's workspace mode changed since the move was accepted")
	}
	allowed := func(*store.RuntimeBroker) bool { return true }
	v, ref := evaluateMoveEligibility(moveEligibilityInput{
		Agent:                     a,
		Src:                       src,
		Dst:                       dst,
		WorkspaceModeError:        gate.workspaceModeErr,
		CloneMode:                 gate.cloneMode,
		Profile:                   mv.Profile,
		SelfMove:                  mv.SelfMove,
		Force:                     mv.Force,
		EmptyPerAgent:             project.IsEmptyPerAgent(),
		WorkspaceMode:             string(project.SharingMode()),
		GitRemote:                 project.GitRemote,
		BundleExperimentEnabled:   s.experimentEnabled(experiments.AgentMoveBundle),
		BundleStorageError:        moveBundleStorageCheck(s.GetStorage()),
		ProjectID:                 mv.ProjectID,
		FlatCloudRunTargetEnabled: s.experimentEnabled(experiments.FlatCloudRunTarget),
		Probes: moveProbes{
			Reachable:        func(b *store.RuntimeBroker) bool { return s.brokerRecordReachable(ctx, b) },
			PolicyRefused:    func(b *store.RuntimeBroker) bool { return s.brokerPolicyRefuses(b) },
			CanDispatch:      allowed,
			CanUseAsProvider: allowed,
			ServesProject: func(b *store.RuntimeBroker) bool {
				return s.brokerServesProject(ctx, b.ID, mv.ProjectID)
			},
			Capacity:     func(*store.RuntimeBroker) string { return "" },
			HostSARecord: s.hostSARecordMoveProbe(ctx, a.AppliedConfig),
			BundleSource: s.moveBundleSourceProbe(ctx),
		},
	})
	if ref != nil {
		if mv.isBundle() && v.BundleUnavailable != "" {
			if strings.HasPrefix(v.BundleUnavailable, moveBundleErrPrefixLimit) {
				return nil, errors.New(v.BundleUnavailable)
			}
			return nil, fmt.Errorf("move no longer eligible: %s", v.BundleUnavailable)
		}
		return nil, fmt.Errorf("move no longer eligible: %s", ref.Message)
	}
	if v.TransferMode != mv.transferMode() {
		if mv.isBundle() && v.BundleUnavailable != "" {
			return nil, fmt.Errorf("move no longer eligible: the workspace transfer mode changed from %s to %s since the move was accepted (%s)",
				mv.transferMode(), valueOrUnknown(v.TransferMode), v.BundleUnavailable)
		}
		return nil, fmt.Errorf("move no longer eligible: the workspace transfer mode changed from %s to %s since the move was accepted",
			mv.transferMode(), valueOrUnknown(v.TransferMode))
	}
	return a, nil
}

// withBroker returns a copy of a with its runtime broker replaced, for
// dispatching to or accounting against a specific broker.
func withBroker(a *store.Agent, brokerID string) *store.Agent {
	c := *a
	c.RuntimeBrokerID = brokerID
	return &c
}

// withPlacement returns a copy of a with its runtime broker and pin columns
// set to p, so placementBackstop sees a target-consistent placement during
// flat move target cleanup.
func withPlacement(a *store.Agent, p store.PinnedPlacement) *store.Agent {
	c := *a
	c.RuntimeBrokerID = p.RuntimeBrokerID
	if p.RuntimeTargetID != "" {
		c.PinnedRuntimeBrokerID = p.RuntimeBrokerID
		c.PinnedRuntimeTargetID = p.RuntimeTargetID
		c.PinnedRuntimeTargetType = p.RuntimeTargetType
	} else {
		c.PinnedRuntimeBrokerID = ""
		c.PinnedRuntimeTargetID = ""
		c.PinnedRuntimeTargetType = ""
	}
	return &c
}

// moveBrokerQuotaTestHook, when set, is called by moveBrokerQuota once,
// immediately after its first quota write returns, outside any transaction.
// Tests only; nil in production. An atomic pointer, so a move worker left
// over from an earlier test that reads it while a test sets it is not a
// data race.
var moveBrokerQuotaTestHook atomic.Pointer[func(ctx context.Context)]

// moveBrokerQuota moves the agent's broker reservation from the source to
// the target in one store transaction, with the cap check on the target
// (QuotaService.TransferBroker). The source slot is freed only in the commit
// that secures the target, so when the target is full, the lock is
// contended or the store fails, the error is returned and the source
// reservation is untouched: there is nothing to restore. A reservation
// already on the target (a self-move) is left as it is. An agent holding no
// reservation (an idle release can free the source slot while the agent is
// stopped for the move) gets the plain checked reservation on the target.
func (s *Server) moveBrokerQuota(ctx context.Context, a *store.Agent, mv *reincarnationMove) error {
	// A self-move touches no shared-budget charge: the agent's own live
	// charge on the broker is neither re-admitted nor released here, so a
	// failed self-move can never free it. The count reservation already on
	// the target is left as it is below.
	selfMove := mv.SourceBrokerID == mv.TargetBrokerID
	chargedTarget := false
	if !selfMove {
		// The target's shared budget is charged before the count slot
		// moves, so a budget refusal leaves the source slot untouched like
		// a count refusal does (and a hub without a count quota service
		// refuses a budgeted move instead of moving it unaccounted); the
		// source's charge, if any, is released once the count transfer has
		// secured the target. Only a charge this call made is rolled back.
		outcome, err := agentBudgetAdmit(ctx, s, withBroker(a, mv.TargetBrokerID))
		if err != nil {
			return err
		}
		chargedTarget = outcome == brokerbudget.OutcomeAdmitted
		mv.chargedTargetBudget = mv.chargedTargetBudget || chargedTarget
	}
	if s.quotaService == nil {
		return nil
	}
	releaseTargetCharge := func() {
		if chargedTarget {
			agentBudgetRelease(ctx, s, mv.TargetBrokerID, a.ID)
		}
	}
	releaseSourceCharge := func() {
		if !selfMove {
			agentBudgetRelease(ctx, s, mv.SourceBrokerID, a.ID)
		}
	}
	res, limited, err := s.quotaService.TransferBroker(ctx, a.ID, mv.TargetBrokerID, TransferOpts{})
	if h := moveBrokerQuotaTestHook.Load(); h != nil {
		(*h)(ctx)
	}
	switch {
	case err != nil:
		releaseTargetCharge()
		return err
	case !limited:
		releaseSourceCharge()
		return nil
	case res.Outcome == store.TransferAbsent:
		created, err := s.checkAndReserveBrokerQuota(ctx, withBroker(a, mv.TargetBrokerID))
		if err != nil {
			releaseTargetCharge()
			return err
		}
		if created {
			mv.createdTargetReservationID = s.activeReservationID(ctx, store.LimitMaxAgentsPerBroker, a.ID, store.QuotaScopeBroker, mv.TargetBrokerID)
		}
		releaseSourceCharge()
		return nil
	case res.Outcome == store.TransferMoved:
		releaseSourceCharge()
		if res.FromScopeType == store.QuotaScopeBroker && res.FromScopeID == mv.SourceBrokerID {
			mv.releasedSourceReservation = true
		} else {
			s.agentLifecycleLog.Info("move: the agent's reservation was not on the source broker; moved it to the target",
				"agent_id", a.ID, "from_scope_type", res.FromScopeType, "from_scope_id", res.FromScopeID,
				"source_broker_id", mv.SourceBrokerID, "target_broker_id", mv.TargetBrokerID)
		}
	}
	return nil
}

// linkMoveTargetProvider links the target broker to the agent's project if
// it does not serve it yet. The caller's right to link it was checked when
// the move was accepted; a self-move's target already serves the project,
// so a self-move never links.
//
// A move onto the co-located broker also records, at once, the references
// it adds there (the project's activeProfile and the moved agent's own
// profile), whether or not it links, so the built-ins they name are
// retained before the move provisions (ptone/scion#5113).
func (s *Server) linkMoveTargetProvider(ctx context.Context, mv *reincarnationMove) error {
	if mv.SelfMove {
		return nil
	}
	if s.brokerServesProject(ctx, mv.TargetBrokerID, mv.ProjectID) {
		if mv.TargetPlacement.RuntimeTargetID == "" {
			s.onColocatedPlacement(ctx, mv.ProjectID, mv.TargetBrokerID, mv.Profile)
		}
		return nil
	}
	dst, err := s.store.GetRuntimeBroker(ctx, mv.TargetBrokerID)
	if err != nil {
		return err
	}
	if dst.IsFlat() {
		return fmt.Errorf("%s: Runtime Broker %s is not linked to project %s", ErrCodeRuntimeBrokerNotLinked, brokerDisplayName(dst), mv.ProjectID)
	}
	if s.brokerPolicyRefuses(dst) {
		logAuthzDenial(nil, GetIdentityFromContext(ctx), brokerResource(dst), Action(brokerPolicyOpMove), brokerPolicyDenialReason)
		return errors.New(brokerPolicyMessage(brokerPolicyOpMove, dst, ""))
	}
	if err := s.linkProjectProvider(ctx, &store.ProjectProvider{
		ProjectID:  mv.ProjectID,
		BrokerID:   dst.ID,
		BrokerName: dst.Name,
		Status:     dst.Status,
		LinkedBy:   "agent-move",
	}); err != nil {
		return err
	}
	// linkProjectProvider recorded the project's activeProfile; add the
	// moved agent's own profile.
	s.addColocatedAgentReference(dst.ID, mv.Profile)
	return nil
}

type rollbackMoveOutcome int

const (
	// rollbackMoveRestored means rollbackMove restored the live agent's source
	// broker assignment, runtime, run ID, workspace placement, and (when
	// releasedSourceReservation is true) broker reservation.
	rollbackMoveRestored rollbackMoveOutcome = iota
	// rollbackMoveSoftDeleted means the agent was soft-deleted while the move
	// was in flight; failMoveAndRollBack should pass moveRestore to
	// writeFailedAgentWithMoveRestore so FailSoftDeletedAgentReincarnation
	// restores the source broker, runtime, placement, run ID, and config
	// atomically.
	rollbackMoveSoftDeleted
	// rollbackMoveAssignmentFailed means rollbackMove could not restore the
	// live agent's broker assignment and intentionally kept the target run ID
	// and reservation with the target. failMoveAndRollBack must not pass
	// moveRestore to writeFailedAgentWithMoveRestore, so the failed-state
	// write does not overwrite RuntimeBrokerID without restoring RunID or the
	// reservation (N2-3 / N3-1).
	rollbackMoveAssignmentFailed
	// rollbackMoveFenceLost means the reincarnation ownership fence was lost
	// (e.g. a newer reincarnation claimed the agent while target cleanup ran)
	// and the caller must abort without writing the failed agent row or
	// touching reservations.
	rollbackMoveFenceLost
)

// rollbackMove undoes a move that failed after the agent was assigned to
// the target broker and before it definitely started there, leaving the
// agent on the source as it was: a best-effort delete of whatever the
// target created (localOnly for an export move, whose workspace on the
// export is the agent's real one; a files delete for a recreate move, whose
// target workspace this move created, see rollbackMoveTarget; nothing when
// targetUntouched, for a forced move the target refused before creating
// anything); the agent's broker, runtime, run and workspace placement
// restored from src (the agent as it was on the source); and,
// only once that assignment is restored, the broker reservation moved back.
// The caller runs it only after winning the record's CAS to failed, then
// writes the failed agent with the previous applied config.
func (s *Server) rollbackMove(ctx context.Context, md agentMoveDispatcher, agentID, reincarnationID string, mv *reincarnationMove, src *store.Agent, targetUntouched bool) rollbackMoveOutcome {
	fence := reincarnationRecordFence(reincarnationID, store.AgentReincarnationStateFailed)
	cur, err := s.store.GetAgent(ctx, agentID)
	if err != nil {
		s.agentLifecycleLog.Error("move rollback: failed to load agent; it may be left assigned to the target broker",
			"agent_id", agentID, "target_broker_id", mv.TargetBrokerID, "error", err)
		return rollbackMoveAssignmentFailed
	}
	if err := fence.check(ctx, s.store, cur); errors.Is(err, errReincarnationFenceLost) {
		s.agentLifecycleLog.Warn("move rollback: lost ownership fence before target cleanup; aborting rollback",
			"agent_id", agentID, "reincarnation_id", reincarnationID, "target_broker_id", mv.TargetBrokerID)
		return rollbackMoveFenceLost
	}
	targetAgent := withBroker(cur, mv.TargetBrokerID)
	if mv.TargetPlacement.RuntimeTargetID != "" {
		targetAgent = withPlacement(cur, mv.TargetPlacement)
	}
	if targetUntouched {
		s.agentLifecycleLog.Info("move rollback: the target broker created nothing for the agent; nothing to remove there",
			"agent_id", agentID, "target_broker_id", mv.TargetBrokerID)
	} else if err := rollbackMoveTarget(ctx, md, targetAgent, mv, src.RunID, reincarnationID); isMoveMarkerMismatch(err) {
		// The target found files for the agent that this move did not
		// create, and removed nothing: not a rollback failure.
		s.agentLifecycleLog.Info("move rollback: target cleanup skipped: target files not created by this move",
			"agent_id", agentID, "reincarnation_id", reincarnationID, "target_broker_id", mv.TargetBrokerID)
	} else if err != nil {
		s.agentLifecycleLog.Warn("move rollback: could not remove the agent's state on the target broker; left in place",
			"agent_id", agentID, "target_broker_id", mv.TargetBrokerID, "transfer_mode", mv.TransferMode, "error", err)
	}
	if !cur.DeletedAt.IsZero() {
		// The agent was soft-deleted while the move was in flight: UpdateAgent
		// intentionally refuses soft-deleted rows (ErrNotFound). Let
		// writeFailedAgentWithMoveRestore restore the source broker, runtime,
		// placement, run ID, and config atomically via
		// FailSoftDeletedAgentReincarnation (ptone/scion#10732).
		return rollbackMoveSoftDeleted
	}
	srcID, srcRuntime := mv.SourceBrokerID, src.Runtime
	restoreUpd := reincarnationStepUpdate{
		reincarnationState: cur.ReincarnationState,
		runtime:            &srcRuntime,
		fence:              fence,
	}
	if mv.TargetPlacement.RuntimeTargetID != "" {
		srcPlacement := mv.SourcePlacement
		if srcPlacement.RuntimeBrokerID == "" {
			srcPlacement.RuntimeBrokerID = mv.SourceBrokerID
		}
		restoreUpd.placementTransition = &reincarnationPlacementTransition{
			next:     srcPlacement,
			clearPin: srcPlacement.RuntimeTargetID == "",
		}
	} else {
		restoreUpd.runtimeBrokerID = &srcID
	}
	if _, err := s.updateReincarnationStep(ctx, agentID, restoreUpd, reincarnationStepMaxAttempts+3); err != nil {
		if errors.Is(err, errReincarnationFenceLost) {
			s.agentLifecycleLog.Warn("move rollback: lost ownership fence after target cleanup; aborting rollback without modifying agent",
				"agent_id", agentID, "reincarnation_id", reincarnationID, "source_broker_id", mv.SourceBrokerID)
			return rollbackMoveFenceLost
		}
		if errors.Is(err, store.ErrNotFound) {
			// The agent was soft-deleted between GetAgent and UpdateAgent;
			// hand off to writeFailedAgentWithMoveRestore's soft-deleted path.
			return rollbackMoveSoftDeleted
		}
		s.agentLifecycleLog.Error("move rollback: failed to restore the agent to the source broker; the reservation stays on the target",
			"agent_id", agentID, "source_broker_id", mv.SourceBrokerID, "error", err)
		return rollbackMoveAssignmentFailed
	}
	// The target's start may have recorded its own run; revert to the
	// source's (unless a newer run was recorded since), so later deletes and
	// launch reports address the run that exists on the source. A revert,
	// not a settle: the runs listed before the move may still have entries.
	// Only once the agent is assigned to the source again, so the row never
	// pairs the target with the source's run.
	if cur.RunID != src.RunID {
		if _, err := s.store.RevertAgentRunID(ctx, agentID, cur.RunID, src.RunID); err != nil {
			s.agentLifecycleLog.Warn("move rollback: failed to restore the agent's source run ID",
				"agent_id", agentID, "error", err)
		}
	}
	if src.WorkspacePlacement != "" {
		if err := s.store.SetAgentWorkspacePlacement(ctx, agentID, src.WorkspacePlacement); err != nil {
			s.agentLifecycleLog.Warn("move rollback: failed to restore the agent's workspace placement",
				"agent_id", agentID, "error", err)
		}
	}
	// Only re-reserve on the source when the forward move actually released a
	// reservation there (TransferMoved). An initially stopped agent that held
	// no source reservation must not receive an unchecked over-cap slot on the
	// source (ptone/scion#10732).
	// Known limitation: when the forward move released the source's slot, a
	// source that filled while the move ran ends one over its cap after this
	// rollback, as after the restart backstop's re-assert.
	if mv.releasedSourceReservation {
		s.ensureBrokerReservationOn(ctx, cur, mv.SourceBrokerID)
	}
	return rollbackMoveRestored
}

// ensureBrokerReservationOn moves agent a's existing max_agents_per_broker
// reservation to brokerID, without the cap check (the agent held that
// slot before the move), for a move's rollback and its failed-move
// reconcile. When the reservation is already held on brokerID it writes
// nothing: releasing and re-asserting a held slot would free it for a
// moment, and a reservation taken on that broker in between would leave
// it over its cap once the unchecked re-assert ran. When the agent holds no
// active broker reservation (store.ErrNotFound), it writes nothing: creating
// an unchecked reservation for a stopped agent would put a full source
// broker over its cap (ptone/scion#10732). When the reservation is on
// another broker, or when reading the reservation fails (logged), it
// releases the reservation and re-asserts it on brokerID.
func (s *Server) ensureBrokerReservationOn(ctx context.Context, a *store.Agent, brokerID string) {
	if s.quotaService == nil || a == nil || brokerID == "" {
		return
	}
	on := withBroker(a, brokerID)
	if def, err := s.store.GetLimitDefinitionByName(ctx, store.LimitMaxAgentsPerBroker); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return
		}
		s.agentLifecycleLog.Warn("move: reading the broker limit failed; moving the reservation anyway",
			"agent_id", a.ID, "runtime_broker_id", brokerID, "error", err)
	} else if held, err := s.store.GetActiveReservation(ctx, def.ID, a.ID); err == nil {
		if held.ScopeType == store.QuotaScopeBroker && held.ScopeID == brokerID {
			return
		}
	} else if errors.Is(err, store.ErrNotFound) {
		return
	} else {
		s.agentLifecycleLog.Warn("move: reading the agent's broker reservation failed; moving it anyway",
			"agent_id", a.ID, "runtime_broker_id", brokerID, "error", err)
	}
	s.releaseBrokerQuota(ctx, on)
	s.restoreBrokerReservation(ctx, on)
}

// ensureBrokerReservationOnChecked moves agent a's existing
// max_agents_per_broker reservation to brokerID only within brokerID's cap
// (QuotaService.TransferBroker with RequireAgentOnTo). When the agent already
// holds its reservation on brokerID (TransferAlreadyOn) or holds none
// (TransferAbsent), nothing is written. When brokerID is at its cap
// (QuotaExceededError), the reservation on the other broker is released
// conditionally (only if the agent still holds no capacity and no start-kind
// claim) rather than putting brokerID over its cap (D3, ptone/scion#10732).
func (s *Server) ensureBrokerReservationOnChecked(ctx context.Context, a *store.Agent, brokerID string) {
	if s.quotaService == nil || a == nil || brokerID == "" {
		return
	}
	res, limited, err := s.quotaService.TransferBroker(ctx, a.ID, brokerID, TransferOpts{RequireAgentOnTo: true})
	if err == nil || !limited {
		return
	}
	var exceeded *QuotaExceededError
	if errors.As(err, &exceeded) {
		s.agentLifecycleLog.Info("failed move: source broker at capacity; releasing target broker reservation",
			"agent_id", a.ID, "source_broker_id", brokerID, "count", exceeded.Count, "max", exceeded.Max)
		_, _ = s.releaseBrokerQuotaIf(ctx, a, store.AgentReleaseCond{
			ExpectedRunID:      a.RunID,
			NoStartKindClaim:   true,
			NotCounted:         true,
			LegacyRunningGrace: legacyRunningCreatedGrace,
			CountPreDispatch:   !s.launchCommitQuotaAllowed(ctx),
		})
		return
	}
	s.agentLifecycleLog.Warn("failed move: could not transfer broker reservation back to source",
		"agent_id", a.ID, "source_broker_id", brokerID, "outcome", res.Outcome, "error", err)
}

// rollbackMoveTarget removes what a failed move created for the agent on
// the target broker. An export move sends a localOnly delete: the
// workspace on the shared export is the agent's real one and stays. A
// recreate move sends a files delete (never removing the branch, which
// lives on the remote) carrying the move's reincarnation ID
// (reincarnationID). That is safe because the broker removes only
// directories marked by this move: the provision marks each agent
// directory it creates, right after the absence check passed, and the
// broker refuses (api.BrokerErrCodeMoveMarkerMismatch, removing nothing)
// when a directory that exists is unmarked or marked by another move. The
// files delete names the target's run only when the target recorded one
// (dst's run differs from srcRunID, the source's); otherwise the target
// resolves the agent by name within the project. Nothing is ever sent to
// the source. dst is the agent as assigned to the target.
func rollbackMoveTarget(ctx context.Context, md agentMoveDispatcher, dst *store.Agent, mv *reincarnationMove, srcRunID, reincarnationID string) error {
	if mv.freshTarget() {
		if dst.RunID == srcRunID {
			c := *dst
			c.RunID = ""
			dst = &c
		}
		return md.DispatchAgentDeleteRecreated(ctx, dst, reincarnationID)
	}
	return md.DispatchAgentDeleteLocalOnly(ctx, dst)
}

// cleanUpMoveSource removes the agent's broker-local state from the source
// broker after a completed move (best effort: a failure is logged and
// recorded on the reincarnation record, and never fails the move). src is
// the agent as it was on the source broker, so the delete targets the
// source's run.
func (s *Server) cleanUpMoveSource(ctx context.Context, md agentMoveDispatcher, reincarnationID string, src *store.Agent) {
	outcome := store.SourceCleanupDone
	if src.RunID == "" {
		// Without a run ID the source broker would resolve the delete by
		// name alone, which on a runtime namespace shared with the target
		// could remove the agent's new entry there. Leave the source alone.
		outcome = sourceCleanupSkippedNoRunID
		s.agentLifecycleLog.Warn("move: the agent has no run ID on the source broker; its local state there is left in place",
			"agent_id", src.ID, "source_broker_id", src.RuntimeBrokerID, "agent", src.Slug)
	} else if err := md.DispatchAgentDeleteLocalOnly(ctx, src); err != nil {
		outcome = "failed:" + err.Error()
		s.agentLifecycleLog.Warn("move: could not remove the agent's state on the source broker; left in place",
			"agent_id", src.ID, "source_broker_id", src.RuntimeBrokerID, "agent", src.Slug, "error", err)
	}
	if err := s.store.SetAgentReincarnationSourceCleanup(ctx, reincarnationID, outcome); err != nil {
		s.agentLifecycleLog.Warn("move: failed to record the source cleanup outcome",
			"agent_id", src.ID, "reincarnation_id", reincarnationID, "outcome", outcome, "error", err)
	}
}

// Skipped source cleanup outcomes recorded on a move's record.
const (
	sourceCleanupSkippedNoRunID        = "skipped:no-run-id"
	sourceCleanupSkippedAmbiguousStart = "skipped:ambiguous-start"
	sourceCleanupSkippedInterrupted    = "skipped:interrupted"
)

type failedMoveReservationPolicy int

const (
	// failedMoveReservationSkip leaves broker reservations untouched (the
	// worker knows no source reservation was released and releases any target
	// reservation it created via releaseFailedReincarnationCapacity).
	failedMoveReservationSkip failedMoveReservationPolicy = iota
	// failedMoveReservationUnchecked moves an existing reservation back to
	// the source broker without a cap check (used when the caller knows the
	// agent held a source slot before the move).
	failedMoveReservationUnchecked
	// failedMoveReservationChecked moves an existing reservation back to the
	// source broker only within the source broker's cap; on refusal, releases
	// the target reservation rather than putting the source over cap (used by
	// the stale sweep and anomalous pre-states, D3 ptone/scion#10732).
	failedMoveReservationChecked
)

// reconcileFailedMove runs whenever a move's record is failed (by the worker
// or the stale sweep). The agent row's runtime broker is the truth: on the
// source (and not soft-deleted), an existing reservation on another broker is
// moved back to the source (ensureBrokerReservationOn: nothing is written
// when it is already there or when no reservation is held); on the target,
// it already follows the agent. A record with no source cleanup outcome yet
// records skipped:interrupted. A plain reincarnation's record is left alone.
func (s *Server) reconcileFailedMove(ctx context.Context, reincarnationID string) {
	s.reconcileFailedMoveWithPolicy(ctx, reincarnationID, failedMoveReservationUnchecked)
}

func (s *Server) reconcileFailedMoveWithPolicy(ctx context.Context, reincarnationID string, policy failedMoveReservationPolicy) {
	rec, err := s.store.GetAgentReincarnation(ctx, reincarnationID)
	if err != nil || rec.SourceBrokerID == "" {
		return
	}
	if policy != failedMoveReservationSkip {
		a, err := s.store.GetAgent(ctx, rec.AgentID)
		if err != nil {
			s.agentLifecycleLog.Warn("failed move: could not load the agent to reconcile its reservation",
				"agent_id", rec.AgentID, "reincarnation_id", rec.ID, "error", err)
		} else if a.DeletedAt.IsZero() && a.RuntimeBrokerID == rec.SourceBrokerID {
			switch policy {
			case failedMoveReservationUnchecked:
				s.ensureBrokerReservationOn(ctx, a, rec.SourceBrokerID)
			case failedMoveReservationChecked:
				s.ensureBrokerReservationOnChecked(ctx, a, rec.SourceBrokerID)
			}
		}
	}
	if rec.SourceCleanup == "" {
		if err := s.store.SetAgentReincarnationSourceCleanup(ctx, rec.ID, sourceCleanupSkippedInterrupted); err != nil {
			s.agentLifecycleLog.Warn("failed move: could not record the skipped source cleanup",
				"agent_id", rec.AgentID, "reincarnation_id", rec.ID, "error", err)
		}
	}
	if rec.TransferMode == store.TransferModeBundle {
		s.cleanupMoveBundleStaging(ctx, rec.ID)
	}
}
