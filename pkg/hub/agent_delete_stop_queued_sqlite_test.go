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
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stopQueuedDeleteDispatcher is a minimal AgentDispatcher whose start and
// delete handlers are supplied by the test.
type stopQueuedDeleteDispatcher struct {
	*claimTestDispatcher
	onStart  func(ctx context.Context, a *store.Agent) error
	onDelete func(ctx context.Context, a *store.Agent) error
}

func (d *stopQueuedDeleteDispatcher) DispatchAgentStart(ctx context.Context, a *store.Agent, _ string, _ bool) error {
	if d.onStart != nil {
		return d.onStart(ctx, a)
	}
	return nil
}

func (d *stopQueuedDeleteDispatcher) DispatchAgentDelete(ctx context.Context, a *store.Agent, _, _, _ bool, _ time.Time) error {
	if d.onDelete != nil {
		return d.onDelete(ctx, a)
	}
	return nil
}

// TestFailedDeleteDuringStartOfStopQueued_KeepsStoppedIntentAndReleasesCapacity
// reproduces ptone/scion#5497 end-to-end: a queued-stop agent whose start is
// interrupted by a delete claim (ErrDeleteInProgress), followed by the delete
// failing and rolling back. The rollback must keep run_intent=stopped so a
// fresh complete inventory settles stop_queued and releases both broker and
// project capacity slots. Retrying the failed delete is idempotent.
func TestFailedDeleteDuringStartOfStopQueued_KeepsStoppedIntentAndReleasesCapacity(t *testing.T) {
	ctx := context.Background()
	f, cd, a := newClaimFixture(t)
	setBrokerAgentCeiling(t, f.s, 5)
	setProjectAgentCeiling(t, f.s, 5)

	_, err := f.srv.checkAndReserveBrokerQuota(ctx, a)
	require.NoError(t, err)
	_, err = f.srv.checkAndReserveProjectQuota(ctx, a)
	require.NoError(t, err)
	queueStop(t, f, a, "")

	var plan *agentDeletionPlan
	disp := &stopQueuedDeleteDispatcher{
		claimTestDispatcher: cd,
		onStart: func(c context.Context, ag *store.Agent) error {
			var cerr error
			plan, cerr = f.srv.claimAgentDeletion(c, ag.ID, agentDeleteParams{requestedBy: "test-delete"})
			require.NoError(t, cerr)
			require.NotNil(t, plan)
			return fmt.Errorf("%w: %w: %w", ErrLaunchInvalidPhase, store.ErrInvalidPhase, store.ErrDeleteInProgress)
		},
		onDelete: func(context.Context, *store.Agent) error {
			return errors.New("broker delete failed")
		},
	}
	f.srv.SetDispatcher(disp)

	before := getAgent(t, f.s, a.ID)
	err = f.srv.startAgentCore(ctx, before, StartOpts{Kind: store.StartClaimUser})
	require.Error(t, err)
	require.False(t, startDidNotHappen(err), "start path must still leave a delete-held row to the delete engine")

	mid := getAgent(t, f.s, a.ID)
	require.Equal(t, store.RunIntentRunning, mid.RunIntent, "start path must not write run_intent on a delete-held row")
	require.Equal(t, containerStatusStopQueued, mid.ContainerStatus)

	out := <-f.srv.runAgentDeletion(ctx, plan)
	require.Equal(t, deletionOutcomeFailed, out.kind)

	after := getAgent(t, f.s, a.ID)
	assert.Equal(t, store.DeletionStateFailed, after.DeletionState)
	assert.Equal(t, string(state.PhaseStopped), after.Phase)
	assert.Equal(t, containerStatusStopQueued, after.ContainerStatus)
	assert.Equal(t, store.RunIntentStopped, after.RunIntent, "failed delete must keep run_intent=stopped on stop_queued row")
	assert.True(t, store.QueuedStopStillIntended(after), "queued stop must remain eligible for settle/backstop")
	// Fail closed immediately after failed delete: teardown was not confirmed.
	assert.True(t, hasReservation(t, f.s, store.LimitMaxAgentsPerBroker, a.ID), "broker slot stays held until teardown or absence is confirmed")
	assert.True(t, hasReservation(t, f.s, store.LimitMaxAgentsPerProject, a.ID), "project slot stays held until teardown or absence is confirmed")

	// Idempotent on retry: a second failed delete leaves the row in the same
	// stop_queued + RunIntentStopped state.
	plan2, err := f.srv.claimAgentDeletion(ctx, a.ID, agentDeleteParams{requestedBy: "test-delete-retry"})
	require.NoError(t, err)
	require.NotNil(t, plan2)
	out2 := <-f.srv.runAgentDeletion(ctx, plan2)
	require.Equal(t, deletionOutcomeFailed, out2.kind)
	afterRetry := getAgent(t, f.s, a.ID)
	assert.Equal(t, store.DeletionStateFailed, afterRetry.DeletionState)
	assert.Equal(t, string(state.PhaseStopped), afterRetry.Phase)
	assert.Equal(t, containerStatusStopQueued, afterRetry.ContainerStatus)
	assert.Equal(t, store.RunIntentStopped, afterRetry.RunIntent)

	// Once a fresh complete inventory confirms the container is gone,
	// settleQueuedStops conditionally releases both broker and project slots.
	f.srv.SetDispatcher(nil)
	f.heartbeat(completeInventory())
	assert.False(t, hasReservation(t, f.s, store.LimitMaxAgentsPerBroker, a.ID), "broker slot must be released once dead stop_queued row is settled")
	assert.False(t, hasReservation(t, f.s, store.LimitMaxAgentsPerProject, a.ID), "project slot must be released once dead stop_queued row is settled")
	settled := getAgent(t, f.s, a.ID)
	assert.Equal(t, "stopped", settled.ContainerStatus)
	assert.Empty(t, settled.Message)
}

// TestFailedDeleteDuringStartOfStopQueued_LiveAgentKeepsRunningIntentAndSlot
// verifies that rollbackKeepsStoppedIntent fails closed whenever the row is
// live or still starting: a live running phase, active launch, held start
// claim, or local lifecycle op always restores run_intent=running and never
// releases the agent's broker or project slot.
func TestFailedDeleteDuringStartOfStopQueued_LiveAgentKeepsRunningIntentAndSlot(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, f *reconcileFixture, a *store.Agent) (cleanup func())
	}{
		{
			name: "live running phase with stale stop_queued",
			setup: func(t *testing.T, f *reconcileFixture, a *store.Agent) func() {
				ctx := context.Background()
				require.NoError(t, f.s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{
					Phase:           string(state.PhaseRunning),
					ContainerStatus: containerStatusStopQueued,
				}))
				_, err := f.s.SetRunIntent(ctx, a.ID, store.RunIntentRunning)
				require.NoError(t, err)
				return func() {}
			},
		},
		{
			name: "active async launch still in flight",
			setup: func(t *testing.T, f *reconcileFixture, a *store.Agent) func() {
				ctx := context.Background()
				_, err := f.s.SetRunIntent(ctx, a.ID, store.RunIntentRunning)
				require.NoError(t, err)
				require.NoError(t, f.s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{
					Phase:           string(state.PhaseStarting),
					ContainerStatus: containerStatusStopQueued,
				}))
				_, err = f.s.BeginStartLaunch(ctx, a.ID, store.LaunchKindStart, time.Minute, store.BeginLaunchOptions{
					PriorPhase: string(state.PhaseStopped),
				})
				require.NoError(t, err)
				return func() {}
			},
		},
		{
			name: "non-stop start claim still held",
			setup: func(t *testing.T, f *reconcileFixture, a *store.Agent) func() {
				ctx := context.Background()
				require.NoError(t, f.s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{
					Phase:           string(state.PhaseStopped),
					ContainerStatus: containerStatusStopQueued,
				}))
				_, err := f.s.ClaimAgentStart(ctx, a.ID, "hub-live", store.StartClaimUser, "", time.Minute)
				require.NoError(t, err)
				_, err = f.s.SetRunIntent(ctx, a.ID, store.RunIntentRunning)
				require.NoError(t, err)
				return func() {}
			},
		},
		{
			name: "local lifecycle op active",
			setup: func(t *testing.T, f *reconcileFixture, a *store.Agent) func() {
				ctx := context.Background()
				require.NoError(t, f.s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{
					Phase:           string(state.PhaseStopped),
					ContainerStatus: containerStatusStopQueued,
				}))
				_, err := f.s.SetRunIntent(ctx, a.ID, store.RunIntentRunning)
				require.NoError(t, err)
				return f.srv.beginLifecycleOp(a.ID)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			f, cd, a := newClaimFixture(t)
			setBrokerAgentCeiling(t, f.s, 5)
			setProjectAgentCeiling(t, f.s, 5)
			_, err := f.srv.checkAndReserveBrokerQuota(ctx, a)
			require.NoError(t, err)
			_, err = f.srv.checkAndReserveProjectQuota(ctx, a)
			require.NoError(t, err)

			cleanup := tc.setup(t, f, a)
			defer cleanup()

			f.srv.SetDispatcher(&stopQueuedDeleteDispatcher{
				claimTestDispatcher: cd,
				onDelete:            func(context.Context, *store.Agent) error { return errors.New("broker boom") },
			})

			plan, err := f.srv.claimAgentDeletion(ctx, a.ID, agentDeleteParams{requestedBy: "test-live"})
			require.NoError(t, err)
			require.NotNil(t, plan)

			out := <-f.srv.runAgentDeletion(ctx, plan)
			require.Equal(t, deletionOutcomeFailed, out.kind)

			got := getAgent(t, f.s, a.ID)
			assert.Equal(t, store.DeletionStateFailed, got.DeletionState)
			assert.Equal(t, store.RunIntentRunning, got.RunIntent, "live/in-flight agent must restore run_intent=running")
			assert.True(t, hasReservation(t, f.s, store.LimitMaxAgentsPerBroker, a.ID), "live agent broker slot must never be released")
			assert.True(t, hasReservation(t, f.s, store.LimitMaxAgentsPerProject, a.ID), "live agent project slot must never be released")
		})
	}
}

// TestFailedDeleteDuringStartOfStopQueued_InTxDecisionBeatsStaleSnapshot
// verifies that the keep-stopped-intent decision is made INSIDE
// UpdateAgentDeletion's Derive transaction on the locked current row, not from
// plan.snapshot or an out-of-transaction pre-read. If the row transitions to a
// live state before rollback's UpdateAgentDeletion commits, rollback must
// observe the live row inside Derive and restore run_intent=running.
func TestFailedDeleteDuringStartOfStopQueued_InTxDecisionBeatsStaleSnapshot(t *testing.T) {
	ctx := context.Background()
	f, cd, a := newClaimFixture(t)
	setBrokerAgentCeiling(t, f.s, 5)
	setProjectAgentCeiling(t, f.s, 5)
	_, err := f.srv.checkAndReserveBrokerQuota(ctx, a)
	require.NoError(t, err)
	_, err = f.srv.checkAndReserveProjectQuota(ctx, a)
	require.NoError(t, err)

	// Start with a stop_queued row whose pre-delete intent is running so
	// plan.snapshot looks like a dead stop_queued row.
	require.NoError(t, f.s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{
		Phase:           string(state.PhaseStopped),
		ContainerStatus: containerStatusStopQueued,
	}))
	_, err = f.s.SetRunIntent(ctx, a.ID, store.RunIntentRunning)
	require.NoError(t, err)

	var mutated bool
	_, fault := installStoreFault(t, f.srv, func(inner store.Store, sw *storeFaultSwitch) store.Store {
		return &hubstorefakes.HookStore{
			Store: inner,
			Fault: sw,
			OnUpdateAgentDeletion: func(c context.Context, id string, pred store.DeletionPredicate, set store.DeletionFields) (int, error) {
				if id == a.ID && set.State != nil && *set.State == store.DeletionStateFailed && !mutated {
					mutated = true
					// Mutate the stored row right before rollback's transaction
					// locks it: container_status is no longer stop_queued.
					require.NoError(t, inner.UpdateAgentStatus(c, a.ID, store.AgentStatusUpdate{
						ContainerStatus: "running",
					}))
				}
				return inner.UpdateAgentDeletion(c, id, pred, set)
			},
		}
	})

	f.srv.SetDispatcher(&stopQueuedDeleteDispatcher{
		claimTestDispatcher: cd,
		onDelete:            func(context.Context, *store.Agent) error { return errors.New("broker boom") },
	})

	plan, err := f.srv.claimAgentDeletion(ctx, a.ID, agentDeleteParams{requestedBy: "test-intx"})
	require.NoError(t, err)
	require.NotNil(t, plan)
	require.Equal(t, containerStatusStopQueued, plan.snapshot.ContainerStatus, "claim snapshot saw stop_queued")

	fault.Arm()
	out := <-f.srv.runAgentDeletion(ctx, plan)
	require.Equal(t, deletionOutcomeFailed, out.kind)
	require.True(t, mutated, "hook must have fired on rollback's UpdateAgentDeletion")

	got := getAgent(t, f.s, a.ID)
	assert.Equal(t, "running", got.ContainerStatus)
	assert.Equal(t, store.RunIntentRunning, got.RunIntent, "in-tx Derive must see live cur and restore run_intent=running")
	assert.True(t, hasReservation(t, f.s, store.LimitMaxAgentsPerBroker, a.ID))
	assert.True(t, hasReservation(t, f.s, store.LimitMaxAgentsPerProject, a.ID))
}

// TestFailedDeleteDuringStartOfStopQueued_ConcurrentStartRacingPostRollbackKeepsSlot
// verifies that a concurrent start/restart that wins the row immediately after
// UpdateAgentDeletion releases the delete hold (DeletionStateFailed) keeps its
// running intent and capacity slots, both when dispatch's swapRunIntent
// succeeded and when it failed (exercising the CAS RevertRunIntent fallback).
func TestFailedDeleteDuringStartOfStopQueued_ConcurrentStartRacingPostRollbackKeepsSlot(t *testing.T) {
	for _, failSwap := range []bool{false, true} {
		name := "swap_succeeded"
		if failSwap {
			name = "swap_failed_cas_fallback"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			f, cd, a := newClaimFixture(t)
			setBrokerAgentCeiling(t, f.s, 5)
			setProjectAgentCeiling(t, f.s, 5)
			_, err := f.srv.checkAndReserveBrokerQuota(ctx, a)
			require.NoError(t, err)
			_, err = f.srv.checkAndReserveProjectQuota(ctx, a)
			require.NoError(t, err)

			require.NoError(t, f.s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{
				Phase:           string(state.PhaseStopped),
				ContainerStatus: containerStatusStopQueued,
			}))
			oldIntentAt, err := f.s.SetRunIntent(ctx, a.ID, store.RunIntentRunning)
			require.NoError(t, err)

			var raced bool
			var newIntentAt time.Time
			_, fault := installStoreFault(t, f.srv, func(inner store.Store, sw *storeFaultSwitch) store.Store {
				return &hubstorefakes.HookStore{
					Store: inner,
					Fault: sw,
					OnSwapRunIntent: func(c context.Context, id string, intent store.RunIntent) (store.RunIntent, time.Time, error) {
						if failSwap && id == a.ID && intent == store.RunIntentStopped {
							return "", time.Time{}, errors.New("transient swap failure")
						}
						return inner.SwapRunIntent(c, id, intent)
					},
					OnUpdateAgentDeletion: func(c context.Context, id string, pred store.DeletionPredicate, set store.DeletionFields) (int, error) {
						n, uerr := inner.UpdateAgentDeletion(c, id, pred, set)
						if uerr == nil && n == 1 && id == a.ID && set.State != nil && *set.State == store.DeletionStateFailed && !raced {
							raced = true
							// Immediately after the delete hold clears, a
							// concurrent start/restart claims the row and
							// writes a newer running intent. nextRunIntentAt
							// guarantees strictly monotonic RunIntentAt per row.
							var rerr error
							newIntentAt, rerr = inner.SetRunIntent(c, a.ID, store.RunIntentRunning)
							require.NoError(t, rerr)
							require.True(t, newIntentAt.After(oldIntentAt))
							require.NoError(t, inner.UpdateAgentStatus(c, a.ID, store.AgentStatusUpdate{
								Phase:           string(state.PhaseRunning),
								ContainerStatus: "running",
							}))
						}
						return n, uerr
					},
				}
			})

			f.srv.SetDispatcher(&stopQueuedDeleteDispatcher{
				claimTestDispatcher: cd,
				onDelete:            func(context.Context, *store.Agent) error { return errors.New("broker boom") },
			})

			plan, err := f.srv.claimAgentDeletion(ctx, a.ID, agentDeleteParams{requestedBy: "test-race"})
			require.NoError(t, err)
			require.NotNil(t, plan)

			fault.Arm()
			out := <-f.srv.runAgentDeletion(ctx, plan)
			require.Equal(t, deletionOutcomeFailed, out.kind)
			require.True(t, raced)

			got := getAgent(t, f.s, a.ID)
			assert.Equal(t, store.RunIntentRunning, got.RunIntent, "racing start must keep run_intent=running")
			require.NotNil(t, got.RunIntentAt)
			assert.Equal(t, newIntentAt.UTC().Truncate(time.Microsecond), got.RunIntentAt.UTC().Truncate(time.Microsecond))
			assert.Equal(t, string(state.PhaseRunning), got.Phase)
			assert.Equal(t, "running", got.ContainerStatus)
			assert.True(t, hasReservation(t, f.s, store.LimitMaxAgentsPerBroker, a.ID), "racing start broker slot must stay held")
			assert.True(t, hasReservation(t, f.s, store.LimitMaxAgentsPerProject, a.ID), "racing start project slot must stay held")
		})
	}
}

// TestFailedDeleteDuringStartOfStopQueued_SwapFailureUsesCASFallbackToStopIntent
// verifies the positive no-race !e.intentRecorded CAS fallback path in
// deletionEngine.rollback: when dispatch's swapRunIntent fails on a dead
// stop_queued row whose prior phase is stopped and no concurrent start races
// after UpdateAgentDeletion, rollback must flip run_intent from running to
// stopped via RevertRunIntent so settleQueuedStops can later release capacity.
func TestFailedDeleteDuringStartOfStopQueued_SwapFailureUsesCASFallbackToStopIntent(t *testing.T) {
	ctx := context.Background()
	f, cd, a := newClaimFixture(t)
	setBrokerAgentCeiling(t, f.s, 5)
	setProjectAgentCeiling(t, f.s, 5)
	_, err := f.srv.checkAndReserveBrokerQuota(ctx, a)
	require.NoError(t, err)
	_, err = f.srv.checkAndReserveProjectQuota(ctx, a)
	require.NoError(t, err)

	require.NoError(t, f.s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{
		Phase:           string(state.PhaseStopped),
		ContainerStatus: containerStatusStopQueued,
	}))
	_, err = f.s.SetRunIntent(ctx, a.ID, store.RunIntentRunning)
	require.NoError(t, err)

	var swapFailed bool
	_, fault := installStoreFault(t, f.srv, func(inner store.Store, sw *storeFaultSwitch) store.Store {
		return &hubstorefakes.HookStore{
			Store: inner,
			Fault: sw,
			OnSwapRunIntent: func(c context.Context, id string, intent store.RunIntent) (store.RunIntent, time.Time, error) {
				if id == a.ID && intent == store.RunIntentStopped {
					swapFailed = true
					return "", time.Time{}, errors.New("transient swap failure")
				}
				return inner.SwapRunIntent(c, id, intent)
			},
		}
	})

	f.srv.SetDispatcher(&stopQueuedDeleteDispatcher{
		claimTestDispatcher: cd,
		onDelete:            func(context.Context, *store.Agent) error { return errors.New("broker boom") },
	})

	plan, err := f.srv.claimAgentDeletion(ctx, a.ID, agentDeleteParams{requestedBy: "test-cas-fallback"})
	require.NoError(t, err)
	require.NotNil(t, plan)

	fault.Arm()
	out := <-f.srv.runAgentDeletion(ctx, plan)
	require.Equal(t, deletionOutcomeFailed, out.kind)
	require.True(t, swapFailed, "injected swap failure must have fired so intentRecorded stays false")

	got := getAgent(t, f.s, a.ID)
	assert.Equal(t, store.DeletionStateFailed, got.DeletionState)
	assert.Equal(t, string(state.PhaseStopped), got.Phase)
	assert.Equal(t, containerStatusStopQueued, got.ContainerStatus)
	assert.Equal(t, store.RunIntentStopped, got.RunIntent, "CAS fallback must flip run_intent to stopped when swap failed")
	assert.True(t, store.QueuedStopStillIntended(got))
	// Fail closed immediately after failed delete until absence is confirmed.
	assert.True(t, hasReservation(t, f.s, store.LimitMaxAgentsPerBroker, a.ID))
	assert.True(t, hasReservation(t, f.s, store.LimitMaxAgentsPerProject, a.ID))

	// A fresh complete inventory settles stop_queued and releases both slots.
	f.srv.SetDispatcher(nil)
	f.heartbeat(completeInventory())
	assert.False(t, hasReservation(t, f.s, store.LimitMaxAgentsPerBroker, a.ID))
	assert.False(t, hasReservation(t, f.s, store.LimitMaxAgentsPerProject, a.ID))
}
