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
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	"github.com/google/uuid"
)

// Tokenomics P6.2 deletion custody hold + project.trajectory.force_delete
// (ptone/scion#9254).

const (
	deletionHoldRetryJobName          = "deletion-hold-retry"
	mutationTypeTrajForceDelete       = "agent_trajectory_force_delete"
	defaultForceDeleteHoldReason      = "force_delete_custody_hold"
	captureHoldUnsupportedByBrokerMsg = "Runtime broker does not support trajectory capture custody hold (captureHold); upgrade the broker or force-delete with project.trajectory.force_delete permission"
)

// Backoff bounds, batch limit, and worker concurrency for held-delete retries
// (1m exponential up to 1h). Variables so tests can inspect or adjust them.
var (
	deletionHoldBackoffBase     = 1 * time.Minute
	deletionHoldBackoffMax      = 1 * time.Hour
	deletionHoldRetryBatchLimit = 50
	deletionHoldRetryWorkers    = 5
)

// captureHoldKey marks a delete dispatch context as requesting a P6.2 custody
// hold (api.CaptureHoldQueryParam).
type captureHoldKey struct{}

func withCaptureHold(ctx context.Context) context.Context {
	return context.WithValue(ctx, captureHoldKey{}, true)
}

func captureHoldFrom(ctx context.Context) bool {
	v, _ := ctx.Value(captureHoldKey{}).(bool)
	return v
}

// shouldCaptureHold reports whether H1 applies to a delete of agent:
//   - experiment tokenomics.trajectory_capture is on;
//   - the project's effective capture policy is "full";
//   - the delete is not an authorized force.
func (s *Server) shouldCaptureHold(ctx context.Context, agent *store.Agent, force bool) bool {
	if agent.IsDockerCheck() {
		return false // No workspace or home to harvest.
	}
	if force || agent == nil || agent.ProjectID == "" {
		return false
	}
	if !s.experimentEnabled(experiments.TokenomicsTrajectoryCapture) {
		return false
	}
	var proj *store.Project
	if p, err := s.store.GetProject(ctx, agent.ProjectID); err == nil {
		proj = p
	}
	return s.effectiveTrajectoryCapturePolicy(ctx, proj) == telemetrycontract.TrajectoryCapturePolicyFull
}

// brokerSupportsCaptureHold reports whether broker advertises the captureHold
// capability (ptone/scion#10610), meaning it honours api.CaptureHoldQueryParam
// by running pre-delete trajectory harvest and returning 409 capture_pending
// while retaining files when unshipped capture remains.
func brokerSupportsCaptureHold(broker *store.RuntimeBroker) bool {
	return broker != nil && broker.Capabilities != nil && broker.Capabilities.CaptureHold
}

// checkBrokerCaptureHoldCapability verifies that agent's runtime broker
// advertises Capabilities.CaptureHold before dispatching a captureHold delete
// (ptone/scion#10610). Returns a *RuntimeTargetRefusal (HTTP 412,
// ErrCodeUnsupportedCapability) when the broker lacks the capability so an
// older broker never silently ignores captureHold and deletes unharvested
// trajectory files.
func checkBrokerCaptureHoldCapability(ctx context.Context, st store.Store, agent *store.Agent) error {
	if st == nil || agent == nil || agent.RuntimeBrokerID == "" {
		return nil
	}
	broker, err := st.GetRuntimeBroker(ctx, agent.RuntimeBrokerID)
	if err != nil {
		return fmt.Errorf("failed to load runtime broker for captureHold capability check: %w", err)
	}
	if !brokerSupportsCaptureHold(broker) {
		return &RuntimeTargetRefusal{
			Code:    ErrCodeUnsupportedCapability,
			Status:  http.StatusPreconditionFailed,
			Message: captureHoldUnsupportedByBrokerMsg,
			Details: map[string]interface{}{
				"agentId":    agent.ID,
				"brokerId":   agent.RuntimeBrokerID,
				"capability": "captureHold",
			},
		}
	}
	return nil
}

func (s *Server) checkBrokerCaptureHoldCapability(ctx context.Context, agent *store.Agent) error {
	return checkBrokerCaptureHoldCapability(ctx, s.store, agent)
}

// capturePendingInfo carries the parsed details from a broker 409
// capture_pending refusal (P6.2 H2).
type capturePendingInfo struct {
	PendingBytes        int64
	OldestPendingAt     *time.Time
	UsageEventsPending  int
	ErrorCode           string
	ContainerStopFailed bool
}

// capturePendingDetails extracts capturePendingInfo when err is a broker 409
// with error code api.BrokerErrCodeCapturePending.
func capturePendingDetails(err error) (*capturePendingInfo, bool) {
	var se *brokerStatusError
	if !errors.As(err, &se) {
		return nil, false
	}
	if se.StatusCode != http.StatusConflict || se.brokerErrorCode() != api.BrokerErrCodeCapturePending {
		return nil, false
	}
	details := se.brokerErrorDetails()
	info := &capturePendingInfo{}
	if v, ok := details["pending_bytes"].(float64); ok && v > 0 {
		info.PendingBytes = int64(v)
	}
	if v, ok := details["usage_events_pending"].(float64); ok && v > 0 {
		info.UsageEventsPending = int(v)
	}
	if v, ok := details["error_code"].(string); ok {
		info.ErrorCode = strings.TrimSpace(v)
	}
	if v, ok := details["oldest_pending_at"].(string); ok && strings.TrimSpace(v) != "" {
		if ts, perr := time.Parse(time.RFC3339, strings.TrimSpace(v)); perr == nil {
			info.OldestPendingAt = &ts
		}
	}
	if v, ok := details["container_stop_failed"].(bool); ok {
		info.ContainerStopFailed = v
	}
	return info, true
}

// deletionHoldBackoff returns the exponential backoff delay for retry attempt
// (0-indexed: attempt 0 -> 1m, 1 -> 2m, 2 -> 4m, ..., capped at 1h).
func deletionHoldBackoff(attempt int) time.Duration {
	if attempt < 0 {
		attempt = 0
	}
	d := deletionHoldBackoffBase
	for i := 0; i < attempt && d < deletionHoldBackoffMax; i++ {
		d *= 2
		if d > deletionHoldBackoffMax {
			d = deletionHoldBackoffMax
		}
	}
	if d > deletionHoldBackoffMax {
		return deletionHoldBackoffMax
	}
	return d
}

// formatCaptureHoldSummary formats a concise, safe human summary for
// Agent.DeletionError while held awaiting trajectory capture harvest.
func formatCaptureHoldSummary(info *capturePendingInfo, now time.Time) string {
	var parts []string
	if info != nil {
		if info.PendingBytes > 0 {
			parts = append(parts, fmt.Sprintf("%d B trajectory pending", info.PendingBytes))
		}
		if info.UsageEventsPending > 0 {
			parts = append(parts, fmt.Sprintf("%d usage events pending", info.UsageEventsPending))
		}
		if info.OldestPendingAt != nil && !info.OldestPendingAt.IsZero() {
			age := now.Sub(*info.OldestPendingAt).Round(time.Second)
			if age < 0 {
				age = 0
			}
			parts = append(parts, fmt.Sprintf("oldest %s ago", age))
		}
		if code := sanitizeHoldErrorCode(info.ErrorCode); code != "" {
			parts = append(parts, code)
		}
		if info.ContainerStopFailed {
			parts = append(parts, "container_stop_failed")
		}
	}
	if len(parts) == 0 {
		return "awaiting trajectory capture harvest"
	}
	return "awaiting trajectory capture harvest (" + strings.Join(parts, ", ") + ")"
}

// sanitizeHoldErrorCode bounds and restricts a broker-supplied harvest
// error_code to short machine-code characters (ASCII alphanumerics, '_', '-')
// before embedding it in the client-visible held summary.
func sanitizeHoldErrorCode(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if len(s) > 64 {
		s = s[:64]
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-' {
			b.WriteByte(c)
		}
	}
	return b.String()
}

// holdCapturePending transitions the claimed deleting row to held
// (deletion_state=held, deletion_code=capture_pending) with per-agent
// exponential backoff, keeping deletion_request intact for retries.
func (e *deletionEngine) holdCapturePending(info *capturePendingInfo) deletionOutcome {
	e.stopRenewal()
	ctx, cancel := context.WithTimeout(e.base, deleteStepTimeout)
	defer cancel()

	now := deleteClock()
	held := store.DeletionStateHeld
	code := store.DeletionCodeCapturePending
	summary := formatCaptureHoldSummary(info, now)
	stopped := string(state.PhaseStopped)
	noActivity := ""

	set := store.DeletionFields{
		State:        &held,
		Code:         &code,
		Error:        &summary,
		ClearLeaseAt: true,
		Derive: func(cur *store.Agent, f *store.DeletionFields) {
			delay := deletionHoldBackoff(cur.DeletionRetryCount)
			nextCount := cur.DeletionRetryCount + 1
			nextAt := now.Add(delay).UTC().Truncate(time.Microsecond)
			f.RetryCount = &nextCount
			f.NextRetryAt = &nextAt
		},
	}
	// Only record phase=stopped when the broker did not report a failed
	// container stop on the 409 refusal (P6.2 O2).
	if info == nil || !info.ContainerStopFailed {
		set.Phase = &stopped
		set.Activity = &noActivity
	}

	n, err := e.s.store.UpdateAgentDeletion(ctx, e.agentID(), e.claimPred(store.DeletionStateDeleting), set)
	if err != nil {
		e.s.agentLifecycleLog.Error("delete engine: hold write failed",
			"agent_id", e.agentID(), "error", err)
		return e.abandonOutcome()
	}
	if n == 0 {
		return e.lost()
	}
	// A held agent is logically being deleted: release its active-agent quota
	// slots immediately rather than letting the custody hold pin capacity
	// (ptone/scion#10610). The hold itself, its artifacts and its retry timers
	// are untouched.
	e.tailStep("release quotas", func() {
		e.s.releaseAgentQuotas(e.base, e.agentID(), e.plan.snapshot.RuntimeBrokerID)
	})
	e.s.agentLifecycleLog.Info("delete engine: agent delete held awaiting trajectory capture harvest",
		"agent_id", e.agentID(), "claim", e.plan.claim, "summary", summary)
	e.publishStatus(ctx)
	return deletionOutcome{kind: deletionOutcomeHeld, code: code, message: summary}
}

// formatRetryHoldSummary formats a refreshed deletion_error summary when a
// non-forced retry of a held delete fails with a non-capture broker error
// (P6.2 O1) so operators see the latest error instead of stale capture figures.
func formatRetryHoldSummary(err error) string {
	code := "broker_retry_error"
	switch {
	case isStaleDeleteDispatch(err):
		code = "stale_dispatch"
	default:
		var refusal *RuntimeTargetRefusal
		if errors.As(err, &refusal) && refusal != nil {
			if c := sanitizeHoldErrorCode(refusal.Code); c != "" {
				code = c
			}
		} else {
			var se *brokerStatusError
			if errors.As(err, &se) {
				if c := sanitizeHoldErrorCode(se.brokerErrorCode()); c != "" {
					code = c
				} else if se.StatusCode > 0 {
					code = fmt.Sprintf("broker_http_%d", se.StatusCode)
				}
			}
		}
	}
	return "awaiting trajectory capture harvest (held after broker error: " + code + ")"
}

// holdRetryError keeps a previously held row in deletion_state=held
// (deletion_code=capture_pending, phase=stopped) with bumped exponential
// backoff and a refreshed summary naming the latest broker error when a
// non-forced retry encounters a generic broker/transport error, so a held
// agent never silently rolls back to failed or running (P6.2 O1/O3).
func (e *deletionEngine) holdRetryError(err error) deletionOutcome {
	e.stopRenewal()
	ctx, cancel := context.WithTimeout(e.base, deleteStepTimeout)
	defer cancel()

	now := deleteClock()
	held := store.DeletionStateHeld
	code := store.DeletionCodeCapturePending
	summary := formatRetryHoldSummary(err)
	stopped := string(state.PhaseStopped)
	noActivity := ""

	set := store.DeletionFields{
		State:        &held,
		Code:         &code,
		Error:        &summary,
		ClearLeaseAt: true,
		Phase:        &stopped,
		Activity:     &noActivity,
		Derive: func(cur *store.Agent, f *store.DeletionFields) {
			delay := deletionHoldBackoff(cur.DeletionRetryCount)
			nextCount := cur.DeletionRetryCount + 1
			nextAt := now.Add(delay).UTC().Truncate(time.Microsecond)
			f.RetryCount = &nextCount
			f.NextRetryAt = &nextAt
		},
	}

	n, err := e.s.store.UpdateAgentDeletion(ctx, e.agentID(), e.claimPred(store.DeletionStateDeleting), set)
	if err != nil {
		e.s.agentLifecycleLog.Error("delete engine: hold retry-error write failed",
			"agent_id", e.agentID(), "error", err)
		return e.abandonOutcome()
	}
	if n == 0 {
		return e.lost()
	}
	e.publishStatus(ctx)
	return deletionOutcome{kind: deletionOutcomeHeld, code: code, message: summary}
}

// restoreClaimedDeletionAfterForceGateFailure releases a freshly claimed
// deletion when the H4 force-delete gate or audit/gap write fails before
// dispatch, restoring the prior held state if the row was held or clearing
// the marker otherwise.
func (s *Server) restoreClaimedDeletionAfterForceGateFailure(ctx context.Context, plan *agentDeletionPlan) {
	if plan == nil {
		return
	}
	claim := plan.claim
	pred := store.DeletionPredicate{
		Claim:         &claim,
		States:        []string{store.DeletionStateDeleting},
		DeletedAtNull: true,
	}
	if plan.wasHeld {
		held := store.DeletionStateHeld
		code := store.DeletionCodeCapturePending
		summary := plan.priorHoldSummary
		stopped := string(state.PhaseStopped)
		noActivity := ""
		_, _ = s.store.UpdateAgentDeletion(ctx, plan.snapshot.ID, pred, store.DeletionFields{
			State:        &held,
			Code:         &code,
			Error:        &summary,
			ClearLeaseAt: true,
			Phase:        &stopped,
			Activity:     &noActivity,
		})
		return
	}
	none := store.DeletionStateNone
	empty := ""
	set := store.DeletionFields{
		State:        &none,
		Code:         &empty,
		Error:        &empty,
		ClearLeaseAt: true,
	}
	if plan.prior.Phase != "" {
		phase := plan.prior.Phase
		set.Phase = &phase
	}
	if plan.prior.Activity != "" {
		act := plan.prior.Activity
		set.Activity = &act
	}
	_, _ = s.store.UpdateAgentDeletion(ctx, plan.snapshot.ID, pred, set)
}

// forceDeletePurgeHeldAgent resolves a soft-deleted agent whose retained-files
// purge is in deletion_state=held (P6.2 R3b): verifies
// project.trajectory.force_delete, claims the soft-deleted row, synchronously
// writes the MutationAudit + terminal capture_gap row, dispatches a
// non-held retained-files purge (captureHold=false), and purges the record.
func (s *Server) forceDeletePurgeHeldAgent(w http.ResponseWriter, r *http.Request, identity Identity, agent *store.Agent, reason string) {
	ctx := r.Context()
	if !s.authorizeTrajectoryForceDelete(ctx, identity, agent) {
		writeError(w, http.StatusForbidden, ErrCodeCaptureForceDeleteForbidden,
			"Access denied: project.trajectory.force_delete is required to force-delete an agent under trajectory capture custody hold",
			map[string]interface{}{
				"agentId":   agent.ID,
				"projectId": agent.ProjectID,
			})
		return
	}

	priorSummary := agent.DeletionError
	claim, ok := s.claimForRetainedPurge(ctx, agent.ID)
	if !ok {
		fresh, err := s.store.GetAgent(ctx, agent.ID)
		if errors.Is(err, store.ErrNotFound) {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if err != nil {
			writeErrorFromErr(w, err, "")
			return
		}
		writeError(w, http.StatusConflict, ErrCodeDeleteInProgress,
			"A retained-files purge is already in progress for this agent",
			map[string]interface{}{"agentId": fresh.ID})
		return
	}

	if err := s.recordTrajectoryForceDeleteAuditAndGap(ctx, agent, reason); err != nil {
		// Restore held state so the row stays visibly held on audit failure.
		held := store.DeletionStateHeld
		code := store.DeletionCodeCapturePending
		pred := store.DeletionPredicate{Claim: &claim, States: []string{store.DeletionStateDeleting}, DeletedAtNotNull: true}
		_, _ = s.store.UpdateAgentDeletion(ctx, agent.ID, pred, store.DeletionFields{
			State:        &held,
			Code:         &code,
			Error:        &priorSummary,
			ClearLeaseAt: true,
			KeepUpdated:  true,
		})
		s.agentLifecycleLog.Error("agent force_delete (purge-held): failed to record audit/gap rows before dispatch",
			"agent_id", agent.ID, "project_id", agent.ProjectID, "error", err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
			"Failed to record trajectory force-delete audit", nil)
		return
	}

	// Best-effort purge dispatch with force=true and captureHold=false: force
	// must be able to clear a purge-held record (including a locked last-sharer
	// worktree) even if the broker is permanently unreachable.
	if dispatcher := s.GetDispatcher(); dispatcher != nil && agent.RuntimeBrokerID != "" && agent.RunID != "" {
		dctx, cancel := context.WithTimeout(api.ContextWithForceDelete(withPurgeRetained(ctx)), retainedPurgeDispatchTimeout)
		err := dispatcher.DispatchAgentDelete(dctx, agent, true, false, false, time.Time{})
		cancel()
		if err != nil {
			s.agentLifecycleLog.Warn("agent force_delete (purge-held): broker purge dispatch failed (force=true, continuing)",
				"agent_id", agent.ID, "broker_id", agent.RuntimeBrokerID, "error", err)
		}
	}

	cutoff := time.Now().UTC().Add(time.Second)
	n, err := s.withAgentSecretCleanup(ctx, agent.ID, func(txCtx context.Context) (int, error) {
		return s.store.PurgeDeletedAgentsByID(txCtx, []string{agent.ID}, cutoff)
	})
	if err != nil {
		s.agentLifecycleLog.Error("agent force_delete (purge-held): failed to purge soft-deleted agent record",
			"agent_id", agent.ID, "error", err)
		writeErrorFromErr(w, err, "")
		return
	}
	if n > 0 {
		s.startAgentStorageCleanup(agent, false)
	}
	w.WriteHeader(http.StatusNoContent)
}

// deletionHoldRetryHandler returns the recurring singleton callback that
// re-dispatches held agent deletes whose backoff timer has elapsed.
func (s *Server) deletionHoldRetryHandler() func(context.Context) {
	return func(ctx context.Context) {
		s.runDeletionHoldRetryTick(ctx)
	}
}

// runDeletionHoldRetryTick scans held agents (both live deletes and
// soft-deleted rows held for retained-files purge) due for retry and
// re-dispatches them through a small bounded worker pool. If the broker is
// unreachable, the hold stays in place with bumped backoff and never silently
// times out.
func (s *Server) runDeletionHoldRetryTick(ctx context.Context) {
	now := deleteClock()
	var softDeleteCutoff *time.Time
	if retention, _ := s.softDeleteSettings(); retention > 0 {
		cutoff := now.Add(-retention)
		softDeleteCutoff = &cutoff
	}
	agents, err := s.store.ListHeldDeletionAgents(ctx, now, softDeleteCutoff, deletionHoldRetryBatchLimit)
	if err != nil {
		s.agentLifecycleLog.Warn("deletion-hold-retry: failed to list held agents", "error", err)
		return
	}
	if len(agents) == 0 {
		return
	}

	workers := deletionHoldRetryWorkers
	if workers <= 0 {
		workers = 1
	}
	if workers > len(agents) {
		workers = len(agents)
	}

	work := make(chan *store.Agent, len(agents))
	for i := range agents {
		work <- &agents[i]
	}
	close(work)

	var wg sync.WaitGroup
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			for ag := range work {
				if ctx.Err() != nil {
					return
				}
				if !ag.DeletedAt.IsZero() {
					s.retryHeldPurgeAgent(ctx, ag, now)
				} else {
					s.retryHeldLiveAgent(ctx, ag, now)
				}
			}
		}()
	}
	wg.Wait()
}

// retryHeldLiveAgent re-dispatches one live held agent delete using its
// preserved deletion_request.
func (s *Server) retryHeldLiveAgent(ctx context.Context, ag *store.Agent, now time.Time) {
	// If the broker is currently unreachable, keep the hold intact and
	// advance its backoff instead of failing the delete. The hold never
	// silently times out; only a successful harvest or an authorized force
	// delete clears it.
	if !isManagedAgentRuntime(ag.Runtime) && !deleteSkipsBrokerCheck(ag) && ag.RuntimeBrokerID != "" && !s.brokerReachable(ctx, ag) {
		s.bumpHeldDeletionBackoff(ctx, ag, now)
		return
	}
	storedReq, ok := storedDeletionRequest(ag)
	params := agentDeleteParams{
		deleteFiles:  true,
		removeBranch: true,
		requestedBy:  "deletion-hold-retry",
	}
	if ok {
		params.deleteFiles = storedReq.DeleteFiles
		params.removeBranch = storedReq.RemoveBranch
		params.requestedBy = storedReq.RequestedBy
	}
	plan, err := s.claimAgentDeletion(ctx, ag.ID, params)
	if err != nil {
		s.agentLifecycleLog.Warn("deletion-hold-retry: failed to claim held agent",
			"agent_id", ag.ID, "error", err)
		return
	}
	if plan == nil {
		return
	}
	s.events.PublishAgentStatus(ctx, plan.snapshot)
	done := s.runAgentDeletion(ctx, plan)
	select {
	case <-done:
	case <-ctx.Done():
	}
}

// retryHeldPurgeAgent retries a soft-deleted agent whose retained-files purge
// is under custody hold, using the same exponential backoff cadence as live
// held deletes. When SoftDeleteRetention <= 0, purging is disabled (matching
// purgeHandler), so held soft-deleted rows remain untouched until retention is
// re-enabled.
func (s *Server) retryHeldPurgeAgent(ctx context.Context, ag *store.Agent, now time.Time) {
	retention, _ := s.softDeleteSettings()
	if retention <= 0 {
		return
	}
	cutoff := now.Add(-retention)
	if s.settleRetainedFiles(ctx, ag, cutoff) != retainedPurgeRemove {
		return
	}
	n, err := s.withAgentSecretCleanup(ctx, ag.ID, func(txCtx context.Context) (int, error) {
		return s.store.PurgeDeletedAgentsByID(txCtx, []string{ag.ID}, cutoff)
	})
	if err != nil {
		s.agentLifecycleLog.Warn("deletion-hold-retry: failed to purge held soft-deleted agent",
			"agent_id", ag.ID, "error", err)
		return
	}
	if n > 0 {
		s.startAgentStorageCleanup(ag, false)
	}
}

// bumpHeldDeletionBackoff advances a held agent's retry count and next retry
// time without releasing the hold (used when the broker is offline/gone).
// Works for both live and soft-deleted held rows, and also recovers a
// crash-expired (deleting, capture_pending) row back to held without
// downgrading a live in-flight deleting claim.
func (s *Server) bumpHeldDeletionBackoff(ctx context.Context, ag *store.Agent, now time.Time) {
	claim := ag.DeletionClaim
	held := store.DeletionStateHeld
	code := store.DeletionCodeCapturePending
	pred := store.DeletionPredicate{
		Claim:            &claim,
		Codes:            []string{store.DeletionCodeCapturePending},
		DeletedAtNull:    ag.DeletedAt.IsZero(),
		DeletedAtNotNull: !ag.DeletedAt.IsZero(),
	}
	switch ag.DeletionState {
	case store.DeletionStateHeld:
		pred.States = []string{store.DeletionStateHeld}
	case store.DeletionStateDeleting:
		pred.States = []string{store.DeletionStateDeleting}
		pred.LeaseExpiredBefore = &now
	default:
		return
	}
	set := store.DeletionFields{
		State:        &held,
		Code:         &code,
		ClearLeaseAt: true,
		KeepUpdated:  true,
		Derive: func(cur *store.Agent, f *store.DeletionFields) {
			delay := deletionHoldBackoff(cur.DeletionRetryCount)
			nextCount := cur.DeletionRetryCount + 1
			nextAt := now.Add(delay).UTC().Truncate(time.Microsecond)
			f.RetryCount = &nextCount
			f.NextRetryAt = &nextAt
		},
	}
	if _, err := s.store.UpdateAgentDeletion(ctx, ag.ID, pred, set); err != nil {
		s.agentLifecycleLog.Warn("deletion-hold-retry: failed to bump backoff for unreachable broker",
			"agent_id", ag.ID, "error", err)
	}
}

// authorizeTrajectoryForceDelete reports whether identity holds
// project.trajectory.force_delete on agent's project.
func (s *Server) authorizeTrajectoryForceDelete(ctx context.Context, identity Identity, agent *store.Agent) bool {
	if identity == nil || agent == nil || agent.ProjectID == "" {
		return false
	}
	// Only user identities can hold project.trajectory.force_delete (agents
	// never receive this permission).
	if _, ok := identity.(UserIdentity); !ok {
		return false
	}
	if s.authzService == nil {
		return false
	}
	decision := s.authzService.CheckAccess(ctx, identity, Resource{
		Type: "project",
		ID:   agent.ProjectID,
	}, ActionTrajectoryForceDelete)
	return decision.Allowed
}

// recordTrajectoryForceDeleteAuditAndGap synchronously writes the mandatory
// MutationAudit row (trajectory_harvest=forced) and terminal
// trajectory_harvests gap row (trigger=force_delete, outcome=forced,
// trajectory=skipped, usage=skipped) before dispatching a privileged force
// delete that bypasses custody hold (H3a exit 2).
func (s *Server) recordTrajectoryForceDeleteAuditAndGap(ctx context.Context, agent *store.Agent, reason string) error {
	return s.recordTrajectoryCaptureGap(ctx, agent, "forced", reason)
}

// recordTrajectoryCaptureLossAuditAndGap synchronously writes the mandatory
// MutationAudit row (trajectory_harvest=lost) and terminal
// trajectory_harvests capture_gap row (trigger=force_delete, outcome=forced,
// trajectory=skipped, usage=skipped) for an explicit loss path (H3a exit 3),
// such as a purge-held agent whose broker record has been permanently removed.
func (s *Server) recordTrajectoryCaptureLossAuditAndGap(ctx context.Context, agent *store.Agent, reason string) error {
	return s.recordTrajectoryCaptureGap(ctx, agent, "lost", reason)
}

func (s *Server) recordTrajectoryCaptureGap(ctx context.Context, agent *store.Agent, auditHarvest, reason string) error {
	now := time.Now().UTC().Truncate(time.Microsecond)
	reason = strings.ToValidUTF8(strings.TrimSpace(reason), "")
	if reason == "" {
		reason = defaultForceDeleteHoldReason
	} else if len(reason) > telemetrycontract.TrajectoryHarvestMaxErrorBytes {
		reason = strings.ToValidUTF8(reason[:telemetrycontract.TrajectoryHarvestMaxErrorBytes], "")
	}

	// Look up latest pre_delete harvest row to copy pending figures into the
	// terminal capture_gap row if present.
	var (
		pendingBytes       int64
		oldestPendingAt    *time.Time
		usageEventsPending int
		runID              = agent.RunID
	)
	if latest, err := s.store.LatestTrajectoryHarvest(ctx, agent.ID, telemetrycontract.TrajectoryHarvestTriggerPreDelete); err == nil && latest != nil {
		pendingBytes = latest.PendingBytes
		oldestPendingAt = latest.OldestPendingAt
		usageEventsPending = latest.UsageEventsPending
		if runID == "" {
			runID = latest.RunID
		}
	} else if err != nil && !errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("read latest pre_delete harvest: %w", err)
	}

	auditSummary := map[string]interface{}{
		"agent_id":             agent.ID,
		"project_id":           agent.ProjectID,
		"reason":               reason,
		"trajectory_harvest":   auditHarvest,
		"prior_deletion_state": agent.DeletionState,
		"pending_bytes":        pendingBytes,
		"usage_events_pending": usageEventsPending,
	}
	summaryBytes, err := json.Marshal(auditSummary)
	if err != nil {
		return fmt.Errorf("marshal force_delete audit summary: %w", err)
	}

	auditRecord := &store.MutationAuditRecord{
		Timestamp:    now,
		MutationType: mutationTypeTrajForceDelete,
		TargetType:   "agent",
		TargetID:     agent.ID,
		AfterSummary: string(summaryBytes),
	}
	auditActorFromContext(ctx).ApplyActor(auditRecord)
	if auditRecord.ActorPrincipalKind == "" {
		auditRecord.ActorPrincipalKind = "system"
		auditRecord.ActorPrincipalID = "hub"
	}
	if err := s.store.CreateMutationAudit(ctx, auditRecord); err != nil {
		return fmt.Errorf("create force_delete mutation audit: %w", err)
	}

	hubID := s.usageLedgerHubID()
	if hubID == "" {
		hubID = "local"
	}
	brokerID := agent.RuntimeBrokerID
	if brokerID == "" {
		brokerID = "hub"
	}
	_, err = s.store.CreateTrajectoryHarvest(ctx, &store.TrajectoryHarvest{
		HarvestID:          uuid.NewString(),
		HubID:              hubID,
		ProjectID:          agent.ProjectID,
		AgentID:            agent.ID,
		BrokerID:           brokerID,
		RunID:              runID,
		Trigger:            telemetrycontract.TrajectoryHarvestTriggerForceDelete,
		Outcome:            telemetrycontract.TrajectoryHarvestOutcomeForced,
		Trajectory:         telemetrycontract.TrajectoryHarvestTrajectorySkipped,
		Usage:              telemetrycontract.TrajectoryHarvestUsageSkipped,
		PendingBytes:       pendingBytes,
		OldestPendingAt:    oldestPendingAt,
		UsageEventsPending: usageEventsPending,
		ErrorCode:          "capture_gap",
		Error:              reason,
		StartedAt:          now,
		FinishedAt:         now,
		CreatedAt:          now,
	})
	if err != nil {
		return fmt.Errorf("create force_delete trajectory harvest gap row: %w", err)
	}
	return nil
}
