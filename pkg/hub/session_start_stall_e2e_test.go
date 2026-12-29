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
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/sessionstall"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/hooks/dialects"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/hooks/handlers"
	sciontoolhub "github.com/GoogleCloudPlatform/scion/pkg/sciontool/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/testutil"
)

// TestSessionStartStall_ClaudeHookEndToEnd exercises the Phase 1 vertical
// slice for ptone/scion#13099 end-to-end in-process:
//   - a claude-style hook harness starts (Phase=running, Activity=initializing)
//     and never emits SessionStart;
//   - sciontool's readiness-timeout report (ReadinessFailed=true,
//     ReadinessReason="session_start_timeout") transitions the Hub agent to
//     running/stalled with StalledFromActivity="initializing" and
//     StallReason="session_start_timeout";
//   - agentAcceptsInput returns false;
//   - a broker heartbeat reporting local Activity="initializing" preserves
//     stalled, StalledFromActivity, StallReason, and the sanitized detail;
//   - a container heartbeat with LiveWork{SuppressStall: true} does NOT clear
//     stalled while SessionConfirmedAt is nil;
//   - both agent-idle-suspend and auto_suspend_stalled skip the agent;
//   - NotificationDispatcher notifies the subscribed owner once (STALLED);
//   - a late SessionStart hook retracts stalled to working, clears
//     StalledFromActivity and StallReason, and sets SessionConfirmedAt;
//   - a late/duplicate ReadinessFailed report after SessionConfirmedAt is set
//     is ignored (does not re-stall).
func TestSessionStartStall_ClaudeHookEndToEnd(t *testing.T) {
	ctx := context.Background()
	testutil.ScrubHubEnv(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Cleanup(sciontoolhub.SetTokenHome(home))

	srv, s := testServer(t)
	setExperimentOverrides(t, srv, map[string]bool{
		experiments.SessionStartStallDetection: true,
		experiments.IdleSuspend:                true,
	})
	pub := NewChannelEventPublisher()
	t.Cleanup(pub.Close)
	srv.SetEventPublisher(pub)

	project := &store.Project{ID: api.NewUUID(), Name: "Session Stall E2E", Slug: "session-stall-e2e"}
	require.NoError(t, s.CreateProject(ctx, project))
	broker := &store.RuntimeBroker{
		ID: api.NewUUID(), Name: "Stall Broker", Slug: "stall-broker",
		Status: store.BrokerStatusOnline,
	}
	require.NoError(t, s.CreateRuntimeBroker(ctx, broker))
	require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID: project.ID, BrokerID: broker.ID, BrokerName: broker.Name, Status: store.BrokerStatusOnline,
	}))

	now := time.Now().UTC()
	watched := &store.Agent{
		ID: api.NewUUID(), Slug: "claude-stuck", Name: "claude-stuck", ProjectID: project.ID,
		Phase: string(state.PhaseRunning), Activity: string(state.ActivityInitializing),
		Message: "Agent started", LastActivityEvent: now.Add(-30 * time.Minute), LastSeen: now,
		RuntimeBrokerID: broker.ID,
		AppliedConfig:   &store.AgentAppliedConfig{HarnessConfig: "claude"},
	}
	require.NoError(t, s.CreateAgent(ctx, watched))

	subscriber := &store.Agent{
		ID: api.NewUUID(), Slug: "owner-agent", Name: "owner-agent", ProjectID: project.ID,
		Phase: string(state.PhaseRunning), Activity: string(state.ActivityWaitingForInput),
		LastActivityEvent: now, LastSeen: now, RuntimeBrokerID: broker.ID,
	}
	require.NoError(t, s.CreateAgent(ctx, subscriber))

	sub := newNotifySubscription(project.ID, store.SubscriberTypeAgent, subscriber.Slug, "test")
	sub.AgentID = watched.ID
	sub.CreatedAt = now.Add(-time.Minute)
	require.NoError(t, s.CreateNotificationSubscription(ctx, sub))

	recorder := &recordingDispatcher{}
	nd := NewNotificationDispatcher(s, pub, func() AgentDispatcher { return recorder }, slog.Default())
	nd.Start()
	t.Cleanup(nd.Stop)

	hubHTTP := httptest.NewServer(srv.Handler())
	t.Cleanup(hubHTTP.Close)
	t.Setenv("SCION_HUB_ENDPOINT", hubHTTP.URL)
	agentToken, err := srv.GenerateAgentToken(watched.ID, project.ID, nil, AgentRoleFull, nil)
	require.NoError(t, err)
	t.Setenv("SCION_AUTH_TOKEN", agentToken)
	t.Setenv("SCION_AGENT_ID", watched.ID)
	t.Setenv("SCION_INITIAL_TASK", "1")
	require.NoError(t, os.WriteFile(filepath.Join(home, "agent-info.json"),
		[]byte(`{"phase":"running","activity":"initializing","detail":{"message":"Agent started"}}`), 0o644))

	scClient, err := sciontoolhub.NewClient()
	require.NoError(t, err)
	require.True(t, scClient.IsConfigured())

	apiClient, err := hubclient.New(hubHTTP.URL, hubclient.WithDevToken(testDevToken))
	require.NoError(t, err)

	// 1. Readiness deadline expires without SessionStart: sciontool reports
	// ReadinessFailed while keeping local activity initializing.
	require.NoError(t, scClient.UpdateStatus(ctx, sciontoolhub.StatusUpdate{
		Phase:           state.PhaseRunning,
		Activity:        state.ActivityInitializing,
		Status:          "initializing",
		ReadinessFailed: true,
		ReadinessReason: sessionstall.ReasonSessionStartTimeout,
		Message:         "\x1b[33mSign in to continue\x1b[0m\x00",
	}))

	stored, err := s.GetAgent(ctx, watched.ID)
	require.NoError(t, err)
	assert.Equal(t, string(state.PhaseRunning), stored.Phase)
	assert.Equal(t, string(state.ActivityStalled), stored.Activity)
	assert.Equal(t, string(state.ActivityInitializing), stored.StalledFromActivity)
	require.NotNil(t, stored.StallReason)
	assert.Equal(t, sessionstall.ReasonSessionStartTimeout, *stored.StallReason)
	assert.Nil(t, stored.SessionConfirmedAt)
	assert.Equal(t, "Sign in to continue", stored.Message)
	assert.False(t, agentAcceptsInput(stored), "session-stalled agent must not accept input")

	// Also verify hubclient sees stallReason.
	gotClient, err := apiClient.Agents().Get(ctx, watched.ID)
	require.NoError(t, err)
	assert.Equal(t, string(state.ActivityStalled), gotClient.Activity)
	assert.Equal(t, string(state.ActivityInitializing), gotClient.StalledFromActivity)
	require.NotNil(t, gotClient.StallReason)
	assert.Equal(t, sessionstall.ReasonSessionStartTimeout, *gotClient.StallReason)

	// 2. NotificationDispatcher delivers exactly one STALLED notice to the owner.
	require.Eventually(t, func() bool { return len(recorder.getCalls()) == 1 }, 5*time.Second, 20*time.Millisecond)
	assert.Equal(t, subscriber.Slug, recorder.getCalls()[0].Agent.Slug)
	assert.Contains(t, recorder.getCalls()[0].Message, "STALLED")
	notifs, err := s.GetNotifications(ctx, store.SubscriberTypeAgent, subscriber.Slug, false)
	require.NoError(t, err)
	require.Len(t, notifs, 1)
	assert.Equal(t, NotificationStatusStalled, notifs[0].Status)

	// 3. Broker heartbeat reporting local initializing preserves stalled,
	// StalledFromActivity, StallReason, and sanitized detail message.
	hbBody, err := json.Marshal(BrokerHeartbeatRequest{
		Status: store.BrokerStatusOnline,
		Projects: []ProjectHeartbeat{
			{
				ProjectID: project.ID,
				Agents: []AgentHeartbeat{
					{
						Slug:            watched.Slug,
						Phase:           string(state.PhaseRunning),
						Activity:        string(state.ActivityInitializing),
						ContainerStatus: "Up 2 minutes",
						Detail:          &api.AgentDetail{Message: "Agent started"},
					},
				},
			},
		},
	})
	require.NoError(t, err)
	hbReq := httptest.NewRequest(http.MethodPost, "/api/v1/runtime-brokers/"+broker.ID+"/heartbeat", bytes.NewReader(hbBody))
	hbReq.Header.Set("Content-Type", "application/json")
	hbReq.Header.Set("Authorization", "Bearer "+testDevToken)
	hbRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(hbRec, hbReq)
	require.Equal(t, http.StatusOK, hbRec.Code, hbRec.Body.String())

	stored, err = s.GetAgent(ctx, watched.ID)
	require.NoError(t, err)
	assert.Equal(t, string(state.ActivityStalled), stored.Activity)
	assert.Equal(t, string(state.ActivityInitializing), stored.StalledFromActivity)
	require.NotNil(t, stored.StallReason)
	assert.Equal(t, sessionstall.ReasonSessionStartTimeout, *stored.StallReason)
	assert.Equal(t, "Sign in to continue", stored.Message)

	// 4. Container heartbeat with LiveWork{SuppressStall: true} does NOT
	// un-stall while StalledFromActivity == initializing and SessionConfirmedAt == nil.
	require.NoError(t, s.UpdateAgentStatus(ctx, watched.ID, store.AgentStatusUpdate{
		Heartbeat: true,
		LiveWork: &store.LiveWork{
			Kind:          store.LiveWorkKindForeground,
			SuppressStall: true,
		},
	}))
	stored, err = s.GetAgent(ctx, watched.ID)
	require.NoError(t, err)
	assert.Equal(t, string(state.ActivityStalled), stored.Activity)
	assert.Equal(t, string(state.ActivityInitializing), stored.StalledFromActivity)
	require.NotNil(t, stored.StallReason)
	assert.Equal(t, sessionstall.ReasonSessionStartTimeout, *stored.StallReason)

	// 5. Auto-suspend exclusion: both agent-idle-suspend and auto_suspend_stalled
	// must skip the session-stalled agent even when far past thresholds.
	future := time.Now().UTC().Add(2 * time.Hour)
	idleClaim, err := s.ClaimIdleSuspend(ctx, watched.ID, store.IdleSuspendClaimParams{
		Now:                future,
		IdleCutoff:         future.Add(-15 * time.Minute),
		HeartbeatCutoff:    time.Now().UTC().Add(-time.Hour),
		LiveCutoff:         future.Add(-90 * time.Second),
		RecentActivityCut:  future.Add(-15 * time.Minute),
		LeaseDuration:      2 * time.Minute,
		EligibleActivities: state.SuspendEligibleActivities(),
	})
	require.NoError(t, err)
	assert.False(t, idleClaim.Claimed, "agent-idle-suspend must skip session-stalled agent")

	stalledClaim, err := s.ClaimStalledAutoSuspend(ctx, watched.ID, store.StalledAutoSuspendClaimParams{
		Now:             future,
		HeartbeatCutoff: time.Now().UTC().Add(-time.Hour),
		LiveCutoff:      future.Add(-90 * time.Second),
		LeaseDuration:   2 * time.Minute,
	})
	require.NoError(t, err)
	assert.False(t, stalledClaim.Claimed, "auto_suspend_stalled must skip StalledFromActivity==initializing")

	// 6. Late SessionStart fires via real claude dialect -> StatusHandler -> HubHandler:
	// retracts stalled -> working, clears StalledFromActivity & StallReason,
	// and stamps SessionConfirmedAt.
	statusHandler := handlers.NewStatusHandler()
	hubHandler := handlers.NewHubHandler()
	require.NotNil(t, hubHandler)
	claudeDialect := dialects.NewClaudeDialect()
	ev, err := claudeDialect.Parse(map[string]interface{}{
		"hook_event_name": "SessionStart",
		"session_id":      "claude-sess-1",
		"source":          "startup",
	})
	require.NoError(t, err)
	require.NoError(t, statusHandler.Handle(ev))
	require.NoError(t, hubHandler.Handle(ev))

	stored, err = s.GetAgent(ctx, watched.ID)
	require.NoError(t, err)
	assert.Equal(t, string(state.ActivityWorking), stored.Activity)
	assert.Empty(t, stored.StalledFromActivity)
	assert.Nil(t, stored.StallReason)
	require.NotNil(t, stored.SessionConfirmedAt)
	assert.True(t, agentAcceptsInput(stored))

	// 7. Late-arrival race: a stale ReadinessFailed report after
	// SessionConfirmedAt is set must be ignored and not re-stall the agent.
	require.NoError(t, scClient.UpdateStatus(ctx, sciontoolhub.StatusUpdate{
		Phase:           state.PhaseRunning,
		Activity:        state.ActivityInitializing,
		Status:          "initializing",
		ReadinessFailed: true,
		ReadinessReason: sessionstall.ReasonSessionStartTimeout,
		Message:         "late timeout",
	}))
	stored, err = s.GetAgent(ctx, watched.ID)
	require.NoError(t, err)
	assert.Equal(t, string(state.ActivityWorking), stored.Activity)
	assert.Nil(t, stored.StallReason)
	require.NotNil(t, stored.SessionConfirmedAt)

	// 8. Native Suspender restore (suspended -> starting) preserves
	// SessionConfirmedAt; fresh start (stopped -> starting) clears it.
	require.NoError(t, s.UpdateAgentStatus(ctx, watched.ID, store.AgentStatusUpdate{
		Phase:         string(state.PhaseSuspended),
		SuspendReason: string(state.SuspendReasonUser),
	}))
	require.NoError(t, s.UpdateAgentStatus(ctx, watched.ID, store.AgentStatusUpdate{
		Phase: string(state.PhaseStarting),
	}))
	stored, err = s.GetAgent(ctx, watched.ID)
	require.NoError(t, err)
	assert.NotNil(t, stored.SessionConfirmedAt, "suspended -> starting must preserve SessionConfirmedAt for native Suspender restore")

	require.NoError(t, s.UpdateAgentStatus(ctx, watched.ID, store.AgentStatusUpdate{
		Phase: string(state.PhaseStopped),
	}))
	require.NoError(t, s.UpdateAgentStatus(ctx, watched.ID, store.AgentStatusUpdate{
		Phase: string(state.PhaseStarting),
	}))
	stored, err = s.GetAgent(ctx, watched.ID)
	require.NoError(t, err)
	assert.Nil(t, stored.SessionConfirmedAt, "stopped -> starting must clear SessionConfirmedAt")
}
