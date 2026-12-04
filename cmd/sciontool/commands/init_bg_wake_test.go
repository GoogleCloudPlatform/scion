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
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/liveness"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type bgWakeTestHarness struct {
	mu      sync.Mutex
	now     time.Time
	turnAt  time.Time
	hasTurn bool
	nudges  []string
	nudgeCh chan string
	watcher *bgWakeWatcher
}

func newBGWakeTestHarness(t *testing.T) *bgWakeTestHarness {
	t.Helper()
	h := &bgWakeTestHarness{
		now:     time.Date(2026, 12, 4, 6, 0, 0, 0, time.UTC),
		nudgeCh: make(chan string, 8),
	}
	h.watcher = newBGWakeWatcher(bgWakeConfig{
		Now: func() time.Time {
			h.mu.Lock()
			defer h.mu.Unlock()
			return h.now
		},
		Grace:          30 * time.Second,
		BlockTurnSlack: 5 * time.Second,
		LastTurnEventAt: func() (time.Time, bool) {
			h.mu.Lock()
			defer h.mu.Unlock()
			return h.turnAt, h.hasTurn
		},
		Deliver: func(_ context.Context, _ time.Time, text string) error {
			h.mu.Lock()
			h.nudges = append(h.nudges, text)
			h.mu.Unlock()
			h.nudgeCh <- text
			return nil
		},
	})
	return h
}

func (h *bgWakeTestHarness) advance(d time.Duration) {
	h.mu.Lock()
	h.now = h.now.Add(d)
	h.mu.Unlock()
}

func (h *bgWakeTestHarness) setTurnEvent(at time.Time) {
	h.mu.Lock()
	h.turnAt = at
	h.hasTurn = true
	h.mu.Unlock()
}

func (h *bgWakeTestHarness) waitNudge(t *testing.T) string {
	t.Helper()
	select {
	case msg := <-h.nudgeCh:
		return msg
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for background-exit wake nudge")
		return ""
	}
}

func (h *bgWakeTestHarness) assertNoNudge(t *testing.T) {
	t.Helper()
	select {
	case msg := <-h.nudgeCh:
		t.Fatalf("unexpected wake nudge delivered: %q", msg)
	case <-time.After(30 * time.Millisecond):
	}
}

func TestBGWakeWatcher_NeverNudgesWithoutBackgroundProcess(t *testing.T) {
	h := newBGWakeTestHarness(t)
	blockedSince := h.now

	for range 5 {
		h.watcher.Observe(context.Background(), state.ActivityBlocked, blockedSince, nil)
		h.advance(30 * time.Second)
	}
	h.assertNoNudge(t)
}

func TestBGWakeWatcher_NudgesOnceAfterProcessExitAndGrace(t *testing.T) {
	for _, kind := range []liveness.Kind{liveness.KindProcess, liveness.KindBackground} {
		t.Run(string(kind), func(t *testing.T) {
			h := newBGWakeTestHarness(t)
			blockedSince := h.now

			// Blocking turn's Stop hook lands 1s after entering blocked.
			h.setTurnEvent(blockedSince.Add(1 * time.Second))

			// Sample 1: background process running while blocked -> armed.
			h.advance(10 * time.Second)
			h.watcher.Observe(context.Background(), state.ActivityBlocked, blockedSince, &liveness.LiveWork{
				Kind:   kind,
				Detail: "go (pid 42)",
			})
			h.assertNoNudge(t)

			// Sample 2: process exited -> starts grace timer, no nudge yet.
			h.advance(30 * time.Second)
			h.watcher.Observe(context.Background(), state.ActivityBlocked, blockedSince, nil)
			h.assertNoNudge(t)

			// Sample 3: 15s into grace -> still no nudge.
			h.advance(15 * time.Second)
			h.watcher.Observe(context.Background(), state.ActivityBlocked, blockedSince, nil)
			h.assertNoNudge(t)

			// Sample 4: 30s elapsed since exit -> delivers wake nudge.
			h.advance(15 * time.Second)
			h.watcher.Observe(context.Background(), state.ActivityBlocked, blockedSince, nil)
			msg := h.waitNudge(t)
			assert.Equal(t, bgWakeDefaultMessage, msg)

			// Wait for nudging flag to settle, then verify no duplicate nudge.
			require.Eventually(t, func() bool {
				h.watcher.mu.Lock()
				defer h.watcher.mu.Unlock()
				return !h.watcher.nudging && h.watcher.nudged
			}, time.Second, 5*time.Millisecond)

			h.advance(60 * time.Second)
			h.watcher.Observe(context.Background(), state.ActivityBlocked, blockedSince, nil)
			h.assertNoNudge(t)
		})
	}
}

func TestBGWakeWatcher_DisarmsWhenHarnessWakesOnItsOwn(t *testing.T) {
	h := newBGWakeTestHarness(t)
	blockedSince := h.now

	// Armed while job is running.
	h.advance(10 * time.Second)
	h.watcher.Observe(context.Background(), state.ActivityBlocked, blockedSince, &liveness.LiveWork{
		Kind:   liveness.KindProcess,
		Detail: "go (pid 42)",
	})

	// Job exits and harness emits a new turn event (e.g. PreToolUse/Stop).
	h.advance(20 * time.Second)
	h.setTurnEvent(h.now)

	// Next samples see nil work, but turn event landed after lastWorkAt -> disarm.
	h.advance(10 * time.Second)
	h.watcher.Observe(context.Background(), state.ActivityBlocked, blockedSince, nil)
	h.advance(60 * time.Second)
	h.watcher.Observe(context.Background(), state.ActivityBlocked, blockedSince, nil)
	h.assertNoNudge(t)
}

func TestBGWakeWatcher_IgnoresMaskedExecAndAttachedSamples(t *testing.T) {
	h := newBGWakeTestHarness(t)
	blockedSince := h.now

	h.advance(10 * time.Second)
	h.watcher.Observe(context.Background(), state.ActivityBlocked, blockedSince, &liveness.LiveWork{
		Kind:   liveness.KindBackground,
		Detail: "make (pid 99, background)",
	})

	// KindExec / KindAttached can mask KindBackground in liveness.Sampler.
	h.advance(30 * time.Second)
	h.watcher.Observe(context.Background(), state.ActivityBlocked, blockedSince, &liveness.LiveWork{
		Kind:   liveness.KindExec,
		Detail: "conduit exec",
	})
	h.advance(60 * time.Second)
	h.watcher.Observe(context.Background(), state.ActivityBlocked, blockedSince, &liveness.LiveWork{
		Kind:   liveness.KindAttached,
		Detail: "terminal attached",
	})
	h.assertNoNudge(t)
}

func TestBGWakeWatcher_ResetsWhenActivityLeavesBlocked(t *testing.T) {
	h := newBGWakeTestHarness(t)
	blockedSince := h.now

	h.advance(10 * time.Second)
	h.watcher.Observe(context.Background(), state.ActivityBlocked, blockedSince, &liveness.LiveWork{
		Kind:   liveness.KindProcess,
		Detail: "go (pid 42)",
	})

	// Process exits, enters grace.
	h.advance(30 * time.Second)
	h.watcher.Observe(context.Background(), state.ActivityBlocked, blockedSince, nil)

	// Agent transitions to thinking (e.g., via scion message), then later blocks again.
	h.advance(10 * time.Second)
	h.watcher.Observe(context.Background(), state.ActivityThinking, h.now, nil)

	newBlockedSince := h.now.Add(5 * time.Second)
	h.advance(30 * time.Second)
	h.watcher.Observe(context.Background(), state.ActivityBlocked, newBlockedSince, nil)
	h.advance(60 * time.Second)
	h.watcher.Observe(context.Background(), state.ActivityBlocked, newBlockedSince, nil)
	h.assertNoNudge(t)
}

func TestBGWakeWatcher_RearmsIfBackgroundWorkResumes(t *testing.T) {
	h := newBGWakeTestHarness(t)
	blockedSince := h.now

	// First background job runs and exits -> nudges.
	h.advance(10 * time.Second)
	h.watcher.Observe(context.Background(), state.ActivityBlocked, blockedSince, &liveness.LiveWork{
		Kind:   liveness.KindProcess,
		Detail: "job1 (pid 10)",
	})
	h.advance(30 * time.Second)
	h.watcher.Observe(context.Background(), state.ActivityBlocked, blockedSince, nil)
	h.advance(30 * time.Second)
	h.watcher.Observe(context.Background(), state.ActivityBlocked, blockedSince, nil)
	h.waitNudge(t)

	require.Eventually(t, func() bool {
		h.watcher.mu.Lock()
		defer h.watcher.mu.Unlock()
		return !h.watcher.nudging && h.watcher.nudged
	}, time.Second, 5*time.Millisecond)

	// Second background job appears in the same blocked episode, then exits -> nudges again.
	h.advance(30 * time.Second)
	h.watcher.Observe(context.Background(), state.ActivityBlocked, blockedSince, &liveness.LiveWork{
		Kind:   liveness.KindBackground,
		Detail: "job2 (pid 20)",
	})
	h.advance(30 * time.Second)
	h.watcher.Observe(context.Background(), state.ActivityBlocked, blockedSince, nil)
	h.advance(30 * time.Second)
	h.watcher.Observe(context.Background(), state.ActivityBlocked, blockedSince, nil)
	h.waitNudge(t)
}

func TestNewBGWakeWatcherForInit_Gating(t *testing.T) {
	tmuxArgs := []string{"tmux", "new-session", "-d", "-s", "scion", "claude"}
	okLookPath := func(string) (string, error) { return "/usr/bin/tmux", nil }
	missingLookPath := func(string) (string, error) { return "", errors.New("not found") }
	envMap := func(m map[string]string) func(string) string {
		return func(k string) string { return m[k] }
	}

	assert.Nil(t, newBGWakeWatcherForInit(bgWakeInitDeps{
		Getenv:    envMap(nil),
		LookPath:  okLookPath,
		ChildArgs: tmuxArgs,
	}), "disabled when hint and override are unset")

	assert.NotNil(t, newBGWakeWatcherForInit(bgWakeInitDeps{
		Getenv:    envMap(map[string]string{state.WakeOnBackgroundExitHintEnv: "true"}),
		LookPath:  okLookPath,
		ChildArgs: tmuxArgs,
	}), "enabled by harness hint")

	assert.Nil(t, newBGWakeWatcherForInit(bgWakeInitDeps{
		Getenv: envMap(map[string]string{
			state.WakeOnBackgroundExitHintEnv: "true",
			state.WakeOnBackgroundExitEnv:     "false",
		}),
		LookPath:  okLookPath,
		ChildArgs: tmuxArgs,
	}), "explicit override false disables hint")

	assert.Nil(t, newBGWakeWatcherForInit(bgWakeInitDeps{
		Getenv: envMap(map[string]string{
			state.WakeOnBackgroundExitHintEnv: "true",
			state.HarnessDeliveryDisabledEnv:  "1",
		}),
		LookPath:  okLookPath,
		ChildArgs: tmuxArgs,
	}), "disabled when delivery is disabled")

	assert.Nil(t, newBGWakeWatcherForInit(bgWakeInitDeps{
		Getenv:    envMap(map[string]string{state.WakeOnBackgroundExitHintEnv: "true"}),
		LookPath:  okLookPath,
		ChildArgs: []string{"bash"},
	}), "disabled when child does not run scion tmux")

	assert.Nil(t, newBGWakeWatcherForInit(bgWakeInitDeps{
		Getenv:    envMap(map[string]string{state.WakeOnBackgroundExitHintEnv: "true"}),
		LookPath:  missingLookPath,
		ChildArgs: tmuxArgs,
	}), "disabled when tmux is missing")
}
