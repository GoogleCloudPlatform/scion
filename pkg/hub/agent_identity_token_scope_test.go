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
	"encoding/json"
	"log/slog"
	"net/http"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testOIDCServerWithAgentIdentityTokens is testOIDCServerWithRoutes with
// server.oidc.agent_identity_tokens set as given.
func testOIDCServerWithAgentIdentityTokens(t *testing.T, agentIdentityTokens bool) *Server {
	t.Helper()
	s, err := newTestStore(t, ":memory:")
	require.NoError(t, err)
	cfg := DefaultServerConfig()
	cfg.DevAuthToken = testDevToken
	cfg.OIDCConfig = config.OIDCProviderConfig{
		Enabled:             true,
		IssuerURL:           testOIDCIssuerURL,
		AgentIdentityTokens: agentIdentityTokens,
	}
	srv, err := newTestHubServer(t, cfg, s)
	require.NoError(t, err)
	srv.SetHubID("test-hub-id")
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
	return srv
}

// New offers the identity token scope at mint only when both
// server.oidc.enabled and server.oidc.agent_identity_tokens are set.
func TestNewWiresMintIdentityTokenScope(t *testing.T) {
	for _, tc := range []struct {
		name                string
		oidcEnabled         bool
		agentIdentityTokens bool
		want                bool
	}{
		{name: "both off", want: false},
		{name: "oidc on, opt-in off", oidcEnabled: true, want: false},
		{name: "opt-in on, oidc off", agentIdentityTokens: true, want: false},
		{name: "both on", oidcEnabled: true, agentIdentityTokens: true, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := newTestStore(t, ":memory:")
			require.NoError(t, err)
			cfg := DefaultServerConfig()
			cfg.OIDCConfig = config.OIDCProviderConfig{
				Enabled:             tc.oidcEnabled,
				IssuerURL:           testOIDCIssuerURL,
				AgentIdentityTokens: tc.agentIdentityTokens,
			}
			srv, err := newTestHubServer(t, cfg, s)
			require.NoError(t, err)
			t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
			assert.Equal(t, tc.want, srv.authzService.MintIdentityTokenScope())
		})
	}
}

// The identity token scope is a mint candidate only with the opt-in, and
// never for role none.
func TestMintCandidateScopes_IdentityTokenOptIn(t *testing.T) {
	f := newCeilingFixture(t, "idtok-cand")
	a := f.agent(t, "idtok-cand", AgentRoleBaseline)

	off := f.authz(f.store, false, false)
	assert.NotContains(t, off.MintCandidateScopes(a), ScopeIdentityToken, "opt-in off")
	assert.NotContains(t, (&AuthzService{}).MintCandidateScopes(a), ScopeIdentityToken, "bare AuthzService")

	on := newAuthzServiceWith(f.store, slog.Default(), authzWiring{MintIdentityTokenScope: true})
	got := on.MintCandidateScopes(a)
	assert.Equal(t, append(ScopesForRole(AgentRoleBaseline), ScopeIdentityToken), got, "role scopes, then the identity token scope")

	none := f.agent(t, "idtok-cand-none", AgentRoleNone)
	assert.Empty(t, on.MintCandidateScopes(none), "role none gets no token, so no identity token scope")

	// The GCP scope and the identity token scope are both config-derived.
	a.AppliedConfig.GCPIdentity = &store.GCPIdentityConfig{MetadataMode: store.GCPMetadataModeAssign, ServiceAccountID: "sa-1"}
	got = on.MintCandidateScopes(a)
	assert.Equal(t, append(ScopesForRole(AgentRoleBaseline), GCPTokenScopeForSA("sa-1"), ScopeIdentityToken), got)
}

// filterScopes issues the identity token scope only under a ceiling that
// allows agent.identity_token: principal, or bounded listing it. An
// unrecorded chain, which ceilingAllowsScope alone admits, never gets it.
func TestFilterScopes_IdentityTokenNeedsRecordedCeiling(t *testing.T) {
	cand := []AgentTokenScope{ScopeAgentStatusUpdate, ScopeIdentityToken}
	for _, tc := range []struct {
		name    string
		ceiling store.EffectCeiling
		want    []AgentTokenScope
	}{
		{"principal", ceilPrincip, cand},
		{"unrecorded", store.EffectCeiling{Kind: store.EffectCeilingUnrecorded}, []AgentTokenScope{ScopeAgentStatusUpdate}},
		{"bounded without agent.identity_token", boundedCeiling("agent.status_update"), []AgentTokenScope{ScopeAgentStatusUpdate}},
		{"bounded with agent.identity_token", boundedCeiling("agent.status_update", permissionAgentIdentityToken), cand},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, filterScopes(cand, tc.ceiling, ScopeCeilings{}))
		})
	}
	require.True(t, ceilingAllowsScope(store.EffectCeiling{Kind: store.EffectCeilingUnrecorded}, ScopeIdentityToken),
		"control: the unrecorded case is decided by the recorded-provenance rule, not the chain rule")
}

// The delegation ceiling bounds the scope: a child's edge ceiling carries
// agent.identity_token only when its parent's own mint would carry the
// scope, so a child never gets it from a parent that lacks it.
func TestIdentityTokenScope_DelegationCeiling(t *testing.T) {
	ctx := context.Background()
	f := newCeilingFixture(t, "idtok-deleg")
	parent := f.agent(t, "idtok-deleg-p", AgentRoleFull)
	f.edge(t, store.DelegationPrincipalUser, f.userID, parent.ID, ceilPrincip, provSession)
	child := f.agent(t, "idtok-deleg-c", AgentRoleFull)

	on := newAuthzServiceWith(f.store, slog.Default(), authzWiring{MintIdentityTokenScope: true})
	off := f.authz(f.store, false, false)

	t.Run("session-created parent is issued the scope", func(t *testing.T) {
		scopes, err := on.CeilingFilteredAgentScopes(ctx, parent, on.MintCandidateScopes(parent))
		require.NoError(t, err)
		assert.Contains(t, scopes, ScopeIdentityToken)
	})

	t.Run("parent with the scope passes it to its child", func(t *testing.T) {
		edgeCeiling, err := on.AgentRowEffectCeiling(ctx, parent)
		require.NoError(t, err)
		assert.Contains(t, edgeCeiling.PermissionIDs, permissionAgentIdentityToken)
		assert.Contains(t, filterScopes(on.MintCandidateScopes(child), edgeCeiling, ScopeCeilings{}), ScopeIdentityToken)
	})

	t.Run("parent without the scope cannot pass it on", func(t *testing.T) {
		// The parent's edge was frozen while the opt-in was off: the
		// child's ceiling lacks agent.identity_token even after the hub
		// turns the opt-in on.
		frozen, err := off.AgentRowEffectCeiling(ctx, parent)
		require.NoError(t, err)
		assert.NotContains(t, frozen.PermissionIDs, permissionAgentIdentityToken)
		assert.NotContains(t, filterScopes(on.MintCandidateScopes(child), frozen, ScopeCeilings{}), ScopeIdentityToken)
	})

	t.Run("bounded user-token hop without the permission", func(t *testing.T) {
		uatChild := f.agent(t, "idtok-deleg-uat", AgentRoleBaseline)
		coverage := agentScopeCoverage(ScopesForRole(AgentRoleBaseline))
		f.edge(t, store.DelegationPrincipalUser, f.userID, uatChild.ID, boundedCeiling(coverage...), provSession)
		scopes, err := on.CeilingFilteredAgentScopes(ctx, uatChild, on.MintCandidateScopes(uatChild))
		require.NoError(t, err)
		assert.NotContains(t, scopes, ScopeIdentityToken)
	})
}

// End to end through the real mint path (AuthorizeAgentToken) and
// POST /api/v1/agent/identity-token.
func TestAgentIdentityToken_OptInEndToEnd(t *testing.T) {
	mint := func(t *testing.T, srv *Server, tok string) (int, ErrorResponse) {
		t.Helper()
		rec := doRequestWithAgentToken(t, srv, http.MethodPost, "/api/v1/agent/identity-token",
			map[string]string{"audience": "https://gateway.example.com/llm"}, tok)
		var errResp ErrorResponse
		if rec.Code != http.StatusOK {
			_ = json.Unmarshal(rec.Body.Bytes(), &errResp)
		}
		return rec.Code, errResp
	}
	baseline := func(t *testing.T, f *msFixture, a *store.Agent) {
		t.Helper()
		a.AppliedConfig = &store.AgentAppliedConfig{AgentRole: string(AgentRoleBaseline)}
		require.NoError(t, f.s.UpdateAgent(context.Background(), a))
	}

	t.Run("opt-in off: minted token lacks the scope and the endpoint refuses", func(t *testing.T) {
		srv := testOIDCServerWithAgentIdentityTokens(t, false)
		f := newMSFixtureOn(t, "idtok-e2e-off", srv, srv.store)
		baseline(t, f, f.agentA)
		grant, err := srv.AuthorizeAgentToken(context.Background(), f.agentA)
		require.NoError(t, err)
		assert.NotContains(t, grant.Scopes, ScopeIdentityToken)
		tok, err := srv.issueAgentTokenForTest(context.Background(), f.agentA)
		require.NoError(t, err)
		code, errResp := mint(t, srv, tok)
		assert.Equal(t, http.StatusForbidden, code)
		assert.Contains(t, errResp.Error.Message, "agent not authorized to request identity tokens")
	})

	t.Run("opt-in on: direct and child agents get identity tokens", func(t *testing.T) {
		srv := testOIDCServerWithAgentIdentityTokens(t, true)
		f := newMSFixtureOn(t, "idtok-e2e-on", srv, srv.store)
		for _, a := range []*store.Agent{f.agentA, f.childC} {
			baseline(t, f, a)
			grant, err := srv.AuthorizeAgentToken(context.Background(), a)
			require.NoError(t, err)
			assert.Contains(t, grant.Scopes, ScopeIdentityToken, a.Name)
			tok, err := srv.issueAgentTokenForTest(context.Background(), a)
			require.NoError(t, err)
			code, errResp := mint(t, srv, tok)
			assert.Equal(t, http.StatusOK, code, "%s: %+v", a.Name, errResp)
		}
	})

	t.Run("opt-in on: role none gets no token scope", func(t *testing.T) {
		srv := testOIDCServerWithAgentIdentityTokens(t, true)
		srv.setTestMintDevAuthOverride(false)
		f := newMSFixtureOn(t, "idtok-e2e-none", srv, srv.store)
		f.agentA.AppliedConfig = &store.AgentAppliedConfig{AgentRole: string(AgentRoleNone)}
		require.NoError(t, f.s.UpdateAgent(context.Background(), f.agentA))
		grant, err := srv.AuthorizeAgentToken(context.Background(), f.agentA)
		require.NoError(t, err)
		assert.NotContains(t, grant.Scopes, ScopeIdentityToken)
	})

	t.Run("opt-in on: orphaned agent is still refused (delegation standing)", func(t *testing.T) {
		srv := testOIDCServerWithAgentIdentityTokens(t, true)
		f := newMSFixtureOn(t, "idtok-e2e-orphan", srv, srv.store)
		baseline(t, f, f.agentA)
		tok, err := srv.issueAgentTokenForTest(context.Background(), f.agentA)
		require.NoError(t, err)
		code, _ := mint(t, srv, tok)
		require.Equal(t, http.StatusOK, code, "control: active delegator")

		// The root user leaves the project; the agent still holds an
		// unexpired Hub token that carries the scope.
		f.dropBindings(f.userID)
		code, errResp := mint(t, srv, tok)
		assert.Equal(t, http.StatusForbidden, code)
		assert.Equal(t, "Insufficient permissions", errResp.Error.Message)

		// And no new token is issued for it.
		_, err = srv.AuthorizeAgentToken(context.Background(), f.agentA)
		assert.Error(t, err)
	})
}
