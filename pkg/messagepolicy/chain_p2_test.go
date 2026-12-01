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
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/messagepolicy"
	"github.com/GoogleCloudPlatform/scion/pkg/ruleengine"
)

// TestEvaluateChain_InEngineBudgetExhaustion closes the P1 review gap: proves
// that budget exhaustion inside ChainRun.Next() (passing the pre-check) yields
// ClassFailed / ReasonBudgetExhausted with Through >= 1.
func TestEvaluateChain_InEngineBudgetExhaustion(t *testing.T) {
	ctx := context.Background()
	ev := newTestChainEvaluator(t)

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
}

// TestIsChainRecipientIndependentCached_SharesCacheWithEvaluateChain verifies
// that compiling the chain independence check with ruleengine.KindFilter shares
// the exact celengine cache entry with EvaluateChain under
// ScopeForPolicy(policyID, revision) (1 cold miss + 1 hit, no double compile).
func TestIsChainRecipientIndependentCached_SharesCacheWithEvaluateChain(t *testing.T) {
	ctx := context.Background()
	celV2, err := messagepolicy.NewChainCELEngine()
	require.NoError(t, err)
	dial, err := ruleengine.NewCELDialect(celV2)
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
			ID:      "v1",
			Role:    messagepolicy.StepRoleViolation,
			Dialect: messagepolicy.StepDialectCEL,
			Expr:    `message.body.contains("SECRET")`,
		},
	}
	indep, err := ev.IsChainRecipientIndependentCached(ctx, "pol-o1", 3, steps)
	require.NoError(t, err)
	assert.True(t, indep)

	afterIndep := celV2.CacheStats()
	assert.Equal(t, uint64(1), afterIndep.Misses, "cold independence check records 1 miss")
	assert.Equal(t, uint64(0), afterIndep.Hits)

	cls := ev.EvaluateChain(ctx, "pol-o1", 3, steps, "", "", messagepolicy.Facts{
		Surface: messagepolicy.SurfaceMentionDelivery,
		Message: messagepolicy.MessageFacts{Body: "contains SECRET"},
	}, messagepolicy.WithBudget(messagepolicy.NewSendBudget()))
	assert.Equal(t, messagepolicy.ClassViolation, cls.Class)

	afterEval := celV2.CacheStats()
	assert.Equal(t, uint64(1), afterEval.Misses, "EvaluateChain must reuse the cache entry warmed by IsChainRecipientIndependentCached")
	assert.Equal(t, uint64(1), afterEval.Hits, "EvaluateChain must hit the shared KindFilter cache entry")
}

// TestEvaluateChainTest_ParityWithEvaluateChain verifies the Integration
// addendum: /test (EvaluateChainTest) and runtime (EvaluateChain) share the
// same scaffold and produce identical verdict, deciding step, through, class,
// reason, and unexecuted steps on the same chain while EvaluateChainTest never
// populates the runtime CEL LRU cache.
func TestEvaluateChainTest_ParityWithEvaluateChain(t *testing.T) {
	ctx := context.Background()
	celV2, err := messagepolicy.NewChainCELEngine()
	require.NoError(t, err)
	dial, err := ruleengine.NewCELDialect(celV2)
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
				Message: messagepolicy.MessageFacts{Body: "contains SECRET"},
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
				Message: messagepolicy.MessageFacts{Body: "all good"},
			},
		},
		{
			name: "runtime div-by-zero -> failed",
			steps: []messagepolicy.ChainStepInput{
				{
					ID:      "boom",
					Role:    messagepolicy.StepRoleViolation,
					Dialect: messagepolicy.StepDialectCEL,
					Expr:    `(1 / (message.attachment_count - 1)) > 0`,
				},
			},
			facts: messagepolicy.Facts{
				Surface: messagepolicy.SurfaceAgentToUser,
				Message: messagepolicy.MessageFacts{AttachmentCount: 1},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			beforeCache := celV2.CacheStats()
			testCls := ev.EvaluateChainTest(ctx, tc.steps, "", "", tc.facts, messagepolicy.WithBudget(messagepolicy.NewSendBudget()))
			afterTestCache := celV2.CacheStats()
			assert.Equal(t, beforeCache.Entries, afterTestCache.Entries, "EvaluateChainTest must not populate the runtime LRU cache")

			rtCls := ev.EvaluateChain(ctx, "pol-parity-"+tc.name, 1, tc.steps, "", "", tc.facts, messagepolicy.WithBudget(messagepolicy.NewSendBudget()))
			assert.Equal(t, rtCls.Class, testCls.Class)
			assert.Equal(t, rtCls.Reason, testCls.Reason)
			assert.Equal(t, rtCls.DecidingReason, testCls.DecidingReason)
			assert.Equal(t, rtCls.DecidingRemediation, testCls.DecidingRemediation)
			require.NotNil(t, rtCls.ChainProvenance)
			require.NotNil(t, testCls.ChainProvenance)
			assert.Equal(t, rtCls.ChainProvenance.Verdict, testCls.ChainProvenance.Verdict)
			assert.Equal(t, rtCls.ChainProvenance.Through, testCls.ChainProvenance.Through)
			assert.Equal(t, rtCls.ChainProvenance.Deciding, testCls.ChainProvenance.Deciding)
			assert.Equal(t, rtCls.ChainProvenance.Unexecuted, testCls.ChainProvenance.Unexecuted)
			assert.Equal(t, rtCls.ChainProvenance.EngineClass, testCls.ChainProvenance.EngineClass)
			assert.Equal(t, rtCls.ChainProvenance.ConsumerHandling, testCls.ChainProvenance.ConsumerHandling)
		})
	}
}
