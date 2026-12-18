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
	"encoding/json"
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
	store      store.Store
	caller     Caller
}

func (d *stubDeps) Store() store.Store              { return d.store }
func (d *stubDeps) HubID() string                   { return d.hubID }
func (d *stubDeps) ExperimentEnabled(_ string) bool { return d.experiment }
func (d *stubDeps) Caller(_ context.Context) Caller { return d.caller }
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

	t.Run("rejects URLs with embedded userinfo", func(t *testing.T) {
		svc := NewService(&stubDeps{})
		for _, rawURL := range []string{
			"https://user:secret@hub.example.com/mcp",
			"https://token@hub.example.com/mcp",
			"http://user:pass@127.0.0.1:8080/mcp",
		} {
			agent := makeAgent("userinfo-srv", api.MCPServerConfig{
				Transport: api.MCPTransportStreamableHTTP,
				Scope:     api.MCPScopeGlobal,
				URL:       rawURL,
			})
			_, ec, reason := svc.resolveServerConfigWithReason(ctx, agent, "userinfo-srv")
			require.NotNil(t, ec, "expected error for %s", rawURL)
			require.NotNil(t, reason, "expected ineligible reason for %s", rawURL)
			assert.Equal(t, mcpauth.ErrConfigurationMismatch, *ec)
			assert.Equal(t, mcpauth.IneligibleInvalidURL, *reason)
		}
	})

	t.Run("rejects URLs with empty hostname", func(t *testing.T) {
		svc := NewService(&stubDeps{})
		for _, rawURL := range []string{
			"https://:8080/mcp",
			"https://:/mcp",
			"http://:8080/mcp",
		} {
			agent := makeAgent("empty-host-srv", api.MCPServerConfig{
				Transport: api.MCPTransportStreamableHTTP,
				Scope:     api.MCPScopeGlobal,
				URL:       rawURL,
			})
			_, ec, reason := svc.resolveServerConfigWithReason(ctx, agent, "empty-host-srv")
			require.NotNil(t, ec, "expected error for %s", rawURL)
			require.NotNil(t, reason, "expected ineligible reason for %s", rawURL)
			assert.Equal(t, mcpauth.ErrConfigurationMismatch, *ec)
			assert.Equal(t, mcpauth.IneligibleInvalidURL, *reason)
		}
	})

	t.Run("rejects disabled inline and template servers", func(t *testing.T) {
		svc := NewService(&stubDeps{
			templates: map[string]map[string]api.MCPServerConfig{
				"tmpl-1": {
					"tmpl-disabled": {
						Transport: api.MCPTransportStreamableHTTP,
						Scope:     api.MCPScopeGlobal,
						URL:       "https://tmpl-disabled.example.com/mcp",
						Disabled:  true,
					},
					"disabled-by-inline": {
						Transport: api.MCPTransportStreamableHTTP,
						Scope:     api.MCPScopeGlobal,
						URL:       "https://shared.example.com/mcp",
					},
					"reenabled-by-inline": {
						Transport: api.MCPTransportStreamableHTTP,
						Scope:     api.MCPScopeGlobal,
						URL:       "https://reenabled.example.com/mcp",
						Disabled:  true,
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
						"inline-disabled": {
							Transport: api.MCPTransportStreamableHTTP,
							Scope:     api.MCPScopeGlobal,
							URL:       "https://inline-disabled.example.com/mcp",
							Disabled:  true,
						},
						"disabled-by-inline": {
							Transport: api.MCPTransportStreamableHTTP,
							Scope:     api.MCPScopeGlobal,
							URL:       "https://shared.example.com/mcp",
							Disabled:  true,
						},
						"reenabled-by-inline": {
							Transport: api.MCPTransportStreamableHTTP,
							Scope:     api.MCPScopeGlobal,
							URL:       "https://reenabled.example.com/mcp",
							Disabled:  false,
						},
					},
				},
			},
		}

		for _, name := range []string{"inline-disabled", "tmpl-disabled", "disabled-by-inline"} {
			resolved, ec := svc.ResolveServerConfig(ctx, agent, name)
			assert.Nil(t, resolved, "expected nil resolved config for %s", name)
			require.NotNil(t, ec, "expected error for disabled server %s", name)
			assert.Equal(t, mcpauth.ErrConfigurationMismatch, *ec)
		}

		reenabled, ec := svc.ResolveServerConfig(ctx, agent, "reenabled-by-inline")
		require.Nil(t, ec)
		require.NotNil(t, reenabled)
		assert.Equal(t, "https://reenabled.example.com/mcp", reenabled.ServerURL)
	})
}

func TestEvaluateServerEligibility_Disabled(t *testing.T) {
	elig := evaluateServerEligibility("scion-hub", api.MCPServerConfig{
		Transport: api.MCPTransportStreamableHTTP,
		Scope:     api.MCPScopeGlobal,
		URL:       "https://hub.example.com/mcp",
		Disabled:  true,
	})
	assert.False(t, elig.eligible)
	assert.Empty(t, elig.configSHA256)
}

func TestEffectiveMCPServers_SkipsDisabled(t *testing.T) {
	ctx := context.Background()
	svc := NewService(&stubDeps{
		templates: map[string]map[string]api.MCPServerConfig{
			"tmpl-1": {
				"tmpl-active": {
					Transport: api.MCPTransportStreamableHTTP,
					URL:       "https://tmpl-active.example.com/mcp",
				},
				"tmpl-disabled": {
					Transport: api.MCPTransportStreamableHTTP,
					URL:       "https://tmpl-disabled.example.com/mcp",
					Disabled:  true,
				},
				"tmpl-disabled-by-inline": {
					Transport: api.MCPTransportStreamableHTTP,
					URL:       "https://tmpl-override.example.com/mcp",
				},
				"tmpl-reenabled-by-inline": {
					Transport: api.MCPTransportStreamableHTTP,
					URL:       "https://tmpl-reenabled.example.com/mcp",
					Disabled:  true,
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
					"inline-active": {
						Transport: api.MCPTransportStreamableHTTP,
						URL:       "https://inline-active.example.com/mcp",
					},
					"inline-disabled": {
						Transport: api.MCPTransportStreamableHTTP,
						URL:       "https://inline-disabled.example.com/mcp",
						Disabled:  true,
					},
					"tmpl-disabled-by-inline": {
						Transport: api.MCPTransportStreamableHTTP,
						URL:       "https://tmpl-override.example.com/mcp",
						Disabled:  true,
					},
					"tmpl-reenabled-by-inline": {
						Transport: api.MCPTransportStreamableHTTP,
						URL:       "https://tmpl-reenabled.example.com/mcp",
						Disabled:  false,
					},
				},
			},
		},
	}

	eff := svc.effectiveMCPServers(ctx, agent)
	assert.Contains(t, eff, "tmpl-active")
	assert.Contains(t, eff, "inline-active")
	assert.Contains(t, eff, "tmpl-reenabled-by-inline")
	assert.NotContains(t, eff, "tmpl-disabled")
	assert.NotContains(t, eff, "inline-disabled")
	assert.NotContains(t, eff, "tmpl-disabled-by-inline")
}

func TestHandleListServers_SkipsDisabled(t *testing.T) {
	st := &stubMCPAuthStore{
		user: &store.User{ID: "user-1", Status: "active"},
		agent: &store.Agent{
			ID:        "agent-1",
			CreatedBy: "user-1",
			AppliedConfig: &store.AgentAppliedConfig{
				TemplateID: "tmpl-1",
				InlineConfig: &api.ScionConfig{
					MCPServers: map[string]api.MCPServerConfig{
						"enabled-srv": {
							Transport: api.MCPTransportStreamableHTTP,
							Scope:     api.MCPScopeGlobal,
							URL:       "https://enabled.example.com/mcp",
						},
						"disabled-srv": {
							Transport: api.MCPTransportStreamableHTTP,
							Scope:     api.MCPScopeGlobal,
							URL:       "https://disabled.example.com/mcp",
							Disabled:  true,
						},
						"tmpl-overridden-disabled": {
							Transport: api.MCPTransportStreamableHTTP,
							Scope:     api.MCPScopeGlobal,
							URL:       "https://tmpl.example.com/mcp",
							Disabled:  true,
						},
					},
				},
			},
		},
	}
	svc := NewService(&stubDeps{
		store: st,
		templates: map[string]map[string]api.MCPServerConfig{
			"tmpl-1": {
				"tmpl-overridden-disabled": {
					Transport: api.MCPTransportStreamableHTTP,
					Scope:     api.MCPScopeGlobal,
					URL:       "https://tmpl.example.com/mcp",
				},
			},
		},
		caller: Caller{
			User:                 principal.NewAuthenticatedUser("user-1", "user@example.com", "Test User", "member", ""),
			IsInteractiveSession: true,
		},
	})

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/agents/agent-1/mcp-auth/servers", nil)
	svc.HandleRoute(rec, req, Route{Endpoint: EndpointServers, AgentID: "agent-1"})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var resp mcpauth.ListServersResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.Len(t, resp.Servers, 1)
	assert.Equal(t, "enabled-srv", resp.Servers[0].Name)
	assert.True(t, resp.Servers[0].Eligible)
}

func TestReconcileAttempt_FailsWhenServerDisabled(t *testing.T) {
	ctx := context.Background()
	st := &stubMCPAuthStore{}
	svc := NewService(&stubDeps{store: st})

	// Compute the fingerprint while the server is enabled.
	enabledAgent := &store.Agent{
		ID:              "agent-1",
		Slug:            "agent-1",
		RuntimeBrokerID: "broker-1",
		Generation:      1,
		RunID:           "run-1",
		AppliedConfig: &store.AgentAppliedConfig{
			InlineConfig: &api.ScionConfig{
				MCPServers: map[string]api.MCPServerConfig{
					"scion-hub": {
						Transport: api.MCPTransportStreamableHTTP,
						Scope:     api.MCPScopeGlobal,
						URL:       "https://hub.example.com/mcp",
					},
				},
			},
		},
	}
	resolved, ec := svc.ResolveServerConfig(ctx, enabledAgent, "scion-hub")
	require.Nil(t, ec)
	require.NotNil(t, resolved)

	attempt := &store.MCPAuthAttempt{
		ID:              "att-1",
		AgentID:         "agent-1",
		ServerName:      "scion-hub",
		BrokerID:        "broker-1",
		ContainerID:     "run:run-1",
		AgentGeneration: 1,
		ConfigSHA256:    resolved.ConfigSHA256,
		State:           mcpauth.StateAwaitingAuthorization,
		Version:         1,
		ExpiresAt:       time.Now().UTC().Add(5 * time.Minute),
	}

	// Mark the server disabled and reconcile the active attempt.
	disabledAgent := &store.Agent{
		ID:              "agent-1",
		Slug:            "agent-1",
		RuntimeBrokerID: "broker-1",
		Generation:      1,
		RunID:           "run-1",
		AppliedConfig: &store.AgentAppliedConfig{
			InlineConfig: &api.ScionConfig{
				MCPServers: map[string]api.MCPServerConfig{
					"scion-hub": {
						Transport: api.MCPTransportStreamableHTTP,
						Scope:     api.MCPScopeGlobal,
						URL:       "https://hub.example.com/mcp",
						Disabled:  true,
					},
				},
			},
		},
	}

	reconciled := svc.reconcileAttempt(ctx, disabledAgent, attempt)
	require.NotNil(t, reconciled)
	assert.Equal(t, mcpauth.StateFailed, reconciled.State)
	require.NotNil(t, st.lastTransition)
	assert.Equal(t, mcpauth.StateFailed, st.lastTransition.ToState)
	require.NotNil(t, st.lastTransition.ErrorCode)
	assert.Equal(t, mcpauth.ErrConfigurationMismatch, *st.lastTransition.ErrorCode)
}

type stubMCPAuthStore struct {
	store.Store
	agent          *store.Agent
	user           *store.User
	lastTransition *store.MCPAuthAttemptTransition
}

func (s *stubMCPAuthStore) GetUser(_ context.Context, _ string) (*store.User, error) {
	return s.user, nil
}

func (s *stubMCPAuthStore) GetAgent(_ context.Context, _ string) (*store.Agent, error) {
	return s.agent, nil
}

func (s *stubMCPAuthStore) ListMCPAuthAttemptsForOwner(_ context.Context, _, _, _ string, _ int) ([]*store.MCPAuthAttempt, error) {
	return nil, nil
}

func (s *stubMCPAuthStore) TransitionMCPAuthAttempt(_ context.Context, tr store.MCPAuthAttemptTransition) (*store.MCPAuthAttempt, error) {
	cp := tr
	s.lastTransition = &cp
	out := &store.MCPAuthAttempt{
		ID:      tr.ID,
		State:   tr.ToState,
		Version: tr.ExpectedVersion + 1,
	}
	if tr.CallbackPort != nil {
		out.CallbackPort = *tr.CallbackPort
	}
	return out, nil
}

func TestSanitizeServerDisplayURL(t *testing.T) {
	assert.Equal(t, "https://hub.example.com/mcp", sanitizeServerDisplayURL(" https://hub.example.com/mcp?api_key=secret&x=1#frag "))
	assert.Equal(t, "https://hub.example.com/mcp", sanitizeServerDisplayURL("https://user:pass@hub.example.com/mcp?token=abc#sec"))
	assert.Equal(t, "https://hub.example.com/mcp", sanitizeServerDisplayURL("https://hub.example.com/mcp?"))
	assert.Equal(t, "", sanitizeServerDisplayURL("   "))
	assert.Equal(t, "", sanitizeServerDisplayURL("://bad-url"))
}

func TestHandleListServers_SanitizesURLs(t *testing.T) {
	st := &stubMCPAuthStore{
		user: &store.User{ID: "user-1", Status: "active"},
		agent: &store.Agent{
			ID:        "agent-1",
			CreatedBy: "user-1",
			AppliedConfig: &store.AgentAppliedConfig{
				InlineConfig: &api.ScionConfig{
					MCPServers: map[string]api.MCPServerConfig{
						"query-and-frag": {
							Transport: api.MCPTransportStreamableHTTP,
							Scope:     api.MCPScopeGlobal,
							URL:       "https://hub.example.com/mcp?api_key=top-secret#section",
						},
						"userinfo-srv": {
							Transport: api.MCPTransportStreamableHTTP,
							Scope:     api.MCPScopeGlobal,
							URL:       "https://alice:hunter2@hub.example.com/mcp?token=leak#frag",
						},
					},
				},
			},
		},
	}
	svc := NewService(&stubDeps{
		store: st,
		caller: Caller{
			User:                 principal.NewAuthenticatedUser("user-1", "user@example.com", "Test User", "member", ""),
			IsInteractiveSession: true,
		},
	})

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/agents/agent-1/mcp-auth/servers", nil)
	svc.HandleRoute(rec, req, Route{Endpoint: EndpointServers, AgentID: "agent-1"})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	body := rec.Body.String()
	for _, secret := range []string{"top-secret", "alice", "hunter2", "leak", "#section", "#frag"} {
		assert.NotContains(t, body, secret)
	}

	var resp mcpauth.ListServersResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.Len(t, resp.Servers, 2)

	byName := make(map[string]mcpauth.SanitizedServer, len(resp.Servers))
	for _, srv := range resp.Servers {
		byName[srv.Name] = srv
	}

	qf := byName["query-and-frag"]
	assert.True(t, qf.Eligible)
	assert.Equal(t, "https://hub.example.com/mcp", qf.URL)

	ui := byName["userinfo-srv"]
	assert.False(t, ui.Eligible)
	require.NotNil(t, ui.IneligibleReason)
	assert.Equal(t, mcpauth.IneligibleInvalidURL, *ui.IneligibleReason)
	assert.Equal(t, "https://hub.example.com/mcp", ui.URL)
}

func TestApplyBrokerReceipt_CallbackPortBounds(t *testing.T) {
	ctx := context.Background()
	baseAttempt := func() *store.MCPAuthAttempt {
		return &store.MCPAuthAttempt{
			ID:           "att-1",
			State:        mcpauth.StateStarting,
			ProcessNonce: "nonce-1",
			ContainerID:  "cid-1",
			ConfigSHA256: "sha-1",
			CallbackPort: 0,
			Version:      1,
			ExpiresAt:    time.Now().UTC().Add(5 * time.Minute),
		}
	}

	cases := []struct {
		name     string
		port     int
		wantSet  bool
		wantPort int
	}{
		{name: "valid ephemeral port", port: 54321, wantSet: true, wantPort: 54321},
		{name: "min valid port", port: 1, wantSet: true, wantPort: 1},
		{name: "max valid port", port: 65535, wantSet: true, wantPort: 65535},
		{name: "above 65535 ignored", port: 65536, wantSet: false},
		{name: "far above 65535 ignored", port: 100000, wantSet: false},
		{name: "zero ignored", port: 0, wantSet: false},
		{name: "negative ignored", port: -42, wantSet: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := &stubMCPAuthStore{}
			svc := NewService(&stubDeps{store: st})
			receipt := &mcpauth.BrokerAttemptReceipt{
				AttemptID:    "att-1",
				ProcessNonce: "nonce-1",
				ContainerID:  "cid-1",
				EventSeq:     1,
				State:        mcpauth.StateAwaitingAuthorization,
				CallbackPort: tc.port,
			}
			updated := svc.ApplyBrokerReceipt(ctx, baseAttempt(), receipt)
			require.NotNil(t, st.lastTransition)
			if tc.wantSet {
				require.NotNil(t, st.lastTransition.CallbackPort)
				assert.Equal(t, tc.wantPort, *st.lastTransition.CallbackPort)
				assert.Equal(t, tc.wantPort, updated.CallbackPort)
			} else {
				assert.Nil(t, st.lastTransition.CallbackPort)
				assert.Equal(t, 0, updated.CallbackPort)
			}
		})
	}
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
