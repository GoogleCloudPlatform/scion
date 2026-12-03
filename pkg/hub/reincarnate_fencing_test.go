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
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestReincarnateOrphanSweep_DoesNotOverwriteCompletedGeneration covers D1a
// (ptone/scion#10731): Pass 2 of the orphan sweep must not overwrite a live,
// completed generation either when the record reached completed before the
// agent write landed, or when the agent write lands between the orphan list
// query and Pass 2's reset write.
func TestReincarnateOrphanSweep_DoesNotOverwriteCompletedGeneration(t *testing.T) {
	t.Run("record completed before agent write", func(t *testing.T) {
		ctx := context.Background()
		disp := newReincarnateTestDispatcher()
		srv, s, project, broker := setupReincarnateTestServer(t, disp)
		agent := newReincarnateTestAgent(t, s, project, broker, nil)

		stale := time.Now().Add(-time.Hour)
		agent.Generation = 1
		agent.Phase = string(state.PhaseStarting)
		agent.ReincarnationState = store.ReincarnationStateStarting
		agent.ReincarnationUpdatedAt = &stale
		require.NoError(t, s.UpdateAgent(ctx, agent))

		compAt := time.Now()
		require.NoError(t, s.CreateAgentReincarnation(ctx, &store.AgentReincarnation{
			AgentID:        agent.ID,
			FromGeneration: 1,
			ToGeneration:   2,
			State:          store.AgentReincarnationStateCompleted,
			CompletedAt:    &compAt,
		}))

		swept, err := srv.sweepStaleReincarnationsOlderThan(ctx, time.Now().Add(time.Hour))
		require.NoError(t, err)
		assert.Equal(t, 0, swept, "agent with completed record ahead of its generation must not be swept")

		got, err := s.GetAgent(ctx, agent.ID)
		require.NoError(t, err)
		assert.Equal(t, store.ReincarnationStateStarting, got.ReincarnationState)
		assert.Equal(t, string(state.PhaseStarting), got.Phase)
	})

	t.Run("agent completes between orphan list and reset write", func(t *testing.T) {
		ctx := context.Background()
		disp := newReincarnateTestDispatcher()
		srv, s, project, broker := setupReincarnateTestServer(t, disp)
		agent := newReincarnateTestAgent(t, s, project, broker, nil)

		stale := time.Now().Add(-time.Hour)
		agent.Generation = 1
		agent.Phase = string(state.PhaseStarting)
		agent.ReincarnationState = store.ReincarnationStateStarting
		agent.ReincarnationUpdatedAt = &stale
		require.NoError(t, s.UpdateAgent(ctx, agent))

		var once sync.Once
		installStoreFault(t, srv, func(inner store.Store, _ *storeFaultSwitch) *hubstorefakes.HookStore {
			return &hubstorefakes.HookStore{
				Store: inner,
				OnListAgentsWithStaleNonTerminalReincarnationState: func(ctx context.Context, olderThan time.Time) ([]*store.Agent, error) {
					orphans, err := inner.ListAgentsWithStaleNonTerminalReincarnationState(ctx, olderThan)
					if err == nil && len(orphans) > 0 {
						once.Do(func() {
							// Simulate the live worker completing gen 2 right after
							// Pass 2 listed the agent as an orphan.
							cur, gerr := inner.GetAgent(ctx, agent.ID)
							require.NoError(t, gerr)
							now := time.Now()
							cur.Generation = 2
							cur.Phase = string(state.PhaseRunning)
							cur.ReincarnationState = store.ReincarnationStateNone
							cur.ReincarnationUpdatedAt = &now
							cur.Message = ""
							require.NoError(t, inner.UpdateAgent(ctx, cur))
						})
					}
					return orphans, err
				},
			}
		})

		swept, err := srv.sweepStaleReincarnationsOlderThan(ctx, time.Now().Add(time.Hour))
		require.NoError(t, err)
		assert.Equal(t, 0, swept, "Pass 2 must not sweep an agent that completed after listing")

		got, err := s.GetAgent(ctx, agent.ID)
		require.NoError(t, err)
		assert.Equal(t, 2, got.Generation)
		assert.Equal(t, store.ReincarnationStateNone, got.ReincarnationState)
		assert.Equal(t, string(state.PhaseRunning), got.Phase)
	})
}

// TestReincarnateOrphanSweep_DoesNotOverwriteNewlyClaimedReincarnation covers
// D1a (ptone/scion#10731): if a new reincarnation claims the agent between
// Pass 2's orphan list query and its reset write, Pass 2 must leave the newly
// claimed reincarnation untouched.
func TestReincarnateOrphanSweep_DoesNotOverwriteNewlyClaimedReincarnation(t *testing.T) {
	ctx := context.Background()
	disp := newReincarnateTestDispatcher()
	srv, s, project, broker := setupReincarnateTestServer(t, disp)
	agent := newReincarnateTestAgent(t, s, project, broker, nil)

	stale := time.Now().Add(-time.Hour)
	agent.Generation = 1
	agent.Phase = string(state.PhaseStarting)
	agent.ReincarnationState = store.ReincarnationStateStarting
	agent.ReincarnationUpdatedAt = &stale
	require.NoError(t, s.UpdateAgent(ctx, agent))

	var once sync.Once
	installStoreFault(t, srv, func(inner store.Store, _ *storeFaultSwitch) *hubstorefakes.HookStore {
		return &hubstorefakes.HookStore{
			Store: inner,
			OnListAgentsWithStaleNonTerminalReincarnationState: func(ctx context.Context, olderThan time.Time) ([]*store.Agent, error) {
				orphans, err := inner.ListAgentsWithStaleNonTerminalReincarnationState(ctx, olderThan)
				if err == nil && len(orphans) > 0 {
					once.Do(func() {
						// Simulate a previous reset + fresh reincarnation #2 claim
						// landing before Pass 2 writes.
						cur, gerr := inner.GetAgent(ctx, agent.ID)
						require.NoError(t, gerr)
						claimedAt := time.Now()
						cur.Phase = string(state.PhaseStopping)
						cur.ReincarnationState = store.ReincarnationStatePending
						cur.ReincarnationUpdatedAt = &claimedAt
						cur.Message = "migrating to generation 2"
						require.NoError(t, inner.UpdateAgent(ctx, cur))
						require.NoError(t, inner.CreateAgentReincarnation(ctx, &store.AgentReincarnation{
							AgentID:        agent.ID,
							FromGeneration: 1,
							ToGeneration:   2,
							State:          store.AgentReincarnationStatePending,
						}))
					})
				}
				return orphans, err
			},
		}
	})

	// Even with a future cutoff, the fence must reject the stale orphan write.
	swept, err := srv.sweepStaleReincarnationsOlderThan(ctx, time.Now().Add(time.Hour))
	require.NoError(t, err)
	assert.Equal(t, 0, swept)

	got, err := s.GetAgent(ctx, agent.ID)
	require.NoError(t, err)
	assert.Equal(t, store.ReincarnationStatePending, got.ReincarnationState)
	assert.Equal(t, string(state.PhaseStopping), got.Phase)
	assert.Equal(t, "migrating to generation 2", got.Message)
}

// TestReincarnateOrphanSweep_ExcludesSoftDeletedOrphan covers D1a
// (ptone/scion#10731): soft-deleted agents with a stale non-terminal
// reincarnation_state are excluded from the orphan query and never retried.
func TestReincarnateOrphanSweep_ExcludesSoftDeletedOrphan(t *testing.T) {
	ctx := context.Background()
	disp := newReincarnateTestDispatcher()
	srv, s, project, broker := setupReincarnateTestServer(t, disp)
	agent := newReincarnateTestAgent(t, s, project, broker, nil)

	stale := time.Now().Add(-time.Hour)
	agent.ReincarnationState = store.ReincarnationStateStarting
	agent.ReincarnationUpdatedAt = &stale
	require.NoError(t, s.UpdateAgent(ctx, agent))
	deletedAt := time.Now()
	n, err := s.FinalizeAgentDeletion(ctx, agent.ID, store.DeletionPredicate{}, store.DeletionFinalizeSoft,
		store.DeletionFields{DeletedAt: &deletedAt}, nil)
	require.NoError(t, err)
	require.Equal(t, 1, n)

	swept, err := srv.sweepStaleReincarnationsOlderThan(ctx, time.Now().Add(time.Hour))
	require.NoError(t, err)
	assert.Equal(t, 0, swept)

	got, err := s.GetAgent(ctx, agent.ID)
	require.NoError(t, err)
	assert.False(t, got.DeletedAt.IsZero(), "soft-deleted agent remains soft-deleted")
	assert.Equal(t, store.ReincarnationStateStarting, got.ReincarnationState)
}

// rollbackRaceMoveDispatcher hooks DispatchAgentDeleteLocalOnly so a test can
// inject a sweep + second reincarnation claim during rollbackMoveTarget
// (ptone/scion#10731 D1b).
type rollbackRaceMoveDispatcher struct {
	*reincarnateTestDispatcher
	once     sync.Once
	onDelete func()
}

func (d *rollbackRaceMoveDispatcher) DispatchAgentDeleteLocalOnly(ctx context.Context, agent *store.Agent) error {
	if d.onDelete != nil {
		d.once.Do(d.onDelete)
	}
	return d.reincarnateTestDispatcher.DispatchAgentDeleteLocalOnly(ctx, agent)
}

// TestReincarnateMoveRollback_FencedAgainstNewerReincarnation covers D1b
// (ptone/scion#10731): when failMoveAndRollBack has CASed R1 to failed and is
// executing rollbackMoveTarget, if the sweep clears the agent and a second
// reincarnation R2 (at the exact same FromGeneration=1) claims the agent in
// that window, R1's rollbackMove + writeFailedAgent must abort on the fence
// and leave R2's agent state intact.
func TestReincarnateMoveRollback_FencedAgainstNewerReincarnation(t *testing.T) {
	ctx := context.Background()
	f := setupMoveFixture(t, true, nil)
	raceDisp := &rollbackRaceMoveDispatcher{reincarnateTestDispatcher: f.disp}
	f.disp.moveProvisionErr = errors.New("simulated target provision failure")
	f.srv.SetDispatcher(raceDisp)

	r2Cfg := &store.AgentAppliedConfig{
		Harness: "claude",
		Image:   "r2-image:v2",
		Profile: "r2-profile",
	}
	var r2ID string
	r2Claimed := make(chan struct{})
	raceDisp.onDelete = func() {
		// R1's record is already "failed" here, and rollbackMoveTarget is in
		// flight. Simulate the sweep clearing the agent and R2 claiming it at
		// the same generation (FromGeneration=1 -> ToGeneration=2).
		cur, err := f.s.GetAgent(ctx, f.agent.ID)
		require.NoError(t, err)
		now := time.Now().Add(time.Second)
		cur.ReincarnationState = store.ReincarnationStateFailed
		cur.Phase = "error"
		cur.ReincarnationUpdatedAt = &now
		require.NoError(t, f.s.UpdateAgent(ctx, cur))

		cur, err = f.s.GetAgent(ctx, f.agent.ID)
		require.NoError(t, err)
		claimAt := now.Add(time.Second)
		_, err = f.s.ClaimAgentReincarnation(ctx, cur.ID, cur.StateVersion, claimAt)
		require.NoError(t, err)

		cur, err = f.s.GetAgent(ctx, f.agent.ID)
		require.NoError(t, err)
		cur.Phase = string(state.PhaseStopping)
		cur.RuntimeBrokerID = f.dst.ID
		cur.AppliedConfig = r2Cfg
		cur.Message = "r2 in flight"
		require.NoError(t, f.s.UpdateAgent(ctx, cur))

		rec2 := &store.AgentReincarnation{
			AgentID:        f.agent.ID,
			FromGeneration: 1,
			ToGeneration:   2,
			State:          store.AgentReincarnationStatePending,
			RequestedAt:    claimAt,
		}
		require.NoError(t, f.s.CreateAgentReincarnation(ctx, rec2))
		r2ID = rec2.ID
		close(r2Claimed)
	}

	rec := f.reincarnate(t, ReincarnateAgentRequest{Handoff: "move-r1", TargetBroker: f.dst.ID})
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())

	select {
	case <-r2Claimed:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for rollbackMoveTarget hook")
	}

	// Wait briefly for R1's worker goroutine to finish its rollback path after
	// rollbackMoveTarget returns.
	require.Eventually(t, func() bool {
		recs, err := f.s.ListAgentReincarnations(ctx, f.agent.ID)
		if err != nil || len(recs) < 2 {
			return false
		}
		for _, r := range recs {
			if r.ID != r2ID && r.State == store.AgentReincarnationStateFailed {
				return true
			}
		}
		return false
	}, 5*time.Second, 20*time.Millisecond)
	// Give R1's goroutine a moment to complete post-delete rollback steps.
	time.Sleep(150 * time.Millisecond)

	got, err := f.s.GetAgent(ctx, f.agent.ID)
	require.NoError(t, err)
	assert.Equal(t, store.ReincarnationStatePending, got.ReincarnationState, "R1 rollback must not clobber R2's reincarnation state")
	assert.Equal(t, string(state.PhaseStopping), got.Phase, "R1 rollback must not overwrite R2's phase to error")
	assert.Equal(t, f.dst.ID, got.RuntimeBrokerID, "R1 rollback must not revert R2's broker assignment")
	assert.Equal(t, "r2 in flight", got.Message, "R1 rollback must not overwrite R2's message")
	require.NotNil(t, got.AppliedConfig)
	assert.Equal(t, "r2-image:v2", got.AppliedConfig.Image, "R1 rollback must not restore R1's previous config over R2")
}

// TestReincarnateWorkerStepsAndTouch_FencedWhenOwnershipLost covers D1b
// (ptone/scion#10731) for worker steps, touchReincarnation, and
// writeFailedAgent: once a worker's record has been failed by the sweep and a
// newer reincarnation R2 owns the agent, R1's fenced writes must abort without
// modifying the agent.
func TestReincarnateWorkerStepsAndTouch_FencedWhenOwnershipLost(t *testing.T) {
	ctx := context.Background()
	disp := newReincarnateTestDispatcher()
	srv, s, project, broker := setupReincarnateTestServer(t, disp)
	agent := newReincarnateTestAgent(t, s, project, broker, nil)

	// R1 was failed by the sweep; R2 now owns the agent at the same generation.
	t1 := time.Now().Add(-5 * time.Minute)
	rec1 := &store.AgentReincarnation{
		AgentID:        agent.ID,
		FromGeneration: 1,
		ToGeneration:   2,
		State:          store.AgentReincarnationStateFailed,
		RequestedAt:    t1,
	}
	require.NoError(t, s.CreateAgentReincarnation(ctx, rec1))

	t2 := time.Now()
	_, err := s.ClaimAgentReincarnation(ctx, agent.ID, agent.StateVersion, t2)
	require.NoError(t, err)
	cur, err := s.GetAgent(ctx, agent.ID)
	require.NoError(t, err)
	cur.Phase = string(state.PhaseStopping)
	cur.Message = "r2 active"
	require.NoError(t, s.UpdateAgent(ctx, cur))

	rec2 := &store.AgentReincarnation{
		AgentID:        agent.ID,
		FromGeneration: 1,
		ToGeneration:   2,
		State:          store.AgentReincarnationStatePending,
		RequestedAt:    t2,
	}
	require.NoError(t, s.CreateAgentReincarnation(ctx, rec2))

	// 1. Stale worker step (expecting R1 in provisioning) must fail with fence lost.
	_, err = srv.updateReincarnationStep(ctx, agent.ID, reincarnationStepUpdate{
		reincarnationState: store.ReincarnationStateProvisioning,
		phase:              string(state.PhaseProvisioning),
		message:            reincarnateStrPtr("stale r1 step"),
		fence:              reincarnationRecordFence(rec1.ID, store.AgentReincarnationStateProvisioning),
	}, reincarnationStepMaxAttempts)
	require.ErrorIs(t, err, errReincarnationFenceLost)

	// 2. Stale writeFailedAgent for R1 (whose record IS in state failed, but
	// superseded by R2) must abort and return false.
	applied := srv.writeFailedAgent(ctx, agent.ID, rec1.ID, store.EdgeDeactivationReincarnateFailed, "stale r1 error", &store.AgentAppliedConfig{Image: "old-r1"}, time.Now())
	assert.False(t, applied)

	// 3. touchReincarnation for R1 (whose record is failed, not stopping) must
	// return (false, nil) and leave R2 untouched.
	ok, err := srv.touchReincarnation(ctx, agent.ID, rec1.ID, store.AgentReincarnationStateStopping, reincarnateStrPtr("stale r1 touch"))
	require.NoError(t, err)
	assert.False(t, ok)

	got, err := s.GetAgent(ctx, agent.ID)
	require.NoError(t, err)
	assert.Equal(t, store.ReincarnationStatePending, got.ReincarnationState)
	assert.Equal(t, string(state.PhaseStopping), got.Phase)
	assert.Equal(t, "r2 active", got.Message)
}

// TestReincarnateTouch_FencedBetweenRecordCASAndAgentWrite covers D1b
// (ptone/scion#10731) for touchReincarnation: if the sweep fails R1 and R2
// claims the agent in the window between TryAdvanceAgentReincarnation and
// updateReincarnationStep, touchReincarnation must detect fence loss, return
// (false, nil), and leave R2 untouched.
func TestReincarnateTouch_FencedBetweenRecordCASAndAgentWrite(t *testing.T) {
	ctx := context.Background()
	disp := newReincarnateTestDispatcher()
	srv, s, project, broker := setupReincarnateTestServer(t, disp)
	agent := newReincarnateTestAgent(t, s, project, broker, nil)

	t1 := time.Now().Add(-time.Minute)
	_, err := s.ClaimAgentReincarnation(ctx, agent.ID, agent.StateVersion, t1)
	require.NoError(t, err)
	cur, err := s.GetAgent(ctx, agent.ID)
	require.NoError(t, err)
	cur.ReincarnationState = store.ReincarnationStateStopping
	require.NoError(t, s.UpdateAgent(ctx, cur))

	rec1 := &store.AgentReincarnation{
		AgentID:        agent.ID,
		FromGeneration: 1,
		ToGeneration:   2,
		State:          store.AgentReincarnationStateStopping,
		RequestedAt:    t1,
	}
	require.NoError(t, s.CreateAgentReincarnation(ctx, rec1))

	var once sync.Once
	installStoreFault(t, srv, func(inner store.Store, _ *storeFaultSwitch) *hubstorefakes.HookStore {
		return &hubstorefakes.HookStore{
			Store: inner,
			OnTryAdvanceAgentReincarnation: func(ctx context.Context, r *store.AgentReincarnation, expectState string, olderThan time.Time) (bool, error) {
				ok, err := inner.TryAdvanceAgentReincarnation(ctx, r, expectState, olderThan)
				if ok && err == nil {
					once.Do(func() {
						// Sweep fails R1 and R2 claims the agent right before
						// touchReincarnation's updateReincarnationStep runs.
						failNow := time.Now().Add(time.Second)
						advOK, aerr := inner.TryAdvanceAgentReincarnation(ctx, &store.AgentReincarnation{
							ID:        rec1.ID,
							State:     store.AgentReincarnationStateFailed,
							UpdatedAt: failNow,
							Error:     "swept",
						}, store.AgentReincarnationStateStopping, time.Time{})
						require.NoError(t, aerr)
						require.True(t, advOK)

						a, gerr := inner.GetAgent(ctx, agent.ID)
						require.NoError(t, gerr)
						a.ReincarnationState = store.ReincarnationStateFailed
						require.NoError(t, inner.UpdateAgent(ctx, a))

						a, gerr = inner.GetAgent(ctx, agent.ID)
						require.NoError(t, gerr)
						claimAt := failNow.Add(time.Second)
						_, cerr := inner.ClaimAgentReincarnation(ctx, a.ID, a.StateVersion, claimAt)
						require.NoError(t, cerr)

						a, gerr = inner.GetAgent(ctx, agent.ID)
						require.NoError(t, gerr)
						a.Message = "r2 owns agent"
						require.NoError(t, inner.UpdateAgent(ctx, a))

						require.NoError(t, inner.CreateAgentReincarnation(ctx, &store.AgentReincarnation{
							AgentID:        agent.ID,
							FromGeneration: 1,
							ToGeneration:   2,
							State:          store.AgentReincarnationStatePending,
							RequestedAt:    claimAt,
						}))
					})
				}
				return ok, err
			},
		}
	})

	ok, err := srv.touchReincarnation(ctx, agent.ID, rec1.ID, store.AgentReincarnationStateStopping, reincarnateStrPtr("stale r1 touch msg"))
	require.NoError(t, err)
	assert.False(t, ok, "touchReincarnation must report CAS lost when ownership fence fails")

	got, err := s.GetAgent(ctx, agent.ID)
	require.NoError(t, err)
	assert.Equal(t, store.ReincarnationStatePending, got.ReincarnationState)
	assert.Equal(t, "r2 owns agent", got.Message)
}
