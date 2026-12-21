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
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// Backfill retry backoff bounds and bounded live-conversion worker queue settings.
const (
	defaultUsageLedgerBackfillRetryInterval = 2 * time.Minute
	defaultUsageLedgerBackfillRetryMax      = 30 * time.Minute
	defaultLiveLegacyQueueSize              = 64
	defaultLiveLegacyConvertTimeout         = 10 * time.Second
)

// usageLedgerHookStore is the optional Ent-backed store capability used by the
// Hub to enable/disable atomic run_attribution writes on run-ID minting and
// swaps, and to run the idempotent active-run backfill. Store fakes that do not
// implement it leave the hook inactive.
type usageLedgerHookStore interface {
	SetRunAttributionConfig(cfg *store.RunAttributionConfig)
	RunAttributionConfigInstalled() bool
	BackfillActiveRunAttributions(ctx context.Context, hubID string) (int, error)
}

type liveLegacyConvertJob struct {
	hubID          string
	metrics        *store.AgentSessionMetrics
	tokens         store.LegacySessionMetricsTokens
	preferredRunID string
}

// usageLedgerRuntime manages the Hub's tokenomics.usage_ledger background
// lifecycles with a monotonic generation counter bumped on every OFF/ON
// transition:
//   - Active-run attribution backfill (synchronous on startup, async on toggle).
//   - Bounded live-conversion worker queue: decouples live POST /metrics from
//     ledger write latency and request-context cancellation (R3).
//   - Disabling the experiment or stopping the Hub cancels in-flight work and
//     stops timers cleanly.
type usageLedgerRuntime struct {
	mu                sync.Mutex
	gen               uint64
	enabled           bool
	hubID             string
	stopped           bool
	backfillSucceeded bool
	backfillRunning   bool
	backfillCancel    context.CancelFunc
	backfillDone      chan struct{}
	retryTimer        *time.Timer
	retryAttempts     int

	// Bounded per-server worker queue for async live session_metrics conversion (R3).
	liveQueue     chan liveLegacyConvertJob
	liveCancel    context.CancelFunc
	liveDone      chan struct{}
	liveInFlight  sync.WaitGroup
	liveQueueCap  int
	liveTimeout   time.Duration
	liveConvertFn func(ctx context.Context, hubID string, row *store.AgentSessionMetrics, tokens store.LegacySessionMetricsTokens, preferredRunID string) (bool, error)

	// Test overrides for intervals/functions.
	retryInterval time.Duration
	retryMax      time.Duration
	backfillFn    func(ctx context.Context, hubID string) (int, error)
}

func (rt *usageLedgerRuntime) computeBackoffDelay(attempts int) time.Duration {
	base := rt.retryInterval
	if base <= 0 {
		base = defaultUsageLedgerBackfillRetryInterval
	}
	maxDelay := rt.retryMax
	if maxDelay <= 0 {
		maxDelay = defaultUsageLedgerBackfillRetryMax
	}
	if maxDelay < base {
		maxDelay = base
	}
	delay := base
	for i := 0; i < attempts; i++ {
		if delay >= maxDelay/2 {
			return maxDelay
		}
		delay *= 2
	}
	if delay > maxDelay {
		return maxDelay
	}
	return delay
}

func (rt *usageLedgerRuntime) nextRetryDelay() time.Duration {
	return rt.computeBackoffDelay(rt.retryAttempts)
}

// usageLedgerHubID returns the canonical hub_id stamped on usage ledger rows
// (run_attribution, usage_events) and advertised by usage capabilities.
// Falls back to "hub-local" when the server has no configured HubID.
func (s *Server) usageLedgerHubID() string {
	if id := s.HubID(); id != "" {
		return id
	}
	return "hub-local"
}

// reconcileUsageLedger synchronizes the store's atomic run_attribution writer
// with the tokenomics.usage_ledger experiment and, when enabled and not yet
// succeeded for the current generation, runs the idempotent active-run
// backfill synchronously while launching the legacy session_metrics catch-up
// asynchronously in its own goroutine (R2). Used at Hub startup.
func (s *Server) reconcileUsageLedger(ctx context.Context) {
	s.reconcileUsageLedgerMode(ctx, false)
}

// reconcileUsageLedgerAsync synchronizes the store's atomic run_attribution
// writer synchronously and runs any needed backfills in background goroutines
// off the caller's path. Used from ApplySnapshot so toggling
// tokenomics.usage_ledger never blocks admin settings HTTP requests.
func (s *Server) reconcileUsageLedgerAsync(ctx context.Context) {
	s.reconcileUsageLedgerMode(ctx, true)
}

func (s *Server) reconcileUsageLedgerMode(ctx context.Context, async bool) {
	if s == nil || s.store == nil {
		return
	}
	uls, ok := s.store.(usageLedgerHookStore)
	if !ok {
		return
	}

	rt := &s.usageLedger
	rt.mu.Lock()
	if rt.stopped {
		rt.mu.Unlock()
		return
	}
	if !s.experimentEnabled(experiments.TokenomicsUsageLedger) {
		if rt.enabled {
			rt.gen++
		}
		rt.enabled = false
		rt.backfillSucceeded = false
		rt.retryAttempts = 0
		if rt.retryTimer != nil {
			rt.retryTimer.Stop()
			rt.retryTimer = nil
		}
		cancel := rt.backfillCancel
		rt.backfillCancel = nil
		if uls.RunAttributionConfigInstalled() {
			slog.Info("tokenomics.usage_ledger disabled; clearing run_attribution writer")
		}
		uls.SetRunAttributionConfig(nil)
		rt.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		return
	}

	hubID := s.usageLedgerHubID()
	if !rt.enabled {
		// OFF -> ON transition: bump generation and clear backfillSucceeded so
		// any runs minted while off are caught up.
		rt.gen++
		rt.enabled = true
		rt.backfillSucceeded = false
		rt.retryAttempts = 0
	}
	rt.hubID = hubID
	wasInstalled := uls.RunAttributionConfigInstalled()
	uls.SetRunAttributionConfig(&store.RunAttributionConfig{HubID: hubID})
	if !wasInstalled {
		slog.Info("tokenomics.usage_ledger enabled; atomic run_attribution writer active", "hub_id", hubID)
	}

	var runBackfill func()
	if !rt.backfillSucceeded && !rt.backfillRunning {
		runBackfill = s.prepareBackfillLocked(ctx, uls)
	}
	rt.mu.Unlock()

	if runBackfill != nil {
		if async {
			go runBackfill()
			return
		}
		runBackfill()
	}
}

// prepareBackfillLocked initializes state for a single active-run attribution
// backfill execution of the current generation. Caller must hold s.usageLedger.mu.
func (s *Server) prepareBackfillLocked(ctx context.Context, uls usageLedgerHookStore) func() {
	rt := &s.usageLedger
	if rt.retryTimer != nil {
		rt.retryTimer.Stop()
		rt.retryTimer = nil
	}
	myGen := rt.gen
	myHubID := rt.hubID
	backfillCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	rt.backfillRunning = true
	rt.backfillCancel = cancel
	rt.backfillDone = done
	backfillFn := rt.backfillFn
	if backfillFn == nil {
		backfillFn = uls.BackfillActiveRunAttributions
	}

	return func() {
		inserted, err := backfillFn(backfillCtx, myHubID)
		if err == nil && backfillCtx.Err() == nil {
			if preUp, ok := uls.(usageRetentionPreUpgradeBackfillStore); ok {
				if legUpdated, bErr := preUp.BackfillRunAttributionLegacyUsage(backfillCtx); bErr != nil {
					err = fmt.Errorf("backfill run_attribution.has_legacy_usage: %w", bErr)
				} else if legUpdated > 0 {
					slog.Info("tokenomics.usage_ledger: backfilled run_attribution.has_legacy_usage", "updated", legUpdated)
				}
				if err == nil {
					if memberRows, bErr := preUp.BackfillUsageGroupMemberRollupsDaily(backfillCtx); bErr != nil {
						err = fmt.Errorf("backfill usage_group_member_rollups_daily: %w", bErr)
					} else if memberRows > 0 {
						slog.Info("tokenomics.usage_ledger: backfilled usage_group_member_rollups_daily", "rows", memberRows)
					}
				}
			}
		}
		ctxErr := backfillCtx.Err()
		cancel()

		var nextRun func()
		rt.mu.Lock()
		rt.backfillRunning = false
		if rt.backfillDone == done {
			rt.backfillCancel = nil
			rt.backfillDone = nil
		}

		switch {
		case rt.stopped || !rt.enabled:
			// Experiment was disabled or Hub is shutting down; stop cleanly.
		case rt.gen != myGen:
			// An OFF -> ON transition happened while this run was unwinding.
			nextRun = s.prepareBackfillLocked(context.Background(), uls)
		case err == nil && ctxErr == nil:
			rt.backfillSucceeded = true
			rt.retryAttempts = 0
			if inserted > 0 {
				slog.Info("tokenomics.usage_ledger: backfilled run_attribution rows for active runs", "inserted", inserted)
			}
		default:
			delay := rt.nextRetryDelay()
			rt.retryAttempts++
			slog.Warn("tokenomics.usage_ledger: active-run attribution backfill failed; scheduling retry",
				"inserted", inserted, "attempt", rt.retryAttempts, "retry_in", delay, "error", err)
			retryGen := rt.gen
			rt.retryTimer = time.AfterFunc(delay, func() {
				rt.mu.Lock()
				stillRelevant := !rt.stopped && rt.enabled && rt.gen == retryGen && !rt.backfillSucceeded
				rt.mu.Unlock()
				if stillRelevant {
					s.reconcileUsageLedgerAsync(context.Background())
				}
			})
		}
		rt.mu.Unlock()
		close(done)

		if nextRun != nil {
			go nextRun()
		}
	}
}

// enqueueLiveLegacySessionMetrics schedules asynchronous live conversion of an
// unmarked agent_session_metrics row onto a bounded per-server worker queue
// running on the server's worker context with a bounded timeout (R3). Never
// blocks the caller.
func (s *Server) enqueueLiveLegacySessionMetrics(metrics *store.AgentSessionMetrics, tokens store.LegacySessionMetricsTokens, preferredRunID string) {
	if s == nil || s.store == nil || metrics == nil {
		return
	}
	rt := &s.usageLedger
	rt.mu.Lock()
	if rt.stopped {
		rt.mu.Unlock()
		return
	}
	if rt.liveQueue == nil {
		capSize := rt.liveQueueCap
		if capSize <= 0 {
			capSize = defaultLiveLegacyQueueSize
		}
		rt.liveQueue = make(chan liveLegacyConvertJob, capSize)
		workerCtx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		rt.liveCancel = cancel
		rt.liveDone = done
		queue := rt.liveQueue
		go s.runLiveLegacyConvertWorker(workerCtx, queue, done)
	}
	queue := rt.liveQueue
	hubID := s.usageLedgerHubID()
	job := liveLegacyConvertJob{
		hubID:          hubID,
		metrics:        metrics,
		tokens:         tokens,
		preferredRunID: preferredRunID,
	}
	// Hold rt.mu across the non-blocking send so stopUsageLedger cannot race
	// with enqueueing. Increment liveInFlight before sending so the worker
	// cannot finish (e.g. early return when the experiment flips OFF) and call
	// Done() before Add(1) executes.
	rt.liveInFlight.Add(1)
	select {
	case queue <- job:
	default:
		rt.liveInFlight.Done()
		s.agentMetricsLog.Warn("Live legacy session_metrics conversion queue full; dropping legacy token conversion",
			"agent_id", metrics.AgentID, "session_id", metrics.SessionID, "metrics_id", metrics.ID)
	}
	rt.mu.Unlock()
}

func (s *Server) runLiveLegacyConvertWorker(workerCtx context.Context, queue <-chan liveLegacyConvertJob, done chan struct{}) {
	defer close(done)
	for {
		select {
		case <-workerCtx.Done():
			// Drain any queued jobs so liveInFlight does not leak on shutdown.
			for {
				select {
				case <-queue:
					s.usageLedger.liveInFlight.Done()
				default:
					return
				}
			}
		case job := <-queue:
			s.processLiveLegacyConvertJob(workerCtx, job)
			s.usageLedger.liveInFlight.Done()
		}
	}
}

func (s *Server) processLiveLegacyConvertJob(workerCtx context.Context, job liveLegacyConvertJob) {
	// Re-check the experiment before running a queued job (O-c).
	if !s.experimentEnabled(experiments.TokenomicsUsageLedger) {
		return
	}

	rt := &s.usageLedger
	rt.mu.Lock()
	timeout := rt.liveTimeout
	if timeout <= 0 {
		timeout = defaultLiveLegacyConvertTimeout
	}
	convertFn := rt.liveConvertFn
	rt.mu.Unlock()

	if convertFn == nil {
		convertFn = s.store.ConvertLegacySessionMetricsRow
	}

	// Derive from workerCtx so Hub shutdown cancels in-flight conversions,
	// while remaining completely decoupled from the HTTP request context (R3).
	convCtx, cancel := context.WithTimeout(workerCtx, timeout)
	defer cancel()

	if _, err := convertFn(convCtx, job.hubID, job.metrics, job.tokens, job.preferredRunID); err != nil {
		s.agentMetricsLog.Warn("Failed to convert legacy session metrics to usage ledger",
			"agent_id", job.metrics.AgentID, "session_id", job.metrics.SessionID, "metrics_id", job.metrics.ID, "error", err)
	}
}

// stopUsageLedger cancels any in-flight background backfills and live
// conversion worker, stops all armed timers, and waits for all goroutines to
// exit during Hub shutdown.
func (s *Server) stopUsageLedger() {
	if s == nil {
		return
	}
	rt := &s.usageLedger
	for {
		rt.mu.Lock()
		rt.stopped = true
		if rt.enabled {
			rt.gen++
			rt.enabled = false
		}
		if rt.retryTimer != nil {
			rt.retryTimer.Stop()
			rt.retryTimer = nil
		}
		cancel := rt.backfillCancel
		done := rt.backfillDone
		rt.backfillCancel = nil

		liveCancel := rt.liveCancel
		liveDone := rt.liveDone
		rt.liveCancel = nil
		rt.mu.Unlock()

		if cancel != nil {
			cancel()
		}
		if liveCancel != nil {
			liveCancel()
		}
		if done == nil && liveDone == nil {
			return
		}
		if done != nil {
			<-done
		}
		if liveDone != nil {
			<-liveDone
			rt.mu.Lock()
			if rt.liveDone == liveDone {
				rt.liveDone = nil
				rt.liveQueue = nil
			}
			rt.mu.Unlock()
		}
	}
}
