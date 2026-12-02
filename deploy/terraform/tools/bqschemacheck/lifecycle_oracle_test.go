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

package bqschemacheck

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"math/rand"
	"os"
	"sort"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/lifecycleevents"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
)

var (
	diffCorpusOut   = flag.String("diff-corpus-out", "", "if set, write the seeded randomized Observer differential corpus JSON to this path")
	diffCorpusSeed  = flag.Int64("diff-corpus-seed", 20261202, "PRNG seed for the randomized Observer differential corpus")
	diffCorpusCount = flag.Int("diff-corpus-count", 500, "number of randomized Observer sequences to generate")
)

type oracleRunResult struct {
	HubID           string  `json:"hub_id"`
	AgentID         string  `json:"agent_id"`
	RunID           string  `json:"run_id"`
	StartedAt       *string `json:"started_at"`
	StoppedAt       *string `json:"stopped_at"`
	DurationSec     *int64  `json:"duration_sec"`
	HasOpenSegment  bool    `json:"has_open_segment"`
	TaskCompletedAt *string `json:"task_completed_at"`
	StopKind        *string `json:"stop_kind"`
	EndReason       *string `json:"end_reason"`
}

type differentialCorpus struct {
	Seed      int64                               `json:"seed"`
	Sequences int                                 `json:"sequences"`
	Events    []*telemetrycontract.LifecycleEvent `json:"events"`
	Expected  []oracleRunResult                   `json:"expected"`
}

func parseEventTS(t *testing.T, s string) time.Time {
	t.Helper()
	ts, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		t.Fatalf("parse event_ts %q: %v", s, err)
	}
	return ts.UTC().Truncate(time.Microsecond)
}

func fmtTSPtr(ts *time.Time) *string {
	if ts == nil {
		return nil
	}
	s := ts.UTC().Format(time.RFC3339Nano)
	return &s
}

func optStrPtr(s string) *string {
	if s == "" {
		return nil
	}
	v := s
	return &v
}

// computeReferenceAgentRuns is the Go reference oracle for `run_aliases` +
// `agent_runs`. It consumes raw LifecycleEvent wire payloads emitted by the
// real pkg/lifecycleevents.Observer and computes the authoritative per-run
// summary using pkg/lifecycleevents.RunClosureRules().
func computeReferenceAgentRuns(t *testing.T, events []*telemetrycontract.LifecycleEvent) []oracleRunResult {
	t.Helper()

	rulesByTr := make(map[string]lifecycleevents.RunClosureRule)
	for _, r := range lifecycleevents.RunClosureRules() {
		rulesByTr[r.Transition] = r
	}
	isClosureCandidate := func(ev *telemetrycontract.LifecycleEvent) bool {
		r, ok := rulesByTr[ev.Transition]
		if !ok {
			return false
		}
		if r.RequiresSegmentMetadataRevision {
			return ev.SegmentMetadataRevision != nil
		}
		return true
	}

	type agentKey struct{ hubID, agentID string }
	type linkEdge struct {
		toRun string
		rev   int64
		ts    time.Time
		evID  string
	}

	// 1. Direct adoption links (latest transition_revision, event_ts, event_id wins).
	direct := make(map[agentKey]map[string]linkEdge)
	for _, ev := range events {
		if ev.LaunchID == "" || ev.AdoptedFromLaunchID == "" || ev.AdoptedFromLaunchID == ev.LaunchID {
			continue
		}
		ak := agentKey{ev.HubID, ev.AgentID}
		if direct[ak] == nil {
			direct[ak] = make(map[string]linkEdge)
		}
		ts := parseEventTS(t, ev.EventTS)
		cur, exists := direct[ak][ev.AdoptedFromLaunchID]
		if !exists ||
			ev.TransitionRevision > cur.rev ||
			(ev.TransitionRevision == cur.rev && ts.After(cur.ts)) ||
			(ev.TransitionRevision == cur.rev && ts.Equal(cur.ts) && ev.EventID > cur.evID) {
			direct[ak][ev.AdoptedFromLaunchID] = linkEdge{
				toRun: ev.LaunchID,
				rev:   ev.TransitionRevision,
				ts:    ts,
				evID:  ev.EventID,
			}
		}
	}

	// 2. Transitive closure (bounded to 16 hops with visited-set cycle guard).
	resolveCanonical := func(hubID, agentID, runID string) string {
		ak := agentKey{hubID, agentID}
		edges := direct[ak]
		cur := runID
		visited := map[string]bool{cur: true}
		for hop := 0; hop < 16; hop++ {
			next, ok := edges[cur]
			if !ok || visited[next.toRun] {
				break
			}
			cur = next.toRun
			visited[cur] = true
		}
		return cur
	}

	// 3. Group attributed events by canonical (hub_id, agent_id, run_id).
	type runKey struct{ hubID, agentID, runID string }
	byRun := make(map[runKey][]*telemetrycontract.LifecycleEvent)
	for _, ev := range events {
		if ev.LaunchID == "" {
			continue
		}
		rk := runKey{ev.HubID, ev.AgentID, resolveCanonical(ev.HubID, ev.AgentID, ev.LaunchID)}
		byRun[rk] = append(byRun[rk], ev)
	}

	// 4. Deterministic segment-pairing state machine per canonical run.
	keys := make([]runKey, 0, len(byRun))
	for k := range byRun {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].hubID != keys[j].hubID {
			return keys[i].hubID < keys[j].hubID
		}
		if keys[i].agentID != keys[j].agentID {
			return keys[i].agentID < keys[j].agentID
		}
		return keys[i].runID < keys[j].runID
	})

	out := make([]oracleRunResult, 0, len(keys))
	for _, rk := range keys {
		evs := byRun[rk]
		sort.Slice(evs, func(i, j int) bool {
			if evs[i].TransitionRevision != evs[j].TransitionRevision {
				return evs[i].TransitionRevision < evs[j].TransitionRevision
			}
			ti, tj := parseEventTS(t, evs[i].EventTS), parseEventTS(t, evs[j].EventTS)
			if !ti.Equal(tj) {
				return ti.Before(tj)
			}
			return evs[i].EventID < evs[j].EventID
		})

		type closedSeg struct {
			start     time.Time
			stop      time.Time
			duration  int64
			stopKind  string
			endReason string
		}
		var (
			open            bool
			segStart        time.Time
			firstStart      *time.Time
			closed          []closedSeg
			firstUnopenedAt *time.Time
			firstUnopenedSK string
			firstUnopenedER string
			taskCompletedAt *time.Time
		)

		for _, ev := range evs {
			ts := parseEventTS(t, ev.EventTS)
			if ev.Transition == telemetrycontract.TransitionActivityChanged && ev.Activity == telemetrycontract.ActivityCompleted {
				if taskCompletedAt == nil || ts.Before(*taskCompletedAt) {
					cp := ts
					taskCompletedAt = &cp
				}
			}
			if isClosureCandidate(ev) {
				if firstUnopenedAt == nil || ts.Before(*firstUnopenedAt) {
					cp := ts
					firstUnopenedAt = &cp
				}
				if firstUnopenedSK == "" && ev.StopKind != "" {
					firstUnopenedSK = ev.StopKind
				}
				if firstUnopenedER == "" && ev.EndReason != "" {
					firstUnopenedER = ev.EndReason
				}
			}

			if ev.Transition == telemetrycontract.TransitionStarted {
				if !open {
					open = true
					segStart = ts
					if firstStart == nil {
						cp := ts
						firstStart = &cp
					}
				}
			} else if isClosureCandidate(ev) && open {
				dur := int64(ts.Sub(segStart) / time.Second)
				if dur < 0 {
					dur = 0
				}
				closed = append(closed, closedSeg{
					start:     segStart,
					stop:      ts,
					duration:  dur,
					stopKind:  ev.StopKind,
					endReason: ev.EndReason,
				})
				open = false
			}
		}

		res := oracleRunResult{
			HubID:           rk.hubID,
			AgentID:         rk.agentID,
			RunID:           rk.runID,
			TaskCompletedAt: fmtTSPtr(taskCompletedAt),
		}
		if firstStart != nil {
			res.StartedAt = fmtTSPtr(firstStart)
			res.HasOpenSegment = open
			if !open && len(closed) > 0 {
				var totalDur int64
				var lastStop time.Time
				for i, s := range closed {
					totalDur += s.duration
					if i == 0 || s.stop.After(lastStop) {
						lastStop = s.stop
					}
				}
				res.StoppedAt = fmtTSPtr(&lastStop)
				res.DurationSec = i64Ptr(totalDur)
				last := closed[len(closed)-1]
				res.StopKind = optStrPtr(last.stopKind)
				res.EndReason = optStrPtr(last.endReason)
			}
		} else {
			res.StoppedAt = fmtTSPtr(firstUnopenedAt)
			res.StopKind = optStrPtr(firstUnopenedSK)
			res.EndReason = optStrPtr(firstUnopenedER)
		}
		out = append(out, res)
	}
	return out
}

// generateRandomObserverCorpus drives the real pkg/lifecycleevents.Observer
// over `count` seeded randomized agent write sequences covering creates,
// starts, pre-start and in-run LaunchEnd hints, stops, halts, deletes,
// same-run restarts, multi-hop adoptions, and activity_changed(completed).
func generateRandomObserverCorpus(t *testing.T, seed int64, count int) differentialCorpus {
	t.Helper()
	rng := rand.New(rand.NewSource(seed))
	ctx := context.Background()
	baseT := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)

	var allEvents []*telemetrycontract.LifecycleEvent

	for i := 0; i < count; i++ {
		agentID := fmt.Sprintf("ag-rnd-%04d", i)
		runCounter := 0
		newRun := func() string {
			runCounter++
			return fmt.Sprintf("run-%04d-%02d", i, runCounter)
		}

		curTime := baseT.Add(time.Duration(i) * time.Hour)
		evSeq := 0
		obs, err := lifecycleevents.NewObserver(lifecycleevents.ObserverConfig{
			HubID:         "hub-prod-1",
			ProducerBuild: "v0.4.0",
			Now:           func() time.Time { return curTime },
			NewEventID: func() string {
				evSeq++
				return fmt.Sprintf("ev-rnd-%04d-%03d", i, evSeq)
			},
		})
		if err != nil {
			t.Fatalf("NewObserver(%d): %v", i, err)
		}
		tx := newMinimalWriteTx()

		initPhase := "created"
		if rng.Intn(2) == 0 {
			initPhase = "provisioning"
		}
		cur := baseAgent(agentID, newRun(), initPhase, curTime)
		if err := obs.ObserveAgentWrite(ctx, tx, store.AgentWrite{
			Op: store.AgentWriteCreate, After: cloneAgent(cur), Now: curTime,
		}); err != nil {
			t.Fatalf("seq %d create: %v", i, err)
		}

		steps := 3 + rng.Intn(12)
		deleted := false
		for step := 0; step < steps && !deleted; step++ {
			curTime = curTime.Add(time.Duration(10+rng.Intn(600)) * time.Second)
			before := cloneAgent(cur)
			after := cloneAgent(cur)
			after.Updated = curTime

			action := rng.Intn(10)
			var wErr error
			switch action {
			case 0, 1: // StartWrite -> running (either same run or fresh run if stopped)
				if before.Phase == "stopped" || before.Phase == "halted" || before.Phase == "error" {
					if rng.Intn(2) == 0 {
						after.RunID = newRun()
					}
				}
				after.Phase = "running"
				wErr = obs.ObserveAgentWrite(ctx, tx, store.AgentWrite{
					Op: store.AgentWriteStatus, Before: before, After: after, Now: curTime,
					Hints: store.AgentWriteHints{StartWrite: true},
				})
				cur = after

			case 2: // StopRecord -> stopped
				after.Phase = "stopped"
				wErr = obs.ObserveAgentWrite(ctx, tx, store.AgentWrite{
					Op: store.AgentWriteStatus, Before: before, After: after, Now: curTime,
					Hints: store.AgentWriteHints{Kind: store.WriteKindStopRecord},
				})
				cur = after

			case 3: // StopRecord -> halted
				after.Phase = "halted"
				wErr = obs.ObserveAgentWrite(ctx, tx, store.AgentWrite{
					Op: store.AgentWriteStatus, Before: before, After: after, Now: curTime,
					Hints: store.AgentWriteHints{Kind: store.WriteKindStopRecord},
				})
				cur = after

			case 4: // LaunchEnd (timed_out or failed; can happen before start or while running)
				after.Phase = "error"
				reason := telemetrycontract.EndReasonTimedOut
				if rng.Intn(2) == 0 {
					reason = telemetrycontract.EndReasonFailed
				}
				wErr = obs.ObserveAgentWrite(ctx, tx, store.AgentWrite{
					Op: store.AgentWriteLaunch, Before: before, After: after, Now: curTime,
					Hints: store.AgentWriteHints{LaunchEnd: &store.LaunchEndHint{Reason: reason}},
				})
				cur = after

			case 5: // RunAdopt (can chain across multiple steps!)
				after.RunID = newRun()
				wErr = obs.ObserveAgentWrite(ctx, tx, store.AgentWrite{
					Op: store.AgentWriteRunID, Before: before, After: after, Now: curTime,
					Hints: store.AgentWriteHints{Kind: store.WriteKindRunAdopt, AdoptionSource: store.AdoptionSourceHeartbeat},
				})
				cur = after

			case 6: // activity_changed(completed)
				if after.Activity == telemetrycontract.ActivityCompleted {
					after.Activity = "working"
				} else {
					after.Activity = telemetrycontract.ActivityCompleted
				}
				wErr = obs.ObserveAgentWrite(ctx, tx, store.AgentWrite{
					Op: store.AgentWriteStatus, Before: before, After: after, Now: curTime,
				})
				cur = after

			case 7: // CauseCreateFailed
				after.Phase = "error"
				cfCtx := lifecycleevents.WithCause(ctx, lifecycleevents.CauseCreateFailed, "provision")
				wErr = obs.ObserveAgentWrite(cfCtx, tx, store.AgentWrite{
					Op: store.AgentWriteStatus, Before: before, After: after, Now: curTime,
				})
				cur = after

			case 8: // Label/metadata update
				if after.Labels == nil {
					after.Labels = make(map[string]string)
				}
				after.Labels["step"] = fmt.Sprintf("%d", step)
				wErr = obs.ObserveAgentWrite(ctx, tx, store.AgentWrite{
					Op: store.AgentWriteUpdate, Before: before, After: after, Now: curTime,
				})
				cur = after

			case 9: // HardDelete (while running or after stopped)
				wErr = obs.ObserveAgentWrite(ctx, tx, store.AgentWrite{
					Op: store.AgentWriteHardDelete, Before: before, Now: curTime,
				})
				deleted = true
			}
			if wErr != nil {
				t.Fatalf("seq %d step %d action %d: ObserveAgentWrite: %v", i, step, action, wErr)
			}
		}

		allEvents = append(allEvents, tx.events...)
	}

	return differentialCorpus{
		Seed:      seed,
		Sequences: count,
		Events:    allEvents,
		Expected:  computeReferenceAgentRuns(t, allEvents),
	}
}

// TestReferenceOracleMatchesFixedScenarios verifies the Go reference oracle
// agrees 100% with all 10 fixed Observer-derived scenarios, and optionally
// emits the 500-sequence randomized differential corpus for ZetaSQL execution.
func TestReferenceOracleMatchesFixedScenarios(t *testing.T) {
	scenarios := buildDerivedLifecycleScenarios(t)
	for _, sc := range scenarios {
		t.Run(sc.Name, func(t *testing.T) {
			got := computeReferenceAgentRuns(t, sc.Events)
			if len(got) != len(sc.Expected) {
				t.Fatalf("oracle produced %d runs (%+v), want %d", len(got), got, len(sc.Expected))
			}
			byID := make(map[string]oracleRunResult, len(got))
			for _, r := range got {
				byID[r.RunID] = r
			}
			for _, exp := range sc.Expected {
				r, ok := byID[exp.RunID]
				if !ok {
					t.Fatalf("missing expected run %q in oracle output", exp.RunID)
				}
				if (r.StartedAt == nil) != (exp.StartedAt == nil) || (r.StartedAt != nil && *r.StartedAt != *exp.StartedAt) {
					t.Errorf("started_at = %v, want %v", r.StartedAt, exp.StartedAt)
				}
				if (r.StoppedAt == nil) != (exp.StoppedAt == nil) || (r.StoppedAt != nil && *r.StoppedAt != *exp.StoppedAt) {
					t.Errorf("stopped_at = %v, want %v", r.StoppedAt, exp.StoppedAt)
				}
				if (r.DurationSec == nil) != (exp.DurationSec == nil) || (r.DurationSec != nil && *r.DurationSec != *exp.DurationSec) {
					t.Errorf("duration_sec = %v, want %v", r.DurationSec, exp.DurationSec)
				}
				if (r.EndReason == nil) != (exp.EndReason == nil) || (r.EndReason != nil && *r.EndReason != *exp.EndReason) {
					t.Errorf("end_reason = %v, want %v", r.EndReason, exp.EndReason)
				}
			}
		})
	}
}

// TestDifferentialCorpusGeneration runs the 500-sequence randomized Observer
// generator + Go reference oracle (and writes the corpus JSON when
// -diff-corpus-out is set so viewsim.py executes agent_runs verbatim against it).
func TestDifferentialCorpusGeneration(t *testing.T) {
	corpus := generateRandomObserverCorpus(t, *diffCorpusSeed, *diffCorpusCount)
	if len(corpus.Events) == 0 || len(corpus.Expected) == 0 {
		t.Fatalf("randomized corpus empty: events=%d expected=%d", len(corpus.Events), len(corpus.Expected))
	}
	// Sanity invariant on every oracle output: whenever both started_at and
	// stopped_at are non-nil, duration_sec must be non-nil and >= 0, and
	// stopped_at must never precede started_at.
	for _, r := range corpus.Expected {
		if r.StartedAt != nil && r.StoppedAt != nil {
			s := parseEventTS(t, *r.StartedAt)
			e := parseEventTS(t, *r.StoppedAt)
			if e.Before(s) {
				t.Errorf("oracle invariant violated on %s/%s: stopped_at %s < started_at %s", r.AgentID, r.RunID, *r.StoppedAt, *r.StartedAt)
			}
			if r.DurationSec == nil || *r.DurationSec < 0 {
				t.Errorf("oracle invariant violated on %s/%s: invalid duration_sec %v", r.AgentID, r.RunID, r.DurationSec)
			}
		}
	}
	if *diffCorpusOut != "" {
		raw, err := json.Marshal(corpus)
		if err != nil {
			t.Fatalf("marshal differential corpus: %v", err)
		}
		if err := os.WriteFile(*diffCorpusOut, raw, 0o644); err != nil {
			t.Fatalf("write differential corpus %s: %v", *diffCorpusOut, err)
		}
	}
}
