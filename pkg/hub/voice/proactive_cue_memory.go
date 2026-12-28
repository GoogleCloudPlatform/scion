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

package voice

import (
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

const (
	// proactiveCueMemoryIDCap bounds the cued update identities kept per owner.
	proactiveCueMemoryIDCap = 256
	// proactiveCueMemoryOwnerCap bounds how many owners a registry remembers.
	proactiveCueMemoryOwnerCap = 512
)

// ProactiveCueMemory is the owner-scoped record of which proactive arrivals
// already earned a nonverbal arrival cue, plus the 5s coalescing window. It
// outlives a single connection's ProactiveScheduler so a reconnect does not
// replay a cue for the same pending arrival. It holds opaque update ids only,
// never text, and is bounded.
//
// Linked reply cues (arrival_cue_<messageID> from DeliverDelayedReply) are not
// tracked here. A message is routed either as a proactive update or as a
// delegate pending reply, never both (the delivery switch in
// handleAgentMessage has separate deliveryProactiveUpdate and
// deliveryDelegateDirect cases, and only the latter calls DeliverReply), so the
// two cue paths cannot refer to the same arrival.
type ProactiveCueMemory struct {
	state *voiceproto.ProactiveCueState

	mu       sync.Mutex
	ids      map[string]struct{}
	order    []string
	lastUsed time.Time
}

// NewProactiveCueMemory returns empty cue memory.
func NewProactiveCueMemory() *ProactiveCueMemory {
	return &ProactiveCueMemory{
		state: voiceproto.NewProactiveCueState(),
		ids:   make(map[string]struct{}),
	}
}

// unseen returns the ids that have not been cued yet, in order.
func (m *ProactiveCueMemory) unseen(ids []string) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for _, id := range ids {
		if _, done := m.ids[id]; !done {
			out = append(out, id)
		}
	}
	return out
}

// remember records ids as cued, evicting the oldest beyond the cap.
func (m *ProactiveCueMemory) remember(ids []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, id := range ids {
		if _, done := m.ids[id]; done {
			continue
		}
		m.ids[id] = struct{}{}
		m.order = append(m.order, id)
	}
	for len(m.order) > proactiveCueMemoryIDCap {
		delete(m.ids, m.order[0])
		m.order = m.order[1:]
	}
}

// ProactiveCueMemoryRegistry hands out one ProactiveCueMemory per owner. The
// zero value is ready to use. When more than proactiveCueMemoryOwnerCap owners
// are tracked the least recently used one is dropped.
type ProactiveCueMemoryRegistry struct {
	mu     sync.Mutex
	owners map[string]*ProactiveCueMemory
}

// ForOwner returns the memory for ownerID, creating it on first use.
func (r *ProactiveCueMemoryRegistry) ForOwner(ownerID string, now time.Time) *ProactiveCueMemory {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.owners == nil {
		r.owners = make(map[string]*ProactiveCueMemory)
	}
	if m, ok := r.owners[ownerID]; ok {
		m.mu.Lock()
		m.lastUsed = now
		m.mu.Unlock()
		return m
	}
	if len(r.owners) >= proactiveCueMemoryOwnerCap {
		var oldestID string
		var oldest time.Time
		for id, m := range r.owners {
			m.mu.Lock()
			lu := m.lastUsed
			m.mu.Unlock()
			if oldestID == "" || lu.Before(oldest) {
				oldestID, oldest = id, lu
			}
		}
		delete(r.owners, oldestID)
	}
	m := NewProactiveCueMemory()
	m.lastUsed = now
	r.owners[ownerID] = m
	return m
}
