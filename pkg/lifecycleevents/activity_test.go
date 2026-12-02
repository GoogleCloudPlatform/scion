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

package lifecycleevents

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	tc "github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetryemit"
)

func TestDeriveActivityChanged(t *testing.T) {
	openRun := CursorFacts{
		Exists:             true,
		FingerprintMatches: true,
		OpenRun:            "r1",
		Run:                store.LifecycleRunState{OpenRun: "r1", OpenRunGeneration: "1", OpenRunMetadataRevision: 1},
		Digest:             "d1",
	}
	runningFacts := func(beforeAct, afterAct string) Facts {
		return Facts{
			Op:               store.AgentWriteStatus,
			HasBefore:        true,
			BeforeLive:       true,
			HasAfter:         true,
			Cursor:           openRun,
			BeforePhase:      string(state.PhaseRunning),
			AfterPhase:       string(state.PhaseRunning),
			BeforeActivity:   beforeAct,
			AfterActivity:    afterAct,
			BeforeRunID:      "r1",
			AfterRunID:       "r1",
			BeforeGeneration: 1,
			AfterGeneration:  1,
			BeforeDigest:     "d1",
			AfterDigest:      "d1",
		}
	}

	t.Run("running working to completed emits activity_changed", func(t *testing.T) {
		p := Derive(runningFacts(string(state.ActivityWorking), string(state.ActivityCompleted)))
		if len(p.Events) != 1 {
			t.Fatalf("got %d events (%+v), want 1", len(p.Events), p.Events)
		}
		ev := p.Events[0]
		if ev.Transition != tc.TransitionActivityChanged || ev.Row != RowAfter ||
			ev.Activity != string(state.ActivityCompleted) || ev.PreviousActivity != string(state.ActivityWorking) {
			t.Errorf("unexpected planned event: %+v", ev)
		}
	})

	t.Run("running empty to completed emits activity_changed without previous", func(t *testing.T) {
		p := Derive(runningFacts("", string(state.ActivityCompleted)))
		if len(p.Events) != 1 {
			t.Fatalf("got %d events (%+v), want 1", len(p.Events), p.Events)
		}
		ev := p.Events[0]
		if ev.Transition != tc.TransitionActivityChanged || ev.Activity != string(state.ActivityCompleted) || ev.PreviousActivity != "" {
			t.Errorf("unexpected planned event: %+v", ev)
		}
	})

	t.Run("free-text prior activity omits previous_activity", func(t *testing.T) {
		p := Derive(runningFacts("free text status note", string(state.ActivityCompleted)))
		if len(p.Events) != 1 {
			t.Fatalf("got %d events (%+v), want 1", len(p.Events), p.Events)
		}
		ev := p.Events[0]
		if ev.Transition != tc.TransitionActivityChanged || ev.Activity != tc.ActivityCompleted || ev.PreviousActivity != "" {
			t.Errorf("unexpected planned event: %+v", ev)
		}
	})

	t.Run("unchanged completed emits nothing", func(t *testing.T) {
		p := Derive(runningFacts(string(state.ActivityCompleted), string(state.ActivityCompleted)))
		if len(p.Events) != 0 {
			t.Errorf("got %d events (%+v), want 0", len(p.Events), p.Events)
		}
	})

	t.Run("non-emitted activity churn emits nothing", func(t *testing.T) {
		pairs := [][2]state.Activity{
			{state.ActivityInitializing, state.ActivityWorking},
			{state.ActivityWorking, state.ActivityThinking},
			{state.ActivityThinking, state.ActivityExecuting},
			{state.ActivityExecuting, state.ActivityWorking},
			{state.ActivityWorking, state.ActivityWaitingForInput},
			{state.ActivityWorking, state.ActivityIdle},
			{state.ActivityIdle, state.ActivityWorking},
			{state.ActivityWorking, state.ActivityBlocked},
			{state.ActivityWorking, state.ActivityStalled},
			{state.ActivityCompleted, state.ActivityWorking},
			{state.ActivityCompleted, state.ActivityIdle},
		}
		for _, pair := range pairs {
			p := Derive(runningFacts(string(pair[0]), string(pair[1])))
			if len(p.Events) != 0 {
				t.Errorf("%s -> %s: got %d events (%+v), want 0", pair[0], pair[1], len(p.Events), p.Events)
			}
		}
	})

	t.Run("non-running phases never emit activity_changed", func(t *testing.T) {
		nonRunning := []state.Phase{
			state.PhaseCreated, state.PhaseProvisioning, state.PhaseCloning, state.PhaseStarting,
			state.PhaseStopping, state.PhaseStopped, state.PhaseSuspended, state.PhaseError, state.PhaseHalted,
		}
		for _, ph := range nonRunning {
			f := runningFacts(string(state.ActivityWorking), string(state.ActivityCompleted))
			f.BeforePhase = string(ph)
			f.AfterPhase = string(ph)
			p := Derive(f)
			for _, ev := range p.Events {
				if ev.Transition == tc.TransitionActivityChanged {
					t.Errorf("phase %s emitted activity_changed: %+v", ph, p.Events)
				}
			}
		}
	})

	t.Run("non-status op does not emit activity_changed", func(t *testing.T) {
		f := runningFacts(string(state.ActivityWorking), string(state.ActivityCompleted))
		f.Op = store.AgentWriteUpdate
		p := Derive(f)
		if len(p.Events) != 0 {
			t.Errorf("got %d events (%+v), want 0", len(p.Events), p.Events)
		}
	})

	t.Run("starting to running with completed orders started before activity_changed", func(t *testing.T) {
		f := runningFacts("", string(state.ActivityCompleted))
		f.BeforePhase = string(state.PhaseStarting)
		f.AfterPhase = string(state.PhaseRunning)
		f.Evidence = EvidenceStartWrite
		f.Cursor.OpenRun = ""
		f.Cursor.Run = store.LifecycleRunState{}
		p := Derive(f)
		if len(p.Events) != 2 {
			t.Fatalf("got %d events (%+v), want 2", len(p.Events), p.Events)
		}
		if p.Events[0].Transition != tc.TransitionStarted || p.Events[1].Transition != tc.TransitionActivityChanged {
			t.Errorf("wrong order: %+v", p.Events)
		}
	})

	t.Run("hint-handled write does not emit activity_changed", func(t *testing.T) {
		f := runningFacts(string(state.ActivityWorking), string(state.ActivityCompleted))
		f.Hint = Hint{Kind: HintLaunchEnd, SkipIfOpen: true}
		p := Derive(f)
		if len(p.Events) != 0 {
			t.Errorf("got %d events (%+v), want 0", len(p.Events), p.Events)
		}
	})
}

func TestObserverActivityChangedSequence(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	// 1. Create agent.
	a := baseAgent()
	a.RunID = "r1"
	h.write(ctx, store.AgentWrite{Op: store.AgentWriteCreate, After: clone(a), Now: t0})

	// 2. Start agent (running, working).
	before := clone(a)
	a.Phase = string(state.PhaseRunning)
	a.Activity = string(state.ActivityWorking)
	h.write(ctx, store.AgentWrite{
		Op:     store.AgentWriteStatus,
		Before: before,
		After:  clone(a),
		Now:    t0.Add(time.Second),
		Hints:  store.AgentWriteHints{StartWrite: true},
	})

	// 3. Non-emitted activity churn (working -> idle -> working): zero events.
	for i, next := range []state.Activity{state.ActivityIdle, state.ActivityWorking} {
		b := clone(a)
		a.Activity = string(next)
		h.write(ctx, store.AgentWrite{
			Op:     store.AgentWriteStatus,
			Before: b,
			After:  clone(a),
			Now:    t0.Add(time.Second * 2).Add(time.Second * time.Duration(i)),
			Hints:  store.AgentWriteHints{AgentReport: true, ReportRunID: "r1"},
		})
	}
	if got := len(h.events()); got != 2 {
		t.Fatalf("after non-emitted activity churn: got %d events, want 2", got)
	}

	// 4. task_completed (working -> completed): emits activity_changed@3.
	b := clone(a)
	a.Activity = string(state.ActivityCompleted)
	h.write(ctx, store.AgentWrite{
		Op:     store.AgentWriteStatus,
		Before: b,
		After:  clone(a),
		Now:    t0.Add(time.Second * 10),
		Hints:  store.AgentWriteHints{AgentReport: true, ReportRunID: "r1"},
	})

	// 5. Repeated task_completed (completed -> completed): zero new events.
	b = clone(a)
	h.write(ctx, store.AgentWrite{
		Op:     store.AgentWriteStatus,
		Before: b,
		After:  clone(a),
		Now:    t0.Add(time.Second * 11),
		Hints:  store.AgentWriteHints{AgentReport: true, ReportRunID: "r1"},
	})

	// 6. Resume working -> second task_completed: emits activity_changed@4.
	b = clone(a)
	a.Activity = string(state.ActivityWorking)
	h.write(ctx, store.AgentWrite{
		Op:     store.AgentWriteStatus,
		Before: b,
		After:  clone(a),
		Now:    t0.Add(time.Second * 12),
		Hints:  store.AgentWriteHints{AgentReport: true, ReportRunID: "r1"},
	})
	b = clone(a)
	a.Activity = string(state.ActivityCompleted)
	h.write(ctx, store.AgentWrite{
		Op:     store.AgentWriteStatus,
		Before: b,
		After:  clone(a),
		Now:    t0.Add(time.Second * 13),
		Hints:  store.AgentWriteHints{AgentReport: true, ReportRunID: "r1"},
	})

	// 7. Stop agent: stopped@5.
	b = clone(a)
	a.Phase = string(state.PhaseStopped)
	a.Activity = ""
	h.write(ctx, store.AgentWrite{
		Op:     store.AgentWriteStatus,
		Before: b,
		After:  clone(a),
		Now:    t0.Add(time.Second * 14),
		Hints:  store.AgentWriteHints{Kind: store.WriteKindStopRecord},
	})

	evs := h.events()
	if len(evs) != 5 {
		t.Fatalf("got %d events, want 5", len(evs))
	}
	wantTr := []string{
		tc.TransitionCreated,
		tc.TransitionStarted,
		tc.TransitionActivityChanged,
		tc.TransitionActivityChanged,
		tc.TransitionStopped,
	}
	seenIDs := map[string]bool{}
	for i, ev := range evs {
		if ev.Transition != wantTr[i] {
			t.Errorf("event[%d] transition = %q, want %q", i, ev.Transition, wantTr[i])
		}
		if ev.TransitionRevision != int64(i+1) {
			t.Errorf("event[%d] transition_revision = %d, want %d", i, ev.TransitionRevision, i+1)
		}
		if seenIDs[ev.EventID] {
			t.Errorf("duplicate event_id %q", ev.EventID)
		}
		seenIDs[ev.EventID] = true
	}
	for _, idx := range []int{2, 3} {
		ev := evs[idx]
		if ev.Activity != string(state.ActivityCompleted) {
			t.Errorf("event[%d] activity = %q, want completed", idx, ev.Activity)
		}
		if ev.PreviousActivity != string(state.ActivityWorking) {
			t.Errorf("event[%d] previous_activity = %q, want working", idx, ev.PreviousActivity)
		}
		if ev.LaunchID != "r1" {
			t.Errorf("event[%d] launch_id = %q, want r1", idx, ev.LaunchID)
		}
		if ev.Metadata != nil {
			t.Errorf("event[%d] unexpectedly carried metadata", idx)
		}
	}
	if c := h.counters.Get(telemetryemit.MetricEventsEnqueued, tc.TransitionActivityChanged); c != 2 {
		t.Errorf("enqueued counter for activity_changed = %d, want 2", c)
	}
}

func TestBuildEventActivityChangedOmitsEmptyPrevious(t *testing.T) {
	a := baseAgent()
	a.Phase = string(state.PhaseRunning)
	a.RunID = "r1"
	a.Activity = string(state.ActivityCompleted)
	ev, err := buildEvent(eventInput{
		Planned: Planned{
			Transition: tc.TransitionActivityChanged,
			Row:        RowAfter,
			Activity:   string(state.ActivityCompleted),
		},
		Row:                a,
		TransitionRevision: 3,
		MetadataRevision:   1,
		EventID:            "00000000-0000-4000-8000-000000000099",
		HubID:              "hub-a",
		ProducerBuild:      "v0.0.0-test",
		EventTS:            t0,
		ObservedTS:         t0,
	})
	if err != nil {
		t.Fatalf("buildEvent: %v", err)
	}
	raw, err := tc.Marshal(ev)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if !strings.Contains(string(raw), `"transition":"activity_changed"`) ||
		!strings.Contains(string(raw), `"activity":"completed"`) {
		t.Errorf("unexpected JSON: %s", raw)
	}
	if strings.Contains(string(raw), `"previous_activity"`) {
		t.Errorf("empty previous_activity should be omitted: %s", raw)
	}
}
