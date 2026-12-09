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
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func cr4121SeedAgentWithQuotas(t *testing.T, srv *Server, s store.Store, project *store.Project, slug, phase string) (*store.Agent, *store.LimitDefinition, *store.LimitDefinition) {
	t.Helper()
	ctx := context.Background()
	brokerDef, projDef := dhRaceQuotaSetup(t, s, 1, 1)
	agent := &store.Agent{
		ID:              tid("cr4121-" + slug),
		Name:            slug,
		Slug:            slug,
		ProjectID:       project.ID,
		RuntimeBrokerID: project.DefaultRuntimeBrokerID,
		Phase:           phase,
		RunID:           "run-1",
		OwnerID:         tid("cr4121-user-1"),
		CreatedBy:       tid("cr4121-user-1"),
	}
	require.NoError(t, s.CreateAgent(ctx, agent))
	createdBroker, err := srv.checkAndReserveBrokerQuota(ctx, agent)
	require.NoError(t, err)
	require.True(t, createdBroker)
	createdProj, err := srv.checkAndReserveProjectQuota(ctx, agent)
	require.NoError(t, err)
	require.True(t, createdProj)
	require.True(t, dhRaceHasActive(t, s, brokerDef, agent.ID))
	require.True(t, dhRaceHasActive(t, s, projDef, agent.ID))
	return agent, brokerDef, projDef
}

// TestCreateRollback_CommitErrorAfterLanding_ReleasesQuotasOnce verifies
// ptone/scion#4121 across every rollback path where the hard-delete commit
// lands in the store before reporting an error:
//   - compensateAgentCreate commit lands then returns error
//   - deleteFailedCreateRow fallback attempt 0 commit lands then returns error
//   - deleteFailedCreateRow final attempt commit lands then returns error
//   - handleExistingAgent Branch 3 (env-gather recreate) commit lands then returns error
//
// In every case: both broker and project reservations are released via
// ReleaseReservationIfAgent(OnlyIfAgentAbsent: true), unconditional
// ReleaseReservation is never called, DeleteWon is false, and retry is idempotent.
func TestCreateRollback_CommitErrorAfterLanding_ReleasesQuotasOnce(t *testing.T) {
	ctx := context.Background()

	t.Run("compensateAgentCreate commit error after landing", func(t *testing.T) {
		srv, s, project := setupCreateAgentServer(t, &createAgentDispatcher{})
		agent, brokerDef, projDef := cr4121SeedAgentWithQuotas(t, srv, s, project, "comp-commit-err", string(state.PhaseCreated))

		var finalizeCalls atomic.Int32
		var unconditionalReleases atomic.Int32
		var conditionalReleases atomic.Int32
		var sawOnlyIfAbsent atomic.Bool

		_, fault := installStoreFault(t, srv, func(inner store.Store, sw *storeFaultSwitch) store.Store {
			return &hubstorefakes.HookStore{
				Store: inner,
				Fault: sw,
				OnFinalizeAgentDeletion: func(hctx context.Context, id string, pred store.DeletionPredicate, mode store.DeletionFinalizeMode, set store.DeletionFields, hook store.DeletionFinalizeHook) (int, error) {
					n, err := inner.FinalizeAgentDeletion(hctx, id, pred, mode, set, hook)
					if finalizeCalls.Add(1) == 1 && err == nil && n == 1 {
						// Commit landed in DB, then driver reported an error.
						return 0, errors.New("injected commit error after landing")
					}
					return n, err
				},
				OnReleaseReservation: func(hctx context.Context, limitDefID, resourceID string) error {
					unconditionalReleases.Add(1)
					return inner.ReleaseReservation(hctx, limitDefID, resourceID)
				},
				OnReleaseReservationIfAgent: func(hctx context.Context, limitDefID, agentID string, cond store.AgentReleaseCond) (bool, error) {
					conditionalReleases.Add(1)
					if cond.OnlyIfAgentAbsent {
						sawOnlyIfAbsent.Store(true)
					}
					return inner.ReleaseReservationIfAgent(hctx, limitDefID, agentID, cond)
				},
			}
		})
		fault.Arm()

		deleteWon := true
		corrID := srv.cleanupFailedCreate(ctx, createRollback{
			Agent:           agent,
			RuntimeBrokerID: agent.RuntimeBrokerID,
			Stage:           createStageDispatch,
			Cause:           errors.New("dispatch failed"),
			DeleteWon:       &deleteWon,
		})
		assert.NotEmpty(t, corrID, "failed compensation still reports correlation ID")
		assert.False(t, deleteWon, "our own landed commit must not set DeleteWon")
		assert.Zero(t, unconditionalReleases.Load(), "must not call unconditional ReleaseReservation")
		assert.Equal(t, int32(2), conditionalReleases.Load(), "broker and project conditional releases must each run once")
		assert.True(t, sawOnlyIfAbsent.Load(), "must use OnlyIfAgentAbsent condition")
		assert.False(t, dhRaceHasActive(t, s, brokerDef, agent.ID), "broker reservation must be released")
		assert.False(t, dhRaceHasActive(t, s, projDef, agent.ID), "project reservation must be released")

		// Idempotent on retry: second conditional release releases 0 rows and errors nil.
		released, err := s.ReleaseReservationIfAgent(ctx, brokerDef.ID, agent.ID, store.AgentReleaseCond{OnlyIfAgentAbsent: true})
		require.NoError(t, err)
		assert.False(t, released)
		released, err = s.ReleaseReservationIfAgent(ctx, projDef.ID, agent.ID, store.AgentReleaseCond{OnlyIfAgentAbsent: true})
		require.NoError(t, err)
		assert.False(t, released)

		// Cap=1 is now available for a new agent.
		other := &store.Agent{ID: tid("cr4121-other-1"), Name: "other-1", Slug: "other-1", ProjectID: project.ID, RuntimeBrokerID: project.DefaultRuntimeBrokerID, CreatedBy: tid("cr4121-user-1")}
		created, err := srv.checkAndReserveBrokerQuota(ctx, other)
		require.NoError(t, err)
		assert.True(t, created)
		created, err = srv.checkAndReserveProjectQuota(ctx, other)
		require.NoError(t, err)
		assert.True(t, created)
	})

	t.Run("deleteFailedCreateRow fallback attempt 0 commit error after landing", func(t *testing.T) {
		srv, s, project := setupCreateAgentServer(t, &createAgentDispatcher{})
		agent, brokerDef, projDef := cr4121SeedAgentWithQuotas(t, srv, s, project, "fb-commit-err", string(state.PhaseCreated))

		var finalizeCalls atomic.Int32
		var unconditionalReleases atomic.Int32

		_, fault := installStoreFault(t, srv, func(inner store.Store, sw *storeFaultSwitch) store.Store {
			return &hubstorefakes.HookStore{
				Store: inner,
				Fault: sw,
				OnFinalizeAgentDeletion: func(hctx context.Context, id string, pred store.DeletionPredicate, mode store.DeletionFinalizeMode, set store.DeletionFields, hook store.DeletionFinalizeHook) (int, error) {
					call := finalizeCalls.Add(1)
					if call == 1 {
						// compensateAgentCreate fails and rolls back (no row deleted, no audit).
						return 0, errors.New("injected compensation failure")
					}
					n, err := inner.FinalizeAgentDeletion(hctx, id, pred, mode, set, hook)
					if call == 2 && err == nil && n == 1 {
						// Fallback attempt 0 commits in DB, then returns commit error.
						return 0, errors.New("injected fallback commit error after landing")
					}
					return n, err
				},
				OnReleaseReservation: func(hctx context.Context, limitDefID, resourceID string) error {
					unconditionalReleases.Add(1)
					return inner.ReleaseReservation(hctx, limitDefID, resourceID)
				},
			}
		})
		fault.Arm()

		deleteWon := true
		corrID := srv.cleanupFailedCreate(ctx, createRollback{
			Agent:           agent,
			RuntimeBrokerID: agent.RuntimeBrokerID,
			Stage:           createStageDispatch,
			Cause:           errors.New("dispatch failed"),
			DeleteWon:       &deleteWon,
		})
		assert.NotEmpty(t, corrID)
		assert.False(t, deleteWon, "fallback commit error after landing must not set DeleteWon")
		assert.Equal(t, int32(3), finalizeCalls.Load(), "compensation + fallback attempt 0 + fallback attempt 1")
		assert.Zero(t, unconditionalReleases.Load())
		assert.False(t, dhRaceHasActive(t, s, brokerDef, agent.ID), "broker reservation must be released")
		assert.False(t, dhRaceHasActive(t, s, projDef, agent.ID), "project reservation must be released")
	})

	t.Run("deleteFailedCreateRow final attempt commit error after landing", func(t *testing.T) {
		srv, s, project := setupCreateAgentServer(t, &createAgentDispatcher{})
		agent, brokerDef, projDef := cr4121SeedAgentWithQuotas(t, srv, s, project, "fb-final-commit-err", string(state.PhaseCreated))

		var finalizeCalls atomic.Int32
		_, fault := installStoreFault(t, srv, func(inner store.Store, sw *storeFaultSwitch) store.Store {
			return &hubstorefakes.HookStore{
				Store: inner,
				Fault: sw,
				OnFinalizeAgentDeletion: func(hctx context.Context, id string, pred store.DeletionPredicate, mode store.DeletionFinalizeMode, set store.DeletionFields, hook store.DeletionFinalizeHook) (int, error) {
					call := finalizeCalls.Add(1)
					if call < int32(1+createCleanupDeleteAttempts) {
						return 0, errors.New("transient store error")
					}
					// Final attempt commits in DB, then reports an error.
					n, err := inner.FinalizeAgentDeletion(hctx, id, pred, mode, set, hook)
					if err == nil && n == 1 {
						return 0, errors.New("injected final commit error after landing")
					}
					return n, err
				},
			}
		})
		fault.Arm()

		deleteWon := true
		srv.cleanupFailedCreate(ctx, createRollback{
			Agent:           agent,
			RuntimeBrokerID: agent.RuntimeBrokerID,
			Stage:           createStageDispatch,
			Cause:           errors.New("dispatch failed"),
			DeleteWon:       &deleteWon,
		})
		assert.False(t, deleteWon)
		assert.False(t, dhRaceHasActive(t, s, brokerDef, agent.ID), "broker reservation must be released")
		assert.False(t, dhRaceHasActive(t, s, projDef, agent.ID), "project reservation must be released")
	})

	t.Run("handleExistingAgent branch 3 commit error after landing", func(t *testing.T) {
		f := handleExistingAgentAuthzSetup(t)
		f.srv.SetDispatcher(&createAgentDispatcher{})
		brokerDef, projDef := dhRaceQuotaSetup(t, f.store, 1, 1)
		agent := f.agent(t, "branch3-commit-err", string(state.PhaseProvisioning))
		agent.RuntimeBrokerID = f.project.DefaultRuntimeBrokerID
		require.NoError(t, f.store.UpdateAgent(ctx, agent))
		createdBroker, err := f.srv.checkAndReserveBrokerQuota(ctx, agent)
		require.NoError(t, err)
		require.True(t, createdBroker)
		createdProj, err := f.srv.checkAndReserveProjectQuota(ctx, agent)
		require.NoError(t, err)
		require.True(t, createdProj)

		var unconditionalReleases atomic.Int32
		_, fault := installStoreFault(t, f.srv, func(inner store.Store, sw *storeFaultSwitch) store.Store {
			return &hubstorefakes.HookStore{
				Store: inner,
				Fault: sw,
				OnFinalizeAgentDeletion: func(hctx context.Context, id string, pred store.DeletionPredicate, mode store.DeletionFinalizeMode, set store.DeletionFields, hook store.DeletionFinalizeHook) (int, error) {
					n, err := inner.FinalizeAgentDeletion(hctx, id, pred, mode, set, hook)
					if err == nil && n == 1 {
						return 0, errors.New("injected branch 3 commit error after landing")
					}
					return n, err
				},
				OnReleaseReservation: func(hctx context.Context, limitDefID, resourceID string) error {
					unconditionalReleases.Add(1)
					return inner.ReleaseReservation(hctx, limitDefID, resourceID)
				},
			}
		})
		fault.Arm()

		ownerCtx := contextWithIdentity(ctx, NewAuthenticatedUser(f.owner.ID, f.owner.Email, f.owner.DisplayName, f.owner.Role, "api"))
		rec := httptest.NewRecorder()
		res := f.srv.handleExistingAgent(
			ownerCtx, rec, agent, f.project, f.project.DefaultRuntimeBrokerID,
			CreateAgentRequest{Name: agent.Name, GatherEnv: true},
			"", "", f.owner.ID, nil, nil,
		)
		assert.Equal(t, existingAgentErrored, res)
		assert.Zero(t, unconditionalReleases.Load())
		assert.False(t, dhRaceHasActive(t, f.store, brokerDef, agent.ID), "broker reservation must be released")
		assert.False(t, dhRaceHasActive(t, f.store, projDef, agent.ID), "project reservation must be released")
	})
}

// TestCreateRollback_LiveAgentAndConcurrentRestart_NeverReleasesSlot verifies
// that create-rollback quota release never drops a live agent's slot, including
// when a concurrent start/restart races the release right before
// ReleaseReservationIfAgent locks the row, or when a delete holds/soft-deletes
// the row.
func TestCreateRollback_LiveAgentAndConcurrentRestart_NeverReleasesSlot(t *testing.T) {
	ctx := context.Background()

	t.Run("concurrent start races markedError release inside transaction", func(t *testing.T) {
		srv, s, project := setupCreateAgentServer(t, &createAgentDispatcher{})
		agent, brokerDef, projDef := cr4121SeedAgentWithQuotas(t, srv, s, project, "race-start", string(state.PhaseCreated))

		var raceInjected atomic.Bool
		var releaseCalls atomic.Int32
		var unconditionalReleases atomic.Int32

		injectConcurrentStart := func(hctx context.Context, agentID string, inner store.Store) {
			if raceInjected.CompareAndSwap(false, true) {
				require.NoError(t, inner.UpdateAgentStatus(hctx, agentID, store.AgentStatusUpdate{
					Phase: string(state.PhaseRunning),
				}))
			}
		}

		_, fault := installStoreFault(t, srv, func(inner store.Store, sw *storeFaultSwitch) store.Store {
			return &hubstorefakes.HookStore{
				Store: inner,
				Fault: sw,
				OnFinalizeAgentDeletion: func(hctx context.Context, id string, pred store.DeletionPredicate, mode store.DeletionFinalizeMode, set store.DeletionFields, hook store.DeletionFinalizeHook) (int, error) {
					// All hard-delete attempts fail without deleting the row.
					return 0, errors.New("injected hard-delete failure")
				},
				OnGetAgent: func(hctx context.Context, id string) (*store.Agent, error) {
					a, err := inner.GetAgent(hctx, id)
					// If an unlocked read checks PhaseError outside a tx,
					// a concurrent start immediately brings the agent to
					// PhaseRunning before any follow-up release write.
					if err == nil && a != nil && a.Phase == string(state.PhaseError) {
						injectConcurrentStart(hctx, id, inner)
					}
					return a, err
				},
				OnReleaseReservation: func(hctx context.Context, limitDefID, resourceID string) error {
					unconditionalReleases.Add(1)
					return inner.ReleaseReservation(hctx, limitDefID, resourceID)
				},
				OnReleaseReservationIfAgent: func(hctx context.Context, limitDefID, agentID string, cond store.AgentReleaseCond) (bool, error) {
					releaseCalls.Add(1)
					// Right before ReleaseReservationIfAgent locks the row, a
					// concurrent start/restart brings the agent to PhaseRunning.
					injectConcurrentStart(hctx, agentID, inner)
					return inner.ReleaseReservationIfAgent(hctx, limitDefID, agentID, cond)
				},
			}
		})
		fault.Arm()

		srv.cleanupFailedCreate(ctx, createRollback{
			Agent:           agent,
			RuntimeBrokerID: agent.RuntimeBrokerID,
			Stage:           createStageDispatch,
			Cause:           errors.New("dispatch failed"),
		})
		require.True(t, raceInjected.Load(), "concurrent start race hook must have fired")
		assert.Zero(t, unconditionalReleases.Load(), "must not use unconditional ReleaseReservation")
		assert.Equal(t, int32(2), releaseCalls.Load())
		assert.True(t, dhRaceHasActive(t, s, brokerDef, agent.ID), "live restarted agent must keep broker reservation")
		assert.True(t, dhRaceHasActive(t, s, projDef, agent.ID), "live restarted agent must keep project reservation")

		// Cap=1 must block a second agent from taking the live agent's slot.
		other := &store.Agent{ID: tid("cr4121-blocked"), Name: "blocked", Slug: "blocked", ProjectID: project.ID, RuntimeBrokerID: project.DefaultRuntimeBrokerID, CreatedBy: tid("cr4121-user-1")}
		_, err := srv.checkAndReserveBrokerQuota(ctx, other)
		assert.ErrorIs(t, err, store.ErrQuotaExceeded)
		_, err = srv.checkAndReserveProjectQuota(ctx, other)
		assert.ErrorIs(t, err, store.ErrQuotaExceeded)
	})

	t.Run("rollback fails and UpdateAgentStatus fails keeps live agent slot", func(t *testing.T) {
		srv, s, project := setupCreateAgentServer(t, &createAgentDispatcher{})
		agent, brokerDef, projDef := cr4121SeedAgentWithQuotas(t, srv, s, project, "live-fail-closed", string(state.PhaseRunning))

		_, fault := installStoreFault(t, srv, func(inner store.Store, sw *storeFaultSwitch) store.Store {
			return &hubstorefakes.HookStore{
				Store: inner,
				Fault: sw,
				OnFinalizeAgentDeletion: func(hctx context.Context, id string, pred store.DeletionPredicate, mode store.DeletionFinalizeMode, set store.DeletionFields, hook store.DeletionFinalizeHook) (int, error) {
					return 0, errors.New("injected delete error")
				},
				OnUpdateAgentStatus: func(hctx context.Context, id string, update store.AgentStatusUpdate) error {
					return errors.New("injected status write error")
				},
			}
		})
		fault.Arm()

		srv.cleanupFailedCreate(ctx, createRollback{
			Agent:           agent,
			RuntimeBrokerID: agent.RuntimeBrokerID,
			Stage:           createStageDispatch,
			Cause:           errors.New("dispatch failed"),
		})
		assert.True(t, dhRaceHasActive(t, s, brokerDef, agent.ID), "existing live row must keep broker reservation (fail closed)")
		assert.True(t, dhRaceHasActive(t, s, projDef, agent.ID), "existing live row must keep project reservation (fail closed)")
	})

	t.Run("soft-deleted row between fallback attempts keeps reservations for delete", func(t *testing.T) {
		srv, s, project := setupCreateAgentServer(t, &createAgentDispatcher{})
		agent, brokerDef, projDef := cr4121SeedAgentWithQuotas(t, srv, s, project, "softdel-between-retries", string(state.PhaseCreated))

		var finalizeCalls atomic.Int32
		_, fault := installStoreFault(t, srv, func(inner store.Store, sw *storeFaultSwitch) store.Store {
			return &hubstorefakes.HookStore{
				Store: inner,
				Fault: sw,
				OnFinalizeAgentDeletion: func(hctx context.Context, id string, pred store.DeletionPredicate, mode store.DeletionFinalizeMode, set store.DeletionFields, hook store.DeletionFinalizeHook) (int, error) {
					call := finalizeCalls.Add(1)
					if call <= 2 {
						// Compensation and fallback attempt 0 both fail without deleting.
						return 0, errors.New("transient error")
					}
					// Before fallback attempt 1, a concurrent delete soft-deletes the row.
					if call == 3 {
						now := time.Now()
						n, uerr := inner.UpdateAgentDeletion(hctx, id, store.DeletionPredicate{}, store.DeletionFields{
							DeletedAt: &now,
						})
						require.NoError(t, uerr)
						require.Equal(t, 1, n)
					}
					return inner.FinalizeAgentDeletion(hctx, id, pred, mode, set, hook)
				},
			}
		})
		fault.Arm()

		srv.cleanupFailedCreate(ctx, createRollback{
			Agent:           agent,
			RuntimeBrokerID: agent.RuntimeBrokerID,
			Stage:           createStageDispatch,
			Cause:           errors.New("dispatch failed"),
		})
		assert.True(t, dhRaceHasActive(t, s, brokerDef, agent.ID), "soft-deleted row still exists and must keep broker reservation for delete")
		assert.True(t, dhRaceHasActive(t, s, projDef, agent.ID), "soft-deleted row still exists and must keep project reservation for delete")
	})

	t.Run("handleExistingAgent branch 3 failure without commit keeps live slot", func(t *testing.T) {
		f := handleExistingAgentAuthzSetup(t)
		f.srv.SetDispatcher(&createAgentDispatcher{})
		brokerDef, projDef := dhRaceQuotaSetup(t, f.store, 1, 1)
		agent := f.agent(t, "branch3-live-keep", string(state.PhaseProvisioning))
		agent.RuntimeBrokerID = f.project.DefaultRuntimeBrokerID
		require.NoError(t, f.store.UpdateAgent(ctx, agent))
		createdBroker, err := f.srv.checkAndReserveBrokerQuota(ctx, agent)
		require.NoError(t, err)
		require.True(t, createdBroker)
		createdProj, err := f.srv.checkAndReserveProjectQuota(ctx, agent)
		require.NoError(t, err)
		require.True(t, createdProj)

		_, fault := installStoreFault(t, f.srv, func(inner store.Store, sw *storeFaultSwitch) store.Store {
			return &hubstorefakes.HookStore{
				Store: inner,
				Fault: sw,
				OnFinalizeAgentDeletion: func(hctx context.Context, id string, pred store.DeletionPredicate, mode store.DeletionFinalizeMode, set store.DeletionFields, hook store.DeletionFinalizeHook) (int, error) {
					// Fails and rolls back; row remains in DB.
					return 0, errors.New("injected branch 3 rollback error")
				},
			}
		})
		fault.Arm()

		ownerCtx := contextWithIdentity(ctx, NewAuthenticatedUser(f.owner.ID, f.owner.Email, f.owner.DisplayName, f.owner.Role, "api"))
		rec := httptest.NewRecorder()
		res := f.srv.handleExistingAgent(
			ownerCtx, rec, agent, f.project, f.project.DefaultRuntimeBrokerID,
			CreateAgentRequest{Name: agent.Name, GatherEnv: true},
			"", "", f.owner.ID, nil, nil,
		)
		assert.Equal(t, existingAgentErrored, res)
		assert.True(t, dhRaceHasActive(t, f.store, brokerDef, agent.ID), "existing row must keep broker reservation")
		assert.True(t, dhRaceHasActive(t, f.store, projDef, agent.ID), "existing row must keep project reservation")
	})
}
