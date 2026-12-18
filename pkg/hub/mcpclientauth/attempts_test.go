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

package mcpclientauth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/authzop"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/mcpauth"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stubDeps struct {
	hubID      string
	grace      time.Duration
	experiment bool
	templates  map[string]map[string]api.MCPServerConfig
}

func (d *stubDeps) Store() store.Store              { return nil }
func (d *stubDeps) HubID() string                   { return d.hubID }
func (d *stubDeps) ExperimentEnabled(_ string) bool { return d.experiment }
func (d *stubDeps) Caller(_ context.Context) Caller { return Caller{} }
func (d *stubDeps) WriteSessionOnlyDenial(_ http.ResponseWriter, _, _ string, _ authzop.SessionOnlyReason) {
}
func (d *stubDeps) CanAttach(_ context.Context, _ principal.UserIdentity, _ *store.Agent) bool {
	return true
}
func (d *stubDeps) BrokerClient() mcpauth.BrokerClient { return nil }
func (d *stubDeps) StartGraceOverride() time.Duration  { return d.grace }
func (d *stubDeps) TemplateMCPServers(_ context.Context, templateID string) map[string]api.MCPServerConfig {
	if d.templates == nil {
		return nil
	}
	return d.templates[templateID]
}

func TestResolveServerConfig(t *testing.T) {
	ctx := context.Background()
	makeAgent := func(name string, srv api.MCPServerConfig) *store.Agent {
		return &store.Agent{
			ID: "agent-1",
			AppliedConfig: &store.AgentAppliedConfig{
				InlineConfig: &api.ScionConfig{
					MCPServers: map[string]api.MCPServerConfig{
						name: srv,
					},
				},
			},
		}
	}

	t.Run("valid arbitrary streamable-http server uses dynamic callback port 0", func(t *testing.T) {
		svc := NewService(&stubDeps{})
		agent := makeAgent("scion-hub", api.MCPServerConfig{
			Transport: api.MCPTransportStreamableHTTP,
			Scope:     api.MCPScopeGlobal,
			URL:       " https://hub.example.com/mcp ",
		})
		resolved, ec := svc.ResolveServerConfig(ctx, agent, "scion-hub")
		require.Nil(t, ec)
		require.NotNil(t, resolved)
		assert.Equal(t, "scion-hub", resolved.ServerName)
		assert.Equal(t, "https://hub.example.com/mcp", resolved.ServerURL)
		assert.Equal(t, 0, resolved.CallbackPort)
		assert.NotEmpty(t, resolved.ConfigSHA256)
	})

	t.Run("resolves template-defined server and lets inline override template", func(t *testing.T) {
		svc := NewService(&stubDeps{
			templates: map[string]map[string]api.MCPServerConfig{
				"tmpl-1": {
					"hub-mcp": {
						Transport: api.MCPTransportStreamableHTTP,
						URL:       "https://tmpl.example.com/mcp",
					},
					"shared-mcp": {
						Transport: api.MCPTransportStreamableHTTP,
						URL:       "https://tmpl-shared.example.com/mcp",
					},
				},
			},
		})
		agent := &store.Agent{
			ID: "agent-1",
			AppliedConfig: &store.AgentAppliedConfig{
				TemplateID: "tmpl-1",
				InlineConfig: &api.ScionConfig{
					MCPServers: map[string]api.MCPServerConfig{
						"shared-mcp": {
							Transport: api.MCPTransportStreamableHTTP,
							URL:       "https://inline-shared.example.com/mcp",
						},
					},
				},
			},
		}

		fromTmpl, ec := svc.ResolveServerConfig(ctx, agent, "hub-mcp")
		require.Nil(t, ec)
		assert.Equal(t, "https://tmpl.example.com/mcp", fromTmpl.ServerURL)

		overridden, ec := svc.ResolveServerConfig(ctx, agent, "shared-mcp")
		require.Nil(t, ec)
		assert.Equal(t, "https://inline-shared.example.com/mcp", overridden.ServerURL)
	})

	t.Run("rejects unconfigured or invalid server name", func(t *testing.T) {
		svc := NewService(&stubDeps{})
		agent := makeAgent("scion-hub", api.MCPServerConfig{
			Transport: api.MCPTransportStreamableHTTP,
			Scope:     api.MCPScopeGlobal,
			URL:       "https://mcp.example.com/v1",
		})
		_, ec := svc.ResolveServerConfig(ctx, agent, "other-server")
		require.NotNil(t, ec)
		assert.Equal(t, mcpauth.ErrConfigurationMismatch, *ec)

		_, ec, reason := svc.resolveServerConfigWithReason(ctx, agent, "--no-browser")
		require.NotNil(t, ec)
		require.NotNil(t, reason)
		assert.Equal(t, mcpauth.IneligibleInvalidName, *reason)
	})

	t.Run("rejects static Authorization header case-insensitively", func(t *testing.T) {
		svc := NewService(&stubDeps{})
		agent := makeAgent("scion-hub", api.MCPServerConfig{
			Transport: api.MCPTransportStreamableHTTP,
			Scope:     api.MCPScopeGlobal,
			URL:       "https://mcp.example.com/v1",
			Headers:   map[string]string{" Authorization ": "Bearer static"},
		})
		_, ec, reason := svc.resolveServerConfigWithReason(ctx, agent, "scion-hub")
		require.NotNil(t, ec)
		require.NotNil(t, reason)
		assert.Equal(t, mcpauth.ErrConfigurationMismatch, *ec)
		assert.Equal(t, mcpauth.IneligibleStaticAuthorizationHeader, *reason)
	})

	t.Run("rejects non-HTTP transport, project scope, empty URL, and non-loopback http URL", func(t *testing.T) {
		svc := NewService(&stubDeps{})
		agentStdio := makeAgent("stdio-srv", api.MCPServerConfig{
			Transport: api.MCPTransportStdio,
			Command:   "node",
		})
		_, ec, reason := svc.resolveServerConfigWithReason(ctx, agentStdio, "stdio-srv")
		require.NotNil(t, ec)
		require.NotNil(t, reason)
		assert.Equal(t, mcpauth.IneligibleUnsupportedTransport, *reason)

		agentProj := makeAgent("proj-srv", api.MCPServerConfig{
			Transport: api.MCPTransportStreamableHTTP,
			Scope:     api.MCPScopeProject,
			URL:       "https://mcp.example.com/v1",
		})
		_, ec, reason = svc.resolveServerConfigWithReason(ctx, agentProj, "proj-srv")
		require.NotNil(t, ec)
		require.NotNil(t, reason)
		assert.Equal(t, mcpauth.IneligibleUnsupportedScope, *reason)

		agentEmptyURL := makeAgent("empty-url", api.MCPServerConfig{
			Transport: api.MCPTransportStreamableHTTP,
			URL:       "   ",
		})
		_, ec, reason = svc.resolveServerConfigWithReason(ctx, agentEmptyURL, "empty-url")
		require.NotNil(t, ec)
		require.NotNil(t, reason)
		assert.Equal(t, mcpauth.IneligibleMissingURL, *reason)

		agentPlainHTTP := makeAgent("plain-http", api.MCPServerConfig{
			Transport: api.MCPTransportStreamableHTTP,
			URL:       "http://mcp.example.com/v1",
		})
		_, ec, reason = svc.resolveServerConfigWithReason(ctx, agentPlainHTTP, "plain-http")
		require.NotNil(t, ec)
		require.NotNil(t, reason)
		assert.Equal(t, mcpauth.IneligibleInvalidURL, *reason)

		// Loopback http is allowed.
		agentLoopback := makeAgent("local-mcp", api.MCPServerConfig{
			Transport: api.MCPTransportStreamableHTTP,
			URL:       "http://127.0.0.1:8080/mcp",
		})
		resolved, ec := svc.ResolveServerConfig(ctx, agentLoopback, "local-mcp")
		require.Nil(t, ec)
		assert.Equal(t, "http://127.0.0.1:8080/mcp", resolved.ServerURL)
	})
}

func TestPlacementTokensAndBuildBinding(t *testing.T) {
	withRun := &store.Agent{ID: "ag-1", Slug: "s1", RunID: "run-9", Generation: 2}
	assert.Equal(t, "run:run-9", AgentPlacementToken(withRun))
	assert.True(t, IsProvisionalPlacementToken("run:run-9"))

	withoutRun := &store.Agent{ID: "ag-2", Slug: "s2"}
	assert.Equal(t, "agent:ag-2", AgentPlacementToken(withoutRun))
	assert.True(t, IsProvisionalPlacementToken("agent:ag-2"))
	assert.False(t, IsProvisionalPlacementToken("docker-cid-123"))

	svc := NewService(&stubDeps{})
	provisionalAttempt := &store.MCPAuthAttempt{
		ID:          "att-1",
		ProjectID:   "proj-1",
		AgentID:     "ag-1",
		ContainerID: "run:run-9",
		ServerName:  "auth-probe",
	}
	b := svc.BuildBinding(withRun, provisionalAttempt, "https://mcp.example.com")
	assert.Equal(t, "local-hub", b.HubID)
	assert.Empty(t, b.ContainerID, "provisional token must be blanked in broker binding")

	realAttempt := *provisionalAttempt
	realAttempt.ContainerID = "docker-cid-123"
	b2 := svc.BuildBinding(withRun, &realAttempt, "https://mcp.example.com")
	assert.Equal(t, "docker-cid-123", b2.ContainerID)
}

func TestReceiptTransitionAllowed(t *testing.T) {
	assert.True(t, receiptTransitionAllowed(mcpauth.StateAuthorized, mcpauth.StateReady))
	assert.True(t, receiptTransitionAllowed(mcpauth.StateVerificationFailed, mcpauth.StateReady))
	assert.False(t, receiptTransitionAllowed(mcpauth.StateStarting, mcpauth.StateReady))
	assert.False(t, receiptTransitionAllowed(mcpauth.StateAwaitingAuthorization, mcpauth.StateReady))
}

func TestHandleRoute_MethodAndUnknownDispatch(t *testing.T) {
	svc := NewService(&stubDeps{})

	cases := []struct {
		name      string
		method    string
		endpoint  Endpoint
		wantCode  int
		wantAllow string
	}{
		{"servers POST", http.MethodPost, EndpointServers, http.StatusMethodNotAllowed, "GET"},
		{"attempts PUT", http.MethodPut, EndpointAttempts, http.StatusMethodNotAllowed, "GET, POST"},
		{"item POST", http.MethodPost, EndpointAttemptItem, http.StatusMethodNotAllowed, "GET"},
		{"link GET", http.MethodGet, EndpointAttemptLink, http.StatusMethodNotAllowed, "POST"},
		{"check GET", http.MethodGet, EndpointAttemptCheck, http.StatusMethodNotAllowed, "POST"},
		{"cancel GET", http.MethodGet, EndpointAttemptCancel, http.StatusMethodNotAllowed, "POST"},
		{"unknown", http.MethodGet, EndpointUnknown, http.StatusNotFound, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(tc.method, "/api/v1/agents/a1/mcp-auth/attempts", nil)
			svc.HandleRoute(rec, req, Route{Endpoint: tc.endpoint, AgentID: "a1", AttemptID: "att1"})
			assert.Equal(t, tc.wantCode, rec.Code)
			if tc.wantAllow != "" {
				assert.Equal(t, tc.wantAllow, rec.Header().Get("Allow"))
			}
		})
	}
}

func TestRunSweepLoop_ExitsOnContextCancel(t *testing.T) {
	svc := NewService(&stubDeps{})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		svc.RunSweepLoop(ctx)
		close(done)
	}()
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("RunSweepLoop did not exit after context cancellation")
	}
}
