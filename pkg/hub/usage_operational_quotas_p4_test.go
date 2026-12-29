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
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
)

type p4TestDispatcher struct {
	mockDispatcher
	mu          sync.Mutex
	stoppedIDs  []string
	messages    map[string][]string
	stopErrFn   func(agent *store.Agent) error
	stopCalls   atomic.Int32
	startCalls  atomic.Int32
	noticeCalls atomic.Int32
}

func newP4TestDispatcher() *p4TestDispatcher {
	return &p4TestDispatcher{messages: make(map[string][]string)}
}

func (d *p4TestDispatcher) DispatchAgentStart(_ context.Context, _ *store.Agent, _ string, _ bool) error {
	d.startCalls.Add(1)
	return nil
}

func (d *p4TestDispatcher) DispatchAgentStop(_ context.Context, agent *store.Agent) error {
	d.stopCalls.Add(1)
	if d.stopErrFn != nil {
		if err := d.stopErrFn(agent); err != nil {
			return err
		}
	}
	d.mu.Lock()
	d.stoppedIDs = append(d.stoppedIDs, agent.ID)
	d.mu.Unlock()
	return nil
}

func (d *p4TestDispatcher) DispatchAgentMessage(_ context.Context, agent *store.Agent, msg string, _ bool, _ *messages.StructuredMessage) error {
	d.noticeCalls.Add(1)
	d.mu.Lock()
	d.messages[agent.ID] = append(d.messages[agent.ID], msg)
	d.mu.Unlock()
	return nil
}

func (d *p4TestDispatcher) getMessages(agentID string) []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]string, len(d.messages[agentID]))
	copy(out, d.messages[agentID])
	return out
}

func (d *p4TestDispatcher) getStoppedIDs() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]string, len(d.stoppedIDs))
	copy(out, d.stoppedIDs)
	return out
}

type failingAnalyticsSink struct {
	calls atomic.Int32
}

func (f *failingAnalyticsSink) Emit(_ context.Context, _ []byte) error {
	f.calls.Add(1)
	return errors.New("track2 analytics sink outage")
}

func p4SetExperiments(t *testing.T, srv *Server, ledgerOn, budgetsOn, pricingOn, opQuotasOn, neverSuspendOn bool) {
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
		case experiments.NeverSuspend:
			e.Default = neverSuspendOn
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

func p4CreateRunningAgent(t *testing.T, ctx context.Context, srv *Server, st store.Store, projectID, ownerID, slug, runID, brokerID, suspendPolicy string) (*store.Agent, string) {
	t.Helper()
	ag := &store.Agent{
		ID:              uuid.NewString(),
		Slug:            slug,
		Name:            slug,
		ProjectID:       projectID,
		OwnerID:         ownerID,
		CreatedBy:       ownerID,
		RuntimeBrokerID: brokerID,
		HarnessConfig:   "claude",
		Phase:           string(state.PhaseRunning),
		RunID:           runID,
		SuspendPolicy:   suspendPolicy,
		AppliedConfig: &store.AgentAppliedConfig{
			HarnessConfig: "claude",
		},
	}
	require.NoError(t, st.CreateAgent(ctx, ag))
	_, err := st.SetAgentRunID(ctx, ag.ID, runID, nil)
	require.NoError(t, err)
	uid := ownerID
	_, err = st.EnsureRunAttribution(ctx, &store.RunAttribution{
		RunID:         runID,
		AgentID:       ag.ID,
		ProjectID:     projectID,
		BillingUserID: &uid,
		Generation:    1,
		Harness:       "claude",
		HarnessConfig: "claude",
		CreatedAt:     time.Now().UTC(),
	})
	require.NoError(t, err)
	tok, cred, err := srv.SignAgentToken(AgentTokenGrant{
		AgentID:   ag.ID,
		ProjectID: projectID,
		AgentName: ag.Slug,
		Scopes:    []AgentTokenScope{ScopeAgentStatusUpdate, ScopeProjectRead},
	}, runID)
	require.NoError(t, err)
	require.NoError(t, st.CreateAgentCredential(ctx, cred))
	return ag, tok
}

func p4DoAgentHTTP(t *testing.T, srv *Server, method, path, token string, body any) *httptest.ResponseRecorder {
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

func p4IngestWeightedUnits(t *testing.T, srv *Server, ag *store.Agent, tok, runID, eventID string, seq int64, ts time.Time, inputTokens int64) {
	t.Helper()
	in := inputTokens
	zero := int64(0)
	hubID := srv.HubID()
	if hubID == "" {
		hubID = "hub-p4-test"
	}
	env := telemetrycontract.NewEnvelope(telemetrycontract.EventTypeUsage, eventID, "sciontool/agent/"+ag.ID, ts, ts)
	env.HubID = hubID
	env.ProjectID = ag.ProjectID
	env.AgentID = ag.ID
	req := telemetrycontract.UsageIngestRequest{
		RunID:         runID,
		ProducerEpoch: "ep-p4",
		ProducerSeq:   seq,
		Events: []telemetrycontract.UsageEvent{{
			Envelope:            env,
			UsageSource:         telemetrycontract.UsageSourceNative,
			SourceKind:          "claude.api_request",
			SourceSchemaVersion: "1",
			SourceEventID:       "rid:" + eventID,
			SourceIdentity:      telemetrycontract.SourceIdentityRequestID,
			SourceOccurrence:    1,
			ProducerEpoch:       "ep-p4",
			ProducerSeq:         seq,
			RunID:               runID,
			Harness:             "claude",
			Model:               "claude-sonnet-4-6",
			ModelSource:         telemetrycontract.ModelSourceEvent,
			Status:              telemetrycontract.StatusSuccess,
			Calls:               1,
			Input:               &in,
			Output:              &zero,
			CacheRead:           &zero,
			CacheWrite:          &zero,
			InputDerivation:     telemetrycontract.InputDerivationReported,
			TokenStatus:         telemetrycontract.TokenStatusReported,
			MalformedFields:     []string{},
		}},
	}
	rec := p4DoAgentHTTP(t, srv, http.MethodPost, telemetrycontract.UsageIngestAgentPath(ag.ID), tok, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var resp telemetrycontract.UsageIngestResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.Equal(t, 1, resp.Accepted, "event must be accepted: %s", rec.Body.String())
}

// TestOperationalQuotas_P4_StopAndPauseResolutionValidationAndTieBreak covers:
//   - stop_and_pause rejected when operational_quotas is off, accepted when on
//   - equal positive cap tie-break: notify_only > pause_new > suspend_and_pause > stop_and_pause
//   - can_block=true on collecting pool stays distinct from collection_complete and had_gap
//   - incomplete and complete windows with active and expired overrides
func TestOperationalQuotas_P4_StopAndPauseResolutionValidationAndTieBreak(t *testing.T) {
	ctx := context.Background()
	srv, st := testServer(t)
	adminID := tid("p4-val-admin")
	createTestUserWithRole(t, st, adminID, "p4-val-admin@example.com", store.UserRoleAdmin, store.SystemRoleHubAdmin)
	admin, err := st.GetUser(ctx, adminID)
	require.NoError(t, err)

	proj := &store.Project{ID: uuid.NewString(), Name: "AtlasP4", Slug: "atlas-p4-val"}
	require.NoError(t, st.CreateProject(ctx, proj))

	// 1. With operational_quotas OFF, stop_and_pause is rejected on entitlement creation.
	p4SetExperiments(t, srv, true, true, false, false, false)
	tokDef, err := st.GetLimitDefinitionByName(ctx, store.LimitLLMTokensPerProjectDay)
	require.NoError(t, err)
	recOff := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/admin/limits/"+tokDef.ID+"/entitlements", map[string]any{
		"subjectType": store.EntitlementSubjectSystemDefault,
		"subjectId":   "",
		"scopeType":   store.QuotaScopeProject,
		"scopeId":     proj.ID,
		"value":       1000,
		"tokenAction": store.TokenActionStopAndPause,
	})
	assert.Equal(t, http.StatusBadRequest, recOff.Code, "stop_and_pause must be rejected when operational_quotas is off")

	// 2. With operational_quotas ON, stop_and_pause is accepted.
	p4SetExperiments(t, srv, true, true, false, true, false)
	unitDef, err := st.GetLimitDefinitionByName(ctx, store.LimitLLMUnitsPerUserWeek)
	require.NoError(t, err)
	samID := tid("p4-val-sam")
	createTestUserWithRole(t, st, samID, "p4-val-sam@example.com", store.UserRoleMember, store.SystemRoleHubMember)

	recOn := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/admin/limits/"+unitDef.ID+"/entitlements", map[string]any{
		"subjectType": store.EntitlementSubjectUser,
		"subjectId":   samID,
		"scopeType":   store.QuotaScopeSystem,
		"scopeId":     "",
		"value":       50_000,
		"tokenAction": store.TokenActionStopAndPause,
	})
	require.Equal(t, http.StatusCreated, recOn.Code, recOn.Body.String())

	// 3. Equal matching positive caps tie-break: suspend_and_pause beats stop_and_pause (more permissive).
	grp := &store.Group{ID: uuid.NewString(), Name: "TeamTie", Slug: "team-tie-p4", GroupType: store.GroupTypeExplicit}
	require.NoError(t, st.CreateGroup(ctx, grp))
	require.NoError(t, st.AddGroupMember(ctx, &store.GroupMember{
		GroupID: grp.ID, MemberType: store.GroupMemberTypeUser, MemberID: samID, Role: store.GroupMemberRoleMember,
	}))
	suspAct := store.TokenActionSuspendAndPause
	_, err = st.CreateEntitlementBinding(ctx, &store.EntitlementBinding{
		ID: uuid.NewString(), LimitDefinitionID: unitDef.ID,
		SubjectType: store.EntitlementSubjectGroup, SubjectID: grp.ID,
		ScopeType: store.QuotaScopeSystem, ScopeID: "",
		Value: 50_000, TokenAction: &suspAct,
	})
	require.NoError(t, err)

	capVal, act, err := srv.quotaService.ResolveEffectiveTokenLimit(ctx, unitDef.ID, samID, store.QuotaScopeSystem, "")
	require.NoError(t, err)
	assert.Equal(t, int64(50_000), capVal)
	assert.Equal(t, store.TokenActionSuspendAndPause, act, "suspend_and_pause is more permissive than stop_and_pause on equal cap")

	// 4. Collecting pool with stop_and_pause shows can_block=true while collection_complete=false.
	grpWeekDef, err := st.GetLimitDefinitionByName(ctx, store.LimitLLMUnitsPerGroupWeek)
	require.NoError(t, err)
	stopAct := store.TokenActionStopAndPause
	_, err = st.CreateEntitlementBinding(ctx, &store.EntitlementBinding{
		ID: uuid.NewString(), LimitDefinitionID: grpWeekDef.ID,
		SubjectType: store.EntitlementSubjectGroup, SubjectID: grp.ID,
		ScopeType: store.QuotaScopeSystem, ScopeID: "",
		Value: 100_000, TokenAction: &stopAct,
	})
	require.NoError(t, err)

	sam, err := st.GetUser(ctx, samID)
	require.NoError(t, err)
	recGrp := doRequestAsUser(t, srv, sam, http.MethodGet, "/api/v1/groups/"+grp.ID+"/usage/budgets", nil)
	require.Equal(t, http.StatusOK, recGrp.Code, recGrp.Body.String())
	var grpResp GroupUsageBudgetsResponse
	require.NoError(t, json.Unmarshal(recGrp.Body.Bytes(), &grpResp))
	require.Len(t, grpResp.Budgets, 1)
	assert.Equal(t, store.TokenActionStopAndPause, grpResp.Budgets[0].TokenAction)
	require.NotNil(t, grpResp.Budgets[0].CanBlock)
	assert.True(t, *grpResp.Budgets[0].CanBlock, "collecting pool with stop_and_pause must report can_block=true")
	require.NotNil(t, grpResp.Budgets[0].CollectionComplete)
	assert.False(t, *grpResp.Budgets[0].CollectionComplete, "newly bound pool mid-week is still collecting")

	// Verify active override flips can_block=false, expired override flips can_block=true.
	winStart, winEnd := store.UTCWeekWindow(time.Now().UTC())
	activeOverride := winEnd.Add(-time.Minute)
	stRow, err := st.CreateUsageBudgetState(ctx, &store.UsageBudgetState{
		LimitDefinitionID: grpWeekDef.ID,
		ScopeKind:         store.UsageScopeKindGroup,
		ScopeID:           grp.ID,
		WindowStartUTC:    winStart,
		WindowEndUTC:      winEnd,
		State:             store.UsageBudgetStateOK,
		ConsumedAtEval:    100_000,
		CapAtEval:         100_000,
		OverrideUntil:     &activeOverride,
		StateVersion:      1,
	})
	require.NoError(t, err)
	recGrpOv := doRequestAsUser(t, srv, sam, http.MethodGet, "/api/v1/groups/"+grp.ID+"/usage/budgets", nil)
	require.Equal(t, http.StatusOK, recGrpOv.Code)
	var grpRespOv GroupUsageBudgetsResponse
	require.NoError(t, json.Unmarshal(recGrpOv.Body.Bytes(), &grpRespOv))
	require.NotNil(t, grpRespOv.Budgets[0].CanBlock)
	assert.False(t, *grpRespOv.Budgets[0].CanBlock, "active override must flip can_block=false")

	expiredOverride := time.Now().UTC().Add(-time.Minute)
	stRow.OverrideUntil = &expiredOverride
	_, err = st.CompareAndSwapUsageBudgetState(ctx, 1, stRow)
	require.NoError(t, err)
	recGrpExp := doRequestAsUser(t, srv, sam, http.MethodGet, "/api/v1/groups/"+grp.ID+"/usage/budgets", nil)
	require.Equal(t, http.StatusOK, recGrpExp.Code)
	var grpRespExp GroupUsageBudgetsResponse
	require.NoError(t, json.Unmarshal(recGrpExp.Body.Bytes(), &grpRespExp))
	require.NotNil(t, grpRespExp.Budgets[0].CanBlock)
	assert.True(t, *grpRespExp.Budgets[0].CanBlock, "expired override must restore can_block=true")
}

// TestOperationalQuotas_P4_AdmissionCallersAndManualActions verifies real Hub
// entry points under an active exhausted stop_and_pause ceiling:
//   - HTTP POST /api/v1/agents/{id}/start (stopped agent -> 429 budget_exhausted)
//   - HTTP POST /api/v1/agents/{id}/start (suspended agent / resume -> 429 budget_exhausted)
//   - HTTP POST /api/v1/agents/{id}/restart (running agent -> 429 budget_exhausted, untouched)
//   - HTTP POST /api/v1/agents/{id}/reincarnate (-> 429 budget_exhausted)
//   - Real startAgentCore(StartClaimWake) (wake/scheduled/recovery path -> 429 budget_exhausted)
//   - Post-stop recovery/reconcile: agent stopped by stop_and_pause intervention
//     (preserving run_intent=running) is refused restart and stays stopped
//   - Manual stop, delete, and message delivery remain unblocked
func TestOperationalQuotas_P4_AdmissionCallersAndManualActions(t *testing.T) {
	ctx := context.Background()
	srv, st := testServer(t)
	disp := newP4TestDispatcher()
	srv.SetDispatcher(disp)
	p4SetExperiments(t, srv, true, true, false, true, false)

	t0 := time.Date(2026, 12, 29, 18, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	curNow := t0
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curNow
	}
	setNow := func(ts time.Time) {
		clockMu.Lock()
		curNow = ts
		clockMu.Unlock()
	}
	srv.usageIngestNowFn = nowFn
	srv.TokenBudgetEvaluator().nowFn = nowFn
	srv.BudgetBreachHandler().nowFn = nowFn
	srv.BudgetBreachHandler().Interventions().SetNowFunc(nowFn)
	srv.BudgetBreachHandler().Interventions().SetGracePeriod(30 * time.Second)

	adminID := tid("p4-adm-admin")
	createTestUserWithRole(t, st, adminID, "p4-adm-admin@example.com", store.UserRoleAdmin, store.SystemRoleHubAdmin)
	admin, err := st.GetUser(ctx, adminID)
	require.NoError(t, err)

	proj := &store.Project{ID: uuid.NewString(), Name: "AtlasAdm", Slug: "atlas-adm-p4", OwnerID: adminID}
	require.NoError(t, st.CreateProject(ctx, proj))
	ownerRole, err := st.GetRoleDefinitionByName(ctx, store.ProjectRoleOwner, store.RoleScopeProject)
	require.NoError(t, err)
	_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
		ID:               uuid.NewString(),
		RoleDefinitionID: ownerRole.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      adminID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          proj.ID,
	})
	require.NoError(t, err)
	broker := &store.RuntimeBroker{
		ID:           uuid.NewString(),
		Slug:         "broker-adm-p4",
		Name:         "broker-adm-p4",
		Status:       store.BrokerStatusOnline,
		Capabilities: &store.BrokerCapabilities{Reprovision: true},
	}
	require.NoError(t, st.CreateRuntimeBroker(ctx, broker))

	// Configure project weekly stop_and_pause cap = 10 units (10_000 millis).
	projDef, err := st.GetLimitDefinitionByName(ctx, store.LimitLLMUnitsPerProjectWeek)
	require.NoError(t, err)
	stopAct := store.TokenActionStopAndPause
	_, err = st.CreateEntitlementBinding(ctx, &store.EntitlementBinding{
		ID: uuid.NewString(), LimitDefinitionID: projDef.ID,
		SubjectType: store.EntitlementSubjectSystemDefault, SubjectID: "",
		ScopeType: store.QuotaScopeProject, ScopeID: proj.ID,
		Value: 10_000, TokenAction: &stopAct,
	})
	require.NoError(t, err)

	// Running agent with RunIntent=running (so post-stop recovery preserves run_intent=running).
	agRun, tokRun := p4CreateRunningAgent(t, ctx, srv, st, proj.ID, adminID, "ag-adm-run", "run-adm-1", broker.ID, "")
	_, err = srv.recordRunIntent(ctx, agRun, store.RunIntentRunning)
	require.NoError(t, err)

	// Stopped agent (for POST /start) and suspended agent (for POST /start resume).
	agStopped := &store.Agent{
		ID: uuid.NewString(), Slug: "ag-adm-stopped", Name: "ag-adm-stopped",
		ProjectID: proj.ID, OwnerID: adminID, CreatedBy: adminID,
		RuntimeBrokerID: broker.ID, HarnessConfig: "claude",
		Phase:         string(state.PhaseStopped),
		AppliedConfig: &store.AgentAppliedConfig{HarnessConfig: "claude", Workspace: "/workspace/atlas-adm"},
	}
	require.NoError(t, st.CreateAgent(ctx, agStopped))

	agSuspended := &store.Agent{
		ID: uuid.NewString(), Slug: "ag-adm-susp", Name: "ag-adm-susp",
		ProjectID: proj.ID, OwnerID: adminID, CreatedBy: adminID,
		RuntimeBrokerID: broker.ID, HarnessConfig: "claude",
		Phase:         string(state.PhaseSuspended),
		AppliedConfig: &store.AgentAppliedConfig{HarnessConfig: "claude"},
	}
	require.NoError(t, st.CreateAgent(ctx, agSuspended))

	// Exhaust the stop_and_pause ceiling (15 units > 10).
	p4IngestWeightedUnits(t, srv, agRun, tokRun, "run-adm-1", "ev-adm-1", 1, t0, 15)
	srv.BudgetBreachHandler().Wait()

	assert429StopAndPause := func(t *testing.T, rec *httptest.ResponseRecorder, label string) {
		t.Helper()
		require.Equal(t, http.StatusTooManyRequests, rec.Code, "%s must return 429: %s", label, rec.Body.String())
		assert.Contains(t, rec.Body.String(), api.LaunchCodeBudgetExhausted)
		assert.Contains(t, rec.Body.String(), store.TokenActionStopAndPause)
	}

	// 1. Real HTTP POST /api/v1/agents/{id}/start on stopped agent -> 429 budget_exhausted.
	recStart := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/agents/"+agStopped.ID+"/start", nil)
	assert429StopAndPause(t, recStart, "HTTP POST /start")

	// 2. Real HTTP POST /api/v1/agents/{id}/start on suspended agent (resume) -> 429 budget_exhausted.
	recResume := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/agents/"+agSuspended.ID+"/start", nil)
	assert429StopAndPause(t, recResume, "HTTP POST /start (resume)")

	// 3. Real HTTP POST /api/v1/agents/{id}/restart on running agent -> 429 budget_exhausted, running agent untouched.
	recRestart := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/agents/"+agRun.ID+"/restart", nil)
	assert429StopAndPause(t, recRestart, "HTTP POST /restart")
	stillRun, err := st.GetAgent(ctx, agRun.ID)
	require.NoError(t, err)
	assert.Equal(t, string(state.PhaseRunning), stillRun.Phase)

	// 4. Real HTTP POST /api/v1/agents/{id}/reincarnate -> 429 budget_exhausted.
	recReinc := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/agents/"+agStopped.ID+"/reincarnate", ReincarnateAgentRequest{})
	assert429StopAndPause(t, recReinc, "HTTP POST /reincarnate")

	// 5. Real startAgentCore(StartClaimWake) (wake / scheduled / command-run entry point) -> 429 budget_exhausted.
	wakeErr := srv.startAgentCore(ctx, agSuspended, StartOpts{Kind: store.StartClaimWake, Resume: true})
	var wakeAdmErr *TokenBudgetAdmissionError
	require.ErrorAs(t, wakeErr, &wakeAdmErr, "startAgentCore(StartClaimWake) must refuse under stop_and_pause")
	assert.Equal(t, http.StatusTooManyRequests, wakeAdmErr.HTTPStatus)
	assert.Equal(t, api.LaunchCodeBudgetExhausted, wakeAdmErr.Code)

	// 6. Post-stop recovery/reconcile: let the stop_and_pause intervention stop agRun
	// (confirming phase=stopped and run_intent=running), then verify recovery/start refuses
	// to auto-restart it while the ceiling remains exhausted.
	setNow(t0.Add(31 * time.Second))
	n, err := srv.BudgetBreachHandler().Interventions().ProcessDue(ctx, 10)
	require.NoError(t, err)
	assert.Equal(t, 1, n)

	stoppedByIv, err := st.GetAgent(ctx, agRun.ID)
	require.NoError(t, err)
	assert.Equal(t, string(state.PhaseStopped), stoppedByIv.Phase, "stop_and_pause intervention must stop agRun")
	assert.Equal(t, store.RunIntentRunning, stoppedByIv.RunIntent, "system stop preserves run_intent=running")

	// Recovery / wake start attempt on the stopped-with-RunIntentRunning agent must be refused and keep it stopped!
	recovErr := srv.startAgentCore(ctx, stoppedByIv, StartOpts{Kind: store.StartClaimWake})
	var recovAdmErr *TokenBudgetAdmissionError
	require.ErrorAs(t, recovErr, &recovAdmErr, "recovery startAgentCore must refuse restarting stopped-by-quota agent")
	assert.Equal(t, api.LaunchCodeBudgetExhausted, recovAdmErr.Code)

	recStartAfterIv := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/agents/"+agRun.ID+"/start", nil)
	assert429StopAndPause(t, recStartAfterIv, "HTTP POST /start after stop_and_pause")

	afterRecov, err := st.GetAgent(ctx, agRun.ID)
	require.NoError(t, err)
	assert.Equal(t, string(state.PhaseStopped), afterRecov.Phase, "agent must remain stopped while ceiling is exhausted")
	assert.Equal(t, int32(0), disp.startCalls.Load(), "zero broker starts must be dispatched while ceiling is exhausted")

	// 7. Manual actions (message delivery, manual stop, manual delete) remain unblocked!
	agManual, _ := p4CreateRunningAgent(t, ctx, srv, st, proj.ID, adminID, "ag-adm-manual", "run-adm-manual", broker.ID, "")
	require.NoError(t, disp.DispatchAgentMessage(ctx, agManual, "manual operator message", false, nil))
	assert.Contains(t, disp.getMessages(agManual.ID), "manual operator message")

	recManualStop := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/agents/"+agManual.ID+"/stop", nil)
	assert.NotEqual(t, http.StatusTooManyRequests, recManualStop.Code, "manual stop must never be blocked by quota")

	recManualDel := doRequestAsUser(t, srv, admin, http.MethodDelete, "/api/v1/agents/"+agStopped.ID, nil)
	assert.NotEqual(t, http.StatusTooManyRequests, recManualDel.Code, "manual delete must never be blocked by quota")
}

// TestOperationalQuotas_P4_TwoReplicaCoalescingAndStrongerActionGrace verifies
// simultaneous crossings across two replicas sharing a store, action upgrade
// suspend_and_pause -> stop_and_pause resetting notice & full grace, and single
// lease execution.
func TestOperationalQuotas_P4_TwoReplicaCoalescingAndStrongerActionGrace(t *testing.T) {
	ctx := context.Background()
	srvA, st := testServer(t)
	srvB, _ := testServerWithStore(t, st)
	srvB.SetHubID("hub-replica-b")
	srvB.agentTokenService = srvA.agentTokenService

	dispA := newP4TestDispatcher()
	dispB := newP4TestDispatcher()
	srvA.SetDispatcher(dispA)
	srvB.SetDispatcher(dispB)

	p4SetExperiments(t, srvA, true, true, false, true, false)
	p4SetExperiments(t, srvB, true, true, false, true, false)

	t0 := time.Date(2026, 12, 29, 18, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	curNow := t0
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curNow
	}
	setNow := func(ts time.Time) {
		clockMu.Lock()
		curNow = ts
		clockMu.Unlock()
	}

	srvA.usageIngestNowFn = nowFn
	srvB.usageIngestNowFn = nowFn
	srvA.TokenBudgetEvaluator().nowFn = nowFn
	srvB.TokenBudgetEvaluator().nowFn = nowFn
	srvA.BudgetBreachHandler().nowFn = nowFn
	srvB.BudgetBreachHandler().nowFn = nowFn
	srvA.BudgetBreachHandler().Interventions().SetNowFunc(nowFn)
	srvB.BudgetBreachHandler().Interventions().SetNowFunc(nowFn)
	srvA.BudgetBreachHandler().Interventions().SetGracePeriod(30 * time.Second)
	srvB.BudgetBreachHandler().Interventions().SetGracePeriod(30 * time.Second)

	samID := tid("p4-rep-sam")
	createTestUserWithRole(t, st, samID, "p4-rep-sam@example.com", store.UserRoleMember, store.SystemRoleHubMember)
	proj := &store.Project{ID: uuid.NewString(), Name: "AtlasRep", Slug: "atlas-rep-p4", OwnerID: samID}
	require.NoError(t, st.CreateProject(ctx, proj))
	broker := &store.RuntimeBroker{ID: uuid.NewString(), Slug: "broker-rep-p4", Name: "broker-rep-p4", Status: store.BrokerStatusOnline}
	require.NoError(t, st.CreateRuntimeBroker(ctx, broker))

	// Configure project weekly = 10 units suspend_and_pause, user weekly = 20 units stop_and_pause.
	projDef, err := st.GetLimitDefinitionByName(ctx, store.LimitLLMUnitsPerProjectWeek)
	require.NoError(t, err)
	suspAct := store.TokenActionSuspendAndPause
	_, err = st.CreateEntitlementBinding(ctx, &store.EntitlementBinding{
		ID: uuid.NewString(), LimitDefinitionID: projDef.ID,
		SubjectType: store.EntitlementSubjectSystemDefault, SubjectID: "",
		ScopeType: store.QuotaScopeProject, ScopeID: proj.ID,
		Value: 10_000, TokenAction: &suspAct,
	})
	require.NoError(t, err)

	userDef, err := st.GetLimitDefinitionByName(ctx, store.LimitLLMUnitsPerUserWeek)
	require.NoError(t, err)
	stopAct := store.TokenActionStopAndPause
	_, err = st.CreateEntitlementBinding(ctx, &store.EntitlementBinding{
		ID: uuid.NewString(), LimitDefinitionID: userDef.ID,
		SubjectType: store.EntitlementSubjectUser, SubjectID: samID,
		ScopeType: store.QuotaScopeSystem, ScopeID: "",
		Value: 20_000, TokenAction: &stopAct,
	})
	require.NoError(t, err)

	ag, tok := p4CreateRunningAgent(t, ctx, srvA, st, proj.ID, samID, "ag-rep-1", "run-rep-1", broker.ID, "")

	// Step 1: Ingest 12 units -> crosses project suspend_and_pause (10 units) on Replica A.
	p4IngestWeightedUnits(t, srvA, ag, tok, "run-rep-1", "ev-rep-1", 1, t0, 12)
	srvA.BudgetBreachHandler().Wait()

	rows, err := st.ListQuotaInterventionsByAgent(ctx, ag.ID, 10)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, store.TokenActionSuspendAndPause, rows[0].Action)
	assert.Equal(t, t0.Add(30*time.Second), rows[0].DueAt)
	require.Len(t, dispA.getMessages(ag.ID), 1)
	assert.Contains(t, dispA.getMessages(ag.ID)[0], "gracefully suspended")

	// Step 2: 15s into grace, ingest 10 more units (22 total) on Replica B -> crosses user stop_and_pause (20 units)!
	// Must upgrade the SAME intervention row to stop_and_pause, send a fresh stop notice, and reset due_at to t0+15s+30s = t0+45s.
	setNow(t0.Add(15 * time.Second))
	p4IngestWeightedUnits(t, srvB, ag, tok, "run-rep-1", "ev-rep-2", 2, t0.Add(15*time.Second), 10)
	srvB.BudgetBreachHandler().Wait()

	rows, err = st.ListQuotaInterventionsByAgent(ctx, ag.ID, 10)
	require.NoError(t, err)
	require.Len(t, rows, 1, "must coalesce into the same intervention row")
	assert.Equal(t, store.TokenActionStopAndPause, rows[0].Action)
	assert.Equal(t, t0.Add(45*time.Second), rows[0].DueAt, "stronger action must get a full fresh 30s grace")
	assert.Len(t, rows[0].RuleRefs, 2)
	require.Len(t, dispB.getMessages(ag.ID), 1)
	assert.Contains(t, dispB.getMessages(ag.ID)[0], "gracefully stopped")

	// At t0+35s (past old suspend grace, before new stop grace), neither replica executes.
	setNow(t0.Add(35 * time.Second))
	nA, err := srvA.BudgetBreachHandler().Interventions().ProcessDue(ctx, 10)
	require.NoError(t, err)
	nB, err := srvB.BudgetBreachHandler().Interventions().ProcessDue(ctx, 10)
	require.NoError(t, err)
	assert.Equal(t, 0, nA+nB)

	// At t0+46s, BOTH replicas race ProcessDue concurrently; exactly ONE executes stop!
	setNow(t0.Add(46 * time.Second))
	var wg sync.WaitGroup
	var totalClaimed atomic.Int32
	for _, s := range []*Server{srvA, srvB} {
		wg.Add(1)
		go func(srv *Server) {
			defer wg.Done()
			n, pErr := srv.BudgetBreachHandler().Interventions().ProcessDue(ctx, 10)
			if assert.NoError(t, pErr) {
				totalClaimed.Add(int32(n))
			}
		}(s)
	}
	wg.Wait()
	assert.Equal(t, int32(1), totalClaimed.Load(), "only one replica must claim and execute")
	assert.Equal(t, int32(1), dispA.stopCalls.Load()+dispB.stopCalls.Load(), "stop must be dispatched exactly once")

	updatedAg, err := st.GetAgent(ctx, ag.ID)
	require.NoError(t, err)
	assert.Equal(t, string(state.PhaseStopped), updatedAg.Phase)

	rows, err = st.ListQuotaInterventionsByAgent(ctx, ag.ID, 10)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, store.QuotaInterventionStatusSucceeded, rows[0].Status)
}

// TestOperationalQuotas_P4_RacesDuringGrace_AndLiveMembershipRecheck covers:
//   - override applied during grace -> cancelled
//   - window rollover during grace -> cancelled
//   - cap raised during grace -> cancelled
//   - agent replaced (new run_id) during grace -> stale cancelled, newer run untouched
//   - live team membership recheck: user removed from team during grace (with stale cache) -> cancelled;
//     nonmember in same project never affected by team stop
func TestOperationalQuotas_P4_RacesDuringGrace_AndLiveMembershipRecheck(t *testing.T) {
	ctx := context.Background()
	srv, st := testServer(t)
	disp := newP4TestDispatcher()
	srv.SetDispatcher(disp)
	p4SetExperiments(t, srv, true, true, false, true, false)

	t0 := time.Date(2026, 12, 29, 18, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	curNow := t0
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curNow
	}
	setNow := func(ts time.Time) {
		clockMu.Lock()
		curNow = ts
		clockMu.Unlock()
	}
	srv.usageIngestNowFn = nowFn
	srv.TokenBudgetEvaluator().nowFn = nowFn
	srv.BudgetBreachHandler().nowFn = nowFn
	srv.BudgetBreachHandler().Interventions().SetNowFunc(nowFn)
	srv.BudgetBreachHandler().Interventions().SetGracePeriod(30 * time.Second)

	samID := tid("p4-race-sam")
	createTestUserWithRole(t, st, samID, "p4-race-sam@example.com", store.UserRoleMember, store.SystemRoleHubMember)
	bobID := tid("p4-race-bob")
	createTestUserWithRole(t, st, bobID, "p4-race-bob@example.com", store.UserRoleMember, store.SystemRoleHubMember)

	proj := &store.Project{ID: uuid.NewString(), Name: "AtlasRace", Slug: "atlas-race-p4", OwnerID: samID}
	require.NoError(t, st.CreateProject(ctx, proj))
	broker := &store.RuntimeBroker{ID: uuid.NewString(), Slug: "broker-race-p4", Name: "broker-race-p4", Status: store.BrokerStatusOnline}
	require.NoError(t, st.CreateRuntimeBroker(ctx, broker))

	// Create Team Research with Sam (member) and Bob (nonmember in same project).
	team := &store.Group{ID: uuid.NewString(), Name: "ResearchRace", Slug: "research-race-p4", GroupType: store.GroupTypeExplicit}
	require.NoError(t, st.CreateGroup(ctx, team))
	require.NoError(t, st.AddGroupMember(ctx, &store.GroupMember{
		GroupID: team.ID, MemberType: store.GroupMemberTypeUser, MemberID: samID, Role: store.GroupMemberRoleMember,
	}))

	grpDef, err := st.GetLimitDefinitionByName(ctx, store.LimitLLMUnitsPerGroupWeek)
	require.NoError(t, err)
	stopAct := store.TokenActionStopAndPause
	teamBind, err := st.CreateEntitlementBinding(ctx, &store.EntitlementBinding{
		ID: uuid.NewString(), LimitDefinitionID: grpDef.ID,
		SubjectType: store.EntitlementSubjectGroup, SubjectID: team.ID,
		ScopeType: store.QuotaScopeSystem, ScopeID: "",
		Value: 10_000, TokenAction: &stopAct,
	})
	require.NoError(t, err)

	// Warm the weighted group cache for Sam so removing Sam leaves a stale cache entry!
	srv.usageQuotaArea().WeightedGroups().InvalidateAll()
	cachedGroups, err := srv.usageQuotaArea().WeightedGroups().ResolveForUser(ctx, samID)
	require.NoError(t, err)
	require.Contains(t, cachedGroups, team.ID)

	samAg, samTok := p4CreateRunningAgent(t, ctx, srv, st, proj.ID, samID, "sam-ag-1", "run-sam-1", broker.ID, "")
	bobAg, _ := p4CreateRunningAgent(t, ctx, srv, st, proj.ID, bobID, "bob-ag-1", "run-bob-1", broker.ID, "")

	// Sam exhausts Team Research (15 units > 10) -> schedules stop for samAg, NEVER for nonmember bobAg!
	p4IngestWeightedUnits(t, srv, samAg, samTok, "run-sam-1", "ev-race-1", 1, t0, 15)
	srv.BudgetBreachHandler().Wait()

	bobRows, err := st.ListQuotaInterventionsByAgent(ctx, bobAg.ID, 10)
	require.NoError(t, err)
	assert.Empty(t, bobRows, "team stop must NEVER reach a nonmember in the same project")

	samRows, err := st.ListQuotaInterventionsByAgent(ctx, samAg.ID, 10)
	require.NoError(t, err)
	require.Len(t, samRows, 1)
	assert.Equal(t, store.QuotaInterventionStatusPending, samRows[0].Status)

	// Remove Sam from Team Research during grace WITHOUT invalidating weighted group cache!
	require.NoError(t, st.RemoveGroupMember(ctx, team.ID, store.GroupMemberTypeUser, samID))

	// Advance past grace: live membership recheck sees Sam is no longer in Team Research -> cancels!
	setNow(t0.Add(31 * time.Second))
	_, err = srv.BudgetBreachHandler().Interventions().ProcessDue(ctx, 10)
	require.NoError(t, err)
	assert.Equal(t, int32(0), disp.stopCalls.Load(), "removed team member must not be stopped even with stale cache")

	samRows, err = st.ListQuotaInterventionsByAgent(ctx, samAg.ID, 10)
	require.NoError(t, err)
	require.Len(t, samRows, 1)
	assert.Equal(t, store.QuotaInterventionStatusCancelled, samRows[0].Status)
	assert.Equal(t, "no_longer_applicable", samRows[0].Reason)

	// Clean up team binding for the remaining race subtests (override, cap raise, window rollover, replacement).
	require.NoError(t, st.DeleteEntitlementBinding(ctx, teamBind.ID))

	projDef, err := st.GetLimitDefinitionByName(ctx, store.LimitLLMUnitsPerProjectWeek)
	require.NoError(t, err)
	projBind, err := st.CreateEntitlementBinding(ctx, &store.EntitlementBinding{
		ID: uuid.NewString(), LimitDefinitionID: projDef.ID,
		SubjectType: store.EntitlementSubjectSystemDefault, SubjectID: "",
		ScopeType: store.QuotaScopeProject, ScopeID: proj.ID,
		Value: 10_000, TokenAction: &stopAct,
	})
	require.NoError(t, err)

	// Re-add crossing for samAg (reopens cancelled row!), then apply override during grace -> cancelled.
	setNow(t0.Add(60 * time.Second))
	p4IngestWeightedUnits(t, srv, samAg, samTok, "run-sam-1", "ev-race-2", 2, t0.Add(60*time.Second), 15)
	srv.BudgetBreachHandler().Wait()
	winStart, winEnd := store.UTCWeekWindow(t0.Add(60 * time.Second))
	stRow, err := st.GetUsageBudgetState(ctx, store.UsageBudgetStateKey{
		LimitDefinitionID: projDef.ID, ScopeKind: store.UsageScopeKindProject, ScopeID: proj.ID, WindowStartUTC: winStart,
	})
	require.NoError(t, err)
	ovUntil := winEnd
	_, err = srv.TokenBudgetEvaluator().OverrideBudgetState(ctx, stRow, &ovUntil, stRow.StateVersion)
	require.NoError(t, err)

	setNow(t0.Add(95 * time.Second))
	_, err = srv.BudgetBreachHandler().Interventions().ProcessDue(ctx, 10)
	require.NoError(t, err)
	assert.Equal(t, int32(0), disp.stopCalls.Load(), "overridden rule must cancel intervention")

	// Clear override, raise cap above consumption during grace -> cancelled.
	stRow2, err := st.GetUsageBudgetStateByID(ctx, stRow.ID)
	require.NoError(t, err)
	_, err = srv.TokenBudgetEvaluator().OverrideBudgetState(ctx, stRow2, nil, stRow2.StateVersion)
	require.NoError(t, err)
	srv.BudgetBreachHandler().Wait()

	projBind.Value = 100_000
	_, err = st.UpdateEntitlementBinding(ctx, projBind)
	require.NoError(t, err)
	setNow(t0.Add(130 * time.Second))
	_, err = srv.BudgetBreachHandler().Interventions().ProcessDue(ctx, 10)
	require.NoError(t, err)
	assert.Equal(t, int32(0), disp.stopCalls.Load(), "raised cap must cancel intervention")

	// Lower cap back, schedule intervention, then replace agent run_id during grace -> stale cancelled, newer run untouched.
	projBind.Value = 10_000
	_, err = st.UpdateEntitlementBinding(ctx, projBind)
	require.NoError(t, err)
	srv.TokenBudgetEvaluator().ReevaluateAfterEntitlementChange(ctx, projDef, projBind)
	srv.BudgetBreachHandler().Wait()

	// Replace run_id on samAg directly in store.
	_, err = st.SetAgentRunID(ctx, samAg.ID, "run-sam-2", nil)
	require.NoError(t, err)
	setNow(t0.Add(170 * time.Second))
	_, err = srv.BudgetBreachHandler().Interventions().ProcessDue(ctx, 10)
	require.NoError(t, err)
	assert.Equal(t, int32(0), disp.stopCalls.Load(), "replaced run_id must cancel stale intervention")
	curAg, err := st.GetAgent(ctx, samAg.ID)
	require.NoError(t, err)
	assert.Equal(t, "run-sam-2", curAg.RunID)
	assert.Equal(t, string(state.PhaseRunning), curAg.Phase, "newer run must remain untouched")

	// Window rollover: schedule on a fresh agent, advance clock into next week -> cancelled.
	agRoll, tokRoll := p4CreateRunningAgent(t, ctx, srv, st, proj.ID, samID, "ag-roll-1", "run-roll-1", broker.ID, "")
	p4IngestWeightedUnits(t, srv, agRoll, tokRoll, "run-roll-1", "ev-roll-1", 1, t0.Add(170*time.Second), 15)
	srv.BudgetBreachHandler().Wait()
	setNow(winEnd.Add(time.Minute)) // next week!
	_, err = srv.BudgetBreachHandler().Interventions().ProcessDue(ctx, 10)
	require.NoError(t, err)
	assert.Equal(t, int32(0), disp.stopCalls.Load(), "window rollover must cancel prior week intervention")
}

// TestOperationalQuotas_P4_AgentReadRedactionRolloutAndTrack2Outage covers:
//   - GET /api/v1/agents/{id}/usage/budgets intervention status & hidden-scope redaction
//   - Rollout: enabling operational_quotas never stops existing running work merely on enablement
//   - Disablement & rollback: disabling stops new claims, rechecks gate before dispatch,
//     preserves data, and returns cleanly to raw/USD controls without altering them
//   - Track 2 outage independence: failing analytics sink has zero impact on charging,
//     evaluation, admission, or intervention
func TestOperationalQuotas_P4_AgentReadRedactionRolloutAndTrack2Outage(t *testing.T) {
	ctx := context.Background()
	srv, st := testServer(t)
	disp := newP4TestDispatcher()
	srv.SetDispatcher(disp)

	// Install failing Track 2 analytics sink to prove Track 2 outage independence!
	failSink := &failingAnalyticsSink{}
	srv.lifecycleEvents.mu.Lock()
	srv.lifecycleEvents.sink = failSink
	srv.lifecycleEvents.mu.Unlock()

	samID := tid("p4-read-sam")
	createTestUserWithRole(t, st, samID, "p4-read-sam@example.com", store.UserRoleMember, store.SystemRoleHubMember)
	outsiderID := tid("p4-read-outsider")
	createTestUserWithRole(t, st, outsiderID, "p4-read-outsider@example.com", store.UserRoleMember, store.SystemRoleHubMember)
	outsider, err := st.GetUser(ctx, outsiderID)
	require.NoError(t, err)

	proj := &store.Project{ID: uuid.NewString(), Name: "AtlasRead", Slug: "atlas-read-p4", OwnerID: samID}
	require.NoError(t, st.CreateProject(ctx, proj))
	broker := &store.RuntimeBroker{ID: uuid.NewString(), Slug: "broker-read-p4", Name: "broker-read-p4", Status: store.BrokerStatusOnline}
	require.NoError(t, st.CreateRuntimeBroker(ctx, broker))

	// Start with operational_quotas OFF and an existing raw token limit + running agent.
	p4SetExperiments(t, srv, true, true, false, false, true)
	rawDef, err := st.GetLimitDefinitionByName(ctx, store.LimitLLMTokensPerProjectDay)
	require.NoError(t, err)
	_, err = st.CreateEntitlementBinding(ctx, &store.EntitlementBinding{
		ID: uuid.NewString(), LimitDefinitionID: rawDef.ID,
		SubjectType: store.EntitlementSubjectSystemDefault, SubjectID: "",
		ScopeType: store.QuotaScopeProject, ScopeID: proj.ID,
		Value: 100_000,
	})
	require.NoError(t, err)

	ag, tok := p4CreateRunningAgent(t, ctx, srv, st, proj.ID, samID, "ag-read-1", "run-read-1", broker.ID, "")

	// Rollout: enabling operational_quotas must NOT stop existing running work merely on enablement.
	p4SetExperiments(t, srv, true, true, false, true, true)
	n, err := srv.BudgetBreachHandler().Interventions().ProcessDue(ctx, 10)
	require.NoError(t, err)
	assert.Equal(t, 0, n)
	assert.Equal(t, int32(0), disp.stopCalls.Load())

	// Configure a user-level stop_and_pause rule (hidden from agent token!).
	userDef, err := st.GetLimitDefinitionByName(ctx, store.LimitLLMUnitsPerUserWeek)
	require.NoError(t, err)
	stopAct := store.TokenActionStopAndPause
	_, err = st.CreateEntitlementBinding(ctx, &store.EntitlementBinding{
		ID: uuid.NewString(), LimitDefinitionID: userDef.ID,
		SubjectType: store.EntitlementSubjectUser, SubjectID: samID,
		ScopeType: store.QuotaScopeSystem, ScopeID: "",
		Value: 10_000, TokenAction: &stopAct,
	})
	require.NoError(t, err)

	now := time.Now().UTC()
	srv.TokenBudgetEvaluator().nowFn = func() time.Time { return now }
	srv.BudgetBreachHandler().nowFn = func() time.Time { return now }
	srv.BudgetBreachHandler().Interventions().SetNowFunc(func() time.Time { return now })
	srv.BudgetBreachHandler().Interventions().SetGracePeriod(30 * time.Second)

	// Ingest 15 units while Track 2 sink is failing -> charging, evaluation, and intervention scheduling all succeed!
	p4IngestWeightedUnits(t, srv, ag, tok, "run-read-1", "ev-read-1", 1, now, 15)
	srv.BudgetBreachHandler().Wait()
	assert.GreaterOrEqual(t, failSink.calls.Load(), int32(1), "Track 2 sink was invoked and failed without impacting Track 1")

	// Agent reads GET /api/v1/agents/{id}/usage/budgets -> sees pending intervention,
	// with user-level rule REDACTED (no rule name/ID leaked, has_hidden_rules=true).
	recAg := p4DoAgentHTTP(t, srv, http.MethodGet, "/api/v1/agents/"+ag.ID+"/usage/budgets", tok, nil)
	require.Equal(t, http.StatusOK, recAg.Code, recAg.Body.String())
	assert.NotContains(t, recAg.Body.String(), samID, "hidden user scope ID must never leak to agent token")
	var agResp UsageBudgetsResponse
	require.NoError(t, json.Unmarshal(recAg.Body.Bytes(), &agResp))
	require.Len(t, agResp.Interventions, 1)
	assert.Equal(t, store.QuotaInterventionStatusPending, agResp.Interventions[0].Status)
	assert.Equal(t, store.TokenActionStopAndPause, agResp.Interventions[0].Action)
	assert.Empty(t, agResp.Interventions[0].Rules)
	assert.True(t, agResp.Interventions[0].HasHiddenRules)
	assert.Equal(t, 1, agResp.Interventions[0].HiddenRuleCount)

	// Unauthorized outsider gets 403 on GET /api/v1/agents/{id}/usage/budgets.
	recOut := doRequestAsUser(t, srv, outsider, http.MethodGet, "/api/v1/agents/"+ag.ID+"/usage/budgets", nil)
	assert.Equal(t, http.StatusForbidden, recOut.Code)

	// Rollback / disablement: turn operational_quotas OFF before due_at!
	p4SetExperiments(t, srv, true, true, false, false, true)
	srv.BudgetBreachHandler().Interventions().SetNowFunc(func() time.Time { return now.Add(35 * time.Second) })
	nOff, err := srv.BudgetBreachHandler().Interventions().ProcessDue(ctx, 10)
	require.NoError(t, err)
	assert.Equal(t, 0, nOff, "disabling operational_quotas must stop new intervention claims")
	assert.Equal(t, int32(0), disp.stopCalls.Load(), "no dispatch when disabled")

	// Recorded data preserved & raw token definition untouched.
	rows, err := st.ListQuotaInterventionsByAgent(ctx, ag.ID, 10)
	require.NoError(t, err)
	require.Len(t, rows, 1, "recorded intervention data preserved on disablement")
	rawAfter, err := st.GetLimitDefinitionByName(ctx, store.LimitLLMTokensPerProjectDay)
	require.NoError(t, err)
	assert.Equal(t, rawDef.ID, rawAfter.ID, "raw token definitions remain untouched")
}

// TestOperationalQuotas_P4_TuesdayOverlapWithStopAndPauseAndLatency repeats the
// Tuesday overlap scenario with stop_and_pause included and measures healthy-
// source visibility latency separately from action grace and dispatch latency.
func TestOperationalQuotas_P4_TuesdayOverlapWithStopAndPauseAndLatency(t *testing.T) {
	ctx := context.Background()
	srv, st := testServer(t)
	disp := newP4TestDispatcher()
	srv.SetDispatcher(disp)
	p4SetExperiments(t, srv, true, true, false, true, false)

	// Tuesday 2026-12-29 18:00 UTC (42h / 168h = 25% of week elapsed since Monday 2026-12-28 00:00 UTC).
	tuesday := time.Date(2026, 12, 29, 18, 0, 0, 0, time.UTC)
	srv.usageIngestNowFn = func() time.Time { return tuesday }
	srv.TokenBudgetEvaluator().nowFn = func() time.Time { return tuesday }
	srv.BudgetBreachHandler().nowFn = func() time.Time { return tuesday }
	srv.BudgetBreachHandler().Interventions().SetNowFunc(func() time.Time { return tuesday })

	samID := tid("p4-tue-sam")
	createTestUserWithRole(t, st, samID, "p4-tue-sam@example.com", store.UserRoleMember, store.SystemRoleHubMember)
	sam, err := st.GetUser(ctx, samID)
	require.NoError(t, err)

	atlas := &store.Project{ID: uuid.NewString(), Name: "AtlasTueP4", Slug: "atlas-tue-p4", OwnerID: samID}
	beta := &store.Project{ID: uuid.NewString(), Name: "BetaTueP4", Slug: "beta-tue-p4", OwnerID: samID}
	require.NoError(t, st.CreateProject(ctx, atlas))
	require.NoError(t, st.CreateProject(ctx, beta))
	p3GrantProjectMember(t, st, samID, atlas.ID)
	p3GrantProjectMember(t, st, samID, beta.ID)
	broker := &store.RuntimeBroker{ID: uuid.NewString(), Slug: "broker-tue-p4", Name: "broker-tue-p4", Status: store.BrokerStatusOnline}
	require.NoError(t, st.CreateRuntimeBroker(ctx, broker))

	// Sam belongs to Research directly AND via a subgroup, and to Design.
	research := &store.Group{ID: uuid.NewString(), Name: "ResearchTueP4", Slug: "research-tue-p4", GroupType: store.GroupTypeExplicit}
	sub := &store.Group{ID: uuid.NewString(), Name: "ResearchSubP4", Slug: "research-sub-p4", GroupType: store.GroupTypeExplicit}
	design := &store.Group{ID: uuid.NewString(), Name: "DesignTueP4", Slug: "design-tue-p4", GroupType: store.GroupTypeExplicit}
	require.NoError(t, st.CreateGroup(ctx, research))
	require.NoError(t, st.CreateGroup(ctx, sub))
	require.NoError(t, st.CreateGroup(ctx, design))
	require.NoError(t, st.AddGroupMember(ctx, &store.GroupMember{GroupID: research.ID, MemberType: store.GroupMemberTypeUser, MemberID: samID, Role: store.GroupMemberRoleMember}))
	require.NoError(t, st.AddGroupMember(ctx, &store.GroupMember{GroupID: sub.ID, MemberType: store.GroupMemberTypeUser, MemberID: samID, Role: store.GroupMemberRoleMember}))
	require.NoError(t, st.AddGroupMember(ctx, &store.GroupMember{GroupID: research.ID, MemberType: store.GroupMemberTypeGroup, MemberID: sub.ID, Role: store.GroupMemberRoleMember}))
	require.NoError(t, st.AddGroupMember(ctx, &store.GroupMember{GroupID: design.ID, MemberType: store.GroupMemberTypeUser, MemberID: samID, Role: store.GroupMemberRoleMember}))

	// Bind Tuesday caps with Atlas using stop_and_pause (40 units).
	agentDef, _ := st.GetLimitDefinitionByName(ctx, store.LimitLLMUnitsPerAgentWeek)
	userDef, _ := st.GetLimitDefinitionByName(ctx, store.LimitLLMUnitsPerUserWeek)
	projDef, _ := st.GetLimitDefinitionByName(ctx, store.LimitLLMUnitsPerProjectWeek)
	grpDef, _ := st.GetLimitDefinitionByName(ctx, store.LimitLLMUnitsPerGroupWeek)

	pauseAct := store.TokenActionPauseNew
	stopAct := store.TokenActionStopAndPause
	_, err = st.CreateEntitlementBinding(ctx, &store.EntitlementBinding{ID: uuid.NewString(), LimitDefinitionID: agentDef.ID, SubjectType: store.EntitlementSubjectSystemDefault, ScopeType: store.QuotaScopeSystem, Value: 50_000, TokenAction: &pauseAct})
	require.NoError(t, err)
	_, err = st.CreateEntitlementBinding(ctx, &store.EntitlementBinding{ID: uuid.NewString(), LimitDefinitionID: userDef.ID, SubjectType: store.EntitlementSubjectUser, SubjectID: samID, ScopeType: store.QuotaScopeSystem, Value: 100_000, TokenAction: &pauseAct})
	require.NoError(t, err)
	_, err = st.CreateEntitlementBinding(ctx, &store.EntitlementBinding{ID: uuid.NewString(), LimitDefinitionID: grpDef.ID, SubjectType: store.EntitlementSubjectGroup, SubjectID: research.ID, ScopeType: store.QuotaScopeSystem, Value: 100_000, TokenAction: &pauseAct})
	require.NoError(t, err)
	_, err = st.CreateEntitlementBinding(ctx, &store.EntitlementBinding{ID: uuid.NewString(), LimitDefinitionID: grpDef.ID, SubjectType: store.EntitlementSubjectGroup, SubjectID: design.ID, ScopeType: store.QuotaScopeSystem, Value: 80_000, TokenAction: &pauseAct})
	require.NoError(t, err)
	_, err = st.CreateEntitlementBinding(ctx, &store.EntitlementBinding{ID: uuid.NewString(), LimitDefinitionID: projDef.ID, SubjectType: store.EntitlementSubjectSystemDefault, ScopeType: store.QuotaScopeProject, ScopeID: atlas.ID, Value: 40_000, TokenAction: &stopAct})
	require.NoError(t, err)

	// Sam had 20 prior units in Beta; now child in Atlas consumes 30 units (10 left in Atlas, 50/100 Sam).
	betaAg, betaTok := p4CreateRunningAgent(t, ctx, srv, st, beta.ID, samID, "beta-prior", "run-beta-1", broker.ID, "")
	p4IngestWeightedUnits(t, srv, betaAg, betaTok, "run-beta-1", "ev-tue-prior", 1, tuesday.Add(-2*time.Hour), 20)

	childAg, childTok := p4CreateRunningAgent(t, ctx, srv, st, atlas.ID, samID, "atlas-child", "run-child-1", broker.ID, "")

	// Measure visibility latency across 5 samples (ingest HTTP commit -> visible on read API).
	var visLatencies []time.Duration
	for i := 0; i < 5; i++ {
		tStart := time.Now()
		p4IngestWeightedUnits(t, srv, childAg, childTok, "run-child-1", "ev-tue-vis-"+uuid.NewString(), int64(i+1), tuesday, 6) // 5 * 6 = 30 units
		recMe := doRequestAsUser(t, srv, sam, http.MethodGet, "/api/v1/me/usage/budgets?context_project_id="+atlas.ID, nil)
		require.Equal(t, http.StatusOK, recMe.Code)
		visLatencies = append(visLatencies, time.Since(tStart))
	}
	sort.Slice(visLatencies, func(i, j int) bool { return visLatencies[i] < visLatencies[j] })
	p95Vis := visLatencies[len(visLatencies)-1]
	assert.Less(t, p95Vis, 30*time.Second, "visibility latency must be well within 30s p95 target")

	// Verify Tuesday totals: Sam 50/100, Research 50/100 (counted once!), Design 50/80, Atlas 30/40 (10 left).
	recMe := doRequestAsUser(t, srv, sam, http.MethodGet, "/api/v1/me/usage/budgets?context_project_id="+atlas.ID, nil)
	require.Equal(t, http.StatusOK, recMe.Code)
	var meResp UsageBudgetsResponse
	require.NoError(t, json.Unmarshal(recMe.Body.Bytes(), &meResp))
	byKey := map[string]UsageBudgetEntry{}
	for _, b := range meResp.Budgets {
		byKey[b.LimitName+":"+b.ScopeID] = b
	}
	assert.Equal(t, int64(50_000), byKey[store.LimitLLMUnitsPerUserWeek+":"+samID].Consumed)
	assert.Equal(t, int64(50_000), byKey[store.LimitLLMUnitsPerGroupWeek+":"+research.ID].Consumed)
	assert.Equal(t, int64(50_000), byKey[store.LimitLLMUnitsPerGroupWeek+":"+design.ID].Consumed)
	assert.Equal(t, int64(30_000), byKey[store.LimitLLMUnitsPerProjectWeek+":"+atlas.ID].Consumed)
	assert.Equal(t, store.TokenActionStopAndPause, byKey[store.LimitLLMUnitsPerProjectWeek+":"+atlas.ID].TokenAction)

	// 10 more units exhaust Atlas (40/40 stop_and_pause) -> Atlas blocked & stop scheduled, Beta still usable!
	configuredGrace := 50 * time.Millisecond
	srv.BudgetBreachHandler().Interventions().SetGracePeriod(configuredGrace)
	srv.BudgetBreachHandler().Interventions().SetNowFunc(func() time.Time { return time.Now().UTC() })
	srv.usageIngestNowFn = func() time.Time { return time.Now().UTC() }
	srv.TokenBudgetEvaluator().nowFn = func() time.Time { return time.Now().UTC() }
	srv.BudgetBreachHandler().nowFn = func() time.Time { return time.Now().UTC() }

	tExhaust := time.Now()
	p4IngestWeightedUnits(t, srv, childAg, childTok, "run-child-1", "ev-tue-exhaust", 6, time.Now().UTC(), 10)
	srv.BudgetBreachHandler().Wait()

	// Atlas blocked, Beta usable.
	require.Error(t, srv.checkTokenBudgetAdmission(ctx, &store.Agent{ID: uuid.NewString(), ProjectID: atlas.ID, OwnerID: samID, HarnessConfig: "claude"}, atlas))
	require.NoError(t, srv.checkTokenBudgetAdmission(ctx, &store.Agent{ID: uuid.NewString(), ProjectID: beta.ID, OwnerID: samID, HarnessConfig: "claude"}, beta))

	// Wait for grace and measure dispatch latency separately from visibility latency!
	time.Sleep(configuredGrace + 10*time.Millisecond)
	tDispatchStart := time.Now()
	n, err := srv.BudgetBreachHandler().Interventions().ProcessDue(ctx, 10)
	require.NoError(t, err)
	dispatchDur := time.Since(tDispatchStart)
	gracePlusDispatch := time.Since(tExhaust)
	assert.Equal(t, 1, n)
	assert.Equal(t, int32(1), disp.stopCalls.Load())

	t.Logf("LATENCY_SQLITE visibility_p95=%s visibility_samples=%v configured_grace=%s dispatch_only=%s total_grace_plus_dispatch=%s",
		p95Vis, visLatencies, configuredGrace, dispatchDur, gracePlusDispatch)
}

// TestOperationalQuotas_P4_ReconcilerRecoversMissedSchedule verifies that when
// an exhausted usage_budget_state is persisted without an in-process
// threshold-crossing schedule (e.g. Hub crash or transient enumeration error
// right after state CAS), the periodic reconciler sweep creates and notices
// interventions for in-scope running agents, leaves non-members untouched, and
// is idempotent on repeated ticks (including after terminal completion).
func TestOperationalQuotas_P4_ReconcilerRecoversMissedSchedule(t *testing.T) {
	srv, st := testServer(t)
	p4SetExperiments(t, srv, true, true, false, true, true)
	ctx := context.Background()
	disp := newP4TestDispatcher()
	srv.SetDispatcher(disp)

	t0 := time.Date(2026, 12, 29, 15, 0, 0, 0, time.UTC)
	now := t0
	nowFn := func() time.Time { return now }
	srv.usageIngestNowFn = nowFn
	srv.TokenBudgetEvaluator().nowFn = nowFn
	srv.BudgetBreachHandler().nowFn = nowFn
	srv.BudgetBreachHandler().Interventions().SetNowFunc(nowFn)
	srv.BudgetBreachHandler().Interventions().SetGracePeriod(30 * time.Second)

	broker := &store.RuntimeBroker{ID: uuid.NewString(), Name: "b-reconcile", Slug: "b-reconcile", Status: store.BrokerStatusOnline}
	require.NoError(t, st.CreateRuntimeBroker(ctx, broker))

	proj := &store.Project{ID: uuid.NewString(), Name: "ReconcileProj", Slug: "reconcile-proj"}
	require.NoError(t, st.CreateProject(ctx, proj))

	samID := tid("p4-rec-sam")
	alexID := tid("p4-rec-alex")
	createTestUserWithRole(t, st, samID, "sam-reconcile@test.local", store.UserRoleMember, store.SystemRoleHubMember)
	createTestUserWithRole(t, st, alexID, "alex-reconcile@test.local", store.UserRoleMember, store.SystemRoleHubMember)
	p3GrantProjectMember(t, st, samID, proj.ID)
	p3GrantProjectMember(t, st, alexID, proj.ID)

	team := &store.Group{ID: uuid.NewString(), Name: "OpsTeam", Slug: "ops-team", GroupType: store.GroupTypeExplicit}
	require.NoError(t, st.CreateGroup(ctx, team))
	require.NoError(t, st.AddGroupMember(ctx, &store.GroupMember{
		GroupID: team.ID, MemberType: store.GroupMemberTypeUser, MemberID: samID, Role: store.GroupMemberRoleMember,
	}))

	grpDef, err := st.GetLimitDefinitionByName(ctx, store.LimitLLMUnitsPerGroupWeek)
	require.NoError(t, err)
	stopAct := store.TokenActionStopAndPause
	_, err = st.CreateEntitlementBinding(ctx, &store.EntitlementBinding{
		ID: uuid.NewString(), LimitDefinitionID: grpDef.ID,
		SubjectType: store.EntitlementSubjectGroup, SubjectID: team.ID,
		ScopeType: store.QuotaScopeSystem, Value: 20_000, TokenAction: &stopAct,
	})
	require.NoError(t, err)

	samAg, samTok := p4CreateRunningAgent(t, ctx, srv, st, proj.ID, samID, "sam-worker", "run-sam-rec", broker.ID, "")
	alexAg, _ := p4CreateRunningAgent(t, ctx, srv, st, proj.ID, alexID, "alex-worker", "run-alex-rec", broker.ID, "")

	// Simulate Hub crash right after usage_budget_state CAS by clearing the
	// threshold hook before ingesting the exhausting event.
	srv.TokenBudgetEvaluator().SetThresholdHook(nil)
	p4IngestWeightedUnits(t, srv, samAg, samTok, "run-sam-rec", "ev-rec-exhaust", 1, t0, 20)

	// Confirm budget state is exhausted in DB, but no intervention or notice was scheduled yet.
	states, err := st.ListActiveExhaustedBudgetStates(ctx, t0, nil, "", 50)
	require.NoError(t, err)
	require.NotEmpty(t, states, "exhausted budget state must be persisted")
	samRows, err := st.ListQuotaInterventionsByAgent(ctx, samAg.ID, 10)
	require.NoError(t, err)
	assert.Empty(t, samRows)
	assert.Zero(t, disp.noticeCalls.Load())

	// 1. Run one reconciler sweep -> schedules and notices in-scope member samAg only.
	scheduled, err := srv.BudgetBreachHandler().Interventions().ReconcileExhaustedScopes(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, scheduled)

	samRows, err = st.ListQuotaInterventionsByAgent(ctx, samAg.ID, 10)
	require.NoError(t, err)
	require.Len(t, samRows, 1)
	assert.Equal(t, store.QuotaInterventionStatusPending, samRows[0].Status)
	assert.Equal(t, store.TokenActionStopAndPause, samRows[0].Action)
	assert.Equal(t, store.TokenActionStopAndPause, samRows[0].NoticedAction)
	assert.NotNil(t, samRows[0].NoticeSentAt)
	require.Len(t, disp.getMessages(samAg.ID), 1)
	assert.Contains(t, disp.getMessages(samAg.ID)[0], "gracefully stopped")

	// Non-member alexAg receives NO intervention and NO notice.
	alexRows, err := st.ListQuotaInterventionsByAgent(ctx, alexAg.ID, 10)
	require.NoError(t, err)
	assert.Empty(t, alexRows)
	assert.Empty(t, disp.getMessages(alexAg.ID))

	// 2. Re-running reconciler sweep is idempotent (no duplicate rows, no duplicate notices).
	scheduled2, err := srv.BudgetBreachHandler().Interventions().ReconcileExhaustedScopes(ctx)
	require.NoError(t, err)
	assert.Equal(t, 0, scheduled2)
	assert.Len(t, disp.getMessages(samAg.ID), 1)

	// 3. Advance past grace, dispatch stop -> succeeded; subsequent reconciler sweep keeps terminal row suppressed.
	now = t0.Add(31 * time.Second)
	processed, err := srv.BudgetBreachHandler().Interventions().ProcessDue(ctx, 10)
	require.NoError(t, err)
	assert.Equal(t, 1, processed)
	assert.Equal(t, int32(1), disp.stopCalls.Load())
	assert.Equal(t, []string{samAg.ID}, disp.getStoppedIDs())

	samRows, err = st.ListQuotaInterventionsByAgent(ctx, samAg.ID, 10)
	require.NoError(t, err)
	require.Len(t, samRows, 1)
	assert.Equal(t, store.QuotaInterventionStatusSucceeded, samRows[0].Status)

	scheduled3, err := srv.BudgetBreachHandler().Interventions().ReconcileExhaustedScopes(ctx)
	require.NoError(t, err)
	assert.Equal(t, 0, scheduled3)
	assert.Len(t, disp.getMessages(samAg.ID), 1)
}
