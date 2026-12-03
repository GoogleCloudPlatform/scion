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

//go:build unix

package trajectory

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/wakesock"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/shipper"
)

type recordingUploader struct {
	mu         sync.Mutex
	outcome    shipper.ShipOutcome
	message    string
	segments   []shipper.Segment
	probeCalls int
	ch         chan shipper.Segment
}

func (u *recordingUploader) Probe(_ context.Context, _ shipper.Segment) (shipper.ShipResult, error) {
	u.mu.Lock()
	u.probeCalls++
	outcome := u.outcome
	msg := u.message
	u.mu.Unlock()
	return shipper.ShipResult{Outcome: outcome, SegmentID: "probe-1", Message: msg}, nil
}

func (u *recordingUploader) Ship(_ context.Context, seg shipper.Segment) (shipper.ShipResult, error) {
	u.mu.Lock()
	u.segments = append(u.segments, seg)
	outcome := u.outcome
	msg := u.message
	u.mu.Unlock()
	if u.ch != nil {
		select {
		case u.ch <- seg:
		default:
		}
	}
	return shipper.ShipResult{Outcome: outcome, SegmentID: "seg-1", Message: msg}, nil
}

func (u *recordingUploader) count() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.segments)
}

func TestRunner_TriggersWakeDebounceAndPreStop(t *testing.T) {
	home := t.TempDir()
	projDir := filepath.Join(home, ".claude", "projects", "-workspace")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	artPath := filepath.Join(projDir, "sess-1.jsonl")
	if err := os.WriteFile(artPath, []byte("{\"baseline\":true}\n"), 0o644); err != nil {
		t.Fatalf("write baseline: %v", err)
	}

	up := &recordingUploader{
		outcome: shipper.OutcomeCommitted,
		ch:      make(chan shipper.Segment, 16),
	}

	r, err := NewRunner(Config{
		HomeDir:          home,
		RunID:            "run-1",
		Harness:          "claude",
		Uploader:         up,
		PeriodicInterval: time.Hour,
		ModelEndDebounce: 40 * time.Millisecond,
		PreStopTimeout:   2 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := r.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}

	// Wait briefly for initial resume_catchup baseline to complete.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok, _ := shipper.LoadState(home); ok {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// 1. Append a complete line and wake via model_end (debounced).
	f, err := os.OpenFile(artPath, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatalf("open append: %v", err)
	}
	_, _ = f.WriteString("{\"turn\":1}\n")
	_ = f.Close()

	NotifyWake(home, WakeModelEnd)
	select {
	case seg := <-up.ch:
		if seg.IncompleteTail {
			t.Fatalf("expected complete line from model_end, got incomplete_tail=true")
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for debounced model_end wake round")
	}

	// 2. Append another complete line and wake via session_end (immediate).
	f2, err := os.OpenFile(artPath, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatalf("open append 2: %v", err)
	}
	_, _ = f2.WriteString("{\"turn\":2}\n")
	_ = f2.Close()

	NotifyWake(home, WakeSessionEnd)
	select {
	case <-up.ch:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for session_end wake round")
	}

	// 3. Append a trailing partial line (no newline) and trigger PreStop (Final=true).
	f3, err := os.OpenFile(artPath, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatalf("open append 3: %v", err)
	}
	_, _ = f3.WriteString("{\"partial\":true}")
	_ = f3.Close()

	r.PreStop(context.Background())
	select {
	case seg := <-up.ch:
		if !seg.IncompleteTail {
			t.Fatalf("expected PreStop Final=true to ship incomplete_tail=true")
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("expected PreStop to ship trailing partial bytes")
	}
}

func TestRunner_PolicyRefusalRebaselinesAndBacksOff(t *testing.T) {
	home := t.TempDir()
	projDir := filepath.Join(home, ".claude", "projects", "-workspace")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	rel := ".claude/projects/-workspace/sess-pol.jsonl"
	artPath := filepath.Join(home, filepath.FromSlash(rel))
	if err := os.WriteFile(artPath, []byte("{\"seq\":1}\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}

	up := &recordingUploader{
		outcome: shipper.OutcomePolicyRefused,
		message: "capture_metadata_only",
	}
	// Pre-baseline so first round sees new bytes.
	s, err := shipper.New(shipper.Config{HomeDir: home, RunID: "run-pol"})
	if err != nil {
		t.Fatalf("shipper.New: %v", err)
	}
	if _, err := s.Baseline(context.Background()); err != nil {
		t.Fatalf("Baseline: %v", err)
	}
	line2 := "{\"seq\":2}\n"
	f, err := os.OpenFile(artPath, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatalf("append: %v", err)
	}
	_, _ = f.WriteString(line2)
	_ = f.Close()

	r, err := NewRunner(Config{
		HomeDir:            home,
		RunID:              "run-pol",
		Harness:            "claude",
		Uploader:           up,
		UnavailableBackoff: time.Hour,
	})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	r.executeRound(context.Background(), shipper.RoundOptions{Reason: shipper.ReasonPeriodic}, time.Second)
	if up.count() != 1 {
		t.Fatalf("expected 1 Ship attempt before policy refusal backoff, got %d", up.count())
	}

	// State should be rebaselined to current EOF with LastRebaselineReason recorded.
	st, ok, err := shipper.LoadState(home)
	if err != nil || !ok {
		t.Fatalf("LoadState: ok=%v err=%v", ok, err)
	}
	if st.LastRebaselineReason != "capture_metadata_only" {
		t.Fatalf("LastRebaselineReason=%q, want capture_metadata_only", st.LastRebaselineReason)
	}
	wantEOF := int64(len("{\"seq\":1}\n") + len(line2))
	if st.Artifacts[rel].RawCommittedOffset != wantEOF || st.Artifacts[rel].ParsedOffset != wantEOF {
		t.Fatalf("offsets not rebaselined to EOF=%d: %+v", wantEOF, st.Artifacts[rel])
	}

	// Subsequent round during backoff must not call Uploader.Ship.
	r.executeRound(context.Background(), shipper.RoundOptions{Reason: shipper.ReasonPeriodic}, time.Second)
	if up.count() != 1 {
		t.Fatalf("expected backoff to suppress subsequent Ship attempts, got %d", up.count())
	}
}

func TestResolveRunID_JWTFallback(t *testing.T) {
	t.Setenv(hub.EnvLaunchID, "")
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	claimsBytes, _ := json.Marshal(map[string]string{"sub": "agent-1", "run_id": "run-from-jwt"})
	payload := base64.RawURLEncoding.EncodeToString(claimsBytes)
	jwtTok := header + "." + payload + ".sig"

	client := hub.NewClientWithConfig("http://127.0.0.1:9999", jwtTok, "agent-1")
	if got := ResolveRunID(client); got != "run-from-jwt" {
		t.Fatalf("ResolveRunID=%q, want run-from-jwt", got)
	}
}

func TestRunner_SessionEndWakeThrottledAndCoalesced(t *testing.T) {
	home := t.TempDir()
	projDir := filepath.Join(home, ".claude", "projects", "-workspace")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	artPath := filepath.Join(projDir, "sess-burst.jsonl")
	if err := os.WriteFile(artPath, nil, 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}

	// Uploader that always returns retryable so every round triggers a Ship call
	// on the pending line (letting us count rounds triggered by wakes).
	up := &recordingUploader{
		outcome: shipper.OutcomeRetryable,
		message: "count-round",
	}

	s, err := shipper.New(shipper.Config{HomeDir: home, RunID: "run-burst"})
	if err != nil {
		t.Fatalf("shipper.New: %v", err)
	}
	if _, err := s.Baseline(context.Background()); err != nil {
		t.Fatalf("Baseline: %v", err)
	}
	if err := os.WriteFile(artPath, []byte("{\"seq\":1}\n"), 0o644); err != nil {
		t.Fatalf("write line: %v", err)
	}

	r, err := NewRunner(Config{
		HomeDir:               home,
		RunID:                 "run-burst",
		Harness:               "claude",
		Uploader:              up,
		PeriodicInterval:      time.Hour,
		SessionEndMinInterval: 60 * time.Millisecond,
		PreStopTimeout:        time.Second,
	})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := r.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}

	// Wait for initial resume_catchup round.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && up.count() < 1 {
		time.Sleep(5 * time.Millisecond)
	}
	beforeBurst := up.count()

	// Send 1000 session_end wakes over ~100ms.
	burstStart := time.Now()
	for i := 0; i < 1000; i++ {
		NotifyWake(home, WakeSessionEnd)
		if i%100 == 0 && time.Since(burstStart) < 100*time.Millisecond {
			time.Sleep(10 * time.Millisecond)
		}
	}
	// Allow at most one trailing coalesced timer to fire.
	time.Sleep(100 * time.Millisecond)
	r.PreStop(context.Background())

	// Total rounds during the 200ms burst+tail (plus 1 PreStop) must be small
	// and bounded (far below 1000).
	burstRounds := up.count() - beforeBurst
	if burstRounds < 1 || burstRounds > 6 {
		t.Fatalf("expected 1..6 throttled/coalesced rounds for 1000 wakes, got %d", burstRounds)
	}
}

func TestRunner_CaptureUnavailableRebaselinesAcrossRestart(t *testing.T) {
	home := t.TempDir()
	projDir := filepath.Join(home, ".claude", "projects", "-workspace")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	rel := ".claude/projects/-workspace/sess-404.jsonl"
	artPath := filepath.Join(home, filepath.FromSlash(rel))
	if err := os.WriteFile(artPath, []byte("{\"init\":0}\n"), 0o644); err != nil {
		t.Fatalf("write init: %v", err)
	}

	// Start with experiment OFF (404).
	up := &recordingUploader{outcome: shipper.OutcomeCaptureUnavailable}
	r1, err := NewRunner(Config{
		HomeDir:            home,
		RunID:              "run-404",
		Harness:            "claude",
		Uploader:           up,
		UnavailableBackoff: time.Hour,
	})
	if err != nil {
		t.Fatalf("NewRunner 1: %v", err)
	}

	// Initial baseline happens on first round, then append A while experiment is OFF.
	r1.executeRound(context.Background(), shipper.RoundOptions{Reason: shipper.ReasonResumeCatchup}, time.Second)
	lineA := "{\"written_while_off\":\"A\"}\n"
	f, err := os.OpenFile(artPath, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatalf("append A: %v", err)
	}
	_, _ = f.WriteString(lineA)
	_ = f.Close()

	// Round gets 404 -> rebaselines to line boundary (skipping A), sets
	// RefusedPendingRebaseline=true, and backs off.
	r1.executeRound(context.Background(), shipper.RoundOptions{Reason: shipper.ReasonPeriodic}, time.Second)
	if up.count() != 1 {
		t.Fatalf("expected 1 prepare attempt (404), got %d", up.count())
	}

	// Append lineDuringBackoff while still in backoff/restarting, then flip ON.
	lineDuringBackoff := "{\"written_during_backoff\":\"backoff\"}\n"
	fBackoff, err := os.OpenFile(artPath, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatalf("append backoff: %v", err)
	}
	_, _ = fBackoff.WriteString(lineDuringBackoff)
	_ = fBackoff.Close()

	// Simulate container restart: fresh Runner over the same home runs
	// resume_catchup -> probes prepare (accepted), rebaselines past
	// lineDuringBackoff without shipping it, and clears RefusedPendingRebaseline.
	up2 := &recordingUploader{outcome: shipper.OutcomeCommitted}
	r2, err := NewRunner(Config{
		HomeDir:            home,
		RunID:              "run-404-restarted",
		Harness:            "claude",
		Uploader:           up2,
		UnavailableBackoff: time.Hour,
	})
	if err != nil {
		t.Fatalf("NewRunner 2: %v", err)
	}
	r2.executeRound(context.Background(), shipper.RoundOptions{Reason: shipper.ReasonResumeCatchup}, time.Second)
	if up2.probeCalls != 1 || up2.count() != 0 {
		t.Fatalf("expected 1 probe and 0 shipped backoff bytes, got probeCalls=%d shipped=%d", up2.probeCalls, up2.count())
	}

	// Now append B (written AFTER capture was accepted again): only B ships.
	lineB := "{\"written_after_accept\":\"B\"}\n"
	f2, err := os.OpenFile(artPath, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatalf("append B: %v", err)
	}
	_, _ = f2.WriteString(lineB)
	_ = f2.Close()

	r2.executeRound(context.Background(), shipper.RoundOptions{Reason: shipper.ReasonPeriodic}, time.Second)

	if up2.count() != 1 {
		t.Fatalf("expected exactly 1 shipped segment (only B), got %d", up2.count())
	}
	wantStart := int64(len("{\"init\":0}\n") + len(lineA) + len(lineDuringBackoff))
	gotSeg := up2.segments[0]
	if gotSeg.ByteStart != wantStart || gotSeg.RawSize != int64(len(lineB)) {
		t.Fatalf("expected only B [start=%d len=%d] to ship, got [start=%d len=%d]",
			wantStart, len(lineB), gotSeg.ByteStart, gotSeg.RawSize)
	}
}

func TestNewRunner_RejectsEmptyHarness(t *testing.T) {
	_, err := NewRunner(Config{
		HomeDir:  t.TempDir(),
		RunID:    "run-1",
		Harness:  "",
		Uploader: &recordingUploader{},
	})
	if err == nil {
		t.Fatalf("expected NewRunner to reject empty Harness")
	}
}

func TestRunner_PeriodicTickerTriggersRound(t *testing.T) {
	home := t.TempDir()
	projDir := filepath.Join(home, ".claude", "projects", "-workspace")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	artPath := filepath.Join(projDir, "sess-periodic.jsonl")
	if err := os.WriteFile(artPath, []byte("{\"baseline\":0}\n"), 0o644); err != nil {
		t.Fatalf("write baseline: %v", err)
	}

	up := &recordingUploader{
		outcome: shipper.OutcomeCommitted,
		ch:      make(chan shipper.Segment, 8),
	}
	r, err := NewRunner(Config{
		HomeDir:          home,
		RunID:            "run-periodic",
		Harness:          "claude",
		Uploader:         up,
		PeriodicInterval: 30 * time.Millisecond,
		PreStopTimeout:   time.Second,
	})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := r.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer r.PreStop(context.Background())

	// Wait for initial resume_catchup baseline to complete.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok, _ := shipper.LoadState(home); ok {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Append a line with NO wake notification; the periodic ticker must ship it.
	f, err := os.OpenFile(artPath, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatalf("open append: %v", err)
	}
	_, _ = f.WriteString("{\"periodic\":1}\n")
	_ = f.Close()

	select {
	case seg := <-up.ch:
		if seg.RawSize != int64(len("{\"periodic\":1}\n")) {
			t.Fatalf("unexpected periodic segment size %d", seg.RawSize)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for periodic ticker to trigger a round")
	}
}

type funcUploader func(ctx context.Context, seg shipper.Segment) (shipper.ShipResult, error)

func (f funcUploader) Ship(ctx context.Context, seg shipper.Segment) (shipper.ShipResult, error) {
	return f(ctx, seg)
}

// TestRunnerRefusalBackoffAppliesWhenPersistFails pins V-1: if SaveState fails
// inside RunRound while persisting RefusedPendingRebaseline on a 404/403
// refusal, the runner logs the error AND still applies refusal backoff instead
// of hammering the Hub on subsequent ticks.
func TestRunnerRefusalBackoffAppliesWhenPersistFails(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("chmod 0500 does not block root temp file creation")
	}

	for _, outcome := range []shipper.ShipOutcome{shipper.OutcomeCaptureUnavailable, shipper.OutcomePolicyRefused} {
		t.Run(string(outcome), func(t *testing.T) {
			home := t.TempDir()
			projDir := filepath.Join(home, ".claude", "projects", "-workspace")
			if err := os.MkdirAll(projDir, 0o755); err != nil {
				t.Fatalf("mkdir: %v", err)
			}
			artPath := filepath.Join(projDir, "sess-v1.jsonl")
			if err := os.WriteFile(artPath, []byte("{\"init\":0}\n"), 0o644); err != nil {
				t.Fatalf("write baseline: %v", err)
			}

			stateDir := shipper.StateDir(home)
			t.Cleanup(func() { _ = os.Chmod(stateDir, 0o700) })

			var calls atomic.Int32
			up := funcUploader(func(_ context.Context, _ shipper.Segment) (shipper.ShipResult, error) {
				calls.Add(1)
				// Make stateDir read-only right as the refusal arrives so
				// SaveState(RefusedPendingRebaseline=true) fails with EACCES.
				_ = os.Chmod(stateDir, 0o500)
				return shipper.ShipResult{Outcome: outcome, Message: "refused"}, nil
			})

			r, err := NewRunner(Config{
				HomeDir:            home,
				RunID:              "run-v1",
				Harness:            "claude",
				Uploader:           up,
				PeriodicInterval:   20 * time.Millisecond,
				UnavailableBackoff: time.Hour,
				PreStopTimeout:     time.Second,
			})
			if err != nil {
				t.Fatalf("NewRunner: %v", err)
			}
			// Baseline first while stateDir is writable, then append a line.
			if _, err := r.shipper.Baseline(context.Background()); err != nil {
				t.Fatalf("Baseline: %v", err)
			}
			f, err := os.OpenFile(artPath, os.O_WRONLY|os.O_APPEND, 0)
			if err != nil {
				t.Fatalf("append: %v", err)
			}
			_, _ = f.WriteString("{\"line\":1}\n")
			_ = f.Close()

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if err := r.Start(ctx); err != nil {
				t.Fatalf("Start: %v", err)
			}

			deadline := time.Now().Add(2 * time.Second)
			for time.Now().Before(deadline) && calls.Load() == 0 {
				time.Sleep(10 * time.Millisecond)
			}
			// Let several periodic intervals elapse: backoff must suppress retries.
			time.Sleep(120 * time.Millisecond)
			r.PreStop(context.Background())

			if got := calls.Load(); got != 1 {
				t.Fatalf("expected exactly 1 Hub call (backoff applied despite SaveState failure), got %d", got)
			}
		})
	}
}

func TestRunner_PreStopOriginResolveTightlyBounded(t *testing.T) {
	home := t.TempDir()
	projDir := filepath.Join(home, ".claude", "projects", "-workspace")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	artPath := filepath.Join(projDir, "sess-prestop-resolve.jsonl")
	if err := os.WriteFile(artPath, []byte("{\"init\":0}\n"), 0o644); err != nil {
		t.Fatalf("write baseline: %v", err)
	}

	var resolveBudget atomic.Int64
	up := &recordingUploader{
		outcome: shipper.OutcomeCommitted,
		ch:      make(chan shipper.Segment, 4),
	}
	r, err := NewRunner(Config{
		HomeDir:        home,
		RunID:          "run-prestop-resolve",
		Harness:        "claude",
		Uploader:       up,
		PreStopTimeout: DefaultPreStopTimeout,
		ResolveOriginHubID: func(ctx context.Context) (string, error) {
			deadline, ok := ctx.Deadline()
			if !ok {
				t.Error("ResolveOriginHubID ctx has no deadline")
				return "", context.DeadlineExceeded
			}
			resolveBudget.Store(int64(time.Until(deadline)))
			// Simulate a slow/down Hub by waiting for ctx cancellation when
			// the deadline is reasonably short; fail immediately if it would
			// stall the test for >1s.
			if time.Until(deadline) <= time.Second {
				<-ctx.Done()
			}
			return "", ctx.Err()
		},
	})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	// Baseline, then append a line that pre_stop must still ship even when
	// origin-hub resolution times out.
	if _, err := r.shipper.Baseline(context.Background()); err != nil {
		t.Fatalf("Baseline: %v", err)
	}
	f, err := os.OpenFile(artPath, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatalf("open append: %v", err)
	}
	_, _ = f.WriteString("{\"prestop\":1}\n")
	_ = f.Close()

	r.PreStop(context.Background())

	gotBudget := time.Duration(resolveBudget.Load())
	if gotBudget <= 0 || gotBudget > 500*time.Millisecond {
		t.Fatalf("pre_stop origin-hub resolve budget = %s, want (0, 500ms]", gotBudget)
	}

	// Pending line must still have been shipped despite resolve timeout.
	select {
	case seg := <-up.ch:
		if seg.RawSize != int64(len("{\"prestop\":1}\n")) {
			t.Fatalf("unexpected pre_stop segment size %d", seg.RawSize)
		}
	default:
		t.Fatal("pre_stop did not ship pending segment after origin-hub resolve timed out")
	}
}

func TestRunner_NonFinalOriginResolveKeepsDefaultBudget(t *testing.T) {
	home := t.TempDir()
	var resolveBudget atomic.Int64
	r, err := NewRunner(Config{
		HomeDir:  home,
		RunID:    "run-nonfinal-resolve",
		Harness:  "claude",
		Uploader: &recordingUploader{outcome: shipper.OutcomeCommitted},
		ResolveOriginHubID: func(ctx context.Context) (string, error) {
			deadline, ok := ctx.Deadline()
			if !ok {
				t.Error("ResolveOriginHubID ctx has no deadline")
				return "", context.DeadlineExceeded
			}
			resolveBudget.Store(int64(time.Until(deadline)))
			return "hub-nonfinal", nil
		},
	})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	r.executeRound(context.Background(), shipper.RoundOptions{
		Final:  false,
		Reason: shipper.ReasonPeriodic,
	}, DefaultRoundTimeout)

	gotBudget := time.Duration(resolveBudget.Load())
	if gotBudget <= DefaultPreStopOriginResolveTimeout || gotBudget > DefaultOriginResolveTimeout {
		t.Fatalf("non-final origin-hub resolve budget = %s, want (%s, %s]",
			gotBudget, DefaultPreStopOriginResolveTimeout, DefaultOriginResolveTimeout)
	}
}

func TestRunner_PreStopBeforeStartDoesNotResurrectLoopOrLeakWakeListener(t *testing.T) {
	home := t.TempDir()
	projDir := filepath.Join(home, ".claude", "projects", "-workspace")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	artPath := filepath.Join(projDir, "sess-prestop-before-start.jsonl")
	if err := os.WriteFile(artPath, []byte("{\"init\":0}\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}

	up := &recordingUploader{
		outcome: shipper.OutcomeCommitted,
		ch:      make(chan shipper.Segment, 8),
	}
	r, err := NewRunner(Config{
		HomeDir:          home,
		RunID:            "run-d4-before-start",
		Harness:          "claude",
		Uploader:         up,
		PeriodicInterval: 20 * time.Millisecond,
		PreStopTimeout:   time.Second,
	})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	// PreStop completes before Start runs.
	r.PreStop(context.Background())

	startCtx, startCancel := context.WithCancel(context.Background())
	defer func() {
		startCancel()
		r.mu.Lock()
		w := r.wakeListener
		done := r.doneCh
		r.mu.Unlock()
		if w != nil {
			_ = w.Close()
		}
		if done != nil {
			<-done
		}
	}()
	if err := r.Start(startCtx); err != nil {
		t.Fatalf("Start: %v", err)
	}

	r.mu.Lock()
	wakeAfterStart := r.wakeListener
	doneAfterStart := r.doneCh
	r.mu.Unlock()
	if wakeAfterStart != nil {
		t.Fatal("Start after PreStop bound and leaked wakeListener")
	}
	if doneAfterStart != nil {
		t.Fatal("Start after PreStop initialized background loop")
	}

	// Append a line and verify no resurrected background loop ships it.
	f, err := os.OpenFile(artPath, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatalf("open append: %v", err)
	}
	_, _ = f.WriteString("{\"after_prestop\":true}\n")
	_ = f.Close()

	select {
	case seg := <-up.ch:
		t.Fatalf("resurrected background loop shipped %d bytes after PreStop", seg.RawSize)
	case <-time.After(120 * time.Millisecond):
	}
}

type trackingCloser struct {
	closed atomic.Int32
}

func (c *trackingCloser) Close() error {
	c.closed.Add(1)
	return nil
}

func TestRunner_PreStopConcurrentWithStartClosesWakeListener(t *testing.T) {
	home := t.TempDir()
	projDir := filepath.Join(home, ".claude", "projects", "-workspace")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	artPath := filepath.Join(projDir, "sess-d4-concurrent.jsonl")
	if err := os.WriteFile(artPath, []byte("{\"init\":0}\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}

	up := &recordingUploader{
		outcome: shipper.OutcomeCommitted,
		ch:      make(chan shipper.Segment, 8),
	}
	r, err := NewRunner(Config{
		HomeDir:          home,
		RunID:            "run-d4-concurrent",
		Harness:          "claude",
		Uploader:         up,
		PeriodicInterval: 20 * time.Millisecond,
		PreStopTimeout:   2 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	listenEntered := make(chan struct{})
	releaseListen := make(chan struct{})
	listener := &trackingCloser{}
	r.listenWake = func(string, wakesock.Options, func(byte)) (io.Closer, error) {
		close(listenEntered)
		<-releaseListen
		return listener, nil
	}

	startDone := make(chan error, 1)
	go func() {
		startDone <- r.Start(context.Background())
	}()

	// Wait until Start has acquired started=true, unlocked r.mu, and entered listenWake.
	<-listenEntered

	preStopDone := make(chan struct{})
	go func() {
		r.PreStop(context.Background())
		close(preStopDone)
	}()

	// Wait until PreStop has acquired r.mu and marked r.stopped=true.
	deadline := time.Now().Add(time.Second)
	for {
		r.mu.Lock()
		stopped := r.stopped
		r.mu.Unlock()
		if stopped {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for PreStop to set stopped=true")
		}
		time.Sleep(2 * time.Millisecond)
	}

	// Unblock listenWake: Start must close the returned listener, close doneCh,
	// and return without storing wakeListener or launching r.loop.
	close(releaseListen)

	select {
	case err := <-startDone:
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for Start to return")
	}

	select {
	case <-preStopDone:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for PreStop to complete (doneCh not closed by Start)")
	}

	if got := listener.closed.Load(); got != 1 {
		t.Fatalf("wake listener Close count = %d, want 1", got)
	}
	r.mu.Lock()
	wake := r.wakeListener
	r.mu.Unlock()
	if wake != nil {
		t.Fatal("r.wakeListener is non-nil after concurrent PreStop")
	}

	// Verify no background loop is shipping after PreStop.
	f, err := os.OpenFile(artPath, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatalf("open append: %v", err)
	}
	_, _ = f.WriteString("{\"after_concurrent_prestop\":true}\n")
	_ = f.Close()

	select {
	case seg := <-up.ch:
		t.Fatalf("background loop shipped %d bytes after concurrent PreStop", seg.RawSize)
	case <-time.After(120 * time.Millisecond):
	}
}
