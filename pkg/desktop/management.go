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
	Launch       *CreateSpec          `json:"launch,omitempty"`
	Expected     []ExpectedAllocation `json:"expected,omitempty"`
	IssuedAt     time.Time            `json:"issued_at"`
	MAC          []byte               `json:"mac,omitempty"`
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
	entry    ProviderEntry
	reason   string
	slotHeld bool
}

// cmdFence is the last accepted mutating command for one allocation.
type cmdFence struct {
	incarnation int64
	revision    int64
	verb        ManagementVerb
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
	if c.Verb == VerbInventory {
		return m.reconcile(ctx, c.Expected)
	}
	if c.AllocationID == "" {
		return ManagementResult{}, fmt.Errorf("%w: allocation ID is required", ErrCommandScope)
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
		res, err = m.execInspect(ctx, c)
	case VerbHealth:
		res, err = m.execHealth(c)
	case VerbStop:
		res, err = m.execStop(ctx, c)
	case VerbStart:
		res, err = m.execStart(ctx, c)
	case VerbRestart:
		res, err = m.execRestart(ctx, c)
	case VerbDelete:
		res, err = m.execDelete(ctx, c)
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

// checkScope refuses a command whose project or desktop differs from the
// record this broker holds for the allocation.
func (m *BrokerDesktopManager) checkScope(c ManagementCommand) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if a, ok := m.allocations[c.AllocationID]; ok {
		if a.ProjectID != c.ProjectID || a.DesktopID != c.DesktopID {
			return fmt.Errorf("%w: allocation %s is bound to another project or desktop", ErrCommandScope, c.AllocationID)
		}
	}
	if q, ok := m.quarantined[c.AllocationID]; ok {
		if q.entry.ProjectID != c.ProjectID || q.entry.DesktopID != c.DesktopID {
			return fmt.Errorf("%w: allocation %s is quarantined under another identity", ErrCommandScope, c.AllocationID)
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
	if f.terminal {
		if c.Verb == VerbDelete && f.result != nil {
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
		r := *f.result
		return &r, nil
	}
	return nil, nil
}

func (m *BrokerDesktopManager) advanceFence(c ManagementCommand, res ManagementResult) {
	m.mu.Lock()
	defer m.mu.Unlock()
	f := &cmdFence{incarnation: c.Incarnation, revision: c.Revision, verb: c.Verb, result: &res, terminal: c.Verb == VerbDelete}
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
	return ManagementResult{Incarnation: alloc.Incarnation, Revision: c.Revision, State: StateLive}, nil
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
	if cur.stopped && !cur.slotHeld {
		m.mu.Unlock()
		return cur, nil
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
	if m.allocations[id] == &next && next.slotHeld {
		next.slotHeld = false
		if m.usedSlots > 0 {
			m.usedSlots--
		}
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
	if m.usedSlots >= m.cfg.MaxDesktops {
		m.mu.Unlock()
		return nil, fmt.Errorf("%w (broker=%s, used=%d, max=%d)", ErrDesktopCapacityExhausted, m.cfg.BrokerID, m.usedSlots, m.cfg.MaxDesktops)
	}
	m.usedSlots++
	factory := m.cfg.SourceFactory
	m.mu.Unlock()

	fail := func(err error) (*BrokerAllocation, error) {
		m.mu.Lock()
		if m.usedSlots > 0 {
			m.usedSlots--
		}
		m.mu.Unlock()
		return nil, err
	}
	// failStarted handles a failure after the provider already started the
	// workload: it is stopped again, and only if that is confirmed is the slot
	// given back. Otherwise the allocation keeps its slot, so no running
	// workload is left uncharged, and a later Stop or Delete resolves it.
	failStarted := func(err error) (*BrokerAllocation, error) {
		if m.cfg.Provider != nil {
			if serr := m.cfg.Provider.Stop(ctx, c.AllocationID); serr != nil {
				m.mu.Lock()
				if cur2 := m.allocations[c.AllocationID]; cur2 == cur {
					next := *cur
					next.slotHeld = true
					m.allocations[c.AllocationID] = &next
					if m.byDesktopID[cur.DesktopID] == cur {
						m.byDesktopID[cur.DesktopID] = &next
					}
				} else if m.usedSlots > 0 {
					m.usedSlots--
				}
				m.mu.Unlock()
				return nil, fmt.Errorf("%w: %v (and stopping the started workload failed: %v)", ErrProviderUnconfirmed, err, serr)
			}
		}
		return fail(err)
	}
	if factory == nil {
		return fail(ErrIsolatedProviderRequired)
	}
	if m.cfg.Provider != nil {
		if err := m.cfg.Provider.Start(ctx, c.AllocationID, c.Incarnation); err != nil {
			return fail(fmt.Errorf("%w: start: %v", ErrProviderUnconfirmed, err))
		}
	}
	src, err := factory(ctx, c.DesktopID, c.AllocationID)
	if err != nil {
		return failStarted(fmt.Errorf("create desktop capture source: %w", err))
	}
	m.mu.Lock()
	if m.closed || m.allocations[c.AllocationID] != cur {
		m.mu.Unlock()
		_ = src.Close()
		return failStarted(ErrAllocationReleased)
	}
	mux := NewSessionMultiplexer(c.AllocationID, spec.Name, spec.SessionGen, spec.ControlGen, src)
	mux.Start(context.Background())
	next := *cur
	next.stopped, next.slotHeld, next.Mux = false, true, mux
	next.Incarnation, next.Name = c.Incarnation, spec.Name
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
		if a.slotHeld {
			a.slotHeld = false
			released = true
			if m.usedSlots > 0 {
				m.usedSlots--
			}
			m.releaseCount++
			m.allocationReleases[id]++
		}
	}
	if q, ok := m.quarantined[id]; ok {
		delete(m.quarantined, id)
		if q.slotHeld {
			released = true
			if m.usedSlots > 0 {
				m.usedSlots--
			}
			m.releaseCount++
			m.allocationReleases[id]++
		}
	}
	return released
}

// reconcile compares the provider's inventory with the Hub's durable records.
// A workload the Hub attributes (same allocation, desktop, project and
// incarnation) is adopted; anything else the provider holds is quarantined
// with its capacity retained and is never destroyed here. A Hub record the
// provider does not list is reported absent, which is only possible because
// the provider answered. Admission opens only after this succeeds.
func (m *BrokerDesktopManager) reconcile(ctx context.Context, expected []ExpectedAllocation) (ManagementResult, error) {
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

	entries, err := m.cfg.Provider.Inventory(ctx)
	if err != nil {
		return ManagementResult{}, fmt.Errorf("%w: %v", ErrProviderUnconfirmed, err)
	}
	byAlloc := make(map[string]ProviderEntry, len(entries))
	for _, e := range entries {
		byAlloc[e.AllocationID] = e
	}
	exp := make(map[string]ExpectedAllocation, len(expected))
	for _, e := range expected {
		exp[e.AllocationID] = e
	}

	type adoption struct {
		exp   ExpectedAllocation
		entry ProviderEntry
	}
	var adopt []adoption

	m.mu.Lock()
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
			}
			if known == nil {
				if e.Deleting {
					m.tombstones[e.AllocationID] = tombstoneCancelled
				}
				adopt = append(adopt, adoption{exp: e, entry: entry})
			}
		}
		res.Inventory = append(res.Inventory, ie)
	}
	for _, entry := range entries {
		if _, ok := exp[entry.AllocationID]; ok {
			continue
		}
		if _, ok := m.allocations[entry.AllocationID]; ok {
			continue
		}
		reason := "provider workload is not attributed by the Hub"
		m.quarantineLocked(entry, reason)
		res.Inventory = append(res.Inventory, InventoryEntry{
			AllocationID: entry.AllocationID, DesktopID: entry.DesktopID, ProjectID: entry.ProjectID,
			Incarnation: entry.Incarnation, State: StateQuarantined, Reason: reason,
		})
	}
	factory := m.cfg.SourceFactory
	m.mu.Unlock()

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

// quarantineLocked records an unattributed or mismatched provider workload and
// keeps its capacity charge. m.mu must be held.
func (m *BrokerDesktopManager) quarantineLocked(entry ProviderEntry, reason string) {
	if q, ok := m.quarantined[entry.AllocationID]; ok {
		q.entry, q.reason = entry, reason
		return
	}
	q := &quarantinedAllocation{entry: entry, reason: reason}
	if entry.Running {
		q.slotHeld = true
		m.usedSlots++
	}
	m.quarantined[entry.AllocationID] = q
}

// adopt re-attaches a Hub-attributed provider workload. A running workload
// gets a fresh capture source and multiplexer, never a reused session.
func (m *BrokerDesktopManager) adopt(ctx context.Context, factory SourceFactory, e ExpectedAllocation, entry ProviderEntry) bool {
	alloc := &BrokerAllocation{
		AllocationID: e.AllocationID, DesktopID: e.DesktopID, BrokerID: m.cfg.BrokerID, TargetID: m.cfg.TargetID,
		ProjectID: e.ProjectID, Incarnation: entry.Incarnation, Name: e.Name,
	}
	if !entry.Running {
		alloc.stopped = true
		m.mu.Lock()
		m.allocations[e.AllocationID] = alloc
		m.byDesktopID[e.DesktopID] = alloc
		m.mu.Unlock()
		return true
	}
	if factory == nil || e.Deleting {
		// A workload already marked for deletion is not re-attached for media.
		if e.Deleting {
			m.mu.Lock()
			alloc.slotHeld = true
			m.usedSlots++
			m.allocations[e.AllocationID] = alloc
			m.byDesktopID[e.DesktopID] = alloc
			m.mu.Unlock()
			return true
		}
		m.mu.Lock()
		m.quarantineLocked(entry, "attributed workload could not be re-attached")
		m.mu.Unlock()
		return false
	}
	src, err := factory(ctx, e.DesktopID, e.AllocationID)
	if err != nil {
		m.mu.Lock()
		m.quarantineLocked(entry, "attributed workload could not be re-attached")
		m.mu.Unlock()
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	alloc.Mux = NewSessionMultiplexer(e.AllocationID, e.Name, e.SessionGen, e.ControlGen, src)
	alloc.Mux.Start(context.Background())
	alloc.slotHeld = true
	m.usedSlots++
	m.allocations[e.AllocationID] = alloc
	m.byDesktopID[e.DesktopID] = alloc
	return true
}
