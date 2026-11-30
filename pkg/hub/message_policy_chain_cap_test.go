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
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/messagepolicy"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type mpCapFixture struct {
	srv          *Server
	s            store.Store
	project      *store.Project
	otherProject *store.Project
	owner        *store.User
	outsider     *store.User
	agent        *store.Agent
	otherAgent   *store.Agent
}

func newMPCapFixture(t *testing.T, policiesOn, chainsOn bool) *mpCapFixture {
	t.Helper()
	srv, s := testServer(t)
	setServerExperimentDefault(t, srv, experiments.MessagePolicies, policiesOn)
	setServerExperimentDefault(t, srv, experiments.MessagePolicyChains, chainsOn)

	ctx := context.Background()

	project := &store.Project{
		ID:   tid("mp-cap-proj"),
		Name: "mp-cap-proj",
		Slug: "mp-cap-proj",
	}
	require.NoError(t, s.CreateProject(ctx, project))

	otherProject := &store.Project{
		ID:   tid("mp-cap-other"),
		Name: "mp-cap-other",
		Slug: "mp-cap-other",
	}
	require.NoError(t, s.CreateProject(ctx, otherProject))

	owner := &store.User{
		ID:          tid("mp-cap-owner"),
		Email:       "cap-owner@example.com",
		DisplayName: "CAP Owner",
		Role:        store.UserRoleMember,
		Status:      "active",
		Created:     time.Now().UTC(),
	}
	require.NoError(t, s.CreateUser(ctx, owner))
	ensureHubMembership(ctx, s, owner.ID)
	createTestUserWithProjectRole(t, s, owner.ID, owner.Email, project.ID, store.ProjectRoleOwner)

	outsider := &store.User{
		ID:          tid("mp-cap-outsider"),
		Email:       "cap-outsider@example.com",
		DisplayName: "CAP Outsider",
		Role:        store.UserRoleMember,
		Status:      "active",
		Created:     time.Now().UTC(),
	}
	require.NoError(t, s.CreateUser(ctx, outsider))
	ensureHubMembership(ctx, s, outsider.ID)

	agent := &store.Agent{
		ID:        tid("mp-cap-agent"),
		Slug:      "cap-agent",
		Name:      "cap-agent",
		ProjectID: project.ID,
		OwnerID:   owner.ID,
		CreatedBy: owner.ID,
		Phase:     "running",
	}
	require.NoError(t, s.CreateAgent(ctx, agent))
	seedRecordedDelegationEdge(t, s, "user", owner.ID, "agent", agent.ID, store.RoleScopeProject, project.ID, string(AgentRoleBaseline))

	otherAgent := &store.Agent{
		ID:        tid("mp-cap-other-agent"),
		Slug:      "cap-other-agent",
		Name:      "cap-other-agent",
		ProjectID: otherProject.ID,
		OwnerID:   owner.ID,
		CreatedBy: owner.ID,
		Phase:     "running",
	}
	require.NoError(t, s.CreateAgent(ctx, otherAgent))
	seedRecordedDelegationEdge(t, s, "user", owner.ID, "agent", otherAgent.ID, store.RoleScopeProject, otherProject.ID, string(AgentRoleBaseline))

	return &mpCapFixture{
		srv:          srv,
		s:            s,
		project:      project,
		otherProject: otherProject,
		owner:        owner,
		outsider:     outsider,
		agent:        agent,
		otherAgent:   otherAgent,
	}
}

func (f *mpCapFixture) userReq(t *testing.T, u *store.User, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		require.NoError(t, json.NewEncoder(&buf).Encode(body))
	}
	ident := NewAuthenticatedUser(u.ID, u.Email, u.DisplayName, u.Role, string(ClientTypeAPI))
	ctx := contextWithIdentity(context.Background(), ident)
	ctx = contextWithCredentialContext(ctx, CredentialContext{Kind: CredentialKindInteractive, ID: "mp-cap-sess"})
	req := httptest.NewRequest(method, path, &buf).WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	f.srv.mux.ServeHTTP(rr, req)
	return rr
}

func (f *mpCapFixture) agentReq(t *testing.T, a *store.Agent, method, path string) *httptest.ResponseRecorder {
	t.Helper()
	ident := dcAgentIdentity(a.ID, a.ProjectID, AgentRoleBaseline)
	ctx := contextWithIdentity(context.Background(), ident)
	ctx = contextWithCredentialContext(ctx, CredentialContext{Kind: CredentialKindAgentJWT, ID: "mp-cap-ajwt-" + a.Slug})
	req := httptest.NewRequest(method, path, nil).WithContext(ctx)
	rr := httptest.NewRecorder()
	f.srv.mux.ServeHTTP(rr, req)
	return rr
}

func (f *mpCapFixture) anonReq(method, path string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	rr := httptest.NewRecorder()
	f.srv.mux.ServeHTTP(rr, req)
	return rr
}

// TestMessagePolicyChainAuthoring_ExperimentOff verifies CAP behavior when
// hub.message_policy_chains is off (enabled=false, typed ints, non-null empty
// arrays, create/PATCH chain -> experiment_disabled) and when
// hub.message_policies is off (404 as today).
func TestMessagePolicyChainAuthoring_ExperimentOff(t *testing.T) {
	f := newMPCapFixture(t, true, false)
	base := "/api/v1/projects/" + f.project.ID + "/message-policies"

	// Seed an old-format policy directly in the store while chains experiment is off.
	legacy := &store.MessagePolicy{
		ProjectID:     f.project.ID,
		Name:          "legacy-off-check",
		Enabled:       true,
		Mode:          store.MessagePolicyModeEnforce,
		Scope:         store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentToUser}},
		ViolationRule: `message.body.contains("FORBIDDEN")`,
		OnFailed:      store.MessagePolicyOutcomeReject,
		Revision:      1,
	}
	require.NoError(t, f.s.CreateMessagePolicy(context.Background(), legacy))

	const wantOffJSON = `{"enabled":false,"chain_version":1,"surfaces":[],"modes":[],"step_kinds":[],"max_steps":0,"max_judgment_steps":0,"judgment_mapping":{"ops":[],"verdicts":[],"portable_metrics":[]}}`

	// GET single: chain_authoring has enabled=false, chain_version=1, max_steps=0, non-null empty arrays.
	getRR := f.userReq(t, f.owner, http.MethodGet, base+"/"+legacy.ID, nil)
	require.Equal(t, http.StatusOK, getRR.Code, getRR.Body.String())
	var getRaw map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(getRR.Body.Bytes(), &getRaw))
	require.Contains(t, getRaw, "chain_authoring")
	assert.Equal(t, wantOffJSON, string(getRaw["chain_authoring"]))

	// GET list: top-level and per-policy chain_authoring both match wantOffJSON.
	listRR := f.userReq(t, f.owner, http.MethodGet, base, nil)
	require.Equal(t, http.StatusOK, listRR.Code, listRR.Body.String())
	var listRaw map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(listRR.Body.Bytes(), &listRaw))
	require.Contains(t, listRaw, "chain_authoring")
	assert.Equal(t, wantOffJSON, string(listRaw["chain_authoring"]))

	// POST chain while experiment off -> 400 experiment_disabled.
	chainSteps := []store.MessagePolicyStep{
		{
			ID:      "no_secret",
			Role:    store.MessagePolicyStepRoleViolation,
			Dialect: store.MessagePolicyStepDialectCEL,
			Expr:    `message.body.contains("SECRET")`,
		},
	}
	createChainRR := f.userReq(t, f.owner, http.MethodPost, base, CreateMessagePolicyRequest{
		Name: "blocked-chain-create",
		Mode: store.MessagePolicyModeEnforce,
		Scope: store.MessagePolicyScope{
			Surfaces: []string{store.MessagePolicySurfaceAgentToUser},
		},
		Steps:    chainSteps,
		OnFailed: store.MessagePolicyOutcomeReject,
	})
	assert.Equal(t, http.StatusBadRequest, createChainRR.Code, createChainRR.Body.String())
	assert.Contains(t, createChainRR.Body.String(), ErrCodeExperimentDisabled)

	// PATCH legacy policy with steps while experiment off -> 400 experiment_disabled.
	patchChainRR := f.userReq(t, f.owner, http.MethodPatch, base+"/"+legacy.ID, PatchMessagePolicyRequest{
		Steps:            &chainSteps,
		ExpectedRevision: 1,
	})
	assert.Equal(t, http.StatusBadRequest, patchChainRR.Code, patchChainRR.Body.String())
	assert.Contains(t, patchChainRR.Body.String(), ErrCodeExperimentDisabled)

	// hub.message_policies off -> 404 on both GET list and GET single.
	setServerExperimentDefault(t, f.srv, experiments.MessagePolicies, false)
	assert.Equal(t, http.StatusNotFound, f.userReq(t, f.owner, http.MethodGet, base, nil).Code)
	assert.Equal(t, http.StatusNotFound, f.userReq(t, f.owner, http.MethodGet, base+"/"+legacy.ID, nil).Code)
}

// TestMessagePolicyChainAuthoring_ResponseGoldens locks the GET single and GET
// list response JSON shapes with pre-W chain_authoring values and proves that
// chain_authoring is purely additive (existing fields remain byte-identical).
func TestMessagePolicyChainAuthoring_ResponseGoldens(t *testing.T) {
	f := newMPCapFixture(t, true, true)
	base := "/api/v1/projects/" + f.project.ID + "/message-policies"

	fixedTime := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	policyID := "00000000-0000-4000-8000-000000000042"
	stored := &store.MessagePolicy{
		ID:          policyID,
		ProjectID:   f.project.ID,
		Name:        "golden-chain-policy",
		Description: "Pre-W golden policy",
		Enabled:     true,
		Mode:        store.MessagePolicyModeEnforce,
		Scope: store.MessagePolicyScope{
			Surfaces: []string{
				store.MessagePolicySurfaceAgentToUser,
				store.MessagePolicySurfaceAgentToConversation,
			},
		},
		ViolationRule: messagepolicy.ChainLegacySentinelViolationRule,
		Chain: &store.MessagePolicyChain{
			Version: 1,
			Steps: []store.MessagePolicyStep{
				{
					ID:      "only_user",
					Role:    store.MessagePolicyStepRoleGuard,
					Dialect: store.MessagePolicyStepDialectCEL,
					Expr:    `surface == "agent_to_user"`,
				},
				{
					ID:      "no_secret",
					Role:    store.MessagePolicyStepRoleViolation,
					Dialect: store.MessagePolicyStepDialectCEL,
					Expr:    `message.body.contains("SECRET")`,
					Reason:  "Blocked secret.",
				},
			},
			RejectReason: "Default reject.",
		},
		OnFailed:  store.MessagePolicyOutcomeReject,
		Revision:  1,
		CreatedBy: f.owner.ID,
		UpdatedBy: f.owner.ID,
		CreatedAt: fixedTime,
		UpdatedAt: fixedTime,
	}
	require.NoError(t, f.s.CreateMessagePolicy(context.Background(), stored))

	// Read back timestamps/fields assigned by the store so golden comparison is exact.
	persisted, err := f.s.GetMessagePolicy(context.Background(), stored.ID)
	require.NoError(t, err)

	wantChainAuthoring := map[string]any{
		"enabled":       true,
		"chain_version": float64(1),
		"surfaces":      []any{"agent_to_user", "agent_to_conversation", "agent_dm", "mention_delivery"},
		"modes":         []any{"enforce", "shadow"},
		"step_kinds": []any{
			map[string]any{"role": "guard", "dialect": "cel"},
			map[string]any{"role": "violation", "dialect": "cel"},
		},
		"max_steps":          float64(8),
		"max_judgment_steps": float64(0),
		"judgment_mapping": map[string]any{
			"ops":              []any{},
			"verdicts":         []any{},
			"portable_metrics": []any{},
		},
	}

	wantPreCAPPolicy := map[string]any{
		"id":          persisted.ID,
		"project_id":  f.project.ID,
		"name":        "golden-chain-policy",
		"description": "Pre-W golden policy",
		"enabled":     true,
		"mode":        "enforce",
		"scope": map[string]any{
			"recipient": map[string]any{},
			"sender":    map[string]any{},
			"surfaces":  []any{"agent_to_user", "agent_to_conversation"},
		},
		"on_failed":     "reject",
		"reject_reason": "Default reject.",
		"revision":      float64(1),
		"created_by":    f.owner.ID,
		"updated_by":    f.owner.ID,
		"created_at":    persisted.CreatedAt.Format(time.RFC3339Nano),
		"updated_at":    persisted.UpdatedAt.Format(time.RFC3339Nano),
		"steps": []any{
			map[string]any{
				"id":      "only_user",
				"role":    "guard",
				"dialect": "cel",
				"expr":    `surface == "agent_to_user"`,
			},
			map[string]any{
				"id":      "no_secret",
				"role":    "violation",
				"dialect": "cel",
				"expr":    `message.body.contains("SECRET")`,
				"reason":  "Blocked secret.",
			},
		},
		"coverage": map[string]any{
			"enforced_surfaces":     []any{"agent_to_user", "agent_to_conversation", "agent_dm", "mention_delivery"},
			"uncovered_agent_paths": []any{"group_post", "group_set", "mention_fanout", "broadcast"},
		},
	}

	// 1. GET single golden.
	getRR := f.userReq(t, f.owner, http.MethodGet, base+"/"+persisted.ID, nil)
	require.Equal(t, http.StatusOK, getRR.Code, getRR.Body.String())

	var gotSingle map[string]any
	require.NoError(t, json.Unmarshal(getRR.Body.Bytes(), &gotSingle))
	assert.Equal(t, wantChainAuthoring, gotSingle["chain_authoring"])

	// Stripping chain_authoring yields the exact pre-CAP GET response byte-for-byte.
	delete(gotSingle, "chain_authoring")
	gotStrippedSingle, err := json.Marshal(gotSingle)
	require.NoError(t, err)
	wantStrippedSingle, err := json.Marshal(wantPreCAPPolicy)
	require.NoError(t, err)
	assert.Equal(t, string(wantStrippedSingle), string(gotStrippedSingle))

	// 2. GET list golden.
	listRR := f.userReq(t, f.owner, http.MethodGet, base, nil)
	require.Equal(t, http.StatusOK, listRR.Code, listRR.Body.String())

	var gotList map[string]any
	require.NoError(t, json.Unmarshal(listRR.Body.Bytes(), &gotList))
	assert.Equal(t, wantChainAuthoring, gotList["chain_authoring"])

	policies, ok := gotList["policies"].([]any)
	require.True(t, ok)
	require.Len(t, policies, 1)
	item, ok := policies[0].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, wantChainAuthoring, item["chain_authoring"])

	// Stripping chain_authoring from top-level and policy item yields the exact
	// pre-CAP LIST response byte-for-byte.
	delete(item, "chain_authoring")
	delete(gotList, "chain_authoring")
	wantPreCAPList := map[string]any{
		"policies": []any{wantPreCAPPolicy},
		"coverage": map[string]any{
			"enforced_surfaces":     []any{"agent_to_user", "agent_to_conversation", "agent_dm", "mention_delivery"},
			"uncovered_agent_paths": []any{"group_post", "group_set", "mention_fanout", "broadcast"},
		},
		"total_count": float64(1),
	}
	gotStrippedList, err := json.Marshal(gotList)
	require.NoError(t, err)
	wantStrippedList, err := json.Marshal(wantPreCAPList)
	require.NoError(t, err)
	assert.Equal(t, string(wantStrippedList), string(gotStrippedList))

	// 3. System One enabled golden (GET single and GET list include {judgment, system_one},
	// max_judgment_steps=2, and populated judgment_mapping from PortableMetricDecls).
	setServerExperimentDefault(t, f.srv, experiments.SystemOne, true)
	wantChainAuthoringWithS1 := map[string]any{
		"enabled":       true,
		"chain_version": float64(1),
		"surfaces":      []any{"agent_to_user", "agent_to_conversation", "agent_dm", "mention_delivery"},
		"modes":         []any{"enforce", "shadow"},
		"step_kinds": []any{
			map[string]any{"role": "guard", "dialect": "cel"},
			map[string]any{"role": "violation", "dialect": "cel"},
			map[string]any{"role": "judgment", "dialect": "system_one"},
		},
		"max_steps":          float64(8),
		"max_judgment_steps": float64(2),
		"judgment_mapping": map[string]any{
			"ops":      []any{">=", ">", "<=", "<"},
			"verdicts": []any{"reject", "skip_policy"},
			"portable_metrics": []any{
				map[string]any{
					"name":       "p_top",
					"unit":       "probability",
					"min":        float64(0),
					"max":        float64(1),
					"direction":  "higher_stronger",
					"primitives": []any{"bool", "choice"},
					"requires":   "returns_distribution",
				},
				map[string]any{
					"name":       "margin",
					"unit":       "probability",
					"min":        float64(0),
					"max":        float64(1),
					"direction":  "higher_stronger",
					"primitives": []any{"bool", "choice"},
					"requires":   "returns_distribution",
				},
				map[string]any{
					"name":       "norm_entropy",
					"unit":       "fraction",
					"min":        float64(0),
					"max":        float64(1),
					"direction":  "lower_stronger",
					"primitives": []any{"bool", "choice"},
					"requires":   "returns_distribution",
				},
			},
		},
	}

	getS1RR := f.userReq(t, f.owner, http.MethodGet, base+"/"+persisted.ID, nil)
	require.Equal(t, http.StatusOK, getS1RR.Code, getS1RR.Body.String())
	var gotSingleS1 map[string]any
	require.NoError(t, json.Unmarshal(getS1RR.Body.Bytes(), &gotSingleS1))
	assert.Equal(t, wantChainAuthoringWithS1, gotSingleS1["chain_authoring"])

	listS1RR := f.userReq(t, f.owner, http.MethodGet, base, nil)
	require.Equal(t, http.StatusOK, listS1RR.Code, listS1RR.Body.String())
	var gotListS1 map[string]any
	require.NoError(t, json.Unmarshal(listS1RR.Body.Bytes(), &gotListS1))
	assert.Equal(t, wantChainAuthoringWithS1, gotListS1["chain_authoring"])
	policiesS1, ok := gotListS1["policies"].([]any)
	require.True(t, ok)
	require.Len(t, policiesS1, 1)
	itemS1, ok := policiesS1[0].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, wantChainAuthoringWithS1, itemS1["chain_authoring"])
}

// TestMessagePolicyChainAuthoring_AuthzAndNoNewRoute verifies that
// chain_authoring appears only on already-authorized GET message-policy
// responses, is absent from /api/v1/settings/public, and introduces no new
// route.
func TestMessagePolicyChainAuthoring_AuthzAndNoNewRoute(t *testing.T) {
	f := newMPCapFixture(t, true, true)
	base := "/api/v1/projects/" + f.project.ID + "/message-policies"

	// Seed one policy so GET single can also be exercised.
	rr := f.userReq(t, f.owner, http.MethodPost, base, CreateMessagePolicyRequest{
		Name: "authz-check-policy",
		Mode: store.MessagePolicyModeEnforce,
		Scope: store.MessagePolicyScope{
			Surfaces: []string{store.MessagePolicySurfaceAgentToUser},
		},
		Steps: []store.MessagePolicyStep{
			{ID: "v1", Role: store.MessagePolicyStepRoleViolation, Dialect: store.MessagePolicyStepDialectCEL, Expr: `false`},
		},
		OnFailed: store.MessagePolicyOutcomeReject,
	})
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	var created MessagePolicyResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &created))

	singlePath := base + "/" + created.ID

	// Authorized callers: project owner and same-project agent both receive chain_authoring.
	for _, tc := range []struct {
		name string
		do   func(path string) *httptest.ResponseRecorder
	}{
		{"project_owner", func(p string) *httptest.ResponseRecorder { return f.userReq(t, f.owner, http.MethodGet, p, nil) }},
		{"same_project_agent", func(p string) *httptest.ResponseRecorder { return f.agentReq(t, f.agent, http.MethodGet, p) }},
	} {
		t.Run("authorized_"+tc.name, func(t *testing.T) {
			listRec := tc.do(base)
			require.Equal(t, http.StatusOK, listRec.Code, listRec.Body.String())
			assert.Contains(t, listRec.Body.String(), `"chain_authoring"`)

			getRec := tc.do(singlePath)
			require.Equal(t, http.StatusOK, getRec.Code, getRec.Body.String())
			assert.Contains(t, getRec.Body.String(), `"chain_authoring"`)
		})
	}

	// Unauthorized callers: unauthenticated (401), non-member user (403), cross-project agent (403).
	for _, tc := range []struct {
		name     string
		wantCode int
		do       func(path string) *httptest.ResponseRecorder
	}{
		{"unauthenticated", http.StatusUnauthorized, func(p string) *httptest.ResponseRecorder { return f.anonReq(http.MethodGet, p) }},
		{"outsider_user", http.StatusForbidden, func(p string) *httptest.ResponseRecorder { return f.userReq(t, f.outsider, http.MethodGet, p, nil) }},
		{"cross_project_agent", http.StatusForbidden, func(p string) *httptest.ResponseRecorder { return f.agentReq(t, f.otherAgent, http.MethodGet, p) }},
	} {
		t.Run("denied_"+tc.name, func(t *testing.T) {
			listRec := tc.do(base)
			assert.Equal(t, tc.wantCode, listRec.Code, listRec.Body.String())
			assert.NotContains(t, listRec.Body.String(), `"chain_authoring"`)

			getRec := tc.do(singlePath)
			assert.Equal(t, tc.wantCode, getRec.Code, getRec.Body.String())
			assert.NotContains(t, getRec.Body.String(), `"chain_authoring"`)
		})
	}

	// /api/v1/settings/public must not carry chain_authoring.
	pubRec := f.anonReq(http.MethodGet, "/api/v1/settings/public")
	require.Equal(t, http.StatusOK, pubRec.Code, pubRec.Body.String())
	assert.NotContains(t, pubRec.Body.String(), "chain_authoring")

	// No new capability route under message-policies: resolves as policyRef -> 404.
	noRouteRec := f.userReq(t, f.owner, http.MethodGet, base+"/chain-authoring", nil)
	assert.Equal(t, http.StatusNotFound, noRouteRec.Code, noRouteRec.Body.String())
	assert.NotContains(t, noRouteRec.Body.String(), `"chain_authoring"`)
}
