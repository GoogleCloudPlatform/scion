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

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestAuthzSeamsWiring_C3 verifies sec-review-3 C3:
//   - NewAuthzService configures all four hub capability seams (non-nil).
//   - A bare &AuthzService{} reports SeamsConfigured() == false and fails
//     closed on *DevUser and *agentIdentityWrapper requests (as well as
//     attestation, caller lookup, and agent-identity minting).
func TestAuthzSeamsWiring_C3(t *testing.T) {
	svc := NewAuthzService(nil, nil)
	assert.True(t, svc.SeamsConfigured(), "NewAuthzService must configure all seams")

	bare := &AuthzService{}
	assert.False(t, bare.SeamsConfigured(), "bare &AuthzService{} must not report seams configured")

	ctx := context.Background()
	devUser := NewDevUser(DevUserConfig{Username: "dev", DisplayName: "Dev", Email: "dev@localhost"})
	agentJWT := &agentIdentityWrapper{AgentTokenClaims: &AgentTokenClaims{
		Claims:    jwt.Claims{Subject: tid("c3-agent"), ID: "jti-c3"},
		ProjectID: tid("c3-project"),
		Scopes:    []AgentTokenScope{ScopeAgentStatusUpdate},
		Ancestry:  []string{tid("c3-user")},
	}}
	res := Resource{Type: "project", ID: tid("c3-project")}

	// Positive control: the same identities classify under the wired service,
	// so the denials below come from the missing classifier and not from the
	// identities themselves.
	require.Equal(t, PrincipalKindDev, svc.PrincipalContext(devUser).Kind)
	require.Equal(t, PrincipalKindAgent, svc.PrincipalContext(agentJWT).Kind)

	// A bare service classifies nothing: no hub classifier is defaulted in.
	// The assertions are on the deny decision and its reason (require, so a
	// regression fails here instead of reaching a later, panicking call).
	require.Empty(t, bare.PrincipalContext(devUser).Kind, "bare service must not classify *DevUser")
	require.Empty(t, bare.PrincipalContext(agentJWT).Kind, "bare service must not classify *agentIdentityWrapper")
	require.Empty(t, bare.CredentialContext(devUser).Kind)
	require.Empty(t, bare.CredentialContext(agentJWT).Kind)

	// Bare &AuthzService{} must deny *DevUser via both CheckAccess and Decide.
	devCheck := bare.CheckAccess(ctx, devUser, res, ActionRead)
	require.False(t, devCheck.Allowed, "bare &AuthzService{} must deny *DevUser via CheckAccess")
	require.Equal(t, "unrecognized principal kind", devCheck.Reason)

	devDecide := bare.Decide(ctx, AuthzRequest{
		Principal:  PrincipalContext{Kind: PrincipalKindDev, ID: devUser.ID(), Identity: devUser},
		Credential: CredentialContext{Kind: CredentialKindDev},
		Resource:   res,
		Action:     ActionRead,
	})
	require.False(t, devDecide.Allowed, "bare &AuthzService{} must deny *DevUser via Decide")
	require.Equal(t, "principal kind does not match identity", devDecide.Reason)

	// Bare &AuthzService{} must deny *agentIdentityWrapper via both CheckAccess and Decide.
	agentCheck := bare.CheckAccess(ctx, agentJWT, res, ActionRead)
	require.False(t, agentCheck.Allowed, "bare &AuthzService{} must deny *agentIdentityWrapper via CheckAccess")
	require.Equal(t, "unrecognized principal kind", agentCheck.Reason)

	agentDecide := bare.Decide(ctx, AuthzRequest{
		Principal:  PrincipalContext{Kind: PrincipalKindAgent, ID: agentJWT.ID(), Identity: agentJWT},
		Credential: CredentialContext{Kind: CredentialKindAgentJWT, ID: agentJWT.TokenID()},
		Resource:   res,
		Action:     ActionRead,
	})
	require.False(t, agentDecide.Allowed, "bare &AuthzService{} must deny *agentIdentityWrapper via Decide")
	require.Equal(t, "principal kind does not match identity", agentDecide.Reason)

	// A bare service also refuses to delegate (the visitor pre-check needs the
	// classifier, so its absence denies instead of skipping the check).
	delegate := bare.CanDelegate(ctx, devUser, GrantDescriptor{ScopeType: "system"})
	require.False(t, delegate.Allowed)
	require.Equal(t, "unrecognized principal kind", delegate.Reason)

	// Nil seams fail closed on every helper.
	assert.False(t, bare.Attested(devUser))
	assert.False(t, bare.Attested(agentJWT))
	assert.Nil(t, bare.CallerIdentity(contextWithIdentity(ctx, devUser)))
	assert.Nil(t, bare.StoredAgent(&store.Agent{ID: tid("c3-stored"), ProjectID: tid("c3-project")}))
	assert.Nil(t, bare.AgentTokenIdentity(tid("c3-agent"), tid("c3-project"), []string{tid("c3-user")}, nil))
}

// TestAuthzSeams_PartialSeamsRejected: the seam-taking constructor needs all
// four seams. A partial bundle would silently drop a restriction (a nil
// Callers skipped the view-as-member clamp, a nil Classifier skipped the
// CanDelegate visitor pre-check), so it panics instead of building a service.
func TestAuthzSeams_PartialSeamsRejected(t *testing.T) {
	full := hubSeams()
	partials := map[string]authzSeams{
		"empty":           {},
		"classifier only": {Classifier: baseDeps{}},
		"no callers":      {Classifier: full.Classifier, Attestor: full.Attestor, Identities: full.Identities},
		"no classifier":   {Attestor: full.Attestor, Callers: full.Callers, Identities: full.Identities},
		"no attestor":     {Classifier: full.Classifier, Callers: full.Callers, Identities: full.Identities},
		"no identities":   {Classifier: full.Classifier, Attestor: full.Attestor, Callers: full.Callers},
	}
	for name, seams := range partials {
		t.Run(name, func(t *testing.T) {
			assert.Panics(t, func() { newAuthzServiceWithSeams(nil, nil, seams, authzWiring{}) })
		})
	}
	assert.NotPanics(t, func() { newAuthzServiceWithSeams(nil, nil, full, authzWiring{}) })
	assert.True(t, newAuthzServiceWithSeams(nil, nil, full, authzWiring{}).SeamsConfigured())
}

// A clamp without its Callers seam cannot read the view-as-member marker. It
// is refused at construction, and a hand-built one (impossible through the
// constructor) grants nothing instead of returning the bindings unclamped.
func TestAuthzSeams_TestFixtureClampRequiresCallers(t *testing.T) {
	assert.Panics(t, func() {
		wrapAuthzStoreWithTestFixtureClampWired(&hubstorefakes.HookStore{}, TestAdminTierHooks{}, nil, nil)
	})
	assert.Nil(t, wrapAuthzStoreWithTestFixtureClampWired(nil, TestAdminTierHooks{}, nil, nil), "a nil store is returned unchanged")

	bindings := []*store.RoleBinding{{ScopeType: store.RoleScopeSystem}}
	got := (&testFixtureGrantClamp{}).ClampViewAsMember(context.Background(), nil, bindings)
	assert.Empty(t, got, "a nil Callers seam must never skip the view-as-member clamp")
}
