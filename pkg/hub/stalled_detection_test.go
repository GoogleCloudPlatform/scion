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
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
)

func setupStalledTestServer(t *testing.T) (*Server, store.Store, *trackingEventPublisher) {
	t.Helper()

	s, err := newTestStore(t, ":memory:")
	if err != nil {
		t.Fatalf("failed to create test store: %v", err)
	}

	ep := &trackingEventPublisher{}

	srv := &Server{
		store:  s,
		events: ep,
		config: ServerConfig{
			StalledThreshold: 5 * time.Minute,
		},
	}

	return srv, s, ep
}

func TestAgentStalledDetectionHandler_MarksStalledAgents(t *testing.T) {
	srv, s, ep := setupStalledTestServer(t)
	ctx := context.Background()

	project := &store.Project{
		ID:   api.NewUUID(),
		Name: "Stalled Detection Project",
		Slug: "stalled-detect-project",
	}
	if err := s.CreateProject(ctx, project); err != nil {
		t.Fatalf("failed to create project: %v", err)
	}

	// Create a running agent with stale activity but recent heartbeat
	agent := &store.Agent{
		ID:        api.NewUUID(),
		Slug:      "stalled-runner",
		Name:      "Stalled Runner",
		Template:  "claude",
		ProjectID: project.ID,
		Phase:     string(state.PhaseCreated),
	}
	if err := s.CreateAgent(ctx, agent); err != nil {
		t.Fatalf("failed to create agent: %v", err)
	}

	// Set to running with an activity
	if err := s.UpdateAgentStatus(ctx, agent.ID, store.AgentStatusUpdate{
		Phase:    string(state.PhaseRunning),
		Activity: string(state.ActivityThinking),
	}); err != nil {
		t.Fatalf("failed to update agent status: %v", err)
	}

	// Make activity stale (past the 20m thinking cap) but keep heartbeat recent
	staleActivity := time.Now().Add(-25 * time.Minute)
	recentHB := time.Now().Add(-30 * time.Second)
	db := s.(*entadapter.CompositeStore).DB()
	if _, err := db.ExecContext(ctx,
		"UPDATE agents SET last_activity_event = ?, last_seen = ? WHERE id = ?",
		staleActivity, recentHB, agent.ID); err != nil {
		t.Fatalf("failed to set stale activity: %v", err)
	}

	// Run the handler
	handler := srv.agentStalledDetectionHandler()
	handler(ctx)

	// Verify the agent was marked stalled and an event was published
	published := ep.publishedAgents()
	if len(published) != 1 {
		t.Fatalf("expected 1 published event, got %d", len(published))
	}
	if published[0].Activity != string(state.ActivityStalled) {
		t.Errorf("published agent activity = %q, want %q", published[0].Activity, string(state.ActivityStalled))
	}

	// Verify via store
	a, err := s.GetAgent(ctx, agent.ID)
	if err != nil {
		t.Fatalf("failed to get agent: %v", err)
	}
	if a.Activity != string(state.ActivityStalled) {
		t.Errorf("agent activity = %q, want %q", a.Activity, string(state.ActivityStalled))
	}
	// Verify stalled_from_activity records the pre-stall activity
	if a.StalledFromActivity != string(state.ActivityThinking) {
		t.Errorf("stalled_from_activity = %q, want %q", a.StalledFromActivity, string(state.ActivityThinking))
	}
}

func TestAgentStalledDetectionHandler_NoStalledAgents(t *testing.T) {
	srv, _, ep := setupStalledTestServer(t)
	ctx := context.Background()

	handler := srv.agentStalledDetectionHandler()
	handler(ctx)

	published := ep.publishedAgents()
	if len(published) != 0 {
		t.Errorf("expected 0 published events, got %d", len(published))
	}
}

func TestAgentStalledDetectionHandler_ClearedByActivityEvent(t *testing.T) {
	srv, s, ep := setupStalledTestServer(t)
	ctx := context.Background()

	project := &store.Project{
		ID:   api.NewUUID(),
		Name: "Recovery Stalled Project",
		Slug: "recovery-stalled-project",
	}
	if err := s.CreateProject(ctx, project); err != nil {
		t.Fatalf("failed to create project: %v", err)
	}

	agent := &store.Agent{
		ID:        api.NewUUID(),
		Slug:      "stalled-recovery",
		Name:      "Stalled Recovery",
		Template:  "claude",
		ProjectID: project.ID,
		Phase:     string(state.PhaseCreated),
	}
	if err := s.CreateAgent(ctx, agent); err != nil {
		t.Fatalf("failed to create agent: %v", err)
	}

	// Set to running+stalled
	if err := s.UpdateAgentStatus(ctx, agent.ID, store.AgentStatusUpdate{
		Phase:    string(state.PhaseRunning),
		Activity: string(state.ActivityStalled),
	}); err != nil {
		t.Fatalf("failed to update agent status: %v", err)
	}

	// Simulate an activity event arriving (agent recovered)
	if err := s.UpdateAgentStatus(ctx, agent.ID, store.AgentStatusUpdate{
		Activity: string(state.ActivityThinking),
	}); err != nil {
		t.Fatalf("failed to send recovery activity: %v", err)
	}

	// Run stalled detection — should not re-stall since activity is now fresh
	handler := srv.agentStalledDetectionHandler()
	handler(ctx)

	published := ep.publishedAgents()
	if len(published) != 0 {
		t.Errorf("expected 0 published events (agent recovered), got %d", len(published))
	}

	// Verify agent is still thinking
	a, err := s.GetAgent(ctx, agent.ID)
	if err != nil {
		t.Fatalf("failed to get agent: %v", err)
	}
	if a.Activity != string(state.ActivityThinking) {
		t.Errorf("agent activity = %q, want %q", a.Activity, string(state.ActivityThinking))
	}
}

func TestAgentStalledDetectionHandler_StalledFromActivityIsPreserved(t *testing.T) {
	srv, s, _ := setupStalledTestServer(t)
	ctx := context.Background()

	project := &store.Project{
		ID:   api.NewUUID(),
		Name: "Stalled Preserved Project",
		Slug: "stalled-preserved-project",
	}
	if err := s.CreateProject(ctx, project); err != nil {
		t.Fatalf("failed to create project: %v", err)
	}

	agent := &store.Agent{
		ID:        api.NewUUID(),
		Slug:      "stalled-preserved",
		Name:      "Stalled Preserved",
		Template:  "claude",
		ProjectID: project.ID,
		Phase:     string(state.PhaseCreated),
	}
	if err := s.CreateAgent(ctx, agent); err != nil {
		t.Fatalf("failed to create agent: %v", err)
	}

	// Set to running with executing activity
	if err := s.UpdateAgentStatus(ctx, agent.ID, store.AgentStatusUpdate{
		Phase:    string(state.PhaseRunning),
		Activity: string(state.ActivityExecuting),
	}); err != nil {
		t.Fatalf("failed to update agent status: %v", err)
	}

	// Make activity stale but keep heartbeat recent
	staleActivity := time.Now().Add(-10 * time.Minute)
	recentHB := time.Now().Add(-30 * time.Second)
	db := s.(*entadapter.CompositeStore).DB()
	if _, err := db.ExecContext(ctx,
		"UPDATE agents SET last_activity_event = ?, last_seen = ? WHERE id = ?",
		staleActivity, recentHB, agent.ID); err != nil {
		t.Fatalf("failed to set stale activity: %v", err)
	}

	// Run stalled detection
	handler := srv.agentStalledDetectionHandler()
	handler(ctx)

	// Verify stalled_from_activity is set to the pre-stall activity
	a, err := s.GetAgent(ctx, agent.ID)
	if err != nil {
		t.Fatalf("failed to get agent: %v", err)
	}
	if a.Activity != string(state.ActivityStalled) {
		t.Errorf("agent activity = %q, want %q", a.Activity, string(state.ActivityStalled))
	}
	if a.StalledFromActivity != string(state.ActivityExecuting) {
		t.Errorf("stalled_from_activity = %q, want %q", a.StalledFromActivity, string(state.ActivityExecuting))
	}

	// Now simulate recovery: update to a new activity
	if err := s.UpdateAgentStatus(ctx, agent.ID, store.AgentStatusUpdate{
		Activity: string(state.ActivityThinking),
	}); err != nil {
		t.Fatalf("failed to send recovery activity: %v", err)
	}

	// Verify stalled_from_activity is cleared on recovery
	a, err = s.GetAgent(ctx, agent.ID)
	if err != nil {
		t.Fatalf("failed to get agent after recovery: %v", err)
	}
	if a.Activity != string(state.ActivityThinking) {
		t.Errorf("agent activity = %q, want %q", a.Activity, string(state.ActivityThinking))
	}
	if a.StalledFromActivity != "" {
		t.Errorf("stalled_from_activity = %q, want empty after recovery", a.StalledFromActivity)
	}
}

func TestAgentStalledDetectionHandler_BlockedAgentNotStalled(t *testing.T) {
	srv, s, ep := setupStalledTestServer(t)
	ctx := context.Background()

	project := &store.Project{
		ID:   api.NewUUID(),
		Name: "Blocked Not Stalled Project",
		Slug: "blocked-not-stalled-project",
	}
	if err := s.CreateProject(ctx, project); err != nil {
		t.Fatalf("failed to create project: %v", err)
	}

	agent := &store.Agent{
		ID:        api.NewUUID(),
		Slug:      "blocked-agent",
		Name:      "Blocked Agent",
		Template:  "claude",
		ProjectID: project.ID,
		Phase:     string(state.PhaseCreated),
	}
	if err := s.CreateAgent(ctx, agent); err != nil {
		t.Fatalf("failed to create agent: %v", err)
	}

	// Set to running with blocked activity (agent is waiting for a child agent)
	if err := s.UpdateAgentStatus(ctx, agent.ID, store.AgentStatusUpdate{
		Phase:    string(state.PhaseRunning),
		Activity: string(state.ActivityBlocked),
	}); err != nil {
		t.Fatalf("failed to update agent status: %v", err)
	}

	// Make activity stale but keep heartbeat recent (simulates long wait for child agent)
	staleActivity := time.Now().Add(-10 * time.Minute)
	recentHB := time.Now().Add(-30 * time.Second)
	db := s.(*entadapter.CompositeStore).DB()
	if _, err := db.ExecContext(ctx,
		"UPDATE agents SET last_activity_event = ?, last_seen = ? WHERE id = ?",
		staleActivity, recentHB, agent.ID); err != nil {
		t.Fatalf("failed to set stale activity: %v", err)
	}

	// Run stalled detection — should NOT mark this agent as stalled
	handler := srv.agentStalledDetectionHandler()
	handler(ctx)

	published := ep.publishedAgents()
	if len(published) != 0 {
		t.Errorf("expected 0 published events (blocked agent should not be stalled), got %d", len(published))
	}

	// Verify agent is still blocked
	a, err := s.GetAgent(ctx, agent.ID)
	if err != nil {
		t.Fatalf("failed to get agent: %v", err)
	}
	if a.Activity != string(state.ActivityBlocked) {
		t.Errorf("agent activity = %q, want %q", a.Activity, string(state.ActivityBlocked))
	}
}

func TestAgentStalledDetectionHandler_IdleAgentMarkedStalled(t *testing.T) {
	srv, s, ep := setupStalledTestServer(t)
	ctx := context.Background()

	project := &store.Project{
		ID:   api.NewUUID(),
		Name: "Idle Stalled Project",
		Slug: "working-stalled-project",
	}
	if err := s.CreateProject(ctx, project); err != nil {
		t.Fatalf("failed to create project: %v", err)
	}

	agent := &store.Agent{
		ID:        api.NewUUID(),
		Slug:      "working-agent",
		Name:      "Idle Agent",
		Template:  "claude",
		ProjectID: project.ID,
		Phase:     string(state.PhaseCreated),
	}
	if err := s.CreateAgent(ctx, agent); err != nil {
		t.Fatalf("failed to create agent: %v", err)
	}

	// Set to running with working activity
	if err := s.UpdateAgentStatus(ctx, agent.ID, store.AgentStatusUpdate{
		Phase:    string(state.PhaseRunning),
		Activity: string(state.ActivityWorking),
	}); err != nil {
		t.Fatalf("failed to update agent status: %v", err)
	}

	// Make activity stale but keep heartbeat recent (process alive but stuck at working)
	staleActivity := time.Now().Add(-10 * time.Minute)
	recentHB := time.Now().Add(-30 * time.Second)
	db := s.(*entadapter.CompositeStore).DB()
	if _, err := db.ExecContext(ctx,
		"UPDATE agents SET last_activity_event = ?, last_seen = ? WHERE id = ?",
		staleActivity, recentHB, agent.ID); err != nil {
		t.Fatalf("failed to set stale activity: %v", err)
	}

	// Run stalled detection — should mark this working agent as stalled
	handler := srv.agentStalledDetectionHandler()
	handler(ctx)

	published := ep.publishedAgents()
	if len(published) != 1 {
		t.Fatalf("expected 1 published event (working agent should be stalled), got %d", len(published))
	}
	if published[0].Activity != string(state.ActivityStalled) {
		t.Errorf("published agent activity = %q, want %q", published[0].Activity, string(state.ActivityStalled))
	}

	// Verify via store
	a, err := s.GetAgent(ctx, agent.ID)
	if err != nil {
		t.Fatalf("failed to get agent: %v", err)
	}
	if a.Activity != string(state.ActivityStalled) {
		t.Errorf("agent activity = %q, want %q", a.Activity, string(state.ActivityStalled))
	}
	if a.StalledFromActivity != string(state.ActivityWorking) {
		t.Errorf("stalled_from_activity = %q, want %q", a.StalledFromActivity, string(state.ActivityWorking))
	}
}

func TestNew_DefaultsStalledThresholdWhenZero(t *testing.T) {
	s, err := newTestStore(t, ":memory:")
	if err != nil {
		t.Fatalf("failed to create test store: %v", err)
	}

	// Create server with zero StalledThreshold (simulates cmd/server.go omission)
	srv, err := newTestHubServer(t, ServerConfig{}, s)
	if err != nil {
		t.Fatalf("New() failed: %v", err)
	}
	defaultThreshold := DefaultServerConfig().StalledThreshold
	if srv.config.StalledThreshold != defaultThreshold {
		t.Errorf("StalledThreshold = %v, want %v", srv.config.StalledThreshold, defaultThreshold)
	}
}

func TestNew_ClampsStalledThresholdBelowMinimum(t *testing.T) {
	s, err := newTestStore(t, ":memory:")
	if err != nil {
		t.Fatalf("failed to create test store: %v", err)
	}

	// Create server with StalledThreshold below the 2-minute minimum.
	srv, err := newTestHubServer(t, ServerConfig{StalledThreshold: 30 * time.Second}, s)
	if err != nil {
		t.Fatalf("New() failed: %v", err)
	}
	defaultThreshold := DefaultServerConfig().StalledThreshold
	if srv.config.StalledThreshold != defaultThreshold {
		t.Errorf("StalledThreshold = %v, want %v (should clamp to default)",
			srv.config.StalledThreshold, defaultThreshold)
	}
}

func TestNew_PreservesValidStalledThreshold(t *testing.T) {
	s, err := newTestStore(t, ":memory:")
	if err != nil {
		t.Fatalf("failed to create test store: %v", err)
	}

	// Create server with a valid StalledThreshold (>= 2 minutes).
	srv, err := newTestHubServer(t, ServerConfig{StalledThreshold: 10 * time.Minute}, s)
	if err != nil {
		t.Fatalf("New() failed: %v", err)
	}
	if srv.config.StalledThreshold != 10*time.Minute {
		t.Errorf("StalledThreshold = %v, want %v", srv.config.StalledThreshold, 10*time.Minute)
	}
}

func TestAgentStalledDetectionHandler_AutoSuspendDisabled(t *testing.T) {
	srv, s, ep := setupStalledTestServer(t)
	ctx := context.Background()

	project := &store.Project{
		ID:   api.NewUUID(),
		Name: "AutoSuspend Disabled Project",
		Slug: "autosuspend-disabled-project",
	}
	if err := s.CreateProject(ctx, project); err != nil {
		t.Fatalf("failed to create project: %v", err)
	}

	agent := &store.Agent{
		ID:        api.NewUUID(),
		Slug:      "autosuspend-disabled-agent",
		Name:      "AutoSuspend Disabled Agent",
		Template:  "claude",
		ProjectID: project.ID,
		Phase:     string(state.PhaseCreated),
	}
	if err := s.CreateAgent(ctx, agent); err != nil {
		t.Fatalf("failed to create agent: %v", err)
	}

	if err := s.UpdateAgentStatus(ctx, agent.ID, store.AgentStatusUpdate{
		Phase:    string(state.PhaseRunning),
		Activity: string(state.ActivityThinking),
	}); err != nil {
		t.Fatalf("failed to update agent status: %v", err)
	}

	staleActivity := time.Now().Add(-25 * time.Minute)
	recentHB := time.Now().Add(-30 * time.Second)
	db := s.(*entadapter.CompositeStore).DB()
	if _, err := db.ExecContext(ctx,
		"UPDATE agents SET last_activity_event = ?, last_seen = ? WHERE id = ?",
		staleActivity, recentHB, agent.ID); err != nil {
		t.Fatalf("failed to set stale activity: %v", err)
	}

	// AutoSuspendStalled is false (default) — agent should be marked stalled but NOT suspended
	handler := srv.agentStalledDetectionHandler()
	handler(ctx)

	a, err := s.GetAgent(ctx, agent.ID)
	if err != nil {
		t.Fatalf("failed to get agent: %v", err)
	}
	if a.Activity != string(state.ActivityStalled) {
		t.Errorf("agent activity = %q, want %q", a.Activity, string(state.ActivityStalled))
	}
	if a.Phase != string(state.PhaseRunning) {
		t.Errorf("agent phase = %q, want %q (should NOT be suspended when auto-suspend disabled)",
			a.Phase, string(state.PhaseRunning))
	}

	// Exactly 1 event: the stall marking. No suspend event.
	published := ep.publishedAgents()
	if len(published) != 1 {
		t.Fatalf("expected 1 published event (stall only), got %d", len(published))
	}
}

func TestAgentStalledDetectionHandler_AutoSuspendEnabled(t *testing.T) {
	srv, s, ep := setupStalledTestServer(t)
	srv.config.AutoSuspendStalled = true
	ctx := context.Background()

	project := &store.Project{
		ID:   api.NewUUID(),
		Name: "AutoSuspend Enabled Project",
		Slug: "autosuspend-enabled-project",
	}
	if err := s.CreateProject(ctx, project); err != nil {
		t.Fatalf("failed to create project: %v", err)
	}

	agent := &store.Agent{
		ID:        api.NewUUID(),
		Slug:      "autosuspend-enabled-agent",
		Name:      "AutoSuspend Enabled Agent",
		Template:  "claude",
		ProjectID: project.ID,
		Phase:     string(state.PhaseCreated),
	}
	if err := s.CreateAgent(ctx, agent); err != nil {
		t.Fatalf("failed to create agent: %v", err)
	}

	if err := s.UpdateAgentStatus(ctx, agent.ID, store.AgentStatusUpdate{
		Phase:    string(state.PhaseRunning),
		Activity: string(state.ActivityThinking),
	}); err != nil {
		t.Fatalf("failed to update agent status: %v", err)
	}

	staleActivity := time.Now().Add(-25 * time.Minute)
	recentHB := time.Now().Add(-30 * time.Second)
	db := s.(*entadapter.CompositeStore).DB()
	if _, err := db.ExecContext(ctx,
		"UPDATE agents SET last_activity_event = ?, last_seen = ? WHERE id = ?",
		staleActivity, recentHB, agent.ID); err != nil {
		t.Fatalf("failed to set stale activity: %v", err)
	}

	// AutoSuspendStalled is true — agent should be stalled AND then auto-suspended
	// by the auto-suspend worker the tick hands it to.
	handler := srv.agentStalledDetectionHandler()
	handler(ctx)
	srv.waitAutoSuspendIdle()

	a, err := s.GetAgent(ctx, agent.ID)
	if err != nil {
		t.Fatalf("failed to get agent: %v", err)
	}
	if a.Phase != string(state.PhaseSuspended) {
		t.Errorf("agent phase = %q, want %q (should be suspended when auto-suspend enabled)",
			a.Phase, string(state.PhaseSuspended))
	}
	if a.ContainerStatus != "stopped" {
		t.Errorf("agent container_status = %q, want %q", a.ContainerStatus, "stopped")
	}

	// Should have 2 events: stall marking + suspend
	published := ep.publishedAgents()
	if len(published) != 2 {
		t.Fatalf("expected 2 published events (stall + suspend), got %d", len(published))
	}
}

func TestAgentStalledDetectionHandler_SchedulerIntegration(t *testing.T) {
	srv, s, _ := setupStalledTestServer(t)

	scheduler := NewScheduler(s, slog.Default())
	scheduler.tickInterval = 50 * time.Millisecond
	scheduler.MaxJitter = 0

	scheduler.RegisterRecurring("agent-stalled-detection", 1, srv.agentStalledDetectionHandler())

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	scheduler.Start(ctx)

	// Let it run a couple of ticks
	time.Sleep(130 * time.Millisecond)

	scheduler.Stop()
}

func TestAgentStalledDetectionHandler_NoHookSinceStartHintAndHeartbeatRetention(t *testing.T) {
	ctx := context.Background()
	srv, s := testServer(t)
	srv.config.StalledThreshold = 5 * time.Minute
	pub := NewChannelEventPublisher()
	t.Cleanup(pub.Close)
	srv.SetEventPublisher(pub)

	project := &store.Project{
		ID:   api.NewUUID(),
		Name: "No Hook Hint Project",
		Slug: "no-hook-hint-project",
	}
	if err := s.CreateProject(ctx, project); err != nil {
		t.Fatalf("failed to create project: %v", err)
	}
	broker := &store.RuntimeBroker{
		ID:     api.NewUUID(),
		Name:   "No Hook Hint Broker",
		Slug:   "no-hook-hint-broker",
		Status: store.BrokerStatusOnline,
	}
	if err := s.CreateRuntimeBroker(ctx, broker); err != nil {
		t.Fatalf("failed to create broker: %v", err)
	}

	staleStart := time.Now().Add(-10 * time.Minute).UTC()
	recentHB := time.Now().Add(-30 * time.Second).UTC()

	noHookAgent := &store.Agent{
		ID:                api.NewUUID(),
		Slug:              "no-hook-agent",
		Name:              "No Hook Agent",
		Template:          "claude",
		ProjectID:         project.ID,
		RuntimeBrokerID:   broker.ID,
		Phase:             string(state.PhaseRunning),
		Activity:          string(state.ActivityWorking),
		Message:           "Harness started",
		StartedAt:         staleStart,
		LastActivityEvent: staleStart.Add(8 * time.Second),
		LastSeen:          recentHB,
	}
	if err := s.CreateAgent(ctx, noHookAgent); err != nil {
		t.Fatalf("failed to create noHookAgent: %v", err)
	}

	activeThenStalled := &store.Agent{
		ID:                api.NewUUID(),
		Slug:              "active-then-stalled",
		Name:              "Active Then Stalled",
		Template:          "claude",
		ProjectID:         project.ID,
		RuntimeBrokerID:   broker.ID,
		Phase:             string(state.PhaseRunning),
		Activity:          string(state.ActivityWorking),
		Message:           "Ready",
		StartedAt:         staleStart,
		LastActivityEvent: staleStart.Add(2 * time.Minute),
		LastSeen:          recentHB,
	}
	if err := s.CreateAgent(ctx, activeThenStalled); err != nil {
		t.Fatalf("failed to create activeThenStalled: %v", err)
	}

	subscriber := &store.Agent{
		ID:                api.NewUUID(),
		Slug:              "owner-agent",
		Name:              "Owner Agent",
		ProjectID:         project.ID,
		RuntimeBrokerID:   broker.ID,
		Phase:             string(state.PhaseRunning),
		Activity:          string(state.ActivityBlocked),
		LastActivityEvent: time.Now(),
		LastSeen:          recentHB,
	}
	if err := s.CreateAgent(ctx, subscriber); err != nil {
		t.Fatalf("failed to create subscriber: %v", err)
	}

	for _, target := range []*store.Agent{noHookAgent, activeThenStalled} {
		sub := newNotifySubscription(project.ID, store.SubscriberTypeAgent, subscriber.Slug, "test")
		sub.AgentID = target.ID
		sub.CreatedAt = staleStart.Add(-time.Minute)
		if err := s.CreateNotificationSubscription(ctx, sub); err != nil {
			t.Fatalf("failed to create subscription for %s: %v", target.Slug, err)
		}
	}

	recorder := &recordingDispatcher{}
	nd := NewNotificationDispatcher(s, pub, func() AgentDispatcher { return recorder }, slog.Default())
	nd.Start()
	t.Cleanup(nd.Stop)

	srv.agentStalledDetectionHandler()(ctx)

	deadline := time.Now().Add(5 * time.Second)
	for len(recorder.getCalls()) < 2 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	calls := recorder.getCalls()
	if len(calls) != 2 {
		t.Fatalf("expected 2 notification dispatches, got %d", len(calls))
	}

	gotNoHook, err := s.GetAgent(ctx, noHookAgent.ID)
	if err != nil {
		t.Fatalf("failed to get noHookAgent: %v", err)
	}
	if gotNoHook.Activity != string(state.ActivityStalled) {
		t.Fatalf("noHookAgent activity = %q, want stalled", gotNoHook.Activity)
	}
	if gotNoHook.Message != state.StalledNoHookActivityHint {
		t.Errorf("noHookAgent message = %q, want %q", gotNoHook.Message, state.StalledNoHookActivityHint)
	}

	gotActive, err := s.GetAgent(ctx, activeThenStalled.ID)
	if err != nil {
		t.Fatalf("failed to get activeThenStalled: %v", err)
	}
	if gotActive.Activity != string(state.ActivityStalled) {
		t.Fatalf("activeThenStalled activity = %q, want stalled", gotActive.Activity)
	}
	if gotActive.Message != "Ready" {
		t.Errorf("activeThenStalled message = %q, want Ready (no startup hint)", gotActive.Message)
	}

	notifs, err := s.GetNotifications(ctx, store.SubscriberTypeAgent, subscriber.Slug, false)
	if err != nil {
		t.Fatalf("failed to list notifications: %v", err)
	}
	notifByAgent := map[string]string{}
	for _, n := range notifs {
		notifByAgent[n.AgentID] = n.Message
	}
	if msg := notifByAgent[noHookAgent.ID]; msg == "" || !strings.Contains(msg, state.StalledNoHookActivityHint) {
		t.Errorf("noHookAgent notification = %q, want substring %q", msg, state.StalledNoHookActivityHint)
	}
	if msg := notifByAgent[activeThenStalled.ID]; strings.Contains(msg, state.StalledNoHookActivityHint) || strings.Contains(msg, "Ready") {
		t.Errorf("activeThenStalled notification = %q, must not include startup hint or stale Ready", msg)
	}

	// A broker heartbeat repeating the stale pre-stall activity/message from
	// agent-info.json must not clobber the stall hint while still stalled.
	if code := sendHeartbeat(t, srv, broker.ID, project.ID, brokerAgentHeartbeat{
		Slug:     noHookAgent.Slug,
		Phase:    string(state.PhaseRunning),
		Activity: string(state.ActivityWorking),
		Message:  "Harness started",
	}); code != 200 {
		t.Fatalf("sendHeartbeat code = %d, want 200", code)
	}
	afterHB, err := s.GetAgent(ctx, noHookAgent.ID)
	if err != nil {
		t.Fatalf("failed to get noHookAgent after heartbeat: %v", err)
	}
	if afterHB.Activity != string(state.ActivityStalled) {
		t.Errorf("after heartbeat activity = %q, want stalled", afterHB.Activity)
	}
	if afterHB.Message != state.StalledNoHookActivityHint {
		t.Errorf("after heartbeat message = %q, want %q", afterHB.Message, state.StalledNoHookActivityHint)
	}

	// A routine heartbeat repeating the stale pre-stall activity with no phase,
	// activity, or exit transition must not overwrite agents.message on a
	// stalled agent either (ptone/scion#11061).
	if code := sendHeartbeat(t, srv, broker.ID, project.ID, brokerAgentHeartbeat{
		Slug:     activeThenStalled.Slug,
		Phase:    string(state.PhaseRunning),
		Activity: string(state.ActivityWorking),
		Message:  "Container detail updated",
	}); code != 200 {
		t.Fatalf("sendHeartbeat (activeThenStalled) code = %d, want 200", code)
	}
	afterActiveHB, err := s.GetAgent(ctx, activeThenStalled.ID)
	if err != nil {
		t.Fatalf("failed to get activeThenStalled after heartbeat: %v", err)
	}
	if afterActiveHB.Activity != string(state.ActivityStalled) {
		t.Errorf("activeThenStalled after heartbeat activity = %q, want stalled", afterActiveHB.Activity)
	}
	if afterActiveHB.Message != "Ready" {
		t.Errorf("activeThenStalled after routine heartbeat message = %q, want %q", afterActiveHB.Message, "Ready")
	}

	// A stalled agent that does NOT carry the startup hint still accepts
	// exempt AUTH_LOST heartbeat notices while remaining stalled.
	if code := sendHeartbeat(t, srv, broker.ID, project.ID, brokerAgentHeartbeat{
		Slug:     activeThenStalled.Slug,
		Phase:    string(state.PhaseRunning),
		Activity: string(state.ActivityWorking),
		Message:  "AUTH_LOST: token expired",
	}); code != 200 {
		t.Fatalf("sendHeartbeat (activeThenStalled AUTH_LOST) code = %d, want 200", code)
	}
	afterAuthLostHB, err := s.GetAgent(ctx, activeThenStalled.ID)
	if err != nil {
		t.Fatalf("failed to get activeThenStalled after AUTH_LOST heartbeat: %v", err)
	}
	if afterAuthLostHB.Activity != string(state.ActivityStalled) {
		t.Errorf("activeThenStalled after AUTH_LOST activity = %q, want stalled", afterAuthLostHB.Activity)
	}
	if afterAuthLostHB.Message != "AUTH_LOST: token expired" {
		t.Errorf("activeThenStalled after AUTH_LOST message = %q, want %q", afterAuthLostHB.Message, "AUTH_LOST: token expired")
	}
}

func TestAgentStalledDetectionHandler_ThinkingCutoff(t *testing.T) {
	srv, s, ep := setupStalledTestServer(t)
	ctx := context.Background()

	project := &store.Project{
		ID:   api.NewUUID(),
		Name: "Thinking Cutoff Project",
		Slug: "thinking-cutoff-project",
	}
	if err := s.CreateProject(ctx, project); err != nil {
		t.Fatalf("failed to create project: %v", err)
	}

	now := time.Now()
	recentHB := now.Add(-30 * time.Second)
	db := s.(*entadapter.CompositeStore).DB()

	mkAgent := func(slug, activity string, age time.Duration) *store.Agent {
		t.Helper()
		a := &store.Agent{
			ID:        api.NewUUID(),
			Slug:      slug,
			Name:      slug,
			Template:  "claude",
			ProjectID: project.ID,
			Phase:     string(state.PhaseCreated),
		}
		if err := s.CreateAgent(ctx, a); err != nil {
			t.Fatalf("failed to create agent %s: %v", slug, err)
		}
		if err := s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{
			Phase:    string(state.PhaseRunning),
			Activity: activity,
		}); err != nil {
			t.Fatalf("failed to update agent %s status: %v", slug, err)
		}
		if _, err := db.ExecContext(ctx,
			"UPDATE agents SET last_activity_event = ?, last_seen = ? WHERE id = ?",
			now.Add(-age), recentHB, a.ID); err != nil {
			t.Fatalf("failed to set timestamps for %s: %v", slug, err)
		}
		return a
	}

	thinkingUnderCap := mkAgent("thinking-6m", string(state.ActivityThinking), 6*time.Minute)
	thinkingNearCap := mkAgent("thinking-19m", string(state.ActivityThinking), 19*time.Minute)
	thinkingOverCap := mkAgent("thinking-21m", string(state.ActivityThinking), 21*time.Minute)
	workingStale := mkAgent("working-6m", string(state.ActivityWorking), 6*time.Minute)
	executingStale := mkAgent("executing-6m", string(state.ActivityExecuting), 6*time.Minute)

	srv.agentStalledDetectionHandler()(ctx)

	published := ep.publishedAgents()
	publishedIDs := make(map[string]bool, len(published))
	for _, a := range published {
		publishedIDs[a.ID] = true
	}

	for _, stay := range []*store.Agent{thinkingUnderCap, thinkingNearCap} {
		if publishedIDs[stay.ID] {
			t.Errorf("%s should not be marked stalled under the 20m thinking cap", stay.Slug)
		}
		got, err := s.GetAgent(ctx, stay.ID)
		if err != nil {
			t.Fatalf("failed to get %s: %v", stay.Slug, err)
		}
		if got.Activity != string(state.ActivityThinking) {
			t.Errorf("%s activity = %q, want %q", stay.Slug, got.Activity, string(state.ActivityThinking))
		}
	}

	for _, want := range []struct {
		agent *store.Agent
		from  state.Activity
	}{
		{thinkingOverCap, state.ActivityThinking},
		{workingStale, state.ActivityWorking},
		{executingStale, state.ActivityExecuting},
	} {
		if !publishedIDs[want.agent.ID] {
			t.Errorf("%s should have been marked stalled", want.agent.Slug)
		}
		got, err := s.GetAgent(ctx, want.agent.ID)
		if err != nil {
			t.Fatalf("failed to get %s: %v", want.agent.Slug, err)
		}
		if got.Activity != string(state.ActivityStalled) {
			t.Errorf("%s activity = %q, want %q", want.agent.Slug, got.Activity, string(state.ActivityStalled))
		}
		if got.StalledFromActivity != string(want.from) {
			t.Errorf("%s stalled_from_activity = %q, want %q", want.agent.Slug, got.StalledFromActivity, string(want.from))
		}
	}
}

func TestAgentStalledDetectionHandler_ThinkingThresholdRespectsHigherStalledThreshold(t *testing.T) {
	srv, s, _ := setupStalledTestServer(t)
	srv.config.StalledThreshold = 30 * time.Minute
	ctx := context.Background()

	project := &store.Project{
		ID:   api.NewUUID(),
		Name: "High Stalled Threshold Project",
		Slug: "high-stalled-threshold-project",
	}
	if err := s.CreateProject(ctx, project); err != nil {
		t.Fatalf("failed to create project: %v", err)
	}

	now := time.Now()
	recentHB := now.Add(-30 * time.Second)
	db := s.(*entadapter.CompositeStore).DB()

	mkThinking := func(slug string, age time.Duration) *store.Agent {
		t.Helper()
		a := &store.Agent{
			ID:        api.NewUUID(),
			Slug:      slug,
			Name:      slug,
			Template:  "claude",
			ProjectID: project.ID,
			Phase:     string(state.PhaseCreated),
		}
		if err := s.CreateAgent(ctx, a); err != nil {
			t.Fatalf("failed to create agent %s: %v", slug, err)
		}
		if err := s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{
			Phase:    string(state.PhaseRunning),
			Activity: string(state.ActivityThinking),
		}); err != nil {
			t.Fatalf("failed to update agent %s status: %v", slug, err)
		}
		if _, err := db.ExecContext(ctx,
			"UPDATE agents SET last_activity_event = ?, last_seen = ? WHERE id = ?",
			now.Add(-age), recentHB, a.ID); err != nil {
			t.Fatalf("failed to set timestamps for %s: %v", slug, err)
		}
		return a
	}

	underConfigured := mkThinking("thinking-25m", 25*time.Minute)
	overConfigured := mkThinking("thinking-31m", 31*time.Minute)

	srv.agentStalledDetectionHandler()(ctx)

	gotUnder, err := s.GetAgent(ctx, underConfigured.ID)
	if err != nil {
		t.Fatalf("failed to get underConfigured: %v", err)
	}
	if gotUnder.Activity != string(state.ActivityThinking) {
		t.Errorf("thinking-25m with StalledThreshold=30m: activity = %q, want %q",
			gotUnder.Activity, string(state.ActivityThinking))
	}

	gotOver, err := s.GetAgent(ctx, overConfigured.ID)
	if err != nil {
		t.Fatalf("failed to get overConfigured: %v", err)
	}
	if gotOver.Activity != string(state.ActivityStalled) {
		t.Errorf("thinking-31m with StalledThreshold=30m: activity = %q, want %q",
			gotOver.Activity, string(state.ActivityStalled))
	}
}

func TestAgentStalledDetectionHandler_ThinkingPastCapAutoSuspends(t *testing.T) {
	srv, s, ep := setupStalledTestServer(t)
	srv.config.AutoSuspendStalled = true
	ctx := context.Background()

	project := &store.Project{
		ID:   api.NewUUID(),
		Name: "Thinking AutoSuspend Project",
		Slug: "thinking-autosuspend-project",
	}
	if err := s.CreateProject(ctx, project); err != nil {
		t.Fatalf("failed to create project: %v", err)
	}

	now := time.Now()
	recentHB := now.Add(-30 * time.Second)
	db := s.(*entadapter.CompositeStore).DB()

	mkThinking := func(slug string, age time.Duration) *store.Agent {
		t.Helper()
		a := &store.Agent{
			ID:        api.NewUUID(),
			Slug:      slug,
			Name:      slug,
			Template:  "claude",
			ProjectID: project.ID,
			Phase:     string(state.PhaseCreated),
		}
		if err := s.CreateAgent(ctx, a); err != nil {
			t.Fatalf("failed to create agent %s: %v", slug, err)
		}
		if err := s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{
			Phase:    string(state.PhaseRunning),
			Activity: string(state.ActivityThinking),
		}); err != nil {
			t.Fatalf("failed to update agent %s status: %v", slug, err)
		}
		if _, err := db.ExecContext(ctx,
			"UPDATE agents SET last_activity_event = ?, last_seen = ? WHERE id = ?",
			now.Add(-age), recentHB, a.ID); err != nil {
			t.Fatalf("failed to set timestamps for %s: %v", slug, err)
		}
		return a
	}

	underCap := mkThinking("thinking-under-cap", 6*time.Minute)
	pastCap := mkThinking("thinking-past-cap", 21*time.Minute)

	srv.agentStalledDetectionHandler()(ctx)
	srv.waitAutoSuspendIdle()

	gotUnder, err := s.GetAgent(ctx, underCap.ID)
	if err != nil {
		t.Fatalf("failed to get underCap: %v", err)
	}
	if gotUnder.Phase != string(state.PhaseRunning) || gotUnder.Activity != string(state.ActivityThinking) {
		t.Errorf("underCap = (%q, %q), want (running, thinking)", gotUnder.Phase, gotUnder.Activity)
	}

	gotPast, err := s.GetAgent(ctx, pastCap.ID)
	if err != nil {
		t.Fatalf("failed to get pastCap: %v", err)
	}
	if gotPast.Phase != string(state.PhaseSuspended) {
		t.Errorf("pastCap phase = %q, want %q", gotPast.Phase, string(state.PhaseSuspended))
	}
	if gotPast.ContainerStatus != "stopped" {
		t.Errorf("pastCap container_status = %q, want %q", gotPast.ContainerStatus, "stopped")
	}
	if gotPast.SuspendReason != string(state.SuspendReasonStalled) {
		t.Errorf("pastCap suspend_reason = %q, want %q", gotPast.SuspendReason, string(state.SuspendReasonStalled))
	}

	// 2 events for pastCap (stall + suspend), 0 for underCap.
	published := ep.publishedAgents()
	if len(published) != 2 {
		t.Fatalf("expected 2 published events (stall + suspend for pastCap), got %d", len(published))
	}
}
