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

//go:build !no_sqlite

package entadapter

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestNotificationStore(t *testing.T) *NotificationStore {
	t.Helper()
	client := enttest.NewClient(t)
	return NewNotificationStore(client)
}

func TestNotificationStore_SubscriptionCRUD(t *testing.T) {
	ctx := context.Background()
	s := newTestNotificationStore(t)

	projectID := uuid.NewString()
	agentID := uuid.NewString()
	sub := &store.NotificationSubscription{
		ID:                uuid.NewString(),
		Scope:             store.SubscriptionScopeAgent,
		AgentID:           agentID,
		SubscriberType:    "user",
		SubscriberID:      "user-1",
		ProjectID:         projectID,
		TriggerActivities: []string{"COMPLETED", "WAITING_FOR_INPUT"},
		CreatedBy:         "tester",
	}
	require.NoError(t, s.CreateNotificationSubscription(ctx, sub))

	got, err := s.GetNotificationSubscription(ctx, sub.ID)
	require.NoError(t, err)
	assert.Equal(t, sub.ID, got.ID)
	assert.Equal(t, agentID, got.AgentID)
	assert.Equal(t, []string{"COMPLETED", "WAITING_FOR_INPUT"}, got.TriggerActivities)
	assert.False(t, got.CreatedAt.IsZero())

	// Update triggers.
	require.NoError(t, s.UpdateNotificationSubscriptionTriggers(ctx, sub.ID, []string{"FAILED"}))
	got, err = s.GetNotificationSubscription(ctx, sub.ID)
	require.NoError(t, err)
	assert.Equal(t, []string{"FAILED"}, got.TriggerActivities)

	// Query helpers.
	byAgent, err := s.GetNotificationSubscriptions(ctx, agentID)
	require.NoError(t, err)
	assert.Len(t, byAgent, 1)

	byProject, err := s.GetNotificationSubscriptionsByProject(ctx, projectID)
	require.NoError(t, err)
	assert.Len(t, byProject, 1)

	bySubscriber, err := s.GetSubscriptionsForSubscriber(ctx, "user", "user-1")
	require.NoError(t, err)
	assert.Len(t, bySubscriber, 1)

	// Delete.
	require.NoError(t, s.DeleteNotificationSubscription(ctx, sub.ID))
	_, err = s.GetNotificationSubscription(ctx, sub.ID)
	assert.ErrorIs(t, err, store.ErrNotFound)
}

func TestNotificationStore_ProjectScopedSubscription(t *testing.T) {
	ctx := context.Background()
	s := newTestNotificationStore(t)

	projectID := uuid.NewString()
	sub := &store.NotificationSubscription{
		ID:                uuid.NewString(),
		Scope:             store.SubscriptionScopeProject,
		SubscriberType:    "user",
		SubscriberID:      "user-1",
		ProjectID:         projectID,
		TriggerActivities: []string{"COMPLETED"},
		CreatedBy:         "tester",
	}
	require.NoError(t, s.CreateNotificationSubscription(ctx, sub))
	assert.Empty(t, sub.AgentID, "project scope must clear agent id")

	scoped, err := s.GetNotificationSubscriptionsByProjectScope(ctx, projectID)
	require.NoError(t, err)
	require.Len(t, scoped, 1)
	assert.Empty(t, scoped[0].AgentID)
}

func TestNotificationStore_SubscriptionValidation(t *testing.T) {
	ctx := context.Background()
	s := newTestNotificationStore(t)

	// Missing required fields.
	assert.ErrorIs(t, s.CreateNotificationSubscription(ctx, &store.NotificationSubscription{}), store.ErrInvalidInput)

	// Agent scope without agent id.
	assert.ErrorIs(t, s.CreateNotificationSubscription(ctx, &store.NotificationSubscription{
		ID: uuid.NewString(), Scope: store.SubscriptionScopeAgent,
		SubscriberID: "u", ProjectID: uuid.NewString(),
	}), store.ErrInvalidInput)
}

func TestNotificationStore_NotificationLifecycle(t *testing.T) {
	ctx := context.Background()
	s := newTestNotificationStore(t)

	projectID := uuid.NewString()
	agentID := uuid.NewString()
	subID := uuid.NewString()

	notif := &store.Notification{
		ID:             uuid.NewString(),
		SubscriptionID: subID,
		AgentID:        agentID,
		ProjectID:      projectID,
		SubscriberType: "user",
		SubscriberID:   "user-1",
		Status:         "COMPLETED",
		Message:        "agent done",
	}
	require.NoError(t, s.CreateNotification(ctx, notif))

	list, err := s.GetNotifications(ctx, "user", "user-1", false)
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.False(t, list[0].Acknowledged)
	assert.False(t, list[0].Dispatched)

	byAgent, err := s.GetNotificationsByAgent(ctx, agentID, "user", "user-1", true)
	require.NoError(t, err)
	require.Len(t, byAgent, 1)

	// Dispatch claim.
	require.NoError(t, s.MarkNotificationDispatched(ctx, notif.ID))

	// Acknowledge.
	require.NoError(t, s.AcknowledgeNotification(ctx, notif.ID))
	unack, err := s.GetNotifications(ctx, "user", "user-1", true)
	require.NoError(t, err)
	assert.Empty(t, unack)

	// Last status and full notification by subscription (and scoped to agent).
	status, err := s.GetLastNotificationStatus(ctx, subID)
	require.NoError(t, err)
	assert.Equal(t, "COMPLETED", status)

	lastNotif, err := s.GetLastNotification(ctx, subID, "")
	require.NoError(t, err)
	require.NotNil(t, lastNotif)
	assert.Equal(t, notif.ID, lastNotif.ID)
	assert.Equal(t, "COMPLETED", lastNotif.Status)
	assert.False(t, lastNotif.CreatedAt.IsZero())

	lastNotif, err = s.GetLastNotification(ctx, subID, agentID)
	require.NoError(t, err)
	require.NotNil(t, lastNotif)
	assert.Equal(t, notif.ID, lastNotif.ID)

	lastNotif, err = s.GetLastNotification(ctx, subID, uuid.NewString())
	require.NoError(t, err)
	assert.Nil(t, lastNotif)

	// No notifications for an unknown subscription -> ("", nil) / (nil, nil).
	unknownSub := uuid.NewString()
	status, err = s.GetLastNotificationStatus(ctx, unknownSub)
	require.NoError(t, err)
	assert.Equal(t, "", status)
	lastNotif, err = s.GetLastNotification(ctx, unknownSub, "")
	require.NoError(t, err)
	assert.Nil(t, lastNotif)
}

func TestNotificationStore_GetLastNotification_ScopedByAgent(t *testing.T) {
	ctx := context.Background()
	s := newTestNotificationStore(t)

	projectID := uuid.NewString()
	subID := uuid.NewString()
	agentA := uuid.NewString()
	agentB := uuid.NewString()
	agentC := uuid.NewString()

	t0 := time.Now().UTC().Add(-3 * time.Minute)
	nA1 := &store.Notification{
		ID:             uuid.NewString(),
		SubscriptionID: subID,
		AgentID:        agentA,
		ProjectID:      projectID,
		SubscriberType: "user",
		SubscriberID:   "user-1",
		Status:         "WAITING_FOR_INPUT",
		Message:        "question 1 from A",
		CreatedAt:      t0,
	}
	nB1 := &store.Notification{
		ID:             uuid.NewString(),
		SubscriptionID: subID,
		AgentID:        agentB,
		ProjectID:      projectID,
		SubscriberType: "user",
		SubscriberID:   "user-1",
		Status:         "COMPLETED",
		Message:        "B done",
		CreatedAt:      t0.Add(time.Minute),
	}
	nA2 := &store.Notification{
		ID:             uuid.NewString(),
		SubscriptionID: subID,
		AgentID:        agentA,
		ProjectID:      projectID,
		SubscriberType: "user",
		SubscriberID:   "user-1",
		Status:         "IDLE",
		Message:        "A idle",
		CreatedAt:      t0.Add(2 * time.Minute),
	}
	require.NoError(t, s.CreateNotification(ctx, nA1))
	require.NoError(t, s.CreateNotification(ctx, nB1))
	require.NoError(t, s.CreateNotification(ctx, nA2))

	gotA, err := s.GetLastNotification(ctx, subID, agentA)
	require.NoError(t, err)
	require.NotNil(t, gotA)
	assert.Equal(t, nA2.ID, gotA.ID)
	assert.Equal(t, "IDLE", gotA.Status)

	gotB, err := s.GetLastNotification(ctx, subID, agentB)
	require.NoError(t, err)
	require.NotNil(t, gotB)
	assert.Equal(t, nB1.ID, gotB.ID)
	assert.Equal(t, "COMPLETED", gotB.Status)

	gotC, err := s.GetLastNotification(ctx, subID, agentC)
	require.NoError(t, err)
	assert.Nil(t, gotC)

	gotAny, err := s.GetLastNotification(ctx, subID, "")
	require.NoError(t, err)
	require.NotNil(t, gotAny)
	assert.Equal(t, nA2.ID, gotAny.ID)

	_, err = s.GetLastNotification(ctx, subID, "not-a-uuid")
	assert.ErrorIs(t, err, store.ErrInvalidInput)
}

func TestNotificationStore_AcknowledgeAll(t *testing.T) {
	ctx := context.Background()
	s := newTestNotificationStore(t)

	for i := 0; i < 3; i++ {
		require.NoError(t, s.CreateNotification(ctx, &store.Notification{
			ID:             uuid.NewString(),
			SubscriptionID: uuid.NewString(),
			AgentID:        uuid.NewString(),
			ProjectID:      uuid.NewString(),
			SubscriberType: "user",
			SubscriberID:   "user-1",
			Status:         "COMPLETED",
			Message:        "m",
		}))
	}
	require.NoError(t, s.AcknowledgeAllNotifications(ctx, "user", "user-1"))
	unack, err := s.GetNotifications(ctx, "user", "user-1", true)
	require.NoError(t, err)
	assert.Empty(t, unack)
}

// TestNotificationStore_DispatchClaimIsExclusive verifies the multi-replica
// concurrency primitive: many concurrent MarkNotificationDispatched calls for
// the same notification must result in exactly one publisher "win".
func TestNotificationStore_DispatchClaimIsExclusive(t *testing.T) {
	ctx := context.Background()

	client := enttest.NewClient(t)

	pub := &countingPublisher{}
	s := NewNotificationStore(client).WithPublisher(pub)

	notifID := uuid.NewString()
	require.NoError(t, s.CreateNotification(ctx, &store.Notification{
		ID:             notifID,
		SubscriptionID: uuid.NewString(),
		AgentID:        uuid.NewString(),
		ProjectID:      uuid.NewString(),
		SubscriberType: "user",
		SubscriberID:   "user-1",
		Status:         "COMPLETED",
		Message:        "m",
	}))

	const racers = 8
	var wg sync.WaitGroup
	wg.Add(racers)
	for i := 0; i < racers; i++ {
		go func() {
			defer wg.Done()
			_ = s.MarkNotificationDispatched(ctx, notifID)
		}()
	}
	wg.Wait()

	// Exactly one dispatch event should have been published despite the race.
	assert.Equal(t, 1, pub.count(NotificationEventDispatched), "dispatch must be claimed exactly once")

	// Marking an unknown notification returns ErrNotFound.
	assert.ErrorIs(t, s.MarkNotificationDispatched(ctx, uuid.NewString()), store.ErrNotFound)
}

func TestNotificationStore_TemplateCRUD(t *testing.T) {
	ctx := context.Background()
	s := newTestNotificationStore(t)

	projectID := uuid.NewString()

	global := &store.SubscriptionTemplate{
		ID:                uuid.NewString(),
		Name:              "all-events",
		Scope:             "project",
		TriggerActivities: []string{"COMPLETED", "FAILED"},
		CreatedBy:         "tester",
	}
	require.NoError(t, s.CreateSubscriptionTemplate(ctx, global))

	scoped := &store.SubscriptionTemplate{
		ID:                uuid.NewString(),
		Name:              "critical",
		Scope:             "project",
		TriggerActivities: []string{"FAILED"},
		ProjectID:         projectID,
		CreatedBy:         "tester",
	}
	require.NoError(t, s.CreateSubscriptionTemplate(ctx, scoped))

	got, err := s.GetSubscriptionTemplate(ctx, scoped.ID)
	require.NoError(t, err)
	assert.Equal(t, projectID, got.ProjectID)
	assert.Equal(t, []string{"FAILED"}, got.TriggerActivities)

	// Global-only listing.
	globalOnly, err := s.ListSubscriptionTemplates(ctx, "")
	require.NoError(t, err)
	require.Len(t, globalOnly, 1)
	assert.Equal(t, "all-events", globalOnly[0].Name)
	assert.Empty(t, globalOnly[0].ProjectID)

	// Project listing includes global + project-specific.
	withProject, err := s.ListSubscriptionTemplates(ctx, projectID)
	require.NoError(t, err)
	assert.Len(t, withProject, 2)

	require.NoError(t, s.DeleteSubscriptionTemplate(ctx, scoped.ID))
	_, err = s.GetSubscriptionTemplate(ctx, scoped.ID)
	assert.ErrorIs(t, err, store.ErrNotFound)
}

// countingPublisher is a thread-safe NotificationPublisher test double.
type countingPublisher struct {
	mu     sync.Mutex
	counts map[NotificationEventType]int
}

func (p *countingPublisher) PublishNotification(_ context.Context, evt NotificationEvent) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.counts == nil {
		p.counts = make(map[NotificationEventType]int)
	}
	p.counts[evt.Type]++
	return nil
}

func (p *countingPublisher) count(t NotificationEventType) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.counts[t]
}

// ---------------------------------------------------------------------------
// ClaimNotificationForDispatch tests
// ---------------------------------------------------------------------------

func TestClaimNotificationForDispatch_CAS(t *testing.T) {
	ctx := context.Background()
	s := newTestNotificationStore(t)

	notifID := uuid.NewString()
	require.NoError(t, s.CreateNotification(ctx, &store.Notification{
		ID:             notifID,
		SubscriptionID: uuid.NewString(),
		AgentID:        uuid.NewString(),
		ProjectID:      uuid.NewString(),
		SubscriberType: "agent",
		SubscriberID:   "some-agent",
		Status:         "COMPLETED",
		Message:        "done",
	}))

	// First claim should succeed.
	claimed, err := s.ClaimNotificationForDispatch(ctx, notifID)
	require.NoError(t, err)
	assert.True(t, claimed, "first claim should succeed")

	// Second claim should fail (already dispatched).
	claimed2, err := s.ClaimNotificationForDispatch(ctx, notifID)
	require.NoError(t, err)
	assert.False(t, claimed2, "second claim must fail")

	// Unknown notification returns false, nil.
	claimed3, err := s.ClaimNotificationForDispatch(ctx, uuid.NewString())
	require.NoError(t, err)
	assert.False(t, claimed3, "unknown notification must not be claimed")
}

func TestClaimNotificationForDispatch_Concurrent(t *testing.T) {
	ctx := context.Background()
	s := newTestNotificationStore(t)

	notifID := uuid.NewString()
	require.NoError(t, s.CreateNotification(ctx, &store.Notification{
		ID:             notifID,
		SubscriptionID: uuid.NewString(),
		AgentID:        uuid.NewString(),
		ProjectID:      uuid.NewString(),
		SubscriberType: "agent",
		SubscriberID:   "some-agent",
		Status:         "COMPLETED",
		Message:        "done",
	}))

	const racers = 8
	wins := make(chan bool, racers)
	var wg sync.WaitGroup
	wg.Add(racers)
	for i := 0; i < racers; i++ {
		go func() {
			defer wg.Done()
			claimed, err := s.ClaimNotificationForDispatch(ctx, notifID)
			if err == nil {
				wins <- claimed
			}
		}()
	}
	wg.Wait()
	close(wins)

	var winCount int
	for w := range wins {
		if w {
			winCount++
		}
	}
	assert.Equal(t, 1, winCount, "exactly one racer must win the claim")
}

// ---------------------------------------------------------------------------
// UnmarkNotificationDispatched tests
// ---------------------------------------------------------------------------

func TestUnmarkNotificationDispatched(t *testing.T) {
	ctx := context.Background()
	s := newTestNotificationStore(t)

	notifID := uuid.NewString()
	require.NoError(t, s.CreateNotification(ctx, &store.Notification{
		ID:             notifID,
		SubscriptionID: uuid.NewString(),
		AgentID:        uuid.NewString(),
		ProjectID:      uuid.NewString(),
		SubscriberType: "agent",
		SubscriberID:   "some-agent",
		Status:         "COMPLETED",
		Message:        "done",
	}))

	// Mark dispatched.
	require.NoError(t, s.MarkNotificationDispatched(ctx, notifID))

	// Unmark.
	reverted, err := s.UnmarkNotificationDispatched(ctx, notifID, time.Time{})
	require.NoError(t, err)
	assert.True(t, reverted, "a row with no outcome must be reverted")

	// Should be claimable again.
	claimed, err := s.ClaimNotificationForDispatch(ctx, notifID)
	require.NoError(t, err)
	assert.True(t, claimed, "notification should be claimable after unmark")
}

// ---------------------------------------------------------------------------
// Dispatch attempts and outcome tests (ptone/scion#4800)
// ---------------------------------------------------------------------------

// createAgentNotification stores an undispatched agent-targeted notification
// and returns its ID.
func createAgentNotification(t *testing.T, s *NotificationStore) string {
	t.Helper()
	id := uuid.NewString()
	require.NoError(t, s.CreateNotification(context.Background(), &store.Notification{
		ID:             id,
		SubscriptionID: uuid.NewString(),
		AgentID:        uuid.NewString(),
		ProjectID:      uuid.NewString(),
		SubscriberType: "agent",
		SubscriberID:   "some-agent",
		Status:         "COMPLETED",
		Message:        "done",
	}))
	return id
}

func TestNotificationDispatchFields_DefaultOnCreate(t *testing.T) {
	ctx := context.Background()
	s := newTestNotificationStore(t)
	id := createAgentNotification(t, s)

	got, err := s.GetNotification(ctx, id)
	require.NoError(t, err)
	assert.Zero(t, got.DispatchAttempts)
	assert.Empty(t, got.DispatchOutcome, "a new notification has no outcome")
	assert.False(t, got.Dispatched)
}

func TestRecordNotificationDispatchAttempt(t *testing.T) {
	ctx := context.Background()
	s := newTestNotificationStore(t)
	id := createAgentNotification(t, s)

	for i := 0; i < 3; i++ {
		require.NoError(t, s.RecordNotificationDispatchAttempt(ctx, id))
	}
	got, err := s.GetNotification(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, 3, got.DispatchAttempts)
	assert.False(t, got.Dispatched, "recording an attempt must not claim the notification")
	assert.Empty(t, got.DispatchOutcome, "recording an attempt must not set an outcome")

	assert.ErrorIs(t, s.RecordNotificationDispatchAttempt(ctx, uuid.NewString()), store.ErrNotFound)
}

func TestRecordNotificationDispatchAttempt_Concurrent(t *testing.T) {
	ctx := context.Background()
	s := newTestNotificationStore(t)
	id := createAgentNotification(t, s)

	const recorders = 8
	var wg sync.WaitGroup
	errs := make(chan error, recorders)
	wg.Add(recorders)
	for i := 0; i < recorders; i++ {
		go func() {
			defer wg.Done()
			errs <- s.RecordNotificationDispatchAttempt(ctx, id)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}

	got, err := s.GetNotification(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, recorders, got.DispatchAttempts, "the increment must be atomic")
}

func TestSetNotificationDispatchOutcome(t *testing.T) {
	ctx := context.Background()
	s := newTestNotificationStore(t)

	for _, outcome := range []string{store.NotificationOutcomeDelivered, store.NotificationOutcomeFailed} {
		t.Run(outcome, func(t *testing.T) {
			id := createAgentNotification(t, s)
			require.NoError(t, s.RecordNotificationDispatchAttempt(ctx, id))
			applied, err := s.SetNotificationDispatchOutcome(ctx, id, outcome, "")
			require.NoError(t, err)
			assert.True(t, applied, "the first outcome must apply")

			got, err := s.GetNotification(ctx, id)
			require.NoError(t, err)
			assert.Equal(t, outcome, got.DispatchOutcome)
			assert.True(t, got.Dispatched, "an outcome is terminal: the row must be dispatched")
			assert.Equal(t, 1, got.DispatchAttempts, "setting the outcome must keep the attempt count")

			claimed, err := s.ClaimNotificationForDispatch(ctx, id)
			require.NoError(t, err)
			assert.False(t, claimed, "a notification with an outcome must not be claimable for a retry")
		})
	}
}

func TestSetNotificationDispatchOutcome_Rejects(t *testing.T) {
	ctx := context.Background()
	s := newTestNotificationStore(t)
	id := createAgentNotification(t, s)

	for _, bad := range []string{"", "pending", "FAILED"} {
		_, err := s.SetNotificationDispatchOutcome(ctx, id, bad, "")
		assert.ErrorIs(t, err, store.ErrInvalidInput, "outcome %q", bad)
	}
	got, err := s.GetNotification(ctx, id)
	require.NoError(t, err)
	assert.False(t, got.Dispatched, "a rejected outcome must write nothing")
	assert.Empty(t, got.DispatchOutcome)

	for _, outcome := range []string{store.NotificationOutcomeDelivered, store.NotificationOutcomeFailed} {
		_, err = s.SetNotificationDispatchOutcome(ctx, uuid.NewString(), outcome, "")
		assert.ErrorIs(t, err, store.ErrNotFound, "outcome %q on a missing row", outcome)
	}
}

// Once an outcome is recorded, a revert is refused and the row stays
// dispatched with its outcome, so an empty outcome still means pending or in
// flight and the sweep does not deliver it again (ptone/scion#5030).
func TestUnmarkNotificationDispatched_RefusedAfterOutcome(t *testing.T) {
	ctx := context.Background()
	s := newTestNotificationStore(t)

	for _, outcome := range []string{store.NotificationOutcomeDelivered, store.NotificationOutcomeFailed} {
		t.Run(outcome, func(t *testing.T) {
			id := createAgentNotification(t, s)
			claimed, err := s.ClaimNotificationForDispatch(ctx, id)
			require.NoError(t, err)
			require.True(t, claimed)
			applied, err := s.SetNotificationDispatchOutcome(ctx, id, outcome, "")
			require.NoError(t, err)
			require.True(t, applied)

			reverted, err := s.UnmarkNotificationDispatched(ctx, id, time.Time{})
			require.NoError(t, err, "a refused revert is not an error")
			assert.False(t, reverted, "a row with an outcome must not be reverted")

			got, err := s.GetNotification(ctx, id)
			require.NoError(t, err)
			assert.True(t, got.Dispatched, "a row with an outcome must stay dispatched")
			assert.Equal(t, outcome, got.DispatchOutcome)

			claimed, err = s.ClaimNotificationForDispatch(ctx, id)
			require.NoError(t, err)
			assert.False(t, claimed, "a row with an outcome must not be claimable again")
		})
	}

	reverted, err := s.UnmarkNotificationDispatched(ctx, uuid.NewString(), time.Time{})
	require.NoError(t, err)
	assert.False(t, reverted, "a missing row is not reverted")
}

// Racing outcome writes keep the most informative outcome: delivered
// replaces failed (the message did reach the subscriber), and nothing
// replaces delivered or re-applies failed. A refused write returns no
// error and leaves the recorded outcome in place (ptone/scion#5030).
func TestSetNotificationDispatchOutcome_DeliveredBeatsFailed(t *testing.T) {
	ctx := context.Background()
	s := newTestNotificationStore(t)

	cases := []struct {
		first, second string
		wantApplied   bool
		want          string
	}{
		{store.NotificationOutcomeDelivered, store.NotificationOutcomeFailed, false, store.NotificationOutcomeDelivered},
		{store.NotificationOutcomeFailed, store.NotificationOutcomeDelivered, true, store.NotificationOutcomeDelivered},
		{store.NotificationOutcomeDelivered, store.NotificationOutcomeDelivered, false, store.NotificationOutcomeDelivered},
		{store.NotificationOutcomeFailed, store.NotificationOutcomeFailed, false, store.NotificationOutcomeFailed},
	}
	for _, tc := range cases {
		t.Run(tc.first+"_then_"+tc.second, func(t *testing.T) {
			id := createAgentNotification(t, s)
			applied, err := s.SetNotificationDispatchOutcome(ctx, id, tc.first, "")
			require.NoError(t, err)
			require.True(t, applied, "the first outcome must apply")

			applied, err = s.SetNotificationDispatchOutcome(ctx, id, tc.second, "")
			require.NoError(t, err, "a refused second outcome is not an error")
			assert.Equal(t, tc.wantApplied, applied, "whether the second outcome applies")

			got, err := s.GetNotification(ctx, id)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got.DispatchOutcome, "the recorded outcome")
			assert.True(t, got.Dispatched)
		})
	}
}

// ---------------------------------------------------------------------------
// GetUndispatchedAgentNotifications tests
// ---------------------------------------------------------------------------

func TestGetUndispatchedAgentNotifications_SweepMode(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	s := NewNotificationStore(client)

	projectID := uuid.New()
	oldTime := time.Now().Add(-2 * time.Minute) // beyond 60s grace period

	// Create project and agent records required for the sweep-mode EXISTS
	// subquery (which filters for agents with a non-empty RuntimeBrokerID).
	_, err := client.Project.Create().
		SetID(projectID).
		SetName("Sweep Project").
		SetSlug("sweep-project").
		Save(ctx)
	require.NoError(t, err)
	_, err = client.Agent.Create().
		SetID(uuid.New()).
		SetSlug("agent-a").
		SetName("Agent A").
		SetProjectID(projectID).
		SetRuntimeBrokerID("some-broker").
		Save(ctx)
	require.NoError(t, err)

	// Create an old undispatched agent notification (beyond 60s grace period).
	require.NoError(t, s.CreateNotification(ctx, &store.Notification{
		ID:             uuid.NewString(),
		SubscriptionID: uuid.NewString(),
		AgentID:        uuid.NewString(),
		ProjectID:      projectID.String(),
		SubscriberType: store.SubscriberTypeAgent,
		SubscriberID:   "agent-a",
		Status:         "COMPLETED",
		Message:        "done",
		CreatedAt:      oldTime, // set at creation (immutable field)
	}))

	// Create a recent undispatched agent notification (within grace period).
	require.NoError(t, s.CreateNotification(ctx, &store.Notification{
		ID:             uuid.NewString(),
		SubscriptionID: uuid.NewString(),
		AgentID:        uuid.NewString(),
		ProjectID:      projectID.String(),
		SubscriberType: store.SubscriberTypeAgent,
		SubscriberID:   "agent-b",
		Status:         "COMPLETED",
		Message:        "also done",
		// CreatedAt defaults to now (within grace period)
	}))

	// Create a dispatched agent notification (should be excluded).
	require.NoError(t, s.CreateNotification(ctx, &store.Notification{
		ID:             uuid.NewString(),
		SubscriptionID: uuid.NewString(),
		AgentID:        uuid.NewString(),
		ProjectID:      projectID.String(),
		SubscriberType: store.SubscriberTypeAgent,
		SubscriberID:   "agent-c",
		Status:         "COMPLETED",
		Message:        "dispatched",
		Dispatched:     true,
		CreatedAt:      oldTime,
	}))

	// Create an undispatched USER notification (should be excluded).
	require.NoError(t, s.CreateNotification(ctx, &store.Notification{
		ID:             uuid.NewString(),
		SubscriptionID: uuid.NewString(),
		AgentID:        uuid.NewString(),
		ProjectID:      projectID.String(),
		SubscriberType: "user",
		SubscriberID:   "user-1",
		Status:         "COMPLETED",
		Message:        "user notif",
		CreatedAt:      oldTime,
	}))

	// Sweep mode (empty brokerID)
	notifs, err := s.GetUndispatchedAgentNotifications(ctx, "")
	require.NoError(t, err)

	// Should only return the old agent notification
	require.Len(t, notifs, 1)
	assert.Equal(t, "agent-a", notifs[0].SubscriberID)
	assert.False(t, notifs[0].Dispatched)
}

func TestGetUndispatchedAgentNotifications_BrokerFilter(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	s := NewNotificationStore(client)

	projectID := uuid.New()
	brokerID := "broker-for-test"

	// Create a project (required as FK for agents).
	_, err := client.Project.Create().
		SetID(projectID).
		SetName("Test Project").
		SetSlug("test-project").
		Save(ctx)
	require.NoError(t, err)

	// Create an agent with the target broker.
	agentID := uuid.New()
	_, err = client.Agent.Create().
		SetID(agentID).
		SetSlug("agent-on-broker").
		SetName("Agent On Broker").
		SetProjectID(projectID).
		SetRuntimeBrokerID(brokerID).
		Save(ctx)
	require.NoError(t, err)

	// Create another agent with a different broker.
	otherAgentID := uuid.New()
	_, err = client.Agent.Create().
		SetID(otherAgentID).
		SetSlug("agent-other-broker").
		SetName("Agent Other Broker").
		SetProjectID(projectID).
		SetRuntimeBrokerID("different-broker").
		Save(ctx)
	require.NoError(t, err)

	// Create undispatched notifications for both agents, backdated past grace period.
	oldTime := time.Now().Add(-2 * time.Minute)

	require.NoError(t, s.CreateNotification(ctx, &store.Notification{
		ID:             uuid.NewString(),
		SubscriptionID: uuid.NewString(),
		AgentID:        uuid.NewString(),
		ProjectID:      projectID.String(),
		SubscriberType: store.SubscriberTypeAgent,
		SubscriberID:   "agent-on-broker",
		Status:         "COMPLETED",
		Message:        "msg1",
		CreatedAt:      oldTime,
	}))

	require.NoError(t, s.CreateNotification(ctx, &store.Notification{
		ID:             uuid.NewString(),
		SubscriptionID: uuid.NewString(),
		AgentID:        uuid.NewString(),
		ProjectID:      projectID.String(),
		SubscriberType: store.SubscriberTypeAgent,
		SubscriberID:   "agent-other-broker",
		Status:         "COMPLETED",
		Message:        "msg2",
		CreatedAt:      oldTime,
	}))

	// Filter by brokerID.
	notifs, err := s.GetUndispatchedAgentNotifications(ctx, brokerID)
	require.NoError(t, err)
	require.Len(t, notifs, 1, "should only return notifications for agents on the target broker")
	assert.Equal(t, "agent-on-broker", notifs[0].SubscriberID)

	// Filter by the other broker.
	notifs2, err := s.GetUndispatchedAgentNotifications(ctx, "different-broker")
	require.NoError(t, err)
	require.Len(t, notifs2, 1)
	assert.Equal(t, "agent-other-broker", notifs2[0].SubscriberID)

	// Sweep mode (all) returns both.
	all, err := s.GetUndispatchedAgentNotifications(ctx, "")
	require.NoError(t, err)
	assert.Len(t, all, 2)
}

func TestPurgeOrphanedNotifications(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	s := NewNotificationStore(client)

	projectID := uuid.New()
	_, err := client.Project.Create().SetID(projectID).SetName("GC Project").SetSlug("gc-project").Save(ctx)
	require.NoError(t, err)
	liveAgentID := uuid.New()
	_, err = client.Agent.Create().SetID(liveAgentID).SetSlug("live").SetName("Live").
		SetProjectID(projectID).Save(ctx)
	require.NoError(t, err)
	liveSub := &store.NotificationSubscription{
		ID: uuid.NewString(), Scope: store.SubscriptionScopeAgent, AgentID: liveAgentID.String(),
		SubscriberType: "user", SubscriberID: "user-1", ProjectID: projectID.String(),
		TriggerActivities: []string{"DELETED"}, CreatedBy: "tester",
	}
	require.NoError(t, s.CreateNotificationSubscription(ctx, liveSub))

	newNotif := func(agentID, subID string, acked bool) string {
		t.Helper()
		id := uuid.NewString()
		require.NoError(t, s.CreateNotification(ctx, &store.Notification{
			ID: id, SubscriptionID: subID, AgentID: agentID, ProjectID: projectID.String(),
			SubscriberType: "user", SubscriberID: "user-1", Status: "DELETED", Message: "deleted",
		}))
		if acked {
			require.NoError(t, s.AcknowledgeNotification(ctx, id))
		}
		return id
	}
	goneAgent, goneSub := uuid.NewString(), uuid.NewString()
	orphanAcked := newNotif(goneAgent, goneSub, true)
	orphanUnacked := newNotif(goneAgent, goneSub, false)
	agentLive := newNotif(liveAgentID.String(), goneSub, true)
	subLive := newNotif(goneAgent, liveSub.ID, true)

	purged, err := s.PurgeOrphanedNotifications(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, purged)

	_, err = s.GetNotification(ctx, orphanAcked)
	assert.ErrorIs(t, err, store.ErrNotFound, "acknowledged orphan is removed")
	for name, id := range map[string]string{
		"unacknowledged orphan": orphanUnacked,
		"agent still present":   agentLive,
		"subscription present":  subLive,
	} {
		_, err := s.GetNotification(ctx, id)
		assert.NoError(t, err, "%s must be kept", name)
	}

	purged, err = s.PurgeOrphanedNotifications(ctx)
	require.NoError(t, err)
	assert.Equal(t, 0, purged, "a second run removes nothing")
}

func TestPurgeOrphanedNotifications_DeletesInBatches(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	s := NewNotificationStore(client)

	prev := orphanPurgeBatchSize
	orphanPurgeBatchSize = 2
	t.Cleanup(func() { orphanPurgeBatchSize = prev })

	var deletes int
	client.Notification.Use(func(next ent.Mutator) ent.Mutator {
		return ent.MutateFunc(func(ctx context.Context, m ent.Mutation) (ent.Value, error) {
			if m.Op().Is(ent.OpDelete) {
				deletes++
			}
			return next.Mutate(ctx, m)
		})
	})

	projectID := uuid.New()
	_, err := client.Project.Create().SetID(projectID).SetName("Batch Project").SetSlug("batch-project").Save(ctx)
	require.NoError(t, err)
	const orphans = 5
	for i := 0; i < orphans; i++ {
		id := uuid.NewString()
		require.NoError(t, s.CreateNotification(ctx, &store.Notification{
			ID: id, SubscriptionID: uuid.NewString(), AgentID: uuid.NewString(),
			ProjectID: projectID.String(), SubscriberType: "user", SubscriberID: "user-1",
			Status: "DELETED", Message: "deleted",
		}))
		require.NoError(t, s.AcknowledgeNotification(ctx, id))
	}

	purged, err := s.PurgeOrphanedNotifications(ctx)
	require.NoError(t, err)
	assert.Equal(t, orphans, purged, "every orphan is removed across batches")
	assert.Equal(t, 3, deletes, "5 rows in batches of 2 take 3 delete statements")

	purged, err = s.PurgeOrphanedNotifications(ctx)
	require.NoError(t, err)
	assert.Equal(t, 0, purged)
}

// A full batch whose delete removes no rows ends the purge instead of
// selecting the same rows again.
func TestPurgeOrphanedNotifications_StopsWhenDeleteRemovesNothing(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	s := NewNotificationStore(client)

	prev := orphanPurgeBatchSize
	orphanPurgeBatchSize = 2
	t.Cleanup(func() { orphanPurgeBatchSize = prev })

	projectID := uuid.New()
	_, err := client.Project.Create().SetID(projectID).SetName("Stuck Project").SetSlug("stuck-project").Save(ctx)
	require.NoError(t, err)
	for i := 0; i < orphanPurgeBatchSize; i++ {
		id := uuid.NewString()
		require.NoError(t, s.CreateNotification(ctx, &store.Notification{
			ID: id, SubscriptionID: uuid.NewString(), AgentID: uuid.NewString(),
			ProjectID: projectID.String(), SubscriberType: "user", SubscriberID: "user-1",
			Status: "DELETED", Message: "deleted",
		}))
		require.NoError(t, s.AcknowledgeNotification(ctx, id))
	}

	// Every delete removes nothing. Past a few attempts, fail the delete
	// so a looping purge returns an error instead of hanging the test.
	var deletes int
	client.Notification.Use(func(next ent.Mutator) ent.Mutator {
		return ent.MutateFunc(func(ctx context.Context, m ent.Mutation) (ent.Value, error) {
			if !m.Op().Is(ent.OpDelete) {
				return next.Mutate(ctx, m)
			}
			deletes++
			if deletes > 5 {
				return nil, errors.New("purge kept deleting the same rows")
			}
			return 0, nil
		})
	})

	purged, err := s.PurgeOrphanedNotifications(ctx)
	require.NoError(t, err)
	assert.Equal(t, 0, purged)
	assert.Equal(t, 1, deletes, "the purge stops after one delete that removes nothing")
}

func TestNotificationStore_UpdateNotificationContent(t *testing.T) {
	s := newTestNotificationStore(t)
	ctx := context.Background()
	created := time.Now().UTC().Truncate(time.Second)
	n := &store.Notification{
		ID: uuid.NewString(), SubscriptionID: store.CreatorFallbackSubscriptionID, AgentID: uuid.Nil.String(),
		ProjectID: uuid.Nil.String(), SubscriberType: store.SubscriberTypeUser, SubscriberID: "user-1",
		Status: "SECRET_PENDING", Message: "first", CreatedAt: created, Kind: "secret_pending",
		ResourceType: "pending_secret", ResourceID: "pend-1",
	}
	require.NoError(t, s.CreateNotification(ctx, n))
	require.NoError(t, s.AcknowledgeNotification(ctx, n.ID))

	require.NoError(t, s.UpdateNotificationContent(ctx, n.ID, "second", "pend-2"))
	got, err := s.GetNotification(ctx, n.ID)
	require.NoError(t, err)
	assert.Equal(t, "second", got.Message)
	assert.Equal(t, "pend-2", got.ResourceID)
	assert.False(t, got.Acknowledged, "an updated notification shows again")
	assert.True(t, got.CreatedAt.Equal(created))
	assert.Equal(t, "secret_pending", got.Kind)

	assert.ErrorIs(t, s.UpdateNotificationContent(ctx, uuid.NewString(), "x", "y"), store.ErrNotFound)
}

func TestNotificationStore_UpdateNotificationState(t *testing.T) {
	s := newTestNotificationStore(t)
	ctx := context.Background()
	created := time.Now().UTC().Add(-10 * time.Minute).Truncate(time.Second)
	n := &store.Notification{
		ID:             uuid.NewString(),
		SubscriptionID: store.CreatorFallbackSubscriptionID,
		AgentID:        uuid.Nil.String(),
		ProjectID:      uuid.Nil.String(),
		SubscriberType: store.SubscriberTypeUser,
		SubscriberID:   "user-1",
		Status:         store.NotificationStatusDecisionsWaiting,
		Message:        "3 decisions are waiting on you in 1 project",
		CreatedAt:      created,
		Kind:           store.NotificationKindDecisionsWaiting,
		ResourceType:   store.NotificationResourceDecisions,
		ResourceID:     "3",
	}
	require.NoError(t, s.CreateNotification(ctx, n))
	require.NoError(t, s.AcknowledgeNotification(ctx, n.ID))

	// Conditional keep-state update fails with ErrVersionConflict when observed state mismatches.
	assert.ErrorIs(t,
		s.UpdateNotificationStateIfAcknowledged(ctx, n.ID, "2 decisions are waiting on you in 1 project", "2", false),
		store.ErrVersionConflict,
	)

	// Conditional keep-state update while acknowledged keeps acknowledged=true and CreatedAt unchanged.
	require.NoError(t, s.UpdateNotificationStateIfAcknowledged(ctx, n.ID, "2 decisions are waiting on you in 1 project", "2", true))
	got, err := s.GetNotification(ctx, n.ID)
	require.NoError(t, err)
	assert.Equal(t, "2 decisions are waiting on you in 1 project", got.Message)
	assert.Equal(t, "2", got.ResourceID)
	assert.True(t, got.Acknowledged, "acknowledged state is preserved when requested")
	assert.True(t, got.CreatedAt.Equal(created), "keep path leaves CreatedAt unchanged")
	assert.Equal(t, store.NotificationKindDecisionsWaiting, got.Kind)
	assert.Equal(t, store.NotificationResourceDecisions, got.ResourceType)

	// Increase (acknowledged=false) resurfaces and refreshes CreatedAt to now.
	beforeReset := time.Now().UTC().Add(-time.Second)
	require.NoError(t, s.UpdateNotificationState(ctx, n.ID, "4 decisions are waiting on you in 2 projects", "4", false))
	got, err = s.GetNotification(ctx, n.ID)
	require.NoError(t, err)
	assert.Equal(t, "4 decisions are waiting on you in 2 projects", got.Message)
	assert.Equal(t, "4", got.ResourceID)
	assert.False(t, got.Acknowledged, "acknowledged=false resurfaces the notification")
	assert.True(t, got.CreatedAt.After(created), "reset-to-unacknowledged refreshes CreatedAt")
	assert.False(t, got.CreatedAt.Before(beforeReset))
	resurfacedAt := got.CreatedAt

	// Keep-state update while unacknowledged keeps acknowledged=false and CreatedAt unchanged.
	require.NoError(t, s.UpdateNotificationStateIfAcknowledged(ctx, n.ID, "3 decisions are waiting on you in 1 project", "3", false))
	got, err = s.GetNotification(ctx, n.ID)
	require.NoError(t, err)
	assert.False(t, got.Acknowledged)
	assert.Equal(t, "3", got.ResourceID)
	assert.True(t, got.CreatedAt.Equal(resurfacedAt), "keep path leaves CreatedAt unchanged when unacknowledged")

	// Clear path (acknowledged=true) sets acknowledged=true and keeps CreatedAt unchanged.
	require.NoError(t, s.UpdateNotificationState(ctx, n.ID, "No decisions are waiting on you", "0", true))
	got, err = s.GetNotification(ctx, n.ID)
	require.NoError(t, err)
	assert.True(t, got.Acknowledged)
	assert.Equal(t, "0", got.ResourceID)
	assert.True(t, got.CreatedAt.Equal(resurfacedAt))

	// UpdateNotificationContent keeps its always-unacknowledge + preserve-CreatedAt contract.
	require.NoError(t, s.UpdateNotificationContent(ctx, n.ID, "5 decisions are waiting on you in 2 projects", "5"))
	got, err = s.GetNotification(ctx, n.ID)
	require.NoError(t, err)
	assert.False(t, got.Acknowledged)
	assert.True(t, got.CreatedAt.Equal(resurfacedAt))

	assert.ErrorIs(t, s.UpdateNotificationState(ctx, uuid.NewString(), "x", "1", true), store.ErrNotFound)
	assert.ErrorIs(t, s.UpdateNotificationState(ctx, uuid.NewString(), "x", "1", false), store.ErrNotFound)
	assert.ErrorIs(t, s.UpdateNotificationStateIfAcknowledged(ctx, uuid.NewString(), "x", "1", false), store.ErrNotFound)
}

func TestPurgeOrphanedNotifications_PreservesActiveDecisionsWaiting(t *testing.T) {
	s := newTestNotificationStore(t)
	ctx := context.Background()
	n := &store.Notification{
		ID:             uuid.NewString(),
		SubscriptionID: store.CreatorFallbackSubscriptionID,
		AgentID:        uuid.Nil.String(),
		ProjectID:      uuid.Nil.String(),
		SubscriberType: store.SubscriberTypeUser,
		SubscriberID:   "user-1",
		Status:         store.NotificationStatusDecisionsWaiting,
		Message:        "3 decisions are waiting on you in 1 project",
		Acknowledged:   true,
		Kind:           store.NotificationKindDecisionsWaiting,
		ResourceType:   store.NotificationResourceDecisions,
		ResourceID:     "3",
	}
	require.NoError(t, s.CreateNotification(ctx, n))

	// Acknowledged while N > 0 ("Mark read") must survive orphan GC so P=3 is not forgotten.
	purged, err := s.PurgeOrphanedNotifications(ctx)
	require.NoError(t, err)
	assert.Equal(t, 0, purged)
	got, err := s.GetNotification(ctx, n.ID)
	require.NoError(t, err)
	assert.Equal(t, "3", got.ResourceID)
	assert.True(t, got.Acknowledged)

	// Once cleared (N = 0 -> resource_id = "0", acknowledged = true), orphan GC purges it.
	require.NoError(t, s.UpdateNotificationState(ctx, n.ID, "No decisions are waiting on you", "0", true))
	purged, err = s.PurgeOrphanedNotifications(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, purged)
	_, err = s.GetNotification(ctx, n.ID)
	assert.ErrorIs(t, err, store.ErrNotFound)
}

func TestGetNotifications_BoundedToDefaultLimit(t *testing.T) {
	assert.Equal(t, 200, defaultNotificationListLimit)
	orig := defaultNotificationListLimit
	defaultNotificationListLimit = 5
	t.Cleanup(func() { defaultNotificationListLimit = orig })

	s := newTestNotificationStore(t)
	ctx := context.Background()
	agentID := uuid.NewString()
	projectID := uuid.NewString()
	base := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)

	for i := 0; i < 8; i++ {
		n := &store.Notification{
			ID:             uuid.NewString(),
			SubscriptionID: store.CreatorFallbackSubscriptionID,
			AgentID:        agentID,
			ProjectID:      projectID,
			SubscriberType: store.SubscriberTypeUser,
			SubscriberID:   "user-bounded",
			Status:         "COMPLETED",
			Message:        fmt.Sprintf("msg-%d", i),
			CreatedAt:      base.Add(time.Duration(i) * time.Minute),
		}
		require.NoError(t, s.CreateNotification(ctx, n))
	}

	got, err := s.GetNotifications(ctx, store.SubscriberTypeUser, "user-bounded", false)
	require.NoError(t, err)
	require.Len(t, got, 5)
	assert.Equal(t, "msg-7", got[0].Message, "newest first")
	assert.Equal(t, "msg-3", got[4].Message)

	gotByAgent, err := s.GetNotificationsByAgent(ctx, agentID, store.SubscriberTypeUser, "user-bounded", false)
	require.NoError(t, err)
	require.Len(t, gotByAgent, 5)
	assert.Equal(t, "msg-7", gotByAgent[0].Message, "newest first")
	assert.Equal(t, "msg-3", gotByAgent[4].Message)
}

func TestPurgeStaleNotifications(t *testing.T) {
	origBatch := orphanPurgeBatchSize
	orphanPurgeBatchSize = 2
	t.Cleanup(func() { orphanPurgeBatchSize = origBatch })

	s := newTestNotificationStore(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	ackedCutoff := now.Add(-30 * 24 * time.Hour)
	unackedCutoff := now.Add(-90 * 24 * time.Hour)
	recentTime := ackedCutoff.Add(24 * time.Hour)     // newer than both cutoffs
	midTime := ackedCutoff.Add(-24 * time.Hour)       // older than ackedCutoff, newer than unackedCutoff
	veryOldTime := unackedCutoff.Add(-24 * time.Hour) // older than both cutoffs
	agentID := uuid.NewString()
	projectID := uuid.NewString()

	mk := func(n *store.Notification) string {
		n.ID = uuid.NewString()
		if n.SubscriptionID == "" {
			n.SubscriptionID = store.CreatorFallbackSubscriptionID
		}
		if n.AgentID == "" {
			n.AgentID = agentID
		}
		if n.ProjectID == "" {
			n.ProjectID = projectID
		}
		if n.Status == "" {
			n.Status = "COMPLETED"
		}
		require.NoError(t, s.CreateNotification(ctx, n))
		return n.ID
	}

	// Eligible for purge via ackedCutoff:
	oldAckUser1 := mk(&store.Notification{
		SubscriberType: store.SubscriberTypeUser,
		SubscriberID:   "u1",
		Message:        "old ack 1",
		Acknowledged:   true,
		CreatedAt:      midTime,
	})
	oldAckUser2 := mk(&store.Notification{
		SubscriberType: store.SubscriberTypeUser,
		SubscriberID:   "u1",
		Message:        "old ack 2",
		Acknowledged:   true,
		CreatedAt:      midTime.Add(-time.Minute),
	})
	oldClearedDecisions := mk(&store.Notification{
		SubscriberType: store.SubscriberTypeUser,
		SubscriberID:   "u1",
		Status:         store.NotificationStatusDecisionsWaiting,
		Message:        "cleared decisions",
		Acknowledged:   true,
		Kind:           store.NotificationKindDecisionsWaiting,
		ResourceType:   store.NotificationResourceDecisions,
		ResourceID:     "0",
		CreatedAt:      midTime,
	})
	oldFailedAgent := mk(&store.Notification{
		SubscriberType:  store.SubscriberTypeAgent,
		SubscriberID:    "a1",
		Message:         "expired agent notif",
		Acknowledged:    false,
		Dispatched:      true,
		DispatchOutcome: store.NotificationOutcomeFailed,
		DispatchReason:  store.NotificationReasonExpired,
		CreatedAt:       midTime,
	})

	// Eligible for purge via unackedCutoff:
	veryOldUnackUser := mk(&store.Notification{
		SubscriberType: store.SubscriberTypeUser,
		SubscriberID:   "u1",
		Message:        "very old unack user",
		Acknowledged:   false,
		CreatedAt:      veryOldTime,
	})
	veryOldDeliveredAgent := mk(&store.Notification{
		SubscriberType:  store.SubscriberTypeAgent,
		SubscriberID:    "a1",
		Message:         "very old delivered unacked agent notif",
		Acknowledged:    false,
		Dispatched:      true,
		DispatchOutcome: store.NotificationOutcomeDelivered,
		CreatedAt:       veryOldTime,
	})
	veryOldClearedUnackDecisions := mk(&store.Notification{
		SubscriberType: store.SubscriberTypeUser,
		SubscriberID:   "u1",
		Status:         store.NotificationStatusDecisionsWaiting,
		Message:        "very old cleared unack decisions",
		Acknowledged:   false,
		Kind:           store.NotificationKindDecisionsWaiting,
		ResourceType:   store.NotificationResourceDecisions,
		ResourceID:     "0",
		CreatedAt:      veryOldTime,
	})

	// Must be preserved:
	recentAckUser := mk(&store.Notification{
		SubscriberType: store.SubscriberTypeUser,
		SubscriberID:   "u1",
		Message:        "recent ack",
		Acknowledged:   true,
		CreatedAt:      recentTime,
	})
	recentUnackUser := mk(&store.Notification{
		SubscriberType: store.SubscriberTypeUser,
		SubscriberID:   "u1",
		Message:        "recent unack user",
		Acknowledged:   false,
		CreatedAt:      recentTime,
	})
	midUnackUser := mk(&store.Notification{
		SubscriberType: store.SubscriberTypeUser,
		SubscriberID:   "u1",
		Message:        "mid-age unack user",
		Acknowledged:   false,
		CreatedAt:      midTime,
	})
	oldActiveDecisions := mk(&store.Notification{
		SubscriberType: store.SubscriberTypeUser,
		SubscriberID:   "u1",
		Status:         store.NotificationStatusDecisionsWaiting,
		Message:        "active decisions high-water mark",
		Acknowledged:   true,
		Kind:           store.NotificationKindDecisionsWaiting,
		ResourceType:   store.NotificationResourceDecisions,
		ResourceID:     "3",
		CreatedAt:      veryOldTime,
	})
	veryOldUnackActiveDecisions := mk(&store.Notification{
		SubscriberType: store.SubscriberTypeUser,
		SubscriberID:   "u1",
		Status:         store.NotificationStatusDecisionsWaiting,
		Message:        "active unack decisions",
		Acknowledged:   false,
		Kind:           store.NotificationKindDecisionsWaiting,
		ResourceType:   store.NotificationResourceDecisions,
		ResourceID:     "2",
		CreatedAt:      veryOldTime,
	})
	recentFailedAgent := mk(&store.Notification{
		SubscriberType:  store.SubscriberTypeAgent,
		SubscriberID:    "a1",
		Message:         "recent failed agent notif",
		Acknowledged:    false,
		Dispatched:      true,
		DispatchOutcome: store.NotificationOutcomeFailed,
		CreatedAt:       recentTime,
	})
	midDeliveredAgent := mk(&store.Notification{
		SubscriberType:  store.SubscriberTypeAgent,
		SubscriberID:    "a1",
		Message:         "mid-age delivered unacked agent notif",
		Acknowledged:    false,
		Dispatched:      true,
		DispatchOutcome: store.NotificationOutcomeDelivered,
		CreatedAt:       midTime,
	})

	purged, err := s.PurgeStaleNotifications(ctx, ackedCutoff, unackedCutoff)
	require.NoError(t, err)
	assert.Equal(t, 7, purged)

	for _, id := range []string{
		oldAckUser1, oldAckUser2, oldClearedDecisions, oldFailedAgent,
		veryOldUnackUser, veryOldDeliveredAgent, veryOldClearedUnackDecisions,
	} {
		_, err := s.GetNotification(ctx, id)
		assert.ErrorIs(t, err, store.ErrNotFound, "expected %s to be purged", id)
	}
	for _, id := range []string{
		recentAckUser, recentUnackUser, midUnackUser,
		oldActiveDecisions, veryOldUnackActiveDecisions,
		recentFailedAgent, midDeliveredAgent,
	} {
		_, err := s.GetNotification(ctx, id)
		assert.NoError(t, err, "expected %s to be preserved", id)
	}

	// Second call is idempotent.
	purged, err = s.PurgeStaleNotifications(ctx, ackedCutoff, unackedCutoff)
	require.NoError(t, err)
	assert.Equal(t, 0, purged)
}

func TestPurgeStaleNotifications_ZeroCutoffs(t *testing.T) {
	s := newTestNotificationStore(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	ackedCutoff := now.Add(-30 * 24 * time.Hour)
	veryOldTime := now.Add(-120 * 24 * time.Hour)

	oldAck := &store.Notification{
		ID:             uuid.NewString(),
		SubscriptionID: store.CreatorFallbackSubscriptionID,
		AgentID:        uuid.NewString(),
		ProjectID:      uuid.NewString(),
		SubscriberType: store.SubscriberTypeUser,
		SubscriberID:   "u1",
		Status:         "COMPLETED",
		Message:        "old ack",
		Acknowledged:   true,
		CreatedAt:      veryOldTime,
	}
	oldUnack := &store.Notification{
		ID:             uuid.NewString(),
		SubscriptionID: store.CreatorFallbackSubscriptionID,
		AgentID:        uuid.NewString(),
		ProjectID:      uuid.NewString(),
		SubscriberType: store.SubscriberTypeUser,
		SubscriberID:   "u1",
		Status:         "COMPLETED",
		Message:        "old unack",
		Acknowledged:   false,
		CreatedAt:      veryOldTime,
	}
	require.NoError(t, s.CreateNotification(ctx, oldAck))
	require.NoError(t, s.CreateNotification(ctx, oldUnack))

	// Both cutoffs zero: no-op.
	purged, err := s.PurgeStaleNotifications(ctx, time.Time{}, time.Time{})
	require.NoError(t, err)
	assert.Equal(t, 0, purged)

	// Zero unackedCutoff: only acknowledged notifications are purged.
	purged, err = s.PurgeStaleNotifications(ctx, ackedCutoff, time.Time{})
	require.NoError(t, err)
	assert.Equal(t, 1, purged)
	_, err = s.GetNotification(ctx, oldAck.ID)
	assert.ErrorIs(t, err, store.ErrNotFound)
	_, err = s.GetNotification(ctx, oldUnack.ID)
	assert.NoError(t, err)
}

func TestNotificationStore_ActivitySincePartialUniqueIndex(t *testing.T) {
	ctx := context.Background()
	s := newTestNotificationStore(t)

	projectID := uuid.NewString()
	subID1 := uuid.NewString()
	subID2 := uuid.NewString()
	agentID1 := uuid.NewString()
	agentID2 := uuid.NewString()
	t1 := time.Date(2026, 6, 1, 12, 0, 0, 123000000, time.UTC)
	t2 := t1.Add(10 * time.Second)

	newNotif := func(subID, agentID, subscriberID, status string, anchor *time.Time) *store.Notification {
		return &store.Notification{
			ID:             uuid.NewString(),
			SubscriptionID: subID,
			AgentID:        agentID,
			ProjectID:      projectID,
			SubscriberType: store.SubscriberTypeAgent,
			SubscriberID:   subscriberID,
			Status:         status,
			Message:        "notice",
			CreatedAt:      time.Now().UTC(),
			ActivitySince:  anchor,
		}
	}

	// 1. Persisting with ActivitySince round-trips it in UTC.
	first := newNotif(subID1, agentID1, "sub-a", "IDLE", &t1)
	require.NoError(t, s.CreateNotification(ctx, first))

	got, err := s.GetNotification(ctx, first.ID)
	require.NoError(t, err)
	require.NotNil(t, got.ActivitySince)
	assert.True(t, got.ActivitySince.Equal(t1))

	last, err := s.GetLastNotification(ctx, subID1, agentID1)
	require.NoError(t, err)
	require.NotNil(t, last)
	require.NotNil(t, last.ActivitySince)
	assert.True(t, last.ActivitySince.Equal(t1))

	// 2. Duplicate (subscriber_type, subscriber_id, agent_id, status, activity_since)
	// with the same subscription_id returns store.ErrAlreadyExists.
	dupSameSub := newNotif(subID1, agentID1, "sub-a", "IDLE", &t1)
	assert.ErrorIs(t, s.CreateNotification(ctx, dupSameSub), store.ErrAlreadyExists)

	// 3. Overlapping subscription_id for the same subscriber, agent, status, and
	// activity_since also returns store.ErrAlreadyExists.
	dupOverlapSub := newNotif(subID2, agentID1, "sub-a", "IDLE", &t1)
	assert.ErrorIs(t, s.CreateNotification(ctx, dupOverlapSub), store.ErrAlreadyExists)

	// 4. Different agent_id on the same project-scoped subscription and exact same
	// activity_since is allowed.
	otherAgent := newNotif(subID1, agentID2, "sub-a", "IDLE", &t1)
	require.NoError(t, s.CreateNotification(ctx, otherAgent))

	// 5. Different status or different activity_since for the same (subscriber, agent)
	// is allowed.
	otherStatus := newNotif(subID1, agentID1, "sub-a", "COMPLETED", &t1)
	require.NoError(t, s.CreateNotification(ctx, otherStatus))

	otherPeriod := newNotif(subID1, agentID1, "sub-a", "IDLE", &t2)
	require.NoError(t, s.CreateNotification(ctx, otherPeriod))

	// 6. Different subscriber_id for the same (agent, status, activity_since) is allowed.
	otherSubscriber := newNotif(subID1, agentID1, "sub-b", "IDLE", &t1)
	require.NoError(t, s.CreateNotification(ctx, otherSubscriber))

	// 7. Multiple rows with nil ActivitySince are allowed (excluded from partial unique index).
	nil1 := newNotif(subID1, agentID1, "sub-a", "IDLE", nil)
	nil2 := newNotif(subID1, agentID1, "sub-a", "IDLE", nil)
	require.NoError(t, s.CreateNotification(ctx, nil1))
	require.NoError(t, s.CreateNotification(ctx, nil2))

	// 8. A non-nil pointer to zero time.Time{} is normalized to NULL and never enters
	// the partial unique index.
	zeroTime := time.Time{}
	zero1 := newNotif(subID1, agentID1, "sub-a", "IDLE", &zeroTime)
	zero2 := newNotif(subID1, agentID1, "sub-a", "IDLE", &zeroTime)
	require.NoError(t, s.CreateNotification(ctx, zero1))
	require.NoError(t, s.CreateNotification(ctx, zero2))

	gotZero, err := s.GetNotification(ctx, zero1.ID)
	require.NoError(t, err)
	assert.Nil(t, gotZero.ActivitySince, "zero time.Time must be stored as NULL")
}
