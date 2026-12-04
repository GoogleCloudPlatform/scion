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
	"fmt"
	"path/filepath"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/agent/tmuxdeliver"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/conduit"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/control"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/hooks/handlers"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/liveness"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/log"
)

const (
	// bgWakeGrace is how long a tracked background process must remain gone
	// while the agent stays blocked with no new turn events before sciontool
	// delivers a wake nudge. One heartbeat interval lets the harness wake on
	// its own first.
	bgWakeGrace = hub.DefaultHeartbeatInterval

	// bgWakeBlockTurnSlack ignores hook turn events (such as the blocking
	// turn's own Stop hook) that land immediately after entering blocked.
	bgWakeBlockTurnSlack = 5 * time.Second

	// bgWakeDeliverTimeout bounds one in-container tmux wake delivery.
	bgWakeDeliverTimeout = 30 * time.Second

	// bgWakeDefaultMessage is the short prompt pasted into the harness tmux
	// session when a tracked background process exits while blocked and no
	// follow-up turn activity arrives.
	bgWakeDefaultMessage = "[scion] Background process exited while blocked; check background job output and continue."
)

// bgWakeConfig configures a bgWakeWatcher. All clocks, readers, and delivery
// side effects are injected for deterministic unit testing.
type bgWakeConfig struct {
	Now             func() time.Time
	Grace           time.Duration
	BlockTurnSlack  time.Duration
	DeliverTimeout  time.Duration
	WakeMessage     string
	LastTurnEventAt func() (time.Time, bool)
	// Deliver delivers text into the harness tmux session for the given
	// blocked episode (identified by episodeSince).
	Deliver func(ctx context.Context, episodeSince time.Time, text string) error
}

// bgWakeWatcher watches heartbeat liveness samples and delivers a one-shot
// wake nudge when a tracked background process (KindProcess or KindBackground)
// exits while the agent remains blocked with no follow-up turn activity
// (ptone/scion#10929).
//
// It never arms for agents blocked on external waits (child agents, schedules,
// webhooks) where no container background process is observed.
type bgWakeWatcher struct {
	mu              sync.Mutex
	now             func() time.Time
	grace           time.Duration
	blockTurnSlack  time.Duration
	deliverTimeout  time.Duration
	wakeMessage     string
	lastTurnEventAt func() (time.Time, bool)
	deliver         func(ctx context.Context, episodeSince time.Time, text string) error

	armed        bool
	blockedSince time.Time
	lastWorkAt   time.Time
	lastDetail   string
	exitedAt     time.Time
	nudging      bool
	nudged       bool
}

func newBGWakeWatcher(cfg bgWakeConfig) *bgWakeWatcher {
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	grace := cfg.Grace
	if grace <= 0 {
		grace = bgWakeGrace
	}
	slack := cfg.BlockTurnSlack
	if slack <= 0 {
		slack = bgWakeBlockTurnSlack
	}
	timeout := cfg.DeliverTimeout
	if timeout <= 0 {
		timeout = bgWakeDeliverTimeout
	}
	msg := cfg.WakeMessage
	if msg == "" {
		msg = bgWakeDefaultMessage
	}
	return &bgWakeWatcher{
		now:             now,
		grace:           grace,
		blockTurnSlack:  slack,
		deliverTimeout:  timeout,
		wakeMessage:     msg,
		lastTurnEventAt: cfg.LastTurnEventAt,
		deliver:         cfg.Deliver,
	}
}

// isTrackedBackgroundWork reports whether work represents a container
// background process (Tier 2 CPU work or Tier 3 post-startup background
// process) rather than an active tool call, attached terminal, or Conduit exec.
func isTrackedBackgroundWork(work *liveness.LiveWork) bool {
	if work == nil {
		return false
	}
	return work.Kind == liveness.KindProcess || work.Kind == liveness.KindBackground
}

// wrap wraps a heartbeat liveness provider so every sample also feeds the
// wake watcher without adding extra /proc walks.
func (w *bgWakeWatcher) wrap(
	ctx context.Context,
	sample func() *liveness.LiveWork,
	activity func() (state.Activity, time.Time),
) func() *liveness.LiveWork {
	return func() *liveness.LiveWork {
		work := sample()
		act, since := activity()
		w.Observe(ctx, act, since, work)
		return work
	}
}

// Observe advances the wake watcher state machine for one liveness sample.
func (w *bgWakeWatcher) Observe(ctx context.Context, act state.Activity, actSince time.Time, work *liveness.LiveWork) {
	w.mu.Lock()

	if act != state.ActivityBlocked || actSince.IsZero() {
		w.resetLocked()
		w.mu.Unlock()
		return
	}

	if w.armed && !w.blockedSince.Equal(actSince) {
		w.resetLocked()
	}

	now := w.now()

	if isTrackedBackgroundWork(work) {
		w.armed = true
		w.blockedSince = actSince
		w.lastWorkAt = now
		w.lastDetail = work.Detail
		w.exitedAt = time.Time{}
		w.nudged = false
		w.mu.Unlock()
		return
	}

	if !w.armed || w.nudged || w.nudging {
		w.mu.Unlock()
		return
	}

	// Non-nil work of another kind (e.g. KindExec or KindAttached) is evaluated
	// ahead of KindBackground by liveness.Sampler and can mask a still-running
	// background process; do not treat it as process exit.
	if work != nil {
		w.mu.Unlock()
		return
	}

	// If the harness already emitted a turn event after the background work was
	// last seen (and past the initial blocking turn's Stop hook), it woke up on
	// its own.
	if w.lastTurnEventAt != nil {
		if turnAt, ok := w.lastTurnEventAt(); ok &&
			turnAt.After(w.lastWorkAt) &&
			turnAt.After(w.blockedSince.Add(w.blockTurnSlack)) {
			w.resetLocked()
			w.mu.Unlock()
			return
		}
	}

	if w.exitedAt.IsZero() {
		w.exitedAt = now
		w.mu.Unlock()
		return
	}

	if now.Sub(w.exitedAt) < w.grace {
		w.mu.Unlock()
		return
	}

	if w.deliver == nil || ctx.Err() != nil {
		w.mu.Unlock()
		return
	}

	w.nudging = true
	episodeSince := w.blockedSince
	detail := w.lastDetail
	deliverFn := w.deliver
	msg := w.wakeMessage
	timeout := w.deliverTimeout
	w.mu.Unlock()

	go func() {
		deliverCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()

		err := deliverFn(deliverCtx, episodeSince, msg)
		if err != nil {
			log.Warn("Background-exit wake nudge failed (last work %q): %v", detail, err)
		} else {
			log.Info("Delivered background-exit wake nudge after %q exited while blocked", detail)
		}

		w.mu.Lock()
		w.nudging = false
		if w.armed && w.blockedSince.Equal(episodeSince) {
			w.nudged = true
		}
		w.mu.Unlock()
	}()
}

func (w *bgWakeWatcher) resetLocked() {
	w.armed = false
	w.blockedSince = time.Time{}
	w.lastWorkAt = time.Time{}
	w.lastDetail = ""
	w.exitedAt = time.Time{}
	w.nudged = false
}

type bgWakeInitDeps struct {
	Getenv         func(string) string
	LookPath       func(string) (string, error)
	ChildArgs      []string
	PTYUser        conduit.PTYUser
	AgentHome      string
	StatusHandler  *handlers.StatusHandler
	TurnEventsPath string
}

// newBGWakeWatcherForInit builds the background-exit wake watcher when enabled
// by the harness hint (or SCION_WAKE_ON_BG_EXIT override) and tmux delivery is
// available, or returns nil otherwise.
func newBGWakeWatcherForInit(deps bgWakeInitDeps) *bgWakeWatcher {
	if deps.Getenv == nil || !state.WakeOnBackgroundExitEnabled(deps.Getenv) {
		return nil
	}
	if state.HarnessDeliveryDisabled(deps.Getenv) || !childRunsScionTmux(deps.ChildArgs) {
		return nil
	}
	if deps.LookPath == nil {
		return nil
	}
	if _, err := deps.LookPath("tmux"); err != nil {
		return nil
	}

	runner := control.NewLocalRunner(
		deps.PTYUser.UID,
		deps.PTYUser.GID,
		deps.PTYUser.Username,
		deps.PTYUser.RequirePrivilegeDrop,
	)
	var agentInfoPath string
	if deps.AgentHome != "" {
		agentInfoPath = filepath.Join(deps.AgentHome, "agent-info.json")
	}

	return newBGWakeWatcher(bgWakeConfig{
		LastTurnEventAt: func() (time.Time, bool) {
			return handlers.ReadLastTurnEventAt(deps.TurnEventsPath)
		},
		Deliver: func(ctx context.Context, episodeSince time.Time, text string) error {
			// Re-check activity right before pasting so we never nudge an agent
			// that just transitioned out of this blocked episode.
			if deps.StatusHandler != nil {
				act, since := deps.StatusHandler.CurrentActivitySince()
				if act != state.ActivityBlocked || !since.Equal(episodeSince) {
					return nil
				}
			}
			spec, err := resolveDeliverVerifiedSpec(deps.Getenv, "", nil)
			if err != nil {
				return fmt.Errorf("resolve delivery spec: %w", err)
			}
			if spec.Disabled {
				return nil
			}
			res := tmuxdeliver.DeliverVerified(ctx, spec, text, tmuxdeliver.VerifiedOptions{
				Runner:            runner,
				SkipReadyWait:     true,
				FileOwnerUID:      deps.PTYUser.UID,
				FileOwnerGID:      deps.PTYUser.GID,
				InitRunPath:       initRunFilePath,
				ReadyMarkerPath:   harnessReadyFilePath,
				ReadyTimedOutPath: readyTimedOutFilePath,
				PromptEventsPath:  promptEventsFilePath,
				LockPath:          state.HarnessDeliverLockFile,
				AgentInfoPath:     agentInfoPath,
			})
			if res.Outcome == tmuxdeliver.OutcomeDelivered {
				return nil
			}
			if res.Err != nil {
				return fmt.Errorf("outcome=%s stage=%s: %w", res.Outcome, res.Stage, res.Err)
			}
			return fmt.Errorf("outcome=%s stage=%s", res.Outcome, res.Stage)
		},
	})
}
