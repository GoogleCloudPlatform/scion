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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/sessionstall"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func TestSessionStartStall_OwnerFallbackAndDedup(t *testing.T) {
	ctx := context.Background()
	srv, s := testServer(t)

	projA := &store.Project{ID: api.NewUUID(), Name: "Stall Notify A", Slug: "stall-notify-a"}
	projB := &store.Project{ID: api.NewUUID(), Name: "Stall Notify B", Slug: "stall-notify-b"}
	require.NoError(t, s.CreateProject(ctx, projA))
	require.NoError(t, s.CreateProject(ctx, projB))
	broker := &store.RuntimeBroker{ID: api.NewUUID(), Name: "SN Broker", Slug: "sn-broker", Status: store.BrokerStatusOnline}
	require.NoError(t, s.CreateRuntimeBroker(ctx, broker))

	userCreatorID := api.NewUUID()
	createTestUserWithProjectRole(t, s, userCreatorID, "creator@example.com", projA.ID, store.ProjectRoleOwner)
	ownerFallbackUserID := api.NewUUID()
	createTestUserWithProjectRole(t, s, ownerFallbackUserID, "owner@example.com", projA.ID, store.ProjectRoleOwner)

	creatorAgent := setupBrokerTestAgent(t, s, projA.ID, "creator-agent", "running")
	crossProjAgent := setupBrokerTestAgent(t, s, projB.ID, "cross-proj-agent", "running")

	reason := sessionstall.ReasonSessionStartTimeout
	fixedNow := time.Date(2026, 12, 29, 19, 0, 0, 0, time.UTC)

	newStalledAgent := func(slug, createdBy, ownerID string) *store.Agent {
		ag := &store.Agent{
			ID:                api.NewUUID(),
			Slug:              slug,
			Name:              slug,
			ProjectID:         projA.ID,
			Phase:             string(state.PhaseRunning),
			Activity:          string(state.ActivityInitializing),
			Message:           "Agent started",
			CreatedBy:         createdBy,
			OwnerID:           ownerID,
			RuntimeBrokerID:   broker.ID,
			AppliedConfig:     &store.AgentAppliedConfig{HarnessConfig: "codex"},
			LastActivityEvent: fixedNow,
			LastSeen:          fixedNow,
		}
		require.NoError(t, s.CreateAgent(ctx, ag))
		require.NoError(t, s.UpdateAgentStatus(ctx, ag.ID, store.AgentStatusUpdate{
			Phase:               string(state.PhaseRunning),
			Activity:            string(state.ActivityStalled),
			StalledFromActivity: string(state.ActivityInitializing),
			StallReason:         &reason,
			Message:             "session_start_timeout: Please login @everyone `cmd`",
		}))
		updated, err := s.GetAgent(ctx, ag.ID)
		require.NoError(t, err)
		return updated
	}

	dispatchStallEvent := func(nd *NotificationDispatcher, ag *store.Agent) {
		evtData, err := json.Marshal(AgentStatusEvent{
			AgentID:   ag.ID,
			ProjectID: ag.ProjectID,
			Phase:     string(state.PhaseRunning),
			Activity:  string(state.ActivityStalled),
		})
		require.NoError(t, err)
		nd.handleEvent(Event{
			Subject: "project." + ag.ProjectID + ".agent.status",
			Data:    evtData,
		})
	}

	t.Run("experiment OFF produces zero fallback notification and preserves legacy STALLED format", func(t *testing.T) {
		recorder := &recordingDispatcher{}
		pub := NewChannelEventPublisher()
		t.Cleanup(pub.Close)
		nd := NewNotificationDispatcher(s, pub, func() AgentDispatcher { return recorder }, slog.Default())
		nd.sessionStartStallGateFn = func() bool { return false }
		nd.nowFn = func() time.Time { return fixedNow }

		// 1. No subscription (Notify=false): zero fallback notification when OFF.
		agNoSub := newStalledAgent("off-no-sub", userCreatorID, ownerFallbackUserID)
		dispatchStallEvent(nd, agNoSub)
		notifs, err := s.GetNotifications(ctx, store.SubscriberTypeUser, userCreatorID, false)
		require.NoError(t, err)
		assert.Empty(t, notifs, "experiment OFF must not send owner fallback notification")

		// 2. With subscription: legacy formatNotificationMessage is preserved (no scion look / pane tail).
		agWithSub := newStalledAgent("off-with-sub", userCreatorID, "")
		sub := newNotifySubscription(projA.ID, store.SubscriberTypeUser, userCreatorID, "test")
		sub.AgentID = agWithSub.ID
		sub.CreatedAt = fixedNow.Add(-time.Minute)
		require.NoError(t, s.CreateNotificationSubscription(ctx, sub))

		dispatchStallEvent(nd, agWithSub)
		notifs, err = s.GetNotifications(ctx, store.SubscriberTypeUser, userCreatorID, false)
		require.NoError(t, err)
		require.Len(t, notifs, 1)
		assert.Contains(t, notifs[0].Message, "off-with-sub has STALLED (was initializing)")
		assert.NotContains(t, notifs[0].Message, "scion look")
		assert.NotContains(t, notifs[0].Message, "Last pane lines (untrusted)")
	})

	t.Run("experiment ON notifies CreatedBy user, CreatedBy same-project agent, and falls back to OwnerID", func(t *testing.T) {
		recorder := &recordingDispatcher{}
		pub := NewChannelEventPublisher()
		t.Cleanup(pub.Close)
		nd := NewNotificationDispatcher(s, pub, func() AgentDispatcher { return recorder }, slog.Default())
		nd.sessionStartStallGateFn = func() bool { return true }
		nd.nowFn = func() time.Time { return fixedNow }

		// 1. Notify=false, CreatedBy = user -> user notified with formatted STALLED copy.
		agUser := newStalledAgent("on-user-creator", userCreatorID, "")
		dispatchStallEvent(nd, agUser)
		notifs, err := s.GetNotifications(ctx, store.SubscriberTypeUser, userCreatorID, false)
		require.NoError(t, err)
		var matched *store.Notification
		for i := range notifs {
			if notifs[i].AgentID == agUser.ID {
				matched = &notifs[i]
				break
			}
		}
		require.NotNil(t, matched, "CreatedBy user must receive fallback STALLED notification")
		assert.Equal(t, "STALLED", matched.Status)
		assert.Contains(t, matched.Message, "on-user-creator has STALLED (harness codex did not reach SessionStart within 90s; check auth or startup prompt). Inspect with `scion look on-user-creator`.")
		assert.Contains(t, matched.Message, "[Last pane lines (untrusted): \"Please login (at)everyone 'cmd'\"]")

		// 2. Notify=false, CreatedBy = same-project agent -> creator agent notified.
		agAgent := newStalledAgent("on-agent-creator", creatorAgent.ID, ownerFallbackUserID)
		dispatchStallEvent(nd, agAgent)
		require.Len(t, recorder.calls, 1)
		assert.Equal(t, creatorAgent.ID, recorder.calls[0].Agent.ID)
		assert.Contains(t, recorder.calls[0].Message, "scion look on-agent-creator")

		// 3. Notify=false, CreatedBy = cross-project agent -> skipped, falls back to OwnerID user!
		agCross := newStalledAgent("on-cross-proj-fallback", crossProjAgent.ID, ownerFallbackUserID)
		dispatchStallEvent(nd, agCross)
		assert.Len(t, recorder.calls, 1, "cross-project agent creator must never be notified")
		ownerNotifs, err := s.GetNotifications(ctx, store.SubscriberTypeUser, ownerFallbackUserID, false)
		require.NoError(t, err)
		require.Len(t, ownerNotifs, 1, "OwnerID fallback user must be notified when CreatedBy is cross-project")
		assert.Equal(t, agCross.ID, ownerNotifs[0].AgentID)

		// 4. Notify=false, CreatedBy empty -> falls back to OwnerID user.
		agEmptyCreator := newStalledAgent("on-empty-creator", "", ownerFallbackUserID)
		dispatchStallEvent(nd, agEmptyCreator)
		ownerNotifs, err = s.GetNotifications(ctx, store.SubscriberTypeUser, ownerFallbackUserID, false)
		require.NoError(t, err)
		assert.Len(t, ownerNotifs, 2, "OwnerID fallback user must be notified when CreatedBy is empty")

		// 5. Cross-scope dedup: creator already has matching subscription -> exactly 1 notification.
		agDedup := newStalledAgent("on-dedup", userCreatorID, "")
		sub := newNotifySubscription(projA.ID, store.SubscriberTypeUser, userCreatorID, "test")
		sub.AgentID = agDedup.ID
		sub.CreatedAt = fixedNow.Add(-time.Minute)
		require.NoError(t, s.CreateNotificationSubscription(ctx, sub))

		dispatchStallEvent(nd, agDedup)
		notifs, err = s.GetNotifications(ctx, store.SubscriberTypeUser, userCreatorID, false)
		require.NoError(t, err)
		dedupCount := 0
		for _, n := range notifs {
			if n.AgentID == agDedup.ID {
				dedupCount++
			}
		}
		assert.Equal(t, 1, dedupCount, "subscribed creator must receive exactly one STALLED notification (no duplicate fallback)")
	})

	_ = srv
}

func TestSessionStartStall_RestartFlapCooldown(t *testing.T) {
	ctx := context.Background()
	_, s := testServer(t)

	project := &store.Project{ID: api.NewUUID(), Name: "Flap Cooldown", Slug: "flap-cooldown"}
	require.NoError(t, s.CreateProject(ctx, project))
	broker := &store.RuntimeBroker{ID: api.NewUUID(), Name: "FC Broker", Slug: "fc-broker", Status: store.BrokerStatusOnline}
	require.NoError(t, s.CreateRuntimeBroker(ctx, broker))

	ownerID := api.NewUUID()
	createTestUserWithProjectRole(t, s, ownerID, "flap-owner@example.com", project.ID, store.ProjectRoleOwner)

	reason := sessionstall.ReasonSessionStartTimeout
	currentNow := time.Date(2026, 12, 29, 20, 0, 0, 0, time.UTC)

	pub := NewChannelEventPublisher()
	t.Cleanup(pub.Close)
	nd := NewNotificationDispatcher(s, pub, nil, slog.Default())
	nd.sessionStartStallGateFn = func() bool { return true }
	nd.nowFn = func() time.Time { return currentNow }

	// Unresolvable creator/owner with no subscribers must NOT consume cooldown.
	agUnresolved := &store.Agent{
		ID: api.NewUUID(), Slug: "flap-agent", Name: "flap-agent", ProjectID: project.ID,
		Phase: string(state.PhaseRunning), Activity: string(state.ActivityInitializing),
		CreatedBy: api.NewUUID(), RuntimeBrokerID: broker.ID,
		LastActivityEvent: currentNow, LastSeen: currentNow,
	}
	require.NoError(t, s.CreateAgent(ctx, agUnresolved))
	require.NoError(t, s.UpdateAgentStatus(ctx, agUnresolved.ID, store.AgentStatusUpdate{
		Phase:               string(state.PhaseRunning),
		Activity:            string(state.ActivityStalled),
		StalledFromActivity: string(state.ActivityInitializing),
		StallReason:         &reason,
		Message:             sessionstall.DefaultTimeoutMessage,
	}))

	sendStall := func(ag *store.Agent) {
		evtData, err := json.Marshal(AgentStatusEvent{
			AgentID: ag.ID, ProjectID: ag.ProjectID,
			Phase: string(state.PhaseRunning), Activity: string(state.ActivityStalled),
		})
		require.NoError(t, err)
		nd.handleEvent(Event{Subject: "project." + ag.ProjectID + ".agent.status", Data: evtData})
	}

	sendStall(agUnresolved)
	assert.False(t, nd.stallNotifyCooldown.IsActive(agUnresolved.ID, reason, currentNow),
		"unresolvable creator must not consume restart-flap cooldown")

	// Now assign a valid owner and simulate 3 stall episodes across restart flaps.
	agFetched, err := s.GetAgent(ctx, agUnresolved.ID)
	require.NoError(t, err)
	agFetched.OwnerID = ownerID
	require.NoError(t, s.UpdateAgent(ctx, agFetched))

	// Episode 1 at T0 -> notified.
	sendStall(agFetched)
	notifs, err := s.GetNotifications(ctx, store.SubscriberTypeUser, ownerID, false)
	require.NoError(t, err)
	require.Len(t, notifs, 1, "episode 1 must notify owner")

	// Simulate a restart cycle (starting -> running/initializing -> running/stalled)
	// so the store stamps a fresh ActivitySince on the agent row.
	restartAndStall := func() {
		require.NoError(t, s.UpdateAgentStatus(ctx, agFetched.ID, store.AgentStatusUpdate{
			Phase: string(state.PhaseStarting),
		}))
		require.NoError(t, s.UpdateAgentStatus(ctx, agFetched.ID, store.AgentStatusUpdate{
			Phase:    string(state.PhaseRunning),
			Activity: string(state.ActivityInitializing),
			Message:  "Agent started",
		}))
		time.Sleep(2 * time.Millisecond)
		require.NoError(t, s.UpdateAgentStatus(ctx, agFetched.ID, store.AgentStatusUpdate{
			Phase:               string(state.PhaseRunning),
			Activity:            string(state.ActivityStalled),
			StalledFromActivity: string(state.ActivityInitializing),
			StallReason:         &reason,
			Message:             sessionstall.DefaultTimeoutMessage,
		}))
	}

	// Episode 2 at T0 + 5m (new ActivitySince after restart) -> suppressed by 1h cooldown.
	currentNow = currentNow.Add(5 * time.Minute)
	restartAndStall()
	sendStall(agFetched)
	notifs, err = s.GetNotifications(ctx, store.SubscriberTypeUser, ownerID, false)
	require.NoError(t, err)
	assert.Len(t, notifs, 1, "episode 2 within 1h cooldown must be suppressed")

	// Episode 3 at T0 + 61m (past 1h cooldown) -> notified again.
	currentNow = currentNow.Add(56 * time.Minute)
	restartAndStall()
	sendStall(agFetched)
	notifs, err = s.GetNotifications(ctx, store.SubscriberTypeUser, ownerID, false)
	require.NoError(t, err)
	assert.Len(t, notifs, 2, "episode 3 after 1h cooldown must notify owner again")
}

func TestSessionStartStall_ExperimentOffReadinessFailedLeavesConfirmedRowUntouched(t *testing.T) {
	ctx := context.Background()
	srv, s := testServer(t)
	setExperimentOverrides(t, srv, map[string]bool{
		experiments.SessionStartStallDetection: false,
	})

	project := &store.Project{ID: api.NewUUID(), Name: "Off Blank", Slug: "off-blank"}
	require.NoError(t, s.CreateProject(ctx, project))
	broker := &store.RuntimeBroker{ID: api.NewUUID(), Name: "OB Broker", Slug: "ob-broker", Status: store.BrokerStatusOnline}
	require.NoError(t, s.CreateRuntimeBroker(ctx, broker))

	confirmedAt := time.Now().UTC().Truncate(time.Microsecond)
	ag := &store.Agent{
		ID: api.NewUUID(), Slug: "off-confirmed", Name: "off-confirmed", ProjectID: project.ID,
		Phase: string(state.PhaseRunning), Activity: string(state.ActivityInitializing),
		Message: "Agent started", RuntimeBrokerID: broker.ID, LastSeen: confirmedAt,
	}
	require.NoError(t, s.CreateAgent(ctx, ag))
	require.NoError(t, s.UpdateAgentStatus(ctx, ag.ID, store.AgentStatusUpdate{
		Phase:          string(state.PhaseRunning),
		Activity:       string(state.ActivityWorking),
		Message:        "Session started",
		ConfirmSession: true,
	}))
	before, err := s.GetAgent(ctx, ag.ID)
	require.NoError(t, err)
	require.NotNil(t, before.SessionConfirmedAt)

	tok, ac, err := srv.agentTokenService.SignAgentToken(AgentTokenGrant{
		AgentID: ag.ID, ProjectID: project.ID, Scopes: []AgentTokenScope{ScopeAgentStatusUpdate},
	}, "")
	require.NoError(t, err)
	require.NoError(t, s.CreateAgentCredential(ctx, ac))

	body, err := json.Marshal(map[string]any{
		"phase":           "running",
		"activity":        "initializing",
		"readinessFailed": true,
		"readinessReason": sessionstall.ReasonSessionStartTimeout,
		"message":         "\x1b[31mraw unsanitized pane\x1b[0m",
	})
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+ag.ID+"/status", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr, req)
	require.Equal(t, http.StatusOK, rr.Code)

	got, err := s.GetAgent(ctx, ag.ID)
	require.NoError(t, err)
	assert.Equal(t, string(state.ActivityWorking), got.Activity, "OFF Hub must not reset activity")
	assert.Equal(t, "Session started", got.Message, "OFF Hub must not persist raw pane text")
	require.NotNil(t, got.SessionConfirmedAt, "OFF Hub must not clear session_confirmed_at")
	assert.Nil(t, got.StallReason)
}
