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
	"sort"
	"strings"
)

// Controlled reason codes emitted by management-only inspection and
// reconciliation. Raw provider prose is never promoted into a Hub operation or
// quarantine reason.
const (
	ReasonMissingOperationID   = "missing_operation_id"
	ReasonIdentityMismatch     = "identity_mismatch"
	ReasonInstanceAbsent       = "instance_absent"
	ReasonInstanceNotRunning   = "instance_not_running"
	ReasonAppNotReady          = "interactive_app_not_ready"
	ReasonDisplayNotReady      = "protected_display_not_ready"
	ReasonAppNotNonRoot        = "interactive_app_not_non_root"
	ReasonInspectUnconfirmed   = "inspect_unconfirmed"
	ReasonUnattributedWorkload = "unattributed_workload"
	ReasonConflictingHubRecord = "conflicting_hub_record"
)

// ManagementProvider is the exclusive management-only isolated desktop
// provider contract (ptone/scion#13126). It does not embed the legacy
// Provider interface and carries zero broker capture, multiplexer or viewer
// credential responsibilities.
type ManagementProvider interface {
	// Inventory returns lightweight accounting entries for every workload the
	// provider holds. It never caches interactive app readiness and never
	// starts an app.
	Inventory(ctx context.Context) ([]ManagementInventoryEntry, error)
	// Inspect performs an exact-instance observation of instanceID outside
	// manager locks, verifying full launch identity and that the fixed
	// non-root interactive app is running against the protected display.
	Inspect(ctx context.Context, instanceID string) (ManagementInstanceStatus, error)
	// Create idempotently launches the pinned workload and fixed non-root
	// interactive app for (AllocationID, OperationID, Incarnation). It returns
	// an error wrapping ErrCreateRefusedBeforeStart if and only if no workload
	// was dispatched; any other error is treated as a possible dispatch whose
	// capacity claim must be retained until reconciliation or teardown.
	Create(ctx context.Context, req ManagementCreateRequest) (ManagementInstanceStatus, error)
	// DestroyInstance conditionally destroys the exact immutable instanceID
	// after verifying expected identity; it never looks up a victim by name or
	// allocation label at deletion time.
	DestroyInstance(ctx context.Context, instanceID string, expected ManagementInstanceIdentity) error
}

// ManagementInventoryEntry is one lightweight provider accounting row.
type ManagementInventoryEntry struct {
	InstanceID   string
	AllocationID string
	DesktopID    string
	ProjectID    string
	Incarnation  int64
	OperationID  string
	Name         string
	Running      bool
}

// ManagementInstanceIdentity binds a conditional operation to one exact
// immutable provider instance and Hub launch identity.
type ManagementInstanceIdentity struct {
	InstanceID   string
	AllocationID string
	DesktopID    string
	ProjectID    string
	Incarnation  int64
	OperationID  string
}

// ManagementCreateRequest carries the fixed Hub launch identity for Create.
// It carries zero arbitrary command or viewer-derived arguments.
type ManagementCreateRequest struct {
	OperationID  string
	AllocationID string
	Incarnation  int64
	ProjectID    string
	DesktopID    string
	Name         string
}

// ManagementInstanceStatus is the exact-instance observation returned by
// ManagementProvider.Inspect (and Create).
type ManagementInstanceStatus struct {
	InstanceID            string
	AllocationID          string
	DesktopID             string
	ProjectID             string
	Incarnation           int64
	OperationID           string
	Name                  string
	Present               bool
	Running               bool
	InteractiveAppRunning bool
	ProtectedDisplayReady bool
	NonRootApp            bool
	ReasonCode            string
}

func verifyManagementStatus(st ManagementInstanceStatus, expectedInstanceID, projectID, desktopID, allocationID string, incarnation int64, operationID string) (reason string, ok bool) {
	if !st.Present {
		return ReasonInstanceAbsent, false
	}
	if expectedInstanceID == "" || st.InstanceID == "" || st.InstanceID != expectedInstanceID {
		return ReasonIdentityMismatch, false
	}
	if operationID == "" || st.OperationID == "" {
		return ReasonMissingOperationID, false
	}
	if st.ProjectID != projectID || st.DesktopID != desktopID ||
		st.AllocationID != allocationID || st.Incarnation != incarnation ||
		st.OperationID != operationID {
		return ReasonIdentityMismatch, false
	}
	if !st.Running {
		return ReasonInstanceNotRunning, false
	}
	if !st.NonRootApp {
		return ReasonAppNotNonRoot, false
	}
	if !st.ProtectedDisplayReady {
		return ReasonDisplayNotReady, false
	}
	if !st.InteractiveAppRunning {
		return ReasonAppNotReady, false
	}
	return "", true
}

// bindSlotInstanceLocked sets the write-once instance binding on s. Once bound,
// a different instanceID is rejected without modifying s. m.mu must be held.
func bindSlotInstanceLocked(s *slotClaim, instanceID string) error {
	if s == nil || instanceID == "" {
		return nil
	}
	if s.instanceBound {
		if s.instanceID != instanceID {
			return fmt.Errorf("%w: slot %s is already bound to instance %s, cannot bind %s", ErrOperationMismatch, s.allocationID, s.instanceID, instanceID)
		}
		return nil
	}
	s.instanceID = instanceID
	s.instanceBound = true
	return nil
}

// boundInstanceLocked compares all authoritative local instance bindings for
// allocationID (live allocation and slot). Any disagreement reports
// inconsistent=true so callers fail closed without overwriting either record.
// m.mu must be held.
func (m *BrokerDesktopManager) boundInstanceLocked(allocationID string) (instanceID string, bound bool, inconsistent bool) {
	var allocInst, slotInst string
	if a := m.allocations[allocationID]; a != nil && a.InstanceID != "" {
		allocInst = a.InstanceID
	}
	if s := m.slots[allocationID]; s != nil && s.instanceBound && s.instanceID != "" {
		slotInst = s.instanceID
	}
	if allocInst != "" && slotInst != "" && allocInst != slotInst {
		return "", false, true
	}
	if allocInst != "" {
		return allocInst, true, false
	}
	if slotInst != "" {
		return slotInst, true, false
	}
	return "", false, false
}

// isTerminalLocked reports whether allocationID has been tombstoned or fenced
// as terminal. m.mu must be held.
func (m *BrokerDesktopManager) isTerminalLocked(allocationID string) bool {
	if _, gone := m.tombstones[allocationID]; gone {
		return true
	}
	if f := m.fences[allocationID]; f != nil && f.terminal {
		return true
	}
	return false
}

func (m *BrokerDesktopManager) failUncertainManagementCreateLocked(c *claim, instanceID, reason string, err error) {
	pendingOwned := m.pending[c.spec.DesktopID] == c.pend
	if pendingOwned {
		delete(m.pending, c.spec.DesktopID)
	}
	if m.pendingByAlloc[c.spec.AllocationID] == c.pend {
		delete(m.pendingByAlloc, c.spec.AllocationID)
	}
	// Never call abortClaim or markSettledLocked on a possible dispatch, and
	// never overwrite a newer owner's slot or quarantine record.
	if s := m.slots[c.spec.AllocationID]; pendingOwned && s != nil && s.owner == c.pend.owner {
		s.kind = slotQuarantine
		s.createUnresolved = true
		s.operationID = c.spec.OperationID
		// Write-once bind a partial result's instanceID if none is bound yet,
		// constraining subsequent cleanup without conferring health. Never
		// overwrite an existing bound instance.
		_ = bindSlotInstanceLocked(s, instanceID)
		m.touchLocked(c.spec.AllocationID)

		effectiveInstanceID := s.instanceID
		if effectiveInstanceID == "" {
			effectiveInstanceID = instanceID
		}
		if effectiveInstanceID == "" {
			if prev := m.quarantined[c.spec.AllocationID]; prev != nil && prev.operationID == c.spec.OperationID {
				effectiveInstanceID = prev.instanceID
			}
		}
		if reason == "" {
			reason = ReasonInspectUnconfirmed
		}
		m.quarantined[c.spec.AllocationID] = &quarantinedAllocation{
			entry: ProviderEntry{
				AllocationID: c.spec.AllocationID,
				DesktopID:    c.spec.DesktopID,
				ProjectID:    c.spec.ProjectID,
				Incarnation:  c.spec.Incarnation,
				Name:         c.spec.Name,
				Running:      true,
			},
			operationID: c.spec.OperationID,
			instanceID:  effectiveInstanceID,
			reason:      reason,
		}
	}
	c.pend.finish(nil, err)
}

func (m *BrokerDesktopManager) failUncertainManagementCreate(c *claim, instanceID, reason string, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.failUncertainManagementCreateLocked(c, instanceID, reason, err)
}

func (m *BrokerDesktopManager) completeManagementCreate(ctx context.Context, mp ManagementProvider, c *claim, brokerID, targetID string) (*BrokerAllocation, error) {
	req := ManagementCreateRequest{
		OperationID:  c.spec.OperationID,
		AllocationID: c.spec.AllocationID,
		Incarnation:  c.spec.Incarnation,
		ProjectID:    c.spec.ProjectID,
		DesktopID:    c.spec.DesktopID,
		Name:         c.spec.Name,
	}
	created, err := mp.Create(ctx, req)
	if err != nil {
		if errors.Is(err, ErrCreateRefusedBeforeStart) {
			m.mu.Lock()
			s := m.slots[c.spec.AllocationID]
			freshAndUnbound := !c.inheritedUnresolved &&
				m.pending[c.spec.DesktopID] == c.pend &&
				s != nil && s.owner == c.pend.owner &&
				!s.instanceBound
			if freshAndUnbound {
				wrapped := fmt.Errorf("create desktop workload: %w", err)
				m.abortClaimLocked(c, wrapped)
				m.mu.Unlock()
				return nil, wrapped
			}
			// Prior uncertainty survives any number of refused retries:
			// return ErrProviderUnconfirmed only (never wrap a refusal or
			// drain sentinel) and preserve the slot, bound instance, operation
			// mapping and quarantine.
			unconfirmed := fmt.Errorf("%w: create retry refused while prior launch remains unresolved", ErrProviderUnconfirmed)
			m.failUncertainManagementCreateLocked(c, created.InstanceID, ReasonInspectUnconfirmed, unconfirmed)
			m.mu.Unlock()
			return nil, unconfirmed
		}
		wrapped := fmt.Errorf("%w: create: %v", ErrProviderUnconfirmed, err)
		m.failUncertainManagementCreate(c, created.InstanceID, ReasonInspectUnconfirmed, wrapped)
		return nil, wrapped
	}
	if created.InstanceID == "" {
		wrapped := fmt.Errorf("%w: %s", ErrProviderUnconfirmed, ReasonIdentityMismatch)
		m.failUncertainManagementCreate(c, "", ReasonIdentityMismatch, wrapped)
		return nil, wrapped
	}

	// Establish the write-once instance binding on our owned slot immediately
	// after Create returns an InstanceID, so even a failed Inspect below
	// constrains subsequent cleanup and reconciliation to this exact instance.
	m.mu.Lock()
	if s := m.slots[c.spec.AllocationID]; s != nil && s.owner == c.pend.owner {
		if berr := bindSlotInstanceLocked(s, created.InstanceID); berr != nil {
			m.mu.Unlock()
			m.failUncertainManagementCreate(c, "", ReasonIdentityMismatch, berr)
			return nil, berr
		}
	}
	m.mu.Unlock()

	// Exact-instance Inspect outside m.mu is mandatory before projecting
	// StateLive from Create.
	inspected, err := mp.Inspect(ctx, created.InstanceID)
	if err != nil {
		wrapped := fmt.Errorf("%w: %s: %v", ErrProviderUnconfirmed, ReasonInspectUnconfirmed, err)
		m.failUncertainManagementCreate(c, created.InstanceID, ReasonInspectUnconfirmed, wrapped)
		return nil, wrapped
	}
	if reason, ok := verifyManagementStatus(inspected, created.InstanceID, c.spec.ProjectID, c.spec.DesktopID, c.spec.AllocationID, c.spec.Incarnation, c.spec.OperationID); !ok {
		wrapped := fmt.Errorf("%w: %s", ErrProviderUnconfirmed, reason)
		m.failUncertainManagementCreate(c, created.InstanceID, reason, wrapped)
		return nil, wrapped
	}

	if m.beforePublishHook != nil {
		m.beforePublishHook()
	}

	m.mu.Lock()
	if ctxErr := ctx.Err(); ctxErr != nil {
		m.mu.Unlock()
		m.failUncertainManagementCreate(c, created.InstanceID, ReasonInspectUnconfirmed, ctxErr)
		return nil, ctxErr
	}
	if m.closed {
		m.mu.Unlock()
		m.failUncertainManagementCreate(c, created.InstanceID, ReasonInspectUnconfirmed, ErrBrokerDesktopManagerClosed)
		return nil, ErrBrokerDesktopManagerClosed
	}
	if m.isTerminalLocked(c.spec.AllocationID) {
		m.mu.Unlock()
		m.failUncertainManagementCreate(c, created.InstanceID, ReasonInspectUnconfirmed, ErrAllocationReleased)
		return nil, ErrAllocationReleased
	}
	held := m.slots[c.spec.AllocationID]
	if m.pending[c.spec.DesktopID] != c.pend || held == nil || held.owner != c.pend.owner || (held.instanceBound && held.instanceID != created.InstanceID) {
		// Superseded or owner replaced: never mutate the newer slot.
		if m.pending[c.spec.DesktopID] == c.pend {
			delete(m.pending, c.spec.DesktopID)
		}
		if m.pendingByAlloc[c.spec.AllocationID] == c.pend {
			delete(m.pendingByAlloc, c.spec.AllocationID)
		}
		c.pend.finish(nil, ErrOperationMismatch)
		m.mu.Unlock()
		return nil, ErrOperationMismatch
	}

	alloc := &BrokerAllocation{
		AllocationID: c.spec.AllocationID,
		DesktopID:    c.spec.DesktopID,
		BrokerID:     brokerID,
		TargetID:     targetID,
		Mux:          nil,
		ProjectID:    c.spec.ProjectID,
		Incarnation:  c.spec.Incarnation,
		OperationID:  c.spec.OperationID,
		InstanceID:   created.InstanceID,
		Name:         c.spec.Name,
	}
	held.kind = slotLive
	held.createUnresolved = false
	held.operationID = c.spec.OperationID
	_ = bindSlotInstanceLocked(held, created.InstanceID)
	delete(m.quarantined, c.spec.AllocationID)
	m.touchLocked(c.spec.AllocationID)
	m.allocations[c.spec.AllocationID] = alloc
	m.byDesktopID[c.spec.DesktopID] = alloc
	delete(m.pending, c.spec.DesktopID)
	delete(m.settled, c.spec.DesktopID)
	delete(m.pendingByAlloc, c.spec.AllocationID)
	c.pend.finish(alloc, nil)
	m.mu.Unlock()
	return alloc, nil
}

func (m *BrokerDesktopManager) verifyExistingManagementAllocation(ctx context.Context, mp ManagementProvider, alloc *BrokerAllocation, instanceID string, spec CreateSpec) (*BrokerAllocation, error) {
	m.mu.Lock()
	boundID, isBound, inconsistent := m.boundInstanceLocked(spec.AllocationID)
	var origOwner uint64
	if s := m.slots[spec.AllocationID]; s != nil {
		origOwner = s.owner
	}
	m.mu.Unlock()
	if inconsistent || instanceID == "" || (isBound && boundID != instanceID) {
		return nil, fmt.Errorf("%w: %s", ErrProviderUnconfirmed, ReasonIdentityMismatch)
	}
	st, err := mp.Inspect(ctx, instanceID)
	if err != nil {
		return nil, fmt.Errorf("%w: %s: %v", ErrProviderUnconfirmed, ReasonInspectUnconfirmed, err)
	}
	if reason, ok := verifyManagementStatus(st, instanceID, spec.ProjectID, spec.DesktopID, spec.AllocationID, spec.Incarnation, spec.OperationID); !ok {
		return nil, fmt.Errorf("%w: %s", ErrProviderUnconfirmed, reason)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}
	if m.closed {
		return nil, ErrBrokerDesktopManagerClosed
	}
	if m.isTerminalLocked(spec.AllocationID) {
		return nil, ErrAllocationReleased
	}
	if m.allocations[spec.AllocationID] != alloc {
		return nil, ErrStaleCommand
	}
	if origOwner != 0 {
		curSlot := m.slots[spec.AllocationID]
		if curSlot == nil || curSlot.owner != origOwner || (curSlot.instanceBound && curSlot.instanceID != instanceID) {
			return nil, ErrStaleCommand
		}
	}
	return alloc, nil
}

func (m *BrokerDesktopManager) managementInventoryForAlloc(ctx context.Context, allocationID string) (*ManagementInventoryEntry, error) {
	entries, err := m.cfg.ManagementProvider.Inventory(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrProviderUnconfirmed, err)
	}
	var found *ManagementInventoryEntry
	for i := range entries {
		if entries[i].AllocationID != allocationID {
			continue
		}
		if found != nil {
			m.mu.Lock()
			m.ambiguous[allocationID] = struct{}{}
			m.mu.Unlock()
			return nil, fmt.Errorf("%w: %s", ErrInventoryAmbiguous, allocationID)
		}
		e := entries[i]
		found = &e
	}
	return found, nil
}

func (m *BrokerDesktopManager) execInspectManagement(ctx context.Context, c ManagementCommand) (ManagementResult, error) {
	return m.inspectOrHealthManagement(ctx, c, false)
}

func (m *BrokerDesktopManager) execHealthManagement(ctx context.Context, c ManagementCommand) (ManagementResult, error) {
	return m.inspectOrHealthManagement(ctx, c, true)
}

func (m *BrokerDesktopManager) inspectOrHealthManagement(ctx context.Context, c ManagementCommand, reportHealthy bool) (ManagementResult, error) {
	res := ManagementResult{Incarnation: c.Incarnation, Revision: c.Revision}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return ManagementResult{}, ErrBrokerDesktopManagerClosed
	}
	boundID, isBound, inconsistent := m.boundInstanceLocked(c.AllocationID)
	if inconsistent {
		m.mu.Unlock()
		return ManagementResult{}, fmt.Errorf("%w: allocation %s has conflicting local instance bindings", ErrOperationMismatch, c.AllocationID)
	}
	alloc := m.allocations[c.AllocationID]
	var (
		instanceID string
		origOwner  uint64
		hasLocal   bool
	)
	if alloc != nil {
		if alloc.OperationID != c.OperationID || alloc.Incarnation != c.Incarnation {
			m.mu.Unlock()
			return ManagementResult{}, fmt.Errorf("%w: allocation %s belongs to another run or operation", ErrOperationMismatch, c.AllocationID)
		}
		hasLocal = true
	}
	if s := m.slots[c.AllocationID]; s != nil {
		if s.operationID != "" && s.operationID != c.OperationID {
			m.mu.Unlock()
			return ManagementResult{}, fmt.Errorf("%w: slot %s belongs to another operation", ErrOperationMismatch, c.AllocationID)
		}
		origOwner = s.owner
	}
	if isBound {
		instanceID = boundID
	}
	mp := m.cfg.ManagementProvider
	m.mu.Unlock()

	if instanceID == "" {
		entry, err := m.managementInventoryForAlloc(ctx, c.AllocationID)
		if err != nil {
			return ManagementResult{}, err
		}
		if entry == nil {
			m.mu.Lock()
			defer m.mu.Unlock()
			if m.pendingByAlloc[c.AllocationID] != nil || m.slots[c.AllocationID] != nil {
				res.State = StateUnknown
				return res, nil
			}
			res.State = StateAbsent
			res.ProviderConfirmed = true
			return res, nil
		}
		if entry.InstanceID == "" || entry.ProjectID != c.ProjectID || entry.DesktopID != c.DesktopID ||
			entry.Incarnation != c.Incarnation || entry.OperationID == "" || entry.OperationID != c.OperationID {
			res.State = StateQuarantined
			res.ProviderConfirmed = true
			return res, nil
		}
		instanceID = entry.InstanceID
	}

	st, err := mp.Inspect(ctx, instanceID)
	if err != nil {
		return ManagementResult{}, fmt.Errorf("%w: %s: %v", ErrProviderUnconfirmed, ReasonInspectUnconfirmed, err)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ManagementResult{}, ctxErr
	}
	if m.closed {
		return ManagementResult{}, ErrBrokerDesktopManagerClosed
	}
	if m.isTerminalLocked(c.AllocationID) {
		return ManagementResult{}, ErrAllocationReleased
	}
	if hasLocal && m.allocations[c.AllocationID] != alloc {
		return ManagementResult{}, ErrStaleCommand
	}
	if origOwner != 0 {
		curSlot := m.slots[c.AllocationID]
		if curSlot == nil || curSlot.owner != origOwner || (curSlot.instanceBound && curSlot.instanceID != instanceID) {
			return ManagementResult{}, ErrStaleCommand
		}
	}

	if !st.Present {
		if m.pendingByAlloc[c.AllocationID] != nil || m.hasUnresolvedCreateSlotLocked(c.AllocationID) {
			res.State = StateUnknown
			return res, nil
		}
		res.State = StateAbsent
		res.ProviderConfirmed = true
		return res, nil
	}
	res.ProviderConfirmed = true
	res.Incarnation = st.Incarnation
	reason, ok := verifyManagementStatus(st, instanceID, c.ProjectID, c.DesktopID, c.AllocationID, c.Incarnation, c.OperationID)
	if ok {
		res.State = StateLive
		if reportHealthy {
			res.Healthy = true
		}
		return res, nil
	}
	if reason == ReasonInstanceNotRunning {
		res.State = StateStopped
		return res, nil
	}
	res.State = StateQuarantined
	return res, nil
}

func (m *BrokerDesktopManager) execDeleteManagement(ctx context.Context, c ManagementCommand) (ManagementResult, error) {
	res := ManagementResult{Incarnation: c.Incarnation, Revision: c.Revision, State: StateUnknown}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return ManagementResult{}, ErrBrokerDesktopManagerClosed
	}
	pend := m.pendingByAlloc[c.AllocationID]
	m.mu.Unlock()
	if pend != nil {
		select {
		case <-pend.ready:
		case <-ctx.Done():
			return ManagementResult{}, ctx.Err()
		}
	}

	// Capture original bound instance, owner, and unresolved-create state
	// before calling Inventory.
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return ManagementResult{}, ErrBrokerDesktopManagerClosed
	}
	boundID, isBound, inconsistent := m.boundInstanceLocked(c.AllocationID)
	if inconsistent {
		m.mu.Unlock()
		return ManagementResult{}, fmt.Errorf("%w: allocation %s has conflicting local instance bindings", ErrOperationMismatch, c.AllocationID)
	}
	alloc := m.allocations[c.AllocationID]
	slot := m.slots[c.AllocationID]
	if alloc != nil {
		if alloc.ProjectID != c.ProjectID || alloc.DesktopID != c.DesktopID {
			m.mu.Unlock()
			return ManagementResult{}, fmt.Errorf("%w: allocation %s is bound to another project or desktop", ErrCommandScope, c.AllocationID)
		}
		if alloc.OperationID != c.OperationID || alloc.Incarnation > c.Incarnation {
			m.mu.Unlock()
			return ManagementResult{}, fmt.Errorf("%w: allocation %s belongs to another operation or newer incarnation", ErrOperationMismatch, c.AllocationID)
		}
		if !alloc.deleting {
			next := *alloc
			next.deleting = true
			m.allocations[c.AllocationID] = &next
			if m.byDesktopID[alloc.DesktopID] == alloc {
				m.byDesktopID[alloc.DesktopID] = &next
			}
			alloc = &next
		}
	}
	var expectedOwner uint64
	if slot != nil {
		if slot.operationID != "" && slot.operationID != c.OperationID {
			m.mu.Unlock()
			return ManagementResult{}, fmt.Errorf("%w: slot %s belongs to another operation", ErrOperationMismatch, c.AllocationID)
		}
		expectedOwner = slot.owner
	}
	unresolved := m.pendingByAlloc[c.AllocationID] != nil || m.hasUnresolvedCreateSlotLocked(c.AllocationID)
	mp := m.cfg.ManagementProvider
	m.mu.Unlock()

	entry, err := m.managementInventoryForAlloc(ctx, c.AllocationID)
	if err != nil {
		return ManagementResult{}, err
	}
	if entry != nil {
		if entry.InstanceID == "" || entry.OperationID == "" {
			return ManagementResult{}, fmt.Errorf("%w: provider workload %s is missing immutable instance or operation identity", ErrOperationMismatch, c.AllocationID)
		}
		// Warm-manager instance continuity: if an instance A was already bound
		// to this allocation/operation, ONLY exact A may receive conditional
		// DestroyInstance. A conflicting B (even with identical labels) must
		// never become the destroy target.
		if isBound && entry.InstanceID != boundID {
			return ManagementResult{}, fmt.Errorf("%w: provider instance %s does not match bound instance %s", ErrOperationMismatch, entry.InstanceID, boundID)
		}
		if entry.ProjectID != c.ProjectID || entry.DesktopID != c.DesktopID ||
			entry.Incarnation > c.Incarnation || entry.OperationID != c.OperationID {
			return ManagementResult{}, fmt.Errorf("%w: provider workload %s carries another identity", ErrCommandScope, c.AllocationID)
		}
		expected := ManagementInstanceIdentity{
			InstanceID:   entry.InstanceID,
			AllocationID: c.AllocationID,
			DesktopID:    c.DesktopID,
			ProjectID:    c.ProjectID,
			Incarnation:  entry.Incarnation,
			OperationID:  c.OperationID,
		}
		if err := mp.DestroyInstance(ctx, entry.InstanceID, expected); err != nil {
			return ManagementResult{}, fmt.Errorf("%w: destroy: %v", ErrProviderUnconfirmed, err)
		}
		// Require fresh authoritative absence of EVERY entry for this
		// allocation after destroy; any residual entry (even with changed
		// InstanceID and OperationID) prevents confirmation.
		still, err := m.managementInventoryForAlloc(ctx, c.AllocationID)
		if err != nil {
			return ManagementResult{}, err
		}
		if still != nil {
			return ManagementResult{}, fmt.Errorf("%w: workload %s is still listed after destroy (instance %s)", ErrProviderUnconfirmed, c.AllocationID, still.InstanceID)
		}
	} else {
		// Empty inventory for c.AllocationID. Never infer absence from an
		// empty snapshot while launch remains unresolved or when a bound
		// instance A was omitted without exact-instance verification. Return
		// an error on ambiguous absence so Hub teardown never releases charges.
		if unresolved && !isBound {
			return ManagementResult{}, fmt.Errorf("%w: empty inventory cannot confirm absence of unresolved create for %s", ErrProviderUnconfirmed, c.AllocationID)
		}
		if isBound {
			st, err := mp.Inspect(ctx, boundID)
			if err != nil {
				return ManagementResult{}, fmt.Errorf("%w: %s: %v", ErrProviderUnconfirmed, ReasonInspectUnconfirmed, err)
			}
			if st.Present {
				return ManagementResult{}, fmt.Errorf("%w: bound instance %s is still present despite omission from inventory", ErrProviderUnconfirmed, boundID)
			}
		}
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ManagementResult{}, ErrBrokerDesktopManagerClosed
	}
	if m.pendingByAlloc[c.AllocationID] != nil {
		return ManagementResult{}, fmt.Errorf("%w: allocation %s has a create in flight", ErrProviderUnconfirmed, c.AllocationID)
	}
	if curSlot := m.slots[c.AllocationID]; curSlot != nil {
		if expectedOwner != 0 && curSlot.owner != expectedOwner {
			return ManagementResult{}, fmt.Errorf("%w: allocation %s was replaced before delete completed", ErrStaleCommand, c.AllocationID)
		}
		if curSlot.operationID != "" && curSlot.operationID != c.OperationID {
			return ManagementResult{}, fmt.Errorf("%w: allocation %s is held by another operation", ErrOperationMismatch, c.AllocationID)
		}
		if isBound && curSlot.instanceBound && curSlot.instanceID != boundID {
			return ManagementResult{}, fmt.Errorf("%w: allocation %s bound instance changed before delete completed", ErrOperationMismatch, c.AllocationID)
		}
	}
	if curAlloc := m.allocations[c.AllocationID]; curAlloc != nil && alloc != nil && curAlloc != alloc {
		return ManagementResult{}, fmt.Errorf("%w: allocation %s was replaced before delete completed", ErrStaleCommand, c.AllocationID)
	}

	m.tombstones[c.AllocationID] = tombstoneProviderAbsent
	if a, ok := m.allocations[c.AllocationID]; ok {
		m.markSettledLocked(a.DesktopID)
		a.released = true
		delete(m.allocations, c.AllocationID)
		if m.byDesktopID[a.DesktopID] == a {
			delete(m.byDesktopID, a.DesktopID)
		}
	}
	delete(m.quarantined, c.AllocationID)
	res.Released = m.releaseSlotLocked(c.AllocationID)
	res.State = StateAbsent
	res.ProviderConfirmed = true
	return res, nil
}

func (m *BrokerDesktopManager) reconcileManagement(ctx context.Context, expected []ExpectedAllocation) (ManagementResult, error) {
	m.reconcileMu.Lock()
	defer m.reconcileMu.Unlock()
	res := ManagementResult{Verb: VerbInventory}

	// Require at most one ExpectedAllocation per AllocationID.
	exp := make(map[string]ExpectedAllocation, len(expected))
	ids := make([]string, 0, len(expected))
	for _, e := range expected {
		if e.AllocationID == "" {
			return ManagementResult{}, fmt.Errorf("%w: expected allocation ID is required", ErrCommandScope)
		}
		if _, dup := exp[e.AllocationID]; dup {
			return ManagementResult{}, fmt.Errorf("%w: duplicate expected allocation %s", ErrOperationMismatch, e.AllocationID)
		}
		exp[e.AllocationID] = e
		ids = append(ids, e.AllocationID)
	}
	sort.Strings(ids)
	for _, id := range ids {
		l := m.allocLock(id)
		l.Lock()
		defer l.Unlock()
	}

	type inspectItem struct {
		invIndex  int
		exp       ExpectedAllocation
		entry     ManagementInventoryEntry
		slotOwner uint64
		boundID   string
		wasBound  bool
	}
	type absentCheckItem struct {
		invIndex  int
		exp       ExpectedAllocation
		boundID   string
		slotOwner uint64
	}
	var (
		toInspect     []inspectItem
		toCheckAbsent []absentCheckItem
		mp            ManagementProvider
	)

	for attempt := 0; ; attempt++ {
		m.mu.Lock()
		if m.closed {
			m.mu.Unlock()
			return ManagementResult{}, ErrBrokerDesktopManagerClosed
		}
		startSeq := m.touchSeq
		mp = m.cfg.ManagementProvider
		m.mu.Unlock()

		entries, err := mp.Inventory(ctx)
		if err != nil {
			return ManagementResult{}, fmt.Errorf("%w: %v", ErrProviderUnconfirmed, err)
		}
		byAlloc := make(map[string]ManagementInventoryEntry, len(entries))
		dup := map[string]bool{}
		for _, e := range entries {
			if _, again := byAlloc[e.AllocationID]; again {
				dup[e.AllocationID] = true
			}
			byAlloc[e.AllocationID] = e
		}

		m.mu.Lock()
		if len(dup) > 0 {
			dupIDs := make([]string, 0, len(dup))
			for id := range dup {
				m.ambiguous[id] = struct{}{}
				dupIDs = append(dupIDs, id)
			}
			m.mu.Unlock()
			sort.Strings(dupIDs)
			return ManagementResult{}, fmt.Errorf("%w: %s", ErrInventoryAmbiguous, strings.Join(dupIDs, ","))
		}
		stale := false
		for _, entry := range entries {
			if _, ok := exp[entry.AllocationID]; !ok && m.touched[entry.AllocationID] > startSeq {
				stale = true
				break
			}
		}
		if stale {
			m.mu.Unlock()
			if attempt >= reconcileMaxAttempts-1 {
				return ManagementResult{}, fmt.Errorf("%w: inventory kept changing underneath the observation", ErrProviderUnconfirmed)
			}
			continue
		}
		clear(m.ambiguous)

		res.Inventory = nil
		toInspect = nil
		toCheckAbsent = nil

		// Account first: reserve unknown running occupancy before
		// classification, without ever mutating an existing slot's bound
		// instance or operation identity from labels alone.
		for _, entry := range entries {
			if !entry.Running {
				continue
			}
			if m.slots[entry.AllocationID] == nil {
				s := m.reserveSlotLocked(entry.AllocationID, entry.ProjectID, entry.DesktopID, entry.Incarnation, slotQuarantine)
				s.operationID = entry.OperationID
				// Occupancy evidence only: instanceBound stays false.
			}
		}

		for _, e := range expected {
			// Never rewrite a terminal fence from a stale inventory expectation.
			if f, ok := m.fences[e.AllocationID]; !ok || (!f.terminal && (f.incarnation < e.Incarnation ||
				(f.incarnation == e.Incarnation && f.revision < e.Revision))) {
				m.fences[e.AllocationID] = &cmdFence{incarnation: e.Incarnation, revision: e.Revision, operationID: e.OperationID}
			}
			ie := InventoryEntry{
				AllocationID: e.AllocationID,
				DesktopID:    e.DesktopID,
				ProjectID:    e.ProjectID,
				Incarnation:  e.Incarnation,
			}
			boundID, isBound, inconsistent := m.boundInstanceLocked(e.AllocationID)
			unresolved := m.pendingByAlloc[e.AllocationID] != nil || m.hasUnresolvedCreateSlotLocked(e.AllocationID)
			entry, listed := byAlloc[e.AllocationID]

			switch {
			case inconsistent:
				ie.State = StateQuarantined
				ie.Reason = ReasonIdentityMismatch
			case e.OperationID == "":
				// Absent expected OperationID denies both adoption and
				// confirmed absence while retaining uncertain occupancy; never
				// copy observed operation_id into expected.
				if listed {
					ie.State = StateQuarantined
					ie.Incarnation = entry.Incarnation
					ie.Reason = ReasonMissingOperationID
					m.quarantineMgmtLocked(entry, ie.Reason)
				} else {
					ie.State = StateUnknown
					ie.Reason = ReasonMissingOperationID
				}
			case !listed:
				// Check local unresolved-create uncertainty independently of
				// the supplied OperationID before asserting absence.
				if unresolved {
					ie.State = StateUnknown
					ie.Reason = ReasonInspectUnconfirmed
				} else if isBound {
					// Bound instance A was omitted from Inventory: withhold
					// StateAbsent until exact-instance Inspect(A) confirms
					// absence outside m.mu.
					ie.State = StateUnknown
					ie.Reason = ReasonInspectUnconfirmed
					var owner uint64
					if s := m.slots[e.AllocationID]; s != nil {
						owner = s.owner
					}
					toCheckAbsent = append(toCheckAbsent, absentCheckItem{
						invIndex:  len(res.Inventory),
						exp:       e,
						boundID:   boundID,
						slotOwner: owner,
					})
				} else {
					ie.State = StateAbsent
					if e.Deleting {
						m.tombstones[e.AllocationID] = tombstoneProviderAbsent
					}
				}
			case isBound && entry.InstanceID != boundID:
				// Warm-manager instance continuity: a distinct instance B
				// (even with identical logical labels and even if stopped)
				// must never overwrite bound A, be published live, or drop the
				// slot's uncertain occupancy.
				ie.State = StateQuarantined
				ie.Incarnation = entry.Incarnation
				ie.Reason = ReasonIdentityMismatch
				m.quarantineMgmtLocked(entry, ie.Reason)
			case entry.InstanceID == "" || entry.OperationID == "" ||
				entry.DesktopID != e.DesktopID || entry.ProjectID != e.ProjectID ||
				entry.Incarnation > e.Incarnation || entry.OperationID != e.OperationID:
				reason := ReasonIdentityMismatch
				if entry.OperationID == "" {
					reason = ReasonMissingOperationID
				}
				if m.localOwnerMatchesMgmtLocked(entry) {
					ie.State = StateUnknown
					ie.Incarnation = entry.Incarnation
					ie.Reason = ReasonConflictingHubRecord
				} else {
					ie.State = StateQuarantined
					ie.Incarnation = entry.Incarnation
					ie.Reason = reason
					m.quarantineMgmtLocked(entry, ie.Reason)
				}
			case m.isTerminalLocked(e.AllocationID) && !e.Deleting:
				// Zombie workload after terminal cleanup: never revive, never
				// adopt, retain occupancy in quarantine.
				ie.State = StateQuarantined
				ie.Incarnation = entry.Incarnation
				ie.Reason = ReasonIdentityMismatch
				m.quarantineMgmtLocked(entry, ie.Reason)
			case !entry.Running:
				ie.State = StateStopped
				ie.Incarnation = entry.Incarnation
				if e.Deleting {
					m.tombstones[e.AllocationID] = tombstoneCancelled
				}
			default:
				// Running and identity matches (including bound instance if
				// set): withhold StateLive until exact-instance Inspect
				// succeeds outside m.mu (both warm and cold paths).
				ie.State = StateUnknown
				ie.Incarnation = entry.Incarnation
				if e.Deleting {
					m.tombstones[e.AllocationID] = tombstoneCancelled
				}
				var owner uint64
				if s := m.slots[e.AllocationID]; s != nil {
					owner = s.owner
				}
				toInspect = append(toInspect, inspectItem{
					invIndex:  len(res.Inventory),
					exp:       e,
					entry:     entry,
					slotOwner: owner,
					boundID:   boundID,
					wasBound:  isBound,
				})
			}
			res.Inventory = append(res.Inventory, ie)
		}

		for _, entry := range entries {
			id := entry.AllocationID
			if _, ok := exp[id]; ok {
				continue
			}
			if _, ok := m.allocations[id]; ok {
				continue
			}
			if m.ownsInFlightMgmtLocked(entry) {
				continue
			}
			m.quarantineMgmtLocked(entry, ReasonUnattributedWorkload)
			res.Inventory = append(res.Inventory, InventoryEntry{
				AllocationID: id,
				DesktopID:    entry.DesktopID,
				ProjectID:    entry.ProjectID,
				Incarnation:  entry.Incarnation,
				State:        StateQuarantined,
				Reason:       ReasonUnattributedWorkload,
			})
		}

		m.mu.Unlock()
		break
	}

	// Exact-instance absence verification outside m.mu for any bound instance A
	// omitted from Inventory. Present, errored, contradictory, or unsettled
	// evidence cannot yield confirmed StateAbsent.
	for _, item := range toCheckAbsent {
		st, err := mp.Inspect(ctx, item.boundID)
		m.mu.Lock()
		if ctx.Err() != nil || m.closed {
			m.mu.Unlock()
			if ctx.Err() != nil {
				return ManagementResult{}, ctx.Err()
			}
			return ManagementResult{}, ErrBrokerDesktopManagerClosed
		}
		id := item.exp.AllocationID
		curSlot := m.slots[id]
		curBoundID, curIsBound, curInconsistent := m.boundInstanceLocked(id)
		if err != nil || curInconsistent ||
			m.pendingByAlloc[id] != nil || m.hasUnresolvedCreateSlotLocked(id) ||
			(item.slotOwner != 0 && (curSlot == nil || curSlot.owner != item.slotOwner)) ||
			(curIsBound && curBoundID != item.boundID) {
			res.Inventory[item.invIndex].State = StateUnknown
			res.Inventory[item.invIndex].Reason = ReasonInspectUnconfirmed
			m.mu.Unlock()
			continue
		}
		if st.Present {
			res.Inventory[item.invIndex].State = StateQuarantined
			res.Inventory[item.invIndex].Reason = ReasonInspectUnconfirmed
			m.mu.Unlock()
			continue
		}
		// Exact bound instance A is confirmed absent. For a live non-deleting
		// allocation, reporting StateAbsent lets the Hub mark the desktop Lost
		// while this broker conservatively keeps its local slot held until an
		// explicit authorized Delete confirms cleanup.
		res.Inventory[item.invIndex].State = StateAbsent
		res.Inventory[item.invIndex].Reason = ""
		if item.exp.Deleting {
			m.tombstones[id] = tombstoneProviderAbsent
		}
		m.mu.Unlock()
	}

	// Exact-instance Inspect outside m.mu for every running attributed entry.
	for _, item := range toInspect {
		st, err := mp.Inspect(ctx, item.entry.InstanceID)
		m.mu.Lock()
		if ctx.Err() != nil || m.closed {
			m.mu.Unlock()
			if ctx.Err() != nil {
				return ManagementResult{}, ctx.Err()
			}
			return ManagementResult{}, ErrBrokerDesktopManagerClosed
		}
		id := item.exp.AllocationID
		curSlot := m.slots[id]
		curBoundID, curIsBound, curInconsistent := m.boundInstanceLocked(id)
		// Recheck slot owner, instance binding, and terminal state before
		// adopting or publishing StateLive.
		if item.slotOwner != 0 && (curSlot == nil || curSlot.owner != item.slotOwner) {
			res.Inventory[item.invIndex].State = StateUnknown
			res.Inventory[item.invIndex].Reason = ReasonInspectUnconfirmed
			m.mu.Unlock()
			continue
		}
		if curInconsistent || (curIsBound && curBoundID != item.entry.InstanceID) || (item.wasBound && item.boundID != item.entry.InstanceID) {
			res.Inventory[item.invIndex].State = StateQuarantined
			res.Inventory[item.invIndex].Reason = ReasonIdentityMismatch
			m.quarantineMgmtLocked(item.entry, ReasonIdentityMismatch)
			m.mu.Unlock()
			continue
		}
		if !item.exp.Deleting && m.isTerminalLocked(id) {
			res.Inventory[item.invIndex].State = StateQuarantined
			res.Inventory[item.invIndex].Reason = ReasonIdentityMismatch
			m.quarantineMgmtLocked(item.entry, ReasonIdentityMismatch)
			m.mu.Unlock()
			continue
		}
		if err != nil {
			res.Inventory[item.invIndex].State = StateQuarantined
			res.Inventory[item.invIndex].Reason = ReasonInspectUnconfirmed
			m.quarantineMgmtLocked(item.entry, ReasonInspectUnconfirmed)
			m.mu.Unlock()
			continue
		}
		reason, ok := verifyManagementStatus(st, item.entry.InstanceID, item.exp.ProjectID, item.exp.DesktopID, id, item.entry.Incarnation, item.exp.OperationID)
		if !ok {
			if reason == ReasonInstanceNotRunning {
				res.Inventory[item.invIndex].State = StateStopped
				res.Inventory[item.invIndex].Reason = ""
			} else {
				res.Inventory[item.invIndex].State = StateQuarantined
				res.Inventory[item.invIndex].Reason = reason
				m.quarantineMgmtLocked(item.entry, reason)
			}
			m.mu.Unlock()
			continue
		}

		// Exact-instance inspection confirmed full identity + non-root
		// interactive app running against protected display.
		if !item.exp.Deleting && item.entry.Incarnation == item.exp.Incarnation {
			if m.allocations[id] == nil && m.pendingByAlloc[id] == nil {
				s := m.ensureSlotLocked(id, item.exp.ProjectID, item.exp.DesktopID, item.entry.Incarnation, slotLive)
				if berr := bindSlotInstanceLocked(s, item.entry.InstanceID); berr != nil {
					res.Inventory[item.invIndex].State = StateQuarantined
					res.Inventory[item.invIndex].Reason = ReasonIdentityMismatch
					m.quarantineMgmtLocked(item.entry, ReasonIdentityMismatch)
					m.mu.Unlock()
					continue
				}
				s.operationID = item.exp.OperationID
				s.createUnresolved = false
				alloc := &BrokerAllocation{
					AllocationID: id,
					DesktopID:    item.exp.DesktopID,
					BrokerID:     m.cfg.BrokerID,
					TargetID:     m.cfg.TargetID,
					Mux:          nil,
					ProjectID:    item.exp.ProjectID,
					Incarnation:  item.entry.Incarnation,
					OperationID:  item.exp.OperationID,
					InstanceID:   item.entry.InstanceID,
					Name:         item.exp.Name,
				}
				spec := CreateSpec{
					OperationID:  item.exp.OperationID,
					AllocationID: id,
					Incarnation:  item.entry.Incarnation,
					ProjectID:    item.exp.ProjectID,
					DesktopID:    item.exp.DesktopID,
					Name:         item.exp.Name,
					SessionGen:   item.exp.SessionGen,
					ControlGen:   item.exp.ControlGen,
					Revision:     item.exp.Revision,
				}
				delete(m.quarantined, id)
				m.allocations[id] = alloc
				m.byDesktopID[item.exp.DesktopID] = alloc
				m.ops[item.exp.OperationID] = &opRecord{spec: spec}
				m.allocOps[id] = item.exp.OperationID
				m.touchLocked(id)
			}
		}
		res.Inventory[item.invIndex].State = StateLive
		res.Inventory[item.invIndex].Incarnation = st.Incarnation
		res.Inventory[item.invIndex].Reason = ""
		m.mu.Unlock()
	}

	m.mu.Lock()
	m.reconciled = true
	m.mu.Unlock()
	res.ProviderConfirmed = true
	return res, nil
}

// hasUnresolvedCreateSlotLocked reports whether allocationID holds an
// unsettled Create slot (in-flight or uncertain), independently of any
// caller-supplied OperationID. m.mu must be held.
func (m *BrokerDesktopManager) hasUnresolvedCreateSlotLocked(allocationID string) bool {
	s := m.slots[allocationID]
	if s == nil {
		return false
	}
	return s.kind == slotPending || s.createUnresolved
}

func (m *BrokerDesktopManager) localOwnerMatchesMgmtLocked(entry ManagementInventoryEntry) bool {
	if a, ok := m.allocations[entry.AllocationID]; ok {
		return a.ProjectID == entry.ProjectID && a.DesktopID == entry.DesktopID && a.OperationID == entry.OperationID &&
			(a.InstanceID == "" || a.InstanceID == entry.InstanceID)
	}
	return m.ownsInFlightMgmtLocked(entry)
}

func (m *BrokerDesktopManager) ownsInFlightMgmtLocked(entry ManagementInventoryEntry) bool {
	p := m.pendingByAlloc[entry.AllocationID]
	if p == nil {
		return false
	}
	return p.spec.ProjectID == entry.ProjectID &&
		p.spec.DesktopID == entry.DesktopID &&
		p.spec.Incarnation == entry.Incarnation &&
		p.spec.OperationID == entry.OperationID
}

// quarantineMgmtLocked records occupancy evidence for an unattributed or
// conflicting workload. It never sets or replaces launch authority on an
// existing slot, and never drops an already-bound or unresolved slot even when
// a conflicting replacement is observed stopped. m.mu must be held.
func (m *BrokerDesktopManager) quarantineMgmtLocked(entry ManagementInventoryEntry, reason string) {
	id := entry.AllocationID
	q, ok := m.quarantined[id]
	if !ok {
		q = &quarantinedAllocation{}
		m.quarantined[id] = q
	}
	q.entry = ProviderEntry{
		AllocationID: entry.AllocationID,
		DesktopID:    entry.DesktopID,
		ProjectID:    entry.ProjectID,
		Incarnation:  entry.Incarnation,
		Name:         entry.Name,
		Running:      entry.Running,
	}
	q.operationID = entry.OperationID
	q.instanceID = entry.InstanceID
	q.reason = reason

	held := m.slots[id]
	switch {
	case entry.Running && held == nil:
		s := m.reserveSlotLocked(id, entry.ProjectID, entry.DesktopID, entry.Incarnation, slotQuarantine)
		s.operationID = entry.OperationID
		// Occupancy evidence only: instanceBound stays false.
	case !entry.Running && held != nil && held.kind == slotQuarantine &&
		!held.instanceBound && !held.createUnresolved &&
		held.projectID == entry.ProjectID && held.desktopID == entry.DesktopID &&
		held.operationID == entry.OperationID:
		delete(m.slots, id)
		m.touchLocked(id)
	}
}
