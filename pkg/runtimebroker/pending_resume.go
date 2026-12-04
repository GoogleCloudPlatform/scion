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

package runtimebroker

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
)

// defaultPendingResumeTTL is the minimum TTL for a held-back wake-on-message
// resume instruction after Runtime.Run succeeds. Sized above the hub's
// wakeReadyTimeout (30s) plus message persistence and dispatch headroom.
const defaultPendingResumeTTL = 90 * time.Second

// pendingResumeTTLMargin is added to the harness readiness window when
// deriving the pending-resume TTL from a harness ReadySpec.
const pendingResumeTTLMargin = 60 * time.Second

// pendingResumeReadyHoldMargin is added to a Hub-supplied message_ready_hold
// TTL so the broker's standalone resume fallback does not race the Hub's
// final held-message redrive near the end of the ready-hold window
// (ptone/scion#10921).
const pendingResumeReadyHoldMargin = 30 * time.Second

// standaloneResumeDeliverTimeout bounds the background fallback delivery when
// a pending resume entry's TTL expires.
const standaloneResumeDeliverTimeout = 30 * time.Second

// pendingResumeTimer abstracts *time.Timer so tests can inject a fake clock.
type pendingResumeTimer interface {
	Stop() bool
}

func defaultPendingResumeAfterFunc(d time.Duration, f func()) pendingResumeTimer {
	return time.AfterFunc(d, f)
}

// pendingResumeTTLForReadySpec derives the post-Run pending-resume TTL from
// the harness ReadySpec: max(90s, ready.timeout + 60s) for hook-strategy
// harnesses, and max(90s, ready.settle + 60s) for delay/idle-strategy
// harnesses.
func pendingResumeTTLForReadySpec(spec api.ReadySpec) time.Duration {
	var base time.Duration
	switch spec.Strategy {
	case state.ReadyStrategyHook:
		base = spec.Timeout
	default:
		base = spec.Settle
	}
	ttl := base + pendingResumeTTLMargin
	if ttl < defaultPendingResumeTTL {
		return defaultPendingResumeTTL
	}
	return ttl
}

// pendingResumeTTLForWake derives the post-Run pending-resume TTL from the
// harness ReadySpec and an optional Hub-supplied message_ready_hold TTL:
// max(pendingResumeTTLForReadySpec(spec), readyHoldTTL + pendingResumeReadyHoldMargin).
// When readyHoldTTL <= 0 (unset or older Hub), it falls back to
// pendingResumeTTLForReadySpec(spec).
func pendingResumeTTLForWake(spec api.ReadySpec, readyHoldTTL time.Duration) time.Duration {
	ttl := pendingResumeTTLForReadySpec(spec)
	if readyHoldTTL > 0 {
		if holdTTL := readyHoldTTL + pendingResumeReadyHoldMargin; holdTTL > ttl {
			ttl = holdTTL
		}
	}
	return ttl
}

// pendingResume holds a deferred wake-on-message resume instruction for an
// agent that was started promptless with WakeForMessage=true.
type pendingResume struct {
	agentID    string
	projectID  string
	wake       string             // instruction to append after the waking message(s)
	standalone string             // instruction to deliver alone if no message arrives
	runID      string             // run the entry belongs to (opts.RunID)
	readySpec  api.ReadySpec      // harness readiness spec used to derive TTL at arm time
	armed      bool               // true once Runtime.Run succeeded and TTL timer was armed
	ttl        time.Duration      // armed TTL (used to re-schedule timer if restored after a failed send)
	seq        uint64             // monotonic generation to guard timer expiry
	timer      pendingResumeTimer // TTL fallback timer (nil while unarmed)
}

// inFlightPendingResume tracks an entry temporarily removed by take() while
// mgr.Message is executing, so a synchronous delivery error can restore it
// without racing against arm(), cancel/drop, or a newer start.
type inFlightPendingResume struct {
	seq       uint64
	runID     string
	readySpec api.ReadySpec
	armed     bool
	ttl       time.Duration
}

// pendingResumeRegistry tracks per-agent deferred wake-on-message resume
// instructions on the Runtime Broker Server. All methods are safe for
// concurrent use and nil-receiver safe.
type pendingResumeRegistry struct {
	mu        sync.Mutex
	nextSeq   uint64
	closed    bool
	entries   map[string]pendingResume
	inFlight  map[string]*inFlightPendingResume
	afterFunc func(time.Duration, func()) pendingResumeTimer // defaults to time.AfterFunc
}

func newPendingResumeRegistry() *pendingResumeRegistry {
	return &pendingResumeRegistry{
		entries:  make(map[string]pendingResume),
		inFlight: make(map[string]*inFlightPendingResume),
	}
}

func (r *pendingResumeRegistry) scheduleTimer(d time.Duration, f func()) pendingResumeTimer {
	if r.afterFunc != nil {
		return r.afterFunc(d, f)
	}
	return defaultPendingResumeAfterFunc(d, f)
}

func pendingResumeKey(agentID, projectID string) string {
	return agentID + "\x00" + projectID
}

// putUnarmed stores p under key with armed=false and no TTL timer, replacing
// any previous entry (and stopping its timer). sendMessage's take() can claim
// an unarmed entry while Runtime.Run is still in flight; arm() later starts
// the TTL timer if the entry has not already been taken or dropped.
func (r *pendingResumeRegistry) putUnarmed(key string, p pendingResume) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	if prev, ok := r.entries[key]; ok && prev.timer != nil {
		prev.timer.Stop()
	}
	delete(r.inFlight, key)
	r.nextSeq++
	p.seq = r.nextSeq
	p.armed = false
	p.ttl = 0
	p.timer = nil
	r.entries[key] = p
}

// arm starts the TTL timer for an existing unarmed entry matching key and
// runID (if non-empty), deriving the TTL from the entry's stored ReadySpec via
// ttlForSpec. If the entry is currently in flight in sendMessage, arm records
// the armed state and TTL so a synchronous delivery failure restores it armed.
// Returns true if the entry (or its in-flight claim) was armed.
func (r *pendingResumeRegistry) arm(key, runID string, ttlForSpec func(api.ReadySpec) time.Duration, onExpire func(pendingResume)) bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return false
	}
	cur, ok := r.entries[key]
	if !ok {
		if inf, inFlightOK := r.inFlight[key]; inFlightOK && !inf.armed && (runID == "" || inf.runID == runID) {
			inf.armed = true
			if ttlForSpec != nil {
				inf.ttl = ttlForSpec(inf.readySpec)
			}
			return true
		}
		return false
	}
	if cur.armed || (runID != "" && cur.runID != runID) {
		return false
	}
	var ttl time.Duration
	if ttlForSpec != nil {
		ttl = ttlForSpec(cur.readySpec)
	}
	cur.armed = true
	cur.ttl = ttl
	if ttl > 0 && onExpire != nil {
		seq := cur.seq
		entryRunID := cur.runID
		cur.timer = r.scheduleTimer(ttl, func() {
			r.mu.Lock()
			entry, ok := r.entries[key]
			if !ok || entry.seq != seq || entry.runID != entryRunID {
				r.mu.Unlock()
				return
			}
			delete(r.entries, key)
			r.mu.Unlock()
			onExpire(entry)
		})
	}
	r.entries[key] = cur
	return true
}

// put stores p under key as armed, replacing any previous entry (and stopping
// its timer). If ttl > 0 and onExpire != nil, a timer is armed to invoke
// onExpire if the entry is still present under the same generation and runID
// when ttl elapses.
func (r *pendingResumeRegistry) put(key string, p pendingResume, ttl time.Duration, onExpire func(pendingResume)) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	if prev, ok := r.entries[key]; ok && prev.timer != nil {
		prev.timer.Stop()
	}
	delete(r.inFlight, key)
	r.nextSeq++
	seq := r.nextSeq
	p.seq = seq
	p.armed = true
	p.ttl = ttl
	p.timer = nil
	if ttl > 0 && onExpire != nil {
		runID := p.runID
		p.timer = r.scheduleTimer(ttl, func() {
			r.mu.Lock()
			cur, ok := r.entries[key]
			if !ok || cur.seq != seq || cur.runID != runID {
				r.mu.Unlock()
				return
			}
			delete(r.entries, key)
			r.mu.Unlock()
			onExpire(cur)
		})
	}
	r.entries[key] = p
}

// take atomically removes and returns the pending entry for key, stopping its
// TTL timer. Exactly one of take and timer expiry can win for a given entry.
// Callers that may fail synchronously after take should call commit on success
// or restore on failure.
func (r *pendingResumeRegistry) take(key string) (pendingResume, bool) {
	if r == nil {
		return pendingResume{}, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	cur, ok := r.entries[key]
	if !ok {
		return pendingResume{}, false
	}
	if cur.timer != nil {
		cur.timer.Stop()
		cur.timer = nil
	}
	delete(r.entries, key)
	r.inFlight[key] = &inFlightPendingResume{
		seq:       cur.seq,
		runID:     cur.runID,
		readySpec: cur.readySpec,
		armed:     cur.armed,
		ttl:       cur.ttl,
	}
	return cur, true
}

// commit finalizes a successful delivery for an entry previously returned by
// take, clearing its in-flight tracking.
func (r *pendingResumeRegistry) commit(key string, seq uint64) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if inf, ok := r.inFlight[key]; ok && inf.seq == seq {
		delete(r.inFlight, key)
	}
}

// restore returns a taken entry to the registry after a synchronous delivery
// failure, provided the registry is open, no newer entry has replaced it, and
// its run has not been dropped/cancelled while in flight. If the entry was
// armed (either before take or while in flight), its TTL timer is re-scheduled.
func (r *pendingResumeRegistry) restore(key string, p pendingResume, onExpire func(pendingResume)) bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return false
	}
	inf, ok := r.inFlight[key]
	if !ok || inf.seq != p.seq || inf.runID != p.runID {
		return false
	}
	delete(r.inFlight, key)
	if _, exists := r.entries[key]; exists {
		return false
	}
	p.armed = inf.armed
	p.ttl = inf.ttl
	p.timer = nil
	if p.armed && p.ttl > 0 && onExpire != nil {
		seq := p.seq
		entryRunID := p.runID
		p.timer = r.scheduleTimer(p.ttl, func() {
			r.mu.Lock()
			entry, ok := r.entries[key]
			if !ok || entry.seq != seq || entry.runID != entryRunID {
				r.mu.Unlock()
				return
			}
			delete(r.entries, key)
			r.mu.Unlock()
			onExpire(entry)
		})
	}
	r.entries[key] = p
	return true
}

// drop removes any pending entry for key and stops its timer.
func (r *pendingResumeRegistry) drop(key string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.inFlight, key)
	if cur, ok := r.entries[key]; ok {
		if cur.timer != nil {
			cur.timer.Stop()
		}
		delete(r.entries, key)
	}
}

// dropIfRun removes the pending entry for key only when runID is empty or
// matches the entry's runID, stopping its timer.
func (r *pendingResumeRegistry) dropIfRun(key, runID string) {
	if r == nil {
		return
	}
	if runID == "" {
		r.drop(key)
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if inf, ok := r.inFlight[key]; ok && inf.runID == runID {
		delete(r.inFlight, key)
	}
	if cur, ok := r.entries[key]; ok && cur.runID == runID {
		if cur.timer != nil {
			cur.timer.Stop()
		}
		delete(r.entries, key)
	}
}

// close stops all pending timers and prevents new entries from being added.
func (r *pendingResumeRegistry) close() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	for key := range r.inFlight {
		delete(r.inFlight, key)
	}
	for key, cur := range r.entries {
		if cur.timer != nil {
			cur.timer.Stop()
		}
		delete(r.entries, key)
	}
}

// has reports whether key currently holds a pending entry. Used in tests.
func (r *pendingResumeRegistry) has(key string) bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.entries[key]
	return ok
}

// isArmed reports whether key currently holds an armed pending entry. Used in tests.
func (r *pendingResumeRegistry) isArmed(key string) bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	cur, ok := r.entries[key]
	return ok && cur.armed
}

func (s *Server) effectivePendingResumeTTL(spec api.ReadySpec, readyHoldTTL time.Duration) time.Duration {
	if s.pendingResumeTTL > 0 {
		return s.pendingResumeTTL
	}
	return pendingResumeTTLForWake(spec, readyHoldTTL)
}

// deliverStandaloneResume is the TTL fallback when a message-triggered wake
// started the agent promptless but no waking message arrived in time.
func (s *Server) deliverStandaloneResume(p pendingResume) {
	if p.standalone == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), standaloneResumeDeliverTimeout)
	defer cancel()
	mgr := s.resolveManagerForAgent(ctx, p.agentID, p.projectID)
	if mgr == nil {
		return
	}
	if err := mgr.Message(ctx, p.agentID, p.projectID, p.standalone, false); err != nil {
		slog.Debug("pending resume fallback delivery skipped or failed",
			"agent_id", p.agentID,
			"project_id", p.projectID,
			"run_id", p.runID,
			"error", err,
		)
	}
}
