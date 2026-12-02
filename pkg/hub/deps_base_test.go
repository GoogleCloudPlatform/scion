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
		{"*DelegatedAgentIdentity", &DelegatedAgentIdentity{agentID: tid("deps-delegated")}},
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
