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
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/gcp"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
)

// maxConcurrentMessageDispatchesPerBroker bounds how many claimed op "message"
// dispatches may execute concurrently for a single broker on its owning hub.
// Keeping message execution concurrent off the command-bus listener avoids
// head-of-line blocking under concurrent sends while still bounding per-broker
// fan-out.
const maxConcurrentMessageDispatchesPerBroker = 12

// ReconcileBroker is the synchronous entry point used by direct callers and
// tests to drain durable dispatch intent for a broker this node owns.
func (s *Server) ReconcileBroker(ctx context.Context, brokerID string) {
	s.reconcileBroker(ctx, brokerID)
}

// EnqueueReconcileBroker schedules an asynchronous, coalesced drain for
// brokerID off the Postgres command-bus listener goroutine so slow broker
// calls never block signals for other brokers. At most one drain loop runs per
// broker at a time; a signal arriving mid-drain sets a re-drain flag so newly
// inserted rows are picked up immediately. Drains are tracked via
// brokerWork.goTracked so graceful shutdown joins them.
func (s *Server) EnqueueReconcileBroker(_ context.Context, brokerID string) {
	if s == nil || s.store == nil || brokerID == "" || s.brokerWork.closing() {
		return
	}
	s.reconcileMu.Lock()
	if s.reconcileRunning == nil {
		s.reconcileRunning = make(map[string]bool)
		s.reconcilePending = make(map[string]bool)
	}
	if s.reconcileRunning[brokerID] {
		s.reconcilePending[brokerID] = true
		s.reconcileMu.Unlock()
		return
	}
	s.reconcileRunning[brokerID] = true
	s.reconcileMu.Unlock()

	started := s.brokerWork.goTracked(func(workCtx context.Context) {
		for {
			s.drainBrokerDispatchMode(workCtx, brokerID, nil, false)
			s.reconcileMu.Lock()
			if s.reconcilePending[brokerID] && !s.brokerWork.closing() {
				delete(s.reconcilePending, brokerID)
				s.reconcileMu.Unlock()
				continue
			}
			delete(s.reconcilePending, brokerID)
			delete(s.reconcileRunning, brokerID)
			s.reconcileMu.Unlock()
			return
		}
	})
	if !started {
		s.reconcileMu.Lock()
		delete(s.reconcilePending, brokerID)
		delete(s.reconcileRunning, brokerID)
		s.reconcileMu.Unlock()
	}
}

func (s *Server) brokerMessageSem(brokerID string) chan struct{} {
	s.reconcileMu.Lock()
	defer s.reconcileMu.Unlock()
	if s.brokerMessageSems == nil {
		s.brokerMessageSems = make(map[string]chan struct{})
	}
	sem := s.brokerMessageSems[brokerID]
	if sem == nil {
		sem = make(chan struct{}, maxConcurrentMessageDispatchesPerBroker)
		s.brokerMessageSems[brokerID] = sem
	}
	return sem
}

// reconcileBroker drains durable dispatch intent for a broker this node owns:
// pending broker_dispatch rows, each CAS-claimed so exactly one node executes
// a given item (design §5.3, §2.0.1). It is the durability backstop behind
// BOTH the command-bus NOTIFY signal and reconnect (markBrokerOnline) — so a
// missed signal or a down owner only delays, never loses, a command.
//
// Callers must already hold the broker's control-channel socket (markBrokerOnline
// runs on the accepting node; the command bus filters by ownsLocally), since the
// op executors deliver over the local tunnel.
func (s *Server) reconcileBroker(ctx context.Context, brokerID string) {
	s.drainBrokerDispatchMode(ctx, brokerID, nil, true)
}

// drainBrokerDispatch is reconcileBroker's dispatch drain, limited to the
// ops only accepts when only is non-nil.
func (s *Server) drainBrokerDispatch(ctx context.Context, brokerID string, only func(op string) bool) {
	s.drainBrokerDispatchMode(ctx, brokerID, only, true)
}

func (s *Server) drainBrokerDispatchMode(ctx context.Context, brokerID string, only func(op string) bool, waitMessages bool) {
	if s == nil || s.store == nil || brokerID == "" {
		return
	}
	drainStart := time.Now()
	defer func() {
		if rec := s.dispatchMetrics; rec != nil {
			rec.RecordReconcileDrainDuration(ctx, float64(time.Since(drainStart).Milliseconds()))
		}
	}()

	var msgWG sync.WaitGroup
	if waitMessages {
		defer msgWG.Wait()
	}

	// 1. Pending broker_dispatch rows (lifecycle ops run ordered; op "message"
	//    runs concurrently per broker up to maxConcurrentMessageDispatchesPerBroker).
	dispatches, err := s.store.ListPendingDispatch(ctx, brokerID)
	if err != nil {
		s.agentLifecycleLog.Error("reconcile: list pending dispatch failed", "brokerID", brokerID, "error", err)
	}
	for i := range dispatches {
		d := dispatches[i]
		if only != nil && !only(d.Op) {
			continue
		}
		// Once hub shutdown has begun, claim nothing more: the broker's
		// tunnel is about to close, so a claimed row would only fail.
		// Unclaimed rows stay pending and drain on the next connect
		// (ptone/scion#4869).
		if s.brokerWork.closing() {
			s.agentLifecycleLog.Info("reconcile: hub is shutting down; leaving the remaining dispatches pending",
				"brokerID", brokerID, "remaining", len(dispatches)-i)
			return
		}
		if d.Op == brokerDispatchOpMessage {
			sem := s.brokerMessageSem(brokerID)
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				return
			}
			claimed, err := s.store.ClaimBrokerDispatch(ctx, d.ID, s.instanceID)
			if err != nil {
				<-sem
				s.agentLifecycleLog.Error("reconcile: claim dispatch failed", "id", d.ID, "error", err)
				continue
			}
			if !claimed {
				<-sem
				continue
			}
			if waitMessages {
				msgWG.Add(1)
				go func(row store.BrokerDispatch) {
					defer msgWG.Done()
					defer func() { <-sem }()
					s.runClaimedDispatch(ctx, row)
				}(d)
			} else {
				row := d
				started := s.brokerWork.goTracked(func(workCtx context.Context) {
					defer func() { <-sem }()
					s.runClaimedDispatch(workCtx, row)
				})
				if !started {
					<-sem
					s.runClaimedDispatch(ctx, row)
				}
			}
			continue
		}
		claimed, err := s.store.ClaimBrokerDispatch(ctx, d.ID, s.instanceID)
		if err != nil {
			s.agentLifecycleLog.Error("reconcile: claim dispatch failed", "id", d.ID, "error", err)
			continue
		}
		if !claimed {
			continue // another node/drain owns this intent (exactly-once)
		}
		s.runClaimedDispatch(ctx, d)
	}
}

func (s *Server) runClaimedDispatch(ctx context.Context, d store.BrokerDispatch) {
	opAttr := attribute.String("op", d.Op)
	if rec := s.dispatchMetrics; rec != nil {
		rec.IncClaimed(ctx, 1, opAttr)
	}
	// This node is executing a durable intent recorded by another
	// request (possibly on another node), so mark it as deferred
	// execution and log the initiator it was opened under, alongside the
	// dispatch row's own correlation id and the executor that is now
	// running it.
	dispatchCtx := ContextWithExecutor(ctx, ExecutorContext{Kind: "broker_dispatch", ID: d.ID})
	dispatchExecutor, _ := ExecutorContextFromContext(dispatchCtx)
	initiatorLogArgs := []any{
		"id", d.ID, "op", d.Op,
		"initiator_principal_kind", d.InitiatorPrincipalKind,
		"initiator_principal_id", d.InitiatorPrincipalID,
		"initiator_credential_kind", d.InitiatorCredentialKind,
		"initiator_credential_id", d.InitiatorCredentialID,
		"correlation_id", d.CorrelationID,
		"executor_kind", dispatchExecutor.Kind,
		"executor_id", dispatchExecutor.ID,
	}
	// Placement guard (requirePinnedPlacement): a pinned agent's row
	// is executed only on the Runtime Broker it is pinned to, and only
	// while its saved placement is consistent. A refused row is
	// settled failed with placement_conflict and nothing is
	// dispatched; a queued stop's stop_queued state and the agent's
	// reservation are left as they are.
	if refusal := s.drainPlacementRefusal(ctx, d); refusal != nil {
		s.agentLifecycleLog.Warn("reconcile: dispatch refused, agent placement is inconsistent; not dispatched",
			append(initiatorLogArgs, "agent_id", d.AgentID, "broker_id", d.BrokerID, "error", refusal)...)
		if err := s.store.FailBrokerDispatch(ctx, d.ID, drainPlacementConflictCode+": "+refusal.Error(), dispatchFailureResultForOp(d.Op, refusal)); err != nil {
			s.agentLifecycleLog.Error("reconcile: fail dispatch failed", "id", d.ID, "error", err)
		}
		if rec := s.dispatchMetrics; rec != nil {
			rec.IncFailed(ctx, 1, opAttr)
		}
		if s.events != nil {
			s.events.PublishDispatchDone(ctx, d.ID)
		}
		return
	}
	result, execErr := s.execDispatch(dispatchCtx, d)
	if execErr != nil {
		s.agentLifecycleLog.Warn("reconcile: dispatch op failed", append(initiatorLogArgs, "error", execErr)...)
		// The error text is execErr's text with a broker answer's code
		// and filtered message (dispatchFailureText), never its body:
		// nodes that predate the result envelope read only that column.
		if err := s.store.FailBrokerDispatch(ctx, d.ID, dispatchFailureText(execErr), dispatchFailureResultForOp(d.Op, execErr)); err != nil {
			s.agentLifecycleLog.Error("reconcile: fail dispatch failed", "id", d.ID, "error", err)
		}
		if rec := s.dispatchMetrics; rec != nil {
			rec.IncFailed(ctx, 1, opAttr)
		}
		if s.events != nil {
			s.events.PublishDispatchDone(ctx, d.ID)
		}
		return
	}
	if err := s.store.CompleteBrokerDispatch(ctx, d.ID, result); err != nil {
		s.agentLifecycleLog.Error("reconcile: complete dispatch failed", "id", d.ID, "error", err)
	}
	s.agentLifecycleLog.Info("reconcile: dispatch op completed", initiatorLogArgs...)
	if rec := s.dispatchMetrics; rec != nil {
		rec.IncDone(ctx, 1, opAttr)
		latencyMs := float64(time.Since(d.CreatedAt).Milliseconds())
		rec.RecordDispatchLatency(ctx, latencyMs, opAttr)
	}
	// Emit a slim completion event so originators waiting on
	// waitForDispatchDone wake up (design §6.3).
	if s.events != nil {
		s.events.PublishDispatchDone(ctx, d.ID)
	}
}

// drainPlacementConflictCode prefixes the error of a dispatch row the drain
// refused for the agent's placement (drainPlacementRefusal).
const drainPlacementConflictCode = "placement_conflict"

// drainPlacementRefusal is the drain loop's placement guard for row d: for
// a pinned agent, requirePinnedPlacement, and the row must have been queued
// for the agent's own Runtime Broker (rows are drained per Runtime Broker
// but executed against the agent's current one). It returns the refusal,
// or nil to execute the row. Rows of unpinned agents, rows with no agent,
// and rows whose agent row is gone or cannot be read now are left to their
// executor and the dispatcher's own placement backstop (which refuses an
// unpinned agent on a flat Runtime Broker with the executor's
// "dispatch <op>: ..." error, not a placement_conflict row).
func (s *Server) drainPlacementRefusal(ctx context.Context, d store.BrokerDispatch) *PlacementConflictError {
	if d.AgentID == "" {
		return nil
	}
	agent, err := s.store.GetAgent(ctx, d.AgentID)
	if err != nil || !agent.IsPinned() {
		return nil
	}
	if _, err := requirePinnedPlacement(ctx, s.store, agent); err != nil {
		var pc *PlacementConflictError
		if errors.As(err, &pc) {
			return pc
		}
		return nil
	}
	if d.BrokerID != agent.RuntimeBrokerID {
		return placementConflict(stalePinRefusal(agent,
			fmt.Sprintf("the queued dispatch names Runtime Broker %s", d.BrokerID)))
	}
	return nil
}

// executeDispatch runs a claimed dispatch intent's op via the LOCAL broker
// tunnel and returns its result JSON. The lifecycle cases (start/stop/restart)
// deserialize args from the dispatch row and call the local dispatcher, which
// delivers over the in-memory control-channel socket. Unknown ops fail cleanly
// (and are retryable).
func (s *Server) executeDispatch(ctx context.Context, d store.BrokerDispatch) (result string, err error) {
	ctx, span := tracer.Start(ctx, "hub.dispatch.execute")
	defer func() {
		if err != nil {
			span.SetStatus(codes.Error, err.Error())
		}
		span.End()
	}()
	span.SetAttributes(
		attribute.String("scion.dispatch.id", d.ID),
		attribute.String("scion.dispatch.op", d.Op),
		attribute.String("scion.agent.id", d.AgentID),
	)

	switch d.Op {
	case "start":
		return s.execDispatchStart(ctx, d)
	case "stop":
		return s.execDispatchStop(ctx, d)
	case "restart":
		return s.execDispatchRestart(ctx, d)
	case "delete":
		return s.execDispatchDelete(ctx, d)
	case "check_prompt":
		return s.execDispatchCheckPrompt(ctx, d)
	case "check_start_env":
		return execDispatchCheckStartEnv(ctx, s, d)
	case "finalize_env":
		return s.execDispatchFinalizeEnv(ctx, d)
	case "create":
		return s.execDispatchCreate(ctx, d)
	case brokerDispatchOpMessage:
		return s.execDispatchMessage(ctx, d)
	default:
		return "", fmt.Errorf("broker dispatch op %q not yet wired on this node", d.Op)
	}
}

func (s *Server) execDispatchStart(ctx context.Context, d store.BrokerDispatch) (string, error) {
	agent, err := s.resolveDispatchAgent(ctx, d)
	if err != nil {
		return "", err
	}
	if err := s.refuseQueuedStartForDelete(ctx, agent, "start"); err != nil {
		return "", err
	}
	defer s.beginLifecycleOp(agent.ID)()
	if err := s.refuseDispatchForInadmissibleGCPSA(ctx, agent, "start", d.ID); err != nil {
		return "", err
	}
	if err := s.checkWorkspaceMigrationClaim(ctx, agent.ProjectID); err != nil {
		return "", err
	}
	if err := s.refreshAgentWorkspaceForDispatch(ctx, agent); err != nil {
		return "", err
	}
	dispatcher := s.GetDispatcher()
	if dispatcher == nil {
		return "", fmt.Errorf("no dispatcher available")
	}
	var task string
	var resume bool
	var opts StartDispatchOptions
	if d.Args != "" {
		args, err := UnmarshalStartArgs(d.Args)
		if err != nil {
			return "", fmt.Errorf("unmarshal start args: %w", err)
		}
		task = args.Task
		resume = args.Resume
		opts.Async = args.Async
		opts.Kind = args.Kind
		opts.PriorPhase = args.PriorPhase
		opts.PriorStatus = args.PriorStatus
		opts.WakeForMessage = args.WakeForMessage
		opts.WakeReadyHoldTTL = args.WakeReadyHoldTTL
		if opts.WakeForMessage && opts.WakeReadyHoldTTL <= 0 {
			opts.WakeReadyHoldTTL = s.wakePendingResumeHoldTTL(ctx, agent)
		}
	}
	// The warning for secrets the start goes without is worded for the
	// requester, recorded on the row as its initiator (skippedSecretAudienceIsOwner).
	ctx = withDispatchRowInitiator(ctx, &d)
	ctx, warns := withDispatchWarnings(ctx)
	// A dispatcher that takes start options gets the intent's options (and
	// may return an accepted launch); any other runs the synchronous start
	// (ptone/scion#4669). Both calls stay in this function, which the
	// call-site and run-intent guards list.
	var res *StartDispatchResult
	if od, ok := dispatcher.(startOptionsDispatcher); ok {
		res, err = od.DispatchAgentStartWithOptions(ctx, agent, task, resume, opts)
	} else {
		err = dispatcher.DispatchAgentStart(ctx, agent, task, resume)
	}
	if err != nil {
		return "", fmt.Errorf("dispatch start: %w", err)
	}
	return s.lifecycleDispatchResult(ctx, agent.ID, warns, res.AcceptedLaunch(), agent.ContainerStatus), nil
}

// lifecycleDispatchResult is the result a completed start or restart row
// carries back to the requesting node (ptone/scion#3456): the dispatch
// warnings collected on this node, which a requester's response would
// otherwise never see, and whether a delete won after the broker start
// landed. The requester answers 409 delete_in_progress from its own re-read;
// DeleteWon only ends its wait for a success phase that will not come.
// launch is the asynchronous launch the start was accepted as, or nil for a
// synchronous start (ptone/scion#4669); it also ends the requester's wait.
func (s *Server) lifecycleDispatchResult(ctx context.Context, agentID string, warns *dispatchWarnings, launch *LaunchAccepted, containerStatus string) string {
	return marshalLifecycleResult(LifecycleDispatchResult{
		Warnings:        warns.Warnings(),
		DeleteWon:       s.deleteWonAfterLanding(ctx, agentID),
		Launch:          launch,
		ContainerStatus: containerStatus,
	})
}

// stopSupersededResult is the result recorded on a queued stop row that was
// not applied because a newer start or stop superseded it.
const stopSupersededResult = `{"superseded":true}`

// claimQueuedStop takes the stop-kind claim a queued stop recorded at
// intentAt is applied under. superseded reports a stop that must not be
// applied: the intent changed, or a start holds the agent's claim. A claim
// the stop itself superseded (supersedes, recorded when it was queued) does
// not block it: the stop is applied without a claim and then releases that
// claim. release releases the stop claim.
func (s *Server) claimQueuedStop(ctx context.Context, agent *store.Agent, intentAt time.Time, supersedes string) (release func(), superseded bool) {
	noop := func() {}
	claim, err := s.store.ClaimAgentStop(ctx, agent.ID, s.instanceID, intentAt, s.startClaimSettings().LeaseTTL)
	var held *store.ClaimHeldError
	switch {
	case err == nil:
		return func() {
			rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), claimReleaseTimeout)
			defer cancel()
			if _, err := s.store.ReleaseAgentStart(rctx, agent.ID, claim.ID, s.instanceID); err != nil {
				s.agentLifecycleLog.Warn("reconcile: releasing the queued stop's claim failed; the reaper will settle it", "agent_id", agent.ID, "error", err)
			}
		}, false
	case errors.As(err, &held) && supersedes != "" && held.ClaimID == supersedes && agent.RunIntentMatches(store.RunIntentStopped, intentAt):
		return noop, false
	case errors.Is(err, store.ErrClaimPredicate), errors.As(err, &held):
		return noop, true
	default:
		// The claim could not be read or written: fall back to the intent
		// check alone.
		s.agentLifecycleLog.Warn("reconcile: queued stop claim failed; applying on the intent check", "agent_id", agent.ID, "error", err)
		return noop, !agent.RunIntentMatches(store.RunIntentStopped, intentAt)
	}
}

func (s *Server) execDispatchStop(ctx context.Context, d store.BrokerDispatch) (string, error) {
	agent, err := s.resolveDispatchAgent(ctx, d)
	if err != nil {
		return "", err
	}
	var intentAt *time.Time
	var supersedes string
	if d.Args != "" {
		args, err := UnmarshalStopArgs(d.Args)
		if err != nil {
			return "", fmt.Errorf("unmarshal stop args: %w", err)
		}
		intentAt = args.IntentAt
		supersedes = args.SupersedesClaim
		if args.RunID != "" {
			// Stop the run the intent was queued for, not whatever run the
			// row names now (ptone/scion#2550). agent is this call's own
			// copy, loaded by resolveDispatchAgent above.
			agent.RunID = args.RunID
		}
	}
	// A stop queued while the broker was offline applies only while the
	// stop intent it was queued for is still the current one; a start or
	// stop recorded since then supersedes it. The check and the stop
	// dispatch run under a stop-kind start claim pinned to that intent: a
	// start cannot claim the agent until the stop is applied, and a start
	// claimed first wrote a newer intent, so the claim is refused and the
	// stop is not applied.
	if intentAt != nil {
		release, superseded := s.claimQueuedStop(ctx, agent, *intentAt, supersedes)
		if superseded {
			s.lifecycleLogger().Info("reconcile: queued stop superseded by a newer run intent or start; not applied",
				"id", d.ID, "agent_id", agent.ID, "run_intent", agent.RunIntent)
			return stopSupersededResult, nil
		}
		defer release()
	}
	defer s.beginLifecycleOp(agent.ID)()
	dispatcher := s.GetDispatcher()
	if dispatcher == nil {
		return "", fmt.Errorf("no dispatcher available")
	}
	if err := dispatcher.DispatchAgentStop(ctx, agent); err != nil {
		s.logStopRunMismatch(agent, "queued stop", err)
		return "", fmt.Errorf("dispatch stop: %w", err)
	}
	if intentAt != nil {
		// The queued stop has now been applied: release the per-broker
		// and per-project reservations as a direct stop does, and replace the stop_queued
		// container status and the queued-stop notice the offline stop set.
		// Both only while the row still holds the run the stop was queued
		// for (agent.RunID, the intent's run): a newer run keeps its state
		// and reservation (ptone/scion#2550).
		if agent.ContainerStatus == containerStatusStopQueued {
			recorded, err := s.recordStopStatus(ctx, agent.ID, agent.RunID, "queued stop", store.AgentStatusUpdate{
				ContainerStatus: "stopped",
				ClearMessageIf:  offlineStopMessage,
			})
			if err != nil {
				s.lifecycleLogger().Warn("reconcile: failed to update container status after queued stop",
					"id", d.ID, "agent_id", agent.ID, "error", err)
			}
			if recorded {
				cond := store.AgentReleaseCond{
					ExpectedRunID:    agent.RunID,
					NoStartKindClaim: true,
					NotCounted:       true,
				}
				_, _ = s.releaseBrokerQuotaIf(ctx, agent, cond)
				_, _ = s.releaseProjectQuotaIf(ctx, agent, cond)
			}
		} else if s.stopRunStillCurrent(ctx, agent.ID, agent.RunID, "queued stop") {
			// Guarded on the locked row (same run, no start-kind claim,
			// non-counted phase; StartClaimStop is permitted) so a racing
			// start keeps its reservations.
			cond := store.AgentReleaseCond{
				ExpectedRunID:    agent.RunID,
				NoStartKindClaim: true,
				NotCounted:       true,
			}
			_, _ = s.releaseBrokerQuotaIf(ctx, agent, cond)
			_, _ = s.releaseProjectQuotaIf(ctx, agent, cond)
		}
		// The start claim held when the stop was recorded is superseded
		// (compare-and-set on the stop's intent time, whatever the run). It
		// is released last: released before the status write and the quota
		// release, a new start could take it and then lose both to them.
		s.releaseSupersededClaim(ctx, agent.ID, supersedes, *intentAt)
	}
	return "", nil
}

func (s *Server) execDispatchRestart(ctx context.Context, d store.BrokerDispatch) (string, error) {
	agent, err := s.resolveDispatchAgent(ctx, d)
	if err != nil {
		return "", err
	}
	if err := s.refuseQueuedStartForDelete(ctx, agent, "restart"); err != nil {
		return "", err
	}
	defer s.beginLifecycleOp(agent.ID)()
	if err := s.refuseDispatchForInadmissibleGCPSA(ctx, agent, "restart", d.ID); err != nil {
		return "", err
	}
	if err := s.checkWorkspaceMigrationClaim(ctx, agent.ProjectID); err != nil {
		return "", err
	}
	if err := s.refreshAgentWorkspaceForDispatch(ctx, agent); err != nil {
		return "", err
	}
	dispatcher := s.GetDispatcher()
	if dispatcher == nil {
		return "", fmt.Errorf("no dispatcher available")
	}
	if d.Args != "" {
		args, err := UnmarshalRestartArgs(d.Args)
		if err != nil {
			return "", fmt.Errorf("unmarshal restart args: %w", err)
		}
		if args.PriorStatus != nil {
			ctx = withDispatchPriorStatus(ctx, args.PriorStatus)
		}
	}
	// The warning for secrets the restart goes without is worded for the
	// requester, recorded on the row as its initiator (skippedSecretAudienceIsOwner).
	ctx = withDispatchRowInitiator(ctx, &d)
	ctx, warns := withDispatchWarnings(ctx)
	if err := dispatcher.DispatchAgentRestart(ctx, agent); err != nil {
		return "", fmt.Errorf("dispatch restart: %w", err)
	}
	return s.lifecycleDispatchResult(ctx, agent.ID, warns, nil, agent.ContainerStatus), nil
}

// refuseDispatchForInadmissibleGCPSA applies the GCP service account
// admissibility rule before a reconciled start or restart is dispatched to a
// broker (ptone/scion#3177). On refusal it logs the refusal, moves the agent
// to PhaseError with the actionable reason, and returns the refusal error so
// the dispatch row fails without starting the agent.
func (s *Server) refuseDispatchForInadmissibleGCPSA(ctx context.Context, agent *store.Agent, action, dispatchID string) error {
	err := s.checkAgentGCPIdentityStartAdmissible(ctx, agent, action)
	if err == nil {
		return nil
	}
	var refusal *gcp.GCPIdentityStartRefusalError
	if !errors.As(err, &refusal) {
		s.agentLifecycleLog.Error("reconcile: GCP identity admissibility check failed",
			"id", dispatchID, "agent_id", agent.ID, "action", action, "error", err)
		return fmt.Errorf("gcp identity admissibility check: %w", err)
	}
	s.agentLifecycleLog.Warn("reconcile: dispatch refused, GCP identity assignment is not admissible; not dispatched",
		"id", dispatchID, "agent_id", agent.ID, "action", action, "sa_id", refusal.ServiceAccountID, "reason", refusal.Reason)
	var statusResult store.AgentStatusResult
	if uerr := s.store.UpdateAgentStatus(ctx, agent.ID, store.AgentStatusUpdate{
		Phase:   string(state.PhaseError),
		Message: refusal.Message,
		Result:  &statusResult,
	}); uerr != nil {
		s.agentLifecycleLog.Warn("reconcile: failed to record GCP identity refusal on agent",
			"id", dispatchID, "agent_id", agent.ID, "error", uerr)
	} else {
		s.publishAgentStatusFresh(ctx, agent, statusResult.PriorActivity)
	}
	return refusal
}

func (s *Server) execDispatchDelete(ctx context.Context, d store.BrokerDispatch) (string, error) {
	var args *DeleteDispatchArgs
	if d.Args != "" {
		var err error
		if args, err = UnmarshalDeleteArgs(d.Args); err != nil {
			return "", fmt.Errorf("unmarshal delete args: %w", err)
		}
	}
	agent, err := s.resolveDispatchAgent(ctx, d)
	if errors.Is(err, store.ErrNotFound) {
		// The row is gone, as after a project delete. A claimless intent
		// that records its target is still sent from the intent alone
		// (ptone/scion#3665); any other intent fails, as before.
		if target, ok := deleteIntentTargetAgent(d, args); ok {
			if pin := args.Target.Pin; pin != nil {
				// The pin the intent recorded: the dispatcher's
				// placement check compares it with the Runtime Broker
				// row as it is now (ptone/scion#4957).
				target.PinnedRuntimeBrokerID = pin.RuntimeBrokerID
				target.PinnedRuntimeTargetID = pin.RuntimeTargetID
				target.PinnedRuntimeTargetType = pin.RuntimeTargetType
			} else {
				// No pin recorded (an unpinned agent, or an intent
				// written by an older hub): inferred from the row.
				s.pinRowlessDeleteTarget(ctx, target)
			}
			agent, err = target, nil
		}
	}
	if err != nil {
		return "", err
	}
	dispatcher := s.GetDispatcher()
	if dispatcher == nil {
		return "", fmt.Errorf("no dispatcher available")
	}
	var deleteFiles, removeBranch, softDelete bool
	var deletedAt, intentNotAfter time.Time
	var claim int64
	if args != nil {
		deleteFiles = args.DeleteFiles
		removeBranch = args.RemoveBranch
		softDelete = args.SoftDelete
		deletedAt = args.DeletedAt
		claim = args.Claim
		intentNotAfter = args.NotAfter
		applyDeleteIntentRuns(agent, args)
		if args.PurgeRetained {
			ctx = withPurgeRetained(ctx)
		}
		if args.Force {
			ctx = api.ContextWithForceDelete(ctx)
		}
		if args.CaptureHold {
			if err := s.checkBrokerCaptureHoldCapability(ctx, agent); err != nil {
				return "", err
			}
			ctx = withCaptureHold(ctx)
		}
	}
	// A delete engine's intent applies only while the claim it was created
	// under is still the row's current claim, live or failed in_doubt (see
	// deferredDeleteDeadline): the engine may have died, its lease lapsed
	// and the user started the agent again since (ptone/scion#2906). A
	// stale intent is dropped without dispatching; failing it (rather than
	// completing it) keeps a waiting engine from reading it as a teardown
	// that ran. The deadline sent to the broker is computed now, not when
	// the intent was written.
	//
	// The broker gets the intent's run ID (applyDeleteIntentRuns), not the
	// re-read row's. The intent's previous runs (ptone/scion#3097) are
	// deleted by the same DispatchAgentDelete call under this fence, so
	// each previous-run delete carries the same notAfter and a stale intent
	// deletes none of them.
	if claim != 0 {
		notAfter, ok := deferredDeleteDeadline(ctx, agent, claim, deleteClock())
		if !ok {
			s.agentLifecycleLog.Info("reconcile: deferred delete intent's claim is no longer current; dropped",
				"id", d.ID, "agent_id", agent.ID, "intent_claim", claim, "row_claim", agent.DeletionClaim,
				"deletion_state", agent.DeletionState, "deletion_code", agent.DeletionCode)
			return "", fmt.Errorf("%w (intent claim %d, row claim %d)", errStaleDeleteDispatch, claim, agent.DeletionClaim)
		}
		ctx = withDeleteDispatchFence(ctx, deleteDispatchFence{claim: claim, notAfter: notAfter})
	} else if !intentNotAfter.IsZero() {
		// A claimless intent carries the notAfter fixed when it was
		// written (ptone/scion#3674). Past it, the intent is dropped
		// without dispatching; before it, the broker gets it and refuses
		// the delete if it arrives late.
		if deleteClock().After(intentNotAfter) {
			s.logStaleClaimlessDelete(d, agent, intentNotAfter, "hub")
			return "", fmt.Errorf("%w (intent notAfter %s passed)", errStaleDeleteDispatch, intentNotAfter.UTC().Format(time.RFC3339))
		}
		ctx = withDeleteDispatchFence(ctx, deleteDispatchFence{notAfter: intentNotAfter})
	}
	if err := dispatcher.DispatchAgentDelete(ctx, agent, deleteFiles, removeBranch, softDelete, deletedAt); err != nil {
		if claim == 0 && !intentNotAfter.IsZero() && isStaleDeleteDispatch(err) {
			s.logStaleClaimlessDelete(d, agent, intentNotAfter, "broker")
		}
		if isStaleDeleteDispatch(err) && !errors.Is(err, errStaleDeleteDispatch) {
			// Keep the marker in the row's error text for the originating node.
			return "", fmt.Errorf("dispatch delete: %w: %w", errStaleDeleteDispatch, err)
		}
		return "", fmt.Errorf("dispatch delete: %w", err)
	}
	// The intent ran. If its delete ended in_doubt, finish it now, before
	// the drain marks the intent done (ptone/scion#2882).
	s.finalizeInDoubtDelete(ctx, agent.ID, args)
	return "", nil
}

// deleteIntentTargetAgent builds the agent a delete intent names from the
// intent alone, for when its row is gone (ptone/scion#3665). Only a
// claimless intent that records its target qualifies: an engine's intent
// needs the row to check its claim, and an intent without a target
// (written by an older hub) has nothing to send. The target's broker
// must be the one whose queue is being drained (d.BrokerID), so an intent
// is never sent to a different broker. The delete path reads only the
// fields set here (the ID for logging, the broker, the recorded runtime,
// the project and slug) and the runs applyDeleteIntentRuns sets; a lookup
// of the project's path finds nothing, as for a direct delete after the
// project is gone.
func deleteIntentTargetAgent(d store.BrokerDispatch, args *DeleteDispatchArgs) (*store.Agent, bool) {
	if args == nil || args.Claim != 0 || args.Target == nil || args.Target.BrokerID == "" || args.Target.Slug == "" {
		return nil, false
	}
	if args.Target.BrokerID != d.BrokerID {
		return nil, false
	}
	return &store.Agent{
		ID:              d.AgentID,
		Slug:            args.Target.Slug,
		ProjectID:       args.Target.ProjectID,
		RuntimeBrokerID: args.Target.BrokerID,
		Runtime:         args.Target.Runtime,
	}, true
}

// deleteIntentPinOf is the pin a delete intent records for agent
// (DeleteIntentTarget.Pin): nil when the agent is not pinned.
func deleteIntentPinOf(agent *store.Agent) *DeleteIntentPin {
	if !agent.IsPinned() {
		return nil
	}
	return &DeleteIntentPin{
		RuntimeBrokerID:   agent.PinnedRuntimeBrokerID,
		RuntimeTargetID:   agent.PinnedRuntimeTargetID,
		RuntimeTargetType: agent.PinnedRuntimeTargetType,
	}
}

// pinRowlessDeleteTarget gives a rowless delete target
// (deleteIntentTargetAgent) whose intent recorded no pin (an unpinned
// agent, or an intent written by an older hub) the pin of its Runtime
// Broker when that row is flat. The intent names exactly that Runtime Broker (d.BrokerID), and a
// flat Runtime Broker serves one runtime target that never changes, so
// this is the agent's saved placement, not a guess; without it the
// dispatcher's placement backstop would read the target as an unpinned
// agent on a flat row and refuse it. Any read failure leaves the target
// unpinned, and the backstop decides.
func (s *Server) pinRowlessDeleteTarget(ctx context.Context, agent *store.Agent) {
	broker, err := s.store.GetRuntimeBroker(ctx, agent.RuntimeBrokerID)
	if err != nil || !broker.IsFlat() {
		return
	}
	agent.PinnedRuntimeBrokerID = broker.ID
	agent.PinnedRuntimeTargetID = broker.RuntimeTarget.ID
	agent.PinnedRuntimeTargetType = broker.RuntimeTarget.Type
}

// logStaleClaimlessDelete records a claimless delete intent that was not
// acted on because its notAfter passed (ptone/scion#3674), found stale by
// the executing hub or by the broker. Its runtime entries stay on the
// broker, so it is a warning.
func (s *Server) logStaleClaimlessDelete(d store.BrokerDispatch, agent *store.Agent, notAfter time.Time, by string) {
	s.agentLifecycleLog.Warn("reconcile: claimless deferred delete intent was stale; nothing was deleted",
		"id", d.ID, "agent_id", agent.ID, "agent", agent.Slug, "broker", agent.RuntimeBrokerID,
		"not_after", notAfter, "refused_by", by)
}

// applyDeleteIntentRuns points agent (execDispatchDelete's own copy of the
// row) at the runs a delete intent was written for (ptone/scion#2550): an
// intent that records its run ID deletes exactly that run and the previous
// runs it lists, even none, whatever the row records now, so an intent
// written for run A never deletes a run B started since. An intent with no
// run ID (written by an older hub, or for an agent with no run ID) keeps
// the row's run, and the row's previous runs unless it lists its own, as
// before.
func applyDeleteIntentRuns(agent *store.Agent, args *DeleteDispatchArgs) {
	if args.RunID != "" {
		agent.RunID = args.RunID
		agent.PreviousRunIDs = append([]string(nil), args.PreviousRunIDs...)
		return
	}
	if len(args.PreviousRunIDs) > 0 {
		agent.PreviousRunIDs = args.PreviousRunIDs
	}
}

func (s *Server) execDispatchCheckPrompt(ctx context.Context, d store.BrokerDispatch) (string, error) {
	agent, err := s.resolveDispatchAgent(ctx, d)
	if err != nil {
		return "", err
	}
	dispatcher := s.GetDispatcher()
	if dispatcher == nil {
		return "", fmt.Errorf("no dispatcher available")
	}
	hasPrompt, err := dispatcher.DispatchCheckAgentPrompt(ctx, agent)
	if err != nil {
		return "", fmt.Errorf("dispatch check_prompt: %w", err)
	}
	result, err := json.Marshal(CheckPromptResult{HasPrompt: hasPrompt})
	if err != nil {
		return "", fmt.Errorf("marshal check_prompt result: %w", err)
	}
	return string(result), nil
}

func execDispatchCheckStartEnv(ctx context.Context, s *Server, d store.BrokerDispatch) (string, error) {
	agent, err := s.resolveDispatchAgent(ctx, d)
	if err != nil {
		return "", err
	}
	dispatcher := s.GetDispatcher()
	if dispatcher == nil {
		return "", fmt.Errorf("no dispatcher available")
	}
	checker, ok := dispatcher.(startEnvCheckDispatcher)
	if !ok {
		return "", nil
	}
	preview := previewPendingConfigForRestart(ctx, s, agent)
	if err := checker.CheckStartEnv(ctx, preview); err != nil {
		return "", err
	}
	return "", nil
}

func (s *Server) execDispatchFinalizeEnv(ctx context.Context, d store.BrokerDispatch) (string, error) {
	agent, err := s.resolveDispatchAgent(ctx, d)
	if err != nil {
		return "", err
	}
	dispatcher := s.GetDispatcher()
	if dispatcher == nil {
		return "", fmt.Errorf("no dispatcher available")
	}
	var env map[string]string
	if d.Args != "" {
		args, err := UnmarshalFinalizeEnvArgs(d.Args)
		if err != nil {
			return "", fmt.Errorf("unmarshal finalize_env args: %w", err)
		}
		env = args.Env
		if len(args.HomeFiles) > 0 {
			ctx = WithCreateHomeFiles(ctx, args.HomeFiles)
		}
	}
	if err := s.checkWorkspaceMigrationClaim(ctx, agent.ProjectID); err != nil {
		return "", err
	}
	if err := s.refreshAgentWorkspaceForDispatch(ctx, agent); err != nil {
		return "", err
	}
	ctx, warns := withDispatchWarnings(ctx)
	// The requesting node keeps the agent when its wait for this
	// dispatch expires (ErrDispatchFailed, an unknown outcome), so an
	// unknown outcome here keeps the credential too; a definite failure
	// still revokes (ptone/scion#4817).
	finalized, err := dispatcher.DispatchFinalizeEnv(withKeepCredentialOnUnknownOutcome(ctx), agent, env)
	if err != nil {
		return "", fmt.Errorf("dispatch finalize_env: %w", err)
	}
	result, err := json.Marshal(FinalizeEnvResult{
		Success:              true,
		Launch:               finalized.AcceptedLaunch(),
		Warnings:             warns.Warnings(),
		GatheredAsNeededKeys: agentGatheredAsNeededKeys(agent),
		Phase:                agent.Phase,
		ContainerStatus:      agent.ContainerStatus,
		Activity:             agent.Activity,
		RuntimeState:         agent.RuntimeState,
	})
	if err != nil {
		return "", fmt.Errorf("marshal finalize_env result: %w", err)
	}
	return string(result), nil
}

func (s *Server) execDispatchCreate(ctx context.Context, d store.BrokerDispatch) (string, error) {
	agent, err := s.resolveDispatchAgent(ctx, d)
	if err != nil {
		return "", err
	}
	dispatcher := s.GetDispatcher()
	if dispatcher == nil {
		return "", fmt.Errorf("no dispatcher available")
	}
	if d.Args != "" {
		args, err := UnmarshalCreateArgs(d.Args)
		if err != nil {
			return "", fmt.Errorf("unmarshal create args: %w", err)
		}
		if len(args.HomeFiles) > 0 {
			ctx = WithCreateHomeFiles(ctx, args.HomeFiles)
		}
	}
	if err := s.checkWorkspaceMigrationClaim(ctx, agent.ProjectID); err != nil {
		return "", err
	}
	if err := s.refreshAgentWorkspaceForDispatch(ctx, agent); err != nil {
		return "", err
	}
	ctx, warns := withDispatchWarnings(ctx)
	// The requesting node keeps the agent when its wait for this
	// dispatch expires (ErrDispatchFailed, an unknown outcome), so an
	// unknown outcome here keeps the credential too; a definite failure
	// still revokes, and the requester revokes when it rolls back
	// (ptone/scion#4817).
	created, err := dispatcher.DispatchAgentCreateWithGather(withKeepCredentialOnUnknownOutcome(ctx), agent)
	if err != nil {
		return "", fmt.Errorf("dispatch create: %w", err)
	}
	cr := CreateWithGatherResult{
		EnvRequirements:      created.EnvRequirements(),
		Launch:               created.AcceptedLaunch(),
		Warnings:             warns.Warnings(),
		GatheredAsNeededKeys: agentGatheredAsNeededKeys(agent),
		Phase:                agent.Phase,
		ContainerStatus:      agent.ContainerStatus,
		Activity:             agent.Activity,
		RuntimeState:         agent.RuntimeState,
	}
	result, err := json.Marshal(cr)
	if err != nil {
		return "", fmt.Errorf("marshal create result: %w", err)
	}
	return string(result), nil
}

// execDispatchMessage executes a cross-node message dispatch (op "message",
// ptone/scion#9944) on the hub replica that owns the target broker's control
// channel. It preserves the full StructuredMessage, AttachmentPlan, and hub
// message ID (withDispatchMessageID) so Conduit row binding and fresh
// attachment capability issuance work identically to local dispatch.
//
// Idempotency / stale-dispatch guard:
//   - If the dispatch row's DeadlineAt has already passed, the caller has
//     timed out and must not trigger a late delivery.
//   - If args.MessageID names a persisted message row that is already
//     delivered, delivering, or partial, this returns nil without re-sending
//     (no duplicate delivery).
//   - If the row was already moved to failed, deferred, or awaiting_session
//     (e.g. caller timed out and marked it failed), this skips dispatch.
//
// resolveMessageDispatchTimeout computes the local relative timeout for an
// incoming forwarded "message" broker_dispatch row, returning (timeout, ok).
// It returns ok=false when deadlineAt has already passed relative to refNow.
//
// Clock-skew tolerance and waiter-window capping:
//   - Both sides anchor broker_dispatch.deadline_at to store.DBNow when
//     available, eliminating forward and backward wall-clock skew between HA
//     hub replicas.
//   - The owning hub passes the returned relative duration to
//     context.WithTimeout rather than passing the remote DeadlineAt to
//     context.WithDeadline, so skew between the owning hub's local clock and
//     the DB/originator clock cannot shorten or stretch the broker send.
//   - Even against a mixed-version originator with a skewed or uncapped
//     DeadlineAt, the returned timeout is clamped to both timeoutMS (when
//     positive) and maxWindow (messageDispatchWaitTimeout).
func resolveMessageDispatchTimeout(deadlineAt *time.Time, timeoutMS int64, refNow time.Time, maxWindow time.Duration) (time.Duration, bool) {
	var rem time.Duration
	hasBound := false

	if deadlineAt != nil {
		rem = deadlineAt.Sub(refNow)
		if rem <= 0 {
			return 0, false
		}
		hasBound = true
	}

	if timeoutMS > 0 {
		rel := time.Duration(timeoutMS) * time.Millisecond
		if !hasBound || rel < rem {
			rem = rel
			hasBound = true
		}
	}

	if maxWindow > 0 && (!hasBound || rem > maxWindow) {
		rem = maxWindow
		hasBound = true
	}

	if !hasBound {
		return 0, true
	}
	return rem, true
}

func (s *Server) execDispatchMessage(ctx context.Context, d store.BrokerDispatch) (string, error) {
	args, err := UnmarshalMessageArgs(d.Args)
	if err != nil {
		return "", fmt.Errorf("unmarshal message args: %w", err)
	}
	refNow := dispatchClockNow(ctx, s.store, time.Now())
	rem, ok := resolveMessageDispatchTimeout(d.DeadlineAt, args.TimeoutMS, refNow, messageDispatchWaitTimeout)
	if !ok {
		return "", fmt.Errorf("message dispatch expired before execution: %w", ErrBrokerTimeout)
	}
	agent, err := s.resolveDispatchAgent(ctx, d)
	if err != nil {
		return "", err
	}
	if agent.RuntimeBrokerID == "" {
		return "", fmt.Errorf("agent %s has no runtime broker", agent.ID)
	}
	if args.MessageID != "" {
		msgRow, gerr := s.store.GetMessage(ctx, args.MessageID)
		if gerr == nil && msgRow != nil {
			switch msgRow.DispatchState {
			case store.MessageDispatchDelivered, store.MessageDispatchDelivering, store.MessageDispatchPartial:
				return "", nil
			case store.MessageDispatchFailed, store.MessageDispatchDeferred, store.MessageDispatchAwaitingSession, store.MessageDispatchNotApplicable:
				return "", fmt.Errorf("message %s is %s; skipping stale cross-node dispatch", args.MessageID, msgRow.DispatchState)
			}
		}
	}
	// A held agent (ptone/scion#3433) is never delivered to. Surface as
	// *errAgentIdleSuspending so the originating hub maps it to 409 rather
	// than a generic 500.
	if held, err := s.agentHeld(ctx, agent.ID); err != nil {
		return "", fmt.Errorf("agent %s hold lookup: %w", agent.ID, err)
	} else if held {
		heldAgent := *agent
		heldAgent.Phase = string(state.PhaseSuspended)
		return "", &errAgentIdleSuspending{agent: &heldAgent}
	}
	dispatcher := s.GetDispatcher()
	if dispatcher == nil {
		return "", fmt.Errorf("no dispatcher available for message delivery")
	}

	sm := args.RehydratedStructuredMessage()
	dispatchCtx := withNoCrossNodeForward(ctx)
	if args.MessageID != "" {
		dispatchCtx = withDispatchMessageID(dispatchCtx, args.MessageID)
	}
	if rem > 0 {
		var cancel context.CancelFunc
		dispatchCtx, cancel = context.WithTimeout(dispatchCtx, rem)
		defer cancel()
	}

	// Replay the exact layer that was forwarded: the originating hub already
	// applied holdOrDispatch (or intentionally bypassed it during hold
	// re-drive, where the redrive-lease marker stays present).
	if err := dispatchMarkedAgentMessage(dispatchCtx, s.deliveryMarker(), nil, nil, dispatcher, agent, args.Message, args.Interrupt, sm); err != nil {
		return "", fmt.Errorf("dispatch message: %w", err)
	}
	return "", nil
}

// resolveDispatchAgent loads the agent from the store by slug (used as the
// identifier in the dispatch row's AgentSlug field, matching the runtime
// broker's slug-based addressing).
func (s *Server) resolveDispatchAgent(ctx context.Context, d store.BrokerDispatch) (*store.Agent, error) {
	if d.AgentID != "" {
		agent, err := s.store.GetAgent(ctx, d.AgentID)
		if err != nil {
			return nil, fmt.Errorf("resolve agent %s: %w", d.AgentID, err)
		}
		return agent, nil
	}
	return nil, fmt.Errorf("dispatch row has no agent ID")
}
