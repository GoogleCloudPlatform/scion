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
	"log/slog"
	"net/http"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/authzop"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authorize"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authz"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubdeps"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// authorizeDeps is the live view of *Server that implements authorizeServiceDeps
// for authorizeService (design §3.2.2):
//   - reads *Server fields at call time (never snapshots);
//   - never returns a typed nil inside an interface;
//   - value receiver, zero allocations;
//   - no package state or side effects.
type authorizeDeps struct {
	s *Server
}

var _ authorizeServiceDeps = authorizeDeps{}

func (d authorizeDeps) Store() store.Store {
	if d.s == nil {
		return nil
	}
	return d.s.store
}

func (d authorizeDeps) Authz() authz.Decider {
	if d.s == nil || d.s.authzService == nil {
		return nil
	}
	return d.s.authzService
}

func (d authorizeDeps) Callers() hubdeps.Callers               { return baseDeps{} }
func (d authorizeDeps) Attestor() hubdeps.Attestor             { return baseDeps{} }
func (d authorizeDeps) Classifier() hubdeps.IdentityClassifier { return baseDeps{} }
func (d authorizeDeps) Identities() hubdeps.AgentIdentities    { return baseDeps{} }
func (d authorizeDeps) Logger() *slog.Logger                   { return nil }

func (d authorizeDeps) AgentStanding(ctx context.Context, agentID string) error {
	if d.s == nil {
		return authorize.ErrAuthorizeNilServer
	}
	return d.s.agentStanding(ctx, agentID)
}

func (d authorizeDeps) StandingReason(err error) string {
	return standingReason(err)
}

func (d authorizeDeps) InstallationAgentCrossAgentDenied(ctx context.Context, identity Identity, target *store.Agent) (bool, bool, string) {
	if d.s == nil {
		return true, false, "server unavailable"
	}
	return d.s.installationAgentCrossAgentDenied(ctx, identity, target)
}

func (d authorizeDeps) TestAdminRouteRefused(ctx context.Context, site string) bool {
	if d.s == nil {
		return true
	}
	return d.s.testAdminRouteRefused(ctx, site)
}

func (d authorizeDeps) WriteSessionOnlyDenial(w http.ResponseWriter, code, msg string, reason authzop.SessionOnlyReason) {
	writeSessionOnlyDenial(w, code, msg, reason)
}

func (d authorizeDeps) DelegatedRequestAdmittedFor(ctx context.Context, op authzop.OperationID, agent *store.Agent) bool {
	return delegatedRequestAdmittedFor(ctx, op, agent)
}

func (d authorizeDeps) ClampBindingsForUser(ctx context.Context, st store.Store, userID string, bindings []*store.RoleBinding) ([]*store.RoleBinding, error) {
	var authzSvc *AuthzService
	if d.s != nil {
		authzSvc = d.s.authzService
	}
	return hubClampBindingsForUser(ctx, st, authzSvc, userID, bindings)
}

func (d authorizeDeps) CrossProjectMessagingAuthoritative(ctx context.Context) (bool, int64, error) {
	if d.s == nil {
		return false, 0, authorize.ErrNoOperationalSettings
	}
	ops := d.s.GetOperationalSettings()
	if ops == nil {
		return false, 0, authorize.ErrNoOperationalSettings
	}
	res := ops.ReadAuthoritativeCrossProjectEnabled(ctx)
	return res.Enabled, res.Revision, res.Err
}

func (d authorizeDeps) ActiveDirectProjectRoles(ctx context.Context, userID, projectID string) (map[string]bool, error) {
	if d.s == nil {
		return nil, authorize.ErrAuthorizeNilServer
	}
	return activeDirectProjectRoles(ctx, d.s.store, d.s.authzService, true, userID, projectID)
}

func (s *Server) authorizeSvc() authorizeService {
	return newAuthorizeService(authorizeDeps{s: s})
}

// --- Thin *Server forwarders to (*authorizeService) ---

// authorize.go forwarders (21 methods, including scheduledTargetReadable)

func (s *Server) authorize(w http.ResponseWriter, r *http.Request, resource Resource, action Action) bool {
	svc := s.authorizeSvc()
	return svc.Authorize(w, r, resource, action)
}

func (s *Server) authorizeMsg(w http.ResponseWriter, r *http.Request, resource Resource, action Action, msg string) bool {
	svc := s.authorizeSvc()
	return svc.AuthorizeMsg(w, r, resource, action, msg)
}

func (s *Server) authorizeWithEvidence(w http.ResponseWriter, r *http.Request, resource Resource, action Action, evidence TargetScopeEvidence) bool {
	svc := s.authorizeSvc()
	return svc.AuthorizeWithEvidence(w, r, resource, action, evidence)
}

func (s *Server) authorizeRead(w http.ResponseWriter, r *http.Request, resource Resource, notFoundLabel string) bool {
	svc := s.authorizeSvc()
	return svc.AuthorizeRead(w, r, resource, notFoundLabel)
}

func (s *Server) authorizeReadAction(w http.ResponseWriter, r *http.Request, resource Resource, action Action, notFoundLabel string) bool {
	svc := s.authorizeSvc()
	return svc.AuthorizeReadAction(w, r, resource, action, notFoundLabel)
}

func (s *Server) brokerMayReadCatalogResource(ctx context.Context, broker BrokerIdentity, scope, scopeID string) bool {
	svc := s.authorizeSvc()
	return svc.BrokerMayReadCatalogResource(ctx, broker, scope, scopeID)
}

func (s *Server) brokerMayReadUserTemplateForAgent(ctx context.Context, broker BrokerIdentity, template *store.Template, agentID string) bool {
	svc := s.authorizeSvc()
	return svc.BrokerMayReadUserTemplateForAgent(ctx, broker, template, agentID)
}

func (s *Server) brokerMayReadUserHarnessConfigForAgent(ctx context.Context, broker BrokerIdentity, hc *store.HarnessConfig, agentID string) bool {
	svc := s.authorizeSvc()
	return svc.BrokerMayReadUserHarnessConfigForAgent(ctx, broker, hc, agentID)
}

func (s *Server) agentCreateDecision(ctx context.Context, identity Identity, projectID string) Decision {
	svc := s.authorizeSvc()
	return svc.AgentCreateDecision(ctx, identity, projectID)
}

func (s *Server) authorizeAgentCreateDecision(ctx context.Context, identity Identity, projectID string) *agentCreateDenial {
	svc := s.authorizeSvc()
	return svc.AuthorizeAgentCreateDecision(ctx, identity, projectID)
}

func (s *Server) authorizeAgentCreate(w http.ResponseWriter, r *http.Request, projectID string) bool {
	svc := s.authorizeSvc()
	return svc.AuthorizeAgentCreate(w, r, projectID)
}

func (s *Server) authorizeAgentTargetAction(ctx context.Context, identity Identity, target *store.Agent, action Action) *agentTargetDenial {
	svc := s.authorizeSvc()
	return svc.AuthorizeAgentTargetAction(ctx, identity, target, action)
}

func (s *Server) authorizeAgentLifecycle(w http.ResponseWriter, r *http.Request, agent *store.Agent, action Action) bool {
	svc := s.authorizeSvc()
	return svc.AuthorizeAgentLifecycle(w, r, agent, action)
}

func (s *Server) agentLifecycleAllowed(ctx context.Context, identity Identity, target *store.Agent) bool {
	svc := s.authorizeSvc()
	return svc.AgentLifecycleAllowed(ctx, identity, target)
}

func (s *Server) agentFullHistoryDecision(ctx context.Context, identity Identity, agent *store.Agent) Decision {
	svc := s.authorizeSvc()
	return svc.AgentFullHistoryDecision(ctx, identity, agent)
}

func (s *Server) requireAdmin(w http.ResponseWriter, r *http.Request) (UserIdentity, bool) {
	svc := s.authorizeSvc()
	return svc.RequireAdmin(w, r) //nolint:staticcheck // SA1019: thin Server forwarder for deprecated RequireAdmin fallback
}

func (s *Server) requireAdminAt(w http.ResponseWriter, r *http.Request, reason authzop.SessionOnlyReason, site string) (UserIdentity, bool) {
	svc := s.authorizeSvc()
	return svc.RequireAdminAt(w, r, reason, site)
}

func (s *Server) newSelfScopeCheck(ctx context.Context, identity Identity, permissionID string) *selfScopeCheck {
	svc := s.authorizeSvc()
	return svc.NewSelfScopeCheck(ctx, identity, permissionID)
}

func (s *Server) authorizeSelfScoped(w http.ResponseWriter, r *http.Request, permissionID string, rowProjectID string) bool {
	svc := s.authorizeSvc()
	return svc.AuthorizeSelfScoped(w, r, permissionID, rowProjectID)
}

func (s *Server) scheduledTargetReadable(ctx context.Context, identity Identity, agent *store.Agent) bool {
	svc := s.authorizeSvc()
	return svc.ScheduledTargetReadable(ctx, identity, agent)
}

// authorize_agentkeys.go forwarders (4 methods)

func (s *Server) authorizeAgentKeys(r *http.Request, target *store.Agent) KeysAuthzDecision {
	svc := s.authorizeSvc()
	return svc.AuthorizeAgentKeys(r, target)
}

func (s *Server) authorizeAgentKeysCrossProject(r *http.Request, targetProjectID string) *KeysAuthzDecision {
	svc := s.authorizeSvc()
	return svc.AuthorizeAgentKeysCrossProject(r, targetProjectID)
}

// authorize_message.go forwarders

func (s *Server) CheckEffectiveMembership(ctx context.Context, userID, projectID string) EffectiveMembershipResult {
	svc := s.authorizeSvc()
	return svc.CheckEffectiveMembership(ctx, userID, projectID)
}

func (s *Server) authorizeAgentMessage(ctx context.Context, senderIdentity Identity, targetAgent *store.Agent, isSystemPlane bool) (bool, string, *MessageDecision) {
	svc := s.authorizeSvc()
	return svc.AuthorizeAgentMessage(ctx, senderIdentity, targetAgent, isSystemPlane)
}

func (s *Server) delegatedActorAgent(ctx context.Context, sender Identity) *store.Agent {
	svc := s.authorizeSvc()
	return svc.DelegatedActorAgent(ctx, sender)
}

func (s *Server) EvaluateAgentMessage(ctx context.Context, senderIdentity Identity, targetAgent *store.Agent) MessageDecision {
	svc := s.authorizeSvc()
	return svc.EvaluateAgentMessage(ctx, senderIdentity, targetAgent)
}

func (s *Server) evaluateAgentMessageForSender(ctx context.Context, agentIdent AgentIdentity, senderAgent, targetAgent *store.Agent) MessageDecision {
	svc := s.authorizeSvc()
	return svc.EvaluateAgentMessageForSender(ctx, agentIdent, senderAgent, targetAgent)
}

func (s *Server) EvaluateCrossProjectReadAccess(ctx context.Context, readerAgent, peerAgent *store.Agent) (bool, string) {
	svc := s.authorizeSvc()
	return svc.EvaluateCrossProjectReadAccess(ctx, readerAgent, peerAgent)
}

func (s *Server) isProjectOwner(ctx context.Context, userID, projectID string) bool {
	svc := s.authorizeSvc()
	return svc.IsProjectOwner(ctx, userID, projectID)
}

// authorize_message_mode_grant.go forwarders

func (s *Server) AuthorizeMessageModeGrant(ctx context.Context, actor Identity, targetProjectID, resolvedMode string) MessageModeGrantDecision {
	svc := s.authorizeSvc()
	return svc.AuthorizeMessageModeGrant(ctx, actor, targetProjectID, resolvedMode)
}

// authorize_scheduled_agent.go forwarders

func (s *Server) authorizeScheduledDispatchAgentAuthoring(w http.ResponseWriter, r *http.Request) bool {
	svc := s.authorizeSvc()
	return svc.AuthorizeScheduledDispatchAgentAuthoring(w, r)
}

// authorized_list.go forwarders

func (s *Server) resolveCatalogListScope(ctx context.Context, identity Identity, resourceType, listPerm, readPerm string) (*store.CatalogAccessScope, error) {
	svc := s.authorizeSvc()
	return svc.ResolveCatalogListScope(ctx, identity, resourceType, listPerm, readPerm)
}

// --- Thin hub free-function wrappers using hub seams ---

func agentFullHistoryDecide(ctx context.Context, authzSvc *AuthzService, identity Identity, agent *store.Agent) Decision {
	var dec authz.Decider
	if authzSvc != nil {
		dec = authzSvc
	}
	return agentFullHistoryDecideWith(ctx, dec, baseDeps{}, identity, agent)
}

func selfScopedDecision(identity Identity, permissionID, rowProjectID string) (ok bool, reason string) {
	return selfScopedDecisionWith(baseDeps{}, identity, permissionID, rowProjectID)
}

func checkEffectiveMembership(ctx context.Context, st store.Store, authzSvc *AuthzService, userID, projectID string) EffectiveMembershipResult {
	return checkEffectiveMembershipWith(ctx, st, func(ctx context.Context, st store.Store, userID string, bindings []*store.RoleBinding) ([]*store.RoleBinding, error) {
		return hubClampBindingsForUser(ctx, st, authzSvc, userID, bindings)
	}, userID, projectID)
}

func authorizeDeferredAuthoringCredential(w http.ResponseWriter, r *http.Request) bool {
	return authorizeDeferredAuthoringCredentialWith(w, r, baseDeps{}, baseDeps{})
}

func authorizeScheduleAuthoringCredential(w http.ResponseWriter, r *http.Request) bool {
	return authorizeScheduleAuthoringCredentialWith(w, r, baseDeps{}, baseDeps{})
}
