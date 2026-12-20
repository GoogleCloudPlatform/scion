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
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
)

// The subscription a create with notify=true records excludes routine
// lifecycle triggers (IDLE, SUSPENDED, RESUMED) while keeping actionable ones.
func TestNewNotifySubscription_DefaultTriggersExcludeRoutineLifecycle(t *testing.T) {
	sub := newNotifySubscription("project-1", store.SubscriberTypeAgent, "parent", "parent")
	require.NotNil(t, sub)
	assert.False(t, sub.MatchesActivity("idle"), "default triggers %v must exclude idle", sub.TriggerActivities)
	assert.False(t, sub.MatchesActivity("suspended"), "default triggers %v must exclude suspended", sub.TriggerActivities)
	assert.False(t, sub.MatchesActivity("resumed"), "default triggers %v must exclude resumed", sub.TriggerActivities)
	assert.True(t, sub.MatchesActivity("completed"), "default triggers %v must match completed", sub.TriggerActivities)
	assert.True(t, sub.MatchesActivity("waiting_for_input"), "default triggers %v must match waiting_for_input", sub.TriggerActivities)
	assert.True(t, sub.MatchesActivity("limits_exceeded"), "default triggers %v must match limits_exceeded", sub.TriggerActivities)
	assert.True(t, sub.MatchesActivity("stalled"), "default triggers %v must match stalled", sub.TriggerActivities)
	assert.True(t, sub.MatchesActivity("error"), "default triggers %v must match error", sub.TriggerActivities)
	assert.True(t, sub.MatchesActivity("harness_error"), "default triggers %v must match harness_error", sub.TriggerActivities)
	assert.True(t, sub.MatchesActivity("quota_exhausted"), "default triggers %v must match quota_exhausted", sub.TriggerActivities)
	assert.True(t, sub.MatchesActivity("degenerate_output"), "default triggers %v must match degenerate_output", sub.TriggerActivities)
	assert.True(t, sub.MatchesActivity("halted"), "default triggers %v must match halted", sub.TriggerActivities)
	assert.True(t, sub.MatchesActivity("stopped"), "default triggers %v must match stopped", sub.TriggerActivities)
}

// A parent with the create-default triggers does not receive IDLE notices,
// while still receiving actionable notices such as COMPLETED.
func TestNotificationDispatcher_DefaultSubscriptionSkipsIdleDeliversCompleted(t *testing.T) {
	env := setupNotificationTest(t)
	ctx := context.Background()
	require.NoError(t, env.store.UpdateNotificationSubscriptionTriggers(ctx, env.sub.ID,
		newNotifySubscription(env.project.ID, store.SubscriberTypeAgent, env.subscriber.Slug, "test").TriggerActivities))
	require.NoError(t, env.store.UpdateAgentStatus(ctx, env.watched.ID, store.AgentStatusUpdate{
		Activity: "idle", Message: "Between assignments",
	}))
	env.nd.Start()
	defer env.nd.Stop()

	env.publishStatus("idle")
	time.Sleep(150 * time.Millisecond)
	assert.Empty(t, env.dispatcher.getCalls(), "default subscription must not deliver IDLE")

	require.NoError(t, env.store.UpdateAgentStatus(ctx, env.watched.ID, store.AgentStatusUpdate{
		Activity: "completed", TaskSummary: "All done",
	}))
	env.publishStatus("completed")

	require.Eventually(t, func() bool {
		return len(env.dispatcher.getCalls()) == 1
	}, 2*time.Second, 50*time.Millisecond)
	assert.Equal(t, env.subscriber.ID, env.dispatcher.getCalls()[0].Agent.ID)
	assert.Contains(t, env.dispatcher.getCalls()[0].Message, "COMPLETED")
}

// A parent that explicitly subscribes to IDLE still receives IDLE notifications.
func TestNotificationDispatcher_IdleNotifiesSubscribedParent(t *testing.T) {
	env := setupNotificationTest(t)
	ctx := context.Background()
	require.NoError(t, env.store.UpdateNotificationSubscriptionTriggers(ctx, env.sub.ID, []string{"IDLE"}))
	require.NoError(t, env.store.UpdateAgentStatus(ctx, env.watched.ID, store.AgentStatusUpdate{
		Activity: "idle", Message: "Between assignments",
	}))
	env.nd.Start()
	defer env.nd.Stop()

	env.publishStatus("idle")

	require.Eventually(t, func() bool {
		return len(env.dispatcher.getCalls()) == 1
	}, 2*time.Second, 50*time.Millisecond)
	assert.Equal(t, env.subscriber.ID, env.dispatcher.getCalls()[0].Agent.ID)
	assert.Equal(t, "watched-agent is IDLE", env.dispatcher.getCalls()[0].Message)

	notifs, err := env.store.GetNotifications(ctx, store.SubscriberTypeAgent, env.subscriber.Slug, false)
	require.NoError(t, err)
	require.Len(t, notifs, 1)
	assert.Equal(t, "IDLE", notifs[0].Status)
}

func reportAndPublishActivity(t *testing.T, env *notificationTestEnv, phase, activity string) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, env.store.UpdateAgentStatus(ctx, env.watched.ID, store.AgentStatusUpdate{
		Phase:    phase,
		Activity: activity,
	}))
	fresh, err := env.store.GetAgent(ctx, env.watched.ID)
	require.NoError(t, err)
	env.pub.PublishAgentStatus(ctx, fresh)
}

func TestNotificationDispatcher_RepeatedIdlePeriodsNotifyEachTime(t *testing.T) {
	env := setupNotificationTest(t)
	require.NoError(t, env.store.UpdateNotificationSubscriptionTriggers(
		context.Background(), env.sub.ID, []string{"COMPLETED", "IDLE", "WAITING_FOR_INPUT"},
	))
	env.nd.Start()
	defer env.nd.Stop()

	// Period 1: agent enters idle -> notifies once.
	reportAndPublishActivity(t, env, string(state.PhaseRunning), string(state.ActivityIdle))
	require.Eventually(t, func() bool {
		return len(env.dispatcher.getCalls()) == 1
	}, 2*time.Second, 20*time.Millisecond)
	assert.Contains(t, env.dispatcher.getCalls()[0].Message, "IDLE")

	// Re-report / heartbeat within the SAME idle period -> must NOT re-notify.
	env.pub.PublishAgentStatus(context.Background(), mustGetAgent(t, env.store, env.watched.ID))
	time.Sleep(150 * time.Millisecond)
	assert.Len(t, env.dispatcher.getCalls(), 1, "re-reporting idle in the same period must be deduped")

	// Agent leaves idle to working (non-notifying), then re-enters idle -> notifies a second time.
	reportAndPublishActivity(t, env, string(state.PhaseRunning), string(state.ActivityWorking))
	reportAndPublishActivity(t, env, string(state.PhaseRunning), string(state.ActivityIdle))

	require.Eventually(t, func() bool {
		return len(env.dispatcher.getCalls()) == 2
	}, 2*time.Second, 20*time.Millisecond)
	assert.Contains(t, env.dispatcher.getCalls()[1].Message, "IDLE")

	notifs, err := env.store.GetNotifications(context.Background(), store.SubscriberTypeAgent, env.subscriber.Slug, false)
	require.NoError(t, err)
	assert.Len(t, notifs, 2)
}

func TestNotificationDispatcher_RepeatedCompletedPeriodsNotifyEachTime(t *testing.T) {
	env := setupNotificationTest(t)
	env.nd.Start()
	defer env.nd.Stop()

	// Period 1: completed -> notifies once.
	reportAndPublishActivity(t, env, string(state.PhaseRunning), string(state.ActivityCompleted))
	require.Eventually(t, func() bool {
		return len(env.dispatcher.getCalls()) == 1
	}, 2*time.Second, 20*time.Millisecond)

	// Re-report within the same completed period -> deduped.
	env.pub.PublishAgentStatus(context.Background(), mustGetAgent(t, env.store, env.watched.ID))
	time.Sleep(150 * time.Millisecond)
	assert.Len(t, env.dispatcher.getCalls(), 1)

	// Transition completed -> working -> completed -> notifies a second time.
	reportAndPublishActivity(t, env, string(state.PhaseRunning), string(state.ActivityWorking))
	reportAndPublishActivity(t, env, string(state.PhaseRunning), string(state.ActivityCompleted))

	require.Eventually(t, func() bool {
		return len(env.dispatcher.getCalls()) == 2
	}, 2*time.Second, 20*time.Millisecond)
	assert.Contains(t, env.dispatcher.getCalls()[1].Message, "COMPLETED")
}

func TestNotificationDispatcher_CrossRestartActivitySinceDedupeAndReNotify(t *testing.T) {
	env := setupNotificationTest(t)
	require.NoError(t, env.store.UpdateNotificationSubscriptionTriggers(
		context.Background(), env.sub.ID, []string{"COMPLETED", "IDLE"},
	))
	env.nd.Start()

	// Period 1: idle -> notifies once.
	reportAndPublishActivity(t, env, string(state.PhaseRunning), string(state.ActivityIdle))
	require.Eventually(t, func() bool {
		return len(env.dispatcher.getCalls()) == 1
	}, 2*time.Second, 20*time.Millisecond)
	env.nd.Stop()

	// Simulate Hub restart: fresh NotificationDispatcher with empty in-memory state.
	nd2 := NewNotificationDispatcher(env.store, env.pub, func() AgentDispatcher { return env.dispatcher }, slog.Default())
	nd2.Start()
	defer nd2.Stop()

	// Case 1: Re-publish without leaving idle (ActivitySince predates the stored notification) -> deduped.
	env.pub.PublishAgentStatus(context.Background(), mustGetAgent(t, env.store, env.watched.ID))
	time.Sleep(150 * time.Millisecond)
	assert.Len(t, env.dispatcher.getCalls(), 1, "cross-restart re-report of unchanged idle period must still dedupe")

	// Case 2: Agent left idle while Hub was restarting (working -> idle advances ActivitySince past notif.CreatedAt) -> notifies.
	time.Sleep(15 * time.Millisecond)
	require.NoError(t, env.store.UpdateAgentStatus(context.Background(), env.watched.ID, store.AgentStatusUpdate{
		Phase:    string(state.PhaseRunning),
		Activity: string(state.ActivityWorking),
	}))
	reportAndPublishActivity(t, env, string(state.PhaseRunning), string(state.ActivityIdle))

	require.Eventually(t, func() bool {
		return len(env.dispatcher.getCalls()) == 2
	}, 2*time.Second, 20*time.Millisecond)
}

func TestNotificationDispatcher_SuspendedWithRetainedActivityFiresSuspendedOnly(t *testing.T) {
	t.Run("default subscription without SUSPENDED does not re-fire COMPLETED or IDLE on suspend", func(t *testing.T) {
		env := setupNotificationTest(t)
		require.NoError(t, env.store.UpdateNotificationSubscriptionTriggers(
			context.Background(), env.sub.ID, []string{"COMPLETED", "IDLE"},
		))
		env.nd.Start()
		defer env.nd.Stop()

		// Running agent completes -> 1st COMPLETED notification.
		reportAndPublishActivity(t, env, string(state.PhaseRunning), string(state.ActivityCompleted))
		require.Eventually(t, func() bool {
			return len(env.dispatcher.getCalls()) == 1
		}, 2*time.Second, 20*time.Millisecond)

		// Suspend retains activity="completed": must NOT fire a second COMPLETED notification.
		require.NoError(t, env.store.UpdateAgentStatus(context.Background(), env.watched.ID, store.AgentStatusUpdate{
			Phase: string(state.PhaseSuspended),
		}))
		suspended := mustGetAgent(t, env.store, env.watched.ID)
		require.Equal(t, string(state.ActivityCompleted), suspended.Activity)
		env.pub.PublishAgentStatus(context.Background(), suspended)

		time.Sleep(150 * time.Millisecond)
		assert.Len(t, env.dispatcher.getCalls(), 1, "suspended+completed must not match COMPLETED")

		// Resume and complete again -> notifies COMPLETED for the new run.
		require.NoError(t, env.store.UpdateAgentStatus(context.Background(), env.watched.ID, store.AgentStatusUpdate{
			Phase:                 string(state.PhaseRunning),
			ClearTerminalRemnants: true,
		}))
		env.pub.PublishAgentStatus(context.Background(), mustGetAgent(t, env.store, env.watched.ID))
		reportAndPublishActivity(t, env, string(state.PhaseRunning), string(state.ActivityCompleted))

		require.Eventually(t, func() bool {
			return len(env.dispatcher.getCalls()) == 2
		}, 2*time.Second, 20*time.Millisecond)
	})

	t.Run("subscription watching SUSPENDED and COMPLETED fires SUSPENDED only", func(t *testing.T) {
		env := setupNotificationTest(t)
		require.NoError(t, env.store.UpdateNotificationSubscriptionTriggers(
			context.Background(), env.sub.ID, []string{"COMPLETED", "IDLE", "SUSPENDED"},
		))
		env.nd.Start()
		defer env.nd.Stop()

		// Running agent becomes idle -> IDLE notification (#1).
		reportAndPublishActivity(t, env, string(state.PhaseRunning), string(state.ActivityIdle))
		require.Eventually(t, func() bool {
			return len(env.dispatcher.getCalls()) == 1
		}, 2*time.Second, 20*time.Millisecond)
		assert.Contains(t, env.dispatcher.getCalls()[0].Message, "IDLE")

		// Agent is suspended with retained activity="idle" -> fires SUSPENDED (#2), never IDLE.
		require.NoError(t, env.store.UpdateAgentStatus(context.Background(), env.watched.ID, store.AgentStatusUpdate{
			Phase: string(state.PhaseSuspended),
		}))
		suspended := mustGetAgent(t, env.store, env.watched.ID)
		require.Equal(t, string(state.ActivityIdle), suspended.Activity)
		env.pub.PublishAgentStatus(context.Background(), suspended)

		require.Eventually(t, func() bool {
			return len(env.dispatcher.getCalls()) == 2
		}, 2*time.Second, 20*time.Millisecond)
		assert.Contains(t, env.dispatcher.getCalls()[1].Message, "SUSPENDED")
		assert.NotContains(t, env.dispatcher.getCalls()[1].Message, "IDLE")

		notifs, err := env.store.GetNotifications(context.Background(), store.SubscriberTypeAgent, env.subscriber.Slug, false)
		require.NoError(t, err)
		require.Len(t, notifs, 2)
		assert.Equal(t, "SUSPENDED", notifs[0].Status)
	})

	t.Run("suspended with retained harness_error fires SUSPENDED only", func(t *testing.T) {
		env := setupNotificationTest(t)
		ctx := context.Background()
		require.NoError(t, env.store.UpdateNotificationSubscriptionTriggers(
			ctx, env.sub.ID, []string{NotificationStatusHarnessError, "SUSPENDED"},
		))
		env.nd.Start()
		defer env.nd.Stop()

		reportAndPublishActivity(t, env, string(state.PhaseRunning), string(state.ActivityHarnessError))
		waitWatchedCalls(t, env, 1)
		assert.Contains(t, watchedAgentCalls(env)[0].Message, NotificationStatusHarnessError)

		// Move through working -> harness_error so last notification is HARNESS_ERROR,
		// then suspend (retaining harness_error): must match SUSPENDED only.
		require.NoError(t, env.store.UpdateAgentStatus(ctx, env.watched.ID, store.AgentStatusUpdate{
			Phase: string(state.PhaseSuspended),
		}))
		suspended := mustGetAgent(t, env.store, env.watched.ID)
		require.Equal(t, string(state.ActivityHarnessError), suspended.Activity)
		env.pub.PublishAgentStatus(ctx, suspended)
		waitWatchedCalls(t, env, 2)
		flushNotificationDispatcher(t, env)

		calls := watchedAgentCalls(env)
		require.Len(t, calls, 2)
		assert.Contains(t, calls[1].Message, "SUSPENDED")
		assert.NotContains(t, calls[1].Message, NotificationStatusHarnessError)
	})
}

func watchedAgentCalls(env *notificationTestEnv) []dispatchCall {
	var out []dispatchCall
	for _, c := range env.dispatcher.getCalls() {
		if strings.Contains(c.Message, env.watched.Slug) {
			out = append(out, c)
		}
	}
	return out
}

// flushNotificationDispatcher enqueues a status event for a fresh barrier
// agent on the same channel and waits until the dispatcher delivers it,
// guaranteeing that every earlier status event on the FIFO channel has finished
// handleEvent without relying on sleep.
func flushNotificationDispatcher(t *testing.T, env *notificationTestEnv) {
	t.Helper()
	ctx := context.Background()
	barrierID := api.NewUUID()
	barrierSlug := "barrier-" + barrierID[:8]
	barrier := &store.Agent{
		ID:              barrierID,
		Slug:            barrierSlug,
		Name:            barrierSlug,
		Template:        "claude",
		ProjectID:       env.project.ID,
		Phase:           string(state.PhaseError),
		RuntimeBrokerID: env.watched.RuntimeBrokerID,
	}
	require.NoError(t, env.store.CreateAgent(ctx, barrier))
	require.NoError(t, env.store.CreateNotificationSubscription(ctx, &store.NotificationSubscription{
		ID:                api.NewUUID(),
		Scope:             store.SubscriptionScopeAgent,
		AgentID:           barrier.ID,
		SubscriberType:    store.SubscriberTypeAgent,
		SubscriberID:      env.subscriber.Slug,
		ProjectID:         env.project.ID,
		TriggerActivities: []string{"ERROR"},
		CreatedAt:         time.Now().Add(-time.Minute),
		CreatedBy:         "test",
	}))
	env.pub.PublishAgentStatus(ctx, barrier)
	require.Eventually(t, func() bool {
		for _, c := range env.dispatcher.getCalls() {
			if strings.Contains(c.Message, barrierSlug) {
				return true
			}
		}
		return false
	}, 2*time.Second, 5*time.Millisecond)
}

func waitWatchedCalls(t *testing.T, env *notificationTestEnv, want int) {
	t.Helper()
	require.Eventually(t, func() bool {
		return len(watchedAgentCalls(env)) == want
	}, 2*time.Second, 5*time.Millisecond)
}

func restartNotificationDispatcher(env *notificationTestEnv, active **NotificationDispatcher) {
	(*active).Stop()
	next := NewNotificationDispatcher(env.store, env.pub, func() AgentDispatcher { return env.dispatcher }, slog.Default())
	next.Start()
	*active = next
}

func TestNotificationDispatcher_StaleReReportAfterRowMovedOnDoesNotReNotify(t *testing.T) {
	env := setupNotificationTest(t)
	ctx := context.Background()
	require.NoError(t, env.store.UpdateNotificationSubscriptionTriggers(ctx, env.sub.ID, []string{"IDLE"}))
	active := env.nd
	active.Start()
	defer func() { active.Stop() }()

	reportAndPublishActivity(t, env, string(state.PhaseRunning), string(state.ActivityIdle))
	waitWatchedCalls(t, env, 1)

	// Capture a same-period idle snapshot, then transition and publish working
	// so the dispatcher observes IDLE -> WORKING before the late stale idle arrives.
	staleIdle := mustGetAgent(t, env.store, env.watched.ID)
	reportAndPublishActivity(t, env, string(state.PhaseRunning), string(state.ActivityWorking))
	env.pub.PublishAgentStatus(ctx, staleIdle)
	flushNotificationDispatcher(t, env)
	assert.Equal(t, string(state.ActivityWorking), mustGetAgent(t, env.store, env.watched.ID).Activity)
	assert.Len(t, watchedAgentCalls(env), 1, "stale same-period idle delivered after working event must not re-notify")

	// Fresh dispatcher after a Hub restart must also reject the stale re-report.
	restartNotificationDispatcher(env, &active)
	env.pub.PublishAgentStatus(ctx, staleIdle)
	flushNotificationDispatcher(t, env)
	assert.Len(t, watchedAgentCalls(env), 1, "post-restart stale idle re-report after the row moved on must not re-notify")
}

func TestNotificationDispatcher_PerPeriodEventOrderings(t *testing.T) {
	type orderingCase struct {
		name      string
		wantCalls int
		run       func(t *testing.T, env *notificationTestEnv, active **NotificationDispatcher, act string, restart bool)
	}

	orderings := []orderingCase{
		{
			name:      "period_working_new_period",
			wantCalls: 2,
			run: func(t *testing.T, env *notificationTestEnv, active **NotificationDispatcher, act string, restart bool) {
				reportAndPublishActivity(t, env, string(state.PhaseRunning), act)
				waitWatchedCalls(t, env, 1)
				if restart {
					restartNotificationDispatcher(env, active)
				}
				reportAndPublishActivity(t, env, string(state.PhaseRunning), string(state.ActivityWorking))
				reportAndPublishActivity(t, env, string(state.PhaseRunning), act)
				waitWatchedCalls(t, env, 2)
				flushNotificationDispatcher(t, env)
			},
		},
		{
			name:      "period_working_published_then_stale_same_period",
			wantCalls: 1,
			run: func(t *testing.T, env *notificationTestEnv, active **NotificationDispatcher, act string, restart bool) {
				ctx := context.Background()
				reportAndPublishActivity(t, env, string(state.PhaseRunning), act)
				waitWatchedCalls(t, env, 1)
				stale := mustGetAgent(t, env.store, env.watched.ID)
				reportAndPublishActivity(t, env, string(state.PhaseRunning), string(state.ActivityWorking))
				if restart {
					flushNotificationDispatcher(t, env)
					restartNotificationDispatcher(env, active)
				}
				env.pub.PublishAgentStatus(ctx, stale)
				flushNotificationDispatcher(t, env)
				assert.Equal(t, string(state.ActivityWorking), mustGetAgent(t, env.store, env.watched.ID).Activity)
			},
		},
		{
			name:      "period_stale_then_working",
			wantCalls: 1,
			run: func(t *testing.T, env *notificationTestEnv, active **NotificationDispatcher, act string, restart bool) {
				ctx := context.Background()
				reportAndPublishActivity(t, env, string(state.PhaseRunning), act)
				waitWatchedCalls(t, env, 1)
				stale := mustGetAgent(t, env.store, env.watched.ID)
				if restart {
					restartNotificationDispatcher(env, active)
				}
				env.pub.PublishAgentStatus(ctx, stale)
				reportAndPublishActivity(t, env, string(state.PhaseRunning), string(state.ActivityWorking))
				flushNotificationDispatcher(t, env)
			},
		},
		{
			name:      "rereport_x3",
			wantCalls: 1,
			run: func(t *testing.T, env *notificationTestEnv, active **NotificationDispatcher, act string, restart bool) {
				reportAndPublishActivity(t, env, string(state.PhaseRunning), act)
				waitWatchedCalls(t, env, 1)
				if restart {
					restartNotificationDispatcher(env, active)
				}
				reportAndPublishActivity(t, env, string(state.PhaseRunning), act)
				reportAndPublishActivity(t, env, string(state.PhaseRunning), act)
				flushNotificationDispatcher(t, env)
			},
		},
		{
			name:      "two_periods_then_stale_first_period",
			wantCalls: 2,
			run: func(t *testing.T, env *notificationTestEnv, active **NotificationDispatcher, act string, restart bool) {
				ctx := context.Background()
				reportAndPublishActivity(t, env, string(state.PhaseRunning), act)
				waitWatchedCalls(t, env, 1)
				staleFirst := mustGetAgent(t, env.store, env.watched.ID)

				reportAndPublishActivity(t, env, string(state.PhaseRunning), string(state.ActivityWorking))
				reportAndPublishActivity(t, env, string(state.PhaseRunning), act)
				waitWatchedCalls(t, env, 2)
				if restart {
					restartNotificationDispatcher(env, active)
				}
				env.pub.PublishAgentStatus(ctx, staleFirst)
				flushNotificationDispatcher(t, env)
			},
		},
	}

	for _, act := range []state.Activity{
		state.ActivityIdle,
		state.ActivityCompleted,
		state.ActivityWaitingForInput,
		state.ActivityQuotaExhausted,
		state.ActivityHarnessError,
		state.ActivityStalled,
		state.ActivityDegenerateOutput,
	} {
		trigger := strings.ToUpper(string(act))
		for _, tc := range orderings {
			for _, restart := range []bool{false, true} {
				mode := "live"
				if restart {
					mode = "after_restart"
				}
				t.Run(trigger+"/"+tc.name+"/"+mode, func(t *testing.T) {
					env := setupNotificationTest(t)
					ctx := context.Background()
					require.NoError(t, env.store.UpdateNotificationSubscriptionTriggers(ctx, env.sub.ID, []string{trigger}))
					active := env.nd
					active.Start()
					defer func() { active.Stop() }()

					tc.run(t, env, &active, string(act), restart)

					calls := watchedAgentCalls(env)
					require.Len(t, calls, tc.wantCalls)
					for _, c := range calls {
						assert.Contains(t, c.Message, trigger)
					}
				})
			}
		}
	}

	for _, nonPerPeriod := range []state.Activity{state.ActivityLimitsExceeded, state.ActivityBlocked} {
		trigger := strings.ToUpper(string(nonPerPeriod))
		for _, restart := range []bool{false, true} {
			mode := "live"
			if restart {
				mode = "after_restart"
			}
			t.Run(trigger+"/status_dedupe_across_working/"+mode, func(t *testing.T) {
				env := setupNotificationTest(t)
				ctx := context.Background()
				require.NoError(t, env.store.UpdateNotificationSubscriptionTriggers(ctx, env.sub.ID, []string{trigger}))
				active := env.nd
				active.Start()
				defer func() { active.Stop() }()

				reportAndPublishActivity(t, env, string(state.PhaseRunning), string(nonPerPeriod))
				waitWatchedCalls(t, env, 1)
				if restart {
					restartNotificationDispatcher(env, &active)
				}
				reportAndPublishActivity(t, env, string(state.PhaseRunning), string(state.ActivityWorking))
				reportAndPublishActivity(t, env, string(state.PhaseRunning), string(nonPerPeriod))
				flushNotificationDispatcher(t, env)

				calls := watchedAgentCalls(env)
				require.Len(t, calls, 1, "%s must keep status-based deduplication across %s -> working -> %s", trigger, nonPerPeriod, nonPerPeriod)
				assert.Contains(t, calls[0].Message, trigger)
			})
		}
	}
}

func TestNotificationDispatcher_NonPerPeriodTriggersKeepStatusDeduplication(t *testing.T) {
	env := setupNotificationTest(t)
	ctx := context.Background()
	require.NoError(t, env.store.UpdateNotificationSubscriptionTriggers(ctx, env.sub.ID, []string{"LIMITS_EXCEEDED", "BLOCKED", "IDLE"}))
	env.nd.Start()
	defer env.nd.Stop()

	// limits_exceeded -> working -> limits_exceeded must still deduplicate LIMITS_EXCEEDED (not per-period).
	reportAndPublishActivity(t, env, string(state.PhaseRunning), string(state.ActivityLimitsExceeded))
	waitWatchedCalls(t, env, 1)
	assert.Contains(t, watchedAgentCalls(env)[0].Message, "LIMITS_EXCEEDED")

	reportAndPublishActivity(t, env, string(state.PhaseRunning), string(state.ActivityWorking))
	reportAndPublishActivity(t, env, string(state.PhaseRunning), string(state.ActivityLimitsExceeded))
	flushNotificationDispatcher(t, env)
	assert.Len(t, watchedAgentCalls(env), 1, "LIMITS_EXCEEDED must keep status-based deduplication across limits_exceeded -> working -> limits_exceeded")

	// Switching to BLOCKED notifies once, and blocked -> offline -> blocked stays deduplicated.
	reportAndPublishActivity(t, env, string(state.PhaseRunning), string(state.ActivityBlocked))
	waitWatchedCalls(t, env, 2)
	reportAndPublishActivity(t, env, string(state.PhaseRunning), string(state.ActivityOffline))
	reportAndPublishActivity(t, env, string(state.PhaseRunning), string(state.ActivityBlocked))
	flushNotificationDispatcher(t, env)
	assert.Len(t, watchedAgentCalls(env), 2, "BLOCKED must keep status-based deduplication across offline blips")

	// Non-status project events (e.g. exposed-port updates) must not trigger notifications on IDLE periods.
	reportAndPublishActivity(t, env, string(state.PhaseRunning), string(state.ActivityIdle))
	waitWatchedCalls(t, env, 3)
	env.pub.PublishAgentPorts(ctx, mustGetAgent(t, env.store, env.watched.ID))
	reportAndPublishActivity(t, env, string(state.PhaseRunning), string(state.ActivityIdle))
	flushNotificationDispatcher(t, env)
	assert.Len(t, watchedAgentCalls(env), 3)
}

func TestNotificationDispatcher_RepeatedQuotaExhaustedNotifiesEachTime(t *testing.T) {
	env := setupNotificationTest(t)
	ctx := context.Background()
	require.NoError(t, env.store.UpdateNotificationSubscriptionTriggers(
		ctx, env.sub.ID, []string{NotificationStatusQuotaExhausted},
	))
	env.nd.Start()
	defer env.nd.Stop()

	// Period 1: agent hits quota limit -> notifies once.
	require.NoError(t, env.store.UpdateAgentStatus(ctx, env.watched.ID, store.AgentStatusUpdate{
		Phase:    string(state.PhaseRunning),
		Activity: string(state.ActivityQuotaExhausted),
		Message:  "429 TPM quota exhausted (first)",
	}))
	env.pub.PublishAgentStatus(ctx, mustGetAgent(t, env.store, env.watched.ID))
	waitWatchedCalls(t, env, 1)
	assert.Contains(t, watchedAgentCalls(env)[0].Message, "429 TPM quota exhausted (first)")

	// Unchanged repeat / heartbeat in the same quota_exhausted period -> must NOT re-notify.
	env.pub.PublishAgentStatus(ctx, mustGetAgent(t, env.store, env.watched.ID))
	flushNotificationDispatcher(t, env)
	assert.Len(t, watchedAgentCalls(env), 1, "re-reporting unchanged quota_exhausted must be deduplicated")

	// Agent is nudged, resumes thinking, and hits quota limit again -> notifies a second time.
	reportAndPublishActivity(t, env, string(state.PhaseRunning), string(state.ActivityThinking))
	require.NoError(t, env.store.UpdateAgentStatus(ctx, env.watched.ID, store.AgentStatusUpdate{
		Phase:    string(state.PhaseRunning),
		Activity: string(state.ActivityQuotaExhausted),
		Message:  "429 TPM quota exhausted (second)",
	}))
	env.pub.PublishAgentStatus(ctx, mustGetAgent(t, env.store, env.watched.ID))
	waitWatchedCalls(t, env, 2)
	assert.Contains(t, watchedAgentCalls(env)[1].Message, "429 TPM quota exhausted (second)")

	notifs, err := env.store.GetNotificationsByAgent(ctx, env.watched.ID, store.SubscriberTypeAgent, env.subscriber.Slug, false)
	require.NoError(t, err)
	require.Len(t, notifs, 2)
	assert.Equal(t, NotificationStatusQuotaExhausted, notifs[0].Status)
	assert.Equal(t, NotificationStatusQuotaExhausted, notifs[1].Status)
}

func TestNotificationDispatcher_RepeatedWaitingForInputNotifiesEachTime(t *testing.T) {
	env := setupNotificationTest(t)
	ctx := context.Background()
	require.NoError(t, env.store.UpdateNotificationSubscriptionTriggers(
		ctx, env.sub.ID, []string{"COMPLETED", "IDLE", "WAITING_FOR_INPUT"},
	))
	env.nd.Start()
	defer env.nd.Stop()

	// Question 1: agent enters waiting_for_input -> notifies once.
	require.NoError(t, env.store.UpdateAgentStatus(ctx, env.watched.ID, store.AgentStatusUpdate{
		Phase:    string(state.PhaseRunning),
		Activity: string(state.ActivityWaitingForInput),
		Message:  "Question 1: approve design?",
	}))
	env.pub.PublishAgentStatus(ctx, mustGetAgent(t, env.store, env.watched.ID))
	waitWatchedCalls(t, env, 1)
	assert.Contains(t, watchedAgentCalls(env)[0].Message, "Question 1: approve design?")

	// Unchanged repeat / heartbeat in the same waiting_for_input period -> must NOT re-notify.
	env.pub.PublishAgentStatus(ctx, mustGetAgent(t, env.store, env.watched.ID))
	flushNotificationDispatcher(t, env)
	assert.Len(t, watchedAgentCalls(env), 1, "re-reporting unchanged waiting_for_input must be deduplicated")

	// Agent leaves to working, then asks Question 2 -> notifies a second time.
	reportAndPublishActivity(t, env, string(state.PhaseRunning), string(state.ActivityWorking))
	require.NoError(t, env.store.UpdateAgentStatus(ctx, env.watched.ID, store.AgentStatusUpdate{
		Phase:    string(state.PhaseRunning),
		Activity: string(state.ActivityWaitingForInput),
		Message:  "Question 2: ready to ship?",
	}))
	env.pub.PublishAgentStatus(ctx, mustGetAgent(t, env.store, env.watched.ID))
	waitWatchedCalls(t, env, 2)
	assert.Contains(t, watchedAgentCalls(env)[1].Message, "Question 2: ready to ship?")

	notifs, err := env.store.GetNotificationsByAgent(ctx, env.watched.ID, store.SubscriberTypeAgent, env.subscriber.Slug, false)
	require.NoError(t, err)
	require.Len(t, notifs, 2)
	assert.Equal(t, "WAITING_FOR_INPUT", notifs[0].Status)
	assert.Equal(t, "WAITING_FOR_INPUT", notifs[1].Status)
}

func TestNotificationDispatcher_ProjectSubscriptionDedupIsPerAgent(t *testing.T) {
	env := setupNotificationTest(t)
	ctx := context.Background()

	// Replace the agent-scoped subscription with a single project-scoped subscription.
	require.NoError(t, env.store.DeleteNotificationSubscription(ctx, env.sub.ID))
	projectSub := &store.NotificationSubscription{
		ID:                api.NewUUID(),
		Scope:             store.SubscriptionScopeProject,
		SubscriberType:    store.SubscriberTypeAgent,
		SubscriberID:      env.subscriber.Slug,
		ProjectID:         env.project.ID,
		TriggerActivities: []string{"WAITING_FOR_INPUT", "LIMITS_EXCEEDED"},
		CreatedAt:         time.Now().Add(-time.Minute),
		CreatedBy:         "test",
	}
	require.NoError(t, env.store.CreateNotificationSubscription(ctx, projectSub))

	// Create a second watched agent in the same project.
	secondAgent := &store.Agent{
		ID:              api.NewUUID(),
		Slug:            "second-watched-agent",
		Name:            "Second Watched Agent",
		ProjectID:       env.project.ID,
		RuntimeBrokerID: env.watched.RuntimeBrokerID,
		Phase:           string(state.PhaseRunning),
		Activity:        string(state.ActivityWorking),
	}
	require.NoError(t, env.store.CreateAgent(ctx, secondAgent))

	env.nd.Start()
	defer env.nd.Stop()

	callsFor := func(slug string) []dispatchCall {
		var out []dispatchCall
		for _, c := range env.dispatcher.getCalls() {
			if strings.HasPrefix(c.Message, slug+" ") {
				out = append(out, c)
			}
		}
		return out
	}

	// Agent B enters waiting_for_input before Agent A's notification is stored,
	// so B's ActivitySince <= A's notification CreatedAt. Without per-agent
	// scoping in GetLastNotification, A's notification would be returned as
	// lastNotif for B and activityEnteredAfter would return false, suppressing B.
	require.NoError(t, env.store.UpdateAgentStatus(ctx, secondAgent.ID, store.AgentStatusUpdate{
		Phase:    string(state.PhaseRunning),
		Activity: string(state.ActivityWaitingForInput),
		Message:  "Question from B",
	}))

	// Agent A asks a question -> notified.
	require.NoError(t, env.store.UpdateAgentStatus(ctx, env.watched.ID, store.AgentStatusUpdate{
		Phase:    string(state.PhaseRunning),
		Activity: string(state.ActivityWaitingForInput),
		Message:  "Question from A",
	}))
	env.pub.PublishAgentStatus(ctx, mustGetAgent(t, env.store, env.watched.ID))
	require.Eventually(t, func() bool { return len(callsFor(env.watched.Slug)) == 1 }, 2*time.Second, 5*time.Millisecond)

	// Confirm B's waiting_for_input entry is not after A's stored notification
	// CreatedAt, so the WAITING_FOR_INPUT step independently requires per-agent
	// scoping rather than passing via per-period timestamp comparison.
	aNotif, err := env.store.GetLastNotification(ctx, projectSub.ID, env.watched.ID)
	require.NoError(t, err)
	require.NotNil(t, aNotif)
	secondFresh := mustGetAgent(t, env.store, secondAgent.ID)
	require.NotNil(t, secondFresh.ActivitySince)
	require.False(t, secondFresh.ActivitySince.After(aNotif.CreatedAt),
		"precondition: agent B's ActivitySince (%v) must not be after agent A's notification CreatedAt (%v)",
		*secondFresh.ActivitySince, aNotif.CreatedAt)

	// Agent B's waiting_for_input event arrives on the same project subscription
	// -> must ALSO notify (not suppressed by A).
	env.pub.PublishAgentStatus(ctx, secondFresh)
	require.Eventually(t, func() bool { return len(callsFor(secondAgent.Slug)) == 1 }, 2*time.Second, 5*time.Millisecond)

	// Unchanged repeats from A and B stay deduplicated independently.
	env.pub.PublishAgentStatus(ctx, mustGetAgent(t, env.store, env.watched.ID))
	env.pub.PublishAgentStatus(ctx, mustGetAgent(t, env.store, secondAgent.ID))
	flushNotificationDispatcher(t, env)
	assert.Len(t, callsFor(env.watched.Slug), 1, "unchanged repeat for agent A must stay deduplicated")
	assert.Len(t, callsFor(secondAgent.Slug), 1, "unchanged repeat for agent B must stay deduplicated")

	// Non-per-period status (LIMITS_EXCEEDED): A hits limits -> notified; B hits limits -> also notified;
	// A hits limits again across working -> still deduplicated for A.
	require.NoError(t, env.store.UpdateAgentStatus(ctx, env.watched.ID, store.AgentStatusUpdate{
		Phase:    string(state.PhaseRunning),
		Activity: string(state.ActivityLimitsExceeded),
	}))
	env.pub.PublishAgentStatus(ctx, mustGetAgent(t, env.store, env.watched.ID))
	require.Eventually(t, func() bool { return len(callsFor(env.watched.Slug)) == 2 }, 2*time.Second, 5*time.Millisecond)

	require.NoError(t, env.store.UpdateAgentStatus(ctx, secondAgent.ID, store.AgentStatusUpdate{
		Phase:    string(state.PhaseRunning),
		Activity: string(state.ActivityLimitsExceeded),
	}))
	env.pub.PublishAgentStatus(ctx, mustGetAgent(t, env.store, secondAgent.ID))
	require.Eventually(t, func() bool { return len(callsFor(secondAgent.Slug)) == 2 }, 2*time.Second, 5*time.Millisecond)

	reportAndPublishActivity(t, env, string(state.PhaseRunning), string(state.ActivityWorking))
	reportAndPublishActivity(t, env, string(state.PhaseRunning), string(state.ActivityLimitsExceeded))
	flushNotificationDispatcher(t, env)
	assert.Len(t, callsFor(env.watched.Slug), 2, "LIMITS_EXCEEDED repeat for agent A must still be deduplicated")
}

func TestNotificationDispatcher_AutoSuspendStalledWithRetainedActivityFiresSuspendedOnly(t *testing.T) {
	ctx := context.Background()
	for _, preStall := range []state.Activity{state.ActivityCompleted, state.ActivityIdle, state.ActivityHarnessError} {
		t.Run("stalled_from_"+string(preStall), func(t *testing.T) {
			srv, s, _, _ := engineTestServer(t)
			disp := &recordingDispatcher{}
			nd := NewNotificationDispatcher(s, srv.events, func() AgentDispatcher { return disp }, slog.Default())
			nd.Start()
			defer nd.Stop()

			agent := createSuspendActivityTestAgent(
				t, s, "notif-autosusp-"+string(preStall), string(state.ActivityStalled), string(preStall),
			)

			subscriber := &store.Agent{
				ID:              tid("notif-sub-" + string(preStall)),
				Name:            "notif-sub-" + string(preStall),
				Slug:            "notif-sub-" + string(preStall),
				ProjectID:       agent.ProjectID,
				RuntimeBrokerID: agent.RuntimeBrokerID,
				Phase:           string(state.PhaseRunning),
			}
			require.NoError(t, s.CreateAgent(ctx, subscriber))

			sub := &store.NotificationSubscription{
				ID:                tid("notif-autosusp-sub-" + string(preStall)),
				Scope:             store.SubscriptionScopeAgent,
				AgentID:           agent.ID,
				ProjectID:         agent.ProjectID,
				SubscriberType:    store.SubscriberTypeAgent,
				SubscriberID:      subscriber.Slug,
				TriggerActivities: []string{"COMPLETED", "IDLE", "HARNESS_ERROR", "STALLED", "SUSPENDED"},
				CreatedAt:         time.Now(),
				CreatedBy:         "test",
			}
			require.NoError(t, s.CreateNotificationSubscription(ctx, sub))

			srv.autoSuspendStalledAgents(ctx, []store.Agent{*mustGetAgent(t, s, agent.ID)})

			persisted := mustGetAgent(t, s, agent.ID)
			assert.Equal(t, string(state.PhaseSuspended), persisted.Phase)
			assert.Equal(t, string(state.SuspendReasonStalled), persisted.SuspendReason)
			assert.Equal(t, string(preStall), persisted.Activity)

			require.Eventually(t, func() bool {
				return len(disp.getCalls()) >= 1
			}, 2*time.Second, 20*time.Millisecond)
			time.Sleep(100 * time.Millisecond)

			calls := disp.getCalls()
			require.Len(t, calls, 1, "auto-suspend with reason=stalled and retained %s must fire SUSPENDED only", preStall)
			assert.Contains(t, calls[0].Message, "SUSPENDED")
			assert.NotContains(t, calls[0].Message, strings.ToUpper(string(preStall)))

			notifs, err := s.GetNotifications(ctx, store.SubscriberTypeAgent, subscriber.Slug, false)
			require.NoError(t, err)
			require.Len(t, notifs, 1)
			assert.Equal(t, "SUSPENDED", notifs[0].Status)
		})
	}
}

type failingGetAgentNotificationStore struct {
	store.Store
	targetID string
	fail     atomic.Bool
}

func (s *failingGetAgentNotificationStore) GetAgent(ctx context.Context, id string) (*store.Agent, error) {
	if s.fail.Load() && id == s.targetID {
		return nil, errors.New("simulated GetAgent failure")
	}
	return s.Store.GetAgent(ctx, id)
}

func TestNotificationDispatcher_PerPeriodGetAgentErrorFailsSafeAndWarnsOnce(t *testing.T) {
	env := setupNotificationTest(t)
	ctx := context.Background()
	require.NoError(t, env.store.UpdateNotificationSubscriptionTriggers(ctx, env.sub.ID, []string{"IDLE"}))

	// Add a second subscriber on the same agent so a single event exercises the
	// per-event cached read across multiple subscriptions without log spam.
	sub2Agent := &store.Agent{
		ID:              api.NewUUID(),
		Slug:            "subscriber-agent-2",
		Name:            "Subscriber Agent 2",
		ProjectID:       env.project.ID,
		RuntimeBrokerID: env.watched.RuntimeBrokerID,
		Phase:           string(state.PhaseRunning),
	}
	require.NoError(t, env.store.CreateAgent(ctx, sub2Agent))
	sub2 := &store.NotificationSubscription{
		ID:                api.NewUUID(),
		Scope:             store.SubscriptionScopeAgent,
		AgentID:           env.watched.ID,
		ProjectID:         env.project.ID,
		SubscriberType:    store.SubscriberTypeAgent,
		SubscriberID:      sub2Agent.Slug,
		TriggerActivities: []string{"IDLE"},
		CreatedAt:         time.Now(),
		CreatedBy:         "test",
	}
	require.NoError(t, env.store.CreateNotificationSubscription(ctx, sub2))

	faultStore := &failingGetAgentNotificationStore{
		Store:    env.store,
		targetID: env.watched.ID,
	}
	var logBuf lockedLogBuffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	nd := NewNotificationDispatcher(faultStore, env.pub, func() AgentDispatcher { return env.dispatcher }, logger)
	nd.Start()
	defer nd.Stop()

	// Period 1: initial IDLE notifies both subscribers.
	reportAndPublishActivity(t, env, string(state.PhaseRunning), string(state.ActivityIdle))
	require.Eventually(t, func() bool {
		return len(watchedAgentCalls(env)) == 2
	}, 2*time.Second, 20*time.Millisecond)

	// Same-period heartbeat with GetAgent failing: fails safe (stays deduplicated,
	// no duplicate notification) and logs a single Warn for the event.
	faultStore.fail.Store(true)
	env.pub.PublishAgentStatus(ctx, mustGetAgent(t, env.store, env.watched.ID))
	flushNotificationDispatcher(t, env)
	assert.Len(t, watchedAgentCalls(env), 2, "read failure must fail safe to dedupe rather than sending a duplicate")

	recs := logBuf.records(t, "Failed to get agent for per-period notification check")
	require.Len(t, recs, 1, "GetAgent failure must warn once per event across subscriptions")
	assert.Equal(t, "WARN", recs[0]["level"])
	assert.Equal(t, env.watched.ID, recs[0]["agent_id"])
	assert.Equal(t, "simulated GetAgent failure", recs[0]["error"])

	// Enter a new IDLE period while GetAgent is still failing: the event during
	// the outage is skipped safely without overwriting lastNotif, so once the
	// transient error clears, the next status event in that new period notifies.
	time.Sleep(15 * time.Millisecond)
	require.NoError(t, env.store.UpdateAgentStatus(ctx, env.watched.ID, store.AgentStatusUpdate{
		Phase:    string(state.PhaseRunning),
		Activity: string(state.ActivityWorking),
	}))
	reportAndPublishActivity(t, env, string(state.PhaseRunning), string(state.ActivityIdle))
	flushNotificationDispatcher(t, env)
	assert.Len(t, watchedAgentCalls(env), 2)

	faultStore.fail.Store(false)
	env.pub.PublishAgentStatus(ctx, mustGetAgent(t, env.store, env.watched.ID))
	require.Eventually(t, func() bool {
		return len(watchedAgentCalls(env)) == 4
	}, 2*time.Second, 20*time.Millisecond)
}

func TestNotificationDispatcher_AutoSuspendVsManualSuspendNotice(t *testing.T) {
	ctx := context.Background()

	setupSub := func(t *testing.T, s store.Store, agent *store.Agent, suffix string) *store.Agent {
		t.Helper()
		subscriber := &store.Agent{
			ID:              tid("autosusp-notice-sub-" + suffix),
			Name:            "autosusp-notice-sub-" + suffix,
			Slug:            "autosusp-notice-sub-" + suffix,
			ProjectID:       agent.ProjectID,
			RuntimeBrokerID: agent.RuntimeBrokerID,
			Phase:           string(state.PhaseRunning),
		}
		require.NoError(t, s.CreateAgent(ctx, subscriber))
		sub := &store.NotificationSubscription{
			ID:                tid("autosusp-notice-subrec-" + suffix),
			Scope:             store.SubscriptionScopeAgent,
			AgentID:           agent.ID,
			ProjectID:         agent.ProjectID,
			SubscriberType:    store.SubscriberTypeAgent,
			SubscriberID:      subscriber.Slug,
			TriggerActivities: []string{"SUSPENDED"},
			CreatedAt:         time.Now(),
			CreatedBy:         "test",
		}
		require.NoError(t, s.CreateNotificationSubscription(ctx, sub))
		return subscriber
	}

	t.Run("idle auto-suspend names reason threshold and wake", func(t *testing.T) {
		srv, s, _, _ := engineTestServer(t)
		disp := &recordingDispatcher{}
		srv.SetDispatcher(disp)
		enableIdleSweepForTest(t, srv, 20*time.Minute)
		srv.StartNotificationDispatcher()
		defer srv.notificationDispatcher.Stop()

		now := time.Now().UTC()
		pastGrace := now.Add(-25 * time.Minute)
		freshSeen := now.Add(-20 * time.Second)
		agent := newIdleCandidateBrokerAgent(t, s, "idle-notice-agent", string(state.ActivityIdle), &pastGrace, freshSeen)
		subscriber := setupSub(t, s, agent, "idle")

		srv.agentIdleSuspendHandler()(ctx)
		srv.waitAutoSuspendIdle()

		require.Eventually(t, func() bool {
			return len(disp.getCalls()) >= 1
		}, 2*time.Second, 20*time.Millisecond)

		wantMsg := agent.Slug + " was automatically SUSPENDED (idle for 20m; any message wakes it)"
		calls := disp.getCalls()
		require.Len(t, calls, 1)
		assert.Equal(t, wantMsg, calls[0].Message)

		notifs, err := s.GetNotifications(ctx, store.SubscriberTypeAgent, subscriber.Slug, false)
		require.NoError(t, err)
		require.Len(t, notifs, 1)
		assert.Equal(t, "SUSPENDED", notifs[0].Status)
		assert.Equal(t, wantMsg, notifs[0].Message)
	})

	t.Run("idle auto-suspend after quota_exhausted names pre-suspend activity and message", func(t *testing.T) {
		srv, s, _, _ := engineTestServer(t)
		disp := &recordingDispatcher{}
		srv.SetDispatcher(disp)
		enableIdleSweepForTest(t, srv, 20*time.Minute)
		srv.StartNotificationDispatcher()
		defer srv.notificationDispatcher.Stop()

		now := time.Now().UTC()
		pastGrace := now.Add(-25 * time.Minute)
		freshSeen := now.Add(-20 * time.Second)
		agent := newIdleCandidateBrokerAgent(t, s, "quota-notice-agent", string(state.ActivityQuotaExhausted), &pastGrace, freshSeen)
		require.NoError(t, s.UpdateAgentStatus(ctx, agent.ID, store.AgentStatusUpdate{
			Message: "429 RESOURCE_EXHAUSTED: model quota exceeded",
		}))
		subscriber := setupSub(t, s, agent, "quota")

		srv.agentIdleSuspendHandler()(ctx)
		srv.waitAutoSuspendIdle()

		require.Eventually(t, func() bool {
			return len(disp.getCalls()) >= 1
		}, 2*time.Second, 20*time.Millisecond)

		wantMsg := agent.Slug + " was automatically SUSPENDED (idle for 20m after quota_exhausted; any message wakes it): 429 RESOURCE_EXHAUSTED: model quota exceeded"
		calls := disp.getCalls()
		require.Len(t, calls, 1)
		assert.Equal(t, wantMsg, calls[0].Message)

		notifs, err := s.GetNotifications(ctx, store.SubscriberTypeAgent, subscriber.Slug, false)
		require.NoError(t, err)
		require.Len(t, notifs, 1)
		assert.Equal(t, "SUSPENDED", notifs[0].Status)
		assert.Equal(t, wantMsg, notifs[0].Message)
	})

	t.Run("stalled auto-suspend with idle_suspend experiment on names auto-wake", func(t *testing.T) {
		srv, s, _, _ := engineTestServer(t)
		disp := &recordingDispatcher{}
		srv.SetDispatcher(disp)
		setIdleSuspendExperiment(t, srv, true)
		srv.mu.Lock()
		srv.config.StalledThreshold = 7 * time.Minute
		srv.mu.Unlock()
		srv.StartNotificationDispatcher()
		defer srv.notificationDispatcher.Stop()

		agent := createSuspendActivityTestAgent(t, s, "stalled-notice-agent-on", string(state.ActivityStalled), string(state.ActivityWorking))
		subscriber := setupSub(t, s, agent, "stalled-on")

		srv.autoSuspendStalledAgents(ctx, []store.Agent{*mustGetAgent(t, s, agent.ID)})

		require.Eventually(t, func() bool {
			return len(disp.getCalls()) >= 1
		}, 2*time.Second, 20*time.Millisecond)

		wantMsg := agent.Slug + " was automatically SUSPENDED (stalled for 7m; any message wakes it)"
		calls := disp.getCalls()
		require.Len(t, calls, 1)
		assert.Equal(t, wantMsg, calls[0].Message)

		notifs, err := s.GetNotifications(ctx, store.SubscriberTypeAgent, subscriber.Slug, false)
		require.NoError(t, err)
		require.Len(t, notifs, 1)
		assert.Equal(t, "SUSPENDED", notifs[0].Status)
		assert.Equal(t, wantMsg, notifs[0].Message)
	})

	t.Run("stalled auto-suspend with idle_suspend experiment off names manual resume", func(t *testing.T) {
		srv, s, _, _ := engineTestServer(t)
		disp := &recordingDispatcher{}
		srv.SetDispatcher(disp)
		setIdleSuspendExperiment(t, srv, false)
		srv.mu.Lock()
		srv.config.StalledThreshold = 7 * time.Minute
		srv.mu.Unlock()
		srv.StartNotificationDispatcher()
		defer srv.notificationDispatcher.Stop()

		agent := createSuspendActivityTestAgent(t, s, "stalled-notice-agent-off", string(state.ActivityStalled), string(state.ActivityWorking))
		subscriber := setupSub(t, s, agent, "stalled-off")

		srv.autoSuspendStalledAgents(ctx, []store.Agent{*mustGetAgent(t, s, agent.ID)})

		require.Eventually(t, func() bool {
			return len(disp.getCalls()) >= 1
		}, 2*time.Second, 20*time.Millisecond)

		wantMsg := agent.Slug + " was automatically SUSPENDED (stalled for 7m; resume with 'scion resume " + agent.Slug + "')"
		calls := disp.getCalls()
		require.Len(t, calls, 1)
		assert.Equal(t, wantMsg, calls[0].Message)

		notifs, err := s.GetNotifications(ctx, store.SubscriberTypeAgent, subscriber.Slug, false)
		require.NoError(t, err)
		require.Len(t, notifs, 1)
		assert.Equal(t, "SUSPENDED", notifs[0].Status)
		assert.Equal(t, wantMsg, notifs[0].Message)
	})

	t.Run("manual suspend keeps existing generic notice", func(t *testing.T) {
		srv, s, _, _ := engineTestServer(t)
		disp := &recordingDispatcher{}
		srv.SetDispatcher(disp)
		srv.StartNotificationDispatcher()
		defer srv.notificationDispatcher.Stop()

		agent := createSuspendActivityTestAgent(t, s, "manual-notice-agent", string(state.ActivityIdle), string(state.ActivityIdle))
		subscriber := setupSub(t, s, agent, "manual")

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/suspend", nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		require.Eventually(t, func() bool {
			return len(disp.getCalls()) >= 1
		}, 2*time.Second, 20*time.Millisecond)

		wantMsg := agent.Slug + " has reached status: SUSPENDED"
		calls := disp.getCalls()
		require.Len(t, calls, 1)
		assert.Equal(t, wantMsg, calls[0].Message)

		notifs, err := s.GetNotifications(ctx, store.SubscriberTypeAgent, subscriber.Slug, false)
		require.NoError(t, err)
		require.Len(t, notifs, 1)
		assert.Equal(t, "SUSPENDED", notifs[0].Status)
		assert.Equal(t, wantMsg, notifs[0].Message)
	})
}

// TestNotificationDispatcher_StaleLaunchErrorNotQuotedAfterSuccessfulStart
// reproduces ptone/scion#9889: a prior launch failure's error text stored on
// agent.Message must be quoted while the agent is in ERROR, must be cleared
// when a subsequent start/launch succeeds, and must NOT be quoted in a later
// IDLE notification.
func TestNotificationDispatcher_StaleLaunchErrorNotQuotedAfterSuccessfulStart(t *testing.T) {
	const launchErr = "agent start refused: the configured metadata protection could not be set up in this container (metadata_protection_unavailable)."

	env := setupNotificationTest(t)
	ctx := context.Background()
	require.NoError(t, env.store.UpdateNotificationSubscriptionTriggers(
		ctx, env.sub.ID, []string{"ERROR", "IDLE"},
	))
	env.nd.Start()
	defer env.nd.Stop()

	// 1. Genuine launch failure: phase=error with launch refusal message.
	//    The ERROR notification must quote the error.
	require.NoError(t, env.store.UpdateAgentStatus(ctx, env.watched.ID, store.AgentStatusUpdate{
		Phase:   string(state.PhaseError),
		Message: launchErr,
	}))
	env.pub.PublishAgentStatus(ctx, mustGetAgent(t, env.store, env.watched.ID))
	require.Eventually(t, func() bool {
		return len(env.dispatcher.getCalls()) == 1
	}, 2*time.Second, 20*time.Millisecond)
	assert.Equal(t, env.watched.Slug+" has reached a state of ERROR: "+launchErr, env.dispatcher.getCalls()[0].Message)

	// 2. Subsequent async start succeeds without a notice message.
	require.NoError(t, env.store.UpdateAgentStatus(ctx, env.watched.ID, store.AgentStatusUpdate{
		Phase:   string(state.PhaseStarting),
		IfPhase: string(state.PhaseError),
	}))
	launchID, err := env.store.BeginStartLaunch(ctx, env.watched.ID, store.LaunchKindStart, 5*time.Minute, store.BeginLaunchOptions{
		PriorPhase: string(state.PhaseError),
	})
	require.NoError(t, err)
	_, updated, err := env.store.ApplyLaunchReport(ctx, env.watched.ID, env.watched.RuntimeBrokerID, store.LaunchReport{
		LaunchID: launchID, InstanceID: "i1", State: store.LaunchReportStateSucceeded,
	})
	require.NoError(t, err)
	require.Equal(t, string(state.PhaseRunning), updated.Phase)

	// 3. Agent later transitions to IDLE without an explicit message.
	//    The IDLE notification must NOT quote the stale launch refusal error.
	reportAndPublishActivity(t, env, string(state.PhaseRunning), string(state.ActivityIdle))
	require.Eventually(t, func() bool {
		return len(env.dispatcher.getCalls()) == 2
	}, 2*time.Second, 20*time.Millisecond)
	assert.Equal(t, env.watched.Slug+" is IDLE", env.dispatcher.getCalls()[1].Message)
	assert.NotContains(t, env.dispatcher.getCalls()[1].Message, "agent start refused")

	// 4. Agent works and goes IDLE with a message -> IDLE notice omits agent.Message
	//    to avoid repeating stale or unrelated status text (ptone/scion#11061).
	time.Sleep(15 * time.Millisecond)
	require.NoError(t, env.store.UpdateAgentStatus(ctx, env.watched.ID, store.AgentStatusUpdate{
		Phase:    string(state.PhaseRunning),
		Activity: string(state.ActivityWorking),
	}))
	require.NoError(t, env.store.UpdateAgentStatus(ctx, env.watched.ID, store.AgentStatusUpdate{
		Phase:    string(state.PhaseRunning),
		Activity: string(state.ActivityIdle),
		Message:  "Between assignments",
	}))
	env.pub.PublishAgentStatus(ctx, mustGetAgent(t, env.store, env.watched.ID))
	require.Eventually(t, func() bool {
		return len(env.dispatcher.getCalls()) == 3
	}, 2*time.Second, 20*time.Millisecond)
	assert.Equal(t, env.watched.Slug+" is IDLE", env.dispatcher.getCalls()[2].Message)
	assert.NotContains(t, env.dispatcher.getCalls()[2].Message, "Between assignments")
}

// Regression test for ptone/scion#10336: an attached shell execution container
// receiving repeated heartbeats (LiveWork.Kind == "attached") and ticking
// Docker ContainerStatus uptime strings ("Up 1 minute" ... "Up About an hour")
// must send exactly one IDLE notification per real idle period.
func TestNotificationDispatcher_AttachedShellHeartbeatAndUptimeTicksDedupeIdle(t *testing.T) {
	ctx := context.Background()
	env := setupNotificationTest(t)

	// Mark the watched agent as a shell execution container.
	watched := mustGetAgent(t, env.store, env.watched.ID)
	watched.AppliedConfig = &store.AgentAppliedConfig{
		HarnessConfig: config.ShellHarnessConfigName,
	}
	require.NoError(t, env.store.UpdateAgent(ctx, watched))

	require.NoError(t, env.store.UpdateNotificationSubscriptionTriggers(
		ctx, env.sub.ID, []string{"IDLE", "COMPLETED"},
	))
	env.nd.Start()
	defer env.nd.Stop()

	// Period 1: shell container becomes ready (running/idle) -> 1st IDLE notification.
	require.NoError(t, env.store.UpdateAgentStatus(ctx, env.watched.ID, store.AgentStatusUpdate{
		Phase:           string(state.PhaseRunning),
		Activity:        string(state.ActivityIdle),
		Message:         "Execution container ready",
		ContainerStatus: "Up 1 second",
	}))
	afterReady := mustGetAgent(t, env.store, env.watched.ID)
	require.NotNil(t, afterReady.ActivitySince)
	initialActivitySince := *afterReady.ActivitySince
	env.pub.PublishAgentStatus(ctx, afterReady)

	require.Eventually(t, func() bool {
		return len(env.dispatcher.getCalls()) == 1
	}, 2*time.Second, 20*time.Millisecond)
	assert.Contains(t, env.dispatcher.getCalls()[0].Message, "IDLE")

	// Simulate many heartbeats with an attached terminal and ticking ContainerStatus
	// uptime strings. Verify:
	//   1. ActivitySince never advances (stays at initialActivitySince).
	//   2. LastAttachedAt is stamped on each attached heartbeat.
	//   3. agentStatusVisiblyChanged returns false for ContainerStatus-only ticks.
	//   4. Even when a status event is explicitly published on the bus, the
	//      NotificationDispatcher deduplicates it and sends no second notification.
	uptimes := []string{"Up 1 minute", "Up 2 minutes", "Up 3 minutes", "Up 59 minutes", "Up About an hour", "Up 2 hours"}
	prev := afterReady
	for _, cs := range uptimes {
		time.Sleep(5 * time.Millisecond)
		require.NoError(t, env.store.UpdateAgentStatus(ctx, env.watched.ID, store.AgentStatusUpdate{
			Heartbeat:       true,
			ContainerStatus: cs,
			LiveWork:        &store.LiveWork{Kind: "attached", SuppressStall: false, Detail: "terminal attached"},
		}))
		cur := mustGetAgent(t, env.store, env.watched.ID)
		require.NotNil(t, cur.ActivitySince)
		assert.True(t, cur.ActivitySince.Equal(initialActivitySince),
			"attached heartbeat must not refresh activity_since (uptime %q)", cs)
		require.NotNil(t, cur.LastAttachedAt, "attached heartbeat must record last_attached_at")
		assert.False(t, agentStatusVisiblyChanged(prev, cur),
			"ContainerStatus uptime tick %q must not be treated as a visible status change", cs)
		// Also publish directly to verify NotificationDispatcher dedupes even if
		// another event (e.g. a non-heartbeat publish) arrives during the same period.
		env.pub.PublishAgentStatus(ctx, cur)
		prev = cur
	}

	time.Sleep(150 * time.Millisecond)
	assert.Len(t, env.dispatcher.getCalls(), 1, "attached shell heartbeats and uptime ticks must not send duplicate IDLE notifications")

	notifs, err := env.store.GetNotifications(ctx, store.SubscriberTypeAgent, env.subscriber.Slug, false)
	require.NoError(t, err)
	assert.Len(t, notifs, 1)

	// Real new period: suspend -> resume -> idle must still notify a second time.
	time.Sleep(15 * time.Millisecond)
	require.NoError(t, env.store.UpdateAgentStatus(ctx, env.watched.ID, store.AgentStatusUpdate{
		Phase: string(state.PhaseSuspended),
	}))
	require.NoError(t, env.store.UpdateAgentStatus(ctx, env.watched.ID, store.AgentStatusUpdate{
		Phase:                 string(state.PhaseRunning),
		ClearTerminalRemnants: true,
	}))
	require.NoError(t, env.store.UpdateAgentStatus(ctx, env.watched.ID, store.AgentStatusUpdate{
		Phase:           string(state.PhaseRunning),
		Activity:        string(state.ActivityIdle),
		Message:         "Execution container ready",
		ContainerStatus: "Up 1 second",
	}))
	resumed := mustGetAgent(t, env.store, env.watched.ID)
	require.NotNil(t, resumed.ActivitySince)
	assert.True(t, resumed.ActivitySince.After(initialActivitySince))
	env.pub.PublishAgentStatus(ctx, resumed)

	require.Eventually(t, func() bool {
		return len(env.dispatcher.getCalls()) == 2
	}, 2*time.Second, 20*time.Millisecond)
}

// Regression test for ptone/scion#11061: a resumed agent whose broker heartbeat
// carries an old detail.message from a prior start refusal must neither have
// its stored Message overwritten by routine heartbeats nor emit any IDLE
// notification containing the stale refusal text.
func TestNotificationDispatcher_ResumedAgentWithOldDetailMessageProducesNoStaleIdleNotice(t *testing.T) {
	const oldRefusal = "agent start refused: stale refusal from two weeks ago"

	srv, s, brokerID, projectID, agentSlug := setupHeartbeatExitCodeTest(t)
	ctx := context.Background()

	// Wire a NotificationDispatcher backed by the same server's store & events.
	watched := getAgentState(t, s, agentSlug, projectID)
	subscriber := &store.Agent{
		ID:              api.NewUUID(),
		Slug:            "parent-sub",
		Name:            "parent-sub",
		ProjectID:       projectID,
		RuntimeBrokerID: brokerID,
		Phase:           string(state.PhaseRunning),
		Activity:        string(state.ActivityWorking),
	}
	require.NoError(t, s.CreateAgent(ctx, subscriber))

	sub := &store.NotificationSubscription{
		ID:                api.NewUUID(),
		Scope:             store.SubscriptionScopeAgent,
		AgentID:           watched.ID,
		ProjectID:         projectID,
		SubscriberType:    store.SubscriberTypeAgent,
		SubscriberID:      subscriber.Slug,
		TriggerActivities: []string{"IDLE"},
		CreatedAt:         time.Now().Add(-time.Minute),
		CreatedBy:         subscriber.Slug,
	}
	require.NoError(t, s.CreateNotificationSubscription(ctx, sub))

	pub := NewChannelEventPublisher()
	t.Cleanup(pub.Close)
	srv.SetEventPublisher(pub)
	dispatcher := &recordingDispatcher{}
	srv.SetDispatcher(dispatcher)
	srv.StartNotificationDispatcher()

	// 1. Agent resumed cleanly and reached running/idle with "Harness ready".
	require.NoError(t, s.UpdateAgentStatus(ctx, watched.ID, store.AgentStatusUpdate{
		Phase:                 string(state.PhaseRunning),
		Activity:              string(state.ActivityIdle),
		Message:               "Harness ready",
		ClearTerminalRemnants: true,
	}))
	srv.events.PublishAgentStatus(ctx, getAgentState(t, s, agentSlug, projectID))

	require.Eventually(t, func() bool {
		return len(dispatcher.getCalls()) == 1
	}, 2*time.Second, 20*time.Millisecond)
	assert.Equal(t, agentSlug+" is IDLE", dispatcher.getCalls()[0].Message)
	assert.NotContains(t, dispatcher.getCalls()[0].Message, oldRefusal)

	// 2. A routine broker heartbeat arrives carrying the stale detail.message
	//    from an older agent-info.json on disk.
	code := sendHeartbeat(t, srv, brokerID, projectID, brokerAgentHeartbeat{
		Slug:            agentSlug,
		Phase:           string(state.PhaseRunning),
		Activity:        string(state.ActivityIdle),
		ContainerStatus: "Up 30 seconds",
		Message:         oldRefusal,
	})
	require.Equal(t, http.StatusOK, code)

	// Stored message must NOT be overwritten with the stale refusal.
	afterHB := getAgentState(t, s, agentSlug, projectID)
	assert.Equal(t, "Harness ready", afterHB.Message)
	assert.NotContains(t, afterHB.Message, oldRefusal)

	// No second IDLE notification should be emitted by the heartbeat.
	time.Sleep(150 * time.Millisecond)
	assert.Len(t, dispatcher.getCalls(), 1)

	// 3. Even if another IDLE period later occurs while some message is stored,
	//    the IDLE notice never quotes the old refusal or unrelated message.
	time.Sleep(15 * time.Millisecond)
	require.NoError(t, s.UpdateAgentStatus(ctx, watched.ID, store.AgentStatusUpdate{
		Phase:    string(state.PhaseRunning),
		Activity: string(state.ActivityWorking),
	}))
	require.NoError(t, s.UpdateAgentStatus(ctx, watched.ID, store.AgentStatusUpdate{
		Phase:    string(state.PhaseRunning),
		Activity: string(state.ActivityIdle),
	}))
	srv.events.PublishAgentStatus(ctx, getAgentState(t, s, agentSlug, projectID))

	require.Eventually(t, func() bool {
		return len(dispatcher.getCalls()) == 2
	}, 2*time.Second, 20*time.Millisecond)
	for i, call := range dispatcher.getCalls() {
		assert.Equal(t, agentSlug+" is IDLE", call.Message, "notification %d", i)
		assert.NotContains(t, call.Message, oldRefusal, "notification %d", i)
	}
}

func TestNotificationDispatcher_IdleSuppressedWhileWakeClaimActive(t *testing.T) {
	env := setupNotificationTest(t)
	ctx := context.Background()
	require.NoError(t, env.store.UpdateNotificationSubscriptionTriggers(ctx, env.sub.ID, []string{"IDLE"}))
	env.nd.Start()
	defer env.nd.Stop()

	claim, err := env.store.ClaimAgentStart(ctx, env.watched.ID, "hub-test", store.StartClaimWake, "broker-1", time.Minute)
	require.NoError(t, err)

	// Harness reports running/idle ("Harness started") while the wake claim is still live.
	require.NoError(t, env.store.UpdateAgentStatus(ctx, env.watched.ID, store.AgentStatusUpdate{
		Phase:    string(state.PhaseRunning),
		Activity: string(state.ActivityIdle),
		Message:  "Harness started",
	}))
	env.pub.PublishAgentStatus(ctx, mustGetAgent(t, env.store, env.watched.ID))
	flushNotificationDispatcher(t, env)

	assert.Empty(t, watchedAgentCalls(env), "IDLE notice must be suppressed while a wake start claim is active")
	lastNotif, err := env.store.GetLastNotification(ctx, env.sub.ID, env.watched.ID)
	require.NoError(t, err)
	assert.Nil(t, lastNotif)

	// Release wake claim, do work, and later go idle -> genuine IDLE notice fires.
	released, err := env.store.ReleaseAgentStart(ctx, env.watched.ID, claim.ID, "hub-test")
	require.NoError(t, err)
	require.True(t, released)

	reportAndPublishActivity(t, env, string(state.PhaseRunning), string(state.ActivityWorking))
	reportAndPublishActivity(t, env, string(state.PhaseRunning), string(state.ActivityIdle))
	waitWatchedCalls(t, env, 1)
	assert.Equal(t, "watched-agent is IDLE", watchedAgentCalls(env)[0].Message)
}

func TestNotificationDispatcher_IdleSuppressedWhileAutoWakeInFlight(t *testing.T) {
	env := setupNotificationTest(t)
	ctx := context.Background()
	require.NoError(t, env.store.UpdateNotificationSubscriptionTriggers(ctx, env.sub.ID, []string{"IDLE"}))

	var autoWakeActive atomic.Bool
	autoWakeActive.Store(true)
	env.nd.hasActiveAutoWakeFn = func(agentID string) bool {
		return agentID == env.watched.ID && autoWakeActive.Load()
	}
	env.nd.Start()
	defer env.nd.Stop()

	reportAndPublishActivity(t, env, string(state.PhaseRunning), string(state.ActivityIdle))
	flushNotificationDispatcher(t, env)
	assert.Empty(t, watchedAgentCalls(env), "IDLE notice must be suppressed while an auto-wake run is in flight")

	autoWakeActive.Store(false)
	reportAndPublishActivity(t, env, string(state.PhaseRunning), string(state.ActivityWorking))
	reportAndPublishActivity(t, env, string(state.PhaseRunning), string(state.ActivityIdle))
	waitWatchedCalls(t, env, 1)
	assert.Equal(t, "watched-agent is IDLE", watchedAgentCalls(env)[0].Message)
}

func TestNotificationDispatcher_IdleSuppressedWhileHeldWakeMessageActive(t *testing.T) {
	env := setupNotificationTest(t)
	ctx := context.Background()
	require.NoError(t, env.store.UpdateNotificationSubscriptionTriggers(ctx, env.sub.ID, []string{"IDLE"}))
	env.nd.Start()
	defer env.nd.Stop()

	// Persist a waking message and place it under a hold_kind=ready delivery hold.
	msg := &store.Message{
		ID:            api.NewUUID(),
		ProjectID:     env.project.ID,
		Sender:        "agent:" + env.subscriber.Slug,
		SenderID:      env.subscriber.ID,
		Recipient:     "agent:" + env.watched.Slug,
		RecipientID:   env.watched.ID,
		Msg:           "wake assignment",
		Type:          "instruction",
		AgentID:       env.watched.ID,
		DispatchState: store.MessageDispatchDispatched,
		CreatedAt:     time.Now(),
	}
	require.NoError(t, env.store.CreateMessage(ctx, msg))
	held, err := env.store.HoldMessageAwaitingSession(ctx, store.HoldMessageParams{
		MessageID: msg.ID,
		AgentID:   env.watched.ID,
		HoldTTL:   5 * time.Minute,
		MaxHeld:   10,
		HoldKind:  store.MessageHoldKindReady,
	})
	require.NoError(t, err)
	require.True(t, held)

	reportAndPublishActivity(t, env, string(state.PhaseRunning), string(state.ActivityIdle))
	flushNotificationDispatcher(t, env)
	assert.Empty(t, watchedAgentCalls(env), "IDLE notice must be suppressed while a held wake message is active")

	// Clear the hold, transition through working, then go idle -> genuine IDLE notice fires.
	expired, err := env.store.ExpireHeldMessagesForAgent(ctx, env.watched.ID, "cleared-in-test")
	require.NoError(t, err)
	require.Len(t, expired, 1)

	reportAndPublishActivity(t, env, string(state.PhaseRunning), string(state.ActivityWorking))
	reportAndPublishActivity(t, env, string(state.PhaseRunning), string(state.ActivityIdle))
	waitWatchedCalls(t, env, 1)
}

func TestNotificationDispatcher_IdleSuppressedForPendingOrDeliveringMessage(t *testing.T) {
	for _, dispatchState := range []string{store.MessageDispatchPending, store.MessageDispatchDelivering} {
		t.Run(dispatchState, func(t *testing.T) {
			env := setupNotificationTest(t)
			ctx := context.Background()
			require.NoError(t, env.store.UpdateNotificationSubscriptionTriggers(ctx, env.sub.ID, []string{"IDLE"}))
			env.nd.Start()
			defer env.nd.Stop()

			msg := &store.Message{
				ID:            api.NewUUID(),
				ProjectID:     env.project.ID,
				Sender:        "agent:" + env.subscriber.Slug,
				SenderID:      env.subscriber.ID,
				Recipient:     "agent:" + env.watched.Slug,
				RecipientID:   env.watched.ID,
				Msg:           "pending assignment",
				Type:          "instruction",
				AgentID:       env.watched.ID,
				DispatchState: dispatchState,
				CreatedAt:     time.Now(),
			}
			require.NoError(t, env.store.CreateMessage(ctx, msg))

			reportAndPublishActivity(t, env, string(state.PhaseRunning), string(state.ActivityIdle))
			flushNotificationDispatcher(t, env)
			assert.Empty(t, watchedAgentCalls(env), "IDLE notice must be suppressed while a message is %s", dispatchState)
		})
	}
}

func TestNotificationDispatcher_IdleSuppressedAfterMessageDeliveredSinceIdle(t *testing.T) {
	t.Run("last_delivery_at_since_idle", func(t *testing.T) {
		env := setupNotificationTest(t)
		ctx := context.Background()
		require.NoError(t, env.store.UpdateNotificationSubscriptionTriggers(ctx, env.sub.ID, []string{"IDLE"}))
		env.nd.Start()
		defer env.nd.Stop()

		// Agent enters idle, then receives a delivery before the stale IDLE event is processed.
		require.NoError(t, env.store.UpdateAgentStatus(ctx, env.watched.ID, store.AgentStatusUpdate{
			Phase:    string(state.PhaseRunning),
			Activity: string(state.ActivityIdle),
		}))
		time.Sleep(15 * time.Millisecond)
		updated, claimActive, err := env.store.MarkAgentDelivery(ctx, env.watched.ID)
		require.NoError(t, err)
		require.False(t, claimActive)
		require.NotNil(t, updated.LastDeliveryAt)

		env.pub.PublishAgentStatus(ctx, updated)
		flushNotificationDispatcher(t, env)
		assert.Empty(t, watchedAgentCalls(env), "IDLE notice must be suppressed when LastDeliveryAt >= ActivitySince")

		// After the agent works on the message and enters a new idle period, IDLE notifies.
		time.Sleep(15 * time.Millisecond)
		reportAndPublishActivity(t, env, string(state.PhaseRunning), string(state.ActivityWorking))
		reportAndPublishActivity(t, env, string(state.PhaseRunning), string(state.ActivityIdle))
		waitWatchedCalls(t, env, 1)
	})

	t.Run("dispatched_message_since_idle_without_last_delivery_at", func(t *testing.T) {
		env := setupNotificationTest(t)
		ctx := context.Background()
		require.NoError(t, env.store.UpdateNotificationSubscriptionTriggers(ctx, env.sub.ID, []string{"IDLE"}))
		env.nd.Start()
		defer env.nd.Stop()

		require.NoError(t, env.store.UpdateAgentStatus(ctx, env.watched.ID, store.AgentStatusUpdate{
			Phase:    string(state.PhaseRunning),
			Activity: string(state.ActivityIdle),
		}))
		time.Sleep(15 * time.Millisecond)

		// Creator sends a message (LastDeliveryAt not stamped, e.g. idle_suspend off).
		now := time.Now()
		msg := &store.Message{
			ID:            api.NewUUID(),
			ProjectID:     env.project.ID,
			Sender:        "agent:" + env.subscriber.Slug,
			SenderID:      env.subscriber.ID,
			Recipient:     "agent:" + env.watched.Slug,
			RecipientID:   env.watched.ID,
			Msg:           "follow-up assignment",
			Type:          "instruction",
			AgentID:       env.watched.ID,
			DispatchState: store.MessageDispatchDispatched,
			DispatchedAt:  &now,
			CreatedAt:     now,
		}
		require.NoError(t, env.store.CreateMessage(ctx, msg))

		env.pub.PublishAgentStatus(ctx, mustGetAgent(t, env.store, env.watched.ID))
		flushNotificationDispatcher(t, env)
		assert.Empty(t, watchedAgentCalls(env), "IDLE notice must be suppressed when a message was dispatched since idle began")

		// After the agent works on the message and enters a new idle period, IDLE notifies.
		time.Sleep(15 * time.Millisecond)
		reportAndPublishActivity(t, env, string(state.PhaseRunning), string(state.ActivityWorking))
		reportAndPublishActivity(t, env, string(state.PhaseRunning), string(state.ActivityIdle))
		waitWatchedCalls(t, env, 1)
	})
}

func TestNotificationDispatcher_StaleIdleEventSuppressedWhenAgentAlreadyWorking(t *testing.T) {
	env := setupNotificationTest(t)
	ctx := context.Background()
	require.NoError(t, env.store.UpdateNotificationSubscriptionTriggers(ctx, env.sub.ID, []string{"IDLE"}))
	env.nd.Start()
	defer env.nd.Stop()

	require.NoError(t, env.store.UpdateAgentStatus(ctx, env.watched.ID, store.AgentStatusUpdate{
		Phase:    string(state.PhaseRunning),
		Activity: string(state.ActivityIdle),
	}))
	staleIdle := mustGetAgent(t, env.store, env.watched.ID)

	// Agent has already moved to working before the queued IDLE event is handled.
	require.NoError(t, env.store.UpdateAgentStatus(ctx, env.watched.ID, store.AgentStatusUpdate{
		Phase:    string(state.PhaseRunning),
		Activity: string(state.ActivityWorking),
	}))

	env.pub.PublishAgentStatus(ctx, staleIdle)
	flushNotificationDispatcher(t, env)
	assert.Empty(t, watchedAgentCalls(env), "stale IDLE event must be suppressed when stored agent is already working")
}

func TestNotificationDispatcher_DeduplicatesIdenticalStateChangeNotices(t *testing.T) {
	t.Run("same_second_wake_flap_initializing_to_idle_deduped", func(t *testing.T) {
		env := setupNotificationTest(t)
		ctx := context.Background()
		require.NoError(t, env.store.UpdateNotificationSubscriptionTriggers(ctx, env.sub.ID, []string{"IDLE"}))
		env.nd.Start()
		defer env.nd.Stop()

		// Align near the start of a wall-clock second so both idle events share the same RFC3339 timestamp.
		if rem := time.Second - time.Duration(time.Now().Nanosecond()); rem < 400*time.Millisecond {
			time.Sleep(rem + 10*time.Millisecond)
		}

		// First IDLE notice fires.
		reportAndPublishActivity(t, env, string(state.PhaseRunning), string(state.ActivityIdle))
		waitWatchedCalls(t, env, 1)

		// Rapid wake flap through initializing back to idle within the same second -> deduplicated.
		reportAndPublishActivity(t, env, string(state.PhaseRunning), string(state.ActivityInitializing))
		reportAndPublishActivity(t, env, string(state.PhaseRunning), string(state.ActivityIdle))
		flushNotificationDispatcher(t, env)
		assert.Len(t, watchedAgentCalls(env), 1, "rapid initializing -> idle flap within the same second must be deduplicated")

		// Real work transition followed by idle -> notifies again.
		reportAndPublishActivity(t, env, string(state.PhaseRunning), string(state.ActivityWorking))
		reportAndPublishActivity(t, env, string(state.PhaseRunning), string(state.ActivityIdle))
		waitWatchedCalls(t, env, 2)
	})

	t.Run("overlapping_subscriptions_same_activity_since_deduped", func(t *testing.T) {
		env := setupNotificationTest(t)
		ctx := context.Background()
		require.NoError(t, env.store.UpdateNotificationSubscriptionTriggers(ctx, env.sub.ID, []string{"IDLE"}))
		env.nd.Start()
		defer env.nd.Stop()

		reportAndPublishActivity(t, env, string(state.PhaseRunning), string(state.ActivityIdle))
		waitWatchedCalls(t, env, 1)

		// Add a second overlapping project-scoped subscription for the same subscriber with no prior notification.
		projSub := &store.NotificationSubscription{
			ID:                api.NewUUID(),
			Scope:             store.SubscriptionScopeProject,
			ProjectID:         env.project.ID,
			SubscriberType:    store.SubscriberTypeAgent,
			SubscriberID:      env.subscriber.Slug,
			TriggerActivities: []string{"IDLE"},
			CreatedAt:         time.Now().Add(-time.Minute),
			CreatedBy:         env.subscriber.Slug,
		}
		require.NoError(t, env.store.CreateNotificationSubscription(ctx, projSub))
		// Remove the agent-scoped sub so the project-scoped sub is evaluated on the re-report.
		require.NoError(t, env.store.DeleteNotificationSubscription(ctx, env.sub.ID))

		env.pub.PublishAgentStatus(ctx, mustGetAgent(t, env.store, env.watched.ID))
		flushNotificationDispatcher(t, env)
		assert.Len(t, watchedAgentCalls(env), 1, "re-reporting the same ActivitySince on another subscription for the same subscriber must be deduplicated")
	})

	t.Run("multi_subscriber_same_second_wake_flap_deduped", func(t *testing.T) {
		env := setupNotificationTest(t)
		ctx := context.Background()
		require.NoError(t, env.store.UpdateNotificationSubscriptionTriggers(ctx, env.sub.ID, []string{"IDLE"}))
		env.nd.Start()
		defer env.nd.Stop()

		// Align near the start of a wall-clock second so both idle events share the same RFC3339 timestamp.
		if rem := time.Second - time.Duration(time.Now().Nanosecond()); rem < 400*time.Millisecond {
			time.Sleep(rem + 10*time.Millisecond)
		}

		// First IDLE notice fires to subscriber A.
		reportAndPublishActivity(t, env, string(state.PhaseRunning), string(state.ActivityIdle))
		waitWatchedCalls(t, env, 1)

		// Add a second distinct subscriber B with no prior notice; place it on
		// an agent-scoped subscription alongside subscriber A.
		subB := &store.Agent{
			ID:              api.NewUUID(),
			Slug:            "subscriber-b",
			Name:            "Subscriber B",
			ProjectID:       env.project.ID,
			RuntimeBrokerID: env.watched.RuntimeBrokerID,
			Phase:           string(state.PhaseRunning),
			Activity:        string(state.ActivityWorking),
		}
		require.NoError(t, env.store.CreateAgent(ctx, subB))
		require.NoError(t, env.store.CreateNotificationSubscription(ctx, &store.NotificationSubscription{
			ID:                api.NewUUID(),
			Scope:             store.SubscriptionScopeAgent,
			AgentID:           env.watched.ID,
			ProjectID:         env.project.ID,
			SubscriberType:    store.SubscriberTypeAgent,
			SubscriberID:      subB.Slug,
			TriggerActivities: []string{"IDLE"},
			CreatedAt:         time.Now().Add(-2 * time.Minute),
			CreatedBy:         subB.Slug,
		}))

		// Rapid wake flap through initializing back to idle within the same second.
		// Subscriber B gets its first IDLE notice, while subscriber A's duplicate
		// same-second notice must still be deduplicated even if B claims first.
		reportAndPublishActivity(t, env, string(state.PhaseRunning), string(state.ActivityInitializing))
		reportAndPublishActivity(t, env, string(state.PhaseRunning), string(state.ActivityIdle))
		flushNotificationDispatcher(t, env)

		var callsA, callsB int
		for _, c := range watchedAgentCalls(env) {
			if c.Agent == nil {
				continue
			}
			switch c.Agent.ID {
			case env.subscriber.ID:
				callsA++
			case subB.ID:
				callsB++
			}
		}
		assert.Equal(t, 1, callsA, "subscriber A must not receive a duplicate same-second IDLE notice after wake flap")
		assert.Equal(t, 1, callsB, "subscriber B must receive its initial IDLE notice")
	})
}

type syncWakeIdleTestDispatcher struct {
	recordingDispatcher
	onStart func()
}

func (d *syncWakeIdleTestDispatcher) DispatchAgentStart(_ context.Context, _ *store.Agent, _ string, _ bool) error {
	if d.onStart != nil {
		d.onStart()
	}
	return nil
}

// TestNotificationDispatcher_SyncWakeWithMessage_SuppressesStaleIdleNotice
// verifies that synchronous wake-with-message flows (explicit --wake DM and
// sync auto-wake DM) do not emit a stale IDLE "Harness started" notification
// in the window after StartClaimWake is released and wake_dm.go publishes
// running/idle, before the waking store.Message is persisted and dispatched
// (ptone/scion#11238).
func TestNotificationDispatcher_SyncWakeWithMessage_SuppressesStaleIdleNotice(t *testing.T) {
	tests := []struct {
		name           string
		explicitWake   bool
		hubIdleSuspend bool
	}{
		{
			name:         "explicit_wake_dm",
			explicitWake: true,
		},
		{
			name:           "sync_auto_wake_dm",
			explicitWake:   false,
			hubIdleSuspend: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv, s, sender, target := createWakeDMFixtures(t, string(state.PhaseSuspended))
			ctx := context.Background()

			if tc.hubIdleSuspend {
				setIdleSuspendExperiment(t, srv, true)
				require.NoError(t, s.UpdateAgentStatus(ctx, target.ID, store.AgentStatusUpdate{
					Phase:         string(state.PhaseSuspended),
					SuspendReason: string(state.SuspendReasonIdle),
				}))
				target = mustGetAgent(t, s, target.ID)
			}

			sub := &store.NotificationSubscription{
				ID:                api.NewUUID(),
				Scope:             store.SubscriptionScopeAgent,
				AgentID:           target.ID,
				ProjectID:         target.ProjectID,
				SubscriberType:    store.SubscriberTypeAgent,
				SubscriberID:      sender.Slug,
				TriggerActivities: []string{"IDLE"},
				CreatedAt:         time.Now().Add(-time.Minute),
				CreatedBy:         sender.Slug,
			}
			require.NoError(t, s.CreateNotificationSubscription(ctx, sub))

			pub := NewChannelEventPublisher()
			t.Cleanup(pub.Close)
			srv.SetEventPublisher(pub)

			disp := &syncWakeIdleTestDispatcher{}
			disp.onStart = func() {
				// Resumed harness reports running/idle ("Harness started")
				// during waitForAgentReady so wake completes on the happy path.
				_ = s.UpdateAgentStatus(ctx, target.ID, store.AgentStatusUpdate{
					Phase:    string(state.PhaseRunning),
					Activity: string(state.ActivityIdle),
					Message:  "Harness started",
				})
				if updated, err := s.GetAgent(ctx, target.ID); err == nil {
					srv.events.PublishAgentStatus(ctx, updated)
				}
			}
			srv.SetDispatcher(disp)
			srv.StartNotificationDispatcher()

			senderNotifCalls := func() []dispatchCall {
				var out []dispatchCall
				for _, c := range disp.getCalls() {
					if c.Agent != nil && c.Agent.ID == sender.ID {
						out = append(out, c)
					}
				}
				return out
			}
			targetMsgCalls := func() []dispatchCall {
				var out []dispatchCall
				for _, c := range disp.getCalls() {
					if c.Agent != nil && c.Agent.ID == target.ID {
						out = append(out, c)
					}
				}
				return out
			}

			onAdmittedRan := false
			res, dmErr := srv.ExecuteAgentDM(ctx, &AgentDMInput{
				SenderAgent:    sender,
				TargetAgent:    target,
				Msg:            "please investigate issue 11238",
				Type:           messages.TypeInstruction,
				Wake:           tc.explicitWake,
				ProjectID:      sender.ProjectID,
				SenderIdentity: wakeDMSenderIdentity(sender, ScopeProjectRead, ScopeAgentLifecycle),
				OnAdmitted: func() {
					onAdmittedRan = true
					// At this exact point, wakeAgentForDMAuthorized / wakeOrAwaitStart
					// has returned: StartClaimWake is already released and wake_dm.go
					// has called publishAgentStatusFresh, while CreateMessage has NOT
					// run yet.
					reloaded := mustGetAgent(t, s, target.ID)
					assert.Equal(t, string(state.PhaseRunning), reloaded.Phase)
					assert.Equal(t, string(state.ActivityIdle), reloaded.Activity)
					assert.Nil(t, store.HeldClaimFromAgent(reloaded), "StartClaimWake must already be released")
					msgs, err := s.ListMessages(ctx, store.MessageFilter{RecipientID: target.ID}, store.ListOptions{Limit: 10})
					require.NoError(t, err)
					assert.Empty(t, msgs.Items, "waking message must not be persisted yet")
					assert.True(t, srv.hasActiveAutoWake(target.ID), "synchronous wake delivery guard must remain active")

					// Give NotificationDispatcher time to drain the post-claim
					// running/idle event inside this exact pre-CreateMessage window.
					time.Sleep(100 * time.Millisecond)
					assert.Empty(t, senderNotifCalls(), "stale IDLE notice must be suppressed between claim release and message persist")
				},
			})
			require.Nil(t, dmErr)
			require.NotNil(t, res)
			require.True(t, onAdmittedRan)
			assert.False(t, srv.hasActiveAutoWake(target.ID), "synchronous wake delivery guard must be released after ExecuteAgentDM returns")
			require.Len(t, targetMsgCalls(), 1, "waking message must be delivered to target")

			// Even after ExecuteAgentDM returns and releases the in-process guard,
			// no stale IDLE notification should have been emitted.
			time.Sleep(100 * time.Millisecond)
			assert.Empty(t, senderNotifCalls(), "no stale IDLE notification may fire during wake-with-message handoff")
			lastNotif, err := s.GetLastNotification(ctx, sub.ID, target.ID)
			require.NoError(t, err)
			assert.Nil(t, lastNotif)

			// Once the target works on the waking message and later enters a new
			// idle period, the genuine IDLE notification must fire.
			time.Sleep(15 * time.Millisecond)
			require.NoError(t, s.UpdateAgentStatus(ctx, target.ID, store.AgentStatusUpdate{
				Phase:    string(state.PhaseRunning),
				Activity: string(state.ActivityWorking),
			}))
			srv.events.PublishAgentStatus(ctx, mustGetAgent(t, s, target.ID))

			time.Sleep(15 * time.Millisecond)
			require.NoError(t, s.UpdateAgentStatus(ctx, target.ID, store.AgentStatusUpdate{
				Phase:    string(state.PhaseRunning),
				Activity: string(state.ActivityIdle),
			}))
			srv.events.PublishAgentStatus(ctx, mustGetAgent(t, s, target.ID))

			require.Eventually(t, func() bool {
				return len(senderNotifCalls()) == 1
			}, 2*time.Second, 20*time.Millisecond)
			assert.Equal(t, target.Slug+" is IDLE", senderNotifCalls()[0].Message)
		})
	}
}

func TestNotificationDispatcher_ClaimStateChangeNotice_RateLimitsCleanup(t *testing.T) {
	nd := &NotificationDispatcher{
		recentNotices: make(map[dispatchedNoticeKey]dispatchedNoticeRecord, 1030),
	}
	base := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)

	// Populate >1024 entries: 1025 fresh entries and 1 expired entry (>1h old).
	expiredKey := dispatchedNoticeKey{
		subscriberType: store.SubscriberTypeAgent,
		subscriberID:   "sub-1",
		agentID:        "expired-0",
		status:         "IDLE",
	}
	nd.recentNotices[expiredKey] = dispatchedNoticeRecord{
		message:      "expired-0 is IDLE",
		dispatchedAt: base.Add(-2 * time.Hour),
	}
	for i := 0; i < 1025; i++ {
		k := dispatchedNoticeKey{
			subscriberType: store.SubscriberTypeAgent,
			subscriberID:   "sub-1",
			agentID:        fmt.Sprintf("fresh-%d", i),
			status:         "IDLE",
		}
		nd.recentNotices[k] = dispatchedNoticeRecord{
			message:      fmt.Sprintf("fresh-%d is IDLE", i),
			dispatchedAt: base.Add(-5 * time.Minute),
		}
	}

	sub := &store.NotificationSubscription{
		SubscriberType: store.SubscriberTypeAgent,
		SubscriberID:   "sub-1",
	}

	// First claim triggers cleanup because lastCleanupAt is zero and len > 1024.
	ok := nd.claimStateChangeNotice(
		sub,
		AgentStatusEvent{AgentID: "new-1", Phase: string(state.PhaseRunning), Activity: string(state.ActivityIdle)},
		nil,
		"new-1 is IDLE",
		base,
	)
	require.True(t, ok)
	assert.Equal(t, base, nd.lastCleanupAt)
	_, expiredStillPresent := nd.recentNotices[expiredKey]
	assert.False(t, expiredStillPresent, "expired entry should be evicted on first cleanup")

	// Inject another expired entry while len > 1024; a claim 30s later must not re-scan.
	expiredKey2 := dispatchedNoticeKey{
		subscriberType: store.SubscriberTypeAgent,
		subscriberID:   "sub-1",
		agentID:        "expired-2",
		status:         "IDLE",
	}
	nd.recentNotices[expiredKey2] = dispatchedNoticeRecord{
		message:      "expired-2 is IDLE",
		dispatchedAt: base.Add(-2 * time.Hour),
	}

	t30s := base.Add(30 * time.Second)
	ok = nd.claimStateChangeNotice(
		sub,
		AgentStatusEvent{AgentID: "new-2", Phase: string(state.PhaseRunning), Activity: string(state.ActivityIdle)},
		nil,
		"new-2 is IDLE",
		t30s,
	)
	require.True(t, ok)
	assert.Equal(t, base, nd.lastCleanupAt, "cleanup must be rate-limited within 1 minute")
	_, expired2StillPresent := nd.recentNotices[expiredKey2]
	assert.True(t, expired2StillPresent, "rate-limited claim must skip map scan")

	// Once >= 1 minute has elapsed, cleanup runs again and evicts expiredKey2.
	t61s := base.Add(61 * time.Second)
	ok = nd.claimStateChangeNotice(
		sub,
		AgentStatusEvent{AgentID: "new-3", Phase: string(state.PhaseRunning), Activity: string(state.ActivityIdle)},
		nil,
		"new-3 is IDLE",
		t61s,
	)
	require.True(t, ok)
	assert.Equal(t, t61s, nd.lastCleanupAt)
	_, expired2StillPresent = nd.recentNotices[expiredKey2]
	assert.False(t, expired2StillPresent, "expired entry should be evicted after cleanup interval elapses")
}

// TestNotificationDispatcher_SyncWakeWithMessage_EmitsResumedNotice verifies
// that waking a suspended agent with an inbound DM emits a distinct RESUMED
// notification explaining why the agent resumed instead of a bare "Harness
// started" or stale IDLE notice (ptone/scion#11244).
func TestNotificationDispatcher_SyncWakeWithMessage_EmitsResumedNotice(t *testing.T) {
	tests := []struct {
		name           string
		explicitWake   bool
		hubIdleSuspend bool
	}{
		{
			name:           "sync_auto_wake_dm_idle_suspended",
			explicitWake:   false,
			hubIdleSuspend: true,
		},
		{
			name:         "explicit_wake_dm",
			explicitWake: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv, s, sender, target := createWakeDMFixtures(t, string(state.PhaseSuspended))
			ctx := context.Background()

			if tc.hubIdleSuspend {
				setIdleSuspendExperiment(t, srv, true)
				require.NoError(t, s.UpdateAgentStatus(ctx, target.ID, store.AgentStatusUpdate{
					Phase:         string(state.PhaseSuspended),
					SuspendReason: string(state.SuspendReasonIdle),
				}))
				target = mustGetAgent(t, s, target.ID)
			}

			defaultSub := newNotifySubscription(target.ProjectID, store.SubscriberTypeAgent, sender.Slug, sender.Slug)
			require.NotNil(t, defaultSub)
			defaultSub.AgentID = target.ID
			defaultSub.TriggerActivities = append(defaultSub.TriggerActivities, "IDLE", NotificationStatusResumed)
			defaultSub.CreatedAt = time.Now().Add(-time.Minute)
			require.NoError(t, s.CreateNotificationSubscription(ctx, defaultSub))

			pub := NewChannelEventPublisher()
			t.Cleanup(pub.Close)
			srv.SetEventPublisher(pub)

			disp := &syncWakeIdleTestDispatcher{}
			disp.onStart = func() {
				_ = s.UpdateAgentStatus(ctx, target.ID, store.AgentStatusUpdate{
					Phase:    string(state.PhaseRunning),
					Activity: string(state.ActivityIdle),
					Message:  "Harness started",
				})
				if updated, err := s.GetAgent(ctx, target.ID); err == nil {
					srv.events.PublishAgentStatus(ctx, updated)
				}
			}
			srv.SetDispatcher(disp)
			srv.StartNotificationDispatcher()

			senderNotifCalls := func() []dispatchCall {
				var out []dispatchCall
				for _, c := range disp.getCalls() {
					if c.Agent != nil && c.Agent.ID == sender.ID {
						out = append(out, c)
					}
				}
				return out
			}

			res, dmErr := srv.ExecuteAgentDM(ctx, &AgentDMInput{
				SenderAgent:    sender,
				TargetAgent:    target,
				Msg:            "please investigate issue 11244",
				Type:           messages.TypeInstruction,
				Wake:           tc.explicitWake,
				ProjectID:      sender.ProjectID,
				SenderIdentity: wakeDMSenderIdentity(sender, ScopeProjectRead, ScopeAgentLifecycle),
			})
			require.Nil(t, dmErr)
			require.NotNil(t, res)

			require.Eventually(t, func() bool {
				return len(senderNotifCalls()) == 1
			}, 2*time.Second, 20*time.Millisecond)
			time.Sleep(100 * time.Millisecond)
			calls := senderNotifCalls()
			require.Len(t, calls, 1, "expected exactly one RESUMED notice and no stale IDLE notice")
			wantMsg := target.Slug + " RESUMED to handle a message from agent:" + sender.Slug
			assert.Equal(t, wantMsg, calls[0].Message)
			assert.NotContains(t, calls[0].Message, "Harness started")
			require.NotNil(t, calls[0].StructuredMessage)
			assert.Equal(t, NotificationStatusResumed, calls[0].StructuredMessage.Status)

			notifs, err := s.GetNotifications(ctx, store.SubscriberTypeAgent, sender.Slug, false)
			require.NoError(t, err)
			require.Len(t, notifs, 1)
			assert.Equal(t, NotificationStatusResumed, notifs[0].Status)
			assert.Equal(t, wantMsg, notifs[0].Message)

			// Once the target works and later becomes genuinely idle, IDLE still fires.
			time.Sleep(15 * time.Millisecond)
			require.NoError(t, s.UpdateAgentStatus(ctx, target.ID, store.AgentStatusUpdate{
				Phase:    string(state.PhaseRunning),
				Activity: string(state.ActivityWorking),
			}))
			srv.events.PublishAgentStatus(ctx, mustGetAgent(t, s, target.ID))

			time.Sleep(15 * time.Millisecond)
			require.NoError(t, s.UpdateAgentStatus(ctx, target.ID, store.AgentStatusUpdate{
				Phase:    string(state.PhaseRunning),
				Activity: string(state.ActivityIdle),
			}))
			srv.events.PublishAgentStatus(ctx, mustGetAgent(t, s, target.ID))

			require.Eventually(t, func() bool {
				return len(senderNotifCalls()) == 2
			}, 2*time.Second, 20*time.Millisecond)
			assert.Equal(t, target.Slug+" is IDLE", senderNotifCalls()[1].Message)
		})
	}
}

func TestNotificationDispatcher_DispatchResumed_CauseAndRepeatedResume(t *testing.T) {
	env := setupNotificationTest(t)
	ctx := context.Background()
	require.NoError(t, env.store.UpdateNotificationSubscriptionTriggers(ctx, env.sub.ID, []string{NotificationStatusResumed}))

	// Overlapping project-scoped subscription for the same subscriber must deduplicate.
	require.NoError(t, env.store.CreateNotificationSubscription(ctx, &store.NotificationSubscription{
		ID:                api.NewUUID(),
		Scope:             store.SubscriptionScopeProject,
		ProjectID:         env.project.ID,
		SubscriberType:    store.SubscriberTypeAgent,
		SubscriberID:      env.subscriber.Slug,
		TriggerActivities: []string{NotificationStatusResumed},
		CreatedAt:         time.Now().Add(-time.Minute),
		CreatedBy:         env.subscriber.Slug,
	}))

	// Subscriber without RESUMED trigger must not receive RESUMED.
	otherSub := &store.Agent{
		ID:              api.NewUUID(),
		Slug:            "idle-only-sub",
		Name:            "Idle Only",
		ProjectID:       env.project.ID,
		RuntimeBrokerID: env.watched.RuntimeBrokerID,
		Phase:           string(state.PhaseRunning),
	}
	require.NoError(t, env.store.CreateAgent(ctx, otherSub))
	require.NoError(t, env.store.CreateNotificationSubscription(ctx, &store.NotificationSubscription{
		ID:                api.NewUUID(),
		Scope:             store.SubscriptionScopeAgent,
		AgentID:           env.watched.ID,
		ProjectID:         env.project.ID,
		SubscriberType:    store.SubscriberTypeAgent,
		SubscriberID:      otherSub.Slug,
		TriggerActivities: []string{"IDLE"},
		CreatedAt:         time.Now().Add(-time.Minute),
		CreatedBy:         otherSub.Slug,
	}))

	env.nd.dispatchResumed(ctx, env.watched, WakeResumeCause{MessageID: "msg-1", Sender: "agent:lead"})
	calls := env.dispatcher.getCalls()
	require.Len(t, calls, 1)
	assert.Equal(t, env.subscriber.ID, calls[0].Agent.ID)
	assert.Equal(t, "watched-agent RESUMED to handle message msg-1 from agent:lead", calls[0].Message)

	// A second wake for a later message must also notify (not suppressed by last-status dedup).
	env.nd.dispatchResumed(ctx, env.watched, WakeResumeCause{MessageID: "msg-2", Sender: "agent:lead"})
	calls = env.dispatcher.getCalls()
	require.Len(t, calls, 2)
	assert.Equal(t, "watched-agent RESUMED to handle message msg-2 from agent:lead", calls[1].Message)
}

type notifSyncLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *notifSyncLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *notifSyncLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func setAgentActivitySince(t *testing.T, s store.Store, agentID string, ts *time.Time) {
	t.Helper()
	cs, ok := s.(*entadapter.CompositeStore)
	require.True(t, ok, "expected *entadapter.CompositeStore")
	var arg any
	if ts != nil {
		arg = ts.UTC()
	}
	_, err := cs.DB().ExecContext(context.Background(), "UPDATE agents SET activity_since = ? WHERE id = ?", arg, agentID)
	require.NoError(t, err)
}

func TestNotificationDispatcher_MultiReplicaConcurrentRace(t *testing.T) {
	env := setupNotificationTest(t)
	ctx := context.Background()
	require.NoError(t, env.store.UpdateNotificationSubscriptionTriggers(ctx, env.sub.ID, []string{"IDLE", "COMPLETED"}))

	const replicas = 4
	var logBuf notifSyncLogBuffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	sharedDisp := &recordingDispatcher{}
	dispatchers := make([]*NotificationDispatcher, replicas)
	for i := range replicas {
		dispatchers[i] = NewNotificationDispatcher(env.store, env.pub, func() AgentDispatcher { return sharedDisp }, logger)
		dispatchers[i].Start()
		defer dispatchers[i].Stop()
	}

	// Run multiple periods across IDLE and COMPLETED; all replicas receive each
	// broadcast concurrently, yet only 1 DB row and 1 outbound dispatch may occur per period.
	periods := []string{
		string(state.ActivityIdle),
		string(state.ActivityCompleted),
		string(state.ActivityIdle),
	}
	for idx, act := range periods {
		if idx > 0 {
			require.NoError(t, env.store.UpdateAgentStatus(ctx, env.watched.ID, store.AgentStatusUpdate{
				Phase:    string(state.PhaseRunning),
				Activity: string(state.ActivityWorking),
			}))
		}
		require.NoError(t, env.store.UpdateAgentStatus(ctx, env.watched.ID, store.AgentStatusUpdate{
			Phase:    string(state.PhaseRunning),
			Activity: act,
		}))
		// Deliver the status event to all replicas concurrently.
		env.pub.PublishAgentStatus(ctx, mustGetAgent(t, env.store, env.watched.ID))
		// Wait until at least one replica has persisted & dispatched, then wait
		// briefly for all other replicas to finish processing the same event.
		wantCalls := idx + 1
		require.Eventually(t, func() bool {
			return len(sharedDisp.getCalls()) >= wantCalls
		}, 2*time.Second, 10*time.Millisecond)
		time.Sleep(80 * time.Millisecond)

		assert.Len(t, sharedDisp.getCalls(), wantCalls, "period %d (%s) must dispatch exactly once across %d replicas", idx, act, replicas)
		notifs, err := env.store.GetNotifications(ctx, store.SubscriberTypeAgent, env.subscriber.Slug, false)
		require.NoError(t, err)
		assert.Len(t, notifs, wantCalls, "period %d (%s) must persist exactly 1 DB row across %d replicas", idx, act, replicas)
	}

	assert.NotContains(t, logBuf.String(), "level=ERROR", "duplicate insert conflicts across replicas must log at Debug, not Error")
}

func TestNotificationDispatcher_ClockSkewImmunity(t *testing.T) {
	t.Run("notifying_hub_ahead_t2_before_t1_and_created_desc", func(t *testing.T) {
		env := setupNotificationTest(t)
		ctx := context.Background()
		require.NoError(t, env.store.UpdateNotificationSubscriptionTriggers(ctx, env.sub.ID, []string{"IDLE"}))

		base := time.Now().UTC().Truncate(time.Second)
		t1 := base
		t2 := base.Add(-5 * time.Second) // Period 2 stamped by a slower-clock hub (T2 < T1)

		// Pre-insert Period 1 notification whose CreatedAt is far ahead (simulating a fast-clock hub).
		require.NoError(t, env.store.CreateNotification(ctx, &store.Notification{
			ID:             api.NewUUID(),
			SubscriptionID: env.sub.ID,
			AgentID:        env.watched.ID,
			ProjectID:      env.project.ID,
			SubscriberType: store.SubscriberTypeAgent,
			SubscriberID:   env.subscriber.Slug,
			Status:         "IDLE",
			Message:        "watched-agent is IDLE",
			CreatedAt:      base.Add(30 * time.Second),
			ActivitySince:  &t1,
		}))

		// Agent is now in Period 2 with ActivitySince = T2 (< T1 and < Period 1 CreatedAt).
		require.NoError(t, env.store.UpdateAgentStatus(ctx, env.watched.ID, store.AgentStatusUpdate{
			Phase:    string(state.PhaseRunning),
			Activity: string(state.ActivityIdle),
		}))
		setAgentActivitySince(t, env.store, env.watched.ID, &t2)

		env.nd.Start()
		defer env.nd.Stop()

		env.pub.PublishAgentStatus(ctx, mustGetAgent(t, env.store, env.watched.ID))
		waitWatchedCalls(t, env, 1)

		// Verify Period 2 notification was persisted with ActivitySince = T2.
		notifs, err := env.store.GetNotifications(ctx, store.SubscriberTypeAgent, env.subscriber.Slug, false)
		require.NoError(t, err)
		require.Len(t, notifs, 2)

		// Now simulate a subsequent heartbeat for Period 2 arriving on a fresh replica
		// (empty recentNotices). Because Period 1 has CreatedAt = base+30s > now,
		// GetLastNotification (ORDER BY created DESC) returns Period 1 (ActivitySince=T1 != T2).
		// The partial unique index must still reject the duplicate insert for T2.
		pub2 := NewChannelEventPublisher()
		defer pub2.Close()
		disp2 := &recordingDispatcher{}
		nd2 := NewNotificationDispatcher(env.store, pub2, func() AgentDispatcher { return disp2 }, slog.Default())
		nd2.Start()
		defer nd2.Stop()

		pub2.PublishAgentStatus(ctx, mustGetAgent(t, env.store, env.watched.ID))
		time.Sleep(100 * time.Millisecond)

		assert.Empty(t, disp2.getCalls(), "re-report of Period 2 must not duplicate even when GetLastNotification returns Period 1")
		notifs, err = env.store.GetNotifications(ctx, store.SubscriberTypeAgent, env.subscriber.Slug, false)
		require.NoError(t, err)
		assert.Len(t, notifs, 2)
	})

	t.Run("notifying_hub_behind_created_before_activity_since", func(t *testing.T) {
		env := setupNotificationTest(t)
		ctx := context.Background()
		require.NoError(t, env.store.UpdateNotificationSubscriptionTriggers(ctx, env.sub.ID, []string{"IDLE"}))

		t1 := time.Now().UTC().Truncate(time.Second)

		// Pre-insert Period 1 notification with CreatedAt behind T1 (simulating a slow-clock notifying hub).
		require.NoError(t, env.store.CreateNotification(ctx, &store.Notification{
			ID:             api.NewUUID(),
			SubscriptionID: env.sub.ID,
			AgentID:        env.watched.ID,
			ProjectID:      env.project.ID,
			SubscriberType: store.SubscriberTypeAgent,
			SubscriberID:   env.subscriber.Slug,
			Status:         "IDLE",
			Message:        "watched-agent is IDLE",
			CreatedAt:      t1.Add(-30 * time.Second),
			ActivitySince:  &t1,
		}))

		require.NoError(t, env.store.UpdateAgentStatus(ctx, env.watched.ID, store.AgentStatusUpdate{
			Phase:    string(state.PhaseRunning),
			Activity: string(state.ActivityIdle),
		}))
		setAgentActivitySince(t, env.store, env.watched.ID, &t1)

		// Fresh dispatcher (empty recentNotices) receives a re-report of Period 1.
		env.nd.Start()
		defer env.nd.Stop()

		env.pub.PublishAgentStatus(ctx, mustGetAgent(t, env.store, env.watched.ID))
		flushNotificationDispatcher(t, env)

		assert.Empty(t, watchedAgentCalls(env), "re-report of Period 1 must not duplicate even when CreatedAt < ActivitySince")
		notifs, err := env.store.GetNotificationsByAgent(ctx, env.watched.ID, store.SubscriberTypeAgent, env.subscriber.Slug, false)
		require.NoError(t, err)
		assert.Len(t, notifs, 1)
	})
}

func TestNotificationDispatcher_DispatcherLagCollapsesStalePeriod(t *testing.T) {
	env := setupNotificationTest(t)
	ctx := context.Background()
	require.NoError(t, env.store.UpdateNotificationSubscriptionTriggers(ctx, env.sub.ID, []string{"IDLE"}))

	// Agent enters idle(T1), capture snapshot before dispatcher starts.
	require.NoError(t, env.store.UpdateAgentStatus(ctx, env.watched.ID, store.AgentStatusUpdate{
		Phase:    string(state.PhaseRunning),
		Activity: string(state.ActivityIdle),
	}))
	staleIdleT1 := mustGetAgent(t, env.store, env.watched.ID)

	// Agent transitions working -> idle(T2) before lagged T1 event is processed.
	time.Sleep(15 * time.Millisecond)
	require.NoError(t, env.store.UpdateAgentStatus(ctx, env.watched.ID, store.AgentStatusUpdate{
		Phase:    string(state.PhaseRunning),
		Activity: string(state.ActivityWorking),
	}))
	time.Sleep(15 * time.Millisecond)
	require.NoError(t, env.store.UpdateAgentStatus(ctx, env.watched.ID, store.AgentStatusUpdate{
		Phase:    string(state.PhaseRunning),
		Activity: string(state.ActivityIdle),
	}))
	freshIdleT2 := mustGetAgent(t, env.store, env.watched.ID)
	require.NotNil(t, freshIdleT2.ActivitySince)

	env.nd.Start()
	defer env.nd.Stop()

	// Publish lagged T1 event followed by T2 event.
	env.pub.PublishAgentStatus(ctx, staleIdleT1)
	env.pub.PublishAgentStatus(ctx, freshIdleT2)
	waitWatchedCalls(t, env, 1)
	flushNotificationDispatcher(t, env)

	assert.Len(t, watchedAgentCalls(env), 1, "lagged idle(T1) + idle(T2) must emit exactly 1 notification")
	notifs, err := env.store.GetNotificationsByAgent(ctx, env.watched.ID, store.SubscriberTypeAgent, env.subscriber.Slug, false)
	require.NoError(t, err)
	require.Len(t, notifs, 1)
	require.NotNil(t, notifs[0].ActivitySince)
	assert.True(t, notifs[0].ActivitySince.Equal(*freshIdleT2.ActivitySince), "persisted notification must be anchored to T2")
}

func TestNotificationDispatcher_ProjectScopedMultiAgentSameTimestamp(t *testing.T) {
	env := setupNotificationTest(t)
	ctx := context.Background()

	require.NoError(t, env.store.DeleteNotificationSubscription(ctx, env.sub.ID))
	projSub := &store.NotificationSubscription{
		ID:                api.NewUUID(),
		Scope:             store.SubscriptionScopeProject,
		SubscriberType:    store.SubscriberTypeAgent,
		SubscriberID:      env.subscriber.Slug,
		ProjectID:         env.project.ID,
		TriggerActivities: []string{"COMPLETED"},
		CreatedAt:         time.Now().Add(-time.Minute),
		CreatedBy:         env.subscriber.Slug,
	}
	require.NoError(t, env.store.CreateNotificationSubscription(ctx, projSub))

	secondAgent := &store.Agent{
		ID:              api.NewUUID(),
		Slug:            "second-agent-same-ts",
		Name:            "Second Agent",
		ProjectID:       env.project.ID,
		RuntimeBrokerID: env.watched.RuntimeBrokerID,
		Phase:           string(state.PhaseRunning),
		Activity:        string(state.ActivityCompleted),
	}
	require.NoError(t, env.store.CreateAgent(ctx, secondAgent))
	require.NoError(t, env.store.UpdateAgentStatus(ctx, env.watched.ID, store.AgentStatusUpdate{
		Phase:    string(state.PhaseRunning),
		Activity: string(state.ActivityCompleted),
	}))

	// Give both agents the exact same activity_since timestamp.
	sharedTS := time.Now().UTC().Truncate(time.Second)
	setAgentActivitySince(t, env.store, env.watched.ID, &sharedTS)
	setAgentActivitySince(t, env.store, secondAgent.ID, &sharedTS)

	env.nd.Start()
	defer env.nd.Stop()

	env.pub.PublishAgentStatus(ctx, mustGetAgent(t, env.store, env.watched.ID))
	env.pub.PublishAgentStatus(ctx, mustGetAgent(t, env.store, secondAgent.ID))
	require.Eventually(t, func() bool {
		return len(env.dispatcher.getCalls()) == 2
	}, 2*time.Second, 10*time.Millisecond)

	notifs, err := env.store.GetNotifications(ctx, store.SubscriberTypeAgent, env.subscriber.Slug, false)
	require.NoError(t, err)
	assert.Len(t, notifs, 2, "two agents sharing a project-scoped subscription and identical activity_since must both notify")
}

func TestNotificationDispatcher_OverlappingSubscriptionsAcrossReplicasAndRestarts(t *testing.T) {
	env := setupNotificationTest(t)
	ctx := context.Background()
	require.NoError(t, env.store.UpdateNotificationSubscriptionTriggers(ctx, env.sub.ID, []string{"IDLE"}))

	// Add an overlapping project-scoped subscription for the same subscriber.
	projSub := &store.NotificationSubscription{
		ID:                api.NewUUID(),
		Scope:             store.SubscriptionScopeProject,
		ProjectID:         env.project.ID,
		SubscriberType:    store.SubscriberTypeAgent,
		SubscriberID:      env.subscriber.Slug,
		TriggerActivities: []string{"IDLE"},
		CreatedAt:         time.Now().Add(-time.Minute),
		CreatedBy:         env.subscriber.Slug,
	}
	require.NoError(t, env.store.CreateNotificationSubscription(ctx, projSub))

	env.nd.Start()
	reportAndPublishActivity(t, env, string(state.PhaseRunning), string(state.ActivityIdle))
	waitWatchedCalls(t, env, 1)
	env.nd.Stop()

	// Remove the agent-scoped subscription so only the project-scoped subscription
	// remains, and start a brand-new dispatcher (empty recentNotices, simulating
	// another replica or a hub restart).
	require.NoError(t, env.store.DeleteNotificationSubscription(ctx, env.sub.ID))

	pub2 := NewChannelEventPublisher()
	defer pub2.Close()
	disp2 := &recordingDispatcher{}
	nd2 := NewNotificationDispatcher(env.store, pub2, func() AgentDispatcher { return disp2 }, slog.Default())
	nd2.Start()
	defer nd2.Stop()

	pub2.PublishAgentStatus(ctx, mustGetAgent(t, env.store, env.watched.ID))
	time.Sleep(100 * time.Millisecond)

	assert.Empty(t, disp2.getCalls(), "overlapping subscription on a fresh replica must be deduplicated by the DB partial unique index")
	notifs, err := env.store.GetNotifications(ctx, store.SubscriberTypeAgent, env.subscriber.Slug, false)
	require.NoError(t, err)
	assert.Len(t, notifs, 1)
}

func TestNotificationDispatcher_LegacyNullActivitySinceFallback(t *testing.T) {
	env := setupNotificationTest(t)
	ctx := context.Background()
	require.NoError(t, env.store.UpdateNotificationSubscriptionTriggers(ctx, env.sub.ID, []string{"IDLE"}))

	createdAt := time.Now().UTC().Truncate(time.Second)

	// Pre-insert a legacy notification row with ActivitySince == nil.
	require.NoError(t, env.store.CreateNotification(ctx, &store.Notification{
		ID:             api.NewUUID(),
		SubscriptionID: env.sub.ID,
		AgentID:        env.watched.ID,
		ProjectID:      env.project.ID,
		SubscriberType: store.SubscriberTypeAgent,
		SubscriberID:   env.subscriber.Slug,
		Status:         "IDLE",
		Message:        "watched-agent is IDLE",
		CreatedAt:      createdAt,
		ActivitySince:  nil,
	}))

	// Same-period re-report: agent.ActivitySince <= legacy CreatedAt -> suppressed.
	require.NoError(t, env.store.UpdateAgentStatus(ctx, env.watched.ID, store.AgentStatusUpdate{
		Phase:    string(state.PhaseRunning),
		Activity: string(state.ActivityIdle),
	}))
	oldPeriod := createdAt.Add(-5 * time.Second)
	setAgentActivitySince(t, env.store, env.watched.ID, &oldPeriod)

	env.nd.Start()
	defer env.nd.Stop()

	env.pub.PublishAgentStatus(ctx, mustGetAgent(t, env.store, env.watched.ID))
	flushNotificationDispatcher(t, env)
	assert.Empty(t, watchedAgentCalls(env), "legacy NULL row must suppress same-period re-report via CreatedAt fallback")

	// New period: agent.ActivitySince > legacy CreatedAt -> notifies and stamps ActivitySince.
	newPeriod := createdAt.Add(5 * time.Second)
	setAgentActivitySince(t, env.store, env.watched.ID, &newPeriod)

	env.pub.PublishAgentStatus(ctx, mustGetAgent(t, env.store, env.watched.ID))
	waitWatchedCalls(t, env, 1)

	last, err := env.store.GetLastNotification(ctx, env.sub.ID, env.watched.ID)
	require.NoError(t, err)
	require.NotNil(t, last)
	require.NotNil(t, last.ActivitySince)
	assert.True(t, last.ActivitySince.Equal(newPeriod), "post-upgrade notification must persist activity_since")
}

func TestNotificationDispatcher_AllPerPeriodStatusesAnchorAndDedupe(t *testing.T) {
	statuses := []state.Activity{
		state.ActivityIdle,
		state.ActivityCompleted,
		state.ActivityWaitingForInput,
		state.ActivityQuotaExhausted,
		state.ActivityHarnessError,
		state.ActivityStalled,
		state.ActivityDegenerateOutput,
	}

	for _, act := range statuses {
		t.Run(string(act), func(t *testing.T) {
			env := setupNotificationTest(t)
			ctx := context.Background()
			upper := strings.ToUpper(string(act))
			require.NoError(t, env.store.UpdateNotificationSubscriptionTriggers(ctx, env.sub.ID, []string{upper}))

			env.nd.Start()
			reportAndPublishActivity(t, env, string(state.PhaseRunning), string(act))
			waitWatchedCalls(t, env, 1)
			env.nd.Stop()

			watched := mustGetAgent(t, env.store, env.watched.ID)
			require.NotNil(t, watched.ActivitySince)

			last, err := env.store.GetLastNotification(ctx, env.sub.ID, env.watched.ID)
			require.NoError(t, err)
			require.NotNil(t, last)
			assert.Equal(t, upper, last.Status)
			require.NotNil(t, last.ActivitySince, "status %s must persist activity_since", upper)
			assert.True(t, last.ActivitySince.Equal(*watched.ActivitySince))

			// Fresh dispatcher (empty recentNotices) receiving same-period re-report must not duplicate.
			pub2 := NewChannelEventPublisher()
			defer pub2.Close()
			disp2 := &recordingDispatcher{}
			nd2 := NewNotificationDispatcher(env.store, pub2, func() AgentDispatcher { return disp2 }, slog.Default())
			nd2.Start()
			defer nd2.Stop()

			pub2.PublishAgentStatus(ctx, watched)
			time.Sleep(80 * time.Millisecond)
			assert.Empty(t, disp2.getCalls(), "same-period re-report for %s must not duplicate on a fresh dispatcher", upper)

			// New period (working -> act) notifies again.
			time.Sleep(15 * time.Millisecond)
			require.NoError(t, env.store.UpdateAgentStatus(ctx, env.watched.ID, store.AgentStatusUpdate{
				Phase:    string(state.PhaseRunning),
				Activity: string(state.ActivityWorking),
			}))
			time.Sleep(15 * time.Millisecond)
			require.NoError(t, env.store.UpdateAgentStatus(ctx, env.watched.ID, store.AgentStatusUpdate{
				Phase:    string(state.PhaseRunning),
				Activity: string(act),
			}))
			pub2.PublishAgentStatus(ctx, mustGetAgent(t, env.store, env.watched.ID))
			require.Eventually(t, func() bool {
				return len(disp2.getCalls()) == 1
			}, 2*time.Second, 10*time.Millisecond)
		})
	}
}

func TestNotificationDispatcher_NilActivitySinceNotIndexedAndSuppressed(t *testing.T) {
	env := setupNotificationTest(t)
	ctx := context.Background()
	require.NoError(t, env.store.UpdateNotificationSubscriptionTriggers(ctx, env.sub.ID, []string{"COMPLETED"}))

	require.NoError(t, env.store.UpdateAgentStatus(ctx, env.watched.ID, store.AgentStatusUpdate{
		Phase:    string(state.PhaseRunning),
		Activity: string(state.ActivityCompleted),
	}))
	setAgentActivitySince(t, env.store, env.watched.ID, nil)

	env.nd.Start()
	defer env.nd.Stop()

	// First notification succeeds with ActivitySince == nil (not entering partial unique index).
	env.pub.PublishAgentStatus(ctx, mustGetAgent(t, env.store, env.watched.ID))
	waitWatchedCalls(t, env, 1)

	last, err := env.store.GetLastNotification(ctx, env.sub.ID, env.watched.ID)
	require.NoError(t, err)
	require.NotNil(t, last)
	assert.Nil(t, last.ActivitySince, "nil agent.ActivitySince must persist NULL on notifications")

	// Re-report while ActivitySince remains nil is suppressed.
	env.pub.PublishAgentStatus(ctx, mustGetAgent(t, env.store, env.watched.ID))
	flushNotificationDispatcher(t, env)
	assert.Len(t, watchedAgentCalls(env), 1, "re-report with nil ActivitySince must stay suppressed")
}
