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

package webchat

import (
	"sync"
	"time"
)

// DefaultTypingThrottle is the minimum interval between published typing
// events from the same user in the same conversation.
const DefaultTypingThrottle = 4 * time.Second

// TypingThrottler provides ephemeral in-memory server-side throttling for
// chat typing indicators. Typing events are intentionally kept out of the
// database and separate from Scion-wide user presence.
type TypingThrottler struct {
	mu        sync.Mutex
	entries   map[string]map[string]time.Time // conversationKey -> userID -> lastTyping
	window    time.Duration
	now       func() time.Time
	lastEvict time.Time
}

// NewTypingThrottler creates a TypingThrottler with DefaultTypingThrottle and
// the system clock.
func NewTypingThrottler() *TypingThrottler {
	return NewTypingThrottlerWithClock(DefaultTypingThrottle, time.Now)
}

// NewTypingThrottlerWithClock creates a TypingThrottler with an explicit
// throttle window and clock function.
func NewTypingThrottlerWithClock(window time.Duration, now func() time.Time) *TypingThrottler {
	if window <= 0 {
		window = DefaultTypingThrottle
	}
	if now == nil {
		now = time.Now
	}
	return &TypingThrottler{
		entries: make(map[string]map[string]time.Time),
		window:  window,
		now:     now,
	}
}

// RecordTyping checks whether enough time has elapsed since the previous
// typing event from userID in conversationKey. It returns true when the event
// should be published and false when it is throttled.
func (t *TypingThrottler) RecordTyping(conversationKey, userID string) bool {
	now := t.now()

	t.mu.Lock()
	defer t.mu.Unlock()

	if t.lastEvict.IsZero() {
		t.lastEvict = now
	} else if now.Sub(t.lastEvict) >= 2*t.window {
		t.evictStaleLocked(now)
		t.lastEvict = now
	}

	convMap, exists := t.entries[conversationKey]
	if !exists {
		convMap = make(map[string]time.Time)
		t.entries[conversationKey] = convMap
	}

	if last, ok := convMap[userID]; ok && now.Sub(last) < t.window {
		return false
	}

	convMap[userID] = now
	return true
}

// EvictStale removes entries older than 2x the throttle window.
func (t *TypingThrottler) EvictStale() {
	now := t.now()
	t.mu.Lock()
	defer t.mu.Unlock()
	t.evictStaleLocked(now)
	t.lastEvict = now
}

func (t *TypingThrottler) evictStaleLocked(now time.Time) {
	threshold := 2 * t.window
	for convKey, convMap := range t.entries {
		for uid, ts := range convMap {
			if now.Sub(ts) > threshold {
				delete(convMap, uid)
			}
		}
		if len(convMap) == 0 {
			delete(t.entries, convKey)
		}
	}
}
