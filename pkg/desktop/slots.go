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

package desktop

import "errors"

// ErrInventoryAmbiguous is returned when a provider inventory lists one
// allocation more than once. Nothing in a ProviderEntry distinguishes two
// workloads that carry the same labels from one workload listed twice, so the
// inventory is refused: prior claims are kept, new admission and commands on
// the allocation are fenced, and nothing is merged, chosen, inferred absent
// or deleted by label.
var ErrInventoryAmbiguous = errors.New("provider inventory lists one allocation more than once")

// slotKind says why a slot is held. It never affects the count.
type slotKind int

const (
	// slotPending: a create is starting its source.
	slotPending slotKind = iota + 1
	// slotLive: a live (or stopping, or adopted) allocation.
	slotLive
	// slotStarting: a Start reserved its slot before any provider work.
	slotStarting
	// slotQuarantine: a running provider workload nobody attributed.
	slotQuarantine
	// slotObserved: the provider reports a workload running for an allocation
	// this broker records as stopped. It consumes capacity but grants no
	// media, control or session; a later stopped observation frees it.
	slotObserved
)

// freedByStoppedObservation reports whether a slot exists only because a
// running workload was observed, so a confirmed stopped observation of that
// same workload gives it back. Pending, starting and live claims never are.
func (k slotKind) freedByStoppedObservation() bool {
	return k == slotQuarantine || k == slotObserved
}

// slotClaim is one held capacity slot. The identity is what the claim was
// admitted under; owner is a unique token so only the holder that reserved a
// slot (or the entity it was transferred to) can hand it back.
type slotClaim struct {
	allocationID     string
	projectID        string
	desktopID        string
	incarnation      int64
	operationID      string
	instanceID       string
	instanceBound    bool
	createUnresolved bool
	owner            uint64
	kind             slotKind
}

// usedLocked is the broker's local capacity use, derived from the one slot
// collection. m.mu must be held.
func (m *BrokerDesktopManager) usedLocked() int { return len(m.slots) }

// touchLocked records an ownership change for allocationID. m.mu must be held.
func (m *BrokerDesktopManager) touchLocked(allocationID string) {
	m.touchSeq++
	m.touched[allocationID] = m.touchSeq
}

// reserveSlotLocked takes a new slot for allocationID. The caller has checked
// that none is held and, for admission, that capacity remains. m.mu must be
// held.
func (m *BrokerDesktopManager) reserveSlotLocked(allocationID, projectID, desktopID string, incarnation int64, kind slotKind) *slotClaim {
	m.nextOwner++
	s := &slotClaim{allocationID: allocationID, projectID: projectID, desktopID: desktopID, incarnation: incarnation, owner: m.nextOwner, kind: kind}
	m.slots[allocationID] = s
	m.touchLocked(allocationID)
	return s
}

// relinquishSlotLocked frees allocationID's slot only when owner still holds
// it, so a late cleanup can never erase a replacement. It reports whether a
// held slot was freed. m.mu must be held.
func (m *BrokerDesktopManager) relinquishSlotLocked(allocationID string, owner uint64) bool {
	s, ok := m.slots[allocationID]
	if !ok || s.owner != owner {
		return false
	}
	delete(m.slots, allocationID)
	m.touchLocked(allocationID)
	return true
}

// releaseSlotLocked frees allocationID's slot on a confirmed delete or
// shutdown and, only on an actual held-to-free transition, counts the release.
// m.mu must be held.
func (m *BrokerDesktopManager) releaseSlotLocked(allocationID string) bool {
	m.touchLocked(allocationID)
	if _, ok := m.slots[allocationID]; !ok {
		return false
	}
	delete(m.slots, allocationID)
	m.releaseCount++
	m.allocationReleases[allocationID]++
	return true
}

// ensureSlotLocked makes sure a physical workload that exists holds exactly
// one slot, whatever else already references it: an existing claim is kept
// (and re-labelled), never charged twice. Capacity is not checked because the
// workload is already there. m.mu must be held.
func (m *BrokerDesktopManager) ensureSlotLocked(allocationID, projectID, desktopID string, incarnation int64, kind slotKind) *slotClaim {
	if s, ok := m.slots[allocationID]; ok {
		// A pending or starting claim keeps its owner and kind; only a slot
		// taken from an observation becomes the adopted live claim.
		if s.kind.freedByStoppedObservation() {
			s.kind = kind
		}
		return s
	}
	return m.reserveSlotLocked(allocationID, projectID, desktopID, incarnation, kind)
}
