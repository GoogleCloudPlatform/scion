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
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDispatchAgentRestart_SendsInlineConfigClearedAndChangedFields proves that
// DispatchAgentRestart sends the agent's applied inlineConfig (including
// cleared_fields and changed_fields), strips stored inline Telemetry so
// telemetry travels only as tiers (without mutating the stored config), and
// emits capability warnings when the target broker lacks changedFields or
// unlimitedCountLimits (ptone/scion#6780).
func TestDispatchAgentRestart_SendsInlineConfigClearedAndChangedFields(t *testing.T) {
	ctx := context.Background()
	memStore := createTestStore(t)
	projectID := tid("proj-restart-inline")
	brokerID := tid("broker-restart-inline")
	require.NoError(t, memStore.CreateProject(ctx, &store.Project{
		ID: projectID, Name: "Restart Inline", Slug: "restart-inline",
		GitRemote: "github.com/test/restart-inline",
	}))
	require.NoError(t, memStore.CreateRuntimeBroker(ctx, &store.RuntimeBroker{
		ID: brokerID, Name: "broker-inline", Slug: "broker-inline",
		Endpoint: "http://localhost:9800", Status: store.BrokerStatusOnline,
		// Omit ChangedFields and UnlimitedCountLimits to verify warnings on restart.
		Capabilities: &store.BrokerCapabilities{},
	}))
	require.NoError(t, memStore.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID: projectID, BrokerID: brokerID, BrokerName: "broker-inline",
		LocalPath: "/home/user/.scion/projects/restart-inline/.scion", Status: store.BrokerStatusOnline,
	}))

	client := &mockRuntimeBrokerClient{}
	d := NewHTTPAgentDispatcherWithClient(memStore, client, false, slog.Default())

	storedTelemetry := &api.TelemetryConfig{Enabled: boolPtr(true)}
	ag := &store.Agent{
		ID: tid("agent-restart-inline"), Name: "restart-inline-agent", Slug: "restart-inline-agent",
		ProjectID: projectID, RuntimeBrokerID: brokerID, OwnerID: "dev@localhost",
		Phase: string(state.PhaseRunning),
		AppliedConfig: &store.AgentAppliedConfig{
			HarnessConfig: "claude",
			InlineConfig: &api.ScionConfig{
				Model:         "edited-model",
				MaxTurns:      api.IntPtr(0), // Unlimited -> triggers warnUnlimitedUnsupported
				Resources:     &api.ResourceSpec{Limits: api.ResourceList{CPU: "3"}},
				ClearedFields: []string{"env.REMOVED", "resources.limits.memory"},
				ChangedFields: []string{"skills"}, // triggers warnRerenderUnsupported
				Telemetry:     storedTelemetry,
			},
			CreateInputs: &store.AgentCreateInputs{},
		},
	}

	wctx, warns := withDispatchWarnings(ctx)
	require.NoError(t, d.DispatchAgentRestart(wctx, ag))

	ic := client.lastRestartExtras.InlineConfig
	require.NotNil(t, ic, "DispatchAgentRestart must populate StartExtras.InlineConfig")
	assert.Equal(t, "edited-model", ic.Model)
	assert.True(t, api.IntPtrEqual(ic.MaxTurns, api.IntPtr(0)))
	require.NotNil(t, ic.Resources)
	assert.Equal(t, "3", ic.Resources.Limits.CPU)
	assert.Empty(t, ic.Resources.Limits.Memory)
	assert.Equal(t, []string{"env.REMOVED", "resources.limits.memory"}, ic.ClearedFields)
	assert.Equal(t, []string{"skills"}, ic.ChangedFields)
	assert.Nil(t, ic.Telemetry, "stored inline telemetry must be stripped on restart")
	assert.NotNil(t, ag.AppliedConfig.InlineConfig.Telemetry, "stored agent inline config must not be mutated")

	// Verify both capability warnings were collected on the restart context.
	gotWarns := warns.Warnings()
	assert.Len(t, gotWarns, 2, "expected rerender + unlimited warnings, got %v", gotWarns)

	// Verify applyStartExtras serializes inlineConfig under the expected wire key.
	payload := map[string]interface{}{}
	applyStartExtras(payload, client.lastRestartExtras)
	assert.Contains(t, payload, "inlineConfig")
}

// TestDispatchAgentRestart_HTTPWireAndOlderBrokerCompatibility drives the real
// HTTP transport (HTTPRuntimeBrokerClient -> brokerHTTPTransport.RestartAgent)
// against an HTTP server simulating an older broker that decodes only
// resolvedEnv and ignores unknown fields like inlineConfig (ptone/scion#6780).
func TestDispatchAgentRestart_HTTPWireAndOlderBrokerCompatibility(t *testing.T) {
	ctx := context.Background()

	var rawCaptured map[string]json.RawMessage
	oldBroker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, http.MethodPost, r.Method)
		require.Contains(t, r.URL.Path, "/restart")

		// Decode both raw keys (to verify inlineConfig was sent on the wire)
		// and into an older-broker struct that omits inlineConfig.
		var raw map[string]json.RawMessage
		require.NoError(t, json.NewDecoder(r.Body).Decode(&raw))
		rawCaptured = raw

		rawBytes, err := json.Marshal(raw)
		require.NoError(t, err)
		var olderReq struct {
			ResolvedEnv map[string]string `json:"resolvedEnv"`
		}
		require.NoError(t, json.Unmarshal(rawBytes, &olderReq))

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"agent":{"id":"cid-1","name":"compat-agent","phase":"running"}}`))
	}))
	defer oldBroker.Close()

	memStore := createTestStore(t)
	projectID := tid("proj-restart-compat")
	brokerID := tid("broker-restart-compat")
	require.NoError(t, memStore.CreateProject(ctx, &store.Project{
		ID: projectID, Name: "Restart Compat", Slug: "restart-compat",
		GitRemote: "github.com/test/restart-compat",
	}))
	require.NoError(t, memStore.CreateRuntimeBroker(ctx, &store.RuntimeBroker{
		ID: brokerID, Name: "old-broker", Slug: "old-broker",
		Endpoint: oldBroker.URL, Status: store.BrokerStatusOnline,
	}))
	require.NoError(t, memStore.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID: projectID, BrokerID: brokerID, BrokerName: "old-broker",
		LocalPath: "/home/user/.scion/projects/restart-compat/.scion", Status: store.BrokerStatusOnline,
	}))

	d := NewHTTPAgentDispatcherWithClient(memStore, NewHTTPRuntimeBrokerClient(), false, slog.Default())
	ag := &store.Agent{
		ID: tid("agent-restart-compat"), Name: "compat-agent", Slug: "compat-agent",
		ProjectID: projectID, RuntimeBrokerID: brokerID, OwnerID: "dev@localhost",
		Phase: string(state.PhaseRunning),
		AppliedConfig: &store.AgentAppliedConfig{
			HarnessConfig: "claude",
			InlineConfig: &api.ScionConfig{
				Model:         "compat-model",
				MaxTurns:      api.IntPtr(19),
				ClearedFields: []string{"resources.limits.memory"},
				ChangedFields: []string{"system_prompt"},
			},
		},
	}

	require.NoError(t, d.DispatchAgentRestart(ctx, ag))
	require.Contains(t, rawCaptured, "inlineConfig", "HTTP restart payload must include inlineConfig")

	var wireIC api.ScionConfig
	require.NoError(t, json.Unmarshal(rawCaptured["inlineConfig"], &wireIC))
	assert.Equal(t, "compat-model", wireIC.Model)
	assert.True(t, api.IntPtrEqual(wireIC.MaxTurns, api.IntPtr(19)))
	assert.Equal(t, []string{"resources.limits.memory"}, wireIC.ClearedFields)
	assert.Equal(t, []string{"system_prompt"}, wireIC.ChangedFields)
}
