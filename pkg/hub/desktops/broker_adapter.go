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

package desktops

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/desktop"
)

// LocalBrokerAdapter routes Hub desktop operations to in-process
// *desktop.BrokerDesktopManager instances keyed by brokerID. Unregistered
// brokers fail closed.
type LocalBrokerAdapter struct {
	mu           sync.RWMutex
	brokers      map[string]*brokerRegistration
	unreachable  map[string]bool
	onHostPause  func(desktopID string, ack desktop.ControlAck)
	onSessionGen func(desktopID, allocationID string, sessionGen int64)
}

// brokerRegistration is one RegisterBroker call. It is never modified, so
// its pointer identifies that registration: registering again, even with the
// same manager, is a different registration.
type brokerRegistration struct {
	mgr      *desktop.BrokerDesktopManager
	endpoint *desktop.ManagementEndpoint
	key      []byte
}

// usesOperationIdentity reports the command shape this registration's manager
// requires. A registration that cannot answer is refused, not treated as
// legacy.
func (r *brokerRegistration) usesOperationIdentity(brokerID string) (bool, error) {
	if r == nil || r.mgr == nil {
		return false, fmt.Errorf("runtime broker %q has no registered desktop provider", brokerID)
	}
	return r.mgr.UsesManagementOperationIdentity()
}

var errBrokerRegistrationChanged = errors.New("runtime broker desktop registration changed")

type managementPinKey struct{}

// managementPin is the registration a command was built for.
type managementPin struct {
	brokerID string
	reg      *brokerRegistration
}

// NewLocalBrokerAdapter creates an empty fail-closed LocalBrokerAdapter.
func NewLocalBrokerAdapter() *LocalBrokerAdapter {
	return &LocalBrokerAdapter{
		brokers:     make(map[string]*brokerRegistration),
		unreachable: make(map[string]bool),
	}
}

// RegisterBroker registers a flat Runtime Broker desktop manager under brokerID.
func (a *LocalBrokerAdapter) RegisterBroker(brokerID string, mgr *desktop.BrokerDesktopManager) {
	a.mu.Lock()
	defer a.mu.Unlock()
	// Every command to a broker is signed by the Hub and verified by the
	// broker's endpoint, even in process.
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		panic(err)
	}
	a.brokers[brokerID] = &brokerRegistration{
		mgr: mgr, key: key, endpoint: desktop.NewManagementEndpoint(mgr, brokerID, key),
	}
}

func (a *LocalBrokerAdapter) registration(brokerID string) *brokerRegistration {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.brokers[brokerID]
}

// manager returns brokerID's currently registered desktop manager.
func (a *LocalBrokerAdapter) manager(brokerID string) (*desktop.BrokerDesktopManager, bool) {
	reg := a.registration(brokerID)
	if reg == nil || reg.mgr == nil {
		return nil, false
	}
	return reg.mgr, true
}

// pinManagementRegistration binds the command shape and the later Manage call
// to the registration current now (managementRegistrationPinner).
func (a *LocalBrokerAdapter) pinManagementRegistration(ctx context.Context, brokerID string) (managementDispatch, error) {
	reg := a.registration(brokerID)
	includeOpID, err := reg.usesOperationIdentity(brokerID)
	if err != nil {
		return managementDispatch{}, err
	}
	return managementDispatch{
		ctx:         context.WithValue(ctx, managementPinKey{}, managementPin{brokerID, reg}),
		includeOpID: includeOpID,
		current:     func() bool { return a.registration(brokerID) == reg },
	}, nil
}

// Manage signs cmd with the Hub's key for brokerID and runs it through that
// broker's authenticated management endpoint. A command pinned to a
// registration that has since been replaced is not sent. A reply that arrives
// after its registration was replaced is discarded as an error, so it can
// neither release capacity nor adopt a workload. A successful start or restart
// re-wires the host callbacks onto the new run.
func (a *LocalBrokerAdapter) Manage(ctx context.Context, brokerID string, cmd desktop.ManagementCommand) (desktop.ManagementResult, error) {
	a.mu.RLock()
	unreachable := a.unreachable[brokerID]
	reg := a.brokers[brokerID]
	a.mu.RUnlock()
	if unreachable {
		return desktop.ManagementResult{}, fmt.Errorf("runtime broker %q unreachable", brokerID)
	}
	if pin, ok := ctx.Value(managementPinKey{}).(managementPin); ok && pin.brokerID == brokerID && pin.reg != reg {
		return desktop.ManagementResult{}, fmt.Errorf("%w: command for broker %q not sent", errBrokerRegistrationChanged, brokerID)
	}
	if _, err := reg.usesOperationIdentity(brokerID); err != nil {
		return desktop.ManagementResult{}, err
	}
	cmd.BrokerID = brokerID
	cmd.IssuedAt = time.Now()
	res, err := reg.endpoint.Execute(ctx, desktop.SignManagementCommand(reg.key, cmd))
	if a.registration(brokerID) != reg {
		// The old error is not wrapped: a replaced registration's refusal is
		// no more authoritative than its success.
		return desktop.ManagementResult{}, fmt.Errorf("%w: discarded reply for broker %q", errBrokerRegistrationChanged, brokerID)
	}
	if err == nil && (cmd.Verb == desktop.VerbCreate || cmd.Verb == desktop.VerbStart || cmd.Verb == desktop.VerbRestart) {
		a.wireHostCallbacks(brokerID, reg.mgr, cmd.DesktopID)
	}
	return res, err
}

// wireHostCallbacks wires the run on mgr, the manager that executed the
// command. Callbacks are dropped while mgr is not brokerID's registered manager.
func (a *LocalBrokerAdapter) wireHostCallbacks(brokerID string, mgr *desktop.BrokerDesktopManager, desktopID string) {
	alloc, ok := mgr.GetByDesktopID(desktopID)
	if !ok || alloc.Mux == nil {
		return
	}
	alloc.Mux.Gate().SetOnHostPause(func(ack desktop.ControlAck) {
		if current, ok := a.manager(brokerID); !ok || current != mgr {
			return
		}
		a.mu.RLock()
		cb := a.onHostPause
		a.mu.RUnlock()
		if cb != nil {
			cb(desktopID, ack)
		}
	})
	allocationID := alloc.AllocationID
	alloc.Mux.Gate().SetOnSessionGeneration(func(sessionGen int64) {
		if current, ok := a.manager(brokerID); !ok || current != mgr {
			return
		}
		a.mu.RLock()
		cb := a.onSessionGen
		a.mu.RUnlock()
		if cb != nil {
			cb(desktopID, allocationID, sessionGen)
		}
	})
}

// PlacementReady reports whether brokerID has an isolated desktop provider
// registered. A broker that merely advertises the desktops workload (for
// example a remote broker with no dispatch path, or a co-located broker with
// no isolated provider) is not ready, so placement refuses it early.
func (a *LocalBrokerAdapter) PlacementReady(brokerID string) error {
	mgr, ok := a.manager(brokerID)
	if ok && mgr.SourceUnverified() {
		return desktop.ErrUnverifiedSource
	}
	if !ok || !mgr.HasIsolatedProvider() {
		return desktop.ErrIsolatedProviderRequired
	}
	return nil
}

// SetOnHostPause registers a callback invoked whenever a desktop's host input
// gate initiates a pause (for example when the active operator's last viewer
// disconnects).
func (a *LocalBrokerAdapter) SetOnHostPause(fn func(desktopID string, ack desktop.ControlAck)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.onHostPause = fn
}

// SetOnSessionGeneration registers a callback invoked synchronously whenever a
// desktop's capture session advances to a higher session generation, so the
// Hub persists the broker-authoritative value before viewers observe it.
func (a *LocalBrokerAdapter) SetOnSessionGeneration(fn func(desktopID, allocationID string, sessionGen int64)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.onSessionGen = fn
}

// SetBrokerUnreachable simulates a partitioned/unreachable host for testing
// fail-closed control handoff and recoverable teardown behavior.
func (a *LocalBrokerAdapter) SetBrokerUnreachable(brokerID string, unreachable bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if unreachable {
		a.unreachable[brokerID] = true
	} else {
		delete(a.unreachable, brokerID)
	}
}

// SetBrokerDraining pushes the operator drain to brokerID's registered
// desktop manager. An unregistered broker is a no-op: it has no gate to set
// and placement on it fails closed anyway.
func (a *LocalBrokerAdapter) SetBrokerDraining(brokerID string, draining bool) {
	mgr, ok := a.manager(brokerID)
	if ok {
		mgr.SetDraining(draining)
	}
}

// BrokerDraining reports brokerID's local drain gate (false when the broker
// is not registered).
func (a *LocalBrokerAdapter) BrokerDraining(brokerID string) bool {
	mgr, ok := a.manager(brokerID)
	return ok && mgr.Draining()
}

func (a *LocalBrokerAdapter) lookup(brokerID string) (*desktop.BrokerDesktopManager, error) {
	a.mu.RLock()
	unreachable := a.unreachable[brokerID]
	a.mu.RUnlock()
	if unreachable {
		return nil, fmt.Errorf("runtime broker %q unreachable", brokerID)
	}
	mgr, ok := a.manager(brokerID)
	if !ok {
		return nil, fmt.Errorf("runtime broker %q has no registered desktop provider", brokerID)
	}
	return mgr, nil
}

// DesktopAllocationAbsent reports true only when brokerID's registered
// desktop provider is reachable and positively settled desktopID without
// a live allocation in its current incarnation (BrokerDesktopManager.
// DesktopSettledAbsent): it handled the desktop itself and its source
// failed to start or its allocation was torn down, and it holds no
// allocation, in-flight create or placement intent for it now. Absence
// from the manager's memory alone is never an answer: a desktop the
// manager never handled, after a broker restart or a lost create reply,
// is not known (false, nil), as is an unregistered or unreachable broker,
// and its charge stays pending authoritative inspection
// (ptone/scion#13120). In-memory only: it never blocks on I/O.
//
// Lock order (acyclic): ledger reconcile mutex -> ledger per-broker lock
// -> store transaction -> adapter mu (read) -> manager mu; the manager
// acquires nothing under its mutex.
func (a *LocalBrokerAdapter) DesktopAllocationAbsent(ctx context.Context, brokerID, desktopID string) (bool, error) {
	mgr, err := a.lookup(brokerID)
	if err != nil {
		return false, nil
	}
	return mgr.DesktopSettledAbsent(desktopID), nil
}

// BeginDesktopPlacement registers a placement intent for desktopID on
// brokerID's local provider (PlacementIntentController).
func (a *LocalBrokerAdapter) BeginDesktopPlacement(brokerID, desktopID string) (func(), bool) {
	mgr, err := a.lookup(brokerID)
	if err != nil {
		return nil, false
	}
	return mgr.BeginPlacementIntent(desktopID), true
}

// CreateDesktop reserves capacity and creates a desktop session on brokerID
// for the Hub operation and allocation named by spec. It is idempotent on
// (spec.OperationID, spec.AllocationID).
func (a *LocalBrokerAdapter) CreateDesktop(ctx context.Context, brokerID, targetID string, spec desktop.CreateSpec) (string, error) {
	if _, err := a.lookup(brokerID); err != nil {
		return "", err
	}
	if _, err := a.Manage(ctx, brokerID, desktop.ManagementCommand{
		Verb: desktop.VerbCreate, ProjectID: spec.ProjectID, DesktopID: spec.DesktopID,
		AllocationID: spec.AllocationID, Incarnation: spec.Incarnation, Revision: spec.Revision, Launch: &spec,
	}); err != nil {
		return "", err
	}
	return spec.AllocationID, nil
}

// InspectAllocation reports the broker's authoritative knowledge of
// allocationID (see desktop.AllocationPresence). An allocation this manager
// has no record of is AllocationUnknown, never absent.
func (a *LocalBrokerAdapter) InspectAllocation(ctx context.Context, brokerID, allocationID string) (desktop.AllocationPresence, error) {
	mgr, err := a.lookup(brokerID)
	if err != nil {
		return desktop.AllocationUnknown, err
	}
	return mgr.Presence(allocationID), nil
}

// DeleteDesktop idempotently tears down the allocation and releases capacity once.
func (a *LocalBrokerAdapter) DeleteDesktop(ctx context.Context, brokerID, allocationID string) (bool, error) {
	mgr, err := a.lookup(brokerID)
	if err != nil {
		return false, err
	}
	return mgr.DeleteAllocation(allocationID)
}

// PauseAndAckControl pauses control at newControlGen on the host input gate,
// fenced to allocationID.
func (a *LocalBrokerAdapter) PauseAndAckControl(ctx context.Context, brokerID, desktopID, allocationID string, newControlGen int64) (desktop.ControlAck, error) {
	mgr, err := a.lookup(brokerID)
	if err != nil {
		return desktop.ControlAck{}, err
	}
	alloc, ok := mgr.GetByDesktopID(desktopID)
	if !ok || alloc.Mux == nil {
		return desktop.ControlAck{}, fmt.Errorf("desktop %q not found on broker %q", desktopID, brokerID)
	}
	return alloc.Mux.Gate().PauseAndAcknowledge(allocationID, newControlGen)
}

// CheckLiveViewer verifies that connectionID is an active viewer connection on
// allocationID belonging to principalID before control activation.
func (a *LocalBrokerAdapter) CheckLiveViewer(ctx context.Context, brokerID, desktopID, allocationID, connectionID, principalID string) error {
	return a.CheckLiveViewerGrant(ctx, brokerID, desktopID, allocationID, connectionID, principalID, "")
}

// CheckLiveViewerGrant verifies that connectionID is an active viewer
// connection on allocationID belonging to principalID and (when
// expectedGrantID is non-empty) opened under that exact participant grant.
func (a *LocalBrokerAdapter) CheckLiveViewerGrant(ctx context.Context, brokerID, desktopID, allocationID, connectionID, principalID, expectedGrantID string) error {
	mgr, err := a.lookup(brokerID)
	if err != nil {
		return err
	}
	alloc, ok := mgr.GetByDesktopID(desktopID)
	if !ok || alloc.Mux == nil {
		return fmt.Errorf("desktop %q not found on broker %q", desktopID, brokerID)
	}
	return alloc.Mux.CheckLiveViewerGrant(allocationID, connectionID, principalID, expectedGrantID)
}

// LiveViewers returns a snapshot of all currently connected viewer sessions on
// allocationID, including their stable desktop-unique tab labels.
func (a *LocalBrokerAdapter) LiveViewers(ctx context.Context, brokerID, desktopID, allocationID string) ([]desktop.LiveViewerInfo, error) {
	mgr, err := a.lookup(brokerID)
	if err != nil {
		return nil, err
	}
	alloc, ok := mgr.GetByDesktopID(desktopID)
	if !ok || alloc.Mux == nil {
		return nil, fmt.Errorf("desktop %q not found on broker %q", desktopID, brokerID)
	}
	return alloc.Mux.LiveViewers(allocationID)
}

// ActivateControl enables principalID on the host input gate for allocationID,
// controlGen, and explicit live drivingConnID, and schedules full-frame
// renewal for connected viewers.
func (a *LocalBrokerAdapter) ActivateControl(ctx context.Context, brokerID, desktopID, allocationID string, controlGen int64, principalID, principalKind, drivingConnID string) error {
	mgr, err := a.lookup(brokerID)
	if err != nil {
		return err
	}
	alloc, ok := mgr.GetByDesktopID(desktopID)
	if !ok || alloc.Mux == nil {
		return fmt.Errorf("desktop %q not found on broker %q", desktopID, brokerID)
	}
	return alloc.Mux.ActivateOperator(allocationID, controlGen, principalID, principalKind, drivingConnID)
}

// AckObservation records an authenticated, correlated viewer observation
// acknowledgment bound to (allocationID, connectionID, principalID,
// correlationToken, obsSeq, sessionGen, controlGen, width, height) after the
// WebSocket writer completed writing that refresh.
func (a *LocalBrokerAdapter) AckObservation(ctx context.Context, brokerID, desktopID, allocationID, connectionID, principalID, correlationToken string, obsSeq uint64, sessionGen, controlGen int64, width, height uint16) error {
	mgr, err := a.lookup(brokerID)
	if err != nil {
		return err
	}
	alloc, ok := mgr.GetByDesktopID(desktopID)
	if !ok || alloc.Mux == nil {
		return fmt.Errorf("desktop %q not found on broker %q", desktopID, brokerID)
	}
	return alloc.Mux.Gate().AckViewerObservationCorrelated(allocationID, connectionID, principalID, correlationToken, obsSeq, sessionGen, controlGen, width, height)
}

// ConfirmTarget records explicit operator/agent target confirmation on the host
// input gate for allocationID after fresh frame observation.
func (a *LocalBrokerAdapter) ConfirmTarget(ctx context.Context, brokerID, desktopID, allocationID, principalID, targetID string) error {
	mgr, err := a.lookup(brokerID)
	if err != nil {
		return err
	}
	alloc, ok := mgr.GetByDesktopID(desktopID)
	if !ok || alloc.Mux == nil {
		return fmt.Errorf("desktop %q not found on broker %q", desktopID, brokerID)
	}
	return alloc.Mux.Gate().ConfirmViewerTargetByPrincipal(allocationID, principalID, targetID)
}

// RequireFreshObservation invalidates viewer observation and target confirmation
// on the host input gate and schedules full-frame renewal.
func (a *LocalBrokerAdapter) RequireFreshObservation(ctx context.Context, brokerID, desktopID string) error {
	mgr, err := a.lookup(brokerID)
	if err != nil {
		return err
	}
	alloc, ok := mgr.GetByDesktopID(desktopID)
	if !ok || alloc.Mux == nil {
		return fmt.Errorf("desktop %q not found on broker %q", desktopID, brokerID)
	}
	alloc.Mux.RequireFreshObservation()
	return nil
}

// UpdatePrincipalRole updates the cached role of live viewer connections for
// principalID atomically under the multiplexer lock.
func (a *LocalBrokerAdapter) UpdatePrincipalRole(ctx context.Context, brokerID, desktopID, principalID, newRole string) error {
	mgr, err := a.lookup(brokerID)
	if err != nil {
		return err
	}
	alloc, ok := mgr.GetByDesktopID(desktopID)
	if !ok || alloc.Mux == nil {
		return nil
	}
	alloc.Mux.UpdatePrincipalRole(principalID, newRole)
	return nil
}

// DisconnectPrincipal immediately closes all live viewer streams for principalID.
func (a *LocalBrokerAdapter) DisconnectPrincipal(ctx context.Context, brokerID, desktopID, principalID string) error {
	return a.DisconnectPrincipalBefore(ctx, brokerID, desktopID, principalID, time.Time{})
}

// DisconnectPrincipalBefore immediately closes all live viewer streams for
// principalID whose grant predates or equals cutoff (or all streams when
// cutoff is zero), preserving connections opened under a newer post-return grant.
func (a *LocalBrokerAdapter) DisconnectPrincipalBefore(ctx context.Context, brokerID, desktopID, principalID string, cutoff time.Time) error {
	mgr, err := a.lookup(brokerID)
	if err != nil {
		return err
	}
	alloc, ok := mgr.GetByDesktopID(desktopID)
	if !ok || alloc.Mux == nil {
		return nil
	}
	alloc.Mux.DisconnectPrincipalBefore(principalID, cutoff)
	return nil
}

// PauseAndCloseAllLiveDesktops immediately pauses control (releasing held
// input) and closes all live viewer streams across every registered broker
// without tearing down the underlying desktop allocations.
func (a *LocalBrokerAdapter) PauseAndCloseAllLiveDesktops(ctx context.Context) error {
	a.mu.RLock()
	mgrs := make([]*desktop.BrokerDesktopManager, 0, len(a.brokers))
	for id, reg := range a.brokers {
		if a.unreachable[id] || reg.mgr == nil {
			continue
		}
		mgrs = append(mgrs, reg.mgr)
	}
	a.mu.RUnlock()
	for _, mgr := range mgrs {
		mgr.PauseAndCloseAllViewers()
	}
	return nil
}

// StreamStatus returns the live gate & capture readiness snapshot.
func (a *LocalBrokerAdapter) StreamStatus(ctx context.Context, brokerID, desktopID string) (desktop.GateStatus, bool) {
	mgr, err := a.lookup(brokerID)
	if err != nil {
		return desktop.GateStatus{ControlPaused: true, GrayScreenDetected: true}, false
	}
	alloc, ok := mgr.GetByDesktopID(desktopID)
	if !ok || alloc.Mux == nil {
		return desktop.GateStatus{ControlPaused: true, GrayScreenDetected: true}, false
	}
	return alloc.Mux.Status(), true
}

// ServeStreamAuthorized proxies an authenticated WebSocket viewer connection
// directly to the broker's single-capture SessionMultiplexer with origin
// validation and an atomic pre-registration participant recheck.
func (a *LocalBrokerAdapter) ServeStreamAuthorized(
	w http.ResponseWriter,
	r *http.Request,
	brokerID, desktopID string,
	ident desktop.ViewerIdentity,
	checkOrigin func(*http.Request) bool,
	recheck func() (string, bool),
) error {
	mgr, err := a.lookup(brokerID)
	if err != nil {
		http.Error(w, "desktop host unavailable", http.StatusServiceUnavailable)
		return err
	}
	if mgr.SourceUnverified() {
		http.Error(w, "desktop source unverified", http.StatusConflict)
		return desktop.ErrUnverifiedSource
	}
	alloc, ok := mgr.GetByDesktopID(desktopID)
	if !ok || alloc.Mux == nil {
		http.Error(w, "desktop session not found", http.StatusNotFound)
		return fmt.Errorf("desktop %q not found on broker %q", desktopID, brokerID)
	}
	if checkOrigin != nil {
		alloc.Mux.SetCheckOrigin(checkOrigin)
	}
	return alloc.Mux.ServeViewerWSAuthorized(w, r, ident, recheck)
}

// ExcludedFromAutoPlacement reports whether brokerID's desktop source is
// bound to a single project (fixed console) and must be skipped by generic
// placement. Unknown brokers are not excluded.
func (a *LocalBrokerAdapter) ExcludedFromAutoPlacement(brokerID string) bool {
	mgr, ok := a.manager(brokerID)
	return ok && mgr.ExcludedFromAutoPlacement()
}

// DesktopSourceUnverified reports whether brokerID's desktop source is an
// unverified fixed console.
func (a *LocalBrokerAdapter) DesktopSourceUnverified(brokerID string) bool {
	mgr, ok := a.manager(brokerID)
	return ok && mgr.SourceUnverified()
}

// DesktopWatchOnly reports whether the live desktop's host gate is Watch only.
// A desktop the broker cannot find reports false on a generic broker (the later
// control step fails on its own), but true on a broker bound to a fixed
// console: after a restart the allocation is not in memory yet while the
// console is still Watch only, so the answer fails closed.
func (a *LocalBrokerAdapter) DesktopWatchOnly(ctx context.Context, brokerID, desktopID string) bool {
	mgr, err := a.lookup(brokerID)
	if err != nil {
		return false
	}
	alloc, ok := mgr.GetByDesktopID(desktopID)
	if !ok || alloc.Mux == nil {
		return mgr.ExcludedFromAutoPlacement()
	}
	return alloc.Mux.Gate().WatchOnly()
}
