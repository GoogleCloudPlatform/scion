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

package guestwatch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"
)

// Fixed safe sentinel errors for guest-local capture operations. Their messages
// deliberately contain no raw paths, PIDs, UIDs, or OS error text because
// HandleStreamOpen logs capture acquisition errors.
var (
	ErrCaptureUnavailable        = errors.New("guestwatch: capture source unavailable")
	ErrCaptureUnsupported        = errors.New("guestwatch: local unix capture unsupported on this platform")
	ErrCapturePeerMismatch       = errors.New("guestwatch: capture peer verification failed")
	ErrCaptureRetired            = errors.New("guestwatch: capture generation retired")
	ErrCaptureGenerationOrder    = errors.New("guestwatch: capture generation id must be strictly monotonic")
	ErrCaptureGenerationDraining = errors.New("guestwatch: previous capture generation is still draining")
	ErrCaptureInvalidEndpoint    = errors.New("guestwatch: invalid capture endpoint")
	ErrCaptureDrainTimeout       = errors.New("guestwatch: capture generation drain did not complete")
)

// CaptureSource acquires a generation-bound capture connection for a watch
// stream. Once configured on Guest, any error denies the stream immediately
// without falling back to DialCapture.
type CaptureSource interface {
	Acquire(ctx context.Context) (io.ReadWriteCloser, CaptureLease, error)
}

// CaptureLease binds an acquired capture connection to its owning capture
// generation lifecycle.
type CaptureLease interface {
	// GenerationID returns the owning generation identifier.
	GenerationID() uint64
	// Live reports whether the owning generation is still active. This is an
	// early-refusal optimization only, not a quiescence proof.
	Live() bool
	// Recheck atomically verifies under the registry lock that the owning
	// generation is still active and its child has not signaled exit.
	Recheck() error
	// Commit atomically verifies generation liveness under the registry lock
	// and runs fn while holding it. Callers holding Guest.mu preserve the
	// strict Guest.mu -> reg.mu lock order.
	Commit(fn func()) error
	// Bind atomically verifies generation liveness under the registry lock and
	// attaches onRetire to run (outside the registry lock) when the generation
	// retires. Callers holding Guest.mu preserve Guest.mu -> reg.mu lock order.
	Bind(onRetire func()) error
	// BeginWrite reserves write admission for a single write against
	// generation retirement. Every true return must be paired with EndWrite
	// once that single write completes.
	BeginWrite() bool
	// EndWrite releases a single write reservation acquired by BeginWrite.
	EndWrite()
	// Release releases the lease's pending/active work slot on the generation
	// exactly once (idempotent).
	Release()
}

// CaptureEndpoint describes a supervisor-owned guest-local Unix capture
// listener for one capture generation.
type CaptureEndpoint struct {
	// SocketPath is the absolute path to the Unix stream socket inside a 0700
	// generation directory (distinct from any control socket).
	SocketPath string
	// PeerUID is the expected Unix peer UID verified via SO_PEERCRED.
	PeerUID uint32
	// PeerPID is the expected Unix peer PID verified via SO_PEERCRED.
	PeerPID int
	// ExitCh is closed when the owning capture child process exits. Required so
	// child exit triggers automatic retirement even when no further dial arrives.
	ExitCh <-chan struct{}
	// ProcessAlive optionally performs an additional live-child check outside
	// all registry locks after SO_PEERCRED verification.
	ProcessAlive func() bool
}

type genState uint8

const (
	genActive genState = iota
	genDraining
	genRetired
)

// CaptureRegistry manages guest-local capture generations through the single
// shared lifecycle active -> draining -> retired.
type CaptureRegistry struct {
	// ChildExitRetireTimeout, when > 0, bounds the automatic Retire call
	// triggered when an active generation's ExitCh closes.
	ChildExitRetireTimeout time.Duration

	mu          sync.Mutex
	current     *captureGen
	lastGenID   uint64
	nextLeaseID uint64

	// Unexported test hooks (nil in production) for deterministic barrier tests.
	onBeforePeerCheck       func(genID uint64)
	onAfterPeerCheck        func(genID uint64)
	onRetireBeforeCallbacks func(genID uint64)
}

// NewCaptureRegistry returns an empty CaptureRegistry ready for supervisor
// generation publication.
func NewCaptureRegistry() *CaptureRegistry {
	return &CaptureRegistry{}
}

type captureGen struct {
	id       uint64
	endpoint CaptureEndpoint

	state  genState
	active atomic.Bool

	pending          int
	inFlightWrites   int
	pendingCallbacks int
	callbacks        map[uint64]func()

	drained      chan struct{}
	drainClosed  bool
	stopWatch    chan struct{}
	watchStopped bool
}

func (g *captureGen) childExited() bool {
	if g.endpoint.ExitCh == nil {
		return true
	}
	select {
	case <-g.endpoint.ExitCh:
		return true
	default:
		return false
	}
}

// Publish registers a new active capture generation. genID must be strictly
// greater than any previously published generation ID, and any prior generation
// must have completely drained to retired before the next generation can be
// published.
func (r *CaptureRegistry) Publish(genID uint64, endpoint CaptureEndpoint) error {
	if !captureUnixSupported() {
		return ErrCaptureUnsupported
	}
	if genID == 0 || endpoint.SocketPath == "" || endpoint.PeerPID <= 0 || endpoint.ExitCh == nil {
		return ErrCaptureInvalidEndpoint
	}

	r.mu.Lock()
	if genID <= r.lastGenID {
		r.mu.Unlock()
		return ErrCaptureGenerationOrder
	}
	if r.current != nil && r.current.state != genRetired {
		r.mu.Unlock()
		return ErrCaptureGenerationDraining
	}
	gen := &captureGen{
		id:        genID,
		endpoint:  endpoint,
		state:     genActive,
		callbacks: make(map[uint64]func()),
		drained:   make(chan struct{}),
		stopWatch: make(chan struct{}),
	}
	gen.active.Store(true)
	r.current = gen
	r.lastGenID = genID
	r.mu.Unlock()

	go r.watchChildExit(gen)
	return nil
}

func (r *CaptureRegistry) watchChildExit(gen *captureGen) {
	select {
	case <-gen.endpoint.ExitCh:
		ctx := context.Background()
		var cancel context.CancelFunc
		if r.ChildExitRetireTimeout > 0 {
			ctx, cancel = context.WithTimeout(ctx, r.ChildExitRetireTimeout)
			defer cancel()
		}
		_ = r.Retire(ctx, gen.id)
	case <-gen.stopWatch:
		return
	}
}

// SourceFor returns an immutable CaptureSource pinned to genID. Any Acquire
// call when genID == 0, no generation is active, the active generation's ID
// differs from genID, the generation is not active, or its child has exited
// fails closed immediately with ErrCaptureUnavailable and zero dials to any
// successor generation.
func (r *CaptureRegistry) SourceFor(genID uint64) CaptureSource {
	return &pinnedCaptureSource{reg: r, genID: genID}
}

type pinnedCaptureSource struct {
	reg   *CaptureRegistry
	genID uint64
}

func (s *pinnedCaptureSource) Acquire(ctx context.Context) (io.ReadWriteCloser, CaptureLease, error) {
	return s.reg.acquire(ctx, s.genID, true)
}

// Acquire implements CaptureSource. It snapshots the active generation and
// registers pending work before dialing, then validates and dials the Unix
// capture endpoint outside all locks.
func (r *CaptureRegistry) Acquire(ctx context.Context) (io.ReadWriteCloser, CaptureLease, error) {
	return r.acquire(ctx, 0, false)
}

func (r *CaptureRegistry) acquire(ctx context.Context, pinnedGenID uint64, pinned bool) (io.ReadWriteCloser, CaptureLease, error) {
	if r == nil {
		return nil, nil, ErrCaptureUnavailable
	}
	if pinned && pinnedGenID == 0 {
		return nil, nil, ErrCaptureUnavailable
	}
	if !captureUnixSupported() {
		return nil, nil, ErrCaptureUnsupported
	}

	r.mu.Lock()
	gen := r.current
	if gen == nil {
		r.mu.Unlock()
		return nil, nil, ErrCaptureUnavailable
	}
	if pinned {
		if gen.id != pinnedGenID || gen.state != genActive || gen.childExited() {
			r.mu.Unlock()
			return nil, nil, ErrCaptureUnavailable
		}
	} else if gen.state != genActive || gen.childExited() {
		r.mu.Unlock()
		return nil, nil, ErrCaptureRetired
	}
	ep := gen.endpoint
	genID := gen.id
	gen.pending++
	r.nextLeaseID++
	leaseID := r.nextLeaseID
	beforePeer := r.onBeforePeerCheck
	afterPeer := r.onAfterPeerCheck
	r.mu.Unlock()

	conn, err := dialCaptureUnix(ctx, ep, func() {
		if beforePeer != nil {
			beforePeer(genID)
		}
	})
	if err != nil {
		r.releasePending(gen, leaseID)
		return nil, nil, err
	}
	// Deny already-signaled child exit even before the retirement callback runs.
	if gen.childExited() {
		_ = conn.Close()
		r.releasePending(gen, leaseID)
		if pinned {
			return nil, nil, ErrCaptureUnavailable
		}
		return nil, nil, ErrCaptureRetired
	}
	if afterPeer != nil {
		afterPeer(genID)
	}

	return conn, &registryLease{reg: r, gen: gen, id: leaseID}, nil
}

// Retire transitions genID to draining, detaches stream retirement callbacks
// under reg.mu, invokes those callbacks outside reg.mu, and waits boundedly
// for all pending dials, bound streams, in-flight write reservations, and
// callbacks to drain. If ctx expires before drain completes, genID remains in
// draining (blocking Publish of any subsequent generation) and Retire returns
// an error wrapping ErrCaptureDrainTimeout.
func (r *CaptureRegistry) Retire(ctx context.Context, genID uint64) error {
	r.mu.Lock()
	gen := r.current
	if gen == nil || gen.id != genID {
		if genID > 0 && genID <= r.lastGenID {
			r.mu.Unlock()
			return nil
		}
		r.mu.Unlock()
		return ErrCaptureUnavailable
	}
	if gen.state == genRetired {
		r.mu.Unlock()
		return nil
	}
	if gen.state == genActive {
		gen.state = genDraining
		gen.active.Store(false)
		if !gen.watchStopped {
			gen.watchStopped = true
			close(gen.stopWatch)
		}
	}
	cbs := make([]func(), 0, len(gen.callbacks))
	for _, cb := range gen.callbacks {
		cbs = append(cbs, cb)
	}
	clear(gen.callbacks)
	gen.pendingCallbacks += len(cbs)
	r.maybeFinishDrainLocked(gen)
	drained := gen.drained
	beforeCbs := r.onRetireBeforeCallbacks
	r.mu.Unlock()

	if beforeCbs != nil {
		beforeCbs(genID)
	}
	for _, cb := range cbs {
		go func(fn func()) {
			defer func() {
				r.mu.Lock()
				gen.pendingCallbacks--
				r.maybeFinishDrainLocked(gen)
				r.mu.Unlock()
			}()
			fn()
		}(cb)
	}

	select {
	case <-drained:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("%w: %v", ErrCaptureDrainTimeout, ctx.Err())
	}
}

func (r *CaptureRegistry) releasePending(gen *captureGen, leaseID uint64) {
	r.mu.Lock()
	delete(gen.callbacks, leaseID)
	gen.pending--
	r.maybeFinishDrainLocked(gen)
	r.mu.Unlock()
}

func (r *CaptureRegistry) maybeFinishDrainLocked(gen *captureGen) {
	if gen.state != genDraining {
		return
	}
	if gen.pending == 0 && gen.inFlightWrites == 0 && gen.pendingCallbacks == 0 {
		gen.state = genRetired
		if !gen.drainClosed {
			gen.drainClosed = true
			close(gen.drained)
		}
	}
}

func (r *CaptureRegistry) isDrainingOrRetired(genID uint64) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.current == nil || r.current.id != genID {
		return genID > 0 && genID <= r.lastGenID
	}
	return r.current.state != genActive
}

// registryLease is one stream's lease against a single captureGen.
type registryLease struct {
	reg      *CaptureRegistry
	gen      *captureGen
	id       uint64
	released bool
}

func (l *registryLease) GenerationID() uint64 { return l.gen.id }

func (l *registryLease) Live() bool {
	return l.gen.active.Load() && !l.gen.childExited()
}

func (l *registryLease) Recheck() error {
	l.reg.mu.Lock()
	defer l.reg.mu.Unlock()
	if l.released || l.gen.state != genActive || l.gen.childExited() {
		return ErrCaptureRetired
	}
	return nil
}

func (l *registryLease) Commit(fn func()) error {
	l.reg.mu.Lock()
	defer l.reg.mu.Unlock()
	if l.released || l.gen.state != genActive || l.gen.childExited() {
		return ErrCaptureRetired
	}
	if fn != nil {
		fn()
	}
	return nil
}

func (l *registryLease) Bind(onRetire func()) error {
	l.reg.mu.Lock()
	defer l.reg.mu.Unlock()
	if l.released || l.gen.state != genActive || l.gen.childExited() {
		return ErrCaptureRetired
	}
	if onRetire != nil {
		l.gen.callbacks[l.id] = onRetire
	}
	return nil
}

func (l *registryLease) BeginWrite() bool {
	l.reg.mu.Lock()
	defer l.reg.mu.Unlock()
	if l.released || l.gen.state != genActive || l.gen.childExited() {
		return false
	}
	l.gen.inFlightWrites++
	return true
}

func (l *registryLease) EndWrite() {
	l.reg.mu.Lock()
	l.gen.inFlightWrites--
	l.reg.maybeFinishDrainLocked(l.gen)
	l.reg.mu.Unlock()
}

func (l *registryLease) Release() {
	l.reg.mu.Lock()
	if l.released {
		l.reg.mu.Unlock()
		return
	}
	l.released = true
	delete(l.gen.callbacks, l.id)
	l.gen.pending--
	l.reg.maybeFinishDrainLocked(l.gen)
	l.reg.mu.Unlock()
}
