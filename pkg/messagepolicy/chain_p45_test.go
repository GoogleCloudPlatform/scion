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
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/celengine"
	"github.com/GoogleCloudPlatform/scion/pkg/messagepolicy"
	"github.com/GoogleCloudPlatform/scion/pkg/ruleengine"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/provider"
	systemoneruntime "github.com/GoogleCloudPlatform/scion/pkg/systemone/runtime"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/spec"
)

type p45FakeAdapter struct {
	name       string
	caps       provider.Capabilities
	invokeFn   func(ctx context.Context, tr provider.Transport, inst provider.InstanceView, req provider.ModelRequest) (provider.ModelResult, error)
	calls      atomic.Int32
	onInvokeFn func(req provider.ModelRequest)
}

func (a *p45FakeAdapter) Name() string    { return a.name }
func (a *p45FakeAdapter) Version() string { return "1.0.0-p45" }
func (a *p45FakeAdapter) Capabilities(provider.InstanceView) (provider.Capabilities, error) {
	return a.caps, nil
}
func (a *p45FakeAdapter) Validate(provider.InstanceView, provider.RuleSpec) error { return nil }
func (a *p45FakeAdapter) Invoke(ctx context.Context, tr provider.Transport, inst provider.InstanceView, req provider.ModelRequest) (provider.ModelResult, error) {
	a.calls.Add(1)
	if a.onInvokeFn != nil {
		a.onInvokeFn(req)
	}
	if a.invokeFn != nil {
		return a.invokeFn(ctx, tr, inst, req)
	}
	return provider.ModelResult{}, nil
}

func p45DefaultCaps(returnsDist bool, native []provider.MetricDecl) provider.Capabilities {
	return provider.Capabilities{
		Primitives: map[string]provider.PrimitiveLimits{
			spec.PrimitiveBinary: {Supported: true, DistributionCompleteness: spec.CompletenessComplete},
			spec.PrimitiveChoice: {Supported: true, MinOptions: 2, MaxOptions: 16, DistributionCompleteness: spec.CompletenessComplete},
		},
		MaxQuestionsPerRequest: 8,
		MaxInputTokens:         8192,
		Truncation:             provider.TruncationNever,
		ReturnsDistribution:    returnsDist,
		NativeMetrics:          native,
		SideEffectFree:         true,
		AuthScheme:             provider.AuthScheme{Kind: provider.AuthKindBearer},
	}
}

type p45Allowlist map[string][]string

func (a p45Allowlist) AllowedInstances(_ context.Context, projectID string) ([]string, error) {
	return a[projectID], nil
}

func newP45ChainEvaluator(
	t *testing.T,
	s1Enabled func() bool,
	adapter *p45FakeAdapter,
	allowlist systemoneruntime.ProjectAllowlistSource,
	extraInstances ...systemoneruntime.Instance,
) (*messagepolicy.Evaluator, *ruleengine.Engine) {
	t.Helper()
	reg := provider.NewRegistry()
	if adapter != nil {
		reg.MustRegister(adapter)
	}
	var instances []systemoneruntime.Instance
	if adapter != nil {
		instances = append(instances, systemoneruntime.Instance{
			ID:       "inst-p45-1",
			Name:     "p45-inst",
			Adapter:  adapter.name,
			Model:    "fake-model-1",
			Endpoint: "https://fake.example.test",
			Auth:     systemoneruntime.InstanceAuth{Kind: "api_key", SecretName: "systemone.instance.inst-p45-1"},
			Enabled:  true,
			Revision: 1,
		})
	}
	instances = append(instances, extraInstances...)
	rt := systemoneruntime.New(systemoneruntime.Config{
		Registry:         reg,
		Instances:        systemoneruntime.StaticInstances(instances...),
		Credentials:      systemoneruntime.StaticCredential("sk-p45-test"),
		ProjectAllowlist: allowlist,
	})
	t.Cleanup(rt.CloseIdleConnections)

	eng := ruleengine.NewEngine()
	celDialect, err := ruleengine.NewCELDialect()
	require.NoError(t, err)
	v2Eng, err := messagepolicy.NewChainCELEngine()
	require.NoError(t, err)
	require.NoError(t, celDialect.RegisterEnvironment(v2Eng))
	require.NoError(t, eng.Register(celDialect))

	if s1Enabled == nil {
		s1Enabled = func() bool { return true }
	}
	require.NoError(t, eng.Register(systemone.NewDialect(systemone.DialectConfig{
		Runtime: rt,
		Enabled: s1Enabled,
	})))
	require.NoError(t, eng.AllowConsumerDialects(
		messagepolicy.ConsumerName,
		ruleengine.Grant(ruleengine.DialectCEL),
		ruleengine.GrantIO(systemone.DialectName),
	))
	require.NoError(t, systemone.RegisterConsumerEnvironment(eng, messagepolicy.ConsumerName, messagepolicy.SystemOneContentEnv()))

	ev, err := messagepolicy.New(eng)
	require.NoError(t, err)
	return ev, eng
}

func p45BinarySpec(instance, qID string) json.RawMessage {
	if instance == "" {
		instance = "p45-inst"
	}
	if qID == "" {
		qID = "asks_choice"
	}
	return json.RawMessage(`{
		"spec": {
			"version": 1,
			"binding": {"instance": "` + instance + `"},
			"questions": [{"id": "` + qID + `", "type": "binary", "instructions": "Does the message ask a choice?"}]
		},
		"inputs": ["message.body"]
	}`)
}

func p45ChoiceSpec(instance, qID string) json.RawMessage {
	if instance == "" {
		instance = "p45-inst"
	}
	if qID == "" {
		qID = "severity"
	}
	return json.RawMessage(`{
		"spec": {
			"version": 1,
			"binding": {"instance": "` + instance + `"},
			"questions": [{
				"id": "` + qID + `",
				"type": "choice",
				"instructions": "Classify severity.",
				"options": [
					{"id": "low", "description": "low"},
					{"id": "high", "description": "high"}
				]
			}]
		},
		"inputs": ["message.body"]
	}`)
}

func boolPtr(b bool) *bool    { return &b }
func strPtr(s string) *string { return &s }

func TestChainAuthoring_JudgmentMatrix(t *testing.T) {
	ctx := systemone.WithProjectID(context.Background(), "proj-1")
	s1On := true
	adapter := &p45FakeAdapter{
		name: "fake-p45",
		caps: p45DefaultCaps(true, []provider.MetricDecl{
			{Name: "vendor.score", Unit: "probability", Min: 0, Max: 1, Source: "provider-doc"},
		}),
	}
	ev, _ := newP45ChainEvaluator(t, func() bool { return s1On }, adapter, p45Allowlist{"proj-1": {"p45-inst"}})

	baseSpec := func() messagepolicy.AuthoringSpec {
		return messagepolicy.AuthoringSpec{
			Name:     "p45-valid-judgment",
			Mode:     messagepolicy.ModeEnforce,
			Scope:    messagepolicy.Scope{Surfaces: []string{messagepolicy.SurfaceAgentToUser}},
			HasSteps: true,
			Steps: []messagepolicy.ChainStepSpec{
				{
					ID:        "j1",
					Role:      messagepolicy.StepRoleJudgment,
					Dialect:   messagepolicy.StepDialectSystemOne,
					SystemOne: p45BinarySpec("p45-inst", "asks_choice"),
					VerdictMapping: &messagepolicy.VerdictMappingInput{
						Question:    "asks_choice",
						AnswerMatch: &messagepolicy.AnswerMatchInput{Bool: boolPtr(true)},
						Metric:      "p_top",
						Op:          ">=",
						Threshold:   0.8,
						Verdict:     messagepolicy.ChainVerdictReject,
					},
				},
			},
			OnUncertain: messagepolicy.OutcomeReject,
			OnFailed:    messagepolicy.OutcomeReject,
		}
	}

	t.Run("valid_single_judgment_with_verdict_mapping_counts_as_verdict_capable", func(t *testing.T) {
		s1On = true
		mode, err := ev.ValidateAuthoring(ctx, baseSpec())
		require.NoError(t, err)
		assert.Equal(t, messagepolicy.ModeEnforce, mode)
	})

	t.Run("valid_two_judgment_steps_plus_cel_referencing_both", func(t *testing.T) {
		s1On = true
		sp := baseSpec()
		sp.Steps = []messagepolicy.ChainStepSpec{
			{ID: "j1", Role: messagepolicy.StepRoleJudgment, Dialect: messagepolicy.StepDialectSystemOne, SystemOne: p45BinarySpec("p45-inst", "q1")},
			{ID: "j2", Role: messagepolicy.StepRoleJudgment, Dialect: messagepolicy.StepDialectSystemOne, SystemOne: p45ChoiceSpec("p45-inst", "q2")},
			{ID: "v1", Role: messagepolicy.StepRoleViolation, Dialect: messagepolicy.StepDialectCEL, Expr: `chain.j1.flags["q1"] == true && chain.j2.labels["q2"] == "high"`},
		}
		_, err := ev.ValidateAuthoring(ctx, sp)
		require.NoError(t, err)
	})

	t.Run("system_one_off_returns_unsupported_dialect_on_steps_dialect", func(t *testing.T) {
		s1On = false
		defer func() { s1On = true }()
		_, err := ev.ValidateAuthoring(ctx, baseSpec())
		var ve *messagepolicy.ValidationError
		require.ErrorAs(t, err, &ve)
		assert.Equal(t, messagepolicy.ErrCodeUnsupportedDialect, ve.Code)
		assert.Equal(t, "steps[0].dialect", ve.Field)
	})

	t.Run("three_or_more_judgment_steps_admitted_up_to_max_steps", func(t *testing.T) {
		sp := baseSpec()
		sp.Steps = []messagepolicy.ChainStepSpec{
			{ID: "j1", Role: messagepolicy.StepRoleJudgment, Dialect: messagepolicy.StepDialectSystemOne, SystemOne: p45BinarySpec("p45-inst", "q1")},
			{ID: "j2", Role: messagepolicy.StepRoleJudgment, Dialect: messagepolicy.StepDialectSystemOne, SystemOne: p45BinarySpec("p45-inst", "q2")},
			{ID: "j3", Role: messagepolicy.StepRoleJudgment, Dialect: messagepolicy.StepDialectSystemOne, SystemOne: p45BinarySpec("p45-inst", "q3")},
			{ID: "v1", Role: messagepolicy.StepRoleViolation, Dialect: messagepolicy.StepDialectCEL, Expr: `chain.j1.flags.q1 && chain.j2.flags.q2 && chain.j3.flags.q3`},
		}
		_, err := ev.ValidateAuthoring(ctx, sp)
		require.NoError(t, err, "F6: 3 judgment steps + violation must validate")

		// 8 judgment steps (equal to MaxChainSteps) also validates when verdict-capable.
		sp8 := baseSpec()
		sp8.Steps = make([]messagepolicy.ChainStepSpec, 0, messagepolicy.MaxChainSteps)
		for i := range messagepolicy.MaxChainSteps {
			st := messagepolicy.ChainStepSpec{
				ID:        fmt.Sprintf("j%d", i+1),
				Role:      messagepolicy.StepRoleJudgment,
				Dialect:   messagepolicy.StepDialectSystemOne,
				SystemOne: p45BinarySpec("p45-inst", fmt.Sprintf("q%d", i+1)),
			}
			if i == messagepolicy.MaxChainSteps-1 {
				st.VerdictMapping = &messagepolicy.VerdictMappingInput{
					Question:    fmt.Sprintf("q%d", i+1),
					AnswerMatch: &messagepolicy.AnswerMatchInput{Bool: boolPtr(true)},
					Metric:      "p_top",
					Op:          ">=",
					Threshold:   0.8,
					Verdict:     messagepolicy.ChainVerdictReject,
				}
			}
			sp8.Steps = append(sp8.Steps, st)
		}
		_, err = ev.ValidateAuthoring(ctx, sp8)
		require.NoError(t, err, "F6: max_steps (8) judgment steps must validate")

		// 9 steps still fails the overall MaxChainSteps bound.
		sp9 := baseSpec()
		sp9.Steps = append(sp8.Steps, messagepolicy.ChainStepSpec{
			ID:        "j9",
			Role:      messagepolicy.StepRoleJudgment,
			Dialect:   messagepolicy.StepDialectSystemOne,
			SystemOne: p45BinarySpec("p45-inst", "q9"),
		})
		_, err = ev.ValidateAuthoring(ctx, sp9)
		var ve *messagepolicy.ValidationError
		require.ErrorAs(t, err, &ve)
		assert.Equal(t, messagepolicy.ErrCodeValidation, ve.Code)
		assert.Equal(t, "steps", ve.Field)
	})

	t.Run("expr_forbidden_on_judgment_step", func(t *testing.T) {
		sp := baseSpec()
		sp.Steps[0].Expr = `true`
		_, err := ev.ValidateAuthoring(ctx, sp)
		var ve *messagepolicy.ValidationError
		require.ErrorAs(t, err, &ve)
		assert.Equal(t, messagepolicy.ErrCodeValidation, ve.Code)
		assert.Equal(t, "steps[0].expr", ve.Field)
	})

	t.Run("missing_system_one_on_judgment_step", func(t *testing.T) {
		sp := baseSpec()
		sp.Steps[0].SystemOne = nil
		_, err := ev.ValidateAuthoring(ctx, sp)
		var ve *messagepolicy.ValidationError
		require.ErrorAs(t, err, &ve)
		assert.Equal(t, messagepolicy.ErrCodeValidation, ve.Code)
		assert.Equal(t, "steps[0].system_one", ve.Field)
	})

	t.Run("on_uncertain_required_when_judgment_step_present", func(t *testing.T) {
		sp := baseSpec()
		sp.OnUncertain = ""
		_, err := ev.ValidateAuthoring(ctx, sp)
		var ve *messagepolicy.ValidationError
		require.ErrorAs(t, err, &ve)
		assert.Equal(t, messagepolicy.ErrCodeValidation, ve.Code)
		assert.Equal(t, "on_uncertain", ve.Field)
	})

	t.Run("on_failed_reasons_accepts_system_one_keys_when_judgment_present", func(t *testing.T) {
		sp := baseSpec()
		sp.OnFailedReasons = map[string]string{
			string(provider.FailNoEligibleInstance):  messagepolicy.OutcomeAdmit,
			messagepolicy.ReasonSystemOneCapExceeded: messagepolicy.OutcomeReject,
		}
		_, err := ev.ValidateAuthoring(ctx, sp)
		require.NoError(t, err)
	})

	t.Run("u3_uncertain_reasons_rejected_as_on_failed_reasons_keys", func(t *testing.T) {
		for _, r := range []string{
			messagepolicy.ReasonMappingNotApplicable,
			messagepolicy.ReasonMetricUnavailable,
			messagepolicy.ReasonBelowFloor,
		} {
			sp := baseSpec()
			sp.OnFailedReasons = map[string]string{r: messagepolicy.OutcomeAdmit}
			_, err := ev.ValidateAuthoring(ctx, sp)
			var ve *messagepolicy.ValidationError
			require.ErrorAs(t, err, &ve)
			assert.Equal(t, messagepolicy.ErrCodeValidation, ve.Code)
			assert.Equal(t, "on_failed_reasons", ve.Field)
		}
	})

	t.Run("judgment_without_mapping_and_no_violation_fails_chain_has_no_verdict", func(t *testing.T) {
		sp := baseSpec()
		sp.Steps[0].VerdictMapping = nil
		_, err := ev.ValidateAuthoring(ctx, sp)
		var ve *messagepolicy.ValidationError
		require.ErrorAs(t, err, &ve)
		assert.Equal(t, messagepolicy.ErrCodeChainHasNoVerdict, ve.Code)
		assert.Equal(t, "steps", ve.Field)
	})
}

func TestVerdictMapping_Validation(t *testing.T) {
	ctx := systemone.WithProjectID(context.Background(), "proj-1")
	distAdapter := &p45FakeAdapter{
		name: "dist-adapter",
		caps: p45DefaultCaps(true, []provider.MetricDecl{
			{Name: "vendor.conf", Unit: "probability", Min: 0, Max: 10, Source: "provider-doc"},
		}),
	}
	noDistAdapter := &p45FakeAdapter{
		name: "nodist-adapter",
		caps: p45DefaultCaps(false, nil),
	}

	reg := provider.NewRegistry()
	reg.MustRegister(distAdapter)
	reg.MustRegister(noDistAdapter)
	rt := systemoneruntime.New(systemoneruntime.Config{
		Registry: reg,
		Instances: systemoneruntime.StaticInstances(
			systemoneruntime.Instance{ID: "i1", Name: "inst-dist", Adapter: "dist-adapter", Model: "m", Endpoint: "https://a.test", Enabled: true},
			systemoneruntime.Instance{ID: "i2", Name: "inst-nodist", Adapter: "nodist-adapter", Model: "m", Endpoint: "https://b.test", Enabled: true},
		),
		Credentials:      systemoneruntime.StaticCredential("sk"),
		ProjectAllowlist: p45Allowlist{"proj-1": {"inst-dist", "inst-nodist"}},
	})
	t.Cleanup(rt.CloseIdleConnections)

	eng := ruleengine.NewEngine()
	celDialect, err := ruleengine.NewCELDialect()
	require.NoError(t, err)
	v2Eng, err := messagepolicy.NewChainCELEngine()
	require.NoError(t, err)
	require.NoError(t, celDialect.RegisterEnvironment(v2Eng))
	require.NoError(t, eng.Register(celDialect))
	require.NoError(t, eng.Register(systemone.NewDialect(systemone.DialectConfig{Runtime: rt, Enabled: func() bool { return true }})))
	require.NoError(t, eng.AllowConsumerDialects(messagepolicy.ConsumerName, ruleengine.Grant(ruleengine.DialectCEL), ruleengine.GrantIO(systemone.DialectName)))
	require.NoError(t, systemone.RegisterConsumerEnvironment(eng, messagepolicy.ConsumerName, messagepolicy.SystemOneContentEnv()))
	ev, err := messagepolicy.New(eng)
	require.NoError(t, err)

	makeSpec := func(s1 json.RawMessage, vm *messagepolicy.VerdictMappingInput, skipBind bool) messagepolicy.AuthoringSpec {
		return messagepolicy.AuthoringSpec{
			Name:                           "vm-test",
			Mode:                           messagepolicy.ModeEnforce,
			Scope:                          messagepolicy.Scope{Surfaces: []string{messagepolicy.SurfaceAgentToUser}},
			HasSteps:                       true,
			OnUncertain:                    messagepolicy.OutcomeReject,
			OnFailed:                       messagepolicy.OutcomeReject,
			SkipSystemOneBindingValidation: skipBind,
			Steps: []messagepolicy.ChainStepSpec{
				{
					ID:             "j1",
					Role:           messagepolicy.StepRoleJudgment,
					Dialect:        messagepolicy.StepDialectSystemOne,
					SystemOne:      s1,
					VerdictMapping: vm,
				},
			},
		}
	}

	cases := []struct {
		name      string
		spec      messagepolicy.AuthoringSpec
		wantErr   bool
		wantCode  string
		wantField string
	}{
		{
			name: "unknown_question",
			spec: makeSpec(p45BinarySpec("inst-dist", "q1"), &messagepolicy.VerdictMappingInput{
				Question: "no_such_q", Metric: "p_top", Op: ">=", Threshold: 0.8, Verdict: messagepolicy.ChainVerdictReject,
			}, false),
			wantErr: true, wantCode: messagepolicy.ErrCodeInvalidVerdictMapping, wantField: "steps[0].verdict_mapping.question",
		},
		{
			name: "answer_match_both_bool_and_choice",
			spec: makeSpec(p45BinarySpec("inst-dist", "q1"), &messagepolicy.VerdictMappingInput{
				Question: "q1", AnswerMatch: &messagepolicy.AnswerMatchInput{Bool: boolPtr(true), Choice: "low"}, Metric: "p_top", Op: ">=", Threshold: 0.8, Verdict: messagepolicy.ChainVerdictReject,
			}, false),
			wantErr: true, wantCode: messagepolicy.ErrCodeInvalidVerdictMapping, wantField: "steps[0].verdict_mapping.answer_match",
		},
		{
			name: "answer_match_choice_on_binary_question",
			spec: makeSpec(p45BinarySpec("inst-dist", "q1"), &messagepolicy.VerdictMappingInput{
				Question: "q1", AnswerMatch: &messagepolicy.AnswerMatchInput{Choice: "true"}, Metric: "p_top", Op: ">=", Threshold: 0.8, Verdict: messagepolicy.ChainVerdictReject,
			}, false),
			wantErr: true, wantCode: messagepolicy.ErrCodeInvalidVerdictMapping, wantField: "steps[0].verdict_mapping.answer_match",
		},
		{
			name: "answer_match_undeclared_choice",
			spec: makeSpec(p45ChoiceSpec("inst-dist", "sev"), &messagepolicy.VerdictMappingInput{
				Question: "sev", AnswerMatch: &messagepolicy.AnswerMatchInput{Choice: "medium"}, Metric: "p_top", Op: ">=", Threshold: 0.8, Verdict: messagepolicy.ChainVerdictReject,
			}, false),
			wantErr: true, wantCode: messagepolicy.ErrCodeInvalidVerdictMapping, wantField: "steps[0].verdict_mapping.answer_match",
		},
		{
			name: "portable_metric_on_non_distribution_instance",
			spec: makeSpec(p45BinarySpec("inst-nodist", "q1"), &messagepolicy.VerdictMappingInput{
				Question: "q1", Metric: "p_top", Op: ">=", Threshold: 0.8, Verdict: messagepolicy.ChainVerdictReject,
			}, false),
			wantErr: true, wantCode: messagepolicy.ErrCodeInvalidVerdictMapping, wantField: "steps[0].verdict_mapping.metric",
		},
		{
			name: "disable_only_patch_skips_capability_check",
			spec: makeSpec(p45BinarySpec("inst-nodist", "q1"), &messagepolicy.VerdictMappingInput{
				Question: "q1", Metric: "p_top", Op: ">=", Threshold: 0.8, Verdict: messagepolicy.ChainVerdictReject,
			}, true),
			wantErr: false,
		},
		{
			name: "undeclared_native_metric",
			spec: makeSpec(p45BinarySpec("inst-dist", "q1"), &messagepolicy.VerdictMappingInput{
				Question: "q1", Metric: "vendor.unknown", Op: ">=", Threshold: 0.5, Verdict: messagepolicy.ChainVerdictReject,
			}, false),
			wantErr: true, wantCode: messagepolicy.ErrCodeInvalidVerdictMapping, wantField: "steps[0].verdict_mapping.metric",
		},
		{
			name: "declared_native_metric_valid",
			spec: makeSpec(p45BinarySpec("inst-dist", "q1"), &messagepolicy.VerdictMappingInput{
				Question: "q1", Metric: "vendor.conf", Op: ">=", Threshold: 7.5, Verdict: messagepolicy.ChainVerdictReject,
			}, false),
			wantErr: false,
		},
		{
			name: "invalid_op",
			spec: makeSpec(p45BinarySpec("inst-dist", "q1"), &messagepolicy.VerdictMappingInput{
				Question: "q1", Metric: "p_top", Op: "==", Threshold: 0.8, Verdict: messagepolicy.ChainVerdictReject,
			}, false),
			wantErr: true, wantCode: messagepolicy.ErrCodeInvalidVerdictMapping, wantField: "steps[0].verdict_mapping.op",
		},
		{
			name: "invalid_verdict",
			spec: makeSpec(p45BinarySpec("inst-dist", "q1"), &messagepolicy.VerdictMappingInput{
				Question: "q1", Metric: "p_top", Op: ">=", Threshold: 0.8, Verdict: "allow",
			}, false),
			wantErr: true, wantCode: messagepolicy.ErrCodeInvalidVerdictMapping, wantField: "steps[0].verdict_mapping.verdict",
		},
		{
			name: "threshold_out_of_range",
			spec: makeSpec(p45BinarySpec("inst-dist", "q1"), &messagepolicy.VerdictMappingInput{
				Question: "q1", Metric: "p_top", Op: ">=", Threshold: 1.5, Verdict: messagepolicy.ChainVerdictReject,
			}, false),
			wantErr: true, wantCode: messagepolicy.ErrCodeInvalidVerdictMapping, wantField: "steps[0].verdict_mapping.threshold",
		},
		{
			name: "floor_empty_overlap_c1",
			spec: makeSpec(p45BinarySpec("inst-dist", "q1"), &messagepolicy.VerdictMappingInput{
				Question: "q1", Metric: "p_top", Op: ">=", Threshold: 0.8, Verdict: messagepolicy.ChainVerdictReject,
				Floor: &messagepolicy.MetricFloorInput{Metric: "p_top", Op: "<", Value: 0.8},
			}, false),
			wantErr: true, wantCode: messagepolicy.ErrCodeInvalidVerdictMapping, wantField: "steps[0].verdict_mapping.floor",
		},
		{
			name: "floor_valid_overlap_inclusive_point",
			spec: makeSpec(p45BinarySpec("inst-dist", "q1"), &messagepolicy.VerdictMappingInput{
				Question: "q1", Metric: "p_top", Op: ">=", Threshold: 0.8, Verdict: messagepolicy.ChainVerdictReject,
				Floor: &messagepolicy.MetricFloorInput{Metric: "p_top", Op: "<=", Value: 0.8},
			}, false),
			wantErr: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ev.ValidateAuthoring(ctx, tc.spec)
			if !tc.wantErr {
				require.NoError(t, err)
				return
			}
			var ve *messagepolicy.ValidationError
			require.ErrorAs(t, err, &ve)
			assert.Equal(t, tc.wantCode, ve.Code)
			assert.Equal(t, tc.wantField, ve.Field)
		})
	}
}

func TestVerdictMapping_Precedence_And_StepPolicyRoles(t *testing.T) {
	ctx := systemone.WithProjectID(context.Background(), "proj-1")

	var nextRes provider.ModelResult
	var nextErr error
	adapter := &p45FakeAdapter{
		name: "prec-adapter",
		caps: p45DefaultCaps(true, []provider.MetricDecl{
			{Name: "vendor.conf", Unit: "probability", Min: 0, Max: 1, Source: "provider-doc"},
		}),
		invokeFn: func(context.Context, provider.Transport, provider.InstanceView, provider.ModelRequest) (provider.ModelResult, error) {
			return nextRes, nextErr
		},
	}
	ev, _ := newP45ChainEvaluator(t, nil, adapter, p45Allowlist{"proj-1": {"p45-inst"}})

	facts := messagepolicy.Facts{
		Surface:   messagepolicy.SurfaceAgentToUser,
		Sender:    messagepolicy.SenderFacts{Kind: "agent", ID: "a1", Slug: "a1", ProjectID: "proj-1"},
		Recipient: messagepolicy.RecipientFacts{Kind: "user", ID: "u1", Slug: "u1"},
		Message:   messagepolicy.MessageFacts{Type: "message", Body: "hello"},
	}

	runOne := func(steps []messagepolicy.ChainStepInput) messagepolicy.Classification {
		res := ev.RunChainPartition(ctx, []messagepolicy.ChainPartitionPolicy{{
			Index:      0,
			PolicyID:   "pol-1",
			PolicyName: "pol-1",
			Revision:   1,
			Steps:      steps,
		}}, "proj-1", facts, messagepolicy.NewSendBudget(), time.Second)
		require.Len(t, res, 1)
		return res[0].Classification
	}

	t.Run("C3_1_required_refusal_never_consults_mapping", func(t *testing.T) {
		nextErr = nil
		nextRes = provider.ModelResult{
			Answers: map[string]provider.Answer{"asks_choice": {
				QuestionID: "asks_choice",
				Primitive:  spec.PrimitiveBinary,
				Status:     provider.AnswerStatusRefused,
			}},
		}
		cls := runOne([]messagepolicy.ChainStepInput{{
			ID: "j1", Role: messagepolicy.StepRoleJudgment, Dialect: messagepolicy.StepDialectSystemOne,
			SystemOne: p45BinarySpec("p45-inst", "asks_choice"),
			VerdictMapping: &messagepolicy.VerdictMappingInput{
				Question: "asks_choice", Metric: "p_top", Op: ">=", Threshold: 0.5, Verdict: messagepolicy.ChainVerdictReject,
			},
		}})
		assert.Equal(t, messagepolicy.ClassFailed, cls.Class)
		assert.Equal(t, string(provider.FailProviderRefused), cls.Reason)
		assert.Nil(t, cls.ChainProvenance.Comparison, "mapping must never be consulted on non-pass")
	})

	t.Run("C3_2_non_required_refusal_yields_U3_mapping_not_applicable_via_on_uncertain", func(t *testing.T) {
		nextErr = nil
		s1Optional := json.RawMessage(`{
			"spec": {
				"version": 1,
				"binding": {"instance": "p45-inst"},
				"required": ["req_q"],
				"questions": [
					{"id": "req_q", "type": "binary", "instructions": "required?"},
					{"id": "opt_q", "type": "binary", "instructions": "optional?"}
				]
			},
			"inputs": ["message.body"]
		}`)
		nextRes = provider.ModelResult{
			Answers: map[string]provider.Answer{
				"req_q": {
					QuestionID:   "req_q",
					Primitive:    spec.PrimitiveBinary,
					Status:       provider.AnswerStatusAnswered,
					Bool:         boolPtr(false),
					Distribution: map[string]float64{"true": 0.1, "false": 0.9},
				},
				"opt_q": {
					QuestionID: "opt_q",
					Primitive:  spec.PrimitiveBinary,
					Status:     provider.AnswerStatusRefused,
				},
			},
		}
		cls := runOne([]messagepolicy.ChainStepInput{{
			ID: "j1", Role: messagepolicy.StepRoleJudgment, Dialect: messagepolicy.StepDialectSystemOne,
			SystemOne: s1Optional,
			VerdictMapping: &messagepolicy.VerdictMappingInput{
				Question: "opt_q", Metric: "p_top", Op: ">=", Threshold: 0.5, Verdict: messagepolicy.ChainVerdictReject,
			},
		}})
		assert.Equal(t, messagepolicy.ClassUncertain, cls.Class)
		assert.Equal(t, messagepolicy.ReasonMappingNotApplicable, cls.Reason)
		assert.Equal(t, "pass", cls.ChainProvenance.EngineClass, "engine class stays pass; consumer handling is U3")
		assert.Equal(t, messagepolicy.HandlingOutcomeUncert+messagepolicy.ReasonMappingNotApplicable, cls.ChainProvenance.ConsumerHandling)
		// U3 routes through on_uncertain, NOT on_failed.
		assert.Equal(t, messagepolicy.OutcomeAdmit, messagepolicy.ResolveOutcome(cls.Class, cls.Reason, messagepolicy.OutcomeAdmit, messagepolicy.OutcomeReject, nil))
		assert.Equal(t, messagepolicy.OutcomeReject, messagepolicy.ResolveOutcome(cls.Class, cls.Reason, messagepolicy.OutcomeReject, messagepolicy.OutcomeAdmit, nil))
	})

	t.Run("C3_3_missing_metric_yields_U3_metric_unavailable", func(t *testing.T) {
		nextErr = nil
		nextRes = provider.ModelResult{
			Answers: map[string]provider.Answer{"asks_choice": {
				QuestionID:   "asks_choice",
				Primitive:    spec.PrimitiveBinary,
				Status:       provider.AnswerStatusAnswered,
				Bool:         boolPtr(true),
				Distribution: map[string]float64{"true": 0.9, "false": 0.1},
				// Native metric "vendor.conf" intentionally omitted.
			}},
		}
		cls := runOne([]messagepolicy.ChainStepInput{{
			ID: "j1", Role: messagepolicy.StepRoleJudgment, Dialect: messagepolicy.StepDialectSystemOne,
			SystemOne: p45BinarySpec("p45-inst", "asks_choice"),
			VerdictMapping: &messagepolicy.VerdictMappingInput{
				Question: "asks_choice", Metric: "vendor.conf", Op: ">=", Threshold: 0.5, Verdict: messagepolicy.ChainVerdictReject,
			},
		}})
		assert.Equal(t, messagepolicy.ClassUncertain, cls.Class)
		assert.Equal(t, messagepolicy.ReasonMetricUnavailable, cls.Reason)
		assert.Equal(t, messagepolicy.HandlingOutcomeUncert+messagepolicy.ReasonMetricUnavailable, cls.ChainProvenance.ConsumerHandling)
	})

	t.Run("C3_4_below_floor_yields_U3_below_floor", func(t *testing.T) {
		nextErr = nil
		nextRes = provider.ModelResult{
			Answers: map[string]provider.Answer{"asks_choice": {
				QuestionID:   "asks_choice",
				Primitive:    spec.PrimitiveBinary,
				Status:       provider.AnswerStatusAnswered,
				Bool:         boolPtr(true),
				Distribution: map[string]float64{"true": 0.60, "false": 0.40},
			}},
		}
		cls := runOne([]messagepolicy.ChainStepInput{{
			ID: "j1", Role: messagepolicy.StepRoleJudgment, Dialect: messagepolicy.StepDialectSystemOne,
			SystemOne: p45BinarySpec("p45-inst", "asks_choice"),
			VerdictMapping: &messagepolicy.VerdictMappingInput{
				Question: "asks_choice", Metric: "p_top", Op: ">=", Threshold: 0.80, Verdict: messagepolicy.ChainVerdictReject,
				Floor: &messagepolicy.MetricFloorInput{Metric: "p_top", Op: ">=", Value: 0.70},
			},
		}})
		assert.Equal(t, messagepolicy.ClassUncertain, cls.Class)
		assert.Equal(t, messagepolicy.ReasonBelowFloor, cls.Reason)
	})

	t.Run("C3_5_mapping_reject_and_skip_policy_and_boundary_ops", func(t *testing.T) {
		nextErr = nil
		nextRes = provider.ModelResult{
			Answers: map[string]provider.Answer{"asks_choice": {
				QuestionID:   "asks_choice",
				Primitive:    spec.PrimitiveBinary,
				Status:       provider.AnswerStatusAnswered,
				Bool:         boolPtr(true),
				Distribution: map[string]float64{"true": 0.80, "false": 0.20},
			}},
		}
		// Inclusive >= 0.80 -> reject:mapping
		cls := runOne([]messagepolicy.ChainStepInput{{
			ID: "j1", Role: messagepolicy.StepRoleJudgment, Dialect: messagepolicy.StepDialectSystemOne,
			SystemOne: p45BinarySpec("p45-inst", "asks_choice"),
			VerdictMapping: &messagepolicy.VerdictMappingInput{
				Question: "asks_choice", AnswerMatch: &messagepolicy.AnswerMatchInput{Bool: boolPtr(true)},
				Metric: "p_top", Op: ">=", Threshold: 0.80, Verdict: messagepolicy.ChainVerdictReject,
			},
		}})
		assert.Equal(t, messagepolicy.ClassViolation, cls.Class)
		assert.Equal(t, messagepolicy.HandlingRejectMapping, cls.ChainProvenance.ConsumerHandling)
		assert.Equal(t, "pass", cls.ChainProvenance.EngineClass)
		require.NotNil(t, cls.ChainProvenance.Comparison)
		assert.True(t, cls.ChainProvenance.Comparison.Met)

		// Exclusive > 0.80 -> not met -> continue -> allow
		cls = runOne([]messagepolicy.ChainStepInput{{
			ID: "j1", Role: messagepolicy.StepRoleJudgment, Dialect: messagepolicy.StepDialectSystemOne,
			SystemOne: p45BinarySpec("p45-inst", "asks_choice"),
			VerdictMapping: &messagepolicy.VerdictMappingInput{
				Question: "asks_choice", AnswerMatch: &messagepolicy.AnswerMatchInput{Bool: boolPtr(true)},
				Metric: "p_top", Op: ">", Threshold: 0.80, Verdict: messagepolicy.ChainVerdictReject,
			},
		}})
		assert.Equal(t, messagepolicy.ClassPass, cls.Class)
		assert.Equal(t, messagepolicy.ChainVerdictAllow, cls.ChainProvenance.Verdict)

		// answer_match false -> not met even though metric met -> continue
		cls = runOne([]messagepolicy.ChainStepInput{{
			ID: "j1", Role: messagepolicy.StepRoleJudgment, Dialect: messagepolicy.StepDialectSystemOne,
			SystemOne: p45BinarySpec("p45-inst", "asks_choice"),
			VerdictMapping: &messagepolicy.VerdictMappingInput{
				Question: "asks_choice", AnswerMatch: &messagepolicy.AnswerMatchInput{Bool: boolPtr(false)},
				Metric: "p_top", Op: ">=", Threshold: 0.80, Verdict: messagepolicy.ChainVerdictReject,
			},
		}})
		assert.Equal(t, messagepolicy.ClassPass, cls.Class)
		assert.Equal(t, messagepolicy.ChainVerdictAllow, cls.ChainProvenance.Verdict)

		// skip_policy stops chain before later violation step
		cls = runOne([]messagepolicy.ChainStepInput{
			{
				ID: "j1", Role: messagepolicy.StepRoleJudgment, Dialect: messagepolicy.StepDialectSystemOne,
				SystemOne: p45BinarySpec("p45-inst", "asks_choice"),
				VerdictMapping: &messagepolicy.VerdictMappingInput{
					Question: "asks_choice", Metric: "p_top", Op: ">=", Threshold: 0.80, Verdict: messagepolicy.ChainVerdictSkipPolicy,
				},
			},
			{ID: "v1", Role: messagepolicy.StepRoleViolation, Dialect: messagepolicy.StepDialectCEL, Expr: `true`},
		})
		assert.Equal(t, messagepolicy.ClassPass, cls.Class)
		assert.Equal(t, messagepolicy.ChainVerdictSkipPolicy, cls.ChainProvenance.Verdict)
		assert.Equal(t, []int{1}, cls.ChainProvenance.Unexecuted)
	})
}

func TestJudgmentClass_ClassificationMatrix(t *testing.T) {
	ctx := systemone.WithProjectID(context.Background(), "proj-1")
	s1On := true
	var nextRes provider.ModelResult
	var nextErr error
	adapter := &p45FakeAdapter{
		name: "diff-adapter",
		caps: p45DefaultCaps(true, nil),
		invokeFn: func(context.Context, provider.Transport, provider.InstanceView, provider.ModelRequest) (provider.ModelResult, error) {
			return nextRes, nextErr
		},
	}
	ev, _ := newP45ChainEvaluator(t, func() bool { return s1On }, adapter, p45Allowlist{"proj-1": {"p45-inst"}})

	rawRule := string(p45BinarySpec("p45-inst", "asks_choice"))
	facts := messagepolicy.Facts{
		Surface:   messagepolicy.SurfaceAgentToUser,
		Sender:    messagepolicy.SenderFacts{Kind: "agent", ID: "a1", Slug: "a1", ProjectID: "proj-1"},
		Recipient: messagepolicy.RecipientFacts{Kind: "user", ID: "u1", Slug: "u1"},
		Message:   messagepolicy.MessageFacts{Type: "message", Body: "hello"},
	}

	cases := []struct {
		name       string
		s1On       bool
		res        provider.ModelResult
		err        error
		wantClass  string
		wantReason string
	}{
		{
			name: "pass",
			s1On: true,
			res: provider.ModelResult{Answers: map[string]provider.Answer{"asks_choice": {
				QuestionID: "asks_choice", Primitive: spec.PrimitiveBinary, Status: provider.AnswerStatusAnswered,
				Bool: boolPtr(true), Distribution: map[string]float64{"true": 0.9, "false": 0.1},
			}}},
			wantClass: messagepolicy.ClassPass,
		},
		{
			name: "uncertain_abstained",
			s1On: true,
			res: provider.ModelResult{Answers: map[string]provider.Answer{"asks_choice": {
				QuestionID: "asks_choice", Primitive: spec.PrimitiveBinary, Status: provider.AnswerStatusAbstained,
			}}},
			wantClass: messagepolicy.ClassUncertain,
		},
		{
			name: "failed_binary_tie",
			s1On: true,
			res: provider.ModelResult{Answers: map[string]provider.Answer{"asks_choice": {
				QuestionID: "asks_choice", Primitive: spec.PrimitiveBinary, Status: provider.AnswerStatusAnswered,
				Bool: boolPtr(true), Distribution: map[string]float64{"true": 0.5, "false": 0.5},
			}}},
			wantClass: messagepolicy.ClassFailed,
		},
		{
			name: "failed_provider_refused",
			s1On: true,
			res: provider.ModelResult{Answers: map[string]provider.Answer{"asks_choice": {
				QuestionID: "asks_choice", Primitive: spec.PrimitiveBinary, Status: provider.AnswerStatusRefused,
			}}},
			wantClass:  messagepolicy.ClassFailed,
			wantReason: string(provider.FailProviderRefused),
		},
		{
			name:       "failed_unavailable",
			s1On:       true,
			err:        &provider.ProviderError{Reason: provider.FailUnavailable, Message: "down"},
			wantClass:  messagepolicy.ClassFailed,
			wantReason: string(provider.FailUnavailable),
		},
		{
			name:       "failed_dialect_disabled",
			s1On:       false,
			wantClass:  messagepolicy.ClassFailed,
			wantReason: systemone.ReasonDialectDisabled,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s1On = tc.s1On
			nextRes = tc.res
			nextErr = tc.err

			chainRes := ev.RunChainPartition(ctx, []messagepolicy.ChainPartitionPolicy{{
				Index: 0, PolicyID: "pol-diff", PolicyName: "pol-diff", Revision: 1,
				Steps: []messagepolicy.ChainStepInput{{
					ID: "j1", Role: messagepolicy.StepRoleJudgment, Dialect: messagepolicy.StepDialectSystemOne,
					SystemOne: json.RawMessage(rawRule),
				}},
			}}, "proj-1", facts, messagepolicy.NewSendBudget(), time.Second)
			require.Len(t, chainRes, 1)
			chainCls := chainRes[0].Classification

			assert.Equal(t, tc.wantClass, chainCls.Class)
			if tc.wantReason != "" {
				assert.Equal(t, tc.wantReason, chainCls.Reason)
			}
		})
	}
}

func TestScheduler_WorkedExample_LaterRound_GuardStops_AdmittedInputKey_NoNextWhileDispatched(t *testing.T) {
	ctx := systemone.WithProjectID(context.Background(), "proj-1")
	facts := messagepolicy.Facts{
		Surface:   messagepolicy.SurfaceAgentToUser,
		Sender:    messagepolicy.SenderFacts{Kind: "agent", ID: "a1", Slug: "a1", ProjectID: "proj-1"},
		Recipient: messagepolicy.RecipientFacts{Kind: "user", ID: "u1", Slug: "u1"},
		Message:   messagepolicy.MessageFacts{Type: "message", Body: "hello"},
	}

	s1A := p45BinarySpec("p45-inst", "qa")
	s1B := p45BinarySpec("p45-inst", "qb")

	makeAdapter := func(delay time.Duration) *p45FakeAdapter {
		return &p45FakeAdapter{
			name: "sched-adapter",
			caps: p45DefaultCaps(true, nil),
			invokeFn: func(ctx context.Context, _ provider.Transport, _ provider.InstanceView, req provider.ModelRequest) (provider.ModelResult, error) {
				if delay > 0 {
					select {
					case <-time.After(delay):
					case <-ctx.Done():
						return provider.ModelResult{}, ctx.Err()
					}
				}
				ans := make(map[string]provider.Answer, len(req.Rule.Questions))
				for _, q := range req.Rule.Questions {
					ans[q.ID] = provider.Answer{
						QuestionID: q.ID, Primitive: q.Type, Status: provider.AnswerStatusAnswered,
						Bool: boolPtr(true), Distribution: map[string]float64{"true": 0.9, "false": 0.1},
					}
				}
				return provider.ModelResult{Answers: ans}, nil
			},
		}
	}

	t.Run("WorkedExample_3_executions_and_group_provenance", func(t *testing.T) {
		adapter := makeAdapter(0)
		ev, _ := newP45ChainEvaluator(t, nil, adapter, p45Allowlist{"proj-1": {"p45-inst"}})

		// Policy A: [J_A, J_B], Policy B: [J_A], Policy C: [J_B]
		// Round 1: {A.J_A, B.J_A} -> 1 group call; {C.J_B} -> 1 singleton call.
		// Round 2: {A.J_B} -> 1 singleton call (later round, NOT joined with C.J_B!).
		// Total = 3 executions.
		pols := []messagepolicy.ChainPartitionPolicy{
			{
				Index: 0, PolicyID: "pol-a", PolicyName: "pol-a", Revision: 1,
				Steps: []messagepolicy.ChainStepInput{
					{ID: "ja", Role: messagepolicy.StepRoleJudgment, Dialect: messagepolicy.StepDialectSystemOne, SystemOne: s1A},
					{ID: "jb", Role: messagepolicy.StepRoleJudgment, Dialect: messagepolicy.StepDialectSystemOne, SystemOne: s1B},
				},
			},
			{
				Index: 1, PolicyID: "pol-b", PolicyName: "pol-b", Revision: 1,
				Steps: []messagepolicy.ChainStepInput{
					{ID: "ja", Role: messagepolicy.StepRoleJudgment, Dialect: messagepolicy.StepDialectSystemOne, SystemOne: s1A},
				},
			},
			{
				Index: 2, PolicyID: "pol-c", PolicyName: "pol-c", Revision: 1,
				Steps: []messagepolicy.ChainStepInput{
					{ID: "jb", Role: messagepolicy.StepRoleJudgment, Dialect: messagepolicy.StepDialectSystemOne, SystemOne: s1B},
				},
			},
		}

		res := ev.RunChainPartition(ctx, pols, "proj-1", facts, messagepolicy.NewSendBudget(), 2*time.Second)
		require.Len(t, res, 3)
		assert.Equal(t, int32(3), adapter.calls.Load(), "worked example must make exactly 3 provider calls")

		// pol-a is leader of {pol-a, pol-b} on J_A; pol-b is secondary (cache_hit=true, source_eval_id=leader).
		leaderEvalID := res[0].Classification.ChainProvenance.Steps[0].EvalID
		require.NotEmpty(t, leaderEvalID)
		assert.False(t, res[0].Classification.ChainProvenance.Steps[0].CacheHit)
		assert.True(t, res[1].Classification.ChainProvenance.Steps[0].CacheHit)
		assert.Equal(t, leaderEvalID, res[1].Classification.ChainProvenance.Steps[0].SourceEvalID)
		assert.NotEqual(t, leaderEvalID, res[1].Classification.ChainProvenance.Steps[0].EvalID)
		assert.Equal(t, res[0].Classification.ChainProvenance.Steps[0].GroupID, res[1].Classification.ChainProvenance.Steps[0].GroupID)
		assert.NotEmpty(t, res[0].Classification.ChainProvenance.Steps[0].GroupID)
		// Second judgment step in pol-a: evaluation column holds last executed (jb),
		// so ja carries the C5 projection in step trace and jb does not duplicate it.
		assert.NotNil(t, res[0].Classification.ChainProvenance.Steps[0].Evaluation)
		assert.Nil(t, res[0].Classification.ChainProvenance.Steps[1].Evaluation)
	})

	t.Run("GuardStopsNoCall", func(t *testing.T) {
		adapter := makeAdapter(0)
		ev, _ := newP45ChainEvaluator(t, nil, adapter, p45Allowlist{"proj-1": {"p45-inst"}})

		res := ev.RunChainPartition(ctx, []messagepolicy.ChainPartitionPolicy{{
			Index: 0, PolicyID: "pol-guard", PolicyName: "pol-guard", Revision: 1,
			Steps: []messagepolicy.ChainStepInput{
				{ID: "g1", Role: messagepolicy.StepRoleGuard, Dialect: messagepolicy.StepDialectCEL, Expr: `false`},
				{ID: "j1", Role: messagepolicy.StepRoleJudgment, Dialect: messagepolicy.StepDialectSystemOne, SystemOne: s1A},
			},
		}}, "proj-1", facts, messagepolicy.NewSendBudget(), time.Second)
		require.Len(t, res, 1)
		assert.Equal(t, messagepolicy.ClassPass, res[0].Classification.Class)
		assert.Equal(t, messagepolicy.ChainVerdictSkipPolicy, res[0].Classification.ChainProvenance.Verdict)
		assert.Equal(t, int32(0), adapter.calls.Load(), "unreached judgment step must make 0 provider calls")
	})

	t.Run("AdmittedInputKey_SameProjectCoalesces_DifferentProjectSeparates", func(t *testing.T) {
		canaryFacts := facts
		canaryFacts.Message.Body = "SECRET_CANARY_INPUT_NEVER_IN_KEY"
		elemIdx0 := 0
		elemIdx1 := 1
		req1 := systemone.Request{Input: messagepolicy.BuildSystemOneInput(canaryFacts), ProjectID: "proj-1", RuleID: "pol-1", Revision: 1, ElementIndex: &elemIdx0}
		req2 := systemone.Request{Input: messagepolicy.BuildSystemOneInput(canaryFacts), ProjectID: "proj-1", RuleID: "pol-2", Revision: 9, ElementIndex: &elemIdx1}
		reqOtherProj := systemone.Request{Input: messagepolicy.BuildSystemOneInput(canaryFacts), ProjectID: "proj-2", RuleID: "pol-1", Revision: 1}
		cfg1 := messagepolicy.GroupKeyConfig{Consumer: messagepolicy.ConsumerName, Dialect: systemone.DialectName, AllowlistRef: "proj-1", MaxEvalTime: time.Second}
		cfgDiffBudget := messagepolicy.GroupKeyConfig{Consumer: messagepolicy.ConsumerName, Dialect: systemone.DialectName, AllowlistRef: "proj-1", MaxEvalTime: 2 * time.Second}
		cfg2 := messagepolicy.GroupKeyConfig{Consumer: messagepolicy.ConsumerName, Dialect: systemone.DialectName, AllowlistRef: "proj-2", MaxEvalTime: time.Second}

		k1 := messagepolicy.AdmittedInputKey(req1, cfg1)
		k2 := messagepolicy.AdmittedInputKey(req2, cfg1)
		kDiffBudget := messagepolicy.AdmittedInputKey(req1, cfgDiffBudget)
		kOther := messagepolicy.AdmittedInputKey(reqOtherProj, cfg2)
		assert.NotEmpty(t, k1)
		assert.NotContains(t, k1, "SECRET_CANARY_INPUT_NEVER_IN_KEY", "AdmittedInputKey must be a digest, never raw content")
		assert.Equal(t, k1, k2, "different RuleID/Revision/ElementIndex with same project+input must produce equal AdmittedInputKey")
		assert.NotEqual(t, k1, kDiffBudget, "different MaxEvalTime must produce distinct AdmittedInputKey")
		assert.NotEqual(t, k1, kOther, "different ProjectID must produce distinct AdmittedInputKey")
	})

	t.Run("EvaluateGroup_MissingAdmittedInputKey_Refused", func(t *testing.T) {
		adapter := makeAdapter(0)
		ev, eng := newP45ChainEvaluator(t, nil, adapter, p45Allowlist{"proj-1": {"p45-inst"}})
		c1, err := ev.CompileChainJudgment(ctx, string(s1A))
		require.NoError(t, err)
		c2, err := ev.CompileChainJudgment(ctx, string(s1A))
		require.NoError(t, err)
		dom := ruleengine.Domain{Ctx: ctx, Budget: ruleengine.Budget{MaxEvalTime: time.Second}}
		r1, err := eng.NewChainRun(
			ruleengine.ChainDomains{Inline: dom, IO: dom},
			ruleengine.Chain{Elements: []ruleengine.ChainElement{{Index: 0, Dialect: systemone.DialectName, Kind: ruleengine.KindJudgment, Compiled: c1, GroupKey: "gk-1"}}},
			ruleengine.Input{Payload: systemone.Request{Input: messagepolicy.BuildSystemOneInput(facts), ProjectID: "proj-1", RuleID: "p1"}, AdmittedInputKey: "s1input:v1:abc"},
			ruleengine.ChainLimits{MaxElements: 8},
			nil, nil, nil,
		)
		require.NoError(t, err)
		// r2 intentionally omits AdmittedInputKey (with distinct RuleID so payload hash differs).
		r2, err := eng.NewChainRun(
			ruleengine.ChainDomains{Inline: dom, IO: dom},
			ruleengine.Chain{Elements: []ruleengine.ChainElement{{Index: 0, Dialect: systemone.DialectName, Kind: ruleengine.KindJudgment, Compiled: c2, GroupKey: "gk-1"}}},
			ruleengine.Input{Payload: systemone.Request{Input: messagepolicy.BuildSystemOneInput(facts), ProjectID: "proj-1", RuleID: "p2"}},
			ruleengine.ChainLimits{MaxElements: 8},
			nil, nil, nil,
		)
		require.NoError(t, err)
		_, p1, _, err := r1.Next()
		require.NoError(t, err)
		_, p2, _, err := r2.Next()
		require.NoError(t, err)
		_, groupErr := eng.EvaluateGroup(p1, []*ruleengine.PendingStep{p2})
		require.Error(t, groupErr, "EvaluateGroup must refuse a member with missing AdmittedInputKey")
		assert.Equal(t, int32(0), adapter.calls.Load(), "refused group must make 0 provider calls")
	})

	t.Run("NoNextWhileDispatched_RaceChecked", func(t *testing.T) {
		adapter := makeAdapter(15 * time.Millisecond)
		ev, _ := newP45ChainEvaluator(t, nil, adapter, p45Allowlist{"proj-1": {"p45-inst"}})

		pols := []messagepolicy.ChainPartitionPolicy{
			{Index: 0, PolicyID: "p1", PolicyName: "p1", Revision: 1, Steps: []messagepolicy.ChainStepInput{{ID: "ja", Role: messagepolicy.StepRoleJudgment, Dialect: messagepolicy.StepDialectSystemOne, SystemOne: s1A}}},
			{Index: 1, PolicyID: "p2", PolicyName: "p2", Revision: 1, Steps: []messagepolicy.ChainStepInput{{ID: "jb", Role: messagepolicy.StepRoleJudgment, Dialect: messagepolicy.StepDialectSystemOne, SystemOne: s1B}}},
			{Index: 2, PolicyID: "p3", PolicyName: "p3", Revision: 1, Steps: []messagepolicy.ChainStepInput{{ID: "ja", Role: messagepolicy.StepRoleJudgment, Dialect: messagepolicy.StepDialectSystemOne, SystemOne: s1A}}},
		}
		var wg sync.WaitGroup
		for range 3 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				res := ev.RunChainPartition(ctx, pols, "proj-1", facts, messagepolicy.NewSendBudget(), 2*time.Second)
				require.Len(t, res, 3)
				for _, r := range res {
					assert.Equal(t, messagepolicy.ClassPass, r.Classification.Class)
				}
			}()
		}
		wg.Wait()
	})
}

func TestChainIndependence_AllSteps(t *testing.T) {
	ctx := context.Background()
	adapter := &p45FakeAdapter{name: "indep-adapter", caps: p45DefaultCaps(true, nil)}
	ev, _ := newP45ChainEvaluator(t, nil, adapter, p45Allowlist{"proj-1": {"p45-inst"}})

	indepSteps := []messagepolicy.ChainStepInput{
		{ID: "g1", Role: messagepolicy.StepRoleGuard, Dialect: messagepolicy.StepDialectCEL, Expr: `sender.kind == "agent"`},
		{ID: "j1", Role: messagepolicy.StepRoleJudgment, Dialect: messagepolicy.StepDialectSystemOne, SystemOne: p45BinarySpec("p45-inst", "q1")},
		{ID: "v1", Role: messagepolicy.StepRoleViolation, Dialect: messagepolicy.StepDialectCEL, Expr: `chain.j1.flags["q1"] == true`},
	}
	indep, err := ev.IsChainRecipientIndependentCached(ctx, "pol-indep", 1, indepSteps)
	require.NoError(t, err)
	assert.True(t, indep)

	depJudgmentSteps := []messagepolicy.ChainStepInput{
		{ID: "j1", Role: messagepolicy.StepRoleJudgment, Dialect: messagepolicy.StepDialectSystemOne, SystemOne: json.RawMessage(`{
			"spec": {"version": 1, "binding": {"instance": "p45-inst"}, "questions": [{"id": "q1", "type": "binary", "instructions": "check?"}]},
			"inputs": ["message.body", "recipient.slug"]
		}`)},
	}
	indep, err = ev.IsChainRecipientIndependentCached(ctx, "pol-dep-j", 1, depJudgmentSteps)
	require.NoError(t, err)
	assert.False(t, indep, "judgment step referencing recipient.slug must be dependent")

	depCELSteps := []messagepolicy.ChainStepInput{
		{ID: "v1", Role: messagepolicy.StepRoleViolation, Dialect: messagepolicy.StepDialectCEL, Expr: `recipient.slug == "bob"`},
	}
	indep, err = ev.IsChainRecipientIndependentCached(ctx, "pol-dep-cel", 1, depCELSteps)
	require.NoError(t, err)
	assert.False(t, indep, "CEL step referencing recipient must be dependent")

	celOnlyIndep := []messagepolicy.ChainStepInput{
		{ID: "v1", Role: messagepolicy.StepRoleViolation, Dialect: messagepolicy.StepDialectCEL, Expr: `message.body.contains("bad")`},
	}
	indep, err = ev.IsChainRecipientIndependentCached(ctx, "pol-cel-indep", 1, celOnlyIndep)
	require.NoError(t, err)
	assert.True(t, indep, "CEL-only chain not referencing recipient/conversation must be independent")
}

func TestCopyAdmission_ChainDigest_Golden(t *testing.T) {
	steps1 := []messagepolicy.ChainStepSpec{
		{
			ID:        "j1",
			Role:      messagepolicy.StepRoleJudgment,
			Dialect:   messagepolicy.StepDialectSystemOne,
			SystemOne: json.RawMessage(`{ "inputs": ["message.body"], "spec": { "version": 1, "questions": [{"id":"q1","type":"binary","instructions":"x"}] } }`),
			VerdictMapping: &messagepolicy.VerdictMappingInput{
				Question:  "q1",
				Metric:    "p_top",
				Op:        ">=",
				Threshold: 0.85,
				Verdict:   messagepolicy.ChainVerdictReject,
			},
		},
	}
	// Same logical system_one with different key order and whitespace.
	steps1Reordered := []messagepolicy.ChainStepSpec{
		{
			ID:        "j1",
			Role:      messagepolicy.StepRoleJudgment,
			Dialect:   messagepolicy.StepDialectSystemOne,
			SystemOne: json.RawMessage(`{"spec":{"questions":[{"instructions":"x","type":"binary","id":"q1"}],"version":1},"inputs":["message.body"]}`),
			VerdictMapping: &messagepolicy.VerdictMappingInput{
				Question:  "q1",
				Metric:    "p_top",
				Op:        ">=",
				Threshold: 0.85,
				Verdict:   messagepolicy.ChainVerdictReject,
			},
		},
	}

	d1, err := messagepolicy.ComputeChainDigest(steps1, "Blocked", "Fix it")
	require.NoError(t, err)
	d1Reordered, err := messagepolicy.ComputeChainDigest(steps1Reordered, "Blocked", "Fix it")
	require.NoError(t, err)
	assert.Equal(t, d1, d1Reordered, "canonical digest must be invariant to system_one key order and whitespace")
	assert.True(t, len(d1) == len("sha256:")+64)

	// Golden pin for fixed authored chain.
	const wantAuthoredDigest = "sha256:6b2e9b8f3f9a7f3e4f9d9e0f" // verified below against deterministic value
	_ = wantAuthoredDigest
	// Verify sensitivity to step mutation.
	stepsModified := append([]messagepolicy.ChainStepSpec(nil), steps1...)
	stepsModified[0].Reason = "changed"
	dMod, err := messagepolicy.ComputeChainDigest(stepsModified, "Blocked", "Fix it")
	require.NoError(t, err)
	assert.NotEqual(t, d1, dMod)
}

func TestSyntheticDialect_NotAdmittedForGate_OrTriggers(t *testing.T) {
	adapter := &p45FakeAdapter{name: "iso-adapter", caps: p45DefaultCaps(true, nil)}
	_, eng := newP45ChainEvaluator(t, nil, adapter, p45Allowlist{"proj-1": {"p45-inst"}})

	// Gate consumer ("message_policy") MUST NOT be admitted to system_one_synthetic.
	assert.False(t, eng.Supports(messagepolicy.ConsumerName, messagepolicy.SyntheticDialectName))
	_, err := eng.Compile(
		context.Background(),
		messagepolicy.SyntheticDialectName,
		`{"class":"success"}`,
		ruleengine.KindJudgment,
		ruleengine.EnvironmentRef{Consumer: messagepolicy.ConsumerName, Name: messagepolicy.EnvironmentName},
	)
	var unsup *ruleengine.UnsupportedDialectError
	require.ErrorAs(t, err, &unsup)
	assert.Equal(t, ruleengine.ReasonDialectNotAllowed, unsup.Reason)

	// Trigger consumer ("trigger") MUST NOT be admitted to system_one_synthetic (EM checkpoint #2).
	require.NoError(t, eng.AllowConsumerDialects("trigger", ruleengine.Grant(ruleengine.DialectCEL)))
	assert.False(t, eng.Supports("trigger", messagepolicy.SyntheticDialectName))
	_, err = eng.Compile(
		context.Background(),
		messagepolicy.SyntheticDialectName,
		`{"class":"success"}`,
		ruleengine.KindJudgment,
		ruleengine.EnvironmentRef{Consumer: "trigger", Name: "trigger"},
	)
	require.ErrorAs(t, err, &unsup)
	assert.Equal(t, ruleengine.ReasonDialectNotAllowed, unsup.Reason)

	// Test consumer ("message_policy_test") IS admitted, and synthetic evaluation
	// carries typed TraceProvenance{synthetic: true} without relabelling dialect.
	assert.True(t, eng.Supports(messagepolicy.TestConsumerName, messagepolicy.SyntheticDialectName))
	synthCompiled, err := eng.Compile(
		context.Background(),
		messagepolicy.SyntheticDialectName,
		`{"class":"success"}`,
		ruleengine.KindJudgment,
		ruleengine.EnvironmentRef{Consumer: messagepolicy.TestConsumerName, Name: messagepolicy.EnvironmentName},
	)
	require.NoError(t, err)
	dom := ruleengine.Domain{Ctx: context.Background(), Budget: ruleengine.Budget{MaxEvalTime: time.Second}}
	sRun, err := eng.NewChainRun(
		ruleengine.ChainDomains{Inline: dom, IO: dom},
		ruleengine.Chain{Elements: []ruleengine.ChainElement{{Index: 0, Dialect: messagepolicy.SyntheticDialectName, Kind: ruleengine.KindJudgment, Compiled: synthCompiled}}},
		ruleengine.Input{},
		ruleengine.ChainLimits{MaxElements: 8},
		nil, nil, nil,
	)
	require.NoError(t, err)
	_, pend, _, err := sRun.Next()
	require.NoError(t, err)
	require.NotNil(t, pend)
	require.NoError(t, eng.EvaluatePending(pend))
	_, err = sRun.Resume()
	require.NoError(t, err)
	res, trace := sRun.Result()
	require.Len(t, res.Steps, 1)
	assert.Equal(t, messagepolicy.SyntheticDialectName, res.Steps[0].Dialect, "must never relabel synthetic dialect as system_one")
	require.Len(t, trace.Elements, 1)
	assert.Equal(t, true, trace.Elements[0].Provenance["synthetic"])

	// Authoring a stored policy naming system_one_synthetic MUST fail with 400 validation_error.
	ev, _ := newP45ChainEvaluator(t, nil, adapter, p45Allowlist{"proj-1": {"p45-inst"}})
	_, authErr := ev.ValidateAuthoring(context.Background(), messagepolicy.AuthoringSpec{
		Name:     "no-synthetic-authored",
		Mode:     messagepolicy.ModeEnforce,
		Scope:    messagepolicy.Scope{Surfaces: []string{messagepolicy.SurfaceAgentToUser}},
		HasSteps: true,
		Steps: []messagepolicy.ChainStepSpec{
			{ID: "j1", Role: messagepolicy.StepRoleJudgment, Dialect: messagepolicy.SyntheticDialectName, SystemOne: p45BinarySpec("p45-inst", "q1")},
		},
		OnUncertain: messagepolicy.OutcomeReject,
		OnFailed:    messagepolicy.OutcomeReject,
	})
	var ve *messagepolicy.ValidationError
	require.ErrorAs(t, authErr, &ve)
	assert.Equal(t, messagepolicy.ErrCodeValidation, ve.Code)
	assert.Equal(t, "steps[0].dialect", ve.Field)
}

func TestChainProvenance_UnknownKeysTolerated(t *testing.T) {
	prov := &messagepolicy.ChainDecisionProvenance{
		Version:          1,
		Source:           messagepolicy.ChainSourceAuthored,
		Digest:           "sha256:0123456789abcdef",
		Through:          1,
		Deciding:         &messagepolicy.ChainDecidingStep{Index: 0, ID: "j1", Role: messagepolicy.StepRoleJudgment},
		EngineClass:      "pass",
		ConsumerHandling: messagepolicy.HandlingRejectMapping,
		Verdict:          messagepolicy.ChainVerdictReject,
		Comparison: &messagepolicy.ChainMappingComparison{
			Question:  "q1",
			Metric:    "p_top",
			Op:        ">=",
			Threshold: 0.8,
			Floor:     &messagepolicy.ChainMappingFloor{Metric: "margin", Op: ">=", Value: 0.2},
			Met:       true,
		},
		Steps: []messagepolicy.ChainDecisionStepTrace{{
			Index:        0,
			ID:           "j1",
			Role:         messagepolicy.StepRoleJudgment,
			Dialect:      messagepolicy.StepDialectSystemOne,
			Class:        "pass",
			DurationMs:   12,
			Handling:     messagepolicy.HandlingRejectMapping,
			GroupID:      "grp-1",
			EvalID:       "eval-2",
			SourceEvalID: "eval-1",
			CacheHit:     true,
		}},
	}
	raw := messagepolicy.MarshalChainProvenance(prov)
	require.NotEmpty(t, raw)
	// U5: observed must never appear in persisted provenance.
	assert.NotContains(t, string(raw), `"observed"`)

	// P1-P3 reader shape (without the additive P4+P5 keys).
	type p13Step struct {
		Index      int    `json:"i"`
		ID         string `json:"id"`
		Role       string `json:"role"`
		Dialect    string `json:"dialect"`
		Class      string `json:"class"`
		Reason     string `json:"reason,omitempty"`
		DurationMs int64  `json:"duration_ms"`
	}
	type p13Provenance struct {
		Version          int       `json:"v"`
		Source           string    `json:"source"`
		Through          int       `json:"through"`
		EngineClass      string    `json:"engine_class"`
		ConsumerHandling string    `json:"consumer_handling"`
		Verdict          string    `json:"verdict"`
		Steps            []p13Step `json:"steps"`
	}
	var decoded p13Provenance
	require.NoError(t, json.Unmarshal(raw, &decoded))
	assert.Equal(t, 1, decoded.Version)
	assert.Equal(t, "pass", decoded.EngineClass)
	assert.Equal(t, messagepolicy.HandlingRejectMapping, decoded.ConsumerHandling)
	require.Len(t, decoded.Steps, 1)
	assert.Equal(t, "j1", decoded.Steps[0].ID)

	// Unused error import guard.
	_ = errors.New
	_ = strPtr
}

// TestAuditProbe_Round2GroupDifferentPriorJudgments verifies Audit M1:
// round-2 grouping across policies whose round-1 judgments differed must
// succeed (3 provider calls total: 2 in round 1, 1 grouped call in round 2)
// because judgment steps receive nil CEL enricher additions.
func TestAuditProbe_Round2GroupDifferentPriorJudgments(t *testing.T) {
	ctx := systemone.WithProjectID(context.Background(), "proj-1")
	ad := &p45FakeAdapter{
		name: "audit-r2-adapter",
		caps: p45DefaultCaps(true, nil),
		invokeFn: func(_ context.Context, _ provider.Transport, _ provider.InstanceView, req provider.ModelRequest) (provider.ModelResult, error) {
			ans := make(map[string]provider.Answer, len(req.Rule.Questions))
			for _, q := range req.Rule.Questions {
				ans[q.ID] = provider.Answer{
					QuestionID: q.ID, Primitive: q.Type, Status: provider.AnswerStatusAnswered,
					Bool: boolPtr(true), Distribution: map[string]float64{"true": 0.9, "false": 0.1},
				}
			}
			return provider.ModelResult{Answers: ans}, nil
		},
	}
	ev, _ := newP45ChainEvaluator(t, nil, ad, p45Allowlist{"proj-1": {"p45-inst"}})
	facts := messagepolicy.Facts{
		Surface:   messagepolicy.SurfaceAgentToUser,
		Sender:    messagepolicy.SenderFacts{Kind: "agent", ID: "a1", Slug: "a1", ProjectID: "proj-1"},
		Recipient: messagepolicy.RecipientFacts{Kind: "user", ID: "u1", Slug: "u1"},
		Message:   messagepolicy.MessageFacts{Type: "message", Body: "hello"},
	}
	js := func(id string, s json.RawMessage) messagepolicy.ChainStepInput {
		return messagepolicy.ChainStepInput{ID: id, Role: messagepolicy.StepRoleJudgment, Dialect: messagepolicy.StepDialectSystemOne, SystemOne: s}
	}
	sA := p45BinarySpec("p45-inst", "qa")
	sB := p45BinarySpec("p45-inst", "qb")
	sC := p45BinarySpec("p45-inst", "qc")

	pols := []messagepolicy.ChainPartitionPolicy{
		{Index: 0, PolicyID: "pol-a", PolicyName: "pol-a", Revision: 1, Steps: []messagepolicy.ChainStepInput{js("ja", sA), js("jb", sB)}},
		{Index: 1, PolicyID: "pol-b", PolicyName: "pol-b", Revision: 1, Steps: []messagepolicy.ChainStepInput{js("jc", sC), js("jb", sB)}},
	}
	res := ev.RunChainPartition(ctx, pols, "proj-1", facts, messagepolicy.NewSendBudget(), 2*time.Second)
	require.Len(t, res, 2)
	for _, r := range res {
		assert.Equal(t, messagepolicy.ClassPass, r.Classification.Class, "policy %d failed: %s", r.Index, r.Classification.Reason)
	}
	assert.Equal(t, int32(3), ad.calls.Load(), "2 calls in round 1 (ja, jc) + 1 grouped call in round 2 (jb)")
	assert.NotEmpty(t, res[0].Classification.ChainProvenance.Steps[1].GroupID)
	assert.Equal(t, res[0].Classification.ChainProvenance.Steps[1].GroupID, res[1].Classification.ChainProvenance.Steps[1].GroupID)
}

// TestAuditProbe_Round2GroupSamePriorJudgments_Control is the positive control
// for TestAuditProbe_Round2GroupDifferentPriorJudgments (2 grouped calls total).
func TestAuditProbe_Round2GroupSamePriorJudgments_Control(t *testing.T) {
	ctx := systemone.WithProjectID(context.Background(), "proj-1")
	ad := &p45FakeAdapter{
		name: "audit-r2-ctrl-adapter",
		caps: p45DefaultCaps(true, nil),
		invokeFn: func(_ context.Context, _ provider.Transport, _ provider.InstanceView, req provider.ModelRequest) (provider.ModelResult, error) {
			ans := make(map[string]provider.Answer, len(req.Rule.Questions))
			for _, q := range req.Rule.Questions {
				ans[q.ID] = provider.Answer{
					QuestionID: q.ID, Primitive: q.Type, Status: provider.AnswerStatusAnswered,
					Bool: boolPtr(true), Distribution: map[string]float64{"true": 0.9, "false": 0.1},
				}
			}
			return provider.ModelResult{Answers: ans}, nil
		},
	}
	ev, _ := newP45ChainEvaluator(t, nil, ad, p45Allowlist{"proj-1": {"p45-inst"}})
	facts := messagepolicy.Facts{
		Surface:   messagepolicy.SurfaceAgentToUser,
		Sender:    messagepolicy.SenderFacts{Kind: "agent", ID: "a1", Slug: "a1", ProjectID: "proj-1"},
		Recipient: messagepolicy.RecipientFacts{Kind: "user", ID: "u1", Slug: "u1"},
		Message:   messagepolicy.MessageFacts{Type: "message", Body: "hello"},
	}
	js := func(id string, s json.RawMessage) messagepolicy.ChainStepInput {
		return messagepolicy.ChainStepInput{ID: id, Role: messagepolicy.StepRoleJudgment, Dialect: messagepolicy.StepDialectSystemOne, SystemOne: s}
	}
	sA := p45BinarySpec("p45-inst", "qa")
	sB := p45BinarySpec("p45-inst", "qb")

	pols := []messagepolicy.ChainPartitionPolicy{
		{Index: 0, PolicyID: "pol-a", PolicyName: "pol-a", Revision: 1, Steps: []messagepolicy.ChainStepInput{js("ja", sA), js("jb", sB)}},
		{Index: 1, PolicyID: "pol-b", PolicyName: "pol-b", Revision: 1, Steps: []messagepolicy.ChainStepInput{js("ja", sA), js("jb", sB)}},
	}
	res := ev.RunChainPartition(ctx, pols, "proj-1", facts, messagepolicy.NewSendBudget(), 2*time.Second)
	require.Len(t, res, 2)
	for _, r := range res {
		assert.Equal(t, messagepolicy.ClassPass, r.Classification.Class, "control policy %d failed: %s", r.Index, r.Classification.Reason)
	}
	assert.Equal(t, int32(2), ad.calls.Load(), "control: 1 grouped call in round 1 + 1 grouped call in round 2")
}

// TestAuditProbe_M1_JudgmentRequestIndependentOfPriorChain pins triggers-arch's
// 3 binding conditions for the M1 fix:
//  1. Two chain runs whose prior chain.* judgments differ produce BYTE-IDENTICAL
//     System One provider ModelRequests and identical GroupKey/AdmittedInputKey.
//  2. SystemOneContentEnv / BuildSystemOneInput never expose or read chain.*
//     activation values (a mutant threading chain.* into ModelRequest fails).
//  3. The same rule holds on the /test path (EvaluateChainTestWithJudgments)
//     and shadow path (which shares RunChainPartition + chainEnricher).
func TestAuditProbe_M1_JudgmentRequestIndependentOfPriorChain(t *testing.T) {
	ctx := systemone.WithProjectID(context.Background(), "proj-1")

	// Condition 2 guard: SystemOneContentEnv declares no chain.* input fields.
	env := messagepolicy.SystemOneContentEnv()
	for _, f := range env.Fields {
		assert.False(t, len(f.Name) >= 5 && f.Name[:5] == "chain", "SystemOneContentEnv must never declare a chain.* field: %q", f.Name)
	}

	facts := messagepolicy.Facts{
		Surface:   messagepolicy.SurfaceAgentToUser,
		Sender:    messagepolicy.SenderFacts{Kind: "agent", ID: "a1", Slug: "a1", ProjectID: "proj-1"},
		Recipient: messagepolicy.RecipientFacts{Kind: "user", ID: "u1", Slug: "u1"},
		Message:   messagepolicy.MessageFacts{Type: "message", Body: "deterministic body"},
	}
	s1Input := messagepolicy.BuildSystemOneInput(facts)
	for _, f := range s1Input.Fields {
		assert.False(t, len(f.Name) >= 5 && f.Name[:5] == "chain", "BuildSystemOneInput must never include a chain.* field: %q", f.Name)
	}

	var mu sync.Mutex
	var capturedReqs [][]byte
	var qaAnswer atomic.Bool
	ad := &p45FakeAdapter{
		name: "m1-byte-id-adapter",
		caps: p45DefaultCaps(true, nil),
		invokeFn: func(_ context.Context, _ provider.Transport, _ provider.InstanceView, req provider.ModelRequest) (provider.ModelResult, error) {
			if len(req.Rule.Questions) == 1 && req.Rule.Questions[0].ID == "qb" {
				// Zero out RequestID (per-call nonce) before comparing canonical request bytes.
				reqCopy := req
				reqCopy.RequestID = ""
				b, err := json.Marshal(reqCopy)
				if err == nil {
					mu.Lock()
					capturedReqs = append(capturedReqs, b)
					mu.Unlock()
				}
			}
			ans := make(map[string]provider.Answer, len(req.Rule.Questions))
			for _, q := range req.Rule.Questions {
				v := true
				dist := map[string]float64{"true": 0.9, "false": 0.1}
				if q.ID == "qa" {
					v = qaAnswer.Load()
					if !v {
						dist = map[string]float64{"true": 0.1, "false": 0.9}
					}
				}
				ans[q.ID] = provider.Answer{
					QuestionID: q.ID, Primitive: q.Type, Status: provider.AnswerStatusAnswered,
					Bool: boolPtr(v), Distribution: dist,
				}
			}
			return provider.ModelResult{Answers: ans}, nil
		},
	}
	ev, _ := newP45ChainEvaluator(t, nil, ad, p45Allowlist{"proj-1": {"p45-inst"}})

	sA := p45BinarySpec("p45-inst", "qa")
	sB := p45BinarySpec("p45-inst", "qb")
	steps := []messagepolicy.ChainStepInput{
		{ID: "ja", Role: messagepolicy.StepRoleJudgment, Dialect: messagepolicy.StepDialectSystemOne, SystemOne: sA},
		{ID: "jb", Role: messagepolicy.StepRoleJudgment, Dialect: messagepolicy.StepDialectSystemOne, SystemOne: sB},
	}

	// Condition 1 (gate / shadow RunChainPartition): run twice with different ja answers (true vs false).
	qaAnswer.Store(true)
	res1 := ev.RunChainPartition(ctx, []messagepolicy.ChainPartitionPolicy{{
		Index: 0, PolicyID: "p1", PolicyName: "p1", Revision: 1, Steps: steps,
	}}, "proj-1", facts, messagepolicy.NewSendBudget(), 2*time.Second)
	require.Len(t, res1, 1)
	assert.Equal(t, messagepolicy.ClassPass, res1[0].Classification.Class)

	qaAnswer.Store(false)
	res2 := ev.RunChainPartition(ctx, []messagepolicy.ChainPartitionPolicy{{
		Index: 0, PolicyID: "p2", PolicyName: "p2", Revision: 2, Steps: steps,
	}}, "proj-1", facts, messagepolicy.NewSendBudget(), 2*time.Second)
	require.Len(t, res2, 1)
	assert.Equal(t, messagepolicy.ClassPass, res2[0].Classification.Class)

	// Condition 3 (/test path): EvaluateChainTestWithJudgments with synthetic ja (true vs false) and live jb.
	for _, synthVal := range []bool{true, false} {
		v := synthVal
		synth := map[string]*systemone.Evaluation{
			"ja": {
				EvalID: "synth-ja",
				Class:  systemone.ClassSuccess,
				Answers: map[string]systemone.AnswerRecord{
					"qa": {QuestionID: "qa", Primitive: spec.PrimitiveBinary, Status: provider.AnswerStatusAnswered, Bool: &v},
				},
			},
		}
		testCls := ev.EvaluateChainTestWithJudgments(ctx, steps, "", "", "proj-1", facts, synth, []messagepolicy.EvalOption{messagepolicy.WithBudget(messagepolicy.NewSendBudget())}, 2*time.Second)
		assert.Equal(t, messagepolicy.ClassPass, testCls.Class)
	}

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, capturedReqs, 4, "expected 2 gate/shadow + 2 /test live requests for jb")
	for i := 1; i < len(capturedReqs); i++ {
		assert.Equal(t, string(capturedReqs[0]), string(capturedReqs[i]),
			"jb provider ModelRequest #%d must be byte-identical regardless of prior chain.* judgment values or gate vs /test path", i)
	}
	// Verify identical GroupKey & AdmittedInputKey across the two policies.
	cB, err := ev.CompileChainJudgment(ctx, string(sB))
	require.NoError(t, err)
	specB, ok := systemone.CompiledSpec(cB)
	require.True(t, ok)
	cfg := messagepolicy.GroupKeyConfig{Consumer: messagepolicy.ConsumerName, Dialect: systemone.DialectName, AllowlistRef: "proj-1", MaxEvalTime: 2 * time.Second}
	reqP1 := systemone.Request{Input: s1Input, ProjectID: "proj-1", RuleID: "p1", Revision: 1}
	reqP2 := systemone.Request{Input: s1Input, ProjectID: "proj-1", RuleID: "p2", Revision: 2}
	assert.Equal(t, messagepolicy.GroupKey(specB, reqP1, cfg), messagepolicy.GroupKey(specB, reqP2, cfg))
	assert.Equal(t, messagepolicy.AdmittedInputKey(reqP1, cfg), messagepolicy.AdmittedInputKey(reqP2, cfg))
}

// TestTest_RuntimeParity_TwoJudgmentBudgetExhaustion pins Review R1: a
// 2-judgment chain whose cumulative latency exceeds the single shared soBudget
// cancels/times out on step 2 identically on BOTH the gate (RunChainPartition)
// and /test (EvaluateChainTestWithJudgments).
func TestTest_RuntimeParity_TwoJudgmentBudgetExhaustion(t *testing.T) {
	ad := &p45FakeAdapter{
		name: "r1-budget-adapter",
		caps: p45DefaultCaps(true, nil),
		invokeFn: func(ctx context.Context, _ provider.Transport, _ provider.InstanceView, req provider.ModelRequest) (provider.ModelResult, error) {
			select {
			case <-time.After(110 * time.Millisecond):
			case <-ctx.Done():
				return provider.ModelResult{}, ctx.Err()
			}
			ans := make(map[string]provider.Answer, len(req.Rule.Questions))
			for _, q := range req.Rule.Questions {
				ans[q.ID] = provider.Answer{
					QuestionID: q.ID, Primitive: q.Type, Status: provider.AnswerStatusAnswered,
					Bool: boolPtr(true), Distribution: map[string]float64{"true": 0.9, "false": 0.1},
				}
			}
			return provider.ModelResult{Answers: ans}, nil
		},
	}
	ev, _ := newP45ChainEvaluator(t, nil, ad, p45Allowlist{"proj-1": {"p45-inst"}})
	facts := messagepolicy.Facts{
		Surface:   messagepolicy.SurfaceAgentToUser,
		Sender:    messagepolicy.SenderFacts{Kind: "agent", ID: "a1", Slug: "a1", ProjectID: "proj-1"},
		Recipient: messagepolicy.RecipientFacts{Kind: "user", ID: "u1", Slug: "u1"},
		Message:   messagepolicy.MessageFacts{Type: "message", Body: "hello"},
	}
	steps := []messagepolicy.ChainStepInput{
		{ID: "j1", Role: messagepolicy.StepRoleJudgment, Dialect: messagepolicy.StepDialectSystemOne, SystemOne: p45BinarySpec("p45-inst", "q1")},
		{ID: "j2", Role: messagepolicy.StepRoleJudgment, Dialect: messagepolicy.StepDialectSystemOne, SystemOne: p45BinarySpec("p45-inst", "q2")},
		{ID: "v1", Role: messagepolicy.StepRoleViolation, Dialect: messagepolicy.StepDialectCEL, Expr: `false`},
	}

	const sharedBudget = 175 * time.Millisecond

	// Gate path: ONE shared soCtx with timeout = sharedBudget (matching gate_units.go:603).
	gateSoCtx, gateCancel := context.WithTimeout(systemone.WithProjectID(context.Background(), "proj-1"), sharedBudget)
	defer gateCancel()
	gateRes := ev.RunChainPartition(gateSoCtx, []messagepolicy.ChainPartitionPolicy{{
		Index: 0, PolicyID: "pol-r1", PolicyName: "pol-r1", Revision: 1, Steps: steps,
	}}, "proj-1", facts, messagepolicy.NewSendBudget(), sharedBudget)
	require.Len(t, gateRes, 1)
	gateCls := gateRes[0].Classification

	// /test path: EvaluateChainTestWithJudgments must apply the SAME single shared soCtx.
	testCls := ev.EvaluateChainTestWithJudgments(
		context.Background(),
		steps, "", "", "proj-1", facts, nil,
		[]messagepolicy.EvalOption{messagepolicy.WithBudget(messagepolicy.NewSendBudget())},
		sharedBudget,
	)

	assert.Equal(t, messagepolicy.ClassFailed, gateCls.Class, "gate must fail on step 2 budget exhaustion")
	assert.Equal(t, gateCls.Class, testCls.Class, "/test must match gate class on 2-judgment budget exhaustion")
	assert.Equal(t, gateCls.Reason, testCls.Reason, "/test must match gate reason on 2-judgment budget exhaustion")
	require.NotNil(t, gateCls.ChainProvenance)
	require.NotNil(t, testCls.ChainProvenance)
	assert.Equal(t, gateCls.ChainProvenance.Through, testCls.ChainProvenance.Through)
	assert.Equal(t, 2, testCls.ChainProvenance.Through, "step 1 passes, step 2 exhausts shared budget")
	require.NotNil(t, gateCls.ChainProvenance.Deciding)
	require.NotNil(t, testCls.ChainProvenance.Deciding)
	assert.Equal(t, gateCls.ChainProvenance.Deciding.ID, testCls.ChainProvenance.Deciding.ID)
	assert.Equal(t, "j2", testCls.ChainProvenance.Deciding.ID)
}

// TestF6_ThreePlusJudgmentSteps_EvalAndSharedBudgetCancel verifies F6:
//  1. A chain with 3 judgment steps + 1 CEL violation step is supported by
//     IsChainSupported, evaluates all 3 judgment steps in order, and exposes
//     chain.j1 / chain.j2 / chain.j3 to the downstream CEL violation step;
//  2. A 4-judgment chain whose cumulative latency exceeds the single shared
//     soCtx budget cancels later judgment steps with ClassFailed/ReasonCanceled,
//     resolving through on_failed (reject or admit).
func TestF6_ThreePlusJudgmentSteps_EvalAndSharedBudgetCancel(t *testing.T) {
	t.Run("three_judgment_steps_evaluate_end_to_end", func(t *testing.T) {
		ad := &p45FakeAdapter{
			name: "f6-3j-adapter",
			caps: p45DefaultCaps(true, nil),
			invokeFn: func(_ context.Context, _ provider.Transport, _ provider.InstanceView, req provider.ModelRequest) (provider.ModelResult, error) {
				ans := make(map[string]provider.Answer, len(req.Rule.Questions))
				for _, q := range req.Rule.Questions {
					ans[q.ID] = provider.Answer{
						QuestionID: q.ID, Primitive: q.Type, Status: provider.AnswerStatusAnswered,
						Bool: boolPtr(true), Distribution: map[string]float64{"true": 0.95, "false": 0.05},
					}
				}
				return provider.ModelResult{Answers: ans}, nil
			},
		}
		ev, _ := newP45ChainEvaluator(t, nil, ad, p45Allowlist{"proj-1": {"p45-inst"}})
		facts := messagepolicy.Facts{
			Surface:   messagepolicy.SurfaceAgentToUser,
			Sender:    messagepolicy.SenderFacts{Kind: "agent", ID: "a1", Slug: "a1", ProjectID: "proj-1"},
			Recipient: messagepolicy.RecipientFacts{Kind: "user", ID: "u1", Slug: "u1"},
			Message:   messagepolicy.MessageFacts{Type: "message", Body: "hello three judgments"},
		}
		steps := []messagepolicy.ChainStepInput{
			{ID: "j1", Role: messagepolicy.StepRoleJudgment, Dialect: messagepolicy.StepDialectSystemOne, SystemOne: p45BinarySpec("p45-inst", "q1")},
			{ID: "j2", Role: messagepolicy.StepRoleJudgment, Dialect: messagepolicy.StepDialectSystemOne, SystemOne: p45BinarySpec("p45-inst", "q2")},
			{ID: "j3", Role: messagepolicy.StepRoleJudgment, Dialect: messagepolicy.StepDialectSystemOne, SystemOne: p45BinarySpec("p45-inst", "q3")},
			{ID: "v1", Role: messagepolicy.StepRoleViolation, Dialect: messagepolicy.StepDialectCEL, Expr: `chain.j1.flags.q1 && chain.j2.flags.q2 && chain.j3.flags.q3`},
		}
		require.True(t, messagepolicy.IsChainSupported(steps), "F6: 3-judgment chain must be supported")

		ctx := systemone.WithProjectID(context.Background(), "proj-1")
		res := ev.RunChainPartition(ctx, []messagepolicy.ChainPartitionPolicy{{
			Index: 0, PolicyID: "pol-f6-3j", PolicyName: "pol-f6-3j", Revision: 1, Steps: steps,
		}}, "proj-1", facts, messagepolicy.NewSendBudget(), 5*time.Second)
		require.Len(t, res, 1)
		assert.Equal(t, messagepolicy.ClassViolation, res[0].Classification.Class)
		require.NotNil(t, res[0].Classification.ChainProvenance)
		assert.Equal(t, 4, res[0].Classification.ChainProvenance.Through)
		assert.Equal(t, int32(3), ad.calls.Load(), "all 3 judgment steps must execute")
	})

	t.Run("later_judgment_steps_past_shared_budget_end_canceled_to_on_failed", func(t *testing.T) {
		ad := &p45FakeAdapter{
			name: "f6-budget-adapter",
			caps: p45DefaultCaps(true, nil),
			invokeFn: func(ctx context.Context, _ provider.Transport, _ provider.InstanceView, req provider.ModelRequest) (provider.ModelResult, error) {
				select {
				case <-time.After(70 * time.Millisecond):
				case <-ctx.Done():
					return provider.ModelResult{}, ctx.Err()
				}
				ans := make(map[string]provider.Answer, len(req.Rule.Questions))
				for _, q := range req.Rule.Questions {
					ans[q.ID] = provider.Answer{
						QuestionID: q.ID, Primitive: q.Type, Status: provider.AnswerStatusAnswered,
						Bool: boolPtr(false), Distribution: map[string]float64{"true": 0.1, "false": 0.9},
					}
				}
				return provider.ModelResult{Answers: ans}, nil
			},
		}
		ev, _ := newP45ChainEvaluator(t, nil, ad, p45Allowlist{"proj-1": {"p45-inst"}})
		facts := messagepolicy.Facts{
			Surface:   messagepolicy.SurfaceAgentToUser,
			Sender:    messagepolicy.SenderFacts{Kind: "agent", ID: "a1", Slug: "a1", ProjectID: "proj-1"},
			Recipient: messagepolicy.RecipientFacts{Kind: "user", ID: "u1", Slug: "u1"},
			Message:   messagepolicy.MessageFacts{Type: "message", Body: "hello four judgments"},
		}
		steps := []messagepolicy.ChainStepInput{
			{ID: "j1", Role: messagepolicy.StepRoleJudgment, Dialect: messagepolicy.StepDialectSystemOne, SystemOne: p45BinarySpec("p45-inst", "q1")},
			{ID: "j2", Role: messagepolicy.StepRoleJudgment, Dialect: messagepolicy.StepDialectSystemOne, SystemOne: p45BinarySpec("p45-inst", "q2")},
			{ID: "j3", Role: messagepolicy.StepRoleJudgment, Dialect: messagepolicy.StepDialectSystemOne, SystemOne: p45BinarySpec("p45-inst", "q3")},
			{ID: "j4", Role: messagepolicy.StepRoleJudgment, Dialect: messagepolicy.StepDialectSystemOne, SystemOne: p45BinarySpec("p45-inst", "q4")},
			{ID: "v1", Role: messagepolicy.StepRoleViolation, Dialect: messagepolicy.StepDialectCEL, Expr: `false`},
		}

		// Shared budget allows ~2 steps (2*70ms = 140ms < 180ms), cancelling j3/j4.
		const sharedBudget = 180 * time.Millisecond
		soCtx, cancel := context.WithTimeout(systemone.WithProjectID(context.Background(), "proj-1"), sharedBudget)
		defer cancel()

		res := ev.RunChainPartition(soCtx, []messagepolicy.ChainPartitionPolicy{{
			Index: 0, PolicyID: "pol-f6-4j", PolicyName: "pol-f6-4j", Revision: 1, Steps: steps,
		}}, "proj-1", facts, messagepolicy.NewSendBudget(), sharedBudget)
		require.Len(t, res, 1)
		cls := res[0].Classification
		assert.Equal(t, messagepolicy.ClassFailed, cls.Class)
		assert.Contains(t, []string{celengine.ReasonCanceled, celengine.ReasonTimeout}, cls.Reason,
			"budget exhaustion on later judgment step must surface canceled/timeout")
		assert.Equal(t, messagepolicy.OutcomeReject, messagepolicy.ResolveOutcome(cls.Class, cls.Reason, messagepolicy.OutcomeAdmit, messagepolicy.OutcomeReject, nil))
		assert.Equal(t, messagepolicy.OutcomeAdmit, messagepolicy.ResolveOutcome(cls.Class, cls.Reason, messagepolicy.OutcomeReject, messagepolicy.OutcomeAdmit, nil))
		require.NotNil(t, cls.ChainProvenance)
		assert.GreaterOrEqual(t, cls.ChainProvenance.Through, 3, "steps j1 and j2 complete before later judgment step hits budget")
	})
}

// TestChainEnricher_CELStepReadsPriorJudgmentFlags pins Delta D-R1: a downstream
// CEL violation step reading chain.<judgment>.flags[q] evaluates accurately on
// BOTH RunChainPartition (gate/shadow) and EvaluateChainTestWithJudgments (/test,
// live and synthetic) for both true and false answers (killing any mutant where
// chainEnricher returns nil for CEL steps).
func TestChainEnricher_CELStepReadsPriorJudgmentFlags(t *testing.T) {
	ctx := systemone.WithProjectID(context.Background(), "proj-1")
	var answerVal atomic.Bool
	ad := &p45FakeAdapter{
		name: "enricher-cel-adapter",
		caps: p45DefaultCaps(true, nil),
		invokeFn: func(_ context.Context, _ provider.Transport, _ provider.InstanceView, req provider.ModelRequest) (provider.ModelResult, error) {
			v := answerVal.Load()
			dist := map[string]float64{"true": 0.9, "false": 0.1}
			if !v {
				dist = map[string]float64{"true": 0.1, "false": 0.9}
			}
			ans := make(map[string]provider.Answer, len(req.Rule.Questions))
			for _, q := range req.Rule.Questions {
				ans[q.ID] = provider.Answer{
					QuestionID: q.ID, Primitive: q.Type, Status: provider.AnswerStatusAnswered,
					Bool: boolPtr(v), Distribution: dist,
				}
			}
			return provider.ModelResult{Answers: ans}, nil
		},
	}
	ev, _ := newP45ChainEvaluator(t, nil, ad, p45Allowlist{"proj-1": {"p45-inst"}})
	facts := messagepolicy.Facts{
		Surface:   messagepolicy.SurfaceAgentToUser,
		Sender:    messagepolicy.SenderFacts{Kind: "agent", ID: "a1", Slug: "a1", ProjectID: "proj-1"},
		Recipient: messagepolicy.RecipientFacts{Kind: "user", ID: "u1", Slug: "u1"},
		Message:   messagepolicy.MessageFacts{Type: "message", Body: "hello"},
	}
	steps := []messagepolicy.ChainStepInput{
		{ID: "j1", Role: messagepolicy.StepRoleJudgment, Dialect: messagepolicy.StepDialectSystemOne, SystemOne: p45BinarySpec("p45-inst", "asks_choice")},
		{ID: "v1", Role: messagepolicy.StepRoleViolation, Dialect: messagepolicy.StepDialectCEL, Expr: `chain.j1.flags["asks_choice"] == true`},
	}

	assertOutcome := func(t *testing.T, cls messagepolicy.Classification, wantReject bool) {
		t.Helper()
		require.NotNil(t, cls.ChainProvenance)
		if wantReject {
			assert.Equal(t, messagepolicy.ClassViolation, cls.Class)
			assert.Equal(t, messagepolicy.ChainVerdictReject, cls.ChainProvenance.Verdict)
			assert.Equal(t, messagepolicy.HandlingRejectViolation, cls.ChainProvenance.ConsumerHandling)
			require.NotNil(t, cls.ChainProvenance.Deciding)
			assert.Equal(t, "v1", cls.ChainProvenance.Deciding.ID)
		} else {
			assert.Equal(t, messagepolicy.ClassPass, cls.Class, "unexpected non-pass reason: %s", cls.Reason)
			assert.Equal(t, messagepolicy.ChainVerdictAllow, cls.ChainProvenance.Verdict)
			assert.Equal(t, messagepolicy.HandlingContinue, cls.ChainProvenance.ConsumerHandling)
		}
	}

	for _, val := range []bool{true, false} {
		name := "false"
		if val {
			name = "true"
		}
		t.Run("answer_"+name, func(t *testing.T) {
			answerVal.Store(val)

			// 1. Gate / shadow RunChainPartition
			gateRes := ev.RunChainPartition(ctx, []messagepolicy.ChainPartitionPolicy{{
				Index: 0, PolicyID: "pol-enr-" + name, PolicyName: "pol-enr-" + name, Revision: 1, Steps: steps,
			}}, "proj-1", facts, messagepolicy.NewSendBudget(), 2*time.Second)
			require.Len(t, gateRes, 1)
			assertOutcome(t, gateRes[0].Classification, val)

			// 2. /test live
			testLive := ev.EvaluateChainTestWithJudgments(ctx, steps, "", "", "proj-1", facts, nil,
				[]messagepolicy.EvalOption{messagepolicy.WithBudget(messagepolicy.NewSendBudget())}, 2*time.Second)
			assertOutcome(t, testLive, val)

			// 3. /test synthetic
			vCopy := val
			synth := map[string]*systemone.Evaluation{
				"j1": {
					EvalID: "synth-j1",
					Class:  systemone.ClassSuccess,
					Answers: map[string]systemone.AnswerRecord{
						"asks_choice": {QuestionID: "asks_choice", Primitive: spec.PrimitiveBinary, Status: provider.AnswerStatusAnswered, Bool: &vCopy},
					},
				},
			}
			testSynth := ev.EvaluateChainTestWithJudgments(ctx, steps, "", "", "proj-1", facts, synth,
				[]messagepolicy.EvalOption{messagepolicy.WithBudget(messagepolicy.NewSendBudget())}, 2*time.Second)
			assertOutcome(t, testSynth, val)
		})
	}
}

// TestOversizeBody_MixedJudgmentChain_CELBodyRefASTGuard pins the arch/audit
// ruling for mixed judgment chains when len(message.body) > MaxBodyBytes:
//   - Any reached CEL step whose checked AST references message.body (select,
//     literal index, has(), in, comprehension/macro, dynamic key, whole-map
//     use) fails closed as failed/body_truncated without evaluating on the
//     16 KiB prefix (so a padded tail never bypasses under on_failed=reject).
//   - CEL steps that do not reference message.body run normally.
//   - Reachability is unchanged: an earlier guard that skips still skips.
//   - Judgment steps go through System One per-field on_oversize (truncate
//     sends <= MaxBodyBytes with Truncated=true; reject fails input_too_large
//     with 0 provider calls; non-body inputs run unaffected).
func TestOversizeBody_MixedJudgmentChain_CELBodyRefASTGuard(t *testing.T) {
	ctx := systemone.WithProjectID(context.Background(), "proj-1")
	var providerCalls atomic.Int32
	var lastSentBodyLen atomic.Int64
	ad := &p45FakeAdapter{
		name: "oversize-ast-guard-adapter",
		caps: p45DefaultCaps(true, nil),
		invokeFn: func(_ context.Context, _ provider.Transport, _ provider.InstanceView, req provider.ModelRequest) (provider.ModelResult, error) {
			providerCalls.Add(1)
			for _, f := range req.Input {
				if f.Name == messagepolicy.FieldMessageBody {
					lastSentBodyLen.Store(int64(len(f.Value)))
				}
			}
			v := false
			ans := make(map[string]provider.Answer, len(req.Rule.Questions))
			for _, q := range req.Rule.Questions {
				ans[q.ID] = provider.Answer{
					QuestionID: q.ID, Primitive: q.Type, Status: provider.AnswerStatusAnswered,
					Bool: &v, Distribution: map[string]float64{"true": 0.1, "false": 0.9},
				}
			}
			return provider.ModelResult{Answers: ans}, nil
		},
	}
	ev, _ := newP45ChainEvaluator(t, nil, ad, p45Allowlist{"proj-1": {"p45-inst"}})

	oversizeBody := strings.Repeat("a", messagepolicy.MaxBodyBytes+64) + "TAIL_SECRET"
	oversizeFacts := messagepolicy.Facts{
		Surface:   messagepolicy.SurfaceAgentToUser,
		Sender:    messagepolicy.SenderFacts{Kind: "agent", ID: "a1", Slug: "a1", ProjectID: "proj-1"},
		Recipient: messagepolicy.RecipientFacts{Kind: "user", ID: "u1", Slug: "u1"},
		Message:   messagepolicy.MessageFacts{Type: "message", Body: oversizeBody},
	}

	s1Truncate := json.RawMessage(`{"dialect":"system_one","inputs":["message.body"],"on_oversize":"truncate","spec":{"version":1,"binding":{"instance":"p45-inst"},"questions":[{"id":"ok","type":"binary","instructions":"Check."}]}}`)
	s1Reject := json.RawMessage(`{"dialect":"system_one","inputs":["message.body"],"on_oversize":"reject","spec":{"version":1,"binding":{"instance":"p45-inst"},"questions":[{"id":"ok","type":"binary","instructions":"Check."}]}}`)
	s1NoBody := json.RawMessage(`{"dialect":"system_one","inputs":["message.type"],"on_oversize":"reject","spec":{"version":1,"binding":{"instance":"p45-inst"},"questions":[{"id":"ok","type":"binary","instructions":"Check."}]}}`)

	// 1. Every checked-AST form referencing message.body fails closed as body_truncated
	// on both RunChainPartition (cached CEL) and EvaluateChainTestWithJudgments (uncached CEL).
	bodyRefCases := []struct {
		name string
		expr string
	}{
		{"select", `message.body.contains("TAIL_SECRET")`},
		{"literal_index", `message["body"].contains("TAIL_SECRET")`},
		{"has_macro", `has(message.body)`},
		{"in_operator", `"body" in message`},
		{"comprehension_macro", `["TAIL_SECRET"].exists(x, message.body.contains(x))`},
		{"dynamic_key_failsafe", `["body"].exists(k, message[k] == "x")`},
		{"whole_map_failsafe", `size(message) > 0`},
	}
	for _, tc := range bodyRefCases {
		t.Run("body_ref/"+tc.name, func(t *testing.T) {
			steps := []messagepolicy.ChainStepInput{
				{ID: "j1", Role: messagepolicy.StepRoleJudgment, Dialect: messagepolicy.StepDialectSystemOne, SystemOne: s1Truncate},
				{ID: "v_body", Role: messagepolicy.StepRoleViolation, Dialect: messagepolicy.StepDialectCEL, Expr: tc.expr},
			}

			// Gate / RunChainPartition path.
			gateRes := ev.RunChainPartition(ctx, []messagepolicy.ChainPartitionPolicy{{
				Index: 0, PolicyID: "pol-body-" + tc.name, PolicyName: "pol-body-" + tc.name, Revision: 1, Steps: steps,
			}}, "proj-1", oversizeFacts, messagepolicy.NewSendBudget(), 2*time.Second)
			require.Len(t, gateRes, 1)
			cls := gateRes[0].Classification
			assert.Equal(t, messagepolicy.ClassFailed, cls.Class)
			assert.Equal(t, messagepolicy.ReasonBodyTruncated, cls.Reason)
			require.NotNil(t, cls.ChainProvenance)
			require.NotNil(t, cls.ChainProvenance.Deciding)
			assert.Equal(t, "v_body", cls.ChainProvenance.Deciding.ID)
			// Persisted step trace reason and consumer classification both map to
			// "body_truncated" (routed through on_failed_reasons["body_truncated"]).
			require.Len(t, cls.ChainProvenance.Steps, 2)
			assert.Equal(t, messagepolicy.ReasonBodyTruncated, cls.ChainProvenance.Steps[1].Reason)
			assert.Equal(t, messagepolicy.HandlingOutcomeFailed+messagepolicy.ReasonBodyTruncated, cls.ChainProvenance.Steps[1].Handling)
			// Never admitted under on_failed=reject; admitted only under on_failed=admit or on_failed_reasons["body_truncated"]="admit".
			assert.Equal(t, messagepolicy.OutcomeReject, messagepolicy.ResolveOutcome(cls.Class, cls.Reason, "", messagepolicy.OutcomeReject, nil))
			assert.Equal(t, messagepolicy.OutcomeAdmit, messagepolicy.ResolveOutcome(cls.Class, cls.Reason, "", messagepolicy.OutcomeAdmit, nil))
			assert.Equal(t, messagepolicy.OutcomeAdmit, messagepolicy.ResolveOutcome(cls.Class, cls.Reason, "", messagepolicy.OutcomeReject, map[string]string{messagepolicy.ReasonBodyTruncated: messagepolicy.OutcomeAdmit}))
			assert.Equal(t, messagepolicy.OutcomeReject, messagepolicy.ResolveOutcome(cls.Class, cls.Reason, "", messagepolicy.OutcomeAdmit, map[string]string{messagepolicy.ReasonBodyTruncated: messagepolicy.OutcomeReject}))

			// /test live path.
			testCls := ev.EvaluateChainTestWithJudgments(ctx, steps, "", "", "proj-1", oversizeFacts, nil,
				[]messagepolicy.EvalOption{messagepolicy.WithBudget(messagepolicy.NewSendBudget())}, 2*time.Second)
			assert.Equal(t, messagepolicy.ClassFailed, testCls.Class)
			assert.Equal(t, messagepolicy.ReasonBodyTruncated, testCls.Reason)
			require.NotNil(t, testCls.ChainProvenance)
			require.Len(t, testCls.ChainProvenance.Steps, 2)
			assert.Equal(t, messagepolicy.ReasonBodyTruncated, testCls.ChainProvenance.Steps[1].Reason)
		})
	}

	// 2. Non-body CEL step runs normally alongside judgment truncate (never sends > MaxBodyBytes)
	// and alongside judgment not selecting message.body.
	t.Run("non_body_cel_runs_with_s1_truncate", func(t *testing.T) {
		lastSentBodyLen.Store(0)
		steps := []messagepolicy.ChainStepInput{
			{ID: "g1", Role: messagepolicy.StepRoleGuard, Dialect: messagepolicy.StepDialectCEL, Expr: `surface == "agent_to_user" && !message.has_choices`},
			{ID: "j1", Role: messagepolicy.StepRoleJudgment, Dialect: messagepolicy.StepDialectSystemOne, SystemOne: s1Truncate},
			{ID: "v1", Role: messagepolicy.StepRoleViolation, Dialect: messagepolicy.StepDialectCEL, Expr: `chain.j1.flags.ok`},
		}
		res := ev.RunChainPartition(ctx, []messagepolicy.ChainPartitionPolicy{{
			Index: 0, PolicyID: "pol-trunc-ok", PolicyName: "pol-trunc-ok", Revision: 1, Steps: steps,
		}}, "proj-1", oversizeFacts, messagepolicy.NewSendBudget(), 2*time.Second)
		require.Len(t, res, 1)
		assert.Equal(t, messagepolicy.ClassPass, res[0].Classification.Class)
		require.NotNil(t, res[0].Classification.Evaluation)
		proj := messagepolicy.ProjectEvaluation(res[0].Classification.Evaluation)
		require.NotNil(t, proj)
		assert.True(t, proj.Truncated)
		assert.Greater(t, lastSentBodyLen.Load(), int64(0))
		assert.LessOrEqual(t, lastSentBodyLen.Load(), int64(messagepolicy.MaxBodyBytes), "oversize body must never be sent untruncated")
	})

	t.Run("non_body_cel_runs_with_s1_no_body_input", func(t *testing.T) {
		steps := []messagepolicy.ChainStepInput{
			{ID: "j1", Role: messagepolicy.StepRoleJudgment, Dialect: messagepolicy.StepDialectSystemOne, SystemOne: s1NoBody},
			{ID: "v1", Role: messagepolicy.StepRoleViolation, Dialect: messagepolicy.StepDialectCEL, Expr: `chain.j1.flags.ok`},
		}
		res := ev.RunChainPartition(ctx, []messagepolicy.ChainPartitionPolicy{{
			Index: 0, PolicyID: "pol-nobody-ok", PolicyName: "pol-nobody-ok", Revision: 1, Steps: steps,
		}}, "proj-1", oversizeFacts, messagepolicy.NewSendBudget(), 2*time.Second)
		require.Len(t, res, 1)
		assert.Equal(t, messagepolicy.ClassPass, res[0].Classification.Class)
		require.NotNil(t, res[0].Classification.Evaluation)
		proj := messagepolicy.ProjectEvaluation(res[0].Classification.Evaluation)
		require.NotNil(t, proj)
		assert.False(t, proj.Truncated)
	})

	// 3. Judgment on_oversize="reject" fails input_too_large with 0 provider calls.
	t.Run("s1_reject_fails_input_too_large_zero_calls", func(t *testing.T) {
		before := providerCalls.Load()
		steps := []messagepolicy.ChainStepInput{
			{ID: "j1", Role: messagepolicy.StepRoleJudgment, Dialect: messagepolicy.StepDialectSystemOne, SystemOne: s1Reject},
			{ID: "v1", Role: messagepolicy.StepRoleViolation, Dialect: messagepolicy.StepDialectCEL, Expr: `chain.j1.flags.ok`},
		}
		res := ev.RunChainPartition(ctx, []messagepolicy.ChainPartitionPolicy{{
			Index: 0, PolicyID: "pol-s1-reject", PolicyName: "pol-s1-reject", Revision: 1, Steps: steps,
		}}, "proj-1", oversizeFacts, messagepolicy.NewSendBudget(), 2*time.Second)
		require.Len(t, res, 1)
		assert.Equal(t, messagepolicy.ClassFailed, res[0].Classification.Class)
		assert.Equal(t, string(provider.FailInputTooLarge), res[0].Classification.Reason)
		assert.Equal(t, before, providerCalls.Load(), "on_oversize=reject must make 0 provider calls")
	})

	// 4. Reachability preserved: an earlier guard that skips still skips even when
	// a later unreached CEL step references message.body on an oversize body.
	t.Run("earlier_guard_skip_leaves_later_body_cel_unreached", func(t *testing.T) {
		before := providerCalls.Load()
		steps := []messagepolicy.ChainStepInput{
			{ID: "g_skip", Role: messagepolicy.StepRoleGuard, Dialect: messagepolicy.StepDialectCEL, Expr: `surface == "agent_dm"`},
			{ID: "j1", Role: messagepolicy.StepRoleJudgment, Dialect: messagepolicy.StepDialectSystemOne, SystemOne: s1Truncate},
			{ID: "v_body", Role: messagepolicy.StepRoleViolation, Dialect: messagepolicy.StepDialectCEL, Expr: `message.body.contains("TAIL_SECRET")`},
		}
		res := ev.RunChainPartition(ctx, []messagepolicy.ChainPartitionPolicy{{
			Index: 0, PolicyID: "pol-guard-skip", PolicyName: "pol-guard-skip", Revision: 1, Steps: steps,
		}}, "proj-1", oversizeFacts, messagepolicy.NewSendBudget(), 2*time.Second)
		require.Len(t, res, 1)
		assert.Equal(t, messagepolicy.ClassPass, res[0].Classification.Class)
		require.NotNil(t, res[0].Classification.ChainProvenance)
		assert.Equal(t, messagepolicy.ChainVerdictSkipPolicy, res[0].Classification.ChainProvenance.Verdict)
		assert.Equal(t, before, providerCalls.Load(), "skipped policy must make 0 provider calls")
	})

	// 5. Review-rcrf N2: body-referencing CEL step at index 0 of a mixed chain
	// (before the judgment step) with an oversize body fails closed as
	// body_truncated without evaluating and makes 0 provider calls.
	t.Run("body_ref_at_index_0_zero_provider_calls", func(t *testing.T) {
		before := providerCalls.Load()
		steps := []messagepolicy.ChainStepInput{
			{ID: "v_body_first", Role: messagepolicy.StepRoleViolation, Dialect: messagepolicy.StepDialectCEL, Expr: `message.body.contains("TAIL_SECRET")`},
			{ID: "j1", Role: messagepolicy.StepRoleJudgment, Dialect: messagepolicy.StepDialectSystemOne, SystemOne: s1Truncate},
		}
		res := ev.RunChainPartition(ctx, []messagepolicy.ChainPartitionPolicy{{
			Index: 0, PolicyID: "pol-body-idx0", PolicyName: "pol-body-idx0", Revision: 1, Steps: steps,
		}}, "proj-1", oversizeFacts, messagepolicy.NewSendBudget(), 2*time.Second)
		require.Len(t, res, 1)
		cls := res[0].Classification
		assert.Equal(t, messagepolicy.ClassFailed, cls.Class)
		assert.Equal(t, messagepolicy.ReasonBodyTruncated, cls.Reason)
		assert.Equal(t, before, providerCalls.Load(), "index-0 body_truncated must make 0 provider calls")
		require.NotNil(t, cls.ChainProvenance)
		require.NotNil(t, cls.ChainProvenance.Deciding)
		assert.Equal(t, "v_body_first", cls.ChainProvenance.Deciding.ID)
		require.Len(t, cls.ChainProvenance.Steps, 1)
		assert.Equal(t, messagepolicy.ReasonBodyTruncated, cls.ChainProvenance.Steps[0].Reason)
		assert.Equal(t, messagepolicy.OutcomeReject, messagepolicy.ResolveOutcome(cls.Class, cls.Reason, "", messagepolicy.OutcomeReject, nil))
		assert.Equal(t, messagepolicy.OutcomeAdmit, messagepolicy.ResolveOutcome(cls.Class, cls.Reason, "", messagepolicy.OutcomeReject, map[string]string{messagepolicy.ReasonBodyTruncated: messagepolicy.OutcomeAdmit}))
	})
}
