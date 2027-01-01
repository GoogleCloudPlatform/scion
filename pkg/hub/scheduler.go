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
	"fmt"
	"log/slog"
	"math/rand"
	"sync"
	"sync/atomic"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// scheduledSkip is the error an event handler returns when the fire ran
// nothing because a precondition did not hold (target not running, no
// executor, experiment off, capacity, missed window; ptone/scion#7883, D4).
// fireEvent records the event as skipped with the reason as its error,
// which is not a failure. It is generic: any event type may return it.
type scheduledSkip struct {
	reason string
}

func (e *scheduledSkip) Error() string { return e.reason }

// skipScheduledFire returns a scheduledSkip with reason.
func skipScheduledFire(reason string) error { return &scheduledSkip{reason: reason} }

// asScheduledSkip returns the reason of a scheduledSkip in err's chain.
func asScheduledSkip(err error) (string, bool) {
	var skip *scheduledSkip
	if errors.As(err, &skip) {
		return skip.reason, true
	}
	return "", false
}

// scheduledOutcomeRecorded is the error an event handler returns when it
// has already recorded the event's outcome itself, atomically with other
// state (an exec run, ptone/scion#7883): fireEvent then writes nothing, so
// its final write can never overwrite an outcome another replica recorded
// meanwhile. err is the outcome for the log: nil for a fire, a
// scheduledSkip, or the failure.
type scheduledOutcomeRecorded struct {
	err error
}

func (e *scheduledOutcomeRecorded) Error() string {
	if e.err == nil {
		return "outcome recorded by the handler"
	}
	return e.err.Error()
}

func (e *scheduledOutcomeRecorded) Unwrap() error { return e.err }

// outcomeRecorded wraps err (nil for a fire) as already recorded.
func outcomeRecorded(err error) error { return &scheduledOutcomeRecorded{err: err} }

// asOutcomeRecorded reports whether err says the handler recorded the
// outcome, and returns the recorded outcome.
func asOutcomeRecorded(err error) (error, bool) {
	var rec *scheduledOutcomeRecorded
	if errors.As(err, &rec) {
		return rec.err, true
	}
	return nil, false
}

// scheduledAfterRecordKey carries a fire's after-record hooks.
type scheduledAfterRecordKey struct{}

// scheduledAfterRecord collects the work a handler defers until fireEvent
// has recorded the event's outcome, so that work never races that write.
type scheduledAfterRecord struct {
	mu    sync.Mutex
	hooks []func()
}

// afterScheduledRecord runs fn once the fire's outcome is recorded: after
// fireEvent's final write, or at once when ctx carries no fire scope (a
// direct handler call).
func afterScheduledRecord(ctx context.Context, fn func()) {
	scope, _ := ctx.Value(scheduledAfterRecordKey{}).(*scheduledAfterRecord)
	if scope == nil {
		fn()
		return
	}
	scope.mu.Lock()
	scope.hooks = append(scope.hooks, fn)
	scope.mu.Unlock()
}

// run runs the collected hooks, once.
func (a *scheduledAfterRecord) run() {
	a.mu.Lock()
	hooks := a.hooks
	a.hooks = nil
	a.mu.Unlock()
	for _, fn := range hooks {
		fn()
	}
}

// Scheduler manages recurring and one-shot timers within the Hub server.
// A single root ticker fires at a configurable interval (default 1 minute) and
// drives all registered recurring handlers based on their configured interval.
//
// One-shot timers are persisted in the database and scheduled in memory
// via time.AfterFunc. On startup, expired timers fire immediately; future
// timers are scheduled for their fire_at time.
//
// All recurring handlers registered before Start use RegisterRecurring or
// RegisterRecurringSingleton. UpsertRecurringSingleton and UnregisterRecurring
// are safe for concurrent use after Start.
type Scheduler struct {
	// Store for persisting one-shot events
	store store.Store

	// Root ticker interval
	tickInterval time.Duration

	// MaxJitter is the upper bound on random delay added before each recurring
	// handler invocation. Spreading handlers over this window prevents the
	// "thundering herd" where all background tasks hit the DB simultaneously.
	// Defaults to 30 s in production; tests can set it to 0 for determinism.
	MaxJitter time.Duration

	// jitterFn, when non-nil, overrides the random [0, MaxJitter) draw in
	// runRecurringHandlers so tests can observe and control jitter deterministically.
	jitterFn func(time.Duration) time.Duration

	// MaxConcurrency limits the number of recurring handlers that may execute
	// simultaneously. Defaults to defaultMaxConcurrency (2) to prevent all
	// handlers from competing for DB connections at once — the original
	// issue (#367) showed 6+ handlers saturating a small DB's connection
	// pool. Set to 0 for unlimited (pre-#367 behavior).
	MaxConcurrency int

	// sem is the concurrency-limiting semaphore, initialized once in
	// NewScheduler and shared across all ticks. This ensures the limit
	// applies globally — slow handlers from tick N still hold slots when
	// tick N+1 fires, preventing cross-tick concurrency blow-up. Nil when
	// MaxConcurrency == 0 (unlimited).
	sem chan struct{}

	// Recurring handlers
	recurring []RecurringHandler

	// launchReaper is the async launch reaper's registration, if
	// any (RegisterLaunchReaper). It runs on its own dedicated ticker,
	// separate from the root ticker and recurring above — see
	// RegisterLaunchReaper's doc comment for why.
	launchReaper *launchReaperRegistration

	// srv is the owning Hub server when wired (nil in standalone scheduler tests).
	srv *Server

	// actions backs standalone NewScheduler unit tests where srv is nil.
	// When srv is wired, Server.actions is the single action registry.
	actions actionRegistry

	// Tick counter (monotonically increasing). Written by the ticker loop and
	// read concurrently by handler goroutines and Status(), so it is atomic.
	tickCount atomic.Uint64

	// One-shot timers (in-memory)
	mu             sync.Mutex
	timers         map[string]*scheduledTimer
	deferredEvents []deferredScheduledEvent

	// Logger
	log *slog.Logger

	// Lifecycle
	ctx       context.Context    // long-lived context from Start(); used for timer callbacks
	runCtx    context.Context    // derived from ctx, cancelled on halt(); guarded by mu
	runCancel context.CancelFunc // cancels runCtx on halt(); guarded by mu
	started   bool               // true once Start has initialized runCtx; guarded by mu
	stopped   bool               // true once halt has run; guarded by mu
	stopCh    chan struct{}
	stopOnce  sync.Once
	wg        sync.WaitGroup
}

// RecurringHandler defines a periodic task driven by the root ticker.
type RecurringHandler struct {
	Name      string                    // Human-readable name for logging
	Interval  int                       // Run every N ticks (must be >= 1)
	Fn        func(ctx context.Context) // The work to perform
	Singleton bool                      // true if registered via RegisterRecurringSingleton
}

// launchReaperRegistration holds a RegisterLaunchReaper call's arguments.
type launchReaperRegistration struct {
	interval time.Duration
	fn       func(ctx context.Context)
}

// scheduledTimer wraps a time.Timer with metadata for one-shot events.
type scheduledTimer struct {
	ID     string
	Timer  *time.Timer
	FireAt time.Time
	Cancel context.CancelFunc
}

// deferredScheduledEvent holds a persisted event whose firing was deferred
// during Hub startup because the server's dispatcher was not wired yet.
type deferredScheduledEvent struct {
	evt        store.ScheduledEvent
	wasExpired bool
	ctx        context.Context
}

// SchedulerOption configures optional Scheduler parameters.
type SchedulerOption func(*Scheduler)

// WithTickInterval overrides the default 1-minute root ticker interval.
func WithTickInterval(d time.Duration) SchedulerOption {
	return func(s *Scheduler) {
		if d > 0 {
			s.tickInterval = d
		}
	}
}

// WithMaxConcurrency limits simultaneous recurring handler goroutines per tick.
// Values > 0 set the limit; 0 explicitly disables the limit (unlimited).
// Negative values are ignored (default preserved).
func WithMaxConcurrency(n int) SchedulerOption {
	return func(s *Scheduler) {
		if n >= 0 {
			s.MaxConcurrency = n
		}
	}
}

// defaultMaxConcurrency is the out-of-the-box limit on simultaneous recurring
// handlers per tick. Set to 2 so the fix for issue #367 (6+ handlers
// saturating a small DB's connection pool) is active without configuration.
const defaultMaxConcurrency = 2

// NewScheduler creates a new Scheduler with a 1-minute root ticker interval,
// a 30-second max jitter, and a default max concurrency of 2 to prevent
// overwhelming small DB connection pools.
// Optional SchedulerOption values can override the defaults.
func NewScheduler(st store.Store, log *slog.Logger, opts ...SchedulerOption) *Scheduler {
	s := &Scheduler{
		store:          st,
		tickInterval:   1 * time.Minute,
		MaxJitter:      maxJitter,
		MaxConcurrency: defaultMaxConcurrency,
		timers:         make(map[string]*scheduledTimer),
		log:            log,
		stopCh:         make(chan struct{}),
	}
	for _, opt := range opts {
		opt(s)
	}
	// Initialize the semaphore once so it is shared across all ticks.
	// Slow handlers from tick N still hold slots when tick N+1 fires.
	if s.MaxConcurrency > 0 {
		s.sem = make(chan struct{}, s.MaxConcurrency)
	}
	return s
}

// RegisterAction registers a FireAction on Server.actions when s.srv is set,
// or on s.actions when s.srv is nil (standalone NewScheduler unit tests).
func (s *Scheduler) RegisterAction(a FireAction) {
	if s.srv != nil {
		s.srv.RegisterAction(a)
		return
	}
	s.actions.Register(a)
}

func (s *Scheduler) fireAction(ctx context.Context, req hubfire.FireRequest) hubfire.FireOutcome {
	if s.srv != nil {
		return s.srv.fireAction(ctx, req)
	}
	if action, ok := s.actions.Lookup(req.ActionType); ok {
		if req.Executor.Kind != "" || req.Executor.ID != "" {
			ctx = ContextWithExecutor(ctx, req.Executor)
		}
		out, err := action.Fire(ctx, req, nil)
		if err != nil {
			if reason, skipped := asScheduledSkip(err); skipped {
				return hubfire.FireOutcome{
					Status:      hubfire.FireStatusSkipped,
					Error:       reason,
					AfterRecord: out.AfterRecord,
					Detached:    out.Detached,
				}
			}
			return hubfire.FireOutcome{
				Status:      hubfire.FireStatusFailed,
				Error:       err.Error(),
				AfterRecord: out.AfterRecord,
				Detached:    out.Detached,
			}
		}
		if out.Status == "" {
			out.Status = hubfire.FireStatusFired
		}
		return out
	}
	return hubfire.FireOutcome{
		Status: hubfire.FireStatusFailed,
		Error:  unknownActionTypeError(req.ActionType),
	}
}

// RegisterRecurring registers a recurring handler that runs every intervalMinutes
// minutes.
//
// Tick-Zero Behavior: All recurring handlers registered before Start run
// immediately on startup (tick 0) because 0 % N == 0 for any interval N.
// This is intentional.
//
// Shared Concurrency Budget: All recurring handlers share the scheduler's
// Hub-wide MaxConcurrency semaphore (default 2 slots, shared across all ticks).
// Each invocation runs with a 55-second timeout and holds a slot for its full
// wall-time, so handlers should do brief, bounded work (not slow per-row
// network I/O that occupies a slot for tens of seconds and delays every other
// recurring job). For heavier or long-running work, process bounded batches per
// tick or run on a dedicated loop outside the shared semaphore (see
// RegisterLaunchReaper).
func (s *Scheduler) RegisterRecurring(name string, intervalMinutes int, fn func(ctx context.Context)) {
	s.registerRecurring(name, intervalMinutes, fn, false)
}

// registerRecurring is the shared implementation behind RegisterRecurring and
// RegisterRecurringSingleton. singleton records the registration mode on the
// resulting RecurringHandler so callers (and tests) can tell which path a
// handler was registered through without relying on function identity, which
// inlining can make ambiguous.
func (s *Scheduler) registerRecurring(name string, intervalMinutes int, fn func(ctx context.Context), singleton bool) {
	if intervalMinutes < 1 {
		intervalMinutes = 1
	}
	s.mu.Lock()
	s.recurring = append(s.recurring, RecurringHandler{
		Name:      name,
		Interval:  intervalMinutes,
		Fn:        fn,
		Singleton: singleton,
	})
	s.mu.Unlock()
}

// UpsertRecurringSingleton registers a singleton recurring handler or updates
// the interval and callback of an existing handler with the same name in place,
// avoiding duplicate registrations. Safe for concurrent use after Start.
//
// When a NEW handler is added after Start (and before Stop), it is invoked once
// asynchronously without waiting for the next interval tick, matching tick-zero
// behavior for handlers registered before Start. Updating an existing handler
// does not trigger an extra run.
func (s *Scheduler) UpsertRecurringSingleton(name string, intervalMinutes int, key store.AdvisoryLockKey, fn func(ctx context.Context)) {
	if intervalMinutes < 1 {
		intervalMinutes = 1
	}
	wrapped := s.singletonGuard(name, key, fn)
	var (
		added   RecurringHandler
		fireCtx context.Context
	)
	s.mu.Lock()
	for i := range s.recurring {
		if s.recurring[i].Name == name {
			s.recurring[i].Interval = intervalMinutes
			s.recurring[i].Fn = wrapped
			s.recurring[i].Singleton = true
			s.mu.Unlock()
			return
		}
	}
	added = RecurringHandler{
		Name:      name,
		Interval:  intervalMinutes,
		Fn:        wrapped,
		Singleton: true,
	}
	s.recurring = append(s.recurring, added)
	if s.started && !s.stopped && s.runCtx != nil && s.runCtx.Err() == nil {
		fireCtx = s.runCtx
	}
	s.mu.Unlock()

	if fireCtx != nil {
		s.launchRecurringHandler(fireCtx, added, s.tickCount.Load(), false)
	}
}

// UnregisterRecurring removes any recurring handler with the given name.
// Safe for concurrent use after Start.
func (s *Scheduler) UnregisterRecurring(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	filtered := s.recurring[:0]
	for _, h := range s.recurring {
		if h.Name != name {
			filtered = append(filtered, h)
		}
	}
	for i := len(filtered); i < len(s.recurring); i++ {
		s.recurring[i] = RecurringHandler{}
	}
	s.recurring = filtered
}

// ActiveContext returns the scheduler's lifecycle context while the scheduler
// is started and not stopped, or nil otherwise.
func (s *Scheduler) ActiveContext() context.Context {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.started || s.stopped || s.runCtx == nil || s.runCtx.Err() != nil {
		return nil
	}
	return s.runCtx
}

// RegisterRecurringSingleton registers a recurring handler that runs on AT MOST
// ONE replica per tick, guarded by a cluster-wide advisory lock keyed by key.
//
// This is the singleton/leader primitive (P3-5) for cluster-wide-once work such
// as the stale-agent sweep, stalled detection, purge, schedule evaluation, and
// the GitHub App health check. In a single-replica or SQLite deployment the
// lock is a no-op that always succeeds, so the handler runs exactly as before.
//
// If the store does not implement store.AdvisoryLocker, the handler runs
// unguarded (correct for a single replica).
//
// Shared Concurrency Budget: Like RegisterRecurring, handlers registered here
// share the scheduler's Hub-wide MaxConcurrency semaphore (default 2 slots,
// shared across all ticks) and run with a 55-second timeout. Keep handler
// wall-time short so slow per-row network I/O does not hold a slot for tens of
// seconds and starve other recurring jobs; for long-running work, use bounded
// batches per tick or a dedicated goroutine/ticker outside the shared semaphore
// (see RegisterLaunchReaper).
//
// Like RegisterRecurring, it must be called before Start.
func (s *Scheduler) RegisterRecurringSingleton(name string, intervalMinutes int, key store.AdvisoryLockKey, fn func(ctx context.Context)) {
	s.registerRecurring(name, intervalMinutes, s.singletonGuard(name, key, fn), true)
}

// singletonGuard wraps fn so it only runs while this replica holds the named
// advisory lock. The lock is released as soon as fn returns, so the next tick on
// any replica is free to win it.
//
// A store that does not implement AdvisoryLocker falls open to running fn
// unguarded — correct for a single-replica / SQLite deployment where there is no
// other replica to collide with.
//
// A lock-acquisition error (e.g. a connection timeout to Postgres) does NOT fall
// open: in a multi-replica deployment running unguarded would let two replicas
// execute the same singleton work concurrently. Since we cannot prove we are
// alone when the lock query itself failed, we SKIP this tick and let the next one
// retry. Missing one tick of idempotent maintenance work is safer than running it
// in duplicate.
func (s *Scheduler) singletonGuard(name string, key store.AdvisoryLockKey, fn func(ctx context.Context)) func(ctx context.Context) {
	return func(ctx context.Context) {
		locker, ok := s.store.(store.AdvisoryLocker)
		if !ok {
			fn(ctx)
			return
		}
		acquired, release, err := locker.TryAdvisoryLock(ctx, key)
		if err != nil {
			s.log.Warn("Scheduler: advisory lock acquisition failed; skipping tick to avoid running unguarded across replicas",
				"name", name, "error", err)
			return
		}
		if !acquired {
			s.log.Debug("Scheduler: singleton handler held by another replica, skipping",
				"name", name)
			return
		}
		defer func() {
			if rerr := release(); rerr != nil {
				s.log.Warn("Scheduler: advisory unlock failed", "name", name, "error", rerr)
			}
		}()
		fn(ctx)
	}
}

// RegisterLaunchReaper registers the async-create launch reaper's tick
// handler on its own dedicated ticker (design §3.7), separate from the root
// ticker's whole-minute RegisterRecurring mechanism:
// NewScheduler fixes the root tickInterval at 1 minute, and WithTickInterval
// changes it for every handler at once, so the root ticker cannot give one
// handler a 15 s cadence on its own.
//
// fn's ticks run synchronously on their own goroutine — the next tick is
// never fired until fn returns, so ticks never overlap — and bypass s.sem
// (the root ticker's MaxConcurrency semaphore) entirely: unrelated
// maintenance backpressure on s.sem must never silently disable the
// deadline/staleness safety net. Must be called before Start; not safe for
// concurrent use, matching RegisterRecurring.
func (s *Scheduler) RegisterLaunchReaper(interval time.Duration, fn func(ctx context.Context)) {
	s.launchReaper = &launchReaperRegistration{interval: interval, fn: fn}
}

// runLaunchReaperLoop drives the launch reaper's dedicated ticker until Stop
// or ctx is cancelled. It is started by Start (only when a reaper was
// registered) and tracked by s.wg like the root ticker goroutine, so Stop
// waits for an in-flight tick to finish before returning.
func (s *Scheduler) runLaunchReaperLoop(ctx context.Context, reg *launchReaperRegistration) {
	defer s.wg.Done()

	ticker := time.NewTicker(reg.interval)
	defer ticker.Stop()

	// Tick immediately on startup, matching the root ticker's tick-zero
	// behavior, so the reaper is observed/armed from process start rather
	// than waiting a full interval for its first run.
	s.runLaunchReaperTick(ctx, reg.fn)

	for {
		select {
		case <-ctx.Done():
			return
		case <-s.stopCh:
			return
		case <-ticker.C:
			// A stop/cancel signalled while this tick's own select was
			// choosing ticker.C is not re-checked by that select (once
			// multiple cases are ready, Go picks arbitrarily among them), so
			// check explicitly before running the tick. Without this, a tick
			// could still start immediately after Stop was called, running
			// with an already-cancelled ctx.
			select {
			case <-ctx.Done():
				return
			case <-s.stopCh:
				return
			default:
			}
			s.runLaunchReaperTick(ctx, reg.fn)
		}
	}
}

// runLaunchReaperTick invokes fn with panic recovery, deliberately not going
// through s.sem or a per-tick goroutine (see RegisterLaunchReaper).
func (s *Scheduler) runLaunchReaperTick(ctx context.Context, fn func(ctx context.Context)) {
	defer func() {
		if r := recover(); r != nil {
			s.log.Error("Scheduler: launch reaper tick panicked", "panic_type", fmt.Sprintf("%T", r))
		}
	}()
	fn(ctx)
}

// isStopped reports whether the scheduler has been halted or ctx has ended.
func (s *Scheduler) isStopped(ctx context.Context) bool {
	select {
	case <-ctx.Done():
		return true
	case <-s.stopCh:
		return true
	default:
		return false
	}
}

// Start begins the root ticker loop and runs eligible handlers immediately
// on startup (tick 0). The provided context is used as the parent for handler
// invocations. Before starting the ticker, persisted one-shot timers are
// loaded from the database.
func (s *Scheduler) Start(ctx context.Context) {
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return
	}
	// Store the long-lived server context for use by timer callbacks.
	// This prevents timers scheduled via HTTP requests from inheriting
	// the short-lived request context.
	s.ctx = ctx
	s.runCtx, s.runCancel = context.WithCancel(ctx)
	s.started = true
	hasReaper := s.launchReaper != nil
	s.wg.Add(1)
	if hasReaper {
		s.wg.Add(1)
	}
	s.mu.Unlock()

	// Load and schedule persisted one-shot timers
	s.loadPersistedTimers(ctx)

	go func() {
		defer s.wg.Done()

		ticker := time.NewTicker(s.tickInterval)
		defer ticker.Stop()

		// Run eligible handlers immediately on startup (tick 0).
		// All handlers fire at tick 0 because 0 % N == 0 for any interval.
		if !s.isStopped(ctx) {
			s.runRecurringHandlers(ctx)
		}

		for {
			select {
			case <-ctx.Done():
				return
			case <-s.stopCh:
				return
			case <-ticker.C:
				if s.isStopped(ctx) {
					return
				}
				s.tickCount.Add(1)
				s.runRecurringHandlers(ctx)
			}
		}
	}()

	if hasReaper {
		go s.runLaunchReaperLoop(ctx, s.launchReaper)
	}
}

// Stop signals the scheduler to stop, cancels all pending one-shot timers,
// and waits for the root ticker goroutine, recurring handler goroutines
// spawned by runRecurringHandlers and UpsertRecurringSingleton (pending jitter
// and semaphore waits abort immediately without running the handler; handlers
// already in flight finish), in-flight non-detached one-shot event fires, and
// the launch reaper's dedicated goroutine to exit. Detached wake fires
// (recurring and one-shot, ptone/scion#7734, ptone/scion#7791) run on detached
// contexts and are bounded and joined by the hub's teardown
// (Server.scheduledDetachedFires) rather than s.wg, so Stop cannot block
// ahead of stopScheduledDetachedFires. It is safe to call Stop multiple times.
func (s *Scheduler) Stop() {
	s.halt()
	s.wg.Wait()
}

// halt is Stop without the wait: the scheduler starts no new handler run
// and every one-shot timer is cancelled; runs in flight go on until Stop
// waits for them. The hub calls it when it begins shutting down
// (Server.BeginShutdown, ptone/scion#5054). It is idempotent.
func (s *Scheduler) halt() {
	s.stopOnce.Do(func() {
		s.mu.Lock()
		close(s.stopCh)

		// Cancel runCtx and all one-shot timers
		s.stopped = true
		if s.runCancel != nil {
			s.runCancel()
		}
		for _, st := range s.timers {
			st.Timer.Stop()
			if st.Cancel != nil {
				st.Cancel()
			}
		}
		s.timers = make(map[string]*scheduledTimer)
		s.deferredEvents = nil
		s.mu.Unlock()
	})
}

// maxJitter is the upper bound on random delay added before each recurring
// handler invocation. Spreading handlers over a 30-second window prevents the
// "thundering herd" where all background tasks hit the DB simultaneously.
const maxJitter = 30 * time.Second

// runRecurringHandlers invokes all handlers whose interval divides the current
// tick count. Each handler runs in its own goroutine with a timeout context.
//
// The execution pipeline is: jitter sleep → semaphore acquire → handler work.
// Jitter runs BEFORE the semaphore so handlers don't hold concurrency slots
// during dead sleep time — the jitter spreads arrivals at the semaphore over
// the MaxJitter window, and only actual DB work counts against the limit.
// The semaphore (s.sem) is shared across all ticks, so slow handlers from a
// previous tick still count against the concurrency limit.
//
// When MaxConcurrency > 0 (default: 2), s.sem (initialized once in
// NewScheduler) limits the number of handlers doing real work simultaneously
// across ALL ticks — slow handlers from tick N still hold slots when tick N+1
// fires, preventing cross-tick concurrency blow-up.
func (s *Scheduler) runRecurringHandlers(ctx context.Context) {
	if s.isStopped(ctx) {
		return
	}

	// Snapshot the tick once so eligibility and logging agree on it.
	tick := s.tickCount.Load()

	// Collect eligible handlers for this tick.
	var eligible []RecurringHandler
	s.mu.Lock()
	for _, h := range s.recurring {
		if tick%uint64(h.Interval) == 0 {
			eligible = append(eligible, h)
		}
	}
	s.mu.Unlock()
	if len(eligible) == 0 {
		return
	}

	for _, h := range eligible {
		if s.isStopped(ctx) {
			return
		}
		s.launchRecurringHandler(ctx, h, tick, true)
	}
}

// launchRecurringHandler runs a single recurring handler in its own goroutine
// with optional jitter, semaphore gating, timeout, and panic recovery.
func (s *Scheduler) launchRecurringHandler(ctx context.Context, handler RecurringHandler, tick uint64, applyJitter bool) {
	s.mu.Lock()
	if s.stopped || ctx.Err() != nil {
		s.mu.Unlock()
		return
	}
	s.wg.Add(1)
	s.mu.Unlock()

	go func() {
		defer s.wg.Done()

		// Stagger start: sleep a random 0–MaxJitter BEFORE acquiring a
		// semaphore slot. This spreads arrivals at the semaphore over the
		// jitter window so handlers don't hold concurrency slots during
		// dead sleep time.
		jitter := time.Duration(0)
		if applyJitter && s.MaxJitter > 0 {
			if s.jitterFn != nil {
				jitter = s.jitterFn(s.MaxJitter)
			} else {
				jitter = time.Duration(rand.Int63n(int64(s.MaxJitter)))
			}
		}
		if jitter > 0 {
			timer := time.NewTimer(jitter)
			select {
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
				return
			case <-s.stopCh:
				timer.Stop()
				return
			}
		}
		if s.isStopped(ctx) {
			return
		}

		// Acquire semaphore slot if concurrency is limited.
		// s.sem is shared across all ticks (initialized once in NewScheduler).
		if s.sem != nil {
			select {
			case s.sem <- struct{}{}:
				defer func() { <-s.sem }()
			case <-ctx.Done():
				return
			case <-s.stopCh:
				return
			}
			if s.isStopped(ctx) {
				return
			}
		}

		handlerCtx, cancel := context.WithTimeout(ctx, 55*time.Second)
		defer cancel()

		start := time.Now()
		s.log.Debug("Scheduler: running recurring handler", "name", handler.Name, "tick", tick)

		func() {
			defer func() {
				if r := recover(); r != nil {
					s.log.Error("Scheduler: recurring handler panicked",
						"name", handler.Name, "panic_type", fmt.Sprintf("%T", r))
				}
			}()
			handler.Fn(handlerCtx)
		}()

		s.log.Debug("Scheduler: recurring handler completed",
			"name", handler.Name, "duration", time.Since(start))
	}()
}

// =============================================================================
// One-Shot Timer Methods
// =============================================================================

// loadPersistedTimers loads all pending events from the database on startup.
// Events whose fire_at is in the past are executed immediately with status
// "expired". Future events are scheduled in memory.
func (s *Scheduler) loadPersistedTimers(ctx context.Context) {
	if s.store == nil {
		return
	}

	events, err := s.store.ListPendingScheduledEvents(ctx)
	if err != nil {
		s.log.Error("Scheduler: failed to load pending events", "error", err)
		return
	}

	now := time.Now()
	var expiredCount, scheduledCount int

	for _, evt := range events {
		if evt.FireAt.Before(now) || evt.FireAt.Equal(now) {
			if s.isStopped(ctx) {
				break
			}
			expiredCount++
			staleness := now.Sub(evt.FireAt)
			s.log.Warn("Scheduler: recovering expired event from downtime",
				"eventID", evt.ID,
				"type", evt.EventType,
				"scheduledFor", evt.FireAt.UTC().Format(time.RFC3339),
				"staleness", staleness.Truncate(time.Second).String())
			s.deferOrFireEvent(ctx, evt, true)
		} else {
			// Schedule for the future
			if !s.scheduleTimer(ctx, evt) {
				break
			}
			scheduledCount++
		}
	}

	if expiredCount > 0 || scheduledCount > 0 {
		s.log.Info("Scheduler: loaded persisted events",
			"expired", expiredCount, "scheduled", scheduledCount)
	}
}

// deferOrFireEvent launches evt immediately unless this scheduler is wired to
// a Hub Server whose agent dispatcher is still initializing (ExpectDispatcher
// was called and SetDispatcher has not yet run); in that case evt is queued in
// deferredEvents and launched once SetDispatcher calls OnDispatcherReady.
func (s *Scheduler) deferOrFireEvent(ctx context.Context, evt store.ScheduledEvent, wasExpired bool) {
	if dispatcherInitializing(s.srv) {
		s.mu.Lock()
		if !s.stopped && ctx.Err() == nil {
			s.deferredEvents = append(s.deferredEvents, deferredScheduledEvent{
				evt:        evt,
				wasExpired: wasExpired,
				ctx:        ctx,
			})
			s.log.Info("Scheduler: deferring event until dispatcher is ready",
				"eventID", evt.ID,
				"type", evt.EventType,
				"wasExpired", wasExpired)
		}
		s.mu.Unlock()
		// Re-check in case SetDispatcher ran concurrently before we queued.
		if s.srv.GetDispatcher() != nil {
			s.OnDispatcherReady()
		}
		return
	}

	// Detached fires on a hub-wired scheduler are bounded and joined by
	// Server.scheduledDetachedFires in teardown, which runs after
	// Scheduler.Stop(); tracking them in s.wg would block Stop() for the
	// full wake budget before stopScheduledDetachedFires can abort them.
	trackWG := s.srv == nil || !s.eventFireDetaches(evt)
	s.mu.Lock()
	if s.stopped || ctx.Err() != nil {
		s.mu.Unlock()
		return
	}
	if trackWG {
		s.wg.Add(1)
	}
	s.mu.Unlock()
	go func(e store.ScheduledEvent, tracked bool) {
		if tracked {
			defer s.wg.Done()
		}
		s.fireEvent(ctx, e, wasExpired)
	}(evt, trackWG)
}

// OnDispatcherReady flushes any persisted events whose firing was deferred
// while the Hub server's dispatcher was not yet configured. It is safe to call
// concurrently or multiple times; each deferred event is launched at most once.
func (s *Scheduler) OnDispatcherReady() {
	type launchItem struct {
		evt        store.ScheduledEvent
		wasExpired bool
		ctx        context.Context
		tracked    bool
	}

	s.mu.Lock()
	if s.stopped || len(s.deferredEvents) == 0 {
		s.mu.Unlock()
		return
	}
	pending := s.deferredEvents
	s.deferredEvents = nil
	runCtx := s.runCtx

	toLaunch := make([]launchItem, 0, len(pending))
	for _, item := range pending {
		fireCtx := runCtx
		if fireCtx == nil {
			fireCtx = item.ctx
		}
		if fireCtx == nil {
			fireCtx = context.Background()
		}
		if fireCtx.Err() != nil {
			continue
		}
		trackWG := s.srv == nil || !s.eventFireDetaches(item.evt)
		if trackWG {
			s.wg.Add(1)
		}
		toLaunch = append(toLaunch, launchItem{
			evt:        item.evt,
			wasExpired: item.wasExpired,
			ctx:        fireCtx,
			tracked:    trackWG,
		})
	}
	s.mu.Unlock()

	for _, item := range toLaunch {
		go func(li launchItem) {
			if li.tracked {
				defer s.wg.Done()
			}
			s.fireEvent(li.ctx, li.evt, li.wasExpired)
		}(item)
	}
}

// scheduleTimer creates a time.AfterFunc timer for the given event and tracks
// it in the in-memory timer map. It returns false without arming a timer if
// the scheduler has already stopped or ctx is done.
func (s *Scheduler) scheduleTimer(ctx context.Context, evt store.ScheduledEvent) bool {
	delay := time.Until(evt.FireAt)
	if delay < 0 {
		delay = 0
	}

	s.mu.Lock()
	if s.stopped || ctx.Err() != nil {
		s.mu.Unlock()
		return false
	}

	timerCtx, cancel := context.WithCancel(ctx)
	var st *scheduledTimer
	timer := time.AfterFunc(delay, func() {
		defer cancel()

		if dispatcherInitializing(s.srv) {
			s.mu.Lock()
			if s.timers[evt.ID] == st {
				delete(s.timers, evt.ID)
			}
			if !s.stopped && timerCtx.Err() == nil {
				s.deferredEvents = append(s.deferredEvents, deferredScheduledEvent{
					evt:        evt,
					wasExpired: false,
					ctx:        ctx,
				})
				s.log.Info("Scheduler: deferring due timer until dispatcher is ready",
					"eventID", evt.ID,
					"type", evt.EventType)
			}
			s.mu.Unlock()
			if s.srv.GetDispatcher() != nil {
				s.OnDispatcherReady()
			}
			return
		}

		// Detached fires on a hub-wired scheduler are owned by
		// Server.scheduledDetachedFires rather than s.wg so Scheduler.Stop()
		// cannot wait out the wake budget ahead of stopScheduledDetachedFires.
		trackWG := s.srv == nil || !s.eventFireDetaches(evt)
		s.mu.Lock()
		if s.stopped || timerCtx.Err() != nil {
			if s.timers[evt.ID] == st {
				delete(s.timers, evt.ID)
			}
			s.mu.Unlock()
			return
		}
		if trackWG {
			s.wg.Add(1)
		}
		s.mu.Unlock()

		if trackWG {
			defer s.wg.Done()
		}
		s.fireEvent(timerCtx, evt, false)

		s.mu.Lock()
		if s.timers[evt.ID] == st {
			delete(s.timers, evt.ID)
		}
		s.mu.Unlock()
	})

	st = &scheduledTimer{
		ID:     evt.ID,
		Timer:  timer,
		FireAt: evt.FireAt,
		Cancel: cancel,
	}
	s.timers[evt.ID] = st
	s.mu.Unlock()
	return true
}

// fireEvent executes the event handler with panic recovery and updates the
// database status. wasExpired indicates the timer was past its fire_at when
// loaded on startup.
func (s *Scheduler) fireEvent(ctx context.Context, evt store.ScheduledEvent, wasExpired bool) {
	// E.2b: mark this as deferred execution of an earlier request, distinct
	// from the initiator recorded on evt. Covers one-shot fires and restart
	// replay of overdue events alike, since both paths call fireEvent.
	ctx = ContextWithExecutor(ctx, ExecutorContext{Kind: "scheduler", ID: "scheduled_event:" + evt.ID})
	afterRecord := &scheduledAfterRecord{}
	ctx = context.WithValue(ctx, scheduledAfterRecordKey{}, afterRecord)
	// Hooks run after the final status write below, on every return path
	// after the claim; a lost claim registers none.
	defer afterRecord.run()
	detachedFire := s.eventFireDetaches(evt)
	var scope *oneShotFireScope
	if detachedFire {
		// Registered before handlerCtx and before final persistence so
		// runningDetachedFires / scheduledDetachedFires stay held until the final
		// status write completes (ptone/scion#7791 b1).
		ctx, scope = withOneShotFireScope(ctx)
		defer scope.finish()
	}
	handlerCtx, cancel := context.WithTimeout(ctx, scheduledEventHandlerTimeout)
	defer cancel()

	finalStatus := store.ScheduledEventFired
	if wasExpired {
		finalStatus = store.ScheduledEventExpired
	}
	claimStatus := finalStatus
	if detachedFire {
		// Claim detached events into provisional "firing" status so an unrecorded
		// shutdown abandonment never looks like a completed delivery
		// (ptone/scion#7791 c).
		claimStatus = store.ScheduledEventFiring
	}

	// Backstop for a pending one-shot event whose creating (authority) agent
	// was deleted by a path that did not cancel it (ptone/scion#5408): cancel
	// it conditionally on pending status instead of firing it to be refused.
	if evt.ScheduleID == "" && s.cancelEventIfCreatorGone(ctx, evt) {
		return
	}

	// Multi-replica dedup (P3-5): several replicas may each recover the same
	// pending event from the database on startup and arm a timer for it. Claim
	// the event atomically (pending -> claimStatus) before running its side
	// effect so exactly one replica delivers it. If the store supports claiming
	// and we lose the race (already claimed/cancelled), skip silently. Backends
	// without the capability fall through to the legacy run-then-mark behavior,
	// marking detached events firing first so CompleteFiringScheduledEvent matches.
	if claimer, ok := s.store.(store.ScheduledEventClaimer); ok {
		claimed, err := claimer.ClaimScheduledEvent(ctx, evt.ID, claimStatus)
		if err != nil {
			s.log.Warn("Scheduler: failed to claim scheduled event; skipping to avoid duplicate",
				"eventID", evt.ID, "type", evt.EventType, "error", err)
			return
		}
		if !claimed {
			s.log.Debug("Scheduler: scheduled event already claimed by another replica, skipping",
				"eventID", evt.ID, "type", evt.EventType)
			return
		}
	} else if detachedFire && s.store != nil {
		claimedAt := time.Now()
		if err := s.store.UpdateScheduledEventStatus(ctx, evt.ID, store.ScheduledEventFiring, &claimedAt, ""); err != nil {
			s.log.Warn("Scheduler: failed to mark detached event firing; skipping",
				"eventID", evt.ID, "type", evt.EventType, "error", err)
			return
		}
	}

	var errMsg string
	var deferred *hubfire.WakeDeferral
	skipped := false
	recorded := false
	func() {
		defer func() {
			if r := recover(); r != nil {
				errMsg = "handler panicked"
				s.log.Error("Scheduler: event handler panicked",
					"eventID", evt.ID, "type", evt.EventType, "panic_type", fmt.Sprintf("%T", r))
			}
		}()

		if err := s.executeEvent(handlerCtx, evt); err != nil {
			if deferral, ok := asWakeDeferred(err); ok {
				deferred = deferral
				s.log.Info("Scheduler: event wake deferred awaiting broker capacity",
					"eventID", evt.ID, "type", evt.EventType, "brokerID", deferral.RuntimeBrokerID)
				return
			}
			if outcome, ok := asOutcomeRecorded(err); ok {
				// The handler recorded the outcome itself.
				recorded = true
				s.log.Info("Scheduler: event outcome recorded by its handler",
					"eventID", evt.ID, "type", evt.EventType, "outcome", outcome)
				return
			}
			if reason, ok := asScheduledSkip(err); ok {
				// Not a failure: the fire ran nothing (ptone/scion#7883).
				skipped, errMsg = true, reason
				s.log.Info("Scheduler: event skipped",
					"eventID", evt.ID, "type", evt.EventType, "reason", reason)
				return
			}
			errMsg = err.Error()
			s.log.Warn("Scheduler: event handler failed",
				"eventID", evt.ID, "type", evt.EventType, "error", err)
		} else {
			s.log.Info("Scheduler: event fired",
				"eventID", evt.ID, "type", evt.EventType, "wasExpired", wasExpired)
		}
	}()

	var run *detachedFireRun
	if scope != nil {
		var aborted bool
		run, aborted = scope.state()
		if errMsg != "" && aborted {
			if evt.EventType == scheduledEventTypeExec {
				errMsg = execReasonShuttingDown
			} else {
				errMsg = errScheduledWakeShutdown.Error()
			}
		}
	}

	// If the handler returned an error or panicked, record the event as
	// failed rather than fired/expired.
	status := finalStatus
	switch {
	case skipped:
		status = store.ScheduledEventSkipped
	case errMsg != "":
		status = store.ScheduledEventFailed
	}

	// Record the outcome on a bounded context of its own: the event was
	// claimed before the handler ran, and a shutdown that cancelled ctx
	// meanwhile (halt) must not leave the failure unrecorded
	// (ptone/scion#7734). When tracked via detachedFireRun, share its single-claim
	// coordination with recordAbandonedDetachedFires so teardown and fireEvent
	// never double-write or overwrite each other (ptone/scion#7791 b2).
	if recorded {
		if run != nil {
			run.tryRecord(func() {})
		}
		return
	}
	if s.store == nil {
		return
	}
	persist := func() {
		now := time.Now()
		recordCtx, cancelRecord := context.WithTimeout(context.WithoutCancel(ctx), scheduledEventRecordTimeout)
		defer cancelRecord()
		if deferred != nil && s.srv != nil && s.srv.wakeRetry != nil {
			if _, derr := s.srv.wakeRetry.DeferEvent(recordCtx, evt, deferred); derr == nil {
				return
			} else {
				s.log.Warn("Scheduler: failed to defer capacity-blocked wake; recording failure",
					"eventID", evt.ID, "error", derr)
				status = store.ScheduledEventFailed
				errMsg = deferred.Error
			}
		} else if deferred != nil {
			status = store.ScheduledEventFailed
			errMsg = deferred.Error
		}
		if detachedFire {
			_, _ = s.store.CompleteFiringScheduledEvent(recordCtx, evt.ID, status, now, errMsg, "", time.Time{})
			return
		}
		_ = s.store.UpdateScheduledEventStatus(recordCtx, evt.ID, status, &now, errMsg)
	}
	if run != nil {
		run.tryRecord(persist)
		return
	}
	persist()
}

// cancelEventIfCreatorGone is the fire-time backstop for a one-shot scheduled
// event whose recorded authority agent was deleted by a path that did not
// cancel it (ptone/scion#5408). It returns true when the event was cancelled
// (or was already claimed/cancelled by another replica) and must not fire.
func (s *Scheduler) cancelEventIfCreatorGone(ctx context.Context, evt store.ScheduledEvent) bool {
	if s.srv == nil || s.store == nil {
		return false
	}
	gone, err := s.srv.eventAuthorityAgentGone(ctx, evt)
	if err != nil {
		s.log.Warn("Scheduler: creating agent lookup failed; firing as usual",
			"eventID", evt.ID, "type", evt.EventType, "error", err)
		return false
	}
	if !gone {
		return false
	}
	if err := s.store.CancelScheduledEventWithReason(ctx, evt.ID, scheduledEventReasonCreatorDeleted); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			s.log.Debug("Scheduler: scheduled event no longer pending; skipping creator-deleted cancel",
				"eventID", evt.ID, "type", evt.EventType)
			return true
		}
		s.log.Warn("Scheduler: failed to cancel scheduled event whose creating agent was deleted; firing as usual",
			"eventID", evt.ID, "type", evt.EventType, "error", err)
		return false
	}
	s.log.Warn("Scheduler: cancelled scheduled event because its creating agent was deleted",
		"eventID", evt.ID, "type", evt.EventType, "reason", scheduledEventReasonCreatorDeleted)
	return true
}

// executeEvent dispatches the event through the fire core based on its
// EventType. Unknown event types return an error.
func (s *Scheduler) executeEvent(ctx context.Context, evt store.ScheduledEvent) error {
	exec := ExecutorContext{Kind: "scheduler", ID: "scheduled_event:" + evt.ID}
	if existing, ok := ExecutorContextFromContext(ctx); ok {
		exec = existing
	}
	fireCtx := withFireHistoryCreator(ctx, evt.CreatedBy)
	st := s.store
	if st == nil && s.srv != nil {
		st = s.srv.store
	}
	out := s.fireAction(fireCtx, scheduledFireRequestWithSchedule(fireCtx, s.srv, st, evt, nil, exec))
	if out.AfterRecord != nil {
		after := out.AfterRecord
		afterScheduledRecord(ctx, func() {
			after(context.WithoutCancel(ctx))
		})
	}
	return scheduledFireError(evt.EventType, out)
}

// ScheduleEvent creates a new one-shot scheduled event. The event is persisted
// to the database first, then scheduled in memory.
func (s *Scheduler) ScheduleEvent(ctx context.Context, evt store.ScheduledEvent) error {
	if s.store == nil {
		return fmt.Errorf("scheduler has no store configured")
	}

	// Persist to database first (use caller's context for the DB write)
	if err := s.store.CreateScheduledEvent(ctx, &evt); err != nil {
		return err
	}

	// Schedule in memory using the long-lived server context so the timer
	// callback is not cancelled when the originating HTTP request completes.
	s.mu.Lock()
	timerCtx := s.ctx
	s.mu.Unlock()
	if timerCtx == nil {
		timerCtx = context.Background()
	}
	s.scheduleTimer(timerCtx, evt)

	s.log.Info("Scheduler: event scheduled",
		"eventID", evt.ID, "type", evt.EventType, "fireAt", evt.FireAt)
	return nil
}

// ScheduleEventVia is ScheduleEvent with the insert done by create (for
// example a quota-checked insert); the timer is armed only after create
// succeeds.
func (s *Scheduler) ScheduleEventVia(ctx context.Context, evt store.ScheduledEvent, create func(ctx context.Context, evt *store.ScheduledEvent) error) error {
	if s.store == nil {
		return fmt.Errorf("scheduler has no store configured")
	}
	if err := create(ctx, &evt); err != nil {
		return err
	}
	s.mu.Lock()
	timerCtx := s.ctx
	s.mu.Unlock()
	if timerCtx == nil {
		timerCtx = context.Background()
	}
	s.scheduleTimer(timerCtx, evt)
	s.log.Info("Scheduler: event scheduled",
		"eventID", evt.ID, "type", evt.EventType, "fireAt", evt.FireAt)
	return nil
}

// SchedulerStatus holds a point-in-time snapshot of the scheduler's state.
type SchedulerStatus struct {
	TickCount      uint64                 `json:"tickCount"`
	TickInterval   string                 `json:"tickInterval"`
	MaxConcurrency int                    `json:"maxConcurrency"`
	Recurring      []RecurringHandlerInfo `json:"recurringHandlers"`
	EventHandlers  []string               `json:"eventHandlers"`
	ActiveTimers   int                    `json:"activeTimers"`
}

// RecurringHandlerInfo is the public view of a registered recurring handler.
type RecurringHandlerInfo struct {
	Name     string `json:"name"`
	Interval int    `json:"intervalMinutes"`
}

// Status returns a snapshot of the scheduler's current state.
func (s *Scheduler) Status() SchedulerStatus {
	s.mu.Lock()
	recurring := make([]RecurringHandlerInfo, len(s.recurring))
	for i, h := range s.recurring {
		recurring[i] = RecurringHandlerInfo{
			Name:     h.Name,
			Interval: h.Interval,
		}
	}
	activeTimers := len(s.timers)
	s.mu.Unlock()

	var eventHandlers []string
	if s.srv != nil {
		eventHandlers = s.srv.actions.Types()
	} else {
		eventHandlers = s.actions.Types()
	}

	return SchedulerStatus{
		TickCount:      s.tickCount.Load(),
		TickInterval:   s.tickInterval.String(),
		MaxConcurrency: s.MaxConcurrency,
		Recurring:      recurring,
		EventHandlers:  eventHandlers,
		ActiveTimers:   activeTimers,
	}
}

// CancelEvent cancels a pending scheduled event. The database record is marked
// as cancelled first; the in-memory timer is stopped only if that cancel
// succeeds, so a failed cancel (including an event already claimed and firing
// in flight) leaves the timer and any running handler untouched.
func (s *Scheduler) CancelEvent(ctx context.Context, id string) error {
	if s.store == nil {
		return fmt.Errorf("scheduler has no store configured")
	}

	if err := s.store.CancelScheduledEvent(ctx, id); err != nil {
		return err
	}

	s.StopEventTimer(id)
	return nil
}

// StopEventTimer stops and forgets the in-memory timer of a scheduled event,
// if one is armed, and prunes any pending deferred copy queued while waiting
// for dispatcher readiness. It does not change the stored event; a caller that
// cancels the stored event itself calls it after that write commits.
func (s *Scheduler) StopEventTimer(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if st, ok := s.timers[id]; ok {
		st.Timer.Stop()
		if st.Cancel != nil {
			st.Cancel()
		}
		delete(s.timers, id)
	}
	if len(s.deferredEvents) > 0 {
		n := 0
		for _, item := range s.deferredEvents {
			if item.evt.ID != id {
				s.deferredEvents[n] = item
				n++
			}
		}
		for i := n; i < len(s.deferredEvents); i++ {
			s.deferredEvents[i] = deferredScheduledEvent{}
		}
		s.deferredEvents = s.deferredEvents[:n]
	}
}
