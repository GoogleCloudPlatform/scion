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
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// Management errors. Each is a definitive refusal: the command had no effect.
var (
	// ErrCommandUnauthenticated: the command's signature or freshness failed.
	ErrCommandUnauthenticated = errors.New("desktop management command is not authenticated")
	// ErrCommandScope: the command names another broker, or a project or
	// desktop other than the one the allocation is bound to.
	ErrCommandScope = errors.New("desktop management command is outside this broker's scope")
	// ErrStaleCommand: a later (incarnation, revision) was already accepted
	// for the allocation.
	ErrStaleCommand = errors.New("desktop management command is stale")
	// ErrMediaVerbRejected: the management channel carries no media.
	ErrMediaVerbRejected = errors.New("the desktop management channel carries no media or participant verbs")
	// ErrUnknownVerb: not one of the eight management verbs.
	ErrUnknownVerb = errors.New("unknown desktop management verb")
	// ErrReconciliationRequired: provider inventory has not been reconciled
	// since this process started, so nothing is admitted yet.
	ErrReconciliationRequired = errors.New("provider inventory must be reconciled before desktop admission")
	// ErrProviderUnconfirmed: the provider's own inventory could not confirm
	// the outcome. Nothing is assumed; the caller retries.
	ErrProviderUnconfirmed = errors.New("isolated provider could not confirm the outcome")
	// ErrNotStopped: Start requires a stopped allocation.
	ErrNotStopped = errors.New("desktop allocation is not stopped")
	// ErrNotRunning: the verb requires a running allocation.
	ErrNotRunning = errors.New("desktop allocation is not running")
	// ErrCreateRefusedBeforeStart: the management provider definitively refused
	// Create before dispatching or starting any workload. Only this error
	// permits releasing the pending capacity claim immediately.
	ErrCreateRefusedBeforeStart = errors.New("desktop management provider refused create before start")
)

// ManagementVerb is one Hub-to-broker lifecycle command.
type ManagementVerb string

// The complete management verb set. Anything else, in particular any frame,
// input, capture, viewer, participant or credential verb, is refused.
const (
	VerbCreate    ManagementVerb = "create"
	VerbInspect   ManagementVerb = "inspect"
	VerbHealth    ManagementVerb = "health"
	VerbInventory ManagementVerb = "inventory"
	VerbStop      ManagementVerb = "stop"
	VerbStart     ManagementVerb = "start"
	VerbRestart   ManagementVerb = "restart"
	VerbDelete    ManagementVerb = "delete"
)

var mediaVerbs = map[string]bool{
	"frame": true, "frames": true, "capture": true, "stream": true, "input": true, "watch": true,
	"take": true, "pass": true, "pause": true, "viewer": true, "viewers": true, "media": true,
	"credential": true, "credentials": true, "participant": true, "participants": true,
	"roster": true, "control": true, "screenshot": true, "record": true,
}

func (v ManagementVerb) mutating() bool {
	switch v {
	case VerbCreate, VerbStop, VerbStart, VerbRestart, VerbDelete:
		return true
	}
	return false
}

// Provider is an isolated desktop provider's authoritative inventory and
// lifecycle. Its inventory, never a label, a name or this process's memory,
// is what proves a workload present or absent.
type Provider interface {
	// Inventory lists every workload the provider holds. An error means the
	// provider could not answer, which proves nothing.
	Inventory(ctx context.Context) ([]ProviderEntry, error)
	Stop(ctx context.Context, allocationID string) error
	// Start resumes the workload as run incarnation and records that
	// incarnation on it, so a later inventory describes the run the Hub
	// committed.
	Start(ctx context.Context, allocationID string, incarnation int64) error
	Destroy(ctx context.Context, allocationID string) error
}

// ProviderEntry is one workload as the provider describes it. The identity
// fields are provider-recorded labels: they are evidence for the Hub to
// compare against its own record, never authority to adopt or delete.
type ProviderEntry struct {
	AllocationID string
	DesktopID    string
	ProjectID    string
	Incarnation  int64
	Name         string
	Running      bool
}

// ExpectedAllocation is the Hub's durable record of one allocation assigned to
// this broker, supplied with an inventory command.
type ExpectedAllocation struct {
	AllocationID string `json:"allocation_id"`
	DesktopID    string `json:"desktop_id"`
	ProjectID    string `json:"project_id"`
	Incarnation  int64  `json:"incarnation"`
	Revision     int64  `json:"revision"`
	OperationID  string `json:"operation_id,omitempty"`
	Name         string `json:"name,omitempty"`
	SessionGen   int64  `json:"session_generation,omitempty"`
	ControlGen   int64  `json:"control_generation,omitempty"`
	// Deleting marks an allocation the Hub has decided to delete.
	Deleting bool `json:"deleting,omitempty"`
}

// ManagementCommand is one authenticated Hub-to-broker lifecycle command.
type ManagementCommand struct {
	Verb         ManagementVerb       `json:"verb"`
	BrokerID     string               `json:"broker_id"`
	ProjectID    string               `json:"project_id,omitempty"`
	DesktopID    string               `json:"desktop_id,omitempty"`
	AllocationID string               `json:"allocation_id,omitempty"`
	Incarnation  int64                `json:"incarnation,omitempty"`
	Revision     int64                `json:"revision,omitempty"`
	OperationID  string               `json:"operation_id,omitempty"`
	Launch       *CreateSpec          `json:"launch,omitempty"`
	Expected     []ExpectedAllocation `json:"expected,omitempty"`
	IssuedAt     time.Time            `json:"issued_at"`
	MAC          []byte               `json:"mac,omitempty"`
}

func (c ManagementCommand) effectiveOperationID() string {
	if c.Verb == VerbCreate && c.Launch != nil {
		return c.Launch.OperationID
	}
	return c.OperationID
}

func (c ManagementCommand) macInput() []byte {
	c.MAC = nil
	b, _ := json.Marshal(c)
	return b
}

// SignManagementCommand returns c authenticated with the broker's management
// key. The Hub holds one key per broker.
func SignManagementCommand(key []byte, c ManagementCommand) ManagementCommand {
	h := hmac.New(sha256.New, key)
	h.Write(c.macInput())
	c.MAC = h.Sum(nil)
	return c
}

func verifyManagementCommand(key []byte, c ManagementCommand) bool {
	if len(key) == 0 || len(c.MAC) == 0 {
		return false
	}
	h := hmac.New(sha256.New, key)
	h.Write(c.macInput())
	return hmac.Equal(h.Sum(nil), c.MAC)
}

// Observed allocation states.
const (
	StateLive        = "live"
	StateStopped     = "stopped"
	StateAbsent      = "absent"
	StateUnknown     = "unknown"
	StateQuarantined = "quarantined"
)

// InventoryEntry is one allocation in an inventory answer.
type InventoryEntry struct {
	AllocationID string `json:"allocation_id"`
	DesktopID    string `json:"desktop_id,omitempty"`
	ProjectID    string `json:"project_id,omitempty"`
	Incarnation  int64  `json:"incarnation,omitempty"`
	State        string `json:"state"`
	// Reason explains a quarantine.
	Reason string `json:"reason,omitempty"`
}

// ManagementResult is the broker's answer to one command.
type ManagementResult struct {
	Verb         ManagementVerb `json:"verb"`
	AllocationID string         `json:"allocation_id,omitempty"`
	Incarnation  int64          `json:"incarnation,omitempty"`
	Revision     int64          `json:"revision,omitempty"`
	State        string         `json:"state,omitempty"`
	// ProviderConfirmed is true only when the isolated provider's own answer
	// (not this process's memory) established State.
	ProviderConfirmed bool `json:"provider_confirmed,omitempty"`
	Healthy           bool `json:"healthy,omitempty"`
	// Released is true for the single command that released the broker's
	// capacity slot for a delete.
	Released  bool             `json:"released,omitempty"`
	Inventory []InventoryEntry `json:"inventory,omitempty"`
}

type quarantinedAllocation struct {
	entry       ProviderEntry
	operationID string
	instanceID  string
	reason      string
}

// cmdFence is the last accepted mutating command for one allocation.
type cmdFence struct {
	incarnation int64
	revision    int64
	verb        ManagementVerb
	operationID string
	result      *ManagementResult
	terminal    bool
}

// ManagementEndpoint is the broker's authenticated management surface. It
// verifies a command's signature, freshness and broker scope, refuses every
// non-lifecycle verb, and hands the command to the manager.
type ManagementEndpoint struct {
	mgr      *BrokerDesktopManager
	brokerID string
	key      []byte
	now      func() time.Time
	maxSkew  time.Duration
}

// NewManagementEndpoint binds a manager to its broker identity and the
// management key shared with the Hub.
func NewManagementEndpoint(mgr *BrokerDesktopManager, brokerID string, key []byte) *ManagementEndpoint {
	return &ManagementEndpoint{mgr: mgr, brokerID: brokerID, key: append([]byte(nil), key...), now: time.Now, maxSkew: 2 * time.Minute}
}

// Execute authenticates, scopes and runs c.
func (e *ManagementEndpoint) Execute(ctx context.Context, c ManagementCommand) (ManagementResult, error) {
	if !verifyManagementCommand(e.key, c) {
		return ManagementResult{}, ErrCommandUnauthenticated
	}
	if d := e.now().Sub(c.IssuedAt); d > e.maxSkew || d < -e.maxSkew {
		return ManagementResult{}, fmt.Errorf("%w: command is outside the freshness window", ErrCommandUnauthenticated)
	}
	if c.BrokerID != e.brokerID {
		return ManagementResult{}, fmt.Errorf("%w: command is for broker %q", ErrCommandScope, c.BrokerID)
	}
	switch c.Verb {
	case VerbCreate, VerbInspect, VerbHealth, VerbInventory, VerbStop, VerbStart, VerbRestart, VerbDelete:
	default:
		if mediaVerbs[string(c.Verb)] {
			return ManagementResult{}, ErrMediaVerbRejected
		}
		return ManagementResult{}, fmt.Errorf("%w: %q", ErrUnknownVerb, c.Verb)
	}
	return e.mgr.Execute(ctx, c)
}

func (m *BrokerDesktopManager) allocLock(id string) *sync.Mutex {
	m.mu.Lock()
	defer m.mu.Unlock()
	l, ok := m.allocLocks[id]
	if !ok {
		l = &sync.Mutex{}
		m.allocLocks[id] = l
	}
	return l
}

// Reconciled reports whether admission is open: always true without a
// provider, and true with one only after a successful Reconcile.
func (m *BrokerDesktopManager) Reconciled() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.reconciled
}

// Quarantined lists allocation IDs the provider holds that the Hub has not
// attributed. They keep their capacity and are never deleted by label.
func (m *BrokerDesktopManager) Quarantined() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, 0, len(m.quarantined))
	for id := range m.quarantined {
		out = append(out, id)
	}
	return out
}

// Execute runs an already authenticated command. Mutating commands for one
// allocation are serialized and ordered by (incarnation, revision): an older
// pair is refused, an exact repeat returns the first answer without a second
// effect.
func (m *BrokerDesktopManager) Execute(ctx context.Context, c ManagementCommand) (ManagementResult, error) {
	if m.configErr != nil {
		return ManagementResult{}, m.configErr
	}
	if c.Verb == VerbInventory {
		if c.OperationID != "" {
			return ManagementResult{}, fmt.Errorf("%w: inventory command must not carry top-level operation_id", ErrOperationMismatch)
		}
		return m.reconcile(ctx, c.Expected)
	}
	if c.AllocationID == "" {
		return ManagementResult{}, fmt.Errorf("%w: allocation ID is required", ErrCommandScope)
	}
	if c.Verb == VerbCreate {
		if c.OperationID != "" {
			return ManagementResult{}, fmt.Errorf("%w: create command must carry operation_id only in launch", ErrOperationMismatch)
		}
		if c.Launch == nil || !c.Launch.valid() ||
			c.Launch.AllocationID != c.AllocationID || c.Launch.ProjectID != c.ProjectID ||
			c.Launch.DesktopID != c.DesktopID || c.Launch.Incarnation != c.Incarnation {
			return ManagementResult{}, fmt.Errorf("%w: create launch does not match the command", ErrOperationMismatch)
		}
	}
	if m.managementOnly() {
		switch c.Verb {
		case VerbStop, VerbStart, VerbRestart:
			return ManagementResult{}, fmt.Errorf("%w: %s is not supported in management-only mode", ErrManagementOnlyUnsupported, c.Verb)
		case VerbInspect, VerbHealth, VerbDelete:
			if c.OperationID == "" {
				return ManagementResult{}, fmt.Errorf("%w: %s requires operation_id in management-only mode", ErrOperationMismatch, c.Verb)
			}
		}
	}
	lock := m.allocLock(c.AllocationID)
	lock.Lock()
	defer lock.Unlock()

	if err := m.checkScope(c); err != nil {
		return ManagementResult{}, err
	}
	if c.Verb.mutating() {
		replay, err := m.checkFence(c)
		if err != nil {
			return ManagementResult{}, err
		}
		if replay != nil {
			return *replay, nil
		}
	}
	var (
		res ManagementResult
		err error
	)
	switch c.Verb {
	case VerbCreate:
		res, err = m.execCreate(ctx, c)
	case VerbInspect:
		if m.managementOnly() {
			res, err = m.execInspectManagement(ctx, c)
		} else {
			res, err = m.execInspect(ctx, c)
		}
	case VerbHealth:
		if m.managementOnly() {
			res, err = m.execHealthManagement(ctx, c)
		} else {
			res, err = m.execHealth(c)
		}
	case VerbStop:
		res, err = m.execStop(ctx, c)
	case VerbStart:
		res, err = m.execStart(ctx, c)
	case VerbRestart:
		res, err = m.execRestart(ctx, c)
	case VerbDelete:
		if m.managementOnly() {
			res, err = m.execDeleteManagement(ctx, c)
		} else {
			res, err = m.execDelete(ctx, c)
		}
	}
	if err != nil {
		return ManagementResult{}, err
	}
	res.Verb, res.AllocationID = c.Verb, c.AllocationID
	if c.Verb.mutating() {
		m.advanceFence(c, res)
	}
	return res, nil
}

// checkScope refuses a command whose project, desktop or operation differs
// from the record this broker holds for the allocation.
func (m *BrokerDesktopManager) checkScope(c ManagementCommand) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	opID := c.effectiveOperationID()
	if a, ok := m.allocations[c.AllocationID]; ok {
		if a.ProjectID != c.ProjectID || a.DesktopID != c.DesktopID {
			return fmt.Errorf("%w: allocation %s is bound to another project or desktop", ErrCommandScope, c.AllocationID)
		}
		if (m.managementOnly() || (a.OperationID != "" && opID != "")) && a.OperationID != opID {
			return fmt.Errorf("%w: allocation %s is bound to another operation", ErrOperationMismatch, c.AllocationID)
		}
	}
	if _, ok := m.ambiguous[c.AllocationID]; ok {
		return fmt.Errorf("%w: allocation %s", ErrInventoryAmbiguous, c.AllocationID)
	}
	if q, ok := m.quarantined[c.AllocationID]; ok {
		if q.entry.ProjectID != c.ProjectID || q.entry.DesktopID != c.DesktopID {
			return fmt.Errorf("%w: allocation %s is quarantined under another identity", ErrCommandScope, c.AllocationID)
		}
		if m.managementOnly() && q.operationID != "" && opID != "" && q.operationID != opID {
			return fmt.Errorf("%w: allocation %s is quarantined under another operation", ErrOperationMismatch, c.AllocationID)
		}
	}
	return nil
}

func (m *BrokerDesktopManager) checkFence(c ManagementCommand) (*ManagementResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, gone := m.tombstones[c.AllocationID]; gone && c.Verb != VerbDelete {
		return nil, ErrAllocationReleased
	}
	f, ok := m.fences[c.AllocationID]
	if !ok {
		return nil, nil
	}
	opID := c.effectiveOperationID()
	if f.terminal {
		if c.Verb == VerbDelete && f.result != nil {
			if (f.operationID != "" || opID != "") && f.operationID != opID {
				return nil, fmt.Errorf("%w: terminal delete carried operation %q, got %q", ErrOperationMismatch, f.operationID, opID)
			}
			r := *f.result
			r.Released = false
			return &r, nil
		}
		return nil, ErrAllocationReleased
	}
	switch {
	case c.Incarnation < f.incarnation:
		return nil, fmt.Errorf("%w: incarnation %d is older than %d", ErrStaleCommand, c.Incarnation, f.incarnation)
	case c.Verb == VerbDelete:
		return nil, nil
	case c.Revision < f.revision:
		return nil, fmt.Errorf("%w: revision %d is older than %d", ErrStaleCommand, c.Revision, f.revision)
	case c.Incarnation == f.incarnation && c.Revision == f.revision && f.verb != "":
		if f.verb != c.Verb {
			return nil, fmt.Errorf("%w: revision %d already carried %s", ErrStaleCommand, c.Revision, f.verb)
		}
		if (f.operationID != "" || opID != "") && f.operationID != opID {
			return nil, fmt.Errorf("%w: revision %d already carried operation %q", ErrOperationMismatch, c.Revision, f.operationID)
		}
		if m.managementOnly() && c.Verb == VerbCreate {
			// Management-only mode never returns historical Create success as
			// current liveness: fall through to exact-instance Inspect.
			return nil, nil
		}
		r := *f.result
		return &r, nil
	}
	return nil, nil
}

func (m *BrokerDesktopManager) advanceFence(c ManagementCommand, res ManagementResult) {
	m.mu.Lock()
	defer m.mu.Unlock()
	f := &cmdFence{
		incarnation: c.Incarnation,
		revision:    c.Revision,
		verb:        c.Verb,
		operationID: c.effectiveOperationID(),
		result:      &res,
		terminal:    c.Verb == VerbDelete,
	}
	if old, ok := m.fences[c.AllocationID]; ok && old.incarnation > f.incarnation {
		f.incarnation = old.incarnation
	}
	m.fences[c.AllocationID] = f
}

func (m *BrokerDesktopManager) execCreate(ctx context.Context, c ManagementCommand) (ManagementResult, error) {
	spec := c.Launch
	if spec == nil || spec.AllocationID != c.AllocationID || spec.ProjectID != c.ProjectID ||
		spec.DesktopID != c.DesktopID || spec.Incarnation != c.Incarnation {
		return ManagementResult{}, fmt.Errorf("%w: create launch does not match the command", ErrOperationMismatch)
	}
	alloc, err := m.create(ctx, *spec, false)
	if err != nil {
		return ManagementResult{}, err
	}
	return ManagementResult{
		Incarnation:       alloc.Incarnation,
		Revision:          c.Revision,
		State:             StateLive,
		ProviderConfirmed: m.managementOnly(),
	}, nil
}

// providerEntry finds allocationID in the provider's own inventory.
func (m *BrokerDesktopManager) providerEntry(ctx context.Context, allocationID string) (*ProviderEntry, error) {
	entries, err := m.cfg.Provider.Inventory(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrProviderUnconfirmed, err)
	}
	for i := range entries {
		if entries[i].AllocationID == allocationID {
			return &entries[i], nil
		}
	}
	return nil, nil
}

func (m *BrokerDesktopManager) execInspect(ctx context.Context, c ManagementCommand) (ManagementResult, error) {
	res := ManagementResult{Incarnation: c.Incarnation, Revision: c.Revision}
	if m.cfg.Provider != nil {
		e, err := m.providerEntry(ctx, c.AllocationID)
		if err != nil {
			return ManagementResult{}, err
		}
		res.ProviderConfirmed = true
		switch {
		case e == nil:
			res.State = StateAbsent
		case m.isQuarantined(c.AllocationID):
			res.State, res.Incarnation = StateQuarantined, e.Incarnation
		case e.Running:
			res.State, res.Incarnation = StateLive, e.Incarnation
		default:
			res.State, res.Incarnation = StateStopped, e.Incarnation
		}
		return res, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if a, ok := m.allocations[c.AllocationID]; ok {
		res.Incarnation = a.Incarnation
		res.State = StateLive
		if a.stopped {
			res.State = StateStopped
		}
		return res, nil
	}
	res.State = StateUnknown
	if t, ok := m.tombstones[c.AllocationID]; ok && (t == tombstoneReleased || t == tombstoneProviderAbsent) {
		res.State = StateAbsent
	}
	return res, nil
}

func (m *BrokerDesktopManager) isQuarantined(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.quarantined[id]
	return ok
}

func (m *BrokerDesktopManager) execHealth(c ManagementCommand) (ManagementResult, error) {
	m.mu.Lock()
	a, ok := m.allocations[c.AllocationID]
	m.mu.Unlock()
	res := ManagementResult{Incarnation: c.Incarnation, Revision: c.Revision, State: StateUnknown}
	if !ok {
		return res, nil
	}
	res.Incarnation = a.Incarnation
	if a.stopped || a.Mux == nil {
		res.State = StateStopped
		return res, nil
	}
	res.State = StateLive
	st := a.Mux.Status()
	res.Healthy = st.CaptureHealthy && !st.CaptureStalled
	return res, nil
}

// stopAllocation ends the run: the multiplexer closes first (input blocked,
// streams closed), then the provider stops execution. The slot is released
// only after the provider confirms.
func (m *BrokerDesktopManager) stopAllocation(ctx context.Context, id string) (*BrokerAllocation, error) {
	m.mu.Lock()
	cur, ok := m.allocations[id]
	if !ok || cur.deleting {
		m.mu.Unlock()
		return nil, ErrAllocationNotFound
	}
	holder := m.slots[id]
	if cur.stopped && holder == nil {
		m.mu.Unlock()
		return cur, nil
	}
	var owner uint64
	if holder != nil {
		owner = holder.owner
	}
	next := *cur
	next.stopped, next.Mux = true, nil
	m.allocations[id] = &next
	if m.byDesktopID[cur.DesktopID] == cur {
		m.byDesktopID[cur.DesktopID] = &next
	}
	m.mu.Unlock()
	if cur.Mux != nil {
		_ = cur.Mux.Close()
	}
	if m.cfg.Provider != nil {
		if err := m.cfg.Provider.Stop(ctx, id); err != nil {
			return nil, fmt.Errorf("%w: stop: %v", ErrProviderUnconfirmed, err)
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.allocations[id] == &next && owner != 0 {
		m.relinquishSlotLocked(id, owner)
	}
	return &next, nil
}

func (m *BrokerDesktopManager) execStop(ctx context.Context, c ManagementCommand) (ManagementResult, error) {
	a, err := m.stopAllocation(ctx, c.AllocationID)
	if err != nil {
		return ManagementResult{}, err
	}
	return ManagementResult{Incarnation: a.Incarnation, Revision: c.Revision, State: StateStopped, ProviderConfirmed: m.cfg.Provider != nil}, nil
}

// startAllocation rotates the run identity: a stopped allocation restarts as
// the strictly newer incarnation with a fresh capture source and multiplexer.
// It re-checks capacity, so a Start can be refused while a Stop was not.
func (m *BrokerDesktopManager) startAllocation(ctx context.Context, c ManagementCommand) (*BrokerAllocation, error) {
	spec := c.Launch
	if spec == nil || spec.AllocationID != c.AllocationID || spec.ProjectID != c.ProjectID ||
		spec.DesktopID != c.DesktopID || spec.Incarnation != c.Incarnation {
		return nil, fmt.Errorf("%w: start launch does not match the command", ErrOperationMismatch)
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, ErrBrokerDesktopManagerClosed
	}
	if !m.reconciled {
		m.mu.Unlock()
		return nil, ErrReconciliationRequired
	}
	if m.draining {
		// A start takes capacity back: it is a new placement, refused while
		// the operator drains the broker. Stop and delete are not.
		m.mu.Unlock()
		return nil, fmt.Errorf("%w (broker=%s)", ErrBrokerDraining, m.cfg.BrokerID)
	}
	if err := m.checkEligibilityLocked(); err != nil {
		m.mu.Unlock()
		return nil, err
	}
	cur, ok := m.allocations[c.AllocationID]
	if !ok || !cur.stopped || cur.deleting {
		m.mu.Unlock()
		return nil, ErrNotStopped
	}
	if c.Incarnation <= cur.Incarnation {
		m.mu.Unlock()
		return nil, fmt.Errorf("%w: start must rotate the incarnation past %d", ErrStaleCommand, cur.Incarnation)
	}
	if len(m.ambiguous) > 0 {
		m.mu.Unlock()
		return nil, fmt.Errorf("%w (broker=%s)", ErrInventoryAmbiguous, m.cfg.BrokerID)
	}
	// The starting slot is owned before any provider work, even while the
	// cached record says stopped. A slot an unconfirmed stop kept is taken
	// over rather than charged again; a fresh one must fit.
	var (
		owner     uint64
		priorHeld bool
	)
	if prior, held := m.slots[c.AllocationID]; held {
		if prior.kind == slotStarting {
			m.mu.Unlock()
			return nil, fmt.Errorf("%w: a start of %s is already in flight", ErrStaleCommand, c.AllocationID)
		}
		priorHeld, owner = true, prior.owner
		prior.kind, prior.incarnation = slotStarting, c.Incarnation
		m.touchLocked(c.AllocationID)
	} else {
		if used := m.usedLocked(); used >= m.cfg.MaxDesktops {
			m.mu.Unlock()
			return nil, fmt.Errorf("%w (broker=%s, used=%d, max=%d)", ErrDesktopCapacityExhausted, m.cfg.BrokerID, used, m.cfg.MaxDesktops)
		}
		owner = m.reserveSlotLocked(c.AllocationID, spec.ProjectID, spec.DesktopID, c.Incarnation, slotStarting).owner
	}
	factory := m.cfg.SourceFactory
	m.mu.Unlock()

	// settle hands the slot back when the workload is known not to run, and
	// keeps it (as an ordinary live claim) when it may.
	settle := func(confirmedNotRunning bool) {
		m.mu.Lock()
		defer m.mu.Unlock()
		if confirmedNotRunning {
			m.relinquishSlotLocked(c.AllocationID, owner)
			return
		}
		if s := m.slots[c.AllocationID]; s != nil && s.owner == owner {
			s.kind = slotLive
		}
	}
	// fail handles a failure before the provider did anything: a slot that an
	// earlier unconfirmed stop was already holding stays held.
	fail := func(err error) (*BrokerAllocation, error) {
		settle(!priorHeld)
		return nil, err
	}
	// failStarted handles a failure after the provider may have started the
	// workload: it is stopped again, and only if that is confirmed is the slot
	// given back. Otherwise the allocation keeps its slot, so no running
	// workload is left uncharged, and a later Stop or Delete resolves it.
	failStarted := func(err error) (*BrokerAllocation, error) {
		if m.cfg.Provider != nil {
			if serr := m.cfg.Provider.Stop(ctx, c.AllocationID); serr != nil {
				settle(false)
				return nil, fmt.Errorf("%w: %v (and stopping the started workload failed: %v)", ErrProviderUnconfirmed, err, serr)
			}
		}
		settle(true)
		return nil, err
	}
	if factory == nil {
		return fail(ErrIsolatedProviderRequired)
	}
	if m.cfg.Provider != nil {
		if err := m.cfg.Provider.Start(ctx, c.AllocationID, c.Incarnation); err != nil {
			return failStarted(fmt.Errorf("%w: start: %v", ErrProviderUnconfirmed, err))
		}
	}
	src, err := factory(ctx, c.DesktopID, c.AllocationID)
	if err != nil {
		return failStarted(fmt.Errorf("create desktop capture source: %w", err))
	}
	m.mu.Lock()
	if held := m.slots[c.AllocationID]; m.closed || m.allocations[c.AllocationID] != cur || held == nil || held.owner != owner {
		m.mu.Unlock()
		_ = src.Close()
		return failStarted(ErrAllocationReleased)
	}
	mux := NewSessionMultiplexer(c.AllocationID, spec.Name, spec.SessionGen, spec.ControlGen, src)
	mux.Start(context.Background())
	next := *cur
	next.stopped, next.Mux = false, mux
	next.Incarnation, next.Name = c.Incarnation, spec.Name
	m.slots[c.AllocationID].kind = slotLive
	m.touchLocked(c.AllocationID)
	m.allocations[c.AllocationID] = &next
	m.byDesktopID[cur.DesktopID] = &next
	m.mu.Unlock()
	return &next, nil
}

func (m *BrokerDesktopManager) execStart(ctx context.Context, c ManagementCommand) (ManagementResult, error) {
	a, err := m.startAllocation(ctx, c)
	if err != nil {
		return ManagementResult{}, err
	}
	return ManagementResult{Incarnation: a.Incarnation, Revision: c.Revision, State: StateLive, ProviderConfirmed: m.cfg.Provider != nil}, nil
}

func (m *BrokerDesktopManager) execRestart(ctx context.Context, c ManagementCommand) (ManagementResult, error) {
	if _, err := m.stopAllocation(ctx, c.AllocationID); err != nil {
		return ManagementResult{}, err
	}
	return m.execStart(ctx, c)
}

// execDelete releases the allocation only after cleanup is definitively
// confirmed: by the provider's own inventory when a provider is configured, or
// by this process's own record of the allocation when the manager is the whole
// resource. An allocation this process knows nothing about is never reported
// absent from an empty map.
func (m *BrokerDesktopManager) execDelete(ctx context.Context, c ManagementCommand) (ManagementResult, error) {
	res := ManagementResult{Incarnation: c.Incarnation, Revision: c.Revision, State: StateUnknown}
	m.mu.Lock()
	alloc := m.allocations[c.AllocationID]
	pend := m.pendingByAlloc[c.AllocationID]
	m.mu.Unlock()
	if pend != nil {
		<-pend.ready
		m.mu.Lock()
		alloc = m.allocations[c.AllocationID]
		m.mu.Unlock()
	}

	if m.cfg.Binding != nil {
		if err := m.cfg.Binding.Retire(); err != nil {
			return ManagementResult{}, err
		}
	}

	if alloc != nil {
		m.mu.Lock()
		if !alloc.deleting {
			next := *alloc
			next.deleting, next.Mux = true, nil
			m.allocations[c.AllocationID] = &next
			if m.byDesktopID[alloc.DesktopID] == alloc {
				m.byDesktopID[alloc.DesktopID] = &next
			}
		}
		m.mu.Unlock()
		if alloc.Mux != nil {
			_ = alloc.Mux.Close()
		}
	}

	if m.cfg.Provider == nil {
		if alloc == nil {
			// Nothing local proves absence; fence a late create only.
			m.mu.Lock()
			if _, known := m.tombstones[c.AllocationID]; !known {
				m.tombstones[c.AllocationID] = tombstoneCancelled
			}
			m.mu.Unlock()
			return res, nil
		}
		res.Released = m.finishDelete(c.AllocationID, tombstoneReleased)
		res.State = StateAbsent
		return res, nil
	}

	entry, err := m.providerEntry(ctx, c.AllocationID)
	if err != nil {
		return ManagementResult{}, err
	}
	if entry != nil {
		if entry.ProjectID != c.ProjectID || entry.DesktopID != c.DesktopID {
			return ManagementResult{}, fmt.Errorf("%w: provider workload %s carries another identity", ErrCommandScope, c.AllocationID)
		}
		if err := m.cfg.Provider.Destroy(ctx, c.AllocationID); err != nil {
			return ManagementResult{}, fmt.Errorf("%w: destroy: %v", ErrProviderUnconfirmed, err)
		}
		if still, err := m.providerEntry(ctx, c.AllocationID); err != nil {
			return ManagementResult{}, err
		} else if still != nil {
			return ManagementResult{}, fmt.Errorf("%w: workload %s is still listed after destroy", ErrProviderUnconfirmed, c.AllocationID)
		}
	}
	res.Released = m.finishDelete(c.AllocationID, tombstoneProviderAbsent)
	res.State, res.ProviderConfirmed = StateAbsent, true
	return res, nil
}

// finishDelete records confirmed absence and releases every slot held for the
// allocation exactly once. It reports whether this call released one.
func (m *BrokerDesktopManager) finishDelete(id string, kind tombstone) (released bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.tombstones[id] = kind
	if a, ok := m.allocations[id]; ok {
		m.markSettledLocked(a.DesktopID)
		a.released = true
		delete(m.allocations, id)
		if m.byDesktopID[a.DesktopID] == a {
			delete(m.byDesktopID, a.DesktopID)
		}
	}
	// One physical owner may be referenced by both the live record and a
	// quarantine record; its single slot is released once.
	delete(m.quarantined, id)
	released = m.releaseSlotLocked(id)
	return released
}

// reconcile compares the provider's inventory with the Hub's durable records.
// A workload the Hub attributes (same allocation, desktop, project and
// incarnation) is adopted; anything else the provider holds is quarantined
// with its capacity retained and is never destroyed here. A Hub record the
// provider does not list is reported absent, which is only possible because
// the provider answered. Admission opens only after this succeeds.
func (m *BrokerDesktopManager) reconcile(ctx context.Context, expected []ExpectedAllocation) (ManagementResult, error) {
	if m.configErr != nil {
		return ManagementResult{}, m.configErr
	}
	if m.managementOnly() {
		return m.reconcileManagement(ctx, expected)
	}
	m.reconcileMu.Lock()
	defer m.reconcileMu.Unlock()
	res := ManagementResult{Verb: VerbInventory}

	if m.cfg.Provider == nil {
		m.mu.Lock()
		defer m.mu.Unlock()
		for _, e := range expected {
			ie := InventoryEntry{AllocationID: e.AllocationID, DesktopID: e.DesktopID, ProjectID: e.ProjectID, Incarnation: e.Incarnation, State: StateUnknown}
			if a, ok := m.allocations[e.AllocationID]; ok {
				ie.State, ie.Incarnation = StateLive, a.Incarnation
				if a.stopped {
					ie.State = StateStopped
				}
			} else if t, ok := m.tombstones[e.AllocationID]; ok && (t == tombstoneReleased || t == tombstoneProviderAbsent) {
				ie.State = StateAbsent
			}
			res.Inventory = append(res.Inventory, ie)
		}
		return res, nil
	}

	// Serialize with any in-flight command on the allocations being judged, so
	// the provider snapshot cannot race a create, start or delete.
	ids := make([]string, 0, len(expected))
	seen := map[string]bool{}
	for _, e := range expected {
		if !seen[e.AllocationID] {
			seen[e.AllocationID] = true
			ids = append(ids, e.AllocationID)
		}
	}
	sort.Strings(ids)
	for _, id := range ids {
		l := m.allocLock(id)
		l.Lock()
		defer l.Unlock()
	}

	exp := make(map[string]ExpectedAllocation, len(expected))
	for _, e := range expected {
		exp[e.AllocationID] = e
	}

	type adoption struct {
		exp   ExpectedAllocation
		entry ProviderEntry
	}
	var (
		adopt   []adoption
		factory SourceFactory
	)
	// An observation of an allocation outside the locked expected set may be
	// overtaken by a create, release or delete that began after the inventory
	// did. That is detected by the per-allocation ownership sequence, and the
	// inventory is then taken afresh rather than published.
	for attempt := 0; ; attempt++ {
		m.mu.Lock()
		startSeq := m.touchSeq
		m.mu.Unlock()

		entries, err := m.cfg.Provider.Inventory(ctx)
		if err != nil {
			return ManagementResult{}, fmt.Errorf("%w: %v", ErrProviderUnconfirmed, err)
		}
		// Inspect the list before reducing it to a map: two entries claiming
		// one allocation cannot be told apart from one workload listed twice.
		byAlloc := make(map[string]ProviderEntry, len(entries))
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
		adopt = nil
		m.applyInventoryLocked(&res, expected, exp, entries, byAlloc, func(e ExpectedAllocation, entry ProviderEntry) {
			adopt = append(adopt, adoption{exp: e, entry: entry})
		})
		factory = m.cfg.SourceFactory
		m.mu.Unlock()
		break
	}

	for _, a := range adopt {
		ok := m.adopt(ctx, factory, a.exp, a.entry)
		if ok {
			continue
		}
		for i := range res.Inventory {
			if res.Inventory[i].AllocationID == a.exp.AllocationID {
				res.Inventory[i].State = StateQuarantined
				res.Inventory[i].Reason = "attributed workload could not be re-attached"
			}
		}
	}

	m.mu.Lock()
	m.reconciled = true
	m.mu.Unlock()
	res.ProviderConfirmed = true
	return res, nil
}

// reconcileMaxAttempts bounds how often an inventory is retaken because an
// allocation outside the locked set changed owner while it was being read.
const reconcileMaxAttempts = 3

// applyInventoryLocked classifies one validated provider snapshot. m.mu must
// be held. Expected allocations are judged by the Hub's record; any other
// entry is first matched against this broker's own live, starting and pending
// claims and only then, if nothing local owns it, quarantined.
func (m *BrokerDesktopManager) applyInventoryLocked(res *ManagementResult, expected []ExpectedAllocation, exp map[string]ExpectedAllocation,
	entries []ProviderEntry, byAlloc map[string]ProviderEntry, queueAdopt func(ExpectedAllocation, ProviderEntry)) {
	// Account first: every running workload the provider lists holds exactly
	// one slot before anything is classified, skipped, queued for attachment
	// or reported. An existing claim (pending, starting, live, quarantined) is
	// kept with its owner and kind; a workload with no claim gets one taken
	// from the observation, whatever the configured limit, so occupancy is the
	// union of current reservations and physical running workloads and any
	// further admission is refused until it falls back under the limit.
	for _, entry := range entries {
		if !entry.Running || m.slots[entry.AllocationID] != nil {
			continue
		}
		kind := slotQuarantine
		if _, local := m.allocations[entry.AllocationID]; local {
			kind = slotObserved
		}
		m.reserveSlotLocked(entry.AllocationID, entry.ProjectID, entry.DesktopID, entry.Incarnation, kind)
	}
	for _, e := range expected {
		// Late commands older than the Hub's record are refused from here on.
		if f, ok := m.fences[e.AllocationID]; !ok || f.incarnation < e.Incarnation ||
			(f.incarnation == e.Incarnation && f.revision < e.Revision) {
			m.fences[e.AllocationID] = &cmdFence{incarnation: e.Incarnation, revision: e.Revision}
		}
		ie := InventoryEntry{AllocationID: e.AllocationID, DesktopID: e.DesktopID, ProjectID: e.ProjectID, Incarnation: e.Incarnation}
		entry, listed := byAlloc[e.AllocationID]
		known := m.allocations[e.AllocationID]
		switch {
		case !listed:
			ie.State = StateAbsent
			if e.Deleting {
				m.tombstones[e.AllocationID] = tombstoneProviderAbsent
			}
		case (entry.DesktopID != e.DesktopID || entry.ProjectID != e.ProjectID || entry.Incarnation > e.Incarnation) && m.localOwnerMatchesLocked(entry):
			// The Hub's record conflicts with the owner this broker holds for
			// the observed workload. A conflicting expectation never supersedes
			// local ownership: the claim is kept and nothing is confirmed.
			ie.State = StateUnknown
			ie.Reason = "Hub record conflicts with the broker's own claim"
		case entry.DesktopID != e.DesktopID || entry.ProjectID != e.ProjectID || entry.Incarnation > e.Incarnation:
			// The Hub commits a run's incarnation before asking the broker to
			// start it, so a provider label that is older than the Hub's is an
			// ordinary in-flight rotation. A different desktop or project, or a
			// label newer than anything the Hub issued, is not this record.
			ie.State = StateQuarantined
			ie.Reason = "provider workload identity does not match the Hub record"
			m.quarantineLocked(entry, ie.Reason)
		default:
			// Always the provider's own facts: its running state and the
			// incarnation it carries, never this process's cache and never the
			// Hub's expectation echoed back.
			ie.State = StateLive
			ie.Incarnation = entry.Incarnation
			if !entry.Running {
				ie.State = StateStopped
				if s := m.slots[e.AllocationID]; s != nil && s.kind == slotObserved && known != nil {
					delete(m.slots, e.AllocationID)
					m.touchLocked(e.AllocationID)
				}
			}
			if known == nil && m.pendingByAlloc[e.AllocationID] == nil {
				if e.Deleting {
					m.tombstones[e.AllocationID] = tombstoneCancelled
				}
				queueAdopt(e, entry)
			}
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
		if m.ownsInFlightLocked(entry) {
			// This broker's own create is still starting this workload.
			continue
		}
		reason := "provider workload is not attributed by the Hub"
		m.quarantineLocked(entry, reason)
		res.Inventory = append(res.Inventory, InventoryEntry{
			AllocationID: id, DesktopID: entry.DesktopID, ProjectID: entry.ProjectID,
			Incarnation: entry.Incarnation, State: StateQuarantined, Reason: reason,
		})
	}
}

// localOwnerMatchesLocked reports whether entry carries the identity of the
// claim this broker itself holds for the allocation: its live allocation or
// its in-flight create. m.mu must be held.
func (m *BrokerDesktopManager) localOwnerMatchesLocked(entry ProviderEntry) bool {
	if a, ok := m.allocations[entry.AllocationID]; ok {
		return a.ProjectID == entry.ProjectID && a.DesktopID == entry.DesktopID
	}
	return m.ownsInFlightLocked(entry)
}

// ownsInFlightLocked reports whether entry is the workload of a create this
// broker has in flight: same allocation and the same project, desktop and
// incarnation the create was admitted under. The same desktop under another
// allocation, or another identity under the same allocation, is a different
// workload. m.mu must be held.
func (m *BrokerDesktopManager) ownsInFlightLocked(entry ProviderEntry) bool {
	p := m.pendingByAlloc[entry.AllocationID]
	if p == nil {
		return false
	}
	return p.spec.ProjectID == entry.ProjectID && p.spec.DesktopID == entry.DesktopID && p.spec.Incarnation == entry.Incarnation
}

// quarantineLocked records an unattributed or mismatched provider workload. A
// running one holds capacity, exactly one slot however many records refer to
// it; a confirmed-stopped one holds none, and a later observation moves it
// between the two. It never frees a slot some other claim holds. m.mu must be
// held.
func (m *BrokerDesktopManager) quarantineLocked(entry ProviderEntry, reason string) {
	id := entry.AllocationID
	q, ok := m.quarantined[id]
	if !ok {
		q = &quarantinedAllocation{}
		m.quarantined[id] = q
	}
	q.entry, q.reason = entry, reason
	held := m.slots[id]
	switch {
	case entry.Running && held == nil:
		m.reserveSlotLocked(id, entry.ProjectID, entry.DesktopID, entry.Incarnation, slotQuarantine)
	case !entry.Running && held != nil && held.kind == slotQuarantine &&
		held.projectID == entry.ProjectID && held.desktopID == entry.DesktopID:
		// Only a proven stopped observation of the very workload the
		// quarantine-only holder was taken for gives it back.
		delete(m.slots, id)
		m.touchLocked(id)
	}
}

// adopt re-attaches a Hub-attributed provider workload. A running workload
// holds its slot before the lock is released for the attach (transferred from
// an earlier quarantine record or newly reserved, never charged twice) and
// gets a fresh capture source and multiplexer, never a reused session.
func (m *BrokerDesktopManager) adopt(ctx context.Context, factory SourceFactory, e ExpectedAllocation, entry ProviderEntry) bool {
	alloc := &BrokerAllocation{
		AllocationID: e.AllocationID, DesktopID: e.DesktopID, BrokerID: m.cfg.BrokerID, TargetID: m.cfg.TargetID,
		ProjectID: e.ProjectID, Incarnation: entry.Incarnation, Name: e.Name,
	}
	id := e.AllocationID
	m.mu.Lock()
	if m.allocations[id] != nil || m.pendingByAlloc[id] != nil {
		// Already adopted or being created: repeated adoption charges nothing.
		m.mu.Unlock()
		return true
	}
	publish := func() {
		delete(m.quarantined, id)
		m.allocations[id] = alloc
		m.byDesktopID[e.DesktopID] = alloc
		m.touchLocked(id)
	}
	if !entry.Running {
		alloc.stopped = true
		if s := m.slots[id]; s != nil && s.kind == slotQuarantine {
			delete(m.slots, id)
		}
		publish()
		m.mu.Unlock()
		return true
	}
	if e.Deleting {
		// A workload already marked for deletion is not re-attached for media.
		m.ensureSlotLocked(id, e.ProjectID, e.DesktopID, entry.Incarnation, slotLive)
		publish()
		m.mu.Unlock()
		return true
	}
	if factory == nil {
		m.quarantineLocked(entry, "attributed workload could not be re-attached")
		m.mu.Unlock()
		return false
	}
	owner := m.ensureSlotLocked(id, e.ProjectID, e.DesktopID, entry.Incarnation, slotLive).owner
	m.mu.Unlock()

	src, err := factory(ctx, e.DesktopID, id)
	m.mu.Lock()
	defer m.mu.Unlock()
	if err != nil {
		// The workload still runs: it keeps its slot, as a quarantined claim.
		m.quarantineLocked(entry, "attributed workload could not be re-attached")
		if s := m.slots[id]; s != nil && s.owner == owner {
			s.kind = slotQuarantine
		}
		return false
	}
	if s := m.slots[id]; s == nil || s.owner != owner || m.closed || m.allocations[id] != nil {
		_ = src.Close()
		return false
	}
	alloc.Mux = NewSessionMultiplexer(id, e.Name, e.SessionGen, e.ControlGen, src)
	alloc.Mux.Start(context.Background())
	publish()
	return true
}
