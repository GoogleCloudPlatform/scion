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

package hub

import (
	"context"
	"fmt"
	"log/slog"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNotificationDispatcher_HappyPath(t *testing.T) {
	env := setupNotificationTest(t)
	env.nd.Start()
	defer env.nd.Stop()

	env.publishStatus("completed")

	require.Eventually(t, func() bool {
		return len(env.dispatcher.getCalls()) == 1
	}, 2*time.Second, 50*time.Millisecond)

	calls := env.dispatcher.getCalls()
	assert.Equal(t, env.subscriber.ID, calls[0].Agent.ID)
	assert.Contains(t, calls[0].Message, "watched-agent has reached a state of COMPLETED")
	assert.False(t, calls[0].Interrupt)

	// Verify structured message was produced
	sm := calls[0].StructuredMessage
	require.NotNil(t, sm, "structured message should be set")
	assert.Equal(t, "agent:watched-agent", sm.Sender)
	assert.Equal(t, "agent:subscriber-agent", sm.Recipient)
	assert.Equal(t, messages.TypeStateChange, sm.Type)
	assert.Contains(t, sm.Msg, "watched-agent has reached a state of COMPLETED")

	// Verify notification was stored
	notifs, err := env.store.GetNotifications(context.Background(), store.SubscriberTypeAgent, env.subscriber.Slug, false)
	require.NoError(t, err)
	assert.Len(t, notifs, 1)
	assert.Equal(t, "COMPLETED", notifs[0].Status)
	assert.True(t, notifs[0].Dispatched)
}

func TestNotificationDispatcher_NonMatchingStatus(t *testing.T) {
	env := setupNotificationTest(t)
	env.nd.Start()
	defer env.nd.Stop()

	env.publishStatus("running")

	// Give time for event to be processed
	time.Sleep(200 * time.Millisecond)

	assert.Empty(t, env.dispatcher.getCalls())

	notifs, err := env.store.GetNotifications(context.Background(), store.SubscriberTypeAgent, env.subscriber.Slug, false)
	require.NoError(t, err)
	assert.Empty(t, notifs)
}

func TestNotificationDispatcher_Dedup(t *testing.T) {
	env := setupNotificationTest(t)
	env.nd.Start()
	defer env.nd.Stop()

	env.publishStatus("completed")

	require.Eventually(t, func() bool {
		return len(env.dispatcher.getCalls()) == 1
	}, 2*time.Second, 50*time.Millisecond)

	// Publish same status again
	env.publishStatus("completed")

	// Wait and verify no additional dispatch
	time.Sleep(200 * time.Millisecond)
	assert.Len(t, env.dispatcher.getCalls(), 1)

	notifs, err := env.store.GetNotifications(context.Background(), store.SubscriberTypeAgent, env.subscriber.Slug, false)
	require.NoError(t, err)
	assert.Len(t, notifs, 1)
}

func TestNotificationDispatcher_DifferentStatuses(t *testing.T) {
	env := setupNotificationTest(t)
	env.nd.Start()
	defer env.nd.Stop()

	env.publishStatus("completed")

	require.Eventually(t, func() bool {
		return len(env.dispatcher.getCalls()) == 1
	}, 2*time.Second, 50*time.Millisecond)

	env.publishStatus("waiting_for_input")

	require.Eventually(t, func() bool {
		return len(env.dispatcher.getCalls()) == 2
	}, 2*time.Second, 50*time.Millisecond)

	calls := env.dispatcher.getCalls()
	assert.Contains(t, calls[0].Message, "COMPLETED")
	assert.Contains(t, calls[1].Message, "WAITING_FOR_INPUT")
}

func TestNotificationDispatcher_NoSubscriptions(t *testing.T) {
	env := setupNotificationTest(t)
	env.nd.Start()
	defer env.nd.Stop()

	// Publish status for an agent with no subscriptions
	env.pub.PublishAgentStatus(context.Background(), &store.Agent{
		ID:        api.NewUUID(), // different agent
		ProjectID: env.project.ID,
		Phase:     string(state.PhaseRunning),
		Activity:  "completed",
	})

	time.Sleep(200 * time.Millisecond)
	assert.Empty(t, env.dispatcher.getCalls())
}

func TestNotificationDispatcher_SubscriberAgentNotFound(t *testing.T) {
	env := setupNotificationTest(t)

	// Delete the subscriber agent
	require.NoError(t, env.store.DeleteAgent(context.Background(), env.subscriber.ID))

	env.nd.Start()
	defer env.nd.Stop()

	env.publishStatus("completed")

	// Wait for processing
	time.Sleep(200 * time.Millisecond)

	// No dispatch call since subscriber not found
	assert.Empty(t, env.dispatcher.getCalls())

	// Notification should still be stored
	notifs, err := env.store.GetNotifications(context.Background(), store.SubscriberTypeAgent, env.subscriber.Slug, false)
	require.NoError(t, err)
	assert.Len(t, notifs, 1)
	assert.False(t, notifs[0].Dispatched) // not dispatched since subscriber was not found
}

func TestNotificationDispatcher_SubscriberNoBroker(t *testing.T) {
	env := setupNotificationTest(t)

	// Update subscriber to have no broker
	env.subscriber.RuntimeBrokerID = ""
	require.NoError(t, env.store.UpdateAgent(context.Background(), env.subscriber))

	env.nd.Start()
	defer env.nd.Stop()

	env.publishStatus("completed")

	// Wait for processing
	time.Sleep(200 * time.Millisecond)

	// No DispatchAgentMessage call
	assert.Empty(t, env.dispatcher.getCalls())

	// Notification should be stored but NOT marked dispatched — the notification
	// was never delivered so falsely marking it dispatched would silently lose it.
	notifs, err := env.store.GetNotifications(context.Background(), store.SubscriberTypeAgent, env.subscriber.Slug, false)
	require.NoError(t, err)
	assert.Len(t, notifs, 1)
	assert.False(t, notifs[0].Dispatched, "notification must not be marked dispatched when agent has no RuntimeBrokerID")
}

func TestNotificationDispatcher_DispatchFailure(t *testing.T) {
	env := setupNotificationTest(t)
	env.dispatcher.returnErr = fmt.Errorf("broker unavailable")

	env.nd.Start()
	defer env.nd.Stop()

	env.publishStatus("completed")

	require.Eventually(t, func() bool {
		return len(env.dispatcher.getCalls()) == 1
	}, 2*time.Second, 50*time.Millisecond)

	// A failed delivery stores the notification but does NOT mark it
	// dispatched, so the dispatch sweep retries it (ptone/scion#2743).
	// The dispatch call is recorded before dispatchToAgent finishes. It runs
	// synchronously in the dispatcher goroutine, and Stop waits for that
	// goroutine, so the final state is settled after Stop (the deferred Stop
	// is a no-op).
	env.nd.Stop()
	notifs, err := env.store.GetNotifications(context.Background(), store.SubscriberTypeAgent, env.subscriber.Slug, false)
	require.NoError(t, err)
	require.Len(t, notifs, 1)
	assert.False(t, notifs[0].Dispatched, "a failed delivery must not be marked dispatched")
	assert.Equal(t, 1, notifs[0].DispatchAttempts, "the failed attempt must be counted (ptone/scion#4800)")
	assert.Empty(t, notifs[0].DispatchOutcome, "a failed attempt that will be retried has no outcome yet")
}

// A delivered primary dispatch stores the delivered outcome and its one
// attempt (ptone/scion#4800).
func TestNotificationDispatcher_DeliveredRecordsOutcomeAndAttempt(t *testing.T) {
	env := setupNotificationTest(t)
	env.nd.Start()
	defer env.nd.Stop()

	env.publishStatus("completed")

	require.Eventually(t, func() bool {
		return len(env.dispatcher.getCalls()) == 1
	}, 2*time.Second, 50*time.Millisecond)
	// Stop waits for the dispatcher goroutine, so the stored state is
	// settled afterwards (the deferred Stop is a no-op).
	env.nd.Stop()

	notifs, err := env.store.GetNotifications(context.Background(), store.SubscriberTypeAgent, env.subscriber.Slug, false)
	require.NoError(t, err)
	require.Len(t, notifs, 1)
	assert.True(t, notifs[0].Dispatched)
	assert.Equal(t, store.NotificationOutcomeDelivered, notifs[0].DispatchOutcome)
	assert.Equal(t, 1, notifs[0].DispatchAttempts)
}

func TestNotificationDispatcher_UserSubscriber(t *testing.T) {
	env := setupNotificationTest(t)

	// Replace the agent subscription with a user subscription
	require.NoError(t, env.store.DeleteNotificationSubscription(context.Background(), env.sub.ID))
	userSub := &store.NotificationSubscription{
		ID:                api.NewUUID(),
		AgentID:           env.watched.ID,
		SubscriberType:    store.SubscriberTypeUser,
		SubscriberID:      "user-123",
		ProjectID:         env.project.ID,
		TriggerActivities: []string{"COMPLETED"},
		CreatedAt:         time.Now().Add(-time.Minute), // Predate agent creation so stale filter doesn't skip
		CreatedBy:         "test",
	}
	require.NoError(t, env.store.CreateNotificationSubscription(context.Background(), userSub))

	env.nd.Start()
	defer env.nd.Stop()

	env.publishStatus("completed")

	// Wait for processing
	time.Sleep(200 * time.Millisecond)

	// No dispatch call for user subscribers
	assert.Empty(t, env.dispatcher.getCalls())

	// But notification should be stored
	notifs, err := env.store.GetNotifications(context.Background(), store.SubscriberTypeUser, "user-123", false)
	require.NoError(t, err)
	require.Len(t, notifs, 1)
	assert.Equal(t, "COMPLETED", notifs[0].Status)

	// Inbox message should also be created (no broker → direct persistence)
	msgs, err := env.store.ListMessages(context.Background(), store.MessageFilter{
		RecipientID: "user-123",
		ProjectID:   env.project.ID,
	}, store.ListOptions{})
	require.NoError(t, err)
	require.Len(t, msgs.Items, 1)
	assert.Equal(t, "agent:watched-agent", msgs.Items[0].Sender)
	assert.Equal(t, "user:user-123", msgs.Items[0].Recipient)
	assert.Equal(t, messages.TypeStateChange, msgs.Items[0].Type)
}

func TestNotificationDispatcher_UserSubscriberInboxWithBroker(t *testing.T) {
	env := setupNotificationTest(t)

	// Replace the agent subscription with a user subscription
	require.NoError(t, env.store.DeleteNotificationSubscription(context.Background(), env.sub.ID))
	userSub := &store.NotificationSubscription{
		ID:                api.NewUUID(),
		AgentID:           env.watched.ID,
		SubscriberType:    store.SubscriberTypeUser,
		SubscriberID:      "user-broker-inbox",
		ProjectID:         env.project.ID,
		TriggerActivities: []string{"COMPLETED"},
		CreatedAt:         time.Now().Add(-time.Minute),
		CreatedBy:         "test",
	}
	require.NoError(t, env.store.CreateNotificationSubscription(context.Background(), userSub))

	// A real, started broker proxy: its deliverToUser subscriber persists the
	// published notification, so the notifier must not write the row too
	// (ptone/scion#1906). A non-recording mock here masked the duplicate.
	bus := env.startRealBrokerProxy(t)

	env.nd.Start()
	defer env.nd.Stop()

	env.publishStatus("completed")

	// Exactly one inbox row, written by the broker path.
	msgs := env.settledUserRows(t, "user-broker-inbox")
	assert.Len(t, msgs, 1, "the notification must be persisted exactly once when a broker is present")

	// Broker should receive the notification for external integrations.
	publishes := bus.published()
	require.Len(t, publishes, 1, "broker should receive notification publish")
	assert.Equal(t, messages.TypeStateChange, publishes[0].Type)
}

func TestNotificationDispatcher_UserSubscriberInboxWaitingForInput(t *testing.T) {
	env := setupNotificationTest(t)

	// Set the watched agent's Message field so createInboxMessage uses it
	ctx := context.Background()
	require.NoError(t, env.store.UpdateAgentStatus(ctx, env.watched.ID, store.AgentStatusUpdate{
		Activity: "waiting_for_input",
		Message:  "What branch should I target?",
	}))

	// Replace the agent subscription with a user subscription
	require.NoError(t, env.store.DeleteNotificationSubscription(ctx, env.sub.ID))
	userSub := &store.NotificationSubscription{
		ID:                api.NewUUID(),
		AgentID:           env.watched.ID,
		SubscriberType:    store.SubscriberTypeUser,
		SubscriberID:      "user-wfi",
		ProjectID:         env.project.ID,
		TriggerActivities: []string{"WAITING_FOR_INPUT"},
		CreatedAt:         time.Now().Add(-time.Minute),
		CreatedBy:         "test",
	}
	require.NoError(t, env.store.CreateNotificationSubscription(ctx, userSub))

	env.nd.Start()
	defer env.nd.Stop()

	env.publishStatus("waiting_for_input")

	// Wait for processing
	time.Sleep(300 * time.Millisecond)

	// Inbox message should use the agent's raw Message field and input-needed type
	msgs, err := env.store.ListMessages(ctx, store.MessageFilter{
		RecipientID: "user-wfi",
		ProjectID:   env.project.ID,
	}, store.ListOptions{})
	require.NoError(t, err)
	require.Len(t, msgs.Items, 1)
	assert.Equal(t, "What branch should I target?", msgs.Items[0].Msg)
	assert.Equal(t, messages.TypeInputNeeded, msgs.Items[0].Type)
}

func TestNotificationDispatcher_Stop(t *testing.T) {
	env := setupNotificationTest(t)
	env.nd.Start()
	env.nd.Stop()

	// Publish after stop — should not panic or process
	env.publishStatus("completed")

	time.Sleep(200 * time.Millisecond)
	assert.Empty(t, env.dispatcher.getCalls())
}

func TestNotificationDispatcher_DoubleStop(t *testing.T) {
	env := setupNotificationTest(t)
	env.nd.Start()

	// Calling Stop twice must not panic
	env.nd.Stop()
	env.nd.Stop()
}

func TestNotificationDispatcher_NilDispatcher(t *testing.T) {
	env := setupNotificationTest(t)
	// Replace with a nil-returning getter to simulate no dispatcher available
	env.nd.getDispatcher = func() AgentDispatcher { return nil }

	env.nd.Start()
	defer env.nd.Stop()

	env.publishStatus("completed")

	// Wait for processing
	time.Sleep(200 * time.Millisecond)

	// No dispatch calls since dispatcher is nil
	assert.Empty(t, env.dispatcher.getCalls())

	// Notification should be stored but NOT marked dispatched — the notification
	// was never delivered so falsely marking it dispatched would silently lose it.
	notifs, err := env.store.GetNotifications(context.Background(), store.SubscriberTypeAgent, env.subscriber.Slug, false)
	require.NoError(t, err)
	assert.Len(t, notifs, 1)
	assert.False(t, notifs[0].Dispatched, "notification must not be marked dispatched when no dispatcher is available")
}

func TestNotificationDispatcher_CaseInsensitiveStatus(t *testing.T) {
	env := setupNotificationTest(t)
	env.nd.Start()
	defer env.nd.Stop()

	// Publish lowercase status — should match
	env.publishStatus("completed")

	require.Eventually(t, func() bool {
		return len(env.dispatcher.getCalls()) == 1
	}, 2*time.Second, 50*time.Millisecond)

	// Stored as uppercase
	notifs, err := env.store.GetNotifications(context.Background(), store.SubscriberTypeAgent, env.subscriber.Slug, false)
	require.NoError(t, err)
	require.Len(t, notifs, 1)
	assert.Equal(t, "COMPLETED", notifs[0].Status)
}

func TestFormatNotificationMessage(t *testing.T) {
	tests := []struct {
		name     string
		agent    *store.Agent
		status   string
		expected string
	}{
		{
			name:     "COMPLETED without summary",
			agent:    &store.Agent{Slug: "worker"},
			status:   "COMPLETED",
			expected: "worker has reached a state of COMPLETED",
		},
		{
			name:     "COMPLETED with summary",
			agent:    &store.Agent{Slug: "worker", TaskSummary: "Finished refactoring"},
			status:   "COMPLETED",
			expected: "worker has reached a state of COMPLETED: Finished refactoring",
		},
		{
			name:     "WAITING_FOR_INPUT without message",
			agent:    &store.Agent{Slug: "helper"},
			status:   "WAITING_FOR_INPUT",
			expected: "helper is WAITING_FOR_INPUT",
		},
		{
			name:     "WAITING_FOR_INPUT with message",
			agent:    &store.Agent{Slug: "helper", Message: "Need API key"},
			status:   "WAITING_FOR_INPUT",
			expected: "helper is WAITING_FOR_INPUT: Need API key",
		},
		{
			name:     "IDLE without message",
			agent:    &store.Agent{Slug: "lead"},
			status:   "IDLE",
			expected: "lead is IDLE",
		},
		{
			name:     "IDLE ignores message",
			agent:    &store.Agent{Slug: "lead", Message: "Between assignments"},
			status:   "idle",
			expected: "lead is IDLE",
		},
		{
			name:     "LIMITS_EXCEEDED without message",
			agent:    &store.Agent{Slug: "cruncher"},
			status:   "LIMITS_EXCEEDED",
			expected: "cruncher has reached a state of LIMITS_EXCEEDED",
		},
		{
			name:     "LIMITS_EXCEEDED with message",
			agent:    &store.Agent{Slug: "cruncher", Message: "Token limit reached"},
			status:   "LIMITS_EXCEEDED",
			expected: "cruncher has reached a state of LIMITS_EXCEEDED: Token limit reached",
		},
		{
			name:     "ERROR without message",
			agent:    &store.Agent{Slug: "bot"},
			status:   "ERROR",
			expected: "bot has reached a state of ERROR",
		},
		{
			name:     "ERROR with message",
			agent:    &store.Agent{Slug: "bot", Message: "Container OOM killed"},
			status:   "ERROR",
			expected: "bot has reached a state of ERROR: Container OOM killed",
		},
		{
			name:     "DEGENERATE_OUTPUT without message",
			agent:    &store.Agent{Slug: "bot"},
			status:   NotificationStatusDegenerateOutput,
			expected: "bot emitted degenerate repeated-token output (DEGENERATE_OUTPUT; harness alive; sending \"continue\" rarely recovers — stop or run `scion reincarnate bot`)",
		},
		{
			name:     "DEGENERATE_OUTPUT with message",
			agent:    &store.Agent{Slug: "bot", Message: "degenerate output: repeated token \"<end_of_image>\" (20x in tail)"},
			status:   NotificationStatusDegenerateOutput,
			expected: "bot emitted degenerate repeated-token output (DEGENERATE_OUTPUT; harness alive; sending \"continue\" rarely recovers — stop or run `scion reincarnate bot`): degenerate output: repeated token \"<end_of_image>\" (20x in tail)",
		},
		{
			name:     "STALLED without context",
			agent:    &store.Agent{Slug: "bot"},
			status:   "STALLED",
			expected: "bot has STALLED",
		},
		{
			name:     "STALLED with prior activity",
			agent:    &store.Agent{Slug: "bot", StalledFromActivity: "thinking"},
			status:   "STALLED",
			expected: "bot has STALLED (was thinking)",
		},
		{
			name:     "STALLED does not append the stale pre-stall message",
			agent:    &store.Agent{Slug: "bot", StalledFromActivity: "working", Message: "Ready"},
			status:   "STALLED",
			expected: "bot has STALLED (was working)",
		},
		{
			name:     "STALLED appends no-hook-since-start hint",
			agent:    &store.Agent{Slug: "bot", StalledFromActivity: "working", Message: state.StalledNoHookActivityHint},
			status:   "STALLED",
			expected: "bot has STALLED (was working): " + state.StalledNoHookActivityHint,
		},
		{
			name:     "HARNESS_ERROR without message",
			agent:    &store.Agent{Slug: "bot"},
			status:   "HARNESS_ERROR",
			expected: "bot has a HARNESS_ERROR (harness alive; a new message retries)",
		},
		{
			name:     "HARNESS_ERROR from the activity value",
			agent:    &store.Agent{Slug: "bot", Message: "model API: APIError (status 400)"},
			status:   "harness_error",
			expected: "bot has a HARNESS_ERROR (harness alive; a new message retries): model API: APIError (status 400)",
		},
		{
			name:     "QUOTA_EXHAUSTED without message",
			agent:    &store.Agent{Slug: "bot"},
			status:   "QUOTA_EXHAUSTED",
			expected: "bot hit model quota/rate limit (QUOTA_EXHAUSTED; harness alive; retry later or run `scion reincarnate bot --harness <other>`)",
		},
		{
			name:     "QUOTA_EXHAUSTED from the activity value",
			agent:    &store.Agent{Slug: "bot", Message: "model API: RESOURCE_EXHAUSTED (code 429): TPM quota exhausted (retry after 5m)"},
			status:   "quota_exhausted",
			expected: "bot hit model quota/rate limit (QUOTA_EXHAUSTED; harness alive; retry later or run `scion reincarnate bot --harness <other>`): model API: RESOURCE_EXHAUSTED (code 429): TPM quota exhausted (retry after 5m)",
		},
		{
			name:     "Unknown status",
			agent:    &store.Agent{Slug: "bot"},
			status:   "SOMETHING_ELSE",
			expected: "bot has reached status: SOMETHING_ELSE",
		},
		{
			name:     "Case insensitive input",
			agent:    &store.Agent{Slug: "bot"},
			status:   "completed",
			expected: "bot has reached a state of COMPLETED",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := formatNotificationMessage(tt.agent, tt.status)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestFormatNotificationMessage_StalledAge(t *testing.T) {
	agent := &store.Agent{
		Slug:                "bot",
		StalledFromActivity: "executing",
		Message:             "Harness started",
		LastActivityEvent:   time.Now().Add(-6*time.Minute - 10*time.Second),
	}
	assert.Equal(t, "bot has STALLED (was executing): no activity for 6m", formatNotificationMessage(agent, "STALLED"))

	noHookAgent := &store.Agent{
		Slug:                "bot",
		StalledFromActivity: "working",
		Message:             state.StalledNoHookActivityHint,
		LastActivityEvent:   time.Now().Add(-6*time.Minute - 10*time.Second),
	}
	assert.Equal(t, "bot has STALLED (was working): no activity for 6m ("+state.StalledNoHookActivityHint+")", formatNotificationMessage(noHookAgent, "STALLED"))

	// Defensive floor: if LastActivityEvent predates StartedAt (e.g. a
	// pre-suspension timestamp on a resumed agent), anchor stall age at StartedAt.
	resumedAgent := &store.Agent{
		Slug:              "bot",
		StartedAt:         time.Now().Add(-6*time.Minute - 10*time.Second),
		LastActivityEvent: time.Now().Add(-6 * time.Hour),
	}
	assert.Equal(t, "bot has STALLED: no activity for 6m", formatNotificationMessage(resumedAgent, "STALLED"))

	// Normal case: LastActivityEvent after StartedAt uses LastActivityEvent.
	normalAgent := &store.Agent{
		Slug:                "bot",
		StalledFromActivity: "executing",
		StartedAt:           time.Now().Add(-2 * time.Hour),
		LastActivityEvent:   time.Now().Add(-6*time.Minute - 10*time.Second),
	}
	assert.Equal(t, "bot has STALLED (was executing): no activity for 6m", formatNotificationMessage(normalAgent, "STALLED"))
}

func TestFormatStallAge(t *testing.T) {
	for d, want := range map[time.Duration]string{
		-time.Second:                   "0s",
		42 * time.Second:               "42s",
		5*time.Minute + 59*time.Second: "5m",
		time.Hour:                      "1h",
		time.Hour + 5*time.Minute + 30*time.Second: "1h5m",
	} {
		assert.Equal(t, want, formatStallAge(d), d.String())
	}
}

// TestNewNotifySubscription_DefaultTriggersIncludeHarnessError pins the
// triggers an agent created with notify on gets: actionable notices (including
// HARNESS_ERROR, QUOTA_EXHAUSTED, DEGENERATE_OUTPUT, HALTED, and STOPPED) stay
// enabled while routine lifecycle transitions (IDLE, SUSPENDED, RESUMED) are
// opt-in.
func TestNewNotifySubscription_DefaultTriggersIncludeHarnessError(t *testing.T) {
	sub := newNotifySubscription("p1", store.SubscriberTypeAgent, "parent", "test")
	require.NotNil(t, sub)
	assert.Equal(t, []string{"COMPLETED", "WAITING_FOR_INPUT", "LIMITS_EXCEEDED", "STALLED", "ERROR", "HARNESS_ERROR", "QUOTA_EXHAUSTED", "DEGENERATE_OUTPUT", "HALTED", "STOPPED"}, sub.TriggerActivities)
	assert.True(t, sub.MatchesActivity("harness_error"))
	assert.True(t, sub.MatchesActivity("quota_exhausted"))
	assert.True(t, sub.MatchesActivity("degenerate_output"))
	assert.True(t, sub.MatchesActivity("stopped"))
	assert.False(t, sub.MatchesActivity("idle"))
	assert.False(t, sub.MatchesActivity("suspended"))
	assert.False(t, sub.MatchesActivity("resumed"))
}

// TestNotificationDispatcher_CreatorSubscriptionReceivesSuspended verifies that
// a creator's default auto-subscription does NOT receive routine SUSPENDED
// notifications, while an explicit SUSPENDED subscription still receives them.
func TestNotificationDispatcher_CreatorSubscriptionReceivesSuspended(t *testing.T) {
	t.Run("default subscription skips SUSPENDED", func(t *testing.T) {
		env := setupNotificationTest(t)
		ctx := context.Background()

		defaultSub := newNotifySubscription(env.project.ID, store.SubscriberTypeAgent, env.subscriber.Slug, "test")
		require.NotNil(t, defaultSub)
		require.NoError(t, env.store.UpdateNotificationSubscriptionTriggers(ctx, env.sub.ID, defaultSub.TriggerActivities))

		require.NoError(t, env.store.UpdateAgentStatus(ctx, env.watched.ID, store.AgentStatusUpdate{
			Phase:    string(state.PhaseSuspended),
			Activity: string(state.ActivityIdle),
		}))

		env.nd.Start()
		defer env.nd.Stop()

		env.publishStatusWithPhase(string(state.PhaseSuspended), string(state.ActivityIdle))
		time.Sleep(150 * time.Millisecond)

		assert.Empty(t, env.dispatcher.getCalls(), "default subscription must not deliver SUSPENDED")
		notifs, err := env.store.GetNotifications(ctx, store.SubscriberTypeAgent, env.subscriber.Slug, false)
		require.NoError(t, err)
		assert.Empty(t, notifs)
	})

	t.Run("explicit SUSPENDED subscription receives SUSPENDED", func(t *testing.T) {
		env := setupNotificationTest(t)
		ctx := context.Background()

		require.NoError(t, env.store.UpdateNotificationSubscriptionTriggers(ctx, env.sub.ID, []string{"SUSPENDED"}))

		require.NoError(t, env.store.UpdateAgentStatus(ctx, env.watched.ID, store.AgentStatusUpdate{
			Phase:    string(state.PhaseSuspended),
			Activity: string(state.ActivityIdle),
		}))

		env.nd.Start()
		defer env.nd.Stop()

		env.publishStatusWithPhase(string(state.PhaseSuspended), string(state.ActivityIdle))

		require.Eventually(t, func() bool {
			return len(env.dispatcher.getCalls()) == 1
		}, 2*time.Second, 50*time.Millisecond)
		assert.Equal(t, env.subscriber.ID, env.dispatcher.getCalls()[0].Agent.ID)
		assert.Contains(t, env.dispatcher.getCalls()[0].Message, "SUSPENDED")

		notifs, err := env.store.GetNotifications(ctx, store.SubscriberTypeAgent, env.subscriber.Slug, false)
		require.NoError(t, err)
		require.Len(t, notifs, 1)
		assert.Equal(t, "SUSPENDED", notifs[0].Status)
	})
}

// TestNotificationDispatcher_CreatorSubscriptionReceivesStopped verifies that
// a creator's default auto-subscription receives a STOPPED notification when
// the watched agent enters PhaseStopped (even with a retained non-terminal
// activity, matching notificationEventStatus).
func TestNotificationDispatcher_CreatorSubscriptionReceivesStopped(t *testing.T) {
	env := setupNotificationTest(t)
	ctx := context.Background()

	defaultSub := newNotifySubscription(env.project.ID, store.SubscriberTypeAgent, env.subscriber.Slug, "test")
	require.NotNil(t, defaultSub)
	require.NoError(t, env.store.UpdateNotificationSubscriptionTriggers(ctx, env.sub.ID, defaultSub.TriggerActivities))

	require.NoError(t, env.store.UpdateAgentStatus(ctx, env.watched.ID, store.AgentStatusUpdate{
		Phase:    string(state.PhaseStopped),
		Activity: string(state.ActivityCompleted),
	}))

	env.nd.Start()
	defer env.nd.Stop()

	env.publishStatusWithPhase(string(state.PhaseStopped), string(state.ActivityCompleted))

	require.Eventually(t, func() bool {
		return len(env.dispatcher.getCalls()) == 1
	}, 2*time.Second, 50*time.Millisecond)
	assert.Equal(t, env.subscriber.ID, env.dispatcher.getCalls()[0].Agent.ID)
	assert.Contains(t, env.dispatcher.getCalls()[0].Message, "STOPPED")

	notifs, err := env.store.GetNotifications(ctx, store.SubscriberTypeAgent, env.subscriber.Slug, false)
	require.NoError(t, err)
	require.Len(t, notifs, 1)
	assert.Equal(t, "STOPPED", notifs[0].Status)
}

func TestNotificationDispatcher_MultipleSubscribers(t *testing.T) {
	env := setupNotificationTest(t)

	// Add a user subscription in addition to the existing agent subscription
	userSub := &store.NotificationSubscription{
		ID:                api.NewUUID(),
		AgentID:           env.watched.ID,
		SubscriberType:    store.SubscriberTypeUser,
		SubscriberID:      "user-456",
		ProjectID:         env.project.ID,
		TriggerActivities: []string{"COMPLETED"},
		CreatedAt:         time.Now().Add(-time.Minute),
		CreatedBy:         "test",
	}
	require.NoError(t, env.store.CreateNotificationSubscription(context.Background(), userSub))

	env.nd.Start()
	defer env.nd.Stop()

	env.publishStatus("completed")

	// Agent subscriber should get a dispatch
	require.Eventually(t, func() bool {
		return len(env.dispatcher.getCalls()) == 1
	}, 2*time.Second, 50*time.Millisecond)

	// Both notifications should be stored
	agentNotifs, err := env.store.GetNotifications(context.Background(), store.SubscriberTypeAgent, env.subscriber.Slug, false)
	require.NoError(t, err)
	assert.Len(t, agentNotifs, 1)

	// The user subscriber is handled after the agent one, so its
	// notification may be stored after the dispatch awaited above.
	var userNotifs []store.Notification
	require.Eventually(t, func() bool {
		var err error
		userNotifs, err = env.store.GetNotifications(context.Background(), store.SubscriberTypeUser, "user-456", false)
		return err == nil && len(userNotifs) == 1
	}, 2*time.Second, 50*time.Millisecond)
	assert.Len(t, userNotifs, 1)
}

func TestNotificationDispatcher_PublisherClosed(t *testing.T) {
	env := setupNotificationTest(t)
	env.nd.Start()
	defer env.nd.Stop()

	// Close the publisher — goroutine should exit cleanly
	env.pub.Close()

	// Give time for goroutine to exit
	time.Sleep(200 * time.Millisecond)

	// No panic or deadlock — test passes if we get here
}

func TestNotificationDispatcher_CompletedWithTaskSummary(t *testing.T) {
	env := setupNotificationTest(t)

	// Update the watched agent with a task summary
	env.watched.TaskSummary = "Refactored auth module"
	require.NoError(t, env.store.UpdateAgent(context.Background(), env.watched))

	env.nd.Start()
	defer env.nd.Stop()

	env.publishStatus("completed")

	require.Eventually(t, func() bool {
		return len(env.dispatcher.getCalls()) == 1
	}, 2*time.Second, 50*time.Millisecond)

	calls := env.dispatcher.getCalls()
	assert.Equal(t, "watched-agent has reached a state of COMPLETED: Refactored auth module", calls[0].Message)

	sm := calls[0].StructuredMessage
	require.NotNil(t, sm)
	assert.Equal(t, "agent:watched-agent", sm.Sender)
	assert.Equal(t, messages.TypeStateChange, sm.Type)
}

func TestNotificationDispatcher_AgentDispatchUsesStructuredMessage(t *testing.T) {
	env := setupNotificationTest(t)
	env.nd.Start()
	defer env.nd.Stop()

	env.publishStatus("completed")

	require.Eventually(t, func() bool {
		return len(env.dispatcher.getCalls()) == 1
	}, 2*time.Second, 50*time.Millisecond)

	calls := env.dispatcher.getCalls()

	// Dispatched message should have a structured message with proper sender/type
	sm := calls[0].StructuredMessage
	require.NotNil(t, sm)
	assert.Equal(t, "agent:watched-agent", sm.Sender)
	assert.Equal(t, "agent:subscriber-agent", sm.Recipient)
	assert.Equal(t, messages.TypeStateChange, sm.Type)
	assert.Equal(t, messages.Version, sm.Version)
	assert.NotEmpty(t, sm.Timestamp)

	// Plain message field should match the notification message (no prefix)
	assert.Equal(t, calls[0].Message, sm.Msg)

	// Stored notification message matches
	notifs, err := env.store.GetNotifications(context.Background(), store.SubscriberTypeAgent, env.subscriber.Slug, false)
	require.NoError(t, err)
	require.Len(t, notifs, 1)
	assert.Equal(t, calls[0].Message, notifs[0].Message)
}

func TestNotificationDispatcher_WaitingForInputWithMessage(t *testing.T) {
	env := setupNotificationTest(t)

	// Update the watched agent with a message
	env.watched.Message = "Please approve the PR"
	require.NoError(t, env.store.UpdateAgent(context.Background(), env.watched))
	require.NoError(t, env.store.UpdateAgentStatus(context.Background(), env.watched.ID, store.AgentStatusUpdate{Message: "Please approve the PR"}))

	env.nd.Start()
	defer env.nd.Stop()

	env.publishStatus("waiting_for_input")

	require.Eventually(t, func() bool {
		return len(env.dispatcher.getCalls()) == 1
	}, 2*time.Second, 50*time.Millisecond)

	calls := env.dispatcher.getCalls()
	assert.Equal(t, "watched-agent is WAITING_FOR_INPUT: Please approve the PR", calls[0].Message)

	// Verify input-needed type is used for waiting_for_input status
	sm := calls[0].StructuredMessage
	require.NotNil(t, sm)
	assert.Equal(t, messages.TypeInputNeeded, sm.Type)
	assert.Equal(t, "agent:watched-agent", sm.Sender)
}

func TestNotificationMessageType(t *testing.T) {
	assert.Equal(t, messages.TypeInputNeeded, notificationMessageType("WAITING_FOR_INPUT"))
	assert.Equal(t, messages.TypeInputNeeded, notificationMessageType("waiting_for_input"))
	assert.Equal(t, messages.TypeStateChange, notificationMessageType("COMPLETED"))
	assert.Equal(t, messages.TypeStateChange, notificationMessageType("ERROR"))
	assert.Equal(t, messages.TypeStateChange, notificationMessageType("STALLED"))
	assert.Equal(t, messages.TypeStateChange, notificationMessageType("LIMITS_EXCEEDED"))
}

func TestNotificationDispatcher_StalledActivity(t *testing.T) {
	env := setupNotificationTest(t)

	// Replace subscription to include STALLED
	ctx := context.Background()
	require.NoError(t, env.store.DeleteNotificationSubscription(ctx, env.sub.ID))
	stalledSub := &store.NotificationSubscription{
		ID:                api.NewUUID(),
		AgentID:           env.watched.ID,
		SubscriberType:    store.SubscriberTypeAgent,
		SubscriberID:      env.subscriber.Slug,
		ProjectID:         env.project.ID,
		TriggerActivities: []string{"COMPLETED", "WAITING_FOR_INPUT", "STALLED"},
		CreatedAt:         time.Now().Add(-time.Minute),
		CreatedBy:         "test",
	}
	require.NoError(t, env.store.CreateNotificationSubscription(ctx, stalledSub))

	// Set stalled context on the watched agent
	setRawAgentColumn(t, env.store, env.watched.ID, "stalled_from_activity", "thinking")

	env.nd.Start()
	defer env.nd.Stop()

	env.publishStatus("stalled")

	require.Eventually(t, func() bool {
		return len(env.dispatcher.getCalls()) == 1
	}, 2*time.Second, 50*time.Millisecond)

	calls := env.dispatcher.getCalls()
	assert.Contains(t, calls[0].Message, "watched-agent has STALLED (was thinking)")

	notifs, err := env.store.GetNotifications(ctx, store.SubscriberTypeAgent, env.subscriber.Slug, false)
	require.NoError(t, err)
	assert.Len(t, notifs, 1)
	assert.Equal(t, "STALLED", notifs[0].Status)
}

func TestNotificationDispatcher_ErrorPhase(t *testing.T) {
	env := setupNotificationTest(t)

	// Replace subscription to include ERROR
	ctx := context.Background()
	require.NoError(t, env.store.DeleteNotificationSubscription(ctx, env.sub.ID))
	errorSub := &store.NotificationSubscription{
		ID:                api.NewUUID(),
		AgentID:           env.watched.ID,
		SubscriberType:    store.SubscriberTypeAgent,
		SubscriberID:      env.subscriber.Slug,
		ProjectID:         env.project.ID,
		TriggerActivities: []string{"COMPLETED", "ERROR"},
		CreatedAt:         time.Now().Add(-time.Minute),
		CreatedBy:         "test",
	}
	require.NoError(t, env.store.CreateNotificationSubscription(ctx, errorSub))

	env.nd.Start()
	defer env.nd.Stop()

	// Publish with phase=error and no activity (typical for infrastructure errors)
	env.publishStatusWithPhase(string(state.PhaseError), "")

	require.Eventually(t, func() bool {
		return len(env.dispatcher.getCalls()) == 1
	}, 2*time.Second, 50*time.Millisecond)

	calls := env.dispatcher.getCalls()
	assert.Contains(t, calls[0].Message, "watched-agent has reached a state of ERROR")

	notifs, err := env.store.GetNotifications(ctx, store.SubscriberTypeAgent, env.subscriber.Slug, false)
	require.NoError(t, err)
	assert.Len(t, notifs, 1)
	assert.Equal(t, "ERROR", notifs[0].Status)
}

// TestNotificationDispatcher_HarnessError checks that a harness_error
// activity notifies HARNESS_ERROR subscribers with the reason, and that an
// ERROR-only subscription (phase error) does not fire for it.
func TestNotificationDispatcher_HarnessError(t *testing.T) {
	for _, tt := range []struct {
		name     string
		triggers []string
		want     int
	}{
		{"default triggers fire", newNotifySubscription("", "", "x", "").TriggerActivities, 1},
		{"ERROR subscriptions stay phase-only", []string{"COMPLETED", "ERROR"}, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			env := setupNotificationTest(t)
			ctx := context.Background()
			require.NoError(t, env.store.DeleteNotificationSubscription(ctx, env.sub.ID))
			require.NoError(t, env.store.CreateNotificationSubscription(ctx, &store.NotificationSubscription{
				ID:                api.NewUUID(),
				AgentID:           env.watched.ID,
				SubscriberType:    store.SubscriberTypeAgent,
				SubscriberID:      env.subscriber.Slug,
				ProjectID:         env.project.ID,
				TriggerActivities: tt.triggers,
				CreatedAt:         time.Now().Add(-time.Minute),
				CreatedBy:         "test",
			}))
			env.watched.Message = "model API: APIError (status 400)"
			require.NoError(t, env.store.UpdateAgent(ctx, env.watched))
			require.NoError(t, env.store.UpdateAgentStatus(ctx, env.watched.ID, store.AgentStatusUpdate{Message: "model API: APIError (status 400)"}))

			env.nd.Start()
			defer env.nd.Stop()
			env.publishStatus(string(state.ActivityHarnessError))

			if tt.want == 0 {
				// Publish a matching event after it, so the dispatcher has
				// demonstrably processed the harness_error event first.
				env.publishStatus("completed")
				require.Eventually(t, func() bool {
					return len(env.dispatcher.getCalls()) == 1
				}, 2*time.Second, 50*time.Millisecond)
				assert.Contains(t, env.dispatcher.getCalls()[0].Message, "COMPLETED")
				return
			}
			require.Eventually(t, func() bool {
				return len(env.dispatcher.getCalls()) == 1
			}, 2*time.Second, 50*time.Millisecond)
			assert.Equal(t,
				"watched-agent has a HARNESS_ERROR (harness alive; a new message retries): model API: APIError (status 400)",
				env.dispatcher.getCalls()[0].Message)
			notifs, err := env.store.GetNotifications(ctx, store.SubscriberTypeAgent, env.subscriber.Slug, false)
			require.NoError(t, err)
			require.Len(t, notifs, 1)
			assert.Equal(t, "HARNESS_ERROR", notifs[0].Status)
		})
	}
}

func TestNotificationDispatcher_BrokerUsedForUserNotification(t *testing.T) {
	env := setupNotificationTest(t)

	// Replace the agent subscription with a user subscription
	require.NoError(t, env.store.DeleteNotificationSubscription(context.Background(), env.sub.ID))
	userSub := &store.NotificationSubscription{
		ID:                api.NewUUID(),
		AgentID:           env.watched.ID,
		SubscriberType:    store.SubscriberTypeUser,
		SubscriberID:      "user-broker",
		ProjectID:         env.project.ID,
		TriggerActivities: []string{"COMPLETED"},
		CreatedAt:         time.Now().Add(-time.Minute),
		CreatedBy:         "test",
	}
	require.NoError(t, env.store.CreateNotificationSubscription(context.Background(), userSub))

	// A real, started broker proxy (see UserSubscriberInboxWithBroker).
	bus := env.startRealBrokerProxy(t)

	// Also set up a recording channel. The registry is only a fallback for
	// deployments without a broker, so it must not receive a second copy
	// (ptone/scion#2752).
	ch := &recordingChannel{name: "test-channel"}
	env.nd.channelRegistryFn = staticChannelRegistry(&ChannelRegistry{
		entries: []channelEntry{{channel: ch, config: ChannelConfig{Type: "test-channel"}}},
		log:     slog.Default(),
	})

	env.nd.Start()
	defer env.nd.Stop()

	env.publishStatus("completed")

	// Inbox message persisted exactly once, by the broker path.
	msgs := env.settledUserRows(t, "user-broker")
	assert.Len(t, msgs, 1, "the notification must be persisted exactly once")

	// Broker should receive the notification for external integrations.
	publishes := bus.published()
	require.Len(t, publishes, 1, "broker should receive notification publish")
	assert.Equal(t, messages.TypeStateChange, publishes[0].Type)
	assert.Equal(t, "COMPLETED", publishes[0].Status)

	// settledUserRows stopped the dispatcher, so dispatch has finished: the
	// broker delivered once and the channel registry was skipped.
	assert.Empty(t, ch.getDeliveries(), "channel registry must not be called when a broker is set")
}

func TestNotificationDispatcher_FallbackToChannelWhenNoBroker(t *testing.T) {
	env := setupNotificationTest(t)

	// Replace the agent subscription with a user subscription
	require.NoError(t, env.store.DeleteNotificationSubscription(context.Background(), env.sub.ID))
	userSub := &store.NotificationSubscription{
		ID:                api.NewUUID(),
		AgentID:           env.watched.ID,
		SubscriberType:    store.SubscriberTypeUser,
		SubscriberID:      "user-fallback",
		ProjectID:         env.project.ID,
		TriggerActivities: []string{"COMPLETED"},
		CreatedAt:         time.Now().Add(-time.Minute),
		CreatedBy:         "test",
	}
	require.NoError(t, env.store.CreateNotificationSubscription(context.Background(), userSub))

	// No broker proxy set — should fall back to channel registry
	ch := &recordingChannel{name: "test-channel"}
	env.nd.channelRegistryFn = staticChannelRegistry(&ChannelRegistry{
		entries: []channelEntry{{channel: ch, config: ChannelConfig{Type: "test-channel"}}},
		log:     slog.Default(),
	})

	env.nd.Start()
	defer env.nd.Stop()

	env.publishStatus("completed")

	// Wait for channel to receive the notification
	require.Eventually(t, func() bool {
		return len(ch.getDeliveries()) == 1
	}, 2*time.Second, 50*time.Millisecond)

	deliveries := ch.getDeliveries()
	assert.Equal(t, "agent:watched-agent", deliveries[0].Sender)
	assert.Equal(t, "user:user-fallback", deliveries[0].Recipient)
}

func TestNotificationDispatcher_ChannelDispatchOnUserNotification(t *testing.T) {
	env := setupNotificationTest(t)

	// Replace the agent subscription with a user subscription
	require.NoError(t, env.store.DeleteNotificationSubscription(context.Background(), env.sub.ID))
	userSub := &store.NotificationSubscription{
		ID:                api.NewUUID(),
		AgentID:           env.watched.ID,
		SubscriberType:    store.SubscriberTypeUser,
		SubscriberID:      "user-123",
		ProjectID:         env.project.ID,
		TriggerActivities: []string{"COMPLETED"},
		CreatedAt:         time.Now().Add(-time.Minute),
		CreatedBy:         "test",
	}
	require.NoError(t, env.store.CreateNotificationSubscription(context.Background(), userSub))

	// Set up a recording channel via the registry
	ch := &recordingChannel{name: "test-channel"}
	env.nd.channelRegistryFn = staticChannelRegistry(&ChannelRegistry{
		entries: []channelEntry{{channel: ch, config: ChannelConfig{Type: "test-channel"}}},
		log:     slog.Default(),
	})

	env.nd.Start()
	defer env.nd.Stop()

	env.publishStatus("completed")

	// Wait for processing
	require.Eventually(t, func() bool {
		return len(ch.getDeliveries()) == 1
	}, 2*time.Second, 50*time.Millisecond)

	deliveries := ch.getDeliveries()
	assert.Equal(t, "agent:watched-agent", deliveries[0].Sender)
	assert.Equal(t, "user:user-123", deliveries[0].Recipient)
	assert.Equal(t, messages.TypeStateChange, deliveries[0].Type)
	assert.Contains(t, deliveries[0].Msg, "watched-agent has reached a state of COMPLETED")
}

func TestNotificationDispatcher_NoChannelDispatchForAgentSubscriber(t *testing.T) {
	env := setupNotificationTest(t)

	// Set up a recording channel — should NOT receive anything for agent subscribers
	ch := &recordingChannel{name: "test-channel"}
	env.nd.channelRegistryFn = staticChannelRegistry(&ChannelRegistry{
		entries: []channelEntry{{channel: ch, config: ChannelConfig{Type: "test-channel"}}},
		log:     slog.Default(),
	})

	env.nd.Start()
	defer env.nd.Stop()

	env.publishStatus("completed")

	// Wait for agent dispatch
	require.Eventually(t, func() bool {
		return len(env.dispatcher.getCalls()) == 1
	}, 2*time.Second, 50*time.Millisecond)

	// Channel should not have been called for agent subscriber
	assert.Empty(t, ch.getDeliveries())
}

func TestNotificationDispatcher_ErrorPhaseNotMatchedWithoutSubscription(t *testing.T) {
	env := setupNotificationTest(t)

	// Default subscription does not include ERROR
	env.nd.Start()
	defer env.nd.Stop()

	env.publishStatusWithPhase(string(state.PhaseError), "")

	// Give time for event to be processed
	time.Sleep(200 * time.Millisecond)

	// Should not trigger since default sub only has COMPLETED and WAITING_FOR_INPUT
	assert.Empty(t, env.dispatcher.getCalls())
}

func TestNotificationDispatcher_ProjectScopedSubscription(t *testing.T) {
	env := setupNotificationTest(t)

	// Delete the agent-scoped subscription
	ctx := context.Background()
	require.NoError(t, env.store.DeleteNotificationSubscription(ctx, env.sub.ID))

	// Create a project-scoped user subscription
	projectSub := &store.NotificationSubscription{
		ID:                api.NewUUID(),
		Scope:             store.SubscriptionScopeProject,
		SubscriberType:    store.SubscriberTypeUser,
		SubscriberID:      "project-watcher",
		ProjectID:         env.project.ID,
		TriggerActivities: []string{"COMPLETED"},
		CreatedAt:         time.Now().Add(-time.Minute),
		CreatedBy:         "test",
	}
	require.NoError(t, env.store.CreateNotificationSubscription(ctx, projectSub))

	env.nd.Start()
	defer env.nd.Stop()

	env.publishStatus("completed")

	// Wait for notification to be stored
	require.Eventually(t, func() bool {
		notifs, _ := env.store.GetNotifications(ctx, store.SubscriberTypeUser, "project-watcher", false)
		return len(notifs) == 1
	}, 2*time.Second, 50*time.Millisecond)

	notifs, err := env.store.GetNotifications(ctx, store.SubscriberTypeUser, "project-watcher", false)
	require.NoError(t, err)
	assert.Len(t, notifs, 1)
	assert.Equal(t, "COMPLETED", notifs[0].Status)
}

func TestNotificationDispatcher_DeletedTrigger(t *testing.T) {
	env := setupNotificationTest(t)

	// Replace subscription to include DELETED
	ctx := context.Background()
	require.NoError(t, env.store.DeleteNotificationSubscription(ctx, env.sub.ID))
	deletedSub := &store.NotificationSubscription{
		ID:                api.NewUUID(),
		Scope:             store.SubscriptionScopeAgent,
		AgentID:           env.watched.ID,
		SubscriberType:    store.SubscriberTypeAgent,
		SubscriberID:      env.subscriber.Slug,
		ProjectID:         env.project.ID,
		TriggerActivities: []string{"COMPLETED", "DELETED"},
		CreatedAt:         time.Now().Add(-time.Minute),
		CreatedBy:         "test",
	}
	require.NoError(t, env.store.CreateNotificationSubscription(ctx, deletedSub))

	// The delete engine resolves DELETED subscribers from its snapshot
	// before the row is removed, then persists and delivers them
	// asynchronously after the delete committed (design ptone/scion#2483
	// §2.3). There is no deleted-event subscriber any more.
	pending := env.nd.ResolveDeletedNotifications(ctx, env.watched)
	require.Len(t, pending, 1)

	// Resolution is a read only: nothing is stored or sent yet, and the
	// delivery works after the watched row is gone (hard delete).
	assert.Empty(t, env.dispatcher.getCalls())
	require.NoError(t, env.store.DeleteAgent(ctx, env.watched.ID))

	select {
	case <-env.nd.DeliverDeletedNotifications(ctx, pending):
	case <-time.After(2 * time.Second):
		t.Fatal("delivery did not finish")
	}
	require.Len(t, env.dispatcher.getCalls(), 1)

	calls := env.dispatcher.getCalls()
	assert.Contains(t, calls[0].Message, "watched-agent has been DELETED")

	notifs, err := env.store.GetNotifications(ctx, store.SubscriberTypeAgent, env.subscriber.Slug, false)
	require.NoError(t, err)
	assert.Len(t, notifs, 1)
	assert.Equal(t, "DELETED", notifs[0].Status)
}

func TestNotificationDispatcher_DeletedNotMatchedWithoutSubscription(t *testing.T) {
	env := setupNotificationTest(t)

	// Default subscription does not include DELETED: nothing resolves.
	ctx := context.Background()
	pending := env.nd.ResolveDeletedNotifications(ctx, env.watched)
	assert.Empty(t, pending)
	<-env.nd.DeliverDeletedNotifications(ctx, pending)
	assert.Empty(t, env.dispatcher.getCalls())

	// A deleted event on the bus no longer triggers anything either: the
	// dispatcher does not subscribe to it.
	env.nd.Start()
	defer env.nd.Stop()
	env.pub.PublishAgentDeleted(ctx, env.watched.ID, env.project.ID)
	assert.Never(t, func() bool { return len(env.dispatcher.getCalls()) > 0 },
		200*time.Millisecond, 10*time.Millisecond, "no dispatch for a bus deleted event")
}

func TestFormatNotificationMessage_Deleted(t *testing.T) {
	agent := &store.Agent{Slug: "worker"}
	result := formatNotificationMessage(agent, "DELETED")
	assert.Equal(t, "worker has been DELETED", result)
}

func TestUpdateNotificationSubscriptionTriggers(t *testing.T) {
	env := setupNotificationTest(t)
	ctx := context.Background()

	// Update triggers
	err := env.store.UpdateNotificationSubscriptionTriggers(ctx, env.sub.ID, []string{"COMPLETED", "DELETED"})
	require.NoError(t, err)

	// Verify update
	sub, err := env.store.GetNotificationSubscription(ctx, env.sub.ID)
	require.NoError(t, err)
	assert.Equal(t, []string{"COMPLETED", "DELETED"}, sub.TriggerActivities)
}

func TestUpdateNotificationSubscriptionTriggers_NotFound(t *testing.T) {
	env := setupNotificationTest(t)
	ctx := context.Background()

	err := env.store.UpdateNotificationSubscriptionTriggers(ctx, tid("nonexistent-id"), []string{"COMPLETED"})
	assert.ErrorIs(t, err, store.ErrNotFound)
}

func TestUpdateNotificationSubscriptionTriggers_InvalidInput(t *testing.T) {
	env := setupNotificationTest(t)
	ctx := context.Background()

	err := env.store.UpdateNotificationSubscriptionTriggers(ctx, env.sub.ID, nil)
	assert.ErrorIs(t, err, store.ErrInvalidInput)

	err = env.store.UpdateNotificationSubscriptionTriggers(ctx, "", []string{"COMPLETED"})
	assert.ErrorIs(t, err, store.ErrInvalidInput)
}

func TestSubscriptionTemplates_CRUD(t *testing.T) {
	env := setupNotificationTest(t)
	ctx := context.Background()

	// Create
	tmpl := &store.SubscriptionTemplate{
		ID:                api.NewUUID(),
		Name:              "Critical Only",
		Scope:             store.SubscriptionScopeProject,
		TriggerActivities: []string{"ERROR", "LIMITS_EXCEEDED"},
		ProjectID:         env.project.ID,
		CreatedBy:         "test-user",
	}
	require.NoError(t, env.store.CreateSubscriptionTemplate(ctx, tmpl))

	// Get
	got, err := env.store.GetSubscriptionTemplate(ctx, tmpl.ID)
	require.NoError(t, err)
	assert.Equal(t, "Critical Only", got.Name)
	assert.Equal(t, []string{"ERROR", "LIMITS_EXCEEDED"}, got.TriggerActivities)

	// List with project filter
	templates, err := env.store.ListSubscriptionTemplates(ctx, env.project.ID)
	require.NoError(t, err)
	assert.Len(t, templates, 1)
	assert.Equal(t, "Critical Only", templates[0].Name)

	// List without project filter (only global templates)
	globalTemplates, err := env.store.ListSubscriptionTemplates(ctx, "")
	require.NoError(t, err)
	assert.Empty(t, globalTemplates)

	// Delete
	require.NoError(t, env.store.DeleteSubscriptionTemplate(ctx, tmpl.ID))
	_, err = env.store.GetSubscriptionTemplate(ctx, tmpl.ID)
	assert.ErrorIs(t, err, store.ErrNotFound)
}

func TestSubscriptionTemplates_DuplicateName(t *testing.T) {
	env := setupNotificationTest(t)
	ctx := context.Background()

	tmpl := &store.SubscriptionTemplate{
		ID:                api.NewUUID(),
		Name:              "My Template",
		Scope:             store.SubscriptionScopeProject,
		TriggerActivities: []string{"COMPLETED"},
		ProjectID:         env.project.ID,
		CreatedBy:         "test-user",
	}
	require.NoError(t, env.store.CreateSubscriptionTemplate(ctx, tmpl))

	// Same name in same project should fail
	tmpl2 := &store.SubscriptionTemplate{
		ID:                api.NewUUID(),
		Name:              "My Template",
		Scope:             store.SubscriptionScopeProject,
		TriggerActivities: []string{"ERROR"},
		ProjectID:         env.project.ID,
		CreatedBy:         "test-user",
	}
	err := env.store.CreateSubscriptionTemplate(ctx, tmpl2)
	assert.ErrorIs(t, err, store.ErrAlreadyExists)
}

func TestNotificationDispatcher_DeduplicateAcrossScopes(t *testing.T) {
	env := setupNotificationTest(t)

	// Keep the existing agent-scoped subscription (subscriber-agent watches watched-agent).
	// Add a project-scoped subscription for the SAME subscriber.
	ctx := context.Background()
	projectSub := &store.NotificationSubscription{
		ID:                api.NewUUID(),
		Scope:             store.SubscriptionScopeProject,
		SubscriberType:    store.SubscriberTypeAgent,
		SubscriberID:      env.subscriber.Slug,
		ProjectID:         env.project.ID,
		TriggerActivities: []string{"COMPLETED", "WAITING_FOR_INPUT"},
		CreatedAt:         time.Now().Add(-time.Minute),
		CreatedBy:         "test",
	}
	require.NoError(t, env.store.CreateNotificationSubscription(ctx, projectSub))

	env.nd.Start()
	defer env.nd.Stop()

	env.publishStatus("completed")

	require.Eventually(t, func() bool {
		return len(env.dispatcher.getCalls()) == 1
	}, 2*time.Second, 50*time.Millisecond)

	// Wait a bit to ensure no second dispatch
	time.Sleep(200 * time.Millisecond)

	// Should receive exactly 1 dispatch (deduplicated), not 2
	assert.Len(t, env.dispatcher.getCalls(), 1)

	// Only 1 notification stored (from the agent-scoped subscription, which was checked first)
	notifs, err := env.store.GetNotifications(ctx, store.SubscriberTypeAgent, env.subscriber.Slug, false)
	require.NoError(t, err)
	assert.Len(t, notifs, 1)
}

// TestNotificationDispatcher_DropsDeleteClaimCompletedStatus reproduces the
// coordinator workflow where an agent completes and is deleted: claiming the
// delete sets Phase=stopping + DeletionState=deleting while retaining
// Activity=completed and publishes that snapshot on agent.status. The
// dispatcher must drop that non-DELETED notice instead of sending a post-delete
// COMPLETED notice (ptone/scion#11505).
func TestNotificationDispatcher_DropsDeleteClaimCompletedStatus(t *testing.T) {
	env := setupNotificationTest(t)
	ctx := context.Background()

	require.NoError(t, env.store.UpdateAgentStatus(ctx, env.watched.ID, store.AgentStatusUpdate{
		Phase:    string(state.PhaseRunning),
		Activity: string(state.ActivityCompleted),
	}))

	// Simulate claimAgentDeletion: transition to deleting + stopping while
	// retaining Activity=completed, then publish the post-claim snapshot.
	deleting := store.DeletionStateDeleting
	stopping := string(state.PhaseStopping)
	lease := time.Now().Add(time.Minute)
	n, err := env.store.UpdateAgentDeletion(ctx, env.watched.ID,
		store.DeletionPredicate{States: []string{store.DeletionStateNone}, DeletedAtNull: true},
		store.DeletionFields{State: &deleting, Phase: &stopping, LeaseAt: &lease, BumpClaim: true})
	require.NoError(t, err)
	require.Equal(t, 1, n)

	snapshot, err := env.store.GetAgent(ctx, env.watched.ID)
	require.NoError(t, err)
	require.Equal(t, string(state.PhaseStopping), snapshot.Phase)
	require.Equal(t, string(state.ActivityCompleted), snapshot.Activity)

	env.nd.Start()
	defer env.nd.Stop()

	env.pub.PublishAgentStatus(ctx, snapshot)

	assert.Never(t, func() bool { return len(env.dispatcher.getCalls()) > 0 },
		200*time.Millisecond, 10*time.Millisecond,
		"delete-claim status publish must not dispatch COMPLETED")

	notifs, err := env.store.GetNotifications(ctx, store.SubscriberTypeAgent, env.subscriber.Slug, false)
	require.NoError(t, err)
	assert.Empty(t, notifs)
}

// TestNotificationDispatcher_DropsDelayedCompletedAfterDelete reproduces a
// delayed or racing COMPLETED status event whose watched agent is deleted or
// being deleted before the dispatcher handles it (soft-deleted, deleting with
// live lease, finalizing, capture-held, or hard-deleted), while confirming that
// a failed delete or expired deleting lease still delivers (ptone/scion#11505).
func TestNotificationDispatcher_DropsDelayedCompletedAfterDelete(t *testing.T) {
	type tc struct {
		name        string
		setup       func(t *testing.T, env *notificationTestEnv)
		wantDeliver bool
	}

	cases := []tc{
		{
			name: "soft_deleted",
			setup: func(t *testing.T, env *notificationTestEnv) {
				now := time.Now()
				n, err := env.store.FinalizeAgentDeletion(context.Background(), env.watched.ID,
					store.DeletionPredicate{}, store.DeletionFinalizeSoft,
					store.DeletionFields{DeletedAt: &now}, nil)
				require.NoError(t, err)
				require.Equal(t, 1, n)
			},
			wantDeliver: false,
		},
		{
			name: "deleting_live_lease",
			setup: func(t *testing.T, env *notificationTestEnv) {
				deleting := store.DeletionStateDeleting
				lease := time.Now().Add(time.Minute)
				n, err := env.store.UpdateAgentDeletion(context.Background(), env.watched.ID,
					store.DeletionPredicate{States: []string{store.DeletionStateNone}, DeletedAtNull: true},
					store.DeletionFields{State: &deleting, LeaseAt: &lease, BumpClaim: true})
				require.NoError(t, err)
				require.Equal(t, 1, n)
			},
			wantDeliver: false,
		},
		{
			name: "finalizing",
			setup: func(t *testing.T, env *notificationTestEnv) {
				finalizing := store.DeletionStateFinalizing
				lease := time.Now().Add(-time.Minute) // finalizing holds the row even if lease expired
				n, err := env.store.UpdateAgentDeletion(context.Background(), env.watched.ID,
					store.DeletionPredicate{States: []string{store.DeletionStateNone}, DeletedAtNull: true},
					store.DeletionFields{State: &finalizing, LeaseAt: &lease, BumpClaim: true})
				require.NoError(t, err)
				require.Equal(t, 1, n)
			},
			wantDeliver: false,
		},
		{
			name: "capture_held",
			setup: func(t *testing.T, env *notificationTestEnv) {
				held := store.DeletionStateHeld
				n, err := env.store.UpdateAgentDeletion(context.Background(), env.watched.ID,
					store.DeletionPredicate{States: []string{store.DeletionStateNone}, DeletedAtNull: true},
					store.DeletionFields{State: &held, BumpClaim: true})
				require.NoError(t, err)
				require.Equal(t, 1, n)
			},
			wantDeliver: false,
		},
		{
			name: "hard_deleted",
			setup: func(t *testing.T, env *notificationTestEnv) {
				require.NoError(t, env.store.DeleteAgent(context.Background(), env.watched.ID))
			},
			wantDeliver: false,
		},
		{
			name: "failed_delete_still_delivers",
			setup: func(t *testing.T, env *notificationTestEnv) {
				failed := store.DeletionStateFailed
				n, err := env.store.UpdateAgentDeletion(context.Background(), env.watched.ID,
					store.DeletionPredicate{States: []string{store.DeletionStateNone}, DeletedAtNull: true},
					store.DeletionFields{State: &failed, BumpClaim: true})
				require.NoError(t, err)
				require.Equal(t, 1, n)
			},
			wantDeliver: true,
		},
		{
			name: "expired_deleting_lease_still_delivers",
			setup: func(t *testing.T, env *notificationTestEnv) {
				deleting := store.DeletionStateDeleting
				expired := time.Now().Add(-time.Minute)
				n, err := env.store.UpdateAgentDeletion(context.Background(), env.watched.ID,
					store.DeletionPredicate{States: []string{store.DeletionStateNone}, DeletedAtNull: true},
					store.DeletionFields{State: &deleting, LeaseAt: &expired, BumpClaim: true})
				require.NoError(t, err)
				require.Equal(t, 1, n)
			},
			wantDeliver: true,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			env := setupNotificationTest(t)
			ctx := context.Background()

			// Add a project-scoped subscription too so hard-delete (which
			// cascades agent-scoped subscriptions) still enters storeAndDispatch.
			projectSub := &store.NotificationSubscription{
				ID:                api.NewUUID(),
				Scope:             store.SubscriptionScopeProject,
				SubscriberType:    store.SubscriberTypeAgent,
				SubscriberID:      env.subscriber.Slug,
				ProjectID:         env.project.ID,
				TriggerActivities: []string{"COMPLETED"},
				CreatedAt:         time.Now().Add(-time.Minute),
				CreatedBy:         "test",
			}
			require.NoError(t, env.store.CreateNotificationSubscription(ctx, projectSub))

			c.setup(t, env)

			env.nd.Start()
			defer env.nd.Stop()

			// Publish a pre-delete COMPLETED status event (as if queued before
			// the delete happened).
			env.publishStatus("completed")

			if c.wantDeliver {
				require.Eventually(t, func() bool {
					return len(env.dispatcher.getCalls()) == 1
				}, 2*time.Second, 20*time.Millisecond)
			} else {
				assert.Never(t, func() bool { return len(env.dispatcher.getCalls()) > 0 },
					200*time.Millisecond, 10*time.Millisecond,
					"must not dispatch COMPLETED for deleted/deleting agent")
				notifs, err := env.store.GetNotifications(ctx, store.SubscriberTypeAgent, env.subscriber.Slug, false)
				require.NoError(t, err)
				assert.Empty(t, notifs)
			}
		})
	}
}

// TestNotificationDispatcher_DispatchToAgentDropsWhenWatchedDeleted verifies
// that even if a non-DELETED notification row was persisted just before the
// watched agent was deleted or claimed for deletion, dispatchToAgent drops it
// with watched_agent_gone (without waking a suspended subscriber or calling the
// broker), while DELETED notifications still deliver (ptone/scion#11505).
func TestNotificationDispatcher_DispatchToAgentDropsWhenWatchedDeleted(t *testing.T) {
	t.Run("drops_completed_and_does_not_wake_suspended_subscriber", func(t *testing.T) {
		env := setupNotificationTest(t)
		ctx := context.Background()

		// Suspend subscriber to verify autoWakeFn is not invoked for a dropped notice.
		require.NoError(t, env.store.UpdateAgentStatus(ctx, env.subscriber.ID, store.AgentStatusUpdate{
			Phase: string(state.PhaseSuspended),
		}))
		wakeOffered := false
		env.nd.autoWakeFn = func(*store.Agent) bool {
			wakeOffered = true
			return true
		}

		notif := &store.Notification{
			ID:             api.NewUUID(),
			SubscriptionID: env.sub.ID,
			AgentID:        env.watched.ID,
			ProjectID:      env.project.ID,
			SubscriberType: store.SubscriberTypeAgent,
			SubscriberID:   env.subscriber.Slug,
			Status:         "COMPLETED",
			Message:        "watched-agent has reached a state of COMPLETED",
			CreatedAt:      time.Now(),
		}
		require.NoError(t, env.store.CreateNotification(ctx, notif))

		// Soft-delete the watched agent after the notification was stored.
		now := time.Now()
		n, err := env.store.FinalizeAgentDeletion(ctx, env.watched.ID,
			store.DeletionPredicate{}, store.DeletionFinalizeSoft,
			store.DeletionFields{DeletedAt: &now}, nil)
		require.NoError(t, err)
		require.Equal(t, 1, n)

		env.nd.dispatchToAgent(ctx, env.sub, notif, env.watched.ID, env.watched.Slug)

		assert.Empty(t, env.dispatcher.getCalls())
		assert.False(t, wakeOffered, "must not wake suspended subscriber for deleted watched agent")

		notifs, err := env.store.GetNotifications(ctx, store.SubscriberTypeAgent, env.subscriber.Slug, false)
		require.NoError(t, err)
		require.Len(t, notifs, 1)
		assert.True(t, notifs[0].Dispatched)
		assert.Equal(t, store.NotificationOutcomeFailed, notifs[0].DispatchOutcome)
		assert.Equal(t, store.NotificationReasonWatchedAgentGone, notifs[0].DispatchReason)
	})

	t.Run("deleted_notice_still_delivers_after_soft_delete", func(t *testing.T) {
		env := setupNotificationTest(t)
		ctx := context.Background()

		notif := &store.Notification{
			ID:             api.NewUUID(),
			SubscriptionID: env.sub.ID,
			AgentID:        env.watched.ID,
			ProjectID:      env.project.ID,
			SubscriberType: store.SubscriberTypeAgent,
			SubscriberID:   env.subscriber.Slug,
			Status:         "DELETED",
			Message:        "watched-agent has been DELETED",
			CreatedAt:      time.Now(),
		}
		require.NoError(t, env.store.CreateNotification(ctx, notif))

		now := time.Now()
		n, err := env.store.FinalizeAgentDeletion(ctx, env.watched.ID,
			store.DeletionPredicate{}, store.DeletionFinalizeSoft,
			store.DeletionFields{DeletedAt: &now}, nil)
		require.NoError(t, err)
		require.Equal(t, 1, n)

		env.nd.dispatchToAgent(ctx, env.sub, notif, env.watched.ID, env.watched.Slug)

		require.Len(t, env.dispatcher.getCalls(), 1)
		assert.Contains(t, env.dispatcher.getCalls()[0].Message, "DELETED")
	})
}

// staticChannelRegistry returns a channelRegistryFn that always returns r.
func staticChannelRegistry(r *ChannelRegistry) func() *ChannelRegistry {
	return func() *ChannelRegistry { return r }
}
