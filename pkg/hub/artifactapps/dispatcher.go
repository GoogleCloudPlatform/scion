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

package artifactapps

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
)

const (
	defaultSweepInterval    = 30 * time.Second
	defaultDispatchInterval = 1 * time.Second
	defaultDispatchTimeout  = 10 * time.Second
	defaultDeferBackoff     = 2 * time.Second
	defaultBatchSize        = 100
)

// Deps supplies the Hub dependencies for the interactive artifact app
// dispatcher and retention sweeper without importing pkg/hub.
type Deps struct {
	ArtifactStore    func() artifacts.Store
	FeatureEnabled   func() bool
	Transport        AppReferenceTransport
	ExecTransport    AppExecTransport
	RevalidateViewer func(ctx context.Context, projectID, ownerAgentID string, snap artifacts.AppAuthoritySnapshot) (allowed bool, temporaryErr error)
	EvaluatePolicy   func(ctx context.Context, projectID, ownerAgentID, action, canonicalInputJSON string, snap artifacts.AppAuthoritySnapshot) error
	OnRequestChanged func(requestID string)
	Logger           *slog.Logger
	Now              func() time.Time
	SweepInterval    time.Duration
	DispatchInterval time.Duration
	DispatchTimeout  time.Duration
	BatchSize        int
}

// Dispatcher owns the asynchronous claim, reference dispatch, lease recovery,
// deadline expiry, 24h scrub, and 7d receipt deletion loops for interactive
// artifact apps.
type Dispatcher struct {
	deps    Deps
	nudgeCh chan struct{}

	mu            sync.RWMutex
	transport     AppReferenceTransport
	execTransport AppExecTransport
}

// NewDispatcher creates a Dispatcher from deps.
func NewDispatcher(deps Deps) *Dispatcher {
	if deps.SweepInterval <= 0 {
		deps.SweepInterval = defaultSweepInterval
	}
	if deps.DispatchInterval <= 0 {
		deps.DispatchInterval = defaultDispatchInterval
	}
	if deps.DispatchTimeout <= 0 {
		deps.DispatchTimeout = defaultDispatchTimeout
	}
	if deps.BatchSize <= 0 {
		deps.BatchSize = defaultBatchSize
	}
	t := deps.Transport
	if t == nil {
		t = UnconfiguredTransport{}
	}
	return &Dispatcher{
		deps:          deps,
		nudgeCh:       make(chan struct{}, 1),
		transport:     t,
		execTransport: deps.ExecTransport,
	}
}

// SetExecTransport replaces the AppExecTransport at runtime.
func (d *Dispatcher) SetExecTransport(t AppExecTransport) {
	d.mu.Lock()
	d.execTransport = t
	d.mu.Unlock()
}

func (d *Dispatcher) getExecTransport() AppExecTransport {
	d.mu.RLock()
	t := d.execTransport
	d.mu.RUnlock()
	return t
}

// ResolveExecTarget delegates to the installed AppExecTransport so admission
// checks can verify non-shell exec capability before admitting a handled action.
func (d *Dispatcher) ResolveExecTarget(ctx context.Context, projectID, agentID string) (TargetPlacement, error) {
	et := d.getExecTransport()
	if et == nil {
		return TargetPlacement{AgentID: agentID, ProjectID: projectID, Running: false, Compatible: false}, nil
	}
	return et.ResolveExecTarget(ctx, projectID, agentID)
}

// SetTransport replaces the AppReferenceTransport at runtime (used by Slice 2
// wiring or tests).
func (d *Dispatcher) SetTransport(t AppReferenceTransport) {
	if t == nil {
		t = UnconfiguredTransport{}
	}
	d.mu.Lock()
	d.transport = t
	d.mu.Unlock()
}

func (d *Dispatcher) getTransport() AppReferenceTransport {
	d.mu.RLock()
	t := d.transport
	d.mu.RUnlock()
	return t
}

// ResolveTarget delegates to the installed AppReferenceTransport so admission
// checks can verify target running state and negotiated broker/agent
// compatibility before admitting a request.
func (d *Dispatcher) ResolveTarget(ctx context.Context, projectID, agentID string) (TargetPlacement, error) {
	return d.getTransport().ResolveTarget(ctx, projectID, agentID)
}

func (d *Dispatcher) now() time.Time {
	if d.deps.Now != nil {
		return d.deps.Now().UTC()
	}
	return time.Now().UTC()
}

func (d *Dispatcher) featureEnabled() bool {
	return d.deps.FeatureEnabled != nil && d.deps.FeatureEnabled()
}

func (d *Dispatcher) store() artifacts.Store {
	if d.deps.ArtifactStore == nil {
		return nil
	}
	return d.deps.ArtifactStore()
}

func (d *Dispatcher) notifyChanged(requestID string) {
	if d.deps.OnRequestChanged != nil && requestID != "" {
		d.deps.OnRequestChanged(requestID)
	}
}

// NotifyChanged notifies any waiting viewer long-pollers that requestID
// advanced its revision.
func (d *Dispatcher) NotifyChanged(requestID string) {
	d.notifyChanged(requestID)
}

func (d *Dispatcher) auditLog(ctx context.Context, principalID, operation, action, disposition string) {
	if artifacts.IsAppSelfTestViewer(principalID) {
		return
	}
	log := d.deps.Logger
	if log == nil {
		log = slog.Default()
	}
	// Restricted content-free audit: principal, operation, action, time, and
	// disposition only — never log input, result, or viewer credentials.
	log.InfoContext(ctx, "artifact_app_audit",
		"principal", principalID,
		"operation", operation,
		"action", action,
		"time", d.now().UTC().Format(time.RFC3339),
		"disposition", disposition,
	)
}

func (d *Dispatcher) auditExecLog(ctx context.Context, principalID, operation, action, argvDigest, execOutcome string, exitCode *int, durationMS int64, disposition string) {
	if artifacts.IsAppSelfTestViewer(principalID) {
		return
	}
	log := d.deps.Logger
	if log == nil {
		log = slog.Default()
	}
	// Content-free audit: never log raw argv, viewer input, output, or stdio.
	attrs := []any{
		"principal", principalID,
		"operation", operation,
		"action", action,
		"argv_digest", argvDigest,
		"time", d.now().UTC().Format(time.RFC3339),
		"disposition", disposition,
	}
	if execOutcome != "" {
		attrs = append(attrs, "exec_outcome", execOutcome)
	}
	if exitCode != nil {
		attrs = append(attrs, "exit_code", *exitCode)
	}
	if durationMS > 0 {
		attrs = append(attrs, "duration_ms", durationMS)
	}
	log.InfoContext(ctx, "artifact_app_audit", attrs...)
}

// Nudge wakes the background dispatcher loop promptly after a request is
// admitted.
func (d *Dispatcher) Nudge(_ string) {
	select {
	case d.nudgeCh <- struct{}{}:
	default:
	}
}

// Run drives dispatch and retention sweeps until ctx is canceled.
// Disablement (FeatureEnabled() == false) stops dispatch while keeping lease
// recovery, deadline expiry, 24h scrub, and 7d receipt cleanup running.
func (d *Dispatcher) Run(ctx context.Context) {
	dispatchTicker := time.NewTicker(d.deps.DispatchInterval)
	defer dispatchTicker.Stop()
	sweepTicker := time.NewTicker(d.deps.SweepInterval)
	defer sweepTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-d.nudgeCh:
			_ = d.DispatchEligibleOnce(ctx)
		case <-dispatchTicker.C:
			_ = d.DispatchEligibleOnce(ctx)
			_ = d.PollSentExecOnce(ctx)
		case <-sweepTicker.C:
			_, _ = d.SweepOnce(ctx)
		}
	}
}

// SweepStats summarizes one bounded retention and recovery sweep.
type SweepStats struct {
	RecoveredLeases int
	Expired         int
	Scrubbed        int
	DeletedReceipts int
}

// SweepOnce executes one bounded batch (default 100) of lease recovery,
// deadline expiry, 24h body/authority/error scrub, and 7d receipt deletion.
// It runs even when hub.artifacts_apps is disabled.
func (d *Dispatcher) SweepOnce(ctx context.Context) (SweepStats, error) {
	st := d.store()
	if st == nil {
		return SweepStats{}, nil
	}
	now := d.now()
	var stats SweepStats
	var firstErr error

	if n, err := st.RecoverExpiredAppLeases(ctx, now, artifacts.AppRequestMaxAmbiguousAttempts, d.deps.BatchSize); err != nil {
		firstErr = err
	} else {
		stats.RecoveredLeases = n
	}

	if n, err := st.SweepExpiredAppRequests(ctx, now, d.deps.BatchSize); err != nil && firstErr == nil {
		firstErr = err
	} else {
		stats.Expired = n
	}

	if n, err := st.ScrubCompletedAppRequests(ctx, now.Add(-artifacts.AppRequestScrubAfter), now, d.deps.BatchSize); err != nil && firstErr == nil {
		firstErr = err
	} else {
		stats.Scrubbed = n
	}

	if n, err := st.DeleteOldAppReceipts(ctx, now.Add(-artifacts.AppRequestRetentionAfter), d.deps.BatchSize); err != nil && firstErr == nil {
		firstErr = err
	} else {
		stats.DeletedReceipts = n
	}

	return stats, firstErr
}

// DispatchEligibleOnce scans eligible targets and attempts to dispatch the
// oldest queued request per target. Returns immediately when the feature is
// disabled.
func (d *Dispatcher) DispatchEligibleOnce(ctx context.Context) error {
	if !d.featureEnabled() {
		return nil
	}
	st := d.store()
	if st == nil {
		return nil
	}
	targets, err := st.ListEligibleAppTargets(ctx, d.now(), d.deps.BatchSize)
	if err != nil {
		return err
	}
	var firstErr error
	for _, targetID := range targets {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := d.DispatchTargetOnce(ctx, targetID); err != nil {
			log := d.deps.Logger
			if log == nil {
				log = slog.Default()
			}
			log.WarnContext(ctx, "artifact_app_dispatch_target_error",
				"target_agent_id", targetID,
				"error", err,
			)
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
	}
	return firstErr
}

// DispatchTargetOnce claims and dispatches the oldest eligible queued request
// for targetAgentID. No database transaction spans network I/O.
func (d *Dispatcher) DispatchTargetOnce(ctx context.Context, targetAgentID string) error {
	if !d.featureEnabled() {
		return nil
	}
	st := d.store()
	if st == nil {
		return nil
	}
	now := d.now()
	transport := d.getTransport()

	// Resolve target placement before claiming so we record the live run/broker
	// on claim and avoid charging attempts when a hold is active.
	placement, perr := transport.ResolveTarget(ctx, "", targetAgentID)
	if perr != nil {
		// Transient placement lookup error: leave queued, charge no attempt.
		return nil
	}
	if placement.Held {
		// Active delivery or governance hold: defer head without charging an attempt.
		return nil
	}

	req, err := st.ClaimNextAppRequest(ctx, targetAgentID, placement.RunID, placement.BrokerID, artifacts.AppRequestLeaseTTL, now)
	if err != nil || req == nil {
		return err
	}

	// Verify app version is still enabled.
	appVer, err := st.GetAppVersionByID(ctx, req.VersionID)
	if err != nil {
		if errors.Is(err, artifacts.ErrNotFound) {
			_, _ = st.FailOrCancelAppRequest(ctx, req.ID, req.Revision, artifacts.AppRequestStateCanceled, artifacts.AppErrorAppInvalidated, d.now())
			d.notifyChanged(req.ID)
			d.auditLog(ctx, req.ViewerID, "dispatch", req.Action, "canceled_invalidated")
			return nil
		}
		_, _ = st.DeferAppRequestClaim(ctx, req.ID, req.LeaseID, d.now().Add(defaultDeferBackoff))
		return err
	}
	if appVer.DisabledAt != nil || appVer.OwnerAgentID != targetAgentID {
		_, _ = st.FailOrCancelAppRequest(ctx, req.ID, req.Revision, artifacts.AppRequestStateCanceled, artifacts.AppErrorAppInvalidated, d.now())
		d.notifyChanged(req.ID)
		d.auditLog(ctx, req.ViewerID, "dispatch", req.Action, "canceled_invalidated")
		return nil
	}

	// Look up whether this action has a registered deterministic exec handler
	// before checking runtime compatibility so handled actions fail closed and
	// never fall back to LLM delivery.
	execHandler, herr := st.ResolveAppHandler(ctx, req.ArtifactID, req.Action)
	if herr != nil && !errors.Is(herr, artifacts.ErrNotFound) {
		_, _ = st.DeferAppRequestClaim(ctx, req.ID, req.LeaseID, d.now().Add(defaultDeferBackoff))
		return herr
	}

	// A definitely stopped target fails accepted work without waking it.
	if !placement.Running {
		_, _ = st.FailOrCancelAppRequest(ctx, req.ID, req.Revision, artifacts.AppRequestStateFailed, artifacts.AppErrorAgentUnavailable, d.now())
		d.notifyChanged(req.ID)
		d.auditLog(ctx, req.ViewerID, "dispatch", req.Action, "failed_agent_unavailable")
		return nil
	}

	if execHandler != nil {
		if execHandler.OwnerAgentID != targetAgentID || execHandler.ProjectID != appVer.ProjectID {
			_, _ = st.FailOrCancelAppRequest(ctx, req.ID, req.Revision, artifacts.AppRequestStateCanceled, artifacts.AppErrorAppInvalidated, d.now())
			d.notifyChanged(req.ID)
			d.auditLog(ctx, req.ViewerID, "dispatch", req.Action, "canceled_handler_owner_mismatch")
			return nil
		}
		execTransport := d.getExecTransport()
		if execTransport == nil {
			_, _ = st.FailOrCancelAppRequest(ctx, req.ID, req.Revision, artifacts.AppRequestStateFailed, artifacts.AppErrorAgentUnavailable, d.now())
			d.notifyChanged(req.ID)
			d.auditExecLog(ctx, req.ViewerID, "exec_dispatch", req.Action, execHandler.ArgvDigest, "", nil, 0, "failed_exec_unconfigured")
			return nil
		}
		execPlacement, eperr := execTransport.ResolveExecTarget(ctx, appVer.ProjectID, targetAgentID)
		if eperr != nil {
			_, _ = st.DeferAppRequestClaim(ctx, req.ID, req.LeaseID, d.now().Add(defaultDeferBackoff))
			return nil
		}
		if !execPlacement.Running {
			_, _ = st.FailOrCancelAppRequest(ctx, req.ID, req.Revision, artifacts.AppRequestStateFailed, artifacts.AppErrorAgentUnavailable, d.now())
			d.notifyChanged(req.ID)
			d.auditExecLog(ctx, req.ViewerID, "exec_dispatch", req.Action, execHandler.ArgvDigest, "", nil, 0, "failed_agent_unavailable")
			return nil
		}
		if execPlacement.Held || !execPlacement.Compatible {
			retryAfter := execPlacement.RetryAfter
			if retryAfter <= 0 {
				retryAfter = defaultDeferBackoff
			}
			_, _ = st.DeferAppRequestClaim(ctx, req.ID, req.LeaseID, d.now().Add(retryAfter))
			return nil
		}
	} else if !placement.Compatible {
		retryAfter := placement.RetryAfter
		if retryAfter <= 0 {
			retryAfter = defaultDeferBackoff
		}
		_, _ = st.DeferAppRequestClaim(ctx, req.ID, req.LeaseID, d.now().Add(retryAfter))
		return nil
	}

	// Revalidate originating viewer authority under current policy and stored
	// non-secret credential bounds.
	var snap artifacts.AppAuthoritySnapshot
	if req.AuthoritySnapshot == "" || json.Unmarshal([]byte(req.AuthoritySnapshot), &snap) != nil {
		_, _ = st.FailOrCancelAppRequest(ctx, req.ID, req.Revision, artifacts.AppRequestStateCanceled, artifacts.AppErrorAuthorityRevoked, d.now())
		d.notifyChanged(req.ID)
		d.auditLog(ctx, req.ViewerID, "dispatch", req.Action, "canceled_authority_invalid")
		return nil
	}
	if d.deps.RevalidateViewer != nil {
		allowed, tempErr := d.deps.RevalidateViewer(ctx, appVer.ProjectID, targetAgentID, snap)
		if tempErr != nil {
			// Distinguish temporary store errors: defer and withhold data.
			_, _ = st.DeferAppRequestClaim(ctx, req.ID, req.LeaseID, d.now().Add(defaultDeferBackoff))
			return nil
		}
		if !allowed {
			_, _ = st.FailOrCancelAppRequest(ctx, req.ID, req.Revision, artifacts.AppRequestStateCanceled, artifacts.AppErrorAuthorityRevoked, d.now())
			d.notifyChanged(req.ID)
			d.auditLog(ctx, req.ViewerID, "dispatch", req.Action, "canceled_authority_revoked")
			return nil
		}
	}

	// Re-evaluate project message policies before dispatching (skipped for
	// owner-initiated handler self-tests, which have no viewer message).
	if d.deps.EvaluatePolicy != nil && snap.CredentialKind != artifacts.AppCredentialKindSelfTest {
		if perr := d.deps.EvaluatePolicy(ctx, appVer.ProjectID, targetAgentID, req.Action, req.InputJSON, snap); perr != nil {
			if errors.Is(perr, artifacts.ErrAppPolicyDenied) {
				_, _ = st.FailOrCancelAppRequest(ctx, req.ID, req.Revision, artifacts.AppRequestStateFailed, artifacts.AppErrorPolicyDenied, d.now())
				d.notifyChanged(req.ID)
				d.auditLog(ctx, req.ViewerID, "dispatch", req.Action, "failed_policy_denied")
				return nil
			}
			_, _ = st.DeferAppRequestClaim(ctx, req.ID, req.LeaseID, d.now().Add(defaultDeferBackoff))
			return nil
		}
	}

	if execHandler != nil {
		return d.dispatchExecHandler(ctx, st, req, appVer, placement, execHandler)
	}
	if snap.CredentialKind == artifacts.AppCredentialKindSelfTest {
		// Owner self-tests must never fall back to LLM reference delivery if
		// the handler was deleted between admission and claim.
		_, _ = st.FailOrCancelAppRequest(ctx, req.ID, req.Revision, artifacts.AppRequestStateCanceled, artifacts.AppErrorAppInvalidated, d.now())
		d.notifyChanged(req.ID)
		return nil
	}

	expiresAt := req.Deadline
	if req.LeaseUntil != nil && req.LeaseUntil.Before(expiresAt) {
		expiresAt = *req.LeaseUntil
	}
	ref := AppReferenceDelivery{
		V:          AppReferenceDeliveryVersion,
		ProjectID:  appVer.ProjectID,
		AgentID:    targetAgentID,
		RunID:      placement.RunID,
		ArtifactID: req.ArtifactID,
		RequestID:  req.ID,
		DeliveryID: req.DeliveryID,
		LeaseID:    req.LeaseID,
		ExpiresAt:  expiresAt.UTC(),
	}

	dispatchCtx, cancel := context.WithTimeout(ctx, d.deps.DispatchTimeout)
	outcome, derr := transport.DispatchReference(dispatchCtx, ref)
	cancel()

	finishNow := d.now()
	if derr != nil {
		outcome = DeliveryOutcome{Kind: DeliveryAmbiguous}
	}

	switch outcome.Kind {
	case DeliveryAccepted:
		if updated, _ := st.MarkAppRequestSent(ctx, req.ID, req.LeaseID, 0, finishNow); updated {
			d.notifyChanged(req.ID)
			d.auditLog(ctx, req.ViewerID, "dispatch", req.Action, "sent")
		}

	case DeliveryDeferred:
		retryAfter := outcome.RetryAfter
		if retryAfter <= 0 {
			retryAfter = defaultDeferBackoff
		}
		_, _ = st.DeferAppRequestClaim(ctx, req.ID, req.LeaseID, finishNow.Add(retryAfter))

	case DeliveryPermanentFailure:
		errCode := outcome.ErrorCode
		if errCode == "" {
			errCode = artifacts.AppErrorAgentUnavailable
		}
		if updated, _ := st.FailClaimedAppRequest(ctx, req.ID, req.LeaseID, errCode, finishNow); updated {
			d.notifyChanged(req.ID)
			d.auditLog(ctx, req.ViewerID, "dispatch", req.Action, "failed_"+errCode)
		}

	default: // DeliveryAmbiguous
		var backoff time.Duration
		if req.AttemptCount == 0 {
			backoff = 1 * time.Second
		} else {
			backoff = 4 * time.Second
		}
		failed, updated, _ := st.RecordAppRequestAmbiguousAttempt(
			ctx, req.ID, req.LeaseID,
			artifacts.AppRequestMaxAmbiguousAttempts,
			finishNow.Add(backoff), finishNow,
		)
		if updated && failed {
			d.notifyChanged(req.ID)
			d.auditLog(ctx, req.ViewerID, "dispatch", req.Action, "failed_delivery_exhausted")
		}
	}
	return nil
}

func (d *Dispatcher) dispatchExecHandler(ctx context.Context, st artifacts.Store, req *artifacts.AppRequest, appVer *artifacts.AppVersion, placement TargetPlacement, handler *artifacts.AppHandler) error {
	execTransport := d.getExecTransport()
	if execTransport == nil {
		_, _ = st.FailClaimedAppRequest(ctx, req.ID, req.LeaseID, artifacts.AppErrorAgentUnavailable, d.now())
		d.notifyChanged(req.ID)
		return nil
	}

	now := d.now()
	notAfter := now.Add(30 * time.Second)
	if req.Deadline.Before(notAfter) {
		notAfter = req.Deadline
	}
	if req.LeaseUntil != nil && req.LeaseUntil.Before(notAfter) {
		notAfter = *req.LeaseUntil
	}

	timeoutS := handler.TimeoutS
	if timeoutS <= 0 {
		timeoutS = artifacts.DefaultAppHandlerTimeoutS
	}
	if timeoutS > artifacts.MaxAppHandlerTimeoutS {
		timeoutS = artifacts.MaxAppHandlerTimeoutS
	}
	if rem := int(req.Deadline.Sub(now).Seconds()); rem < timeoutS {
		if rem < artifacts.MinAppHandlerTimeoutS {
			rem = artifacts.MinAppHandlerTimeoutS
		}
		timeoutS = rem
	}

	workdir := handler.Workdir
	if workdir == "" {
		workdir = artifacts.DefaultAppHandlerWorkdir
	}

	execReq := AppExecDispatch{
		ProjectID:      appVer.ProjectID,
		AgentID:        req.TargetAgentID,
		RunID:          placement.RunID,
		ArtifactID:     req.ArtifactID,
		RequestID:      req.ID,
		DeliveryID:     req.DeliveryID,
		Action:         req.Action,
		Seq:            appVer.Seq,
		Deadline:       req.Deadline.UTC(),
		NotAfterUnixMS: notAfter.UTC().UnixMilli(),
		Argv:           handler.Argv,
		ArgvDigest:     handler.ArgvDigest,
		Workdir:        workdir,
		TimeoutS:       timeoutS,
	}

	dispatchCtx, cancel := context.WithTimeout(ctx, d.deps.DispatchTimeout)
	outcome, derr := execTransport.StartExec(dispatchCtx, execReq)
	cancel()

	finishNow := d.now()
	if derr != nil {
		outcome = AppExecOutcome{Kind: AppExecAmbiguous}
	}

	switch outcome.Kind {
	case AppExecStarted, AppExecAmbiguous:
		// Transition to sent on both accepted and ambiguous post-send errors
		// so RecoverExpiredAppLeases never requeues and blindly re-execs the
		// handler. PollSentExecOnce resolves ambiguous runs via exec-status.
		disp := "sent"
		if outcome.Kind == AppExecAmbiguous {
			disp = "sent_ambiguous"
		}
		if updated, _ := st.MarkAppRequestExecSent(ctx, req.ID, req.LeaseID, handler.ArgvDigest, finishNow); updated {
			d.notifyChanged(req.ID)
			d.auditExecLog(ctx, req.ViewerID, "exec_dispatch", req.Action, handler.ArgvDigest, "", nil, 0, disp)
		}

	case AppExecDeferred:
		retryAfter := outcome.RetryAfter
		if retryAfter <= 0 {
			retryAfter = defaultDeferBackoff
		}
		_, _ = st.DeferAppRequestClaim(ctx, req.ID, req.LeaseID, finishNow.Add(retryAfter))

	case AppExecPermanentFailure:
		errCode := outcome.ErrorCode
		if errCode == "" {
			errCode = artifacts.AppErrorCannotAnswer
		}
		if updated, _ := st.FailClaimedAppRequest(ctx, req.ID, req.LeaseID, errCode, finishNow); updated {
			d.notifyChanged(req.ID)
			d.auditExecLog(ctx, req.ViewerID, "exec_dispatch", req.Action, handler.ArgvDigest, "", nil, 0, "failed_"+errCode)
		}

	default:
		if updated, _ := st.MarkAppRequestExecSent(ctx, req.ID, req.LeaseID, handler.ArgvDigest, finishNow); updated {
			d.notifyChanged(req.ID)
			d.auditExecLog(ctx, req.ViewerID, "exec_dispatch", req.Action, handler.ArgvDigest, "", nil, 0, "sent_ambiguous")
		}
	}
	return nil
}

// PollSentExecOnce polls AgentExecRunStatus for non-terminal exec-dispatched
// sent requests so crashed, timed-out, or silent-exit handlers fail promptly
// with cannot_answer instead of stalling until the 5m deadline. It runs even
// when hub.artifacts_apps is toggled off mid-run (matching AC18).
func (d *Dispatcher) PollSentExecOnce(ctx context.Context) error {
	st := d.store()
	execTransport := d.getExecTransport()
	if st == nil || execTransport == nil {
		return nil
	}
	reqs, err := st.ListSentExecAppRequests(ctx, d.deps.BatchSize)
	if err != nil {
		return err
	}
	for i := range reqs {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		req := &reqs[i]
		if req.ClaimRunID == "" || req.DeliveryID == "" {
			continue
		}
		pollCtx, cancel := context.WithTimeout(ctx, d.deps.DispatchTimeout)
		status, perr := execTransport.PollExecStatus(pollCtx, req.TargetAgentID, req.ClaimRunID, req.DeliveryID)
		cancel()
		if perr != nil {
			continue
		}
		if status.Running {
			continue
		}
		if !status.Finished && !status.Unknown {
			continue
		}
		// Re-read request before failing to avoid clobbering a fast handler
		// that already posted a terminal response.
		cur, gerr := st.GetAppRequest(ctx, req.ArtifactID, req.ID)
		if gerr != nil || artifacts.IsTerminalAppRequestState(cur.State) {
			continue
		}
		outcomeName := status.Outcome
		if status.Unknown && outcomeName == "" {
			outcomeName = "unknown"
		}
		if updated, _ := st.FailOrCancelAppRequest(ctx, cur.ID, cur.Revision, artifacts.AppRequestStateFailed, artifacts.AppErrorCannotAnswer, d.now()); updated {
			d.notifyChanged(cur.ID)
			d.auditExecLog(ctx, cur.ViewerID, "exec_finish", cur.Action, cur.ExecArgvDigest, outcomeName, status.ExitCode, status.DurationMS, "failed_cannot_answer")
		}
	}
	return nil
}
