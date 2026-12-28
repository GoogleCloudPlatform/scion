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

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/google/uuid"
)

// Structured broker desktop placement & capacity errors.
var (
	ErrDesktopWorkloadUnsupported = errors.New("runtime broker target does not support desktops workload")
	ErrDesktopWorkloadDisabled    = errors.New("runtime broker has not locally opted in to desktops workload")
	ErrDesktopCapacityExhausted   = errors.New("runtime broker desktop capacity exhausted")
	ErrAllocationNotFound         = errors.New("desktop allocation not found")
	ErrBrokerDesktopManagerClosed = errors.New("runtime broker desktop manager is shutting down")
	// ErrIsolatedProviderRequired is returned when no isolated desktop
	// provider backs a broker. Desktop sessions never run directly on the Hub
	// or Runtime Broker host, and nothing re-enables that.
	ErrIsolatedProviderRequired = errors.New("desktop sessions require an isolated provider; running on the Hub or Runtime Broker host is prohibited")
	// ErrBrokerDraining is returned by ReserveAndCreate while the operator
	// has set the broker draining (ptone/scion#12807): no new desktop is
	// admitted, existing allocations are untouched.
	ErrBrokerDraining = errors.New("runtime broker is draining; new desktops are refused")
)

// SourceFactory creates a CaptureSource for a newly provisioned desktop
// allocation (an isolated provider's source, or a fake in tests). A manager
// without a SourceFactory refuses every allocation.
type SourceFactory func(ctx context.Context, desktopID, allocationID string) (CaptureSource, error)

// BrokerDesktopConfig configures a flat Runtime Broker's desktop workload
// eligibility and capacity limits.
type BrokerDesktopConfig struct {
	BrokerID           string
	TargetID           string
	SupportedWorkloads []string
	EnabledWorkloads   []string
	MaxDesktops        int
	SourceFactory      SourceFactory
	// Binding, when set, binds this broker's source to one project and one
	// allocation lifetime (fixed console). Such a broker is excluded from
	// generic auto-placement.
	Binding ProjectBinding
}

// BrokerAllocation represents one live desktop allocation owned by a flat
// Runtime Broker.
type BrokerAllocation struct {
	AllocationID string
	DesktopID    string
	BrokerID     string
	TargetID     string
	Mux          *SessionMultiplexer
	released     bool
}

type pendingAllocation struct {
	ready chan struct{}
	alloc *BrokerAllocation
	err   error
}

// BrokerDesktopManager manages desktop allocations on a flat Runtime Broker:
//   - Enforces target support ∩ local opt-in before admission.
//   - Reserves capacity atomically on create (idempotent across concurrent
//     callers for the same desktopID).
//   - Releases capacity strictly once (idempotently) on delete and closes all
//     live viewer streams.
type BrokerDesktopManager struct {
	mu                 sync.Mutex
	cfg                BrokerDesktopConfig
	allocations        map[string]*BrokerAllocation  // keyed by allocationID
	byDesktopID        map[string]*BrokerAllocation  // keyed by desktopID
	pending            map[string]*pendingAllocation // in-flight creates keyed by desktopID
	allocationReleases map[string]int                // per-allocation release count (strictly 0 -> 1)
	// intents are placement intents keyed by desktopID: the owned tokens
	// of Hub requests that have charged the desktop against the shared
	// budget but not yet reached ReserveAndCreate (ptone/scion#13027).
	// KnowsDesktop reads intents, pending and byDesktopID in one snapshot
	// under mu, so a desktop is never "absent" between its charge and its
	// allocation. Single-Hub scope: intents live in this process, next to
	// the co-located provider they protect.
	intents    map[string]map[uint64]struct{}
	nextIntent uint64
	// settled records, for this manager incarnation only, the desktop IDs
	// whose placement this manager itself settled without a live
	// allocation: a reservation whose source failed to start (the slot was
	// handed back) or an allocation it tore down. It is the only basis on
	// which DesktopSettledAbsent confirms an absence; an ID this
	// incarnation never handled (after a restart, or when a create reply
	// was lost before reaching it) is "not known", never absent
	// (ptone/scion#13120). Bounded: the oldest entries are forgotten first,
	// which only turns a confirmed absence back into "not known".
	settled      map[string]struct{}
	settledOrder []string
	usedSlots    int
	releaseCount int // total capacity slots released (for audit/verification)
	closed       bool
	// draining is the operator-set drain gate, distinct from closed
	// (shutdown): it refuses new allocations only. It is pushed from the
	// Hub's persisted broker settings (SetDraining), never from heartbeat.
	draining bool
}

// NewBrokerDesktopManager creates a flat Runtime Broker desktop manager.
// Unspecified (nil) SupportedWorkloads or EnabledWorkloads default to
// agent-only (["agents"]).
func NewBrokerDesktopManager(cfg BrokerDesktopConfig) *BrokerDesktopManager {
	if cfg.SupportedWorkloads == nil {
		cfg.SupportedWorkloads = []string{"agents"}
	}
	if cfg.EnabledWorkloads == nil {
		cfg.EnabledWorkloads = []string{"agents"}
	}
	if cfg.MaxDesktops <= 0 {
		cfg.MaxDesktops = 4
	}
	return &BrokerDesktopManager{
		cfg:                cfg,
		allocations:        make(map[string]*BrokerAllocation),
		byDesktopID:        make(map[string]*BrokerAllocation),
		pending:            make(map[string]*pendingAllocation),
		allocationReleases: make(map[string]int),
		intents:            make(map[string]map[uint64]struct{}),
		settled:            make(map[string]struct{}),
	}
}

// maxSettledDesktops bounds the settled set; beyond it the oldest entries
// are forgotten (their desktops become "not known" again).
const maxSettledDesktops = 4096

// markSettledLocked records desktopID as settled without a live
// allocation. Caller holds m.mu.
func (m *BrokerDesktopManager) markSettledLocked(desktopID string) {
	if _, ok := m.settled[desktopID]; ok {
		return
	}
	m.settled[desktopID] = struct{}{}
	m.settledOrder = append(m.settledOrder, desktopID)
	for len(m.settledOrder) > maxSettledDesktops {
		oldest := m.settledOrder[0]
		m.settledOrder = m.settledOrder[1:]
		delete(m.settled, oldest)
	}
}

// BeginPlacementIntent records that a Hub request intends to allocate
// desktopID and returns the function that withdraws exactly this intent
// (idempotent; another attempt's intent is never cleared). The caller holds
// the intent across its budget charge and ReserveAndCreate, withdrawing it
// only after the allocation is registered or the attempt is compensated,
// so the handoff intent -> pending/byDesktopID is covered without a gap.
// The manager's mutex is a leaf lock: nothing else is acquired under it.
func (m *BrokerDesktopManager) BeginPlacementIntent(desktopID string) (withdraw func()) {
	m.mu.Lock()
	m.nextIntent++
	token := m.nextIntent
	set, ok := m.intents[desktopID]
	if !ok {
		set = make(map[uint64]struct{})
		m.intents[desktopID] = set
	}
	set[token] = struct{}{}
	m.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			m.mu.Lock()
			defer m.mu.Unlock()
			if set, ok := m.intents[desktopID]; ok {
				delete(set, token)
				if len(set) == 0 {
					delete(m.intents, desktopID)
				}
			}
		})
	}
}

// ExcludedFromAutoPlacement reports whether this broker's source is bound to
// a project and must therefore never be chosen by generic placement.
func (m *BrokerDesktopManager) ExcludedFromAutoPlacement() bool {
	return m.cfg.Binding != nil
}

// SourceUnverified reports whether the broker is bound to a source whose
// origin is not verified (a fixed console). Such a source is never attached,
// dialed, counted toward capacity or reported as a managed desktop.
func (m *BrokerDesktopManager) SourceUnverified() bool {
	return m.cfg.Binding != nil && !m.cfg.Binding.SourceVerified()
}

// SourceVerified reports whether the broker has a source provider whose
// origin is verified. Without one it has nothing to show or attach.
func (m *BrokerDesktopManager) SourceVerified() bool {
	return m.cfg.SourceFactory != nil && !m.SourceUnverified()
}

// HasIsolatedProvider reports whether a source provider is configured. A
// manager without one refuses every allocation.
func (m *BrokerDesktopManager) HasIsolatedProvider() bool {
	return m.cfg.SourceFactory != nil
}

// CheckEligibility verifies target support ∩ local opt-in for desktops.
func (m *BrokerDesktopManager) CheckEligibility() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.checkEligibilityLocked()
}

func (m *BrokerDesktopManager) checkEligibilityLocked() error {
	if !slices.Contains(m.cfg.SupportedWorkloads, "desktops") {
		return fmt.Errorf("%w (broker=%s, supported=%v)", ErrDesktopWorkloadUnsupported, m.cfg.BrokerID, m.cfg.SupportedWorkloads)
	}
	if !slices.Contains(m.cfg.EnabledWorkloads, "desktops") {
		return fmt.Errorf("%w (broker=%s, enabled=%v)", ErrDesktopWorkloadDisabled, m.cfg.BrokerID, m.cfg.EnabledWorkloads)
	}
	return nil
}

// SetDraining sets or clears the operator drain gate. While set,
// ReserveAndCreate refuses with ErrBrokerDraining; nothing else changes:
// existing allocations keep streaming, control, cleanup and delete.
func (m *BrokerDesktopManager) SetDraining(draining bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.draining = draining
}

// Draining reports the operator drain gate.
func (m *BrokerDesktopManager) Draining() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.draining
}

// ReserveAndCreate atomically checks workload eligibility and capacity,
// reserves one desktop slot (coalescing concurrent creates for the same
// desktopID onto one allocation and one slot), starts the single-capture
// multiplexer, and returns the allocation.
func (m *BrokerDesktopManager) ReserveAndCreate(ctx context.Context, projectID, desktopID, desktopName string, sessionGen, controlGen int64) (*BrokerAllocation, error) {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, ErrBrokerDesktopManagerClosed
	}
	// An unverified source is refused first: before project admission,
	// capacity reservation and any dial.
	if m.SourceUnverified() {
		m.mu.Unlock()
		return nil, ErrUnverifiedSource
	}
	// A bound source admits only its project, and only before it is retired.
	// This runs before any capacity reservation or attachment.
	if m.cfg.Binding != nil {
		if err := m.cfg.Binding.Admit(projectID); err != nil {
			m.mu.Unlock()
			return nil, err
		}
	}
	if err := m.checkEligibilityLocked(); err != nil {
		m.mu.Unlock()
		return nil, err
	}
	// Fail closed before any reservation: without an isolated provider the
	// only remaining option would be the infrastructure host itself.
	if m.cfg.SourceFactory == nil {
		m.mu.Unlock()
		return nil, ErrIsolatedProviderRequired
	}
	if existing, ok := m.byDesktopID[desktopID]; ok {
		m.mu.Unlock()
		return existing, nil
	}
	if pend, ok := m.pending[desktopID]; ok {
		m.mu.Unlock()
		<-pend.ready
		return pend.alloc, pend.err
	}
	// Drain is checked under m.mu after the idempotent lookups above, so a
	// retry of an already accepted desktop still returns its allocation
	// while every new reservation is refused, whichever of reserve or
	// drain came first.
	if m.draining {
		m.mu.Unlock()
		return nil, fmt.Errorf("%w (broker=%s)", ErrBrokerDraining, m.cfg.BrokerID)
	}
	if m.usedSlots >= m.cfg.MaxDesktops {
		m.mu.Unlock()
		return nil, fmt.Errorf("%w (broker=%s, used=%d, max=%d)", ErrDesktopCapacityExhausted, m.cfg.BrokerID, m.usedSlots, m.cfg.MaxDesktops)
	}
	// Atomically reserve the slot and insert an in-flight placeholder before
	// releasing lock for source startup.
	m.usedSlots++
	pend := &pendingAllocation{ready: make(chan struct{})}
	m.pending[desktopID] = pend
	allocationID := uuid.NewString()
	factory := m.cfg.SourceFactory
	brokerID := m.cfg.BrokerID
	targetID := m.cfg.TargetID
	m.mu.Unlock()

	src, err := factory(ctx, desktopID, allocationID)
	if err != nil {
		wrapped := fmt.Errorf("create desktop capture source: %w", err)
		m.mu.Lock()
		m.usedSlots--
		delete(m.pending, desktopID)
		m.markSettledLocked(desktopID)
		pend.err = wrapped
		close(pend.ready)
		m.mu.Unlock()
		return nil, wrapped
	}

	m.mu.Lock()
	if m.closed {
		if m.usedSlots > 0 {
			m.usedSlots--
		}
		delete(m.pending, desktopID)
		m.markSettledLocked(desktopID)
		pend.err = ErrBrokerDesktopManagerClosed
		close(pend.ready)
		m.mu.Unlock()
		_ = src.Close()
		return nil, ErrBrokerDesktopManagerClosed
	}
	mux := NewSessionMultiplexer(allocationID, desktopName, sessionGen, controlGen, src)
	mux.Start(context.Background())

	alloc := &BrokerAllocation{
		AllocationID: allocationID,
		DesktopID:    desktopID,
		BrokerID:     brokerID,
		TargetID:     targetID,
		Mux:          mux,
	}

	m.allocations[allocationID] = alloc
	m.byDesktopID[desktopID] = alloc
	delete(m.pending, desktopID)
	delete(m.settled, desktopID)
	pend.alloc = alloc
	close(pend.ready)
	m.mu.Unlock()
	return alloc, nil
}

// KnowsDesktop reports whether the broker holds an allocation for
// desktopID (active or still being created) or a placement intent for it,
// in one snapshot under the manager's mutex. It blocks on nothing but that
// mutex. Not knowing a desktop is not evidence of its absence: see
// DesktopSettledAbsent.
func (m *BrokerDesktopManager) KnowsDesktop(desktopID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.knowsDesktopLocked(desktopID)
}

func (m *BrokerDesktopManager) knowsDesktopLocked(desktopID string) bool {
	if _, ok := m.byDesktopID[desktopID]; ok {
		return true
	}
	if _, ok := m.pending[desktopID]; ok {
		return true
	}
	return len(m.intents[desktopID]) > 0
}

// DesktopSettledAbsent reports whether this manager incarnation positively
// knows that desktopID holds no allocation: it handled the desktop itself
// and settled it without a live allocation (its source failed to start, or
// its allocation was torn down), and holds no allocation, in-flight create
// or placement intent for it now. It is the broker-side confirmation the
// Hub's budget reconciliation needs before it releases a charge whose
// desktop row never appeared. A desktop this incarnation never handled,
// for example after a broker restart or when the create reply was lost
// before reaching this manager, is not absent, only unknown: the charge
// stays until an authoritative inspection settles it (ptone/scion#13120).
// One snapshot under the manager's mutex; blocks on nothing else.
func (m *BrokerDesktopManager) DesktopSettledAbsent(desktopID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.knowsDesktopLocked(desktopID) {
		return false
	}
	_, ok := m.settled[desktopID]
	return ok
}

// GetByDesktopID looks up an active allocation by Desktop ID.
func (m *BrokerDesktopManager) GetByDesktopID(desktopID string) (*BrokerAllocation, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	alloc, ok := m.byDesktopID[desktopID]
	return alloc, ok
}

// DeleteAllocation tears down the desktop allocation, closes all live viewer
// streams, and releases the broker capacity slot strictly ONCE. Repeated or
// concurrent calls for the same allocationID return released=false, err=nil
// and never double-decrement usedSlots.
func (m *BrokerDesktopManager) DeleteAllocation(allocationID string) (released bool, err error) {
	// Retire a bound source first and for every Delete, known allocation or
	// not: after a broker restart the allocation is gone from memory but the
	// console may still hold the deleted desktop's content. A failed marker
	// write aborts so the Delete is retried rather than leaving the console
	// reusable.
	if m.cfg.Binding != nil {
		if err := m.cfg.Binding.Retire(); err != nil {
			return false, err
		}
	}
	m.mu.Lock()
	alloc, ok := m.allocations[allocationID]
	if !ok || alloc.released {
		m.mu.Unlock()
		return false, nil
	}
	alloc.released = true
	delete(m.allocations, allocationID)
	if m.byDesktopID[alloc.DesktopID] == alloc {
		delete(m.byDesktopID, alloc.DesktopID)
		m.markSettledLocked(alloc.DesktopID)
	}
	if m.usedSlots > 0 {
		m.usedSlots--
	}
	m.releaseCount++
	m.allocationReleases[allocationID]++
	m.mu.Unlock()

	if alloc.Mux != nil {
		_ = alloc.Mux.Close()
	}
	return true, nil
}

// Close tears down all active desktop allocations and prevents new allocations
// from being admitted. Safe to call multiple times.
func (m *BrokerDesktopManager) Close() error {
	m.mu.Lock()
	m.closed = true
	toClose := make([]*BrokerAllocation, 0, len(m.allocations))
	for id, alloc := range m.allocations {
		if !alloc.released {
			alloc.released = true
			if m.usedSlots > 0 {
				m.usedSlots--
			}
			m.releaseCount++
			m.allocationReleases[id]++
			toClose = append(toClose, alloc)
		}
		delete(m.allocations, id)
	}
	clear(m.byDesktopID)
	pending := make([]*pendingAllocation, 0, len(m.pending))
	for _, p := range m.pending {
		pending = append(pending, p)
	}
	m.mu.Unlock()

	var firstErr error
	for _, alloc := range toClose {
		if alloc.Mux != nil {
			if err := alloc.Mux.Close(); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	// Wait for any in-flight factory calls so their cleanup finishes before
	// Close returns.
	for _, p := range pending {
		<-p.ready
	}
	return firstErr
}

// Shutdown tears down all active desktop allocations on host exit.
func (m *BrokerDesktopManager) Shutdown() error {
	return m.Close()
}

// PauseAndCloseAllViewers pauses control on every live desktop allocation
// (releasing held input) and closes all open viewer streams without tearing
// down the allocations (used when hub.desktops is disabled live).
func (m *BrokerDesktopManager) PauseAndCloseAllViewers() {
	m.mu.Lock()
	allocs := make([]*BrokerAllocation, 0, len(m.allocations))
	for _, alloc := range m.allocations {
		if !alloc.released && alloc.Mux != nil {
			allocs = append(allocs, alloc)
		}
	}
	m.mu.Unlock()
	for _, alloc := range allocs {
		alloc.Mux.PauseAndCloseAllViewers()
	}
}

// CapacitySnapshot returns (usedSlots, maxSlots, totalReleases) for
// verification of atomic reservation and exactly-once capacity release.
func (m *BrokerDesktopManager) CapacitySnapshot() (used, max, releases int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.usedSlots, m.cfg.MaxDesktops, m.releaseCount
}

// AllocationReleaseCount returns the number of times broker capacity has been
// released for allocationID (0 before release, strictly 1 after).
func (m *BrokerDesktopManager) AllocationReleaseCount(allocationID string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.allocationReleases[allocationID]
}
