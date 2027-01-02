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
	// ErrOperationMismatch: an operation or allocation ID was reused with a
	// different binding.
	ErrOperationMismatch = errors.New("desktop create operation identity mismatch")
	// ErrAllocationReleased: the allocation was released or cancelled; the
	// operation never recreates it.
	ErrAllocationReleased         = errors.New("desktop allocation was released or cancelled")
	ErrBrokerDesktopManagerClosed = errors.New("runtime broker desktop manager is shutting down")
	// ErrIsolatedProviderRequired is returned when no isolated desktop
	// provider backs a broker. Desktop sessions never run directly on the Hub
	// or Runtime Broker host, and nothing re-enables that.
	ErrIsolatedProviderRequired = errors.New("desktop sessions require an isolated provider; running on the Hub or Runtime Broker host is prohibited")
	// ErrBrokerDraining is returned by ReserveAndCreate while the operator
	// has set the broker draining (ptone/scion#12807): no new desktop is
	// admitted, existing allocations are untouched.
	ErrBrokerDraining = errors.New("runtime broker is draining; new desktops are refused")
	// ErrMixedProviderConfig is returned when a broker mixes the exclusive
	// ManagementProvider backend with SourceFactory, Binding or legacy Provider.
	ErrMixedProviderConfig = errors.New("desktop broker configuration mixes management-only provider with legacy capture or provider settings")
	// ErrManagementOnlyUnsupported is returned when a legacy capture/shortcut or
	// unsupported lifecycle verb is invoked on a management-only broker.
	ErrManagementOnlyUnsupported = errors.New("operation is not supported in management-only desktop mode")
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
	// Provider, when set, is the isolated provider's authoritative inventory
	// and lifecycle. A manager with a Provider admits no create or start
	// until Reconcile has compared the provider inventory with the Hub's
	// durable records.
	Provider Provider
	// ManagementProvider, when set, selects exclusive management-only mode:
	// zero broker capture source, zero SessionMultiplexer, zero viewer
	// credentials or media listeners. It is mutually exclusive with
	// SourceFactory, Binding and legacy Provider; mixed configurations fail
	// closed before any provider I/O.
	ManagementProvider ManagementProvider
}

// BrokerAllocation represents one live desktop allocation owned by a flat
// Runtime Broker.
type BrokerAllocation struct {
	AllocationID string
	DesktopID    string
	BrokerID     string
	TargetID     string
	Mux          *SessionMultiplexer
	// ProjectID, Incarnation, OperationID, InstanceID and Name bind the
	// allocation to the Hub record and immutable provider instance that
	// created it; management commands are scoped by them.
	ProjectID   string
	Incarnation int64
	OperationID string
	InstanceID  string
	Name        string
	released    bool
	// stopped marks a run ended by an authorized Stop: it has no multiplexer.
	stopped bool
	// deleting marks a delete whose provider cleanup is not yet confirmed. The
	// slot stays held until it is.
	deleting bool
}

// tombstone records why an allocation ID can never be created again.
type tombstone int

const (
	// tombstoneCancelled fences a delayed create. It is NOT evidence that the
	// allocation never existed (it may predate a restart).
	tombstoneCancelled tombstone = iota + 1
	// tombstoneReleased: this process released a live allocation and knows it
	// is gone.
	tombstoneReleased
	// tombstoneProviderAbsent: the isolated provider's own inventory proved
	// the allocation absent while the Hub wanted it deleted. It fences a late
	// create exactly like a release.
	tombstoneProviderAbsent
)

// opRecord binds a Hub operation ID to the exact create it first carried.
type opRecord struct {
	spec CreateSpec
	// legacy marks a claim made through ReserveAndCreate (no Hub operation).
	legacy bool
}

type pendingAllocation struct {
	ready  chan struct{}
	alloc  *BrokerAllocation
	err    error
	legacy bool
	once   sync.Once
	// spec is the identity this in-flight create was admitted under and owner
	// is the token of the capacity slot it holds, so inventory can recognize
	// the workload as this claim's and a late callback can prove ownership.
	spec  CreateSpec
	owner uint64
}

// finish publishes the result exactly once and wakes every waiter.
func (p *pendingAllocation) finish(alloc *BrokerAllocation, err error) {
	p.once.Do(func() {
		p.alloc, p.err = alloc, err
		close(p.ready)
	})
}

// claim is one create's registration of a desktop, allocation and operation.
// Completion, failure and cleanup act only while the manager still holds this
// exact claim, so a late cleanup can never clear a newer claim.
type claim struct {
	spec                CreateSpec
	pend                *pendingAllocation
	rec                 *opRecord
	inheritedUnresolved bool
}

// abortClaimLocked removes c's registrations and returns its slot, but only
// for the parts the manager still attributes to c itself. It reports whether c
// still owned its slot. m.mu must be held.
func (m *BrokerDesktopManager) abortClaimLocked(c *claim, err error) bool {
	owned := m.pending[c.spec.DesktopID] == c.pend
	if owned {
		delete(m.pending, c.spec.DesktopID)
		// This incarnation handled the desktop and settled it without a live
		// allocation: its own failed create is a confirmed absence.
		m.markSettledLocked(c.spec.DesktopID)
	}
	// Only the claim that owns the slot may hand it back.
	m.relinquishSlotLocked(c.spec.AllocationID, c.pend.owner)
	if m.pendingByAlloc[c.spec.AllocationID] == c.pend {
		delete(m.pendingByAlloc, c.spec.AllocationID)
	}
	if m.ops[c.spec.OperationID] == c.rec {
		delete(m.ops, c.spec.OperationID)
		if m.allocOps[c.spec.AllocationID] == c.spec.OperationID {
			delete(m.allocOps, c.spec.AllocationID)
		}
	}
	c.pend.finish(nil, err)
	return owned
}

// abortClaim is abortClaimLocked under the manager lock.
func (m *BrokerDesktopManager) abortClaim(c *claim, err error) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.abortClaimLocked(c, err)
}

// legacyClaimLocked reports whether the live or in-flight allocation
// allocationID was claimed through ReserveAndCreate. m.mu must be held.
func (m *BrokerDesktopManager) legacyClaimLocked(allocationID string) bool {
	rec, ok := m.ops[m.allocOps[allocationID]]
	return ok && rec.legacy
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
	configErr          error
	allocations        map[string]*BrokerAllocation  // keyed by allocationID
	byDesktopID        map[string]*BrokerAllocation  // keyed by desktopID
	pending            map[string]*pendingAllocation // in-flight creates keyed by desktopID
	pendingByAlloc     map[string]*pendingAllocation // in-flight creates keyed by allocationID
	ops                map[string]*opRecord          // Hub operation ID -> bound create spec
	allocOps           map[string]string             // allocationID -> operation ID
	tombstones         map[string]tombstone          // released or cancelled allocation IDs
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
	// slots is the single owner of local capacity, keyed by allocation ID:
	// a slot is held exactly while an entry exists, and usage is derived from
	// it (usedLocked). A reservation and its physical successor are the same
	// entry, so there is no gap and no second charge.
	slots        map[string]*slotClaim
	nextOwner    uint64
	releaseCount int // total capacity slots released (for audit/verification)
	// touchSeq/touched record, per allocation, the last ownership change, so
	// an inventory observation can be proven not to predate one.
	touchSeq uint64
	touched  map[string]uint64
	// ambiguous lists allocations a provider inventory listed more than once:
	// the entries cannot be told apart, so new admission and any command on
	// them are refused until a later inventory is unambiguous.
	ambiguous map[string]struct{}
	closed    bool
	// draining is the operator-set drain gate, distinct from closed
	// (shutdown): it refuses new allocations only. It is pushed from the
	// Hub's persisted broker settings (SetDraining), never from heartbeat.
	draining bool

	// Provider lifecycle state (see management.go).
	reconciled  bool
	quarantined map[string]*quarantinedAllocation
	fences      map[string]*cmdFence
	allocLocks  map[string]*sync.Mutex
	reconcileMu sync.Mutex

	// beforeAdmitHook, when set (tests only), runs at the start of every
	// create before any deduplication decision, so a test can hold callers at
	// the boundary and release them together.
	beforeAdmitHook func()

	// joinedPendingHook, when set (tests only), runs once a create has found
	// an in-flight claim to share, just before it waits on that claim.
	joinedPendingHook func()

	// beforePublishHook, when set (tests only), runs in management-only Create
	// after exact-instance Inspect succeeds and before taking m.mu to publish.
	beforePublishHook func()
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
	var configErr error
	if cfg.ManagementProvider != nil && (cfg.SourceFactory != nil || cfg.Binding != nil || cfg.Provider != nil) {
		configErr = ErrMixedProviderConfig
	}
	return &BrokerDesktopManager{
		cfg:                cfg,
		configErr:          configErr,
		allocations:        make(map[string]*BrokerAllocation),
		byDesktopID:        make(map[string]*BrokerAllocation),
		pending:            make(map[string]*pendingAllocation),
		pendingByAlloc:     make(map[string]*pendingAllocation),
		ops:                make(map[string]*opRecord),
		allocOps:           make(map[string]string),
		tombstones:         make(map[string]tombstone),
		allocationReleases: make(map[string]int),
		intents:            make(map[string]map[uint64]struct{}),
		settled:            make(map[string]struct{}),
		reconciled:         configErr == nil && cfg.Provider == nil && cfg.ManagementProvider == nil,
		quarantined:        make(map[string]*quarantinedAllocation),
		fences:             make(map[string]*cmdFence),
		allocLocks:         make(map[string]*sync.Mutex),
		slots:              make(map[string]*slotClaim),
		touched:            make(map[string]uint64),
		ambiguous:          make(map[string]struct{}),
	}
}

func (m *BrokerDesktopManager) managementOnly() bool {
	return m.configErr == nil && m.cfg.ManagementProvider != nil
}

// UsesManagementOperationIdentity reports whether commands to this manager
// must carry the Hub operation ID (exclusive management-only mode). The
// answer comes from the configuration fixed at construction. An invalid
// configuration is an error, never a legacy answer.
func (m *BrokerDesktopManager) UsesManagementOperationIdentity() (bool, error) {
	if m.configErr != nil {
		return false, m.configErr
	}
	return m.managementOnly(), nil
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

// PlacementIntents reports how many placement intents (owned tokens from
// BeginPlacementIntent not yet withdrawn) desktopID holds. A diagnostic for
// tests and operators: the Hub's handler must leave zero behind once it
// returns, whatever the outcome of the placement.
func (m *BrokerDesktopManager) PlacementIntents(desktopID string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.intents[desktopID])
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
// Management-only mode has no broker capture source, so SourceVerified stays
// false.
func (m *BrokerDesktopManager) SourceVerified() bool {
	return m.configErr == nil && m.cfg.SourceFactory != nil && !m.SourceUnverified()
}

// HasIsolatedProvider reports whether an isolated backend (capture source
// factory or exclusive management-only provider) is configured. A manager
// without one, or with a mixed invalid configuration, refuses every
// allocation.
func (m *BrokerDesktopManager) HasIsolatedProvider() bool {
	return m.configErr == nil && (m.cfg.SourceFactory != nil || m.cfg.ManagementProvider != nil)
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

// CreateSpec identifies one Hub create operation to the broker. The Hub
// allocates every identifier before dispatch, so a retry of the same
// operation always carries the same values.
type CreateSpec struct {
	OperationID  string
	AllocationID string
	Incarnation  int64
	ProjectID    string
	DesktopID    string
	Name         string
	SessionGen   int64
	ControlGen   int64
	// Revision is the Hub row revision the command was issued at. It orders
	// this create against later commands for the same allocation and is not
	// part of the operation's identity.
	Revision int64
}

func (c CreateSpec) valid() bool {
	return c.OperationID != "" && c.AllocationID != "" && c.DesktopID != "" && c.ProjectID != ""
}

// sameOperation reports whether o is an exact retry of c.
func (c CreateSpec) sameOperation(o CreateSpec) bool {
	return c.OperationID == o.OperationID && c.AllocationID == o.AllocationID &&
		c.Incarnation == o.Incarnation && c.ProjectID == o.ProjectID &&
		c.DesktopID == o.DesktopID && c.Name == o.Name
}

// AllocationPresence is the broker's answer about one allocation ID.
type AllocationPresence int

const (
	// AllocationUnknown is the only honest answer for an allocation this
	// process has no record of: an empty manager after a restart, a label or a
	// missing row never prove absence.
	AllocationUnknown AllocationPresence = iota
	// AllocationLive: the allocation exists and holds capacity.
	AllocationLive
	// AllocationAbsent: this process released or cancelled the allocation and
	// holds a durable-for-its-lifetime record of it.
	AllocationAbsent
)

// ReserveAndCreate creates an allocation for a caller that has no Hub
// operation, minting a fresh operation and allocation ID. It coalesces on
// desktopID: concurrent callers for the same desktop share one allocation, one
// slot and one source start. It remains for in-process users and tests; Hub
// dispatch uses Create.
func (m *BrokerDesktopManager) ReserveAndCreate(ctx context.Context, projectID, desktopID, desktopName string, sessionGen, controlGen int64) (*BrokerAllocation, error) {
	return m.create(ctx, CreateSpec{
		OperationID: uuid.NewString(), AllocationID: uuid.NewString(), Incarnation: 1,
		ProjectID: projectID, DesktopID: desktopID, Name: desktopName,
		SessionGen: sessionGen, ControlGen: controlGen,
	}, true)
}

// Create atomically checks workload eligibility and capacity, reserves one
// desktop slot, starts the single-capture multiplexer, and returns the
// allocation. It is idempotent on (OperationID, AllocationID): an exact retry
// or duplicate delivery coalesces onto the same allocation and slot, a
// mismatched reuse of either identifier is refused with ErrOperationMismatch,
// and an operation whose allocation was released or cancelled is refused with
// ErrAllocationReleased so a delayed retry cannot resurrect it.
func (m *BrokerDesktopManager) Create(ctx context.Context, spec CreateSpec) (*BrokerAllocation, error) {
	return m.create(ctx, spec, false)
}

// create implements Create and ReserveAndCreate. Every deduplication decision
// is made under m.mu together with the in-flight registration, so two callers
// can never both pass the check and both start a source. coalesceByDesktop
// (ReserveAndCreate only) joins a live or in-flight allocation of the same
// desktop; a managed Create instead refuses a desktop that is already live or
// in flight under a different operation or allocation.
func (m *BrokerDesktopManager) create(ctx context.Context, spec CreateSpec, coalesceByDesktop bool) (*BrokerAllocation, error) {
	if m.configErr != nil {
		return nil, m.configErr
	}
	if m.managementOnly() && coalesceByDesktop {
		return nil, fmt.Errorf("%w: legacy desktop-coalesced create is denied in management-only mode", ErrManagementOnlyUnsupported)
	}
	if !spec.valid() {
		return nil, fmt.Errorf("%w: operation, allocation, desktop and project IDs are required", ErrOperationMismatch)
	}
	if m.beforeAdmitHook != nil {
		m.beforeAdmitHook()
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, ErrBrokerDesktopManagerClosed
	}
	// Admission waits for provider reconciliation: after a restart the
	// provider may hold workloads this process has no record of.
	if !m.reconciled {
		m.mu.Unlock()
		return nil, ErrReconciliationRequired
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
		if err := m.cfg.Binding.Admit(spec.ProjectID); err != nil {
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
	if !m.managementOnly() && m.cfg.SourceFactory == nil {
		m.mu.Unlock()
		return nil, ErrIsolatedProviderRequired
	}
	if coalesceByDesktop {
		// Only legacy callers share by desktop, and only with another legacy
		// claim: a desktop-only match never authorizes returning a managed
		// allocation. Eligibility above has already been enforced.
		if existing, ok := m.byDesktopID[spec.DesktopID]; ok {
			legacy := m.legacyClaimLocked(existing.AllocationID)
			m.mu.Unlock()
			if !legacy {
				return nil, fmt.Errorf("%w: desktop %s belongs to a managed operation", ErrOperationMismatch, spec.DesktopID)
			}
			return existing, nil
		}
		if pend, ok := m.pending[spec.DesktopID]; ok {
			m.mu.Unlock()
			if !pend.legacy {
				return nil, fmt.Errorf("%w: desktop %s belongs to a managed operation", ErrOperationMismatch, spec.DesktopID)
			}
			if m.joinedPendingHook != nil {
				m.joinedPendingHook()
			}
			<-pend.ready
			return pend.alloc, pend.err
		}
	}
	var reuseSlot *slotClaim
	if rec, ok := m.ops[spec.OperationID]; ok {
		if !rec.spec.sameOperation(spec) {
			m.mu.Unlock()
			return nil, fmt.Errorf("%w: operation %s was bound to a different allocation or parameters", ErrOperationMismatch, spec.OperationID)
		}
		if _, gone := m.tombstones[spec.AllocationID]; gone {
			m.mu.Unlock()
			return nil, ErrAllocationReleased
		}
		if alloc, ok := m.allocations[spec.AllocationID]; ok {
			if m.managementOnly() {
				instanceID := alloc.InstanceID
				mp := m.cfg.ManagementProvider
				m.mu.Unlock()
				return m.verifyExistingManagementAllocation(ctx, mp, alloc, instanceID, spec)
			}
			m.mu.Unlock()
			return alloc, nil
		}
		if pend, ok := m.pendingByAlloc[spec.AllocationID]; ok {
			m.mu.Unlock()
			if m.joinedPendingHook != nil {
				m.joinedPendingHook()
			}
			<-pend.ready
			return pend.alloc, pend.err
		}
		if m.managementOnly() {
			if held, ok := m.slots[spec.AllocationID]; ok &&
				held.projectID == spec.ProjectID && held.desktopID == spec.DesktopID &&
				held.incarnation == spec.Incarnation && held.operationID == spec.OperationID {
				reuseSlot = held
			}
		}
	}
	if owner, ok := m.allocOps[spec.AllocationID]; ok && owner != spec.OperationID {
		m.mu.Unlock()
		return nil, fmt.Errorf("%w: allocation %s belongs to another operation", ErrOperationMismatch, spec.AllocationID)
	}
	if _, gone := m.tombstones[spec.AllocationID]; gone {
		m.mu.Unlock()
		return nil, ErrAllocationReleased
	}
	if other, ok := m.byDesktopID[spec.DesktopID]; ok && other.AllocationID != spec.AllocationID {
		m.mu.Unlock()
		return nil, fmt.Errorf("%w: desktop %s already has allocation %s", ErrOperationMismatch, spec.DesktopID, other.AllocationID)
	}
	if pend, ok := m.pending[spec.DesktopID]; ok && m.pendingByAlloc[spec.AllocationID] != pend {
		m.mu.Unlock()
		return nil, fmt.Errorf("%w: desktop %s already has a create in flight under another allocation", ErrOperationMismatch, spec.DesktopID)
	}
	// Drain is checked under m.mu after the idempotent lookups above, so a
	// retry of an already accepted desktop still returns its allocation
	// while every new reservation is refused, whichever of reserve or
	// drain came first.
	if m.draining && reuseSlot == nil {
		m.mu.Unlock()
		return nil, fmt.Errorf("%w (broker=%s)", ErrBrokerDraining, m.cfg.BrokerID)
	}
	if len(m.ambiguous) > 0 {
		m.mu.Unlock()
		return nil, fmt.Errorf("%w (broker=%s)", ErrInventoryAmbiguous, m.cfg.BrokerID)
	}
	if reuseSlot == nil {
		if held, ok := m.slots[spec.AllocationID]; ok {
			// A workload already holds this allocation's slot (a provider
			// workload nobody attributed, for instance): it is not this create.
			m.mu.Unlock()
			return nil, fmt.Errorf("%w: allocation %s is already held by another workload (project %s, desktop %s)", ErrOperationMismatch, spec.AllocationID, held.projectID, held.desktopID)
		}
		if used := m.usedLocked(); used >= m.cfg.MaxDesktops {
			m.mu.Unlock()
			return nil, fmt.Errorf("%w (broker=%s, used=%d, max=%d)", ErrDesktopCapacityExhausted, m.cfg.BrokerID, used, m.cfg.MaxDesktops)
		}
	}
	// Atomically reserve (or reuse on exact-operation uncertain retry) the slot
	// and insert an in-flight placeholder before releasing lock for startup.
	// Record whether this claim inherited an unresolved slot before mutating it.
	inheritedUnresolved := reuseSlot != nil
	var slot *slotClaim
	if reuseSlot != nil {
		slot = reuseSlot
		slot.kind = slotPending
		slot.createUnresolved = true
		m.touchLocked(spec.AllocationID)
	} else {
		slot = m.reserveSlotLocked(spec.AllocationID, spec.ProjectID, spec.DesktopID, spec.Incarnation, slotPending)
		slot.operationID = spec.OperationID
		if m.managementOnly() {
			slot.createUnresolved = true
		}
	}
	c := &claim{
		spec:                spec,
		pend:                &pendingAllocation{ready: make(chan struct{}), legacy: coalesceByDesktop, spec: spec, owner: slot.owner},
		rec:                 &opRecord{spec: spec, legacy: coalesceByDesktop},
		inheritedUnresolved: inheritedUnresolved,
	}
	m.pending[spec.DesktopID] = c.pend
	m.pendingByAlloc[spec.AllocationID] = c.pend
	m.ops[spec.OperationID] = c.rec
	m.allocOps[spec.AllocationID] = spec.OperationID
	allocationID := spec.AllocationID
	desktopID := spec.DesktopID
	factory := m.cfg.SourceFactory
	mgmtProvider := m.cfg.ManagementProvider
	brokerID := m.cfg.BrokerID
	targetID := m.cfg.TargetID
	m.mu.Unlock()

	if mgmtProvider != nil {
		return m.completeManagementCreate(ctx, mgmtProvider, c, brokerID, targetID)
	}

	src, err := factory(ctx, desktopID, allocationID)
	if err != nil {
		wrapped := fmt.Errorf("create desktop capture source: %w", err)
		m.abortClaim(c, wrapped)
		return nil, wrapped
	}

	m.mu.Lock()
	if m.closed {
		m.abortClaimLocked(c, ErrBrokerDesktopManagerClosed)
		m.mu.Unlock()
		_ = src.Close()
		return nil, ErrBrokerDesktopManagerClosed
	}
	if _, cancelled := m.tombstones[allocationID]; cancelled {
		// Cancelled while the source was starting: never resurrect.
		m.abortClaimLocked(c, ErrAllocationReleased)
		m.mu.Unlock()
		_ = src.Close()
		return nil, ErrAllocationReleased
	}
	if held := m.slots[allocationID]; m.pending[desktopID] != c.pend || held == nil || held.owner != c.pend.owner {
		// This claim was superseded; publishing would overwrite a newer one.
		m.abortClaimLocked(c, ErrOperationMismatch)
		m.mu.Unlock()
		_ = src.Close()
		return nil, ErrOperationMismatch
	}
	mux := NewSessionMultiplexer(allocationID, spec.Name, spec.SessionGen, spec.ControlGen, src)
	mux.Start(context.Background())

	alloc := &BrokerAllocation{
		AllocationID: allocationID,
		DesktopID:    desktopID,
		BrokerID:     brokerID,
		TargetID:     targetID,
		Mux:          mux,
		ProjectID:    spec.ProjectID,
		Incarnation:  spec.Incarnation,
		Name:         spec.Name,
	}

	// The reservation becomes the live allocation's slot in place: the same
	// entry, so capacity is held continuously.
	m.slots[allocationID].kind = slotLive
	m.touchLocked(allocationID)
	m.allocations[allocationID] = alloc
	m.byDesktopID[desktopID] = alloc
	delete(m.pending, desktopID)
	delete(m.settled, desktopID)
	delete(m.pendingByAlloc, allocationID)
	c.pend.finish(alloc, nil)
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

// Presence reports what this process knows about allocationID. After a
// restart every previous allocation is AllocationUnknown, never Absent.
func (m *BrokerDesktopManager) Presence(allocationID string) AllocationPresence {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.allocations[allocationID]; ok {
		return AllocationLive
	}
	if _, ok := m.pendingByAlloc[allocationID]; ok {
		return AllocationLive
	}
	if t, ok := m.tombstones[allocationID]; ok && (t == tombstoneReleased || t == tombstoneProviderAbsent) {
		return AllocationAbsent
	}
	return AllocationUnknown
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
// and never release a slot twice.
func (m *BrokerDesktopManager) DeleteAllocation(allocationID string) (released bool, err error) {
	if m.configErr != nil {
		return false, m.configErr
	}
	if m.managementOnly() {
		return false, fmt.Errorf("%w: management-only deletion requires authenticated VerbDelete", ErrManagementOnlyUnsupported)
	}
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
	// A create still starting its source is waited for, then released like
	// any other allocation, so a cancellation cannot race a late success.
	if pend, inflight := m.pendingByAlloc[allocationID]; inflight {
		m.mu.Unlock()
		<-pend.ready
		m.mu.Lock()
	}
	alloc, ok := m.allocations[allocationID]
	if !ok || alloc.released {
		// Unknown here is not proof of absence (an empty manager after a
		// restart looks the same), so report released=false. Record a
		// cancellation so a late or replayed create of this allocation is
		// refused rather than resurrecting it.
		if _, known := m.tombstones[allocationID]; !known {
			m.tombstones[allocationID] = tombstoneCancelled
		}
		m.mu.Unlock()
		return false, nil
	}
	m.tombstones[allocationID] = tombstoneReleased
	alloc.released = true
	delete(m.allocations, allocationID)
	if m.byDesktopID[alloc.DesktopID] == alloc {
		delete(m.byDesktopID, alloc.DesktopID)
		m.markSettledLocked(alloc.DesktopID)
	}
	m.releaseSlotLocked(allocationID)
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
			if !m.managementOnly() {
				m.tombstones[id] = tombstoneReleased
				m.releaseSlotLocked(id)
			}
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

// CapacitySnapshot returns (used, maxSlots, totalReleases), with used derived
// from the slot collection, for
// verification of atomic reservation and exactly-once capacity release.
func (m *BrokerDesktopManager) CapacitySnapshot() (used, max, releases int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.usedLocked(), m.cfg.MaxDesktops, m.releaseCount
}

// AllocationReleaseCount returns the number of times broker capacity has been
// released for allocationID (0 before release, strictly 1 after).
func (m *BrokerDesktopManager) AllocationReleaseCount(allocationID string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.allocationReleases[allocationID]
}
