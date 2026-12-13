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
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMessageSuspendedHoldTTL_DefaultAndMaxCap(t *testing.T) {
	srv := &Server{}
	assert.Equal(t, 10, srv.heldMessagesCap())
	assert.Equal(t, 10*time.Minute, maxHoldBufferAgeForServer(srv))
	assert.Equal(t, 10*time.Minute, srv.messageSuspendedHoldTTL())
	srv.config.MessageSuspendedHold = 12 * time.Minute
	assert.Equal(t, 12*time.Minute, srv.messageSuspendedHoldTTL())
	srv.config.MessageSuspendedHold = 30 * time.Minute
	assert.Equal(t, 15*time.Minute, srv.messageSuspendedHoldTTL())
	srv.config.MessageReadyHold = 12 * time.Minute
	assert.Equal(t, 12*time.Minute, maxHoldBufferAgeForServer(srv))
}

func TestSuspendedMessageQueue_UserDirectMessageQueuedCap409AndRedrivenOnResume(t *testing.T) {
	srv, s, agent := createWakeTestFixtures(t, string(state.PhaseSuspended))
	ctx := context.Background()

	require.NoError(t, s.UpdateAgentStatus(ctx, agent.ID, store.AgentStatusUpdate{
		Phase:         string(state.PhaseSuspended),
		SuspendReason: string(state.SuspendReasonUser),
	}))
	_, err := s.SetAgentRunID(ctx, agent.ID, "run-susp-1", nil)
	require.NoError(t, err)

	disp := &wakeRecordingDispatcher{}
	srv.SetDispatcher(disp)

	// Override per-agent cap to 2 to verify 409 overflow cleanly.
	rt := srv.holdRuntime()
	rt.mu.Lock()
	rt.maxHeldOverride = 2
	rt.mu.Unlock()

	// 1st message to user-suspended agent (without --wake) queues instead of 409.
	rec1 := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/message", map[string]any{
		"message": "first queued message",
	})
	require.Equal(t, http.StatusOK, rec1.Code, "body: %s", rec1.Body.String())
	var resp1 MessageDeliveryResponse
	require.NoError(t, json.Unmarshal(rec1.Body.Bytes(), &resp1))
	assert.True(t, resp1.Held, "message 1 must be reported as held")
	require.NotEmpty(t, resp1.MessageID)

	// 2nd message also queues.
	rec2 := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/message", map[string]any{
		"message": "second queued message",
	})
	require.Equal(t, http.StatusOK, rec2.Code, "body: %s", rec2.Body.String())
	var resp2 MessageDeliveryResponse
	require.NoError(t, json.Unmarshal(rec2.Body.Bytes(), &resp2))
	assert.True(t, resp2.Held, "message 2 must be reported as held")

	// 3rd message exceeds cap (2) and returns HTTP 409 agent_message_queue_full.
	rec3 := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/message", map[string]any{
		"message": "third overflow message",
	})
	require.Equal(t, http.StatusConflict, rec3.Code, "body: %s", rec3.Body.String())
	assert.Contains(t, rec3.Body.String(), ErrCodeAgentMessageQueueFull)

	// No broker dispatch or wake occurred while suspended.
	assert.Empty(t, disp.getCalls(), "no live dispatch while suspended")

	// Verify stored rows are awaiting_session with hold_kind=suspended.
	m1, err := s.GetMessage(ctx, resp1.MessageID)
	require.NoError(t, err)
	assert.Equal(t, store.MessageDispatchAwaitingSession, m1.DispatchState)
	assert.Equal(t, store.MessageHoldKindSuspended, m1.HoldKind)

	// Resume agent into a new run incarnation and mark it ready (AcceptsInput).
	_, err = s.SetAgentRunID(ctx, agent.ID, "run-susp-2", nil)
	require.NoError(t, err)
	require.NoError(t, s.UpdateAgentStatus(ctx, agent.ID, store.AgentStatusUpdate{
		Phase:    string(state.PhaseRunning),
		Activity: string(state.ActivityIdle),
	}))
	resumedAgent, err := s.GetAgent(ctx, agent.ID)
	require.NoError(t, err)
	srv.rebindSuspendedHeldMessages(ctx, resumedAgent, "run-susp-1")
	srv.redriveAgentHeldMessagesOnce(ctx, agent.ID)

	// Both messages were redriven in FIFO order.
	calls := disp.getCalls()
	require.Len(t, calls, 2)
	assert.Equal(t, "first queued message", calls[0].Message)
	assert.Equal(t, "second queued message", calls[1].Message)
	m1After, err := s.GetMessage(ctx, resp1.MessageID)
	require.NoError(t, err)
	assert.Equal(t, store.MessageDispatchDispatched, m1After.DispatchState)
	m2After, err := s.GetMessage(ctx, resp2.MessageID)
	require.NoError(t, err)
	assert.Equal(t, store.MessageDispatchDispatched, m2After.DispatchState)
}

func TestSuspendedMessageQueue_PeerDMQueuedNeverWakesAndRedrivesOnResume(t *testing.T) {
	srv, s, peer, target := createWakeDMFixtures(t, string(state.PhaseSuspended))
	ctx := context.Background()

	require.NoError(t, s.UpdateAgentStatus(ctx, target.ID, store.AgentStatusUpdate{
		Phase:         string(state.PhaseSuspended),
		SuspendReason: string(state.SuspendReasonUser),
	}))
	_, err := s.SetAgentRunID(ctx, target.ID, "run-peer-1", nil)
	require.NoError(t, err)

	disp := &wakeRecordingDispatcher{}
	srv.SetDispatcher(disp)

	peerIdent := &storedAgentIdentity{agent: peer}
	freshTarget, err := s.GetAgent(ctx, target.ID)
	require.NoError(t, err)

	// Peer sends DM without --wake -> queued (Held=true), never wakes.
	res, dmErr := srv.ExecuteAgentDM(ctx, &AgentDMInput{
		SenderAgent:    peer,
		SenderIdentity: peerIdent,
		TargetAgent:    freshTarget,
		ProjectID:      target.ProjectID,
		Msg:            "hello from peer while suspended",
		Type:           messages.TypeInstruction,
	})
	require.Nil(t, dmErr)
	require.NotNil(t, res)
	assert.True(t, res.Held)
	assert.Empty(t, disp.getCalls())

	// Peer attempting explicit --wake still gets 403 Forbidden.
	freshTarget, err = s.GetAgent(ctx, target.ID)
	require.NoError(t, err)
	_, wakeErr := srv.ExecuteAgentDM(ctx, &AgentDMInput{
		SenderAgent:    peer,
		SenderIdentity: peerIdent,
		TargetAgent:    freshTarget,
		ProjectID:      target.ProjectID,
		Msg:            "try to wake",
		Type:           messages.TypeInstruction,
		Wake:           true,
	})
	require.NotNil(t, wakeErr)
	assert.Equal(t, http.StatusForbidden, wakeErr.HTTPStatus)

	// Resume target -> redrive delivers peer's queued message.
	_, err = s.SetAgentRunID(ctx, target.ID, "run-peer-2", nil)
	require.NoError(t, err)
	require.NoError(t, s.UpdateAgentStatus(ctx, target.ID, store.AgentStatusUpdate{
		Phase:    string(state.PhaseRunning),
		Activity: string(state.ActivityIdle),
	}))
	resumed, err := s.GetAgent(ctx, target.ID)
	require.NoError(t, err)
	srv.rebindSuspendedHeldMessages(ctx, resumed, "run-peer-1")
	srv.redriveAgentHeldMessagesOnce(ctx, target.ID)

	require.Len(t, disp.getCalls(), 1)
	gotMsg, err := s.GetMessage(ctx, res.MessageID)
	require.NoError(t, err)
	assert.Equal(t, store.MessageDispatchDispatched, gotMsg.DispatchState)
}

func TestSuspendedMessageQueue_StopBeforeResumeFailsQueuedMessages(t *testing.T) {
	srv, s, agent := createWakeTestFixtures(t, string(state.PhaseSuspended))
	ctx := context.Background()

	require.NoError(t, s.UpdateAgentStatus(ctx, agent.ID, store.AgentStatusUpdate{
		Phase:         string(state.PhaseSuspended),
		SuspendReason: string(state.SuspendReasonUser),
	}))
	_, err := s.SetAgentRunID(ctx, agent.ID, "run-stop-1", nil)
	require.NoError(t, err)

	disp := &wakeRecordingDispatcher{}
	srv.SetDispatcher(disp)

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/message", map[string]any{
		"message": "will fail on stop",
	})
	require.Equal(t, http.StatusOK, rec.Code)
	var resp MessageDeliveryResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.True(t, resp.Held)

	// Transition agent to stopped and expire held messages.
	require.NoError(t, s.UpdateAgentStatus(ctx, agent.ID, store.AgentStatusUpdate{
		Phase: string(state.PhaseStopped),
	}))
	srv.expireHeldMessagesForAgent(ctx, agent.ID, holdFailReasonAgentStopped)

	got, err := s.GetMessage(ctx, resp.MessageID)
	require.NoError(t, err)
	assert.Equal(t, store.MessageDispatchFailed, got.DispatchState)
	require.NotNil(t, got.DispatchFailureReason)
	assert.Equal(t, holdFailReasonAgentStopped, *got.DispatchFailureReason)
}

// r1ResumeDispatcher simulates HTTPAgentDispatcher.beginRun persisting a new
// RunID before the broker start call, failing on the first resume attempt and
// succeeding on the second.
type r1ResumeDispatcher struct {
	recordingDispatcher
	s        store.Store
	mu2      sync.Mutex
	attempts int
}

func (d *r1ResumeDispatcher) DispatchAgentStart(ctx context.Context, agent *store.Agent, _ string, _ bool) error {
	d.mu2.Lock()
	d.attempts++
	attempt := d.attempts
	d.mu2.Unlock()

	if attempt == 1 {
		_, _ = d.s.SetAgentRunID(ctx, agent.ID, "run-failed-b", nil)
		agent.RunID = "run-failed-b"
		return fmt.Errorf("broker refused resume: %w", ErrLaunchInvalidPhase)
	}
	_, _ = d.s.SetAgentRunID(ctx, agent.ID, "run-good-c", nil)
	agent.RunID = "run-good-c"
	return nil
}

// TestSuspendedMessageQueue_FailedResumeThenSuccessfulResumeDeliversQueued is
// the R1 regression test: a failed resume after beginRun bumps agent.RunID and
// rolls back to suspended; the next successful resume via startAgentCore must
// still rebind earlier hold_kind=suspended rows and deliver them.
func TestSuspendedMessageQueue_FailedResumeThenSuccessfulResumeDeliversQueued(t *testing.T) {
	srv, s, agent := createWakeTestFixtures(t, string(state.PhaseSuspended))
	ctx := context.Background()

	require.NoError(t, s.UpdateAgentStatus(ctx, agent.ID, store.AgentStatusUpdate{
		Phase:         string(state.PhaseSuspended),
		SuspendReason: string(state.SuspendReasonUser),
	}))
	_, err := s.SetAgentRunID(ctx, agent.ID, "run-a", nil)
	require.NoError(t, err)

	disp := &r1ResumeDispatcher{s: s}
	srv.SetDispatcher(disp)

	// Queue message while agent is on run-a.
	rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/message", map[string]any{
		"message": "survives failed resume",
	})
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
	var resp MessageDeliveryResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.True(t, resp.Held)
	require.NotEmpty(t, resp.MessageID)

	// First resume attempt fails after beginRun bumped RunID to run-failed-b.
	aBeforeFail, err := s.GetAgent(ctx, agent.ID)
	require.NoError(t, err)
	err = srv.startAgentCore(ctx, aBeforeFail, StartOpts{
		Kind:   store.StartClaimUser,
		Resume: true,
	})
	require.Error(t, err)

	aAfterFail, err := s.GetAgent(ctx, agent.ID)
	require.NoError(t, err)
	assert.Equal(t, string(state.PhaseSuspended), aAfterFail.Phase)
	assert.Equal(t, "run-failed-b", aAfterFail.RunID)

	mAfterFail, err := s.GetMessage(ctx, resp.MessageID)
	require.NoError(t, err)
	assert.Equal(t, store.MessageDispatchAwaitingSession, mAfterFail.DispatchState)

	// Second resume attempt succeeds via startAgentCore, minting run-good-c.
	err = srv.startAgentCore(ctx, aAfterFail, StartOpts{
		Kind:   store.StartClaimUser,
		Resume: true,
	})
	require.NoError(t, err)

	// Mark agent ready (AcceptsInput) and run redrive.
	require.NoError(t, s.UpdateAgentStatus(ctx, agent.ID, store.AgentStatusUpdate{
		Phase:    string(state.PhaseRunning),
		Activity: string(state.ActivityIdle),
	}))
	srv.redriveAgentHeldMessagesOnce(ctx, agent.ID)

	calls := disp.getCalls()
	require.Len(t, calls, 1)
	assert.Equal(t, "survives failed resume", calls[0].Message)
	mFinal, err := s.GetMessage(ctx, resp.MessageID)
	require.NoError(t, err)
	assert.Equal(t, store.MessageDispatchDispatched, mFinal.DispatchState)
}

func TestSuspendedMessageQueue_GroupSendQueuesSuspendedMemberAndRedrivesOnResume(t *testing.T) {
	srv, s, runningAgent := createWakeTestFixtures(t, string(state.PhaseRunning))
	ctx := context.Background()

	suspAgent := &store.Agent{
		ID:              tid("group-susp-member"),
		Slug:            "group-susp-member",
		Name:            "Group Susp Member",
		ProjectID:       runningAgent.ProjectID,
		RuntimeBrokerID: runningAgent.RuntimeBrokerID,
		Phase:           string(state.PhaseSuspended),
		SuspendReason:   string(state.SuspendReasonUser),
		OwnerID:         DevUserID,
		CreatedBy:       DevUserID,
	}
	require.NoError(t, s.CreateAgent(ctx, suspAgent))
	_, err := s.SetAgentRunID(ctx, suspAgent.ID, "run-grp-1", nil)
	require.NoError(t, err)

	disp := &wakeRecordingDispatcher{}
	srv.SetDispatcher(disp)

	// Limit cap to 1 so a second group send verifies overflow handling.
	rt := srv.holdRuntime()
	rt.mu.Lock()
	rt.maxHeldOverride = 1
	rt.mu.Unlock()

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+runningAgent.ID+"/message", map[string]any{
		"structured_message": map[string]any{
			"recipient": "group[agent:" + runningAgent.Slug + ",agent:" + suspAgent.Slug + "]",
			"msg":       "hello group",
			"type":      messages.TypeInstruction,
		},
	})
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

	var groupResp struct {
		Results []GroupMessageRecipientResult `json:"results"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &groupResp))
	byRecip := map[string]GroupMessageRecipientResult{}
	for _, r := range groupResp.Results {
		byRecip[r.Recipient] = r
	}
	assert.Equal(t, "delivered", byRecip["agent:"+runningAgent.Slug].Status)
	assert.Equal(t, "held", byRecip["agent:"+suspAgent.Slug].Status)

	// Only runningAgent received a live dispatch.
	require.Len(t, disp.getCalls(), 1)
	assert.Equal(t, runningAgent.ID, disp.getCalls()[0].Agent.ID)

	// Second group send overflows suspended member's cap (1) -> per-recipient failure.
	rec2 := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+runningAgent.ID+"/message", map[string]any{
		"structured_message": map[string]any{
			"recipient": "group[agent:" + runningAgent.Slug + ",agent:" + suspAgent.Slug + "]",
			"msg":       "overflow group msg",
			"type":      messages.TypeInstruction,
		},
	})
	require.Equal(t, http.StatusOK, rec2.Code, "body: %s", rec2.Body.String())
	var groupResp2 struct {
		Results []GroupMessageRecipientResult `json:"results"`
	}
	require.NoError(t, json.Unmarshal(rec2.Body.Bytes(), &groupResp2))
	byRecip2 := map[string]GroupMessageRecipientResult{}
	for _, r := range groupResp2.Results {
		byRecip2[r.Recipient] = r
	}
	require.Len(t, groupResp2.Results, 2)
	assert.Equal(t, "delivered", byRecip2["agent:"+runningAgent.Slug].Status)
	assert.Equal(t, "failed", byRecip2["agent:"+suspAgent.Slug].Status)
	assert.Contains(t, byRecip2["agent:"+suspAgent.Slug].Error, "message queue is full")

	// Resume suspended member and redrive -> delivers first group message.
	_, err = s.SetAgentRunID(ctx, suspAgent.ID, "run-grp-2", nil)
	require.NoError(t, err)
	require.NoError(t, s.UpdateAgentStatus(ctx, suspAgent.ID, store.AgentStatusUpdate{
		Phase:    string(state.PhaseRunning),
		Activity: string(state.ActivityIdle),
	}))
	resumed, err := s.GetAgent(ctx, suspAgent.ID)
	require.NoError(t, err)
	srv.rebindSuspendedHeldMessages(ctx, resumed, "run-grp-1")
	srv.redriveAgentHeldMessagesOnce(ctx, suspAgent.ID)

	calls := disp.getCalls()
	require.Len(t, calls, 3)
	assert.Equal(t, runningAgent.ID, calls[1].Agent.ID)
	assert.Equal(t, suspAgent.ID, calls[2].Agent.ID)
	assert.Equal(t, "hello group", calls[2].Message)
}

func TestSuspendedMessageQueue_UserHTTPMentionQueuesSuspendedTargetAndRedrivesOnResume(t *testing.T) {
	srv, s, runningAgent := createWakeTestFixtures(t, string(state.PhaseRunning))
	ctx := context.Background()

	suspAgent := &store.Agent{
		ID:              tid("http-mention-susp"),
		Slug:            "http-mention-susp",
		Name:            "HTTP Mention Susp",
		ProjectID:       runningAgent.ProjectID,
		RuntimeBrokerID: runningAgent.RuntimeBrokerID,
		Phase:           string(state.PhaseSuspended),
		SuspendReason:   string(state.SuspendReasonUser),
		OwnerID:         DevUserID,
		CreatedBy:       DevUserID,
	}
	require.NoError(t, s.CreateAgent(ctx, suspAgent))
	_, err := s.SetAgentRunID(ctx, suspAgent.ID, "run-hmen-1", nil)
	require.NoError(t, err)

	disp := &wakeRecordingDispatcher{}
	srv.SetDispatcher(disp)

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+runningAgent.ID+"/message", map[string]any{
		"message":  "ping @" + suspAgent.Slug + " for review",
		"mentions": []string{suspAgent.Slug},
	})
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

	var resp MessageDeliveryResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.Len(t, resp.MentionResults, 1)
	assert.Equal(t, suspAgent.Slug, resp.MentionResults[0].Slug)
	assert.Equal(t, "held", resp.MentionResults[0].Status)

	// Only runningAgent got a live dispatch; suspended mention was queued.
	require.Len(t, disp.getCalls(), 1)
	assert.Equal(t, runningAgent.ID, disp.getCalls()[0].Agent.ID)

	// Resume suspended mention target and redrive.
	_, err = s.SetAgentRunID(ctx, suspAgent.ID, "run-hmen-2", nil)
	require.NoError(t, err)
	require.NoError(t, s.UpdateAgentStatus(ctx, suspAgent.ID, store.AgentStatusUpdate{
		Phase:    string(state.PhaseRunning),
		Activity: string(state.ActivityIdle),
	}))
	resumed, err := s.GetAgent(ctx, suspAgent.ID)
	require.NoError(t, err)
	srv.rebindSuspendedHeldMessages(ctx, resumed, "run-hmen-1")
	srv.redriveAgentHeldMessagesOnce(ctx, suspAgent.ID)

	calls := disp.getCalls()
	require.Len(t, calls, 2)
	assert.Equal(t, suspAgent.ID, calls[1].Agent.ID)
}

func TestSuspendedMessageQueue_WebChatSecondaryMentionQueuesSuspendedTargetAndRedrivesOnResume(t *testing.T) {
	srv, s, wcs, proj, db := setupSendTest(t)
	ctx := t.Context()

	disp := &wakeRecordingDispatcher{}
	srv.SetDispatcher(disp)

	primary := &store.Agent{
		ID:              tid("chat-primary-run"),
		ProjectID:       proj.ID,
		Name:            "Primary",
		Slug:            "chat-primary-run",
		RuntimeBrokerID: "broker-1",
		Phase:           string(state.PhaseRunning),
		Activity:        string(state.ActivityIdle),
		OwnerID:         DevUserID,
		CreatedBy:       DevUserID,
	}
	secondary := &store.Agent{
		ID:              tid("chat-secondary-susp"),
		ProjectID:       proj.ID,
		Name:            "Secondary",
		Slug:            "chat-secondary-susp",
		RuntimeBrokerID: "broker-1",
		Phase:           string(state.PhaseSuspended),
		SuspendReason:   string(state.SuspendReasonUser),
		OwnerID:         DevUserID,
		CreatedBy:       DevUserID,
	}
	for _, a := range []*store.Agent{primary, secondary} {
		require.NoError(t, s.CreateAgent(ctx, a))
	}
	_, err := s.SetAgentRunID(ctx, secondary.ID, "run-wsec-1", nil)
	require.NoError(t, err)

	topicID := tid("chat-secondary-susp-topic")
	require.NoError(t, wcs.CreateTopic(ctx, WebChatTopic{
		ID:           topicID,
		ProjectID:    proj.ID,
		Name:         "chat-secondary-susp-thread",
		CreatedBy:    "dev",
		CreatedAt:    time.Now().UTC(),
		DefaultAgent: primary.Slug,
	}))
	setTopicConversationID(t, db, s, topicID, proj.ID)

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/chat/conversations/"+topicID+"/messages", map[string]string{
		"content": "hello @" + secondary.Slug + " please check when you resume",
	})
	require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())

	var resp struct {
		Mentions []messages.MentionResult `json:"mentions"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	var found *messages.MentionResult
	for i := range resp.Mentions {
		if resp.Mentions[i].Slug == secondary.Slug {
			found = &resp.Mentions[i]
			break
		}
	}
	require.NotNil(t, found, "expected mention result for %s: %+v", secondary.Slug, resp.Mentions)
	assert.Equal(t, "held", found.Status)

	// Only primary received a live dispatch.
	require.Len(t, disp.getCalls(), 1)
	assert.Equal(t, primary.ID, disp.getCalls()[0].Agent.ID)

	// Resume secondary and redrive.
	_, err = s.SetAgentRunID(ctx, secondary.ID, "run-wsec-2", nil)
	require.NoError(t, err)
	require.NoError(t, s.UpdateAgentStatus(ctx, secondary.ID, store.AgentStatusUpdate{
		Phase:    string(state.PhaseRunning),
		Activity: string(state.ActivityIdle),
	}))
	resumed, err := s.GetAgent(ctx, secondary.ID)
	require.NoError(t, err)
	srv.rebindSuspendedHeldMessages(ctx, resumed, "run-wsec-1")
	srv.redriveAgentHeldMessagesOnce(ctx, secondary.ID)

	calls := disp.getCalls()
	require.Len(t, calls, 2)
	assert.Equal(t, secondary.ID, calls[1].Agent.ID)
}

func TestMessageQueueBounds_ReadyHoldCap409AndAgeLimit409(t *testing.T) {
	srv, s, agent := createWakeTestFixtures(t, string(state.PhaseStarting))
	ctx := context.Background()

	_, err := s.SetAgentRunID(ctx, agent.ID, "run-start-1", nil)
	require.NoError(t, err)

	disp := &wakeRecordingDispatcher{}
	srv.SetDispatcher(disp)

	// Override per-agent cap to 2 to verify 409 on hold_kind=ready.
	rt := srv.holdRuntime()
	rt.mu.Lock()
	rt.maxHeldOverride = 2
	rt.mu.Unlock()

	for i := 1; i <= 2; i++ {
		rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/message", map[string]any{
			"message": fmt.Sprintf("starting msg %d", i),
		})
		require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
		var resp MessageDeliveryResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.True(t, resp.Held)
	}

	// 3rd message to starting agent returns 409 agent_message_queue_full (count_limit),
	// without falling through to broker dispatch.
	rec3 := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/message", map[string]any{
		"message": "starting overflow",
	})
	require.Equal(t, http.StatusConflict, rec3.Code, "body: %s", rec3.Body.String())
	assert.Contains(t, rec3.Body.String(), ErrCodeAgentMessageQueueFull)
	assert.Contains(t, rec3.Body.String(), `"reason":"count_limit"`)
	assert.Contains(t, rec3.Body.String(), `"maxQueuedMessages":2`)
	assert.Empty(t, disp.getCalls(), "overflow must not dispatch out of order to broker")

	// Verify agentMessageQueueFullError formats age_limit error cleanly.
	ageErr := srv.agentMessageQueueFullError(agent, store.ErrMessageHoldAgeExceeded)
	assert.Equal(t, http.StatusConflict, ageErr.HTTPStatus)
	assert.Equal(t, ErrCodeAgentMessageQueueFull, ageErr.Code)
	assert.Contains(t, ageErr.Message, "restarting or not yet ready")
	assert.Contains(t, ageErr.Message, "10m age limit")
	assert.Equal(t, "age_limit", ageErr.Details["reason"])
	assert.Equal(t, 600, ageErr.Details["maxBufferAgeSeconds"])
}
