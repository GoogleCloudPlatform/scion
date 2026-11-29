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

package messagepolicy_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/celengine"
	"github.com/GoogleCloudPlatform/scion/pkg/messagepolicy"
	"github.com/GoogleCloudPlatform/scion/pkg/ruleengine"
)

// TestNewChainBaseActivation_ParityWithNewActivation verifies P1 review Nit 9:
// NewChainBaseActivation shares base fact construction with NewActivation and
// omits only the three reserved legacy judgment_* keys.
func TestNewChainBaseActivation_ParityWithNewActivation(t *testing.T) {
	longBody := strings.Repeat("é", messagepolicy.MaxBodyBytes)
	facts := messagepolicy.Facts{
		Surface: messagepolicy.SurfaceAgentToConversation,
		Sender: messagepolicy.SenderFacts{
			Kind:      "agent",
			ID:        "a-1",
			Slug:      "sender-a",
			ProjectID: "proj-1",
		},
		Recipient: messagepolicy.RecipientFacts{
			Kind: "conversation",
			ID:   "c-1",
			Slug: "team-chat",
		},
		Message: messagepolicy.MessageFacts{
			Type:            "message",
			Body:            longBody,
			HasChoices:      true,
			Urgent:          true,
			AttachmentCount: 3,
		},
		MentionedAgentIDs: []string{"a-2", "a-3"},
		MentionedUserIDs:  []string{"u-1"},
		Conversation: messagepolicy.ConversationFacts{
			Kind:                "group",
			AgentParticipantIDs: []string{"a-1", "a-2"},
			UserParticipantIDs:  []string{"u-1"},
		},
		Judgments: messagepolicy.Judgments{
			Flags:  map[string]bool{"flagged": true},
			Labels: map[string]string{"tone": "rough"},
			Scores: map[string]float64{"conf": 0.9},
		},
	}

	full := messagepolicy.NewActivation(facts).Map()
	base := messagepolicy.NewChainBaseActivation(facts).Map()

	for _, reserved := range messagepolicy.LegacyReservedJudgmentNames() {
		assert.Contains(t, full, reserved)
		assert.NotContains(t, base, reserved, "base activation must omit reserved key %q", reserved)
		delete(full, reserved)
	}
	assert.Equal(t, full, base)
}

// TestEvaluateLegacyCELChain_ParityWithEvaluateViolation differentially compares
// EvaluateViolation (today's path) against EvaluateLegacyCELChain (P2 chain path)
// across L1, L4, L12, L19, and content-free provenance.
func TestEvaluateLegacyCELChain_ParityWithEvaluateViolation(t *testing.T) {
	ctx := context.Background()
	ev := newTestChainEvaluator(t)

	baseFacts := messagepolicy.Facts{
		Surface: messagepolicy.SurfaceAgentToUser,
		Sender: messagepolicy.SenderFacts{
			Kind:      "agent",
			ID:        "sender-1",
			Slug:      "sender-slug",
			ProjectID: "proj-1",
		},
		Recipient: messagepolicy.RecipientFacts{
			Kind: "user",
			ID:   "user-1",
			Slug: "alice",
		},
		Message: messagepolicy.MessageFacts{
			Type: "message",
			Body: "hello SECRET_TOKEN world",
		},
	}

	cases := []struct {
		name       string
		expr       string
		facts      messagepolicy.Facts
		wantClass  string
		wantReason string
	}{
		{
			name:      "L1 violation true",
			expr:      `message.body.contains("SECRET_TOKEN")`,
			facts:     baseFacts,
			wantClass: messagepolicy.ClassViolation,
		},
		{
			name:      "L1 pass false",
			expr:      `message.body.contains("NOT_PRESENT")`,
			facts:     baseFacts,
			wantClass: messagepolicy.ClassPass,
		},
		{
			name:       "L19 missing judgment_flags key fails missing_input",
			expr:       `judgment_flags["urgent"] == true`,
			facts:      baseFacts,
			wantClass:  messagepolicy.ClassFailed,
			wantReason: celengine.ReasonMissingInput,
		},
		{
			name:       "L19 missing judgment_labels key fails missing_input",
			expr:       `judgment_labels["sev"] == "high"`,
			facts:      baseFacts,
			wantClass:  messagepolicy.ClassFailed,
			wantReason: celengine.ReasonMissingInput,
		},
		{
			name:       "L19 missing judgment_scores key fails missing_input",
			expr:       `judgment_scores["score"] > 0.5`,
			facts:      baseFacts,
			wantClass:  messagepolicy.ClassFailed,
			wantReason: celengine.ReasonMissingInput,
		},
		{
			name:      "L19 empty judgment maps bound",
			expr:      `size(judgment_flags) == 0 && size(judgment_labels) == 0 && size(judgment_scores) == 0`,
			facts:     baseFacts,
			wantClass: messagepolicy.ClassViolation,
		},
		{
			name:       "compile error parity",
			expr:       `??? invalid syntax`,
			facts:      baseFacts,
			wantClass:  messagepolicy.ClassFailed,
			wantReason: messagepolicy.ReasonCompileError,
		},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			polID := fmt.Sprintf("legacy-parity-%d", i)
			act := messagepolicy.NewActivation(tc.facts)
			oldCls := ev.EvaluateViolation(ctx, polID+"-old", 1, tc.expr, act, messagepolicy.WithBudget(messagepolicy.NewSendBudget()))
			newCls := ev.EvaluateLegacyCELChain(ctx, polID+"-new", 1, tc.expr, "AUTHOR_REASON_SECRET", "AUTHOR_REM_SECRET", tc.facts, messagepolicy.WithBudget(messagepolicy.NewSendBudget()))

			assert.Equal(t, tc.wantClass, oldCls.Class)
			assert.Equal(t, tc.wantReason, oldCls.Reason)
			assert.Equal(t, oldCls.Class, newCls.Class, "Class must match EvaluateViolation")
			assert.Equal(t, oldCls.Reason, newCls.Reason, "Reason must match EvaluateViolation")

			require.NotNil(t, newCls.ChainProvenance)
			assert.Equal(t, messagepolicy.ChainSourceLegacyMapped, newCls.ChainProvenance.Source)
			assert.Equal(t, 1, newCls.ChainProvenance.Through)
			raw := string(messagepolicy.MarshalChainProvenance(newCls.ChainProvenance))
			assert.NotContains(t, raw, "SECRET_TOKEN")
			assert.NotContains(t, raw, "AUTHOR_REASON_SECRET")
			assert.NotContains(t, raw, "AUTHOR_REM_SECRET")
		})
	}

	t.Run("L19 judgment_scores always empty in legacy enricher", func(t *testing.T) {
		f := baseFacts
		f.Judgments = messagepolicy.Judgments{
			Scores: map[string]float64{"conf": 0.99},
		}
		cls := ev.EvaluateLegacyCELChain(ctx, "legacy-l19-scores", 1, `size(judgment_scores) == 0`, "", "", f, messagepolicy.WithBudget(messagepolicy.NewSendBudget()))
		assert.Equal(t, messagepolicy.ClassViolation, cls.Class)
		require.NotNil(t, cls.ChainProvenance)
		assert.Equal(t, messagepolicy.ChainSourceLegacyMapped, cls.ChainProvenance.Source)
	})

	t.Run("L4 canceled ctx parity", func(t *testing.T) {
		canceledCtx, cancel := context.WithCancel(ctx)
		cancel()
		act := messagepolicy.NewActivation(baseFacts)
		oldCls := ev.EvaluateViolation(canceledCtx, "legacy-cancel-old", 1, `true`, act)
		newCls := ev.EvaluateLegacyCELChain(canceledCtx, "legacy-cancel-new", 1, `true`, "", "", baseFacts)
		assert.Equal(t, oldCls.Class, newCls.Class)
		assert.Equal(t, oldCls.Reason, newCls.Reason)
		assert.Equal(t, messagepolicy.ClassFailed, newCls.Class)
		assert.Equal(t, celengine.ReasonCanceled, newCls.Reason)
		require.NotNil(t, newCls.ChainProvenance)
		assert.Equal(t, messagepolicy.ChainSourceLegacyMapped, newCls.ChainProvenance.Source)
	})

	t.Run("L4 pre-exhausted budget parity", func(t *testing.T) {
		mkExhausted := func() *ruleengine.BudgetTracker {
			tr := ruleengine.NewBudgetTracker(time.Nanosecond)
			tr.Charge(time.Millisecond)
			return tr
		}
		act := messagepolicy.NewActivation(baseFacts)
		oldCls := ev.EvaluateViolation(ctx, "legacy-budget-old", 1, `true`, act, messagepolicy.WithBudget(mkExhausted()))
		newCls := ev.EvaluateLegacyCELChain(ctx, "legacy-budget-new", 1, `true`, "", "", baseFacts, messagepolicy.WithBudget(mkExhausted()))
		assert.Equal(t, oldCls.Class, newCls.Class)
		assert.Equal(t, oldCls.Reason, newCls.Reason)
		assert.Equal(t, messagepolicy.ClassFailed, newCls.Class)
		assert.Equal(t, messagepolicy.ReasonBudgetExhausted, newCls.Reason)
		require.NotNil(t, newCls.ChainProvenance)
		assert.Equal(t, messagepolicy.ChainSourceLegacyMapped, newCls.ChainProvenance.Source)
	})
}

// TestEvaluateLegacyCELChain_LazySourceCompileAndCacheInvalidationParity pins
// A1 §4 D1 / L12 (compile charged lazily at reach via ChainElementSource) and
// EM ruling #5 (per-policy ScopeForPolicy cache hit and invalidation parity).
func TestEvaluateLegacyCELChain_LazySourceCompileAndCacheInvalidationParity(t *testing.T) {
	ctx := context.Background()

	t.Run("L12 compile error inside ChainRun charges send tracker lazily (kills eager/Compiled mutant)", func(t *testing.T) {
		coldEv := newTestChainEvaluator(t)
		const initialBudget = 10 * time.Second
		tracker := ruleengine.NewBudgetTracker(initialBudget)

		cls := coldEv.EvaluateLegacyCELChain(ctx, "pol-l12-bad", 1, "??? invalid cel", "", "", messagepolicy.Facts{}, messagepolicy.WithBudget(tracker))
		assert.Equal(t, messagepolicy.ClassFailed, cls.Class)
		assert.Equal(t, messagepolicy.ReasonCompileError, cls.Reason)
		assert.Less(t, tracker.Remaining(), initialBudget, "Source-form compile must be charged to the send tracker")
		require.NotNil(t, cls.ChainProvenance)
		assert.Equal(t, messagepolicy.ChainSourceLegacyMapped, cls.ChainProvenance.Source)
		// Source-form compilation runs inside ChainRun.Next(), so step 0 is
		// reached and recorded (Through == 1, Steps len 1). An eager pre-compile
		// mutant would return pre-run provenance with Through == 0.
		assert.Equal(t, 1, cls.ChainProvenance.Through, "Source-form compile must happen inside ChainRun.Next() at reach, not eagerly before NewChainRun")
		require.Len(t, cls.ChainProvenance.Steps, 1)
		assert.Equal(t, "violation", cls.ChainProvenance.Steps[0].ID)
		assert.Equal(t, "failed", cls.ChainProvenance.Steps[0].Class)
		assert.Equal(t, messagepolicy.ReasonCompileError, cls.ChainProvenance.Steps[0].Reason)
	})

	t.Run("EM ruling 5 cache hit and invalidation parity with EvaluateViolation", func(t *testing.T) {
		celV1, err := messagepolicy.NewCELEngine()
		require.NoError(t, err)
		celV2, err := messagepolicy.NewChainCELEngine()
		require.NoError(t, err)
		dial, err := ruleengine.NewCELDialect(celV1, celV2)
		require.NoError(t, err)
		eng := ruleengine.NewEngine()
		require.NoError(t, eng.Register(dial))
		require.NoError(t, eng.AllowConsumerDialects(
			messagepolicy.ConsumerName,
			ruleengine.Grant(ruleengine.DialectCEL),
		))
		ev, err := messagepolicy.New(eng)
		require.NoError(t, err)

		facts := messagepolicy.Facts{
			Surface: messagepolicy.SurfaceAgentToUser,
			Message: messagepolicy.MessageFacts{Body: "match-me"},
		}
		expr := `message.body.contains("match-me")`

		// First call: cold cache miss populates ScopeForPolicy("pol-cache", 1).
		cls1 := ev.EvaluateLegacyCELChain(ctx, "pol-cache", 1, expr, "", "", facts, messagepolicy.WithBudget(messagepolicy.NewSendBudget()))
		assert.Equal(t, messagepolicy.ClassViolation, cls1.Class)
		statsAfterMiss := celV1.CacheStats()
		assert.Equal(t, uint64(1), statsAfterMiss.Misses)
		assert.Equal(t, uint64(0), statsAfterMiss.Hits)

		// Second call at same (policyID, revision): cache hit.
		cls2 := ev.EvaluateLegacyCELChain(ctx, "pol-cache", 1, expr, "", "", facts, messagepolicy.WithBudget(messagepolicy.NewSendBudget()))
		assert.Equal(t, messagepolicy.ClassViolation, cls2.Class)
		statsAfterHit := celV1.CacheStats()
		assert.Equal(t, uint64(1), statsAfterHit.Misses)
		assert.Equal(t, uint64(1), statsAfterHit.Hits)

		// Invalidate("pol-cache", 1) must evict the Source-form cache entry (exact scope match).
		ev.Invalidate("pol-cache", 1)
		cls3 := ev.EvaluateLegacyCELChain(ctx, "pol-cache", 1, expr, "", "", facts, messagepolicy.WithBudget(messagepolicy.NewSendBudget()))
		assert.Equal(t, messagepolicy.ClassViolation, cls3.Class)
		statsAfterInvalidate := celV1.CacheStats()
		assert.Equal(t, uint64(2), statsAfterInvalidate.Misses, "Invalidate(policyID, revision) must evict legacy Source-form entry")
	})
}

// TestEvaluateChain_InEngineBudgetExhaustion closes the P1 review gap: proves
// that budget exhaustion inside ChainRun.Next() (passing the pre-check) yields
// ClassFailed / ReasonBudgetExhausted with Through >= 1.
func TestEvaluateChain_InEngineBudgetExhaustion(t *testing.T) {
	ctx := context.Background()
	ev := newTestChainEvaluator(t)

	// Warm up the compile cache with empty facts so warm-up never approaches the
	// per-rule timeout under -race, then pass a 1ns positive tracker. A 1ns
	// tracker deterministically passes the Exhausted() precheck (0 < 1ns);
	// CachedCompile's elapsed charge then exhausts the tracker so the engine
	// fails at its step-entry budget check (ruleengine/chain.go:817, or
	// source-compile accounting for legacy Source-form) with Through == 1,
	// without relying on a fragile mid-evaluation wall-clock margin.
	warmFacts := messagepolicy.Facts{
		Surface: messagepolicy.SurfaceAgentToUser,
	}
	items := make([]string, 20)
	for i := range items {
		items[i] = fmt.Sprintf("item-%03d", i)
	}
	evalFacts := messagepolicy.Facts{
		Surface:           messagepolicy.SurfaceAgentToUser,
		MentionedAgentIDs: items,
	}
	expr := `mentioned_agent_ids.exists(x, mentioned_agent_ids.exists(y, x + ":" + y == "never"))`

	t.Run("authored EvaluateChain in-engine exhaustion", func(t *testing.T) {
		steps := []messagepolicy.ChainStepInput{
			{ID: "heavy", Role: messagepolicy.StepRoleViolation, Dialect: messagepolicy.StepDialectCEL, Expr: expr},
		}
		warmCls := ev.EvaluateChain(ctx, "pol-in-engine", 1, steps, "", "", warmFacts, messagepolicy.WithBudget(messagepolicy.NewSendBudget()))
		require.Equal(t, messagepolicy.ClassPass, warmCls.Class)

		tracker := ruleengine.NewBudgetTracker(1 * time.Nanosecond)
		require.False(t, tracker.Exhausted(), "1ns tracker must pass precheck")
		cls := ev.EvaluateChain(ctx, "pol-in-engine", 1, steps, "", "", evalFacts, messagepolicy.WithBudget(tracker))
		assert.Equal(t, messagepolicy.ClassFailed, cls.Class)
		assert.Equal(t, messagepolicy.ReasonBudgetExhausted, cls.Reason)
		require.NotNil(t, cls.ChainProvenance)
		assert.Equal(t, "budget", cls.ChainProvenance.EngineClass)
		assert.Equal(t, messagepolicy.HandlingOutcomeFailed+messagepolicy.ReasonBudgetExhausted, cls.ChainProvenance.ConsumerHandling)
		// Through == 1 proves the exhaustion occurred inside ChainRun.Next(), not at precheck.
		assert.Equal(t, 1, cls.ChainProvenance.Through, "budget exhaustion must occur in-engine, not at precheck")
	})

	t.Run("legacy EvaluateLegacyCELChain in-engine exhaustion", func(t *testing.T) {
		warmCls := ev.EvaluateLegacyCELChain(ctx, "pol-legacy-in-engine", 1, expr, "", "", warmFacts, messagepolicy.WithBudget(messagepolicy.NewSendBudget()))
		require.Equal(t, messagepolicy.ClassPass, warmCls.Class)

		tracker := ruleengine.NewBudgetTracker(1 * time.Nanosecond)
		require.False(t, tracker.Exhausted(), "1ns tracker must pass precheck")
		cls := ev.EvaluateLegacyCELChain(ctx, "pol-legacy-in-engine", 1, expr, "", "", evalFacts, messagepolicy.WithBudget(tracker))
		assert.Equal(t, messagepolicy.ClassFailed, cls.Class)
		assert.Equal(t, messagepolicy.ReasonBudgetExhausted, cls.Reason)
		require.NotNil(t, cls.ChainProvenance)
		assert.Equal(t, messagepolicy.ChainSourceLegacyMapped, cls.ChainProvenance.Source)
		assert.Equal(t, "budget", cls.ChainProvenance.EngineClass)
		assert.Equal(t, 1, cls.ChainProvenance.Through, "budget exhaustion must occur in-engine, not at precheck")
		raw, err := json.Marshal(cls.ChainProvenance)
		require.NoError(t, err)
		assert.Contains(t, string(raw), `"source":"legacy_mapped"`)
	})
}

// TestBuildLegacyJudgmentEnricherMap_JSONShapedOnly verifies SEC-S2-L1 / #9798:
// reserved legacy judgment enricher additions are strictly JSON-shaped
// (maps/primitives only; no structs, no []byte, no non-UTC time values) and
// judgment_scores is always empty (L19).
func TestBuildLegacyJudgmentEnricherMap_JSONShapedOnly(t *testing.T) {
	legacyMap := messagepolicy.BuildLegacyJudgmentEnricherMap(messagepolicy.Judgments{
		Flags:  map[string]bool{"is_urgent": true},
		Labels: map[string]string{"severity": "high"},
		Scores: map[string]float64{"ignored": 0.9},
	})
	assertJSONShaped(t, legacyMap)
	legacyRaw, err := json.Marshal(legacyMap)
	require.NoError(t, err)
	assert.JSONEq(t, `{"judgment_flags":{"is_urgent":true},"judgment_labels":{"severity":"high"},"judgment_scores":{}}`, string(legacyRaw))
}

// TestIsRecipientIndependentCached_SharesCacheWithEvaluateLegacyCELChain
// verifies Review O1: compiling the independence check with ruleengine.KindFilter
// shares the exact celengine cache entry with EvaluateLegacyCELChain under
// ScopeForPolicy(policyID, revision) (1 cold miss + 1 hit, no double compile).
func TestIsRecipientIndependentCached_SharesCacheWithEvaluateLegacyCELChain(t *testing.T) {
	ctx := context.Background()
	celV1, err := messagepolicy.NewCELEngine()
	require.NoError(t, err)
	celV2, err := messagepolicy.NewChainCELEngine()
	require.NoError(t, err)
	dial, err := ruleengine.NewCELDialect(celV1, celV2)
	require.NoError(t, err)
	eng := ruleengine.NewEngine()
	require.NoError(t, eng.Register(dial))
	require.NoError(t, eng.AllowConsumerDialects(
		messagepolicy.ConsumerName,
		ruleengine.Grant(ruleengine.DialectCEL),
	))
	ev, err := messagepolicy.New(eng)
	require.NoError(t, err)

	expr := `message.body.contains("SECRET")`
	indep, err := ev.IsRecipientIndependentCached(ctx, "pol-o1", 3, expr, "")
	require.NoError(t, err)
	assert.True(t, indep)

	afterIndep := celV1.CacheStats()
	assert.Equal(t, uint64(1), afterIndep.Misses, "cold independence check records 1 miss")
	assert.Equal(t, uint64(0), afterIndep.Hits)

	cls := ev.EvaluateLegacyCELChain(ctx, "pol-o1", 3, expr, "", "", messagepolicy.Facts{
		Surface: messagepolicy.SurfaceMentionDelivery,
		Message: messagepolicy.MessageFacts{Body: "contains SECRET"},
	}, messagepolicy.WithBudget(messagepolicy.NewSendBudget()))
	assert.Equal(t, messagepolicy.ClassViolation, cls.Class)

	afterEval := celV1.CacheStats()
	assert.Equal(t, uint64(1), afterEval.Misses, "EvaluateLegacyCELChain must reuse the cache entry warmed by IsRecipientIndependentCached")
	assert.Equal(t, uint64(1), afterEval.Hits, "EvaluateLegacyCELChain must hit the shared KindFilter cache entry")
}

// TestEvaluateChainTest_ParityWithEvaluateChain verifies the Integration
// addendum: /test (EvaluateChainTest) and runtime (EvaluateChain) share the
// same scaffold and produce identical verdict, deciding step, through, class,
// reason, and unexecuted steps on the same chain while EvaluateChainTest never
// populates the runtime CEL LRU cache.
func TestEvaluateChainTest_ParityWithEvaluateChain(t *testing.T) {
	ctx := context.Background()
	celV1, err := messagepolicy.NewCELEngine()
	require.NoError(t, err)
	celV2, err := messagepolicy.NewChainCELEngine()
	require.NoError(t, err)
	dial, err := ruleengine.NewCELDialect(celV1, celV2)
	require.NoError(t, err)
	eng := ruleengine.NewEngine()
	require.NoError(t, eng.Register(dial))
	require.NoError(t, eng.AllowConsumerDialects(
		messagepolicy.ConsumerName,
		ruleengine.Grant(ruleengine.DialectCEL),
	))
	ev, err := messagepolicy.New(eng)
	require.NoError(t, err)

	steps := []messagepolicy.ChainStepInput{
		{
			ID:      "only_user",
			Role:    messagepolicy.StepRoleGuard,
			Dialect: messagepolicy.StepDialectCEL,
			Expr:    `surface == "agent_to_user"`,
		},
		{
			ID:          "no_secret",
			Role:        messagepolicy.StepRoleViolation,
			Dialect:     messagepolicy.StepDialectCEL,
			Expr:        `message.body.contains("SECRET")`,
			Reason:      "Step blocked SECRET",
			Remediation: "Remove SECRET",
		},
	}

	cases := []struct {
		name  string
		steps []messagepolicy.ChainStepInput
		facts messagepolicy.Facts
	}{
		{
			name:  "guard false -> skip_policy",
			steps: steps,
			facts: messagepolicy.Facts{
				Surface: messagepolicy.SurfaceAgentToConversation,
				Message: messagepolicy.MessageFacts{Body: "SECRET"},
			},
		},
		{
			name:  "guard true + violation true -> reject",
			steps: steps,
			facts: messagepolicy.Facts{
				Surface: messagepolicy.SurfaceAgentToUser,
				Message: messagepolicy.MessageFacts{Body: "contains SECRET"},
			},
		},
		{
			name:  "guard true + violation false -> allow",
			steps: steps,
			facts: messagepolicy.Facts{
				Surface: messagepolicy.SurfaceAgentToUser,
				Message: messagepolicy.MessageFacts{Body: "clean message"},
			},
		},
		{
			name: "unsupported judgment step -> chain_unsupported",
			steps: []messagepolicy.ChainStepInput{
				{ID: "j1", Role: messagepolicy.StepRoleJudgment, Dialect: messagepolicy.StepDialectSystemOne},
			},
			facts: messagepolicy.Facts{Surface: messagepolicy.SurfaceAgentToUser},
		},
	}

	// Run all /test cases first and confirm zero runtime cache churn.
	testResults := make([]messagepolicy.Classification, len(cases))
	for i, tc := range cases {
		testResults[i] = ev.EvaluateChainTest(ctx, tc.steps, "chain default", "chain rem", tc.facts, messagepolicy.WithBudget(messagepolicy.NewSendBudget()))
	}
	assert.Equal(t, uint64(0), celV2.CacheStats().Misses, "EvaluateChainTest must not populate runtime LRU cache")
	assert.Equal(t, uint64(0), celV2.CacheStats().Hits)

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			testCls := testResults[i]
			rtCls := ev.EvaluateChain(ctx, fmt.Sprintf("pol-parity-%d", i), 1, tc.steps, "chain default", "chain rem", tc.facts, messagepolicy.WithBudget(messagepolicy.NewSendBudget()))

			assert.Equal(t, rtCls.Class, testCls.Class)
			assert.Equal(t, rtCls.Reason, testCls.Reason)
			assert.Equal(t, rtCls.DecidingReason, testCls.DecidingReason)
			assert.Equal(t, rtCls.DecidingRemediation, testCls.DecidingRemediation)
			require.NotNil(t, rtCls.ChainProvenance)
			require.NotNil(t, testCls.ChainProvenance)
			assert.Equal(t, rtCls.ChainProvenance.Verdict, testCls.ChainProvenance.Verdict)
			assert.Equal(t, rtCls.ChainProvenance.Deciding, testCls.ChainProvenance.Deciding)
			assert.Equal(t, rtCls.ChainProvenance.Through, testCls.ChainProvenance.Through)
			assert.Equal(t, rtCls.ChainProvenance.EngineClass, testCls.ChainProvenance.EngineClass)
			assert.Equal(t, rtCls.ChainProvenance.ConsumerHandling, testCls.ChainProvenance.ConsumerHandling)
			assert.Equal(t, rtCls.ChainProvenance.Unexecuted, testCls.ChainProvenance.Unexecuted)
		})
	}
}
