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

package entadapter

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/sqlgraph"
	"entgo.io/ent/schema/field"
	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/agent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/agenthold"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/notification"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/notificationsubscription"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/predicate"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/subscriptiontemplate"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// entDesc returns the Ent ordering option for descending order.
func entDesc() entsql.OrderTermOption { return entsql.OrderDesc() }

// NotificationEventType enumerates the kinds of notification changes that are
// published to a real-time channel (e.g. Postgres LISTEN/NOTIFY).
type NotificationEventType string

const (
	// NotificationEventCreated is published when a notification record is created.
	NotificationEventCreated NotificationEventType = "created"
	// NotificationEventDispatched is published when a notification is claimed for
	// dispatch by exactly one replica (see MarkNotificationDispatched).
	NotificationEventDispatched NotificationEventType = "dispatched"
)

// NotificationEvent describes a change worth broadcasting to other hub replicas
// so they can react in real time (deliver to a connected agent, wake a poller,
// etc.) instead of busy-polling the database.
type NotificationEvent struct {
	Type           NotificationEventType `json:"type"`
	NotificationID string                `json:"notificationId"`
	SubscriberType string                `json:"subscriberType"`
	SubscriberID   string                `json:"subscriberId"`
	ProjectID      string                `json:"projectId"`
}

// NotificationPublisher publishes notification events to a real-time channel.
//
// In a multi-replica Postgres deployment this is implemented on top of
// LISTEN/NOTIFY so a notification created or dispatched on one replica is seen
// immediately by the others. The SQLite / single-process path can leave the
// publisher nil, in which case publishing is a no-op. Publishing is best-effort:
// a publish failure never fails the underlying write.
type NotificationPublisher interface {
	PublishNotification(ctx context.Context, evt NotificationEvent) error
}

// NotificationStore implements store.NotificationStore using Ent ORM.
type NotificationStore struct {
	client    *ent.Client
	publisher NotificationPublisher
}

// NewNotificationStore creates a new Ent-backed NotificationStore. No publisher
// is attached; use WithPublisher to wire LISTEN/NOTIFY for multi-replica
// deployments.
func NewNotificationStore(client *ent.Client) *NotificationStore {
	return &NotificationStore{client: client}
}

// WithPublisher returns a copy of the store that publishes notification events
// through p. Passing nil disables publishing.
func (s *NotificationStore) WithPublisher(p NotificationPublisher) *NotificationStore {
	clone := *s
	clone.publisher = p
	return &clone
}

// publish emits an event best-effort. Errors are intentionally swallowed so the
// real-time fan-out never breaks the durable write path.
func (s *NotificationStore) publish(ctx context.Context, evt NotificationEvent) {
	if s.publisher == nil {
		return
	}
	_ = s.publisher.PublishNotification(ctx, evt)
}

// ----------------------------------------------------------------------------
// Conversions
// ----------------------------------------------------------------------------

// entSubToStore converts an Ent NotificationSubscription to the store model.
func entSubToStore(e *ent.NotificationSubscription) *store.NotificationSubscription {
	sub := &store.NotificationSubscription{
		ID:             e.ID.String(),
		Scope:          e.Scope,
		SubscriberType: e.SubscriberType,
		SubscriberID:   e.SubscriberID,
		ProjectID:      e.ProjectID.String(),
		CreatedAt:      e.Created,
		CreatedBy:      e.CreatedBy,
	}
	if e.AgentID != nil {
		sub.AgentID = e.AgentID.String()
	}
	if e.TriggerActivities != "" {
		_ = json.Unmarshal([]byte(e.TriggerActivities), &sub.TriggerActivities)
	}
	return sub
}

// entNotifToStore converts an Ent Notification to the store model.
func entNotifToStore(e *ent.Notification) *store.Notification {
	return &store.Notification{
		ID:             e.ID.String(),
		SubscriptionID: e.SubscriptionID.String(),
		AgentID:        e.AgentID.String(),
		ProjectID:      e.ProjectID.String(),
		SubscriberType: e.SubscriberType,
		SubscriberID:   e.SubscriberID,
		Status:         e.Status,
		Message:        e.Message,
		Dispatched:     e.Dispatched,
		Acknowledged:   e.Acknowledged,
		CreatedAt:      e.Created,

		DispatchAttempts: e.DispatchAttempts,
		DispatchOutcome:  e.DispatchOutcome,
		DispatchReason:   e.DispatchReason,
		NextAttemptAt:    e.NextAttemptAt,

		Kind:          e.Kind,
		ResourceType:  e.ResourceType,
		ResourceID:    e.ResourceID,
		Excerpt:       e.Excerpt,
		VersionSeq:    e.VersionSeq,
		CommentIndex:  e.CommentIndex,
		ActivitySince: e.ActivitySince,
	}
}

// entTemplateToStore converts an Ent SubscriptionTemplate to the store model.
func entTemplateToStore(e *ent.SubscriptionTemplate) *store.SubscriptionTemplate {
	tmpl := &store.SubscriptionTemplate{
		ID:        e.ID.String(),
		Name:      e.Name,
		Scope:     e.Scope,
		CreatedBy: e.CreatedBy,
	}
	if e.ProjectID != nil {
		tmpl.ProjectID = e.ProjectID.String()
	}
	if e.TriggerActivities != "" {
		_ = json.Unmarshal([]byte(e.TriggerActivities), &tmpl.TriggerActivities)
	}
	return tmpl
}

// marshalTriggers serializes trigger activities to the JSON string stored in the
// dialect-neutral trigger_activities column.
func marshalTriggers(triggers []string) string {
	if triggers == nil {
		triggers = []string{}
	}
	b, _ := json.Marshal(triggers)
	return string(b)
}

// ----------------------------------------------------------------------------
// Notification Subscription Operations
// ----------------------------------------------------------------------------

// CreateNotificationSubscription creates a new notification subscription.
func (s *NotificationStore) CreateNotificationSubscription(ctx context.Context, sub *store.NotificationSubscription) error {
	if sub.ID == "" || sub.SubscriberID == "" || sub.ProjectID == "" {
		return store.ErrInvalidInput
	}

	// Default scope to agent for backward compatibility.
	if sub.Scope == "" {
		sub.Scope = store.SubscriptionScopeAgent
	}

	// Validate scope-specific constraints.
	switch sub.Scope {
	case store.SubscriptionScopeAgent:
		if sub.AgentID == "" {
			return store.ErrInvalidInput
		}
	case store.SubscriptionScopeProject:
		sub.AgentID = "" // Ensure no agent_id for project-scoped subscriptions.
	default:
		return fmt.Errorf("invalid scope %q: %w", sub.Scope, store.ErrInvalidInput)
	}

	subscriberType := sub.SubscriberType
	if subscriberType == "" {
		subscriberType = "agent"
	}

	id, err := parseUUID(sub.ID)
	if err != nil {
		return err
	}
	projectUID, err := parseUUID(sub.ProjectID)
	if err != nil {
		return err
	}

	if sub.CreatedAt.IsZero() {
		sub.CreatedAt = time.Now()
	}

	create := s.client.NotificationSubscription.Create().
		SetID(id).
		SetScope(sub.Scope).
		SetSubscriberType(subscriberType).
		SetSubscriberID(sub.SubscriberID).
		SetProjectID(projectUID).
		SetTriggerActivities(marshalTriggers(sub.TriggerActivities)).
		SetCreatedBy(sub.CreatedBy).
		SetCreated(sub.CreatedAt)

	if sub.AgentID != "" {
		agentUID, err := parseUUID(sub.AgentID)
		if err != nil {
			return err
		}
		create.SetAgentID(agentUID)
	}

	if _, err := create.Save(ctx); err != nil {
		return mapError(err)
	}
	return nil
}

// GetNotificationSubscription returns a single subscription by ID.
func (s *NotificationStore) GetNotificationSubscription(ctx context.Context, id string) (*store.NotificationSubscription, error) {
	uid, err := parseGetID(id)
	if err != nil {
		return nil, err
	}
	e, err := s.client.NotificationSubscription.Get(ctx, uid)
	if err != nil {
		return nil, mapError(err)
	}
	return entSubToStore(e), nil
}

// GetNotificationSubscriptions returns all agent-scoped subscriptions for a watched agent.
func (s *NotificationStore) GetNotificationSubscriptions(ctx context.Context, agentID string) ([]store.NotificationSubscription, error) {
	uid, err := parseUUID(agentID)
	if err != nil {
		return nil, err
	}
	rows, err := s.client.NotificationSubscription.Query().
		Where(notificationsubscription.AgentIDEQ(uid)).
		Order(notificationsubscription.ByCreated()).
		All(ctx)
	if err != nil {
		return nil, err
	}
	return subsToStore(rows), nil
}

// GetNotificationSubscriptionsByProject returns all subscriptions within a project (any scope).
func (s *NotificationStore) GetNotificationSubscriptionsByProject(ctx context.Context, projectID string) ([]store.NotificationSubscription, error) {
	uid, err := parseUUID(projectID)
	if err != nil {
		return nil, err
	}
	rows, err := s.client.NotificationSubscription.Query().
		Where(notificationsubscription.ProjectIDEQ(uid)).
		Order(notificationsubscription.ByCreated()).
		All(ctx)
	if err != nil {
		return nil, err
	}
	return subsToStore(rows), nil
}

// GetNotificationSubscriptionsByProjectScope returns project-scoped subscriptions
// (scope='project') for a given project.
func (s *NotificationStore) GetNotificationSubscriptionsByProjectScope(ctx context.Context, projectID string) ([]store.NotificationSubscription, error) {
	uid, err := parseUUID(projectID)
	if err != nil {
		return nil, err
	}
	rows, err := s.client.NotificationSubscription.Query().
		Where(
			notificationsubscription.ProjectIDEQ(uid),
			notificationsubscription.ScopeEQ(store.SubscriptionScopeProject),
		).
		Order(notificationsubscription.ByCreated()).
		All(ctx)
	if err != nil {
		return nil, err
	}
	return subsToStore(rows), nil
}

// GetSubscriptionsForSubscriber returns all subscriptions owned by a subscriber.
func (s *NotificationStore) GetSubscriptionsForSubscriber(ctx context.Context, subscriberType, subscriberID string) ([]store.NotificationSubscription, error) {
	rows, err := s.client.NotificationSubscription.Query().
		Where(
			notificationsubscription.SubscriberTypeEQ(subscriberType),
			notificationsubscription.SubscriberIDEQ(subscriberID),
		).
		Order(notificationsubscription.ByCreated()).
		All(ctx)
	if err != nil {
		return nil, err
	}
	return subsToStore(rows), nil
}

// UpdateNotificationSubscriptionTriggers updates the trigger activities of a subscription.
func (s *NotificationStore) UpdateNotificationSubscriptionTriggers(ctx context.Context, id string, triggerActivities []string) error {
	if id == "" || len(triggerActivities) == 0 {
		return store.ErrInvalidInput
	}
	uid, err := parseUUID(id)
	if err != nil {
		return err
	}
	_, err = s.client.NotificationSubscription.UpdateOneID(uid).
		SetTriggerActivities(marshalTriggers(triggerActivities)).
		Save(ctx)
	if err != nil {
		return mapError(err)
	}
	return nil
}

// DeleteNotificationSubscription deletes a subscription by ID.
func (s *NotificationStore) DeleteNotificationSubscription(ctx context.Context, id string) error {
	uid, err := parseUUID(id)
	if err != nil {
		return err
	}
	if err := s.client.NotificationSubscription.DeleteOneID(uid).Exec(ctx); err != nil {
		return mapError(err)
	}
	return nil
}

// DeleteNotificationSubscriptionsForAgent deletes all subscriptions for a watched agent.
// No error on zero rows affected.
func (s *NotificationStore) DeleteNotificationSubscriptionsForAgent(ctx context.Context, agentID string) error {
	uid, err := parseUUID(agentID)
	if err != nil {
		return err
	}
	_, err = s.client.NotificationSubscription.Delete().
		Where(notificationsubscription.AgentIDEQ(uid)).
		Exec(ctx)
	return err
}

// subsToStore converts a slice of Ent subscriptions to store models.
func subsToStore(rows []*ent.NotificationSubscription) []store.NotificationSubscription {
	out := make([]store.NotificationSubscription, 0, len(rows))
	for _, e := range rows {
		out = append(out, *entSubToStore(e))
	}
	return out
}

// ----------------------------------------------------------------------------
// Notification Operations
// ----------------------------------------------------------------------------

// CreateNotification creates a new notification record.
func (s *NotificationStore) CreateNotification(ctx context.Context, notif *store.Notification) error {
	if notif.ID == "" || notif.SubscriptionID == "" || notif.AgentID == "" {
		return store.ErrInvalidInput
	}

	id, err := parseUUID(notif.ID)
	if err != nil {
		return err
	}
	subUID, err := parseUUID(notif.SubscriptionID)
	if err != nil {
		return err
	}
	agentUID, err := parseUUID(notif.AgentID)
	if err != nil {
		return err
	}
	projectUID, err := parseUUID(notif.ProjectID)
	if err != nil {
		return err
	}

	if notif.CreatedAt.IsZero() {
		notif.CreatedAt = time.Now()
	}

	var activitySince *time.Time
	if notif.ActivitySince != nil && !notif.ActivitySince.IsZero() {
		t := notif.ActivitySince.UTC()
		activitySince = &t
	}

	_, err = s.client.Notification.Create().
		SetID(id).
		SetSubscriptionID(subUID).
		SetAgentID(agentUID).
		SetProjectID(projectUID).
		SetSubscriberType(notif.SubscriberType).
		SetSubscriberID(notif.SubscriberID).
		SetStatus(notif.Status).
		SetMessage(notif.Message).
		SetDispatched(notif.Dispatched).
		SetAcknowledged(notif.Acknowledged).
		SetCreated(notif.CreatedAt).
		SetDispatchAttempts(notif.DispatchAttempts).
		SetDispatchOutcome(notif.DispatchOutcome).
		SetKind(notif.Kind).
		SetResourceType(notif.ResourceType).
		SetResourceID(notif.ResourceID).
		SetExcerpt(notif.Excerpt).
		SetNillableVersionSeq(notif.VersionSeq).
		SetNillableCommentIndex(notif.CommentIndex).
		SetNillableActivitySince(activitySince).
		Save(ctx)
	if err != nil {
		return mapError(err)
	}

	// Broadcast so other replicas can pick up delivery in real time.
	s.publish(ctx, NotificationEvent{
		Type:           NotificationEventCreated,
		NotificationID: notif.ID,
		SubscriberType: notif.SubscriberType,
		SubscriberID:   notif.SubscriberID,
		ProjectID:      notif.ProjectID,
	})
	return nil
}

// defaultNotificationListLimit bounds GetNotifications and
// GetNotificationsByAgent so callers never load unbounded notification history.
var defaultNotificationListLimit = 200

// GetNotifications returns notifications for a subscriber, newest first,
// capped at defaultNotificationListLimit.
func (s *NotificationStore) GetNotifications(ctx context.Context, subscriberType, subscriberID string, onlyUnacknowledged bool) ([]store.Notification, error) {
	query := s.client.Notification.Query().
		Where(
			notification.SubscriberTypeEQ(subscriberType),
			notification.SubscriberIDEQ(subscriberID),
		)
	if onlyUnacknowledged {
		query = query.Where(notification.AcknowledgedEQ(false))
	}
	if defaultNotificationListLimit > 0 {
		query = query.Limit(defaultNotificationListLimit)
	}
	rows, err := query.Order(notification.ByCreated(entDesc())).All(ctx)
	if err != nil {
		return nil, err
	}
	return notifsToStore(rows), nil
}

// GetNotificationsByAgent returns notifications for a subscriber filtered by
// agent ID, newest first, capped at defaultNotificationListLimit.
func (s *NotificationStore) GetNotificationsByAgent(ctx context.Context, agentID, subscriberType, subscriberID string, onlyUnacknowledged bool) ([]store.Notification, error) {
	uid, err := parseUUID(agentID)
	if err != nil {
		return nil, err
	}
	query := s.client.Notification.Query().
		Where(
			notification.AgentIDEQ(uid),
			notification.SubscriberTypeEQ(subscriberType),
			notification.SubscriberIDEQ(subscriberID),
		)
	if onlyUnacknowledged {
		query = query.Where(notification.AcknowledgedEQ(false))
	}
	if defaultNotificationListLimit > 0 {
		query = query.Limit(defaultNotificationListLimit)
	}
	rows, err := query.Order(notification.ByCreated(entDesc())).All(ctx)
	if err != nil {
		return nil, err
	}
	return notifsToStore(rows), nil
}

// GetNotification returns a single notification by ID.
func (s *NotificationStore) GetNotification(ctx context.Context, id string) (*store.Notification, error) {
	uid, err := parseGetID(id)
	if err != nil {
		return nil, err
	}
	row, err := s.client.Notification.Get(ctx, uid)
	if err != nil {
		return nil, mapError(err)
	}
	return entNotifToStore(row), nil
}

// AcknowledgeNotification marks a notification as acknowledged.
func (s *NotificationStore) AcknowledgeNotification(ctx context.Context, id string) error {
	uid, err := parseUUID(id)
	if err != nil {
		return err
	}
	_, err = s.client.Notification.UpdateOneID(uid).SetAcknowledged(true).Save(ctx)
	if err != nil {
		return mapError(err)
	}
	return nil
}

// UpdateNotificationContent implements store.NotificationStore.
func (s *NotificationStore) UpdateNotificationContent(ctx context.Context, id, message, resourceID string) error {
	uid, err := parseUUID(id)
	if err != nil {
		return err
	}
	_, err = s.client.Notification.UpdateOneID(uid).
		SetMessage(message).
		SetResourceID(resourceID).
		SetAcknowledged(false).
		Save(ctx)
	if err != nil {
		return mapError(err)
	}
	return nil
}

// UpdateNotificationState implements store.NotificationStore.
func (s *NotificationStore) UpdateNotificationState(ctx context.Context, id, message, resourceID string, acknowledged bool) error {
	uid, err := parseUUID(id)
	if err != nil {
		return err
	}
	if acknowledged {
		_, err = s.client.Notification.UpdateOneID(uid).
			SetMessage(message).
			SetResourceID(resourceID).
			SetAcknowledged(true).
			Save(ctx)
		if err != nil {
			return mapError(err)
		}
		return nil
	}
	if err := notification.MessageValidator(message); err != nil {
		return fmt.Errorf("%w: %v", store.ErrInvalidInput, err)
	}
	// Raw sqlgraph update bypasses Ent's Immutable() `created` field (which omits
	// SetCreated on NotificationUpdateOne) and skips Ent mutation hooks; this is
	// intentional so `created` reflects the latest resurfacing timestamp after
	// running notification.MessageValidator explicitly above.
	spec := sqlgraph.NewUpdateSpec(notification.Table, notification.Columns, sqlgraph.NewFieldSpec(notification.FieldID, field.TypeUUID))
	spec.Predicate = func(selector *entsql.Selector) {
		notification.IDEQ(uid)(selector)
	}
	spec.SetField(notification.FieldMessage, field.TypeString, message)
	spec.SetField(notification.FieldResourceID, field.TypeString, resourceID)
	spec.SetField(notification.FieldAcknowledged, field.TypeBool, false)
	spec.SetField(notification.FieldCreated, field.TypeTime, time.Now().UTC())
	affected, err := sqlgraph.UpdateNodes(ctx, s.client.Driver(), spec)
	if err != nil {
		return mapError(err)
	}
	if affected == 0 {
		return store.ErrNotFound
	}
	return nil
}

// UpdateNotificationStateIfAcknowledged implements store.NotificationStore.
func (s *NotificationStore) UpdateNotificationStateIfAcknowledged(ctx context.Context, id, message, resourceID string, observedAcknowledged bool) error {
	uid, err := parseUUID(id)
	if err != nil {
		return err
	}
	affected, err := s.client.Notification.Update().
		Where(
			notification.IDEQ(uid),
			notification.AcknowledgedEQ(observedAcknowledged),
		).
		SetMessage(message).
		SetResourceID(resourceID).
		Save(ctx)
	if err != nil {
		return mapError(err)
	}
	if affected > 0 {
		return nil
	}
	exists, err := s.client.Notification.Query().
		Where(notification.IDEQ(uid)).
		Exist(ctx)
	if err != nil {
		return mapError(err)
	}
	if !exists {
		return store.ErrNotFound
	}
	return store.ErrVersionConflict
}

// AcknowledgeAllNotifications marks all notifications for a subscriber as acknowledged.
// No error on zero rows affected.
func (s *NotificationStore) AcknowledgeAllNotifications(ctx context.Context, subscriberType, subscriberID string) error {
	_, err := s.client.Notification.Update().
		Where(
			notification.SubscriberTypeEQ(subscriberType),
			notification.SubscriberIDEQ(subscriberID),
		).
		SetAcknowledged(true).
		Save(ctx)
	return err
}

// MarkNotificationDispatched atomically claims a notification for dispatch.
//
// The conditional update (dispatched = false guard) is the multi-replica
// concurrency primitive: in a Postgres deployment several hub replicas may race
// to dispatch the same notification, but the UPDATE ... WHERE dispatched = false
// is atomic, so exactly one replica observes affected == 1 and "wins" the claim.
// That winner is the one that publishes the dispatch event / drives the side
// effect; losers (affected == 0 on an existing row) treat it as an idempotent
// no-op. A missing row is still reported as ErrNotFound to preserve the
// interface contract.
func (s *NotificationStore) MarkNotificationDispatched(ctx context.Context, id string) error {
	uid, err := parseUUID(id)
	if err != nil {
		return err
	}

	affected, err := s.client.Notification.Update().
		Where(
			notification.IDEQ(uid),
			notification.DispatchedEQ(false),
		).
		SetDispatched(true).
		Save(ctx)
	if err != nil {
		return mapError(err)
	}

	if affected == 0 {
		// Either the notification doesn't exist or another replica already
		// claimed the dispatch. Disambiguate to preserve ErrNotFound semantics.
		e, err := s.client.Notification.Query().Where(notification.IDEQ(uid)).Only(ctx)
		if err != nil {
			return mapError(err)
		}
		// Already dispatched by some replica — idempotent success.
		_ = e
		return nil
	}

	// We won the claim; only this replica broadcasts the dispatch.
	if e, err := s.client.Notification.Get(ctx, uid); err == nil {
		s.publish(ctx, NotificationEvent{
			Type:           NotificationEventDispatched,
			NotificationID: id,
			SubscriberType: e.SubscriberType,
			SubscriberID:   e.SubscriberID,
			ProjectID:      e.ProjectID.String(),
		})
	}
	return nil
}

// GetLastNotificationStatus returns the status of the most recent notification
// for a given subscription. Returns ("", nil) if no notifications exist.
func (s *NotificationStore) GetLastNotificationStatus(ctx context.Context, subscriptionID string) (string, error) {
	n, err := s.GetLastNotification(ctx, subscriptionID, "")
	if err != nil || n == nil {
		return "", err
	}
	return n.Status, nil
}

// GetLastNotification returns the most recent notification for a given
// subscription, optionally filtered to a specific agent when agentID is
// non-empty, or (nil, nil) if no notifications exist.
func (s *NotificationStore) GetLastNotification(ctx context.Context, subscriptionID, agentID string) (*store.Notification, error) {
	subUID, err := parseUUID(subscriptionID)
	if err != nil {
		return nil, err
	}
	q := s.client.Notification.Query().
		Where(notification.SubscriptionIDEQ(subUID))
	if agentID != "" {
		agentUID, err := parseUUID(agentID)
		if err != nil {
			return nil, err
		}
		q = q.Where(notification.AgentIDEQ(agentUID))
	}
	e, err := q.Order(notification.ByCreated(entDesc())).
		First(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return entNotifToStore(e), nil
}

// notifsToStore converts a slice of Ent notifications to store models.
func notifsToStore(rows []*ent.Notification) []store.Notification {
	out := make([]store.Notification, 0, len(rows))
	for _, e := range rows {
		out = append(out, *entNotifToStore(e))
	}
	return out
}

// ClaimNotificationForDispatch atomically claims an undispatched notification
// for delivery by CAS-updating dispatched from false to true. Returns true if
// this caller won the claim, false if the notification was already dispatched or
// does not exist.
func (s *NotificationStore) ClaimNotificationForDispatch(ctx context.Context, id string) (bool, error) {
	uid, err := parseUUID(id)
	if err != nil {
		return false, err
	}

	affected, err := s.client.Notification.Update().
		Where(
			notification.IDEQ(uid),
			notification.DispatchedEQ(false),
		).
		SetDispatched(true).
		Save(ctx)
	if err != nil {
		return false, mapError(err)
	}

	return affected > 0, nil
}

// UnmarkNotificationDispatched reverts a notification's dispatched flag to false
// so a future sweep can retry delivery. The empty dispatch_outcome predicate
// keeps a row whose outcome another caller has already recorded dispatched
// (ptone/scion#5030): reverting it would leave dispatched=false with an
// outcome set, and the sweep would deliver it again. Returns false (no error)
// when the row has an outcome or does not exist. notBefore sets
// next_attempt_at (the sweep's retry backoff); a zero notBefore clears it.
func (s *NotificationStore) UnmarkNotificationDispatched(ctx context.Context, id string, notBefore time.Time) (bool, error) {
	uid, err := parseUUID(id)
	if err != nil {
		return false, err
	}

	upd := s.client.Notification.Update().
		Where(
			notification.IDEQ(uid),
			notification.DispatchOutcomeEQ(""),
		).
		SetDispatched(false)
	if notBefore.IsZero() {
		upd = upd.ClearNextAttemptAt()
	} else {
		upd = upd.SetNextAttemptAt(notBefore)
	}
	affected, err := upd.Save(ctx)
	if err != nil {
		return false, mapError(err)
	}
	return affected > 0, nil
}

// RecordNotificationDispatchAttempt atomically increments a notification's
// dispatch_attempts by one (UPDATE ... SET dispatch_attempts =
// dispatch_attempts + 1), so concurrent recorders never lose a count.
func (s *NotificationStore) RecordNotificationDispatchAttempt(ctx context.Context, id string) error {
	uid, err := parseUUID(id)
	if err != nil {
		return err
	}
	_, err = s.client.Notification.UpdateOneID(uid).
		AddDispatchAttempts(1).
		Save(ctx)
	return mapError(err)
}

// SetNotificationDispatchOutcome records a terminal dispatch outcome and sets
// dispatched=true so the sweep stops considering the notification. The update
// is conditional so racing writers keep the most informative outcome
// (ptone/scion#5030): delivered is a fact (the broker accepted the message)
// and failed is a verdict reached by a caller that did not see it, so a
// delivered write applies unless the row is already delivered (it replaces
// failed), and a failed write applies only while no outcome is recorded.
// Returns false (no error) when the write is refused, and ErrNotFound when
// the row does not exist. reason is stored with failed; delivered takes no
// reason and clears a recorded one.
func (s *NotificationStore) SetNotificationDispatchOutcome(ctx context.Context, id string, outcome string, reason string) (bool, error) {
	switch outcome {
	case store.NotificationOutcomeDelivered:
		if reason != "" {
			return false, store.ErrInvalidInput
		}
	case store.NotificationOutcomeFailed:
		if reason != "" && !store.ValidNotificationReason(reason) {
			return false, store.ErrInvalidInput
		}
	default:
		return false, store.ErrInvalidInput
	}
	uid, err := parseUUID(id)
	if err != nil {
		return false, err
	}
	// failed only over no outcome; delivered over no outcome or failed, never
	// re-applied over delivered.
	pred := notification.DispatchOutcomeEQ("")
	if outcome == store.NotificationOutcomeDelivered {
		pred = notification.DispatchOutcomeNEQ(store.NotificationOutcomeDelivered)
	}
	affected, err := s.client.Notification.Update().
		Where(
			notification.IDEQ(uid),
			pred,
		).
		SetDispatched(true).
		SetDispatchOutcome(outcome).
		SetDispatchReason(reason).
		Save(ctx)
	if err != nil {
		return false, mapError(err)
	}
	if affected > 0 {
		return true, nil
	}
	exists, err := s.client.Notification.Query().
		Where(notification.IDEQ(uid)).
		Exist(ctx)
	if err != nil {
		return false, mapError(err)
	}
	if !exists {
		return false, store.ErrNotFound
	}
	return false, nil
}

// ExpireStaleAgentNotifications records outcome failed with reason expired
// on every pending agent-targeted notification (dispatched=false, no
// outcome) created before cutoff, whatever its subscriber's state, and
// returns how many it expired. The dispatched=false and empty-outcome
// predicates leave claimed (in-flight) rows and recorded outcomes
// (ptone/scion#5030) untouched.
func (s *NotificationStore) ExpireStaleAgentNotifications(ctx context.Context, cutoff time.Time) (int, error) {
	n, err := s.client.Notification.Update().
		Where(
			notification.DispatchedEQ(false),
			notification.DispatchOutcomeEQ(""),
			notification.SubscriberTypeEQ(store.SubscriberTypeAgent),
			notification.CreatedLT(cutoff),
		).
		SetDispatched(true).
		SetDispatchOutcome(store.NotificationOutcomeFailed).
		SetDispatchReason(store.NotificationReasonExpired).
		Save(ctx)
	if err != nil {
		return n, mapError(err)
	}
	return n, nil
}

// orphanPurgeBatchSize caps how many rows one purge statement deletes so a
// large backlog is removed in short statements instead of one long one.
var orphanPurgeBatchSize = 1000

// PurgeOrphanedNotifications deletes acknowledged notifications whose agent
// and subscription rows are both gone (for example DELETED notifications
// persisted after an agent's hard delete), and returns how many it deleted.
// Unacknowledged notifications are kept until acknowledged. Rows are deleted
// in batches of orphanPurgeBatchSize until a batch comes back short.
func (s *NotificationStore) PurgeOrphanedNotifications(ctx context.Context) (int, error) {
	total := 0
	for {
		ids, err := s.client.Notification.Query().
			Where(
				notification.AcknowledgedEQ(true),
				// An acknowledged decisions_waiting row whose resource_id is
				// non-zero holds the user's "Mark read" high-water count P so
				// subsequent decreases (0 < N <= P) stay hidden (B2); only
				// cleared rows (resource_id "" or "0") are eligible for GC.
				notification.Or(
					notification.KindNEQ(store.NotificationKindDecisionsWaiting),
					notification.ResourceIDIn("", "0"),
				),
				func(sel *entsql.Selector) {
					sel.Where(entsql.And(
						noRowWithID(sel, agent.Table, agent.FieldID, notification.FieldAgentID),
						noRowWithID(sel, notificationsubscription.Table, notificationsubscription.FieldID, notification.FieldSubscriptionID),
					))
				},
			).
			Order(ent.Asc(notification.FieldID)).
			Limit(orphanPurgeBatchSize).
			IDs(ctx)
		if err != nil {
			return total, mapError(err)
		}
		if len(ids) == 0 {
			return total, nil
		}
		n, err := s.client.Notification.Delete().
			Where(notification.IDIn(ids...)).
			Exec(ctx)
		total += n
		if err != nil {
			return total, mapError(err)
		}
		if n == 0 || len(ids) < orphanPurgeBatchSize {
			// A short batch is the last one. A batch that removed nothing
			// would select the same rows again, so stop there as well.
			return total, nil
		}
	}
}

// PurgeStaleNotifications deletes stale notifications in batches of
// orphanPurgeBatchSize and returns how many it deleted:
//   - When ackedCutoff is non-zero: notifications created before ackedCutoff
//     that are either acknowledged (preserving non-zero decisions_waiting
//     high-water marks) or terminal-failed agent notifications.
//   - When unackedCutoff is non-zero: unacknowledged notifications created
//     before unackedCutoff (preserving non-zero decisions_waiting high-water
//     marks).
func (s *NotificationStore) PurgeStaleNotifications(ctx context.Context, ackedCutoff, unackedCutoff time.Time) (int, error) {
	var branches []predicate.Notification
	if !ackedCutoff.IsZero() {
		branches = append(branches, notification.And(
			notification.CreatedLT(ackedCutoff),
			notification.Or(
				notification.And(
					notification.AcknowledgedEQ(true),
					notification.Or(
						notification.KindNEQ(store.NotificationKindDecisionsWaiting),
						notification.ResourceIDIn("", "0"),
					),
				),
				notification.And(
					notification.SubscriberTypeEQ(store.SubscriberTypeAgent),
					notification.DispatchedEQ(true),
					notification.DispatchOutcomeEQ(store.NotificationOutcomeFailed),
				),
			),
		))
	}
	if !unackedCutoff.IsZero() {
		branches = append(branches, notification.And(
			notification.CreatedLT(unackedCutoff),
			notification.AcknowledgedEQ(false),
			notification.Or(
				notification.KindNEQ(store.NotificationKindDecisionsWaiting),
				notification.ResourceIDIn("", "0"),
			),
		))
	}
	if len(branches) == 0 {
		return 0, nil
	}

	where := branches[0]
	if len(branches) > 1 {
		where = notification.Or(branches...)
	}

	total := 0
	for {
		ids, err := s.client.Notification.Query().
			Where(where).
			Order(ent.Asc(notification.FieldID)).
			Limit(orphanPurgeBatchSize).
			IDs(ctx)
		if err != nil {
			return total, mapError(err)
		}
		if len(ids) == 0 {
			return total, nil
		}
		n, err := s.client.Notification.Delete().
			Where(notification.IDIn(ids...)).
			Exec(ctx)
		total += n
		if err != nil {
			return total, mapError(err)
		}
		if n == 0 || len(ids) < orphanPurgeBatchSize {
			return total, nil
		}
	}
}

// noRowWithID builds "NOT EXISTS (SELECT 1 FROM table WHERE table.idCol =
// <sel>.refCol)".
func noRowWithID(sel *entsql.Selector, table, idCol, refCol string) *entsql.Predicate {
	ref := sel.C(refCol)
	return entsql.P(func(b *entsql.Builder) {
		b.WriteString("NOT EXISTS (SELECT 1 FROM ")
		b.Ident(table)
		b.WriteString(" WHERE ")
		b.Ident(table)
		b.WriteString(".")
		b.Ident(idCol)
		b.WriteString(" = ")
		b.WriteString(ref)
		b.WriteString(")")
	})
}

// undispatchedGracePeriod is the minimum age of an undispatched notification
// before the sweep picks it up. This prevents racing with an in-flight primary
// dispatch (whose 30s retry + margin is well within this window).
const undispatchedGracePeriod = 60 * time.Second

// undispatchedBatchLimit caps the number of undispatched notifications returned
// per query to avoid loading unbounded rows into memory.
const undispatchedBatchLimit = 100

// writeNotSuspendedExpr appends a "phase is not suspended" expression over
// the agents table. The phase column is nullable and a NULL phase is not
// suspended, so it compares COALESCE(phase, empty string). An unheld
// suspended subscriber's notifications are parked: never claimed or
// attempted, and selected again once the agent leaves the suspended phase.
// ExpireStaleAgentNotifications bounds how long they can stay parked.
func writeNotSuspendedExpr(b *entsql.Builder) {
	b.WriteString("COALESCE(")
	b.Ident(agent.Table)
	b.WriteString(".")
	b.Ident(agent.FieldPhase)
	b.WriteString(", '') != ")
	b.Arg(string(state.PhaseSuspended))
}

// writeActiveHoldExpr appends a "has an active hold" expression over the
// agents table (ptone/scion#7145).
func writeActiveHoldExpr(b *entsql.Builder) {
	b.WriteString("EXISTS (SELECT 1 FROM ")
	b.Ident(agenthold.Table)
	b.WriteString(" WHERE ")
	b.Ident(agenthold.Table)
	b.WriteString(".")
	b.Ident(agenthold.FieldAgentID)
	b.WriteString(" = ")
	b.Ident(agent.Table)
	b.WriteString(".")
	b.Ident(agent.FieldID)
	b.WriteString(" AND ")
	b.Ident(agenthold.Table)
	b.WriteString(".")
	b.Ident(agenthold.FieldClearedAt)
	b.WriteString(" IS NULL)")
}

// writeHeldOverridesSuspended appends, to an EXISTS subquery over the agents
// table, " AND ((<not suspended>[ AND <extra>]) OR <has an active hold>)".
// A held subscriber's notifications are selected whatever its phase (and
// whatever extra requires), so the dispatcher drops them as subscriber_held
// at once instead of leaving them parked (ptone/scion#7145).
func writeHeldOverridesSuspended(b *entsql.Builder, extra func(*entsql.Builder)) {
	b.WriteString(" AND ((")
	writeNotSuspendedExpr(b)
	if extra != nil {
		b.WriteString(" AND ")
		extra(b)
	}
	b.WriteString(") OR ")
	writeActiveHoldExpr(b)
	b.WriteString(")")
}

// ListParkedNotificationSubscribers implements
// store.NotificationStore.ListParkedNotificationSubscribers.
func (s *NotificationStore) ListParkedNotificationSubscribers(ctx context.Context, reasons []string) ([]store.Agent, error) {
	if len(reasons) == 0 {
		return nil, nil
	}
	rows, err := s.client.Agent.Query().
		Where(
			agent.PhaseEQ(string(state.PhaseSuspended)),
			agent.SuspendReasonIn(reasons...),
			agent.DeletedAtIsNil(),
			func(sel *entsql.Selector) {
				sel.Where(entsql.P(func(b *entsql.Builder) {
					b.WriteString("NOT ")
					writeActiveHoldExpr(b)
					b.WriteString(" AND EXISTS (SELECT 1 FROM ")
					b.Ident(notification.Table)
					b.WriteString(" WHERE ")
					b.Ident(notification.Table).WriteString(".").Ident(notification.FieldSubscriberType)
					b.WriteString(" = ").Arg(store.SubscriberTypeAgent)
					b.WriteString(" AND ")
					b.Ident(notification.Table).WriteString(".").Ident(notification.FieldDispatched)
					b.WriteString(" = ").Arg(false)
					b.WriteString(" AND ")
					b.Ident(notification.Table).WriteString(".").Ident(notification.FieldSubscriberID)
					b.WriteString(" = ")
					b.Ident(agent.Table).WriteString(".").Ident(agent.FieldSlug)
					b.WriteString(" AND ")
					b.Ident(notification.Table).WriteString(".").Ident(notification.FieldProjectID)
					b.WriteString(" = ")
					b.Ident(agent.Table).WriteString(".").Ident(agent.FieldProjectID)
					b.WriteString(")")
				}))
			},
		).
		Limit(undispatchedBatchLimit).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("list parked notification subscribers: %w", err)
	}
	out := make([]store.Agent, 0, len(rows))
	for _, r := range rows {
		out = append(out, *entAgentToStore(r))
	}
	return out, nil
}

// GetUndispatchedAgentNotifications returns agent-targeted notifications with
// dispatched=false, ordered oldest-first, limited to 100 rows. A
// notification whose subscriber agent is suspended is not returned, unless
// the subscriber is held: a held subscriber's notifications are returned so
// they can be dropped (ptone/scion#7145).
//
// When brokerID is empty (sweep mode), a 60s grace period is applied so the
// sweep does not race with an in-flight primary dispatch. When brokerID is
// non-empty (broker-connect hook), no grace period is applied — the hook fires
// precisely because the broker just came online, so even very recent
// notifications should be drained immediately.
func (s *NotificationStore) GetUndispatchedAgentNotifications(ctx context.Context, brokerID string) ([]store.Notification, error) {
	query := s.client.Notification.Query().
		Where(
			notification.DispatchedEQ(false),
			notification.SubscriberTypeEQ(store.SubscriberTypeAgent),
		)

	// Grace period only in sweep mode (empty brokerID) to avoid racing with
	// the primary dispatch path's 30s retry + margin.
	if brokerID == "" {
		now := time.Now()
		cutoff := now.Add(-undispatchedGracePeriod)
		query = query.Where(notification.CreatedLT(cutoff))

		// Retry backoff: a notification whose last delivery failed waits
		// until next_attempt_at. The broker-connect drain ignores it,
		// since the broker coming back is what the backoff waits for.
		query = query.Where(notification.Or(
			notification.NextAttemptAtIsNil(),
			notification.NextAttemptAtLTE(now),
		))

		// Only return notifications whose subscriber agent currently has a
		// RuntimeBrokerID. Without this filter the sweep would claim
		// notifications for broker-less agents, fail to deliver them, and
		// revert the claim — wasting cycles and starving deliverable
		// notifications behind them (head-of-line blocking).
		query = query.Where(func(sel *entsql.Selector) {
			subIDCol := sel.C(notification.FieldSubscriberID)
			projIDCol := sel.C(notification.FieldProjectID)
			sel.Where(entsql.P(func(b *entsql.Builder) {
				b.WriteString("EXISTS (SELECT 1 FROM ")
				b.Ident(agent.Table)
				b.WriteString(" WHERE ")
				b.Ident(agent.Table)
				b.WriteString(".")
				b.Ident(agent.FieldSlug)
				b.WriteString(" = ")
				b.WriteString(subIDCol)
				b.WriteString(" AND ")
				b.Ident(agent.Table)
				b.WriteString(".")
				b.Ident(agent.FieldProjectID)
				b.WriteString(" = ")
				b.WriteString(projIDCol)
				// Held overrides both the suspended filter and the
				// broker filter: a held subscriber's notifications are
				// dropped without a broker (ptone/scion#7145).
				writeHeldOverridesSuspended(b, func(b *entsql.Builder) {
					b.Ident(agent.Table)
					b.WriteString(".")
					b.Ident(agent.FieldRuntimeBrokerID)
					b.WriteString(" != ''")
				})
				b.WriteString(")")
			}))
		})
	}

	if brokerID != "" {
		// Filter to notifications whose subscriber agent has this broker.
		// Use a raw WHERE predicate with a correlated EXISTS subquery
		// against the agents table. sel.C() returns the properly-qualified
		// and quoted column reference for the outer notifications table.
		query = query.Where(func(sel *entsql.Selector) {
			subIDCol := sel.C(notification.FieldSubscriberID)
			projIDCol := sel.C(notification.FieldProjectID)
			sel.Where(entsql.P(func(b *entsql.Builder) {
				b.WriteString("EXISTS (SELECT 1 FROM ")
				b.Ident(agent.Table)
				b.WriteString(" WHERE ")
				b.Ident(agent.Table)
				b.WriteString(".")
				b.Ident(agent.FieldSlug)
				b.WriteString(" = ")
				b.WriteString(subIDCol)
				b.WriteString(" AND ")
				b.Ident(agent.Table)
				b.WriteString(".")
				b.Ident(agent.FieldProjectID)
				b.WriteString(" = ")
				b.WriteString(projIDCol)
				b.WriteString(" AND ")
				b.Ident(agent.Table)
				b.WriteString(".")
				b.Ident(agent.FieldRuntimeBrokerID)
				b.WriteString(" = ")
				b.Arg(brokerID)
				writeHeldOverridesSuspended(b, nil)
				b.WriteString(")")
			}))
		})
	}

	rows, err := query.
		Order(notification.ByCreated()).
		Limit(undispatchedBatchLimit).
		All(ctx)
	if err != nil {
		return nil, err
	}
	return notifsToStore(rows), nil
}

// ----------------------------------------------------------------------------
// Subscription Template Operations
// ----------------------------------------------------------------------------

// CreateSubscriptionTemplate creates a new subscription template.
func (s *NotificationStore) CreateSubscriptionTemplate(ctx context.Context, tmpl *store.SubscriptionTemplate) error {
	if tmpl.ID == "" || tmpl.Name == "" || len(tmpl.TriggerActivities) == 0 {
		return store.ErrInvalidInput
	}

	id, err := parseUUID(tmpl.ID)
	if err != nil {
		return err
	}

	scope := tmpl.Scope
	if scope == "" {
		scope = "project"
	}

	create := s.client.SubscriptionTemplate.Create().
		SetID(id).
		SetName(tmpl.Name).
		SetScope(scope).
		SetTriggerActivities(marshalTriggers(tmpl.TriggerActivities)).
		SetCreatedBy(tmpl.CreatedBy)

	// An empty ProjectID denotes a global template (NULL project_id).
	if tmpl.ProjectID != "" {
		projectUID, err := parseUUID(tmpl.ProjectID)
		if err != nil {
			return err
		}
		create.SetProjectID(projectUID)
	}

	if _, err := create.Save(ctx); err != nil {
		return mapError(err)
	}
	return nil
}

// GetSubscriptionTemplate returns a template by ID.
func (s *NotificationStore) GetSubscriptionTemplate(ctx context.Context, id string) (*store.SubscriptionTemplate, error) {
	uid, err := parseGetID(id)
	if err != nil {
		return nil, err
	}
	e, err := s.client.SubscriptionTemplate.Get(ctx, uid)
	if err != nil {
		return nil, mapError(err)
	}
	return entTemplateToStore(e), nil
}

// ListSubscriptionTemplates returns all templates. If projectID is non-empty,
// returns both global templates and project-specific templates.
func (s *NotificationStore) ListSubscriptionTemplates(ctx context.Context, projectID string) ([]store.SubscriptionTemplate, error) {
	query := s.client.SubscriptionTemplate.Query()

	if projectID != "" {
		uid, err := parseUUID(projectID)
		if err != nil {
			return nil, err
		}
		// Global templates (NULL project_id) plus those owned by this project.
		query = query.Where(subscriptiontemplate.Or(
			subscriptiontemplate.ProjectIDIsNil(),
			subscriptiontemplate.ProjectIDEQ(uid),
		))
	} else {
		query = query.Where(subscriptiontemplate.ProjectIDIsNil())
	}

	rows, err := query.Order(subscriptiontemplate.ByName()).All(ctx)
	if err != nil {
		return nil, err
	}

	out := make([]store.SubscriptionTemplate, 0, len(rows))
	for _, e := range rows {
		out = append(out, *entTemplateToStore(e))
	}
	return out, nil
}

// DeleteSubscriptionTemplate deletes a template by ID.
func (s *NotificationStore) DeleteSubscriptionTemplate(ctx context.Context, id string) error {
	uid, err := parseUUID(id)
	if err != nil {
		return err
	}
	if err := s.client.SubscriptionTemplate.DeleteOneID(uid).Exec(ctx); err != nil {
		return mapError(err)
	}
	return nil
}

// Ensure NotificationStore satisfies the store interface.
var _ store.NotificationStore = (*NotificationStore)(nil)
