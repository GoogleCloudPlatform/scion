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
	"sync/atomic"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func pureExecAgent(id, projectID string, ancestry []string) AgentIdentity {
	return pureAgentToken(id, projectID, ancestry, pureAllRegisteredAgentScopes())
}

func newPureSourceOwnerStore(base store.Store, users map[string]*store.User, agents map[string]*store.Agent, userErr map[string]bool) *hubstorefakes.HookStore {
	return &hubstorefakes.HookStore{
		Store: base,
		OnGetUser: func(ctx context.Context, id string) (*store.User, error) {
			if userErr[id] {
				return nil, errors.New("user lookup unavailable")
			}
			if u, ok := users[id]; ok {
				return u, nil
			}
			return base.GetUser(ctx, id)
		},
		OnGetAgent: func(ctx context.Context, id string) (*store.Agent, error) {
			if a, ok := agents[id]; ok {
				return a, nil
			}
			return base.GetAgent(ctx, id)
		},
	}
}

type pureLookupFaultConfig struct {
	getUserErr                   error
	getUserAfter                 int32
	getUserErrID                 string
	getAgentErr                  error
	getAgentAfter                int32
	getAgentErrID                string
	getDelegationEdgesErr        error
	getDelegationEdgesDelegateID string
	listRoleBindingsErr          error
	listRoleBindingsPrincipalID  string
	listRoleBindingsAfter        int32
}

type pureLookupFaultCounts struct {
	getUserCalls          atomic.Int32
	getAgentCalls         atomic.Int32
	listRoleBindingsCalls atomic.Int32
}

func newPureLookupFaultStore(base store.Store, cfg pureLookupFaultConfig) (*hubstorefakes.HookStore, *pureLookupFaultCounts) {
	counts := &pureLookupFaultCounts{}
	hs := &hubstorefakes.HookStore{Store: base}
	if cfg.getUserErr != nil {
		hs.OnGetUser = func(ctx context.Context, id string) (*store.User, error) {
			if cfg.getUserErrID != "" && id != cfg.getUserErrID {
				return base.GetUser(ctx, id)
			}
			n := counts.getUserCalls.Add(1)
			if cfg.getUserAfter == 0 || n > cfg.getUserAfter {
				return nil, cfg.getUserErr
			}
			return base.GetUser(ctx, id)
		}
	}
	if cfg.getAgentErr != nil {
		hs.OnGetAgent = func(ctx context.Context, id string) (*store.Agent, error) {
			if cfg.getAgentErrID != "" && id != cfg.getAgentErrID {
				return base.GetAgent(ctx, id)
			}
			n := counts.getAgentCalls.Add(1)
			if cfg.getAgentAfter == 0 || n > cfg.getAgentAfter {
				return nil, cfg.getAgentErr
			}
			return base.GetAgent(ctx, id)
		}
	}
	if cfg.getDelegationEdgesErr != nil {
		hs.OnGetDelegationEdgesForDelegate = func(ctx context.Context, dt, did string) ([]*store.DelegationEdge, error) {
			if cfg.getDelegationEdgesDelegateID == "" || did == cfg.getDelegationEdgesDelegateID {
				return nil, cfg.getDelegationEdgesErr
			}
			return base.GetDelegationEdgesForDelegate(ctx, dt, did)
		}
	}
	if cfg.listRoleBindingsErr != nil {
		hs.OnListRoleBindingsForPrincipals = func(ctx context.Context, principals []store.PrincipalRef, scopeTypes, scopeIDs []string) ([]*store.RoleBinding, error) {
			matched := cfg.listRoleBindingsPrincipalID == ""
			if !matched {
				for _, p := range principals {
					if p.ID == cfg.listRoleBindingsPrincipalID {
						matched = true
						break
					}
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

// A sharing source owned by an agent requires that agent's delegation chain
// to hold the read permission: a source agent whose user delegator has no
// role in the project supplies nothing, on point reads and in the list.
func TestRelationshipRules_AgentSourceRequiresDelegation(t *testing.T) {
	f := newPureGoldenFixture(t)
	ctx := context.Background()
	sourceUser := pureTID("q9-source-user")
	require.NoError(t, f.store.CreateUser(ctx, &store.User{ID: sourceUser, Email: "q9@golden.test", DisplayName: "q9", Role: "member", Status: "active"}))
	sourceAgent := pureTID("q9-source-agent")
	pureSeedExecutionAgent(t, f.store, sourceAgent, f.projectAlpha.ID, []string{sourceUser}, sourceUser)

	readerID := pureTID("q9-reader")
	anc := []string{f.projectOwnerID, sourceAgent}
	pureSeedExecutionAgent(t, f.store, readerID, f.projectAlpha.ID, anc, f.projectOwnerID)
	reader := pureExecAgent(readerID, f.projectAlpha.ID, anc)

	src := SharingSource{Kind: "secret", ID: "q9-src", OwnerID: sourceAgent, Policy: SharingPolicyOptInRequired, OptedIn: true}
	pureReleaseBuiltinProgenyAdapter(t, f.authz, "secret")
	require.NoError(t, f.authz.RegisterProgenyAdapter(pureFakeProgenyAdapter{kind: "secret", perms: []string{permissionProjectSecretRead}, sources: []SharingSource{src}}))

	check := func(want bool) {
		t.Helper()
		d := pureDecidePerm(f.authz, reader, Resource{Type: "secret", ID: src.ID}, ActionRead, permissionProjectSecretRead, true)
		assert.Equal(t, want, d.Allowed, "reason %q", d.Reason)
		if !want {
			assert.Equal(t, RelationshipRejectSourceInactive, pureRelationshipResult(t, d, RelationshipRuleProgeny).RejectedBy)
		}
		pred := f.authz.ProgenyListPredicate(ctx, f.authz.principalContext(reader), "secret")
		assert.Equal(t, want, pred.Matches(src), "list predicate agrees")
	}
	check(false)

	pureCreateUser(t, f.store, sourceUser, "q9@golden.test", f.projectAlpha.ID, store.ProjectRoleOwner)
	check(true)
}

// Kinds served by the built-in store adapter cannot be registered unless a
// test releases the built-in adapter first.
func TestRegisterProgenyAdapter_BuiltinKindsRefused(t *testing.T) {
	authz := newPureAuthz(&hubstorefakes.HookStore{})
	for kind := range progenyOptInKinds {
		err := authz.RegisterProgenyAdapter(pureFakeProgenyAdapter{kind: kind, perms: []string{permissionProjectSecretRead}})
		assert.ErrorIs(t, err, errProgenyAdapter, "kind %q", kind)
		adapter, _ := authz.progenyAdapter(kind)
		_, isStore := adapter.(storeProgenyAdapter)
		assert.True(t, isStore, "kind %q keeps the built-in store adapter", kind)
	}
	pureReleaseBuiltinProgenyAdapter(t, authz, "secret")
	require.NoError(t, authz.RegisterProgenyAdapter(pureFakeProgenyAdapter{kind: "secret", perms: []string{permissionProjectSecretRead}}))
	adapter, _ := authz.progenyAdapter("secret")
	_, isFake := adapter.(pureFakeProgenyAdapter)
	assert.True(t, isFake)
}

// A registered adapter replaces the built-in store adapter for its kind.
// Opted-in sources of an active owner are readable; others are not; a
// lookup error denies.
func TestProgenyAdapter_RegisteredSourcesDecide(t *testing.T) {
	f := newPureGoldenFixture(t)
	pureSeedExecutionAgent(t, f.store, pureTID("relrule-adapter-agent"), f.projectAlpha.ID, []string{f.projectOwnerID}, f.projectOwnerID)
	agent := pureAgentToken(pureTID("relrule-adapter-agent"), f.projectAlpha.ID, []string{f.projectOwnerID}, pureAllRegisteredAgentScopes())
	adapter := pureFakeProgenyAdapter{kind: "secret", perms: []string{permissionProjectSecretRead}, sources: []SharingSource{
		{Kind: "secret", ID: "opted", OwnerID: f.projectOwnerID, Policy: SharingPolicyOptInRequired, OptedIn: true},
		{Kind: "secret", ID: "not-opted", OwnerID: f.projectOwnerID, Policy: SharingPolicyOptInRequired},
	}}
	pureReleaseBuiltinProgenyAdapter(t, f.authz, "secret")
	require.NoError(t, f.authz.RegisterProgenyAdapter(adapter))

	d := pureDecidePerm(f.authz, agent, Resource{Type: "secret", ID: "opted"}, ActionRead, permissionProjectSecretRead, false)
	assert.True(t, d.Allowed, "reason %q", d.Reason)
	d = pureDecidePerm(f.authz, agent, Resource{Type: "secret", ID: "not-opted"}, ActionRead, permissionProjectSecretRead, true)
	assert.False(t, d.Allowed)
	assert.Equal(t, RelationshipRejectFact, pureRelationshipResult(t, d, RelationshipRuleProgeny).RejectedBy)

}

// A sharing-source lookup failure rejects the progeny candidate at the
// fact stage, with an active owner and every other stage satisfied.
func TestProgenyAdapter_SourcesErrorRejectsAtFactStage(t *testing.T) {
	f := newPureGoldenFixture(t)
	pureSeedExecutionAgent(t, f.store, pureTID("relrule-adapter-err-agent"), f.projectAlpha.ID, []string{f.projectOwnerID}, f.projectOwnerID)
	agent := pureAgentToken(pureTID("relrule-adapter-err-agent"), f.projectAlpha.ID, []string{f.projectOwnerID}, pureAllRegisteredAgentScopes())
	owner, err := f.store.GetUser(context.Background(), f.projectOwnerID)
	require.NoError(t, err)
	require.Equal(t, store.UserStatusActive, owner.Status, "the source owner is active")

	pureReleaseBuiltinProgenyAdapter(t, f.authz, "secret")
	require.NoError(t, f.authz.RegisterProgenyAdapter(pureFakeProgenyAdapter{
		kind: "secret", perms: []string{permissionProjectSecretRead}, err: errors.New("unavailable"),
	}))
	d := pureDecidePerm(f.authz, agent, Resource{Type: "secret", ID: f.secretID}, ActionRead, permissionProjectSecretRead, true)
	assert.False(t, d.Allowed, "reason %q", d.Reason)
	r := pureRelationshipResult(t, d, RelationshipRuleProgeny)
	assert.False(t, r.Accepted)
	assert.Equal(t, RelationshipRejectFact, r.RejectedBy)
	assert.Equal(t, "sharing-source lookup failed", r.Detail)

	d = pureDecidePerm(f.authz, agent, Resource{Type: "secret", ID: f.secretID}, ActionRead, permissionProjectSecretRead, false)
	assert.False(t, d.Allowed, "reason %q", d.Reason)
}

// List filtering and point reads agree for every fixture source.
func TestProgeny_ListAndPointReadConsistent(t *testing.T) {
	f := newPureGoldenFixture(t)
	suspendedID := pureTID("relrule-suspended-owner")
	require.NoError(t, f.store.CreateUser(context.Background(), &store.User{
		ID: suspendedID, Email: "suspended@relrule.test", DisplayName: "s", Role: "member", Status: "suspended",
	}))
	pureSeedExecutionAgent(t, f.store, pureTID("relrule-consistency-agent"), f.projectAlpha.ID, []string{f.projectOwnerID, suspendedID}, f.projectOwnerID)
	agent := pureAgentToken(pureTID("relrule-consistency-agent"), f.projectAlpha.ID, []string{f.projectOwnerID, suspendedID}, pureAllRegisteredAgentScopes())
	sources := []SharingSource{
		{Kind: "secret", ID: "s-opted", OwnerID: f.projectOwnerID, Policy: SharingPolicyOptInRequired, OptedIn: true},
		{Kind: "secret", ID: "s-not-opted", OwnerID: f.projectOwnerID, Policy: SharingPolicyOptInRequired},
		{Kind: "secret", ID: "s-foreign", OwnerID: f.memberNoneID, Policy: SharingPolicyOptInRequired, OptedIn: true},
		{Kind: "secret", ID: "s-suspended", OwnerID: suspendedID, Policy: SharingPolicyOptInRequired, OptedIn: true},
		// Secrets are shared only through an opt-in, whatever policy the
		// adapter declares.
		{Kind: "secret", ID: "s-origin", OwnerID: f.projectOwnerID, Policy: SharingPolicyOriginDescendants, OptedIn: true},
		{Kind: "secret", ID: "s-unknown-policy", OwnerID: f.projectOwnerID, Policy: SharingPolicy("other"), OptedIn: true},
	}
	pureReleaseBuiltinProgenyAdapter(t, f.authz, "secret")
	require.NoError(t, f.authz.RegisterProgenyAdapter(pureFakeProgenyAdapter{kind: "secret", perms: []string{permissionProjectSecretRead}, sources: sources}))

	ctx := context.Background()
	principal := f.authz.principalContext(agent)
	pred := f.authz.ProgenyListPredicate(ctx, principal, "secret")
	want := map[string]bool{"s-opted": true}
	for _, src := range sources {
		listed := pred.Matches(src)
		point := pureDecidePerm(f.authz, agent, Resource{Type: "secret", ID: src.ID}, ActionRead, permissionProjectSecretRead, false).Allowed
		assert.Equal(t, listed, point, "source %s: list and point read disagree", src.ID)
		assert.Equal(t, want[src.ID], listed, "source %s", src.ID)
		assert.Equal(t, listed, f.authz.EvaluateProgeny(ctx, principal, src), "source %s", src.ID)
	}

	// An unattested principal gets a predicate that matches nothing.
	fed := pureFederatedAgent(pureTID("relrule-cons-fed"), f.projectBeta.ID,
		[]string{f.projectOwnerID}, pureAllRegisteredAgentScopes())
	fedPred := f.authz.ProgenyListPredicate(ctx, f.authz.principalContext(fed), "secret")
	for _, src := range sources {
		assert.False(t, fedPred.Matches(src), "source %s", src.ID)
		assert.False(t, pureDecidePerm(f.authz, fed, Resource{Type: "secret", ID: src.ID}, ActionRead, permissionProjectSecretRead, false).Allowed)
	}

	// Origin-descendants sharing, on a kind that is not pinned to opt-in:
	// the predicate shares a source owned by the origin user and not one
	// owned by a later member of the chain. The kind has no progeny policy
	// row, so list filtering and point reads both admit nothing.
	origin := []SharingSource{
		{Kind: "template", ID: "t-origin", OwnerID: f.projectOwnerID, Policy: SharingPolicyOriginDescendants},
		{Kind: "template", ID: "t-origin-mid", OwnerID: suspendedID, Policy: SharingPolicyOriginDescendants},
	}
	shape := ProgenyPredicate{Kind: "template", AttestedAncestry: agent.Ancestry()}
	assert.True(t, shape.shared(origin[0]))
	assert.False(t, shape.shared(origin[1]))
	require.NoError(t, f.authz.RegisterProgenyAdapter(pureFakeProgenyAdapter{kind: "template", perms: []string{"template.read"}, sources: origin}))
	tplPred := f.authz.ProgenyListPredicate(ctx, principal, "template")
	for _, src := range origin {
		listed := tplPred.Matches(src)
		point := pureDecidePerm(f.authz, agent, Resource{Type: "template", ID: src.ID}, ActionRead, "template.read", false).Allowed
		assert.Equal(t, listed, point, "source %s: list and point read disagree", src.ID)
		assert.False(t, listed, "source %s: no progeny row for template", src.ID)
	}
}

// Through Decide, an owner lookup error and an agent-owned source whose
// root user is suspended each reject the progeny candidate as
// source_inactive, while the active controls are admitted.
func TestRelationshipRules_ProgenySourceOwnerLookupAndAgentOwner(t *testing.T) {
	f := newPureGoldenFixture(t)
	ctx := context.Background()
	activeRoot := f.projectOwnerID
	suspendedRoot := pureTID("srcdec-root-suspended")
	lookupErrOwner := pureTID("srcdec-owner-error")
	okAgent := pureTID("srcdec-agent-ok")
	suspAgent := pureTID("srcdec-agent-root-susp")
	st := newPureSourceOwnerStore(
		f.store,
		map[string]*store.User{suspendedRoot: {ID: suspendedRoot, Status: "suspended"}},
		map[string]*store.Agent{
			okAgent:   {ID: okAgent, ProjectID: f.projectAlpha.ID, Ancestry: []string{activeRoot, okAgent}},
			suspAgent: {ID: suspAgent, Ancestry: []string{suspendedRoot, suspAgent}},
		},
		map[string]bool{lookupErrOwner: true},
	)
	authz := newPureAuthz(st)
	pureReleaseBuiltinProgenyAdapter(t, authz, "secret")
	optIn := func(id, owner string) SharingSource {
		return SharingSource{Kind: "secret", ID: id, OwnerID: owner, Policy: SharingPolicyOptInRequired, OptedIn: true}
	}
	require.NoError(t, authz.RegisterProgenyAdapter(pureFakeProgenyAdapter{kind: "secret", perms: []string{permissionProjectSecretRead}, sources: []SharingSource{
		optIn("s-user-ok", activeRoot),
		optIn("s-user-error", lookupErrOwner),
		optIn("s-agent-ok", okAgent),
		optIn("s-agent-root-susp", suspAgent),
	}}))
	pureSeedExecutionAgent(t, f.store, pureTID("srcdec-reader"), f.projectAlpha.ID,
		[]string{activeRoot, lookupErrOwner, okAgent, suspAgent}, activeRoot)
	reader := pureAgentToken(pureTID("srcdec-reader"), f.projectAlpha.ID, []string{activeRoot, lookupErrOwner, okAgent, suspAgent}, pureAllRegisteredAgentScopes())
	principal := f.authz.principalContext(reader)
	pred := authz.ProgenyListPredicate(ctx, principal, "secret")

	for _, tc := range []struct {
		id, detail string
		allowed    bool
	}{
		{"s-user-ok", "", true},
		{"s-user-error", "sharing source owner lookup failed", false},
		{"s-agent-ok", "", true},
		{"s-agent-root-susp", "sharing source owner agent's root user is not active", false},
	} {
		t.Run(tc.id, func(t *testing.T) {
			res := Resource{Type: "secret", ID: tc.id}
			d := pureDecidePerm(authz, reader, res, ActionRead, permissionProjectSecretRead, true)
			assert.Equal(t, tc.allowed, d.Allowed, "reason %q", d.Reason)
			r := pureRelationshipResult(t, d, RelationshipRuleProgeny)
			if tc.allowed {
				assert.True(t, r.Accepted)
			} else {
				assert.Equal(t, "relationship grant restricted by source_inactive", d.Reason)
				assert.Equal(t, RelationshipRejectSourceInactive, r.RejectedBy)
				assert.Equal(t, tc.detail, r.Detail)
			}
			assert.Equal(t, tc.allowed, pureDecidePerm(authz, reader, res, ActionRead, permissionProjectSecretRead, false).Allowed)
			assert.Equal(t, tc.allowed, pred.Matches(optIn(tc.id, map[string]string{
				"s-user-ok": activeRoot, "s-user-error": lookupErrOwner, "s-agent-ok": okAgent, "s-agent-root-susp": suspAgent,
			}[tc.id])), "list predicate agrees")
		})
	}
}

// --- progeny list/point parity for registered kinds ---

// A kind with a registered adapter gets a progeny candidate on the point
// path, so point reads and ProgenyListPredicate evaluate the same kinds.
// The candidate carries the requested permission only when the adapter
// serves it.
func TestProgeny_RegisteredKindListAndPointParity(t *testing.T) {
	f := newPureGoldenFixture(t)
	ctx := context.Background()
	agent := pureAgentToken(pureTID("relrule-regkind-agent"), f.projectBeta.ID, []string{f.projectOwnerID}, pureAllRegisteredAgentScopes())
	principal := f.authz.principalContext(agent)

	// No adapter for the kind: no progeny candidate.
	d := pureDecidePerm(f.authz, agent, Resource{Type: "template", ID: "t-opted"}, ActionRead, "template.read", true)
	require.NotNil(t, d.Provenance)
	for _, r := range d.Provenance.Relationships {
		assert.NotEqual(t, RelationshipRuleProgeny, r.Rule)
	}

	sources := []SharingSource{
		{Kind: "template", ID: "t-opted", OwnerID: f.projectOwnerID, Policy: SharingPolicyOptInRequired, OptedIn: true},
		{Kind: "template", ID: "t-not-opted", OwnerID: f.projectOwnerID, Policy: SharingPolicyOptInRequired},
	}
	require.NoError(t, f.authz.RegisterProgenyAdapter(pureFakeProgenyAdapter{kind: "template", perms: []string{"template.read"}, sources: sources}))
	pred := f.authz.ProgenyListPredicate(ctx, principal, "template")
	for _, src := range sources {
		d := pureDecidePerm(f.authz, agent, Resource{Type: "template", ID: src.ID}, ActionRead, "template.read", true)
		r := pureRelationshipResult(t, d, RelationshipRuleProgeny)
		assert.Equal(t, RelationshipRejectPolicy, r.RejectedBy, "source %s: template has no progeny row", src.ID)
		assert.Equal(t, pred.Matches(src), d.Allowed, "source %s: list and point read disagree", src.ID)
		assert.False(t, d.Allowed, "source %s", src.ID)
	}

	// A permission the adapter does not serve is rejected at the fact
	// stage, and the list predicate for the kind matches nothing.
	other := newPureGoldenFixture(t)
	pureReleaseBuiltinProgenyAdapter(t, other.authz, "secret")
	secretSrc := SharingSource{Kind: "secret", ID: other.secretID, OwnerID: other.projectOwnerID, Policy: SharingPolicyOptInRequired, OptedIn: true}
	require.NoError(t, other.authz.RegisterProgenyAdapter(pureFakeProgenyAdapter{kind: "secret", perms: []string{"skill.read"}, sources: []SharingSource{secretSrc}}))
	pureSeedExecutionAgent(t, other.store, pureTID("relrule-regkind-agent-2"), other.projectAlpha.ID, []string{other.projectOwnerID}, other.projectOwnerID)
	otherAgent := pureAgentToken(pureTID("relrule-regkind-agent-2"), other.projectAlpha.ID, []string{other.projectOwnerID}, pureAllRegisteredAgentScopes())
	d = pureDecidePerm(other.authz, otherAgent, Resource{Type: "secret", ID: other.secretID}, ActionRead, permissionProjectSecretRead, true)
	assert.False(t, d.Allowed, "reason %q", d.Reason)
	r := pureRelationshipResult(t, d, RelationshipRuleProgeny)
	assert.Equal(t, RelationshipRejectFact, r.RejectedBy)
	assert.Equal(t, "permission is not served by the sharing-source adapter", r.Detail)
	assert.False(t, other.authz.ProgenyListPredicate(ctx, f.authz.principalContext(otherAgent), "secret").Matches(secretSrc))
}

// changingPermsProgenyAdapter returns its perms slice itself, so a test
// can change the set the adapter reports after registration.
type pureChangingPermsProgenyAdapter struct {
	pureFakeProgenyAdapter
}

func (a *pureChangingPermsProgenyAdapter) ReadPermissions() []string { return a.perms }

// The read permissions validated at registration are the ones decisions
// use. An adapter that reports a different set after registration does not
// change the point or the list decision.
func TestProgeny_ReadPermissionsFixedAtRegistration(t *testing.T) {
	ctx := context.Background()
	newAgent := func(f *pureGoldenFixture, name string) AgentIdentity {
		return pureAgentToken(pureTID(name), f.projectAlpha.ID, []string{f.projectOwnerID}, pureAllRegisteredAgentScopes())
	}

	t.Run("registered set keeps serving", func(t *testing.T) {
		f := newPureGoldenFixture(t)
		agent := newAgent(f, "relrule-fixedperms-agent")
		pureSeedExecutionAgent(t, f.store, pureTID("relrule-fixedperms-agent"), f.projectAlpha.ID, []string{f.projectOwnerID}, f.projectOwnerID)
		src := SharingSource{Kind: "secret", ID: "fixed-opted", OwnerID: f.projectOwnerID, Policy: SharingPolicyOptInRequired, OptedIn: true}
		adapter := &pureChangingPermsProgenyAdapter{pureFakeProgenyAdapter{
			kind: "secret", perms: []string{permissionProjectSecretRead}, sources: []SharingSource{src},
		}}
		pureReleaseBuiltinProgenyAdapter(t, f.authz, "secret")
		require.NoError(t, f.authz.RegisterProgenyAdapter(adapter))
		// Change the reported set in place and by replacement.
		adapter.perms[0] = "skill.read"
		adapter.perms = []string{"skill.read"}

		d := pureDecidePerm(f.authz, agent, Resource{Type: "secret", ID: src.ID}, ActionRead, permissionProjectSecretRead, true)
		assert.True(t, d.Allowed, "point read uses the registered set; reason %q", d.Reason)
		assert.True(t, f.authz.ProgenyListPredicate(ctx, f.authz.principalContext(agent), "secret").Matches(src),
			"list predicate uses the registered set")
	})

	t.Run("later set is not served", func(t *testing.T) {
		f := newPureGoldenFixture(t)
		agent := newAgent(f, "relrule-fixedperms-agent-2")
		pureSeedExecutionAgent(t, f.store, pureTID("relrule-fixedperms-agent-2"), f.projectAlpha.ID, []string{f.projectOwnerID}, f.projectOwnerID)
		src := SharingSource{Kind: "secret", ID: "fixed-opted-2", OwnerID: f.projectOwnerID, Policy: SharingPolicyOptInRequired, OptedIn: true}
		adapter := &pureChangingPermsProgenyAdapter{pureFakeProgenyAdapter{
			kind: "secret", perms: []string{"skill.read"}, sources: []SharingSource{src},
		}}
		pureReleaseBuiltinProgenyAdapter(t, f.authz, "secret")
		require.NoError(t, f.authz.RegisterProgenyAdapter(adapter))
		adapter.perms[0] = permissionProjectSecretRead
		adapter.perms = []string{permissionProjectSecretRead}

		d := pureDecidePerm(f.authz, agent, Resource{Type: "secret", ID: src.ID}, ActionRead, permissionProjectSecretRead, true)
		assert.False(t, d.Allowed, "reason %q", d.Reason)
		r := pureRelationshipResult(t, d, RelationshipRuleProgeny)
		assert.Equal(t, RelationshipRejectFact, r.RejectedBy)
		assert.Equal(t, "permission is not served by the sharing-source adapter", r.Detail)
		assert.False(t, f.authz.ProgenyListPredicate(ctx, f.authz.principalContext(agent), "secret").Matches(src))
	})
}

// --- Actor and Purpose on every decision ---

// TestAuthz_IsIndeterminate_RelationshipSourceActiveLookupError proves that
// store errors in relationshipSourceActive (user owner lookup, agent owner
// lookup, or agent owner's root user lookup) tag the resulting deny as
// DenyCauseResolutionError, while inactive/missing owners remain determinate
// policy denies.
func TestAuthz_IsIndeterminate_RelationshipSourceActiveLookupError(t *testing.T) {
	f := newPureGoldenFixture(t)
	ctx := context.Background()

	activeRoot := f.projectOwnerID
	suspendedRoot := pureTID("rsa-susp-root")
	require.NoError(t, f.store.CreateUser(ctx, &store.User{
		ID: suspendedRoot, Email: "rsa-susp@test.com", DisplayName: "Susp", Role: "member", Status: store.UserStatusSuspended,
	}))
	ownerAgentID := pureTID("rsa-owner-agent")
	pureSeedExecutionAgent(t, f.store, ownerAgentID, f.projectAlpha.ID, []string{activeRoot}, activeRoot)

	missingOwnerID := pureTID("rsa-missing-owner")
	readerID := pureTID("rsa-reader-agent")
	ancestry := []string{activeRoot, suspendedRoot, ownerAgentID, missingOwnerID}
	pureSeedExecutionAgent(t, f.store, readerID, f.projectAlpha.ID, ancestry, activeRoot)
	reader := pureAgentToken(readerID, f.projectAlpha.ID, ancestry, pureAllRegisteredAgentScopes())

	optIn := func(id, owner string) SharingSource {
		return SharingSource{Kind: "secret", ID: id, OwnerID: owner, Policy: SharingPolicyOptInRequired, OptedIn: true}
	}
	sources := []SharingSource{
		optIn("rsa-s-active-user", activeRoot),
		optIn("rsa-s-susp-user", suspendedRoot),
		optIn("rsa-s-missing", missingOwnerID),
		optIn("rsa-s-agent", ownerAgentID),
	}
	newSvc := func(st store.Store) *AuthzService {
		svc := newPureAuthz(st)
		pureReleaseBuiltinProgenyAdapter(t, svc, "secret")
		require.NoError(t, svc.RegisterProgenyAdapter(pureFakeProgenyAdapter{
			kind:    "secret",
			perms:   []string{permissionProjectSecretRead},
			sources: sources,
		}))
		return svc
	}

	healthy := newSvc(f.store)

	// Control 1: active user owner is allowed.
	d := pureDecidePerm(healthy, reader, Resource{Type: "secret", ID: "rsa-s-active-user"}, ActionRead, permissionProjectSecretRead, false)
	require.True(t, d.Allowed, "control: active user owner allowed: %s", d.Reason)
	assert.False(t, d.IsIndeterminate())

	// Control 2: suspended user owner is denied determinately.
	d = pureDecidePerm(healthy, reader, Resource{Type: "secret", ID: "rsa-s-susp-user"}, ActionRead, permissionProjectSecretRead, false)
	require.False(t, d.Allowed)
	assert.Equal(t, DenyCause(""), d.DenyCause)
	assert.False(t, d.IsIndeterminate(), "suspended owner must not be indeterminate")

	// Control 3: missing owner (ErrNotFound on both GetUser and GetAgent) is denied determinately.
	d = pureDecidePerm(healthy, reader, Resource{Type: "secret", ID: "rsa-s-missing"}, ActionRead, permissionProjectSecretRead, false)
	require.False(t, d.Allowed)
	assert.Equal(t, DenyCause(""), d.DenyCause)
	assert.False(t, d.IsIndeterminate(), "missing owner must not be indeterminate")

	t.Run("user_owner_GetUser_error", func(t *testing.T) {
		// Fail GetUser for activeRoot strictly after execution-project's check.
		// Using a dedicated user owner ID avoids interfering with execution-project's
		// lookup of ancestry[0] (activeRoot).
		errUserID := pureTID("rsa-err-user")
		require.NoError(t, f.store.CreateUser(ctx, &store.User{
			ID: errUserID, Email: "rsa-err@test.com", DisplayName: "ErrUser", Role: "member", Status: store.UserStatusActive,
		}))
		reader2ID := pureTID("rsa-reader-2")
		pureSeedExecutionAgent(t, f.store, reader2ID, f.projectAlpha.ID, []string{activeRoot, errUserID}, activeRoot)
		reader2 := pureAgentToken(reader2ID, f.projectAlpha.ID, []string{activeRoot, errUserID}, pureAllRegisteredAgentScopes())
		failing, _ := newPureLookupFaultStore(f.store, pureLookupFaultConfig{
			getUserErr:   errors.New("injected source user GetUser failure"),
			getUserErrID: errUserID,
		})
		svc := newPureAuthz(failing)
		pureReleaseBuiltinProgenyAdapter(t, svc, "secret")
		require.NoError(t, svc.RegisterProgenyAdapter(pureFakeProgenyAdapter{
			kind:    "secret",
			perms:   []string{permissionProjectSecretRead},
			sources: []SharingSource{optIn("rsa-s-err-user", errUserID)},
		}))
		d := pureDecidePerm(svc, reader2, Resource{Type: "secret", ID: "rsa-s-err-user"}, ActionRead, permissionProjectSecretRead, false)
		assert.False(t, d.Allowed)
		assert.Equal(t, DenyCauseResolutionError, d.DenyCause)
		assert.True(t, d.IsIndeterminate())
	})

	t.Run("agent_owner_GetAgent_error", func(t *testing.T) {
		failing, _ := newPureLookupFaultStore(f.store, pureLookupFaultConfig{
			getAgentErr:   errors.New("injected source agent GetAgent failure"),
			getAgentErrID: ownerAgentID,
		})
		svc := newSvc(failing)
		d := pureDecidePerm(svc, reader, Resource{Type: "secret", ID: "rsa-s-agent"}, ActionRead, permissionProjectSecretRead, false)
		assert.False(t, d.Allowed)
		assert.Equal(t, DenyCauseResolutionError, d.DenyCause)
		assert.True(t, d.IsIndeterminate())
	})

	t.Run("agent_owner_root_GetUser_error", func(t *testing.T) {
		// Create an agent owner whose Ancestry[0] is a separate root user ID so
		// failing GetUser for that root ID does not fail the reader's execution-project
		// check (which checks reader's Ancestry[0] = activeRoot).
		agentRootID := pureTID("rsa-agent-root")
		require.NoError(t, f.store.CreateUser(ctx, &store.User{
			ID: agentRootID, Email: "rsa-agent-root@test.com", DisplayName: "AgentRoot", Role: "member", Status: store.UserStatusActive,
		}))
		ownerAgent2ID := pureTID("rsa-owner-agent-2")
		pureSeedExecutionAgent(t, f.store, ownerAgent2ID, f.projectAlpha.ID, []string{agentRootID}, agentRootID)
		reader3ID := pureTID("rsa-reader-3")
		pureSeedExecutionAgent(t, f.store, reader3ID, f.projectAlpha.ID, []string{activeRoot, ownerAgent2ID}, activeRoot)
		reader3 := pureAgentToken(reader3ID, f.projectAlpha.ID, []string{activeRoot, ownerAgent2ID}, pureAllRegisteredAgentScopes())
		failing, _ := newPureLookupFaultStore(f.store, pureLookupFaultConfig{
			getUserErr:   errors.New("injected agent root GetUser failure"),
			getUserErrID: agentRootID,
		})
		svc := newPureAuthz(failing)
		pureReleaseBuiltinProgenyAdapter(t, svc, "secret")
		require.NoError(t, svc.RegisterProgenyAdapter(pureFakeProgenyAdapter{
			kind:    "secret",
			perms:   []string{permissionProjectSecretRead},
			sources: []SharingSource{optIn("rsa-s-agent-root-err", ownerAgent2ID)},
		}))
		d := pureDecidePerm(svc, reader3, Resource{Type: "secret", ID: "rsa-s-agent-root-err"}, ActionRead, permissionProjectSecretRead, false)
		assert.False(t, d.Allowed)
		assert.Equal(t, DenyCauseResolutionError, d.DenyCause)
		assert.True(t, d.IsIndeterminate())
	})
}

// TestAuthz_IsIndeterminate_RelationshipSourceDelegationLookupError proves
// that store errors inside relationshipSourceDelegationHolds (stage 4:
// GetAgent or walkDelegationChainWithCause on an agent-owned sharing source)
// produce DenyCauseResolutionError / IsIndeterminate()==true, while a genuine
// missing-permission deny remains determinate.
func TestAuthz_IsIndeterminate_RelationshipSourceDelegationLookupError(t *testing.T) {
	f := newPureGoldenFixture(t)
	ctx := context.Background()

	activeRoot := f.projectOwnerID
	// Agent owner delegated by activeRoot (holds project.secret_read in projectAlpha).
	okAgentID := pureTID("rsd-owner-agent-ok")
	pureSeedExecutionAgent(t, f.store, okAgentID, f.projectAlpha.ID, []string{activeRoot}, activeRoot)

	// Agent owner whose delegator lacks project.secret_read (visitor/unprivileged user).
	noPermUserID := pureTID("rsd-noperm-user")
	require.NoError(t, f.store.CreateUser(ctx, &store.User{
		ID: noPermUserID, Email: "rsd-noperm@test.com", DisplayName: "NoPerm", Role: "member", Status: store.UserStatusActive,
	}))
	noPermAgentID := pureTID("rsd-owner-agent-noperm")
	pureSeedExecutionAgent(t, f.store, noPermAgentID, f.projectAlpha.ID, []string{noPermUserID}, noPermUserID)

	readerID := pureTID("rsd-reader-agent")
	ancestry := []string{activeRoot, okAgentID, noPermAgentID}
	pureSeedExecutionAgent(t, f.store, readerID, f.projectAlpha.ID, ancestry, activeRoot)
	reader := pureAgentToken(readerID, f.projectAlpha.ID, ancestry, pureAllRegisteredAgentScopes())

	optIn := func(id, owner string) SharingSource {
		return SharingSource{Kind: "secret", ID: id, OwnerID: owner, Policy: SharingPolicyOptInRequired, OptedIn: true}
	}
	newSvc := func(st store.Store) *AuthzService {
		svc := newPureAuthz(st)
		pureReleaseBuiltinProgenyAdapter(t, svc, "secret")
		require.NoError(t, svc.RegisterProgenyAdapter(pureFakeProgenyAdapter{
			kind:  "secret",
			perms: []string{permissionProjectSecretRead},
			sources: []SharingSource{
				optIn("rsd-s-ok", okAgentID),
				optIn("rsd-s-noperm", noPermAgentID),
			},
		}))
		return svc
	}

	healthy := newSvc(f.store)

	// Control 1: agent owner whose delegation holds permission is allowed.
	d := pureDecidePerm(healthy, reader, Resource{Type: "secret", ID: "rsd-s-ok"}, ActionRead, permissionProjectSecretRead, false)
	require.True(t, d.Allowed, "control: agent owner with delegation allowed: %s", d.Reason)
	assert.False(t, d.IsIndeterminate())

	// Control 2: agent owner whose delegation lacks permission is denied determinately.
	d = pureDecidePerm(healthy, reader, Resource{Type: "secret", ID: "rsd-s-noperm"}, ActionRead, permissionProjectSecretRead, false)
	require.False(t, d.Allowed)
	assert.Equal(t, DenyCause(""), d.DenyCause)
	assert.False(t, d.IsIndeterminate(), "delegator lacking permission must not be indeterminate")

	t.Run("walkDelegationChain_store_error", func(t *testing.T) {
		failing, _ := newPureLookupFaultStore(f.store, pureLookupFaultConfig{
			getDelegationEdgesErr:        errors.New("injected GetDelegationEdgesForDelegate failure"),
			getDelegationEdgesDelegateID: okAgentID,
		})
		svc := newSvc(failing)
		d := pureDecidePerm(svc, reader, Resource{Type: "secret", ID: "rsd-s-ok"}, ActionRead, permissionProjectSecretRead, true)
		assert.False(t, d.Allowed)
		assert.Equal(t, DenyCauseResolutionError, d.DenyCause)
		assert.True(t, d.IsIndeterminate())
		r := pureRelationshipResult(t, d, RelationshipRuleProgeny)
		assert.Equal(t, "sharing source owner agent delegation lookup failed", r.Detail)
	})

	t.Run("GetAgent_store_error", func(t *testing.T) {
		// Call 1 is relationshipSourceActive's GetAgent(okAgentID) (succeeds);
		// call 2 is relationshipSourceDelegationHolds's GetAgent(okAgentID) (fails).
		failing, counts := newPureLookupFaultStore(f.store, pureLookupFaultConfig{
			getAgentErr:   errors.New("injected delegation-holds GetAgent failure"),
			getAgentErrID: okAgentID,
			getAgentAfter: 1,
		})
		svc := newSvc(failing)
		d := pureDecidePerm(svc, reader, Resource{Type: "secret", ID: "rsd-s-ok"}, ActionRead, permissionProjectSecretRead, true)
		assert.False(t, d.Allowed)
		assert.Equal(t, DenyCauseResolutionError, d.DenyCause)
		assert.True(t, d.IsIndeterminate())
		assert.Equal(t, int32(2), counts.getAgentCalls.Load(), "must succeed in relationshipSourceActive (call 1) and fail in relationshipSourceDelegationHolds (call 2)")
		r := pureRelationshipResult(t, d, RelationshipRuleProgeny)
		assert.Equal(t, "sharing source owner agent lookup failed", r.Detail)
	})

	t.Run("walkDelegationChain_cause_tagged_fault", func(t *testing.T) {
		// Exercises the cause-tagged branch in relationshipSourceDelegationHolds
		// where walkDelegationChainWithCause returns (false, reason, nil) with
		// cause == DenyCauseResolutionError (a user delegator's owner-relationship
		// stage-2c project-access lookup fault -> errCeilingProjectAccessFault).
		pureWithTestProgenyPolicyRow(t, "template", "template.read")

		relOwnerUserID := pureTID("rsd-relowner-user")
		require.NoError(t, f.store.CreateUser(ctx, &store.User{
			ID: relOwnerUserID, Email: "rsd-relowner@test.com", DisplayName: "RelOwner", Role: "member", Status: store.UserStatusActive,
		}))
		relOwnerAgentID := pureTID("rsd-relowner-agent")
		pureSeedExecutionAgent(t, f.store, relOwnerAgentID, f.projectBeta.ID, []string{relOwnerUserID}, relOwnerUserID)

		tmplReaderID := pureTID("rsd-tmpl-reader")
		tmplAncestry := []string{activeRoot, relOwnerAgentID}
		pureSeedExecutionAgent(t, f.store, tmplReaderID, f.projectAlpha.ID, tmplAncestry, activeRoot)
		tmplReader := pureAgentToken(tmplReaderID, f.projectAlpha.ID, tmplAncestry, pureAllRegisteredAgentScopes())

		tmplRes := Resource{
			Type:       "template",
			ID:         "rsd-t-owner",
			ParentType: "project",
			ParentID:   f.projectBeta.ID,
			ScopeKind:  "project",
			OwnerID:    relOwnerUserID,
		}
		// Calls 1-3 for relOwnerUserID are IsSystemAdmin, project-scope
		// getEffectivePermissions, and system-scope getEffectivePermissions in
		// evaluateUserDelegatorAuthority (all succeed with 0 bindings so it
		// falls through to userRelationshipAuthority); call 4 is stage 2c
		// ProjectTargetAdmission for the owner candidate (fails ->
		// errCeilingProjectAccessFault -> walk returns err=nil,
		// cause=DenyCauseResolutionError).
		failing, counts := newPureLookupFaultStore(f.store, pureLookupFaultConfig{
			listRoleBindingsErr:         errors.New("injected delegator project-access binding failure"),
			listRoleBindingsPrincipalID: relOwnerUserID,
			listRoleBindingsAfter:       3,
		})
		svc := newPureAuthz(failing)
		require.NoError(t, svc.RegisterProgenyAdapter(pureFakeProgenyAdapter{
			kind:  "template",
			perms: []string{"template.read"},
			sources: []SharingSource{{
				Kind:    "template",
				ID:      tmplRes.ID,
				OwnerID: relOwnerAgentID,
				Policy:  SharingPolicyOptInRequired,
				OptedIn: true,
			}},
		}))

		d := pureDecidePerm(svc, tmplReader, tmplRes, ActionRead, "template.read", true)
		assert.False(t, d.Allowed)
		assert.Equal(t, DenyCauseResolutionError, d.DenyCause)
		assert.True(t, d.IsIndeterminate())
		assert.GreaterOrEqual(t, counts.listRoleBindingsCalls.Load(), int32(4), "must reach stage-2c project-access binding read (4th call)")
		r := pureRelationshipResult(t, d, RelationshipRuleProgeny)
		assert.Equal(t, "sharing source owner agent delegation lookup failed", r.Detail)
	})
}

// TestAuthz_IsIndeterminate_CeilingUserHopRelationshipLookupFault proves that
// a relationship lookup fault on a user delegator hop during delegation-ceiling
// evaluation (for example isCurrentHubMember failing on GetGroupMembership
