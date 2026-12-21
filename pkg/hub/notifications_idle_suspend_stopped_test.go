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
	"encoding/json"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
)

func enableIdleSuspendForNotifyTest(t *testing.T, srv *Server, after time.Duration) {
	t.Helper()
	var active []experiments.Experiment
	for _, e := range experiments.Default().All() {
		if e.Name == experiments.IdleSuspend {
			e.Default = true
		}
		active = append(active, e)
	}
	reg, err := experiments.NewRegistry(active, nil)
	require.NoError(t, err)
	srv.experiments = reg
	srv.mu.Lock()
	srv.config.AutoSuspendIdle = true
	srv.config.IdleSuspendAfter = after
	srv.mu.Unlock()
}

type idleSuspendNotifyFixture struct {
	srv        *Server
	store      store.Store
	project    *store.Project
	broker     *store.RuntimeBroker
	watched    *store.Agent
	subscriber *store.Agent
	sub        *store.NotificationSubscription
	dispatcher *recordingDispatcher
	nd         *NotificationDispatcher
	sseCh      <-chan Event
}

func setupIdleSuspendStoppedNotifyFixture(t *testing.T, slug, initialActivity string) *idleSuspendNotifyFixture {
	t.Helper()
	ctx := context.Background()

	srv, s := testServer(t)
	enableIdleSuspendForNotifyTest(t, srv, 15*time.Minute)
	pub := NewChannelEventPublisher()
	t.Cleanup(pub.Close)
	srv.SetEventPublisher(pub)

	proj := &store.Project{
		ID:   api.NewUUID(),
		Name: "Idle Suspend Notify Project " + slug,
		Slug: "idle-suspend-notify-" + slug,
	}
	require.NoError(t, s.CreateProject(ctx, proj))

	broker := &store.RuntimeBroker{
		ID:     api.NewUUID(),
		Name:   "Broker " + slug,
		Slug:   "broker-" + slug,
		Status: store.BrokerStatusOnline,
	}
	require.NoError(t, s.CreateRuntimeBroker(ctx, broker))
	require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID:  proj.ID,
		BrokerID:   broker.ID,
		BrokerName: broker.Name,
		Status:     store.BrokerStatusOnline,
	}))

	now := time.Now().UTC()
	actSince := now.Add(-30 * time.Minute)
	watched := &store.Agent{
		ID:              api.NewUUID(),
		Slug:            "watched-" + slug,
		Name:            "Watched " + slug,
		Template:        "claude",
		ProjectID:       proj.ID,
		Phase:           string(state.PhaseRunning),
		Activity:        initialActivity,
		RuntimeBrokerID: broker.ID,
		RunID:           "run-" + slug,
		RunIntent:       store.RunIntentRunning,
		ActivitySince:   &actSince,
		LastSeen:        now,
	}
	require.NoError(t, s.CreateAgent(ctx, watched))
	_, err := s.SetRunIntent(ctx, watched.ID, store.RunIntentRunning)
	require.NoError(t, err)
	_, err = s.(*entadapter.CompositeStore).DB().ExecContext(ctx,
		"UPDATE agents SET run_id = ?, runtime = 'docker', activity = ?, activity_since = ?, last_seen = ? WHERE id = ?",
		watched.RunID, initialActivity, actSince, now, watched.ID,
	)
	require.NoError(t, err)
	watched, err = s.GetAgent(ctx, watched.ID)
	require.NoError(t, err)

	subscriber := &store.Agent{
		ID:              api.NewUUID(),
		Slug:            "sub-" + slug,
		Name:            "Subscriber " + slug,
		Template:        "claude",
		ProjectID:       proj.ID,
		Phase:           string(state.PhaseRunning),
		RuntimeBrokerID: broker.ID,
	}
	require.NoError(t, s.CreateAgent(ctx, subscriber))

	sub := newNotifySubscription(proj.ID, store.SubscriberTypeAgent, subscriber.Slug, "test")
	sub.Scope = store.SubscriptionScopeAgent
	sub.AgentID = watched.ID
	sub.CreatedAt = now.Add(-time.Hour)
	require.NoError(t, s.CreateNotificationSubscription(ctx, sub))

	disp := &recordingDispatcher{}
	srv.SetDispatcher(disp)

	nd := NewNotificationDispatcher(s, srv.events, func() AgentDispatcher { return disp }, slog.Default())
	nd.Start()
	t.Cleanup(nd.Stop)

	sseCh, unsub := srv.events.Subscribe("project." + proj.ID + ".agent.status")
	t.Cleanup(unsub)

	return &idleSuspendNotifyFixture{
		srv:        srv,
		store:      s,
		project:    proj,
		broker:     broker,
		watched:    watched,
		subscriber: subscriber,
		sub:        sub,
		dispatcher: disp,
		nd:         nd,
		sseCh:      sseCh,
	}
}

func (f *idleSuspendNotifyFixture) claimIdleSuspend(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	fresh, err := f.store.GetAgent(ctx, f.watched.ID)
	require.NoError(t, err)
	require.NotNil(t, fresh.ActivitySince)
	_, _, _, err = f.store.ClaimIdleSuspend(ctx, fresh.ID, store.IdleSuspendCondition{
		RunID:            fresh.RunID,
		Activity:         fresh.Activity,
		ActivitySince:    *fresh.ActivitySince,
		IdleSuspendAfter: 15 * time.Minute,
		HeartbeatRecency: 5 * time.Minute,
		ClaimTTL:         2 * time.Minute,
	})
	require.NoError(t, err)
}

func (f *idleSuspendNotifyFixture) claimStalledSuspend(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	fresh, err := f.store.GetAgent(ctx, f.watched.ID)
	require.NoError(t, err)
	_, _, _, err = f.store.ClaimStalledSuspend(ctx, fresh.ID, store.StalledSuspendCondition{
		RunID:    fresh.RunID,
		ClaimTTL: 2 * time.Minute,
	})
	require.NoError(t, err)
}

func (f *idleSuspendNotifyFixture) postContainerStatus(t *testing.T, body map[string]any) {
	t.Helper()
	rec := doRequest(t, f.srv, http.MethodPost, "/api/v1/agents/"+f.watched.ID+"/status", body)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
}

func (f *idleSuspendNotifyFixture) postBrokerHeartbeat(t *testing.T, agentHB brokerAgentHeartbeat) {
	t.Helper()
	if agentHB.Slug == "" {
		agentHB.Slug = f.watched.Slug
	}
	if agentHB.RuntimeTarget == "" {
		agentHB.RuntimeTarget = "docker"
	}
	hb := brokerHeartbeatRequest{
		Status:    store.BrokerStatusOnline,
		Inventory: completeInventory("docker"),
		Projects: []brokerProjectHeartbeat{{
			ProjectID: f.project.ID,
			Agents:    []brokerAgentHeartbeat{agentHB},
		}},
	}
	rec := doRequest(t, f.srv, http.MethodPost, "/api/v1/runtime-brokers/"+f.broker.ID+"/heartbeat", hb)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
}

func (f *idleSuspendNotifyFixture) waitForSSEPhase(t *testing.T, wantPhase string) AgentStatusEvent {
	t.Helper()
	deadline := time.After(2 * time.Second)
	for {
		select {
		case evt := <-f.sseCh:
			var statusEvt AgentStatusEvent
			require.NoError(t, json.Unmarshal(evt.Data, &statusEvt))
			if statusEvt.AgentID == f.watched.ID && statusEvt.Phase == wantPhase {
				return statusEvt
			}
		case <-deadline:
			t.Fatalf("timed out waiting for SSE status event with phase=%q", wantPhase)
		}
	}
}

func (f *idleSuspendNotifyFixture) storedNotifications(t *testing.T) []store.Notification {
	t.Helper()
	notifs, err := f.store.GetNotifications(context.Background(), store.SubscriberTypeAgent, f.subscriber.Slug, false)
	require.NoError(t, err)
	return notifs
}

// Hub-initiated idle suspension of completed and idle agents must skip the
// intermediate STOPPED notification across both container self-report and
// broker heartbeat paths while still emitting the SSE status event.
func TestNotificationDispatcher_IdleSuspendSkipsStoppedForCompletedAndIdle(t *testing.T) {
	activities := []string{string(state.ActivityCompleted), string(state.ActivityIdle)}

	for _, act := range activities {
		t.Run("container self-report/"+act, func(t *testing.T) {
			f := setupIdleSuspendStoppedNotifyFixture(t, "self-"+act, act)
			f.claimIdleSuspend(t)

			f.postContainerStatus(t, map[string]any{
				"phase":   string(state.PhaseStopped),
				"message": "Agent stopped",
			})

			sseEvt := f.waitForSSEPhase(t, string(state.PhaseStopped))
			assert.True(t, sseEvt.SuppressIdleSuspendStopped, "SSE event must carry SuppressIdleSuspendStopped")

			time.Sleep(150 * time.Millisecond)
			assert.Empty(t, f.dispatcher.getCalls(), "idle suspend of %s must not dispatch STOPPED notification", act)
			assert.Empty(t, f.storedNotifications(t), "idle suspend of %s must not persist STOPPED notification", act)
		})

		t.Run("container stopping then stopped then heartbeat backfill/"+act, func(t *testing.T) {
			f := setupIdleSuspendStoppedNotifyFixture(t, "seq-"+act, act)
			f.claimIdleSuspend(t)

			f.postContainerStatus(t, map[string]any{
				"phase":   string(state.PhaseStopping),
				"message": "Agent shutting down",
			})
			_ = f.waitForSSEPhase(t, string(state.PhaseStopping))

			f.postContainerStatus(t, map[string]any{
				"phase": string(state.PhaseStopped),
			})
			sseEvt := f.waitForSSEPhase(t, string(state.PhaseStopped))
			assert.True(t, sseEvt.SuppressIdleSuspendStopped)

			zero := 0
			f.postBrokerHeartbeat(t, brokerAgentHeartbeat{
				Phase:           string(state.PhaseStopped),
				ContainerStatus: "Exited (0)",
				ExitCode:        &zero,
				ExitReason:      string(state.ExitReasonSignaled),
			})

			time.Sleep(150 * time.Millisecond)
			for _, c := range f.dispatcher.getCalls() {
				assert.NotContains(t, c.Message, "STOPPED", "must not dispatch STOPPED notification")
			}
			for _, n := range f.storedNotifications(t) {
				assert.NotEqual(t, "STOPPED", n.Status, "must not persist STOPPED notification")
			}
		})

		t.Run("broker heartbeat stopped/"+act, func(t *testing.T) {
			f := setupIdleSuspendStoppedNotifyFixture(t, "hb-stop-"+act, act)
			f.claimIdleSuspend(t)

			zero := 0
			f.postBrokerHeartbeat(t, brokerAgentHeartbeat{
				Phase:           string(state.PhaseStopped),
				ContainerStatus: "Exited (0)",
				ExitCode:        &zero,
			})

			sseEvt := f.waitForSSEPhase(t, string(state.PhaseStopped))
			assert.True(t, sseEvt.SuppressIdleSuspendStopped, "SSE event must carry SuppressIdleSuspendStopped")

			time.Sleep(150 * time.Millisecond)
			assert.Empty(t, f.dispatcher.getCalls(), "idle suspend heartbeat of %s must not dispatch STOPPED notification", act)
			assert.Empty(t, f.storedNotifications(t), "idle suspend heartbeat of %s must not persist STOPPED notification", act)
		})

		t.Run("broker heartbeat suspended mapped to stopped/"+act, func(t *testing.T) {
			f := setupIdleSuspendStoppedNotifyFixture(t, "hb-susp-"+act, act)
			f.claimIdleSuspend(t)

			f.postBrokerHeartbeat(t, brokerAgentHeartbeat{
				Phase:           string(state.PhaseSuspended),
				ContainerStatus: string(state.PhaseSuspended),
			})

			sseEvt := f.waitForSSEPhase(t, string(state.PhaseStopped))
			assert.True(t, sseEvt.SuppressIdleSuspendStopped, "SSE event must carry SuppressIdleSuspendStopped")

			time.Sleep(150 * time.Millisecond)
			assert.Empty(t, f.dispatcher.getCalls(), "idle suspend mapped heartbeat of %s must not dispatch STOPPED notification", act)
			assert.Empty(t, f.storedNotifications(t), "idle suspend mapped heartbeat of %s must not persist STOPPED notification", act)
		})
	}
}

// User-/owner-initiated stops, unplanned exits, crashes, stalled auto-suspends,
// and idle-suspends of non-idle/non-completed activities must continue to notify.
func TestNotificationDispatcher_StoppedAndErrorPreservedOutsideIdleCompletedSuspend(t *testing.T) {
	t.Run("user-initiated stop still notifies STOPPED", func(t *testing.T) {
		f := setupIdleSuspendStoppedNotifyFixture(t, "user-stop", string(state.ActivityCompleted))

		rec := doRequest(t, f.srv, http.MethodPost, "/api/v1/agents/"+f.watched.ID+"/stop", nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		require.Eventually(t, func() bool {
			for _, n := range f.storedNotifications(t) {
				if n.Status == "STOPPED" {
					return true
				}
			}
			return false
		}, 2*time.Second, 25*time.Millisecond, "user stop must persist STOPPED notification")
	})

	t.Run("unplanned clean exit via container self-report still notifies STOPPED", func(t *testing.T) {
		f := setupIdleSuspendStoppedNotifyFixture(t, "unplanned-self", string(state.ActivityIdle))

		f.postContainerStatus(t, map[string]any{
			"phase": string(state.PhaseStopped),
		})

		sseEvt := f.waitForSSEPhase(t, string(state.PhaseStopped))
		assert.False(t, sseEvt.SuppressIdleSuspendStopped)

		require.Eventually(t, func() bool {
			for _, n := range f.storedNotifications(t) {
				if n.Status == "STOPPED" {
					return true
				}
			}
			return false
		}, 2*time.Second, 25*time.Millisecond, "unplanned clean exit must notify STOPPED")
	})

	t.Run("unplanned clean exit via broker heartbeat still notifies STOPPED", func(t *testing.T) {
		f := setupIdleSuspendStoppedNotifyFixture(t, "unplanned-hb", string(state.ActivityCompleted))

		zero := 0
		f.postBrokerHeartbeat(t, brokerAgentHeartbeat{
			Phase:           string(state.PhaseStopped),
			ContainerStatus: "Exited (0)",
			ExitCode:        &zero,
		})

		sseEvt := f.waitForSSEPhase(t, string(state.PhaseStopped))
		assert.False(t, sseEvt.SuppressIdleSuspendStopped)

		require.Eventually(t, func() bool {
			for _, n := range f.storedNotifications(t) {
				if n.Status == "STOPPED" {
					return true
				}
			}
			return false
		}, 2*time.Second, 25*time.Millisecond, "unplanned heartbeat exit must notify STOPPED")
	})

	t.Run("crash during idle suspend still notifies ERROR", func(t *testing.T) {
		f := setupIdleSuspendStoppedNotifyFixture(t, "crash-idle", string(state.ActivityIdle))
		f.claimIdleSuspend(t)

		exitCode := 1
		f.postBrokerHeartbeat(t, brokerAgentHeartbeat{
			Phase:           string(state.PhaseError),
			ContainerStatus: "Exited (1)",
			ExitCode:        &exitCode,
		})

		sseEvt := f.waitForSSEPhase(t, string(state.PhaseError))
		assert.False(t, sseEvt.SuppressIdleSuspendStopped)

		require.Eventually(t, func() bool {
			for _, n := range f.storedNotifications(t) {
				if n.Status == "ERROR" {
					return true
				}
			}
			return false
		}, 2*time.Second, 25*time.Millisecond, "crash during idle suspend must notify ERROR")
	})

	t.Run("stalled auto-suspend still notifies STOPPED via container self-report", func(t *testing.T) {
		f := setupIdleSuspendStoppedNotifyFixture(t, "stalled-self", string(state.ActivityStalled))
		f.claimStalledSuspend(t)

		f.postContainerStatus(t, map[string]any{
			"phase": string(state.PhaseStopped),
		})

		sseEvt := f.waitForSSEPhase(t, string(state.PhaseStopped))
		assert.False(t, sseEvt.SuppressIdleSuspendStopped)

		require.Eventually(t, func() bool {
			for _, n := range f.storedNotifications(t) {
				if n.Status == "STOPPED" {
					return true
				}
			}
			return false
		}, 2*time.Second, 25*time.Millisecond, "stalled auto-suspend must notify STOPPED")
	})

	t.Run("stalled auto-suspend still notifies STOPPED via broker heartbeat", func(t *testing.T) {
		f := setupIdleSuspendStoppedNotifyFixture(t, "stalled-hb", string(state.ActivityStalled))
		f.claimStalledSuspend(t)

		zero := 0
		f.postBrokerHeartbeat(t, brokerAgentHeartbeat{
			Phase:           string(state.PhaseStopped),
			ContainerStatus: "Exited (0)",
			ExitCode:        &zero,
		})

		sseEvt := f.waitForSSEPhase(t, string(state.PhaseStopped))
		assert.False(t, sseEvt.SuppressIdleSuspendStopped)

		require.Eventually(t, func() bool {
			for _, n := range f.storedNotifications(t) {
				if n.Status == "STOPPED" {
					return true
				}
			}
			return false
		}, 2*time.Second, 25*time.Millisecond, "stalled auto-suspend heartbeat must notify STOPPED")
	})

	t.Run("idle suspend of harness_error still notifies STOPPED", func(t *testing.T) {
		f := setupIdleSuspendStoppedNotifyFixture(t, "harness-err", string(state.ActivityHarnessError))
		f.claimIdleSuspend(t)

		f.postContainerStatus(t, map[string]any{
			"phase": string(state.PhaseStopped),
		})

		sseEvt := f.waitForSSEPhase(t, string(state.PhaseStopped))
		assert.False(t, sseEvt.SuppressIdleSuspendStopped)

		require.Eventually(t, func() bool {
			for _, n := range f.storedNotifications(t) {
				if n.Status == "STOPPED" {
					return true
				}
			}
			return false
		}, 2*time.Second, 25*time.Millisecond, "idle suspend of harness_error must still notify STOPPED")
	})
}
