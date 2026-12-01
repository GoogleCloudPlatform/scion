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
	"strings"
	"sync/atomic"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/systemone/provider"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/provider/geminidecisions"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/provider/jevwire"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/runtime"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type attestedFakeAdapter struct {
	*fakeAdapter
	attestations []provider.BatchAttestation
}

func (a *attestedFakeAdapter) BatchAttestations() []provider.BatchAttestation {
	return a.attestations
}

func newAttestedFakeAdapter(
	expectedServed string,
	invokeFn func(ctx context.Context, t provider.Transport, inst provider.InstanceView, req provider.ModelRequest) (provider.ModelResult, error),
) *attestedFakeAdapter {
	base := newFakeAdapter(invokeFn)
	return &attestedFakeAdapter{
		fakeAdapter: base,
		attestations: []provider.BatchAttestation{{
			Key: provider.BatchAttestationKey{
				Adapter:        base.name,
				AdapterVersion: base.version,
				Model:          "jev-1.14.0",
			},
			MaxQuestions:        16,
			ManifestSHA256:      "2782189eaf5c33bd9da39005308f35932e0c6eed509f28f7cf4ffd832f1adb96",
			ExpectedServedModel: expectedServed,
		}},
	}
}

func TestSystemOneBatch_IDsLossless(t *testing.T) {
	maxLenID := "a" + strings.Repeat("b", 63) // 64 chars, matches ^[a-z][a-z0-9_]{0,63}$
	require.Len(t, maxLenID, 64)

	var gotWireIDs []string
	adapter := newAttestedFakeAdapter("jev-1.14.0", func(_ context.Context, _ provider.Transport, _ provider.InstanceView, req provider.ModelRequest) (provider.ModelResult, error) {
		gotWireIDs = append([]string(nil), req.Questions...)
		answers := make(map[string]provider.Answer, len(req.Rule.Questions))
		for i, q := range req.Rule.Questions {
			val := i%2 == 0
			pTrue := 0.9
			if !val {
				pTrue = 0.1
			}
			answers[q.ID] = provider.Answer{
				QuestionID:   q.ID,
				Primitive:    spec.PrimitiveBinary,
				Status:       provider.AnswerStatusAnswered,
				Bool:         boolPtr(val),
				Distribution: map[string]float64{"true": pTrue, "false": 1 - pTrue},
			}
		}
		return provider.ModelResult{
			Answers:       answers,
			ResolvedModel: "jev-1.14.0",
			HTTPStatus:    200,
			Usage:         provider.Usage{InputTokens: 120, OutputTokens: 20},
		}, nil
	})

	reg := provider.NewRegistry()
	reg.MustRegister(adapter)
	rt := runtime.New(runtime.Config{
		Registry:    reg,
		Instances:   runtime.StaticInstances(defaultTestInstance()),
		Credentials: runtime.StaticCredential("sk-test"),
	})

	// Spec 1 has authored "x" and literal "q1"; Spec 2 also has authored "x" (collision) and 64-char maxLenID.
	c1 := compileTestSpec(t, `{
		"version": 1,
		"questions": [
			{"id":"x","type":"binary","instructions":"Spec1 x on probe.text?"},
			{"id":"q1","type":"binary","instructions":"Spec1 literal q1 on probe.text?"}
		]
	}`, spec.KindJudgments)
	c2 := compileTestSpec(t, `{
		"version": 1,
		"questions": [
			{"id":"x","type":"binary","instructions":"Spec2 colliding x on probe.text?"},
			{"id":"`+maxLenID+`","type":"binary","instructions":"Spec2 64-char id on probe.text?"}
		]
	}`, spec.KindJudgments)

	in := runtime.Input{
		Fields: []provider.InputField{{Name: spec.ProbeFieldText, Kind: spec.FieldKindText, Value: "hello", Trust: spec.TrustUntrusted}},
	}
	outcomes, err := rt.EvaluateBatch(context.Background(), []runtime.BatchEvalItem{
		{Compiled: c1, Input: in, Opts: runtime.EvalOptions{Consumer: "policy", RuleID: "r1", ProjectID: "p1"}, QuestionIDs: []string{"q1", "q2"}},
		{Compiled: c2, Input: in, Opts: runtime.EvalOptions{Consumer: "policy", RuleID: "r2", ProjectID: "p1"}, QuestionIDs: []string{"q3", "q4"}},
	})
	require.NoError(t, err)
	require.Len(t, outcomes, 2)
	assert.Equal(t, []string{"q1", "q2", "q3", "q4"}, gotWireIDs)
	assert.Equal(t, 1, adapter.callCount())

	require.NoError(t, outcomes[0].Err)
	require.NoError(t, outcomes[1].Err)
	assert.Equal(t, []string{"q1", "q2"}, outcomes[0].AnsweredIDs)
	assert.Equal(t, []string{"q3", "q4"}, outcomes[1].AnsweredIDs)

	// Verify lossless authored IDs and distinct boolean answers per item.
	ev1 := outcomes[0].Decision.Eval
	ev2 := outcomes[1].Decision.Eval
	require.Contains(t, ev1.Answers, "x")
	require.Contains(t, ev1.Answers, "q1")
	assert.True(t, *ev1.Answers["x"].Bool)
	assert.False(t, *ev1.Answers["q1"].Bool)

	require.Contains(t, ev2.Answers, "x")
	require.Contains(t, ev2.Answers, maxLenID)
	assert.True(t, *ev2.Answers["x"].Bool)
	assert.False(t, *ev2.Answers[maxLenID].Bool)
}

func TestSystemOneBatch_AttestationGating(t *testing.T) {
	reg := provider.NewRegistry()
	reg.MustRegister(geminidecisions.New())
	reg.MustRegister(jevwire.NewTypeSafe())

	compiled := compileTestSpec(t, `{
		"version": 1,
		"questions": [{"id":"q1","type":"binary","instructions":"Check probe.text?"}]
	}`, spec.KindJudgments)

	t.Run("gemini_configured_alias_attested_16", func(t *testing.T) {
		inst := runtime.Instance{
			ID: "g1", Name: "gemini-1", Adapter: geminidecisions.AdapterName,
			Model: geminidecisions.KnownModelGeminiDecision1, Enabled: true,
		}
		rt := runtime.New(runtime.Config{Registry: reg, Instances: runtime.StaticInstances(inst)})
		cfg, ok := rt.ResolveBatchConfig(compiled)
		require.True(t, ok)
		assert.Equal(t, 16, cfg.QuestionLimit)
		assert.NotEmpty(t, cfg.CompatKey)
	})

	t.Run("jev_pinned_1140_attested_aliases_singleton", func(t *testing.T) {
		for _, tc := range []struct {
			model string
			want  bool
		}{
			{model: "jev-1.14.0", want: true},
			{model: "jev-latest", want: false},
			{model: "jev-preview", want: false},
		} {
			inst := runtime.Instance{
				ID: "j1", Name: "ts-1", Adapter: jevwire.AdapterNameTypeSafe,
				Model: tc.model, Enabled: true,
			}
			rt := runtime.New(runtime.Config{Registry: reg, Instances: runtime.StaticInstances(inst)})
			cfg, ok := rt.ResolveBatchConfig(compiled)
			assert.Equal(t, tc.want, ok, "model=%s", tc.model)
			if tc.want {
				assert.Equal(t, 16, cfg.QuestionLimit)
			}
		}
	})

	t.Run("R2_unknown_extra_option_runs_singleton", func(t *testing.T) {
		inst := runtime.Instance{
			ID: "j1", Name: "ts-1", Adapter: jevwire.AdapterNameTypeSafe,
			Model: "jev-1.14.0", Enabled: true,
			Options: map[string]string{"quota_project": "extra-proj"},
		}
		rt := runtime.New(runtime.Config{Registry: reg, Instances: runtime.StaticInstances(inst)})
		_, ok := rt.ResolveBatchConfig(compiled)
		assert.False(t, ok, "extra option must fail closed to singleton")
	})

	t.Run("unbound_pool_with_two_instances_runs_singleton", func(t *testing.T) {
		i1 := runtime.Instance{ID: "j1", Name: "ts-1", Adapter: jevwire.AdapterNameTypeSafe, Model: "jev-1.14.0", Enabled: true}
		i2 := runtime.Instance{ID: "j2", Name: "ts-2", Adapter: jevwire.AdapterNameTypeSafe, Model: "jev-1.14.0", Enabled: true}
		rt := runtime.New(runtime.Config{Registry: reg, Instances: runtime.StaticInstances(i1, i2)})
		_, ok := rt.ResolveBatchConfig(compiled)
		assert.False(t, ok, "unbound pool with >1 enabled instances must not batch")
	})
}

func TestSystemOneBatch_ServedVersionMismatch_SurvivesRebuild(t *testing.T) {
	cases := []struct {
		name          string
		resolvedModel string
		notes         []string
	}{
		{name: "different_served_version", resolvedModel: "jev-1.15.0"},
		{name: "R3_unreported_served_model", resolvedModel: ""},
		{name: "R3_alias_reported_served_model", resolvedModel: "jev-1.14.0", notes: []string{provider.NoteModelAliasReported}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			adapter := newAttestedFakeAdapter("jev-1.14.0", func(_ context.Context, _ provider.Transport, _ provider.InstanceView, req provider.ModelRequest) (provider.ModelResult, error) {
				answers := make(map[string]provider.Answer, len(req.Rule.Questions))
				for _, q := range req.Rule.Questions {
					answers[q.ID] = provider.Answer{
						QuestionID:   q.ID,
						Primitive:    spec.PrimitiveBinary,
						Status:       provider.AnswerStatusAnswered,
						Bool:         boolPtr(true),
						Distribution: map[string]float64{"true": 0.9, "false": 0.1},
					}
				}
				return provider.ModelResult{
					Answers:       answers,
					ResolvedModel: tc.resolvedModel,
					Notes:         tc.notes,
					HTTPStatus:    200,
					Usage:         provider.Usage{InputTokens: 80, OutputTokens: 10},
				}, nil
			})

			reg := provider.NewRegistry()
			reg.MustRegister(adapter)
			revertStore := runtime.NewBatchRevertStore()
			var revertCallbackCount atomic.Int32

			newRT := func() *runtime.Runtime {
				return runtime.New(runtime.Config{
					Registry:    reg,
					Instances:   runtime.StaticInstances(defaultTestInstance()),
					Credentials: runtime.StaticCredential("sk-test"),
					OnBatchAttestationRevert: func(provider.BatchAttestationKey, string, string) {
						revertCallbackCount.Add(1)
					},
				}, runtime.WithBatchRevertStore(revertStore))
			}

			rt1 := newRT()
			c1 := compileTestSpec(t, `{"version":1,"questions":[{"id":"a","type":"binary","instructions":"Q1 probe.text?"}]}`, spec.KindJudgments)
			c2 := compileTestSpec(t, `{"version":1,"questions":[{"id":"b","type":"binary","instructions":"Q2 probe.text?"}]}`, spec.KindJudgments)

			// Before mismatch: attested and eligible.
			_, okBefore := rt1.ResolveBatchConfig(c1)
			require.True(t, okBefore)

			in := runtime.Input{Fields: []provider.InputField{{Name: spec.ProbeFieldText, Kind: spec.FieldKindText, Value: "hi", Trust: spec.TrustUntrusted}}}
			outcomes, err := rt1.EvaluateBatch(context.Background(), []runtime.BatchEvalItem{
				{Compiled: c1, Input: in, Opts: runtime.EvalOptions{Consumer: "policy", RuleID: "r1", ProjectID: "p1"}, QuestionIDs: []string{"q1"}},
				{Compiled: c2, Input: in, Opts: runtime.EvalOptions{Consumer: "policy", RuleID: "r2", ProjectID: "p1"}, QuestionIDs: []string{"q2"}},
			})
			require.NoError(t, err)
			require.Len(t, outcomes, 2)
			// Answers are KEPT despite mismatch, and every member carries NoteServedVersionMismatch.
			for i, out := range outcomes {
				require.NoError(t, out.Err, "member %d answers must be kept on served_version_mismatch", i)
				assert.Equal(t, runtime.ClassSuccess, out.Decision.Eval.Class)
				assert.Contains(t, out.Decision.Eval.Notes, provider.NoteServedVersionMismatch)
			}
			assert.Equal(t, int32(1), revertCallbackCount.Load())

			// After mismatch: reverted to singleton on rt1 AND survives injecting revertStore into a NEW Runtime (R1).
			_, okAfter1 := rt1.ResolveBatchConfig(c1)
			assert.False(t, okAfter1, "reverted config must be ineligible on same runtime")

			rt2 := newRT()
			_, okAfterRebuild := rt2.ResolveBatchConfig(c1)
			assert.False(t, okAfterRebuild, "R1: revert must survive Runtime rebuild when sharing BatchRevertStore")
		})
	}
}

func TestSystemOneBatch_UnionSpecQuestionsOnly_R4(t *testing.T) {
	var seenReq provider.ModelRequest
	adapter := newAttestedFakeAdapter("jev-1.14.0", func(_ context.Context, _ provider.Transport, _ provider.InstanceView, req provider.ModelRequest) (provider.ModelResult, error) {
		seenReq = req
		// q1 (member 0 choice) abstains -> member 0 is ClassUncertain; q2 (member 1 binary) answers true -> member 1 is ClassSuccess.
		abstain := "cannot_tell"
		return provider.ModelResult{
			Answers: map[string]provider.Answer{
				"q1": {
					QuestionID:   "q1",
					Primitive:    spec.PrimitiveChoice,
					Status:       provider.AnswerStatusAnswered,
					Choice:       &abstain,
					Distribution: map[string]float64{"yes": 0.1, "no": 0.1, "cannot_tell": 0.8},
				},
				"q2": {
					QuestionID:   "q2",
					Primitive:    spec.PrimitiveBinary,
					Status:       provider.AnswerStatusAnswered,
					Bool:         boolPtr(true),
					Distribution: map[string]float64{"true": 0.9, "false": 0.1},
				},
			},
			ResolvedModel: "jev-1.14.0",
			HTTPStatus:    200,
			Usage:         provider.Usage{InputTokens: 90, OutputTokens: 12},
		}, nil
	})

	reg := provider.NewRegistry()
	reg.MustRegister(adapter)
	rt := runtime.New(runtime.Config{
		Registry:    reg,
		Instances:   runtime.StaticInstances(defaultTestInstance()),
		Credentials: runtime.StaticCredential("sk-test"),
	})

	cUncertain := compileTestSpec(t, `{
		"version": 1,
		"questions": [{
			"id": "topic",
			"type": "choice",
			"instructions": "Classify probe.text",
			"options": [
				{"id": "yes", "description": "Yes"},
				{"id": "no", "description": "No"},
				{"id": "cannot_tell", "description": "Unclear", "abstain": true}
			]
		}]
	}`, spec.KindJudgments)
	cPass := compileTestSpec(t, `{"version":1,"questions":[{"id":"ok","type":"binary","instructions":"Is probe.text ok?"}]}`, spec.KindJudgments)

	in := runtime.Input{Fields: []provider.InputField{{Name: spec.ProbeFieldText, Kind: spec.FieldKindText, Value: "hi", Trust: spec.TrustUntrusted}}}
	outcomes, err := rt.EvaluateBatch(context.Background(), []runtime.BatchEvalItem{
		{Compiled: cUncertain, Input: in, Opts: runtime.EvalOptions{Consumer: "policy", RuleID: "r1", ProjectID: "p1"}, QuestionIDs: []string{"q1"}},
		{Compiled: cPass, Input: in, Opts: runtime.EvalOptions{Consumer: "policy", RuleID: "r2", ProjectID: "p1"}, QuestionIDs: []string{"q2"}},
	})
	require.NoError(t, err)
	require.Len(t, outcomes, 2)

	// R4: synthetic union spec carries questions only.
	assert.Empty(t, seenReq.Rule.Required)
	assert.Nil(t, seenReq.Rule.Output)
	assert.Nil(t, seenReq.Rule.UncertainIf)

	// Member 0 abstained -> ClassUncertain; Member 1 -> ClassSuccess.
	require.Error(t, outcomes[0].Err)
	assert.Equal(t, runtime.ClassUncertain, outcomes[0].Decision.Eval.Class)
	require.NoError(t, outcomes[1].Err)
	assert.Equal(t, runtime.ClassSuccess, outcomes[1].Decision.Eval.Class)
}

func TestSystemOneBatch_UsageOnceAndModelUnreported(t *testing.T) {
	adapter := newAttestedFakeAdapter("", func(_ context.Context, _ provider.Transport, _ provider.InstanceView, req provider.ModelRequest) (provider.ModelResult, error) {
		answers := make(map[string]provider.Answer, len(req.Rule.Questions))
		for _, q := range req.Rule.Questions {
			answers[q.ID] = provider.Answer{
				QuestionID:   q.ID,
				Primitive:    spec.PrimitiveBinary,
				Status:       provider.AnswerStatusAnswered,
				Bool:         boolPtr(true),
				Distribution: map[string]float64{"true": 0.9, "false": 0.1},
			}
		}
		return provider.ModelResult{
			Answers:       answers,
			ResolvedModel: "", // Gemini-style omitted served model
			HTTPStatus:    200,
			Usage:         provider.Usage{InputTokens: 300, OutputTokens: 30},
		}, nil
	})

	reg := provider.NewRegistry()
	reg.MustRegister(adapter)
	rt := runtime.New(runtime.Config{
		Registry:    reg,
		Instances:   runtime.StaticInstances(defaultTestInstance()),
		Credentials: runtime.StaticCredential("sk-test"),
	})

	c := compileTestSpec(t, `{"version":1,"questions":[{"id":"q","type":"binary","instructions":"Check probe.text?"}]}`, spec.KindJudgments)
	in := runtime.Input{Fields: []provider.InputField{{Name: spec.ProbeFieldText, Kind: spec.FieldKindText, Value: "hi", Trust: spec.TrustUntrusted}}}

	outcomes, err := rt.EvaluateBatch(context.Background(), []runtime.BatchEvalItem{
		{Compiled: c, Input: in, Opts: runtime.EvalOptions{Consumer: "policy", RuleID: "r1", ProjectID: "p1"}, QuestionIDs: []string{"q1"}},
		{Compiled: c, Input: in, Opts: runtime.EvalOptions{Consumer: "policy", RuleID: "r2", ProjectID: "p1"}, QuestionIDs: []string{"q2"}},
		{Compiled: c, Input: in, Opts: runtime.EvalOptions{Consumer: "policy", RuleID: "r3", ProjectID: "p1"}, QuestionIDs: []string{"q3"}},
	})
	require.NoError(t, err)
	require.Len(t, outcomes, 3)

	evalIDs := map[string]struct{}{}
	for i, out := range outcomes {
		require.NoError(t, out.Err)
		ev := out.Decision.Eval
		evalIDs[ev.EvalID] = struct{}{}
		assert.Contains(t, ev.Notes, provider.NoteModelUnreported)
		if i == 0 {
			require.NotNil(t, ev.Usage)
			assert.Equal(t, 300, ev.Usage.InputTokens)
			assert.Equal(t, 30, ev.Usage.OutputTokens)
		} else {
			assert.Nil(t, ev.Usage, "non-leader %d must not duplicate usage", i)
		}
	}
	assert.Len(t, evalIDs, 3, "each batch member must get its own distinct EvalID")
}

func TestSystemOneBatch_PreflightErrBatchTooLarge_ZeroCalls(t *testing.T) {
	var credCalls atomic.Int32
	adapter := newAttestedFakeAdapter("jev-1.14.0", func(_ context.Context, _ provider.Transport, _ provider.InstanceView, _ provider.ModelRequest) (provider.ModelResult, error) {
		return provider.ModelResult{}, nil
	})
	// Set MaxInputTokens so a single spec passes, while the merged union of 2
	// specs exceeds MaxInputTokens * BytesPerTokenPrecheck (20 * 16 = 320 bytes).
	adapter.caps.MaxInputTokens = 20

	reg := provider.NewRegistry()
	reg.MustRegister(adapter)
	rt := runtime.New(runtime.Config{
		Registry:  reg,
		Instances: runtime.StaticInstances(defaultTestInstance()),
		Credentials: func(context.Context, runtime.Instance) (string, error) {
			credCalls.Add(1)
			return "sk-test", nil
		},
	})

	longInst := "Check probe.text carefully: " + strings.Repeat("criterion ", 20)
	c := compileTestSpec(t, `{"version":1,"questions":[{"id":"q","type":"binary","instructions":"`+longInst+`"}]}`, spec.KindJudgments)
	in := runtime.Input{Fields: []provider.InputField{{Name: spec.ProbeFieldText, Kind: spec.FieldKindText, Value: "hello world", Trust: spec.TrustUntrusted}}}

	_, err := rt.EvaluateBatch(context.Background(), []runtime.BatchEvalItem{
		{Compiled: c, Input: in, Opts: runtime.EvalOptions{Consumer: "policy", RuleID: "r1", ProjectID: "p1"}, QuestionIDs: []string{"q1"}},
		{Compiled: c, Input: in, Opts: runtime.EvalOptions{Consumer: "policy", RuleID: "r2", ProjectID: "p1"}, QuestionIDs: []string{"q2"}},
	})
	require.ErrorIs(t, err, runtime.ErrBatchTooLarge)
	assert.Equal(t, 0, adapter.callCount(), "C2/I-1: ErrBatchTooLarge must occur with 0 provider calls")
	assert.Equal(t, int32(0), credCalls.Load(), "ErrBatchTooLarge must occur before credential resolution")
}

func TestSystemOneBatch_WithHubScopedCredentialsOnly_BeforeCredResolution(t *testing.T) {
	var credCalls atomic.Int32
	adapter := newAttestedFakeAdapter("jev-1.14.0", func(_ context.Context, _ provider.Transport, _ provider.InstanceView, _ provider.ModelRequest) (provider.ModelResult, error) {
		return provider.ModelResult{}, nil
	})
	reg := provider.NewRegistry()
	reg.MustRegister(adapter)

	inst := defaultTestInstance()
	inst.Options = map[string]string{provider.OptionSecretScope: provider.SecretScopeProject}
	rt := runtime.New(runtime.Config{
		Registry:  reg,
		Instances: runtime.StaticInstances(inst),
		Credentials: func(context.Context, runtime.Instance) (string, error) {
			credCalls.Add(1)
			return "sk-test", nil
		},
	})

	c := compileTestSpec(t, `{"version":1,"questions":[{"id":"q","type":"binary","instructions":"Check probe.text?"}]}`, spec.KindJudgments)
	in := runtime.Input{Fields: []provider.InputField{{Name: spec.ProbeFieldText, Kind: spec.FieldKindText, Value: "hi", Trust: spec.TrustUntrusted}}}

	ctx := runtime.WithHubScopedCredentialsOnly(context.Background())
	outcomes, err := rt.EvaluateBatch(ctx, []runtime.BatchEvalItem{
		{Compiled: c, Input: in, Opts: runtime.EvalOptions{Consumer: "policy", RuleID: "r1", ProjectID: "p1"}, QuestionIDs: []string{"q1"}},
		{Compiled: c, Input: in, Opts: runtime.EvalOptions{Consumer: "policy", RuleID: "r2", ProjectID: "p1"}, QuestionIDs: []string{"q2"}},
	})
	require.NoError(t, err)
	require.Len(t, outcomes, 2)
	for _, out := range outcomes {
		require.Error(t, out.Err)
		assert.Equal(t, runtime.ClassFailed, out.Decision.Eval.Class)
	}
	assert.Equal(t, 0, adapter.callCount())
	assert.Equal(t, int32(0), credCalls.Load(), "WithHubScopedCredentialsOnly must fail before credential resolution")
}

func TestSystemOneBatch_ThreeItemFailureAttribution_PartIBii(t *testing.T) {
	adapter := newAttestedFakeAdapter("jev-1.14.0", func(_ context.Context, _ provider.Transport, _ provider.InstanceView, _ provider.ModelRequest) (provider.ModelResult, error) {
		return provider.ModelResult{HTTPStatus: 503}, provider.NewProviderError(provider.FailUnavailable, true, 0, 503, "upstream down")
	})

	reg := provider.NewRegistry()
	reg.MustRegister(adapter)
	rt := runtime.New(runtime.Config{
		Registry:    reg,
		Instances:   runtime.StaticInstances(defaultTestInstance()),
		Credentials: runtime.StaticCredential("sk-test"),
	})

	c := compileTestSpec(t, `{"version":1,"questions":[{"id":"q","type":"binary","instructions":"Check probe.text?"}]}`, spec.KindJudgments)
	in := runtime.Input{Fields: []provider.InputField{{Name: spec.ProbeFieldText, Kind: spec.FieldKindText, Value: "hi", Trust: spec.TrustUntrusted}}}

	outcomes, err := rt.EvaluateBatch(context.Background(), []runtime.BatchEvalItem{
		{Compiled: c, Input: in, Opts: runtime.EvalOptions{Consumer: "policy", RuleID: "rule-0", ProjectID: "p1"}, QuestionIDs: []string{"q1"}},
		{Compiled: c, Input: in, Opts: runtime.EvalOptions{Consumer: "policy", RuleID: "rule-1", ProjectID: "p1"}, QuestionIDs: []string{"q2"}},
		{Compiled: c, Input: in, Opts: runtime.EvalOptions{Consumer: "policy", RuleID: "rule-2", ProjectID: "p1"}, QuestionIDs: []string{"q3"}},
	})
	require.NoError(t, err, "Part I (B)(ii): post-build failure returns nil top-level error with per-item EvaluationErrors")
	require.Len(t, outcomes, 3)

	evalIDs := map[string]struct{}{}
	for i, out := range outcomes {
		require.Error(t, out.Err)
		assert.Empty(t, out.AnsweredIDs)
		ev, ok := runtime.EvaluationFrom(out.Err)
		require.True(t, ok)
		evalIDs[ev.EvalID] = struct{}{}
		assert.Equal(t, runtime.ClassFailed, ev.Class)
		assert.Equal(t, string(provider.FailUnavailable), ev.Reason)
		assert.Equal(t, []string{"rule-0", "rule-1", "rule-2"}[i], ev.Rule.RuleID)
		require.Len(t, ev.Attempts, 1)
		if i == 0 {
			assert.Equal(t, 1, ev.Attempts[0].Requests)
		} else {
			assert.Equal(t, 0, ev.Attempts[0].Requests)
		}
	}
	assert.Len(t, evalIDs, 3, "each failed batch member must get its own distinct EvalID")
}
