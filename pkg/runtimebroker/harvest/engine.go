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

package harvest

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/telemetry"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/shipper"
	"github.com/GoogleCloudPlatform/scion/pkg/util/filelock"
	"github.com/GoogleCloudPlatform/scion/pkg/util/pathcanon"
	"github.com/GoogleCloudPlatform/scion/pkg/util/privatefs"
	"github.com/google/uuid"
)

const (
	// DefaultAttemptTimeout bounds each harvest attempt (contract §5).
	DefaultAttemptTimeout = 60 * time.Second

	// defaultReportPostTimeout bounds the best-effort harvest report POST when
	// the main harvest attempt context has already expired.
	defaultReportPostTimeout = 5 * time.Second

	// defaultAccountingTimeout bounds the post-attempt stat-only pending bytes
	// pass when the attempt deadline has already expired (Pass 5 R2).
	defaultAccountingTimeout = 2 * time.Second

	// maxReportErrorBytes is the maximum byte length of Report.Error (contract §3).
	maxReportErrorBytes = 1024

	// maxUnavailableTracked caps unavailableReported so a long-lived broker
	// cannot accumulate unbounded entries.
	maxUnavailableTracked = 4096
)

type agentLockEntry struct {
	ch   chan struct{}
	refs int
}

// Config configures a broker harvest Engine.
type Config struct {
	// Hub delivers trajectory segments, usage batches, and harvest reports.
	Hub HubClient
	// HubID is the verified Hub identifier for outbox hub_id checks.
	HubID string
	// AttemptTimeout bounds a single Harvest call (defaults to DefaultAttemptTimeout).
	AttemptTimeout time.Duration
	// LockTimeout bounds how long the shipper waits for state.lock (defaults to shipper.DefaultLockTimeout).
	LockTimeout time.Duration
	// Logger receives harvest diagnostics (defaults to slog.Default()).
	Logger *slog.Logger
	// Now overrides time.Now for tests.
	Now func() time.Time
}

// Engine executes bounded, per-agent-serialized, idempotent broker harvests.
type Engine struct {
	hub            HubClient
	hubID          string
	attemptTimeout time.Duration
	lockTimeout    time.Duration
	log            *slog.Logger
	now            func() time.Time

	mu                  sync.Mutex
	agentLocks          map[string]*agentLockEntry
	unavailableReported map[string]struct{}
}

// New constructs a broker harvest Engine.
func New(cfg Config) *Engine {
	timeout := cfg.AttemptTimeout
	if timeout <= 0 {
		timeout = DefaultAttemptTimeout
	}
	lockTimeout := cfg.LockTimeout
	if lockTimeout <= 0 {
		lockTimeout = shipper.DefaultLockTimeout
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &Engine{
		hub:                 cfg.Hub,
		hubID:               cfg.HubID,
		attemptTimeout:      timeout,
		lockTimeout:         lockTimeout,
		log:                 logger,
		now:                 nowFn,
		agentLocks:          make(map[string]*agentLockEntry),
		unavailableReported: make(map[string]struct{}),
	}
}

// acquireAgentLock acquires the per-agent semaphore while respecting ctx
// cancellation/deadlines, and prunes the map entry once no callers hold or
// wait on it.
func (e *Engine) acquireAgentLock(ctx context.Context, key string) (func(), error) {
	e.mu.Lock()
	entry, ok := e.agentLocks[key]
	if !ok {
		entry = &agentLockEntry{ch: make(chan struct{}, 1)}
		e.agentLocks[key] = entry
	}
	entry.refs++
	e.mu.Unlock()

	select {
	case entry.ch <- struct{}{}:
		return func() {
			<-entry.ch
			e.mu.Lock()
			entry.refs--
			if entry.refs == 0 {
				delete(e.agentLocks, key)
			}
			e.mu.Unlock()
		}, nil
	case <-ctx.Done():
		e.mu.Lock()
		entry.refs--
		if entry.refs == 0 {
			delete(e.agentLocks, key)
		}
		e.mu.Unlock()
		return nil, ctx.Err()
	}
}

func (e *Engine) agentKey(t Target) string {
	if t.AgentID != "" {
		return t.AgentID
	}
	return t.ProjectID + "/" + t.Slug
}

func (e *Engine) markUnavailableReported(agentKey, runID string, trigger Trigger) bool {
	k := agentKey + "|" + runID + "|" + string(trigger)
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, exists := e.unavailableReported[k]; exists {
		return false
	}
	if len(e.unavailableReported) >= maxUnavailableTracked {
		clear(e.unavailableReported)
	}
	e.unavailableReported[k] = struct{}{}
	return true
}

func (e *Engine) effectiveHub(target Target) (HubClient, string) {
	hub := target.Hub
	if hub == nil {
		hub = e.hub
	}
	hubID := target.HubID
	if hubID == "" {
		hubID = e.hubID
	}
	return hub, hubID
}

// Harvest runs a single bounded harvest for target and trigger, POSTs the
// resulting Report to the Hub (best effort), and returns the Report.
//
// Harvest never creates files or directories in a home that lacks them, never
// invents a shipper baseline, never steals a lock, and never executes Python.
func (e *Engine) Harvest(ctx context.Context, target Target, trigger Trigger) Report {
	started := e.now().UTC()
	report := Report{
		HarvestID: uuid.NewString(),
		RunID:     target.RunID,
		Trigger:   string(trigger),
		StartedAt: started.Format(time.RFC3339),
	}

	if e == nil {
		report.Outcome = OutcomeUnavailable
		report.Trajectory = TrajectorySkipped
		report.Usage = UsageSkipped
		report.ErrorCode = ErrCodeHomeUnreadable
		report.FinishedAt = time.Now().UTC().Format(time.RFC3339)
		return report
	}

	// Reserve min(defaultAccountingTimeout, rem/2) inside any caller/fence
	// deadline so post-attempt trajectory + usage pending accounting has
	// headroom without ever extending past ctx's deadline, and the attempt
	// budget stays strictly monotonic with remaining fence time.
	parentDL, hasParentDL := ctx.Deadline()
	attemptBudget := computeAttemptBudget(e.attemptTimeout, parentDL, time.Now())
	attemptCtx, cancel := context.WithTimeout(ctx, attemptBudget)
	defer cancel()
	if hasParentDL {
		attemptCtx = telemetry.WithOutboxAccountingDeadline(attemptCtx, parentDL)
	}

	hubClient, hubID := e.effectiveHub(target)
	agentKey := e.agentKey(target)
	releaseLock, lockErr := e.acquireAgentLock(attemptCtx, agentKey)
	if lockErr != nil {
		report.Outcome = OutcomeFailed
		report.Trajectory = TrajectoryError
		report.Usage = UsageError
		report.ErrorCode = ErrCodeDeadline
		report.Error = sanitizeReportError(lockErr.Error(), target.HomeDir)
		report.FinishedAt = e.now().UTC().Format(time.RFC3339)
		e.postReportBestEffort(ctx, hubClient, target.AgentID, report)
		return report
	}
	defer releaseLock()

	// Check runtime readability and home existence/readability.
	if !target.HomeReadable || strings.TrimSpace(target.HomeDir) == "" {
		report.Outcome = OutcomeUnavailable
		report.Trajectory = TrajectorySkipped
		report.Usage = UsageSkipped
		if !target.HomeReadable {
			report.ErrorCode = ErrCodeHomeUnreadable
			report.Error = fmt.Sprintf("runtime %q home is not readable by broker", target.RuntimeName)
		} else {
			report.ErrorCode = ErrCodeHomeUnresolved
			report.Error = "agent home directory could not be resolved"
		}
		report.FinishedAt = e.now().UTC().Format(time.RFC3339)
		if e.markUnavailableReported(agentKey, target.RunID, trigger) {
			e.postReportBestEffort(ctx, hubClient, target.AgentID, report)
		}
		return report
	}

	// Pre-reset harvest requires a confirmed-stopped container so raw-copy
	// snapshot reads never race a live SQLite writer.
	if trigger == TriggerPreReset && target.ContainerRunning {
		report.Outcome = OutcomeUnavailable
		report.Trajectory = TrajectorySkipped
		report.Usage = UsageSkipped
		report.ErrorCode = ErrCodeNotQuiescent
		report.Error = "agent container is running or could not be confirmed stopped"
		report.FinishedAt = e.now().UTC().Format(time.RFC3339)
		e.postReportBestEffort(ctx, hubClient, target.AgentID, report)
		return report
	}

	homeInfo, statErr := os.Stat(target.HomeDir)
	if statErr != nil || !homeInfo.IsDir() {
		report.Outcome = OutcomeUnavailable
		report.Trajectory = TrajectorySkipped
		report.Usage = UsageSkipped
		report.ErrorCode = ErrCodeHomeUnreadable
		if statErr != nil {
			report.Error = sanitizeReportError(statErr.Error(), target.HomeDir)
		} else {
			report.Error = "agent home path is not a directory"
		}
		report.FinishedAt = e.now().UTC().Format(time.RFC3339)
		if e.markUnavailableReported(agentKey, target.RunID, trigger) {
			e.postReportBestEffort(ctx, hubClient, target.AgentID, report)
		}
		return report
	}

	var (
		errCodes []string
		errMsgs  []string
		oldest   time.Time
	)
	recordErr := func(code, msg string) {
		if code != "" {
			errCodes = append(errCodes, code)
		}
		if msg != "" {
			errMsgs = append(errMsgs, sanitizeReportError(msg, target.HomeDir))
		}
	}
	updateOldest := func(t time.Time) {
		if t.IsZero() {
			return
		}
		if oldest.IsZero() || t.Before(oldest) {
			oldest = t
		}
	}

	// 1. Trajectory harvest (raw-only, never invents a baseline).
	// PendingBytes reports trajectory pending bytes only (usage pending count
	// is tracked separately in UsageEventsPending).
	trajPendingBytes, trajOldest, trajTruncated, trajCode, trajErrMsg := e.harvestTrajectory(ctx, attemptCtx, hubClient, hubID, target, trigger, &report)
	report.PendingBytes = trajPendingBytes
	report.TrajectoryErrorCode = trajCode
	updateOldest(trajOldest)
	recordErr(trajCode, trajErrMsg)

	// 2. Usage outbox drain (always runs even when trajectory=no_state/skipped/refused).
	_, usageOldest, usageDropped, usageCode, usageErrMsg := e.harvestUsage(attemptCtx, hubClient, hubID, target, &report)
	report.UsageErrorCode = usageCode
	updateOldest(usageOldest)
	recordErr(usageCode, usageErrMsg)

	if !oldest.IsZero() {
		ts := oldest.UTC().Format(time.RFC3339)
		report.OldestPendingAt = &ts
	}
	if len(errCodes) > 0 {
		report.ErrorCode = errCodes[0]
	}
	if len(errMsgs) > 0 {
		report.Error = sanitizeReportError(strings.Join(errMsgs, "; "), target.HomeDir)
	}

	// 3. Classify overall outcome per contract §3 & §5.
	shippedSomething := report.SegmentsCommitted > 0 || report.UsageEventsDrained > 0
	hasRemaining := report.PendingBytes > 0 || report.UsageEventsPending > 0 || trajTruncated
	hasError := report.Trajectory == TrajectoryError || report.Usage == UsageError || usageDropped

	switch {
	case trajTruncated:
		report.Outcome = OutcomePartial
	case hasError || hasRemaining:
		if shippedSomething {
			report.Outcome = OutcomePartial
		} else {
			report.Outcome = OutcomeFailed
		}
	case shippedSomething:
		report.Outcome = OutcomeComplete
	default:
		report.Outcome = OutcomeNothingPending
	}

	report.FinishedAt = e.now().UTC().Format(time.RFC3339)
	e.postReportBestEffort(ctx, hubClient, target.AgentID, report)
	return report
}

// computeAttemptBudget returns the attempt timeout bounded by configured and
// any non-zero parentDL. When parentDL is set, it reserves
// min(defaultAccountingTimeout, rem/2) for post-attempt accounting so the
// available attempt budget is strictly monotonic with remaining time.
func computeAttemptBudget(configured time.Duration, parentDL, now time.Time) time.Duration {
	budget := configured
	if parentDL.IsZero() {
		return budget
	}
	rem := parentDL.Sub(now)
	if rem <= 0 {
		return 0
	}
	reserve := defaultAccountingTimeout
	if half := rem / 2; half < reserve {
		reserve = half
	}
	if avail := rem - reserve; avail < budget {
		budget = avail
	}
	return budget
}

// accountingContext returns a short bounded context for post-attempt pending
// accounting detached from attempt cancellation, strictly capped at
// min(now + defaultAccountingTimeout, parentDeadline). When parentCtx's
// deadline has already passed, the returned context is immediately expired
// (deadline == parentDeadline) so accounting never extends past a fence.
func accountingContext(parentCtx context.Context) (context.Context, context.CancelFunc) {
	base := context.Background()
	if parentCtx != nil {
		base = context.WithoutCancel(parentCtx)
	}
	dl := time.Now().Add(defaultAccountingTimeout)
	if parentCtx != nil {
		if parentDL, ok := parentCtx.Deadline(); ok && parentDL.Before(dl) {
			dl = parentDL
		}
	}
	return context.WithDeadline(base, dl)
}

func (e *Engine) harvestTrajectory(
	parentCtx context.Context,
	ctx context.Context,
	hubClient HubClient,
	hubID string,
	target Target,
	trigger Trigger,
	report *Report,
) (pendingBytes int64, oldest time.Time, truncated bool, errCode string, errMsg string) {
	// Never invent a baseline or create .scion/trajectory-shipper/ if absent.
	// Load state before evaluating target.Harness so st.Harness takes
	// precedence over a harness_config name hint (e.g. "claude-vertex").
	st, exists, err := shipper.LoadState(target.HomeDir)
	if err != nil {
		report.Trajectory = TrajectoryError
		report.PendingUnknown = true
		return 0, time.Time{}, false, classifyShipperError(err), err.Error()
	}
	if !exists || st == nil || !st.Baselined {
		if hint := strings.TrimSpace(target.Harness); hint != "" {
			if _, ok := shipper.HarnessSpecFor(hint); !ok {
				report.Trajectory = TrajectorySkipped
				return 0, time.Time{}, false, "", ""
			}
		}
		report.Trajectory = TrajectoryNoState
		return 0, time.Time{}, false, "", ""
	}

	harness := strings.TrimSpace(st.Harness)
	if harness == "" {
		harness = strings.TrimSpace(target.Harness)
	}
	if harness == "" {
		report.Trajectory = TrajectorySkipped
		return 0, time.Time{}, false, "", ""
	}
	spec, ok := shipper.HarnessSpecFor(harness)
	if !ok {
		report.Trajectory = TrajectorySkipped
		return 0, time.Time{}, false, "", ""
	}

	if target.RunID == "" {
		acctCtx, cancel := accountingContext(parentCtx)
		pb, ot, incomplete := shipper.PendingBytesForTrackedChecked(acctCtx, target.HomeDir, spec, st)
		cancel()
		if incomplete {
			report.PendingUnknown = true
		}
		report.Trajectory = TrajectoryError
		return pb, ot, false, ErrCodeMissingRunID, "run_id is required for broker trajectory harvest"
	}

	if hubClient == nil {
		acctCtx, cancel := accountingContext(parentCtx)
		pb, ot, incomplete := shipper.PendingBytesForTrackedChecked(acctCtx, target.HomeDir, spec, st)
		cancel()
		if incomplete {
			report.PendingUnknown = true
		}
		report.Trajectory = TrajectoryError
		return pb, ot, false, ErrCodeHubUnavailable, "hub client not configured"
	}

	lockTimeout := e.lockTimeout
	if deadline, ok := ctx.Deadline(); ok {
		if rem := time.Until(deadline); rem > 0 && rem < lockTimeout {
			lockTimeout = rem
		}
	}

	sh, err := shipper.New(shipper.Config{
		HomeDir:     target.HomeDir,
		RunID:       target.RunID,
		Harness:     harness,
		OriginHubID: hubID,
		// Cap every broker-harvested segment at BrokerProxiedUploadMaxRawBytes
		// so even incompressible gzipped payloads stay within the Hub's 2 MiB
		// HMAC signed-request body limit on Hub-proxied broker PUTs.
		MaxSegmentBytes: telemetrycontract.BrokerProxiedUploadMaxRawBytes,
		LockTimeout:     lockTimeout,
		// Broker harvest mode: never walk the home directory (ships only
		// state.json-tracked artifacts via pinned openArtifactNoFollow) and
		// never create .scion / trajectory-shipper / state.lock.
		HarvestMode:          true,
		SkipHarvestSnapshots: target.ContainerRunning,
		NoCreateStateDir:     true,
		Uploader: &brokerUploader{
			hub:     hubClient,
			agentID: target.AgentID,
			runID:   target.RunID,
		},
		Now: e.now,
	})
	if err != nil {
		report.Trajectory = TrajectoryError
		report.PendingUnknown = true
		return 0, time.Time{}, false, ErrCodeHomeUnreadable, err.Error()
	}

	var (
		totalSegments  int
		totalBytes     int64
		policyRefused  bool
		captureUnavail bool
		noState        bool
		hadError       bool
		firstErr       error
	)

	reason := "broker_harvest_" + string(trigger)
	for {
		if err := ctx.Err(); err != nil {
			hadError = true
			if firstErr == nil {
				firstErr = err
			}
			break
		}
		res, rerr := sh.RunRound(ctx, shipper.RoundOptions{
			Final:  true,
			Reason: reason,
		})
		if rerr != nil {
			if errors.Is(rerr, shipper.ErrNoState) && totalSegments == 0 {
				noState = true
				break
			}
			hadError = true
			if firstErr == nil {
				firstErr = rerr
			}
			break
		}
		totalSegments += res.SegmentsShipped
		totalBytes += res.BytesShipped
		if res.PolicyRefused {
			policyRefused = true
			break
		}
		if res.CaptureUnavailable {
			captureUnavail = true
			break
		}
		if res.Truncated {
			truncated = true
			break
		}
		if len(res.ArtifactErrors) > 0 {
			hadError = true
			for _, aerr := range res.ArtifactErrors {
				if firstErr == nil && aerr != nil {
					firstErr = aerr
				}
			}
		}
		if !res.BudgetExhausted || res.SegmentsShipped == 0 {
			break
		}
	}

	report.SegmentsCommitted = totalSegments
	report.BytesCommitted = totalBytes

	computePostPending := func() (int64, time.Time, bool) {
		stAfter, okAfter, loadErr := shipper.LoadState(target.HomeDir)
		if loadErr != nil || !okAfter || stAfter == nil {
			return 0, time.Time{}, true
		}
		acctCtx, cancel := accountingContext(parentCtx)
		defer cancel()
		return shipper.PendingBytesForTrackedChecked(acctCtx, target.HomeDir, spec, stAfter)
	}

	switch {
	case noState:
		report.Trajectory = TrajectoryNoState
		return 0, time.Time{}, false, "", ""
	case policyRefused || captureUnavail:
		report.Trajectory = TrajectoryCaptureRefused
		return 0, time.Time{}, false, "", ""
	case truncated:
		if totalSegments > 0 {
			report.Trajectory = TrajectoryShipped
		} else {
			report.Trajectory = TrajectoryNothingPending
		}
		pb, ot, incomplete := computePostPending()
		if incomplete {
			report.PendingUnknown = true
		}
		return pb, ot, true, "", ""
	case hadError:
		report.Trajectory = TrajectoryError
		var incomplete bool
		pendingBytes, oldest, incomplete = computePostPending()
		if incomplete {
			report.PendingUnknown = true
		}
		code := classifyShipperError(firstErr)
		msg := ""
		if firstErr != nil {
			msg = firstErr.Error()
		}
		return pendingBytes, oldest, false, code, msg
	default:
		// Defence in depth (Pass 5 R1, P6.2 O4): compute post-round tracked
		// pending bytes even on a nominally clean path so unshipped or
		// unaccountable tracked bytes are never masked as nothing_pending/complete.
		var incomplete bool
		pendingBytes, oldest, incomplete = computePostPending()
		if incomplete {
			report.Trajectory = TrajectoryError
			report.PendingUnknown = true
			code := ErrCodeHomeUnreadable
			if ctx.Err() != nil {
				code = ErrCodeDeadline
			}
			return pendingBytes, oldest, false, code, "post-round tracked trajectory pending accounting was incomplete"
		}
		if pendingBytes > 0 {
			report.Trajectory = TrajectoryError
			code := ErrCodeHubUnavailable
			if ctx.Err() != nil {
				code = ErrCodeDeadline
			}
			return pendingBytes, oldest, false, code, "tracked trajectory bytes remain unshipped after harvest round"
		}
		if totalSegments > 0 {
			report.Trajectory = TrajectoryShipped
			return 0, time.Time{}, false, "", ""
		}
		report.Trajectory = TrajectoryNothingPending
		return 0, time.Time{}, false, "", ""
	}
}

func (e *Engine) harvestUsage(
	ctx context.Context,
	hubClient HubClient,
	hubID string,
	target Target,
	report *Report,
) (pendingBytes int64, oldest time.Time, dropped bool, errCode string, errMsg string) {
	var post telemetry.UsageIngestPostFunc
	if hubClient != nil {
		post = func(pctx context.Context, req telemetrycontract.UsageIngestRequest) (*telemetrycontract.UsageIngestResponse, error) {
			resp, perr := hubClient.IngestUsageEvents(pctx, target.AgentID, req)
			if perr != nil {
				if status, _, _, ok := extractHTTPStatusAndCode(perr); ok && status == http.StatusRequestEntityTooLarge {
					return nil, fmt.Errorf("%w: %w", telemetry.ErrPayloadTooLarge, perr)
				}
			}
			return resp, perr
		}
	}

	stats, err := telemetry.DrainOutboxOnce(ctx, target.HomeDir, nil, post, hubID)
	report.UsageEventsDrained = stats.EventsDrained
	report.UsageEventsPending = stats.EventsPending

	if stats.NoOutbox {
		report.Usage = UsageNoOutbox
		return 0, time.Time{}, false, "", ""
	}
	if stats.HubMismatch {
		report.Usage = UsageSkipped
		return 0, time.Time{}, false, ErrCodeHubMismatch, "usage outbox pinned to a different hub"
	}
	if err != nil {
		report.Usage = UsageError
		return stats.PendingBytes, stats.OldestPending, stats.EventsDropped > 0, classifyOutboxError(err), err.Error()
	}
	if stats.EventsPending > 0 {
		report.Usage = UsageError
		return stats.PendingBytes, stats.OldestPending, stats.EventsDropped > 0, ErrCodeDeadline, "usage outbox events remain pending"
	}
	if stats.EventsDropped > 0 {
		msg := fmt.Sprintf("usage outbox dropped %d invalid or rejected event(s)", stats.EventsDropped)
		if stats.EventsDrained > 0 {
			report.Usage = UsageDrained
		} else {
			report.Usage = UsageError
		}
		return 0, time.Time{}, true, ErrCodeUsageRejected, msg
	}
	if stats.EventsDrained > 0 {
		report.Usage = UsageDrained
		return 0, time.Time{}, false, "", ""
	}
	report.Usage = UsageNothingPending
	return 0, time.Time{}, false, "", ""
}

func (e *Engine) postReportBestEffort(parentCtx context.Context, hubClient HubClient, agentID string, report Report) {
	if hubClient == nil || agentID == "" {
		return
	}
	var postCtx context.Context
	var cancel context.CancelFunc
	if parentCtx != nil {
		if _, hasDeadline := parentCtx.Deadline(); hasDeadline {
			// Respect caller deadlines (such as the pre_delete notAfter fence):
			// if already expired, do not block past the deadline.
			if parentCtx.Err() != nil {
				return
			}
			postCtx, cancel = context.WithTimeout(parentCtx, defaultReportPostTimeout)
		} else {
			postCtx, cancel = context.WithTimeout(context.Background(), defaultReportPostTimeout)
		}
	} else {
		postCtx, cancel = context.WithTimeout(context.Background(), defaultReportPostTimeout)
	}
	defer cancel()
	if err := hubClient.ReportTrajectoryHarvest(postCtx, agentID, report); err != nil {
		e.log.Warn("Broker harvest: failed to post harvest report to Hub",
			"agent_id", agentID,
			"harvest_id", report.HarvestID,
			"trigger", report.Trigger,
			"outcome", report.Outcome,
			"error", err)
	}
}

func classifyShipperError(err error) string {
	if err == nil {
		return ""
	}
	switch {
	case errors.Is(err, filelock.ErrTimeout):
		return ErrCodeLockTimeout
	case errors.Is(err, shipper.ErrRootSquashChownRefused), errors.Is(err, privatefs.ErrNotPrivate):
		return ErrCodeUIDMismatch
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return ErrCodeDeadline
	case errors.Is(err, shipper.ErrSegmentConflict):
		return ErrCodeSegmentConflict
	default:
		if status, code, _, ok := extractHTTPStatusAndCode(err); ok {
			if status == http.StatusRequestEntityTooLarge ||
				code == telemetrycontract.TrajectoryErrSegmentTooLarge ||
				code == "payload_too_large" {
				return ErrCodeSegmentTooLarge
			}
			if status == http.StatusConflict {
				return ErrCodeSegmentConflict
			}
			return ErrCodeHubUnavailable
		}
		if errors.Is(err, shipper.ErrUploader) {
			return ErrCodeHubUnavailable
		}
		return ErrCodeHomeUnreadable
	}
}

func classifyOutboxError(err error) string {
	if err == nil {
		return ""
	}
	switch {
	case errors.Is(err, telemetry.ErrAnalyticsHubNotVerified):
		return ErrCodeHubNotVerified
	case errors.Is(err, telemetry.ErrAnalyticsOutboxLocked):
		return ErrCodeLockTimeout
	case errors.Is(err, privatefs.ErrNotPrivate):
		return ErrCodeUIDMismatch
	case errors.Is(err, privatefs.ErrReparsePoint),
		errors.Is(err, telemetry.ErrOutboxHardLinkRefused),
		errors.Is(err, telemetry.ErrOutboxTooLarge):
		return ErrCodeHomeUnreadable
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return ErrCodeDeadline
	default:
		return ErrCodeHubUnavailable
	}
}

// sanitizeReportError removes absolute host paths (especially homeDir),
// strips invalid UTF-8 sequences, and truncates to maxReportErrorBytes (1024
// bytes) per contract §3.
func sanitizeReportError(msg, homeDir string) string {
	msg = strings.ToValidUTF8(strings.TrimSpace(msg), "")
	if msg == "" {
		return ""
	}
	if homeDir != "" {
		msg = strings.ReplaceAll(msg, homeDir, "<home>")
		if resolved, err := pathcanon.Resolve(homeDir); err == nil && resolved != "" && resolved != homeDir {
			msg = strings.ReplaceAll(msg, resolved, "<home>")
		}
	}
	// Redact any remaining absolute Unix path tokens so host paths never leak.
	fields := strings.Fields(msg)
	for i, f := range fields {
		trimmed := strings.Trim(f, `"'(),:;`)
		if strings.HasPrefix(trimmed, "/") && len(trimmed) > 1 && strings.Count(trimmed, "/") >= 2 {
			fields[i] = strings.Replace(f, trimmed, "<path>", 1)
		}
	}
	msg = strings.Join(fields, " ")
	if len(msg) > maxReportErrorBytes {
		msg = truncateUTF8Bytes(msg, maxReportErrorBytes)
	}
	return msg
}

// truncateUTF8Bytes trims s to at most maxBytes bytes without splitting a
// multi-byte UTF-8 rune.
func truncateUTF8Bytes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}
