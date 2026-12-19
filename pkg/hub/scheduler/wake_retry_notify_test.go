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

package scheduler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type recordedAgentNotice struct {
	creatorAgent *store.Agent
	targetAgent  *store.Agent
	targetSlug   string
	evt          store.ScheduledEvent
	message      string
}

func (f *wakeRetryFixture) createUser(t *testing.T, id, email string) *store.User {
	t.Helper()
	u := &store.User{
		ID:          id,
		Email:       email,
		DisplayName: email,
		Role:        store.UserRoleMember,
		Status:      "active",
	}
	require.NoError(t, f.cs.CreateUser(context.Background(), u))
	return u
}

func (f *wakeRetryFixture) createProject(t *testing.T, id, slug string) *store.Project {
	t.Helper()
	p := &store.Project{
		ID:   id,
		Name: slug,
		Slug: slug,
	}
	require.NoError(t, f.cs.CreateProject(context.Background(), p))
	return p
}

func (f *wakeRetryFixture) createAgent(t *testing.T, projectID, slug, phase, ownerID string, ancestry []string) *store.Agent {
	t.Helper()
	a := &store.Agent{
		ID:        uuid.NewString(),
		Slug:      slug,
		Name:      slug,
		ProjectID: projectID,
		Phase:     phase,
		OwnerID:   ownerID,
		Ancestry:  ancestry,
	}
	require.NoError(t, f.cs.CreateAgent(context.Background(), a))
	return a
}

func resolveCreatorUserFromStore(st store.Store) func(context.Context, string) *store.User {
	return func(ctx context.Context, createdBy string) *store.User {
		if createdBy == "" {
			return nil
		}
		if u, err := st.GetUser(ctx, createdBy); err == nil && u != nil {
			return u
		}
		ag, err := st.GetAgent(ctx, createdBy)
		if err != nil || ag == nil {
			return nil
		}
		var candidates []string
		if len(ag.Ancestry) > 0 {
			candidates = append(candidates, ag.Ancestry[0])
		}
		candidates = append(candidates, ag.OwnerID)
		for _, id := range candidates {
			if id == "" || id == ag.ID {
				continue
			}
			if u, err := st.GetUser(ctx, id); err == nil && u != nil {
				return u
			}
		}
		return nil
	}
}

func TestWakeRetryNotifier_UserCreator_UserNoticeOnly(t *testing.T) {
	ctx := context.Background()
	f := newWakeRetryFixture(t)
	proj := f.createProject(t, uuid.NewString(), "proj-user")
	user := f.createUser(t, uuid.NewString(), "alice@example.com")
	target := f.createAgent(t, proj.ID, "worker-a", string(state.PhaseSuspended), user.ID, []string{user.ID})

	payload, err := json.Marshal(map[string]any{
		"agentId": target.ID,
		"message": "TOP_SECRET_SCHEDULED_BODY_USER",
		"wake":    true,
	})
	require.NoError(t, err)

	evt := store.ScheduledEvent{
		ID:         uuid.NewString(),
		ProjectID:  proj.ID,
		Name:       "nightly-ping",
		EventType:  "message",
		Payload:    string(payload),
		CreatedBy:  user.ID,
		RetryCount: 6,
	}

	var userNotices []WakeFailureUserNotice
	var agentNotices []recordedAgentNotice
	notifier := NewWakeRetryNotifier(WakeRetryNotifyDeps{
		Store:              f.cs,
		ResolveCreatorUser: resolveCreatorUserFromStore(f.cs),
		WriteUserNotification: func(_ context.Context, n WakeFailureUserNotice) error {
			userNotices = append(userNotices, n)
			return nil
		},
		DispatchAgentNotification: func(_ context.Context, creatorAgent, targetAgent *store.Agent, targetSlug string, e store.ScheduledEvent, msg string) {
			agentNotices = append(agentNotices, recordedAgentNotice{creatorAgent, targetAgent, targetSlug, e, msg})
		},
		Now: f.clock,
	})

	notifier.Notify(ctx, evt, nil, store.ScheduledEventFailureReasonBrokerCapacity)

	require.Len(t, userNotices, 1)
	assert.Empty(t, agentNotices)
	assert.Equal(t, store.NotificationKindScheduleWakeFailed, userNotices[0].Kind)
	assert.Equal(t, store.NotificationResourceScheduledEvent, userNotices[0].ResourceType)
	assert.Equal(t, evt.ID, userNotices[0].ResourceID)
	assert.Equal(t, store.NotificationStatusScheduleWakeFailed, userNotices[0].Status)
	assert.Equal(t, proj.ID, userNotices[0].ProjectID)
	assert.Equal(t, user.ID, userNotices[0].SubscriberUserID)
	assert.Equal(t, target.ID, userNotices[0].AgentID)
	assert.Equal(t, `Scheduled event "nightly-ping" could not wake agent "worker-a" after 6 retries (broker at max_agents_per_broker capacity).`, userNotices[0].Message)
	assert.NotContains(t, userNotices[0].Message, "TOP_SECRET_SCHEDULED_BODY_USER")
}

func TestWakeRetryNotifier_LiveAgentCreator_NotifiesBothUserAndAgent(t *testing.T) {
	ctx := context.Background()
	f := newWakeRetryFixture(t)
	proj := f.createProject(t, uuid.NewString(), "proj-agent")
	owner := f.createUser(t, uuid.NewString(), "owner@example.com")
	creatorAgent := f.createAgent(t, proj.ID, "coordinator", string(state.PhaseRunning), owner.ID, []string{owner.ID})
	targetAgent := f.createAgent(t, proj.ID, "worker-b", string(state.PhaseSuspended), owner.ID, []string{owner.ID})

	payload, err := json.Marshal(map[string]any{
		"agentId": targetAgent.ID,
		"message": "TOP_SECRET_BODY_AGENT",
		"wake":    true,
	})
	require.NoError(t, err)

	sched := f.createSchedule(t, proj.ID, "check-in")
	evt := store.ScheduledEvent{
		ID:         uuid.NewString(),
		ProjectID:  proj.ID,
		ScheduleID: sched.ID,
		EventType:  "message",
		Payload:    string(payload),
		CreatedBy:  creatorAgent.ID,
		RetryCount: 4,
	}

	var userNotices []WakeFailureUserNotice
	var agentNotices []recordedAgentNotice
	notifier := NewWakeRetryNotifier(WakeRetryNotifyDeps{
		Store:              f.cs,
		ResolveCreatorUser: resolveCreatorUserFromStore(f.cs),
		WriteUserNotification: func(_ context.Context, n WakeFailureUserNotice) error {
			userNotices = append(userNotices, n)
			return nil
		},
		DispatchAgentNotification: func(_ context.Context, ca, ta *store.Agent, slug string, e store.ScheduledEvent, msg string) {
			agentNotices = append(agentNotices, recordedAgentNotice{ca, ta, slug, e, msg})
		},
		Now: f.clock,
	})

	notifier.Notify(ctx, evt, &sched, store.ScheduledEventFailureReasonBrokerCapacity)

	wantMsg := `Schedule "check-in" could not wake agent "worker-b" after 4 retries (broker at max_agents_per_broker capacity).`
	require.Len(t, userNotices, 1)
	assert.Equal(t, owner.ID, userNotices[0].SubscriberUserID)
	assert.Equal(t, wantMsg, userNotices[0].Message)
	assert.NotContains(t, userNotices[0].Message, "TOP_SECRET_BODY_AGENT")

	require.Len(t, agentNotices, 1)
	assert.Equal(t, creatorAgent.ID, agentNotices[0].creatorAgent.ID)
	assert.Equal(t, targetAgent.ID, agentNotices[0].targetAgent.ID)
	assert.Equal(t, "worker-b", agentNotices[0].targetSlug)
	assert.Equal(t, wantMsg, agentNotices[0].message)
	assert.NotContains(t, agentNotices[0].message, "TOP_SECRET_BODY_AGENT")
}

func TestWakeRetryNotifier_OrphanCreator_FallsBackToTargetOwner(t *testing.T) {
	ctx := context.Background()
	f := newWakeRetryFixture(t)
	proj := f.createProject(t, uuid.NewString(), "proj-orphan")
	ownerDirect := f.createUser(t, uuid.NewString(), "direct-owner@example.com")
	ownerAncestry := f.createUser(t, uuid.NewString(), "ancestry-owner@example.com")

	targetWithOwner := f.createAgent(t, proj.ID, "worker-owner", string(state.PhaseSuspended), ownerDirect.ID, nil)
	targetWithAncestry := f.createAgent(t, proj.ID, "worker-ancestry", string(state.PhaseSuspended), "", []string{ownerAncestry.ID})

	deletedCreatorID := uuid.NewString()

	for _, tc := range []struct {
		name       string
		target     *store.Agent
		wantUserID string
	}{
		{name: "target OwnerID fallback", target: targetWithOwner, wantUserID: ownerDirect.ID},
		{name: "target Ancestry[0] fallback", target: targetWithAncestry, wantUserID: ownerAncestry.ID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload, err := json.Marshal(map[string]any{
				"agentId": tc.target.ID,
				"message": "SECRET_ORPHAN_BODY",
				"wake":    true,
			})
			require.NoError(t, err)

			evt := store.ScheduledEvent{
				ID:         uuid.NewString(),
				ProjectID:  proj.ID,
				EventType:  "message",
				Payload:    string(payload),
				CreatedBy:  deletedCreatorID,
				RetryCount: 3,
			}

			var userNotices []WakeFailureUserNotice
			var agentNotices []recordedAgentNotice
			notifier := NewWakeRetryNotifier(WakeRetryNotifyDeps{
				Store:              f.cs,
				ResolveCreatorUser: resolveCreatorUserFromStore(f.cs),
				WriteUserNotification: func(_ context.Context, n WakeFailureUserNotice) error {
					userNotices = append(userNotices, n)
					return nil
				},
				DispatchAgentNotification: func(_ context.Context, ca, ta *store.Agent, slug string, e store.ScheduledEvent, msg string) {
					agentNotices = append(agentNotices, recordedAgentNotice{ca, ta, slug, e, msg})
				},
				Now: f.clock,
			})

			notifier.Notify(ctx, evt, nil, store.ScheduledEventFailureReasonBrokerCapacity)

			require.Len(t, userNotices, 1)
			assert.Equal(t, tc.wantUserID, userNotices[0].SubscriberUserID)
			assert.Equal(t, tc.target.ID, userNotices[0].AgentID)
			assert.Empty(t, agentNotices)
		})
	}
}

func TestWakeRetryNotifier_SelfCallback_SkipsAgentNotificationButNotifiesOwner(t *testing.T) {
	ctx := context.Background()
	f := newWakeRetryFixture(t)
	proj := f.createProject(t, uuid.NewString(), "proj-self")
	owner := f.createUser(t, uuid.NewString(), "self-owner@example.com")
	selfAgent := f.createAgent(t, proj.ID, "self-worker", string(state.PhaseSuspended), owner.ID, []string{owner.ID})

	payload, err := json.Marshal(map[string]any{
		"agentId": selfAgent.ID,
		"message": "SECRET_SELF_BODY",
		"wake":    true,
	})
	require.NoError(t, err)

	evt := store.ScheduledEvent{
		ID:         uuid.NewString(),
		ProjectID:  proj.ID,
		EventType:  "message",
		Payload:    string(payload),
		CreatedBy:  selfAgent.ID,
		RetryCount: 5,
	}

	var userNotices []WakeFailureUserNotice
	var agentNotices []recordedAgentNotice
	notifier := NewWakeRetryNotifier(WakeRetryNotifyDeps{
		Store:              f.cs,
		ResolveCreatorUser: resolveCreatorUserFromStore(f.cs),
		WriteUserNotification: func(_ context.Context, n WakeFailureUserNotice) error {
			userNotices = append(userNotices, n)
			return nil
		},
		DispatchAgentNotification: func(_ context.Context, ca, ta *store.Agent, slug string, e store.ScheduledEvent, msg string) {
			agentNotices = append(agentNotices, recordedAgentNotice{ca, ta, slug, e, msg})
		},
		Now: f.clock,
	})

	notifier.Notify(ctx, evt, nil, store.ScheduledEventFailureReasonBrokerCapacity)

	require.Len(t, userNotices, 1)
	assert.Equal(t, owner.ID, userNotices[0].SubscriberUserID)
	assert.Empty(t, agentNotices, "self-callback must not send recursive notification to target agent")
}

func TestWakeRetryNotifier_TerminalOrOtherProjectCreatorAgentSkipped(t *testing.T) {
	ctx := context.Background()
	f := newWakeRetryFixture(t)
	projA := f.createProject(t, uuid.NewString(), "proj-a")
	projB := f.createProject(t, uuid.NewString(), "proj-b")
	owner := f.createUser(t, uuid.NewString(), "term-owner@example.com")
	target := f.createAgent(t, projA.ID, "target-term", string(state.PhaseSuspended), owner.ID, []string{owner.ID})

	cases := []struct {
		name      string
		projectID string
		phase     string
		wantAgent bool
	}{
		{name: "stopped creator skipped", projectID: projA.ID, phase: string(state.PhaseStopped), wantAgent: false},
		{name: "error creator skipped", projectID: projA.ID, phase: string(state.PhaseError), wantAgent: false},
		{name: "halted creator skipped", projectID: projA.ID, phase: string(state.PhaseHalted), wantAgent: false},
		{name: "other project creator skipped", projectID: projB.ID, phase: string(state.PhaseRunning), wantAgent: false},
		{name: "suspended creator allowed (parks)", projectID: projA.ID, phase: string(state.PhaseSuspended), wantAgent: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			creator := f.createAgent(t, tc.projectID, "creator-"+uuid.NewString()[:6], tc.phase, owner.ID, []string{owner.ID})
			payload, err := json.Marshal(map[string]any{"agentId": target.ID, "message": "m", "wake": true})
			require.NoError(t, err)
			evt := store.ScheduledEvent{
				ID:        uuid.NewString(),
				ProjectID: projA.ID,
				EventType: "message",
				Payload:   string(payload),
				CreatedBy: creator.ID,
			}

			var userCount, agentCount int
			notifier := NewWakeRetryNotifier(WakeRetryNotifyDeps{
				Store:              f.cs,
				ResolveCreatorUser: resolveCreatorUserFromStore(f.cs),
				WriteUserNotification: func(_ context.Context, _ WakeFailureUserNotice) error {
					userCount++
					return nil
				},
				DispatchAgentNotification: func(_ context.Context, _, _ *store.Agent, _ string, _ store.ScheduledEvent, _ string) {
					agentCount++
				},
				Now: f.clock,
			})

			notifier.Notify(ctx, evt, nil, store.ScheduledEventFailureReasonBrokerCapacity)
			assert.Equal(t, 1, userCount)
			if tc.wantAgent {
				assert.Equal(t, 1, agentCount)
			} else {
				assert.Equal(t, 0, agentCount)
			}
		})
	}
}

func TestWakeRetryNotifier_RecurringCooldownDedup(t *testing.T) {
	ctx := context.Background()
	f := newWakeRetryFixture(t)
	proj := f.createProject(t, uuid.NewString(), "proj-cool")
	user := f.createUser(t, uuid.NewString(), "cool@example.com")
	target := f.createAgent(t, proj.ID, "worker-cool", string(state.PhaseSuspended), user.ID, []string{user.ID})
	sched := f.createSchedule(t, proj.ID, "every-5m")

	payload, err := json.Marshal(map[string]any{"agentId": target.ID, "message": "SECRET", "wake": true})
	require.NoError(t, err)

	var logBuf lockedBuffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))

	var userNotices []WakeFailureUserNotice
	notifier := NewWakeRetryNotifier(WakeRetryNotifyDeps{
		Store:              f.cs,
		ResolveCreatorUser: resolveCreatorUserFromStore(f.cs),
		WriteUserNotification: func(_ context.Context, n WakeFailureUserNotice) error {
			userNotices = append(userNotices, n)
			return nil
		},
		Now:    f.clock,
		Logger: logger,
	})

	mkEvt := func() store.ScheduledEvent {
		return store.ScheduledEvent{
			ID:         uuid.NewString(),
			ProjectID:  proj.ID,
			ScheduleID: sched.ID,
			EventType:  "message",
			Payload:    string(payload),
			CreatedBy:  user.ID,
			RetryCount: 2,
		}
	}

	// First exhaustion notifies.
	notifier.Notify(ctx, mkEvt(), &sched, store.ScheduledEventFailureReasonBrokerCapacity)
	require.Len(t, userNotices, 1)

	// Second exhaustion 30m later is suppressed by 1-hour cooldown.
	f.advance(30 * time.Minute)
	notifier.Notify(ctx, mkEvt(), &sched, store.ScheduledEventFailureReasonSuperseded)
	require.Len(t, userNotices, 1)
	assert.Contains(t, logBuf.String(), "cooldown_active")

	// Third exhaustion at >= 1h from first notifies again.
	f.advance(30 * time.Minute)
	notifier.Notify(ctx, mkEvt(), &sched, store.ScheduledEventFailureReasonSuperseded)
	require.Len(t, userNotices, 2)
	assert.Equal(t, `Schedule "every-5m" could not wake agent "worker-cool" (superseded by the next run while waiting for broker capacity).`, userNotices[1].Message)
}

func TestWakeRetryNotifier_FailureIsolationAndAllThreeExhaustionPaths(t *testing.T) {
	ctx := context.Background()
	f := newWakeRetryFixture(t)
	proj := f.createProject(t, uuid.NewString(), "proj-iso")
	owner := f.createUser(t, uuid.NewString(), "iso@example.com")
	creator := f.createAgent(t, proj.ID, "coord-iso", string(state.PhaseRunning), owner.ID, []string{owner.ID})
	target := f.createAgent(t, proj.ID, "worker-iso", string(state.PhaseSuspended), owner.ID, []string{owner.ID})

	payload, err := json.Marshal(map[string]any{
		"agentId": target.ID,
		"message": "SECRET_ISO_BODY",
		"wake":    true,
	})
	require.NoError(t, err)

	var userAttempts, agentAttempts int
	var logBuf lockedBuffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn}))

	notifier := NewWakeRetryNotifier(WakeRetryNotifyDeps{
		Store:              f.cs,
		ResolveCreatorUser: resolveCreatorUserFromStore(f.cs),
		WriteUserNotification: func(_ context.Context, _ WakeFailureUserNotice) error {
			userAttempts++
			return errors.New("simulated notification store outage")
		},
		DispatchAgentNotification: func(_ context.Context, _, _ *store.Agent, _ string, _ store.ScheduledEvent, _ string) {
			agentAttempts++
		},
		Now:    f.clock,
		Logger: logger,
	})

	mgr := NewWakeRetryManager(WakeRetryConfig{
		Store:      f.cs,
		Queue:      f.queue,
		QueueStore: f.cs,
		Now:        f.clock,
		MaxAge:     2 * time.Hour,
		ExecuteRetry: func(_ context.Context, _ store.ScheduledEvent, _ *store.Schedule, _ principal.ExecutorContext) hubfire.FireOutcome {
			return hubfire.FireOutcome{
				Status:   hubfire.FireStatusWaiting,
				Deferral: &hubfire.WakeDeferral{RuntimeBrokerID: "broker-1", Error: "full"},
			}
		},
		OnCapacityExhausted: notifier.Notify,
	})
	drainer, err := mgr.NewDrainer()
	require.NoError(t, err)

	// Path 1: Deadline reached (one-shot).
	now := f.clock()
	evtDeadline := store.ScheduledEvent{
		ID:        uuid.NewString(),
		ProjectID: proj.ID,
		EventType: "message",
		FireAt:    now,
		FiredAt:   &now,
		Payload:   string(payload),
		Status:    store.ScheduledEventFiring,
		CreatedBy: creator.ID,
	}
	require.NoError(t, f.cs.CreateScheduledEvent(ctx, &evtDeadline))
	_, err = mgr.DeferEvent(ctx, evtDeadline, &hubfire.WakeDeferral{RuntimeBrokerID: "broker-1", Error: "full"})
	require.NoError(t, err)

	f.advance(WakeRetryWindow + time.Minute)
	_, err = drainer.DrainOnce(ctx)
	require.NoError(t, err)

	got1, err := f.cs.GetScheduledEvent(ctx, evtDeadline.ID)
	require.NoError(t, err)
	assert.Equal(t, store.ScheduledEventFailed, got1.Status)
	assert.Equal(t, 1, userAttempts)
	assert.Equal(t, 1, agentAttempts, "user notification failure must not block creating-agent notification")
	assert.Contains(t, logBuf.String(), "simulated notification store outage")

	// Path 2: OnDrop (one-shot).
	now = f.clock()
	evtDrop := store.ScheduledEvent{
		ID:        uuid.NewString(),
		ProjectID: proj.ID,
		EventType: "message",
		FireAt:    now,
		FiredAt:   &now,
		Payload:   string(payload),
		Status:    store.ScheduledEventFiring,
		CreatedBy: creator.ID,
	}
	require.NoError(t, f.cs.CreateScheduledEvent(ctx, &evtDrop))
	_, err = mgr.DeferEvent(ctx, evtDrop, &hubfire.WakeDeferral{RuntimeBrokerID: "broker-1", Error: "full"})
	require.NoError(t, err)

	f.advance(3 * time.Hour)
	_, err = drainer.DrainOnce(ctx)
	require.NoError(t, err)

	got2, err := f.cs.GetScheduledEvent(ctx, evtDrop.ID)
	require.NoError(t, err)
	assert.Equal(t, store.ScheduledEventFailed, got2.Status)
	assert.Equal(t, 2, userAttempts)
	assert.Equal(t, 2, agentAttempts)

	// Path 3: Superseded (recurring).
	sched := f.createSchedule(t, proj.ID, "iso-rec")
	now = f.clock()
	evtSup := store.ScheduledEvent{
		ID:         uuid.NewString(),
		ProjectID:  proj.ID,
		ScheduleID: sched.ID,
		EventType:  "message",
		FireAt:     now,
		FiredAt:    &now,
		Payload:    string(payload),
		Status:     store.ScheduledEventFiring,
		CreatedBy:  creator.ID,
	}
	require.NoError(t, f.cs.CreateScheduledEvent(ctx, &evtSup))
	_, err = mgr.DeferEvent(ctx, evtSup, &hubfire.WakeDeferral{RuntimeBrokerID: "broker-1", Error: "full"})
	require.NoError(t, err)

	mgr.SupersedeForSchedule(ctx, sched, f.clock().Add(5*time.Minute))
	got3, err := f.cs.GetScheduledEvent(ctx, evtSup.ID)
	require.NoError(t, err)
	assert.Equal(t, store.ScheduledEventExpired, got3.Status)
	assert.Equal(t, 3, userAttempts)
	assert.Equal(t, 3, agentAttempts)
}
