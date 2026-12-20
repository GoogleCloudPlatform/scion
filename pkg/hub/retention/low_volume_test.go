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

package retention

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"
)

type fakeLowVolumeStore struct {
	order         []string
	runCounts     []int
	reqCounts     []int
	dispatchCount []int

	runErr      error
	reqErr      error
	dispatchErr error

	lastRunCutoff      time.Time
	lastReqCutoff      time.Time
	lastDispatchCutoff time.Time
	lastLimit          int
}

func (f *fakeLowVolumeStore) PurgeOldCommandRuns(_ context.Context, before time.Time, limit int) (int, error) {
	f.order = append(f.order, "command_runs")
	f.lastRunCutoff = before
	f.lastLimit = limit
	if f.runErr != nil {
		return 0, f.runErr
	}
	if len(f.runCounts) == 0 {
		return 0, nil
	}
	n := f.runCounts[0]
	f.runCounts = f.runCounts[1:]
	return n, nil
}

func (f *fakeLowVolumeStore) PurgeOldCommandRequests(_ context.Context, before time.Time, limit int) (int, error) {
	f.order = append(f.order, "command_requests")
	f.lastReqCutoff = before
	f.lastLimit = limit
	if f.reqErr != nil {
		return 0, f.reqErr
	}
	if len(f.reqCounts) == 0 {
		return 0, nil
	}
	n := f.reqCounts[0]
	f.reqCounts = f.reqCounts[1:]
	return n, nil
}

func (f *fakeLowVolumeStore) PurgeTerminalBrokerDispatches(_ context.Context, before time.Time, limit int) (int, error) {
	f.order = append(f.order, "broker_dispatch")
	f.lastDispatchCutoff = before
	f.lastLimit = limit
	if f.dispatchErr != nil {
		return 0, f.dispatchErr
	}
	if len(f.dispatchCount) == 0 {
		return 0, nil
	}
	n := f.dispatchCount[0]
	f.dispatchCount = f.dispatchCount[1:]
	return n, nil
}

type fakeArtifactPurger struct {
	counts     []int
	err        error
	lastCutoff time.Time
	calls      int
}

func (f *fakeArtifactPurger) PurgeArtifactEvents(_ context.Context, before time.Time, _ int) (int, error) {
	f.calls++
	f.lastCutoff = before
	if f.err != nil {
		return 0, f.err
	}
	if len(f.counts) == 0 {
		return 0, nil
	}
	n := f.counts[0]
	f.counts = f.counts[1:]
	return n, nil
}

func TestLowVolumeSweeper_DrainsBoundedBatchesAndRespectsOrder(t *testing.T) {
	fixedNow := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	st := &fakeLowVolumeStore{
		runCounts:     []int{10, 10, 3}, // 3 batches, stops on partial batch (3 < 10)
		reqCounts:     []int{10, 10, 10, 10},
		dispatchCount: []int{4},
	}
	art := &fakeArtifactPurger{
		counts: []int{10, 2},
	}
	sweeper := NewLowVolumeSweeper(LowVolumeDeps{
		Store:         st,
		ArtifactStore: func() ArtifactEventPurger { return art },
		Now:           func() time.Time { return fixedNow },
		Logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
		Config: LowVolumeConfig{
			BatchSize:          10,
			MaxBatchesPerTable: 3, // caps reqCounts at 3 batches (30 rows)
		},
	})

	res := sweeper.SweepOnce(context.Background())

	if res.CommandRuns != 23 {
		t.Fatalf("CommandRuns = %d, want 23", res.CommandRuns)
	}
	if res.CommandRequests != 30 {
		t.Fatalf("CommandRequests = %d, want 30 (capped at MaxBatchesPerTable=3)", res.CommandRequests)
	}
	if res.BrokerDispatches != 4 {
		t.Fatalf("BrokerDispatches = %d, want 4", res.BrokerDispatches)
	}
	if res.ArtifactEvents != 12 {
		t.Fatalf("ArtifactEvents = %d, want 12", res.ArtifactEvents)
	}
	if art.calls != 2 {
		t.Fatalf("artifact purge calls = %d, want 2", art.calls)
	}
	if st.lastLimit != 10 {
		t.Fatalf("batch limit = %d, want 10", st.lastLimit)
	}

	// Verify command_runs are purged before command_requests.
	firstRunIdx, firstReqIdx := -1, -1
	for i, op := range st.order {
		if op == "command_runs" && firstRunIdx == -1 {
			firstRunIdx = i
		}
		if op == "command_requests" && firstReqIdx == -1 {
			firstReqIdx = i
		}
	}
	if firstRunIdx == -1 || firstReqIdx == -1 || firstRunIdx >= firstReqIdx {
		t.Fatalf("expected command_runs before command_requests, order = %v", st.order)
	}

	// Verify default retention cutoffs.
	if want := fixedNow.Add(-DefaultCommandRunRetention); !st.lastRunCutoff.Equal(want) {
		t.Fatalf("run cutoff = %v, want %v", st.lastRunCutoff, want)
	}
	if want := fixedNow.Add(-DefaultCommandRequestRetention); !st.lastReqCutoff.Equal(want) {
		t.Fatalf("request cutoff = %v, want %v", st.lastReqCutoff, want)
	}
	if want := fixedNow.Add(-DefaultBrokerDispatchRetention); !st.lastDispatchCutoff.Equal(want) {
		t.Fatalf("dispatch cutoff = %v, want %v", st.lastDispatchCutoff, want)
	}
	if want := fixedNow.Add(-DefaultArtifactEventRetention); !art.lastCutoff.Equal(want) {
		t.Fatalf("artifact cutoff = %v, want %v", art.lastCutoff, want)
	}
}

func TestLowVolumeSweeper_ContinuesAfterTableErrorAndHandlesNilArtifactStore(t *testing.T) {
	fixedNow := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	st := &fakeLowVolumeStore{
		runErr:        errors.New("transient db error"),
		reqCounts:     []int{5},
		dispatchCount: []int{2},
	}
	sweeper := NewLowVolumeSweeper(LowVolumeDeps{
		Store:         st,
		ArtifactStore: func() ArtifactEventPurger { return nil },
		Now:           func() time.Time { return fixedNow },
		Logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
	})

	res := sweeper.SweepOnce(context.Background())

	if res.CommandRuns != 0 {
		t.Fatalf("CommandRuns = %d, want 0 on error", res.CommandRuns)
	}
	if res.CommandRequests != 5 {
		t.Fatalf("CommandRequests = %d, want 5 (must continue after command_runs error)", res.CommandRequests)
	}
	if res.BrokerDispatches != 2 {
		t.Fatalf("BrokerDispatches = %d, want 2", res.BrokerDispatches)
	}
	if res.ArtifactEvents != 0 {
		t.Fatalf("ArtifactEvents = %d, want 0 when artifact store is nil", res.ArtifactEvents)
	}
}
