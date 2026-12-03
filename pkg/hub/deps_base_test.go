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
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubdeps"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/stretchr/testify/assert"
)

// TestBaseDeps_AttestorParity verifies that baseDeps.AncestryIsHubAttested
// matches AncestryIsHubAttested across every attested and non-attested type in
// TestAncestryAttestationGuard / TestAncestryIsHubAttested_EquivalenceTable.
func TestBaseDeps_AttestorParity(t *testing.T) {
	storeAgent := func(name string) *store.Agent {
		return &store.Agent{ID: tid(name), ProjectID: tid("deps-project"), Ancestry: []string{tid("deps-user")}}
	}
	localUser := NewAuthenticatedUser(tid("deps-user"), "u@example.com", "U", "member", "cli")
	devUser := NewDevUser(DevUserConfig{Username: "dev", DisplayName: "Dev", Email: "dev@localhost"})
	federatedUser := NewFederatedUserIdentity("https://issuer.example", "sub", "fu@example.com", "FU", "member", nil)
	visitor := NewVisitorIdentity(tid("deps-visitor"), "https://issuer.example", "sub", "v@example.com", "V")
	scoped := func(user UserIdentity) *ScopedUserIdentity {
		return NewScopedUserIdentity(user, tid("deps-project"), []string{"agent:read"})
	}

	var att hubdeps.Attestor = baseDeps{}

	cases := []struct {
		name     string
		identity Identity
	}{
		{"nil interface", nil},
		{"*AuthenticatedUser", localUser},
		{"typed-nil *AuthenticatedUser", (*AuthenticatedUser)(nil)},
		{"*ScopedUserIdentity wrapping *AuthenticatedUser", scoped(localUser)},
		{"*ScopedUserIdentity wrapping *DevUser", scoped(devUser)},
		{"*ScopedUserIdentity wrapping *FederatedUserIdentity", scoped(federatedUser)},
		{"*ScopedUserIdentity wrapping *VisitorIdentity", scoped(visitor)},
		{"*ScopedUserIdentity wrapping nil UserIdentity", scoped(nil)},
		{"typed-nil *ScopedUserIdentity", (*ScopedUserIdentity)(nil)},
		{"ScopedUserIdentity (value) wrapping *AuthenticatedUser", *scoped(localUser)},
		{"*DevUser", devUser},
		{"typed-nil *DevUser", (*DevUser)(nil)},
		{"*agentIdentityWrapper", &agentIdentityWrapper{&AgentTokenClaims{Claims: jwt.Claims{Subject: "agent-1", ID: "jti-1"}}}},
		{"*agentIdentityWrapper with nil claims", &agentIdentityWrapper{}},
		{"typed-nil *agentIdentityWrapper", (*agentIdentityWrapper)(nil)},
		{"*storedAgentIdentity", &storedAgentIdentity{agent: storeAgent("deps-stored")}},
		{"typed-nil *storedAgentIdentity", (*storedAgentIdentity)(nil)},
		{"*peerAgentIdentity", &peerAgentIdentity{agent: storeAgent("deps-peer")}},
		{"typed-nil *peerAgentIdentity", (*peerAgentIdentity)(nil)},
		{"*explainAgentIdentity", newAgentIdentityFromStore(storeAgent("deps-explain"))},
		{"typed-nil *explainAgentIdentity", (*explainAgentIdentity)(nil)},
		{"*hubDeliveryIdentity", &hubDeliveryIdentity{agentID: tid("deps-hd"), deliveryProjectID: tid("deps-project"), deliveryBoundAgentID: tid("deps-hd"), evidence: &storedAgentIdentity{agent: storeAgent("deps-hd")}}},
		{"typed-nil *hubDeliveryIdentity", (*hubDeliveryIdentity)(nil)},
		{"*brokerIdentityImpl", NewBrokerIdentity(tid("deps-broker"))},
		{"typed-nil *brokerIdentityImpl", (*brokerIdentityImpl)(nil)},
		{"*FederatedUserIdentity", federatedUser},
		{"typed-nil *FederatedUserIdentity", (*FederatedUserIdentity)(nil)},
		{"*VisitorIdentity", visitor},
		{"typed-nil *VisitorIdentity", (*VisitorIdentity)(nil)},
		{"*FederatedAgentIdentity", NewFederatedAgentIdentity("https://issuer.example", "remote-agent", "remote-project", "Remote Agent", tid("deps-user"), []string{tid("deps-user")}, nil)},
		{"typed-nil *FederatedAgentIdentity", (*FederatedAgentIdentity)(nil)},
		{"*FederatedServiceIdentity", NewFederatedServiceIdentity("https://issuer.example", "sub", "sa@example.com", nil)},
		{"typed-nil *FederatedServiceIdentity", (*FederatedServiceIdentity)(nil)},
		{"*DelegatedAgentIdentity", newTestDelegatedAgentIdentity(tid("deps-delegated"), "", "", "")},
		{"typed-nil *DelegatedAgentIdentity", (*DelegatedAgentIdentity)(nil)},
		{"*testRelAgentIdentity", &testRelAgentIdentity{id: tid("deps-rel")}},
		{"federated fake carrying the marker", &federatedWithAncestryMarkerTestIdentity{id: tid("deps-fed-marker")}},
		{"*unattestedMockAgentIdentity", &unattestedMockAgentIdentity{id: tid("deps-unattested"), ancestry: []string{tid("deps-user")}}},
		{"*unclassifiedMockIdentity", &unclassifiedMockIdentity{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			want := AncestryIsHubAttested(tc.identity)
			assert.Equal(t, want, att.AncestryIsHubAttested(tc.identity))
		})
	}
}

// TestBaseDeps_CallersParity verifies that baseDeps.Identity and baseDeps.User
// match GetIdentityFromContext and GetUserIdentityFromContext across all five
// caller context shapes, including returning an untyped nil interface for a
// typed-nil *ScopedUserIdentity.
func TestBaseDeps_CallersParity(t *testing.T) {
	localUser := NewAuthenticatedUser(tid("deps-caller-user"), "u@example.com", "U", "member", "cli")
	devUser := NewDevUser(DevUserConfig{Username: "dev", DisplayName: "Dev", Email: "dev@localhost"})
	agentClaims := &AgentTokenClaims{
		Claims:    jwt.Claims{Subject: tid("deps-caller-agent"), ID: "jti-1"},
		ProjectID: tid("deps-caller-project"),
	}

	var callers hubdeps.Callers = baseDeps{}

	cases := []struct {
		name        string
		ctx         context.Context
		wantNilID   bool
		wantNilUser bool
	}{
		{
			name: "unified identity",
			ctx:  contextWithIdentity(context.Background(), localUser),
		},
		{
			name: "legacy *DevUser only",
			ctx:  context.WithValue(context.Background(), userContextKey{}, devUser),
		},
		{
			name:        "legacy *AgentTokenClaims only",
			ctx:         context.WithValue(context.Background(), agentContextKey{}, agentClaims),
			wantNilUser: true,
		},
		{
			name:        "typed-nil *ScopedUserIdentity",
			ctx:         contextWithIdentity(context.Background(), (*ScopedUserIdentity)(nil)),
			wantNilID:   true,
			wantNilUser: true,
		},
		{
			name:        "empty context",
			ctx:         context.Background(),
			wantNilID:   true,
			wantNilUser: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotID := callers.Identity(tc.ctx)
			wantID := GetIdentityFromContext(tc.ctx)
			if tc.wantNilID {
				// Exact interface nil check (not assert.Nil) to catch typed-nil returns.
				assert.True(t, gotID == nil, "Identity must return an untyped nil interface, got %T (%v)", gotID, gotID)
				assert.True(t, wantID == nil, "GetIdentityFromContext must return an untyped nil interface")
			} else {
				assert.Equal(t, wantID, gotID)
			}

			gotUser := callers.User(tc.ctx)
			wantUser := GetUserIdentityFromContext(tc.ctx)
			if tc.wantNilUser {
				assert.True(t, gotUser == nil, "User must return an untyped nil interface, got %T (%v)", gotUser, gotUser)
				assert.True(t, wantUser == nil, "GetUserIdentityFromContext must return an untyped nil interface")
			} else {
				assert.Equal(t, wantUser, gotUser)
			}
		})
	}
}

// TestBaseDeps_ZeroAllocs pins that all three baseDeps forwarders perform zero
// heap allocations per call (F4).
func TestBaseDeps_ZeroAllocs(t *testing.T) {
	localUser := NewAuthenticatedUser(tid("deps-alloc-user"), "u@example.com", "U", "member", "cli")
	ctx := contextWithIdentity(context.Background(), localUser)

	var att hubdeps.Attestor = baseDeps{}
	var callers hubdeps.Callers = baseDeps{}

	var (
		sinkBool bool
		sinkID   Identity
		sinkUser UserIdentity
	)

	attAllocs := testing.AllocsPerRun(100, func() {
		sinkBool = att.AncestryIsHubAttested(localUser)
	})
	assert.Zero(t, attAllocs, "baseDeps.AncestryIsHubAttested must allocate 0 times")

	idAllocs := testing.AllocsPerRun(100, func() {
		sinkID = callers.Identity(ctx)
	})
	assert.Zero(t, idAllocs, "baseDeps.Identity must allocate 0 times")

	userAllocs := testing.AllocsPerRun(100, func() {
		sinkUser = callers.User(ctx)
	})
	assert.Zero(t, userAllocs, "baseDeps.User must allocate 0 times")

	assert.True(t, sinkBool)
	assert.Equal(t, localUser, sinkID)
	assert.Equal(t, localUser, sinkUser)
}

// TestBaseDeps_CallersExtendedParity verifies baseDeps.Broker, ViewAsMember,
// and Route match GetBrokerIdentityFromContext, viewAsMemberUserFromContext,
// and routeFromContext across populated, typed-nil, and empty contexts.
func TestBaseDeps_CallersExtendedParity(t *testing.T) {
	broker := NewBrokerIdentity(tid("deps-caller-broker"))
	var callers hubdeps.Callers = baseDeps{}

	brokerCases := []struct {
		name    string
		ctx     context.Context
		wantNil bool
	}{
		{"broker in broker key", contextWithBrokerIdentity(context.Background(), broker), false},
		{"broker in identity key", contextWithIdentity(context.Background(), broker), false},
		{"typed-nil broker", contextWithBrokerIdentity(context.Background(), (*brokerIdentityImpl)(nil)), true},
		{"empty context", context.Background(), true},
	}
	for _, tc := range brokerCases {
		t.Run("broker/"+tc.name, func(t *testing.T) {
			got := callers.Broker(tc.ctx)
			want := GetBrokerIdentityFromContext(tc.ctx)
			if tc.wantNil {
				assert.True(t, got == nil, "Broker must return untyped nil, got %T", got)
				assert.True(t, want == nil)
			} else {
				assert.Equal(t, want, got)
			}
		})
	}

	vamCtx := context.WithValue(context.Background(), viewAsMemberKey{}, tid("deps-vam-user"))
	gotUID, gotOK := callers.ViewAsMember(vamCtx)
	wantUID, wantOK := viewAsMemberUserFromContext(vamCtx)
	assert.Equal(t, wantUID, gotUID)
	assert.Equal(t, wantOK, gotOK)
	assert.True(t, gotOK)

	emptyUID, emptyOK := callers.ViewAsMember(context.Background())
	assert.Empty(t, emptyUID)
	assert.False(t, emptyOK)

	routeCtx := ContextWithRoute(context.Background(), "GET /api/v1/agents")
	assert.Equal(t, routeFromContext(routeCtx), callers.Route(routeCtx))
	assert.Equal(t, "GET /api/v1/agents", callers.Route(routeCtx))
	assert.Empty(t, callers.Route(context.Background()))
}

// TestBaseDeps_IdentityClassifierParity verifies that baseDeps.Contexts,
// LegacyPreSplitAgentJWT, and EffectSource match the original hub functions
// for every hub-owned concrete type (both attested and non-attested), typed-nil
// pointers, explicitIdentityClassification fakes, and return ok=false / zero
// for principal-owned and authz-owned types.
func TestBaseDeps_IdentityClassifierParity(t *testing.T) {
	storeAgent := func(name string) *store.Agent {
		return &store.Agent{ID: tid(name), ProjectID: tid("deps-cls-project"), Ancestry: []string{tid("deps-cls-user")}}
	}
	localUser := NewAuthenticatedUser(tid("deps-cls-user"), "u@example.com", "U", "member", "cli")
	devUser := NewDevUser(DevUserConfig{Username: "dev", DisplayName: "Dev", Email: "dev@localhost"})
	untrustedDev := &DevUser{id: tid("not-dev-user-id")}
	federatedUser := NewFederatedUserIdentity("https://issuer.example", "sub", "fu@example.com", "FU", "member", nil)
	federatedAgent := NewFederatedAgentIdentity("https://issuer.example", "remote-agent", "remote-project", "Remote Agent", tid("deps-cls-user"), []string{tid("deps-cls-user")}, nil)
	federatedSvc := NewFederatedServiceIdentity("https://issuer.example", "sub", "sa@example.com", nil)
	visitor := NewVisitorIdentity(tid("deps-cls-visitor"), "https://issuer.example", "sub", "v@example.com", "V")
	broker := NewBrokerIdentity(tid("deps-cls-broker"))
	agentJWT := &agentIdentityWrapper{&AgentTokenClaims{Claims: jwt.Claims{Subject: tid("deps-cls-agent"), ID: "jti-1"}, ProjectID: tid("deps-cls-project")}}
	legacyAgentJWT := &agentIdentityWrapper{&AgentTokenClaims{Claims: jwt.Claims{Subject: tid("deps-cls-legacy"), ID: "jti-2"}, legacyScopeSchema: true}}
	agentJWTNilClaims := &agentIdentityWrapper{}
	storedAg := &storedAgentIdentity{agent: storeAgent("deps-cls-stored")}
	peerAg := &peerAgentIdentity{agent: storeAgent("deps-cls-peer")}
	explainAg := newAgentIdentityFromStore(storeAgent("deps-cls-explain"))
	hubDelivery := &hubDeliveryIdentity{agentID: tid("deps-cls-hd"), deliveryProjectID: tid("deps-cls-project"), deliveryBoundAgentID: tid("deps-cls-hd"), evidence: storedAg}
	delegated := newTestDelegatedAgentIdentity(tid("deps-cls-delegated"), "", "", "")
	scoped := NewScopedUserIdentity(localUser, tid("deps-cls-project"), []string{"agent:read"})
	explicitFake := &recognizedPrincipalEmptyCredentialMockIdentity{id: tid("deps-cls-explicit")}
	unclassifiedFake := &unclassifiedMockIdentity{}

	var cls hubdeps.IdentityClassifier = baseDeps{}

	hubOwned := []struct {
		name string
		id   Identity
	}{
		{"*DevUser", devUser},
		{"untrusted *DevUser", untrustedDev},
		{"*agentIdentityWrapper", agentJWT},
		{"*storedAgentIdentity", storedAg},
		{"*peerAgentIdentity", peerAg},
		{"*explainAgentIdentity", explainAg},
		{"*FederatedUserIdentity", federatedUser},
		{"*FederatedAgentIdentity", federatedAgent},
		{"*FederatedServiceIdentity", federatedSvc},
		{"*VisitorIdentity", visitor},
		{"*brokerIdentityImpl", broker},
		{"explicitIdentityClassification fake", explicitFake},
	}
	for _, tc := range hubOwned {
		t.Run("Contexts/hub/"+tc.name, func(t *testing.T) {
			gotPC, gotCC, ok := cls.Contexts(tc.id)
			assert.True(t, ok, "expected hub classifier to recognize %s", tc.name)
			assert.Equal(t, principalContextForIdentity(tc.id), gotPC)
			assert.Equal(t, credentialContextForIdentity(tc.id), gotCC)
		})
	}

	// Hub-owned agent identities whose inner claims or row is nil are not
	// agents. Before the split, classifying them panicked (identity.ID()
	// dereferences the nil inner pointer). Pinned explicitly, not by
	// comparison with principalContextForIdentity (which is built on this
	// classifier): the context keeps the identity but has an empty Kind and
	// ID, so Decide denies it as an unrecognized principal kind, and the
	// credential context is empty.
	innerNil := []struct {
		name string
		id   Identity
	}{
		{"*agentIdentityWrapper nil claims", agentJWTNilClaims},
		{"*storedAgentIdentity nil agent", &storedAgentIdentity{}},
		{"*peerAgentIdentity nil agent", &peerAgentIdentity{}},
	}
	for _, tc := range innerNil {
		t.Run("Contexts/inner-nil/"+tc.name, func(t *testing.T) {
			gotPC, gotCC, ok := cls.Contexts(tc.id)
			assert.True(t, ok, "hub classifier recognizes the type but yields no classification")
			assert.Equal(t, PrincipalContext{Identity: tc.id}, gotPC)
			assert.Zero(t, gotCC)
			assert.Empty(t, gotPC.Kind)
			assert.Empty(t, gotPC.ID)

			pc := ClassifyPrincipal(tc.id, cls)
			assert.Empty(t, pc.Kind, "inner-nil identity must not classify as an agent")
			assert.Empty(t, pc.ID)
			assert.Zero(t, ClassifyCredential(tc.id, cls))
		})
	}

	nonHub := []struct {
		name string
		id   Identity
	}{
		{"nil interface", nil},
		{"*AuthenticatedUser", localUser},
		{"*ScopedUserIdentity", scoped},
		{"*hubDeliveryIdentity", hubDelivery},
		{"*DelegatedAgentIdentity", delegated},
		{"typed-nil *AuthenticatedUser", (*AuthenticatedUser)(nil)},
		{"typed-nil *ScopedUserIdentity", (*ScopedUserIdentity)(nil)},
		{"typed-nil *DevUser", (*DevUser)(nil)},
		{"typed-nil *agentIdentityWrapper", (*agentIdentityWrapper)(nil)},
		{"typed-nil *storedAgentIdentity", (*storedAgentIdentity)(nil)},
		{"typed-nil *peerAgentIdentity", (*peerAgentIdentity)(nil)},
		{"typed-nil *explainAgentIdentity", (*explainAgentIdentity)(nil)},
		{"typed-nil *FederatedUserIdentity", (*FederatedUserIdentity)(nil)},
		{"typed-nil *FederatedAgentIdentity", (*FederatedAgentIdentity)(nil)},
		{"typed-nil *FederatedServiceIdentity", (*FederatedServiceIdentity)(nil)},
		{"typed-nil *VisitorIdentity", (*VisitorIdentity)(nil)},
		{"typed-nil *brokerIdentityImpl", (*brokerIdentityImpl)(nil)},
		{"typed-nil *hubDeliveryIdentity", (*hubDeliveryIdentity)(nil)},
		{"typed-nil *DelegatedAgentIdentity", (*DelegatedAgentIdentity)(nil)},
		{"unclassified fake", unclassifiedFake},
	}
	for _, tc := range nonHub {
		t.Run("Contexts/non-hub/"+tc.name, func(t *testing.T) {
			gotPC, gotCC, ok := cls.Contexts(tc.id)
			assert.False(t, ok, "expected hub classifier to return ok=false for %s", tc.name)
			assert.Zero(t, gotPC)
			assert.Zero(t, gotCC)
		})
	}

	t.Run("LegacyPreSplitAgentJWT", func(t *testing.T) {
		assert.True(t, cls.LegacyPreSplitAgentJWT(legacyAgentJWT))
		assert.False(t, cls.LegacyPreSplitAgentJWT(agentJWT))
		assert.False(t, cls.LegacyPreSplitAgentJWT(agentJWTNilClaims))
		assert.False(t, cls.LegacyPreSplitAgentJWT((*agentIdentityWrapper)(nil)))
		assert.False(t, cls.LegacyPreSplitAgentJWT(storedAg))
		assert.False(t, cls.LegacyPreSplitAgentJWT(nil))
	})

	t.Run("EffectSource", func(t *testing.T) {
		kind, agID := cls.EffectSource(devUser)
		assert.Equal(t, hubdeps.EffectSourceTrustedLocalDev, kind)
		assert.Empty(t, agID)

		kind, agID = cls.EffectSource(untrustedDev)
		assert.Equal(t, hubdeps.EffectSourceNone, kind)
		assert.Empty(t, agID)

		kind, agID = cls.EffectSource(agentJWT)
		assert.Equal(t, hubdeps.EffectSourceHubAgentJWT, kind)
		assert.Equal(t, agentJWT.ID(), agID)

		kind, agID = cls.EffectSource(agentJWTNilClaims)
		assert.Equal(t, hubdeps.EffectSourceNone, kind)
		assert.Empty(t, agID)

		for _, other := range []Identity{nil, (*DevUser)(nil), (*agentIdentityWrapper)(nil), localUser, scoped, storedAg, delegated} {
			kind, agID = cls.EffectSource(other)
			assert.Equal(t, hubdeps.EffectSourceNone, kind)
			assert.Empty(t, agID)
		}
	})
}

// TestBaseDeps_AgentIdentitiesParity verifies that baseDeps.StoredAgent and
// baseDeps.AgentToken construct the exact hub-owned types with identical
// attestation and classification, and that StoredAgent(nil) returns an untyped
// nil interface.
func TestBaseDeps_AgentIdentitiesParity(t *testing.T) {
	var ids hubdeps.AgentIdentities = baseDeps{}

	nilStored := ids.StoredAgent(nil)
	assert.True(t, nilStored == nil, "StoredAgent(nil) must return untyped nil, got %T", nilStored)

	ag := &store.Agent{ID: tid("deps-mint-agent"), ProjectID: tid("deps-mint-proj"), Ancestry: []string{tid("deps-mint-user")}}
	gotStored := ids.StoredAgent(ag)
	wantStored := &storedAgentIdentity{agent: ag}
	assert.Equal(t, wantStored, gotStored)
	assert.Equal(t, AncestryIsHubAttested(wantStored), AncestryIsHubAttested(gotStored))
	assert.True(t, AncestryIsHubAttested(gotStored))

	scopes := []AgentTokenScope{ScopeAgentStatusUpdate}
	gotTok := ids.AgentToken(ag.ID, ag.ProjectID, ag.Ancestry, scopes)
	wantTok := &agentIdentityWrapper{AgentTokenClaims: &AgentTokenClaims{
		Claims:    jwt.Claims{Subject: ag.ID},
		ProjectID: ag.ProjectID,
		Ancestry:  ag.Ancestry,
		Scopes:    scopes,
	}}
	assert.Equal(t, wantTok, gotTok)
	assert.Equal(t, AncestryIsHubAttested(wantTok), AncestryIsHubAttested(gotTok))
	assert.True(t, AncestryIsHubAttested(gotTok))

	seams := hubSeams()
	assert.NotNil(t, seams.Classifier)
	assert.NotNil(t, seams.Attestor)
	assert.NotNil(t, seams.Callers)
	assert.NotNil(t, seams.Identities)
}

// TestBaseDeps_ExtendedZeroAllocs pins zero heap allocations per call for all
// new Callers and IdentityClassifier forwarders (F4).
func TestBaseDeps_ExtendedZeroAllocs(t *testing.T) {
	broker := NewBrokerIdentity(tid("deps-alloc-broker"))
	brokerCtx := contextWithBrokerIdentity(context.Background(), broker)
	vamCtx := context.WithValue(context.Background(), viewAsMemberKey{}, tid("deps-alloc-vam"))
	routeCtx := ContextWithRoute(context.Background(), "GET /api/v1/agents")
	devUser := NewDevUser(DevUserConfig{Username: "dev", DisplayName: "Dev", Email: "dev@localhost"})
	agentJWT := &agentIdentityWrapper{&AgentTokenClaims{Claims: jwt.Claims{Subject: tid("deps-alloc-agent"), ID: "jti-alloc"}}}

	var callers hubdeps.Callers = baseDeps{}
	var cls hubdeps.IdentityClassifier = baseDeps{}

	var (
		sinkBroker BrokerIdentity
		sinkStr    string
		sinkBool   bool
		sinkPC     PrincipalContext
		sinkCC     CredentialContext
		sinkKind   hubdeps.EffectSourceKind
	)

	assert.Zero(t, testing.AllocsPerRun(100, func() {
		sinkBroker = callers.Broker(brokerCtx)
	}), "baseDeps.Broker must allocate 0 times")

	assert.Zero(t, testing.AllocsPerRun(100, func() {
		sinkStr, sinkBool = callers.ViewAsMember(vamCtx)
	}), "baseDeps.ViewAsMember must allocate 0 times")

	assert.Zero(t, testing.AllocsPerRun(100, func() {
		sinkStr = callers.Route(routeCtx)
	}), "baseDeps.Route must allocate 0 times")

	assert.Zero(t, testing.AllocsPerRun(100, func() {
		sinkPC, sinkCC, sinkBool = cls.Contexts(agentJWT)
	}), "baseDeps.Contexts must allocate 0 times")

	assert.Zero(t, testing.AllocsPerRun(100, func() {
		sinkBool = cls.LegacyPreSplitAgentJWT(agentJWT)
	}), "baseDeps.LegacyPreSplitAgentJWT must allocate 0 times")

	assert.Zero(t, testing.AllocsPerRun(100, func() {
		sinkKind, sinkStr = cls.EffectSource(devUser)
	}), "baseDeps.EffectSource must allocate 0 times")

	assert.Equal(t, broker, sinkBroker)
	assert.NotEmpty(t, sinkPC.ID)
	assert.Equal(t, CredentialKindAgentJWT, sinkCC.Kind)
	assert.Equal(t, hubdeps.EffectSourceTrustedLocalDev, sinkKind)
	_ = sinkStr
	_ = sinkBool
}
