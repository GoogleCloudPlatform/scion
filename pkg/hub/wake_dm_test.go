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

// ---------------------------------------------------------------------------
// Shared wake helper and ExecuteAgentDM wake integration tests (#1691)
//
// AC-1: An authorized suspended agent DM invokes resume exactly once and
//       dispatch occurs only after readiness.
// AC-2: Denied, oversized or unsupported-attachment requests cannot resume
//       an agent.
// AC-3: Wake on native/legacy groups and human DMs succeeds according to
//       normal routing and invokes zero resumes.
// AC-4: Resume failure/readiness timeout returns an explicit failure and no
//       message dispatch; already-running targets do not restart.
// AC-5: Structured and outbound agent DMs exhibit the same wake behavior,
//       including explicit unsupported-runtime cases.
// ---------------------------------------------------------------------------

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ---------------------------------------------------------------------------
// Test helpers
// ---------------------------------------------------------------------------

// ---------------------------------------------------------------------------
// Unit tests for wakeAgentForDM helper
// ---------------------------------------------------------------------------

func TestWakeAgentForDM_Suspended_ResumeSuccess(t *testing.T) {
	srv, s, _, target := createWakeDMFixtures(t, string(state.PhaseSuspended))

	disp := &wakeTrackingDispatcher{}
	srv.SetDispatcher(disp)

	// Simulate agent becoming ready after a short delay.
	go func() {
		time.Sleep(200 * time.Millisecond)
		_ = s.UpdateAgentStatus(context.Background(), target.ID, store.AgentStatusUpdate{
			Phase:    string(state.PhaseRunning),
			Activity: "idle",
		})
	}()

	result, dmErr := srv.wakeAgentForDM(context.Background(), target)
	require.Nil(t, dmErr)
	require.NotNil(t, result)
	assert.Equal(t, WakeResumed, result.Outcome)

	// Verify DispatchAgentStart was called exactly once with continue=true (AC-1).
	starts := disp.getStartCalls()
	require.Len(t, starts, 1, "DispatchAgentStart should be called exactly once")
	assert.True(t, starts[0].Continue, "DispatchAgentStart should be called with continue=true")
	assert.Equal(t, target.ID, starts[0].AgentID)

	// Verify agent phase is now running.
	assert.Equal(t, string(state.PhaseRunning), target.Phase)
}

func TestWakeAgentForDM_Running_NoOp(t *testing.T) {
	srv, _, _, target := createWakeDMFixtures(t, string(state.PhaseRunning))

	disp := &wakeTrackingDispatcher{}
	srv.SetDispatcher(disp)

	result, dmErr := srv.wakeAgentForDM(context.Background(), target)
	require.Nil(t, dmErr)
	require.NotNil(t, result)
	assert.Equal(t, WakeAlreadyRunning, result.Outcome)

	// No resume should have been invoked (AC-4: already-running targets do not restart).
	starts := disp.getStartCalls()
	assert.Empty(t, starts, "DispatchAgentStart should NOT be called for a running agent")
}

func TestWakeAgentForDM_Stopped_Error(t *testing.T) {
	srv, _, _, target := createWakeDMFixtures(t, string(state.PhaseStopped))

	result, dmErr := srv.wakeAgentForDM(context.Background(), target)
	assert.Nil(t, result)
	require.NotNil(t, dmErr)
	assert.Equal(t, ErrCodeValidationError, dmErr.Code)
	assert.Equal(t, http.StatusBadRequest, dmErr.HTTPStatus)
	assert.Contains(t, dmErr.Message, "Agent is stopped")
	assert.Contains(t, dmErr.Message, "scion resume")
}

func TestWakeAgentForDM_Error_Error(t *testing.T) {
	srv, _, _, target := createWakeDMFixtures(t, string(state.PhaseError))

	result, dmErr := srv.wakeAgentForDM(context.Background(), target)
	assert.Nil(t, result)
	require.NotNil(t, dmErr)
	assert.Equal(t, ErrCodeValidationError, dmErr.Code)
	assert.Equal(t, http.StatusBadRequest, dmErr.HTTPStatus)
	assert.Contains(t, dmErr.Message, "Agent is in error state")
}

func TestWakeAgentForDM_Provisioning_Error(t *testing.T) {
	srv, _, _, target := createWakeDMFixtures(t, string(state.PhaseProvisioning))

	result, dmErr := srv.wakeAgentForDM(context.Background(), target)
	assert.Nil(t, result)
	require.NotNil(t, dmErr)
	assert.Equal(t, ErrCodeValidationError, dmErr.Code)
	assert.Equal(t, http.StatusBadRequest, dmErr.HTTPStatus)
	assert.Contains(t, dmErr.Message, "Agent is not yet running")
}

func TestWakeAgentForDM_Suspended_NoDispatcher(t *testing.T) {
	srv, _, _, target := createWakeDMFixtures(t, string(state.PhaseSuspended))
	// No dispatcher set — srv.GetDispatcher() returns nil.

	result, dmErr := srv.wakeAgentForDM(context.Background(), target)
	assert.Nil(t, result)
	require.NotNil(t, dmErr)
	assert.Equal(t, ErrCodeUnavailable, dmErr.Code)
	assert.Equal(t, http.StatusServiceUnavailable, dmErr.HTTPStatus)
	assert.Contains(t, dmErr.Message, "dispatch not available")
}

func TestWakeAgentForDM_Suspended_NoBrokerID(t *testing.T) {
	srv, _, _, target := createWakeDMFixtures(t, string(state.PhaseSuspended))
	target.RuntimeBrokerID = "" // Clear broker ID.

	disp := &wakeTrackingDispatcher{}
	srv.SetDispatcher(disp)

	result, dmErr := srv.wakeAgentForDM(context.Background(), target)
	assert.Nil(t, result)
	require.NotNil(t, dmErr)
	assert.Equal(t, ErrCodeUnavailable, dmErr.Code)
	assert.Equal(t, http.StatusServiceUnavailable, dmErr.HTTPStatus)
	assert.Contains(t, dmErr.Message, "no runtime broker")
}

func TestWakeAgentForDM_Suspended_DispatchStartFails(t *testing.T) {
	srv, _, _, target := createWakeDMFixtures(t, string(state.PhaseSuspended))

	disp := &wakeTrackingDispatcher{
		startReturnErr: fmt.Errorf("container crashed"),
	}
	srv.SetDispatcher(disp)

	result, dmErr := srv.wakeAgentForDM(context.Background(), target)
	assert.Nil(t, result)
	require.NotNil(t, dmErr)
	assert.Equal(t, ErrCodeRuntimeError, dmErr.Code)
	assert.Equal(t, http.StatusBadGateway, dmErr.HTTPStatus)
	assert.Contains(t, dmErr.Message, "Failed to wake agent")
	assert.Contains(t, dmErr.Message, "container crashed")
}

func TestWakeAgentForDM_Suspended_SharedDirStorageUnconfigured(t *testing.T) {
	srv, _, _, target := createWakeDMFixtures(t, string(state.PhaseSuspended))

	body, err := json.Marshal(map[string]any{
		"error": map[string]any{
			"code":    api.LaunchCodeSharedDirStorageUnconfigured,
			"message": "ns-secret/scion-shared-secret has no StorageClass",
		},
	})
	require.NoError(t, err)

	disp := &wakeTrackingDispatcher{
		startReturnErr: &brokerStatusError{
			StatusCode: http.StatusUnprocessableEntity,
			Body:       string(body),
		},
	}
	srv.SetDispatcher(disp)

	result, dmErr := srv.wakeAgentForDM(context.Background(), target)
	assert.Nil(t, result)
	require.NotNil(t, dmErr)
	assert.Equal(t, api.LaunchCodeSharedDirStorageUnconfigured, dmErr.Code)
	assert.Equal(t, http.StatusUnprocessableEntity, dmErr.HTTPStatus)
	assert.Equal(t, sharedDirStorageUnconfiguredRefusalMessage, dmErr.Message)
	assert.NotContains(t, dmErr.Message, "ns-secret")
	assert.NotContains(t, dmErr.Message, "scion-shared-secret")
}

func TestWakeAgentForDM_Suspended_ReadinessTimeout(t *testing.T) {
	srv, s, _, target := createWakeDMFixtures(t, string(state.PhaseSuspended))

	disp := &wakeTrackingDispatcher{}
	srv.SetDispatcher(disp)
	// Agent never becomes ready → timeout.

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	result, dmErr := srv.wakeAgentForDM(ctx, target)
	assert.Nil(t, result)
	require.NotNil(t, dmErr)
	assert.Equal(t, ErrCodeRuntimeError, dmErr.Code)
	assert.Equal(t, http.StatusBadGateway, dmErr.HTTPStatus)
	assert.Contains(t, dmErr.Message, "did not become ready")

	// A readiness timeout must not move the agent to an uncounted phase
	// (ptone/scion#1984): the container may still be running and occupying
	// the broker slot, so the stored phase must stay "starting" — the phase
	// this same helper set just before waiting — rather than "error".
	got, err := s.GetAgent(context.Background(), target.ID)
	require.NoError(t, err)
	assert.Equal(t, string(state.PhaseStarting), got.Phase,
		"readiness timeout must leave the agent in a counted phase, not error")
	assert.Contains(t, got.Message, "Failed to become ready after wake")
}

func TestWakeAgentForDM_ManagedRuntime_Unsupported(t *testing.T) {
	srv, _, _, target := createWakeDMFixtures(t, string(state.PhaseSuspended))
	target.Runtime = "managed:test-backend" // Mark as managed runtime.

	disp := &wakeTrackingDispatcher{}
	srv.SetDispatcher(disp)

	result, dmErr := srv.wakeAgentForDM(context.Background(), target)
	assert.Nil(t, result)
	require.NotNil(t, dmErr)
	assert.Equal(t, ErrCodeUnsupportedCapability, dmErr.Code)
	assert.Equal(t, http.StatusUnprocessableEntity, dmErr.HTTPStatus)
	assert.Contains(t, dmErr.Message, "managed agent runtimes")
	assert.Contains(t, dmErr.Message, "suspend/resume")

	// No resume should have been invoked (AC-5: explicit unsupported-runtime).
	starts := disp.getStartCalls()
	assert.Empty(t, starts, "DispatchAgentStart should NOT be called for managed runtimes")
}

// ---------------------------------------------------------------------------
// Unit tests for validateAgentDeliverable
// ---------------------------------------------------------------------------

func TestValidateAgentDeliverable_Running(t *testing.T) {
	agent := &store.Agent{Slug: "test-agent", Phase: string(state.PhaseRunning)}
	assert.Nil(t, validateAgentDeliverable(agent))
}

func TestValidateAgentDeliverable_Suspended(t *testing.T) {
	agent := &store.Agent{Slug: "test-agent", Phase: string(state.PhaseSuspended)}
	dmErr := validateAgentDeliverable(agent)
	require.NotNil(t, dmErr)
	assert.Equal(t, ErrCodeAgentNotRunning, dmErr.Code)
	assert.Equal(t, http.StatusConflict, dmErr.HTTPStatus)
	assert.Contains(t, dmErr.Message, "suspended")
	assert.Contains(t, dmErr.Message, "--wake")
}

func TestValidateAgentDeliverable_Stopped(t *testing.T) {
	agent := &store.Agent{Slug: "test-agent", Phase: string(state.PhaseStopped)}
	dmErr := validateAgentDeliverable(agent)
	require.NotNil(t, dmErr)
	assert.Equal(t, ErrCodeAgentNotRunning, dmErr.Code)
	assert.Equal(t, http.StatusConflict, dmErr.HTTPStatus)
	assert.Contains(t, dmErr.Message, "stopped")
}

func TestValidateAgentDeliverable_Error(t *testing.T) {
	agent := &store.Agent{Slug: "test-agent", Phase: string(state.PhaseError)}
	dmErr := validateAgentDeliverable(agent)
	require.NotNil(t, dmErr)
	assert.Equal(t, ErrCodeAgentNotRunning, dmErr.Code)
	assert.Equal(t, http.StatusConflict, dmErr.HTTPStatus)
	assert.Contains(t, dmErr.Message, "error state")
}

func TestValidateAgentDeliverable_Unknown(t *testing.T) {
	agent := &store.Agent{Slug: "test-agent", Phase: string(state.PhaseProvisioning)}
	dmErr := validateAgentDeliverable(agent)
	require.NotNil(t, dmErr)
	assert.Equal(t, ErrCodeAgentNotRunning, dmErr.Code)
	assert.Equal(t, http.StatusConflict, dmErr.HTTPStatus)
	assert.Contains(t, dmErr.Message, "not yet running")
}

// ---------------------------------------------------------------------------
// Integration: ExecuteAgentDM with wake
// ---------------------------------------------------------------------------

func TestExecuteAgentDM_Wake_Suspended_Delivers(t *testing.T) {
	srv, s, sender, target := createWakeDMFixtures(t, string(state.PhaseSuspended))

	disp := &wakeTrackingDispatcher{}
	srv.SetDispatcher(disp)

	// Simulate agent becoming ready.
	go func() {
		time.Sleep(200 * time.Millisecond)
		_ = s.UpdateAgentStatus(context.Background(), target.ID, store.AgentStatusUpdate{
			Phase:    string(state.PhaseRunning),
			Activity: "idle",
		})
	}()

	result, dmErr := srv.ExecuteAgentDM(context.Background(), &AgentDMInput{
		SenderAgent:    sender,
		SenderIdentity: wakeDMSenderIdentity(sender, ScopeProjectRead, ScopeAgentLifecycle),
		TargetAgent:    target,
		Msg:            "hello after wake",
		Type:           "instruction",
		ProjectID:      sender.ProjectID,
		Wake:           true,
	})

	require.Nil(t, dmErr, "ExecuteAgentDM should succeed")
	require.NotNil(t, result)
	assert.Equal(t, AgentDMAccepted, result.Outcome)
	assert.NotEmpty(t, result.MessageID)

	// Verify resume was invoked exactly once (AC-1).
	starts := disp.getStartCalls()
	require.Len(t, starts, 1)
	assert.True(t, starts[0].Continue)
}

func TestExecuteAgentDM_Wake_Running_NoResume(t *testing.T) {
	srv, _, sender, target := createWakeDMFixtures(t, string(state.PhaseRunning))

	disp := &wakeTrackingDispatcher{}
	srv.SetDispatcher(disp)

	result, dmErr := srv.ExecuteAgentDM(context.Background(), &AgentDMInput{
		SenderAgent:    sender,
		SenderIdentity: &wakeDMTestIdentity{id: sender.ID, projectID: sender.ProjectID, ancestry: sender.Ancestry},
		TargetAgent:    target,
		Msg:            "hello already running",
		Type:           "instruction",
		ProjectID:      sender.ProjectID,
		Wake:           true,
	})

	require.Nil(t, dmErr)
	require.NotNil(t, result)
	assert.Equal(t, AgentDMAccepted, result.Outcome)

	// No resume should have been invoked (AC-4).
	starts := disp.getStartCalls()
	assert.Empty(t, starts)
}

func TestExecuteAgentDM_Wake_Stopped_NoDispatch(t *testing.T) {
	srv, _, sender, target := createWakeDMFixtures(t, string(state.PhaseStopped))

	disp := &wakeTrackingDispatcher{}
	srv.SetDispatcher(disp)

	result, dmErr := srv.ExecuteAgentDM(context.Background(), &AgentDMInput{
		SenderAgent:    sender,
		SenderIdentity: &wakeDMTestIdentity{id: sender.ID, projectID: sender.ProjectID, ancestry: sender.Ancestry},
		TargetAgent:    target,
		Msg:            "should not be delivered",
		Type:           "instruction",
		ProjectID:      sender.ProjectID,
		Wake:           true,
	})

	assert.Nil(t, result, "result should be nil on wake failure")
	require.NotNil(t, dmErr)
	assert.Equal(t, http.StatusBadRequest, dmErr.HTTPStatus)
	assert.Contains(t, dmErr.Message, "stopped")

	// No message dispatch should have occurred (AC-4).
	msgs := disp.getMessageCalls()
	assert.Empty(t, msgs)
}

func TestExecuteAgentDM_NoWake_Suspended_Rejected(t *testing.T) {
	srv, _, sender, target := createWakeDMFixtures(t, string(state.PhaseSuspended))

	disp := &wakeTrackingDispatcher{}
	srv.SetDispatcher(disp)

	result, dmErr := srv.ExecuteAgentDM(context.Background(), &AgentDMInput{
		SenderAgent:    sender,
		SenderIdentity: &wakeDMTestIdentity{id: sender.ID, projectID: sender.ProjectID, ancestry: sender.Ancestry},
		TargetAgent:    target,
		Msg:            "should be queued until resume",
		Type:           "instruction",
		ProjectID:      sender.ProjectID,
		Wake:           false,
	})

	require.Nil(t, dmErr)
	require.NotNil(t, result)
	assert.Equal(t, AgentDMAccepted, result.Outcome)
	assert.True(t, result.Held)
	assert.Equal(t, store.MessageHoldKindSuspended, result.HoldKind)
	assert.Empty(t, disp.getStartCalls())
	assert.Empty(t, disp.getMessageCalls())
}

// TestExecuteAgentDM_Wake_DeniedDoesNotResume verifies that an
// authorization-denied request does not invoke resume (AC-2).
func TestExecuteAgentDM_Wake_DeniedDoesNotResume(t *testing.T) {
	srv, s, sender, target := createWakeDMFixtures(t, string(state.PhaseSuspended))
	ctx := context.Background()

	// Set message modes to deny: sender is none (sealed), target is project.
	// Must update the store record because authorizeAgentMessage re-reads
	// the sender from the store.
	sender.MessageMode = store.MessageModeNone
	require.NoError(t, s.UpdateAgent(ctx, sender))

	disp := &wakeTrackingDispatcher{}
	srv.SetDispatcher(disp)

	result, dmErr := srv.ExecuteAgentDM(ctx, &AgentDMInput{
		SenderAgent:    sender,
		SenderIdentity: &wakeDMTestIdentity{id: sender.ID, projectID: sender.ProjectID, ancestry: sender.Ancestry},
		TargetAgent:    target,
		Msg:            "this should be denied",
		Type:           "instruction",
		ProjectID:      sender.ProjectID,
		Wake:           true,
	})

	assert.Nil(t, result)
	require.NotNil(t, dmErr)
	assert.Equal(t, ErrCodeMessageDenied, dmErr.Code)

	// No resume should have been invoked — admission denied before wake (AC-2).
	starts := disp.getStartCalls()
	assert.Empty(t, starts, "denied request must NOT invoke resume")
}

// TestExecuteAgentDM_Wake_OversizedDoesNotResume verifies that an oversized
// message does not invoke resume (AC-2).
func TestExecuteAgentDM_Wake_OversizedDoesNotResume(t *testing.T) {
	srv, _, sender, target := createWakeDMFixtures(t, string(state.PhaseSuspended))

	disp := &wakeTrackingDispatcher{}
	srv.SetDispatcher(disp)

	// Create a message that exceeds the length limit.
	longMsg := make([]byte, 200_001)
	for i := range longMsg {
		longMsg[i] = 'x'
	}

	result, dmErr := srv.ExecuteAgentDM(context.Background(), &AgentDMInput{
		SenderAgent:    sender,
		SenderIdentity: &wakeDMTestIdentity{id: sender.ID, projectID: sender.ProjectID, ancestry: sender.Ancestry},
		TargetAgent:    target,
		Msg:            string(longMsg),
		Type:           "instruction",
		ProjectID:      sender.ProjectID,
		Wake:           true,
	})

	assert.Nil(t, result)
	require.NotNil(t, dmErr)
	assert.Equal(t, ErrCodeValidationError, dmErr.Code)

	// No resume should have been invoked — validation failed before wake (AC-2).
	starts := disp.getStartCalls()
	assert.Empty(t, starts, "oversized message must NOT invoke resume")
}

func TestExecuteAgentDM_Wake_ManagedRuntime_Unsupported(t *testing.T) {
	srv, _, sender, target := createWakeDMFixtures(t, string(state.PhaseSuspended))
	target.Runtime = "managed:test-backend"

	disp := &wakeTrackingDispatcher{}
	srv.SetDispatcher(disp)

	result, dmErr := srv.ExecuteAgentDM(context.Background(), &AgentDMInput{
		SenderAgent:    sender,
		SenderIdentity: wakeDMSenderIdentity(sender, ScopeProjectRead, ScopeAgentLifecycle),
		TargetAgent:    target,
		Msg:            "wake managed",
		Type:           "instruction",
		ProjectID:      sender.ProjectID,
		Wake:           true,
	})

	assert.Nil(t, result)
	require.NotNil(t, dmErr)
	assert.Equal(t, ErrCodeUnsupportedCapability, dmErr.Code)
	assert.Equal(t, http.StatusUnprocessableEntity, dmErr.HTTPStatus)
	assert.Contains(t, dmErr.Message, "managed agent runtimes")

	// No resume should have been invoked (AC-5).
	starts := disp.getStartCalls()
	assert.Empty(t, starts)
}

// ---------------------------------------------------------------------------
// Wire-level test: wake:true targeting a human recipient invokes zero resumes
// (AC-3 regression guard)
// ---------------------------------------------------------------------------

func TestOutboundMessage_WakeHumanRecipient_ZeroResumes(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	project := &store.Project{
		ID:   api.NewUUID(),
		Name: "Wake Human Test",
		Slug: "wake-human-test",
	}
	require.NoError(t, s.CreateProject(ctx, project))

	user := &store.User{
		ID:     api.NewUUID(),
		Email:  "human-wake-test@test.example",
		Role:   store.UserRoleMember,
		Status: "active",
	}
	require.NoError(t, s.CreateUser(ctx, user))

	agent := &store.Agent{
		ID:          api.NewUUID(),
		Name:        "wake-human-sender",
		Slug:        "wake-human-sender",
		ProjectID:   project.ID,
		Phase:       string(state.PhaseRunning),
		MessageMode: store.MessageModeProject,
	}
	require.NoError(t, s.CreateAgent(ctx, agent))

	disp := &wakeTrackingDispatcher{}
	srv.SetDispatcher(disp)

	// Send an outbound message with wake:true to a human user.
	body, _ := json.Marshal(OutboundMessageRequest{
		Recipient: "user:" + user.Email,
		Msg:       "hello human with wake",
		Wake:      true,
	})
	req := httptest.NewRequest(http.MethodPost,
		"/api/v1/agents/"+agent.ID+"/outbound-message", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(contextWithIdentity(req.Context(), &agentIdentityWrapper{&AgentTokenClaims{
		Claims:    jwt.Claims{Subject: agent.ID},
		ProjectID: project.ID,
	}}))

	rr := httptest.NewRecorder()
	srv.handleAgentOutboundMessage(rr, req, agent.ID)

	// Expect success — wake is silently ignored for human recipients.
	assert.Equal(t, http.StatusOK, rr.Code,
		"outbound message to human with wake:true should succeed; body: %s", rr.Body.String())

	// Zero DispatchAgentStart calls — wake must not invoke resume on a human.
	starts := disp.getStartCalls()
	assert.Empty(t, starts, "wake:true targeting a human recipient must invoke zero resumes")
}

// ---------------------------------------------------------------------------
// Wake readiness-timeout quota accounting (ptone/scion#1984)
//
// A DM wake re-reserves the target's max_agents_per_broker slot before
// dispatch (ptone/scion#1963). If the resumed container then fails to signal
// readiness in time, the container itself may still be running — a readiness
// timeout is not a confirmed exit. Before this fix, the timeout path wrote
// phase=error directly, an uncounted phase, so the reservation looked stale
// to ReconcileStaleBrokerQuotaReservations and was released out from under a
// (possibly still-running) container, letting the broker exceed its cap.
// ---------------------------------------------------------------------------

// TestBrokerQuota_WakeReadinessTimeoutHoldsSlotThroughReconcile is the RED/GREEN
// regression test for ptone/scion#1984: a wake readiness timeout must keep the
// broker slot reserved through a reconcile pass, and a subsequent start at cap
// must still be refused.
func TestBrokerQuota_WakeReadinessTimeoutHoldsSlotThroughReconcile(t *testing.T) {
	// createWakeDMFixtures also creates a permanently-running sender agent on
	// the same broker (needed for message authorization), created directly
	// via the store rather than the reservation-creating HTTP flow. It holds
	// no reservation of its own until a reconcile pass backfills one, so the
	// cap below is sized for target + sender: 2.
	srv, s, sender, target := createWakeDMFixtures(t, string(state.PhaseSuspended))
	setBrokerAgentCeiling(t, s, 2)
	require.Equal(t, sender.RuntimeBrokerID, target.RuntimeBrokerID)

	disp := &wakeTrackingDispatcher{}
	srv.SetDispatcher(disp)

	// Target never reports activity, so waitForAgentReady times out.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	result, dmErr := srv.wakeAgentForDM(ctx, target)
	assert.Nil(t, result)
	require.NotNil(t, dmErr, "readiness timeout must surface as a wake failure")

	require.EqualValues(t, 1, brokerReservationCount(t, s, target.RuntimeBrokerID),
		"wake must reserve the slot before dispatch")

	// Run the periodic sweep that reconciles reservations against observed
	// phase. It also backfills the sender's until-now-unreserved running
	// agent, bringing the count to 2 (= the cap) — unless the timeout
	// wrongly freed the target's slot first, in which case it would stay at
	// 1. On base this releases the target's slot because phase=error is
	// uncounted; on head the agent is still "starting" (counted), so its
	// reservation survives alongside the backfilled sender.
	srv.ReconcileStaleBrokerQuotaReservations(context.Background())
	require.EqualValues(t, 2, brokerReservationCount(t, s, target.RuntimeBrokerID),
		"reconcile must not release a wake-timeout agent's reservation while its container may still be running")

	// At cap, starting a third agent on the same broker/project must be
	// refused — on base this incorrectly returns 200 because the reconcile
	// pass above already freed the target's slot.
	candidate := &store.Agent{
		ID:              tid("wake-cap-candidate"),
		Slug:            "wake-cap-candidate",
		Name:            "Wake Cap Candidate",
		ProjectID:       target.ProjectID,
		RuntimeBrokerID: target.RuntimeBrokerID,
		Phase:           string(state.PhaseStopped),
	}
	require.NoError(t, s.CreateAgent(context.Background(), candidate))

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+candidate.ID+"/start", nil)
	assert.Equal(t, http.StatusTooManyRequests, rec.Code, rec.Body.String())
}

// TestBrokerQuota_WakeReadinessTimeoutThenConfirmedStopReleases is the positive
// control for #1984: once the runtime broker actually confirms the container
// exited (reported over heartbeat, the normal "hub observes reality" path),
// the reservation must still be released.
func TestBrokerQuota_WakeReadinessTimeoutThenConfirmedStopReleases(t *testing.T) {
	srv, s, _, target := createWakeDMFixtures(t, string(state.PhaseSuspended))
	setBrokerAgentCeiling(t, s, 1)

	disp := &wakeTrackingDispatcher{}
	srv.SetDispatcher(disp)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, dmErr := srv.wakeAgentForDM(ctx, target)
	require.NotNil(t, dmErr)

	require.EqualValues(t, 1, brokerReservationCount(t, s, target.RuntimeBrokerID))

	// The broker later reports, via heartbeat, that the container actually
	// exited. This must drive reconcileBrokerQuotaAfterPhaseWrite and free the
	// slot the normal way.
	ec := 1
	code := sendHeartbeat(t, srv, target.RuntimeBrokerID, target.ProjectID, brokerAgentHeartbeat{
		Slug:       target.Slug,
		Phase:      "stopped",
		ExitCode:   &ec,
		ExitReason: "crashed",
	})
	require.Equal(t, http.StatusOK, code)

	// Only the target's slot is asserted (the fixture's running sender holds
	// no reservation; nothing here backfills it).
	assert.False(t, hasReservation(t, s, store.LimitMaxAgentsPerBroker, target.ID),
		"a confirmed container stop must free the slot")
}

// wakeWithReadinessBudget wakes target with a bounded caller context; the test
// dispatcher never reports readiness, so wake fails on the readiness path.
func wakeWithReadinessBudget(t *testing.T, srv *Server, target *store.Agent, d time.Duration) *AgentDMError {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	_, dmErr := srv.wakeAgentForDM(ctx, target)
	return dmErr
}

// TestBrokerQuota_WakeReadinessTimeoutLiveCtxNoTransientRelease is a further
// regression guard for #1984: a wake that fails readiness with a LIVE caller
// context (the unexpected-phase fast-fail path in waitForAgentReady, which
// takes the same failure branch as the internal 30s readiness timeout) must
// not release the broker quota slot even transiently while the container is
// still alive — a start at cap issued BEFORE any reconcile tick must be
// rejected. The two tests above cannot catch a caller-ctx-keyed release
// because they always reach the failure through an already-expired caller
// context, where such a release would be a silent no-op.
func TestBrokerQuota_WakeReadinessTimeoutLiveCtxNoTransientRelease(t *testing.T) {
	u := newWakeQuotaFixture(t, "wq-livectx", 1)
	go func() {
		time.Sleep(300 * time.Millisecond)
		// "stopping" is rejected by waitForAgentReady's phase check (unlike
		// the tolerated legacy "resumed" value, ptone/scion#1956) but is
		// still broker-quota counted (isBrokerQuotaCountedPhase), so this
		// still exercises the fast-fail path on a live caller context
		// without changing the slot assertion below.
		_ = u.s.UpdateAgentStatus(context.Background(), u.target.ID, store.AgentStatusUpdate{Phase: string(state.PhaseStopping)})
	}()
	dmErr := wakeWithReadinessBudget(t, u.srv, u.target, 10*time.Second)
	require.NotNil(t, dmErr)
	require.Equal(t, http.StatusBadGateway, dmErr.HTTPStatus, dmErr.Message)
	assert.Contains(t, dmErr.Message, "unexpected phase", "must fail fast via the phase check, not the 10s budget")
	assert.EqualValues(t, 1, u.count(t), "slot held immediately after live-ctx wake failure")

	disp := &quotaLifecycleDispatcher{}
	u.srv.SetDispatcher(disp)
	other := newQuotaTestAgent(t, u.s, u.broker, u.project, "wq-livectx-other", state.PhaseStopped)
	rec := doRequest(t, u.srv, http.MethodPost, "/api/v1/agents/"+other.ID+"/start", nil)
	assertBrokerQuotaExceeded(t, rec)
	assert.EqualValues(t, 0, disp.startCount.Load(), "no second container dispatched")
}

// wakeOptionsRecordingDispatcher implements both AgentDispatcher and
// startOptionsDispatcher so tests can verify StartDispatchOptions.WakeForMessage.
type wakeOptionsRecordingDispatcher struct {
	wakeTrackingDispatcher
	optMu      sync.Mutex
	optCalls   []StartDispatchOptions
	plainCalls int
}

func (d *wakeOptionsRecordingDispatcher) DispatchAgentStart(ctx context.Context, agent *store.Agent, task string, resume bool) error {
	d.optMu.Lock()
	d.plainCalls++
	d.optMu.Unlock()
	return d.wakeTrackingDispatcher.DispatchAgentStart(ctx, agent, task, resume)
}

func (d *wakeOptionsRecordingDispatcher) DispatchAgentStartWithOptions(ctx context.Context, agent *store.Agent, task string, resume bool, opts StartDispatchOptions) (*StartDispatchResult, error) {
	d.optMu.Lock()
	d.optCalls = append(d.optCalls, opts)
	d.optMu.Unlock()
	if err := d.wakeTrackingDispatcher.DispatchAgentStart(ctx, agent, task, resume); err != nil {
		return nil, err
	}
	return nil, nil
}

// TestWakeAgentForDM_SetsWakeForMessage (T9) verifies that wakeAgentForDM
// dispatches with WakeForMessage=true (synchronous), whereas manual start
// (StartClaimUser) and restart do not set WakeForMessage.
func TestWakeAgentForDM_SetsWakeForMessage(t *testing.T) {
	srv, s, _, target := createWakeDMFixtures(t, string(state.PhaseSuspended))

	disp := &wakeOptionsRecordingDispatcher{}
	srv.SetDispatcher(disp)

	go func() {
		time.Sleep(150 * time.Millisecond)
		_ = s.UpdateAgentStatus(context.Background(), target.ID, store.AgentStatusUpdate{
			Phase:    string(state.PhaseRunning),
			Activity: "idle",
		})
	}()

	result, dmErr := srv.wakeAgentForDM(context.Background(), target)
	require.Nil(t, dmErr)
	require.NotNil(t, result)
	assert.Equal(t, WakeResumed, result.Outcome)

	disp.optMu.Lock()
	require.Len(t, disp.optCalls, 1, "wakeAgentForDM should call DispatchAgentStartWithOptions once")
	assert.True(t, disp.optCalls[0].WakeForMessage, "wakeAgentForDM must set WakeForMessage=true")
	assert.Equal(t, defaultMessageReadyHoldTTL, disp.optCalls[0].WakeReadyHoldTTL, "wakeAgentForDM must pass Hub's effective messageReadyHoldTTL")
	assert.False(t, disp.optCalls[0].Async, "wakeAgentForDM must stay synchronous")
	assert.Equal(t, 0, disp.plainCalls, "wakeAgentForDM should not fall back to plain DispatchAgentStart")
	disp.optMu.Unlock()

	// Custom server.hub.message_ready_hold propagates to StartDispatchOptions.
	srv.config.MessageReadyHold = 7 * time.Minute
	require.NoError(t, s.UpdateAgentStatus(context.Background(), target.ID, store.AgentStatusUpdate{
		Phase: string(state.PhaseSuspended),
	}))
	target.Phase = string(state.PhaseSuspended)
	go func() {
		time.Sleep(150 * time.Millisecond)
		_ = s.UpdateAgentStatus(context.Background(), target.ID, store.AgentStatusUpdate{
			Phase:    string(state.PhaseRunning),
			Activity: "idle",
		})
	}()
	result, dmErr = srv.wakeAgentForDM(context.Background(), target)
	require.Nil(t, dmErr)
	require.NotNil(t, result)
	assert.Equal(t, WakeResumed, result.Outcome)

	disp.optMu.Lock()
	require.Len(t, disp.optCalls, 2, "second wakeAgentForDM should call DispatchAgentStartWithOptions")
	assert.True(t, disp.optCalls[1].WakeForMessage)
	assert.Equal(t, 7*time.Minute, disp.optCalls[1].WakeReadyHoldTTL, "custom message_ready_hold must propagate")
	disp.optMu.Unlock()

	// Manual start (StartClaimUser) must not set WakeForMessage.
	require.NoError(t, s.UpdateAgentStatus(context.Background(), target.ID, store.AgentStatusUpdate{
		Phase: string(state.PhaseSuspended),
	}))
	target.Phase = string(state.PhaseSuspended)
	err := srv.startAgentCore(context.Background(), target, StartOpts{
		Kind:   store.StartClaimUser,
		Resume: true,
	})
	require.NoError(t, err)

	disp.optMu.Lock()
	assert.Len(t, disp.optCalls, 2, "manual StartClaimUser must not pass WakeForMessage=true")
	assert.Equal(t, 1, disp.plainCalls, "synchronous manual StartClaimUser uses plain DispatchAgentStart")
	disp.optMu.Unlock()
}

// wakeDisconnectDispatcher cancels callerCancel as soon as the resume dispatch
// starts, simulating a CLI client timing out and disconnecting mid-wake.
type wakeDisconnectDispatcher struct {
	wakeTrackingDispatcher
	onStart func()
}

func (d *wakeDisconnectDispatcher) DispatchAgentStart(ctx context.Context, agent *store.Agent, task string, resume bool) error {
	if d.onStart != nil {
		d.onStart()
	}
	return d.wakeTrackingDispatcher.DispatchAgentStart(ctx, agent, task, resume)
}

// TestExecuteAgentDM_Wake_ClientDisconnectDuringWake_StillDelivers verifies
// that when a sender disconnects while the target agent is resuming (e.g. a
// CLI send timing out during a slow wake), ExecuteAgentDM still persists and
// dispatches the message once the wake completes instead of dropping it
// (ptone/scion#9757).
func TestExecuteAgentDM_Wake_ClientDisconnectDuringWake_StillDelivers(t *testing.T) {
	srv, s, sender, target := createWakeDMFixtures(t, string(state.PhaseSuspended))

	reqCtx, cancelReq := context.WithCancel(context.Background())
	defer cancelReq()

	disp := &wakeDisconnectDispatcher{
		onStart: func() {
			// Simulate client disconnect while wake is in flight.
			cancelReq()
		},
	}
	srv.SetDispatcher(disp)

	// Simulate agent becoming ready after the client disconnected.
	go func() {
		time.Sleep(200 * time.Millisecond)
		_ = s.UpdateAgentStatus(context.Background(), target.ID, store.AgentStatusUpdate{
			Phase:    string(state.PhaseRunning),
			Activity: "idle",
		})
	}()

	result, dmErr := srv.ExecuteAgentDM(reqCtx, &AgentDMInput{
		SenderAgent:    sender,
		SenderIdentity: wakeDMSenderIdentity(sender, ScopeProjectRead, ScopeAgentLifecycle),
		TargetAgent:    target,
		Msg:            "do not drop me during slow wake",
		Type:           "instruction",
		ProjectID:      sender.ProjectID,
		Wake:           true,
	})

	require.Nil(t, dmErr, "ExecuteAgentDM must not fail when client disconnects mid-wake")
	require.NotNil(t, result)
	assert.Equal(t, AgentDMAccepted, result.Outcome)
	assert.NotEmpty(t, result.MessageID)

	starts := disp.getStartCalls()
	require.Len(t, starts, 1, "agent should be resumed once")
	assert.True(t, starts[0].Continue)

	disp.mu2.Lock()
	msgs := append([]wakeDispatchMsg(nil), disp.messageCalls...)
	disp.mu2.Unlock()
	require.Len(t, msgs, 1, "message must be dispatched after wake completes")
	assert.Equal(t, "do not drop me during slow wake", msgs[0].Message)

	stored, err := s.GetMessage(context.Background(), result.MessageID)
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Equal(t, "do not drop me during slow wake", stored.Msg)
}

// TestHandleAgentMessage_HumanWake_ClientDisconnectDuringWake_StillDelivers
// verifies that a human POST /api/v1/agents/{id}/message with wake=true still
// persists and delivers the message if the HTTP client disconnects while the
// agent is resuming (ptone/scion#9757).
func TestHandleAgentMessage_HumanWake_ClientDisconnectDuringWake_StillDelivers(t *testing.T) {
	srv, s, _, target := createWakeDMFixtures(t, string(state.PhaseSuspended))

	reqCtx, cancelReq := context.WithCancel(context.Background())
	defer cancelReq()

	disp := &wakeDisconnectDispatcher{
		onStart: func() {
			cancelReq()
		},
	}
	srv.SetDispatcher(disp)

	go func() {
		time.Sleep(200 * time.Millisecond)
		_ = s.UpdateAgentStatus(context.Background(), target.ID, store.AgentStatusUpdate{
			Phase:    string(state.PhaseRunning),
			Activity: "idle",
		})
	}()

	body := map[string]any{
		"message": "human message during slow wake",
		"wake":    true,
	}
	raw, err := json.Marshal(body)
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+target.ID+"/message", bytes.NewReader(raw))
	req = req.WithContext(reqCtx)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+testDevToken)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	starts := disp.getStartCalls()
	require.Len(t, starts, 1, "agent should be resumed once")
	assert.True(t, starts[0].Continue)

	disp.mu2.Lock()
	msgs := append([]wakeDispatchMsg(nil), disp.messageCalls...)
	disp.mu2.Unlock()
	require.Len(t, msgs, 1, "human message must still be dispatched after wake completes despite client disconnect")
	assert.Equal(t, "human message during slow wake", msgs[0].Message)
}

// TestStartAgentCore_ManualResumeAndRestartWithDeliveryHold_SetsWakeForMessage
// verifies that:
//   - manual resume (StartClaimUser, Resume: true, Task: "") with a held message
//     dispatches WakeForMessage=true with WakeReadyHoldTTL > 0;
//   - manual resume with no held messages leaves WakeForMessage=false;
//   - manual resume with an explicit Task leaves WakeForMessage=false even when
//     held messages exist;
//   - Conduit runtimes (cloudrun / cloudrun-instances) align WakeReadyHoldTTL
//     to messageHoldTTL (10m) while non-Conduit runtimes keep messageReadyHoldTTL (5m);
//   - non-resume start/restart (Resume: false, Task: "") with prior activity and
//     held messages sets WakeForMessage=true so queued messages arrive ahead of
//     the restart notice.
func TestStartAgentCore_ManualResumeAndRestartWithDeliveryHold_SetsWakeForMessage(t *testing.T) {
	ctx := context.Background()

	queueSuspendedMessage := func(t *testing.T, srv *Server, s store.Store, ag *store.Agent) {
		t.Helper()
		require.NoError(t, s.UpdateAgentStatus(ctx, ag.ID, store.AgentStatusUpdate{
			Phase:         string(state.PhaseSuspended),
			SuspendReason: string(state.SuspendReasonUser),
		}))
		rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+ag.ID+"/message", map[string]any{
			"message": "queued while suspended",
		})
		require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
		hasHold, err := s.HasAgentDeliveryHold(ctx, ag.ID)
		require.NoError(t, err)
		require.True(t, hasHold, "expected delivery hold marker after queueing suspended message")
	}

	t.Run("manual resume with held message sets WakeForMessage and default 5m TTL on non-Conduit runtime", func(t *testing.T) {
		srv, s, _, target := createWakeDMFixtures(t, string(state.PhaseSuspended))
		disp := &wakeOptionsRecordingDispatcher{}
		srv.SetDispatcher(disp)

		queueSuspendedMessage(t, srv, s, target)
		fresh, err := s.GetAgent(ctx, target.ID)
		require.NoError(t, err)
		fresh.Runtime = "docker"

		require.NoError(t, srv.startAgentCore(ctx, fresh, StartOpts{
			Kind:   store.StartClaimUser,
			Resume: true,
		}))

		disp.optMu.Lock()
		defer disp.optMu.Unlock()
		require.Len(t, disp.optCalls, 1)
		assert.True(t, disp.optCalls[0].WakeForMessage)
		assert.Equal(t, defaultMessageReadyHoldTTL, disp.optCalls[0].WakeReadyHoldTTL)
		assert.Equal(t, 0, disp.plainCalls)
	})

	t.Run("manual resume with no held message leaves WakeForMessage false", func(t *testing.T) {
		srv, _, _, target := createWakeDMFixtures(t, string(state.PhaseSuspended))
		disp := &wakeOptionsRecordingDispatcher{}
		srv.SetDispatcher(disp)

		require.NoError(t, srv.startAgentCore(ctx, target, StartOpts{
			Kind:   store.StartClaimUser,
			Resume: true,
		}))

		disp.optMu.Lock()
		defer disp.optMu.Unlock()
		assert.Empty(t, disp.optCalls)
		assert.Equal(t, 1, disp.plainCalls)
	})

	t.Run("manual resume with explicit task leaves WakeForMessage false even with held message", func(t *testing.T) {
		srv, s, _, target := createWakeDMFixtures(t, string(state.PhaseSuspended))
		disp := &wakeOptionsRecordingDispatcher{}
		srv.SetDispatcher(disp)

		queueSuspendedMessage(t, srv, s, target)
		fresh, err := s.GetAgent(ctx, target.ID)
		require.NoError(t, err)

		require.NoError(t, srv.startAgentCore(ctx, fresh, StartOpts{
			Kind:   store.StartClaimUser,
			Resume: true,
			Task:   "explicit override task",
		}))

		disp.optMu.Lock()
		defer disp.optMu.Unlock()
		assert.Empty(t, disp.optCalls)
		assert.Equal(t, 1, disp.plainCalls)
	})

	t.Run("Conduit runtime aligns WakeReadyHoldTTL to 10m messageHoldTTL", func(t *testing.T) {
		for _, rt := range []string{"cloudrun", "cloudrun-instances"} {
			t.Run(rt, func(t *testing.T) {
				srv, s, _, target := createWakeDMFixtures(t, string(state.PhaseSuspended))
				disp := &wakeOptionsRecordingDispatcher{}
				srv.SetDispatcher(disp)

				queueSuspendedMessage(t, srv, s, target)
				fresh, err := s.GetAgent(ctx, target.ID)
				require.NoError(t, err)
				fresh.Runtime = rt

				require.NoError(t, srv.startAgentCore(ctx, fresh, StartOpts{
					Kind:   store.StartClaimUser,
					Resume: true,
				}))

				disp.optMu.Lock()
				defer disp.optMu.Unlock()
				require.Len(t, disp.optCalls, 1)
				assert.True(t, disp.optCalls[0].WakeForMessage)
				assert.Equal(t, messageHoldTTL, disp.optCalls[0].WakeReadyHoldTTL)
			})
		}
	})

	t.Run("non-resume start with prior status and held message sets WakeForMessage", func(t *testing.T) {
		srv, s, _, target := createWakeDMFixtures(t, string(state.PhaseSuspended))
		disp := &wakeOptionsRecordingDispatcher{}
		srv.SetDispatcher(disp)

		queueSuspendedMessage(t, srv, s, target)
		require.NoError(t, s.UpdateAgentStatus(ctx, target.ID, store.AgentStatusUpdate{
			Phase:    string(state.PhaseStopped),
			Activity: string(state.ActivityIdle),
		}))
		fresh, err := s.GetAgent(ctx, target.ID)
		require.NoError(t, err)
		fresh.Activity = string(state.ActivityIdle)

		require.NoError(t, srv.startAgentCore(ctx, fresh, StartOpts{
			Kind:   store.StartClaimUser,
			Resume: false,
		}))

		disp.optMu.Lock()
		defer disp.optMu.Unlock()
		require.Len(t, disp.optCalls, 1)
		assert.True(t, disp.optCalls[0].WakeForMessage)
		assert.Equal(t, defaultMessageReadyHoldTTL, disp.optCalls[0].WakeReadyHoldTTL)
	})
}
