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
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/agentkeys"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/authzop"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authz"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authz/authztest"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubdeps"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtest"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stubAuthorizeDeps is a test-only authorizeServiceDeps implementation for
// unit-testing authorizeService against authztest.FakeAuthorizer and
// hubtest.FakeCallers / hubtest.FakeAttestor.
type stubAuthorizeDeps struct {
	st         store.Store
	decider    authz.Decider
	callers    hubdeps.Callers
	attestor   hubdeps.Attestor
	classifier hubdeps.IdentityClassifier
	identities hubdeps.AgentIdentities
	logger     *slog.Logger

	standingErr      error
	crossAgentDenied bool
	crossAgentReason string
	adminRefused     bool
	delegatedAdmit   bool
	cpmEnabled       bool
	cpmErr           error
	directRoles      map[string]bool
	directRolesErr   error
}

func (d *stubAuthorizeDeps) Store() store.Store                     { return d.st }
func (d *stubAuthorizeDeps) Authz() authz.Decider                   { return d.decider }
func (d *stubAuthorizeDeps) Callers() hubdeps.Callers               { return d.callers }
func (d *stubAuthorizeDeps) Attestor() hubdeps.Attestor             { return d.attestor }
func (d *stubAuthorizeDeps) Classifier() hubdeps.IdentityClassifier { return d.classifier }
func (d *stubAuthorizeDeps) Identities() hubdeps.AgentIdentities    { return d.identities }
func (d *stubAuthorizeDeps) Logger() *slog.Logger                   { return d.logger }

func (d *stubAuthorizeDeps) AgentStanding(context.Context, string) error { return d.standingErr }
func (d *stubAuthorizeDeps) StandingReason(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
func (d *stubAuthorizeDeps) InstallationAgentCrossAgentDenied(context.Context, Identity, *store.Agent) (bool, bool, string) {
	return d.crossAgentDenied, false, d.crossAgentReason
}
func (d *stubAuthorizeDeps) TestAdminRouteRefused(context.Context, string) bool {
	return d.adminRefused
}
func (d *stubAuthorizeDeps) WriteSessionOnlyDenial(w http.ResponseWriter, code, msg string, reason authzop.SessionOnlyReason) {
	writeSessionOnlyDenial(w, code, msg, reason)
}
func (d *stubAuthorizeDeps) DelegatedRequestAdmittedFor(context.Context, authzop.OperationID, *store.Agent) bool {
	return d.delegatedAdmit
}
func (d *stubAuthorizeDeps) ClampBindingsForUser(_ context.Context, _ store.Store, _ string, bindings []*store.RoleBinding) ([]*store.RoleBinding, error) {
	return bindings, nil
}
func (d *stubAuthorizeDeps) CrossProjectMessagingAuthoritative(context.Context) (bool, int64, error) {
	return d.cpmEnabled, 1, d.cpmErr
}
func (d *stubAuthorizeDeps) ActiveDirectProjectRoles(context.Context, string, string) (map[string]bool, error) {
	return d.directRoles, d.directRolesErr
}

func TestAuthorizeDeps_LiveAdapterAndZeroAllocs(t *testing.T) {
	srv := &Server{}
	deps := authorizeDeps{s: srv}

	// Nil server and unset fields must return untyped nil interfaces (never typed nil).
	assert.Nil(t, authorizeDeps{s: nil}.Store())
	assert.Nil(t, authorizeDeps{s: nil}.Authz())
	assert.Nil(t, deps.Store())
	assert.Nil(t, deps.Authz())

	// Live call-through: mutating srv.authzService after constructing deps is
	// observed immediately (no snapshotting).
	svc1 := NewAuthzService(nil, nil)
	srv.authzService = svc1
	assert.Same(t, svc1, deps.Authz())

	svc2 := NewAuthzService(nil, nil)
	srv.authzService = svc2
	assert.Same(t, svc2, deps.Authz())

	// F4: zero allocations on authorizeDeps forwarders.
	var (
		gotStore store.Store
		gotAuthz authz.Decider
		gotCal   hubdeps.Callers
		gotAtt   hubdeps.Attestor
		gotCls   hubdeps.IdentityClassifier
		gotIDs   hubdeps.AgentIdentities
		gotLog   *slog.Logger
	)
	allocs := testing.AllocsPerRun(100, func() {
		gotStore = deps.Store()
		gotAuthz = deps.Authz()
		gotCal = deps.Callers()
		gotAtt = deps.Attestor()
		gotCls = deps.Classifier()
		gotIDs = deps.Identities()
		gotLog = deps.Logger()
	})
	assert.Equal(t, float64(0), allocs, "authorizeDeps forwarders must be zero-alloc")
	_ = gotStore
	_ = gotAuthz
	_ = gotCal
	_ = gotAtt
	_ = gotCls
	_ = gotIDs
	_ = gotLog
}

func TestAuthorizeService_NilDepsFailClosed(t *testing.T) {
	ctx := context.Background()
	user := NewAuthenticatedUser("u-1", "u1@example.com", "User 1", "member", "web")
	agent := &store.Agent{ID: "a-1", ProjectID: "p-1", MessageMode: store.MessageModeProject}
	res := Resource{Type: "agent", ID: "a-1"}
	broker := &brokerIdentityImpl{brokerID: "b-1"}
	tmpl := &store.Template{ID: "t-1", Scope: store.TemplateScopeUser}
	agentIdent := &agentIdentityWrapper{AgentTokenClaims: &AgentTokenClaims{
		Claims:    jwt.Claims{Subject: "a-1"},
		ProjectID: "p-1",
		Scopes:    []AgentTokenScope{ScopeAgentCreate, ScopeAgentLifecycle, ScopeAgentSetMessageMode},
	}}

	// Positive control: a properly configured authorizeService allows these paths.
	env := hubtest.New(t, hubtest.WithStore(nil))
	allowReq := env.Request(http.MethodGet, "/api/v1/agents/a-1", nil, user)
	ctrlSvc := newAuthorizeService(&stubAuthorizeDeps{
		decider:    authztest.NewFakeAuthorizer(authztest.WithAllow(authztest.Any())),
		callers:    env.Callers,
		attestor:   env.Attestor,
		classifier: baseDeps{},
		identities: baseDeps{},
	})
	wCtrl := httptest.NewRecorder()
	require.True(t, ctrlSvc.Authorize(wCtrl, allowReq, res, ActionRead), "positive control must pass")
	require.True(t, ctrlSvc.ScheduledTargetReadable(ctx, user, agent), "positive control must pass")
	require.True(t, ctrlSvc.AgentCreateDecision(ctx, user, "p-1").Allowed, "positive control must pass")
	require.Nil(t, ctrlSvc.AuthorizeAgentTargetAction(ctx, user, agent, ActionAttach), "positive control must pass")
	require.True(t, ctrlSvc.AgentFullHistoryDecision(ctx, user, agent).Allowed, "positive control must pass")
	require.True(t, ctrlSvc.HasCatalogWideListAccess(ctx, user, "template", "template.list"), "positive control must pass")

	// Now verify both nil receiver and nil Deps fail closed on every method.
	nilDepsSvc := newAuthorizeService(nil)
	for _, tc := range []struct {
		name string
		svc  *authorizeService
	}{
		{name: "nil_receiver", svc: nil},
		{name: "nil_deps", svc: &nilDepsSvc},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			assert.False(t, tc.svc.Authorize(w, allowReq, res, ActionRead))
			assert.Equal(t, http.StatusUnauthorized, w.Code)

			w = httptest.NewRecorder()
			assert.False(t, tc.svc.AuthorizeWithEvidence(w, allowReq, res, ActionList, TargetScopeEvidence{}))
			assert.Equal(t, http.StatusUnauthorized, w.Code)

			w = httptest.NewRecorder()
			assert.False(t, tc.svc.AuthorizeRead(w, allowReq, res, "agent"))
			assert.Equal(t, http.StatusUnauthorized, w.Code)

			assert.False(t, tc.svc.ScheduledTargetReadable(ctx, user, agent))
			assert.False(t, tc.svc.BrokerMayReadCatalogResource(ctx, broker, store.TemplateScopeProject, "p-1"))
			assert.False(t, tc.svc.BrokerMayReadUserTemplateForAgent(ctx, broker, tmpl, "a-1"))
			assert.False(t, tc.svc.BrokerMayReadUserHarnessConfigForAgent(ctx, broker, &store.HarnessConfig{ID: "hc-1", Scope: store.HarnessConfigScopeUser, ScopeID: "u-1"}, "a-1"))

			createDec := tc.svc.AgentCreateDecision(ctx, user, "p-1")
			assert.False(t, createDec.Allowed)
			assert.Equal(t, "authorization service unavailable", createDec.Reason)

			targetDenial := tc.svc.AuthorizeAgentTargetAction(ctx, user, agent, ActionAttach)
			require.NotNil(t, targetDenial)
			assert.Equal(t, http.StatusForbidden, targetDenial.Status())
			assert.Equal(t, "authorization service unavailable", targetDenial.Reason())

			histDec := tc.svc.AgentFullHistoryDecision(ctx, user, agent)
			assert.False(t, histDec.Allowed)
			assert.Equal(t, "authorize service has nil deps", histDec.Reason)

			w = httptest.NewRecorder()
			gotUser, ok := tc.svc.RequireAdmin(w, allowReq)
			assert.False(t, ok)
			assert.Nil(t, gotUser)
			assert.Equal(t, http.StatusUnauthorized, w.Code)

			w = httptest.NewRecorder()
			assert.False(t, tc.svc.AuthorizeSelfScoped(w, allowReq, "inbox.read", ""))
			assert.Equal(t, http.StatusUnauthorized, w.Code)

			keysDec := tc.svc.AuthorizeAgentKeys(allowReq, agent)
			assert.False(t, keysDec.Allowed)
			assert.Equal(t, agentkeys.OutcomeKeysDenied, keysDec.Outcome)

			memRes := tc.svc.CheckEffectiveMembership(ctx, "u-1", "p-1")
			assert.False(t, memRes.IsMember)
			assert.Error(t, memRes.Err)

			msgDec := tc.svc.EvaluateAgentMessage(ctx, agentIdent, agent)
			assert.False(t, msgDec.Allowed)

			readOK, _ := tc.svc.EvaluateCrossProjectReadAccess(ctx,
				&store.Agent{ID: "a-1", ProjectID: "p-1", MessageMode: store.MessageModeHub},
				&store.Agent{ID: "a-2", ProjectID: "p-2", MessageMode: store.MessageModeProject},
			)
			assert.False(t, readOK)

			grantDec := tc.svc.AuthorizeMessageModeGrant(ctx, agentIdent, "p-1", store.MessageModeHub)
			assert.False(t, grantDec.Allowed)

			w = httptest.NewRecorder()
			assert.False(t, tc.svc.AuthorizeScheduledDispatchAgentAuthoring(w, allowReq))
			assert.Equal(t, http.StatusUnauthorized, w.Code)

			assert.False(t, tc.svc.HasCatalogWideListAccess(ctx, user, "template", "template.list"))

			scope, err := tc.svc.ResolveCatalogListScope(ctx, user, "template", "template.list", "template.read")
			require.NoError(t, err)
			assert.Equal(t, &store.CatalogAccessScope{}, scope)
		})
	}
}

// TestAuthorizeService_WithFakeAuthorizer verifies authorizeService gates
// against authztest.FakeAuthorizer. Under D5=C, every denial assertion below
// configures an explicit authztest.WithDeny rule and every subtest includes a
// positive control so no test passes vacuously.
func TestAuthorizeService_WithFakeAuthorizer(t *testing.T) {
	ctx := context.Background()
	user := NewAuthenticatedUser("u-1", "u1@example.com", "User 1", "member", "web")
	agent := &store.Agent{ID: "a-1", ProjectID: "p-1", MessageMode: store.MessageModeProject}
	res := Resource{Type: "agent", ID: "a-1"}
	env := hubtest.New(t, hubtest.WithStore(nil))
	req := env.Request(http.MethodGet, "/api/v1/agents/a-1", nil, user)

	mkSvc := func(dec authz.Decider) *authorizeService {
		svc := newAuthorizeService(&stubAuthorizeDeps{
			decider:    dec,
			callers:    env.Callers,
			attestor:   env.Attestor,
			classifier: baseDeps{},
			identities: baseDeps{},
		})
		return &svc
	}

	t.Run("authorize_allow_and_explicit_deny", func(t *testing.T) {
		svc := mkSvc(authztest.NewFakeAuthorizer(
			authztest.WithAllow(authztest.MatchResourceAction("agent", ActionRead)),
			authztest.WithDeny(authztest.MatchResourceAction("agent", ActionDelete), "explicit delete deny"),
		))
		wAllow := httptest.NewRecorder()
		assert.True(t, svc.Authorize(wAllow, req, res, ActionRead), "positive control")

		wDeny := httptest.NewRecorder()
		assert.False(t, svc.Authorize(wDeny, req, res, ActionDelete))
		assert.Equal(t, http.StatusForbidden, wDeny.Code)
	})

	t.Run("authorizeRead_allow_and_explicit_deny_404", func(t *testing.T) {
		svc := mkSvc(authztest.NewFakeAuthorizer(
			authztest.WithAllow(authztest.MatchResourceAction("template", ActionRead)),
			authztest.WithDeny(authztest.MatchResourceAction("agent", ActionRead), "explicit read deny"),
		))
		wAllow := httptest.NewRecorder()
		assert.True(t, svc.AuthorizeRead(wAllow, req, Resource{Type: "template", ID: "t-1"}, "Template"), "positive control")

		wDeny := httptest.NewRecorder()
		assert.False(t, svc.AuthorizeRead(wDeny, req, res, "Agent"))
		assert.Equal(t, http.StatusNotFound, wDeny.Code)
	})

	t.Run("authorizeWithEvidence_allow_and_explicit_deny", func(t *testing.T) {
		svc := mkSvc(authztest.NewFakeAuthorizer(
			authztest.WithAllow(authztest.MatchResourceAction("template", ActionList)),
			authztest.WithDeny(authztest.MatchResourceAction("agent", ActionList), "explicit list deny"),
		))
		wAllow := httptest.NewRecorder()
		assert.True(t, svc.AuthorizeWithEvidence(wAllow, req, Resource{Type: "template"}, ActionList, TargetScopeEvidence{}), "positive control")

		wDeny := httptest.NewRecorder()
		assert.False(t, svc.AuthorizeWithEvidence(wDeny, req, Resource{Type: "agent"}, ActionList, TargetScopeEvidence{}))
		assert.Equal(t, http.StatusForbidden, wDeny.Code)
	})

	t.Run("scheduledTargetReadable_allow_and_explicit_deny", func(t *testing.T) {
		allowSvc := mkSvc(authztest.NewFakeAuthorizer(
			authztest.WithAllow(authztest.MatchResourceAction("agent", ActionRead)),
		))
		assert.True(t, allowSvc.ScheduledTargetReadable(ctx, user, agent), "positive control")

		denySvc := mkSvc(authztest.NewFakeAuthorizer(
			authztest.WithDeny(authztest.MatchResourceAction("agent", ActionRead), "explicit target read deny"),
		))
		assert.False(t, denySvc.ScheduledTargetReadable(ctx, user, agent))
	})

	t.Run("authorizeAgentCreate_allow_and_explicit_deny", func(t *testing.T) {
		allowSvc := mkSvc(authztest.NewFakeAuthorizer(
			authztest.WithAllow(authztest.MatchPermission("agent.create")),
		))
		wAllow := httptest.NewRecorder()
		assert.True(t, allowSvc.AuthorizeAgentCreate(wAllow, req, "p-1"), "positive control")

		denySvc := mkSvc(authztest.NewFakeAuthorizer(
			authztest.WithDeny(authztest.MatchPermission("agent.create"), "explicit create deny"),
		))
		wDeny := httptest.NewRecorder()
		assert.False(t, denySvc.AuthorizeAgentCreate(wDeny, req, "p-1"))
		assert.Equal(t, http.StatusForbidden, wDeny.Code)
	})

	t.Run("authorizeAgentKeys_allow_and_explicit_deny", func(t *testing.T) {
		allowSvc := mkSvc(authztest.NewFakeAuthorizer(
			authztest.WithAllow(authztest.MatchPermission("agent.attach")),
		))
		assert.True(t, allowSvc.AuthorizeAgentKeys(req, agent).Allowed, "positive control")

		denySvc := mkSvc(authztest.NewFakeAuthorizer(
			authztest.WithDeny(authztest.MatchPermission("agent.attach"), "explicit attach deny"),
		))
		dec := denySvc.AuthorizeAgentKeys(req, agent)
		assert.False(t, dec.Allowed)
		assert.Equal(t, agentkeys.OutcomeKeysDenied, dec.Outcome)
		assert.Contains(t, dec.Reason, "explicit attach deny")
	})

	t.Run("authorizeUserToAgent_allow_and_explicit_deny", func(t *testing.T) {
		allowSvc := mkSvc(authztest.NewFakeAuthorizer(
			authztest.WithAllow(authztest.MatchResourceAction("agent", ActionMessage)),
		))
		ok, _ := allowSvc.AuthorizeUserToAgent(ctx, user, agent)
		assert.True(t, ok, "positive control")

		denySvc := mkSvc(authztest.NewFakeAuthorizer(
			authztest.WithDeny(authztest.MatchResourceAction("agent", ActionMessage), "explicit message deny"),
		))
		ok, reason := denySvc.AuthorizeUserToAgent(ctx, user, agent)
		assert.False(t, ok)
		assert.Equal(t, "agent.message permission denied: explicit message deny", reason)
	})

	t.Run("hasCatalogWideListAccess_allow_and_explicit_deny", func(t *testing.T) {
		allowSvc := mkSvc(authztest.NewFakeAuthorizer(
			authztest.WithAllow(authztest.MatchPermission("template.list")),
		))
		assert.True(t, allowSvc.HasCatalogWideListAccess(ctx, user, "template", "template.list"), "positive control")

		denySvc := mkSvc(authztest.NewFakeAuthorizer(
			authztest.WithDeny(authztest.MatchPermission("template.list"), "explicit wide list deny"),
		))
		assert.False(t, denySvc.HasCatalogWideListAccess(ctx, user, "template", "template.list"))
	})
}

// TestSelfScopedDecision_ClassifierParity proves that routing *DevUser through
// IdentityClassifier.Contexts produces byte-identical (ok, reason) decisions
// to the pre-change concrete *DevUser type switch across every identity type,
// including typed-nils.
func TestSelfScopedDecision_ClassifierParity(t *testing.T) {
	// Reference pre-change logic (concrete *DevUser switch) for direct parity comparison.
	legacySelfScopedDecision := func(identity Identity, permissionID, rowProjectID string) (bool, string) {
		switch v := identity.(type) {
		case *AuthenticatedUser:
			if v == nil {
				return false, selfScopeReasonCredential
			}
			return true, ""
		case *DevUser:
			if v == nil {
				return false, selfScopeReasonCredential
			}
			return true, ""
		case *ScopedUserIdentity:
			if v == nil {
				return false, selfScopeReasonCredential
			}
			if !v.Ceiling().Allows(permissionID) {
				return false, selfScopeReasonCeiling
			}
			boundary := v.Boundary()
			if !boundary.Valid() {
				return false, bearerReasonBoundaryInvalid
			}
			if !permissionEligibleForBoundary(permissionID, boundary.Kind) {
				return false, selfScopeReasonBoundary
			}
			if boundary.Kind == BoundaryKindProject && (rowProjectID == "" || rowProjectID != boundary.ProjectID) {
				return false, selfScopeReasonOutsideProject
			}
			return true, ""
		default:
			return false, selfScopeReasonCredential
		}
	}

	baseUser := NewAuthenticatedUser("u-1", "u1@example.com", "User 1", "member", "uat")
	hubUAT := NewScopedUserIdentity(baseUser, "", []string{"inbox:read"})
	projUAT := NewScopedUserIdentity(baseUser, "p-1", []string{"user_skill_injection:update"})

	cases := []struct {
		name         string
		id           Identity
		permissionID string
		rowProjectID string
	}{
		{name: "untyped_nil", id: nil, permissionID: "inbox.read"},
		{name: "authenticated_user", id: NewAuthenticatedUser("u-1", "u1@example.com", "U", "member", "web"), permissionID: "inbox.read"},
		{name: "authenticated_user_typed_nil", id: (*AuthenticatedUser)(nil), permissionID: "inbox.read"},
		{name: "dev_user", id: NewDevUser(DevUserConfig{}), permissionID: "inbox.read"},
		{name: "dev_user_typed_nil", id: (*DevUser)(nil), permissionID: "inbox.read"},
		{name: "scoped_uat_hub_allow", id: hubUAT, permissionID: "inbox.read"},
		{name: "scoped_uat_hub_missing_ceiling", id: hubUAT, permissionID: "inbox.write"},
		{name: "scoped_uat_project_allow", id: projUAT, permissionID: "user_skill_injection.update", rowProjectID: "p-1"},
		{name: "scoped_uat_project_outside", id: projUAT, permissionID: "user_skill_injection.update", rowProjectID: "p-2"},
		{name: "scoped_uat_typed_nil", id: (*ScopedUserIdentity)(nil), permissionID: "inbox.read"},
		{name: "agent_wrapper", id: &agentIdentityWrapper{AgentTokenClaims: &AgentTokenClaims{Claims: jwt.Claims{Subject: "a-1"}}}, permissionID: "inbox.read"},
		{name: "agent_wrapper_typed_nil", id: (*agentIdentityWrapper)(nil), permissionID: "inbox.read"},
		{name: "stored_agent", id: &storedAgentIdentity{agent: &store.Agent{ID: "a-1"}}, permissionID: "inbox.read"},
		{name: "stored_agent_typed_nil", id: (*storedAgentIdentity)(nil), permissionID: "inbox.read"},
		{name: "peer_agent", id: &peerAgentIdentity{agent: &store.Agent{ID: "a-1"}}, permissionID: "inbox.read"},
		{name: "peer_agent_typed_nil", id: (*peerAgentIdentity)(nil), permissionID: "inbox.read"},
		{name: "explain_agent", id: &explainAgentIdentity{id: "a-1"}, permissionID: "inbox.read"},
		{name: "explain_agent_typed_nil", id: (*explainAgentIdentity)(nil), permissionID: "inbox.read"},
		{name: "delegated_agent_typed_nil", id: (*DelegatedAgentIdentity)(nil), permissionID: "inbox.read"},
		{name: "federated_user", id: &FederatedUserIdentity{}, permissionID: "inbox.read"},
		{name: "federated_user_typed_nil", id: (*FederatedUserIdentity)(nil), permissionID: "inbox.read"},
		{name: "federated_agent", id: &FederatedAgentIdentity{}, permissionID: "inbox.read"},
		{name: "federated_agent_typed_nil", id: (*FederatedAgentIdentity)(nil), permissionID: "inbox.read"},
		{name: "federated_service", id: &FederatedServiceIdentity{}, permissionID: "inbox.read"},
		{name: "federated_service_typed_nil", id: (*FederatedServiceIdentity)(nil), permissionID: "inbox.read"},
		{name: "visitor", id: &VisitorIdentity{}, permissionID: "inbox.read"},
		{name: "visitor_typed_nil", id: (*VisitorIdentity)(nil), permissionID: "inbox.read"},
		{name: "broker", id: &brokerIdentityImpl{brokerID: "b-1"}, permissionID: "inbox.read"},
		{name: "broker_typed_nil", id: (*brokerIdentityImpl)(nil), permissionID: "inbox.read"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wantOK, wantReason := legacySelfScopedDecision(tc.id, tc.permissionID, tc.rowProjectID)
			gotOK, gotReason := selfScopedDecisionWith(baseDeps{}, tc.id, tc.permissionID, tc.rowProjectID)
			assert.Equal(t, wantOK, gotOK, "ok mismatch for %s", tc.name)
			assert.Equal(t, wantReason, gotReason, "reason mismatch for %s", tc.name)
		})
	}

	// Nil classifier fails closed for *DevUser while native *AuthenticatedUser still passes (positive control).
	okAuth, reasonAuth := selfScopedDecisionWith(nil, NewAuthenticatedUser("u-1", "u1@example.com", "U", "member", "web"), "inbox.read", "")
	assert.True(t, okAuth, "positive control: native AuthenticatedUser succeeds with nil classifier")
	assert.Empty(t, reasonAuth)

	okDev, reasonDev := selfScopedDecisionWith(nil, NewDevUser(DevUserConfig{}), "inbox.read", "")
	assert.False(t, okDev, "DevUser must fail closed with nil classifier")
	assert.Equal(t, selfScopeReasonCredential, reasonDev)
}

// TestStoredAgentSeam_DelegatedMessageParity proves that baseDeps{}.StoredAgent
// produces the exact same attested *storedAgentIdentity as direct construction
// and that a nil Identities seam in authorizeDelegatedAgentMessage fails closed.
func TestStoredAgentSeam_DelegatedMessageParity(t *testing.T) {
	actor := &store.Agent{
		ID:          "a-actor",
		ProjectID:   "p-1",
		Ancestry:    []string{"u-root", "a-parent"},
		MessageMode: store.MessageModeProject,
	}
	target := &store.Agent{
		ID:          "a-target",
		ProjectID:   "p-1",
		MessageMode: store.MessageModeProject,
	}

	// Parity between baseDeps{}.StoredAgent(actor) and &storedAgentIdentity{agent: actor}.
	direct := &storedAgentIdentity{agent: actor}
	viaSeam := baseDeps{}.StoredAgent(actor)
	require.NotNil(t, viaSeam)
	assert.IsType(t, direct, viaSeam)
	assert.Equal(t, direct.ID(), viaSeam.ID())
	assert.Equal(t, direct.Type(), viaSeam.Type())
	assert.Equal(t, direct.ProjectID(), viaSeam.ProjectID())
	assert.Equal(t, direct.Ancestry(), viaSeam.Ancestry())
	assert.Equal(t, direct.OriginUserID(), viaSeam.OriginUserID())
	assert.Equal(t, AncestryIsHubAttested(direct), AncestryIsHubAttested(viaSeam))
	assert.True(t, AncestryIsHubAttested(viaSeam), "StoredAgent seam must preserve hub attestation")
	assert.Nil(t, baseDeps{}.StoredAgent(nil), "StoredAgent(nil) must return nil")

	// authorizeDelegatedAgentMessage: positive control with baseDeps{} vs fail-closed with nil Identities.
	delegated := NewDelegatedAgentIdentity(
		&store.AgentDelegatedCredential{ID: "cred-1", AgentID: actor.ID, GrantID: "grant-1"},
		&store.AgentDelegationGrant{ID: "grant-1", AgentID: actor.ID},
	)
	ctx := ContextWithDelegatedState(context.Background(), NewDelegatedRequestState(delegated, nil, nil, nil, actor, nil, PrincipalContext{}, nil))

	ctrlSvc := newAuthorizeService(&stubAuthorizeDeps{
		decider:        authztest.NewFakeAuthorizer(authztest.WithAllow(authztest.MatchPermission("agent.message"))),
		classifier:     baseDeps{},
		identities:     baseDeps{},
		delegatedAdmit: true,
	})
	allowed, _, dec := ctrlSvc.AuthorizeDelegatedAgentMessage(ctx, delegated, target)
	require.True(t, allowed, "positive control: authorizeDelegatedAgentMessage must allow when Identities seam is wired")
	require.NotNil(t, dec)
	assert.True(t, dec.Allowed)

	nilIDsSvc := newAuthorizeService(&stubAuthorizeDeps{
		decider:        authztest.NewFakeAuthorizer(authztest.WithAllow(authztest.MatchPermission("agent.message"))),
		classifier:     baseDeps{},
		identities:     nil,
		delegatedAdmit: true,
	})
	allowed, reason, dec := nilIDsSvc.AuthorizeDelegatedAgentMessage(ctx, delegated, target)
	assert.False(t, allowed, "nil Identities seam must fail closed")
	assert.Equal(t, messageReasonSenderNotPermitted, reason)
	assert.Nil(t, dec)

	// Standing error still fails closed after StoredAgent seam.
	standingErrSvc := newAuthorizeService(&stubAuthorizeDeps{
		decider:        authztest.NewFakeAuthorizer(authztest.WithAllow(authztest.MatchPermission("agent.message"))),
		classifier:     baseDeps{},
		identities:     baseDeps{},
		delegatedAdmit: true,
		standingErr:    errors.New("agent held"),
	})
	allowed, reason, _ = standingErrSvc.AuthorizeDelegatedAgentMessage(ctx, delegated, target)
	assert.False(t, allowed)
	assert.Equal(t, messageReasonSenderNotPermitted, reason)
}
