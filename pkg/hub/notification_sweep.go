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
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/util/logging"
)

// notificationDispatchSweepHandler returns a recurring handler that queries for
// undispatched agent notifications and re-attempts delivery. Registered as a
// RecurringSingleton guarded by LockNotificationDispatchSweep. This is the
// backstop for notifications that could not be dispatched because the
// subscriber agent had no RuntimeBrokerID, no dispatcher was available, or the
// delivery attempt failed.
func (s *Server) notificationDispatchSweepHandler() func(ctx context.Context) {
	return func(ctx context.Context) {
		ctx, cancel := context.WithTimeout(ctx, notificationRetryPassTimeout)
		defer cancel()

		if s.notificationDispatcher == nil {
			return
		}

		// Expire what can no longer be retried before selecting what can:
		// pending notifications past notificationRetryMaxAge end as failed
		// with reason expired, including ones the query below never selects
		// (a suspended subscriber, or one with no runtime broker), so none
		// stays pending forever.
		expired, err := s.store.ExpireStaleAgentNotifications(ctx, s.autoWakes.clock().Add(-notificationRetryMaxAge))
		if err != nil {
			s.agentLifecycleLog.Error("notification-dispatch-sweep: expiry failed", "error", err)
		} else if expired > 0 {
			s.agentLifecycleLog.Info("notification-dispatch-sweep: expired undelivered notifications",
				"count", expired, "maxAge", notificationRetryMaxAge)
		}

		// Parked notifications of subscribers the hub suspended: wake them
		// in the background (a primary dispatch's wake may have failed, or
		// the hub restarted meanwhile); the drain after each wake delivers.
		s.autoWakeParkedNotificationSubscribers(ctx)

		notifs, err := s.store.GetUndispatchedAgentNotifications(ctx, "")
		if err != nil {
			s.agentLifecycleLog.Error("notification-dispatch-sweep: query failed", "error", err)
			return
		}
		if len(notifs) == 0 {
			return
		}

		s.agentLifecycleLog.Info("notification-dispatch-sweep: found undispatched",
			"count", len(notifs))

		// Notifications are processed sequentially under the handler's 30s
		// timeout. This is acceptable because: (1) the batch is capped at 100,
		// (2) each attempt is fast when the broker is reachable (CAS + one
		// RPC), (3) retryBatch skips a broker for the rest of the pass once it
		// is found unreachable, and (4) the sweep is a backstop — the
		// broker-connect hook handles the latency-sensitive path. If
		// sequential processing becomes a bottleneck under sustained load,
		// consider bounded concurrency.
		s.notificationDispatcher.retryBatch(ctx, notifs, nil)
	}
}

// defaultNotificationRetention is how long acknowledged notifications and
// terminal-failed agent notifications are kept before PurgeStaleNotifications
// removes them. Variable so tests can override it.
var defaultNotificationRetention = 30 * 24 * time.Hour

// defaultUnacknowledgedNotificationRetention is how long unacknowledged
// notifications are kept before PurgeStaleNotifications removes them. Longer
// than defaultNotificationRetention so unread user notifications remain visible
// for a generous window while still bounding table growth. Variable so tests
// can override it.
var defaultUnacknowledgedNotificationRetention = 90 * 24 * time.Hour

// notificationOrphanGCHandler returns a recurring handler that deletes
// acknowledged notifications whose agent and subscription are both gone,
// purges stale acknowledged / terminal-failed agent notifications older than
// defaultNotificationRetention, and purges unacknowledged notifications older
// than defaultUnacknowledgedNotificationRetention. Registered as a
// RecurringSingleton guarded by LockNotificationOrphanGC.
func (s *Server) notificationOrphanGCHandler() func(ctx context.Context) {
	return func(ctx context.Context) {
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()

		purged, err := s.store.PurgeOrphanedNotifications(ctx)
		if err != nil {
			s.agentLifecycleLog.Error("notification-orphan-gc: purge failed", "error", err)
		} else if purged > 0 {
			s.agentLifecycleLog.Info("notification-orphan-gc: purged notifications",
				"count", purged)
		}

		now := time.Now()
		stalePurged, staleErr := s.store.PurgeStaleNotifications(
			ctx,
			now.Add(-defaultNotificationRetention),
			now.Add(-defaultUnacknowledgedNotificationRetention),
		)
		if staleErr != nil {
			s.agentLifecycleLog.Error("notification-orphan-gc: stale retention purge failed", "error", staleErr)
		} else if stalePurged > 0 {
			s.agentLifecycleLog.Info("notification-orphan-gc: purged stale notifications",
				"count", stalePurged)
		}
	}
}

// drainUndispatchedNotifications delivers undispatched notifications for agents
// on the given broker. Called as a goroutine from markBrokerOnline for sub-second
// delivery when a broker first connects.
func (s *Server) drainUndispatchedNotifications(ctx context.Context, brokerID string) {
	ctx, cancel := context.WithTimeout(ctx, notificationRetryPassTimeout)
	defer cancel()

	if s.notificationDispatcher == nil {
		return
	}

	notifs, err := s.store.GetUndispatchedAgentNotifications(ctx, brokerID)
	if err != nil {
		s.agentLifecycleLog.Error("broker-connect notification drain: query failed",
			"brokerID", brokerID, "error", err)
		return
	}
	if len(notifs) == 0 {
		return
	}

	s.agentLifecycleLog.Info("broker-connect notification drain: delivering",
		"brokerID", brokerID, "count", len(notifs))

	s.notificationDispatcher.retryBatch(ctx, notifs, s.brokerWork.closing)
}

// notificationRetryPassTimeout is the budget of one sweep or broker-connect
// drain pass.
const notificationRetryPassTimeout = 30 * time.Second

// retryDispatchAttemptTimeout caps one RetryDispatch delivery attempt. It is
// a variable so tests can shorten it.
//
// Why 2s: the hub decides an unroutable broker at once (ErrMessageDeferred),
// and dispatchWithBrokerRetry then retries with a 500ms backoff that doubles,
// so 2s covers three tries (at 0, 0.5s and 1.5s). Waiting longer only helps a
// broker that comes back within the window, and the broker-connect drain
// already covers that. Each unreachable broker costs one attempt per pass
// (retryBatch skips it afterwards), so a 30s pass can still deliver behind
// about a dozen unreachable brokers.
var retryDispatchAttemptTimeout = 2 * time.Second

// revertClaimTimeout bounds the store write that releases a retry claim.
const revertClaimTimeout = 5 * time.Second

// notificationRetryMaxAge is how old a notification may be and still have a
// failed delivery reverted for another retry. Past it, RetryDispatch gives up:
// the notification stays claimed and is stored with the failed outcome and
// reason expired, and the sweep expires any pending notification older than
// this, attempted or not. The budget is by age, not by attempt count. The
// spacing between sweep attempts is store.NotificationRetryBackoff (5, 10,
// 20 and 40 minutes, then hourly), so this bounds a notification to fewer
// than 30 sweep attempts, plus one per broker-connect drain (the drain
// ignores the backoff). Each attempt is counted in the notification's
// DispatchAttempts.
const notificationRetryMaxAge = 24 * time.Hour

// retryOutcome is the result of one retryDispatch call.
type retryOutcome int

const (
	// retryNotAttempted: no delivery was attempted (the claim was lost or
	// failed, or a lookup or precondition stopped it first).
	retryNotAttempted retryOutcome = iota
	// retryDelivered: the notification was delivered.
	retryDelivered
	// retryFailed: delivery failed with an error that does not show the
	// broker is unreachable.
	retryFailed
	// retryBrokerUnreachable: delivery was deferred until the attempt
	// timed out, or the attempt hit its deadline: the subscriber's broker
	// cannot be reached right now.
	retryBrokerUnreachable
)

// retryBatch runs retryDispatch over notifs in order (oldest first) within
// ctx's budget, shared by the sweep and the broker-connect drain.
//
// It starts no attempt when less than retryDispatchAttemptTimeout is left
// before ctx's deadline: such an attempt could only be cut short by the
// parent deadline, and the rest of the batch is left for the next pass.
// Once a broker is found unreachable, later notifications for subscribers
// on that broker are skipped (without being claimed) for the rest of the
// pass, so a dead broker costs at most one attempt per pass instead of
// blocking newer, deliverable notifications behind it.
//
// stop, if non-nil, is checked before each notification; once it returns
// true no further notification is claimed. The broker-connect drain passes
// the broker work tracker's closing check so it stops claiming once hub
// shutdown begins (ptone/scion#4869).
func (nd *NotificationDispatcher) retryBatch(ctx context.Context, notifs []store.Notification, stop func() bool) {
	skipBrokers := map[string]bool{}
	for i := range notifs {
		if ctx.Err() != nil {
			return
		}
		// Once hub shutdown has begun, claim nothing more; undispatched
		// notifications drain on the next connect (ptone/scion#4869).
		if stop != nil && stop() {
			return
		}
		if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < retryDispatchAttemptTimeout {
			nd.log.Debug("retry: budget below one attempt, leaving the rest for the next pass",
				"remaining", len(notifs)-i)
			return
		}
		// This RuntimeBrokerID read only skips brokers already found
		// unreachable in this pass; it never delivers, so it does not break
		// retryDispatch's hold-before-broker order (ptone/scion#7145).
		if len(skipBrokers) > 0 && skipBrokers[nd.subscriberBrokerID(ctx, &notifs[i])] {
			continue
		}
		if outcome, brokerID := nd.retryDispatch(ctx, &notifs[i]); outcome == retryBrokerUnreachable {
			skipBrokers[brokerID] = true
		}
	}
}

// subscriberBrokerID returns the RuntimeBrokerID of notif's subscriber agent,
// or "" if it cannot be read. It is a read only (no claim); a lookup failure
// returns "" so the caller does not skip, and retryDispatch handles the error.
func (nd *NotificationDispatcher) subscriberBrokerID(ctx context.Context, notif *store.Notification) string {
	subscriber, err := nd.store.GetAgentBySlug(ctx, notif.ProjectID, notif.SubscriberID)
	if err != nil || subscriber == nil {
		return ""
	}
	return subscriber.RuntimeBrokerID
}

// revertClaim releases a retry claim (dispatched back to false) so a future
// sweep can retry the notification. It runs on a context the caller's
// deadline cannot cancel: a delivery attempt can end because that deadline
// passed, and a revert on the expired context would fail and leave the
// notification claimed, undelivered and invisible to the sweep.
//
// The store refuses the revert when another caller has already recorded an
// outcome (a primary dispatch that delivered while this retry's attempt was
// failing, ptone/scion#5030); the row then stays dispatched with that
// outcome, which is the intended result and not an error.
func (nd *NotificationDispatcher) revertClaim(ctx context.Context, notificationID string) {
	nd.revertClaimUntil(ctx, notificationID, time.Time{})
}

// revertClaimUntil is revertClaim with retry backoff: the sweep does not
// claim the notification again before notBefore (zero means at once).
func (nd *NotificationDispatcher) revertClaimUntil(ctx context.Context, notificationID string, notBefore time.Time) {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), revertClaimTimeout)
	defer cancel()
	reverted, err := nd.store.UnmarkNotificationDispatched(rctx, notificationID, notBefore)
	if err != nil {
		nd.log.Error("retry: failed to revert claim", "notificationID", notificationID, "error", err)
		return
	}
	if !reverted {
		nd.log.Debug("retry: claim kept, an outcome is already recorded", "notificationID", notificationID)
	}
}

// recordAttempt counts one delivery attempt on the notification. A failed
// write is logged and does not stop the delivery.
func (nd *NotificationDispatcher) recordAttempt(ctx context.Context, notificationID string) {
	if err := nd.store.RecordNotificationDispatchAttempt(ctx, notificationID); err != nil {
		nd.log.Error("failed to record notification dispatch attempt", "notificationID", notificationID, "error", err)
	}
}

// setOutcome stores the notification's terminal dispatch outcome, with
// reason (a store.NotificationReason* value) for a failed one. Like
// revertClaim it runs on a context the caller's deadline cannot cancel, so an
// attempt that ended at that deadline still records its outcome. The store
// keeps the most informative outcome (ptone/scion#5030): delivered replaces
// failed, and a refused write (failed over any outcome, delivered over
// delivered) is dropped quietly.
func (nd *NotificationDispatcher) setOutcome(ctx context.Context, notificationID, outcome, reason string) {
	octx, cancel := context.WithTimeout(context.WithoutCancel(ctx), revertClaimTimeout)
	defer cancel()
	applied, err := nd.store.SetNotificationDispatchOutcome(octx, notificationID, outcome, reason)
	if err != nil {
		nd.log.Error("failed to record notification dispatch outcome",
			"notificationID", notificationID, "outcome", outcome, "reason", reason, "error", err)
		return
	}
	if !applied {
		nd.log.Debug("notification dispatch outcome already recorded, keeping it",
			"notificationID", notificationID, "outcome", outcome)
	}
}

// RetryDispatch re-attempts delivery of an existing undispatched notification.
// It is an exported wrapper over retryDispatch, used by tests; the periodic
// sweep backstop and the broker-connect drain call retryBatch, which calls
// retryDispatch directly.
//
// Claim-first semantics: ClaimNotificationForDispatch (CAS on dispatched=false)
// is called before delivery to prevent double-dispatch when the sweep and hook
// race on the same notification. If the claim fails (another caller already
// claimed it), this is a no-op. If delivery cannot proceed (no dispatcher, no
// broker, a suspended subscriber, a subscriber whose hold cannot be read) the
// claim is reverted with no attempt counted. A held subscriber's notification
// keeps the claim and is recorded as failed with reason subscriber_held
// (ptone/scion#7145). If the delivery attempt fails, the claim is reverted with
// a retry backoff (store.NotificationRetryBackoff) before which the sweep
// does not claim it again. When it gives up instead (a failed delivery older than
// notificationRetryMaxAge, or a subscription, subscriber or watched agent
// that is gone), the notification stays claimed with the failed outcome and
// a reason (store.NotificationReason*). A
// delivered notification gets the delivered outcome, and every delivery
// attempt is counted in DispatchAttempts.
//
// Delivery is at-least-once: any delivery error is retried, including an
// ambiguous one (a transport error after the request was sent, or the attempt
// timeout cancelling an in-flight request), so a subscriber can occasionally
// receive the same notification twice. That is a deliberate choice for
// state-change notifications, where a duplicate is cheaper than a lost one.
func (nd *NotificationDispatcher) RetryDispatch(ctx context.Context, notif *store.Notification) {
	nd.retryDispatch(ctx, notif)
}

// subscriberSuspended reports whether a subscriber agent is suspended: its
// record is kept but it has no running agent, so nothing can be delivered
// to it until it is resumed.
func subscriberSuspended(subscriber *store.Agent) bool {
	return state.Phase(subscriber.Phase) == state.PhaseSuspended
}

// retrySubscription returns the subscription a retry delivers notif for:
// the stored subscription, or, for a notification sent to an agent's
// creator without one (store.CreatorFallbackSubscriptionID), one rebuilt
// from the notification's own subscriber and project.
func retrySubscription(ctx context.Context, s store.Store, notif *store.Notification) (*store.NotificationSubscription, error) {
	if notif.SubscriptionID == store.CreatorFallbackSubscriptionID {
		return &store.NotificationSubscription{
			ID:             notif.SubscriptionID,
			SubscriberType: notif.SubscriberType,
			SubscriberID:   notif.SubscriberID,
			ProjectID:      notif.ProjectID,
		}, nil
	}
	return s.GetNotificationSubscription(ctx, notif.SubscriptionID)
}

// retryDispatch implements RetryDispatch and reports its outcome. brokerID is
// the subscriber's RuntimeBrokerID when a delivery was attempted, else "".
func (nd *NotificationDispatcher) retryDispatch(ctx context.Context, notif *store.Notification) (outcome retryOutcome, brokerID string) {
	// 1. Claim: atomically mark dispatched (CAS: WHERE dispatched = false).
	claimed, err := nd.store.ClaimNotificationForDispatch(ctx, notif.ID)
	if err != nil {
		nd.log.Error("retry: claim failed", "id", notif.ID, "error", err)
		return retryNotAttempted, ""
	}
	if !claimed {
		return retryNotAttempted, "" // another caller (sweep or hook) already claimed this one
	}

	// 2. Look up subscription context. A creator notification sent with no
	// subscription (store.CreatorFallbackSubscriptionID) carries its
	// subscriber itself.
	sub, err := retrySubscription(ctx, nd.store, notif)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			// Subscription permanently deleted — leave claimed so the sweep
			// does not retry this notification every 5 minutes forever.
			nd.log.Warn("retry: subscription deleted, leaving claimed",
				"subscriptionID", notif.SubscriptionID, "notificationID", notif.ID)
			nd.setOutcome(ctx, notif.ID, store.NotificationOutcomeFailed, store.NotificationReasonSubscriptionGone)
		} else {
			// Transient error (DB timeout, connection issue) — revert claim
			// so a future sweep can retry once the store is reachable again.
			nd.log.Warn("retry: subscription lookup failed, reverting claim",
				"subscriptionID", notif.SubscriptionID, "notificationID", notif.ID, "error", err)
			nd.revertClaim(ctx, notif.ID)
		}
		return retryNotAttempted, ""
	}
	if sub == nil {
		nd.log.Error("retry: subscription lookup returned nil with no error", "subscriptionID", notif.SubscriptionID)
		nd.revertClaim(ctx, notif.ID)
		return retryNotAttempted, ""
	}

	// 3. Look up subscriber agent.
	subscriber, err := nd.store.GetAgentBySlug(ctx, sub.ProjectID, sub.SubscriberID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			// Subscriber is permanently deleted — leave claimed so the sweep
			// does not retry this notification every 5 minutes forever.
			nd.log.Warn("retry: subscriber agent deleted, leaving claimed",
				"subscriberID", sub.SubscriberID, "notificationID", notif.ID)
			nd.setOutcome(ctx, notif.ID, store.NotificationOutcomeFailed, store.NotificationReasonSubscriberGone)
		} else {
			// Transient error (DB timeout, connection issue) — revert claim
			// so a future sweep can retry once the store is reachable again.
			nd.log.Warn("retry: subscriber lookup failed, reverting claim",
				"subscriberID", sub.SubscriberID, "notificationID", notif.ID, "error", err)
			nd.revertClaim(ctx, notif.ID)
		}
		return retryNotAttempted, ""
	}
	if subscriber == nil {
		nd.log.Error("retry: subscriber lookup returned nil with no error", "subscriberID", sub.SubscriberID)
		nd.revertClaim(ctx, notif.ID)
		return retryNotAttempted, ""
	}

	// A held subscriber gets no notice (ptone/scion#7145), whatever its
	// phase. This check comes BEFORE the suspended check and before any use
	// of the subscriber's runtime broker (the sweep query selects a held
	// subscriber's notifications even when it is suspended or has no
	// broker): the claim is kept and the notification is recorded as
	// failed with reason subscriber_held, with no delivery attempt. When
	// the hold cannot be read nothing is delivered and the claim is
	// reverted, so a later pass checks it again.
	switch noticeHoldOf(ctx, nd.store, noticeLogger(nd.messageLog, nd.log), subscriber, heldNoticeNotification) {
	case noticeHeld:
		nd.setOutcome(ctx, notif.ID, store.NotificationOutcomeFailed, store.NotificationReasonSubscriberHeld)
		return retryNotAttempted, ""
	case noticeHoldUnknown:
		nd.revertClaim(ctx, notif.ID)
		return retryNotAttempted, ""
	}

	// A suspended subscriber has no running agent to deliver to. Its
	// notifications stay pending (parked) with no attempt counted: the sweep
	// query leaves them out until the agent leaves the suspended phase, and
	// the sweep expires them at notificationRetryMaxAge. Reaching here means
	// the agent was suspended after the query selected the row.
	if subscriberSuspended(subscriber) {
		nd.log.Debug("retry: subscriber is suspended, reverting claim",
			"subscriberID", sub.SubscriberID, "notificationID", notif.ID)
		nd.revertClaim(ctx, notif.ID)
		nd.offerAutoWake(subscriber)
		return retryNotAttempted, ""
	}

	// 4. Check preconditions for delivery.
	dispatcher := nd.getDispatcher()
	if dispatcher == nil {
		nd.log.Warn("retry: no dispatcher available, reverting claim",
			"notificationID", notif.ID)
		nd.revertClaim(ctx, notif.ID)
		return retryNotAttempted, ""
	}

	if subscriber.RuntimeBrokerID == "" {
		nd.log.Debug("retry: subscriber has no broker, reverting claim",
			"subscriberID", sub.SubscriberID, "notificationID", notif.ID)
		nd.revertClaim(ctx, notif.ID)
		return retryNotAttempted, ""
	}

	// 5. Resolve watched agent for the structured message.
	watchedAgent, err := nd.store.GetAgent(ctx, notif.AgentID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			// Watched agent permanently deleted — leave claimed (no point retrying).
			nd.log.Warn("retry: watched agent deleted, leaving claimed",
				"agentID", notif.AgentID, "notificationID", notif.ID)
			nd.setOutcome(ctx, notif.ID, store.NotificationOutcomeFailed, store.NotificationReasonWatchedAgentGone)
		} else {
			// Transient error — revert claim so a future sweep can retry.
			nd.log.Warn("retry: watched agent lookup failed, reverting claim",
				"agentID", notif.AgentID, "notificationID", notif.ID, "error", err)
			nd.revertClaim(ctx, notif.ID)
		}
		return retryNotAttempted, ""
	}
	if watchedAgent == nil {
		nd.log.Error("retry: watched agent lookup returned nil with no error", "agentID", notif.AgentID)
		nd.revertClaim(ctx, notif.ID)
		return retryNotAttempted, ""
	}
	if !strings.EqualFold(notif.Status, "DELETED") && deletedOrDeleteHeld(watchedAgent) {
		// Watched agent is soft-deleted or being deleted — drop non-DELETED
		// state-change notices so subscribers do not receive stale notices
		// after deletion (ptone/scion#11505).
		nd.log.Info("retry: watched agent deleted or being deleted, leaving claimed",
			"agentID", notif.AgentID, "notificationID", notif.ID,
			"status", notif.Status, "deletion_state", watchedAgent.DeletionState)
		nd.setOutcome(ctx, notif.ID, store.NotificationOutcomeFailed, store.NotificationReasonWatchedAgentGone)
		return retryNotAttempted, ""
	}

	// 6. Build and deliver.
	// N.B. notif.Status is already uppercase (set by storeAndDispatch).
	msgType := notificationMessageType(notif.Status)
	structuredMsg := messages.NewNotification(
		"agent:"+watchedAgent.Slug,
		"agent:"+subscriber.Slug,
		notif.Message,
		msgType,
	)
	structuredMsg.SenderID = watchedAgent.ID
	structuredMsg.RecipientID = subscriber.ID
	structuredMsg.Status = notif.Status

	// Cap this attempt so one unreachable broker (dispatchWithBrokerRetry
	// keeps retrying ErrMessageDeferred until ctx ends) cannot use up the
	// whole sweep/drain budget shared by the rest of the batch.
	attemptCtx, cancel := context.WithTimeout(ctx, retryDispatchAttemptTimeout)
	defer cancel()
	brokerID = subscriber.RuntimeBrokerID
	err = dispatchWithBrokerRetry(
		attemptCtx,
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
			nd.log.Debug("retry: subscriber is suspending or suspended, reverting claim",
				"subscriberID", sub.SubscriberID, "notificationID", notif.ID)
			nd.revertClaim(ctx, notif.ID)
			nd.offerAutoWake(subscriber)
			return retryNotAttempted, ""
		}
		var markErr *errDeliveryMarkFailed
		if errors.As(err, &markErr) {
			nd.log.Warn("retry: delivery mark failed before dispatch, reverting claim",
				"notificationID", notif.ID, "subscriberID", sub.SubscriberID, "error", err)
			nd.revertClaim(ctx, notif.ID)
			return retryNotAttempted, ""
		}
		outcome = retryFailed
		// ErrBrokerTimeout: deferred (unroutable) until the attempt timed out.
		// DeadlineExceeded: the broker call itself ran out the attempt.
		// (dispatchWithBrokerRetry never returns ErrMessageDeferred; it
		// retries it.)
		if errors.Is(err, ErrBrokerTimeout) || errors.Is(err, context.DeadlineExceeded) {
			outcome = retryBrokerUnreachable
		}
		// The store always sets CreatedAt; a zero value never gives up.
		if !notif.CreatedAt.IsZero() && time.Since(notif.CreatedAt) > notificationRetryMaxAge {
			// Give up: leave claimed so the sweep stops retrying it, and
			// store it as failed so it is not mistaken for delivered.
			nd.log.Error("retry: delivery failed past max retry age, giving up",
				"notificationID", notif.ID, "subscriberID", sub.SubscriberID,
				"createdAt", notif.CreatedAt, "error", err)
			nd.setOutcome(ctx, notif.ID, store.NotificationOutcomeFailed, store.NotificationReasonExpired)
			return outcome, brokerID
		}
		// Back off before the sweep claims it again. notif.DispatchAttempts
		// was read before this attempt was counted.
		backoff := store.NotificationRetryBackoff(notif.DispatchAttempts + 1)
		nd.log.Warn("retry: delivery failed, reverting claim",
			"notificationID", notif.ID, "subscriberID", sub.SubscriberID,
			"retryIn", backoff, "error", err)
		nd.revertClaimUntil(ctx, notif.ID, time.Now().Add(backoff))
		return outcome, brokerID
	}

	nd.log.Info("retry: notification delivered",
		"notificationID", notif.ID, "subscriberID", sub.SubscriberID,
		"brokerID", subscriber.RuntimeBrokerID)
	nd.setOutcome(ctx, notif.ID, store.NotificationOutcomeDelivered, "")
	// Log to dedicated message audit log if available.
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
		nd.messageLog.Debug("retry: notification message dispatched", logAttrs...)
	}
	return retryDelivered, brokerID
}
