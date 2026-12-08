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
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stopQueuedRollbackMemState holds an in-memory agent row backing a
// *hubstorefakes.HookStore so deletionEngine.rollback is exercised under both
// SQLite and NOSQLITE=1 builds without adding a new store.Store embed.
type stopQueuedRollbackMemState struct {
	mu              sync.Mutex
	agent           *store.Agent
	failSwap        bool
	beforeDelUpdate func(a *store.Agent)
	afterDelUpdate  func(a *store.Agent)
}

func (m *stopQueuedRollbackMemState) store() *hubstorefakes.HookStore {
	return &hubstorefakes.HookStore{
		OnGetAgent: func(_ context.Context, id string) (*store.Agent, error) {
			m.mu.Lock()
			defer m.mu.Unlock()
			if m.agent == nil || m.agent.ID != id {
				return nil, store.ErrNotFound
			}
			cp := *m.agent
			if m.agent.RunIntentAt != nil {
				t := *m.agent.RunIntentAt
				cp.RunIntentAt = &t
			}
			return &cp, nil
		},
		OnSwapRunIntent: func(_ context.Context, id string, intent store.RunIntent) (store.RunIntent, time.Time, error) {
			m.mu.Lock()
			defer m.mu.Unlock()
			if m.failSwap {
				return "", time.Time{}, errors.New("injected swap error")
			}
			if m.agent == nil || m.agent.ID != id {
				return "", time.Time{}, store.ErrNotFound
			}
			prior := m.agent.RunIntent
			now := time.Now().UTC()
			m.agent.RunIntent = intent
			m.agent.RunIntentAt = &now
			return prior, now, nil
		},
		OnRevertRunIntent: func(_ context.Context, id string, expectedIntent store.RunIntent, expectedAt time.Time, restore store.RunIntent) (bool, error) {
			m.mu.Lock()
			defer m.mu.Unlock()
			if m.agent == nil || m.agent.ID != id {
				return false, store.ErrNotFound
			}
			if m.agent.RunIntent != expectedIntent || m.agent.RunIntentAt == nil || !m.agent.RunIntentAt.Equal(expectedAt) {
				return false, nil
			}
			m.agent.RunIntent = restore
			return true, nil
		},
		OnUpdateAgentDeletion: func(_ context.Context, id string, pred store.DeletionPredicate, set store.DeletionFields) (int, error) {
			m.mu.Lock()
			if m.agent == nil || m.agent.ID != id {
				m.mu.Unlock()
				return 0, nil
			}
			if m.beforeDelUpdate != nil {
				m.beforeDelUpdate(m.agent)
			}
			if !pred.Matches(m.agent) {
				m.mu.Unlock()
				return 0, nil
			}
			if set.Derive != nil {
				cp := *m.agent
				if m.agent.RunIntentAt != nil {
					t := *m.agent.RunIntentAt
					cp.RunIntentAt = &t
				}
				set.Derive(&cp, &set)
			}
			if set.State != nil {
				m.agent.DeletionState = *set.State
			}
			if set.BumpClaim {
				m.agent.DeletionClaim++
			} else if set.Claim != nil {
				m.agent.DeletionClaim = *set.Claim
			}
			if set.Phase != nil {
				m.agent.Phase = *set.Phase
			}
			if set.Activity != nil {
				m.agent.Activity = *set.Activity
			}
			if set.FailedAt != nil {
				t := *set.FailedAt
				m.agent.DeletionFailedAt = &t
			}
			if set.Code != nil {
				m.agent.DeletionCode = *set.Code
			}
			if set.Error != nil {
				m.agent.DeletionError = *set.Error
			}
			if set.Prior != nil {
				m.agent.DeletionPrior = *set.Prior
			}
			if m.afterDelUpdate != nil {
				m.afterDelUpdate(m.agent)
			}
			m.mu.Unlock()
			return 1, nil
		},
	}
}

func newNonSQLiteRollbackEngine(t *testing.T, mem *stopQueuedRollbackMemState, prior store.DeletionPriorState, swap bool) (*Server, *deletionEngine) {
	t.Helper()
	st := mem.store()
	pub := NewChannelEventPublisher()
	t.Cleanup(pub.Close)
	srv := &Server{
		store:             st,
		events:            pub,
		agentLifecycleLog: slog.Default(),
	}
	priorJSON, err := json.Marshal(prior)
	require.NoError(t, err)
	mem.agent.DeletionPrior = string(priorJSON)
	snap, err := st.GetAgent(context.Background(), mem.agent.ID)
	require.NoError(t, err)
	plan := &agentDeletionPlan{
		claim:    snap.DeletionClaim,
		snapshot: snap,
		prior:    prior,
	}
	e := &deletionEngine{
		s:    srv,
		plan: plan,
		base: context.Background(),
		ctx:  context.Background(),
	}
	if swap {
		p, at, serr := srv.swapRunIntent(context.Background(), snap, store.RunIntentStopped)
		if serr == nil {
			e.intentRecorded, e.priorIntent, e.intentAt = true, p, at
		}
	}
	return srv, e
}

func TestRollbackKeepsStoppedIntent_NonSQLite(t *testing.T) {
	t.Run("dead stop_queued row keeps stopped intent and is idempotent on retry", func(t *testing.T) {
		intentAt := time.Now().UTC().Add(-time.Second)
		mem := &stopQueuedRollbackMemState{
			agent: &store.Agent{
				ID:              "ag-sq-1",
				Phase:           string(state.PhaseStopping),
				ContainerStatus: containerStatusStopQueued,
				RunIntent:       store.RunIntentRunning,
				RunIntentAt:     &intentAt,
				DeletionState:   store.DeletionStateDeleting,
				DeletionClaim:   1,
			},
		}
		_, e := newNonSQLiteRollbackEngine(t, mem, store.DeletionPriorState{
			Phase:     string(state.PhaseStarting),
			RunIntent: string(store.RunIntentRunning),
		}, true)

		out := e.rollback(store.DeletionCodeRuntimeError, "broker failed")
		require.Equal(t, deletionOutcomeFailed, out.kind)
		assert.Equal(t, store.DeletionStateFailed, mem.agent.DeletionState)
		assert.Equal(t, string(state.PhaseStopped), mem.agent.Phase)
		assert.Equal(t, store.RunIntentStopped, mem.agent.RunIntent)
		assert.True(t, store.QueuedStopStillIntended(mem.agent))

		// Retry on the already-failed row is idempotent.
		mem.agent.DeletionState = store.DeletionStateDeleting
		mem.agent.DeletionClaim = 2
		_, e2 := newNonSQLiteRollbackEngine(t, mem, store.DeletionPriorState{
			Phase:     string(state.PhaseStopped),
			RunIntent: string(store.RunIntentStopped),
		}, true)
		out2 := e2.rollback(store.DeletionCodeRuntimeError, "broker failed again")
		require.Equal(t, deletionOutcomeFailed, out2.kind)
		assert.Equal(t, store.RunIntentStopped, mem.agent.RunIntent)
		assert.Equal(t, string(state.PhaseStopped), mem.agent.Phase)
	})

	t.Run("live running agent restores running intent", func(t *testing.T) {
		intentAt := time.Now().UTC().Add(-time.Second)
		mem := &stopQueuedRollbackMemState{
			agent: &store.Agent{
				ID:              "ag-sq-live",
				Phase:           string(state.PhaseStopping),
				ContainerStatus: containerStatusStopQueued,
				RunIntent:       store.RunIntentRunning,
				RunIntentAt:     &intentAt,
				DeletionState:   store.DeletionStateDeleting,
				DeletionClaim:   1,
			},
		}
		_, e := newNonSQLiteRollbackEngine(t, mem, store.DeletionPriorState{
			Phase:     string(state.PhaseRunning),
			RunIntent: string(store.RunIntentRunning),
		}, true)

		out := e.rollback(store.DeletionCodeRuntimeError, "broker failed")
		require.Equal(t, deletionOutcomeFailed, out.kind)
		assert.Equal(t, string(state.PhaseRunning), mem.agent.Phase)
		assert.Equal(t, store.RunIntentRunning, mem.agent.RunIntent)
	})

	t.Run("in-tx Derive sees live transition after claim snapshot", func(t *testing.T) {
		intentAt := time.Now().UTC().Add(-time.Second)
		mem := &stopQueuedRollbackMemState{
			agent: &store.Agent{
				ID:              "ag-sq-intx",
				Phase:           string(state.PhaseStopped),
				ContainerStatus: containerStatusStopQueued,
				RunIntent:       store.RunIntentRunning,
				RunIntentAt:     &intentAt,
				DeletionState:   store.DeletionStateDeleting,
				DeletionClaim:   1,
			},
			beforeDelUpdate: func(a *store.Agent) {
				a.ContainerStatus = "running"
			},
		}
		_, e := newNonSQLiteRollbackEngine(t, mem, store.DeletionPriorState{
			Phase:     string(state.PhaseStopped),
			RunIntent: string(store.RunIntentRunning),
		}, true)

		out := e.rollback(store.DeletionCodeRuntimeError, "broker failed")
		require.Equal(t, deletionOutcomeFailed, out.kind)
		assert.Equal(t, store.RunIntentRunning, mem.agent.RunIntent, "in-tx Derive must observe mutated live cur and restore running intent")
	})

	t.Run("concurrent start racing after UpdateAgentDeletion keeps running intent", func(t *testing.T) {
		for _, failSwap := range []bool{false, true} {
			intentAt := time.Now().UTC().Add(-time.Second)
			racedAt := time.Now().UTC().Add(time.Second)
			mem := &stopQueuedRollbackMemState{
				agent: &store.Agent{
					ID:              "ag-sq-race",
					Phase:           string(state.PhaseStopped),
					ContainerStatus: containerStatusStopQueued,
					RunIntent:       store.RunIntentRunning,
					RunIntentAt:     &intentAt,
					DeletionState:   store.DeletionStateDeleting,
					DeletionClaim:   1,
				},
				failSwap: failSwap,
				afterDelUpdate: func(a *store.Agent) {
					a.RunIntent = store.RunIntentRunning
					t := racedAt
					a.RunIntentAt = &t
					a.Phase = string(state.PhaseRunning)
					a.ContainerStatus = "running"
				},
			}
			_, e := newNonSQLiteRollbackEngine(t, mem, store.DeletionPriorState{
				Phase:     string(state.PhaseStopped),
				RunIntent: string(store.RunIntentRunning),
			}, true)

			out := e.rollback(store.DeletionCodeRuntimeError, "broker failed")
			require.Equal(t, deletionOutcomeFailed, out.kind)
			assert.Equal(t, store.RunIntentRunning, mem.agent.RunIntent)
			require.NotNil(t, mem.agent.RunIntentAt)
			assert.True(t, mem.agent.RunIntentAt.Equal(racedAt))
		}
	})

	t.Run("swap failure uses CAS fallback to flip running intent to stopped", func(t *testing.T) {
		intentAt := time.Now().UTC().Add(-time.Second)
		mem := &stopQueuedRollbackMemState{
			agent: &store.Agent{
				ID:              "ag-sq-cas-fallback",
				Phase:           string(state.PhaseStopped),
				ContainerStatus: containerStatusStopQueued,
				RunIntent:       store.RunIntentRunning,
				RunIntentAt:     &intentAt,
				DeletionState:   store.DeletionStateDeleting,
				DeletionClaim:   1,
			},
			failSwap: true,
		}
		_, e := newNonSQLiteRollbackEngine(t, mem, store.DeletionPriorState{
			Phase:     string(state.PhaseStopped),
			RunIntent: string(store.RunIntentRunning),
		}, true)
		require.False(t, e.intentRecorded, "injected swap failure must leave intentRecorded false")

		out := e.rollback(store.DeletionCodeRuntimeError, "broker failed")
		require.Equal(t, deletionOutcomeFailed, out.kind)
		assert.Equal(t, store.DeletionStateFailed, mem.agent.DeletionState)
		assert.Equal(t, string(state.PhaseStopped), mem.agent.Phase)
		assert.Equal(t, store.RunIntentStopped, mem.agent.RunIntent, "CAS fallback must flip running intent to stopped when swap failed")
		assert.True(t, store.QueuedStopStillIntended(mem.agent))
	})
}
