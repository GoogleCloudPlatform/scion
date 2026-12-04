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
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/jiraapp"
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

type restartInlineJiraStub struct {
	cfg         JiraServerConfig
	accessToken string
	mcpKey      string
}

func (s *restartInlineJiraStub) IsJiraIntegrationEnabled() bool { return true }

func (s *restartInlineJiraStub) AuthoritativeJiraSiteConfig(_ context.Context) JiraServerConfig {
	return s.cfg
}

func (s *restartInlineJiraStub) MintJiraTokenForASA(_ context.Context, _, _ string) (jiraapp.MintedToken, error) {
	return jiraapp.MintedToken{
		AccessToken: s.accessToken,
		ExpiresAt:   time.Now().UTC().Add(time.Hour),
	}, nil
}

func (s *restartInlineJiraStub) loadJiraASAMCPKey(_ context.Context, _, _ string) (string, error) {
	return s.mcpKey, nil
}

func (s *restartInlineJiraStub) AuditJiraDeliveryFailure(_ context.Context, _, _, _, _, _, _ string) {
}

// TestDispatchAgentRestart_CarriesAppliedInlineConfigAndCredentialInjectorMCP
// verifies that buildStartEnv seeds InlineConfig from AppliedConfig (telemetry
// stripped) before running credential injectors on both mintSiteStart and
// mintSiteRestart: restart carries both applied inline config edits and the
// credential-injector MCP override (scion-jira) identically to start, preserves
// a user-defined scion-jira entry in AppliedConfig.InlineConfig, and never
// leaks or persists the injected MCP token (ptone/scion#6780, #6549).
func TestDispatchAgentRestart_CarriesAppliedInlineConfigAndCredentialInjectorMCP(t *testing.T) {
	ctx := context.Background()
	memStore := createTestStore(t)
	projectID := tid("proj-restart-inline-mcp")
	brokerID := tid("broker-restart-inline-mcp")
	asaID := tid("asa-restart-inline-mcp")

	require.NoError(t, memStore.CreateProject(ctx, &store.Project{
		ID: projectID, Name: "Restart Inline MCP", Slug: "restart-inline-mcp",
		GitRemote: "github.com/test/restart-inline-mcp",
	}))
	require.NoError(t, memStore.CreateRuntimeBroker(ctx, &store.RuntimeBroker{
		ID: brokerID, Name: "broker-inline-mcp", Slug: "broker-inline-mcp",
		Endpoint: "http://localhost:9800", Status: store.BrokerStatusOnline,
		Capabilities: &store.BrokerCapabilities{ChangedFields: true, UnlimitedCountLimits: true},
	}))
	require.NoError(t, memStore.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID: projectID, BrokerID: brokerID, BrokerName: "broker-inline-mcp",
		LocalPath: "/home/user/.scion/projects/restart-inline-mcp/.scion", Status: store.BrokerStatusOnline,
	}))
	require.NoError(t, memStore.CreateJiraServiceAccount(ctx, &store.JiraServiceAccount{
		ID:        asaID,
		Name:      "asa-restart-inline-mcp",
		ClientID:  "cid-restart-inline-mcp",
		AccountID: "acct-restart-inline-mcp",
		Status:    store.JiraServiceAccountStatus{State: store.JiraASAStateOK},
	}))
	require.NoError(t, memStore.CreateJiraProjectLink(ctx, &store.JiraProjectLink{
		ProjectID:        projectID,
		ServiceAccountID: asaID,
		AccessLevel:      store.JiraAccessLevelRead,
	}))

	const (
		sentinelAccessToken = "jira-oauth-sentinel-token-do-not-leak"
		sentinelMCPKey      = "jira-mcp-sentinel-key-do-not-leak"
		injectedMCPURL      = "https://mcp.atlassian.example.com/v1/mcp"
	)

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	client := &mockRuntimeBrokerClient{}
	d := NewHTTPAgentDispatcherWithClient(memStore, client, false, logger)
	d.SetJiraCredentialProvider(&restartInlineJiraStub{
		cfg: JiraServerConfig{
			SiteURL:    "https://example.atlassian.net",
			CloudID:    "cloud-id-restart-mcp",
			MCPEnabled: true,
			MCPURL:     injectedMCPURL,
		},
		accessToken: sentinelAccessToken,
		mcpKey:      sentinelMCPKey,
	})

	t.Run("applied_inline_config_and_injected_mcp_server", func(t *testing.T) {
		logBuf.Reset()
		storedTelemetry := &api.TelemetryConfig{Enabled: boolPtr(true)}
		ag := &store.Agent{
			ID: tid("agent-restart-mcp-1"), Name: "restart-mcp-1", Slug: "restart-mcp-1",
			ProjectID: projectID, RuntimeBrokerID: brokerID, OwnerID: "dev@localhost",
			Phase: string(state.PhaseRunning),
			AppliedConfig: &store.AgentAppliedConfig{
				HarnessConfig: "claude",
				InlineConfig: &api.ScionConfig{
					Model:         "edited-model",
					MaxTurns:      api.IntPtr(12),
					ClearedFields: []string{"resources.limits.memory"},
					ChangedFields: []string{"system_prompt"},
					Telemetry:     storedTelemetry,
					MCPServers: map[string]api.MCPServerConfig{
						"custom-mcp": {
							Transport: api.MCPTransportStreamableHTTP,
							URL:       "https://custom.example.com/mcp",
						},
					},
				},
				CreateInputs: &store.AgentCreateInputs{},
			},
		}

		require.NoError(t, d.DispatchAgentStart(ctx, ag, "", false))
		startIC := client.lastInlineConfig
		require.NotNil(t, startIC)

		require.NoError(t, d.DispatchAgentRestart(ctx, ag))
		restartIC := client.lastRestartExtras.InlineConfig
		require.NotNil(t, restartIC, "DispatchAgentRestart must forward merged InlineConfig")

		// Start and restart must produce identical InlineConfig payloads.
		assert.Equal(t, startIC, restartIC)

		// Applied inline config edits preserved and inline telemetry stripped.
		assert.Equal(t, "edited-model", restartIC.Model)
		assert.True(t, api.IntPtrEqual(restartIC.MaxTurns, api.IntPtr(12)))
		assert.Equal(t, []string{"resources.limits.memory"}, restartIC.ClearedFields)
		assert.Equal(t, []string{"system_prompt"}, restartIC.ChangedFields)
		assert.Nil(t, restartIC.Telemetry, "stored inline telemetry must be stripped on restart")
		assert.Contains(t, restartIC.MCPServers, "custom-mcp")

		// Credential-injector MCP server and secret-classified env token present.
		assert.Equal(t, sentinelMCPKey, client.lastRestartResolvedEnv[envScionJiraMCPToken])
		assert.Equal(t, api.EnvKindSecretInjected, client.lastRestartExtras.EnvClassifications[envScionJiraMCPToken])
		jiraSrv, ok := restartIC.MCPServers[jiraMCPServerName]
		require.True(t, ok, "restart InlineConfig must include injected scion-jira MCP server")
		assert.Equal(t, api.MCPTransportStreamableHTTP, jiraSrv.Transport)
		assert.Equal(t, injectedMCPURL, jiraSrv.URL)
		assert.Equal(t, map[string]string{"Authorization": "Bearer ${" + envScionJiraMCPToken + "}"}, jiraSrv.Headers)
		assert.Equal(t, api.MCPScopeGlobal, jiraSrv.Scope)

		// Stored AppliedConfig.InlineConfig must not be mutated.
		assert.NotNil(t, ag.AppliedConfig.InlineConfig.Telemetry)
		assert.NotContains(t, ag.AppliedConfig.InlineConfig.MCPServers, jiraMCPServerName)

		// Injected tokens must never appear in serialized InlineConfig or logs.
		icJSON, err := json.Marshal(restartIC)
		require.NoError(t, err)
		assert.NotContains(t, string(icJSON), sentinelMCPKey)
		assert.NotContains(t, string(icJSON), sentinelAccessToken)
		assert.NotContains(t, logBuf.String(), sentinelMCPKey)
		assert.NotContains(t, logBuf.String(), sentinelAccessToken)
	})

	t.Run("user_defined_scion_jira_takes_precedence_on_restart", func(t *testing.T) {
		const userURL = "https://user-jira.example.com/mcp"
		ag := &store.Agent{
			ID: tid("agent-restart-mcp-2"), Name: "restart-mcp-2", Slug: "restart-mcp-2",
			ProjectID: projectID, RuntimeBrokerID: brokerID, OwnerID: "dev@localhost",
			Phase: string(state.PhaseRunning),
			AppliedConfig: &store.AgentAppliedConfig{
				HarnessConfig: "claude",
				InlineConfig: &api.ScionConfig{
					MCPServers: map[string]api.MCPServerConfig{
						jiraMCPServerName: {
							Transport: api.MCPTransportStreamableHTTP,
							URL:       userURL,
						},
					},
				},
				CreateInputs: &store.AgentCreateInputs{},
			},
		}

		require.NoError(t, d.DispatchAgentRestart(ctx, ag))
		restartIC := client.lastRestartExtras.InlineConfig
		require.NotNil(t, restartIC)
		jiraSrv, ok := restartIC.MCPServers[jiraMCPServerName]
		require.True(t, ok)
		assert.Equal(t, userURL, jiraSrv.URL, "user-defined scion-jira MCP server must take precedence on restart")
	})
}
