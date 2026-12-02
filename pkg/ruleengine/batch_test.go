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

package ruleengine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeBatchSpec struct {
	name          string
	compatKey     string
	questions     int
	questionLimit int
	verdictPass   bool
	uncertainErr  error
	failedErr     error
	evalID        string
}

type fakeBatchDetail struct {
	SpecName   string
	EvalID     string
	Usage      int
	CacheHit   bool
	AnsweredID []string
}

func copyFakeBatchDetail(v any) any {
	d, ok := v.(*fakeBatchDetail)
	if !ok || d == nil {
		return nil
	}
	cp := *d
	cp.AnsweredID = append([]string(nil), d.AnsweredID...)
	return &cp
}

type fakeBatchDialect struct {
	name          string
	caps          Capabilities
	mu            sync.Mutex
	singleCalls   int
	batchCalls    int
	providerCalls int // excludes pre-flight ErrBatchTooLarge rejections
	batchReqs     []BatchRequest
	evalSingleFn  func(ctx context.Context, c Compiled, input Input, budget Budget) (Decision, error)
	evalBatchFn   func(ctx context.Context, req BatchRequest, budget Budget) (BatchResult, error)
}

func newFakeBatchDialect(name string, maxQ int) *fakeBatchDialect {
	var batchCap *BatchCapability
	if maxQ >= 0 {
		batchCap = &BatchCapability{MaxQuestions: maxQ}
	}
	return &fakeBatchDialect{
		name: name,
		caps: Capabilities{
			PerformsIO:  true,
			MaxEvalTime: 5 * time.Second,
			ResultKinds: []Kind{KindJudgment, KindFilter},
			TraceReasons: []string{
				"provider_error",
				"unavailable",
				"capacity",
				"invalid_request",
				"content_blocked",
				"abstained",
			},
			TraceFields: []TraceField{
				{Name: "model", Kind: TraceFieldID, MaxLen: 64},
				{Name: "note", Kind: TraceFieldEnum, EnumValues: []string{"model_unreported"}},
			},
			CopyDetail: copyFakeBatchDetail,
			Batch:      batchCap,
		},
	}
}

func (d *fakeBatchDialect) Name() string           { return d.name }
func (d *fakeBatchDialect) Declares() Capabilities { return d.caps }

func (d *fakeBatchDialect) Compile(_ context.Context, rule string, kind Kind, env EnvironmentRef) (Compiled, error) {
	s := fakeBatchSpec{name: rule}
	return NewCompiledWithIdentity(env.Consumer, d.name, kind, "spec:"+s.name, &s), nil
}

func (d *fakeBatchDialect) BatchCompatKey(c Compiled) string {
	s, ok := c.Rep().(*fakeBatchSpec)
	if !ok || s == nil {
		return ""
	}
	return s.compatKey
}

func (d *fakeBatchDialect) Questions(c Compiled) int {
	s, ok := c.Rep().(*fakeBatchSpec)
	if !ok || s == nil {
		return 0
	}
	return s.questions
}

func (d *fakeBatchDialect) QuestionLimit(c Compiled) int {
	s, ok := c.Rep().(*fakeBatchSpec)
	if !ok || s == nil {
		return 0
	}
	return s.questionLimit
}

func (d *fakeBatchDialect) Evaluate(ctx context.Context, c Compiled, input Input, budget Budget) (Decision, error) {
	d.mu.Lock()
	d.singleCalls++
	d.providerCalls++
	fn := d.evalSingleFn
	d.mu.Unlock()
	if fn != nil {
		return fn(ctx, c, input, budget)
	}
	s := c.Rep().(*fakeBatchSpec)
	if s.uncertainErr != nil {
		return Decision{}, s.uncertainErr
	}
	if s.failedErr != nil {
		return Decision{}, s.failedErr
	}
	prov := NewTraceProvenance(map[string]any{"model": "fake-model-1"})
	return Decision{
		Kind: c.Kind(),
		Bool: s.verdictPass,
		Detail: &fakeBatchDetail{
			SpecName: s.name,
			EvalID:   s.evalID,
			Usage:    100,
		},
		Provenance: prov,
	}, nil
}

func (d *fakeBatchDialect) EvaluateBatch(ctx context.Context, req BatchRequest, budget Budget) (BatchResult, error) {
	d.mu.Lock()
	d.batchCalls++
	d.batchReqs = append(d.batchReqs, req)
	fn := d.evalBatchFn
	d.mu.Unlock()
	if fn != nil {
		res, err := fn(ctx, req, budget)
		if !errors.Is(err, ErrBatchTooLarge) {
			d.mu.Lock()
			d.providerCalls++
			d.mu.Unlock()
		}
		return res, err
	}
	d.mu.Lock()
	d.providerCalls++
	d.mu.Unlock()
	items := make([]BatchItemResult, len(req.Items))
	for i, it := range req.Items {
		s := it.Compiled.Rep().(*fakeBatchSpec)
		usage := 0
		if i == 0 {
			usage = 100 // C3: usage recorded once on leader, cleared on non-leaders
		}
		resItem := BatchItemResult{
			QuestionIDs: append([]string(nil), it.QuestionIDs...),
			AnsweredIDs: append([]string(nil), it.QuestionIDs...),
		}
		switch {
		case s.uncertainErr != nil:
			resItem.Err = s.uncertainErr
		case s.failedErr != nil:
			resItem.Err = s.failedErr
		default:
			resItem.Decision = Decision{
				Kind: it.Compiled.Kind(),
				Bool: s.verdictPass,
				Detail: &fakeBatchDetail{
					SpecName:   s.name,
					EvalID:     s.evalID,
					Usage:      usage,
					AnsweredID: append([]string(nil), it.QuestionIDs...),
				},
			}
		}
		items[i] = resItem
	}
	return BatchResult{
		Items:      items,
		Provenance: NewTraceProvenance(map[string]any{"model": "fake-model-1"}),
	}, nil
}

func (d *fakeBatchDialect) counts() (single, batch, provider int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.singleCalls, d.batchCalls, d.providerCalls
}

func compileFakeSpec(_ *testing.T, _ *Engine, dialectName string, kind Kind, s fakeBatchSpec) Compiled {
	sp := s
	return NewCompiledWithIdentity("policy", dialectName, kind, "spec:"+sp.name, &sp)
}

func newTestBatchEngine(t *testing.T, d Dialect) *Engine {
	t.Helper()
	eng := NewEngine()
	if err := eng.Register(d); err != nil {
		t.Fatal(err)
	}
	if err := eng.AllowConsumerDialects("policy", GrantIO(d.Name()), Grant(DialectCEL)); err != nil {
		t.Fatal(err)
	}
	return eng
}

func newSingleIOStepRun(
	t *testing.T,
	eng *Engine,
	c Compiled,
	groupKey string,
	input Input,
	domains ChainDomains,
	policy StepPolicy,
	enricher Enricher,
) (*ChainRun, *PendingStep) {
	t.Helper()
	chain := Chain{
		Elements: []ChainElement{{
			Index:    0,
			Dialect:  c.Dialect(),
			Kind:     c.Kind(),
			Compiled: c,
			GroupKey: groupKey,
		}},
	}
	run, err := eng.NewChainRun(domains, chain, input, ChainLimits{}, policy, enricher, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, pending, done, err := run.Next()
	if err != nil || done || pending == nil {
		t.Fatalf("expected pending step, got pending=%v done=%v err=%v", pending, done, err)
	}
	return run, pending
}

// TestBatch_GoldenParity_FakeDialect verifies A2 §10.1 and C3:
// 3 policies x 2 questions on one input produce byte-identical traces between
// batched and singleton execution except for provenance.batch and duration_ms,
// and usage is recorded once on the leader (cleared on non-leaders).
func TestBatch_GoldenParity_FakeDialect(t *testing.T) {
	fixedNow := time.Date(2026, 11, 30, 15, 0, 0, 0, time.UTC)

	runScenario := func(enableBatch bool) ([]ChainTrace, []ChainResult, BatchReport, *fakeBatchDialect) {
		d := newFakeBatchDialect("fake_io", 16)
		eng := newTestBatchEngine(t, d)
		if enableBatch {
			eng.SetBatchingEnabled(func() bool { return true })
		}

		tracker := NewBudgetTracker(1 * time.Second)
		ioCtx := context.Background()
		domains := ChainDomains{
			Inline: Domain{Ctx: context.Background()},
			IO:     Domain{Ctx: ioCtx, Budget: Budget{MaxEvalTime: 2 * time.Second, Tracker: tracker, Now: func() time.Time { return fixedNow }}},
		}
		specs := []fakeBatchSpec{
			{name: "p1", compatKey: "cfg-a", questions: 2, questionLimit: 16, verdictPass: true, evalID: "eval-1"},
			{name: "p2", compatKey: "cfg-a", questions: 2, questionLimit: 16, verdictPass: true, evalID: "eval-2"},
			{name: "p3", compatKey: "cfg-a", questions: 2, questionLimit: 16, verdictPass: true, evalID: "eval-3"},
		}
		runs := make([]*ChainRun, len(specs))
		pending := make([]*PendingStep, len(specs))
		for i, sp := range specs {
			c := compileFakeSpec(t, eng, "fake_io", KindJudgment, sp)
			in := Input{
				Payload:          map[string]any{"rule_id": sp.name},
				AdmittedInputKey: "input-hash-1",
			}
			runs[i], pending[i] = newSingleIOStepRun(t, eng, c, "", in, domains, nil, nil)
		}

		report, err := eng.EvaluateBatch(pending)
		if err != nil {
			t.Fatalf("EvaluateBatch(enable=%v): %v", enableBatch, err)
		}
		traces := make([]ChainTrace, len(runs))
		results := make([]ChainResult, len(runs))
		for i, r := range runs {
			if _, err := r.Resume(); err != nil {
				t.Fatalf("Resume[%d]: %v", i, err)
			}
			results[i], traces[i] = r.Result()
		}
		return traces, results, report, d
	}

	singleTraces, singleRes, singleReport, singleDial := runScenario(false)
	batchTraces, batchRes, batchReport, batchDial := runScenario(true)

	if len(singleReport.Batches) != 0 {
		t.Fatalf("expected 0 batches when disabled, got %+v", singleReport.Batches)
	}
	if len(batchReport.Batches) != 1 {
		t.Fatalf("expected 1 batch when enabled, got %+v", batchReport.Batches)
	}
	wantSummary := BatchSummary{ID: "bat-1", Size: 3, Questions: 6}
	if batchReport.Batches[0] != wantSummary {
		t.Fatalf("batch summary = %+v, want %+v", batchReport.Batches[0], wantSummary)
	}
	if s, b, _ := singleDial.counts(); s != 3 || b != 0 {
		t.Fatalf("singleton counts = (%d,%d), want (3,0)", s, b)
	}
	if s, b, _ := batchDial.counts(); s != 0 || b != 1 {
		t.Fatalf("batch counts = (%d,%d), want (0,1)", s, b)
	}

	// C3: usage recorded once on leader, cleared on non-leaders.
	for i, res := range batchRes {
		det := res.Steps[0].Judgment.Detail.(*fakeBatchDetail)
		wantUsage := 0
		if i == 0 {
			wantUsage = 100
		}
		if det.Usage != wantUsage {
			t.Errorf("member %d usage = %d, want %d", i, det.Usage, wantUsage)
		}
	}

	capsMap := map[string]Capabilities{"fake_io": batchDial.Declares()}
	for i := range batchTraces {
		// Verify EncodeChainTrace accepts the batch trace with provenance.batch intact.
		if _, err := EncodeChainTrace(batchTraces[i], capsMap, 0); err != nil {
			t.Fatalf("EncodeChainTrace(batched[%d]) failed: %v", i, err)
		}
		gotBatch, ok := batchTraces[i].Elements[0].Provenance[ProvenanceKeyBatch].(BatchSummary)
		if !ok || gotBatch != wantSummary {
			t.Fatalf("trace[%d] provenance.batch = %#v, want %+v", i, batchTraces[i].Elements[0].Provenance[ProvenanceKeyBatch], wantSummary)
		}

		// Strip provenance.batch and normalize duration_ms; rest MUST be byte-identical.
		bCopy := batchTraces[i]
		bElems := append([]ChainTraceElement(nil), bCopy.Elements...)
		bProv := cloneProvenanceMap(bElems[0].Provenance)
		delete(bProv, ProvenanceKeyBatch)
		bElems[0].Provenance = bProv
		bElems[0].DurationMs = 0
		bCopy.Elements = bElems

		sCopy := singleTraces[i]
		sElems := append([]ChainTraceElement(nil), sCopy.Elements...)
		sElems[0].DurationMs = 0
		sCopy.Elements = sElems

		bEnc, err := EncodeChainTrace(bCopy, capsMap, 0)
		if err != nil {
			t.Fatalf("EncodeChainTrace(bCopy[%d]): %v", i, err)
		}
		sEnc, err := EncodeChainTrace(sCopy, capsMap, 0)
		if err != nil {
			t.Fatalf("EncodeChainTrace(sCopy[%d]): %v", i, err)
		}
		if bEnc != sEnc {
			t.Fatalf("member %d trace parity mismatch:\nbatched:   %s\nsingleton: %s", i, bEnc, sEnc)
		}
		if batchRes[i].Through != singleRes[i].Through || batchRes[i].Stopped != singleRes[i].Stopped {
			t.Fatalf("member %d result parity mismatch: batched=%+v singleton=%+v", i, batchRes[i], singleRes[i])
		}
	}
}

// TestBatch_MixedPerItemOutcomes verifies A2.1 §9 item 7a refined:
// a single batch can return pass, UncertainError, and FailedError per item,
// each classified identically to a singleton call.
func TestBatch_MixedPerItemOutcomes(t *testing.T) {
	d := newFakeBatchDialect("fake_io", 16)
	eng := newTestBatchEngine(t, d)
	eng.SetBatchingEnabled(func() bool { return true })

	domains := ChainDomains{
		Inline: Domain{Ctx: context.Background()},
		IO:     Domain{Ctx: context.Background(), Budget: Budget{MaxEvalTime: time.Second}},
	}
	specs := []fakeBatchSpec{
		{name: "pass_item", compatKey: "k", questions: 2, questionLimit: 16, verdictPass: true, evalID: "e1"},
		{name: "unc_item", compatKey: "k", questions: 2, questionLimit: 16, uncertainErr: &UncertainError{Reason: "abstained"}},
		{name: "fail_item", compatKey: "k", questions: 2, questionLimit: 16, failedErr: &FailedError{Reason: "provider_error"}},
	}
	runs := make([]*ChainRun, len(specs))
	pending := make([]*PendingStep, len(specs))
	for i, sp := range specs {
		c := compileFakeSpec(t, eng, "fake_io", KindJudgment, sp)
		runs[i], pending[i] = newSingleIOStepRun(t, eng, c, "", Input{AdmittedInputKey: "in1"}, domains, nil, nil)
	}
	if _, err := eng.EvaluateBatch(pending); err != nil {
		t.Fatal(err)
	}
	wantClasses := []StepClass{StepClassPass, StepClassUncertain, StepClassFailed}
	wantReasons := []string{"", "abstained", "provider_error"}
	for i, r := range runs {
		if _, err := r.Resume(); err != nil {
			t.Fatalf("Resume[%d]: %v", i, err)
		}
		res, _ := r.Result()
		got := res.Steps[0]
		if got.Class != wantClasses[i] || got.Reason != wantReasons[i] {
			t.Errorf("member %d got (%s, %q), want (%s, %q)", i, got.Class, got.Reason, wantClasses[i], wantReasons[i])
		}
	}
}

// TestBatch_KeySetViolation verifies A2 §10.2:
// any missing, foreign, duplicate, or mismatched item/question key set fails
// EVERY member atomically with malformed_response and applies each member's StepPolicy.
func TestBatch_KeySetViolation(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(req BatchRequest) BatchResult
	}{
		{
			name: "missing_id",
			mutate: func(req BatchRequest) BatchResult {
				return BatchResult{Items: []BatchItemResult{
					{QuestionIDs: req.Items[0].QuestionIDs, AnsweredIDs: req.Items[0].QuestionIDs, Decision: Decision{Kind: KindJudgment}},
					{QuestionIDs: req.Items[1].QuestionIDs, AnsweredIDs: req.Items[1].QuestionIDs[:1], Decision: Decision{Kind: KindJudgment}},
				}}
			},
		},
		{
			name: "foreign_id",
			mutate: func(req BatchRequest) BatchResult {
				return BatchResult{Items: []BatchItemResult{
					{QuestionIDs: req.Items[0].QuestionIDs, AnsweredIDs: req.Items[0].QuestionIDs, Decision: Decision{Kind: KindJudgment}},
					{QuestionIDs: req.Items[1].QuestionIDs, AnsweredIDs: []string{req.Items[1].QuestionIDs[0], "q999"}, Decision: Decision{Kind: KindJudgment}},
				}}
			},
		},
		{
			name: "duplicate_id",
			mutate: func(req BatchRequest) BatchResult {
				return BatchResult{Items: []BatchItemResult{
					{QuestionIDs: req.Items[0].QuestionIDs, AnsweredIDs: []string{"q1", "q1"}, Decision: Decision{Kind: KindJudgment}},
					{QuestionIDs: req.Items[1].QuestionIDs, AnsweredIDs: req.Items[1].QuestionIDs, Decision: Decision{Kind: KindJudgment}},
				}}
			},
		},
		{
			name: "item_count_mismatch",
			mutate: func(req BatchRequest) BatchResult {
				return BatchResult{Items: []BatchItemResult{
					{QuestionIDs: req.Items[0].QuestionIDs, AnsweredIDs: req.Items[0].QuestionIDs, Decision: Decision{Kind: KindJudgment}},
				}}
			},
		},
		{
			name: "swapped_item_question_ids",
			mutate: func(req BatchRequest) BatchResult {
				return BatchResult{Items: []BatchItemResult{
					{QuestionIDs: req.Items[1].QuestionIDs, AnsweredIDs: req.Items[0].QuestionIDs, Decision: Decision{Kind: KindJudgment}},
					{QuestionIDs: req.Items[0].QuestionIDs, AnsweredIDs: req.Items[1].QuestionIDs, Decision: Decision{Kind: KindJudgment}},
				}}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := newFakeBatchDialect("fake_io", 16)
			d.evalBatchFn = func(_ context.Context, req BatchRequest, _ Budget) (BatchResult, error) {
				return tc.mutate(req), nil
			}
			eng := newTestBatchEngine(t, d)
			eng.SetBatchingEnabled(func() bool { return true })

			domains := ChainDomains{
				Inline: Domain{Ctx: context.Background()},
				IO:     Domain{Ctx: context.Background(), Budget: Budget{MaxEvalTime: time.Second}},
			}
			c1 := compileFakeSpec(t, eng, "fake_io", KindJudgment, fakeBatchSpec{name: "a", compatKey: "k", questions: 2, questionLimit: 16})
			c2 := compileFakeSpec(t, eng, "fake_io", KindJudgment, fakeBatchSpec{name: "b", compatKey: "k", questions: 2, questionLimit: 16})

			policyCalled := make([]bool, 2)
			r1, p1 := newSingleIOStepRun(t, eng, c1, "", Input{AdmittedInputKey: "in"}, domains, func(out StepOutcome) Control {
				policyCalled[0] = true
				return Control{Stop: true, Verdict: "p1_" + out.Reason}
			}, nil)
			r2, p2 := newSingleIOStepRun(t, eng, c2, "", Input{AdmittedInputKey: "in"}, domains, func(out StepOutcome) Control {
				policyCalled[1] = true
				return Control{Stop: true, Verdict: "p2_" + out.Reason}
			}, nil)

			if _, err := eng.EvaluateBatch([]*PendingStep{p1, p2}); err != nil {
				t.Fatal(err)
			}
			for i, r := range []*ChainRun{r1, r2} {
				if _, err := r.Resume(); err != nil {
					t.Fatalf("Resume[%d]: %v", i, err)
				}
				if !policyCalled[i] {
					t.Fatalf("member %d StepPolicy not called", i)
				}
				res, tr := r.Result()
				if res.Steps[0].Class != StepClassFailed || res.Steps[0].Reason != ReasonMalformedResponse {
					t.Fatalf("member %d got (%s, %q), want (failed, malformed_response)", i, res.Steps[0].Class, res.Steps[0].Reason)
				}
				if _, err := EncodeChainTrace(tr, map[string]Capabilities{"fake_io": d.Declares()}, 0); err != nil {
					t.Fatalf("EncodeChainTrace[%d]: %v", i, err)
				}
			}
		})
	}
}

// TestBatch_RequestFailureSingletonReason verifies A2 §10.3, O-11, and B(i):
// request-level failures propagate the exact singleton reason to every member,
// charge the tracker once, and attribute Elapsed to the first live member only.
func TestBatch_RequestFailureSingletonReason(t *testing.T) {
	reasons := []string{"timeout", "provider_error", "unavailable", "capacity", "invalid_request"}
	for _, wantReason := range reasons {
		t.Run(wantReason, func(t *testing.T) {
			d := newFakeBatchDialect("fake_io", 16)
			sharedErr := &FailedError{Reason: wantReason}
			var nowMu sync.Mutex
			cur := time.Date(2026, 11, 30, 15, 0, 0, 0, time.UTC)
			d.evalBatchFn = func(_ context.Context, _ BatchRequest, _ Budget) (BatchResult, error) {
				nowMu.Lock()
				cur = cur.Add(25 * time.Millisecond)
				nowMu.Unlock()
				return BatchResult{}, sharedErr
			}
			eng := newTestBatchEngine(t, d)
			eng.SetBatchingEnabled(func() bool { return true })

			nowFn := func() time.Time {
				nowMu.Lock()
				defer nowMu.Unlock()
				return cur
			}
			tracker := NewBudgetTracker(1 * time.Second)
			domains := ChainDomains{
				Inline: Domain{Ctx: context.Background()},
				IO:     Domain{Ctx: context.Background(), Budget: Budget{MaxEvalTime: time.Second, Tracker: tracker, Now: nowFn}},
			}
			runs := make([]*ChainRun, 3)
			pending := make([]*PendingStep, 3)
			for i := 0; i < 3; i++ {
				c := compileFakeSpec(t, eng, "fake_io", KindJudgment, fakeBatchSpec{
					name: fmt.Sprintf("s%d", i), compatKey: "k", questions: 2, questionLimit: 16,
				})
				runs[i], pending[i] = newSingleIOStepRun(t, eng, c, "", Input{AdmittedInputKey: "in"}, domains, nil, nil)
			}

			if _, err := eng.EvaluateBatch(pending); err != nil {
				t.Fatal(err)
			}
			if tracker.Spent() != 25*time.Millisecond {
				t.Fatalf("tracker spent = %v, want 25ms (charged once)", tracker.Spent())
			}
			var totalElapsed time.Duration
			for i, r := range runs {
				if _, err := r.Resume(); err != nil {
					t.Fatal(err)
				}
				res, _ := r.Result()
				st := res.Steps[0]
				if st.Class != StepClassFailed || st.Reason != wantReason {
					t.Errorf("member %d got (%s, %q), want (failed, %q)", i, st.Class, st.Reason, wantReason)
				}
				if !errors.Is(st.Err, sharedErr) {
					t.Errorf("member %d Err = %v, want shared read-only %v", i, st.Err, sharedErr)
				}
				totalElapsed += st.Elapsed
				if i == 0 && st.Elapsed != 25*time.Millisecond {
					t.Errorf("leader Elapsed = %v, want 25ms", st.Elapsed)
				}
				if i > 0 && st.Elapsed != 0 {
					t.Errorf("non-leader %d Elapsed = %v, want 0", i, st.Elapsed)
				}
			}
			if totalElapsed != tracker.Spent() {
				t.Fatalf("sum Elapsed (%v) != tracker.Spent (%v)", totalElapsed, tracker.Spent())
			}
		})
	}
}

// TestBatch_TerminateOneOfThree verifies A2 §10.4:
// terminating 1 of 3 members mid-flight does not cancel the shared request ctx;
// the terminated member records canceled while the other 2 succeed.
func TestBatch_TerminateOneOfThree(t *testing.T) {
	d := newFakeBatchDialect("fake_io", 16)
	entered := make(chan struct{})
	release := make(chan struct{})
	var ctxWasCanceled atomic.Bool
	d.evalBatchFn = func(ctx context.Context, req BatchRequest, _ Budget) (BatchResult, error) {
		close(entered)
		<-release
		if ctx.Err() != nil {
			ctxWasCanceled.Store(true)
			return BatchResult{}, ctx.Err()
		}
		items := make([]BatchItemResult, len(req.Items))
		for i, it := range req.Items {
			items[i] = BatchItemResult{
				QuestionIDs: it.QuestionIDs,
				AnsweredIDs: it.QuestionIDs,
				Decision:    Decision{Kind: KindJudgment, Detail: &fakeBatchDetail{SpecName: fmt.Sprintf("s%d", i)}},
			}
		}
		return BatchResult{Items: items}, nil
	}

	eng := newTestBatchEngine(t, d)
	eng.SetBatchingEnabled(func() bool { return true })

	ioCtx := context.Background()
	inline1, cancel1 := context.WithCancel(context.Background())
	defer cancel1()
	inline2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	inline3, cancel3 := context.WithCancel(context.Background())
	defer cancel3()

	inlines := []context.Context{inline1, inline2, inline3}
	runs := make([]*ChainRun, 3)
	pending := make([]*PendingStep, 3)
	for i := 0; i < 3; i++ {
		c := compileFakeSpec(t, eng, "fake_io", KindJudgment, fakeBatchSpec{
			name: fmt.Sprintf("s%d", i), compatKey: "k", questions: 2, questionLimit: 16,
		})
		dom := ChainDomains{
			Inline: Domain{Ctx: inlines[i]},
			IO:     Domain{Ctx: ioCtx, Budget: Budget{MaxEvalTime: 2 * time.Second}},
		}
		runs[i], pending[i] = newSingleIOStepRun(t, eng, c, "", Input{AdmittedInputKey: "in"}, dom, nil, nil)
	}

	doneCh := make(chan error, 1)
	go func() {
		_, err := eng.EvaluateBatch(pending)
		doneCh <- err
	}()

	<-entered
	cancel1() // cancel member 0 only
	close(release)

	if err := <-doneCh; err != nil {
		t.Fatal(err)
	}
	if ctxWasCanceled.Load() {
		t.Fatal("shared batch evalCtx was cross-canceled when only 1 of 3 members terminated")
	}
	for i, r := range runs {
		if _, err := r.Resume(); err != nil {
			t.Fatalf("Resume[%d]: %v", i, err)
		}
		res, _ := r.Result()
		if i == 0 {
			if res.Steps[0].Class != StepClassCanceled || res.Steps[0].Elapsed != 0 {
				t.Fatalf("member 0 got (%s, elapsed=%v), want (canceled, 0)", res.Steps[0].Class, res.Steps[0].Elapsed)
			}
		} else if res.Steps[0].Class != StepClassPass {
			t.Fatalf("member %d got %s, want pass", i, res.Steps[0].Class)
		}
	}
}

// TestBatch_TerminateAll verifies A2 §10.4:
// terminating all members mid-flight cancels the shared request ctx.
func TestBatch_TerminateAll(t *testing.T) {
	d := newFakeBatchDialect("fake_io", 16)
	entered := make(chan struct{})
	d.evalBatchFn = func(ctx context.Context, _ BatchRequest, _ Budget) (BatchResult, error) {
		close(entered)
		<-ctx.Done()
		return BatchResult{}, ctx.Err()
	}

	eng := newTestBatchEngine(t, d)
	eng.SetBatchingEnabled(func() bool { return true })

	ioCtx := context.Background()
	cancels := make([]context.CancelFunc, 3)
	runs := make([]*ChainRun, 3)
	pending := make([]*PendingStep, 3)
	for i := 0; i < 3; i++ {
		ic, cancel := context.WithCancel(context.Background())
		cancels[i] = cancel
		defer cancel()
		c := compileFakeSpec(t, eng, "fake_io", KindJudgment, fakeBatchSpec{
			name: fmt.Sprintf("s%d", i), compatKey: "k", questions: 2, questionLimit: 16,
		})
		dom := ChainDomains{
			Inline: Domain{Ctx: ic},
			IO:     Domain{Ctx: ioCtx, Budget: Budget{MaxEvalTime: 2 * time.Second}},
		}
		runs[i], pending[i] = newSingleIOStepRun(t, eng, c, "", Input{AdmittedInputKey: "in"}, dom, nil, nil)
	}

	doneCh := make(chan error, 1)
	go func() {
		_, err := eng.EvaluateBatch(pending)
		doneCh <- err
	}()

	<-entered
	for _, cancel := range cancels {
		cancel()
	}
	select {
	case err := <-doneCh:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("EvaluateBatch did not cancel when all members terminated")
	}
	for i, r := range runs {
		if _, err := r.Resume(); err != nil {
			t.Fatalf("Resume[%d]: %v", i, err)
		}
		res, _ := r.Result()
		if res.Steps[0].Class != StepClassCanceled {
			t.Fatalf("member %d got %s, want canceled", i, res.Steps[0].Class)
		}
	}
}

// TestBatch_NoLateSuccessAfterCancel verifies that a nil-error BatchResult
// returned after caller cancellation is discarded (A2 §4).
func TestBatch_NoLateSuccessAfterCancel(t *testing.T) {
	d := newFakeBatchDialect("fake_io", 16)
	ioCtx, cancelIO := context.WithCancel(context.Background())
	d.evalBatchFn = func(_ context.Context, req BatchRequest, _ Budget) (BatchResult, error) {
		cancelIO()
		// Hostile dialect ignores ctx.Done() and returns a "successful" result.
		items := make([]BatchItemResult, len(req.Items))
		for i, it := range req.Items {
			items[i] = BatchItemResult{
				QuestionIDs: it.QuestionIDs,
				AnsweredIDs: it.QuestionIDs,
				Decision:    Decision{Kind: KindJudgment, Detail: &fakeBatchDetail{SpecName: "late"}},
			}
		}
		return BatchResult{Items: items}, nil
	}

	eng := newTestBatchEngine(t, d)
	eng.SetBatchingEnabled(func() bool { return true })

	dom := ChainDomains{
		Inline: Domain{Ctx: context.Background()},
		IO:     Domain{Ctx: ioCtx, Budget: Budget{MaxEvalTime: time.Second}},
	}
	c1 := compileFakeSpec(t, eng, "fake_io", KindJudgment, fakeBatchSpec{name: "a", compatKey: "k", questions: 2, questionLimit: 16})
	c2 := compileFakeSpec(t, eng, "fake_io", KindJudgment, fakeBatchSpec{name: "b", compatKey: "k", questions: 2, questionLimit: 16})
	r1, p1 := newSingleIOStepRun(t, eng, c1, "", Input{AdmittedInputKey: "in"}, dom, nil, nil)
	r2, p2 := newSingleIOStepRun(t, eng, c2, "", Input{AdmittedInputKey: "in"}, dom, nil, nil)

	if _, err := eng.EvaluateBatch([]*PendingStep{p1, p2}); err != nil {
		t.Fatal(err)
	}
	for i, r := range []*ChainRun{r1, r2} {
		if _, err := r.Resume(); err != nil {
			t.Fatal(err)
		}
		res, _ := r.Result()
		if res.Steps[0].Class != StepClassCanceled {
			t.Fatalf("member %d got %s, want canceled (no late success)", i, res.Steps[0].Class)
		}
	}
}

// TestBatch_FallbackIdentical verifies A2 §10.5 and C1:
// engine gate nil/false, nil Batch capability, MaxQuestions==0, empty compat key,
// and QuestionLimit<=0 all fall back to the singleton/group path with 0 batch calls.
func TestBatch_FallbackIdentical(t *testing.T) {
	cases := []struct {
		name          string
		enableFn      func() bool
		maxQ          int
		compatKey     string
		questionLimit int
	}{
		{name: "engine_gate_nil", enableFn: nil, maxQ: 16, compatKey: "k", questionLimit: 16},
		{name: "engine_gate_false", enableFn: func() bool { return false }, maxQ: 16, compatKey: "k", questionLimit: 16},
		{name: "batch_cap_nil", enableFn: func() bool { return true }, maxQ: -1, compatKey: "k", questionLimit: 16},
		{name: "batch_cap_zero", enableFn: func() bool { return true }, maxQ: 0, compatKey: "k", questionLimit: 16},
		{name: "empty_compat_key", enableFn: func() bool { return true }, maxQ: 16, compatKey: "", questionLimit: 16},
		{name: "question_limit_zero", enableFn: func() bool { return true }, maxQ: 16, compatKey: "k", questionLimit: 0},
		{name: "question_limit_negative", enableFn: func() bool { return true }, maxQ: 16, compatKey: "k", questionLimit: -4},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := newFakeBatchDialect("fake_io", tc.maxQ)
			eng := newTestBatchEngine(t, d)
			eng.SetBatchingEnabled(tc.enableFn)

			dom := ChainDomains{
				Inline: Domain{Ctx: context.Background()},
				IO:     Domain{Ctx: context.Background(), Budget: Budget{MaxEvalTime: time.Second}},
			}
			c1 := compileFakeSpec(t, eng, "fake_io", KindJudgment, fakeBatchSpec{
				name: "a", compatKey: tc.compatKey, questions: 2, questionLimit: tc.questionLimit, verdictPass: true,
			})
			c2 := compileFakeSpec(t, eng, "fake_io", KindJudgment, fakeBatchSpec{
				name: "b", compatKey: tc.compatKey, questions: 2, questionLimit: tc.questionLimit, verdictPass: true,
			})
			r1, p1 := newSingleIOStepRun(t, eng, c1, "", Input{AdmittedInputKey: "in"}, dom, nil, nil)
			r2, p2 := newSingleIOStepRun(t, eng, c2, "", Input{AdmittedInputKey: "in"}, dom, nil, nil)

			rep, err := eng.EvaluateBatch([]*PendingStep{p1, p2})
			if err != nil {
				t.Fatal(err)
			}
			if len(rep.Batches) != 0 {
				t.Fatalf("expected 0 batches, got %+v", rep.Batches)
			}
			if s, b, _ := d.counts(); s != 2 || b != 0 {
				t.Fatalf("counts = (single=%d, batch=%d), want (2, 0)", s, b)
			}
			for i, r := range []*ChainRun{r1, r2} {
				if _, err := r.Resume(); err != nil {
					t.Fatal(err)
				}
				res, tr := r.Result()
				if res.Steps[0].Class != StepClassPass {
					t.Fatalf("member %d got %s, want pass", i, res.Steps[0].Class)
				}
				if _, hasBatch := tr.Elements[0].Provenance[ProvenanceKeyBatch]; hasBatch {
					t.Fatalf("member %d unexpectedly has batch provenance on fallback", i)
				}
			}
		})
	}
}

type staticEnricher struct {
	additions map[string]any
}

func (s staticEnricher) Additions(int, JudgmentView) (map[string]any, error) {
	return s.additions, nil
}

// TestBatch_NeverShare verifies A2 §10.6:
// differing in any single partition-key dimension prevents sharing a request.
func TestBatch_NeverShare(t *testing.T) {
	type pair struct {
		name string
		make func(t *testing.T, eng *Engine, d1, d2 *fakeBatchDialect) ([]*ChainRun, []*PendingStep)
	}
	baseIO := func() Domain {
		return Domain{Ctx: context.Background(), Budget: Budget{MaxEvalTime: time.Second}}
	}

	cases := []pair{
		{
			name: "different_compat_key",
			make: func(t *testing.T, eng *Engine, _, _ *fakeBatchDialect) ([]*ChainRun, []*PendingStep) {
				dom := ChainDomains{Inline: Domain{Ctx: context.Background()}, IO: baseIO()}
				c1 := compileFakeSpec(t, eng, "fake_io", KindJudgment, fakeBatchSpec{name: "a", compatKey: "inst-1", questions: 2, questionLimit: 16})
				c2 := compileFakeSpec(t, eng, "fake_io", KindJudgment, fakeBatchSpec{name: "b", compatKey: "inst-2", questions: 2, questionLimit: 16})
				r1, p1 := newSingleIOStepRun(t, eng, c1, "", Input{AdmittedInputKey: "in"}, dom, nil, nil)
				r2, p2 := newSingleIOStepRun(t, eng, c2, "", Input{AdmittedInputKey: "in"}, dom, nil, nil)
				return []*ChainRun{r1, r2}, []*PendingStep{p1, p2}
			},
		},
		{
			name: "different_admitted_input_key",
			make: func(t *testing.T, eng *Engine, _, _ *fakeBatchDialect) ([]*ChainRun, []*PendingStep) {
				dom := ChainDomains{Inline: Domain{Ctx: context.Background()}, IO: baseIO()}
				c1 := compileFakeSpec(t, eng, "fake_io", KindJudgment, fakeBatchSpec{name: "a", compatKey: "k", questions: 2, questionLimit: 16})
				c2 := compileFakeSpec(t, eng, "fake_io", KindJudgment, fakeBatchSpec{name: "b", compatKey: "k", questions: 2, questionLimit: 16})
				r1, p1 := newSingleIOStepRun(t, eng, c1, "", Input{AdmittedInputKey: "projA:principal1"}, dom, nil, nil)
				r2, p2 := newSingleIOStepRun(t, eng, c2, "", Input{AdmittedInputKey: "projB:principal2"}, dom, nil, nil)
				return []*ChainRun{r1, r2}, []*PendingStep{p1, p2}
			},
		},
		{
			name: "different_enricher_additions",
			make: func(t *testing.T, eng *Engine, _, _ *fakeBatchDialect) ([]*ChainRun, []*PendingStep) {
				dom := ChainDomains{Inline: Domain{Ctx: context.Background()}, IO: baseIO()}
				c1 := compileFakeSpec(t, eng, "fake_io", KindJudgment, fakeBatchSpec{name: "a", compatKey: "k", questions: 2, questionLimit: 16})
				c2 := compileFakeSpec(t, eng, "fake_io", KindJudgment, fakeBatchSpec{name: "b", compatKey: "k", questions: 2, questionLimit: 16})
				r1, p1 := newSingleIOStepRun(t, eng, c1, "", Input{AdmittedInputKey: "in"}, dom, nil, staticEnricher{map[string]any{"chain.s0": "v1"}})
				r2, p2 := newSingleIOStepRun(t, eng, c2, "", Input{AdmittedInputKey: "in"}, dom, nil, staticEnricher{map[string]any{"chain.s0": "v2"}})
				return []*ChainRun{r1, r2}, []*PendingStep{p1, p2}
			},
		},
		{
			name: "different_io_ctx",
			make: func(t *testing.T, eng *Engine, _, _ *fakeBatchDialect) ([]*ChainRun, []*PendingStep) {
				ctx1, cnl1 := context.WithCancel(context.Background())
				defer cnl1()
				ctx2, cnl2 := context.WithCancel(context.Background())
				defer cnl2()
				dom1 := ChainDomains{Inline: Domain{Ctx: context.Background()}, IO: Domain{Ctx: ctx1, Budget: Budget{MaxEvalTime: time.Second}}}
				dom2 := ChainDomains{Inline: Domain{Ctx: context.Background()}, IO: Domain{Ctx: ctx2, Budget: Budget{MaxEvalTime: time.Second}}}
				c1 := compileFakeSpec(t, eng, "fake_io", KindJudgment, fakeBatchSpec{name: "a", compatKey: "k", questions: 2, questionLimit: 16})
				c2 := compileFakeSpec(t, eng, "fake_io", KindJudgment, fakeBatchSpec{name: "b", compatKey: "k", questions: 2, questionLimit: 16})
				r1, p1 := newSingleIOStepRun(t, eng, c1, "", Input{AdmittedInputKey: "in"}, dom1, nil, nil)
				r2, p2 := newSingleIOStepRun(t, eng, c2, "", Input{AdmittedInputKey: "in"}, dom2, nil, nil)
				return []*ChainRun{r1, r2}, []*PendingStep{p1, p2}
			},
		},
		{
			name: "different_tracker",
			make: func(t *testing.T, eng *Engine, _, _ *fakeBatchDialect) ([]*ChainRun, []*PendingStep) {
				tr1 := NewBudgetTracker(time.Second)
				tr2 := NewBudgetTracker(time.Second)
				ioCtx := context.Background()
				dom1 := ChainDomains{Inline: Domain{Ctx: context.Background()}, IO: Domain{Ctx: ioCtx, Budget: Budget{MaxEvalTime: time.Second, Tracker: tr1}}}
				dom2 := ChainDomains{Inline: Domain{Ctx: context.Background()}, IO: Domain{Ctx: ioCtx, Budget: Budget{MaxEvalTime: time.Second, Tracker: tr2}}}
				c1 := compileFakeSpec(t, eng, "fake_io", KindJudgment, fakeBatchSpec{name: "a", compatKey: "k", questions: 2, questionLimit: 16})
				c2 := compileFakeSpec(t, eng, "fake_io", KindJudgment, fakeBatchSpec{name: "b", compatKey: "k", questions: 2, questionLimit: 16})
				r1, p1 := newSingleIOStepRun(t, eng, c1, "", Input{AdmittedInputKey: "in"}, dom1, nil, nil)
				r2, p2 := newSingleIOStepRun(t, eng, c2, "", Input{AdmittedInputKey: "in"}, dom2, nil, nil)
				return []*ChainRun{r1, r2}, []*PendingStep{p1, p2}
			},
		},
		{
			name: "different_max_eval_time",
			make: func(t *testing.T, eng *Engine, _, _ *fakeBatchDialect) ([]*ChainRun, []*PendingStep) {
				ioCtx := context.Background()
				dom1 := ChainDomains{Inline: Domain{Ctx: context.Background()}, IO: Domain{Ctx: ioCtx, Budget: Budget{MaxEvalTime: time.Second}}}
				dom2 := ChainDomains{Inline: Domain{Ctx: context.Background()}, IO: Domain{Ctx: ioCtx, Budget: Budget{MaxEvalTime: 2 * time.Second}}}
				c1 := compileFakeSpec(t, eng, "fake_io", KindJudgment, fakeBatchSpec{name: "a", compatKey: "k", questions: 2, questionLimit: 16})
				c2 := compileFakeSpec(t, eng, "fake_io", KindJudgment, fakeBatchSpec{name: "b", compatKey: "k", questions: 2, questionLimit: 16})
				r1, p1 := newSingleIOStepRun(t, eng, c1, "", Input{AdmittedInputKey: "in"}, dom1, nil, nil)
				r2, p2 := newSingleIOStepRun(t, eng, c2, "", Input{AdmittedInputKey: "in"}, dom2, nil, nil)
				return []*ChainRun{r1, r2}, []*PendingStep{p1, p2}
			},
		},
		{
			name: "different_cost_limit",
			make: func(t *testing.T, eng *Engine, _, _ *fakeBatchDialect) ([]*ChainRun, []*PendingStep) {
				ioCtx := context.Background()
				dom1 := ChainDomains{Inline: Domain{Ctx: context.Background()}, IO: Domain{Ctx: ioCtx, Budget: Budget{MaxEvalTime: time.Second, CostLimit: 10}}}
				dom2 := ChainDomains{Inline: Domain{Ctx: context.Background()}, IO: Domain{Ctx: ioCtx, Budget: Budget{MaxEvalTime: time.Second, CostLimit: 20}}}
				c1 := compileFakeSpec(t, eng, "fake_io", KindJudgment, fakeBatchSpec{name: "a", compatKey: "k", questions: 2, questionLimit: 16})
				c2 := compileFakeSpec(t, eng, "fake_io", KindJudgment, fakeBatchSpec{name: "b", compatKey: "k", questions: 2, questionLimit: 16})
				r1, p1 := newSingleIOStepRun(t, eng, c1, "", Input{AdmittedInputKey: "in"}, dom1, nil, nil)
				r2, p2 := newSingleIOStepRun(t, eng, c2, "", Input{AdmittedInputKey: "in"}, dom2, nil, nil)
				return []*ChainRun{r1, r2}, []*PendingStep{p1, p2}
			},
		},
		{
			name: "different_dialect",
			make: func(t *testing.T, eng *Engine, _, _ *fakeBatchDialect) ([]*ChainRun, []*PendingStep) {
				dom := ChainDomains{Inline: Domain{Ctx: context.Background()}, IO: baseIO()}
				c1 := compileFakeSpec(t, eng, "fake_io", KindJudgment, fakeBatchSpec{name: "a", compatKey: "k", questions: 2, questionLimit: 16})
				c2 := compileFakeSpec(t, eng, "fake_io_2", KindJudgment, fakeBatchSpec{name: "b", compatKey: "k", questions: 2, questionLimit: 16})
				r1, p1 := newSingleIOStepRun(t, eng, c1, "", Input{AdmittedInputKey: "in"}, dom, nil, nil)
				r2, p2 := newSingleIOStepRun(t, eng, c2, "", Input{AdmittedInputKey: "in"}, dom, nil, nil)
				return []*ChainRun{r1, r2}, []*PendingStep{p1, p2}
			},
		},
		{
			name: "same_compat_key_different_question_limit",
			make: func(t *testing.T, eng *Engine, _, _ *fakeBatchDialect) ([]*ChainRun, []*PendingStep) {
				// Put the higher QuestionLimit (16) first and lower (8) second with the
				// SAME compatKey and 5+5=10 questions: if effectiveN were dropped from the
				// bucket key (M4), both would share a bucket with effectiveN=16 and pack
				// 10 questions together, violating item 2's limit of 8.
				dom := ChainDomains{Inline: Domain{Ctx: context.Background()}, IO: baseIO()}
				c1 := compileFakeSpec(t, eng, "fake_io", KindJudgment, fakeBatchSpec{name: "lim16", compatKey: "shared-k", questions: 5, questionLimit: 16})
				c2 := compileFakeSpec(t, eng, "fake_io", KindJudgment, fakeBatchSpec{name: "lim8", compatKey: "shared-k", questions: 5, questionLimit: 8})
				r1, p1 := newSingleIOStepRun(t, eng, c1, "", Input{AdmittedInputKey: "in"}, dom, nil, nil)
				r2, p2 := newSingleIOStepRun(t, eng, c2, "", Input{AdmittedInputKey: "in"}, dom, nil, nil)
				return []*ChainRun{r1, r2}, []*PendingStep{p1, p2}
			},
		},
		{
			name: "different_consumer",
			make: func(t *testing.T, eng *Engine, _, _ *fakeBatchDialect) ([]*ChainRun, []*PendingStep) {
				// L-1: distinct consumers must never share a batch even if AdmittedInputKey
				// and compatKey collide.
				if err := eng.AllowConsumerDialects("trigger", GrantIO("fake_io")); err != nil {
					t.Fatal(err)
				}
				dom := ChainDomains{Inline: Domain{Ctx: context.Background()}, IO: baseIO()}
				c1 := NewCompiledWithIdentity("policy", "fake_io", KindJudgment, "spec:p", &fakeBatchSpec{name: "p", compatKey: "k", questions: 2, questionLimit: 16})
				c2 := NewCompiledWithIdentity("trigger", "fake_io", KindJudgment, "spec:t", &fakeBatchSpec{name: "t", compatKey: "k", questions: 2, questionLimit: 16})
				r1, p1 := newSingleIOStepRun(t, eng, c1, "", Input{AdmittedInputKey: "same-in"}, dom, nil, nil)
				r2, p2 := newSingleIOStepRun(t, eng, c2, "", Input{AdmittedInputKey: "same-in"}, dom, nil, nil)
				return []*ChainRun{r1, r2}, []*PendingStep{p1, p2}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d1 := newFakeBatchDialect("fake_io", 16)
			d2 := newFakeBatchDialect("fake_io_2", 16)
			eng := NewEngine()
			if err := eng.Register(d1); err != nil {
				t.Fatal(err)
			}
			if err := eng.Register(d2); err != nil {
				t.Fatal(err)
			}
			if err := eng.AllowConsumerDialects("policy", GrantIO("fake_io"), GrantIO("fake_io_2")); err != nil {
				t.Fatal(err)
			}
			eng.SetBatchingEnabled(func() bool { return true })

			runs, pending := tc.make(t, eng, d1, d2)
			rep, err := eng.EvaluateBatch(pending)
			if err != nil {
				t.Fatal(err)
			}
			if len(rep.Batches) != 0 {
				t.Fatalf("expected 0 shared batches for %s, got %+v", tc.name, rep.Batches)
			}
			if _, b1, _ := d1.counts(); b1 != 0 {
				t.Fatalf("d1 batchCalls = %d, want 0", b1)
			}
			if _, b2, _ := d2.counts(); b2 != 0 {
				t.Fatalf("d2 batchCalls = %d, want 0", b2)
			}
			for _, r := range runs {
				if _, err := r.Resume(); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

// TestBatch_SplitDeterministic verifies A2 §10.7, A2.1 §9.3, and C1:
// deterministic packing/splitting in scheduler order at 8/9/16/17 and 32/33
// (proving MaxBatchQuestionsCeiling=32 clamp), intact items only, single item
// exceeding cap runs singleton, and two buckets with different QuestionLimit
// values split at their own n.
func TestBatch_SplitDeterministic(t *testing.T) {
	t.Run("boundaries_8_9_16_17_and_32_33", func(t *testing.T) {
		// Adapter declares 64, QuestionLimit declares 64 -> clamped to MaxBatchQuestionsCeiling (32).
		d := newFakeBatchDialect("fake_io", 64)
		eng := newTestBatchEngine(t, d)
		eng.SetBatchingEnabled(func() bool { return true })
		dom := ChainDomains{
			Inline: Domain{Ctx: context.Background()},
			IO:     Domain{Ctx: context.Background(), Budget: Budget{MaxEvalTime: time.Second}},
		}

		// 5 items of 8 questions each = 40 questions (> 32 ceiling):
		// First 4 items pack into 32 questions (1 batch), 5th item (8q) runs singleton (no split inside item).
		runs := make([]*ChainRun, 5)
		pending := make([]*PendingStep, 5)
		for i := 0; i < 5; i++ {
			c := compileFakeSpec(t, eng, "fake_io", KindJudgment, fakeBatchSpec{
				name: fmt.Sprintf("q8_%d", i), compatKey: "ceil32", questions: 8, questionLimit: 64,
			})
			runs[i], pending[i] = newSingleIOStepRun(t, eng, c, "", Input{AdmittedInputKey: "in"}, dom, nil, nil)
		}
		rep, err := eng.EvaluateBatch(pending)
		if err != nil {
			t.Fatal(err)
		}
		if len(rep.Batches) != 1 || rep.Batches[0].Questions != 32 || rep.Batches[0].Size != 4 {
			t.Fatalf("got batches %+v, want 1 batch of 4 items / 32 questions", rep.Batches)
		}
		if s, b, _ := d.counts(); s != 1 || b != 1 {
			t.Fatalf("counts = (single=%d, batch=%d), want (1, 1)", s, b)
		}
		for _, r := range runs {
			if _, err := r.Resume(); err != nil {
				t.Fatal(err)
			}
		}
	})

	t.Run("ceiling_32_vs_33_exact", func(t *testing.T) {
		// Exact 32/33 boundary: 4*8 + 1 = 33 questions with adapter & QuestionLimit at 64.
		// Must pack 32 into 1 batch and run the 1-question item singleton (kills M1: ceiling=33).
		d := newFakeBatchDialect("fake_io", 64)
		eng := newTestBatchEngine(t, d)
		eng.SetBatchingEnabled(func() bool { return true })
		dom := ChainDomains{
			Inline: Domain{Ctx: context.Background()},
			IO:     Domain{Ctx: context.Background(), Budget: Budget{MaxEvalTime: time.Second}},
		}
		qCounts := []int{8, 8, 8, 8, 1}
		runs := make([]*ChainRun, len(qCounts))
		pending := make([]*PendingStep, len(qCounts))
		for i, q := range qCounts {
			c := compileFakeSpec(t, eng, "fake_io", KindJudgment, fakeBatchSpec{
				name: fmt.Sprintf("c33_%d", i), compatKey: "ceil32exact", questions: q, questionLimit: 64,
			})
			runs[i], pending[i] = newSingleIOStepRun(t, eng, c, "", Input{AdmittedInputKey: "in"}, dom, nil, nil)
		}
		rep, err := eng.EvaluateBatch(pending)
		if err != nil {
			t.Fatal(err)
		}
		if len(rep.Batches) != 1 || rep.Batches[0].Questions != 32 || rep.Batches[0].Size != 4 {
			t.Fatalf("got batches %+v, want 1 batch of 4 items / 32 questions", rep.Batches)
		}
		if s, b, _ := d.counts(); s != 1 || b != 1 {
			t.Fatalf("counts = (single=%d, batch=%d), want (1, 1)", s, b)
		}
		for _, r := range runs {
			if _, err := r.Resume(); err != nil {
				t.Fatal(err)
			}
		}
	})

	t.Run("two_buckets_different_question_limits_and_overcap_singleton", func(t *testing.T) {
		d := newFakeBatchDialect("fake_io", 32)
		eng := newTestBatchEngine(t, d)
		eng.SetBatchingEnabled(func() bool { return true })
		dom := ChainDomains{
			Inline: Domain{Ctx: context.Background()},
			IO:     Domain{Ctx: context.Background(), Budget: Budget{MaxEvalTime: time.Second}},
		}

		// Bucket A: QuestionLimit = 8; items [5, 3, 4, 4] -> batch(5+3=8), batch(4+4=8).
		// Bucket B: QuestionLimit = 16; items [8, 8, 1] -> batch(8+8=16), singleton(1).
		// Overcap item: QuestionLimit = 4, questions = 5 -> singleton (never split inside spec).
		specs := []fakeBatchSpec{
			{name: "a0", compatKey: "cfg-A", questions: 5, questionLimit: 8},
			{name: "b0", compatKey: "cfg-B", questions: 8, questionLimit: 16},
			{name: "a1", compatKey: "cfg-A", questions: 3, questionLimit: 8},
			{name: "over", compatKey: "cfg-C", questions: 5, questionLimit: 4},
			{name: "b1", compatKey: "cfg-B", questions: 8, questionLimit: 16},
			{name: "a2", compatKey: "cfg-A", questions: 4, questionLimit: 8},
			{name: "b2", compatKey: "cfg-B", questions: 1, questionLimit: 16},
			{name: "a3", compatKey: "cfg-A", questions: 4, questionLimit: 8},
		}
		runs := make([]*ChainRun, len(specs))
		pending := make([]*PendingStep, len(specs))
		for i, sp := range specs {
			c := compileFakeSpec(t, eng, "fake_io", KindJudgment, sp)
			runs[i], pending[i] = newSingleIOStepRun(t, eng, c, "", Input{AdmittedInputKey: "in"}, dom, nil, nil)
		}
		rep, err := eng.EvaluateBatch(pending)
		if err != nil {
			t.Fatal(err)
		}
		// Expect 3 batches in deterministic first-appearance bucket order:
		// cfg-A: [a0,a1] (8q), [a2,a3] (8q); cfg-B: [b0,b1] (16q); singletons: b2, over.
		if len(rep.Batches) != 3 {
			t.Fatalf("got %d batches (%+v), want 3", len(rep.Batches), rep.Batches)
		}
		wantQ := []int{8, 8, 16}
		for i, wq := range wantQ {
			if rep.Batches[i].Questions != wq || rep.Batches[i].Size != 2 {
				t.Errorf("batch[%d] = %+v, want Size=2 Questions=%d", i, rep.Batches[i], wq)
			}
		}
		if s, b, _ := d.counts(); s != 2 || b != 3 {
			t.Fatalf("counts = (single=%d, batch=%d), want (2, 3)", s, b)
		}
		for _, r := range runs {
			if _, err := r.Resume(); err != nil {
				t.Fatal(err)
			}
		}
	})
}

// TestBatch_PreflightTooLargeSplits verifies A2 §10.7 and C2:
// pre-flight ErrBatchTooLarge makes 0 provider calls and 0 tracker charge,
// splits deterministically in scheduler order with distinct BatchIDs per half,
// and never split-retries after a post-I/O error.
func TestBatch_PreflightTooLargeSplits(t *testing.T) {
	t.Run("preflight_split_zero_charge_distinct_batch_ids", func(t *testing.T) {
		d := newFakeBatchDialect("fake_io", 32)
		var nowMu sync.Mutex
		cur := time.Date(2026, 11, 30, 15, 0, 0, 0, time.UTC)

		d.evalBatchFn = func(_ context.Context, req BatchRequest, _ Budget) (BatchResult, error) {
			if len(req.Items) > 2 {
				// Pre-flight rejection BEFORE any provider call; simulate clock advance to prove no charge.
				nowMu.Lock()
				cur = cur.Add(100 * time.Millisecond)
				nowMu.Unlock()
				return BatchResult{}, ErrBatchTooLarge
			}
			nowMu.Lock()
			cur = cur.Add(10 * time.Millisecond)
			nowMu.Unlock()
			items := make([]BatchItemResult, len(req.Items))
			for i, it := range req.Items {
				items[i] = BatchItemResult{
					QuestionIDs: it.QuestionIDs,
					AnsweredIDs: it.QuestionIDs,
					Decision:    Decision{Kind: KindJudgment, Detail: &fakeBatchDetail{SpecName: it.Compiled.ProgramID()}},
				}
			}
			return BatchResult{Items: items}, nil
		}

		eng := newTestBatchEngine(t, d)
		eng.SetBatchingEnabled(func() bool { return true })

		nowFn := func() time.Time {
			nowMu.Lock()
			defer nowMu.Unlock()
			return cur
		}
		tracker := NewBudgetTracker(1 * time.Second)
		dom := ChainDomains{
			Inline: Domain{Ctx: context.Background()},
			IO:     Domain{Ctx: context.Background(), Budget: Budget{MaxEvalTime: time.Second, Tracker: tracker, Now: nowFn}},
		}
		runs := make([]*ChainRun, 4)
		pending := make([]*PendingStep, 4)
		for i := 0; i < 4; i++ {
			c := compileFakeSpec(t, eng, "fake_io", KindJudgment, fakeBatchSpec{
				name: fmt.Sprintf("s%d", i), compatKey: "k", questions: 2, questionLimit: 16,
			})
			runs[i], pending[i] = newSingleIOStepRun(t, eng, c, "", Input{AdmittedInputKey: "in"}, dom, nil, nil)
		}

		rep, err := eng.EvaluateBatch(pending)
		if err != nil {
			t.Fatal(err)
		}
		// 1 rejected 4-item call + 2 accepted 2-item calls.
		if _, bCalls, pCalls := d.counts(); bCalls != 3 || pCalls != 2 {
			t.Fatalf("counts = (batchCalls=%d, providerCalls=%d), want (3, 2)", bCalls, pCalls)
		}
		if tracker.Spent() != 20*time.Millisecond {
			t.Fatalf("tracker spent = %v, want 20ms (0ms for rejected pre-flight)", tracker.Spent())
		}
		if len(rep.Batches) != 2 || rep.Batches[0].ID == rep.Batches[1].ID {
			t.Fatalf("expected 2 split batches with distinct IDs, got %+v", rep.Batches)
		}
		for _, r := range runs {
			if _, err := r.Resume(); err != nil {
				t.Fatal(err)
			}
			res, _ := r.Result()
			if res.Steps[0].Class != StepClassPass {
				t.Fatalf("expected pass after split, got %s", res.Steps[0].Class)
			}
		}
	})

	t.Run("no_split_retry_after_io_error", func(t *testing.T) {
		d := newFakeBatchDialect("fake_io", 32)
		d.evalBatchFn = func(_ context.Context, _ BatchRequest, _ Budget) (BatchResult, error) {
			return BatchResult{}, &FailedError{Reason: "provider_error"}
		}
		eng := newTestBatchEngine(t, d)
		eng.SetBatchingEnabled(func() bool { return true })
		dom := ChainDomains{
			Inline: Domain{Ctx: context.Background()},
			IO:     Domain{Ctx: context.Background(), Budget: Budget{MaxEvalTime: time.Second}},
		}
		c1 := compileFakeSpec(t, eng, "fake_io", KindJudgment, fakeBatchSpec{name: "a", compatKey: "k", questions: 2, questionLimit: 16})
		c2 := compileFakeSpec(t, eng, "fake_io", KindJudgment, fakeBatchSpec{name: "b", compatKey: "k", questions: 2, questionLimit: 16})
		r1, p1 := newSingleIOStepRun(t, eng, c1, "", Input{AdmittedInputKey: "in"}, dom, nil, nil)
		r2, p2 := newSingleIOStepRun(t, eng, c2, "", Input{AdmittedInputKey: "in"}, dom, nil, nil)

		if _, err := eng.EvaluateBatch([]*PendingStep{p1, p2}); err != nil {
			t.Fatal(err)
		}
		if s, b, _ := d.counts(); s != 0 || b != 1 {
			t.Fatalf("expected 1 batch call and 0 retries, got single=%d batch=%d", s, b)
		}
		for _, r := range []*ChainRun{r1, r2} {
			if _, err := r.Resume(); err != nil {
				t.Fatal(err)
			}
		}
	})
}

// TestBatch_GroupKeyCollapse verifies A2 §10.8:
// steps sharing a GroupKey collapse into one batch item (leader + cloned secondaries),
// BatchSummary.Size counts total member steps (including collapsed secondaries),
// and an incompatible GroupKey cluster still fails incompatible_group.
func TestBatch_GroupKeyCollapse(t *testing.T) {
	d := newFakeBatchDialect("fake_io", 16)
	eng := newTestBatchEngine(t, d)
	eng.SetBatchingEnabled(func() bool { return true })
	dom := ChainDomains{
		Inline: Domain{Ctx: context.Background()},
		IO:     Domain{Ctx: context.Background(), Budget: Budget{MaxEvalTime: time.Second}},
	}

	cA := compileFakeSpec(t, eng, "fake_io", KindJudgment, fakeBatchSpec{name: "specA", compatKey: "k", questions: 2, questionLimit: 16, evalID: "ea"})
	cB := compileFakeSpec(t, eng, "fake_io", KindJudgment, fakeBatchSpec{name: "specB", compatKey: "k", questions: 2, questionLimit: 16, evalID: "eb"})

	rA1, pA1 := newSingleIOStepRun(t, eng, cA, "gk-a", Input{AdmittedInputKey: "in"}, dom, nil, nil)
	rA2, pA2 := newSingleIOStepRun(t, eng, cA, "gk-a", Input{AdmittedInputKey: "in"}, dom, nil, nil)
	rB, pB := newSingleIOStepRun(t, eng, cB, "gk-b", Input{AdmittedInputKey: "in"}, dom, nil, nil)

	rep, err := eng.EvaluateBatch([]*PendingStep{pA1, pB, pA2})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Batches) != 1 {
		t.Fatalf("expected 1 batch, got %+v", rep.Batches)
	}
	// 2 distinct items (4 questions), 3 total member steps (including collapsed secondary pA2).
	if rep.Batches[0].Size != 3 || rep.Batches[0].Questions != 4 {
		t.Fatalf("summary = %+v, want Size=3 Questions=4", rep.Batches[0])
	}
	if len(d.batchReqs) != 1 || len(d.batchReqs[0].Items) != 2 {
		t.Fatalf("expected 2 wire items in BatchRequest, got %d", len(d.batchReqs[0].Items))
	}

	for _, r := range []*ChainRun{rA1, rA2, rB} {
		if _, err := r.Resume(); err != nil {
			t.Fatal(err)
		}
	}
	resA1, _ := rA1.Result()
	resA2, _ := rA2.Result()
	resB, _ := rB.Result()

	if resA1.Steps[0].GroupID == "" || resA1.Steps[0].GroupID != resA2.Steps[0].GroupID {
		t.Fatalf("expected matching non-empty GroupID for collapsed pair, got %q and %q", resA1.Steps[0].GroupID, resA2.Steps[0].GroupID)
	}
	if resB.Steps[0].GroupID != "" {
		t.Fatalf("expected empty GroupID for single-step item, got %q", resB.Steps[0].GroupID)
	}
	// Independent deep copy via CopyDetail.
	det1 := resA1.Steps[0].Judgment.Detail.(*fakeBatchDetail)
	det2 := resA2.Steps[0].Judgment.Detail.(*fakeBatchDetail)
	if det1 == det2 {
		t.Fatal("collapsed secondary shares Detail pointer with leader")
	}
	if !slices.Equal(det1.AnsweredID, []string{"q1", "q2"}) || !slices.Equal(det2.AnsweredID, []string{"q1", "q2"}) {
		t.Fatalf("demuxed ids mismatch: det1=%v det2=%v", det1.AnsweredID, det2.AnsweredID)
	}

	// Incompatible GroupKey cluster (different compiled specs sharing a GroupKey) fails incompatible_group.
	rBad1, pBad1 := newSingleIOStepRun(t, eng, cA, "gk-bad", Input{AdmittedInputKey: "in"}, dom, nil, nil)
	rBad2, pBad2 := newSingleIOStepRun(t, eng, cB, "gk-bad", Input{AdmittedInputKey: "in"}, dom, nil, nil)
	_, err = eng.EvaluateBatch([]*PendingStep{pBad1, pBad2})
	if err == nil {
		t.Fatal("expected incompatible_group error")
	}
	for _, r := range []*ChainRun{rBad1, rBad2} {
		if _, err := r.Resume(); err != nil {
			t.Fatal(err)
		}
		res, _ := r.Result()
		if res.Steps[0].Reason != ReasonIncompatibleGroup {
			t.Fatalf("got reason %q, want incompatible_group", res.Steps[0].Reason)
		}
	}
}

// TestBatch_NoAdmittedKeyNeverBatched verifies A2 §10.9.
func TestBatch_NoAdmittedKeyNeverBatched(t *testing.T) {
	d := newFakeBatchDialect("fake_io", 16)
	eng := newTestBatchEngine(t, d)
	eng.SetBatchingEnabled(func() bool { return true })
	dom := ChainDomains{
		Inline: Domain{Ctx: context.Background()},
		IO:     Domain{Ctx: context.Background(), Budget: Budget{MaxEvalTime: time.Second}},
	}
	c1 := compileFakeSpec(t, eng, "fake_io", KindJudgment, fakeBatchSpec{name: "a", compatKey: "k", questions: 2, questionLimit: 16})
	c2 := compileFakeSpec(t, eng, "fake_io", KindJudgment, fakeBatchSpec{name: "b", compatKey: "k", questions: 2, questionLimit: 16})
	r1, p1 := newSingleIOStepRun(t, eng, c1, "", Input{AdmittedInputKey: ""}, dom, nil, nil)
	r2, p2 := newSingleIOStepRun(t, eng, c2, "", Input{AdmittedInputKey: ""}, dom, nil, nil)

	rep, err := eng.EvaluateBatch([]*PendingStep{p1, p2})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Batches) != 0 {
		t.Fatalf("expected 0 batches for empty AdmittedInputKey, got %+v", rep.Batches)
	}
	if s, b, _ := d.counts(); s != 2 || b != 0 {
		t.Fatalf("counts = (single=%d, batch=%d), want (2, 0)", s, b)
	}
	for _, r := range []*ChainRun{r1, r2} {
		if _, err := r.Resume(); err != nil {
			t.Fatal(err)
		}
	}
}

// TestBatch_BlastRadius_ContentBlocked verifies A2 §10.11:
// a post-I/O content_blocked request failure fails every member atomically.
func TestBatch_BlastRadius_ContentBlocked(t *testing.T) {
	d := newFakeBatchDialect("fake_io", 16)
	d.evalBatchFn = func(_ context.Context, _ BatchRequest, _ Budget) (BatchResult, error) {
		return BatchResult{}, &FailedError{Reason: "content_blocked"}
	}
	eng := newTestBatchEngine(t, d)
	eng.SetBatchingEnabled(func() bool { return true })
	dom := ChainDomains{
		Inline: Domain{Ctx: context.Background()},
		IO:     Domain{Ctx: context.Background(), Budget: Budget{MaxEvalTime: time.Second}},
	}
	c1 := compileFakeSpec(t, eng, "fake_io", KindJudgment, fakeBatchSpec{name: "a", compatKey: "k", questions: 2, questionLimit: 16})
	c2 := compileFakeSpec(t, eng, "fake_io", KindJudgment, fakeBatchSpec{name: "b", compatKey: "k", questions: 2, questionLimit: 16})
	r1, p1 := newSingleIOStepRun(t, eng, c1, "", Input{AdmittedInputKey: "in"}, dom, nil, nil)
	r2, p2 := newSingleIOStepRun(t, eng, c2, "", Input{AdmittedInputKey: "in"}, dom, nil, nil)

	if _, err := eng.EvaluateBatch([]*PendingStep{p1, p2}); err != nil {
		t.Fatal(err)
	}
	for i, r := range []*ChainRun{r1, r2} {
		if _, err := r.Resume(); err != nil {
			t.Fatal(err)
		}
		res, _ := r.Result()
		if res.Steps[0].Class != StepClassFailed || res.Steps[0].Reason != "content_blocked" {
			t.Fatalf("member %d got (%s, %q), want (failed, content_blocked)", i, res.Steps[0].Class, res.Steps[0].Reason)
		}
	}
}

type fakeInlineDialect struct {
	name string
}

func (f *fakeInlineDialect) Name() string { return f.name }
func (f *fakeInlineDialect) Declares() Capabilities {
	return Capabilities{PerformsIO: false, ResultKinds: []Kind{KindFilter}}
}
func (f *fakeInlineDialect) Compile(_ context.Context, rule string, kind Kind, env EnvironmentRef) (Compiled, error) {
	return NewCompiled(env.Consumer, f.name, kind, rule == "true"), nil
}
func (f *fakeInlineDialect) Evaluate(_ context.Context, c Compiled, _ Input, _ Budget) (Decision, error) {
	return Decision{Kind: KindFilter, Bool: c.Rep().(bool)}, nil
}

// TestBatch_NoUnreachedQuestionDispatched verifies A2.1 §9.6:
// a step behind a failing inline guard is never reached and never dispatched.
func TestBatch_NoUnreachedQuestionDispatched(t *testing.T) {
	dIO := newFakeBatchDialect("fake_io", 16)
	dIn := &fakeInlineDialect{name: "fake_in"}
	eng := NewEngine()
	if err := eng.Register(dIO); err != nil {
		t.Fatal(err)
	}
	if err := eng.Register(dIn); err != nil {
		t.Fatal(err)
	}
	if err := eng.AllowConsumerDialects("policy", GrantIO("fake_io"), Grant("fake_in")); err != nil {
		t.Fatal(err)
	}
	eng.SetBatchingEnabled(func() bool { return true })

	dom := ChainDomains{
		Inline: Domain{Ctx: context.Background()},
		IO:     Domain{Ctx: context.Background(), Budget: Budget{MaxEvalTime: time.Second}},
	}
	guardFalse, _ := eng.Compile(context.Background(), "fake_in", "false", KindFilter, EnvironmentRef{Consumer: "policy"})
	guardTrue, _ := eng.Compile(context.Background(), "fake_in", "true", KindFilter, EnvironmentRef{Consumer: "policy"})
	io1 := compileFakeSpec(t, eng, "fake_io", KindJudgment, fakeBatchSpec{name: "unreached", compatKey: "k", questions: 2, questionLimit: 16})
	io2 := compileFakeSpec(t, eng, "fake_io", KindJudgment, fakeBatchSpec{name: "reached", compatKey: "k", questions: 2, questionLimit: 16})

	rUnreached, err := eng.NewChainRun(dom, Chain{Elements: []ChainElement{
		{Index: 0, Dialect: "fake_in", Kind: KindFilter, Compiled: guardFalse},
		{Index: 1, Dialect: "fake_io", Kind: KindJudgment, Compiled: io1},
	}}, Input{AdmittedInputKey: "in"}, ChainLimits{}, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	rReached, err := eng.NewChainRun(dom, Chain{Elements: []ChainElement{
		{Index: 0, Dialect: "fake_in", Kind: KindFilter, Compiled: guardTrue},
		{Index: 1, Dialect: "fake_io", Kind: KindJudgment, Compiled: io2},
	}}, Input{AdmittedInputKey: "in"}, ChainLimits{}, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	var roundPending []*PendingStep
	for _, r := range []*ChainRun{rUnreached, rReached} {
		for {
			_, p, done, err := r.Next()
			if err != nil {
				t.Fatal(err)
			}
			if done {
				break
			}
			if p != nil {
				roundPending = append(roundPending, p)
				break
			}
		}
	}
	if len(roundPending) != 1 {
		t.Fatalf("expected only 1 reached pending step, got %d", len(roundPending))
	}
	if _, err := eng.EvaluateBatch(roundPending); err != nil {
		t.Fatal(err)
	}
	if _, err := rReached.Resume(); err != nil {
		t.Fatal(err)
	}
	resUnreached, _ := rUnreached.Result()
	if !slices.Equal(resUnreached.Unexecuted, []int{1}) {
		t.Fatalf("unreached chain Unexecuted = %v, want [1]", resUnreached.Unexecuted)
	}
	if s, b, _ := dIO.counts(); s != 1 || b != 0 {
		t.Fatalf("expected 1 singleton call for reached step only, got single=%d batch=%d", s, b)
	}
}

// TestBatch_RaceClaimDispatch verifies C1 state-machine discipline under -race:
// Next/Resume while Dispatched return "step in flight", and concurrent
// termination during dispatch is race-free.
func TestBatch_RaceClaimDispatch(t *testing.T) {
	d := newFakeBatchDialect("fake_io", 16)
	entered := make(chan struct{})
	release := make(chan struct{})
	d.evalBatchFn = func(_ context.Context, req BatchRequest, _ Budget) (BatchResult, error) {
		close(entered)
		<-release
		items := make([]BatchItemResult, len(req.Items))
		for i, it := range req.Items {
			items[i] = BatchItemResult{
				QuestionIDs: it.QuestionIDs,
				AnsweredIDs: it.QuestionIDs,
				Decision:    Decision{Kind: KindJudgment, Detail: &fakeBatchDetail{SpecName: fmt.Sprintf("s%d", i)}},
			}
		}
		return BatchResult{Items: items}, nil
	}

	eng := newTestBatchEngine(t, d)
	eng.SetBatchingEnabled(func() bool { return true })
	dom := ChainDomains{
		Inline: Domain{Ctx: context.Background()},
		IO:     Domain{Ctx: context.Background(), Budget: Budget{MaxEvalTime: 2 * time.Second}},
	}
	c1 := compileFakeSpec(t, eng, "fake_io", KindJudgment, fakeBatchSpec{name: "a", compatKey: "k", questions: 2, questionLimit: 16})
	c2 := compileFakeSpec(t, eng, "fake_io", KindJudgment, fakeBatchSpec{name: "b", compatKey: "k", questions: 2, questionLimit: 16})
	r1, p1 := newSingleIOStepRun(t, eng, c1, "", Input{AdmittedInputKey: "in"}, dom, nil, nil)
	r2, p2 := newSingleIOStepRun(t, eng, c2, "", Input{AdmittedInputKey: "in"}, dom, nil, nil)

	doneCh := make(chan error, 1)
	go func() {
		_, err := eng.EvaluateBatch([]*PendingStep{p1, p2})
		doneCh <- err
	}()

	<-entered
	// Concurrent Next and Resume while Dispatched must return error without mutating state.
	if _, _, _, err := r1.Next(); err == nil {
		t.Error("Next while Dispatched succeeded, want error")
	}
	if _, err := r1.Resume(); err == nil {
		t.Error("Resume while Dispatched succeeded, want error")
	}
	if _, err := r2.Resume(); err == nil {
		t.Error("Resume on r2 while Dispatched succeeded, want error")
	}
	close(release)

	if err := <-doneCh; err != nil {
		t.Fatal(err)
	}
	for _, r := range []*ChainRun{r1, r2} {
		if _, err := r.Resume(); err != nil {
			t.Fatal(err)
		}
		res, _ := r.Result()
		if res.Steps[0].Class != StepClassPass {
			t.Fatalf("expected pass, got %s", res.Steps[0].Class)
		}
	}
}

// TestBatch_TraceProvenanceEncodeAndNoSpoof verifies engine-owned "batch"
// provenance encoding and anti-spoofing in chain_trace.go.
func TestBatch_TraceProvenanceEncodeAndNoSpoof(t *testing.T) {
	caps := Capabilities{
		PerformsIO:  true,
		TraceFields: []TraceField{{Name: "batch", Kind: TraceFieldID}, {Name: "model", Kind: TraceFieldID}},
	}
	// Even if a dialect declares a TraceField named "batch", filterValidProvenance strips it.
	filtered := filterValidProvenance(map[string]any{"batch": "spoofed", "model": "m1"}, caps)
	if _, exists := filtered[ProvenanceKeyBatch]; exists {
		t.Fatalf("dialect spoofed engine-owned batch provenance: %#v", filtered)
	}
	if filtered["model"] != "m1" {
		t.Fatalf("expected model=m1, got %#v", filtered)
	}

	// EncodeChainTrace accepts valid engine-owned batch provenance even with empty TraceFields.
	tr := ChainTrace{
		Elements: []ChainTraceElement{{
			Index:   0,
			Dialect: "d",
			Kind:    KindJudgment,
			Class:   StepClassPass,
			Provenance: map[string]any{
				ProvenanceKeyBatch: BatchSummary{ID: "bat-1", Size: 2, Questions: 4},
			},
		}},
	}
	enc, err := EncodeChainTrace(tr, map[string]Capabilities{"d": {}}, 0)
	if err != nil {
		t.Fatalf("EncodeChainTrace valid batch provenance failed: %v", err)
	}
	// Round-trip via JSON map[string]any also validates.
	var decoded ChainTrace
	if err := json.Unmarshal([]byte(enc), &decoded); err != nil {
		t.Fatal(err)
	}
	if _, err := EncodeChainTrace(decoded, map[string]Capabilities{"d": {}}, 0); err != nil {
		t.Fatalf("EncodeChainTrace round-tripped map[string]any failed: %v", err)
	}

	// Malformed batch provenance (extra key or invalid id) is rejected.
	bad := ChainTrace{
		Elements: []ChainTraceElement{{
			Index:   0,
			Dialect: "d",
			Kind:    KindJudgment,
			Class:   StepClassPass,
			Provenance: map[string]any{
				ProvenanceKeyBatch: map[string]any{"id": "bat-1", "size": 2, "questions": 4, "extra": "nope"},
			},
		}},
	}
	if _, err := EncodeChainTrace(bad, map[string]Capabilities{"d": {}}, 0); err == nil {
		t.Fatal("expected EncodeChainTrace to reject batch provenance with extra key")
	}
}

// TestBatch_DialectPanic_ChargesTrackerAndFailsAtomically verifies R1:
// a panicking BatchDialect mirrors evaluateCoreSafe by charging elapsed to the
// IO tracker once, failing all members atomically with ReasonEvalFailed, and
// attributing Elapsed to the first live member only.
func TestBatch_DialectPanic_ChargesTrackerAndFailsAtomically(t *testing.T) {
	d := newFakeBatchDialect("fake_io", 16)
	var nowMu sync.Mutex
	cur := time.Date(2026, 11, 30, 16, 0, 0, 0, time.UTC)
	d.evalBatchFn = func(_ context.Context, _ BatchRequest, _ Budget) (BatchResult, error) {
		nowMu.Lock()
		cur = cur.Add(30 * time.Millisecond)
		nowMu.Unlock()
		panic("SECRET_BATCH_PANIC_TEXT")
	}

	eng := newTestBatchEngine(t, d)
	eng.SetBatchingEnabled(func() bool { return true })

	nowFn := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return cur
	}
	tracker := NewBudgetTracker(1 * time.Second)
	dom := ChainDomains{
		Inline: Domain{Ctx: context.Background()},
		IO:     Domain{Ctx: context.Background(), Budget: Budget{MaxEvalTime: time.Second, Tracker: tracker, Now: nowFn}},
	}
	runs := make([]*ChainRun, 3)
	pending := make([]*PendingStep, 3)
	for i := 0; i < 3; i++ {
		c := compileFakeSpec(t, eng, "fake_io", KindJudgment, fakeBatchSpec{
			name: fmt.Sprintf("p%d", i), compatKey: "k", questions: 2, questionLimit: 16,
		})
		runs[i], pending[i] = newSingleIOStepRun(t, eng, c, "", Input{AdmittedInputKey: "in"}, dom, nil, nil)
	}

	rep, err := eng.EvaluateBatch(pending)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Batches) != 1 || rep.Batches[0].Size != 3 || rep.Batches[0].Questions != 6 {
		t.Fatalf("unexpected batch report: %+v", rep.Batches)
	}
	if tracker.Spent() != 30*time.Millisecond {
		t.Fatalf("tracker spent = %v, want 30ms", tracker.Spent())
	}
	for i, r := range runs {
		if _, err := r.Resume(); err != nil {
			t.Fatalf("Resume[%d]: %v", i, err)
		}
		res, tr := r.Result()
		st := res.Steps[0]
		if st.Class != StepClassFailed || st.Reason != ReasonEvalFailed {
			t.Errorf("member %d got (%s, %q), want (failed, eval_failed)", i, st.Class, st.Reason)
		}
		if i == 0 && st.Elapsed != 30*time.Millisecond {
			t.Errorf("leader Elapsed = %v, want 30ms", st.Elapsed)
		}
		if i > 0 && st.Elapsed != 0 {
			t.Errorf("non-leader %d Elapsed = %v, want 0", i, st.Elapsed)
		}
		if _, err := EncodeChainTrace(tr, map[string]Capabilities{"fake_io": d.Declares()}, 0); err != nil {
			t.Fatalf("EncodeChainTrace[%d]: %v", i, err)
		}
	}
}

// TestBatch_PreIOItemRemoval verifies triggers-arch's Finding 4 ruling (Part M):
// pre-I/O claim and admission failures remove ONLY the failing item (leader +
// collapsed same-GroupKey secondaries), re-assign q1..qN and BatchSummary over
// surviving items, set AttributedTo to the first surviving leader, and downgrade
// 1 survivor to the singleton/group path (no provenance.batch).
func TestBatch_PreIOItemRemoval(t *testing.T) {
	t.Run("a_claim_race_item_2_of_3", func(t *testing.T) {
		d := newFakeBatchDialect("fake_io", 16)
		eng := newTestBatchEngine(t, d)
		eng.SetBatchingEnabled(func() bool { return true })
		dom := ChainDomains{
			Inline: Domain{Ctx: context.Background()},
			IO:     Domain{Ctx: context.Background(), Budget: Budget{MaxEvalTime: time.Second}},
		}

		c1 := compileFakeSpec(t, eng, "fake_io", KindJudgment, fakeBatchSpec{name: "i1", compatKey: "k", questions: 2, questionLimit: 16, evalID: "e1"})
		c2 := compileFakeSpec(t, eng, "fake_io", KindJudgment, fakeBatchSpec{name: "i2", compatKey: "k", questions: 2, questionLimit: 16, evalID: "e2"})
		c3 := compileFakeSpec(t, eng, "fake_io", KindJudgment, fakeBatchSpec{name: "i3", compatKey: "k", questions: 2, questionLimit: 16, evalID: "e3"})

		r1, p1 := newSingleIOStepRun(t, eng, c1, "", Input{Payload: "rule1", AdmittedInputKey: "in"}, dom, nil, nil)
		r2, p2 := newSingleIOStepRun(t, eng, c2, "", Input{Payload: "rule2", AdmittedInputKey: "in"}, dom, nil, nil)
		r3, p3 := newSingleIOStepRun(t, eng, c3, "", Input{Payload: "rule3", AdmittedInputKey: "in"}, dom, nil, nil)

		units := eng.planBatches([]*PendingStep{p1, p2, p3})
		if len(units) != 1 || units[0].kind != unitBatch {
			t.Fatalf("expected 1 batch unit, got %+v", units)
		}

		// Simulate item 2 leaving Pending between planBatches and executeBatchUnit.
		r2.mu.Lock()
		p2.consumed = true
		r2.mu.Unlock()

		summaries, err := eng.executeBatchUnit(units[0])
		if err == nil {
			t.Fatal("expected non-nil claim error for item 2")
		}
		if len(summaries) != 1 || summaries[0].Size != 2 || summaries[0].Questions != 4 {
			t.Fatalf("summaries = %+v, want Size=2 Questions=4", summaries)
		}
		if len(d.batchReqs) != 1 || len(d.batchReqs[0].Items) != 2 {
			t.Fatalf("expected 1 batch request with 2 surviving items, got %d reqs", len(d.batchReqs))
		}
		if !slices.Equal(d.batchReqs[0].Items[0].QuestionIDs, []string{"q1", "q2"}) ||
			!slices.Equal(d.batchReqs[0].Items[1].QuestionIDs, []string{"q3", "q4"}) {
			t.Fatalf("non-contiguous q-ids after removal: %+v", d.batchReqs[0].Items)
		}
		if d.batchReqs[0].AttributedTo.Payload != "rule1" {
			t.Fatalf("AttributedTo = %v, want rule1", d.batchReqs[0].AttributedTo.Payload)
		}

		// Item 2 was terminated with invalid_completion; items 1 and 3 resume and pass.
		res2, _ := r2.Result()
		if !res2.Stopped || res2.Steps[0].Reason != ReasonInvalidCompletion {
			t.Fatalf("item 2 result = %+v, want Stopped + invalid_completion", res2)
		}
		for i, r := range []*ChainRun{r1, r3} {
			if _, err := r.Resume(); err != nil {
				t.Fatalf("Resume survivor %d: %v", i, err)
			}
			res, _ := r.Result()
			if res.Steps[0].Class != StepClassPass {
				t.Fatalf("survivor %d got %s, want pass", i, res.Steps[0].Class)
			}
		}
	})

	t.Run("b_admission_revoked_item_1_of_2", func(t *testing.T) {
		d := newFakeBatchDialect("fake_io", 16)
		eng := NewEngine()
		if err := eng.Register(d); err != nil {
			t.Fatal(err)
		}
		if err := eng.AllowConsumerDialects("policy", GrantIO("fake_io")); err != nil {
			t.Fatal(err)
		}
		eng.SetBatchingEnabled(func() bool { return true })

		dom := ChainDomains{
			Inline: Domain{Ctx: context.Background()},
			IO:     Domain{Ctx: context.Background(), Budget: Budget{MaxEvalTime: time.Second}},
		}
		c1 := NewCompiledWithIdentity("policy", "fake_io", KindJudgment, "spec:a", &fakeBatchSpec{name: "a", compatKey: "k", questions: 2, questionLimit: 16})
		c2 := NewCompiledWithIdentity("policy", "fake_io", KindJudgment, "spec:b", &fakeBatchSpec{name: "b", compatKey: "k", questions: 2, questionLimit: 16})

		r1, p1 := newSingleIOStepRun(t, eng, c1, "", Input{Payload: "ruleA", AdmittedInputKey: "in"}, dom, nil, nil)
		r2, p2 := newSingleIOStepRun(t, eng, c2, "", Input{Payload: "ruleB", AdmittedInputKey: "in"}, dom, nil, nil)

		units := eng.planBatches([]*PendingStep{p1, p2})
		if len(units) != 1 || units[0].kind != unitBatch {
			t.Fatalf("expected 1 batch unit, got %+v", units)
		}

		// Simulate per-item admission failure on item 1 only between planBatches and executeBatchUnit.
		p1.compiled = NewCompiledWithIdentity("policy_revoked", "fake_io", KindJudgment, "spec:a", &fakeBatchSpec{name: "a", compatKey: "k", questions: 2, questionLimit: 16})
		if err := eng.AllowConsumerDialects("policy_revoked"); err != nil {
			t.Fatal(err)
		}

		summaries, err := eng.executeBatchUnit(units[0])
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(summaries) != 0 {
			t.Fatalf("expected 0 batch summaries (1 survivor downgrades to singleton), got %+v", summaries)
		}
		if s, b, _ := d.counts(); s != 1 || b != 0 {
			t.Fatalf("counts = (single=%d, batch=%d), want (1, 0)", s, b)
		}

		if _, err := r1.Resume(); err != nil {
			t.Fatal(err)
		}
		res1, _ := r1.Result()
		if res1.Steps[0].Class != StepClassFailed || res1.Steps[0].Reason != ReasonDialectNotAllowed {
			t.Fatalf("revoked item 1 got (%s, %q), want (failed, dialect_not_allowed)", res1.Steps[0].Class, res1.Steps[0].Reason)
		}

		if _, err := r2.Resume(); err != nil {
			t.Fatal(err)
		}
		res2, tr2 := r2.Result()
		if res2.Steps[0].Class != StepClassPass {
			t.Fatalf("surviving item 2 got %s, want pass", res2.Steps[0].Class)
		}
		if _, hasBatch := tr2.Elements[0].Provenance[ProvenanceKeyBatch]; hasBatch {
			t.Fatal("surviving singleton item 2 must not carry provenance.batch")
		}
	})

	t.Run("c_group_item_secondary_claim_failure", func(t *testing.T) {
		d := newFakeBatchDialect("fake_io", 16)
		eng := newTestBatchEngine(t, d)
		eng.SetBatchingEnabled(func() bool { return true })
		dom := ChainDomains{
			Inline: Domain{Ctx: context.Background()},
			IO:     Domain{Ctx: context.Background(), Budget: Budget{MaxEvalTime: time.Second}},
		}

		cA := compileFakeSpec(t, eng, "fake_io", KindJudgment, fakeBatchSpec{name: "gA", compatKey: "k", questions: 2, questionLimit: 16})
		cB := compileFakeSpec(t, eng, "fake_io", KindJudgment, fakeBatchSpec{name: "gB", compatKey: "k", questions: 2, questionLimit: 16})
		cC := compileFakeSpec(t, eng, "fake_io", KindJudgment, fakeBatchSpec{name: "sC", compatKey: "k", questions: 2, questionLimit: 16})

		rA1, pA1 := newSingleIOStepRun(t, eng, cA, "gk-a", Input{Payload: "ruleA1", AdmittedInputKey: "in"}, dom, nil, nil)
		rA2, pA2 := newSingleIOStepRun(t, eng, cA, "gk-a", Input{Payload: "ruleA2", AdmittedInputKey: "in"}, dom, nil, nil)
		rB1, pB1 := newSingleIOStepRun(t, eng, cB, "gk-b", Input{Payload: "ruleB1", AdmittedInputKey: "in"}, dom, nil, nil)
		rB2, pB2 := newSingleIOStepRun(t, eng, cB, "gk-b", Input{Payload: "ruleB2", AdmittedInputKey: "in"}, dom, nil, nil)
		rC, pC := newSingleIOStepRun(t, eng, cC, "", Input{Payload: "ruleC", AdmittedInputKey: "in"}, dom, nil, nil)

		units := eng.planBatches([]*PendingStep{pA1, pA2, pB1, pB2, pC})
		if len(units) != 1 || units[0].kind != unitBatch {
			t.Fatalf("expected 1 batch unit, got %+v", units)
		}

		// Consume group A's secondary (pA2) between planBatches and executeBatchUnit.
		rA2.mu.Lock()
		pA2.consumed = true
		rA2.mu.Unlock()

		summaries, err := eng.executeBatchUnit(units[0])
		if err == nil {
			t.Fatal("expected non-nil claim error for pA2")
		}
		// Surviving items: group B (2 steps) + singleton C (1 step) -> Size=3, Questions=4.
		if len(summaries) != 1 || summaries[0].Size != 3 || summaries[0].Questions != 4 {
			t.Fatalf("summaries = %+v, want Size=3 Questions=4", summaries)
		}
		if len(d.batchReqs) != 1 || len(d.batchReqs[0].Items) != 2 {
			t.Fatalf("expected 1 batch req with 2 surviving items, got %+v", d.batchReqs)
		}
		if d.batchReqs[0].AttributedTo.Payload != "ruleB1" {
			t.Fatalf("AttributedTo = %v, want ruleB1 (first surviving leader)", d.batchReqs[0].AttributedTo.Payload)
		}
		if !slices.Equal(d.batchReqs[0].Items[0].QuestionIDs, []string{"q1", "q2"}) ||
			!slices.Equal(d.batchReqs[0].Items[1].QuestionIDs, []string{"q3", "q4"}) {
			t.Fatalf("non-contiguous q-ids: %+v", d.batchReqs[0].Items)
		}

		// Group A leader gets incompatible_group (already-claimed member of failed group item);
		// Group A secondary gets invalid_completion.
		if _, err := rA1.Resume(); err != nil {
			t.Fatal(err)
		}
		resA1, _ := rA1.Result()
		if resA1.Steps[0].Reason != ReasonIncompatibleGroup {
			t.Fatalf("pA1 reason = %q, want incompatible_group", resA1.Steps[0].Reason)
		}
		resA2, _ := rA2.Result()
		if !resA2.Stopped || resA2.Steps[0].Reason != ReasonInvalidCompletion {
			t.Fatalf("pA2 result = %+v, want Stopped + invalid_completion", resA2)
		}

		// Surviving members (pB1, pB2, pC) all pass.
		for i, r := range []*ChainRun{rB1, rB2, rC} {
			if _, err := r.Resume(); err != nil {
				t.Fatalf("Resume survivor %d: %v", i, err)
			}
			res, _ := r.Result()
			if res.Steps[0].Class != StepClassPass {
				t.Fatalf("survivor %d got %s, want pass", i, res.Steps[0].Class)
			}
		}
	})

	t.Run("d_pre_canceled_item_pruned_before_dispatch", func(t *testing.T) {
		// L-2: an item whose Inline.Ctx is already canceled before dispatch is
		// pruned via per-item removal (canceled, Elapsed 0, NO provenance.batch)
		// and its questions are NOT sent; survivors are renumbered q1..q4.
		d := newFakeBatchDialect("fake_io", 16)
		eng := newTestBatchEngine(t, d)
		eng.SetBatchingEnabled(func() bool { return true })
		ioCtx := context.Background()
		domLive := ChainDomains{
			Inline: Domain{Ctx: context.Background()},
			IO:     Domain{Ctx: ioCtx, Budget: Budget{MaxEvalTime: time.Second}},
		}
		canceledInline, cancel2 := context.WithCancel(context.Background())
		domCanceled := ChainDomains{
			Inline: Domain{Ctx: canceledInline},
			IO:     Domain{Ctx: ioCtx, Budget: Budget{MaxEvalTime: time.Second}},
		}

		c1 := compileFakeSpec(t, eng, "fake_io", KindJudgment, fakeBatchSpec{name: "s1", compatKey: "k", questions: 2, questionLimit: 16})
		c2 := compileFakeSpec(t, eng, "fake_io", KindJudgment, fakeBatchSpec{name: "s2", compatKey: "k", questions: 2, questionLimit: 16})
		c3 := compileFakeSpec(t, eng, "fake_io", KindJudgment, fakeBatchSpec{name: "s3", compatKey: "k", questions: 2, questionLimit: 16})

		r1, p1 := newSingleIOStepRun(t, eng, c1, "", Input{Payload: "rule1", AdmittedInputKey: "in"}, domLive, nil, nil)
		r2, p2 := newSingleIOStepRun(t, eng, c2, "", Input{Payload: "rule2", AdmittedInputKey: "in"}, domCanceled, nil, nil)
		r3, p3 := newSingleIOStepRun(t, eng, c3, "", Input{Payload: "rule3", AdmittedInputKey: "in"}, domLive, nil, nil)

		// Cancel item 2's Inline.Ctx before EvaluateBatch dispatches.
		cancel2()

		rep, err := eng.EvaluateBatch([]*PendingStep{p1, p2, p3})
		if err != nil {
			t.Fatal(err)
		}
		if len(rep.Batches) != 1 || rep.Batches[0].Size != 2 || rep.Batches[0].Questions != 4 {
			t.Fatalf("rep.Batches = %+v, want Size=2 Questions=4", rep.Batches)
		}
		if len(d.batchReqs) != 1 || len(d.batchReqs[0].Items) != 2 {
			t.Fatalf("expected 1 batch request with 2 items, got %+v", d.batchReqs)
		}
		if !slices.Equal(d.batchReqs[0].Items[0].QuestionIDs, []string{"q1", "q2"}) ||
			!slices.Equal(d.batchReqs[0].Items[1].QuestionIDs, []string{"q3", "q4"}) {
			t.Fatalf("survivors not renumbered contiguously: %+v", d.batchReqs[0].Items)
		}

		if _, err := r2.Resume(); err != nil {
			t.Fatal(err)
		}
		res2, tr2 := r2.Result()
		if res2.Steps[0].Class != StepClassCanceled || res2.Steps[0].Elapsed != 0 {
			t.Fatalf("pruned item 2 got (%s, elapsed=%v), want (canceled, 0)", res2.Steps[0].Class, res2.Steps[0].Elapsed)
		}
		if _, hasBatch := tr2.Elements[0].Provenance[ProvenanceKeyBatch]; hasBatch {
			t.Fatal("pruned pre-canceled item 2 must NOT carry provenance.batch")
		}
		for i, r := range []*ChainRun{r1, r3} {
			if _, err := r.Resume(); err != nil {
				t.Fatalf("Resume survivor %d: %v", i, err)
			}
			res, _ := r.Result()
			if res.Steps[0].Class != StepClassPass {
				t.Fatalf("survivor %d got %s, want pass", i, res.Steps[0].Class)
			}
		}
	})

	t.Run("e_interest_withdrawn_after_removal_terminating_survivors_cancels_ctx", func(t *testing.T) {
		// N4b: after an item is removed pre-I/O (claim/admission/pre-cancel), its
		// interest is withdrawn so terminating all surviving members mid-flight
		// cancels the shared batch evalCtx immediately.
		d := newFakeBatchDialect("fake_io", 16)
		entered := make(chan struct{})
		d.evalBatchFn = func(ctx context.Context, _ BatchRequest, _ Budget) (BatchResult, error) {
			close(entered)
			<-ctx.Done()
			return BatchResult{}, ctx.Err()
		}
		eng := NewEngine()
		if err := eng.Register(d); err != nil {
			t.Fatal(err)
		}
		if err := eng.AllowConsumerDialects("policy", GrantIO("fake_io")); err != nil {
			t.Fatal(err)
		}
		eng.SetBatchingEnabled(func() bool { return true })

		ioCtx := context.Background()
		ic1, cancel1 := context.WithCancel(context.Background())
		defer cancel1()
		ic2, cancel2 := context.WithCancel(context.Background())
		defer cancel2()
		ic3, cancel3 := context.WithCancel(context.Background())
		defer cancel3()

		c1 := NewCompiledWithIdentity("policy", "fake_io", KindJudgment, "spec:1", &fakeBatchSpec{name: "1", compatKey: "k", questions: 2, questionLimit: 16})
		c2 := NewCompiledWithIdentity("policy", "fake_io", KindJudgment, "spec:2", &fakeBatchSpec{name: "2", compatKey: "k", questions: 2, questionLimit: 16})
		c3 := NewCompiledWithIdentity("policy", "fake_io", KindJudgment, "spec:3", &fakeBatchSpec{name: "3", compatKey: "k", questions: 2, questionLimit: 16})

		r1, p1 := newSingleIOStepRun(t, eng, c1, "", Input{AdmittedInputKey: "in"}, ChainDomains{Inline: Domain{Ctx: ic1}, IO: Domain{Ctx: ioCtx, Budget: Budget{MaxEvalTime: 2 * time.Second}}}, nil, nil)
		r2, p2 := newSingleIOStepRun(t, eng, c2, "", Input{AdmittedInputKey: "in"}, ChainDomains{Inline: Domain{Ctx: ic2}, IO: Domain{Ctx: ioCtx, Budget: Budget{MaxEvalTime: 2 * time.Second}}}, nil, nil)
		r3, p3 := newSingleIOStepRun(t, eng, c3, "", Input{AdmittedInputKey: "in"}, ChainDomains{Inline: Domain{Ctx: ic3}, IO: Domain{Ctx: ioCtx, Budget: Budget{MaxEvalTime: 2 * time.Second}}}, nil, nil)

		// Pre-cancel item 2 so it is claimed, then pruned via L-2 and its interest withdrawn.
		cancel2()

		doneCh := make(chan error, 1)
		go func() {
			_, err := eng.EvaluateBatch([]*PendingStep{p1, p2, p3})
			doneCh <- err
		}()

		<-entered
		// Terminate both surviving runs via failInvalidCompletion (withdrawing their
		// registered interest on groupInterestCancel). If item 2's interest had NOT
		// been withdrawn, evalCtx would stay live until the 2s timeout.
		r1.failInvalidCompletion(p1, errors.New("terminated-1"))
		r3.failInvalidCompletion(p3, errors.New("terminated-3"))

		select {
		case err := <-doneCh:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(1 * time.Second):
			t.Fatal("batch evalCtx did not cancel when all surviving members withdrew interest")
		}
		if _, err := r2.Resume(); err != nil {
			t.Fatal(err)
		}
	})
}

// TestBatch_GuardErrorIDBounded verifies audit I-2:
// oversized or non-printable provider-supplied IDs are sanitized and truncated
// to at most 64 printable ASCII bytes plus "..." in guard error messages.
func TestBatch_GuardErrorIDBounded(t *testing.T) {
	raw := string(make([]byte, 120))
	longASCII := ""
	for i := 0; i < 100; i++ {
		longASCII += "a"
	}
	gotLong := truncateGuardID(longASCII)
	if len(gotLong) != 67 || gotLong[64:] != "..." {
		t.Fatalf("truncateGuardID(100x'a') = %q (len %d), want 64+'...'", gotLong, len(gotLong))
	}
	gotCtrl := truncateGuardID(raw)
	if len(gotCtrl) != 67 || gotCtrl[0] != '?' || gotCtrl[64:] != "..." {
		t.Fatalf("truncateGuardID(120xNUL) = %q, want 64x'?'+'...'", gotCtrl)
	}
}

// TestBatch_PerItemAttributedRequestFailure_Addendum4d verifies A2.1 §9 addendum 4d:
//   - all Err != nil && all AnsweredIDs empty passes through preserving singleton
//     reasons, distinct per-item errors/eval identities, BatchSummary,
//     provenance.batch, and a single tracker charge;
//   - one failed item (empty AnsweredIDs) among answered items fails whole batch
//     with malformed_response;
//   - all failed items where one has non-empty AnsweredIDs fails whole batch
//     with malformed_response.
func TestBatch_PerItemAttributedRequestFailure_Addendum4d(t *testing.T) {
	t.Run("all_failed_empty_answered_passes_through", func(t *testing.T) {
		d := newFakeBatchDialect("fake_io", 16)
		var nowMu sync.Mutex
		cur := time.Date(2026, 12, 1, 19, 0, 0, 0, time.UTC)

		errByItem := []*FailedError{
			{Reason: "unavailable", Cause: errors.New("eval-id-1")},
			{Reason: "unavailable", Cause: errors.New("eval-id-2")},
			{Reason: "unavailable", Cause: errors.New("eval-id-3")},
		}
		d.evalBatchFn = func(_ context.Context, req BatchRequest, _ Budget) (BatchResult, error) {
			nowMu.Lock()
			cur = cur.Add(15 * time.Millisecond)
			nowMu.Unlock()
			items := make([]BatchItemResult, len(req.Items))
			for i, it := range req.Items {
				items[i] = BatchItemResult{
					QuestionIDs: it.QuestionIDs,
					AnsweredIDs: nil,
					Err:         errByItem[i],
				}
			}
			return BatchResult{Items: items}, nil
		}

		eng := newTestBatchEngine(t, d)
		eng.SetBatchingEnabled(func() bool { return true })
		nowFn := func() time.Time {
			nowMu.Lock()
			defer nowMu.Unlock()
			return cur
		}
		tracker := NewBudgetTracker(1 * time.Second)
		dom := ChainDomains{
			Inline: Domain{Ctx: context.Background()},
			IO:     Domain{Ctx: context.Background(), Budget: Budget{MaxEvalTime: time.Second, Tracker: tracker, Now: nowFn}},
		}

		runs := make([]*ChainRun, 3)
		pending := make([]*PendingStep, 3)
		for i := 0; i < 3; i++ {
			c := compileFakeSpec(t, eng, "fake_io", KindJudgment, fakeBatchSpec{
				name: fmt.Sprintf("f%d", i), compatKey: "k", questions: 2, questionLimit: 16,
			})
			runs[i], pending[i] = newSingleIOStepRun(t, eng, c, "", Input{AdmittedInputKey: "in"}, dom, nil, nil)
		}

		rep, err := eng.EvaluateBatch(pending)
		if err != nil {
			t.Fatal(err)
		}
		if len(rep.Batches) != 1 || rep.Batches[0].Size != 3 || rep.Batches[0].Questions != 6 {
			t.Fatalf("rep.Batches = %+v, want Size=3 Questions=6", rep.Batches)
		}
		if tracker.Spent() != 15*time.Millisecond {
			t.Fatalf("tracker.Spent = %v, want 15ms (charged once)", tracker.Spent())
		}
		for i, r := range runs {
			if _, err := r.Resume(); err != nil {
				t.Fatal(err)
			}
			res, tr := r.Result()
			st := res.Steps[0]
			if st.Class != StepClassFailed || st.Reason != "unavailable" {
				t.Fatalf("member %d got (%s, %q), want (failed, unavailable)", i, st.Class, st.Reason)
			}
			if !errors.Is(st.Err, errByItem[i]) {
				t.Fatalf("member %d Err = %v, want distinct %v", i, st.Err, errByItem[i])
			}
			if _, ok := tr.Elements[0].Provenance[ProvenanceKeyBatch].(BatchSummary); !ok {
				t.Fatalf("member %d missing provenance.batch", i)
			}
		}
	})

	t.Run("one_failed_empty_among_answered_is_malformed", func(t *testing.T) {
		d := newFakeBatchDialect("fake_io", 16)
		d.evalBatchFn = func(_ context.Context, req BatchRequest, _ Budget) (BatchResult, error) {
			return BatchResult{Items: []BatchItemResult{
				{QuestionIDs: req.Items[0].QuestionIDs, AnsweredIDs: req.Items[0].QuestionIDs, Decision: Decision{Kind: KindJudgment}},
				{QuestionIDs: req.Items[1].QuestionIDs, AnsweredIDs: nil, Err: &FailedError{Reason: "unavailable"}},
			}}, nil
		}
		eng := newTestBatchEngine(t, d)
		eng.SetBatchingEnabled(func() bool { return true })
		dom := ChainDomains{Inline: Domain{Ctx: context.Background()}, IO: Domain{Ctx: context.Background(), Budget: Budget{MaxEvalTime: time.Second}}}
		c1 := compileFakeSpec(t, eng, "fake_io", KindJudgment, fakeBatchSpec{name: "a", compatKey: "k", questions: 2, questionLimit: 16})
		c2 := compileFakeSpec(t, eng, "fake_io", KindJudgment, fakeBatchSpec{name: "b", compatKey: "k", questions: 2, questionLimit: 16})
		r1, p1 := newSingleIOStepRun(t, eng, c1, "", Input{AdmittedInputKey: "in"}, dom, nil, nil)
		r2, p2 := newSingleIOStepRun(t, eng, c2, "", Input{AdmittedInputKey: "in"}, dom, nil, nil)

		if _, err := eng.EvaluateBatch([]*PendingStep{p1, p2}); err != nil {
			t.Fatal(err)
		}
		for i, r := range []*ChainRun{r1, r2} {
			if _, err := r.Resume(); err != nil {
				t.Fatal(err)
			}
			res, _ := r.Result()
			if res.Steps[0].Reason != ReasonMalformedResponse {
				t.Fatalf("member %d reason = %q, want malformed_response", i, res.Steps[0].Reason)
			}
		}
	})

	t.Run("all_failed_with_one_nonempty_answered_is_malformed", func(t *testing.T) {
		d := newFakeBatchDialect("fake_io", 16)
		d.evalBatchFn = func(_ context.Context, req BatchRequest, _ Budget) (BatchResult, error) {
			return BatchResult{Items: []BatchItemResult{
				{QuestionIDs: req.Items[0].QuestionIDs, AnsweredIDs: req.Items[0].QuestionIDs, Err: &FailedError{Reason: "unavailable"}},
				{QuestionIDs: req.Items[1].QuestionIDs, AnsweredIDs: nil, Err: &FailedError{Reason: "unavailable"}},
			}}, nil
		}
		eng := newTestBatchEngine(t, d)
		eng.SetBatchingEnabled(func() bool { return true })
		dom := ChainDomains{Inline: Domain{Ctx: context.Background()}, IO: Domain{Ctx: context.Background(), Budget: Budget{MaxEvalTime: time.Second}}}
		c1 := compileFakeSpec(t, eng, "fake_io", KindJudgment, fakeBatchSpec{name: "a", compatKey: "k", questions: 2, questionLimit: 16})
		c2 := compileFakeSpec(t, eng, "fake_io", KindJudgment, fakeBatchSpec{name: "b", compatKey: "k", questions: 2, questionLimit: 16})
		r1, p1 := newSingleIOStepRun(t, eng, c1, "", Input{AdmittedInputKey: "in"}, dom, nil, nil)
		r2, p2 := newSingleIOStepRun(t, eng, c2, "", Input{AdmittedInputKey: "in"}, dom, nil, nil)

		if _, err := eng.EvaluateBatch([]*PendingStep{p1, p2}); err != nil {
			t.Fatal(err)
		}
		for i, r := range []*ChainRun{r1, r2} {
			if _, err := r.Resume(); err != nil {
				t.Fatal(err)
			}
			res, _ := r.Result()
			if res.Steps[0].Reason != ReasonMalformedResponse {
				t.Fatalf("member %d reason = %q, want malformed_response", i, res.Steps[0].Reason)
			}
		}
	})
}
