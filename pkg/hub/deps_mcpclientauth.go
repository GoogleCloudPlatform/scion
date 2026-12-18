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
	"net/http"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/authzop"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/mcpclientauth"
	"github.com/GoogleCloudPlatform/scion/pkg/mcpauth"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// mcpClientAuthDeps implements mcpclientauth.Deps as a live view over *Server:
// every getter reads current server fields when called, never at construction.
type mcpClientAuthDeps struct {
	s *Server
}

var _ mcpclientauth.Deps = mcpClientAuthDeps{}

func (d mcpClientAuthDeps) Store() store.Store { return d.s.store }

func (d mcpClientAuthDeps) HubID() string { return d.s.config.HubID }

func (d mcpClientAuthDeps) ExperimentEnabled(name string) bool {
	return d.s.experimentEnabled(name)
}

func (d mcpClientAuthDeps) Caller(ctx context.Context) mcpclientauth.Caller {
	if GetAgentIdentityFromContext(ctx) != nil {
		return mcpclientauth.Caller{IsAgent: true}
	}
	user := GetUserIdentityFromContext(ctx)
	if isNilIdentity(user) {
		return mcpclientauth.Caller{}
	}
	cls, _ := inboxCredentialOf(ctx)
	return mcpclientauth.Caller{
		User:                 user,
		IsVisitor:            isVisitorIdentity(user),
		IsInteractiveSession: cls == inboxCredentialSession,
	}
}

func (d mcpClientAuthDeps) WriteSessionOnlyDenial(w http.ResponseWriter, code, message string, reason authzop.SessionOnlyReason) {
	writeSessionOnlyDenial(w, code, message, reason)
}

func (d mcpClientAuthDeps) CanAttach(ctx context.Context, user principal.UserIdentity, agent *store.Agent) bool {
	if d.s.authzService == nil {
		return true
	}
	return d.s.authzService.CheckAccess(ctx, user, agentResource(agent), ActionAttach).Allowed
}

func (d mcpClientAuthDeps) BrokerClient() mcpauth.BrokerClient {
	d.s.mu.RLock()
	override := d.s.mcpAuthBrokerClient
	d.s.mu.RUnlock()
	if override != nil {
		return override
	}
	if d.s.dispatcher != nil {
		if httpDisp, ok := d.s.dispatcher.(*HTTPAgentDispatcher); ok && httpDisp.client != nil {
			if c, ok := httpDisp.client.(mcpauth.BrokerClient); ok {
				return c
			}
		}
	}
	return nil
}

func (d mcpClientAuthDeps) StartGraceOverride() time.Duration {
	d.s.mu.RLock()
	override := d.s.mcpAuthStartGraceOverride
	d.s.mu.RUnlock()
	return override
}

func (d mcpClientAuthDeps) TemplateMCPServers(ctx context.Context, templateID string) map[string]api.MCPServerConfig {
	cfg := d.s.templateJobConfigByID(ctx, templateID)
	if cfg == nil {
		return nil
	}
	return cfg.MCPServers
}

func mapMCPAuthRoute(route AgentSubRoute) mcpclientauth.Route {
	ep := mcpclientauth.EndpointUnknown
	switch route.RouteID {
	case AgentRouteMCPAuthServers:
		ep = mcpclientauth.EndpointServers
	case AgentRouteMCPAuthAttempts:
		ep = mcpclientauth.EndpointAttempts
	case AgentRouteMCPAuthAttemptItem:
		ep = mcpclientauth.EndpointAttemptItem
	case AgentRouteMCPAuthAttemptLink:
		ep = mcpclientauth.EndpointAttemptLink
	case AgentRouteMCPAuthAttemptCheck:
		ep = mcpclientauth.EndpointAttemptCheck
	case AgentRouteMCPAuthAttemptCancel:
		ep = mcpclientauth.EndpointAttemptCancel
	}
	return mcpclientauth.Route{
		Endpoint:  ep,
		AgentID:   route.AgentID,
		AttemptID: route.Suffix.Param,
	}
}

func (s *Server) mcpClientAuthArea() *mcpclientauth.Service {
	return mcpclientauth.NewService(mcpClientAuthDeps{s: s})
}

// SetMCPAuthBrokerClient overrides the broker client used by MCP client auth
// handlers (tests only). In production, the Server's brokerClient is used.
func (s *Server) SetMCPAuthBrokerClient(c mcpauth.BrokerClient) {
	s.mu.Lock()
	s.mcpAuthBrokerClient = c
	s.mu.Unlock()
}

// handleMCPAuthRoutes dispatches all public Hub endpoints under
// /api/v1/agents/{agent_id}/mcp-auth/... behind the MCPClientAuth experiment.
func (s *Server) handleMCPAuthRoutes(w http.ResponseWriter, r *http.Request, route AgentSubRoute) {
	s.requireExperiment(experiments.MCPClientAuth, func(w http.ResponseWriter, r *http.Request) {
		s.mcpClientAuthArea().HandleRoute(w, r, mapMCPAuthRoute(route))
	})(w, r)
}

// runMCPAuthSweepLoop runs the area's background expiry and purge sweep loop.
func (s *Server) runMCPAuthSweepLoop(ctx context.Context) {
	s.mcpClientAuthArea().RunSweepLoop(ctx)
}
