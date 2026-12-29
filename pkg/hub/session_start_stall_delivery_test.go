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
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/router"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/sessionstall"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type stallTestLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *stallTestLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *stallTestLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func captureStallSlogOutput(t *testing.T) *stallTestLogBuffer {
	t.Helper()
	buf := &stallTestLogBuffer{}
	origSlog := slog.Default()
	origLogWriter := log.Writer()
	origLogFlags := log.Flags()
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() {
		slog.SetDefault(origSlog)
		log.SetOutput(origLogWriter)
		log.SetFlags(origLogFlags)
	})
	return buf
}

func TestWaitForAgentReady_RejectsSessionStalled(t *testing.T) {
	ctx := context.Background()
	srv, s := testServer(t)
	setExperimentOverrides(t, srv, map[string]bool{
		experiments.SessionStartStallDetection: true,
	})

	project := &store.Project{ID: api.NewUUID(), Name: "Wake Stall", Slug: "wake-stall"}
	require.NoError(t, s.CreateProject(ctx, project))
	reason := sessionstall.ReasonSessionStartTimeout
	agent := &store.Agent{
		ID:                  api.NewUUID(),
		Slug:                "stalled-wake-agent",
		Name:                "stalled-wake-agent",
		ProjectID:           project.ID,
		Phase:               string(state.PhaseRunning),
		Activity:            string(state.ActivityStalled),
		StalledFromActivity: string(state.ActivityInitializing),
		StallReason:         &reason,
	}
	require.NoError(t, s.CreateAgent(ctx, agent))

	act, err := srv.waitForAgentReady(ctx, agent.ID, 2*time.Second)
	require.Error(t, err)
	assert.ErrorIs(t, err, errAgentSessionStalled)
	assert.Equal(t, state.ActivityStalled, act)

	// Experiment OFF preserves the legacy waitForAgentReady path for a
	// legacy-stalled initializing agent.
	setExperimentOverrides(t, srv, map[string]bool{
		experiments.SessionStartStallDetection: false,
	})
	actOff, errOff := srv.waitForAgentReady(ctx, agent.ID, 2*time.Second)
	require.NoError(t, errOff)
	assert.Equal(t, state.ActivityStalled, actOff)
}

func TestDeliverMessageAction_SessionStalledTargetFailsFast(t *testing.T) {
	ctx := context.Background()
	srv, s := testServer(t)
	setExperimentOverrides(t, srv, map[string]bool{
		experiments.SessionStartStallDetection: true,
	})
	recorder := &recordingDispatcher{}
	srv.SetDispatcher(recorder)
	logBuf := captureStallSlogOutput(t)

	project := &store.Project{ID: api.NewUUID(), Name: "Sched Stall", Slug: "sched-stall"}
	require.NoError(t, s.CreateProject(ctx, project))
	broker := &store.RuntimeBroker{
		ID: api.NewUUID(), Name: "Stall Broker", Slug: "stall-broker",
		Status: store.BrokerStatusOnline,
	}
	require.NoError(t, s.CreateRuntimeBroker(ctx, broker))

	creatorID := api.NewUUID()
	createTestUserWithProjectRole(t, s, creatorID, "creator@example.com", project.ID, store.ProjectRoleOwner)
	ensureHubMembership(ctx, s, creatorID)

	reason := sessionstall.ReasonSessionStartTimeout
	agent := &store.Agent{
		ID:                  api.NewUUID(),
		Slug:                "stalled-target",
		Name:                "stalled-target",
		ProjectID:           project.ID,
		Phase:               string(state.PhaseRunning),
		Activity:            string(state.ActivityStalled),
		StalledFromActivity: string(state.ActivityInitializing),
		StallReason:         &reason,
		RuntimeBrokerID:     broker.ID,
	}
	require.NoError(t, s.CreateAgent(ctx, agent))

	evt := withSessionRevision(store.ScheduledEvent{
		ID:        api.NewUUID(),
		ProjectID: project.ID,
		EventType: "message",
		FireAt:    time.Now().UTC(),
		Payload:   `{"agentId":"` + agent.ID + `","message":"scheduled check-in"}`,
		Status:    store.ScheduledEventFiring,
		CreatedBy: creatorID,
	}, creatorID)
	require.NoError(t, s.CreateScheduledEvent(ctx, &evt))

	req := hubfire.FireRequest{
		ProjectID:  project.ID,
		ActionType: "message",
		Payload:    evt.Payload,
		Authority: hubfire.RecordedAuthority{
			Attribution:    evt.InitiatorAttribution,
			Ceiling:        evt.AuthorityCeiling,
			DefinitionKind: hubfire.DefinitionKindScheduledEvent,
			DefinitionID:   evt.ID,
			FireID:         evt.ID,
		},
	}
	ma := &messageAuthorized{
		payload: MessageEventPayload{AgentID: agent.ID, Message: "scheduled check-in"},
		agent:   agent,
		auth:    FireAuthority{PrincipalKind: "user", PrincipalID: creatorID},
		wake:    false,
	}

	out, err := srv.deliverMessageAction(ctx, req, ma)
	require.NoError(t, err)
	assert.Equal(t, hubfire.FireStatusFailed, out.Status)
	assert.Equal(t, sessionstall.ErrTargetSessionStalledMessage, out.Error)
	assert.Equal(t, agent.ID, out.TargetAgentID)
	assert.Empty(t, recorder.calls, "must not dispatch to Runtime Broker for session-stalled target")
	assert.NotContains(t, logBuf.String(), "Scheduler: message delivered to agent")

	// Experiment OFF preserves legacy dispatch behavior for a legacy-stalled
	// initializing agent instead of failing fast with FireStatusFailed.
	setExperimentOverrides(t, srv, map[string]bool{
		experiments.SessionStartStallDetection: false,
	})
	outOff, errOff := srv.deliverMessageAction(ctx, req, ma)
	require.NoError(t, errOff)
	assert.Equal(t, hubfire.FireStatusFired, outOff.Status)
	assert.Len(t, recorder.calls, 1, "experiment OFF must preserve legacy broker dispatch")
}

func TestAgentStalledDetectionHandler_ReadyHoldExpiryExperimentGated(t *testing.T) {
	runCase := func(t *testing.T, enabled bool) *store.Message {
		t.Helper()
		ctx := context.Background()
		srv, s := testServer(t)
		setExperimentOverrides(t, srv, map[string]bool{
			experiments.SessionStartStallDetection: enabled,
		})

		project := &store.Project{ID: api.NewUUID(), Name: "Backstop Stall", Slug: "backstop-stall-" + api.NewUUID()[:8]}
		require.NoError(t, s.CreateProject(ctx, project))
		broker := &store.RuntimeBroker{
			ID: api.NewUUID(), Name: "BS Broker", Slug: "bs-broker-" + api.NewUUID()[:8],
			Status: store.BrokerStatusOnline,
		}
		require.NoError(t, s.CreateRuntimeBroker(ctx, broker))

		now := time.Now().UTC()
		agent := &store.Agent{
			ID:                api.NewUUID(),
			Slug:              "backstop-init-agent",
			Name:              "backstop-init-agent",
			ProjectID:         project.ID,
			Phase:             string(state.PhaseRunning),
			Activity:          string(state.ActivityInitializing),
			Message:           "Agent started",
			LastActivityEvent: now.Add(-30 * time.Minute),
			LastSeen:          now,
			RuntimeBrokerID:   broker.ID,
		}
		require.NoError(t, s.CreateAgent(ctx, agent))

		msgID := api.NewUUID()
		require.NoError(t, s.CreateMessage(ctx, &store.Message{
			ID:            msgID,
			ProjectID:     project.ID,
			Sender:        "user:owner@example.com",
			SenderID:      api.NewUUID(),
			Recipient:     "agent:" + agent.Slug,
			RecipientID:   agent.ID,
			Msg:           "held message",
			Type:          messages.TypeInstruction,
			AgentID:       agent.ID,
			CreatedAt:     now,
			DispatchState: store.MessageDispatchDispatched,
		}))
		held, err := srv.holdMessageAwaitingReady(ctx, agent, msgID, nil)
		require.NoError(t, err)
		require.True(t, held)

		// Run the backstop stalled detection sweep.
		srv.agentStalledDetectionHandler()(ctx)

		gotAgent, err := s.GetAgent(ctx, agent.ID)
		require.NoError(t, err)
		assert.Equal(t, string(state.ActivityStalled), gotAgent.Activity)
		assert.Equal(t, string(state.ActivityInitializing), gotAgent.StalledFromActivity)

		gotMsg, err := s.GetMessage(ctx, msgID)
		require.NoError(t, err)
		return gotMsg
	}

	t.Run("experiment_off_preserves_ready_hold", func(t *testing.T) {
		msg := runCase(t, false)
		assert.Equal(t, store.MessageDispatchAwaitingSession, msg.DispatchState,
			"experiment OFF must not expire HoldKind=ready messages on MarkStalledAgents backstop")
		assert.Equal(t, store.MessageHoldKindReady, msg.HoldKind)
	})

	t.Run("experiment_on_expires_ready_hold", func(t *testing.T) {
		msg := runCase(t, true)
		assert.Equal(t, store.MessageDispatchFailed, msg.DispatchState,
			"experiment ON must expire HoldKind=ready messages on MarkStalledAgents backstop")
		require.NotNil(t, msg.DispatchFailureReason)
		assert.Equal(t, sessionstall.ReasonSessionStartTimeout, *msg.DispatchFailureReason)
	})
}

func TestDeliverMessageAction_HeldAwaitingReadiness_FailsFastOnSessionStallAndNotifiesCreator(t *testing.T) {
	origTimeout := wakeReadyTimeout
	wakeReadyTimeout = 1200 * time.Millisecond
	t.Cleanup(func() { wakeReadyTimeout = origTimeout })

	ctx := context.Background()
	srv, s := testServer(t)
	setExperimentOverrides(t, srv, map[string]bool{
		experiments.SessionStartStallDetection: true,
		conduitExperiment:                      true,
		experiments.ConduitDeliver:             true,
		experiments.MessageDeliveryStatus:      true,
	})
	srv.conduit.Store(&conduitRuntime{router: &router.Router{}})
	t.Cleanup(func() { srv.conduit.Store(nil) })

	recorder := &stallResumeMockDispatcher{store: s}
	srv.SetDispatcher(recorder)
	proxy := NewMessageBrokerProxy(nil, s, nil, func() AgentDispatcher { return recorder }, slog.Default())
	srv.SetMessageBrokerProxy(proxy)

	fixedNow := time.Date(2026, 12, 29, 15, 0, 0, 0, time.UTC)
	srv.triggers.notifyNow = func() time.Time { return fixedNow }

	logBuf := captureStallSlogOutput(t)

	project := &store.Project{ID: api.NewUUID(), Name: "Hold Fail Fast", Slug: "hold-fail-fast"}
	require.NoError(t, s.CreateProject(ctx, project))
	broker := &store.RuntimeBroker{
		ID: api.NewUUID(), Name: "Hold Broker", Slug: "hold-broker",
		Status: store.BrokerStatusOnline,
	}
	require.NoError(t, s.CreateRuntimeBroker(ctx, broker))

	creatorID := api.NewUUID()
	createTestUserWithProjectRole(t, s, creatorID, "sched-creator@example.com", project.ID, store.ProjectRoleOwner)
	ensureHubMembership(ctx, s, creatorID)
	creatorUser, err := s.GetUser(ctx, creatorID)
	require.NoError(t, err)

	agent := &store.Agent{
		ID:              api.NewUUID(),
		Slug:            "init-target",
		Name:            "init-target",
		ProjectID:       project.ID,
		Phase:           string(state.PhaseSuspended),
		SuspendReason:   string(state.SuspendReasonIdle),
		RuntimeBrokerID: broker.ID,
	}
	require.NoError(t, s.CreateAgent(ctx, agent))

	scheduleID := api.NewUUID()
	firedAt := fixedNow
	evt1 := withSessionRevision(store.ScheduledEvent{
		ID:         api.NewUUID(),
		ProjectID:  project.ID,
		ScheduleID: scheduleID,
		EventType:  "message",
		FireAt:     fixedNow,
		FiredAt:    &firedAt,
		Payload:    `{"agentId":"` + agent.ID + `","message":"wake and check"}`,
		Status:     store.ScheduledEventFired,
		CreatedBy:  creatorID,
	}, creatorID)
	require.NoError(t, s.CreateScheduledEvent(ctx, &evt1))

	req1 := hubfire.FireRequest{
		ProjectID:  project.ID,
		ActionType: "message",
		Payload:    evt1.Payload,
		Authority: hubfire.RecordedAuthority{
			Attribution:    evt1.InitiatorAttribution,
			Ceiling:        evt1.AuthorityCeiling,
			DefinitionKind: hubfire.DefinitionKindSchedule,
			DefinitionID:   scheduleID,
			FireID:         evt1.ID,
		},
	}
	ma1 := &messageAuthorized{
		payload:  MessageEventPayload{AgentID: agent.ID, Message: "wake and check"},
		agent:    agent,
		auth:     FireAuthority{PrincipalKind: "user", PrincipalID: creatorID},
		wake:     true,
		autoWake: true,
	}

	// 1. Suspended target is woken by schedule, enters running/initializing,
	//    and never reaches SessionStart -> message is persisted and held with
	//    hold_kind=ready, and scheduler logs "Scheduler: message held awaiting
	//    harness readiness".
	out1, err := srv.deliverMessageAction(ctx, req1, ma1)
	require.NoError(t, err)
	assert.Equal(t, hubfire.FireStatusFired, out1.Status)
	require.NotEmpty(t, out1.ResultRef)
	assert.Contains(t, logBuf.String(), "Scheduler: message held awaiting harness readiness")
	assert.NotContains(t, logBuf.String(), "Scheduler: message delivered to agent")

	heldMsg, err := s.GetMessage(ctx, out1.ResultRef)
	require.NoError(t, err)
	assert.Equal(t, store.MessageDispatchAwaitingSession, heldMsg.DispatchState)
	assert.Equal(t, store.MessageHoldKindReady, heldMsg.HoldKind)
	assert.Equal(t, evt1.ID, heldMsg.ScheduledEventID)

	// Seed a second held scheduled message for the same (scheduleID, agent.ID)
	// while the agent is still initializing (queues behind the ready hold)
	// to verify 1h creator DELIVERY_FAILED cooldown deduplication.
	freshInitAgent, err := s.GetAgent(ctx, agent.ID)
	require.NoError(t, err)
	evt2 := withSessionRevision(store.ScheduledEvent{
		ID:         api.NewUUID(),
		ProjectID:  project.ID,
		ScheduleID: scheduleID,
		EventType:  "message",
		FireAt:     fixedNow.Add(5 * time.Minute),
		FiredAt:    &firedAt,
		Payload:    `{"agentId":"` + agent.ID + `","message":"second tick"}`,
		Status:     store.ScheduledEventFired,
		CreatedBy:  creatorID,
	}, creatorID)
	require.NoError(t, s.CreateScheduledEvent(ctx, &evt2))
	req2 := req1
	req2.Authority.FireID = evt2.ID
	req2.Payload = evt2.Payload
	ma2 := &messageAuthorized{
		payload: MessageEventPayload{AgentID: agent.ID, Message: "second tick"},
		agent:   freshInitAgent,
		auth:    FireAuthority{PrincipalKind: "user", PrincipalID: creatorID},
		wake:    false,
	}
	out2, err := srv.deliverMessageAction(ctx, req2, ma2)
	require.NoError(t, err)
	require.NotEmpty(t, out2.ResultRef)

	// 2. Agent reports ReadinessFailed (session_start_timeout) via agent status endpoint.
	agentToken, ac, err := srv.agentTokenService.SignAgentToken(AgentTokenGrant{
		AgentID:   agent.ID,
		ProjectID: project.ID,
		Scopes:    []AgentTokenScope{ScopeAgentStatusUpdate},
	}, "")
	require.NoError(t, err)
	require.NoError(t, s.CreateAgentCredential(ctx, ac))

	statusBody, err := json.Marshal(store.AgentStatusUpdate{
		Phase:           string(state.PhaseRunning),
		Activity:        string(state.ActivityInitializing),
		ReadinessFailed: true,
		ReadinessReason: sessionstall.ReasonSessionStartTimeout,
		Message:         "Please sign in",
	})
	require.NoError(t, err)
	httpReq := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+agent.ID+"/status", bytes.NewReader(statusBody))
	httpReq.Header.Set("Authorization", "Bearer "+agentToken)
	httpReq.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr, httpReq)
	require.Equal(t, http.StatusOK, rr.Code, "body: %s", rr.Body.String())

	// 3. Agent is now session-stalled, and both held messages failed fast with session_start_timeout.
	gotAgent, err := s.GetAgent(ctx, agent.ID)
	require.NoError(t, err)
	assert.True(t, sessionstall.IsSessionStalled(gotAgent))

	for _, msgID := range []string{out1.ResultRef, out2.ResultRef} {
		failedMsg, merr := s.GetMessage(ctx, msgID)
		require.NoError(t, merr)
		assert.Equal(t, store.MessageDispatchFailed, failedMsg.DispatchState)
		require.NotNil(t, failedMsg.DispatchFailureReason)
		assert.Equal(t, sessionstall.ReasonSessionStartTimeout, *failedMsg.DispatchFailureReason)
	}

	// 4. Linked scheduled events were updated from fired -> failed.
	gotEvt1, err := s.GetScheduledEvent(ctx, evt1.ID)
	require.NoError(t, err)
	assert.Equal(t, store.ScheduledEventFailed, gotEvt1.Status)
	assert.Contains(t, gotEvt1.Error, sessionstall.ReasonSessionStartTimeout)

	// 5. Schedule creator received exactly ONE DELIVERY_FAILED notification (second tick deduplicated under 1h cooldown).
	notifs, err := s.GetNotifications(ctx, store.SubscriberTypeUser, creatorUser.ID, false)
	require.NoError(t, err)
	require.Len(t, notifs, 1, "recurring schedule failures within 1h cooldown must emit only 1 creator notice")
	assert.Equal(t, "DELIVERY_FAILED", notifs[0].Status)
	assert.Contains(t, notifs[0].Message, sessionstall.ReasonSessionStartTimeout)
	assert.NotContains(t, notifs[0].Message, "wake and check", "notification must not leak scheduled payload")

	// 6. Schedule creator can read GET /api/v1/messages/{id}/delivery and sees failed state.
	rrDel := doRequestAsUser(t, srv, creatorUser, http.MethodGet, "/api/v1/messages/"+out1.ResultRef+"/delivery", nil)
	require.Equal(t, http.StatusOK, rrDel.Code, "body: %s", rrDel.Body.String())
	var delResp messageDeliveryStatusResponse
	require.NoError(t, json.Unmarshal(rrDel.Body.Bytes(), &delResp))
	assert.Equal(t, store.MessageDispatchFailed, delResp.DispatchState)
	require.NotNil(t, delResp.FailureReason)
	assert.Equal(t, sessionstall.ReasonSessionStartTimeout, *delResp.FailureReason)
}

func TestMessageDeliveryStatus_ScheduleCreatorAuthzBoundary(t *testing.T) {
	ctx := context.Background()
	srv, s := testServer(t)
	setExperimentOverrides(t, srv, map[string]bool{
		experiments.MessageDeliveryStatus: true,
	})

	projA := api.NewUUID()
	projB := api.NewUUID()
	require.NoError(t, s.CreateProject(ctx, &store.Project{ID: projA, Name: "Sched Authz A", Slug: "sched-authz-a-" + projA[:8]}))
	require.NoError(t, s.CreateProject(ctx, &store.Project{ID: projB, Name: "Sched Authz B", Slug: "sched-authz-b-" + projB[:8]}))

	creatorUserID := api.NewUUID()
	createTestUserWithProjectRole(t, s, creatorUserID, "sched-owner@example.com", projA, store.ProjectRoleOwner)
	createTestUserWithProjectRole(t, s, creatorUserID, "sched-owner@example.com", projB, store.ProjectRoleOwner)
	ensureHubMembership(ctx, s, creatorUserID)
	creatorUser, err := s.GetUser(ctx, creatorUserID)
	require.NoError(t, err)

	otherUserID := api.NewUUID()
	createTestUserWithProjectRole(t, s, otherUserID, "other-member@example.com", projA, store.ProjectRoleOwner)
	ensureHubMembership(ctx, s, otherUserID)
	otherUser, err := s.GetUser(ctx, otherUserID)
	require.NoError(t, err)

	targetAgent := setupBrokerTestAgent(t, s, projA, "sched-target-a", "running")
	creatorAgent := setupBrokerTestAgent(t, s, projA, "sched-creator-a", "running")
	otherAgentA := setupBrokerTestAgent(t, s, projA, "sched-other-a", "running")
	crossProjAgentB := setupBrokerTestAgent(t, s, projB, "sched-other-b", "running")

	// Event 1: created by creatorUser in projA.
	evtUser := withSessionRevision(store.ScheduledEvent{
		ID:        api.NewUUID(),
		ProjectID: projA,
		EventType: "message",
		FireAt:    time.Now().UTC(),
		Payload:   `{"agentId":"` + targetAgent.ID + `","message":"secret-sched-body"}`,
		Status:    store.ScheduledEventFailed,
		CreatedBy: creatorUser.ID,
	}, creatorUser.ID)
	require.NoError(t, s.CreateScheduledEvent(ctx, &evtUser))

	msgUserSchedID := api.NewUUID()
	require.NoError(t, s.CreateMessage(ctx, &store.Message{
		ID:               msgUserSchedID,
		ProjectID:        projA,
		Sender:           "scheduler",
		SenderID:         "SCHEDULER",
		Recipient:        "agent:" + targetAgent.Slug,
		RecipientID:      targetAgent.ID,
		Msg:              "secret-sched-body",
		Type:             messages.TypeInstruction,
		AgentID:          targetAgent.ID,
		ScheduledEventID: evtUser.ID,
		CreatedAt:        time.Now().UTC(),
		DispatchState:    store.MessageDispatchFailed,
	}))

	// Event 2: created by creatorAgent in projA.
	evtAgent := store.ScheduledEvent{
		ID:        api.NewUUID(),
		ProjectID: projA,
		EventType: "message",
		FireAt:    time.Now().UTC(),
		Payload:   `{"agentId":"` + targetAgent.ID + `","message":"agent-sched-body"}`,
		Status:    store.ScheduledEventFailed,
		CreatedBy: creatorAgent.ID,
		InitiatorAttribution: store.InitiatorAttribution{
			InitiatorPrincipalKind: "agent",
			InitiatorPrincipalID:   creatorAgent.ID,
		},
	}
	require.NoError(t, s.CreateScheduledEvent(ctx, &evtAgent))

	msgAgentSchedID := api.NewUUID()
	require.NoError(t, s.CreateMessage(ctx, &store.Message{
		ID:               msgAgentSchedID,
		ProjectID:        projA,
		Sender:           "scheduler",
		SenderID:         "SCHEDULER",
		Recipient:        "agent:" + targetAgent.Slug,
		RecipientID:      targetAgent.ID,
		Msg:              "agent-sched-body",
		Type:             messages.TypeInstruction,
		AgentID:          targetAgent.ID,
		ScheduledEventID: evtAgent.ID,
		CreatedAt:        time.Now().UTC(),
		DispatchState:    store.MessageDispatchFailed,
	}))

	// Event 3: cross-project event (evt in projB, message in projA) — must NEVER authorize.
	evtCrossProj := withSessionRevision(store.ScheduledEvent{
		ID:        api.NewUUID(),
		ProjectID: projB,
		EventType: "message",
		FireAt:    time.Now().UTC(),
		Payload:   `{}`,
		Status:    store.ScheduledEventFailed,
		CreatedBy: creatorUser.ID,
	}, creatorUser.ID)
	require.NoError(t, s.CreateScheduledEvent(ctx, &evtCrossProj))

	msgCrossProjID := api.NewUUID()
	require.NoError(t, s.CreateMessage(ctx, &store.Message{
		ID:               msgCrossProjID,
		ProjectID:        projA,
		Sender:           "scheduler",
		SenderID:         "SCHEDULER",
		Recipient:        "agent:" + targetAgent.Slug,
		RecipientID:      targetAgent.ID,
		Msg:              "cross-proj-secret",
		Type:             messages.TypeInstruction,
		AgentID:          targetAgent.ID,
		ScheduledEventID: evtCrossProj.ID,
		CreatedAt:        time.Now().UTC(),
		DispatchState:    store.MessageDispatchFailed,
	}))

	// Event 4: non-scheduler message with ScheduledEventID set — must NOT grant creator read.
	msgNonSchedID := api.NewUUID()
	require.NoError(t, s.CreateMessage(ctx, &store.Message{
		ID:               msgNonSchedID,
		ProjectID:        projA,
		Sender:           "agent:" + otherAgentA.Slug,
		SenderID:         otherAgentA.ID,
		Recipient:        "agent:" + targetAgent.Slug,
		RecipientID:      targetAgent.ID,
		Msg:              "forged-sched-ref",
		Type:             messages.TypeInstruction,
		AgentID:          targetAgent.ID,
		ScheduledEventID: evtUser.ID,
		CreatedAt:        time.Now().UTC(),
		DispatchState:    store.MessageDispatchFailed,
	}))

	callWithBearer := func(bearer, msgID string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/messages/"+msgID+"/delivery", nil)
		req.Header.Set("Authorization", "Bearer "+bearer)
		rr := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rr, req)
		return rr
	}
	callAsAgent := func(a *store.Agent, msgID string) *httptest.ResponseRecorder {
		tok, ac, err := srv.agentTokenService.SignAgentToken(AgentTokenGrant{
			AgentID:   a.ID,
			ProjectID: a.ProjectID,
			Scopes:    []AgentTokenScope{ScopeAgentStatusUpdate},
		}, "")
		require.NoError(t, err)
		require.NoError(t, s.CreateAgentCredential(ctx, ac))
		return callWithBearer(tok, msgID)
	}

	// Experiment OFF: schedule creator branch is disabled, so non-participant
	// schedule creators are denied (404) when lifecycle.session_start_stall_detection is OFF.
	setExperimentOverrides(t, srv, map[string]bool{
		experiments.MessageDeliveryStatus:      true,
		experiments.SessionStartStallDetection: false,
	})
	rr := doRequestAsUser(t, srv, creatorUser, http.MethodGet, "/api/v1/messages/"+msgUserSchedID+"/delivery", nil)
	assert.Equal(t, http.StatusNotFound, rr.Code, "user schedule creator must be denied when session_start_stall_detection is OFF")
	rr = callAsAgent(creatorAgent, msgAgentSchedID)
	assert.Equal(t, http.StatusNotFound, rr.Code, "agent schedule creator must be denied when session_start_stall_detection is OFF")

	// Enable lifecycle.session_start_stall_detection for ON-path checks.
	setExperimentOverrides(t, srv, map[string]bool{
		experiments.MessageDeliveryStatus:      true,
		experiments.SessionStartStallDetection: true,
	})

	// Positive: user creator via session -> 200 (body-free).
	rr = doRequestAsUser(t, srv, creatorUser, http.MethodGet, "/api/v1/messages/"+msgUserSchedID+"/delivery", nil)
	require.Equal(t, http.StatusOK, rr.Code, "user schedule creator must be authorized; body: %s", rr.Body.String())
	assert.NotContains(t, rr.Body.String(), "secret-sched-body")

	// Positive: user creator via projA inbox:read UAT -> 200.
	projAToken := mintHubConfigToken(t, srv, creatorUser.ID, projectBoundary(projA), "inbox:read")
	rr = callWithBearer(projAToken, msgUserSchedID)
	assert.Equal(t, http.StatusOK, rr.Code, "matching-project inbox:read UAT must be authorized")

	// Positive: agent creator in same project -> 200.
	rr = callAsAgent(creatorAgent, msgAgentSchedID)
	assert.Equal(t, http.StatusOK, rr.Code, "same-project agent schedule creator must be authorized")

	// Negative: unrelated user (even project owner in projA) -> 404.
	rr = doRequestAsUser(t, srv, otherUser, http.MethodGet, "/api/v1/messages/"+msgUserSchedID+"/delivery", nil)
	assert.Equal(t, http.StatusNotFound, rr.Code, "non-creator user must be denied")

	// Negative: unrelated agent in same project -> 404.
	rr = callAsAgent(otherAgentA, msgAgentSchedID)
	assert.Equal(t, http.StatusNotFound, rr.Code, "non-creator same-project agent must be denied")

	// Negative: cross-project agent -> 404.
	rr = callAsAgent(crossProjAgentB, msgAgentSchedID)
	assert.Equal(t, http.StatusNotFound, rr.Code, "cross-project agent must be denied")

	// Negative: user creator with wrong-project inbox:read UAT -> 404.
	projBToken := mintHubConfigToken(t, srv, creatorUser.ID, projectBoundary(projB), "inbox:read")
	rr = callWithBearer(projBToken, msgUserSchedID)
	assert.Equal(t, http.StatusNotFound, rr.Code, "wrong-project UAT must be denied")

	// Negative: user creator with project:read-only UAT (missing inbox:read) -> 404.
	readOnlyToken := mintHubConfigToken(t, srv, creatorUser.ID, hubBoundary(), "project:read")
	rr = callWithBearer(readOnlyToken, msgUserSchedID)
	assert.Equal(t, http.StatusNotFound, rr.Code, "UAT without inbox:read must be denied")

	// Negative: cross-project ScheduledEventID (evt.ProjectID != msg.ProjectID) -> 404 even for creator.
	rr = doRequestAsUser(t, srv, creatorUser, http.MethodGet, "/api/v1/messages/"+msgCrossProjID+"/delivery", nil)
	assert.Equal(t, http.StatusNotFound, rr.Code, "cross-project scheduled event must never authorize")

	// Negative: non-scheduler message carrying ScheduledEventID -> 404 for event creator.
	rr = doRequestAsUser(t, srv, creatorUser, http.MethodGet, "/api/v1/messages/"+msgNonSchedID+"/delivery", nil)
	assert.Equal(t, http.StatusNotFound, rr.Code, "non-scheduler message must not authorize via ScheduledEventID")
}

func TestNotifyStoredMessageSenderFailed_AgentScheduleCreatorAndCooldown(t *testing.T) {
	ctx := context.Background()
	srv, s := testServer(t)
	setExperimentOverrides(t, srv, map[string]bool{
		experiments.SessionStartStallDetection: true,
	})

	recorder := &recordingDispatcher{}
	srv.SetDispatcher(recorder)
	proxy := NewMessageBrokerProxy(nil, s, nil, func() AgentDispatcher { return recorder }, slog.Default())
	srv.SetMessageBrokerProxy(proxy)

	fixedNow := time.Date(2026, 12, 29, 16, 0, 0, 0, time.UTC)
	srv.triggers.notifyNow = func() time.Time { return fixedNow }

	project := &store.Project{ID: api.NewUUID(), Name: "Agent Sched Fail", Slug: "agent-sched-fail"}
	require.NoError(t, s.CreateProject(ctx, project))
	broker := &store.RuntimeBroker{
		ID: api.NewUUID(), Name: "ASF Broker", Slug: "asf-broker",
		Status: store.BrokerStatusOnline,
	}
	require.NoError(t, s.CreateRuntimeBroker(ctx, broker))

	creatorAgent := setupBrokerTestAgent(t, s, project.ID, "sched-creator-agent", "running")
	targetAgent := setupBrokerTestAgent(t, s, project.ID, "sched-target-agent", "running")

	scheduleID := api.NewUUID()
	firedAt := fixedNow
	evt := store.ScheduledEvent{
		ID:         api.NewUUID(),
		ProjectID:  project.ID,
		ScheduleID: scheduleID,
		EventType:  "message",
		FireAt:     fixedNow,
		FiredAt:    &firedAt,
		Payload:    `{}`,
		Status:     store.ScheduledEventFired,
		CreatedBy:  creatorAgent.ID,
		InitiatorAttribution: store.InitiatorAttribution{
			InitiatorPrincipalKind: "agent",
			InitiatorPrincipalID:   creatorAgent.ID,
		},
	}
	require.NoError(t, s.CreateScheduledEvent(ctx, &evt))

	msg := &store.Message{
		ID:               api.NewUUID(),
		ProjectID:        project.ID,
		Sender:           "scheduler",
		SenderID:         "SCHEDULER",
		Recipient:        "agent:" + targetAgent.Slug,
		RecipientID:      targetAgent.ID,
		Msg:              "scheduled body",
		Type:             messages.TypeSystem,
		AgentID:          targetAgent.ID,
		ScheduledEventID: evt.ID,
		DispatchState:    store.MessageDispatchFailed,
	}

	// First failure dispatches a DELIVERY_FAILED notice to the creator agent.
	srv.notifyStoredMessageSenderFailed(ctx, targetAgent, msg, sessionstall.ReasonSessionStartTimeout)
	require.Len(t, recorder.calls, 1)
	assert.Equal(t, creatorAgent.ID, recorder.calls[0].Agent.ID)
	require.NotNil(t, recorder.calls[0].StructuredMessage)
	assert.Equal(t, "DELIVERY_FAILED", recorder.calls[0].StructuredMessage.Status)
	assert.Contains(t, recorder.calls[0].Message, sessionstall.ReasonSessionStartTimeout)

	// Linked scheduled event was updated to failed.
	gotEvt, err := s.GetScheduledEvent(ctx, evt.ID)
	require.NoError(t, err)
	assert.Equal(t, store.ScheduledEventFailed, gotEvt.Status)

	// Second failure within 1h cooldown is suppressed.
	srv.notifyStoredMessageSenderFailed(ctx, targetAgent, msg, sessionstall.ReasonSessionStartTimeout)
	assert.Len(t, recorder.calls, 1, "second failure within 1h cooldown must be suppressed")

	// After 1h cooldown expires, a new failure dispatches again.
	srv.triggers.notifyNow = func() time.Time { return fixedNow.Add(DefaultFireNotifyCooldown) }
	srv.notifyStoredMessageSenderFailed(ctx, targetAgent, msg, sessionstall.ReasonSessionStartTimeout)
	assert.Len(t, recorder.calls, 2, "failure after 1h cooldown must notify creator agent again")
}

func TestNotifyStoredMessageSenderFailed_ScheduleCreatorExperimentGated(t *testing.T) {
	ctx := context.Background()
	srv, s := testServer(t)

	recorder := &recordingDispatcher{}
	srv.SetDispatcher(recorder)
	proxy := NewMessageBrokerProxy(nil, s, nil, func() AgentDispatcher { return recorder }, slog.Default())
	srv.SetMessageBrokerProxy(proxy)

	fixedNow := time.Date(2026, 12, 29, 17, 0, 0, 0, time.UTC)
	srv.triggers.notifyNow = func() time.Time { return fixedNow }

	project := &store.Project{ID: api.NewUUID(), Name: "Sched Gate", Slug: "sched-gate"}
	require.NoError(t, s.CreateProject(ctx, project))
	broker := &store.RuntimeBroker{
		ID: api.NewUUID(), Name: "SG Broker", Slug: "sg-broker",
		Status: store.BrokerStatusOnline,
	}
	require.NoError(t, s.CreateRuntimeBroker(ctx, broker))

	creatorUserID := api.NewUUID()
	createTestUserWithProjectRole(t, s, creatorUserID, "gate-user@example.com", project.ID, store.ProjectRoleOwner)
	ensureHubMembership(ctx, s, creatorUserID)
	creatorAgent := setupBrokerTestAgent(t, s, project.ID, "gate-creator-agent", "running")
	targetAgent := setupBrokerTestAgent(t, s, project.ID, "gate-target-agent", "running")

	firedAt := fixedNow
	schedUserID := api.NewUUID()
	evtUser := withSessionRevision(store.ScheduledEvent{
		ID: api.NewUUID(), ProjectID: project.ID, ScheduleID: schedUserID,
		EventType: "message", FireAt: fixedNow, FiredAt: &firedAt,
		Payload: `{}`, Status: store.ScheduledEventFired, CreatedBy: creatorUserID,
	}, creatorUserID)
	require.NoError(t, s.CreateScheduledEvent(ctx, &evtUser))

	schedAgentID := api.NewUUID()
	evtAgent := store.ScheduledEvent{
		ID: api.NewUUID(), ProjectID: project.ID, ScheduleID: schedAgentID,
		EventType: "message", FireAt: fixedNow, FiredAt: &firedAt,
		Payload: `{}`, Status: store.ScheduledEventFired, CreatedBy: creatorAgent.ID,
		InitiatorAttribution: store.InitiatorAttribution{
			InitiatorPrincipalKind: "agent",
			InitiatorPrincipalID:   creatorAgent.ID,
		},
	}
	require.NoError(t, s.CreateScheduledEvent(ctx, &evtAgent))

	// Event with missing creator on the same schedule as evtUser to verify
	// failed creator lookup does not consume the 1h cooldown window.
	evtMissingCreator := store.ScheduledEvent{
		ID: api.NewUUID(), ProjectID: project.ID, ScheduleID: schedUserID,
		EventType: "message", FireAt: fixedNow, FiredAt: &firedAt,
		Payload: `{}`, Status: store.ScheduledEventFired, CreatedBy: api.NewUUID(),
		InitiatorAttribution: store.InitiatorAttribution{
			InitiatorPrincipalKind: "user",
		},
	}
	require.NoError(t, s.CreateScheduledEvent(ctx, &evtMissingCreator))

	mkMsg := func(evtID string) *store.Message {
		return &store.Message{
			ID:               api.NewUUID(),
			ProjectID:        project.ID,
			Sender:           "scheduler",
			SenderID:         "SCHEDULER",
			Recipient:        "agent:" + targetAgent.Slug,
			RecipientID:      targetAgent.ID,
			Msg:              "scheduled body",
			Type:             messages.TypeInstruction,
			AgentID:          targetAgent.ID,
			ScheduledEventID: evtID,
			DispatchState:    store.MessageDispatchFailed,
		}
	}

	// 1. Experiment OFF: linked events remain fired, no user notification, no agent DELIVERY_FAILED.
	setExperimentOverrides(t, srv, map[string]bool{
		experiments.SessionStartStallDetection: false,
	})
	srv.notifyStoredMessageSenderFailed(ctx, targetAgent, mkMsg(evtUser.ID), sessionstall.ReasonSessionStartTimeout)
	srv.notifyStoredMessageSenderFailed(ctx, targetAgent, mkMsg(evtAgent.ID), sessionstall.ReasonSessionStartTimeout)

	gotUserEvt, err := s.GetScheduledEvent(ctx, evtUser.ID)
	require.NoError(t, err)
	assert.Equal(t, store.ScheduledEventFired, gotUserEvt.Status, "experiment OFF must leave scheduled_events row fired")
	gotAgentEvt, err := s.GetScheduledEvent(ctx, evtAgent.ID)
	require.NoError(t, err)
	assert.Equal(t, store.ScheduledEventFired, gotAgentEvt.Status, "experiment OFF must leave scheduled_events row fired")
	notifs, err := s.GetNotifications(ctx, store.SubscriberTypeUser, creatorUserID, false)
	require.NoError(t, err)
	assert.Empty(t, notifs, "experiment OFF must write no user notification")
	assert.Empty(t, recorder.calls, "experiment OFF must publish no agent DELIVERY_FAILED")

	// 2. Experiment ON: missing creator lookup must not consume the 1h cooldown
	//    for schedUserID, and valid user + agent creators both get notified and
	//    have their linked scheduled_events updated to failed.
	setExperimentOverrides(t, srv, map[string]bool{
		experiments.SessionStartStallDetection: true,
	})
	srv.notifyStoredMessageSenderFailed(ctx, targetAgent, mkMsg(evtMissingCreator.ID), sessionstall.ReasonSessionStartTimeout)
	srv.notifyStoredMessageSenderFailed(ctx, targetAgent, mkMsg(evtUser.ID), sessionstall.ReasonSessionStartTimeout)
	srv.notifyStoredMessageSenderFailed(ctx, targetAgent, mkMsg(evtAgent.ID), sessionstall.ReasonSessionStartTimeout)

	gotUserEvt, err = s.GetScheduledEvent(ctx, evtUser.ID)
	require.NoError(t, err)
	assert.Equal(t, store.ScheduledEventFailed, gotUserEvt.Status)
	gotAgentEvt, err = s.GetScheduledEvent(ctx, evtAgent.ID)
	require.NoError(t, err)
	assert.Equal(t, store.ScheduledEventFailed, gotAgentEvt.Status)
	notifs, err = s.GetNotifications(ctx, store.SubscriberTypeUser, creatorUserID, false)
	require.NoError(t, err)
	require.Len(t, notifs, 1, "missing creator must not burn 1h cooldown; valid user creator must receive DELIVERY_FAILED")
	assert.Equal(t, "DELIVERY_FAILED", notifs[0].Status)
	require.Len(t, recorder.calls, 1, "valid agent creator must receive DELIVERY_FAILED")
	assert.Equal(t, creatorAgent.ID, recorder.calls[0].Agent.ID)
}

func TestNotifyStoredMessageSenderFailed_HardeningAndSanitization(t *testing.T) {
	ctx := context.Background()
	srv, s := testServer(t)
	setExperimentOverrides(t, srv, map[string]bool{
		experiments.SessionStartStallDetection: true,
	})

	recorder := &recordingDispatcher{}
	srv.SetDispatcher(recorder)
	proxy := NewMessageBrokerProxy(nil, s, nil, func() AgentDispatcher { return recorder }, slog.Default())
	srv.SetMessageBrokerProxy(proxy)

	fixedNow := time.Date(2026, 12, 29, 18, 0, 0, 0, time.UTC)
	srv.triggers.notifyNow = func() time.Time { return fixedNow }

	projA := &store.Project{ID: api.NewUUID(), Name: "Hardening A", Slug: "hardening-a"}
	projB := &store.Project{ID: api.NewUUID(), Name: "Hardening B", Slug: "hardening-b"}
	require.NoError(t, s.CreateProject(ctx, projA))
	require.NoError(t, s.CreateProject(ctx, projB))
	broker := &store.RuntimeBroker{ID: api.NewUUID(), Name: "H Broker", Slug: "h-broker", Status: store.BrokerStatusOnline}
	require.NoError(t, s.CreateRuntimeBroker(ctx, broker))

	creatorAgent := setupBrokerTestAgent(t, s, projA.ID, "hardening-creator", "running")
	targetAgent := setupBrokerTestAgent(t, s, projA.ID, "hardening-target", "running")

	firedAt := fixedNow
	mkEvt := func(projID, creatorID string) store.ScheduledEvent {
		evt := store.ScheduledEvent{
			ID: api.NewUUID(), ProjectID: projID, ScheduleID: api.NewUUID(),
			EventType: "message", FireAt: fixedNow, FiredAt: &firedAt,
			Payload: `{}`, Status: store.ScheduledEventFired, CreatedBy: creatorID,
			InitiatorAttribution: store.InitiatorAttribution{
				InitiatorPrincipalKind: "agent",
				InitiatorPrincipalID:   creatorID,
			},
		}
		require.NoError(t, s.CreateScheduledEvent(ctx, &evt))
		return evt
	}

	evtValid := mkEvt(projA.ID, creatorAgent.ID)
	evtCrossProj := mkEvt(projB.ID, creatorAgent.ID)
	evtSelf := mkEvt(projA.ID, targetAgent.ID)

	// 1. Fail closed on non-system message type.
	srv.notifyStoredMessageSenderFailed(ctx, targetAgent, &store.Message{
		ID: api.NewUUID(), ProjectID: projA.ID, Sender: "scheduler", SenderID: "SCHEDULER",
		Recipient: "agent:" + targetAgent.Slug, RecipientID: targetAgent.ID,
		Type: messages.TypeInstruction, ScheduledEventID: evtValid.ID,
	}, "raw reason")
	assert.Empty(t, recorder.calls, "non-system message type must be rejected")

	// 2. Fail closed on empty msg.ProjectID.
	srv.notifyStoredMessageSenderFailed(ctx, targetAgent, &store.Message{
		ID: api.NewUUID(), ProjectID: "", Sender: "scheduler", SenderID: "SCHEDULER",
		Recipient: "agent:" + targetAgent.Slug, RecipientID: targetAgent.ID,
		Type: messages.TypeSystem, ScheduledEventID: evtValid.ID,
	}, "raw reason")
	assert.Empty(t, recorder.calls, "empty msg.ProjectID must fail closed")

	// 3. Fail closed on cross-project ScheduledEvent.
	srv.notifyStoredMessageSenderFailed(ctx, targetAgent, &store.Message{
		ID: api.NewUUID(), ProjectID: projA.ID, Sender: "scheduler", SenderID: "SCHEDULER",
		Recipient: "agent:" + targetAgent.Slug, RecipientID: targetAgent.ID,
		Type: messages.TypeSystem, ScheduledEventID: evtCrossProj.ID,
	}, "raw reason")
	assert.Empty(t, recorder.calls, "cross-project scheduled event must fail closed")

	// 4. Skip self-callback DELIVERY_FAILED when creatorAgent.ID == targetAgentID.
	srv.notifyStoredMessageSenderFailed(ctx, targetAgent, &store.Message{
		ID: api.NewUUID(), ProjectID: projA.ID, Sender: "scheduler", SenderID: "SCHEDULER",
		Recipient: "agent:" + targetAgent.Slug, RecipientID: targetAgent.ID,
		Type: messages.TypeSystem, ScheduledEventID: evtSelf.ID,
	}, sessionstall.ReasonSessionStartTimeout)
	assert.Empty(t, recorder.calls, "self-callback DELIVERY_FAILED to stalled target must be skipped")

	// 5. Agent creator DELIVERY_FAILED receives sanitized reason (no ESC/NUL/CRLF).
	srv.notifyStoredMessageSenderFailed(ctx, targetAgent, &store.Message{
		ID: api.NewUUID(), ProjectID: projA.ID, Sender: "scheduler", SenderID: "SCHEDULER",
		Recipient: "agent:" + targetAgent.Slug, RecipientID: targetAgent.ID,
		Type: messages.TypeSystem, ScheduledEventID: evtValid.ID,
	}, "session_start_timeout\x1b[31m\x00\nline2")
	require.Len(t, recorder.calls, 1)
	assert.Equal(t, creatorAgent.ID, recorder.calls[0].Agent.ID)
	assert.NotContains(t, recorder.calls[0].Message, "\x1b")
	assert.NotContains(t, recorder.calls[0].Message, "\x00")
	assert.Contains(t, recorder.calls[0].Message, "session_start_timeout")
	assert.Contains(t, recorder.calls[0].Message, "line2")
}

type stallResumeMockDispatcher struct {
	recordingDispatcher
	store store.Store
}

func (m *stallResumeMockDispatcher) DispatchAgentStart(ctx context.Context, agent *store.Agent, _ string, _ bool) error {
	return m.store.UpdateAgentStatus(ctx, agent.ID, store.AgentStatusUpdate{
		Phase:    string(state.PhaseRunning),
		Activity: string(state.ActivityInitializing),
		Message:  "Agent started",
	})
}
