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
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/eventbus"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/sessionstall"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/messaging"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/util/logging"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel/attribute"
)

// NotificationDispatcher listens for agent status events, matches them against
// notification subscriptions, stores notification records, and dispatches
// messages to subscriber agents.
type NotificationDispatcher struct {
	store         store.Store
	events        EventPublisher
	getDispatcher func() AgentDispatcher // lazy getter; dispatcher may be set after startup
	log           *slog.Logger
	messageLog    *slog.Logger        // dedicated message audit logger (nil = disabled)
	brokerProxy   *MessageBrokerProxy // broker plugin proxy (nil = no broker, use ChannelRegistry)
	stopCh        chan struct{}
	stopOnce      sync.Once
	wg            sync.WaitGroup

	// channelRegistryFn returns the external notification channel registry
	// in use (nil fn or nil registry = disabled). The Server sets it so a
	// registry rebuilt from saved settings is used without restarting the
	// dispatcher (ptone/scion#3904).
	channelRegistryFn func() *ChannelRegistry

	// webChatStoreFn returns the WebChatStore in use (nil fn or nil store =
	// disabled). Used by createInboxMessage to stamp DM watermarks on the
	// non-broker / broker-fallback path (ptone/scion#9641).
	webChatStoreFn func() WebChatStore

	// autoWakeFn, when set, is offered each suspended subscriber whose
	// notification is parked. It reports whether it queued a background
	// wake (ptone/scion#7826); the notification stays parked either way
	// and is delivered by the drain that follows a successful wake. The
	// Server sets it (autoWakeNotificationSubscriber); nil = no auto-wake.
	autoWakeFn func(subscriber *store.Agent) bool

	// hasActiveAutoWakeFn, when set, reports whether a background auto-wake
	// run is currently in flight for agentID (either waking the agent or
	// draining its queued items). Used to suppress stale IDLE notifications
	// while a waking message is still in flight (ptone/scion#11238).
	hasActiveAutoWakeFn func(agentID string) bool

	// idleSuspendGateFn reports whether lifecycle.idle_suspend is enabled;
	// nil means off (AC 8).
	idleSuspendGateFn func() bool

	// sessionStartStallGateFn reports whether
	// lifecycle.session_start_stall_detection is enabled; nil means off.
	sessionStartStallGateFn func() bool

	// stallNotifyCooldown bounds restart-flap STALLED notifications per
	// (agent_id, stall_reason) to at most once per DefaultFireNotifyCooldown.
	stallNotifyCooldown sessionstall.StallNotifyCooldown

	// nowFn returns the current time for cooldown checks; nil uses time.Now.
	nowFn func() time.Time

	// autoSuspendThresholdFn returns the configured threshold duration for
	// an automatic suspension reason (idle or stalled); nil means unknown.
	autoSuspendThresholdFn func(reason state.SuspendReason) time.Duration

	// recentNotices deduplicates identical state-change notices on this
	// dispatcher (e.g., same ActivitySince across overlapping subscriptions
	// or rapid wake flaps producing identical timestamps; ptone/scion#11238).
	recentNoticesMu  sync.Mutex
	recentNotices    map[dispatchedNoticeKey]dispatchedNoticeRecord
	transitionalFlap map[string]bool
	lastCleanupAt    time.Time
}

type dispatchedNoticeKey struct {
	subscriberType string
	subscriberID   string
	agentID        string
	status         string
}

type dispatchedNoticeRecord struct {
	activitySince time.Time
	message       string
	dispatchedAt  time.Time
}

func (nd *NotificationDispatcher) deliveryMarker() agentDeliveryMarker {
	return gatedDeliveryMarker{store: nd.store, gate: nd.idleSuspendGateFn}
}

func (nd *NotificationDispatcher) sessionStartStallEnabled() bool {
	return nd.sessionStartStallGateFn != nil && nd.sessionStartStallGateFn()
}

func (nd *NotificationDispatcher) now() time.Time {
	if nd.nowFn != nil {
		return nd.nowFn()
	}
	return time.Now()
}

// offerAutoWake offers a suspended subscriber to autoWakeFn.
func (nd *NotificationDispatcher) offerAutoWake(subscriber *store.Agent) bool {
	return nd.autoWakeFn != nil && nd.autoWakeFn(subscriber)
}

// NewNotificationDispatcher creates a new NotificationDispatcher.
// The getDispatcher function is called at dispatch time to resolve the current
// AgentDispatcher, allowing the dispatcher to be set up after the notification
// system starts (e.g. in combined hub+web mode).
func NewNotificationDispatcher(s store.Store, events EventPublisher, getDispatcher func() AgentDispatcher, log *slog.Logger) *NotificationDispatcher {
	return &NotificationDispatcher{
		store:         s,
		events:        events,
		getDispatcher: getDispatcher,
		log:           log,
		stopCh:        make(chan struct{}),
	}
}

// SetBrokerProxy sets the message broker proxy for routing user notifications.
// When set, user-targeted notifications are published through the broker so
// the broker plugin can render them (e.g., as rich chat cards). The
// ChannelRegistry becomes a fallback for deployments without a broker plugin.
func (nd *NotificationDispatcher) SetBrokerProxy(p *MessageBrokerProxy) {
	nd.brokerProxy = p
}

// Start subscribes to agent status events and spawns a goroutine to process
// them. DELETED notifications are not driven by the agent.deleted event: the
// delete engine resolves them before the row changes and delivers them after
// (ResolveDeletedNotifications, design ptone/scion#2483 §2.3).
func (nd *NotificationDispatcher) Start() {
	// Use "*" (single-token wildcard) rather than ">" so "project.*.agent.status"
	// does not cross-match non-status project subjects (such as ".agent.ports" or
	// ".agent.deleted").
	ch, unsubscribe := nd.events.Subscribe("project.*.agent.status")

	nd.wg.Add(1)
	go func() {
		defer nd.wg.Done()
		defer unsubscribe()
		for {
			select {
			case evt, ok := <-ch:
				if !ok {
					return
				}
				nd.handleEvent(evt)
			case <-nd.stopCh:
				return
			}
		}
	}()

	nd.log.Info("Notification dispatcher started")
}

// Stop signals the dispatcher goroutine to exit and waits for it to finish.
// It is safe to call multiple times.
func (nd *NotificationDispatcher) Stop() {
	nd.stopOnce.Do(func() {
		close(nd.stopCh)
		nd.wg.Wait()
		nd.log.Info("Notification dispatcher stopped")
	})
}

// handleEvent processes a single agent status event.
func (nd *NotificationDispatcher) handleEvent(evt Event) {
	if !strings.HasSuffix(evt.Subject, ".agent.status") {
		return
	}
	var statusEvt AgentStatusEvent
	if err := json.Unmarshal(evt.Data, &statusEvt); err != nil {
		nd.log.Error("Failed to unmarshal agent status event", "error", err)
		return
	}

	// Skip events with no agent ID or no status fields — can happen for system
	// events fired during project creation before any agents exist.
	if statusEvt.AgentID == "" || (statusEvt.Phase == "" && statusEvt.Activity == "") {
		return
	}
	// A halt is notified once, in-process, by the hub instance whose write
	// halted the agent (dispatchHalted); the bus events of a halted agent,
	// which every instance receives and heartbeats republish, notify
	// nothing (ptone/scion#4853).
	if statusEvt.Phase == string(state.PhaseHalted) {
		return
	}
	// Skip status events published for an agent that is being deleted (e.g.,
	// the delete-claim status publish that transitions phase to "stopping"
	// while retaining an activity such as "completed"). DELETED notices are
	// resolved and delivered separately by the delete engine
	// (ResolveDeletedNotifications; ptone/scion#11505).
	if statusEvt.Deletion != nil &&
		(statusEvt.Deletion.State == store.DeletionStateDeleting ||
			statusEvt.Deletion.State == store.DeletionStateFinalizing ||
			statusEvt.Deletion.State == store.DeletionStateHeld) {
		return
	}

	nd.trackAgentTransition(statusEvt)

	if statusEvt.SuppressIdleSuspendStopped &&
		strings.EqualFold(notificationEventStatus(statusEvt), string(state.PhaseStopped)) {
		return
	}

	ctx, span := tracer.Start(context.Background(), "hub.notification.evaluate")
	defer span.End()
	span.SetAttributes(
		attribute.String("scion.event.type", evt.Subject),
		attribute.String("scion.agent.id", statusEvt.AgentID),
	)

	// Collect subscriptions from both scopes: agent-scoped first (more specific),
	// then project-scoped.
	agentSubs, err := nd.store.GetNotificationSubscriptions(ctx, statusEvt.AgentID)
	if err != nil {
		nd.log.Error("Failed to get agent notification subscriptions",
			"agent_id", statusEvt.AgentID, "error", err)
		return
	}

	projectSubs, err := nd.store.GetNotificationSubscriptionsByProjectScope(ctx, statusEvt.ProjectID)
	if err != nil {
		nd.log.Error("Failed to get project notification subscriptions",
			"project_id", statusEvt.ProjectID, "error", err)
		// Continue with agent-scoped only
		projectSubs = nil
	}

	// Suspended agents match on phase ("suspended"), never on a retained
	// activity such as completed, idle, or harness_error. Halted and stopped
	// agents ignore retained non-terminal activities (such as completed) so
	// notifications match on phase ("halted"/"stopped"), while terminal
	// activities (crashed, limits_exceeded) and synthetic event statuses
	// (ERROR, DELETED) still take precedence. Running agents match on activity
	// and fall back to phase when activity is empty.
	matchStatus := notificationEventStatus(statusEvt)
	sessionStallEligible := nd.sessionStartStallEnabled() &&
		strings.EqualFold(matchStatus, string(state.ActivityStalled))

	allSubs := append(agentSubs, projectSubs...)
	if len(allSubs) == 0 && !sessionStallEligible {
		return
	}

	var watchedAgent *store.Agent
	var watchedLoaded bool
	var idleChecked bool
	var idleSuppressed bool

	// For session-start timeout STALLED events (when the experiment is ON),
	// check the per-(agent_id, stall_reason) 1h restart-flap cooldown before
	// dispatching to any subscriber or owner fallback (design §5.3).
	isSessionStartTimeout := false
	var sessionStallReason string
	if sessionStallEligible {
		a := nd.loadWatchedAgent(ctx, statusEvt.AgentID, &watchedAgent, &watchedLoaded)
		if sessionstall.IsSessionStartTimeout(a) {
			isSessionStartTimeout = true
			sessionStallReason = *a.StallReason
			if nd.stallNotifyCooldown.IsActive(a.ID, sessionStallReason, nd.now()) {
				nd.log.Debug("Suppressing restart-flap STALLED notification during cooldown",
					"agent_id", a.ID, "stall_reason", sessionStallReason)
				return
			}
		} else if len(allSubs) == 0 {
			return
		}
	}

	// Deduplicate: one notification per (subscriber_type, subscriber_id).
	// Agent-scoped subscriptions are checked first since they are more specific.
	seen := make(map[string]bool)
	dispatched := false
	dispatchedSessionStall := false
	for i := range allSubs {
		sub := &allSubs[i]

		// Dedup across overlapping scopes
		dedupeKey := sub.SubscriberType + ":" + sub.SubscriberID
		if seen[dedupeKey] {
			continue
		}

		if !sub.MatchesActivity(matchStatus) {
			continue
		}

		if strings.EqualFold(matchStatus, string(state.ActivityIdle)) {
			if !idleChecked {
				idleChecked = true
				var reason string
				idleSuppressed, reason = nd.shouldSuppressIdleNotification(ctx, statusEvt.AgentID, &watchedAgent, &watchedLoaded)
				if idleSuppressed {
					nd.log.Debug("Suppressing stale IDLE notification",
						"agent_id", statusEvt.AgentID, "reason", reason)
				}
			}
			if idleSuppressed {
				return
			}
		}

		// Deduplicate repeated notifications per (subscription, agent) so one
		// agent's notification on a project-scoped subscription never suppresses
		// another agent's:
		//   - For IDLE, COMPLETED, WAITING_FOR_INPUT, QUOTA_EXHAUSTED,
		//     HARNESS_ERROR, STALLED, and DEGENERATE_OUTPUT, the stored agent
		//     row is authoritative: we anchor the notification to the agent's
		//     persisted activity_since timestamp and compare anchors rather
		//     than notifications.created (immune to clock skew), backed by a
		//     partial unique index on (subscriber_type, subscriber_id,
		//     agent_id, status, activity_since) across hub replicas. Legacy
		//     rows with activity_since == nil fall back to CreatedAt.
		//   - Every other trigger (LIMITS_EXCEEDED, BLOCKED, OFFLINE, ERROR,
		//     SUSPENDED, STOPPED, ...) keeps status-based deduplication against
		//     the agent's previous notification on this subscription.
		isPerPeriod := isPerPeriodNotificationStatus(matchStatus)
		var periodAnchor *time.Time
		if isPerPeriod {
			a := nd.loadWatchedAgent(ctx, statusEvt.AgentID, &watchedAgent, &watchedLoaded)
			if a != nil &&
				strings.EqualFold(a.Phase, string(state.PhaseRunning)) &&
				strings.EqualFold(a.Activity, matchStatus) &&
				a.ActivitySince != nil &&
				!a.ActivitySince.IsZero() {
				t := a.ActivitySince.UTC()
				periodAnchor = &t
			}
		}

		lastNotif, err := nd.store.GetLastNotification(ctx, sub.ID, statusEvt.AgentID)
		if err != nil {
			nd.log.Error("Failed to get last notification",
				"subscriptionID", sub.ID, "agent_id", statusEvt.AgentID, "error", err)
			continue
		}
		if lastNotif != nil && strings.EqualFold(lastNotif.Status, matchStatus) {
			if !isPerPeriod || !perPeriodShouldNotify(periodAnchor, lastNotif) {
				seen[dedupeKey] = true
				continue
			}
		}

		seen[dedupeKey] = true
		dispatched = true
		if nd.storeAndDispatch(ctx, sub, statusEvt, watchedAgent, watchedLoaded, periodAnchor) && isSessionStartTimeout {
			dispatchedSessionStall = true
		}
	}

	// Owner/creator fallback for session-start timeout STALLED notifications
	// when req.Notify == false or no matching subscription already notified the
	// creator/owner (design §5.1, §7).
	if isSessionStartTimeout && watchedAgent != nil {
		if fallbackSub := nd.resolveSessionStallOwnerSubscription(ctx, watchedAgent); fallbackSub != nil {
			dedupeKey := fallbackSub.SubscriberType + ":" + fallbackSub.SubscriberID
			if !seen[dedupeKey] {
				var periodAnchor *time.Time
				if strings.EqualFold(watchedAgent.Phase, string(state.PhaseRunning)) &&
					strings.EqualFold(watchedAgent.Activity, matchStatus) &&
					watchedAgent.ActivitySince != nil &&
					!watchedAgent.ActivitySince.IsZero() {
					t := watchedAgent.ActivitySince.UTC()
					periodAnchor = &t
				}
				shouldNotify := true
				lastNotif, err := nd.store.GetLastNotification(ctx, fallbackSub.ID, statusEvt.AgentID)
				if err != nil {
					nd.log.Error("Failed to get last notification for session-stall owner fallback",
						"subscriptionID", fallbackSub.ID, "agent_id", statusEvt.AgentID, "error", err)
					shouldNotify = false
				} else if lastNotif != nil && strings.EqualFold(lastNotif.Status, matchStatus) {
					if !perPeriodShouldNotify(periodAnchor, lastNotif) {
						shouldNotify = false
					}
				}
				if shouldNotify {
					seen[dedupeKey] = true
					dispatched = true
					if nd.storeAndDispatch(ctx, fallbackSub, statusEvt, watchedAgent, true, periodAnchor) {
						dispatchedSessionStall = true
					}
				}
			}
		}
	}

	if isSessionStartTimeout && dispatchedSessionStall {
		nd.stallNotifyCooldown.Record(watchedAgent.ID, sessionStallReason, nd.now(), DefaultFireNotifyCooldown)
	}
	if dispatched &&
		state.Phase(statusEvt.Phase) != state.PhaseStarting &&
		state.Activity(statusEvt.Activity) != state.ActivityInitializing {
		nd.clearTransitionalFlap(statusEvt.AgentID)
	}
}

func (nd *NotificationDispatcher) clearTransitionalFlap(agentID string) {
	if agentID == "" {
		return
	}
	nd.recentNoticesMu.Lock()
	delete(nd.transitionalFlap, agentID)
	nd.recentNoticesMu.Unlock()
}

// trackAgentTransition records whether an agent passed through a transitional
// startup/wake phase (starting or initializing) vs. a real work or stopped
// phase, so rapid wake flaps that emit duplicate identical state-change notices
// within the same second are deduplicated without suppressing genuine
// idle -> working -> idle transitions (ptone/scion#11238).
func (nd *NotificationDispatcher) trackAgentTransition(evt AgentStatusEvent) {
	if evt.AgentID == "" {
		return
	}
	phase := state.Phase(evt.Phase)
	activity := state.Activity(evt.Activity)

	nd.recentNoticesMu.Lock()
	defer nd.recentNoticesMu.Unlock()

	switch {
	case phase == state.PhaseStarting || activity == state.ActivityInitializing:
		if nd.transitionalFlap == nil {
			nd.transitionalFlap = make(map[string]bool)
		}
		nd.transitionalFlap[evt.AgentID] = true
	case phase == state.PhaseRunning &&
		(activity == state.ActivityWorking || activity == state.ActivityThinking || activity == state.ActivityExecuting):
		delete(nd.transitionalFlap, evt.AgentID)
		for k := range nd.recentNotices {
			if k.agentID == evt.AgentID {
				delete(nd.recentNotices, k)
			}
		}
	case phase == state.PhaseSuspended || phase == state.PhaseStopped:
		delete(nd.transitionalFlap, evt.AgentID)
	}
}

func (nd *NotificationDispatcher) loadWatchedAgent(
	ctx context.Context,
	agentID string,
	cached **store.Agent,
	loaded *bool,
) *store.Agent {
	if !*loaded {
		*loaded = true
		a, err := nd.store.GetAgent(ctx, agentID)
		if err != nil {
			nd.log.Warn("Failed to get agent for per-period notification check",
				"agent_id", agentID, "error", err)
		} else {
			*cached = a
		}
	}
	return *cached
}

// shouldSuppressIdleNotification reports whether an IDLE notification for
// agentID is stale because a message is pending, held, or in flight for the
// agent (including an active wake), or because the agent has already moved on
// from idle (ptone/scion#11238).
func (nd *NotificationDispatcher) shouldSuppressIdleNotification(
	ctx context.Context,
	agentID string,
	cached **store.Agent,
	loaded *bool,
) (bool, string) {
	if nd.hasActiveAutoWakeFn != nil && nd.hasActiveAutoWakeFn(agentID) {
		return true, "auto_wake_in_flight"
	}

	agent := nd.loadWatchedAgent(ctx, agentID, cached, loaded)
	if agent != nil {
		if !strings.EqualFold(agent.Phase, string(state.PhaseRunning)) ||
			(agent.Activity != "" && !strings.EqualFold(agent.Activity, string(state.ActivityIdle))) {
			return true, "agent_no_longer_idle"
		}
		if claim := store.HeldClaimFromAgent(agent); claim != nil &&
			claim.Kind == store.StartClaimWake &&
			claim.State == store.StartClaimLive &&
			(claim.LeaseUntil == nil || !claim.LeaseUntil.Before(time.Now())) {
			return true, "wake_start_claim_active"
		}
		if agent.LastDeliveryAt != nil && agent.ActivitySince != nil &&
			!agent.LastDeliveryAt.Before(*agent.ActivitySince) {
			return true, "delivery_since_idle"
		}
	}

	held, err := nd.store.HasAgentDeliveryHold(ctx, agentID)
	if err != nil {
		nd.log.Warn("Failed to check delivery hold for IDLE notification suppression",
			"agent_id", agentID, "error", err)
	} else if held {
		return true, "delivery_hold_active"
	}

	res, err := nd.store.ListMessages(ctx, store.MessageFilter{RecipientID: agentID}, store.ListOptions{Limit: 10, SkipTotalCount: true})
	if err != nil {
		nd.log.Warn("Failed to list messages for IDLE notification suppression",
			"agent_id", agentID, "error", err)
	} else if res != nil {
		for i := range res.Items {
			msg := &res.Items[i]
			switch msg.DispatchState {
			case store.MessageDispatchPending,
				store.MessageDispatchAwaitingSession,
				store.MessageDispatchDelivering:
				return true, "message_" + msg.DispatchState
			case store.MessageDispatchDispatched,
				store.MessageDispatchDelivered:
				if agent != nil && agent.ActivitySince != nil {
					msgTime := msg.CreatedAt
					if msg.DispatchedAt != nil && msg.DispatchedAt.After(msgTime) {
						msgTime = *msg.DispatchedAt
					}
					if !msgTime.Before(*agent.ActivitySince) {
						return true, "message_sent_since_idle"
					}
				}
			}
		}
	}

	return false, ""
}

// claimStateChangeNotice checks whether a state-change notice with the same
// subscriber, agent, status, and content is a duplicate of a notice already
// dispatched by this dispatcher (same ActivitySince across overlapping
// subscriptions or clock skew, or identical RFC3339 timestamp after a
// transitional wake flap or without ActivitySince). If not a duplicate, it
// records the notice and returns true.
func (nd *NotificationDispatcher) claimStateChangeNotice(
	sub *store.NotificationSubscription,
	evt AgentStatusEvent,
	agent *store.Agent,
	message string,
	now time.Time,
) bool {
	status := strings.ToUpper(notificationEventStatus(evt))
	if status == "DELETED" {
		return true
	}
	key := dispatchedNoticeKey{
		subscriberType: sub.SubscriberType,
		subscriberID:   sub.SubscriberID,
		agentID:        evt.AgentID,
		status:         status,
	}
	var curActivitySince time.Time
	if agent != nil && agent.ActivitySince != nil {
		curActivitySince = *agent.ActivitySince
	}

	nd.recentNoticesMu.Lock()
	defer nd.recentNoticesMu.Unlock()

	if prev, ok := nd.recentNotices[key]; ok {
		if !curActivitySince.IsZero() && !prev.activitySince.IsZero() && curActivitySince.Equal(prev.activitySince) {
			return false
		}
		sameSecond := prev.dispatchedAt.UTC().Truncate(time.Second).Equal(now.UTC().Truncate(time.Second))
		if prev.message == message && sameSecond && (curActivitySince.IsZero() || nd.transitionalFlap[evt.AgentID]) {
			return false
		}
	}

	if nd.recentNotices == nil {
		nd.recentNotices = make(map[dispatchedNoticeKey]dispatchedNoticeRecord)
	}
	if len(nd.recentNotices) > 1024 && (nd.lastCleanupAt.IsZero() || now.Sub(nd.lastCleanupAt) >= time.Minute) {
		nd.lastCleanupAt = now
		cutoff := now.Add(-1 * time.Hour)
		for k, v := range nd.recentNotices {
			if v.dispatchedAt.Before(cutoff) {
				delete(nd.recentNotices, k)
			}
		}
	}
	nd.recentNotices[key] = dispatchedNoticeRecord{
		activitySince: curActivitySince,
		message:       message,
		dispatchedAt:  now,
	}
	return true
}

func isPerPeriodNotificationStatus(status string) bool {
	switch strings.ToLower(status) {
	case string(state.ActivityIdle),
		string(state.ActivityCompleted),
		string(state.ActivityWaitingForInput),
		string(state.ActivityQuotaExhausted),
		string(state.ActivityHarnessError),
		string(state.ActivityStalled),
		string(state.ActivityDegenerateOutput):
		return true
	default:
		return false
	}
}

func perPeriodShouldNotify(periodAnchor *time.Time, lastNotif *store.Notification) bool {
	if periodAnchor == nil {
		// Agent is no longer running in matchStatus, or has nil/zero ActivitySince.
		return false
	}
	if lastNotif.ActivitySince != nil && !lastNotif.ActivitySince.IsZero() {
		// Authoritative anchor comparison (clock-skew immune).
		return !periodAnchor.Equal(lastNotif.ActivitySince.UTC())
	}
	// Rolling-upgrade fallback for legacy rows written before activity_since existed.
	return periodAnchor.After(lastNotif.CreatedAt)
}

// pendingDeletedNotification is one DELETED notification resolved before an
// agent's row changes, to be persisted and delivered after it (design
// ptone/scion#2483 §2.3).
type pendingDeletedNotification struct {
	sub   store.NotificationSubscription
	agent store.Agent // snapshot of the watched agent, taken before the delete
}

// ResolveDeletedNotifications resolves the DELETED notifications for agent
// from a snapshot taken before the delete finalizes. It only reads (the
// agent- and project-scoped subscriptions); nothing is persisted or sent.
// Persist and deliver with DeliverDeletedNotifications, only after the row
// change succeeded: a hard delete cascades both the subscriptions and the
// agent's notification rows (CompositeStore.DeleteAgent), so resolving
// afterwards would find nothing, and persisting before would lose the rows.
//
// Subscriptions are deduplicated by subscriber, and only those whose
// triggers match DELETED are kept.
func (nd *NotificationDispatcher) ResolveDeletedNotifications(ctx context.Context, agent *store.Agent) []pendingDeletedNotification {
	if nd == nil || agent == nil || agent.ID == "" {
		return nil
	}
	agentSubs, err := nd.store.GetNotificationSubscriptions(ctx, agent.ID)
	if err != nil {
		nd.log.Error("Failed to get agent notification subscriptions for deleted agent",
			"agent_id", agent.ID, "error", err)
		agentSubs = nil
	}
	var projectSubs []store.NotificationSubscription
	if agent.ProjectID != "" {
		projectSubs, err = nd.store.GetNotificationSubscriptionsByProjectScope(ctx, agent.ProjectID)
		if err != nil {
			nd.log.Error("Failed to get project notification subscriptions for deleted agent",
				"projectID", agent.ProjectID, "error", err)
			projectSubs = nil
		}
	}

	allSubs := append(agentSubs, projectSubs...)
	seen := make(map[string]bool)
	var pending []pendingDeletedNotification
	for i := range allSubs {
		sub := allSubs[i]
		dedupeKey := sub.SubscriberType + ":" + sub.SubscriberID
		if seen[dedupeKey] || !sub.MatchesActivity("DELETED") {
			continue
		}
		seen[dedupeKey] = true
		pending = append(pending, pendingDeletedNotification{sub: sub, agent: *agent})
	}
	return pending
}

// DeliverDeletedNotifications persists and delivers notifications resolved by
// ResolveDeletedNotifications. It runs in the background on its own context,
// so a stalled subscriber (the per-subscriber broker retry is up to 30s)
// never holds up the delete engine or lets its lease lapse. The returned
// channel is closed when every notification has been handled (for tests).
func (nd *NotificationDispatcher) DeliverDeletedNotifications(ctx context.Context, pending []pendingDeletedNotification) <-chan struct{} {
	done := make(chan struct{})
	if nd == nil || len(pending) == 0 {
		close(done)
		return done
	}
	ctx = context.WithoutCancel(ctx)
	go func() {
		defer close(done)
		for i := range pending {
			nd.deliverDeletedNotification(ctx, &pending[i])
		}
	}()
	return done
}

// deliverDeletedNotification persists and delivers one resolved DELETED
// notification. A panic is recovered per item, so it cannot drop the
// remaining subscribers' notifications.
func (nd *NotificationDispatcher) deliverDeletedNotification(ctx context.Context, p *pendingDeletedNotification) {
	defer func() {
		if rec := recover(); rec != nil {
			nd.log.Error("DELETED notification delivery panicked",
				"agent_id", p.agent.ID, "subscriptionID", p.sub.ID, "panic_type", fmt.Sprintf("%T", rec))
		}
	}()
	evt := AgentStatusEvent{
		AgentID:   p.agent.ID,
		ProjectID: p.agent.ProjectID,
		Phase:     "stopped",
		Activity:  "DELETED",
		// The agent is gone: no delete view (explicit null on the wire).
		Deletion: nil,
	}
	// storeAndDispatch's stale-event check is intentionally skipped. It
	// drops re-reported statuses older than the subscription, judged by the
	// agent's last activity. A DELETED event is never a re-report: the
	// delete is happening now, after any subscription that exists. An idle
	// agent's last activity can predate a newer subscription, so the check
	// would wrongly drop the event.
	nd.storeAndDispatchForAgent(ctx, &p.sub, evt, &p.agent)
}

// storeAndDispatch creates a notification record and dispatches it to the subscriber.
// It reports whether a new notification record was persisted and dispatched.
func (nd *NotificationDispatcher) storeAndDispatch(
	ctx context.Context,
	sub *store.NotificationSubscription,
	evt AgentStatusEvent,
	watchedAgent *store.Agent,
	watchedLoaded bool,
	periodAnchor *time.Time,
) bool {
	ctx, span := tracer.Start(ctx, "hub.notification.dispatch")
	defer span.End()
	span.SetAttributes(
		attribute.String("scion.subscription.id", sub.ID),
		attribute.String("scion.agent.id", evt.AgentID),
	)

	var agent *store.Agent
	if watchedLoaded {
		agent = watchedAgent
		if agent == nil {
			return false
		}
	} else {
		var err error
		agent, err = nd.store.GetAgent(ctx, evt.AgentID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				nd.log.Debug("Skipping notification for deleted agent",
					"subscriptionID", sub.ID, "agent_id", evt.AgentID,
					"status", strings.ToUpper(notificationEventStatus(evt)))
				return false
			}
			nd.log.Error("Failed to get agent for notification",
				"agent_id", evt.AgentID, "error", err)
			return false
		}
	}
	if deletedOrDeleteHeld(agent) {
		nd.log.Debug("Skipping notification for deleted or deleting agent",
			"subscriptionID", sub.ID, "agent_id", evt.AgentID,
			"deletion_state", agent.DeletionState, "deleted_at", agent.DeletedAt,
			"status", strings.ToUpper(notificationEventStatus(evt)))
		return false
	}

	// Skip stale status events that predate this subscription. This prevents
	// retroactive notifications when a new project-scoped subscription is created
	// and existing agents' statuses are re-reported.
	if !sub.CreatedAt.IsZero() {
		activityTime := agent.LastActivityEvent
		if activityTime.IsZero() {
			activityTime = agent.Updated
		}
		if !activityTime.IsZero() && activityTime.Before(sub.CreatedAt) {
			nd.log.Debug("Skipping notification for stale event predating subscription",
				"subscriptionID", sub.ID, "agent_id", evt.AgentID,
				"activityTime", activityTime, "subscriptionCreatedAt", sub.CreatedAt)
			return false
		}
	}

	message := nd.formatEventMessage(evt, agent)
	if !nd.claimStateChangeNotice(sub, evt, agent, message, nd.now()) {
		nd.log.Debug("Deduplicating identical state-change notification",
			"subscriptionID", sub.ID, "agent_id", evt.AgentID,
			"subscriber", sub.SubscriberType+":"+sub.SubscriberID,
			"status", strings.ToUpper(notificationEventStatus(evt)))
		return false
	}

	return nd.storeAndDispatchMessageWithAnchor(ctx, sub, evt, agent, message, periodAnchor)
}

// storeAndDispatchForAgent persists a notification for evt and dispatches it
// to the subscriber, using agent as the watched agent (it is not re-read, so
// it also works from a snapshot of an agent that has since been deleted).
func (nd *NotificationDispatcher) storeAndDispatchForAgent(ctx context.Context, sub *store.NotificationSubscription, evt AgentStatusEvent, agent *store.Agent) {
	nd.storeAndDispatchMessage(ctx, sub, evt, agent, nd.formatEventMessage(evt, agent))
}

// formatEventMessage formats the notification message for evt and agent.
// For SUSPENDED events caused by automatic suspension (idle or stalled), it
// resolves the configured threshold from autoSuspendThresholdFn and the
// auto-wake gate from idleSuspendGateFn so the notice names the reason,
// threshold, and accurate wake/resume instruction; manual suspensions keep the
// generic SUSPENDED notice.
func (nd *NotificationDispatcher) formatEventMessage(evt AgentStatusEvent, agent *store.Agent) string {
	status := notificationEventStatus(evt)
	if strings.EqualFold(status, string(state.PhaseSuspended)) {
		reason := state.SuspendReason(evt.SuspendReason)
		if reason == "" {
			reason = state.SuspendReason(agent.SuspendReason)
		}
		preActivity := evt.Activity
		if preActivity == "" {
			preActivity = agent.Activity
		}
		var threshold time.Duration
		if reason.AutoWakes() && nd.autoSuspendThresholdFn != nil {
			threshold = nd.autoSuspendThresholdFn(reason)
		}
		autoWakes := nd.idleSuspendGateFn != nil && nd.idleSuspendGateFn()
		return formatSuspendedNotificationMessage(agent, reason, threshold, autoWakes, preActivity)
	}
	if strings.EqualFold(status, string(state.ActivityStalled)) &&
		nd.sessionStartStallEnabled() &&
		sessionstall.IsSessionStartTimeout(agent) {
		return sessionstall.FormatStalledNotification(agent, state.ReadyDeadline)
	}
	return formatNotificationMessage(agent, status)
}

// notificationEventStatus is the status a notification for evt carries: for a
// suspended agent it is always the phase ("suspended"), never a retained
// activity; for a halted or stopped agent a retained non-terminal activity
// (such as completed) is ignored so notifications match on phase
// ("halted"/"stopped"), while terminal activities (crashed, limits_exceeded)
// and synthetic event statuses (ERROR, DELETED) still take precedence;
// otherwise its activity, or its phase when the activity is empty.
func notificationEventStatus(evt AgentStatusEvent) string {
	if evt.Phase == string(state.PhaseSuspended) ||
		((evt.Phase == string(state.PhaseHalted) || evt.Phase == string(state.PhaseStopped)) &&
			state.Activity(evt.Activity).IsRetainedOnStop()) {
		return evt.Phase
	}
	if evt.Activity != "" {
		return evt.Activity
	}
	return evt.Phase
}

// storeAndDispatchMessage is storeAndDispatchForAgent with the notification
// text given by the caller.
func (nd *NotificationDispatcher) storeAndDispatchMessage(ctx context.Context, sub *store.NotificationSubscription, evt AgentStatusEvent, agent *store.Agent, message string) {
	nd.storeAndDispatchMessageWithAnchor(ctx, sub, evt, agent, message, nil)
}

func (nd *NotificationDispatcher) storeAndDispatchMessageWithAnchor(ctx context.Context, sub *store.NotificationSubscription, evt AgentStatusEvent, agent *store.Agent, message string, periodAnchor *time.Time) bool {
	notif := nd.storeNotificationWithAnchor(ctx, sub, evt, message, periodAnchor)
	if notif == nil {
		return false
	}
	nd.dispatchStoredNotification(ctx, sub, notif, agent)
	return true
}

// storeNotification persists a notification row for evt with message and
// returns it, or nil if the store write failed.
func (nd *NotificationDispatcher) storeNotification(ctx context.Context, sub *store.NotificationSubscription, evt AgentStatusEvent, message string) *store.Notification {
	return nd.storeNotificationWithAnchor(ctx, sub, evt, message, nil)
}

func (nd *NotificationDispatcher) storeNotificationWithAnchor(ctx context.Context, sub *store.NotificationSubscription, evt AgentStatusEvent, message string, periodAnchor *time.Time) *store.Notification {
	effectiveStatus := notificationEventStatus(evt)

	notif := &store.Notification{
		ID:             api.NewUUID(),
		SubscriptionID: sub.ID,
		AgentID:        evt.AgentID,
		ProjectID:      sub.ProjectID,
		SubscriberType: sub.SubscriberType,
		SubscriberID:   sub.SubscriberID,
		Status:         strings.ToUpper(effectiveStatus),
		Message:        message,
		CreatedAt:      time.Now(),
		ActivitySince:  periodAnchor,
	}

	if err := nd.store.CreateNotification(ctx, notif); err != nil {
		if errors.Is(err, store.ErrAlreadyExists) {
			nd.log.Debug("Skipping duplicate per-period notification already persisted by another replica",
				"subscriptionID", sub.ID, "agent_id", evt.AgentID,
				"subscriber", sub.SubscriberType+":"+sub.SubscriberID,
				"status", notif.Status, "activity_since", notif.ActivitySince)
			return nil
		}
		nd.log.Error("Failed to create notification",
			"subscriptionID", sub.ID, "agent_id", evt.AgentID, "error", err)
		return nil
	}

	nd.log.Info("Notification created",
		"notificationID", notif.ID, "agent_id", evt.AgentID, "subscriber", sub.SubscriberType+":"+sub.SubscriberID, "status", notif.Status)
	return notif
}

// dispatchStoredNotification delivers an already-persisted notification to its
// subscriber.
func (nd *NotificationDispatcher) dispatchStoredNotification(ctx context.Context, sub *store.NotificationSubscription, notif *store.Notification, agent *store.Agent) {
	switch sub.SubscriberType {
	case store.SubscriberTypeAgent:
		nd.dispatchToAgent(ctx, sub, notif, agent.ID, agent.Slug)
	case store.SubscriberTypeUser:
		nd.events.PublishUserNotification(ctx, notif)
		nd.log.Info("Notification dispatched to user via SSE",
			"subscriberID", sub.SubscriberID, "notificationID", notif.ID)

		// Persist exactly one inbox message for the web UI (ptone/scion#1906).
		// With a broker configured, the broker's deliverToUser subscription
		// persists the published message and emits the user.message SSE
		// event, so writing the inbox row here as well duplicated the DM.
		//
		// Trade-off: the fallback below writes the row only when the
		// publish provably did not reach that subscriber (see
		// dispatchToBroker); anything ambiguous is treated as delivered, so
		// we prefer a possibly missing row over a duplicate. The remaining
		// loss windows are a full subscriber buffer and an asynchronous
		// deliverToUser store failure; both are logged with the
		// notification ID, and neither is retried.
		if nd.persistsViaInbox(sub) {
			nd.createInboxMessage(ctx, sub, notif, agent)
			if nd.brokerProxy != nil {
				// Federated corner (see persistsViaInbox): deliverToUser
				// will refuse to persist, and createInboxMessage already
				// wrote the message record; plugins still get the card.
				_ = nd.publishToBroker(withUserRecordLogged(ctx), sub, notif, agent)
			}
		} else if !nd.dispatchToBroker(ctx, sub, notif, agent) {
			// Nothing reached the broker's persisting subscriber; fall back
			// so the notification is not lost from the inbox.
			nd.createInboxMessage(ctx, sub, notif, agent)
		}

		// With a broker configured, user delivery goes through the broker
		// only (plugin spokes plus deliverToUser), matching the outbound
		// path (deliveryUserBroker); the registry is not a second path
		// (ptone/scion#2752). The channel registry is the fallback for
		// deployments without a broker.
		if nd.brokerProxy == nil {
			nd.dispatchToChannels(ctx, sub, notif, agent.ID, agent.Slug)
		}
	default:
		nd.log.Warn("Unknown subscriber type", "type", sub.SubscriberType)
	}
}

// watchedAgentDeletedOrDeleting reports whether a watched agent has been
// deleted (hard-deleted or soft-deleted) or has an active, finalizing, or
// capture-held delete in progress. Transient store read errors return false so
// temporary DB hiccups do not silently drop notices (ptone/scion#11505).
func (nd *NotificationDispatcher) watchedAgentDeletedOrDeleting(ctx context.Context, agentID string) bool {
	if agentID == "" {
		return false
	}
	a, err := nd.store.GetAgent(ctx, agentID)
	if err != nil {
		return errors.Is(err, store.ErrNotFound)
	}
	return deletedOrDeleteHeld(a)
}

// dispatchToAgent sends a notification message to a subscriber agent as a
// structured message. The sender is the watched agent (agent:<slug>), and
// the type is state-change or input-needed based on the notification status.
func (nd *NotificationDispatcher) dispatchToAgent(ctx context.Context, sub *store.NotificationSubscription, notif *store.Notification, watchedAgentID, watchedSlug string) {
	subscriber, err := nd.store.GetAgentBySlug(ctx, sub.ProjectID, sub.SubscriberID)
	if err != nil {
		nd.log.Warn("Subscriber agent not found, skipping dispatch",
			"subscriberID", sub.SubscriberID, "projectID", sub.ProjectID, "error", err)
		return
	}

	// A held subscriber gets no notice (ptone/scion#7145), whatever its
	// phase, so this comes before the suspended check: the notification is
	// dropped, recorded as failed with reason subscriber_held. When the
	// hold cannot be read nothing is delivered and the notification stays
	// pending, unclaimed; the dispatch sweep checks it again.
	switch noticeHoldOf(ctx, nd.store, noticeLogger(nd.messageLog, nd.log), subscriber, heldNoticeNotification) {
	case noticeHeld:
		nd.dropHeldNotification(ctx, notif.ID)
		return
	case noticeHoldUnknown:
		return
	}

	// Drop non-DELETED notices if the watched agent was deleted or claimed for
	// deletion before delivery (ptone/scion#11505). Doing this before the
	// suspended check avoids waking a suspended subscriber for a gone agent.
	if !strings.EqualFold(notif.Status, "DELETED") && nd.watchedAgentDeletedOrDeleting(ctx, watchedAgentID) {
		nd.log.Info("Watched agent deleted or being deleted before delivery; dropping notification",
			"agent_id", watchedAgentID, "subscriberID", sub.SubscriberID,
			"notificationID", notif.ID, "status", notif.Status)
		nd.setOutcome(ctx, notif.ID, store.NotificationOutcomeFailed, store.NotificationReasonWatchedAgentGone)
		return
	}

	if subscriberSuspended(subscriber) {
		// No running agent to deliver to: leave the notification pending
		// with no attempt counted. The dispatch sweep leaves it out while
		// the subscriber is suspended, delivers it after a resume, and
		// expires it at notificationRetryMaxAge. A subscriber the hub
		// suspended is woken in the background, and the drain after the
		// wake delivers the parked notification (auto_wake.go).
		if nd.offerAutoWake(subscriber) {
			nd.log.Info("Subscriber agent is suspended; notification parked while it is woken",
				"subscriberID", sub.SubscriberID, "notificationID", notif.ID)
			return
		}
		nd.log.Info("Subscriber agent is suspended; notification parked until it resumes",
			"subscriberID", sub.SubscriberID, "notificationID", notif.ID)
		return
	}

	dispatcher := nd.getDispatcher()
	if dispatcher == nil {
		nd.log.Error("No dispatcher available; notification NOT dispatched",
			"subscriberID", sub.SubscriberID, "notificationID", notif.ID)
		// Do NOT mark as dispatched — the notification was never delivered.
		// Leaving it undelivered preserves the record and makes the failure
		// explicit; a future retry mechanism can sweep for undelivered
		// notifications and redeliver them once a dispatcher is available.
		return
	}

	if subscriber.RuntimeBrokerID == "" {
		nd.log.Error("Subscriber agent has no runtime broker; notification NOT dispatched",
			"subscriberID", sub.SubscriberID, "notificationID", notif.ID)
		// Do NOT mark as dispatched — the notification was never delivered.
		// Leaving it undelivered preserves the record and makes the failure
		// explicit; a future retry mechanism can sweep for undelivered
		// notifications and redeliver them once a broker is assigned.
		return
	}

	// Build structured message for the notification
	msgType := notificationMessageType(notif.Status)
	structuredMsg := messages.NewNotification(
		"agent:"+watchedSlug,
		"agent:"+subscriber.Slug,
		notif.Message,
		msgType,
	)
	structuredMsg.SenderID = watchedAgentID
	structuredMsg.RecipientID = subscriber.ID
	structuredMsg.Status = strings.ToUpper(notif.Status)

	// Render delivery envelope for notification dispatches.
	// No persisted row and no conversation exist for agent-to-agent
	// state-change notifications, so MessageID and ConvResult are
	// honestly absent.
	var ts time.Time
	if t, err := time.Parse(time.RFC3339, structuredMsg.Timestamp); err == nil {
		ts = t
	}
	structuredMsg.DeliveryText = messaging.RenderDeliveryText(messaging.RenderDeliveryInput{
		ConvResult:    nil,
		Msg:           structuredMsg,
		CreatedAt:     ts,
		FirstDelivery: isFirstDeliveryForAgent(ctx, nd.store, subscriber, ""),
	})

	retryCtx, retryCancel := context.WithTimeout(ctx, 30*time.Second)
	defer retryCancel()

	err = dispatchWithBrokerRetry(
		retryCtx,
		nd.deliveryMarker(),
		nd.messageLog,
		dispatcher,
		subscriber,
		notif.Message,
		false,
		structuredMsg,
		withBeforeBrokerAttempt(func() { nd.recordAttempt(ctx, notif.ID) }),
	)
	if err != nil {
		var idleErr *errAgentIdleSuspending
		if errors.As(err, &idleErr) {
			if nd.offerAutoWake(subscriber) {
				nd.log.Info("Subscriber agent is suspending or suspended; notification parked while it is woken",
					"subscriberID", sub.SubscriberID, "notificationID", notif.ID)
				return
			}
			nd.log.Info("Subscriber agent is suspending or suspended; notification parked until it resumes",
				"subscriberID", sub.SubscriberID, "notificationID", notif.ID)
			return
		}
		nd.log.Error("Failed to dispatch notification to agent; notification NOT dispatched",
			"subscriberID", sub.SubscriberID, "notificationID", notif.ID, "error", err)
		// Do NOT mark as dispatched: the notification was not delivered.
		// The periodic dispatch sweep picks it up after its grace period
		// and retries it (see RetryDispatch for what bounds the retries).
		return
	}

	nd.log.Info("Notification dispatched to agent",
		"subscriberID", sub.SubscriberID, "notificationID", notif.ID, "brokerID", subscriber.RuntimeBrokerID)
	// Log to dedicated message audit log
	if nd.messageLog != nil {
		logAttrs := []any{
			"agent_id", subscriber.ID,
			"agent_name", subscriber.Name,
			"project_id", subscriber.ProjectID,
			"notification_id", notif.ID,
			// The record was written before dispatch; this outcome
			// line carries no record fields or content.
			logging.AttrLogKind, logging.LogKindEvent,
		}
		nd.messageLog.Debug("notification message dispatched", logAttrs...)
	}

	// setOutcome also sets dispatched=true; MarkNotificationDispatched is kept
	// because it is what broadcasts the dispatched event to other replicas. It
	// must run before setOutcome: it broadcasts only when its CAS on
	// dispatched=false wins, and setOutcome would already have set the flag.
	if err := nd.store.MarkNotificationDispatched(ctx, notif.ID); err != nil {
		nd.log.Error("Failed to mark notification dispatched", "notificationID", notif.ID, "error", err)
	}
	nd.setOutcome(ctx, notif.ID, store.NotificationOutcomeDelivered, "")
}

// notificationMessageType returns the structured message type for a notification status.
func notificationMessageType(status string) string {
	if strings.EqualFold(status, "WAITING_FOR_INPUT") {
		return messages.TypeInputNeeded
	}
	return messages.TypeStateChange
}

// dispatchToChannels sends a notification to all configured external notification
// channels. This is fire-and-forget; errors are logged but do not affect the
// notification pipeline.
func (nd *NotificationDispatcher) dispatchToChannels(ctx context.Context, sub *store.NotificationSubscription, notif *store.Notification, watchedAgentID, watchedSlug string) {
	cr := nd.currentChannelRegistry()
	if cr == nil || cr.Len() == 0 {
		return
	}

	msgType := notificationMessageType(notif.Status)
	structuredMsg := messages.NewNotification(
		"agent:"+watchedSlug,
		"user:"+sub.SubscriberID,
		notif.Message,
		msgType,
	)
	structuredMsg.SenderID = watchedAgentID
	structuredMsg.RecipientID = sub.SubscriberID
	structuredMsg.Status = strings.ToUpper(notif.Status)

	cr.Dispatch(ctx, structuredMsg)
}

// currentChannelRegistry returns the notification channel registry to
// dispatch to, or nil.
func (nd *NotificationDispatcher) currentChannelRegistry() *ChannelRegistry {
	if nd.channelRegistryFn == nil {
		return nil
	}
	return nd.channelRegistryFn()
}

func (nd *NotificationDispatcher) currentWebChatStore() WebChatStore {
	if nd.webChatStoreFn == nil {
		return nil
	}
	return nd.webChatStoreFn()
}

// persistsViaInbox reports whether the notifier itself must write the inbox
// row for sub. Without a broker it always does. With a broker, the broker's
// deliverToUser persists the published message instead — except for a
// federated (non-UUID) subscriber: deliverToUser cannot resolve a DM
// conversation for a non-UUID principal and drops the message, whereas
// createInboxMessage carries the exemption for this population. The rule is
// canPersistUserDM, shared with deliverToUser.
func (nd *NotificationDispatcher) persistsViaInbox(sub *store.NotificationSubscription) bool {
	if nd.brokerProxy == nil {
		return true
	}
	return !canPersistUserDM(sub.SubscriberID)
}

// notificationMessageBody picks the body for a user notification message.
// Actionable notifications carry the agent's current message (the raw
// question); everything else uses the formatted notification text. Shared by
// the inbox and broker paths so whichever one persists stores the same body.
func notificationMessageBody(notif *store.Notification, agent *store.Agent) string {
	if agent.Message != "" && strings.EqualFold(notif.Status, "WAITING_FOR_INPUT") {
		return agent.Message
	}
	return notif.Message
}

// dispatchToBroker publishes a user notification through the message broker
// proxy, whose user-message subscription persists it and emits the SSE event.
// The subscription is ensured first: it is otherwise only created on agent
// lifecycle events, and a publish with no subscriber would lose the inbox row.
// Returns false when the publish definitely did not reach that subscriber, so
// the caller can persist directly instead.
func (nd *NotificationDispatcher) dispatchToBroker(ctx context.Context, sub *store.NotificationSubscription, notif *store.Notification, agent *store.Agent) bool {
	if !nd.brokerProxy.subscribeProjectUserMessages(sub.ProjectID) {
		// No persisting subscriber (proxy stopped, Subscribe failed, or no
		// inprocess spoke): plugins still get the card, the caller writes
		// the row.
		_ = nd.publishToBroker(ctx, sub, notif, agent)
		return false
	}
	return !inProcessPublishFailed(nd.publishToBroker(ctx, sub, notif, agent))
}

// inProcessPublishFailed reports whether err proves the hub's inprocess
// subscribers did not receive the message. A failing plugin spoke
// (FanOutEventBus joins non-observer spoke errors) does not count: inproc
// already queued the message for deliverToUser, and falling back would write
// a second row. A full subscriber buffer is ambiguous (another subscriber
// may be the one that dropped), so it is not proof either.
func inProcessPublishFailed(err error) bool {
	if err == nil || errors.Is(err, eventbus.ErrSubscriberBufferFull) {
		return false
	}
	// ErrEventBusClosed alone covers a bare InProcessEventBus.
	return errors.Is(err, eventbus.ErrInProcessPublish) || errors.Is(err, eventbus.ErrEventBusClosed)
}

// publishToBroker publishes the notification on the user-message topic so a
// broker plugin can render it (e.g., as a rich interactive card in a chat app).
// Errors are logged and returned; they do not affect the notification pipeline.
func (nd *NotificationDispatcher) publishToBroker(ctx context.Context, sub *store.NotificationSubscription, notif *store.Notification, agent *store.Agent) error {
	msgType := notificationMessageType(notif.Status)
	structuredMsg := messages.NewNotification(
		"agent:"+agent.Slug,
		"user:"+sub.SubscriberID,
		notificationMessageBody(notif, agent),
		msgType,
	)
	structuredMsg.SenderID = agent.ID
	structuredMsg.RecipientID = sub.SubscriberID
	structuredMsg.Status = strings.ToUpper(notif.Status)

	if err := nd.brokerProxy.PublishUserMessage(withNotificationID(ctx, notif.ID), sub.ProjectID, sub.SubscriberID, structuredMsg); err != nil {
		nd.log.Error("Failed to dispatch notification through broker",
			"subscriberID", sub.SubscriberID, "notificationID", notif.ID, "error", err)
		return err
	}
	nd.log.Info("Notification dispatched to user via broker",
		"subscriberID", sub.SubscriberID, "notificationID", notif.ID)
	return nil
}

// createInboxMessage persists an inbox Message for a user notification so
// that it appears in the user's message feed alongside agent conversations.
// This is the non-broker path (see persistsViaInbox); when a broker is
// present, the broker's deliverToUser callback handles persistence instead.
func (nd *NotificationDispatcher) createInboxMessage(ctx context.Context, sub *store.NotificationSubscription, notif *store.Notification, agent *store.Agent) {
	msgType := notificationMessageType(notif.Status)
	msgBody := notificationMessageBody(notif, agent)
	projectID := notif.ProjectID
	if projectID == "" {
		projectID = agent.ProjectID
	}

	recordMsg := messages.StructuredMessage{
		Sender:      "agent:" + agent.Slug,
		SenderID:    agent.ID,
		Recipient:   "user:" + sub.SubscriberID,
		RecipientID: sub.SubscriberID,
		Msg:         msgBody,
		Type:        msgType,
	}

	// One message record per direct-to-inbox notification (ptone/scion#4650):
	// the success path below writes it once persisted; an early return writes
	// it here so the notification still appears once.
	recorded := false
	defer func() {
		if recorded || nd.messageLog == nil {
			return
		}
		attrs := []any{
			"agent_id", agent.ID,
			"agent_name", agent.Name,
			"project_id", projectID,
			"notification_id", notif.ID,
			"source", "notification-inbox",
			"persisted", false,
		}
		attrs = append(attrs, recordMsg.LogAttrs()...)
		nd.messageLog.Info("user notification handed to inbox", attrs...)
	}()

	storeMsg := &store.Message{
		ID:          api.NewUUID(),
		ProjectID:   notif.ProjectID,
		Sender:      "agent:" + agent.Slug,
		SenderID:    agent.ID,
		Recipient:   "user:" + sub.SubscriberID,
		RecipientID: sub.SubscriberID,
		Msg:         msgBody,
		Type:        msgType,
		AgentID:     agent.ID,
		// This persist *is* the delivery; Ent defaults dispatch_state to
		// "pending" if left unset (nc-promote-busy).
		DispatchState: store.MessageDispatchDispatched,
		CreatedAt:     time.Now(),
	}

	// Phase 5 dual-write: resolve-or-create DM conversation for inbox notification messages.
	//
	// G2 EXCEPTION — federated subscriber skip stays non-fatal.
	// SubscriberID may be a slug or federated identity rather than a UUID;
	// DMConversationKey requires valid UUIDs for both parties. Denying here
	// means federated users stop receiving notifications entirely. The
	// federated population is counted by the G1 attribution report and blocks
	// the flip at the OPERATOR level; it must not deny per-request.
	if _, parseErr := uuid.Parse(sub.SubscriberID); parseErr != nil {
		nd.log.Warn("skipping DM conversation resolution for inbox message: subscriber ID not a UUID (federated subscriber — G2 exempt)",
			"subscriber_id", sub.SubscriberID, "notification_id", notif.ID)
	} else {
		convResult, convErr := messaging.ResolveOrCreateDMConversation(ctx, nd.store, nd.store, nd.log,
			"agent", agent.ID, "user", sub.SubscriberID)
		if convErr != nil {
			messaging.WriteDenialMetrics.Inc("notif.inbox")
			nd.log.Error("conversation resolution failed for inbox notification",
				"notification_id", notif.ID, "subscriber_id", sub.SubscriberID, "error", convErr)
			return
		} else {
			storeMsg.ConversationID = convResult.ConversationID
			recordMsg.ConversationID = convResult.ConversationID
		}
	}

	if err := nd.store.CreateMessage(ctx, storeMsg); err != nil {
		nd.log.Error("Failed to persist inbox message for notification",
			"notificationID", notif.ID, "subscriberID", sub.SubscriberID, "error", err)
		return
	}

	stampUserMessageWatermarks(ctx, nd.currentWebChatStore(), nd.store, storeMsg, nd.log)
	nd.events.PublishUserMessage(ctx, storeMsg, nil, nil)
	if nd.messageLog != nil {
		attrs := []any{
			"agent_id", agent.ID,
			"agent_name", agent.Name,
			"project_id", projectID,
			"notification_id", notif.ID,
			"message_id", storeMsg.ID,
			"source", "notification-inbox",
		}
		attrs = append(attrs, recordMsg.LogAttrs()...)
		nd.messageLog.Info("user notification delivered to inbox", attrs...)
		recorded = true
	}
	nd.log.Debug("Inbox message created for notification",
		"notificationID", notif.ID, "messageID", storeMsg.ID, "subscriberID", sub.SubscriberID)
}

// Chat messages (mentions, DMs) do not create notification rows: the
// bell carries agent events only. Clients derive chat alerts from the
// chat SSE stream (chat message and read-state events) instead.

// NotificationStatusHarnessError is the notification trigger and status of a
// running agent whose harness reported a turn-ending model, API or auth
// error (activity harness_error, ptone/scion#7858). It is distinct from
// ERROR, which matches only phase error (the harness process is dead).
const NotificationStatusHarnessError = "HARNESS_ERROR"

// NotificationStatusQuotaExhausted is the notification trigger and status of a
// running agent whose model API calls failed with HTTP 429 /
// RESOURCE_EXHAUSTED quota or rate-limit exhaustion (activity quota_exhausted,
// ptone/scion#8911).
const NotificationStatusQuotaExhausted = "QUOTA_EXHAUSTED"

// NotificationStatusDegenerateOutput is the notification trigger and status of
// a running agent whose harness emitted degenerate repeated-token output
// (activity degenerate_output, ptone/scion#8368).
const NotificationStatusDegenerateOutput = "DEGENERATE_OUTPUT"

// NotificationStatusResumed is the notification trigger and status of a
// suspended agent that was resumed to handle an inbound message
// (ptone/scion#11244).
const NotificationStatusResumed = "RESUMED"

// resumedDispatchTimeout bounds the background delivery of one wake-resume
// notification (matching haltedDispatchTimeout).
const resumedDispatchTimeout = 5 * time.Minute

// WakeResumeCause describes why a suspended agent was resumed to handle
// inbound work, for the RESUMED notification (ptone/scion#11244).
type WakeResumeCause struct {
	// MessageID is the persisted hub message ID that woke the agent, when known.
	MessageID string
	// Sender is the human-readable sender identifier (e.g. "agent:lead" or
	// "user:alice@example.com"), when known.
	Sender string
	// Kind describes non-DM inbound work when no specific message ID is
	// available (e.g. "a parked notification", "a scheduled message").
	Kind string
}

type wakeResumeCauseKey struct{}

// withWakeResumeCause attaches cause to ctx so wakeAgentForDMAuthorized can
// include why the agent resumed in its RESUMED notification.
func withWakeResumeCause(ctx context.Context, cause WakeResumeCause) context.Context {
	if cause.MessageID == "" && cause.Sender == "" && cause.Kind == "" {
		return ctx
	}
	return context.WithValue(ctx, wakeResumeCauseKey{}, cause)
}

// wakeResumeCauseFromContext returns the WakeResumeCause attached to ctx,
// falling back to dispatchMessageIDFromContext when present.
func wakeResumeCauseFromContext(ctx context.Context) WakeResumeCause {
	if ctx == nil {
		return WakeResumeCause{}
	}
	var cause WakeResumeCause
	if v, ok := ctx.Value(wakeResumeCauseKey{}).(WakeResumeCause); ok {
		cause = v
	}
	if cause.MessageID == "" {
		cause.MessageID = dispatchMessageIDFromContext(ctx)
	}
	return cause
}

func wakeSenderLabel(id Identity) string {
	if id == nil {
		return ""
	}
	if u, ok := id.(UserIdentity); ok {
		if email := u.Email(); email != "" {
			return "user:" + email
		}
		if name := u.DisplayName(); name != "" {
			return "user:" + name
		}
		if uid := u.ID(); uid != "" {
			return "user:" + uid
		}
	}
	if id.ID() != "" {
		return id.ID()
	}
	return ""
}

// onAgentResumedForMessage emits a distinct RESUMED notification in the
// background when a suspended agent is woken to handle inbound work
// (ptone/scion#11244).
func (s *Server) onAgentResumedForMessage(ctx context.Context, agent *store.Agent, cause WakeResumeCause) {
	if s == nil || agent == nil || agent.ID == "" {
		return
	}
	s.mu.RLock()
	nd := s.notificationDispatcher
	s.mu.RUnlock()
	if nd == nil {
		return
	}
	snapshot := *agent
	go func() {
		defer func() {
			if rec := recover(); rec != nil {
				s.agentLifecycleLog.Error("resumed agent notification panicked",
					"agent_id", snapshot.ID, "panic_type", fmt.Sprintf("%T", rec))
			}
		}()
		dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), resumedDispatchTimeout)
		defer cancel()
		nd.dispatchResumed(dctx, &snapshot, cause)
	}()
}

// dispatchResumed sends a RESUMED notification to every subscriber watching
// NotificationStatusResumed for agent (agent-scoped or project-scoped),
// deduplicated per subscriber. Last-status dedup is not consulted because an
// agent may be suspended and resumed multiple times across its lifetime.
func (nd *NotificationDispatcher) dispatchResumed(ctx context.Context, agent *store.Agent, cause WakeResumeCause) {
	if nd == nil || agent == nil || agent.ID == "" {
		return
	}
	if nd.watchedAgentDeletedOrDeleting(ctx, agent.ID) {
		return
	}
	agentSubs, err := nd.store.GetNotificationSubscriptions(ctx, agent.ID)
	if err != nil {
		nd.log.Error("Failed to get agent notification subscriptions for resumed agent",
			"agent_id", agent.ID, "error", err)
		agentSubs = nil
	}
	var projectSubs []store.NotificationSubscription
	if agent.ProjectID != "" {
		projectSubs, err = nd.store.GetNotificationSubscriptionsByProjectScope(ctx, agent.ProjectID)
		if err != nil {
			nd.log.Error("Failed to get project notification subscriptions for resumed agent",
				"project_id", agent.ProjectID, "error", err)
			projectSubs = nil
		}
	}
	allSubs := append(agentSubs, projectSubs...)
	if len(allSubs) == 0 {
		return
	}

	evt := AgentStatusEvent{
		AgentID:   agent.ID,
		ProjectID: agent.ProjectID,
		Phase:     string(state.PhaseRunning),
		Activity:  NotificationStatusResumed,
	}
	message := formatResumedNotificationMessage(agent, cause)
	seen := make(map[string]bool)
	for i := range allSubs {
		sub := &allSubs[i]
		dedupeKey := sub.SubscriberType + ":" + sub.SubscriberID
		if seen[dedupeKey] || !sub.MatchesActivity(NotificationStatusResumed) {
			continue
		}
		seen[dedupeKey] = true
		nd.storeAndDispatchMessage(ctx, sub, evt, agent, message)
	}
}

// dispatchRepeatedAutoWakeFailure delivers a creator-fallback DELIVERY_FAILED
// notification when repeated notification-sweep auto-wake attempts fail for
// subscriber. Using Phase "" ensures notificationEventStatus selects
// "DELIVERY_FAILED" rather than "suspended".
func (nd *NotificationDispatcher) dispatchRepeatedAutoWakeFailure(ctx context.Context, subscriber *store.Agent, message string) {
	if nd == nil || subscriber == nil || subscriber.ID == "" || subscriber.CreatedBy == "" {
		return
	}
	sub := nd.resolveThirdPartyCreatorSubscription(ctx, subscriber, "DELIVERY_FAILED", false)
	if sub == nil {
		return
	}
	evt := AgentStatusEvent{
		AgentID:   subscriber.ID,
		ProjectID: subscriber.ProjectID,
		Activity:  "DELIVERY_FAILED",
	}
	nd.storeAndDispatchMessage(ctx, sub, evt, subscriber, message)
}

// formatRepeatedAutoWakeFailureMessage formats the notice sent to an agent's
// creator after repeated notification auto-wake failures.
func formatRepeatedAutoWakeFailureMessage(agent *store.Agent, consecutive int, firstFailedAt time.Time, sanitizedReason string) string {
	ts := firstFailedAt.UTC().Truncate(time.Second).Format(time.RFC3339)
	msg := fmt.Sprintf(
		"Repeated auto-wake failures for %s (%d consecutive auto-wake failures since %s); parked notifications cannot be delivered until it resumes (check its runtime broker or run `scion resume %s`)",
		agent.Slug, consecutive, ts, agent.Slug,
	)
	if sanitizedReason != "" {
		msg += ": " + sanitizedReason
	}
	return msg
}

// formatNotificationMessage formats a notification message based on agent state and status.
func formatNotificationMessage(agent *store.Agent, status string) string {
	upper := strings.ToUpper(status)
	switch upper {
	case "COMPLETED":
		msg := fmt.Sprintf("%s has reached a state of COMPLETED", agent.Slug)
		if agent.TaskSummary != "" {
			msg += ": " + agent.TaskSummary
		}
		return msg
	case "WAITING_FOR_INPUT":
		msg := fmt.Sprintf("%s is WAITING_FOR_INPUT", agent.Slug)
		if agent.Message != "" {
			msg += ": " + agent.Message
		}
		return msg
	case "IDLE":
		// Pre-idle or unrelated status messages (startup/refusal/error text)
		// are stale and would mislead, matching STALLED (ptone/scion#11061).
		return fmt.Sprintf("%s is IDLE", agent.Slug)
	case "LIMITS_EXCEEDED":
		msg := fmt.Sprintf("%s has reached a state of LIMITS_EXCEEDED", agent.Slug)
		if agent.Message != "" {
			msg += ": " + agent.Message
		}
		return msg
	case "STALLED":
		// Pre-stall messages ("Ready", "Harness started") are stale and would
		// mislead, so only the stall detector's no-hook-since-start hint is
		// included (ptone/scion#4556).
		msg := fmt.Sprintf("%s has STALLED", agent.Slug)
		if agent.StalledFromActivity != "" {
			msg += " (was " + agent.StalledFromActivity + ")"
		}
		if !agent.LastActivityEvent.IsZero() {
			since := agent.LastActivityEvent
			if !agent.StartedAt.IsZero() && agent.StartedAt.After(since) {
				since = agent.StartedAt
			}
			msg += ": no activity for " + formatStallAge(time.Since(since))
			if agent.Message == state.StalledNoHookActivityHint {
				msg += " (" + agent.Message + ")"
			}
		} else if agent.Message == state.StalledNoHookActivityHint {
			msg += ": " + agent.Message
		}
		return msg
	case NotificationStatusHarnessError:
		msg := fmt.Sprintf("%s has a HARNESS_ERROR (harness alive; a new message retries)", agent.Slug)
		if agent.Message != "" {
			msg += ": " + agent.Message
		}
		return msg
	case NotificationStatusQuotaExhausted:
		msg := fmt.Sprintf("%s hit model quota/rate limit (QUOTA_EXHAUSTED; harness alive; retry later or run `scion reincarnate %s --harness <other>`)", agent.Slug, agent.Slug)
		if agent.Message != "" {
			msg += ": " + agent.Message
		}
		return msg
	case NotificationStatusDegenerateOutput:
		msg := fmt.Sprintf("%s emitted degenerate repeated-token output (DEGENERATE_OUTPUT; harness alive; sending \"continue\" rarely recovers — stop or run `scion reincarnate %s`)", agent.Slug, agent.Slug)
		if agent.Message != "" {
			msg += ": " + agent.Message
		}
		return msg
	case "ERROR":
		msg := fmt.Sprintf("%s has reached a state of ERROR", agent.Slug)
		if agent.Message != "" {
			msg += ": " + agent.Message
		}
		return msg
	case "DELETED":
		return fmt.Sprintf("%s has been DELETED", agent.Slug)
	case NotificationStatusHalted:
		return haltedNotificationMessage(agent)
	case NotificationStatusResumed:
		return formatResumedNotificationMessage(agent, WakeResumeCause{})
	case "DELIVERY_FAILED":
		msg := fmt.Sprintf("Message delivery to %s failed", agent.Slug)
		if agent.Message != "" {
			msg += ": " + agent.Message
		}
		return msg
	default:
		return fmt.Sprintf("%s has reached status: %s", agent.Slug, upper)
	}
}

// formatResumedNotificationMessage formats a RESUMED notification explaining
// why a suspended agent was woken (ptone/scion#11244).
func formatResumedNotificationMessage(agent *store.Agent, cause WakeResumeCause) string {
	switch {
	case cause.MessageID != "" && cause.Sender != "":
		return fmt.Sprintf("%s RESUMED to handle message %s from %s", agent.Slug, cause.MessageID, cause.Sender)
	case cause.MessageID != "":
		return fmt.Sprintf("%s RESUMED to handle message %s", agent.Slug, cause.MessageID)
	case cause.Kind != "" && cause.Sender != "":
		return fmt.Sprintf("%s RESUMED to handle %s from %s", agent.Slug, cause.Kind, cause.Sender)
	case cause.Kind != "":
		return fmt.Sprintf("%s RESUMED to handle %s", agent.Slug, cause.Kind)
	case cause.Sender != "":
		return fmt.Sprintf("%s RESUMED to handle a message from %s", agent.Slug, cause.Sender)
	default:
		return fmt.Sprintf("%s RESUMED to handle a message", agent.Slug)
	}
}

// maxAutoSuspendMessageRunes caps the status message appended to an
// auto-suspend notification so long harness or API errors stay concise.
const maxAutoSuspendMessageRunes = 200

// autoSuspendActivityUsesMessage reports whether agent.Message describes the
// pre-suspend activity rather than stale startup or pre-idle text.
func autoSuspendActivityUsesMessage(activity string) bool {
	switch state.Activity(activity) {
	case state.ActivityQuotaExhausted,
		state.ActivityHarnessError,
		state.ActivityDegenerateOutput,
		state.ActivityBlocked,
		state.ActivityWaitingForInput,
		state.ActivityLimitsExceeded,
		state.ActivityCrashed:
		return true
	default:
		return false
	}
}

// normalizeAutoSuspendActivity returns the lowercase pre-suspend activity to
// name in an auto-suspend notice, or "" when absent or redundant with reason.
func normalizeAutoSuspendActivity(agent *store.Agent, reason state.SuspendReason, preActivity string) string {
	act := strings.ToLower(strings.TrimSpace(preActivity))
	if act == "" && agent != nil {
		act = strings.ToLower(strings.TrimSpace(agent.Activity))
	}
	if act == string(state.ActivityStalled) && agent != nil {
		if from := strings.ToLower(strings.TrimSpace(agent.StalledFromActivity)); from != "" {
			act = from
		}
	}
	if act == "" || act == string(reason) {
		return ""
	}
	return act
}

// truncateNotificationDetail collapses whitespace and bounds msg to maxRunes.
func truncateNotificationDetail(msg string, maxRunes int) string {
	collapsed := strings.Join(strings.Fields(msg), " ")
	if collapsed == "" || maxRunes <= 0 {
		return ""
	}
	runes := []rune(collapsed)
	if len(runes) <= maxRunes {
		return collapsed
	}
	if maxRunes <= 3 {
		return string(runes[:maxRunes])
	}
	return string(runes[:maxRunes-3]) + "..."
}

// formatSuspendedNotificationMessage formats a SUSPENDED notification.
// Automatic suspensions (idle or stalled) get a dedicated notice naming the
// reason, the threshold that triggered it (when known), the pre-suspend
// activity when distinct from the suspend reason (e.g. quota_exhausted,
// harness_error, blocked), how to resume the agent ("any message wakes it"
// when lifecycle.idle_suspend auto-wake is active, otherwise explicit
// `scion resume <slug>`), and a bounded status message when relevant. Manual
// and other suspensions keep the existing generic notice.
func formatSuspendedNotificationMessage(agent *store.Agent, reason state.SuspendReason, threshold time.Duration, autoWakes bool, preActivity string) string {
	switch reason {
	case state.SuspendReasonIdle, state.SuspendReasonStalled:
		wakeHint := fmt.Sprintf("resume with 'scion resume %s'", agent.Slug)
		if autoWakes {
			wakeHint = "any message wakes it"
		}
		clause := string(reason)
		if dur := formatNotificationThreshold(threshold); dur != "" {
			clause += " for " + dur
		}
		act := normalizeAutoSuspendActivity(agent, reason, preActivity)
		if act != "" {
			clause += " after " + act
		}
		msg := fmt.Sprintf("%s was automatically SUSPENDED (%s; %s)", agent.Slug, clause, wakeHint)
		if autoSuspendActivityUsesMessage(act) && agent != nil {
			if detail := truncateNotificationDetail(agent.Message, maxAutoSuspendMessageRunes); detail != "" {
				msg += ": " + detail
			}
		}
		return msg
	case state.SuspendReasonBudgetExhausted:
		return fmt.Sprintf("%s was SUSPENDED (token budget exhausted; resume with 'scion resume %s' after override, cap raise, or window reset)", agent.Slug, agent.Slug)
	default:
		return fmt.Sprintf("%s has reached status: SUSPENDED", agent.Slug)
	}
}

// formatNotificationThreshold formats a configured threshold duration cleanly
// for notification text (e.g. "15m", "5m", "1h30m", "2m30s", "30s").
func formatNotificationThreshold(d time.Duration) string {
	if d <= 0 {
		return ""
	}
	if d >= time.Minute && d%time.Minute != 0 {
		return d.Truncate(time.Second).String()
	}
	return formatStallAge(d)
}

// formatStallAge renders how long a stalled agent has had no activity, in
// whole minutes ("6m", "1h5m"), or seconds under a minute.
func formatStallAge(d time.Duration) string {
	if d < time.Minute {
		if d < 0 {
			d = 0
		}
		return fmt.Sprintf("%ds", int(d/time.Second))
	}
	d = d.Truncate(time.Minute)
	if d < time.Hour {
		return fmt.Sprintf("%dm", int(d/time.Minute))
	}
	h := int(d / time.Hour)
	m := int((d % time.Hour) / time.Minute)
	if m == 0 {
		return fmt.Sprintf("%dh", h)
	}
	return fmt.Sprintf("%dh%dm", h, m)
}
