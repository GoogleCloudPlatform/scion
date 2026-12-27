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
	"testing"
	"time"
)

func TestTypingThrottler_WindowAndIsolation(t *testing.T) {
	current := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	tt := NewTypingThrottlerWithClock(4*time.Second, func() time.Time { return current })

	if !tt.RecordTyping("conv1", "user1") {
		t.Fatal("expected first typing event to be allowed")
	}
	if tt.RecordTyping("conv1", "user1") {
		t.Fatal("expected immediate repeat typing event to be throttled")
	}
	// Different conversation or different user is independent.
	if !tt.RecordTyping("conv2", "user1") {
		t.Fatal("expected different conversation to be allowed")
	}
	if !tt.RecordTyping("conv1", "user2") {
		t.Fatal("expected different user to be allowed")
	}

	// Still within window at +3s.
	current = current.Add(3 * time.Second)
	if tt.RecordTyping("conv1", "user1") {
		t.Fatal("expected typing event at 3s to remain throttled")
	}

	// Allowed once 4s have elapsed.
	current = current.Add(1 * time.Second)
	if !tt.RecordTyping("conv1", "user1") {
		t.Fatal("expected typing event at 4s to be allowed")
	}
}

func TestTypingThrottler_EvictStale(t *testing.T) {
	current := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	tt := NewTypingThrottlerWithClock(4*time.Second, func() time.Time { return current })

	tt.RecordTyping("conv1", "user1")
	current = current.Add(5 * time.Second)
	tt.RecordTyping("conv2", "user2")

	// Advance past 2x window for conv1 (9s old) while conv2 is only 4s old.
	current = current.Add(4 * time.Second)
	tt.EvictStale()

	tt.mu.Lock()
	_, conv1Exists := tt.entries["conv1"]
	_, conv2Exists := tt.entries["conv2"]
	tt.mu.Unlock()

	if conv1Exists {
		t.Fatal("expected stale conv1 entry to be evicted")
	}
	if !conv2Exists {
		t.Fatal("expected recent conv2 entry to be retained")
	}
}

func TestTypingThrottler_Concurrent(t *testing.T) {
	tt := NewTypingThrottler()
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			userID := "user" + string(rune('A'+idx%5))
			conv := "conv" + string(rune('1'+idx%3))
			tt.RecordTyping(conv, userID)
		}(i)
	}
	wg.Wait()
}
