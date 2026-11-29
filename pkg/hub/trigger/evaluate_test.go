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

package trigger_test

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/celengine"
	"github.com/GoogleCloudPlatform/scion/pkg/durablequeue"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/ruleengine"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/triggerrule"
)

// failingSystemOneDialect is a fake System One dialect that FAILS the test if
// Compile or Evaluate is ever invoked during dry-run evaluation (§8 item 2).
type failingSystemOneDialect struct {
	t            *testing.T
	compileCalls atomic.Int32
	evalCalls    atomic.Int32
}

func (f *failingSystemOneDialect) Name() string { return "system_one" }

func (f *failingSystemOneDialect) Declares() ruleengine.Capabilities {
	return ruleengine.Capabilities{
		PerformsIO:  true,
		ResultKinds: []ruleengine.Kind{ruleengine.KindFilter},
	}
}

func (f *failingSystemOneDialect) Compile(_ context.Context, _ string, _ ruleengine.Kind, _ ruleengine.EnvironmentRef) (ruleengine.Compiled, error) {
	f.compileCalls.Add(1)
	if f.t != nil {
		f.t.Errorf("system_one dialect Compile must NEVER be invoked in dry run")
	}
	return ruleengine.Compiled{}, &ruleengine.FailedError{Reason: "provider_error"}
}

func (f *failingSystemOneDialect) Evaluate(_ context.Context, _ ruleengine.Compiled, _ ruleengine.Input, _ ruleengine.Budget) (ruleengine.Decision, error) {
	f.evalCalls.Add(1)
	if f.t != nil {
		f.t.Errorf("system_one dialect Evaluate must NEVER be invoked in dry run")
	}
	return ruleengine.Decision{}, &ruleengine.FailedError{Reason: "provider_error"}
}

func newTestRulesWithSystemOne(t *testing.T, fake *failingSystemOneDialect) *triggerrule.Rules {
	t.Helper()
	celEng, err := celengine.New(triggerrule.Env(), triggerrule.Stage1Limits(), triggerrule.Stage1CacheConfig())
	require.NoError(t, err)
	celDialect, err := ruleengine.NewCELDialect(celEng)
	require.NoError(t, err)
	re := ruleengine.NewEngine()
	require.NoError(t, re.Register(celDialect))
	require.NoError(t, re.Register(fake))
	require.NoError(t, re.AllowConsumerDialects(
		triggerrule.ConsumerName,
		ruleengine.Grant(ruleengine.DialectCEL),
		ruleengine.GrantIO("system_one"),
	))
	rules, err := triggerrule.New(re)
	require.NoError(t, err)
	return rules
}

func newTestCELRules(t *testing.T) *triggerrule.Rules {
	t.Helper()
	celEng, err := celengine.New(triggerrule.Env(), triggerrule.Stage1Limits(), triggerrule.Stage1CacheConfig())
	require.NoError(t, err)
	celDialect, err := ruleengine.NewCELDialect(celEng)
	require.NoError(t, err)
	re := ruleengine.NewEngine()
	require.NoError(t, re.Register(celDialect))
	require.NoError(t, re.AllowConsumerDialects(triggerrule.ConsumerName, ruleengine.Grant(ruleengine.DialectCEL)))
	rules, err := triggerrule.New(re)
	require.NoError(t, err)
	return rules
}

func TestFireEventFromStored(t *testing.T) {
	assert.Nil(t, trigger.FireEventFromStored(nil, nil))

	now := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	ev := &store.TriggerEvent{
		ID:           "ev-1",
		ProjectID:    "proj-1",
		SourceKind:   store.TriggerSourceKindWebhook,
		SourceID:     "ep-1",
		Type:         "deploy.started",
		Subject:      "svc/api",
		OccurredAt:   now,
		ReceivedAt:   now.Add(time.Second),
		Attributes:   map[string]string{"env": "prod"},
		Lists:        map[string][]string{"tags": {"a", "b"}},
		Payload:      `{"ok":true}`,
		PayloadBytes: 11,
		PayloadRef:   "ref-1",
	}
	trRef := &hubfire.FireTriggerRef{ID: "tr-1", Name: "deploy", SubjectMode: store.TriggerSubjectModeSkip}
	fe := trigger.FireEventFromStored(ev, trRef)
	require.NotNil(t, fe)
	assert.Equal(t, ev.ID, fe.ID)
	assert.Equal(t, ev.ProjectID, fe.ProjectID)
	assert.Equal(t, ev.SourceKind, fe.SourceKind)
	assert.Equal(t, ev.SourceID, fe.SourceID)
	assert.Equal(t, ev.Type, fe.Type)
	assert.Equal(t, ev.Subject, fe.Subject)
	assert.Equal(t, ev.OccurredAt, fe.OccurredAt)
	assert.Equal(t, ev.ReceivedAt, fe.ReceivedAt)
	assert.Equal(t, ev.Attributes, fe.Attributes)
	assert.Equal(t, ev.Lists, fe.Lists)
	assert.Equal(t, []byte(`{"ok":true}`), fe.Payload)
	assert.Equal(t, ev.PayloadBytes, fe.PayloadBytes)
	assert.Equal(t, ev.PayloadRef, fe.PayloadRef)
	assert.Equal(t, trRef, fe.Trigger)
}

// TestEvaluate_GoldenRuleTraceByteIdentical verifies that persisted rule_trace
// bytes emitted by (*Dispatcher).HandleItem after the Evaluate extraction stay
// byte-identical to the pre-extraction golden format.
func TestEvaluate_GoldenRuleTraceByteIdentical(t *testing.T) {
	ctx := context.Background()
	fixedNow := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	rules := newTestCELRules(t)

	cases := []struct {
		name             string
		matchRules       []store.TriggerMatchRule
		matchRuleCorrupt bool
		wantStatus       string
		wantThrough      string
		wantDialect      string
		wantTraceBytes   string
	}{
		{
			name: "two-element CEL match",
			matchRules: []store.TriggerMatchRule{
				{Dialect: "cel", Expr: `event.type == "deploy.started"`},
				{Dialect: "cel", Expr: `event.payload.env == "prod"`},
			},
			wantStatus:     store.TriggerFireStatusFired,
			wantThrough:    "2/2",
			wantDialect:    "cel",
			wantTraceBytes: `{"elements":[{"i":1,"dialect":"cel","class":"matched","duration_ms":0},{"i":2,"dialect":"cel","class":"matched","duration_ms":0}],"budget_remaining_ms":1000}`,
		},
		{
			name:             "corrupt match_rules",
			matchRuleCorrupt: true,
			wantStatus:       store.TriggerFireStatusSkipped,
			wantThrough:      "0/0",
			wantDialect:      "",
			wantTraceBytes:   `{"elements":[{"i":1,"dialect":"unknown","class":"failed","reason":"corrupt_rules","duration_ms":0}],"budget_remaining_ms":1000}`,
		},
		{
			name: "compile error on second element",
			matchRules: []store.TriggerMatchRule{
				{Dialect: "cel", Expr: `event.type == "deploy.started"`},
				{Dialect: "cel", Expr: `event.nonexistent_fn()`},
			},
			wantStatus:     store.TriggerFireStatusSkipped,
			wantThrough:    "2/2",
			wantDialect:    "cel",
			wantTraceBytes: `{"elements":[{"i":1,"dialect":"cel","class":"matched","duration_ms":0},{"i":2,"dialect":"cel","class":"failed","reason":"unknown_function","duration_ms":0}],"budget_remaining_ms":1000}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := newMemTriggerStore()
			core := &fakeCore{}
			core.enabled.Store(true)

			ev := &store.TriggerEvent{
				ID:         "ev-golden-" + tc.name,
				ProjectID:  "proj-1",
				SourceKind: store.TriggerSourceKindWebhook,
				SourceID:   "ep-1",
				Type:       "deploy.started",
				Subject:    "svc/api",
				Status:     store.TriggerEventStatusPending,
				Payload:    `{"env":"prod"}`,
				OccurredAt: fixedNow,
				ReceivedAt: fixedNow,
			}
			st.events[ev.ID] = ev

			tr := &store.Trigger{
				ID:                   "tr-golden-" + tc.name,
				ProjectID:            "proj-1",
				Name:                 "golden",
				Status:               store.TriggerStatusActive,
				SourceKind:           store.TriggerSourceKindWebhook,
				SourceID:             "ep-1",
				MatchTypes:           []string{"deploy.started"},
				MatchRules:           tc.matchRules,
				MatchRulesCorrupt:    tc.matchRuleCorrupt,
				ActionType:           store.TriggerActionMessage,
				ActionPayload:        `{"agentId":"ag-1","message":"hi"}`,
				InitiatorAttribution: store.InitiatorAttribution{AuthorizationRevision: 1},
				CreatedAt:            fixedNow,
			}
			st.triggers = append(st.triggers, tr)

			disp, err := trigger.NewDispatcher(trigger.DispatcherConfig{
				Core:    core,
				Store:   st,
				Rules:   rules,
				Now:     func() time.Time { return fixedNow },
				RuleNow: func() time.Time { return fixedNow },
			})
			require.NoError(t, err)

			qp, err := json.Marshal(trigger.EventQueuePayload{
				Version: trigger.EventQueuePayloadVersion,
				EventID: ev.ID,
			})
			require.NoError(t, err)

			res := disp.HandleItem(ctx, durablequeue.Item{Payload: qp}, nopLease{})
			require.True(t, res.Done, "expected Done, got err=%v", res.Err)

			st.mu.Lock()
			var gotFire *store.TriggerFire
			for _, f := range st.fires {
				gotFire = f
			}
			st.mu.Unlock()

			require.NotNil(t, gotFire, "expected a fire row")
			assert.Equal(t, tc.wantStatus, gotFire.Status)
			assert.Equal(t, tc.wantThrough, gotFire.MatchedThrough)
			assert.Equal(t, tc.wantDialect, gotFire.DecidedDialect)
			// G2: with deterministic clock injected through deps.Now -> triggerrule.WithNow ->
			// ruleengine.Budget.Now, rule_trace bytes must match the golden UNCONDITIONALLY
			// without normalizing duration_ms or budget_remaining_ms.
			assert.Equal(t, tc.wantTraceBytes, gotFire.RuleTrace, "rule_trace bytes diverged from golden")
		})
	}
}

func TestEvaluate_DryRun_SystemOneNotEvaluated(t *testing.T) {
	ctx := context.Background()
	fakeS1 := &failingSystemOneDialect{t: t}
	rules := newTestRulesWithSystemOne(t, fakeS1)

	ev := &hubfire.FireEvent{
		ID:         "ev-s1",
		ProjectID:  "proj-1",
		SourceKind: store.TriggerSourceKindWebhook,
		SourceID:   "ep-1",
		Type:       "issue_comment.created",
		Subject:    "org/repo#42",
		Payload:    []byte(`{"body":"please review"}`),
	}

	trReached := &store.Trigger{
		ID:         "tr-s1-reached",
		ProjectID:  "proj-1",
		Name:       "s1-reached",
		Status:     store.TriggerStatusActive,
		SourceKind: store.TriggerSourceKindWebhook,
		SourceID:   "ep-1",
		MatchTypes: []string{"issue_comment.created"},
		MatchRules: []store.TriggerMatchRule{
			{Dialect: "cel", Expr: `event.type == "issue_comment.created"`},
			{Dialect: "system_one", Expr: `Is this a review request?`},
			{Dialect: "cel", Expr: `event.payload.body != ""`},
		},
		ActionType:    store.TriggerActionMessage,
		ActionPayload: `{"agentId":"ag-1","message":"hi"}`,
	}

	trShortCircuited := &store.Trigger{
		ID:         "tr-s1-short",
		ProjectID:  "proj-1",
		Name:       "s1-short",
		Status:     store.TriggerStatusActive,
		SourceKind: store.TriggerSourceKindWebhook,
		SourceID:   "ep-1",
		MatchTypes: []string{"issue_comment.created"},
		MatchRules: []store.TriggerMatchRule{
			{Dialect: "cel", Expr: `event.type == "pull_request.opened"`},
			{Dialect: "system_one", Expr: `Should never be reached`},
		},
		ActionType:    store.TriggerActionMessage,
		ActionPayload: `{"agentId":"ag-1","message":"hi"}`,
	}

	res, err := trigger.Evaluate(ctx, trigger.EvalInput{
		Event:         ev,
		Triggers:      []*store.Trigger{trReached, trShortCircuited},
		Mode:          trigger.EvalDryRun,
		IncludeValues: true,
	}, trigger.EvalDeps{
		Rules: rules,
	})
	require.NoError(t, err)
	require.Len(t, res.Candidates, 2)

	// Candidate 1: CEL matched, System One reported not_evaluated, element 3 unexecuted.
	c0 := res.Candidates[0]
	assert.Equal(t, trigger.CandidateOutcomeUndetermined, c0.Outcome)
	assert.Equal(t, trigger.CandidateReasonNotEvaluated, c0.Reason)
	assert.Equal(t, "2/3", c0.MatchedThrough)
	assert.Equal(t, "system_one", c0.DecidedDialect)
	require.Len(t, c0.Elements, 2)
	assert.Equal(t, triggerrule.MatchClassMatched, c0.Elements[0].Class)
	assert.Equal(t, "system_one", c0.Elements[1].Dialect)
	assert.Equal(t, triggerrule.MatchClassNotEvaluated, c0.Elements[1].Class)
	assert.Equal(t, []int{3}, c0.Unexecuted)

	// Candidate 2: CEL returned false, System One unexecuted.
	c1 := res.Candidates[1]
	assert.Equal(t, trigger.CandidateOutcomeNoMatch, c1.Outcome)
	assert.Equal(t, trigger.CandidateReasonElementFalse, c1.Reason)
	assert.Equal(t, []int{2}, c1.Unexecuted)

	// Zero provider calls.
	assert.Zero(t, fakeS1.compileCalls.Load())
	assert.Zero(t, fakeS1.evalCalls.Load())
}

type fakeDryRunEnricher struct {
	calls atomic.Int32
}

func (e *fakeDryRunEnricher) NeedsEnrichment(ev *hubfire.FireEvent) bool {
	return ev != nil && ev.Attributes["enriched"] == ""
}

func (e *fakeDryRunEnricher) Enrich(_ context.Context, ev *hubfire.FireEvent) (map[string]string, map[string][]string, error) {
	e.calls.Add(1)
	attrs := map[string]string{"enriched": "true", "author_role": "maintainer"}
	lists := map[string][]string{"labels": {"bug", "priority"}}
	return attrs, lists, nil
}

func TestEvaluate_DryRun_SourceEnricherRunsInMemoryOnly(t *testing.T) {
	ctx := context.Background()
	rules := newTestCELRules(t)
	enr := &fakeDryRunEnricher{}
	var onEnrichedCalled atomic.Bool

	ev := &hubfire.FireEvent{
		ID:         "ev-enrich",
		ProjectID:  "proj-1",
		SourceKind: store.TriggerSourceKindWebhook,
		SourceID:   "ep-1",
		Type:       "issue.opened",
		Subject:    "org/repo#1",
		Attributes: map[string]string{"raw": "1"},
		Payload:    []byte(`{}`),
	}
	tr := &store.Trigger{
		ID:         "tr-enrich",
		ProjectID:  "proj-1",
		Name:       "enriched-match",
		Status:     store.TriggerStatusActive,
		SourceKind: store.TriggerSourceKindWebhook,
		SourceID:   "ep-1",
		MatchTypes: []string{"issue.opened"},
		MatchRules: []store.TriggerMatchRule{
			{Dialect: "cel", Expr: `event.attributes.author_role == "maintainer" && "bug" in event.lists.labels`},
		},
		ActionType:    store.TriggerActionMessage,
		ActionPayload: `{"agentId":"ag-1","message":"hi"}`,
	}

	res, err := trigger.Evaluate(ctx, trigger.EvalInput{
		Event:         ev,
		Triggers:      []*store.Trigger{tr},
		Mode:          trigger.EvalDryRun,
		IncludeValues: true,
	}, trigger.EvalDeps{
		Rules:          rules,
		SourceEnricher: enr,
		OnEnriched: func(context.Context, map[string]string, map[string][]string) error {
			onEnrichedCalled.Store(true)
			return nil
		},
	})
	require.NoError(t, err)
	assert.Equal(t, int32(1), enr.calls.Load())
	assert.False(t, onEnrichedCalled.Load(), "OnEnriched must NOT run in dry run")
	require.Len(t, res.Candidates, 1)
	assert.Equal(t, trigger.CandidateOutcomeMatched, res.Candidates[0].Outcome)
	assert.Equal(t, "maintainer", res.EnrichedEvent.Attributes["author_role"])
	// Caller's input event map was not mutated.
	assert.Empty(t, ev.Attributes["author_role"])
}

type spyReadOnlyClaims struct {
	peekClaim  *trigger.Claim
	peekCalls  atomic.Int32
	liveCalls  atomic.Int32
	writeCalls atomic.Int32
}

func (s *spyReadOnlyClaims) Claim(context.Context, string, int, string, string, string) (trigger.Claim, *trigger.Claim, error) {
	s.writeCalls.Add(1)
	return trigger.Claim{}, nil, nil
}
func (s *spyReadOnlyClaims) Bind(context.Context, trigger.Claim, string) error {
	s.writeCalls.Add(1)
	return nil
}
func (s *spyReadOnlyClaims) Release(context.Context, trigger.Claim) error {
	s.writeCalls.Add(1)
	return nil
}
func (s *spyReadOnlyClaims) Live(context.Context, string, int, string) (*trigger.Claim, error) {
	s.liveCalls.Add(1)
	return s.peekClaim, nil
}
func (s *spyReadOnlyClaims) PeekLive(context.Context, string, int, string) (*trigger.Claim, error) {
	s.peekCalls.Add(1)
	return s.peekClaim, nil
}

func TestEvaluate_DryRun_SubjectClaimsReadOnlyAndIncludeValues(t *testing.T) {
	ctx := context.Background()
	rules := newTestCELRules(t)
	claims := &spyReadOnlyClaims{
		peekClaim: &trigger.Claim{AgentID: "ag-existing"},
	}

	ev := &hubfire.FireEvent{
		ID:         "ev-sub",
		ProjectID:  "proj-1",
		SourceKind: store.TriggerSourceKindWebhook,
		SourceID:   "ep-1",
		Type:       "pr.opened",
		Subject:    "org/repo#99",
		Payload:    []byte(`{}`),
	}
	trSkip := &store.Trigger{
		ID:            "tr-skip",
		ProjectID:     "proj-1",
		Name:          "skip-trigger",
		Status:        store.TriggerStatusActive,
		SourceKind:    store.TriggerSourceKindWebhook,
		SourceID:      "ep-1",
		MatchTypes:    []string{"pr.opened"},
		SubjectMode:   store.TriggerSubjectModeSkip,
		ActionType:    store.TriggerActionDispatchAgent,
		ActionPayload: `{"template":"dev","task":"work"}`,
	}
	trReuse := &store.Trigger{
		ID:            "tr-reuse",
		ProjectID:     "proj-1",
		Name:          "reuse-trigger",
		Status:        store.TriggerStatusActive,
		SourceKind:    store.TriggerSourceKindWebhook,
		SourceID:      "ep-1",
		MatchTypes:    []string{"pr.opened"},
		SubjectMode:   store.TriggerSubjectModeReuse,
		ActionType:    store.TriggerActionDispatchAgent,
		ActionPayload: `{"template":"dev","task":"work"}`,
	}
	trPaused := &store.Trigger{
		ID:         "tr-paused",
		ProjectID:  "proj-1",
		Name:       "paused-trigger",
		Status:     store.TriggerStatusPaused,
		SourceKind: store.TriggerSourceKindWebhook,
		SourceID:   "ep-1",
		MatchTypes: []string{"pr.opened"},
	}
	trTypesMiss := &store.Trigger{
		ID:         "tr-miss",
		ProjectID:  "proj-1",
		Name:       "miss-trigger",
		Status:     store.TriggerStatusActive,
		SourceKind: store.TriggerSourceKindWebhook,
		SourceID:   "ep-1",
		MatchTypes: []string{"other.event"},
	}

	// IncludeValues = false (agent default): subject.Value is omitted.
	res, err := trigger.Evaluate(ctx, trigger.EvalInput{
		Event:         ev,
		Triggers:      []*store.Trigger{trSkip, trReuse, trPaused, trTypesMiss},
		Mode:          trigger.EvalDryRun,
		IncludeValues: false,
	}, trigger.EvalDeps{
		Rules:         rules,
		SubjectClaims: claims,
	})
	require.NoError(t, err)
	require.Len(t, res.Candidates, 4)

	assert.Equal(t, int32(2), claims.peekCalls.Load(), "dry run must use PeekLive")
	assert.Zero(t, claims.liveCalls.Load(), "dry run must not call mutating Live when PeekLive is available")
	assert.Zero(t, claims.writeCalls.Load(), "dry run must never write claims")

	require.NotNil(t, res.Candidates[0].Subject)
	assert.Empty(t, res.Candidates[0].Subject.Value)
	assert.Equal(t, trigger.SubjectPreviewBusy, res.Candidates[0].Subject.Preview)
	assert.Equal(t, "ag-existing", res.Candidates[0].Subject.AgentID)

	require.NotNil(t, res.Candidates[1].Subject)
	assert.Empty(t, res.Candidates[1].Subject.Value)
	assert.Equal(t, trigger.SubjectPreviewReuse, res.Candidates[1].Subject.Preview)
	assert.Equal(t, "ag-existing", res.Candidates[1].Subject.AgentID)

	assert.Equal(t, trigger.CandidateOutcomeSkipped, res.Candidates[2].Outcome)
	assert.Equal(t, trigger.CandidateReasonPaused, res.Candidates[2].Reason)

	assert.Equal(t, trigger.CandidateOutcomeNoMatch, res.Candidates[3].Outcome)
	assert.Equal(t, trigger.CandidateReasonTypes, res.Candidates[3].Reason)

	// IncludeValues = true (user default): subject.Value is populated.
	resWithVals, err := trigger.Evaluate(ctx, trigger.EvalInput{
		Event:         ev,
		Triggers:      []*store.Trigger{trSkip},
		Mode:          trigger.EvalDryRun,
		IncludeValues: true,
	}, trigger.EvalDeps{
		Rules:         rules,
		SubjectClaims: claims,
	})
	require.NoError(t, err)
	require.NotNil(t, resWithVals.Candidates[0].Subject)
	assert.Equal(t, "org/repo#99", resWithVals.Candidates[0].Subject.Value)
}

// nonReadOnlyClaims implements SubjectClaims WITHOUT ReadOnlySubjectClaims (no PeekLive).
// Used by G1 negative test to prove EvalDryRun never falls back to SubjectClaims.Live.
type nonReadOnlyClaims struct {
	t         *testing.T
	liveCalls atomic.Int32
}

func (n *nonReadOnlyClaims) Claim(context.Context, string, int, string, string, string) (trigger.Claim, *trigger.Claim, error) {
	return trigger.Claim{}, nil, nil
}
func (n *nonReadOnlyClaims) Bind(context.Context, trigger.Claim, string) error { return nil }
func (n *nonReadOnlyClaims) Release(context.Context, trigger.Claim) error      { return nil }
func (n *nonReadOnlyClaims) Live(context.Context, string, int, string) (*trigger.Claim, error) {
	n.liveCalls.Add(1)
	if n.t != nil {
		n.t.Errorf("SubjectClaims.Live must NEVER be called in EvalDryRun")
	}
	return &trigger.Claim{AgentID: "should-not-be-returned"}, nil
}

func TestEvaluate_DryRun_SubjectClaimsWithoutPeekLive_NeverCallsLive(t *testing.T) {
	ctx := context.Background()
	rules := newTestCELRules(t)
	claims := &nonReadOnlyClaims{t: t}

	// Verify at compile/runtime that nonReadOnlyClaims does NOT satisfy ReadOnlySubjectClaims.
	var sc trigger.SubjectClaims = claims
	_, hasPeek := sc.(trigger.ReadOnlySubjectClaims)
	require.False(t, hasPeek)

	ev := &hubfire.FireEvent{
		ID:         "ev-no-peek",
		ProjectID:  "proj-1",
		SourceKind: store.TriggerSourceKindWebhook,
		SourceID:   "ep-1",
		Type:       "pr.opened",
		Subject:    "org/repo#77",
		Payload:    []byte(`{}`),
	}
	trSkip := &store.Trigger{
		ID:            "tr-skip-nopeek",
		ProjectID:     "proj-1",
		Name:          "skip-nopeek",
		Status:        store.TriggerStatusActive,
		SourceKind:    store.TriggerSourceKindWebhook,
		SourceID:      "ep-1",
		MatchTypes:    []string{"pr.opened"},
		SubjectMode:   store.TriggerSubjectModeSkip,
		ActionType:    store.TriggerActionDispatchAgent,
		ActionPayload: `{"template":"dev","task":"work"}`,
	}

	res, err := trigger.Evaluate(ctx, trigger.EvalInput{
		Event:         ev,
		Triggers:      []*store.Trigger{trSkip},
		Mode:          trigger.EvalDryRun,
		IncludeValues: true,
	}, trigger.EvalDeps{
		Rules:         rules,
		SubjectClaims: claims,
	})
	require.NoError(t, err)
	assert.Zero(t, claims.liveCalls.Load(), "Live must never be called in EvalDryRun")
	require.Len(t, res.Candidates, 1)
	require.NotNil(t, res.Candidates[0].Subject)
	assert.Equal(t, trigger.SubjectPreviewUnknown, res.Candidates[0].Subject.Preview)
	assert.Equal(t, "org/repo#77", res.Candidates[0].Subject.Value)
	assert.Empty(t, res.Candidates[0].Subject.AgentID)
}
