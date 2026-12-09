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
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// rollbackNoSQLiteState backs a *hubstorefakes.HookStore for non-SQLite
// (NOSQLITE=1) hub shard verification of ptone/scion#4121 without embedding
// store.Store (complying with check-hub-store-embeds).
type rollbackNoSQLiteState struct {
	mu                    sync.Mutex
	agents                map[string]*store.Agent
	reservations          map[string]map[string]bool // limitDefID -> agentID -> active
	audits                []*store.MutationAuditRecord
	limitDefs             map[string]*store.LimitDefinition
	finalizeFn            func(ctx context.Context, id string, hook store.DeletionFinalizeHook) (int, error)
	onBeforeReleaseIfLock func(agentID string)
	unconditionalReleases atomic.Int32
	conditionalReleases   atomic.Int32
	hook                  *hubstorefakes.HookStore
}

func newRollbackNoSQLiteState(agent *store.Agent) *rollbackNoSQLiteState {
	cp := *agent
	m := &rollbackNoSQLiteState{
		agents: map[string]*store.Agent{agent.ID: &cp},
		reservations: map[string]map[string]bool{
			"limit-broker":  {agent.ID: true},
			"limit-project": {agent.ID: true},
		},
		limitDefs: map[string]*store.LimitDefinition{
			store.LimitMaxAgentsPerBroker:  {ID: "limit-broker", Name: store.LimitMaxAgentsPerBroker, DefaultValue: 1},
			store.LimitMaxAgentsPerProject: {ID: "limit-project", Name: store.LimitMaxAgentsPerProject, DefaultValue: 1},
		},
	}
	m.hook = &hubstorefakes.HookStore{
		OnGetLimitDefinitionByName: func(_ context.Context, name string) (*store.LimitDefinition, error) {
			m.mu.Lock()
			defer m.mu.Unlock()
			if def, ok := m.limitDefs[name]; ok {
				return def, nil
			}
			return nil, store.ErrNotFound
		},
		OnCreateMutationAudit: func(_ context.Context, record *store.MutationAuditRecord) error {
			m.mu.Lock()
			defer m.mu.Unlock()
			r := *record
			m.audits = append(m.audits, &r)
			return nil
		},
		OnListMutationAudits: func(_ context.Context, filter store.MutationAuditFilter) ([]*store.MutationAuditRecord, int, error) {
			m.mu.Lock()
			defer m.mu.Unlock()
			var out []*store.MutationAuditRecord
			for _, r := range m.audits {
				if filter.MutationType != "" && r.MutationType != filter.MutationType {
					continue
				}
				if filter.TargetType != "" && r.TargetType != filter.TargetType {
					continue
				}
				if filter.TargetID != "" && r.TargetID != filter.TargetID {
					continue
				}
				rc := *r
				out = append(out, &rc)
			}
			return out, len(out), nil
		},
		OnRevokeAgentCredentialsByAgent: func(_ context.Context, _, _, _ string) (int, error) {
			return 0, nil
		},
		OnDeactivateDelegationEdgesForDelegate: func(_ context.Context, _, _ string, _ store.Deactivation) (int, error) {
			return 0, nil
		},
		OnDeactivateAgentServiceAccountAssigns: func(_ context.Context, _ string, _ store.Deactivation) (int, error) {
			return 0, nil
		},
		OnListSecrets: func(_ context.Context, _ store.SecretFilter) ([]store.Secret, error) {
			return nil, nil
		},
		OnDeleteSecretsByScope: func(_ context.Context, _, _ string) (int, error) {
			return 0, nil
		},
		OnWithdrawAgentSecretRequestsOnDelete: func(_ context.Context, _ string, _ time.Time) ([]*store.SecretRequest, error) {
			return nil, nil
		},
		OnWithdrawAgentCommandRequestsOnDelete: func(_ context.Context, _ string, _ time.Time) ([]*store.CommandRequest, error) {
			return nil, nil
		},
		OnGetAgent: func(_ context.Context, id string) (*store.Agent, error) {
			m.mu.Lock()
			defer m.mu.Unlock()
			a, ok := m.agents[id]
			if !ok {
				return nil, store.ErrNotFound
			}
			ac := *a
			return &ac, nil
		},
		OnHasAgentDeliveryHold: func(_ context.Context, _ string) (bool, error) {
			return false, nil
		},
		OnUpdateAgentStatus: func(_ context.Context, id string, update store.AgentStatusUpdate) error {
			m.mu.Lock()
			defer m.mu.Unlock()
			a, ok := m.agents[id]
			if !ok {
				return store.ErrNotFound
			}
			if update.Phase != "" {
				a.Phase = update.Phase
			}
			if update.Message != "" {
				a.Message = update.Message
			}
			return nil
		},
		OnFinalizeAgentDeletion: func(ctx context.Context, id string, _ store.DeletionPredicate, _ store.DeletionFinalizeMode, _ store.DeletionFields, hook store.DeletionFinalizeHook) (int, error) {
			if m.finalizeFn != nil {
				return m.finalizeFn(ctx, id, hook)
			}
			m.mu.Lock()
			a, ok := m.agents[id]
			if !ok {
				m.mu.Unlock()
				return 0, nil
			}
			ac := *a
			delete(m.agents, id)
			m.mu.Unlock()
			if hook != nil {
				if err := hook(ctx, m.hook, &ac, store.DeletionFinalizeHard); err != nil {
					m.mu.Lock()
					m.agents[id] = &ac
					m.mu.Unlock()
					return 0, err
				}
			}
			return 1, nil
		},
		OnReleaseReservation: func(_ context.Context, limitDefinitionID, resourceID string) error {
			m.unconditionalReleases.Add(1)
			m.mu.Lock()
			defer m.mu.Unlock()
			if m.reservations[limitDefinitionID][resourceID] {
				delete(m.reservations[limitDefinitionID], resourceID)
				return nil
			}
			return store.ErrNotFound
		},
		OnReleaseReservationIfAgent: func(_ context.Context, limitDefinitionID, agentID string, cond store.AgentReleaseCond) (bool, error) {
			m.conditionalReleases.Add(1)
			if m.onBeforeReleaseIfLock != nil {
				m.onBeforeReleaseIfLock(agentID)
			}
			m.mu.Lock()
			defer m.mu.Unlock()
			a, ok := m.agents[agentID]
			if !ok {
				if !cond.OnlyIfAgentAbsent {
					return false, store.ErrNotFound
				}
			} else if !cond.HoldsAt(a, time.Now()) {
				return false, nil
			}
			if m.reservations[limitDefinitionID][agentID] {
				delete(m.reservations[limitDefinitionID], agentID)
				return true, nil
			}
			return false, nil
		},
	}
	return m
}

func (m *rollbackNoSQLiteState) hasActive(limitID, agentID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.reservations[limitID][agentID]
}

// TestCreateRollback_NoSQLite_CommitErrorAndLiveAgentRace verifies the
// ptone/scion#4121 rollback quota-release invariants under NOSQLITE=1 builds as
// well as default builds.
func TestCreateRollback_NoSQLite_CommitErrorAndLiveAgentRace(t *testing.T) {
	ctx := context.Background()

	t.Run("commit error after landing releases once and is idempotent", func(t *testing.T) {
		agent := &store.Agent{
			ID:              "agent-nosqlite-1",
			Name:            "nosqlite-1",
			Slug:            "nosqlite-1",
			ProjectID:       "proj-1",
			RuntimeBrokerID: "broker-1",
			Phase:           string(state.PhaseCreated),
			RunID:           "run-1",
		}
		ms := newRollbackNoSQLiteState(agent)
		var calls atomic.Int32
		ms.finalizeFn = func(fctx context.Context, id string, hook store.DeletionFinalizeHook) (int, error) {
			if calls.Add(1) == 1 {
				// Hard-delete and audit commit, then return commit error.
				ms.mu.Lock()
				a := *ms.agents[id]
				delete(ms.agents, id)
				ms.mu.Unlock()
				require.NoError(t, hook(fctx, ms.hook, &a, store.DeletionFinalizeHard))
				return 0, errors.New("commit response lost")
			}
			// Retry sees row absent.
			return 0, nil
		}

		srv := &Server{
			store:             ms.hook,
			quotaService:      &QuotaService{store: ms.hook, logger: slog.Default()},
			agentLifecycleLog: slog.Default(),
		}
		deleteWon := true
		srv.cleanupFailedCreate(ctx, createRollback{
			Agent:           agent,
			RuntimeBrokerID: agent.RuntimeBrokerID,
			Stage:           createStageDispatch,
			Cause:           errors.New("dispatch failed"),
			DeleteWon:       &deleteWon,
		})
		assert.False(t, deleteWon)
		assert.Zero(t, ms.unconditionalReleases.Load())
		assert.Equal(t, int32(2), ms.conditionalReleases.Load())
		assert.False(t, ms.hasActive("limit-broker", agent.ID))
		assert.False(t, ms.hasActive("limit-project", agent.ID))

		// Idempotent retry.
		released, err := ms.hook.ReleaseReservationIfAgent(ctx, "limit-broker", agent.ID, store.AgentReleaseCond{OnlyIfAgentAbsent: true})
		require.NoError(t, err)
		assert.False(t, released)
	})

	t.Run("concurrent restart racing markedError release keeps slot", func(t *testing.T) {
		agent := &store.Agent{
			ID:              "agent-nosqlite-2",
			Name:            "nosqlite-2",
			Slug:            "nosqlite-2",
			ProjectID:       "proj-1",
			RuntimeBrokerID: "broker-1",
			Phase:           string(state.PhaseCreated),
			RunID:           "run-1",
		}
		ms := newRollbackNoSQLiteState(agent)
		ms.finalizeFn = func(_ context.Context, _ string, _ store.DeletionFinalizeHook) (int, error) {
			return 0, errors.New("hard delete failed")
		}
		var raced atomic.Bool
		ms.onBeforeReleaseIfLock = func(agentID string) {
			if raced.CompareAndSwap(false, true) {
				ms.mu.Lock()
				ms.agents[agentID].Phase = string(state.PhaseRunning)
				ms.agents[agentID].RunID = "run-2"
				ms.mu.Unlock()
			}
		}

		srv := &Server{
			store:             ms.hook,
			quotaService:      &QuotaService{store: ms.hook, logger: slog.Default()},
			agentLifecycleLog: slog.Default(),
		}
		srv.cleanupFailedCreate(ctx, createRollback{
			Agent:           agent,
			RuntimeBrokerID: agent.RuntimeBrokerID,
			Stage:           createStageDispatch,
			Cause:           errors.New("dispatch failed"),
		})
		assert.True(t, raced.Load())
		assert.Zero(t, ms.unconditionalReleases.Load())
		assert.True(t, ms.hasActive("limit-broker", agent.ID), "live restarted agent must keep broker reservation")
		assert.True(t, ms.hasActive("limit-project", agent.ID), "live restarted agent must keep project reservation")
	})
}
