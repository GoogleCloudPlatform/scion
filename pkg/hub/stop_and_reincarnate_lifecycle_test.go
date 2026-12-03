//go:build !no_sqlite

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

package hub

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stopLifecycleTestDispatcher wraps deleteGuardDispatcher with an optional hook
// that runs inside DispatchAgentStop so tests can inspect persisted and
// published state before broker teardown completes.
type stopLifecycleTestDispatcher struct {
	deleteGuardDispatcher
	onStop func(ctx context.Context, agent *store.Agent) error
}

func (d *stopLifecycleTestDispatcher) DispatchAgentStop(ctx context.Context, agent *store.Agent) error {
	d.stops++
	if d.onStop != nil {
		return d.onStop(ctx, agent)
	}
	return nil
}

// TestAgentStop_PublishesStoppingBeforeDispatch verifies ptone/scion#2880:
// stopping a running agent CASes the row to phase=stopping and publishes
// phase=stopping once before broker stop dispatch runs, then settles to
// phase=stopped once dispatch succeeds.
func TestAgentStop_PublishesStoppingBeforeDispatch(t *testing.T) {
	srv, s := testServer(t)
	pub := &trackingEventPublisher{}
	srv.SetEventPublisher(pub)

	agent := setupBrokerAgentInPhase(t, s, "stop-pub-running", state.PhaseRunning)

	var phaseDuringDispatch string
	var publishedDuringDispatch []string
	disp := &stopLifecycleTestDispatcher{
		onStop: func(ctx context.Context, a *store.Agent) error {
			got, err := s.GetAgent(ctx, a.ID)
			if err != nil {
				return err
			}
			phaseDuringDispatch = got.Phase
			for _, ev := range pub.publishedAgents() {
				if ev.ID == a.ID {
					publishedDuringDispatch = append(publishedDuringDispatch, ev.Phase)
				}
			}
			return nil
		},
	}
	srv.SetDispatcher(disp)

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/stop", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, 1, disp.stops)

	assert.Equal(t, string(state.PhaseStopping), phaseDuringDispatch,
		"row must be CASed to stopping before broker dispatch runs")
	assert.Equal(t, []string{string(state.PhaseStopping)}, publishedDuringDispatch,
		"phase=stopping must be published once before broker dispatch runs")

	got, err := s.GetAgent(context.Background(), agent.ID)
	require.NoError(t, err)
	assert.Equal(t, string(state.PhaseStopped), got.Phase)

	var allPhases []string
	for _, ev := range pub.publishedAgents() {
		if ev.ID == agent.ID {
			allPhases = append(allPhases, ev.Phase)
		}
	}
	assert.Equal(t, []string{string(state.PhaseStopping), string(state.PhaseStopped)}, allPhases)
}

// TestAgentStop_FailedDispatchRollsBackPriorPhase verifies ptone/scion#2880:
// a failed broker stop dispatch rolls back phase=stopping to the prior phase
// and publishes the restored phase, while leaving already-settled rows or
// non-active phases untouched.
func TestAgentStop_FailedDispatchRollsBackPriorPhase(t *testing.T) {
	t.Run("rolls back running agent on dispatch error", func(t *testing.T) {
		srv, s := testServer(t)
		pub := &trackingEventPublisher{}
		srv.SetEventPublisher(pub)

		agent := setupBrokerAgentInPhase(t, s, "stop-rollback-running", state.PhaseRunning)
		var phaseDuringDispatch string
		disp := &stopLifecycleTestDispatcher{
			onStop: func(ctx context.Context, a *store.Agent) error {
				got, err := s.GetAgent(ctx, a.ID)
				require.NoError(t, err)
				phaseDuringDispatch = got.Phase
				return errors.New("broker timeout")
			},
		}
		srv.SetDispatcher(disp)

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/stop", nil)
		require.Equal(t, http.StatusBadGateway, rec.Code, rec.Body.String())
		assert.Equal(t, string(state.PhaseStopping), phaseDuringDispatch)

		got, err := s.GetAgent(context.Background(), agent.ID)
		require.NoError(t, err)
		assert.Equal(t, string(state.PhaseRunning), got.Phase, "failed stop dispatch must roll back to prior phase")

		var phases []string
		for _, ev := range pub.publishedAgents() {
			if ev.ID == agent.ID {
				phases = append(phases, ev.Phase)
			}
		}
		assert.Equal(t, []string{string(state.PhaseStopping), string(state.PhaseRunning)}, phases)
	})

	t.Run("does not overwrite phase already settled by broker report", func(t *testing.T) {
		srv, s := testServer(t)
		pub := &trackingEventPublisher{}
		srv.SetEventPublisher(pub)

		agent := setupBrokerAgentInPhase(t, s, "stop-rollback-settled", state.PhaseRunning)
		disp := &stopLifecycleTestDispatcher{
			onStop: func(ctx context.Context, a *store.Agent) error {
				// Simulate a broker report settling the row to stopped before
				// the stop RPC returns a transport error.
				require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{
					Phase: string(state.PhaseStopped),
				}))
				return errors.New("connection reset after stop")
			},
		}
		srv.SetDispatcher(disp)

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/stop", nil)
		require.Equal(t, http.StatusBadGateway, rec.Code, rec.Body.String())

		got, err := s.GetAgent(context.Background(), agent.ID)
		require.NoError(t, err)
		assert.Equal(t, string(state.PhaseStopped), got.Phase, "rollback must not overwrite a broker-settled phase")
	})

	t.Run("inactive phase does not emit stopping before dispatch", func(t *testing.T) {
		srv, s := testServer(t)
		pub := &trackingEventPublisher{}
		srv.SetEventPublisher(pub)

		agent := setupBrokerAgentInPhase(t, s, "stop-already-stopped", state.PhaseStopped)
		var publishedBefore []string
		disp := &stopLifecycleTestDispatcher{
			onStop: func(_ context.Context, a *store.Agent) error {
				for _, ev := range pub.publishedAgents() {
					if ev.ID == a.ID {
						publishedBefore = append(publishedBefore, ev.Phase)
					}
				}
				return nil
			},
		}
		srv.SetDispatcher(disp)

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/stop", nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Empty(t, publishedBefore, "inactive phase must not CAS to stopping or publish stopping")
	})
}

// reincarnateHookedDispatcher wraps reincarnateTestDispatcher with optional
// callbacks for reprovision and start so tests can inject concurrent deletes
// at exact step boundaries.
type reincarnateHookedDispatcher struct {
	*reincarnateTestDispatcher
	onReprovision func(ctx context.Context, agent *store.Agent) error
	onStart       func(ctx context.Context, agent *store.Agent) error
}

func (d *reincarnateHookedDispatcher) DispatchAgentReprovision(ctx context.Context, agent *store.Agent, opts ReprovisionOptions) error {
	if d.onReprovision != nil {
		if err := d.onReprovision(ctx, agent); err != nil {
			return err
		}
	}
	return d.reincarnateTestDispatcher.DispatchAgentReprovision(ctx, agent, opts)
}

func (d *reincarnateHookedDispatcher) DispatchAgentStart(ctx context.Context, agent *store.Agent, task string, resume bool) error {
	if d.onStart != nil {
		if err := d.onStart(ctx, agent); err != nil {
			return err
		}
	}
	return d.reincarnateTestDispatcher.DispatchAgentStart(ctx, agent, task, resume)
}

// TestReincarnateWorker_PublishesIntermediateStepStatuses verifies
// ptone/scion#2881: each reincarnation step (stopping, provisioning, starting,
// and completion) publishes a status event so watchers see live progress.
func TestReincarnateWorker_PublishesIntermediateStepStatuses(t *testing.T) {
	disp := newReincarnateTestDispatcher()
	srv, s, project, broker := setupReincarnateTestServer(t, disp)
	pub := &trackingEventPublisher{}
	srv.SetEventPublisher(pub)
	agent := newReincarnateTestAgent(t, s, project, broker, nil)

	rec := reincarnateAsDev(t, srv, agent.ID, ReincarnateAgentRequest{})
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())

	settled := waitForReincarnationSettled(t, s, agent.ID)
	require.Equal(t, store.AgentReincarnationStateCompleted, settled.State)

	var phases []string
	var messages []string
	for _, ev := range pub.publishedAgents() {
		if ev.ID == agent.ID {
			phases = append(phases, ev.Phase)
			messages = append(messages, ev.Message)
		}
	}

	assert.Equal(t, []string{
		string(state.PhaseStopping),
		string(state.PhaseProvisioning),
		string(state.PhaseStarting),
		string(state.PhaseStarting),
	}, phases, "each reincarnation step and completion must publish a status event")

	expectedMigrating := reincarnationMigratingMessage(2)
	assert.Equal(t, []string{
		expectedMigrating,
		expectedMigrating,
		expectedMigrating,
		"",
	}, messages, "intermediate steps carry the migrating message and completion clears it")
}

// TestReincarnateWorker_YieldsToActiveDeleteAtStepBoundary verifies
// ptone/scion#2881: when a delete claims the agent mid-reincarnation (via a
// live deletion lease, an outstanding delete broker dispatch, or a concurrent
// DELETE request), the worker aborts at the next step boundary without further
// writes or broker dispatches, and the delete completes without racing it.
func TestReincarnateWorker_YieldsToActiveDeleteAtStepBoundary(t *testing.T) {
	t.Run("delete claimed during stop step stops worker before provisioning", func(t *testing.T) {
		ctx := context.Background()
		baseDisp := newReincarnateTestDispatcher()
		srv, s, project, broker := setupReincarnateTestServer(t, baseDisp)
		agent := newReincarnateTestAgent(t, s, project, broker, nil)

		stopEntered := make(chan struct{})
		baseDisp.stopHook = func() {
			seedAgentDeletion(t, s, agent.ID, seedLiveDeleting)
			close(stopEntered)
		}

		rec := reincarnateAsDev(t, srv, agent.ID, ReincarnateAgentRequest{})
		require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())

		select {
		case <-stopEntered:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for stop step")
		}

		// Give the worker goroutine time to reach the provisioning boundary and exit.
		time.Sleep(150 * time.Millisecond)

		baseDisp.mu.Lock()
		stops, reprovs, starts := baseDisp.stopCalls, baseDisp.reprovisionCalls, baseDisp.startCalls
		baseDisp.mu.Unlock()
		assert.Equal(t, 1, stops, "stop step should have run once")
		assert.Equal(t, 0, reprovs, "worker must yield before reprovision")
		assert.Equal(t, 0, starts, "worker must yield before start")

		got, err := s.GetAgent(ctx, agent.ID)
		require.NoError(t, err)
		assert.Equal(t, store.DeletionStateDeleting, got.DeletionState, "delete claim must remain intact")
		assert.Equal(t, store.ReincarnationStateStopping, got.ReincarnationState, "worker must not write further reincarnation state")

		recs, err := s.ListAgentReincarnations(ctx, agent.ID)
		require.NoError(t, err)
		require.Len(t, recs, 1)
		assert.Equal(t, store.AgentReincarnationStateStopping, recs[0].State, "worker must not advance record after yielding")
	})

	t.Run("delete claimed during reprovision step stops worker before starting", func(t *testing.T) {
		ctx := context.Background()
		baseDisp := newReincarnateTestDispatcher()
		reprovEntered := make(chan struct{})
		var agentID string
		var st store.Store
		disp := &reincarnateHookedDispatcher{
			reincarnateTestDispatcher: baseDisp,
			onReprovision: func(_ context.Context, _ *store.Agent) error {
				seedAgentDeletion(t, st, agentID, seedLiveDeleting)
				close(reprovEntered)
				return nil
			},
		}
		srv, s, project, broker := setupReincarnateTestServer(t, disp)
		st = s
		agent := newReincarnateTestAgent(t, s, project, broker, nil)
		agentID = agent.ID

		rec := reincarnateAsDev(t, srv, agent.ID, ReincarnateAgentRequest{})
		require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())

		select {
		case <-reprovEntered:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for reprovision step")
		}

		time.Sleep(150 * time.Millisecond)

		baseDisp.mu.Lock()
		stops, reprovs, starts := baseDisp.stopCalls, baseDisp.reprovisionCalls, baseDisp.startCalls
		baseDisp.mu.Unlock()
		assert.Equal(t, 1, stops, "stop step should have run once")
		assert.Equal(t, 1, reprovs, "reprovision step should have run once")
		assert.Equal(t, 0, starts, "worker must yield before start")

		got, err := s.GetAgent(ctx, agent.ID)
		require.NoError(t, err)
		assert.Equal(t, store.DeletionStateDeleting, got.DeletionState)
		assert.Equal(t, store.ReincarnationStateProvisioning, got.ReincarnationState)

		recs, err := s.ListAgentReincarnations(ctx, agent.ID)
		require.NoError(t, err)
		require.Len(t, recs, 1)
		assert.Equal(t, store.AgentReincarnationStateProvisioning, recs[0].State)
	})

	t.Run("outstanding delete broker dispatch triggers yield via deleteBlocksStart", func(t *testing.T) {
		ctx := context.Background()
		baseDisp := newReincarnateTestDispatcher()
		srv, s, project, broker := setupReincarnateTestServer(t, baseDisp)
		agent := newReincarnateTestAgent(t, s, project, broker, nil)

		stopEntered := make(chan struct{})
		baseDisp.stopHook = func() {
			require.NoError(t, s.InsertBrokerDispatch(ctx, &store.BrokerDispatch{
				ID:        uuid.NewString(),
				BrokerID:  broker.ID,
				AgentID:   agent.ID,
				AgentSlug: agent.Slug,
				ProjectID: project.ID,
				Op:        brokerDispatchOpDelete,
			}))
			close(stopEntered)
		}

		rec := reincarnateAsDev(t, srv, agent.ID, ReincarnateAgentRequest{})
		require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())

		select {
		case <-stopEntered:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for stop step")
		}

		time.Sleep(150 * time.Millisecond)

		baseDisp.mu.Lock()
		stops, reprovs, starts := baseDisp.stopCalls, baseDisp.reprovisionCalls, baseDisp.startCalls
		baseDisp.mu.Unlock()
		assert.Equal(t, 1, stops, "stop step should have run once")
		assert.Equal(t, 0, reprovs, "outstanding delete dispatch must stop worker before reprovision")
		assert.Equal(t, 0, starts, "outstanding delete dispatch must stop worker before start")
	})

	t.Run("concurrent DELETE completes without racing reincarnation worker", func(t *testing.T) {
		ctx := context.Background()
		baseDisp := newReincarnateTestDispatcher()
		srv, s, project, broker := setupReincarnateTestServer(t, baseDisp)
		agent := newReincarnateTestAgent(t, s, project, broker, nil)

		stopEntered := make(chan struct{})
		releaseStop := make(chan struct{})
		var stopOnce sync.Once
		baseDisp.stopHook = func() {
			stopOnce.Do(func() {
				close(stopEntered)
				<-releaseStop
			})
		}

		rec := reincarnateAsDev(t, srv, agent.ID, ReincarnateAgentRequest{})
		require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())

		select {
		case <-stopEntered:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for stop step")
		}

		// Issue a real DELETE while the reincarnation worker is paused in stop.
		deleteDone := make(chan int, 1)
		go func() {
			drec := doRequest(t, srv, http.MethodDelete, "/api/v1/agents/"+agent.ID, nil)
			deleteDone <- drec.Code
		}()

		// Wait until the delete claims the row, then let stop finish.
		require.Eventually(t, func() bool {
			got, err := s.GetAgent(ctx, agent.ID)
			if errors.Is(err, store.ErrNotFound) {
				return true
			}
			return err == nil && (got.DeletionState != store.DeletionStateNone || !got.DeletedAt.IsZero())
		}, 5*time.Second, 10*time.Millisecond, "delete should claim or remove the agent")
		close(releaseStop)

		select {
		case code := <-deleteDone:
			assert.Contains(t, []int{http.StatusOK, http.StatusNoContent}, code, "DELETE must succeed cleanly")
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for DELETE to complete")
		}

		time.Sleep(150 * time.Millisecond)

		baseDisp.mu.Lock()
		reprovs, starts := baseDisp.reprovisionCalls, baseDisp.startCalls
		baseDisp.mu.Unlock()
		assert.Equal(t, 0, reprovs, "reincarnation worker must not reprovision after delete")
		assert.Equal(t, 0, starts, "reincarnation worker must not start after delete")
	})
}
