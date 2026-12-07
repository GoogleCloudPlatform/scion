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
	"net/http"

	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authz"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/gcpclient"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubdeps"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// errGCPServiceUnavailable is returned by non-HTTP gcpService methods when the
// service receiver or its dependencies are nil (fail closed).
var errGCPServiceUnavailable = errors.New("GCP service unavailable")

// GCPConfig is a per-call value snapshot of the ServerConfig fields consumed
// by gcpService. It is built fresh on each Config() call so tests that mutate
// Server.config after New() are observed immediately.
type GCPConfig struct {
	GCPProjectID         string
	GCPMintCapGlobal     int
	GCPMintCapPerProject int
}

// EmbeddedBrokerView is a per-call copy of the server's embedded broker state.
// IDs contains only server-recorded embedded broker IDs (never writable broker
// labels).
type EmbeddedBrokerView struct {
	IDs     []string
	RegErr  string
	Pending bool
}

// Has reports whether brokerID is an embedded broker of this process.
func (v EmbeddedBrokerView) Has(brokerID string) bool {
	if brokerID == "" {
		return false
	}
	for _, id := range v.IDs {
		if id == brokerID {
			return true
		}
	}
	return false
}

// gcpAuthz is the narrow authorization decider consumed by gcpService:
// authz.Decider plus DecideStoredAgentServiceAccountUse. *AuthzService
// satisfies it.
type gcpAuthz interface {
	authz.Decider
	DecideStoredAgentServiceAccountUse(ctx context.Context, a *store.Agent, sa *store.GCPServiceAccount) Decision
	ResolveListScopes(ctx context.Context, identity Identity, permissionID string) (ListScopeResult, error)
}

// gcpServiceDeps is the hub-side dependency boundary for gcpService
// (ptone/scion#4280, R2-1). Methods are added only when a consumer in the
// moved GCP cluster calls them.
//
// Production code implements this interface solely via gcpDeps in
// pkg/hub/deps_gcp.go (enforced by gcp_deps_guard_test.go).
type gcpServiceDeps interface {
	// Core hub state & clients
	Store() store.Store
	Authz() gcpAuthz
	Callers() hubdeps.Callers
	IAMAdmin() gcpclient.GCPServiceAccountAdmin
	Config() GCPConfig
	ExperimentEnabled(name string) bool

	// Audit
	Audit() GCPAuditSink
	AuditActor(ctx context.Context) GCPAuditActor

	// Authorization & list-read helpers staying in hub
	Authorize(w http.ResponseWriter, r *http.Request, resource Resource, action Action) bool
	// AuthorizeGCPServiceAccount is a temporary P2a->P2b bridge for
	// getGCPServiceAccountStatus until handlers_gcp_identity.go converts to gcpService.
	AuthorizeGCPServiceAccount(w http.ResponseWriter, r *http.Request, sa *store.GCPServiceAccount, action Action) bool
	ReadableAgentRows(ctx context.Context, identity Identity, items []store.Agent) ([]store.Agent, error)

	// Hub events & SA-assignment / cache helpers staying in hub
	PublishProjectUpdated(ctx context.Context, project *store.Project)
	InvalidateActAsCache(saEmail string)
	HubSAEmail() string
	SAAssignCheckMode() string

	// Broker & settings helpers staying in hub
	EmbeddedBrokerSnapshot() EmbeddedBrokerView
	HubAgentDefaults() opsettings.AgentDefaultsSettings
	MatchProjectProviderBroker(ctx context.Context, providers []store.ProjectProvider, ref string) (string, *store.RuntimeBroker, error, bool)

	// Server-owned GCP caches (state stays on *Server per design §3.5)
	WIRoleMembers() *wiRoleMembersCache
	HubSAMappingCache() *hubSAMappingViewCache
}

// gcpService holds GCP identity and quota handlers decoupled from *Server via
// gcpServiceDeps. It is a stateless value struct; all mutable state stays on
// *Server and is read live through gcpServiceDeps. A nil receiver or nil deps
// fails closed on every method.
type gcpService struct {
	d gcpServiceDeps
}

// newGCPService constructs a gcpService backed by d. In production code this
// constructor is called solely by (*Server).gcpSvc in pkg/hub/deps_gcp.go
// (enforced by gcp_deps_guard_test.go).
func newGCPService(d gcpServiceDeps) gcpService {
	return gcpService{d: d}
}

// agentIdentityFromContext returns the authenticated agent identity from ctx
// via gcpServiceDeps.Callers(), stripping typed-nil identities.
func (s *gcpService) agentIdentityFromContext(ctx context.Context) AgentIdentity {
	if s == nil || s.d == nil {
		return nil
	}
	callers := s.d.Callers()
	if callers == nil {
		return nil
	}
	identity := callers.Identity(ctx)
	if isNilIdentity(identity) {
		return nil
	}
	if agent, ok := identity.(AgentIdentity); ok {
		return agent
	}
	return nil
}

// checkAgentReadScope enforces that agent callers hold ScopeProjectRead.
func (s *gcpService) checkAgentReadScope(w http.ResponseWriter, r *http.Request) bool {
	if agentIdent := s.agentIdentityFromContext(r.Context()); agentIdent != nil {
		if !agentIdent.HasScope(ScopeProjectRead) {
			writeError(w, http.StatusForbidden, ErrCodeForbidden,
				"Missing required scope: project:read", nil)
			return false
		}
	}
	return true
}
