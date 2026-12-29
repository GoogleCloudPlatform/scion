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
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/usagequota"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
)

func p3GrantProjectMember(t *testing.T, st store.Store, userID, projectID string) {
	t.Helper()
	ctx := context.Background()
	rd, err := st.GetRoleDefinitionByName(ctx, store.ProjectRoleMember, store.RoleScopeProject)
	require.NoError(t, err)
	_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
		ID:               uuid.New().String(),
		RoleDefinitionID: rd.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      userID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          projectID,
	})
	require.NoError(t, err)
}

// TestOperationalQuotas_P3AllPeriodsAndCustomMeteredRejected verifies:
//   - All 15 llm_units_*_{day,week,month} definitions + 12 raw-token + 12 USD
//     definitions seed when token_budgets, pricing, and operational_quotas are ON.
//   - POST /api/v1/admin/limits rejects arbitrary custom names for metered resource
//     types (llm_tokens, llm_cost, llm_units) with HTTP 400.
//   - MaxJSSafeInteger enforcement and ValidateOperationalQuotaBindingShape cover
//     day/week/month weighted definitions.
func TestOperationalQuotas_P3AllPeriodsAndCustomMeteredRejected(t *testing.T) {
	ctx := context.Background()
	srv, st := testServer(t)
	setOpQuotaP2Experiments(t, srv, true, true, true, true)
	srv.reconcileTokenBudgets(ctx)

	adminID := tid("p3-allperiods-admin")
	createTestUserWithRole(t, st, adminID, "p3-admin@example.com", store.UserRoleAdmin, store.SystemRoleHubAdmin)
	admin, err := st.GetUser(ctx, adminID)
	require.NoError(t, err)

	rec := doRequestAsUser(t, srv, admin, http.MethodGet, "/api/v1/admin/limits", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var listResp listLimitDefinitionsResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &listResp))

	names := make(map[string]*store.LimitDefinition, len(listResp.Items))
	for _, item := range listResp.Items {
		names[item.Name] = item
	}
	for _, spec := range store.AllUsageBudgetLimitSpecs() {
		def, ok := names[spec.Name]
		require.True(t, ok, "expected seeded spec %q in GET /api/v1/admin/limits", spec.Name)
		assert.Equal(t, spec.ResourceType, def.ResourceType)
		assert.Equal(t, spec.Unit, def.Unit)
	}

	// Reject arbitrary custom names as metered rules across all 3 metered resource types.
	for _, rt := range []string{store.LimitResourceTypeLLMTokens, store.LimitResourceTypeLLMCost, store.LimitResourceTypeLLMUnits} {
		badRec := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/admin/limits", map[string]any{
			"name":         "custom_" + rt + "_rule",
			"resourceType": rt,
			"unit":         "tokens",
			"defaultValue": 1000,
		})
		assert.Equal(t, http.StatusBadRequest, badRec.Code, "custom metered rule for %s must return 400: %s", rt, badRec.Body.String())
	}

	// Unsafe JS integer (> MaxJSSafeInteger) rejected on day/month weighted limits too.
	dayDef := names[store.LimitLLMUnitsPerUserDay]
	unsafeRec := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/admin/limits/"+dayDef.ID+"/entitlements", map[string]any{
		"subjectType": store.EntitlementSubjectSystemDefault,
		"scopeType":   store.QuotaScopeSystem,
		"value":       usagequota.MaxJSSafeInteger + 1,
	})
	assert.Equal(t, http.StatusBadRequest, unsafeRec.Code, unsafeRec.Body.String())

	// Valid day and month bindings succeed.
	okDayRec := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/admin/limits/"+dayDef.ID+"/entitlements", map[string]any{
		"subjectType": store.EntitlementSubjectSystemDefault,
		"scopeType":   store.QuotaScopeSystem,
		"value":       50_000,
	})
	assert.Equal(t, http.StatusCreated, okDayRec.Code, okDayRec.Body.String())

	monthDef := names[store.LimitLLMUnitsPerAgentMonth]
	okMonthRec := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/admin/limits/"+monthDef.ID+"/entitlements", map[string]any{
		"subjectType": store.EntitlementSubjectSystemDefault,
		"scopeType":   store.QuotaScopeSystem,
		"value":       500_000,
	})
	assert.Equal(t, http.StatusCreated, okMonthRec.Code, okMonthRec.Body.String())
}

// TestOperationalQuotas_P3AgentBudgetsAndAuthz verifies GET /api/v1/agents/{id}/usage/budgets:
//   - Agent token sees only its own agent rows (day/week/month) and gets 403 for another agent.
//   - Project member sees agent rows; unrelated user gets 403/404.
//   - explain_limit works on agent rows (including rows without persisted state_id)
//     and rejects duplicate/malformed selectors with 400.
func TestOperationalQuotas_P3AgentBudgetsAndAuthz(t *testing.T) {
	ctx := context.Background()
	srv, st := testServer(t)
	srv.SetHubID("hub-p3-ag")

	fixedNow := time.Date(2026, 12, 29, 18, 0, 0, 0, time.UTC)
	_, fault := installStoreFault(t, srv, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
		return &hubstorefakes.HookStore{
			Store:   inner,
			Fault:   f,
			OnDBNow: func(_ context.Context) (time.Time, error) { return fixedNow, nil },
		}
	})
	fault.Arm()
	srv.usageIngestNowFn = func() time.Time { return fixedNow }
	setOpQuotaP2Experiments(t, srv, true, true, false, true)
	srv.TokenBudgetEvaluator().nowFn = func() time.Time { return fixedNow }

	adminID := tid("p3-ag-admin")
	memberID := tid("p3-ag-member")
	outsiderID := tid("p3-ag-outsider")
	createTestUserWithRole(t, st, adminID, "p3-ag-admin@example.com", store.UserRoleAdmin, store.SystemRoleHubAdmin)
	createTestUserWithRole(t, st, memberID, "p3-ag-member@example.com", store.UserRoleMember, store.SystemRoleHubMember)
	createTestUserWithRole(t, st, outsiderID, "p3-ag-outsider@example.com", store.UserRoleMember, store.SystemRoleHubMember)
	admin, _ := st.GetUser(ctx, adminID)
	member, _ := st.GetUser(ctx, memberID)
	outsider, _ := st.GetUser(ctx, outsiderID)

	proj := &store.Project{ID: uuid.New().String(), Name: "AgentProj", Slug: "p3-ag-proj-" + uuid.New().String()[:8], OwnerID: member.ID, CreatedBy: member.ID}
	require.NoError(t, st.CreateProject(ctx, proj))
	p3GrantProjectMember(t, st, member.ID, proj.ID)

	ag1 := &store.Agent{ID: uuid.New().String(), Slug: "ag-one", Name: "Agent One", ProjectID: proj.ID, OwnerID: member.ID, CreatedBy: member.ID, Phase: string(state.PhaseRunning), HarnessConfig: "claude", RunID: "run-ag1-1"}
	ag2 := &store.Agent{ID: uuid.New().String(), Slug: "ag-two", Name: "Agent Two", ProjectID: proj.ID, OwnerID: member.ID, CreatedBy: member.ID, Phase: string(state.PhaseRunning), HarnessConfig: "claude", RunID: "run-ag2-1"}
	require.NoError(t, st.CreateAgent(ctx, ag1))
	require.NoError(t, st.CreateAgent(ctx, ag2))
	p2EnsureRunAttr(t, st, "hub-p3-ag", proj.ID, ag1.ID, "run-ag1-1", &member.ID, fixedNow)
	p2EnsureRunAttr(t, st, "hub-p3-ag", proj.ID, ag2.ID, "run-ag2-1", &member.ID, fixedNow)

	// Configure project-level agent weekly cap (50 units = 50_000 millis).
	agWeekDef, err := st.GetLimitDefinitionByName(ctx, store.LimitLLMUnitsPerAgentWeek)
	require.NoError(t, err)
	recBind := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/admin/limits/"+agWeekDef.ID+"/entitlements", map[string]any{
		"subjectType": store.EntitlementSubjectSystemDefault,
		"scopeType":   store.QuotaScopeProject,
		"scopeId":     proj.ID,
		"value":       50_000,
	})
	require.Equal(t, http.StatusCreated, recBind.Code, recBind.Body.String())

	// Ingest 30 units + 2 unmetered calls for ag1.
	tok1 := p2MintAgentTokenWithRun(t, srv, st, ag1.ID, proj.ID, "run-ag1-1", []AgentTokenScope{ScopeAgentStatusUpdate, ScopeProjectRead}, nil)
	tok2 := p2MintAgentTokenWithRun(t, srv, st, ag2.ID, proj.ID, "run-ag2-1", []AgentTokenScope{ScopeProjectRead}, nil)

	unmeteredEv := p2MakeHTTPEvent("hub-p3-ag", proj.ID, ag1.ID, "run-ag1-1", "ev-ag1-unmetered", 2, fixedNow.Add(-4*time.Minute), 0, 0, 0, 0)
	unmeteredEv.Input = nil
	unmeteredEv.Output = nil
	unmeteredEv.CacheRead = nil
	unmeteredEv.CacheWrite = nil
	unmeteredEv.InputDerivation = ""
	unmeteredEv.Calls = 2
	unmeteredEv.TokenStatus = telemetrycontract.TokenStatusNotReported
	recIng := p2DoAgentHTTP(t, srv, http.MethodPost, telemetrycontract.UsageIngestAgentPath(ag1.ID), tok1, telemetrycontract.UsageIngestRequest{
		RunID: "run-ag1-1", ProducerEpoch: "ep-1", ProducerSeq: 2,
		Events: []telemetrycontract.UsageEvent{
			p2MakeHTTPEvent("hub-p3-ag", proj.ID, ag1.ID, "run-ag1-1", "ev-ag1-30", 1, fixedNow.Add(-5*time.Minute), 30, 0, 0, 0),
			unmeteredEv,
		},
	})
	require.Equal(t, http.StatusOK, recIng.Code, recIng.Body.String())

	// 1. Agent 1 reads its own budgets with explain_limit.
	recSelf := p2DoAgentHTTP(t, srv, http.MethodGet, "/api/v1/agents/"+ag1.ID+"/usage/budgets?explain_limit=llm_units_per_agent_week", tok1, nil)
	require.Equal(t, http.StatusOK, recSelf.Code, recSelf.Body.String())
	var resp UsageBudgetsResponse
	require.NoError(t, json.Unmarshal(recSelf.Body.Bytes(), &resp))
	assert.Equal(t, store.UsageScopeKindAgent, resp.Scope.Kind)
	assert.Equal(t, ag1.ID, resp.Scope.ID)
	require.Len(t, resp.Budgets, 3, "expected day, week, month agent quota rows")

	var weekRow *UsageBudgetEntry
	for i := range resp.Budgets {
		assert.Equal(t, store.UsageScopeKindAgent, resp.Budgets[i].ScopeKind)
		assert.Equal(t, ag1.ID, resp.Budgets[i].ScopeID)
		if resp.Budgets[i].LimitName == store.LimitLLMUnitsPerAgentWeek {
			weekRow = &resp.Budgets[i]
		}
	}
	require.NotNil(t, weekRow)
	assert.Equal(t, int64(30_000), weekRow.Consumed)
	require.NotNil(t, weekRow.ConsumedExact)
	assert.Equal(t, "30000", *weekRow.ConsumedExact)
	require.NotNil(t, weekRow.CapExact)
	assert.Equal(t, "50000", *weekRow.CapExact)
	assert.Equal(t, int64(2), weekRow.UnmeteredCalls)
	assert.Equal(t, "partial", weekRow.Coverage)
	require.NotNil(t, weekRow.CanBlock)
	assert.True(t, *weekRow.CanBlock)
	require.Len(t, weekRow.Contributions, 1)
	assert.Equal(t, "30000", weekRow.Contributions[0].SubtotalExact)
	assert.Equal(t, int64(2), weekRow.Contributions[0].UnmeteredCalls)

	// 2. Agent 2 cannot read Agent 1's budgets (403).
	recOtherAg := p2DoAgentHTTP(t, srv, http.MethodGet, "/api/v1/agents/"+ag1.ID+"/usage/budgets", tok2, nil)
	assert.Equal(t, http.StatusForbidden, recOtherAg.Code)

	// 3. Project owner/member can read Agent 1's budgets; outsider cannot.
	recMem := doRequestAsUser(t, srv, member, http.MethodGet, "/api/v1/agents/"+ag1.ID+"/usage/budgets", nil)
	assert.Equal(t, http.StatusOK, recMem.Code)
	recOut := doRequestAsUser(t, srv, outsider, http.MethodGet, "/api/v1/agents/"+ag1.ID+"/usage/budgets", nil)
	assert.Equal(t, http.StatusForbidden, recOut.Code)

	// 4. Duplicate/malformed explain_limit returns 400; unmatched returns 200 with omitted contributions.
	recDup := p2DoAgentHTTP(t, srv, http.MethodGet, "/api/v1/agents/"+ag1.ID+"/usage/budgets?explain_limit=a&explain_limit=b", tok1, nil)
	assert.Equal(t, http.StatusBadRequest, recDup.Code)
	recUnmatch := p2DoAgentHTTP(t, srv, http.MethodGet, "/api/v1/agents/"+ag1.ID+"/usage/budgets?explain_limit=nonexistent_rule", tok1, nil)
	assert.Equal(t, http.StatusOK, recUnmatch.Code)
}

// TestOperationalQuotas_P3MeSummaryContextProjectAndBatching verifies:
//   - GET /api/v1/me/usage/budgets?context_project_id=<atlas> returns personal,
//     user_project, project shared pool, and deduplicated shared team pool rows
//     (with group_name, observation_started_at, collection_complete, had_gap,
//     can_block separated cleanly, and zero team member identities leaked).
//   - Unauthorized/foreign context_project_id returns 403/404.
//   - Base budget list batches SumQuotaUsageWindowBatch in O(1) store calls
//     across multiple visible projects (no N+1 SumQuotaUsageWindow calls).
func TestOperationalQuotas_P3MeSummaryContextProjectAndBatching(t *testing.T) {
	ctx := context.Background()
	srv, st := testServer(t)

	fixedNow := time.Date(2026, 12, 29, 18, 0, 0, 0, time.UTC)
	var singleCalls, batchCalls atomic.Int64
	_, fault := installStoreFault(t, srv, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
		return &hubstorefakes.HookStore{
			Store:   inner,
			Fault:   f,
			OnDBNow: func(_ context.Context) (time.Time, error) { return fixedNow, nil },
			OnSumQuotaUsageWindow: func(ctx context.Context, sk, sid, pid string, sUTC, eUTC time.Time) (*store.QuotaUsageWindowSum, error) {
				singleCalls.Add(1)
				return inner.SumQuotaUsageWindow(ctx, sk, sid, pid, sUTC, eUTC)
			},
			OnSumQuotaUsageWindowBatch: func(ctx context.Context, keys []store.QuotaUsageWindowKey) (map[store.QuotaUsageWindowKey]*store.QuotaUsageWindowSum, error) {
				batchCalls.Add(1)
				return inner.SumQuotaUsageWindowBatch(ctx, keys)
			},
		}
	})
	fault.Arm()
	setOpQuotaP2Experiments(t, srv, true, true, false, true)
	srv.TokenBudgetEvaluator().nowFn = func() time.Time { return fixedNow }

	adminID := tid("p3-me-admin")
	samID := tid("p3-me-sam")
	createTestUserWithRole(t, st, adminID, "p3-me-admin@example.com", store.UserRoleAdmin, store.SystemRoleHubAdmin)
	createTestUserWithRole(t, st, samID, "p3-me-sam@example.com", store.UserRoleMember, store.SystemRoleHubMember)
	admin, _ := st.GetUser(ctx, adminID)
	sam, _ := st.GetUser(ctx, samID)

	atlas := &store.Project{ID: uuid.New().String(), Name: "Atlas", Slug: "p3-atlas-" + uuid.New().String()[:8], OwnerID: sam.ID, CreatedBy: sam.ID}
	foreign := &store.Project{ID: uuid.New().String(), Name: "Foreign", Slug: "p3-foreign-" + uuid.New().String()[:8], OwnerID: admin.ID, CreatedBy: admin.ID}
	require.NoError(t, st.CreateProject(ctx, atlas))
	require.NoError(t, st.CreateProject(ctx, foreign))
	p3GrantProjectMember(t, st, sam.ID, atlas.ID)

	// Sam belongs to Research directly AND via a subgroup (deduplication test), and to Design.
	research := &store.Group{ID: uuid.New().String(), Name: "Research", Slug: "p3-research-" + uuid.New().String()[:8], GroupType: store.GroupTypeExplicit, OwnerID: admin.ID}
	subResearch := &store.Group{ID: uuid.New().String(), Name: "Research Sub", Slug: "p3-subres-" + uuid.New().String()[:8], GroupType: store.GroupTypeExplicit, OwnerID: admin.ID}
	design := &store.Group{ID: uuid.New().String(), Name: "Design", Slug: "p3-design-" + uuid.New().String()[:8], GroupType: store.GroupTypeExplicit, OwnerID: admin.ID}
	require.NoError(t, st.CreateGroup(ctx, research))
	require.NoError(t, st.CreateGroup(ctx, subResearch))
	require.NoError(t, st.CreateGroup(ctx, design))
	require.NoError(t, st.AddGroupMember(ctx, &store.GroupMember{GroupID: research.ID, MemberType: store.GroupMemberTypeUser, MemberID: sam.ID, Role: store.GroupMemberRoleMember}))
	require.NoError(t, st.AddGroupMember(ctx, &store.GroupMember{GroupID: subResearch.ID, MemberType: store.GroupMemberTypeUser, MemberID: sam.ID, Role: store.GroupMemberRoleMember}))
	require.NoError(t, st.AddGroupMember(ctx, &store.GroupMember{GroupID: research.ID, MemberType: store.GroupMemberTypeGroup, MemberID: subResearch.ID, Role: store.GroupMemberRoleMember}))
	require.NoError(t, st.AddGroupMember(ctx, &store.GroupMember{GroupID: design.ID, MemberType: store.GroupMemberTypeUser, MemberID: sam.ID, Role: store.GroupMemberRoleMember}))

	// Create 4 extra visible projects with user_project caps to verify batching (N=5 visible projects).
	upWeekDef, _ := st.GetLimitDefinitionByName(ctx, store.LimitLLMUnitsPerUserProjectWeek)
	for i := 0; i < 4; i++ {
		p := &store.Project{ID: uuid.New().String(), Name: "Extra", Slug: "p3-extra-" + uuid.New().String()[:8], OwnerID: sam.ID, CreatedBy: sam.ID}
		require.NoError(t, st.CreateProject(ctx, p))
		p3GrantProjectMember(t, st, sam.ID, p.ID)
		recB := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/admin/limits/"+upWeekDef.ID+"/entitlements", map[string]any{
			"subjectType": store.EntitlementSubjectUser,
			"subjectId":   sam.ID,
			"scopeType":   store.QuotaScopeProject,
			"scopeId":     p.ID,
			"value":       100_000,
		})
		require.Equal(t, http.StatusCreated, recB.Code)
	}

	// Bind Atlas project shared pool (40 units) + Research (100 units, pause_new) + Design (80 units, notify_only).
	projWeekDef, _ := st.GetLimitDefinitionByName(ctx, store.LimitLLMUnitsPerProjectWeek)
	grpWeekDef, _ := st.GetLimitDefinitionByName(ctx, store.LimitLLMUnitsPerGroupWeek)
	require.Equal(t, http.StatusCreated, doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/admin/limits/"+projWeekDef.ID+"/entitlements", map[string]any{
		"subjectType": store.EntitlementSubjectSystemDefault,
		"scopeType":   store.QuotaScopeProject,
		"scopeId":     atlas.ID,
		"value":       40_000,
	}).Code)
	require.Equal(t, http.StatusCreated, doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/admin/limits/"+grpWeekDef.ID+"/entitlements", map[string]any{
		"subjectType": store.EntitlementSubjectGroup,
		"subjectId":   research.ID,
		"scopeType":   store.QuotaScopeSystem,
		"value":       100_000,
		"tokenAction": store.TokenActionPauseNew,
	}).Code)
	require.Equal(t, http.StatusCreated, doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/admin/limits/"+grpWeekDef.ID+"/entitlements", map[string]any{
		"subjectType": store.EntitlementSubjectGroup,
		"subjectId":   design.ID,
		"scopeType":   store.QuotaScopeSystem,
		"value":       80_000,
		"tokenAction": store.TokenActionNotifyOnly,
	}).Code)
	srv.InvalidatePooledGroupCacheAll()

	// Wait for any async entitlement re-evaluation goroutines before measuring GET query counts.
	srv.TokenBudgetEvaluator().reevalWG.Wait()
	singleCalls.Store(0)
	batchCalls.Store(0)

	recMe := doRequestAsUser(t, srv, sam, http.MethodGet, "/api/v1/me/usage/budgets?context_project_id="+atlas.ID, nil)
	require.Equal(t, http.StatusOK, recMe.Code, recMe.Body.String())

	// Query-count discipline: 0 unbatched SumQuotaUsageWindow calls; O(1) batched calls.
	assert.Equal(t, int64(0), singleCalls.Load(), "base /me/usage/budgets must not issue per-row SumQuotaUsageWindow calls")
	assert.LessOrEqual(t, batchCalls.Load(), int64(4), "expected O(1) SumQuotaUsageWindowBatch calls across 5 visible projects + team pools")

	var resp UsageBudgetsResponse
	require.NoError(t, json.Unmarshal(recMe.Body.Bytes(), &resp))

	researchRows := 0
	var researchEntry, designEntry, atlasEntry *UsageBudgetEntry
	for i := range resp.Budgets {
		e := &resp.Budgets[i]
		if e.ScopeKind == store.UsageScopeKindGroup && e.ScopeID == research.ID && e.LimitName == store.LimitLLMUnitsPerGroupWeek {
			researchRows++
			researchEntry = e
		}
		if e.ScopeKind == store.UsageScopeKindGroup && e.ScopeID == design.ID && e.LimitName == store.LimitLLMUnitsPerGroupWeek {
			designEntry = e
		}
		if e.ScopeKind == store.UsageScopeKindProject && e.ScopeID == atlas.ID && e.LimitName == store.LimitLLMUnitsPerProjectWeek {
			atlasEntry = e
		}
	}
	assert.Equal(t, 1, researchRows, "Research pool must appear exactly once despite direct + subgroup membership")
	require.NotNil(t, atlasEntry)
	require.NotNil(t, researchEntry)
	require.NotNil(t, designEntry)
	assert.Equal(t, "Research", researchEntry.GroupName)
	assert.Equal(t, "Design", designEntry.GroupName)
	require.NotNil(t, researchEntry.ObservationStartedAt)
	require.NotNil(t, researchEntry.CollectionComplete)
	require.NotNil(t, researchEntry.CanBlock)
	assert.True(t, *researchEntry.CanBlock, "pause_new team pool can block launches independently of collection completeness")
	require.NotNil(t, designEntry.CanBlock)
	assert.False(t, *designEntry.CanBlock, "notify_only team pool cannot block launches")

	// Unauthorized context_project_id -> 403; nonexistent -> 404; duplicate -> 400.
	assert.Equal(t, http.StatusForbidden, doRequestAsUser(t, srv, sam, http.MethodGet, "/api/v1/me/usage/budgets?context_project_id="+foreign.ID, nil).Code)
	assert.Equal(t, http.StatusNotFound, doRequestAsUser(t, srv, sam, http.MethodGet, "/api/v1/me/usage/budgets?context_project_id="+uuid.New().String(), nil).Code)
	assert.Equal(t, http.StatusBadRequest, doRequestAsUser(t, srv, sam, http.MethodGet, "/api/v1/me/usage/budgets?context_project_id=a&context_project_id=b", nil).Code)
}

// TestOperationalQuotas_P3TypedRefusalBlockersAndHiddenPrivacy verifies:
//   - 429 budget_exhausted preserves primary fields and includes `blockers`,
//     `hasHiddenBlockers`, and `hiddenBlockerCount`.
//   - Authorized human member sees project + personal + team blockers.
//   - Agent token sees only authorized project/agent blockers; hidden team/user
//     blockers increment hiddenBlockerCount without leaking IDs or names.
//   - When ALL blockers are hidden from an agent caller, even top-level primary
//     fields redact hidden IDs/names.
func TestOperationalQuotas_P3TypedRefusalBlockersAndHiddenPrivacy(t *testing.T) {
	ctx := context.Background()
	srv, st := testServer(t)
	srv.SetHubID("hub-p3-ref")

	fixedNow := time.Date(2026, 12, 29, 18, 0, 0, 0, time.UTC)
	_, fault := installStoreFault(t, srv, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
		return &hubstorefakes.HookStore{
			Store:   inner,
			Fault:   f,
			OnDBNow: func(_ context.Context) (time.Time, error) { return fixedNow, nil },
		}
	})
	fault.Arm()
	srv.usageIngestNowFn = func() time.Time { return fixedNow }
	setOpQuotaP2Experiments(t, srv, true, true, false, true)
	srv.TokenBudgetEvaluator().nowFn = func() time.Time { return fixedNow }

	adminID := tid("p3-ref-admin")
	samID := tid("p3-ref-sam")
	createTestUserWithRole(t, st, adminID, "p3-ref-admin@example.com", store.UserRoleAdmin, store.SystemRoleHubAdmin)
	createTestUserWithRole(t, st, samID, "p3-ref-sam@example.com", store.UserRoleMember, store.SystemRoleHubMember)
	admin, _ := st.GetUser(ctx, adminID)
	sam, _ := st.GetUser(ctx, samID)

	atlas := &store.Project{ID: uuid.New().String(), Name: "AtlasRef", Slug: "p3-ref-atlas-" + uuid.New().String()[:8], OwnerID: sam.ID, CreatedBy: sam.ID}
	require.NoError(t, st.CreateProject(ctx, atlas))
	p3GrantProjectMember(t, st, sam.ID, atlas.ID)

	secretTeam := &store.Group{ID: uuid.New().String(), Name: "SecretTeam", Slug: "p3-secret-team-" + uuid.New().String()[:8], GroupType: store.GroupTypeExplicit, OwnerID: admin.ID}
	require.NoError(t, st.CreateGroup(ctx, secretTeam))
	require.NoError(t, st.AddGroupMember(ctx, &store.GroupMember{GroupID: secretTeam.ID, MemberType: store.GroupMemberTypeUser, MemberID: sam.ID, Role: store.GroupMemberRoleMember}))

	ag := &store.Agent{ID: uuid.New().String(), Slug: "ref-ag", Name: "Ref Agent", ProjectID: atlas.ID, OwnerID: sam.ID, CreatedBy: sam.ID, Phase: string(state.PhaseRunning), HarnessConfig: "claude", RunID: "run-ref-1"}
	require.NoError(t, st.CreateAgent(ctx, ag))
	p2EnsureRunAttr(t, st, "hub-p3-ref", atlas.ID, ag.ID, "run-ref-1", &sam.ID, fixedNow)

	// Configure BOTH Atlas project pool (20 units) AND SecretTeam pool (20 units).
	projDef, _ := st.GetLimitDefinitionByName(ctx, store.LimitLLMUnitsPerProjectWeek)
	grpDef, _ := st.GetLimitDefinitionByName(ctx, store.LimitLLMUnitsPerGroupWeek)
	require.Equal(t, http.StatusCreated, doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/admin/limits/"+projDef.ID+"/entitlements", map[string]any{
		"subjectType": store.EntitlementSubjectSystemDefault,
		"scopeType":   store.QuotaScopeProject,
		"scopeId":     atlas.ID,
		"value":       20_000,
	}).Code)
	require.Equal(t, http.StatusCreated, doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/admin/limits/"+grpDef.ID+"/entitlements", map[string]any{
		"subjectType": store.EntitlementSubjectGroup,
		"subjectId":   secretTeam.ID,
		"scopeType":   store.QuotaScopeSystem,
		"value":       20_000,
	}).Code)
	srv.InvalidatePooledGroupCacheAll()

	// Ingest 25 units so BOTH Atlas and SecretTeam are exhausted.
	tok := p2MintAgentTokenWithRun(t, srv, st, ag.ID, atlas.ID, "run-ref-1", []AgentTokenScope{ScopeAgentStatusUpdate}, nil)
	require.Equal(t, http.StatusOK, p2DoAgentHTTP(t, srv, http.MethodPost, telemetrycontract.UsageIngestAgentPath(ag.ID), tok, telemetrycontract.UsageIngestRequest{
		RunID: "run-ref-1", ProducerEpoch: "ep-1", ProducerSeq: 1,
		Events: []telemetrycontract.UsageEvent{
			p2MakeHTTPEvent("hub-p3-ref", atlas.ID, ag.ID, "run-ref-1", "ev-ref-25", 1, fixedNow.Add(-5*time.Minute), 25, 0, 0, 0),
		},
	}).Code)

	probe := &store.Agent{ID: uuid.New().String(), ProjectID: atlas.ID, OwnerID: sam.ID, CreatedBy: sam.ID, HarnessConfig: "claude"}

	// 1. As Sam (project owner + SecretTeam member): sees BOTH blockers, 0 hidden.
	samCtx := contextWithIdentity(ctx, NewAuthenticatedUser(sam.ID, sam.Email, sam.DisplayName, sam.Role, "jwt"))
	var admErr *TokenBudgetAdmissionError
	require.ErrorAs(t, srv.checkTokenBudgetAdmission(samCtx, probe, atlas), &admErr)
	assert.Equal(t, http.StatusTooManyRequests, admErr.HTTPStatus)
	assert.Equal(t, api.LaunchCodeBudgetExhausted, admErr.Code)
	blockers, _ := admErr.Details["blockers"].([]map[string]interface{})
	assert.Len(t, blockers, 2)
	assert.Equal(t, false, admErr.Details["hasHiddenBlockers"])
	assert.Equal(t, 0, admErr.Details["hiddenBlockerCount"])

	// 2. As Agent in Atlas: sees Atlas project blocker only; SecretTeam is hidden (no ID/name leaked).
	agCtx := contextWithIdentity(ctx, &agentIdentityWrapper{AgentTokenClaims: &AgentTokenClaims{
		Claims:    jwt.Claims{Subject: ag.ID},
		ProjectID: atlas.ID,
		Scopes:    []AgentTokenScope{ScopeProjectRead},
	}})
	admErr = nil
	require.ErrorAs(t, srv.checkTokenBudgetAdmission(agCtx, probe, atlas), &admErr)
	assert.Equal(t, http.StatusTooManyRequests, admErr.HTTPStatus)
	agBlockers, _ := admErr.Details["blockers"].([]map[string]interface{})
	require.Len(t, agBlockers, 1)
	assert.Equal(t, store.UsageScopeKindProject, agBlockers[0]["scopeKind"])
	assert.Equal(t, atlas.ID, agBlockers[0]["scopeId"])
	assert.Equal(t, true, admErr.Details["hasHiddenBlockers"])
	assert.Equal(t, 1, admErr.Details["hiddenBlockerCount"])
	rawJSON, _ := json.Marshal(admErr.Details)
	assert.NotContains(t, string(rawJSON), secretTeam.ID, "hidden team ID must never leak to agent")
	assert.NotContains(t, string(rawJSON), store.LimitLLMUnitsPerGroupWeek, "hidden team limit name must never leak to agent")

	// 3. Remove Atlas cap so ONLY SecretTeam is exhausted: agent gets 429 with 0 visible, 1 hidden, zero leak.
	bindings, _ := st.ListEntitlementBindings(ctx, projDef.ID)
	for _, b := range bindings {
		if b.ScopeID == atlas.ID {
			require.NoError(t, st.DeleteEntitlementBinding(ctx, b.ID))
		}
	}
	admErr = nil
	require.ErrorAs(t, srv.checkTokenBudgetAdmission(agCtx, probe, atlas), &admErr)
	assert.Equal(t, http.StatusTooManyRequests, admErr.HTTPStatus)
	onlyHiddenBlockers, _ := admErr.Details["blockers"].([]map[string]interface{})
	assert.Empty(t, onlyHiddenBlockers)
	assert.Equal(t, true, admErr.Details["hasHiddenBlockers"])
	assert.Equal(t, 1, admErr.Details["hiddenBlockerCount"])
	assert.Equal(t, "hidden", admErr.Details["scopeKind"])
	rawHiddenJSON, _ := json.Marshal(admErr.Details)
	assert.NotContains(t, string(rawHiddenJSON), secretTeam.ID)
	assert.NotContains(t, admErr.Message, secretTeam.ID)
}
