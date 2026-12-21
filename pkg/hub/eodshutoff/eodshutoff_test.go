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

package eodshutoff

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type fakeDeps struct {
	mu            sync.Mutex
	expDisabled   bool
	settings      Settings
	idleExp       bool
	agents        []store.Agent
	listErr       error
	listCalls     int
	lastFilter    store.AgentFilter
	deleteNoopIDs map[string]bool
	state         State
	readStateErr  error
	writeStateErr error
	writeStates   []State
	writeHook     func(st State)
	writeCtxErrs  []error
	auditCtxErrs  []error
	stopFn        func(ctx context.Context, agent *store.Agent) (StopOutcome, error)
	stoppedIDs    []string
	audits        []SweepSummary
	maxInFlight   atomic.Int32
	curInFlight   atomic.Int32
	stopLatency   time.Duration
}

func (f *fakeDeps) ExperimentEnabled() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return !f.expDisabled
}

func (f *fakeDeps) Settings() Settings {
	f.mu.Lock()
	defer f.mu.Unlock()
	cp := f.settings
	cp.ExemptProjects = append([]string(nil), f.settings.ExemptProjects...)
	return cp
}

func (f *fakeDeps) IdleSuspendExperimentEnabled() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.idleExp
}

func (f *fakeDeps) ListTargetAgents(_ context.Context, filter store.AgentFilter) ([]store.Agent, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listCalls++
	f.lastFilter = filter
	if f.listErr != nil {
		return nil, f.listErr
	}
	out := make([]store.Agent, len(f.agents))
	copy(out, f.agents)
	return out, nil
}

func (f *fakeDeps) DeleteStopNoop(agent *store.Agent) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.deleteNoopIDs[agent.ID]
}

func (f *fakeDeps) ReadState(_ context.Context) (State, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.readStateErr != nil {
		return State{}, f.readStateErr
	}
	return f.state, nil
}

func (f *fakeDeps) UpdateState(ctx context.Context, fn func(cur State) (State, bool)) error {
	f.mu.Lock()
	f.writeCtxErrs = append(f.writeCtxErrs, ctx.Err())
	if f.writeStateErr != nil {
		err := f.writeStateErr
		f.mu.Unlock()
		return err
	}
	next, write := fn(f.state)
	if !write {
		f.mu.Unlock()
		return nil
	}
	f.state = next
	f.writeStates = append(f.writeStates, next)
	hook := f.writeHook
	f.mu.Unlock()
	if hook != nil {
		hook(next)
	}
	return nil
}

func (f *fakeDeps) StopAgent(ctx context.Context, agent *store.Agent) (StopOutcome, error) {
	cur := f.curInFlight.Add(1)
	defer f.curInFlight.Add(-1)
	for {
		prev := f.maxInFlight.Load()
		if cur <= prev || f.maxInFlight.CompareAndSwap(prev, cur) {
			break
		}
	}
	if f.stopLatency > 0 {
		time.Sleep(f.stopLatency)
	}
	f.mu.Lock()
	fn := f.stopFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, agent)
	}
	f.mu.Lock()
	f.stoppedIDs = append(f.stoppedIDs, agent.ID)
	f.mu.Unlock()
	return StopOutcomeStopped, nil
}

func (f *fakeDeps) EmitSweepAudit(ctx context.Context, summary SweepSummary) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.auditCtxErrs = append(f.auditCtxErrs, ctx.Err())
	f.audits = append(f.audits, summary)
}

func mustLoadTZ(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatalf("LoadLocation(%q): %v", name, err)
	}
	return loc
}

func TestWindowFor_NormalAndMidnightCrossing(t *testing.T) {
	edmonton := mustLoadTZ(t, "America/Edmonton")

	// Normal winter day: 2026-12-15 17:00 MST (UTC-7) = 2026-12-16 00:00 UTC.
	at1659 := time.Date(2026, 12, 15, 16, 59, 59, 0, edmonton)
	if inWin, _, _ := WindowFor(at1659, 17, 0, edmonton, DefaultFireWindow); inWin {
		t.Fatal("16:59:59 must not be inside [17:00, 17:15)")
	}

	at1700 := time.Date(2026, 12, 15, 17, 0, 0, 0, edmonton)
	inWin, day, _ := WindowFor(at1700, 17, 0, edmonton, DefaultFireWindow)
	if !inWin || day != "2026-12-15" {
		t.Fatalf("17:00: got (%v, %q), want (true, 2026-12-15)", inWin, day)
	}

	at1714 := time.Date(2026, 12, 15, 17, 14, 59, 0, edmonton)
	inWin, day, _ = WindowFor(at1714, 17, 0, edmonton, DefaultFireWindow)
	if !inWin || day != "2026-12-15" {
		t.Fatalf("17:14:59: got (%v, %q), want (true, 2026-12-15)", inWin, day)
	}

	at1715 := time.Date(2026, 12, 15, 17, 15, 0, 0, edmonton)
	if inWin, _, _ := WindowFor(at1715, 17, 0, edmonton, DefaultFireWindow); inWin {
		t.Fatal("17:15:00 must be outside [17:00, 17:15)")
	}

	at1930 := time.Date(2026, 12, 15, 19, 30, 0, 0, edmonton)
	if inWin, _, _ := WindowFor(at1930, 17, 0, edmonton, DefaultFireWindow); inWin {
		t.Fatal("19:30:00 must be outside [17:00, 17:15)")
	}

	// Midnight crossing: scheduled 23:55, tick at 00:04 next local day.
	at0004 := time.Date(2026, 12, 16, 0, 4, 0, 0, edmonton)
	inWin, day, _ = WindowFor(at0004, 23, 55, edmonton, DefaultFireWindow)
	if !inWin || day != "2026-12-15" {
		t.Fatalf("23:55 crossing midnight at 00:04: got (%v, %q), want (true, 2026-12-15)", inWin, day)
	}
	at0010 := time.Date(2026, 12, 16, 0, 10, 0, 0, edmonton)
	if inWin, _, _ := WindowFor(at0010, 23, 55, edmonton, DefaultFireWindow); inWin {
		t.Fatal("00:10:00 must be outside [23:55, 00:10)")
	}
}

func TestWindowFor_DSTTransitions(t *testing.T) {
	edmonton := mustLoadTZ(t, "America/Edmonton")

	// Spring-forward: 2026-03-08 02:00 MST -> 03:00 MDT. 02:30 does not exist.
	// Must NOT fire early at 01:30 MST; must fire once at 03:00 MDT (end of gap).
	earlyMST := time.Date(2026, 3, 8, 8, 30, 0, 0, time.UTC) // 01:30 MST
	if inWin, _, _ := WindowFor(earlyMST, 2, 30, edmonton, DefaultFireWindow); inWin {
		t.Fatal("DST spring-forward 02:30 must not fire early at 01:30 MST")
	}
	atGapEnd := time.Date(2026, 3, 8, 9, 0, 0, 0, time.UTC) // 03:00 MDT
	inWin, day, _ := WindowFor(atGapEnd, 2, 30, edmonton, DefaultFireWindow)
	if !inWin || day != "2026-03-08" {
		t.Fatalf("DST spring-forward 02:30 at 03:00 MDT: got (%v, %q), want (true, 2026-03-08)", inWin, day)
	}
	afterGapWin := time.Date(2026, 3, 8, 9, 15, 0, 0, time.UTC) // 03:15 MDT
	if inWin, _, _ := WindowFor(afterGapWin, 2, 30, edmonton, DefaultFireWindow); inWin {
		t.Fatal("DST spring-forward 03:15 MDT must be outside [03:00, 03:15)")
	}

	// Fall-back: 2026-11-01 02:00 MDT -> 01:00 MST. 01:30 happens twice:
	// first at 07:30 UTC (01:30 MDT), second at 08:30 UTC (01:30 MST).
	// Must fire ONLY at the first occurrence (07:30 UTC).
	firstOcc := time.Date(2026, 11, 1, 7, 30, 0, 0, time.UTC)
	inWin, day, _ = WindowFor(firstOcc, 1, 30, edmonton, DefaultFireWindow)
	if !inWin || day != "2026-11-01" {
		t.Fatalf("DST fall-back first 01:30 MDT: got (%v, %q), want (true, 2026-11-01)", inWin, day)
	}
	secondOcc := time.Date(2026, 11, 1, 8, 30, 0, 0, time.UTC)
	if inWin, _, _ := WindowFor(secondOcc, 1, 30, edmonton, DefaultFireWindow); inWin {
		t.Fatal("DST fall-back second 01:30 MST must NOT match a second fire window")
	}
}

func TestRunner_DisabledAndOutsideWindowAndEnableAfterWindow(t *testing.T) {
	edmonton := mustLoadTZ(t, "America/Edmonton")
	now := time.Date(2026, 12, 15, 17, 2, 0, 0, edmonton)

	deps := &fakeDeps{
		settings: Settings{
			Enabled:  false,
			Time:     "17:00",
			Timezone: "America/Edmonton",
		},
		agents: []store.Agent{{ID: "a1", ProjectID: "p1", Phase: string(state.PhaseRunning)}},
	}
	r := NewRunner(deps, nil)
	r.Now = func() time.Time { return now }

	// Disabled -> no-op.
	r.RunTick(context.Background())
	if deps.listCalls != 0 || len(deps.stoppedIDs) != 0 {
		t.Fatalf("disabled runner should not list or stop agents, listCalls=%d stopped=%v", deps.listCalls, deps.stoppedIDs)
	}

	// Enable at 19:30 for 17:00 -> must NOT fire today.
	deps.settings.Enabled = true
	now = time.Date(2026, 12, 15, 19, 30, 0, 0, edmonton)
	r.RunTick(context.Background())
	if deps.listCalls != 0 || len(deps.stoppedIDs) != 0 {
		t.Fatalf("enabling 17:00 at 19:30 must not stop agents, listCalls=%d stopped=%v", deps.listCalls, deps.stoppedIDs)
	}

	// Next day at 17:00 -> fires!
	now = time.Date(2026, 12, 16, 17, 0, 0, 0, edmonton)
	r.RunTick(context.Background())
	if len(deps.stoppedIDs) != 1 || deps.stoppedIDs[0] != "a1" {
		t.Fatalf("next day at 17:00: stopped=%v, want [a1]", deps.stoppedIDs)
	}
	if deps.state.LastFiredDate != "2026-12-16" {
		t.Fatalf("LastFiredDate = %q, want 2026-12-16", deps.state.LastFiredDate)
	}
}

func TestRunner_OncePerDayRestartFailoverAndManualStartAfterSweep(t *testing.T) {
	edmonton := mustLoadTZ(t, "America/Edmonton")
	now := time.Date(2026, 12, 15, 17, 4, 0, 0, edmonton)

	deps := &fakeDeps{
		settings: Settings{
			Enabled:        true,
			Time:           "17:00",
			Timezone:       "America/Edmonton",
			ExemptProjects: []string{"proj-exempt"},
		},
		idleExp: true,
		agents: []store.Agent{
			{ID: "a-run", ProjectID: "proj-1", Phase: string(state.PhaseRunning), RunIntent: store.RunIntentRunning},
			{ID: "a-exempt", ProjectID: "proj-exempt", Phase: string(state.PhaseRunning), RunIntent: store.RunIntentRunning},
			{ID: "a-deleting", ProjectID: "proj-1", Phase: string(state.PhaseRunning), RunIntent: store.RunIntentRunning},
		},
		deleteNoopIDs: map[string]bool{"a-deleting": true},
	}

	// Replica A recovers at 17:04 inside [17:00, 17:15) -> fires once.
	replicaA := NewRunner(deps, nil)
	replicaA.Now = func() time.Time { return now }
	replicaA.RunTick(context.Background())

	if len(deps.stoppedIDs) != 1 || deps.stoppedIDs[0] != "a-run" {
		t.Fatalf("stopped=%v, want [a-run]", deps.stoppedIDs)
	}
	if !deps.lastFilter.OrActiveIdleClaim {
		t.Error("expected OrActiveIdleClaim=true when idle-suspend experiment enabled")
	}
	if deps.state.LastFiredDate != "2026-12-15" || deps.state.LastStoppedCount != 1 || deps.state.LastSkippedCount != 1 {
		t.Fatalf("unexpected persisted state: %+v", deps.state)
	}
	if len(deps.audits) != 1 || deps.audits[0].Stopped != 1 || deps.audits[0].SkippedExempt != 1 {
		t.Fatalf("unexpected audit summary: %+v", deps.audits)
	}

	// User manually starts a new agent at 17:05, and Replica B ticks at 17:06.
	deps.agents = append(deps.agents, store.Agent{
		ID: "a-manual-1705", ProjectID: "proj-1", Phase: string(state.PhaseRunning), RunIntent: store.RunIntentRunning,
	})
	now = time.Date(2026, 12, 15, 17, 6, 0, 0, edmonton)
	replicaB := NewRunner(deps, nil)
	replicaB.Now = func() time.Time { return now }
	replicaB.RunTick(context.Background())

	// Must NOT fire again on 2026-12-15; a-manual-1705 must remain untouched!
	if len(deps.stoppedIDs) != 1 {
		t.Fatalf("manual agent started after sweep must not be stopped again, stopped=%v", deps.stoppedIDs)
	}
}

func TestRunner_WatermarkPersistedBeforeStopAndWriteFailureAborts(t *testing.T) {
	utc := time.UTC
	now := time.Date(2026, 12, 15, 17, 0, 0, 0, utc)

	deps := &fakeDeps{
		settings: Settings{Enabled: true, Time: "17:00", Timezone: "UTC"},
		agents:   []store.Agent{{ID: "a1", ProjectID: "p1", Phase: string(state.PhaseRunning)}},
	}

	// WriteState failure must abort BEFORE stopping any agent so next tick retries.
	deps.writeStateErr = errors.New("db unavailable")
	r := NewRunner(deps, nil)
	r.Now = func() time.Time { return now }
	r.RunTick(context.Background())
	if len(deps.stoppedIDs) != 0 {
		t.Fatalf("WriteState failure must not stop agents, stopped=%v", deps.stoppedIDs)
	}

	// Next tick at 17:01 succeeds; verify watermark is already written when StopAgent executes.
	deps.writeStateErr = nil
	var seenWatermarkDuringStop string
	deps.stopFn = func(_ context.Context, a *store.Agent) (StopOutcome, error) {
		deps.mu.Lock()
		seenWatermarkDuringStop = deps.state.LastFiredDate
		deps.stoppedIDs = append(deps.stoppedIDs, a.ID)
		deps.mu.Unlock()
		return StopOutcomeStopped, nil
	}
	now = time.Date(2026, 12, 15, 17, 1, 0, 0, utc)
	r.RunTick(context.Background())
	if seenWatermarkDuringStop != "2026-12-15" {
		t.Fatalf("watermark must be persisted before StopAgent runs, got %q", seenWatermarkDuringStop)
	}
	if len(deps.stoppedIDs) != 1 {
		t.Fatalf("expected retry tick to stop a1, stopped=%v", deps.stoppedIDs)
	}
}

func TestRunner_BoundedConcurrencyAndLiveConfigUpdate(t *testing.T) {
	utc := time.UTC
	now := time.Date(2026, 12, 15, 17, 0, 0, 0, utc)

	agents := make([]store.Agent, 15)
	for i := range agents {
		agents[i] = store.Agent{ID: "a-" + string(rune('a'+i)), ProjectID: "p1", Phase: string(state.PhaseRunning)}
	}
	deps := &fakeDeps{
		settings:    Settings{Enabled: true, Time: "18:00", Timezone: "UTC"},
		agents:      agents,
		stopLatency: 10 * time.Millisecond,
	}
	r := NewRunner(deps, nil)
	r.Now = func() time.Time { return now }

	// At 17:00 with time=18:00 -> does not fire.
	r.RunTick(context.Background())
	if len(deps.stoppedIDs) != 0 {
		t.Fatalf("should not fire at 17:00 when configured for 18:00")
	}

	// Live config update changes time to 17:00 without recreating Runner -> fires!
	deps.mu.Lock()
	deps.settings.Time = "17:00"
	deps.mu.Unlock()
	r.RunTick(context.Background())

	if len(deps.stoppedIDs) != 15 {
		t.Fatalf("expected 15 agents stopped, got %d", len(deps.stoppedIDs))
	}
	if peak := deps.maxInFlight.Load(); peak > DefaultMaxConcurrency {
		t.Fatalf("concurrency exceeded cap: peak=%d, cap=%d", peak, DefaultMaxConcurrency)
	}
}

func TestRunner_InvalidLiveConfigFailsSafe(t *testing.T) {
	deps := &fakeDeps{
		settings: Settings{Enabled: true, Time: "not-a-time", Timezone: "Local"},
		agents:   []store.Agent{{ID: "a1", ProjectID: "p1", Phase: string(state.PhaseRunning)}},
	}
	r := NewRunner(deps, nil)
	r.RunTick(context.Background())
	if deps.listCalls != 0 || len(deps.stoppedIDs) != 0 {
		t.Fatalf("invalid live config must fail safe without listing/stopping agents")
	}
}

func TestRunner_WestwardDateLineTimezoneShiftDoesNotDoubleFire(t *testing.T) {
	tokyo := mustLoadTZ(t, "Asia/Tokyo")
	// 2026-12-16 17:00 JST = 2026-12-16 08:00 UTC.
	now := time.Date(2026, 12, 16, 17, 0, 0, 0, tokyo)

	deps := &fakeDeps{
		settings: Settings{Enabled: true, Time: "17:00", Timezone: "Asia/Tokyo"},
		agents:   []store.Agent{{ID: "a1", ProjectID: "p1", Phase: string(state.PhaseRunning)}},
	}
	r := NewRunner(deps, nil)
	r.Now = func() time.Time { return now }

	r.RunTick(context.Background())
	if len(deps.stoppedIDs) != 1 || deps.state.LastFiredDate != "2026-12-16" {
		t.Fatalf("Tokyo tick: stopped=%v state=%+v", deps.stoppedIDs, deps.state)
	}

	// Admin shifts timezone westward across the date line to Pacific/Midway (UTC-11):
	// at 2026-12-16 08:05 UTC, Midway local time is 2026-12-15 21:05 -> localDay=2026-12-15 (< 2026-12-16).
	deps.mu.Lock()
	deps.settings.Timezone = "Pacific/Midway"
	deps.settings.Time = "21:05"
	deps.mu.Unlock()
	now = time.Date(2026, 12, 16, 8, 5, 0, 0, time.UTC)

	r.RunTick(context.Background())
	if len(deps.stoppedIDs) != 1 {
		t.Fatalf("westward date-line TZ shift must not trigger a second sweep, stopped=%v", deps.stoppedIDs)
	}

	// Once the new timezone advances past LastFiredDate (2026-12-17 21:05 Midway = 2026-12-18 08:05 UTC), it fires again.
	now = time.Date(2026, 12, 18, 8, 5, 0, 0, time.UTC)
	r.RunTick(context.Background())
	if len(deps.stoppedIDs) != 2 || deps.state.LastFiredDate != "2026-12-17" {
		t.Fatalf("next calendar day past LastFiredDate should fire again: stopped=%v state=%+v", deps.stoppedIDs, deps.state)
	}
}

func TestWorker_AsyncHandoffNonBlockingDedupAndShutdown(t *testing.T) {
	lifeCtx, cancelLife := context.WithCancel(context.Background())
	defer cancelLife()

	started := make(chan string, 4)
	release := make(chan struct{})

	deps := &fakeDeps{
		settings: Settings{Enabled: true, Time: "17:00", Timezone: "UTC"},
		agents: []store.Agent{
			{ID: "a1", ProjectID: "p1", Phase: string(state.PhaseRunning)},
			{ID: "a2", ProjectID: "p1", Phase: string(state.PhaseRunning)},
		},
	}
	deps.stopFn = func(ctx context.Context, a *store.Agent) (StopOutcome, error) {
		started <- a.ID
		select {
		case <-release:
			deps.mu.Lock()
			deps.stoppedIDs = append(deps.stoppedIDs, a.ID)
			deps.mu.Unlock()
			return StopOutcomeStopped, nil
		case <-ctx.Done():
			return StopOutcomeError, ctx.Err()
		}
	}

	worker := NewWorker(deps, func() context.Context { return lifeCtx })
	worker.MaxConcurrency = 2
	r := NewRunner(deps, worker)
	r.Now = func() time.Time { return time.Date(2026, 12, 15, 17, 0, 0, 0, time.UTC) }

	// Tick must return immediately without blocking on broker stop I/O.
	tickStart := time.Now()
	r.RunTick(context.Background())
	if elapsed := time.Since(tickStart); elapsed > 200*time.Millisecond {
		t.Fatalf("RunTick blocked for %v; must hand off asynchronously without broker I/O", elapsed)
	}

	// Wait until both stops are in flight.
	for i := 0; i < 2; i++ {
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for async worker to start stops")
		}
	}

	// Duplicate enqueue while in flight is rejected cleanly.
	if worker.Enqueue(SweepRequest{Targets: deps.agents}) {
		t.Fatal("expected duplicate enqueue of in-flight agents to be deduplicated")
	}

	// Simulate Hub shutdown: cancel server-lifetime ctx and call Stop(ctx).
	// Stop must wait for in-flight stops to unwind cleanly, and post-sweep
	// state + audit persistence must still receive a fresh non-cancelled ctx.
	cancelLife()
	stopDone := make(chan struct{})
	go func() {
		worker.Stop(context.Background())
		close(stopDone)
	}()

	select {
	case <-stopDone:
	case <-time.After(2 * time.Second):
		t.Fatal("worker.Stop did not unwind after lifetime ctx cancellation")
	}

	// After Halt/Stop, further enqueues are rejected.
	if worker.Enqueue(SweepRequest{Targets: []store.Agent{{ID: "a3", ProjectID: "p1"}}}) {
		t.Fatal("worker accepted enqueue after Stop")
	}

	deps.mu.Lock()
	defer deps.mu.Unlock()
	if len(deps.writeCtxErrs) < 2 {
		t.Fatalf("expected watermark write + final count write, got %d writes", len(deps.writeCtxErrs))
	}
	if lastErr := deps.writeCtxErrs[len(deps.writeCtxErrs)-1]; lastErr != nil {
		t.Errorf("post-sweep WriteState received cancelled context: %v", lastErr)
	}
	if len(deps.auditCtxErrs) != 1 || deps.auditCtxErrs[0] != nil {
		t.Errorf("post-sweep EmitSweepAudit received cancelled context: %v", deps.auditCtxErrs)
	}
}

func TestWorker_IndependentPerAgentTimeoutsDoNotStarveFleet(t *testing.T) {
	// With MaxConcurrency=2 and AgentStopTimeout=40ms:
	// First 2 agents hang until their own per-agent deadline expires, then
	// the next 4 agents must each get a fresh 40ms timeout and succeed
	// (no fleet-wide cap starving subsequent waves).
	agents := []store.Agent{
		{ID: "slow-1", ProjectID: "p1", Phase: string(state.PhaseRunning)},
		{ID: "slow-2", ProjectID: "p1", Phase: string(state.PhaseRunning)},
		{ID: "fast-1", ProjectID: "p1", Phase: string(state.PhaseRunning)},
		{ID: "fast-2", ProjectID: "p1", Phase: string(state.PhaseRunning)},
		{ID: "fast-3", ProjectID: "p1", Phase: string(state.PhaseRunning)},
		{ID: "fast-4", ProjectID: "p1", Phase: string(state.PhaseRunning)},
	}
	deps := &fakeDeps{
		settings: Settings{Enabled: true, Time: "17:00", Timezone: "UTC"},
		agents:   agents,
	}
	deps.stopFn = func(ctx context.Context, a *store.Agent) (StopOutcome, error) {
		if a.ID == "slow-1" || a.ID == "slow-2" {
			<-ctx.Done()
			return StopOutcomeError, ctx.Err()
		}
		if ctx.Err() != nil {
			return StopOutcomeError, ctx.Err()
		}
		deps.mu.Lock()
		deps.stoppedIDs = append(deps.stoppedIDs, a.ID)
		deps.mu.Unlock()
		return StopOutcomeStopped, nil
	}

	worker := NewWorker(deps, nil)
	worker.MaxConcurrency = 2
	worker.AgentStopTimeout = 40 * time.Millisecond

	r := NewRunner(deps, worker)
	r.Now = func() time.Time { return time.Date(2026, 12, 15, 17, 0, 0, 0, time.UTC) }
	r.RunTick(context.Background())

	waitCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := worker.Wait(waitCtx); err != nil {
		t.Fatalf("worker.Wait: %v", err)
	}

	deps.mu.Lock()
	defer deps.mu.Unlock()
	if len(deps.stoppedIDs) != 4 {
		t.Fatalf("expected all 4 fast agents stopped despite 2 timed-out slow agents, got %v", deps.stoppedIDs)
	}
	if deps.state.LastStoppedCount != 4 || deps.state.LastFailedCount != 2 {
		t.Fatalf("unexpected final state counts: %+v", deps.state)
	}
	if len(deps.audits) != 1 || deps.audits[0].Stopped != 4 || deps.audits[0].Failed != 2 {
		t.Fatalf("unexpected sweep audit: %+v", deps.audits)
	}
}

func TestRunner_HaltBeforeOrDuringEnqueuePreservesWatermarkForHAFailover(t *testing.T) {
	now := time.Date(2026, 12, 15, 17, 0, 0, 0, time.UTC)

	t.Run("halted_before_watermark_write", func(t *testing.T) {
		deps := &fakeDeps{
			settings: Settings{Enabled: true, Time: "17:00", Timezone: "UTC"},
			state:    State{LastFiredDate: "2026-12-14"},
			agents:   []store.Agent{{ID: "a1", ProjectID: "p1", Phase: string(state.PhaseRunning)}},
		}
		haltedWorker := NewWorker(deps, nil)
		haltedWorker.Halt()

		r := NewRunner(deps, haltedWorker)
		r.Now = func() time.Time { return now }
		r.RunTick(context.Background())

		if len(deps.writeStates) != 0 {
			t.Fatalf("halted worker must not write watermark, wrote %+v", deps.writeStates)
		}
		if deps.state.LastFiredDate != "2026-12-14" {
			t.Fatalf("prior watermark must remain intact, got %q", deps.state.LastFiredDate)
		}

		// Healthy HA replica picks up the sweep cleanly on the next tick.
		healthyWorker := NewWorker(deps, nil)
		healthyRunner := NewRunner(deps, healthyWorker)
		healthyRunner.Now = func() time.Time { return now.Add(time.Minute) }
		healthyRunner.RunTick(context.Background())
		if err := healthyWorker.Wait(context.Background()); err != nil {
			t.Fatalf("healthyWorker.Wait: %v", err)
		}
		if len(deps.stoppedIDs) != 1 || deps.state.LastFiredDate != "2026-12-15" {
			t.Fatalf("healthy replica did not fire after halted replica skipped: stopped=%v state=%+v", deps.stoppedIDs, deps.state)
		}
	})

	t.Run("halted_between_write_and_enqueue_reverts_watermark", func(t *testing.T) {
		deps := &fakeDeps{
			settings: Settings{Enabled: true, Time: "17:00", Timezone: "UTC"},
			state:    State{LastFiredDate: "2026-12-14"},
			agents:   []store.Agent{{ID: "a1", ProjectID: "p1", Phase: string(state.PhaseRunning)}},
		}
		racingWorker := NewWorker(deps, nil)
		// Simulate BeginShutdown calling Halt() right after WriteState commits
		// the new watermark and right before Worker.Enqueue(req) runs.
		var haltedOnce sync.Once
		deps.writeHook = func(st State) {
			if st.LastFiredDate == "2026-12-15" {
				haltedOnce.Do(func() { racingWorker.Halt() })
			}
		}

		r := NewRunner(deps, racingWorker)
		r.Now = func() time.Time { return now }
		r.RunTick(context.Background())

		if deps.state.LastFiredDate != "2026-12-14" {
			t.Fatalf("watermark must revert to prior 2026-12-14 when Halt races Enqueue, got %q", deps.state.LastFiredDate)
		}
		if len(deps.stoppedIDs) != 0 {
			t.Fatalf("halted worker must not stop agents, stopped=%v", deps.stoppedIDs)
		}

		// Clear hook and verify healthy HA replica fires on the next tick.
		deps.mu.Lock()
		deps.writeHook = nil
		deps.mu.Unlock()
		healthyWorker := NewWorker(deps, nil)
		healthyRunner := NewRunner(deps, healthyWorker)
		healthyRunner.Now = func() time.Time { return now.Add(time.Minute) }
		healthyRunner.RunTick(context.Background())
		if err := healthyWorker.Wait(context.Background()); err != nil {
			t.Fatalf("healthyWorker.Wait: %v", err)
		}
		if len(deps.stoppedIDs) != 1 || deps.state.LastFiredDate != "2026-12-15" {
			t.Fatalf("healthy replica did not fire after watermark revert: stopped=%v state=%+v", deps.stoppedIDs, deps.state)
		}
	})
}

func TestWorker_HaltMidBatchStopsLaunchingRemainingTargetsWithoutCtxCancel(t *testing.T) {
	// Simulate BeginShutdown() window: Halt() runs while server-lifetime ctx is
	// NOT yet cancelled (during up to 30s HTTP drain). Only the agent already
	// in flight finishes; remaining queued targets must never call StopAgent.
	started := make(chan string, 3)
	release := make(chan struct{})

	deps := &fakeDeps{
		settings: Settings{Enabled: true, Time: "17:00", Timezone: "UTC"},
		agents: []store.Agent{
			{ID: "a1", ProjectID: "p1", Phase: string(state.PhaseRunning)},
			{ID: "a2", ProjectID: "p1", Phase: string(state.PhaseRunning)},
			{ID: "a3", ProjectID: "p1", Phase: string(state.PhaseRunning)},
		},
	}
	var called []string
	deps.stopFn = func(_ context.Context, a *store.Agent) (StopOutcome, error) {
		deps.mu.Lock()
		called = append(called, a.ID)
		deps.mu.Unlock()
		started <- a.ID
		<-release
		deps.mu.Lock()
		deps.stoppedIDs = append(deps.stoppedIDs, a.ID)
		deps.mu.Unlock()
		return StopOutcomeStopped, nil
	}

	worker := NewWorker(deps, context.Background)
	worker.MaxConcurrency = 1

	r := NewRunner(deps, worker)
	r.Now = func() time.Time { return time.Date(2026, 12, 15, 17, 0, 0, 0, time.UTC) }
	r.RunTick(context.Background())

	select {
	case id := <-started:
		if id != "a1" {
			t.Fatalf("expected a1 to start first, got %q", id)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for a1 to start")
	}

	// Halt() WITHOUT cancelling baseCtx.
	worker.Halt()
	close(release)

	waitCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := worker.Wait(waitCtx); err != nil {
		t.Fatalf("worker.Wait: %v", err)
	}

	deps.mu.Lock()
	defer deps.mu.Unlock()
	if len(called) != 1 || called[0] != "a1" {
		t.Fatalf("Halt mid-batch must not launch remaining targets a2/a3; StopAgent called for %v", called)
	}
	if deps.state.LastStoppedCount != 1 || deps.state.LastFailedCount != 2 {
		t.Fatalf("expected 1 stopped and 2 halted-failed counts, got %+v", deps.state)
	}
	if deps.state.LastFiredDate != "2026-12-15" {
		t.Fatalf("partial sweep must keep LastFiredDate=2026-12-15, got %q", deps.state.LastFiredDate)
	}
}

func TestRunner_ExperimentDisabledIsNoOp(t *testing.T) {
	deps := &fakeDeps{
		expDisabled: true,
		settings:    Settings{Enabled: true, Time: "17:00", Timezone: "UTC"},
		agents:      []store.Agent{{ID: "a1", ProjectID: "p1", Phase: string(state.PhaseRunning)}},
	}
	r := NewRunner(deps, nil)
	r.Now = func() time.Time { return time.Date(2026, 12, 15, 17, 0, 0, 0, time.UTC) }
	r.RunTick(context.Background())

	if deps.listCalls != 0 || len(deps.stoppedIDs) != 0 || len(deps.writeStates) != 0 || len(deps.audits) != 0 {
		t.Fatalf("experiment-disabled runner must be a complete no-op: listCalls=%d stopped=%v writes=%+v audits=%+v",
			deps.listCalls, deps.stoppedIDs, deps.writeStates, deps.audits)
	}
}

func TestWorker_PostEnqueuePrePopShutdownRevertsWatermarkForHAFailover(t *testing.T) {
	now := time.Date(2026, 12, 15, 17, 0, 0, 0, time.UTC)

	cases := []struct {
		name      string
		triggerFn func(w *Worker, cancelLife context.CancelFunc)
	}{
		{
			name: "halt_before_pop",
			triggerFn: func(w *Worker, _ context.CancelFunc) {
				w.Halt()
			},
		},
		{
			name: "lifetime_ctx_cancelled_before_pop",
			triggerFn: func(_ *Worker, cancelLife context.CancelFunc) {
				cancelLife()
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			lifeCtx, cancelLife := context.WithCancel(context.Background())
			defer cancelLife()

			deps := &fakeDeps{
				settings: Settings{Enabled: true, Time: "17:00", Timezone: "UTC"},
				state:    State{LastFiredDate: "2026-12-14", LastStoppedCount: 4},
				agents: []store.Agent{
					{ID: "a1", ProjectID: "p1", Phase: string(state.PhaseRunning)},
					{ID: "a2", ProjectID: "p1", Phase: string(state.PhaseRunning)},
				},
			}

			enteredRun := make(chan struct{})
			proceedPop := make(chan struct{})
			var once sync.Once

			racingWorker := NewWorker(deps, func() context.Context { return lifeCtx })
			racingWorker.beforePopHook = func() {
				once.Do(func() {
					close(enteredRun)
					<-proceedPop
				})
			}

			r := NewRunner(deps, racingWorker)
			r.Now = func() time.Time { return now }
			r.RunTick(context.Background())

			select {
			case <-enteredRun:
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for worker goroutine to reach pre-pop point")
			}

			// Watermark was persisted before Enqueue; trigger shutdown BEFORE
			// worker pops w.pending[0].
			deps.mu.Lock()
			if deps.state.LastFiredDate != "2026-12-15" {
				deps.mu.Unlock()
				t.Fatalf("expected watermark 2026-12-15 before shutdown, got %q", deps.state.LastFiredDate)
			}
			deps.mu.Unlock()

			tc.triggerFn(racingWorker, cancelLife)
			close(proceedPop)

			waitCtx, cancelWait := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancelWait()
			if err := racingWorker.Wait(waitCtx); err != nil {
				t.Fatalf("racingWorker.Wait: %v", err)
			}

			deps.mu.Lock()
			gotState := deps.state
			gotStopped := append([]string(nil), deps.stoppedIDs...)
			gotAudits := len(deps.audits)
			lastWriteCtxErr := deps.writeCtxErrs[len(deps.writeCtxErrs)-1]
			deps.mu.Unlock()

			if gotState.LastFiredDate != "2026-12-14" || gotState.LastStoppedCount != 4 {
				t.Fatalf("watermark must revert to prior 2026-12-14 (count 4), got %+v", gotState)
			}
			if len(gotStopped) != 0 {
				t.Fatalf("dropped pending sweep must stop zero agents, got %v", gotStopped)
			}
			if gotAudits != 0 {
				t.Fatalf("dropped pending sweep must emit zero sweep audits, got %d", gotAudits)
			}
			if lastWriteCtxErr != nil {
				t.Fatalf("watermark rollback WriteState received cancelled context: %v", lastWriteCtxErr)
			}

			// Healthy HA replica fires cleanly on the next minute inside the window.
			healthyWorker := NewWorker(deps, context.Background)
			healthyRunner := NewRunner(deps, healthyWorker)
			healthyRunner.Now = func() time.Time { return now.Add(time.Minute) }
			healthyRunner.RunTick(context.Background())
			if err := healthyWorker.Wait(waitCtx); err != nil {
				t.Fatalf("healthyWorker.Wait: %v", err)
			}

			deps.mu.Lock()
			defer deps.mu.Unlock()
			if len(deps.stoppedIDs) != 2 || deps.state.LastFiredDate != "2026-12-15" || deps.state.LastStoppedCount != 2 {
				t.Fatalf("healthy replica did not complete sweep after rollback: stopped=%v state=%+v", deps.stoppedIDs, deps.state)
			}
		})
	}
}

func TestWorker_RunBatchZeroDispatchShutdownRevertsWatermarkForHAFailover(t *testing.T) {
	now := time.Date(2026, 12, 15, 17, 0, 0, 0, time.UTC)

	cases := []struct {
		name      string
		stopFn    func(ctx context.Context, a *store.Agent) (StopOutcome, error)
		triggerFn func(w *Worker, cancelLife context.CancelFunc)
	}{
		{
			name: "halt_inside_runBatch_before_first_dispatch",
			triggerFn: func(w *Worker, _ context.CancelFunc) {
				w.Halt()
			},
		},
		{
			name: "lifetime_ctx_cancelled_inside_runBatch_before_first_dispatch",
			triggerFn: func(_ *Worker, cancelLife context.CancelFunc) {
				cancelLife()
			},
		},
		{
			name: "stopAgent_returns_shutdown_before_mutation",
			stopFn: func(_ context.Context, _ *store.Agent) (StopOutcome, error) {
				return StopOutcomeShutdown, errors.New("hub shutting down")
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			lifeCtx, cancelLife := context.WithCancel(context.Background())
			defer cancelLife()

			deps := &fakeDeps{
				settings: Settings{Enabled: true, Time: "17:00", Timezone: "UTC"},
				state:    State{LastFiredDate: "2026-12-14", LastStoppedCount: 3},
				agents: []store.Agent{
					{ID: "a1", ProjectID: "p1", Phase: string(state.PhaseRunning)},
					{ID: "a2", ProjectID: "p1", Phase: string(state.PhaseRunning)},
				},
				stopFn: tc.stopFn,
			}

			racingWorker := NewWorker(deps, func() context.Context { return lifeCtx })
			if tc.triggerFn != nil {
				enteredBatch := make(chan struct{})
				proceedBatch := make(chan struct{})
				var once sync.Once
				racingWorker.beforeBatchLoopHook = func() {
					once.Do(func() {
						close(enteredBatch)
						<-proceedBatch
					})
				}

				r := NewRunner(deps, racingWorker)
				r.Now = func() time.Time { return now }
				r.RunTick(context.Background())

				select {
				case <-enteredBatch:
				case <-time.After(2 * time.Second):
					t.Fatal("timed out waiting for worker to enter runBatch")
				}
				tc.triggerFn(racingWorker, cancelLife)
				close(proceedBatch)
			} else {
				r := NewRunner(deps, racingWorker)
				r.Now = func() time.Time { return now }
				r.RunTick(context.Background())
			}

			waitCtx, cancelWait := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancelWait()
			if err := racingWorker.Wait(waitCtx); err != nil {
				t.Fatalf("racingWorker.Wait: %v", err)
			}

			deps.mu.Lock()
			gotState := deps.state
			gotStopped := append([]string(nil), deps.stoppedIDs...)
			gotAudits := len(deps.audits)
			lastWriteCtxErr := deps.writeCtxErrs[len(deps.writeCtxErrs)-1]
			deps.mu.Unlock()

			if gotState.LastFiredDate != "2026-12-14" || gotState.LastStoppedCount != 3 {
				t.Fatalf("zero-dispatch shutdown abort must revert watermark to 2026-12-14 (count 3), got %+v", gotState)
			}
			if len(gotStopped) != 0 {
				t.Fatalf("zero-dispatch shutdown abort must stop zero agents, got %v", gotStopped)
			}
			if gotAudits != 0 {
				t.Fatalf("zero-dispatch shutdown abort must emit zero sweep audits, got %d", gotAudits)
			}
			if lastWriteCtxErr != nil {
				t.Fatalf("watermark rollback WriteState received cancelled context: %v", lastWriteCtxErr)
			}

			// Healthy HA replica fires cleanly on the next minute inside the window.
			deps.mu.Lock()
			deps.stopFn = nil
			deps.mu.Unlock()
			healthyWorker := NewWorker(deps, context.Background)
			healthyRunner := NewRunner(deps, healthyWorker)
			healthyRunner.Now = func() time.Time { return now.Add(time.Minute) }
			healthyRunner.RunTick(context.Background())
			if err := healthyWorker.Wait(waitCtx); err != nil {
				t.Fatalf("healthyWorker.Wait: %v", err)
			}

			deps.mu.Lock()
			defer deps.mu.Unlock()
			if len(deps.stoppedIDs) != 2 || deps.state.LastFiredDate != "2026-12-15" || deps.state.LastStoppedCount != 2 {
				t.Fatalf("healthy replica did not complete sweep after zero-dispatch rollback: stopped=%v state=%+v", deps.stoppedIDs, deps.state)
			}
		})
	}
}

func TestWorker_FencedAsyncStateWritesNeverClobberNewerWatermark(t *testing.T) {
	t.Run("delayed_rollback_does_not_clobber_newer_replica_watermark", func(t *testing.T) {
		lifeCtx, cancelLife := context.WithCancel(context.Background())
		defer cancelLife()

		deps := &fakeDeps{
			settings: Settings{Enabled: true, Time: "17:00", Timezone: "UTC"},
			state:    State{LastFiredDate: "2026-12-14", LastStoppedCount: 1},
			agents:   []store.Agent{{ID: "a1", ProjectID: "p1", Phase: string(state.PhaseRunning)}},
		}

		enteredPop := make(chan struct{})
		proceedPop := make(chan struct{})
		var once sync.Once

		worker := NewWorker(deps, func() context.Context { return lifeCtx })
		worker.beforePopHook = func() {
			once.Do(func() {
				close(enteredPop)
				<-proceedPop
			})
		}

		r := NewRunner(deps, worker)
		r.Now = func() time.Time { return time.Date(2026, 12, 15, 17, 0, 0, 0, time.UTC) }
		r.RunTick(context.Background())

		<-enteredPop
		// Simulate another HA replica advancing the persisted watermark before
		// this shutting-down replica gets around to reverting its dropped batch.
		newerReplicaState := State{
			LastFiredDate:     "2026-12-15",
			LastFiredTimezone: "UTC",
			LastFiredTime:     "17:00",
			LastFiredAt:       time.Date(2026, 12, 15, 17, 1, 0, 0, time.UTC).Format(time.RFC3339Nano),
			LastStoppedCount:  7,
		}
		deps.mu.Lock()
		deps.state = newerReplicaState
		deps.mu.Unlock()

		worker.Halt()
		close(proceedPop)

		waitCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := worker.Wait(waitCtx); err != nil {
			t.Fatalf("worker.Wait: %v", err)
		}

		deps.mu.Lock()
		got := deps.state
		deps.mu.Unlock()
		if got != newerReplicaState {
			t.Fatalf("delayed rollback clobbered newer HA replica watermark: got %+v, want %+v", got, newerReplicaState)
		}
	})

	t.Run("slow_day_d_final_count_write_does_not_rewind_day_d_plus_1", func(t *testing.T) {
		inStop := make(chan struct{})
		releaseStop := make(chan struct{})

		deps := &fakeDeps{
			settings: Settings{Enabled: true, Time: "17:00", Timezone: "UTC"},
			agents:   []store.Agent{{ID: "a1", ProjectID: "p1", Phase: string(state.PhaseRunning)}},
		}
		deps.stopFn = func(_ context.Context, a *store.Agent) (StopOutcome, error) {
			close(inStop)
			<-releaseStop
			deps.mu.Lock()
			deps.stoppedIDs = append(deps.stoppedIDs, a.ID)
			deps.mu.Unlock()
			return StopOutcomeStopped, nil
		}

		worker := NewWorker(deps, context.Background)
		r := NewRunner(deps, worker)
		r.Now = func() time.Time { return time.Date(2026, 12, 15, 17, 0, 0, 0, time.UTC) }
		r.RunTick(context.Background())

		<-inStop
		// While Day D's stop is still finishing, Day D+1 fires on another replica.
		dayDPlus1 := State{
			LastFiredDate:     "2026-12-16",
			LastFiredTimezone: "UTC",
			LastFiredTime:     "17:00",
			LastFiredAt:       time.Date(2026, 12, 16, 17, 0, 0, 0, time.UTC).Format(time.RFC3339Nano),
			LastStoppedCount:  9,
		}
		deps.mu.Lock()
		deps.state = dayDPlus1
		deps.mu.Unlock()

		close(releaseStop)
		waitCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := worker.Wait(waitCtx); err != nil {
			t.Fatalf("worker.Wait: %v", err)
		}

		deps.mu.Lock()
		got := deps.state
		deps.mu.Unlock()
		if got != dayDPlus1 {
			t.Fatalf("slow Day D final-count write rewound Day D+1 watermark: got %+v, want %+v", got, dayDPlus1)
		}
	})

	t.Run("zero_dispatch_shutdown_rollback_does_not_clobber_newer_replica_watermark", func(t *testing.T) {
		lifeCtx, cancelLife := context.WithCancel(context.Background())
		defer cancelLife()

		deps := &fakeDeps{
			settings: Settings{Enabled: true, Time: "17:00", Timezone: "UTC"},
			state:    State{LastFiredDate: "2026-12-14", LastStoppedCount: 2},
			agents:   []store.Agent{{ID: "a1", ProjectID: "p1", Phase: string(state.PhaseRunning)}},
		}

		enteredBatch := make(chan struct{})
		proceedBatch := make(chan struct{})
		var once sync.Once
		worker := NewWorker(deps, func() context.Context { return lifeCtx })
		worker.beforeBatchLoopHook = func() {
			once.Do(func() {
				close(enteredBatch)
				<-proceedBatch
			})
		}

		r := NewRunner(deps, worker)
		r.Now = func() time.Time { return time.Date(2026, 12, 15, 17, 0, 0, 0, time.UTC) }
		r.RunTick(context.Background())

		<-enteredBatch
		newerReplicaState := State{
			LastFiredDate:     "2026-12-15",
			LastFiredTimezone: "UTC",
			LastFiredTime:     "17:00",
			LastFiredAt:       time.Date(2026, 12, 15, 17, 2, 0, 0, time.UTC).Format(time.RFC3339Nano),
			LastStoppedCount:  4,
		}
		deps.mu.Lock()
		deps.state = newerReplicaState
		deps.mu.Unlock()

		cancelLife()
		close(proceedBatch)

		waitCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := worker.Wait(waitCtx); err != nil {
			t.Fatalf("worker.Wait: %v", err)
		}

		deps.mu.Lock()
		got := deps.state
		deps.mu.Unlock()
		if got != newerReplicaState {
			t.Fatalf("zero-dispatch shutdown rollback clobbered newer HA replica watermark: got %+v, want %+v", got, newerReplicaState)
		}
	})
}
