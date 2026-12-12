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
	"net/http"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStartingMessageHold_UserDMHeldAcrossStartupPhasesAndRedrivenWhenReady(t *testing.T) {
	for _, phase := range []state.Phase{state.PhaseProvisioning, state.PhaseCloning, state.PhaseStarting} {
		t.Run(string(phase), func(t *testing.T) {
			srv, s, agent := createWakeTestFixtures(t, string(phase))
			ctx := context.Background()

			_, err := s.SetAgentRunID(ctx, agent.ID, "run-start-"+string(phase), nil)
			require.NoError(t, err)

			disp := &wakeRecordingDispatcher{}
			srv.SetDispatcher(disp)

			rec1 := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/message", map[string]any{
				"message": "first while " + string(phase),
			})
			require.Equal(t, http.StatusOK, rec1.Code, "body: %s", rec1.Body.String())
			var resp1 MessageDeliveryResponse
			require.NoError(t, json.Unmarshal(rec1.Body.Bytes(), &resp1))
			assert.True(t, resp1.Held, "message 1 must be held")
			require.NotEmpty(t, resp1.MessageID)

			rec2 := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/message", map[string]any{
				"message": "second while " + string(phase),
			})
			require.Equal(t, http.StatusOK, rec2.Code, "body: %s", rec2.Body.String())
			var resp2 MessageDeliveryResponse
			require.NoError(t, json.Unmarshal(rec2.Body.Bytes(), &resp2))
			assert.True(t, resp2.Held, "message 2 must be held")
			require.NotEmpty(t, resp2.MessageID)

			// Nothing dispatched while starting.
			assert.Empty(t, disp.getCalls())

			m1, err := s.GetMessage(ctx, resp1.MessageID)
			require.NoError(t, err)
			assert.Equal(t, store.MessageDispatchAwaitingSession, m1.DispatchState)
			assert.Equal(t, store.MessageHoldKindReady, m1.HoldKind)

			// Transition through starting -> running/idle and redrive.
			require.NoError(t, s.UpdateAgentStatus(ctx, agent.ID, store.AgentStatusUpdate{
				Phase:    string(state.PhaseRunning),
				Activity: string(state.ActivityIdle),
			}))
			srv.redriveAgentHeldMessagesOnce(ctx, agent.ID)

			calls := disp.getCalls()
			require.Len(t, calls, 2)
			assert.Equal(t, "first while "+string(phase), calls[0].Message)
			assert.Equal(t, "second while "+string(phase), calls[1].Message)

			m1After, err := s.GetMessage(ctx, resp1.MessageID)
			require.NoError(t, err)
			assert.Equal(t, store.MessageDispatchDispatched, m1After.DispatchState)
			m2After, err := s.GetMessage(ctx, resp2.MessageID)
			require.NoError(t, err)
			assert.Equal(t, store.MessageDispatchDispatched, m2After.DispatchState)
		})
	}
}

func TestStartingMessageHold_ProvisioningWithEmptyRunIDRebindsOnInitialRunAndDelivers(t *testing.T) {
	srv, s, agent := createWakeTestFixtures(t, string(state.PhaseProvisioning))
	ctx := context.Background()

	// Confirm the newly provisioned agent has no RunID yet.
	fresh, err := s.GetAgent(ctx, agent.ID)
	require.NoError(t, err)
	require.Empty(t, fresh.RunID)

	disp := &wakeRecordingDispatcher{}
	srv.SetDispatcher(disp)

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/message", map[string]any{
		"message": "early dm before initial run id",
	})
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
	var resp MessageDeliveryResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.True(t, resp.Held)
	require.NotEmpty(t, resp.MessageID)
	assert.Empty(t, disp.getCalls())

	heldRow, err := s.GetMessage(ctx, resp.MessageID)
	require.NoError(t, err)
	assert.Equal(t, store.MessageDispatchAwaitingSession, heldRow.DispatchState)
	assert.Equal(t, store.MessageHoldKindReady, heldRow.HoldKind)
	assert.Empty(t, heldRow.HoldLaunchID)

	// Mint the initial RunID and bind held messages (as beginRun / startAgentCore does).
	_, err = s.SetAgentRunID(ctx, agent.ID, "run-initial-1", nil)
	require.NoError(t, err)
	rebound, err := s.RebindHeldMessagesLaunch(ctx, agent.ID, "", "run-initial-1")
	require.NoError(t, err)
	assert.Equal(t, 1, rebound)

	// Agent becomes ready -> redrive delivers.
	require.NoError(t, s.UpdateAgentStatus(ctx, agent.ID, store.AgentStatusUpdate{
		Phase:    string(state.PhaseRunning),
		Activity: string(state.ActivityIdle),
	}))
	srv.redriveAgentHeldMessagesOnce(ctx, agent.ID)

	calls := disp.getCalls()
	require.Len(t, calls, 1)
	assert.Equal(t, "early dm before initial run id", calls[0].Message)
	delivered, err := s.GetMessage(ctx, resp.MessageID)
	require.NoError(t, err)
	assert.Equal(t, store.MessageDispatchDispatched, delivered.DispatchState)
}

func TestStartingMessageHold_PeerDMHeldWhileStartingAndDeliveredWhenReady(t *testing.T) {
	srv, s, peer, target := createWakeDMFixtures(t, string(state.PhaseStarting))
	ctx := context.Background()

	_, err := s.SetAgentRunID(ctx, target.ID, "run-peer-starting-1", nil)
	require.NoError(t, err)

	disp := &wakeRecordingDispatcher{}
	srv.SetDispatcher(disp)

	peerIdent := &storedAgentIdentity{agent: peer}
	freshTarget, err := s.GetAgent(ctx, target.ID)
	require.NoError(t, err)

	res, dmErr := srv.ExecuteAgentDM(ctx, &AgentDMInput{
		SenderAgent:    peer,
		SenderIdentity: peerIdent,
		TargetAgent:    freshTarget,
		ProjectID:      target.ProjectID,
		Msg:            "hello peer while starting",
		Type:           messages.TypeInstruction,
	})
	require.Nil(t, dmErr)
	require.NotNil(t, res)
	assert.True(t, res.Held)
	assert.Equal(t, store.MessageHoldKindReady, res.HoldKind)
	assert.Empty(t, disp.getCalls())

	// Transition target to running/idle and redrive.
	require.NoError(t, s.UpdateAgentStatus(ctx, target.ID, store.AgentStatusUpdate{
		Phase:    string(state.PhaseRunning),
		Activity: string(state.ActivityIdle),
	}))
	srv.redriveAgentHeldMessagesOnce(ctx, target.ID)

	calls := disp.getCalls()
	require.Len(t, calls, 1)
	assert.Equal(t, "hello peer while starting", calls[0].Message)
	gotMsg, err := s.GetMessage(ctx, res.MessageID)
	require.NoError(t, err)
	assert.Equal(t, store.MessageDispatchDispatched, gotMsg.DispatchState)
}

func TestStartingMessageHold_NonStartingRestingPhasesStillRefused409(t *testing.T) {
	for _, phase := range []state.Phase{
		state.PhaseCreated,
		state.PhaseStopping,
		state.PhaseStopped,
		state.PhaseError,
		state.PhaseHalted,
	} {
		t.Run("user_dm_"+string(phase), func(t *testing.T) {
			srv, _, agent := createWakeTestFixtures(t, string(phase))
			disp := &wakeRecordingDispatcher{}
			srv.SetDispatcher(disp)

			rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/message", map[string]any{
				"message": "should not hold",
			})
			require.Equal(t, http.StatusConflict, rec.Code, "phase=%s body=%s", phase, rec.Body.String())
			assert.Contains(t, rec.Body.String(), ErrCodeAgentNotRunning)
			assert.Empty(t, disp.getCalls())
		})

		t.Run("peer_dm_"+string(phase), func(t *testing.T) {
			srv, s, peer, target := createWakeDMFixtures(t, string(phase))
			disp := &wakeRecordingDispatcher{}
			srv.SetDispatcher(disp)

			freshTarget, err := s.GetAgent(context.Background(), target.ID)
			require.NoError(t, err)
			_, dmErr := srv.ExecuteAgentDM(context.Background(), &AgentDMInput{
				SenderAgent:    peer,
				SenderIdentity: &storedAgentIdentity{agent: peer},
				TargetAgent:    freshTarget,
				ProjectID:      target.ProjectID,
				Msg:            "should not hold",
				Type:           messages.TypeInstruction,
			})
			require.NotNil(t, dmErr)
			assert.Equal(t, http.StatusConflict, dmErr.HTTPStatus)
			assert.Equal(t, ErrCodeAgentNotRunning, dmErr.Code)
			assert.Empty(t, disp.getCalls())
		})
	}
}

func TestStartingMessageHold_ErrorRowWithProvisioningResumeMemoryNotHeld(t *testing.T) {
	srv, s, peer, target := createWakeDMFixtures(t, string(state.PhaseError))
	ctx := context.Background()

	// Seed a failed async start that remembers provisioning as its resting phase.
	target.Phase = string(state.PhaseError)
	target.LaunchResumePhase = string(state.PhaseProvisioning)
	require.NoError(t, s.UpdateAgent(ctx, target))

	disp := &wakeRecordingDispatcher{}
	srv.SetDispatcher(disp)

	freshTarget, err := s.GetAgent(ctx, target.ID)
	require.NoError(t, err)
	assert.False(t, canQueueForStartingAgent(ctx, srv, freshTarget), "error phase must not queue as starting")

	_, dmErr := srv.ExecuteAgentDM(ctx, &AgentDMInput{
		SenderAgent:    peer,
		SenderIdentity: &storedAgentIdentity{agent: peer},
		TargetAgent:    freshTarget,
		ProjectID:      target.ProjectID,
		Msg:            "should not hold",
		Type:           messages.TypeInstruction,
	})
	require.NotNil(t, dmErr)
	assert.Equal(t, http.StatusConflict, dmErr.HTTPStatus)
	assert.Empty(t, disp.getCalls())
}

func TestStartingMessageHold_GovernanceHeldStartingAgentStillRefused(t *testing.T) {
	srv, s, agent := createWakeTestFixtures(t, string(state.PhaseStarting))
	ctx := context.Background()

	_, err := s.SetAgentRunID(ctx, agent.ID, "run-gov-start-1", nil)
	require.NoError(t, err)
	_, err = s.CreateAgentHolds(ctx, []*store.AgentHold{{
		AgentID:           agent.ID,
		ProjectID:         agent.ProjectID,
		Cause:             store.AgentHoldCauseOwnerAccessEnded,
		RootPrincipalType: store.AgentHoldRootUser,
		RootPrincipalID:   api.NewUUID(),
		Trigger:           store.MembershipLossTriggerMemberRemove,
		ActorKind:         "system",
		ActorID:           "hub",
		CorrelationID:     "test-gov-start",
	}})
	require.NoError(t, err)

	disp := &wakeRecordingDispatcher{}
	srv.SetDispatcher(disp)

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/message", map[string]any{
		"message": "blocked by governance hold",
	})
	require.Equal(t, http.StatusConflict, rec.Code, "body: %s", rec.Body.String())
	assert.Empty(t, disp.getCalls())
}

func TestStartingMessageHold_ProvisioningWithoutBrokerOrDispatcherStillHolds(t *testing.T) {
	srv, s, agent := createWakeTestFixtures(t, string(state.PhaseProvisioning))
	ctx := context.Background()

	// Clear RuntimeBrokerID and leave dispatcher nil to simulate early provisioning
	// before broker assignment or dispatcher wiring.
	agent.RuntimeBrokerID = ""
	require.NoError(t, s.UpdateAgent(ctx, agent))
	srv.SetDispatcher(nil)

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/message", map[string]any{
		"message": "dm before broker assignment",
	})
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
	var resp MessageDeliveryResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.True(t, resp.Held, "message to provisioning agent without broker must be held")
	require.NotEmpty(t, resp.MessageID)

	stored, err := s.GetMessage(ctx, resp.MessageID)
	require.NoError(t, err)
	assert.Equal(t, store.MessageDispatchAwaitingSession, stored.DispatchState)
	assert.Equal(t, store.MessageHoldKindReady, stored.HoldKind)
}

type startingWindowHookDispatcher struct {
	wakeRecordingDispatcher
	onStart func(ctx context.Context, agent *store.Agent) error
}

func (d *startingWindowHookDispatcher) DispatchAgentStart(ctx context.Context, agent *store.Agent, prompt string, cont bool) error {
	if d.onStart != nil {
		if err := d.onStart(ctx, agent); err != nil {
			return err
		}
	}
	return d.wakeRecordingDispatcher.DispatchAgentStart(ctx, agent, prompt, cont)
}

func TestStartingMessageHold_PreBeginRunStoppedResumeAndErrorRetryRebindsAndDelivers(t *testing.T) {
	cases := []struct {
		name              string
		initialPhase      state.Phase
		launchResumePhase string
		resume            bool
		oldRunID          string
		newRunID          string
	}{
		{
			name:         "stopped_resume",
			initialPhase: state.PhaseStopped,
			resume:       true,
			oldRunID:     "run-stopped-old-1",
			newRunID:     "run-stopped-new-2",
		},
		{
			name:              "error_provisioning_retry",
			initialPhase:      state.PhaseError,
			launchResumePhase: string(state.PhaseProvisioning),
			resume:            false,
			oldRunID:          "run-failed-prov-1",
			newRunID:          "run-retry-prov-2",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, s, agent := createWakeTestFixtures(t, string(tc.initialPhase))
			ctx := context.Background()

			if tc.launchResumePhase != "" {
				agent.LaunchResumePhase = tc.launchResumePhase
				require.NoError(t, s.UpdateAgent(ctx, agent))
			}
			_, err := s.SetAgentRunID(ctx, agent.ID, tc.oldRunID, nil)
			require.NoError(t, err)
			fresh, err := s.GetAgent(ctx, agent.ID)
			require.NoError(t, err)

			var heldMsgID string
			disp := &startingWindowHookDispatcher{
				onStart: func(dctx context.Context, a *store.Agent) error {
					// At this point beginStartDispatch has written PhaseStarting,
					// while RunID is still tc.oldRunID (pre-beginRun window).
					mid, gerr := s.GetAgent(dctx, a.ID)
					require.NoError(t, gerr)
					require.Equal(t, string(state.PhaseStarting), mid.Phase)
					require.Equal(t, tc.oldRunID, mid.RunID)

					rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+a.ID+"/message", map[string]any{
						"message": "pre-beginRun dm " + tc.name,
					})
					require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
					var resp MessageDeliveryResponse
					require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
					require.True(t, resp.Held)
					heldMsgID = resp.MessageID

					// Row is stamped with the pre-beginRun old RunID.
					rowBefore, gerr := s.GetMessage(dctx, heldMsgID)
					require.NoError(t, gerr)
					require.Equal(t, tc.oldRunID, rowBefore.HoldLaunchID)

					// Now mint the new RunID (as beginRun does).
					_, serr := s.SetAgentRunID(dctx, a.ID, tc.newRunID, nil)
					require.NoError(t, serr)
					a.RunID = tc.newRunID
					return nil
				},
			}
			srv.SetDispatcher(disp)

			err = srv.startAgentCore(ctx, fresh, StartOpts{
				Kind:   store.StartClaimUser,
				Resume: tc.resume,
			})
			require.NoError(t, err)
			require.NotEmpty(t, heldMsgID)

			// Rebound to newRunID by startAgentCore.
			rowAfterStart, err := s.GetMessage(ctx, heldMsgID)
			require.NoError(t, err)
			assert.Equal(t, tc.newRunID, rowAfterStart.HoldLaunchID)

			// Agent becomes ready -> redrive delivers.
			require.NoError(t, s.UpdateAgentStatus(ctx, agent.ID, store.AgentStatusUpdate{
				Phase:    string(state.PhaseRunning),
				Activity: string(state.ActivityIdle),
			}))
			srv.redriveAgentHeldMessagesOnce(ctx, agent.ID)

			calls := disp.getCalls()
			require.Len(t, calls, 1)
			assert.Equal(t, "pre-beginRun dm "+tc.name, calls[0].Message)
			delivered, err := s.GetMessage(ctx, heldMsgID)
			require.NoError(t, err)
			assert.Equal(t, store.MessageDispatchDispatched, delivered.DispatchState)
		})
	}
}

func TestStartingMessageHold_RestartRebindsStartingWindowOnlyNotPreExistingOldRun(t *testing.T) {
	srv, s, agent := createWakeTestFixtures(t, string(state.PhaseRunning))
	ctx := context.Background()

	oldRunID := "run-restart-old-1"
	newRunID := "run-restart-new-2"
	_, err := s.SetAgentRunID(ctx, agent.ID, oldRunID, nil)
	require.NoError(t, err)

	// Seed a pre-existing old-run ready-hold message created strictly before restart.
	oldCreatedAt := time.Now().UTC().Add(-2 * time.Second)
	oldMsg := &store.Message{
		ID:            api.NewUUID(),
		ProjectID:     agent.ProjectID,
		AgentID:       agent.ID,
		Sender:        "user:dev@localhost",
		SenderID:      "be67fbc9-c869-5d43-b15d-c28ca3e8d355",
		Recipient:     "agent:" + agent.Slug,
		RecipientID:   agent.ID,
		Msg:           "old run held message",
		Type:          messages.TypeInstruction,
		DispatchState: store.MessageDispatchPending,
		CreatedAt:     oldCreatedAt,
	}
	require.NoError(t, s.CreateMessage(ctx, oldMsg))
	heldOld, err := s.HoldMessageAwaitingSession(ctx, store.HoldMessageParams{
		MessageID: oldMsg.ID,
		AgentID:   agent.ID,
		HoldTTL:   5 * time.Minute,
		MaxHeld:   100,
		HoldKind:  store.MessageHoldKindReady,
	})
	require.NoError(t, err)
	require.True(t, heldOld)

	// Simulate post-stop-leg state entering restart's start leg.
	require.NoError(t, s.UpdateAgentStatus(ctx, agent.ID, store.AgentStatusUpdate{
		Phase: string(state.PhaseStopped),
	}))
	fresh, err := s.GetAgent(ctx, agent.ID)
	require.NoError(t, err)

	var duringStartMsgID string
	disp := &startingWindowHookDispatcher{
		onStart: func(dctx context.Context, a *store.Agent) error {
			rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+a.ID+"/message", map[string]any{
				"message": "new dm during restart start leg",
			})
			require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
			var resp MessageDeliveryResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
			require.True(t, resp.Held)
			duringStartMsgID = resp.MessageID

			_, serr := s.SetAgentRunID(dctx, a.ID, newRunID, nil)
			require.NoError(t, serr)
			a.RunID = newRunID
			return nil
		},
	}
	srv.SetDispatcher(disp)

	err = srv.startAgentCore(ctx, fresh, StartOpts{
		Kind:          store.StartClaimRestart,
		NewGeneration: true,
	})
	require.NoError(t, err)
	require.NotEmpty(t, duringStartMsgID)

	// Pre-existing old-run message must keep oldRunID; starting-window DM must be rebound to newRunID.
	oldAfterStart, err := s.GetMessage(ctx, oldMsg.ID)
	require.NoError(t, err)
	assert.Equal(t, oldRunID, oldAfterStart.HoldLaunchID, "restart must not rebind pre-existing old-run held messages")

	newAfterStart, err := s.GetMessage(ctx, duringStartMsgID)
	require.NoError(t, err)
	assert.Equal(t, newRunID, newAfterStart.HoldLaunchID, "DM sent during restart starting window must be rebound")

	// Transition to running/idle and redrive.
	require.NoError(t, s.UpdateAgentStatus(ctx, agent.ID, store.AgentStatusUpdate{
		Phase:    string(state.PhaseRunning),
		Activity: string(state.ActivityIdle),
	}))
	srv.redriveAgentHeldMessagesOnce(ctx, agent.ID)

	oldFinal, err := s.GetMessage(ctx, oldMsg.ID)
	require.NoError(t, err)
	assert.Equal(t, store.MessageDispatchFailed, oldFinal.DispatchState)

	newFinal, err := s.GetMessage(ctx, duringStartMsgID)
	require.NoError(t, err)
	assert.Equal(t, store.MessageDispatchDispatched, newFinal.DispatchState)

	calls := disp.getCalls()
	require.Len(t, calls, 1)
	assert.Equal(t, "new dm during restart start leg", calls[0].Message)
}

func TestStartingMessageHold_GroupSendHoldsStartingMemberAndRedrivesWhenReady(t *testing.T) {
	srv, s, runningAgent := createWakeTestFixtures(t, string(state.PhaseRunning))
	ctx := context.Background()

	startingAgent := &store.Agent{
		ID:              api.NewUUID(),
		Slug:            "group-starting-member",
		Name:            "Group Starting Member",
		ProjectID:       runningAgent.ProjectID,
		RuntimeBrokerID: runningAgent.RuntimeBrokerID,
		Phase:           string(state.PhaseStarting),
	}
	require.NoError(t, s.CreateAgent(ctx, startingAgent))
	_, err := s.SetAgentRunID(ctx, startingAgent.ID, "run-grp-start-1", nil)
	require.NoError(t, err)

	disp := &wakeRecordingDispatcher{}
	srv.SetDispatcher(disp)

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+runningAgent.ID+"/message", map[string]any{
		"structured_message": map[string]any{
			"recipient": "group[agent:" + runningAgent.Slug + ",agent:" + startingAgent.Slug + "]",
			"msg":       "hello group starting",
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
	assert.Equal(t, "held", byRecip["agent:"+startingAgent.Slug].Status)

	// Only runningAgent received a live dispatch so far.
	require.Len(t, disp.getCalls(), 1)
	assert.Equal(t, runningAgent.ID, disp.getCalls()[0].Agent.ID)

	// Starting member becomes ready -> redrive delivers group message.
	require.NoError(t, s.UpdateAgentStatus(ctx, startingAgent.ID, store.AgentStatusUpdate{
		Phase:    string(state.PhaseRunning),
		Activity: string(state.ActivityIdle),
	}))
	srv.redriveAgentHeldMessagesOnce(ctx, startingAgent.ID)

	calls := disp.getCalls()
	require.Len(t, calls, 2)
	assert.Equal(t, startingAgent.ID, calls[1].Agent.ID)
	assert.Equal(t, "hello group starting", calls[1].Message)
}
