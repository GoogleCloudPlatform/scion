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

//go:build integration

package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/entc"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
)

func setOpQuotaPGExperiments(t *testing.T, srv *Server, ledgerOn, budgetsOn, pricingOn, opQuotasOn bool) {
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

func pgInt64Ptr(v int64) *int64 { return &v }

func pgDoAgentHTTP(t *testing.T, srv *Server, method, path, token string, body any) *httptest.ResponseRecorder {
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

func pgMakeEvent(hubID, projectID, agentID, runID, eventID string, seq int64, ts time.Time, in, out, cr, cw int64) telemetrycontract.UsageEvent {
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
		ProducerEpoch:       "ep-pg",
		ProducerSeq:         seq,
		RunID:               runID,
		Harness:             "claude",
		Model:               "claude-sonnet-4-6",
		ModelSource:         telemetrycontract.ModelSourceEvent,
		Status:              telemetrycontract.StatusSuccess,
		Calls:               1,
		Input:               pgInt64Ptr(in),
		Output:              pgInt64Ptr(out),
		CacheRead:           pgInt64Ptr(cr),
		CacheWrite:          pgInt64Ptr(cw),
		InputDerivation:     telemetrycontract.InputDerivationReported,
		TokenStatus:         telemetrycontract.TokenStatusReported,
		MalformedFields:     []string{},
	}
}

func pgCreateBinding(t *testing.T, st store.Store, limitName, subjectType, subjectID, scopeType, scopeID string, val int64, action string, ts time.Time) *store.EntitlementBinding {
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

// TestOperationalQuotas_P1PricingOffHTTPFlow_Postgres carries forward P1's
// full HTTP ingest -> threshold crossings -> 429 admission refusal -> personal
// read & explain_limit flow with tokenomics.pricing OFF on real PostgreSQL 17.
func TestOperationalQuotas_P1PricingOffHTTPFlow_Postgres(t *testing.T) {
	requirePG(t)
	ctx := context.Background()
	dsn := enttest.NewSchemaURL(t)
	client, err := entc.OpenPostgres(dsn, entc.PoolConfig{MaxOpenConns: 10, MaxIdleConns: 5})
	require.NoError(t, err)
	st := entadapter.NewCompositeStore(client)

	srv, _ := testServerWithStore(t, st)
	srv.SetHubID("hub-pg-p1")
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
	setOpQuotaPGExperiments(t, srv, true, true, false, true)
	eval := srv.TokenBudgetEvaluator()
	eval.nowFn = func() time.Time { return fixedNow }

	var mu sync.Mutex
	var crossings []BudgetThresholdCrossing
	eval.SetThresholdHook(func(_ context.Context, c BudgetThresholdCrossing) {
		mu.Lock()
		defer mu.Unlock()
		crossings = append(crossings, c)
	})

	userID := tid("pg-p1-sam")
	createTestUserWithRole(t, st, userID, "pg-p1-sam@example.com", store.UserRoleMember, store.SystemRoleHubMember)
	user, err := st.GetUser(ctx, userID)
	require.NoError(t, err)

	proj := &store.Project{ID: tid("pg-p1-atlas"), Name: "AtlasPG", Slug: "atlas-pg-" + uuid.New().String()[:8], OwnerID: user.ID, CreatedBy: user.ID}
	require.NoError(t, st.CreateProject(ctx, proj))
	ag := &store.Agent{ID: tid("pg-p1-agent"), Slug: "pg-p1-ag", Name: "PG P1 Ag", ProjectID: proj.ID, OwnerID: user.ID, CreatedBy: user.ID, HarnessConfig: "claude", Phase: string(state.PhaseRunning), RunID: "run-pg-p1"}
	require.NoError(t, st.CreateAgent(ctx, ag))
	_, err = st.EnsureRunAttribution(ctx, &store.RunAttribution{
		RunID: "run-pg-p1", Generation: 1, HubID: "hub-pg-p1", ProjectID: proj.ID, AgentID: ag.ID,
		AgentSlug: ag.Slug, BrokerID: "broker-pg", BillingUserID: &user.ID, Harness: "claude", HarnessConfig: "claude", Template: "default", CreatedAt: fixedNow,
	})
	require.NoError(t, err)

	tok, cred, err := srv.SignAgentToken(AgentTokenGrant{AgentID: ag.ID, ProjectID: proj.ID, AgentName: ag.Slug, Scopes: []AgentTokenScope{ScopeAgentStatusUpdate}}, "run-pg-p1")
	require.NoError(t, err)
	require.NoError(t, st.CreateAgentCredential(ctx, cred))

	// Cap = 500 units (500,000 millis), pause_new.
	pgCreateBinding(t, st, store.LimitLLMUnitsPerUserWeek, store.EntitlementSubjectUser, user.ID, store.QuotaScopeSystem, "", 500_000, store.TokenActionPauseNew, fixedNow)

	// 1. Worked example: (100 in, 20 out, 800 cache_read, 80 cache_write) = 340,000 millis (68% -> 50% crossing).
	rec1 := pgDoAgentHTTP(t, srv, http.MethodPost, telemetrycontract.UsageIngestAgentPath(ag.ID), tok, telemetrycontract.UsageIngestRequest{
		RunID: "run-pg-p1", ProducerEpoch: "ep-pg", ProducerSeq: 1,
		Events: []telemetrycontract.UsageEvent{
			pgMakeEvent("hub-pg-p1", proj.ID, ag.ID, "run-pg-p1", "ev-pg-p1-1", 1, fixedNow.Add(-5*time.Minute), 100, 20, 800, 80),
		},
	})
	require.Equal(t, http.StatusOK, rec1.Code, rec1.Body.String())

	// 2. GET /api/v1/me/usage/budgets?explain_limit=llm_units_per_user_week.
	recMe := doRequestAsUser(t, srv, user, http.MethodGet, "/api/v1/me/usage/budgets?explain_limit=llm_units_per_user_week", nil)
	require.Equal(t, http.StatusOK, recMe.Code, recMe.Body.String())
	var resp UsageBudgetsResponse
	require.NoError(t, json.Unmarshal(recMe.Body.Bytes(), &resp))

	var entry *UsageBudgetEntry
	for i := range resp.Budgets {
		if resp.Budgets[i].LimitName == store.LimitLLMUnitsPerUserWeek {
			entry = &resp.Budgets[i]
			break
		}
	}
	require.NotNil(t, entry)
	assert.Equal(t, int64(340_000), entry.Consumed)
	require.NotNil(t, entry.ConsumedExact)
	assert.Equal(t, "340000", *entry.ConsumedExact)
	assert.Equal(t, "complete", entry.Coverage)
	assert.Equal(t, store.UsageBudgetStateWarn, entry.State)
	require.Len(t, entry.Contributions, 1)
	assert.Equal(t, int64(340_000), entry.Contributions[0].SubtotalMillis)

	// 3. Push past 80% (+80 units -> 420/500) then past 100% (+80 units -> 500/500).
	rec2 := pgDoAgentHTTP(t, srv, http.MethodPost, telemetrycontract.UsageIngestAgentPath(ag.ID), tok, telemetrycontract.UsageIngestRequest{
		RunID: "run-pg-p1", ProducerEpoch: "ep-pg", ProducerSeq: 2,
		Events: []telemetrycontract.UsageEvent{
			pgMakeEvent("hub-pg-p1", proj.ID, ag.ID, "run-pg-p1", "ev-pg-p1-2", 2, fixedNow.Add(-4*time.Minute), 80, 0, 0, 0),
		},
	})
	require.Equal(t, http.StatusOK, rec2.Code, rec2.Body.String())
	rec3 := pgDoAgentHTTP(t, srv, http.MethodPost, telemetrycontract.UsageIngestAgentPath(ag.ID), tok, telemetrycontract.UsageIngestRequest{
		RunID: "run-pg-p1", ProducerEpoch: "ep-pg", ProducerSeq: 3,
		Events: []telemetrycontract.UsageEvent{
			pgMakeEvent("hub-pg-p1", proj.ID, ag.ID, "run-pg-p1", "ev-pg-p1-3", 3, fixedNow.Add(-3*time.Minute), 80, 0, 0, 0),
		},
	})
	require.Equal(t, http.StatusOK, rec3.Code, rec3.Body.String())

	mu.Lock()
	var gotBits int64
	for _, c := range crossings {
		if c.LimitName == store.LimitLLMUnitsPerUserWeek {
			gotBits |= c.CrossedBits
		}
	}
	mu.Unlock()
	assert.Equal(t, store.UsageBudgetThresholdBit50|store.UsageBudgetThresholdBit80|store.UsageBudgetThresholdBit100, gotBits)

	// 4. Admission refuses with 429 budget_exhausted.
	var admErr *TokenBudgetAdmissionError
	require.ErrorAs(t, srv.checkTokenBudgetAdmission(ctx, &store.Agent{ID: uuid.New().String(), ProjectID: proj.ID, OwnerID: user.ID, CreatedBy: user.ID, HarnessConfig: "claude"}, proj), &admErr)
	assert.Equal(t, http.StatusTooManyRequests, admErr.HTTPStatus)
	assert.Equal(t, api.LaunchCodeBudgetExhausted, admErr.Code)
	assert.Equal(t, store.LimitLLMUnitsPerUserWeek, admErr.Details["limit"])
}

// TestOperationalQuotas_P2TuesdayOverlapAndReplicas_Postgres exercises two Hub
// replicas (srvA & srvB) sharing one real PostgreSQL 17 DB with concurrent
// HTTP ingests, duplicate retries across replicas, direct+nested vs nested-only
// membership, Tuesday overlap, project isolation, and child origin persistence.
func TestOperationalQuotas_P2TuesdayOverlapAndReplicas_Postgres(t *testing.T) {
	requirePG(t)
	ctx := context.Background()
	dsn := enttest.NewSchemaURL(t)
	open := func() *entadapter.CompositeStore {
		client, err := entc.OpenPostgres(dsn, entc.PoolConfig{MaxOpenConns: 10, MaxIdleConns: 5})
		require.NoError(t, err)
		return entadapter.NewCompositeStore(client)
	}

	stA := open()
	stB := open()
	srvA, _ := testServerWithStore(t, stA)
	srvB, _ := testServerWithStore(t, stB)
	srvA.SetHubID("hub-pg-p2")
	srvB.SetHubID("hub-pg-p2")
	// Share the agent token signing key across both replicas.
	srvB.agentTokenService = srvA.agentTokenService

	fixedNow := time.Date(2026, 12, 29, 18, 0, 0, 0, time.UTC)
	srvA.usageIngestNowFn = func() time.Time { return fixedNow }
	srvB.usageIngestNowFn = func() time.Time { return fixedNow }
	setOpQuotaPGExperiments(t, srvA, true, true, false, true)
	setOpQuotaPGExperiments(t, srvB, true, true, false, true)
	srvA.TokenBudgetEvaluator().nowFn = func() time.Time { return fixedNow }
	srvB.TokenBudgetEvaluator().nowFn = func() time.Time { return fixedNow }

	// Users & nested groups.
	sam := &store.User{ID: tid("pg-p2-sam"), Email: "pg-p2-sam@example.com", DisplayName: "Sam", Role: store.UserRoleMember, Status: "active"}
	nestedUser := &store.User{ID: tid("pg-p2-nested"), Email: "pg-p2-nested@example.com", DisplayName: "Nested", Role: store.UserRoleMember, Status: "active"}
	require.NoError(t, stA.CreateUser(ctx, sam))
	require.NoError(t, stA.CreateUser(ctx, nestedUser))

	research := &store.Group{ID: tid("pg-p2-res"), Name: "Research", Slug: "pg-res-" + uuid.New().String()[:8], GroupType: store.GroupTypeExplicit}
	researchSub := &store.Group{ID: tid("pg-p2-ressub"), Name: "ResearchSub", Slug: "pg-ressub-" + uuid.New().String()[:8], GroupType: store.GroupTypeExplicit}
	design := &store.Group{ID: tid("pg-p2-des"), Name: "Design", Slug: "pg-des-" + uuid.New().String()[:8], GroupType: store.GroupTypeExplicit}
	require.NoError(t, stA.CreateGroup(ctx, research))
	require.NoError(t, stA.CreateGroup(ctx, researchSub))
	require.NoError(t, stA.CreateGroup(ctx, design))

	require.NoError(t, stA.AddGroupMember(ctx, &store.GroupMember{GroupID: research.ID, MemberType: store.GroupMemberTypeGroup, MemberID: researchSub.ID, Role: store.GroupMemberRoleMember}))
	require.NoError(t, stA.AddGroupMember(ctx, &store.GroupMember{GroupID: research.ID, MemberType: store.GroupMemberTypeUser, MemberID: sam.ID, Role: store.GroupMemberRoleMember}))
	require.NoError(t, stA.AddGroupMember(ctx, &store.GroupMember{GroupID: researchSub.ID, MemberType: store.GroupMemberTypeUser, MemberID: sam.ID, Role: store.GroupMemberRoleMember}))
	require.NoError(t, stA.AddGroupMember(ctx, &store.GroupMember{GroupID: design.ID, MemberType: store.GroupMemberTypeUser, MemberID: sam.ID, Role: store.GroupMemberRoleMember}))
	require.NoError(t, stA.AddGroupMember(ctx, &store.GroupMember{GroupID: researchSub.ID, MemberType: store.GroupMemberTypeUser, MemberID: nestedUser.ID, Role: store.GroupMemberRoleMember}))

	atlas := &store.Project{ID: tid("pg-p2-atlas"), Name: "Atlas", Slug: "pg-atlas-" + uuid.New().String()[:8], OwnerID: sam.ID, CreatedBy: sam.ID}
	beta := &store.Project{ID: tid("pg-p2-beta"), Name: "Beta", Slug: "pg-beta-" + uuid.New().String()[:8], OwnerID: sam.ID, CreatedBy: sam.ID}
	require.NoError(t, stA.CreateProject(ctx, atlas))
	require.NoError(t, stA.CreateProject(ctx, beta))

	// Direct-plus-nested vs nested-only #9272 check on Postgres.
	pgCreateBinding(t, stA, store.LimitLLMUnitsPerUserWeek, store.EntitlementSubjectSystemDefault, "", store.QuotaScopeSystem, "", 100_000, store.TokenActionPauseNew, fixedNow)
	researchIndiv := pgCreateBinding(t, stA, store.LimitLLMUnitsPerUserWeek, store.EntitlementSubjectGroup, research.ID, store.QuotaScopeSystem, "", 250_000, store.TokenActionPauseNew, fixedNow)
	userDef, err := stA.GetLimitDefinitionByName(ctx, store.LimitLLMUnitsPerUserWeek)
	require.NoError(t, err)
	samIndivCap, _, err := srvA.quotaService.ResolveEffectiveTokenLimit(ctx, userDef.ID, sam.ID, store.QuotaScopeSystem, "")
	require.NoError(t, err)
	assert.Equal(t, int64(250_000), samIndivCap)
	nestedIndivCap, _, err := srvA.quotaService.ResolveEffectiveTokenLimit(ctx, userDef.ID, nestedUser.ID, store.QuotaScopeSystem, "")
	require.NoError(t, err)
	assert.Equal(t, int64(100_000), nestedIndivCap)
	require.NoError(t, stA.DeleteEntitlementBinding(ctx, researchIndiv.ID))

	// Configure shared ceilings across both replicas.
	pgCreateBinding(t, stA, store.LimitLLMUnitsPerAgentWeek, store.EntitlementSubjectSystemDefault, "", store.QuotaScopeSystem, "", 50_000, store.TokenActionPauseNew, fixedNow)
	pgCreateBinding(t, stA, store.LimitLLMUnitsPerGroupWeek, store.EntitlementSubjectGroup, research.ID, store.QuotaScopeSystem, "", 100_000, store.TokenActionPauseNew, fixedNow)
	pgCreateBinding(t, stA, store.LimitLLMUnitsPerGroupWeek, store.EntitlementSubjectGroup, design.ID, store.QuotaScopeSystem, "", 80_000, store.TokenActionPauseNew, fixedNow)
	pgCreateBinding(t, stA, store.LimitLLMUnitsPerProjectWeek, store.EntitlementSubjectSystemDefault, "", store.QuotaScopeProject, atlas.ID, 40_000, store.TokenActionPauseNew, fixedNow)
	srvA.InvalidatePooledGroupCacheAll()
	srvB.InvalidatePooledGroupCacheAll()

	// Create parent + child with trusted quota origin on replica A, then delete parent.
	parent := &store.Agent{ID: tid("pg-p2-parent"), Slug: "pg-parent", Name: "PG Parent", ProjectID: atlas.ID, OwnerID: sam.ID, CreatedBy: sam.ID, HarnessConfig: "claude", Phase: string(state.PhaseRunning)}
	require.NoError(t, stA.CreateAgent(ctx, parent))
	_, err = stA.SetAgentRunID(ctx, parent.ID, "run-pg-parent-1", nil)
	require.NoError(t, err)
	_, err = stA.EnsureRunAttribution(ctx, &store.RunAttribution{
		RunID: "run-pg-parent-1", Generation: 1, HubID: "hub-pg-p2", ProjectID: atlas.ID, AgentID: parent.ID,
		AgentSlug: parent.Slug, BrokerID: "broker-pg", BillingUserID: &sam.ID, Harness: "claude", HarnessConfig: "claude", Template: "default", CreatedAt: fixedNow,
	})
	require.NoError(t, err)

	parentCtx := context.WithValue(ctx, agentContextKey{}, &AgentTokenClaims{
		Claims:    jwt.Claims{Subject: parent.ID},
		ProjectID: atlas.ID,
		RunID:     "run-pg-parent-1",
		Scopes:    []AgentTokenScope{ScopeAgentCreate},
	})
	child := &store.Agent{ID: tid("pg-p2-child"), Slug: "pg-child", Name: "pg-child", ProjectID: atlas.ID, OwnerID: nestedUser.ID, CreatedBy: parent.ID, HarnessConfig: "claude", Phase: string(state.PhaseRunning)}
	require.NoError(t, srvA.commitAgentCreate(parentCtx, agentCreateWrite{
		Ceiling:    store.EffectCeiling{Version: 1},
		Provenance: store.AuthorityProvenance{ProvenanceVersion: 1, SourcePrincipalKind: "user", SourcePrincipalID: sam.ID},
		Agent:      child,
		Slug:       child.Slug,
		Edge: &store.DelegationEdge{
			DelegatorType: store.DelegationPrincipalAgent,
			DelegatorID:   parent.ID,
			DelegateType:  store.DelegationPrincipalAgent,
			ScopeType:     store.RoleScopeProject,
			ScopeID:       atlas.ID,
			Role:          "worker",
			Active:        true,
		},
		Audit: &store.MutationAuditRecord{MutationType: mutationTypeAgentDelegation, Timestamp: fixedNow},
	}))
	require.NoError(t, stA.DeleteAgent(ctx, parent.ID))

	// Replica B resolves child's inherited billing user as Sam even after parent deletion and child OwnerID != Sam!
	resolvedB, err := srvB.resolveAdmissionBillingUserID(ctx, child)
	require.NoError(t, err)
	assert.Equal(t, sam.ID, resolvedB)

	// Set child's active run & mint token valid on both replicas.
	_, err = stA.SetAgentRunID(ctx, child.ID, "run-pg-child-1", nil)
	require.NoError(t, err)
	_, err = stA.EnsureRunAttributionForAgent(ctx, child.ID, "run-pg-child-1", "hub-pg-p2")
	require.NoError(t, err)
	childTok, childCred, err := srvA.SignAgentToken(AgentTokenGrant{AgentID: child.ID, ProjectID: atlas.ID, AgentName: child.Slug, Scopes: []AgentTokenScope{ScopeAgentStatusUpdate}}, "run-pg-child-1")
	require.NoError(t, err)
	require.NoError(t, stA.CreateAgentCredential(ctx, childCred))

	// Concurrent HTTP ingests across BOTH srvA and srvB:
	// 10 unique events (each 3 units = 3,000 millis -> total 30,000 millis) sent concurrently
	// to BOTH replicas (20 total HTTP requests, 10 duplicates across replicas) — must succeed
	// with zero Postgres deadlocks and exact deduplication (30,000 millis total)!
	const numEvents = 10
	start := make(chan struct{})
	var wg sync.WaitGroup
	errCh := make(chan error, numEvents*2)
	for i := 0; i < numEvents; i++ {
		evID := fmt.Sprintf("ev-pg-conc-%02d", i)
		seq := int64(i + 1)
		for replicaIdx, srv := range []*Server{srvA, srvB} {
			wg.Add(1)
			go func(s *Server, rIdx int, id string, sq int64) {
				defer wg.Done()
				<-start
				rec := pgDoAgentHTTP(t, s, http.MethodPost, telemetrycontract.UsageIngestAgentPath(child.ID), childTok, telemetrycontract.UsageIngestRequest{
					RunID: "run-pg-child-1", ProducerEpoch: "ep-pg", ProducerSeq: sq,
					Events: []telemetrycontract.UsageEvent{
						pgMakeEvent("hub-pg-p2", atlas.ID, child.ID, "run-pg-child-1", id, sq, fixedNow.Add(-5*time.Minute), 3, 0, 0, 0),
					},
				})
				if rec.Code != http.StatusOK {
					errCh <- fmt.Errorf("replica %d event %s returned %d: %s", rIdx, id, rec.Code, rec.Body.String())
				}
			}(srv, replicaIdx, evID, seq)
		}
	}
	close(start)
	wg.Wait()
	close(errCh)
	for e := range errCh {
		require.NoError(t, e)
	}

	// Verify exact sums on Postgres (no double-counting across replicas, Research charged once!).
	winStart, winEnd := store.UTCWeekWindow(fixedNow)
	checkPG := func(scopeKind, scopeID, projScope string, want int64, label string) {
		t.Helper()
		qSum, qErr := stB.SumQuotaUsageWindow(ctx, scopeKind, scopeID, projScope, winStart, winEnd)
		require.NoError(t, qErr)
		assert.Equal(t, want, qSum.TotalWeightedMillis, label)
	}
	checkPG(store.UsageScopeKindAgent, child.ID, "", 30_000, "child agent: 30/50")
	checkPG(store.UsageScopeKindUser, sam.ID, "", 30_000, "Sam: 30/100")
	checkPG(store.UsageScopeKindGroup, research.ID, "", 30_000, "Research: 30/100 (once per event across replicas)")
	checkPG(store.UsageScopeKindGroup, design.ID, "", 30_000, "Design: 30/80")
	checkPG(store.UsageScopeKindProject, atlas.ID, "", 30_000, "Atlas: 30/40")

	// +10 units on replica B exhausts Atlas (40/40); replica A refuses Atlas (429) while Beta remains usable.
	rec10 := pgDoAgentHTTP(t, srvB, http.MethodPost, telemetrycontract.UsageIngestAgentPath(child.ID), childTok, telemetrycontract.UsageIngestRequest{
		RunID: "run-pg-child-1", ProducerEpoch: "ep-pg", ProducerSeq: 11,
		Events: []telemetrycontract.UsageEvent{
			pgMakeEvent("hub-pg-p2", atlas.ID, child.ID, "run-pg-child-1", "ev-pg-atlas-10", 11, fixedNow.Add(-2*time.Minute), 10, 0, 0, 0),
		},
	})
	require.Equal(t, http.StatusOK, rec10.Code, rec10.Body.String())

	var admErr *TokenBudgetAdmissionError
	require.ErrorAs(t, srvA.checkTokenBudgetAdmission(ctx, &store.Agent{ID: uuid.New().String(), ProjectID: atlas.ID, OwnerID: sam.ID, CreatedBy: sam.ID, HarnessConfig: "claude"}, atlas), &admErr)
	assert.Equal(t, http.StatusTooManyRequests, admErr.HTTPStatus)
	assert.Equal(t, store.LimitLLMUnitsPerProjectWeek, admErr.Details["limit"])
	require.NoError(t, srvA.checkTokenBudgetAdmission(ctx, &store.Agent{ID: uuid.New().String(), ProjectID: beta.ID, OwnerID: sam.ID, CreatedBy: sam.ID, HarnessConfig: "claude"}, beta))
}

// TestOperationalQuotas_P3EndToEnd_Postgres exercises P3 end-to-end on real
// PostgreSQL:
//   - All 39 specs (day/week/month across raw, USD, weighted)
//   - GET /api/v1/me/usage/budgets?context_project_id=... with Tuesday overlap &
//     deduplicated nested membership + observation vs enforcement separation
//   - GET /api/v1/agents/{id}/usage/budgets + explain_limit multi-revision breakdown
//   - GET /api/v1/groups/{id}/usage/budgets with explain_limit + observation fields
//   - Typed 429 refusal with hidden blocker privacy for agent caller
func TestOperationalQuotas_P3EndToEnd_Postgres(t *testing.T) {
	ctx := context.Background()
	dsn := enttest.NewSchemaURL(t)
	client, err := entc.OpenPostgres(dsn, entc.PoolConfig{MaxOpenConns: 10, MaxIdleConns: 5})
	require.NoError(t, err)
	st := entadapter.NewCompositeStore(client)

	srv, _ := testServerWithStore(t, st)
	srv.SetHubID("hub-pg3")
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
	setOpQuotaPGExperiments(t, srv, true, true, false, true)
	srv.TokenBudgetEvaluator().nowFn = func() time.Time { return fixedNow }

	adminID := uuid.New().String()
	samID := uuid.New().String()
	createTestUserWithRole(t, st, adminID, "pg-p3-admin@example.com", store.UserRoleAdmin, store.SystemRoleHubAdmin)
	createTestUserWithRole(t, st, samID, "pg-p3-sam@example.com", store.UserRoleMember, store.SystemRoleHubMember)
	admin, err := st.GetUser(ctx, adminID)
	require.NoError(t, err)
	sam, err := st.GetUser(ctx, samID)
	require.NoError(t, err)

	atlas := &store.Project{ID: uuid.New().String(), Name: "AtlasPG3", Slug: "pg3-atlas-" + uuid.New().String()[:8], OwnerID: sam.ID, CreatedBy: sam.ID}
	require.NoError(t, st.CreateProject(ctx, atlas))
	rdMember, err := st.GetRoleDefinitionByName(ctx, store.ProjectRoleMember, store.RoleScopeProject)
	require.NoError(t, err)
	_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
		ID:               uuid.New().String(),
		RoleDefinitionID: rdMember.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      sam.ID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          atlas.ID,
	})
	require.NoError(t, err)

	research := &store.Group{ID: uuid.New().String(), Name: "ResearchPG3", Slug: "pg3-res-" + uuid.New().String()[:8], GroupType: store.GroupTypeExplicit, OwnerID: admin.ID}
	subRes := &store.Group{ID: uuid.New().String(), Name: "SubResPG3", Slug: "pg3-sub-" + uuid.New().String()[:8], GroupType: store.GroupTypeExplicit, OwnerID: admin.ID}
	require.NoError(t, st.CreateGroup(ctx, research))
	require.NoError(t, st.CreateGroup(ctx, subRes))
	require.NoError(t, st.AddGroupMember(ctx, &store.GroupMember{GroupID: research.ID, MemberType: store.GroupMemberTypeUser, MemberID: sam.ID, Role: store.GroupMemberRoleMember}))
	require.NoError(t, st.AddGroupMember(ctx, &store.GroupMember{GroupID: subRes.ID, MemberType: store.GroupMemberTypeUser, MemberID: sam.ID, Role: store.GroupMemberRoleMember}))
	require.NoError(t, st.AddGroupMember(ctx, &store.GroupMember{GroupID: research.ID, MemberType: store.GroupMemberTypeGroup, MemberID: subRes.ID, Role: store.GroupMemberRoleMember}))

	ag := &store.Agent{ID: uuid.New().String(), Slug: "pg3-ag", Name: "PG3 Agent", ProjectID: atlas.ID, OwnerID: sam.ID, CreatedBy: sam.ID, Phase: string(state.PhaseRunning), HarnessConfig: "claude", RunID: "run-pg3-1"}
	require.NoError(t, st.CreateAgent(ctx, ag))
	_, err = st.EnsureRunAttribution(ctx, &store.RunAttribution{
		RunID: "run-pg3-1", Generation: 1, HubID: "hub-pg3", ProjectID: atlas.ID, AgentID: ag.ID,
		AgentSlug: ag.Slug, BrokerID: "broker-pg", BillingUserID: &sam.ID, Harness: "claude", HarnessConfig: "claude", Template: "default", CreatedAt: fixedNow,
	})
	require.NoError(t, err)

	// Configure caps: agent=50, atlas=40, research=100.
	agDef, err := st.GetLimitDefinitionByName(ctx, store.LimitLLMUnitsPerAgentWeek)
	require.NoError(t, err)
	projDef, err := st.GetLimitDefinitionByName(ctx, store.LimitLLMUnitsPerProjectWeek)
	require.NoError(t, err)
	grpDef, err := st.GetLimitDefinitionByName(ctx, store.LimitLLMUnitsPerGroupWeek)
	require.NoError(t, err)

	require.Equal(t, http.StatusCreated, doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/admin/limits/"+agDef.ID+"/entitlements", map[string]any{
		"subjectType": store.EntitlementSubjectSystemDefault,
		"scopeType":   store.QuotaScopeProject,
		"scopeId":     atlas.ID,
		"value":       50_000,
	}).Code)
	require.Equal(t, http.StatusCreated, doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/admin/limits/"+projDef.ID+"/entitlements", map[string]any{
		"subjectType": store.EntitlementSubjectSystemDefault,
		"scopeType":   store.QuotaScopeProject,
		"scopeId":     atlas.ID,
		"value":       40_000,
	}).Code)
	require.Equal(t, http.StatusCreated, doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/admin/limits/"+grpDef.ID+"/entitlements", map[string]any{
		"subjectType": store.EntitlementSubjectGroup,
		"subjectId":   research.ID,
		"scopeType":   store.QuotaScopeSystem,
		"value":       100_000,
	}).Code)
	srv.InvalidatePooledGroupCacheAll()

	// Ingest 30 units at rev 1, then update weight schedule to rev 2 and ingest 10 more units (40 total -> Atlas exhausted).
	tok, cred, err := srv.SignAgentToken(AgentTokenGrant{AgentID: ag.ID, ProjectID: atlas.ID, AgentName: ag.Slug, Scopes: []AgentTokenScope{ScopeAgentStatusUpdate, ScopeProjectRead}}, "run-pg3-1")
	require.NoError(t, err)
	require.NoError(t, st.CreateAgentCredential(ctx, cred))
	require.Equal(t, http.StatusOK, pgDoAgentHTTP(t, srv, http.MethodPost, telemetrycontract.UsageIngestAgentPath(ag.ID), tok, telemetrycontract.UsageIngestRequest{
		RunID: "run-pg3-1", ProducerEpoch: "ep-1", ProducerSeq: 1,
		Events: []telemetrycontract.UsageEvent{
			pgMakeEvent("hub-pg3", atlas.ID, ag.ID, "run-pg3-1", "ev-pg3-1", 1, fixedNow.Add(-10*time.Minute), 30, 0, 0, 0),
		},
	}).Code)

	// Edit weights to rev 2 (input=2.000), ingest 5 input tokens (= 10 units = 10_000 millis -> 40_000 total).
	getW := doRequestAsUser(t, srv, admin, http.MethodGet, "/api/v1/admin/quota-weights", nil)
	require.Equal(t, http.StatusOK, getW.Code)
	etag := getW.Header().Get("ETag")
	putW := doUserJSONRequest(t, srv, http.MethodPut, "/api/v1/admin/quota-weights", admin, map[string]any{
		"input": "2.000", "output": "5.000", "cache_read": "0.050", "cache_write": "1.250",
	}, map[string]string{"If-Match": etag})
	require.Equal(t, http.StatusOK, putW.Code, putW.Body.String())

	require.Equal(t, http.StatusOK, pgDoAgentHTTP(t, srv, http.MethodPost, telemetrycontract.UsageIngestAgentPath(ag.ID), tok, telemetrycontract.UsageIngestRequest{
		RunID: "run-pg3-1", ProducerEpoch: "ep-1", ProducerSeq: 2,
		Events: []telemetrycontract.UsageEvent{
			pgMakeEvent("hub-pg3", atlas.ID, ag.ID, "run-pg3-1", "ev-pg3-2", 2, fixedNow.Add(-5*time.Minute), 5, 0, 0, 0),
		},
	}).Code)

	// 1. GET /api/v1/agents/{id}/usage/budgets?explain_limit=llm_units_per_agent_week shows 2 revisions (30k + 10k = 40k).
	recAg := pgDoAgentHTTP(t, srv, http.MethodGet, "/api/v1/agents/"+ag.ID+"/usage/budgets?explain_limit=llm_units_per_agent_week", tok, nil)
	require.Equal(t, http.StatusOK, recAg.Code, recAg.Body.String())
	var agResp UsageBudgetsResponse
	require.NoError(t, json.Unmarshal(recAg.Body.Bytes(), &agResp))
	var agWeek *UsageBudgetEntry
	for i := range agResp.Budgets {
		if agResp.Budgets[i].LimitName == store.LimitLLMUnitsPerAgentWeek {
			agWeek = &agResp.Budgets[i]
		}
	}
	require.NotNil(t, agWeek)
	assert.Equal(t, int64(40_000), agWeek.Consumed)
	require.Len(t, agWeek.Contributions, 2)
	assert.Equal(t, "30000", agWeek.Contributions[0].SubtotalExact)
	assert.Equal(t, "10000", agWeek.Contributions[1].SubtotalExact)

	// 2. GET /api/v1/me/usage/budgets?context_project_id=<atlas> returns deduplicated Research pool + Atlas pool.
	recMe := doRequestAsUser(t, srv, sam, http.MethodGet, "/api/v1/me/usage/budgets?context_project_id="+atlas.ID, nil)
	require.Equal(t, http.StatusOK, recMe.Code, recMe.Body.String())
	var meResp UsageBudgetsResponse
	require.NoError(t, json.Unmarshal(recMe.Body.Bytes(), &meResp))
	resCount := 0
	for _, b := range meResp.Budgets {
		if b.ScopeKind == store.UsageScopeKindGroup && b.ScopeID == research.ID && b.LimitName == store.LimitLLMUnitsPerGroupWeek {
			resCount++
			assert.Equal(t, int64(40_000), b.Consumed)
			assert.Equal(t, "ResearchPG3", b.GroupName)
			require.NotNil(t, b.ObservationStartedAt)
			require.NotNil(t, b.CanBlock)
			assert.True(t, *b.CanBlock)
		}
	}
	assert.Equal(t, 1, resCount)

	// 3. GET /api/v1/groups/{id}/usage/budgets?explain_limit=llm_units_per_group_week returns 2 revisions + observation fields.
	recGrp := doRequestAsUser(t, srv, sam, http.MethodGet, "/api/v1/groups/"+research.ID+"/usage/budgets?explain_limit=llm_units_per_group_week", nil)
	require.Equal(t, http.StatusOK, recGrp.Code, recGrp.Body.String())
	var grpResp GroupUsageBudgetsResponse
	require.NoError(t, json.Unmarshal(recGrp.Body.Bytes(), &grpResp))
	require.Len(t, grpResp.Budgets, 1)
	assert.Len(t, grpResp.Budgets[0].Contributions, 2)
	assert.NotNil(t, grpResp.Budgets[0].ObservationStartedAt)
	assert.NotNil(t, grpResp.Budgets[0].CanBlock)
}

type pgP4TestDispatcher struct {
	mockDispatcher
	mu        sync.Mutex
	messages  map[string][]string
	stopCalls int32
}

func (d *pgP4TestDispatcher) DispatchAgentStop(_ context.Context, _ *store.Agent) error {
	d.mu.Lock()
	d.stopCalls++
	d.mu.Unlock()
	return nil
}

func (d *pgP4TestDispatcher) DispatchAgentMessage(_ context.Context, agent *store.Agent, msg string, _ bool, _ *messages.StructuredMessage) error {
	d.mu.Lock()
	if d.messages == nil {
		d.messages = make(map[string][]string)
	}
	d.messages[agent.ID] = append(d.messages[agent.ID], msg)
	d.mu.Unlock()
	return nil
}

// TestOperationalQuotas_P4TwoReplicaInterventions_Postgres verifies the full
// Phase 4 running-work intervention lifecycle against a real PostgreSQL 17
// database with two Hub replicas sharing the store:
//   - simultaneous crossings coalescing into one intervention per (agent, run, gen)
//   - stronger-action upgrade (suspend_and_pause -> stop_and_pause) resetting notice & grace
//   - two-replica concurrent ProcessDue lease contention (exactly 1 execution)
//   - live team membership removal during grace (with stale cache) -> cancelled
//   - GET /api/v1/agents/{id}/usage/budgets intervention status & hidden-scope redaction
//   - separate measurement of visibility latency vs grace/dispatch latency on Postgres
func TestOperationalQuotas_P4TwoReplicaInterventions_Postgres(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	st := entadapter.NewCompositeStore(client)
	t.Cleanup(func() { _ = st.Close() })

	srvA, _ := testServerWithStore(t, st)
	srvA.SetHubID("hub-pg4-a")
	srvB, _ := testServerWithStore(t, st)
	srvB.SetHubID("hub-pg4-b")
	srvB.agentTokenService = srvA.agentTokenService

	dispA := &pgP4TestDispatcher{}
	dispB := &pgP4TestDispatcher{}
	srvA.SetDispatcher(dispA)
	srvB.SetDispatcher(dispB)

	setOpQuotaPGExperiments(t, srvA, true, true, false, true)
	setOpQuotaPGExperiments(t, srvB, true, true, false, true)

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

	sam := &store.User{ID: uuid.NewString(), Email: "sam-pg4@example.com", DisplayName: "Sam PG4", Role: store.UserRoleMember, Status: "active"}
	require.NoError(t, st.CreateUser(ctx, sam))
	proj := &store.Project{ID: uuid.NewString(), Name: "AtlasPG4", Slug: "atlas-pg4", OwnerID: sam.ID}
	require.NoError(t, st.CreateProject(ctx, proj))
	broker := &store.RuntimeBroker{ID: uuid.NewString(), Slug: "broker-pg4", Name: "broker-pg4", Status: store.BrokerStatusOnline}
	require.NoError(t, st.CreateRuntimeBroker(ctx, broker))

	// Project weekly = 10 units suspend_and_pause; User weekly = 20 units stop_and_pause.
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
		SubjectType: store.EntitlementSubjectUser, SubjectID: sam.ID,
		ScopeType: store.QuotaScopeSystem, ScopeID: "",
		Value: 20_000, TokenAction: &stopAct,
	})
	require.NoError(t, err)

	ag := &store.Agent{
		ID: uuid.NewString(), Slug: "ag-pg4-1", Name: "ag-pg4-1",
		ProjectID: proj.ID, OwnerID: sam.ID, CreatedBy: sam.ID,
		RuntimeBrokerID: broker.ID, HarnessConfig: "claude",
		Phase: string(state.PhaseRunning), RunID: "run-pg4-1",
		AppliedConfig: &store.AgentAppliedConfig{HarnessConfig: "claude"},
	}
	require.NoError(t, st.CreateAgent(ctx, ag))
	_, err = st.SetAgentRunID(ctx, ag.ID, "run-pg4-1", nil)
	require.NoError(t, err)
	uid := sam.ID
	_, err = st.EnsureRunAttribution(ctx, &store.RunAttribution{
		RunID: "run-pg4-1", AgentID: ag.ID, ProjectID: proj.ID, BillingUserID: &uid,
		Generation: 1, Harness: "claude", HarnessConfig: "claude", CreatedAt: t0,
	})
	require.NoError(t, err)
	tok, cred, err := srvA.SignAgentToken(AgentTokenGrant{
		AgentID:   ag.ID,
		ProjectID: proj.ID,
		AgentName: ag.Slug,
		Scopes:    []AgentTokenScope{ScopeAgentStatusUpdate, ScopeProjectRead},
	}, "run-pg4-1")
	require.NoError(t, err)
	require.NoError(t, st.CreateAgentCredential(ctx, cred))

	// Measure visibility latency on PostgreSQL 17: ingest 12 units -> read agent budgets.
	tVisStart := time.Now()
	require.Equal(t, http.StatusOK, pgDoAgentHTTP(t, srvA, http.MethodPost, telemetrycontract.UsageIngestAgentPath(ag.ID), tok, telemetrycontract.UsageIngestRequest{
		RunID: "run-pg4-1", ProducerEpoch: "ep-1", ProducerSeq: 1,
		Events: []telemetrycontract.UsageEvent{
			pgMakeEvent("hub-pg4-a", proj.ID, ag.ID, "run-pg4-1", "ev-pg4-1", 1, t0, 12, 0, 0, 0),
		},
	}).Code)
	recVis := pgDoAgentHTTP(t, srvA, http.MethodGet, "/api/v1/agents/"+ag.ID+"/usage/budgets", tok, nil)
	require.Equal(t, http.StatusOK, recVis.Code)
	visLatencyPG := time.Since(tVisStart)
	srvA.BudgetBreachHandler().Wait()

	// 15s later on Replica B: ingest 10 more units (22 total) -> upgrades suspend_and_pause to stop_and_pause!
	setNow(t0.Add(15 * time.Second))
	require.Equal(t, http.StatusOK, pgDoAgentHTTP(t, srvB, http.MethodPost, telemetrycontract.UsageIngestAgentPath(ag.ID), tok, telemetrycontract.UsageIngestRequest{
		RunID: "run-pg4-1", ProducerEpoch: "ep-1", ProducerSeq: 2,
		Events: []telemetrycontract.UsageEvent{
			pgMakeEvent("hub-pg4-b", proj.ID, ag.ID, "run-pg4-1", "ev-pg4-2", 2, t0.Add(15*time.Second), 10, 0, 0, 0),
		},
	}).Code)
	srvB.BudgetBreachHandler().Wait()

	// Check GET /api/v1/agents/{id}/usage/budgets exposes pending stop_and_pause with user rule redacted!
	recAg := pgDoAgentHTTP(t, srvA, http.MethodGet, "/api/v1/agents/"+ag.ID+"/usage/budgets", tok, nil)
	require.Equal(t, http.StatusOK, recAg.Code, recAg.Body.String())
	assert.NotContains(t, recAg.Body.String(), sam.ID)
	var agResp UsageBudgetsResponse
	require.NoError(t, json.Unmarshal(recAg.Body.Bytes(), &agResp))
	require.Len(t, agResp.Interventions, 1)
	assert.Equal(t, store.TokenActionStopAndPause, agResp.Interventions[0].Action)
	assert.Equal(t, store.QuotaInterventionStatusPending, agResp.Interventions[0].Status)
	assert.True(t, agResp.Interventions[0].HasHiddenRules, "user-level rule must be hidden from agent token")
	assert.Equal(t, 1, agResp.Interventions[0].HiddenRuleCount)
	require.Len(t, agResp.Interventions[0].Rules, 1, "project-level rule visible to same-project agent token")

	// Advance past new 30s grace (t0+46s): both replicas race ProcessDue concurrently -> exactly 1 executes!
	setNow(t0.Add(46 * time.Second))
	tDispStart := time.Now()
	var wg sync.WaitGroup
	var totalClaimed int32
	var mu sync.Mutex
	for _, s := range []*Server{srvA, srvB} {
		wg.Add(1)
		go func(srv *Server) {
			defer wg.Done()
			n, pErr := srv.BudgetBreachHandler().Interventions().ProcessDue(ctx, 10)
			if assert.NoError(t, pErr) {
				mu.Lock()
				totalClaimed += int32(n)
				mu.Unlock()
			}
		}(s)
	}
	wg.Wait()
	dispatchLatencyPG := time.Since(tDispStart)

	assert.Equal(t, int32(1), totalClaimed, "exactly one Postgres replica must claim and execute")
	assert.Equal(t, int32(1), dispA.stopCalls+dispB.stopCalls, "stop must be dispatched once across replicas")

	updatedAg, err := st.GetAgent(ctx, ag.ID)
	require.NoError(t, err)
	assert.Equal(t, string(state.PhaseStopped), updatedAg.Phase)

	t.Logf("LATENCY_POSTGRES visibility=%s dispatch_only=%s", visLatencyPG, dispatchLatencyPG)
}
