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

// Package mcpclientauth implements the Hub-side MCP client OAuth attempt
// handlers, attempt reconciliation state machine, background expiry/invalidation
// sweeper, and broker client transport wrappers.
package mcpclientauth

import (
	"context"
	"net/http"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/authzop"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/mcpauth"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// Endpoint identifies one of the MCP client auth HTTP routes resolved by
// the Hub agent router.
type Endpoint int

const (
	EndpointUnknown Endpoint = iota
	EndpointServers
	EndpointAttempts
	EndpointAttemptItem
	EndpointAttemptLink
	EndpointAttemptCheck
	EndpointAttemptCancel
)

// Route carries the Hub-resolved MCP auth endpoint and path parameters.
type Route struct {
	Endpoint  Endpoint
	AgentID   string
	AttemptID string
}

// Caller carries Hub-classified caller identity facts for an HTTP request.
type Caller struct {
	User                 principal.UserIdentity
	IsAgent              bool
	IsVisitor            bool
	IsInteractiveSession bool
}

// Deps supplies live Hub capabilities consumed by the MCP client auth area.
// Implementations read current Hub state on every call rather than snapshotting
// fields at construction.
type Deps interface {
	Store() store.Store
	HubID() string
	ExperimentEnabled(name string) bool
	Caller(ctx context.Context) Caller
	WriteSessionOnlyDenial(w http.ResponseWriter, code, message string, reason authzop.SessionOnlyReason)
	CanAttach(ctx context.Context, user principal.UserIdentity, agent *store.Agent) bool
	BrokerClient() mcpauth.BrokerClient
	StartGraceOverride() time.Duration
	TemplateMCPServers(ctx context.Context, templateID string) map[string]api.MCPServerConfig
}

// Service is the stateless entry point for the MCP client auth Hub area.
type Service struct {
	deps Deps
}

// NewService constructs a Service backed by live Hub dependencies.
func NewService(deps Deps) *Service {
	return &Service{deps: deps}
}
