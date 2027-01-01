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
	return func(ctx context.Context, cfg conduit.Config, hello *conduitv1.Hello) (conduit.LocalSession, *conduitv1.Welcome, error) {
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
		Hello:                 func() *conduitv1.Hello { return Hello(testAlloc, testInc) },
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
		Hello:                 func() *conduitv1.Hello { return Hello(testAlloc, testInc) },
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
		Hello:                 func() *conduitv1.Hello { return Hello(testAlloc, testInc) },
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
		Hello:                 func() *conduitv1.Hello { return Hello(testAlloc, testInc) },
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
					Hello:                 func() *conduitv1.Hello { return Hello(testAlloc, testInc) },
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
					Dial: func(ctx context.Context, cfg conduit.Config, hello *conduitv1.Hello) (conduit.LocalSession, *conduitv1.Welcome, error) {
						gen2Dials.Add(1)
						return dialRelayNode(x.node, "guest")(ctx, cfg, hello)
					},
					Hello:       func() *conduitv1.Hello { return Hello(testAlloc, testInc) },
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
			Hello:                 func() *conduitv1.Hello { return Hello(testAlloc, testInc) },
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
			Dial: func(ctx context.Context, cfg conduit.Config, hello *conduitv1.Hello) (conduit.LocalSession, *conduitv1.Welcome, error) {
				gen2Dials.Add(1)
				return dialRelayNode(x.node, "guest")(ctx, cfg, hello)
			},
			Hello:       func() *conduitv1.Hello { return Hello(testAlloc, testInc) },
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
					Hello:                 func() *conduitv1.Hello { return Hello(testAlloc, testInc) },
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
		Dial: func(ctx context.Context, cfg conduit.Config, hello *conduitv1.Hello) (conduit.LocalSession, *conduitv1.Welcome, error) {
			dialCount.Add(1)
			ls, w, derr := baseDial(ctx, cfg, hello)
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
		Hello:              func() *conduitv1.Hello { return Hello(testAlloc, testInc) },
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
			Dial: func(ctx context.Context, cfg conduit.Config, hello *conduitv1.Hello) (conduit.LocalSession, *conduitv1.Welcome, error) {
				ls, w, derr := baseDial(ctx, cfg, hello)
				if derr != nil {
					return nil, nil, derr
				}
				bs := newBlockingRefreshSession(ls)
				wrappedCh <- bs
				return bs, w, nil
			},
			Hello:             func() *conduitv1.Hello { return Hello(testAlloc, testInc) },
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
			Hello:                 func() *conduitv1.Hello { return Hello(testAlloc, testInc) },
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
		s, wel, derr := dialRelayNode(x.node, "guest")(context.Background(), conduit.Config{}, Hello(testAlloc, testInc))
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
			Hello:                 func() *conduitv1.Hello { return Hello(testAlloc, testInc) },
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
			Hello:                 func() *conduitv1.Hello { return Hello(testAlloc, testInc) },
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
			Hello:                 func() *conduitv1.Hello { return Hello(testAlloc, testInc) },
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
		Hello:                 func() *conduitv1.Hello { return Hello(testAlloc, testInc) },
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
		Hello:                 func() *conduitv1.Hello { return Hello(testAlloc, testInc) },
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
			Hello:                 func() *conduitv1.Hello { return Hello(testAlloc, testInc) },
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
		{"nil_hello", func(c *SessionRunnerConfig) { c.Hello = nil }},
		{"nil_dial", func(c *SessionRunnerConfig) { c.Dial = nil; c.TransportDialer = nil }},
		{"nil_source_and_registry", func(c *SessionRunnerConfig) { c.captureSourceOverride = nil; c.Registry = nil }},
		{"nil_token_and_creds", func(c *SessionRunnerConfig) { c.LiveToken = nil; c.Credentials = nil }},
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
			Hello:                 func() *conduitv1.Hello { return Hello(testAlloc, testInc) },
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
			Dial: func(ctx context.Context, cfg conduit.Config, hello *conduitv1.Hello) (conduit.LocalSession, *conduitv1.Welcome, error) {
				gen2Dials.Add(1)
				return dialRelayNode(x.node, "guest")(ctx, cfg, hello)
			},
			Hello:       func() *conduitv1.Hello { return Hello(testAlloc, testInc) },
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
			Hello:                 func() *conduitv1.Hello { return Hello(testAlloc, testInc) },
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
			Dial: func(ctx context.Context, cfg conduit.Config, hello *conduitv1.Hello) (conduit.LocalSession, *conduitv1.Welcome, error) {
				gen2Dials.Add(1)
				return dialRelayNode(x.node, "guest")(ctx, cfg, hello)
			},
			Hello:       func() *conduitv1.Hello { return Hello(testAlloc, testInc) },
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
		Hello:                 func() *conduitv1.Hello { return Hello(testAlloc, testInc) },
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
	foreign, err := NewSessionRunner(SessionRunnerConfig{
		GenerationID:          1,
		captureSourceOverride: mreg.sourceFor(1),
		Guest:                 newPinnedGuest(x, cred),
		Dial:                  dialRelayNode(x.node, "guest"),
		Hello:                 func() *conduitv1.Hello { return Hello(testAlloc, testInc) },
		LiveToken:             func() []byte { return []byte("foreign") },
		Clock:                 x.clk,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := foreign.Stop(stopCtx); err != nil {
		t.Fatal(err)
	}

	var rejectedDials atomic.Int32
	countingDial := func(ctx context.Context, cfg conduit.Config, hello *conduitv1.Hello) (conduit.LocalSession, *conduitv1.Welcome, error) {
		rejectedDials.Add(1)
		return dialRelayNode(x.node, "guest")(ctx, cfg, hello)
	}

	// 1. Omitted (nil) predecessor after first start -> ErrCredentialHandoffRequired.
	badNilPrev, err := NewSessionRunner(SessionRunnerConfig{
		GenerationID:          2,
		captureSourceOverride: mreg.sourceFor(2),
		Guest:                 newPinnedGuest(x, cred),
		Dial:                  countingDial,
		Hello:                 func() *conduitv1.Hello { return Hello(testAlloc, testInc) },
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
		Hello:                 func() *conduitv1.Hello { return Hello(testAlloc, testInc) },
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
		Hello:                 func() *conduitv1.Hello { return Hello(testAlloc, testInc) },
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
		Hello:                 func() *conduitv1.Hello { return Hello(testAlloc, testInc) },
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
		Hello:                 func() *conduitv1.Hello { return Hello(testAlloc, testInc) },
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
		Hello:                 func() *conduitv1.Hello { return Hello(testAlloc, testInc) },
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
		Hello:                 func() *conduitv1.Hello { return Hello(testAlloc, testInc) },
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
		Hello:                 func() *conduitv1.Hello { return Hello(testAlloc, testInc) },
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
			Dial: func(ctx context.Context, cfg conduit.Config, hello *conduitv1.Hello) (conduit.LocalSession, *conduitv1.Welcome, error) {
				dials.Add(1)
				return dialRelayNode(x.node, "guest")(ctx, cfg, hello)
			},
			Hello:       func() *conduitv1.Hello { return Hello(testAlloc, testInc) },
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
		Hello:                 func() *conduitv1.Hello { return Hello(testAlloc, testInc) },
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
		Hello:                 func() *conduitv1.Hello { return Hello(testAlloc, testInc) },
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
		Hello:                 func() *conduitv1.Hello { return Hello(testAlloc, testInc) },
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
