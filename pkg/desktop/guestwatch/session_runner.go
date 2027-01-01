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
	"bytes"
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/conduit"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/clock"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/transport"
	conduitv1 "github.com/GoogleCloudPlatform/scion/proto/conduit/v1"
)

// Default periodic check-in and recovery retry budgets for a per-generation
// Watch session runner.
const (
	DefaultInitialCheckDelay  = 2 * time.Second
	DefaultMaxCheckInterval   = 15 * time.Second
	DefaultMaxRecoveryRetries = 5
)

// Fixed safe sentinel errors for per-generation Watch session management and
// post-join credential rotation. Messages deliberately carry no raw tokens,
// JTIs, credentials, or internal filesystem paths.
var (
	ErrRunnerInvalidConfig             = errors.New("guestwatch: invalid session runner configuration")
	ErrRunnerAlreadyStarted            = errors.New("guestwatch: session runner already started")
	ErrRunnerSealed                    = errors.New("guestwatch: session runner sealed")
	ErrRunnerJoinTimeout               = errors.New("guestwatch: session runner shutdown join timed out")
	ErrRunnerUnsettled                 = errors.New("guestwatch: session runner shutdown not yet settled")
	ErrRunnerNotStopped                = errors.New("guestwatch: session runner must be stopped and joined before transition")
	ErrRunnerRetryExhausted            = errors.New("guestwatch: session recovery retry limit exhausted")
	ErrCredentialRotationUnrecoverable = errors.New("guestwatch: workload credential rotation failed closed")
	ErrCredentialRotationInProgress    = errors.New("guestwatch: workload credential rotation already in progress")
	ErrCredentialAlreadyRotated        = errors.New("guestwatch: current owner already consumed credential rotation")
	ErrCredentialOwnerMismatch         = errors.New("guestwatch: runner does not match current credential owner")
	ErrCredentialHandoffRequired       = errors.New("guestwatch: rotated credential handoff required before starting successor")
	ErrCredentialGenerationOrder       = errors.New("guestwatch: successor generation id must exceed current owner")
)

// SessionDialFunc establishes one Conduit LocalSession for the guest.
type SessionDialFunc func(ctx context.Context, cfg conduit.Config, hello *conduitv1.Hello) (conduit.LocalSession, *conduitv1.Welcome, error)

// WorkloadCredential holds the guest's current workload token and its
// Hub-reported expiry.
type WorkloadCredential struct {
	Token  []byte
	Expiry time.Time
}

// CredentialRefreshFunc rotates the current workload credential (T1 -> T2) via
// the external HTTP refresh endpoint. It is invoked only by the external
// lifecycle owner after the retiring generation's SessionRunner has strictly
// joined.
type CredentialRefreshFunc func(ctx context.Context, currentToken []byte) (WorkloadCredential, error)

// CredentialCoordinator serializes external post-join workload credential
// rotation and enforces bounded current-owner state, atomic single-use handoff
// to one strictly newer generation in SessionRunner.Start, and fail-closed
// unrecoverable state when a rotation response is missing, conflicting, or
// ambiguous.
//
// The external lifecycle owner is responsible for retaining one
// CredentialCoordinator per workload credential chain across generation
// transitions.
type CredentialCoordinator struct {
	mu            sync.Mutex
	cred          WorkloadCredential
	owner         *SessionRunner
	ownerGen      uint64
	handoffReady  bool
	rotating      bool
	unrecoverable bool
	refresh       CredentialRefreshFunc
}

// NewCredentialCoordinator creates a coordinator seeded with an initial
// workload credential and HTTP refresh callback.
func NewCredentialCoordinator(initial WorkloadCredential, refresh CredentialRefreshFunc) (*CredentialCoordinator, error) {
	if len(initial.Token) == 0 || initial.Expiry.IsZero() || refresh == nil {
		return nil, ErrRunnerInvalidConfig
	}
	return &CredentialCoordinator{
		cred: WorkloadCredential{
			Token:  append([]byte(nil), initial.Token...),
			Expiry: initial.Expiry,
		},
		refresh: refresh,
	}, nil
}

// LiveToken returns a defensive copy of the current live workload token, or
// nil once credential state has failed closed.
func (c *CredentialCoordinator) LiveToken() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.unrecoverable || len(c.cred.Token) == 0 {
		return nil
	}
	return append([]byte(nil), c.cred.Token...)
}

// Expiry returns the current workload credential expiry, or the zero time once
// credential state has failed closed (causing Guest to refuse Watch streams).
func (c *CredentialCoordinator) Expiry() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.unrecoverable {
		return time.Time{}
	}
	return c.cred.Expiry
}

// Unrecoverable reports whether a previous credential rotation failed closed.
func (c *CredentialCoordinator) Unrecoverable() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.unrecoverable
}

// CanStartRunner is an advisory check returning
// ErrCredentialRotationUnrecoverable if credential rotation has failed closed.
// SessionRunner.Start is decisive and atomically enforces ownership and
// single-use handoff.
func (c *CredentialCoordinator) CanStartRunner() error {
	if c.Unrecoverable() {
		return ErrCredentialRotationUnrecoverable
	}
	return nil
}

// RotateAfterJoin invokes the configured HTTP credential refresh at most once
// for the settled current owner runner, preparing a single-use handoff for one
// strictly newer generation. It refuses rotation if retired is still running
// (ErrRunnerNotStopped), its shutdown join has not yet settled
// (ErrRunnerUnsettled), another rotation is in flight
// (ErrCredentialRotationInProgress), retired is not the current owner
// (ErrCredentialOwnerMismatch), or the current owner already rotated
// (ErrCredentialAlreadyRotated). On any refresh error or
// ambiguous/empty/unchanged/zero-expiry response, it fails closed permanently
// without retrying the previous token or re-redeeming bootstrap state, wipes
// the live credential, and returns ErrCredentialRotationUnrecoverable.
func (c *CredentialCoordinator) RotateAfterJoin(ctx context.Context, retired *SessionRunner) error {
	if retired == nil {
		return ErrRunnerInvalidConfig
	}
	if err := retired.checkSettled(); err != nil {
		return err
	}

	c.mu.Lock()
	if c.unrecoverable || len(c.cred.Token) == 0 {
		c.mu.Unlock()
		return ErrCredentialRotationUnrecoverable
	}
	if c.rotating {
		c.mu.Unlock()
		return ErrCredentialRotationInProgress
	}
	if c.owner != retired {
		c.mu.Unlock()
		return ErrCredentialOwnerMismatch
	}
	if c.handoffReady {
		c.mu.Unlock()
		return ErrCredentialAlreadyRotated
	}
	c.rotating = true
	curToken := append([]byte(nil), c.cred.Token...)
	refreshFn := c.refresh
	c.mu.Unlock()

	next, err := refreshFn(ctx, curToken)

	c.mu.Lock()
	defer c.mu.Unlock()
	c.rotating = false
	if err != nil || len(next.Token) == 0 || bytes.Equal(next.Token, curToken) || next.Expiry.IsZero() {
		c.unrecoverable = true
		c.handoffReady = false
		c.cred = WorkloadCredential{}
		return ErrCredentialRotationUnrecoverable
	}
	c.cred = WorkloadCredential{
		Token:  append([]byte(nil), next.Token...),
		Expiry: next.Expiry,
	}
	c.handoffReady = true
	return nil
}

// claimOwnership atomically validates and transfers coordinator ownership to r.
// Failed preconditions never consume handoffReady. Lock order: caller holds
// r.mu and acquires c.mu; no external work or I/O runs under c.mu.
func (c *CredentialCoordinator) claimOwnership(r *SessionRunner, prev *SessionRunner) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.unrecoverable || len(c.cred.Token) == 0 {
		return ErrCredentialRotationUnrecoverable
	}
	if c.rotating {
		return ErrCredentialRotationInProgress
	}
	if prev == nil {
		// First-start-only nil predecessor.
		if c.owner != nil || c.handoffReady {
			return ErrCredentialHandoffRequired
		}
		c.owner = r
		c.ownerGen = r.genID
		return nil
	}
	if prev != c.owner {
		return ErrCredentialOwnerMismatch
	}
	if !c.handoffReady {
		return ErrCredentialHandoffRequired
	}
	if r.genID <= c.ownerGen {
		return ErrCredentialGenerationOrder
	}
	c.handoffReady = false
	c.owner = r
	c.ownerGen = r.genID
	return nil
}

// SessionRunnerConfig configures a guest-owned per-generation Watch session
// runner bound to a single immutable capture generation.
type SessionRunnerConfig struct {
	// GenerationID is the strictly positive immutable capture generation this
	// runner serves. Required.
	GenerationID uint64
	// Registry is the CaptureRegistry from which NewSessionRunner derives the
	// immutable generation-pinned CaptureSource via Registry.SourceFor(GenerationID)
	// before any dial occurs. Required.
	Registry *CaptureRegistry
	// captureSourceOverride is an unexported test-only seam for unit tests on
	// non-Linux platforms where CaptureRegistry.Publish is unsupported.
	captureSourceOverride CaptureSource
	// Guest is the fresh Guest instance for this generation. NewSessionRunner
	// pins Guest.CaptureSource before any dial occurs. Required.
	Guest *Guest
	// Dial establishes a Conduit LocalSession. Required unless TransportDialer
	// is set.
	Dial SessionDialFunc
	// TransportDialer, when set and Dial is nil, dials sessions via conduit.Dial.
	TransportDialer transport.Dialer
	// Hello builds the Conduit Hello for each dial attempt. Required.
	Hello func() *conduitv1.Hello
	// ConduitConfig is the base Conduit configuration to which Guest.Configure
	// is applied.
	ConduitConfig conduit.Config
	// LiveToken returns the current live workload token for periodic in-band
	// RefreshAuth(liveToken, 0) checks. Required unless Credentials is set.
	LiveToken func() []byte
	// Credentials, when set, binds runner startup to bounded current-owner
	// state and atomic single-use handoff in Start, and supplies LiveToken if
	// LiveToken is nil.
	Credentials *CredentialCoordinator
	// Previous, when set, names the retiring owner runner that must be sealed,
	// settled, and rotated via Credentials.RotateAfterJoin before Start claims
	// ownership. Cleared on the runner after successful Start claim.
	Previous *SessionRunner
	// Clock drives backoff and periodic RefreshAuth timers (default clock.Real).
	Clock clock.Clock
	// Backoff configures exponential reconnect backoff (default &conduit.Backoff{}).
	Backoff *conduit.Backoff
	// InitialCheckDelay is the delay before the first in-band RefreshAuth on a
	// newly established session (0 = DefaultInitialCheckDelay; < 0 rejected).
	InitialCheckDelay time.Duration
	// MaxCheckInterval is the interval between subsequent in-band RefreshAuth
	// sends on an active session (0 = DefaultMaxCheckInterval; < 0 rejected).
	MaxCheckInterval time.Duration
	// MaxRecoveryRetries caps session closures/failures per generation before
	// dialing stops and Watch traffic is refused (0 = DefaultMaxRecoveryRetries;
	// < 0 rejected). Never reset by Welcome, elapsed time, or keepalive.
	MaxRecoveryRetries int
	// OnSession, if set, is invoked in a runner-tracked goroutine for each
	// established session.
	OnSession func(ctx context.Context, s conduit.LocalSession, w *conduitv1.Welcome)
	// OnFailure, if set, is invoked synchronously from the runner's producer
	// goroutine when the runner stops due to a terminal failure (such as retry
	// exhaustion or unrecoverable credential state). OnFailure must not call
	// Stop synchronously (non-reentrant with Stop).
	OnFailure func(err error)
	// Logger receives diagnostics (default slog.Default()).
	Logger *slog.Logger
}

// SessionRunner owns the bounded Conduit dial loop and periodic one-way
// RefreshAuth sender for one immutable capture generation. It enforces strict
// reserve-before-launch goroutine joining on Stop(ctx) and never rotates HTTP
// workload credentials itself.
type SessionRunner struct {
	genID              uint64
	dial               SessionDialFunc
	hello              func() *conduitv1.Hello
	conduitCfg         conduit.Config
	liveToken          func() []byte
	credentials        *CredentialCoordinator
	clk                clock.Clock
	backoff            *conduit.Backoff
	initialCheckDelay  time.Duration
	maxCheckInterval   time.Duration
	maxRecoveryRetries int
	onSession          func(ctx context.Context, s conduit.LocalSession, w *conduitv1.Welcome)
	onFailure          func(err error)
	logger             *slog.Logger

	mu         sync.Mutex
	previous   *SessionRunner
	started    bool
	sealed     bool
	settled    bool
	unsettled  bool
	err        error
	genCtx     context.Context
	genCancel  context.CancelFunc
	active     map[conduit.LocalSession]struct{}
	wg         sync.WaitGroup
	joinOnce   sync.Once
	settleOnce sync.Once
	settledCh  chan struct{}
}

// NewSessionRunner validates static cfg fields, binds cfg.Guest to the
// immutable generation-pinned CaptureSource (derived from
// cfg.Registry.SourceFor(cfg.GenerationID)) before any dial can occur, and
// returns a ready SessionRunner. Lifecycle predecessor settlement and atomic
// credential handoff are enforced decisively by Start.
func NewSessionRunner(cfg SessionRunnerConfig) (*SessionRunner, error) {
	if cfg.GenerationID == 0 || cfg.Guest == nil || cfg.Hello == nil {
		return nil, ErrRunnerInvalidConfig
	}
	if cfg.InitialCheckDelay < 0 || cfg.MaxCheckInterval < 0 || cfg.MaxRecoveryRetries < 0 {
		return nil, ErrRunnerInvalidConfig
	}

	var source CaptureSource
	if cfg.captureSourceOverride != nil {
		source = cfg.captureSourceOverride
	} else {
		if cfg.Registry == nil {
			return nil, ErrRunnerInvalidConfig
		}
		source = cfg.Registry.SourceFor(cfg.GenerationID)
	}

	dialFn := cfg.Dial
	if dialFn == nil {
		if cfg.TransportDialer == nil {
			return nil, ErrRunnerInvalidConfig
		}
		td := cfg.TransportDialer
		dialFn = func(ctx context.Context, c conduit.Config, h *conduitv1.Hello) (conduit.LocalSession, *conduitv1.Welcome, error) {
			s, w, err := conduit.Dial(ctx, td, c, h)
			if err != nil {
				return nil, nil, err
			}
			ls, ok := s.(conduit.LocalSession)
			if !ok {
				_ = s.Close()
				return nil, nil, ErrRunnerInvalidConfig
			}
			return ls, w, nil
		}
	}

	liveToken := cfg.LiveToken
	if liveToken == nil {
		if cfg.Credentials == nil {
			return nil, ErrRunnerInvalidConfig
		}
		liveToken = cfg.Credentials.LiveToken
	}

	clk := cfg.Clock
	if clk == nil {
		clk = clock.Real()
	}
	bo := cfg.Backoff
	if bo == nil {
		bo = &conduit.Backoff{}
	}
	initialDelay := cfg.InitialCheckDelay
	if initialDelay == 0 {
		initialDelay = DefaultInitialCheckDelay
	}
	maxInterval := cfg.MaxCheckInterval
	if maxInterval == 0 {
		maxInterval = DefaultMaxCheckInterval
	}
	maxRetries := cfg.MaxRecoveryRetries
	if maxRetries == 0 {
		maxRetries = DefaultMaxRecoveryRetries
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}

	// Pin Guest to this generation's CaptureSource strictly before any dial.
	cfg.Guest.CaptureSource = source
	conduitCfg := cfg.Guest.Configure(cfg.ConduitConfig)

	return &SessionRunner{
		genID:              cfg.GenerationID,
		dial:               dialFn,
		hello:              cfg.Hello,
		conduitCfg:         conduitCfg,
		liveToken:          liveToken,
		credentials:        cfg.Credentials,
		previous:           cfg.Previous,
		clk:                clk,
		backoff:            bo,
		initialCheckDelay:  initialDelay,
		maxCheckInterval:   maxInterval,
		maxRecoveryRetries: maxRetries,
		onSession:          cfg.OnSession,
		onFailure:          cfg.OnFailure,
		logger:             logger,
		active:             make(map[conduit.LocalSession]struct{}),
		settledCh:          make(chan struct{}),
	}, nil
}

// GenerationID returns the immutable capture generation ID bound to this runner.
func (r *SessionRunner) GenerationID() uint64 { return r.genID }

// Start decisively validates predecessor settlement, atomically claims
// single-use credential ownership when Credentials is configured, clears the
// predecessor reference, reserves the dial producer goroutine serialized
// against Stop, and launches the producer under parentCtx. Start may succeed
// at most once.
func (r *SessionRunner) Start(parentCtx context.Context) error {
	if parentCtx == nil {
		return ErrRunnerInvalidConfig
	}

	r.mu.Lock()
	if r.sealed {
		r.mu.Unlock()
		return ErrRunnerSealed
	}
	if r.started {
		r.mu.Unlock()
		return ErrRunnerAlreadyStarted
	}
	prev := r.previous
	r.mu.Unlock()

	if prev != nil {
		if err := prev.checkSettled(); err != nil {
			return err
		}
	}

	// Serialize runner state check, credential ownership claim, and producer
	// reservation (wg.Add(1)) against Stop under r.mu.
	r.mu.Lock()
	if r.sealed {
		r.mu.Unlock()
		return ErrRunnerSealed
	}
	if r.started {
		r.mu.Unlock()
		return ErrRunnerAlreadyStarted
	}
	if r.credentials != nil {
		if err := r.credentials.claimOwnership(r, prev); err != nil {
			r.mu.Unlock()
			return err
		}
	}
	r.previous = nil
	r.started = true
	r.genCtx, r.genCancel = context.WithCancel(parentCtx)
	// Reserve producer goroutine under r.mu before launching.
	r.wg.Add(1)
	r.mu.Unlock()

	go r.runLoop()
	return nil
}

// Stop seals the runner, cancels its generation context, actively closes all
// active transports outside locks to unblock any blocked sends, and waits
// boundedly under ctx for every reserved goroutine to exit. If ctx expires
// before all goroutines exit, Stop retains ownership (marking the runner
// unsettled, which blocks credential rotation and replacement runners until
// settled) and returns ErrRunnerJoinTimeout. Calling Stop again after the
// goroutines exit observes settled state and returns nil.
func (r *SessionRunner) Stop(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}

	r.mu.Lock()
	wasStarted := r.started
	r.sealed = true
	cancel := r.genCancel
	toClose := make([]conduit.LocalSession, 0, len(r.active))
	for s := range r.active {
		toClose = append(toClose, s)
	}
	if !wasStarted {
		r.settled = true
		r.unsettled = false
		r.mu.Unlock()
		r.closeSettled()
		return nil
	}
	r.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	// Actively close all active transports outside locks to unblock blocked
	// RefreshAuth or stream writes.
	for _, s := range toClose {
		_ = s.Close()
	}

	r.joinOnce.Do(func() {
		go func() {
			r.wg.Wait()
			r.markSettled()
		}()
	})

	select {
	case <-r.settledCh:
		return nil
	case <-ctx.Done():
		r.mu.Lock()
		if !r.settled {
			r.unsettled = true
		}
		r.mu.Unlock()
		return ErrRunnerJoinTimeout
	}
}

// Err returns the terminal failure recorded by the runner, if any.
func (r *SessionRunner) Err() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.err
}

// IsSettled reports whether the runner has been sealed and all owned
// goroutines have strictly exited.
func (r *SessionRunner) IsSettled() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.settled
}

// IsUnsettled reports whether a bounded Stop timed out before all owned
// goroutines exited and ownership is still retained.
func (r *SessionRunner) IsUnsettled() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.unsettled && !r.settled
}

// Done returns a channel closed once Stop has strictly joined all owned
// goroutines.
func (r *SessionRunner) Done() <-chan struct{} {
	return r.settledCh
}

func (r *SessionRunner) checkSettled() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.sealed {
		return ErrRunnerNotStopped
	}
	if !r.settled {
		return ErrRunnerUnsettled
	}
	return nil
}

func (r *SessionRunner) markSettled() {
	r.mu.Lock()
	r.settled = true
	r.unsettled = false
	r.mu.Unlock()
	r.closeSettled()
}

func (r *SessionRunner) closeSettled() {
	r.settleOnce.Do(func() {
		close(r.settledCh)
	})
}

func (r *SessionRunner) isSealed() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.sealed
}

// tryLaunchAuxiliary reserves and launches an auxiliary goroutine under r.mu
// only while the runner is not sealed. Used internally and in late-entry tests.
func (r *SessionRunner) tryLaunchAuxiliary(fn func()) bool {
	r.mu.Lock()
	if r.sealed {
		r.mu.Unlock()
		return false
	}
	r.wg.Add(1)
	r.mu.Unlock()
	go func() {
		defer r.wg.Done()
		fn()
	}()
	return true
}

func (r *SessionRunner) trySpawnSession(s conduit.LocalSession, w *conduitv1.Welcome) bool {
	r.mu.Lock()
	if r.sealed {
		r.mu.Unlock()
		_ = s.Close()
		return false
	}
	r.active[s] = struct{}{}
	n := 1
	if r.onSession != nil {
		n++
	}
	// Reserve every session worker under r.mu before launching.
	r.wg.Add(n)
	r.mu.Unlock()

	go r.runSession(s)
	if r.onSession != nil {
		go r.runOnSession(s, w)
	}
	return true
}

func (r *SessionRunner) runOnSession(s conduit.LocalSession, w *conduitv1.Welcome) {
	defer r.wg.Done()
	r.onSession(r.genCtx, s, w)
}

func (r *SessionRunner) runSession(s conduit.LocalSession) {
	defer func() {
		r.mu.Lock()
		delete(r.active, s)
		r.mu.Unlock()
		r.wg.Done()
	}()
	r.runRefreshLoop(s)
	<-s.Done()
}

// runRefreshLoop sends periodic one-way in-band RefreshAuth(liveToken, 0)
// frames on s. It never rotates HTTP credentials and never infers positive
// acceptance or resets retry budgets from RefreshAuth returning nil.
func (r *SessionRunner) runRefreshLoop(s conduit.LocalSession) {
	delay := r.initialCheckDelay
	for {
		ch, stop := clock.After(r.clk, delay)
		select {
		case <-ch:
		case <-s.Done():
			stop()
			return
		case <-r.genCtx.Done():
			stop()
			return
		}
		if r.genCtx.Err() != nil || r.isSealed() {
			return
		}
		tok := r.liveToken()
		if len(tok) > 0 {
			if err := s.RefreshAuth(tok, 0); err != nil {
				return
			}
		}
		delay = r.maxCheckInterval
	}
}

func (r *SessionRunner) waitBackoff(d time.Duration) bool {
	if d <= 0 {
		return r.genCtx.Err() == nil && !r.isSealed()
	}
	ch, stop := clock.After(r.clk, d)
	defer stop()
	select {
	case <-ch:
		return r.genCtx.Err() == nil && !r.isSealed()
	case <-r.genCtx.Done():
		return false
	}
}

func (r *SessionRunner) failTerminal(termErr error) {
	r.mu.Lock()
	r.sealed = true
	if r.err == nil {
		r.err = termErr
	}
	cancel := r.genCancel
	toClose := make([]conduit.LocalSession, 0, len(r.active))
	for s := range r.active {
		toClose = append(toClose, s)
	}
	r.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	for _, s := range toClose {
		_ = s.Close()
	}
	if r.onFailure != nil {
		r.onFailure(termErr)
	}
}

func (r *SessionRunner) runLoop() {
	defer r.wg.Done()
	var retries int
	for {
		if r.genCtx.Err() != nil || r.isSealed() {
			return
		}
		if r.credentials != nil && r.credentials.Unrecoverable() {
			r.failTerminal(ErrCredentialRotationUnrecoverable)
			return
		}
		s, w, err := r.dial(r.genCtx, r.conduitCfg, r.hello())
		if err != nil {
			if r.genCtx.Err() != nil || r.isSealed() {
				return
			}
			retries++
			if retries > r.maxRecoveryRetries {
				r.failTerminal(ErrRunnerRetryExhausted)
				return
			}
			if !r.waitBackoff(r.backoff.Next()) {
				return
			}
			continue
		}
		if !r.trySpawnSession(s, w) {
			return
		}
		select {
		case <-s.Done():
		case <-s.GoAwayReceived():
		case <-r.genCtx.Done():
			return
		}
		if r.genCtx.Err() != nil || r.isSealed() {
			return
		}
		// Never reset retries on Welcome, elapsed time, keepalive, or
		// one-way RefreshAuth returning nil.
		retries++
		if retries > r.maxRecoveryRetries {
			r.failTerminal(ErrRunnerRetryExhausted)
			return
		}
		if !r.waitBackoff(r.backoff.Next()) {
			return
		}
	}
}
