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
	"log/slog"
	"os"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// The start-claim reaper (a singleton, every minute) moves start claims on
// when their holder cannot: it demotes a live claim whose lease expired to
// unconfirmed, and releases an unconfirmed claim once the runtime shows the
// start's outcome. It never releases on time alone: an offline broker, or
// one with no fresh complete inventory of the agent's target, keeps the
// claim. Agents with an active launch are left to the launch.

// unconfirmedStopInterval rate-limits the reaper's stop of a container that
// an unconfirmed start left running past its hold.
const unconfirmedStopInterval = 2 * time.Minute

// unconfirmedObservationLag is how long after a claim became unconfirmed an
// inventory must have been received to show the start's outcome: one
// heartbeat interval, which covers a heartbeat the broker had already
// assembled before the start was cancelled. A variable for tests.
var unconfirmedObservationLag = observationFreshness

// startClaimReaperHandler is the scheduler entry point.
func (s *Server) startClaimReaperHandler() func(ctx context.Context) {
	return func(ctx context.Context) { s.reapStartClaims(ctx) }
}

// reaperBrokerView is what the reaper reads once per broker per tick.
// deleted is set, with no broker and no inventory, only when the broker row
// is confirmed gone (store.ErrNotFound): its unconfirmed claims are released
// (reapUnconfirmedStartClaim). Everywhere else a deleted view is treated as
// no view (usableView).
type reaperBrokerView struct {
	broker  *store.RuntimeBroker
	inv     map[string]time.Time
	deleted bool
}

// usableView returns view, or nil when there is none or its broker is
// deleted.
func usableView(view *reaperBrokerView) *reaperBrokerView {
	if view == nil || view.deleted {
		return nil
	}
	return view
}

func (s *Server) reapStartClaims(ctx context.Context) {
	agents, err := s.store.ListAgentsWithStartClaim(ctx)
	if err != nil {
		slog.Warn("Start claim reaper: listing claims failed", "error", err)
		return
	}
	now, err := s.store.StoreClock(ctx)
	if err != nil {
		slog.Warn("Start claim reaper: reading the store clock failed", "error", err)
		return
	}
	holds := s.startClaimSettings().Holds()
	ids := make([]string, 0, len(agents))
	for _, a := range agents {
		ids = append(ids, a.ID)
	}
	obs, err := s.store.GetRecoveryObservations(ctx, ids)
	if err != nil {
		slog.Warn("Start claim reaper: reading observations failed", "error", err)
		return
	}
	views := map[string]*reaperBrokerView{}
	defer s.reapProvisionedStartsLeftRunning(ctx, now, holds, views)
	for _, a := range agents {
		view, ok := views[a.RuntimeBrokerID]
		if !ok {
			view = s.reaperBrokerView(ctx, a.RuntimeBrokerID)
			views[a.RuntimeBrokerID] = view
		}
		s.reapStartClaim(ctx, a, now, holds, view, obs[a.ID])
	}
}

func (s *Server) reaperBrokerView(ctx context.Context, brokerID string) *reaperBrokerView {
	if brokerID == "" {
		return nil
	}
	b, err := s.store.GetRuntimeBroker(ctx, brokerID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return &reaperBrokerView{deleted: true}
		}
		slog.Warn("Start claim reaper: reading the broker failed; its claims are kept this round", "broker_id", brokerID, "error", err)
		return nil
	}
	rows, err := s.store.ListBrokerTargetInventory(ctx, brokerID)
	if err != nil {
		slog.Warn("Start claim reaper: reading the broker's inventory failed; its claims are kept this round", "broker_id", brokerID, "error", err)
		return nil
	}
	return &reaperBrokerView{
		broker: b,
		inv:    targetInventoryTimes(rows),
	}
}

// reapStartClaim applies the reaper rules to one claim.
func (s *Server) reapStartClaim(ctx context.Context, a *store.Agent, now time.Time, holds store.StartClaimHolds, view *reaperBrokerView, obs store.RecoveryObservationRecord) {
	if a.LaunchState == store.LaunchStateActive {
		return // the launch owns liveness and settles the claim when it ends
	}
	if claimPairsWithEndedLaunch(a) {
		if changed, err := s.store.SettleEndedLaunchClaim(ctx, a.ID, a.StartClaimID); err != nil || changed {
			if err != nil {
				slog.Warn("Start claim reaper: settling the claim of an ended launch failed", "agent_id", a.ID, "claim_id", a.StartClaimID, "error", err)
			} else {
				s.releaseSlotIfIdle(ctx, a.ID)
				s.releaseProjectSlotIfIdle(ctx, a.ID)
			}
			return
		}
	}
	switch a.StartClaimState {
	case store.StartClaimLive:
		if a.StartClaimLeaseUntil != nil && a.StartClaimLeaseUntil.Before(now) {
			if _, err := s.store.DemoteExpiredStartClaim(ctx, a.ID, a.StartClaimID, holds); err != nil {
				slog.Warn("Start claim reaper: demote failed", "agent_id", a.ID, "error", err)
			}
		}
	case store.StartClaimUnconfirmed:
		s.reapUnconfirmedStartClaim(ctx, a, now, holds, view, obs)
	}
}

// claimPairsWithEndedLaunch reports whether a's start claim is linked to
// a's launch and is the claim kind that launch settles: a create launch
// its create claim, a start launch its user claim, a restart launch its
// restart claim (the store's pairing, ptone/scion#4669). The launch has
// ended (the caller checked), so the reaper settles the claim by the
// launch's end, as the launch's terminal write would have. Start and
// restart launches exist once asynchronous start is on.
func claimPairsWithEndedLaunch(a *store.Agent) bool {
	if a.StartClaimLaunchID == "" || a.StartClaimLaunchID != a.LaunchID {
		return false
	}
	switch a.LaunchKind {
	case store.LaunchKindStart:
		return a.StartClaimKind == store.StartClaimUser
	case store.LaunchKindRestart:
		return a.StartClaimKind == store.StartClaimRestart
	default:
		return a.StartClaimKind == store.StartClaimCreate
	}
}

// startReportedRunning reports whether the agent reported running after its
// claim became unconfirmed: the start succeeded after all. last_seen is
// written on the hub process clock, so on Postgres this compares across
// clocks; the error is the clock skew between hub and database.
func startReportedRunning(a *store.Agent) bool {
	return a.Phase == string(state.PhaseRunning) && a.StartClaimUnconfirmedAt != nil &&
		!a.LastSeen.Before(*a.StartClaimUnconfirmedAt)
}

// reapUnconfirmedStartClaim releases an unconfirmed claim when the agent
// reported running, or when a fresh complete inventory received at least
// one heartbeat interval after the claim became unconfirmed shows nothing
// running and (for a broker that reports them) no start in flight. Past
// the hold, a container still present is stopped with normal grace; the
// claim is released once a later inventory shows it gone.
func (s *Server) reapUnconfirmedStartClaim(ctx context.Context, a *store.Agent, now time.Time, holds store.StartClaimHolds, view *reaperBrokerView, obs store.RecoveryObservationRecord) {
	release := func(why string) {
		if ok, err := s.store.ReleaseUnconfirmedStart(ctx, a.ID, a.StartClaimID); err != nil {
			slog.Warn("Start claim reaper: release failed", "agent_id", a.ID, "error", err)
		} else if ok {
			s.claimStops.Delete(a.ID)
			slog.Info("Start claim reaper: released an unconfirmed start claim", "agent_id", a.ID, "kind", a.StartClaimKind, "reason", why)
			s.releaseSlotIfIdle(ctx, a.ID)
			s.releaseProjectSlotIfIdle(ctx, a.ID)
		}
	}
	if view != nil && view.deleted {
		// The agent's Runtime Broker is confirmed deregistered: no report
		// can show this start's outcome any more. Release the unconfirmed
		// claim (of any kind), audited. A live claim never reaches here: it
		// is demoted on lease expiry first. The slot is normally freed by
		// the sweep's deregistered-scope pass: the agent row still reads a
		// counted phase, so the releaseSlotIfIdle that follows the release
		// frees it only for an agent already at rest.
		s.releaseClaimOfDeregisteredBroker(ctx, a)
		return
	}
	if view == nil || a.StartClaimUnconfirmedAt == nil {
		return
	}
	if obs.Target == "" || obs.Target != reaperTarget(a, view) ||
		!observationFresh(obs, view.inv, now) {
		return // no fresh inventory of the target: keep the claim
	}
	// The start succeeded after all: the agent reported running since the
	// claim became unconfirmed, and a fresh inventory taken after that
	// lists its container running. Stop claims are excluded: a container
	// still running means the stop has not yet taken effect, so the stop
	// claim stays held until an inventory shows it gone.
	// (A present_running observation is what success means. The state check
	// also keeps this rule from overlapping the "nothing running" rule
	// below, which releases absent or terminal observations by itself.)
	if a.StartClaimKind != store.StartClaimStop && startReportedRunning(a) && obs.State == store.ObservedPresentRunning && !obs.InFlight &&
		!obs.ObservedAt.Before(a.StartClaimUnconfirmedAt.Add(unconfirmedObservationLag)) {
		release("agent reported running")
		return
	}
	// In flight: the broker lists the start (trusted only from a broker
	// that reports starts in flight; an older broker never sends the list)
	// or the hub has a create, start or restart queued for it (always
	// trusted). Both are recorded in observed_in_flight; a broker without
	// the capability can only have set it through the hub's queue.
	inFlight := obs.InFlight
	gone := obs.State == store.ObservedAbsent || obs.State == store.ObservedPresentTerminal
	if gone && !inFlight && !obs.ObservedAt.Before(a.StartClaimUnconfirmedAt.Add(unconfirmedObservationLag)) {
		// Revoked before the release, while the claim still refuses
		// other starts, so the revoke cannot reach a newer start's
		// credential.
		s.revokeUnconfirmedCreateCredential(ctx, a)
		release("runtime shows nothing running")
		if a.Phase == string(state.PhaseCreated) && a.RunIntent == store.RunIntentRunning && a.RunIntentAt != nil {
			s.settleFailedProvisionedStart(ctx, a.ID, *a.RunIntentAt, provisionedStartNotCompletedMessage)
		}
		return
	}
	if exp, ok := holds.HoldExpiry(a); ok && !now.Before(exp) && (obs.State == store.ObservedPresentRunning || inFlight) {
		s.stopUnconfirmedStart(ctx, a.ID, a.StartClaimID)
	}
}

// releaseClaimOfDeregisteredBroker releases a's unconfirmed claim because
// its Runtime Broker is confirmed deregistered, with an audit event.
func (s *Server) releaseClaimOfDeregisteredBroker(ctx context.Context, a *store.Agent) {
	ok, err := s.store.ReleaseUnconfirmedStart(ctx, a.ID, a.StartClaimID)
	if err != nil {
		slog.Warn("Start claim reaper: release failed", "agent_id", a.ID, "error", err)
		return
	}
	if !ok {
		return
	}
	s.claimStops.Delete(a.ID)
	slog.Warn("Start claim reaper: start claim released: Runtime Broker deregistered; runtime state unknown",
		"agent_id", a.ID, "runtime_broker_id", a.RuntimeBrokerID, "claim_id", a.StartClaimID, "kind", a.StartClaimKind)
	s.writeCapacityAudit(ctx, auditStartClaimBrokerDeregistered, a.ID, capacityAuditSummary{
		Reason:          "start claim released: Runtime Broker " + a.RuntimeBrokerID + " deregistered; runtime state unknown",
		RuntimeBrokerID: a.RuntimeBrokerID,
		ClaimID:         a.StartClaimID,
		ClaimKind:       string(a.StartClaimKind),
	})
	s.releaseSlotIfIdle(ctx, a.ID)
	s.releaseProjectSlotIfIdle(ctx, a.ID)
}

// revokeUnconfirmedCreateCredential revokes the credential of a create
// whose start claim a is about to be released because nothing came up. A
// create whose dispatch outcome was unknown kept its credential for a
// start that might still come up (keepUnknownOutcomeStart); nothing did,
// so it is revoked, as a failed create or a delete would
// (ptone/scion#4817). It acts only on a create claim, and only while that
// same claim (a.StartClaimID) is still held unconfirmed: while it is, no
// other start can claim the agent and mint a credential, so the revoke
// reaches only this create's.
func (s *Server) revokeUnconfirmedCreateCredential(ctx context.Context, a *store.Agent) {
	if a.StartClaimKind != store.StartClaimCreate || a.StartClaimID == "" {
		return
	}
	cur, err := s.store.GetAgent(ctx, a.ID)
	if err != nil || cur.StartClaimID != a.StartClaimID || cur.StartClaimState != store.StartClaimUnconfirmed {
		return
	}
	revokeAgentCredentialsBestEffort(ctx, s.store, a.ID, agentCredentialRevokeReasonCreateFailed)
}

// reaperTarget is the target the reaper reads an agent's observation on:
// its recorded or expected target, or the broker's only complete target.
func reaperTarget(a *store.Agent, view *reaperBrokerView) string {
	if t := observationTarget(a); t != "" {
		return t
	}
	if len(view.inv) == 1 {
		for t := range view.inv {
			return t
		}
	}
	return ""
}

// stopUnconfirmedStart stops, with normal grace, a container an unconfirmed
// start left running past its hold. It does not change run intent. The stop
// is sent from its own goroutine, so one slow broker does not age the rest
// of the tick, and only after the same unconfirmed claim (claimID) is
// swapped for a stop-kind claim under the row lock: a stop never reaches a
// newer start's container, and no start can begin while the stop runs.
func (s *Server) stopUnconfirmedStart(ctx context.Context, agentID, claimID string) {
	if last, ok := s.claimStops.Load(agentID); ok && time.Since(last.(time.Time)) < unconfirmedStopInterval {
		return
	}
	dispatcher := s.GetDispatcher()
	if dispatcher == nil {
		return
	}
	s.claimStops.Store(agentID, time.Now())
	go func() {
		stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
		defer cancel()
		// Swap the unconfirmed claim for a live stop-kind claim first: only
		// while the same unconfirmed claim is held (a released or newer claim
		// refuses it), and no start can claim the agent until the stop is
		// applied. The stop claim then stays held, unconfirmed, until an
		// inventory shows the container gone, like the claim it replaced.
		cfg := s.startClaimSettings()
		stop, err := s.store.ConvertUnconfirmedToStop(stopCtx, agentID, claimID, s.instanceID, cfg.LeaseTTL)
		if err != nil {
			return
		}
		defer func() {
			rctx, cancel := context.WithTimeout(context.WithoutCancel(stopCtx), claimReleaseTimeout)
			defer cancel()
			if _, err := s.store.MarkStartUnconfirmed(rctx, agentID, stop.ID, s.instanceID, cfg.Holds().For(store.StartClaimStop)); err != nil {
				slog.Warn("Start claim reaper: keeping the stop claim failed; the reaper will settle it", "agent_id", agentID, "error", err)
			}
		}()
		cur, err := s.store.GetAgent(stopCtx, agentID)
		if err != nil {
			return
		}
		slog.Info("Start claim reaper: stopping a container an unconfirmed start left running past its hold", "agent_id", agentID)
		if err := dispatcher.DispatchAgentStop(stopCtx, cur); err != nil {
			slog.Warn("Start claim reaper: stop failed", "agent_id", agentID, "error", err)
		}
	}()
}

// demoteOwnClaimsOnRestart runs once at startup: when this replica runs as
// a pod (POD_NAME set), claims owned by a previous process of the same pod
// can no longer be renewed, so they become unconfirmed at once rather than
// after their lease expires.
func (s *Server) demoteOwnClaimsOnRestart(ctx context.Context) {
	pod := os.Getenv("POD_NAME")
	if pod == "" {
		return
	}
	n, err := s.store.DemoteOwnerStartClaims(ctx, pod+"-", s.instanceID, s.startClaimSettings().Holds())
	if err != nil {
		slog.Warn("Start claims of a previous process could not be demoted", "error", err)
		return
	}
	if n > 0 {
		slog.Info("Demoted start claims of a previous process of this pod", "count", n)
	}
}

// provisionedStartNotCompletedMessage is the message a provisioned agent gets
// when the runtime shows its start never produced a container.
const provisionedStartNotCompletedMessage = "Start did not complete: the runtime shows no container for this agent. " + provisionedRestingNote

// reapProvisionedStartsLeftRunning is the backstop for a provisioned agent
// (phase created) whose start left run intent running with no claim, no
// active launch and no message: a start whose failure was not written. Once
// a fresh complete inventory shows its target has no container and no start
// in flight, it gets the message and its intent goes back to stopped (its
// resting state); it can be started again. A provisioned agent at rest
// (intent stopped) is never touched, and neither is one changed within the
// create hold.
func (s *Server) reapProvisionedStartsLeftRunning(ctx context.Context, now time.Time, holds store.StartClaimHolds, views map[string]*reaperBrokerView) {
	var candidates []store.Agent
	opts := store.ListOptions{SkipTotalCount: true}
	for {
		res, err := s.store.ListAgents(ctx, store.AgentFilter{Phase: string(state.PhaseCreated)}, opts)
		if err != nil {
			slog.Warn("Start claim reaper: listing provisioned agents failed", "error", err)
			return
		}
		for _, a := range res.Items {
			if a.RunIntent == store.RunIntentRunning && a.RunIntentAt != nil && a.StartClaimID == "" &&
				a.LaunchState != store.LaunchStateActive && a.DeletedAt.IsZero() &&
				now.Sub(a.Updated) > holds.Create {
				candidates = append(candidates, a)
			}
		}
		if res.NextCursor == "" {
			break
		}
		opts.Cursor = res.NextCursor
	}
	if len(candidates) == 0 {
		return
	}
	ids := make([]string, 0, len(candidates))
	for _, a := range candidates {
		ids = append(ids, a.ID)
	}
	obs, err := s.store.GetRecoveryObservations(ctx, ids)
	if err != nil {
		return
	}
	for i := range candidates {
		a := &candidates[i]
		view, ok := views[a.RuntimeBrokerID]
		if !ok {
			view = s.reaperBrokerView(ctx, a.RuntimeBrokerID)
			views[a.RuntimeBrokerID] = view
		}
		view = usableView(view)
		o, ok := obs[a.ID]
		if view == nil || !ok || o.Target == "" || o.Target != reaperTarget(a, view) || !observationFresh(o, view.inv, now) {
			continue
		}
		if o.State != store.ObservedAbsent || o.InFlight {
			continue
		}
		slog.Info("Start claim reaper: provisioned agent's start left no container; back at rest", "agent_id", a.ID)
		s.settleFailedProvisionedStart(ctx, a.ID, *a.RunIntentAt, provisionedStartNotCompletedMessage)
	}
}
