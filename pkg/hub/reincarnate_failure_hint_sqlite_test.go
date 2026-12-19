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
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setupFailedReincarnationFixture(t *testing.T) (*Server, store.Store, *store.Agent, *store.RuntimeBroker, *store.AgentReincarnation, *store.AgentAppliedConfig) {
	t.Helper()
	ctx := context.Background()
	srv, s, project, broker := setupReincarnateTestServer(t, newReincarnateTestDispatcher())
	prevCfg := &store.AgentAppliedConfig{Image: "img:gen1", Model: "model-gen1"}
	agent := newReincarnateTestAgent(t, s, project, broker, func(a *store.Agent) {
		a.AppliedConfig = &store.AgentAppliedConfig{Image: "img:gen2", Model: "model-gen2"}
		a.Phase = "provisioning"
	})
	agent.ReincarnationState = store.ReincarnationStateProvisioning
	require.NoError(t, s.UpdateAgent(ctx, agent))
	now := time.Now().UTC()
	rec := &store.AgentReincarnation{
		ID:                    uuid.NewString(),
		AgentID:               agent.ID,
		FromGeneration:        1,
		ToGeneration:          2,
		State:                 store.AgentReincarnationStateFailed,
		PreviousAppliedConfig: prevCfg,
		RequestedAt:           now,
		UpdatedAt:             now,
	}
	require.NoError(t, s.CreateAgentReincarnation(ctx, rec))
	return srv, s, agent, broker, rec, prevCfg
}

func TestWriteFailedAgentWithMoveRestore_RecoveryHint(t *testing.T) {
	t.Run("restored config includes recovery hint", func(t *testing.T) {
		ctx := context.Background()
		srv, s, agent, _, rec, prevCfg := setupFailedReincarnationFixture(t)

		ok := srv.writeFailedAgentWithMoveRestore(
			ctx, agent.ID, rec.ID,
			store.EdgeDeactivationReincarnateFailed,
			"reprovision refused", "",
			prevCfg, nil, time.Now().UTC(),
		)
		require.True(t, ok)

		got, err := s.GetAgent(ctx, agent.ID)
		require.NoError(t, err)
		assert.Equal(t, store.ReincarnationStateFailed, got.ReincarnationState)
		assert.Equal(t, "error", got.Phase)
		require.NotNil(t, got.AppliedConfig)
		assert.Equal(t, "img:gen1", got.AppliedConfig.Image)
		assert.Contains(t, got.Message, "reincarnation failed: reprovision refused")
		assert.Contains(t, got.Message, "previous generation's configuration and container were restored")
		assert.Contains(t, got.Message, "'scion resume --force'")
		assert.Contains(t, got.Message, "retry the reincarnation once the cause is fixed")
		assert.NotContains(t, got.Message, "broker assignment")
	})

	t.Run("nil restoreConfig omits recovery hint", func(t *testing.T) {
		ctx := context.Background()
		srv, s, agent, _, rec, _ := setupFailedReincarnationFixture(t)

		ok := srv.writeFailedAgentWithMoveRestore(
			ctx, agent.ID, rec.ID,
			store.EdgeDeactivationReincarnateFailed,
			"start outcome ambiguous", "",
			nil, nil, time.Now().UTC(),
		)
		require.True(t, ok)

		got, err := s.GetAgent(ctx, agent.ID)
		require.NoError(t, err)
		assert.Equal(t, store.ReincarnationStateFailed, got.ReincarnationState)
		assert.Equal(t, "error", got.Phase)
		require.NotNil(t, got.AppliedConfig)
		assert.Equal(t, "img:gen2", got.AppliedConfig.Image, "new config stays when restoreConfig is nil")
		assert.Equal(t, "reincarnation failed: start outcome ambiguous", got.Message)
		assert.NotContains(t, got.Message, "scion resume --force")
		assert.NotContains(t, got.Message, "restored")
	})

	t.Run("move restore names broker assignment alongside config and container", func(t *testing.T) {
		ctx := context.Background()
		srv, s, agent, srcBroker, rec, prevCfg := setupFailedReincarnationFixture(t)

		// Simulate the agent currently pointing at a target broker before move restore.
		agent.RuntimeBrokerID = "target-broker-id"
		require.NoError(t, s.UpdateAgent(ctx, agent))

		ok := srv.writeFailedAgentWithMoveRestore(
			ctx, agent.ID, rec.ID,
			store.EdgeDeactivationReincarnateFailed,
			"hub restarted during reincarnation", "",
			prevCfg,
			&store.MoveRestore{RuntimeBrokerID: srcBroker.ID},
			time.Now().UTC(),
		)
		require.True(t, ok)

		got, err := s.GetAgent(ctx, agent.ID)
		require.NoError(t, err)
		assert.Equal(t, srcBroker.ID, got.RuntimeBrokerID)
		require.NotNil(t, got.AppliedConfig)
		assert.Equal(t, "img:gen1", got.AppliedConfig.Image)
		assert.Contains(t, got.Message, "reincarnation failed: hub restarted during reincarnation")
		assert.Contains(t, got.Message, "previous generation's configuration, container, and broker assignment were restored")
		assert.Contains(t, got.Message, "'scion resume --force'")
		assert.Contains(t, got.Message, "retry the reincarnation once the cause is fixed")
	})

	t.Run("nil restoreConfig with moveRestore still omits recovery hint", func(t *testing.T) {
		ctx := context.Background()
		srv, s, agent, srcBroker, rec, _ := setupFailedReincarnationFixture(t)

		ok := srv.writeFailedAgentWithMoveRestore(
			ctx, agent.ID, rec.ID,
			store.EdgeDeactivationReincarnateFailed,
			"target start failed", "",
			nil,
			&store.MoveRestore{RuntimeBrokerID: srcBroker.ID},
			time.Now().UTC(),
		)
		require.True(t, ok)

		got, err := s.GetAgent(ctx, agent.ID)
		require.NoError(t, err)
		assert.Equal(t, "reincarnation failed: target start failed", got.Message)
		assert.NotContains(t, got.Message, "scion resume --force")
	})

	t.Run("failMoveAndRollBack on live agent names broker restoration in hint", func(t *testing.T) {
		ctx := context.Background()
		srv, s, agent, srcBroker, rec, prevCfg := setupFailedReincarnationFixture(t)

		// failMoveAndRollBack CASes the record from provisioning to failed.
		rec.State = store.AgentReincarnationStateProvisioning
		require.NoError(t, s.UpdateAgentReincarnation(ctx, rec))

		srcSnapshot := *agent
		agent.RuntimeBrokerID = "target-broker-id"
		require.NoError(t, s.UpdateAgent(ctx, agent))

		move := &reincarnationMove{
			SourceBrokerID: srcBroker.ID,
			TargetBrokerID: "target-broker-id",
			ProjectID:      agent.ProjectID,
		}
		srv.failMoveAndRollBack(
			ctx, nil, agent.ID, rec.ID,
			store.AgentReincarnationStateProvisioning,
			"target provision refused",
			prevCfg, move, &srcSnapshot, true,
		)

		got, err := s.GetAgent(ctx, agent.ID)
		require.NoError(t, err)
		assert.Equal(t, srcBroker.ID, got.RuntimeBrokerID)
		require.NotNil(t, got.AppliedConfig)
		assert.Equal(t, "img:gen1", got.AppliedConfig.Image)
		assert.Contains(t, got.Message, "reincarnation failed: target provision refused")
		assert.Contains(t, got.Message, "previous generation's configuration, container, and broker assignment were restored")
		assert.Contains(t, got.Message, "'scion resume --force'")
		assert.Contains(t, got.Message, "retry the reincarnation once the cause is fixed")
	})

	t.Run("failMoveAndRollBack when broker assignment rollback fails omits recovery hint", func(t *testing.T) {
		ctx := context.Background()
		srv, s, project, srcBroker := setupReincarnateTestServer(t, newReincarnateTestDispatcher())
		var failedOnce atomic.Bool
		_, fault := installStoreFault(t, srv, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
			return &hubstorefakes.HookStore{
				Store: inner,
				OnGetAgent: func(ctx context.Context, id string) (*store.Agent, error) {
					if f.Active() && failedOnce.CompareAndSwap(false, true) {
						// Fail rollbackMove's initial GetAgent once so it returns
						// rollbackMoveAssignmentFailed while writeFailedAgentWithMoveRestore
						// still succeeds on its subsequent write.
						return nil, errors.New("transient store read error")
					}
					return inner.GetAgent(ctx, id)
				},
			}
		})

		prevCfg := &store.AgentAppliedConfig{Image: "img:gen1", Model: "model-gen1"}
		agent := newReincarnateTestAgent(t, s, project, srcBroker, func(a *store.Agent) {
			a.AppliedConfig = &store.AgentAppliedConfig{Image: "img:gen2", Model: "model-gen2"}
			a.Phase = "provisioning"
		})
		agent.ReincarnationState = store.ReincarnationStateProvisioning
		require.NoError(t, s.UpdateAgent(ctx, agent))

		now := time.Now().UTC()
		rec := &store.AgentReincarnation{
			ID:                    uuid.NewString(),
			AgentID:               agent.ID,
			FromGeneration:        1,
			ToGeneration:          2,
			State:                 store.AgentReincarnationStateProvisioning,
			PreviousAppliedConfig: prevCfg,
			RequestedAt:           now,
			UpdatedAt:             now,
		}
		require.NoError(t, s.CreateAgentReincarnation(ctx, rec))

		srcSnapshot := *agent
		agent.RuntimeBrokerID = "target-broker-id"
		require.NoError(t, s.UpdateAgent(ctx, agent))

		move := &reincarnationMove{
			SourceBrokerID: srcBroker.ID,
			TargetBrokerID: "target-broker-id",
			ProjectID:      agent.ProjectID,
		}
		fault.Arm()
		srv.failMoveAndRollBack(
			ctx, nil, agent.ID, rec.ID,
			store.AgentReincarnationStateProvisioning,
			"target provision refused",
			prevCfg, move, &srcSnapshot, true,
		)

		got, err := s.GetAgent(ctx, agent.ID)
		require.NoError(t, err)
		assert.Equal(t, store.ReincarnationStateFailed, got.ReincarnationState)
		assert.Equal(t, "error", got.Phase)
		assert.Equal(t, "target-broker-id", got.RuntimeBrokerID, "agent stays assigned to target when broker rollback fails")
		assert.Equal(t, "reincarnation failed: target provision refused", got.Message)
		assert.NotContains(t, got.Message, "scion resume --force")
		assert.NotContains(t, got.Message, "restored")
	})

	t.Run("custom agentMsg is preserved verbatim", func(t *testing.T) {
		ctx := context.Background()
		srv, s, agent, _, rec, prevCfg := setupFailedReincarnationFixture(t)

		custom := moveBundleExportFailureAgentMessage("src-broker", "export timed out")
		ok := srv.writeFailedAgentWithMoveRestore(
			ctx, agent.ID, rec.ID,
			store.EdgeDeactivationReincarnateFailed,
			"export timed out", custom,
			prevCfg, nil, time.Now().UTC(),
		)
		require.True(t, ok)

		got, err := s.GetAgent(ctx, agent.ID)
		require.NoError(t, err)
		assert.Equal(t, custom, got.Message)
	})
}
