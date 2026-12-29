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
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// TestBrokerBudget_DispatchCarriesCeilingAndRefusesLegacyBroker pins the
// trusted pre-execution check of SEC-1 (ptone/scion#12807) on the real
// HTTP dispatcher: a dispatch charged against a shared budget carries the
// charged CPU and memory as HubAgentDefaults.ResourceCeiling on create and
// on start, and a Runtime Broker that does not advertise the
// resourceCeiling capability is refused before anything is sent to it,
// with the charge rolled back.
func TestBrokerBudget_DispatchCarriesCeilingAndRefusesLegacyBroker(t *testing.T) {
	srv, s, project, mock := setupThinkingLevelDispatch(t)
	ctx := context.Background()
	enableHubExperiments(t, srv, s, map[string]bool{experiments.Desktops: true, experiments.DesktopsBrokerBudget: true})
	require.NotNil(t, srv.desktopBudgetLedger)
	_, err := s.PutBrokerSettings(ctx, project.DefaultRuntimeBrokerID, store.BrokerSettings{DesktopBudget: mixedBudgetDoc(8000, 8192)}, 0, "test")
	require.NoError(t, err)
	hd, ok := srv.GetDispatcher().(*HTTPAgentDispatcher)
	require.True(t, ok)
	hd.SetBudgetCeilingProvider(func(ctx context.Context, a *store.Agent) (*api.ResourceCeiling, error) {
		return agentBudgetCeiling(ctx, srv, a)
	})
	broker, err := s.GetRuntimeBroker(ctx, project.DefaultRuntimeBrokerID)
	require.NoError(t, err)
	setCapability := func(on bool) {
		if broker.Capabilities == nil {
			broker.Capabilities = &store.BrokerCapabilities{}
		}
		broker.Capabilities.ResourceCeiling = on
		require.NoError(t, s.UpdateRuntimeBroker(ctx, broker))
	}
	usage := func() int64 {
		u, err := srv.desktopBudgetLedger.Usage(ctx, broker.ID)
		require.NoError(t, err)
		return u.Agents.Count
	}
	create := func(name string) (int, []byte) {
		rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+project.ID+"/agents", CreateAgentRequest{
			Name:   name,
			Config: &api.ScionConfig{Resources: &api.ResourceSpec{Requests: api.ResourceList{CPU: "1"}}},
		})
		return rec.Code, rec.Body.Bytes()
	}

	t.Run("broker without the capability is refused before dispatch", func(t *testing.T) {
		setCapability(false)
		code, body := create("ceiling-legacy")
		assert.Equal(t, http.StatusPreconditionFailed, code, string(body))
		assert.Equal(t, api.LaunchCodeResourceCeilingUnsupported, budgetErrorCodeOf(body))
		assert.Nil(t, mock.lastCreateReq, "nothing reached the broker")
		assert.Zero(t, usage(), "the refused launch holds no charge")
	})

	t.Run("create carries the charged ceiling", func(t *testing.T) {
		setCapability(true)
		code, body := create("ceiling-ok")
		require.Equal(t, http.StatusCreated, code, string(body))
		require.NotNil(t, mock.lastCreateReq)
		require.NotNil(t, mock.lastCreateReq.Config)
		require.NotNil(t, mock.lastCreateReq.Config.HubAgentDefaults)
		assert.Equal(t, &api.ResourceCeiling{CPUMillis: 1000, MemoryMiB: 512}, mock.lastCreateReq.Config.HubAgentDefaults.ResourceCeiling,
			"max(agent default, the agent's request) per dimension")
		var resp CreateAgentResponse
		require.NoError(t, json.Unmarshal(body, &resp))
		charge, held, err := srv.desktopBudgetLedger.Charge(ctx, broker.ID, "agent", resp.Agent.ID)
		require.NoError(t, err)
		assert.True(t, held)
		assert.Equal(t, int64(1000), charge.CPUMillis)
		assert.Equal(t, int64(512), charge.MemoryMiB)
	})

	t.Run("start carries the charged ceiling", func(t *testing.T) {
		setCapability(true)
		agent := newQuotaTestAgent(t, s, broker, project, "ceiling-start", state.PhaseStopped)
		rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/start", nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.NotNil(t, mock.lastStartExtras.HubAgentDefaults)
		assert.Equal(t, &api.ResourceCeiling{CPUMillis: 500, MemoryMiB: 512}, mock.lastStartExtras.HubAgentDefaults.ResourceCeiling)
	})

	t.Run("start to a broker without the capability is refused", func(t *testing.T) {
		setCapability(false)
		agent := newQuotaTestAgent(t, s, broker, project, "ceiling-start-legacy", state.PhaseStopped)
		before := usage()
		rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/start", nil)
		assert.Equal(t, http.StatusPreconditionFailed, rec.Code, rec.Body.String())
		assert.Equal(t, api.LaunchCodeResourceCeilingUnsupported, budgetErrorCodeOf(rec.Body.Bytes()))
		assert.Equal(t, before, usage(), "the refused start holds no charge")
		got, err := s.GetAgent(ctx, agent.ID)
		require.NoError(t, err)
		assert.Equal(t, string(state.PhaseStopped), got.Phase)
	})
}
