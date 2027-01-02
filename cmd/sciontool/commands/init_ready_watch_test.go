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

package commands

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/hooks"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/hooks/handlers"
)

// readyWatchFixture is a temp agent-info.json plus a fake hub that records
// the reported activities, wired the way RunInit wires the watcher.
type readyWatchFixture struct {
	status *handlers.StatusHandler
	mu     sync.Mutex
	hub    []state.Activity
}

func newReadyWatchFixture(t *testing.T) *readyWatchFixture {
	t.Helper()
	dir := t.TempDir()
	initRunFilePath = filepath.Join(dir, "init-run")
	harnessReadyFilePath = filepath.Join(dir, "ready")
	t.Cleanup(func() {
		initRunFilePath = state.HarnessInitRunFile
		harnessReadyFilePath = state.HarnessReadyFile
	})
	f := &readyWatchFixture{status: &handlers.StatusHandler{StatusPath: filepath.Join(dir, "agent-info.json")}}
	// What init's post-start does locally.
	if err := f.status.Handle(&hooks.Event{Name: hooks.EventPostStart}); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *readyWatchFixture) cfg(nonce, mode string, start time.Time) readyWatchConfig {
	return readyWatchConfig{
		Nonce:          nonce,
		Mode:           mode,
		HasInitialTask: true,
		Start:          start,
		PollInterval:   5 * time.Millisecond,
		Settle:         60 * time.Millisecond,
		Deadline:       150 * time.Millisecond,
		FallbackSettle: 60 * time.Millisecond,
		MarkerTime:     harnessReadyMarkerTime,
		LocalActivity:  f.status.CurrentActivity,
		ReplaceLocal:   f.status.ReplaceActivityIf,
		Report: func(_ context.Context, a state.Activity, _ string) error {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.hub = append(f.hub, a)
			return nil
		},
	}
}

func (f *readyWatchFixture) reports() []state.Activity {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]state.Activity(nil), f.hub...)
}

func writeMarker(t *testing.T, nonce string) {
	t.Helper()
	if err := os.WriteFile(harnessReadyFilePath, []byte(state.FormatReadyMarker(nonce)), 0o644); err != nil {
		t.Fatal(err)
	}
}

func equalActivities(a, b []state.Activity) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// afterFirstPoll wraps cfg.MarkerTime so that write runs once, right after
// the watcher's first poll has found no marker. This places the hook event
// after the watch began without a sleep: on every poll the watcher checks
// the marker before the deadline, so any poll after the first sees it, even
// if it runs after the deadline.
func afterFirstPoll(t *testing.T, cfg *readyWatchConfig, write func()) {
	t.Helper()
	inner := cfg.MarkerTime
	polled := false
	cfg.MarkerTime = func(nonce string) (time.Time, bool) {
		at, ready := inner(nonce)
		if !polled {
			polled = true
			if ready {
				t.Errorf("marker present at the first poll; want it written after the watch started")
			}
			write()
		}
		return at, ready
	}
}

// Hook mode: the hook fires after init's report. On a tasked start, the hook's
// own handlers move the activity off initializing, so the watcher reports
// nothing.
func TestWatchHarnessReady_HookMarkerAfterStart(t *testing.T) {
	t.Setenv(envInitialTask, "1")
	f := newReadyWatchFixture(t)
	nonce := "abc123"
	cfg := f.cfg(nonce, state.ReadyModeHook, time.Now())
	afterFirstPoll(t, &cfg, func() {
		if err := f.status.Handle(&hooks.Event{Name: hooks.EventSessionStart, Data: hooks.EventData{Source: "startup"}}); err != nil {
			t.Errorf("session-start hook: %v", err)
		}
		writeMarker(t, nonce)
	})
	got := watchHarnessReady(context.Background(), cfg)
	if got != readyOutcomeHookMarker {
		t.Fatalf("outcome = %s, want %s", got, readyOutcomeHookMarker)
	}
	if r := f.reports(); len(r) != 0 {
		t.Errorf("hub reports = %v, want none (the hook reported)", r)
	}
	if a := f.status.CurrentActivity(); a != state.ActivityWorking {
		t.Errorf("local activity = %s, want working", a)
	}
}

// Hook mode: the marker appears but the local write did not happen; the
// watcher ends initializing itself.
func TestWatchHarnessReady_HookMarkerLocalStillInitializing(t *testing.T) {
	f := newReadyWatchFixture(t)
	nonce := "abc123"
	cfg := f.cfg(nonce, state.ReadyModeHook, time.Now())
	afterFirstPoll(t, &cfg, func() { writeMarker(t, nonce) })
	got := watchHarnessReady(context.Background(), cfg)
	if got != readyOutcomeHookMarker {
		t.Fatalf("outcome = %s", got)
	}
	if r := f.reports(); !equalActivities(r, []state.Activity{state.ActivityWorking}) {
		t.Errorf("hub reports = %v, want [working]", r)
	}
}

// Hook mode: the hook fired before init's initializing report returned. The
// watcher re-sends the hook's activity so init's report does not hide it.
func TestWatchHarnessReady_HookMarkerBeforeStartSyncs(t *testing.T) {
	f := newReadyWatchFixture(t)
	nonce := "abc123"
	if err := f.status.Handle(&hooks.Event{Name: hooks.EventNotification}); err != nil {
		t.Fatal(err)
	}
	writeMarker(t, nonce)
	got := watchHarnessReady(context.Background(), f.cfg(nonce, state.ReadyModeHook, time.Now()))
	if got != readyOutcomeHookMarker {
		t.Fatalf("outcome = %s", got)
	}
	if r := f.reports(); !equalActivities(r, []state.Activity{state.ActivityWaitingForInput}) {
		t.Errorf("hub reports = %v, want [waiting_for_input]", r)
	}
	if a := f.status.CurrentActivity(); a != state.ActivityWaitingForInput {
		t.Errorf("local activity = %s, want waiting_for_input (not overwritten)", a)
	}
}

// Hook mode: a stale marker (previous run's nonce) never counts; the deadline
// reports working.
func TestWatchHarnessReady_HookDeadline(t *testing.T) {
	f := newReadyWatchFixture(t)
	writeMarker(t, "0ff")
	start := time.Now()
	got := watchHarnessReady(context.Background(), f.cfg("abc123", state.ReadyModeHook, start))
	if got != readyOutcomeDeadline {
		t.Fatalf("outcome = %s, want deadline", got)
	}
	if time.Since(start) < 150*time.Millisecond {
		t.Errorf("returned before the deadline")
	}
	if r := f.reports(); !equalActivities(r, []state.Activity{state.ActivityWorking}) {
		t.Errorf("hub reports = %v, want [working]", r)
	}
	if a := f.status.CurrentActivity(); a != state.ActivityWorking {
		t.Errorf("local activity = %s, want working", a)
	}
}

// Settle mode: working at Start+Settle, not before.
func TestWatchHarnessReady_Settle(t *testing.T) {
	f := newReadyWatchFixture(t)
	start := time.Now()
	got := watchHarnessReady(context.Background(), f.cfg("abc123", state.ReadyModeSettle, start))
	if got != readyOutcomeSettled {
		t.Fatalf("outcome = %s, want settled", got)
	}
	if time.Since(start) < 60*time.Millisecond {
		t.Errorf("returned before the settle period")
	}
	if r := f.reports(); !equalActivities(r, []state.Activity{state.ActivityWorking}) {
		t.Errorf("hub reports = %v, want [working]", r)
	}
}

// No nonce (init-run file write failed) in hook mode uses the session-age
// rule with FallbackSettle, like the runtime's no-init-run fallback, not the
// hook spec's post-marker settle.
func TestWatchHarnessReady_NoNonceSettles(t *testing.T) {
	f := newReadyWatchFixture(t)
	start := time.Now()
	cfg := f.cfg("", state.ReadyModeHook, start)
	cfg.Settle = 0
	cfg.FallbackSettle = 120 * time.Millisecond
	if got := watchHarnessReady(context.Background(), cfg); got != readyOutcomeSettled {
		t.Fatalf("outcome = %s, want settled", got)
	}
	if waited := time.Since(start); waited < 120*time.Millisecond {
		t.Errorf("returned after %s, before FallbackSettle", waited)
	}
}

// Settle mode: a hook already moved the activity on; nothing is reported.
func TestWatchHarnessReady_SettleDoesNotOverwriteHookActivity(t *testing.T) {
	f := newReadyWatchFixture(t)
	if err := f.status.Handle(&hooks.Event{Name: hooks.EventPromptSubmit}); err != nil {
		t.Fatal(err)
	}
	watchHarnessReady(context.Background(), f.cfg("abc123", state.ReadyModeSettle, time.Now()))
	if r := f.reports(); len(r) != 0 {
		t.Errorf("hub reports = %v, want none", r)
	}
	if a := f.status.CurrentActivity(); a != state.ActivityThinking {
		t.Errorf("local activity = %s, want thinking", a)
	}
}

// Cancellation (init shutting down) stops the watcher without reporting.
func TestWatchHarnessReady_Cancelled(t *testing.T) {
	f := newReadyWatchFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	var done atomic.Value
	go func() {
		done.Store(watchHarnessReady(ctx, f.cfg("abc123", state.ReadyModeHook, time.Now())))
	}()
	time.Sleep(15 * time.Millisecond)
	cancel()
	deadline := time.Now().Add(time.Second)
	for done.Load() == nil && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got, _ := done.Load().(readyWatchOutcome); got != readyOutcomeCancelled {
		t.Fatalf("outcome = %v, want cancelled", done.Load())
	}
	if r := f.reports(); len(r) != 0 {
		t.Errorf("hub reports = %v, want none", r)
	}
}

func TestHarnessReadyMarkerTime(t *testing.T) {
	newReadyWatchFixture(t)
	if _, ok := harnessReadyMarkerTime("abc"); ok {
		t.Error("missing marker matched")
	}
	writeMarker(t, "abc")
	at, ok := harnessReadyMarkerTime("abc")
	if !ok {
		t.Fatal("current marker not matched")
	}
	fi, err := os.Stat(harnessReadyFilePath)
	if err != nil {
		t.Fatal(err)
	}
	if !at.Equal(fi.ModTime()) {
		t.Errorf("marker time = %v, want mtime %v", at, fi.ModTime())
	}
	if _, ok := harnessReadyMarkerTime("def"); ok {
		t.Error("marker from another run matched")
	}
	// A symlinked marker never counts.
	target := filepath.Join(t.TempDir(), "elsewhere")
	if err := os.WriteFile(target, []byte(state.FormatReadyMarker("abc")), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(harnessReadyFilePath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, harnessReadyFilePath); err != nil {
		t.Fatal(err)
	}
	if _, ok := harnessReadyMarkerTime("abc"); ok {
		t.Error("symlinked marker matched")
	}
}

// Hook mode: readiness is the marker's mtime plus Settle, not the moment the
// marker is first seen. The watcher must not report working before then.
func TestWatchHarnessReady_HookAppliesSettleAfterMarker(t *testing.T) {
	f := newReadyWatchFixture(t)
	nonce := "abc123"
	cfg := f.cfg(nonce, state.ReadyModeHook, time.Now())
	cfg.Settle = 300 * time.Millisecond
	cfg.Deadline = 10 * time.Second
	var reportedAt time.Time
	inner := cfg.Report
	cfg.Report = func(ctx context.Context, a state.Activity, m string) error {
		reportedAt = time.Now()
		return inner(ctx, a, m)
	}
	// The marker is written but the hook's local write did not happen, so
	// the watcher itself reports working.
	afterFirstPoll(t, &cfg, func() { writeMarker(t, nonce) })
	got := watchHarnessReady(context.Background(), cfg)
	if got != readyOutcomeHookMarker {
		t.Fatalf("outcome = %s, want %s", got, readyOutcomeHookMarker)
	}
	fi, err := os.Stat(harnessReadyFilePath)
	if err != nil {
		t.Fatal(err)
	}
	if want := fi.ModTime().Add(cfg.Settle); reportedAt.Before(want) {
		t.Errorf("reported working at %v, before marker mtime + settle %v", reportedAt, want)
	}
	if r := f.reports(); !equalActivities(r, []state.Activity{state.ActivityWorking}) {
		t.Errorf("hub reports = %v, want [working]", r)
	}
}

// Hook mode: a marker written longer than Settle ago is ready at once.
func TestWatchHarnessReady_HookOldMarkerReadyAtOnce(t *testing.T) {
	f := newReadyWatchFixture(t)
	nonce := "abc123"
	writeMarker(t, nonce)
	old := time.Now().Add(-time.Minute)
	if err := os.Chtimes(harnessReadyFilePath, old, old); err != nil {
		t.Fatal(err)
	}
	cfg := f.cfg(nonce, state.ReadyModeHook, time.Now())
	cfg.Settle = 30 * time.Second
	cfg.Deadline = 60 * time.Second
	start := time.Now()
	if got := watchHarnessReady(context.Background(), cfg); got != readyOutcomeHookMarker {
		t.Fatalf("outcome = %s, want %s", got, readyOutcomeHookMarker)
	}
	if waited := time.Since(start); waited > 5*time.Second {
		t.Errorf("waited %s for a marker written a minute ago", waited)
	}
}

// Hook mode: a marker whose mtime is in the future is clamped to when the
// watcher first saw it, so readiness comes about Settle later, not never.
func TestWatchHarnessReady_HookFutureMarkerMtimeClamped(t *testing.T) {
	f := newReadyWatchFixture(t)
	nonce := "abc123"
	cfg := f.cfg(nonce, state.ReadyModeHook, time.Now())
	cfg.Settle = 200 * time.Millisecond
	cfg.Deadline = 10 * time.Second
	// The callback runs on the watcher's goroutine, so it must not call
	// t.Fatal; it records its error for the test goroutine instead.
	var seenAt time.Time
	var writeErr error
	afterFirstPoll(t, &cfg, func() {
		if writeErr = os.WriteFile(harnessReadyFilePath, []byte(state.FormatReadyMarker(nonce)), 0o644); writeErr != nil {
			return
		}
		future := time.Now().Add(time.Minute)
		if writeErr = os.Chtimes(harnessReadyFilePath, future, future); writeErr != nil {
			return
		}
		seenAt = time.Now()
	})
	done := make(chan readyWatchOutcome, 1)
	go func() { done <- watchHarnessReady(context.Background(), cfg) }()
	select {
	case got := <-done:
		if writeErr != nil {
			t.Fatalf("writing the future-dated marker: %v", writeErr)
		}
		if got != readyOutcomeHookMarker {
			t.Fatalf("outcome = %s, want %s", got, readyOutcomeHookMarker)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("watcher still waiting 5s after a future-dated marker; want ready about Settle after it was seen")
	}
	if waited := time.Since(seenAt); waited < cfg.Settle {
		t.Errorf("ready %s after the marker was written, before Settle %s", waited, cfg.Settle)
	}
	if r := f.reports(); !equalActivities(r, []state.Activity{state.ActivityWorking}) {
		t.Errorf("hub reports = %v, want [working]", r)
	}
}

// Hook mode: the deadline comes from the spec, not state.ReadyDeadline.
func TestWatchHarnessReady_SpecDeadline(t *testing.T) {
	f := newReadyWatchFixture(t)
	start := time.Now()
	cfg := f.cfg("abc123", state.ReadyModeHook, start)
	cfg.Settle = 0
	cfg.Deadline = 200 * time.Millisecond
	if got := watchHarnessReady(context.Background(), cfg); got != readyOutcomeDeadline {
		t.Fatalf("outcome = %s, want deadline", got)
	}
	waited := time.Since(start)
	if waited < 200*time.Millisecond {
		t.Errorf("returned after %s, before the spec deadline", waited)
	}
	if waited > 10*time.Second {
		t.Errorf("returned after %s; the spec deadline is 200ms", waited)
	}
	if r := f.reports(); !equalActivities(r, []state.Activity{state.ActivityWorking}) {
		t.Errorf("hub reports = %v, want [working]", r)
	}
}

// Hook mode: once the marker is seen, its settle is waited out even when
// that runs past the deadline, as the runtime does.
func TestWatchHarnessReady_MarkerSettleOutlastsDeadline(t *testing.T) {
	f := newReadyWatchFixture(t)
	nonce := "abc123"
	start := time.Now()
	cfg := f.cfg(nonce, state.ReadyModeHook, start)
	// The first poll must land before the deadline; 300ms leaves room for
	// a scheduler or GC stall on a loaded runner.
	cfg.Settle = time.Second
	cfg.Deadline = 300 * time.Millisecond
	var reportedAt time.Time
	inner := cfg.Report
	cfg.Report = func(ctx context.Context, a state.Activity, m string) error {
		reportedAt = time.Now()
		return inner(ctx, a, m)
	}
	// Only the marker is written (no local hook write), so the watcher
	// reports working itself.
	afterFirstPoll(t, &cfg, func() { writeMarker(t, nonce) })
	if got := watchHarnessReady(context.Background(), cfg); got != readyOutcomeHookMarker {
		t.Fatalf("outcome = %s, want %s", got, readyOutcomeHookMarker)
	}
	fi, err := os.Stat(harnessReadyFilePath)
	if err != nil {
		t.Fatal(err)
	}
	if reportedAt.IsZero() {
		t.Fatal("watcher did not report working")
	}
	if want := fi.ModTime().Add(cfg.Settle); reportedAt.Before(want) {
		t.Errorf("reported at %v, before marker mtime + settle %v", reportedAt, want)
	}
	if deadline := start.Add(cfg.Deadline); !reportedAt.After(deadline) {
		t.Errorf("reported at %v, not after the deadline %v; the settle should outlast it", reportedAt, deadline)
	}
	if r := f.reports(); !equalActivities(r, []state.Activity{state.ActivityWorking}) {
		t.Errorf("hub reports = %v, want [working]", r)
	}
}

// Settle mode: a zero settle is used as given (ready at Start).
func TestWatchHarnessReady_ZeroSettle(t *testing.T) {
	f := newReadyWatchFixture(t)
	cfg := f.cfg("abc123", state.ReadyModeSettle, time.Now())
	cfg.Settle = 0
	cfg.PollInterval = time.Hour
	if got := watchHarnessReady(context.Background(), cfg); got != readyOutcomeSettled {
		t.Fatalf("outcome = %s, want settled", got)
	}
}

// Promptless start (hook mode): SessionStart leaves initializing in place and
// writes the ready marker; once readiness settles, the watcher moves
// initializing -> idle locally and reports idle to the hub.
func TestWatchHarnessReady_PromptlessHookMarkerMovesToIdle(t *testing.T) {
	t.Setenv(envInitialTask, "")
	f := newReadyWatchFixture(t)
	nonce := "abc123"
	cfg := f.cfg(nonce, state.ReadyModeHook, time.Now())
	cfg.HasInitialTask = false
	afterFirstPoll(t, &cfg, func() {
		if err := f.status.Handle(&hooks.Event{Name: hooks.EventSessionStart, Data: hooks.EventData{Source: "startup"}}); err != nil {
			t.Errorf("session-start hook: %v", err)
		}
		writeMarker(t, nonce)
	})
	got := watchHarnessReady(context.Background(), cfg)
	if got != readyOutcomeHookMarker {
		t.Fatalf("outcome = %s, want %s", got, readyOutcomeHookMarker)
	}
	if r := f.reports(); !equalActivities(r, []state.Activity{state.ActivityIdle}) {
		t.Errorf("hub reports = %v, want [idle]", r)
	}
	if a := f.status.CurrentActivity(); a != state.ActivityIdle {
		t.Errorf("local activity = %s, want idle", a)
	}
}

// Promptless start (hook mode, marker already present at watch start):
// SessionStart kept initializing so syncLocalActivity is a no-op and markReady
// transitions initializing -> idle once settled.
func TestWatchHarnessReady_PromptlessHookMarkerBeforeStartMovesToIdle(t *testing.T) {
	t.Setenv(envInitialTask, "")
	f := newReadyWatchFixture(t)
	nonce := "abc123"
	if err := f.status.Handle(&hooks.Event{Name: hooks.EventSessionStart, Data: hooks.EventData{Source: "startup"}}); err != nil {
		t.Fatal(err)
	}
	writeMarker(t, nonce)
	cfg := f.cfg(nonce, state.ReadyModeHook, time.Now())
	cfg.HasInitialTask = false
	got := watchHarnessReady(context.Background(), cfg)
	if got != readyOutcomeHookMarker {
		t.Fatalf("outcome = %s, want %s", got, readyOutcomeHookMarker)
	}
	if r := f.reports(); !equalActivities(r, []state.Activity{state.ActivityIdle}) {
		t.Errorf("hub reports = %v, want [idle]", r)
	}
	if a := f.status.CurrentActivity(); a != state.ActivityIdle {
		t.Errorf("local activity = %s, want idle", a)
	}
}

// Promptless start (settle mode): moves initializing -> idle at Start+Settle.
func TestWatchHarnessReady_PromptlessSettleMovesToIdle(t *testing.T) {
	f := newReadyWatchFixture(t)
	start := time.Now()
	cfg := f.cfg("abc123", state.ReadyModeSettle, start)
	cfg.HasInitialTask = false
	got := watchHarnessReady(context.Background(), cfg)
	if got != readyOutcomeSettled {
		t.Fatalf("outcome = %s, want settled", got)
	}
	if r := f.reports(); !equalActivities(r, []state.Activity{state.ActivityIdle}) {
		t.Errorf("hub reports = %v, want [idle]", r)
	}
	if a := f.status.CurrentActivity(); a != state.ActivityIdle {
		t.Errorf("local activity = %s, want idle", a)
	}
}

// Promptless start (hook deadline): if no ready marker arrives before deadline,
// transitions initializing -> idle.
func TestWatchHarnessReady_PromptlessHookDeadlineMovesToIdle(t *testing.T) {
	f := newReadyWatchFixture(t)
	cfg := f.cfg("abc123", state.ReadyModeHook, time.Now())
	cfg.HasInitialTask = false
	got := watchHarnessReady(context.Background(), cfg)
	if got != readyOutcomeDeadline {
		t.Fatalf("outcome = %s, want deadline", got)
	}
	if r := f.reports(); !equalActivities(r, []state.Activity{state.ActivityIdle}) {
		t.Errorf("hub reports = %v, want [idle]", r)
	}
	if a := f.status.CurrentActivity(); a != state.ActivityIdle {
		t.Errorf("local activity = %s, want idle", a)
	}
}

// Promptless start: if a prompt arrives before readiness settles, the watcher
// must not overwrite thinking with idle.
func TestWatchHarnessReady_PromptlessPromptBeforeSettleStaysThinking(t *testing.T) {
	t.Setenv(envInitialTask, "")
	f := newReadyWatchFixture(t)
	nonce := "abc123"
	cfg := f.cfg(nonce, state.ReadyModeHook, time.Now())
	cfg.HasInitialTask = false
	afterFirstPoll(t, &cfg, func() {
		if err := f.status.Handle(&hooks.Event{Name: hooks.EventSessionStart, Data: hooks.EventData{Source: "startup"}}); err != nil {
			t.Errorf("session-start hook: %v", err)
		}
		writeMarker(t, nonce)
		if err := f.status.Handle(&hooks.Event{Name: hooks.EventPromptSubmit, Data: hooks.EventData{Prompt: "work"}}); err != nil {
			t.Errorf("prompt-submit hook: %v", err)
		}
	})
	got := watchHarnessReady(context.Background(), cfg)
	if got != readyOutcomeHookMarker {
		t.Fatalf("outcome = %s, want %s", got, readyOutcomeHookMarker)
	}
	if r := f.reports(); len(r) != 0 {
		t.Errorf("hub reports = %v, want none", r)
	}
	if a := f.status.CurrentActivity(); a != state.ActivityThinking {
		t.Errorf("local activity = %s, want thinking", a)
	}
}

func TestWatchHarnessReady_SessionStartStallDetection_TimeoutAndLateRetraction(t *testing.T) {
	for _, tc := range []struct {
		name           string
		hasInitialTask bool
		wantActivity   state.Activity
	}{
		{name: "tasked", hasInitialTask: true, wantActivity: state.ActivityWorking},
		{name: "promptless", hasInitialTask: false, wantActivity: state.ActivityIdle},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newReadyWatchFixture(t)
			nonce := "abcdef123456"
			cfg := f.cfg(nonce, state.ReadyModeHook, time.Now())
			cfg.HasInitialTask = tc.hasInitialTask
			cfg.SessionStartStallDetection = true
			cfg.Deadline = 25 * time.Millisecond
			cfg.Settle = 10 * time.Millisecond
			cfg.LatePollInterval = 10 * time.Millisecond
			cfg.CapturePaneTail = func(context.Context) string {
				return "Please sign in | Press Enter"
			}

			var (
				failMu      sync.Mutex
				failReasons []string
				failMsgs    []string
				reportMsgs  []string
			)
			failedCh := make(chan struct{}, 1)
			cfg.ReportReadinessFailed = func(_ context.Context, reason, message string) error {
				failMu.Lock()
				failReasons = append(failReasons, reason)
				failMsgs = append(failMsgs, message)
				failMu.Unlock()
				select {
				case failedCh <- struct{}{}:
				default:
				}
				return nil
			}
			origReport := cfg.Report
			cfg.Report = func(ctx context.Context, a state.Activity, msg string) error {
				failMu.Lock()
				reportMsgs = append(reportMsgs, msg)
				failMu.Unlock()
				return origReport(ctx, a, msg)
			}

			done := make(chan readyWatchOutcome, 1)
			go func() {
				done <- watchHarnessReady(context.Background(), cfg)
			}()

			// Wait for ReadinessFailed to be reported at Deadline.
			select {
			case <-failedCh:
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for ReportReadinessFailed")
			}

			// Local activity must remain initializing (AcceptsInput() == false),
			// and no ready report should have been sent yet.
			if a := f.status.CurrentActivity(); a != state.ActivityInitializing {
				t.Fatalf("local activity after deadline = %s, want initializing", a)
			}
			if (state.AgentState{Phase: state.PhaseRunning, Activity: f.status.CurrentActivity()}).AcceptsInput() {
				t.Fatal("local AcceptsInput() must remain false after readiness timeout")
			}
			if r := f.reports(); len(r) != 0 {
				t.Fatalf("hub ready reports before late marker = %v, want none", r)
			}

			failMu.Lock()
			if len(failReasons) != 1 || failReasons[0] != sessionStartTimeoutReason {
				t.Fatalf("failReasons = %v, want [%s]", failReasons, sessionStartTimeoutReason)
			}
			if len(failMsgs) != 1 || failMsgs[0] == "" {
				t.Fatalf("failMsgs = %v, want non-empty sanitized detail", failMsgs)
			}
			failMu.Unlock()

			// Now simulate a late SessionStart writing the ready marker.
			writeMarker(t, nonce)

			select {
			case outcome := <-done:
				if outcome != readyOutcomeHookMarker {
					t.Fatalf("outcome = %s, want %s", outcome, readyOutcomeHookMarker)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for late marker retraction")
			}

			if a := f.status.CurrentActivity(); a != tc.wantActivity {
				t.Errorf("local activity after late marker = %s, want %s", a, tc.wantActivity)
			}
			if r := f.reports(); !equalActivities(r, []state.Activity{tc.wantActivity}) {
				t.Errorf("hub reports after late marker = %v, want [%s]", r, tc.wantActivity)
			}
			failMu.Lock()
			if len(reportMsgs) != 1 || reportMsgs[0] != "Harness ready" {
				t.Errorf("reportMsgs = %v, want [Harness ready]", reportMsgs)
			}
			failMu.Unlock()
		})
	}
}

func TestWatchHarnessReady_SessionStartStallDetection_ExperimentOffLegacyFallback(t *testing.T) {
	f := newReadyWatchFixture(t)
	cfg := f.cfg("abc123", state.ReadyModeHook, time.Now())
	cfg.HasInitialTask = false
	cfg.SessionStartStallDetection = false
	cfg.Deadline = 25 * time.Millisecond

	var (
		mu             sync.Mutex
		gotMsg         string
		readinessFails int
	)
	origReport := cfg.Report
	cfg.Report = func(ctx context.Context, a state.Activity, msg string) error {
		mu.Lock()
		gotMsg = msg
		mu.Unlock()
		return origReport(ctx, a, msg)
	}
	cfg.ReportReadinessFailed = func(context.Context, string, string) error {
		mu.Lock()
		readinessFails++
		mu.Unlock()
		return nil
	}

	got := watchHarnessReady(context.Background(), cfg)
	if got != readyOutcomeDeadline {
		t.Fatalf("outcome = %s, want %s", got, readyOutcomeDeadline)
	}
	mu.Lock()
	defer mu.Unlock()
	if readinessFails != 0 {
		t.Errorf("readinessFails = %d, want 0 when experiment is off", readinessFails)
	}
	if gotMsg != "Harness readiness not confirmed by deadline; assuming ready" {
		t.Errorf("message = %q, want legacy assuming-ready fallback", gotMsg)
	}
	if a := f.status.CurrentActivity(); a != state.ActivityIdle {
		t.Errorf("local activity = %s, want idle", a)
	}
}

func TestHubExperimentEnabled(t *testing.T) {
	getenv := func(v string) func(string) string {
		return func(k string) string {
			if k == "SCION_HUB_EXPERIMENTS" {
				return v
			}
			return ""
		}
	}
	if hubExperimentEnabled(getenv(""), experimentSessionStartStallDetection) {
		t.Error("empty env should return false")
	}
	if hubExperimentEnabled(getenv("hub.conduit,hub.conduit_deliver"), experimentSessionStartStallDetection) {
		t.Error("unrelated experiments should return false")
	}
	if !hubExperimentEnabled(getenv("hub.conduit, lifecycle.session_start_stall_detection ,hub.conduit_deliver"), experimentSessionStartStallDetection) {
		t.Error("matching experiment should return true")
	}
}

func TestWatchHarnessReady_SessionStartStallDetection_RetriesOnReportError(t *testing.T) {
	f := newReadyWatchFixture(t)
	nonce := "fedcba654321"
	cfg := f.cfg(nonce, state.ReadyModeHook, time.Now())
	cfg.HasInitialTask = false
	cfg.SessionStartStallDetection = true
	cfg.Deadline = 20 * time.Millisecond
	cfg.Settle = 10 * time.Millisecond
	cfg.LatePollInterval = 15 * time.Millisecond

	var attempts atomic.Int32
	succeededCh := make(chan struct{}, 1)
	cfg.ReportReadinessFailed = func(_ context.Context, reason, _ string) error {
		if reason != sessionStartTimeoutReason {
			t.Errorf("reason = %q, want %q", reason, sessionStartTimeoutReason)
		}
		n := attempts.Add(1)
		if n < 3 {
			return errors.New("transient hub error")
		}
		select {
		case succeededCh <- struct{}{}:
		default:
		}
		return nil
	}

	done := make(chan readyWatchOutcome, 1)
	go func() {
		done <- watchHarnessReady(context.Background(), cfg)
	}()

	select {
	case <-succeededCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for readiness failure retry to succeed (attempts=%d)", attempts.Load())
	}

	if got := attempts.Load(); got != 3 {
		t.Fatalf("attempts = %d, want 3", got)
	}
	if a := f.status.CurrentActivity(); a != state.ActivityInitializing {
		t.Fatalf("local activity = %s, want initializing", a)
	}

	// Late marker still retracts after retries succeeded.
	writeMarker(t, nonce)
	select {
	case outcome := <-done:
		if outcome != readyOutcomeHookMarker {
			t.Fatalf("outcome = %s, want %s", outcome, readyOutcomeHookMarker)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for late marker retraction")
	}
	if a := f.status.CurrentActivity(); a != state.ActivityIdle {
		t.Errorf("local activity after late marker = %s, want idle", a)
	}
}

func TestWatchHarnessReady_PromotedClassBSpecFromEnv(t *testing.T) {
	for _, tc := range []struct {
		name           string
		hasInitialTask bool
		wantActivity   state.Activity
	}{
		{name: "tasked_start", hasInitialTask: true, wantActivity: state.ActivityWorking},
		{name: "promptless_or_resume", hasInitialTask: false, wantActivity: state.ActivityIdle},
	} {
		t.Run(tc.name+"_experiment_on", func(t *testing.T) {
			f := newReadyWatchFixture(t)
			promoted := state.DefaultReadySpec(state.ReadyStrategyHook)
			promoted.Settle = 10 * time.Millisecond
			promoted.Timeout = 10 * time.Second
			env := map[string]string{
				state.HarnessReadyEnv:   state.FormatReadySpecEnv(promoted),
				"SCION_HUB_EXPERIMENTS": "hub.conduit," + experimentSessionStartStallDetection,
			}
			getenv := func(k string) string { return env[k] }

			loaded := hooks.LoadReadySpec(getenv)
			if loaded.Strategy != state.ReadyStrategyHook {
				t.Fatalf("LoadReadySpec().Strategy = %q, want %q", loaded.Strategy, state.ReadyStrategyHook)
			}
			nonce, err := writeInitRunFile(loaded)
			if err != nil {
				t.Fatalf("writeInitRunFile: %v", err)
			}
			mode := state.ReadyModeForStrategy(loaded.Strategy)
			if mode != state.ReadyModeHook {
				t.Fatalf("ReadyModeForStrategy(%q) = %q, want %q", loaded.Strategy, mode, state.ReadyModeHook)
			}

			cfg := f.cfg(nonce, mode, time.Now())
			cfg.Strategy = loaded.Strategy
			cfg.Settle = loaded.Settle
			cfg.Deadline = 25 * time.Millisecond
			cfg.LatePollInterval = 15 * time.Millisecond
			cfg.HasInitialTask = tc.hasInitialTask
			cfg.SessionStartStallDetection = hubExperimentEnabled(getenv, experimentSessionStartStallDetection)

			failedCh := make(chan string, 1)
			cfg.ReportReadinessFailed = func(_ context.Context, reason, _ string) error {
				select {
				case failedCh <- reason:
				default:
				}
				return nil
			}

			done := make(chan readyWatchOutcome, 1)
			go func() {
				done <- watchHarnessReady(context.Background(), cfg)
			}()

			select {
			case reason := <-failedCh:
				if reason != sessionStartTimeoutReason {
					t.Fatalf("reason = %q, want %q", reason, sessionStartTimeoutReason)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for ReadinessFailed report on promoted Class B spec")
			}

			if a := f.status.CurrentActivity(); a != state.ActivityInitializing {
				t.Fatalf("local activity at deadline = %s, want initializing", a)
			}

			// Late SessionStart marker retracts stall cleanly.
			writeMarker(t, nonce)
			select {
			case outcome := <-done:
				if outcome != readyOutcomeHookMarker {
					t.Fatalf("outcome = %s, want %s", outcome, readyOutcomeHookMarker)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for late marker retraction")
			}
			if a := f.status.CurrentActivity(); a != tc.wantActivity {
				t.Fatalf("local activity after late marker = %s, want %s", a, tc.wantActivity)
			}
		})

		t.Run(tc.name+"_experiment_off", func(t *testing.T) {
			f := newReadyWatchFixture(t)
			delaySpec := state.DefaultReadySpec(state.ReadyStrategyDelay)
			delaySpec.Settle = 15 * time.Millisecond
			env := map[string]string{
				state.HarnessReadyEnv:   state.FormatReadySpecEnv(delaySpec),
				"SCION_HUB_EXPERIMENTS": "hub.conduit",
			}
			getenv := func(k string) string { return env[k] }

			loaded := hooks.LoadReadySpec(getenv)
			if loaded.Strategy != state.ReadyStrategyDelay {
				t.Fatalf("LoadReadySpec().Strategy = %q, want %q", loaded.Strategy, state.ReadyStrategyDelay)
			}
			nonce, err := writeInitRunFile(loaded)
			if err != nil {
				t.Fatalf("writeInitRunFile: %v", err)
			}
			mode := state.ReadyModeForStrategy(loaded.Strategy)
			if mode != state.ReadyModeSettle {
				t.Fatalf("ReadyModeForStrategy(%q) = %q, want %q", loaded.Strategy, mode, state.ReadyModeSettle)
			}

			cfg := f.cfg(nonce, mode, time.Now())
			cfg.Strategy = loaded.Strategy
			cfg.Settle = loaded.Settle
			cfg.HasInitialTask = tc.hasInitialTask
			cfg.SessionStartStallDetection = hubExperimentEnabled(getenv, experimentSessionStartStallDetection)

			if got := watchHarnessReady(context.Background(), cfg); got != readyOutcomeSettled {
				t.Fatalf("outcome = %s, want %s", got, readyOutcomeSettled)
			}
			if a := f.status.CurrentActivity(); a != tc.wantActivity {
				t.Fatalf("local activity = %s, want %s", a, tc.wantActivity)
			}
		})
	}
}

// TestWatchHarnessReady_AntigravityDelayWithoutSessionStart verifies that an
// unpromoted delay-strategy harness (such as antigravity) with
// lifecycle.session_start_stall_detection enabled settles cleanly to idle
// (promptless) or working (prompted) without reporting session_start_timeout
// when the CLI never emits a SessionStart hook before the first turn.
func TestWatchHarnessReady_AntigravityDelayWithoutSessionStart(t *testing.T) {
	for _, tc := range []struct {
		name           string
		hasInitialTask bool
		wantActivity   state.Activity
	}{
		{name: "promptless_start", hasInitialTask: false, wantActivity: state.ActivityIdle},
		{name: "prompted_start", hasInitialTask: true, wantActivity: state.ActivityWorking},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newReadyWatchFixture(t)
			delaySpec := state.DefaultReadySpec(state.ReadyStrategyDelay)
			delaySpec.Settle = 15 * time.Millisecond
			env := map[string]string{
				state.HarnessReadyEnv:   state.FormatReadySpecEnv(delaySpec),
				"SCION_HUB_EXPERIMENTS": "hub.conduit," + experimentSessionStartStallDetection,
			}
			getenv := func(k string) string { return env[k] }

			loaded := hooks.LoadReadySpec(getenv)
			if loaded.Strategy != state.ReadyStrategyDelay {
				t.Fatalf("LoadReadySpec().Strategy = %q, want %q", loaded.Strategy, state.ReadyStrategyDelay)
			}
			nonce, err := writeInitRunFile(loaded)
			if err != nil {
				t.Fatalf("writeInitRunFile: %v", err)
			}
			mode := state.ReadyModeForStrategy(loaded.Strategy)
			if mode != state.ReadyModeSettle {
				t.Fatalf("ReadyModeForStrategy(%q) = %q, want %q", loaded.Strategy, mode, state.ReadyModeSettle)
			}

			cfg := f.cfg(nonce, mode, time.Now())
			cfg.Strategy = loaded.Strategy
			cfg.Settle = loaded.Settle
			cfg.HasInitialTask = tc.hasInitialTask
			cfg.SessionStartStallDetection = hubExperimentEnabled(getenv, experimentSessionStartStallDetection)

			failedReported := false
			cfg.ReportReadinessFailed = func(_ context.Context, reason, _ string) error {
				failedReported = true
				t.Errorf("unexpected ReportReadinessFailed(%q) for delay-strategy harness", reason)
				return nil
			}

			// No SessionStart marker is ever written.
			if got := watchHarnessReady(context.Background(), cfg); got != readyOutcomeSettled {
				t.Fatalf("outcome = %s, want %s", got, readyOutcomeSettled)
			}
			if failedReported {
				t.Fatalf("ReportReadinessFailed was called")
			}
			if a := f.status.CurrentActivity(); a != tc.wantActivity {
				t.Fatalf("local activity = %s, want %s", a, tc.wantActivity)
			}
		})
	}
}
