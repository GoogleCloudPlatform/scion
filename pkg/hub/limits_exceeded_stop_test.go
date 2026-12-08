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
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const limitsMsg = "max_duration of 2m exceeded"

// restartingRuntime makes the fixture's broker list the agent's runtime in
// RestartingRuntimes. With gated, the armed stops wait until release.
func (f haltFixture) restartingRuntime(t *testing.T, gated bool) (release func()) {
	t.Helper()
	b, err := f.s.GetRuntimeBroker(context.Background(), f.broker.ID)
	require.NoError(t, err)
	b.Capabilities = &store.BrokerCapabilities{RestartingRuntimes: []string{f.agent.Runtime}}
	require.NoError(t, f.s.UpdateRuntimeBroker(context.Background(), b))
	gate := make(chan struct{})
	f.srv.limitsStopWait = func() {
		if gated {
			<-gate
		}
	}
	return func() { close(gate) }
}

// limitsStops (ptone/scion#7928) waits for the fixture's limits_exceeded
// stops and returns how many stops the broker received.
func (f haltFixture) limitsStops(t *testing.T) int {
	t.Helper()
	f.srv.limitsStopsInFlight.Wait()
	d := f.srv.GetDispatcher().(*reincarnateTestDispatcher)
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.stopCalls
}

func limitsReport() map[string]any {
	return map[string]any{"activity": "limits_exceeded", "message": limitsMsg}
}

func TestLimitsExceededStop_SelfReportStopsOnceAfterShutdown(t *testing.T) {
	f := newHaltFixture(t)
	release := f.restartingRuntime(t, true)
	require.Equal(t, http.StatusOK, f.selfReport(t, "run-1", limitsReport()))
	// sciontool's shutdown during the grace: its final report says
	// stopped, which does not cancel the armed stop. Repeat reports of the
	// run do not arm another.
	require.Equal(t, http.StatusOK, f.selfReport(t, "run-1", map[string]any{
		"phase": "stopped", "activity": "limits_exceeded", "exitReason": "limits_exceeded", "exitCode": 10,
	}))
	f.heartbeat(t, brokerAgentHeartbeat{Phase: "stopped", Activity: "limits_exceeded", RunID: "run-1"})
	release()
	assert.Equal(t, 1, f.limitsStops(t))

	got := f.get(t)
	assert.Equal(t, string(state.PhaseStopped), got.Phase)
	assert.Equal(t, string(state.ActivityLimitsExceeded), got.Activity, "the reported activity is kept")
	assert.Equal(t, "limits_exceeded", got.ExitReason, "the reported exit reason is kept")
	assert.Equal(t, store.RunIntentRunning, got.RunIntent, "intent stays as after the container's own exit")
	_, held := f.srv.limitsStops.Load(f.agent.ID)
	assert.False(t, held, "the run is forgotten once its stop ends")
	assert.False(t, f.srv.lifecycleOps.active(f.agent.ID), "the stop's lifecycle op has ended")
}

func TestLimitsExceededStop_HeartbeatStopsOnce(t *testing.T) {
	f := newHaltFixture(t)
	// Gate the armed stop until after the second "running" heartbeat lands:
	// without the gate, the ungated stop goroutine can write phase=stopped
	// between the second heartbeat's agent read and its status write,
	// letting that stale heartbeat overwrite phase back to running.
	release := f.restartingRuntime(t, true)
	hb := brokerAgentHeartbeat{Phase: "running", Activity: "limits_exceeded", Message: limitsMsg, RunID: "run-1"}
	f.heartbeat(t, hb)
	f.heartbeat(t, hb)
	release()
	assert.Equal(t, 1, f.limitsStops(t))
	got := f.get(t)
	assert.Equal(t, string(state.PhaseStopped), got.Phase)
	assert.Equal(t, string(state.ActivityLimitsExceeded), got.Activity)
	assert.Equal(t, limitsMsg, got.Message, "the reported message is kept")
}

func TestLimitsExceededStop_LostEarlyReportFinalStoppedStops(t *testing.T) {
	// The first limits_exceeded the hub sees is the final self-report,
	// phase stopped: the run is still stopped on its runtime.
	f := newHaltFixture(t)
	f.restartingRuntime(t, false)
	require.Equal(t, http.StatusOK, f.selfReport(t, "run-1", map[string]any{
		"phase": "stopped", "activity": "limits_exceeded", "exitReason": "limits_exceeded", "exitCode": 10,
	}))
	assert.Equal(t, 1, f.limitsStops(t))
	assert.Equal(t, string(state.PhaseStopped), f.get(t).Phase)
}

func TestLimitsExceededStop_NonRestartingRuntimeNotStopped(t *testing.T) {
	// Docker, Podman and Kubernetes containers stay exited: a broker that
	// does not list the agent's runtime (or predates the capability) gets
	// no stop, and the agent's own reports end the run as before.
	f := newHaltFixture(t)
	require.Equal(t, http.StatusOK, f.selfReport(t, "run-1", limitsReport()))
	f.heartbeat(t, brokerAgentHeartbeat{Phase: "running", Activity: "limits_exceeded", RunID: "run-1"})
	assert.Equal(t, 0, f.limitsStops(t))
	assert.Equal(t, string(state.PhaseRunning), f.get(t).Phase)
}

func TestLimitsExceededStop_StaleRunNotStopped(t *testing.T) {
	f := newHaltFixture(t)
	f.restartingRuntime(t, false)
	require.Equal(t, http.StatusOK, f.selfReport(t, "run-0", limitsReport()))
	f.heartbeat(t, brokerAgentHeartbeat{Phase: "running", Activity: "limits_exceeded", RunID: "run-0"})
	assert.Equal(t, 0, f.limitsStops(t))
	assert.Equal(t, string(state.PhaseRunning), f.get(t).Phase)
}

func TestLimitsExceededStop_UserStoppedNotStopped(t *testing.T) {
	f := newHaltFixture(t)
	f.restartingRuntime(t, false)
	ctx := context.Background()
	_, err := f.s.SetRunIntent(ctx, f.agent.ID, store.RunIntentStopped)
	require.NoError(t, err)
	require.NoError(t, f.s.UpdateAgentStatus(ctx, f.agent.ID,
		store.AgentStatusUpdate{Phase: string(state.PhaseStopped), Activity: string(state.ActivityCompleted)}))
	// A late heartbeat still records the terminal activity, but the user
	// already stopped the run.
	f.heartbeat(t, brokerAgentHeartbeat{Phase: "stopped", Activity: "limits_exceeded", RunID: "run-1"})
	assert.Equal(t, 0, f.limitsStops(t))
	assert.Equal(t, string(state.ActivityLimitsExceeded), f.get(t).Activity)
}

func TestLimitsExceededStop_UserStopDuringGraceWins(t *testing.T) {
	f := newHaltFixture(t)
	release := f.restartingRuntime(t, true)
	f.heartbeat(t, brokerAgentHeartbeat{Phase: "running", Activity: "limits_exceeded", RunID: "run-1"})
	_, err := f.s.SetRunIntent(context.Background(), f.agent.ID, store.RunIntentStopped)
	require.NoError(t, err)
	release()
	assert.Equal(t, 0, f.limitsStops(t))
}

func TestLimitsExceededStop_FailedDispatchRetries(t *testing.T) {
	f := newHaltFixture(t)
	f.restartingRuntime(t, false)
	d := f.srv.GetDispatcher().(*reincarnateTestDispatcher)
	d.mu.Lock()
	d.stopErr = errors.New("broker unreachable")
	d.mu.Unlock()
	f.heartbeat(t, brokerAgentHeartbeat{Phase: "running", Activity: "limits_exceeded", RunID: "run-1"})
	assert.Equal(t, 1, f.limitsStops(t))
	assert.Equal(t, string(state.PhaseRunning), f.get(t).Phase)

	// The run is forgotten: the next limits_exceeded report of it (from
	// a restarted container) stops it.
	d.mu.Lock()
	d.stopErr = nil
	d.mu.Unlock()
	f.heartbeat(t, brokerAgentHeartbeat{Phase: "running", Activity: "working", RunID: "run-1"})
	f.heartbeat(t, brokerAgentHeartbeat{Phase: "running", Activity: "limits_exceeded", RunID: "run-1"})
	assert.Equal(t, 2, f.limitsStops(t))
	assert.Equal(t, string(state.PhaseStopped), f.get(t).Phase)
}

func TestLimitsExceededStop_ArmedStopNotRepeated(t *testing.T) {
	// The run flips limits_exceeded -> working -> limits_exceeded while its
	// stop is armed: the second transition does not arm another.
	f := newHaltFixture(t)
	release := f.restartingRuntime(t, true)
	f.heartbeat(t, brokerAgentHeartbeat{Phase: "running", Activity: "limits_exceeded", RunID: "run-1"})
	f.heartbeat(t, brokerAgentHeartbeat{Phase: "running", Activity: "working", RunID: "run-1"})
	f.heartbeat(t, brokerAgentHeartbeat{Phase: "running", Activity: "limits_exceeded", RunID: "run-1"})
	release()
	assert.Equal(t, 1, f.limitsStops(t))
	assert.Equal(t, string(state.PhaseStopped), f.get(t).Phase)
}

func newLimitsRaceAgent(
	t *testing.T,
	s store.Store,
	broker *store.RuntimeBroker,
	project *store.Project,
	slug string,
	phase state.Phase,
	runID string,
) *store.Agent {
	t.Helper()
	ctx := context.Background()
	ag := &store.Agent{
		ID:              tid("agent-" + slug),
		Slug:            slug,
		Name:            slug,
		ProjectID:       project.ID,
		RuntimeBrokerID: broker.ID,
		Phase:           string(phase),
		CreatedBy:       tid("user-limits-race"),
	}
	require.NoError(t, s.CreateAgent(ctx, ag))
	if runID != "" {
		_, err := s.SetAgentRunID(ctx, ag.ID, runID, nil)
		require.NoError(t, err)
		ag.RunID = runID
	}
	return ag
}

func reserveProjectSlotForLimitsRace(t *testing.T, s store.Store, project *store.Project, agent *store.Agent) {
	t.Helper()
	ctx := context.Background()
	def, err := s.GetLimitDefinitionByName(ctx, store.LimitMaxAgentsPerProject)
	require.NoError(t, err)
	_, err = s.CreateUsageReservation(ctx, &store.UsageReservation{
		LimitDefinitionID: def.ID,
		SubjectID:         agent.CreatedBy,
		ScopeType:         store.QuotaScopeProject,
		ScopeID:           project.ID,
		ResourceID:        agent.ID,
		Reserved:          1,
	})
	require.NoError(t, err)
}

// TestLimitsExceededStop_RacingHeartbeatDoesNotRevertStopped pins ptone/scion#10145:
// the heartbeat handler must guard its status write with IfPhase so a racing
// stop (such as limits_exceeded stopCurrentRun) or concurrent start cannot be
// overwritten by a heartbeat that evaluated its terminal-phase hold on a stale
// snapshot, and a dropped write must neither create nor release quota slots.
func TestLimitsExceededStop_RacingHeartbeatDoesNotRevertStopped(t *testing.T) {
	t.Run("running-heartbeat-cannot-overwrite-stopped", func(t *testing.T) {
		ctx := context.Background()
		var injected bool
		srv, s, _, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
			return &hubstorefakes.HookStore{
				Store: inner,
				Fault: f,
				OnUpdateAgentStatus: func(ctx context.Context, id string, status store.AgentStatusUpdate) error {
					if !injected {
						injected = true
						// Simulate stopCurrentRun landing between GetAgentBySlug and UpdateAgentStatus.
						require.NoError(t, inner.UpdateAgentStatus(ctx, id, store.AgentStatusUpdate{
							Phase:           string(state.PhaseStopped),
							ContainerStatus: "stopped",
							IfPhase:         string(state.PhaseRunning),
							IfRunID:         "run-1",
						}))
					}
					return inner.UpdateAgentStatus(ctx, id, status)
				},
			}
		})

		broker, project := newQuotaTestBrokerAndProject(t, s, "hb-ifphase-stop")
		ag := newLimitsRaceAgent(t, s, broker, project, "hb-ifphase-stop", state.PhaseRunning, "run-1")

		fault.Arm()
		require.Equal(t, http.StatusOK, sendHeartbeat(t, srv, broker.ID, project.ID, brokerAgentHeartbeat{
			Slug:            ag.Slug,
			Phase:           string(state.PhaseRunning),
			Activity:        string(state.ActivityLimitsExceeded),
			ContainerStatus: "running",
			Message:         limitsMsg,
			RunID:           "run-1",
		}))
		require.True(t, injected, "UpdateAgentStatus hook must fire")

		got, err := s.GetAgent(ctx, ag.ID)
		require.NoError(t, err)
		assert.Equal(t, string(state.PhaseStopped), got.Phase, "stale running heartbeat must not flip stopped agent back to running")
		assert.Equal(t, "stopped", got.ContainerStatus, "stale running heartbeat must not overwrite stopped containerStatus")
		assert.False(t, hasReservation(t, s, store.LimitMaxAgentsPerBroker, ag.ID),
			"dropped heartbeat must not re-reserve broker quota")
		assert.False(t, hasReservation(t, s, store.LimitMaxAgentsPerProject, ag.ID),
			"dropped heartbeat must not re-reserve project quota")
	})

	t.Run("terminal-snapshot-heartbeat-cannot-clobber-concurrent-start-or-release-slots", func(t *testing.T) {
		ctx := context.Background()
		var broker *store.RuntimeBroker
		var project *store.Project
		var ag *store.Agent
		var injected bool
		srv, s, _, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
			return &hubstorefakes.HookStore{
				Store: inner,
				Fault: f,
				OnUpdateAgentStatus: func(ctx context.Context, id string, status store.AgentStatusUpdate) error {
					if !injected && ag != nil && id == ag.ID {
						injected = true
						require.NoError(t, inner.UpdateAgentStatus(ctx, id, store.AgentStatusUpdate{
							Phase:           string(state.PhaseRunning),
							ContainerStatus: "running",
						}))
						reserveBrokerSlot(t, inner, broker, id)
						reserveProjectSlotForLimitsRace(t, inner, project, ag)
					}
					return inner.UpdateAgentStatus(ctx, id, status)
				},
			}
		})

		broker, project = newQuotaTestBrokerAndProject(t, s, "hb-ifphase-start")
		ag = newLimitsRaceAgent(t, s, broker, project, "hb-ifphase-start", state.PhaseStopped, "run-1")

		fault.Arm()
		require.Equal(t, http.StatusOK, sendHeartbeat(t, srv, broker.ID, project.ID, brokerAgentHeartbeat{
			Slug:            ag.Slug,
			Phase:           string(state.PhaseStopped),
			ContainerStatus: "stopped",
			RunID:           "run-1",
		}))
		require.True(t, injected, "UpdateAgentStatus hook must fire")

		got, err := s.GetAgent(ctx, ag.ID)
		require.NoError(t, err)
		assert.Equal(t, string(state.PhaseRunning), got.Phase, "stale stopped heartbeat must not overwrite concurrent start")
		assert.True(t, hasReservation(t, s, store.LimitMaxAgentsPerBroker, ag.ID),
			"dropped heartbeat must not release broker quota")
		assert.True(t, hasReservation(t, s, store.LimitMaxAgentsPerProject, ag.ID),
			"dropped heartbeat must not release project quota")
	})

	t.Run("phase-empty-live-container-status-cannot-overwrite-stopped", func(t *testing.T) {
		ctx := context.Background()
		var injected bool
		srv, s, _, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
			return &hubstorefakes.HookStore{
				Store: inner,
				Fault: f,
				OnUpdateAgentStatus: func(ctx context.Context, id string, status store.AgentStatusUpdate) error {
					if !injected {
						injected = true
						require.NoError(t, inner.UpdateAgentStatus(ctx, id, store.AgentStatusUpdate{
							Phase:           string(state.PhaseStopped),
							ContainerStatus: "stopped",
							IfPhase:         string(state.PhaseRunning),
							IfRunID:         "run-1",
						}))
					}
					return inner.UpdateAgentStatus(ctx, id, status)
				},
			}
		})

		broker, project := newQuotaTestBrokerAndProject(t, s, "hb-ifphase-cstatus")
		ag := newLimitsRaceAgent(t, s, broker, project, "hb-ifphase-cstatus", state.PhaseRunning, "run-1")

		fault.Arm()
		// Phase "starting" while row is "running" is regression-suppressed so
		// statusUpdate.Phase is "", leaving ContainerStatus "running".
		require.Equal(t, http.StatusOK, sendHeartbeat(t, srv, broker.ID, project.ID, brokerAgentHeartbeat{
			Slug:            ag.Slug,
			Phase:           string(state.PhaseStarting),
			ContainerStatus: "running",
			RunID:           "run-1",
		}))
		require.True(t, injected, "UpdateAgentStatus hook must fire")

		got, err := s.GetAgent(ctx, ag.ID)
		require.NoError(t, err)
		assert.Equal(t, string(state.PhaseStopped), got.Phase)
		assert.Equal(t, "stopped", got.ContainerStatus, "stale live containerStatus must not overwrite stopped containerStatus")
	})
}

// TestLimitsExceededStop_HeartbeatRaceContention exercises concurrent running
// heartbeats racing an ungated limits_exceeded stop (ptone/scion#10145, #9770).
func TestLimitsExceededStop_HeartbeatRaceContention(t *testing.T) {
	const iterations = 25
	const racers = 4

	for i := range iterations {
		f := newHaltFixture(t)
		release := f.restartingRuntime(t, true)
		hb := brokerAgentHeartbeat{
			Slug:     f.agent.Slug,
			Phase:    string(state.PhaseRunning),
			Activity: string(state.ActivityLimitsExceeded),
			Message:  limitsMsg,
			RunID:    "run-1",
		}
		payload, err := json.Marshal(brokerHeartbeatRequest{
			Status: "online",
			Projects: []brokerProjectHeartbeat{
				{
					ProjectID: f.project.ID,
					Agents:    []brokerAgentHeartbeat{hb},
				},
			},
		})
		require.NoError(t, err)
		path := "/api/v1/runtime-brokers/" + f.broker.ID + "/heartbeat"

		// First heartbeat arms the limits_exceeded stop goroutine; release it
		// together with the concurrent heartbeats so they race stopCurrentRun's write.
		f.heartbeat(t, hb)
		codes := make([]int, racers)
		start := make(chan struct{})
		var ready sync.WaitGroup
		var wg sync.WaitGroup
		ready.Add(racers)
		for r := range racers {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				ready.Done()
				<-start
				req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(payload))
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Authorization", "Bearer "+testDevToken)
				rec := httptest.NewRecorder()
				f.srv.Handler().ServeHTTP(rec, req)
				codes[idx] = rec.Code
			}(r)
		}
		ready.Wait()
		close(start)
		wg.Add(1)
		go func(delay time.Duration) {
			defer wg.Done()
			if delay > 0 {
				time.Sleep(delay)
			}
			release()
		}(time.Duration(i%5) * 200 * time.Microsecond)
		wg.Wait()
		for r, code := range codes {
			require.Equal(t, http.StatusOK, code, "iteration %d racer %d: heartbeat status", i, r)
		}
		require.Equal(t, 1, f.limitsStops(t), "iteration %d: stop must dispatch once", i)
		got := f.get(t)
		require.Equal(t, string(state.PhaseStopped), got.Phase, "iteration %d: racing heartbeat flipped stopped agent back to running", i)
		require.Equal(t, "stopped", got.ContainerStatus, "iteration %d: racing heartbeat overwrote containerStatus", i)
		require.Equal(t, string(state.ActivityLimitsExceeded), got.Activity, "iteration %d: activity must be preserved", i)
		require.Equal(t, limitsMsg, got.Message, "iteration %d: message must be preserved", i)
	}
}
