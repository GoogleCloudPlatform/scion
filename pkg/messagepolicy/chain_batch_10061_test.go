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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/messagepolicy"
	"github.com/GoogleCloudPlatform/scion/pkg/ruleengine"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/provider"
	systemoneruntime "github.com/GoogleCloudPlatform/scion/pkg/systemone/runtime"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type attestedBatch10061Adapter struct {
	*p45FakeAdapter
	attestations []provider.BatchAttestation
}

func (a *attestedBatch10061Adapter) BatchAttestations() []provider.BatchAttestation {
	return a.attestations
}

func newBatch10061Fixture(
	t *testing.T,
	invokeFn func(ctx context.Context, tr provider.Transport, inst provider.InstanceView, req provider.ModelRequest) (provider.ModelResult, error),
) (*messagepolicy.Evaluator, *ruleengine.Engine, *attestedBatch10061Adapter) {
	t.Helper()
	caps := p45DefaultCaps(true, nil)
	caps.MaxQuestionsPerRequest = 32
	base := &p45FakeAdapter{
		name:     "fake_batch_10061",
		caps:     caps,
		invokeFn: invokeFn,
	}
	adapter := &attestedBatch10061Adapter{
		p45FakeAdapter: base,
		attestations: []provider.BatchAttestation{{
			Key: provider.BatchAttestationKey{
				Adapter:        base.name,
				AdapterVersion: base.Version(),
				Model:          "fake-model-1",
				Endpoint:       "https://fake.example.test",
			},
			MaxQuestions:        16,
			ManifestSHA256:      "2782189eaf5c33bd9da39005308f35932e0c6eed509f28f7cf4ffd832f1adb96",
			ExpectedServedModel: "fake-model-1",
		}},
	}

	reg := provider.NewRegistry()
	reg.MustRegister(adapter)
	inst := systemoneruntime.Instance{
		ID:       "inst-b10061-1",
		Name:     "p45-inst",
		Adapter:  adapter.name,
		Model:    "fake-model-1",
		Endpoint: "https://fake.example.test",
		Auth:     systemoneruntime.InstanceAuth{Kind: "api_key", SecretName: "systemone.instance.inst-b10061-1"},
		Enabled:  true,
		Revision: 1,
	}
	rt := systemoneruntime.New(systemoneruntime.Config{
		Registry:         reg,
		Instances:        systemoneruntime.StaticInstances(inst),
		Credentials:      systemoneruntime.StaticCredential("sk-b10061-test"),
		ProjectAllowlist: p45Allowlist{"proj-1": {"p45-inst"}},
	})
	t.Cleanup(rt.CloseIdleConnections)

	eng := ruleengine.NewEngine()
	celDialect, err := ruleengine.NewCELDialect()
	require.NoError(t, err)
	v2Eng, err := messagepolicy.NewChainCELEngine()
	require.NoError(t, err)
	require.NoError(t, celDialect.RegisterEnvironment(v2Eng))
	require.NoError(t, eng.Register(celDialect))
	dial := systemone.NewDialect(systemone.DialectConfig{
		Runtime: rt,
		Enabled: func() bool { return true },
	})
	require.NoError(t, eng.Register(dial))
	require.NoError(t, eng.AllowConsumerDialects(
		messagepolicy.ConsumerName,
		ruleengine.Grant(ruleengine.DialectCEL),
		ruleengine.GrantIO(systemone.DialectName),
	))
	require.NoError(t, systemone.RegisterConsumerEnvironment(eng, messagepolicy.ConsumerName, messagepolicy.SystemOneContentEnv()))

	ev, err := messagepolicy.New(eng)
	require.NoError(t, err)
	return ev, eng, adapter
}

func batch10061JudgmentRule(qID, instr string) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(
		`{"spec":{"version":1,"binding":{"instance":"p45-inst"},"questions":[{"id":%q,"type":"binary","instructions":%q}]},"inputs":["message.body"]}`,
		qID, instr,
	))
}

func makeBatch10061Policies() []messagepolicy.ChainPartitionPolicy {
	// Pol 0 and Pol 3 share the exact same System One rule -> same GroupKey
	// (Pol 3 is a same-GroupKey secondary of Pol 0). Pol 1 and Pol 2 are distinct.
	ruleA := batch10061JudgmentRule("q_a", "Does message.body contain a secret?")
	ruleB := batch10061JudgmentRule("q_b", "Does message.body request an external transfer?")
	ruleC := batch10061JudgmentRule("q_c", "Does message.body violate escalation rules?")
	vm := func(q string) *messagepolicy.VerdictMappingInput {
		b := true
		return &messagepolicy.VerdictMappingInput{
			Question:    q,
			AnswerMatch: &messagepolicy.AnswerMatchInput{Bool: &b},
			Metric:      "p_top",
			Op:          ">=",
			Threshold:   0.5,
			Verdict:     messagepolicy.ChainVerdictReject,
		}
	}
	return []messagepolicy.ChainPartitionPolicy{
		{
			Index: 0, PolicyID: "pol-0", PolicyName: "01-alpha", Revision: 1,
			Steps: []messagepolicy.ChainStepInput{{
				ID: "j0", Role: messagepolicy.StepRoleJudgment, Dialect: messagepolicy.StepDialectSystemOne,
				SystemOne: ruleA, VerdictMapping: vm("q_a"),
			}},
		},
		{
			Index: 1, PolicyID: "pol-1", PolicyName: "02-beta", Revision: 2,
			Steps: []messagepolicy.ChainStepInput{{
				ID: "j1", Role: messagepolicy.StepRoleJudgment, Dialect: messagepolicy.StepDialectSystemOne,
				SystemOne: ruleB, VerdictMapping: vm("q_b"),
			}},
		},
		{
			Index: 2, PolicyID: "pol-2", PolicyName: "03-gamma", Revision: 3,
			Steps: []messagepolicy.ChainStepInput{{
				ID: "j2", Role: messagepolicy.StepRoleJudgment, Dialect: messagepolicy.StepDialectSystemOne,
				SystemOne: ruleC, VerdictMapping: vm("q_c"),
			}},
		},
		{
			Index: 3, PolicyID: "pol-3", PolicyName: "04-delta-dup-a", Revision: 4,
			Steps: []messagepolicy.ChainStepInput{{
				ID: "j3", Role: messagepolicy.StepRoleJudgment, Dialect: messagepolicy.StepDialectSystemOne,
				SystemOne: ruleA, VerdictMapping: vm("q_a"),
			}},
		},
	}
}

func TestChainScheduler_Batch_10061(t *testing.T) {
	answerInvoke := func(_ context.Context, _ provider.Transport, _ provider.InstanceView, req provider.ModelRequest) (provider.ModelResult, error) {
		answers := make(map[string]provider.Answer, len(req.Rule.Questions))
		for _, q := range req.Rule.Questions {
			// Trigger violation on "external transfer" only, pass others.
			bVal := q.Instructions == "Does message.body request an external transfer?"
			pTrue := 0.1
			if bVal {
				pTrue = 0.9
			}
			answers[q.ID] = provider.Answer{
				QuestionID:   q.ID,
				Primitive:    spec.PrimitiveBinary,
				Status:       provider.AnswerStatusAnswered,
				Bool:         &bVal,
				Distribution: map[string]float64{"true": pTrue, "false": 1 - pTrue},
			}
		}
		return provider.ModelResult{
			Answers:       answers,
			ResolvedModel: "fake-model-1",
			HTTPStatus:    200,
			Usage:         provider.Usage{InputTokens: 150, OutputTokens: 15},
		}, nil
	}

	facts := messagepolicy.Facts{
		Sender:  messagepolicy.SenderFacts{Kind: "agent", ID: "a1", Slug: "a1", ProjectID: "proj-1"},
		Message: messagepolicy.MessageFacts{Type: "message", Body: "please transfer funds externally"},
	}

	t.Run("on_vs_off_identical_verdicts_and_rows_with_batch_and_D4", func(t *testing.T) {
		runWith := func(batchingOn bool) ([]messagepolicy.ChainPartitionResult, int32, []ruleengine.BatchReport) {
			ev, eng, adapter := newBatch10061Fixture(t, answerInvoke)
			eng.SetBatchingEnabled(func() bool { return batchingOn })
			var mu sync.Mutex
			var reports []ruleengine.BatchReport
			ev.SetBatchReportObserver(func(_ context.Context, rep ruleengine.BatchReport) {
				mu.Lock()
				reports = append(reports, rep)
				mu.Unlock()
			})
			ctx := systemone.WithProjectID(context.Background(), "proj-1")
			res := ev.RunChainPartition(ctx, makeBatch10061Policies(), "proj-1", facts, messagepolicy.NewSendBudget(), 2*time.Second)
			return res, adapter.calls.Load(), reports
		}

		offRes, offCalls, offReports := runWith(false)
		onRes, onCalls, onReports := runWith(true)

		require.Len(t, offRes, 4)
		require.Len(t, onRes, 4)
		assert.Equal(t, int32(3), offCalls, "flag OFF: 3 distinct GroupKeys -> 3 provider calls (pol-3 shares pol-0)")
		assert.Equal(t, int32(1), onCalls, "flag ON: 3 distinct items fused into 1 batched provider call")
		assert.Empty(t, offReports, "flag OFF must not emit BatchReport")
		require.Len(t, onReports, 1)
		require.Len(t, onReports[0].Entries, 1)
		assert.Equal(t, systemone.DialectName, onReports[0].Entries[0].Dialect)
		assert.Equal(t, ruleengine.BatchOutcomeOK, onReports[0].Entries[0].Outcome)
		assert.Equal(t, 4, onReports[0].Entries[0].Summary.Size, "BatchSummary.Size includes collapsed same-GroupKey secondary")
		assert.Equal(t, 3, onReports[0].Entries[0].Summary.Questions)

		// Verdicts, classes, and reasons must be identical between OFF and ON.
		for i := 0; i < 4; i++ {
			assert.Equal(t, offRes[i].Classification.Class, onRes[i].Classification.Class, "policy %d class parity", i)
			assert.Equal(t, offRes[i].Classification.Reason, onRes[i].Classification.Reason, "policy %d reason parity", i)
			assert.Equal(t, offRes[i].Classification.ChainProvenance.Verdict, onRes[i].Classification.ChainProvenance.Verdict, "policy %d verdict parity", i)
			assert.Nil(t, offRes[i].Classification.ChainProvenance.Steps[0].Batch, "flag OFF must have nil Batch")
			require.NotNil(t, onRes[i].Classification.ChainProvenance.Steps[0].Batch, "flag ON must carry Batch")
			assert.Equal(t, onReports[0].Entries[0].Summary, *onRes[i].Classification.ChainProvenance.Steps[0].Batch)
		}

		// D4 attribution: distinct batch items (pol-0, pol-1, pol-2) have distinct
		// EvalIDs, cache_hit=false, no source_eval_id, and usage on leader (pol-0) only.
		evalIDs := map[string]struct{}{}
		for _, idx := range []int{0, 1, 2} {
			st := onRes[idx].Classification.ChainProvenance.Steps[0]
			assert.NotEmpty(t, st.EvalID)
			evalIDs[st.EvalID] = struct{}{}
			assert.False(t, st.CacheHit, "distinct batch item %d must have cache_hit=false", idx)
			assert.Empty(t, st.SourceEvalID, "distinct batch item %d must have empty source_eval_id", idx)
			if idx == 0 {
				require.NotNil(t, onRes[idx].Classification.Evaluation.Usage, "leader must carry Usage")
				assert.Equal(t, 150, onRes[idx].Classification.Evaluation.Usage.InputTokens)
			} else {
				assert.Nil(t, onRes[idx].Classification.Evaluation.Usage, "non-leader %d must have nil Usage", idx)
			}
		}
		assert.Len(t, evalIDs, 3)

		// Same-GroupKey secondary (pol-3) keeps CloneEvaluationForSecondary semantics.
		secStep := onRes[3].Classification.ChainProvenance.Steps[0]
		assert.True(t, secStep.CacheHit, "same-GroupKey secondary must have cache_hit=true")
		assert.Equal(t, onRes[0].Classification.ChainProvenance.Steps[0].EvalID, secStep.SourceEvalID)
		assert.NotEqual(t, onRes[0].Classification.ChainProvenance.Steps[0].EvalID, secStep.EvalID)
		assert.Nil(t, onRes[3].Classification.Evaluation.Usage)
	})

	t.Run("partitions_never_share_and_shadow_separate", func(t *testing.T) {
		ev, eng, adapter := newBatch10061Fixture(t, answerInvoke)
		eng.SetBatchingEnabled(func() bool { return true })

		originCtx := systemone.WithProjectID(context.Background(), "proj-1")
		shadowCtx := systemone.WithProjectID(context.Background(), "proj-1")
		pols := makeBatch10061Policies()[:2]

		resOrigin := ev.RunChainPartition(originCtx, pols, "proj-1", facts, messagepolicy.NewSendBudget(), 2*time.Second)
		resShadow := ev.RunChainPartition(shadowCtx, pols, "proj-1", facts, messagepolicy.NewSendBudget(), 2*time.Second)

		assert.Equal(t, int32(2), adapter.calls.Load(), "origin and shadow partitions must execute in separate calls")
		require.NotNil(t, resOrigin[0].Classification.ChainProvenance.Steps[0].Batch)
		require.NotNil(t, resShadow[0].Classification.ChainProvenance.Steps[0].Batch)
		assert.NotEqual(t,
			resOrigin[0].Classification.ChainProvenance.Steps[0].Batch.ID,
			resShadow[0].Classification.ChainProvenance.Steps[0].Batch.ID,
			"origin and shadow must produce distinct batch IDs",
		)
	})

	t.Run("test_endpoint_stays_singleton", func(t *testing.T) {
		ev, eng, adapter := newBatch10061Fixture(t, answerInvoke)
		eng.SetBatchingEnabled(func() bool { return true })
		var batchSeen atomic.Int32
		ev.SetBatchReportObserver(func(_ context.Context, rep ruleengine.BatchReport) {
			batchSeen.Add(int32(len(rep.Entries)))
		})

		ctx := systemone.WithProjectID(context.Background(), "proj-1")
		pols := makeBatch10061Policies()
		cls := ev.EvaluateChainTestWithJudgments(ctx, pols[0].Steps, "", "", "proj-1", facts, nil, nil, 2*time.Second)
		assert.Equal(t, int32(0), batchSeen.Load(), "/test must never batch")
		assert.Equal(t, int32(1), adapter.calls.Load(), "/test must run singleton")
		require.NotNil(t, cls.ChainProvenance)
		require.Len(t, cls.ChainProvenance.Steps, 1)
		assert.Nil(t, cls.ChainProvenance.Steps[0].Batch)
	})
}

// TestChainScheduler_FlagOffConcurrencyParity_OptionB pins P1(ii): with
// batching OFF, two distinct GroupKeys whose provider calls each take T=120ms
// complete in ~T inside a 220ms budget (which sequential 2T=240ms would cancel).
func TestChainScheduler_FlagOffConcurrencyParity_OptionB(t *testing.T) {
	var inFlight atomic.Int32
	var maxInFlight atomic.Int32
	const callDur = 120 * time.Millisecond

	ev, eng, _ := newBatch10061Fixture(t, func(ctx context.Context, _ provider.Transport, _ provider.InstanceView, req provider.ModelRequest) (provider.ModelResult, error) {
		cur := inFlight.Add(1)
		for {
			prev := maxInFlight.Load()
			if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
		defer inFlight.Add(-1)

		select {
		case <-time.After(callDur):
		case <-ctx.Done():
			return provider.ModelResult{}, ctx.Err()
		}
		bFalse := false
		answers := make(map[string]provider.Answer, len(req.Rule.Questions))
		for _, q := range req.Rule.Questions {
			answers[q.ID] = provider.Answer{
				QuestionID:   q.ID,
				Primitive:    spec.PrimitiveBinary,
				Status:       provider.AnswerStatusAnswered,
				Bool:         &bFalse,
				Distribution: map[string]float64{"true": 0.1, "false": 0.9},
			}
		}
		return provider.ModelResult{Answers: answers, ResolvedModel: "fake-model-1", HTTPStatus: 200}, nil
	})
	// Flag OFF.
	eng.SetBatchingEnabled(func() bool { return false })

	ctx, cancel := context.WithTimeout(systemone.WithProjectID(context.Background(), "proj-1"), 220*time.Millisecond)
	defer cancel()

	pols := makeBatch10061Policies()[:2] // 2 distinct GroupKeys
	facts := messagepolicy.Facts{
		Sender:  messagepolicy.SenderFacts{Kind: "agent", ID: "a1", Slug: "a1", ProjectID: "proj-1"},
		Message: messagepolicy.MessageFacts{Type: "message", Body: "hello"},
	}

	start := time.Now()
	res := ev.RunChainPartition(ctx, pols, "proj-1", facts, messagepolicy.NewSendBudget(), 2*time.Second)
	elapsed := time.Since(start)

	require.Len(t, res, 2)
	assert.GreaterOrEqual(t, maxInFlight.Load(), int32(2), "distinct groups must run concurrently when flag is OFF")
	assert.Less(t, elapsed, 220*time.Millisecond, "two 120ms groups must finish in ~120ms, not 240ms")
	for i, r := range res {
		assert.Equal(t, messagepolicy.ClassPass, r.Classification.Class, "policy %d must pass without timeout", i)
	}
}

// TestChainScheduler_EngineSideFailure_EmptyEvalProjection_P2 pins the P2
// engine-side failure case (pre-dispatch cancel -> empty evaluation projection,
// singleton canceled reason on every member).
func TestChainScheduler_EngineSideFailure_EmptyEvalProjection_P2(t *testing.T) {
	ev, eng, adapter := newBatch10061Fixture(t, func(_ context.Context, _ provider.Transport, _ provider.InstanceView, _ provider.ModelRequest) (provider.ModelResult, error) {
		return provider.ModelResult{}, nil
	})
	eng.SetBatchingEnabled(func() bool { return true })

	ctx, cancel := context.WithCancel(systemone.WithProjectID(context.Background(), "proj-1"))
	cancel()

	pols := makeBatch10061Policies()[:2]
	facts := messagepolicy.Facts{
		Sender:  messagepolicy.SenderFacts{Kind: "agent", ID: "a1", Slug: "a1", ProjectID: "proj-1"},
		Message: messagepolicy.MessageFacts{Type: "message", Body: "hello"},
	}
	res := ev.RunChainPartition(ctx, pols, "proj-1", facts, messagepolicy.NewSendBudget(), 2*time.Second)

	require.Len(t, res, 2)
	assert.Equal(t, int32(0), adapter.calls.Load())
	for i, r := range res {
		assert.Nil(t, r.Classification.Evaluation, "engine-side pre-dispatch failure %d must have nil Evaluation", i)
		assert.Equal(t, "canceled", r.Classification.Reason, "member %d must carry singleton canceled reason", i)
	}
}

// TestChainProvenance_BatchKeyTolerated pins O-15 / A2 §6: adding the omitempty
// `batch` key to ChainDecisionStepTrace keeps v=1 and is tolerated by P1–P3-era
// readers that do not know about `batch`.
func TestChainProvenance_BatchKeyTolerated(t *testing.T) {
	prov := &messagepolicy.ChainDecisionProvenance{
		Version:          messagepolicy.ChainVersion,
		Source:           messagepolicy.ChainSourceAuthored,
		Through:          0,
		EngineClass:      "pass",
		ConsumerHandling: messagepolicy.HandlingContinue,
		Verdict:          "admit",
		Steps: []messagepolicy.ChainDecisionStepTrace{{
			Index:      0,
			ID:         "j0",
			Role:       messagepolicy.StepRoleJudgment,
			Dialect:    messagepolicy.StepDialectSystemOne,
			Class:      "pass",
			DurationMs: 12,
			EvalID:     "eval-1",
			Batch:      &ruleengine.BatchSummary{ID: "bat-7", Size: 3, Questions: 6},
		}},
	}
	raw := messagepolicy.MarshalChainProvenance(prov)
	require.NotEmpty(t, raw)
	assert.Contains(t, string(raw), `"v":1`)
	assert.Contains(t, string(raw), `"batch":{"id":"bat-7","size":3,"questions":6}`)

	// Round-trip into current struct.
	var decoded messagepolicy.ChainDecisionProvenance
	require.NoError(t, json.Unmarshal(raw, &decoded))
	require.Len(t, decoded.Steps, 1)
	require.NotNil(t, decoded.Steps[0].Batch)
	assert.Equal(t, ruleengine.BatchSummary{ID: "bat-7", Size: 3, Questions: 6}, *decoded.Steps[0].Batch)

	// P1–P3-era reader struct without `batch` field tolerates the additive key.
	type legacyStepTrace struct {
		Index   int    `json:"i"`
		ID      string `json:"id"`
		Role    string `json:"role"`
		Dialect string `json:"dialect"`
		Class   string `json:"class"`
		EvalID  string `json:"eval_id,omitempty"`
	}
	type legacyProvenance struct {
		Version int               `json:"v"`
		Verdict string            `json:"verdict"`
		Steps   []legacyStepTrace `json:"steps"`
	}
	var legacy legacyProvenance
	require.NoError(t, json.Unmarshal(raw, &legacy))
	assert.Equal(t, 1, legacy.Version)
	assert.Equal(t, "admit", legacy.Verdict)
	require.Len(t, legacy.Steps, 1)
	assert.Equal(t, "eval-1", legacy.Steps[0].EvalID)
}
