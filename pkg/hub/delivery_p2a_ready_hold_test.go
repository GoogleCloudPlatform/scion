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
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHeartbeatPrecedence_StaleActivityWithoutInitRunIDDoesNotPromote(t *testing.T) {
	// Pure precedence rule matrix.
	assert.False(t, heartbeatMayApplyActivity("", string(state.ActivityIdle), ""))
	assert.False(t, heartbeatMayApplyActivity("", string(state.ActivityWorking), ""))
	assert.False(t, heartbeatMayApplyActivity(string(state.ActivityInitializing), string(state.ActivityIdle), ""))
	assert.False(t, heartbeatMayApplyActivity(string(state.ActivityInitializing), string(state.ActivityWorking), ""))
	assert.True(t, heartbeatMayApplyActivity("", string(state.ActivityInitializing), ""))
	assert.True(t, heartbeatMayApplyActivity("", string(state.ActivityIdle), "nonce-1"))
	assert.True(t, heartbeatMayApplyActivity(string(state.ActivityInitializing), string(state.ActivityIdle), "nonce-1"))
	assert.True(t, heartbeatMayApplyActivity(string(state.ActivityWorking), string(state.ActivityIdle), ""))

	// End-to-end broker heartbeat handler verification (repro 1).
	srv, s, agent := createWakeTestFixtures(t, string(state.PhaseRunning))
	ctx := context.Background()
	require.NoError(t, s.UpdateAgentStatus(ctx, agent.ID, store.AgentStatusUpdate{
		Phase:    string(state.PhaseRunning),
		Activity: string(state.ActivityInitializing),
	}))

	postHB := func(activity, initRunID string) {
		t.Helper()
		body := map[string]any{
			"status": "online",
			"projects": []map[string]any{{
				"projectId":  agent.ProjectID,
				"agentCount": 1,
				"agents": []map[string]any{{
					"slug":      agent.Slug,
					"agentId":   agent.ID,
					"phase":     string(state.PhaseRunning),
					"activity":  activity,
					"initRunId": initRunID,
				}},
			}},
		}
		rec := doRequest(t, srv, http.MethodPost, "/api/v1/runtime-brokers/"+agent.RuntimeBrokerID+"/heartbeat", body)
		require.Equal(t, http.StatusOK, rec.Code, "heartbeat body: %s", rec.Body.String())
	}

	// Stale pre-suspend idle without InitRunID must NOT promote out of initializing.
	postHB(string(state.ActivityIdle), "")
	got, err := s.GetAgent(ctx, agent.ID)
	require.NoError(t, err)
	assert.Equal(t, string(state.ActivityInitializing), got.Activity)

	// Fresh idle with InitRunID promotes out of initializing.
	postHB(string(state.ActivityIdle), "nonce-fresh-1")
	got, err = s.GetAgent(ctx, agent.ID)
	require.NoError(t, err)
	assert.Equal(t, string(state.ActivityIdle), got.Activity)
}

func TestWakeTimeout_HoldsKindReadyAndRedrivesOnReady(t *testing.T) {
	origTimeout := wakeReadyTimeout
	wakeReadyTimeout = 1200 * time.Millisecond
	t.Cleanup(func() { wakeReadyTimeout = origTimeout })

	for _, trigger := range []string{"A1_status_report", "A2_heartbeat_with_init_run_id"} {
		t.Run(trigger, func(t *testing.T) {
			srv, s, agent := createWakeTestFixtures(t, string(state.PhaseSuspended))
			ctx := context.Background()
			_, err := s.SetAgentRunID(ctx, agent.ID, "run-p2a-"+trigger, nil)
			require.NoError(t, err)
			require.False(t, srv.conduitDeliverEnabled(), "precondition: exec path with conduit_deliver off")

			disp := &wakeRecordingDispatcher{}
			srv.SetDispatcher(disp)

			// Simulate container booting into running/initializing and staying there past wakeReadyTimeout.
			go func() {
				time.Sleep(150 * time.Millisecond)
				_ = s.UpdateAgentStatus(context.Background(), agent.ID, store.AgentStatusUpdate{
					Phase:    string(state.PhaseRunning),
					Activity: string(state.ActivityInitializing),
				})
			}()

			rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/message", map[string]any{
				"message": "wake up and run task",
				"wake":    true,
			})
			require.Equal(t, http.StatusOK, rec.Code, "response: %s", rec.Body.String())

			var resp MessageDeliveryResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
			require.NotEmpty(t, resp.MessageID)
			assert.True(t, resp.Held, "message must be reported as held")
			assert.Empty(t, disp.getCalls(), "held message must not be dispatched into broker buffer before ready")

			msg, err := s.GetMessage(ctx, resp.MessageID)
			require.NoError(t, err)
			assert.Equal(t, store.MessageDispatchAwaitingSession, msg.DispatchState)
			assert.Equal(t, store.MessageHoldKindReady, msg.HoldKind)
			require.NotNil(t, msg.HoldUntil)

			switch trigger {
			case "A1_status_report":
				statusRec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/status", map[string]any{
					"phase":    string(state.PhaseRunning),
					"activity": string(state.ActivityIdle),
					"message":  "Harness ready",
				})
				require.Equal(t, http.StatusOK, statusRec.Code, "status body: %s", statusRec.Body.String())
			case "A2_heartbeat_with_init_run_id":
				// First, a heartbeat WITHOUT InitRunID must not promote or redrive.
				staleHB := map[string]any{
					"status": "online",
					"projects": []map[string]any{{
						"projectId":  agent.ProjectID,
						"agentCount": 1,
						"agents": []map[string]any{{
							"slug":     agent.Slug,
							"agentId":  agent.ID,
							"phase":    string(state.PhaseRunning),
							"activity": string(state.ActivityIdle),
						}},
					}},
				}
				hbRec := doRequest(t, srv, http.MethodPost, "/api/v1/runtime-brokers/"+agent.RuntimeBrokerID+"/heartbeat", staleHB)
				require.Equal(t, http.StatusOK, hbRec.Code)
				time.Sleep(100 * time.Millisecond)
				assert.Empty(t, disp.getCalls(), "heartbeat without InitRunID must not trigger redrive")

				// Now send a heartbeat WITH InitRunID.
				freshHB := map[string]any{
					"status": "online",
					"projects": []map[string]any{{
						"projectId":  agent.ProjectID,
						"agentCount": 1,
						"agents": []map[string]any{{
							"slug":      agent.Slug,
							"agentId":   agent.ID,
							"phase":     string(state.PhaseRunning),
							"activity":  string(state.ActivityIdle),
							"initRunId": "nonce-redrive-1",
						}},
					}},
				}
				hbRec2 := doRequest(t, srv, http.MethodPost, "/api/v1/runtime-brokers/"+agent.RuntimeBrokerID+"/heartbeat", freshHB)
				require.Equal(t, http.StatusOK, hbRec2.Code)
			}

			require.Eventually(t, func() bool {
				return len(disp.getCalls()) == 1
			}, 5*time.Second, 25*time.Millisecond, "held kind=ready message must be redriven once agent becomes ready")

			afterMsg, err := s.GetMessage(ctx, resp.MessageID)
			require.NoError(t, err)
			assert.Equal(t, store.MessageDispatchDispatched, afterMsg.DispatchState)
		})
	}
}

func TestBrokerFailureNotReady_HoldsKindReadyAndRedrives(t *testing.T) {
	srv, s, agent := createWakeTestFixtures(t, string(state.PhaseRunning))
	ctx := context.Background()
	_, err := s.SetAgentRunID(ctx, agent.ID, "run-p2a-not-ready", nil)
	require.NoError(t, err)
	require.NoError(t, s.UpdateAgentStatus(ctx, agent.ID, store.AgentStatusUpdate{
		Phase:    string(state.PhaseRunning),
		Activity: string(state.ActivityInitializing),
	}))
	disp := &wakeRecordingDispatcher{}
	srv.SetDispatcher(disp)

	// Send an ordinary message to the running (but still initializing) agent so
	// it is persisted with an authorized sender and dispatched once.
	sendRec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/message", map[string]any{
		"message": "hello after not_ready",
	})
	require.Equal(t, http.StatusOK, sendRec.Code, "send body: %s", sendRec.Body.String())
	var sendResp MessageDeliveryResponse
	require.NoError(t, json.Unmarshal(sendRec.Body.Bytes(), &sendResp))
	require.NotEmpty(t, sendResp.MessageID)
	require.Len(t, disp.getCalls(), 1)

	outcome := srv.applyBrokerMessageFailureOutcome(ctx, agent.RuntimeBrokerID, messageDeliveryFailure{
		MessageID: sendResp.MessageID,
		AgentID:   agent.ID,
		ProjectID: agent.ProjectID,
		Code:      messageFailureCodeAwaitingSession,
		Reason:    messageFailureReasonNotReady,
	})
	assert.Equal(t, brokerFailureHeld, outcome)

	got, err := s.GetMessage(ctx, sendResp.MessageID)
	require.NoError(t, err)
	assert.Equal(t, store.MessageDispatchAwaitingSession, got.DispatchState)
	assert.Equal(t, store.MessageHoldKindReady, got.HoldKind)

	// Mark ready via A1 status report -> redrives once (2nd total dispatch).
	statusRec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/status", map[string]any{
		"phase":    string(state.PhaseRunning),
		"activity": string(state.ActivityIdle),
	})
	require.Equal(t, http.StatusOK, statusRec.Code)
	require.Eventually(t, func() bool {
		return len(disp.getCalls()) == 2
	}, 5*time.Second, 25*time.Millisecond)
}

func TestReadyHold_ExpiresPastDeadlineWithReadyTimeoutReason(t *testing.T) {
	srv, s, agent := createWakeTestFixtures(t, string(state.PhaseRunning))
	ctx := context.Background()
	require.NoError(t, s.UpdateAgentStatus(ctx, agent.ID, store.AgentStatusUpdate{
		Phase:    string(state.PhaseRunning),
		Activity: string(state.ActivityInitializing),
	}))

	past := time.Now().UTC().Add(-time.Minute)
	msg := &store.Message{
		ID:            tid("msg-ready-expire-1"),
		ProjectID:     agent.ProjectID,
		Sender:        "user:alice",
		SenderID:      tid("user-alice"),
		Recipient:     "agent:" + agent.Slug,
		RecipientID:   agent.ID,
		AgentID:       agent.ID,
		Msg:           "expire me",
		Type:          "instruction",
		DispatchState: store.MessageDispatchAwaitingSession,
		HoldKind:      store.MessageHoldKindReady,
		HoldUntil:     &past,
		CreatedAt:     time.Now().UTC().Add(-6 * time.Minute),
	}
	require.NoError(t, s.CreateMessage(ctx, msg))

	srv.sweepHeldMessages(ctx)

	got, err := s.GetMessage(ctx, msg.ID)
	require.NoError(t, err)
	assert.Equal(t, store.MessageDispatchFailed, got.DispatchState)
	require.NotNil(t, got.DispatchFailureReason)
	assert.Equal(t, holdFailReasonReadyTimeout, *got.DispatchFailureReason)
}

func TestExecPath_SecondSendQueuesBehindReadyHoldFIFO(t *testing.T) {
	origTimeout := wakeReadyTimeout
	wakeReadyTimeout = 1200 * time.Millisecond
	t.Cleanup(func() { wakeReadyTimeout = origTimeout })

	t.Run("fifo_order_preserved_on_redrive", func(t *testing.T) {
		srv, s, agent := createWakeTestFixtures(t, string(state.PhaseSuspended))
		ctx := context.Background()
		_, err := s.SetAgentRunID(ctx, agent.ID, "run-p2a-fifo", nil)
		require.NoError(t, err)
		require.False(t, srv.conduitDeliverEnabled(), "precondition: default exec path with conduit_deliver off")

		disp := &wakeRecordingDispatcher{}
		srv.SetDispatcher(disp)

		go func() {
			time.Sleep(150 * time.Millisecond)
			_ = s.UpdateAgentStatus(context.Background(), agent.ID, store.AgentStatusUpdate{
				Phase:    string(state.PhaseRunning),
				Activity: string(state.ActivityInitializing),
			})
		}()

		// Message 1 wakes the agent and enters hold_kind=ready at wakeReadyTimeout.
		rec1 := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/message", map[string]any{
			"message": "first-msg-wake",
			"wake":    true,
		})
		require.Equal(t, http.StatusOK, rec1.Code, "msg1 body: %s", rec1.Body.String())
		var resp1 MessageDeliveryResponse
		require.NoError(t, json.Unmarshal(rec1.Body.Bytes(), &resp1))
		require.True(t, resp1.Held, "message 1 must be held")
		require.Empty(t, disp.getCalls(), "message 1 must not dispatch before ready")

		// Message 2 arrives while Message 1 is held on the exec path: must queue behind Message 1.
		rec2 := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/message", map[string]any{
			"message": "second-msg-live",
		})
		require.Equal(t, http.StatusOK, rec2.Code, "msg2 body: %s", rec2.Body.String())
		var resp2 MessageDeliveryResponse
		require.NoError(t, json.Unmarshal(rec2.Body.Bytes(), &resp2))
		assert.True(t, resp2.Held, "message 2 must queue behind active ready hold")
		assert.Empty(t, disp.getCalls(), "message 2 must not overtake message 1 before ready")

		msg2, err := s.GetMessage(ctx, resp2.MessageID)
		require.NoError(t, err)
		assert.Equal(t, store.MessageDispatchAwaitingSession, msg2.DispatchState)
		assert.Equal(t, store.MessageHoldKindReady, msg2.HoldKind)

		// Agent reports ready -> redrive delivers Message 1 then Message 2 in FIFO order.
		statusRec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/status", map[string]any{
			"phase":    string(state.PhaseRunning),
			"activity": string(state.ActivityIdle),
		})
		require.Equal(t, http.StatusOK, statusRec.Code)

		require.Eventually(t, func() bool {
			return len(disp.getCalls()) == 2
		}, 5*time.Second, 25*time.Millisecond, "both held messages must be redriven after ready")

		calls := disp.getCalls()
		assert.Equal(t, "first-msg-wake", calls[0].Message)
		assert.Equal(t, "second-msg-live", calls[1].Message)
	})

	t.Run("hold_cap_fallback_dispatches", func(t *testing.T) {
		srv, s, agent := createWakeTestFixtures(t, string(state.PhaseSuspended))
		ctx := context.Background()
		_, err := s.SetAgentRunID(ctx, agent.ID, "run-p2a-cap", nil)
		require.NoError(t, err)
		rt := srv.holdRuntime()
		rt.mu.Lock()
		rt.maxHeldOverride = 1
		rt.mu.Unlock()

		disp := &wakeRecordingDispatcher{}
		srv.SetDispatcher(disp)

		go func() {
			time.Sleep(150 * time.Millisecond)
			_ = s.UpdateAgentStatus(context.Background(), agent.ID, store.AgentStatusUpdate{
				Phase:    string(state.PhaseRunning),
				Activity: string(state.ActivityInitializing),
			})
		}()

		rec1 := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/message", map[string]any{
			"message": "cap-first",
			"wake":    true,
		})
		require.Equal(t, http.StatusOK, rec1.Code)
		var resp1 MessageDeliveryResponse
		require.NoError(t, json.Unmarshal(rec1.Body.Bytes(), &resp1))
		require.True(t, resp1.Held)

		// With cap=1 already full, message 2 falls through to broker dispatch.
		rec2 := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/message", map[string]any{
			"message": "cap-second-overflow",
		})
		require.Equal(t, http.StatusOK, rec2.Code)
		var resp2 MessageDeliveryResponse
		require.NoError(t, json.Unmarshal(rec2.Body.Bytes(), &resp2))
		assert.False(t, resp2.Held)
		calls := disp.getCalls()
		require.Len(t, calls, 1)
		assert.Equal(t, "cap-second-overflow", calls[0].Message)
	})
}

func TestAwaitStartInProgress_StillInitializingWhileStarting(t *testing.T) {
	origTimeout := wakeReadyTimeout
	wakeReadyTimeout = 1200 * time.Millisecond
	t.Cleanup(func() { wakeReadyTimeout = origTimeout })

	srv, s, agent := createWakeTestFixtures(t, string(state.PhaseStarting))
	ctx := context.Background()
	// Leave Phase="starting" with Activity="initializing" (concurrent start's
	// AfterStart has not written Phase="running" yet).
	require.NoError(t, s.UpdateAgentStatus(ctx, agent.ID, store.AgentStatusUpdate{
		Phase:    string(state.PhaseStarting),
		Activity: string(state.ActivityInitializing),
	}))
	fresh, err := s.GetAgent(ctx, agent.ID)
	require.NoError(t, err)

	stillInit, dmErr, awaitErr := srv.wakeOrAwaitStart(ctx, fresh)
	require.Nil(t, dmErr)
	require.NoError(t, awaitErr)
	assert.True(t, stillInit, "concurrent waiter timing out in starting/initializing must report stillInitializing=true")
	assert.Equal(t, string(state.PhaseStarting), fresh.Phase)
	assert.Equal(t, string(state.ActivityInitializing), fresh.Activity)
}

func TestReadyHold_ChatV2PrimaryWakeTimeout_HoldsAndRedrivesOnReady(t *testing.T) {
	origTimeout := wakeReadyTimeout
	wakeReadyTimeout = 1200 * time.Millisecond
	t.Cleanup(func() { wakeReadyTimeout = origTimeout })

	f := chatWakeSetup(t, string(state.PhaseRunning))
	setIdleSuspendExperiment(t, f.srv, true)
	awSuspendFor(t, f.s, f.agent, state.SuspendReasonIdle)
	t.Cleanup(f.srv.waitAutoWakeIdle)
	ctx := context.Background()
	_, err := f.s.SetAgentRunID(ctx, f.agent.ID, "run-chat-v2-ready-hold", nil)
	require.NoError(t, err)

	// Keep the resumed agent in running/initializing past wakeReadyTimeout.
	go func() {
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			a, gerr := f.s.GetAgent(ctx, f.agent.ID)
			if gerr == nil && a.Phase == string(state.PhaseStarting) {
				_ = f.s.UpdateAgentStatus(ctx, f.agent.ID, store.AgentStatusUpdate{
					Phase:    string(state.PhaseRunning),
					Activity: string(state.ActivityInitializing),
				})
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	member := f.memberWithoutLifecycle(t)
	rec := doRequestAsUser(t, f.srv, member, http.MethodPost, f.path(), map[string]any{"content": "hello chat-v2 ready hold"})
	require.Equal(t, http.StatusCreated, rec.Code, "body=%s", rec.Body.String())

	respMap := decodeWakeResp(t, rec)
	assert.Equal(t, store.MessageDispatchAwaitingSession, respMap["dispatchState"])
	assert.NotContains(t, rec.Body.String(), "holdKind", "HoldKind must not be serialized in chat-v2 responses")
	assert.Empty(t, f.disp.getMessageCalls(), "must not dispatch into broker memory while initializing")

	msgID, _ := respMap["id"].(string)
	require.NotEmpty(t, msgID)
	stored, err := f.s.GetMessage(ctx, msgID)
	require.NoError(t, err)
	assert.Equal(t, store.MessageDispatchAwaitingSession, stored.DispatchState)
	assert.Equal(t, store.MessageHoldKindReady, stored.HoldKind)

	// A1 idle report triggers redrive and delivers exactly once.
	a1Rec := doRequest(t, f.srv, http.MethodPost, "/api/v1/agents/"+f.agent.ID+"/status", map[string]any{
		"activity": string(state.ActivityIdle),
	})
	require.Equal(t, http.StatusOK, a1Rec.Code, "body=%s", a1Rec.Body.String())

	require.Eventually(t, func() bool {
		return len(f.disp.getMessageCalls()) == 1
	}, 5*time.Second, 25*time.Millisecond, "chat-v2 ready-held message must be redriven once on A1 idle")
	afterMsg, err := f.s.GetMessage(ctx, msgID)
	require.NoError(t, err)
	assert.Equal(t, store.MessageDispatchDispatched, afterMsg.DispatchState)
}

func TestReadyHold_ScheduledFireWakeTimeout_HoldsAndRedrivesOnReady(t *testing.T) {
	origTimeout := wakeReadyTimeout
	wakeReadyTimeout = 1200 * time.Millisecond
	t.Cleanup(func() { wakeReadyTimeout = origTimeout })

	f := newSchedWake(t, state.PhaseSuspended)
	setIdleSuspendExperiment(t, f.srv, true)
	awSuspendFor(t, f.store, f.target, state.SuspendReasonIdle)
	ctx := context.Background()
	_, err := f.store.SetAgentRunID(ctx, f.target.ID, "run-sched-ready-hold", nil)
	require.NoError(t, err)

	u := f.user(t, "sw-ready-hold", lifecyclePerms...)
	evt := withSessionRevision(f.event(true), u.ID)
	// Persist the scheduled event so held-message redrive revalidation finds it.
	require.NoError(t, f.store.CreateScheduledEvent(ctx, &evt))

	// Report running/initializing on start, but do NOT report idle yet:
	// wakeFireTarget times out with stillInitializing=true.
	go func() {
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			a, gerr := f.store.GetAgent(ctx, f.target.ID)
			if gerr == nil && a.Phase == string(state.PhaseStarting) {
				_ = f.store.UpdateAgentStatus(ctx, f.target.ID, store.AgentStatusUpdate{
					Phase:    string(state.PhaseRunning),
					Activity: string(state.ActivityInitializing),
				})
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	require.NoError(t, f.fire(evt))
	assert.Empty(t, f.disp.getMessageCalls(), "scheduled fire must not dispatch into broker memory while initializing")

	msgs, err := f.store.ListMessages(ctx, store.MessageFilter{RecipientID: f.target.ID}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	require.Len(t, msgs.Items, 1)
	assert.Equal(t, store.MessageDispatchAwaitingSession, msgs.Items[0].DispatchState)
	assert.Equal(t, store.MessageHoldKindReady, msgs.Items[0].HoldKind)
	assert.Equal(t, evt.ID, msgs.Items[0].ScheduledEventID)

	// A1 idle report triggers redrive and delivers exactly once.
	a1Rec := doRequest(t, f.srv, http.MethodPost, "/api/v1/agents/"+f.target.ID+"/status", map[string]any{
		"activity": string(state.ActivityIdle),
	})
	require.Equal(t, http.StatusOK, a1Rec.Code, "body=%s", a1Rec.Body.String())

	require.Eventually(t, func() bool {
		return len(f.disp.getMessageCalls()) == 1
	}, 5*time.Second, 25*time.Millisecond, "scheduled ready-held message must be redriven once on A1 idle")
	afterMsg, err := f.store.GetMessage(ctx, msgs.Items[0].ID)
	require.NoError(t, err)
	assert.Equal(t, store.MessageDispatchDispatched, afterMsg.DispatchState)
}

type syncAutoWakeHookDispatcher struct {
	recordingDispatcher
	mu            sync.Mutex
	failFirst     atomic.Bool
	onFirstFail   func()
	onStart       func()
	postWakeCalls []string
	startCalls    int
}

func (d *syncAutoWakeHookDispatcher) DispatchAgentStart(_ context.Context, _ *store.Agent, _ string, _ bool) error {
	d.mu.Lock()
	d.startCalls++
	d.mu.Unlock()
	if d.onStart != nil {
		d.onStart()
	}
	return nil
}

func (d *syncAutoWakeHookDispatcher) DispatchAgentMessage(_ context.Context, _ *store.Agent, msg string, _ bool, _ *messages.StructuredMessage) error {
	if d.failFirst.CompareAndSwap(true, false) {
		if d.onFirstFail != nil {
			d.onFirstFail()
		}
		return errors.New("container is not running")
	}
	d.mu.Lock()
	d.postWakeCalls = append(d.postWakeCalls, msg)
	d.mu.Unlock()
	return nil
}

func (d *syncAutoWakeHookDispatcher) getPostWakeCalls() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]string, len(d.postWakeCalls))
	copy(out, d.postWakeCalls)
	return out
}

func TestReadyHold_ExecuteAgentDM_SyncAutoWakeHook_HoldsAndRedrivesOnReady(t *testing.T) {
	origTimeout := wakeReadyTimeout
	wakeReadyTimeout = 1200 * time.Millisecond
	t.Cleanup(func() { wakeReadyTimeout = origTimeout })

	srv, s, sender, target := createWakeDMFixtures(t, string(state.PhaseRunning))
	setIdleSuspendExperiment(t, srv, true)
	ctx := context.Background()
	_, err := s.SetAgentRunID(ctx, target.ID, "run-dm-hook-ready-hold", nil)
	require.NoError(t, err)

	disp := &syncAutoWakeHookDispatcher{}
	disp.failFirst.Store(true)
	disp.onFirstFail = func() {
		// Target became idle-suspended right before the first dispatch hit the broker.
		_ = s.UpdateAgentStatus(ctx, target.ID, store.AgentStatusUpdate{
			Phase:         string(state.PhaseSuspended),
			SuspendReason: string(state.SuspendReasonIdle),
			Activity:      "",
		})
	}
	disp.onStart = func() {
		// Resumed container enters running/initializing and stays there past wakeReadyTimeout.
		_ = s.UpdateAgentStatus(ctx, target.ID, store.AgentStatusUpdate{
			Phase:    string(state.PhaseRunning),
			Activity: string(state.ActivityInitializing),
		})
	}
	srv.SetDispatcher(disp)

	res, dmErr := srv.ExecuteAgentDM(ctx, &AgentDMInput{
		SenderAgent:    sender,
		TargetAgent:    target,
		Msg:            "hello via sync auto-wake hook",
		Type:           messages.TypeInstruction,
		ProjectID:      sender.ProjectID,
		SenderIdentity: wakeDMSenderIdentity(sender, ScopeProjectRead, ScopeAgentLifecycle),
	})
	require.Nil(t, dmErr)
	require.NotNil(t, res)
	assert.True(t, res.Held, "sync auto-wake hook timing out in initializing must hold message")
	assert.Empty(t, disp.getPostWakeCalls(), "must not dispatch into broker memory after hook wake timeout")

	stored, err := s.GetMessage(ctx, res.MessageID)
	require.NoError(t, err)
	assert.Equal(t, store.MessageDispatchAwaitingSession, stored.DispatchState)
	assert.Equal(t, store.MessageHoldKindReady, stored.HoldKind)

	// A1 idle report triggers redrive and delivers exactly once.
	a1Rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+target.ID+"/status", map[string]any{
		"activity": string(state.ActivityIdle),
	})
	require.Equal(t, http.StatusOK, a1Rec.Code, "body=%s", a1Rec.Body.String())

	require.Eventually(t, func() bool {
		return len(disp.getPostWakeCalls()) == 1
	}, 5*time.Second, 25*time.Millisecond, "hook-held message must be redriven once on A1 idle")
	afterMsg, err := s.GetMessage(ctx, res.MessageID)
	require.NoError(t, err)
	assert.Equal(t, store.MessageDispatchDispatched, afterMsg.DispatchState)
}

type blockingOrderDispatcher struct {
	recordingDispatcher
	mu             sync.Mutex
	blockFirst     chan struct{}
	firstEntered   chan struct{}
	firstOnce      sync.Once
	deliveredOrder []string
}

func (d *blockingOrderDispatcher) DispatchAgentMessage(_ context.Context, _ *store.Agent, msg string, _ bool, _ *messages.StructuredMessage) error {
	d.firstOnce.Do(func() {
		close(d.firstEntered)
		<-d.blockFirst
	})
	d.mu.Lock()
	d.deliveredOrder = append(d.deliveredOrder, msg)
	d.mu.Unlock()
	return nil
}

func (d *blockingOrderDispatcher) getOrder() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]string, len(d.deliveredOrder))
	copy(out, d.deliveredOrder)
	return out
}

func TestReadyHold_ExecSendDuringReadyDrain_DeliveredNotStranded(t *testing.T) {
	srv, s, agent := createWakeTestFixtures(t, string(state.PhaseRunning))
	ctx := context.Background()
	_, err := s.SetAgentRunID(ctx, agent.ID, "run-exec-drain", nil)
	require.NoError(t, err)
	require.NoError(t, s.UpdateAgentStatus(ctx, agent.ID, store.AgentStatusUpdate{
		Phase:    string(state.PhaseRunning),
		Activity: string(state.ActivityIdle),
	}))

	disp := &blockingOrderDispatcher{
		blockFirst:   make(chan struct{}),
		firstEntered: make(chan struct{}),
	}
	srv.SetDispatcher(disp)

	// Seed a ready-held message m1 (conduit_deliver is OFF by default).
	now := time.Now().UTC()
	m1 := &store.Message{
		ID:            api.NewUUID(),
		ProjectID:     agent.ProjectID,
		Sender:        "user:dev",
		SenderID:      DevUserID,
		Recipient:     "agent:" + agent.Slug,
		RecipientID:   agent.ID,
		AgentID:       agent.ID,
		Msg:           "first",
		Type:          messages.TypeInstruction,
		DispatchState: store.MessageDispatchPending,
		CreatedAt:     now,
	}
	require.NoError(t, s.CreateMessage(ctx, m1))
	held1, err := srv.holdMessageAwaitingReady(ctx, agent, m1.ID, m1)
	require.NoError(t, err)
	require.True(t, held1)

	// Wait until redrive has claimed m1 (held_count == 0, redrive lease active)
	// and entered DispatchAgentMessage for m1.
	select {
	case <-disp.firstEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for redrive to begin dispatching m1")
	}

	// Send live message m2 on the exec path while the drain lease is active.
	m2 := &store.Message{
		ID:            api.NewUUID(),
		ProjectID:     agent.ProjectID,
		Sender:        "user:dev",
		SenderID:      DevUserID,
		Recipient:     "agent:" + agent.Slug,
		RecipientID:   agent.ID,
		AgentID:       agent.ID,
		Msg:           "second",
		Type:          messages.TypeInstruction,
		DispatchState: store.MessageDispatchDispatched,
		CreatedAt:     now.Add(time.Millisecond),
	}
	require.NoError(t, s.CreateMessage(ctx, m2))
	liveDispatched := false
	held2, err := srv.holdOrDispatch(ctx, agent, m2.ID, m2, func() error {
		liveDispatched = true
		return nil
	})
	require.NoError(t, err)
	assert.True(t, held2, "live exec send during active ready drain must queue behind the drain")
	assert.False(t, liveDispatched, "live exec send must not overtake m1")
	assert.Equal(t, store.MessageHoldKindReady, m2.HoldKind, "queued exec send must carry hold_kind=ready")

	// Unblock m1 and verify both m1 and m2 are delivered in order (m2 not stranded).
	close(disp.blockFirst)
	require.Eventually(t, func() bool {
		return len(disp.getOrder()) == 2
	}, 5*time.Second, 25*time.Millisecond, "m2 queued during ready drain must be delivered, not stranded")
	assert.Equal(t, []string{"first", "second"}, disp.getOrder())

	got2, err := s.GetMessage(ctx, m2.ID)
	require.NoError(t, err)
	assert.Equal(t, store.MessageDispatchDispatched, got2.DispatchState)
}

func TestReadyHold_ExecSendDoesNotQueueBehindSessionOnlyMarker(t *testing.T) {
	srv, s, agent := createWakeTestFixtures(t, string(state.PhaseRunning))
	ctx := context.Background()
	_, err := s.SetAgentRunID(ctx, agent.ID, "run-exec-no-session-queue", nil)
	require.NoError(t, err)
	require.NoError(t, s.UpdateAgentStatus(ctx, agent.ID, store.AgentStatusUpdate{
		Phase:    string(state.PhaseRunning),
		Activity: string(state.ActivityIdle),
	}))

	// Seed a session-only held row (as if conduit_deliver was turned off while
	// session rows were held).
	now := time.Now().UTC()
	mSess := &store.Message{
		ID:            api.NewUUID(),
		ProjectID:     agent.ProjectID,
		Sender:        "user:dev",
		SenderID:      DevUserID,
		Recipient:     "agent:" + agent.Slug,
		RecipientID:   agent.ID,
		AgentID:       agent.ID,
		Msg:           "stale-session-hold",
		Type:          messages.TypeInstruction,
		DispatchState: store.MessageDispatchDispatched,
		CreatedAt:     now,
	}
	require.NoError(t, s.CreateMessage(ctx, mSess))
	_, err = s.PrepareOrHoldMessage(ctx, agent.ID, mSess.ID, 0, store.HoldQueueModeAny)
	require.NoError(t, err)
	_, err = s.BindMessageDelivery(ctx, agent.ID, "del-sess-1", []string{mSess.ID}, now.Add(time.Minute))
	require.NoError(t, err)
	require.NoError(t, s.UnbindMessageDeliveryWithProof(ctx, "del-sess-1", []string{mSess.ID}, store.MessageNotReachedNoSession))
	heldSess, err := s.HoldMessageAwaitingSession(ctx, store.HoldMessageParams{
		MessageID:   mSess.ID,
		AgentID:     agent.ID,
		MaxProofAge: 2 * time.Minute,
		HoldTTL:     10 * time.Minute,
		MaxHeld:     100,
	})
	require.NoError(t, err)
	require.True(t, heldSess)

	// With conduit_deliver off, a live exec send must NOT queue behind the
	// session-only marker.
	mLive := &store.Message{
		ID:            api.NewUUID(),
		ProjectID:     agent.ProjectID,
		Sender:        "user:dev",
		SenderID:      DevUserID,
		Recipient:     "agent:" + agent.Slug,
		RecipientID:   agent.ID,
		AgentID:       agent.ID,
		Msg:           "live-exec",
		Type:          messages.TypeInstruction,
		DispatchState: store.MessageDispatchDispatched,
		CreatedAt:     now.Add(time.Millisecond),
	}
	require.NoError(t, s.CreateMessage(ctx, mLive))
	dispatched := false
	held, err := srv.holdOrDispatch(ctx, agent, mLive.ID, mLive, func() error {
		dispatched = true
		return nil
	})
	require.NoError(t, err)
	assert.False(t, held, "exec send must not queue behind a session-only marker")
	assert.True(t, dispatched, "exec send must dispatch immediately")
}

func TestHeartbeat_RedriveTriggerWithoutInitRunID_OldImageSequence(t *testing.T) {
	srv, s, agent := createWakeTestFixtures(t, string(state.PhaseStarting))
	ctx := context.Background()
	_, err := s.SetAgentRunID(ctx, agent.ID, "run-old-image-hb", nil)
	require.NoError(t, err)
	// Old-image sequence: A1 reported activity=idle while phase was still starting.
	require.NoError(t, s.UpdateAgentStatus(ctx, agent.ID, store.AgentStatusUpdate{
		Phase:    string(state.PhaseStarting),
		Activity: string(state.ActivityIdle),
	}))
	disp := &wakeRecordingDispatcher{}
	srv.SetDispatcher(disp)

	m := &store.Message{
		ID:            api.NewUUID(),
		ProjectID:     agent.ProjectID,
		Sender:        "user:dev",
		SenderID:      DevUserID,
		Recipient:     "agent:" + agent.Slug,
		RecipientID:   agent.ID,
		AgentID:       agent.ID,
		Msg:           "redrive on phase running without initRunId",
		Type:          messages.TypeInstruction,
		DispatchState: store.MessageDispatchPending,
		CreatedAt:     time.Now().UTC(),
	}
	require.NoError(t, s.CreateMessage(ctx, m))
	held, err := srv.holdMessageAwaitingReady(ctx, agent, m.ID, m)
	require.NoError(t, err)
	require.True(t, held)
	assert.Empty(t, disp.getCalls())

	// Heartbeat without InitRunID advances Phase from starting -> running while
	// Activity is already idle: redrive must trigger immediately.
	hbBody := map[string]any{
		"status": "online",
		"projects": []map[string]any{{
			"projectId":  agent.ProjectID,
			"agentCount": 1,
			"agents": []map[string]any{{
				"slug":     agent.Slug,
				"agentId":  agent.ID,
				"phase":    string(state.PhaseRunning),
				"activity": string(state.ActivityIdle),
			}},
		}},
	}
	rec := doRequest(t, srv, http.MethodPost, "/api/v1/runtime-brokers/"+agent.RuntimeBrokerID+"/heartbeat", hbBody)
	require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())

	require.Eventually(t, func() bool {
		return len(disp.getCalls()) == 1
	}, 5*time.Second, 25*time.Millisecond, "heartbeat completing !accepts -> accepts transition must trigger redrive even without InitRunID")
}

// TestReadyHold_ArtifactNotices_PersistHoldAndRedriveOnReady verifies that
// artifact notices (explicit wake, deferred wake goroutine, review auto-wake,
// dismiss auto-wake, transfer auto-wake) persist an internal Option A
// store.Message row (ConversationID=="", Channel=="artifact-review"), enter
// durable hold_kind=ready instead of pushing into broker memory when the woken
// agent stays running/initializing past wakeReadyTimeout, and redrive exactly
// once when the agent reports ready (ptone/scion#10417).
func TestReadyHold_ArtifactNotices_PersistHoldAndRedriveOnReady(t *testing.T) {
	origTimeout := wakeReadyTimeout
	wakeReadyTimeout = 1200 * time.Millisecond
	t.Cleanup(func() { wakeReadyTimeout = origTimeout })

	markInitializingOnStart := func(s store.Store, agentID string) {
		go func() {
			deadline := time.Now().Add(2 * time.Second)
			for time.Now().Before(deadline) {
				a, err := s.GetAgent(context.Background(), agentID)
				if err == nil && a.Phase == string(state.PhaseStarting) {
					_ = s.UpdateAgentStatus(context.Background(), agentID, store.AgentStatusUpdate{
						Phase:    string(state.PhaseRunning),
						Activity: string(state.ActivityInitializing),
					})
					return
				}
				time.Sleep(10 * time.Millisecond)
			}
		}()
	}

	findHeldArtifactNotice := func(t *testing.T, s store.Store, agentID string) store.Message {
		t.Helper()
		var found store.Message
		require.Eventually(t, func() bool {
			res, err := s.ListMessages(context.Background(), store.MessageFilter{
				RecipientID: agentID,
				Channel:     reservedArtifactReviewChannel,
			}, store.ListOptions{Limit: 10})
			if err != nil || len(res.Items) != 1 {
				return false
			}
			m := res.Items[0]
			if m.DispatchState != store.MessageDispatchAwaitingSession || m.HoldKind != store.MessageHoldKindReady {
				return false
			}
			found = m
			return true
		}, 5*time.Second, 25*time.Millisecond, "expected exactly one held artifact-notice row with hold_kind=ready")
		assert.Equal(t, artifactNoticeSender, found.Sender)
		assert.Equal(t, artifactNoticeSenderID, found.SenderID)
		assert.Equal(t, messages.TypeSystem, found.Type)
		assert.Equal(t, reservedArtifactReviewChannel, found.Channel)
		assert.Empty(t, found.ConversationID, "Option A: internal artifact notice must not attach to a human conversation")
		return found
	}

	triggerReadyAndAssertRedrivenOnce := func(t *testing.T, srv *Server, s store.Store, disp *wakeRecordingDispatcher, agentID, msgID string) {
		t.Helper()
		assert.Empty(t, disp.getCalls(), "must not dispatch into broker memory while initializing")

		a1Rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agentID+"/status", map[string]any{
			"activity": string(state.ActivityIdle),
		})
		require.Equal(t, http.StatusOK, a1Rec.Code, "body=%s", a1Rec.Body.String())

		require.Eventually(t, func() bool {
			return len(disp.getCalls()) == 1
		}, 5*time.Second, 25*time.Millisecond, "ready-held artifact notice must redrive once on A1 idle")

		calls := disp.getCalls()
		require.Len(t, calls, 1)
		require.NotNil(t, calls[0].StructuredMessage)
		assert.Equal(t, msgID, calls[0].StructuredMessage.StoredMessageID)
		assert.Equal(t, artifactNoticeSender, calls[0].StructuredMessage.Sender)
		assert.Equal(t, artifactNoticeSenderID, calls[0].StructuredMessage.SenderID)
		assert.Equal(t, reservedArtifactReviewChannel, calls[0].StructuredMessage.Channel)
		assert.Equal(t, messages.SystemCategoryArtifactReview, calls[0].StructuredMessage.Metadata["system_category"])

		after, err := s.GetMessage(context.Background(), msgID)
		require.NoError(t, err)
		assert.Equal(t, store.MessageDispatchDispatched, after.DispatchState)
	}

	t.Run("explicit_wake_review_notice", func(t *testing.T) {
		srv, s, agent := createWakeTestFixtures(t, string(state.PhaseSuspended))
		_, err := s.SetAgentRunID(context.Background(), agent.ID, "run-art-explicit", nil)
		require.NoError(t, err)
		disp := &wakeRecordingDispatcher{}
		srv.SetDispatcher(disp)
		markInitializingOnStart(s, agent.ID)

		caller := wakeLifecycleUser(t, s, "rev-explicit-user", agent.ProjectID, "agent.read", "agent.lifecycle")
		ctx := contextWithIdentity(context.Background(), NewAuthenticatedUser(caller.ID, caller.Email, caller.DisplayName, caller.Role, "user"))
		info := srv.notifyArtifactReviewWithDelivery(ctx, nil, artifacts.ReviewNotice{
			ArtifactID:   "art-1",
			Seq:          2,
			OwnerKind:    artifacts.PrincipalKindAgent,
			OwnerRef:     agent.ID,
			ReviewerKind: artifacts.PrincipalKindUser,
			Wake:         true,
		})
		require.NotNil(t, info)
		assert.Equal(t, artifacts.ReviewDeliveryWaking, info.Status, "held explicit-wake review must report Waking")
		heldMsg := findHeldArtifactNotice(t, s, agent.ID)
		triggerReadyAndAssertRedrivenOnce(t, srv, s, disp, agent.ID, heldMsg.ID)
	})

	t.Run("deferred_wake_review_notice_goroutine", func(t *testing.T) {
		srv, s, agent := createWakeTestFixtures(t, string(state.PhaseSuspended))
		ctx := context.Background()
		_, err := s.SetAgentRunID(ctx, agent.ID, "run-art-deferred", nil)
		require.NoError(t, err)
		disp := &wakeRecordingDispatcher{}
		srv.SetDispatcher(disp)
		t.Cleanup(srv.waitAutoWakeIdle)

		// Hold an active start claim so wakeAgentForDMAuthorized returns WakeDeferred,
		// entering the deferred-wake goroutine in notifyArtifactReviewWithDelivery.
		claim, err := s.ClaimAgentStart(ctx, agent.ID, "other-start", store.StartClaimWake, "", time.Minute)
		require.NoError(t, err)
		require.NotEmpty(t, claim.ID)

		go func() {
			time.Sleep(80 * time.Millisecond)
			_ = s.UpdateAgentStatus(ctx, agent.ID, store.AgentStatusUpdate{
				Phase:    string(state.PhaseRunning),
				Activity: string(state.ActivityInitializing),
			})
		}()

		caller := wakeLifecycleUser(t, s, "rev-deferred-user", agent.ProjectID, "agent.read", "agent.lifecycle")
		reqCtx := contextWithIdentity(ctx, NewAuthenticatedUser(caller.ID, caller.Email, caller.DisplayName, caller.Role, "user"))
		info := srv.notifyArtifactReviewWithDelivery(reqCtx, nil, artifacts.ReviewNotice{
			ArtifactID:   "art-2",
			Seq:          3,
			OwnerKind:    artifacts.PrincipalKindAgent,
			OwnerRef:     agent.ID,
			ReviewerKind: artifacts.PrincipalKindUser,
			Wake:         true,
		})
		require.NotNil(t, info)
		assert.Equal(t, artifacts.ReviewDeliveryWaking, info.Status)

		heldMsg := findHeldArtifactNotice(t, s, agent.ID)
		triggerReadyAndAssertRedrivenOnce(t, srv, s, disp, agent.ID, heldMsg.ID)
	})

	t.Run("auto_wake_review_notice", func(t *testing.T) {
		srv, s, agent := createWakeTestFixtures(t, string(state.PhaseRunning))
		_, err := s.SetAgentRunID(context.Background(), agent.ID, "run-art-aw-review", nil)
		require.NoError(t, err)
		setIdleSuspendExperiment(t, srv, true)
		awSuspendFor(t, s, agent, state.SuspendReasonIdle)
		disp := &wakeRecordingDispatcher{}
		srv.SetDispatcher(disp)
		t.Cleanup(srv.waitAutoWakeIdle)
		markInitializingOnStart(s, agent.ID)

		ok := srv.queueAutoWake(agent, srv.artifactReviewAutoWakeItem(artifacts.ReviewNotice{
			ArtifactID:   "art-3",
			Seq:          4,
			OwnerKind:    artifacts.PrincipalKindAgent,
			OwnerRef:     agent.ID,
			ReviewerKind: artifacts.PrincipalKindUser,
		}))
		require.True(t, ok)

		heldMsg := findHeldArtifactNotice(t, s, agent.ID)
		triggerReadyAndAssertRedrivenOnce(t, srv, s, disp, agent.ID, heldMsg.ID)
	})

	t.Run("auto_wake_dismiss_notice", func(t *testing.T) {
		srv, s, agent := createWakeTestFixtures(t, string(state.PhaseRunning))
		_, err := s.SetAgentRunID(context.Background(), agent.ID, "run-art-aw-dismiss", nil)
		require.NoError(t, err)
		setIdleSuspendExperiment(t, srv, true)
		awSuspendFor(t, s, agent, state.SuspendReasonIdle)
		disp := &wakeRecordingDispatcher{}
		srv.SetDispatcher(disp)
		t.Cleanup(srv.waitAutoWakeIdle)
		markInitializingOnStart(s, agent.ID)

		ok := srv.queueAutoWake(agent, srv.artifactReviewDismissAutoWakeItem("art-4", agent.ID, "review dismissed"))
		require.True(t, ok)

		heldMsg := findHeldArtifactNotice(t, s, agent.ID)
		triggerReadyAndAssertRedrivenOnce(t, srv, s, disp, agent.ID, heldMsg.ID)
	})

	t.Run("auto_wake_transfer_notice", func(t *testing.T) {
		srv, s, agent := createWakeTestFixtures(t, string(state.PhaseRunning))
		_, err := s.SetAgentRunID(context.Background(), agent.ID, "run-art-aw-transfer", nil)
		require.NoError(t, err)
		setIdleSuspendExperiment(t, srv, true)
		awSuspendFor(t, s, agent, state.SuspendReasonIdle)
		disp := &wakeRecordingDispatcher{}
		srv.SetDispatcher(disp)
		t.Cleanup(srv.waitAutoWakeIdle)
		markInitializingOnStart(s, agent.ID)

		ok := srv.queueAutoWake(agent, srv.artifactTransferAutoWakeItem("art-5", agent.ID, "ownership transferred"))
		require.True(t, ok)

		heldMsg := findHeldArtifactNotice(t, s, agent.ID)
		triggerReadyAndAssertRedrivenOnce(t, srv, s, disp, agent.ID, heldMsg.ID)
	})

	t.Run("redrive_withholds_when_agent_held_while_awaiting_ready", func(t *testing.T) {
		srv, s, agent := createWakeTestFixtures(t, string(state.PhaseRunning))
		ctx := context.Background()
		_, err := s.SetAgentRunID(ctx, agent.ID, "run-art-held-redrive", nil)
		require.NoError(t, err)
		setIdleSuspendExperiment(t, srv, true)
		awSuspendFor(t, s, agent, state.SuspendReasonIdle)
		disp := &wakeRecordingDispatcher{}
		srv.SetDispatcher(disp)
		t.Cleanup(srv.waitAutoWakeIdle)
		markInitializingOnStart(s, agent.ID)

		ok := srv.queueAutoWake(agent, srv.artifactTransferAutoWakeItem("art-6", agent.ID, "ownership transferred"))
		require.True(t, ok)

		heldMsg := findHeldArtifactNotice(t, s, agent.ID)
		assert.Empty(t, disp.getCalls())

		// Place the agent on hold while the notice is awaiting readiness.
		holdAgentFor(t, s, agent.ID, agent.ProjectID, tid("art-ready-hold-root"))

		// Agent reports ready: redrive must fail closed without dispatching.
		a1Rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/status", map[string]any{
			"activity": string(state.ActivityIdle),
		})
		require.Equal(t, http.StatusOK, a1Rec.Code, "body=%s", a1Rec.Body.String())

		require.Eventually(t, func() bool {
			m, gerr := s.GetMessage(ctx, heldMsg.ID)
			return gerr == nil && m.DispatchState == store.MessageDispatchFailed
		}, 5*time.Second, 25*time.Millisecond, "held agent must fail closed on artifact-notice redrive")
		assert.Empty(t, disp.getCalls(), "held agent must never receive redriven artifact notice")
	})

	t.Run("reserved_artifact_review_channel_rejected_on_ingress", func(t *testing.T) {
		assert.True(t, isReservedSchedulerChannel(reservedArtifactReviewChannel))
		assert.True(t, isReservedSchedulerChannel("ARTIFACT-REVIEW"))
	})
}

// TestRowlessWake_TriggerMessageFire_StillDispatchesWhenInitializing verifies
// that trigger-defined message fires (DispatchedEventUsesPhaseANoRow == true,
// no store.Message row) fall back to buffered broker dispatch instead of
// failing with errScheduledWakeNotReady when the woken agent stays
// running/initializing past wakeReadyTimeout.
func TestRowlessWake_TriggerMessageFire_StillDispatchesWhenInitializing(t *testing.T) {
	origTimeout := wakeReadyTimeout
	wakeReadyTimeout = 1200 * time.Millisecond
	t.Cleanup(func() { wakeReadyTimeout = origTimeout })

	f := newSchedWake(t, state.PhaseSuspended)
	setIdleSuspendExperiment(t, f.srv, true)
	awSuspendFor(t, f.store, f.target, state.SuspendReasonIdle)
	ctx := context.Background()

	go func() {
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			a, err := f.store.GetAgent(ctx, f.target.ID)
			if err == nil && a.Phase == string(state.PhaseStarting) {
				_ = f.store.UpdateAgentStatus(ctx, f.target.ID, store.AgentStatusUpdate{
					Phase:    string(state.PhaseRunning),
					Activity: string(state.ActivityInitializing),
				})
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()

	payloadBytes, err := json.Marshal(MessageEventPayload{
		AgentID: f.target.ID,
		Message: "trigger rowless poke",
		Wake:    true,
	})
	require.NoError(t, err)
	req := hubfire.FireRequest{
		ProjectID: f.target.ProjectID,
		Payload:   string(payloadBytes),
		Authority: hubfire.RecordedAuthority{
			DefinitionKind: hubfire.DefinitionKindTrigger,
			DefinitionID:   "trig-1",
			FireID:         "fire-trig-1",
		},
	}
	require.True(t, DispatchedEventUsesPhaseANoRow(req))
	out, err := f.srv.deliverMessageAction(ctx, req, &messageAuthorized{
		agent:   f.target,
		payload: MessageEventPayload{AgentID: f.target.ID, Message: "trigger rowless poke", Wake: true},
		wake:    true,
	})
	require.NoError(t, err, "trigger fire must fall back to buffered dispatch instead of failing")
	assert.NotEqual(t, hubfire.FireStatusFailed, out.Status)
	require.Len(t, f.disp.getMessageCalls(), 1, "trigger message must reach dispatcher exactly once")
	assert.Equal(t, "trigger rowless poke", f.disp.getMessageCalls()[0].Message)
}

// TestReadyHold_ScheduledFire_SyncAutoWakeHook_ConduitOff_HoldsNotFailed
// verifies that when Conduit is off (so holdOrDispatch is entered with
// holdMsgID == "") and a scheduled fire's first broker attempt triggers
// withSyncAutoWakeHook whose wake times out in running/initializing, the
// freshly persisted row ends awaiting_session/hold_kind=ready (not failed),
// the fire does not error, and A1 idle redrives it once.
func TestReadyHold_ScheduledFire_SyncAutoWakeHook_ConduitOff_HoldsNotFailed(t *testing.T) {
	origTimeout := wakeReadyTimeout
	wakeReadyTimeout = 1200 * time.Millisecond
	t.Cleanup(func() { wakeReadyTimeout = origTimeout })

	f := newSchedWake(t, state.PhaseRunning)
	setIdleSuspendExperiment(t, f.srv, true)
	ctx := context.Background()
	_, err := f.store.SetAgentRunID(ctx, f.target.ID, "run-sched-hook-conduit-off", nil)
	require.NoError(t, err)

	disp := &syncAutoWakeHookDispatcher{}
	disp.failFirst.Store(true)
	disp.onFirstFail = func() {
		_ = f.store.UpdateAgentStatus(ctx, f.target.ID, store.AgentStatusUpdate{
			Phase:         string(state.PhaseSuspended),
			SuspendReason: string(state.SuspendReasonIdle),
			Activity:      "",
		})
	}
	disp.onStart = func() {
		_ = f.store.UpdateAgentStatus(ctx, f.target.ID, store.AgentStatusUpdate{
			Phase:    string(state.PhaseRunning),
			Activity: string(state.ActivityInitializing),
		})
	}
	f.srv.SetDispatcher(disp)

	u := f.user(t, "sw-hook-conduit-off", lifecyclePerms...)
	evt := withSessionRevision(f.event(false), u.ID)
	require.NoError(t, f.store.CreateScheduledEvent(ctx, &evt))

	require.NoError(t, f.fire(evt), "scheduled fire held via sync auto-wake hook must not return an error")
	assert.Empty(t, disp.getPostWakeCalls(), "must not dispatch into broker memory after hook wake timeout")

	msgs, err := f.store.ListMessages(ctx, store.MessageFilter{RecipientID: f.target.ID}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	require.Len(t, msgs.Items, 1)
	assert.Equal(t, store.MessageDispatchAwaitingSession, msgs.Items[0].DispatchState, "row must end awaiting_session, not failed")
	assert.Equal(t, store.MessageHoldKindReady, msgs.Items[0].HoldKind)
	assert.Nil(t, msgs.Items[0].DispatchFailureReason)

	// A1 idle report triggers redrive and delivers exactly once.
	a1Rec := doRequest(t, f.srv, http.MethodPost, "/api/v1/agents/"+f.target.ID+"/status", map[string]any{
		"activity": string(state.ActivityIdle),
	})
	require.Equal(t, http.StatusOK, a1Rec.Code, "body=%s", a1Rec.Body.String())

	require.Eventually(t, func() bool {
		return len(disp.getPostWakeCalls()) == 1
	}, 5*time.Second, 25*time.Millisecond, "held scheduled fire must redrive once on A1 idle")
}

// TestRowlessWake_NotificationAutoWake_StillDrainsWhenInitializing verifies
// that parked notifications still drain into the broker buffer when the woken
// subscriber stays running/initializing past wakeReadyTimeout (matching the
// rowless boundary without adding ~5m sweep latency).
func TestRowlessWake_NotificationAutoWake_StillDrainsWhenInitializing(t *testing.T) {
	origTimeout := wakeReadyTimeout
	wakeReadyTimeout = 1200 * time.Millisecond
	t.Cleanup(func() { wakeReadyTimeout = origTimeout })

	srv, s, sender, target, disp := autoWakeFixture(t, state.SuspendReasonIdle)
	_, notifID := notificationAutoWakeFixture(t, srv, s, sender, target)
	go func() {
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			a, err := s.GetAgent(context.Background(), target.ID)
			if err == nil && a.Phase == string(state.PhaseStarting) {
				_ = s.UpdateAgentStatus(context.Background(), target.ID, store.AgentStatusUpdate{
					Phase:    string(state.PhaseRunning),
					Activity: string(state.ActivityInitializing),
				})
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()

	require.True(t, srv.autoWakeNotificationSubscriber(target))
	srv.waitAutoWakeIdle()

	assert.Len(t, disp.getMessageCalls(), 1, "parked notification must drain into broker buffer even when still initializing")
	n := awNotification(t, s, notifID)
	assert.True(t, n.Dispatched, "notification must be marked dispatched after auto-wake drain")
}

func TestMessageReadyHoldTTL_FloorAndDefault(t *testing.T) {
	srv := &Server{}
	assert.Equal(t, defaultMessageReadyHoldTTL, srv.messageReadyHoldTTL())

	srv.config.MessageReadyHold = 10 * time.Second
	assert.Equal(t, 90*time.Second, srv.messageReadyHoldTTL(), "values below 90s must be floored at 90s")

	srv.config.MessageReadyHold = 2 * time.Minute
	assert.Equal(t, 2*time.Minute, srv.messageReadyHoldTTL(), "values >= 90s must be preserved")
}
