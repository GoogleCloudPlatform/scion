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

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestScheduler_DefersOverdueMessageAndWakeUntilDispatcherReady verifies that
// starting the scheduler with overdue scheduled-message and wake events before
// the dispatcher is wired defers their delivery until SetDispatcher is called,
// delivering each exactly once with no duplicate fires.
func TestScheduler_DefersOverdueMessageAndWakeUntilDispatcherReady(t *testing.T) {
	ctx := context.Background()
	srv, s, _, wakeTarget := createWakeDMFixtures(t, string(state.PhaseSuspended))
	srv.scheduler = NewScheduler(s, slog.Default())
	srv.scheduler.srv = srv
	srv.scheduler.MaxJitter = 0

	// Second target: already running, for a plain overdue scheduled message.
	msgTarget := &store.Agent{
		ID:              api.NewUUID(),
		Slug:            "sched-msg-target",
		Name:            "sched-msg-target",
		ProjectID:       wakeTarget.ProjectID,
		RuntimeBrokerID: wakeTarget.RuntimeBrokerID,
		Phase:           string(state.PhaseRunning),
		Activity:        string(state.ActivityIdle),
	}
	require.NoError(t, s.CreateAgent(ctx, msgTarget))

	u := wakeLifecycleUser(t, s, "sched-startup-user", wakeTarget.ProjectID, "agent.message", "agent.read", "agent.lifecycle")

	past := time.Now().UTC().Add(-2 * time.Minute)
	msgPayload, err := json.Marshal(MessageEventPayload{
		AgentID: msgTarget.ID,
		Message: "overdue scheduled message",
	})
	require.NoError(t, err)
	msgEvt := withSessionRevision(store.ScheduledEvent{
		ID:        api.NewUUID(),
		ProjectID: wakeTarget.ProjectID,
		EventType: "message",
		Payload:   string(msgPayload),
		FireAt:    past,
		Status:    store.ScheduledEventPending,
	}, u.ID)
	require.NoError(t, s.CreateScheduledEvent(ctx, &msgEvt))

	wakePayload, err := json.Marshal(MessageEventPayload{
		AgentID: wakeTarget.ID,
		Message: "overdue scheduled wake",
		Wake:    true,
	})
	require.NoError(t, err)
	wakeEvt := withSessionRevision(store.ScheduledEvent{
		ID:        api.NewUUID(),
		ProjectID: wakeTarget.ProjectID,
		EventType: "message",
		Payload:   string(wakePayload),
		FireAt:    past,
		Status:    store.ScheduledEventPending,
	}, u.ID)
	require.NoError(t, s.CreateScheduledEvent(ctx, &wakeEvt))

	// Start the scheduler BEFORE SetDispatcher is called.
	schedCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	srv.startScheduler(schedCtx)
	defer srv.scheduler.Stop()

	// Give any eager replay goroutines a chance to run; neither event may fail
	// while the dispatcher is still nil.
	time.Sleep(150 * time.Millisecond)
	for _, id := range []string{msgEvt.ID, wakeEvt.ID} {
		got, err := s.GetScheduledEvent(ctx, id)
		require.NoError(t, err)
		require.Equal(t, store.ScheduledEventPending, got.Status,
			"overdue event %s must stay pending until dispatcher is ready (error=%q)", id, got.Error)
	}

	// Simulate the resumed container reporting running once wake writes starting.
	go func() {
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			a, err := s.GetAgent(ctx, wakeTarget.ID)
			if err == nil && a.Phase == string(state.PhaseStarting) {
				_ = s.UpdateAgentStatus(ctx, wakeTarget.ID, store.AgentStatusUpdate{
					Phase: string(state.PhaseRunning), Activity: string(state.ActivityIdle),
				})
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
	}()

	// Wire the dispatcher (and call SetDispatcher a second time to verify no
	// duplicate fires across repeated wiring).
	disp := &wakeTrackingDispatcher{}
	srv.SetDispatcher(disp)
	srv.SetDispatcher(disp)

	// Wait for both overdue events to finalize as expired (delivered).
	require.Eventually(t, func() bool {
		g1, err1 := s.GetScheduledEvent(ctx, msgEvt.ID)
		g2, err2 := s.GetScheduledEvent(ctx, wakeEvt.ID)
		return err1 == nil && err2 == nil &&
			g1.Status == store.ScheduledEventExpired &&
			g2.Status == store.ScheduledEventExpired
	}, 10*time.Second, 25*time.Millisecond, "both overdue events must deliver once after dispatcher is wired")

	// Allow a brief settle window and confirm exact-once delivery.
	time.Sleep(100 * time.Millisecond)
	starts := disp.getStartCalls()
	require.Len(t, starts, 1, "wake target must be resumed exactly once")
	assert.Equal(t, wakeTarget.ID, starts[0].AgentID)

	msgs := disp.getMessageCalls()
	require.Len(t, msgs, 2, "both overdue messages must be delivered exactly once")
	seen := map[string]int{}
	for _, m := range msgs {
		seen[m.Message]++
	}
	assert.Equal(t, 1, seen["overdue scheduled message"])
	assert.Equal(t, 1, seen["overdue scheduled wake"])
}

// TestAutoSuspend_SkipsBeforeDispatcherReady verifies that internal
// auto-suspend does not run before the dispatcher is configured.
func TestAutoSuspend_SkipsBeforeDispatcherReady(t *testing.T) {
	ctx := context.Background()
	srv, s := testServer(t)

	// Enable idle_suspend experiment and server idle auto-suspend config.
	var active []experiments.Experiment
	for _, e := range experiments.Default().All() {
		if e.Name == experiments.IdleSuspend {
			e.Default = true
		}
		active = append(active, e)
	}
	reg, err := experiments.NewRegistry(active, nil)
	require.NoError(t, err)
	srv.mu.Lock()
	srv.experiments = reg
	srv.config.AutoSuspendIdle = true
	srv.config.IdleSuspendAfter = 15 * time.Minute
	srv.mu.Unlock()

	// Seed an idle-suspendable running agent on a broker.
	projID := api.NewUUID()
	require.NoError(t, s.CreateProject(ctx, &store.Project{
		ID:   projID,
		Name: "AutoSuspend Startup Project",
		Slug: "autosuspend-startup-project",
	}))
	brokerID := api.NewUUID()
	require.NoError(t, s.CreateRuntimeBroker(ctx, &store.RuntimeBroker{
		ID:     brokerID,
		Slug:   "autosuspend-broker",
		Name:   "autosuspend-broker",
		Status: store.BrokerStatusOnline,
	}))
	now := time.Now().UTC()
	pastGrace := now.Add(-30 * time.Minute)
	freshSeen := now.Add(-30 * time.Second)
	agent := &store.Agent{
		ID:              api.NewUUID(),
		Slug:            "idle-startup-agent",
		Name:            "idle-startup-agent",
		ProjectID:       projID,
		RuntimeBrokerID: brokerID,
		Phase:           string(state.PhaseRunning),
		Activity:        string(state.ActivityIdle),
		ActivitySince:   &pastGrace,
		LastSeen:        freshSeen,
		AppliedConfig: &store.AgentAppliedConfig{
			HarnessConfig: "claude",
		},
	}
	require.NoError(t, s.CreateAgent(ctx, agent))
	_, err = s.SetRunIntent(ctx, agent.ID, store.RunIntentRunning)
	require.NoError(t, err)
	db := s.(*entadapter.CompositeStore).DB()
	_, err = db.ExecContext(ctx,
		"UPDATE agents SET run_id = ?, activity = ?, activity_since = ?, last_seen = ? WHERE id = ?",
		"run-idle-startup", string(state.ActivityIdle), pastGrace, freshSeen, agent.ID,
	)
	require.NoError(t, err)

	logs := captureSlog(t)

	// Before SetDispatcher: auto-suspend must not run or log "dispatcher is nil".
	srv.agentIdleSuspendHandler()(ctx)
	srv.waitAutoSuspendIdle()

	assert.NotContains(t, logs.String(), "dispatcher is nil")
	got, err := s.GetAgent(ctx, agent.ID)
	require.NoError(t, err)
	assert.Equal(t, string(state.PhaseRunning), got.Phase)

	// Once the dispatcher is configured, auto-suspend runs normally.
	disp := &wakeTrackingDispatcher{}
	srv.SetDispatcher(disp)
	srv.agentIdleSuspendHandler()(ctx)
	srv.waitAutoSuspendIdle()

	got, err = s.GetAgent(ctx, agent.ID)
	require.NoError(t, err)
	assert.Equal(t, string(state.PhaseSuspended), got.Phase)
}

// TestReadyz_DispatcherAndWebChatStoreStartupLifecycle verifies that /readyz
// reports 503 while ExpectDispatcher or ExpectWebChatStore is pending, and
// turns 200 once configured (or when optional web chat store init fails).
func TestReadyz_DispatcherAndWebChatStoreStartupLifecycle(t *testing.T) {
	srv, _ := testServer(t)

	// Unconfigured test server: /readyz is 200.
	rec := doRequest(t, srv, http.MethodGet, "/readyz", nil)
	require.Equal(t, http.StatusOK, rec.Code)

	// ExpectDispatcher gates /readyz with 503 until SetDispatcher completes.
	ExpectDispatcher(srv)
	rec = doRequest(t, srv, http.MethodGet, "/readyz", nil)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code)
	var body map[string]string
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	assert.Equal(t, "not_ready", body["status"])
	assert.Equal(t, "dispatcher initializing", body["reason"])

	srv.SetDispatcher(&wakeTrackingDispatcher{})
	rec = doRequest(t, srv, http.MethodGet, "/readyz", nil)
	require.Equal(t, http.StatusOK, rec.Code)

	// ExpectWebChatStore gates /readyz with 503 until SetWebChatStore or
	// WebChatStoreInitFailed runs.
	ExpectWebChatStore(srv)
	rec = doRequest(t, srv, http.MethodGet, "/readyz", nil)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code)
	body = nil
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	assert.Equal(t, "not_ready", body["status"])
	assert.Equal(t, "web chat store initializing", body["reason"])

	WebChatStoreInitFailed(srv)
	rec = doRequest(t, srv, http.MethodGet, "/readyz", nil)
	require.Equal(t, http.StatusOK, rec.Code)
}

// TestMessageRoute_WaitsForExpectedDispatcherAtStartup verifies that a message
// dispatch arriving while ExpectDispatcher is pending waits for SetDispatcher
// and succeeds instead of returning 503 immediately, and unblocks promptly on
// shutdown if the dispatcher never arrives.
func TestMessageRoute_WaitsForExpectedDispatcherAtStartup(t *testing.T) {
	t.Run("waits for SetDispatcher and delivers", func(t *testing.T) {
		ctx := context.Background()
		srv, _, sender, target := createWakeDMFixtures(t, string(state.PhaseRunning))
		ExpectDispatcher(srv)

		disp := &wakeTrackingDispatcher{}
		go func() {
			time.Sleep(50 * time.Millisecond)
			srv.SetDispatcher(disp)
		}()

		dmErr := srv.checkDispatchAvailability(ctx, &AgentDMInput{
			SenderAgent: sender,
			TargetAgent: target,
		})
		require.Nil(t, dmErr, "message dispatch should wait for expected dispatcher instead of failing 503")
	})

	t.Run("unblocks immediately on BeginShutdown", func(t *testing.T) {
		ctx := context.Background()
		srv, _, sender, target := createWakeDMFixtures(t, string(state.PhaseRunning))
		ExpectDispatcher(srv)

		go func() {
			time.Sleep(30 * time.Millisecond)
			srv.BeginShutdown()
		}()

		dmErr := srv.checkDispatchAvailability(ctx, &AgentDMInput{
			SenderAgent: sender,
			TargetAgent: target,
		})
		require.NotNil(t, dmErr)
		assert.Equal(t, http.StatusServiceUnavailable, dmErr.HTTPStatus)
	})
}
