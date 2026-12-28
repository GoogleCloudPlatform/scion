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

package voiceproto

import (
	"context"
	"sync"
	"time"
)

// ProactiveCueCoalesceWindow is how long after a proactive arrival cue later
// arrivals are folded into that cue instead of chiming again.
const ProactiveCueCoalesceWindow = 5 * time.Second

// proactiveCueSeenCap bounds the per-state duplicate memory.
const proactiveCueSeenCap = 256

// proactiveArrivalCuePrefix keeps the cue ref inside the existing
// "arrival_cue_" prefix matched by IsCueRequest.
const proactiveArrivalCuePrefix = "arrival_cue_proactive_"

// ProactiveCueOutcome classifies one EmitProactiveArrivalCue attempt.
type ProactiveCueOutcome int

const (
	// ProactiveCueEmitted: a nonverbal cue stream was written.
	ProactiveCueEmitted ProactiveCueOutcome = iota
	// ProactiveCueDuplicate: this update already had its cue (retry/reconnect).
	ProactiveCueDuplicate
	// ProactiveCueCoalesced: covered by a cue emitted within the window.
	ProactiveCueCoalesced
	// ProactiveCueDeferred: the session is busy or another emission is in
	// flight; nothing was consumed, so the caller retries at a quiet point.
	ProactiveCueDeferred
	// ProactiveCueSkipped: the session cannot emit audio now (fail closed).
	ProactiveCueSkipped
	// ProactiveCueRejected: the revalidation callback or lease gate refused.
	ProactiveCueRejected
)

// ProactiveCueState is the per-session coalescing and duplicate memory for
// proactive arrival cues. The scheduler owns one per session. It never stores
// update text, only opaque ids, and is bounded.
type ProactiveCueState struct {
	mu       sync.Mutex
	emitting bool
	hasFirst bool
	firstAt  time.Time
	seen     map[string]struct{}
}

// NewProactiveCueState returns an empty ProactiveCueState.
func NewProactiveCueState() *ProactiveCueState {
	return &ProactiveCueState{seen: make(map[string]struct{})}
}

// begin classifies updateID before any emission. ok means the caller owns the
// in-flight emission and must call finish.
func (c *ProactiveCueState) begin(updateID string, now time.Time) (ProactiveCueOutcome, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, dup := c.seen[updateID]; dup {
		return ProactiveCueDuplicate, false
	}
	if c.emitting {
		return ProactiveCueDeferred, false
	}
	if c.hasFirst && now.Sub(c.firstAt) < ProactiveCueCoalesceWindow {
		c.remember(updateID)
		return ProactiveCueCoalesced, false
	}
	c.emitting = true
	return ProactiveCueEmitted, true
}

func (c *ProactiveCueState) finish(updateID string, emitted bool, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.emitting = false
	if !emitted {
		return
	}
	c.hasFirst = true
	c.firstAt = now
	c.remember(updateID)
}

func (c *ProactiveCueState) remember(updateID string) {
	if len(c.seen) >= proactiveCueSeenCap {
		c.seen = make(map[string]struct{})
	}
	c.seen[updateID] = struct{}{}
}

// proactiveCueClassifyLocked separates "cannot emit audio" (skipped) from
// "foreground is busy, retry at a quiet point" (deferred). ok means clear.
// Talking and active input are busy, not unavailable.
func (s *Session) proactiveCueClassifyLocked() (out ProactiveCueOutcome, ok bool) {
	if !s.connected || !s.reconciled || !s.userPresent || s.inBackground || !s.visible || !s.audioReady {
		return ProactiveCueSkipped, false
	}
	if s.isForegroundBusyLocked() {
		return ProactiveCueDeferred, false
	}
	return ProactiveCueEmitted, true
}

// EmitProactiveArrivalCue plays one short nonverbal chime for a newly eligible
// proactive arrival. The cue is rendered locally (GenerateWaitingCuePCM) and
// never reaches the provider, TTS budget, speech credit or heard markers.
//
// revalidate is the hub-owned fail-closed check (current source authorization,
// standing, preferences, device permission, mute, quiet hours, single lease
// owner). It runs without the session lock; a nil callback or any error
// refuses the cue. State is re-checked afterwards, so a change while the
// check ran also refuses it. The registered playback gate is honored too.
//
// state coalesces arrivals within ProactiveCueCoalesceWindow of the first
// cue and suppresses duplicates by updateID. A deferred cue consumes nothing:
// the caller retries at the next quiet point.
func (s *Session) EmitProactiveArrivalCue(
	ctx context.Context,
	state *ProactiveCueState,
	updateID string,
	revalidate func(ctx context.Context) error,
) (ProactiveCueOutcome, error) {
	if state == nil || revalidate == nil || updateID == "" {
		return ProactiveCueSkipped, nil
	}

	s.mu.Lock()
	if out, ok := s.proactiveCueClassifyLocked(); !ok {
		s.mu.Unlock()
		return out, nil
	}
	startEpoch, startFence, gate, clock := s.epoch, s.outputFence, s.playbackGate, s.clock
	s.mu.Unlock()

	outcome, owner := state.begin(updateID, clock())
	if !owner {
		return outcome, nil
	}
	emitted := false
	defer func() { state.finish(updateID, emitted, clock()) }()

	if err := revalidate(ctx); err != nil {
		return ProactiveCueRejected, err
	}
	if gate != nil && !gate(ctx) {
		return ProactiveCueRejected, nil
	}
	if err := ctx.Err(); err != nil {
		return ProactiveCueSkipped, err
	}

	s.mu.Lock()
	if s.epoch != startEpoch || s.outputFence != startFence {
		s.mu.Unlock()
		return ProactiveCueSkipped, nil
	}
	if out, ok := s.proactiveCueClassifyLocked(); !ok {
		s.mu.Unlock()
		return out, nil
	}
	frames := [][]byte{GenerateWaitingCuePCM(s.audioFormat)}
	if err := s.emitCueFramesLocked(proactiveArrivalCuePrefix+updateID, frames); err != nil {
		s.mu.Unlock()
		return ProactiveCueSkipped, err
	}
	emitted = true
	notify := s.onOutboundReady
	s.mu.Unlock()
	if notify != nil {
		notify()
	}
	return ProactiveCueEmitted, nil
}
