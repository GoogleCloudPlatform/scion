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

package trigger

import (
	"sync"
	"time"
)

const (
	// DefaultNoMatchSummaryLimitPerWindow bounds full no-match summaries per
	// (project, source_kind, source_id) per window before degrading to sampled.
	DefaultNoMatchSummaryLimitPerWindow = 60
	// DefaultNoMatchSummaryWindow is the fixed window for per-source no-match
	// summary rate limiting (ptone/scion#9780 §3.3).
	DefaultNoMatchSummaryWindow = 10 * time.Minute
	// DefaultNoMatchLimiterMaxEntries bounds the in-memory limiter map size.
	// When full after sweeping expired windows, Allow fails closed (returns
	// false so the event degrades cleanly to sampled:true).
	DefaultNoMatchLimiterMaxEntries = 4096
)

type noMatchRateEntry struct {
	windowStart time.Time
	count       int
}

// noMatchLimiter is an in-process bounded fixed-window rate limiter keyed by
// projectID\x00sourceKind\x00sourceID with expired-window sweep and fail-closed
// behavior at capacity (modeled on ptone/scion#10295).
type noMatchLimiter struct {
	mu         sync.Mutex
	limit      int
	window     time.Duration
	maxEntries int
	entries    map[string]noMatchRateEntry
}

func newNoMatchLimiter(limit int, window time.Duration, maxEntries int) *noMatchLimiter {
	if limit <= 0 {
		limit = DefaultNoMatchSummaryLimitPerWindow
	}
	if window <= 0 {
		window = DefaultNoMatchSummaryWindow
	}
	if maxEntries <= 0 {
		maxEntries = DefaultNoMatchLimiterMaxEntries
	}
	return &noMatchLimiter{
		limit:      limit,
		window:     window,
		maxEntries: maxEntries,
		entries:    make(map[string]noMatchRateEntry),
	}
}

func noMatchLimiterKey(projectID, sourceKind, sourceID string) string {
	return projectID + "\x00" + sourceKind + "\x00" + sourceID
}

// Allow reports whether a full no-match summary may be written for the source
// at now. Returns false (degrade to sampled:true) when the per-source window
// limit is reached or when the bounded map is full of active windows.
func (l *noMatchLimiter) Allow(projectID, sourceKind, sourceID string, now time.Time) bool {
	if l == nil {
		return false
	}
	key := noMatchLimiterKey(projectID, sourceKind, sourceID)

	l.mu.Lock()
	defer l.mu.Unlock()

	if l.entries == nil {
		l.entries = make(map[string]noMatchRateEntry)
	}

	entry, exists := l.entries[key]
	active := exists && now.Sub(entry.windowStart) < l.window
	if active && entry.count >= l.limit {
		return false
	}

	if !exists && len(l.entries) >= l.maxEntries {
		for k, e := range l.entries {
			if now.Sub(e.windowStart) >= l.window {
				delete(l.entries, k)
			}
		}
		if len(l.entries) >= l.maxEntries {
			return false
		}
	}

	if active {
		entry.count++
		l.entries[key] = entry
		return true
	}
	l.entries[key] = noMatchRateEntry{
		windowStart: now,
		count:       1,
	}
	return true
}
