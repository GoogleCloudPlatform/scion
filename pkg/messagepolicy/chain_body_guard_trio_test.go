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
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/ruleengine"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone"
)

// TestOversizeBodyGuard_EngineInvalidEnrichmentVsPersistedBodyTruncated pins the
// consumer-local provenance mapping trio (triggers-arch N2 + arch-policy-chain):
//  1. Engine StepOutcome.Reason is ruleengine.ReasonInvalidEnrichment (no engine change).
//  2. Persisted ChainDecisionStepTrace.Reason is "body_truncated".
//  3. Consumer Classification.Reason and on_failed_reasons routing are "body_truncated".
//  4. Any other invalid_enrichment error (not wrapping FailedError{body_truncated})
//     remains "invalid_enrichment" on ChainDecisionStepTrace.Reason.
func TestOversizeBodyGuard_EngineInvalidEnrichmentVsPersistedBodyTruncated(t *testing.T) {
	ctx := context.Background()

	chainEng, err := NewChainCELEngine()
	require.NoError(t, err)
	celDial, err := ruleengine.NewCELDialect(chainEng)
	require.NoError(t, err)
	re := ruleengine.NewEngine()
	require.NoError(t, re.Register(celDial))
	require.NoError(t, re.AllowConsumerDialects(ConsumerName, ruleengine.Grant(ruleengine.DialectCEL)))

	ev, err := New(re)
	require.NoError(t, err)

	steps := []ChainStepInput{
		{
			ID:      "v_body",
			Role:    StepRoleViolation,
			Dialect: StepDialectCEL,
			Expr:    `message.body.contains("TAIL_SECRET")`,
		},
		{
			ID:        "j1",
			Role:      StepRoleJudgment,
			Dialect:   StepDialectSystemOne,
			SystemOne: json.RawMessage(`{"dialect":"system_one","inputs":["message.body"],"on_oversize":"truncate","spec":{"version":1,"questions":[{"id":"ok","type":"binary","instructions":"Check."}]}}`),
		},
	}

	oversizeFacts := Facts{
		Surface:   SurfaceAgentToUser,
		Sender:    SenderFacts{Kind: "agent", ID: "a1", Slug: "a1", ProjectID: "proj-1"},
		Recipient: RecipientFacts{Kind: "user", ID: "u1", Slug: "u1"},
		Message:   MessageFacts{Type: "message", Body: strings.Repeat("a", MaxBodyBytes+64) + "TAIL_SECRET"},
	}

	// Drive newPolicyChainRun directly on the index-0 body-referencing CEL step
	// so we inspect the raw engine StepOutcome before consumer provenance assembly.
	run, rec, preCls := ev.newPolicyChainRun(ctx, chainRunBuildOptions{
		policyID:         "pol-trio",
		revision:         1,
		steps:            steps[:1], // CEL step at index 0 triggers enricher refusal immediately
		digest:           "sha256:trio",
		projectID:        "proj-1",
		facts:            oversizeFacts,
		baseAct:          NewChainBaseActivation(oversizeFacts).Map(),
		baseReq:          systemone.Request{Input: BuildSystemOneInput(oversizeFacts), ProjectID: "proj-1"},
		admittedInputKey: "trio-key",
		celTracker:       NewSendBudget(),
		soBudget:         time.Second,
		useCachedCEL:     true,
	})
	require.Nil(t, preCls)
	require.NotNil(t, run)

	out, pend, done, nextErr := run.Next()
	require.NoError(t, nextErr)
	require.Nil(t, pend)
	require.True(t, done)
	require.NotNil(t, out)

	// (1) Engine StepOutcome.Reason is invalid_enrichment.
	assert.Equal(t, ruleengine.StepClassFailed, out.Class)
	assert.Equal(t, ruleengine.ReasonInvalidEnrichment, out.Reason)

	res, _ := run.Result()
	require.Len(t, res.Steps, 1)
	assert.Equal(t, ruleengine.ReasonInvalidEnrichment, res.Steps[0].Reason)

	// Assemble consumer classification & persisted ChainDecisionProvenance.
	cls := classifyChainResultWithMeta(res, steps[:1], rec, nil, "pol-trio", 1, ChainSourceAuthored, "sha256:trio", "", "")

	// (2) Persisted step trace reason is body_truncated.
	require.NotNil(t, cls.ChainProvenance)
	require.Len(t, cls.ChainProvenance.Steps, 1)
	assert.Equal(t, ReasonBodyTruncated, cls.ChainProvenance.Steps[0].Reason)
	assert.Equal(t, HandlingOutcomeFailed+ReasonBodyTruncated, cls.ChainProvenance.Steps[0].Handling)

	// (3) Consumer classification and on_failed_reasons routing are body_truncated.
	assert.Equal(t, ClassFailed, cls.Class)
	assert.Equal(t, ReasonBodyTruncated, cls.Reason)
	assert.Equal(t, OutcomeAdmit, ResolveOutcome(cls.Class, cls.Reason, "", OutcomeReject, map[string]string{ReasonBodyTruncated: OutcomeAdmit}))
	assert.Equal(t, OutcomeReject, ResolveOutcome(cls.Class, cls.Reason, "", OutcomeAdmit, map[string]string{ReasonBodyTruncated: OutcomeReject}))

	// (4) Unrelated invalid_enrichment error is NOT remapped to body_truncated.
	otherRes := ruleengine.ChainResult{
		Stopped: true,
		Deciding: ruleengine.StepOutcome{
			Index:   0,
			Dialect: ruleengine.DialectCEL,
			Kind:    ruleengine.KindFilter,
			Class:   ruleengine.StepClassFailed,
			Reason:  ruleengine.ReasonInvalidEnrichment,
			Err:     errors.New("ruleengine: enricher error: unrelated failure"),
		},
		Steps: []ruleengine.StepOutcome{{
			Index:   0,
			Dialect: ruleengine.DialectCEL,
			Kind:    ruleengine.KindFilter,
			Class:   ruleengine.StepClassFailed,
			Reason:  ruleengine.ReasonInvalidEnrichment,
			Err:     errors.New("ruleengine: enricher error: unrelated failure"),
		}},
	}
	otherCls := classifyChainResultWithMeta(otherRes, steps[:1], nil, nil, "pol-other", 1, ChainSourceAuthored, "sha256:other", "", "")
	require.NotNil(t, otherCls.ChainProvenance)
	require.Len(t, otherCls.ChainProvenance.Steps, 1)
	assert.Equal(t, ruleengine.ReasonInvalidEnrichment, otherCls.ChainProvenance.Steps[0].Reason)
	assert.NotEqual(t, ReasonBodyTruncated, otherCls.Reason)
}
