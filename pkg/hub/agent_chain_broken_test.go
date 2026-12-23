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
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/agentauthority"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// hardDeleteChainAgent removes agent from the store the way a hard delete
// does, with its audit record.
func hardDeleteChainAgent(t *testing.T, f *msFixture, agent *store.Agent) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, f.s.WithTx(ctx, func(tx store.Store) error {
		if err := tx.DeleteAgent(ctx, agent.ID); err != nil {
			return err
		}
		return f.srv.hardDeleteAgentTx(ctx, tx, agent, AuditActor{})
	}))
}

func softDeleteChainAgent(t *testing.T, f *msFixture, agent *store.Agent) {
	t.Helper()
	ctx := context.Background()
	now := time.Now()
	_, err := f.s.FinalizeAgentDeletion(ctx, agent.ID, store.DeletionPredicate{}, store.DeletionFinalizeSoft,
		store.DeletionFields{DeletedAt: &now},
		func(ctx context.Context, tx store.Store, row *store.Agent, _ store.DeletionFinalizeMode) error {
			return f.srv.softDeleteAgentTx(ctx, tx, row, AuditActor{})
		})
	require.NoError(t, err)
}

func standingAncestor(t *testing.T, err error) (string, int) {
	t.Helper()
	var d *standingDenial
	require.ErrorAs(t, err, &d)
	return d.AncestorID, d.AncestorDepth
}

// A hard-deleted creator, a soft-deleted creator, a held and deleted
// creator, and a live creator without an edge each have their own reason.
func TestStanding_ChainBreakReasons(t *testing.T) {
	ctx := context.Background()

	t.Run("hard-deleted creator", func(t *testing.T) {
		f := newMSFixture(t, "cb-hard")
		hardDeleteChainAgent(t, f, f.agentA)
		err := f.srv.agentStanding(ctx, f.childC.ID)
		requireStandingReason(t, err, standingReasonChainAncestorMissing)
		id, depth := standingAncestor(t, err)
		assert.Equal(t, f.agentA.ID, id)
		assert.Equal(t, 1, depth)
	})
	t.Run("soft-deleted creator", func(t *testing.T) {
		f := newMSFixture(t, "cb-soft")
		softDeleteChainAgent(t, f, f.agentA)
		err := f.srv.agentStanding(ctx, f.childC.ID)
		requireStandingReason(t, err, standingReasonChainDeleted)
		id, _ := standingAncestor(t, err)
		assert.Equal(t, f.agentA.ID, id)
	})
	t.Run("held and soft-deleted creator is held", func(t *testing.T) {
		f := newMSFixture(t, "cb-heldsoft")
		f.hold(f.agentA.ID, f.userID)
		markAgentSoftDeletedAt(t, ctx, f.s, f.agentA.ID, time.Now())
		requireStandingReason(t, f.srv.agentStanding(ctx, f.childC.ID), standingReasonChainHeld)
	})
	t.Run("live creator without an edge", func(t *testing.T) {
		f := newMSFixture(t, "cb-noedge")
		mid := f.newAgentRow("mid-noedge", f.userID, f.userID, []string{f.userID})
		child := f.newAgentRow("child-of-noedge", mid.ID, mid.ID, []string{f.userID, mid.ID})
		f.edge(store.DelegationPrincipalAgent, mid.ID, child)
		requireStandingReason(t, f.srv.agentStanding(ctx, child.ID), standingReasonChainBroken)
	})
}

// A broken chain is refused with the delegation_chain_broken reason and not
// the suspended text; a hold and a removed root keep the suspended text.
func TestStartGate_ChainBrokenCopy(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		break_ func(f *msFixture)
	}{
		{"hard-deleted", func(f *msFixture) { hardDeleteChainAgent(t, f, f.agentA) }},
		{"soft-deleted", func(f *msFixture) { softDeleteChainAgent(t, f, f.agentA) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMSFixture(t, "gate-"+tc.name)
			tc.break_(f)
			r := f.srv.startGate(ctx, f.childC, startEntryStart)
			require.NotNil(t, r)
			assert.Equal(t, http.StatusConflict, r.HTTPStatus)
			assert.Equal(t, DelegationChainBrokenReason, r.Details["reason"])
			assert.Equal(t, agentChainBrokenMessage, r.Message)
			assert.NotContains(t, r.Message, "suspended")
			assert.NotContains(t, r.Message, "lift the hold")
			assert.NotContains(t, r.Details, "missingAncestorId", "no caller identity: nothing is named")
		})
	}

	t.Run("hold keeps the suspended copy", func(t *testing.T) {
		f := newMSFixture(t, "gate-hold")
		f.hold(f.agentA.ID, f.userID)
		r := f.srv.startGate(ctx, f.childC, startEntryStart)
		require.NotNil(t, r)
		assert.Equal(t, agentSuspendedConflictMessage, r.Message)
		assert.NotContains(t, r.Details, "reason")
	})
	t.Run("held before deleted keeps the suspended copy", func(t *testing.T) {
		f := newMSFixture(t, "gate-heldsoft")
		f.hold(f.agentA.ID, f.userID)
		markAgentSoftDeletedAt(t, ctx, f.s, f.agentA.ID, time.Now())
		r := f.srv.startGate(ctx, f.childC, startEntryStart)
		require.NotNil(t, r)
		assert.Equal(t, agentSuspendedConflictMessage, r.Message)
	})
	t.Run("removed root keeps the suspended copy", func(t *testing.T) {
		f := newMSFixture(t, "gate-root")
		f.dropBindings(f.userID)
		r := f.srv.startGate(ctx, f.agentA, startEntryStart)
		require.NotNil(t, r)
		assert.Equal(t, agentSuspendedConflictMessage, r.Message)
		assert.NotContains(t, r.Details, "reason")
	})
}

// Only a caller entitled to the missing ancestor is told which one it is;
// an agent, even one with agent.read on the project, never is.
func TestStartGate_ChainBrokenAncestorVisibility(t *testing.T) {
	f := newMSFixture(t, "gate-vis")
	hardDeleteChainAgent(t, f, f.agentA)

	ownerCtx := contextWithIdentity(context.Background(), f.ownerIdentity())
	r := f.srv.startGate(ownerCtx, f.childC, startEntryStart)
	require.NotNil(t, r)
	assert.Equal(t, f.agentA.ID, r.Details["missingAncestorId"])
	assert.Equal(t, f.agentA.Slug, r.Details["missingAncestorSlug"], "slug recorded by the hard delete audit")

	agentCtx := contextWithIdentity(context.Background(), f.agentIdentity(f.childC))
	r = f.srv.startGate(agentCtx, f.childC, startEntryStart)
	require.NotNil(t, r)
	assert.Equal(t, DelegationChainBrokenReason, r.Details["reason"])
	assert.NotContains(t, r.Details, "missingAncestorId")
	assert.NotContains(t, r.Details, "missingAncestorSlug")

	stranger := NewAuthenticatedUser(tid("gate-vis-stranger"), "stranger@test.com", "Stranger", "member", "web")
	strangerCtx := contextWithIdentity(context.Background(), stranger)
	r = f.srv.startGate(strangerCtx, f.childC, startEntryStart)
	require.NotNil(t, r)
	assert.NotContains(t, r.Details, "missingAncestorId")
}

// The soft-deleted ancestor shows its row's slug to an entitled operator.
func TestStartGate_ChainBrokenSoftDeletedSlug(t *testing.T) {
	f := newMSFixture(t, "gate-softslug")
	softDeleteChainAgent(t, f, f.agentA)
	ownerCtx := contextWithIdentity(context.Background(), f.ownerIdentity())
	r := f.srv.startGate(ownerCtx, f.childC, startEntryStart)
	require.NotNil(t, r)
	assert.Equal(t, f.agentA.ID, r.Details["missingAncestorId"])
	assert.Equal(t, f.agentA.Slug, r.Details["missingAncestorSlug"])
}

func TestHistoricalAgentSlug(t *testing.T) {
	f := newMSFixture(t, "slug-audit")
	ctx := context.Background()

	assert.Equal(t, "", historicalAgentSlug(ctx, f.s, "no-such-agent"), "miss")

	hardDeleteChainAgent(t, f, f.agentA)
	assert.Equal(t, f.agentA.Slug, historicalAgentSlug(ctx, f.s, f.agentA.ID), "hit")

	// A delete recorded before slugs were kept has no slug to return.
	require.NoError(t, f.s.CreateMutationAudit(ctx, &store.MutationAuditRecord{
		MutationType: mutationTypeAgentHardDelete, TargetType: "agent", TargetID: "legacy-agent",
		AfterSummary: `{"op_id":"x","edges_deactivated":1}`, Timestamp: time.Now(),
		ActorPrincipalKind: "system", ActorPrincipalID: "hub",
	}))
	assert.Equal(t, "", historicalAgentSlug(ctx, f.s, "legacy-agent"))
}

func getAgentAuthority(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var resp struct {
		Authority map[string]any `json:"authority"`
	}
	require.NoError(t, json.Unmarshal(body, &resp), string(body))
	return resp.Authority
}

// GET /api/v1/agents/{id}: an agent never learns the ancestor, an entitled
// operator learns its ID and, for a hard-deleted one, its historical slug.
func TestAgentAuthority_AncestorVisibility(t *testing.T) {
	f := newMSFixture(t, "auth-vis")
	hardDeleteChainAgent(t, f, f.agentA)
	path := "/api/v1/agents/" + f.childC.ID

	selfRec := doRequestWithAgentToken(t, f.srv, http.MethodGet, path, nil, f.agentToken(f.childC))
	require.Equal(t, http.StatusOK, selfRec.Code, selfRec.Body.String())
	// The agent record's own createdBy/ownerId/ancestry name its creator;
	// the authority section must not add the ancestor's ID or slug.
	selfAuth := getAgentAuthority(t, selfRec.Body.Bytes())
	require.NotNil(t, selfAuth)
	assert.Equal(t, api.AgentAuthorityOrphaned, selfAuth["state"])
	selfJSON, err := json.Marshal(selfAuth)
	require.NoError(t, err)
	assert.NotContains(t, string(selfJSON), f.agentA.ID)
	assert.NotContains(t, string(selfJSON), f.agentA.Slug)
	selfPrincipal, _ := selfAuth["principal"].(map[string]any)
	require.NotNil(t, selfPrincipal)
	assert.NotContains(t, selfPrincipal, "id")
	assert.NotContains(t, selfPrincipal, "slug")

	opRec := doRequestAsIdentity(t, f.srv, f.ownerIdentity(), http.MethodGet, path, nil)
	require.Equal(t, http.StatusOK, opRec.Code, opRec.Body.String())
	principal, _ := getAgentAuthority(t, opRec.Body.Bytes())["principal"].(map[string]any)
	require.NotNil(t, principal)
	assert.Equal(t, f.agentA.ID, principal["id"])
	assert.Equal(t, f.agentA.Slug, principal["slug"])
	assert.Equal(t, true, principal["deleted"])
}

func TestAgentAuthorityReader_PrincipalVisibleRejectsAgents(t *testing.T) {
	f := newMSFixture(t, "reader-agent")
	ctx := context.Background()
	hardDeleteChainAgent(t, f, f.agentA)
	p := api.AgentAuthorityPrincipal{Kind: store.DelegationPrincipalAgent, ID: f.agentA.ID, Deleted: true}

	asAgent := f.srv.newAgentAuthorityReader(f.agentIdentity(f.childC))
	assert.False(t, asAgent.principalVisible(ctx, f.childC, p))
	userP := api.AgentAuthorityPrincipal{Kind: store.DelegationPrincipalUser, ID: f.userID}
	assert.False(t, asAgent.principalVisible(ctx, f.childC, userP))

	asOwner := f.srv.newAgentAuthorityReader(f.ownerIdentity())
	assert.True(t, asOwner.principalVisible(ctx, f.childC, p))
}

// Token refresh by the agent: a broken chain returns the delegation ceiling
// denial with the repair pointer and no ancestor; a hold is the bare
// forbidden answer.
func TestTokenRefresh_ChainBrokenIsAgentSafe(t *testing.T) {
	f := newMSFixture(t, "refresh-broken")
	hardDeleteChainAgent(t, f, f.agentA)
	path := "/api/v1/agents/" + f.childC.ID + "/token/refresh"

	rec := doRequestWithAgentToken(t, f.srv, http.MethodPost, path, nil, f.agentToken(f.childC))
	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	var body struct {
		Error struct {
			Message string         `json:"message"`
			Details map[string]any `json:"details"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body), rec.Body.String())
	assert.Equal(t, "delegation_ceiling", body.Error.Details["denied_by"])
	assert.Equal(t, DelegationChainBrokenReason, body.Error.Details["reason"])
	assert.Contains(t, body.Error.Message, "reincarnate")
	assert.NotContains(t, rec.Body.String(), f.agentA.ID)
	assert.NotContains(t, rec.Body.String(), f.agentA.Slug)
}

func TestTokenRefresh_HeldChainStaysBare(t *testing.T) {
	f := newMSFixture(t, "refresh-held")
	f.hold(f.agentA.ID, f.userID)
	markAgentSoftDeletedAt(t, context.Background(), f.s, f.agentA.ID, time.Now())
	path := "/api/v1/agents/" + f.childC.ID + "/token/refresh"
	rec := doRequestWithAgentToken(t, f.srv, http.MethodPost, path, nil, f.agentToken(f.childC))
	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	assert.NotContains(t, rec.Body.String(), DelegationChainBrokenReason)
	assert.NotContains(t, rec.Body.String(), "delegation_ceiling")
}

func TestWriteAgentTokenIssueError_ChainBrokenStanding(t *testing.T) {
	denial := denyStandingAncestor(standingReasonChainAncestorMissing, "agent-1", "ancestor-1", 1)
	for _, site := range []mintSite{mintSiteStart, mintSiteRefresh} {
		rec := httptest.NewRecorder()
		err := &agentTokenIssueError{Site: site, Standing: true, ChainBroken: true, Err: denial}
		require.True(t, writeAgentTokenIssueError(rec, err))
		assert.NotContains(t, rec.Body.String(), "ancestor-1")
		assert.Contains(t, rec.Body.String(), DelegationChainBrokenReason)
		assert.NotContains(t, rec.Body.String(), "lift the hold")
	}
}

func TestAgentAuthorityAttention_WarningOnly(t *testing.T) {
	r := healthyPolicyResp()
	r.AgentAuthority = &HealthSummaryAgentAuthority{
		Items: []agentauthority.HealthAgent{
			{AgentID: "a1", AgentSlug: "worker", ProjectID: "p1", ProjectSlug: "ops", State: "orphaned",
				AncestorKind: "agent", AncestorID: "anc-1", AncestorSlug: "boss", AncestorDeleted: true},
			{AgentID: "a2", AgentSlug: "other", ProjectID: "p1", ProjectSlug: "ops", State: "revoked"},
		},
		Total: 3, Truncated: true,
	}
	status, items := deriveHealthSummaryStatus(r)
	assert.Equal(t, HealthStatusHealthy, status, "caller-scoped warnings never degrade the status")
	require.Len(t, items, 3)
	for _, it := range items {
		assert.Equal(t, HealthAttentionWarning, it.Severity)
		assert.Equal(t, HealthAttentionAgentAuthority, it.Kind)
	}
	assert.Equal(t, "Agent ops / worker lost authority (delegation chain broken: agent boss (anc-1) deleted). "+
		"Have an authorized user reincarnate it, or recreate it.", items[0].Message)
	assert.Equal(t, "Agent ops / other lost authority (delegation chain broken). "+
		"Have an authorized user reincarnate it, or recreate it.", items[1].Message)
	assert.Equal(t, "1 more running agent has lost authority", items[2].Message)
}

func healthSummaryAuthority(t *testing.T, srv *Server) *HealthSummaryAgentAuthority {
	t.Helper()
	rec := doRequest(t, srv, http.MethodGet, "/api/v1/admin/health/summary", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var body HealthSummaryResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	require.NotNil(t, body.AgentAuthority)
	return body.AgentAuthority
}

// The health summary lists a running agent whose creator was hard-deleted,
// with the creator's historical slug for a caller entitled to it, and
// leaves out a stopped agent with the same break.
func TestHealthSummary_AgentAuthorityRunningOnly(t *testing.T) {
	f := newMSFixture(t, "hs-authority")
	ctx := context.Background()
	stopped := f.childAgent("stopped-child", f.agentA)
	require.NoError(t, f.s.UpdateAgentStatus(ctx, stopped.ID, store.AgentStatusUpdate{Phase: string(state.PhaseStopped)}))
	hardDeleteChainAgent(t, f, f.agentA)

	sec := healthSummaryAuthority(t, f.srv)
	require.Len(t, sec.Items, 1, "the stopped agent is not listed")
	it := sec.Items[0]
	assert.Equal(t, f.childC.ID, it.AgentID)
	assert.Equal(t, f.agentA.ID, it.AncestorID)
	assert.Equal(t, f.agentA.Slug, it.AncestorSlug)
	assert.True(t, it.AncestorDeleted)

	// An agent caller gets an empty section, never an ancestor.
	empty := healthSummaryAuthorityFor(t, f.srv, contextWithIdentity(ctx, f.agentIdentity(f.childC)))
	assert.Empty(t, empty.Items)
}

func healthSummaryAuthorityFor(t *testing.T, srv *Server, ctx context.Context) *HealthSummaryAgentAuthority {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/health/summary", nil).WithContext(ctx)
	return healthSummaryAgentAuthoritySection(srv, req)
}

// A delegated agent credential is an agent identity for disclosure: it
// never sees an ancestor, on the principal gate or the health summary.
func TestDelegatedAgentIdentityRejectedFromAncestorDisclosure(t *testing.T) {
	f := newMSFixture(t, "delegated-reject")
	ctx := context.Background()
	hardDeleteChainAgent(t, f, f.agentA)
	delegated := NewDelegatedAgentIdentity(
		&store.AgentDelegatedCredential{ID: "cred-1"},
		&store.AgentDelegationGrant{ID: "grant-1", AgentID: f.childC.ID, AgentProjectID: f.projectID, IssuerUserID: f.ownerID})

	p := api.AgentAuthorityPrincipal{Kind: store.DelegationPrincipalAgent, ID: f.agentA.ID, Deleted: true}
	assert.False(t, f.srv.newAgentAuthorityReader(delegated).principalVisible(ctx, f.childC, p))

	sec := healthSummaryAuthorityFor(t, f.srv, contextWithIdentity(ctx, delegated))
	assert.Empty(t, sec.Items)
	assert.False(t, sec.Unavailable)
}
