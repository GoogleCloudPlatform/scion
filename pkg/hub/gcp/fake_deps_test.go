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
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authz"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authz/authztest"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authzkernel"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/gcpclient"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubdeps"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtest"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtestutil"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/require"
)

// fakeDeps implements Deps for pkg/hub/gcp tests under D5=C rules:
//   - real migrated SQLite store via hubtest.New (hubtestutil.OpenMigratedTestStore);
//   - real AuthzService via authztest.RealDecider(st, logger) when a store is present;
//   - store faults via hubtest.WithStoreFault (hubstorefakes.HookStore as a named field,
//     never embedding store.Store);
//   - fail-closed defaults on unset authorization/assignment/standing hooks.
type fakeDeps struct {
	env   *hubtest.Env
	store store.Store // optional direct override for store-less unit tests (never embedded)
	authz GcpAuthz
	hubID string

	iamAdmin         gcpclient.GCPServiceAccountAdmin
	tokenGenerator   gcpclient.GCPTokenGenerator
	tokenMetrics     GCPTokenMetricsRecorder
	tokenRateLimiter *GCPTokenRateLimiter
	config           GCPConfig
	experiments      map[string]bool
	agentClaimsFn    func(ctx context.Context) (AgentClaimsView, bool)

	audit             GCPAuditSink
	saAssignmentAudit store.SAAssignmentAuditSink

	agentStandingFn            func(ctx context.Context, agentID string) error
	refuseCloudRunNativeMintFn func(ctx context.Context, w http.ResponseWriter, agent *store.Agent) bool
	onPublishProjectUpdated    func(ctx context.Context, project *store.Project)
	hubSAEmail                 string
	saAssignCheckMode          string
	saAssignChecker            store.CallerPermissionChecker
	withSAProjectAccessWarnFn  func(ctx context.Context, warnings []string, sa *store.GCPServiceAccount) []string
	evaluateSAAssignmentFn     func(ctx context.Context, r *http.Request, sa *store.GCPServiceAccount, projectID, surface string) SAAssignOutcome
	evaluatePassthroughFn      func(ctx context.Context, r *http.Request, broker *store.RuntimeBroker, projectID, surface string) (bool, string)
	embeddedBroker             EmbeddedBrokerView
	hubAgentDefaults           opsettings.AgentDefaultsSettings
	wiRoleMembers              WiRoleMembersCache
	hubSAMappingCache          HubSAMappingViewCache
	gcsLink                    GCSLinkRuntime
	canUserReadMessageFn       func(ctx context.Context, user principal.Identity, msg *store.Message) bool
	setUntrustedContentHdrsFn  func(w http.ResponseWriter)
	agentCloudRunNativelyFn    func(ctx context.Context, agent *store.Agent) (bool, error)
}

var _ Deps = (*fakeDeps)(nil)

// newTestDeps constructs a D5=C fakeDeps backed by a real migrated SQLite store
// (via hubtest.New) and a real *authz.AuthzService (via authztest.RealDecider).
func newTestDeps(t testing.TB, opts ...hubtest.Option) *fakeDeps {
	t.Helper()
	env := hubtest.New(t, opts...)
	var az GcpAuthz
	if env.Store != nil {
		seedGCPTestRoles(t, env.Store)
		az = authztest.RealDecider(env.Store, slog.Default())
	}
	return &fakeDeps{
		env:         env,
		authz:       az,
		hubID:       "hub-instance-1",
		experiments: map[string]bool{},
	}
}

// newUnitDeps constructs a store-less fakeDeps for unit tests that run under
// both default and -tags no_sqlite builds without a database.
func newUnitDeps() *fakeDeps {
	return &fakeDeps{
		hubID:       "hub-instance-1",
		experiments: map[string]bool{},
	}
}

func (d *fakeDeps) Store() store.Store {
	if d == nil {
		return nil
	}
	if d.env != nil && d.env.Store != nil {
		return d.env.Store
	}
	return d.store
}

func (d *fakeDeps) Authz() GcpAuthz {
	if d == nil {
		return nil
	}
	return d.authz
}

func (d *fakeDeps) Callers() hubdeps.Callers {
	if d != nil && d.env != nil && d.env.Callers != nil {
		return d.env.Callers
	}
	return &hubtest.FakeCallers{}
}

// nativeIdentityClassifier satisfies hubdeps.IdentityClassifier without adding
// any hub-only concrete identity arms; authz.ClassifyPrincipal/ClassifyCredential
// use their native principal-owned and authz-owned arms (*AuthenticatedUser,
// *ScopedUserIdentity, etc.) and fail closed on unrecognized types.
type nativeIdentityClassifier struct{}

var _ hubdeps.IdentityClassifier = nativeIdentityClassifier{}

func (nativeIdentityClassifier) Contexts(principal.Identity) (authzkernel.PrincipalContext, principal.CredentialContext, bool) {
	return authzkernel.PrincipalContext{}, principal.CredentialContext{}, false
}
func (nativeIdentityClassifier) LegacyPreSplitAgentJWT(principal.AgentIdentity) bool { return false }
func (nativeIdentityClassifier) EffectSource(principal.Identity) (hubdeps.EffectSourceKind, string) {
	return hubdeps.EffectSourceNone, ""
}

func (d *fakeDeps) Classifier() hubdeps.IdentityClassifier {
	return nativeIdentityClassifier{}
}

func (d *fakeDeps) HubID() string {
	if d == nil {
		return ""
	}
	return d.hubID
}

func (d *fakeDeps) IAMAdmin() gcpclient.GCPServiceAccountAdmin {
	if d == nil {
		return nil
	}
	return d.iamAdmin
}

func (d *fakeDeps) TokenGenerator() gcpclient.GCPTokenGenerator {
	if d == nil {
		return nil
	}
	return d.tokenGenerator
}

func (d *fakeDeps) TokenMetrics() GCPTokenMetricsRecorder {
	if d == nil {
		return nil
	}
	return d.tokenMetrics
}

func (d *fakeDeps) TokenRateLimiter() *GCPTokenRateLimiter {
	if d == nil {
		return nil
	}
	return d.tokenRateLimiter
}

func (d *fakeDeps) Config() GCPConfig {
	if d == nil {
		return GCPConfig{}
	}
	cfg := d.config
	if cfg.HubID == "" {
		cfg.HubID = d.hubID
	}
	return cfg
}

func (d *fakeDeps) ExperimentEnabled(name string) bool {
	if d == nil || d.experiments == nil {
		return false
	}
	return d.experiments[name]
}

func (d *fakeDeps) AgentClaims(ctx context.Context) (AgentClaimsView, bool) {
	if d != nil && d.agentClaimsFn != nil {
		return d.agentClaimsFn(ctx)
	}
	if id := d.Callers().Identity(ctx); id != nil {
		if ag, ok := id.(principal.AgentIdentity); ok {
			return AgentClaimsView{Subject: ag.ID(), Scopes: ag.Scopes()}, true
		}
	}
	return AgentClaimsView{}, false
}

func (d *fakeDeps) Audit() GCPAuditSink {
	if d == nil {
		return nil
	}
	return d.audit
}

func (d *fakeDeps) AuditActor(ctx context.Context) GCPAuditActor {
	if d == nil {
		return GCPAuditActor{}
	}
	id := d.Callers().Identity(ctx)
	if principal.IsNilIdentity(id) {
		return GCPAuditActor{}
	}
	switch id.(type) {
	case principal.UserIdentity:
		return GCPAuditActor{PrincipalKind: "user", PrincipalID: id.ID()}
	case principal.AgentIdentity:
		return GCPAuditActor{PrincipalKind: "agent", PrincipalID: id.ID()}
	case principal.BrokerIdentity:
		return GCPAuditActor{PrincipalKind: "broker", PrincipalID: id.ID()}
	default:
		return GCPAuditActor{PrincipalKind: id.Type(), PrincipalID: id.ID()}
	}
}

func (d *fakeDeps) SAAssignmentAudit() store.SAAssignmentAuditSink {
	if d == nil {
		return nil
	}
	return d.saAssignmentAudit
}

func (d *fakeDeps) Authorize(w http.ResponseWriter, r *http.Request, resource authzkernel.Resource, action authzkernel.Action) bool {
	if d == nil || d.authz == nil {
		apierr.Forbidden(w)
		return false
	}
	identity := d.Callers().Identity(r.Context())
	if principal.IsNilIdentity(identity) {
		apierr.Unauthorized(w)
		return false
	}
	decision := d.authz.CheckAccess(r.Context(), identity, resource, action)
	if !decision.Allowed {
		apierr.Forbidden(w)
		return false
	}
	return true
}

func (d *fakeDeps) AuthorizeWithEvidence(w http.ResponseWriter, r *http.Request, resource authzkernel.Resource, action authzkernel.Action, evidence authz.TargetScopeEvidence) bool {
	if d == nil || d.authz == nil {
		apierr.Forbidden(w)
		return false
	}
	identity := d.Callers().Identity(r.Context())
	if principal.IsNilIdentity(identity) {
		apierr.Unauthorized(w)
		return false
	}
	decision := d.authz.CheckAccessWithEvidence(r.Context(), identity, resource, action, evidence)
	if !decision.Allowed {
		apierr.Forbidden(w)
		return false
	}
	return true
}

func (d *fakeDeps) AgentStanding(ctx context.Context, agentID string) error {
	if d != nil && d.agentStandingFn != nil {
		return d.agentStandingFn(ctx, agentID)
	}
	return ErrGCPServiceUnavailable
}

func (d *fakeDeps) AgentStandingForbidden(ctx context.Context, w http.ResponseWriter, agentID string) bool {
	if err := d.AgentStanding(ctx, agentID); err != nil {
		apierr.Forbidden(w)
		return true
	}
	return false
}

func (d *fakeDeps) StandingReason(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func (d *fakeDeps) RefuseCloudRunNativeMint(ctx context.Context, w http.ResponseWriter, agent *store.Agent) bool {
	if d != nil && d.refuseCloudRunNativeMintFn != nil {
		return d.refuseCloudRunNativeMintFn(ctx, w, agent)
	}
	return false
}

func (d *fakeDeps) ReadableAgentRows(ctx context.Context, identity principal.Identity, items []store.Agent) ([]store.Agent, error) {
	if d == nil || d.authz == nil {
		return nil, ErrGCPServiceUnavailable
	}
	// Match production (*Server).readableAgentRows / agentListAppliesReadRule:
	// agent callers keep their documented sibling-listing behaviour and receive
	// items unfiltered, so callers that must not disclose agent names to agents
	// (e.g. GcpServiceAccountImpact) must enforce their own isUser guard.
	if id := d.Callers().Identity(ctx); !principal.IsNilIdentity(id) {
		if _, isAgent := id.(principal.AgentIdentity); isAgent {
			return items, nil
		}
	}
	if _, isAgent := identity.(principal.AgentIdentity); isAgent {
		return items, nil
	}
	out := make([]store.Agent, 0, len(items))
	for i := range items {
		if d.authz.CheckAccess(ctx, identity, authz.AgentResource(&items[i]), authzkernel.ActionRead).Allowed {
			out = append(out, items[i])
		}
	}
	return out, nil
}

func (d *fakeDeps) PublishProjectUpdated(ctx context.Context, project *store.Project) {
	if d != nil && d.onPublishProjectUpdated != nil {
		d.onPublishProjectUpdated(ctx, project)
	}
}

func (d *fakeDeps) InvalidateActAsCache(saEmail string) {
	if d == nil {
		return
	}
	d.wiRoleMembers.Invalidate(saEmail)
	if c, ok := d.saAssignChecker.(*gcpclient.CachedCallerPermissionChecker); ok && c != nil {
		c.InvalidateForSA(saEmail)
	}
}

func (d *fakeDeps) HubSAEmail() string {
	if d == nil {
		return ""
	}
	if d.hubSAEmail != "" {
		return d.hubSAEmail
	}
	if d.tokenGenerator != nil {
		return d.tokenGenerator.ServiceAccountEmail()
	}
	return ""
}

func (d *fakeDeps) SAAssignCheckMode() string {
	if d == nil {
		return ""
	}
	return d.saAssignCheckMode
}

func (d *fakeDeps) SAAssignChecker() store.CallerPermissionChecker {
	if d == nil {
		return nil
	}
	return d.saAssignChecker
}

func (d *fakeDeps) WithSAProjectAccessWarning(ctx context.Context, warnings []string, sa *store.GCPServiceAccount) []string {
	if d != nil && d.withSAProjectAccessWarnFn != nil {
		return d.withSAProjectAccessWarnFn(ctx, warnings, sa)
	}
	return warnings
}

func (d *fakeDeps) EvaluateSAAssignment(ctx context.Context, r *http.Request, sa *store.GCPServiceAccount, projectID, surface string) SAAssignOutcome {
	if d != nil && d.evaluateSAAssignmentFn != nil {
		return d.evaluateSAAssignmentFn(ctx, r, sa, projectID, surface)
	}
	return SAAssignOutcome{
		Allowed:    false,
		StatusCode: http.StatusForbidden,
		Code:       ErrCodeIdentityAssignDenied,
		Message:    "Insufficient permissions",
	}
}

func (d *fakeDeps) EvaluatePassthroughIdentity(ctx context.Context, r *http.Request, broker *store.RuntimeBroker, projectID, surface string) (bool, string) {
	if d != nil && d.evaluatePassthroughFn != nil {
		return d.evaluatePassthroughFn(ctx, r, broker, projectID, surface)
	}
	return false, ErrGCPServiceUnavailable.Error()
}

func (d *fakeDeps) EmbeddedBrokerSnapshot() EmbeddedBrokerView {
	if d == nil {
		return EmbeddedBrokerView{}
	}
	return d.embeddedBroker
}

func (d *fakeDeps) WaitForEmbeddedBroker(context.Context) EmbeddedBrokerView {
	if d == nil {
		return EmbeddedBrokerView{}
	}
	return d.embeddedBroker
}

func (d *fakeDeps) HubAgentDefaults() opsettings.AgentDefaultsSettings {
	if d == nil {
		return opsettings.AgentDefaultsSettings{}
	}
	return d.hubAgentDefaults
}

func (d *fakeDeps) MatchProjectProviderBroker(ctx context.Context, providers []store.ProjectProvider, ref string) (string, *store.RuntimeBroker, error, bool) {
	st := d.Store()
	if st == nil {
		return "", nil, nil, false
	}
	for _, p := range providers {
		if p.BrokerID == ref {
			b, err := st.GetRuntimeBroker(ctx, p.BrokerID)
			return p.BrokerID, b, err, true
		}
	}
	var slugMatchedID string
	var slugMatched *store.RuntimeBroker
	for _, p := range providers {
		b, err := st.GetRuntimeBroker(ctx, p.BrokerID)
		if err != nil || b == nil {
			continue
		}
		if strings.EqualFold(b.Name, ref) {
			return b.ID, b, nil, true
		}
		if slugMatchedID == "" && b.Slug != "" && strings.EqualFold(b.Slug, ref) {
			slugMatchedID, slugMatched = b.ID, b
		}
	}
	if slugMatchedID != "" {
		return slugMatchedID, slugMatched, nil, true
	}
	return "", nil, nil, false
}

func (d *fakeDeps) WIRoleMembers() *WiRoleMembersCache {
	if d == nil {
		return nil
	}
	return &d.wiRoleMembers
}

func (d *fakeDeps) HubSAMappingCache() *HubSAMappingViewCache {
	if d == nil {
		return nil
	}
	return &d.hubSAMappingCache
}

func (d *fakeDeps) GCSLink() GCSLinkRuntime {
	if d == nil {
		return GCSLinkRuntime{}
	}
	return d.gcsLink
}

func (d *fakeDeps) CanUserReadMessage(ctx context.Context, user principal.Identity, msg *store.Message) bool {
	if d != nil && d.canUserReadMessageFn != nil {
		return d.canUserReadMessageFn(ctx, user, msg)
	}
	return false
}

func (d *fakeDeps) SetUntrustedContentHeaders(w http.ResponseWriter) {
	if d != nil && d.setUntrustedContentHdrsFn != nil {
		d.setUntrustedContentHdrsFn(w)
	}
}

func (d *fakeDeps) AgentCloudRunNativelyAssigned(ctx context.Context, agent *store.Agent) (bool, error) {
	if d != nil && d.agentCloudRunNativelyFn != nil {
		return d.agentCloudRunNativelyFn(ctx, agent)
	}
	return false, nil
}

// --- HTTP dispatch & fixture helpers ---

// newGCPTestHandler dispatches the GCP service account HTTP routes directly
// to svc, matching pkg/hub/server.go and pkg/hub/handlers_projects_core.go.
func newGCPTestHandler(svc *Service) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		switch {
		case p == "/api/v1/gcp-service-accounts/mint":
			svc.HandleGCPServiceAccountsMint(w, r)
		case p == "/api/v1/gcp-service-accounts":
			svc.HandleGCPServiceAccounts(w, r)
		case strings.HasPrefix(p, "/api/v1/gcp-service-accounts/"):
			svc.HandleGCPServiceAccountByID(w, r)
		case strings.HasPrefix(p, "/api/v1/projects/"):
			rest := strings.TrimPrefix(p, "/api/v1/projects/")
			idx := strings.Index(rest, "/")
			if idx < 0 {
				http.NotFound(w, r)
				return
			}
			projectID := rest[:idx]
			sub := rest[idx+1:]
			switch {
			case sub == "gcp-service-accounts":
				svc.HandleProjectGCPServiceAccounts(w, r, projectID)
			case strings.HasPrefix(sub, "gcp-service-accounts/"):
				saPath := strings.TrimPrefix(sub, "gcp-service-accounts/")
				svc.HandleProjectGCPServiceAccountByID(w, r, projectID, saPath)
			default:
				http.NotFound(w, r)
			}
		default:
			http.NotFound(w, r)
		}
	})
}

func doGCPRequest(t testing.TB, deps *fakeDeps, svc *Service, as principal.Identity, method, target string, body any) *httptest.ResponseRecorder {
	t.Helper()
	req := deps.env.Request(method, target, body, as)
	return hubtest.Serve(t, newGCPTestHandler(svc), req)
}

func userIdentityFor(u *store.User) *principal.AuthenticatedUser {
	return principal.NewAuthenticatedUser(u.ID, u.Email, u.DisplayName, u.Role, "cli")
}

// fakeAgentIdentity implements principal.AgentIdentity for tests that exercise
// agent-caller branches (e.g. AuthorizeAssignStatus, GcpServiceAccountImpact).
type fakeAgentIdentity struct {
	id           string
	projectID    string
	scopes       []principal.AgentTokenScope
	ancestry     []string
	originUserID string
	tokenID      string
}

var _ principal.AgentIdentity = (*fakeAgentIdentity)(nil)

func (a *fakeAgentIdentity) ID() string                          { return a.id }
func (a *fakeAgentIdentity) Type() string                        { return "agent" }
func (a *fakeAgentIdentity) ProjectID() string                   { return a.projectID }
func (a *fakeAgentIdentity) Scopes() []principal.AgentTokenScope { return a.scopes }
func (a *fakeAgentIdentity) HasScope(scope principal.AgentTokenScope) bool {
	for _, s := range a.scopes {
		if s == scope {
			return true
		}
	}
	return false
}
func (a *fakeAgentIdentity) Ancestry() []string   { return a.ancestry }
func (a *fakeAgentIdentity) OriginUserID() string { return a.originUserID }
func (a *fakeAgentIdentity) TokenID() string      { return a.tokenID }

// fakeBrokerIdentity implements principal.BrokerIdentity for tests that
// exercise broker-caller branches.
type fakeBrokerIdentity struct {
	id string
}

var _ principal.BrokerIdentity = (*fakeBrokerIdentity)(nil)

func (b *fakeBrokerIdentity) ID() string       { return b.id }
func (b *fakeBrokerIdentity) Type() string     { return "broker" }
func (b *fakeBrokerIdentity) BrokerID() string { return b.id }

// seedGCPTestRoles seeds the built-in system and project role definitions and
// the canonical hub-members group into a freshly migrated test store.
func seedGCPTestRoles(t testing.TB, st store.Store) {
	t.Helper()
	ctx := context.Background()
	allPerms := hubtestutil.AllRegistryIDs()

	ensureRole := func(name, scopeType string, perms []string) {
		if _, err := st.GetRoleDefinitionByName(ctx, name, scopeType); err == nil {
			return
		}
		_, err := st.CreateRoleDefinition(ctx, &store.RoleDefinition{
			ID:          api.NewUUID(),
			Name:        name,
			ScopeType:   scopeType,
			Permissions: perms,
		})
		if err != nil && !errors.Is(err, store.ErrAlreadyExists) {
			require.NoError(t, err)
		}
	}
	ensureRole(store.SystemRoleSuperAdmin, store.RoleScopeSystem, allPerms)
	ensureRole(store.SystemRoleHubAdmin, store.RoleScopeSystem, allPerms)
	ensureRole(store.ProjectRoleOwner, store.RoleScopeProject, allPerms)
	ensureRole(store.ProjectRoleMember, store.RoleScopeProject, []string{
		"project.read",
		"agent.read",
		"gcp_service_account.read",
	})

	if _, err := st.GetGroupBySlug(ctx, "hub-members"); errors.Is(err, store.ErrNotFound) {
		err = st.CreateGroup(ctx, &store.Group{
			ID:        api.NewUUID(),
			Name:      "Hub Members",
			Slug:      "hub-members",
			GroupType: store.GroupTypeExplicit,
		})
		if err != nil && !errors.Is(err, store.ErrAlreadyExists) {
			require.NoError(t, err)
		}
	}
}

func ensureGCPHubMember(t testing.TB, st store.Store, userID string) {
	t.Helper()
	ctx := context.Background()
	g, err := st.GetGroupBySlug(ctx, "hub-members")
	require.NoError(t, err)
	err = st.AddGroupMember(ctx, &store.GroupMember{
		GroupID:    g.ID,
		MemberType: store.GroupMemberTypeUser,
		MemberID:   userID,
		Role:       store.GroupMemberRoleMember,
	})
	if err != nil && !errors.Is(err, store.ErrAlreadyExists) {
		require.NoError(t, err)
	}
}

// seedGCPAdminUser creates a super-admin user in st and returns both the stored
// user and its AuthenticatedUser identity.
func seedGCPAdminUser(t *testing.T, st store.Store) (*store.User, *principal.AuthenticatedUser) {
	t.Helper()
	id := hubtestutil.TID("gcp-admin-" + t.Name())
	email := "gcp-admin-" + hubtestutil.TIDSlugSafe(t.Name()) + "@test.com"
	hubtestutil.CreateTestUserWithRole(t, st, id, email, store.UserRoleAdmin, store.SystemRoleSuperAdmin)
	ensureGCPHubMember(t, st, id)
	u, err := st.GetUser(context.Background(), id)
	require.NoError(t, err)
	return u, userIdentityFor(u)
}

// seedGCPProject creates a project owned by ownerID along with its members
// group and project-owner role binding.
func seedGCPProject(t testing.TB, st store.Store, id, name, slug, ownerID string) *store.Project {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC()
	p := &store.Project{
		ID:        id,
		Name:      name,
		Slug:      slug,
		OwnerID:   ownerID,
		CreatedBy: ownerID,
		Created:   now,
		Updated:   now,
	}
	require.NoError(t, st.CreateProject(ctx, p))
	g := &store.Group{
		ID:        api.NewUUID(),
		Name:      "Project " + name + " Members",
		Slug:      "project:" + slug + ":members",
		GroupType: store.GroupTypeExplicit,
		ProjectID: p.ID,
	}
	require.NoError(t, st.CreateGroup(ctx, g))
	require.NoError(t, st.AddGroupMember(ctx, &store.GroupMember{
		GroupID:    g.ID,
		MemberType: store.GroupMemberTypeUser,
		MemberID:   ownerID,
		Role:       store.GroupMemberRoleOwner,
	}))
	ownerRD, err := st.GetRoleDefinitionByName(ctx, store.ProjectRoleOwner, store.RoleScopeProject)
	require.NoError(t, err)
	_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: ownerRD.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      ownerID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          p.ID,
		CreatedBy:        ownerID,
	})
	require.NoError(t, err)
	return p
}

// setupGCPAuthzFixture creates three users (owner, member, outsider) and a
// project owned by owner with member in the project members group.
func setupGCPAuthzFixture(t *testing.T, st store.Store) (owner, member, outsider *store.User, project *store.Project) {
	t.Helper()
	ctx := context.Background()
	owner = &store.User{
		ID:          hubtestutil.TID("user-gcp-owner"),
		Email:       "gcp-owner@test.com",
		DisplayName: "GCP Owner",
		Role:        store.UserRoleMember,
		Status:      "active",
		Created:     time.Now().UTC(),
	}
	member = &store.User{
		ID:          hubtestutil.TID("user-gcp-member"),
		Email:       "gcp-member@test.com",
		DisplayName: "GCP Member",
		Role:        store.UserRoleMember,
		Status:      "active",
		Created:     time.Now().UTC(),
	}
	outsider = &store.User{
		ID:          hubtestutil.TID("user-gcp-outsider"),
		Email:       "gcp-outsider@test.com",
		DisplayName: "GCP Outsider",
		Role:        store.UserRoleMember,
		Status:      "active",
		Created:     time.Now().UTC(),
	}
	for _, u := range []*store.User{owner, member, outsider} {
		require.NoError(t, st.CreateUser(ctx, u))
		ensureGCPHubMember(t, st, u.ID)
	}
	project = seedGCPProject(t, st, hubtestutil.TID("project-gcp-authz"), "GCP Authz Project", "gcp-authz-project", owner.ID)
	hubtestutil.AddProjectMemberWithRole(t, st, project, member.ID, store.GroupMemberRoleMember)
	return owner, member, outsider, project
}

// --- Shared test doubles ---

type mockIAMPolicyCall struct {
	SAEmail string
	Member  string
	Role    string
}

type mockAddRoleMembersCall struct {
	SAEmail string
	Role    string
	Members []string
}

type mockRoleMembersCall struct {
	SAEmail string
	Role    string
}

// mockGCPServiceAccountAdmin implements gcpclient.GCPServiceAccountAdmin for
// pkg/hub/gcp tests.
type mockGCPServiceAccountAdmin struct {
	createErr        error
	policyErr        error
	deleteErr        error
	createdSAs       []string
	deletedSAs       []string
	lastEmail        string
	lastProject      string
	iamPolicies      []mockIAMPolicyCall
	addMembersCalls  []mockAddRoleMembersCall
	addMembersErr    func(call int, members []string) error
	roleMembers      map[string][]string
	roleMembersCalls []mockRoleMembersCall
	roleMembersErr   func(call int, saEmail, role string) error
}

var _ gcpclient.GCPServiceAccountAdmin = (*mockGCPServiceAccountAdmin)(nil)

func (m *mockGCPServiceAccountAdmin) CreateServiceAccount(_ context.Context, projectID, accountID, _, _ string) (string, string, error) {
	if m.createErr != nil {
		return "", "", m.createErr
	}
	m.createdSAs = append(m.createdSAs, accountID)
	email := fmt.Sprintf("%s@%s.iam.gserviceaccount.com", accountID, projectID)
	m.lastEmail = email
	m.lastProject = projectID
	return email, "123456789012345678901", nil
}

func (m *mockGCPServiceAccountAdmin) DeleteServiceAccount(_ context.Context, email string) error {
	m.deletedSAs = append(m.deletedSAs, email)
	return m.deleteErr
}

func (m *mockGCPServiceAccountAdmin) SetIAMPolicy(_ context.Context, saEmail, member, role string) error {
	if m.policyErr != nil {
		return m.policyErr
	}
	m.iamPolicies = append(m.iamPolicies, mockIAMPolicyCall{SAEmail: saEmail, Member: member, Role: role})
	return nil
}

func (m *mockGCPServiceAccountAdmin) AddRoleMembers(_ context.Context, saEmail, role string, members []string) error {
	cp := append([]string(nil), members...)
	m.addMembersCalls = append(m.addMembersCalls, mockAddRoleMembersCall{SAEmail: saEmail, Role: role, Members: cp})
	if m.addMembersErr != nil {
		if err := m.addMembersErr(len(m.addMembersCalls), cp); err != nil {
			return err
		}
	}
	key := strings.ToLower(saEmail) + "\x00" + role
	if m.roleMembers == nil {
		m.roleMembers = map[string][]string{}
	}
	existing := map[string]bool{}
	for _, mb := range m.roleMembers[key] {
		existing[mb] = true
	}
	for _, mb := range members {
		if !existing[mb] {
			m.roleMembers[key] = append(m.roleMembers[key], mb)
			existing[mb] = true
		}
	}
	return nil
}

func (m *mockGCPServiceAccountAdmin) RoleMembers(_ context.Context, saEmail, role string) ([]string, error) {
	m.roleMembersCalls = append(m.roleMembersCalls, mockRoleMembersCall{SAEmail: saEmail, Role: role})
	if m.roleMembersErr != nil {
		if err := m.roleMembersErr(len(m.roleMembersCalls), saEmail, role); err != nil {
			return nil, err
		}
	}
	key := strings.ToLower(saEmail) + "\x00" + role
	return append([]string(nil), m.roleMembers[key]...), nil
}

func (m *mockGCPServiceAccountAdmin) setRoleMembers(saEmail, role string, members []string) {
	if m.roleMembers == nil {
		m.roleMembers = map[string][]string{}
	}
	key := strings.ToLower(saEmail) + "\x00" + role
	m.roleMembers[key] = append([]string(nil), members...)
}

type mockGCPTokenGenerator struct {
	email string
}

var _ gcpclient.GCPTokenGenerator = (*mockGCPTokenGenerator)(nil)

func (m *mockGCPTokenGenerator) GenerateAccessToken(_ context.Context, _ string, _ []string) (*gcpclient.GCPAccessToken, error) {
	return &gcpclient.GCPAccessToken{AccessToken: "mock-access-token", ExpiresIn: 3600, TokenType: "Bearer"}, nil
}

func (m *mockGCPTokenGenerator) GenerateIDToken(_ context.Context, _, _ string) (*gcpclient.GCPIDToken, error) {
	return &gcpclient.GCPIDToken{Token: "mock-id-token"}, nil
}

func (m *mockGCPTokenGenerator) VerifyImpersonation(_ context.Context, _ string) error { return nil }
func (m *mockGCPTokenGenerator) ServiceAccountEmail() string                           { return m.email }

type mockGCPTokenGeneratorVerifyFail struct {
	email     string
	verifyErr error
}

var _ gcpclient.GCPTokenGenerator = (*mockGCPTokenGeneratorVerifyFail)(nil)

func (m *mockGCPTokenGeneratorVerifyFail) GenerateAccessToken(_ context.Context, _ string, _ []string) (*gcpclient.GCPAccessToken, error) {
	return &gcpclient.GCPAccessToken{AccessToken: "mock-access-token", ExpiresIn: 3600, TokenType: "Bearer"}, nil
}

func (m *mockGCPTokenGeneratorVerifyFail) GenerateIDToken(_ context.Context, _, _ string) (*gcpclient.GCPIDToken, error) {
	return &gcpclient.GCPIDToken{Token: "mock-id-token"}, nil
}

func (m *mockGCPTokenGeneratorVerifyFail) VerifyImpersonation(_ context.Context, _ string) error {
	return m.verifyErr
}

func (m *mockGCPTokenGeneratorVerifyFail) ServiceAccountEmail() string { return m.email }

// recordingGCPAuditSink records GCP audit events for test assertions.
type recordingGCPAuditSink struct {
	mu          sync.Mutex
	tokenEvents []*GCPTokenEvent
	gcsEvents   []*GCSLinkFetchEvent
	saEvents    []*GCPServiceAccountAuditEvent
}

var (
	_ GCPAuditSink        = (*recordingGCPAuditSink)(nil)
	_ GCPTokenEventLogger = (*recordingGCPAuditSink)(nil)
)

func (l *recordingGCPAuditSink) LogGCPTokenEvent(_ context.Context, e *GCPTokenEvent) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.tokenEvents = append(l.tokenEvents, e)
	return nil
}

func (l *recordingGCPAuditSink) LogGCSLinkFetchEvent(_ context.Context, e *GCSLinkFetchEvent) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.gcsEvents = append(l.gcsEvents, e)
	return nil
}

func (l *recordingGCPAuditSink) LogGCPServiceAccountEvent(_ context.Context, e *GCPServiceAccountAuditEvent) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.saEvents = append(l.saEvents, e)
	return nil
}

func (l *recordingGCPAuditSink) saOfType(t GCPServiceAccountAuditEventType) []*GCPServiceAccountAuditEvent {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []*GCPServiceAccountAuditEvent
	for _, e := range l.saEvents {
		if e.EventType == t {
			out = append(out, e)
		}
	}
	return out
}

// --- Shared broker/SA fixture helpers ---

const (
	mappedGSA   = "mapped@p.iam.gserviceaccount.com"
	unmappedGSA = "unmapped@p.iam.gserviceaccount.com"
	flatSAPath  = "/api/v1/gcp-service-accounts/"
)

func addProviderBroker(t testing.TB, s store.Store, projectID, name string, profiles ...store.BrokerProfile) *store.RuntimeBroker {
	t.Helper()
	ctx := context.Background()
	b := &store.RuntimeBroker{
		ID:       hubtestutil.TID("map-broker-" + name + t.Name()),
		Name:     name,
		Slug:     "map-broker-" + name + "-" + hubtestutil.TIDSlugSafe(t.Name()),
		Endpoint: "http://localhost:9800",
		Status:   store.BrokerStatusOnline,
	}
	if len(profiles) > 0 && profiles[0].Type != "" {
		b.RuntimeTarget = &api.RuntimeTargetDescriptor{ID: "rt-" + name, Type: profiles[0].Type, DisplayName: name}
	}
	require.NoError(t, s.CreateRuntimeBroker(ctx, b))
	require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID: projectID, BrokerID: b.ID, BrokerName: b.Name, Status: b.Status,
	}))
	return b
}

func k8sProfile(name string, reported bool, gsas ...string) store.BrokerProfile {
	p := store.BrokerProfile{Name: name, Type: "kubernetes", Available: true, MappingsReported: reported}
	for _, g := range gsas {
		p.ServiceAccountMappings = append(p.ServiceAccountMappings, store.BrokerProfileSAMapping{GSA: g})
	}
	return p
}

func authoritativeProfile(name string, gsas ...string) store.BrokerProfile {
	p := k8sProfile(name, true, gsas...)
	p.MappingsComplete = true
	p.MappingsReportVersion = api.BrokerSAReportVersion
	at := time.Now().Add(-time.Minute)
	p.MappingsReportedAt = &at
	return p
}

func mappingTestSA(t testing.TB, s store.Store, projectID, email string) *store.GCPServiceAccount {
	t.Helper()
	sa := &store.GCPServiceAccount{
		ID:        hubtestutil.TID("map-sa-" + email + t.Name()),
		Scope:     store.ScopeProject,
		ScopeID:   projectID,
		Email:     email,
		ProjectID: "p",
		Verified:  true,
		CreatedAt: time.Now(),
	}
	require.NoError(t, s.CreateGCPServiceAccount(context.Background(), sa))
	return sa
}

func mkSA(t testing.TB, s store.Store, idName, email, scope, scopeID, createdBy string) *store.GCPServiceAccount {
	t.Helper()
	sa := &store.GCPServiceAccount{
		ID:        hubtestutil.TID(idName),
		Scope:     scope,
		ScopeID:   scopeID,
		Email:     email,
		ProjectID: "gcp-proj",
		CreatedBy: createdBy,
		CreatedAt: time.Now(),
	}
	require.NoError(t, s.CreateGCPServiceAccount(context.Background(), sa))
	return sa
}

func saExists(t testing.TB, s store.Store, id string) bool {
	t.Helper()
	_, err := s.GetGCPServiceAccount(context.Background(), id)
	if errors.Is(err, store.ErrNotFound) {
		return false
	}
	require.NoError(t, err)
	return true
}

func setWorkloadIdentityTargets(t testing.TB, s store.Store, brokerID string, caps bool, targets []store.WorkloadIdentityTarget) {
	t.Helper()
	ctx := context.Background()
	b, err := s.GetRuntimeBroker(ctx, brokerID)
	require.NoError(t, err)
	if caps {
		b.Capabilities = &store.BrokerCapabilities{WITargetsV1: true}
	} else {
		b.Capabilities = nil
	}
	b.WorkloadIdentityTargets = targets
	require.NoError(t, s.UpdateRuntimeBroker(ctx, b))
}

func statusPath(projectID, ref string) string {
	return fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts/%s/status", projectID, url.PathEscape(ref))
}

func getSAStatus(t testing.TB, deps *fakeDeps, svc *Service, as principal.Identity, projectID, ref string) GCPServiceAccountStatus {
	t.Helper()
	rec := doGCPRequest(t, deps, svc, as, http.MethodGet, statusPath(projectID, ref), nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var st GCPServiceAccountStatus
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &st))
	return st
}
