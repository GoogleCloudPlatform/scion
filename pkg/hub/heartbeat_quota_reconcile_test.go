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
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newHeartbeatQuotaAgent(
	t *testing.T,
	s store.Store,
	broker *store.RuntimeBroker,
	project *store.Project,
	slug string,
	phase state.Phase,
	runtime string,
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
		Runtime:         runtime,
		CreatedBy:       tid("user-hb-quota"),
	}
	require.NoError(t, s.CreateAgent(ctx, ag))
	if runID != "" {
		_, err := s.SetAgentRunID(ctx, ag.ID, runID, nil)
		require.NoError(t, err)
		ag.RunID = runID
	}
	return ag
}

func reserveProjectSlotForHeartbeatTest(t *testing.T, s store.Store, project *store.Project, agent *store.Agent) {
	t.Helper()
	ctx := context.Background()
	def, err := s.GetLimitDefinitionByName(ctx, store.LimitMaxAgentsPerProject)
	require.NoError(t, err)
	subject := agent.CreatedBy
	if subject == "" {
		subject = tid("user-hb-quota")
	}
	_, err = s.CreateUsageReservation(ctx, &store.UsageReservation{
		LimitDefinitionID: def.ID,
		SubjectID:         subject,
		ScopeType:         store.QuotaScopeProject,
		ScopeID:           project.ID,
		ResourceID:        agent.ID,
		Reserved:          1,
	})
	require.NoError(t, err)
}

func sendSingleAgentHeartbeat(t *testing.T, srv *Server, broker *store.RuntimeBroker, project *store.Project, hb brokerAgentHeartbeat) {
	t.Helper()
	rec := doRequest(t, srv, http.MethodPost, "/api/v1/runtime-brokers/"+broker.ID+"/heartbeat", brokerHeartbeatRequest{
		Status: store.BrokerStatusOnline,
		Projects: []brokerProjectHeartbeat{{
			ProjectID:  project.ID,
			AgentCount: 1,
			Agents:     []brokerAgentHeartbeat{hb},
		}},
	})
	require.Equal(t, http.StatusOK, rec.Code, "heartbeat body: %s", rec.Body.String())
}

// TestHeartbeatQuotaReconcile_ReincarnationClaimedBeforeWrite pins ptone/scion#5788:
// when a reincarnation is claimed between the heartbeat handler's read of the
// agent and its UpdateAgentStatus write, Guard 0b drops the phase change on the
// locked row. Neither per-broker nor per-project quota reservations may be
// released or created for the dropped phase.
func TestHeartbeatQuotaReconcile_ReincarnationClaimedBeforeWrite(t *testing.T) {
	t.Run("counted-to-not-counted-keeps-reservations", func(t *testing.T) {
		ctx := context.Background()
		var injected bool
		srv, s, _, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
			return &hubstorefakes.HookStore{
				Store: inner,
				Fault: f,
				OnUpdateAgentStatus: func(ctx context.Context, id string, status store.AgentStatusUpdate) error {
					if !injected {
						injected = true
						cur, err := inner.GetAgent(ctx, id)
						require.NoError(t, err)
						cur.ReincarnationState = store.ReincarnationStateStopping
						require.NoError(t, inner.UpdateAgent(ctx, cur))
					}
					return inner.UpdateAgentStatus(ctx, id, status)
				},
			}
		})

		broker, project := newQuotaTestBrokerAndProject(t, s, "hb-reinc-drop-rel")
		ag := newHeartbeatQuotaAgent(t, s, broker, project, "hb-reinc-drop-rel", state.PhaseRunning, "", "run-1")
		reserveBrokerSlot(t, s, broker, ag.ID)
		reserveProjectSlotForHeartbeatTest(t, s, project, ag)
		require.True(t, hasReservation(t, s, store.LimitMaxAgentsPerBroker, ag.ID))
		require.True(t, hasReservation(t, s, store.LimitMaxAgentsPerProject, ag.ID))

		fault.Arm()
		sendSingleAgentHeartbeat(t, srv, broker, project, brokerAgentHeartbeat{
			Slug:            ag.Slug,
			Phase:           string(state.PhaseStopped),
			ContainerStatus: "exited",
			RunID:           "run-1",
		})
		require.True(t, injected, "UpdateAgentStatus hook must fire")

		got, err := s.GetAgent(ctx, ag.ID)
		require.NoError(t, err)
		assert.Equal(t, string(state.PhaseRunning), got.Phase, "Guard 0b must drop phase change")
		assert.True(t, hasReservation(t, s, store.LimitMaxAgentsPerBroker, ag.ID),
			"broker reservation must stay active when Guard 0b drops phase change")
		assert.True(t, hasReservation(t, s, store.LimitMaxAgentsPerProject, ag.ID),
			"project reservation must stay active when Guard 0b drops phase change")
	})

	t.Run("not-counted-to-counted-does-not-reserve", func(t *testing.T) {
		ctx := context.Background()
		var injected bool
		srv, s, _, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
			return &hubstorefakes.HookStore{
				Store: inner,
				Fault: f,
				OnUpdateAgentStatus: func(ctx context.Context, id string, status store.AgentStatusUpdate) error {
					if !injected {
						injected = true
						cur, err := inner.GetAgent(ctx, id)
						require.NoError(t, err)
						cur.ReincarnationState = store.ReincarnationStateStopping
						require.NoError(t, inner.UpdateAgent(ctx, cur))
					}
					return inner.UpdateAgentStatus(ctx, id, status)
				},
			}
		})

		broker, project := newQuotaTestBrokerAndProject(t, s, "hb-reinc-drop-res")
		ag := newHeartbeatQuotaAgent(t, s, broker, project, "hb-reinc-drop-res", state.PhaseCreated, "", "run-1")
		require.False(t, hasReservation(t, s, store.LimitMaxAgentsPerBroker, ag.ID))
		require.False(t, hasReservation(t, s, store.LimitMaxAgentsPerProject, ag.ID))

		fault.Arm()
		sendSingleAgentHeartbeat(t, srv, broker, project, brokerAgentHeartbeat{
			Slug:            ag.Slug,
			Phase:           string(state.PhaseRunning),
			ContainerStatus: "running",
			RunID:           "run-1",
		})
		require.True(t, injected, "UpdateAgentStatus hook must fire")

		got, err := s.GetAgent(ctx, ag.ID)
		require.NoError(t, err)
		assert.Equal(t, string(state.PhaseCreated), got.Phase, "Guard 0b must drop phase change")
		assert.False(t, hasReservation(t, s, store.LimitMaxAgentsPerBroker, ag.ID),
			"broker reservation must not be created when Guard 0b drops phase change")
		assert.False(t, hasReservation(t, s, store.LimitMaxAgentsPerProject, ag.ID),
			"project reservation must not be created when Guard 0b drops phase change")
	})
}

// TestHeartbeatQuotaReconcile_UpdateErrorKeepsReservations verifies that when
// UpdateAgentStatus fails with a store error, neither broker nor project
// reservations are released for a phase that was never committed.
func TestHeartbeatQuotaReconcile_UpdateErrorKeepsReservations(t *testing.T) {
	errInjected := errors.New("injected update status failure")
	var failed bool
	srv, s, _, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
		return &hubstorefakes.HookStore{
			Store: inner,
			Fault: f,
			OnUpdateAgentStatus: func(ctx context.Context, id string, status store.AgentStatusUpdate) error {
				failed = true
				return errInjected
			},
		}
	})

	broker, project := newQuotaTestBrokerAndProject(t, s, "hb-upd-err")
	ag := newHeartbeatQuotaAgent(t, s, broker, project, "hb-upd-err", state.PhaseRunning, "", "run-1")
	reserveBrokerSlot(t, s, broker, ag.ID)
	reserveProjectSlotForHeartbeatTest(t, s, project, ag)

	fault.Arm()
	sendSingleAgentHeartbeat(t, srv, broker, project, brokerAgentHeartbeat{
		Slug:            ag.Slug,
		Phase:           string(state.PhaseStopped),
		ContainerStatus: "exited",
		RunID:           "run-1",
	})
	require.True(t, failed, "UpdateAgentStatus hook must fire")

	assert.True(t, hasReservation(t, s, store.LimitMaxAgentsPerBroker, ag.ID),
		"broker reservation must stay active when UpdateAgentStatus fails")
	assert.True(t, hasReservation(t, s, store.LimitMaxAgentsPerProject, ag.ID),
		"project reservation must stay active when UpdateAgentStatus fails")
}

// TestHeartbeatQuotaReconcile_NotCountedGuardsPostWriteRace verifies that the
// post-write release sets NotCounted: true: if a concurrent writer moves the
// row back to PhaseRunning on the same RunID (with no start claim) between
// UpdateAgentStatus and ReleaseReservationIfAgent, neither broker nor project
// reservation is released.
func TestHeartbeatQuotaReconcile_NotCountedGuardsPostWriteRace(t *testing.T) {
	ctx := context.Background()
	var raced bool
	srv, s, _, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
		return &hubstorefakes.HookStore{
			Store: inner,
			Fault: f,
			OnReleaseReservationIfAgent: func(ctx context.Context, limitDefinitionID, agentID string, cond store.AgentReleaseCond) (bool, error) {
				if !raced {
					raced = true
					require.NoError(t, inner.UpdateAgentStatus(ctx, agentID, store.AgentStatusUpdate{
						Phase: string(state.PhaseRunning),
					}))
				}
				return inner.ReleaseReservationIfAgent(ctx, limitDefinitionID, agentID, cond)
			},
		}
	})

	broker, project := newQuotaTestBrokerAndProject(t, s, "hb-postwrite-race")
	ag := newHeartbeatQuotaAgent(t, s, broker, project, "hb-postwrite-race", state.PhaseRunning, "", "run-1")
	reserveBrokerSlot(t, s, broker, ag.ID)
	reserveProjectSlotForHeartbeatTest(t, s, project, ag)

	fault.Arm()
	sendSingleAgentHeartbeat(t, srv, broker, project, brokerAgentHeartbeat{
		Slug:            ag.Slug,
		Phase:           string(state.PhaseStopped),
		ContainerStatus: "exited",
		RunID:           "run-1",
	})
	require.True(t, raced, "ReleaseReservationIfAgent hook must fire")

	got, err := s.GetAgent(ctx, ag.ID)
	require.NoError(t, err)
	assert.Equal(t, string(state.PhaseRunning), got.Phase)
	assert.True(t, hasReservation(t, s, store.LimitMaxAgentsPerBroker, ag.ID),
		"NotCounted must protect running row's broker reservation")
	assert.True(t, hasReservation(t, s, store.LimitMaxAgentsPerProject, ag.ID),
		"NotCounted must protect running row's project reservation")
}

// TestHeartbeatQuotaReconcile_NormalTransitions confirms that post-write
// reconciliation still releases on counted -> not-counted, reserves on
// not-counted -> counted, and releases when halt evidence upgrades a running
// row reporting PhaseStopped to PhaseHalted.
func TestHeartbeatQuotaReconcile_NormalTransitions(t *testing.T) {
	t.Run("running-to-stopped-releases", func(t *testing.T) {
		srv, s := testServer(t)
		broker, project := newQuotaTestBrokerAndProject(t, s, "hb-norm-stop")
		ag := newHeartbeatQuotaAgent(t, s, broker, project, "hb-norm-stop", state.PhaseRunning, "", "run-1")
		reserveBrokerSlot(t, s, broker, ag.ID)
		reserveProjectSlotForHeartbeatTest(t, s, project, ag)

		sendSingleAgentHeartbeat(t, srv, broker, project, brokerAgentHeartbeat{
			Slug:            ag.Slug,
			Phase:           string(state.PhaseStopped),
			ContainerStatus: "exited",
			RunID:           "run-1",
		})

		assert.Equal(t, string(state.PhaseStopped), getAgent(t, s, ag.ID).Phase)
		assert.False(t, hasReservation(t, s, store.LimitMaxAgentsPerBroker, ag.ID))
		assert.False(t, hasReservation(t, s, store.LimitMaxAgentsPerProject, ag.ID))
	})

	t.Run("created-to-running-reserves", func(t *testing.T) {
		srv, s := testServer(t)
		broker, project := newQuotaTestBrokerAndProject(t, s, "hb-norm-run")
		ag := newHeartbeatQuotaAgent(t, s, broker, project, "hb-norm-run", state.PhaseCreated, "", "run-1")

		sendSingleAgentHeartbeat(t, srv, broker, project, brokerAgentHeartbeat{
			Slug:            ag.Slug,
			Phase:           string(state.PhaseRunning),
			ContainerStatus: "running",
			RunID:           "run-1",
		})

		assert.Equal(t, string(state.PhaseRunning), getAgent(t, s, ag.ID).Phase)
		assert.True(t, hasReservation(t, s, store.LimitMaxAgentsPerBroker, ag.ID))
		assert.True(t, hasReservation(t, s, store.LimitMaxAgentsPerProject, ag.ID))
	})

	t.Run("halt-upgrade-releases", func(t *testing.T) {
		ctx := context.Background()
		srv, s := testServer(t)
		broker, project := newQuotaTestBrokerAndProject(t, s, "hb-norm-halt")
		ag := newHeartbeatQuotaAgent(t, s, broker, project, "hb-norm-halt", state.PhaseRunning, "docker", "run-1")
		_, err := s.SetRunIntent(ctx, ag.ID, store.RunIntentRunning)
		require.NoError(t, err)
		reserveBrokerSlot(t, s, broker, ag.ID)
		reserveProjectSlotForHeartbeatTest(t, s, project, ag)

		sendSingleAgentHeartbeat(t, srv, broker, project, brokerAgentHeartbeat{
			Slug:       ag.Slug,
			Phase:      string(state.PhaseStopped),
			ExitReason: string(state.ExitReasonPreempted),
			RunID:      "run-1",
		})

		assert.Equal(t, string(state.PhaseHalted), getAgent(t, s, ag.ID).Phase)
		assert.False(t, hasReservation(t, s, store.LimitMaxAgentsPerBroker, ag.ID))
		assert.False(t, hasReservation(t, s, store.LimitMaxAgentsPerProject, ag.ID))
	})
}

// TestHeartbeatQuotaReconcile_ConcurrentPhaseAndRunIDChange verifies that
// handleBrokerHeartbeat passes the locked row's statusResult.PriorPhase and
// statusResult.RunID (not the stale pre-read agent.Phase / agent.RunID) to
// reconcile*QuotaAfterPhaseWrite: if a concurrent writer moves created ->
// running with a new RunID between GetAgentBySlug and UpdateAgentStatus, a
// run-less stopped heartbeat must still release both reservations.
func TestHeartbeatQuotaReconcile_ConcurrentPhaseAndRunIDChange(t *testing.T) {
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
						Phase: string(state.PhaseRunning),
					}))
					_, err := inner.SetAgentRunID(ctx, id, "run-2", nil)
					require.NoError(t, err)
					reserveBrokerSlot(t, inner, broker, id)
					reserveProjectSlotForHeartbeatTest(t, inner, project, ag)
				}
				return inner.UpdateAgentStatus(ctx, id, status)
			},
		}
	})

	broker, project = newQuotaTestBrokerAndProject(t, s, "hb-conc-phase-run")
	ag = newHeartbeatQuotaAgent(t, s, broker, project, "hb-conc-phase-run", state.PhaseCreated, "", "run-1")

	fault.Arm()
	sendSingleAgentHeartbeat(t, srv, broker, project, brokerAgentHeartbeat{
		Slug:            ag.Slug,
		Phase:           string(state.PhaseStopped),
		ContainerStatus: "exited",
		RunID:           "",
	})
	require.True(t, injected, "UpdateAgentStatus hook must fire")

	got, err := s.GetAgent(ctx, ag.ID)
	require.NoError(t, err)
	assert.Equal(t, string(state.PhaseStopped), got.Phase)
	assert.Equal(t, "run-2", got.RunID)
	assert.False(t, hasReservation(t, s, store.LimitMaxAgentsPerBroker, ag.ID),
		"broker reservation must be released using locked-row PriorPhase and RunID")
	assert.False(t, hasReservation(t, s, store.LimitMaxAgentsPerProject, ag.ID),
		"project reservation must be released using locked-row PriorPhase and RunID")
}

// TestAgentStatusUpdate_QuotaReconcile pins S-F1 for ptone/scion#5788:
// POST /api/v1/agents/{id}/status must reconcile broker and project quota
// post-write from result.{PriorPhase,WrittenPhase,RunID} with NotCounted: true.
func TestAgentStatusUpdate_QuotaReconcile(t *testing.T) {
	t.Run("reincarnation-drops-phase-keeps-reservations", func(t *testing.T) {
		ctx := context.Background()
		var injected bool
		srv, s, _, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
			return &hubstorefakes.HookStore{
				Store: inner,
				Fault: f,
				OnUpdateAgentStatus: func(ctx context.Context, id string, status store.AgentStatusUpdate) error {
					if !injected {
						injected = true
						cur, err := inner.GetAgent(ctx, id)
						require.NoError(t, err)
						cur.ReincarnationState = store.ReincarnationStateStopping
						require.NoError(t, inner.UpdateAgent(ctx, cur))
					}
					return inner.UpdateAgentStatus(ctx, id, status)
				},
			}
		})

		broker, project := newQuotaTestBrokerAndProject(t, s, "ag-stat-reinc")
		ag := newHeartbeatQuotaAgent(t, s, broker, project, "ag-stat-reinc", state.PhaseRunning, "", "")
		reserveBrokerSlot(t, s, broker, ag.ID)
		reserveProjectSlotForHeartbeatTest(t, s, project, ag)
		require.True(t, hasReservation(t, s, store.LimitMaxAgentsPerBroker, ag.ID))
		require.True(t, hasReservation(t, s, store.LimitMaxAgentsPerProject, ag.ID))

		fault.Arm()
		rec := postAgentStatusAsAgent(t, srv, ag, `{"phase":"stopped","containerStatus":"exited"}`)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.True(t, injected, "UpdateAgentStatus hook must fire")

		got, err := s.GetAgent(ctx, ag.ID)
		require.NoError(t, err)
		assert.Equal(t, string(state.PhaseRunning), got.Phase, "Guard 0b must drop phase change")
		assert.True(t, hasReservation(t, s, store.LimitMaxAgentsPerBroker, ag.ID),
			"broker reservation must stay active when Guard 0b drops self-report phase change")
		assert.True(t, hasReservation(t, s, store.LimitMaxAgentsPerProject, ag.ID),
			"project reservation must stay active when Guard 0b drops self-report phase change")
	})

	t.Run("reincarnation-drops-created-to-running-does-not-reserve", func(t *testing.T) {
		ctx := context.Background()
		var injected bool
		srv, s, _, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
			return &hubstorefakes.HookStore{
				Store: inner,
				Fault: f,
				OnUpdateAgentStatus: func(ctx context.Context, id string, status store.AgentStatusUpdate) error {
					if !injected {
						injected = true
						cur, err := inner.GetAgent(ctx, id)
						require.NoError(t, err)
						cur.ReincarnationState = store.ReincarnationStateStopping
						require.NoError(t, inner.UpdateAgent(ctx, cur))
					}
					return inner.UpdateAgentStatus(ctx, id, status)
				},
			}
		})

		broker, project := newQuotaTestBrokerAndProject(t, s, "ag-stat-reinc-res")
		ag := newHeartbeatQuotaAgent(t, s, broker, project, "ag-stat-reinc-res", state.PhaseCreated, "", "")
		require.False(t, hasReservation(t, s, store.LimitMaxAgentsPerBroker, ag.ID))
		require.False(t, hasReservation(t, s, store.LimitMaxAgentsPerProject, ag.ID))

		fault.Arm()
		rec := postAgentStatusAsAgent(t, srv, ag, `{"phase":"running","containerStatus":"running"}`)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.True(t, injected, "UpdateAgentStatus hook must fire")

		got, err := s.GetAgent(ctx, ag.ID)
		require.NoError(t, err)
		assert.Equal(t, string(state.PhaseCreated), got.Phase, "Guard 0b must drop phase change")
		assert.False(t, hasReservation(t, s, store.LimitMaxAgentsPerBroker, ag.ID),
			"broker reservation must not be created when Guard 0b drops self-report phase change")
		assert.False(t, hasReservation(t, s, store.LimitMaxAgentsPerProject, ag.ID),
			"project reservation must not be created when Guard 0b drops self-report phase change")
	})

	t.Run("concurrent-phase-and-run-id-change", func(t *testing.T) {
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
							Phase: string(state.PhaseRunning),
						}))
						_, err := inner.SetAgentRunID(ctx, id, "run-2", nil)
						require.NoError(t, err)
						reserveBrokerSlot(t, inner, broker, id)
						reserveProjectSlotForHeartbeatTest(t, inner, project, ag)
					}
					return inner.UpdateAgentStatus(ctx, id, status)
				},
			}
		})

		broker, project = newQuotaTestBrokerAndProject(t, s, "ag-stat-conc-phase-run")
		ag = newHeartbeatQuotaAgent(t, s, broker, project, "ag-stat-conc-phase-run", state.PhaseCreated, "", "run-1")

		tokenSvc := srv.GetAgentTokenService()
		require.NotNil(t, tokenSvc)
		token, cred, err := tokenSvc.SignAgentToken(AgentTokenGrant{
			AgentID:   ag.ID,
			ProjectID: ag.ProjectID,
			Scopes:    []AgentTokenScope{ScopeAgentStatusUpdate},
		}, "run-2")
		require.NoError(t, err)
		require.NoError(t, s.CreateAgentCredential(ctx, cred))

		fault.Arm()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+ag.ID+"/status", strings.NewReader(`{"phase":"stopped","containerStatus":"exited"}`))
		req.Header.Set("X-Scion-Agent-Token", token)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.True(t, injected, "UpdateAgentStatus hook must fire")

		got, err := s.GetAgent(ctx, ag.ID)
		require.NoError(t, err)
		assert.Equal(t, string(state.PhaseStopped), got.Phase)
		assert.Equal(t, "run-2", got.RunID)
		assert.False(t, hasReservation(t, s, store.LimitMaxAgentsPerBroker, ag.ID),
			"broker reservation must be released using locked-row PriorPhase and RunID")
		assert.False(t, hasReservation(t, s, store.LimitMaxAgentsPerProject, ag.ID),
			"project reservation must be released using locked-row PriorPhase and RunID")
	})

	t.Run("not-counted-guards-post-write-race", func(t *testing.T) {
		ctx := context.Background()
		var raced bool
		srv, s, _, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
			return &hubstorefakes.HookStore{
				Store: inner,
				Fault: f,
				OnReleaseReservationIfAgent: func(ctx context.Context, limitDefinitionID, agentID string, cond store.AgentReleaseCond) (bool, error) {
					if !raced {
						raced = true
						require.NoError(t, inner.UpdateAgentStatus(ctx, agentID, store.AgentStatusUpdate{
							Phase: string(state.PhaseRunning),
						}))
					}
					return inner.ReleaseReservationIfAgent(ctx, limitDefinitionID, agentID, cond)
				},
			}
		})

		broker, project := newQuotaTestBrokerAndProject(t, s, "ag-stat-race")
		ag := newHeartbeatQuotaAgent(t, s, broker, project, "ag-stat-race", state.PhaseRunning, "", "")
		reserveBrokerSlot(t, s, broker, ag.ID)
		reserveProjectSlotForHeartbeatTest(t, s, project, ag)

		fault.Arm()
		rec := postAgentStatusAsAgent(t, srv, ag, `{"phase":"stopped","containerStatus":"exited"}`)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.True(t, raced, "ReleaseReservationIfAgent hook must fire")

		got, err := s.GetAgent(ctx, ag.ID)
		require.NoError(t, err)
		assert.Equal(t, string(state.PhaseRunning), got.Phase)
		assert.True(t, hasReservation(t, s, store.LimitMaxAgentsPerBroker, ag.ID),
			"NotCounted must protect running row's broker reservation")
		assert.True(t, hasReservation(t, s, store.LimitMaxAgentsPerProject, ag.ID),
			"NotCounted must protect running row's project reservation")
	})

	t.Run("normal-running-to-stopped-releases", func(t *testing.T) {
		srv, s := testServer(t)
		broker, project := newQuotaTestBrokerAndProject(t, s, "ag-stat-stop")
		ag := newHeartbeatQuotaAgent(t, s, broker, project, "ag-stat-stop", state.PhaseRunning, "", "")
		reserveBrokerSlot(t, s, broker, ag.ID)
		reserveProjectSlotForHeartbeatTest(t, s, project, ag)

		rec := postAgentStatusAsAgent(t, srv, ag, `{"phase":"stopped","containerStatus":"exited"}`)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		assert.Equal(t, string(state.PhaseStopped), getAgent(t, s, ag.ID).Phase)
		assert.False(t, hasReservation(t, s, store.LimitMaxAgentsPerBroker, ag.ID))
		assert.False(t, hasReservation(t, s, store.LimitMaxAgentsPerProject, ag.ID))
	})
}
