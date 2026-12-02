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

package systemone_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/ruleengine"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/provider"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/runtime"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type batchStubAdapter struct {
	name         string
	version      string
	caps         provider.Capabilities
	attestations []provider.BatchAttestation
	validateFn   func(provider.InstanceView, provider.RuleSpec) error
	invokeFn     func(ctx context.Context, t provider.Transport, inst provider.InstanceView, req provider.ModelRequest) (provider.ModelResult, error)
	mu           sync.Mutex
	calls        int
}

func (a *batchStubAdapter) Name() string    { return a.name }
func (a *batchStubAdapter) Version() string { return a.version }
func (a *batchStubAdapter) Capabilities(provider.InstanceView) (provider.Capabilities, error) {
	return a.caps, nil
}
func (a *batchStubAdapter) Validate(inst provider.InstanceView, rule provider.RuleSpec) error {
	if a.validateFn != nil {
		return a.validateFn(inst, rule)
	}
	return nil
}
func (a *batchStubAdapter) Invoke(ctx context.Context, t provider.Transport, inst provider.InstanceView, req provider.ModelRequest) (provider.ModelResult, error) {
	a.mu.Lock()
	a.calls++
	a.mu.Unlock()
	return a.invokeFn(ctx, t, inst, req)
}
func (a *batchStubAdapter) BatchAttestations() []provider.BatchAttestation { return a.attestations }
func (a *batchStubAdapter) callCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.calls
}

func newDialectBatchFixture(
	t *testing.T,
	maxInputTokens int,
	invokeFn func(ctx context.Context, t provider.Transport, inst provider.InstanceView, req provider.ModelRequest) (provider.ModelResult, error),
) (*ruleengine.Engine, *systemone.Dialect, *batchStubAdapter) {
	t.Helper()
	adapter := &batchStubAdapter{
		name:    "stub-attested",
		version: "0.1.0",
		caps: provider.Capabilities{
			Primitives: map[string]provider.PrimitiveLimits{
				spec.PrimitiveBinary: {Supported: true, DistributionCompleteness: spec.CompletenessComplete},
			},
			MaxQuestionsPerRequest: 64,
			MaxInputTokens:         maxInputTokens,
			Truncation:             provider.TruncationNever,
			ReturnsDistribution:    true,
			SideEffectFree:         true,
			AuthScheme:             provider.AuthBearer,
		},
		attestations: []provider.BatchAttestation{{
			Key: provider.BatchAttestationKey{
				Adapter:        "stub-attested",
				AdapterVersion: "0.1.0",
				Model:          "jev-1.14.0",
				Endpoint:       "https://api.example.test",
			},
			MaxQuestions:        16,
			ManifestSHA256:      "2782189eaf5c33bd9da39005308f35932e0c6eed509f28f7cf4ffd832f1adb96",
			ExpectedServedModel: "jev-1.14.0",
		}},
		invokeFn: invokeFn,
	}

	reg := provider.NewRegistry()
	reg.MustRegister(adapter)
	inst := runtime.Instance{
		ID:       "inst-1",
		Name:     "stub-primary",
		Adapter:  adapter.name,
		Model:    "jev-1.14.0",
		Endpoint: "https://api.example.test",
		Auth:     runtime.InstanceAuth{Kind: "api_key", SecretName: "stub-key"},
		Enabled:  true,
		Revision: 1,
	}
	rt := runtime.New(runtime.Config{
		Registry:         reg,
		Instances:        runtime.StaticInstances(inst),
		ProjectAllowlist: runtime.StaticProjectAllowlist(map[string][]string{"proj-1": {"stub-primary"}}),
		Credentials:      runtime.StaticCredential("sk-test"),
	})

	dial := systemone.NewDialect(systemone.DialectConfig{
		Runtime: rt,
		Enabled: func() bool { return true },
	})
	eng := ruleengine.NewEngine()
	require.NoError(t, eng.Register(dial))
	require.NoError(t, eng.AllowConsumerDialects("probe", ruleengine.GrantIO(systemone.DialectName)))
	eng.SetBatchingEnabled(func() bool { return true })
	return eng, dial, adapter
}

func makePendingSystemOneRunWithBody(
	t *testing.T,
	eng *ruleengine.Engine,
	ruleJSON string,
	ruleID string,
	body string,
	admittedKey string,
	dom ruleengine.ChainDomains,
) (*ruleengine.ChainRun, *ruleengine.PendingStep) {
	t.Helper()
	ctx := systemone.WithProjectID(context.Background(), "proj-1")
	c, err := eng.Compile(ctx, systemone.DialectName, ruleJSON, ruleengine.KindJudgment, ruleengine.EnvironmentRef{
		Consumer: "probe",
		Name:     "probe",
	})
	require.NoError(t, err)

	req := systemone.Request{
		ProjectID: "proj-1",
		RuleID:    ruleID,
		Revision:  1,
		Input: systemone.Input{
			Fields: []provider.InputField{
				{Name: spec.ProbeFieldText, Kind: spec.FieldKindText, Value: body, Trust: spec.TrustUntrusted},
			},
		},
	}
	run, err := eng.NewChainRun(dom, ruleengine.Chain{
		Elements: []ruleengine.ChainElement{{
			Index:    0,
			Dialect:  systemone.DialectName,
			Kind:     ruleengine.KindJudgment,
			Compiled: c,
		}},
	}, ruleengine.Input{
		Payload:          req,
		AdmittedInputKey: admittedKey,
	}, ruleengine.ChainLimits{}, nil, nil, nil)
	require.NoError(t, err)

	_, p, done, err := run.Next()
	require.NoError(t, err)
	require.False(t, done)
	require.NotNil(t, p)
	return run, p
}

func makePendingSystemOneRun(
	t *testing.T,
	eng *ruleengine.Engine,
	ruleJSON string,
	ruleID string,
	admittedKey string,
	dom ruleengine.ChainDomains,
) (*ruleengine.ChainRun, *ruleengine.PendingStep) {
	return makePendingSystemOneRunWithBody(t, eng, ruleJSON, ruleID, "hello world", admittedKey, dom)
}

// TestSystemOneDialect_EvaluateBatch_EndToEnd_UsageOnceOnLeader_N2 verifies
// end-to-end Engine.EvaluateBatch + System One BatchDialect, asserting C3/N2
// (usage recorded once on leader, nil on non-leaders), distinct EvalIDs, and
// valid ChainTrace encoding with provenance.batch.
func TestSystemOneDialect_EvaluateBatch_EndToEnd_UsageOnceOnLeader_N2(t *testing.T) {
	eng, dial, adapter := newDialectBatchFixture(t, 32768, func(_ context.Context, _ provider.Transport, _ provider.InstanceView, req provider.ModelRequest) (provider.ModelResult, error) {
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
			Usage:         provider.Usage{InputTokens: 250, OutputTokens: 25},
		}, nil
	})

	dom := ruleengine.ChainDomains{
		Inline: ruleengine.Domain{Ctx: context.Background()},
		IO:     ruleengine.Domain{Ctx: context.Background(), Budget: ruleengine.Budget{MaxEvalTime: 2 * time.Second}},
	}
	runs := make([]*ruleengine.ChainRun, 3)
	pending := make([]*ruleengine.PendingStep, 3)
	for i := 0; i < 3; i++ {
		ruleJSON := fmt.Sprintf(`{"version":1,"questions":[{"id":"x","type":"binary","instructions":"P%d q1 probe.text?"},{"id":"y","type":"binary","instructions":"P%d q2 probe.text?"}]}`, i, i)
		runs[i], pending[i] = makePendingSystemOneRun(t, eng, ruleJSON, fmt.Sprintf("rule-%d", i), "in-hash-1", dom)
	}

	rep, err := eng.EvaluateBatch(pending)
	require.NoError(t, err)
	require.Len(t, rep.Batches, 1)
	assert.Equal(t, 3, rep.Batches[0].Size)
	assert.Equal(t, 6, rep.Batches[0].Questions)
	assert.Equal(t, 1, adapter.callCount(), "3 compatible specs must execute in 1 provider call")

	capsMap := map[string]ruleengine.Capabilities{systemone.DialectName: dial.Declares()}
	evalIDs := map[string]struct{}{}
	for i, r := range runs {
		_, err := r.Resume()
		require.NoError(t, err)
		res, tr := r.Result()
		require.Equal(t, ruleengine.StepClassPass, res.Steps[0].Class)
		ev := res.Steps[0].Judgment.Detail.(*systemone.Evaluation)
		evalIDs[ev.EvalID] = struct{}{}
		assert.Equal(t, fmt.Sprintf("rule-%d", i), ev.Rule.RuleID)
		if i == 0 {
			require.NotNil(t, ev.Usage)
			assert.Equal(t, 250, ev.Usage.InputTokens)
			assert.Equal(t, 25, ev.Usage.OutputTokens)
		} else {
			assert.Nil(t, ev.Usage, "N2/C3: non-leader %d must have nil Usage", i)
		}
		_, encErr := ruleengine.EncodeChainTrace(tr, capsMap, 0)
		require.NoError(t, encErr)
	}
	assert.Len(t, evalIDs, 3)
}

// TestSystemOneDialect_EvaluateBatch_PreflightTooLargeSplits_I1 verifies C2 / audit I-1:
// when a 4-item union exceeds MaxInputTokens pre-flight, System One returns
// ruleengine.ErrBatchTooLarge with 0 provider calls, and the engine splits it
// cleanly into 2+2 batches with distinct BatchIDs.
func TestSystemOneDialect_EvaluateBatch_PreflightTooLargeSplits_I1(t *testing.T) {
	// probe.text declared ceiling is 16384 bytes (= 1024 tokens * 16 B/tok).
	// MaxInputTokens=1040 (= 16640 bytes) passes authoring compile, fits a 2-item
	// union (~16000 + 2*220 = 16440 <= 16640), and rejects a 4-item union
	// (~16000 + 4*220 = 16880 > 16640) pre-flight with ErrBatchTooLarge.
	eng, _, adapter := newDialectBatchFixture(t, 1040, func(_ context.Context, _ provider.Transport, _ provider.InstanceView, req provider.ModelRequest) (provider.ModelResult, error) {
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
			Usage:         provider.Usage{InputTokens: 100, OutputTokens: 10},
		}, nil
	})

	dom := ruleengine.ChainDomains{
		Inline: ruleengine.Domain{Ctx: context.Background()},
		IO:     ruleengine.Domain{Ctx: context.Background(), Budget: ruleengine.Budget{MaxEvalTime: 2 * time.Second}},
	}
	body := strings.Repeat("x", 16000)
	longInst := "Check probe.text carefully: " + strings.Repeat("criterion ", 19)
	runs := make([]*ruleengine.ChainRun, 4)
	pending := make([]*ruleengine.PendingStep, 4)
	for i := 0; i < 4; i++ {
		ruleJSON := fmt.Sprintf(`{"version":1,"questions":[{"id":"q","type":"binary","instructions":"%s"}]}`, longInst)
		runs[i], pending[i] = makePendingSystemOneRunWithBody(t, eng, ruleJSON, fmt.Sprintf("split-%d", i), body, "in-split", dom)
	}

	rep, err := eng.EvaluateBatch(pending)
	require.NoError(t, err)
	require.Len(t, rep.Batches, 2, "4-item batch must split pre-flight into two 2-item batches")
	assert.NotEqual(t, rep.Batches[0].ID, rep.Batches[1].ID)
	assert.Equal(t, 2, adapter.callCount(), "0 calls for rejected 4-item chunk + 2 calls for split halves")

	for i, r := range runs {
		_, err := r.Resume()
		require.NoError(t, err)
		res, _ := r.Result()
		assert.Equal(t, ruleengine.StepClassPass, res.Steps[0].Class, "member %d must pass", i)
	}
}

// TestSystemOneDialect_EvaluateBatch_ThreeItemProviderFailure_Addendum4d verifies
// end-to-end Part I (B)(ii) + §9 addendum 4d: a 3-item provider failure yields
// 3 distinct EvalIDs and RuleIDs with the exact singleton reason ("unavailable"),
// NOT malformed_response.
func TestSystemOneDialect_EvaluateBatch_ThreeItemProviderFailure_Addendum4d(t *testing.T) {
	eng, _, adapter := newDialectBatchFixture(t, 32768, func(_ context.Context, _ provider.Transport, _ provider.InstanceView, _ provider.ModelRequest) (provider.ModelResult, error) {
		return provider.ModelResult{HTTPStatus: 503}, provider.NewProviderError(provider.FailUnavailable, true, 0, 503, "provider unavailable")
	})

	dom := ruleengine.ChainDomains{
		Inline: ruleengine.Domain{Ctx: context.Background()},
		IO:     ruleengine.Domain{Ctx: context.Background(), Budget: ruleengine.Budget{MaxEvalTime: 2 * time.Second}},
	}
	runs := make([]*ruleengine.ChainRun, 3)
	pending := make([]*ruleengine.PendingStep, 3)
	for i := 0; i < 3; i++ {
		ruleJSON := fmt.Sprintf(`{"version":1,"questions":[{"id":"q","type":"binary","instructions":"P%d probe.text?"}]}`, i)
		runs[i], pending[i] = makePendingSystemOneRun(t, eng, ruleJSON, fmt.Sprintf("fail-%d", i), "in-fail", dom)
	}

	rep, err := eng.EvaluateBatch(pending)
	require.NoError(t, err)
	require.Len(t, rep.Batches, 1)
	assert.Equal(t, 1, adapter.callCount())

	evalIDs := map[string]struct{}{}
	for i, r := range runs {
		_, err := r.Resume()
		require.NoError(t, err)
		res, tr := r.Result()
		st := res.Steps[0]
		assert.Equal(t, ruleengine.StepClassFailed, st.Class)
		assert.Equal(t, string(provider.FailUnavailable), st.Reason, "must preserve singleton reason, never malformed_response")
		ev, ok := systemone.EvaluationFrom(st.Err)
		require.True(t, ok)
		evalIDs[ev.EvalID] = struct{}{}
		assert.Equal(t, fmt.Sprintf("fail-%d", i), ev.Rule.RuleID)
		_, hasBatch := tr.Elements[0].Provenance[ruleengine.ProvenanceKeyBatch].(ruleengine.BatchSummary)
		assert.True(t, hasBatch)
	}
	assert.Len(t, evalIDs, 3)
}

// TestSystemOneDialect_EvaluateBatch_PooledAndInvalidMember_R1_M2 verifies
// Review R1 and Audit M-2 through the full Engine.EvaluateBatch path:
//   - [plain, pooled] AND [pooled, plain] yield singleton-identical outcomes
//     (plain = StepClassPass, pooled = StepClassFailed / no_eligible_instance).
//   - A non-leader spec rejected by adapter.Validate makes 0 union calls and
//     gets no_eligible_instance as a singleton while plain passes.
func TestSystemOneDialect_EvaluateBatch_PooledAndInvalidMember_R1_M2(t *testing.T) {
	okInvoke := func(_ context.Context, _ provider.Transport, _ provider.InstanceView, req provider.ModelRequest) (provider.ModelResult, error) {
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
			Usage:         provider.Usage{InputTokens: 100, OutputTokens: 10},
		}, nil
	}

	plainRule := `{"version":1,"questions":[{"id":"ok","type":"binary","instructions":"Plain probe.text?"}]}`
	pooledRule := `{"version":1,"binding":{"pool":"fast-pool"},"questions":[{"id":"pooled_q","type":"binary","instructions":"Pooled probe.text?"}]}`

	for _, order := range []struct {
		name  string
		rules [2]string
		plain int
		pool  int
	}{
		{name: "plain_then_pooled", rules: [2]string{plainRule, pooledRule}, plain: 0, pool: 1},
		{name: "pooled_then_plain", rules: [2]string{pooledRule, plainRule}, plain: 1, pool: 0},
	} {
		t.Run(order.name, func(t *testing.T) {
			var unionCalls int
			adapter := &batchStubAdapter{
				name:    "stub-attested",
				version: "0.1.0",
				caps: provider.Capabilities{
					Primitives: map[string]provider.PrimitiveLimits{
						spec.PrimitiveBinary: {Supported: true, DistributionCompleteness: spec.CompletenessComplete},
					},
					MaxQuestionsPerRequest: 64,
					MaxInputTokens:         32768,
					Truncation:             provider.TruncationNever,
					ReturnsDistribution:    true,
					SideEffectFree:         true,
					AuthScheme:             provider.AuthBearer,
				},
				attestations: []provider.BatchAttestation{{
					Key: provider.BatchAttestationKey{
						Adapter:        "stub-attested",
						AdapterVersion: "0.1.0",
						Model:          "jev-1.14.0",
						Endpoint:       "https://api.example.test",
					},
					MaxQuestions:        16,
					ManifestSHA256:      "2782189eaf5c33bd9da39005308f35932e0c6eed509f28f7cf4ffd832f1adb96",
					ExpectedServedModel: "jev-1.14.0",
				}},
				invokeFn: func(ctx context.Context, tr provider.Transport, inst provider.InstanceView, req provider.ModelRequest) (provider.ModelResult, error) {
					if len(req.Rule.Questions) > 1 {
						unionCalls++
					}
					return okInvoke(ctx, tr, inst, req)
				},
			}
			reg := provider.NewRegistry()
			reg.MustRegister(adapter)
			inst := runtime.Instance{
				ID: "inst-1", Name: "stub-primary", Adapter: adapter.name, Model: "jev-1.14.0",
				Endpoint: "https://api.example.test", Auth: runtime.InstanceAuth{Kind: "api_key", SecretName: "stub-key"},
				Enabled: true, Revision: 1,
			}
			liveRT := runtime.New(runtime.Config{
				Registry:         reg,
				Instances:        runtime.StaticInstances(inst),
				ProjectAllowlist: runtime.StaticProjectAllowlist(map[string][]string{"proj-1": {"stub-primary"}}),
				Credentials:      runtime.StaticCredential("sk-test"),
			})

			// Defer attaching Runtime until after Compile so the pooled spec
			// compiles (as in stored/offline-compiled rules) and reaches
			// ResolveBatchConfig + EvaluateBatch at evaluation time.
			var activeRT *runtime.Runtime
			dial := systemone.NewDialect(systemone.DialectConfig{
				RuntimeFunc: func() *runtime.Runtime { return activeRT },
				Enabled:     func() bool { return true },
			})
			eng := ruleengine.NewEngine()
			require.NoError(t, eng.Register(dial))
			require.NoError(t, eng.AllowConsumerDialects("probe", ruleengine.GrantIO(systemone.DialectName)))
			eng.SetBatchingEnabled(func() bool { return true })

			dom := ruleengine.ChainDomains{
				Inline: ruleengine.Domain{Ctx: context.Background()},
				IO:     ruleengine.Domain{Ctx: context.Background(), Budget: ruleengine.Budget{MaxEvalTime: 2 * time.Second}},
			}

			r0, p0 := makePendingSystemOneRun(t, eng, order.rules[0], "r0", "in-pool", dom)
			r1, p1 := makePendingSystemOneRun(t, eng, order.rules[1], "r1", "in-pool", dom)
			runs := []*ruleengine.ChainRun{r0, r1}

			activeRT = liveRT

			rep, err := eng.EvaluateBatch([]*ruleengine.PendingStep{p0, p1})
			require.NoError(t, err)
			assert.Empty(t, rep.Batches, "pooled spec must not be batched with plain spec")
			assert.Equal(t, 0, unionCalls, "pooled spec must never enter a union provider call")
			assert.Equal(t, 1, adapter.callCount(), "only plain spec should invoke provider")

			for _, r := range runs {
				_, err := r.Resume()
				require.NoError(t, err)
			}
			plainRes, _ := runs[order.plain].Result()
			assert.Equal(t, ruleengine.StepClassPass, plainRes.Steps[0].Class)

			poolRes, _ := runs[order.pool].Result()
			assert.Equal(t, ruleengine.StepClassFailed, poolRes.Steps[0].Class)
			assert.Equal(t, string(provider.FailNoEligibleInstance), poolRes.Steps[0].Reason)
		})
	}

	t.Run("non_leader_invalid_spec_zero_union_calls_and_no_eligible_instance", func(t *testing.T) {
		var unionCalls int
		eng, _, adapter := newDialectBatchFixture(t, 32768, func(ctx context.Context, tr provider.Transport, inst provider.InstanceView, req provider.ModelRequest) (provider.ModelResult, error) {
			if len(req.Rule.Questions) > 1 {
				unionCalls++
			}
			return okInvoke(ctx, tr, inst, req)
		})
		dom := ruleengine.ChainDomains{
			Inline: ruleengine.Domain{Ctx: context.Background()},
			IO:     ruleengine.Domain{Ctx: context.Background(), Budget: ruleengine.Budget{MaxEvalTime: 2 * time.Second}},
		}

		// Compile both specs while adapter accepts them; then adapter.Validate rejects bad_q.
		invalidRule := `{"version":1,"questions":[{"id":"bad_q","type":"binary","instructions":"Invalid probe.text?"}]}`
		rPlain, pPlain := makePendingSystemOneRun(t, eng, plainRule, "plain", "in-inv", dom)
		rBad, pBad := makePendingSystemOneRun(t, eng, invalidRule, "bad", "in-inv", dom)

		adapter.validateFn = func(_ provider.InstanceView, rule provider.RuleSpec) error {
			for _, q := range rule.Questions {
				if q.ID == "bad_q" {
					return errors.New("adapter rejects bad_q")
				}
			}
			return nil
		}

		rep, err := eng.EvaluateBatch([]*ruleengine.PendingStep{pPlain, pBad})
		require.NoError(t, err)
		assert.Empty(t, rep.Batches, "invalid non-leader must not be batched with plain spec")
		assert.Equal(t, 0, unionCalls, "invalid non-leader must make 0 union provider calls")
		assert.Equal(t, 1, adapter.callCount(), "only plain spec should invoke provider")

		_, err = rPlain.Resume()
		require.NoError(t, err)
		plainRes, _ := rPlain.Result()
		assert.Equal(t, ruleengine.StepClassPass, plainRes.Steps[0].Class)

		_, err = rBad.Resume()
		require.NoError(t, err)
		badRes, _ := rBad.Result()
		assert.Equal(t, ruleengine.StepClassFailed, badRes.Steps[0].Class)
		assert.Equal(t, string(provider.FailNoEligibleInstance), badRes.Steps[0].Reason)
	})
}

type slowPlanInstanceSource struct {
	inner     runtime.InstanceSource
	delay     time.Duration
	planCalls atomic.Int32
}

func (s *slowPlanInstanceSource) GetInstance(ctx context.Context, name string) (runtime.Instance, bool, error) {
	if dl, ok := ctx.Deadline(); ok && time.Until(dl) <= 150*time.Millisecond {
		s.planCalls.Add(1)
		select {
		case <-time.After(s.delay):
		case <-ctx.Done():
			return runtime.Instance{}, false, ctx.Err()
		}
	}
	return s.inner.GetInstance(ctx, name)
}

func (s *slowPlanInstanceSource) ListInstances(ctx context.Context) ([]runtime.Instance, error) {
	if dl, ok := ctx.Deadline(); ok && time.Until(dl) <= 150*time.Millisecond {
		s.planCalls.Add(1)
		select {
		case <-time.After(s.delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return s.inner.ListInstances(ctx)
}

// TestSystemOneDialect_EvaluateBatch_SlowStoreCumulativePlanBudget_L1 pins
// Audit L-1: with a slow/wedged instance store (200ms per planning lookup) and
// N=8 distinct specs, cumulative batch planning stops once the per-round cap
// (250ms) is reached, remaining steps skip planning I/O and execute singleton.
func TestSystemOneDialect_EvaluateBatch_SlowStoreCumulativePlanBudget_L1(t *testing.T) {
	adapter := &batchStubAdapter{
		name:    "stub-attested",
		version: "0.1.0",
		caps: provider.Capabilities{
			Primitives: map[string]provider.PrimitiveLimits{
				spec.PrimitiveBinary: {Supported: true, DistributionCompleteness: spec.CompletenessComplete},
			},
			MaxQuestionsPerRequest: 64,
			MaxInputTokens:         32768,
			Truncation:             provider.TruncationNever,
			ReturnsDistribution:    true,
			SideEffectFree:         true,
			AuthScheme:             provider.AuthBearer,
		},
		attestations: []provider.BatchAttestation{{
			Key: provider.BatchAttestationKey{
				Adapter:        "stub-attested",
				AdapterVersion: "0.1.0",
				Model:          "jev-1.14.0",
				Endpoint:       "https://api.example.test",
			},
			MaxQuestions:        16,
			ManifestSHA256:      "2782189eaf5c33bd9da39005308f35932e0c6eed509f28f7cf4ffd832f1adb96",
			ExpectedServedModel: "jev-1.14.0",
		}},
		invokeFn: func(_ context.Context, _ provider.Transport, _ provider.InstanceView, req provider.ModelRequest) (provider.ModelResult, error) {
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
			}, nil
		},
	}

	reg := provider.NewRegistry()
	reg.MustRegister(adapter)
	inst := runtime.Instance{
		ID: "inst-1", Name: "stub-primary", Adapter: adapter.name, Model: "jev-1.14.0",
		Endpoint: "https://api.example.test", Auth: runtime.InstanceAuth{Kind: "api_key", SecretName: "stub-key"},
		Enabled: true, Revision: 1,
	}
	slowSrc := &slowPlanInstanceSource{
		inner: runtime.StaticInstances(inst),
		delay: 200 * time.Millisecond, // exceeds 100ms per-call timeout -> times out each planning lookup at ~100ms
	}
	rt := runtime.New(runtime.Config{
		Registry:         reg,
		Instances:        slowSrc,
		ProjectAllowlist: runtime.StaticProjectAllowlist(map[string][]string{"proj-1": {"stub-primary"}}),
		Credentials:      runtime.StaticCredential("sk-test"),
	})

	dial := systemone.NewDialect(systemone.DialectConfig{
		Runtime: rt,
		Enabled: func() bool { return true },
	})
	eng := ruleengine.NewEngine()
	require.NoError(t, eng.Register(dial))
	require.NoError(t, eng.AllowConsumerDialects("probe", ruleengine.GrantIO(systemone.DialectName)))
	eng.SetBatchingEnabled(func() bool { return true })

	dom := ruleengine.ChainDomains{
		Inline: ruleengine.Domain{Ctx: context.Background()},
		IO:     ruleengine.Domain{Ctx: context.Background(), Budget: ruleengine.Budget{MaxEvalTime: 2 * time.Second}},
	}
	const n = 8
	runs := make([]*ruleengine.ChainRun, n)
	pending := make([]*ruleengine.PendingStep, n)
	for i := 0; i < n; i++ {
		ruleJSON := fmt.Sprintf(`{"version":1,"questions":[{"id":"q","type":"binary","instructions":"Slow plan %d probe.text?"}]}`, i)
		runs[i], pending[i] = makePendingSystemOneRun(t, eng, ruleJSON, fmt.Sprintf("slow-%d", i), "in-slow", dom)
	}

	start := time.Now()
	rep, err := eng.EvaluateBatch(pending)
	elapsed := time.Since(start)
	require.NoError(t, err)

	// Without cumulative cap, 8 specs * 100ms = 800ms (or 8 * 500ms = 4s before fix).
	// With cumulative 250ms cap, only ~3 planning lookups run and the rest short-circuit immediately.
	assert.Less(t, slowSrc.planCalls.Load(), int32(n), "Audit L-1: cumulative planning budget must cut off slow store lookups before all N specs")
	assert.Less(t, elapsed, 600*time.Millisecond, "Audit L-1: slow store planning must stay bounded")
	assert.Empty(t, rep.Batches, "steps whose planning timed out must fail safe to singleton")
	assert.Equal(t, n, adapter.callCount(), "all N steps must execute as singletons")

	for i, r := range runs {
		_, err := r.Resume()
		require.NoError(t, err)
		res, _ := r.Result()
		assert.Equal(t, ruleengine.StepClassPass, res.Steps[0].Class, "step %d must pass via singleton fallback", i)
	}
}
