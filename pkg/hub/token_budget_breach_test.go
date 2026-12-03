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
	"fmt"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/durablequeue"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
)

type memoryAnalyticsSink struct {
	mu       sync.Mutex
	payloads [][]byte
}

func (m *memoryAnalyticsSink) Emit(_ context.Context, payload []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := make([]byte, len(payload))
	copy(cp, payload)
	m.payloads = append(m.payloads, cp)
	return nil
}

func (m *memoryAnalyticsSink) Events(t *testing.T) []telemetrycontract.UsageBudgetEvent {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]telemetrycontract.UsageBudgetEvent, 0, len(m.payloads))
	for _, raw := range m.payloads {
		var ev telemetrycontract.UsageBudgetEvent
		require.NoError(t, json.Unmarshal(raw, &ev))
		out = append(out, ev)
	}
	return out
}

type budgetTestDispatcher struct {
	mockDispatcher
	mu              sync.Mutex
	stoppedIDs      []string
	messagedIDs     []string
	messages        map[string][]string
	hangMessages    bool
	noticeAttempted sync.WaitGroup
}

func newBudgetTestDispatcher() *budgetTestDispatcher {
	return &budgetTestDispatcher{
		messages: make(map[string][]string),
	}
}

func (d *budgetTestDispatcher) DispatchAgentStop(_ context.Context, agent *store.Agent) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.stoppedIDs = append(d.stoppedIDs, agent.ID)
	return nil
}

func (d *budgetTestDispatcher) DispatchAgentMessage(ctx context.Context, agent *store.Agent, msg string, _ bool, _ *messages.StructuredMessage) error {
	d.mu.Lock()
	hang := d.hangMessages
	d.messagedIDs = append(d.messagedIDs, agent.ID)
	d.messages[agent.ID] = append(d.messages[agent.ID], msg)
	d.mu.Unlock()
	if hang {
		<-ctx.Done()
		return ctx.Err()
	}
	return nil
}

func (d *budgetTestDispatcher) StoppedIDs() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]string, len(d.stoppedIDs))
	copy(out, d.stoppedIDs)
	return out
}

func (d *budgetTestDispatcher) MessagedIDs() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]string, len(d.messagedIDs))
	copy(out, d.messagedIDs)
	return out
}

func setBudgetBreachTestExperiments(t *testing.T, srv *Server, ledgerOn, budgetsOn, neverSuspendOn bool) {
	t.Helper()
	var defs []experiments.Experiment
	for _, e := range srv.experimentRegistry().All() {
		switch e.Name {
		case experiments.TokenomicsUsageLedger:
			e.Default = ledgerOn
		case experiments.TokenomicsTokenBudgets:
			e.Default = budgetsOn
		case experiments.NeverSuspend:
			e.Default = neverSuspendOn
		}
		defs = append(defs, e)
	}
	reg, err := experiments.NewRegistry(defs, nil)
	require.NoError(t, err)
	srv.experiments = reg
}

func setupBudgetBreachServer(t *testing.T, now time.Time) (*Server, store.Store, *BudgetBreachHandler, *budgetTestDispatcher, *memoryAnalyticsSink) {
	t.Helper()
	srv, s := testServer(t)
	setBudgetBreachTestExperiments(t, srv, true, true, true)

	ctx := context.Background()
	seedTokenBudgetLimitDefinitions(ctx, s)

	disp := newBudgetTestDispatcher()
	srv.SetDispatcher(disp)

	sink := &memoryAnalyticsSink{}
	srv.SetLifecycleEventsSink(sink, nil)

	eval := srv.TokenBudgetEvaluator()
	require.NotNil(t, eval)
	eval.nowFn = func() time.Time { return now }

	h := srv.BudgetBreachHandler()
	require.NotNil(t, h)
	h.nowFn = func() time.Time { return now }
	h.gracePeriod = 10 * time.Millisecond

	return srv, s, h, disp, sink
}

func TestTokenBudgetEvaluator_50_80_100_AndConcurrentCrossings(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	s, _, eval := setupBudgetEvalTest(t, now)

	projID := uuid.NewString()
	dayDef, err := s.GetLimitDefinitionByName(ctx, store.LimitLLMTokensPerProjectDay)
	require.NoError(t, err)
	_, err = s.CreateEntitlementBinding(ctx, &store.EntitlementBinding{
		LimitDefinitionID: dayDef.ID,
		SubjectType:       store.EntitlementSubjectSystemDefault,
		ScopeType:         store.QuotaScopeProject,
		ScopeID:           projID,
		Value:             1000,
	})
	require.NoError(t, err)

	var mu sync.Mutex
	var crossings []BudgetThresholdCrossing
	eval.SetThresholdHook(func(_ context.Context, c BudgetThresholdCrossing) {
		mu.Lock()
		crossings = append(crossings, c)
		mu.Unlock()
	})

	// 1. 40% -> ok, no crossing.
	ev1 := ingestTestTokens(t, s, projID, nil, now, 400, false)
	eval.EvaluateIngestedEvents(ctx, []*store.UsageEvent{ev1})
	require.Empty(t, crossings)

	// 2. Concurrent evaluators racing at 55% -> exactly ONE 50% crossing.
	ev2 := ingestTestTokens(t, s, projID, nil, now, 150, false)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			eval.EvaluateIngestedEvents(ctx, []*store.UsageEvent{ev2})
		}()
	}
	wg.Wait()
	require.Len(t, crossings, 1)
	assert.Equal(t, store.UsageBudgetStateWarn, crossings[0].NewState)
	assert.Equal(t, store.UsageBudgetThresholdBit50, crossings[0].CrossedBits)

	// 3. Concurrent evaluators racing at 85% (warn -> warn) -> exactly ONE 80% crossing.
	ev3 := ingestTestTokens(t, s, projID, nil, now, 300, false)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			eval.EvaluateIngestedEvents(ctx, []*store.UsageEvent{ev3})
		}()
	}
	wg.Wait()
	require.Len(t, crossings, 2)
	assert.Equal(t, store.UsageBudgetStateWarn, crossings[1].NewState)
	assert.Equal(t, store.UsageBudgetThresholdBit80, crossings[1].CrossedBits)

	// 4. Concurrent evaluators racing at 105% (warn -> exhausted) -> exactly ONE 100% crossing.
	ev4 := ingestTestTokens(t, s, projID, nil, now, 200, false)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			eval.EvaluateIngestedEvents(ctx, []*store.UsageEvent{ev4})
		}()
	}
	wg.Wait()
	require.Len(t, crossings, 3)
	assert.Equal(t, store.UsageBudgetStateExhausted, crossings[2].NewState)
	assert.Equal(t, store.UsageBudgetThresholdBit100, crossings[2].CrossedBits)

	// 5. 0 -> 100% single burst on a fresh project produces ONE hook carrying all 3 bits.
	projBurst := uuid.NewString()
	_, err = s.CreateEntitlementBinding(ctx, &store.EntitlementBinding{
		LimitDefinitionID: dayDef.ID,
		SubjectType:       store.EntitlementSubjectSystemDefault,
		ScopeType:         store.QuotaScopeProject,
		ScopeID:           projBurst,
		Value:             1000,
	})
	require.NoError(t, err)
	crossings = nil
	evBurst := ingestTestTokens(t, s, projBurst, nil, now, 1200, false)
	eval.EvaluateIngestedEvents(ctx, []*store.UsageEvent{evBurst})
	require.Len(t, crossings, 1)
	assert.Equal(t, store.UsageBudgetStateExhausted, crossings[0].NewState)
	assert.Equal(t,
		store.UsageBudgetThresholdBit50|store.UsageBudgetThresholdBit80|store.UsageBudgetThresholdBit100,
		crossings[0].CrossedBits,
	)
}

func TestBudgetBreach_NotificationsDedupCapRaiseAndOverride(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	srv, s, h, _, _ := setupBudgetBreachServer(t, now)
	eval := srv.TokenBudgetEvaluator()

	userID := uuid.NewString()
	require.NoError(t, s.CreateUser(ctx, &store.User{
		ID: userID, Email: "billing@example.com", DisplayName: "Billing User", Role: store.UserRoleMember, Status: store.UserStatusActive,
	}))
	projID := uuid.NewString()
	require.NoError(t, s.CreateProject(ctx, &store.Project{ID: projID, Name: "p-dedup", Slug: "p-dedup"}))

	userDayDef, err := s.GetLimitDefinitionByName(ctx, store.LimitLLMTokensPerUserDay)
	require.NoError(t, err)
	binding, err := s.CreateEntitlementBinding(ctx, &store.EntitlementBinding{
		LimitDefinitionID: userDayDef.ID,
		SubjectType:       store.EntitlementSubjectUser,
		SubjectID:         userID,
		ScopeType:         store.QuotaScopeSystem,
		Value:             1000,
	})
	require.NoError(t, err)

	// Cross 50% (550/1000) -> 1 notification to billing user.
	ev1 := ingestTestTokens(t, s, projID, tbStrPtr(userID), now, 550, false)
	eval.EvaluateIngestedEvents(ctx, []*store.UsageEvent{ev1})
	h.Wait()

	notifs, err := s.GetNotifications(ctx, store.SubscriberTypeUser, userID, false)
	require.NoError(t, err)
	require.Len(t, notifs, 1)
	assert.Equal(t, store.NotificationKindBudgetThreshold, notifs[0].Kind)
	assert.Equal(t, store.NotificationStatusBudgetWarn50, notifs[0].Status)

	// Concurrent duplicate hook invocations for 80% -> CAS dedup ensures exactly 1 notification.
	ev2 := ingestTestTokens(t, s, projID, tbStrPtr(userID), now, 300, false) // 850/1000
	eval.EvaluateIngestedEvents(ctx, []*store.UsageEvent{ev2})
	h.Wait()

	// Also race 6 direct OnThresholdCrossing calls for the same 80% crossing -> still 0 extra sends.
	dayStart, dayEnd := utcDayWindow(now)
	stRow, err := s.GetUsageBudgetState(ctx, store.UsageBudgetStateKey{
		LimitDefinitionID: userDayDef.ID,
		ScopeKind:         store.UsageScopeKindUser,
		ScopeID:           userID,
		WindowStartUTC:    dayStart,
	})
	require.NoError(t, err)
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			h.OnThresholdCrossing(ctx, BudgetThresholdCrossing{
				StateID:        stRow.ID,
				LimitName:      store.LimitLLMTokensPerUserDay,
				LimitDefID:     userDayDef.ID,
				ScopeKind:      store.UsageScopeKindUser,
				ScopeID:        userID,
				WindowStartUTC: dayStart,
				WindowEndUTC:   dayEnd,
				PrevState:      store.UsageBudgetStateWarn,
				NewState:       store.UsageBudgetStateWarn,
				CrossedBits:    store.UsageBudgetThresholdBit80,
				Consumed:       850,
				Cap:            1000,
				TokenAction:    store.TokenActionPauseNew,
				StateVersion:   stRow.StateVersion,
			})
		}()
	}
	wg.Wait()
	h.Wait()

	notifs, err = s.GetNotifications(ctx, store.SubscriberTypeUser, userID, false)
	require.NoError(t, err)
	require.Len(t, notifs, 2)

	// Cap raise (1000 -> 2000): 850/2000 = 42.5% -> A2 re-eval clears 50% and 80% bits.
	binding.Value = 2000
	binding, err = s.UpdateEntitlementBinding(ctx, binding)
	require.NoError(t, err)
	eval.ReevaluateAfterEntitlementChange(ctx, userDayDef, binding)
	h.Wait()

	// Re-cross 50% under new cap (850 + 200 = 1050/2000) -> notifies again!
	ev3 := ingestTestTokens(t, s, projID, tbStrPtr(userID), now, 200, false)
	eval.EvaluateIngestedEvents(ctx, []*store.UsageEvent{ev3})
	h.Wait()

	notifs, err = s.GetNotifications(ctx, store.SubscriberTypeUser, userID, false)
	require.NoError(t, err)
	require.Len(t, notifs, 3, "re-crossing after cap raise must notify again")

	// Cross 100% (1050 + 1000 = 2050/2000) -> 4th notification.
	ev4 := ingestTestTokens(t, s, projID, tbStrPtr(userID), now, 1000, false)
	eval.EvaluateIngestedEvents(ctx, []*store.UsageEvent{ev4})
	h.Wait()

	notifs, err = s.GetNotifications(ctx, store.SubscriberTypeUser, userID, false)
	require.NoError(t, err)
	require.Len(t, notifs, 4)

	// Admin override does NOT clear thresholds_notified; after override expires, no re-notification!
	stRow, err = s.GetUsageBudgetState(ctx, store.UsageBudgetStateKey{
		LimitDefinitionID: userDayDef.ID,
		ScopeKind:         store.UsageScopeKindUser,
		ScopeID:           userID,
		WindowStartUTC:    dayStart,
	})
	require.NoError(t, err)
	overrideUntil := now.Add(1 * time.Hour)
	_, err = eval.OverrideBudgetState(ctx, stRow, &overrideUntil, stRow.StateVersion)
	require.NoError(t, err)

	// Advance clock past override expiry and ingest 10 more tokens -> state returns to exhausted, NO new notification.
	later := now.Add(2 * time.Hour)
	eval.nowFn = func() time.Time { return later }
	h.nowFn = func() time.Time { return later }
	ev5 := ingestTestTokens(t, s, projID, tbStrPtr(userID), later, 10, false)
	eval.EvaluateIngestedEvents(ctx, []*store.UsageEvent{ev5})
	h.Wait()

	notifs, err = s.GetNotifications(ctx, store.SubscriberTypeUser, userID, false)
	require.NoError(t, err)
	assert.Len(t, notifs, 4, "override expiry must not re-notify when thresholds_notified bit is already set")
}

func TestBudgetBreach_RecipientsPerScopeKind(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	srv, s, h, _, _ := setupBudgetBreachServer(t, now)
	eval := srv.TokenBudgetEvaluator()

	// Create users.
	mkUser := func(email string) string {
		u := &store.User{
			ID: uuid.NewString(), Email: email, DisplayName: email,
			Role: store.UserRoleMember, Status: store.UserStatusActive,
		}
		require.NoError(t, s.CreateUser(ctx, u))
		return u.ID
	}
	projOwner := mkUser("powner@example.com")
	projAdmin := mkUser("padmin@example.com")
	projMember := mkUser("pmember@example.com")
	grpOwner := mkUser("gowner@example.com")
	grpAdmin := mkUser("gadmin@example.com")
	grpPlain := mkUser("gplain@example.com")
	grpNestedUser := mkUser("gnested@example.com")

	// Project with owner, admin, member.
	projID := uuid.NewString()
	require.NoError(t, s.CreateProject(ctx, &store.Project{ID: projID, Name: "p-recip", Slug: "p-recip"}))
	bindProjRole := func(uid, roleName string) {
		roleDef, err := s.GetRoleDefinitionByName(ctx, roleName, store.RoleScopeProject)
		require.NoError(t, err)
		_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
			ID:               uuid.NewString(),
			RoleDefinitionID: roleDef.ID,
			PrincipalType:    store.PolicyPrincipalTypeUser,
			PrincipalID:      uid,
			ScopeType:        store.RoleScopeProject,
			ScopeID:          projID,
		})
		require.NoError(t, err)
	}
	bindProjRole(projOwner, store.ProjectRoleOwner)
	bindProjRole(projAdmin, store.ProjectRoleAdmin)
	bindProjRole(projMember, store.ProjectRoleMember)

	projDayDef, err := s.GetLimitDefinitionByName(ctx, store.LimitLLMTokensPerProjectDay)
	require.NoError(t, err)
	_, err = s.CreateEntitlementBinding(ctx, &store.EntitlementBinding{
		LimitDefinitionID: projDayDef.ID,
		SubjectType:       store.EntitlementSubjectSystemDefault,
		ScopeType:         store.QuotaScopeProject,
		ScopeID:           projID,
		Value:             1000,
	})
	require.NoError(t, err)

	// Project 50% crossing -> owner + admin notified, plain member NOT notified.
	evProj := ingestTestTokens(t, s, projID, nil, now, 600, false)
	eval.EvaluateIngestedEvents(ctx, []*store.UsageEvent{evProj})
	h.Wait()

	nOwner, err := s.GetNotifications(ctx, store.SubscriberTypeUser, projOwner, false)
	require.NoError(t, err)
	assert.Len(t, nOwner, 1)
	nAdmin, err := s.GetNotifications(ctx, store.SubscriberTypeUser, projAdmin, false)
	require.NoError(t, err)
	assert.Len(t, nAdmin, 1)
	nMember, err := s.GetNotifications(ctx, store.SubscriberTypeUser, projMember, false)
	require.NoError(t, err)
	assert.Empty(t, nMember)

	// Pooled group with owner, admin, plain member, and nested child group user.
	parentGrp := &store.Group{ID: uuid.NewString(), Name: "Parent Pool", Slug: "parent-pool", GroupType: store.GroupTypeExplicit}
	childGrp := &store.Group{ID: uuid.NewString(), Name: "Child Pool", Slug: "child-pool", GroupType: store.GroupTypeExplicit}
	require.NoError(t, s.CreateGroup(ctx, parentGrp))
	require.NoError(t, s.CreateGroup(ctx, childGrp))
	require.NoError(t, s.AddGroupMember(ctx, &store.GroupMember{GroupID: parentGrp.ID, MemberType: store.GroupMemberTypeUser, MemberID: grpOwner, Role: store.GroupMemberRoleOwner}))
	require.NoError(t, s.AddGroupMember(ctx, &store.GroupMember{GroupID: parentGrp.ID, MemberType: store.GroupMemberTypeUser, MemberID: grpAdmin, Role: store.GroupMemberRoleAdmin}))
	require.NoError(t, s.AddGroupMember(ctx, &store.GroupMember{GroupID: parentGrp.ID, MemberType: store.GroupMemberTypeUser, MemberID: grpPlain, Role: store.GroupMemberRoleMember}))
	require.NoError(t, s.AddGroupMember(ctx, &store.GroupMember{GroupID: parentGrp.ID, MemberType: store.GroupMemberTypeGroup, MemberID: childGrp.ID, Role: store.GroupMemberRoleMember}))
	require.NoError(t, s.AddGroupMember(ctx, &store.GroupMember{GroupID: childGrp.ID, MemberType: store.GroupMemberTypeUser, MemberID: grpNestedUser, Role: store.GroupMemberRoleMember}))

	// Verify recipient resolution directly for group soft (50%, 80%) vs hard (100%) + cap truncation.
	softRecip, err := h.resolveNotificationRecipients(ctx, BudgetThresholdCrossing{
		ScopeKind: store.UsageScopeKindGroup,
		ScopeID:   parentGrp.ID,
	}, 80)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{grpOwner, grpAdmin}, softRecip, "soft threshold notifies only group owner + admins")

	hardRecip, err := h.resolveNotificationRecipients(ctx, BudgetThresholdCrossing{
		ScopeKind: store.UsageScopeKindGroup,
		ScopeID:   parentGrp.ID,
	}, 100)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{grpOwner, grpAdmin, grpPlain, grpNestedUser}, hardRecip, "100% notifies owner, admin, plain and nested effective members")

	// Fan-out cap preserves owners + admins first and truncates excess.
	h.maxGroupNotifyRecipients = 3
	capped, err := h.resolveNotificationRecipients(ctx, BudgetThresholdCrossing{
		ScopeKind: store.UsageScopeKindGroup,
		ScopeID:   parentGrp.ID,
	}, 100)
	require.NoError(t, err)
	assert.Len(t, capped, 3)
	assert.Contains(t, capped, grpOwner)
	assert.Contains(t, capped, grpAdmin)
}

func createBudgetTestRunningAgent(
	t *testing.T,
	s store.Store,
	projID string,
	slug string,
	billingUserID *string,
	runID string,
	generation int,
	isShell bool,
	neverSuspend bool,
) *store.Agent {
	t.Helper()
	ctx := context.Background()
	a := &store.Agent{
		ID:              uuid.NewString(),
		Slug:            slug,
		Name:            slug,
		ProjectID:       projID,
		RuntimeBrokerID: "broker-1",
		Phase:           string(state.PhaseRunning),
		RunIntent:       store.RunIntentRunning,
		RunID:           runID,
		StateVersion:    1,
		AppliedConfig:   &store.AgentAppliedConfig{HarnessConfig: "claude"},
	}
	if isShell {
		a.HarnessConfig = "shell"
		a.AppliedConfig.HarnessConfig = "shell"
	}
	if neverSuspend {
		a.SuspendPolicy = store.SuspendPolicyNever
	}
	require.NoError(t, s.CreateAgent(ctx, a))
	_, err := s.SetAgentRunID(ctx, a.ID, runID, nil)
	require.NoError(t, err)
	_, err = s.EnsureRunAttribution(ctx, &store.RunAttribution{
		RunID:         runID,
		Generation:    generation,
		HubID:         "hub-test",
		ProjectID:     projID,
		AgentID:       a.ID,
		AgentSlug:     a.Slug,
		BillingUserID: billingUserID,
		Harness:       "claude",
	})
	require.NoError(t, err)
	return a
}

func TestBudgetBreach_SuspendAndPauseSweepAndReverify(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	srv, s, h, disp, _ := setupBudgetBreachServer(t, now)
	eval := srv.TokenBudgetEvaluator()

	// Ensure durableQueue is wired.
	require.NotNil(t, srv.durableQueue)

	adminUID := uuid.NewString()
	require.NoError(t, s.CreateUser(ctx, &store.User{
		ID: adminUID, Email: "padmin-sweep@example.com", DisplayName: "Admin", Role: store.UserRoleMember, Status: store.UserStatusActive,
	}))
	projID := uuid.NewString()
	require.NoError(t, s.CreateProject(ctx, &store.Project{ID: projID, Name: "p-sweep", Slug: "p-sweep"}))
	adminRole, err := s.GetRoleDefinitionByName(ctx, store.ProjectRoleAdmin, store.RoleScopeProject)
	require.NoError(t, err)
	_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
		ID:               uuid.NewString(),
		RoleDefinitionID: adminRole.ID,
		PrincipalType:    store.PolicyPrincipalTypeUser,
		PrincipalID:      adminUID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          projID,
	})
	require.NoError(t, err)

	// Create 4 running agents in the project:
	// 1. normal LLM agent (should be noticed + suspended)
	// 2. principal-less LLM agent (in scope for project budget -> should be noticed + suspended)
	// 3. shell agent (exempt per D8 -> untouched)
	// 4. never_suspend LLM agent (skipped per provisional D10, listed in exhausted notification)
	agentNormal := createBudgetTestRunningAgent(t, s, projID, "llm-normal", tbStrPtr(adminUID), "run-norm-1", 1, false, false)
	agentAnon := createBudgetTestRunningAgent(t, s, projID, "llm-anon", nil, "run-anon-1", 1, false, false)
	agentShell := createBudgetTestRunningAgent(t, s, projID, "shell-exempt", tbStrPtr(adminUID), "run-shell-1", 1, true, false)
	agentNever := createBudgetTestRunningAgent(t, s, projID, "llm-never", tbStrPtr(adminUID), "run-never-1", 1, false, true)

	projDayDef, err := s.GetLimitDefinitionByName(ctx, store.LimitLLMTokensPerProjectDay)
	require.NoError(t, err)
	_, err = s.CreateEntitlementBinding(ctx, &store.EntitlementBinding{
		LimitDefinitionID: projDayDef.ID,
		SubjectType:       store.EntitlementSubjectSystemDefault,
		ScopeType:         store.QuotaScopeProject,
		ScopeID:           projID,
		Value:             1000,
		TokenAction:       tbStrPtr(store.TokenActionSuspendAndPause),
	})
	require.NoError(t, err)

	// Trigger 100% exhaustion.
	ev := ingestTestTokens(t, s, projID, tbStrPtr(adminUID), now, 1200, false)
	eval.EvaluateIngestedEvents(ctx, []*store.UsageEvent{ev})
	h.Wait()

	// Running-agent notices sent only to normal + anon (not shell, not never_suspend).
	assert.ElementsMatch(t, []string{agentNormal.ID, agentAnon.ID}, disp.MessagedIDs())

	// D10: never_suspend agent counted and listed in exhausted notification.
	assert.Equal(t, int64(1), h.NeverSuspendSkipped())
	notifs, err := s.GetNotifications(ctx, store.SubscriberTypeUser, adminUID, false)
	require.NoError(t, err)
	require.Len(t, notifs, 1)
	assert.Contains(t, notifs[0].Message, "not suspended (never_suspend): llm-never")

	// Advance clock past grace period and claim/process queued durablequeue items.
	afterGrace := now.Add(h.gracePeriod + time.Second)
	h.nowFn = func() time.Time { return afterGrace }
	eval.nowFn = func() time.Time { return afterGrace }

	dqs, ok := s.(store.DurableQueueStore)
	require.True(t, ok)
	items, err := dqs.ClaimDurableItems(ctx, usageBudgetSuspendQueueKind, "test-hub", afterGrace, afterGrace.Add(time.Minute), 10, 0)
	require.NoError(t, err)
	require.Len(t, items, 2)

	for _, it := range items {
		dqItem := durablequeue.Item{
			Seq:       it.Seq,
			Kind:      it.Kind,
			DedupKey:  it.DedupKey,
			Payload:   it.Payload,
			NotBefore: it.NotBefore,
		}
		require.NoError(t, h.HandleSuspendQueueItem(ctx, dqItem))
		// Processing the same item a second time is idempotent (agent already suspended).
		require.NoError(t, h.HandleSuspendQueueItem(ctx, dqItem))
	}

	assert.ElementsMatch(t, []string{agentNormal.ID, agentAnon.ID}, disp.StoppedIDs())

	gotNormal, err := s.GetAgent(ctx, agentNormal.ID)
	require.NoError(t, err)
	assert.Equal(t, string(state.PhaseSuspended), gotNormal.Phase)
	assert.Equal(t, string(state.SuspendReasonBudgetExhausted), gotNormal.SuspendReason)

	gotAnon, err := s.GetAgent(ctx, agentAnon.ID)
	require.NoError(t, err)
	assert.Equal(t, string(state.PhaseSuspended), gotAnon.Phase)
	assert.Equal(t, string(state.SuspendReasonBudgetExhausted), gotAnon.SuspendReason)

	gotShell, err := s.GetAgent(ctx, agentShell.ID)
	require.NoError(t, err)
	assert.Equal(t, string(state.PhaseRunning), gotShell.Phase)

	gotNever, err := s.GetAgent(ctx, agentNever.ID)
	require.NoError(t, err)
	assert.Equal(t, string(state.PhaseRunning), gotNever.Phase)
}

func TestBudgetBreach_SuspendReverifySkips(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	dayStart, dayEnd := utcDayWindow(now)

	cases := []struct {
		name           string
		payloadGen     int
		agentGen       int
		setup          func(t *testing.T, srv *Server, s store.Store, h *BudgetBreachHandler, binding *store.EntitlementBinding, stRow *store.UsageBudgetState, agent *store.Agent)
		wantSkippedCnt int64
	}{
		{
			// O2: OverrideUntil active while State remains exhausted and
			// consumed=1200 >= cap=1000, independently pinning the OverrideUntil
			// re-check (defeating a mutant that removes the OverrideUntil guard).
			name:       "override_added_during_grace",
			payloadGen: 1,
			agentGen:   1,
			setup: func(t *testing.T, _ *Server, s store.Store, _ *BudgetBreachHandler, _ *store.EntitlementBinding, stRow *store.UsageBudgetState, _ *store.Agent) {
				until := now.Add(2 * time.Hour)
				cand := *stRow
				cand.State = store.UsageBudgetStateExhausted
				cand.ConsumedAtEval = 1200
				cand.OverrideUntil = &until
				_, err := s.CompareAndSwapUsageBudgetState(ctx, stRow.StateVersion, &cand)
				require.NoError(t, err)
			},
		},
		{
			// O2: state lowered to ok with OverrideUntil=nil and consumed=1200 >= cap=1000,
			// independently pinning the row.State != exhausted re-check.
			name:       "state_lowered_without_override",
			payloadGen: 1,
			agentGen:   1,
			setup: func(t *testing.T, _ *Server, s store.Store, _ *BudgetBreachHandler, _ *store.EntitlementBinding, stRow *store.UsageBudgetState, _ *store.Agent) {
				cand := *stRow
				cand.State = store.UsageBudgetStateOK
				cand.OverrideUntil = nil
				cand.ConsumedAtEval = 1200
				_, err := s.CompareAndSwapUsageBudgetState(ctx, stRow.StateVersion, &cand)
				require.NoError(t, err)
			},
		},
		{
			name:       "cap_raised_during_grace",
			payloadGen: 1,
			agentGen:   1,
			setup: func(t *testing.T, _ *Server, s store.Store, _ *BudgetBreachHandler, binding *store.EntitlementBinding, _ *store.UsageBudgetState, _ *store.Agent) {
				binding.Value = 5000
				_, err := s.UpdateEntitlementBinding(ctx, binding)
				require.NoError(t, err)
			},
		},
		{
			// O2: cap changed from 1000 to 1100 while consumed=1200 still >= 1100,
			// independently pinning the capNow != payload.Cap policy-revision check.
			name:       "cap_changed_still_exceeded",
			payloadGen: 1,
			agentGen:   1,
			setup: func(t *testing.T, _ *Server, s store.Store, _ *BudgetBreachHandler, binding *store.EntitlementBinding, _ *store.UsageBudgetState, _ *store.Agent) {
				binding.Value = 1100
				_, err := s.UpdateEntitlementBinding(ctx, binding)
				require.NoError(t, err)
			},
		},
		{
			name:       "action_changed_to_pause_new",
			payloadGen: 1,
			agentGen:   1,
			setup: func(t *testing.T, _ *Server, s store.Store, _ *BudgetBreachHandler, binding *store.EntitlementBinding, _ *store.UsageBudgetState, _ *store.Agent) {
				binding.TokenAction = tbStrPtr(store.TokenActionPauseNew)
				_, err := s.UpdateEntitlementBinding(ctx, binding)
				require.NoError(t, err)
			},
		},
		{
			name:       "window_rolled_over",
			payloadGen: 1,
			agentGen:   1,
			setup: func(t *testing.T, _ *Server, _ store.Store, h *BudgetBreachHandler, _ *store.EntitlementBinding, _ *store.UsageBudgetState, _ *store.Agent) {
				h.nowFn = func() time.Time { return dayEnd.Add(time.Minute) }
			},
		},
		{
			name:       "agent_restarted_new_run_id",
			payloadGen: 1,
			agentGen:   1,
			setup: func(t *testing.T, _ *Server, s store.Store, _ *BudgetBreachHandler, _ *store.EntitlementBinding, _ *store.UsageBudgetState, agent *store.Agent) {
				_, err := s.SetAgentRunID(ctx, agent.ID, "run-replacement-2", nil)
				require.NoError(t, err)
			},
		},
		{
			// O2/O4: same run_id but generation changed -> independently pins generation check.
			name:       "generation_changed_same_run_id",
			payloadGen: 1,
			agentGen:   2,
			setup: func(_ *testing.T, _ *Server, _ store.Store, _ *BudgetBreachHandler, _ *store.EntitlementBinding, _ *store.UsageBudgetState, _ *store.Agent) {
			},
		},
		{
			// O4: never_suspend set after enqueue -> dispatch-time skip.
			name:       "never_suspend_set_after_enqueue",
			payloadGen: 1,
			agentGen:   1,
			setup: func(t *testing.T, _ *Server, s store.Store, _ *BudgetBreachHandler, _ *store.EntitlementBinding, _ *store.UsageBudgetState, agent *store.Agent) {
				changed, err := s.SetAgentSuspendPolicy(ctx, agent.ID, store.SuspendPolicyNever)
				require.NoError(t, err)
				require.True(t, changed)
			},
			wantSkippedCnt: 1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, s, h, disp, _ := setupBudgetBreachServer(t, now)
			projID := uuid.NewString()
			require.NoError(t, s.CreateProject(ctx, &store.Project{ID: projID, Name: "p-" + tc.name, Slug: "p-" + tc.name}))
			agent := createBudgetTestRunningAgent(t, s, projID, "worker-"+tc.name, nil, "run-orig-1", tc.agentGen, false, false)

			// Seed real counter rows (1200 tokens) so consumed stays >= cap on re-evaluation/override.
			_ = ingestTestTokens(t, s, projID, nil, now, 1200, false)

			dayDef, err := s.GetLimitDefinitionByName(ctx, store.LimitLLMTokensPerProjectDay)
			require.NoError(t, err)
			binding, err := s.CreateEntitlementBinding(ctx, &store.EntitlementBinding{
				LimitDefinitionID: dayDef.ID,
				SubjectType:       store.EntitlementSubjectSystemDefault,
				ScopeType:         store.QuotaScopeProject,
				ScopeID:           projID,
				Value:             1000,
				TokenAction:       tbStrPtr(store.TokenActionSuspendAndPause),
			})
			require.NoError(t, err)

			stRow, err := s.CreateUsageBudgetState(ctx, &store.UsageBudgetState{
				LimitDefinitionID: dayDef.ID,
				ScopeKind:         store.UsageScopeKindProject,
				ScopeID:           projID,
				WindowStartUTC:    dayStart,
				WindowEndUTC:      dayEnd,
				State:             store.UsageBudgetStateExhausted,
				ConsumedAtEval:    1200,
				CapAtEval:         1000,
				StateVersion:      1,
			})
			require.NoError(t, err)

			payload := BudgetSuspendPayload{
				CrossingID:     fmt.Sprintf("%s:%d", stRow.ID, stRow.StateVersion),
				StateID:        stRow.ID,
				LimitName:      store.LimitLLMTokensPerProjectDay,
				LimitDefID:     dayDef.ID,
				ScopeKind:      store.UsageScopeKindProject,
				ScopeID:        projID,
				WindowStartUTC: dayStart,
				WindowEndUTC:   dayEnd,
				Cap:            1000,
				TokenAction:    store.TokenActionSuspendAndPause,
				AgentID:        agent.ID,
				RunID:          "run-orig-1",
				Generation:     tc.payloadGen,
			}
			raw, err := json.Marshal(payload)
			require.NoError(t, err)

			tc.setup(t, srv, s, h, binding, stRow, agent)

			require.NoError(t, h.HandleSuspendQueueItem(ctx, durablequeue.Item{
				Kind:    usageBudgetSuspendQueueKind,
				Payload: raw,
			}))
			assert.Empty(t, disp.StoppedIDs(), "agent must not be suspended when %s", tc.name)
			if tc.wantSkippedCnt > 0 {
				assert.Equal(t, tc.wantSkippedCnt, h.NeverSuspendSkipped())
			}
			got, err := s.GetAgent(ctx, agent.ID)
			require.NoError(t, err)
			assert.Equal(t, string(state.PhaseRunning), got.Phase)
		})
	}
}

func TestBudgetBreach_AnalyticsEventAndOTelGauge(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	srv, s, h, _, sink := setupBudgetBreachServer(t, now)
	eval := srv.TokenBudgetEvaluator()

	projID := uuid.NewString()
	require.NoError(t, s.CreateProject(ctx, &store.Project{ID: projID, Name: "p-obs", Slug: "p-obs"}))
	dayDef, err := s.GetLimitDefinitionByName(ctx, store.LimitLLMTokensPerProjectDay)
	require.NoError(t, err)
	_, err = s.CreateEntitlementBinding(ctx, &store.EntitlementBinding{
		LimitDefinitionID: dayDef.ID,
		SubjectType:       store.EntitlementSubjectSystemDefault,
		ScopeType:         store.QuotaScopeProject,
		ScopeID:           projID,
		Value:             1000,
		TokenAction:       tbStrPtr(store.TokenActionPauseNew),
	})
	require.NoError(t, err)

	// Cross 100% -> usage.budget analytics event emitted.
	ev := ingestTestTokens(t, s, projID, nil, now, 1100, false)
	eval.EvaluateIngestedEvents(ctx, []*store.UsageEvent{ev})
	h.Wait()

	events := sink.Events(t)
	require.Len(t, events, 1)
	assert.Equal(t, telemetrycontract.EventTypeUsageBudget, events[0].EventType)
	assert.Equal(t, store.LimitLLMTokensPerProjectDay, events[0].LimitName)
	assert.Equal(t, store.UsageScopeKindProject, events[0].ScopeKind)
	assert.Equal(t, projID, events[0].ScopeID)
	assert.Equal(t, 100, events[0].ThresholdPct)
	assert.Equal(t, store.UsageBudgetStateExhausted, events[0].NewState)

	// Register UsageOTelMetrics and collect scion_hub_budget_state gauge (D11).
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = mp.Shutdown(context.Background()) })

	require.NoError(t, srv.RegisterUsageOTelMetrics(mp, withUsageOTelClock(func() time.Time { return now }), withUsageOTelCacheTTL(0)))
	t.Cleanup(func() { _ = srv.UsageOTelMetrics().Close() })

	rm := collectUsageOTelMetrics(t, reader)
	m := findUsageOTelMetric(rm, MetricHubBudgetState)
	require.NotNil(t, m, "expected %s gauge metric", MetricHubBudgetState)
	gauge, ok := m.Data.(metricdata.Gauge[int64])
	require.True(t, ok)
	require.Len(t, gauge.DataPoints, 1)
	assert.Equal(t, int64(1), gauge.DataPoints[0].Value)
	attrs := usageOTelAttrMap(gauge.DataPoints[0].Attributes)
	assert.Equal(t, store.UsageScopeKindProject, attrs["scope_kind"])
	assert.Equal(t, store.LimitLLMTokensPerProjectDay, attrs["limit"])
	assert.Equal(t, store.UsageBudgetStateExhausted, attrs["state"])

	// When tokenomics.token_budgets is disabled, gauge emits no data points.
	setBudgetBreachTestExperiments(t, srv, true, false, true)
	rmOff := collectUsageOTelMetrics(t, reader)
	assert.Nil(t, findUsageOTelMetric(rmOff, MetricHubBudgetState))
}

func TestBudgetBreach_ExperimentOffNoOp(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	srv, s, h, disp, sink := setupBudgetBreachServer(t, now)
	setBudgetBreachTestExperiments(t, srv, true, false, true)

	projID := uuid.NewString()
	require.NoError(t, s.CreateProject(ctx, &store.Project{ID: projID, Name: "p-off", Slug: "p-off"}))
	_ = createBudgetTestRunningAgent(t, s, projID, "worker-off", nil, "run-off-1", 1, false, false)

	dayDef, err := s.GetLimitDefinitionByName(ctx, store.LimitLLMTokensPerProjectDay)
	require.NoError(t, err)
	_, err = s.CreateEntitlementBinding(ctx, &store.EntitlementBinding{
		LimitDefinitionID: dayDef.ID,
		SubjectType:       store.EntitlementSubjectSystemDefault,
		ScopeType:         store.QuotaScopeProject,
		ScopeID:           projID,
		Value:             1000,
		TokenAction:       tbStrPtr(store.TokenActionSuspendAndPause),
	})
	require.NoError(t, err)

	ev := ingestTestTokens(t, s, projID, nil, now, 1500, false)
	srv.TokenBudgetEvaluator().EvaluateIngestedEvents(ctx, []*store.UsageEvent{ev})
	h.Wait()

	assert.Empty(t, sink.Events(t))
	assert.Empty(t, disp.MessagedIDs())
	assert.Empty(t, disp.StoppedIDs())
}

// TestBudgetBreach_HangingNoticesDoNotDropEnqueuesOrNotifications pins R1:
// with N >= 7 running agents and a broker dispatcher that hangs on
// DispatchAgentMessage, ALL durable suspend items are enqueued and the
// exhausted notification is written. Also verifies that a cancelled caller
// context passed to OnThresholdCrossing does not drop enqueues or notifications.
func TestBudgetBreach_HangingNoticesDoNotDropEnqueuesOrNotifications(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	srv, s, h, disp, _ := setupBudgetBreachServer(t, now)
	disp.hangMessages = true
	h.noticeTimeout = 40 * time.Millisecond

	adminUID := uuid.NewString()
	require.NoError(t, s.CreateUser(ctx, &store.User{
		ID: adminUID, Email: "hang-admin@example.com", DisplayName: "Admin", Role: store.UserRoleMember, Status: store.UserStatusActive,
	}))
	projID := uuid.NewString()
	require.NoError(t, s.CreateProject(ctx, &store.Project{ID: projID, Name: "p-hang", Slug: "p-hang"}))
	adminRole, err := s.GetRoleDefinitionByName(ctx, store.ProjectRoleAdmin, store.RoleScopeProject)
	require.NoError(t, err)
	_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
		ID:               uuid.NewString(),
		RoleDefinitionID: adminRole.ID,
		PrincipalType:    store.PolicyPrincipalTypeUser,
		PrincipalID:      adminUID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          projID,
	})
	require.NoError(t, err)

	const numAgents = 8
	for i := 0; i < numAgents; i++ {
		_ = createBudgetTestRunningAgent(t, s, projID, fmt.Sprintf("hang-worker-%d", i), tbStrPtr(adminUID), fmt.Sprintf("run-hang-%d", i), 1, false, false)
	}

	dayDef, err := s.GetLimitDefinitionByName(ctx, store.LimitLLMTokensPerProjectDay)
	require.NoError(t, err)
	_, err = s.CreateEntitlementBinding(ctx, &store.EntitlementBinding{
		LimitDefinitionID: dayDef.ID,
		SubjectType:       store.EntitlementSubjectSystemDefault,
		ScopeType:         store.QuotaScopeProject,
		ScopeID:           projID,
		Value:             1000,
		TokenAction:       tbStrPtr(store.TokenActionSuspendAndPause),
	})
	require.NoError(t, err)

	// Pass an already-cancelled caller context to verify OnThresholdCrossing detaches cleanly.
	ev := ingestTestTokens(t, s, projID, tbStrPtr(adminUID), now, 1500, false)
	srv.TokenBudgetEvaluator().EvaluateIngestedEvents(ctx, []*store.UsageEvent{ev})
	h.Wait()

	// All 8 suspend items must be durably enqueued despite hanging DispatchAgentMessage.
	dqs, ok := s.(store.DurableQueueStore)
	require.True(t, ok)
	afterGrace := now.Add(h.gracePeriod + time.Second)
	items, err := dqs.ClaimDurableItems(ctx, usageBudgetSuspendQueueKind, "test-hub", afterGrace, afterGrace.Add(time.Minute), 20, 0)
	require.NoError(t, err)
	assert.Len(t, items, numAgents, "all %d running agents must have durable suspend items even when notices hang", numAgents)

	// Exhausted notification must be claimed and written to the admin.
	notifs, err := s.GetNotifications(ctx, store.SubscriberTypeUser, adminUID, false)
	require.NoError(t, err)
	require.Len(t, notifs, 1, "exhausted notification must be written despite hanging notices")
	assert.Equal(t, store.NotificationStatusBudgetExhausted, notifs[0].Status)

	// Also verify direct OnThresholdCrossing with a cancelled caller ctx still succeeds on a second project.
	proj2 := uuid.NewString()
	require.NoError(t, s.CreateProject(ctx, &store.Project{ID: proj2, Name: "p-cancel", Slug: "p-cancel"}))
	_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
		ID:               uuid.NewString(),
		RoleDefinitionID: adminRole.ID,
		PrincipalType:    store.PolicyPrincipalTypeUser,
		PrincipalID:      adminUID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          proj2,
	})
	require.NoError(t, err)
	dayStart, dayEnd := utcDayWindow(now)
	st2, err := s.CreateUsageBudgetState(ctx, &store.UsageBudgetState{
		LimitDefinitionID: dayDef.ID,
		ScopeKind:         store.UsageScopeKindProject,
		ScopeID:           proj2,
		WindowStartUTC:    dayStart,
		WindowEndUTC:      dayEnd,
		State:             store.UsageBudgetStateExhausted,
		ConsumedAtEval:    1200,
		CapAtEval:         1000,
		StateVersion:      1,
	})
	require.NoError(t, err)
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	h.OnThresholdCrossing(cancelledCtx, BudgetThresholdCrossing{
		StateID:        st2.ID,
		LimitName:      store.LimitLLMTokensPerProjectDay,
		LimitDefID:     dayDef.ID,
		ScopeKind:      store.UsageScopeKindProject,
		ScopeID:        proj2,
		WindowStartUTC: dayStart,
		WindowEndUTC:   dayEnd,
		PrevState:      "",
		NewState:       store.UsageBudgetStateExhausted,
		CrossedBits:    store.UsageBudgetThresholdBit100,
		Consumed:       1200,
		Cap:            1000,
		TokenAction:    store.TokenActionPauseNew,
		StateVersion:   1,
	})
	h.Wait()
	notifs2, err := s.GetNotifications(ctx, store.SubscriberTypeUser, adminUID, false)
	require.NoError(t, err)
	assert.Len(t, notifs2, 2, "cancelled caller ctx must not drop detached threshold notification")
}

// TestBudgetBreach_CannotSuspendAgentsSkippedAndListed pins R2:
// managed-runtime agents and harnesses with Resume.Support == SupportNo are
// skipped during suspend_and_pause sweeps, counted, listed as
// "not suspended (cannot suspend)" in the exhausted notification, and refused
// at dispatch time if enqueued.
func TestBudgetBreach_CannotSuspendAgentsSkippedAndListed(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	srv, s, h, disp, _ := setupBudgetBreachServer(t, now)
	eval := srv.TokenBudgetEvaluator()

	adminUID := uuid.NewString()
	require.NoError(t, s.CreateUser(ctx, &store.User{
		ID: adminUID, Email: "r2-admin@example.com", DisplayName: "Admin", Role: store.UserRoleMember, Status: store.UserStatusActive,
	}))
	projID := uuid.NewString()
	require.NoError(t, s.CreateProject(ctx, &store.Project{ID: projID, Name: "p-r2", Slug: "p-r2"}))
	adminRole, err := s.GetRoleDefinitionByName(ctx, store.ProjectRoleAdmin, store.RoleScopeProject)
	require.NoError(t, err)
	_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
		ID:               uuid.NewString(),
		RoleDefinitionID: adminRole.ID,
		PrincipalType:    store.PolicyPrincipalTypeUser,
		PrincipalID:      adminUID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          projID,
	})
	require.NoError(t, err)

	// 1. Normal resumable agent (claude).
	agentResumable := createBudgetTestRunningAgent(t, s, projID, "resumable-claude", tbStrPtr(adminUID), "run-res-1", 1, false, false)

	// 2. Managed-runtime agent (cannot suspend).
	agentManaged := createBudgetTestRunningAgent(t, s, projID, "managed-rt", tbStrPtr(adminUID), "run-mgr-1", 1, false, false)
	agentManaged.Runtime = ManagedRuntimePrefix + "cloudrun"
	require.NoError(t, s.UpdateAgent(ctx, agentManaged))

	// 3. Generic harness agent (Resume.Support == api.SupportNo).
	agentNoResume := createBudgetTestRunningAgent(t, s, projID, "generic-no-resume", tbStrPtr(adminUID), "run-gen-1", 1, false, false)
	agentNoResume.HarnessConfig = "generic"
	agentNoResume.AppliedConfig = &store.AgentAppliedConfig{
		HarnessConfig: "generic",
	}
	require.NoError(t, s.UpdateAgent(ctx, agentNoResume))

	dayDef, err := s.GetLimitDefinitionByName(ctx, store.LimitLLMTokensPerProjectDay)
	require.NoError(t, err)
	_, err = s.CreateEntitlementBinding(ctx, &store.EntitlementBinding{
		LimitDefinitionID: dayDef.ID,
		SubjectType:       store.EntitlementSubjectSystemDefault,
		ScopeType:         store.QuotaScopeProject,
		ScopeID:           projID,
		Value:             1000,
		TokenAction:       tbStrPtr(store.TokenActionSuspendAndPause),
	})
	require.NoError(t, err)

	ev := ingestTestTokens(t, s, projID, tbStrPtr(adminUID), now, 1200, false)
	eval.EvaluateIngestedEvents(ctx, []*store.UsageEvent{ev})
	h.Wait()

	// Only the resumable agent received a notice and durable suspend item.
	assert.Equal(t, []string{agentResumable.ID}, disp.MessagedIDs())
	assert.Equal(t, int64(2), h.CannotSuspendSkipped())

	notifs, err := s.GetNotifications(ctx, store.SubscriberTypeUser, adminUID, false)
	require.NoError(t, err)
	require.Len(t, notifs, 1)
	assert.Contains(t, notifs[0].Message, "not suspended (cannot suspend): generic-no-resume, managed-rt")

	// Also verify dispatch-time guard refuses managed-runtime agent if enqueued directly.
	dayStart, dayEnd := utcDayWindow(now)
	stRow, err := s.GetUsageBudgetState(ctx, store.UsageBudgetStateKey{
		LimitDefinitionID: dayDef.ID, ScopeKind: store.UsageScopeKindProject, ScopeID: projID, WindowStartUTC: dayStart,
	})
	require.NoError(t, err)
	rawManaged, err := json.Marshal(BudgetSuspendPayload{
		CrossingID:     fmt.Sprintf("%s:%d", stRow.ID, stRow.StateVersion),
		StateID:        stRow.ID,
		LimitName:      store.LimitLLMTokensPerProjectDay,
		LimitDefID:     dayDef.ID,
		ScopeKind:      store.UsageScopeKindProject,
		ScopeID:        projID,
		WindowStartUTC: dayStart,
		WindowEndUTC:   dayEnd,
		Cap:            1000,
		TokenAction:    store.TokenActionSuspendAndPause,
		AgentID:        agentManaged.ID,
		RunID:          "run-mgr-1",
		Generation:     1,
	})
	require.NoError(t, err)
	require.NoError(t, h.HandleSuspendQueueItem(ctx, durablequeue.Item{Kind: usageBudgetSuspendQueueKind, Payload: rawManaged}))
	assert.Empty(t, disp.StoppedIDs())
	gotManaged, err := s.GetAgent(ctx, agentManaged.ID)
	require.NoError(t, err)
	assert.Equal(t, string(state.PhaseRunning), gotManaged.Phase)
}

// TestBudgetBreach_LiveExperimentEnableDrainsSuspend pins R3:
// starting the drainer while tokenomics.token_budgets is OFF, then enabling it
// live without restarting the server, drains usage.budget_suspend and suspends
// the running agent end-to-end.
func TestBudgetBreach_LiveExperimentEnableDrainsSuspend(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	srv, s := testServer(t)
	// Start with token_budgets OFF!
	setBudgetBreachTestExperiments(t, srv, true, false, true)

	disp := newBudgetTestDispatcher()
	srv.SetDispatcher(disp)

	h := srv.BudgetBreachHandler()
	require.NotNil(t, h)
	h.gracePeriod = 10 * time.Millisecond
	h.drainerPollInterval = 20 * time.Millisecond

	// Start drainer while experiment is OFF (R3: must start unconditionally).
	srv.startBudgetSuspendDrainer(ctx)
	t.Cleanup(func() { srv.stopBudgetSuspendDrainer(context.Background()) })

	// Enable token_budgets LIVE (no restart).
	setBudgetBreachTestExperiments(t, srv, true, true, true)
	srv.reconcileTokenBudgets(ctx)

	projID := uuid.NewString()
	require.NoError(t, s.CreateProject(ctx, &store.Project{ID: projID, Name: "p-live", Slug: "p-live"}))
	agent := createBudgetTestRunningAgent(t, s, projID, "live-worker", nil, "run-live-1", 1, false, false)

	dayDef, err := s.GetLimitDefinitionByName(ctx, store.LimitLLMTokensPerProjectDay)
	require.NoError(t, err)
	_, err = s.CreateEntitlementBinding(ctx, &store.EntitlementBinding{
		LimitDefinitionID: dayDef.ID,
		SubjectType:       store.EntitlementSubjectSystemDefault,
		ScopeType:         store.QuotaScopeProject,
		ScopeID:           projID,
		Value:             1000,
		TokenAction:       tbStrPtr(store.TokenActionSuspendAndPause),
	})
	require.NoError(t, err)

	ev := ingestTestTokens(t, s, projID, nil, now, 1200, false)
	srv.TokenBudgetEvaluator().EvaluateIngestedEvents(ctx, []*store.UsageEvent{ev})
	h.Wait()

	require.Eventually(t, func() bool {
		got, err := s.GetAgent(ctx, agent.ID)
		return err == nil &&
			got.Phase == string(state.PhaseSuspended) &&
			got.SuspendReason == string(state.SuspendReasonBudgetExhausted)
	}, 5*time.Second, 25*time.Millisecond, "drainer started with experiment OFF must drain after live enable")
}

// TestBudgetBreach_NeverSuspendExperimentOffSuspendsNormally pins O1:
// when experiments.NeverSuspend is OFF, an agent with suspend_policy=never is
// NOT skipped by sweep, dispatch re-check, or store intent guard.
func TestBudgetBreach_NeverSuspendExperimentOffSuspendsNormally(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	srv, s, h, disp, _ := setupBudgetBreachServer(t, now)
	// Disable NeverSuspend experiment!
	setBudgetBreachTestExperiments(t, srv, true, true, false)

	projID := uuid.NewString()
	require.NoError(t, s.CreateProject(ctx, &store.Project{ID: projID, Name: "p-ns-off", Slug: "p-ns-off"}))
	agent := createBudgetTestRunningAgent(t, s, projID, "ns-off-worker", nil, "run-nsoff-1", 1, false, true)

	dayDef, err := s.GetLimitDefinitionByName(ctx, store.LimitLLMTokensPerProjectDay)
	require.NoError(t, err)
	_, err = s.CreateEntitlementBinding(ctx, &store.EntitlementBinding{
		LimitDefinitionID: dayDef.ID,
		SubjectType:       store.EntitlementSubjectSystemDefault,
		ScopeType:         store.QuotaScopeProject,
		ScopeID:           projID,
		Value:             1000,
		TokenAction:       tbStrPtr(store.TokenActionSuspendAndPause),
	})
	require.NoError(t, err)

	ev := ingestTestTokens(t, s, projID, nil, now, 1200, false)
	srv.TokenBudgetEvaluator().EvaluateIngestedEvents(ctx, []*store.UsageEvent{ev})
	h.Wait()

	assert.Equal(t, int64(0), h.NeverSuspendSkipped())
	dqs, ok := s.(store.DurableQueueStore)
	require.True(t, ok)
	afterGrace := now.Add(h.gracePeriod + time.Second)
	h.nowFn = func() time.Time { return afterGrace }
	items, err := dqs.ClaimDurableItems(ctx, usageBudgetSuspendQueueKind, "test-hub", afterGrace, afterGrace.Add(time.Minute), 10, 0)
	require.NoError(t, err)
	require.Len(t, items, 1)

	require.NoError(t, h.HandleSuspendQueueItem(ctx, durablequeue.Item{
		Seq: items[0].Seq, Kind: items[0].Kind, DedupKey: items[0].DedupKey, Payload: items[0].Payload, NotBefore: items[0].NotBefore,
	}))
	assert.Equal(t, []string{agent.ID}, disp.StoppedIDs())
	got, err := s.GetAgent(ctx, agent.ID)
	require.NoError(t, err)
	assert.Equal(t, string(state.PhaseSuspended), got.Phase)
	assert.Equal(t, string(state.SuspendReasonBudgetExhausted), got.SuspendReason)
}

// TestBudgetBreach_ScopeSweeps_UserUserProjectGroup pins O4:
// user, user_project, and pooled group sweeps suspend only matching running
// agents and exclude principal-less agents outside project scope.
func TestBudgetBreach_ScopeSweeps_UserUserProjectGroup(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	srv, s, h, _, _ := setupBudgetBreachServer(t, now)
	eval := srv.TokenBudgetEvaluator()

	mkUser := func(email string) string {
		u := &store.User{ID: uuid.NewString(), Email: email, DisplayName: email, Role: store.UserRoleMember, Status: store.UserStatusActive}
		require.NoError(t, s.CreateUser(ctx, u))
		return u.ID
	}
	userA := mkUser("sweep-a@example.com")
	userB := mkUser("sweep-b@example.com")
	userNested := mkUser("sweep-nested@example.com")

	proj1 := uuid.NewString()
	proj2 := uuid.NewString()
	require.NoError(t, s.CreateProject(ctx, &store.Project{ID: proj1, Name: "p-sc1", Slug: "p-sc1"}))
	require.NoError(t, s.CreateProject(ctx, &store.Project{ID: proj2, Name: "p-sc2", Slug: "p-sc2"}))

	// Running agents:
	// - aP1: userA in proj1
	// - aP2: userA in proj2
	// - bP1: userB in proj1
	// - anonP1: principal-less in proj1 (must NEVER be matched by user/user_project/group sweeps)
	// - nestedP2: userNested in proj2
	aP1 := createBudgetTestRunningAgent(t, s, proj1, "a-p1", tbStrPtr(userA), "run-ap1", 1, false, false)
	aP2 := createBudgetTestRunningAgent(t, s, proj2, "a-p2", tbStrPtr(userA), "run-ap2", 1, false, false)
	bP1 := createBudgetTestRunningAgent(t, s, proj1, "b-p1", tbStrPtr(userB), "run-bp1", 1, false, false)
	anonP1 := createBudgetTestRunningAgent(t, s, proj1, "anon-p1", nil, "run-anonp1", 1, false, false)
	nestedP2 := createBudgetTestRunningAgent(t, s, proj2, "nested-p2", tbStrPtr(userNested), "run-nestedp2", 1, false, false)
	_ = bP1
	_ = anonP1

	// 1. user_project scope (userA, proj1): matches ONLY aP1.
	upDef, err := s.GetLimitDefinitionByName(ctx, store.LimitLLMTokensPerUserProjectDay)
	require.NoError(t, err)
	dayStart, dayEnd := utcDayWindow(now)
	candsUP, err := h.findRunningAgentsInScope(ctx, BudgetThresholdCrossing{
		LimitName:      store.LimitLLMTokensPerUserProjectDay,
		LimitDefID:     upDef.ID,
		ScopeKind:      store.UsageScopeKindUserProject,
		ScopeID:        userA,
		ProjectScopeID: proj1,
		WindowStartUTC: dayStart,
		WindowEndUTC:   dayEnd,
	})
	require.NoError(t, err)
	require.Len(t, candsUP, 1)
	assert.Equal(t, aP1.ID, candsUP[0].agent.ID)

	// 2. user scope (userA): matches aP1 and aP2 (excludes bP1, anonP1, nestedP2).
	userDef, err := s.GetLimitDefinitionByName(ctx, store.LimitLLMTokensPerUserDay)
	require.NoError(t, err)
	candsUser, err := h.findRunningAgentsInScope(ctx, BudgetThresholdCrossing{
		LimitName:      store.LimitLLMTokensPerUserDay,
		LimitDefID:     userDef.ID,
		ScopeKind:      store.UsageScopeKindUser,
		ScopeID:        userA,
		WindowStartUTC: dayStart,
		WindowEndUTC:   dayEnd,
	})
	require.NoError(t, err)
	var userIDs []string
	for _, c := range candsUser {
		userIDs = append(userIDs, c.agent.ID)
	}
	assert.ElementsMatch(t, []string{aP1.ID, aP2.ID}, userIDs)

	// 3. group scope (parent group with userA direct + child group containing userNested):
	//    matches aP1, aP2, nestedP2 (excludes bP1 and anonP1).
	parentGrp := &store.Group{ID: uuid.NewString(), Name: "Sweep Parent", Slug: "sweep-parent", GroupType: store.GroupTypeExplicit}
	childGrp := &store.Group{ID: uuid.NewString(), Name: "Sweep Child", Slug: "sweep-child", GroupType: store.GroupTypeExplicit}
	require.NoError(t, s.CreateGroup(ctx, parentGrp))
	require.NoError(t, s.CreateGroup(ctx, childGrp))
	require.NoError(t, s.AddGroupMember(ctx, &store.GroupMember{GroupID: parentGrp.ID, MemberType: store.GroupMemberTypeUser, MemberID: userA, Role: store.GroupMemberRoleMember}))
	require.NoError(t, s.AddGroupMember(ctx, &store.GroupMember{GroupID: parentGrp.ID, MemberType: store.GroupMemberTypeGroup, MemberID: childGrp.ID, Role: store.GroupMemberRoleMember}))
	require.NoError(t, s.AddGroupMember(ctx, &store.GroupMember{GroupID: childGrp.ID, MemberType: store.GroupMemberTypeUser, MemberID: userNested, Role: store.GroupMemberRoleMember}))

	grpDef, err := s.GetLimitDefinitionByName(ctx, store.LimitLLMTokensPerGroupDay)
	require.NoError(t, err)
	candsGrp, err := h.findRunningAgentsInScope(ctx, BudgetThresholdCrossing{
		LimitName:      store.LimitLLMTokensPerGroupDay,
		LimitDefID:     grpDef.ID,
		ScopeKind:      store.UsageScopeKindGroup,
		ScopeID:        parentGrp.ID,
		WindowStartUTC: dayStart,
		WindowEndUTC:   dayEnd,
	})
	require.NoError(t, err)
	var grpAgentIDs []string
	for _, c := range candsGrp {
		grpAgentIDs = append(grpAgentIDs, c.agent.ID)
	}
	assert.ElementsMatch(t, []string{aP1.ID, aP2.ID, nestedP2.ID}, grpAgentIDs)

	// End-to-end user-scope binding exhaustion suspends aP1 and aP2 (not anonP1 or bP1).
	_, err = s.CreateEntitlementBinding(ctx, &store.EntitlementBinding{
		LimitDefinitionID: userDef.ID,
		SubjectType:       store.EntitlementSubjectUser,
		SubjectID:         userA,
		ScopeType:         store.QuotaScopeSystem,
		Value:             1000,
		TokenAction:       tbStrPtr(store.TokenActionSuspendAndPause),
	})
	require.NoError(t, err)
	ev := ingestTestTokens(t, s, proj1, tbStrPtr(userA), now, 1200, false)
	eval.EvaluateIngestedEvents(ctx, []*store.UsageEvent{ev})
	h.Wait()

	dqs, ok := s.(store.DurableQueueStore)
	require.True(t, ok)
	afterGrace := now.Add(h.gracePeriod + time.Second)
	items, err := dqs.ClaimDurableItems(ctx, usageBudgetSuspendQueueKind, "test-hub", afterGrace, afterGrace.Add(time.Minute), 10, 0)
	require.NoError(t, err)
	var queuedAgents []string
	for _, it := range items {
		var p BudgetSuspendPayload
		require.NoError(t, json.Unmarshal(it.Payload, &p))
		queuedAgents = append(queuedAgents, p.AgentID)
	}
	assert.ElementsMatch(t, []string{aP1.ID, aP2.ID}, queuedAgents)
}

type budgetStatusRecordingPublisher struct {
	EventPublisher
	mu      sync.Mutex
	records []*store.Agent
}

func (p *budgetStatusRecordingPublisher) PublishAgentStatus(ctx context.Context, agent *store.Agent) {
	if agent != nil {
		cp := *agent
		p.mu.Lock()
		p.records = append(p.records, &cp)
		p.mu.Unlock()
	}
	if p.EventPublisher != nil {
		p.EventPublisher.PublishAgentStatus(ctx, agent)
	}
}

func (p *budgetStatusRecordingPublisher) snapshot() []*store.Agent {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]*store.Agent, len(p.records))
	copy(out, p.records)
	return out
}

// TestBudgetBreach_SuspendPublishesStatusAndNotifiesWatchers verifies R2:
// budgetSuspendAgent publishes the SUSPENDED agent status event (with
// suspend_reason=budget_exhausted) so live UIs update and NotificationDispatcher
// delivers the budget_exhausted message to subscribed watchers.
func TestBudgetBreach_SuspendPublishesStatusAndNotifiesWatchers(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	srv, s, h, disp, _ := setupBudgetBreachServer(t, now)
	eval := srv.TokenBudgetEvaluator()

	// Wrap srv.events with a real ChannelEventPublisher + recorder and attach
	// NotificationDispatcher so we verify both the published status event and
	// the end-to-end watcher notification text.
	pub := NewChannelEventPublisher()
	t.Cleanup(pub.Close)
	rec := &budgetStatusRecordingPublisher{EventPublisher: pub}
	srv.events = rec

	nd := NewNotificationDispatcher(s, pub, func() AgentDispatcher { return disp }, slog.Default())
	nd.Start()
	t.Cleanup(nd.Stop)

	watcherUID := uuid.NewString()
	require.NoError(t, s.CreateUser(ctx, &store.User{
		ID: watcherUID, Email: "watcher@example.com", DisplayName: "Watcher", Role: store.UserRoleMember, Status: store.UserStatusActive,
	}))
	projID := uuid.NewString()
	require.NoError(t, s.CreateProject(ctx, &store.Project{ID: projID, Name: "p-watch", Slug: "p-watch"}))
	agent := createBudgetTestRunningAgent(t, s, projID, "watched-agent", tbStrPtr(watcherUID), "run-watch-1", 1, false, false)

	// Subscribe watcherUID to agent's SUSPENDED transitions.
	require.NoError(t, s.CreateNotificationSubscription(ctx, &store.NotificationSubscription{
		ID:                uuid.NewString(),
		Scope:             store.SubscriptionScopeAgent,
		AgentID:           agent.ID,
		ProjectID:         projID,
		SubscriberType:    store.SubscriberTypeUser,
		SubscriberID:      watcherUID,
		TriggerActivities: []string{"SUSPENDED"},
		CreatedBy:         watcherUID,
	}))

	projDayDef, err := s.GetLimitDefinitionByName(ctx, store.LimitLLMTokensPerProjectDay)
	require.NoError(t, err)
	_, err = s.CreateEntitlementBinding(ctx, &store.EntitlementBinding{
		LimitDefinitionID: projDayDef.ID,
		SubjectType:       store.EntitlementSubjectSystemDefault,
		ScopeType:         store.QuotaScopeProject,
		ScopeID:           projID,
		Value:             1000,
		TokenAction:       tbStrPtr(store.TokenActionSuspendAndPause),
	})
	require.NoError(t, err)

	ev := ingestTestTokens(t, s, projID, tbStrPtr(watcherUID), now, 1200, false)
	eval.EvaluateIngestedEvents(ctx, []*store.UsageEvent{ev})
	h.Wait()

	afterGrace := now.Add(h.gracePeriod + time.Second)
	h.nowFn = func() time.Time { return afterGrace }
	eval.nowFn = func() time.Time { return afterGrace }

	dqs, ok := s.(store.DurableQueueStore)
	require.True(t, ok)
	items, err := dqs.ClaimDurableItems(ctx, usageBudgetSuspendQueueKind, "test-hub", afterGrace, afterGrace.Add(time.Minute), 10, 0)
	require.NoError(t, err)
	require.Len(t, items, 1)

	require.NoError(t, h.HandleSuspendQueueItem(ctx, durablequeue.Item{
		Seq:       items[0].Seq,
		Kind:      items[0].Kind,
		DedupKey:  items[0].DedupKey,
		Payload:   items[0].Payload,
		NotBefore: items[0].NotBefore,
	}))

	// 1. Status publisher saw SUSPENDED with SuspendReasonBudgetExhausted.
	published := rec.snapshot()
	require.NotEmpty(t, published, "budgetSuspendAgent must publish agent status")
	var found bool
	for _, a := range published {
		if a.ID == agent.ID &&
			a.Phase == string(state.PhaseSuspended) &&
			a.SuspendReason == string(state.SuspendReasonBudgetExhausted) {
			found = true
			break
		}
	}
	assert.True(t, found, "expected published agent status with phase=suspended and suspend_reason=budget_exhausted")

	// 2. NotificationDispatcher delivered the budget_exhausted watcher notice.
	require.Eventually(t, func() bool {
		notifs, nErr := s.GetNotifications(ctx, store.SubscriberTypeUser, watcherUID, false)
		if nErr != nil {
			return false
		}
		for _, n := range notifs {
			if n.AgentID == agent.ID &&
				n.Status == "SUSPENDED" &&
				assert.ObjectsAreEqual(true, len(n.Message) > 0) {
				return true
			}
		}
		return false
	}, 5*time.Second, 25*time.Millisecond, "watcher should receive SUSPENDED notification")

	notifs, err := s.GetNotifications(ctx, store.SubscriberTypeUser, watcherUID, false)
	require.NoError(t, err)
	var watcherMsg string
	for _, n := range notifs {
		if n.AgentID == agent.ID && n.Status == "SUSPENDED" {
			watcherMsg = n.Message
			break
		}
	}
	assert.Contains(t, watcherMsg, "token budget exhausted; resume with 'scion resume watched-agent'")
}

// TestBudgetBreach_StaleCrossingAfterCapRaiseIgnored verifies that a delayed
// async threshold crossing arriving after an admin cap raise neither sends a
// false alert nor stamps ThresholdsNotified on the reset row, preserving future
// legitimate threshold notifications under the raised cap.
func TestBudgetBreach_StaleCrossingAfterCapRaiseIgnored(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	srv, s, h, _, _ := setupBudgetBreachServer(t, now)
	eval := srv.TokenBudgetEvaluator()

	userID := uuid.NewString()
	require.NoError(t, s.CreateUser(ctx, &store.User{
		ID: userID, Email: "stale-crossing@example.com", DisplayName: "Stale Crossing", Role: store.UserRoleMember, Status: store.UserStatusActive,
	}))
	projID := uuid.NewString()
	require.NoError(t, s.CreateProject(ctx, &store.Project{ID: projID, Name: "p-stale", Slug: "p-stale"}))

	userDayDef, err := s.GetLimitDefinitionByName(ctx, store.LimitLLMTokensPerUserDay)
	require.NoError(t, err)
	binding, err := s.CreateEntitlementBinding(ctx, &store.EntitlementBinding{
		LimitDefinitionID: userDayDef.ID,
		SubjectType:       store.EntitlementSubjectUser,
		SubjectID:         userID,
		ScopeType:         store.QuotaScopeSystem,
		Value:             1000,
	})
	require.NoError(t, err)

	// Capture the crossing instead of running it immediately to model a delayed goroutine.
	var captured []BudgetThresholdCrossing
	eval.SetThresholdHook(func(_ context.Context, c BudgetThresholdCrossing) {
		captured = append(captured, c)
	})

	// 1. Cross 100% under cap=1000 (1050/1000 -> exhausted).
	ev1 := ingestTestTokens(t, s, projID, tbStrPtr(userID), now, 1050, false)
	eval.EvaluateIngestedEvents(ctx, []*store.UsageEvent{ev1})
	require.Len(t, captured, 1)
	staleCrossing := captured[0]

	// 2. Admin raises cap 1000 -> 1500 (1050/1500 = 70% -> warn) before the stale crossing runs.
	eval.SetThresholdHook(h.OnThresholdCrossing)
	binding.Value = 1500
	binding, err = s.UpdateEntitlementBinding(ctx, binding)
	require.NoError(t, err)
	eval.ReevaluateAfterEntitlementChange(ctx, userDayDef, binding)
	h.Wait()

	// Delayed 100% crossing for old cap=1000 must not emit a false 100%/80% alert or
	// stamp bits 80/100; only the still-met 50% threshold may be claimed, and its
	// message must reflect the current 1050/1500 values.
	h.OnThresholdCrossing(ctx, staleCrossing)
	h.Wait()

	dayStart, _ := utcDayWindow(now)
	rowWarn, err := s.GetUsageBudgetState(ctx, store.UsageBudgetStateKey{
		LimitDefinitionID: userDayDef.ID,
		ScopeKind:         store.UsageScopeKindUser,
		ScopeID:           userID,
		WindowStartUTC:    dayStart,
	})
	require.NoError(t, err)
	assert.Equal(t, store.UsageBudgetStateWarn, rowWarn.State)
	assert.Equal(t, store.UsageBudgetThresholdBit50, rowWarn.ThresholdsNotified, "only still-met 50% bit may be stamped on warn row")

	notifsAfterWarnStale, err := s.GetNotifications(ctx, store.SubscriberTypeUser, userID, false)
	require.NoError(t, err)
	require.Len(t, notifsAfterWarnStale, 1, "still-met 50% warning should be delivered with current cap")
	assert.Equal(t, store.NotificationStatusBudgetWarn50, notifsAfterWarnStale[0].Status)
	assert.Contains(t, notifsAfterWarnStale[0].Message, "1050/1500")

	// 3. Admin raises cap 1500 -> 3000 (1050/3000 = 35% -> ok), clearing ThresholdsNotified to 0.
	binding.Value = 3000
	binding, err = s.UpdateEntitlementBinding(ctx, binding)
	require.NoError(t, err)
	eval.ReevaluateAfterEntitlementChange(ctx, userDayDef, binding)
	h.Wait()

	// Delayed crossing still must not stamp ThresholdsNotified or emit a notification.
	h.OnThresholdCrossing(ctx, staleCrossing)
	h.Wait()

	rowOK, err := s.GetUsageBudgetState(ctx, store.UsageBudgetStateKey{
		LimitDefinitionID: userDayDef.ID,
		ScopeKind:         store.UsageScopeKindUser,
		ScopeID:           userID,
		WindowStartUTC:    dayStart,
	})
	require.NoError(t, err)
	assert.Equal(t, store.UsageBudgetStateOK, rowOK.State)
	assert.Equal(t, int64(0), rowOK.ThresholdsNotified, "stale crossing must not stamp ThresholdsNotified on ok row")

	notifsAfterOKStale, err := s.GetNotifications(ctx, store.SubscriberTypeUser, userID, false)
	require.NoError(t, err)
	assert.Len(t, notifsAfterOKStale, 1, "stale crossing must not send a false alert after cap raise to ok")

	// 4. Usage now legitimately crosses 100% of the raised cap=3000 (1050 + 2000 = 3050/3000).
	ev2 := ingestTestTokens(t, s, projID, tbStrPtr(userID), now, 2000, false)
	eval.EvaluateIngestedEvents(ctx, []*store.UsageEvent{ev2})
	h.Wait()

	notifsAfterLegit, err := s.GetNotifications(ctx, store.SubscriberTypeUser, userID, false)
	require.NoError(t, err)
	require.Len(t, notifsAfterLegit, 2, "legitimate 100% breach under raised cap must still send notification")
	var foundExhausted bool
	for _, n := range notifsAfterLegit {
		if n.Status == store.NotificationStatusBudgetExhausted {
			foundExhausted = true
			assert.Contains(t, n.Message, "3050/3000")
		}
	}
	assert.True(t, foundExhausted, "expected budget_exhausted notification for 3050/3000")
}

// TestBudgetBreach_CapRaiseWhileThresholdStillMetPreservesAlert verifies that when
// an admin raises the cap while an in-flight 80% crossing is pending and usage still
// exceeds 80% under the new cap (e.g. 900/1000 -> 900/1100 = 81.8%), the 80% warning
// is NOT silently lost and its message uses the updated 900/1100 numbers.
func TestBudgetBreach_CapRaiseWhileThresholdStillMetPreservesAlert(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	srv, s, h, _, _ := setupBudgetBreachServer(t, now)
	eval := srv.TokenBudgetEvaluator()

	userID := uuid.NewString()
	require.NoError(t, s.CreateUser(ctx, &store.User{
		ID: userID, Email: "cap-race-80@example.com", DisplayName: "Cap Race 80", Role: store.UserRoleMember, Status: store.UserStatusActive,
	}))
	projID := uuid.NewString()
	require.NoError(t, s.CreateProject(ctx, &store.Project{ID: projID, Name: "p-cap-race", Slug: "p-cap-race"}))

	userDayDef, err := s.GetLimitDefinitionByName(ctx, store.LimitLLMTokensPerUserDay)
	require.NoError(t, err)
	binding, err := s.CreateEntitlementBinding(ctx, &store.EntitlementBinding{
		LimitDefinitionID: userDayDef.ID,
		SubjectType:       store.EntitlementSubjectUser,
		SubjectID:         userID,
		ScopeType:         store.QuotaScopeSystem,
		Value:             1000,
	})
	require.NoError(t, err)

	var captured []BudgetThresholdCrossing
	eval.SetThresholdHook(func(_ context.Context, c BudgetThresholdCrossing) {
		captured = append(captured, c)
	})

	// 1. Cross 80% under cap=1000 (900/1000 -> warn).
	ev1 := ingestTestTokens(t, s, projID, tbStrPtr(userID), now, 900, false)
	eval.EvaluateIngestedEvents(ctx, []*store.UsageEvent{ev1})
	require.Len(t, captured, 1)
	inFlightCrossing := captured[0]

	// 2. Admin raises cap 1000 -> 1100 before the async handler runs (900/1100 = 81.8%, still >= 80%).
	eval.SetThresholdHook(h.OnThresholdCrossing)
	binding.Value = 1100
	binding, err = s.UpdateEntitlementBinding(ctx, binding)
	require.NoError(t, err)
	eval.ReevaluateAfterEntitlementChange(ctx, userDayDef, binding)
	h.Wait()

	// 3. Delayed crossing executes; 80% is still met so the alert must be delivered with 900/1100.
	h.OnThresholdCrossing(ctx, inFlightCrossing)
	h.Wait()

	notifs, err := s.GetNotifications(ctx, store.SubscriberTypeUser, userID, false)
	require.NoError(t, err)
	require.Len(t, notifs, 1, "still-met 80% warning must not be lost on cap-raise race")
	assert.Equal(t, store.NotificationStatusBudgetWarn80, notifs[0].Status)
	assert.Contains(t, notifs[0].Message, "900/1100")

	dayStart, _ := utcDayWindow(now)
	row, err := s.GetUsageBudgetState(ctx, store.UsageBudgetStateKey{
		LimitDefinitionID: userDayDef.ID,
		ScopeKind:         store.UsageScopeKindUser,
		ScopeID:           userID,
		WindowStartUTC:    dayStart,
	})
	require.NoError(t, err)
	assert.Equal(t, store.UsageBudgetThresholdBit50|store.UsageBudgetThresholdBit80, row.ThresholdsNotified)
}
