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
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/usagequota"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
)

func setOperationalQuotaExperimentsForTest(t *testing.T, srv *Server, ledgerOn, budgetsOn, pricingOn, opQuotasOn bool) {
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

func pinOperationalQuotaDBNow(t *testing.T, srv *Server, nowFn func() time.Time) {
	t.Helper()
	_, fault := installStoreFault(t, srv, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
		return &hubstorefakes.HookStore{
			Store: inner,
			Fault: f,
			OnDBNow: func(_ context.Context) (time.Time, error) {
				return nowFn(), nil
			},
		}
	})
	fault.Arm()
}

func int64PtrQuotaTest(v int64) *int64 { return &v }

func ensureOperationalQuotaRunAttribution(t *testing.T, st store.Store, projectID, agentID, runID, userID string, ts time.Time) {
	t.Helper()
	uid := userID
	_, err := st.EnsureRunAttribution(context.Background(), &store.RunAttribution{
		RunID:         runID,
		Generation:    1,
		HubID:         "hub-p1",
		ProjectID:     projectID,
		AgentID:       agentID,
		AgentSlug:     "agent-" + agentID[:8],
		BrokerID:      "broker-p1",
		BillingUserID: &uid,
		Harness:       "claude",
		HarnessConfig: "claude",
		Template:      "default",
		CreatedAt:     ts,
	})
	require.NoError(t, err)
}

func makeOperationalQuotaUsageEvent(
	eventID string,
	seq int64,
	ts time.Time,
	projectID, agentID, runID, userID string,
	in, out, cr, cw *int64,
) *store.UsageEvent {
	uid := userID
	return &store.UsageEvent{
		HubID:          "hub-p1",
		EventID:        eventID,
		EventTS:        ts,
		ReceivedAt:     ts,
		ProjectID:      projectID,
		AgentID:        agentID,
		RunID:          runID,
		BillingUserID:  &uid,
		BrokerID:       "broker-p1",
		Harness:        "claude",
		Model:          "claude-sonnet-4-6",
		ModelSource:    telemetrycontract.ModelSourceEvent,
		UsageSource:    store.UsageSourceNative,
		SourceKind:     "claude.api_request",
		SourceIdentity: telemetrycontract.SourceIdentityRequestID,
		Status:         telemetrycontract.StatusSuccess,
		TokenStatus:    telemetrycontract.TokenStatusReported,
		ProducerEpoch:  "ep-p1",
		ProducerSeq:    seq,
		Calls:          1,
		Input:          in,
		Output:         out,
		CacheRead:      cr,
		CacheWrite:     cw,
	}
}

func findBudgetEntryByName(entries []UsageBudgetEntry, name string) *UsageBudgetEntry {
	for i := range entries {
		if entries[i].LimitName == name {
			return &entries[i]
		}
	}
	return nil
}

// TestOperationalQuotas_WorkedP1BindingGate_PricingOff exercises the full P1
// binding gate with tokenomics.pricing OFF:
// 100 input, 20 output, 800 cache_read, 80 cache_write -> 340,000 quota_millis
// (340 units) through ingest -> evaluator -> GET /api/v1/me/usage/budgets and
// explain_limit=llm_units_per_user_week.
func TestOperationalQuotas_WorkedP1BindingGate_PricingOff(t *testing.T) {
	ctx := context.Background()
	srv, st := testServer(t)

	// Tuesday 2026-12-29 18:00 UTC (42h into Monday-UTC week = 25% elapsed).
	fixedNow := time.Date(2026, 12, 29, 18, 0, 0, 0, time.UTC)
	pinOperationalQuotaDBNow(t, srv, func() time.Time { return fixedNow })
	setOperationalQuotaExperimentsForTest(t, srv, true, true, false, true)
	srv.TokenBudgetEvaluator().nowFn = func() time.Time { return fixedNow }

	user := &store.User{
		ID:          uuid.New().String(),
		Email:       "sam-quota-p1@example.com",
		DisplayName: "Sam",
		Role:        store.UserRoleMember,
		Status:      "active",
	}
	require.NoError(t, st.CreateUser(ctx, user))

	project := &store.Project{
		ID:   uuid.New().String(),
		Name: "Atlas",
		Slug: "atlas-" + uuid.New().String()[:8],
	}
	require.NoError(t, st.CreateProject(ctx, project))

	agent := &store.Agent{
		ID:            uuid.New().String(),
		Slug:          "atlas-agent",
		Name:          "Atlas Agent",
		ProjectID:     project.ID,
		OwnerID:       user.ID,
		CreatedBy:     user.ID,
		HarnessConfig: "claude",
	}
	require.NoError(t, st.CreateAgent(ctx, agent))
	ensureOperationalQuotaRunAttribution(t, st, project.ID, agent.ID, "run-worked-1", user.ID, fixedNow)

	// Configure llm_units_per_user_week = 1,000 units (1,000,000 quota_millis).
	def, err := st.GetLimitDefinitionByName(ctx, store.LimitLLMUnitsPerUserWeek)
	require.NoError(t, err)
	pauseAction := store.TokenActionPauseNew
	_, err = st.CreateEntitlementBinding(ctx, &store.EntitlementBinding{
		ID:                uuid.New().String(),
		LimitDefinitionID: def.ID,
		SubjectType:       store.EntitlementSubjectUser,
		SubjectID:         user.ID,
		ScopeType:         store.QuotaScopeSystem,
		Value:             1_000_000,
		TokenAction:       &pauseAction,
		CreatedAt:         fixedNow,
		UpdatedAt:         fixedNow,
	})
	require.NoError(t, err)

	// Ingest worked example: (100, 20, 800, 80) -> (100 + 100 + 40 + 100) = 340 units = 340,000 quota_millis.
	workedEv := makeOperationalQuotaUsageEvent(
		"ev-worked-1", 1, fixedNow.Add(-5*time.Minute),
		project.ID, agent.ID, "run-worked-1", user.ID,
		int64PtrQuotaTest(100), int64PtrQuotaTest(20), int64PtrQuotaTest(800), int64PtrQuotaTest(80),
	)
	inRes, err := st.IngestUsageBatch(ctx, &store.UsageIngestBatchInput{
		AgentID:                  agent.ID,
		OperationalQuotasEnabled: true,
		Events:                   []*store.UsageEvent{workedEv},
	})
	require.NoError(t, err)
	require.Len(t, inRes.InsertedEvents, 1)

	// Duplicate delivery of the exact same event_id must not double-charge.
	dupEv := *workedEv
	dupRes, err := st.IngestUsageBatch(ctx, &store.UsageIngestBatchInput{
		AgentID:                  agent.ID,
		OperationalQuotasEnabled: true,
		Events:                   []*store.UsageEvent{&dupEv},
	})
	require.NoError(t, err)
	assert.Empty(t, dupRes.InsertedEvents)

	srv.TokenBudgetEvaluator().EvaluateIngestedEventsWithNotice(ctx, inRes.InsertedEvents)

	// Base personal read (without explain_limit): includes weighted fields, omits contributions.
	rec := doUserJSONRequest(t, srv, http.MethodGet, "/api/v1/me/usage/budgets", user, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var baseResp UsageBudgetsResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &baseResp))

	entry := findBudgetEntryByName(baseResp.Budgets, store.LimitLLMUnitsPerUserWeek)
	require.NotNil(t, entry, "expected llm_units_per_user_week row in /api/v1/me/usage/budgets")
	assert.Equal(t, store.LimitUnitQuotaMillis, entry.Unit)
	assert.Equal(t, int64(340_000), entry.Consumed)
	require.NotNil(t, entry.ConsumedExact)
	assert.Equal(t, "340000", *entry.ConsumedExact)
	require.NotNil(t, entry.Cap)
	assert.Equal(t, int64(1_000_000), *entry.Cap)
	require.NotNil(t, entry.CapExact)
	assert.Equal(t, "1000000", *entry.CapExact)
	assert.NotNil(t, entry.LastReceiptAt)
	assert.Equal(t, "complete", entry.Coverage, "pricing-off must not degrade weighted coverage")
	assert.False(t, entry.Saturated)
	assert.Equal(t, store.UsageBudgetStateOK, entry.State)
	assert.Empty(t, entry.Contributions, "base list omits contributions until explain_limit is requested")

	// Week bounds: Monday 2026-12-28 00:00 UTC -> Monday 2027-01-04 00:00 UTC.
	assert.Equal(t, time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC), entry.WindowStartUTC)
	assert.Equal(t, time.Date(2027, 1, 4, 0, 0, 0, 0, time.UTC), entry.WindowEndUTC)

	// Explain read: populates per-revision contributions for llm_units_per_user_week.
	recExp := doUserJSONRequest(t, srv, http.MethodGet, "/api/v1/me/usage/budgets?explain_limit=llm_units_per_user_week", user, nil, nil)
	require.Equal(t, http.StatusOK, recExp.Code, recExp.Body.String())

	var expResp UsageBudgetsResponse
	require.NoError(t, json.Unmarshal(recExp.Body.Bytes(), &expResp))
	expEntry := findBudgetEntryByName(expResp.Budgets, store.LimitLLMUnitsPerUserWeek)
	require.NotNil(t, expEntry)
	require.Len(t, expEntry.Contributions, 1)
	c := expEntry.Contributions[0]
	assert.Equal(t, int64(1), c.Revision)
	assert.Equal(t, "1.000", c.Weights.Input)
	assert.Equal(t, "5.000", c.Weights.Output)
	assert.Equal(t, "0.050", c.Weights.CacheRead)
	assert.Equal(t, "1.250", c.Weights.CacheWrite)
	require.NotNil(t, c.Raw.Input)
	assert.Equal(t, int64(100), *c.Raw.Input)
	require.NotNil(t, c.Raw.Output)
	assert.Equal(t, int64(20), *c.Raw.Output)
	require.NotNil(t, c.Raw.CacheRead)
	assert.Equal(t, int64(800), *c.Raw.CacheRead)
	require.NotNil(t, c.Raw.CacheWrite)
	assert.Equal(t, int64(80), *c.Raw.CacheWrite)
	assert.Equal(t, int64(100_000), c.WeightedMillis.Input)
	assert.Equal(t, int64(100_000), c.WeightedMillis.Output)
	assert.Equal(t, int64(40_000), c.WeightedMillis.CacheRead)
	assert.Equal(t, int64(100_000), c.WeightedMillis.CacheWrite)
	assert.Equal(t, int64(340_000), c.SubtotalMillis)
}

// TestOperationalQuotas_ThresholdsDedupeAdmissionRolloverAndDelayedEvent covers:
// - 50% / 80% / 100% crossings with deduplication & pacing notification text
// - pause_new admission refusal (429 budget_exhausted) with pricing OFF
// - delayed event for closed week (revises history without closed-week action)
// - Monday 00:00 UTC rollover (fresh week allows admission again)
func TestOperationalQuotas_ThresholdsDedupeAdmissionRolloverAndDelayedEvent(t *testing.T) {
	ctx := context.Background()
	srv, st := testServer(t)

	// Tuesday 2026-12-29 18:00 UTC (25% of week elapsed).
	currentNow := time.Date(2026, 12, 29, 18, 0, 0, 0, time.UTC)
	pinOperationalQuotaDBNow(t, srv, func() time.Time { return currentNow })
	setOperationalQuotaExperimentsForTest(t, srv, true, true, false, true)
	eval := srv.TokenBudgetEvaluator()
	eval.nowFn = func() time.Time { return currentNow }

	var mu sync.Mutex
	var crossings []BudgetThresholdCrossing
	eval.SetThresholdHook(func(_ context.Context, c BudgetThresholdCrossing) {
		mu.Lock()
		defer mu.Unlock()
		crossings = append(crossings, c)
	})

	user := &store.User{
		ID:          uuid.New().String(),
		Email:       "sam-thresh@example.com",
		DisplayName: "Sam",
		Role:        store.UserRoleMember,
		Status:      "active",
	}
	require.NoError(t, st.CreateUser(ctx, user))

	project := &store.Project{
		ID:   uuid.New().String(),
		Name: "Atlas",
		Slug: "atlas-th-" + uuid.New().String()[:8],
	}
	require.NoError(t, st.CreateProject(ctx, project))

	agent := &store.Agent{
		ID:            uuid.New().String(),
		Slug:          "atlas-th-agent",
		Name:          "Atlas Th Agent",
		ProjectID:     project.ID,
		OwnerID:       user.ID,
		CreatedBy:     user.ID,
		HarnessConfig: "claude",
	}
	require.NoError(t, st.CreateAgent(ctx, agent))
	ensureOperationalQuotaRunAttribution(t, st, project.ID, agent.ID, "run-th", user.ID, currentNow)

	// Cap = 100 units (100,000 quota_millis), action = pause_new.
	def, err := st.GetLimitDefinitionByName(ctx, store.LimitLLMUnitsPerUserWeek)
	require.NoError(t, err)
	pauseAction := store.TokenActionPauseNew
	_, err = st.CreateEntitlementBinding(ctx, &store.EntitlementBinding{
		ID:                uuid.New().String(),
		LimitDefinitionID: def.ID,
		SubjectType:       store.EntitlementSubjectUser,
		SubjectID:         user.ID,
		ScopeType:         store.QuotaScopeSystem,
		Value:             100_000,
		TokenAction:       &pauseAction,
		CreatedAt:         currentNow,
		UpdatedAt:         currentNow,
	})
	require.NoError(t, err)

	var seq int64
	ingestInput := func(evID string, ts time.Time, inputTokens int64) {
		seq++
		res, iErr := st.IngestUsageBatch(ctx, &store.UsageIngestBatchInput{
			AgentID:                  agent.ID,
			OperationalQuotasEnabled: true,
			Events: []*store.UsageEvent{
				makeOperationalQuotaUsageEvent(
					evID, seq, ts,
					project.ID, agent.ID, "run-th", user.ID,
					int64PtrQuotaTest(inputTokens), int64PtrQuotaTest(0), int64PtrQuotaTest(0), int64PtrQuotaTest(0),
				),
			},
		})
		require.NoError(t, iErr)
		require.Len(t, res.InsertedEvents, 1)
		eval.EvaluateIngestedEventsWithNotice(ctx, res.InsertedEvents)
	}

	// 1. Cross 50% (50 input = 50,000 millis = 50 units).
	ingestInput("ev-50", currentNow, 50)
	mu.Lock()
	require.Len(t, crossings, 1)
	assert.Equal(t, store.UsageBudgetThresholdBit50, crossings[0].CrossedBits)
	msg50 := formatBudgetThresholdNotificationMessageAt(crossings[0], 50, currentNow, nil, nil)
	mu.Unlock()
	assert.Contains(t, msg50, "50% used")
	assert.Contains(t, msg50, "25% of week elapsed")
	assert.Contains(t, msg50, "50 left")
	assert.NotContains(t, strings.ToLower(msg50), "tokens")

	// Small event staying between 50% and 80% must NOT re-fire 50%.
	ingestInput("ev-60", currentNow, 10)
	mu.Lock()
	assert.Len(t, crossings, 1, "50% crossing must be deduplicated")
	mu.Unlock()

	// 2. Cross 80% (total 85 units).
	ingestInput("ev-85", currentNow, 25)
	mu.Lock()
	require.Len(t, crossings, 2)
	assert.Equal(t, store.UsageBudgetThresholdBit80, crossings[1].CrossedBits)
	msg80 := formatBudgetThresholdNotificationMessageAt(crossings[1], 80, currentNow, nil, nil)
	mu.Unlock()
	assert.Contains(t, msg80, "85% used")
	assert.Contains(t, msg80, "15 left")

	// Admission is still allowed at 85%.
	admErr := srv.checkTokenBudgetAdmission(ctx, agent, project)
	assert.Nil(t, admErr)

	// 3. Cross 100% (total 105 units).
	ingestInput("ev-105", currentNow, 20)
	mu.Lock()
	require.Len(t, crossings, 3)
	assert.Equal(t, store.UsageBudgetThresholdBit100, crossings[2].CrossedBits)
	msg100 := formatBudgetThresholdNotificationMessageAt(crossings[2], 100, currentNow, nil, nil)
	mu.Unlock()
	assert.Contains(t, msg100, "Operational quota exhausted (100%)")
	assert.Contains(t, msg100, "action: pause_new")
	assert.NotContains(t, strings.ToLower(msg100), "tokens")

	// 4. Admission is now refused with 429 budget_exhausted, unit = quota_millis, pricing OFF.
	admErr = srv.checkTokenBudgetAdmission(ctx, agent, project)
	require.Error(t, admErr)
	var tbae *TokenBudgetAdmissionError
	require.True(t, errors.As(admErr, &tbae), "expected *TokenBudgetAdmissionError, got %T: %v", admErr, admErr)
	assert.Equal(t, http.StatusTooManyRequests, tbae.HTTPStatus)
	assert.Equal(t, api.LaunchCodeBudgetExhausted, tbae.Code)
	assert.Equal(t, store.LimitUnitQuotaMillis, tbae.Details["unit"])
	assert.Equal(t, store.LimitLLMUnitsPerUserWeek, tbae.Details["limit"])
	assert.Contains(t, tbae.Message, "units")
	assert.NotContains(t, strings.ToLower(tbae.Message), "tokens")

	// 5. Delayed event for a CLOSED previous week revises quota_usage_daily
	// history without triggering any closed-week crossing or action.
	closedWeekTS := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC) // previous week
	ingestInput("ev-closed-week", closedWeekTS, 200)
	mu.Lock()
	assert.Len(t, crossings, 3, "delayed event for closed week must not trigger closed-week crossings")
	mu.Unlock()
	prevStart, prevEnd := store.UTCWeekWindow(closedWeekTS)
	prevSum, err := st.SumQuotaUsageWindow(ctx, store.UsageScopeKindUser, user.ID, "", prevStart, prevEnd)
	require.NoError(t, err)
	assert.Equal(t, int64(200_000), prevSum.TotalWeightedMillis, "closed week history must still be revised")

	// 6. Rollover to Monday 2027-01-04 00:00:00 UTC starts a fresh week: admission succeeds!
	currentNow = time.Date(2027, 1, 4, 0, 0, 0, 0, time.UTC)
	admErr = srv.checkTokenBudgetAdmission(ctx, agent, project)
	assert.Nil(t, admErr, "Monday 00:00 UTC rollover must open a fresh weekly quota window")
}

// TestOperationalQuotas_WeightScheduleEditsPartialAndPermissions tests:
// - GET/PUT /api/v1/admin/quota-weights (admin allowed, non-admin 403, mixed-revision contributions)
// - partial measurements (null unknown bucket vs 0 known bucket)
// - explain_limit validation (400 malformed/duplicate, unmatched no leak)
// - project-bound UAT ceiling on /api/v1/me/usage/budgets
// - JS safe-integer cap validation (400)
// - default-off hiding & 404
func TestOperationalQuotas_WeightScheduleEditsPartialAndPermissions(t *testing.T) {
	ctx := context.Background()
	srv, st := testServer(t)

	fixedNow := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	pinOperationalQuotaDBNow(t, srv, func() time.Time { return fixedNow })
	setOperationalQuotaExperimentsForTest(t, srv, true, true, false, true)
	srv.TokenBudgetEvaluator().nowFn = func() time.Time { return fixedNow }

	admin := &store.User{
		ID:          uuid.New().String(),
		Email:       "admin-qw@example.com",
		DisplayName: "Admin",
		Role:        store.UserRoleAdmin,
		Status:      "active",
	}
	require.NoError(t, st.CreateUser(ctx, admin))
	bindSystemRoleForUsageReadTest(t, st, admin.ID, store.SystemRoleHubAdmin)

	member := &store.User{
		ID:          uuid.New().String(),
		Email:       "member-qw@example.com",
		DisplayName: "Member",
		Role:        store.UserRoleMember,
		Status:      "active",
	}
	require.NoError(t, st.CreateUser(ctx, member))

	// Non-admin receives 403 on GET and PUT /api/v1/admin/quota-weights.
	rec := doUserJSONRequest(t, srv, http.MethodGet, "/api/v1/admin/quota-weights", member, nil, nil)
	assert.Equal(t, http.StatusForbidden, rec.Code)
	rec = doUserJSONRequest(t, srv, http.MethodPut, "/api/v1/admin/quota-weights", member, map[string]any{
		"input": "1.000", "output": "5.000", "cache_read": "0.050", "cache_write": "1.250",
	}, map[string]string{"If-Match": `"1"`})
	assert.Equal(t, http.StatusForbidden, rec.Code)

	// Admin GET returns rev 1 and strong ETag "1".
	rec = doUserJSONRequest(t, srv, http.MethodGet, "/api/v1/admin/quota-weights", admin, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, `"1"`, rec.Header().Get("ETag"))

	// Ingest event 1 under rev 1 (with missing cache_write -> partial coverage, known 0 cache_read).
	project := &store.Project{
		ID:   uuid.New().String(),
		Name: "Proj",
		Slug: "proj-qw-" + uuid.New().String()[:8],
	}
	require.NoError(t, st.CreateProject(ctx, project))
	agent := &store.Agent{
		ID:        uuid.New().String(),
		Slug:      "qw-agent",
		Name:      "QW Agent",
		ProjectID: project.ID,
		OwnerID:   member.ID,
		CreatedBy: member.ID,
	}
	require.NoError(t, st.CreateAgent(ctx, agent))
	ensureOperationalQuotaRunAttribution(t, st, project.ID, agent.ID, "run-1", member.ID, fixedNow)

	_, err := st.IngestUsageBatch(ctx, &store.UsageIngestBatchInput{
		AgentID:                  agent.ID,
		OperationalQuotasEnabled: true,
		Events: []*store.UsageEvent{
			makeOperationalQuotaUsageEvent(
				"ev-rev1", 1, fixedNow,
				project.ID, agent.ID, "run-1", member.ID,
				int64PtrQuotaTest(10), int64PtrQuotaTest(2), int64PtrQuotaTest(0), nil,
			),
		},
	})
	require.NoError(t, err)

	// Admin updates weights to rev 2 via PUT with If-Match: "1".
	rec = doUserJSONRequest(t, srv, http.MethodPut, "/api/v1/admin/quota-weights", admin, map[string]any{
		"input": "2.000", "output": "10.000", "cache_read": "0.100", "cache_write": "2.500",
	}, map[string]string{"If-Match": `"1"`})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, `"2"`, rec.Header().Get("ETag"))

	// Ingest event 2 under rev 2 (all 4 buckets known).
	_, err = st.IngestUsageBatch(ctx, &store.UsageIngestBatchInput{
		AgentID:                  agent.ID,
		OperationalQuotasEnabled: true,
		Events: []*store.UsageEvent{
			makeOperationalQuotaUsageEvent(
				"ev-rev2", 2, fixedNow.Add(time.Minute),
				project.ID, agent.ID, "run-1", member.ID,
				int64PtrQuotaTest(10), int64PtrQuotaTest(2), int64PtrQuotaTest(100), int64PtrQuotaTest(4),
			),
		},
	})
	require.NoError(t, err)

	// Explain read returns BOTH revisions in contributions, with rev 1 raw.cache_write == null and rev 1 raw.cache_read == 0!
	// Note: no entitlement binding exists yet (unlimited, no persisted state row ID), verifying explain works without state ID!
	rec = doUserJSONRequest(t, srv, http.MethodGet, "/api/v1/me/usage/budgets?explain_limit=llm_units_per_user_week", member, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var expResp UsageBudgetsResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &expResp))
	entry := findBudgetEntryByName(expResp.Budgets, store.LimitLLMUnitsPerUserWeek)
	require.NotNil(t, entry)
	assert.Empty(t, entry.ID, "row has no persisted state ID yet")
	assert.Equal(t, "partial", entry.Coverage)
	// Rev 1: 10*1000 + 2*5000 = 20,000. Rev 2: 10*2000 + 2*10000 + 100*100 + 4*2500 = 60,000. Total = 80,000.
	assert.Equal(t, int64(80_000), entry.Consumed)
	require.Len(t, entry.Contributions, 2)
	assert.Equal(t, int64(1), entry.Contributions[0].Revision)
	assert.Equal(t, int64(20_000), entry.Contributions[0].SubtotalMillis)
	require.NotNil(t, entry.Contributions[0].Raw.CacheRead)
	assert.Equal(t, int64(0), *entry.Contributions[0].Raw.CacheRead)
	assert.Nil(t, entry.Contributions[0].Raw.CacheWrite)
	assert.Equal(t, int64(2), entry.Contributions[1].Revision)
	assert.Equal(t, int64(60_000), entry.Contributions[1].SubtotalMillis)
	require.NotNil(t, entry.Contributions[1].Raw.CacheWrite)
	assert.Equal(t, int64(4), *entry.Contributions[1].Raw.CacheWrite)

	// Malformed and duplicate explain_limit selectors return 400.
	for _, badQuery := range []string{
		"?explain_limit=",
		"?explain_limit=BAD-NAME!",
		"?explain_limit=llm_units_per_user_week&explain_limit=llm_units_per_user_week",
		"?explain_project_id=" + project.ID,
		"?explain_limit=llm_units_per_user_week&explain_project_id=a&explain_project_id=b",
	} {
		rec = doUserJSONRequest(t, srv, http.MethodGet, "/api/v1/me/usage/budgets"+badQuery, member, nil, nil)
		assert.Equal(t, http.StatusBadRequest, rec.Code, "query=%s", badQuery)
	}

	// Unmatched explain_limit returns 200 with no contributions populated.
	rec = doUserJSONRequest(t, srv, http.MethodGet, "/api/v1/me/usage/budgets?explain_limit=nonexistent_limit_name", member, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var unmatchedResp UsageBudgetsResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &unmatchedResp))
	for _, b := range unmatchedResp.Budgets {
		assert.Empty(t, b.Contributions)
	}

	// Unsafe JS integer cap write on llm_units_per_user_week is rejected with 400.
	def, err := st.GetLimitDefinitionByName(ctx, store.LimitLLMUnitsPerUserWeek)
	require.NoError(t, err)
	rec = doUserJSONRequest(t, srv, http.MethodPost, "/api/v1/admin/limits/"+def.ID+"/entitlements", admin, map[string]any{
		"subjectType": store.EntitlementSubjectUser,
		"subjectId":   member.ID,
		"scopeType":   store.QuotaScopeSystem,
		"value":       usagequota.MaxJSSafeInteger + 1,
	}, nil)
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	// Default-off check: disabling tokenomics.operational_quotas hides llm_units_per_user_week
	// and disables /api/v1/admin/quota-weights (404), while raw token budgets stay intact.
	setOperationalQuotaExperimentsForTest(t, srv, true, true, false, false)

	rec = doUserJSONRequest(t, srv, http.MethodGet, "/api/v1/admin/quota-weights", admin, nil, nil)
	assert.Equal(t, http.StatusNotFound, rec.Code)

	rec = doUserJSONRequest(t, srv, http.MethodGet, "/api/v1/admin/limits", admin, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var listResp listLimitDefinitionsResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &listResp))
	for _, d := range listResp.Items {
		assert.NotEqual(t, store.LimitResourceTypeLLMUnits, d.ResourceType)
	}

	rec = doUserJSONRequest(t, srv, http.MethodGet, "/api/v1/me/usage/budgets", member, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var offResp UsageBudgetsResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &offResp))
	assert.Nil(t, findBudgetEntryByName(offResp.Budgets, store.LimitLLMUnitsPerUserWeek))
	assert.NotNil(t, findBudgetEntryByName(offResp.Budgets, store.LimitLLMTokensPerUserDay), "raw token budgets remain active when operational_quotas is off")
}
