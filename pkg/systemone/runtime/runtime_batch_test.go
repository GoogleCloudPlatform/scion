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
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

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
				Endpoint:       "https://api.typesafe.ai",
				Location:       "us",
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
		cfg, ok := rt.ResolveBatchConfig(context.Background(), compiled)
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
			cfg, ok := rt.ResolveBatchConfig(context.Background(), compiled)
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
		_, ok := rt.ResolveBatchConfig(context.Background(), compiled)
		assert.False(t, ok, "extra option must fail closed to singleton")
	})

	t.Run("I2_custom_endpoint_or_location_runs_singleton", func(t *testing.T) {
		customEP := runtime.Instance{
			ID: "j1", Name: "ts-1", Adapter: jevwire.AdapterNameTypeSafe,
			Model: "jev-1.14.0", Endpoint: "https://custom.typesafe.example", Enabled: true,
		}
		rtEP := runtime.New(runtime.Config{Registry: reg, Instances: runtime.StaticInstances(customEP)})
		_, ok := rtEP.ResolveBatchConfig(context.Background(), compiled)
		assert.False(t, ok, "I-2: same model on custom endpoint must run singleton")

		customLoc := runtime.Instance{
			ID: "g1", Name: "gemini-1", Adapter: geminidecisions.AdapterName,
			Model: geminidecisions.KnownModelGeminiDecision1, Location: "us-central1", Enabled: true,
		}
		rtLoc := runtime.New(runtime.Config{Registry: reg, Instances: runtime.StaticInstances(customLoc)})
		_, ok = rtLoc.ResolveBatchConfig(context.Background(), compiled)
		assert.False(t, ok, "I-2: same model on non-default location must run singleton")
	})

	t.Run("I2_revert_on_one_endpoint_location_leaves_other_untouched", func(t *testing.T) {
		adapter := newAttestedFakeAdapter("jev-1.14.0", nil)
		keyA := adapter.attestations[0].Key
		keyB := keyA
		keyB.Location = "eu"
		adapter.attestations = append(adapter.attestations, provider.BatchAttestation{
			Key:                 keyB,
			MaxQuestions:        16,
			ManifestSHA256:      "2782189eaf5c33bd9da39005308f35932e0c6eed509f28f7cf4ffd832f1adb96",
			ExpectedServedModel: "jev-1.14.0",
		})
		r2 := provider.NewRegistry()
		r2.MustRegister(adapter)

		reverts := runtime.NewBatchRevertStore()
		reverts.RecordRevert(keyA, "jev-1.14.0", "jev-1.15.0")

		instA := defaultTestInstance()
		instA.Name = "inst-us"
		instA.Location = "us"
		instB := defaultTestInstance()
		instB.ID = "inst-eu"
		instB.Name = "inst-eu"
		instB.Location = "eu"

		rtA := runtime.New(runtime.Config{Registry: r2, Instances: runtime.StaticInstances(instA), BatchReverts: reverts})
		_, okA := rtA.ResolveBatchConfig(context.Background(), compiled)
		assert.False(t, okA, "reverted (endpoint, location) key must be ineligible")

		rtB := runtime.New(runtime.Config{Registry: r2, Instances: runtime.StaticInstances(instB), BatchReverts: reverts})
		_, okB := rtB.ResolveBatchConfig(context.Background(), compiled)
		assert.True(t, okB, "different attested location must remain eligible")
	})

	t.Run("R1_pooled_binding_ineligible", func(t *testing.T) {
		inst := runtime.Instance{
			ID: "j1", Name: "ts-1", Adapter: jevwire.AdapterNameTypeSafe,
			Model: "jev-1.14.0", Enabled: true,
		}
		rt := runtime.New(runtime.Config{Registry: reg, Instances: runtime.StaticInstances(inst)})
		pooled := compileTestSpec(t, `{
			"version": 1,
			"binding": {"pool": "fast-pool"},
			"questions": [{"id":"q1","type":"binary","instructions":"Check probe.text?"}]
		}`, spec.KindJudgments)
		_, ok := rt.ResolveBatchConfig(context.Background(), pooled)
		assert.False(t, ok, "R1: spec with Binding.Pool must be ineligible for batching")
	})

	t.Run("unbound_pool_with_two_instances_runs_singleton", func(t *testing.T) {
		i1 := runtime.Instance{ID: "j1", Name: "ts-1", Adapter: jevwire.AdapterNameTypeSafe, Model: "jev-1.14.0", Enabled: true}
		i2 := runtime.Instance{ID: "j2", Name: "ts-2", Adapter: jevwire.AdapterNameTypeSafe, Model: "jev-1.14.0", Enabled: true}
		rt := runtime.New(runtime.Config{Registry: reg, Instances: runtime.StaticInstances(i1, i2)})
		_, ok := rt.ResolveBatchConfig(context.Background(), compiled)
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
					Registry:     reg,
					Instances:    runtime.StaticInstances(defaultTestInstance()),
					Credentials:  runtime.StaticCredential("sk-test"),
					BatchReverts: revertStore,
					OnBatchAttestationRevert: func(provider.BatchAttestationKey, string, string) {
						revertCallbackCount.Add(1)
					},
				})
			}

			rt1 := newRT()
			c1 := compileTestSpec(t, `{"version":1,"questions":[{"id":"a","type":"binary","instructions":"Q1 probe.text?"}]}`, spec.KindJudgments)
			c2 := compileTestSpec(t, `{"version":1,"questions":[{"id":"b","type":"binary","instructions":"Q2 probe.text?"}]}`, spec.KindJudgments)

			// Before mismatch: attested and eligible.
			_, okBefore := rt1.ResolveBatchConfig(context.Background(), c1)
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
			_, okAfter1 := rt1.ResolveBatchConfig(context.Background(), c1)
			assert.False(t, okAfter1, "reverted config must be ineligible on same runtime")

			rt2 := newRT()
			_, okAfterRebuild := rt2.ResolveBatchConfig(context.Background(), c1)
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

	// X12: Give member 0 explicit required + output fields; assert they are
	// stripped from the synthetic union ModelRequest.Rule (R4) and still applied
	// during per-member classifyAndProject.
	cUncertain := compileTestSpec(t, `{
		"version": 1,
		"required": ["topic"],
		"output": {"question": "topic"},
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
	}`, spec.KindRoute)
	cPass := compileTestSpec(t, `{"version":1,"questions":[{"id":"ok","type":"binary","instructions":"Is probe.text ok?"}]}`, spec.KindJudgments)
	require.Equal(t, []string{"topic"}, cUncertain.Spec.Required)
	require.NotNil(t, cUncertain.Spec.Output)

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

func TestSystemOneBatch_PreflightGuardrails_M1_M2_L1_X10(t *testing.T) {
	in := runtime.Input{Fields: []provider.InputField{{Name: spec.ProbeFieldText, Kind: spec.FieldKindText, Value: "hi", Trust: spec.TrustUntrusted}}}
	c := compileTestSpec(t, `{"version":1,"questions":[{"id":"q","type":"binary","instructions":"Check probe.text?"}]}`, spec.KindJudgments)

	t.Run("M1_unattested_adapter_returns_ErrBatchTooLarge_zero_calls", func(t *testing.T) {
		var credCalls atomic.Int32
		adapter := newFakeAdapter(func(_ context.Context, _ provider.Transport, _ provider.InstanceView, _ provider.ModelRequest) (provider.ModelResult, error) {
			return provider.ModelResult{}, nil
		})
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
		_, err := rt.EvaluateBatch(context.Background(), []runtime.BatchEvalItem{
			{Compiled: c, Input: in, Opts: runtime.EvalOptions{Consumer: "policy", RuleID: "r1", ProjectID: "p1"}, QuestionIDs: []string{"q1"}},
			{Compiled: c, Input: in, Opts: runtime.EvalOptions{Consumer: "policy", RuleID: "r2", ProjectID: "p1"}, QuestionIDs: []string{"q2"}},
		})
		require.ErrorIs(t, err, runtime.ErrBatchTooLarge)
		assert.Equal(t, 0, adapter.callCount())
		assert.Equal(t, int32(0), credCalls.Load())
	})

	t.Run("M1_reverted_key_returns_ErrBatchTooLarge_zero_calls", func(t *testing.T) {
		var credCalls atomic.Int32
		adapter := newAttestedFakeAdapter("jev-1.14.0", func(_ context.Context, _ provider.Transport, _ provider.InstanceView, _ provider.ModelRequest) (provider.ModelResult, error) {
			return provider.ModelResult{}, nil
		})
		reverts := runtime.NewBatchRevertStore()
		reverts.RecordRevert(adapter.attestations[0].Key, "jev-1.14.0", "jev-1.15.0")
		reg := provider.NewRegistry()
		reg.MustRegister(adapter)
		rt := runtime.New(runtime.Config{
			Registry:     reg,
			Instances:    runtime.StaticInstances(defaultTestInstance()),
			BatchReverts: reverts,
			Credentials: func(context.Context, runtime.Instance) (string, error) {
				credCalls.Add(1)
				return "sk-test", nil
			},
		})
		_, err := rt.EvaluateBatch(context.Background(), []runtime.BatchEvalItem{
			{Compiled: c, Input: in, Opts: runtime.EvalOptions{Consumer: "policy", RuleID: "r1", ProjectID: "p1"}, QuestionIDs: []string{"q1"}},
			{Compiled: c, Input: in, Opts: runtime.EvalOptions{Consumer: "policy", RuleID: "r2", ProjectID: "p1"}, QuestionIDs: []string{"q2"}},
		})
		require.ErrorIs(t, err, runtime.ErrBatchTooLarge)
		assert.Equal(t, 0, adapter.callCount())
		assert.Equal(t, int32(0), credCalls.Load())
	})

	t.Run("M1_over_UnionQuestionLimit_17_vs_16_returns_ErrBatchTooLarge", func(t *testing.T) {
		var credCalls atomic.Int32
		adapter := newAttestedFakeAdapter("jev-1.14.0", func(_ context.Context, _ provider.Transport, _ provider.InstanceView, _ provider.ModelRequest) (provider.ModelResult, error) {
			return provider.ModelResult{}, nil
		})
		// Codec cap is 64, attested MaxQuestions is 16 -> 17 must be rejected pre-I/O.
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
		items := make([]runtime.BatchEvalItem, 17)
		for i := range items {
			items[i] = runtime.BatchEvalItem{
				Compiled:    c,
				Input:       in,
				Opts:        runtime.EvalOptions{Consumer: "policy", RuleID: fmt.Sprintf("r%d", i), ProjectID: "p1"},
				QuestionIDs: []string{fmt.Sprintf("q%d", i+1)},
			}
		}
		_, err := rt.EvaluateBatch(context.Background(), items)
		require.ErrorIs(t, err, runtime.ErrBatchTooLarge)
		assert.Equal(t, 0, adapter.callCount())
		assert.Equal(t, int32(0), credCalls.Load())
	})

	t.Run("X10_over_CodecRequestQuestionCap_off_by_one_returns_ErrBatchTooLarge", func(t *testing.T) {
		var credCalls atomic.Int32
		adapter := newAttestedFakeAdapter("jev-1.14.0", func(_ context.Context, _ provider.Transport, _ provider.InstanceView, _ provider.ModelRequest) (provider.ModelResult, error) {
			return provider.ModelResult{}, nil
		})
		// Set MaxQuestionsPerRequest = 4 while attested MaxQuestions = 16; 5 questions hits cap+1.
		adapter.caps.MaxQuestionsPerRequest = 4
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
		items := make([]runtime.BatchEvalItem, 5)
		for i := range items {
			items[i] = runtime.BatchEvalItem{
				Compiled:    c,
				Input:       in,
				Opts:        runtime.EvalOptions{Consumer: "policy", RuleID: fmt.Sprintf("r%d", i), ProjectID: "p1"},
				QuestionIDs: []string{fmt.Sprintf("q%d", i+1)},
			}
		}
		_, err := rt.EvaluateBatch(context.Background(), items)
		require.ErrorIs(t, err, runtime.ErrBatchTooLarge)
		assert.Equal(t, 0, adapter.callCount())
		assert.Equal(t, int32(0), credCalls.Load())
	})

	t.Run("M2_non_leader_rejected_by_adapter_Validate_returns_ErrBatchTooLarge", func(t *testing.T) {
		var credCalls atomic.Int32
		adapter := newAttestedFakeAdapter("jev-1.14.0", func(_ context.Context, _ provider.Transport, _ provider.InstanceView, _ provider.ModelRequest) (provider.ModelResult, error) {
			return provider.ModelResult{}, nil
		})
		adapter.validateFn = func(_ provider.InstanceView, rule provider.RuleSpec) error {
			for _, q := range rule.Questions {
				if q.ID == "bad_q" {
					return errors.New("unsupported question")
				}
			}
			return nil
		}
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
		cBad := compileTestSpec(t, `{"version":1,"questions":[{"id":"bad_q","type":"binary","instructions":"Check probe.text?"}]}`, spec.KindJudgments)
		_, err := rt.EvaluateBatch(context.Background(), []runtime.BatchEvalItem{
			{Compiled: c, Input: in, Opts: runtime.EvalOptions{Consumer: "policy", RuleID: "r1", ProjectID: "p1"}, QuestionIDs: []string{"q1"}},
			{Compiled: cBad, Input: in, Opts: runtime.EvalOptions{Consumer: "policy", RuleID: "r2", ProjectID: "p1"}, QuestionIDs: []string{"q2"}},
		})
		require.ErrorIs(t, err, runtime.ErrBatchTooLarge)
		assert.Equal(t, 0, adapter.callCount())
		assert.Equal(t, int32(0), credCalls.Load())
	})

	t.Run("L1_mixed_consumers_returns_ErrBatchTooLarge", func(t *testing.T) {
		var credCalls atomic.Int32
		adapter := newAttestedFakeAdapter("jev-1.14.0", func(_ context.Context, _ provider.Transport, _ provider.InstanceView, _ provider.ModelRequest) (provider.ModelResult, error) {
			return provider.ModelResult{}, nil
		})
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
		_, err := rt.EvaluateBatch(context.Background(), []runtime.BatchEvalItem{
			{Compiled: c, Input: in, Opts: runtime.EvalOptions{Consumer: "policy", RuleID: "r1", ProjectID: "p1"}, QuestionIDs: []string{"q1"}},
			{Compiled: c, Input: in, Opts: runtime.EvalOptions{Consumer: "trigger", RuleID: "r2", ProjectID: "p1"}, QuestionIDs: []string{"q2"}},
		})
		require.ErrorIs(t, err, runtime.ErrBatchTooLarge)
		assert.Equal(t, 0, adapter.callCount())
		assert.Equal(t, int32(0), credCalls.Load())
	})
}

func TestSystemOneBatch_UsageTruncated_FailsAllMembers_Optional1(t *testing.T) {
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
			ResolvedModel: "jev-1.14.0",
			HTTPStatus:    200,
			Usage:         provider.Usage{InputTokens: 500, OutputTokens: 10, Truncated: boolPtr(true)},
		}, nil
	})
	adapter.caps.Truncation = provider.TruncationReported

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
	})
	require.NoError(t, err)
	require.Len(t, outcomes, 2)
	for i, out := range outcomes {
		require.Error(t, out.Err, "member %d must fail when Usage.Truncated is true", i)
		assert.Equal(t, runtime.ClassFailed, out.Decision.Eval.Class)
		assert.Equal(t, string(provider.FailInputTooLarge), out.Decision.Eval.Reason)
		if i == 0 {
			require.NotNil(t, out.Decision.Eval.Usage)
			assert.Equal(t, 500, out.Decision.Eval.Usage.InputTokens)
		} else {
			assert.Nil(t, out.Decision.Eval.Usage, "C3/N2: non-leader must not duplicate Usage")
		}
	}
}

type countingInstanceSource struct {
	inner     runtime.InstanceSource
	getCalls  atomic.Int32
	listCalls atomic.Int32
}

func (c *countingInstanceSource) GetInstance(ctx context.Context, name string) (runtime.Instance, bool, error) {
	c.getCalls.Add(1)
	return c.inner.GetInstance(ctx, name)
}

func (c *countingInstanceSource) ListInstances(ctx context.Context) ([]runtime.Instance, error) {
	c.listCalls.Add(1)
	return c.inner.ListInstances(ctx)
}

func TestSystemOneBatch_ResolveBatchConfig_CacheAndLiveRevert_Obligation2(t *testing.T) {
	adapter := newAttestedFakeAdapter("jev-1.14.0", nil)
	reg := provider.NewRegistry()
	reg.MustRegister(adapter)

	instSrc := &countingInstanceSource{inner: runtime.StaticInstances(defaultTestInstance())}
	reverts := runtime.NewBatchRevertStore()
	rt := runtime.New(runtime.Config{
		Registry:     reg,
		Instances:    instSrc,
		BatchReverts: reverts,
	})

	c := compileTestSpec(t, `{"version":1,"questions":[{"id":"q","type":"binary","instructions":"Check probe.text?"}]}`, spec.KindJudgments)

	// Two back-to-back calls (matching BatchCompatKey + QuestionLimit in one
	// planning round) must hit the cache on the second call (1 store lookup total).
	cfg1, ok1 := rt.ResolveBatchConfig(context.Background(), c)
	require.True(t, ok1)
	cfg2, ok2 := rt.ResolveBatchConfig(context.Background(), c)
	require.True(t, ok2)
	assert.Equal(t, cfg1.CompatKey, cfg2.CompatKey)
	assert.Equal(t, int32(1), instSrc.getCalls.Load()+instSrc.listCalls.Load(),
		"second ResolveBatchConfig within TTL must hit cache without extra store query")

	// Live revert MUST invalidate the cached entry immediately (no waiting for TTL).
	reverts.RecordRevert(cfg1.Attestation.Key, "jev-1.14.0", "jev-1.15.0")
	_, okAfterRevert := rt.ResolveBatchConfig(context.Background(), c)
	assert.False(t, okAfterRevert, "live revert must immediately override cached BatchConfig")
	assert.Equal(t, int32(1), instSrc.getCalls.Load()+instSrc.listCalls.Load(),
		"live revert check on cache hit must not perform extra store I/O")
}

// TestSystemOneBatch_ResolveBatchConfig_CacheTTLAndSizeBound_S5_S6 uses the
// injectable clock seam to pin TTL expiry (kills S5) and the 256-entry eviction
// bound (kills S6).
func TestSystemOneBatch_ResolveBatchConfig_CacheTTLAndSizeBound_S5_S6(t *testing.T) {
	adapter := newAttestedFakeAdapter("jev-1.14.0", nil)
	reg := provider.NewRegistry()
	reg.MustRegister(adapter)

	curTime := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	clock := func() time.Time { return curTime }

	t.Run("S5_TTL_expiry_re_resolves_after_250ms", func(t *testing.T) {
		instSrc := &countingInstanceSource{inner: runtime.StaticInstances(defaultTestInstance())}
		rt := runtime.New(
			runtime.Config{Registry: reg, Instances: instSrc},
			runtime.WithClockForTesting(clock),
		)
		c := compileTestSpec(t, `{"version":1,"questions":[{"id":"q","type":"binary","instructions":"Check probe.text?"}]}`, spec.KindJudgments)

		_, ok := rt.ResolveBatchConfig(context.Background(), c)
		require.True(t, ok)
		assert.Equal(t, int32(1), instSrc.getCalls.Load()+instSrc.listCalls.Load())

		// At +249ms: still within 250ms TTL -> cache hit (1 store call).
		curTime = curTime.Add(249 * time.Millisecond)
		_, ok = rt.ResolveBatchConfig(context.Background(), c)
		require.True(t, ok)
		assert.Equal(t, int32(1), instSrc.getCalls.Load()+instSrc.listCalls.Load(), "must remain cached before 250ms TTL")

		// At +251ms: past 250ms TTL -> cache miss, must re-resolve (2 store calls).
		curTime = curTime.Add(2 * time.Millisecond)
		_, ok = rt.ResolveBatchConfig(context.Background(), c)
		require.True(t, ok)
		assert.Equal(t, int32(2), instSrc.getCalls.Load()+instSrc.listCalls.Load(), "S5: expired entry must re-resolve from store")
	})

	t.Run("S6_256_entry_bound_evicts_on_257th_entry", func(t *testing.T) {
		instSrc := &countingInstanceSource{inner: runtime.StaticInstances(defaultTestInstance())}
		rt := runtime.New(
			runtime.Config{Registry: reg, Instances: instSrc},
			runtime.WithClockForTesting(clock),
		)
		specs := make([]*spec.Compiled, 257)
		for i := range specs {
			specs[i] = compileTestSpec(t, fmt.Sprintf(`{"version":1,"questions":[{"id":"q","type":"binary","instructions":"Spec %d probe.text?"}]}`, i), spec.KindJudgments)
		}

		// Fill 256 distinct entries.
		for i := 0; i < 256; i++ {
			_, ok := rt.ResolveBatchConfig(context.Background(), specs[i])
			require.True(t, ok)
		}
		assert.Equal(t, int32(256), instSrc.getCalls.Load()+instSrc.listCalls.Load())

		// Re-querying entry 0 while at 256 entries is still a cache hit.
		_, ok := rt.ResolveBatchConfig(context.Background(), specs[0])
		require.True(t, ok)
		assert.Equal(t, int32(256), instSrc.getCalls.Load()+instSrc.listCalls.Load())

		// 257th distinct entry triggers cache reset; entry 0 is evicted.
		_, ok = rt.ResolveBatchConfig(context.Background(), specs[256])
		require.True(t, ok)
		assert.Equal(t, int32(257), instSrc.getCalls.Load()+instSrc.listCalls.Load())

		// Re-querying entry 0 must now miss and hit the store (258).
		_, ok = rt.ResolveBatchConfig(context.Background(), specs[0])
		require.True(t, ok)
		assert.Equal(t, int32(258), instSrc.getCalls.Load()+instSrc.listCalls.Load(), "S6: 257th entry must reset/evict cache")
	})
}

func TestSystemOneBatch_DefenceLayers_Y1b_Y2b_Y7_Obligation7(t *testing.T) {
	in := runtime.Input{Fields: []provider.InputField{{Name: spec.ProbeFieldText, Kind: spec.FieldKindText, Value: "hi", Trust: spec.TrustUntrusted}}}

	t.Run("Y1b_ResolveBatchConfig_rejects_adapter_Validate_failure", func(t *testing.T) {
		adapter := newAttestedFakeAdapter("jev-1.14.0", nil)
		adapter.validateFn = func(_ provider.InstanceView, rule provider.RuleSpec) error {
			for _, q := range rule.Questions {
				if q.ID == "bad_y1b" {
					return errors.New("rejected by adapter.Validate")
				}
			}
			return nil
		}
		reg := provider.NewRegistry()
		reg.MustRegister(adapter)
		rt := runtime.New(runtime.Config{
			Registry:  reg,
			Instances: runtime.StaticInstances(defaultTestInstance()),
		})
		cBad := compileTestSpec(t, `{"version":1,"questions":[{"id":"bad_y1b","type":"binary","instructions":"Check probe.text?"}]}`, spec.KindJudgments)
		_, ok := rt.ResolveBatchConfig(context.Background(), cBad)
		assert.False(t, ok, "Y1b: ResolveBatchConfig must return false when adapter.Validate fails")
	})

	t.Run("Y2b_EvaluateBatch_pooled_leader_with_plain_returns_ErrBatchTooLarge_zero_calls", func(t *testing.T) {
		var credCalls atomic.Int32
		adapter := newAttestedFakeAdapter("jev-1.14.0", func(_ context.Context, _ provider.Transport, _ provider.InstanceView, _ provider.ModelRequest) (provider.ModelResult, error) {
			return provider.ModelResult{}, nil
		})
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
		cPooled := compileTestSpec(t, `{"version":1,"binding":{"pool":"fast-pool"},"questions":[{"id":"q1","type":"binary","instructions":"Pooled probe.text?"}]}`, spec.KindJudgments)
		cPlain := compileTestSpec(t, `{"version":1,"questions":[{"id":"q2","type":"binary","instructions":"Plain probe.text?"}]}`, spec.KindJudgments)
		_, err := rt.EvaluateBatch(context.Background(), []runtime.BatchEvalItem{
			{Compiled: cPooled, Input: in, Opts: runtime.EvalOptions{Consumer: "policy", RuleID: "r1", ProjectID: "p1"}, QuestionIDs: []string{"q1"}},
			{Compiled: cPlain, Input: in, Opts: runtime.EvalOptions{Consumer: "policy", RuleID: "r2", ProjectID: "p1"}, QuestionIDs: []string{"q2"}},
		})
		require.ErrorIs(t, err, runtime.ErrBatchTooLarge)
		assert.Equal(t, 0, adapter.callCount())
		assert.Equal(t, int32(0), credCalls.Load())
	})

	t.Run("Y7_EvaluateBatch_two_members_bound_to_different_instances_returns_ErrBatchTooLarge", func(t *testing.T) {
		var credCalls atomic.Int32
		adapter := newAttestedFakeAdapter("jev-1.14.0", func(_ context.Context, _ provider.Transport, _ provider.InstanceView, _ provider.ModelRequest) (provider.ModelResult, error) {
			return provider.ModelResult{}, nil
		})
		reg := provider.NewRegistry()
		reg.MustRegister(adapter)
		inst1 := defaultTestInstance()
		inst1.ID = "i1"
		inst1.Name = "inst-one"
		inst2 := defaultTestInstance()
		inst2.ID = "i2"
		inst2.Name = "inst-two"
		rt := runtime.New(runtime.Config{
			Registry:  reg,
			Instances: runtime.StaticInstances(inst1, inst2),
			Credentials: func(context.Context, runtime.Instance) (string, error) {
				credCalls.Add(1)
				return "sk-test", nil
			},
		})
		c1 := compileTestSpec(t, `{"version":1,"binding":{"instance":"inst-one"},"questions":[{"id":"q1","type":"binary","instructions":"Inst1 probe.text?"}]}`, spec.KindJudgments)
		c2 := compileTestSpec(t, `{"version":1,"binding":{"instance":"inst-two"},"questions":[{"id":"q2","type":"binary","instructions":"Inst2 probe.text?"}]}`, spec.KindJudgments)
		_, err := rt.EvaluateBatch(context.Background(), []runtime.BatchEvalItem{
			{Compiled: c1, Input: in, Opts: runtime.EvalOptions{Consumer: "policy", RuleID: "r1", ProjectID: "p1"}, QuestionIDs: []string{"q1"}},
			{Compiled: c2, Input: in, Opts: runtime.EvalOptions{Consumer: "policy", RuleID: "r2", ProjectID: "p1"}, QuestionIDs: []string{"q2"}},
		})
		require.ErrorIs(t, err, runtime.ErrBatchTooLarge)
		assert.Equal(t, 0, adapter.callCount())
		assert.Equal(t, int32(0), credCalls.Load())
	})
}
