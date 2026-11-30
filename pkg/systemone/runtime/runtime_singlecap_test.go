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

package runtime_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/systemone/provider"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/runtime"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestSingleSpec_NineQuestionsRejectedBeforeCall verifies O-6 / O-10:
// even when an adapter advertises MaxQuestionsPerRequest == 64, the runtime
// single-spec pre-check enforces SingleSpecQuestionLimit(caps) (<= 8) and fails
// a 9-question single spec before any adapter Invoke call, while an 8-question
// single spec proceeds normally.
func TestSingleSpec_NineQuestionsRejectedBeforeCall(t *testing.T) {
	makeQs := func(n int) []spec.Question {
		qs := make([]spec.Question, n)
		for i := 0; i < n; i++ {
			qs[i] = spec.Question{
				ID:           fmt.Sprintf("q%d", i+1),
				Type:         spec.PrimitiveBinary,
				Instructions: fmt.Sprintf("Question %d?", i+1),
			}
		}
		return qs
	}

	adapter := newFakeAdapter(func(_ context.Context, _ provider.Transport, _ provider.InstanceView, req provider.ModelRequest) (provider.ModelResult, error) {
		answers := make(map[string]provider.Answer, len(req.Rule.Questions))
		bTrue := true
		for _, q := range req.Rule.Questions {
			answers[q.ID] = provider.Answer{
				QuestionID:   q.ID,
				Primitive:    spec.PrimitiveBinary,
				Status:       provider.AnswerStatusAnswered,
				Bool:         &bTrue,
				Distribution: map[string]float64{"true": 0.9, "false": 0.1},
			}
		}
		return provider.ModelResult{
			Answers:       answers,
			ResolvedModel: "jev-1.14.0",
			HTTPStatus:    200,
			Usage:         provider.Usage{InputTokens: 50, OutputTokens: 10},
		}, nil
	})
	require.Equal(t, 64, adapter.caps.MaxQuestionsPerRequest)

	reg := provider.NewRegistry()
	reg.MustRegister(adapter)
	inst := defaultTestInstance()
	rt := runtime.New(runtime.Config{
		Registry:    reg,
		Instances:   runtime.StaticInstances(inst),
		Credentials: runtime.StaticCredential("sk-never-touch-eval"),
	})

	in := runtime.Input{
		Fields: []provider.InputField{
			{Name: spec.ProbeFieldText, Kind: spec.FieldKindText, Value: "hello world", Trust: spec.TrustUntrusted},
		},
	}

	// Build a valid 8-question compiled spec first, then copy and append a 9th
	// question to bypass authoring validation and test the runtime pre-check.
	compiled8 := compileTestSpec(t, `{
		"version": 1,
		"questions": [
			{"id":"q1","type":"binary","instructions":"Q1 on probe.text?"},
			{"id":"q2","type":"binary","instructions":"Q2 on probe.text?"},
			{"id":"q3","type":"binary","instructions":"Q3 on probe.text?"},
			{"id":"q4","type":"binary","instructions":"Q4 on probe.text?"},
			{"id":"q5","type":"binary","instructions":"Q5 on probe.text?"},
			{"id":"q6","type":"binary","instructions":"Q6 on probe.text?"},
			{"id":"q7","type":"binary","instructions":"Q7 on probe.text?"},
			{"id":"q8","type":"binary","instructions":"Q8 on probe.text?"}
		]
	}`, spec.KindJudgments)

	compiled9 := *compiled8
	compiled9.Spec.Questions = makeQs(9)

	// 9-question single spec must fail pre-check before any adapter call.
	dec9, err9 := rt.Evaluate(context.Background(), &compiled9, in, runtime.EvalOptions{
		Consumer:  "probe",
		RuleID:    "rule-9q",
		ProjectID: "proj-1",
	})
	require.Error(t, err9)
	require.NotNil(t, dec9.Eval)
	assert.Equal(t, runtime.ClassFailed, dec9.Eval.Class)
	assert.Equal(t, string(provider.FailNoEligibleInstance), dec9.Eval.Reason)
	assert.Equal(t, 0, adapter.callCount(), "9-question single spec must fail before any adapter call")
	assert.Equal(t, spec.MaxQuestionsPerSpec, provider.SingleSpecQuestionLimit(adapter.caps))

	// 8-question single spec succeeds and invokes the adapter once.
	dec8, err8 := rt.Evaluate(context.Background(), compiled8, in, runtime.EvalOptions{
		Consumer:  "probe",
		RuleID:    "rule-8q",
		ProjectID: "proj-1",
	})
	require.NoError(t, err8)
	require.NotNil(t, dec8.Eval)
	assert.Equal(t, runtime.ClassSuccess, dec8.Eval.Class)
	assert.Equal(t, 1, adapter.callCount())
}
