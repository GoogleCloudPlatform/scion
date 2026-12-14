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

	allDeleteModes := []string{
		"",
		tc.DeleteModeSoft,
		tc.DeleteModeHard,
		tc.DeleteModeCreateRolledBack,
		tc.DeleteModeProjectDeleted,
		tc.DeleteModePurged,
	}
	allPhases := []string{
		"",
		string(state.PhaseCreated),
		string(state.PhaseProvisioning),
		string(state.PhaseStarting),
		string(state.PhaseRunning),
		string(state.PhaseSuspended),
		string(state.PhaseStopped),
		string(state.PhaseError),
		string(state.PhaseHalted),
	}

	wantStage := func(tr, stopKind, activity, prevPhase string) string {
		switch tr {
		case tc.TransitionCreated:
			return TriggerStageCreated
		case tc.TransitionStarted:
			if prevPhase == string(state.PhaseSuspended) {
				return TriggerStageResumed
			}
			return TriggerStageStarted
		case tc.TransitionStopped:
			switch stopKind {
			case tc.StopKindStopped, tc.StopKindSuperseded:
				return TriggerStageStopped
			case tc.StopKindSuspended:
				return TriggerStageSuspended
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
		case tc.TransitionDeleted:
			return TriggerStageDeleted
		default:
			return ""
		}
	}

	for _, tr := range allTransitions {
		for _, sk := range allStopKinds {
			for _, act := range allActivities {
				for _, dm := range allDeleteModes {
					for _, prevPhase := range allPhases {
						got := DeriveTriggerStage(Planned{
							Transition: tr,
							StopKind:   sk,
							Activity:   act,
							DeleteMode: dm,
						}, prevPhase)
						want := wantStage(tr, sk, act, prevPhase)
						if got != want {
							t.Errorf("DeriveTriggerStage(tr=%q, stop_kind=%q, activity=%q, delete_mode=%q, prevPhase=%q) = %q, want %q",
								tr, sk, act, dm, prevPhase, got, want)
						}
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
	// created (idx 0) is never attributed; started (idx 1) and stopped (idx 2) are attributed.
	extCreated, err := UnmarshalTriggerExt(onRows[0].TriggerExt)
	if err != nil {
		t.Fatalf("UnmarshalTriggerExt created: %v", err)
	}
	if extCreated.Version != 1 || extCreated.Stage != TriggerStageCreated || extCreated.Transition != tc.TransitionCreated || extCreated.Cause != nil {
		t.Errorf("unexpected created TriggerExt: %+v", extCreated)
	}
	extStarted, err := UnmarshalTriggerExt(onRows[1].TriggerExt)
	if err != nil {
		t.Fatalf("UnmarshalTriggerExt started: %v", err)
	}
	if extStarted.Version != 1 || extStarted.Stage != TriggerStageStarted || extStarted.Transition != tc.TransitionStarted {
		t.Errorf("unexpected started TriggerExt: %+v", extStarted)
	}
	if extStarted.Cause == nil || extStarted.Cause.TriggerID != "trig-1" || extStarted.Cause.FireID != "fire-1" || extStarted.Cause.Depth != 3 {
		t.Errorf("unexpected started Cause: %+v", extStarted.Cause)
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
	// Attribution is queried on started and stopped (2 writes), never on created.
	if got := errCounters.Get(telemetryemit.MetricBuildFailures, "trigger_attribution"); got != 2 {
		t.Errorf("trigger_attribution build failure count = %d, want 2", got)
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

func TestObserverTriggerOnly_TelemetryDisabled(t *testing.T) {
	ctx := context.Background()
	db := newMemDB()
	// Pre-seed a telemetry backlog row written before telemetry was turned off.
	seedValidRow(t, db, "ev-backlog-1", t0.Add(-time.Minute))

	counters := telemetryemit.NewMemoryCounters()
	seq := 0
	obs, err := NewObserver(ObserverConfig{
		HubID:         "hub-a",
		ProducerBuild: "v0.0.0-test",
		Counters:      counters,
		Now:           func() time.Time { return t0 },
		NewEventID: func() string {
			seq++
			return "00000000-0000-4000-8000-00000000010" + string(rune('0'+seq))
		},
		TelemetryEnabled:         func() bool { return false },
		AnalyticsExportEnabled:   func() bool { return true },
		LifecycleTriggersEnabled: func() bool { return true },
	})
	if err != nil {
		t.Fatalf("NewObserver: %v", err)
	}

	// Agent 1: create -> start -> stall -> stop.
	a1 := baseAgent()
	a1.RunID = "r1"
	if err := db.observe(ctx, obs, store.AgentWrite{Op: store.AgentWriteCreate, After: clone(a1), Now: t0}); err != nil {
		t.Fatalf("a1 create: %v", err)
	}
	b1 := clone(a1)
	a1.Phase = string(state.PhaseRunning)
	a1.Activity = string(state.ActivityWorking)
	if err := db.observe(ctx, obs, store.AgentWrite{
		Op: store.AgentWriteStatus, Before: b1, After: clone(a1), Now: t0.Add(time.Second),
		Hints: store.AgentWriteHints{StartWrite: true},
	}); err != nil {
		t.Fatalf("a1 start: %v", err)
	}
	b1 = clone(a1)
	a1.Activity = string(state.ActivityStalled)
	if err := db.observe(ctx, obs, store.AgentWrite{
		Op: store.AgentWriteStatus, Before: b1, After: clone(a1), Now: t0.Add(2 * time.Second),
	}); err != nil {
		t.Fatalf("a1 stall: %v", err)
	}
	b1 = clone(a1)
	a1.Phase = string(state.PhaseStopped)
	a1.Activity = ""
	if err := db.observe(ctx, obs, store.AgentWrite{
		Op: store.AgentWriteStatus, Before: b1, After: clone(a1), Now: t0.Add(3 * time.Second),
		Hints: store.AgentWriteHints{Kind: store.WriteKindStopRecord},
	}); err != nil {
		t.Fatalf("a1 stop: %v", err)
	}

	// Agent 2: create -> start -> error.
	a2 := baseAgent()
	a2.ID = "00000000-0000-4000-8000-0000000000a2"
	a2.RunID = "r2"
	if err := db.observe(ctx, obs, store.AgentWrite{Op: store.AgentWriteCreate, After: clone(a2), Now: t0}); err != nil {
		t.Fatalf("a2 create: %v", err)
	}
	b2 := clone(a2)
	a2.Phase = string(state.PhaseRunning)
	a2.Activity = string(state.ActivityWorking)
	if err := db.observe(ctx, obs, store.AgentWrite{
		Op: store.AgentWriteStatus, Before: b2, After: clone(a2), Now: t0.Add(time.Second),
		Hints: store.AgentWriteHints{StartWrite: true},
	}); err != nil {
		t.Fatalf("a2 start: %v", err)
	}
	b2 = clone(a2)
	a2.Phase = string(state.PhaseError)
	a2.Activity = ""
	if err := db.observe(ctx, obs, store.AgentWrite{
		Op: store.AgentWriteStatus, Before: b2, After: clone(a2), Now: t0.Add(4 * time.Second),
	}); err != nil {
		t.Fatalf("a2 error: %v", err)
	}

	if got := db.cursors[a1.ID].TransitionRevision; got != 0 {
		t.Errorf("a1 TransitionRevision = %d, want 0 when telemetry disabled", got)
	}
	if got := db.cursors[a2.ID].TransitionRevision; got != 0 {
		t.Errorf("a2 TransitionRevision = %d, want 0 when telemetry disabled", got)
	}
	if len(db.queue) != 0 {
		t.Errorf("analytics export durable queue len = %d, want 0 when telemetry disabled", len(db.queue))
	}
	for _, tr := range []string{tc.TransitionCreated, tc.TransitionStarted, tc.TransitionStopped, tc.TransitionResynced} {
		if got := counters.Get(telemetryemit.MetricEventsEnqueued, tr); got != 0 {
			t.Errorf("enqueued counter for %s = %d, want 0 when telemetry disabled", tr, got)
		}
	}

	// Outbox has 1 pre-existing backlog row + 7 trigger-only rows:
	// a1 (created, started, stalled, stopped) + a2 (created, started, errored).
	seqs := db.sortedSeqs()
	if len(seqs) != 8 {
		t.Fatalf("outbox row count = %d, want 8 (1 backlog + 7 trigger-only)", len(seqs))
	}
	var gotStages []string
	for _, s := range seqs[1:] {
		r := db.outbox[s]
		if len(r.Payload) != 0 {
			t.Errorf("trigger-only row seq=%d has non-empty Payload: %q", s, r.Payload)
		}
		if r.TransitionRevision != 0 {
			t.Errorf("trigger-only row seq=%d has TransitionRevision=%d, want 0", s, r.TransitionRevision)
		}
		ext, uErr := UnmarshalTriggerExt(r.TriggerExt)
		if uErr != nil {
			t.Fatalf("UnmarshalTriggerExt seq=%d: %v", s, uErr)
		}
		gotStages = append(gotStages, ext.Stage)
	}
	wantStages := []string{
		TriggerStageCreated, TriggerStageStarted, TriggerStageStalled, TriggerStageStopped,
		TriggerStageCreated, TriggerStageStarted, TriggerStageErrored,
	}
	if len(gotStages) != len(wantStages) {
		t.Errorf("trigger-only stages = %v, want %v", gotStages, wantStages)
	} else {
		for i := range wantStages {
			if gotStages[i] != wantStages[i] {
				t.Errorf("trigger-only stages[%d] = %q, want %q (all=%v)", i, gotStages[i], wantStages[i], gotStages)
			}
		}
	}

	// Draining with a non-nil MemorySink delivers only the pre-existing backlog row
	// to the sink while teeing all 7 trigger-only rows.
	sink := telemetryemit.NewMemorySink()
	teeStages := 0
	d, err := NewDrainer(DrainerConfig{
		Store:     db,
		Sink:      sink,
		Now:       func() time.Time { return t0 },
		BatchSize: 10,
		Tee: func(_ context.Context, row store.LifecycleOutboxRow) error {
			if len(row.TriggerExt) > 0 {
				teeStages++
			}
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
	if res.Delivered != 8 || res.Remaining != 0 {
		t.Fatalf("DrainOnce = %+v, want delivered=8 remaining=0", res)
	}
	if teeStages != 7 {
		t.Errorf("tee saw %d trigger-only rows, want 7", teeStages)
	}
	if len(sink.Delivered()) != 1 {
		t.Errorf("sink delivered %d rows, want 1 (only the pre-existing telemetry backlog row)", len(sink.Delivered()))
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

func TestObserverTriggerExt_CreatedAndDeletedNeverAttributed(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)

	recentFire := []memTriggerFire{{
		AgentID:     baseAgent().ID,
		TriggerID:   "tr-recent",
		FireID:      "fire-recent",
		ParentDepth: 1,
		FinishedAt:  now.Add(-2 * time.Minute),
	}}

	newObs := func(t *testing.T, telemetryOn bool) *Observer {
		t.Helper()
		seq := 0
		obs, err := NewObserver(ObserverConfig{
			HubID:                    "hub-a",
			ProducerBuild:            "v0.0.0-test",
			Now:                      func() time.Time { return now },
			NewEventID:               func() string { seq++; return "00000000-0000-4000-8000-00000000010" + string(rune('0'+seq)) },
			TelemetryEnabled:         func() bool { return telemetryOn },
			LifecycleTriggersEnabled: func() bool { return true },
		})
		if err != nil {
			t.Fatalf("NewObserver: %v", err)
		}
		return obs
	}

	t.Run("created never queries attribution", func(t *testing.T) {
		for _, telemetryOn := range []bool{true, false} {
			db := newMemDB()
			db.triggerFires = recentFire
			obs := newObs(t, telemetryOn)
			a := baseAgent()
			if err := db.observe(ctx, obs, store.AgentWrite{
				Op: store.AgentWriteCreate, After: clone(a), Now: now,
			}); err != nil {
				t.Fatalf("create (telemetry=%v): %v", telemetryOn, err)
			}
			if db.latestFireCalls != 0 {
				t.Fatalf("telemetry=%v: created called LatestTriggerFireForAgent %d times, want 0", telemetryOn, db.latestFireCalls)
			}
			rows := db.rows()
			if len(rows) != 1 {
				t.Fatalf("telemetry=%v: got %d rows, want 1", telemetryOn, len(rows))
			}
			ext, err := UnmarshalTriggerExt(rows[0].TriggerExt)
			if err != nil {
				t.Fatalf("UnmarshalTriggerExt: %v", err)
			}
			if ext.Stage != TriggerStageCreated || ext.Cause != nil || ext.ProjectID != a.ProjectID {
				t.Fatalf("telemetry=%v: got ext=%+v, want stage=created cause=nil project_id=%s", telemetryOn, ext, a.ProjectID)
			}
		}
	})

	t.Run("deleted soft/hard/project_deleted/purged never queries attribution", func(t *testing.T) {
		modes := []struct {
			name     string
			op       store.AgentWriteOp
			softDel  bool
			wantMode string
		}{
			{"soft", store.AgentWriteSoftDelete, true, tc.DeleteModeSoft},
			{"hard", store.AgentWriteHardDelete, false, tc.DeleteModeHard},
			{"project_deleted", store.AgentWriteProjectDelete, false, tc.DeleteModeProjectDeleted},
		}
		for _, m := range modes {
			db := newMemDB()
			db.triggerFires = recentFire
			obs := newObs(t, false)
			created := baseAgent()
			if err := db.observe(ctx, obs, store.AgentWrite{
				Op: store.AgentWriteCreate, After: clone(created), Now: now,
			}); err != nil {
				t.Fatalf("%s create: %v", m.name, err)
			}
			var after *store.Agent
			if m.softDel {
				cp := clone(created)
				cp.DeletedAt = now.Add(time.Second)
				after = cp
			}
			if err := db.observe(ctx, obs, store.AgentWrite{
				Op: m.op, Before: clone(created), After: after, Now: now.Add(time.Second),
			}); err != nil {
				t.Fatalf("%s delete: %v", m.name, err)
			}
			if db.latestFireCalls != 0 {
				t.Fatalf("%s: LatestTriggerFireForAgent called %d times, want 0", m.name, db.latestFireCalls)
			}
			rows := db.rows()
			if len(rows) != 2 {
				t.Fatalf("%s: got %d rows, want 2", m.name, len(rows))
			}
			ext, err := UnmarshalTriggerExt(rows[1].TriggerExt)
			if err != nil {
				t.Fatalf("%s UnmarshalTriggerExt: %v", m.name, err)
			}
			if ext.Stage != TriggerStageDeleted || ext.DeleteMode != m.wantMode || ext.Cause != nil || ext.ProjectID != created.ProjectID {
				t.Fatalf("%s: got ext=%+v, want stage=deleted mode=%s cause=nil project_id=%s", m.name, ext, m.wantMode, created.ProjectID)
			}
		}

		// Purged (unobserved prior soft-delete): BeforeLive=false, HasAfter=false, cursor LastDeleted=false.
		db := newMemDB()
		db.triggerFires = recentFire
		obs := newObs(t, false)
		live := baseAgent()
		if err := db.observe(ctx, obs, store.AgentWrite{
			Op: store.AgentWriteCreate, After: clone(live), Now: now,
		}); err != nil {
			t.Fatalf("purge seed create: %v", err)
		}
		alreadyDeleted := clone(live)
		alreadyDeleted.DeletedAt = now.Add(time.Second)
		if err := db.observe(ctx, obs, store.AgentWrite{
			Op: store.AgentWritePurge, Before: alreadyDeleted, After: nil, Now: now.Add(2 * time.Second),
		}); err != nil {
			t.Fatalf("purge: %v", err)
		}
		if db.latestFireCalls != 0 {
			t.Fatalf("purged: LatestTriggerFireForAgent called %d times, want 0", db.latestFireCalls)
		}
		rows := db.rows()
		if len(rows) != 2 {
			t.Fatalf("purged: got %d rows, want 2", len(rows))
		}
		ext, err := UnmarshalTriggerExt(rows[1].TriggerExt)
		if err != nil {
			t.Fatalf("purged UnmarshalTriggerExt: %v", err)
		}
		if ext.Stage != TriggerStageDeleted || ext.DeleteMode != tc.DeleteModePurged || ext.Cause != nil || ext.ProjectID != live.ProjectID {
			t.Fatalf("purged: got ext=%+v, want stage=deleted mode=purged cause=nil project_id=%s", ext, live.ProjectID)
		}
	})

	t.Run("create_rolled_back double emission attributes errored but not deleted", func(t *testing.T) {
		db := newMemDB()
		db.triggerFires = recentFire
		obs := newObs(t, true)
		created := baseAgent()
		if err := db.observe(ctx, obs, store.AgentWrite{
			Op: store.AgentWriteCreate, After: clone(created), Now: now,
		}); err != nil {
			t.Fatalf("create: %v", err)
		}
		rollbackCtx := WithCause(ctx, CauseCreateRolledBack, "broker_dispatch")
		if err := db.observe(rollbackCtx, obs, store.AgentWrite{
			Op: store.AgentWriteHardDelete, Before: clone(created), After: nil, Now: now.Add(time.Second),
		}); err != nil {
			t.Fatalf("create_rolled_back delete: %v", err)
		}
		if db.latestFireCalls != 1 {
			t.Fatalf("create_rolled_back: LatestTriggerFireForAgent called %d times, want 1 (for errored only)", db.latestFireCalls)
		}
		var sawErrored, sawDeleted bool
		for _, r := range db.rows()[1:] {
			ext, err := UnmarshalTriggerExt(r.TriggerExt)
			if err != nil {
				t.Fatalf("UnmarshalTriggerExt: %v", err)
			}
			switch ext.Stage {
			case TriggerStageErrored:
				sawErrored = true
				if ext.Cause == nil || ext.Cause.TriggerID != "tr-recent" || ext.Cause.Depth != 2 {
					t.Fatalf("errored cause = %+v, want tr-recent depth 2", ext.Cause)
				}
			case TriggerStageDeleted:
				sawDeleted = true
				if ext.Cause != nil {
					t.Fatalf("deleted cause = %+v, want nil (C3)", ext.Cause)
				}
				if ext.DeleteMode != tc.DeleteModeCreateRolledBack {
					t.Fatalf("deleted mode = %q, want %q", ext.DeleteMode, tc.DeleteModeCreateRolledBack)
				}
			}
		}
		if !sawErrored || !sawDeleted {
			t.Fatalf("create_rolled_back double emission: sawErrored=%v sawDeleted=%v, want both true", sawErrored, sawDeleted)
		}
	})
}

func TestObserverTriggerExt_StartedVsResumedAndSuspended(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 11, 0, 0, 0, time.UTC)

	newObs := func(t *testing.T, telemetryOn bool) *Observer {
		t.Helper()
		seq := 0
		obs, err := NewObserver(ObserverConfig{
			HubID:                    "hub-a",
			ProducerBuild:            "v0.0.0-test",
			Now:                      func() time.Time { return now },
			NewEventID:               func() string { seq++; return "00000000-0000-4000-8000-00000000020" + string(rune('0'+seq)) },
			TelemetryEnabled:         func() bool { return telemetryOn },
			LifecycleTriggersEnabled: func() bool { return true },
		})
		if err != nil {
			t.Fatalf("NewObserver: %v", err)
		}
		return obs
	}

	// Q1-A four-way verification:
	// 1. direct suspended -> running => resumed
	// 2. async suspended -> starting (LaunchPriorPhase=suspended) -> running => resumed
	// 3. stopped -> starting (LaunchPriorPhase=stopped) -> running => started
	// 4. starting (empty LaunchPriorPhase) -> running => started
	cases := []struct {
		name             string
		beforePhase      string
		launchPriorPhase string
		wantStage        string
	}{
		{"direct suspended to running", string(state.PhaseSuspended), "", TriggerStageResumed},
		{"async suspended via starting to running", string(state.PhaseStarting), string(state.PhaseSuspended), TriggerStageResumed},
		{"stopped via starting to running", string(state.PhaseStarting), string(state.PhaseStopped), TriggerStageStarted},
		{"starting with empty prior to running", string(state.PhaseStarting), "", TriggerStageStarted},
		{"initial created to running", string(state.PhaseCreated), "", TriggerStageStarted},
		{"restart stopped to running", string(state.PhaseStopped), "", TriggerStageStarted},
	}

	for _, tcCase := range cases {
		t.Run(tcCase.name, func(t *testing.T) {
			for _, telemetryOn := range []bool{true, false} {
				db := newMemDB()
				obs := newObs(t, telemetryOn)
				before := baseAgent()
				before.Phase = tcCase.beforePhase
				before.LaunchPriorPhase = tcCase.launchPriorPhase
				before.RunID = "run-prev"
				after := clone(before)
				after.Phase = string(state.PhaseRunning)
				after.RunID = "run-next"
				after.LaunchPriorPhase = ""

				if err := db.observe(ctx, obs, store.AgentWrite{
					Op: store.AgentWriteStatus, Before: before, After: after, Now: now,
					Hints: store.AgentWriteHints{StartWrite: true},
				}); err != nil {
					t.Fatalf("ObserveAgentWrite: %v", err)
				}
				var stages []string
				for _, r := range db.rows() {
					ext, err := UnmarshalTriggerExt(r.TriggerExt)
					if err != nil {
						t.Fatalf("UnmarshalTriggerExt: %v", err)
					}
					if ext.Stage != "" {
						stages = append(stages, ext.Stage)
					}
				}
				if len(stages) != 1 || stages[0] != tcCase.wantStage {
					t.Fatalf("telemetry=%v: got stages=%v, want [%s]", telemetryOn, stages, tcCase.wantStage)
				}
			}
		})
	}

	t.Run("suspended from running emits stage=suspended", func(t *testing.T) {
		for _, telemetryOn := range []bool{true, false} {
			db := newMemDB()
			obs := newObs(t, telemetryOn)
			created := baseAgent()
			if err := db.observe(ctx, obs, store.AgentWrite{
				Op: store.AgentWriteCreate, After: clone(created), Now: now,
			}); err != nil {
				t.Fatalf("create: %v", err)
			}
			running := clone(created)
			running.Phase = string(state.PhaseRunning)
			running.RunID = "run-1"
			if err := db.observe(ctx, obs, store.AgentWrite{
				Op: store.AgentWriteStatus, Before: clone(created), After: clone(running), Now: now.Add(time.Second),
				Hints: store.AgentWriteHints{StartWrite: true},
			}); err != nil {
				t.Fatalf("start: %v", err)
			}
			suspended := clone(running)
			suspended.Phase = string(state.PhaseSuspended)
			if err := db.observe(ctx, obs, store.AgentWrite{
				Op: store.AgentWriteStatus, Before: clone(running), After: clone(suspended), Now: now.Add(2 * time.Second),
			}); err != nil {
				t.Fatalf("suspend: %v", err)
			}
			rows := db.rows()
			if len(rows) != 3 {
				t.Fatalf("telemetry=%v: got %d rows, want 3 (created, started, suspended)", telemetryOn, len(rows))
			}
			ext, err := UnmarshalTriggerExt(rows[2].TriggerExt)
			if err != nil {
				t.Fatalf("UnmarshalTriggerExt: %v", err)
			}
			if ext.Stage != TriggerStageSuspended || ext.StopKind != tc.StopKindSuspended {
				t.Fatalf("telemetry=%v: got ext=%+v, want stage=suspended stop_kind=suspended", telemetryOn, ext)
			}
		}
	})
}
