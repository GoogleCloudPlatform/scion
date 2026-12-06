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
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// prepQuotaSetup ensures max_agents_per_broker and max_agents_per_project
// limit definitions exist with the given caps and returns both definitions.
func prepQuotaSetup(t *testing.T, s store.Store, brokerCap, projectCap int64) (brokerDef, projectDef *store.LimitDefinition) {
	t.Helper()
	ctx := context.Background()
	ensure := func(name string, capVal int64) *store.LimitDefinition {
		def, err := s.GetLimitDefinitionByName(ctx, name)
		if err != nil {
			def, err = s.CreateLimitDefinition(ctx, &store.LimitDefinition{
				Name:         name,
				ResourceType: "agent",
				Unit:         "count",
				Description:  "prep test limit: " + name,
				DefaultValue: capVal,
				System:       true,
			})
			require.NoError(t, err)
			return def
		}
		def.DefaultValue = capVal
		_, err = s.UpdateLimitDefinition(ctx, def)
		require.NoError(t, err)
		return def
	}
	return ensure(store.LimitMaxAgentsPerBroker, brokerCap), ensure(store.LimitMaxAgentsPerProject, projectCap)
}

func prepSeedReservation(t *testing.T, s store.Store, def *store.LimitDefinition, scopeType, scopeID, agentID string) string {
	t.Helper()
	res, err := s.CreateUsageReservation(context.Background(), &store.UsageReservation{
		LimitDefinitionID: def.ID,
		SubjectID:         scopeID,
		ScopeType:         scopeType,
		ScopeID:           scopeID,
		ResourceID:        agentID,
		Reserved:          1,
	})
	require.NoError(t, err)
	return res.ID
}

func prepActiveCount(t *testing.T, s store.Store, def *store.LimitDefinition, scopeType, scopeID string) int64 {
	t.Helper()
	n, err := s.CountActiveReservations(context.Background(), def.ID, scopeID, scopeType, scopeID)
	require.NoError(t, err)
	return n
}

func prepHasActiveReservation(t *testing.T, s store.Store, def *store.LimitDefinition, agentID string) bool {
	t.Helper()
	_, err := s.GetActiveReservation(context.Background(), def.ID, agentID)
	if errors.Is(err, store.ErrNotFound) {
		return false
	}
	require.NoError(t, err)
	return true
}

func prepMarkUnconfirmed(t *testing.T, s store.Store, agentID, claimID, owner string) {
	t.Helper()
	held, err := s.MarkStartUnconfirmed(context.Background(), agentID, claimID, owner, time.Minute)
	require.NoError(t, err)
	require.True(t, held)
}

func prepSetRunID(t *testing.T, s store.Store, agentID, runID string) {
	t.Helper()
	_, err := s.SetAgentRunID(context.Background(), agentID, runID, nil)
	require.NoError(t, err)
}

func prepCreateSiblingAgent(t *testing.T, s store.Store, suffix, projectID, brokerID string, phase state.Phase) *store.Agent {
	t.Helper()
	a := &store.Agent{
		ID:              tid("agent-prep-sib-" + suffix),
		Slug:            "agent-prep-sib-" + suffix,
		Name:            "Agent Prep Sib " + suffix,
		ProjectID:       projectID,
		RuntimeBrokerID: brokerID,
		Phase:           string(phase),
	}
	require.NoError(t, s.CreateAgent(context.Background(), a))
	return a
}

type prepStubDispatcher struct {
	engineStubDispatcher
	onStart func(ctx context.Context, agent *store.Agent) error
	onStop  func(ctx context.Context, agent *store.Agent) error
}

func (d *prepStubDispatcher) DispatchAgentStart(ctx context.Context, agent *store.Agent, _ string, _ bool) error {
	if d.onStart != nil {
		return d.onStart(ctx, agent)
	}
	agent.Phase = string(state.PhaseRunning)
	agent.ContainerStatus = "running"
	return nil
}

func (d *prepStubDispatcher) DispatchAgentStop(ctx context.Context, agent *store.Agent) error {
	if d.onStop != nil {
		return d.onStop(ctx, agent)
	}
	return nil
}

// TestPrepV2_2_ReincarnatePreClaimRollback_KeepsRacingStartBrokerSlot verifies
// V2-2 (pkg/hub/reincarnate_capacity.go:68): when reserveReincarnationCapacity
// reserves a broker slot, fails project quota, and is preempted while a racing
// POST /start reuses the broker slot and launches the agent, the conditional
// rollback must NOT release the winning start's broker reservation.
func TestPrepV2_2_ReincarnatePreClaimRollback_KeepsRacingStartBrokerSlot(t *testing.T) {
	t.Run("racing_start_keeps_broker_slot", func(t *testing.T) {
		ctx := context.Background()
		srv, s, hook, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
			return &hubstorefakes.HookStore{Store: inner, Fault: f}
		})
		srv.SetDispatcher(&prepStubDispatcher{})

		brokerDef, projDef := prepQuotaSetup(t, s, 1, 1)
		agentA := setupBrokerAgentInPhase(t, s, "v22-race", state.PhaseStopped)
		require.NoError(t, s.UpdateAgentStatus(ctx, agentA.ID, store.AgentStatusUpdate{
			Phase:           string(state.PhaseStopped),
			ContainerStatus: "stopped",
		}))
		// Seed a second agent holding the project's single slot so project
		// reservation fails for agentA while broker has 1 free slot.
		otherBroker := &store.RuntimeBroker{
			ID:       tid("broker-v22-other"),
			Name:     "Other Broker V22",
			Slug:     "other-broker-v22",
			Status:   store.BrokerStatusOnline,
			Endpoint: "http://localhost:9801",
		}
		require.NoError(t, s.CreateRuntimeBroker(ctx, otherBroker))
		agentB := prepCreateSiblingAgent(t, s, "v22-holder", agentA.ProjectID, otherBroker.ID, state.PhaseRunning)
		prepSeedReservation(t, s, projDef, store.QuotaScopeProject, agentA.ProjectID, agentB.ID)

		// Pause right after checkAndReserveProjectQuota fails and before
		// reserveReincarnationCapacity runs its broker rollback, by hooking
		// GetLimitDefinitionByName on the rollback's broker-limit lookup.
		enteredRollback := make(chan struct{})
		releaseRollback := make(chan struct{})
		var hookedOnce atomic.Bool
		var projectChecked atomic.Bool

		hook.OnGetLimitDefinitionByName = func(hctx context.Context, name string) (*store.LimitDefinition, error) {
			if name == store.LimitMaxAgentsPerProject {
				projectChecked.Store(true)
			} else if name == store.LimitMaxAgentsPerBroker && projectChecked.Load() {
				if hookedOnce.CompareAndSwap(false, true) {
					close(enteredRollback)
					<-releaseRollback
				}
			}
			return s.GetLimitDefinitionByName(hctx, name)
		}
		// Ensure quotaService uses the same hooked store so both Reserve and
		// conditional/unconditional release pass through the barrier.
		srv.quotaService.store = hook
		fault.Arm()

		reincarnateErrCh := make(chan error, 1)
		go func() {
			_, err := srv.reserveReincarnationCapacity(ctx, mustGetAgent(t, s, agentA.ID), nil)
			reincarnateErrCh <- err
		}()

		select {
		case <-enteredRollback:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for reserveReincarnationCapacity to enter broker rollback")
		}

		// Free the project slot and start agentA to completion (reusing the
		// broker reservation R1, minting a new RunID, writing PhaseRunning,
		// and clearing its start claim).
		require.NoError(t, s.ReleaseReservation(ctx, projDef.ID, agentB.ID))
		rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agentA.ID+"/start", nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Equal(t, string(state.PhaseRunning), mustGetAgent(t, s, agentA.ID).Phase)
		require.True(t, prepHasActiveReservation(t, s, brokerDef, agentA.ID), "winner must hold broker reservation")

		// Resume reserveReincarnationCapacity's broker rollback.
		close(releaseRollback)
		err := <-reincarnateErrCh
		require.Error(t, err, "project quota must have been refused")

		assert.True(t, prepHasActiveReservation(t, s, brokerDef, agentA.ID),
			"V2-2: pre-claim reincarnate rollback must NOT release a racing start's broker reservation")
		assert.Equal(t, int64(1), prepActiveCount(t, s, brokerDef, store.QuotaScopeBroker, agentA.RuntimeBrokerID))

		// Verify broker cap=1 still blocks a second agent on the same broker.
		agentC := prepCreateSiblingAgent(t, s, "v22-second", agentA.ProjectID, agentA.RuntimeBrokerID, state.PhaseStopped)
		prepQuotaSetup(t, s, 1, 2) // allow project so broker cap=1 is tested
		recC := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agentC.ID+"/start", nil)
		assert.Equal(t, http.StatusTooManyRequests, recC.Code, "broker cap=1 must still reject a second agent")
	})

	t.Run("idle_agent_releases_broker_slot_immediately", func(t *testing.T) {
		ctx := context.Background()
		srv, s := testServer(t)
		brokerDef, projDef := prepQuotaSetup(t, s, 1, 1)

		for _, tc := range []struct {
			name  string
			runID string
		}{
			{name: "with_run_id", runID: "run-idle-1"},
			{name: "never_launched_empty_run_id", runID: ""},
		} {
			t.Run(tc.name, func(t *testing.T) {
				agentA := setupBrokerAgentInPhase(t, s, "v22-idle-"+tc.name, state.PhaseStopped)
				if tc.runID != "" {
					prepSetRunID(t, s, agentA.ID, tc.runID)
				}
				agentB := prepCreateSiblingAgent(t, s, "v22-idle-holder-"+tc.name, agentA.ProjectID, agentA.RuntimeBrokerID, state.PhaseRunning)
				prepSeedReservation(t, s, projDef, store.QuotaScopeProject, agentA.ProjectID, agentB.ID)

				_, err := srv.reserveReincarnationCapacity(ctx, mustGetAgent(t, s, agentA.ID), nil)
				require.Error(t, err)
				assert.False(t, prepHasActiveReservation(t, s, brokerDef, agentA.ID),
					"idle agent's newly created broker reservation must be released when project quota fails")
			})
		}
	})

	t.Run("condition_fields_individually_guarded", func(t *testing.T) {
		// Exercises every single field of AgentReleaseCond at reincarnate_capacity.go:68
		// so mutating any single field (ExpectedRunID, NoStartKindClaim, NotCounted,
		// ReservationID) fails this test.
		cases := []struct {
			name   string
			mutate func(t *testing.T, s store.Store, brokerDef *store.LimitDefinition, agent *store.Agent)
		}{
			{
				name: "ExpectedRunID_mismatch_on_idle_row",
				mutate: func(t *testing.T, s store.Store, _ *store.LimitDefinition, agent *store.Agent) {
					prepSetRunID(t, s, agent.ID, "run-newer")
				},
			},
			{
				name: "NoStartKindClaim_held_on_idle_same_run",
				mutate: func(t *testing.T, s store.Store, _ *store.LimitDefinition, agent *store.Agent) {
					_, err := s.ClaimAgentStart(context.Background(), agent.ID, "op-claim", store.StartClaimUser, "", time.Minute)
					require.NoError(t, err)
				},
			},
			{
				name: "NotCounted_running_phase_same_run_no_claim",
				mutate: func(t *testing.T, s store.Store, _ *store.LimitDefinition, agent *store.Agent) {
					require.NoError(t, s.UpdateAgentStatus(context.Background(), agent.ID, store.AgentStatusUpdate{
						Phase: string(state.PhaseRunning),
					}))
				},
			},
			{
				name: "ReservationID_replaced_on_idle_same_run_no_claim",
				mutate: func(t *testing.T, s store.Store, brokerDef *store.LimitDefinition, agent *store.Agent) {
					ctx := context.Background()
					require.NoError(t, s.ReleaseReservation(ctx, brokerDef.ID, agent.ID))
					prepSeedReservation(t, s, brokerDef, store.QuotaScopeBroker, agent.RuntimeBrokerID, agent.ID)
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				ctx := context.Background()
				srv, s, hook, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
					return &hubstorefakes.HookStore{Store: inner, Fault: f}
				})
				brokerDef, projDef := prepQuotaSetup(t, s, 1, 1)
				agentA := setupBrokerAgentInPhase(t, s, "v22-cond-"+tc.name, state.PhaseStopped)
				prepSetRunID(t, s, agentA.ID, "run-orig")

				agentB := prepCreateSiblingAgent(t, s, "v22-cond-holder-"+tc.name, agentA.ProjectID, agentA.RuntimeBrokerID, state.PhaseRunning)
				prepSeedReservation(t, s, projDef, store.QuotaScopeProject, agentA.ProjectID, agentB.ID)

				var projectChecked atomic.Bool
				var mutatedOnce atomic.Bool
				hook.OnGetLimitDefinitionByName = func(hctx context.Context, name string) (*store.LimitDefinition, error) {
					if name == store.LimitMaxAgentsPerProject {
						projectChecked.Store(true)
					} else if name == store.LimitMaxAgentsPerBroker && projectChecked.Load() {
						if mutatedOnce.CompareAndSwap(false, true) {
							tc.mutate(t, s, brokerDef, agentA)
						}
					}
					return s.GetLimitDefinitionByName(hctx, name)
				}
				srv.quotaService.store = hook
				fault.Arm()

				_, err := srv.reserveReincarnationCapacity(ctx, mustGetAgent(t, s, agentA.ID), nil)
				require.Error(t, err)

				assert.True(t, prepHasActiveReservation(t, s, brokerDef, agentA.ID),
					"condition %s must protect the broker reservation from rollback", tc.name)
			})
		}
	})
}

// TestPrepV2_3_RestartPostClaimFailure_KeepsRacingStartSlots verifies V2-3
// (pkg/hub/handlers_agent_lifecycle.go:1564-1565): after POST /restart's start
// leg fails and recordRestartStopped writes PhaseStopped (with restartClaim
// already cleared), a concurrent POST /start that wins before the restart's
// quota release must keep both its broker and project reservations.
func TestPrepV2_3_RestartPostClaimFailure_KeepsRacingStartSlots(t *testing.T) {
	t.Run("racing_start_keeps_both_slots", func(t *testing.T) {
		srv, s, hook, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
			return &hubstorefakes.HookStore{Store: inner, Fault: f}
		})

		var failNextStart atomic.Bool
		failNextStart.Store(true)
		srv.SetDispatcher(&prepStubDispatcher{
			onStart: func(_ context.Context, agent *store.Agent) error {
				if failNextStart.CompareAndSwap(true, false) {
					return fmt.Errorf("start: %w", errStartRequestNotSent)
				}
				agent.Phase = string(state.PhaseRunning)
				agent.ContainerStatus = "running"
				return nil
			},
		})

		brokerDef, projDef := prepQuotaSetup(t, s, 1, 1)
		agent := setupBrokerAgentInPhase(t, s, "v23-restart-race", state.PhaseRunning)
		prepSetRunID(t, s, agent.ID, "run-restart-1")
		prepSeedReservation(t, s, brokerDef, store.QuotaScopeBroker, agent.RuntimeBrokerID, agent.ID)
		prepSeedReservation(t, s, projDef, store.QuotaScopeProject, agent.ProjectID, agent.ID)

		// Pause right after recordRestartStopped writes PhaseStopped, before
		// lines 1564-1565 release broker & project quotas.
		// recordRestartStopped calls UpdateAgentStatus(PhaseStopped), then
		// GetAgent; hooking UpdateAgentStatus(PhaseStopped) after inner commit
		// gives an exact deterministic barrier before lines 1564-1565.
		enteredAfterStopped := make(chan struct{})
		releaseRestart := make(chan struct{})
		var pausedOnce atomic.Bool

		hook.OnUpdateAgentStatus = func(hctx context.Context, id string, upd store.AgentStatusUpdate) error {
			err := s.UpdateAgentStatus(hctx, id, upd)
			if err == nil && id == agent.ID && upd.Phase == string(state.PhaseStopped) {
				if pausedOnce.CompareAndSwap(false, true) {
					close(enteredAfterStopped)
					<-releaseRestart
				}
			}
			return err
		}
		fault.Arm()

		restartCodeCh := make(chan int, 1)
		go func() {
			rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/restart", nil)
			restartCodeCh <- rec.Code
		}()

		select {
		case <-enteredAfterStopped:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for recordRestartStopped")
		}

		// Concurrent POST /start wins on the now-stopped agent.
		recStart := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/start", nil)
		require.Equal(t, http.StatusOK, recStart.Code, recStart.Body.String())
		require.Equal(t, string(state.PhaseRunning), mustGetAgent(t, s, agent.ID).Phase)

		close(releaseRestart)
		restartCode := <-restartCodeCh
		assert.Equal(t, http.StatusBadGateway, restartCode)

		assert.True(t, prepHasActiveReservation(t, s, brokerDef, agent.ID),
			"V2-3: post-claim restart failure must NOT release racing start's broker slot")
		assert.True(t, prepHasActiveReservation(t, s, projDef, agent.ID),
			"V2-3: post-claim restart failure must NOT release racing start's project slot")
	})

	t.Run("normal_restart_start_leg_failure_releases_both_slots", func(t *testing.T) {
		srv, s := testServer(t)
		srv.SetDispatcher(&prepStubDispatcher{
			onStart: func(_ context.Context, _ *store.Agent) error {
				return fmt.Errorf("start: %w", errStartRequestNotSent)
			},
		})
		brokerDef, projDef := prepQuotaSetup(t, s, 1, 1)
		agent := setupBrokerAgentInPhase(t, s, "v23-restart-normal", state.PhaseRunning)
		prepSetRunID(t, s, agent.ID, "run-restart-norm")
		prepSeedReservation(t, s, brokerDef, store.QuotaScopeBroker, agent.RuntimeBrokerID, agent.ID)
		prepSeedReservation(t, s, projDef, store.QuotaScopeProject, agent.ProjectID, agent.ID)

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/restart", nil)
		assert.Equal(t, http.StatusBadGateway, rec.Code)

		assert.False(t, prepHasActiveReservation(t, s, brokerDef, agent.ID), "broker slot must be released on uncontended restart failure")
		assert.False(t, prepHasActiveReservation(t, s, projDef, agent.ID), "project slot must be released on uncontended restart failure")
	})
}

// TestPrepS1_StopSuspendConditionalRelease_KeepsRacingStartSlots verifies all
// 6 Sweep S1 stop/suspend sites do not release a racing start's reservations.
func TestPrepS1_StopSuspendConditionalRelease_KeepsRacingStartSlots(t *testing.T) {
	t.Run("suspendAgent_keeps_racing_start_slots", func(t *testing.T) {
		srv, s, hook, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
			return &hubstorefakes.HookStore{Store: inner, Fault: f}
		})
		srv.SetDispatcher(&prepStubDispatcher{})
		brokerDef, projDef := prepQuotaSetup(t, s, 1, 1)

		agent := setupBrokerAgentInPhase(t, s, "s1-suspend", state.PhaseRunning)
		prepSetRunID(t, s, agent.ID, "run-susp-1")
		prepSeedReservation(t, s, brokerDef, store.QuotaScopeBroker, agent.RuntimeBrokerID, agent.ID)
		prepSeedReservation(t, s, projDef, store.QuotaScopeProject, agent.ProjectID, agent.ID)

		entered := make(chan struct{})
		release := make(chan struct{})
		var once atomic.Bool
		hook.OnUpdateAgentStatus = func(hctx context.Context, id string, upd store.AgentStatusUpdate) error {
			err := s.UpdateAgentStatus(hctx, id, upd)
			if err == nil && id == agent.ID && upd.Phase == string(state.PhaseSuspended) {
				if once.CompareAndSwap(false, true) {
					close(entered)
					<-release
				}
			}
			return err
		}
		fault.Arm()

		done := make(chan int, 1)
		go func() {
			rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/suspend", nil)
			done <- rec.Code
		}()

		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for suspendAgent status write")
		}

		recStart := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/start", nil)
		require.Equal(t, http.StatusOK, recStart.Code, recStart.Body.String())

		close(release)
		require.Equal(t, http.StatusOK, <-done)

		assert.True(t, prepHasActiveReservation(t, s, brokerDef, agent.ID), "suspendAgent must not release racing start's broker slot")
		assert.True(t, prepHasActiveReservation(t, s, projDef, agent.ID), "suspendAgent must not release racing start's project slot")
	})

	t.Run("post_stop_keeps_racing_start_slots", func(t *testing.T) {
		srv, s, hook, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
			return &hubstorefakes.HookStore{Store: inner, Fault: f}
		})
		srv.SetDispatcher(&prepStubDispatcher{})
		brokerDef, projDef := prepQuotaSetup(t, s, 1, 1)

		agent := setupBrokerAgentInPhase(t, s, "s1-stop", state.PhaseRunning)
		prepSetRunID(t, s, agent.ID, "run-stop-1")
		prepSeedReservation(t, s, brokerDef, store.QuotaScopeBroker, agent.RuntimeBrokerID, agent.ID)
		prepSeedReservation(t, s, projDef, store.QuotaScopeProject, agent.ProjectID, agent.ID)

		entered := make(chan struct{})
		release := make(chan struct{})
		var once atomic.Bool
		hook.OnUpdateAgentStatus = func(hctx context.Context, id string, upd store.AgentStatusUpdate) error {
			err := s.UpdateAgentStatus(hctx, id, upd)
			if err == nil && id == agent.ID && upd.Phase == string(state.PhaseStopped) {
				if once.CompareAndSwap(false, true) {
					close(entered)
					<-release
				}
			}
			return err
		}
		fault.Arm()

		done := make(chan int, 1)
		go func() {
			rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/stop", nil)
			done <- rec.Code
		}()

		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for POST /stop status write")
		}

		recStart := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/start", nil)
		require.Equal(t, http.StatusOK, recStart.Code, recStart.Body.String())

		close(release)
		require.Equal(t, http.StatusOK, <-done)

		assert.True(t, prepHasActiveReservation(t, s, brokerDef, agent.ID), "POST /stop must not release racing start's broker slot")
		assert.True(t, prepHasActiveReservation(t, s, projDef, agent.ID), "POST /stop must not release racing start's project slot")
	})

	t.Run("post_stop_already_stopped_and_never_launched_still_releases", func(t *testing.T) {
		srv, s := testServer(t)
		srv.SetDispatcher(&prepStubDispatcher{})
		brokerDef, projDef := prepQuotaSetup(t, s, 1, 1)

		for _, tc := range []struct {
			name  string
			phase state.Phase
			runID string
		}{
			{name: "already_stopped_with_run", phase: state.PhaseStopped, runID: "run-old"},
			{name: "never_launched_created_empty_run", phase: state.PhaseCreated, runID: ""},
		} {
			t.Run(tc.name, func(t *testing.T) {
				agent := setupBrokerAgentInPhase(t, s, "s1-stop-idle-"+tc.name, tc.phase)
				if tc.runID != "" {
					prepSetRunID(t, s, agent.ID, tc.runID)
				}
				prepSeedReservation(t, s, brokerDef, store.QuotaScopeBroker, agent.RuntimeBrokerID, agent.ID)
				prepSeedReservation(t, s, projDef, store.QuotaScopeProject, agent.ProjectID, agent.ID)

				rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/stop", nil)
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
				assert.False(t, prepHasActiveReservation(t, s, brokerDef, agent.ID), "broker slot must release")
				assert.False(t, prepHasActiveReservation(t, s, projDef, agent.ID), "project slot must release")
			})
		}
	})

	t.Run("stopAllAgents_keeps_racing_start_slots", func(t *testing.T) {
		srv, s, hook, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
			return &hubstorefakes.HookStore{Store: inner, Fault: f}
		})
		srv.SetDispatcher(&prepStubDispatcher{})
		brokerDef, projDef := prepQuotaSetup(t, s, 1, 1)

		agent := setupBrokerAgentInPhase(t, s, "s1-stopall", state.PhaseRunning)
		prepSetRunID(t, s, agent.ID, "run-stopall-1")
		prepSeedReservation(t, s, brokerDef, store.QuotaScopeBroker, agent.RuntimeBrokerID, agent.ID)
		prepSeedReservation(t, s, projDef, store.QuotaScopeProject, agent.ProjectID, agent.ID)

		entered := make(chan struct{})
		release := make(chan struct{})
		var once atomic.Bool
		hook.OnUpdateAgentStatus = func(hctx context.Context, id string, upd store.AgentStatusUpdate) error {
			err := s.UpdateAgentStatus(hctx, id, upd)
			if err == nil && id == agent.ID && upd.Phase == string(state.PhaseStopped) {
				if once.CompareAndSwap(false, true) {
					close(entered)
					<-release
				}
			}
			return err
		}
		fault.Arm()

		done := make(chan int, 1)
		go func() {
			rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+agent.ProjectID+"/agents/stop-all", nil)
			done <- rec.Code
		}()

		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for stopAllAgents status write")
		}

		recStart := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/start", nil)
		require.Equal(t, http.StatusOK, recStart.Code, recStart.Body.String())

		close(release)
		require.Equal(t, http.StatusOK, <-done)

		assert.True(t, prepHasActiveReservation(t, s, brokerDef, agent.ID), "stopAllAgents must not release racing start's broker slot")
		assert.True(t, prepHasActiveReservation(t, s, projDef, agent.ID), "stopAllAgents must not release racing start's project slot")
	})

	t.Run("execDispatchStop_both_branches_keep_racing_start_slots_and_release_with_stop_claim", func(t *testing.T) {
		for _, tc := range []struct {
			name            string
			containerStatus string
		}{
			{name: "stop_queued_branch", containerStatus: containerStatusStopQueued},
			{name: "stopRunStillCurrent_branch", containerStatus: "stopped"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ctx := context.Background()
				srv, s, hook, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
					return &hubstorefakes.HookStore{Store: inner, Fault: f}
				})
				srv.SetDispatcher(&prepStubDispatcher{})
				brokerDef, projDef := prepQuotaSetup(t, s, 1, 1)

				agent := setupBrokerAgentInPhase(t, s, "s1-execstop-"+tc.name, state.PhaseStopped)
				prepSetRunID(t, s, agent.ID, "run-qstop-1")
				require.NoError(t, s.UpdateAgentStatus(ctx, agent.ID, store.AgentStatusUpdate{
					Phase:           string(state.PhaseStopped),
					ContainerStatus: tc.containerStatus,
				}))
				intentAt, err := srv.recordRunIntent(ctx, mustGetAgent(t, s, agent.ID), store.RunIntentStopped)
				require.NoError(t, err)
				prepSeedReservation(t, s, brokerDef, store.QuotaScopeBroker, agent.RuntimeBrokerID, agent.ID)
				prepSeedReservation(t, s, projDef, store.QuotaScopeProject, agent.ProjectID, agent.ID)

				// Force claimQueuedStop to fall back to intent-only (matching
				// reconcile.go:459), then pause right after the status/run check
				// before the quota release so a racing POST /start wins.
				entered := make(chan struct{})
				release := make(chan struct{})
				var once atomic.Bool
				var failClaim atomic.Bool
				failClaim.Store(true)
				hook.OnClaimAgentStop = func(hctx context.Context, agentID, owner string, intentAt time.Time, ttl time.Duration) (store.StartClaim, error) {
					if failClaim.Load() {
						return store.StartClaim{}, errors.New("injected claim fallback")
					}
					return s.ClaimAgentStop(hctx, agentID, owner, intentAt, ttl)
				}
				if tc.containerStatus == containerStatusStopQueued {
					hook.OnUpdateAgentStatus = func(hctx context.Context, id string, upd store.AgentStatusUpdate) error {
						err := s.UpdateAgentStatus(hctx, id, upd)
						if err == nil && id == agent.ID && upd.ContainerStatus == "stopped" {
							if once.CompareAndSwap(false, true) {
								close(entered)
								<-release
							}
						}
						return err
					}
				} else {
					var getCount atomic.Int32
					hook.OnGetAgent = func(hctx context.Context, id string) (*store.Agent, error) {
						got, err := s.GetAgent(hctx, id)
						// First GetAgent is resolveDispatchAgent; second is stopRunStillCurrent.
						if err == nil && id == agent.ID && getCount.Add(1) == 2 {
							if once.CompareAndSwap(false, true) {
								close(entered)
								<-release
							}
						}
						return got, err
					}
				}
				fault.Arm()

				args, err := MarshalDispatchArgs(StopDispatchArgs{
					IntentAt: &intentAt,
					RunID:    "run-qstop-1",
				})
				require.NoError(t, err)

				errCh := make(chan error, 1)
				go func() {
					_, derr := srv.execDispatchStop(ctx, store.BrokerDispatch{
						ID:        tid("disp-s1-" + tc.name),
						BrokerID:  agent.RuntimeBrokerID,
						AgentID:   agent.ID,
						AgentSlug: agent.Slug,
						ProjectID: agent.ProjectID,
						Op:        "stop",
						Args:      args,
					})
					errCh <- derr
				}()

				select {
				case <-entered:
				case <-time.After(5 * time.Second):
					t.Fatal("timed out waiting for execDispatchStop barrier")
				}

				failClaim.Store(false)
				recStart := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/start", nil)
				require.Equal(t, http.StatusOK, recStart.Code, recStart.Body.String())

				close(release)
				require.NoError(t, <-errCh)

				assert.True(t, prepHasActiveReservation(t, s, brokerDef, agent.ID), "execDispatchStop (%s) must not release racing start's broker slot", tc.name)
				assert.True(t, prepHasActiveReservation(t, s, projDef, agent.ID), "execDispatchStop (%s) must not release racing start's project slot", tc.name)
			})
		}

		t.Run("normal_queued_stop_with_StartClaimStop_releases_both_slots", func(t *testing.T) {
			ctx := context.Background()
			srv, s := testServer(t)
			srv.SetDispatcher(&prepStubDispatcher{})
			brokerDef, projDef := prepQuotaSetup(t, s, 1, 1)

			agent := setupBrokerAgentInPhase(t, s, "s1-execstop-norm", state.PhaseStopped)
			prepSetRunID(t, s, agent.ID, "run-qstop-norm")
			require.NoError(t, s.UpdateAgentStatus(ctx, agent.ID, store.AgentStatusUpdate{
				Phase:           string(state.PhaseStopped),
				ContainerStatus: containerStatusStopQueued,
			}))
			intentAt, err := srv.recordRunIntent(ctx, mustGetAgent(t, s, agent.ID), store.RunIntentStopped)
			require.NoError(t, err)
			prepSeedReservation(t, s, brokerDef, store.QuotaScopeBroker, agent.RuntimeBrokerID, agent.ID)
			prepSeedReservation(t, s, projDef, store.QuotaScopeProject, agent.ProjectID, agent.ID)

			args, err := MarshalDispatchArgs(StopDispatchArgs{IntentAt: &intentAt, RunID: "run-qstop-norm"})
			require.NoError(t, err)
			_, err = srv.execDispatchStop(ctx, store.BrokerDispatch{
				ID: tid("disp-s1-norm"), BrokerID: agent.RuntimeBrokerID, AgentID: agent.ID,
				AgentSlug: agent.Slug, ProjectID: agent.ProjectID, Op: "stop", Args: args,
			})
			require.NoError(t, err)

			assert.False(t, prepHasActiveReservation(t, s, brokerDef, agent.ID), "normal queued stop under StartClaimStop must release broker slot")
			assert.False(t, prepHasActiveReservation(t, s, projDef, agent.ID), "normal queued stop under StartClaimStop must release project slot")
		})
	})

	t.Run("stopHeldAgent_keeps_racing_start_slots", func(t *testing.T) {
		ctx := context.Background()
		srv, s, hook, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
			return &hubstorefakes.HookStore{Store: inner, Fault: f}
		})
		srv.SetDispatcher(&prepStubDispatcher{})
		brokerDef, projDef := prepQuotaSetup(t, s, 1, 1)

		agent := setupBrokerAgentInPhase(t, s, "s1-held", state.PhaseRunning)
		prepSetRunID(t, s, agent.ID, "run-held-1")
		prepSeedReservation(t, s, brokerDef, store.QuotaScopeBroker, agent.RuntimeBrokerID, agent.ID)
		prepSeedReservation(t, s, projDef, store.QuotaScopeProject, agent.ProjectID, agent.ID)

		entered := make(chan struct{})
		release := make(chan struct{})
		var once atomic.Bool
		hook.OnUpdateAgentStatus = func(hctx context.Context, id string, upd store.AgentStatusUpdate) error {
			err := s.UpdateAgentStatus(hctx, id, upd)
			if err == nil && id == agent.ID && (upd.Phase == string(state.PhaseSuspended) || upd.Phase == string(state.PhaseStopped)) {
				if once.CompareAndSwap(false, true) {
					close(entered)
					<-release
				}
			}
			return err
		}
		fault.Arm()

		errCh := make(chan error, 1)
		go func() {
			errCh <- srv.stopHeldAgent(ctx, agent.ID, 1)
		}()

		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for stopHeldAgent status write")
		}

		recStart := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/start", nil)
		require.Equal(t, http.StatusOK, recStart.Code, recStart.Body.String())

		close(release)
		require.NoError(t, <-errCh)

		assert.True(t, prepHasActiveReservation(t, s, brokerDef, agent.ID), "stopHeldAgent must not release racing start's broker slot")
		assert.True(t, prepHasActiveReservation(t, s, projDef, agent.ID), "stopHeldAgent must not release racing start's project slot")
	})

	t.Run("completeAutoSuspendRecord_keeps_racing_start_slots", func(t *testing.T) {
		ctx := context.Background()
		srv, s, hook, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
			return &hubstorefakes.HookStore{Store: inner, Fault: f}
		})
		srv.SetDispatcher(&prepStubDispatcher{})
		brokerDef, projDef := prepQuotaSetup(t, s, 1, 1)

		agent := setupBrokerAgentInPhase(t, s, "s1-autosusp", state.PhaseSuspended)
		prepSetRunID(t, s, agent.ID, "run-autosusp-1")
		prepSeedReservation(t, s, brokerDef, store.QuotaScopeBroker, agent.RuntimeBrokerID, agent.ID)
		prepSeedReservation(t, s, projDef, store.QuotaScopeProject, agent.ProjectID, agent.ID)

		// Pause inside completeAutoSuspendRecord right after
		// RevokeAgentCredentialsByAgent and before the quota release while a
		// racing POST /start starts the agent.
		entered := make(chan struct{})
		release := make(chan struct{})
		var once atomic.Bool
		hook.OnRevokeAgentCredentialsByAgent = func(hctx context.Context, agentID, revokedBy, reason string) (int, error) {
			n, err := s.RevokeAgentCredentialsByAgent(hctx, agentID, revokedBy, reason)
			if agentID == agent.ID {
				if once.CompareAndSwap(false, true) {
					close(entered)
					<-release
				}
			}
			return n, err
		}
		fault.Arm()

		done := make(chan struct{})
		go func() {
			defer close(done)
			srv.completeAutoSuspendRecord(ctx, mustGetAgent(t, s, agent.ID), "run-autosusp-1", state.SuspendReasonIdle)
		}()

		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for completeAutoSuspendRecord")
		}

		recStart := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/start", nil)
		require.Equal(t, http.StatusOK, recStart.Code, recStart.Body.String())

		close(release)
		<-done

		assert.True(t, prepHasActiveReservation(t, s, brokerDef, agent.ID), "completeAutoSuspendRecord must not release racing start's broker slot")
		assert.True(t, prepHasActiveReservation(t, s, projDef, agent.ID), "completeAutoSuspendRecord must not release racing start's project slot")
	})
}

// TestPrepV3_1_ReleaseSupersededClaim_FreesBothSlotsAndProtectsRacingStart
// verifies reviewer finding V3-1 (pkg/hub/start_claim.go:1316-1318): stopping
// or suspending an agent that holds a superseded start claim (including a
// stuck StartClaimUnconfirmed agent) must immediately free BOTH broker and
// project reservations once ReleaseSupersededStart clears the claim, AND must
// not release a racing start's slots if another start claims the agent right
// after ReleaseSupersededStart.
func TestPrepV3_1_ReleaseSupersededClaim_FreesBothSlotsAndProtectsRacingStart(t *testing.T) {
	t.Run("post_stop_stuck_unconfirmed_agent_frees_both_slots_at_cap_1", func(t *testing.T) {
		ctx := context.Background()
		srv, s := testServer(t)
		srv.SetDispatcher(&prepStubDispatcher{})
		brokerDef, projDef := prepQuotaSetup(t, s, 1, 1)

		agentA := setupBrokerAgentInPhase(t, s, "v31-stop", state.PhaseStarting)
		prepSetRunID(t, s, agentA.ID, "run-unconf-1")
		claim, err := s.ClaimAgentStart(ctx, agentA.ID, "op-unconf-1", store.StartClaimUser, "", time.Minute)
		require.NoError(t, err)
		prepMarkUnconfirmed(t, s, agentA.ID, claim.ID, "op-unconf-1")
		prepSeedReservation(t, s, brokerDef, store.QuotaScopeBroker, agentA.RuntimeBrokerID, agentA.ID)
		prepSeedReservation(t, s, projDef, store.QuotaScopeProject, agentA.ProjectID, agentA.ID)

		recStop := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agentA.ID+"/stop", nil)
		require.Equal(t, http.StatusOK, recStop.Code, recStop.Body.String())

		afterA := mustGetAgent(t, s, agentA.ID)
		assert.Equal(t, string(state.PhaseStopped), afterA.Phase)
		assert.Empty(t, afterA.StartClaimID)
		assert.False(t, prepHasActiveReservation(t, s, brokerDef, agentA.ID), "V3-1: broker slot must be freed immediately after superseded claim clears")
		assert.False(t, prepHasActiveReservation(t, s, projDef, agentA.ID), "V3-1: project slot must be freed immediately after superseded claim clears")

		// Second agent on same cap=1 broker & project must start with 200 (not 429).
		agentB := prepCreateSiblingAgent(t, s, "v31-stop-b", agentA.ProjectID, agentA.RuntimeBrokerID, state.PhaseStopped)
		recB := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agentB.ID+"/start", nil)
		assert.Equal(t, http.StatusOK, recB.Code, recB.Body.String())
	})

	t.Run("post_suspend_superseded_claim_frees_both_slots", func(t *testing.T) {
		ctx := context.Background()
		srv, s := testServer(t)
		srv.SetDispatcher(&prepStubDispatcher{})
		brokerDef, projDef := prepQuotaSetup(t, s, 1, 1)

		agentA := setupBrokerAgentInPhase(t, s, "v31-susp", state.PhaseRunning)
		prepSetRunID(t, s, agentA.ID, "run-unconf-susp")
		claim, err := s.ClaimAgentStart(ctx, agentA.ID, "op-unconf-susp", store.StartClaimUser, "", time.Minute)
		require.NoError(t, err)
		prepMarkUnconfirmed(t, s, agentA.ID, claim.ID, "op-unconf-susp")
		prepSeedReservation(t, s, brokerDef, store.QuotaScopeBroker, agentA.RuntimeBrokerID, agentA.ID)
		prepSeedReservation(t, s, projDef, store.QuotaScopeProject, agentA.ProjectID, agentA.ID)

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agentA.ID+"/suspend", nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		afterA := mustGetAgent(t, s, agentA.ID)
		assert.Equal(t, string(state.PhaseSuspended), afterA.Phase)
		assert.Empty(t, afterA.StartClaimID)
		assert.False(t, prepHasActiveReservation(t, s, brokerDef, agentA.ID), "V3-1: suspend must free broker slot")
		assert.False(t, prepHasActiveReservation(t, s, projDef, agentA.ID), "V3-1: suspend must free project slot")
	})

	t.Run("stop_all_superseded_claim_frees_both_slots", func(t *testing.T) {
		ctx := context.Background()
		srv, s := testServer(t)
		srv.SetDispatcher(&prepStubDispatcher{})
		brokerDef, projDef := prepQuotaSetup(t, s, 1, 1)

		agentA := setupBrokerAgentInPhase(t, s, "v31-stopall", state.PhaseRunning)
		prepSetRunID(t, s, agentA.ID, "run-unconf-all")
		claim, err := s.ClaimAgentStart(ctx, agentA.ID, "op-unconf-all", store.StartClaimUser, "", time.Minute)
		require.NoError(t, err)
		prepMarkUnconfirmed(t, s, agentA.ID, claim.ID, "op-unconf-all")
		prepSeedReservation(t, s, brokerDef, store.QuotaScopeBroker, agentA.RuntimeBrokerID, agentA.ID)
		prepSeedReservation(t, s, projDef, store.QuotaScopeProject, agentA.ProjectID, agentA.ID)

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+agentA.ProjectID+"/agents/stop-all", nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		afterA := mustGetAgent(t, s, agentA.ID)
		assert.Equal(t, string(state.PhaseStopped), afterA.Phase)
		assert.Empty(t, afterA.StartClaimID)
		assert.False(t, prepHasActiveReservation(t, s, brokerDef, agentA.ID), "V3-1: stop-all must free broker slot")
		assert.False(t, prepHasActiveReservation(t, s, projDef, agentA.ID), "V3-1: stop-all must free project slot")
	})

	t.Run("execDispatchStop_superseded_claim_frees_both_slots", func(t *testing.T) {
		ctx := context.Background()
		srv, s := testServer(t)
		srv.SetDispatcher(&prepStubDispatcher{})
		brokerDef, projDef := prepQuotaSetup(t, s, 1, 1)

		agentA := setupBrokerAgentInPhase(t, s, "v31-execstop", state.PhaseStopped)
		prepSetRunID(t, s, agentA.ID, "run-unconf-qstop")
		require.NoError(t, s.UpdateAgentStatus(ctx, agentA.ID, store.AgentStatusUpdate{
			Phase:           string(state.PhaseStopped),
			ContainerStatus: containerStatusStopQueued,
		}))
		claim, err := s.ClaimAgentStart(ctx, agentA.ID, "op-unconf-qstop", store.StartClaimUser, "", time.Minute)
		require.NoError(t, err)
		prepMarkUnconfirmed(t, s, agentA.ID, claim.ID, "op-unconf-qstop")
		intentAt, err := srv.recordRunIntent(ctx, mustGetAgent(t, s, agentA.ID), store.RunIntentStopped)
		require.NoError(t, err)
		prepSeedReservation(t, s, brokerDef, store.QuotaScopeBroker, agentA.RuntimeBrokerID, agentA.ID)
		prepSeedReservation(t, s, projDef, store.QuotaScopeProject, agentA.ProjectID, agentA.ID)

		args, err := MarshalDispatchArgs(StopDispatchArgs{
			IntentAt:        &intentAt,
			SupersedesClaim: claim.ID,
			RunID:           "run-unconf-qstop",
		})
		require.NoError(t, err)
		_, err = srv.execDispatchStop(ctx, store.BrokerDispatch{
			ID: tid("disp-v31"), BrokerID: agentA.RuntimeBrokerID, AgentID: agentA.ID,
			AgentSlug: agentA.Slug, ProjectID: agentA.ProjectID, Op: "stop", Args: args,
		})
		require.NoError(t, err)

		afterA := mustGetAgent(t, s, agentA.ID)
		assert.Empty(t, afterA.StartClaimID)
		assert.False(t, prepHasActiveReservation(t, s, brokerDef, agentA.ID), "V3-1: execDispatchStop must free broker slot")
		assert.False(t, prepHasActiveReservation(t, s, projDef, agentA.ID), "V3-1: execDispatchStop must free project slot")
	})

	t.Run("auto_suspend_superseded_claim_frees_both_slots", func(t *testing.T) {
		ctx := context.Background()
		srv, s := testServer(t)
		disp := &prepStubDispatcher{}
		srv.SetDispatcher(disp)
		brokerDef, projDef := prepQuotaSetup(t, s, 1, 1)

		agentA := setupBrokerAgentInPhase(t, s, "v31-autosusp", state.PhaseRunning)
		prepSetRunID(t, s, agentA.ID, "run-unconf-auto")
		agentA = mustGetAgent(t, s, agentA.ID)
		agentA.Activity = string(state.ActivityStalled)
		require.NoError(t, s.UpdateAgent(ctx, agentA))
		require.NoError(t, s.UpdateAgentStatus(ctx, agentA.ID, store.AgentStatusUpdate{Activity: string(state.ActivityStalled)}))
		claim, err := s.ClaimAgentStart(ctx, agentA.ID, "op-unconf-auto", store.StartClaimUser, "", time.Minute)
		require.NoError(t, err)
		prepMarkUnconfirmed(t, s, agentA.ID, claim.ID, "op-unconf-auto")
		prepSeedReservation(t, s, brokerDef, store.QuotaScopeBroker, agentA.RuntimeBrokerID, agentA.ID)
		prepSeedReservation(t, s, projDef, store.QuotaScopeProject, agentA.ProjectID, agentA.ID)

		ok := srv.autoSuspendAgent(ctx, disp, mustGetAgent(t, s, agentA.ID), state.SuspendReasonStalled)
		require.True(t, ok)

		afterA := mustGetAgent(t, s, agentA.ID)
		assert.Equal(t, string(state.PhaseSuspended), afterA.Phase)
		assert.Empty(t, afterA.StartClaimID)
		assert.False(t, prepHasActiveReservation(t, s, brokerDef, agentA.ID), "V3-1: autoSuspendAgent must free broker slot")
		assert.False(t, prepHasActiveReservation(t, s, projDef, agentA.ID), "V3-1: autoSuspendAgent must free project slot")
	})

	t.Run("racing_start_after_release_superseded_start_keeps_both_slots", func(t *testing.T) {
		ctx := context.Background()
		srv, s, hook, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
			return &hubstorefakes.HookStore{Store: inner, Fault: f}
		})
		srv.SetDispatcher(&prepStubDispatcher{})
		brokerDef, projDef := prepQuotaSetup(t, s, 1, 1)

		agentA := setupBrokerAgentInPhase(t, s, "v31-race", state.PhaseStopped)
		prepSetRunID(t, s, agentA.ID, "run-v31-old")
		claim, err := s.ClaimAgentStart(ctx, agentA.ID, "op-v31-old", store.StartClaimUser, "", time.Minute)
		require.NoError(t, err)
		prepMarkUnconfirmed(t, s, agentA.ID, claim.ID, "op-v31-old")
		intentAt, err := srv.recordRunIntent(ctx, mustGetAgent(t, s, agentA.ID), store.RunIntentStopped)
		require.NoError(t, err)
		prepSeedReservation(t, s, brokerDef, store.QuotaScopeBroker, agentA.RuntimeBrokerID, agentA.ID)
		prepSeedReservation(t, s, projDef, store.QuotaScopeProject, agentA.ProjectID, agentA.ID)

		entered := make(chan struct{})
		release := make(chan struct{})
		var once atomic.Bool
		hook.OnReleaseSupersededStart = func(hctx context.Context, agentID, claimID string, stopIntentAt time.Time) (bool, error) {
			rel, err := s.ReleaseSupersededStart(hctx, agentID, claimID, stopIntentAt)
			if err == nil && rel && agentID == agentA.ID {
				if once.CompareAndSwap(false, true) {
					close(entered)
					<-release
				}
			}
			return rel, err
		}
		fault.Arm()

		done := make(chan struct{})
		go func() {
			defer close(done)
			srv.releaseSupersededClaim(ctx, agentA.ID, claim.ID, intentAt)
		}()

		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for ReleaseSupersededStart")
		}

		// Right after ReleaseSupersededStart cleared the superseded claim, a
		// racing POST /start claims agentA and launches it.
		recStart := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agentA.ID+"/start", nil)
		require.Equal(t, http.StatusOK, recStart.Code, recStart.Body.String())

		close(release)
		<-done

		assert.True(t, prepHasActiveReservation(t, s, brokerDef, agentA.ID),
			"V3-1: releaseSupersededClaim idle cleanup must NOT release racing start's broker slot")
		assert.True(t, prepHasActiveReservation(t, s, projDef, agentA.ID),
			"V3-1: releaseSupersededClaim idle cleanup must NOT release racing start's project slot")
	})
}
