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
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Tests for DenyCauseResolutionError and Decision.IsIndeterminate(): the
// terminal-workspace GET handler must not prune an agent whose access check
// could not be decided (a store or resolution fault), only one that was
// denied by policy.
//
// Each wrapper below fails exactly one store call on the path decide() takes
// for a user principal requesting agent.attach: principal resolution
// (Step 2), role-binding resolution (Step 3), role-definition resolution
// (Step 4), and access-constraint load (Step 7c).

func TestAuthz_IsIndeterminate_PrincipalResolutionError(t *testing.T) {
	_, s := authzTestSetup(t)
	ctx := context.Background()

	userID := tid("dbe-principal")
	require.NoError(t, s.CreateUser(ctx, &store.User{
		ID: userID, Email: "dbe-principal@test.com", DisplayName: "u", Role: "member", Status: "active",
	}))

	failing := newFailEffectiveGroupsStore(s, errors.New("injected principal resolution failure"))
	authz := NewAuthzService(failing, slog.Default())

	user := NewAuthenticatedUser(userID, "dbe-principal@test.com", "u", "member", "api")
	resource := Resource{Type: "agent", ID: tid("dbe-agent-1")}

	decision := authz.CheckAccess(ctx, user, resource, ActionAttach)
	assert.False(t, decision.Allowed)
	assert.Equal(t, DenyCauseResolutionError, decision.DenyCause)
	assert.True(t, decision.IsIndeterminate())
}

func TestAuthz_IsIndeterminate_BindingResolutionError(t *testing.T) {
	_, s := authzTestSetup(t)
	ctx := context.Background()

	userID := tid("dbe-binding")
	require.NoError(t, s.CreateUser(ctx, &store.User{
		ID: userID, Email: "dbe-binding@test.com", DisplayName: "u", Role: "member", Status: "active",
	}))

	failing := newFailBindingsStore(s, errors.New("injected binding resolution failure"))
	authz := NewAuthzService(failing, slog.Default())

	user := NewAuthenticatedUser(userID, "dbe-binding@test.com", "u", "member", "api")
	resource := Resource{Type: "agent", ID: tid("dbe-agent-2")}

	decision := authz.CheckAccess(ctx, user, resource, ActionAttach)
	assert.False(t, decision.Allowed)
	assert.Equal(t, DenyCauseResolutionError, decision.DenyCause)
	assert.True(t, decision.IsIndeterminate())
}

func TestAuthz_IsIndeterminate_RoleDefinitionResolutionError(t *testing.T) {
	_, s := authzTestSetup(t)
	ctx := context.Background()

	userID := tid("dbe-roledef")
	projectID := tid("dbe-roledef-proj")
	createDelegateTestProject(t, s, projectID, "dbe-roledef-proj", "test")
	// The user needs at least one role binding so loadRoleDefinitions is
	// actually called (it short-circuits on an empty ID list).
	createTestUserWithProjectRole(t, s, userID, "dbe-roledef@test.com", projectID, store.ProjectRoleMember)

	failing := newFailRoleDefsStore(s, errors.New("injected role-definition resolution failure"))
	authz := NewAuthzService(failing, slog.Default())

	user := NewAuthenticatedUser(userID, "dbe-roledef@test.com", "u", "member", "api")
	resource := Resource{Type: "agent", ID: tid("dbe-agent-3"), ParentType: "project", ParentID: projectID}

	decision := authz.CheckAccess(ctx, user, resource, ActionAttach)
	assert.False(t, decision.Allowed)
	assert.Equal(t, DenyCauseResolutionError, decision.DenyCause)
	assert.True(t, decision.IsIndeterminate())
}

// TestAuthz_IsIndeterminate_AccessConstraintLoadError proves the access-
// constraint-load failure (Step 7c) is tagged even when the kernel deny would
// otherwise have been overturned by an owner relationship candidate: the
// deny-all restriction from the failed load rejects every relationship
// candidate too (Stage 5 of runRelationshipStages), so the final decision is
// still a deny, now tagged DenyCauseResolutionError.
func TestAuthz_IsIndeterminate_AccessConstraintLoadError(t *testing.T) {
	_, s := authzTestSetup(t)
	ctx := context.Background()

	userID := tid("dbe-constraint")
	require.NoError(t, s.CreateUser(ctx, &store.User{
		ID: userID, Email: "dbe-constraint@test.com", DisplayName: "u", Role: "member", Status: "active",
	}))

	failing := newFailConstraintsStore(s, errors.New("injected access-constraint load failure"))
	authz := NewAuthzService(failing, slog.Default())

	user := NewAuthenticatedUser(userID, "dbe-constraint@test.com", "u", "member", "api")
	// Owned by the caller: absent the injected failure, the owner
	// relationship candidate would grant this (TestAuthz_OwnerBypass).
	resource := Resource{Type: "agent", ID: tid("dbe-agent-4"), OwnerID: userID}

	decision := authz.CheckAccess(ctx, user, resource, ActionAttach)
	assert.False(t, decision.Allowed, "the deny-all restriction from the failed constraint load must reject even the owner relationship candidate")
	assert.Equal(t, DenyCauseResolutionError, decision.DenyCause)
	assert.True(t, decision.IsIndeterminate())
	// Pins that the owner candidate was specifically rejected by Stage 5 of
	// runRelationshipStages (restrictedBy == "access_constraint_error"), not
	// denied for some other reason that happens to also set this DenyCause.
	assert.Equal(t, "relationship grant restricted by access_constraint_error", decision.Reason)
}

// TestAuthz_AgentAttachPermissionResolves pins that a user principal
// requesting agent.attach resolves to exactly one permission, so a registry
// mistake would show up here as an "unresolvable permission" reason rather
// than silently changing which paths above can produce a resolution error.
func TestAuthz_AgentAttachPermissionResolves(t *testing.T) {
	authz, s := authzTestSetup(t)
	ctx := context.Background()

	userID := tid("attach-resolves")
	require.NoError(t, s.CreateUser(ctx, &store.User{
		ID: userID, Email: "attach-resolves@test.com", DisplayName: "u", Role: "member", Status: "active",
	}))

	user := NewAuthenticatedUser(userID, "attach-resolves@test.com", "u", "member", "api")
	// Not owned by the caller and no role binding: an ordinary policy deny.
	resource := Resource{Type: "agent", ID: tid("attach-resolves-agent")}

	decision := authz.CheckAccess(ctx, user, resource, ActionAttach)
	assert.False(t, decision.Allowed)
	assert.NotEqual(t, unresolvablePermissionReason, decision.Reason)
	// An ordinary policy deny carries no DenyCause and is not IsIndeterminate.
	assert.Equal(t, DenyCause(""), decision.DenyCause)
	assert.False(t, decision.IsIndeterminate())
}

// TestDecision_IsIndeterminate_CeilingError proves the predicate also covers
// the pre-existing delegation-ceiling error cause.
func TestDecision_IsIndeterminate_CeilingError(t *testing.T) {
	d := Decision{Allowed: false, DenyCause: DenyCauseCeilingError}
	assert.True(t, d.IsIndeterminate())
}

// TestDecision_IsIndeterminate_AllowedIsNeverError proves IsIndeterminate is
// always false for an allowed decision, regardless of a stray DenyCause.
func TestDecision_IsIndeterminate_AllowedIsNeverError(t *testing.T) {
	d := Decision{Allowed: true, DenyCause: DenyCauseResolutionError}
	assert.False(t, d.IsIndeterminate())
}

// The delegation-ceiling policy causes are ordinary denies, not
// indeterminate ones; only DenyCauseCeilingError marks a ceiling fault.
func TestDecision_IsIndeterminate_CeilingPolicyCausesAreDenies(t *testing.T) {
	for _, c := range []DenyCause{
		DenyCauseCeilingUnrecorded,
		DenyCauseCeilingEffectExceeded,
		DenyCauseCeilingResourceMissing,
		DenyCauseCeilingSourceNotAllowed,
		DenyCauseCeilingOrphaned,
		DenyCauseCeilingDelegatorLacksPermission,
	} {
		assert.False(t, Decision{Allowed: false, DenyCause: c}.IsIndeterminate(), string(c))
	}
	assert.True(t, Decision{Allowed: false, DenyCause: DenyCauseCeilingError}.IsIndeterminate(),
		"control: a ceiling fault is indeterminate")
}

// authzLookupFaultConfig configures targeted faults on hubstorefakes.HookStore
// for the store methods exercised by step 0c, isCurrentHubMember,
// progenySourceFor, relationshipSourceActive, and
// relationshipSourceDelegationHolds.
type authzLookupFaultConfig struct {
	getUserErr                   error
	getUserAfter                 int32  // if > 0, fail GetUser calls strictly after this count
	getUserErrID                 string // if non-empty, fail GetUser only for this ID
	getAgentErr                  error
	getAgentAfter                int32  // if > 0, fail GetAgent calls strictly after this count (for getAgentErrID when set)
	getAgentErrID                string // if non-empty, fail GetAgent only for this ID
	getGroupBySlugErr            error
	getGroupMembershipErr        error
	listProgenySecretsErr        error
	getDelegationEdgesErr        error
	getDelegationEdgesDelegateID string // if non-empty, fail GetDelegationEdgesForDelegate only for this delegateID
	listRoleBindingsErr          error
	listRoleBindingsPrincipalID  string // if non-empty, fail ListRoleBindingsForPrincipals only when principals includes this ID
	listRoleBindingsAfter        int32  // if > 0, fail matching ListRoleBindingsForPrincipals calls strictly after this count
}

type authzLookupFaultCounts struct {
	getUserCalls          atomic.Int32
	getAgentCalls         atomic.Int32
	listRoleBindingsCalls atomic.Int32
}

func newAuthzLookupFaultStore(base store.Store, cfg authzLookupFaultConfig) (*hubstorefakes.HookStore, *authzLookupFaultCounts) {
	counts := &authzLookupFaultCounts{}
	hs := &hubstorefakes.HookStore{Store: base}
	if cfg.getUserErr != nil {
		hs.OnGetUser = func(ctx context.Context, id string) (*store.User, error) {
			n := counts.getUserCalls.Add(1)
			if cfg.getUserErrID != "" && id != cfg.getUserErrID {
				return base.GetUser(ctx, id)
			}
			if cfg.getUserAfter == 0 || n > cfg.getUserAfter {
				return nil, cfg.getUserErr
			}
			return base.GetUser(ctx, id)
		}
	}
	if cfg.getAgentErr != nil {
		hs.OnGetAgent = func(ctx context.Context, id string) (*store.Agent, error) {
			if cfg.getAgentErrID == "" || id == cfg.getAgentErrID {
				n := counts.getAgentCalls.Add(1)
				if cfg.getAgentAfter == 0 || n > cfg.getAgentAfter {
					return nil, cfg.getAgentErr
				}
			}
			return base.GetAgent(ctx, id)
		}
	}
	if cfg.getGroupBySlugErr != nil {
		hs.OnGetGroupBySlug = func(ctx context.Context, slug string) (*store.Group, error) {
			if slug == hubMembersSlug {
				return nil, cfg.getGroupBySlugErr
			}
			return base.GetGroupBySlug(ctx, slug)
		}
	}
	if cfg.getGroupMembershipErr != nil {
		hs.OnGetGroupMembership = func(ctx context.Context, groupID, memberType, memberID string) (*store.GroupMember, error) {
			return nil, cfg.getGroupMembershipErr
		}
	}
	if cfg.listProgenySecretsErr != nil {
		hs.OnListProgenySecrets = func(ctx context.Context, ancestry []string) ([]store.Secret, error) {
			return nil, cfg.listProgenySecretsErr
		}
	}
	if cfg.getDelegationEdgesErr != nil {
		hs.OnGetDelegationEdgesForDelegate = func(ctx context.Context, delegateType, delegateID string) ([]*store.DelegationEdge, error) {
			if cfg.getDelegationEdgesDelegateID == "" || delegateID == cfg.getDelegationEdgesDelegateID {
				return nil, cfg.getDelegationEdgesErr
			}
			return base.GetDelegationEdgesForDelegate(ctx, delegateType, delegateID)
		}
	}
	if cfg.listRoleBindingsErr != nil {
		hs.OnListRoleBindingsForPrincipals = func(ctx context.Context, principals []store.PrincipalRef, scopeTypes, scopeIDs []string) ([]*store.RoleBinding, error) {
			matched := cfg.listRoleBindingsPrincipalID == ""
			for _, p := range principals {
				if p.ID == cfg.listRoleBindingsPrincipalID {
					matched = true
					break
				}
			}
			if matched {
				n := counts.listRoleBindingsCalls.Add(1)
				if cfg.listRoleBindingsAfter == 0 || n > cfg.listRoleBindingsAfter {
					return nil, cfg.listRoleBindingsErr
				}
			}
			return base.ListRoleBindingsForPrincipals(ctx, principals, scopeTypes, scopeIDs)
		}
	}
	return hs, counts
}

// TestAuthz_IsIndeterminate_Step0cKindReadError proves that a store error
// reading the principal's kind in decide() step 0c produces an indeterminate
// deny (DenyCauseResolutionError), while a genuine test-admin policy deny
// remains determinate.
func TestAuthz_IsIndeterminate_Step0cKindReadError(t *testing.T) {
	_, s := authzTestSetup(t)
	ctx := context.Background()

	issuerRole, err := s.CreateRoleDefinition(ctx, &store.RoleDefinition{
		ID:          tid("step0c-role"),
		Name:        "step0c-issuer-" + tid("step0c-role")[:8],
		ScopeType:   store.RoleScopeSystem,
		Permissions: []string{permissionTestIdentityIssue},
	})
	require.NoError(t, err)

	humanID := tid("step0c-human")
	require.NoError(t, s.CreateUser(ctx, &store.User{
		ID: humanID, Email: "step0c-human@test.com", DisplayName: "Human", Role: "member", Status: store.UserStatusActive,
	}))
	_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: issuerRole.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      humanID,
		ScopeType:        store.RoleScopeSystem,
		CreatedBy:        "test",
	})
	require.NoError(t, err)

	hubAdminRD, err := s.GetRoleDefinitionByName(ctx, store.SystemRoleHubAdmin, store.RoleScopeSystem)
	require.NoError(t, err)
	testAdminID := tid("step0c-test-admin")
	testAdminEmail := "step0c-test-admin@" + store.TestHubAdminEmailDomain
	issuanceID := tid("step0c-issuance")
	exp := time.Now().Add(time.Hour)
	_, err = s.CreateTestAdminUser(ctx, &store.User{
		ID:          testAdminID,
		Email:       testAdminEmail,
		DisplayName: "TestAdmin",
		Role:        store.TestAdminRole(store.UserKindTestHubAdmin),
		Status:      store.UserStatusActive,
		Kind:        store.UserKindTestHubAdmin,
		IssuedBy:    &humanID,
		IssuanceID:  &issuanceID,
		ExpiresAt:   &exp,
	}, hubAdminRD.ID)
	require.NoError(t, err)

	reqFor := func(id, email string) AuthzRequest {
		u := NewAuthenticatedUser(id, email, "u", "member", "api")
		return AuthzRequest{
			Principal:      principalContextForIdentity(u),
			Credential:     credentialContextForIdentity(u),
			Resource:       Resource{Type: "test_identity"},
			Action:         ActionIssue,
			Permission:     permissionTestIdentityIssue,
			TargetEvidence: hubCollectionEvidence(permissionTestIdentityIssue),
		}
	}

	// Control 1: healthy store admits the human user.
	healthy := newAuthzServiceWith(s, slog.Default(), authzWiring{
		TestAdminTier: TestAdminTierHooks{Enabled: func(string) bool { return true }, Now: time.Now},
	})
	d := healthy.Decide(ctx, reqFor(humanID, "step0c-human@test.com"))
	require.True(t, d.Allowed, "control: human user allowed: %s", d.Reason)
	assert.False(t, d.IsIndeterminate())

	// Control 2: healthy store denies the test-admin identity determinately.
	d = healthy.Decide(ctx, reqFor(testAdminID, testAdminEmail))
	require.False(t, d.Allowed)
	assert.Equal(t, DeniedByTestAdminPolicy, d.DeniedBy)
	assert.Equal(t, testAdminPolicyDenyReason, d.Reason)
	assert.Equal(t, DenyCause(""), d.DenyCause)
	assert.False(t, d.IsIndeterminate(), "a genuine test-admin policy deny must not be indeterminate")

	// Fault: account-status gate's GetUser (call 1) succeeds; step 0c kind read (call 2) fails.
	failing, _ := newAuthzLookupFaultStore(s, authzLookupFaultConfig{
		getUserErr:   errors.New("injected step-0c kind read failure"),
		getUserAfter: 1,
	})
	svc := newAuthzServiceWith(failing, slog.Default(), authzWiring{
		TestAdminTier: TestAdminTierHooks{Enabled: func(string) bool { return true }, Now: time.Now},
	})

	d = svc.Decide(ctx, reqFor(humanID, "step0c-human@test.com"))
	assert.False(t, d.Allowed)
	assert.Equal(t, DeniedByTestAdminPolicy, d.DeniedBy)
	assert.Equal(t, testAdminPolicyKindErrorReason, d.Reason)
	assert.Equal(t, DenyCauseResolutionError, d.DenyCause)
	assert.True(t, d.IsIndeterminate(), "step-0c kind read failure must be indeterminate")
}

// TestAuthz_IsIndeterminate_HubMemberLookupError proves that store errors
// inside isCurrentHubMember (kind read, group-by-slug lookup, or group
// membership lookup) tag a resulting deny as DenyCauseResolutionError, while
// genuine membership and non-membership remain unchanged.
func TestAuthz_IsIndeterminate_HubMemberLookupError(t *testing.T) {
	_, s := authzTestSetup(t)
	ctx := context.Background()

	memberID := tid("hm-member")
	require.NoError(t, s.CreateUser(ctx, &store.User{
		ID: memberID, Email: "hm-member@test.com", DisplayName: "Member", Role: "member", Status: store.UserStatusActive,
	}))
	hubGroup, err := s.GetGroupBySlug(ctx, hubMembersSlug)
	require.NoError(t, err)
	require.NoError(t, s.AddGroupMember(ctx, &store.GroupMember{
		GroupID: hubGroup.ID, MemberType: store.GroupMemberTypeUser, MemberID: memberID, Role: store.GroupMemberRoleMember,
	}))

	nonMemberID := tid("hm-nonmember")
	require.NoError(t, s.CreateUser(ctx, &store.User{
		ID: nonMemberID, Email: "hm-nonmember@test.com", DisplayName: "NonMember", Role: "member", Status: store.UserStatusActive,
	}))

	saRes := Resource{Type: "gcp_service_account", ID: tid("hm-sa")}
	memberIdent := NewAuthenticatedUser(memberID, "hm-member@test.com", "Member", "member", "api")
	nonMemberIdent := NewAuthenticatedUser(nonMemberID, "hm-nonmember@test.com", "NonMember", "member", "api")

	// Control 1: current hub member is allowed.
	healthy := NewAuthzService(s, slog.Default())
	d := healthy.CheckAccess(ctx, memberIdent, saRes, ActionAssign)
	require.True(t, d.Allowed, "control: hub member allowed to assign hub-scoped SA: %s", d.Reason)
	assert.False(t, d.IsIndeterminate())

	// Control 2: non-member is denied determinately (ErrNotFound is not a fault).
	d = healthy.CheckAccess(ctx, nonMemberIdent, saRes, ActionAssign)
	require.False(t, d.Allowed)
	assert.Equal(t, DenyCause(""), d.DenyCause)
	assert.False(t, d.IsIndeterminate(), "non-member policy deny must not be indeterminate")

	t.Run("GetGroupBySlug_error", func(t *testing.T) {
		failing, _ := newAuthzLookupFaultStore(s, authzLookupFaultConfig{
			getGroupBySlugErr: errors.New("injected GetGroupBySlug failure"),
		})
		d := NewAuthzService(failing, slog.Default()).CheckAccess(ctx, memberIdent, saRes, ActionAssign)
		assert.False(t, d.Allowed)
		assert.Equal(t, DenyCauseResolutionError, d.DenyCause)
		assert.True(t, d.IsIndeterminate())
	})

	t.Run("GetGroupMembership_error", func(t *testing.T) {
		failing, _ := newAuthzLookupFaultStore(s, authzLookupFaultConfig{
			getGroupMembershipErr: errors.New("injected GetGroupMembership failure"),
		})
		d := NewAuthzService(failing, slog.Default()).CheckAccess(ctx, memberIdent, saRes, ActionAssign)
		assert.False(t, d.Allowed)
		assert.Equal(t, DenyCauseResolutionError, d.DenyCause)
		assert.True(t, d.IsIndeterminate())
	})

	t.Run("kind_read_error", func(t *testing.T) {
		// Use nonMemberIdent (which has no role bindings, so Step 3's clamp
		// does not warm kindCache). Call 1 is the account-status gate GetUser;
		// call 2 is kindForPrincipal inside isCurrentHubMember ->
		// testAdminPrincipalLive.
		failing, counts := newAuthzLookupFaultStore(s, authzLookupFaultConfig{
			getUserErr:   errors.New("injected hub-member kind read failure"),
			getUserAfter: 1,
		})
		d := NewAuthzService(failing, slog.Default()).Decide(ctx, AuthzRequest{
			Principal:  principalContextForIdentity(nonMemberIdent),
			Credential: credentialContextForIdentity(nonMemberIdent),
			Resource:   saRes,
			Action:     ActionAssign,
			Explain:    true,
		})
		assert.False(t, d.Allowed)
		assert.Equal(t, DenyCauseResolutionError, d.DenyCause)
		assert.True(t, d.IsIndeterminate())
		assert.Equal(t, int32(2), counts.getUserCalls.Load(), "must reach isCurrentHubMember's kind read (2nd GetUser call)")
		r := relationshipResult(t, d, RelationshipRuleHubMemberSAAssign)
		assert.Equal(t, "hub membership lookup failed", r.Detail)
	})
}

// TestAuthz_IsIndeterminate_ProgenySourceLookupError proves that a store or
// adapter error in progenySourceFor tags the resulting deny as
// DenyCauseResolutionError, while a missing/unshared source remains a
// determinate policy deny.
func TestAuthz_IsIndeterminate_ProgenySourceLookupError(t *testing.T) {
	f := newGoldenFixture(t)
	ctx := context.Background()

	secretID := tid("prog-fault-secret")
	require.NoError(t, f.store.CreateSecret(ctx, &store.Secret{
		ID:             secretID,
		Key:            "PROG_FAULT_KEY",
		EncryptedValue: "enc",
		Scope:          store.ScopeUser,
		ScopeID:        f.projectOwnerID,
		CreatedBy:      f.projectOwnerID,
		AllowProgeny:   true,
	}))
	unsharedID := tid("prog-unshared-secret")
	require.NoError(t, f.store.CreateSecret(ctx, &store.Secret{
		ID:             unsharedID,
		Key:            "PROG_UNSHARED_KEY",
		EncryptedValue: "enc",
		Scope:          store.ScopeUser,
		ScopeID:        f.projectOwnerID,
		CreatedBy:      f.projectOwnerID,
		AllowProgeny:   false,
	}))

	agentID := tid("prog-fault-agent")
	seedExecutionAgent(t, f.store, agentID, f.projectAlpha.ID, []string{f.projectOwnerID}, []string{f.projectOwnerID})
	agent := &agentIdentityWrapper{&AgentTokenClaims{
		Claims:    jwt.Claims{Subject: agentID},
		ProjectID: f.projectAlpha.ID,
		Ancestry:  []string{f.projectOwnerID},
		Scopes:    allRegisteredAgentScopes(),
	}}

	// Control 1: healthy store admits the opted-in progeny secret.
	d := decidePerm(f.authz, agent, Resource{Type: "secret", ID: secretID}, ActionRead, permissionProjectSecretRead, false)
	require.True(t, d.Allowed, "control: opted-in progeny secret allowed: %s", d.Reason)
	assert.False(t, d.IsIndeterminate())

	// Control 2: unshared secret is denied determinately.
	d = decidePerm(f.authz, agent, Resource{Type: "secret", ID: unsharedID}, ActionRead, permissionProjectSecretRead, false)
	require.False(t, d.Allowed)
	assert.Equal(t, DenyCause(""), d.DenyCause)
	assert.False(t, d.IsIndeterminate(), "unshared secret policy deny must not be indeterminate")

	// Fault: ListProgenySecrets returns a store error.
	failing, _ := newAuthzLookupFaultStore(f.store, authzLookupFaultConfig{
		listProgenySecretsErr: errors.New("injected ListProgenySecrets failure"),
	})
	svc := NewAuthzService(failing, slog.Default())
	d = decidePerm(svc, agent, Resource{Type: "secret", ID: secretID}, ActionRead, permissionProjectSecretRead, false)
	assert.False(t, d.Allowed)
	assert.Equal(t, DenyCauseResolutionError, d.DenyCause)
	assert.True(t, d.IsIndeterminate(), "progenySourceFor store error must be indeterminate")
}

// while checking hub-scoped SA assignment) returns
// errCeilingRelationshipLookupFault from userRelationshipAuthority and is
// recorded as DenyCauseResolutionError by walkDelegationChainWithCause.
func TestAuthz_IsIndeterminate_CeilingUserHopRelationshipLookupFault(t *testing.T) {
	f := newGoldenFixture(t)
	ctx := context.Background()

	memberID := tid("cuh-member")
	require.NoError(t, f.store.CreateUser(ctx, &store.User{
		ID: memberID, Email: "cuh-member@test.com", DisplayName: "Member", Role: "member", Status: store.UserStatusActive,
	}))
	hubGroup, err := f.store.GetGroupBySlug(ctx, hubMembersSlug)
	require.NoError(t, err)
	require.NoError(t, f.store.AddGroupMember(ctx, &store.GroupMember{
		GroupID: hubGroup.ID, MemberType: store.GroupMemberTypeUser, MemberID: memberID, Role: store.GroupMemberRoleMember,
	}))
	memberUser, err := f.store.GetUser(ctx, memberID)
	require.NoError(t, err)

	nonMemberID := tid("cuh-nonmember")
	require.NoError(t, f.store.CreateUser(ctx, &store.User{
		ID: nonMemberID, Email: "cuh-nonmember@test.com", DisplayName: "NonMember", Role: "member", Status: store.UserStatusActive,
	}))
	nonMemberUser, err := f.store.GetUser(ctx, nonMemberID)
	require.NoError(t, err)

	agentID := tid("cuh-agent")
	seedExecutionAgent(t, f.store, agentID, f.projectAlpha.ID, []string{memberID}, []string{memberID})
	nonMemberAgentID := tid("cuh-nonmember-agent")
	seedExecutionAgent(t, f.store, nonMemberAgentID, f.projectAlpha.ID, []string{nonMemberID}, []string{nonMemberID})

	saRes := Resource{Type: "gcp_service_account", ID: tid("cuh-hub-sa")}

	// Control 1: healthy store allows hub member's relationship authority.
	ok, _, err := f.authz.userRelationshipAuthority(ctx, memberUser, saRes, ActionAssign, "gcp_service_account.assign")
	require.NoError(t, err)
	assert.True(t, ok, "control: hub member holds hub-scoped SA assign")

	// Control 2: non-member fails determinately (not a lookup fault).
	ok, _, err = f.authz.userRelationshipAuthority(ctx, nonMemberUser, saRes, ActionAssign, "gcp_service_account.assign")
	require.NoError(t, err)
	assert.False(t, ok)
	var detCause DenyCause
	allowed, _, err := f.authz.walkDelegationChainWithCause(ctx, saRes, ActionAssign, "gcp_service_account.assign", nonMemberAgentID, true, store.RoleScopeProject, f.projectAlpha.ID, nil, &detCause)
	require.NoError(t, err)
	assert.False(t, allowed)
	assert.Equal(t, DenyCauseCeilingDelegatorLacksPermission, detCause)
	assert.False(t, Decision{Allowed: false, DenyCause: detCause}.IsIndeterminate())

	// Fault: GetGroupMembership fails during userRelationshipAuthority and the ceiling walk.
	failing, _ := newAuthzLookupFaultStore(f.store, authzLookupFaultConfig{
		getGroupMembershipErr: errors.New("injected ceiling hub-member GetGroupMembership failure"),
	})
	svc := NewAuthzService(failing, slog.Default())

	ok, _, err = svc.userRelationshipAuthority(ctx, memberUser, saRes, ActionAssign, "gcp_service_account.assign")
	require.ErrorIs(t, err, errCeilingRelationshipLookupFault)
	assert.False(t, ok)

	var cause DenyCause
	allowed, _, err = svc.walkDelegationChainWithCause(ctx, saRes, ActionAssign, "gcp_service_account.assign", agentID, true, store.RoleScopeProject, f.projectAlpha.ID, nil, &cause)
	require.NoError(t, err)
	assert.False(t, allowed)
	assert.Equal(t, DenyCauseResolutionError, cause)
	assert.True(t, Decision{Allowed: false, DenyCause: cause}.IsIndeterminate())
}
