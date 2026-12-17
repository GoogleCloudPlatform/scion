// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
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
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authz"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// edgeReadErrStore fails every agent-delegate edge read.
type edgeReadErrStore struct {
	store.Store
}

func (s *edgeReadErrStore) GetDelegationEdgesForDelegate(ctx context.Context, delegateType, delegateID string) ([]*store.DelegationEdge, error) {
	if delegateType == store.DelegationPrincipalAgent {
		return nil, errors.New("injected delegation edge read fault")
	}
	return s.Store.GetDelegationEdgesForDelegate(ctx, delegateType, delegateID)
}

func assertCeilingDenied(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	assert.Equal(t, string(DeniedByDelegationCeiling), decodeTargetAPIError(t, rec).Details["denied_by"])
}

func readonlyCoverageCeiling() store.EffectCeiling {
	return boundedCeiling(sortedUniqueIDs(agentScopeCoverage(ScopesForRole(AgentRoleReadOnly)))...)
}

// Every mint site issues the same ceiled scope set, and the role-only
// GenerateAgentToken exists only in test files.
func TestAllMintSitesUseCeiledHelper(t *testing.T) {
	f := newMintFixture(t, "allsites")
	ctx := context.Background()
	a := f.agent(t, "allsites-agent", AgentRoleFull, state.PhaseRunning)
	ceiling := readonlyCoverageCeiling()
	f.edge(t, store.DelegationPrincipalUser, f.userID, a.ID, ceiling, provSession)
	want := filterScopes(f.srv.authzService.MintCandidateScopes(a), ceiling, ScopeCeilings{})
	require.NotEmpty(t, want)
	require.Less(t, len(want), len(ScopesForRole(AgentRoleFull)), "the ceiling narrows the full scope set")

	_, err := f.disp.DispatchAgentCreate(ctx, a)
	require.NoError(t, err)
	assert.ElementsMatch(t, want, f.tokenClaims(t, f.client.lastCreateReq.AgentToken).Scopes, "create")

	require.NoError(t, f.disp.DispatchAgentStart(ctx, a, "", false))
	assert.ElementsMatch(t, want, f.tokenClaims(t, f.client.lastResolvedEnv["SCION_AUTH_TOKEN"]).Scopes, "start")

	require.NoError(t, f.disp.DispatchAgentRestart(ctx, a))
	assert.ElementsMatch(t, want, f.tokenClaims(t, f.client.lastRestartResolvedEnv["SCION_AUTH_TOKEN"]).Scopes, "restart")

	require.NoError(t, f.disp.DispatchAgentResetAuth(ctx, a))
	assert.ElementsMatch(t, want, f.tokenClaims(t, f.client.resetAuthToken).Scopes, "reset-auth")

	tok := refreshedToken(t, f.refresh(t, a, a.Ancestry))
	assert.ElementsMatch(t, want, f.tokenClaims(t, tok).Scopes, "refresh")

	// Pin: GenerateAgentToken (no ceiling, best-effort record) is defined
	// only in a _test.go file, so production code cannot call it; no
	// non-test file names it.
	call := regexp.MustCompile(`\bGenerateAgentToken\(`)
	// pkgmove:scan-covers guardScanSubdirs
	// scanned through guardScanSubdirs; guards GenerateAgentToken production references.
	files, err := globGuardScanDirs(".", "*.go")
	require.NoError(t, err)
	var unexpected []string
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		data, err := os.ReadFile(file)
		require.NoError(t, err)
		for i, line := range strings.Split(string(data), "\n") {
			if call.MatchString(line) {
				unexpected = append(unexpected, file+":"+itoa(i+1)+": "+strings.TrimSpace(line))
			}
		}
	}
	assert.Empty(t, unexpected, "GenerateAgentToken named outside test files")
}

// Start of an agent with no edge after the backfill: 403 at the delegation
// ceiling, no broker request, and an agent_token_issue_denied record.
func TestDispatcherStartAbortsOnCeilingOrphaned(t *testing.T) {
	f := newMintFixture(t, "start-orphan")
	setBackfillCompleted(t, f.store)
	a := f.agent(t, "start-orphan-agent", AgentRoleFull, state.PhaseStopped)

	rec := doRequest(t, f.srv, http.MethodPost, "/api/v1/agents/"+a.ID+"/start", nil)
	assertCeilingDenied(t, rec)
	assert.False(t, f.client.startCalled, "no broker request")
	assertIssueDeniedAudit(t, f.store, a.ID, mintSiteStart, string(DenyCauseCeilingOrphaned))
}

// A mint denial at the start site mints nothing, so it revokes nothing: a
// credential the agent held before the start request stays active.
func TestDispatcherStartMintDenialKeepsExistingCredential(t *testing.T) {
	f := newMintFixture(t, "start-keep-cred")
	setBackfillCompleted(t, f.store)
	a := f.agent(t, "start-keep-cred-agent", AgentRoleFull, state.PhaseStopped)
	jti := "start-keep-cred-jti"
	insertTestAgentCredential(t, f.store, a.ID, f.projectID, jti)
	before := getTestAgentCredential(t, f.store, jti)
	require.Nil(t, before.RevokedAt)

	rec := doRequest(t, f.srv, http.MethodPost, "/api/v1/agents/"+a.ID+"/start", nil)
	assertCeilingDenied(t, rec)
	assert.False(t, f.client.startCalled, "no broker request")
	assertIssueDeniedAudit(t, f.store, a.ID, mintSiteStart, string(DenyCauseCeilingOrphaned))
	assertCredentialUnrevoked(t, f.store, jti, before)
}

// A mint denial at the create site mints nothing, so it revokes nothing: a
// credential already recorded for the agent stays active.
func TestDispatcherCreateMintDenialKeepsExistingCredential(t *testing.T) {
	f := newMintFixture(t, "create-keep-cred")
	setBackfillCompleted(t, f.store)
	a := f.agent(t, "create-keep-cred-agent", AgentRoleFull, state.PhaseCreated)
	jti := "create-keep-cred-jti"
	insertTestAgentCredential(t, f.store, a.ID, f.projectID, jti)
	before := getTestAgentCredential(t, f.store, jti)
	require.Nil(t, before.RevokedAt)

	_, err := f.disp.DispatchAgentCreate(context.Background(), a)
	require.ErrorIs(t, err, authz.ErrProvenanceMissing)
	assert.False(t, f.client.createCalled, "no broker create")
	assertIssueDeniedAudit(t, f.store, a.ID, mintSiteCreate, string(DenyCauseCeilingOrphaned))
	assertCredentialUnrevoked(t, f.store, jti, before)
}

// A lookup fault at the create mint: 503, no broker create, no agent row.
func TestDispatcherCreateAbortsOnCeilingLookupError(t *testing.T) {
	f := newMintFixture(t, "create-lookup")
	f.srv.setTestAuthzStore(&edgeReadErrStore{Store: f.store})

	rec := doRequest(t, f.srv, http.MethodPost, "/api/v1/projects/"+f.projectID+"/agents",
		CreateAgentRequest{Name: "lookup-child"})
	require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
	assert.Equal(t, ErrCodeUnavailable, decodeTargetAPIError(t, rec).Code)
	assert.False(t, f.client.createCalled, "no broker create")
	_, err := f.store.GetAgentBySlug(context.Background(), f.projectID, "lookup-child")
	assert.ErrorIs(t, err, store.ErrNotFound, "no agent row left")

	recs, _, err := f.store.ListMutationAudits(context.Background(), store.MutationAuditFilter{
		MutationType: mutationTypeAgentTokenIssueDenied,
	})
	require.NoError(t, err)
	require.Len(t, recs, 1)
	assert.JSONEq(t, `{"site":"create","deny_cause":"lookup_error"}`, recs[0].AfterSummary)
}

// Restart with no edge after the backfill returns the mapped error before
// any broker request.
func TestDispatcherRestartAbortsOnMintError(t *testing.T) {
	f := newMintFixture(t, "restart-orphan")
	setBackfillCompleted(t, f.store)
	a := f.agent(t, "restart-orphan-agent", AgentRoleFull, state.PhaseRunning)

	err := f.disp.DispatchAgentRestart(context.Background(), a)
	require.ErrorIs(t, err, authz.ErrProvenanceMissing)
	assert.False(t, f.client.restartCalled, "no broker request")
	rec := httptest.NewRecorder()
	require.True(t, writeAgentTokenIssueError(rec, err))
	assertCeilingDenied(t, rec)
	assertIssueDeniedAudit(t, f.store, a.ID, mintSiteRestart, string(DenyCauseCeilingOrphaned))
	recs := issueDeniedAudits(t, f.store, a.ID)
	assert.Equal(t, mintAuditSystemActorKind, recs[0].ActorPrincipalKind, "hub-initiated restart")
	assert.Equal(t, mintAuditSystemActorID, recs[0].ActorPrincipalID)
}

// Reset-auth whose mint is denied or cannot be evaluated returns the mapped
// status before any broker request, hands no token to the broker, and writes
// an agent_token_issue_denied record naming the reset_auth site.
func TestResetAuthAbortsOnMintError(t *testing.T) {
	t.Run("no edge after the backfill", func(t *testing.T) {
		f := newMintFixture(t, "reset-orphan")
		setBackfillCompleted(t, f.store)
		a := f.agent(t, "reset-orphan-agent", AgentRoleFull, state.PhaseRunning)

		rec := doRequest(t, f.srv, http.MethodPost, "/api/v1/agents/"+a.ID+"/reset-auth", nil)
		assertCeilingDenied(t, rec)
		assert.False(t, f.client.resetAuthCalled, "no broker request")
		assert.Empty(t, f.client.resetAuthToken, "no token handed to the broker")
		assertIssueDeniedAudit(t, f.store, a.ID, mintSiteResetAuth, string(DenyCauseCeilingOrphaned))
	})

	t.Run("edge lookup fault", func(t *testing.T) {
		f := newMintFixture(t, "reset-lookup")
		a := f.agent(t, "reset-lookup-agent", AgentRoleFull, state.PhaseRunning)
		f.edge(t, store.DelegationPrincipalUser, f.userID, a.ID, ceilPrincip, provSession)
		f.srv.setTestAuthzStore(&edgeReadErrStore{Store: f.store})

		rec := doRequest(t, f.srv, http.MethodPost, "/api/v1/agents/"+a.ID+"/reset-auth", nil)
		require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
		assert.Equal(t, ErrCodeUnavailable, decodeTargetAPIError(t, rec).Code)
		assert.False(t, f.client.resetAuthCalled, "no broker request")
		assert.Empty(t, f.client.resetAuthToken, "no token handed to the broker")
		assertIssueDeniedAudit(t, f.store, a.ID, mintSiteResetAuth, mintErrorClassLookup)
	})
}

// Start and restart each pass their own mint site to buildStartEnv, and the
// audit record names it. buildStartEnv rejects any other site before a mint
// or a broker request.
func TestBuildStartEnvMintSiteFromCaller(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name     string
		site     mintSite
		dispatch func(f *mintFixture, a *store.Agent) error
	}{
		{name: "start", site: mintSiteStart, dispatch: func(f *mintFixture, a *store.Agent) error {
			return f.disp.DispatchAgentStart(ctx, a, "", false)
		}},
		{name: "restart", site: mintSiteRestart, dispatch: func(f *mintFixture, a *store.Agent) error {
			return f.disp.DispatchAgentRestart(ctx, a)
		}},
		{name: "create site", site: mintSiteCreate, dispatch: func(f *mintFixture, a *store.Agent) error {
			_, err := f.disp.buildStartEnv(ctx, a, "TestCaller", mintSiteCreate)
			return err
		}},
		{name: "unknown site", site: mintSite("resume"), dispatch: func(f *mintFixture, a *store.Agent) error {
			_, err := f.disp.buildStartEnv(ctx, a, "TestCaller", mintSite("resume"))
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			slug := "site-" + strings.ReplaceAll(tc.name, " ", "-")
			f := newMintFixture(t, slug)
			setBackfillCompleted(t, f.store)
			a := f.agent(t, slug+"-agent", AgentRoleFull, state.PhaseRunning)

			err := tc.dispatch(f, a)
			require.Error(t, err)
			assert.False(t, f.client.startCalled, "no broker start")
			assert.False(t, f.client.restartCalled, "no broker restart")
			switch tc.site {
			case mintSiteStart, mintSiteRestart:
				require.ErrorIs(t, err, authz.ErrProvenanceMissing)
				assertIssueDeniedAudit(t, f.store, a.ID, tc.site, string(DenyCauseCeilingOrphaned))
			default:
				assert.NotErrorIs(t, err, authz.ErrProvenanceMissing)
				assert.Contains(t, err.Error(), "unsupported mint site")
				assert.Empty(t, issueDeniedAudits(t, f.store, a.ID), "no mint attempted")
			}
		})
	}
}

// Refresh mints with the stored ancestry, not the presented token's.
func TestRefreshUsesStoredAncestry(t *testing.T) {
	f := newMintFixture(t, "refresh-anc")
	a := f.agent(t, "refresh-anc-agent", AgentRoleFull, state.PhaseRunning)
	f.edge(t, store.DelegationPrincipalUser, f.userID, a.ID, ceilPrincip, provSession)

	tok := refreshedToken(t, f.refresh(t, a, []string{f.userID, tid("refresh-anc-other")}))
	assert.Equal(t, a.Ancestry, f.tokenClaims(t, tok).Ancestry)
}

// After a stored role raise, the refreshed scopes stay within the edge
// ceiling.
func TestRefreshRespectsEdgeCeiling(t *testing.T) {
	f := newMintFixture(t, "refresh-ceil")
	ctx := context.Background()
	f.srv.setTestMintDevAuthOverride(false)
	a := f.agent(t, "refresh-ceil-agent", AgentRoleReadOnly, state.PhaseRunning)
	ceiling := readonlyCoverageCeiling()
	f.edge(t, store.DelegationPrincipalUser, f.userID, a.ID, ceiling, provSession)

	a.AppliedConfig.AgentRole = string(AgentRoleFull)
	require.NoError(t, f.store.UpdateAgent(ctx, a))

	scopes := f.tokenClaims(t, refreshedToken(t, f.refresh(t, a, a.Ancestry))).Scopes
	require.NotEmpty(t, scopes)
	for _, sc := range scopes {
		assert.True(t, ceilingAllowsScope(ceiling, sc), "scope %s outside the ceiling", sc)
	}
	assert.NotContains(t, scopes, ScopeAgentCreate)
}

// Refresh with no edge after the backfill is 403; an edge lookup fault is
// 503. Neither issues a token.
func TestRefreshNoEdgeDenies(t *testing.T) {
	f := newMintFixture(t, "refresh-noedge")
	setBackfillCompleted(t, f.store)
	a := f.agent(t, "refresh-noedge-agent", AgentRoleFull, state.PhaseRunning)

	rec := f.refresh(t, a, a.Ancestry)
	assertCeilingDenied(t, rec)
	assert.NotContains(t, rec.Body.String(), `"token"`)
	assertIssueDeniedAudit(t, f.store, a.ID, mintSiteRefresh, string(DenyCauseCeilingOrphaned))
}

func TestRefreshEdgeLookupError503(t *testing.T) {
	f := newMintFixture(t, "refresh-lookup")
	a := f.agent(t, "refresh-lookup-agent", AgentRoleFull, state.PhaseRunning)
	f.edge(t, store.DelegationPrincipalUser, f.userID, a.ID, ceilPrincip, provSession)
	f.srv.setTestAuthzStore(&edgeReadErrStore{Store: f.store})

	rec := f.refresh(t, a, a.Ancestry)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
	assert.NotContains(t, rec.Body.String(), `"token"`)
	assertIssueDeniedAudit(t, f.store, a.ID, mintSiteRefresh, mintErrorClassLookup)
}

// The dev-auth full override is narrowed by a bounded ceiling.
func TestDevAuthOverrideDoesNotExceedCeiling(t *testing.T) {
	f := newMintFixture(t, "devauth-ceil")
	require.True(t, f.srv.authzService.MintDevAuthOverride(), "test server runs with dev auth")
	a := f.agent(t, "devauth-ceil-agent", AgentRoleReadOnly, state.PhaseRunning)
	ceiling := readonlyCoverageCeiling()
	f.edge(t, store.DelegationPrincipalUser, f.userID, a.ID, ceiling, provSession)

	token, err := f.srv.issueAgentTokenForTest(context.Background(), a)
	require.NoError(t, err)
	assert.ElementsMatch(t, filterScopes(ScopesForRole(AgentRoleFull), ceiling, ScopeCeilings{}), f.tokenClaims(t, token).Scopes)
	assert.NotContains(t, f.tokenClaims(t, token).Scopes, ScopeAgentCreate)
}

// An explicit role-none agent is minted a token: without dev auth it holds
// no role scopes; with dev auth it is raised to full and bounded by the
// chain ceiling.
func TestRoleNoneMintIssuesRoleDerivedScopes(t *testing.T) {
	f := newMintFixture(t, "none-mint")
	ctx := context.Background()
	a := f.agent(t, "none-mint-agent", AgentRoleNone, state.PhaseRunning)
	ceiling := readonlyCoverageCeiling()
	f.edge(t, store.DelegationPrincipalUser, f.userID, a.ID, ceiling, provSession)

	f.srv.setTestMintDevAuthOverride(false)
	token, err := f.srv.issueAgentTokenForTest(ctx, a)
	require.NoError(t, err)
	// No role scopes; the token service issues its default status scope for
	// an empty set.
	assert.Equal(t, []AgentTokenScope{ScopeAgentStatusUpdate}, f.tokenClaims(t, token).Scopes, "without dev auth")

	f.srv.setTestMintDevAuthOverride(true)
	token, err = f.srv.issueAgentTokenForTest(ctx, a)
	require.NoError(t, err)
	assert.ElementsMatch(t, filterScopes(ScopesForRole(AgentRoleFull), ceiling, ScopeCeilings{}), f.tokenClaims(t, token).Scopes)
}

// A grandchild mints within its parent's current edge ceiling after that
// edge is replaced by a narrower one; the GCP token scope follows the chain.
func TestMintUsesChainCeiling(t *testing.T) {
	f := newMintFixture(t, "chain-mint")
	ctx := context.Background()
	f.srv.setTestMintDevAuthOverride(false)
	saID := tid("chain-mint-sa")

	parent := f.agent(t, "chain-mint-parent", AgentRoleFull, state.PhaseRunning)
	child := f.agent(t, "chain-mint-child", AgentRoleFull, state.PhaseRunning)
	child.Ancestry = []string{f.userID, parent.ID}
	child.AppliedConfig.GCPIdentity = &store.GCPIdentityConfig{MetadataMode: store.GCPMetadataModeAssign, ServiceAccountID: saID}
	require.NoError(t, f.store.UpdateAgent(ctx, child))

	broad := boundedCeiling(sortedUniqueIDs(append(agentScopeCoverage(ScopesForRole(AgentRoleFull)), "gcp_service_account.assign"))...)
	f.edge(t, store.DelegationPrincipalUser, f.userID, parent.ID, broad, provSession)
	f.edge(t, store.DelegationPrincipalAgent, parent.ID, child.ID, broad, provAgent)

	token, err := f.srv.issueAgentTokenForTest(ctx, child)
	require.NoError(t, err)
	before := f.tokenClaims(t, token).Scopes
	assert.Contains(t, before, ScopeAgentCreate)
	assert.Contains(t, before, GCPTokenScopeForSA(saID))

	// Replace the parent's edge with the readonly coverage ceiling.
	revokeDelegateEdges(t, f.store, parent.ID)
	narrow := readonlyCoverageCeiling()
	f.edge(t, store.DelegationPrincipalUser, f.userID, parent.ID, narrow, provSession)

	token, err = f.srv.issueAgentTokenForTest(ctx, child)
	require.NoError(t, err)
	after := f.tokenClaims(t, token).Scopes
	for _, sc := range after {
		assert.True(t, ceilingAllowsScope(narrow, sc), "scope %s outside the parent's current ceiling", sc)
	}
	assert.NotContains(t, after, ScopeAgentCreate)
	assert.NotContains(t, after, GCPTokenScopeForSA(saID))
}

// A chain with an unrecorded hop above a bounded hop folds to the bounded
// ceiling. The mint does not strip a recordedProvenanceRequired scope inside
// that ceiling; the step-10 walk denies the permission at use on the
// unrecorded hop, and a permission inside the bounded set that does not need
// recorded provenance is allowed.
func TestMixedChainMintKeepsScopeWalkDeniesAtUse(t *testing.T) {
	f := newMintFixture(t, "mixed-chain")
	ctx := context.Background()
	f.srv.setTestMintDevAuthOverride(false)
	sa := scaCreateSA(t, f.store, f.projectID)

	parent := f.agent(t, "mixed-chain-parent", AgentRoleFull, state.PhaseRunning)
	child := f.agent(t, "mixed-chain-child", AgentRoleFull, state.PhaseRunning)
	child.Ancestry = []string{f.userID, parent.ID}
	require.NoError(t, f.store.UpdateAgent(ctx, child))
	f.edge(t, store.DelegationPrincipalUser, f.userID, parent.ID, store.EffectCeiling{}, store.AuthorityProvenance{})
	childCeiling := boundedCeiling("project.read", "gcp_service_account.assign", "agent.create")
	f.edge(t, store.DelegationPrincipalAgent, parent.ID, child.ID, childCeiling, provAgent)
	require.True(t, authz.RecordedProvenanceRequired["gcp_service_account.assign"])

	chain, err := f.srv.authzService.ChainEffectCeiling(ctx, child)
	require.NoError(t, err)
	require.Equal(t, store.EffectCeilingBounded, chain.Ceiling.Kind)
	require.Equal(t, 1, chain.UnrecordedHops)

	token, err := f.srv.issueAgentTokenForTest(ctx, child)
	require.NoError(t, err)
	claims := f.tokenClaims(t, token)
	assert.Contains(t, claims.Scopes, ScopeAgentSAAssign, "the mint does not strip the scope")

	// The mixed chain issues no more than the all-unrecorded chain above it:
	// every child scope is in the parent's minted set (same role and config)
	// and inside the child's bounded edge ceiling.
	parentToken, err := f.srv.issueAgentTokenForTest(ctx, parent)
	require.NoError(t, err)
	parentScopes := f.tokenClaims(t, parentToken).Scopes
	for _, sc := range claims.Scopes {
		assert.Contains(t, parentScopes, sc, "child scope %s outside the all-unrecorded parent mint", sc)
		assert.True(t, ceilingAllowsScope(childCeiling, sc), "child scope %s outside the child's edge ceiling", sc)
	}

	identity := &agentIdentityWrapper{AgentTokenClaims: claims}
	actx := contextWithIdentity(ctx, identity)
	assertUnrecordedDeny(t, f.srv.authzService.CheckAccess(actx, identity, gcpServiceAccountResource(sa), ActionAssign))
	require.False(t, authz.RecordedProvenanceRequired["agent.create"])
	create := f.srv.authzService.CheckAccess(actx, identity,
		Resource{Type: "agent", ParentType: "project", ParentID: f.projectID}, ActionCreate)
	assert.True(t, create.Allowed, "agent.create inside the bounded set: reason %q", create.Reason)
}

// A child created through DevAuthMiddleware: the create mint and a refresh
// both yield the dev-auth full scope set.
func TestDevAuthChildMintAndRefresh(t *testing.T) {
	f := newMintFixture(t, "dev-mint")
	rec := doRequest(t, f.srv, http.MethodPost, "/api/v1/projects/"+f.projectID+"/agents",
		CreateAgentRequest{Name: "dev-mint-child"})
	require.True(t, rec.Code == http.StatusCreated || rec.Code == http.StatusAccepted, "create: %d %s", rec.Code, rec.Body.String())
	require.True(t, f.client.createCalled)
	full := ScopesForRole(AgentRoleFull)
	assert.ElementsMatch(t, full, f.tokenClaims(t, f.client.lastCreateReq.AgentToken).Scopes, "create mint")

	child, err := f.store.GetAgentBySlug(context.Background(), f.projectID, "dev-mint-child")
	require.NoError(t, err)
	tok := refreshedToken(t, f.refresh(t, child, child.Ancestry))
	assert.ElementsMatch(t, full, f.tokenClaims(t, tok).Scopes, "refresh")
}

// With dev-local authority disabled, a dev-created child gets no token at
// start or refresh, and the walk denies with the same cause.
func TestDevLocalEdgeDeniedWhenDevAuthDisabled(t *testing.T) {
	f := newMintFixture(t, "dev-off")
	child := devCreatedChild(t, f, "dev-off-child")
	f.srv.setDevLocalAuthorityEnabled(false)

	// Start mint: 403 ceiling_source_not_allowed, no broker request.
	err := f.disp.DispatchAgentStart(context.Background(), child, "", false)
	rec := httptest.NewRecorder()
	require.True(t, writeAgentTokenIssueError(rec, err), "err %v", err)
	assertCeilingDenied(t, rec)
	assert.ErrorIs(t, err, authz.ErrSourceNotAllowed)
	assert.False(t, f.client.startCalled)
	assertIssueDeniedAudit(t, f.store, child.ID, mintSiteStart, string(DenyCauseCeilingSourceNotAllowed))

	// Refresh: 403, no token.
	rec = f.refresh(t, child, child.Ancestry)
	assertCeilingDenied(t, rec)
	assert.NotContains(t, rec.Body.String(), `"token"`)

	// The delegation walk for the child denies with the same cause.
	var cause DenyCause
	var allowed bool
	allowed, _, err = f.srv.authzService.WalkDelegationChainWithCause(context.Background(),
		Resource{Type: "agent", ParentType: "project", ParentID: f.projectID}, ActionCreate, "agent.create",
		child.ID, true, store.RoleScopeProject, f.projectID, nil, &cause)
	require.NoError(t, err)
	assert.False(t, allowed)
	assert.Equal(t, DenyCauseCeilingSourceNotAllowed, cause)
}

// With dev auth enabled, a dev_local edge whose delegator is not the dev
// user, or whose dev user is suspended, gets no token at mint or refresh; a
// dev user lookup fault is 503.
func TestDevLocalEdgeDeniedWhenDevUserInactive(t *testing.T) {
	ctx := context.Background()

	t.Run("delegator is not the dev user", func(t *testing.T) {
		f := newMintFixture(t, "devu-other")
		a := f.agent(t, "devu-other-agent", AgentRoleFull, state.PhaseStopped)
		f.edge(t, store.DelegationPrincipalUser, f.userID, a.ID, ceilPrincip, provDevLocal)

		err := f.disp.DispatchAgentStart(ctx, a, "", false)
		require.ErrorIs(t, err, authz.ErrSourceNotAllowed)
		assert.False(t, f.client.startCalled)
		assertIssueDeniedAudit(t, f.store, a.ID, mintSiteStart, string(DenyCauseCeilingSourceNotAllowed))
		assertCeilingDenied(t, f.refresh(t, a, a.Ancestry))
	})

	t.Run("dev user suspended", func(t *testing.T) {
		f := newMintFixture(t, "devu-susp")
		a := f.agent(t, "devu-susp-agent", AgentRoleFull, state.PhaseStopped)
		f.edge(t, store.DelegationPrincipalUser, DevUserID, a.ID, ceilPrincip, provDevLocal)
		_, err := f.srv.issueAgentTokenForTest(ctx, a)
		require.NoError(t, err, "control: active dev user")

		u, err := f.store.GetUser(ctx, DevUserID)
		require.NoError(t, err)
		u.Status = "suspended"
		require.NoError(t, f.store.UpdateUser(ctx, u))

		rec := httptest.NewRecorder()
		// This case pins the mint-time ceiling refusal; the dispatcher's
		// standing check (ptone/scion#3433), which refuses an inactive root
		// before any mint, is taken out of the way for it.
		f.disp.requiredStandingCheck = nil
		err = f.disp.DispatchAgentStart(ctx, a, "", false)
		require.True(t, writeAgentTokenIssueError(rec, err), "err %v", err)
		assertCeilingDenied(t, rec)
		assert.False(t, f.client.startCalled)
		assertIssueDeniedAudit(t, f.store, a.ID, mintSiteStart, string(DenyCauseCeilingSourceNotAllowed))
		assertCeilingDenied(t, f.refresh(t, a, a.Ancestry))
	})

	t.Run("dev user lookup fault", func(t *testing.T) {
		f := newMintFixture(t, "devu-fault")
		a := f.agent(t, "devu-fault-agent", AgentRoleFull, state.PhaseRunning)
		f.edge(t, store.DelegationPrincipalUser, DevUserID, a.ID, ceilPrincip, provDevLocal)
		f.srv.setTestAuthzStore(newGetUserErrStore(f.store, DevUserID))

		rec := f.refresh(t, a, a.Ancestry)
		require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
		assertIssueDeniedAudit(t, f.store, a.ID, mintSiteRefresh, mintErrorClassLookup)
	})
}

func TestAllMintSitesPopulateIdentityParityClaims(t *testing.T) {
	f := newMintFixture(t, "parity")
	ctx := context.Background()
	a := f.agent(t, "parity-agent", AgentRoleFull, state.PhaseRunning)
	require.NotEmpty(t, a.RuntimeBrokerID, "fixture agent should have a runtime broker")
	a.Name = "Parity Display Name"
	a.Template = "deployer"
	require.NoError(t, f.store.UpdateAgent(ctx, a))

	f.edge(t, store.DelegationPrincipalUser, f.userID, a.ID, store.EffectCeiling{}, provSession)

	assertParityClaims := func(t *testing.T, site string, tok string) {
		t.Helper()
		c := f.tokenClaims(t, tok)
		assert.Equal(t, a.ID, c.Subject, site)
		assert.Equal(t, a.ProjectID, c.ProjectID, site)
		assert.Equal(t, a.Slug, c.AgentName, site)
		assert.Equal(t, a.Ancestry, c.Ancestry, site)
		assert.Equal(t, f.userID, c.RootUser, site)
		assert.Equal(t, "agent", c.TokenKind, site)
		assert.Equal(t, "deployer", c.Template, site)
		assert.Equal(t, string(AgentRoleFull), c.Role, site)
		assert.Equal(t, a.RuntimeBrokerID, c.Broker, site)
		assert.Equal(t, CurrentAgentScopeSchema, c.ScopeSchema, site)
	}

	_, err := f.disp.DispatchAgentCreate(ctx, a)
	require.NoError(t, err)
	assertParityClaims(t, "create", f.client.lastCreateReq.AgentToken)

	require.NoError(t, f.disp.DispatchAgentStart(ctx, a, "", false))
	assertParityClaims(t, "start", f.client.lastResolvedEnv["SCION_AUTH_TOKEN"])

	require.NoError(t, f.disp.DispatchAgentRestart(ctx, a))
	assertParityClaims(t, "restart", f.client.lastRestartResolvedEnv["SCION_AUTH_TOKEN"])

	require.NoError(t, f.disp.DispatchAgentResetAuth(ctx, a))
	assertParityClaims(t, "reset-auth", f.client.resetAuthToken)

	tok := refreshedToken(t, f.refresh(t, a, a.Ancestry))
	assertParityClaims(t, "refresh", tok)

	t.Run("slug falls back to name and empty optional fields stay empty", func(t *testing.T) {
		fallbackAgent := &store.Agent{
			ID:              a.ID,
			ProjectID:       a.ProjectID,
			Slug:            "",
			Name:            "Fallback Display",
			Template:        "",
			RuntimeBrokerID: "",
			Ancestry:        a.Ancestry,
			AppliedConfig:   nil,
		}
		grant, err := f.srv.AuthorizeAgentToken(ctx, fallbackAgent)
		require.NoError(t, err)
		assert.Equal(t, "Fallback Display", grant.AgentName)
		assert.Empty(t, grant.Template)
		assert.Empty(t, grant.Role)
		assert.Empty(t, grant.Broker)
	})
}
