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

//go:build !no_sqlite

package hub

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newAgentBaselineFixture(t *testing.T) *agentBaselineFixture {
	t.Helper()
	authz, s := authzTestSetup(t)
	ctx := context.Background()

	own := &store.Project{
		ID: tid("baseline-project-own"), Name: "Own Project", Slug: "baseline-own",
	}
	other := &store.Project{
		ID: tid("baseline-project-other"), Name: "Other Project", Slug: "baseline-other",
	}
	require.NoError(t, s.CreateProject(ctx, own))
	require.NoError(t, s.CreateProject(ctx, other))

	// The implicit project_agents group. Created by createProjectGroup in
	// production; the agent is a member of it by virtue of its project ID, with
	// no membership row.
	agentsGroup := &store.Group{
		ID:        api.NewUUID(),
		Name:      "Own Project Agents",
		Slug:      "project:baseline-own:agents",
		GroupType: store.GroupTypeProjectAgents,
		ProjectID: own.ID,
	}
	require.NoError(t, s.CreateGroup(ctx, agentsGroup))

	agent := &store.Agent{
		ID: tid("baseline-agent"), Slug: tid("baseline-agent"), Name: "Baseline Agent",
		ProjectID: own.ID, Phase: string(state.PhaseRunning),
	}
	require.NoError(t, s.CreateAgent(ctx, agent))

	// CO1: Create a project-scoped role definition and binding that grants the
	// agent read+list on agents and projects. This replaces the old implicit
	// agent project read baseline with an explicit role binding.
	readRoleDef := createTestRoleDefinition(t, s, "agent-project-read-baseline",
		store.RoleScopeProject, []string{
			"agent.read", "agent.list",
			"project.read", "project.list",
		})
	_, err := s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: readRoleDef.ID,
		PrincipalType:    store.RoleBindingPrincipalAgent,
		PrincipalID:      agent.ID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          own.ID,
		CreatedBy:        "test",
	})
	require.NoError(t, err)

	return &agentBaselineFixture{
		authz:        authz,
		store:        s,
		ownProject:   own,
		otherProject: other,
		agent:        agent,
		agentsGroup:  agentsGroup,
		readRoleDef:  readRoleDef,
		// CO1: Agent identity carries baseline scopes. The scopes include
		// project:read which maps to project.read in the permissions registry.
		// The agent scope restriction only allows permissions that map to
		// declared scopes, so only registry-mapped permissions pass through.
		identity: &agentIdentityWrapper{&AgentTokenClaims{
			Claims:    jwt.Claims{Subject: agent.ID},
			ProjectID: own.ID,
			Scopes:    ScopesForRole(AgentRoleBaseline),
		}},
	}
}

func newBearerFixture(t *testing.T, name string) bearerFixture {
	t.Helper()
	srv, s := testServer(t)
	f := bearerFixture{
		srv:      srv,
		store:    s,
		projectA: tid("bearer-" + name + "-project-a"),
		projectB: tid("bearer-" + name + "-project-b"),
		ownerA:   tid("bearer-" + name + "-owner-a"),
		ownerB:   tid("bearer-" + name + "-owner-b"),
	}
	createRS1Project(t, s, f.projectA, f.ownerA)
	createRS1Project(t, s, f.projectB, f.ownerB)
	f.agentA = uatpAgent(t, s, f.projectA, f.ownerA, name+"-a", f.ownerA)
	f.agentB = uatpAgent(t, s, f.projectB, f.ownerB, name+"-b", f.ownerB)
	return f
}

// bypassAgentsFixture is the world these tests reason about, mirroring the
// narrated scenario in design §5.3:
//
//	project (P1), owned by owner
//	  caller   — the agent presenting the token in most tests
//	  sibling  — a project peer of caller; NOT a descendant of it
//	  child    — a descendant of caller (caller.ID in its ancestry)
//	other (P2)
//	  stranger — an agent in a project the caller has nothing to do with
//
// The sibling/child distinction is load-bearing: the ancestry bypass grants
// caller full access to child, so a denial test written against child would
// pass for the wrong reason.
type bypassAgentsFixture struct {
	srv      *Server
	store    store.Store
	owner    *store.User
	proj     *store.Project
	other    *store.Project
	caller   *store.Agent
	sibling  *store.Agent
	child    *store.Agent
	stranger *store.Agent
	broker   *store.RuntimeBroker
	// brokerSecret is the HMAC key for broker-authenticated requests.
	brokerSecret []byte
	brokerAuthID string
}

// bypassAgentsServer builds a server that accepts all three identity kinds:
// the dev user token, agent JWTs, and HMAC-signed broker requests. The stock
// testServer has no broker auth, and the #591 bypass admitted brokers as well
// as agents, so the tests need a server where a broker caller can actually
// reach a handler.
func bypassAgentsServer(t *testing.T) (*Server, store.Store) {
	t.Helper()
	s, err := newTestStore(t, ":memory:")
	if err != nil {
		t.Skipf("skipping: test store unavailable (%v)", err)
	}
	// Remove backfill marker — see testServer comment for rationale.
	_ = s.DeleteHubSetting(context.Background(), "migration_delegation_edge_backfill_v1")

	cfg := DefaultServerConfig()
	cfg.DevAuthToken = testDevToken
	cfg.DevUserConfig = DevUserConfig{
		Username:    "dev",
		DisplayName: "Development User",
		Email:       "dev@localhost",
	}
	cfg.BrokerAuthConfig = DefaultBrokerAuthConfig()
	srv, err := newTestHubServer(t, cfg, s)
	require.NoError(t, err)
	srv.SetHubID("test-hub-id")
	waitUserScopedDataSweep(t, srv)
	return srv, s
}

// bindFixtureOwner gives f.owner the project-owner binding on f.proj, for
// tests whose intent is project-owner access. Project.OwnerID alone grants
// nothing (ptone/scion#2586). It is not part of bypassAgentsSetup because
// many tests bind f.owner to a narrower project role themselves, and a
// principal holds at most one built-in membership per project.
func bindFixtureOwner(t *testing.T, f *bypassAgentsFixture) {
	t.Helper()
	require.NoError(t, f.srv.createProjectOwnerRoleBinding(context.Background(), f.proj.ID, f.owner.ID))
}

func bypassAgentsSetup(t *testing.T) *bypassAgentsFixture {
	t.Helper()
	srv, s := bypassAgentsServer(t)
	ctx := context.Background()
	f := &bypassAgentsFixture{srv: srv, store: s}

	f.owner = &store.User{
		ID:          tid("bypass-owner"),
		Email:       "bypass-owner@example.com",
		DisplayName: "Bypass Owner",
		Role:        store.UserRoleMember,
		Status:      "active",
		Created:     time.Now(),
	}
	require.NoError(t, s.CreateUser(ctx, f.owner))

	f.proj = &store.Project{
		ID:      tid("bypass-p1"),
		Name:    "Bypass P1",
		Slug:    "bypass-p1",
		OwnerID: f.owner.ID,
	}
	require.NoError(t, s.CreateProject(ctx, f.proj))

	f.other = &store.Project{
		ID:      tid("bypass-p2"),
		Name:    "Bypass P2",
		Slug:    "bypass-p2",
		OwnerID: f.owner.ID,
	}
	require.NoError(t, s.CreateProject(ctx, f.other))
	// The owner relationship on a project agent requires active project
	// access (ptone/scion#2141); the binding grants no permissions itself.
	grantProjectAccessOnly(t, s, f.owner.ID, f.proj.ID)
	grantProjectAccessOnly(t, s, f.owner.ID, f.other.ID)

	// An auto-provide broker, so that agent creation can resolve a broker and
	// the create tests exercise the authorization gate rather than dying at
	// broker selection.
	f.brokerSecret = []byte("bypass-secret-key-32-bytes-ok!!")
	f.brokerAuthID = uuid.New().String()
	f.broker = &store.RuntimeBroker{
		ID:          f.brokerAuthID,
		Name:        "bypass-broker",
		Slug:        "bypass-broker",
		Status:      store.BrokerStatusOnline,
		AutoProvide: true,
		Created:     time.Now(),
		Updated:     time.Now(),
	}
	require.NoError(t, s.CreateRuntimeBroker(ctx, f.broker))
	require.NoError(t, s.CreateBrokerSecret(ctx, &store.BrokerSecret{
		BrokerID:  f.broker.ID,
		SecretKey: f.brokerSecret,
		Algorithm: store.BrokerSecretAlgorithmHMACSHA256,
		Status:    store.BrokerSecretStatusActive,
	}))
	for _, p := range []*store.Project{f.proj, f.other} {
		// The fixture broker is remote (not the embedded one) and serves the
		// hub-managed project from its own checkout (LocalPath); a remote
		// broker without one is refused at create (ptone/scion#5813).
		require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
			ProjectID:  p.ID,
			BrokerID:   f.broker.ID,
			BrokerName: f.broker.Name,
			LocalPath:  fixtureProviderCheckout(t),
			Status:     store.BrokerStatusOnline,
		}))
		p.DefaultRuntimeBrokerID = f.broker.ID
		require.NoError(t, s.UpdateProject(ctx, p))
	}

	mk := func(name, projectID string, ancestry []string) *store.Agent {
		a := &store.Agent{
			ID:        tid(name),
			Slug:      tid(name),
			Name:      name,
			ProjectID: projectID,
			Phase:     string(state.PhaseRunning),
			CreatedBy: f.owner.ID,
			OwnerID:   f.owner.ID,
			Ancestry:  ancestry,
		}
		require.NoError(t, s.CreateAgent(ctx, a))
		return a
	}
	f.caller = mk("bypass-caller", f.proj.ID, []string{f.owner.ID})
	f.sibling = mk("bypass-sibling", f.proj.ID, []string{f.owner.ID})
	f.child = mk("bypass-child", f.proj.ID, []string{f.owner.ID, tid("bypass-caller")})
	f.stranger = mk("bypass-stranger", f.other.ID, []string{f.owner.ID})

	return f
}

// bypassAgentsCreateSA registers a project-scoped GCP service account.
func bypassAgentsCreateSA(t *testing.T, f *bypassAgentsFixture, scopeID string, verified bool) *store.GCPServiceAccount {
	t.Helper()
	sa := &store.GCPServiceAccount{
		ID:        uuid.New().String(),
		Scope:     store.ScopeProject,
		ScopeID:   scopeID,
		Email:     fmt.Sprintf("sa-%s@proj.iam.gserviceaccount.com", uuid.New().String()[:8]),
		ProjectID: "gcp-proj",
		CreatedBy: f.owner.ID,
		Verified:  verified,
		CreatedAt: time.Now(),
	}
	require.NoError(t, f.store.CreateGCPServiceAccount(context.Background(), sa))
	return sa
}

// execAgent is a local agent identity in projectID whose ancestry is
// rooted at the golden fixture's secret owner.
func execAgent(id, projectID string, ancestry []string) AgentIdentity {
	return &agentIdentityWrapper{&AgentTokenClaims{
		Claims:    jwt.Claims{Subject: id},
		ProjectID: projectID,
		Ancestry:  ancestry,
		Scopes:    serverAllRegisteredAgentScopes(),
	}}
}

func progenyPairAgent(subject, projectID string, ancestry []string, scopes []AgentTokenScope) *agentIdentityWrapper {
	return &agentIdentityWrapper{&AgentTokenClaims{
		Claims:    jwt.Claims{Subject: subject},
		ProjectID: projectID,
		Ancestry:  ancestry,
		Scopes:    scopes,
	}}
}

func fedPrincipalID(sub string) string { return fedTestIssuer + ":" + sub }

// federatedBindingStore is a test store wrapper that records role bindings,
// group membership and users rows keyed to federated principal IDs
// (<issuer>:<sub>). The persistent store cannot hold these records today:
// CreateRoleBinding requires a principal ID that names an existing users
// row, and GetEffectiveGroups rejects an ID that is not a UUID (see
// ptone/scion#3427). The wrapper serves them so the authorization rule can
// be exercised end to end. Every other read passes through to the wrapped
// store. It can also inject a fault for each federated read and serve extra
// access-constraint rows.
type federatedBindingStore struct {
	hook             *hubstorefakes.HookStore
	mu               sync.Mutex
	bindings         []*store.RoleBinding
	groups           map[string][]string
	users            map[string]*store.User
	extraConstraints []*store.AccessConstraint
	failUser         bool
	failBindings     bool
	failGroups       bool
	failConstraints  bool
}

func (s *federatedBindingStore) asStore() store.Store { return s.hook }

func newFederatedBindingStore(inner store.Store) *federatedBindingStore {
	s := &federatedBindingStore{
		groups: map[string][]string{},
		users:  map[string]*store.User{},
	}
	s.hook = &hubstorefakes.HookStore{
		Store: inner,
		OnGetUser: func(ctx context.Context, id string) (*store.User, error) {
			if !isFedTestPrincipal(id) {
				return inner.GetUser(ctx, id)
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.failUser {
				return nil, errors.New("injected: user lookup failure")
			}
			if u, ok := s.users[id]; ok {
				cp := *u
				return &cp, nil
			}
			return nil, store.ErrNotFound
		},
		OnGetEffectiveGroups: func(ctx context.Context, userID string) ([]string, error) {
			if !isFedTestPrincipal(userID) {
				return inner.GetEffectiveGroups(ctx, userID)
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.failGroups {
				return nil, errors.New("injected: group resolution failure")
			}
			return append([]string(nil), s.groups[userID]...), nil
		},
		OnListRoleBindingsForPrincipals: func(ctx context.Context, principals []store.PrincipalRef, scopeTypes []string, scopeIDs []string) ([]*store.RoleBinding, error) {
			s.mu.Lock()
			fail := s.failBindings && len(principals) > 0 && isFedTestPrincipal(principals[0].ID)
			s.mu.Unlock()
			if fail {
				return nil, errors.New("injected: binding lookup failure")
			}
			var real []store.PrincipalRef
			wanted := map[string]bool{}
			for _, p := range principals {
				wanted[p.Type+":"+p.ID] = true
				if !isFedTestPrincipal(p.ID) {
					real = append(real, p)
				}
			}
			var out []*store.RoleBinding
			if len(real) > 0 {
				got, err := inner.ListRoleBindingsForPrincipals(ctx, real, scopeTypes, scopeIDs)
				if err != nil {
					return nil, err
				}
				out = append(out, got...)
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			for _, b := range s.bindings {
				if !wanted[b.PrincipalType+":"+b.PrincipalID] {
					continue
				}
				if len(scopeTypes) > 0 && !slices.Contains(scopeTypes, b.ScopeType) {
					continue
				}
				if len(scopeIDs) > 0 && !slices.Contains(scopeIDs, b.ScopeID) && b.ScopeType != store.RoleScopeSystem {
					continue
				}
				cp := *b
				out = append(out, &cp)
			}
			return out, nil
		},
		OnListAccessConstraints: func(ctx context.Context, limit, offset int) ([]*store.AccessConstraint, error) {
			s.mu.Lock()
			fail := s.failConstraints
			extra := append([]*store.AccessConstraint(nil), s.extraConstraints...)
			s.mu.Unlock()
			if fail {
				return nil, errors.New("injected: access constraint load failure")
			}
			page, err := inner.ListAccessConstraints(ctx, limit, offset)
			if err != nil {
				return nil, err
			}
			if offset == 0 {
				page = append(page, extra...)
			}
			return page, nil
		},
	}
	return s
}

func newFedFixture(t *testing.T, name string) *fedFixture {
	t.Helper()
	f := newRPAFixture(t, "fed"+name)
	owners := installAgentOwnerOverride(t, f.srv)
	fs := newFederatedBindingStore(owners.asStore())
	f.srv.setTestAuthzStore(fs.asStore())
	return &fedFixture{rpaFixture: f, fed: fs, owners: owners}
}

func fedIdentity(sub string) *FederatedUserIdentity {
	return NewFederatedUserIdentity(fedTestIssuer, sub, sub+"@idp.example", "Fed "+sub, "viewer", nil)
}

type rpaFixture struct {
	srv       *Server
	store     store.Store // the real store, for fixture writes
	counting  *rpaStore   // the store the authz service reads through
	projectID string
	ownerID   string // the project owner (not a principal under test)
}

func newRPAFixture(t *testing.T, name string) *rpaFixture {
	t.Helper()
	srv, s := testServer(t)
	f := &rpaFixture{
		srv:       srv,
		store:     s,
		projectID: tid("rpa-" + name + "-project"),
		ownerID:   tid("rpa-" + name + "-powner"),
	}
	createRS1Project(t, s, f.projectID, f.ownerID)
	f.counting = newRPAStore(s)
	orig := srv.authzService.Store()
	srv.setTestAuthzStore(f.counting.asStore())
	t.Cleanup(func() { srv.authzService.Store() = orig })
	return f
}

// authzTestSetup creates a test server with the authz service and pre-populated data.
// Note: testServer() removes the delegation edge backfill marker so that
// agents created directly via the store (without delegation edges) are
// not denied by the post-backfill no-edge check. Tests that specifically
// exercise post-backfill behavior re-create the marker explicitly.
func authzTestSetup(t *testing.T) (*AuthzService, store.Store) {
	t.Helper()
	srv, s := testServer(t)
	return srv.authzService, s
}

func authzTestSetupWithDevLocal(t *testing.T) (*AuthzService, store.Store, func(bool)) {
	t.Helper()
	srv, s := testServer(t)
	return srv.authzService, s, srv.setDevLocalAuthorityEnabled
}

// agentBaselineFixture is the shared world for the baseline tests: two
// projects, an agent in the first, and the implicit project_agents group for
// the first project (so that role bindings to that group resolve).
//
// CO1: The agent identity now carries baseline JWT scopes so the agent scope
// restriction has a real Check function. A project-scoped role binding
// grants the agent read+list permissions on agents and projects in its own
// project, replacing the old implicit read baseline.
type agentBaselineFixture struct {
	authz        *AuthzService
	store        store.Store
	ownProject   *store.Project
	otherProject *store.Project
	agent        *store.Agent
	agentsGroup  *store.Group
	identity     AgentIdentity
	readRoleDef  *store.RoleDefinition
}

// bearerFixture is two projects, each with its own owner, and an agent in
// each project owned by that project's owner.
type bearerFixture struct {
	srv      *Server
	store    store.Store
	projectA string
	projectB string
	ownerA   string
	ownerB   string
	agentA   *store.Agent
	agentB   *store.Agent
}

// token mints an agent JWT for the calling agent with the given scopes.
// ScopeProjectRead is always included because the baseline role grants it to
// every agent; without it, checkAgentReadScope rejects read requests before
// the handler-level authorization these tests are designed to exercise.
func (f *bypassAgentsFixture) token(t *testing.T, scopes ...AgentTokenScope) string {
	t.Helper()
	allScopes := append([]AgentTokenScope{ScopeProjectRead}, scopes...)
	return f.srv.generateRecordedAgentToken(t, f.caller.ID, f.caller.ProjectID, allScopes, nil)
}

// asAgent issues a request carrying the calling agent's token.
func (f *bypassAgentsFixture) asAgent(t *testing.T, method, path string, body interface{}, scopes ...AgentTokenScope) *httptest.ResponseRecorder {
	t.Helper()
	return doRequestWithAgentToken(t, f.srv, method, path, body, f.token(t, scopes...))
}

// asAgentWithHeaders issues a request carrying the calling agent's token with additional headers.
func (f *bypassAgentsFixture) asAgentWithHeaders(t *testing.T, method, path string, body interface{}, headers map[string]string, scopes ...AgentTokenScope) *httptest.ResponseRecorder {
	t.Helper()
	var bodyBytes []byte
	if body != nil {
		var err error
		bodyBytes, err = json.Marshal(body)
		require.NoError(t, err)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(bodyBytes))
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("X-Scion-Agent-Token", f.token(t, scopes...))
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	f.srv.Handler().ServeHTTP(rec, req)
	return rec
}

// asBroker issues an HMAC-signed broker request. Brokers implement neither
// UserIdentity nor AgentIdentity, so before #591 they slipped through every one
// of these guards exactly as agents did.
func (f *bypassAgentsFixture) asBroker(t *testing.T, method, path string, body interface{}) *httptest.ResponseRecorder {
	t.Helper()
	var raw []byte
	if body != nil {
		var err error
		raw, err = json.Marshal(body)
		require.NoError(t, err)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(raw))
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	timestamp := strconv.FormatInt(time.Now().Unix(), 10)
	nonce := "bypass-nonce-" + uuid.New().String()
	req.Header.Set(HeaderBrokerID, f.broker.ID)
	req.Header.Set(HeaderTimestamp, timestamp)
	req.Header.Set(HeaderNonce, nonce)

	svc := f.srv.brokerAuthService
	require.NotNil(t, svc, "broker auth service must be configured for broker tests")
	mac := hmac.New(sha256.New, f.brokerSecret)
	mac.Write(svc.buildCanonicalString(req, timestamp, nonce))
	req.Header.Set(HeaderSignature, base64.StdEncoding.EncodeToString(mac.Sum(nil)))

	rec := httptest.NewRecorder()
	f.srv.Handler().ServeHTTP(rec, req)
	return rec
}

func (s *federatedBindingStore) addBinding(rb *store.RoleBinding) *store.RoleBinding {
	s.mu.Lock()
	defer s.mu.Unlock()
	rb.ID = api.NewUUID()
	s.bindings = append(s.bindings, rb)
	return rb
}

func (s *federatedBindingStore) removeBinding(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	kept := s.bindings[:0]
	for _, b := range s.bindings {
		if b.ID != id {
			kept = append(kept, b)
		}
	}
	s.bindings = kept
}

func (s *federatedBindingStore) set(fn func(*federatedBindingStore)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fn(s)
}

// hubUser creates an active user with hub membership and no project binding.
func (f *rpaFixture) hubUser(t *testing.T, id string) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, f.store.CreateUser(ctx, &store.User{
		ID: id, Email: id + "@test.com", DisplayName: "User", Role: "member", Status: store.UserStatusActive,
	}))
	ensureHubMembership(ctx, f.store, id)
}

// expiringMember creates an active user whose only project binding is a
// project-member binding that expires at expiresAt.
func (f *rpaFixture) expiringMember(t *testing.T, id string, expiresAt time.Time) {
	t.Helper()
	ctx := context.Background()
	f.hubUser(t, id)
	rd, err := f.store.GetRoleDefinitionByName(ctx, store.ProjectRoleMember, store.RoleScopeProject)
	require.NoError(t, err)
	_, err = f.store.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: rd.ID, PrincipalType: store.RoleBindingPrincipalUser, PrincipalID: id,
		ScopeType: store.RoleScopeProject, ScopeID: f.projectID, ExpiresAt: &expiresAt, CreatedBy: "test",
	})
	require.NoError(t, err)
}

// clearBindings removes every role binding held directly by userID (the
// test server seeds system bindings for the dev user), so project access
// comes only from what the test grants.
func (f *rpaFixture) clearBindings(t *testing.T, userID string) {
	t.Helper()
	ctx := context.Background()
	bindings, err := f.store.ListRoleBindingsForPrincipal(ctx, store.RoleBindingPrincipalUser, userID)
	require.NoError(t, err)
	for _, b := range bindings {
		require.NoError(t, f.store.DeleteRoleBinding(ctx, b.ID))
	}
}

// evaluate runs Decide (with Explain) for the principal and, for rule, the
// stage directly. For a UAT it also runs the Decide step-1 bearer gate
// admission and asserts that the gate and the stage each read the store
// (fresh memos) and agree.
func (f *rpaFixture) evaluate(t *testing.T, kind rpaPrincipal, userID string, res Resource, perm string, rule RelationshipRuleID) rpaOutcome {
	t.Helper()
	ctx := context.Background()
	authz := f.srv.authzService
	ident := rpaIdentity(kind, userID, f.projectID)
	principal := principalContextForIdentity(ident)
	action, ok := registryActionFor(perm)
	require.True(t, ok)

	var out rpaOutcome
	out.decision = serverDecidePerm(authz, ident, res, action, perm, true)

	before := f.counting.calls(userID)
	out.stageKind, _ = authz.relationshipProjectAccessStage(ctx, principal, res, perm, rule, &ProjectAdmissionCache{})
	stageReads := f.counting.calls(userID) - before

	if kind == rpaUAT {
		in, gated := bearerGateInputsFor(principal, credentialContextForIdentity(ident))
		require.True(t, gated, "UAT request must reach the bearer gate")
		before = f.counting.calls(userID)
		var trace bearerGateTrace
		out.gateDecision = authz.evaluateBearerGate(ctx, principal, in, res, TargetScopeEvidence{}, action, perm, &ProjectAdmissionCache{}, &trace)
		gateReads := f.counting.calls(userID) - before
		out.gateAdmitted = out.gateDecision == nil

		// Both checks ran (each made its own store read) and agree.
		assert.Positive(t, gateReads, "the step-1 admission must run")
		assert.Positive(t, stageReads, "the relationship stage must run")
		assert.Equal(t, out.gateAdmitted, out.stageKind == "",
			"step-1 admission (%v) and relationship stage (%q) must agree", out.gateDecision, out.stageKind)
	}
	return out
}

// messageAgent creates an agent in the fixture project with the given
// message mode, owned by the project owner, with ancestry.
func (f *rpaFixture) messageAgent(t *testing.T, suffix, mode string, ancestry ...string) *store.Agent {
	t.Helper()
	agent := &store.Agent{
		ID:          tid("rpa-msg-agent-" + suffix),
		Slug:        "rpa-msg-agent-" + suffix,
		Name:        "RPA Message Agent " + suffix,
		ProjectID:   f.projectID,
		OwnerID:     f.ownerID,
		Phase:       "stopped",
		Ancestry:    ancestry,
		MessageMode: mode,
	}
	require.NoError(t, f.store.CreateAgent(context.Background(), agent))
	return agent
}

func isFedTestPrincipal(id string) bool { return strings.HasPrefix(id, fedTestIssuer+":") }

const fedTestIssuer = "https://idp.example"

// fedFixture is an rpaFixture whose authorization service reads through a
// federatedBindingStore, and whose stored agents can report a federated
// owner.
type fedFixture struct {
	*rpaFixture
	fed    *federatedBindingStore
	owners *agentOwnerOverrideStore
}

// rpaStore wraps the server store, counts GetUser calls per user ID, and can
// inject a GetUser fault for one user ID. GetUser is the first store read of
// ProjectMembershipEvidence (requireActiveUser), so a fault there is a real
// store fault inside the admission lookup.
type rpaStore struct {
	hook            *hubstorefakes.HookStore
	mu              sync.Mutex
	getUserCalls    map[string]int
	failGetUserFor  string
	failBindingsFor string
}

func (s *rpaStore) asStore() store.Store { return s.hook }

func newRPAStore(inner store.Store) *rpaStore {
	s := &rpaStore{getUserCalls: map[string]int{}}
	s.hook = &hubstorefakes.HookStore{
		Store: inner,
		OnListRoleBindingsForPrincipals: func(ctx context.Context, principals []store.PrincipalRef, scopeTypes []string, scopeIDs []string) ([]*store.RoleBinding, error) {
			s.mu.Lock()
			fail := s.failBindingsFor != "" && len(principals) > 0 && principals[0].ID == s.failBindingsFor
			s.mu.Unlock()
			if fail {
				return nil, errors.New("injected: binding lookup failure")
			}
			return inner.ListRoleBindingsForPrincipals(ctx, principals, scopeTypes, scopeIDs)
		},
		OnGetUser: func(ctx context.Context, id string) (*store.User, error) {
			s.mu.Lock()
			s.getUserCalls[id]++
			fail := s.failGetUserFor != "" && s.failGetUserFor == id
			s.mu.Unlock()
			if fail {
				return nil, errors.New("injected: user lookup failure")
			}
			return inner.GetUser(ctx, id)
		},
	}
	return s
}

// rpaPrincipal names the two principal classes every row runs for.
type rpaPrincipal string

const (
	rpaInteractive rpaPrincipal = "interactive"
	rpaUAT         rpaPrincipal = "uat"
)

func rpaIdentity(kind rpaPrincipal, userID, projectID string) Identity {
	switch kind {
	case rpaUAT:
		return NewScopedUserIdentity(NewAuthenticatedUser(userID, userID+"@test.com", "User", "member", "api"), projectID, rpaUATScopes)
	default:
		return NewAuthenticatedUser(userID, userID+"@test.com", "User", "member", "web")
	}
}

// rpaOutcome is what one row evaluation observed.
type rpaOutcome struct {
	decision Decision
	// stageKind is the direct stage result for rule ("" = passes).
	stageKind string
	// gateAdmitted is the Decide step-1 bearer gate result (UAT only).
	gateAdmitted bool
	gateDecision *Decision
}

// agent stores a project agent reported as owned by ownerID.
func (f *fedFixture) agent(t *testing.T, suffix, ownerID string) *store.Agent {
	t.Helper()
	return storeFedAgent(t, f.store, f.owners, f.projectID, f.ownerID, suffix, ownerID, "")
}

// accessOnlyRoleID returns the ID of a project role with no permissions, so
// a binding to it is project access without granting anything itself.
func (f *fedFixture) accessOnlyRoleID(t *testing.T) string {
	t.Helper()
	ctx := context.Background()
	name := "relchar-access-only"
	rd, err := f.store.GetRoleDefinitionByName(ctx, name, store.RoleScopeProject)
	if err != nil {
		require.ErrorIs(t, err, store.ErrNotFound)
		rd, err = f.store.CreateRoleDefinition(ctx, &store.RoleDefinition{
			ID: api.NewUUID(), Name: name, Description: "project access, no permissions",
			ScopeType: store.RoleScopeProject, Permissions: []string{},
		})
		require.NoError(t, err)
	}
	return rd.ID
}

// grantFed records an access-only project binding keyed to
// user:<issuer>:<sub> on projectID.
func (f *fedFixture) grantFed(t *testing.T, principalID, projectID string, mutate func(*store.RoleBinding)) *store.RoleBinding {
	t.Helper()
	rb := &store.RoleBinding{
		RoleDefinitionID: f.accessOnlyRoleID(t), PrincipalType: store.RoleBindingPrincipalUser, PrincipalID: principalID,
		ScopeType: store.RoleScopeProject, ScopeID: projectID, CreatedBy: "test",
	}
	if mutate != nil {
		mutate(rb)
	}
	return f.fed.addBinding(rb)
}

// grantFedSuperAdmin records a system-scope super-admin binding keyed to
// user:<issuer>:<sub>.
func (f *fedFixture) grantFedSuperAdmin(t *testing.T, principalID string) *store.RoleBinding {
	t.Helper()
	rd, err := f.store.GetRoleDefinitionByName(context.Background(), store.SystemRoleSuperAdmin, store.RoleScopeSystem)
	require.NoError(t, err)
	return f.fed.addBinding(&store.RoleBinding{
		RoleDefinitionID: rd.ID, PrincipalType: store.RoleBindingPrincipalUser, PrincipalID: principalID,
		ScopeType: store.RoleScopeSystem, CreatedBy: store.SystemReconcileCreatedBy,
	})
}

// evaluate runs Decide (with Explain), the stage directly for rule, and
// ProjectTargetAdmission, each with a fresh memo.
func (f *fedFixture) evaluate(t *testing.T, ident Identity, res Resource, perm string, rule RelationshipRuleID) fedOutcome {
	t.Helper()
	ctx := context.Background()
	authz := f.srv.authzService
	principal := principalContextForIdentity(ident)
	require.Equal(t, PrincipalKindFederatedUser, principal.Kind)
	action, ok := registryActionFor(perm)
	require.True(t, ok)

	var out fedOutcome
	out.decision = serverDecidePerm(authz, ident, res, action, perm, true)
	out.stageKind, _ = authz.relationshipProjectAccessStage(ctx, principal, res, perm, rule, &ProjectAdmissionCache{})
	out.admission, out.admErr = authz.ProjectTargetAdmission(ctx, principal, resourceProjectScope(res), perm, res, &ProjectAdmissionCache{})
	return out
}

// ListRoleBindingsForPrincipals fails when the closure's first (direct)
// principal is failBindingsFor: a binding lookup fault, a fault class
// distinct from the GetUser fault.
func (s *rpaStore) setBindingFault(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failBindingsFor = id
}

func (s *rpaStore) calls(id string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.getUserCalls[id]
}

func (s *rpaStore) setFault(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failGetUserFor = id
}

// rpaUATScopes is the ceiling of the UAT used by every row: it covers the
// permissions the rows evaluate, so only live authority decides.
var rpaUATScopes = []string{"agent:attach", "agent:read"}

// agentOwnerOverrideStore is a test store wrapper that reports a federated
// principal as the owner of a stored agent. The persistent store keeps an
// agent's owner as a users row ID, so an agent owned by <issuer>:<sub>
// cannot be stored today (see ptone/scion#3427). The agent is stored with a
// local owner and GetAgent reports the federated owner instead.
type agentOwnerOverrideStore struct {
	hook   *hubstorefakes.HookStore
	mu     *sync.Mutex
	owners map[string]string // agent ID -> owner principal ID
}

func (s *agentOwnerOverrideStore) asStore() store.Store { return s.hook }

func newAgentOwnerOverrideStore(inner store.Store, mu *sync.Mutex, owners map[string]string) *agentOwnerOverrideStore {
	s := &agentOwnerOverrideStore{mu: mu, owners: owners}
	s.hook = &hubstorefakes.HookStore{
		Store: inner,
		OnGetAgent: func(ctx context.Context, id string) (*store.Agent, error) {
			a, err := inner.GetAgent(ctx, id)
			if err != nil || a == nil {
				return a, err
			}
			s.mu.Lock()
			owner, ok := s.owners[id]
			s.mu.Unlock()
			if ok {
				cp := *a
				cp.OwnerID = owner
				return &cp, nil
			}
			return a, nil
		},
	}
	return s
}

// storeFedAgent stores an agent in projectID with a local owner and records
// ownerID (a federated principal) as its reported owner. It returns the
// agent as the handlers and authorization see it.
func storeFedAgent(t *testing.T, s store.Store, o *agentOwnerOverrideStore, projectID, localOwnerID, suffix, ownerID, mode string) *store.Agent {
	t.Helper()
	agent := &store.Agent{
		ID: tid("fed-agent-" + suffix), Slug: "fed-agent-" + suffix, Name: "Fed Agent " + suffix,
		ProjectID: projectID, OwnerID: localOwnerID, Phase: "stopped", MessageMode: mode,
	}
	require.NoError(t, s.CreateAgent(context.Background(), agent))
	o.mu.Lock()
	o.owners[agent.ID] = ownerID
	o.mu.Unlock()
	cp := *agent
	cp.OwnerID = ownerID
	return &cp
}

// fedOutcome is what one federated evaluation observed.
type fedOutcome struct {
	decision  Decision
	stageKind string
	admission ProjectAdmissionResult
	admErr    error
}

// serverAllRegisteredAgentScopes is a Server-fixture copy of
// allRegisteredAgentScopes (authz_fixtures_pure_test.go) so staying Server
// fixtures do not share helpers across the future internal/authz test boundary.
func serverAllRegisteredAgentScopes() []AgentTokenScope {
	seen := map[string]bool{}
	var out []AgentTokenScope
	for _, p := range permissions.Registry {
		for _, s := range p.AgentScopes {
			if !seen[s] {
				seen[s] = true
				out = append(out, AgentTokenScope(s))
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// serverDecidePerm is a Server-fixture copy of decidePerm
// (authz_fixtures_pure_test.go) so staying Server fixtures do not share
// helpers across the future internal/authz test boundary.
func serverDecidePerm(authz *AuthzService, identity Identity, resource Resource, action Action, permissionID string, explain bool) Decision {
	return authz.Decide(context.Background(), AuthzRequest{
		Principal:  principalContextForIdentity(identity),
		Credential: credentialContextForIdentity(identity),
		Resource:   resource,
		Action:     action,
		Permission: permissionID,
		Explain:    explain,
	})
}
