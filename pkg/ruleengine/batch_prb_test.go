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
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/celengine"
)

// TestBatch_OffModeParallelism_OptionB pins Q1/O-5 Option (b): with batching
// OFF, Engine.EvaluateBatch executes N >= 2 independent units concurrently
// (max in-flight >= 2, synchronized via channel barrier with no sleeps).
func TestBatch_OffModeParallelism_OptionB(t *testing.T) {
	d := newFakeBatchDialect("fake_batch", 16)
	var inFlight atomic.Int32
	var maxInFlight atomic.Int32
	bothEntered := make(chan struct{})
	var enteredOnce atomic.Int32

	d.evalSingleFn = func(_ context.Context, c Compiled, _ Input, _ Budget) (Decision, error) {
		cur := inFlight.Add(1)
		for {
			prev := maxInFlight.Load()
			if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
		if enteredOnce.Add(1) == 2 {
			close(bothEntered)
		}
		select {
		case <-bothEntered:
		case <-time.After(2 * time.Second):
			inFlight.Add(-1)
			return Decision{}, errors.New("deadlock: independent units did not execute concurrently")
		}
		inFlight.Add(-1)
		return Decision{Kind: c.Kind(), Bool: true}, nil
	}

	eng := NewEngine()
	if err := eng.Register(d); err != nil {
		t.Fatal(err)
	}
	if err := eng.AllowConsumerDialects("policy", GrantIO("fake_batch")); err != nil {
		t.Fatal(err)
	}
	// Batching OFF (default nil).
	dom := ChainDomains{
		Inline: Domain{Ctx: context.Background()},
		IO:     Domain{Ctx: context.Background(), Budget: Budget{MaxEvalTime: 2 * time.Second}},
	}
	c1 := compileFakeSpec(t, eng, "fake_batch", KindJudgment, fakeBatchSpec{name: "s1", compatKey: "k1", questions: 1, verdictPass: true})
	c2 := compileFakeSpec(t, eng, "fake_batch", KindJudgment, fakeBatchSpec{name: "s2", compatKey: "k2", questions: 1, verdictPass: true})

	r1, p1 := newSingleIOStepRun(t, eng, c1, "gk-1", Input{AdmittedInputKey: "in-1"}, dom, nil, nil)
	r2, p2 := newSingleIOStepRun(t, eng, c2, "gk-2", Input{AdmittedInputKey: "in-2"}, dom, nil, nil)

	rep, err := eng.EvaluateBatch([]*PendingStep{p1, p2})
	if err != nil {
		t.Fatalf("EvaluateBatch error: %v", err)
	}
	if len(rep.Batches) != 0 || len(rep.Entries) != 0 {
		t.Fatalf("expected 0 batches when gate off, got %+v", rep)
	}
	if got := maxInFlight.Load(); got < 2 {
		t.Fatalf("expected max in-flight >= 2 for 2 independent units, got %d", got)
	}
	for i, r := range []*ChainRun{r1, r2} {
		if _, err := r.Resume(); err != nil {
			t.Fatalf("run %d Resume error: %v", i, err)
		}
		res, _ := r.Result()
		if res.Steps[0].Class != StepClassPass {
			t.Fatalf("run %d class=%s, want pass", i, res.Steps[0].Class)
		}
	}
}

// TestBatch_ConcurrentUnits_DeterministicReportAndErrorOrder pins Q1/O-5 Option (b):
// when unit 1 completes before unit 0 under concurrent execution, BatchReport.Batches
// and BatchReport.Entries preserve deterministic unit-index order [unit0, unit1].
func TestBatch_ConcurrentUnits_DeterministicReportAndErrorOrder(t *testing.T) {
	d := newFakeBatchDialect("fake_batch", 16)
	unit1Done := make(chan struct{})
	unit0Started := make(chan struct{})

	d.evalBatchFn = func(_ context.Context, req BatchRequest, _ Budget) (BatchResult, error) {
		firstSpec := req.Items[0].Compiled.Rep().(*fakeBatchSpec)
		if firstSpec.compatKey == "u0" {
			close(unit0Started)
			select {
			case <-unit1Done:
			case <-time.After(2 * time.Second):
				return BatchResult{}, errors.New("timed out waiting for unit 1")
			}
		} else {
			select {
			case <-unit0Started:
			case <-time.After(2 * time.Second):
				return BatchResult{}, errors.New("timed out waiting for unit 0")
			}
			defer close(unit1Done)
		}
		items := make([]BatchItemResult, len(req.Items))
		for i, it := range req.Items {
			items[i] = BatchItemResult{
				QuestionIDs: it.QuestionIDs,
				AnsweredIDs: it.QuestionIDs,
				Decision:    Decision{Kind: it.Compiled.Kind(), Bool: true},
			}
		}
		return BatchResult{Items: items}, nil
	}

	eng := NewEngine()
	if err := eng.Register(d); err != nil {
		t.Fatal(err)
	}
	if err := eng.AllowConsumerDialects("policy", GrantIO("fake_batch")); err != nil {
		t.Fatal(err)
	}
	eng.SetBatchingEnabled(func() bool { return true })

	dom := ChainDomains{
		Inline: Domain{Ctx: context.Background()},
		IO:     Domain{Ctx: context.Background(), Budget: Budget{MaxEvalTime: 2 * time.Second}},
	}
	// Unit 0: 2 items with 1 question each -> Questions = 2.
	// Unit 1: 2 items with 3 questions each -> Questions = 6.
	u0a := compileFakeSpec(t, eng, "fake_batch", KindJudgment, fakeBatchSpec{name: "u0a", compatKey: "u0", questions: 1, questionLimit: 16, verdictPass: true})
	u0b := compileFakeSpec(t, eng, "fake_batch", KindJudgment, fakeBatchSpec{name: "u0b", compatKey: "u0", questions: 1, questionLimit: 16, verdictPass: true})
	u1a := compileFakeSpec(t, eng, "fake_batch", KindJudgment, fakeBatchSpec{name: "u1a", compatKey: "u1", questions: 3, questionLimit: 16, verdictPass: true})
	u1b := compileFakeSpec(t, eng, "fake_batch", KindJudgment, fakeBatchSpec{name: "u1b", compatKey: "u1", questions: 3, questionLimit: 16, verdictPass: true})

	r0a, p0a := newSingleIOStepRun(t, eng, u0a, "", Input{AdmittedInputKey: "in-1"}, dom, nil, nil)
	r0b, p0b := newSingleIOStepRun(t, eng, u0b, "", Input{AdmittedInputKey: "in-1"}, dom, nil, nil)
	r1a, p1a := newSingleIOStepRun(t, eng, u1a, "", Input{AdmittedInputKey: "in-1"}, dom, nil, nil)
	r1b, p1b := newSingleIOStepRun(t, eng, u1b, "", Input{AdmittedInputKey: "in-1"}, dom, nil, nil)

	rep, err := eng.EvaluateBatch([]*PendingStep{p0a, p0b, p1a, p1b})
	if err != nil {
		t.Fatalf("EvaluateBatch error: %v", err)
	}
	if len(rep.Batches) != 2 || len(rep.Entries) != 2 {
		t.Fatalf("expected 2 batches and 2 entries, got batches=%d entries=%d", len(rep.Batches), len(rep.Entries))
	}
	// Even though unit 1 finished first, unit 0 (Questions=2) MUST precede unit 1 (Questions=6).
	if rep.Batches[0].Questions != 2 || rep.Batches[1].Questions != 6 {
		t.Fatalf("non-deterministic Batches order: got [%d, %d], want [2, 6]", rep.Batches[0].Questions, rep.Batches[1].Questions)
	}
	if rep.Entries[0].Summary != rep.Batches[0] || rep.Entries[1].Summary != rep.Batches[1] {
		t.Fatalf("Entries must mirror Batches in unit-index order: entries=%+v batches=%+v", rep.Entries, rep.Batches)
	}
	for _, entry := range rep.Entries {
		if entry.Dialect != "fake_batch" || entry.Outcome != BatchOutcomeOK {
			t.Fatalf("unexpected entry metadata: %+v", entry)
		}
	}
	for _, r := range []*ChainRun{r0a, r0b, r1a, r1b} {
		if _, err := r.Resume(); err != nil {
			t.Fatalf("Resume error: %v", err)
		}
	}
}

// TestBatch_ReportEntries_ClosedOutcomeSet pins Q2/O-7: closed Outcome tokens
// and accurate classification for ok, failed, malformed_response, canceled, budget.
func TestBatch_ReportEntries_ClosedOutcomeSet(t *testing.T) {
	wantClosed := []string{
		BatchOutcomeOK,
		BatchOutcomeFailed,
		BatchOutcomeMalformedResponse,
		BatchOutcomeCanceled,
		BatchOutcomeBudget,
	}
	gotClosed := AllBatchOutcomes()
	if !slices.Equal(gotClosed, wantClosed) {
		t.Fatalf("AllBatchOutcomes() = %v, want %v", gotClosed, wantClosed)
	}

	cases := []struct {
		name        string
		evalBatchFn func(ctx context.Context, req BatchRequest, budget Budget) (BatchResult, error)
		wantOutcome string
	}{
		{
			name: "ok",
			evalBatchFn: func(_ context.Context, req BatchRequest, _ Budget) (BatchResult, error) {
				items := make([]BatchItemResult, len(req.Items))
				for i, it := range req.Items {
					items[i] = BatchItemResult{
						QuestionIDs: it.QuestionIDs,
						AnsweredIDs: it.QuestionIDs,
						Decision:    Decision{Kind: it.Compiled.Kind(), Bool: true},
					}
				}
				return BatchResult{Items: items}, nil
			},
			wantOutcome: BatchOutcomeOK,
		},
		{
			name: "failed",
			evalBatchFn: func(_ context.Context, _ BatchRequest, _ Budget) (BatchResult, error) {
				return BatchResult{}, &FailedError{Reason: "unavailable"}
			},
			wantOutcome: BatchOutcomeFailed,
		},
		{
			name: "malformed_response",
			evalBatchFn: func(_ context.Context, _ BatchRequest, _ Budget) (BatchResult, error) {
				// Wrong item count triggers validateBatchResult -> malformed_response.
				return BatchResult{Items: nil}, nil
			},
			wantOutcome: BatchOutcomeMalformedResponse,
		},
		{
			name: "canceled",
			evalBatchFn: func(_ context.Context, _ BatchRequest, _ Budget) (BatchResult, error) {
				return BatchResult{}, context.Canceled
			},
			wantOutcome: BatchOutcomeCanceled,
		},
		{
			name: "canceled_failed_error_non_canceled_cause_S9",
			evalBatchFn: func(_ context.Context, _ BatchRequest, _ Budget) (BatchResult, error) {
				// Non-context.Canceled cause with ReasonCanceled pins the celengine.ReasonCanceled arm (S9).
				return BatchResult{}, &FailedError{Reason: celengine.ReasonCanceled, Cause: context.DeadlineExceeded}
			},
			wantOutcome: BatchOutcomeCanceled,
		},
		{
			name: "budget",
			evalBatchFn: func(_ context.Context, _ BatchRequest, _ Budget) (BatchResult, error) {
				return BatchResult{}, ErrBudgetExhausted
			},
			wantOutcome: BatchOutcomeBudget,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := newFakeBatchDialect("fake_batch", 16)
			d.evalBatchFn = tc.evalBatchFn
			eng := NewEngine()
			if err := eng.Register(d); err != nil {
				t.Fatal(err)
			}
			if err := eng.AllowConsumerDialects("policy", GrantIO("fake_batch")); err != nil {
				t.Fatal(err)
			}
			eng.SetBatchingEnabled(func() bool { return true })

			dom := ChainDomains{
				Inline: Domain{Ctx: context.Background()},
				IO:     Domain{Ctx: context.Background(), Budget: Budget{MaxEvalTime: 2 * time.Second}},
			}
			c1 := compileFakeSpec(t, eng, "fake_batch", KindJudgment, fakeBatchSpec{name: "c1", compatKey: "k", questions: 1, questionLimit: 16, verdictPass: true})
			c2 := compileFakeSpec(t, eng, "fake_batch", KindJudgment, fakeBatchSpec{name: "c2", compatKey: "k", questions: 1, questionLimit: 16, verdictPass: true})
			_, p1 := newSingleIOStepRun(t, eng, c1, "", Input{AdmittedInputKey: "in-1"}, dom, nil, nil)
			_, p2 := newSingleIOStepRun(t, eng, c2, "", Input{AdmittedInputKey: "in-1"}, dom, nil, nil)

			rep, err := eng.EvaluateBatch([]*PendingStep{p1, p2})
			if err != nil {
				t.Fatalf("EvaluateBatch error: %v", err)
			}
			if len(rep.Batches) != 1 || len(rep.Entries) != 1 {
				t.Fatalf("expected 1 batch & 1 entry, got %+v", rep)
			}
			entry := rep.Entries[0]
			if entry.Summary != rep.Batches[0] {
				t.Fatalf("entry.Summary=%+v != rep.Batches[0]=%+v", entry.Summary, rep.Batches[0])
			}
			if entry.Dialect != "fake_batch" {
				t.Fatalf("entry.Dialect=%q, want fake_batch", entry.Dialect)
			}
			if entry.Outcome != tc.wantOutcome {
				t.Fatalf("entry.Outcome=%q, want %q", entry.Outcome, tc.wantOutcome)
			}
			if !slices.Contains(gotClosed, entry.Outcome) {
				t.Fatalf("entry.Outcome %q not in closed set %v", entry.Outcome, gotClosed)
			}
		})
	}
}

// TestBatch_PredicatePanicRecoversToFalse_I4 pins Obligation 4 / I-4:
// a panicking SetBatchingEnabled predicate recovers to false (singleton path),
// makes 0 batch calls, and completes all steps cleanly.
func TestBatch_PredicatePanicRecoversToFalse_I4(t *testing.T) {
	d := newFakeBatchDialect("fake_batch", 16)
	eng := NewEngine()
	if err := eng.Register(d); err != nil {
		t.Fatal(err)
	}
	if err := eng.AllowConsumerDialects("policy", GrantIO("fake_batch")); err != nil {
		t.Fatal(err)
	}
	eng.SetBatchingEnabled(func() bool {
		panic("sensitive-predicate-panic-payload")
	})

	dom := ChainDomains{
		Inline: Domain{Ctx: context.Background()},
		IO:     Domain{Ctx: context.Background(), Budget: Budget{MaxEvalTime: 2 * time.Second}},
	}
	c1 := compileFakeSpec(t, eng, "fake_batch", KindJudgment, fakeBatchSpec{name: "c1", compatKey: "k", questions: 1, questionLimit: 16, verdictPass: true})
	c2 := compileFakeSpec(t, eng, "fake_batch", KindJudgment, fakeBatchSpec{name: "c2", compatKey: "k", questions: 1, questionLimit: 16, verdictPass: true})
	r1, p1 := newSingleIOStepRun(t, eng, c1, "", Input{AdmittedInputKey: "in-1"}, dom, nil, nil)
	r2, p2 := newSingleIOStepRun(t, eng, c2, "", Input{AdmittedInputKey: "in-1"}, dom, nil, nil)

	rep, err := eng.EvaluateBatch([]*PendingStep{p1, p2})
	if err != nil {
		t.Fatalf("EvaluateBatch error: %v", err)
	}
	if len(rep.Batches) != 0 || len(rep.Entries) != 0 {
		t.Fatalf("expected 0 batches after predicate panic, got %+v", rep)
	}
	d.mu.Lock()
	bc, sc := d.batchCalls, d.singleCalls
	d.mu.Unlock()
	if bc != 0 || sc != 2 {
		t.Fatalf("expected 0 batch calls and 2 single calls, got batch=%d single=%d", bc, sc)
	}
	for i, r := range []*ChainRun{r1, r2} {
		if _, err := r.Resume(); err != nil {
			t.Fatalf("run %d Resume error: %v", i, err)
		}
		res, _ := r.Result()
		if res.Steps[0].Class != StepClassPass {
			t.Fatalf("run %d class=%s, want pass", i, res.Steps[0].Class)
		}
	}
}

// TestBatch_ConcurrentUnits_LowestIndexError_S2 pins Q1/O-5 Option (b): when
// multiple concurrent units return distinguishable errors, EvaluateBatch
// deterministically returns the lowest-unit-index error (kills S2).
func TestBatch_ConcurrentUnits_LowestIndexError_S2(t *testing.T) {
	d := newFakeBatchDialect("fake_batch", 16)
	eng := NewEngine()
	if err := eng.Register(d); err != nil {
		t.Fatal(err)
	}
	if err := eng.AllowConsumerDialects("policy", GrantIO("fake_batch")); err != nil {
		t.Fatal(err)
	}
	dom := ChainDomains{
		Inline: Domain{Ctx: context.Background()},
		IO:     Domain{Ctx: context.Background(), Budget: Budget{MaxEvalTime: 2 * time.Second}},
	}
	c1 := compileFakeSpec(t, eng, "fake_batch", KindJudgment, fakeBatchSpec{name: "c1", compatKey: "k", questions: 1, questionLimit: 16, verdictPass: true})
	_, pConsumed := newSingleIOStepRun(t, eng, c1, "", Input{AdmittedInputKey: "in-1"}, dom, nil, nil)
	// Consume pConsumed so unit 0 fails with "completion token already used".
	if err := eng.EvaluatePending(pConsumed); err != nil {
		t.Fatalf("initial EvaluatePending error: %v", err)
	}
	// Unit 0: already-consumed PendingStep -> FailedError{Cause: "completion token already used"}.
	// Unit 1: nil PendingStep -> FailedError{Cause: "nil pending step"}.
	_, err := eng.EvaluateBatch([]*PendingStep{pConsumed, nil})
	if err == nil {
		t.Fatal("expected non-nil error from EvaluateBatch")
	}
	var fe *FailedError
	if !errors.As(err, &fe) || fe.Cause == nil {
		t.Fatalf("expected *FailedError with Cause, got %T (%v)", err, err)
	}
	if !strings.Contains(fe.Cause.Error(), "already") {
		t.Fatalf("expected lowest-index unit 0 error cause (already used), got: %v", fe.Cause)
	}
}
