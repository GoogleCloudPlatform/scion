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

	scionrt "github.com/GoogleCloudPlatform/scion/pkg/runtime"
)

// templateGCDiscoveryPoll caps how long the template GC sweeper sleeps before
// re-checking s.sweptRuntimes for newly registered auxiliary runtimes (for
// example a substrate profile resolved after startup). A variable so tests can
// shorten it.
var templateGCDiscoveryPoll = time.Minute

// templateGCCallTimeout bounds one CollectUnusedTemplates sweep per runtime, so
// a slow backend cannot stall other runtimes or block shutdown. A variable so
// tests can shorten it.
var templateGCCallTimeout = 2 * time.Minute

// templateGCSweeper periodically runs CollectUnusedTemplates on every
// registered runtime implementing runtime.TemplateGarbageCollector whose
// TemplateGCInterval() > 0.
//
// Each discovered collector is first scheduled one full interval after it is
// observed (never at t=0 on startup) so actively used templates have a grace
// window to be touched after a broker restart before TTL/LRU eviction runs.
type templateGCSweeper struct {
	runtimes      func() []scionrt.Runtime
	now           func() time.Time
	discoveryPoll time.Duration
	log           *slog.Logger

	mu      sync.Mutex
	nextDue map[string]time.Time
}

func newTemplateGCSweeper(runtimes func() []scionrt.Runtime, log *slog.Logger) *templateGCSweeper {
	if log == nil {
		log = slog.Default()
	}
	return &templateGCSweeper{
		runtimes:      runtimes,
		now:           time.Now,
		discoveryPoll: templateGCDiscoveryPoll,
		log:           log,
		nextDue:       make(map[string]time.Time),
	}
}

func (sw *templateGCSweeper) run(ctx context.Context) {
	// Prime nextDue for runtimes already registered at startup without running
	// an immediate sweep at t=0.
	wait := sw.scheduleNextWait(sw.now().UTC())
	timer := time.NewTimer(wait)
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			sw.sweepDue(ctx)
			wait = sw.scheduleNextWait(sw.now().UTC())
			timer.Reset(wait)
		}
	}
}

type gcCollectorEntry struct {
	key      string
	rt       scionrt.Runtime
	gc       scionrt.TemplateGarbageCollector
	interval time.Duration
}

func (sw *templateGCSweeper) collectors() []gcCollectorEntry {
	if sw.runtimes == nil {
		return nil
	}
	var out []gcCollectorEntry
	seenKey := map[string]bool{}
	for _, rt := range sw.runtimes() {
		if rt == nil {
			continue
		}
		gc, ok := rt.(scionrt.TemplateGarbageCollector)
		if !ok {
			continue
		}
		// Deduplicate and key by stable target identity (auxiliaryRuntimeIdentity,
		// which includes api_endpoint for SubstrateRuntime) rather than pointer
		// identity. Multiple Substrate profiles targeting the same cluster share
		// one sweep schedule (so alternating profiles never reset nextDue or
		// double-sweep the same cluster), while distinct clusters sweep
		// independently. sweptRuntimes lists the default runtime first, so its
		// GC policy takes precedence over auxiliary profiles on the same cluster.
		key := auxiliaryRuntimeIdentity(rt)
		if seenKey[key] {
			continue
		}
		seenKey[key] = true
		interval := gc.TemplateGCInterval()
		if interval <= 0 {
			continue
		}
		out = append(out, gcCollectorEntry{
			key:      key,
			rt:       rt,
			gc:       gc,
			interval: interval,
		})
	}
	return out
}

// scheduleNextWait records initial due times for newly discovered collectors,
// prunes disappeared ones, and returns how long to sleep until the next due
// sweep (capped at discoveryPoll so auxiliary runtimes added later are picked
// up promptly).
func (sw *templateGCSweeper) scheduleNextWait(now time.Time) time.Duration {
	entries := sw.collectors()
	poll := sw.discoveryPoll
	if poll <= 0 {
		poll = templateGCDiscoveryPoll
	}

	sw.mu.Lock()
	defer sw.mu.Unlock()

	active := make(map[string]bool, len(entries))
	minWait := poll
	for _, e := range entries {
		active[e.key] = true
		due, ok := sw.nextDue[e.key]
		if !ok {
			due = now.Add(e.interval)
			sw.nextDue[e.key] = due
		}
		d := due.Sub(now)
		if d < 0 {
			d = 0
		}
		if d < minWait {
			minWait = d
		}
	}
	for k := range sw.nextDue {
		if !active[k] {
			delete(sw.nextDue, k)
		}
	}
	if minWait <= 0 {
		return time.Millisecond
	}
	return minWait
}

// sweepDue runs CollectUnusedTemplates for every collector whose due time has
// elapsed. Collectors run concurrently so a slow backend cannot stall others.
func (sw *templateGCSweeper) sweepDue(ctx context.Context) {
	now := sw.now().UTC()
	entries := sw.collectors()

	var due []gcCollectorEntry
	sw.mu.Lock()
	for _, e := range entries {
		t, ok := sw.nextDue[e.key]
		if !ok {
			// Newly discovered collector: schedule its first sweep one full
			// interval from now rather than sweeping immediately.
			sw.nextDue[e.key] = now.Add(e.interval)
			continue
		}
		if !now.Before(t) {
			due = append(due, e)
		}
	}
	sw.mu.Unlock()

	if len(due) == 0 {
		return
	}

	var wg sync.WaitGroup
	for _, e := range due {
		wg.Add(1)
		go func(e gcCollectorEntry) {
			defer wg.Done()
			sw.sweepCollector(ctx, e)
			sw.mu.Lock()
			sw.nextDue[e.key] = sw.now().UTC().Add(e.interval)
			sw.mu.Unlock()
		}(e)
	}
	wg.Wait()
}

func (sw *templateGCSweeper) sweepCollector(ctx context.Context, e gcCollectorEntry) {
	sweepCtx, cancel := context.WithTimeout(ctx, templateGCCallTimeout)
	res, err := e.gc.CollectUnusedTemplates(sweepCtx)
	cancel()
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		sw.log.Warn("template GC sweep failed; retrying on next interval",
			"runtime", e.rt.Name(),
			"scanned", res.Scanned,
			"deleted", res.Deleted,
			"failed", res.Failed,
			"error", err)
		return
	}
	if res.Deleted > 0 || res.Failed > 0 {
		sw.log.Info("template GC sweep completed",
			"runtime", e.rt.Name(),
			"scanned", res.Scanned,
			"deleted", res.Deleted,
			"skipped_referenced", res.SkippedReferenced,
			"skipped_active", res.SkippedActive,
			"skipped_fresh", res.SkippedFresh,
			"failed", res.Failed)
	}
}

// startTemplateGCSweep starts the background templateGCSweeper once per server.
// Cancelled by Shutdown alongside durationBackstopSweeper and controlPathSweeper.
func (s *Server) startTemplateGCSweep(ctx context.Context) {
	s.templateGCSweepOnce.Do(func() {
		sweepCtx, cancel := context.WithCancel(ctx)
		s.mu.Lock()
		s.templateGCSweepCancel = cancel
		s.mu.Unlock()
		sw := newTemplateGCSweeper(s.sweptRuntimes, s.agentLifecycleLog)
		go sw.run(sweepCtx)
	})
}
