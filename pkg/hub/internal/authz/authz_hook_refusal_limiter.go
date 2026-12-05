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

package authz

import (
	"sync"
	"time"
)

// HookRefusalLimiterMaxEntries bounds the limiter's memory; past it, entries
// older than the interval are pruned. The prune scans the whole map, so it
// runs at most once per interval (an entry cannot expire sooner). A scan
// keeps the entries recorded within the interval before it, and the next
// scan is an interval later, so at worst the map holds the hooks first
// refused within about two intervals.
const HookRefusalLimiterMaxEntries = 1024

// HookRefusalLimiter rate limits refusal audit records per hook. It is safe
// for concurrent use.
type HookRefusalLimiter struct {
	interval time.Duration
	now      func() time.Time

	mu      sync.Mutex
	entries map[string]*hookRefusalEntry
	// lastPrune is when the last prune scan ran (zero: never).
	lastPrune time.Time
}

type hookRefusalEntry struct {
	cause      string
	recorded   time.Time
	suppressed int
}

func NewHookRefusalLimiter(interval time.Duration, now func() time.Time) *HookRefusalLimiter {
	if now == nil {
		now = time.Now
	}
	return &HookRefusalLimiter{interval: interval, now: now, entries: make(map[string]*hookRefusalEntry)}
}

// Len returns the number of entries currently tracked by l.
func (l *HookRefusalLimiter) Len() int {
	if l == nil {
		return 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.entries)
}

// Has reports whether hookID is currently tracked by l.
func (l *HookRefusalLimiter) Has(hookID string) bool {
	if l == nil {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	_, ok := l.entries[hookID]
	return ok
}

// Admit reports whether a refusal of hookID with cause should be recorded
// now, and how many refusals of that hook were suppressed since the last
// record (meaningful only when record is true).
func (l *HookRefusalLimiter) Admit(hookID, cause string) (record bool, suppressed int) {
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	e, ok := l.entries[hookID]
	if ok && e.cause == cause && now.Sub(e.recorded) < l.interval {
		e.suppressed++
		return false, 0
	}
	if ok {
		suppressed = e.suppressed
	}
	if !ok && len(l.entries) >= HookRefusalLimiterMaxEntries && now.Sub(l.lastPrune) >= l.interval {
		l.lastPrune = now
		for id, old := range l.entries {
			if now.Sub(old.recorded) >= l.interval {
				delete(l.entries, id)
			}
		}
	}
	l.entries[hookID] = &hookRefusalEntry{cause: cause, recorded: now}
	return true, suppressed
}
