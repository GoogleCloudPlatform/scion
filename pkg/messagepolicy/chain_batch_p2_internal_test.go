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

package messagepolicy

import (
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/ruleengine"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/provider"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestClassifyChainResult_DeterministicCloning_P2 pins arch-policy-chain P2
// (Part I (B)(iii)) for BOTH deterministic clone triggers without mutating the
// shared read-only source Evaluation:
//  1. Rule.RuleID != policyID on a non-secondary step;
//  2. sharedBatchEval == true (identical *Evaluation pointer shared with another
//     non-secondary member in the same round).
func TestClassifyChainResult_DeterministicCloning_P2(t *testing.T) {
	steps := []ChainStepInput{{
		ID:      "j0",
		Role:    StepRoleJudgment,
		Dialect: StepDialectSystemOne,
	}}

	t.Run("trigger1_ruleID_mismatch_clones_without_mutating_source", func(t *testing.T) {
		sharedSrc := &systemone.Evaluation{
			EvalID: "eval-leader-orig",
			Rule:   systemone.RuleRef{Consumer: ConsumerName, RuleID: "pol-leader", Revision: 1},
			Class:  systemone.ClassFailed,
			Reason: string(provider.FailUnavailable),
			Usage:  &provider.Usage{InputTokens: 200, OutputTokens: 20},
		}
		srcSnapshot := *sharedSrc
		usageSnapshot := *sharedSrc.Usage
		srcSnapshot.Usage = &usageSnapshot

		res := ruleengine.ChainResult{
			Steps: []ruleengine.StepOutcome{{
				Index:   0,
				Dialect: StepDialectSystemOne,
				Kind:    ruleengine.KindJudgment,
				Class:   ruleengine.StepClassFailed,
				Reason:  string(provider.FailUnavailable),
				Err:     &systemone.EvaluationError{Eval: sharedSrc},
				Provenance: map[string]any{
					ruleengine.ProvenanceKeyBatch: ruleengine.BatchSummary{ID: "bat-1", Size: 2, Questions: 2},
				},
			}},
		}

		cls := classifyChainResultWithMeta(res, steps, nil, nil, "pol-member-2", 7, ChainSourceAuthored, "dig", "", "")
		require.NotNil(t, cls.Evaluation)
		assert.NotSame(t, sharedSrc, cls.Evaluation, "must clone, never reuse shared pointer")
		assert.NotEqual(t, "eval-leader-orig", cls.Evaluation.EvalID, "clone must get fresh EvalID")
		assert.Equal(t, "pol-member-2", cls.Evaluation.Rule.RuleID)
		assert.Equal(t, int64(7), cls.Evaluation.Rule.Revision)
		assert.Nil(t, cls.Evaluation.Usage, "clone must clear Usage")
		assert.False(t, cls.Evaluation.CacheHit, "distinct batch member clone must have cache_hit=false")
		assert.Empty(t, cls.SourceEvalID, "distinct batch member clone must have no source_eval_id")

		// Whole-struct snapshot compare: ANY mutation of source (incl. CacheHit, S11) fails.
		assert.Equal(t, srcSnapshot, *sharedSrc, "shared source Evaluation must remain completely unmutated")
	})

	t.Run("trigger2_shared_pointer_in_round_clones_without_mutating_source", func(t *testing.T) {
		sharedSrc := &systemone.Evaluation{
			EvalID: "eval-shared-ptr",
			Rule:   systemone.RuleRef{Consumer: ConsumerName, RuleID: "pol-same", Revision: 3},
			Class:  systemone.ClassFailed,
			Reason: string(provider.FailUnavailable),
			Usage:  &provider.Usage{InputTokens: 300, OutputTokens: 30},
		}
		srcSnapshot := *sharedSrc
		usageSnapshot := *sharedSrc.Usage
		srcSnapshot.Usage = &usageSnapshot

		res := ruleengine.ChainResult{
			Steps: []ruleengine.StepOutcome{{
				Index:   0,
				Dialect: StepDialectSystemOne,
				Kind:    ruleengine.KindJudgment,
				Class:   ruleengine.StepClassFailed,
				Reason:  string(provider.FailUnavailable),
				Err:     &systemone.EvaluationError{Eval: sharedSrc},
			}},
		}
		gp := map[int]stepGroupProvenance{0: {sharedBatchEval: true}}

		cls := classifyChainResultWithMeta(res, steps, nil, gp, "pol-same", 3, ChainSourceAuthored, "dig", "", "")
		require.NotNil(t, cls.Evaluation)
		assert.NotSame(t, sharedSrc, cls.Evaluation, "shared pointer in same round must clone even if RuleID matches")
		assert.NotEqual(t, "eval-shared-ptr", cls.Evaluation.EvalID)
		assert.Nil(t, cls.Evaluation.Usage)
		assert.False(t, cls.Evaluation.CacheHit)
		assert.Empty(t, cls.SourceEvalID)

		// Whole-struct snapshot compare (kills S11).
		assert.Equal(t, srcSnapshot, *sharedSrc, "shared source Evaluation must remain completely unmutated")
	})
}
