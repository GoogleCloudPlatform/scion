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

type deleteHeldRaceDispatcher struct {
	noopDispatcher
	onStart func(ctx context.Context, agent *store.Agent) error
}

func (d *deleteHeldRaceDispatcher) DispatchAgentStart(ctx context.Context, agent *store.Agent, task string, resume bool) error {
	if d.onStart != nil {
		return d.onStart(ctx, agent)
	}
	return nil
}

func dhRaceQuotaSetup(t *testing.T, s store.Store, brokerCap, projectCap int64) (*store.LimitDefinition, *store.LimitDefinition) {
	t.Helper()
	ctx := context.Background()
	ensure := func(name string, capVal int64) *store.LimitDefinition {
		def, err := s.GetLimitDefinitionByName(ctx, name)
		if err != nil {
			def, err = s.CreateLimitDefinition(ctx, &store.LimitDefinition{
				Name:         name,
				ResourceType: "agent",
				Unit:         "count",
				Description:  "delete-held race test limit: " + name,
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

func dhRaceHasActive(t *testing.T, s store.Store, def *store.LimitDefinition, agentID string) bool {
	t.Helper()
	_, err := s.GetActiveReservation(context.Background(), def.ID, agentID)
	return err == nil
}

func dhRaceClaimDelete(t *testing.T, s store.Store, agentID string, lease time.Duration) {
	t.Helper()
	ctx := context.Background()
	deleting := store.DeletionStateDeleting
	stopping := string(state.PhaseStopping)
	now := time.Now()
	leaseAt := now.Add(lease)
	n, err := s.UpdateAgentDeletion(ctx, agentID, store.DeletionPredicate{}, store.DeletionFields{
		State:     &deleting,
		BumpClaim: true,
		LeaseAt:   &leaseAt,
		StartedAt: &now,
		Phase:     &stopping,
	})
	require.NoError(t, err)
	require.Equal(t, 1, n, "expected delete claim to update row")
}

func dhRaceRollbackDeleteToRunning(t *testing.T, s store.Store, agentID string) {
	t.Helper()
	ctx := context.Background()
	failed := store.DeletionStateFailed
	running := string(state.PhaseRunning)
	now := time.Now()
	code := "broker_teardown_failed"
	n, err := s.UpdateAgentDeletion(ctx, agentID, store.DeletionPredicate{}, store.DeletionFields{
		State:    &failed,
		FailedAt: &now,
		Code:     &code,
		Phase:    &running,
	})
	require.NoError(t, err)
	require.Equal(t, 1, n, "expected delete rollback to update row")
}

// TestDeleteHeldReleaseRace_Rollback covers ptone/scion#11358 Site A
// ((*startDispatch).rollback):
//   - When an in-claim start's rollback hits ErrPhaseMismatch because a racing
//     DELETE claimed the row (PhaseStopping, DeletionStateDeleting), and the
//     delete fails and rolls back to PhaseRunning (or a PhaseRunning heartbeat
//     lands) before ReleaseReservationIfAgent locks the row, both broker and
//     project reservations MUST stay held so a second agent cannot bypass cap=1.
//   - Conversely, when the delete still holds the row under the lock, both
//     reservations MUST be released immediately.
func TestDeleteHeldReleaseRace_Rollback(t *testing.T) {
	t.Run("delete_rolls_back_to_running_keeps_slots", func(t *testing.T) {
		srv, s := testServer(t)
		ctx := context.Background()
		brokerDef, projectDef := dhRaceQuotaSetup(t, s, 1, 1)
		broker, proj := newQuotaTestBrokerAndProject(t, s, "dh-rb-race")
		ag1 := newQuotaTestAgent(t, s, broker, proj, "dh-rb-ag1", state.PhaseStopped)
		ag2 := newQuotaTestAgent(t, s, broker, proj, "dh-rb-ag2", state.PhaseStopped)

		var releaseHookFired atomic.Bool
		_, fault := installStoreFault(t, srv, func(inner store.Store, sw *storeFaultSwitch) *hubstorefakes.HookStore {
			return &hubstorefakes.HookStore{
				Store: inner,
				OnReleaseReservationIfAgent: func(hctx context.Context, limitDefID, agentID string, cond store.AgentReleaseCond) (bool, error) {
					// Simulate racing delete failing and rolling back to PhaseRunning
					// right before ReleaseReservationIfAgent locks the row.
					if sw.Active() && agentID == ag1.ID && releaseHookFired.CompareAndSwap(false, true) {
						dhRaceRollbackDeleteToRunning(t, inner, ag1.ID)
					}
					return inner.ReleaseReservationIfAgent(hctx, limitDefID, agentID, cond)
				},
			}
		})

		srv.SetDispatcher(&deleteHeldRaceDispatcher{
			onStart: func(dctx context.Context, agent *store.Agent) error {
				if agent.ID == ag1.ID {
					// Racing DELETE claims the row (PhaseStarting -> PhaseStopping)
					// before dispatch fails with a definite-not-sent error.
					dhRaceClaimDelete(t, s, ag1.ID, time.Minute)
					fault.Arm()
					return fmt.Errorf("%w: simulated pre-send refusal", errStartRequestNotSent)
				}
				return nil
			},
		})

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+ag1.ID+"/start", nil)
		require.NotEqual(t, http.StatusOK, rec.Code)
		require.True(t, releaseHookFired.Load(), "ReleaseReservationIfAgent hook must have fired")

		got, err := s.GetAgent(ctx, ag1.ID)
		require.NoError(t, err)
		assert.Equal(t, string(state.PhaseRunning), got.Phase)
		assert.Equal(t, store.DeletionStateFailed, got.DeletionState)
		assert.True(t, dhRaceHasActive(t, s, brokerDef, ag1.ID), "broker slot must stay held when delete rolled back to PhaseRunning")
		assert.True(t, dhRaceHasActive(t, s, projectDef, ag1.ID), "project slot must stay held when delete rolled back to PhaseRunning")

		// Cap=1 must block a second agent from starting while ag1 is running.
		rec2 := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+ag2.ID+"/start", nil)
		assert.Equal(t, http.StatusTooManyRequests, rec2.Code, "cap=1 must refuse ag2 while ag1 is running: %s", rec2.Body.String())
	})

	t.Run("still_delete_held_releases_slots_immediately", func(t *testing.T) {
		srv, s := testServer(t)
		ctx := context.Background()
		brokerDef, projectDef := dhRaceQuotaSetup(t, s, 1, 1)
		broker, proj := newQuotaTestBrokerAndProject(t, s, "dh-rb-held")
		ag1 := newQuotaTestAgent(t, s, broker, proj, "dh-rb-held-ag1", state.PhaseStopped)

		srv.SetDispatcher(&deleteHeldRaceDispatcher{
			onStart: func(dctx context.Context, agent *store.Agent) error {
				if agent.ID == ag1.ID {
					dhRaceClaimDelete(t, s, ag1.ID, time.Minute)
					return fmt.Errorf("%w: simulated pre-send refusal", errStartRequestNotSent)
				}
				return nil
			},
		})

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+ag1.ID+"/start", nil)
		require.NotEqual(t, http.StatusOK, rec.Code)

		got, err := s.GetAgent(ctx, ag1.ID)
		require.NoError(t, err)
		assert.Equal(t, string(state.PhaseStopping), got.Phase)
		assert.Equal(t, store.DeletionStateDeleting, got.DeletionState)
		assert.False(t, dhRaceHasActive(t, s, brokerDef, ag1.ID), "still-delete-held rollback must release broker slot immediately")
		assert.False(t, dhRaceHasActive(t, s, projectDef, ag1.ID), "still-delete-held rollback must release project slot immediately")
	})
}

// TestDeleteHeldReleaseRace_BeginStartDispatch covers ptone/scion#11358 Site B
// (beginStartDispatch PhaseStarting-write failure, both in-claim and pre-claim):
//   - If a racing DELETE claims the row before UpdateAgentStatus(PhaseStarting,
//     IfPhase: stopped), causing ErrPhaseMismatch, and then fails and rolls back
//     to PhaseRunning between deleteHoldsRow and ReleaseReservationIfAgent, both
//     broker and project reservations MUST stay held.
//   - If the delete still holds the row under the lock, both reservations MUST
//     be released immediately and beginStartDispatch returns ErrDeleteInProgress.
func TestDeleteHeldReleaseRace_BeginStartDispatch(t *testing.T) {
	t.Run("in_claim_delete_rolls_back_to_running_keeps_slots", func(t *testing.T) {
		srv, s := testServer(t)
		ctx := context.Background()
		brokerDef, projectDef := dhRaceQuotaSetup(t, s, 1, 1)
		broker, proj := newQuotaTestBrokerAndProject(t, s, "dh-bsd-ic")
		ag1 := newQuotaTestAgent(t, s, broker, proj, "dh-bsd-ic-ag1", state.PhaseStopped)
		srv.SetDispatcher(&deleteHeldRaceDispatcher{})

		var updateHookFired, releaseHookFired atomic.Bool
		_, fault := installStoreFault(t, srv, func(inner store.Store, sw *storeFaultSwitch) *hubstorefakes.HookStore {
			return &hubstorefakes.HookStore{
				Store: inner,
				OnUpdateAgentStatus: func(hctx context.Context, id string, su store.AgentStatusUpdate) error {
					if sw.Active() && id == ag1.ID && su.Phase == string(state.PhaseStarting) && updateHookFired.CompareAndSwap(false, true) {
						dhRaceClaimDelete(t, inner, ag1.ID, time.Minute)
					}
					return inner.UpdateAgentStatus(hctx, id, su)
				},
				OnReleaseReservationIfAgent: func(hctx context.Context, limitDefID, agentID string, cond store.AgentReleaseCond) (bool, error) {
					if sw.Active() && agentID == ag1.ID && updateHookFired.Load() && releaseHookFired.CompareAndSwap(false, true) {
						dhRaceRollbackDeleteToRunning(t, inner, ag1.ID)
					}
					return inner.ReleaseReservationIfAgent(hctx, limitDefID, agentID, cond)
				},
			}
		})
		fault.Arm()

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+ag1.ID+"/start", nil)
		require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
		require.True(t, updateHookFired.Load())
		require.True(t, releaseHookFired.Load())

		got, err := s.GetAgent(ctx, ag1.ID)
		require.NoError(t, err)
		assert.Equal(t, string(state.PhaseRunning), got.Phase)
		assert.Equal(t, store.DeletionStateFailed, got.DeletionState)
		assert.True(t, dhRaceHasActive(t, s, brokerDef, ag1.ID), "in-claim beginStartDispatch must keep broker slot after delete rollback to PhaseRunning")
		assert.True(t, dhRaceHasActive(t, s, projectDef, ag1.ID), "in-claim beginStartDispatch must keep project slot after delete rollback to PhaseRunning")
	})

	t.Run("pre_claim_delete_rolls_back_to_running_keeps_slots", func(t *testing.T) {
		srv, s := testServer(t)
		ctx := context.Background()
		brokerDef, projectDef := dhRaceQuotaSetup(t, s, 1, 1)
		broker, proj := newQuotaTestBrokerAndProject(t, s, "dh-bsd-pc")
		ag1 := newQuotaTestAgent(t, s, broker, proj, "dh-bsd-pc-ag1", state.PhaseStopped)

		var updateHookFired, releaseHookFired atomic.Bool
		_, fault := installStoreFault(t, srv, func(inner store.Store, sw *storeFaultSwitch) *hubstorefakes.HookStore {
			return &hubstorefakes.HookStore{
				Store: inner,
				OnUpdateAgentStatus: func(hctx context.Context, id string, su store.AgentStatusUpdate) error {
					if sw.Active() && id == ag1.ID && su.Phase == string(state.PhaseStarting) && updateHookFired.CompareAndSwap(false, true) {
						dhRaceClaimDelete(t, inner, ag1.ID, time.Minute)
					}
					return inner.UpdateAgentStatus(hctx, id, su)
				},
				OnReleaseReservationIfAgent: func(hctx context.Context, limitDefID, agentID string, cond store.AgentReleaseCond) (bool, error) {
					if sw.Active() && agentID == ag1.ID && updateHookFired.Load() && releaseHookFired.CompareAndSwap(false, true) {
						dhRaceRollbackDeleteToRunning(t, inner, ag1.ID)
					}
					return inner.ReleaseReservationIfAgent(hctx, limitDefID, agentID, cond)
				},
			}
		})
		fault.Arm()

		_, err := srv.beginStartDispatch(ctx, ag1)
		require.ErrorIs(t, err, store.ErrDeleteInProgress)
		require.True(t, updateHookFired.Load())
		require.True(t, releaseHookFired.Load())

		got, err := s.GetAgent(ctx, ag1.ID)
		require.NoError(t, err)
		assert.Equal(t, string(state.PhaseRunning), got.Phase)
		assert.Equal(t, store.DeletionStateFailed, got.DeletionState)
		assert.True(t, dhRaceHasActive(t, s, brokerDef, ag1.ID), "pre-claim beginStartDispatch must keep broker slot after delete rollback to PhaseRunning")
		assert.True(t, dhRaceHasActive(t, s, projectDef, ag1.ID), "pre-claim beginStartDispatch must keep project slot after delete rollback to PhaseRunning")
	})

	t.Run("in_claim_still_delete_held_releases_slots_immediately", func(t *testing.T) {
		srv, s := testServer(t)
		brokerDef, projectDef := dhRaceQuotaSetup(t, s, 1, 1)
		broker, proj := newQuotaTestBrokerAndProject(t, s, "dh-bsd-ic-held")
		ag1 := newQuotaTestAgent(t, s, broker, proj, "dh-bsd-ic-held-ag1", state.PhaseStopped)
		srv.SetDispatcher(&deleteHeldRaceDispatcher{})

		var updateHookFired atomic.Bool
		_, fault := installStoreFault(t, srv, func(inner store.Store, sw *storeFaultSwitch) *hubstorefakes.HookStore {
			return &hubstorefakes.HookStore{
				Store: inner,
				OnUpdateAgentStatus: func(hctx context.Context, id string, su store.AgentStatusUpdate) error {
					if sw.Active() && id == ag1.ID && su.Phase == string(state.PhaseStarting) && updateHookFired.CompareAndSwap(false, true) {
						dhRaceClaimDelete(t, inner, ag1.ID, time.Minute)
					}
					return inner.UpdateAgentStatus(hctx, id, su)
				},
			}
		})
		fault.Arm()

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+ag1.ID+"/start", nil)
		require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
		require.True(t, updateHookFired.Load())
		assert.False(t, dhRaceHasActive(t, s, brokerDef, ag1.ID), "in-claim still-delete-held must release broker slot immediately")
		assert.False(t, dhRaceHasActive(t, s, projectDef, ag1.ID), "in-claim still-delete-held must release project slot immediately")
	})

	t.Run("pre_claim_still_delete_held_releases_slots_immediately", func(t *testing.T) {
		srv, s := testServer(t)
		ctx := context.Background()
		brokerDef, projectDef := dhRaceQuotaSetup(t, s, 1, 1)
		broker, proj := newQuotaTestBrokerAndProject(t, s, "dh-bsd-pc-held")
		ag1 := newQuotaTestAgent(t, s, broker, proj, "dh-bsd-pc-held-ag1", state.PhaseStopped)

		var updateHookFired atomic.Bool
		_, fault := installStoreFault(t, srv, func(inner store.Store, sw *storeFaultSwitch) *hubstorefakes.HookStore {
			return &hubstorefakes.HookStore{
				Store: inner,
				OnUpdateAgentStatus: func(hctx context.Context, id string, su store.AgentStatusUpdate) error {
					if sw.Active() && id == ag1.ID && su.Phase == string(state.PhaseStarting) && updateHookFired.CompareAndSwap(false, true) {
						dhRaceClaimDelete(t, inner, ag1.ID, time.Minute)
					}
					return inner.UpdateAgentStatus(hctx, id, su)
				},
			}
		})
		fault.Arm()

		_, err := srv.beginStartDispatch(ctx, ag1)
		require.ErrorIs(t, err, store.ErrDeleteInProgress)
		require.True(t, updateHookFired.Load())
		assert.False(t, dhRaceHasActive(t, s, brokerDef, ag1.ID), "pre-claim still-delete-held must release broker slot immediately")
		assert.False(t, dhRaceHasActive(t, s, projectDef, ag1.ID), "pre-claim still-delete-held must release project slot immediately")
	})
}
