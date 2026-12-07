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

	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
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

func (d gcpDeps) IAMAdmin() gcpclient.GCPServiceAccountAdmin {
	if d.s == nil || d.s.gcpIAMAdmin == nil {
		return nil
	}
	return d.s.gcpIAMAdmin
}

func (d gcpDeps) Config() GCPConfig {
	if d.s == nil {
		return GCPConfig{}
	}
	return GCPConfig{
		GCPProjectID:         d.s.config.GCPProjectID,
		GCPMintCapGlobal:     d.s.config.GCPMintCapGlobal,
		GCPMintCapPerProject: d.s.config.GCPMintCapPerProject,
	}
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
	return gcpAuditAdapter{s: d.s}
}

func (d gcpDeps) AuditActor(ctx context.Context) GCPAuditActor {
	return gcpAuditActorFromContext(ctx)
}

func (d gcpDeps) Authorize(w http.ResponseWriter, r *http.Request, resource Resource, action Action) bool {
	if d.s == nil {
		Forbidden(w)
		return false
	}
	return d.s.authorize(w, r, resource, action)
}

func (d gcpDeps) AuthorizeGCPServiceAccount(w http.ResponseWriter, r *http.Request, sa *store.GCPServiceAccount, action Action) bool {
	if d.s == nil {
		Forbidden(w)
		return false
	}
	return d.s.authorizeGCPServiceAccount(w, r, sa, action)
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
