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
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
)

func setOpQuotaP2Experiments(t *testing.T, srv *Server, ledgerOn, budgetsOn, pricingOn, opQuotasOn bool) {
	t.Helper()
	var defs []experiments.Experiment
	for _, e := range srv.experimentRegistry().All() {
		switch e.Name {
		case experiments.TokenomicsUsageLedger:
			e.Default = ledgerOn
		case experiments.TokenomicsTokenBudgets:
			e.Default = budgetsOn
		case experiments.TokenomicsPricing:
			e.Default = pricingOn
		case experiments.TokenomicsOperationalQuotas:
			e.Default = opQuotasOn
		}
		defs = append(defs, e)
	}
	reg, err := experiments.NewRegistry(defs, nil)
	require.NoError(t, err)
	srv.experiments = reg
	if budgetsOn {
		srv.reconcileTokenBudgets(context.Background())
	}
}

func p2Int64Ptr(v int64) *int64 { return &v }

func p2EnsureRunAttr(t *testing.T, st store.Store, hubID, projectID, agentID, runID string, billingUserID *string, ts time.Time) {
	t.Helper()
	_, err := st.EnsureRunAttribution(context.Background(), &store.RunAttribution{
		RunID:         runID,
		Generation:    1,
		HubID:         hubID,
		ProjectID:     projectID,
		AgentID:       agentID,
		AgentSlug:     "ag-" + agentID[:8],
		BrokerID:      "broker-p2",
		BillingUserID: billingUserID,
		Harness:       "claude",
		HarnessConfig: "claude",
		Template:      "default",
		CreatedAt:     ts,
	})
	require.NoError(t, err)
}

func p2MintAgentTokenWithRun(t *testing.T, srv *Server, st store.Store, agentID, projectID, runID string, scopes []AgentTokenScope, ancestry []string) string {
	t.Helper()
	tok, cred, err := srv.SignAgentToken(AgentTokenGrant{
		AgentID:   agentID,
		ProjectID: projectID,
		AgentName: "ag-" + agentID[:8],
		Scopes:    scopes,
		Ancestry:  ancestry,
	}, runID)
	require.NoError(t, err)
	require.NoError(t, st.CreateAgentCredential(context.Background(), cred))
	return tok
}

func p2DoAgentHTTP(t *testing.T, srv *Server, method, path, token string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var bodyBytes []byte
	if body != nil {
		var err error
		bodyBytes, err = json.Marshal(body)
		require.NoError(t, err)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(bodyBytes))
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("X-Scion-Agent-Token", token)
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func p2MakeHTTPEvent(hubID, projectID, agentID, runID, eventID string, seq int64, ts time.Time, in, out, cr, cw int64) telemetrycontract.UsageEvent {
	env := telemetrycontract.NewEnvelope(
		telemetrycontract.EventTypeUsage,
		eventID,
		"sciontool/agent/"+agentID,
		ts,
		ts,
	)
	env.HubID = hubID
	env.ProjectID = projectID
	env.AgentID = agentID
	return telemetrycontract.UsageEvent{
		Envelope:            env,
		UsageSource:         telemetrycontract.UsageSourceNative,
		SourceKind:          "claude.api_request",
		SourceSchemaVersion: "1",
		SourceEventID:       "rid:" + eventID,
		SourceIdentity:      telemetrycontract.SourceIdentityRequestID,
		SourceOccurrence:    1,
		ProducerEpoch:       "ep-p2",
		ProducerSeq:         seq,
		RunID:               runID,
		Harness:             "claude",
		Model:               "claude-sonnet-4-6",
		ModelSource:         telemetrycontract.ModelSourceEvent,
		Status:              telemetrycontract.StatusSuccess,
		Calls:               1,
		Input:               p2Int64Ptr(in),
		Output:              p2Int64Ptr(out),
		CacheRead:           p2Int64Ptr(cr),
		CacheWrite:          p2Int64Ptr(cw),
		InputDerivation:     telemetrycontract.InputDerivationReported,
		TokenStatus:         telemetrycontract.TokenStatusReported,
		MalformedFields:     []string{},
	}
}

func p2CreateBinding(t *testing.T, st store.Store, limitName, subjectType, subjectID, scopeType, scopeID string, val int64, action string, ts time.Time) *store.EntitlementBinding {
	t.Helper()
	def, err := st.GetLimitDefinitionByName(context.Background(), limitName)
	require.NoError(t, err)
	var actPtr *string
	if action != "" {
		a := action
		actPtr = &a
	}
	b, err := st.CreateEntitlementBinding(context.Background(), &store.EntitlementBinding{
		ID:                uuid.New().String(),
		LimitDefinitionID: def.ID,
		SubjectType:       subjectType,
		SubjectID:         subjectID,
		ScopeType:         scopeType,
		ScopeID:           scopeID,
		Value:             val,
		TokenAction:       actPtr,
		CreatedAt:         ts,
		UpdatedAt:         ts,
	})
	require.NoError(t, err)
	return b
}

// TestOperationalQuotas_P2TuesdayOverlapAndNestedMembership exercises the
// approved Tuesday 18:00 UTC overlap scenario AND the direct-plus-nested vs
// nested-only #9272 isolation fixture on SQLite.
func TestOperationalQuotas_P2TuesdayOverlapAndNestedMembership(t *testing.T) {
	ctx := context.Background()
	srv, st := testServer(t)
	srv.SetHubID("hub-p2-tuesday")

	// Tuesday 2026-12-29 18:00 UTC (42/168h = 25% elapsed).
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
	eval := srv.TokenBudgetEvaluator()
	eval.nowFn = func() time.Time { return fixedNow }

	// Users: Sam (direct+nested in Research, direct in Design) and NestedUser (nested-only in Research via ResearchSub).
	sam := &store.User{ID: uuid.New().String(), Email: "sam-tue@example.com", DisplayName: "Sam", Role: store.UserRoleMember, Status: "active"}
	nestedUser := &store.User{ID: uuid.New().String(), Email: "nested-tue@example.com", DisplayName: "Nested", Role: store.UserRoleMember, Status: "active"}
	require.NoError(t, st.CreateUser(ctx, sam))
	require.NoError(t, st.CreateUser(ctx, nestedUser))

	// Groups: Research -> ResearchSub, Design.
	research := &store.Group{ID: uuid.New().String(), Name: "Research", Slug: "research-" + uuid.New().String()[:8], GroupType: store.GroupTypeExplicit}
	researchSub := &store.Group{ID: uuid.New().String(), Name: "ResearchSub", Slug: "research-sub-" + uuid.New().String()[:8], GroupType: store.GroupTypeExplicit}
	design := &store.Group{ID: uuid.New().String(), Name: "Design", Slug: "design-" + uuid.New().String()[:8], GroupType: store.GroupTypeExplicit}
	require.NoError(t, st.CreateGroup(ctx, research))
	require.NoError(t, st.CreateGroup(ctx, researchSub))
	require.NoError(t, st.CreateGroup(ctx, design))

	require.NoError(t, st.AddGroupMember(ctx, &store.GroupMember{GroupID: research.ID, MemberType: store.GroupMemberTypeGroup, MemberID: researchSub.ID, Role: store.GroupMemberRoleMember}))
	require.NoError(t, st.AddGroupMember(ctx, &store.GroupMember{GroupID: research.ID, MemberType: store.GroupMemberTypeUser, MemberID: sam.ID, Role: store.GroupMemberRoleMember}))
	require.NoError(t, st.AddGroupMember(ctx, &store.GroupMember{GroupID: researchSub.ID, MemberType: store.GroupMemberTypeUser, MemberID: sam.ID, Role: store.GroupMemberRoleMember}))
	require.NoError(t, st.AddGroupMember(ctx, &store.GroupMember{GroupID: design.ID, MemberType: store.GroupMemberTypeUser, MemberID: sam.ID, Role: store.GroupMemberRoleMember}))
	require.NoError(t, st.AddGroupMember(ctx, &store.GroupMember{GroupID: researchSub.ID, MemberType: store.GroupMemberTypeUser, MemberID: nestedUser.ID, Role: store.GroupMemberRoleMember}))

	// Projects: Atlas and Beta.
	atlas := &store.Project{ID: uuid.New().String(), Name: "Atlas", Slug: "atlas-" + uuid.New().String()[:8], OwnerID: sam.ID, CreatedBy: sam.ID}
	beta := &store.Project{ID: uuid.New().String(), Name: "Beta", Slug: "beta-" + uuid.New().String()[:8], OwnerID: sam.ID, CreatedBy: sam.ID}
	require.NoError(t, st.CreateProject(ctx, atlas))
	require.NoError(t, st.CreateProject(ctx, beta))

	// 1. Direct-plus-nested vs nested-only #9272 isolation check:
	// Give Research an individual per-member grant (250 units) distinct from system_default (100 units).
	p2CreateBinding(t, st, store.LimitLLMUnitsPerUserWeek, store.EntitlementSubjectSystemDefault, "", store.QuotaScopeSystem, "", 100_000, store.TokenActionPauseNew, fixedNow)
	p2CreateBinding(t, st, store.LimitLLMUnitsPerUserWeek, store.EntitlementSubjectGroup, research.ID, store.QuotaScopeSystem, "", 250_000, store.TokenActionPauseNew, fixedNow)
	userDef, err := st.GetLimitDefinitionByName(ctx, store.LimitLLMUnitsPerUserWeek)
	require.NoError(t, err)
	samCap, _, err := srv.quotaService.ResolveEffectiveTokenLimit(ctx, userDef.ID, sam.ID, store.QuotaScopeSystem, "")
	require.NoError(t, err)
	assert.Equal(t, int64(250_000), samCap, "direct member Sam must receive Research's individual per-member grant")
	nestedCap, _, err := srv.quotaService.ResolveEffectiveTokenLimit(ctx, userDef.ID, nestedUser.ID, store.QuotaScopeSystem, "")
	require.NoError(t, err)
	assert.Equal(t, int64(100_000), nestedCap, "nested-only member must NOT inherit Research's individual per-member grant while #9272 is parked")

	// Remove Research's individual grant for the exact Tuesday table (Sam cap = 100 units).
	researchBindings, err := st.ListEntitlementBindingsForSubject(ctx, store.EntitlementSubjectGroup, research.ID)
	require.NoError(t, err)
	for _, b := range researchBindings {
		if b.LimitDefinitionID == userDef.ID {
			require.NoError(t, st.DeleteEntitlementBinding(ctx, b.ID))
		}
	}

	// Configure Tuesday table caps:
	// - Child agent default: 50 units
	// - Sam across projects: 100 units (from system_default above)
	// - Research across projects: 100 units
	// - Design across projects: 80 units
	// - Atlas shared project: 40 units
	// - Notify-only rule on Beta project: 5 units (must NEVER block!)
	p2CreateBinding(t, st, store.LimitLLMUnitsPerAgentWeek, store.EntitlementSubjectSystemDefault, "", store.QuotaScopeSystem, "", 50_000, store.TokenActionPauseNew, fixedNow)
	p2CreateBinding(t, st, store.LimitLLMUnitsPerGroupWeek, store.EntitlementSubjectGroup, research.ID, store.QuotaScopeSystem, "", 100_000, store.TokenActionPauseNew, fixedNow)
	p2CreateBinding(t, st, store.LimitLLMUnitsPerGroupWeek, store.EntitlementSubjectGroup, design.ID, store.QuotaScopeSystem, "", 80_000, store.TokenActionPauseNew, fixedNow)
	p2CreateBinding(t, st, store.LimitLLMUnitsPerProjectWeek, store.EntitlementSubjectSystemDefault, "", store.QuotaScopeProject, atlas.ID, 40_000, store.TokenActionPauseNew, fixedNow)
	p2CreateBinding(t, st, store.LimitLLMUnitsPerProjectWeek, store.EntitlementSubjectSystemDefault, "", store.QuotaScopeProject, beta.ID, 5_000, store.TokenActionNotifyOnly, fixedNow)
	srv.InvalidatePooledGroupCacheAll()

	// Seed Sam's prior 20 units in Beta (starting Sam at 20/100; also exceeds Beta's 5-unit notify_only rule).
	betaAgent := &store.Agent{ID: uuid.New().String(), Slug: "beta-prior", Name: "Beta Prior", ProjectID: beta.ID, OwnerID: sam.ID, CreatedBy: sam.ID, HarnessConfig: "claude", Phase: string(state.PhaseRunning)}
	require.NoError(t, st.CreateAgent(ctx, betaAgent))
	p2EnsureRunAttr(t, st, "hub-p2-tuesday", beta.ID, betaAgent.ID, "run-beta-prior", &sam.ID, fixedNow)
	// Seed directly into quota_usage_daily via ingest with no group IDs? No, use a separate event before Research/Design?
	// Even better: ingest 20 units for Sam's prior work in Beta BEFORE Sam joined Research/Design? No, Sam is already in Research/Design,
	// so to match the exact Tuesday table where Research starts at 0 and Sam starts at 20, temporarily remove Research/Design or use a prior event.
	// Let's ingest 20 units on Beta with QuotaGroupIDs=[] directly via store so Sam starts at 20/100 while Research & Design start at 0!
	priorEv := &store.UsageEvent{
		HubID: "hub-p2-tuesday", EventID: "ev-sam-prior-20", EventTS: fixedNow.Add(-2 * time.Hour), ReceivedAt: fixedNow.Add(-2 * time.Hour),
		ProjectID: beta.ID, AgentID: betaAgent.ID, RunID: "run-beta-prior", BillingUserID: &sam.ID, BrokerID: "broker-p2",
		Harness: "claude", Model: "claude-sonnet-4-6", ModelSource: telemetrycontract.ModelSourceEvent, UsageSource: store.UsageSourceNative,
		SourceKind: "claude.api_request", SourceIdentity: telemetrycontract.SourceIdentityRequestID, Status: telemetrycontract.StatusSuccess,
		TokenStatus: telemetrycontract.TokenStatusReported, ProducerEpoch: "ep-p2", ProducerSeq: 1, Calls: 1,
		Input: p2Int64Ptr(20), Output: p2Int64Ptr(0), CacheRead: p2Int64Ptr(0), CacheWrite: p2Int64Ptr(0),
		QuotaGroupIDs: []string{},
	}
	_, err = st.IngestUsageBatch(ctx, &store.UsageIngestBatchInput{AgentID: betaAgent.ID, OperationalQuotasEnabled: true, Events: []*store.UsageEvent{priorEv}})
	require.NoError(t, err)

	// Verify notify_only on Beta (20/5 units) does NOT block admission in Beta!
	betaLaunch := &store.Agent{ID: uuid.New().String(), ProjectID: beta.ID, OwnerID: sam.ID, CreatedBy: sam.ID, HarnessConfig: "claude"}
	require.NoError(t, srv.checkTokenBudgetAdmission(ctx, betaLaunch, beta), "notify_only project rule must never block admission")

	// Child agent in Atlas consumes 30 weighted units (30 input * 1.000 = 30,000 millis) via HTTP ingest.
	childAgent := &store.Agent{ID: uuid.New().String(), Slug: "atlas-child", Name: "Atlas Child", ProjectID: atlas.ID, OwnerID: sam.ID, CreatedBy: sam.ID, HarnessConfig: "claude", Phase: string(state.PhaseRunning)}
	require.NoError(t, st.CreateAgent(ctx, childAgent))
	p2EnsureRunAttr(t, st, "hub-p2-tuesday", atlas.ID, childAgent.ID, "run-child-1", &sam.ID, fixedNow)
	childTok := p2MintAgentTokenWithRun(t, srv, st, childAgent.ID, atlas.ID, "run-child-1", []AgentTokenScope{ScopeAgentStatusUpdate}, nil)

	rec := p2DoAgentHTTP(t, srv, http.MethodPost, telemetrycontract.UsageIngestAgentPath(childAgent.ID), childTok, telemetrycontract.UsageIngestRequest{
		RunID: "run-child-1", ProducerEpoch: "ep-p2", ProducerSeq: 1,
		Events: []telemetrycontract.UsageEvent{
			p2MakeHTTPEvent("hub-p2-tuesday", atlas.ID, childAgent.ID, "run-child-1", "ev-child-30", 1, fixedNow.Add(-5*time.Minute), 30, 0, 0, 0),
		},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	winStart, winEnd := store.UTCWeekWindow(fixedNow)
	assertQuotaSum := func(scopeKind, scopeID, projScope string, want int64, msg string) {
		t.Helper()
		qSum, qErr := st.SumQuotaUsageWindow(ctx, scopeKind, scopeID, projScope, winStart, winEnd)
		require.NoError(t, qErr)
		assert.Equal(t, want, qSum.TotalWeightedMillis, msg)
	}
	// Exact Tuesday overlap table:
	assertQuotaSum(store.UsageScopeKindAgent, childAgent.ID, "", 30_000, "child agent: 30 / 50")
	assertQuotaSum(store.UsageScopeKindUser, sam.ID, "", 50_000, "Sam across projects: 50 / 100")
	assertQuotaSum(store.UsageScopeKindGroup, research.ID, "", 30_000, "Research across projects: 30 / 100 (charged ONCE despite direct+nested)")
	assertQuotaSum(store.UsageScopeKindGroup, design.ID, "", 30_000, "Design across projects: 30 / 80")
	assertQuotaSum(store.UsageScopeKindProject, atlas.ID, "", 30_000, "Atlas shared project: 30 / 40")

	// Nested-only user consumes 5 units -> Research shared pool increases by 5 (once!) to 35/100.
	nestedAgent := &store.Agent{ID: uuid.New().String(), Slug: "nested-ag", Name: "Nested Ag", ProjectID: beta.ID, OwnerID: nestedUser.ID, CreatedBy: nestedUser.ID, HarnessConfig: "claude", Phase: string(state.PhaseRunning)}
	require.NoError(t, st.CreateAgent(ctx, nestedAgent))
	p2EnsureRunAttr(t, st, "hub-p2-tuesday", beta.ID, nestedAgent.ID, "run-nested-1", &nestedUser.ID, fixedNow)
	nestedTok := p2MintAgentTokenWithRun(t, srv, st, nestedAgent.ID, beta.ID, "run-nested-1", []AgentTokenScope{ScopeAgentStatusUpdate}, nil)
	recNested := p2DoAgentHTTP(t, srv, http.MethodPost, telemetrycontract.UsageIngestAgentPath(nestedAgent.ID), nestedTok, telemetrycontract.UsageIngestRequest{
		RunID: "run-nested-1", ProducerEpoch: "ep-p2", ProducerSeq: 1,
		Events: []telemetrycontract.UsageEvent{
			p2MakeHTTPEvent("hub-p2-tuesday", beta.ID, nestedAgent.ID, "run-nested-1", "ev-nested-5", 1, fixedNow.Add(-4*time.Minute), 5, 0, 0, 0),
		},
	})
	require.Equal(t, http.StatusOK, recNested.Code, recNested.Body.String())
	assertQuotaSum(store.UsageScopeKindGroup, research.ID, "", 35_000, "nested-only member charges Research pool once (+5 -> 35/100)")

	// +10 more units in Atlas exhausts Atlas (40/40 -> 429 in Atlas), while Beta still succeeds!
	rec10 := p2DoAgentHTTP(t, srv, http.MethodPost, telemetrycontract.UsageIngestAgentPath(childAgent.ID), childTok, telemetrycontract.UsageIngestRequest{
		RunID: "run-child-1", ProducerEpoch: "ep-p2", ProducerSeq: 2,
		Events: []telemetrycontract.UsageEvent{
			p2MakeHTTPEvent("hub-p2-tuesday", atlas.ID, childAgent.ID, "run-child-1", "ev-child-10", 2, fixedNow.Add(-3*time.Minute), 10, 0, 0, 0),
		},
	})
	require.Equal(t, http.StatusOK, rec10.Code, rec10.Body.String())

	atlasErr := srv.checkTokenBudgetAdmission(ctx, &store.Agent{ID: uuid.New().String(), ProjectID: atlas.ID, OwnerID: sam.ID, CreatedBy: sam.ID, HarnessConfig: "claude"}, atlas)
	var admErr *TokenBudgetAdmissionError
	require.ErrorAs(t, atlasErr, &admErr, "Atlas at 40/40 must block admission")
	assert.Equal(t, http.StatusTooManyRequests, admErr.HTTPStatus)
	assert.Equal(t, api.LaunchCodeBudgetExhausted, admErr.Code)
	assert.Equal(t, store.LimitLLMUnitsPerProjectWeek, admErr.Details["limit"])

	// Unrelated project Beta still admits!
	require.NoError(t, srv.checkTokenBudgetAdmission(ctx, betaLaunch, beta), "Atlas block must leave unrelated project Beta usable")

	// Multi-project team: exhaust Research (currently 45/100 -> add 55 via NestedUser in Beta -> 100/100).
	rec55 := p2DoAgentHTTP(t, srv, http.MethodPost, telemetrycontract.UsageIngestAgentPath(nestedAgent.ID), nestedTok, telemetrycontract.UsageIngestRequest{
		RunID: "run-nested-1", ProducerEpoch: "ep-p2", ProducerSeq: 2,
		Events: []telemetrycontract.UsageEvent{
			p2MakeHTTPEvent("hub-p2-tuesday", beta.ID, nestedAgent.ID, "run-nested-1", "ev-nested-55", 2, fixedNow.Add(-2*time.Minute), 55, 0, 0, 0),
		},
	})
	require.Equal(t, http.StatusOK, rec55.Code, rec55.Body.String())
	assertQuotaSum(store.UsageScopeKindGroup, research.ID, "", 100_000, "Research reaches 100/100")

	// Exhausted Research team blocks Sam in Beta too!
	betaTeamErr := srv.checkTokenBudgetAdmission(ctx, betaLaunch, beta)
	require.ErrorAs(t, betaTeamErr, &admErr, "exhausted multi-project team Research must block Beta")
	assert.Equal(t, http.StatusTooManyRequests, admErr.HTTPStatus)
	assert.Equal(t, store.LimitLLMUnitsPerGroupWeek, admErr.Details["limit"])
}

// TestOperationalQuotas_P2AgentDefaultPrecedenceAndSibling verifies:
// - Sibling gets a fresh agent counter while sharing Sam's personal quota
// - Project agent default overrides Hub default
// - Explicit project value 0 (unlimited) does NOT fall through to a tighter Hub default
func TestOperationalQuotas_P2AgentDefaultPrecedenceAndSibling(t *testing.T) {
	ctx := context.Background()
	srv, st := testServer(t)
	srv.SetHubID("hub-p2-agent-prec")

	fixedNow := time.Date(2026, 12, 29, 18, 0, 0, 0, time.UTC)
	srv.usageIngestNowFn = func() time.Time { return fixedNow }
	setOpQuotaP2Experiments(t, srv, true, true, false, true)
	srv.TokenBudgetEvaluator().nowFn = func() time.Time { return fixedNow }

	sam := &store.User{ID: uuid.New().String(), Email: "sam-prec@example.com", DisplayName: "Sam", Role: store.UserRoleMember, Status: "active"}
	require.NoError(t, st.CreateUser(ctx, sam))

	atlas := &store.Project{ID: uuid.New().String(), Name: "Atlas", Slug: "atlas-p-" + uuid.New().String()[:8], OwnerID: sam.ID, CreatedBy: sam.ID}
	gamma := &store.Project{ID: uuid.New().String(), Name: "Gamma", Slug: "gamma-p-" + uuid.New().String()[:8], OwnerID: sam.ID, CreatedBy: sam.ID}
	delta := &store.Project{ID: uuid.New().String(), Name: "Delta", Slug: "delta-p-" + uuid.New().String()[:8], OwnerID: sam.ID, CreatedBy: sam.ID}
	require.NoError(t, st.CreateProject(ctx, atlas))
	require.NoError(t, st.CreateProject(ctx, gamma))
	require.NoError(t, st.CreateProject(ctx, delta))

	// Hub default = 50 units; Gamma override = 20 units; Delta explicit unlimited = 0.
	p2CreateBinding(t, st, store.LimitLLMUnitsPerAgentWeek, store.EntitlementSubjectSystemDefault, "", store.QuotaScopeSystem, "", 50_000, store.TokenActionPauseNew, fixedNow)
	p2CreateBinding(t, st, store.LimitLLMUnitsPerAgentWeek, store.EntitlementSubjectSystemDefault, "", store.QuotaScopeProject, gamma.ID, 20_000, store.TokenActionPauseNew, fixedNow)
	p2CreateBinding(t, st, store.LimitLLMUnitsPerAgentWeek, store.EntitlementSubjectSystemDefault, "", store.QuotaScopeProject, delta.ID, 0, store.TokenActionPauseNew, fixedNow)
	p2CreateBinding(t, st, store.LimitLLMUnitsPerUserWeek, store.EntitlementSubjectUser, sam.ID, store.QuotaScopeSystem, "", 200_000, store.TokenActionPauseNew, fixedNow)

	agentDef, err := st.GetLimitDefinitionByName(ctx, store.LimitLLMUnitsPerAgentWeek)
	require.NoError(t, err)
	cAtlas, _, err := srv.quotaService.ResolveEffectiveAgentTokenLimit(ctx, agentDef.ID, atlas.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(50_000), cAtlas, "Atlas inherits Hub default 50")
	cGamma, _, err := srv.quotaService.ResolveEffectiveAgentTokenLimit(ctx, agentDef.ID, gamma.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(20_000), cGamma, "Gamma overrides Hub default with 20")
	cDelta, _, err := srv.quotaService.ResolveEffectiveAgentTokenLimit(ctx, agentDef.ID, delta.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(0), cDelta, "Delta explicit 0 (unlimited) must NOT fall through to Hub default 50")

	// Child A in Atlas consumes 50/50 -> Child A restart blocked, while Sibling B (0/50) succeeds!
	childA := &store.Agent{ID: uuid.New().String(), Slug: "child-a", Name: "Child A", ProjectID: atlas.ID, OwnerID: sam.ID, CreatedBy: sam.ID, HarnessConfig: "claude", Phase: string(state.PhaseRunning)}
	siblingB := &store.Agent{ID: uuid.New().String(), Slug: "sibling-b", Name: "Sibling B", ProjectID: atlas.ID, OwnerID: sam.ID, CreatedBy: sam.ID, HarnessConfig: "claude", Phase: string(state.PhaseRunning)}
	deltaAg := &store.Agent{ID: uuid.New().String(), Slug: "delta-ag", Name: "Delta Ag", ProjectID: delta.ID, OwnerID: sam.ID, CreatedBy: sam.ID, HarnessConfig: "claude", Phase: string(state.PhaseRunning)}
	require.NoError(t, st.CreateAgent(ctx, childA))
	require.NoError(t, st.CreateAgent(ctx, siblingB))
	require.NoError(t, st.CreateAgent(ctx, deltaAg))

	p2EnsureRunAttr(t, st, "hub-p2-agent-prec", atlas.ID, childA.ID, "run-ca-1", &sam.ID, fixedNow)
	p2EnsureRunAttr(t, st, "hub-p2-agent-prec", delta.ID, deltaAg.ID, "run-da-1", &sam.ID, fixedNow)
	tokA := p2MintAgentTokenWithRun(t, srv, st, childA.ID, atlas.ID, "run-ca-1", []AgentTokenScope{ScopeAgentStatusUpdate}, nil)
	tokD := p2MintAgentTokenWithRun(t, srv, st, deltaAg.ID, delta.ID, "run-da-1", []AgentTokenScope{ScopeAgentStatusUpdate}, nil)

	recA := p2DoAgentHTTP(t, srv, http.MethodPost, telemetrycontract.UsageIngestAgentPath(childA.ID), tokA, telemetrycontract.UsageIngestRequest{
		RunID: "run-ca-1", ProducerEpoch: "ep-p2", ProducerSeq: 1,
		Events: []telemetrycontract.UsageEvent{
			p2MakeHTTPEvent("hub-p2-agent-prec", atlas.ID, childA.ID, "run-ca-1", "ev-ca-50", 1, fixedNow.Add(-2*time.Minute), 50, 0, 0, 0),
		},
	})
	require.Equal(t, http.StatusOK, recA.Code, recA.Body.String())

	var admErr *TokenBudgetAdmissionError
	require.ErrorAs(t, srv.checkTokenBudgetAdmission(ctx, childA, atlas), &admErr, "Child A at 50/50 must be blocked on restart")
	assert.Equal(t, store.LimitLLMUnitsPerAgentWeek, admErr.Details["limit"])

	require.NoError(t, srv.checkTokenBudgetAdmission(ctx, siblingB, atlas), "Sibling B has fresh 0/50 agent counter and Sam has 150 left")

	// Delta agent consumes 80 units (> Hub default 50) and is STILL allowed because Delta is explicit unlimited!
	recD := p2DoAgentHTTP(t, srv, http.MethodPost, telemetrycontract.UsageIngestAgentPath(deltaAg.ID), tokD, telemetrycontract.UsageIngestRequest{
		RunID: "run-da-1", ProducerEpoch: "ep-p2", ProducerSeq: 1,
		Events: []telemetrycontract.UsageEvent{
			p2MakeHTTPEvent("hub-p2-agent-prec", delta.ID, deltaAg.ID, "run-da-1", "ev-da-80", 1, fixedNow.Add(-1*time.Minute), 80, 0, 0, 0),
		},
	})
	require.Equal(t, http.StatusOK, recD.Code, recD.Body.String())
	require.NoError(t, srv.checkTokenBudgetAdmission(ctx, deltaAg, delta), "Delta agent with explicit 0 unlimited must not be blocked by Hub default 50")
}

// TestOperationalQuotas_P2ChildOriginBindingAndPersistence verifies:
// - Trusted child creation via commitAgentCreate binds immutable quota_agent_origins
// - Descendant restart retains child counter & inherited billing user after owner change, parent restart, and parent deletion
// - Stale/mismatched parent run credentials return 409 Conflict
// - Principal-less parent binds explicit NULL billing user (agent + project counters still charged)
func TestOperationalQuotas_P2ChildOriginBindingAndPersistence(t *testing.T) {
	ctx := context.Background()
	srv, st := testServer(t)
	srv.SetHubID("hub-p2-origin")

	fixedNow := time.Date(2026, 12, 29, 18, 0, 0, 0, time.UTC)
	srv.usageIngestNowFn = func() time.Time { return fixedNow }
	setOpQuotaP2Experiments(t, srv, true, true, false, true)
	srv.TokenBudgetEvaluator().nowFn = func() time.Time { return fixedNow }

	sam := &store.User{ID: uuid.New().String(), Email: "sam-orig@example.com", DisplayName: "Sam", Role: store.UserRoleMember, Status: "active"}
	other := &store.User{ID: uuid.New().String(), Email: "other-orig@example.com", DisplayName: "Other", Role: store.UserRoleMember, Status: "active"}
	require.NoError(t, st.CreateUser(ctx, sam))
	require.NoError(t, st.CreateUser(ctx, other))

	proj := &store.Project{ID: uuid.New().String(), Name: "Atlas", Slug: "atlas-o-" + uuid.New().String()[:8], OwnerID: sam.ID, CreatedBy: sam.ID}
	require.NoError(t, st.CreateProject(ctx, proj))

	parent := &store.Agent{
		ID: uuid.New().String(), Slug: "parent-orig", Name: "Parent Orig", ProjectID: proj.ID,
		OwnerID: sam.ID, CreatedBy: sam.ID, HarnessConfig: "claude", Phase: string(state.PhaseRunning),
	}
	require.NoError(t, st.CreateAgent(ctx, parent))
	_, err := st.SetAgentRunID(ctx, parent.ID, "run-parent-1", nil)
	require.NoError(t, err)
	p2EnsureRunAttr(t, st, "hub-p2-origin", proj.ID, parent.ID, "run-parent-1", &sam.ID, fixedNow)

	// Build an authenticated agent context with matching run_id.
	parentCtx := context.WithValue(ctx, agentContextKey{}, &AgentTokenClaims{
		Claims: jwt.Claims{Subject: parent.ID},
		ProjectID:        proj.ID,
		RunID:            "run-parent-1",
		Scopes:           []AgentTokenScope{ScopeAgentCreate},
	})

	child := &store.Agent{
		ID: uuid.New().String(), Slug: "child-orig", Name: "child-orig", ProjectID: proj.ID,
		OwnerID: other.ID, CreatedBy: parent.ID, HarnessConfig: "claude", Phase: string(state.PhaseCreated),
	}
	require.NoError(t, srv.commitAgentCreate(parentCtx, agentCreateWrite{
		Ceiling:    store.EffectCeiling{Version: 1},
		Provenance: store.AuthorityProvenance{ProvenanceVersion: 1, SourcePrincipalKind: "user", SourcePrincipalID: sam.ID},
		Agent:      child,
		Slug:       child.Slug,
		Edge: &store.DelegationEdge{
			DelegatorType: store.DelegationPrincipalAgent,
			DelegatorID:   parent.ID,
			DelegateType:  store.DelegationPrincipalAgent,
			ScopeType:     store.RoleScopeProject,
			ScopeID:       proj.ID,
			Role:          "worker",
			Active:        true,
		},
		Audit: &store.MutationAuditRecord{MutationType: mutationTypeAgentDelegation, Timestamp: fixedNow},
	}))

	// Verify origin record persisted with InheritedUserID == Sam (even though child OwnerID == other!).
	origin, err := st.GetAgentQuotaOrigin(ctx, child.ID)
	require.NoError(t, err)
	assert.Equal(t, parent.ID, origin.ParentAgentID)
	assert.Equal(t, "run-parent-1", origin.ParentRunID)
	require.NotNil(t, origin.InheritedUserID)
	assert.Equal(t, sam.ID, *origin.InheritedUserID)

	// Restart parent (new RunID) and delete parent!
	_, err = st.SetAgentRunID(ctx, parent.ID, "run-parent-2", nil)
	require.NoError(t, err)
	require.NoError(t, st.DeleteAgent(ctx, parent.ID))

	// Child's admission billing user MUST still resolve to Sam after owner change + parent restart + parent deletion!
	resolvedUID, err := srv.resolveAdmissionBillingUserID(ctx, child)
	require.NoError(t, err)
	assert.Equal(t, sam.ID, resolvedUID)

	// Stale parent run rejected with ErrStaleParentRun (mapped to 409 in HTTP handler).
	liveParent := &store.Agent{
		ID: uuid.New().String(), Slug: "live-parent", Name: "Live Parent", ProjectID: proj.ID,
		OwnerID: sam.ID, CreatedBy: sam.ID, HarnessConfig: "claude", Phase: string(state.PhaseRunning),
	}
	require.NoError(t, st.CreateAgent(ctx, liveParent))
	_, err = st.SetAgentRunID(ctx, liveParent.ID, "run-live-2", nil)
	require.NoError(t, err)
	p2EnsureRunAttr(t, st, "hub-p2-origin", proj.ID, liveParent.ID, "run-live-2", &sam.ID, fixedNow)

	staleCtx := context.WithValue(ctx, agentContextKey{}, &AgentTokenClaims{
		Claims: jwt.Claims{Subject: liveParent.ID},
		ProjectID:        proj.ID,
		RunID:            "run-live-OLD-STALE",
		Scopes:           []AgentTokenScope{ScopeAgentCreate},
	})

	staleChild := &store.Agent{
		ID: uuid.New().String(), Slug: "stale-child", Name: "stale-child", ProjectID: proj.ID,
		OwnerID: sam.ID, CreatedBy: liveParent.ID, HarnessConfig: "claude", Phase: string(state.PhaseCreated),
	}
	staleErr := srv.commitAgentCreate(staleCtx, agentCreateWrite{
		Ceiling:    store.EffectCeiling{Version: 1},
		Provenance: store.AuthorityProvenance{ProvenanceVersion: 1, SourcePrincipalKind: "user", SourcePrincipalID: sam.ID},
		Agent:      staleChild,
		Slug:       staleChild.Slug,
		Edge: &store.DelegationEdge{
			DelegatorType: store.DelegationPrincipalAgent,
			DelegatorID:   liveParent.ID,
			DelegateType:  store.DelegationPrincipalAgent,
			ScopeType:     store.RoleScopeProject,
			ScopeID:       proj.ID,
			Role:          "worker",
			Active:        true,
		},
		Audit: &store.MutationAuditRecord{MutationType: mutationTypeAgentDelegation, Timestamp: fixedNow},
	})
	require.ErrorIs(t, staleErr, store.ErrStaleParentRun)

	// Principal-less parent binds explicit NULL billing user; agent + project counters still charged.
	plessParent := &store.Agent{
		ID: uuid.New().String(), Slug: "pless-parent", Name: "Pless Parent", ProjectID: proj.ID,
		HarnessConfig: "claude", Phase: string(state.PhaseRunning),
	}
	require.NoError(t, st.CreateAgent(ctx, plessParent))
	_, err = st.SetAgentRunID(ctx, plessParent.ID, "run-pless-1", nil)
	require.NoError(t, err)
	p2EnsureRunAttr(t, st, "hub-p2-origin", proj.ID, plessParent.ID, "run-pless-1", nil, fixedNow)

	plessCtx := context.WithValue(ctx, agentContextKey{}, &AgentTokenClaims{
		Claims: jwt.Claims{Subject: plessParent.ID},
		ProjectID:        proj.ID,
		RunID:            "run-pless-1",
		Scopes:           []AgentTokenScope{ScopeAgentCreate},
	})

	plessChild := &store.Agent{
		ID: uuid.New().String(), Slug: "pless-child", Name: "pless-child", ProjectID: proj.ID,
		OwnerID: other.ID, CreatedBy: plessParent.ID, HarnessConfig: "claude", Phase: string(state.PhaseCreated),
	}
	require.NoError(t, srv.commitAgentCreate(plessCtx, agentCreateWrite{
		Ceiling:    store.EffectCeiling{Version: 1},
		Provenance: store.AuthorityProvenance{ProvenanceVersion: 1, SourcePrincipalKind: "agent", SourcePrincipalID: plessParent.ID},
		Agent:      plessChild,
		Slug:       plessChild.Slug,
		Edge: &store.DelegationEdge{
			DelegatorType: store.DelegationPrincipalAgent,
			DelegatorID:   plessParent.ID,
			DelegateType:  store.DelegationPrincipalAgent,
			ScopeType:     store.RoleScopeProject,
			ScopeID:       proj.ID,
			Role:          "worker",
			Active:        true,
		},
		Audit: &store.MutationAuditRecord{MutationType: mutationTypeAgentDelegation, Timestamp: fixedNow},
	}))

	plessOrigin, err := st.GetAgentQuotaOrigin(ctx, plessChild.ID)
	require.NoError(t, err)
	assert.Nil(t, plessOrigin.InheritedUserID, "principal-less parent must bind explicit NULL inherited_user_id")
	resolvedPless, err := srv.resolveAdmissionBillingUserID(ctx, plessChild)
	require.NoError(t, err)
	assert.Empty(t, resolvedPless, "admission must honor explicit NULL origin instead of falling back to child OwnerID")
}

type p2FailingGroupStore struct {
	store.Store
	fault *storeFaultSwitch
}

func (w *p2FailingGroupStore) GetEffectiveGroupsForUsers(ctx context.Context, userIDs []string) (map[string][]string, error) {
	if w.fault.Active() {
		return nil, errors.New("injected effective-group store outage")
	}
	return w.Store.GetEffectiveGroupsForUsers(ctx, userIDs)
}

// TestOperationalQuotas_P2MembershipChangesAndIngest503 verifies:
// - Leaving Research does not refund prior consumption
// - Joining Design binds future usage to Design's remaining allowance
// - Weighted group lookup failure on ingest returns 503 without committing events
func TestOperationalQuotas_P2MembershipChangesAndIngest503(t *testing.T) {
	ctx := context.Background()
	srv, st := testServer(t)
	srv.SetHubID("hub-p2-503")

	fixedNow := time.Date(2026, 12, 29, 18, 0, 0, 0, time.UTC)
	_, fault := installStoreFault(t, srv, func(inner store.Store, f *storeFaultSwitch) *p2FailingGroupStore {
		return &p2FailingGroupStore{Store: inner, fault: f}
	})
	srv.usageIngestNowFn = func() time.Time { return fixedNow }
	setOpQuotaP2Experiments(t, srv, true, true, false, true)
	srv.TokenBudgetEvaluator().nowFn = func() time.Time { return fixedNow }

	sam := &store.User{ID: uuid.New().String(), Email: "sam-mem@example.com", DisplayName: "Sam", Role: store.UserRoleMember, Status: "active"}
	require.NoError(t, st.CreateUser(ctx, sam))
	proj := &store.Project{ID: uuid.New().String(), Name: "Atlas", Slug: "atlas-m-" + uuid.New().String()[:8], OwnerID: sam.ID, CreatedBy: sam.ID}
	require.NoError(t, st.CreateProject(ctx, proj))
	ag := &store.Agent{ID: uuid.New().String(), Slug: "mem-ag", Name: "Mem Ag", ProjectID: proj.ID, OwnerID: sam.ID, CreatedBy: sam.ID, HarnessConfig: "claude", Phase: string(state.PhaseRunning)}
	require.NoError(t, st.CreateAgent(ctx, ag))
	p2EnsureRunAttr(t, st, "hub-p2-503", proj.ID, ag.ID, "run-mem-1", &sam.ID, fixedNow)
	tok := p2MintAgentTokenWithRun(t, srv, st, ag.ID, proj.ID, "run-mem-1", []AgentTokenScope{ScopeAgentStatusUpdate}, nil)

	research := &store.Group{ID: uuid.New().String(), Name: "Research", Slug: "res-m-" + uuid.New().String()[:8], GroupType: store.GroupTypeExplicit}
	design := &store.Group{ID: uuid.New().String(), Name: "Design", Slug: "des-m-" + uuid.New().String()[:8], GroupType: store.GroupTypeExplicit}
	require.NoError(t, st.CreateGroup(ctx, research))
	require.NoError(t, st.CreateGroup(ctx, design))
	require.NoError(t, st.AddGroupMember(ctx, &store.GroupMember{GroupID: research.ID, MemberType: store.GroupMemberTypeUser, MemberID: sam.ID, Role: store.GroupMemberRoleMember}))

	p2CreateBinding(t, st, store.LimitLLMUnitsPerGroupWeek, store.EntitlementSubjectGroup, research.ID, store.QuotaScopeSystem, "", 100_000, store.TokenActionPauseNew, fixedNow)
	p2CreateBinding(t, st, store.LimitLLMUnitsPerGroupWeek, store.EntitlementSubjectGroup, design.ID, store.QuotaScopeSystem, "", 80_000, store.TokenActionPauseNew, fixedNow)
	srv.InvalidatePooledGroupCacheAll()

	// 1. Ingest 30 units while Sam is in Research.
	rec1 := p2DoAgentHTTP(t, srv, http.MethodPost, telemetrycontract.UsageIngestAgentPath(ag.ID), tok, telemetrycontract.UsageIngestRequest{
		RunID: "run-mem-1", ProducerEpoch: "ep-p2", ProducerSeq: 1,
		Events: []telemetrycontract.UsageEvent{
			p2MakeHTTPEvent("hub-p2-503", proj.ID, ag.ID, "run-mem-1", "ev-mem-1", 1, fixedNow.Add(-5*time.Minute), 30, 0, 0, 0),
		},
	})
	require.Equal(t, http.StatusOK, rec1.Code, rec1.Body.String())

	// 2. Sam leaves Research and joins Design.
	require.NoError(t, st.RemoveGroupMember(ctx, research.ID, store.GroupMemberTypeUser, sam.ID))
	require.NoError(t, st.AddGroupMember(ctx, &store.GroupMember{GroupID: design.ID, MemberType: store.GroupMemberTypeUser, MemberID: sam.ID, Role: store.GroupMemberRoleMember}))
	srv.InvalidatePooledGroupCacheForUser(sam.ID)

	// 3. Ingest 20 units -> Research stays 30/100 (no refund!), Design becomes 20/80.
	rec2 := p2DoAgentHTTP(t, srv, http.MethodPost, telemetrycontract.UsageIngestAgentPath(ag.ID), tok, telemetrycontract.UsageIngestRequest{
		RunID: "run-mem-1", ProducerEpoch: "ep-p2", ProducerSeq: 2,
		Events: []telemetrycontract.UsageEvent{
			p2MakeHTTPEvent("hub-p2-503", proj.ID, ag.ID, "run-mem-1", "ev-mem-2", 2, fixedNow.Add(-4*time.Minute), 20, 0, 0, 0),
		},
	})
	require.Equal(t, http.StatusOK, rec2.Code, rec2.Body.String())

	winStart, winEnd := store.UTCWeekWindow(fixedNow)
	resSum, err := st.SumQuotaUsageWindow(ctx, store.UsageScopeKindGroup, research.ID, "", winStart, winEnd)
	require.NoError(t, err)
	assert.Equal(t, int64(30_000), resSum.TotalWeightedMillis, "leaving Research must not refund prior consumption")
	desSum, err := st.SumQuotaUsageWindow(ctx, store.UsageScopeKindGroup, design.ID, "", winStart, winEnd)
	require.NoError(t, err)
	assert.Equal(t, int64(20_000), desSum.TotalWeightedMillis, "joining Design binds future usage to Design")

	// 4. Arm fault on GetEffectiveGroupsForUsers and evict Sam's cache -> ingest MUST return 503 and commit ZERO events!
	srv.InvalidatePooledGroupCacheForUser(sam.ID)
	fault.Arm()
	beforeErrs := srv.usageQuotaArea().WeightedGroups().ResolveErrorCount()

	rec503 := p2DoAgentHTTP(t, srv, http.MethodPost, telemetrycontract.UsageIngestAgentPath(ag.ID), tok, telemetrycontract.UsageIngestRequest{
		RunID: "run-mem-1", ProducerEpoch: "ep-p2", ProducerSeq: 3,
		Events: []telemetrycontract.UsageEvent{
			p2MakeHTTPEvent("hub-p2-503", proj.ID, ag.ID, "run-mem-1", "ev-mem-3-fail", 3, fixedNow.Add(-3*time.Minute), 15, 0, 0, 0),
		},
	})
	assert.Equal(t, http.StatusServiceUnavailable, rec503.Code, "weighted group lookup failure must return retryable 503")
	assert.Equal(t, beforeErrs+1, srv.usageQuotaArea().WeightedGroups().ResolveErrorCount())

	// Verify event was NOT committed to quota_usage_daily (st is the unwrapped store).
	samSum, err := st.SumQuotaUsageWindow(ctx, store.UsageScopeKindUser, sam.ID, "", winStart, winEnd)
	require.NoError(t, err)
	assert.Equal(t, int64(50_000), samSum.TotalWeightedMillis, "503 ingest failure must not commit or charge the batch")
}

// TestOperationalQuotas_P2ObservationPeriodsAndBindingValidation verifies:
// - Observation period start, cap-edit preservation, delete end (without erasing quota_usage_daily), and recreate gap
// - Binding shape & JS safe-integer validation on admin entitlement HTTP routes
func TestOperationalQuotas_P2ObservationPeriodsAndBindingValidation(t *testing.T) {
	ctx := context.Background()
	srv, st := testServer(t)

	currentNow := time.Date(2026, 12, 29, 18, 0, 0, 0, time.UTC)
	_, fault := installStoreFault(t, srv, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
		return &hubstorefakes.HookStore{
			Store:   inner,
			Fault:   f,
			OnDBNow: func(_ context.Context) (time.Time, error) { return currentNow, nil },
		}
	})
	fault.Arm()
	setOpQuotaP2Experiments(t, srv, true, true, false, true)

	adminID := tid("p2-obs-admin")
	createTestUserWithRole(t, st, adminID, "p2-obs-admin@example.com", store.UserRoleAdmin, store.SystemRoleHubAdmin)
	admin, err := st.GetUser(ctx, adminID)
	require.NoError(t, err)

	grp := &store.Group{ID: uuid.New().String(), Name: "ResearchObs", Slug: "res-obs-" + uuid.New().String()[:8], GroupType: store.GroupTypeExplicit}
	require.NoError(t, st.CreateGroup(ctx, grp))

	groupDef, err := st.GetLimitDefinitionByName(ctx, store.LimitLLMUnitsPerGroupWeek)
	require.NoError(t, err)
	agentDef, err := st.GetLimitDefinitionByName(ctx, store.LimitLLMUnitsPerAgentWeek)
	require.NoError(t, err)

	// Invalid binding shapes rejected with 400.
	recBad1 := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/admin/limits/"+agentDef.ID+"/entitlements", map[string]any{
		"subjectType": store.EntitlementSubjectUser,
		"subjectId":   admin.ID,
		"scopeType":   store.QuotaScopeSystem,
		"value":       50_000,
	})
	assert.Equal(t, http.StatusBadRequest, recBad1.Code)

	recBad2 := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/admin/limits/"+groupDef.ID+"/entitlements", map[string]any{
		"subjectType": store.EntitlementSubjectGroup,
		"subjectId":   grp.ID,
		"scopeType":   store.QuotaScopeSystem,
		"value":       int64(9007199254740992), // > JS MAX_SAFE_INTEGER
	})
	assert.Equal(t, http.StatusBadRequest, recBad2.Code)

	// 1. First positive binding starts observation (had_gap=false).
	recCreate := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/admin/limits/"+groupDef.ID+"/entitlements", map[string]any{
		"subjectType": store.EntitlementSubjectGroup,
		"subjectId":   grp.ID,
		"scopeType":   store.QuotaScopeSystem,
		"value":       100_000,
	})
	require.Equal(t, http.StatusCreated, recCreate.Code, recCreate.Body.String())
	var created store.EntitlementBinding
	require.NoError(t, json.Unmarshal(recCreate.Body.Bytes(), &created))

	obs1, err := st.GetQuotaPoolObservation(ctx, grp.ID, "", string(store.UsageBudgetWindowWeek))
	require.NoError(t, err)
	assert.Equal(t, currentNow, obs1.StartedAt)
	assert.Nil(t, obs1.EndedAt)
	assert.False(t, obs1.HadGap)

	// 2. Cap edit later preserves started_at.
	currentNow = currentNow.Add(1 * time.Hour)
	recUpd := doRequestAsUser(t, srv, admin, http.MethodPut, "/api/v1/admin/entitlements/"+created.ID, map[string]any{
		"subjectType": store.EntitlementSubjectGroup,
		"subjectId":   grp.ID,
		"scopeType":   store.QuotaScopeSystem,
		"value":       150_000,
	})
	require.Equal(t, http.StatusOK, recUpd.Code, recUpd.Body.String())
	obs2, err := st.GetQuotaPoolObservation(ctx, grp.ID, "", string(store.UsageBudgetWindowWeek))
	require.NoError(t, err)
	assert.Equal(t, obs1.StartedAt, obs2.StartedAt, "cap edit must preserve started_at")
	assert.Nil(t, obs2.EndedAt)
	assert.False(t, obs2.HadGap)

	// 3. Delete ends episode (ended_at != nil).
	currentNow = currentNow.Add(1 * time.Hour)
	recDel := doRequestAsUser(t, srv, admin, http.MethodDelete, "/api/v1/admin/entitlements/"+created.ID, nil)
	require.Equal(t, http.StatusNoContent, recDel.Code, recDel.Body.String())
	obs3, err := st.GetQuotaPoolObservation(ctx, grp.ID, "", string(store.UsageBudgetWindowWeek))
	require.NoError(t, err)
	require.NotNil(t, obs3.EndedAt)
	assert.Equal(t, currentNow, *obs3.EndedAt)

	// 4. Recreate starts fresh episode with had_gap=true.
	currentNow = currentNow.Add(2 * time.Hour)
	recRecreate := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/admin/limits/"+groupDef.ID+"/entitlements", map[string]any{
		"subjectType": store.EntitlementSubjectGroup,
		"subjectId":   grp.ID,
		"scopeType":   store.QuotaScopeSystem,
		"value":       120_000,
	})
	require.Equal(t, http.StatusCreated, recRecreate.Code, recRecreate.Body.String())
	obs4, err := st.GetQuotaPoolObservation(ctx, grp.ID, "", string(store.UsageBudgetWindowWeek))
	require.NoError(t, err)
	assert.Equal(t, currentNow, obs4.StartedAt, "recreate after gap starts fresh episode")
	assert.Nil(t, obs4.EndedAt)
	assert.True(t, obs4.HadGap)
}

// TestOperationalQuotas_P2DefaultOffAndRawUSDRegression verifies that when
// tokenomics.operational_quotas is OFF (even with token_budgets=ON and pricing=ON):
// - all 5 llm_units_* definitions are hidden from GET /api/v1/admin/limits
// - child creation uses standard CreateAgent (no quota_agent_origins row)
// - raw/USD budgets continue working identically
func TestOperationalQuotas_P2DefaultOffAndRawUSDRegression(t *testing.T) {
	ctx := context.Background()
	srv, st := testServer(t)

	setOpQuotaP2Experiments(t, srv, true, true, true, false)

	adminID := tid("p2-off-admin")
	createTestUserWithRole(t, st, adminID, "p2-off-admin@example.com", store.UserRoleAdmin, store.SystemRoleHubAdmin)
	admin, err := st.GetUser(ctx, adminID)
	require.NoError(t, err)

	rec := doRequestAsUser(t, srv, admin, http.MethodGet, "/api/v1/admin/limits", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var listResp listLimitDefinitionsResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &listResp))
	for _, item := range listResp.Items {
		assert.NotEqual(t, store.LimitResourceTypeLLMUnits, item.ResourceType,
			"llm_units definition %q must be hidden when operational_quotas is OFF", item.Name)
	}

	// Child agent creation with operational_quotas OFF succeeds via standard CreateAgent without requiring run_attribution.
	proj := &store.Project{ID: uuid.New().String(), Name: "OffProj", Slug: "off-proj-" + uuid.New().String()[:8], OwnerID: admin.ID, CreatedBy: admin.ID}
	require.NoError(t, st.CreateProject(ctx, proj))
	parent := &store.Agent{ID: uuid.New().String(), Slug: "off-parent", Name: "Off Parent", ProjectID: proj.ID, OwnerID: admin.ID, CreatedBy: admin.ID, Phase: string(state.PhaseRunning)}
	require.NoError(t, st.CreateAgent(ctx, parent))

	parentCtx := context.WithValue(ctx, agentContextKey{}, &AgentTokenClaims{
		Claims: jwt.Claims{Subject: parent.ID},
		ProjectID:        proj.ID,
		Scopes:           []AgentTokenScope{ScopeAgentCreate},
	})
	child := &store.Agent{ID: uuid.New().String(), Slug: "off-child", Name: "off-child", ProjectID: proj.ID, OwnerID: admin.ID, CreatedBy: parent.ID, Phase: string(state.PhaseCreated)}
	require.NoError(t, srv.commitAgentCreate(parentCtx, agentCreateWrite{
		Ceiling:    store.EffectCeiling{Version: 1},
		Provenance: store.AuthorityProvenance{ProvenanceVersion: 1, SourcePrincipalKind: "user", SourcePrincipalID: admin.ID},
		Agent:      child,
		Slug:       child.Slug,
		Edge: &store.DelegationEdge{
			DelegatorType: store.DelegationPrincipalAgent,
			DelegatorID:   parent.ID,
			DelegateType:  store.DelegationPrincipalAgent,
			ScopeType:     store.RoleScopeProject,
			ScopeID:       proj.ID,
			Role:          "worker",
			Active:        true,
		},
		Audit: &store.MutationAuditRecord{MutationType: mutationTypeAgentDelegation, Timestamp: time.Now().UTC()},
	}))
	_, err = st.GetAgentQuotaOrigin(ctx, child.ID)
	assert.ErrorIs(t, err, store.ErrNotFound, "default-off child create must not write quota_agent_origins")
}
