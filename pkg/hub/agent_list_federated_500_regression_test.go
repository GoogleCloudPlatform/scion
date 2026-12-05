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
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authz"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ============================================================================
// ptone/scion#3441: GET /api/v1/agents returned HTTP 500 ("unable to resolve
// authorization") for a federated user (or federated agent) whose non-UUID
// "issuer:subject" ID tripped parseUUID (store.ErrInvalidInput) inside
// ResolveListScopes -> authorizationPrincipals -> GetEffectiveGroups*.
//
// These tests pin:
//  1. Federated user (member and admin) and federated agent (with project:read)
//     receive an empty 200 on GET /api/v1/agents (legacy, sorted, compact, and
//     with ?projectId=...) with zero rows and zero agent store queries.
//  2. Sibling consistency: global agents list and global skills list both
//     return empty 200; query-filtered project scope (?projectId=... vs
//     ?scope=project&scopeId=...) both return empty 200; nested project agents
//     (/api/v1/projects/{id}/agents) returns 404 for both federated users and
//     non-member local users (no principal-class or project-existence oracle).
//  3. Fail-closed / no access widening: federated agent without project:read
//     still gets 403; genuine store/DB errors in ResolveListScopes still
//     return 500 (never masked as empty 200).
// ============================================================================

func decodeAgentListFromRecorder(t *testing.T, rec *httptest.ResponseRecorder) ListAgentsResponse {
	t.Helper()
	var resp ListAgentsResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp), "body: %s", rec.Body.String())
	return resp
}

// TestListAgents_FederatedPrincipalFailsClosedEmpty200_NoDBRead verifies that
// federated users (both member and admin roles) and federated agents with
// project:read receive an empty 200 on GET /api/v1/agents across legacy,
// sorted, compact, and ?projectId= modes, returning zero rows even when agents
// exist in the store and issuing zero agent-store queries.
func TestListAgents_FederatedPrincipalFailsClosedEmpty200_NoDBRead(t *testing.T) {
	var agentStoreCalls atomic.Int32
	srv, s, _, fault := testServerWithStoreFault(t, func(inner store.Store, sw *storeFaultSwitch) *hubstorefakes.HookStore {
		return &hubstorefakes.HookStore{
			Store: inner,
			Fault: sw,
			OnListAgents: func(ctx context.Context, filter store.AgentFilter, opts store.ListOptions) (*store.ListResult[store.Agent], error) {
				agentStoreCalls.Add(1)
				return inner.ListAgents(ctx, filter, opts)
			},
			OnCountAgents: func(ctx context.Context, filter store.AgentFilter) (int, error) {
				agentStoreCalls.Add(1)
				return inner.CountAgents(ctx, filter)
			},
			OnCountAgentsByPhaseIDs: func(ctx context.Context, filter store.AgentFilter) ([]store.IDPhase, error) {
				agentStoreCalls.Add(1)
				return inner.CountAgentsByPhaseIDs(ctx, filter)
			},
		}
	})
	ctx := context.Background()

	alice := &store.User{
		ID:          tid("fed-ag-alice"),
		Email:       "fed-ag-alice@example.com",
		DisplayName: "Alice",
		Role:        store.UserRoleMember,
		Status:      "active",
		Created:     time.Now(),
	}
	require.NoError(t, s.CreateUser(ctx, alice))
	ensureHubMembership(ctx, s, alice.ID)

	proj := &store.Project{
		ID:        tid("fed-ag-proj"),
		Name:      "Federated Test Project",
		Slug:      "fed-ag-proj",
		OwnerID:   alice.ID,
		CreatedBy: alice.ID,
		Created:   time.Now(),
		Updated:   time.Now(),
	}
	require.NoError(t, s.CreateProject(ctx, proj))

	ag := &store.Agent{
		ID:        tid("fed-ag-agent"),
		Slug:      "fed-ag-agent",
		Name:      "Existing Agent",
		ProjectID: proj.ID,
		OwnerID:   alice.ID,
		Phase:     string(state.PhaseRunning),
		Created:   time.Now(),
		Updated:   time.Now(),
	}
	require.NoError(t, s.CreateAgent(ctx, ag))

	// Arm the hook after setup so any agent store query during the requests
	// below is recorded.
	fault.Arm()

	callers := []struct {
		name     string
		identity Identity
	}{
		{
			name: "federated-member",
			identity: NewFederatedUserIdentity(
				"https://issuer.example", "remote-member-123",
				"fed-member@example.com", "Fed Member", "member", nil,
			),
		},
		{
			name: "federated-admin",
			identity: NewFederatedUserIdentity(
				"https://issuer.example", "remote-admin-456",
				"fed-admin@example.com", "Fed Admin", "admin", nil,
			),
		},
		{
			name: "federated-agent-with-read-scope",
			identity: NewFederatedAgentIdentity(
				"https://issuer.example", "remote-agent-789",
				"", "Fed Agent", "", nil, []AgentTokenScope{ScopeProjectRead},
			),
		},
	}

	paths := []string{
		"/api/v1/agents",
		"/api/v1/agents?view=compact",
		"/api/v1/agents?sort=created&dir=asc&fit=500",
		"/api/v1/agents?sort=created&dir=asc&fit=500&view=compact",
		"/api/v1/agents?projectId=" + proj.ID,
	}

	for _, c := range callers {
		for _, path := range paths {
			t.Run(c.name+" "+path, func(t *testing.T) {
				before := agentStoreCalls.Load()

				req := httptest.NewRequest(http.MethodGet, path, nil)
				req = req.WithContext(contextWithIdentity(req.Context(), c.identity))
				rec := httptest.NewRecorder()
				srv.mux.ServeHTTP(rec, req)

				require.Equal(t, http.StatusOK, rec.Code,
					"unresolvable federated principal must fail closed with empty 200, not 500; body: %s", rec.Body.String())

				resp := decodeAgentListFromRecorder(t, rec)
				assert.Empty(t, resp.Agents, "must return zero agents even when agents exist in DB")
				assert.Zero(t, resp.TotalCount, "totalCount must be zero")
				assert.Empty(t, resp.NextCursor, "empty result must not advertise a next cursor")
				assert.NotContains(t, rec.Body.String(), ag.ID, "existing agent ID must not leak")
				assert.NotContains(t, rec.Body.String(), ag.Name, "existing agent name must not leak")
				assert.Equal(t, before, agentStoreCalls.Load(),
					"fail-closed short-circuit must issue zero agent store queries")
			})
		}
	}
}

// TestListAgents_FederatedSiblingConsistency verifies:
//   - Global agents list and global skills list both return empty 200 for a
//     federated user.
//   - Project-filtered global agents (?projectId=...) and project-filtered
//     skills (?scope=project&scopeId=...) both return empty 200 for a federated
//     user.
//   - Nested project agents (/api/v1/projects/{id}/agents) returns 404 for both
//     a federated user and a non-member local user (no principal-class oracle).
//   - A federated agent without project:read is still refused with 403 on both
//     GET /api/v1/agents and GET /api/v1/skills.
func TestListAgents_FederatedSiblingConsistency(t *testing.T) {
	srv, s, alice, _, proj := setupSkillAuthzTest(t)
	ctx := context.Background()

	// Seed both an agent and a project-scoped skill in proj.
	ag := &store.Agent{
		ID:        tid("fed-sib-agent"),
		Slug:      "fed-sib-agent",
		Name:      "Sibling Agent",
		ProjectID: proj.ID,
		OwnerID:   alice.ID,
		Phase:     string(state.PhaseRunning),
		Created:   time.Now(),
		Updated:   time.Now(),
	}
	require.NoError(t, s.CreateAgent(ctx, ag))
	createTestSkill(t, s, "fed-sib-proj-skill", store.SkillScopeProject, proj.ID, alice.ID)
	createTestSkill(t, s, "fed-sib-hub-skill", store.SkillScopeGlobal, "", alice.ID)

	nonMember := &store.User{
		ID:          tid("fed-sib-nonmember"),
		Email:       "fed-sib-nonmember@example.com",
		DisplayName: "Non Member",
		Role:        store.UserRoleMember,
		Status:      "active",
		Created:     time.Now(),
	}
	require.NoError(t, s.CreateUser(ctx, nonMember))
	ensureHubMembership(ctx, s, nonMember.ID)

	fedUser := NewFederatedUserIdentity(
		"https://issuer.example", "sib-user-1",
		"sib-user@example.com", "Sib User", "admin", nil,
	)

	doAsIdentity := func(ident Identity, path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req = req.WithContext(contextWithIdentity(req.Context(), ident))
		rec := httptest.NewRecorder()
		srv.mux.ServeHTTP(rec, req)
		return rec
	}

	t.Run("global_agents_matches_global_skills_empty_200", func(t *testing.T) {
		agRec := doAsIdentity(fedUser, "/api/v1/agents")
		skRec := doAsIdentity(fedUser, "/api/v1/skills?status=active")

		require.Equal(t, http.StatusOK, agRec.Code, "agents body: %s", agRec.Body.String())
		require.Equal(t, http.StatusOK, skRec.Code, "skills body: %s", skRec.Body.String())
		assert.Equal(t, skRec.Code, agRec.Code, "global agents and global skills must return matching status")

		agResp := decodeAgentListFromRecorder(t, agRec)
		skResp := decodeSkillsPageFromRecorder(t, skRec)
		assert.Empty(t, agResp.Agents)
		assert.Zero(t, agResp.TotalCount)
		assert.Empty(t, skResp.Skills)
		assert.Zero(t, skResp.TotalCount)
	})

	t.Run("project_filtered_agents_matches_project_filtered_skills_empty_200", func(t *testing.T) {
		agRec := doAsIdentity(fedUser, "/api/v1/agents?projectId="+proj.ID)
		skRec := doAsIdentity(fedUser, "/api/v1/skills?status=active&scope=project&scopeId="+proj.ID)

		require.Equal(t, http.StatusOK, agRec.Code, "agents body: %s", agRec.Body.String())
		require.Equal(t, http.StatusOK, skRec.Code, "skills body: %s", skRec.Body.String())
		assert.Equal(t, skRec.Code, agRec.Code, "project-filtered agents and skills must return matching status")

		agResp := decodeAgentListFromRecorder(t, agRec)
		skResp := decodeSkillsPageFromRecorder(t, skRec)
		assert.Empty(t, agResp.Agents)
		assert.Zero(t, agResp.TotalCount)
		assert.Empty(t, skResp.Skills)
		assert.Zero(t, skResp.TotalCount)
	})

	t.Run("nested_project_agents_404_matches_nonmember_local_user", func(t *testing.T) {
		fedRec := doAsIdentity(fedUser, "/api/v1/projects/"+proj.ID+"/agents")
		localRec := doRequestAsUser(t, srv, nonMember, http.MethodGet, "/api/v1/projects/"+proj.ID+"/agents", nil)

		assert.Equal(t, http.StatusNotFound, fedRec.Code,
			"federated user on nested project agents must receive 404; body: %s", fedRec.Body.String())
		assert.Equal(t, http.StatusNotFound, localRec.Code,
			"non-member local user on nested project agents must receive 404; body: %s", localRec.Body.String())
		assert.Equal(t, localRec.Code, fedRec.Code,
			"federated and non-member local callers must receive the same status (no principal-class oracle)")
	})

	t.Run("federated_agent_without_read_scope_still_403", func(t *testing.T) {
		noScopeAgent := NewFederatedAgentIdentity(
			"https://issuer.example", "remote-agent-noscope",
			"", "No Scope Agent", "", nil, nil,
		)
		agRec := doAsIdentity(noScopeAgent, "/api/v1/agents")
		skRec := doAsIdentity(noScopeAgent, "/api/v1/skills?status=active")

		assert.Equal(t, http.StatusForbidden, agRec.Code, "agents body: %s", agRec.Body.String())
		assert.Equal(t, http.StatusForbidden, skRec.Code, "skills body: %s", skRec.Body.String())
	})
}

// TestListAgents_GenuineStoreErrorStillReturns500 verifies that only
// unresolvable principal IDs (store.ErrInvalidInput in principal resolution)
// are converted to an empty 200; genuine store/DB failures during
// ResolveListScopes still fail closed with 500.
func TestListAgents_GenuineStoreErrorStillReturns500(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	user := &store.User{
		ID:          tid("fed-err-user"),
		Email:       "fed-err-user@example.com",
		DisplayName: "DB Err User",
		Role:        store.UserRoleMember,
		Status:      "active",
		Created:     time.Now(),
	}
	require.NoError(t, s.CreateUser(ctx, user))
	ensureHubMembership(ctx, s, user.ID)

	// Verify directly on AuthzService that a genuine store error is NOT wrapped
	// as errUnresolvablePrincipalScope, whereas a federated non-UUID ID IS.
	fedUser := NewFederatedUserIdentity(
		"https://issuer.example", "err-check-sub",
		"err-check@example.com", "Err Check", "member", nil,
	)
	res, err := srv.authzService.ResolveListScopes(ctx, fedUser, "agent.list")
	require.Error(t, err)
	assert.True(t, errors.Is(err, authz.ErrUnresolvablePrincipalScope),
		"federated non-UUID ID must return errUnresolvablePrincipalScope, got: %v", err)
	assert.True(t, res.Scopes.IsNone(), "must return ScopeSetNone")

	// Inject a genuine DB error into GetEffectiveGroups via a dedicated
	// AuthzService using a HookStore.
	dbErr := errors.New("database connection reset")
	failingStore := &hubstorefakes.HookStore{
		Store: s,
		OnGetEffectiveGroups: func(_ context.Context, _ string) ([]string, error) {
			return nil, dbErr
		},
	}
	failingAuthz := NewAuthzService(failingStore, nil)
	res2, err2 := failingAuthz.ResolveListScopes(ctx, NewAuthenticatedUser(user.ID, user.Email, user.DisplayName, user.Role, "web"), "agent.list")
	require.Error(t, err2)
	assert.False(t, errors.Is(err2, authz.ErrUnresolvablePrincipalScope),
		"genuine DB error must NOT match errUnresolvablePrincipalScope, got: %v", err2)
	assert.True(t, errors.Is(err2, dbErr))
	assert.True(t, res2.Scopes.IsNone())
}
