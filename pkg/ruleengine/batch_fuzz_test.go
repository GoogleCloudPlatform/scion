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
	"fmt"
	"testing"
	"time"
)

// FuzzBatchPlanner_NeverMixesKeys verifies A2 §10.10:
// for any combination of pending steps, keys, IO domains, question counts, and
// limits, planBatches never mixes incompatible keys/domains in a batch, never
// exceeds effectiveN or MaxBatchQuestionsCeiling, never splits an item, and
// conserves every input step exactly once.
func FuzzBatchPlanner_NeverMixesKeys(f *testing.F) {
	f.Add([]byte{1, 0, 0, 2, 16, 1, 0, 0, 3, 16, 1, 1, 0, 4, 8})
	f.Add([]byte{0, 0, 0, 8, 32, 0, 0, 0, 8, 32, 0, 0, 0, 8, 32, 0, 0, 0, 8, 32, 0, 0, 0, 8, 32})
	f.Add([]byte{1, 2, 1, 5, 4, 1, 2, 1, 5, 4})

	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) < 5 {
			return
		}
		batchingOn := data[0]&1 == 1
		d := newFakeBatchDialect("fake_io", 64)
		eng := NewEngine()
		if err := eng.Register(d); err != nil {
			t.Fatal(err)
		}
		if err := eng.AllowConsumerDialects("policy", GrantIO("fake_io")); err != nil {
			t.Fatal(err)
		}
		if err := eng.AllowConsumerDialects("trigger", GrantIO("fake_io")); err != nil {
			t.Fatal(err)
		}
		eng.SetBatchingEnabled(func() bool { return batchingOn })

		type fuzzCtxKey struct{}
		ctxs := []context.Context{
			context.Background(),
			context.WithValue(context.Background(), fuzzCtxKey{}, 1),
		}
		trackers := []*BudgetTracker{nil, NewBudgetTracker(time.Second)}

		var pending []*PendingStep
		stepMeta := make(map[*PendingStep]struct {
			compatKey string
			admitted  string
			qLimit    int
			questions int
		})

		for off := 1; off+4 <= len(data) && len(pending) < 12; off += 4 {
			b0, b1, b2, b3 := data[off], data[off+1], data[off+2], data[off+3]
			compatKeys := []string{"", "kA", "kB"}
			admittedKeys := []string{"", "inA", "inB"}
			groupKeys := []string{"", "g1", "g2"}
			qLimits := []int{0, 4, 8, 16, 40}

			ck := compatKeys[int(b0)%len(compatKeys)]
			ak := admittedKeys[int(b0>>2)%len(admittedKeys)]
			gk := groupKeys[int(b0>>4)%len(groupKeys)]
			qCount := int(b1%10) + 1
			ql := qLimits[int(b2)%len(qLimits)]
			ctxIdx := int(b3) % len(ctxs)
			trIdx := int(b3>>1) % len(trackers)

			specName := fmt.Sprintf("s_%d_%d", off, b0)
			if gk != "" {
				// Share compiled spec for same groupKey when testing collapse.
				specName = "grp_" + gk
			}
			consumers := []string{"policy", "trigger"}
			consumer := consumers[int(b3>>2)%len(consumers)]
			sp := fakeBatchSpec{
				name:          specName,
				compatKey:     ck,
				questions:     qCount,
				questionLimit: ql,
			}
			c := NewCompiledWithIdentity(consumer, "fake_io", KindJudgment, "spec:"+sp.name, &sp)
			dom := ChainDomains{
				Inline: Domain{Ctx: context.Background()},
				IO:     Domain{Ctx: ctxs[ctxIdx], Budget: Budget{MaxEvalTime: time.Second, Tracker: trackers[trIdx]}},
			}
			run, err := eng.NewChainRun(dom, Chain{Elements: []ChainElement{{
				Index: 0, Dialect: "fake_io", Kind: KindJudgment, Compiled: c, GroupKey: gk,
			}}}, Input{AdmittedInputKey: ak}, ChainLimits{}, nil, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			_, p, done, err := run.Next()
			if err != nil || done || p == nil {
				t.Fatalf("unexpected Next: p=%v done=%v err=%v", p, done, err)
			}
			pending = append(pending, p)
			stepMeta[p] = struct {
				compatKey string
				admitted  string
				qLimit    int
				questions int
			}{ck, ak, ql, qCount}
		}

		units := eng.planBatches(pending)

		// Conservation of steps: every input step appears exactly once.
		seen := make(map[*PendingStep]int, len(pending))
		for _, u := range units {
			for _, it := range u.items {
				seen[it.leader]++
				for _, m := range it.members {
					seen[m]++
				}
			}
			if u.kind != unitBatch {
				continue
			}
			if !batchingOn {
				t.Fatal("produced unitBatch when batchingEnabled is false")
			}
			if len(u.items) < 2 {
				t.Fatalf("unitBatch has len(items)=%d < 2", len(u.items))
			}
			if u.effectiveN <= 0 || u.effectiveN > MaxBatchQuestionsCeiling {
				t.Fatalf("invalid effectiveN=%d", u.effectiveN)
			}
			first := u.items[0].leader
			firstMeta := stepMeta[first]
			totalQ := 0
			for _, it := range u.items {
				m := stepMeta[it.leader]
				if m.admitted == "" || it.leader.input.AdmittedInputKey == "" {
					t.Fatal("step with empty AdmittedInputKey admitted to batch")
				}
				if m.compatKey == "" || m.compatKey != firstMeta.compatKey {
					t.Fatalf("mixed compatKey in batch: %q vs %q", m.compatKey, firstMeta.compatKey)
				}
				if it.leader.admittedInputHash != first.admittedInputHash {
					t.Fatal("mixed admittedInputHash in batch")
				}
				if m.qLimit <= 0 {
					t.Fatalf("unattested item (qLimit=%d) admitted to batch", m.qLimit)
				}
				// I-3 & L-1: every item in a unitBatch must share Consumer() and effectiveN.
				if it.leader.compiled.Consumer() != first.compiled.Consumer() {
					t.Fatalf("mixed consumer in batch: %q vs %q", it.leader.compiled.Consumer(), first.compiled.Consumer())
				}
				itemEffN := min(MaxBatchQuestionsCeiling, d.caps.Batch.MaxQuestions, m.qLimit)
				if itemEffN != u.effectiveN {
					t.Fatalf("mixed effectiveN in batch: item=%d vs unit=%d", itemEffN, u.effectiveN)
				}
				it.leader.run.mu.Lock()
				itIO := it.leader.run.domains.IO
				it.leader.run.mu.Unlock()
				if !sameIODomain(u.ioDomain, itIO) {
					t.Fatal("mixed IO domain in batch")
				}
				totalQ += it.questions
			}
			if totalQ > u.effectiveN || totalQ > MaxBatchQuestionsCeiling {
				t.Fatalf("batch totalQ=%d exceeds effectiveN=%d / ceiling=%d", totalQ, u.effectiveN, MaxBatchQuestionsCeiling)
			}
		}
		if len(seen) != len(pending) {
			t.Fatalf("step count mismatch: planned=%d input=%d", len(seen), len(pending))
		}
		for _, p := range pending {
			if seen[p] != 1 {
				t.Fatalf("step appeared %d times, want 1", seen[p])
			}
		}
	})
}
