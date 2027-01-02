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

package tmuxdeliver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
)

type fakeVerifiedRunner struct {
	mu          sync.Mutex
	calls       [][]string
	pastedTexts []string
	hasSession  bool
	createdAt   int64
	paneFn      func() string
	onPaste     func(attempt int, text string)
	pasteCount  int
}

func (f *fakeVerifiedRunner) Run(_ context.Context, argv []string, stdin io.Reader) (string, error) {
	f.mu.Lock()
	f.calls = append(f.calls, append([]string(nil), argv...))
	hasSess := f.hasSession
	created := f.createdAt
	paneFn := f.paneFn
	f.mu.Unlock()

	if len(argv) >= 2 && argv[0] == "tmux" {
		switch argv[1] {
		case "has-session":
			if !hasSess {
				return "", fmt.Errorf("can't find session: scion")
			}
			return "", nil
		case "display-message":
			return fmt.Sprintf("%d\n", created), nil
		case "capture-pane":
			if paneFn != nil {
				return paneFn(), nil
			}
			return "", nil
		case "load-buffer":
			var data []byte
			if stdin != nil {
				data, _ = io.ReadAll(stdin)
			}
			f.mu.Lock()
			f.pastedTexts = append(f.pastedTexts, string(data))
			f.mu.Unlock()
			return "", nil
		case "paste-buffer":
			f.mu.Lock()
			f.pasteCount++
			attempt := f.pasteCount
			text := ""
			if len(f.pastedTexts) > 0 {
				text = f.pastedTexts[len(f.pastedTexts)-1]
			}
			cb := f.onPaste
			f.mu.Unlock()
			if cb != nil {
				cb(attempt, text)
			}
			return "", nil
		}
	}
	return "", nil
}

func writePromptEvents(t *testing.T, path, nonce string, seq int64, ev string, evSeq map[string]int64) {
	t.Helper()
	b, err := json.Marshal(state.PromptEvents{
		Nonce:    nonce,
		Seq:      seq,
		AtMS:     time.Now().UnixMilli(),
		Event:    ev,
		EventSeq: evSeq,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestDeliverVerified_MillisecondSettleNoTruncation (repro 4a):
// Marker written at t=100.9s, first probe at t=102.0s (elapsed 1.1s < 1.5s).
// DeliverVerified must sleep the remaining 400ms rather than truncating to
// whole seconds (102 - 100 = 2s >= 1.5s).
func TestDeliverVerified_MillisecondSettleNoTruncation(t *testing.T) {
	dir := t.TempDir()
	initPath := filepath.Join(dir, "init-run")
	readyPath := filepath.Join(dir, "ready")
	eventsPath := filepath.Join(dir, "events")
	lockPath := filepath.Join(dir, "deliver.lock")

	const nonce = "0123456789abcdef0123456789abcdef"
	markerTime := time.Unix(100, 900*int64(time.Millisecond))
	curTime := time.Unix(102, 0)

	if err := os.WriteFile(initPath, []byte(state.FormatInitRunSpec(nonce, api.ReadySpec{
		Strategy: state.ReadyStrategyHook,
		Settle:   1500 * time.Millisecond,
		Timeout:  90 * time.Second,
	})), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(readyPath, []byte(state.FormatReadyMarkerAt(nonce, markerTime)), 0o644); err != nil {
		t.Fatal(err)
	}

	var slept []time.Duration
	runner := &fakeVerifiedRunner{
		hasSession: true,
		createdAt:  95,
		onPaste: func(_ int, _ string) {
			writePromptEvents(t, eventsPath, nonce, 1, state.DeliveryVerifyEventPromptSubmit, map[string]int64{
				state.DeliveryVerifyEventPromptSubmit: 1,
			})
		},
	}

	res := DeliverVerified(context.Background(), VerifiedSpec{
		ReadyStrategy: state.ReadyStrategyHook,
		ReadySettle:   1500 * time.Millisecond,
		ReadyTimeout:  90 * time.Second,
		SubmitKeys:    []string{"Enter"},
		Verify:        state.DeliveryVerifyHook,
		VerifyEvents:  []string{state.DeliveryVerifyEventPromptSubmit},
		VerifyTimeout: 2 * time.Second,
		Retries:       1,
	}, "hello", VerifiedOptions{
		Runner:           runner,
		InitRunPath:      initPath,
		ReadyMarkerPath:  readyPath,
		PromptEventsPath: eventsPath,
		LockPath:         lockPath,
		IsBusy:           func() bool { return false },
		Now:              func() time.Time { return curTime },
		Sleep: func(_ context.Context, d time.Duration) bool {
			slept = append(slept, d)
			curTime = curTime.Add(d)
			return true
		},
	})

	if res.Outcome != OutcomeDelivered || !res.Verified || res.Verify != "hook:prompt-submit" {
		t.Fatalf("unexpected result: %+v", res)
	}
	if len(slept) == 0 || slept[0] != 400*time.Millisecond {
		t.Fatalf("expected initial settle sleep of 400ms (1.5s - 1.1s), got slept=%v", slept)
	}
}

// TestDeliverVerified_HookTimeoutDoesNotPaste (repro 4b):
// When verify=hook and ready.timeout expires without a ready marker,
// DeliverVerified must return not_ready_timeout WITHOUT pasting.
func TestDeliverVerified_HookTimeoutDoesNotPaste(t *testing.T) {
	dir := t.TempDir()
	initPath := filepath.Join(dir, "init-run")
	readyPath := filepath.Join(dir, "ready")
	eventsPath := filepath.Join(dir, "events")
	lockPath := filepath.Join(dir, "deliver.lock")

	const nonce = "abcdef0123456789abcdef0123456789"
	if err := os.WriteFile(initPath, []byte(state.FormatInitRunSpec(nonce, api.ReadySpec{
		Strategy: state.ReadyStrategyHook,
		Settle:   1500 * time.Millisecond,
		Timeout:  10 * time.Second,
	})), 0o644); err != nil {
		t.Fatal(err)
	}

	curTime := time.Unix(1000, 0)
	runner := &fakeVerifiedRunner{hasSession: true, createdAt: 999}

	res := DeliverVerified(context.Background(), VerifiedSpec{
		ReadyStrategy: state.ReadyStrategyHook,
		ReadySettle:   1500 * time.Millisecond,
		ReadyTimeout:  10 * time.Second,
		SubmitKeys:    []string{"Enter"},
		Verify:        state.DeliveryVerifyHook,
		VerifyEvents:  []string{state.DeliveryVerifyEventPromptSubmit},
		VerifyTimeout: 5 * time.Second,
		Retries:       1,
	}, "must-not-paste", VerifiedOptions{
		Runner:            runner,
		InitRunPath:       initPath,
		ReadyMarkerPath:   readyPath,
		PromptEventsPath:  eventsPath,
		LockPath:          lockPath,
		ReadyPollInterval: 2 * time.Second,
		IsBusy:            func() bool { return false },
		Now:               func() time.Time { return curTime },
		Sleep: func(_ context.Context, d time.Duration) bool {
			curTime = curTime.Add(d)
			return true
		},
	})

	if res.Outcome != OutcomeNotReadyTimeout || res.Stage != StageReady || res.Verified {
		t.Fatalf("got %+v, want not_ready_timeout at stage ready", res)
	}
	if runner.pasteCount != 0 || len(runner.pastedTexts) != 0 {
		t.Fatalf("expected 0 pastes on hook timeout with verify=hook, got pasteCount=%d", runner.pasteCount)
	}
}

func TestDeliverVerified_VerifyNonePastesOnTimeout(t *testing.T) {
	dir := t.TempDir()
	initPath := filepath.Join(dir, "init-run")
	readyPath := filepath.Join(dir, "ready")
	lockPath := filepath.Join(dir, "deliver.lock")

	const nonce = "abcdef0123456789abcdef0123456789"
	if err := os.WriteFile(initPath, []byte(state.FormatInitRunSpec(nonce, api.ReadySpec{
		Strategy: state.ReadyStrategyHook,
		Settle:   1500 * time.Millisecond,
		Timeout:  10 * time.Second,
	})), 0o644); err != nil {
		t.Fatal(err)
	}

	curTime := time.Unix(1000, 0)
	runner := &fakeVerifiedRunner{hasSession: true, createdAt: 999}

	res := DeliverVerified(context.Background(), VerifiedSpec{
		ReadyStrategy: state.ReadyStrategyHook,
		ReadySettle:   1500 * time.Millisecond,
		ReadyTimeout:  10 * time.Second,
		SubmitKeys:    []string{"Enter"},
		Verify:        state.DeliveryVerifyNone,
	}, "legacy-paste", VerifiedOptions{
		Runner:            runner,
		InitRunPath:       initPath,
		ReadyMarkerPath:   readyPath,
		LockPath:          lockPath,
		ReadyPollInterval: 5 * time.Second,
		Now:               func() time.Time { return curTime },
		Sleep: func(_ context.Context, d time.Duration) bool {
			curTime = curTime.Add(d)
			return true
		},
	})

	if res.Outcome != OutcomeDelivered || res.Verified || res.Verify != state.DeliveryVerifyNone {
		t.Fatalf("got %+v, want delivered verified=false verify=none", res)
	}
	if runner.pasteCount != 1 {
		t.Fatalf("expected 1 paste on verify=none timeout, got %d", runner.pasteCount)
	}
}

func TestDeliverVerified_VerifyNoneTimeoutMemoSkipsSecondWait(t *testing.T) {
	dir := t.TempDir()
	initPath := filepath.Join(dir, "init-run")
	readyPath := filepath.Join(dir, "ready")
	timedOutPath := filepath.Join(dir, "ready-timedout")
	lockPath := filepath.Join(dir, "deliver.lock")

	const nonce = "44444444444444444444444444444444"
	if err := os.WriteFile(initPath, []byte(state.FormatInitRunSpec(nonce, api.ReadySpec{
		Strategy: state.ReadyStrategyHook,
		Settle:   1500 * time.Millisecond,
		Timeout:  10 * time.Second,
	})), 0o644); err != nil {
		t.Fatal(err)
	}

	curTime := time.Unix(1000, 0)
	var sleeps int
	runner := &fakeVerifiedRunner{hasSession: true, createdAt: 999}
	opts := VerifiedOptions{
		Runner:            runner,
		InitRunPath:       initPath,
		ReadyMarkerPath:   readyPath,
		ReadyTimedOutPath: timedOutPath,
		LockPath:          lockPath,
		ReadyPollInterval: 5 * time.Second,
		Now:               func() time.Time { return curTime },
		Sleep: func(_ context.Context, d time.Duration) bool {
			sleeps++
			curTime = curTime.Add(d)
			return true
		},
	}
	spec := VerifiedSpec{
		ReadyStrategy: state.ReadyStrategyHook,
		ReadySettle:   1500 * time.Millisecond,
		ReadyTimeout:  10 * time.Second,
		SubmitKeys:    []string{"Enter"},
		Verify:        state.DeliveryVerifyNone,
	}

	res1 := DeliverVerified(context.Background(), spec, "first", opts)
	if res1.Outcome != OutcomeDelivered || sleeps == 0 {
		t.Fatalf("first delivery: expected delivered after waiting, got res=%+v sleeps=%d", res1, sleeps)
	}
	sleepsAfterFirst := sleeps
	res2 := DeliverVerified(context.Background(), spec, "second", opts)
	if res2.Outcome != OutcomeDelivered || sleeps != sleepsAfterFirst {
		t.Fatalf("second delivery must skip readiness wait via timeout memo: res=%+v sleeps=%d (was %d)", res2, sleeps, sleepsAfterFirst)
	}
}

func TestDeliverVerified_SkipReadyWaitRunsNoReadinessProbe(t *testing.T) {
	dir := t.TempDir()
	runner := &fakeVerifiedRunner{hasSession: false}
	res := DeliverVerified(context.Background(), VerifiedSpec{
		ReadyStrategy: state.ReadyStrategyHook,
		ReadyTimeout:  90 * time.Second,
		SubmitKeys:    []string{"Enter"},
		InterruptKeys: []string{"C-c"},
		Verify:        state.DeliveryVerifyNone,
	}, "interrupt-msg", VerifiedOptions{
		Runner:        runner,
		Interrupt:     true,
		SkipReadyWait: true,
		InitRunPath:   filepath.Join(dir, "init-run"),
		LockPath:      filepath.Join(dir, "deliver.lock"),
	})
	if res.Outcome != OutcomeDelivered || runner.pasteCount != 1 {
		t.Fatalf("expected immediate interrupt paste, got res=%+v pasteCount=%d", res, runner.pasteCount)
	}
	for _, argv := range runner.calls {
		if len(argv) >= 2 && (argv[1] == "has-session" || argv[1] == "display-message") {
			t.Fatalf("SkipReadyWait must not run readiness probe, saw %v", argv)
		}
	}
}

func TestDeliverVerified_PromptEventsNonceMismatchIgnored(t *testing.T) {
	dir := t.TempDir()
	initPath := filepath.Join(dir, "init-run")
	readyPath := filepath.Join(dir, "ready")
	eventsPath := filepath.Join(dir, "events")
	lockPath := filepath.Join(dir, "deliver.lock")

	const currentNonce = "55555555555555555555555555555555"
	const staleNonce = "66666666666666666666666666666666"
	curTime := time.Unix(2000, 0)
	if err := os.WriteFile(initPath, []byte(state.FormatInitRunSpec(currentNonce, api.ReadySpec{
		Strategy: state.ReadyStrategyHook,
		Settle:   100 * time.Millisecond,
		Timeout:  10 * time.Second,
	})), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(readyPath, []byte(state.FormatReadyMarkerAt(currentNonce, curTime.Add(-time.Second))), 0o644); err != nil {
		t.Fatal(err)
	}

	runner := &fakeVerifiedRunner{
		hasSession: true,
		createdAt:  1990,
		onPaste: func(_ int, _ string) {
			// Write prompt-events with a mismatched nonce from an earlier run.
			writePromptEvents(t, eventsPath, staleNonce, 5, state.DeliveryVerifyEventPromptSubmit, map[string]int64{
				state.DeliveryVerifyEventPromptSubmit: 5,
			})
		},
	}

	res := DeliverVerified(context.Background(), VerifiedSpec{
		ReadyStrategy: state.ReadyStrategyHook,
		ReadySettle:   100 * time.Millisecond,
		ReadyTimeout:  10 * time.Second,
		SubmitKeys:    []string{"Enter"},
		Verify:        state.DeliveryVerifyHook,
		VerifyEvents:  []string{state.DeliveryVerifyEventPromptSubmit},
		VerifyTimeout: 200 * time.Millisecond,
		Retries:       0,
	}, "must-not-confirm", VerifiedOptions{
		Runner:              runner,
		InitRunPath:         initPath,
		ReadyMarkerPath:     readyPath,
		PromptEventsPath:    eventsPath,
		LockPath:            lockPath,
		ConfirmPollInterval: 50 * time.Millisecond,
		IsBusy:              func() bool { return false },
		Now:                 func() time.Time { return curTime },
		Sleep: func(_ context.Context, d time.Duration) bool {
			curTime = curTime.Add(d)
			return true
		},
	})
	if res.Outcome != OutcomeUnconfirmed || res.Verified {
		t.Fatalf("mismatched nonce in prompt-events must not confirm delivery, got %+v", res)
	}
}

func TestDeliverVerified_RetryOnIdleAndBusyNoRetry(t *testing.T) {
	dir := t.TempDir()
	initPath := filepath.Join(dir, "init-run")
	readyPath := filepath.Join(dir, "ready")
	eventsPath := filepath.Join(dir, "events")
	lockPath := filepath.Join(dir, "deliver.lock")

	const nonce = "11111111111111111111111111111111"
	curTime := time.Unix(2000, 0)
	if err := os.WriteFile(initPath, []byte(state.FormatInitRunSpec(nonce, api.ReadySpec{
		Strategy: state.ReadyStrategyHook,
		Settle:   100 * time.Millisecond,
		Timeout:  10 * time.Second,
	})), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(readyPath, []byte(state.FormatReadyMarkerAt(nonce, curTime.Add(-5*time.Second))), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Run("idle retries once and confirms on second attempt", func(t *testing.T) {
		_ = os.Remove(eventsPath)
		runner := &fakeVerifiedRunner{
			hasSession: true,
			createdAt:  1990,
			onPaste: func(attempt int, _ string) {
				if attempt == 2 {
					writePromptEvents(t, eventsPath, nonce, 1, state.DeliveryVerifyEventPromptSubmit, map[string]int64{
						state.DeliveryVerifyEventPromptSubmit: 1,
					})
				}
			},
		}
		res := DeliverVerified(context.Background(), VerifiedSpec{
			ReadyStrategy: state.ReadyStrategyHook,
			ReadySettle:   100 * time.Millisecond,
			ReadyTimeout:  10 * time.Second,
			SubmitKeys:    []string{"Enter"},
			Verify:        state.DeliveryVerifyHook,
			VerifyEvents:  []string{state.DeliveryVerifyEventPromptSubmit},
			VerifyTimeout: 200 * time.Millisecond,
			Retries:       1,
		}, "retry-msg", VerifiedOptions{
			Runner:              runner,
			InitRunPath:         initPath,
			ReadyMarkerPath:     readyPath,
			PromptEventsPath:    eventsPath,
			LockPath:            lockPath,
			ConfirmPollInterval: 50 * time.Millisecond,
			IsBusy:              func() bool { return false },
			Now:                 func() time.Time { return curTime },
			Sleep: func(_ context.Context, d time.Duration) bool {
				curTime = curTime.Add(d)
				return true
			},
		})
		if res.Outcome != OutcomeDelivered || !res.Verified || res.Attempts != 2 {
			t.Fatalf("got %+v, want delivered verified=true attempts=2", res)
		}
	})

	t.Run("busy target returns delivered verified=false verify=busy without retry", func(t *testing.T) {
		_ = os.Remove(eventsPath)
		runner := &fakeVerifiedRunner{hasSession: true, createdAt: 1990}
		sleepCalls := 0
		res := DeliverVerified(context.Background(), VerifiedSpec{
			ReadyStrategy: state.ReadyStrategyHook,
			ReadySettle:   100 * time.Millisecond,
			ReadyTimeout:  10 * time.Second,
			SubmitKeys:    []string{"Enter"},
			Verify:        state.DeliveryVerifyHook,
			VerifyEvents:  []string{state.DeliveryVerifyEventPromptSubmit},
			VerifyTimeout: 10 * time.Second,
			Retries:       1,
		}, "busy-msg", VerifiedOptions{
			Runner:              runner,
			InitRunPath:         initPath,
			ReadyMarkerPath:     readyPath,
			PromptEventsPath:    eventsPath,
			LockPath:            lockPath,
			ConfirmPollInterval: 50 * time.Millisecond,
			IsBusy:              func() bool { return true },
			Now:                 func() time.Time { return curTime },
			Sleep: func(_ context.Context, d time.Duration) bool {
				sleepCalls++
				curTime = curTime.Add(d)
				return true
			},
		})
		if res.Outcome != OutcomeDelivered || res.Stage != StageConfirm || res.Verified || res.Verify != "busy" || res.Attempts != 1 {
			t.Fatalf("got %+v, want delivered stage=confirm verified=false verify=busy attempts=1", res)
		}
		if res.ConfirmMS != 0 {
			t.Fatalf("busy target must skip confirm wait, got ConfirmMS=%d", res.ConfirmMS)
		}
		if sleepCalls != 0 {
			t.Fatalf("busy target must not sleep during confirm, got sleepCalls=%d", sleepCalls)
		}
		if runner.pasteCount != 1 {
			t.Fatalf("busy target must not retry, got pasteCount=%d", runner.pasteCount)
		}
	})
}

func TestDeliverVerified_BusySkipsConfirmWait(t *testing.T) {
	t.Run("real clock returns well under VerifyTimeout when busyBefore", func(t *testing.T) {
		dir := t.TempDir()
		initPath := filepath.Join(dir, "init-run")
		readyPath := filepath.Join(dir, "ready")
		eventsPath := filepath.Join(dir, "events")
		lockPath := filepath.Join(dir, "deliver.lock")
		const nonce = "77777777777777777777777777777777"

		if err := os.WriteFile(initPath, []byte(state.FormatInitRunSpec(nonce, api.ReadySpec{
			Strategy: state.ReadyStrategyHook,
			Settle:   50 * time.Millisecond,
			Timeout:  10 * time.Second,
		})), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(readyPath, []byte(state.FormatReadyMarkerAt(nonce, time.Now().Add(-time.Second))), 0o644); err != nil {
			t.Fatal(err)
		}

		runner := &fakeVerifiedRunner{hasSession: true, createdAt: time.Now().Unix() - 10}
		start := time.Now()
		res := DeliverVerified(context.Background(), VerifiedSpec{
			ReadyStrategy: state.ReadyStrategyHook,
			ReadySettle:   50 * time.Millisecond,
			ReadyTimeout:  10 * time.Second,
			SubmitKeys:    []string{"Enter"},
			Verify:        state.DeliveryVerifyHook,
			VerifyEvents:  []string{state.DeliveryVerifyEventPromptSubmit},
			VerifyTimeout: 10 * time.Second,
			Retries:       1,
		}, "busy-real-clock", VerifiedOptions{
			Runner:           runner,
			InitRunPath:      initPath,
			ReadyMarkerPath:  readyPath,
			PromptEventsPath: eventsPath,
			LockPath:         lockPath,
			IsBusy:           func() bool { return true },
		})
		elapsed := time.Since(start)

		if res.Outcome != OutcomeDelivered || res.Stage != StageConfirm || res.Verified || res.Verify != "busy" || res.Attempts != 1 {
			t.Fatalf("got %+v, want delivered stage=confirm verified=false verify=busy attempts=1", res)
		}
		if res.ConfirmMS != 0 {
			t.Fatalf("expected ConfirmMS=0, got %d", res.ConfirmMS)
		}
		if elapsed >= time.Second {
			t.Fatalf("expected immediate return well under 10s VerifyTimeout, took %v", elapsed)
		}
		if runner.pasteCount != 1 {
			t.Fatalf("expected 1 paste, got %d", runner.pasteCount)
		}
	})

	t.Run("idle attempt 1 timeout then busy before attempt 2 skips attempt 2 confirm wait", func(t *testing.T) {
		dir := t.TempDir()
		initPath := filepath.Join(dir, "init-run")
		readyPath := filepath.Join(dir, "ready")
		eventsPath := filepath.Join(dir, "events")
		lockPath := filepath.Join(dir, "deliver.lock")
		const nonce = "88888888888888888888888888888888"

		clk := newFakeClock(time.Unix(1700000100, 0))
		if err := os.WriteFile(initPath, []byte(state.FormatInitRunSpec(nonce, api.ReadySpec{
			Strategy: state.ReadyStrategyHook,
			Settle:   100 * time.Millisecond,
			Timeout:  5 * time.Second,
		})), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(readyPath, []byte(state.FormatReadyMarkerAt(nonce, clk.Now().Add(-time.Second))), 0o644); err != nil {
			t.Fatal(err)
		}

		busyCalls := 0
		isBusy := func() bool {
			busyCalls++
			// Call 1: attempt 1 busyBefore -> false
			// Call 2: attempt 1 busyAfter -> false (allows retry)
			// Call 3: attempt 2 busyBefore -> true (skips attempt 2 confirm wait)
			return busyCalls >= 3
		}

		runner := &fakeVerifiedRunner{hasSession: true, createdAt: 1700000000}
		res := DeliverVerified(context.Background(), VerifiedSpec{
			ReadyStrategy: state.ReadyStrategyHook,
			ReadySettle:   100 * time.Millisecond,
			ReadyTimeout:  5 * time.Second,
			SubmitKeys:    []string{"Enter"},
			Verify:        state.DeliveryVerifyHook,
			VerifyEvents:  []string{state.DeliveryVerifyEventPromptSubmit},
			VerifyTimeout: 500 * time.Millisecond,
			Retries:       1,
		}, "idle-then-busy-retry", VerifiedOptions{
			Runner:              runner,
			InitRunPath:         initPath,
			ReadyMarkerPath:     readyPath,
			PromptEventsPath:    eventsPath,
			LockPath:            lockPath,
			ConfirmPollInterval: 100 * time.Millisecond,
			IsBusy:              isBusy,
			Now:                 clk.Now,
			Sleep:               clk.Sleep,
		})

		if res.Outcome != OutcomeDelivered || res.Stage != StageConfirm || res.Verified || res.Verify != "busy" || res.Attempts != 2 {
			t.Fatalf("got %+v, want delivered stage=confirm verified=false verify=busy attempts=2", res)
		}
		if res.ConfirmMS != 500 {
			t.Fatalf("expected ConfirmMS=500 (attempt 1 only, attempt 2 skipped), got %d", res.ConfirmMS)
		}
		if runner.pasteCount != 2 {
			t.Fatalf("expected 2 pastes, got %d", runner.pasteCount)
		}
		if busyCalls != 3 {
			t.Fatalf("expected 3 IsBusy calls (no busyAfter on busy attempt 2), got %d", busyCalls)
		}
	})
}

// TestDeliverVerified_RealTmux exercises DeliverVerified against a real tmux
// server on an isolated socket (-L):
//   - delayed reader: first paste is missed, reader mounts before second paste
//     and bumps /tmp/scion-prompt-events -> delivered, verified=true, attempts=2.
//   - never-mounting reader: no confirmation across retries -> unconfirmed.
func TestDeliverVerified_RealTmux(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}

	newIsolatedTmux := func(t *testing.T, shellCmd string) Runner {
		t.Helper()
		socket := fmt.Sprintf("scion-ver-%d-%d", os.Getpid(), time.Now().UnixNano())
		create := exec.Command("tmux", "-L", socket, "new-session", "-d", "-s", "scion", shellCmd)
		if out, err := create.CombinedOutput(); err != nil {
			t.Fatalf("tmux new-session failed: %v (%s)", err, string(out))
		}
		t.Cleanup(func() {
			_ = exec.Command("tmux", "-L", socket, "kill-server").Run()
		})
		return realTmuxSocketRunner{socket: socket}
	}

	t.Run("delayed reader retries and confirms", func(t *testing.T) {
		dir := t.TempDir()
		initPath := filepath.Join(dir, "init-run")
		readyPath := filepath.Join(dir, "ready")
		eventsPath := filepath.Join(dir, "events")
		lockPath := filepath.Join(dir, "deliver.lock")
		gatePath := filepath.Join(dir, "reader-gate")
		const nonce = "22222222222222222222222222222222"

		if err := os.WriteFile(initPath, []byte(state.FormatInitRunSpec(nonce, api.ReadySpec{
			Strategy: state.ReadyStrategyHook,
			Settle:   50 * time.Millisecond,
			Timeout:  10 * time.Second,
		})), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(readyPath, []byte(state.FormatReadyMarkerAt(nonce, time.Now().Add(-time.Second))), 0o644); err != nil {
			t.Fatal(err)
		}

		// Gate the reader on an explicit file signal rather than a wall-clock
		// sleep so attempt 1 is guaranteed to expire its verify window before
		// the reader consumes from the cooked-mode PTY and writes the
		// prompt-events confirmation on attempt 2.
		script := fmt.Sprintf(`while [ ! -f %q ]; do sleep 0.01; done; while read -r line; do case "$line" in *hello-delayed*) printf '{"nonce":"%s","seq":1,"at_ms":1,"event":"prompt-submit","event_seq":{"prompt-submit":1}}\n' > %q; break;; esac; done; sleep 10`, gatePath, nonce, eventsPath)
		baseRunner := newIsolatedTmux(t, script)
		var pasteCalls atomic.Int32
		runner := RunnerFunc(func(ctx context.Context, argv []string, stdin io.Reader) (string, error) {
			if len(argv) >= 2 && argv[1] == "paste-buffer" && pasteCalls.Add(1) == 2 {
				if err := os.WriteFile(gatePath, []byte("go"), 0o644); err != nil {
					return "", err
				}
			}
			return baseRunner.Run(ctx, argv, stdin)
		})

		res := DeliverVerified(context.Background(), VerifiedSpec{
			ReadyStrategy: state.ReadyStrategyHook,
			ReadySettle:   50 * time.Millisecond,
			ReadyTimeout:  10 * time.Second,
			SubmitKeys:    []string{"Enter"},
			Verify:        state.DeliveryVerifyHook,
			VerifyEvents:  []string{state.DeliveryVerifyEventPromptSubmit},
			VerifyTimeout: 500 * time.Millisecond,
			Retries:       2,
		}, "hello-delayed", VerifiedOptions{
			Runner:           runner,
			InitRunPath:      initPath,
			ReadyMarkerPath:  readyPath,
			PromptEventsPath: eventsPath,
			LockPath:         lockPath,
			IsBusy:           func() bool { return false },
		})

		if res.Outcome != OutcomeDelivered || !res.Verified || res.Attempts < 2 {
			t.Fatalf("expected delayed reader to confirm on retry, got %+v", res)
		}
	})

	t.Run("never-mounting reader returns unconfirmed", func(t *testing.T) {
		dir := t.TempDir()
		initPath := filepath.Join(dir, "init-run")
		readyPath := filepath.Join(dir, "ready")
		eventsPath := filepath.Join(dir, "events")
		lockPath := filepath.Join(dir, "deliver.lock")
		const nonce = "33333333333333333333333333333333"

		if err := os.WriteFile(initPath, []byte(state.FormatInitRunSpec(nonce, api.ReadySpec{
			Strategy: state.ReadyStrategyHook,
			Settle:   50 * time.Millisecond,
			Timeout:  10 * time.Second,
		})), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(readyPath, []byte(state.FormatReadyMarkerAt(nonce, time.Now().Add(-time.Second))), 0o644); err != nil {
			t.Fatal(err)
		}

		runner := newIsolatedTmux(t, "sleep 30")
		res := DeliverVerified(context.Background(), VerifiedSpec{
			ReadyStrategy: state.ReadyStrategyHook,
			ReadySettle:   50 * time.Millisecond,
			ReadyTimeout:  10 * time.Second,
			SubmitKeys:    []string{"Enter"},
			Verify:        state.DeliveryVerifyHook,
			VerifyEvents:  []string{state.DeliveryVerifyEventPromptSubmit},
			VerifyTimeout: 250 * time.Millisecond,
			Retries:       1,
		}, "hello-unmounted", VerifiedOptions{
			Runner:           runner,
			InitRunPath:      initPath,
			ReadyMarkerPath:  readyPath,
			PromptEventsPath: eventsPath,
			LockPath:         lockPath,
			IsBusy:           func() bool { return false },
		})

		if res.Outcome != OutcomeUnconfirmed || res.Verified || res.Attempts != 2 {
			t.Fatalf("expected unconfirmed after 2 attempts, got %+v", res)
		}
	})
}

type realTmuxSocketRunner struct {
	socket string
}

func (r realTmuxSocketRunner) Run(ctx context.Context, argv []string, stdin io.Reader) (string, error) {
	if len(argv) == 0 || argv[0] != "tmux" {
		return "", fmt.Errorf("unexpected argv: %v", argv)
	}
	args := append([]string{"-L", r.socket}, argv[1:]...)
	cmd := exec.CommandContext(ctx, "tmux", args...)
	cmd.Stdin = stdin
	out, err := cmd.CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("tmux %s: %w (%s)", strings.Join(argv[1:], " "), err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

type fakeClock struct {
	t time.Time
}

func newFakeClock(start time.Time) *fakeClock { return &fakeClock{t: start} }
func (c *fakeClock) Now() time.Time           { return c.t }
func (c *fakeClock) Sleep(ctx context.Context, d time.Duration) bool {
	if ctx.Err() != nil {
		return false
	}
	c.t = c.t.Add(d)
	return true
}

func TestDeliverVerified_SkipReadyWaitIgnoredOnVerifyHook(t *testing.T) {
	dir := t.TempDir()
	clk := newFakeClock(time.Unix(1700000000, 0))
	runner := &fakeVerifiedRunner{hasSession: true, createdAt: 1700000000}

	res := DeliverVerified(context.Background(), VerifiedSpec{
		ReadyStrategy: state.ReadyStrategyHook,
		ReadySettle:   500 * time.Millisecond,
		ReadyTimeout:  2 * time.Second,
		SubmitKeys:    []string{"Enter"},
		InterruptKeys: []string{"Escape", "C-c"},
		Verify:        state.DeliveryVerifyHook,
		VerifyEvents:  []string{state.DeliveryVerifyEventPromptSubmit},
		VerifyTimeout: time.Second,
		Retries:       1,
	}, "interrupt text", VerifiedOptions{
		Runner:            runner,
		Interrupt:         true,
		SkipReadyWait:     true, // broker passed --no-ready-wait, but container verify=hook is authoritative
		InitRunPath:       filepath.Join(dir, "missing-init-run"),
		ReadyMarkerPath:   filepath.Join(dir, "missing-ready"),
		ReadyTimedOutPath: filepath.Join(dir, "timedout"),
		PromptEventsPath:  filepath.Join(dir, "events"),
		LockPath:          filepath.Join(dir, "deliver.lock"),
		ReadyPollInterval: 200 * time.Millisecond,
		IsBusy:            func() bool { return false },
		Now:               clk.Now,
		Sleep:             clk.Sleep,
	})

	if res.Outcome != OutcomeNotReadyTimeout {
		t.Fatalf("expected not_ready_timeout when verify=hook even with SkipReadyWait=true, got %+v", res)
	}
	if res.Attempts != 1 {
		t.Fatalf("expected Attempts=1, got %+v", res)
	}
	for _, argv := range runner.calls {
		joined := strings.Join(argv, " ")
		if strings.Contains(joined, "paste-buffer") || strings.Contains(joined, "load-buffer") ||
			strings.Contains(joined, "Escape") || strings.Contains(joined, "C-c") {
			t.Fatalf("must not paste or send interrupt keys when verify=hook and not ready, got call %q", joined)
		}
	}
}

func TestDeliverVerified_RetryDowngradesInterruptPaste(t *testing.T) {
	dir := t.TempDir()
	initPath := filepath.Join(dir, "init-run")
	readyPath := filepath.Join(dir, "ready")
	eventsPath := filepath.Join(dir, "events")
	lockPath := filepath.Join(dir, "deliver.lock")
	const nonce = "44444444444444444444444444444444"

	clk := newFakeClock(time.Unix(1700000100, 0))
	if err := os.WriteFile(initPath, []byte(state.FormatInitRunSpec(nonce, api.ReadySpec{
		Strategy: state.ReadyStrategyHook,
		Settle:   100 * time.Millisecond,
		Timeout:  5 * time.Second,
	})), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(readyPath, []byte(state.FormatReadyMarkerAt(nonce, clk.Now().Add(-time.Second))), 0o644); err != nil {
		t.Fatal(err)
	}

	runner := &fakeVerifiedRunner{hasSession: true, createdAt: 1700000000}
	res := DeliverVerified(context.Background(), VerifiedSpec{
		ReadyStrategy: state.ReadyStrategyHook,
		ReadySettle:   100 * time.Millisecond,
		ReadyTimeout:  5 * time.Second,
		SubmitKeys:    []string{"Enter"},
		InterruptKeys: []string{"Escape", "C-c"},
		Verify:        state.DeliveryVerifyHook,
		VerifyEvents:  []string{state.DeliveryVerifyEventPromptSubmit},
		VerifyTimeout: 500 * time.Millisecond,
		Retries:       1,
	}, "interrupt once", VerifiedOptions{
		Runner:              runner,
		Interrupt:           true,
		InitRunPath:         initPath,
		ReadyMarkerPath:     readyPath,
		PromptEventsPath:    eventsPath,
		LockPath:            lockPath,
		ConfirmPollInterval: 100 * time.Millisecond,
		IsBusy:              func() bool { return false },
		Now:                 clk.Now,
		Sleep:               clk.Sleep,
	})

	if res.Outcome != OutcomeUnconfirmed || res.Attempts != 2 {
		t.Fatalf("expected unconfirmed after 2 attempts, got %+v", res)
	}
	var pasteCount, escapeCount, ctrlCCount int
	for _, argv := range runner.calls {
		joined := strings.Join(argv, " ")
		if strings.Contains(joined, "paste-buffer") {
			pasteCount++
		}
		if strings.Contains(joined, "send-keys") && strings.Contains(joined, "Escape") {
			escapeCount++
		}
		if strings.Contains(joined, "send-keys") && strings.Contains(joined, "C-c") {
			ctrlCCount++
		}
	}
	if pasteCount != 2 {
		t.Fatalf("expected 2 pastes across attempt 1 + retry, got %d", pasteCount)
	}
	if escapeCount != 1 || ctrlCCount != 1 {
		t.Fatalf("expected interrupt keys sent exactly once (attempt 1 only), got Escape=%d C-c=%d", escapeCount, ctrlCCount)
	}
}

func TestDeliverVerified_EmptyTextSkipsConfirmAndRetry(t *testing.T) {
	dir := t.TempDir()
	initPath := filepath.Join(dir, "init-run")
	readyPath := filepath.Join(dir, "ready")
	eventsPath := filepath.Join(dir, "events")
	lockPath := filepath.Join(dir, "deliver.lock")
	const nonce = "55555555555555555555555555555555"

	clk := newFakeClock(time.Unix(1700000100, 0))
	if err := os.WriteFile(initPath, []byte(state.FormatInitRunSpec(nonce, api.ReadySpec{
		Strategy: state.ReadyStrategyHook,
		Settle:   100 * time.Millisecond,
		Timeout:  5 * time.Second,
	})), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(readyPath, []byte(state.FormatReadyMarkerAt(nonce, clk.Now().Add(-time.Second))), 0o644); err != nil {
		t.Fatal(err)
	}

	runner := &fakeVerifiedRunner{hasSession: true, createdAt: 1700000000}
	res := DeliverVerified(context.Background(), VerifiedSpec{
		ReadyStrategy: state.ReadyStrategyHook,
		ReadySettle:   100 * time.Millisecond,
		ReadyTimeout:  5 * time.Second,
		SubmitKeys:    []string{"Enter"},
		Verify:        state.DeliveryVerifyHook,
		VerifyEvents:  []string{state.DeliveryVerifyEventPromptSubmit},
		VerifyTimeout: 10 * time.Second,
		Retries:       2,
	}, "", VerifiedOptions{
		Runner:           runner,
		InitRunPath:      initPath,
		ReadyMarkerPath:  readyPath,
		PromptEventsPath: eventsPath,
		LockPath:         lockPath,
		IsBusy:           func() bool { return false },
		Now:              clk.Now,
		Sleep:            clk.Sleep,
	})

	if res.Outcome != OutcomeDelivered || res.Verified || res.Attempts != 1 || res.ConfirmMS != 0 {
		t.Fatalf("expected empty-text delivery to skip confirm/retry and return delivered verified=false attempts=1, got %+v", res)
	}
	var submitCount int
	for _, argv := range runner.calls {
		if strings.Contains(strings.Join(argv, " "), "Enter") {
			submitCount++
		}
	}
	if submitCount != 1 {
		t.Fatalf("expected exactly 1 submit pass for empty text, got %d", submitCount)
	}
}

func TestDeliverVerified_RetryPreservesFirstSeqBaseline(t *testing.T) {
	dir := t.TempDir()
	initPath := filepath.Join(dir, "init-run")
	readyPath := filepath.Join(dir, "ready")
	eventsPath := filepath.Join(dir, "events")
	lockPath := filepath.Join(dir, "deliver.lock")
	const nonce = "66666666666666666666666666666666"

	clk := newFakeClock(time.Unix(1700000100, 0))
	if err := os.WriteFile(initPath, []byte(state.FormatInitRunSpec(nonce, api.ReadySpec{
		Strategy: state.ReadyStrategyHook,
		Settle:   100 * time.Millisecond,
		Timeout:  5 * time.Second,
	})), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(readyPath, []byte(state.FormatReadyMarkerAt(nonce, clk.Now().Add(-time.Second))), 0o644); err != nil {
		t.Fatal(err)
	}

	runner := &fakeVerifiedRunner{hasSession: true, createdAt: 1700000000}
	// Simulate a late confirmation that lands right after attempt 1's confirm
	// deadline expires (when isBusy is checked between attempts), before
	// attempt 2 acquires the lock and pastes.
	busyCalls := 0
	isBusy := func() bool {
		busyCalls++
		if busyCalls == 2 { // busyAfter on attempt 1
			pe := state.PromptEvents{
				Nonce:    nonce,
				Seq:      1,
				AtMS:     clk.Now().UnixMilli(),
				Event:    state.DeliveryVerifyEventPromptSubmit,
				EventSeq: map[string]int64{state.DeliveryVerifyEventPromptSubmit: 1},
			}
			b, _ := json.Marshal(pe)
			_ = os.WriteFile(eventsPath, b, 0o644)
		}
		return false
	}

	res := DeliverVerified(context.Background(), VerifiedSpec{
		ReadyStrategy: state.ReadyStrategyHook,
		ReadySettle:   100 * time.Millisecond,
		ReadyTimeout:  5 * time.Second,
		SubmitKeys:    []string{"Enter"},
		Verify:        state.DeliveryVerifyHook,
		VerifyEvents:  []string{state.DeliveryVerifyEventPromptSubmit},
		VerifyTimeout: 300 * time.Millisecond,
		Retries:       1,
	}, "hello late confirm", VerifiedOptions{
		Runner:              runner,
		InitRunPath:         initPath,
		ReadyMarkerPath:     readyPath,
		PromptEventsPath:    eventsPath,
		LockPath:            lockPath,
		ConfirmPollInterval: 100 * time.Millisecond,
		IsBusy:              isBusy,
		Now:                 clk.Now,
		Sleep:               clk.Sleep,
	})

	if res.Outcome != OutcomeDelivered || !res.Verified || res.Attempts != 1 {
		t.Fatalf("expected late confirmation before retry to return delivered verified=true attempts=1, got %+v", res)
	}
	var pasteCount int
	for _, argv := range runner.calls {
		if strings.Contains(strings.Join(argv, " "), "paste-buffer") {
			pasteCount++
		}
	}
	if pasteCount != 1 {
		t.Fatalf("expected no duplicate paste after late confirmation, got %d pastes", pasteCount)
	}
}

func TestDeliverVerified_BusyAfterPasteDoesNotRetry(t *testing.T) {
	dir := t.TempDir()
	initPath := filepath.Join(dir, "init-run")
	readyPath := filepath.Join(dir, "ready")
	eventsPath := filepath.Join(dir, "prompt-events")
	lockPath := filepath.Join(dir, "deliver.lock")
	nonce := "abcdef0123456789"

	clk := newFakeClock(time.Unix(1700000100, 0))
	if err := os.WriteFile(initPath, []byte(state.FormatInitRunSpec(nonce, api.ReadySpec{
		Strategy: state.ReadyStrategyHook,
		Settle:   100 * time.Millisecond,
		Timeout:  5 * time.Second,
	})), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(readyPath, []byte(state.FormatReadyMarkerAt(nonce, clk.Now().Add(-time.Second))), 0o644); err != nil {
		t.Fatal(err)
	}

	runner := &fakeVerifiedRunner{hasSession: true, createdAt: 1700000000}
	// Idle before paste (call 1 -> false), then busy after unconfirmed paste
	// (call 2 -> true): must return unconfirmed with Attempts==1 and 1 paste
	// rather than retrying into a harness that already started a turn.
	busyCalls := 0
	isBusy := func() bool {
		busyCalls++
		return busyCalls >= 2
	}

	res := DeliverVerified(context.Background(), VerifiedSpec{
		ReadyStrategy: state.ReadyStrategyHook,
		ReadySettle:   100 * time.Millisecond,
		ReadyTimeout:  5 * time.Second,
		SubmitKeys:    []string{"Enter"},
		Verify:        state.DeliveryVerifyHook,
		VerifyEvents:  []string{state.DeliveryVerifyEventPromptSubmit},
		VerifyTimeout: 300 * time.Millisecond,
		Retries:       1,
	}, "hello busy after", VerifiedOptions{
		Runner:              runner,
		InitRunPath:         initPath,
		ReadyMarkerPath:     readyPath,
		PromptEventsPath:    eventsPath,
		LockPath:            lockPath,
		ConfirmPollInterval: 100 * time.Millisecond,
		IsBusy:              isBusy,
		Now:                 clk.Now,
		Sleep:               clk.Sleep,
	})

	if res.Outcome != OutcomeUnconfirmed || res.Verified || res.Attempts != 1 {
		t.Fatalf("expected OutcomeUnconfirmed verified=false attempts=1 when busyAfter=true, got %+v", res)
	}
	var pasteCount int
	for _, argv := range runner.calls {
		if strings.Contains(strings.Join(argv, " "), "paste-buffer") {
			pasteCount++
		}
	}
	if pasteCount != 1 {
		t.Fatalf("expected exactly 1 paste when busyAfter=true (no retry), got %d", pasteCount)
	}
}

func TestDeliverVerified_RetryReadinessFailureAfterPasteReturnsUnconfirmed(t *testing.T) {
	t.Run("attempt 2 readiness timeout after attempt 1 paste returns unconfirmed", func(t *testing.T) {
		dir := t.TempDir()
		initPath := filepath.Join(dir, "init-run")
		readyPath := filepath.Join(dir, "ready")
		eventsPath := filepath.Join(dir, "prompt-events")
		lockPath := filepath.Join(dir, "deliver.lock")
		nonce := "abcdef0123456789"

		clk := newFakeClock(time.Unix(1700000100, 0))
		if err := os.WriteFile(initPath, []byte(state.FormatInitRunSpec(nonce, api.ReadySpec{
			Strategy: state.ReadyStrategyHook,
			Settle:   100 * time.Millisecond,
			Timeout:  500 * time.Millisecond,
		})), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(readyPath, []byte(state.FormatReadyMarkerAt(nonce, clk.Now().Add(-time.Second))), 0o644); err != nil {
			t.Fatal(err)
		}

		runner := &fakeVerifiedRunner{hasSession: true, createdAt: 1700000000}
		// Remove the ready marker as soon as attempt 1 pastes so attempt 2's
		// readiness check never holds and times out.
		runner.onPaste = func(_ int, _ string) {
			_ = os.Remove(readyPath)
		}

		res := DeliverVerified(context.Background(), VerifiedSpec{
			ReadyStrategy: state.ReadyStrategyHook,
			ReadySettle:   100 * time.Millisecond,
			ReadyTimeout:  500 * time.Millisecond,
			SubmitKeys:    []string{"Enter"},
			Verify:        state.DeliveryVerifyHook,
			VerifyEvents:  []string{state.DeliveryVerifyEventPromptSubmit},
			VerifyTimeout: 200 * time.Millisecond,
			Retries:       1,
		}, "hello retry ready fail", VerifiedOptions{
			Runner:              runner,
			InitRunPath:         initPath,
			ReadyMarkerPath:     readyPath,
			PromptEventsPath:    eventsPath,
			LockPath:            lockPath,
			ReadyPollInterval:   50 * time.Millisecond,
			ConfirmPollInterval: 50 * time.Millisecond,
			IsBusy:              func() bool { return false },
			Now:                 clk.Now,
			Sleep:               clk.Sleep,
		})

		if res.Outcome != OutcomeUnconfirmed || res.Verified || res.Attempts != 1 {
			t.Fatalf("expected OutcomeUnconfirmed verified=false attempts=1 (never not_ready_timeout), got %+v", res)
		}
		var pasteCount int
		for _, argv := range runner.calls {
			if strings.Contains(strings.Join(argv, " "), "paste-buffer") {
				pasteCount++
			}
		}
		if pasteCount != 1 {
			t.Fatalf("expected exactly 1 paste, got %d", pasteCount)
		}
	})

	t.Run("attempt 2 ctx cancellation during readiness after attempt 1 paste returns unconfirmed", func(t *testing.T) {
		dir := t.TempDir()
		initPath := filepath.Join(dir, "init-run")
		readyPath := filepath.Join(dir, "ready")
		eventsPath := filepath.Join(dir, "prompt-events")
		lockPath := filepath.Join(dir, "deliver.lock")
		nonce := "abcdef0123456789"

		clk := newFakeClock(time.Unix(1700000100, 0))
		if err := os.WriteFile(initPath, []byte(state.FormatInitRunSpec(nonce, api.ReadySpec{
			Strategy: state.ReadyStrategyHook,
			Settle:   100 * time.Millisecond,
			Timeout:  5 * time.Second,
		})), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(readyPath, []byte(state.FormatReadyMarkerAt(nonce, clk.Now().Add(-time.Second))), 0o644); err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		runner := &fakeVerifiedRunner{hasSession: true, createdAt: 1700000000}
		pasted := false
		runner.onPaste = func(_ int, _ string) {
			pasted = true
			_ = os.Remove(readyPath)
		}
		sleep := func(sctx context.Context, d time.Duration) bool {
			if pasted && clk.Now().Sub(time.Unix(1700000100, 0)) >= 300*time.Millisecond {
				cancel()
				return false
			}
			return clk.Sleep(sctx, d)
		}

		res := DeliverVerified(ctx, VerifiedSpec{
			ReadyStrategy: state.ReadyStrategyHook,
			ReadySettle:   100 * time.Millisecond,
			ReadyTimeout:  5 * time.Second,
			SubmitKeys:    []string{"Enter"},
			Verify:        state.DeliveryVerifyHook,
			VerifyEvents:  []string{state.DeliveryVerifyEventPromptSubmit},
			VerifyTimeout: 200 * time.Millisecond,
			Retries:       1,
		}, "hello retry ctx cancel", VerifiedOptions{
			Runner:              runner,
			InitRunPath:         initPath,
			ReadyMarkerPath:     readyPath,
			PromptEventsPath:    eventsPath,
			LockPath:            lockPath,
			ReadyPollInterval:   50 * time.Millisecond,
			ConfirmPollInterval: 50 * time.Millisecond,
			IsBusy:              func() bool { return false },
			Now:                 clk.Now,
			Sleep:               sleep,
		})

		if res.Outcome != OutcomeUnconfirmed || res.Verified || res.Attempts != 1 {
			t.Fatalf("expected OutcomeUnconfirmed verified=false attempts=1 on attempt 2 ctx cancel, got %+v", res)
		}
	})
}

func TestDeliverVerified_ReadyTimedOutNoFollowSymlink(t *testing.T) {
	dir := t.TempDir()
	initPath := filepath.Join(dir, "init-run")
	targetPath := filepath.Join(dir, "victim")
	timedOutLink := filepath.Join(dir, "timedout-link")
	const nonce = "77777777777777777777777777777777"

	if err := os.WriteFile(targetPath, []byte("untouched"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(targetPath, timedOutLink); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	if err := os.WriteFile(initPath, []byte(state.FormatInitRunSpec(nonce, api.ReadySpec{
		Strategy: state.ReadyStrategyHook,
		Settle:   100 * time.Millisecond,
		Timeout:  400 * time.Millisecond,
	})), 0o644); err != nil {
		t.Fatal(err)
	}

	clk := newFakeClock(time.Unix(1700000100, 0))
	runner := &fakeVerifiedRunner{hasSession: true, createdAt: 1700000000}
	_ = DeliverVerified(context.Background(), VerifiedSpec{
		ReadyStrategy: state.ReadyStrategyHook,
		ReadySettle:   100 * time.Millisecond,
		ReadyTimeout:  400 * time.Millisecond,
		SubmitKeys:    []string{"Enter"},
		Verify:        state.DeliveryVerifyNone,
	}, "hello", VerifiedOptions{
		Runner:            runner,
		InitRunPath:       initPath,
		ReadyMarkerPath:   filepath.Join(dir, "missing-ready"),
		ReadyTimedOutPath: timedOutLink,
		LockPath:          filepath.Join(dir, "deliver.lock"),
		ReadyPollInterval: 100 * time.Millisecond,
		Now:               clk.Now,
		Sleep:             clk.Sleep,
	})

	got, err := os.ReadFile(targetPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "untouched" {
		t.Fatalf("symlink target was overwritten: got %q, want %q", string(got), "untouched")
	}
}

const antigravityTestPanePattern = `(?m)^─{10,}\r?\n>[^\n]*\r?\n─{10,}`

const antigravitySplashPane = "   Welcome to the Antigravity CLI.\n   ⣷  Signing in...\n"

const antigravityResumeReadyPane = "────────────────────────────────────────────────────────────────────────────────\n" +
	"> Auto mode: edits & safe commands auto-approved (shift+tab to cycle)\n" +
	"────────────────────────────────────────────────────────────────────────────────\n"

// TestDeliverVerified_Repro3_AntigravitySlowMount simulates findings repro-3:
// Antigravity uses delay=8s + pane_pattern + verify=hook (model-start).
// A slow TUI mount past 8s must end delivered (verified=true) after gating or
// retry, or unconfirmed (partial) / not_ready_timeout — never a silent delivered.
func TestDeliverVerified_Repro3_AntigravitySlowMount(t *testing.T) {
	const nonce = "77777777777777777777777777777777"

	t.Run("pane_pattern gates paste past 8s until TUI input box mounts", func(t *testing.T) {
		dir := t.TempDir()
		initPath := filepath.Join(dir, "init-run")
		eventsPath := filepath.Join(dir, "events")
		lockPath := filepath.Join(dir, "deliver.lock")
		sessionStart := time.Unix(1700000000, 0)
		clk := newFakeClock(sessionStart)

		if err := os.WriteFile(initPath, []byte(state.FormatInitRunSpec(nonce, api.ReadySpec{
			Strategy: state.ReadyStrategyDelay,
			Settle:   8 * time.Second,
		})), 0o644); err != nil {
			t.Fatal(err)
		}

		// TUI input box renders at t=+12s (past the 8s delay).
		tuiMountedAt := sessionStart.Add(12 * time.Second)
		runner := &fakeVerifiedRunner{
			hasSession: true,
			createdAt:  sessionStart.Unix(),
			paneFn: func() string {
				if clk.Now().Before(tuiMountedAt) {
					return antigravitySplashPane
				}
				return antigravityResumeReadyPane
			},
			onPaste: func(attempt int, _ string) {
				if clk.Now().Before(tuiMountedAt) {
					t.Errorf("pasted before TUI mounted at %s (now=%s)", tuiMountedAt, clk.Now())
					return
				}
				pe := state.PromptEvents{
					Nonce:    nonce,
					Seq:      1,
					AtMS:     clk.Now().UnixMilli(),
					Event:    state.DeliveryVerifyEventModelStart,
					EventSeq: map[string]int64{state.DeliveryVerifyEventModelStart: 1},
					LastHook: state.DeliveryVerifyEventModelStart,
				}
				b, _ := json.Marshal(pe)
				_ = os.WriteFile(eventsPath, b, 0o644)
			},
		}

		res := DeliverVerified(context.Background(), VerifiedSpec{
			ReadyStrategy:    state.ReadyStrategyDelay,
			ReadySettle:      8 * time.Second,
			ReadyPanePattern: antigravityTestPanePattern,
			SubmitKeys:       []string{"Enter"},
			Verify:           state.DeliveryVerifyHook,
			VerifyEvents:     []string{state.DeliveryVerifyEventModelStart},
			VerifyTimeout:    10 * time.Second,
			Retries:          1,
		}, "wake message", VerifiedOptions{
			Runner:           runner,
			InitRunPath:      initPath,
			PromptEventsPath: eventsPath,
			LockPath:         lockPath,
			IsBusy:           func() bool { return false },
			Now:              clk.Now,
			Sleep:            clk.Sleep,
		})

		if res.Outcome != OutcomeDelivered || !res.Verified || res.Verify != "hook:model-start" || res.Attempts != 1 {
			t.Fatalf("got %+v, want delivered verified=true verify=hook:model-start attempts=1", res)
		}
		if res.ReadyMS < 12000 {
			t.Fatalf("ReadyMS = %d, want >= 12000 (waited for pane_pattern)", res.ReadyMS)
		}
	})

	t.Run("first paste dropped before TUI stdin mounts recovers on retry", func(t *testing.T) {
		dir := t.TempDir()
		initPath := filepath.Join(dir, "init-run")
		eventsPath := filepath.Join(dir, "events")
		lockPath := filepath.Join(dir, "deliver.lock")
		sessionStart := time.Unix(1700000000, 0)
		clk := newFakeClock(sessionStart)

		if err := os.WriteFile(initPath, []byte(state.FormatInitRunSpec(nonce, api.ReadySpec{
			Strategy: state.ReadyStrategyDelay,
			Settle:   8 * time.Second,
		})), 0o644); err != nil {
			t.Fatal(err)
		}

		// Stdin only starts accepting input at t=+15s (attempt 1 at t=+8s drops,
		// attempt 2 at t=+18s succeeds and fires model-start).
		stdinReadyAt := sessionStart.Add(15 * time.Second)
		runner := &fakeVerifiedRunner{
			hasSession: true,
			createdAt:  sessionStart.Unix(),
			paneFn:     func() string { return antigravityResumeReadyPane },
			onPaste: func(attempt int, _ string) {
				if clk.Now().Before(stdinReadyAt) {
					return // dropped
				}
				pe := state.PromptEvents{
					Nonce:    nonce,
					Seq:      1,
					AtMS:     clk.Now().UnixMilli(),
					Event:    state.DeliveryVerifyEventModelStart,
					EventSeq: map[string]int64{state.DeliveryVerifyEventModelStart: 1},
					LastHook: state.DeliveryVerifyEventModelStart,
				}
				b, _ := json.Marshal(pe)
				_ = os.WriteFile(eventsPath, b, 0o644)
			},
		}

		res := DeliverVerified(context.Background(), VerifiedSpec{
			ReadyStrategy:    state.ReadyStrategyDelay,
			ReadySettle:      8 * time.Second,
			ReadyPanePattern: antigravityTestPanePattern,
			SubmitKeys:       []string{"Enter"},
			Verify:           state.DeliveryVerifyHook,
			VerifyEvents:     []string{state.DeliveryVerifyEventModelStart},
			VerifyTimeout:    10 * time.Second,
			Retries:          1,
		}, "wake message", VerifiedOptions{
			Runner:           runner,
			InitRunPath:      initPath,
			PromptEventsPath: eventsPath,
			LockPath:         lockPath,
			IsBusy:           func() bool { return false },
			Now:              clk.Now,
			Sleep:            clk.Sleep,
		})

		if res.Outcome != OutcomeDelivered || !res.Verified || res.Verify != "hook:model-start" || res.Attempts != 2 {
			t.Fatalf("got %+v, want delivered verified=true verify=hook:model-start attempts=2", res)
		}
	})

	t.Run("TUI never confirms ends unconfirmed never silent delivered", func(t *testing.T) {
		dir := t.TempDir()
		initPath := filepath.Join(dir, "init-run")
		eventsPath := filepath.Join(dir, "events")
		lockPath := filepath.Join(dir, "deliver.lock")
		sessionStart := time.Unix(1700000000, 0)
		clk := newFakeClock(sessionStart)

		if err := os.WriteFile(initPath, []byte(state.FormatInitRunSpec(nonce, api.ReadySpec{
			Strategy: state.ReadyStrategyDelay,
			Settle:   8 * time.Second,
		})), 0o644); err != nil {
			t.Fatal(err)
		}

		runner := &fakeVerifiedRunner{
			hasSession: true,
			createdAt:  sessionStart.Unix(),
			paneFn:     func() string { return antigravityResumeReadyPane },
		}

		res := DeliverVerified(context.Background(), VerifiedSpec{
			ReadyStrategy:    state.ReadyStrategyDelay,
			ReadySettle:      8 * time.Second,
			ReadyPanePattern: antigravityTestPanePattern,
			SubmitKeys:       []string{"Enter"},
			Verify:           state.DeliveryVerifyHook,
			VerifyEvents:     []string{state.DeliveryVerifyEventModelStart},
			VerifyTimeout:    10 * time.Second,
			Retries:          1,
		}, "wake message", VerifiedOptions{
			Runner:           runner,
			InitRunPath:      initPath,
			PromptEventsPath: eventsPath,
			LockPath:         lockPath,
			IsBusy:           func() bool { return false },
			Now:              clk.Now,
			Sleep:            clk.Sleep,
		})

		if res.Outcome != OutcomeUnconfirmed || res.Verified || res.Attempts != 2 {
			t.Fatalf("got %+v, want unconfirmed verified=false attempts=2", res)
		}
	})

	t.Run("pane_pattern never matches returns not_ready_timeout without pasting", func(t *testing.T) {
		dir := t.TempDir()
		initPath := filepath.Join(dir, "init-run")
		lockPath := filepath.Join(dir, "deliver.lock")
		sessionStart := time.Unix(1700000000, 0)
		clk := newFakeClock(sessionStart)

		if err := os.WriteFile(initPath, []byte(state.FormatInitRunSpec(nonce, api.ReadySpec{
			Strategy: state.ReadyStrategyDelay,
			Settle:   8 * time.Second,
		})), 0o644); err != nil {
			t.Fatal(err)
		}

		runner := &fakeVerifiedRunner{
			hasSession: true,
			createdAt:  sessionStart.Unix(),
			paneFn:     func() string { return antigravitySplashPane },
		}

		res := DeliverVerified(context.Background(), VerifiedSpec{
			ReadyStrategy:    state.ReadyStrategyDelay,
			ReadySettle:      8 * time.Second,
			ReadyPanePattern: antigravityTestPanePattern,
			SubmitKeys:       []string{"Enter"},
			Verify:           state.DeliveryVerifyHook,
			VerifyEvents:     []string{state.DeliveryVerifyEventModelStart},
			VerifyTimeout:    10 * time.Second,
			Retries:          1,
		}, "wake message", VerifiedOptions{
			Runner:            runner,
			InitRunPath:       initPath,
			PromptEventsPath:  filepath.Join(dir, "events"),
			LockPath:          lockPath,
			ReadyPollInterval: 500 * time.Millisecond,
			IsBusy:            func() bool { return false },
			Now:               clk.Now,
			Sleep:             clk.Sleep,
		})

		if res.Outcome != OutcomeNotReadyTimeout || res.Stage != StageReady {
			t.Fatalf("got %+v, want not_ready_timeout stage=ready", res)
		}
		if runner.pasteCount != 0 {
			t.Fatalf("pasteCount = %d, want 0 (never paste blind when pane_pattern fails)", runner.pasteCount)
		}
	})
}

// TestDeliverVerified_HookStartEndBusyDetection verifies §3.3 step 3:
// an unmatched *-start hook (e.g. model-start, tool-start) in
// HarnessPromptEventsFile marks the harness busy even when agent-info.json
// reports idle, and a matching *-end hook clears busy so idle retry runs.
func TestDeliverVerified_HookStartEndBusyDetection(t *testing.T) {
	const nonce = "88888888888888888888888888888888"

	writeEvents := func(t *testing.T, path string, pe state.PromptEvents) {
		t.Helper()
		b, err := json.Marshal(pe)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("unmatched model-start marks busy even when agent-info is idle", func(t *testing.T) {
		dir := t.TempDir()
		initPath := filepath.Join(dir, "init-run")
		eventsPath := filepath.Join(dir, "events")
		infoPath := filepath.Join(dir, "agent-info.json")
		lockPath := filepath.Join(dir, "deliver.lock")
		clk := newFakeClock(time.Unix(1700000100, 0))

		_ = os.WriteFile(initPath, []byte(state.FormatInitRunSpec(nonce, api.ReadySpec{
			Strategy: state.ReadyStrategyDelay,
			Settle:   time.Second,
		})), 0o644)
		_ = os.WriteFile(infoPath, []byte(`{"phase":"running","activity":"idle"}`), 0o644)
		writeEvents(t, eventsPath, state.PromptEvents{
			Nonce:    nonce,
			Seq:      1,
			AtMS:     clk.Now().UnixMilli(),
			Event:    state.DeliveryVerifyEventModelStart,
			EventSeq: map[string]int64{state.DeliveryVerifyEventModelStart: 1},
			LastHook: "model-start",
		})

		runner := &fakeVerifiedRunner{hasSession: true, createdAt: 1700000000}
		res := DeliverVerified(context.Background(), VerifiedSpec{
			ReadyStrategy: state.ReadyStrategyDelay,
			ReadySettle:   time.Second,
			SubmitKeys:    []string{"Enter"},
			Verify:        state.DeliveryVerifyHook,
			VerifyEvents:  []string{state.DeliveryVerifyEventModelStart},
			VerifyTimeout: 500 * time.Millisecond,
			Retries:       1,
		}, "queued message", VerifiedOptions{
			Runner:           runner,
			InitRunPath:      initPath,
			PromptEventsPath: eventsPath,
			AgentInfoPath:    infoPath,
			LockPath:         lockPath,
			Now:              clk.Now,
			Sleep:            clk.Sleep,
		})

		if res.Outcome != OutcomeDelivered || res.Verified || res.Verify != "busy" || res.Attempts != 1 {
			t.Fatalf("got %+v, want delivered verified=false verify=busy attempts=1", res)
		}
	})

	t.Run("matching model-end clears busy so unconfirmed retries", func(t *testing.T) {
		dir := t.TempDir()
		initPath := filepath.Join(dir, "init-run")
		eventsPath := filepath.Join(dir, "events")
		infoPath := filepath.Join(dir, "agent-info.json")
		lockPath := filepath.Join(dir, "deliver.lock")
		clk := newFakeClock(time.Unix(1700000100, 0))

		_ = os.WriteFile(initPath, []byte(state.FormatInitRunSpec(nonce, api.ReadySpec{
			Strategy: state.ReadyStrategyDelay,
			Settle:   time.Second,
		})), 0o644)
		_ = os.WriteFile(infoPath, []byte(`{"phase":"running","activity":"idle"}`), 0o644)
		writeEvents(t, eventsPath, state.PromptEvents{
			Nonce:    nonce,
			Seq:      1,
			AtMS:     clk.Now().UnixMilli(),
			Event:    state.DeliveryVerifyEventModelStart,
			EventSeq: map[string]int64{state.DeliveryVerifyEventModelStart: 1},
			LastHook: "model-end",
		})

		runner := &fakeVerifiedRunner{hasSession: true, createdAt: 1700000000}
		res := DeliverVerified(context.Background(), VerifiedSpec{
			ReadyStrategy: state.ReadyStrategyDelay,
			ReadySettle:   time.Second,
			SubmitKeys:    []string{"Enter"},
			Verify:        state.DeliveryVerifyHook,
			VerifyEvents:  []string{state.DeliveryVerifyEventModelStart},
			VerifyTimeout: 500 * time.Millisecond,
			Retries:       1,
		}, "idle message", VerifiedOptions{
			Runner:           runner,
			InitRunPath:      initPath,
			PromptEventsPath: eventsPath,
			AgentInfoPath:    infoPath,
			LockPath:         lockPath,
			Now:              clk.Now,
			Sleep:            clk.Sleep,
		})

		if res.Outcome != OutcomeUnconfirmed || res.Verified || res.Attempts != 2 {
			t.Fatalf("got %+v, want unconfirmed verified=false attempts=2", res)
		}
	})

	t.Run("stale nonce and matched end hooks are not treated as busy", func(t *testing.T) {
		dir := t.TempDir()
		eventsPath := filepath.Join(dir, "events")
		writeEvents(t, eventsPath, state.PromptEvents{Nonce: "other-nonce", LastHook: "model-start"})
		if promptEventsHookIsBusy(eventsPath, nonce) {
			t.Fatal("stale nonce model-start must not be treated as busy")
		}
		writeEvents(t, eventsPath, state.PromptEvents{Nonce: nonce, LastHook: "tool-start"})
		if !promptEventsHookIsBusy(eventsPath, nonce) {
			t.Fatal("tool-start must be treated as busy")
		}
		writeEvents(t, eventsPath, state.PromptEvents{Nonce: nonce, LastHook: "tool-end"})
		if promptEventsHookIsBusy(eventsPath, nonce) {
			t.Fatal("tool-end must clear busy")
		}
	})
}

func TestAntigravityTestPanePatternMatchesConfig(t *testing.T) {
	if antigravityTestPanePattern != config.AntigravityReadyPanePattern {
		t.Fatalf("antigravityTestPanePattern = %q, want %q", antigravityTestPanePattern, config.AntigravityReadyPanePattern)
	}
}

func TestDeliverVerified_HookStrategyWithPanePattern(t *testing.T) {
	const nonce = "99999999999999999999999999999999"

	t.Run("hook strategy waits for pane_pattern after marker settle", func(t *testing.T) {
		dir := t.TempDir()
		initPath := filepath.Join(dir, "init-run")
		readyPath := filepath.Join(dir, "ready")
		eventsPath := filepath.Join(dir, "events")
		lockPath := filepath.Join(dir, "deliver.lock")
		base := time.Unix(1700000000, 0)
		clk := newFakeClock(base)

		_ = os.WriteFile(initPath, []byte(state.FormatInitRunSpec(nonce, api.ReadySpec{
			Strategy: state.ReadyStrategyHook,
			Settle:   500 * time.Millisecond,
			Timeout:  30 * time.Second,
		})), 0o644)
		// Marker written at t=0, settle finishes at t=+500ms, pane renders at t=+3s.
		_ = os.WriteFile(readyPath, []byte(state.FormatReadyMarkerAt(nonce, base)), 0o644)
		paneReadyAt := base.Add(3 * time.Second)
		runner := &fakeVerifiedRunner{
			hasSession: true,
			createdAt:  base.Unix(),
			paneFn: func() string {
				if clk.Now().Before(paneReadyAt) {
					return antigravitySplashPane
				}
				return antigravityResumeReadyPane
			},
			onPaste: func(_ int, _ string) {
				pe := state.PromptEvents{
					Nonce:    nonce,
					Seq:      1,
					AtMS:     clk.Now().UnixMilli(),
					Event:    state.DeliveryVerifyEventPromptSubmit,
					EventSeq: map[string]int64{state.DeliveryVerifyEventPromptSubmit: 1},
				}
				b, _ := json.Marshal(pe)
				_ = os.WriteFile(eventsPath, b, 0o644)
			},
		}

		res := DeliverVerified(context.Background(), VerifiedSpec{
			ReadyStrategy:    state.ReadyStrategyHook,
			ReadySettle:      500 * time.Millisecond,
			ReadyTimeout:     30 * time.Second,
			ReadyPanePattern: antigravityTestPanePattern,
			SubmitKeys:       []string{"Enter"},
			Verify:           state.DeliveryVerifyHook,
			VerifyEvents:     []string{state.DeliveryVerifyEventPromptSubmit},
			VerifyTimeout:    5 * time.Second,
			Retries:          1,
		}, "hello", VerifiedOptions{
			Runner:            runner,
			InitRunPath:       initPath,
			ReadyMarkerPath:   readyPath,
			PromptEventsPath:  eventsPath,
			LockPath:          lockPath,
			ReadyPollInterval: 200 * time.Millisecond,
			IsBusy:            func() bool { return false },
			Now:               clk.Now,
			Sleep:             clk.Sleep,
		})

		if res.Outcome != OutcomeDelivered || !res.Verified || res.Attempts != 1 {
			t.Fatalf("got %+v, want delivered verified=true attempts=1", res)
		}
		if res.ReadyMS < 3000 {
			t.Fatalf("ReadyMS = %d, want >= 3000 (waited for pane_pattern after hook settle)", res.ReadyMS)
		}
	})

	t.Run("hook strategy with unmatched pane_pattern times out without pasting", func(t *testing.T) {
		dir := t.TempDir()
		initPath := filepath.Join(dir, "init-run")
		readyPath := filepath.Join(dir, "ready")
		lockPath := filepath.Join(dir, "deliver.lock")
		base := time.Unix(1700000000, 0)
		clk := newFakeClock(base)

		_ = os.WriteFile(initPath, []byte(state.FormatInitRunSpec(nonce, api.ReadySpec{
			Strategy: state.ReadyStrategyHook,
			Settle:   500 * time.Millisecond,
			Timeout:  5 * time.Second,
		})), 0o644)
		_ = os.WriteFile(readyPath, []byte(state.FormatReadyMarkerAt(nonce, base)), 0o644)
		runner := &fakeVerifiedRunner{
			hasSession: true,
			createdAt:  base.Unix(),
			paneFn:     func() string { return antigravitySplashPane },
		}

		res := DeliverVerified(context.Background(), VerifiedSpec{
			ReadyStrategy:    state.ReadyStrategyHook,
			ReadySettle:      500 * time.Millisecond,
			ReadyTimeout:     5 * time.Second,
			ReadyPanePattern: antigravityTestPanePattern,
			SubmitKeys:       []string{"Enter"},
			Verify:           state.DeliveryVerifyHook,
			VerifyEvents:     []string{state.DeliveryVerifyEventPromptSubmit},
			VerifyTimeout:    5 * time.Second,
			Retries:          1,
		}, "hello", VerifiedOptions{
			Runner:            runner,
			InitRunPath:       initPath,
			ReadyMarkerPath:   readyPath,
			PromptEventsPath:  filepath.Join(dir, "events"),
			LockPath:          lockPath,
			ReadyPollInterval: 200 * time.Millisecond,
			IsBusy:            func() bool { return false },
			Now:               clk.Now,
			Sleep:             clk.Sleep,
		})

		if res.Outcome != OutcomeNotReadyTimeout || res.Stage != StageReady || runner.pasteCount != 0 {
			t.Fatalf("got %+v pastes=%d, want not_ready_timeout stage=ready pastes=0", res, runner.pasteCount)
		}
	})
}

func TestDeliverVerified_PerAttemptConfirmDeadlineClamp(t *testing.T) {
	dir := t.TempDir()
	initPath := filepath.Join(dir, "init-run")
	lockPath := filepath.Join(dir, "deliver.lock")
	const nonce = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	base := time.Unix(1700000000, 0)
	clk := newFakeClock(base.Add(10 * time.Second))

	_ = os.WriteFile(initPath, []byte(state.FormatInitRunSpec(nonce, api.ReadySpec{
		Strategy: state.ReadyStrategyDelay,
		Settle:   time.Second,
	})), 0o644)

	runner := &fakeVerifiedRunner{hasSession: true, createdAt: base.Unix()}
	// VerifyTimeout is 20s, but ConfirmDeadline is only 7s ahead: confirm loop
	// must stop at ConfirmDeadline (7s), not wait the full 20s.
	confirmCap := clk.Now().Add(7 * time.Second)
	res := DeliverVerified(context.Background(), VerifiedSpec{
		ReadyStrategy: state.ReadyStrategyDelay,
		ReadySettle:   time.Second,
		SubmitKeys:    []string{"Enter"},
		Verify:        state.DeliveryVerifyHook,
		VerifyEvents:  []string{state.DeliveryVerifyEventModelStart},
		VerifyTimeout: 20 * time.Second,
		Retries:       1,
	}, "hello", VerifiedOptions{
		Runner:              runner,
		InitRunPath:         initPath,
		PromptEventsPath:    filepath.Join(dir, "events"),
		LockPath:            lockPath,
		ConfirmDeadline:     confirmCap,
		ConfirmPollInterval: 500 * time.Millisecond,
		IsBusy:              func() bool { return false },
		Now:                 clk.Now,
		Sleep:               clk.Sleep,
	})

	if res.Outcome != OutcomeUnconfirmed || res.Attempts != 1 {
		t.Fatalf("got %+v, want unconfirmed attempts=1", res)
	}
	if res.ConfirmMS != 7000 {
		t.Fatalf("ConfirmMS = %d, want 7000 (clamped by ConfirmDeadline)", res.ConfirmMS)
	}
}

func TestDeliverVerified_StrictHookReadiness_NoBlindPaste(t *testing.T) {
	const nonce = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	base := time.Unix(1700000000, 0)

	t.Run("experiment_on_missing_marker_returns_not_ready_timeout", func(t *testing.T) {
		dir := t.TempDir()
		initPath := filepath.Join(dir, "init-run")
		markerPath := filepath.Join(dir, "ready-marker")
		lockPath := filepath.Join(dir, "deliver.lock")
		_ = os.WriteFile(initPath, []byte(state.FormatInitRunSpec(nonce, api.ReadySpec{
			Strategy: state.ReadyStrategyHook,
			Settle:   time.Second,
			Timeout:  2 * time.Second,
		})), 0o644)

		clk := newFakeClock(base)
		runner := &fakeVerifiedRunner{hasSession: true, createdAt: base.Unix()}
		res := DeliverVerified(context.Background(), VerifiedSpec{
			ReadyStrategy:       state.ReadyStrategyHook,
			ReadySettle:         time.Second,
			ReadyTimeout:        2 * time.Second,
			SubmitKeys:          []string{"Enter"},
			Verify:              state.DeliveryVerifyNone,
			StrictHookReadiness: true,
		}, "hello", VerifiedOptions{
			Runner:            runner,
			InitRunPath:       initPath,
			ReadyMarkerPath:   markerPath,
			ReadyTimedOutPath: filepath.Join(dir, "ready-timedout"),
			LockPath:          lockPath,
			ReadyPollInterval: 500 * time.Millisecond,
			IsBusy:            func() bool { return false },
			Now:               clk.Now,
			Sleep:             clk.Sleep,
		})

		if res.Outcome != OutcomeNotReadyTimeout || res.Stage != StageReady {
			t.Fatalf("got outcome=%q stage=%q, want not_ready_timeout/ready", res.Outcome, res.Stage)
		}
		if runner.pasteCount != 0 {
			t.Fatalf("pasteCount = %d, want 0 (must not blind-paste)", runner.pasteCount)
		}
		if res.ReadyDiag == nil || res.ReadyDiag.Reason != ReadyReasonMarkerMissing {
			t.Fatalf("ReadyDiag = %+v, want reason=%q", res.ReadyDiag, ReadyReasonMarkerMissing)
		}
	})

	t.Run("experiment_on_no_session_returns_not_ready_timeout", func(t *testing.T) {
		dir := t.TempDir()
		initPath := filepath.Join(dir, "init-run")
		markerPath := filepath.Join(dir, "ready-marker")
		lockPath := filepath.Join(dir, "deliver.lock")
		_ = os.WriteFile(initPath, []byte(state.FormatInitRunSpec(nonce, api.ReadySpec{
			Strategy: state.ReadyStrategyHook,
			Settle:   time.Second,
			Timeout:  2 * time.Second,
		})), 0o644)

		clk := newFakeClock(base)
		runner := &fakeVerifiedRunner{hasSession: false}
		res := DeliverVerified(context.Background(), VerifiedSpec{
			ReadyStrategy:       state.ReadyStrategyHook,
			ReadySettle:         time.Second,
			ReadyTimeout:        2 * time.Second,
			SubmitKeys:          []string{"Enter"},
			Verify:              state.DeliveryVerifyNone,
			StrictHookReadiness: true,
		}, "hello", VerifiedOptions{
			Runner:            runner,
			InitRunPath:       initPath,
			ReadyMarkerPath:   markerPath,
			ReadyTimedOutPath: filepath.Join(dir, "ready-timedout"),
			LockPath:          lockPath,
			ReadyPollInterval: 500 * time.Millisecond,
			IsBusy:            func() bool { return false },
			Now:               clk.Now,
			Sleep:             clk.Sleep,
		})

		if res.Outcome != OutcomeNotReadyTimeout || res.Stage != StageReady {
			t.Fatalf("got outcome=%q stage=%q, want not_ready_timeout/ready", res.Outcome, res.Stage)
		}
		if runner.pasteCount != 0 {
			t.Fatalf("pasteCount = %d, want 0 (must not blind-paste)", runner.pasteCount)
		}
		if res.ReadyDiag == nil || res.ReadyDiag.Reason != ReadyReasonNoSession {
			t.Fatalf("ReadyDiag = %+v, want reason=%q", res.ReadyDiag, ReadyReasonNoSession)
		}
	})

	t.Run("experiment_off_preserves_legacy_blind_paste", func(t *testing.T) {
		dir := t.TempDir()
		initPath := filepath.Join(dir, "init-run")
		markerPath := filepath.Join(dir, "ready-marker")
		lockPath := filepath.Join(dir, "deliver.lock")
		_ = os.WriteFile(initPath, []byte(state.FormatInitRunSpec(nonce, api.ReadySpec{
			Strategy: state.ReadyStrategyHook,
			Settle:   time.Second,
			Timeout:  2 * time.Second,
		})), 0o644)

		clk := newFakeClock(base)
		runner := &fakeVerifiedRunner{hasSession: true, createdAt: base.Unix()}
		res := DeliverVerified(context.Background(), VerifiedSpec{
			ReadyStrategy:       state.ReadyStrategyHook,
			ReadySettle:         time.Second,
			ReadyTimeout:        2 * time.Second,
			SubmitKeys:          []string{"Enter"},
			Verify:              state.DeliveryVerifyNone,
			StrictHookReadiness: false,
		}, "hello", VerifiedOptions{
			Runner:            runner,
			InitRunPath:       initPath,
			ReadyMarkerPath:   markerPath,
			ReadyTimedOutPath: filepath.Join(dir, "ready-timedout"),
			LockPath:          lockPath,
			ReadyPollInterval: 500 * time.Millisecond,
			IsBusy:            func() bool { return false },
			Now:               clk.Now,
			Sleep:             clk.Sleep,
		})

		if res.Outcome != OutcomeDelivered || runner.pasteCount != 1 {
			t.Fatalf("got %+v pastes=%d, want legacy delivered with 1 paste when experiment OFF", res, runner.pasteCount)
		}
	})

	t.Run("delay_strategy_unaffected_when_experiment_on", func(t *testing.T) {
		dir := t.TempDir()
		lockPath := filepath.Join(dir, "deliver.lock")
		clk := newFakeClock(base)
		runner := &fakeVerifiedRunner{hasSession: false}
		res := DeliverVerified(context.Background(), VerifiedSpec{
			ReadyStrategy:       state.ReadyStrategyDelay,
			ReadySettle:         time.Second,
			ReadyTimeout:        2 * time.Second,
			SubmitKeys:          []string{"Enter"},
			Verify:              state.DeliveryVerifyNone,
			StrictHookReadiness: true,
		}, "hello", VerifiedOptions{
			Runner:            runner,
			LockPath:          lockPath,
			ReadyDeadline:     base.Add(2 * time.Second),
			ReadyPollInterval: 500 * time.Millisecond,
			IsBusy:            func() bool { return false },
			Now:               clk.Now,
			Sleep:             clk.Sleep,
		})

		if res.Outcome != OutcomeDelivered || runner.pasteCount != 1 {
			t.Fatalf("got %+v pastes=%d, want delay strategy unaffected (delivered, 1 paste)", res, runner.pasteCount)
		}
	})

	t.Run("resolve_verified_spec_reads_SCION_HUB_EXPERIMENTS", func(t *testing.T) {
		envOn := func(k string) string {
			if k == "SCION_HUB_EXPERIMENTS" {
				return "hub.conduit, lifecycle.session_start_stall_detection ,hub.conduit_deliver"
			}
			return ""
		}
		specOn, err := ResolveVerifiedSpec(ResolveSpecOptions{Getenv: envOn})
		if err != nil || !specOn.StrictHookReadiness {
			t.Fatalf("expected StrictHookReadiness=true, got %+v err=%v", specOn, err)
		}

		envOff := func(k string) string {
			if k == "SCION_HUB_EXPERIMENTS" {
				return "hub.conduit,hub.conduit_deliver"
			}
			return ""
		}
		specOff, err := ResolveVerifiedSpec(ResolveSpecOptions{Getenv: envOff})
		if err != nil || specOff.StrictHookReadiness {
			t.Fatalf("expected StrictHookReadiness=false, got %+v err=%v", specOff, err)
		}
	})
}

func TestAcquireDeliverLock_AllPlatforms(t *testing.T) {
	dir := t.TempDir()
	lockA := filepath.Join(dir, "deliver-a.lock")
	lockB := filepath.Join(dir, "deliver-b.lock")

	// Empty path is a no-op.
	unlockEmpty, err := acquireDeliverLock(context.Background(), "", 0, 0, time.Time{}, nil, nil)
	if err != nil {
		t.Fatalf("empty path lock: %v", err)
	}
	unlockEmpty()

	// Acquire lockA; another path lockB must still acquire immediately.
	unlockA, err := acquireDeliverLock(context.Background(), lockA, 0, 0, time.Time{}, nil, nil)
	if err != nil {
		t.Fatalf("acquire lockA: %v", err)
	}
	defer unlockA()

	unlockB, err := acquireDeliverLock(context.Background(), lockB, 0, 0, time.Time{}, nil, nil)
	if err != nil {
		t.Fatalf("acquire lockB while lockA held: %v", err)
	}
	unlockB()

	// Contending on lockA with a deadline must fail with context.DeadlineExceeded.
	clk := newFakeClock(time.Unix(1700000000, 0))
	if _, err := acquireDeliverLock(context.Background(), lockA, 0, 0, clk.Now().Add(60*time.Millisecond), clk.Now, clk.Sleep); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("contended lock with deadline: err = %v, want context.DeadlineExceeded", err)
	}

	// Contending on lockA with a cancelled context must fail with context.Canceled.
	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := acquireDeliverLock(cctx, lockA, 0, 0, time.Time{}, nil, sleepCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("contended lock with cancelled ctx: err = %v, want context.Canceled", err)
	}

	// Release lockA and verify re-acquisition succeeds.
	unlockA()
	unlockA2, err := acquireDeliverLock(context.Background(), lockA, 0, 0, time.Time{}, nil, nil)
	if err != nil {
		t.Fatalf("re-acquire lockA after unlock: %v", err)
	}
	unlockA2()
}

// TestDeliverVerified_AntigravityDelayWithoutSessionStartMarker verifies that
// an Antigravity agent running under its declared delay strategy with
// AntigravityReadyPanePattern and delivery.verify=hook (model-start) delivers
// web messages cleanly even when lifecycle.session_start_stall_detection is
// enabled and the CLI has not emitted SessionStart (no ready marker file).
func TestDeliverVerified_AntigravityDelayWithoutSessionStartMarker(t *testing.T) {
	const nonce = "88888888888888888888888888888888"

	dir := t.TempDir()
	initPath := filepath.Join(dir, "init-run")
	readyPath := filepath.Join(dir, "ready") // intentionally absent (no SessionStart)
	eventsPath := filepath.Join(dir, "events")
	lockPath := filepath.Join(dir, "deliver.lock")
	base := time.Unix(1700000000, 0)
	clk := newFakeClock(base)

	readySpec := state.DefaultReadySpec(state.ReadyStrategyDelay)
	readySpec.Settle = 8 * time.Second
	readySpec.PanePattern = config.AntigravityReadyPanePattern
	readySpec.PaneDiagnostics = []api.PaneDiagnostic{
		{
			Code:    config.AntigravityComposerExtraLinesCode,
			Pattern: config.AntigravityComposerExtraLinesPattern,
			Clear:   true,
		},
	}
	_ = os.WriteFile(initPath, []byte(state.FormatInitRunSpec(nonce, readySpec)), 0o644)

	deliverySpec := api.DeliverySpec{
		SubmitKeys:    []string{"Enter"},
		Verify:        state.DeliveryVerifyHook,
		VerifyEvents:  []string{state.DeliveryVerifyEventModelStart},
		VerifyTimeout: 5 * time.Second,
		Retries:       1,
	}

	env := map[string]string{
		state.HarnessReadyEnv:    state.FormatReadySpecEnv(readySpec),
		state.HarnessDeliveryEnv: state.FormatDeliverySpecEnv(deliverySpec),
		"SCION_HUB_EXPERIMENTS":  "hub.conduit," + experimentSessionStartStallDetection,
	}
	resolved, err := ResolveVerifiedSpec(ResolveSpecOptions{
		InitRunPath: initPath,
		Getenv:      func(k string) string { return env[k] },
	})
	if err != nil {
		t.Fatalf("ResolveVerifiedSpec: %v", err)
	}
	if resolved.ReadyStrategy != state.ReadyStrategyDelay {
		t.Fatalf("ResolveVerifiedSpec().ReadyStrategy = %q, want %q", resolved.ReadyStrategy, state.ReadyStrategyDelay)
	}
	if !resolved.StrictHookReadiness {
		t.Fatalf("ResolveVerifiedSpec().StrictHookReadiness = false, want true when experiment enabled")
	}

	// Splash screen until t=+9s, then interactive composer box renders.
	paneReadyAt := base.Add(9 * time.Second)
	runner := &fakeVerifiedRunner{
		hasSession: true,
		createdAt:  base.Unix(),
		paneFn: func() string {
			if clk.Now().Before(paneReadyAt) {
				return antigravitySplashPane
			}
			return antigravityResumeReadyPane
		},
		onPaste: func(_ int, _ string) {
			pe := state.PromptEvents{
				Nonce:    nonce,
				Seq:      1,
				AtMS:     clk.Now().UnixMilli(),
				Event:    state.DeliveryVerifyEventModelStart,
				EventSeq: map[string]int64{state.DeliveryVerifyEventModelStart: 1},
			}
			b, _ := json.Marshal(pe)
			_ = os.WriteFile(eventsPath, b, 0o644)
		},
	}

	res := DeliverVerified(context.Background(), resolved, "hello from web", VerifiedOptions{
		Runner:            runner,
		InitRunPath:       initPath,
		ReadyMarkerPath:   readyPath,
		PromptEventsPath:  eventsPath,
		LockPath:          lockPath,
		ReadyDeadline:     base.Add(15 * time.Second),
		ReadyPollInterval: 200 * time.Millisecond,
		IsBusy:            func() bool { return false },
		Now:               clk.Now,
		Sleep:             clk.Sleep,
	})
	if res.Outcome != OutcomeDelivered || !res.Verified || res.Attempts != 1 {
		t.Fatalf("got %+v, want delivered verified=true attempts=1", res)
	}
	if res.ReadyMS < 9000 {
		t.Fatalf("ReadyMS = %d, want >= 9000 (waited for settle + pane_pattern)", res.ReadyMS)
	}
}
