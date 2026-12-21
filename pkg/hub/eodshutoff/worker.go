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

package eodshutoff

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/util/logging"
)

var errWorkerHalted = errors.New("eod shut-off worker halted for shutdown")

const (
	// DefaultAgentStopTimeout bounds a single agent's stop operation inside
	// the EOD shut-off worker pool. Each agent receives its own independent
	// timeout so a large fleet or a handful of slow brokers never starves
	// remaining targets.
	DefaultAgentStopTimeout = 60 * time.Second

	// DefaultPostSweepTimeout bounds the fresh persistence context used after
	// all per-agent stops finish to record final sweep counts and emit the
	// sweep audit entry.
	DefaultPostSweepTimeout = 10 * time.Second

	// DefaultStopGrace bounds how long Hub shutdown waits for an in-flight EOD
	// shut-off batch to unwind before proceeding to control-channel teardown.
	DefaultStopGrace = 10 * time.Second
)

// SweepRequest carries the targets and metadata handed off by a scheduler tick
// to the asynchronous EOD shut-off worker.
type SweepRequest struct {
	State      State
	PriorState *State
	Summary    SweepSummary
	Targets    []store.Agent
}

// Worker owns the asynchronous background execution of EOD shut-off sweeps so
// the recurring scheduler tick never blocks scheduler semaphore slots, holds
// cluster advisory locks across broker RPCs, or stalls graceful shutdown.
//
// Invariants (mirroring Hub's autoSuspendWorker):
//   - At most one coordinator goroutine runs at a time, started on demand by
//     Enqueue and exiting once no sweeps remain pending.
//   - Queued agent IDs are deduplicated across pending and active sweeps.
//   - Sweeps run on the server-lifetime context; Halt drops future hand-offs
//     and Stop waits bounded by ctx and StopGrace before broker tunnels close.
type Worker struct {
	deps             Deps
	LifetimeCtx      func() context.Context
	MaxConcurrency   int
	AgentStopTimeout time.Duration
	PostSweepTimeout time.Duration
	StopGrace        time.Duration

	mu      sync.Mutex
	pending []SweepRequest
	queued  map[string]bool
	running bool
	stopped bool
	haltCh  chan struct{}
	wg      sync.WaitGroup

	// Unexported deterministic synchronization hooks used by package tests to
	// exercise post-Enqueue/pre-pop and pre-dispatch shutdown races.
	beforePopHook       func()
	beforeBatchLoopHook func()
}

// NewWorker returns an idle Worker ready to accept EOD shut-off sweeps. No
// goroutine is started until Enqueue receives at least one target.
func NewWorker(deps Deps, lifetimeCtx func() context.Context) *Worker {
	return &Worker{
		deps:             deps,
		LifetimeCtx:      lifetimeCtx,
		MaxConcurrency:   DefaultMaxConcurrency,
		AgentStopTimeout: DefaultAgentStopTimeout,
		PostSweepTimeout: DefaultPostSweepTimeout,
		StopGrace:        DefaultStopGrace,
		haltCh:           make(chan struct{}),
	}
}

// IsStopped reports whether Halt (or Stop) has been called on the worker.
func (w *Worker) IsStopped() bool {
	if w == nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.stopped
}

func (w *Worker) haltedChannel() <-chan struct{} {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.haltCh
}

func (w *Worker) lifetimeCtx() context.Context {
	if w.LifetimeCtx != nil {
		if ctx := w.LifetimeCtx(); ctx != nil {
			return ctx
		}
	}
	return context.Background()
}

func (w *Worker) isLifetimeCancelled() bool {
	if w == nil {
		return false
	}
	return w.lifetimeCtx().Err() != nil
}

func (w *Worker) maxConcurrency() int {
	if w.MaxConcurrency > 0 {
		return w.MaxConcurrency
	}
	return DefaultMaxConcurrency
}

func (w *Worker) agentStopTimeout() time.Duration {
	if w.AgentStopTimeout > 0 {
		return w.AgentStopTimeout
	}
	return DefaultAgentStopTimeout
}

func (w *Worker) postSweepTimeout() time.Duration {
	if w.PostSweepTimeout > 0 {
		return w.PostSweepTimeout
	}
	return DefaultPostSweepTimeout
}

func (w *Worker) stopGrace() time.Duration {
	if w.StopGrace > 0 {
		return w.StopGrace
	}
	return DefaultStopGrace
}

// Enqueue hands off a sweep request to the worker without blocking on broker
// I/O. Target agents already queued or in flight are skipped so overlapping
// sweeps never stop the same agent twice. Returns true if the sweep was queued.
func (w *Worker) Enqueue(req SweepRequest) bool {
	if w == nil || w.deps == nil {
		return false
	}
	log := logging.Subsystem("hub.lifecycle.eod-shutoff")

	w.mu.Lock()
	defer w.mu.Unlock()

	if w.stopped {
		log.Info("EOD auto-shutoff: worker stopped; sweep not handed off",
			"local_day", req.Summary.LocalDay, "target_count", len(req.Targets))
		return false
	}
	if w.queued == nil {
		w.queued = make(map[string]bool, len(req.Targets))
	}

	dedup := make([]store.Agent, 0, len(req.Targets))
	duplicates := 0
	for i := range req.Targets {
		id := req.Targets[i].ID
		if w.queued[id] {
			duplicates++
			continue
		}
		w.queued[id] = true
		dedup = append(dedup, req.Targets[i])
	}
	if duplicates > 0 {
		log.Debug("EOD auto-shutoff: skipping agents already queued for shut-off",
			"local_day", req.Summary.LocalDay, "duplicates", duplicates)
	}
	if len(dedup) == 0 {
		return false
	}

	queuedReq := req
	queuedReq.Targets = dedup
	w.pending = append(w.pending, queuedReq)
	if !w.running {
		w.running = true
		w.wg.Add(1)
		go w.run()
	}
	return true
}

// Halt prevents future hand-offs and pending batches from starting without
// waiting for an in-flight batch. Safe to call multiple times.
func (w *Worker) Halt() {
	if w == nil {
		return
	}
	w.mu.Lock()
	if !w.stopped {
		w.stopped = true
		if w.haltCh != nil {
			close(w.haltCh)
		}
	}
	w.mu.Unlock()
}

// Stop halts the worker and waits for any in-flight sweep to unwind, bounded
// by ctx and StopGrace.
func (w *Worker) Stop(ctx context.Context) {
	if w == nil {
		return
	}
	log := logging.Subsystem("hub.lifecycle.eod-shutoff")
	w.Halt()

	done := make(chan struct{})
	go func() {
		w.wg.Wait()
		close(done)
	}()

	grace := w.stopGrace()
	timer := time.NewTimer(grace)
	defer timer.Stop()

	select {
	case <-done:
	case <-ctx.Done():
		log.Warn("EOD auto-shutoff: shutdown deadline reached while sweep was in flight")
	case <-timer.C:
		log.Warn("EOD auto-shutoff: sweep still in flight after shutdown grace", "grace", grace)
	}
}

// Wait blocks until the worker has drained all queued sweeps and exited, or
// until ctx is cancelled. Primarily intended for deterministic tests.
func (w *Worker) Wait(ctx context.Context) error {
	if w == nil {
		return nil
	}
	done := make(chan struct{})
	go func() {
		w.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (w *Worker) run() {
	defer w.wg.Done()
	baseCtx := w.lifetimeCtx()

	for {
		if w.beforePopHook != nil {
			w.beforePopHook()
		}
		w.mu.Lock()
		if len(w.pending) == 0 || w.stopped || baseCtx.Err() != nil {
			dropped := w.pending
			for i := range dropped {
				for j := range dropped[i].Targets {
					delete(w.queued, dropped[i].Targets[j].ID)
				}
			}
			w.pending = nil
			w.running = false
			w.mu.Unlock()
			w.revertDroppedOnShutdown(baseCtx, dropped)
			return
		}
		req := w.pending[0]
		w.pending = w.pending[1:]
		w.mu.Unlock()

		w.runBatch(baseCtx, req)
	}
}

// revertWatermarkIfUnchanged restores prior only if the persisted state still
// equals expected (this sweep's initial watermark). Any newer sweep from
// another HA replica or a later day is left untouched.
func (w *Worker) revertWatermarkIfUnchanged(ctx context.Context, expected, prior State) (bool, error) {
	if w == nil || w.deps == nil {
		return false, nil
	}
	var reverted bool
	err := w.deps.UpdateState(ctx, func(cur State) (State, bool) {
		if cur != expected {
			reverted = false
			return cur, false
		}
		reverted = true
		return prior, true
	})
	return reverted, err
}

func (w *Worker) revertDroppedOnShutdown(baseCtx context.Context, dropped []SweepRequest) {
	if len(dropped) == 0 || w.deps == nil {
		return
	}
	var (
		prior    *State
		expected State
		localDay string
	)
	for i := range dropped {
		if dropped[i].PriorState != nil {
			if prior == nil {
				prior = dropped[i].PriorState
				localDay = dropped[i].Summary.LocalDay
			}
			expected = dropped[i].State
		}
	}
	if prior == nil {
		return
	}
	log := logging.Subsystem("hub.lifecycle.eod-shutoff")
	log.Warn("EOD auto-shutoff: worker halted before starting pending sweep; attempting fenced daily watermark revert for HA failover",
		"local_day", localDay, "prior_date", prior.LastFiredDate, "dropped_batches", len(dropped))
	revertCtx, cancel := context.WithTimeout(context.WithoutCancel(baseCtx), w.postSweepTimeout())
	defer cancel()
	reverted, err := w.revertWatermarkIfUnchanged(revertCtx, expected, *prior)
	if err != nil {
		log.Warn("EOD auto-shutoff: failed to revert daily watermark after dropping pending sweep on shutdown",
			"local_day", localDay, "error", err)
		return
	}
	if !reverted {
		log.Info("EOD auto-shutoff: skipped daily watermark revert because persisted watermark already changed",
			"local_day", localDay)
	}
}

func (w *Worker) runBatch(baseCtx context.Context, req SweepRequest) {
	log := logging.Subsystem("hub.lifecycle.eod-shutoff")
	defer func() {
		w.mu.Lock()
		for i := range req.Targets {
			delete(w.queued, req.Targets[i].ID)
		}
		w.mu.Unlock()
	}()
	defer func() {
		if rec := recover(); rec != nil {
			log.Error("EOD auto-shutoff: worker batch panicked",
				"local_day", req.Summary.LocalDay, "panic_type", fmt.Sprintf("%T", rec),
				"target_count", len(req.Targets))
		}
	}()

	log.Info("EOD auto-shutoff: stopping eligible agents",
		"local_day", req.Summary.LocalDay, "scheduled_time", req.Summary.ScheduledTime,
		"timezone", req.Summary.Timezone, "target_count", len(req.Targets),
		"skipped_exempt", req.Summary.SkippedExempt)

	var (
		mu                sync.Mutex
		wg                sync.WaitGroup
		sem               = make(chan struct{}, w.maxConcurrency())
		stopped           int
		stopRecorded      int
		shutdownAborted   int
		nonShutdownFailed int
		runChanged        int
	)

	recordShutdownAbort := func(a *store.Agent, reason string, err error) {
		log.Warn("EOD auto-shutoff: aborted agent stop for shutdown",
			"agent_id", a.ID, "project_id", a.ProjectID, "reason", reason, "error", err)
		mu.Lock()
		shutdownAborted++
		mu.Unlock()
	}

	recordFailed := func(a *store.Agent, reason string, err error) {
		log.Warn("EOD auto-shutoff: failed to stop agent",
			"agent_id", a.ID, "project_id", a.ProjectID, "reason", reason, "error", err)
		mu.Lock()
		nonShutdownFailed++
		mu.Unlock()
	}

	if w.beforeBatchLoopHook != nil {
		w.beforeBatchLoopHook()
	}

	haltCh := w.haltedChannel()
	for i := range req.Targets {
		agent := &req.Targets[i]
		if w.IsStopped() {
			recordShutdownAbort(agent, "shutdown_halted", errWorkerHalted)
			continue
		}
		if baseCtx.Err() != nil {
			recordShutdownAbort(agent, "shutdown_cancelled", baseCtx.Err())
			continue
		}
		select {
		case sem <- struct{}{}:
		case <-haltCh:
			recordShutdownAbort(agent, "shutdown_halted", errWorkerHalted)
			continue
		case <-baseCtx.Done():
			recordShutdownAbort(agent, "shutdown_cancelled", baseCtx.Err())
			continue
		}
		wg.Add(1)
		go func(a *store.Agent) {
			defer wg.Done()
			defer func() { <-sem }()
			defer func() {
				if rec := recover(); rec != nil {
					log.Error("EOD auto-shutoff: recovered panic stopping agent",
						"agent_id", a.ID, "project_id", a.ProjectID, "panic_type", fmt.Sprintf("%T", rec))
					mu.Lock()
					nonShutdownFailed++
					mu.Unlock()
				}
			}()
			if w.IsStopped() {
				recordShutdownAbort(a, "shutdown_halted", errWorkerHalted)
				return
			}
			if baseCtx.Err() != nil {
				recordShutdownAbort(a, "shutdown_cancelled", baseCtx.Err())
				return
			}
			agentCtx, cancel := context.WithTimeout(baseCtx, w.agentStopTimeout())
			defer cancel()

			outcome, serr := w.deps.StopAgent(agentCtx, a)
			switch outcome {
			case StopOutcomeStopped:
				mu.Lock()
				stopped++
				mu.Unlock()
			case StopOutcomeStopRecorded:
				mu.Lock()
				stopRecorded++
				mu.Unlock()
			case StopOutcomeRunChanged:
				mu.Lock()
				runChanged++
				mu.Unlock()
			case StopOutcomeSkipped:
				// Agent already stopped/deleted concurrently; nothing to count.
			case StopOutcomeShutdown:
				recordShutdownAbort(a, "shutdown_aborted", serr)
			default:
				recordFailed(a, "stop_failed", serr)
			}
		}(agent)
	}

	wg.Wait()

	// Derive a fresh bounded persistence context decoupled from baseCtx
	// cancellation and per-agent timeouts so watermark rollbacks, final sweep
	// counts, and audit records persist reliably during shutdown.
	persistCtx, cancelPersist := context.WithTimeout(context.WithoutCancel(baseCtx), w.postSweepTimeout())
	defer cancelPersist()

	// If shutdown halted or cancelled every target before any stop dispatched
	// or recorded intent, restore the prior watermark conditionally via CAS so
	// a healthy HA replica can still run the day's sweep within the remaining
	// fire window without risking clobbering a newer sweep.
	if req.PriorState != nil &&
		stopped == 0 && stopRecorded == 0 && runChanged == 0 &&
		nonShutdownFailed == 0 && shutdownAborted > 0 {
		log.Warn("EOD auto-shutoff: sweep aborted by shutdown before dispatching any stops; attempting fenced daily watermark revert for HA failover",
			"local_day", req.Summary.LocalDay, "prior_date", req.PriorState.LastFiredDate,
			"shutdown_aborted", shutdownAborted)
		reverted, err := w.revertWatermarkIfUnchanged(persistCtx, req.State, *req.PriorState)
		if err != nil {
			log.Warn("EOD auto-shutoff: failed to revert daily watermark after zero-dispatch shutdown abort",
				"local_day", req.Summary.LocalDay, "error", err)
		} else if !reverted {
			log.Info("EOD auto-shutoff: skipped zero-dispatch watermark revert because persisted watermark already changed",
				"local_day", req.Summary.LocalDay)
		}
		return
	}

	failed := shutdownAborted + nonShutdownFailed
	summary := req.Summary
	summary.Stopped = stopped
	summary.StopRecorded = stopRecorded
	summary.Failed = failed
	summary.RunChanged = runChanged

	finalState := req.State
	finalState.LastStoppedCount = stopped + stopRecorded
	finalState.LastFailedCount = failed
	finalState.LastSkippedCount = summary.SkippedExempt

	// Fence final-count persistence so a slow Day D sweep can never rewind
	// Day D+1's watermark or overwrite a newer HA replica's sweep.
	if err := w.deps.UpdateState(persistCtx, func(cur State) (State, bool) {
		if !sameWatermark(cur, req.State) {
			return cur, false
		}
		return finalState, true
	}); err != nil {
		log.Warn("EOD auto-shutoff: failed to persist final sweep counts",
			"local_day", summary.LocalDay, "error", err)
	}

	log.Info("EOD auto-shutoff: completed",
		"local_day", summary.LocalDay, "scheduled_time", summary.ScheduledTime,
		"timezone", summary.Timezone, "stopped", stopped, "stop_recorded", stopRecorded,
		"failed", failed, "run_changed", runChanged, "skipped_exempt", summary.SkippedExempt)

	w.deps.EmitSweepAudit(persistCtx, summary)
}
