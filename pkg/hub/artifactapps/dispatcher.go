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

	mu        sync.RWMutex
	transport AppReferenceTransport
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
		deps:      deps,
		nudgeCh:   make(chan struct{}, 1),
		transport: t,
	}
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

	// A definitely stopped target fails accepted work without waking it.
	if !placement.Running {
		_, _ = st.FailOrCancelAppRequest(ctx, req.ID, req.Revision, artifacts.AppRequestStateFailed, artifacts.AppErrorAgentUnavailable, d.now())
		d.notifyChanged(req.ID)
		d.auditLog(ctx, req.ViewerID, "dispatch", req.Action, "failed_agent_unavailable")
		return nil
	}
	if !placement.Compatible {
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

	// Re-evaluate project message policies before dispatching.
	if d.deps.EvaluatePolicy != nil {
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
