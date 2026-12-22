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
	"log/slog"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// Missing-container reconcile (GoogleCloudPlatform/scion#2077).
//
// A runtime broker's heartbeat lists the agents its runtimes report, that is,
// the containers (or Kubernetes pods) that exist. When a container disappears
// outside of a Scion lifecycle action (a node drain, repair or eviction
// removing a pod, or a container removed by hand), the agent would otherwise
// stay in phase running forever. The heartbeat reports, per runtime target
// (the broker's default runtime and each auxiliary runtime; a Kubernetes
// target is identified by cluster context and namespace), whether that
// target was listed completely, and each reported agent carries the target
// that listed it. The Hub records that target on the agent. After every
// heartbeat, the Hub looks for agents assigned to the broker that are in
// phase running, whose recorded target this heartbeat lists as complete, but
// which are absent from the report. Once such an agent has been continuously
// absent for the grace period it is moved to phase error with exit reason
// container_missing (an existing preempted or evicted exit reason is kept).
//
// The mechanism is runtime-neutral: it applies to Docker, Podman, Apple
// container and Kubernetes brokers alike, because it only compares the
// heartbeat's inventory with the Hub's agent rows.
//
// Safety rules (each one keeps a live agent from being caught):
//   - Only an agent whose recorded runtime target is listed as complete in
//     this heartbeat is considered. A target is complete only when its
//     listing succeeded, so a forbidden or failed listing (for example a
//     Kubernetes namespace the broker may not read) never leads to a
//     conclusion about its agents, while other targets are still reconciled.
//   - An agent whose target is absent from the heartbeat is never
//     concluded. The recorded target (and any candidate) is cleared, with a
//     state_version bump, whenever a create, start or restart is accepted, so
//     the target is recorded again only after two consecutive heartbeats
//     have listed the agent on the same target, and a writer holding a read
//     from before the clear cannot write the old target back. An older
//     broker sends no targets, and a filtered (multi-hub) heartbeat claims
//     none.
//   - On a flat Runtime Broker only, until a target is recorded again, the
//     agent is checked against its pending target (see reconcileTarget), so
//     a container gone before any heartbeat listed it is still reconciled
//     (ptone/scion#7251). A flat broker serves exactly one runtime target
//     and lists only that one, so when its heartbeat lists exactly one
//     target, completely, a live container of the agent would have been
//     reported. Any other broker may place an agent on a target its
//     heartbeat does not list (an auxiliary runtime registers lazily, and a
//     target without an ID is not listed), so a complete inventory says
//     nothing about such an agent: without a recorded target it is never
//     concluded.
//   - The broker must be online and its previous heartbeat must be recent; a
//     broker returning from an offline or stale period restarts every clock.
//   - Only phases running and stopping are considered (stopping: the agent's
//     shutdown report arrived but its final stopped report never did).
//     created/provisioning/cloning/starting are dispatch phases in which the
//     container may legitimately not exist yet; suspended/stopped/error are
//     already settled.
//   - Agents with a reincarnation, a queued lifecycle dispatch, or a lifecycle
//     dispatch in flight on this Hub are skipped.
//   - The agent must be absent from complete inventories for the whole grace
//     period, as observed by this Hub process, AND its last_seen (bumped by
//     every heartbeat that reports it and by the agent's own status reports)
//     must be older than the grace period. last_seen, not the row's updated
//     timestamp, is used because unrelated writes bump updated.
//   - The final write is a single conditional UPDATE whose WHERE clause
//     re-checks deleted_at, broker, phase (running or stopping), reincarnation
//     state and last_seen.

// DefaultMissingAgentGrace is the default time an agent must be continuously
// absent from its broker's complete heartbeat inventory before the Hub marks
// it as having no container. At the default 30s broker heartbeat interval this
// is six consecutive heartbeats.
const DefaultMissingAgentGrace = 3 * time.Minute

// MinMissingAgentGrace is the lowest accepted grace period. Lower configured
// values are replaced by the default.
const MinMissingAgentGrace = time.Minute

// missingAgentMessage is the status message recorded on a reconciled agent.
const missingAgentMessage = "The runtime broker no longer reports a container for this agent; it was removed outside of Scion (for example by a node drain or eviction)."

// brokerInventory mirrors hubclient.BrokerInventory on the Hub side.
type brokerInventory struct {
	Targets []brokerInventoryTarget `json:"targets,omitempty"`
	// RunLabels mirrors hubclient.BrokerInventory.RunLabels; read only by
	// the stranded-run adoption (broker_heartbeat_run_adoption.go).
	RunLabels bool `json:"runLabels,omitempty"`
}

// brokerInventoryTarget mirrors hubclient.InventoryTarget.
type brokerInventoryTarget struct {
	ID       string `json:"id"`
	Runtime  string `json:"runtime,omitempty"`
	Complete bool   `json:"complete"`
}

// completeTargets returns the IDs of the targets the heartbeat listed
// completely. A target reported more than once counts only if every report
// is complete.
func (hb *brokerHeartbeatRequest) completeTargets() map[string]bool {
	if hb.Inventory == nil {
		return nil
	}
	out := make(map[string]bool, len(hb.Inventory.Targets))
	for _, t := range hb.Inventory.Targets {
		if t.ID == "" {
			continue
		}
		if prev, seen := out[t.ID]; seen {
			out[t.ID] = prev && t.Complete
		} else {
			out[t.ID] = t.Complete
		}
	}
	for id, ok := range out {
		if !ok {
			delete(out, id)
		}
	}
	return out
}

// targetRuntimes returns the runtime name (runtime.Runtime.Name()) of each
// target the heartbeat's inventory lists, by target ID. A target listed
// twice with different runtime names maps to "", which no halt trusts.
func (hb *brokerHeartbeatRequest) targetRuntimes() map[string]string {
	if hb.Inventory == nil {
		return nil
	}
	out := make(map[string]string, len(hb.Inventory.Targets))
	for _, t := range hb.Inventory.Targets {
		if t.ID == "" {
			continue
		}
		if prev, seen := out[t.ID]; seen && prev != t.Runtime {
			out[t.ID] = ""
			continue
		}
		out[t.ID] = t.Runtime
	}
	return out
}

// agentRuntimeTarget returns the runtime target recorded on an agent, or "".
func agentRuntimeTarget(a *store.Agent) string {
	if a.AppliedConfig == nil {
		return ""
	}
	return a.AppliedConfig.RuntimeTarget
}

// soleCompleteTarget returns the ID of the only target the heartbeat lists,
// if it lists exactly one target and that one has an ID and is complete;
// otherwise "".
func (hb *brokerHeartbeatRequest) soleCompleteTarget() string {
	if hb.Inventory == nil || len(hb.Inventory.Targets) != 1 {
		return ""
	}
	if t := hb.Inventory.Targets[0]; t.ID != "" && t.Complete {
		return t.ID
	}
	return ""
}

// reconcileTarget returns the runtime target the missing-container reconcile
// checks a against: the recorded target, else, on a flat Runtime Broker, the
// pending target (ptone/scion#7251), else "" (never concluded).
//
// The pending target is kept by ClearAgentRuntimeTarget when a create, start
// or restart is accepted on a flat broker, so an agent whose container
// disappears before two heartbeats have listed it can still be reconciled.
// It is used only when the heartbeat lists exactly one target, completely:
// a flat broker serves and lists exactly one runtime target, so the agent can
// only be on that target, and a live container would be in the report.
// RuntimeTargetPendingDefault stands for that target; a concrete pending
// target must equal it. On any other broker, the heartbeat lists only the
// targets the broker has registered, so the agent may run on a target that
// is not listed at all, and the pending target is not used.
func reconcileTarget(a *store.Agent, hb *brokerHeartbeatRequest, flat bool) string {
	if target := agentRuntimeTarget(a); target != "" {
		return target
	}
	if !flat || a.AppliedConfig == nil || a.AppliedConfig.RuntimeTargetPending == "" {
		return ""
	}
	sole := hb.soleCompleteTarget()
	if sole == "" {
		return ""
	}
	if pending := a.AppliedConfig.RuntimeTargetPending; pending != store.RuntimeTargetPendingDefault && pending != sole {
		return ""
	}
	return sole
}

// nextRuntimeTarget applies one heartbeat's runtime target report to the
// recorded target and candidate in cfg (which may be nil) and returns the new
// pair and whether it differs.
//
// A reported target that differs from the recorded one is first kept as a
// candidate; it replaces the recorded target only when the next heartbeat
// reports the same target. A heartbeat the broker built before a start or
// restart was accepted, but that the Hub processes after the clear, can
// therefore only set a candidate, which the next heartbeat (built after the
// start) replaces or confirms. A report that matches the recorded target
// drops any candidate. An empty report changes nothing.
func nextRuntimeTarget(cfg *store.AgentAppliedConfig, reported string) (target, candidate string, changed bool) {
	if cfg != nil {
		target, candidate = cfg.RuntimeTarget, cfg.RuntimeTargetCandidate
	}
	if reported == "" {
		return target, candidate, false
	}
	switch reported {
	case target:
		if candidate == "" {
			return target, candidate, false
		}
		return target, "", true
	case candidate:
		return reported, "", true
	default:
		return target, reported, true
	}
}

// recordHeartbeatRuntimeTarget records the runtime target whose listing
// reported the agent; the missing-container reconcile only considers an agent
// whose recorded target a heartbeat lists as complete. A target is recorded
// only after two consecutive heartbeats report it (see nextRuntimeTarget).
//
// The write is the targeted SetAgentRuntimeTarget, not a full-row update: it
// changes only the target keys (a recorded target also drops the pending
// target), so it can never undo a concurrent status write (for example a
// start setting phase running), and it is conditional on the state_version
// this heartbeat read, so a report read before a clear (which bumps
// state_version) is dropped. Nothing is written when the pair is unchanged,
// so a steady heartbeat adds no store write.
func (s *Server) recordHeartbeatRuntimeTarget(ctx context.Context, a *store.Agent, reported string) {
	target, candidate, changed := nextRuntimeTarget(a.AppliedConfig, reported)
	if !changed {
		return
	}
	written, err := s.store.SetAgentRuntimeTarget(ctx, a.ID, a.StateVersion, target, candidate)
	if err != nil {
		slog.Warn("Failed to record the agent runtime target from heartbeat",
			"agent_id", a.ID, "runtimeTarget", reported, "error", err)
		return
	}
	if !written {
		slog.Debug("Agent changed since the heartbeat read it; runtime target report dropped",
			"agent_id", a.ID, "runtimeTarget", reported)
		return
	}
	if a.AppliedConfig == nil {
		a.AppliedConfig = &store.AgentAppliedConfig{}
	}
	a.AppliedConfig.RuntimeTarget, a.AppliedConfig.RuntimeTargetCandidate = target, candidate
	if target != "" {
		a.AppliedConfig.RuntimeTargetPending = ""
	}
}

// missingAgentTracker records, per broker, when this Hub process first saw
// each running agent absent from a complete heartbeat inventory. It is
// in-memory and per replica on purpose: losing it (restart) or not sharing it
// (several replicas) only delays a reconcile, never speeds one up, because
// the store's last_seen check still applies.
type missingAgentTracker struct {
	mu     sync.Mutex
	since  map[string]map[string]time.Time // brokerID -> agentID -> first seen missing
	nowFor func() time.Time                // test hook; nil means time.Now
}

func (t *missingAgentTracker) now() time.Time {
	if t.nowFor != nil {
		return t.nowFor()
	}
	return time.Now()
}

// reset forgets every clock for brokerID.
func (t *missingAgentTracker) reset(brokerID string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.since, brokerID)
}

// observe replaces brokerID's clocks with the given currently-missing agent
// IDs, keeping the first-seen time of agents that were already missing, and
// returns the first-seen time for each.
func (t *missingAgentTracker) observe(brokerID string, missing []string, now time.Time) map[string]time.Time {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.since == nil {
		t.since = make(map[string]map[string]time.Time)
	}
	prev := t.since[brokerID]
	next := make(map[string]time.Time, len(missing))
	for _, id := range missing {
		if first, ok := prev[id]; ok {
			next[id] = first
		} else {
			next[id] = now
		}
	}
	if len(next) == 0 {
		delete(t.since, brokerID)
	} else {
		t.since[brokerID] = next
	}
	out := make(map[string]time.Time, len(next))
	for k, v := range next {
		out[k] = v
	}
	return out
}

// forget drops one agent's clock (after it was reconciled).
func (t *missingAgentTracker) forget(brokerID, agentID string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if m := t.since[brokerID]; m != nil {
		delete(m, agentID)
		if len(m) == 0 {
			delete(t.since, brokerID)
		}
	}
}

// lifecycleOpTracker counts lifecycle dispatches (start, stop, restart,
// suspend, resume) in flight on this Hub process per agent. During such an
// operation the container can be legitimately absent while the agent row
// still says running (for example between the stop and the start of a
// restart), so the missing-container reconcile skips the agent, and a
// heartbeat does not apply a stopped/error phase over it
// (heartbeatPhaseGuarded).
//
// It is a best-effort, in-memory hint, per hub replica: a heartbeat handled
// by another replica, or by this one after a restart mid-dispatch, does not
// see the operation and is applied as usual. Nothing correctness-critical may
// depend on it.
type lifecycleOpTracker struct {
	mu       sync.Mutex
	inFlight map[string]int
}

// begin marks agentID as having a lifecycle operation in flight and returns
// the function that ends it. Safe to call with an empty ID (no-op).
func (t *lifecycleOpTracker) begin(agentID string) func() {
	if agentID == "" {
		return func() {}
	}
	t.mu.Lock()
	if t.inFlight == nil {
		t.inFlight = make(map[string]int)
	}
	t.inFlight[agentID]++
	t.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			t.mu.Lock()
			defer t.mu.Unlock()
			if t.inFlight[agentID] <= 1 {
				delete(t.inFlight, agentID)
			} else {
				t.inFlight[agentID]--
			}
		})
	}
}

func (t *lifecycleOpTracker) active(agentID string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.inFlight[agentID] > 0
}

// tryBegin marks agentID as having a lifecycle operation in flight when none is
// already active, returning (end, true); if an operation is already active, it
// leaves inFlight unchanged and returns (nil, false). Safe to call with an
// empty ID (returns a no-op end and true).
func (t *lifecycleOpTracker) tryBegin(agentID string) (func(), bool) {
	if agentID == "" {
		return func() {}, true
	}
	t.mu.Lock()
	if t.inFlight[agentID] > 0 {
		t.mu.Unlock()
		return nil, false
	}
	if t.inFlight == nil {
		t.inFlight = make(map[string]int)
	}
	t.inFlight[agentID] = 1
	t.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			t.mu.Lock()
			defer t.mu.Unlock()
			if t.inFlight[agentID] <= 1 {
				delete(t.inFlight, agentID)
			} else {
				t.inFlight[agentID]--
			}
		})
	}, true
}

// beginLifecycleOp marks a lifecycle dispatch for agentID as in flight; call
// the returned function when the dispatch and its status write are done.
func (s *Server) beginLifecycleOp(agentID string) func() {
	return s.lifecycleOps.begin(agentID)
}

// tryBeginLifecycleOp starts a lifecycle operation for agentID only when none
// is already in flight on this server.
func (s *Server) tryBeginLifecycleOp(agentID string) (func(), bool) {
	return s.lifecycleOps.tryBegin(agentID)
}

// missingAgentGrace returns the configured grace period, applying the
// default and the floor.
func (s *Server) missingAgentGrace() time.Duration {
	g := s.config.MissingAgentGrace
	if g < MinMissingAgentGrace {
		return DefaultMissingAgentGrace
	}
	return g
}

// heartbeatReport is what reconcileMissingAgents needs from one processed
// heartbeat.
type heartbeatReport struct {
	// present holds the IDs of Hub agents matched by (project, slug).
	present map[string]bool
	// unresolvedSlugs holds the slugs of reported entries that could not be
	// matched to an agent of this broker (unknown project ID, legacy project
	// key, or another broker's agent). An agent of this broker with one of
	// these slugs is treated as present, which errs on the side of leaving
	// it alone.
	unresolvedSlugs map[string]bool
	// observed holds, for each matched agent, the target that listed it and
	// whether it was running or terminal (recovery_observations.go).
	observed map[string]observedAgent

	// The broker's agents, listed at most once per heartbeat (brokerAgents).
	agentsLoaded bool
	agents       []store.Agent
	agentsErr    error

	// Agents with a queued create, start or restart dispatch, read at most
	// once per heartbeat (pendingStarts).
	startsLoaded bool
	starts       map[string]bool
	startsErr    error
	// Agents with a queued stop dispatch, read with the starts.
	stops map[string]bool

	// orphanCandidates are the entries the runtime orphan report
	// classifies (runtime_orphans.go).
	orphanCandidates []runtimeOrphanCandidate
}

func newHeartbeatReport() *heartbeatReport {
	return &heartbeatReport{present: map[string]bool{}, unresolvedSlugs: map[string]bool{}, observed: map[string]observedAgent{}}
}

// inventoryAllowsReconcile reports whether this heartbeat may be used to
// conclude that unreported agents have no container. prev is the broker row
// as it was before this heartbeat was stored (nil when it could not be read).
func inventoryAllowsReconcile(prev *store.RuntimeBroker, hb *brokerHeartbeatRequest, now time.Time, grace time.Duration) bool {
	if len(hb.completeTargets()) == 0 {
		return false
	}
	if hb.Status != store.BrokerStatusOnline {
		return false
	}
	if prev == nil || prev.Status != store.BrokerStatusOnline || prev.LastHeartbeat.IsZero() {
		return false
	}
	// A broker whose previous heartbeat is older than the grace period was
	// stale or offline; start counting again from this heartbeat.
	return now.Sub(prev.LastHeartbeat) < grace
}

// brokerAgents returns every non-deleted agent assigned to brokerID,
// listed once per heartbeat and shared by the missing-container reconcile
// and the runtime observations. The list is read before the reconcile
// writes, so an agent the reconcile marks missing on this heartbeat is
// observed in its new state on the next one.
func (r *heartbeatReport) brokerAgents(ctx context.Context, s *Server, brokerID string) ([]store.Agent, error) {
	if r.agentsLoaded {
		return r.agents, r.agentsErr
	}
	r.agentsLoaded = true
	r.agents, r.agentsErr = s.listBrokerAgents(ctx, brokerID)
	return r.agents, r.agentsErr
}

// pendingStarts returns the IDs of agents with a queued create, start or
// restart dispatch for brokerID, read at most once per heartbeat. Such a
// dispatch may create a container at any moment, so it counts as a start
// in flight. A queued stop or delete does not. A row the owning node has
// already claimed (in_progress) is not listed; that window is covered by
// the start-claim reaper's time rule (an inventory must follow the claim
// becoming unconfirmed by a heartbeat interval).
func (r *heartbeatReport) pendingStarts(ctx context.Context, s *Server, brokerID string) (map[string]bool, error) {
	if r.startsLoaded {
		return r.starts, r.startsErr
	}
	r.startsLoaded = true
	rows, err := s.store.ListPendingDispatch(ctx, brokerID)
	if err != nil {
		r.startsErr = err
		return nil, err
	}
	r.starts = make(map[string]bool, len(rows))
	r.stops = map[string]bool{}
	for _, d := range rows {
		if d.AgentID == "" {
			continue
		}
		switch d.Op {
		case "create", "start", "restart":
			r.starts[d.AgentID] = true
		case "stop":
			r.stops[d.AgentID] = true
		}
	}
	return r.starts, nil
}

// pendingStops returns the agents with a queued stop dispatch for brokerID,
// from the same read as pendingStarts.
func (r *heartbeatReport) pendingStops(ctx context.Context, s *Server, brokerID string) (map[string]bool, error) {
	if _, err := r.pendingStarts(ctx, s, brokerID); err != nil {
		return nil, err
	}
	return r.stops, nil
}

// pendingLifecycleAgents returns the IDs of agents with a queued lifecycle
// dispatch for brokerID. Such an agent's container may be about to be
// created, stopped or replaced, so it is not reconciled.
func (s *Server) pendingLifecycleAgents(ctx context.Context, brokerID string) (map[string]bool, error) {
	rows, err := s.store.ListPendingDispatch(ctx, brokerID)
	if err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(rows))
	for _, d := range rows {
		if d.AgentID == "" {
			continue
		}
		switch d.Op {
		case "create", "start", "stop", "restart", "delete":
			out[d.AgentID] = true
		}
	}
	return out, nil
}

// reconcileMissingAgents runs after a heartbeat's reported agents have been
// processed. See the file comment for the rules.
func (s *Server) reconcileMissingAgents(ctx context.Context, brokerID string, prev *store.RuntimeBroker, hb *brokerHeartbeatRequest, report *heartbeatReport) {
	grace := s.missingAgentGrace()
	now := s.missingAgents.now()

	if !inventoryAllowsReconcile(prev, hb, now, grace) {
		s.missingAgents.reset(brokerID)
		return
	}

	complete := hb.completeTargets()
	runtimes := hb.targetRuntimes()
	flat := prev.IsFlat()
	agents, err := report.brokerAgents(ctx, s, brokerID)
	if err != nil {
		s.agentLifecycleLog.Warn("heartbeat reconcile: failed to list broker agents",
			"broker_id", brokerID, "error", err)
		return
	}

	var missing []store.Agent
	targets := make(map[string]string) // agent ID -> target checked against
	for i := range agents {
		a := &agents[i]
		if !missingReconcilePhase(a.Phase) {
			continue
		}
		if report.present[a.ID] || report.unresolvedSlugs[a.Slug] {
			continue
		}
		if reincarnationInFlight(a) || s.lifecycleOps.active(a.ID) ||
			a.DeletionState == store.DeletionStateDeleting ||
			a.DeletionState == store.DeletionStateFinalizing ||
			a.DeletionState == store.DeletionStateHeld {
			continue
		}
		target := reconcileTarget(a, hb, flat)
		if target == "" || !complete[target] {
			continue
		}
		targets[a.ID] = target
		missing = append(missing, *a)
	}
	if len(missing) == 0 {
		s.missingAgents.reset(brokerID)
		return
	}

	pending, err := s.pendingLifecycleAgents(ctx, brokerID)
	if err != nil {
		s.agentLifecycleLog.Warn("heartbeat reconcile: failed to list pending dispatches",
			"broker_id", brokerID, "error", err)
		return
	}
	ids := make([]string, 0, len(missing))
	kept := missing[:0]
	for _, a := range missing {
		if pending[a.ID] {
			continue
		}
		ids = append(ids, a.ID)
		kept = append(kept, a)
	}
	missing = kept

	firstSeen := s.missingAgents.observe(brokerID, ids, now)
	cutoff := now.Add(-grace)
	for _, a := range missing {
		if first, ok := firstSeen[a.ID]; !ok || first.After(cutoff) {
			continue
		}
		if !a.LastSeen.IsZero() && !a.LastSeen.Before(cutoff) {
			continue
		}
		// The inventory target's runtime decides whether the agent may be
		// halted (not the runtime recorded on the agent).
		haltRuntime := runtimes[targets[a.ID]]
		updated, err := s.store.MarkAgentContainerMissing(ctx, a.ID, brokerID, cutoff, haltRuntime, missingAgentMessage)
		if err != nil {
			s.agentLifecycleLog.Warn("heartbeat reconcile: failed to mark agent container missing",
				"broker_id", brokerID, "agent_id", a.ID, "error", err)
			continue
		}
		if updated == nil {
			// A concurrent write (start, heartbeat, stop) changed the row.
			continue
		}
		s.missingAgents.forget(brokerID, a.ID)
		s.agentLifecycleLog.Warn("heartbeat reconcile: agent container missing, marked "+updated.Phase,
			"broker_id", brokerID, "agent_id", a.ID, "agent", a.Slug, "project_id", a.ProjectID,
			"previous_activity", a.Activity, "missing_since", firstSeen[a.ID], "last_seen", a.LastSeen,
			"exit_reason", updated.ExitReason)
		s.reconcileBrokerQuotaAfterPhaseWrite(ctx, updated, a.Phase, updated.Phase)
		s.reconcileProjectQuotaAfterPhaseWrite(ctx, updated, a.Phase, updated.Phase)
		s.expireHeldMessagesForAgent(ctx, updated.ID, holdFailReasonAgentStopped)
		s.events.PublishAgentStatus(withPriorAgentActivity(ctx, a.Activity), updated)
		if updated.Phase == string(state.PhaseHalted) {
			// This write halted the agent; the CAS would otherwise have
			// stored error.
			s.onAgentHalted(ctx, updated, string(state.PhaseError))
		}
	}
}

// missingReconcilePhase reports whether an agent in phase may be reconciled
// as having no container: running, or stopping. An agent is left in stopping
// when its container's shutdown report reached the Hub but the final stopped
// report did not, for example when a preempted pod is removed before the
// agent finishes shutting down (ptone/scion#2669). A Hub-driven stop or
// suspend holds a lifecycle operation while its container goes away, so it
// is skipped like any other lifecycle dispatch.
func missingReconcilePhase(phase string) bool {
	return phase == string(state.PhaseRunning) || phase == string(state.PhaseStopping)
}

// execMissingAgentMessage is the status message recorded on an agent marked
// missing because its broker answered an exec with agent_not_found.
const execMissingAgentMessage = "The runtime broker reported no container for this agent when a command was run in it."

// execReconcileTimeout bounds the reconcile write after an exec, which runs
// even if the exec caller has gone away.
const execReconcileTimeout = 10 * time.Second

// reconcileExecAgentNotFound records a broker's agent_not_found answer to an
// exec on the agent (ptone/scion#3470): an agent that was running when it
// was read before the dispatch (observed) is moved to the phase and exit
// reason the missing-container reconcile uses (phase error, exit reason
// container_missing; a preempted or evicted reason is kept).
//
// The write is a compare-and-set against the observed row
// (MarkAgentContainerMissingIfUnchanged): it changes nothing if the agent
// has left phase running, moved to another broker, been written with a new
// state_version or run ID (a start or restart dispatched since the read),
// holds a start claim (a start, restart or stop in progress), is being
// deleted, or was seen (last_seen) at or after dispatchedAt. As in the
// heartbeat reconcile, an agent with a lifecycle dispatch in flight on this
// Hub or queued for its broker is skipped. Errors are logged, never returned:
// the caller's answer does not depend on this write.
func (s *Server) reconcileExecAgentNotFound(ctx context.Context, observed *store.Agent, dispatchedAt time.Time) {
	if observed == nil || observed.Phase != string(state.PhaseRunning) || observed.RuntimeBrokerID == "" {
		return
	}
	if reincarnationInFlight(observed) || s.lifecycleOps.active(observed.ID) ||
		observed.DeletionState == store.DeletionStateDeleting ||
		observed.DeletionState == store.DeletionStateFinalizing ||
		observed.DeletionState == store.DeletionStateHeld {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), execReconcileTimeout)
	defer cancel()

	log := s.agentLifecycleLog.With("broker_id", observed.RuntimeBrokerID, "agent_id", observed.ID,
		"agent", observed.Slug, "project_id", observed.ProjectID)
	pending, err := s.pendingLifecycleAgents(ctx, observed.RuntimeBrokerID)
	if err != nil {
		log.Warn("exec reconcile: failed to list pending dispatches", "error", err)
		return
	}
	if pending[observed.ID] {
		return
	}
	updated, err := s.store.MarkAgentContainerMissingIfUnchanged(ctx, observed.ID, observed.RuntimeBrokerID, dispatchedAt,
		store.ContainerMissingPrecondition{StateVersion: observed.StateVersion, RunID: observed.RunID},
		execMissingAgentMessage)
	if err != nil {
		log.Warn("exec reconcile: failed to mark agent container missing", "error", err)
		return
	}
	if updated == nil {
		// The row changed since it was read (start, restart, stop, delete,
		// heartbeat): leave it to that writer.
		log.Debug("exec reconcile: agent changed since exec dispatch, not marked")
		return
	}
	s.missingAgents.forget(observed.RuntimeBrokerID, observed.ID)
	log.Warn("exec reconcile: broker reported no container for running agent, marked error",
		"previous_activity", observed.Activity, "last_seen", observed.LastSeen,
		"exit_reason", updated.ExitReason)
	s.reconcileBrokerQuotaAfterPhaseWrite(ctx, updated, string(state.PhaseRunning), updated.Phase)
	s.reconcileProjectQuotaAfterPhaseWrite(ctx, updated, string(state.PhaseRunning), updated.Phase)
	s.expireHeldMessagesForAgent(ctx, updated.ID, holdFailReasonAgentStopped)
	s.events.PublishAgentStatus(withPriorAgentActivity(ctx, observed.Activity), updated)
}
