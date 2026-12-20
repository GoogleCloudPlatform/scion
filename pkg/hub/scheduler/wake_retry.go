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

package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/durablequeue"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// Durable retry queue constants and bounds for capacity-blocked scheduled wakes
// (ptone/scion#12075).
const (
	WakeRetryQueueKind           = "schedule.wake_retry"
	WakeRetryQueuePayloadVersion = 1
	WakeRetryDedupPrefix         = "evt:"

	WakeRetryInitialBackoff = 30 * time.Second
	WakeRetryMaxBackoff     = 5 * time.Minute
	WakeRetryWindow         = 30 * time.Minute
	WakeRetryFinalClampMin  = 10 * time.Second
	WakeRetryMaxAge         = 2 * time.Hour
	WakeRetryMaxRows        = 10_000
	WakeRetryLeaseDuration  = 3 * time.Minute
	WakeRetryHandlerTimeout = 150 * time.Second
	WakeRetryPollInterval   = 2 * time.Second
	WakeRetryBatchSize      = 20

	WakeRetryNudgeBatchLimit = 50
	WakeRetryNudgeTimeout    = 2 * time.Second
	WakeRetryNudgeDebounce   = 500 * time.Millisecond

	ExecutorKindSchedulerRetry = "scheduler_retry"
	ExecutorIDPrefixEvent      = "scheduled_event:"

	ErrWakeRetrySchedulePausedOrDeleted = "schedule paused or deleted while waiting for capacity"
	ErrWakeRetryDroppedByQueueLimits    = "scheduled wake dropped by retry queue limits"
	ErrWakeRetrySuperseded              = "missed wake: still waiting for broker capacity when next occurrence fired"
)

// WakeRetryQueuePayload is the minimal JSON payload stored in
// durable_queue_items for WakeRetryQueueKind. Consumers reload the
// authoritative ScheduledEvent and Schedule from the store and trust no
// authority or message payload fields from the queue item.
type WakeRetryQueuePayload struct {
	Version int    `json:"v"`
	EventID string `json:"event_id"`
}

// WakeRetryBackoff computes exponential backoff for capacity-blocked scheduled
// wake retries: 30s -> 60s -> 120s -> 240s -> 5m cap.
func WakeRetryBackoff(attempt int) time.Duration {
	if attempt <= 1 {
		return WakeRetryInitialBackoff
	}
	shift := min(attempt-1, 4)
	d := WakeRetryInitialBackoff << shift
	if d > WakeRetryMaxBackoff {
		return WakeRetryMaxBackoff
	}
	return d
}

// WakeRetryExhaustedHook is invoked when a waiting scheduled event transitions
// into a capacity-exhaustion terminal state (30m deadline reached, OnDrop, or
// superseded by a newer recurring tick). Phase 2 wires final-failure
// notifications into this seam.
type WakeRetryExhaustedHook func(ctx context.Context, evt store.ScheduledEvent, sched *store.Schedule, failureReason string)

// WakeRetryConfig configures a WakeRetryManager.
type WakeRetryConfig struct {
	Store               store.Store
	Queue               durablequeue.Queue
	QueueStore          store.DurableQueueStore
	ExecuteRetry        func(ctx context.Context, evt store.ScheduledEvent, sched *store.Schedule, exec principal.ExecutorContext) hubfire.FireOutcome
	CancelIfCreatorGone func(ctx context.Context, evt store.ScheduledEvent) bool
	OnCapacityExhausted WakeRetryExhaustedHook
	Now                 func() time.Time
	Logger              *slog.Logger

	// Optional operational overrides for tests.
	Owner               string
	PollInterval        time.Duration
	LeaseDuration       time.Duration
	HandlerTimeout      time.Duration
	BatchSize           int
	MaxRows             int
	MaxAge              time.Duration
	MaintenanceInterval time.Duration
	ShutdownBudget      time.Duration
	NudgeDebounce       time.Duration
}

// WakeRetryManager owns durable deferral, retry draining, recurring superseding,
// and broker-slot-freed nudging for scheduled wakes blocked at
// max_agents_per_broker.
type WakeRetryManager struct {
	store               store.Store
	queue               durablequeue.Queue
	queueStore          store.DurableQueueStore
	executeRetry        func(ctx context.Context, evt store.ScheduledEvent, sched *store.Schedule, exec principal.ExecutorContext) hubfire.FireOutcome
	cancelIfCreatorGone func(ctx context.Context, evt store.ScheduledEvent) bool
	onCapacityExhausted WakeRetryExhaustedHook
	now                 func() time.Time
	logger              *slog.Logger
	nudgeDebounce       time.Duration

	drainerOpts WakeRetryConfig

	nudgeMu       sync.Mutex
	lastNudgeAt   map[string]time.Time
	nudgeTrailing map[string]bool
	nudgeWG       sync.WaitGroup
	nudgeStopCtx  context.Context
	nudgeStopFunc context.CancelFunc

	runMu     sync.Mutex
	runCancel context.CancelFunc
	runDone   chan struct{}
}

// NewWakeRetryManager constructs a WakeRetryManager.
func NewWakeRetryManager(cfg WakeRetryConfig) *WakeRetryManager {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	debounce := cfg.NudgeDebounce
	if debounce <= 0 {
		debounce = WakeRetryNudgeDebounce
	}
	nudgeCtx, nudgeCancel := context.WithCancel(context.Background())
	return &WakeRetryManager{
		store:               cfg.Store,
		queue:               cfg.Queue,
		queueStore:          cfg.QueueStore,
		executeRetry:        cfg.ExecuteRetry,
		cancelIfCreatorGone: cfg.CancelIfCreatorGone,
		onCapacityExhausted: cfg.OnCapacityExhausted,
		now:                 cfg.Now,
		logger:              cfg.Logger,
		nudgeDebounce:       debounce,
		drainerOpts:         cfg,
		lastNudgeAt:         make(map[string]time.Time),
		nudgeTrailing:       make(map[string]bool),
		nudgeStopCtx:        nudgeCtx,
		nudgeStopFunc:       nudgeCancel,
	}
}

// NewDrainer constructs the schedule.wake_retry durablequeue.Drainer.
func (m *WakeRetryManager) NewDrainer() (*durablequeue.Drainer, error) {
	if m == nil {
		return nil, errors.New("scheduler: wake retry manager is nil")
	}
	if m.queueStore == nil {
		return nil, errors.New("scheduler: wake retry drainer requires QueueStore")
	}
	poll := m.drainerOpts.PollInterval
	if poll <= 0 {
		poll = WakeRetryPollInterval
	}
	leaseDur := m.drainerOpts.LeaseDuration
	if leaseDur <= 0 {
		leaseDur = WakeRetryLeaseDuration
	}
	handlerTimeout := m.drainerOpts.HandlerTimeout
	if handlerTimeout <= 0 {
		handlerTimeout = WakeRetryHandlerTimeout
	}
	batchSize := m.drainerOpts.BatchSize
	if batchSize <= 0 {
		batchSize = WakeRetryBatchSize
	}
	maxRows := m.drainerOpts.MaxRows
	if maxRows <= 0 {
		maxRows = WakeRetryMaxRows
	}
	maxAge := m.drainerOpts.MaxAge
	if maxAge <= 0 {
		maxAge = WakeRetryMaxAge
	}
	return durablequeue.NewDrainer(durablequeue.DrainerConfig{
		Store:               m.queueStore,
		Queue:               m.queue,
		Kind:                WakeRetryQueueKind,
		Handler:             m.HandleItem,
		Owner:               m.drainerOpts.Owner,
		PollInterval:        poll,
		LeaseDuration:       leaseDur,
		HandlerTimeout:      handlerTimeout,
		BatchSize:           batchSize,
		FairByProject:       true,
		MaxRows:             maxRows,
		MaxAge:              maxAge,
		MaintenanceInterval: m.drainerOpts.MaintenanceInterval,
		ShutdownBudget:      m.drainerOpts.ShutdownBudget,
		OnDrop:              m.onDrop,
		Logger:              m.logger,
		Now:                 m.now,
	})
}

// Start launches the schedule.wake_retry drainer in a background goroutine.
func (m *WakeRetryManager) Start(ctx context.Context) error {
	if m == nil || m.queueStore == nil || m.queue == nil {
		return nil
	}
	m.runMu.Lock()
	defer m.runMu.Unlock()
	if m.runCancel != nil {
		return nil
	}
	d, err := m.NewDrainer()
	if err != nil {
		return err
	}
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	m.runCancel = cancel
	m.runDone = done
	go func() {
		defer close(done)
		d.Run(runCtx)
	}()
	return nil
}

// Stop cancels the background drainer and waits for it and any in-flight
// best-effort broker nudges to exit cleanly.
func (m *WakeRetryManager) Stop() {
	if m == nil {
		return
	}
	m.runMu.Lock()
	cancel := m.runCancel
	done := m.runDone
	m.runCancel = nil
	m.runDone = nil
	m.runMu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
	if m.nudgeStopFunc != nil {
		m.nudgeStopFunc()
	}
	m.nudgeWG.Wait()
}

// DeferEvent atomically transitions a firing ScheduledEvent to status "waiting"
// and enqueues its durable schedule.wake_retry item in the same store
// transaction so a crash can never strand a waiting row without a queue item.
func (m *WakeRetryManager) DeferEvent(ctx context.Context, evt store.ScheduledEvent, deferral *hubfire.WakeDeferral) (bool, error) {
	if m == nil || m.store == nil || m.queue == nil {
		return false, errors.New("scheduler: wake retry manager not configured")
	}
	if deferral == nil {
		return false, errors.New("scheduler: wake deferral metadata is required")
	}
	now := m.now().UTC().Truncate(time.Microsecond)
	nextRetryAt := now.Add(WakeRetryInitialBackoff)
	deadlineAt := now.Add(WakeRetryWindow)
	reason := deferral.Reason
	if reason == "" {
		reason = store.ScheduledEventFailureReasonBrokerCapacity
	}
	payloadBytes, err := json.Marshal(WakeRetryQueuePayload{
		Version: WakeRetryQueuePayloadVersion,
		EventID: evt.ID,
	})
	if err != nil {
		return false, err
	}

	var deferred bool
	runDefer := func(runCtx context.Context, tx store.Tx, st store.ScheduledEventStore) error {
		ok, dErr := st.DeferFiringScheduledEvent(
			runCtx,
			evt.ID,
			nextRetryAt,
			deadlineAt,
			reason,
			deferral.RuntimeBrokerID,
			deferral.Error,
		)
		if dErr != nil {
			return dErr
		}
		if !ok {
			return nil
		}
		_, qErr := m.queue.Enqueue(runCtx, tx, durablequeue.Item{
			Kind:      WakeRetryQueueKind,
			DedupKey:  WakeRetryDedupPrefix + evt.ID,
			ProjectID: evt.ProjectID,
			Payload:   payloadBytes,
			NotBefore: nextRetryAt,
			CreatedAt: now,
		})
		if qErr != nil && !errors.Is(qErr, durablequeue.ErrDuplicate) {
			return qErr
		}
		deferred = true
		return nil
	}

	if txRunner, ok := m.store.(interface {
		WithTx(ctx context.Context, fn func(tx store.Store) error) error
	}); ok {
		if err := txRunner.WithTx(ctx, func(tx store.Store) error {
			return runDefer(ctx, tx, tx)
		}); err != nil {
			return false, err
		}
	} else {
		if err := runDefer(ctx, nil, m.store); err != nil {
			return false, err
		}
	}

	if deferred {
		m.queue.Wake(WakeRetryQueueKind)
	}
	return deferred, nil
}

// HandleItem processes one leased schedule.wake_retry queue item.
func (m *WakeRetryManager) HandleItem(ctx context.Context, item durablequeue.Item, _ durablequeue.Lease) durablequeue.Result {
	var qp WakeRetryQueuePayload
	if err := json.Unmarshal(item.Payload, &qp); err != nil || qp.Version != WakeRetryQueuePayloadVersion || qp.EventID == "" {
		return durablequeue.Result{
			Permanent: true,
			Err:       errors.New("scheduler: invalid wake retry queue payload"),
		}
	}

	evt, err := m.store.GetScheduledEvent(ctx, qp.EventID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidInput) {
			return durablequeue.Result{Done: true}
		}
		m.logger.Warn("scheduler: failed to load waiting scheduled event", "event_id", qp.EventID, "error", err)
		return durablequeue.Result{Err: errors.New("scheduler: load waiting scheduled event failed")}
	}
	if evt.Status != store.ScheduledEventWaiting {
		return durablequeue.Result{Done: true}
	}

	now := m.now().UTC().Truncate(time.Microsecond)
	var sched *store.Schedule
	if evt.ScheduleID != "" {
		loaded, sErr := m.store.GetSchedule(ctx, evt.ScheduleID)
		if sErr != nil {
			if errors.Is(sErr, store.ErrNotFound) || errors.Is(sErr, store.ErrInvalidInput) {
				if _, cErr := m.store.CompleteWaitingScheduledEvent(
					ctx, evt.ID, store.ScheduledEventCancelled, now, "", ErrWakeRetrySchedulePausedOrDeleted, "", time.Time{},
				); cErr != nil {
					m.logger.Warn("scheduler: failed to cancel waiting event for missing parent schedule",
						"event_id", evt.ID, "schedule_id", evt.ScheduleID, "error", cErr)
					return durablequeue.Result{Err: errors.New("scheduler: cancel waiting event for missing schedule failed")}
				}
				return durablequeue.Result{Done: true}
			}
			m.logger.Warn("scheduler: failed to load parent schedule for waiting event",
				"event_id", evt.ID, "schedule_id", evt.ScheduleID, "error", sErr)
			return durablequeue.Result{Err: errors.New("scheduler: load parent schedule failed")}
		}
		if loaded.Status != store.ScheduleStatusActive && !evt.Manual {
			if _, cErr := m.store.CompleteWaitingScheduledEvent(
				ctx, evt.ID, store.ScheduledEventCancelled, now, "", ErrWakeRetrySchedulePausedOrDeleted, "", time.Time{},
			); cErr != nil {
				m.logger.Warn("scheduler: failed to cancel waiting event for inactive parent schedule",
					"event_id", evt.ID, "schedule_id", evt.ScheduleID, "error", cErr)
				return durablequeue.Result{Err: errors.New("scheduler: cancel waiting event for inactive schedule failed")}
			}
			return durablequeue.Result{Done: true}
		}
		sched = loaded
	} else if m.cancelIfCreatorGone != nil && m.cancelIfCreatorGone(ctx, *evt) {
		return durablequeue.Result{Done: true}
	}

	ranAt := evt.FireAt
	if evt.FiredAt != nil {
		ranAt = *evt.FiredAt
	}

	// Check deadline before attempting another wake, allowing a clamped final
	// attempt scheduled at RetryDeadlineAt to run within one poll interval.
	if evt.RetryDeadlineAt != nil && !now.Before(*evt.RetryDeadlineAt) {
		clampedFinal := evt.NextRetryAt != nil &&
			evt.NextRetryAt.Equal(*evt.RetryDeadlineAt) &&
			now.Sub(*evt.RetryDeadlineAt) <= WakeRetryPollInterval
		if !clampedFinal {
			return m.finalizeCapacityExhausted(ctx, *evt, sched, now, ranAt, evt.RetryCount, evt.Error)
		}
	}

	exec := principal.ExecutorContext{
		Kind: ExecutorKindSchedulerRetry,
		ID:   ExecutorIDPrefixEvent + evt.ID,
	}
	out := m.executeRetry(ctx, *evt, sched, exec)
	finishedAt := m.now().UTC().Truncate(time.Microsecond)

	switch out.Status {
	case hubfire.FireStatusFired:
		if out.Detached {
			// Action (e.g. exec) atomically transitioned waiting -> fired when
			// admitting its run row; invoke AfterRecord to start its tracker.
			if out.AfterRecord != nil {
				out.AfterRecord(context.WithoutCancel(ctx))
			}
			return durablequeue.Result{Done: true}
		}
		updated, cErr := m.store.CompleteWaitingScheduledEvent(
			ctx, evt.ID, store.ScheduledEventFired, finishedAt, "", "", evt.ScheduleID, ranAt,
		)
		if cErr != nil {
			m.logger.Warn("scheduler: failed to mark waiting event fired",
				"event_id", evt.ID, "error", cErr)
			return durablequeue.Result{Err: errors.New("scheduler: mark waiting event fired failed")}
		}
		if updated && out.AfterRecord != nil {
			out.AfterRecord(context.WithoutCancel(ctx))
		}
		return durablequeue.Result{Done: true}

	case hubfire.FireStatusWaiting:
		nextAttempt := evt.RetryCount + 1
		brokerID := evt.WaitingBrokerID
		errText := out.Error
		if out.Deferral != nil {
			if out.Deferral.RuntimeBrokerID != "" {
				brokerID = out.Deferral.RuntimeBrokerID
			}
			if out.Deferral.Error != "" {
				errText = out.Deferral.Error
			}
		}
		nextAt := finishedAt.Add(WakeRetryBackoff(nextAttempt))
		if evt.RetryDeadlineAt != nil {
			if !finishedAt.Before(*evt.RetryDeadlineAt) {
				return m.finalizeCapacityExhausted(ctx, *evt, sched, finishedAt, ranAt, nextAttempt, errText)
			}
			if nextAt.After(*evt.RetryDeadlineAt) {
				if evt.RetryDeadlineAt.Sub(finishedAt) >= WakeRetryFinalClampMin {
					nextAt = *evt.RetryDeadlineAt
				} else {
					return m.finalizeCapacityExhausted(ctx, *evt, sched, finishedAt, ranAt, nextAttempt, errText)
				}
			}
		}
		updated, uErr := m.store.UpdateWaitingScheduledEventRetry(ctx, evt.ID, nextAttempt, nextAt, brokerID, errText)
		if uErr != nil {
			m.logger.Warn("scheduler: failed to update waiting event retry metadata",
				"event_id", evt.ID, "error", uErr)
			return durablequeue.Result{Err: errors.New("scheduler: update waiting event retry failed")}
		}
		if !updated {
			return durablequeue.Result{Done: true}
		}
		return durablequeue.Result{RetryAt: nextAt}

	case hubfire.FireStatusSkipped:
		if out.Detached {
			return durablequeue.Result{Done: true}
		}
		_, cErr := m.store.CompleteWaitingScheduledEvent(
			ctx, evt.ID, store.ScheduledEventSkipped, finishedAt, "", out.Error, evt.ScheduleID, ranAt,
		)
		if cErr != nil {
			m.logger.Warn("scheduler: failed to mark waiting event skipped",
				"event_id", evt.ID, "error", cErr)
			return durablequeue.Result{Err: errors.New("scheduler: mark waiting event skipped failed")}
		}
		return durablequeue.Result{Done: true}

	default:
		if out.Detached {
			return durablequeue.Result{Done: true}
		}
		// Non-capacity failure or refusal: finalize immediately without
		// triggering capacity-exhaustion notifications.
		_, cErr := m.store.CompleteWaitingScheduledEvent(
			ctx, evt.ID, store.ScheduledEventFailed, finishedAt, "", out.Error, evt.ScheduleID, ranAt,
		)
		if cErr != nil {
			m.logger.Warn("scheduler: failed to mark waiting event failed",
				"event_id", evt.ID, "error", cErr)
			return durablequeue.Result{Err: errors.New("scheduler: mark waiting event failed failed")}
		}
		return durablequeue.Result{Done: true}
	}
}

func (m *WakeRetryManager) finalizeCapacityExhausted(
	ctx context.Context,
	evt store.ScheduledEvent,
	sched *store.Schedule,
	now time.Time,
	ranAt time.Time,
	retries int,
	lastErr string,
) durablequeue.Result {
	errMsg := fmt.Sprintf("scheduled wake failed after %d retries over 30m", retries)
	if lastErr != "" {
		errMsg = fmt.Sprintf("scheduled wake failed after %d retries over 30m: %s", retries, lastErr)
	}
	updated, err := m.store.CompleteWaitingScheduledEvent(
		ctx,
		evt.ID,
		store.ScheduledEventFailed,
		now,
		store.ScheduledEventFailureReasonBrokerCapacity,
		errMsg,
		evt.ScheduleID,
		ranAt,
	)
	if err != nil {
		m.logger.Warn("scheduler: failed to finalize capacity-exhausted waiting event",
			"event_id", evt.ID, "error", err)
		return durablequeue.Result{Err: errors.New("scheduler: finalize exhausted waiting event failed")}
	}
	if updated {
		evt.Status = store.ScheduledEventFailed
		evt.FiredAt = &now
		evt.RetryCount = retries
		evt.FailureReason = store.ScheduledEventFailureReasonBrokerCapacity
		evt.Error = errMsg
		evt.NextRetryAt = nil
		evt.WaitingBrokerID = ""
		m.invokeExhaustedHook(ctx, evt, sched, store.ScheduledEventFailureReasonBrokerCapacity)
	}
	return durablequeue.Result{Done: true}
}

func (m *WakeRetryManager) onDrop(ctx context.Context, dropped []durablequeue.Item, reason string) {
	now := m.now().UTC().Truncate(time.Microsecond)
	for _, it := range dropped {
		eventID, ok := strings.CutPrefix(it.DedupKey, WakeRetryDedupPrefix)
		if !ok || eventID == "" {
			continue
		}
		evt, gErr := m.store.GetScheduledEvent(ctx, eventID)
		if gErr != nil {
			if !errors.Is(gErr, store.ErrNotFound) && !errors.Is(gErr, store.ErrInvalidInput) {
				m.logger.Warn("scheduler: failed to load dropped waiting event",
					"event_id", eventID, "reason", reason, "error", gErr)
			}
			continue
		}
		if evt.Status != store.ScheduledEventWaiting {
			continue
		}
		ranAt := evt.FireAt
		if evt.FiredAt != nil {
			ranAt = *evt.FiredAt
		}
		updated, err := m.store.CompleteWaitingScheduledEvent(
			ctx,
			eventID,
			store.ScheduledEventFailed,
			now,
			store.ScheduledEventFailureReasonBrokerCapacity,
			ErrWakeRetryDroppedByQueueLimits,
			evt.ScheduleID,
			ranAt,
		)
		if err != nil {
			m.logger.Warn("scheduler: failed to mark dropped waiting event failed",
				"event_id", eventID, "reason", reason, "error", err)
			continue
		}
		if !updated {
			continue
		}
		var sched *store.Schedule
		if evt.ScheduleID != "" {
			if loaded, sErr := m.store.GetSchedule(ctx, evt.ScheduleID); sErr == nil {
				sched = loaded
			}
		}
		evt.Status = store.ScheduledEventFailed
		evt.FiredAt = &now
		evt.FailureReason = store.ScheduledEventFailureReasonBrokerCapacity
		evt.Error = ErrWakeRetryDroppedByQueueLimits
		evt.NextRetryAt = nil
		evt.WaitingBrokerID = ""
		m.invokeExhaustedHook(ctx, *evt, sched, store.ScheduledEventFailureReasonBrokerCapacity)
	}
}

// SupersedeForSchedule expires any still-waiting events for sched when a new
// recurring occurrence materializes and invokes the capacity-exhausted hook
// for each superseded event.
func (m *WakeRetryManager) SupersedeForSchedule(ctx context.Context, sched store.Schedule, now time.Time) {
	if m == nil || m.store == nil || sched.ID == "" {
		return
	}
	superseded, err := m.store.SupersedeWaitingScheduledEvents(ctx, sched.ID, now, ErrWakeRetrySuperseded)
	if err != nil {
		m.logger.Warn("scheduler: failed to supersede waiting scheduled events",
			"schedule_id", sched.ID, "error", err)
		return
	}
	for _, ev := range superseded {
		m.invokeExhaustedHook(ctx, ev, &sched, store.ScheduledEventFailureReasonSuperseded)
	}
}

func (m *WakeRetryManager) invokeExhaustedHook(ctx context.Context, evt store.ScheduledEvent, sched *store.Schedule, failureReason string) {
	if m.onCapacityExhausted == nil {
		return
	}
	m.onCapacityExhausted(ctx, evt, sched, failureReason)
}

// NudgeForBroker schedules a best-effort, non-blocking, per-broker debounced
// nudge of waiting scheduled wake retries targeting brokerID. Leading-edge
// calls fire immediately; any calls arriving during the debounce window
// coalesce into one trailing-edge follow-up nudge when the window expires so
// a wake that parks between two rapid releases is not stranded until backoff.
func (m *WakeRetryManager) NudgeForBroker(ctx context.Context, brokerID string) {
	if m == nil || m.store == nil || m.queue == nil || brokerID == "" {
		return
	}
	if _, ok := m.queue.(durablequeue.Nudger); !ok {
		return
	}
	now := m.now().UTC()
	m.nudgeMu.Lock()
	if m.nudgeStopCtx.Err() != nil {
		m.nudgeMu.Unlock()
		return
	}
	if last, ok := m.lastNudgeAt[brokerID]; ok {
		elapsed := now.Sub(last)
		if elapsed < m.nudgeDebounce {
			if !m.nudgeTrailing[brokerID] {
				m.nudgeTrailing[brokerID] = true
				wait := m.nudgeDebounce - elapsed
				if wait <= 0 {
					wait = m.nudgeDebounce
				}
				m.nudgeWG.Add(1)
				m.nudgeMu.Unlock()
				go func() {
					defer m.nudgeWG.Done()
					timer := time.NewTimer(wait)
					defer timer.Stop()
					select {
					case <-m.nudgeStopCtx.Done():
						m.nudgeMu.Lock()
						delete(m.nudgeTrailing, brokerID)
						m.nudgeMu.Unlock()
						return
					case <-timer.C:
					}
					m.nudgeMu.Lock()
					delete(m.nudgeTrailing, brokerID)
					if m.nudgeStopCtx.Err() != nil {
						m.nudgeMu.Unlock()
						return
					}
					m.lastNudgeAt[brokerID] = m.now().UTC()
					m.nudgeMu.Unlock()
					m.runNudge(brokerID)
				}()
				return
			}
			m.nudgeMu.Unlock()
			return
		}
	}
	m.lastNudgeAt[brokerID] = now
	m.nudgeWG.Add(1)
	m.nudgeMu.Unlock()

	go func() {
		defer m.nudgeWG.Done()
		m.runNudge(brokerID)
	}()
}

func (m *WakeRetryManager) runNudge(brokerID string) {
	nudgeCtx, cancel := context.WithTimeout(m.nudgeStopCtx, WakeRetryNudgeTimeout)
	defer cancel()
	if _, err := m.NudgeForBrokerSync(nudgeCtx, brokerID); err != nil && !errors.Is(err, context.Canceled) {
		m.logger.Debug("scheduler: broker slot-freed wake retry nudge failed",
			"broker_id", brokerID, "error", err)
	}
}

// NudgeForBrokerSync synchronously queries waiting scheduled events for
// brokerID and nudges their durable queue items for immediate claiming.
func (m *WakeRetryManager) NudgeForBrokerSync(ctx context.Context, brokerID string) (int, error) {
	if m == nil || m.store == nil || m.queue == nil || brokerID == "" {
		return 0, nil
	}
	nudger, ok := m.queue.(durablequeue.Nudger)
	if !ok {
		return 0, nil
	}
	ids, err := m.store.ListWaitingScheduledEventsByBroker(ctx, brokerID, WakeRetryNudgeBatchLimit)
	if err != nil {
		return 0, err
	}
	if len(ids) == 0 {
		return 0, nil
	}
	keys := make([]string, 0, len(ids))
	for _, id := range ids {
		keys = append(keys, WakeRetryDedupPrefix+id)
	}
	return nudger.Nudge(ctx, WakeRetryQueueKind, keys)
}
