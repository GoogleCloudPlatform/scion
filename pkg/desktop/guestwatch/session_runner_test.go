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

//go:build !no_sqlite

package guestwatch

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/conduit"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/grant"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/relay/relaytest"
	conduitv1 "github.com/GoogleCloudPlatform/scion/proto/conduit/v1"
)

// memCaptureRegistry is a cross-platform in-memory generation-pinned
// CaptureSource used by OS-agnostic session runner tests. Linux-specific
// tests in session_runner_linux_test.go exercise CaptureRegistry.SourceFor
// directly against real SO_PEERCRED Unix sockets.
type memCaptureRegistry struct {
	mu        sync.Mutex
	activeGen uint64
	gens      map[uint64]*memCaptureGen
}

type memCaptureGen struct {
	id        uint64
	srv       *captureServer
	retired   atomic.Bool
	mu        sync.Mutex
	callbacks []func()
}

func newMemCaptureRegistry() *memCaptureRegistry {
	return &memCaptureRegistry{gens: make(map[uint64]*memCaptureGen)}
}

func (m *memCaptureRegistry) publish(genID uint64, srv *captureServer) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.gens[genID] = &memCaptureGen{id: genID, srv: srv}
	m.activeGen = genID
}

func (m *memCaptureRegistry) retire(genID uint64) {
	m.mu.Lock()
	g := m.gens[genID]
	if m.activeGen == genID {
		m.activeGen = 0
	}
	m.mu.Unlock()
	if g == nil {
		return
	}
	g.retired.Store(true)
	g.mu.Lock()
	cbs := append([]func(){}, g.callbacks...)
	g.callbacks = nil
	g.mu.Unlock()
	for _, cb := range cbs {
		cb()
	}
}

func (m *memCaptureRegistry) sourceFor(genID uint64) CaptureSource {
	return &memPinnedSource{reg: m, genID: genID}
}

type memPinnedSource struct {
	reg   *memCaptureRegistry
	genID uint64
}

func (s *memPinnedSource) Acquire(ctx context.Context) (io.ReadWriteCloser, CaptureLease, error) {
	s.reg.mu.Lock()
	g := s.reg.gens[s.genID]
	ok := s.genID != 0 && s.reg.activeGen == s.genID && g != nil && !g.retired.Load()
	s.reg.mu.Unlock()
	if !ok {
		return nil, nil, ErrCaptureUnavailable
	}
	conn, err := g.srv.dial(ctx)
	if err != nil {
		return nil, nil, err
	}
	if g.retired.Load() {
		_ = conn.Close()
		return nil, nil, ErrCaptureUnavailable
	}
	return conn, &memCaptureLease{gen: g}, nil
}

type memCaptureLease struct {
	gen *memCaptureGen
}

func (l *memCaptureLease) GenerationID() uint64 { return l.gen.id }
func (l *memCaptureLease) Live() bool           { return !l.gen.retired.Load() }
func (l *memCaptureLease) Recheck() error {
	if l.gen.retired.Load() {
		return ErrCaptureRetired
	}
	return nil
}
func (l *memCaptureLease) Commit(fn func()) error {
	if l.gen.retired.Load() {
		return ErrCaptureRetired
	}
	if fn != nil {
		fn()
	}
	return nil
}
func (l *memCaptureLease) Bind(onRetire func()) error {
	l.gen.mu.Lock()
	defer l.gen.mu.Unlock()
	if l.gen.retired.Load() {
		return ErrCaptureRetired
	}
	if onRetire != nil {
		l.gen.callbacks = append(l.gen.callbacks, onRetire)
	}
	return nil
}
func (l *memCaptureLease) BeginWrite() bool { return !l.gen.retired.Load() }
func (l *memCaptureLease) EndWrite()        {}
func (l *memCaptureLease) Release()         {}

func zeroJitterBackoff() *conduit.Backoff {
	return &conduit.Backoff{
		Base: time.Millisecond,
		Max:  time.Millisecond,
		Rand: func(int64) int64 { return 0 },
	}
}

func dialRelayNode(node *relaytest.Node, principal string) SessionDialFunc {
	return func(ctx context.Context, cfg conduit.Config, hello *conduitv1.Hello, _ []byte) (conduit.LocalSession, *conduitv1.Welcome, error) {
		return node.Dial(ctx, principal, hello, cfg)
	}
}

func newPinnedGuest(x *world, cred *CredentialCoordinator) *Guest {
	return &Guest{
		AllocationID:     testAlloc,
		ProjectID:        testProject,
		Keys:             x.keys,
		Replay:           x.replay,
		Issuer:           testIssuer,
		Clock:            x.clk,
		CredentialExpiry: cred.Expiry,
		OnDeny: func(_ uint32, d Denial) {
			x.mu.Lock()
			x.denials = append(x.denials, d.Kind)
			x.mu.Unlock()
		},
		OnRenewal: func(id uint32, until time.Time, err error) {
			x.renewals <- renewalOutcome{id, until, err}
		},
	}
}

// Control 1: An unused valid gen-1 grant presented on both the retired
// original transport and the replacement gen-2 transport is rejected with
// 0 dials to gen-2 (distinguishing local session termination from refusal
// observed on a live transport).
func TestOption1_Control1_UnusedPriorGenGrantRejectedZeroSuccessorDials(t *testing.T) {
	x := newWorld(t)
	now := x.clk.Now()
	cred, err := NewCredentialCoordinator(
		WorkloadCredential{Token: []byte("tok-gen-1"), Expiry: now.Add(10 * time.Minute)},
		func(_ context.Context, _ []byte) (WorkloadCredential, error) {
			return WorkloadCredential{Token: []byte("tok-gen-2"), Expiry: now.Add(20 * time.Minute)}, nil
		},
	)
	if err != nil {
		t.Fatal(err)
	}

	mreg := newMemCaptureRegistry()
	cap1 := newCaptureServer(t)
	cap1.marker.Store(0x11)
	mreg.publish(1, cap1)

	wel1Ch := make(chan *conduitv1.Welcome, 2)
	runner1, err := NewSessionRunner(SessionRunnerConfig{
		GenerationID:          1,
		captureSourceOverride: mreg.sourceFor(1),
		Guest:                 newPinnedGuest(x, cred),
		Dial:                  dialRelayNode(x.node, "guest"),
		Incarnation:           testInc,
		Credentials:           cred,
		Clock:                 x.clk,
		Backoff:               zeroJitterBackoff(),
		OnSession: func(_ context.Context, _ conduit.LocalSession, w *conduitv1.Welcome) {
			wel1Ch <- w
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := runner1.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	wel1 := relaytest.Wait(t, wel1Ch, "gen-1 welcome")

	// Mint a valid unused gen-1 grant bound to (SessionID_1, E1).
	c1 := x.claims(wel1, time.Minute)
	c1.JTI, _ = grant.NewJTI()
	unusedGrant1 := x.mint(c1)

	// Rotate gen-1 -> gen-2: invalidate gen-1, stop & strictly join runner1,
	// rotate workload credential T1 -> T2, publish gen-2, start runner2.
	mreg.retire(1)
	stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := runner1.Stop(stopCtx); err != nil {
		t.Fatalf("runner1.Stop: %v", err)
	}
	if err := cred.RotateAfterJoin(context.Background(), runner1); err != nil {
		t.Fatalf("RotateAfterJoin: %v", err)
	}

	cap2 := newCaptureServer(t)
	cap2.marker.Store(0x22)
	mreg.publish(2, cap2)

	wel2Ch := make(chan *conduitv1.Welcome, 2)
	runner2, err := NewSessionRunner(SessionRunnerConfig{
		GenerationID:          2,
		captureSourceOverride: mreg.sourceFor(2),
		Guest:                 newPinnedGuest(x, cred),
		Dial:                  dialRelayNode(x.node, "guest"),
		Incarnation:           testInc,
		Credentials:           cred,
		Previous:              runner1,
		Clock:                 x.clk,
		Backoff:               zeroJitterBackoff(),
		InitialCheckDelay:     5 * time.Minute,
		OnSession: func(_ context.Context, _ conduit.LocalSession, w *conduitv1.Welcome) {
			wel2Ch <- w
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := runner2.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = runner2.Stop(stopCtx) }()
	wel2 := relaytest.Wait(t, wel2Ch, "gen-2 welcome")

	// (a) Present unused gen-1 grant on the retired original transport:
	// rejected because the original transport was locally terminated.
	_, _, errRetired := x.open(wel1.GetSessionId(), conduitv1.StreamKind_STREAM_KIND_DESKTOP_WATCH, grant.DesktopWatchParams(), unusedGrant1)
	if errRetired == nil {
		t.Fatal("unused gen-1 grant succeeded on retired original transport")
	}
	if code, _ := closeCode(errRetired); code == conduit.CloseForbidden {
		t.Fatalf("expected transport termination on retired session, got live refusal %d", code)
	}

	// (b) Present unused gen-1 grant on the live replacement gen-2 transport:
	// refused on live transport with 4403 grant_invalid.
	_, _, errLive := x.open(wel2.GetSessionId(), conduitv1.StreamKind_STREAM_KIND_DESKTOP_WATCH, grant.DesktopWatchParams(), unusedGrant1)
	if errLive == nil {
		t.Fatal("unused gen-1 grant succeeded on replacement gen-2 transport")
	}
	if code, reason := closeCode(errLive); code != conduit.CloseForbidden || reason != ReasonGrantInvalid {
		t.Fatalf("replacement transport refusal = %d %q, want 4403 %s", code, reason, ReasonGrantInvalid)
	}

	if dials := cap2.dials.Load(); dials != 0 {
		t.Fatalf("gen-2 capture dialed %d times by unused gen-1 grant, want 0", dials)
	}
}

// Control 2: Pausing HandleStreamOpen between VerifyStreamOpen (guest.go:217)
// and Acquire (guest.go:232) across gen-1 -> gen-2 rotation denies atomically
// with 0 dials to gen-2.
func TestOption1_Control2_PausedVerifiedOpenAcrossRotationZeroSuccessorDials(t *testing.T) {
	x := newWorld(t)
	now := x.clk.Now()
	mreg := newMemCaptureRegistry()
	cap1 := newCaptureServer(t)
	mreg.publish(1, cap1)

	pausedCh := make(chan struct{})
	resumeCh := make(chan struct{})
	var pausedOnce sync.Once

	g1 := &Guest{
		AllocationID:  testAlloc,
		ProjectID:     testProject,
		Keys:          x.keys,
		Replay:        x.replay,
		Issuer:        testIssuer,
		Clock:         x.clk,
		CaptureSource: mreg.sourceFor(1),
		CredentialExpiry: func() time.Time {
			// Guest.HandleStreamOpen calls CredentialExpiry right after
			// VerifyStreamOpen (guest.go:217) and before Acquire (guest.go:232).
			pausedOnce.Do(func() {
				close(pausedCh)
				<-resumeCh
			})
			return now.Add(10 * time.Minute)
		},
	}

	wel1, _ := x.connect(g1)
	c1 := x.claims(wel1, time.Minute)
	c1.JTI, _ = grant.NewJTI()
	grantTok := x.mint(c1)

	openErrCh := make(chan error, 1)
	go func() {
		_, _, err := x.open(wel1.GetSessionId(), conduitv1.StreamKind_STREAM_KIND_DESKTOP_WATCH, grant.DesktopWatchParams(), grantTok)
		openErrCh <- err
	}()

	// Wait deterministically until VerifyStreamOpen has succeeded and execution
	// is paused immediately before CaptureSource.Acquire.
	relaytest.Wait(t, pausedCh, "paused between VerifyStreamOpen and Acquire")

	// Rotate gen-1 -> gen-2 while HandleStreamOpen is paused.
	mreg.retire(1)
	cap2 := newCaptureServer(t)
	mreg.publish(2, cap2)

	// Resume HandleStreamOpen: pinned gen-1 source must fail closed.
	close(resumeCh)
	err := relaytest.Wait(t, openErrCh, "open result after rotation")
	if err == nil {
		t.Fatal("paused gen-1 open succeeded after rotation to gen-2")
	}
	if code, reason := closeCode(err); code != conduit.CloseForbidden || reason != ReasonCaptureUnavail {
		t.Fatalf("close = %d %q, want 4403 %s", code, reason, ReasonCaptureUnavail)
	}
	if dials := cap2.dials.Load(); dials != 0 {
		t.Fatalf("gen-2 capture dialed %d times from paused gen-1 open, want 0", dials)
	}
}

// Control 3: A delayed renewal minted for a gen-1 stream is rejected across
// gen-1 -> gen-2 rotation and leaves the gen-2 stream's deadline unchanged.
func TestOption1_Control3_DelayedRenewalAcrossRotationRejected(t *testing.T) {
	x := newWorld(t)
	now := x.clk.Now()
	cred, err := NewCredentialCoordinator(
		WorkloadCredential{Token: []byte("tok-gen-1"), Expiry: now.Add(10 * time.Minute)},
		func(_ context.Context, _ []byte) (WorkloadCredential, error) {
			return WorkloadCredential{Token: []byte("tok-gen-2"), Expiry: now.Add(20 * time.Minute)}, nil
		},
	)
	if err != nil {
		t.Fatal(err)
	}

	mreg := newMemCaptureRegistry()
	cap1 := newCaptureServer(t)
	cap1.marker.Store(0x11)
	mreg.publish(1, cap1)

	wel1Ch := make(chan *conduitv1.Welcome, 2)
	runner1, err := NewSessionRunner(SessionRunnerConfig{
		GenerationID:          1,
		captureSourceOverride: mreg.sourceFor(1),
		Guest:                 newPinnedGuest(x, cred),
		Dial:                  dialRelayNode(x.node, "guest"),
		Incarnation:           testInc,
		Credentials:           cred,
		Clock:                 x.clk,
		Backoff:               zeroJitterBackoff(),
		OnSession: func(_ context.Context, _ conduit.LocalSession, w *conduitv1.Welcome) {
			wel1Ch <- w
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := runner1.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	wel1 := relaytest.Wait(t, wel1Ch, "gen-1 welcome")

	// Open a live Watch stream on gen-1 and mint a delayed renewal for it.
	v1, ids1, open1 := x.openRunning(wel1, time.Minute)
	delayedRenewal := x.renewal(open1, ids1.StreamID, now.Add(2*time.Minute))

	// Rotate gen-1 -> gen-2.
	mreg.retire(1)
	if code, reason := closeCode(readClosed(t, v1.st)); code != conduit.CloseForbidden || reason != ReasonCaptureUnavail {
		t.Fatalf("gen-1 viewer close = %d %q, want 4403 %s", code, reason, ReasonCaptureUnavail)
	}
	stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := runner1.Stop(stopCtx); err != nil {
		t.Fatalf("runner1.Stop: %v", err)
	}
	if err := cred.RotateAfterJoin(context.Background(), runner1); err != nil {
		t.Fatalf("RotateAfterJoin: %v", err)
	}

	cap2 := newCaptureServer(t)
	cap2.marker.Store(0x22)
	mreg.publish(2, cap2)

	wel2Ch := make(chan *conduitv1.Welcome, 2)
	runner2, err := NewSessionRunner(SessionRunnerConfig{
		GenerationID:          2,
		captureSourceOverride: mreg.sourceFor(2),
		Guest:                 newPinnedGuest(x, cred),
		Dial:                  dialRelayNode(x.node, "guest"),
		Incarnation:           testInc,
		Credentials:           cred,
		Previous:              runner1,
		Clock:                 x.clk,
		Backoff:               zeroJitterBackoff(),
		InitialCheckDelay:     5 * time.Minute,
		OnSession: func(_ context.Context, _ conduit.LocalSession, w *conduitv1.Welcome) {
			wel2Ch <- w
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := runner2.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = runner2.Stop(stopCtx) }()
	wel2 := relaytest.Wait(t, wel2Ch, "gen-2 welcome")

	rs2, _, ok := x.node.Relay.Local(context.Background(), wel2.GetSessionId())
	if !ok {
		t.Fatal("relay missing gen-2 session")
	}
	v2, ids2, _ := x.openRunning(wel2, time.Minute)

	// Deliver delayed gen-1 renewal on gen-2's transport for gen-2's stream.
	if err := rs2.RefreshAuth(delayedRenewal, ids2.StreamID); err != nil {
		t.Fatalf("send delayed renewal: %v", err)
	}
	outcome := x.waitRenewal()
	if outcome.err == nil {
		t.Fatal("delayed gen-1 renewal was accepted on gen-2")
	}
	// Stream still expires at its original 60s deadline (not extended to 120s).
	x.clk.Advance(60 * time.Second)
	if code, reason := closeCode(readClosed(t, v2.st)); code != conduit.CloseUnauthenticated || reason != ReasonExpired {
		t.Fatalf("gen-2 stream close = %d %q, want 4401 %s", code, reason, ReasonExpired)
	}
}

// Control 5(c): Conflicting or lost HTTP credential rotation fails closed
// without retrying T1 or re-redeeming bootstrap, and rotation is refused
// while a runner is still running or its join timed out (unsettled).
func TestOption1_Control5c_ConflictingOrLostRotationFailsClosed(t *testing.T) {
	t.Run("LostOrAmbiguousResponseFailsClosed", func(t *testing.T) {
		const secretT1 = "secret-workload-token-T1-do-not-leak"
		now := time.Now().Truncate(time.Second)

		cases := []struct {
			name string
			fn   CredentialRefreshFunc
		}{
			{
				name: "lost_response_error",
				fn: func(_ context.Context, _ []byte) (WorkloadCredential, error) {
					return WorkloadCredential{}, errors.New("connection reset while rotating " + secretT1)
				},
			},
			{
				name: "empty_token",
				fn: func(_ context.Context, _ []byte) (WorkloadCredential, error) {
					return WorkloadCredential{Token: nil, Expiry: now.Add(time.Hour)}, nil
				},
			},
			{
				name: "unchanged_token",
				fn: func(_ context.Context, cur []byte) (WorkloadCredential, error) {
					return WorkloadCredential{Token: append([]byte(nil), cur...), Expiry: now.Add(time.Hour)}, nil
				},
			},
			{
				name: "zero_expiry",
				fn: func(_ context.Context, _ []byte) (WorkloadCredential, error) {
					return WorkloadCredential{Token: []byte("tok-gen-2"), Expiry: time.Time{}}, nil
				},
			},
		}

		x := newWorld(t)
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var calls atomic.Int32
				cred, err := NewCredentialCoordinator(
					WorkloadCredential{Token: []byte(secretT1), Expiry: now.Add(10 * time.Minute)},
					func(ctx context.Context, cur []byte) (WorkloadCredential, error) {
						calls.Add(1)
						return tc.fn(ctx, cur)
					},
				)
				if err != nil {
					t.Fatal(err)
				}

				mreg := newMemCaptureRegistry()
				runner1, err := NewSessionRunner(SessionRunnerConfig{
					GenerationID:          1,
					captureSourceOverride: mreg.sourceFor(1),
					Guest:                 newPinnedGuest(x, cred),
					Dial:                  dialRelayNode(x.node, "guest"),
					Incarnation:           testInc,
					Credentials:           cred,
					Clock:                 x.clk,
					Backoff:               zeroJitterBackoff(),
				})
				if err != nil {
					t.Fatal(err)
				}
				if err := runner1.Start(context.Background()); err != nil {
					t.Fatal(err)
				}
				stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				if err := runner1.Stop(stopCtx); err != nil {
					t.Fatal(err)
				}

				rotErr := cred.RotateAfterJoin(context.Background(), runner1)
				if !errors.Is(rotErr, ErrCredentialRotationUnrecoverable) {
					t.Fatalf("RotateAfterJoin err = %v, want ErrCredentialRotationUnrecoverable", rotErr)
				}
				if strings.Contains(rotErr.Error(), secretT1) {
					t.Fatal("rotation error leaked raw token material")
				}
				if calls.Load() != 1 {
					t.Fatalf("refresh called %d times, want exactly 1 (no silent retry)", calls.Load())
				}
				if !cred.Unrecoverable() {
					t.Fatal("credential coordinator not marked unrecoverable")
				}
				if cred.LiveToken() != nil {
					t.Fatal("LiveToken is non-nil after fail-closed rotation")
				}
				if !cred.Expiry().IsZero() {
					t.Fatal("Expiry is non-zero after fail-closed rotation")
				}

				// Further rotation attempts refuse without calling refresh again.
				if err := cred.RotateAfterJoin(context.Background(), runner1); !errors.Is(err, ErrCredentialRotationUnrecoverable) {
					t.Fatalf("second RotateAfterJoin = %v, want ErrCredentialRotationUnrecoverable", err)
				}
				if calls.Load() != 1 {
					t.Fatalf("refresh called %d times after unrecoverable state, want 1", calls.Load())
				}

				// Replacement runner Start is decisively refused with 0 dials.
				var gen2Dials atomic.Int32
				runner2, newErr := NewSessionRunner(SessionRunnerConfig{
					GenerationID:          2,
					captureSourceOverride: mreg.sourceFor(2),
					Guest:                 newPinnedGuest(x, cred),
					Dial: func(ctx context.Context, cfg conduit.Config, hello *conduitv1.Hello, tok []byte) (conduit.LocalSession, *conduitv1.Welcome, error) {
						gen2Dials.Add(1)
						return dialRelayNode(x.node, "guest")(ctx, cfg, hello, tok)
					},
					Incarnation: testInc,
					Credentials: cred,
					Previous:    runner1,
					Clock:       x.clk,
				})
				if newErr != nil {
					t.Fatalf("NewSessionRunner: %v", newErr)
				}
				if startErr := runner2.Start(context.Background()); !errors.Is(startErr, ErrCredentialRotationUnrecoverable) {
					t.Fatalf("runner2.Start after unrecoverable = %v, want ErrCredentialRotationUnrecoverable", startErr)
				}
				if gen2Dials.Load() != 0 {
					t.Fatalf("gen2 dialed %d times after unrecoverable rotation, want 0", gen2Dials.Load())
				}
			})
		}
	})

	t.Run("RefusedWhileRunningOrJoinUnsettledThenSucceedsOnceSettled", func(t *testing.T) {
		x := newWorld(t)
		now := x.clk.Now()
		var refreshCalls atomic.Int32
		cred, err := NewCredentialCoordinator(
			WorkloadCredential{Token: []byte("tok-gen-1"), Expiry: now.Add(10 * time.Minute)},
			func(_ context.Context, _ []byte) (WorkloadCredential, error) {
				refreshCalls.Add(1)
				return WorkloadCredential{Token: []byte("tok-gen-2"), Expiry: now.Add(20 * time.Minute)}, nil
			},
		)
		if err != nil {
			t.Fatal(err)
		}

		mreg := newMemCaptureRegistry()
		cap1 := newCaptureServer(t)
		mreg.publish(1, cap1)

		inCallback := make(chan struct{})
		releaseCallback := make(chan struct{})
		runner1, err := NewSessionRunner(SessionRunnerConfig{
			GenerationID:          1,
			captureSourceOverride: mreg.sourceFor(1),
			Guest:                 newPinnedGuest(x, cred),
			Dial:                  dialRelayNode(x.node, "guest"),
			Incarnation:           testInc,
			Credentials:           cred,
			Clock:                 x.clk,
			Backoff:               zeroJitterBackoff(),
			OnSession: func(_ context.Context, _ conduit.LocalSession, _ *conduitv1.Welcome) {
				close(inCallback)
				<-releaseCallback
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := runner1.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		relaytest.Wait(t, inCallback, "session callback entered")

		// While running: rotation and replacement are refused.
		if err := cred.RotateAfterJoin(context.Background(), runner1); !errors.Is(err, ErrRunnerNotStopped) {
			t.Fatalf("RotateAfterJoin while running = %v, want ErrRunnerNotStopped", err)
		}
		if refreshCalls.Load() != 0 {
			t.Fatal("refresh called while runner still active")
		}

		// Bounded Stop times out because callback is still held -> retains ownership.
		expiredCtx, cancelExpired := context.WithCancel(context.Background())
		cancelExpired()
		if err := runner1.Stop(expiredCtx); !errors.Is(err, ErrRunnerJoinTimeout) {
			t.Fatalf("bounded Stop = %v, want ErrRunnerJoinTimeout", err)
		}
		if !runner1.IsUnsettled() || runner1.IsSettled() {
			t.Fatal("runner1 must report unsettled ownership after join timeout")
		}
		if err := cred.RotateAfterJoin(context.Background(), runner1); !errors.Is(err, ErrRunnerUnsettled) {
			t.Fatalf("RotateAfterJoin while unsettled = %v, want ErrRunnerUnsettled", err)
		}
		var gen2Dials atomic.Int32
		runner2, err := NewSessionRunner(SessionRunnerConfig{
			GenerationID:          2,
			captureSourceOverride: mreg.sourceFor(2),
			Guest:                 newPinnedGuest(x, cred),
			Dial: func(ctx context.Context, cfg conduit.Config, hello *conduitv1.Hello, tok []byte) (conduit.LocalSession, *conduitv1.Welcome, error) {
				gen2Dials.Add(1)
				return dialRelayNode(x.node, "guest")(ctx, cfg, hello, tok)
			},
			Incarnation: testInc,
			Credentials: cred,
			Previous:    runner1,
			Clock:       x.clk,
		})
		if err != nil {
			t.Fatalf("NewSessionRunner(gen 2): %v", err)
		}
		if err := runner2.Start(context.Background()); !errors.Is(err, ErrRunnerUnsettled) {
			t.Fatalf("runner2.Start while previous unsettled = %v, want ErrRunnerUnsettled", err)
		}
		if gen2Dials.Load() != 0 {
			t.Fatalf("gen2 dialed %d times while previous unsettled, want 0", gen2Dials.Load())
		}
		if refreshCalls.Load() != 0 {
			t.Fatal("refresh called while previous runner join unsettled")
		}

		// Release the held callback, finish Stop, and verify rotation + replacement now succeed.
		close(releaseCallback)
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := runner1.Stop(stopCtx); err != nil {
			t.Fatalf("second Stop after release: %v", err)
		}
		if !runner1.IsSettled() || runner1.IsUnsettled() {
			t.Fatal("runner1 must report settled after join completes")
		}
		if err := cred.RotateAfterJoin(context.Background(), runner1); err != nil {
			t.Fatalf("RotateAfterJoin after settle: %v", err)
		}
		if refreshCalls.Load() != 1 {
			t.Fatalf("refreshCalls = %d, want 1", refreshCalls.Load())
		}
		if !bytes.Equal(cred.LiveToken(), []byte("tok-gen-2")) {
			t.Fatal("LiveToken did not advance to rotated credential")
		}
	})

	t.Run("SingleRotationOwnership_PausedRefreshAndCompetingOrRepeatedCallers", func(t *testing.T) {
		x := newWorld(t)
		for _, failRefresh := range []bool{false, true} {
			name := "succeeds_then_fences_repeat"
			if failRefresh {
				name = "ambiguous_failure_never_resurrects"
			}
			t.Run(name, func(t *testing.T) {
				now := x.clk.Now()
				inRefresh := make(chan struct{})
				releaseRefresh := make(chan struct{})
				var calls atomic.Int32

				cred, err := NewCredentialCoordinator(
					WorkloadCredential{Token: []byte("tok-gen-1"), Expiry: now.Add(10 * time.Minute)},
					func(_ context.Context, _ []byte) (WorkloadCredential, error) {
						calls.Add(1)
						close(inRefresh)
						<-releaseRefresh
						if failRefresh {
							return WorkloadCredential{}, errors.New("ambiguous transport loss")
						}
						return WorkloadCredential{Token: []byte("tok-gen-2"), Expiry: now.Add(20 * time.Minute)}, nil
					},
				)
				if err != nil {
					t.Fatal(err)
				}

				mreg := newMemCaptureRegistry()
				runner1, err := NewSessionRunner(SessionRunnerConfig{
					GenerationID:          1,
					captureSourceOverride: mreg.sourceFor(1),
					Guest:                 newPinnedGuest(x, cred),
					Dial:                  dialRelayNode(x.node, "guest"),
					Incarnation:           testInc,
					Credentials:           cred,
					Clock:                 x.clk,
				})
				if err != nil {
					t.Fatal(err)
				}
				if err := runner1.Start(context.Background()); err != nil {
					t.Fatal(err)
				}
				stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				if err := runner1.Stop(stopCtx); err != nil {
					t.Fatal(err)
				}

				firstErrCh := make(chan error, 1)
				go func() {
					firstErrCh <- cred.RotateAfterJoin(context.Background(), runner1)
				}()
				relaytest.Wait(t, inRefresh, "first rotation paused in refresh")

				// Competing caller while first refresh is in flight must be
				// refused immediately without sending the old credential twice.
				if err := cred.RotateAfterJoin(context.Background(), runner1); !errors.Is(err, ErrCredentialRotationInProgress) {
					t.Fatalf("competing RotateAfterJoin = %v, want ErrCredentialRotationInProgress", err)
				}
				if calls.Load() != 1 {
					t.Fatalf("refresh called %d times while in flight, want 1", calls.Load())
				}

				// Release the paused refresh.
				close(releaseRefresh)
				firstErr := relaytest.Wait(t, firstErrCh, "first rotation result")
				if failRefresh {
					if !errors.Is(firstErr, ErrCredentialRotationUnrecoverable) {
						t.Fatalf("first failed rotation = %v, want ErrCredentialRotationUnrecoverable", firstErr)
					}
					// Repeated caller after ambiguous/lost response cannot
					// resurrect unrecoverable state and never calls refresh again.
					if err := cred.RotateAfterJoin(context.Background(), runner1); !errors.Is(err, ErrCredentialRotationUnrecoverable) {
						t.Fatalf("repeated RotateAfterJoin after failure = %v, want ErrCredentialRotationUnrecoverable", err)
					}
					if !cred.Unrecoverable() || cred.LiveToken() != nil || !cred.Expiry().IsZero() {
						t.Fatal("unrecoverable credential state was resurrected")
					}
				} else {
					if firstErr != nil {
						t.Fatalf("first rotation failed: %v", firstErr)
					}
					// Repeated caller for the same retired runner cannot send
					// a duplicate rotation.
					if err := cred.RotateAfterJoin(context.Background(), runner1); !errors.Is(err, ErrCredentialAlreadyRotated) {
						t.Fatalf("repeated RotateAfterJoin after success = %v, want ErrCredentialAlreadyRotated", err)
					}
					if !bytes.Equal(cred.LiveToken(), []byte("tok-gen-2")) {
						t.Fatal("LiveToken changed unexpectedly after repeated rotation refusal")
					}
				}
				if calls.Load() != 1 {
					t.Fatalf("total refresh calls = %d, want 1", calls.Load())
				}
			})
		}
	})
}

// Control 6(f): Repeated Welcome -> one-way RefreshAuth -> elapsed time
// (beyond BackoffResetLive) -> keepalive -> delayed 4401 refusal never resets
// the 5-retry cap. After >5 closures/failures, dialing stops and a fixed safe
// sentinel error is surfaced.
func TestOption1_Control6f_RetryCapNeverResetByWelcomeElapsedTimeOrKeepalive(t *testing.T) {
	x := newWorld(t)
	now := x.clk.Now()
	const liveTok = "secret-live-token-6f-do-not-leak"
	cred, err := NewCredentialCoordinator(
		WorkloadCredential{Token: []byte(liveTok), Expiry: now.Add(24 * time.Hour)},
		func(_ context.Context, _ []byte) (WorkloadCredential, error) {
			return WorkloadCredential{Token: []byte("tok-next"), Expiry: now.Add(48 * time.Hour)}, nil
		},
	)
	if err != nil {
		t.Fatal(err)
	}

	mreg := newMemCaptureRegistry()
	cap1 := newCaptureServer(t)
	mreg.publish(1, cap1)

	var dialCount atomic.Int32
	welCh := make(chan *conduitv1.Welcome, 16)
	failCh := make(chan error, 1)
	refreshCh := make(chan struct{}, 32)

	baseDial := dialRelayNode(x.node, "guest")
	runner, err := NewSessionRunner(SessionRunnerConfig{
		GenerationID:          1,
		captureSourceOverride: mreg.sourceFor(1),
		Guest:                 newPinnedGuest(x, cred),
		Dial: func(ctx context.Context, cfg conduit.Config, hello *conduitv1.Hello, tok []byte) (conduit.LocalSession, *conduitv1.Welcome, error) {
			dialCount.Add(1)
			ls, w, derr := baseDial(ctx, cfg, hello, tok)
			if derr != nil {
				return nil, nil, derr
			}
			return &observingSession{
				LocalSession: ls,
				onRefresh: func() {
					refreshCh <- struct{}{}
				},
			}, w, nil
		},
		Incarnation:        testInc,
		Credentials:        cred,
		Clock:              x.clk,
		Backoff:            zeroJitterBackoff(),
		InitialCheckDelay:  2 * time.Second,
		MaxCheckInterval:   15 * time.Second,
		MaxRecoveryRetries: DefaultMaxRecoveryRetries,
		OnSession: func(_ context.Context, _ conduit.LocalSession, w *conduitv1.Welcome) {
			welCh <- w
		},
		OnFailure: func(err error) {
			failCh <- err
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := runner.Start(context.Background()); err != nil {
		t.Fatal(err)
	}

	// 1 initial session + 5 recovery retries = 6 total sessions.
	for i := 0; i < DefaultMaxRecoveryRetries+1; i++ {
		wel := relaytest.Wait(t, welCh, "session welcome")

		// Wait for InitialCheckDelay timer (2s), advance clock to send one-way
		// RefreshAuth(liveToken, 0) (returning nil).
		atInitial := x.clk.Now().Add(2 * time.Second)
		if !x.clk.WaitForTimer(5*time.Second, atInitial) {
			t.Fatalf("iteration %d: initial check timer not armed", i)
		}
		x.clk.Advance(2 * time.Second)
		relaytest.Wait(t, refreshCh, "initial RefreshAuth sent")

		// Advance past MaxCheckInterval (15s) and beyond 60s (BackoffResetLive)
		// so elapsed time and periodic RefreshAuth never reset the retry cap.
		atNext := x.clk.Now().Add(15 * time.Second)
		if !x.clk.WaitForTimer(5*time.Second, atNext) {
			t.Fatalf("iteration %d: periodic check timer not armed", i)
		}
		x.clk.Advance(15 * time.Second)
		relaytest.Wait(t, refreshCh, "periodic RefreshAuth sent")
		x.clk.Advance(65 * time.Second)

		// Relay closes the session with 4401.
		rs, _, ok := x.node.Relay.Local(context.Background(), wel.GetSessionId())
		if !ok {
			t.Fatalf("iteration %d: relay missing session", i)
		}
		if err := rs.CloseWithCode(conduit.CloseUnauthenticated, "obsolete_epoch"); err != nil {
			t.Fatalf("iteration %d: CloseWithCode: %v", i, err)
		}
	}

	termErr := relaytest.Wait(t, failCh, "retry exhaustion failure")
	if !errors.Is(termErr, ErrRunnerRetryExhausted) {
		t.Fatalf("terminal error = %v, want ErrRunnerRetryExhausted", termErr)
	}
	if !errors.Is(runner.Err(), ErrRunnerRetryExhausted) {
		t.Fatalf("runner.Err() = %v, want ErrRunnerRetryExhausted", runner.Err())
	}
	if strings.Contains(termErr.Error(), liveTok) {
		t.Fatal("terminal error leaked raw token material")
	}

	// Advance clock well beyond any backoff to confirm dialing stopped.
	x.clk.Advance(10 * time.Minute)
	stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := runner.Stop(stopCtx); err != nil {
		t.Fatalf("runner.Stop after exhaustion: %v", err)
	}
	if got := dialCount.Load(); got != int32(DefaultMaxRecoveryRetries+1) {
		t.Fatalf("dialCount = %d, want %d", got, DefaultMaxRecoveryRetries+1)
	}
}

type observingSession struct {
	conduit.LocalSession
	onRefresh func()
}

func (s *observingSession) RefreshAuth(credential []byte, streamID uint32) error {
	if streamID != 0 || len(credential) == 0 {
		return s.LocalSession.RefreshAuth(credential, streamID)
	}
	select {
	case <-s.Done():
		return conduit.ErrSessionClosed
	default:
	}
	if s.onRefresh != nil {
		s.onRefresh()
	}
	return nil
}

// blockingRefreshSession wraps a LocalSession and blocks RefreshAuth until
// Close() is invoked, proving Stop actively closes transports outside locks.
type blockingRefreshSession struct {
	conduit.LocalSession
	entered   chan struct{}
	enterOnce sync.Once
	closed    chan struct{}
	closeOnce sync.Once
}

func newBlockingRefreshSession(base conduit.LocalSession) *blockingRefreshSession {
	return &blockingRefreshSession{
		LocalSession: base,
		entered:      make(chan struct{}),
		closed:       make(chan struct{}),
	}
}

func (b *blockingRefreshSession) RefreshAuth(_ []byte, _ uint32) error {
	b.enterOnce.Do(func() { close(b.entered) })
	<-b.closed
	return conduit.ErrSessionClosed
}

func (b *blockingRefreshSession) Close() error {
	b.closeOnce.Do(func() { close(b.closed) })
	return b.LocalSession.Close()
}

// Control 7: Strict join unblocks blocked RefreshAuth via active transport
// close outside locks, rejects forced late goroutine entry after retirement,
// handles overlapping GoAway turnover cleanly, supports successive sessions on
// healthy gen-2 without capture restart, and drops/recovers multiple viewers.
func TestOption1_Control7_StrictJoinBlockedSendLateEntryGoAwayOverlapMultiViewer(t *testing.T) {
	t.Run("BlockedSendUnblockedByActiveCloseOutsideLocks", func(t *testing.T) {
		x := newWorld(t)
		now := x.clk.Now()
		cred, err := NewCredentialCoordinator(
			WorkloadCredential{Token: []byte("tok-1"), Expiry: now.Add(10 * time.Minute)},
			func(_ context.Context, _ []byte) (WorkloadCredential, error) {
				return WorkloadCredential{Token: []byte("tok-2"), Expiry: now.Add(20 * time.Minute)}, nil
			},
		)
		if err != nil {
			t.Fatal(err)
		}

		mreg := newMemCaptureRegistry()
		cap1 := newCaptureServer(t)
		mreg.publish(1, cap1)

		var wrapped *blockingRefreshSession
		wrappedCh := make(chan *blockingRefreshSession, 1)
		baseDial := dialRelayNode(x.node, "guest")
		runner, err := NewSessionRunner(SessionRunnerConfig{
			GenerationID:          1,
			captureSourceOverride: mreg.sourceFor(1),
			Guest:                 newPinnedGuest(x, cred),
			Dial: func(ctx context.Context, cfg conduit.Config, hello *conduitv1.Hello, tok []byte) (conduit.LocalSession, *conduitv1.Welcome, error) {
				ls, w, derr := baseDial(ctx, cfg, hello, tok)
				if derr != nil {
					return nil, nil, derr
				}
				bs := newBlockingRefreshSession(ls)
				wrappedCh <- bs
				return bs, w, nil
			},
			Incarnation:       testInc,
			Credentials:       cred,
			Clock:             x.clk,
			Backoff:           zeroJitterBackoff(),
			InitialCheckDelay: 2 * time.Second,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := runner.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		wrapped = relaytest.Wait(t, wrappedCh, "blocking session dialed")

		atInitial := x.clk.Now().Add(2 * time.Second)
		if !x.clk.WaitForTimer(5*time.Second, atInitial) {
			t.Fatal("initial check timer not armed")
		}
		x.clk.Advance(2 * time.Second)
		relaytest.Wait(t, wrapped.entered, "RefreshAuth blocked on transport")

		// Stop must actively close the transport outside locks, unblocking
		// RefreshAuth and strictly joining all goroutines.
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := runner.Stop(stopCtx); err != nil {
			t.Fatalf("runner.Stop failed to unblock blocked RefreshAuth: %v", err)
		}
		if !runner.IsSettled() {
			t.Fatal("runner not settled after Stop")
		}
	})

	t.Run("ForcedLateEntryRejectedAfterRetirement", func(t *testing.T) {
		x := newWorld(t)
		now := x.clk.Now()
		cred, err := NewCredentialCoordinator(
			WorkloadCredential{Token: []byte("tok-1"), Expiry: now.Add(10 * time.Minute)},
			func(_ context.Context, _ []byte) (WorkloadCredential, error) {
				return WorkloadCredential{Token: []byte("tok-2"), Expiry: now.Add(20 * time.Minute)}, nil
			},
		)
		if err != nil {
			t.Fatal(err)
		}
		mreg := newMemCaptureRegistry()
		runner, err := NewSessionRunner(SessionRunnerConfig{
			GenerationID:          1,
			captureSourceOverride: mreg.sourceFor(1),
			Guest:                 newPinnedGuest(x, cred),
			Dial:                  dialRelayNode(x.node, "guest"),
			Incarnation:           testInc,
			Credentials:           cred,
			Clock:                 x.clk,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := runner.Stop(context.Background()); err != nil {
			t.Fatal(err)
		}

		var ran atomic.Bool
		if runner.tryLaunchAuxiliary(func() { ran.Store(true) }) {
			t.Fatal("late auxiliary goroutine admitted after retirement")
		}
		if ran.Load() {
			t.Fatal("late auxiliary goroutine executed after retirement")
		}

		// A late session handed to trySpawnSession after sealing is immediately
		// closed and never admitted.
		s, wel, derr := dialRelayNode(x.node, "guest")(context.Background(), conduit.Config{}, Hello(testAlloc, testInc), nil)
		if derr != nil {
			t.Fatal(derr)
		}
		if runner.trySpawnSession(s, wel) {
			t.Fatal("late session admitted after retirement")
		}
		relaytest.Wait(t, s.Done(), "late unadmitted session closed")
	})

	t.Run("OverlappingGoAwayTurnoverStrictJoin", func(t *testing.T) {
		x := newWorld(t)
		now := x.clk.Now()
		cred, err := NewCredentialCoordinator(
			WorkloadCredential{Token: []byte("tok-1"), Expiry: now.Add(10 * time.Minute)},
			func(_ context.Context, _ []byte) (WorkloadCredential, error) {
				return WorkloadCredential{Token: []byte("tok-2"), Expiry: now.Add(20 * time.Minute)}, nil
			},
		)
		if err != nil {
			t.Fatal(err)
		}
		mreg := newMemCaptureRegistry()
		cap1 := newCaptureServer(t)
		mreg.publish(1, cap1)

		type sessWel struct {
			s conduit.LocalSession
			w *conduitv1.Welcome
		}
		sessCh := make(chan sessWel, 4)
		runner, err := NewSessionRunner(SessionRunnerConfig{
			GenerationID:          1,
			captureSourceOverride: mreg.sourceFor(1),
			Guest:                 newPinnedGuest(x, cred),
			Dial:                  dialRelayNode(x.node, "guest"),
			Incarnation:           testInc,
			Credentials:           cred,
			Clock:                 x.clk,
			Backoff:               zeroJitterBackoff(),
			OnSession: func(_ context.Context, s conduit.LocalSession, w *conduitv1.Welcome) {
				sessCh <- sessWel{s: s, w: w}
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := runner.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		first := relaytest.Wait(t, sessCh, "first session")

		// Open an active Watch stream on first so GoAway keeps first draining
		// while the replacement session dials (true overlap).
		v1, _, _ := x.openRunning(first.w, time.Minute)
		_ = v1

		// Relay initiates planned GoAway drain (30s) on first session.
		rs1, _, ok := x.node.Relay.Local(context.Background(), first.w.GetSessionId())
		if !ok {
			t.Fatal("relay missing first session")
		}
		if err := rs1.GoAway(conduit.GoAwayOptions{
			Code:          conduit.CloseRelayRestart,
			Reason:        "planned_drain",
			DrainDeadline: 30 * time.Second,
		}); err != nil {
			t.Fatalf("GoAway: %v", err)
		}

		// Runner dials replacement session while first session is still draining.
		second := relaytest.Wait(t, sessCh, "overlapping replacement session")
		select {
		case <-first.s.Done():
			t.Fatal("first session ended before overlap was observed")
		default:
		}

		// Stop during overlap: both draining first session and active second
		// session must close and strictly join.
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := runner.Stop(stopCtx); err != nil {
			t.Fatalf("Stop during GoAway overlap: %v", err)
		}
		relaytest.Wait(t, first.s.Done(), "first overlapping session closed")
		relaytest.Wait(t, second.s.Done(), "second overlapping session closed")
	})

	t.Run("MultiViewerDropAndSameGenReconnectWithoutCaptureRestart", func(t *testing.T) {
		x := newWorld(t)
		now := x.clk.Now()
		cred, err := NewCredentialCoordinator(
			WorkloadCredential{Token: []byte("tok-1"), Expiry: now.Add(10 * time.Minute)},
			func(_ context.Context, _ []byte) (WorkloadCredential, error) {
				return WorkloadCredential{Token: []byte("tok-2"), Expiry: now.Add(20 * time.Minute)}, nil
			},
		)
		if err != nil {
			t.Fatal(err)
		}
		mreg := newMemCaptureRegistry()
		cap1 := newCaptureServer(t)
		cap1.marker.Store(0x11)
		mreg.publish(1, cap1)

		wel1Ch := make(chan *conduitv1.Welcome, 4)
		runner1, err := NewSessionRunner(SessionRunnerConfig{
			GenerationID:          1,
			captureSourceOverride: mreg.sourceFor(1),
			Guest:                 newPinnedGuest(x, cred),
			Dial:                  dialRelayNode(x.node, "guest"),
			Incarnation:           testInc,
			Credentials:           cred,
			Clock:                 x.clk,
			Backoff:               zeroJitterBackoff(),
			OnSession: func(_ context.Context, _ conduit.LocalSession, w *conduitv1.Welcome) {
				wel1Ch <- w
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := runner1.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		wel1 := relaytest.Wait(t, wel1Ch, "gen-1 welcome")

		// Two concurrent viewers on gen-1 both receive frames.
		v1a, _, _ := x.openRunning(wel1, time.Minute)
		v1b, _, _ := x.openRunning(wel1, time.Minute)

		// Retire gen-1 -> both viewers drop cleanly.
		mreg.retire(1)
		for _, v := range []viewer{v1a, v1b} {
			if code, reason := closeCode(readClosed(t, v.st)); code != conduit.CloseForbidden || reason != ReasonCaptureUnavail {
				t.Fatalf("gen-1 viewer close = %d %q, want 4403 %s", code, reason, ReasonCaptureUnavail)
			}
		}
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := runner1.Stop(stopCtx); err != nil {
			t.Fatal(err)
		}
		if err := cred.RotateAfterJoin(context.Background(), runner1); err != nil {
			t.Fatal(err)
		}

		// Start gen-2 (single capture instance, 0 restarts).
		cap2 := newCaptureServer(t)
		cap2.marker.Store(0x22)
		mreg.publish(2, cap2)

		wel2Ch := make(chan *conduitv1.Welcome, 4)
		runner2, err := NewSessionRunner(SessionRunnerConfig{
			GenerationID:          2,
			captureSourceOverride: mreg.sourceFor(2),
			Guest:                 newPinnedGuest(x, cred),
			Dial:                  dialRelayNode(x.node, "guest"),
			Incarnation:           testInc,
			Credentials:           cred,
			Previous:              runner1,
			Clock:                 x.clk,
			Backoff:               zeroJitterBackoff(),
			OnSession: func(_ context.Context, _ conduit.LocalSession, w *conduitv1.Welcome) {
				wel2Ch <- w
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := runner2.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = runner2.Stop(stopCtx) }()
		wel2a := relaytest.Wait(t, wel2Ch, "gen-2 session A")

		// Two viewers succeed on gen-2 session A.
		x.openRunning(wel2a, time.Minute)
		x.openRunning(wel2a, time.Minute)

		// Drop session A with 4401 (simulating transport loss / obsolete epoch)
		// on healthy gen-2: runner2 establishes session B on the SAME gen-2
		// without restarting local capture.
		rs2a, _, ok := x.node.Relay.Local(context.Background(), wel2a.GetSessionId())
		if !ok {
			t.Fatal("relay missing gen-2 session A")
		}
		if err := rs2a.CloseWithCode(conduit.CloseUnauthenticated, "network_loss"); err != nil {
			t.Fatal(err)
		}
		wel2b := relaytest.Wait(t, wel2Ch, "gen-2 session B")
		if wel2b.GetConnectionEpoch() <= wel2a.GetConnectionEpoch() {
			t.Fatalf("session B epoch %d not greater than session A epoch %d", wel2b.GetConnectionEpoch(), wel2a.GetConnectionEpoch())
		}

		// Two new viewers succeed on gen-2 session B against the same capture.
		v2a, _, _ := x.openRunning(wel2b, time.Minute)
		v2b, _, _ := x.openRunning(wel2b, time.Minute)
		v2a.write(fbUpdateRequest(true))
		if m := v2a.frame(); m != 0x22 {
			t.Fatalf("viewer A frame marker = %x, want 0x22", m)
		}
		v2b.write(fbUpdateRequest(true))
		if m := v2b.frame(); m != 0x22 {
			t.Fatalf("viewer B frame marker = %x, want 0x22", m)
		}
	})
}

// Control 8: Freshly authorized Watch grant on (SessionID_2, E2) delivers
// filtered RFB frames cleanly on gen-2 with zero guest side effects.
func TestOption1_Control8_FreshDeliveryOnGen2FilteredRFB(t *testing.T) {
	x := newWorld(t)
	now := x.clk.Now()
	cred, err := NewCredentialCoordinator(
		WorkloadCredential{Token: []byte("tok-gen-1"), Expiry: now.Add(10 * time.Minute)},
		func(_ context.Context, _ []byte) (WorkloadCredential, error) {
			return WorkloadCredential{Token: []byte("tok-gen-2"), Expiry: now.Add(20 * time.Minute)}, nil
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	mreg := newMemCaptureRegistry()
	cap1 := newCaptureServer(t)
	cap1.marker.Store(0x11)
	mreg.publish(1, cap1)

	wel1Ch := make(chan *conduitv1.Welcome, 2)
	runner1, err := NewSessionRunner(SessionRunnerConfig{
		GenerationID:          1,
		captureSourceOverride: mreg.sourceFor(1),
		Guest:                 newPinnedGuest(x, cred),
		Dial:                  dialRelayNode(x.node, "guest"),
		Incarnation:           testInc,
		Credentials:           cred,
		Clock:                 x.clk,
		Backoff:               zeroJitterBackoff(),
		OnSession: func(_ context.Context, _ conduit.LocalSession, w *conduitv1.Welcome) {
			wel1Ch <- w
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := runner1.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	_ = relaytest.Wait(t, wel1Ch, "gen-1 welcome")

	// Rotate gen-1 -> gen-2.
	mreg.retire(1)
	stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := runner1.Stop(stopCtx); err != nil {
		t.Fatal(err)
	}
	if err := cred.RotateAfterJoin(context.Background(), runner1); err != nil {
		t.Fatal(err)
	}

	cap2 := newCaptureServer(t)
	cap2.marker.Store(0x42)
	mreg.publish(2, cap2)

	wel2Ch := make(chan *conduitv1.Welcome, 2)
	runner2, err := NewSessionRunner(SessionRunnerConfig{
		GenerationID:          2,
		captureSourceOverride: mreg.sourceFor(2),
		Guest:                 newPinnedGuest(x, cred),
		Dial:                  dialRelayNode(x.node, "guest"),
		Incarnation:           testInc,
		Credentials:           cred,
		Previous:              runner1,
		Clock:                 x.clk,
		Backoff:               zeroJitterBackoff(),
		InitialCheckDelay:     5 * time.Minute,
		OnSession: func(_ context.Context, _ conduit.LocalSession, w *conduitv1.Welcome) {
			wel2Ch <- w
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := runner2.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = runner2.Stop(stopCtx) }()
	wel2 := relaytest.Wait(t, wel2Ch, "gen-2 welcome")

	// Fresh Watch grant on (SessionID_2, E2) delivers filtered RFB frames.
	v, _, _ := x.openRunning(wel2, time.Minute)
	cap2.marker.Store(0x55)
	v.write(cat(keyEvent(true, 0x72), pointerEvent(1, 2, 3), clientCutText("denied"), fbUpdateRequest(true)))
	if m := v.frame(); m != 0x55 {
		t.Fatalf("gen-2 filtered frame marker = %x, want 0x55", m)
	}
	_, sideEffects, shared := cap2.snapshot()
	if len(sideEffects) != 0 {
		t.Fatalf("gen-2 capture saw guest side effects: %v", sideEffects)
	}
	if !bytes.Equal(shared, []byte{1}) {
		t.Fatalf("gen-2 ClientInit shared = %v, want [1]", shared)
	}
}

func TestSessionRunner_ConfigValidation(t *testing.T) {
	x := newWorld(t)
	now := x.clk.Now()
	cred, err := NewCredentialCoordinator(
		WorkloadCredential{Token: []byte("tok-1"), Expiry: now.Add(time.Minute)},
		func(_ context.Context, _ []byte) (WorkloadCredential, error) {
			return WorkloadCredential{Token: []byte("tok-2"), Expiry: now.Add(2 * time.Minute)}, nil
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	mreg := newMemCaptureRegistry()
	base := func() SessionRunnerConfig {
		return SessionRunnerConfig{
			GenerationID:          1,
			captureSourceOverride: mreg.sourceFor(1),
			Guest:                 newPinnedGuest(x, cred),
			Dial:                  dialRelayNode(x.node, "guest"),
			Incarnation:           testInc,
			Credentials:           cred,
			Clock:                 x.clk,
		}
	}

	invalid := []struct {
		name   string
		mutate func(*SessionRunnerConfig)
	}{
		{"zero_gen_id", func(c *SessionRunnerConfig) { c.GenerationID = 0 }},
		{"nil_guest", func(c *SessionRunnerConfig) { c.Guest = nil }},
		{"empty_incarnation", func(c *SessionRunnerConfig) { c.Incarnation = "" }},
		{"empty_allocation", func(c *SessionRunnerConfig) { c.Guest.AllocationID = "" }},
		{"nil_dial", func(c *SessionRunnerConfig) { c.Dial = nil; c.TransportDialer = nil }},
		{"nil_source_and_registry", func(c *SessionRunnerConfig) { c.captureSourceOverride = nil; c.Registry = nil }},
		{"nil_credentials", func(c *SessionRunnerConfig) { c.Credentials = nil }},
		{"neg_initial_delay", func(c *SessionRunnerConfig) { c.InitialCheckDelay = -time.Second }},
		{"neg_max_interval", func(c *SessionRunnerConfig) { c.MaxCheckInterval = -time.Second }},
		{"neg_max_retries", func(c *SessionRunnerConfig) { c.MaxRecoveryRetries = -1 }},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			cfg := base()
			tc.mutate(&cfg)
			if _, err := NewSessionRunner(cfg); !errors.Is(err, ErrRunnerInvalidConfig) {
				t.Fatalf("NewSessionRunner(%s) = %v, want ErrRunnerInvalidConfig", tc.name, err)
			}
		})
	}

	// Start twice -> ErrRunnerAlreadyStarted; Start after Stop -> ErrRunnerSealed.
	r, err := NewSessionRunner(base())
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := r.Start(context.Background()); !errors.Is(err, ErrRunnerAlreadyStarted) {
		t.Fatalf("second Start = %v, want ErrRunnerAlreadyStarted", err)
	}
	stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := r.Stop(stopCtx); err != nil {
		t.Fatal(err)
	}
	if err := r.Start(context.Background()); !errors.Is(err, ErrRunnerSealed) {
		t.Fatalf("Start after Stop = %v, want ErrRunnerSealed", err)
	}

	// Nil registry SourceFor(0) / SourceFor(1) fails closed without panic.
	var nilReg *CaptureRegistry
	if _, _, err := nilReg.SourceFor(1).Acquire(context.Background()); !errors.Is(err, ErrCaptureUnavailable) {
		t.Fatalf("nilReg.SourceFor(1).Acquire = %v, want ErrCaptureUnavailable", err)
	}
	reg := NewCaptureRegistry()
	if _, _, err := reg.SourceFor(0).Acquire(context.Background()); !errors.Is(err, ErrCaptureUnavailable) {
		t.Fatalf("reg.SourceFor(0).Acquire = %v, want ErrCaptureUnavailable", err)
	}
}

// Preconstructed successor runner Start() is decisive: fails with zero
// premature dials before RotateAfterJoin, during a paused refresh, and after
// ambiguous/failed rotation; succeeds after RotateAfterJoin succeeds. Uses
// distinct coordinator chains for ambiguous vs. successful rotation controls.
func TestSessionRunner_AtomicHandoffBeforeDuringAfterRotation(t *testing.T) {
	t.Run("SuccessfulChain_PreconstructedBlockedBeforeAndDuringThenSucceeds", func(t *testing.T) {
		x := newWorld(t)
		now := x.clk.Now()
		inRefresh := make(chan struct{})
		releaseRefresh := make(chan struct{})

		cred, err := NewCredentialCoordinator(
			WorkloadCredential{Token: []byte("tok-ok-1"), Expiry: now.Add(10 * time.Minute)},
			func(_ context.Context, _ []byte) (WorkloadCredential, error) {
				close(inRefresh)
				<-releaseRefresh
				return WorkloadCredential{Token: []byte("tok-ok-2"), Expiry: now.Add(20 * time.Minute)}, nil
			},
		)
		if err != nil {
			t.Fatal(err)
		}

		mreg := newMemCaptureRegistry()
		cap1 := newCaptureServer(t)
		mreg.publish(1, cap1)

		runner1, err := NewSessionRunner(SessionRunnerConfig{
			GenerationID:          1,
			captureSourceOverride: mreg.sourceFor(1),
			Guest:                 newPinnedGuest(x, cred),
			Dial:                  dialRelayNode(x.node, "guest"),
			Incarnation:           testInc,
			Credentials:           cred,
			Clock:                 x.clk,
			Backoff:               zeroJitterBackoff(),
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := runner1.Start(context.Background()); err != nil {
			t.Fatal(err)
		}

		// Preconstruct successor runner2 BEFORE runner1 stops or rotates.
		var gen2Dials atomic.Int32
		wel2Ch := make(chan *conduitv1.Welcome, 2)
		runner2, err := NewSessionRunner(SessionRunnerConfig{
			GenerationID:          2,
			captureSourceOverride: mreg.sourceFor(2),
			Guest:                 newPinnedGuest(x, cred),
			Dial: func(ctx context.Context, cfg conduit.Config, hello *conduitv1.Hello, tok []byte) (conduit.LocalSession, *conduitv1.Welcome, error) {
				gen2Dials.Add(1)
				return dialRelayNode(x.node, "guest")(ctx, cfg, hello, tok)
			},
			Incarnation: testInc,
			Credentials: cred,
			Previous:    runner1,
			Clock:       x.clk,
			Backoff:     zeroJitterBackoff(),
			OnSession: func(_ context.Context, _ conduit.LocalSession, w *conduitv1.Welcome) {
				wel2Ch <- w
			},
		})
		if err != nil {
			t.Fatalf("preconstruct runner2: %v", err)
		}

		// Stop and join runner1, but do NOT rotate yet.
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := runner1.Stop(stopCtx); err != nil {
			t.Fatal(err)
		}

		// Before RotateAfterJoin: Start fails with ErrCredentialHandoffRequired, 0 dials.
		if err := runner2.Start(context.Background()); !errors.Is(err, ErrCredentialHandoffRequired) {
			t.Fatalf("runner2.Start before rotation = %v, want ErrCredentialHandoffRequired", err)
		}
		if gen2Dials.Load() != 0 {
			t.Fatalf("gen2Dials before rotation = %d, want 0", gen2Dials.Load())
		}

		// Start RotateAfterJoin and pause in refresh I/O.
		rotDone := make(chan error, 1)
		go func() {
			rotDone <- cred.RotateAfterJoin(context.Background(), runner1)
		}()
		relaytest.Wait(t, inRefresh, "paused in refresh")

		// During paused refresh: Start fails with ErrCredentialRotationInProgress, 0 dials.
		if err := runner2.Start(context.Background()); !errors.Is(err, ErrCredentialRotationInProgress) {
			t.Fatalf("runner2.Start during paused refresh = %v, want ErrCredentialRotationInProgress", err)
		}
		if gen2Dials.Load() != 0 {
			t.Fatalf("gen2Dials during paused refresh = %d, want 0", gen2Dials.Load())
		}

		// Complete RotateAfterJoin -> runner2.Start now succeeds and dials cleanly.
		close(releaseRefresh)
		if err := relaytest.Wait(t, rotDone, "rotation finished"); err != nil {
			t.Fatalf("RotateAfterJoin: %v", err)
		}
		if err := runner2.Start(context.Background()); err != nil {
			t.Fatalf("runner2.Start after rotation: %v", err)
		}
		defer func() { _ = runner2.Stop(stopCtx) }()
		_ = relaytest.Wait(t, wel2Ch, "gen-2 welcome")
		if gen2Dials.Load() == 0 {
			t.Fatal("gen2 never dialed after legitimate handoff")
		}
	})

	t.Run("AmbiguousChain_PreconstructedBlockedAfterFailedRotation", func(t *testing.T) {
		x := newWorld(t)
		now := x.clk.Now()
		cred, err := NewCredentialCoordinator(
			WorkloadCredential{Token: []byte("tok-ambig-1"), Expiry: now.Add(10 * time.Minute)},
			func(_ context.Context, _ []byte) (WorkloadCredential, error) {
				return WorkloadCredential{}, errors.New("ambiguous response")
			},
		)
		if err != nil {
			t.Fatal(err)
		}

		mreg := newMemCaptureRegistry()
		runner1, err := NewSessionRunner(SessionRunnerConfig{
			GenerationID:          1,
			captureSourceOverride: mreg.sourceFor(1),
			Guest:                 newPinnedGuest(x, cred),
			Dial:                  dialRelayNode(x.node, "guest"),
			Incarnation:           testInc,
			Credentials:           cred,
			Clock:                 x.clk,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := runner1.Start(context.Background()); err != nil {
			t.Fatal(err)
		}

		var gen2Dials atomic.Int32
		runner2, err := NewSessionRunner(SessionRunnerConfig{
			GenerationID:          2,
			captureSourceOverride: mreg.sourceFor(2),
			Guest:                 newPinnedGuest(x, cred),
			Dial: func(ctx context.Context, cfg conduit.Config, hello *conduitv1.Hello, tok []byte) (conduit.LocalSession, *conduitv1.Welcome, error) {
				gen2Dials.Add(1)
				return dialRelayNode(x.node, "guest")(ctx, cfg, hello, tok)
			},
			Incarnation: testInc,
			Credentials: cred,
			Previous:    runner1,
			Clock:       x.clk,
		})
		if err != nil {
			t.Fatal(err)
		}

		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := runner1.Stop(stopCtx); err != nil {
			t.Fatal(err)
		}
		if err := cred.RotateAfterJoin(context.Background(), runner1); !errors.Is(err, ErrCredentialRotationUnrecoverable) {
			t.Fatalf("RotateAfterJoin = %v, want ErrCredentialRotationUnrecoverable", err)
		}
		if err := runner2.Start(context.Background()); !errors.Is(err, ErrCredentialRotationUnrecoverable) {
			t.Fatalf("runner2.Start after ambiguous rotation = %v, want ErrCredentialRotationUnrecoverable", err)
		}
		if gen2Dials.Load() != 0 {
			t.Fatalf("gen2Dials after ambiguous rotation = %d, want 0", gen2Dials.Load())
		}
	})
}

// Omitted (nil), stale, and foreign predecessors, non-newer generations, and
// sealed runners are all rejected with 0 dials, and failed preconditions NEVER
// consume the legitimate handoff. After valid claim, r.previous is cleared.
func TestSessionRunner_AtomicHandoffPreconditionsAndFailedPreservesHandoff(t *testing.T) {
	x := newWorld(t)
	now := x.clk.Now()
	var rotSeq atomic.Int32
	cred, err := NewCredentialCoordinator(
		WorkloadCredential{Token: []byte("tok-1"), Expiry: now.Add(10 * time.Minute)},
		func(_ context.Context, _ []byte) (WorkloadCredential, error) {
			n := rotSeq.Add(1)
			return WorkloadCredential{Token: []byte{byte('a' + n), 't', 'o', 'k'}, Expiry: now.Add(20 * time.Minute)}, nil
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	mreg := newMemCaptureRegistry()
	stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Start and retire gen-1 (first start with Previous == nil).
	runner1, err := NewSessionRunner(SessionRunnerConfig{
		GenerationID:          1,
		captureSourceOverride: mreg.sourceFor(1),
		Guest:                 newPinnedGuest(x, cred),
		Dial:                  dialRelayNode(x.node, "guest"),
		Incarnation:           testInc,
		Credentials:           cred,
		Clock:                 x.clk,
		Backoff:               zeroJitterBackoff(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := runner1.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := runner1.Stop(stopCtx); err != nil {
		t.Fatal(err)
	}
	if err := cred.RotateAfterJoin(context.Background(), runner1); err != nil {
		t.Fatal(err)
	}

	// Prepare a foreign settled runner from an unrelated chain.
	foreignCred, err := NewCredentialCoordinatorWithClock(
		WorkloadCredential{Token: []byte("foreign-tok-1"), Expiry: now.Add(10 * time.Minute)},
		x.clk,
		func(_ context.Context, _ []byte) (WorkloadCredential, error) {
			return WorkloadCredential{Token: []byte("foreign-tok-2"), Expiry: now.Add(20 * time.Minute)}, nil
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	foreign, err := NewSessionRunner(SessionRunnerConfig{
		GenerationID:          1,
		Incarnation:           testInc,
		captureSourceOverride: mreg.sourceFor(1),
		Guest:                 newPinnedGuest(x, foreignCred),
		Dial:                  dialRelayNode(x.node, "guest"),
		Credentials:           foreignCred,
		Clock:                 x.clk,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := foreign.Stop(stopCtx); err != nil {
		t.Fatal(err)
	}

	var rejectedDials atomic.Int32
	countingDial := func(ctx context.Context, cfg conduit.Config, hello *conduitv1.Hello, tok []byte) (conduit.LocalSession, *conduitv1.Welcome, error) {
		rejectedDials.Add(1)
		return dialRelayNode(x.node, "guest")(ctx, cfg, hello, tok)
	}

	// 1. Omitted (nil) predecessor after first start -> ErrCredentialHandoffRequired.
	badNilPrev, err := NewSessionRunner(SessionRunnerConfig{
		GenerationID:          2,
		captureSourceOverride: mreg.sourceFor(2),
		Guest:                 newPinnedGuest(x, cred),
		Dial:                  countingDial,
		Incarnation:           testInc,
		Credentials:           cred,
		Previous:              nil,
		Clock:                 x.clk,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := badNilPrev.Start(context.Background()); !errors.Is(err, ErrCredentialHandoffRequired) {
		t.Fatalf("nil predecessor Start = %v, want ErrCredentialHandoffRequired", err)
	}

	// 2. Foreign predecessor -> ErrCredentialOwnerMismatch.
	badForeign, err := NewSessionRunner(SessionRunnerConfig{
		GenerationID:          2,
		captureSourceOverride: mreg.sourceFor(2),
		Guest:                 newPinnedGuest(x, cred),
		Dial:                  countingDial,
		Incarnation:           testInc,
		Credentials:           cred,
		Previous:              foreign,
		Clock:                 x.clk,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := badForeign.Start(context.Background()); !errors.Is(err, ErrCredentialOwnerMismatch) {
		t.Fatalf("foreign predecessor Start = %v, want ErrCredentialOwnerMismatch", err)
	}

	// 3. Non-newer generation (genID == 1 <= ownerGen == 1) -> ErrCredentialGenerationOrder.
	badGen, err := NewSessionRunner(SessionRunnerConfig{
		GenerationID:          1,
		captureSourceOverride: mreg.sourceFor(1),
		Guest:                 newPinnedGuest(x, cred),
		Dial:                  countingDial,
		Incarnation:           testInc,
		Credentials:           cred,
		Previous:              runner1,
		Clock:                 x.clk,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := badGen.Start(context.Background()); !errors.Is(err, ErrCredentialGenerationOrder) {
		t.Fatalf("non-newer gen Start = %v, want ErrCredentialGenerationOrder", err)
	}

	// 4. Sealed runner precondition failure -> ErrRunnerSealed, must NOT consume handoff.
	badSealed, err := NewSessionRunner(SessionRunnerConfig{
		GenerationID:          2,
		captureSourceOverride: mreg.sourceFor(2),
		Guest:                 newPinnedGuest(x, cred),
		Dial:                  countingDial,
		Incarnation:           testInc,
		Credentials:           cred,
		Previous:              runner1,
		Clock:                 x.clk,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := badSealed.Stop(stopCtx); err != nil {
		t.Fatal(err)
	}
	if err := badSealed.Start(context.Background()); !errors.Is(err, ErrRunnerSealed) {
		t.Fatalf("sealed runner Start = %v, want ErrRunnerSealed", err)
	}

	if rejectedDials.Load() != 0 {
		t.Fatalf("rejected candidates dialed %d times, want 0", rejectedDials.Load())
	}

	// Legitimate gen-2 successor MUST still succeed because failed preconditions
	// did not consume handoffReady.
	wel2Ch := make(chan *conduitv1.Welcome, 2)
	runner2, err := NewSessionRunner(SessionRunnerConfig{
		GenerationID:          2,
		captureSourceOverride: mreg.sourceFor(2),
		Guest:                 newPinnedGuest(x, cred),
		Dial:                  dialRelayNode(x.node, "guest"),
		Incarnation:           testInc,
		Credentials:           cred,
		Previous:              runner1,
		Clock:                 x.clk,
		Backoff:               zeroJitterBackoff(),
		OnSession: func(_ context.Context, _ conduit.LocalSession, w *conduitv1.Welcome) {
			wel2Ch <- w
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := runner2.Start(context.Background()); err != nil {
		t.Fatalf("legitimate runner2.Start failed after rejected preconditions: %v", err)
	}
	_ = relaytest.Wait(t, wel2Ch, "gen-2 welcome")

	// Verify r.previous was cleared after successful claim (no historic chain retention).
	runner2.mu.Lock()
	prevCleared := runner2.previous == nil
	runner2.mu.Unlock()
	if !prevCleared {
		t.Fatal("runner2.previous was not cleared after successful Start claim")
	}

	// Retire runner2, rotate to gen-3, and verify stale predecessor (runner1) is
	// rejected while leaving handoff usable for runner3.
	if err := runner2.Stop(stopCtx); err != nil {
		t.Fatal(err)
	}
	if err := cred.RotateAfterJoin(context.Background(), runner2); err != nil {
		t.Fatal(err)
	}
	badStalePrev, err := NewSessionRunner(SessionRunnerConfig{
		GenerationID:          3,
		captureSourceOverride: mreg.sourceFor(3),
		Guest:                 newPinnedGuest(x, cred),
		Dial:                  countingDial,
		Incarnation:           testInc,
		Credentials:           cred,
		Previous:              runner1,
		Clock:                 x.clk,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := badStalePrev.Start(context.Background()); !errors.Is(err, ErrCredentialOwnerMismatch) {
		t.Fatalf("stale predecessor Start = %v, want ErrCredentialOwnerMismatch", err)
	}
	if rejectedDials.Load() != 0 {
		t.Fatalf("stale predecessor dialed %d times, want 0", rejectedDials.Load())
	}

	runner3, err := NewSessionRunner(SessionRunnerConfig{
		GenerationID:          3,
		captureSourceOverride: mreg.sourceFor(3),
		Guest:                 newPinnedGuest(x, cred),
		Dial:                  dialRelayNode(x.node, "guest"),
		Incarnation:           testInc,
		Credentials:           cred,
		Previous:              runner2,
		Clock:                 x.clk,
		Backoff:               zeroJitterBackoff(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := runner3.Start(context.Background()); err != nil {
		t.Fatalf("runner3.Start after stale predecessor rejection: %v", err)
	}
	if err := runner3.Stop(stopCtx); err != nil {
		t.Fatal(err)
	}
}

// Two valid successor contenders concurrently calling Start() for the same
// rotated predecessor: exact 1 winning owner, exact 1 rejected second claimant,
// and 0 loser dials.
func TestSessionRunner_AtomicHandoffTwoContenderRace(t *testing.T) {
	x := newWorld(t)
	now := x.clk.Now()
	cred, err := NewCredentialCoordinator(
		WorkloadCredential{Token: []byte("tok-race-1"), Expiry: now.Add(10 * time.Minute)},
		func(_ context.Context, _ []byte) (WorkloadCredential, error) {
			return WorkloadCredential{Token: []byte("tok-race-2"), Expiry: now.Add(20 * time.Minute)}, nil
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	mreg := newMemCaptureRegistry()
	stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	runner1, err := NewSessionRunner(SessionRunnerConfig{
		GenerationID:          1,
		captureSourceOverride: mreg.sourceFor(1),
		Guest:                 newPinnedGuest(x, cred),
		Dial:                  dialRelayNode(x.node, "guest"),
		Incarnation:           testInc,
		Credentials:           cred,
		Clock:                 x.clk,
		Backoff:               zeroJitterBackoff(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := runner1.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := runner1.Stop(stopCtx); err != nil {
		t.Fatal(err)
	}
	if err := cred.RotateAfterJoin(context.Background(), runner1); err != nil {
		t.Fatal(err)
	}

	var dialsA, dialsB atomic.Int32
	mkContender := func(dials *atomic.Int32) *SessionRunner {
		r, err := NewSessionRunner(SessionRunnerConfig{
			GenerationID:          2,
			captureSourceOverride: mreg.sourceFor(2),
			Guest:                 newPinnedGuest(x, cred),
			Dial: func(ctx context.Context, cfg conduit.Config, hello *conduitv1.Hello, tok []byte) (conduit.LocalSession, *conduitv1.Welcome, error) {
				dials.Add(1)
				return dialRelayNode(x.node, "guest")(ctx, cfg, hello, tok)
			},
			Incarnation: testInc,
			Credentials: cred,
			Previous:    runner1,
			Clock:       x.clk,
			Backoff:     zeroJitterBackoff(),
		})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}

	rA := mkContender(&dialsA)
	rB := mkContender(&dialsB)

	ready := make(chan struct{}, 2)
	goGate := make(chan struct{})
	errA := make(chan error, 1)
	errB := make(chan error, 1)

	go func() {
		ready <- struct{}{}
		<-goGate
		errA <- rA.Start(context.Background())
	}()
	go func() {
		ready <- struct{}{}
		<-goGate
		errB <- rB.Start(context.Background())
	}()
	<-ready
	<-ready
	close(goGate)

	eA := <-errA
	eB := <-errB
	if (eA == nil) == (eB == nil) {
		t.Fatalf("expected exactly one winner: errA=%v errB=%v", eA, eB)
	}

	var winner *SessionRunner
	var loserErr error
	var loserDials *atomic.Int32
	if eA == nil {
		winner, loserErr, loserDials = rA, eB, &dialsB
	} else {
		winner, loserErr, loserDials = rB, eA, &dialsA
	}
	if !errors.Is(loserErr, ErrCredentialOwnerMismatch) {
		t.Fatalf("loser Start err = %v, want ErrCredentialOwnerMismatch", loserErr)
	}
	if err := winner.Stop(stopCtx); err != nil {
		t.Fatalf("winner.Stop: %v", err)
	}
	if loserDials.Load() != 0 {
		t.Fatalf("losing contender dialed %d times, want 0", loserDials.Load())
	}
}

// RotateAfterJoin rejects never-started, foreign, stale (superseded), and
// repeat rotation calls for the same owner with 0 refresh invocations.
func TestSessionRunner_RotateAfterJoinRejectsRepeatStaleForeignAndNeverStarted(t *testing.T) {
	x := newWorld(t)
	now := x.clk.Now()
	var calls atomic.Int32
	cred, err := NewCredentialCoordinator(
		WorkloadCredential{Token: []byte("tok-1"), Expiry: now.Add(10 * time.Minute)},
		func(_ context.Context, _ []byte) (WorkloadCredential, error) {
			n := calls.Add(1)
			return WorkloadCredential{Token: []byte{byte('x' + n), '2'}, Expiry: now.Add(20 * time.Minute)}, nil
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	mreg := newMemCaptureRegistry()
	stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// 1. Never-started runner (even if stopped/settled) is rejected.
	neverStarted, err := NewSessionRunner(SessionRunnerConfig{
		GenerationID:          1,
		captureSourceOverride: mreg.sourceFor(1),
		Guest:                 newPinnedGuest(x, cred),
		Dial:                  dialRelayNode(x.node, "guest"),
		Incarnation:           testInc,
		Credentials:           cred,
		Clock:                 x.clk,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := neverStarted.Stop(stopCtx); err != nil {
		t.Fatal(err)
	}
	if err := cred.RotateAfterJoin(context.Background(), neverStarted); !errors.Is(err, ErrCredentialOwnerMismatch) {
		t.Fatalf("RotateAfterJoin(neverStarted) = %v, want ErrCredentialOwnerMismatch", err)
	}
	if calls.Load() != 0 {
		t.Fatalf("refresh calls after neverStarted = %d, want 0", calls.Load())
	}

	// 2. Start & settle runner1 -> legitimate rotation succeeds; repeat fails.
	runner1, err := NewSessionRunner(SessionRunnerConfig{
		GenerationID:          1,
		captureSourceOverride: mreg.sourceFor(1),
		Guest:                 newPinnedGuest(x, cred),
		Dial:                  dialRelayNode(x.node, "guest"),
		Incarnation:           testInc,
		Credentials:           cred,
		Clock:                 x.clk,
		Backoff:               zeroJitterBackoff(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := runner1.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := runner1.Stop(stopCtx); err != nil {
		t.Fatal(err)
	}
	if err := cred.RotateAfterJoin(context.Background(), runner1); err != nil {
		t.Fatalf("first RotateAfterJoin(runner1): %v", err)
	}
	if err := cred.RotateAfterJoin(context.Background(), runner1); !errors.Is(err, ErrCredentialAlreadyRotated) {
		t.Fatalf("repeat RotateAfterJoin(runner1) = %v, want ErrCredentialAlreadyRotated", err)
	}

	// 3. Hand off to runner2; stale runner1 and foreign runner are both rejected.
	runner2, err := NewSessionRunner(SessionRunnerConfig{
		GenerationID:          2,
		captureSourceOverride: mreg.sourceFor(2),
		Guest:                 newPinnedGuest(x, cred),
		Dial:                  dialRelayNode(x.node, "guest"),
		Incarnation:           testInc,
		Credentials:           cred,
		Previous:              runner1,
		Clock:                 x.clk,
		Backoff:               zeroJitterBackoff(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := runner2.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := runner2.Stop(stopCtx); err != nil {
		t.Fatal(err)
	}
	if err := cred.RotateAfterJoin(context.Background(), runner1); !errors.Is(err, ErrCredentialOwnerMismatch) {
		t.Fatalf("stale RotateAfterJoin(runner1) = %v, want ErrCredentialOwnerMismatch", err)
	}
	if err := cred.RotateAfterJoin(context.Background(), neverStarted); !errors.Is(err, ErrCredentialOwnerMismatch) {
		t.Fatalf("foreign RotateAfterJoin = %v, want ErrCredentialOwnerMismatch", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("refresh calls = %d, want 1", calls.Load())
	}
}

// Item 1: Single-bind Guest enforcement — concurrent constructor contenders
// synchronize before any mutable Guest access (exact 1 winner), failed
// constructors leave Guest untouched, sequential reuse while live or after Stop
// is rejected, and retirement + successor publication yields 0 dials via old Guest.
func TestSessionRunner_SingleBindGuestEnforcement(t *testing.T) {
	x := newWorld(t)
	now := x.clk.Now()
	cred, err := NewCredentialCoordinatorWithClock(
		WorkloadCredential{Token: []byte("tok-sb-1"), Expiry: now.Add(10 * time.Minute)},
		x.clk,
		func(_ context.Context, _ []byte) (WorkloadCredential, error) {
			return WorkloadCredential{Token: []byte("tok-sb-2"), Expiry: now.Add(20 * time.Minute)}, nil
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	mreg := newMemCaptureRegistry()
	cap1 := newCaptureServer(t)
	mreg.publish(1, cap1)

	// 1. Failed constructors leave Guest unbound and untouched.
	sharedGuest := newPinnedGuest(x, cred)
	if _, err := NewSessionRunner(SessionRunnerConfig{
		GenerationID:          0, // invalid
		Incarnation:           testInc,
		captureSourceOverride: mreg.sourceFor(1),
		Guest:                 sharedGuest,
		Dial:                  dialRelayNode(x.node, "guest"),
		Credentials:           cred,
		Clock:                 x.clk,
	}); !errors.Is(err, ErrRunnerInvalidConfig) {
		t.Fatalf("invalid genID constructor = %v, want ErrRunnerInvalidConfig", err)
	}
	if sharedGuest.CaptureSource != nil {
		t.Fatal("failed constructor mutated Guest.CaptureSource")
	}

	// 2. Concurrent constructor contenders on the same Guest -> exact 1 winner.
	const contenders = 4
	ready := make(chan struct{}, contenders)
	goGate := make(chan struct{})
	type res struct {
		r   *SessionRunner
		err error
	}
	resCh := make(chan res, contenders)
	for i := 0; i < contenders; i++ {
		go func() {
			ready <- struct{}{}
			<-goGate
			r, rerr := NewSessionRunner(SessionRunnerConfig{
				GenerationID:          1,
				Incarnation:           testInc,
				captureSourceOverride: mreg.sourceFor(1),
				Guest:                 sharedGuest,
				Dial:                  dialRelayNode(x.node, "guest"),
				Credentials:           cred,
				Clock:                 x.clk,
				Backoff:               zeroJitterBackoff(),
			})
			resCh <- res{r: r, err: rerr}
		}()
	}
	for i := 0; i < contenders; i++ {
		<-ready
	}
	close(goGate)

	var winner *SessionRunner
	var rejected int
	for i := 0; i < contenders; i++ {
		got := <-resCh
		if got.err == nil {
			if winner != nil {
				t.Fatal("more than one concurrent constructor bound the same Guest")
			}
			winner = got.r
		} else {
			if !errors.Is(got.err, ErrGuestAlreadyBound) {
				t.Fatalf("losing constructor err = %v, want ErrGuestAlreadyBound", got.err)
			}
			rejected++
		}
	}
	if winner == nil || rejected != contenders-1 {
		t.Fatalf("winner=%v rejected=%d, want 1 winner and %d rejected", winner != nil, rejected, contenders-1)
	}

	// 3. Sequential reuse while live -> ErrGuestAlreadyBound; failed constructor
	// with invalid config leaves existing binding untouched.
	if err := winner.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := NewSessionRunner(SessionRunnerConfig{
		GenerationID:          2,
		Incarnation:           testInc,
		captureSourceOverride: mreg.sourceFor(2),
		Guest:                 sharedGuest,
		Dial:                  dialRelayNode(x.node, "guest"),
		Credentials:           cred,
		Clock:                 x.clk,
	}); !errors.Is(err, ErrGuestAlreadyBound) {
		t.Fatalf("reuse while live = %v, want ErrGuestAlreadyBound", err)
	}

	// 4. Stop does NOT reset binding; retiring gen-1 + publishing gen-2 yields
	// 0 dials to gen-2 through the old Guest.
	stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	mreg.retire(1)
	if err := winner.Stop(stopCtx); err != nil {
		t.Fatal(err)
	}
	cap2 := newCaptureServer(t)
	mreg.publish(2, cap2)

	if _, err := NewSessionRunner(SessionRunnerConfig{
		GenerationID:          2,
		Incarnation:           testInc,
		captureSourceOverride: mreg.sourceFor(2),
		Guest:                 sharedGuest,
		Dial:                  dialRelayNode(x.node, "guest"),
		Credentials:           cred,
		Previous:              winner,
		Clock:                 x.clk,
	}); !errors.Is(err, ErrGuestAlreadyBound) {
		t.Fatalf("reuse after Stop = %v, want ErrGuestAlreadyBound", err)
	}
	if _, _, err := sharedGuest.CaptureSource.Acquire(context.Background()); !errors.Is(err, ErrCaptureUnavailable) {
		t.Fatalf("old Guest.CaptureSource.Acquire after gen-2 publish = %v, want ErrCaptureUnavailable", err)
	}
	if cap2.dials.Load() != 0 {
		t.Fatalf("gen-2 dialed %d times through old Guest, want 0", cap2.dials.Load())
	}
}

// Item 2: Mandatory single Credentials authority, fresh runner-owned Hello per
// dial, unified Guest.CredentialExpiry, and SEC-3 independent copy & strictly
// future expiry checks on the agreed clock (with zero credential/token dumps).
func TestSessionRunner_SingleCredentialsAuthorityFreshHelloAndSEC3(t *testing.T) {
	t.Run("NilCredentialsRejectedEvenWithSettledPrevious", func(t *testing.T) {
		x := newWorld(t)
		now := x.clk.Now()
		cred, err := NewCredentialCoordinatorWithClock(
			WorkloadCredential{Token: []byte("tok-1"), Expiry: now.Add(10 * time.Minute)},
			x.clk,
			func(_ context.Context, _ []byte) (WorkloadCredential, error) {
				return WorkloadCredential{Token: []byte("tok-2"), Expiry: now.Add(20 * time.Minute)}, nil
			},
		)
		if err != nil {
			t.Fatal(err)
		}
		mreg := newMemCaptureRegistry()
		runner1, err := NewSessionRunner(SessionRunnerConfig{
			GenerationID:          1,
			Incarnation:           testInc,
			captureSourceOverride: mreg.sourceFor(1),
			Guest:                 newPinnedGuest(x, cred),
			Dial:                  dialRelayNode(x.node, "guest"),
			Credentials:           cred,
			Clock:                 x.clk,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := runner1.Stop(context.Background()); err != nil {
			t.Fatal(err)
		}
		if _, err := NewSessionRunner(SessionRunnerConfig{
			GenerationID:          2,
			Incarnation:           testInc,
			captureSourceOverride: mreg.sourceFor(2),
			Guest:                 newPinnedGuest(x, cred),
			Dial:                  dialRelayNode(x.node, "guest"),
			Credentials:           nil,
			Previous:              runner1,
			Clock:                 x.clk,
		}); !errors.Is(err, ErrRunnerInvalidConfig) {
			t.Fatalf("nil Credentials with settled Previous = %v, want ErrRunnerInvalidConfig", err)
		}
	})

	t.Run("FreshHelloRedialRefreshAuthAndGuestExpiryFollowRotatedCredential", func(t *testing.T) {
		x := newWorld(t)
		now := x.clk.Now()
		exp1 := now.Add(10 * time.Minute)
		exp2 := now.Add(25 * time.Minute)
		tok1 := []byte("tok-chain-gen1")
		tok2 := []byte("tok-chain-gen2")

		cred, err := NewCredentialCoordinatorWithClock(
			WorkloadCredential{Token: tok1, Expiry: exp1},
			x.clk,
			func(_ context.Context, _ []byte) (WorkloadCredential, error) {
				return WorkloadCredential{Token: tok2, Expiry: exp2}, nil
			},
		)
		if err != nil {
			t.Fatal(err)
		}
		mreg := newMemCaptureRegistry()
		cap1 := newCaptureServer(t)
		mreg.publish(1, cap1)

		var mu sync.Mutex
		var dialTokens [][]byte
		var dialHellos []*conduitv1.Hello
		var refreshTokens [][]byte
		refreshCh := make(chan struct{}, 8)
		welCh := make(chan *conduitv1.Welcome, 8)
		baseDial := dialRelayNode(x.node, "guest")

		mkDial := func() SessionDialFunc {
			return func(ctx context.Context, cfg conduit.Config, hello *conduitv1.Hello, tok []byte) (conduit.LocalSession, *conduitv1.Welcome, error) {
				mu.Lock()
				dialTokens = append(dialTokens, append([]byte(nil), tok...))
				dialHellos = append(dialHellos, hello)
				mu.Unlock()
				ls, w, derr := baseDial(ctx, cfg, hello, tok)
				if derr != nil {
					return nil, nil, derr
				}
				return &tokenCapturingSession{
					LocalSession: ls,
					onRefresh: func(c []byte) {
						mu.Lock()
						refreshTokens = append(refreshTokens, append([]byte(nil), c...))
						mu.Unlock()
						refreshCh <- struct{}{}
					},
				}, w, nil
			}
		}

		// Gen-1: initial dial + Guest.CredentialExpiry reflects tok1/exp1.
		g1 := newPinnedGuest(x, cred)
		g1.CredentialExpiry = func() time.Time { return time.Time{} } // must be overwritten by constructor
		runner1, err := NewSessionRunner(SessionRunnerConfig{
			GenerationID:          1,
			Incarnation:           testInc,
			captureSourceOverride: mreg.sourceFor(1),
			Guest:                 g1,
			Dial:                  mkDial(),
			Credentials:           cred,
			Clock:                 x.clk,
			Backoff:               zeroJitterBackoff(),
			OnSession: func(_ context.Context, _ conduit.LocalSession, w *conduitv1.Welcome) {
				welCh <- w
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if !g1.CredentialExpiry().Equal(exp1) {
			t.Fatal("g1.CredentialExpiry did not match initial credential expiry")
		}
		if err := runner1.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		_ = relaytest.Wait(t, welCh, "gen-1 welcome")

		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := runner1.Stop(stopCtx); err != nil {
			t.Fatal(err)
		}
		if err := cred.RotateAfterJoin(context.Background(), runner1); err != nil {
			t.Fatal(err)
		}

		// Gen-2: initial dial, redial, periodic RefreshAuth, and Guest.CredentialExpiry
		// all reflect rotated tok2/exp2 with fresh Hello per dial.
		g2 := newPinnedGuest(x, cred)
		runner2, err := NewSessionRunner(SessionRunnerConfig{
			GenerationID:          2,
			Incarnation:           testInc,
			captureSourceOverride: mreg.sourceFor(2),
			Guest:                 g2,
			Dial:                  mkDial(),
			Credentials:           cred,
			Previous:              runner1,
			Clock:                 x.clk,
			Backoff:               zeroJitterBackoff(),
			InitialCheckDelay:     2 * time.Second,
			OnSession: func(_ context.Context, _ conduit.LocalSession, w *conduitv1.Welcome) {
				welCh <- w
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if !g2.CredentialExpiry().Equal(exp2) {
			t.Fatal("g2.CredentialExpiry did not match rotated credential expiry")
		}
		if err := runner2.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = runner2.Stop(stopCtx) }()
		wel2a := relaytest.Wait(t, welCh, "gen-2 initial welcome")

		// Trigger periodic RefreshAuth on gen-2.
		if !x.clk.WaitForTimer(5*time.Second, x.clk.Now().Add(2*time.Second)) {
			t.Fatal("gen-2 initial check timer not armed")
		}
		x.clk.Advance(2 * time.Second)
		relaytest.Wait(t, refreshCh, "gen-2 periodic RefreshAuth")

		// Force a redial on gen-2 and confirm fresh Hello + tok2.
		rs2a, _, ok := x.node.Relay.Local(context.Background(), wel2a.GetSessionId())
		if !ok {
			t.Fatal("relay missing gen-2 session A")
		}
		if err := rs2a.CloseWithCode(conduit.CloseUnauthenticated, "redial"); err != nil {
			t.Fatal(err)
		}
		_ = relaytest.Wait(t, welCh, "gen-2 redial welcome")

		mu.Lock()
		gotDialCount := len(dialTokens)
		gen1Matches := gotDialCount >= 1 && bytes.Equal(dialTokens[0], tok1)
		gen2InitMatches := gotDialCount >= 2 && bytes.Equal(dialTokens[1], tok2)
		gen2RedialMatches := gotDialCount >= 3 && bytes.Equal(dialTokens[2], tok2)
		freshHellos := len(dialHellos) >= 3 && dialHellos[0] != dialHellos[1] && dialHellos[1] != dialHellos[2]
		helloValid := freshHellos && dialHellos[2].GetPrincipalId() == testAlloc &&
			dialHellos[2].GetCapabilities().GetEndpointIncarnation() == testInc
		refreshMatches := len(refreshTokens) >= 1 && bytes.Equal(refreshTokens[0], tok2)
		mu.Unlock()

		if !gen1Matches || !gen2InitMatches || !gen2RedialMatches {
			t.Fatal("dial tokens did not reflect expected generation credentials")
		}
		if !freshHellos || !helloValid {
			t.Fatal("runner did not construct fresh valid runner-owned Hello per dial")
		}
		if !refreshMatches {
			t.Fatal("periodic RefreshAuth did not carry rotated credential")
		}
	})

	t.Run("SEC3_MutatedInputUnchangedAndNonFutureExpiryRejected", func(t *testing.T) {
		const secretOld = "sec3-old-secret-token-never-log"
		const secretNew = "sec3-new-secret-token-never-log"

		cases := []struct {
			name string
			fn   func(now time.Time) CredentialRefreshFunc
		}{
			{
				name: "callback_mutates_input_and_returns_unchanged_token",
				fn: func(now time.Time) CredentialRefreshFunc {
					return func(_ context.Context, in []byte) (WorkloadCredential, error) {
						orig := append([]byte(nil), in...)
						if len(in) > 0 {
							in[0] ^= 0xff // mutate caller-provided input slice in place
						}
						return WorkloadCredential{Token: orig, Expiry: now.Add(10 * time.Minute)}, nil
					}
				},
			},
			{
				name: "expired_expiry_on_agreed_clock",
				fn: func(now time.Time) CredentialRefreshFunc {
					return func(_ context.Context, _ []byte) (WorkloadCredential, error) {
						return WorkloadCredential{Token: []byte(secretNew), Expiry: now.Add(-time.Second)}, nil
					}
				},
			},
			{
				name: "equal_to_now_expiry_on_agreed_clock",
				fn: func(now time.Time) CredentialRefreshFunc {
					return func(_ context.Context, _ []byte) (WorkloadCredential, error) {
						return WorkloadCredential{Token: []byte(secretNew), Expiry: now}, nil
					}
				},
			},
		}

		x := newWorld(t)
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				now := x.clk.Now()
				cred, err := NewCredentialCoordinatorWithClock(
					WorkloadCredential{Token: []byte(secretOld), Expiry: now.Add(10 * time.Minute)},
					x.clk,
					tc.fn(now),
				)
				if err != nil {
					t.Fatal(err)
				}
				mreg := newMemCaptureRegistry()
				runner1, err := NewSessionRunner(SessionRunnerConfig{
					GenerationID:          1,
					Incarnation:           testInc,
					captureSourceOverride: mreg.sourceFor(1),
					Guest:                 newPinnedGuest(x, cred),
					Dial:                  dialRelayNode(x.node, "guest"),
					Credentials:           cred,
					Clock:                 x.clk,
				})
				if err != nil {
					t.Fatal(err)
				}
				if err := runner1.Start(context.Background()); err != nil {
					t.Fatal(err)
				}
				stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				if err := runner1.Stop(stopCtx); err != nil {
					t.Fatal(err)
				}

				rotErr := cred.RotateAfterJoin(context.Background(), runner1)
				if !errors.Is(rotErr, ErrCredentialRotationUnrecoverable) {
					t.Fatal("expected ErrCredentialRotationUnrecoverable")
				}
				if strings.Contains(rotErr.Error(), secretOld) || strings.Contains(rotErr.Error(), secretNew) {
					t.Fatal("rotation error leaked secret token material")
				}
				if !cred.Unrecoverable() || cred.LiveToken() != nil || !cred.Expiry().IsZero() {
					t.Fatal("coordinator did not fail closed with wiped credential")
				}
			})
		}
	})
}

type tokenCapturingSession struct {
	conduit.LocalSession
	onRefresh func(cred []byte)
}

func (s *tokenCapturingSession) RefreshAuth(credential []byte, streamID uint32) error {
	if streamID != 0 || len(credential) == 0 {
		return s.LocalSession.RefreshAuth(credential, streamID)
	}
	select {
	case <-s.Done():
		return conduit.ErrSessionClosed
	default:
	}
	if s.onRefresh != nil {
		s.onRefresh(credential)
	}
	return nil
}

// Item 3: Independently kill both R2 surviving mutants — (1) owner theft via
// Previous: nil while original owner is live & unrotated, and (2) dial-error
// retry cap bounded at 1 initial + 5 retries (6 total dials).
func TestSessionRunner_KillsR2Mutants_OwnerTheftAndDialErrorCap(t *testing.T) {
	t.Run("OwnerTheftBlockedWhileOriginalLiveAndUnrotated", func(t *testing.T) {
		x := newWorld(t)
		now := x.clk.Now()
		cred, err := NewCredentialCoordinatorWithClock(
			WorkloadCredential{Token: []byte("tok-orig-1"), Expiry: now.Add(10 * time.Minute)},
			x.clk,
			func(_ context.Context, _ []byte) (WorkloadCredential, error) {
				return WorkloadCredential{Token: []byte("tok-orig-2"), Expiry: now.Add(20 * time.Minute)}, nil
			},
		)
		if err != nil {
			t.Fatal(err)
		}
		mreg := newMemCaptureRegistry()
		wel1Ch := make(chan *conduitv1.Welcome, 2)
		runner1, err := NewSessionRunner(SessionRunnerConfig{
			GenerationID:          1,
			Incarnation:           testInc,
			captureSourceOverride: mreg.sourceFor(1),
			Guest:                 newPinnedGuest(x, cred),
			Dial:                  dialRelayNode(x.node, "guest"),
			Credentials:           cred,
			Clock:                 x.clk,
			Backoff:               zeroJitterBackoff(),
			OnSession: func(_ context.Context, _ conduit.LocalSession, w *conduitv1.Welcome) {
				wel1Ch <- w
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := runner1.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		_ = relaytest.Wait(t, wel1Ch, "original owner welcome")

		// Attempt owner theft with Previous: nil while runner1 is live and unrotated.
		var thiefDials atomic.Int32
		thief, err := NewSessionRunner(SessionRunnerConfig{
			GenerationID:          2,
			Incarnation:           testInc,
			captureSourceOverride: mreg.sourceFor(2),
			Guest:                 newPinnedGuest(x, cred),
			Dial: func(ctx context.Context, cfg conduit.Config, hello *conduitv1.Hello, tok []byte) (conduit.LocalSession, *conduitv1.Welcome, error) {
				thiefDials.Add(1)
				return dialRelayNode(x.node, "guest")(ctx, cfg, hello, tok)
			},
			Credentials: cred,
			Previous:    nil,
			Clock:       x.clk,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := thief.Start(context.Background()); !errors.Is(err, ErrCredentialHandoffRequired) {
			t.Fatalf("thief.Start while live owner unrotated = %v, want ErrCredentialHandoffRequired", err)
		}
		if thiefDials.Load() != 0 {
			t.Fatalf("thief dialed %d times, want 0", thiefDials.Load())
		}

		// Original owner still holds ownership and can retire + rotate cleanly.
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := runner1.Stop(stopCtx); err != nil {
			t.Fatal(err)
		}
		if err := cred.RotateAfterJoin(context.Background(), runner1); err != nil {
			t.Fatalf("original owner RotateAfterJoin after blocked theft: %v", err)
		}
	})

	t.Run("AlwaysFailingDialBoundedAt1InitialPlus5Retries", func(t *testing.T) {
		x := newWorld(t)
		now := x.clk.Now()
		cred, err := NewCredentialCoordinatorWithClock(
			WorkloadCredential{Token: []byte("tok-dialerr-1"), Expiry: now.Add(10 * time.Minute)},
			x.clk,
			func(_ context.Context, _ []byte) (WorkloadCredential, error) {
				return WorkloadCredential{Token: []byte("tok-dialerr-2"), Expiry: now.Add(20 * time.Minute)}, nil
			},
		)
		if err != nil {
			t.Fatal(err)
		}
		mreg := newMemCaptureRegistry()
		var dialAttempts atomic.Int32
		var failNotifications atomic.Int32
		failCh := make(chan error, 4)

		runner, err := NewSessionRunner(SessionRunnerConfig{
			GenerationID:          1,
			Incarnation:           testInc,
			captureSourceOverride: mreg.sourceFor(1),
			Guest:                 newPinnedGuest(x, cred),
			Dial: func(_ context.Context, _ conduit.Config, _ *conduitv1.Hello, _ []byte) (conduit.LocalSession, *conduitv1.Welcome, error) {
				dialAttempts.Add(1)
				return nil, nil, errors.New("dial unreachable")
			},
			Credentials:        cred,
			Clock:              x.clk,
			Backoff:            zeroJitterBackoff(),
			MaxRecoveryRetries: DefaultMaxRecoveryRetries,
			OnFailure: func(err error) {
				failNotifications.Add(1)
				failCh <- err
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := runner.Start(context.Background()); err != nil {
			t.Fatal(err)
		}

		termErr := relaytest.Wait(t, failCh, "dial-error retry exhaustion")
		if !errors.Is(termErr, ErrRunnerRetryExhausted) {
			t.Fatalf("terminal error = %v, want ErrRunnerRetryExhausted", termErr)
		}
		if !errors.Is(runner.Err(), ErrRunnerRetryExhausted) {
			t.Fatalf("runner.Err() = %v, want ErrRunnerRetryExhausted", runner.Err())
		}
		x.clk.Advance(10 * time.Minute)
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := runner.Stop(stopCtx); err != nil {
			t.Fatalf("runner.Stop after dial exhaustion: %v", err)
		}
		if !runner.IsSettled() {
			t.Fatal("runner not settled after Stop")
		}
		if got := dialAttempts.Load(); got != int32(DefaultMaxRecoveryRetries+1) {
			t.Fatalf("dialAttempts = %d, want %d (1 initial + 5 retries)", got, DefaultMaxRecoveryRetries+1)
		}
		if got := failNotifications.Load(); got != 1 {
			t.Fatalf("failNotifications = %d, want 1", got)
		}
	})
}

// syntheticSession is a deterministic LocalSession double for GoAway budget,
// late draining Done, and parent-context cancellation tests.
type syntheticSession struct {
	conduit.LocalSession
	goAwayCh  chan struct{}
	goAwayOne sync.Once
	doneCh    chan struct{}
	doneOne   sync.Once
	closed    atomic.Bool
}

func newSyntheticSession() *syntheticSession {
	return &syntheticSession{
		goAwayCh: make(chan struct{}),
		doneCh:   make(chan struct{}),
	}
}

func (s *syntheticSession) triggerGoAway()                  { s.goAwayOne.Do(func() { close(s.goAwayCh) }) }
func (s *syntheticSession) finishDrain()                    { s.doneOne.Do(func() { close(s.doneCh) }) }
func (s *syntheticSession) GoAwayReceived() <-chan struct{} { return s.goAwayCh }
func (s *syntheticSession) Done() <-chan struct{}           { return s.doneCh }
func (s *syntheticSession) Err() error                      { return conduit.ErrSessionClosed }
func (s *syntheticSession) RefreshAuth(_ []byte, _ uint32) error {
	select {
	case <-s.doneCh:
		return conduit.ErrSessionClosed
	default:
		return nil
	}
}
func (s *syntheticSession) Close() error {
	s.closed.Store(true)
	s.finishDrain()
	return nil
}

// Item 4: Planned GoAway drains share the same 5-replacement per-generation
// budget (1 initial + 5 replacements), late Done on draining sessions never
// double-charges, mixed dial failures + drains share the budget, and the 6th
// required replacement terminates Watch and closes active + draining sessions.
func TestSessionRunner_PlannedGoAwayBudgetAndNoDoubleCharge(t *testing.T) {
	t.Run("FivePlannedGoAwaysWithLateDrainingDoneZeroDoubleCharge", func(t *testing.T) {
		x := newWorld(t)
		now := x.clk.Now()
		cred, err := NewCredentialCoordinatorWithClock(
			WorkloadCredential{Token: []byte("tok-ga-1"), Expiry: now.Add(24 * time.Hour)},
			x.clk,
			func(_ context.Context, _ []byte) (WorkloadCredential, error) {
				return WorkloadCredential{Token: []byte("tok-ga-2"), Expiry: now.Add(48 * time.Hour)}, nil
			},
		)
		if err != nil {
			t.Fatal(err)
		}
		mreg := newMemCaptureRegistry()
		var dialCount atomic.Int32
		sessCh := make(chan *syntheticSession, 16)
		failCh := make(chan error, 1)

		runner, err := NewSessionRunner(SessionRunnerConfig{
			GenerationID:          1,
			Incarnation:           testInc,
			captureSourceOverride: mreg.sourceFor(1),
			Guest:                 newPinnedGuest(x, cred),
			Dial: func(_ context.Context, _ conduit.Config, _ *conduitv1.Hello, _ []byte) (conduit.LocalSession, *conduitv1.Welcome, error) {
				dialCount.Add(1)
				s := newSyntheticSession()
				sessCh <- s
				return s, &conduitv1.Welcome{SessionId: "syn", ConnectionEpoch: int64(dialCount.Load())}, nil
			},
			Credentials:        cred,
			Clock:              x.clk,
			Backoff:            zeroJitterBackoff(),
			MaxRecoveryRetries: DefaultMaxRecoveryRetries,
			OnFailure:          func(err error) { failCh <- err },
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := runner.Start(context.Background()); err != nil {
			t.Fatal(err)
		}

		// Initial session + 5 planned GoAway replacements (6 total sessions).
		sessions := make([]*syntheticSession, 0, DefaultMaxRecoveryRetries+1)
		cur := relaytest.Wait(t, sessCh, "initial session")
		sessions = append(sessions, cur)

		for i := 0; i < DefaultMaxRecoveryRetries; i++ {
			// Advance clock beyond BackoffResetLive to prove elapsed time never resets budget.
			x.clk.Advance(90 * time.Second)
			draining := cur
			draining.triggerGoAway()
			next := relaytest.Wait(t, sessCh, "replacement session after GoAway")
			sessions = append(sessions, next)
			// Close early draining sessions late (while keeping the last one still draining
			// across exhaustion to verify terminal closure closes draining sessions too).
			if i < DefaultMaxRecoveryRetries-1 {
				draining.finishDrain()
			}
			cur = next
		}

		// 6th required replacement -> terminal exhaustion, closes active AND still-draining sessions.
		cur.triggerGoAway()
		termErr := relaytest.Wait(t, failCh, "6th GoAway exhaustion")
		if !errors.Is(termErr, ErrRunnerRetryExhausted) {
			t.Fatalf("terminal error = %v, want ErrRunnerRetryExhausted", termErr)
		}

		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := runner.Stop(stopCtx); err != nil {
			t.Fatalf("runner.Stop: %v", err)
		}
		if got := dialCount.Load(); got != int32(DefaultMaxRecoveryRetries+1) {
			t.Fatalf("dialCount = %d, want %d (zero double-charge on late Done)", got, DefaultMaxRecoveryRetries+1)
		}
		for i, s := range sessions {
			select {
			case <-s.Done():
			default:
				t.Fatalf("session %d was not closed on terminal exhaustion", i)
			}
		}
	})

	t.Run("MixedDialFailuresAndPlannedGoAwaysShareBudget", func(t *testing.T) {
		x := newWorld(t)
		now := x.clk.Now()
		cred, err := NewCredentialCoordinatorWithClock(
			WorkloadCredential{Token: []byte("tok-mix-1"), Expiry: now.Add(24 * time.Hour)},
			x.clk,
			func(_ context.Context, _ []byte) (WorkloadCredential, error) {
				return WorkloadCredential{Token: []byte("tok-mix-2"), Expiry: now.Add(48 * time.Hour)}, nil
			},
		)
		if err != nil {
			t.Fatal(err)
		}
		mreg := newMemCaptureRegistry()
		var dialCount atomic.Int32
		sessCh := make(chan *syntheticSession, 16)
		failCh := make(chan error, 1)

		// Dial 1: fail (retry 1)
		// Dial 2: succeed (sess A) -> GoAway (retry 2)
		// Dial 3: fail (retry 3)
		// Dial 4: succeed (sess B) -> GoAway (retry 4)
		// Dial 5: succeed (sess C) -> GoAway (retry 5)
		// Dial 6: succeed (sess D) -> GoAway (retry 6 > 5 -> exhausted!)
		runner, err := NewSessionRunner(SessionRunnerConfig{
			GenerationID:          1,
			Incarnation:           testInc,
			captureSourceOverride: mreg.sourceFor(1),
			Guest:                 newPinnedGuest(x, cred),
			Dial: func(_ context.Context, _ conduit.Config, _ *conduitv1.Hello, _ []byte) (conduit.LocalSession, *conduitv1.Welcome, error) {
				n := dialCount.Add(1)
				if n == 1 || n == 3 {
					return nil, nil, errors.New("transient dial error")
				}
				s := newSyntheticSession()
				sessCh <- s
				return s, &conduitv1.Welcome{SessionId: "mix", ConnectionEpoch: int64(n)}, nil
			},
			Credentials:        cred,
			Clock:              x.clk,
			Backoff:            zeroJitterBackoff(),
			MaxRecoveryRetries: DefaultMaxRecoveryRetries,
			OnFailure:          func(err error) { failCh <- err },
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := runner.Start(context.Background()); err != nil {
			t.Fatal(err)
		}

		var live []*syntheticSession
		for i := 0; i < 4; i++ {
			s := relaytest.Wait(t, sessCh, "mixed session")
			live = append(live, s)
			s.triggerGoAway()
		}

		termErr := relaytest.Wait(t, failCh, "mixed budget exhaustion")
		if !errors.Is(termErr, ErrRunnerRetryExhausted) {
			t.Fatalf("terminal error = %v, want ErrRunnerRetryExhausted", termErr)
		}
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := runner.Stop(stopCtx); err != nil {
			t.Fatal(err)
		}
		if got := dialCount.Load(); got != int32(DefaultMaxRecoveryRetries+1) {
			t.Fatalf("mixed dialCount = %d, want %d", got, DefaultMaxRecoveryRetries+1)
		}
		for i, s := range live {
			select {
			case <-s.Done():
			default:
				t.Fatalf("mixed session %d not closed on exhaustion", i)
			}
		}
	})
}

// Item 5 (SEC-2): Parent-context cancellation seals the runner, closes both
// active and draining sessions, rejects late dial completions, and joins
// boundedly under concurrent Stop().
func TestSessionRunner_SEC2_ParentContextCancelClosesSessionsAndBoundedJoin(t *testing.T) {
	t.Run("ParentCancelClosesActiveAndDrainingWithConcurrentStop", func(t *testing.T) {
		x := newWorld(t)
		now := x.clk.Now()
		cred, err := NewCredentialCoordinatorWithClock(
			WorkloadCredential{Token: []byte("tok-sec2-1"), Expiry: now.Add(10 * time.Minute)},
			x.clk,
			func(_ context.Context, _ []byte) (WorkloadCredential, error) {
				return WorkloadCredential{Token: []byte("tok-sec2-2"), Expiry: now.Add(20 * time.Minute)}, nil
			},
		)
		if err != nil {
			t.Fatal(err)
		}
		mreg := newMemCaptureRegistry()
		sessCh := make(chan *syntheticSession, 4)

		runner, err := NewSessionRunner(SessionRunnerConfig{
			GenerationID:          1,
			Incarnation:           testInc,
			captureSourceOverride: mreg.sourceFor(1),
			Guest:                 newPinnedGuest(x, cred),
			Dial: func(_ context.Context, _ conduit.Config, _ *conduitv1.Hello, _ []byte) (conduit.LocalSession, *conduitv1.Welcome, error) {
				s := newSyntheticSession()
				sessCh <- s
				return s, &conduitv1.Welcome{SessionId: "sec2", ConnectionEpoch: 1}, nil
			},
			Credentials: cred,
			Clock:       x.clk,
			Backoff:     zeroJitterBackoff(),
		})
		if err != nil {
			t.Fatal(err)
		}

		parentCtx, cancelParent := context.WithCancel(context.Background())
		if err := runner.Start(parentCtx); err != nil {
			t.Fatal(err)
		}
		draining := relaytest.Wait(t, sessCh, "draining session")
		draining.triggerGoAway()
		active := relaytest.Wait(t, sessCh, "active replacement session")

		// Cancel parentCtx concurrently with bounded Stop.
		stopErrCh := make(chan error, 1)
		stopCtx, cancelStop := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancelStop()
		go func() {
			stopErrCh <- runner.Stop(stopCtx)
		}()
		cancelParent()

		if err := <-stopErrCh; err != nil {
			t.Fatalf("concurrent Stop during parent cancel: %v", err)
		}
		if !runner.IsSettled() {
			t.Fatal("runner not settled after concurrent parent cancel and Stop")
		}
		relaytest.Wait(t, draining.Done(), "draining session closed on parent cancel")
		relaytest.Wait(t, active.Done(), "active session closed on parent cancel")
	})

	t.Run("ParentCancelClosesLateDialWithoutSpawning", func(t *testing.T) {
		x := newWorld(t)
		now := x.clk.Now()
		cred, err := NewCredentialCoordinatorWithClock(
			WorkloadCredential{Token: []byte("tok-late-1"), Expiry: now.Add(10 * time.Minute)},
			x.clk,
			func(_ context.Context, _ []byte) (WorkloadCredential, error) {
				return WorkloadCredential{Token: []byte("tok-late-2"), Expiry: now.Add(20 * time.Minute)}, nil
			},
		)
		if err != nil {
			t.Fatal(err)
		}
		mreg := newMemCaptureRegistry()
		inDial := make(chan struct{})
		releaseDial := make(chan struct{})
		lateSess := newSyntheticSession()
		var spawned atomic.Bool

		runner, err := NewSessionRunner(SessionRunnerConfig{
			GenerationID:          1,
			Incarnation:           testInc,
			captureSourceOverride: mreg.sourceFor(1),
			Guest:                 newPinnedGuest(x, cred),
			Dial: func(_ context.Context, _ conduit.Config, _ *conduitv1.Hello, _ []byte) (conduit.LocalSession, *conduitv1.Welcome, error) {
				close(inDial)
				<-releaseDial
				return lateSess, &conduitv1.Welcome{SessionId: "late", ConnectionEpoch: 1}, nil
			},
			Credentials: cred,
			Clock:       x.clk,
			OnSession: func(_ context.Context, _ conduit.LocalSession, _ *conduitv1.Welcome) {
				spawned.Store(true)
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		parentCtx, cancelParent := context.WithCancel(context.Background())
		if err := runner.Start(parentCtx); err != nil {
			t.Fatal(err)
		}
		relaytest.Wait(t, inDial, "entered dial")
		cancelParent()
		close(releaseDial)

		relaytest.Wait(t, lateSess.Done(), "late dial session closed immediately")
		stopCtx, cancelStop := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancelStop()
		if err := runner.Stop(stopCtx); err != nil {
			t.Fatalf("Stop after late dial cancel: %v", err)
		}
		if spawned.Load() {
			t.Fatal("OnSession spawned for late dial after parentCtx cancellation")
		}
	})
}

// A1: Retry backoff pacing and cancellation on both dial-error and GoAway
// paths, plus separate parent-context cancellation and Stop() during pending
// backoff (zero fake-clock advance required for cancellation exit).
func TestSessionRunner_RetryBackoffPacingAndCancellation(t *testing.T) {
	const backoffDelay = 7 * time.Second
	fixedBackoff := func() *conduit.Backoff {
		return &conduit.Backoff{
			Base: backoffDelay,
			Max:  backoffDelay,
			Rand: func(n int64) int64 { return n - 1 },
		}
	}

	t.Run("DialErrorPacing", func(t *testing.T) {
		x := newWorld(t)
		now := x.clk.Now()
		cred, err := NewCredentialCoordinatorWithClock(
			WorkloadCredential{Token: []byte("tok-bo-de-1"), Expiry: now.Add(time.Hour)},
			x.clk,
			func(_ context.Context, _ []byte) (WorkloadCredential, error) {
				return WorkloadCredential{Token: []byte("tok-bo-de-2"), Expiry: now.Add(2 * time.Hour)}, nil
			},
		)
		if err != nil {
			t.Fatal(err)
		}
		mreg := newMemCaptureRegistry()
		var dialCount atomic.Int32
		dial1Ch := make(chan struct{})
		dial2Ch := make(chan struct{})

		runner, err := NewSessionRunner(SessionRunnerConfig{
			GenerationID:          1,
			Incarnation:           testInc,
			captureSourceOverride: mreg.sourceFor(1),
			Guest:                 newPinnedGuest(x, cred),
			Dial: func(_ context.Context, _ conduit.Config, _ *conduitv1.Hello, _ []byte) (conduit.LocalSession, *conduitv1.Welcome, error) {
				n := dialCount.Add(1)
				if n == 1 {
					close(dial1Ch)
					return nil, nil, errors.New("dial failure 1")
				}
				if n == 2 {
					close(dial2Ch)
				}
				return newSyntheticSession(), &conduitv1.Welcome{SessionId: "bo-de", ConnectionEpoch: int64(n)}, nil
			},
			Credentials:       cred,
			Clock:             x.clk,
			Backoff:           fixedBackoff(),
			InitialCheckDelay: 5 * time.Minute,
			MaxCheckInterval:  5 * time.Minute,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := runner.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		defer func() { _ = runner.Stop(stopCtx) }()

		relaytest.Wait(t, dial1Ch, "first failing dial")
		expectedAt := x.clk.Now().Add(backoffDelay)
		if !x.clk.WaitForTimer(5*time.Second, expectedAt) {
			t.Fatal("backoff timer not armed at expected deadline")
		}

		// Advance short of backoff expiry -> zero early dial.
		x.clk.Advance(backoffDelay - time.Second)
		if got := dialCount.Load(); got != 1 {
			t.Fatalf("early dial occurred before backoff expiry: dialCount=%d, want 1", got)
		}

		// Advance to exact expiry -> exactly one replacement dial.
		x.clk.Advance(time.Second)
		relaytest.Wait(t, dial2Ch, "replacement dial at backoff expiry")
		if got := dialCount.Load(); got != 2 {
			t.Fatalf("dialCount after backoff expiry = %d, want 2", got)
		}
	})

	t.Run("GoAwayPacing", func(t *testing.T) {
		x := newWorld(t)
		now := x.clk.Now()
		cred, err := NewCredentialCoordinatorWithClock(
			WorkloadCredential{Token: []byte("tok-bo-ga-1"), Expiry: now.Add(time.Hour)},
			x.clk,
			func(_ context.Context, _ []byte) (WorkloadCredential, error) {
				return WorkloadCredential{Token: []byte("tok-bo-ga-2"), Expiry: now.Add(2 * time.Hour)}, nil
			},
		)
		if err != nil {
			t.Fatal(err)
		}
		mreg := newMemCaptureRegistry()
		var dialCount atomic.Int32
		sess1 := newSyntheticSession()
		dial1Ch := make(chan struct{})
		dial2Ch := make(chan struct{})

		runner, err := NewSessionRunner(SessionRunnerConfig{
			GenerationID:          1,
			Incarnation:           testInc,
			captureSourceOverride: mreg.sourceFor(1),
			Guest:                 newPinnedGuest(x, cred),
			Dial: func(_ context.Context, _ conduit.Config, _ *conduitv1.Hello, _ []byte) (conduit.LocalSession, *conduitv1.Welcome, error) {
				n := dialCount.Add(1)
				if n == 1 {
					close(dial1Ch)
					return sess1, &conduitv1.Welcome{SessionId: "bo-ga-1", ConnectionEpoch: 1}, nil
				}
				if n == 2 {
					close(dial2Ch)
				}
				return newSyntheticSession(), &conduitv1.Welcome{SessionId: "bo-ga-2", ConnectionEpoch: int64(n)}, nil
			},
			Credentials:       cred,
			Clock:             x.clk,
			Backoff:           fixedBackoff(),
			InitialCheckDelay: 5 * time.Minute,
			MaxCheckInterval:  5 * time.Minute,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := runner.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		defer func() { _ = runner.Stop(stopCtx) }()

		relaytest.Wait(t, dial1Ch, "initial session dialed")
		sess1.triggerGoAway()
		expectedAt := x.clk.Now().Add(backoffDelay)
		if !x.clk.WaitForTimer(5*time.Second, expectedAt) {
			t.Fatal("GoAway backoff timer not armed at expected deadline")
		}

		// Advance short of backoff expiry -> zero early dial.
		x.clk.Advance(backoffDelay - time.Second)
		if got := dialCount.Load(); got != 1 {
			t.Fatalf("early GoAway replacement before backoff expiry: dialCount=%d, want 1", got)
		}

		// Advance to exact expiry -> exactly one replacement dial.
		x.clk.Advance(time.Second)
		relaytest.Wait(t, dial2Ch, "GoAway replacement at backoff expiry")
		if got := dialCount.Load(); got != 2 {
			t.Fatalf("dialCount after GoAway backoff expiry = %d, want 2", got)
		}
	})

	t.Run("ParentCancelDuringPendingBackoff", func(t *testing.T) {
		x := newWorld(t)
		now := x.clk.Now()
		cred, err := NewCredentialCoordinatorWithClock(
			WorkloadCredential{Token: []byte("tok-bo-pc-1"), Expiry: now.Add(time.Hour)},
			x.clk,
			func(_ context.Context, _ []byte) (WorkloadCredential, error) {
				return WorkloadCredential{Token: []byte("tok-bo-pc-2"), Expiry: now.Add(2 * time.Hour)}, nil
			},
		)
		if err != nil {
			t.Fatal(err)
		}
		mreg := newMemCaptureRegistry()
		var dialCount atomic.Int32
		dial1Ch := make(chan struct{})

		runner, err := NewSessionRunner(SessionRunnerConfig{
			GenerationID:          1,
			Incarnation:           testInc,
			captureSourceOverride: mreg.sourceFor(1),
			Guest:                 newPinnedGuest(x, cred),
			Dial: func(_ context.Context, _ conduit.Config, _ *conduitv1.Hello, _ []byte) (conduit.LocalSession, *conduitv1.Welcome, error) {
				if dialCount.Add(1) == 1 {
					close(dial1Ch)
				}
				return nil, nil, errors.New("dial failure")
			},
			Credentials:       cred,
			Clock:             x.clk,
			Backoff:           fixedBackoff(),
			InitialCheckDelay: 5 * time.Minute,
			MaxCheckInterval:  5 * time.Minute,
		})
		if err != nil {
			t.Fatal(err)
		}
		parentCtx, cancelParent := context.WithCancel(context.Background())
		if err := runner.Start(parentCtx); err != nil {
			t.Fatal(err)
		}
		relaytest.Wait(t, dial1Ch, "first failing dial")
		if !x.clk.WaitForTimer(5*time.Second, x.clk.Now().Add(backoffDelay)) {
			t.Fatal("backoff timer not armed")
		}

		// Cancel parentCtx with ZERO fake-clock advance -> exits cleanly.
		cancelParent()
		stopCtx, cancelStop := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancelStop()
		if err := runner.Stop(stopCtx); err != nil {
			t.Fatalf("Stop after parent cancel during pending backoff: %v", err)
		}
		if got := dialCount.Load(); got != 1 {
			t.Fatalf("dialCount = %d, want 1", got)
		}
	})

	t.Run("StopDuringPendingBackoff", func(t *testing.T) {
		x := newWorld(t)
		now := x.clk.Now()
		cred, err := NewCredentialCoordinatorWithClock(
			WorkloadCredential{Token: []byte("tok-bo-st-1"), Expiry: now.Add(time.Hour)},
			x.clk,
			func(_ context.Context, _ []byte) (WorkloadCredential, error) {
				return WorkloadCredential{Token: []byte("tok-bo-st-2"), Expiry: now.Add(2 * time.Hour)}, nil
			},
		)
		if err != nil {
			t.Fatal(err)
		}
		mreg := newMemCaptureRegistry()
		var dialCount atomic.Int32
		dial1Ch := make(chan struct{})

		runner, err := NewSessionRunner(SessionRunnerConfig{
			GenerationID:          1,
			Incarnation:           testInc,
			captureSourceOverride: mreg.sourceFor(1),
			Guest:                 newPinnedGuest(x, cred),
			Dial: func(_ context.Context, _ conduit.Config, _ *conduitv1.Hello, _ []byte) (conduit.LocalSession, *conduitv1.Welcome, error) {
				if dialCount.Add(1) == 1 {
					close(dial1Ch)
				}
				return nil, nil, errors.New("dial failure")
			},
			Credentials:       cred,
			Clock:             x.clk,
			Backoff:           fixedBackoff(),
			InitialCheckDelay: 5 * time.Minute,
			MaxCheckInterval:  5 * time.Minute,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := runner.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		relaytest.Wait(t, dial1Ch, "first failing dial")
		if !x.clk.WaitForTimer(5*time.Second, x.clk.Now().Add(backoffDelay)) {
			t.Fatal("backoff timer not armed")
		}

		// Stop() directly with ZERO fake-clock advance -> exits cleanly.
		stopCtx, cancelStop := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancelStop()
		if err := runner.Stop(stopCtx); err != nil {
			t.Fatalf("Stop during pending backoff: %v", err)
		}
		if !runner.IsSettled() {
			t.Fatal("runner not settled after Stop during pending backoff")
		}
		if got := dialCount.Load(); got != 1 {
			t.Fatalf("dialCount = %d, want 1", got)
		}
	})
}

// A2: Separate parent-context cancellation session closure (observed BEFORE
// Stop) from Stop()'s own active draining-session closure while replacement
// Dial is blocked despite cancellation.
func TestSessionRunner_ParentCancelAndStopDrainingClosureSeparated(t *testing.T) {
	t.Run("ParentCancelAloneClosesActiveAndDrainingBeforeStop", func(t *testing.T) {
		x := newWorld(t)
		now := x.clk.Now()
		cred, err := NewCredentialCoordinatorWithClock(
			WorkloadCredential{Token: []byte("tok-a2-pc-1"), Expiry: now.Add(time.Hour)},
			x.clk,
			func(_ context.Context, _ []byte) (WorkloadCredential, error) {
				return WorkloadCredential{Token: []byte("tok-a2-pc-2"), Expiry: now.Add(2 * time.Hour)}, nil
			},
		)
		if err != nil {
			t.Fatal(err)
		}
		mreg := newMemCaptureRegistry()
		sessCh := make(chan *syntheticSession, 4)

		runner, err := NewSessionRunner(SessionRunnerConfig{
			GenerationID:          1,
			Incarnation:           testInc,
			captureSourceOverride: mreg.sourceFor(1),
			Guest:                 newPinnedGuest(x, cred),
			Dial: func(_ context.Context, _ conduit.Config, _ *conduitv1.Hello, _ []byte) (conduit.LocalSession, *conduitv1.Welcome, error) {
				s := newSyntheticSession()
				sessCh <- s
				return s, &conduitv1.Welcome{SessionId: "a2-pc", ConnectionEpoch: 1}, nil
			},
			Credentials: cred,
			Clock:       x.clk,
			Backoff:     zeroJitterBackoff(),
		})
		if err != nil {
			t.Fatal(err)
		}

		parentCtx, cancelParent := context.WithCancel(context.Background())
		if err := runner.Start(parentCtx); err != nil {
			t.Fatal(err)
		}
		draining := relaytest.Wait(t, sessCh, "draining session")
		draining.triggerGoAway()
		active := relaytest.Wait(t, sessCh, "active session")

		// Cancel parentCtx ONLY; observe BOTH active and draining Done closed
		// BEFORE calling Stop().
		cancelParent()
		relaytest.Wait(t, draining.Done(), "draining session closed by parent cancel before Stop")
		relaytest.Wait(t, active.Done(), "active session closed by parent cancel before Stop")

		// Session closure alone does not establish IsSettled until Stop() starts join.
		if runner.IsSettled() {
			t.Fatal("runner reported IsSettled before Stop() was called")
		}

		stopCtx, cancelStop := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancelStop()
		if err := runner.Stop(stopCtx); err != nil {
			t.Fatalf("Stop after parent cancel: %v", err)
		}
		if !runner.IsSettled() {
			t.Fatal("runner not settled after Stop")
		}
	})

	t.Run("StopAloneWithBlockedReplacementDialClosesDrainingAndRetainsOwnership", func(t *testing.T) {
		x := newWorld(t)
		now := x.clk.Now()
		cred, err := NewCredentialCoordinatorWithClock(
			WorkloadCredential{Token: []byte("tok-a2-st-1"), Expiry: now.Add(time.Hour)},
			x.clk,
			func(_ context.Context, _ []byte) (WorkloadCredential, error) {
				return WorkloadCredential{Token: []byte("tok-a2-st-2"), Expiry: now.Add(2 * time.Hour)}, nil
			},
		)
		if err != nil {
			t.Fatal(err)
		}
		mreg := newMemCaptureRegistry()
		draining := newSyntheticSession()
		var dialCount atomic.Int32
		dial1Ch := make(chan struct{})
		inDial2 := make(chan struct{})
		releaseDial2 := make(chan struct{})

		runner, err := NewSessionRunner(SessionRunnerConfig{
			GenerationID:          1,
			Incarnation:           testInc,
			captureSourceOverride: mreg.sourceFor(1),
			Guest:                 newPinnedGuest(x, cred),
			Dial: func(_ context.Context, _ conduit.Config, _ *conduitv1.Hello, _ []byte) (conduit.LocalSession, *conduitv1.Welcome, error) {
				if dialCount.Add(1) == 1 {
					close(dial1Ch)
					return draining, &conduitv1.Welcome{SessionId: "a2-st", ConnectionEpoch: 1}, nil
				}
				close(inDial2)
				<-releaseDial2 // deliberately ignore ctx cancellation to hold runLoop
				return nil, nil, context.Canceled
			},
			Credentials: cred,
			Clock:       x.clk,
			Backoff:     zeroJitterBackoff(),
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := runner.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		relaytest.Wait(t, dial1Ch, "draining session dialed")
		draining.triggerGoAway()
		relaytest.Wait(t, inDial2, "replacement Dial blocked at barrier")

		// Bounded Stop times out because replacement Dial is still held, yet
		// Stop's own close loop must have ALREADY closed the draining session.
		expiredCtx, cancelExpired := context.WithCancel(context.Background())
		cancelExpired()
		if err := runner.Stop(expiredCtx); !errors.Is(err, ErrRunnerJoinTimeout) {
			t.Fatalf("Stop with blocked Dial = %v, want ErrRunnerJoinTimeout", err)
		}
		select {
		case <-draining.Done():
		default:
			t.Fatal("draining session was not closed by Stop before ErrRunnerJoinTimeout")
		}
		if !runner.IsUnsettled() || runner.IsSettled() {
			t.Fatal("runner must retain unsettled ownership after ErrRunnerJoinTimeout")
		}
		if err := cred.RotateAfterJoin(context.Background(), runner); !errors.Is(err, ErrRunnerUnsettled) {
			t.Fatalf("RotateAfterJoin while Dial blocked = %v, want ErrRunnerUnsettled", err)
		}

		// Unblock replacement Dial and verify clean join.
		close(releaseDial2)
		stopCtx, cancelStop := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancelStop()
		if err := runner.Stop(stopCtx); err != nil {
			t.Fatalf("Stop after unblocking Dial: %v", err)
		}
		if !runner.IsSettled() || runner.IsUnsettled() {
			t.Fatal("runner must be settled after blocked Dial exits")
		}
	})
}
