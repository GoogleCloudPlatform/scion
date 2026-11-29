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
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/ruleengine"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/provider"
	s1runtime "github.com/GoogleCloudPlatform/scion/pkg/systemone/runtime"
	s1spec "github.com/GoogleCloudPlatform/scion/pkg/systemone/spec"
)

type daCountingAdapter struct {
	calls atomic.Int64
}

func (a *daCountingAdapter) Name() string    { return "da-fake" }
func (a *daCountingAdapter) Version() string { return "1.0.0" }
func (a *daCountingAdapter) Capabilities(provider.InstanceView) (provider.Capabilities, error) {
	return provider.Capabilities{
		Primitives: map[string]provider.PrimitiveLimits{
			s1spec.PrimitiveBinary: {Supported: true, DistributionCompleteness: s1spec.CompletenessComplete},
			s1spec.PrimitiveChoice: {Supported: true, MinOptions: 2, MaxOptions: 16, DistributionCompleteness: s1spec.CompletenessComplete},
		},
		MaxQuestionsPerRequest: 8,
		MaxInputTokens:         8192,
		Truncation:             provider.TruncationNever,
		ReturnsDistribution:    true,
		SideEffectFree:         true,
		AuthScheme:             provider.AuthScheme{Kind: provider.AuthKindBearer},
	}, nil
}
func (a *daCountingAdapter) Validate(provider.InstanceView, provider.RuleSpec) error { return nil }
func (a *daCountingAdapter) Invoke(context.Context, provider.Transport, provider.InstanceView, provider.ModelRequest) (provider.ModelResult, error) {
	a.calls.Add(1)
	b := true
	return provider.ModelResult{
		Answers: map[string]provider.Answer{
			"q1": {
				QuestionID:   "q1",
				Primitive:    s1spec.PrimitiveBinary,
				Status:       provider.AnswerStatusAnswered,
				Bool:         &b,
				Distribution: map[string]float64{"true": 0.9, "false": 0.1},
			},
		},
	}, nil
}

type daAllowlist map[string][]string

func (a daAllowlist) AllowedInstances(_ context.Context, projectID string) ([]string, error) {
	return a[projectID], nil
}

// TestAdmittedInputKey_EncodeErrorFailsClosedBeforeNewChainRun verifies
// triggers-arch D-A: when AdmittedInputKey fails to encode (returns ""), run
// construction fails closed with ClassFailed / ReasonAdmittedInputKeyUnavailable
// via the normal on_failed path, never calls NewChainRun, makes zero provider
// calls, and never silently ungroups or emits incompatible_group.
func TestAdmittedInputKey_EncodeErrorFailsClosedBeforeNewChainRun(t *testing.T) {
	adapter := &daCountingAdapter{}
	reg := provider.NewRegistry()
	reg.MustRegister(adapter)

	rt := s1runtime.New(s1runtime.Config{
		Registry: reg,
		Instances: s1runtime.StaticInstances(s1runtime.Instance{
			ID:       "inst-da-1",
			Name:     "da-inst",
			Adapter:  adapter.Name(),
			Model:    "fake-model",
			Endpoint: "https://fake.example.test",
			Auth:     s1runtime.InstanceAuth{Kind: "api_key", SecretName: "systemone.instance.inst-da-1"},
			Enabled:  true,
			Revision: 1,
		}),
		Credentials:      s1runtime.StaticCredential("sk-da-test"),
		ProjectAllowlist: daAllowlist{"proj-da": []string{"da-inst"}},
	})
	t.Cleanup(rt.CloseIdleConnections)

	eng := ruleengine.NewEngine()
	celDialect, err := ruleengine.NewCELDialect()
	require.NoError(t, err)
	v1Eng, err := NewCELEngine()
	require.NoError(t, err)
	require.NoError(t, celDialect.RegisterEnvironment(v1Eng))
	v2Eng, err := NewChainCELEngine()
	require.NoError(t, err)
	require.NoError(t, celDialect.RegisterEnvironment(v2Eng))
	require.NoError(t, eng.Register(celDialect))

	require.NoError(t, eng.Register(systemone.NewDialect(systemone.DialectConfig{
		Runtime: rt,
		Enabled: func() bool { return true },
	})))
	require.NoError(t, eng.AllowConsumerDialects(
		ConsumerName,
		ruleengine.Grant(ruleengine.DialectCEL),
		ruleengine.GrantIO(systemone.DialectName),
	))
	require.NoError(t, systemone.RegisterConsumerEnvironment(eng, ConsumerName, SystemOneContentEnv()))

	ev, err := New(eng)
	require.NoError(t, err)

	facts := Facts{
		Surface: SurfaceAgentToUser,
		Message: MessageFacts{Body: "hello world"},
	}
	baseReq := systemone.Request{
		Input:     BuildSystemOneInput(facts),
		ProjectID: "proj-da",
	}
	keyCfg := GroupKeyConfig{
		Consumer:     ConsumerName,
		Dialect:      systemone.DialectName,
		AllowlistRef: "proj-da",
		MaxEvalTime:  DefaultSystemOneSendBudget,
	}

	// Use a valid System One judgment spec (N-D2) so that without the encode
	// error the two policies actually compile, group, and make 1 provider call.
	s1Rule := json.RawMessage(`{
		"spec": {
			"version": 1,
			"binding": {"instance": "da-inst"},
			"questions": [{"id": "q1", "type": "binary", "instructions": "Is this a violation?"}]
		},
		"inputs": ["message.body"]
	}`)
	steps := []ChainStepInput{
		{
			ID:        "j1",
			Role:      StepRoleJudgment,
			Dialect:   StepDialectSystemOne,
			SystemOne: s1Rule,
		},
		{
			ID:      "v1",
			Role:    StepRoleViolation,
			Dialect: StepDialectCEL,
			Expr:    `chain.j1.flags["q1"] == true`,
		},
	}

	soCtx := systemone.WithProjectID(context.Background(), "proj-da")

	// Control (N-D2): without the encode error, both policies compile cleanly,
	// coalesce into a single group (1 provider call total), and both reject.
	controlResults := ev.RunChainPartition(
		soCtx,
		[]ChainPartitionPolicy{
			{PolicyID: "pol-ctrl-1", PolicyName: "policy-a", Revision: 1, Steps: steps, Digest: "sha256:ctrl1"},
			{PolicyID: "pol-ctrl-2", PolicyName: "policy-b", Revision: 1, Steps: steps, Digest: "sha256:ctrl2"},
		},
		"proj-da",
		facts,
		NewSendBudget(),
		DefaultSystemOneSendBudget,
	)
	require.Len(t, controlResults, 2)
	for i, res := range controlResults {
		require.Equal(t, ClassViolation, res.Classification.Class, "control policy %d must reach judgment and reject", i)
	}
	require.Equal(t, int64(1), adapter.calls.Load(), "control must coalesce both policies into 1 provider call")
	adapter.calls.Store(0)

	origEncode := encodeAdmittedInputPayload
	encodeAdmittedInputPayload = func(canonicalAdmittedInputPayload) ([]byte, error) {
		return nil, errors.New("forced encode error")
	}
	t.Cleanup(func() {
		encodeAdmittedInputPayload = origEncode
	})
	require.Empty(t, AdmittedInputKey(baseReq, keyCfg), "forced encode error must yield empty AdmittedInputKey")

	// 1. Direct newPolicyChainRun guard: returns nil run and failed classification before NewChainRun.
	run, rec, preCls := ev.newPolicyChainRun(soCtx, chainRunBuildOptions{
		policyID:         "pol-direct",
		revision:         1,
		steps:            steps,
		digest:           "sha256:direct",
		projectID:        "proj-da",
		facts:            facts,
		baseAct:          NewChainBaseActivation(facts).Map(),
		baseReq:          baseReq,
		keyCfg:           keyCfg,
		admittedInputKey: "",
		soBudget:         DefaultSystemOneSendBudget,
		enableGrouping:   true,
	})
	assert.Nil(t, run, "NewChainRun must not be called when admittedInputKey is empty")
	assert.Nil(t, rec)
	require.NotNil(t, preCls)
	assert.Equal(t, ClassFailed, preCls.Class)
	assert.Equal(t, ReasonAdmittedInputKeyUnavailable, preCls.Reason)
	require.NotNil(t, preCls.ChainProvenance)
	assert.Equal(t, "failed", preCls.ChainProvenance.EngineClass)
	assert.Equal(t, HandlingOutcomeFailed+ReasonAdmittedInputKeyUnavailable, preCls.ChainProvenance.ConsumerHandling)
	assert.Empty(t, preCls.ChainProvenance.Steps)

	// 2. RunChainPartition with two policies that would otherwise group: both fail closed
	// with admitted_input_key_unavailable, zero provider calls, no incompatible_group.
	results := ev.RunChainPartition(
		soCtx,
		[]ChainPartitionPolicy{
			{
				PolicyID:   "pol-1",
				PolicyName: "policy-a",
				Revision:   1,
				Steps:      steps,
				Digest:     "sha256:pol1",
			},
			{
				PolicyID:   "pol-2",
				PolicyName: "policy-b",
				Revision:   1,
				Steps:      steps,
				Digest:     "sha256:pol2",
			},
		},
		"proj-da",
		facts,
		NewSendBudget(),
		DefaultSystemOneSendBudget,
	)
	require.Len(t, results, 2)
	for i, res := range results {
		cls := res.Classification
		assert.Equal(t, ClassFailed, cls.Class, "policy %d", i)
		assert.Equal(t, ReasonAdmittedInputKeyUnavailable, cls.Reason, "policy %d", i)
		assert.NotEqual(t, "incompatible_group", cls.Reason, "policy %d", i)
		require.NotNil(t, cls.ChainProvenance, "policy %d", i)
		assert.Equal(t, "failed", cls.ChainProvenance.EngineClass, "policy %d", i)
		assert.Equal(t, HandlingOutcomeFailed+ReasonAdmittedInputKeyUnavailable, cls.ChainProvenance.ConsumerHandling, "policy %d", i)
		assert.Empty(t, cls.ChainProvenance.Steps, "policy %d: NewChainRun must not have run", i)
		assert.Equal(t, OutcomeReject, ResolveOutcome(cls.Class, cls.Reason, OutcomeReject, OutcomeReject, nil))
		assert.Equal(t, OutcomeAdmit, ResolveOutcome(cls.Class, cls.Reason, OutcomeAdmit, OutcomeAdmit, nil))
	}

	// 3. /test path under forced encode error: also fails closed before NewChainRun with 0 provider calls.
	testCls := ev.EvaluateChainTestWithJudgments(
		soCtx,
		steps,
		"",
		"",
		"proj-da",
		facts,
		nil,
		nil,
		DefaultSystemOneSendBudget,
	)
	assert.Equal(t, ClassFailed, testCls.Class)
	assert.Equal(t, ReasonAdmittedInputKeyUnavailable, testCls.Reason)
	require.NotNil(t, testCls.ChainProvenance)
	assert.Empty(t, testCls.ChainProvenance.Steps)

	assert.Zero(t, adapter.calls.Load(), "zero provider calls allowed when AdmittedInputKey is unavailable")
}
