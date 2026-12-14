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

package entadapter

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"entgo.io/ent/dialect"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/agent"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// ApplyLaunchReport implements store.AgentStore.ApplyLaunchReport, evaluating
// the ordered rule list in design t1-async-create-v11.md §3.7. It runs as a
// single hand-rolled transaction (see launch_store.go's file comment) holding
// a row lock on Postgres for its duration.
func (s *AgentStore) ApplyLaunchReport(ctx context.Context, agentID, brokerID string, r store.LaunchReport) (store.LaunchReportAnswer, store.Agent, error) {
	switch r.State {
	case store.LaunchReportStateClaim, store.LaunchReportStateCheckpoint, store.LaunchReportStateProgress,
		store.LaunchReportStateSucceeded, store.LaunchReportStateFailed:
	default:
		return store.LaunchReportAnswer{}, store.Agent{}, fmt.Errorf("%w: unknown launch report state %q", store.ErrInvalidInput, r.State)
	}
	if r.LaunchID == "" {
		// An empty LaunchID would coincide with a never-launched row's
		// current.LaunchID (also "", its zero value), letting step 2 below
		// mistake "this report names no launch" for "this report matches the
		// row's current launch" and fall through to applyLaunchReportActive
		// as if the row had an active launch it never had.
		return store.LaunchReportAnswer{}, store.Agent{}, fmt.Errorf("%w: launch report LaunchID must not be empty", store.ErrInvalidInput)
	}

	uid, err := parseUUID(agentID)
	if err != nil {
		return store.LaunchReportAnswer{}, store.Agent{}, err
	}

	obs := s.lifecycle.load()
	ltx, err := s.beginLaunchTx(ctx)
	if err != nil {
		return store.LaunchReportAnswer{}, store.Agent{}, err
	}
	defer ltx.cleanup()
	isPG := s.dialect() == dialect.Postgres
	committed := false
	defer func() {
		if !committed {
			_ = ltx.tx.Rollback()
		}
	}()

	q := ltx.client.Agent.Query().Where(agent.IDEQ(uid))
	if isPG {
		q = q.ForUpdate()
	}
	current, err := q.Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			// Read-only exit: nothing was written, so roll back rather than
			// commit — a commit here would mask a Postgres commit failure on
			// a transaction that only ever did a FOR UPDATE read.
			_ = ltx.tx.Rollback()
			committed = true
			return store.LaunchReportAnswer{HTTPStatus: http.StatusNotFound, Code: store.LaunchReportCodeUnknownLaunch}, store.Agent{}, nil
		}
		return store.LaunchReportAnswer{}, store.Agent{}, err
	}

	// Step 1 (broker identity): brokerID != agent.RuntimeBrokerID, including
	// after reassignment.
	if current.RuntimeBrokerID != brokerID {
		_ = ltx.tx.Rollback()
		committed = true
		return store.LaunchReportAnswer{HTTPStatus: http.StatusForbidden}, *entAgentToStore(current), nil
	}

	// Step 2: r.LaunchID != agent.launch_id -> superseded. Covers both "this
	// launch has already been superseded by a newer one" and "this row has
	// never heard of this launch ID".
	if r.LaunchID != current.LaunchID {
		_ = ltx.tx.Rollback()
		committed = true
		return store.LaunchReportAnswer{HTTPStatus: http.StatusConflict, Code: store.LaunchReportCodeStaleLaunch, Reason: store.LaunchReportReasonSuperseded}, *entAgentToStore(current), nil
	}

	// Step 3: DeletedAt set -> deleted.
	if current.DeletedAt != nil {
		_ = ltx.tx.Rollback()
		committed = true
		return store.LaunchReportAnswer{HTTPStatus: http.StatusConflict, Code: store.LaunchReportCodeStaleLaunch, Reason: store.LaunchReportReasonDeleted}, *entAgentToStore(current), nil
	}

	// Step 4: launch_owner set and != r.InstanceID, for ANY state ->
	// other_owner. If the owner is empty and the report is non-terminal and
	// the launch is active, claim it for r.InstanceID (applied below,
	// together with whatever else this report causes).
	terminal := r.State == store.LaunchReportStateSucceeded || r.State == store.LaunchReportStateFailed
	if current.LaunchOwner != "" && current.LaunchOwner != r.InstanceID {
		_ = ltx.tx.Rollback()
		committed = true
		return store.LaunchReportAnswer{HTTPStatus: http.StatusConflict, Code: store.LaunchReportCodeStaleLaunch, Reason: store.LaunchReportReasonOtherOwner}, *entAgentToStore(current), nil
	}
	ownerToSet := ""
	if current.LaunchOwner == "" && !terminal && current.LaunchState == store.LaunchStateActive {
		ownerToSet = r.InstanceID
	}

	if current.LaunchState == store.LaunchStateEnded {
		answer, updated, wrote, err := s.applyLaunchReportEnded(ctx, ltx, current, r)
		if err != nil {
			return store.LaunchReportAnswer{}, store.Agent{}, err
		}
		if !wrote {
			// Read-only exit: nothing was written, so roll back. wrote is
			// decided next to each Save() call, independently of the
			// answer's Changed field (which is about publish semantics for
			// the P1a-ii caller, not about whether a write happened) — a
			// wrong Changed value must never be able to turn a real write
			// into a silently discarded one.
			_ = ltx.tx.Rollback()
			committed = true
			return answer, *entAgentToStore(updated), nil
		}
		var hooks commitHooks
		if err := observeLaunchReport(ctx, obs, ltx, &hooks, current, updated, r); err != nil {
			return store.LaunchReportAnswer{}, store.Agent{}, err
		}
		if err := ltx.tx.Commit(); err != nil {
			return store.LaunchReportAnswer{}, store.Agent{}, fmt.Errorf("launch store: commit ApplyLaunchReport: %w", err)
		}
		committed = true
		hooks.run()
		return answer, *entAgentToStore(updated), nil
	}

	if current.LaunchState != store.LaunchStateActive {
		// current.LaunchState == "" (no launch has ever begun on this row).
		// Since r.LaunchID is rejected above when empty, and BeginLaunch is
		// the only writer of a non-empty launch_id, current.LaunchID must
		// also be "" here — meaning step 2 above (r.LaunchID != current.
		// LaunchID) already rejects every report that reaches this point as
		// superseded. This is a defensive, explicit check so "not ended" is
		// never silently assumed to mean "active".
		_ = ltx.tx.Rollback()
		committed = true
		return store.LaunchReportAnswer{HTTPStatus: http.StatusConflict, Code: store.LaunchReportCodeStaleLaunch, Reason: store.LaunchReportReasonSuperseded}, *entAgentToStore(current), nil
	}

	answer, updated, err := s.applyLaunchReportActive(ctx, ltx, current, r, ownerToSet)
	if err != nil {
		return store.LaunchReportAnswer{}, store.Agent{}, err
	}
	var hooks commitHooks
	if err := observeLaunchReport(ctx, obs, ltx, &hooks, current, updated, r); err != nil {
		return store.LaunchReportAnswer{}, store.Agent{}, err
	}
	if err := ltx.tx.Commit(); err != nil {
		return store.LaunchReportAnswer{}, store.Agent{}, fmt.Errorf("launch store: commit ApplyLaunchReport: %w", err)
	}
	committed = true
	hooks.run()
	return answer, *entAgentToStore(updated), nil
}

// observeLaunchReport observes an applied launch report (design 2.2-2.4):
// a succeeded or failed report for the row's launch is run-correlated
// evidence (E(iii)) and a config-resolution write; a failed report that
// ends the active launch is a launch end (launch_failed(failed)).
func observeLaunchReport(ctx context.Context, obs store.AgentWriteObserver, ltx *launchTx, hooks *commitHooks, current, updated *ent.Agent, r store.LaunchReport) error {
	if obs == nil || current == nil || updated == nil {
		return nil
	}
	hints := store.AgentWriteHints{
		LaunchReport: r.State == store.LaunchReportStateSucceeded || r.State == store.LaunchReportStateFailed,
	}
	if r.State == store.LaunchReportStateFailed && current.LaunchState == store.LaunchStateActive &&
		updated.LaunchState == store.LaunchStateEnded && updated.LaunchEndReason == store.LaunchEndReasonFailed {
		hints.LaunchEnd = &store.LaunchEndHint{Reason: store.LaunchEndReasonFailed, Code: r.ErrorCode, Cause: r.Cause}
	}
	return observeAgentWriteDeferred(ctx, obs, ltx.client, hooks, store.AgentWrite{
		Op: store.AgentWriteLaunch, Before: entAgentToStore(current), After: entAgentToStore(updated), Now: time.Now(), Hints: hints,
	})
}

// applyLaunchReportEnded handles design §3.7 step 5 (launch_state=ended). Its
// third return value, wrote, tells the caller whether to commit — it is set
// immediately next to each Save() call, never inferred from the returned
// answer's Changed field.
func (s *AgentStore) applyLaunchReportEnded(ctx context.Context, ltx *launchTx, current *ent.Agent, r store.LaunchReport) (store.LaunchReportAnswer, *ent.Agent, bool, error) {
	switch current.LaunchEndReason {
	case store.LaunchEndReasonSucceeded:
		// Any report -> completed, no row change.
		return store.LaunchReportAnswer{Result: store.LaunchReportResultCompleted}, current, false, nil

	case store.LaunchEndReasonRunningObserved:
		if r.State == store.LaunchReportStateSucceeded {
			now, err := storeNow(ctx, ltx.tx, ltx.client.Driver().Dialect() == dialect.Postgres)
			if err != nil {
				return store.LaunchReportAnswer{}, nil, false, err
			}
			upd := ltx.client.Agent.UpdateOneID(current.ID).
				SetLaunchEndReason(store.LaunchEndReasonSucceeded).
				SetStateVersion(current.StateVersion + 1)
			applySucceededAgentInfo(upd, current, r)
			// A status-written running_observed end keeps the linked start
			// claim, so a broker failure report can still end the launch
			// failed. The broker's succeeded report settles the outcome:
			// release the claim now, as the failed report does, instead of
			// leaving it to the start-claim reaper's next pass (up to a
			// minute of 409s for a reincarnate right after a create).
			updated, err := withLaunchEndSettlement(upd, current, store.LaunchEndReasonSucceeded, now).Save(ctx)
			if err != nil {
				return store.LaunchReportAnswer{}, nil, false, mapError(err)
			}
			return store.LaunchReportAnswer{Result: store.LaunchReportResultCompleted, Changed: true}, updated, true, nil
		}
		// The run check comes first so that a report that can never apply
		// (an older broker's, with no run ID, or another run's) costs no
		// clock read; failedAfterRunningObservedApplies repeats it.
		if r.State == store.LaunchReportStateFailed && r.RunID != "" && r.RunID == current.RunID {
			// A failed report for the recorded run, from a broker that saw
			// that run's Start fail, ends the launch failed when nothing
			// else holds the row and the agent shows no sign that its
			// harness ran (ptone/scion#5368). Invariant: once a launch has
			// ended running_observed or succeeded, its end reason becomes
			// failed only here. The other failed ends (stop during
			// launch, a report on a row another writer moved to error, and
			// applyLaunchReportPreRunning's failure end) are reached only
			// from applyLaunchReportActive, so they apply to active
			// launches only; the reaper ends timed_out or lost. A broker
			// resending this report after it applied therefore gets 409
			// failed, which it treats as confirmation of this run's
			// failure.
			now, err := storeNow(ctx, ltx.tx, ltx.client.Driver().Dialect() == dialect.Postgres)
			if err != nil {
				return store.LaunchReportAnswer{}, nil, false, err
			}
			if failedAfterRunningObservedApplies(current, r, now) {
				answer, updated, err := saveFailedReportEnd(ctx, ltx, current, failedReportEndUpdate(ltx, current, r, "", now), now)
				if err != nil {
					return store.LaunchReportAnswer{}, nil, false, err
				}
				return answer, updated, true, nil
			}
		}
		// Any other report -> completed, no row change.
		return store.LaunchReportAnswer{Result: store.LaunchReportResultCompleted}, current, false, nil

	default:
		// failed, timed_out, lost, not_launched, superseded (as this row's
		// stored end reason).
		//
		// Refine: a failed report when the stored reason is timed_out/lost
		// and the phase is error (the reaper got there first) — the Hub has
		// just confirmed the agent never ran, so the broker must clean up.
		// For a start-kind launch the reaper can leave either phase: a
		// deadline or staleness reap writes its failure phase
		// (failureEndPhase, stopped for a restart or a stopped prior), and a
		// wind-down reap leaves an error row in error (ptone/scion#4669).
		// For a create launch both are error. A wind-down reap of a row the
		// user stopped also leaves stopped, with launch_error
		// launch_stopped; that is not the reaper's failure end, so it gets
		// 409 as a create launch (and the report before the reap) does.
		phase := state.Phase(current.Phase)
		reaperFailureEnd := phase == state.PhaseError ||
			(phase == failureEndPhase(current) && current.LaunchError != store.LaunchErrorLaunchStopped)
		if r.State == store.LaunchReportStateFailed &&
			(current.LaunchEndReason == store.LaunchEndReasonTimedOut || current.LaunchEndReason == store.LaunchEndReasonLost) &&
			reaperFailureEnd {
			upd := ltx.client.Agent.UpdateOneID(current.ID).
				SetStateVersion(current.StateVersion + 1)
			if r.ErrorCode != "" {
				// The cause qualifies this code, so it is written with
				// it; otherwise the reaper's code stands, with no cause.
				upd.SetLaunchError(r.ErrorCode).SetLaunchCause(r.Cause)
			}
			msg := formatFailureMessage(r.Step, r.Message)
			if msg != "" {
				upd.SetMessage(msg)
			}
			withFailedReportStep(upd, r)
			updated, err := upd.Save(ctx)
			if err != nil {
				return store.LaunchReportAnswer{}, nil, false, mapError(err)
			}
			return store.LaunchReportAnswer{Result: store.LaunchReportResultApplied, Changed: true}, updated, true, nil
		}
		return store.LaunchReportAnswer{HTTPStatus: http.StatusConflict, Code: store.LaunchReportCodeStaleLaunch, Reason: current.LaunchEndReason}, current, false, nil
	}
}

// applyLaunchReportActive handles design §3.7 step 6 (launch_state=active).
func (s *AgentStore) applyLaunchReportActive(ctx context.Context, ltx *launchTx, current *ent.Agent, r store.LaunchReport, ownerToSet string) (store.LaunchReportAnswer, *ent.Agent, error) {
	now, err := storeNow(ctx, ltx.tx, ltx.client.Driver().Dialect() == dialect.Postgres)
	if err != nil {
		return store.LaunchReportAnswer{}, nil, err
	}

	switch state.Phase(current.Phase) {
	case state.PhaseCreated, state.PhaseProvisioning, state.PhaseCloning, state.PhaseStarting:
		return s.applyLaunchReportPreRunning(ctx, ltx, current, r, ownerToSet, now)

	case state.PhaseRunning:
		upd := ltx.client.Agent.UpdateOneID(current.ID).
			SetLaunchLastReportAt(now).
			SetStateVersion(current.StateVersion + 1)
		if ownerToSet != "" {
			upd.SetLaunchOwner(ownerToSet)
		}
		if r.State == store.LaunchReportStateSucceeded {
			applySucceededAgentInfo(upd, current, r)
			upd.SetLaunchState(store.LaunchStateEnded).SetLaunchEndReason(store.LaunchEndReasonSucceeded)
			withStartEndClearsMemory(upd, current)
			updated, err := withLaunchEndSettlement(upd, current, store.LaunchEndReasonSucceeded, now).Save(ctx)
			if err != nil {
				return store.LaunchReportAnswer{}, nil, mapError(err)
			}
			return store.LaunchReportAnswer{Result: store.LaunchReportResultApplied, Changed: true}, updated, nil
		}
		// Non-terminal or failed: end the launch as running_observed. The
		// broker does not clean up on `completed` (§3.8.2), except that a
		// broker whose Start failed removes that attempt's recorded
		// resources and keeps the files (ptone/scion#5368).
		upd.SetLaunchState(store.LaunchStateEnded).SetLaunchEndReason(store.LaunchEndReasonRunningObserved)
		withStartEndClearsMemory(upd, current)
		updated, err := withLaunchEndSettlement(upd, current, store.LaunchEndReasonRunningObserved, now).Save(ctx)
		if err != nil {
			return store.LaunchReportAnswer{}, nil, mapError(err)
		}
		return store.LaunchReportAnswer{Result: store.LaunchReportResultCompleted, Changed: true}, updated, nil

	case state.PhaseStopped, state.PhaseStopping, state.PhaseSuspended, state.PhaseHalted:
		upd := ltx.client.Agent.UpdateOneID(current.ID).
			SetLaunchLastReportAt(now).
			SetLaunchState(store.LaunchStateEnded).
			SetLaunchEndReason(store.LaunchEndReasonFailed).
			SetLaunchError(store.LaunchErrorLaunchStopped).
			SetMessage("stopped during launch").
			SetStateVersion(current.StateVersion + 1)
		withStartEndClearsMemory(upd, current)
		if ownerToSet != "" {
			upd.SetLaunchOwner(ownerToSet)
		}
		updated, err := withLaunchEndSettlement(upd, current, store.LaunchEndReasonFailed, now).Save(ctx)
		if err != nil {
			return store.LaunchReportAnswer{}, nil, mapError(err)
		}
		return store.LaunchReportAnswer{HTTPStatus: http.StatusConflict, Code: store.LaunchReportCodeStaleLaunch, Reason: store.LaunchReportReasonStopped, Changed: true}, updated, nil

	case state.PhaseError:
		// Phase already moved to error by another writer (design §3.3: only
		// a phase=running write ends a launch automatically, so this row can
		// carry phase=error while its launch is still active).
		newLaunchError := current.LaunchError
		newLaunchCause := current.LaunchCause
		newMessage := current.Message
		if r.State == store.LaunchReportStateFailed {
			if r.ErrorCode != "" {
				newLaunchError = r.ErrorCode
				newLaunchCause = r.Cause
			} else if newLaunchError == "" {
				// Design §3.3: launch_error must not stay empty on this
				// launch-ending write. current.LaunchError may already be
				// non-empty (set by whoever moved phase to error); only
				// default it when it, too, is empty.
				newLaunchError = store.LaunchErrorAgentError
			}
			if msg := formatFailureMessage(r.Step, r.Message); msg != "" {
				newMessage = msg
			}
		} else if newLaunchError == "" {
			newLaunchError = store.LaunchErrorAgentError
		}
		upd := ltx.client.Agent.UpdateOneID(current.ID).
			SetLaunchLastReportAt(now).
			SetLaunchState(store.LaunchStateEnded).
			SetLaunchEndReason(store.LaunchEndReasonFailed).
			SetLaunchError(newLaunchError).
			SetLaunchCause(newLaunchCause).
			SetMessage(newMessage).
			SetStateVersion(current.StateVersion + 1)
		if r.State == store.LaunchReportStateFailed {
			withFailedReportStep(upd, r)
		}
		// A start-kind launch ends by its own failure rule even though
		// another writer moved the row to error first (ptone/scion#4669):
		// a restart ends stopped, a start restores a stopped prior or
		// remembers a suspended/created/provisioning/halted one.
		withStartFailureEnd(upd, current)
		if ownerToSet != "" {
			upd.SetLaunchOwner(ownerToSet)
		}
		updated, err := withLaunchEndSettlement(upd, current, store.LaunchEndReasonFailed, now).Save(ctx)
		if err != nil {
			return store.LaunchReportAnswer{}, nil, mapError(err)
		}
		if r.State == store.LaunchReportStateFailed {
			// The agent never ran: the broker must clean up.
			if err := releaseBrokerQuotaTx(ctx, ltx.client, current, now); err != nil {
				return store.LaunchReportAnswer{}, nil, err
			}
			return store.LaunchReportAnswer{Result: store.LaunchReportResultApplied, Changed: true}, updated, nil
		}
		return store.LaunchReportAnswer{HTTPStatus: http.StatusConflict, Code: store.LaunchReportCodeStaleLaunch, Reason: store.LaunchEndReasonFailed, Changed: true}, updated, nil

	default:
		// Exhaustive over state.Phase's 9 values; unreachable.
		return store.LaunchReportAnswer{}, nil, fmt.Errorf("launch store: unhandled phase %q", current.Phase)
	}
}

// applyLaunchReportPreRunning handles the normal-case phase bucket of design
// §3.7 step 6: created, provisioning, cloning, starting.
func (s *AgentStore) applyLaunchReportPreRunning(ctx context.Context, ltx *launchTx, current *ent.Agent, r store.LaunchReport, ownerToSet string, now time.Time) (store.LaunchReportAnswer, *ent.Agent, error) {
	switch r.State {
	case store.LaunchReportStateSucceeded:
		// Bypasses seq.
		upd := ltx.client.Agent.UpdateOneID(current.ID).
			SetPhase(string(state.PhaseRunning)).
			// Entering running from a pre-running phase anchors
			// LastActivityEvent at now so a stall sweep landing before the
			// container's first activity report does not inherit a stale
			// pre-suspension timestamp (ptone/scion#8304).
			SetLastActivityEvent(now).
			// The first running write: the exit fields describe the
			// previous run, as in UpdateAgentStatus (ptone/scion#5384).
			ClearExitCode().
			SetExitReason("").
			SetLaunchError("").
			SetLaunchCause("").
			SetLaunchState(store.LaunchStateEnded).
			SetLaunchEndReason(store.LaunchEndReasonSucceeded).
			SetLaunchLastReportAt(now).
			SetStateVersion(current.StateVersion + 1)
		applySucceededAgentInfo(upd, current, r)
		// A succeeded report's message is a notice about the start (for
		// example the repository git config keys left out of the agent's
		// private copy); it becomes the agent's status message. When the
		// succeeded report carries no message, clear any stale error or
		// pre-running progress message from an earlier failed launch or
		// startup step so later notifications (e.g. IDLE) do not quote it
		// (ptone/scion#9889). Only here, on the first running write: a
		// succeeded report that arrives once the agent already reports its
		// own status (running or running_observed) leaves that message alone.
		if r.Message != "" {
			if r.Message != current.Message {
				upd.SetMessage(r.Message)
			}
		} else if current.Message != "" {
			upd.SetMessage("")
		}
		if current.StalledFromActivity != "" {
			upd.SetStalledFromActivity("")
		}
		withStartEndClearsMemory(upd, current)
		if ownerToSet != "" {
			upd.SetLaunchOwner(ownerToSet)
		}
		// Pre-running to running: activity_since starts now if the row
		// carries an activity (stampActivitySince).
		stampActivitySince(upd.Mutation(), current.Phase, current.Activity, now)
		updated, err := withLaunchEndSettlement(upd, current, store.LaunchEndReasonSucceeded, now).Save(ctx)
		if err != nil {
			return store.LaunchReportAnswer{}, nil, mapError(err)
		}
		return store.LaunchReportAnswer{Result: store.LaunchReportResultApplied, Changed: true}, updated, nil

	case store.LaunchReportStateFailed:
		// Bypasses seq.
		return saveFailedReportEnd(ctx, ltx, current, failedReportEndUpdate(ltx, current, r, ownerToSet, now), now)

	default:
		// claim / checkpoint / progress: ordered by seq.
		if r.Seq <= current.LaunchSeq {
			// Duplicate: still refresh last_report_at (keepalive), no bump,
			// no publish (the caller sees no material change).
			updated, err := ltx.client.Agent.UpdateOneID(current.ID).
				SetLaunchLastReportAt(now).
				Save(ctx)
			if err != nil {
				return store.LaunchReportAnswer{}, nil, mapError(err)
			}
			return store.LaunchReportAnswer{Result: store.LaunchReportResultDuplicate}, updated, nil
		}

		upd := ltx.client.Agent.UpdateOneID(current.ID).
			SetLaunchSeq(r.Seq).
			SetLaunchLastReportAt(now)
		// A report that changes none of step, phase or message is a
		// keepalive even though its seq advanced; Changed tracks that
		// so the P1a-ii caller knows not to publish. Any change to phase
		// or message also bumps state_version so a concurrent stale
		// UpdateAgent gets ErrVersionConflict instead of rewinding
		// launch progress (ptone/scion#10606 D4).
		changed := ownerToSet != ""
		bumpVersion := false
		if r.Step != "" && r.Step != current.LaunchStep {
			upd.SetLaunchStep(r.Step)
			changed = true
		}
		if r.Message != "" && r.Message != current.Message {
			upd.SetMessage(r.Message)
			changed = true
			bumpVersion = true
		}
		// Cap report-driven phase moves at the last pre-running phase. A
		// plain progress/claim/checkpoint report must never move phase to
		// "running" or later — only a `succeeded` report does that (above),
		// which also clears launch_error and ends the launch. Phases at or
		// beyond running are rejected by the < PhaseRunning.Ordinal() bound
		// below, so a broker sending phase="running" here by mistake cannot
		// bypass the running rule (§3.3 T3).
		if r.Phase != "" {
			newOrdinal := state.Phase(r.Phase).Ordinal()
			curOrdinal := state.Phase(current.Phase).Ordinal()
			if newOrdinal > curOrdinal && newOrdinal < state.PhaseRunning.Ordinal() {
				upd.SetPhase(r.Phase)
				changed = true
				bumpVersion = true
			}
		}
		if bumpVersion {
			upd.SetStateVersion(current.StateVersion + 1)
		}
		if ownerToSet != "" {
			upd.SetLaunchOwner(ownerToSet)
		}
		updated, err := upd.Save(ctx)
		if err != nil {
			return store.LaunchReportAnswer{}, nil, mapError(err)
		}
		return store.LaunchReportAnswer{Result: store.LaunchReportResultApplied, Changed: changed}, updated, nil
	}
}

// failedReportEndUpdate builds the failure end of current's launch for the
// broker's failed report r, shared by the pre-running failure and the
// failed report after running_observed (applyLaunchReportEnded): phase
// error (or the start-kind failure phase), launch_error, launch_cause, the
// "<step>: <message>" message, the report's launch step
// (withFailedReportStep) and end reason failed. saveFailedReportEnd writes
// the result.
func failedReportEndUpdate(ltx *launchTx, current *ent.Agent, r store.LaunchReport, ownerToSet string, now time.Time) *ent.AgentUpdateOne {
	errorCode := r.ErrorCode
	if errorCode == "" {
		// Design §3.3: every create-launch end on an error/stopped phase
		// must leave launch_error non-empty (IsIncompleteCreate depends
		// on it). A broker's failed report always ends the launch here,
		// so an unclassified failure still needs a code.
		errorCode = store.LaunchErrorAgentError
	}
	upd := ltx.client.Agent.UpdateOneID(current.ID).
		SetPhase(string(state.PhaseError)).
		SetMessage(formatFailureMessage(r.Step, r.Message)).
		SetLaunchError(errorCode).
		SetLaunchCause(r.Cause).
		SetLaunchState(store.LaunchStateEnded).
		SetLaunchEndReason(store.LaunchEndReasonFailed).
		SetLaunchLastReportAt(now).
		SetStateVersion(current.StateVersion + 1)
	withFailedReportStep(upd, r)
	// A start-kind launch ends in its failure phase (stopped for a
	// restart or a stopped prior) with its resume memory.
	withStartFailureEnd(upd, current)
	if ownerToSet != "" {
		upd.SetLaunchOwner(ownerToSet)
	}
	return upd
}

// saveFailedReportEnd saves upd, a failure end from failedReportEndUpdate,
// with the start claim settlement for a failed end, releases the agent's
// broker quota reservation, and answers applied.
func saveFailedReportEnd(ctx context.Context, ltx *launchTx, current *ent.Agent, upd *ent.AgentUpdateOne, now time.Time) (store.LaunchReportAnswer, *ent.Agent, error) {
	updated, err := withLaunchEndSettlement(upd, current, store.LaunchEndReasonFailed, now).Save(ctx)
	if err != nil {
		return store.LaunchReportAnswer{}, nil, mapError(err)
	}
	if err := releaseBrokerQuotaTx(ctx, ltx.client, current, now); err != nil {
		return store.LaunchReportAnswer{}, nil, err
	}
	return store.LaunchReportAnswer{Result: store.LaunchReportResultApplied, Changed: true}, updated, nil
}

// failedAfterRunningObservedApplies reports whether failed report r ends
// current's launch, which ended running_observed, as failed
// (ptone/scion#5368). All of these must hold; otherwise the report is
// answered completed with no row change, as before:
//   - r names the row's current run. The launch ID alone does not fence: a
//     start that begins no launch keeps the ended launch's ID, while the hub
//     mints a new run for every dispatch. A report with no run ID (an older
//     broker) never applies;
//   - the phase is running or error. Any other phase was written by a later
//     workflow or a user action; error stays accepted because the broker's
//     own failed Start writes it and a heartbeat may relay it first;
//   - no start claim for another launch is held, no delete holds the row
//     and no reincarnation is in flight;
//   - the code is not broker_restarted: a restarted broker cannot tell a
//     Start still in progress from one that succeeded;
//   - the row has no live activity: the harness's first report carries
//     one, so a live activity is evidence that the agent ran. A terminal
//     activity (from an earlier run) is not.
func failedAfterRunningObservedApplies(current *ent.Agent, r store.LaunchReport, now time.Time) bool {
	if r.RunID == "" || r.RunID != current.RunID {
		return false
	}
	switch state.Phase(current.Phase) {
	case state.PhaseRunning, state.PhaseError:
	default:
		return false
	}
	if current.StartClaimID != nil && *current.StartClaimID != "" && current.StartClaimLaunchID != current.LaunchID {
		return false
	}
	if store.DeletionHoldsRow(current.DeletionState, current.DeletionLeaseAt, now) {
		return false
	}
	if store.ReincarnationInFlight(current.ReincarnationState) {
		return false
	}
	if current.IdleSuspendClaimUntil != nil && claimTime(now).Before(*current.IdleSuspendClaimUntil) {
		return false
	}
	if r.ErrorCode == store.LaunchErrorBrokerRestarted {
		return false
	}
	return current.Activity == "" || isTerminalActivity(current.Activity)
}

// applySucceededAgentInfo applies a succeeded broker report's agent info
// (design §3.7 steps 5/6: "apply Agent as applyBrokerResponse does" / "apply
// agent info without changing the phase"). The broker-resolved config goes
// through store.ApplyBrokerAgentConfig, the helper a synchronous dispatch
// uses, so both paths record the same template, harness config and auth,
// image, profile and runtime (ptone/scion#4818). current is the row read in
// the launch transaction. Its applied_config is read as entAgentToStore reads
// it (a sanitised config is used), and a row whose applied_config is empty
// (no AppliedConfig, as on the sync path) or not valid JSON keeps it
// untouched.
func applySucceededAgentInfo(upd *ent.AgentUpdateOne, current *ent.Agent, r store.LaunchReport) {
	a := store.Agent{
		ID:                    current.ID.String(),
		Template:              current.Template,
		Runtime:               current.Runtime,
		HarnessConfig:         current.HarnessConfig,
		PinnedRuntimeTargetID: derefString(current.PinnedRuntimeTargetID),
	}
	if current.AppliedConfig != "" {
		// A non-nil config with an error is the sanitised config, which
		// entAgentToStore also uses; nil means not valid JSON.
		a.AppliedConfig, _ = parseAppliedConfig(current.AppliedConfig)
	}
	store.ApplyBrokerAgentConfig(&a, r.AgentConfig)
	if a.Template != current.Template {
		upd.SetTemplate(a.Template)
	}
	if a.Runtime != current.Runtime {
		upd.SetRuntime(a.Runtime)
	}
	if a.AppliedConfig != nil {
		// Keeps the recorded native Cloud Run decision: written from the
		// locked row's own exact reading (rowNativeCloudRun).
		if raw := marshalAppliedConfigNative(a.AppliedConfig, rowNativeCloudRun(current.AppliedConfig)); raw != "" && raw != current.AppliedConfig {
			upd.SetAppliedConfig(raw)
			upd.SetHarnessConfig(harnessConfigOf(a.AppliedConfig))
		}
	}
	if r.RuntimeState != "" && !a.IsDockerCheck() {
		upd.SetRuntimeState(r.RuntimeState)
	}
}

// withFailedReportStep adds to u, a write that applies a failed report, the
// report's step as the launch's step, so clients can show where the launch
// failed (design wave 3 E-d, ptone/scion#4670). A report without a step
// leaves the last recorded step, the furthest one the launch reached.
func withFailedReportStep(u *ent.AgentUpdateOne, r store.LaunchReport) *ent.AgentUpdateOne {
	if r.Step == "" {
		return u
	}
	return u.SetLaunchStep(r.Step)
}

// formatFailureMessage builds the "<step>: <message>" form design §3.7 uses
// for a failed report's stored message.
func formatFailureMessage(step, message string) string {
	switch {
	case step == "":
		return message
	case message == "":
		return step
	default:
		return step + ": " + message
	}
}
