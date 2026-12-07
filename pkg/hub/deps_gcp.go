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
	"sort"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authorize"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authz"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/gcpclient"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubdeps"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// gcpDeps is the live view of *Server that implements gcpServiceDeps
// (ptone/scion#4280, R2-1):
//   - reads *Server fields at call time (never snapshots);
//   - never returns a typed nil inside an interface;
//   - value receiver, zero allocations;
//   - no package state or side effects;
//   - nil *Server fails closed.
type gcpDeps struct {
	s *Server
}

var _ gcpServiceDeps = gcpDeps{}

// gcpAuditAdapter wraps *Server (single pointer -> zero-alloc interface boxing)
// to satisfy GCPAuditSink against Server.auditLogger at call time.
type gcpAuditAdapter struct {
	s *Server
}

var _ GCPAuditSink = gcpAuditAdapter{}

func (a gcpAuditAdapter) LogGCPTokenEvent(ctx context.Context, e *GCPTokenEvent) error {
	if a.s == nil || a.s.auditLogger == nil {
		return nil
	}
	return a.s.auditLogger.LogGCPTokenEvent(ctx, e)
}

func (a gcpAuditAdapter) LogGCSLinkFetchEvent(ctx context.Context, e *GCSLinkFetchEvent) error {
	if a.s == nil || a.s.auditLogger == nil {
		return nil
	}
	return a.s.auditLogger.LogGCSLinkFetchEvent(ctx, e)
}

func (a gcpAuditAdapter) LogGCPServiceAccountEvent(ctx context.Context, e *GCPServiceAccountAuditEvent) error {
	if a.s != nil {
		if sa, ok := a.s.auditLogger.(gcpServiceAccountAuditor); ok {
			return sa.LogGCPServiceAccountEvent(ctx, e)
		}
	}
	slog.Default().LogAttrs(ctx, gcpServiceAccountAuditLevel(e), "GCP service account audit event", gcpServiceAccountAuditAttrs(e)...)
	return nil
}

func (a gcpAuditAdapter) ActorFromContext(ctx context.Context) GCPAuditActor {
	return gcpAuditActorFromContext(ctx)
}

func gcpAuditActorFromContext(ctx context.Context) GCPAuditActor {
	actor := auditActorFromContext(ctx)
	return GCPAuditActor{
		PrincipalKind:  actor.PrincipalKind,
		PrincipalID:    actor.PrincipalID,
		CredentialKind: actor.CredentialKind,
		CredentialID:   actor.CredentialID,
	}
}

func (d gcpDeps) Store() store.Store {
	if d.s == nil {
		return nil
	}
	return d.s.store
}

func (d gcpDeps) Authz() gcpAuthz {
	if d.s == nil || d.s.authzService == nil {
		return nil
	}
	return d.s.authzService
}

func (d gcpDeps) Callers() hubdeps.Callers {
	return baseDeps{}
}

func (d gcpDeps) Classifier() hubdeps.IdentityClassifier {
	return baseDeps{}
}

func (d gcpDeps) HubID() string {
	if d.s == nil {
		return ""
	}
	return d.s.HubID()
}

func (d gcpDeps) IAMAdmin() gcpclient.GCPServiceAccountAdmin {
	if d.s == nil || d.s.gcpIAMAdmin == nil {
		return nil
	}
	return d.s.gcpIAMAdmin
}

func (d gcpDeps) TokenGenerator() gcpclient.GCPTokenGenerator {
	if d.s == nil || d.s.gcpTokenGenerator == nil {
		return nil
	}
	return d.s.gcpTokenGenerator
}

func (d gcpDeps) TokenMetrics() GCPTokenMetricsRecorder {
	if d.s == nil || d.s.gcpTokenMetrics == nil {
		return nil
	}
	return d.s.gcpTokenMetrics
}

func (d gcpDeps) TokenRateLimiter() *GCPTokenRateLimiter {
	if d.s == nil {
		return nil
	}
	return d.s.gcpTokenRateLimiter
}

func (d gcpDeps) Config() GCPConfig {
	if d.s == nil {
		return GCPConfig{}
	}
	return GCPConfig{
		GCPProjectID:         d.s.config.GCPProjectID,
		GCPMintCapGlobal:     d.s.config.GCPMintCapGlobal,
		GCPMintCapPerProject: d.s.config.GCPMintCapPerProject,
		GCPMintCapPerHub:     d.s.config.GCPMintCapPerHub,
		HubID:                d.s.config.HubID,
	}
}

func (d gcpDeps) AgentClaims(ctx context.Context) (AgentClaimsView, bool) {
	c := GetAgentFromContext(ctx)
	if c == nil {
		return AgentClaimsView{}, false
	}
	return AgentClaimsView{
		Subject: c.Subject,
		Scopes:  c.Scopes,
	}, true
}

func (d gcpDeps) ExperimentEnabled(name string) bool {
	if d.s == nil {
		return false
	}
	return d.s.experimentEnabled(name)
}

func (d gcpDeps) Audit() GCPAuditSink {
	if d.s == nil || d.s.auditLogger == nil {
		return nil
	}
	return gcpAuditAdapter(d)
}

func (d gcpDeps) AuditActor(ctx context.Context) GCPAuditActor {
	return gcpAuditActorFromContext(ctx)
}

func (d gcpDeps) SAAssignmentAudit() store.SAAssignmentAuditSink {
	if d.s == nil {
		return nil
	}
	l := d.s.GetAuditLogger()
	if l == nil {
		return nil
	}
	return l
}

func (d gcpDeps) Authorize(w http.ResponseWriter, r *http.Request, resource Resource, action Action) bool {
	if d.s == nil {
		Forbidden(w)
		return false
	}
	return d.s.authorize(w, r, resource, action)
}

func (d gcpDeps) AuthorizeWithEvidence(w http.ResponseWriter, r *http.Request, resource Resource, action Action, evidence TargetScopeEvidence) bool {
	if d.s == nil {
		Forbidden(w)
		return false
	}
	return d.s.authorizeWithEvidence(w, r, resource, action, evidence)
}

func (d gcpDeps) AgentStanding(ctx context.Context, agentID string) error {
	if d.s == nil {
		return errGCPServiceUnavailable
	}
	return d.s.agentStanding(ctx, agentID)
}

func (d gcpDeps) AgentStandingForbidden(ctx context.Context, w http.ResponseWriter, agentID string) bool {
	if d.s == nil {
		Forbidden(w)
		return true
	}
	return d.s.agentStandingForbidden(ctx, w, agentID)
}

func (d gcpDeps) StandingReason(err error) string {
	return standingReason(err)
}

func (d gcpDeps) RefuseCloudRunNativeMint(ctx context.Context, w http.ResponseWriter, agent *store.Agent) bool {
	if d.s == nil {
		writeError(w, http.StatusServiceUnavailable, ErrCodeUnavailable, "GCP service unavailable", nil)
		return true
	}
	return d.s.refuseCloudRunNativeMint(ctx, w, agent)
}

func (d gcpDeps) ReadableAgentRows(ctx context.Context, identity Identity, items []store.Agent) ([]store.Agent, error) {
	if d.s == nil {
		return nil, errGCPServiceUnavailable
	}
	return d.s.readableAgentRows(ctx, identity, items)
}

func (d gcpDeps) PublishProjectUpdated(ctx context.Context, project *store.Project) {
	if d.s == nil || d.s.events == nil {
		return
	}
	d.s.events.PublishProjectUpdated(ctx, project)
}

func (d gcpDeps) InvalidateActAsCache(saEmail string) {
	if d.s == nil {
		return
	}
	d.s.invalidateActAsCache(saEmail)
}

func (d gcpDeps) HubSAEmail() string {
	if d.s == nil {
		return ""
	}
	return d.s.hubSAEmail()
}

func (d gcpDeps) SAAssignCheckMode() string {
	if d.s == nil {
		return ""
	}
	return d.s.saAssignCheckModeValue()
}

func (d gcpDeps) SAAssignChecker() store.CallerPermissionChecker {
	if d.s == nil {
		return nil
	}
	c := d.s.saAssignCheckerFor()
	if c == nil {
		return nil
	}
	return c
}

func (d gcpDeps) WithSAProjectAccessWarning(ctx context.Context, warnings []string, sa *store.GCPServiceAccount) []string {
	if d.s == nil {
		return warnings
	}
	return d.s.withSAProjectAccessWarning(ctx, warnings, sa)
}

func saAssignStructuredDetails(resourceType string, cause DenyCause) map[string]interface{} {
	details := make(map[string]interface{}, 5)
	if resourceType != "" {
		details["resource_type"] = resourceType
	}
	details["denied_action"] = string(ActionAssign)
	if cause == authz.DenyCauseCeilingUnrecorded {
		details["deny_cause"] = string(authz.DenyCauseCeilingUnrecorded)
		details["remediation"] = authorize.RemediationDelegationProvenanceAdoption
		details["remediation_path"] = authz.DelegationAdoptionPath
	}
	return details
}

func saAssignOutcomeFromDenial(d *saAssignDenial) SAAssignOutcome {
	if d == nil {
		return SAAssignOutcome{Allowed: true}
	}
	out := SAAssignOutcome{
		Allowed:   false,
		ErrorText: d.Error(),
		Err:       d,
	}
	switch d.kind {
	case saAssignDenyUnauthorized:
		out.StatusCode = http.StatusUnauthorized
		out.Code = ErrCodeUnauthorized
		out.Message = "Authentication required"
	case saAssignDenyForbiddenStructured:
		msg := d.msg
		if msg == "" {
			msg = "Insufficient permissions"
		}
		out.StatusCode = http.StatusForbidden
		out.Code = ErrCodeIdentityAssignDenied
		out.Message = msg
		out.Details = saAssignStructuredDetails(d.resourceType, d.cause)
	case saAssignDenyValidation:
		code := d.code
		if code == "" {
			code = ErrCodeValidationError
		}
		out.StatusCode = http.StatusBadRequest
		out.Code = code
		out.Message = d.msg
	default:
		msg := d.msg
		if msg == "" {
			msg = saAssignGenericForbiddenMsg
		}
		out.StatusCode = http.StatusForbidden
		out.Code = ErrCodeIdentityAssignDenied
		out.Message = msg
		out.Details = saAssignStructuredDetails("gcp_service_account", "")
	}
	return out
}

func (d gcpDeps) EvaluateSAAssignment(ctx context.Context, r *http.Request, sa *store.GCPServiceAccount, projectID, surface string) SAAssignOutcome {
	if d.s == nil {
		return saAssignOutcomeFromDenial(&saAssignDenial{kind: saAssignDenyForbidden})
	}
	return saAssignOutcomeFromDenial(d.s.evaluateSAAssignment(ctx, r, sa, projectID, surface))
}

func (d gcpDeps) EvaluatePassthroughIdentity(ctx context.Context, r *http.Request, broker *store.RuntimeBroker, projectID, surface string) (bool, string) {
	if d.s == nil {
		return false, errGCPServiceUnavailable.Error()
	}
	if denial := d.s.evaluatePassthroughIdentity(ctx, r, broker, projectID, surface); denial != nil {
		return false, denial.msg
	}
	return true, ""
}

func (d gcpDeps) EmbeddedBrokerSnapshot() EmbeddedBrokerView {
	if d.s == nil {
		return EmbeddedBrokerView{}
	}
	d.s.mu.RLock()
	defer d.s.mu.RUnlock()
	if d.s.embeddedBrokerID == "" && len(d.s.embeddedFlatIDs) == 0 {
		return EmbeddedBrokerView{
			RegErr:  d.s.embeddedBrokerRegErr,
			Pending: d.s.embeddedBrokerPending != nil,
		}
	}
	ids := make([]string, 0, len(d.s.embeddedFlatIDs)+1)
	if d.s.embeddedBrokerID != "" {
		ids = append(ids, d.s.embeddedBrokerID)
	}
	for id := range d.s.embeddedFlatIDs {
		if id != d.s.embeddedBrokerID {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return EmbeddedBrokerView{
		IDs:     ids,
		RegErr:  d.s.embeddedBrokerRegErr,
		Pending: d.s.embeddedBrokerPending != nil,
	}
}

func (d gcpDeps) WaitForEmbeddedBroker(ctx context.Context) EmbeddedBrokerView {
	if d.s == nil {
		return EmbeddedBrokerView{}
	}
	d.s.mu.RLock()
	pending := d.s.embeddedBrokerPending
	d.s.mu.RUnlock()
	if pending != nil {
		timer := time.NewTimer(embeddedBrokerWaitTimeout)
		defer timer.Stop()
		select {
		case <-pending:
		case <-timer.C:
		case <-ctx.Done():
		}
	}
	view := d.EmbeddedBrokerSnapshot()
	view.WaitTimeout = embeddedBrokerWaitTimeout
	return view
}

func (d gcpDeps) HubAgentDefaults() opsettings.AgentDefaultsSettings {
	if d.s == nil {
		return opsettings.AgentDefaultsSettings{}
	}
	return d.s.hubAgentDefaults()
}

func (d gcpDeps) MatchProjectProviderBroker(ctx context.Context, providers []store.ProjectProvider, ref string) (string, *store.RuntimeBroker, error, bool) {
	if d.s == nil {
		return "", nil, nil, false
	}
	return d.s.matchProjectProviderBroker(ctx, providers, ref)
}

func (d gcpDeps) WIRoleMembers() *wiRoleMembersCache {
	if d.s == nil {
		return nil
	}
	return &d.s.wiRoleMembersCache
}

func (d gcpDeps) HubSAMappingCache() *hubSAMappingViewCache {
	if d.s == nil {
		return nil
	}
	return &d.s.hubSAMappingCache
}

func (d gcpDeps) GCSLink() GCSLinkRuntime {
	if d.s == nil {
		return GCSLinkRuntime{}
	}
	return GCSLinkRuntime{
		BaseTransport:           d.s.gcsLinkBaseTransport,
		RateLimiter:             d.s.gcsLinkRateLimiter,
		Sem:                     d.s.gcsLinkSem,
		SourceFactory:           d.s.gcsLinkSourceFactory,
		RequestDeadlineOverride: d.s.gcsLinkRequestDeadlineOverride,
		EndpointOverride:        d.s.gcsLinkEndpointOverride,
	}
}

func (d gcpDeps) CanUserReadMessage(ctx context.Context, user Identity, msg *store.Message) bool {
	if d.s == nil || d.s.store == nil || user == nil || msg == nil {
		return false
	}
	return d.s.canUserReadMessage(ctx, user, msg)
}

func (d gcpDeps) SetUntrustedContentHeaders(w http.ResponseWriter) {
	if w == nil {
		return
	}
	setUntrustedContentHeaders(w.Header(), untrustedContentSandboxCSP)
}

func (d gcpDeps) AgentCloudRunNativelyAssigned(ctx context.Context, agent *store.Agent) (bool, error) {
	if d.s == nil || d.s.store == nil {
		return false, errGCPServiceUnavailable
	}
	return d.s.agentCloudRunNativelyAssigned(ctx, agent)
}

func (d gcpDeps) AdmissibleGCPServiceAccount(ctx context.Context, gcpID *store.GCPIdentityConfig, agentProjectID, agentBrokerID string) (*store.GCPServiceAccount, error) {
	if d.s == nil || d.s.store == nil {
		return nil, errGCPServiceUnavailable
	}
	return d.s.admissibleGCPServiceAccount(ctx, gcpID, agentProjectID, agentBrokerID)
}

func (d gcpDeps) AuthorizeGCSLinkServiceAccountUse(ctx context.Context, sender *store.Agent, sa *store.GCPServiceAccount) bool {
	if d.s == nil {
		return false
	}
	return d.s.authorizeGCSLinkServiceAccountUse(ctx, sender, sa)
}

func (s *Server) gcpSvc() gcpService {
	return newGCPService(gcpDeps{s: s})
}

// --- Thin *Server forwarders to (*gcpService) ---

func (s *Server) handleAdminGCPQuota(w http.ResponseWriter, r *http.Request) {
	svc := s.gcpSvc()
	svc.handleAdminGCPQuota(w, r)
}

// gcp_sa_reserved.go forwarders (staying callers: server.go, sa_assign_gate.go,
// lifecycle_hook_fire_authority.go, handlers_lifecycle_hooks.go, project_clone.go)

func (s *Server) ScanReservedGCPServiceAccounts(ctx context.Context) (int, error) {
	svc := s.gcpSvc()
	return svc.ScanReservedGCPServiceAccounts(ctx)
}

func (s *Server) gcpServiceAccountRefusal(ctx context.Context, sa *store.GCPServiceAccount) (code, msg string, refused bool, err error) {
	svc := s.gcpSvc()
	return svc.gcpServiceAccountRefusal(ctx, sa)
}

func (s *Server) refuseReservedHookExecutionIdentity(w http.ResponseWriter, ctx context.Context, executionIdentity string) bool {
	svc := s.gcpSvc()
	return svc.refuseReservedHookExecutionIdentity(w, ctx, executionIdentity)
}

func (s *Server) brokerHostServiceAccountEmailSet(ctx context.Context) (map[string]struct{}, error) {
	svc := s.gcpSvc()
	return svc.brokerHostServiceAccountEmailSet(ctx)
}

func (s *Server) isHubOwnServiceAccountEmail(email string) bool {
	svc := s.gcpSvc()
	return svc.isHubOwnServiceAccountEmail(email)
}

// gcp_sa_resolve.go forwarder (staying callers: handlers_agents_core.go, reincarnate_patch.go)

func (s *Server) resolveGCPServiceAccountRef(ctx context.Context, projectID, ref string) (*store.GCPServiceAccount, error) {
	svc := s.gcpSvc()
	return svc.resolveGCPServiceAccountRef(ctx, projectID, ref)
}

// gcp_sa_mapping_warnings.go forwarders (staying callers:
// project_settings_profile_warnings.go, project_settings_unlimited.go)

func (s *Server) brokerKubernetesProfileMappings(brokers []*store.RuntimeBroker) []kubernetesProfileMappings {
	svc := s.gcpSvc()
	return svc.brokerKubernetesProfileMappings(brokers)
}

func (s *Server) projectProviderBrokers(ctx context.Context, projectID string) (brokers []*store.RuntimeBroker, complete bool) {
	svc := s.gcpSvc()
	return svc.projectProviderBrokers(ctx, projectID)
}

// default_gcp_identity.go forwarders (staying callers: flat_runtime_brokers.go,
// handlers_agents_core.go, server.go)

func (s *Server) projectProfileDefaultSA(ctx context.Context, runtimeBrokerID string, project *store.Project, requestProfile string) (profile, saID string) {
	svc := s.gcpSvc()
	return svc.projectProfileDefaultSA(ctx, runtimeBrokerID, project, requestProfile)
}

func (s *Server) resolveDefaultSAAssignmentCore(ctx context.Context, r *http.Request, projectID, saID, surface string, tier defaultTier) (*store.GCPIdentityConfig, error) {
	svc := s.gcpSvc()
	return svc.resolveDefaultSAAssignmentCore(ctx, r, projectID, saID, surface, tier)
}

func (s *Server) resolveDefaultSAAssignment(ctx context.Context, w http.ResponseWriter, r *http.Request, projectID, saID, surface string, tier defaultTier) (*store.GCPIdentityConfig, bool) {
	svc := s.gcpSvc()
	return svc.resolveDefaultSAAssignment(ctx, w, r, projectID, saID, surface, tier)
}

func (s *Server) hubDefaultPassthroughAllowed(ctx context.Context, runtimeBrokerID, projectID, agentName, profileName string) (bool, string) {
	svc := s.gcpSvc()
	return svc.hubDefaultPassthroughAllowed(ctx, runtimeBrokerID, projectID, agentName, profileName)
}

func (s *Server) projectDefaultPassthroughAllowed(ctx context.Context, r *http.Request, runtimeBrokerID, projectID, agentName, profileName string) (bool, string) {
	svc := s.gcpSvc()
	return svc.projectDefaultPassthroughAllowed(ctx, r, runtimeBrokerID, projectID, agentName, profileName)
}

// gcs_link.go forwarder (staying caller: server.go route)

func (s *Server) handleGCSObject(w http.ResponseWriter, r *http.Request) {
	svc := s.gcpSvc()
	svc.handleGCSObject(w, r)
}

// handlers_gcp_identity.go / handlers_gcp_identity_scoped.go forwarders
// (staying callers: server.go routes, handlers_projects_core.go,
// handlers_agent_create_helpers.go, handlers_agent_lifecycle.go,
// handlers_agent_reincarnate.go)

func (s *Server) handleProjectGCPServiceAccounts(w http.ResponseWriter, r *http.Request, projectID string) {
	svc := s.gcpSvc()
	svc.handleProjectGCPServiceAccounts(w, r, projectID)
}

func (s *Server) handleProjectGCPServiceAccountByID(w http.ResponseWriter, r *http.Request, projectID, saPath string) {
	svc := s.gcpSvc()
	svc.handleProjectGCPServiceAccountByID(w, r, projectID, saPath)
}

func (s *Server) handleAgentGCPToken(w http.ResponseWriter, r *http.Request) {
	svc := s.gcpSvc()
	svc.handleAgentGCPToken(w, r)
}

func (s *Server) handleAgentGCPIdentityToken(w http.ResponseWriter, r *http.Request) {
	svc := s.gcpSvc()
	svc.handleAgentGCPIdentityToken(w, r)
}

func (s *Server) handleGCPServiceAccounts(w http.ResponseWriter, r *http.Request) {
	svc := s.gcpSvc()
	svc.handleGCPServiceAccounts(w, r)
}

func (s *Server) handleGCPServiceAccountByID(w http.ResponseWriter, r *http.Request) {
	svc := s.gcpSvc()
	svc.handleGCPServiceAccountByID(w, r)
}

func (s *Server) handleGCPServiceAccountsMint(w http.ResponseWriter, r *http.Request) {
	svc := s.gcpSvc()
	svc.handleGCPServiceAccountsMint(w, r)
}

func (s *Server) gcpIdentityStartRefusal(ctx context.Context, w http.ResponseWriter, agent *store.Agent, action string) bool {
	svc := s.gcpSvc()
	return svc.gcpIdentityStartRefusal(ctx, w, agent, action)
}

// Temporary P2b->P2d forwarders for gcs_link.go until P2d bridges are dropped in P3.

func (s *Server) admissibleGCPServiceAccount(ctx context.Context, gcpID *store.GCPIdentityConfig, agentProjectID, agentBrokerID string) (*store.GCPServiceAccount, error) {
	svc := s.gcpSvc()
	return svc.admissibleGCPServiceAccount(ctx, gcpID, agentProjectID, agentBrokerID)
}

func (s *Server) authorizeGCSLinkServiceAccountUse(ctx context.Context, sender *store.Agent, sa *store.GCPServiceAccount) bool {
	svc := s.gcpSvc()
	return svc.authorizeGCSLinkServiceAccountUse(ctx, sender, sa)
}
