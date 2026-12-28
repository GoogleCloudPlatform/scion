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
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	hubpricing "github.com/GoogleCloudPlatform/scion/pkg/hub/pricing"
	"github.com/GoogleCloudPlatform/scion/pkg/pricing"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
)

func setCostBudgetExperimentsForTest(t *testing.T, srv *Server, ledgerOn, budgetsOn, pricingOn bool) {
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

func TestUSDBudgets_SpecTableAndSeedingParity(t *testing.T) {
	ctx := context.Background()
	srv, st := testServer(t)

	// With token_budgets ON and pricing OFF: only the 8 llm_tokens defs are seeded.
	setCostBudgetExperimentsForTest(t, srv, true, true, false)

	defsOff, err := st.ListLimitDefinitions(ctx)
	require.NoError(t, err)
	seededOff := make(map[string]*store.LimitDefinition)
	for _, d := range defsOff {
		if store.IsUsageBudgetResourceType(d.ResourceType) {
			seededOff[d.Name] = d
		}
	}
	require.Len(t, seededOff, 8)
	for _, spec := range store.UsageBudgetLimitSpecsByResourceType(store.LimitResourceTypeLLMTokens) {
		d, ok := seededOff[spec.Name]
		require.True(t, ok, "expected token spec %q to be seeded", spec.Name)
		assert.Equal(t, spec.ResourceType, d.ResourceType)
		assert.Equal(t, spec.Unit, d.Unit)
	}

	// Enable tokenomics.pricing and reconcile: all 16 specs (8 token + 8 cost) are seeded.
	setCostBudgetExperimentsForTest(t, srv, true, true, true)

	defsOn, err := st.ListLimitDefinitions(ctx)
	require.NoError(t, err)
	seededOn := make(map[string]*store.LimitDefinition)
	for _, d := range defsOn {
		if store.IsUsageBudgetResourceType(d.ResourceType) {
			seededOn[d.Name] = d
		}
	}

	var wantSpecs []store.UsageBudgetLimitSpec
	for _, spec := range store.AllUsageBudgetLimitSpecs() {
		if !spec.RequiresOperationalQuotas {
			wantSpecs = append(wantSpecs, spec)
		}
	}
	require.Len(t, seededOn, len(wantSpecs), "every non-operational-quota usage budget limit must be seeded when pricing is on and operational_quotas is off")
	for _, spec := range wantSpecs {
		d, ok := seededOn[spec.Name]
		require.True(t, ok, "spec table entry %q was not seeded", spec.Name)
		assert.Equal(t, spec.ResourceType, d.ResourceType)
		assert.Equal(t, spec.Unit, d.Unit)
	}
	for name := range seededOn {
		spec, ok := store.UsageBudgetLimitSpecByName(name)
		require.True(t, ok, "seeded usage budget limit %q is missing from spec table", name)
		assert.False(t, spec.RequiresOperationalQuotas, "operational quota limit %q must not be seeded while tokenomics.operational_quotas is off", name)
	}

	// Disabling pricing hides llm_cost from GET /api/v1/admin/limits.
	setCostBudgetExperimentsForTest(t, srv, true, true, false)
	admin := &store.User{
		ID:          uuid.New().String(),
		Email:       "admin-seed-parity@example.com",
		DisplayName: "Admin",
		Role:        store.UserRoleAdmin,
		Status:      "active",
	}
	require.NoError(t, st.CreateUser(ctx, admin))
	bindSystemRoleForUsageReadTest(t, st, admin.ID, store.SystemRoleHubAdmin)
	rec := doUserJSONRequest(t, srv, http.MethodGet, "/api/v1/admin/limits", admin, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var listResp listLimitDefinitionsResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &listResp))
	for _, d := range listResp.Items {
		assert.NotEqual(t, store.LimitResourceTypeLLMCost, d.ResourceType, "llm_cost limits must be hidden when tokenomics.pricing is off")
	}
}

// usdBudgetTestWindow holds UTC day and month boundaries plus an in-window
// event timestamp derived from a single base instant.
//
// Invariants for every base instant (including 00:00:00Z on the 1st of a month
// and 23:59:59Z on the last day of a month):
//   - monthStart <= dayStart <= eventTS <= now < dayEnd <= monthEnd
//   - eventTS is anchored at dayStart (00:00:00Z of base's UTC day), so seeded
//     events never spill into the prior UTC day or month even when now is
//     00:00:00Z, and never lie after now.
//
// Tests that hit HTTP handlers reading store.DBNow (for example
// GET /api/v1/projects/{id}/usage/budgets) should also pin DBNow to w.now via
// pinUSDBudgetDBNow (backed by installStoreFault and
// hubstorefakes.HookStore.OnDBNow) so a run cannot straddle UTC midnight and
// boundary tests can exercise arbitrary fixed instants.
type usdBudgetTestWindow struct {
	now        time.Time
	dayStart   time.Time
	dayEnd     time.Time
	monthStart time.Time
	monthEnd   time.Time
	eventTS    time.Time
}

// newUSDBudgetTestWindow derives a usdBudgetTestWindow from base, defaulting
// to time.Now().UTC() when base is zero.
func newUSDBudgetTestWindow(base time.Time) usdBudgetTestWindow {
	if base.IsZero() {
		base = time.Now().UTC()
	} else {
		base = base.UTC()
	}
	now := base.Truncate(time.Second)
	dayStart, dayEnd := utcDayWindow(now)
	monthStart, monthEnd := utcMonthWindow(now)
	return usdBudgetTestWindow{
		now:        now,
		dayStart:   dayStart,
		dayEnd:     dayEnd,
		monthStart: monthStart,
		monthEnd:   monthEnd,
		eventTS:    dayStart,
	}
}

// pinUSDBudgetDBNow pins srv.store.DBNow to now via installStoreFault and
// hubstorefakes.HookStore.OnDBNow. Call immediately after testServer(t),
// before any setup that may trigger background reads of srv.store.
func pinUSDBudgetDBNow(t *testing.T, srv *Server, now time.Time) {
	t.Helper()
	_, fault := installStoreFault(t, srv, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
		return &hubstorefakes.HookStore{
			Store: inner,
			Fault: f,
			OnDBNow: func(_ context.Context) (time.Time, error) {
				return now, nil
			},
		}
	})
	fault.Arm()
}

func TestUSDBudgets_AllSpecTableEntries_EvalAdmissionBreach(t *testing.T) {
	runUSDBudgetsAllSpecTableEntriesEvalAdmissionBreach(t, time.Time{})
}

func runUSDBudgetsAllSpecTableEntriesEvalAdmissionBreach(t *testing.T, base time.Time) {
	t.Helper()
	ctx := context.Background()
	w := newUSDBudgetTestWindow(base)

	costSpecs := store.UsageBudgetLimitSpecsByResourceType(store.LimitResourceTypeLLMCost)
	require.Len(t, costSpecs, 8)

	for _, spec := range costSpecs {
		t.Run(spec.Name, func(t *testing.T) {
			srv, st := testServer(t)
			setCostBudgetExperimentsForTest(t, srv, true, true, true)
			eval := srv.TokenBudgetEvaluator()
			eval.nowFn = func() time.Time { return w.now }

			user := &store.User{
				ID:          uuid.New().String(),
				Email:       "u-" + spec.Name + "@example.com",
				DisplayName: "User",
				Role:        store.UserRoleMember,
				Status:      "active",
			}
			require.NoError(t, st.CreateUser(ctx, user))

			proj := &store.Project{
				ID:      uuid.New().String(),
				Name:    "proj-" + spec.Name,
				Slug:    "proj-" + uuid.NewString()[:8],
				OwnerID: user.ID,
			}
			require.NoError(t, st.CreateProject(ctx, proj))

			var grpID string
			var chargedGroups []string
			if spec.PooledGroup {
				grp := &store.Group{
					ID:        uuid.New().String(),
					Name:      "grp-" + spec.Name,
					Slug:      "grp-" + uuid.NewString()[:8],
					GroupType: store.GroupTypeExplicit,
				}
				require.NoError(t, st.CreateGroup(ctx, grp))
				require.NoError(t, st.AddGroupMember(ctx, &store.GroupMember{
					GroupID:    grp.ID,
					MemberType: store.GroupMemberTypeUser,
					MemberID:   user.ID,
					Role:       store.GroupMemberRoleMember,
				}))
				grpID = grp.ID
				chargedGroups = []string{grp.ID}
			}

			def, err := st.GetLimitDefinitionByName(ctx, spec.Name)
			require.NoError(t, err)

			// Cap = $1.00 = 1_000_000 usd_micros.
			capMicros := int64(1_000_000)
			action := store.TokenActionPauseNew
			binding := &store.EntitlementBinding{
				LimitDefinitionID: def.ID,
				Value:             capMicros,
				TokenAction:       &action,
			}
			switch spec.ScopeKind {
			case store.UsageScopeKindProject:
				binding.SubjectType = store.EntitlementSubjectSystemDefault
				binding.ScopeType = store.QuotaScopeProject
				binding.ScopeID = proj.ID
			case store.UsageScopeKindUser:
				binding.SubjectType = store.EntitlementSubjectUser
				binding.SubjectID = user.ID
				binding.ScopeType = store.QuotaScopeSystem
			case store.UsageScopeKindUserProject:
				binding.SubjectType = store.EntitlementSubjectUser
				binding.SubjectID = user.ID
				binding.ScopeType = store.QuotaScopeProject
				binding.ScopeID = proj.ID
			case store.UsageScopeKindGroup:
				binding.SubjectType = store.EntitlementSubjectGroup
				binding.SubjectID = grpID
				binding.ScopeType = store.QuotaScopeSystem
			}
			_, err = st.CreateEntitlementBinding(ctx, binding)
			require.NoError(t, err)
			srv.InvalidatePooledGroupCacheAll()

			// Capture threshold crossings via hook.
			var mu sync.Mutex
			var crossings []BudgetThresholdCrossing
			eval.SetThresholdHook(func(_ context.Context, c BudgetThresholdCrossing) {
				mu.Lock()
				crossings = append(crossings, c)
				mu.Unlock()
			})

			runID := "run-" + uuid.NewString()
			agentID := uuid.New().String()
			_, err = st.EnsureRunAttribution(ctx, &store.RunAttribution{
				RunID:         runID,
				ProjectID:     proj.ID,
				AgentID:       agentID,
				BillingUserID: &user.ID,
				Harness:       "claude",
				CreatedAt:     w.eventTS,
			})
			require.NoError(t, err)

			// Ingest $1.25 (1_250_000_000 nanos -> 1_250_000 micros > 1_000_000 cap),
			// with small token count (100 tokens) so tokens != nanos is proven.
			catSrc := string(pricing.CostSourceCatalog)
			nanos := int64(1_250_000_000)
			unpricedFalse := false
			inTok := int64(100)
			res, err := st.IngestUsageBatch(ctx, &store.UsageIngestBatchInput{
				AgentID: agentID,
				Events: []*store.UsageEvent{
					{
						HubID:              "hub-1",
						EventID:            "ev-" + uuid.NewString(),
						RunID:              runID,
						ProjectID:          proj.ID,
						AgentID:            agentID,
						BillingUserID:      &user.ID,
						Harness:            "claude",
						Model:              "claude-sonnet-4-5",
						ModelSource:        "native",
						UsageSource:        store.UsageSourceNative,
						Status:             telemetrycontract.StatusSuccess,
						Calls:              1,
						Input:              &inTok,
						TokenStatus:        telemetrycontract.TokenStatusReported,
						EventTS:            w.eventTS,
						ReceivedAt:         w.eventTS,
						ChargedGroupIDs:    chargedGroups,
						CostSource:         &catSrc,
						CostUSDNanos:       &nanos,
						BudgetChargeNanos:  &nanos,
						CostCountsUnpriced: &unpricedFalse,
					},
				},
			})
			require.NoError(t, err)

			notice := eval.EvaluateIngestedEventsWithNotice(ctx, res.InsertedEvents)
			require.NotNil(t, notice)
			assert.Equal(t, store.UsageBudgetStateExhausted, notice.State)
			assert.Equal(t, spec.Name, notice.LimitName)
			assert.Equal(t, store.LimitUnitUSDMicros, notice.Unit)
			assert.Equal(t, int64(1_250_000), notice.Consumed)

			mu.Lock()
			require.Len(t, crossings, 1)
			c := crossings[0]
			mu.Unlock()
			assert.Equal(t, spec.Name, c.LimitName)
			assert.Equal(t, store.LimitUnitUSDMicros, c.Unit)
			assert.Equal(t, store.UsageBudgetStateExhausted, c.NewState)
			assert.Equal(t, int64(1_250_000), c.Consumed)

			// Verify notification copy and suspend notice copy format USD.
			notifMsg := formatBudgetThresholdNotificationMessage(c, 100, nil, nil)
			assert.Contains(t, notifMsg, "Estimated cost budget exhausted")
			assert.Contains(t, notifMsg, "$1.25/$1.00 est.")

			suspendMsg := formatBudgetSuspendNoticeMessage(c, defaultBudgetSuspendGrace)
			assert.Contains(t, suspendMsg, "Estimated cost budget exhausted")
			assert.Contains(t, suspendMsg, "$1.25/$1.00 est.")
			assert.NotContains(t, suspendMsg, "tokens")

			// Verify admission refuses with 429 budget_exhausted + unit: usd_micros.
			agent := &store.Agent{
				ID:            agentID,
				ProjectID:     proj.ID,
				OwnerID:       user.ID,
				HarnessConfig: "claude",
			}
			admErr := srv.checkTokenBudgetAdmission(ctx, agent, proj)
			var budgetErr *TokenBudgetAdmissionError
			require.ErrorAs(t, admErr, &budgetErr)
			assert.Equal(t, http.StatusTooManyRequests, budgetErr.HTTPStatus)
			assert.Equal(t, api.LaunchCodeBudgetExhausted, budgetErr.Code)
			assert.Equal(t, store.LimitUnitUSDMicros, budgetErr.Details["unit"])
			assert.Equal(t, spec.Name, budgetErr.Details["limit"])
			assert.Equal(t, int64(1_250_000), budgetErr.Details["consumed"])
			assert.Contains(t, budgetErr.Message, "$1.25 of $1.00 est.")
		})
	}
}

func TestUSDBudgets_MixedTokenAndUSDBudgetsOnOneScope(t *testing.T) {
	runUSDBudgetsMixedTokenAndUSDBudgetsOnOneScope(t, time.Time{})
}

func runUSDBudgetsMixedTokenAndUSDBudgetsOnOneScope(t *testing.T, base time.Time) {
	t.Helper()
	ctx := context.Background()
	srv, st := testServer(t)
	w := newUSDBudgetTestWindow(base)
	pinUSDBudgetDBNow(t, srv, w.now)
	setCostBudgetExperimentsForTest(t, srv, true, true, true)
	srv.TokenBudgetEvaluator().nowFn = func() time.Time { return w.now }

	owner := &store.User{
		ID:          uuid.New().String(),
		Email:       "mixed-owner@example.com",
		DisplayName: "Mixed Owner",
		Role:        store.UserRoleAdmin,
		Status:      "active",
	}
	require.NoError(t, st.CreateUser(ctx, owner))
	bindSystemRoleForUsageReadTest(t, st, owner.ID, store.SystemRoleHubAdmin)
	proj := &store.Project{
		ID:      uuid.New().String(),
		Name:    "mixed-proj",
		Slug:    "mixed-proj-" + uuid.NewString()[:8],
		OwnerID: owner.ID,
	}
	require.NoError(t, st.CreateProject(ctx, proj))

	tokDef, err := st.GetLimitDefinitionByName(ctx, store.LimitLLMTokensPerProjectDay)
	require.NoError(t, err)
	costDef, err := st.GetLimitDefinitionByName(ctx, store.LimitLLMCostUSDPerProjectDay)
	require.NoError(t, err)

	// Token cap is huge (1_000_000 tokens); cost cap is $2.00 (2_000_000 micros).
	_, err = st.CreateEntitlementBinding(ctx, &store.EntitlementBinding{
		LimitDefinitionID: tokDef.ID,
		SubjectType:       store.EntitlementSubjectSystemDefault,
		ScopeType:         store.QuotaScopeProject,
		ScopeID:           proj.ID,
		Value:             1_000_000,
	})
	require.NoError(t, err)
	_, err = st.CreateEntitlementBinding(ctx, &store.EntitlementBinding{
		LimitDefinitionID: costDef.ID,
		SubjectType:       store.EntitlementSubjectSystemDefault,
		ScopeType:         store.QuotaScopeProject,
		ScopeID:           proj.ID,
		Value:             2_000_000,
	})
	require.NoError(t, err)

	runID := "run-mixed-" + uuid.NewString()
	agentID := uuid.New().String()
	_, err = st.EnsureRunAttribution(ctx, &store.RunAttribution{
		RunID:         runID,
		ProjectID:     proj.ID,
		AgentID:       agentID,
		BillingUserID: &owner.ID,
		Harness:       "claude",
		CreatedAt:     w.eventTS,
	})
	require.NoError(t, err)

	catSrc := string(pricing.CostSourceCatalog)
	nanos := int64(2_500_000_000) // $2.50 > $2.00 cap
	unpricedFalse := false
	inTok := int64(500) // 500 << 1_000_000 token cap
	res, err := st.IngestUsageBatch(ctx, &store.UsageIngestBatchInput{
		AgentID: agentID,
		Events: []*store.UsageEvent{
			{
				HubID:              "hub-1",
				EventID:            "ev-mixed-1",
				RunID:              runID,
				ProjectID:          proj.ID,
				AgentID:            agentID,
				BillingUserID:      &owner.ID,
				Harness:            "claude",
				Model:              "claude-sonnet-4-5",
				ModelSource:        "native",
				UsageSource:        store.UsageSourceNative,
				Status:             telemetrycontract.StatusSuccess,
				Calls:              1,
				Input:              &inTok,
				TokenStatus:        telemetrycontract.TokenStatusReported,
				EventTS:            w.eventTS,
				ReceivedAt:         w.eventTS,
				CostSource:         &catSrc,
				CostUSDNanos:       &nanos,
				BudgetChargeNanos:  &nanos,
				CostCountsUnpriced: &unpricedFalse,
			},
		},
	})
	require.NoError(t, err)
	srv.TokenBudgetEvaluator().EvaluateIngestedEvents(ctx, res.InsertedEvents)

	rec := doUserJSONRequest(t, srv, http.MethodGet, "/api/v1/projects/"+proj.ID+"/usage/budgets", owner, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var resp UsageBudgetsResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))

	byName := make(map[string]UsageBudgetEntry, len(resp.Budgets))
	for _, b := range resp.Budgets {
		byName[b.LimitName] = b
	}

	tokEntry := byName[store.LimitLLMTokensPerProjectDay]
	assert.Equal(t, store.LimitUnitTokens, tokEntry.Unit)
	assert.Equal(t, int64(500), tokEntry.Consumed)
	assert.Equal(t, store.UsageBudgetStateOK, tokEntry.State)

	costEntry := byName[store.LimitLLMCostUSDPerProjectDay]
	assert.Equal(t, store.LimitUnitUSDMicros, costEntry.Unit)
	assert.Equal(t, int64(2_500_000), costEntry.Consumed)
	assert.Equal(t, store.UsageBudgetStateExhausted, costEntry.State)
	assert.Equal(t, MeasurementStatusMeasured, costEntry.Coverage)
}

func TestUSDBudgets_UnpricedPartialCoverageAndUnmeasuredDeny(t *testing.T) {
	runUSDBudgetsUnpricedPartialCoverageAndUnmeasuredDeny(t, time.Time{})
}

func runUSDBudgetsUnpricedPartialCoverageAndUnmeasuredDeny(t *testing.T, base time.Time) {
	t.Helper()
	ctx := context.Background()
	srv, st := testServer(t)
	w := newUSDBudgetTestWindow(base)
	pinUSDBudgetDBNow(t, srv, w.now)
	setCostBudgetExperimentsForTest(t, srv, true, true, true)
	srv.TokenBudgetEvaluator().nowFn = func() time.Time { return w.now }

	owner := &store.User{
		ID:          uuid.New().String(),
		Email:       "unpriced-owner@example.com",
		DisplayName: "Unpriced Owner",
		Role:        store.UserRoleAdmin,
		Status:      "active",
	}
	require.NoError(t, st.CreateUser(ctx, owner))
	bindSystemRoleForUsageReadTest(t, st, owner.ID, store.SystemRoleHubAdmin)
	proj := &store.Project{
		ID:          uuid.New().String(),
		Name:        "unpriced-proj",
		Slug:        "unpriced-proj-" + uuid.NewString()[:8],
		OwnerID:     owner.ID,
		Annotations: map[string]string{},
	}
	require.NoError(t, st.CreateProject(ctx, proj))

	costDef, err := st.GetLimitDefinitionByName(ctx, store.LimitLLMCostUSDPerProjectDay)
	require.NoError(t, err)

	// Tiny hard cap = 1 micro-USD ($0.000001). Unpriced events must NEVER trip it.
	actionPause := store.TokenActionPauseNew
	binding, err := st.CreateEntitlementBinding(ctx, &store.EntitlementBinding{
		LimitDefinitionID: costDef.ID,
		SubjectType:       store.EntitlementSubjectSystemDefault,
		ScopeType:         store.QuotaScopeProject,
		ScopeID:           proj.ID,
		Value:             1,
		TokenAction:       &actionPause,
	})
	require.NoError(t, err)

	runID := "run-unpriced-" + uuid.NewString()
	agentID := uuid.New().String()
	_, err = st.EnsureRunAttribution(ctx, &store.RunAttribution{
		RunID:         runID,
		ProjectID:     proj.ID,
		AgentID:       agentID,
		BillingUserID: &owner.ID,
		Harness:       "claude",
		CreatedAt:     w.eventTS,
	})
	require.NoError(t, err)

	// Seed a measured harness config so harness coverage is "measured" and
	// admission exercises the USD-budget D-unpriced deny path (not unmeasured harness).
	require.NoError(t, st.CreateHarnessConfig(ctx, &store.HarnessConfig{
		ID:      uuid.NewString(),
		Name:    "claude",
		Slug:    "claude",
		Harness: "claude",
		Scope:   store.HarnessConfigScopeProject,
		ScopeID: proj.ID,
		Status:  store.HarnessConfigStatusActive,
		Config: &store.HarnessConfigData{
			Harness: "claude",
			Usage: &api.HarnessUsageCapabilities{
				Live: api.HarnessUsageLiveCapabilities{
					Source:     api.UsageLiveSourceNative,
					TokenTypes: []string{"input", "output", "cache_read", "cache_write"},
				},
			},
		},
	}))

	// Measured harness agent.
	agent := &store.Agent{
		ID:            agentID,
		ProjectID:     proj.ID,
		OwnerID:       owner.ID,
		HarnessConfig: "claude",
	}

	// 1. Ingest an UNMETERED event first (nil BudgetChargeNanos / CostCountsUnpriced,
	//    as for pre-migration rows or events ingested before pricing was enabled).
	//    It must surface partial coverage (unmetered_events=1) on reads, yet NOT
	//    trigger deny under usage.unmeasured_policy = deny.
	unmeteredIn := int64(200)
	unmeteredRes, err := st.IngestUsageBatch(ctx, &store.UsageIngestBatchInput{
		AgentID: agentID,
		Events: []*store.UsageEvent{
			{
				HubID:         "hub-1",
				EventID:       "ev-unmetered-only",
				RunID:         runID,
				ProjectID:     proj.ID,
				AgentID:       agentID,
				BillingUserID: &owner.ID,
				Harness:       "claude",
				Model:         "claude-sonnet-4-5",
				ModelSource:   "native",
				UsageSource:   store.UsageSourceNative,
				Status:        telemetrycontract.StatusSuccess,
				Calls:         1,
				Input:         &unmeteredIn,
				TokenStatus:   telemetrycontract.TokenStatusReported,
				EventTS:       w.eventTS,
				ReceivedAt:    w.eventTS,
			},
		},
	})
	require.NoError(t, err)
	srv.TokenBudgetEvaluator().EvaluateIngestedEvents(ctx, unmeteredRes.InsertedEvents)

	proj.Annotations[projectSettingUsageUnmeasuredPolicy] = UsageUnmeasuredPolicyDeny
	require.NoError(t, st.UpdateProject(ctx, proj))

	// Unmetered-only window: read API shows partial coverage with unmetered_events=1,
	// and admission ALLOWS launches even under usage.unmeasured_policy = deny.
	unmeteredRec := doUserJSONRequest(t, srv, http.MethodGet, "/api/v1/projects/"+proj.ID+"/usage/budgets", owner, nil, nil)
	require.Equal(t, http.StatusOK, unmeteredRec.Code)
	var unmeteredResp UsageBudgetsResponse
	require.NoError(t, json.Unmarshal(unmeteredRec.Body.Bytes(), &unmeteredResp))
	var unmeteredCostEntry *UsageBudgetEntry
	for i := range unmeteredResp.Budgets {
		if unmeteredResp.Budgets[i].LimitName == store.LimitLLMCostUSDPerProjectDay {
			unmeteredCostEntry = &unmeteredResp.Budgets[i]
			break
		}
	}
	require.NotNil(t, unmeteredCostEntry)
	assert.Equal(t, MeasurementStatusPartial, unmeteredCostEntry.Coverage)
	assert.Equal(t, int64(1), unmeteredCostEntry.UnmeteredEvents)
	assert.Equal(t, int64(0), unmeteredCostEntry.UnpricedEvents)
	require.NoError(t, srv.checkTokenBudgetAdmission(ctx, agent, proj), "unmetered-only usage must not trigger deny")

	// Reset to allow before ingesting the unpriced metered event.
	delete(proj.Annotations, projectSettingUsageUnmeasuredPolicy)
	require.NoError(t, st.UpdateProject(ctx, proj))

	unpricedSrc := string(pricing.CostSourceUnpriced)
	reason := "model_not_found"
	zeroNanos := int64(0)
	unpricedTrue := true
	inTok, outTok := int64(1000), int64(500)
	res, err := st.IngestUsageBatch(ctx, &store.UsageIngestBatchInput{
		AgentID: agentID,
		Events: []*store.UsageEvent{
			{
				HubID:              "hub-1",
				EventID:            "ev-unpriced-only",
				RunID:              runID,
				ProjectID:          proj.ID,
				AgentID:            agentID,
				BillingUserID:      &owner.ID,
				Harness:            "claude",
				Model:              "unpriced-model-xyz",
				ModelSource:        "native",
				UsageSource:        store.UsageSourceNative,
				Status:             telemetrycontract.StatusSuccess,
				Calls:              1,
				Input:              &inTok,
				Output:             &outTok,
				TokenStatus:        telemetrycontract.TokenStatusReported,
				EventTS:            w.now,
				ReceivedAt:         w.now,
				CostSource:         &unpricedSrc,
				CostUnpricedReason: &reason,
				BudgetChargeNanos:  &zeroNanos,
				CostCountsUnpriced: &unpricedTrue,
			},
		},
	})
	require.NoError(t, err)
	srv.TokenBudgetEvaluator().EvaluateIngestedEvents(ctx, res.InsertedEvents)

	// Budget read API reports consumed=0, state=ok (NOT exhausted), coverage=partial with unpriced counts.
	rec := doUserJSONRequest(t, srv, http.MethodGet, "/api/v1/projects/"+proj.ID+"/usage/budgets", owner, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var resp UsageBudgetsResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	var costEntry *UsageBudgetEntry
	for i := range resp.Budgets {
		if resp.Budgets[i].LimitName == store.LimitLLMCostUSDPerProjectDay {
			costEntry = &resp.Budgets[i]
			break
		}
	}
	require.NotNil(t, costEntry)
	assert.Equal(t, store.LimitUnitUSDMicros, costEntry.Unit)
	assert.Equal(t, int64(0), costEntry.Consumed)
	assert.Equal(t, store.UsageBudgetStateOK, costEntry.State, "unpriced usage must never trip a USD hard limit by itself")
	assert.Equal(t, MeasurementStatusPartial, costEntry.Coverage)
	assert.Equal(t, int64(1), costEntry.UnpricedEvents)
	assert.Equal(t, int64(1500), costEntry.UnpricedTokens)

	// Default policy (allow): admission succeeds despite unpriced usage.
	require.NoError(t, srv.checkTokenBudgetAdmission(ctx, agent, proj))

	// With usage.unmeasured_policy = deny: admission refuses with 403 budget_unmeasured.
	proj.Annotations[projectSettingUsageUnmeasuredPolicy] = UsageUnmeasuredPolicyDeny
	require.NoError(t, st.UpdateProject(ctx, proj))

	admErr := srv.checkTokenBudgetAdmission(ctx, agent, proj)
	var budgetErr *TokenBudgetAdmissionError
	require.ErrorAs(t, admErr, &budgetErr)
	assert.Equal(t, http.StatusForbidden, budgetErr.HTTPStatus)
	assert.Equal(t, api.LaunchCodeBudgetUnmeasured, budgetErr.Code)
	assert.Equal(t, store.LimitUnitUSDMicros, budgetErr.Details["unit"])
	assert.Equal(t, store.LimitLLMCostUSDPerProjectDay, budgetErr.Details["limit"])
	assert.Equal(t, int64(1), budgetErr.Details["unpricedEvents"])
	assert.Equal(t, int64(1500), budgetErr.Details["unpricedTokens"])

	// Switching the USD budget to notify_only means no blocking cap applies -> allowed.
	notifyOnly := store.TokenActionNotifyOnly
	binding.TokenAction = &notifyOnly
	_, err = st.UpdateEntitlementBinding(ctx, binding)
	require.NoError(t, err)
	require.NoError(t, srv.checkTokenBudgetAdmission(ctx, agent, proj))
}

func TestUSDBudgets_GroupPooledSeederAndAdminAPI(t *testing.T) {
	runUSDBudgetsGroupPooledSeederAndAdminAPI(t, time.Time{})
}

func runUSDBudgetsGroupPooledSeederAndAdminAPI(t *testing.T, base time.Time) {
	t.Helper()
	ctx := context.Background()
	srv, st := testServer(t)
	setCostBudgetExperimentsForTest(t, srv, true, true, true)
	w := newUSDBudgetTestWindow(base)
	evTS := w.eventTS
	srv.TokenBudgetEvaluator().nowFn = func() time.Time { return w.now }
	seeder := srv.GroupBudgetSeeder()
	seeder.nowFn = func() time.Time { return w.now }

	admin := &store.User{
		ID:          uuid.New().String(),
		Email:       "grp-cost-admin@example.com",
		DisplayName: "Group Cost Admin",
		Role:        store.UserRoleAdmin,
		Status:      "active",
	}
	require.NoError(t, st.CreateUser(ctx, admin))
	bindSystemRoleForUsageReadTest(t, st, admin.ID, store.SystemRoleHubAdmin)

	grp := &store.Group{
		ID:        uuid.New().String(),
		Name:      "Platform USD Pool",
		Slug:      "platform-usd-" + uuid.NewString()[:8],
		GroupType: store.GroupTypeExplicit,
	}
	require.NoError(t, st.CreateGroup(ctx, grp))
	require.NoError(t, st.AddGroupMember(ctx, &store.GroupMember{
		GroupID:    grp.ID,
		MemberType: store.GroupMemberTypeUser,
		MemberID:   admin.ID,
		Role:       store.GroupMemberRoleOwner,
	}))

	proj := &store.Project{
		ID:      uuid.New().String(),
		Name:    "grp-cost-proj",
		Slug:    "grp-cost-proj-" + uuid.NewString()[:8],
		OwnerID: admin.ID,
	}
	require.NoError(t, st.CreateProject(ctx, proj))

	runID := "run-grp-cost-" + uuid.NewString()
	_, err := st.EnsureRunAttribution(ctx, &store.RunAttribution{
		RunID:         runID,
		ProjectID:     proj.ID,
		AgentID:       "agent-grp-cost",
		BillingUserID: &admin.ID,
		Harness:       "claude",
		CreatedAt:     evTS,
	})
	require.NoError(t, err)

	// Ingest pre-activation priced + unpriced events.
	catSrc := string(pricing.CostSourceCatalog)
	unpricedSrc := string(pricing.CostSourceUnpriced)
	reason := "model_not_found"
	nanos := int64(4_000_000_000) // $4.00
	zeroNanos := int64(0)
	unpricedFalse := false
	unpricedTrue := true
	inTok := int64(1000)
	_, err = st.IngestUsageBatch(ctx, &store.UsageIngestBatchInput{
		AgentID: "agent-grp-cost",
		Events: []*store.UsageEvent{
			{
				HubID:              "hub-1",
				EventID:            "ev-grp-priced",
				RunID:              runID,
				ProjectID:          proj.ID,
				AgentID:            "agent-grp-cost",
				BillingUserID:      &admin.ID,
				Harness:            "claude",
				Model:              "claude-sonnet-4-5",
				ModelSource:        "native",
				UsageSource:        store.UsageSourceNative,
				Status:             telemetrycontract.StatusSuccess,
				Calls:              1,
				Input:              &inTok,
				TokenStatus:        telemetrycontract.TokenStatusReported,
				EventTS:            evTS,
				ReceivedAt:         evTS,
				CostSource:         &catSrc,
				CostUSDNanos:       &nanos,
				BudgetChargeNanos:  &nanos,
				CostCountsUnpriced: &unpricedFalse,
			},
			{
				HubID:              "hub-1",
				EventID:            "ev-grp-unpriced",
				RunID:              runID,
				ProjectID:          proj.ID,
				AgentID:            "agent-grp-cost",
				BillingUserID:      &admin.ID,
				Harness:            "claude",
				Model:              "unknown-model",
				ModelSource:        "native",
				UsageSource:        store.UsageSourceNative,
				Status:             telemetrycontract.StatusSuccess,
				Calls:              1,
				Input:              &inTok,
				TokenStatus:        telemetrycontract.TokenStatusReported,
				EventTS:            w.now,
				ReceivedAt:         w.now,
				CostSource:         &unpricedSrc,
				CostUnpricedReason: &reason,
				BudgetChargeNanos:  &zeroNanos,
				CostCountsUnpriced: &unpricedTrue,
			},
		},
	})
	require.NoError(t, err)

	// Create llm_cost_usd_per_group_month binding via admin API, verifying token_action validation.
	costDef, err := st.GetLimitDefinitionByName(ctx, store.LimitLLMCostUSDPerGroupMonth)
	require.NoError(t, err)

	// Invalid token_action must be rejected (400).
	badRec := doUserJSONRequest(t, srv, http.MethodPost, "/api/v1/admin/limits/"+costDef.ID+"/entitlements", admin, map[string]any{
		"subjectType": store.EntitlementSubjectGroup,
		"subjectId":   grp.ID,
		"scopeType":   store.QuotaScopeSystem,
		"value":       10_000_000,
		"tokenAction": "bogus_action",
	}, nil)
	assert.Equal(t, http.StatusBadRequest, badRec.Code)

	// Valid token_action on llm_cost succeeds (201) and opens charging episode.
	goodRec := doUserJSONRequest(t, srv, http.MethodPost, "/api/v1/admin/limits/"+costDef.ID+"/entitlements", admin, map[string]any{
		"subjectType": store.EntitlementSubjectGroup,
		"subjectId":   grp.ID,
		"scopeType":   store.QuotaScopeSystem,
		"value":       10_000_000, // $10.00
		"tokenAction": store.TokenActionSuspendAndPause,
	}, nil)
	require.Equal(t, http.StatusCreated, goodRec.Code)

	// Execute the opened episode seed pass.
	ep, err := st.GetOpenUsageGroupChargingEpisode(ctx, grp.ID)
	require.NoError(t, err)
	seeder.nowFn = func() time.Time { return ep.CutoffAt.Add(time.Second) }
	require.NoError(t, seeder.RunSeed(ctx, GroupBudgetSeedPayload{
		EpisodeID:   ep.ID,
		GroupID:     grp.ID,
		IsFinalPass: true,
	}))

	// Read group budgets API.
	getRec := doUserJSONRequest(t, srv, http.MethodGet, "/api/v1/groups/"+grp.ID+"/usage/budgets", admin, nil, nil)
	require.Equal(t, http.StatusOK, getRec.Code)
	var grpResp GroupUsageBudgetsResponse
	require.NoError(t, json.Unmarshal(getRec.Body.Bytes(), &grpResp))
	require.Len(t, grpResp.Budgets, 1)
	b := grpResp.Budgets[0]
	assert.Equal(t, store.LimitLLMCostUSDPerGroupMonth, b.LimitName)
	assert.Equal(t, store.LimitUnitUSDMicros, b.Unit)
	assert.Equal(t, int64(4_000_000), b.Consumed)
	assert.Equal(t, MeasurementStatusPartial, b.Coverage)
	assert.Equal(t, int64(1), b.UnpricedEvents)
	assert.Equal(t, int64(1000), b.UnpricedTokens)
	require.Len(t, b.Members, 1)
	require.NotNil(t, b.Members[0].CostUSDMicros)
	assert.Equal(t, int64(4_000_000), *b.Members[0].CostUSDMicros)
	assert.Equal(t, int64(1), b.Members[0].CostUnpricedEvents)
}

func TestUSDBudgets_BudgetChargeNanosChokePoint(t *testing.T) {
	snaps, err := pricing.DefaultSnapshots()
	require.NoError(t, err)
	baseRes, err := pricing.NewResolver(snaps)
	require.NoError(t, err)

	// Resolver with an operator override for claude-sonnet-4-5 ($10/1M input, $20/1M output).
	ovRes, err := pricing.NewResolver(snaps, pricing.WithOverrides([]pricing.PriceRow{
		{
			ModelKey:      "claude-sonnet-4-5",
			Provider:      "anthropic",
			ServiceTier:   pricing.ServiceTierDefault,
			EffectiveFrom: "2025-01-01T00:00:00Z",
			InputPer1M:    "10",
			OutputPer1M:   "20",
			PricingSource: pricing.PricingSourceOverride,
			Priority:      pricing.PriorityOverride,
		},
	}))
	require.NoError(t, err)

	eventTS := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	in1M := int64(1_000_000)
	outZero := int64(0)
	usd := "USD"
	eur := "EUR"
	negMicros := int64(-500)

	// Measure baseline catalog price for 1M input tokens of claude-sonnet-4-5.
	catProbe := baseRes.Price(pricing.UsageInput{
		Model:       "claude-sonnet-4-5",
		ServiceTier: pricing.ServiceTierDefault,
		EventTS:     eventTS,
		Calls:       1,
		Input:       &in1M,
		Output:      &outZero,
	})
	require.Equal(t, pricing.CostSourceCatalog, catProbe.CostSource)
	catNanos, ok := pricing.RatToNanos(catProbe.TotalCostUSD)
	require.True(t, ok)
	require.Greater(t, catNanos, int64(0))

	// Override price for 1M input tokens at $10/1M = 10_000_000_000 nanos ($10.00).
	ovNanos := int64(10_000_000_000)
	higherThanCatMicros := (catNanos / 1000) + 5_000_000 // catalog + $5
	lowerThanCatMicros := int64(1_000)                   // $0.001 < catalog
	higherThanOvMicros := int64(15_000_000)              // $15 > $10 override
	lowerThanOvMicros := int64(4_000_000)                // $4 < $10 override
	reportedOnlyMicros := int64(2_500_000)               // $2.50

	cases := []struct {
		name              string
		res               *pricing.Resolver
		resolveErr        error
		ev                *store.UsageEvent
		wantDisplaySource string
		wantChargeNanos   int64
		wantUnpriced      bool
	}{
		{
			name: "reported greater than catalog charges reported while display stays reported",
			res:  baseRes,
			ev: &store.UsageEvent{
				Model:                "claude-sonnet-4-5",
				EventTS:              eventTS,
				Calls:                1,
				Input:                &in1M,
				Output:               &outZero,
				TokenStatus:          telemetrycontract.TokenStatusReported,
				ReportedCostMicros:   &higherThanCatMicros,
				ReportedCostCurrency: &usd,
			},
			wantDisplaySource: string(pricing.CostSourceReported),
			wantChargeNanos:   higherThanCatMicros * 1000,
			wantUnpriced:      false,
		},
		{
			name: "catalog greater than reported charges catalog while display stays reported",
			res:  baseRes,
			ev: &store.UsageEvent{
				Model:                "claude-sonnet-4-5",
				EventTS:              eventTS,
				Calls:                1,
				Input:                &in1M,
				Output:               &outZero,
				TokenStatus:          telemetrycontract.TokenStatusReported,
				ReportedCostMicros:   &lowerThanCatMicros,
				ReportedCostCurrency: &usd,
			},
			wantDisplaySource: string(pricing.CostSourceReported),
			wantChargeNanos:   catNanos,
			wantUnpriced:      false,
		},
		{
			name: "override greater than reported charges override",
			res:  ovRes,
			ev: &store.UsageEvent{
				Model:                "claude-sonnet-4-5",
				EventTS:              eventTS,
				Calls:                1,
				Input:                &in1M,
				Output:               &outZero,
				TokenStatus:          telemetrycontract.TokenStatusReported,
				ReportedCostMicros:   &lowerThanOvMicros,
				ReportedCostCurrency: &usd,
			},
			wantDisplaySource: string(pricing.CostSourceOverride),
			wantChargeNanos:   ovNanos,
			wantUnpriced:      false,
		},
		{
			name: "reported greater than override charges reported while display stays override",
			res:  ovRes,
			ev: &store.UsageEvent{
				Model:                "claude-sonnet-4-5",
				EventTS:              eventTS,
				Calls:                1,
				Input:                &in1M,
				Output:               &outZero,
				TokenStatus:          telemetrycontract.TokenStatusReported,
				ReportedCostMicros:   &higherThanOvMicros,
				ReportedCostCurrency: &usd,
			},
			wantDisplaySource: string(pricing.CostSourceOverride),
			wantChargeNanos:   higherThanOvMicros * 1000,
			wantUnpriced:      false,
		},
		{
			name: "reported-only with unmeasured tokens charges reported AND still counts unpriced",
			res:  baseRes,
			ev: &store.UsageEvent{
				Model:                "claude-sonnet-4-5",
				EventTS:              eventTS,
				Calls:                1,
				Input:                &in1M,
				TokenStatus:          telemetrycontract.TokenStatusPartial,
				ReportedCostMicros:   &reportedOnlyMicros,
				ReportedCostCurrency: &usd,
			},
			wantDisplaySource: string(pricing.CostSourceUnpriced),
			wantChargeNanos:   reportedOnlyMicros * 1000,
			wantUnpriced:      true,
		},
		{
			name: "non-USD reported ignored and falls back to catalog",
			res:  baseRes,
			ev: &store.UsageEvent{
				Model:                "claude-sonnet-4-5",
				EventTS:              eventTS,
				Calls:                1,
				Input:                &in1M,
				Output:               &outZero,
				TokenStatus:          telemetrycontract.TokenStatusReported,
				ReportedCostMicros:   &higherThanCatMicros,
				ReportedCostCurrency: &eur,
			},
			wantDisplaySource: string(pricing.CostSourceCatalog),
			wantChargeNanos:   catNanos,
			wantUnpriced:      false,
		},
		{
			name: "non-USD reported on unknown model charges 0 and counts unpriced",
			res:  baseRes,
			ev: &store.UsageEvent{
				Model:                "unknown-model-xyz",
				EventTS:              eventTS,
				Calls:                1,
				Input:                &in1M,
				TokenStatus:          telemetrycontract.TokenStatusReported,
				ReportedCostMicros:   &reportedOnlyMicros,
				ReportedCostCurrency: &eur,
			},
			wantDisplaySource: string(pricing.CostSourceUnpriced),
			wantChargeNanos:   0,
			wantUnpriced:      true,
		},
		{
			name: "neither reported nor catalog charges 0 and counts unpriced",
			res:  baseRes,
			ev: &store.UsageEvent{
				Model:       "unknown-model-xyz",
				EventTS:     eventTS,
				Calls:       1,
				Input:       &in1M,
				TokenStatus: telemetrycontract.TokenStatusReported,
			},
			wantDisplaySource: string(pricing.CostSourceUnpriced),
			wantChargeNanos:   0,
			wantUnpriced:      true,
		},
		{
			name: "negative reported ignored",
			res:  baseRes,
			ev: &store.UsageEvent{
				Model:                "unknown-model-xyz",
				EventTS:              eventTS,
				Calls:                1,
				Input:                &in1M,
				TokenStatus:          telemetrycontract.TokenStatusReported,
				ReportedCostMicros:   &negMicros,
				ReportedCostCurrency: &usd,
			},
			wantDisplaySource: string(pricing.CostSourceUnpriced),
			wantChargeNanos:   0,
			wantUnpriced:      true,
		},
		{
			name:       "resolver unavailable with valid reported USD charges reported AND counts unpriced",
			res:        nil,
			resolveErr: hubpricing.ErrPricingUnavailable,
			ev: &store.UsageEvent{
				Model:                "claude-sonnet-4-5",
				EventTS:              eventTS,
				Calls:                1,
				Input:                &in1M,
				TokenStatus:          telemetrycontract.TokenStatusReported,
				ReportedCostMicros:   &reportedOnlyMicros,
				ReportedCostCurrency: &usd,
			},
			wantDisplaySource: string(pricing.CostSourceUnpriced),
			wantChargeNanos:   reportedOnlyMicros * 1000,
			wantUnpriced:      true,
		},
		{
			name: "anomalous event always charges 0",
			res:  baseRes,
			ev: &store.UsageEvent{
				Model:                "claude-sonnet-4-5",
				EventTS:              eventTS,
				Calls:                1,
				Input:                &in1M,
				TokenStatus:          telemetrycontract.TokenStatusReported,
				Anomalous:            true,
				ReportedCostMicros:   &higherThanCatMicros,
				ReportedCostCurrency: &usd,
			},
			wantDisplaySource: string(pricing.CostSourceReported),
			wantChargeNanos:   0,
			wantUnpriced:      false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := classifyEventCost(tc.ev, tc.res, tc.resolveErr)
			assert.Equal(t, tc.wantDisplaySource, c.CostSource)
			assert.Equal(t, tc.wantChargeNanos, budgetChargeNanos(tc.ev, c, tc.res, tc.resolveErr))
			assert.Equal(t, tc.wantUnpriced, budgetCostCountsAsUnpriced(tc.ev, c))
		})
	}
}

func TestUSDBudgets_IngestVsSeedParity(t *testing.T) {
	runUSDBudgetsIngestVsSeedParity(t, time.Time{})
}

func runUSDBudgetsIngestVsSeedParity(t *testing.T, base time.Time) {
	t.Helper()
	ctx := context.Background()
	srv, st := testServer(t)
	setCostBudgetExperimentsForTest(t, srv, true, true, true)
	w := newUSDBudgetTestWindow(base)
	monthStart := w.monthStart
	monthEnd := w.monthEnd
	evTS := w.eventTS

	userA := &store.User{
		ID:          uuid.New().String(),
		Email:       "parity-a@example.com",
		DisplayName: "Parity A",
		Role:        store.UserRoleMember,
		Status:      "active",
	}
	userB := &store.User{
		ID:          uuid.New().String(),
		Email:       "parity-b@example.com",
		DisplayName: "Parity B",
		Role:        store.UserRoleMember,
		Status:      "active",
	}
	require.NoError(t, st.CreateUser(ctx, userA))
	require.NoError(t, st.CreateUser(ctx, userB))

	groupA := &store.Group{
		ID:        uuid.New().String(),
		Name:      "Parity Ingest Group",
		Slug:      "parity-ingest-" + uuid.NewString()[:8],
		GroupType: store.GroupTypeExplicit,
	}
	groupB := &store.Group{
		ID:        uuid.New().String(),
		Name:      "Parity Seed Group",
		Slug:      "parity-seed-" + uuid.NewString()[:8],
		GroupType: store.GroupTypeExplicit,
	}
	require.NoError(t, st.CreateGroup(ctx, groupA))
	require.NoError(t, st.CreateGroup(ctx, groupB))
	require.NoError(t, st.AddGroupMember(ctx, &store.GroupMember{
		GroupID: groupA.ID, MemberType: store.GroupMemberTypeUser, MemberID: userA.ID, Role: store.GroupMemberRoleMember,
	}))
	require.NoError(t, st.AddGroupMember(ctx, &store.GroupMember{
		GroupID: groupB.ID, MemberType: store.GroupMemberTypeUser, MemberID: userB.ID, Role: store.GroupMemberRoleMember,
	}))

	proj := &store.Project{
		ID:      uuid.New().String(),
		Name:    "parity-proj",
		Slug:    "parity-proj-" + uuid.NewString()[:8],
		OwnerID: userA.ID,
	}
	require.NoError(t, st.CreateProject(ctx, proj))

	runA := "run-parity-a-" + uuid.NewString()
	runB := "run-parity-b-" + uuid.NewString()
	_, err := st.EnsureRunAttribution(ctx, &store.RunAttribution{
		RunID: runA, ProjectID: proj.ID, AgentID: "agent-parity-a", BillingUserID: &userA.ID, Harness: "claude", CreatedAt: evTS,
	})
	require.NoError(t, err)
	_, err = st.EnsureRunAttribution(ctx, &store.RunAttribution{
		RunID: runB, ProjectID: proj.ID, AgentID: "agent-parity-b", BillingUserID: &userB.ID, Harness: "claude", CreatedAt: evTS,
	})
	require.NoError(t, err)

	makeEvents := func(prefix, runID, agentID, userID string, chargedGroups []string) ([]*store.UsageEvent, *store.UsageEvent) {
		in1, out1 := int64(1000), int64(500)
		in2, out2 := int64(200), int64(100)
		in3 := int64(400)
		inCatGtRep, outZero := int64(1_000_000), int64(0)
		inUnpricedRep := int64(300)
		repMicros := int64(750_000)         // $0.75 reported USD (reported > catalog)
		lowRepMicros := int64(1_000)        // $0.001 reported USD (catalog > reported)
		unpricedRepMicros := int64(250_000) // $0.25 reported USD on unmeasured-tokens event
		usd := "USD"
		repSrc := "provider"
		anomIn := int64(60_000_000)
		unmetIn := int64(50)
		metered := []*store.UsageEvent{
			{
				HubID: "hub-1", EventID: prefix + "-cat", RunID: runID, ProjectID: proj.ID, AgentID: agentID,
				BillingUserID: &userID, Harness: "claude", Model: "claude-sonnet-4-5", ModelSource: "native",
				UsageSource: store.UsageSourceNative, Status: telemetrycontract.StatusSuccess, Calls: 1,
				Input: &in1, Output: &out1, TokenStatus: telemetrycontract.TokenStatusReported,
				EventTS: evTS, ReceivedAt: evTS, ChargedGroupIDs: chargedGroups,
			},
			{
				HubID: "hub-1", EventID: prefix + "-rep", RunID: runID, ProjectID: proj.ID, AgentID: agentID,
				BillingUserID: &userID, Harness: "claude", Model: "claude-sonnet-4-5", ModelSource: "native",
				UsageSource: store.UsageSourceNative, Status: telemetrycontract.StatusSuccess, Calls: 1,
				Input: &in2, Output: &out2, TokenStatus: telemetrycontract.TokenStatusReported,
				ReportedCostMicros: &repMicros, ReportedCostCurrency: &usd, ReportedCostSource: &repSrc,
				EventTS: evTS.Add(time.Second), ReceivedAt: evTS.Add(time.Second), ChargedGroupIDs: chargedGroups,
			},
			{
				HubID: "hub-1", EventID: prefix + "-cat-gt-rep", RunID: runID, ProjectID: proj.ID, AgentID: agentID,
				BillingUserID: &userID, Harness: "claude", Model: "claude-sonnet-4-5", ModelSource: "native",
				UsageSource: store.UsageSourceNative, Status: telemetrycontract.StatusSuccess, Calls: 1,
				Input: &inCatGtRep, Output: &outZero, TokenStatus: telemetrycontract.TokenStatusReported,
				ReportedCostMicros: &lowRepMicros, ReportedCostCurrency: &usd, ReportedCostSource: &repSrc,
				EventTS: evTS.Add(5 * time.Second), ReceivedAt: evTS.Add(5 * time.Second), ChargedGroupIDs: chargedGroups,
			},
			{
				HubID: "hub-1", EventID: prefix + "-unpriced-rep", RunID: runID, ProjectID: proj.ID, AgentID: agentID,
				BillingUserID: &userID, Harness: "claude", Model: "claude-sonnet-4-5", ModelSource: "native",
				UsageSource: store.UsageSourceNative, Status: telemetrycontract.StatusSuccess, Calls: 1,
				Input: &inUnpricedRep, TokenStatus: telemetrycontract.TokenStatusPartial,
				ReportedCostMicros: &unpricedRepMicros, ReportedCostCurrency: &usd, ReportedCostSource: &repSrc,
				EventTS: evTS.Add(6 * time.Second), ReceivedAt: evTS.Add(6 * time.Second), ChargedGroupIDs: chargedGroups,
			},
			{
				HubID: "hub-1", EventID: prefix + "-unpriced", RunID: runID, ProjectID: proj.ID, AgentID: agentID,
				BillingUserID: &userID, Harness: "claude", Model: "unknown-parity-model", ModelSource: "native",
				UsageSource: store.UsageSourceNative, Status: telemetrycontract.StatusSuccess, Calls: 1,
				Input: &in3, TokenStatus: telemetrycontract.TokenStatusReported,
				EventTS: evTS.Add(2 * time.Second), ReceivedAt: evTS.Add(2 * time.Second), ChargedGroupIDs: chargedGroups,
			},
			{
				HubID: "hub-1", EventID: prefix + "-anom", RunID: runID, ProjectID: proj.ID, AgentID: agentID,
				BillingUserID: &userID, Harness: "claude", Model: "unknown-parity-model", ModelSource: "native",
				UsageSource: store.UsageSourceNative, Status: telemetrycontract.StatusSuccess, Calls: 0,
				Input: &anomIn, TokenStatus: telemetrycontract.TokenStatusReported, Anomalous: true,
				EventTS: evTS.Add(3 * time.Second), ReceivedAt: evTS.Add(3 * time.Second), ChargedGroupIDs: chargedGroups,
			},
		}
		unmetered := &store.UsageEvent{
			HubID: "hub-1", EventID: prefix + "-unmetered", RunID: runID, ProjectID: proj.ID, AgentID: agentID,
			BillingUserID: &userID, Harness: "claude", Model: "claude-sonnet-4-5", ModelSource: "native",
			UsageSource: store.UsageSourceNative, Status: telemetrycontract.StatusSuccess, Calls: 1,
			Input: &unmetIn, TokenStatus: telemetrycontract.TokenStatusReported,
			EventTS: evTS.Add(4 * time.Second), ReceivedAt: evTS.Add(4 * time.Second), ChargedGroupIDs: chargedGroups,
		}
		return metered, unmetered
	}

	provider := srv.PricingProvider()
	require.NotNil(t, provider)

	meteredA, unmeteredA := makeEvents("pa", runA, "agent-parity-a", userA.ID, []string{groupA.ID})
	priceUsageBatch(ctx, provider, meteredA)
	_, err = st.IngestUsageBatch(ctx, &store.UsageIngestBatchInput{
		AgentID: "agent-parity-a",
		Events:  append(meteredA, unmeteredA),
	})
	require.NoError(t, err)

	meteredB, unmeteredB := makeEvents("pb", runB, "agent-parity-b", userB.ID, nil)
	priceUsageBatch(ctx, provider, meteredB)
	_, err = st.IngestUsageBatch(ctx, &store.UsageIngestBatchInput{
		AgentID: "agent-parity-b",
		Events:  append(meteredB, unmeteredB),
	})
	require.NoError(t, err)

	// Seed groupB from its uncharged events.
	actAt := evTS.Add(time.Minute)
	epB, opened, err := st.OpenUsageGroupChargingEpisode(ctx, groupB.ID, actAt)
	require.NoError(t, err)
	require.True(t, opened)
	_, err = st.ExecuteUsageGroupEpisodeSeedPass(ctx, store.UsageGroupEpisodeSeedPassInput{
		EpisodeID:   epB.ID,
		GroupID:     groupB.ID,
		Now:         actAt.Add(3 * time.Minute),
		IsFinalPass: true,
	})
	require.NoError(t, err)

	sumA, err := st.SumUsageGroupRollupWindow(ctx, groupA.ID, "", monthStart, monthEnd)
	require.NoError(t, err)
	sumB, err := st.SumUsageGroupRollupWindow(ctx, groupB.ID, "", monthStart, monthEnd)
	require.NoError(t, err)

	// Both paths must agree on every counter field and reflect budgetChargeNanos.
	assert.Greater(t, sumA.CostUSDNanos, int64(0))
	assert.Equal(t, int64(3), sumA.CostUnpricedEvents)
	assert.Equal(t, int64(700), sumA.CostUnpricedTokens)
	assert.Equal(t, int64(1), sumA.UnmeteredEvents)
	assert.Equal(t, sumA, sumB, "ingest-charged and episode-seeded group rollups must be identical")

	var expectedCharge, displayCostSum int64
	for _, ev := range meteredB {
		if !ev.Anomalous && ev.BudgetChargeNanos != nil && *ev.BudgetChargeNanos > 0 {
			expectedCharge += *ev.BudgetChargeNanos
		}
		if !ev.Anomalous && ev.CostUSDNanos != nil && *ev.CostUSDNanos > 0 {
			displayCostSum += *ev.CostUSDNanos
		}
	}
	assert.Greater(t, expectedCharge, displayCostSum, "fixture must exercise divergence between budget_charge_nanos and cost_usd_nanos")
	assert.Equal(t, expectedCharge, sumB.CostUSDNanos, "seeded group cost must match persisted budgetChargeNanos")

	// Member breakdown must also match between ingest-charged groupA and seeded groupB.
	bdA, err := st.QueryGroupMemberUsageBreakdown(ctx, groupA.ID, "", nil, monthStart, monthEnd)
	require.NoError(t, err)
	epsB, err := st.ListUsageGroupSeedEpisodesOverlapping(ctx, groupB.ID, monthStart, monthEnd)
	require.NoError(t, err)
	bdB, err := st.QueryGroupMemberUsageBreakdown(ctx, groupB.ID, "", epsB, monthStart, monthEnd)
	require.NoError(t, err)
	require.Len(t, bdA, 1)
	require.Len(t, bdB, 1)
	assert.Equal(t, bdA[0].TokensSummable, bdB[0].TokensSummable)
	assert.Equal(t, expectedCharge, bdA[0].CostUSDNanos, "ingest-charged member breakdown must match persisted budgetChargeNanos")
	assert.Equal(t, expectedCharge, bdB[0].CostUSDNanos, "seeded member breakdown must match persisted budgetChargeNanos")
	assert.Equal(t, bdA[0].CostUSDNanos, bdB[0].CostUSDNanos)
	assert.Equal(t, bdA[0].CostUnpricedEvents, bdB[0].CostUnpricedEvents)
	assert.Equal(t, bdA[0].CostUnpricedTokens, bdB[0].CostUnpricedTokens)
	assert.Equal(t, bdA[0].UnmeteredEvents, bdB[0].UnmeteredEvents)
}

func TestUSDBudgets_BoundaryInstants(t *testing.T) {
	// Include exact 00:00:00Z day and month starts (so a reintroduced now-1s
	// seed spills into the prior UTC day/month and fails), plus instants just
	// after midnight (00:00:01Z) and just before midnight (23:59:59Z).
	riskyInstants := []struct {
		name string
		ts   time.Time
	}{
		{name: "day_start_00_00_00Z", ts: time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)},
		{name: "day_after_midnight_00_00_01Z", ts: time.Date(2026, 12, 4, 0, 0, 1, 0, time.UTC)},
		{name: "month_start_00_00_00Z", ts: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)},
		{name: "day_end_23_59_59Z", ts: time.Date(2026, 12, 4, 23, 59, 59, 0, time.UTC)},
		{name: "month_end_23_59_59Z", ts: time.Date(2026, 12, 31, 23, 59, 59, 0, time.UTC)},
	}

	for _, tc := range riskyInstants {
		t.Run("window_invariants/"+tc.name, func(t *testing.T) {
			w := newUSDBudgetTestWindow(tc.ts)
			assert.False(t, w.eventTS.Before(w.dayStart), "eventTS must be >= dayStart")
			assert.True(t, w.eventTS.Before(w.dayEnd), "eventTS must be < dayEnd")
			assert.False(t, w.eventTS.Before(w.monthStart), "eventTS must be >= monthStart")
			assert.True(t, w.eventTS.Before(w.monthEnd), "eventTS must be < monthEnd")
			assert.False(t, w.eventTS.After(w.now), "eventTS must not be in the future relative to now")
			assert.False(t, w.now.Before(w.dayStart), "now must be >= dayStart")
			assert.True(t, w.now.Before(w.dayEnd), "now must be < dayEnd")
		})
		t.Run("eval_admission_breach/"+tc.name, func(t *testing.T) {
			runUSDBudgetsAllSpecTableEntriesEvalAdmissionBreach(t, tc.ts)
		})
		t.Run("mixed_token_and_usd/"+tc.name, func(t *testing.T) {
			runUSDBudgetsMixedTokenAndUSDBudgetsOnOneScope(t, tc.ts)
		})
		t.Run("unpriced_partial_and_unmeasured_deny/"+tc.name, func(t *testing.T) {
			runUSDBudgetsUnpricedPartialCoverageAndUnmeasuredDeny(t, tc.ts)
		})
		t.Run("group_pooled_seeder/"+tc.name, func(t *testing.T) {
			runUSDBudgetsGroupPooledSeederAndAdminAPI(t, tc.ts)
		})
		t.Run("ingest_vs_seed_parity/"+tc.name, func(t *testing.T) {
			runUSDBudgetsIngestVsSeedParity(t, tc.ts)
		})
	}
}

func TestUSDBudgets_NotificationSmallValueFormattingMatchesPricing(t *testing.T) {
	winEnd := time.Date(2026, 4, 2, 0, 0, 0, 0, time.UTC)
	cases := []struct {
		name         string
		consumed     int64
		cap          int64
		wantConsumed string
		wantCap      string
	}{
		{name: "sub_ten_thousandth", consumed: 49, cap: 50, wantConsumed: "<$0.0001", wantCap: "$0.0001"},
		{name: "sub_cent_four_decimals", consumed: 4_200, cap: 9_950, wantConsumed: "$0.0042", wantCap: "$0.01"},
		{name: "large_with_commas", consumed: 1_234_560_000, cap: 2_000_000_000, wantConsumed: "$1,234.56", wantCap: "$2,000.00"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := BudgetThresholdCrossing{
				LimitName:    store.LimitLLMCostUSDPerProjectDay,
				Unit:         store.LimitUnitUSDMicros,
				ScopeKind:    store.UsageScopeKindProject,
				ScopeID:      "proj-fmt",
				WindowEndUTC: winEnd,
				Consumed:     tc.consumed,
				Cap:          tc.cap,
				TokenAction:  store.TokenActionSuspendAndPause,
			}
			wantPair := tc.wantConsumed + "/" + tc.wantCap + " est."
			assert.Contains(t, formatBudgetThresholdNotificationMessage(c, 80, nil, nil), wantPair)
			assert.Contains(t, formatBudgetThresholdNotificationMessage(c, 100, nil, nil), wantPair)
			assert.Contains(t, formatBudgetSuspendNoticeMessage(c, defaultBudgetSuspendGrace), wantPair)
		})
	}
}
