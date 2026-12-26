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

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/eodshutoff"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const (
	mutationTypeAgentEODShutoff = "agent_eod_shutoff"
	eodShutoffStopReason        = "Automatic end-of-day shut-off"
)

// eodShutoffDeps implements eodshutoff.Deps as a live view over *Server so
// hot-reloaded operational settings and test overrides take effect immediately.
type eodShutoffDeps struct {
	s *Server
}

var _ eodshutoff.Deps = eodShutoffDeps{}

func (d eodShutoffDeps) ExperimentEnabled() bool {
	return d.s.experimentEnabled(experiments.AutoShutoff)
}

func (d eodShutoffDeps) Settings() eodshutoff.Settings {
	d.s.mu.RLock()
	defer d.s.mu.RUnlock()
	return eodshutoff.Settings{
		Enabled:        d.s.config.AutoShutoffEnabled,
		Time:           d.s.config.AutoShutoffTime,
		Timezone:       d.s.config.AutoShutoffTimezone,
		ExemptProjects: slices.Clone(d.s.config.AutoShutoffExemptProjects),
	}
}

func (d eodShutoffDeps) IdleSuspendExperimentEnabled() bool {
	return d.s.experimentEnabled(experiments.IdleSuspend)
}

func (d eodShutoffDeps) ListTargetAgents(ctx context.Context, filter store.AgentFilter) ([]store.Agent, error) {
	const pageSize = 1000
	var (
		all    []store.Agent
		seen   = make(map[string]struct{})
		cursor string
	)
	for {
		res, err := d.s.store.ListAgents(ctx, filter, store.ListOptions{
			Limit:          pageSize,
			Cursor:         cursor,
			SkipTotalCount: true,
		})
		if err != nil {
			return nil, err
		}
		if res == nil || len(res.Items) == 0 {
			break
		}
		for i := range res.Items {
			a := res.Items[i]
			if _, dup := seen[a.ID]; dup {
				continue
			}
			seen[a.ID] = struct{}{}
			all = append(all, a)
		}
		if res.NextCursor == "" || res.NextCursor == cursor {
			break
		}
		cursor = res.NextCursor
	}
	return all, nil
}

func (d eodShutoffDeps) DeleteStopNoop(agent *store.Agent) bool {
	return deleteStopNoop(agent)
}

func (d eodShutoffDeps) ReadState(ctx context.Context) (eodshutoff.State, error) {
	var st eodshutoff.State
	found, err := d.s.readHubSettingJSON(ctx, eodshutoff.HubSettingSectionState, &st)
	if err != nil {
		if found {
			d.s.lifecycleLogger().Warn("Ignoring unreadable agent_eod_shutoff_state setting", "error", err)
			return eodshutoff.State{}, nil
		}
		return eodshutoff.State{}, err
	}
	return st, nil
}

// UpdateState performs an atomic read-modify-write of agent_eod_shutoff_state
// using HubSettingStore revision CAS so concurrent HA replicas or slow async
// sweeps can never clobber a newer watermark or rewind LastFiredDate.
func (d eodShutoffDeps) UpdateState(ctx context.Context, fn func(cur eodshutoff.State) (eodshutoff.State, bool)) error {
	const maxAttempts = 5
	for attempt := 0; attempt < maxAttempts; attempt++ {
		var (
			cur         eodshutoff.State
			expectedRev int64
		)
		setting, err := d.s.store.GetHubSetting(ctx, eodshutoff.HubSettingSectionState)
		if err != nil {
			if !errors.Is(err, store.ErrNotFound) {
				return fmt.Errorf("read %s: %w", eodshutoff.HubSettingSectionState, err)
			}
			expectedRev = 0
		} else {
			expectedRev = setting.Revision
			if len(setting.Value) > 0 {
				if uerr := json.Unmarshal(setting.Value, &cur); uerr != nil {
					d.s.lifecycleLogger().Warn("Ignoring unreadable agent_eod_shutoff_state setting during conditional update", "error", uerr)
					cur = eodshutoff.State{}
				}
			}
		}

		next, write := fn(cur)
		if !write {
			return nil
		}

		value, err := json.Marshal(next)
		if err != nil {
			return fmt.Errorf("encode %s: %w", eodshutoff.HubSettingSectionState, err)
		}
		_, err = d.s.store.UpsertHubSetting(ctx, eodshutoff.HubSettingSectionState, json.RawMessage(value), "system", expectedRev, "managed")
		if err == nil {
			return nil
		}
		if errors.Is(err, store.ErrRevisionConflict) {
			continue
		}
		return fmt.Errorf("write %s: %w", eodshutoff.HubSettingSectionState, err)
	}
	return fmt.Errorf("write %s: %w", eodshutoff.HubSettingSectionState, store.ErrRevisionConflict)
}

// preMutationShutdown classifies pre-mutation shutdown conditions before
// falling back to StopOutcomeError so CleanupBackgroundResources cancelling
// baseCtx or BeginShutdown() setting shuttingDown preserves zero-dispatch
// watermark rollback while per-agent DeadlineExceeded still counts as failed.
func (d eodShutoffDeps) preMutationShutdown(ctx context.Context, err error) (eodshutoff.StopOutcome, error, bool) {
	if d.s.ShuttingDown() {
		return eodshutoff.StopOutcomeShutdown, ErrHubShuttingDown, true
	}
	if errors.Is(ctx.Err(), context.Canceled) || errors.Is(err, context.Canceled) {
		return eodshutoff.StopOutcomeShutdown, context.Canceled, true
	}
	return "", nil, false
}

// StopAgent performs a stop-only lifecycle transition matching
// handleStopAllAgents and single-stop invariants:
//   - Guards against cancelled/expired contexts before recording RunIntentStopped.
//   - Handles managed agent runtimes directly via managedAgentStop.
//   - Fails explicitly if a broker-backed running agent has no dispatcher.
//   - Claims beginLifecycleOp across teardown so heartbeat reconciliation cannot
//     race mid-stop.
//   - Writes PhaseStopped with no SuspendReason (never auto-wakes), releases
//     reservations, settles lifecycle state, notifies third-party subscribers,
//     and publishes agent status.
func (d eodShutoffDeps) StopAgent(ctx context.Context, agent *store.Agent) (eodshutoff.StopOutcome, error) {
	if out, serr, ok := d.preMutationShutdown(ctx, nil); ok {
		return out, serr
	}
	if err := ctx.Err(); err != nil {
		return eodshutoff.StopOutcomeError, err
	}

	// Capture the target's RunID from the tick's list snapshot BEFORE
	// re-reading the row so an agent that was manually restarted into a new
	// run (including from "" to a non-empty RunID) between ListTargetAgents
	// and StopAgent is never stopped.
	expectedRunID := agent.RunID
	fresh, err := d.s.store.GetAgent(ctx, agent.ID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return eodshutoff.StopOutcomeSkipped, nil
		}
		if out, serr, ok := d.preMutationShutdown(ctx, err); ok {
			return out, serr
		}
		return eodshutoff.StopOutcomeError, err
	}
	if deleteStopNoop(fresh) || !fresh.DeletedAt.IsZero() {
		return eodshutoff.StopOutcomeSkipped, nil
	}
	if fresh.RunID != expectedRunID {
		return eodshutoff.StopOutcomeRunChanged, nil
	}
	// If the agent is already stopped or inactive with no active idle-suspend
	// claim and no running intent, skip it without touching state or inflating
	// LastStoppedCount. For PhaseSuspended, only hub auto-suspended rows
	// (idle/stalled, AutoWakes()==true) are converted to PhaseStopped so EOD
	// shut-off prevents overnight auto-wake; non-auto-waking checkpoints
	// (user, self, budget_exhausted, hold) are preserved untouched.
	if !fresh.IdleSuspendClaimActive && fresh.RunIntent != store.RunIntentRunning {
		switch state.Phase(fresh.Phase) {
		case state.PhaseStopped, state.PhaseError, state.PhaseCreated, state.PhaseHalted, state.PhaseStopping:
			return eodshutoff.StopOutcomeSkipped, nil
		case state.PhaseSuspended:
			if !state.SuspendReason(fresh.SuspendReason).AutoWakes() {
				return eodshutoff.StopOutcomeSkipped, nil
			}
		}
	}
	agent = fresh

	preActionPhase, preActionSuspendReason, preActionActivity := agent.Phase, agent.SuspendReason, agent.Activity
	stopRunID := agent.RunID
	needsDispatch := agent.Phase == string(state.PhaseRunning) || agent.IdleSuspendClaimActive

	if isManagedAgentRuntime(agent.Runtime) {
		return d.stopManagedAgent(ctx, agent, stopRunID, preActionPhase, preActionSuspendReason, preActionActivity, needsDispatch)
	}

	if _, err := d.s.pinnedPlacementBroker(ctx, agent); err != nil {
		if out, serr, ok := d.preMutationShutdown(ctx, err); ok {
			return out, serr
		}
		return eodshutoff.StopOutcomeError, err
	}
	// Re-check Hub shutdown state and context cancellation/deadline after
	// store & placement reads and BEFORE recording RunIntentStopped so an
	// expired context or BeginShutdown() never strands RunIntent=stopped on a
	// still-running agent.
	if out, serr, ok := d.preMutationShutdown(ctx, nil); ok {
		return out, serr
	}
	if err := ctx.Err(); err != nil {
		return eodshutoff.StopOutcomeError, err
	}

	dispatcher := d.s.GetDispatcher()
	if needsDispatch && agent.RuntimeBrokerID != "" && dispatcher == nil {
		d.s.lifecycleLogger().Error("EOD auto-shutoff: cannot stop agent because dispatcher is nil",
			"agent_id", agent.ID, "broker_id", agent.RuntimeBrokerID)
		return eodshutoff.StopOutcomeError, errors.New("cannot stop agent: runtime broker dispatcher is unavailable")
	}

	// Keep heartbeat missing-container reconciliation away from this agent
	// while the stop dispatch and final status write are in flight.
	defer d.s.beginLifecycleOp(agent.ID)()

	supersedes := agent.StartClaimID
	intentAt, err := d.s.recordRunIntent(ctx, agent, store.RunIntentStopped)
	if err != nil {
		return eodshutoff.StopOutcomeError, err
	}
	if !needsDispatch {
		// Transition hub auto-suspended rows (SuspendReason "idle"/"stalled")
		// through finishStoppedStatus so Phase becomes PhaseStopped and
		// SuspendReason is cleared, preventing auto-wake on incoming messages.
		// Non-auto-waking suspended rows keep their checkpoint intact.
		if agent.Phase == string(state.PhaseSuspended) && state.SuspendReason(agent.SuspendReason).AutoWakes() {
			writeCtx, cancelWrite := detachedContext(ctx, syncDispatchWriteSlack)
			defer cancelWrite()
			if agent.RuntimeBrokerID != "" {
				defer d.s.releaseSupersededClaim(writeCtx, agent.ID, supersedes, intentAt)
			}
			return d.finishStoppedStatus(writeCtx, agent, stopRunID, preActionPhase, preActionSuspendReason, preActionActivity)
		}
		return eodshutoff.StopOutcomeStopRecorded, nil
	}

	if agent.RuntimeBrokerID != "" {
		opCtx := ctx
		var cancelOp context.CancelFunc
		if _, hasDeadline := opCtx.Deadline(); !hasDeadline {
			opCtx, cancelOp = context.WithTimeout(ctx, stopAllAgentOpTimeout)
			defer cancelOp()
		}

		priorPhase, claimedStopping := d.s.claimStopStopping(opCtx, agent, stopRunID)
		d.s.checkEphemeralWorkspaceBeforeStop(opCtx, dispatcher, agent, true)
		if dispatchErr := dispatcher.DispatchAgentStop(opCtx, agent); dispatchErr != nil {
			cleanupCtx, cancelCleanup := detachedContext(ctx, finalizationTimeout)
			defer cancelCleanup()
			if claimedStopping {
				d.s.rollbackStopStopping(cleanupCtx, agent.ID, priorPhase, stopRunID)
			}
			d.s.clearWorkspaceAtStop(cleanupCtx, agent)
			if errors.Is(dispatchErr, ErrStopRunNotFound) {
				d.s.logStopRunMismatch(agent, "eod-shutoff", dispatchErr)
				return eodshutoff.StopOutcomeRunChanged, nil
			}
			return eodshutoff.StopOutcomeError, dispatchErr
		}
	}

	// Persist final stopped state and release reservations on a detached short
	// write context so a late per-agent timeout never leaves a stopped
	// container stuck in PhaseRunning/PhaseStopping.
	writeCtx, cancelWrite := detachedContext(ctx, syncDispatchWriteSlack)
	defer cancelWrite()
	if agent.RuntimeBrokerID != "" {
		defer d.s.releaseSupersededClaim(writeCtx, agent.ID, supersedes, intentAt)
	}
	return d.finishStoppedStatus(writeCtx, agent, stopRunID, preActionPhase, preActionSuspendReason, preActionActivity)
}

func (d eodShutoffDeps) stopManagedAgent(
	ctx context.Context,
	agent *store.Agent,
	stopRunID, preActionPhase, preActionSuspendReason, preActionActivity string,
	needsDispatch bool,
) (eodshutoff.StopOutcome, error) {
	if out, serr, ok := d.preMutationShutdown(ctx, nil); ok {
		return out, serr
	}
	if err := ctx.Err(); err != nil {
		return eodshutoff.StopOutcomeError, err
	}
	defer d.s.beginLifecycleOp(agent.ID)()

	if _, err := d.s.recordRunIntent(ctx, agent, store.RunIntentStopped); err != nil {
		return eodshutoff.StopOutcomeError, err
	}
	if !needsDispatch {
		if agent.Phase == string(state.PhaseSuspended) && state.SuspendReason(agent.SuspendReason).AutoWakes() {
			writeCtx, cancelWrite := detachedContext(ctx, syncDispatchWriteSlack)
			defer cancelWrite()
			return d.finishStoppedStatus(writeCtx, agent, stopRunID, preActionPhase, preActionSuspendReason, preActionActivity)
		}
		return eodshutoff.StopOutcomeStopRecorded, nil
	}

	d.s.clearExposedPortsForAgent(ctx, agent.ID)
	if err := d.s.managedAgentStop(ctx, agent); err != nil {
		return eodshutoff.StopOutcomeError, err
	}

	writeCtx, cancelWrite := detachedContext(ctx, syncDispatchWriteSlack)
	defer cancelWrite()
	return d.finishStoppedStatus(writeCtx, agent, stopRunID, preActionPhase, preActionSuspendReason, preActionActivity)
}

func (d eodShutoffDeps) finishStoppedStatus(
	writeCtx context.Context,
	agent *store.Agent,
	stopRunID, preActionPhase, preActionSuspendReason, preActionActivity string,
) (eodshutoff.StopOutcome, error) {
	zero := 0
	statusUpdate := store.AgentStatusUpdate{
		Phase:           string(state.PhaseStopped),
		ContainerStatus: "stopped",
		Activity:        "",
		ExitCode:        &zero,
	}
	recorded, updateErr := d.s.recordStopStatus(writeCtx, agent.ID, stopRunID, "eod-shutoff", statusUpdate)
	if updateErr != nil {
		return eodshutoff.StopOutcomeError, updateErr
	}
	if !recorded {
		return eodshutoff.StopOutcomeRunChanged, nil
	}

	cond := store.AgentReleaseCond{
		ExpectedRunID:    stopRunID,
		NoStartKindClaim: true,
		NotCounted:       true,
	}
	d.s.clearExposedPortsForAgent(writeCtx, agent.ID)
	_, _ = d.s.releaseBrokerQuotaIf(writeCtx, agent, cond)
	_, _ = d.s.releaseProjectQuotaIf(writeCtx, agent, cond)
	_ = d.s.settleLifecycleWrite(writeCtx, agent, string(state.PhaseStopped))
	if agent.DeletedAt.IsZero() {
		if isRealThirdPartyLifecycleTransition(preActionPhase, preActionSuspendReason, api.AgentActionStop) {
			d.s.notifyThirdPartyLifecycleAction(writeCtx, agent, api.AgentActionStop, eodShutoffStopReason)
		}
		d.s.events.PublishAgentStatus(withPriorAgentActivity(writeCtx, preActionActivity), agent)
	}
	return eodshutoff.StopOutcomeStopped, nil
}

func (d eodShutoffDeps) EmitSweepAudit(ctx context.Context, summary eodshutoff.SweepSummary) {
	b, _ := json.Marshal(summary)
	d.s.emitMutationAuditSync(ctx, &store.MutationAuditRecord{
		MutationType:       mutationTypeAgentEODShutoff,
		ActorPrincipalKind: "system",
		ActorPrincipalID:   eodshutoff.JobName,
		TargetType:         "hub",
		TargetID:           "hub",
		AfterSummary:       string(b),
	})
}

// eodShutoffWorker returns the server's lazy-initialized async EOD shut-off
// worker. No goroutine is started until a sweep is enqueued.
func (s *Server) eodShutoffWorker() *eodshutoff.Worker {
	s.eodShutoffOnce.Do(func() {
		s.eodShutoff = eodshutoff.NewWorker(eodShutoffDeps{s: s}, s.lifetimeCtx)
	})
	return s.eodShutoff
}

// haltEODShutoffWorker drops future hand-offs without waiting for an in-flight
// sweep (called from BeginShutdown).
func (s *Server) haltEODShutoffWorker() {
	s.eodShutoffWorker().Halt()
}

// stopEODShutoffWorker halts the worker and waits (bounded by ctx and grace)
// for any in-flight EOD shut-off sweep to unwind before broker tunnels close.
func (s *Server) stopEODShutoffWorker(ctx context.Context) {
	s.eodShutoffWorker().Stop(ctx)
}

// agentEODShutoffHandler returns the handler for the "agent-eod-shutoff"
// recurring singleton job.
func (s *Server) agentEODShutoffHandler() func(ctx context.Context) {
	return eodshutoff.NewRunner(eodShutoffDeps{s: s}, s.eodShutoffWorker()).RunTick
}

var autoShutoffSettingKeys = []string{
	"auto_shutoff_enabled",
	"auto_shutoff_time",
	"auto_shutoff_timezone",
	"auto_shutoff_exempt_projects",
}

func writeAutoShutoffExperimentDisabled(w http.ResponseWriter) {
	writeError(w, http.StatusPreconditionFailed, ErrCodeExperimentDisabled,
		"auto_shutoff settings are not enabled on this Hub (experiment "+experiments.AutoShutoff+" is off)",
		map[string]interface{}{"experiment": experiments.AutoShutoff})
}

// autoShutoffSaveSetsValue reports whether candidate enables or sets/changes
// any non-empty auto_shutoff_* field relative to stored. Echoing stored values
// or disabling/clearing returns false so unrelated saves and cleanup remain
// allowed while experiment hub.auto_shutoff is off.
func autoShutoffSaveSetsValue(candidate, stored opsettings.LifecycleSettings) bool {
	candEnabled := candidate.AutoShutoffEnabled != nil && *candidate.AutoShutoffEnabled
	storedEnabled := stored.AutoShutoffEnabled != nil && *stored.AutoShutoffEnabled
	if candEnabled && !storedEnabled {
		return true
	}
	if candidate.AutoShutoffTime != "" && candidate.AutoShutoffTime != stored.AutoShutoffTime {
		return true
	}
	if candidate.AutoShutoffTimezone != "" && candidate.AutoShutoffTimezone != stored.AutoShutoffTimezone {
		return true
	}
	if len(candidate.AutoShutoffExemptProjects) > 0 &&
		!slices.Equal(candidate.AutoShutoffExemptProjects, stored.AutoShutoffExemptProjects) &&
		!slices.Equal(candidate.AutoShutoffExemptProjects, opsettings.NormalizeAutoShutoffExemptProjects(stored.AutoShutoffExemptProjects)) {
		return true
	}
	return false
}

// autoShutoffKeysSent reports whether rawBody sends any auto_shutoff_* field
// under server.hub, matching JSON member names case-insensitively the way
// encoding/json and mergeServerSettings decode them.
func autoShutoffKeysSent(rawBody []byte) bool {
	fp := sectionBodyPresence("lifecycle", rawBody)
	for _, k := range autoShutoffSettingKeys {
		if fp.has(k) {
			return true
		}
	}
	return false
}

// autoShutoffSaveErrors applies opsettings.ValidateAutoShutoffDoc to the
// merged lifecycle section document. When the save touched any auto_shutoff_*
// key, validation errors are returned so the save fails with HTTP 422. When
// the save did not touch auto_shutoff_* (an unrelated lifecycle save such as
// stalled_threshold), pre-existing invalid carried-forward values are logged
// and kept unchanged instead of blocking the save (matching
// telemetryTLSSaveErrors).
func autoShutoffSaveErrors(doc json.RawMessage, touched bool, logger *slog.Logger) []config.ValidationError {
	errs := opsettings.ValidateAutoShutoffDoc(doc)
	if len(errs) == 0 || touched {
		return errs
	}
	if logger != nil {
		logger.Warn("admin settings save: stored auto_shutoff settings are invalid; kept unchanged",
			"rule", errs[0].Message)
	}
	return nil
}

func fileAutoShutoffLifecycle(raw map[string]any) opsettings.LifecycleSettings {
	var d opsettings.LifecycleSettings
	server, _ := raw["server"].(map[string]any)
	hub, _ := server["hub"].(map[string]any)
	if v, ok := hub["auto_shutoff_enabled"].(bool); ok {
		b := v
		d.AutoShutoffEnabled = &b
	}
	getStr := func(k string) string {
		switch v := hub[k].(type) {
		case nil:
			return ""
		case string:
			return v
		default:
			return fmt.Sprint(v)
		}
	}
	d.AutoShutoffTime = getStr("auto_shutoff_time")
	d.AutoShutoffTimezone = getStr("auto_shutoff_timezone")
	switch v := hub["auto_shutoff_exempt_projects"].(type) {
	case []string:
		d.AutoShutoffExemptProjects = append([]string(nil), v...)
	case []any:
		out := make([]string, 0, len(v))
		for _, elem := range v {
			if s, ok := elem.(string); ok {
				out = append(out, s)
			} else if elem != nil {
				out = append(out, fmt.Sprint(elem))
			} else {
				out = append(out, "")
			}
		}
		d.AutoShutoffExemptProjects = out
	}
	return d
}

// normalizeAutoShutoffExemptInDoc deduplicates auto_shutoff_exempt_projects in
// an already-validated lifecycle section document while leaving all other keys
// untouched.
func normalizeAutoShutoffExemptInDoc(doc json.RawMessage) json.RawMessage {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(doc, &m); err != nil {
		return doc
	}
	raw, ok := m["auto_shutoff_exempt_projects"]
	if !ok {
		return doc
	}
	var ids []string
	if err := json.Unmarshal(raw, &ids); err != nil {
		return doc
	}
	norm := opsettings.NormalizeAutoShutoffExemptProjects(ids)
	if len(norm) == 0 {
		delete(m, "auto_shutoff_exempt_projects")
	} else {
		b, err := json.Marshal(norm)
		if err != nil {
			return doc
		}
		m["auto_shutoff_exempt_projects"] = b
	}
	out, err := json.Marshal(m)
	if err != nil {
		return doc
	}
	return out
}

func normalizeAutoShutoffExemptInRaw(raw map[string]any) {
	server, _ := raw["server"].(map[string]any)
	hub, _ := server["hub"].(map[string]any)
	if hub == nil {
		return
	}
	val, ok := hub["auto_shutoff_exempt_projects"]
	if !ok {
		return
	}
	var ids []string
	switch v := val.(type) {
	case []string:
		ids = v
	case []any:
		for _, elem := range v {
			if s, ok := elem.(string); ok {
				ids = append(ids, s)
			} else if elem != nil {
				ids = append(ids, fmt.Sprint(elem))
			}
		}
	default:
		return
	}
	norm := opsettings.NormalizeAutoShutoffExemptProjects(ids)
	if len(norm) == 0 {
		delete(hub, "auto_shutoff_exempt_projects")
		return
	}
	hub["auto_shutoff_exempt_projects"] = norm
}
