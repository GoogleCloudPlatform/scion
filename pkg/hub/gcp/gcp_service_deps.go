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

package gcp

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authz"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authzkernel"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/gcpclient"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubdeps"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// ErrGCPServiceUnavailable is returned by non-HTTP Service methods when the
// service receiver or its dependencies are nil (fail closed).
var ErrGCPServiceUnavailable = errors.New("GCP service unavailable")

// GCPConfig is a per-call value snapshot of the ServerConfig fields consumed
// by Service. It is built fresh on each Config() call so tests that mutate
// Server.config after New() are observed immediately.
type GCPConfig struct {
	GCPProjectID         string
	GCPMintCapGlobal     int
	GCPMintCapPerProject int
	GCPMintCapPerHub     int
	HubID                string
}

// AgentClaimsView is a value copy of the agent token claims fields consumed
// by Service token-mint handlers.
type AgentClaimsView struct {
	Subject string
	Scopes  []principal.AgentTokenScope
}

// HasScope reports whether the agent claims include scope.
func (v AgentClaimsView) HasScope(scope principal.AgentTokenScope) bool {
	for _, s := range v.Scopes {
		if s == scope {
			return true
		}
	}
	return false
}

// GCSLinkRuntime is a per-call value snapshot of the six Server.gcsLink*
// fields consumed by the gs:// link proxy (design §3.5). Sem is a channel
// value so copying shares the underlying semaphore; test-only overrides stay
// test-only with no production writers.
type GCSLinkRuntime struct {
	BaseTransport           *http.Transport
	RateLimiter             *GCPTokenRateLimiter
	Sem                     chan struct{}
	SourceFactory           GcsSourceFactory
	RequestDeadlineOverride time.Duration
	EndpointOverride        string
}

// EmbeddedBrokerView is a per-call copy of the server's embedded broker state.
// IDs contains only server-recorded embedded broker IDs (never writable broker
// labels).
type EmbeddedBrokerView struct {
	IDs         []string
	RegErr      string
	Pending     bool
	WaitTimeout time.Duration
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

// SAAssignOutcome is the value-type result of Deps.EvaluateSAAssignment,
// decoupling G3 from the unexported saAssignDenial type in sa_assign_gate.go.
// When Allowed is false, StatusCode, Code, Message, Details, and ErrorText carry
// the exact HTTP response and non-HTTP error text to emit.
type SAAssignOutcome struct {
	Allowed    bool
	StatusCode int
	Code       string
	Message    string
	Details    map[string]interface{}
	ErrorText  string
	// Err optionally carries the underlying hub-side error (e.g. *saAssignDenial)
	// so staying hub callers using errors.As remain compatible.
	Err error
}

// Error returns the non-HTTP error text for a denied assignment.
func (o *SAAssignOutcome) Error() string {
	if o == nil || o.Allowed {
		return ""
	}
	if o.ErrorText != "" {
		return o.ErrorText
	}
	if o.Message != "" {
		return "service-account assignment denied: " + o.Message
	}
	return "service-account assignment denied: insufficient permissions"
}

// Unwrap returns the underlying error, if any, for errors.As / errors.Is.
func (o *SAAssignOutcome) Unwrap() error {
	if o == nil {
		return nil
	}
	return o.Err
}

// Write renders a denied SAAssignOutcome via apierr.WriteError.
func (o SAAssignOutcome) Write(w http.ResponseWriter) {
	if o.Allowed {
		return
	}
	if o.StatusCode == 0 {
		code := o.Code
		if code == "" {
			code = ErrCodeIdentityAssignDenied
		}
		msg := o.Message
		if msg == "" {
			msg = "Insufficient permissions"
		}
		apierr.WriteError(w, http.StatusForbidden, code, msg, o.Details)
		return
	}
	apierr.WriteError(w, o.StatusCode, o.Code, o.Message, o.Details)
}

// GcpAuthz is the narrow authorization decider consumed by Service:
// authz.Decider plus DecideStoredAgentServiceAccountUse. *AuthzService
// satisfies it.
type GcpAuthz interface {
	authz.Decider
	DecideStoredAgentServiceAccountUse(ctx context.Context, a *store.Agent, sa *store.GCPServiceAccount) authz.Decision
	ResolveListScopes(ctx context.Context, identity principal.Identity, permissionID string) (authz.ListScopeResult, error)
	IsCurrentHubMember(ctx context.Context, userID string) (bool, error)
	ComputeCapabilities(ctx context.Context, identity principal.Identity, resource authzkernel.Resource) *authz.Capabilities
	ComputeCapabilitiesBatch(ctx context.Context, identity principal.Identity, resources []authzkernel.Resource, resourceType string) []*authz.Capabilities
	ComputeScopeCapabilities(ctx context.Context, identity principal.Identity, scopeType, scopeID, resourceType string) *authz.Capabilities
}

// Deps is the hub-side dependency boundary for Service
// (ptone/scion#4280, R2-1). Methods are added only when a consumer in the
// moved GCP cluster calls them.
//
// Production code implements this interface solely via gcpDeps in
// pkg/hub/deps_gcp.go (enforced by gcp_deps_guard_test.go).
type Deps interface {
	// Core hub state & clients
	Store() store.Store
	Authz() GcpAuthz
	Callers() hubdeps.Callers
	Classifier() hubdeps.IdentityClassifier
	HubID() string
	IAMAdmin() gcpclient.GCPServiceAccountAdmin
	TokenGenerator() gcpclient.GCPTokenGenerator
	TokenMetrics() GCPTokenMetricsRecorder
	TokenRateLimiter() *GCPTokenRateLimiter
	Config() GCPConfig
	ExperimentEnabled(name string) bool
	AgentClaims(ctx context.Context) (AgentClaimsView, bool)

	// Audit
	Audit() GCPAuditSink
	AuditActor(ctx context.Context) GCPAuditActor
	SAAssignmentAudit() store.SAAssignmentAuditSink

	// Authorization, standing & list-read helpers staying in hub
	Authorize(w http.ResponseWriter, r *http.Request, resource authzkernel.Resource, action authzkernel.Action) bool
	AuthorizeWithEvidence(w http.ResponseWriter, r *http.Request, resource authzkernel.Resource, action authzkernel.Action, evidence authz.TargetScopeEvidence) bool
	AgentStanding(ctx context.Context, agentID string) error
	AgentStandingForbidden(ctx context.Context, w http.ResponseWriter, agentID string) bool
	StandingReason(err error) string
	RefuseCloudRunNativeMint(ctx context.Context, w http.ResponseWriter, agent *store.Agent) bool
	ReadableAgentRows(ctx context.Context, identity principal.Identity, items []store.Agent) ([]store.Agent, error)

	// Hub events & SA-assignment / cache helpers staying in hub
	PublishProjectUpdated(ctx context.Context, project *store.Project)
	InvalidateActAsCache(saEmail string)
	HubSAEmail() string
	SAAssignCheckMode() string
	SAAssignChecker() store.CallerPermissionChecker
	WithSAProjectAccessWarning(ctx context.Context, warnings []string, sa *store.GCPServiceAccount) []string
	EvaluateSAAssignment(ctx context.Context, r *http.Request, sa *store.GCPServiceAccount, projectID, surface string) SAAssignOutcome
	EvaluatePassthroughIdentity(ctx context.Context, r *http.Request, broker *store.RuntimeBroker, projectID, surface string) (allowed bool, denialMsg string)

	// Broker & settings helpers staying in hub
	EmbeddedBrokerSnapshot() EmbeddedBrokerView
	WaitForEmbeddedBroker(ctx context.Context) EmbeddedBrokerView
	HubAgentDefaults() opsettings.AgentDefaultsSettings
	MatchProjectProviderBroker(ctx context.Context, providers []store.ProjectProvider, ref string) (string, *store.RuntimeBroker, error, bool)

	// Server-owned GCP caches (state stays on *Server per design §3.5)
	WIRoleMembers() *WiRoleMembersCache
	HubSAMappingCache() *HubSAMappingViewCache

	// GCS link proxy (state stays on *Server per design §3.5; helpers stay in hub)
	GCSLink() GCSLinkRuntime
	CanUserReadMessage(ctx context.Context, user principal.Identity, msg *store.Message) bool
	SetUntrustedContentHeaders(w http.ResponseWriter)
	AgentCloudRunNativelyAssigned(ctx context.Context, agent *store.Agent) (bool, error)
}

// Service holds GCP identity and quota handlers decoupled from *Server via
// Deps. It is a stateless value struct; all mutable state stays on
// *Server and is read live through Deps. A nil receiver or nil deps
// fails closed on every method.
type Service struct {
	d Deps
}

// New constructs a Service backed by d. In production code this
// constructor is called solely by (*Server).gcpSvc in pkg/hub/deps_gcp.go
// (enforced by gcp_deps_guard_test.go).
func New(d Deps) Service {
	return Service{d: d}
}

// agentIdentityFromContext returns the authenticated agent identity from ctx
// via Deps.Callers(), stripping typed-nil identities.
func (s *Service) agentIdentityFromContext(ctx context.Context) principal.AgentIdentity {
	if s == nil || s.d == nil {
		return nil
	}
	callers := s.d.Callers()
	if callers == nil {
		return nil
	}
	identity := callers.Identity(ctx)
	if principal.IsNilIdentity(identity) {
		return nil
	}
	if agent, ok := identity.(principal.AgentIdentity); ok {
		return agent
	}
	return nil
}

// checkAgentReadScope enforces that agent callers hold ScopeProjectRead.
func (s *Service) checkAgentReadScope(w http.ResponseWriter, r *http.Request) bool {
	if agentIdent := s.agentIdentityFromContext(r.Context()); agentIdent != nil {
		if !agentIdent.HasScope(principal.ScopeProjectRead) {
			apierr.WriteError(w, http.StatusForbidden, apierr.ErrCodeForbidden,
				"Missing required scope: project:read", nil)
			return false
		}
	}
	return true
}
