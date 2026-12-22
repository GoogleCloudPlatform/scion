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
	"net/http"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// Auto-wake on new work (ptone/scion#7826, design §5): an agent the hub
// itself suspended (suspend_reason idle or stalled) is resumed when new
// work arrives for it, with no --wake from the sender. The sender needs
// only the authorization to deliver to the agent: the lifecycle permission
// an explicit wake needs (wakeResumeDenial) is not asked for, because the
// hub took the agent down and bringing it back is the hub's job. A held
// agent is never woken. Gated by the lifecycle.idle_suspend experiment.
//
// Paths whose sender waits for the outcome (a user or agent direct
// message, the web chat primary, a scheduled message fire) wake
// synchronously through wakeAgentForDM, exactly as an explicit wake does.
// Paths with tight budgets or a shared loop (agent mention fan-out, web
// chat secondaries, notification delivery) queue the item here: a tracked
// background goroutine resumes the agent once, through the same
// wakeAgentForDM, and then runs every item queued for it.

// autoWakeMode classifies a target for a sender that delivers right after
// the wake and needs a running agent (the direct-message and scheduled
// paths; autoWakeModeOf).
type autoWakeMode int

const (
	// autoWakeNone: not an auto-wake target; today's behaviour applies.
	autoWakeNone autoWakeMode = iota
	// autoWakeResume: the hub suspended it (shouldAutoWake); resume it,
	// then deliver.
	autoWakeResume
	// autoWakeAwait: a wake of an agent the hub suspended is already in
	// flight (phase starting, reason idle or stalled kept through starting);
	// wait for it, then deliver. Nothing is started, so the sender needs
	// only its delivery authorization.
	autoWakeAwait
)

// isHubAutoSuspending reports whether agent has an in-flight hub auto-suspend
// (either an active idle-suspend claim on the store row or an in-flight
// auto-suspend tracked on this replica) and is not deleted, deleting, or
// reincarnating. Plain user/creator stops and suspends return false.
func (s *Server) isHubAutoSuspending(agent *store.Agent) bool {
	if agent == nil || !agent.DeletedAt.IsZero() || agent.DeletionHoldsRow(time.Now()) || reincarnationInFlight(agent) {
		return false
	}
	if agent.IdleSuspendClaimActive {
		return true
	}
	return s != nil && s.autoSuspending.isActive(agent.ID)
}

// autoWakeModeOf classifies agent as read by a synchronous sender (see
// autoWakeMode). It requires the lifecycle.idle_suspend experiment and a
// suspend reason that auto-wakes; holds are checked by the callers. A
// starting agent whose reason is user (a resume of a user-suspended agent)
// or none is autoWakeNone. An error row never carries a reason (any phase
// write other than suspended or starting clears it), so the effective
// resting phase need not be consulted. Both non-none modes go through
// wakeOrAwaitStart, which resumes a suspended target and waits on a
// starting one.
func (s *Server) autoWakeModeOf(agent *store.Agent) autoWakeMode {
	if agent == nil {
		return autoWakeNone
	}
	if s.isHubAutoSuspending(agent) {
		if !s.experimentEnabled(experiments.IdleSuspend) {
			return autoWakeNone
		}
		return autoWakeAwait
	}
	if !state.SuspendReason(agent.SuspendReason).AutoWakes() {
		return autoWakeNone
	}
	var mode autoWakeMode
	switch state.Phase(agent.Phase) {
	case state.PhaseSuspended:
		mode = autoWakeResume
	case state.PhaseStarting:
		mode = autoWakeAwait
	default:
		return autoWakeNone
	}
	if !s.experimentEnabled(experiments.IdleSuspend) {
		return autoWakeNone
	}
	return mode
}

// shouldAutoWake reports whether new work for agent resumes it without an
// explicit wake: the lifecycle.idle_suspend experiment is on, the agent is
// suspended, and the hub suspended it (state.SuspendReason.AutoWakes). A
// row with no suspend reason (suspended by a user, by a hold, or before
// reasons were recorded) never auto-wakes.
func (s *Server) shouldAutoWake(agent *store.Agent) bool {
	return s.autoWakeModeOf(agent) == autoWakeResume
}

// shouldQueueAutoWake reports whether a background-queued delivery path
// (mention fan-out, web chat secondaries, notifications) should queue behind
// runAutoWake: either the agent is already hub-suspended (shouldAutoWake), or
// a hub auto-suspend is actively stopping its container. Unlike a starting
// target (whose container is coming up and accepts broker-buffered messages),
// an auto-suspending target must settle and resume before dispatch.
func (s *Server) shouldQueueAutoWake(agent *store.Agent) bool {
	if s.shouldAutoWake(agent) {
		return true
	}
	return s.isHubAutoSuspending(agent) && s.experimentEnabled(experiments.IdleSuspend)
}

// errWakeStillInitializing is returned by syncWakeForDM when the target was
// resumed (or an in-flight start was awaited) and waitForAgentReady timed out
// while the agent was still initializing. Callers with a persisted message row
// should hold the row with hold_kind=ready (and return errHeldAfterAutoWake
// from withSyncAutoWakeHook) rather than dispatching into broker memory.
var errWakeStillInitializing = errors.New("agent resumed but is still initializing")

// syncWakeForDM handles mid-dispatch wake recovery on synchronous DM paths
// when either markAgentForDispatch observes an in-flight auto-suspend /
// phase change or DispatchAgentMessage fails with a container-not-running
// error. It re-reads the target from the store, enforces hold and
// authorization checks, waits for any in-flight hub auto-suspend to settle,
// and wakes the target when either auto-wake applies or allowExplicitWake is
// true with lifecycle permission.
//
// When the target is still running and not auto-suspending (so no wake
// recovery applies), it returns errNoWakeRecovery so the caller either
// retries once (from markAgentForDispatch) or preserves the original broker
// error without retrying.
func (s *Server) syncWakeForDM(wakeCtx context.Context, agent *store.Agent, allowExplicitWake bool, senderIdentity Identity) error {
	if agent == nil {
		return errNoWakeRecovery
	}
	if s != nil && s.store != nil {
		if fresh, err := s.store.GetAgent(wakeCtx, agent.ID); err == nil && fresh != nil {
			*agent = *fresh
		}
	}
	if dmErr := s.heldTargetRefusal(wakeCtx, agent); dmErr != nil {
		return &errAutoWakeRefused{dmErr: dmErr}
	}
	if s.autoWakeModeOf(agent) != autoWakeNone {
		stillInit, dmErr, awaitErr := s.wakeOrAwaitStart(wakeCtx, agent)
		if dmErr != nil {
			return &errAutoWakeRefused{dmErr: dmErr}
		}
		if awaitErr != nil {
			return &errAutoWakeRefused{dmErr: startInProgressDMError(agent, awaitErr), awaitErr: awaitErr}
		}
		if stillInit {
			return errWakeStillInitializing
		}
		return nil
	}
	suspendingOrSuspended := s.isHubAutoSuspending(agent) ||
		state.Phase(store.EffectiveRestingPhase(agent)) == state.PhaseSuspended
	if allowExplicitWake && suspendingOrSuspended {
		if denial := s.wakeResumeDenial(wakeCtx, senderIdentity, agent); denial != nil {
			return &errAutoWakeRefused{dmErr: denial}
		}
		wakeRes, wakeErr := s.wakeAgentForDMAuthorized(wakeCtx, agent, s.explicitWakeAuthorize(wakeCtx, senderIdentity))
		if wakeErr != nil {
			return &errAutoWakeRefused{dmErr: wakeErr}
		}
		stillInit := wakeRes != nil && wakeRes.StillInitializing
		if wakeRes != nil && wakeRes.Outcome == WakeDeferred {
			var awaitErr error
			stillInit, awaitErr = s.awaitStartInProgress(wakeCtx, agent)
			if awaitErr != nil {
				return &errAutoWakeRefused{dmErr: startInProgressDMError(agent, awaitErr), awaitErr: awaitErr}
			}
		}
		if stillInit {
			return errWakeStillInitializing
		}
		return nil
	}
	if dmErr := s.validateAgentDeliverable(agent); dmErr != nil {
		return &errAutoWakeRefused{dmErr: dmErr}
	}
	return errNoWakeRecovery
}

// agentHeldOrUnknown reports whether agentID is held, or its hold could not
// be read; either way it must not be auto-woken.
func (s *Server) agentHeldOrUnknown(ctx context.Context, agentID string) bool {
	held, err := s.agentHeld(ctx, agentID)
	return held || err != nil
}

// autoWakeBudget bounds one background auto-wake: the resume dispatch and
// the readiness wait, or the wait on a start already in progress. It
// matches the web chat wake's resume budget.
//
// It is a variable only as a test seam. Tests that change it must not use
// t.Parallel and must restore the original value (t.Cleanup).
var autoWakeBudget = chatWakeResumeBudget

// autoWakeStopGrace bounds how long hub shutdown waits for background
// auto-wakes in flight before it cancels them.
const autoWakeStopGrace = 5 * time.Second

// autoWakeItem is one piece of work queued behind a background auto-wake.
type autoWakeItem struct {
	// key, when set, coalesces items: an item whose key is already queued
	// for the same wake is dropped (for example one drain of parked
	// notifications covers every notification that asked for it).
	key string
	// cause describes why the agent is being woken, for the RESUMED
	// notification (ptone/scion#11244).
	cause WakeResumeCause
	// deliver runs once the agent is woken, with the agent as re-read after
	// the wake. stillInitializing is true when waitForAgentReady timed out
	// while the agent was still initializing; items backed by a persisted
	// store.Message should hold it with hold_kind=ready rather than
	// dispatching into broker memory.
	deliver func(ctx context.Context, woken *store.Agent, stillInitializing bool)
	// fail runs when the agent could not be woken; dmErr says why.
	fail func(ctx context.Context, dmErr *AgentDMError)
}

// autoWakeRun is the background wake of one agent and the items waiting
// for it.
type autoWakeRun struct {
	items []autoWakeItem
}

// autoWakeRuns holds the background wakes in flight, one per agent, so
// concurrent items for one agent share a single resume, as well as a
// refcounted set of synchronous wake-with-message deliveries in flight and
// per-agent retry backoff state for failing notification auto-wakes.
type autoWakeRuns struct {
	mu             sync.Mutex
	runs           map[string]*autoWakeRun
	syncDeliveries map[string]int
	notifBackoff   map[string]*notifAutoWakeBackoffState
	now            func() time.Time // clock for backoff scheduling; nil uses time.Now
}

// notifAutoWakeFailureThreshold is the number of consecutive failed
// notification auto-wake attempts before the failure streak is surfaced
// (once per streak) at WARN and as a notice to the subscriber agent's creator.
const notifAutoWakeFailureThreshold = 3

// maxNotifAutoWakeBackoffEntries bounds the in-memory per-agent notification
// auto-wake backoff map so churn over expired or deleted agents cannot grow
// memory unboundedly.
const maxNotifAutoWakeBackoffEntries = 4096

// notifAutoWakeBackoffState tracks consecutive notification auto-wake failures
// for one suspended subscriber agent.
type notifAutoWakeBackoffState struct {
	failures    int
	firstFailed time.Time
	lastFailed  time.Time
	nextRetryAt time.Time
	surfaced    bool
}

// clock returns the current time for auto-wake backoff scheduling.
func (r *autoWakeRuns) clock() time.Time {
	if r != nil && r.now != nil {
		return r.now()
	}
	return time.Now()
}

// beginWakeDelivery marks an in-process synchronous wake-with-message flow as
// active for agentID so NotificationDispatcher suppresses stale IDLE notices
// emitted between StartClaimWake release (wake_dm.go) and waking-message
// persistence/dispatch (ptone/scion#11238). The returned function is idempotent
// and must be called (typically via defer) once delivery/persistence finishes
// or the wake aborts.
func (s *Server) beginWakeDelivery(agentID string) func() {
	if s == nil || agentID == "" {
		return func() {}
	}
	s.autoWakes.mu.Lock()
	if s.autoWakes.syncDeliveries == nil {
		s.autoWakes.syncDeliveries = make(map[string]int)
	}
	s.autoWakes.syncDeliveries[agentID]++
	s.autoWakes.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			s.autoWakes.mu.Lock()
			if n := s.autoWakes.syncDeliveries[agentID]; n <= 1 {
				delete(s.autoWakes.syncDeliveries, agentID)
			} else {
				s.autoWakes.syncDeliveries[agentID] = n - 1
			}
			s.autoWakes.mu.Unlock()
		})
	}
}

// hasActiveAutoWake reports whether a background auto-wake run or synchronous
// wake-with-message delivery is currently in flight for agentID.
func (s *Server) hasActiveAutoWake(agentID string) bool {
	if s == nil || agentID == "" {
		return false
	}
	s.autoWakes.mu.Lock()
	defer s.autoWakes.mu.Unlock()
	if _, ok := s.autoWakes.runs[agentID]; ok {
		return true
	}
	return s.autoWakes.syncDeliveries[agentID] > 0
}

// queueAutoWake queues item behind a background wake of agent, starting
// the wake unless one is already in flight for it. Every queued item runs:
// deliver after the wake succeeds, fail if it does not. It returns false,
// and runs nothing, when the hub is shutting down and the wake cannot
// start; the caller then keeps its item as it would without auto-wake.
func (s *Server) queueAutoWake(agent *store.Agent, item autoWakeItem) bool {
	s.autoWakes.mu.Lock()
	defer s.autoWakes.mu.Unlock()
	if run, ok := s.autoWakes.runs[agent.ID]; ok {
		run.add(item)
		return true
	}
	run := &autoWakeRun{}
	run.add(item)
	target := *agent
	// Started under s.autoWakes.mu, so an item queued meanwhile cannot be
	// added to a run that never starts.
	if !s.autoWakeWork.goTracked(func(ctx context.Context) { s.runAutoWake(ctx, &target, run) }) {
		return false
	}
	if s.autoWakes.runs == nil {
		s.autoWakes.runs = make(map[string]*autoWakeRun)
	}
	s.autoWakes.runs[agent.ID] = run
	return true
}

// add appends item unless an item with the same non-empty key is queued.
// The caller holds autoWakeRuns.mu.
func (r *autoWakeRun) add(item autoWakeItem) {
	if item.key != "" {
		for _, it := range r.items {
			if it.key == item.key {
				return
			}
		}
	}
	r.items = append(r.items, item)
}

// runAutoWake wakes agent once and then runs run's items, including any
// queued while they run, until none is left; the run then ends and a later
// item starts a new one (which finds the agent running).
func (s *Server) runAutoWake(ctx context.Context, agent *store.Agent, run *autoWakeRun) {
	s.autoWakes.mu.Lock()
	var wakeCause WakeResumeCause
	if len(run.items) > 0 {
		wakeCause = run.items[0].cause
	}
	s.autoWakes.mu.Unlock()
	woken, stillInit, dmErr := s.autoWakeAgent(withWakeResumeCause(ctx, wakeCause), agent)
	if dmErr == nil {
		s.resetNotifAutoWakeBackoff(agent.ID)
	} else {
		s.messageLog.Warn("auto-wake: agent not woken; queued work is left as it would be without a wake",
			"agent_id", agent.ID, "code", dmErr.Code, "error", dmErr.Message)
	}
	for {
		s.autoWakes.mu.Lock()
		items := run.items
		run.items = nil
		if len(items) == 0 {
			delete(s.autoWakes.runs, agent.ID)
			s.autoWakes.mu.Unlock()
			return
		}
		s.autoWakes.mu.Unlock()
		for _, it := range items {
			if dmErr != nil {
				if it.fail != nil {
					it.fail(ctx, dmErr)
				}
				continue
			}
			if it.deliver != nil {
				it.deliver(ctx, woken, stillInit)
			}
		}
	}
}

// autoWakeAgent resumes agent for queued work and returns it as re-read
// once ready (or still initializing at wakeReadyTimeout). It re-reads the
// agent first: a target held, deleted, or suspended by a user since the work
// was queued is not woken; one already running needs nothing. A start already
// in progress (the row reads starting, or WakeDeferred) is waited for, as a
// scheduled wake does.
func (s *Server) autoWakeAgent(ctx context.Context, agent *store.Agent) (*store.Agent, bool, *AgentDMError) {
	readCtx, cancelRead := context.WithTimeout(ctx, autoWakeBudget)
	current, err := s.store.GetAgent(readCtx, agent.ID)
	cancelRead()
	if err != nil || current == nil {
		return nil, false, &AgentDMError{Code: ErrCodeAgentNotRunning, Message: "agent could not be read for auto-wake", HTTPStatus: http.StatusConflict}
	}
	if s.isHubAutoSuspending(current) || (current.IdleSuspendClaimUntil != nil && !deletionActive(current) && !reincarnationInFlight(current)) {
		if err := s.waitForHubAutoSuspendToSettle(ctx, current); err != nil {
			return nil, false, startInProgressDMError(current, err)
		}
	}
	ctx, cancel := context.WithTimeout(ctx, autoWakeBudget)
	defer cancel()
	if dmErr := s.heldTargetRefusal(ctx, current); dmErr != nil {
		return nil, false, dmErr
	}
	// The same classification as the sync paths decides, so an error row
	// that remembers a suspended resume (wakeAgentForDM acts on the
	// effective resting phase) is never resumed here: a failed resume
	// clears the reason, and that agent is not auto-woken again. A running
	// target needs nothing; a starting one is only waited on.
	switch state.Phase(current.Phase) {
	case state.PhaseRunning:
		return current, false, nil
	case state.PhaseStarting:
	default:
		if s.autoWakeModeOf(current) == autoWakeNone {
			return nil, false, s.validateAgentDeliverable(current)
		}
	}

	// A target another start is already bringing up (phase starting, or a
	// held start claim) is waited for, then delivered to (wakeOrAwaitStart).
	stillInit, dmErr, awaitErr := s.wakeOrAwaitStart(ctx, current)
	if dmErr != nil {
		return nil, false, dmErr
	}
	if awaitErr != nil {
		return nil, false, startInProgressDMError(current, awaitErr)
	}
	fresh, err := s.store.GetAgent(ctx, current.ID)
	if err != nil || fresh == nil {
		// The wake succeeded; deliver on the row the wake updated.
		return current, stillInit, nil
	}
	return fresh, stillInit, nil
}

// stopAutoWakes refuses new background auto-wakes and waits, up to
// autoWakeStopGrace, for those in flight; any still running is cancelled.
func (s *Server) stopAutoWakes(ctx context.Context) {
	if n := s.autoWakeWork.stop(ctx, autoWakeStopGrace); n > 0 {
		s.agentLifecycleLog.Warn("Auto-wakes still running after the shutdown grace; cancelled them",
			"running", n, "grace", autoWakeStopGrace)
	}
}

// chatSecondaryAutoWakeItem is the work queued behind the background wake of
// a web chat secondary (an @mentioned agent): once it is ready, dispatch its
// stored copy messageID (non-interrupt, as for any secondary) and settle the
// attachment addressee; a failed dispatch or wake marks the copy failed.
func (s *Server) chatSecondaryAutoWakeItem(messageID, addressee, content string, msg *messages.StructuredMessage) autoWakeItem {
	return s.chatSecondaryAutoWakeItemWithLog(messageID, addressee, content, msg, nil)
}

func (s *Server) chatSecondaryAutoWakeItemWithLog(messageID, addressee, content string, msg *messages.StructuredMessage, recordLog *slog.Logger) autoWakeItem {
	cause := WakeResumeCause{MessageID: messageID}
	if msg != nil {
		cause.Sender = msg.Sender
	}
	return autoWakeItem{
		cause: cause,
		deliver: func(ctx context.Context, woken *store.Agent, stillInitializing bool) {
			var err error
			var held bool
			if stillInitializing && messageID != "" {
				dctx, cancel := context.WithTimeout(withDispatchMessageID(ctx, messageID), chatWakeDeliveryBudget)
				held, err = s.holdMessageAwaitingReady(dctx, woken, messageID, nil)
				cancel()
			}
			if !held && err == nil {
				if dispatcher := s.GetDispatcher(); dispatcher == nil {
					err = errors.New("dispatch not available")
				} else {
					dctx, cancel := context.WithTimeout(withDispatchMessageID(ctx, messageID), chatWakeDeliveryBudget)
					_, err = s.holdOrDispatch(dctx, woken, messageID, nil, func() error {
						return dispatchWithBrokerRetry(dctx, s.deliveryMarker(), recordLog, dispatcher, woken, content, false, msg)
					})
					cancel()
				}
			}
			// The settle writes run on a short detached context, so a wake
			// cut short at shutdown still records its outcome.
			fctx, fcancel := finalizationContext(ctx)
			defer fcancel()
			s.finishAttachmentAddressee(fctx, addressee, err)
			if err != nil {
				s.messageLog.Error("Failed to dispatch mention after auto-wake", "slug", woken.Slug, "error", err)
				_ = s.markFailed(fctx, messageID, err.Error())
			}
		},
		fail: func(ctx context.Context, dmErr *AgentDMError) {
			fctx, fcancel := finalizationContext(ctx)
			defer fcancel()
			err := fmt.Errorf("auto-wake failed: %s", dmErr.Message)
			s.finishAttachmentAddressee(fctx, addressee, err)
			_ = s.markFailed(fctx, messageID, err.Error())
		},
	}
}

// autoWakeNotificationSubscriber queues a background wake of subscriber, a
// suspended agent with a parked notification, when the hub suspended it
// (shouldAutoWake) and it is not held. After the wake the parked
// notifications of agents on its broker are drained
// (drainUndispatchedNotifications), which delivers them now that it is
// running; one drain per wake covers every notification that asked. If the
// wake fails they stay parked, as without auto-wake, and the sweep retries
// with bounded exponential backoff (autoWakeParkedNotificationSubscribers),
// surfacing repeated failures once per threshold. It reports whether a wake
// was queued.
func (s *Server) autoWakeNotificationSubscriber(subscriber *store.Agent) bool {
	if !s.shouldQueueAutoWake(subscriber) {
		return false
	}
	subSnapshot := *subscriber
	return s.queueAutoWake(subscriber, autoWakeItem{
		key:   "notifications",
		cause: WakeResumeCause{Kind: "a parked notification"},
		deliver: func(ctx context.Context, woken *store.Agent, _ bool) {
			s.resetNotifAutoWakeBackoff(woken.ID)
			s.drainUndispatchedNotifications(ctx, woken.RuntimeBrokerID)
		},
		fail: func(ctx context.Context, dmErr *AgentDMError) {
			s.handleNotifAutoWakeFailure(ctx, &subSnapshot, dmErr)
		},
	})
}

// canRetryNotifAutoWake reports whether the notification sweep may retry a
// background auto-wake for agentID at now.
func (s *Server) canRetryNotifAutoWake(agentID string, now time.Time) bool {
	s.autoWakes.mu.Lock()
	defer s.autoWakes.mu.Unlock()
	st, ok := s.autoWakes.notifBackoff[agentID]
	if !ok {
		return true
	}
	return !now.Before(st.nextRetryAt)
}

// resetNotifAutoWakeBackoff clears any recorded notification auto-wake failure
// backoff state for agentID after a successful wake.
func (s *Server) resetNotifAutoWakeBackoff(agentID string) {
	if s == nil || agentID == "" {
		return
	}
	s.autoWakes.mu.Lock()
	delete(s.autoWakes.notifBackoff, agentID)
	s.autoWakes.mu.Unlock()
}

// pruneNotifAutoWakeBackoff drops backoff entries for agents that no longer
// have parked auto-wake notifications (for example after recovery, expiry,
// deletion, or a hold).
func (s *Server) pruneNotifAutoWakeBackoff(parked []store.Agent) {
	s.autoWakes.mu.Lock()
	defer s.autoWakes.mu.Unlock()
	if len(s.autoWakes.notifBackoff) == 0 {
		return
	}
	if len(parked) == 0 {
		clear(s.autoWakes.notifBackoff)
		return
	}
	active := make(map[string]struct{}, len(parked))
	for i := range parked {
		active[parked[i].ID] = struct{}{}
	}
	for id := range s.autoWakes.notifBackoff {
		if _, ok := active[id]; !ok {
			delete(s.autoWakes.notifBackoff, id)
		}
	}
}

// recordNotifAutoWakeFailure records one failed notification auto-wake attempt
// for agentID, advancing its exponential backoff (store.NotificationRetryBackoff,
// capped at store.NotificationRetryBackoffMax). It returns the consecutive
// failure count, when the streak started, the next retry delay, and whether
// this failure crossed notifAutoWakeFailureThreshold for the first time in the
// current streak.
func (s *Server) recordNotifAutoWakeFailure(agentID string) (failures int, firstFailed time.Time, retryIn time.Duration, shouldSurface bool) {
	now := s.autoWakes.clock()
	s.autoWakes.mu.Lock()
	defer s.autoWakes.mu.Unlock()
	if s.autoWakes.notifBackoff == nil {
		s.autoWakes.notifBackoff = make(map[string]*notifAutoWakeBackoffState)
	}
	st, ok := s.autoWakes.notifBackoff[agentID]
	if !ok {
		if len(s.autoWakes.notifBackoff) >= maxNotifAutoWakeBackoffEntries {
			var oldestID string
			var oldestTime time.Time
			for id, entry := range s.autoWakes.notifBackoff {
				if oldestID == "" || entry.lastFailed.Before(oldestTime) {
					oldestID = id
					oldestTime = entry.lastFailed
				}
			}
			if oldestID != "" {
				delete(s.autoWakes.notifBackoff, oldestID)
			}
		}
		st = &notifAutoWakeBackoffState{firstFailed: now}
		s.autoWakes.notifBackoff[agentID] = st
	}
	st.failures++
	st.lastFailed = now
	retryIn = store.NotificationRetryBackoff(st.failures)
	st.nextRetryAt = now.Add(retryIn)
	if !st.surfaced && st.failures >= notifAutoWakeFailureThreshold {
		st.surfaced = true
		shouldSurface = true
	}
	return st.failures, st.firstFailed, retryIn, shouldSurface
}

// handleNotifAutoWakeFailure updates the per-agent retry backoff and surfaces
// repeated failures once per failure streak (structured WARN log plus a creator
// notice via NotificationDispatcher). Non-threshold failures log at Debug so
// repeated sweeps cannot flood logs.
func (s *Server) handleNotifAutoWakeFailure(ctx context.Context, subscriber *store.Agent, dmErr *AgentDMError) {
	if s == nil || subscriber == nil {
		return
	}
	failures, firstFailed, retryIn, shouldSurface := s.recordNotifAutoWakeFailure(subscriber.ID)
	var code, reason string
	if dmErr != nil {
		code = dmErr.Code
		reason = sanitizeFailureReason(dmErr.Message)
	}
	if !shouldSurface {
		s.agentLifecycleLog.Debug("auto-wake: notifications stay parked; the subscriber could not be woken",
			"agent_id", subscriber.ID,
			"agent_slug", subscriber.Slug,
			"consecutive_failures", failures,
			"retry_in", retryIn,
			"code", code,
			"error", reason,
		)
		return
	}
	s.agentLifecycleLog.Warn("auto-wake: repeated failures waking suspended notification subscriber; backing off retries",
		"agent_id", subscriber.ID,
		"agent_slug", subscriber.Slug,
		"consecutive_failures", failures,
		"first_failed_at", firstFailed.UTC().Truncate(time.Second).Format(time.RFC3339),
		"retry_in", retryIn,
		"code", code,
		"error", reason,
	)
	s.notifyRepeatedAutoWakeFailure(ctx, subscriber, failures, firstFailed, reason)
}

// notifyRepeatedAutoWakeFailure surfaces a repeated notification auto-wake
// failure to subscriber's creator (user or live agent in the same project) via
// NotificationDispatcher, using the existing creator-fallback mechanism.
func (s *Server) notifyRepeatedAutoWakeFailure(ctx context.Context, subscriber *store.Agent, consecutiveFailures int, firstFailedAt time.Time, sanitizedReason string) {
	if s == nil || subscriber == nil || subscriber.ID == "" || subscriber.CreatedBy == "" || subscriber.CreatedBy == subscriber.ID {
		return
	}
	s.mu.RLock()
	nd := s.notificationDispatcher
	s.mu.RUnlock()
	if nd == nil {
		return
	}
	dctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	msg := formatRepeatedAutoWakeFailureMessage(subscriber, consecutiveFailures, firstFailedAt, sanitizedReason)
	nd.dispatchRepeatedAutoWakeFailure(dctx, subscriber, msg)
}

// autoWakeParkedNotificationSubscribers is the notification sweep's
// auto-wake step: with lifecycle.idle_suspend on, every unheld agent the hub
// suspended (suspend_reason idle or stalled) that has a parked notification
// gets a background wake (autoWakeNotificationSubscriber), subject to
// per-agent exponential backoff after failed wake attempts.
func (s *Server) autoWakeParkedNotificationSubscribers(ctx context.Context) {
	if !s.experimentEnabled(experiments.IdleSuspend) {
		return
	}
	// One batch read selects the candidates; each queued wake re-reads its
	// agent before acting (autoWakeAgent), so the decision to resume is
	// still made on a fresh row.
	subscribers, err := s.store.ListParkedNotificationSubscribers(ctx, autoWakeSuspendReasons)
	if err != nil {
		s.agentLifecycleLog.Error("notification-dispatch-sweep: parked subscriber query failed", "error", err)
		return
	}
	now := s.autoWakes.clock()
	s.pruneNotifAutoWakeBackoff(subscribers)
	for i := range subscribers {
		if !s.canRetryNotifAutoWake(subscribers[i].ID, now) {
			continue
		}
		s.autoWakeNotificationSubscriber(&subscribers[i])
	}
}

// autoWakeSuspendReasons are the suspend reasons that auto-wake
// (state.SuspendReason.AutoWakes), for store queries.
var autoWakeSuspendReasons = []string{string(state.SuspendReasonIdle), string(state.SuspendReasonStalled)}

// convertHubSuspendToUser handles a user SUSPEND action on an agent that is
// already in phase=suspended, with no runtime broker action:
//   - suspend_reason in {idle, stalled}: converts suspend_reason to user in
//     place (even if the agent is held, so lifting the hold later does not
//     auto-wake it), preserving retained activity, expiring held messages, and
//     notifying third-party creators.
//   - suspend_reason == user: idempotent 200 OK no-op.
//   - suspend_reason == "": idempotent 200 OK; preserves "" if the agent is
//     held, or sets suspend_reason to user for an unheld legacy row.
//
// It returns 409 Conflict when a start claim, active idle-suspend claim, or
// in-process lifecycle op is held on the agent. It returns true when it
// handled the request (writing the response to w), or false when the caller
// should proceed with the normal running-only suspend path (for example when
// the agent is not suspended, is reincarnating, or a concurrent wake changed
// its phase before the CAS write).
func (s *Server) convertHubSuspendToUser(ctx context.Context, w http.ResponseWriter, agent *store.Agent) bool {
	if agent == nil || agent.Phase != string(state.PhaseSuspended) || reincarnationInFlight(agent) {
		return false
	}
	if agent.StartClaimID != "" || agent.IdleSuspendClaimActive || s.lifecycleOps.active(agent.ID) {
		writeError(w, http.StatusConflict, ErrCodeConflict,
			"Agent has a lifecycle operation in progress; retry once it settles.", nil)
		return true
	}

	writeOK := func(a *store.Agent) {
		respAgent := *a
		respAgent.AppliedConfig, respAgent.PendingConfig = s.redactAgentConfigsForResponse(
			a.AppliedConfig, a.PendingConfig, canViewAgentEnv(ctx, s, a))
		writeJSON(w, http.StatusOK, agentLifecycleResponse{Agent: &respAgent})
	}

	reason := state.SuspendReason(agent.SuspendReason)
	if reason == "" {
		held, holdErr := s.agentHeld(ctx, agent.ID)
		if holdErr != nil {
			writeErrorFromErr(w, holdErr, "")
			return true
		}
		if held {
			writeOK(agent)
			return true
		}
	} else if !reason.AutoWakes() {
		writeOK(agent)
		return true
	}

	// Converting an auto-waking hub suspend (idle/stalled) to a non-auto-waking
	// user suspend on a never-suspend agent requires the same human-only force
	// override and audit as suspending a running never-suspend agent.
	forced := false
	if reason.AutoWakes() {
		var overrideErr error
		ctx, forced, overrideErr = s.neverSuspendOverride(ctx, agent)
		if overrideErr != nil {
			writeNeverSuspendError(w, agent.ID, overrideErr)
			return true
		}
	}

	preActionPhase, preActionSuspendReason, preActionActivity := agent.Phase, agent.SuspendReason, agent.Activity
	targetReason := suspendReasonForCaller(ctx, agent.ID)
	err := s.store.UpdateAgentStatus(ctx, agent.ID, store.AgentStatusUpdate{
		Phase:            string(state.PhaseSuspended),
		SuspendReason:    string(targetReason),
		IfPhase:          string(state.PhaseSuspended),
		IfNoStartClaim:   true,
		IfAutoWakeReason: reason.AutoWakes(),
	})
	if errors.Is(err, store.ErrClaimPredicate) {
		writeError(w, http.StatusConflict, ErrCodeConflict,
			"Agent has a lifecycle operation in progress; retry once it settles.", nil)
		return true
	}
	if errors.Is(err, store.ErrPhaseMismatch) {
		if fresh, gerr := s.store.GetAgent(ctx, agent.ID); gerr == nil && fresh != nil {
			*agent = *fresh
			if agent.Phase == string(state.PhaseSuspended) && !reincarnationInFlight(agent) {
				if agent.StartClaimID != "" || agent.IdleSuspendClaimActive || s.lifecycleOps.active(agent.ID) {
					writeError(w, http.StatusConflict, ErrCodeConflict,
						"Agent has a lifecycle operation in progress; retry once it settles.", nil)
					return true
				}
				if state.SuspendReason(agent.SuspendReason) == targetReason {
					writeOK(agent)
					return true
				}
			}
		}
		return false
	}
	if err != nil {
		writeErrorFromErr(w, err, "")
		return true
	}
	if forced {
		s.emitForcedSuspendAudit(ctx, agent, preActionPhase, preActionActivity, string(state.PhaseSuspended))
	}
	s.syncAgentAfterStopRecord(ctx, agent, string(state.PhaseSuspended), string(targetReason))
	s.expireHeldMessagesForAgent(ctx, agent.ID, holdFailReasonAgentStopped)
	if isRealThirdPartyLifecycleTransition(preActionPhase, preActionSuspendReason, api.AgentActionSuspend) {
		s.notifyThirdPartyLifecycleAction(ctx, agent, api.AgentActionSuspend, lifecycleStopReasonFromContext(ctx))
	}
	s.events.PublishAgentStatus(withPriorAgentActivity(ctx, preActionActivity), agent)
	writeOK(agent)
	return true
}
