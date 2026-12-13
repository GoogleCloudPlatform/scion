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
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	tc "github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetryemit"
)

func TestDeriveTriggerStage_Exhaustive(t *testing.T) {
	allTransitions := []string{
		tc.TransitionCreated,
		tc.TransitionLaunchAccepted,
		tc.TransitionConfigured,
		tc.TransitionStarted,
		tc.TransitionActivityChanged,
		tc.TransitionLaunchFailed,
		tc.TransitionMetadataChanged,
		tc.TransitionStopped,
		tc.TransitionHalted,
		tc.TransitionReincarnated,
		tc.TransitionDeleted,
		tc.TransitionRestored,
		tc.TransitionResynced,
		"unknown_future_transition",
	}
	allStopKinds := []string{
		"",
		tc.StopKindStopped,
		tc.StopKindSuspended,
		tc.StopKindError,
		tc.StopKindSuperseded,
		"unknown_stop_kind",
	}
	allActivities := []string{
		"",
		tc.ActivityCompleted,
		string(state.ActivityStalled),
		string(state.ActivityWorking),
		string(state.ActivityIdle),
	}

	wantStage := func(tr, stopKind, activity string) string {
		switch tr {
		case tc.TransitionStopped:
			switch stopKind {
			case tc.StopKindStopped, tc.StopKindSuperseded:
				return TriggerStageStopped
			case tc.StopKindError:
				return TriggerStageErrored
			default:
				return ""
			}
		case tc.TransitionHalted:
			return TriggerStageStopped
		case tc.TransitionLaunchFailed:
			return TriggerStageErrored
		case tc.TransitionActivityChanged:
			if activity == string(state.ActivityStalled) {
				return TriggerStageStalled
			}
			return ""
		default:
			return ""
		}
	}

	for _, tr := range allTransitions {
		for _, sk := range allStopKinds {
			for _, act := range allActivities {
				for _, prevPhase := range []string{"", string(state.PhaseRunning), string(state.PhaseSuspended)} {
					got := DeriveTriggerStage(Planned{
						Transition: tr,
						StopKind:   sk,
						Activity:   act,
					}, prevPhase)
					want := wantStage(tr, sk, act)
					if got != want {
						t.Errorf("DeriveTriggerStage(tr=%q, stop_kind=%q, activity=%q, prevPhase=%q) = %q, want %q",
							tr, sk, act, prevPhase, got, want)
					}
				}
			}
		}
	}
}

func TestObserverTriggerExt_FlagOffVsOnAndAttribution(t *testing.T) {
	ctx := context.Background()

	runStopSequence := func(t *testing.T, triggersOn bool, fires []memTriggerFire, attrErr error) ([]store.LifecycleOutboxRow, *telemetryemit.MemoryCounters) {
		t.Helper()
		db := newMemDB()
		db.triggerFires = fires
		db.failLatestFire = attrErr
		counters := telemetryemit.NewMemoryCounters()
		seq := 0
		obs, err := NewObserver(ObserverConfig{
			HubID:         "hub-a",
			ProducerBuild: "v0.0.0-test",
			Counters:      counters,
			Now:           func() time.Time { return t0 },
			NewEventID: func() string {
				seq++
				return "00000000-0000-4000-8000-00000000000" + string(rune('0'+seq))
			},
			LifecycleTriggersEnabled: func() bool { return triggersOn },
		})
		if err != nil {
			t.Fatalf("NewObserver: %v", err)
		}

		a := baseAgent()
		a.RunID = "r1"
		if err := db.observe(ctx, obs, store.AgentWrite{Op: store.AgentWriteCreate, After: clone(a), Now: t0}); err != nil {
			t.Fatalf("create: %v", err)
		}
		b := clone(a)
		a.Phase = string(state.PhaseRunning)
		a.Activity = string(state.ActivityWorking)
		if err := db.observe(ctx, obs, store.AgentWrite{
			Op:     store.AgentWriteStatus,
			Before: b,
			After:  clone(a),
			Now:    t0.Add(time.Second),
			Hints:  store.AgentWriteHints{StartWrite: true},
		}); err != nil {
			t.Fatalf("start: %v", err)
		}
		b = clone(a)
		a.Phase = string(state.PhaseStopped)
		a.Activity = ""
		if err := db.observe(ctx, obs, store.AgentWrite{
			Op:     store.AgentWriteStatus,
			Before: b,
			After:  clone(a),
			Now:    t0.Add(5 * time.Minute),
			Hints:  store.AgentWriteHints{Kind: store.WriteKindStopRecord},
		}); err != nil {
			t.Fatalf("stop: %v", err)
		}
		var out []store.LifecycleOutboxRow
		for _, s := range db.sortedSeqs() {
			out = append(out, db.outbox[s])
		}
		return out, counters
	}

	offRows, _ := runStopSequence(t, false, nil, nil)
	if len(offRows) != 3 {
		t.Fatalf("flag off: got %d rows, want 3", len(offRows))
	}
	for i, r := range offRows {
		if len(r.TriggerExt) != 0 {
			t.Errorf("flag off row[%d] has trigger_ext=%q, want empty", i, r.TriggerExt)
		}
	}

	// Flag on with recent fire within AttributionWindow -> stamped with depth = parentDepth + 1,
	// and telemetry payload is byte-identical to flag off (A1, A4).
	aID := baseAgent().ID
	onRows, _ := runStopSequence(t, true, []memTriggerFire{
		{AgentID: aID, TriggerID: "trig-old", FireID: "fire-old", ParentDepth: 0, FinishedAt: t0.Add(-20 * time.Minute)},
		{AgentID: aID, TriggerID: "trig-1", FireID: "fire-1", ParentDepth: 2, FinishedAt: t0.Add(2 * time.Minute)},
	}, nil)
	if len(onRows) != 3 {
		t.Fatalf("flag on: got %d rows, want 3", len(onRows))
	}
	for i := range onRows {
		if !bytes.Equal(offRows[i].Payload, onRows[i].Payload) {
			t.Errorf("row[%d] payload drifted when flag on:\noff=%s\non=%s", i, offRows[i].Payload, onRows[i].Payload)
		}
	}
	// created (idx 0) and started (idx 1) have no P1 stage -> empty trigger_ext.
	if len(onRows[0].TriggerExt) != 0 || len(onRows[1].TriggerExt) != 0 {
		t.Errorf("created/started should have empty trigger_ext in P1: %q / %q", onRows[0].TriggerExt, onRows[1].TriggerExt)
	}
	ext, err := UnmarshalTriggerExt(onRows[2].TriggerExt)
	if err != nil {
		t.Fatalf("UnmarshalTriggerExt: %v", err)
	}
	if ext.Version != 1 || ext.Stage != TriggerStageStopped || ext.Transition != tc.TransitionStopped || ext.StopKind != tc.StopKindStopped {
		t.Errorf("unexpected TriggerExt: %+v", ext)
	}
	if ext.Cause == nil || ext.Cause.TriggerID != "trig-1" || ext.Cause.FireID != "fire-1" || ext.Cause.Depth != 3 {
		t.Errorf("unexpected Cause: %+v", ext.Cause)
	}

	// C1: attribution store error never fails the agent write; event emitted without cause and counted.
	errRows, errCounters := runStopSequence(t, true, nil, errors.New("db timeout"))
	if len(errRows) != 3 {
		t.Fatalf("attr error: got %d rows, want 3", len(errRows))
	}
	extNoCause, err := UnmarshalTriggerExt(errRows[2].TriggerExt)
	if err != nil {
		t.Fatalf("UnmarshalTriggerExt: %v", err)
	}
	if extNoCause.Stage != TriggerStageStopped || extNoCause.Cause != nil {
		t.Errorf("expected stage=stopped with nil Cause on attribution error, got %+v", extNoCause)
	}
	if got := errCounters.Get(telemetryemit.MetricBuildFailures, "trigger_attribution"); got != 1 {
		t.Errorf("trigger_attribution build failure count = %d, want 1", got)
	}
}

func TestObserverTriggerExt_StalledTriggerOnlyRow(t *testing.T) {
	ctx := context.Background()

	run := func(t *testing.T, triggersOn bool) ([]store.LifecycleOutboxRow, int64) {
		t.Helper()
		db := newMemDB()
		obs, err := NewObserver(ObserverConfig{
			HubID:                    "hub-a",
			ProducerBuild:            "v0.0.0-test",
			Now:                      func() time.Time { return t0 },
			LifecycleTriggersEnabled: func() bool { return triggersOn },
		})
		if err != nil {
			t.Fatalf("NewObserver: %v", err)
		}
		a := baseAgent()
		a.RunID = "r1"
		_ = db.observe(ctx, obs, store.AgentWrite{Op: store.AgentWriteCreate, After: clone(a), Now: t0})
		b := clone(a)
		a.Phase = string(state.PhaseRunning)
		a.Activity = string(state.ActivityWorking)
		_ = db.observe(ctx, obs, store.AgentWrite{
			Op: store.AgentWriteStatus, Before: b, After: clone(a), Now: t0.Add(time.Second),
			Hints: store.AgentWriteHints{StartWrite: true},
		})
		// Stall transition (working -> stalled).
		b = clone(a)
		a.Activity = string(state.ActivityStalled)
		if err := db.observe(ctx, obs, store.AgentWrite{
			Op: store.AgentWriteStatus, Before: b, After: clone(a), Now: t0.Add(2 * time.Minute),
		}); err != nil {
			t.Fatalf("stall observe: %v", err)
		}
		var out []store.LifecycleOutboxRow
		for _, s := range db.sortedSeqs() {
			out = append(out, db.outbox[s])
		}
		return out, db.cursors[a.ID].TransitionRevision
	}

	offRows, offRev := run(t, false)
	if len(offRows) != 2 || offRev != 2 {
		t.Fatalf("flag off: rows=%d rev=%d, want 2/2", len(offRows), offRev)
	}

	onRows, onRev := run(t, true)
	if len(onRows) != 3 {
		t.Fatalf("flag on: rows=%d, want 3", len(onRows))
	}
	if onRev != 2 {
		t.Errorf("stalled trigger-only row must not bump telemetry transition_revision: got %d, want 2", onRev)
	}
	stalledRow := onRows[2]
	if len(stalledRow.Payload) != 0 {
		t.Errorf("stalled trigger-only row must have empty Payload, got %q", stalledRow.Payload)
	}
	ext, err := UnmarshalTriggerExt(stalledRow.TriggerExt)
	if err != nil {
		t.Fatalf("UnmarshalTriggerExt: %v", err)
	}
	if ext.Stage != TriggerStageStalled || ext.Activity != string(state.ActivityStalled) || ext.PreviousActivity != string(state.ActivityWorking) || ext.ProjectID == "" {
		t.Errorf("unexpected stalled TriggerExt: %+v", ext)
	}
}

func TestDrainer_TeeOrderErrorsAndTriggerOnly(t *testing.T) {
	ctx := context.Background()
	now := t0
	clock := func() time.Time { return now }

	t.Run("tee runs before sink and transient tee error retries under lease", func(t *testing.T) {
		db := newMemDB()
		seedValidRow(t, db, "ev-1", now)
		sink := telemetryemit.NewMemorySink()
		counters := telemetryemit.NewMemoryCounters()
		var order []string
		teeAttempts := 0
		d, err := NewDrainer(DrainerConfig{
			Store:    db,
			Sink:     sink,
			Counters: counters,
			Now:      clock,
			Tee: func(_ context.Context, row store.LifecycleOutboxRow) error {
				teeAttempts++
				order = append(order, "tee")
				if teeAttempts == 1 {
					return errors.New("temp db error")
				}
				return nil
			},
		})
		if err != nil {
			t.Fatalf("NewDrainer: %v", err)
		}
		res, err := d.DrainOnce(ctx)
		if err != nil {
			t.Fatalf("DrainOnce 1: %v", err)
		}
		if res.Failed != 1 || res.Delivered != 0 || len(sink.Delivered()) != 0 {
			t.Fatalf("pass 1: res=%+v sink=%d", res, len(sink.Delivered()))
		}
		if got := counters.Get(telemetryemit.MetricEmitFailures, telemetryemit.ReasonTee); got != 1 {
			t.Errorf("tee emit_failures = %d, want 1", got)
		}
		now = now.Add(5 * time.Second)
		res, err = d.DrainOnce(ctx)
		if err != nil {
			t.Fatalf("DrainOnce 2: %v", err)
		}
		if res.Delivered != 1 || len(sink.Delivered()) != 1 {
			t.Fatalf("pass 2: res=%+v sink=%d", res, len(sink.Delivered()))
		}
		if len(order) != 2 || order[0] != "tee" || order[1] != "tee" {
			t.Errorf("unexpected tee order: %v", order)
		}
	})

	t.Run("C2 permanent tee error counted and never blocks telemetry delivery", func(t *testing.T) {
		db := newMemDB()
		seedValidRow(t, db, "ev-perm", now)
		sink := telemetryemit.NewMemorySink()
		counters := telemetryemit.NewMemoryCounters()
		d, err := NewDrainer(DrainerConfig{
			Store:    db,
			Sink:     sink,
			Counters: counters,
			Now:      clock,
			Tee: func(_ context.Context, _ store.LifecycleOutboxRow) error {
				return telemetryemit.Permanent(telemetryemit.ReasonTee, errors.New("bad trigger_ext"))
			},
		})
		if err != nil {
			t.Fatalf("NewDrainer: %v", err)
		}
		res, err := d.DrainOnce(ctx)
		if err != nil {
			t.Fatalf("DrainOnce: %v", err)
		}
		if res.Delivered != 1 || res.Remaining != 0 || len(sink.Delivered()) != 1 {
			t.Fatalf("permanent tee error must not block sink: res=%+v sink=%d", res, len(sink.Delivered()))
		}
		if got := counters.Get(telemetryemit.MetricEmitFailures, telemetryemit.ReasonTee); got != 1 {
			t.Errorf("tee emit_failures = %d, want 1", got)
		}
	})

	t.Run("R2-A trigger-only row skips Validate and Sink.Emit", func(t *testing.T) {
		db := newMemDB()
		db.nextSeq++
		db.outbox[db.nextSeq] = store.LifecycleOutboxRow{
			Seq:           db.nextSeq,
			EventID:       "ev-stalled",
			AgentID:       baseAgent().ID,
			Payload:       nil,
			TriggerExt:    []byte(`{"v":1,"stage":"stalled","project_id":"p1"}`),
			CreatedAt:     now,
			NextAttemptAt: now,
		}
		sink := telemetryemit.NewMemorySink()
		teeSaw := 0
		d, err := NewDrainer(DrainerConfig{
			Store: db,
			Sink:  sink,
			Now:   clock,
			Tee: func(_ context.Context, row store.LifecycleOutboxRow) error {
				teeSaw++
				return nil
			},
		})
		if err != nil {
			t.Fatalf("NewDrainer: %v", err)
		}
		res, err := d.DrainOnce(ctx)
		if err != nil {
			t.Fatalf("DrainOnce: %v", err)
		}
		if res.Delivered != 1 || res.Remaining != 0 || teeSaw != 1 || len(sink.Delivered()) != 0 {
			t.Fatalf("trigger-only row: res=%+v teeSaw=%d sink=%d", res, teeSaw, len(sink.Delivered()))
		}
	})

	t.Run("DiscardSink drains and trims MaxRows", func(t *testing.T) {
		db := newMemDB()
		for i := range 5 {
			seedValidRow(t, db, "ev-d-"+string(rune('0'+i)), now.Add(-time.Duration(5-i)*time.Second))
		}
		d, err := NewDrainer(DrainerConfig{
			Store:     db,
			Sink:      telemetryemit.DiscardSink{},
			Now:       clock,
			MaxRows:   3,
			BatchSize: 10,
		})
		if err != nil {
			t.Fatalf("NewDrainer: %v", err)
		}
		res, err := d.DrainOnce(ctx)
		if err != nil {
			t.Fatalf("DrainOnce: %v", err)
		}
		if res.Dropped != 2 || res.Delivered != 3 || res.Remaining != 0 {
			t.Fatalf("DiscardSink trim+drain: got %+v, want dropped=2 delivered=3 remaining=0", res)
		}
	})
}

func seedValidRow(t *testing.T, db *memDB, eventID string, at time.Time) {
	t.Helper()
	a := baseAgent()
	ev, err := buildEvent(eventInput{
		Planned:            Planned{Transition: tc.TransitionStopped, Row: RowAfter, StopKind: tc.StopKindStopped},
		Row:                a,
		TransitionRevision: 1,
		MetadataRevision:   1,
		EventID:            eventID,
		HubID:              "hub-a",
		ProducerBuild:      "v0.0.0-test",
		EventTS:            at,
		ObservedTS:         at,
	})
	if err != nil {
		t.Fatalf("buildEvent: %v", err)
	}
	raw, err := tc.Marshal(ev)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	db.nextSeq++
	db.outbox[db.nextSeq] = store.LifecycleOutboxRow{
		Seq:                db.nextSeq,
		EventID:            eventID,
		AgentID:            a.ID,
		TransitionRevision: 1,
		Payload:            raw,
		CreatedAt:          at,
		NextAttemptAt:      at,
	}
}
