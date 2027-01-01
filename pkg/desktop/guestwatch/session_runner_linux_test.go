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

//go:build linux && !no_sqlite

package guestwatch

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/conduit"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/grant"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/relay/relaytest"
	conduitv1 "github.com/GoogleCloudPlatform/scion/proto/conduit/v1"
)

func TestCaptureRegistrySourceFor_RejectsZeroUnpublishedRetiredAndWrongGen(t *testing.T) {
	reg := NewCaptureRegistry()
	ctx := context.Background()

	// genID == 0 and unpublished genID both fail closed with ErrCaptureUnavailable.
	if _, _, err := reg.SourceFor(0).Acquire(ctx); !errors.Is(err, ErrCaptureUnavailable) {
		t.Fatalf("SourceFor(0).Acquire = %v, want ErrCaptureUnavailable", err)
	}
	if _, _, err := reg.SourceFor(1).Acquire(ctx); !errors.Is(err, ErrCaptureUnavailable) {
		t.Fatalf("SourceFor(1).Acquire before publish = %v, want ErrCaptureUnavailable", err)
	}

	root := protectedTestRoot(t)
	dir1 := makeGenDir(t, root, "gen1", 0o700)
	c1 := spawnCaptureChild(t, filepath.Join(dir1, "capture.sock"), 0o600, 0x11)
	if err := reg.Publish(1, CaptureEndpoint{
		SocketPath: c1.sock,
		PeerUID:    c1.uid,
		PeerPID:    c1.pid,
		ExitCh:     c1.exitCh,
	}); err != nil {
		t.Fatalf("Publish gen-1: %v", err)
	}

	// Wrong generation ID fails closed with 0 dials to gen-1.
	var dialGen atomic.Uint64
	reg.onBeforePeerCheck = func(genID uint64) { dialGen.Store(genID) }

	if _, _, err := reg.SourceFor(2).Acquire(ctx); !errors.Is(err, ErrCaptureUnavailable) {
		t.Fatalf("SourceFor(2).Acquire while gen-1 active = %v, want ErrCaptureUnavailable", err)
	}
	if dialGen.Load() != 0 {
		t.Fatalf("SourceFor(2) dialed generation %d, want 0", dialGen.Load())
	}

	// Matching SourceFor(1) succeeds.
	conn1, lease1, err := reg.SourceFor(1).Acquire(ctx)
	if err != nil {
		t.Fatalf("SourceFor(1).Acquire: %v", err)
	}
	if lease1.GenerationID() != 1 {
		t.Fatalf("lease1.GenerationID() = %d, want 1", lease1.GenerationID())
	}
	_ = conn1.Close()
	lease1.Release()

	// Retire gen-1 and publish gen-2.
	retireCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := reg.Retire(retireCtx, 1); err != nil {
		t.Fatalf("Retire gen-1: %v", err)
	}
	c1.kill()

	dir2 := makeGenDir(t, root, "gen2", 0o700)
	c2 := spawnCaptureChild(t, filepath.Join(dir2, "capture.sock"), 0o600, 0x22)
	if err := reg.Publish(2, CaptureEndpoint{
		SocketPath: c2.sock,
		PeerUID:    c2.uid,
		PeerPID:    c2.pid,
		ExitCh:     c2.exitCh,
	}); err != nil {
		t.Fatalf("Publish gen-2: %v", err)
	}
	defer func() {
		_ = reg.Retire(retireCtx, 2)
		c2.kill()
	}()

	// Pinned SourceFor(1) must fail closed with 0 dials to gen-2.
	dialGen.Store(0)
	if _, _, err := reg.SourceFor(1).Acquire(ctx); !errors.Is(err, ErrCaptureUnavailable) {
		t.Fatalf("SourceFor(1).Acquire after gen-2 publish = %v, want ErrCaptureUnavailable", err)
	}
	if dialGen.Load() != 0 {
		t.Fatalf("stale SourceFor(1) dialed generation %d, want 0", dialGen.Load())
	}

	// SourceFor(2) and unpinned Acquire both succeed on gen-2.
	conn2, lease2, err := reg.SourceFor(2).Acquire(ctx)
	if err != nil {
		t.Fatalf("SourceFor(2).Acquire: %v", err)
	}
	if lease2.GenerationID() != 2 {
		t.Fatalf("lease2.GenerationID() = %d, want 2", lease2.GenerationID())
	}
	_ = conn2.Close()
	lease2.Release()

	connUnpinned, leaseUnpinned, err := reg.Acquire(ctx)
	if err != nil {
		t.Fatalf("unpinned Acquire on gen-2: %v", err)
	}
	if leaseUnpinned.GenerationID() != 2 {
		t.Fatalf("unpinned lease gen = %d, want 2", leaseUnpinned.GenerationID())
	}
	_ = connUnpinned.Close()
	leaseUnpinned.Release()

	// Killing child c2 closes ExitCh; SourceFor(2) must fail closed immediately.
	c2.kill()
	dialGen.Store(0)
	if _, _, err := reg.SourceFor(2).Acquire(ctx); !errors.Is(err, ErrCaptureUnavailable) {
		t.Fatalf("SourceFor(2).Acquire after child exit = %v, want ErrCaptureUnavailable", err)
	}
	if dialGen.Load() != 0 {
		t.Fatalf("SourceFor(2) dialed after child exit: gen %d", dialGen.Load())
	}
}

// Control 2 (Linux real CaptureRegistry): Pause HandleStreamOpen between
// VerifyStreamOpen and Acquire across real CaptureRegistry gen-1 -> gen-2
// rotation; SourceFor(1) denies atomically under r.mu with 0 dials to gen-2,
// and a fresh Guest bound to SourceFor(2) delivers real gen-2 RFB frames.
func TestOption1_Control2_LinuxCaptureRegistry_PausedVerifiedOpenZeroSuccessorDials(t *testing.T) {
	x := newWorld(t)
	now := x.clk.Now()
	reg := NewCaptureRegistry()

	root := protectedTestRoot(t)
	dir1 := makeGenDir(t, root, "gen1", 0o700)
	c1 := spawnCaptureChild(t, filepath.Join(dir1, "capture.sock"), 0o600, 0x11)
	if err := reg.Publish(1, CaptureEndpoint{
		SocketPath: c1.sock,
		PeerUID:    c1.uid,
		PeerPID:    c1.pid,
		ExitCh:     c1.exitCh,
	}); err != nil {
		t.Fatalf("Publish gen-1: %v", err)
	}

	var gen2Dials atomic.Int32
	reg.onBeforePeerCheck = func(genID uint64) {
		if genID == 2 {
			gen2Dials.Add(1)
		}
	}

	pausedCh := make(chan struct{})
	resumeCh := make(chan struct{})
	var pauseOnce sync.Once

	g1 := &Guest{
		AllocationID:  testAlloc,
		ProjectID:     testProject,
		Keys:          x.keys,
		Replay:        x.replay,
		Issuer:        testIssuer,
		Clock:         x.clk,
		CaptureSource: reg.SourceFor(1),
		CredentialExpiry: func() time.Time {
			pauseOnce.Do(func() {
				close(pausedCh)
				<-resumeCh
			})
			return now.Add(10 * time.Minute)
		},
	}

	wel1, _ := x.connect(g1)
	c1Claims := x.claims(wel1, time.Minute)
	c1Claims.JTI, _ = grant.NewJTI()
	grant1 := x.mint(c1Claims)

	openErrCh := make(chan error, 1)
	go func() {
		_, _, err := x.open(wel1.GetSessionId(), conduitv1.StreamKind_STREAM_KIND_DESKTOP_WATCH, grant.DesktopWatchParams(), grant1)
		openErrCh <- err
	}()

	relaytest.Wait(t, pausedCh, "paused between VerifyStreamOpen and Acquire")

	// Rotate gen-1 -> gen-2 in the real CaptureRegistry while open is paused.
	retireCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := reg.Retire(retireCtx, 1); err != nil {
		t.Fatalf("Retire gen-1: %v", err)
	}
	c1.kill()

	dir2 := makeGenDir(t, root, "gen2", 0o700)
	c2 := spawnCaptureChild(t, filepath.Join(dir2, "capture.sock"), 0o600, 0x33)
	if err := reg.Publish(2, CaptureEndpoint{
		SocketPath: c2.sock,
		PeerUID:    c2.uid,
		PeerPID:    c2.pid,
		ExitCh:     c2.exitCh,
	}); err != nil {
		t.Fatalf("Publish gen-2: %v", err)
	}
	defer func() {
		_ = reg.Retire(retireCtx, 2)
		c2.kill()
	}()

	close(resumeCh)
	err := relaytest.Wait(t, openErrCh, "paused open result")
	if err == nil {
		t.Fatal("paused gen-1 open succeeded after real CaptureRegistry rotation")
	}
	if code, reason := closeCode(err); code != conduit.CloseForbidden || reason != ReasonCaptureUnavail {
		t.Fatalf("close = %d %q, want 4403 %s", code, reason, ReasonCaptureUnavail)
	}
	if dials := gen2Dials.Load(); dials != 0 {
		t.Fatalf("gen-2 dialed %d times from paused gen-1 open, want 0", dials)
	}

	// Verify fresh Guest bound to reg.SourceFor(2) delivers gen-2 frames cleanly.
	g2 := &Guest{
		AllocationID:     testAlloc,
		ProjectID:        testProject,
		Keys:             x.keys,
		Replay:           x.replay,
		Issuer:           testIssuer,
		Clock:            x.clk,
		CaptureSource:    reg.SourceFor(2),
		CredentialExpiry: func() time.Time { return now.Add(10 * time.Minute) },
	}
	wel2, _ := x.connect(g2)
	v2, _, _ := x.openRunning(wel2, time.Minute)
	v2.write(fbUpdateRequest(true))
	if m := v2.frame(); m != 0x33 {
		t.Fatalf("gen-2 frame marker = %x, want 0x33", m)
	}
	if gen2Dials.Load() != 1 {
		t.Fatalf("gen2Dials = %d, want 1", gen2Dials.Load())
	}
}

// Constructor pinning: NewSessionRunner requires Registry and always pins
// Guest.CaptureSource to Registry.SourceFor(GenerationID), overriding any
// pre-existing mutable or wrong-generation CaptureSource on Guest so zero
// dials can reach a successor generation.
func TestSessionRunner_ConstructorPinningRejectsWrongGenAndMutableSources(t *testing.T) {
	x := newWorld(t)
	now := x.clk.Now()
	reg := NewCaptureRegistry()

	root := protectedTestRoot(t)
	dir1 := makeGenDir(t, root, "gen1", 0o700)
	c1 := spawnCaptureChild(t, filepath.Join(dir1, "capture.sock"), 0o600, 0x11)
	if err := reg.Publish(1, CaptureEndpoint{
		SocketPath: c1.sock,
		PeerUID:    c1.uid,
		PeerPID:    c1.pid,
		ExitCh:     c1.exitCh,
	}); err != nil {
		t.Fatalf("Publish gen-1: %v", err)
	}

	var gen2Dials atomic.Int32
	reg.onBeforePeerCheck = func(genID uint64) {
		if genID == 2 {
			gen2Dials.Add(1)
		}
	}

	cred1, err := NewCredentialCoordinatorWithClock(
		WorkloadCredential{Token: []byte("tok-gen-1"), Expiry: now.Add(10 * time.Minute)},
		x.clk,
		func(_ context.Context, _ []byte) (WorkloadCredential, error) {
			return WorkloadCredential{Token: []byte("tok-gen-1b"), Expiry: now.Add(20 * time.Minute)}, nil
		},
	)
	if err != nil {
		t.Fatalf("NewCredentialCoordinator(1): %v", err)
	}

	// Pre-populate Guest.CaptureSource with the mutable unpinned registry (reg)
	// to prove NewSessionRunner unconditionally replaces it with reg.SourceFor(1).
	g1 := &Guest{
		AllocationID:     testAlloc,
		ProjectID:        testProject,
		Keys:             x.keys,
		Replay:           x.replay,
		Issuer:           testIssuer,
		Clock:            x.clk,
		CaptureSource:    reg,
		CredentialExpiry: func() time.Time { return now.Add(10 * time.Minute) },
	}

	wel1Ch := make(chan *conduitv1.Welcome, 2)
	runner1, err := NewSessionRunner(SessionRunnerConfig{
		GenerationID: 1,
		Incarnation:  testInc,
		Registry:     reg,
		Guest:        g1,
		Dial:         dialRelayNode(x.node, "guest"),
		Credentials:  cred1,
		Clock:        x.clk,
		Backoff:      zeroJitterBackoff(),
		OnSession: func(_ context.Context, _ conduit.LocalSession, w *conduitv1.Welcome) {
			wel1Ch <- w
		},
	})
	if err != nil {
		t.Fatalf("NewSessionRunner: %v", err)
	}
	if err := runner1.Start(context.Background()); err != nil {
		t.Fatalf("runner1.Start: %v", err)
	}
	stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	defer func() { _ = runner1.Stop(stopCtx) }()
	wel1 := relaytest.Wait(t, wel1Ch, "gen-1 welcome")

	// Rotate CaptureRegistry to gen-2 while runner1's session is still open.
	if err := reg.Retire(stopCtx, 1); err != nil {
		t.Fatalf("Retire gen-1: %v", err)
	}
	c1.kill()

	dir2 := makeGenDir(t, root, "gen2", 0o700)
	c2 := spawnCaptureChild(t, filepath.Join(dir2, "capture.sock"), 0o600, 0x22)
	if err := reg.Publish(2, CaptureEndpoint{
		SocketPath: c2.sock,
		PeerUID:    c2.uid,
		PeerPID:    c2.pid,
		ExitCh:     c2.exitCh,
	}); err != nil {
		t.Fatalf("Publish gen-2: %v", err)
	}
	defer func() {
		_ = reg.Retire(stopCtx, 2)
		c2.kill()
	}()

	// Opening a Watch stream on runner1 must fail closed with 0 dials to gen-2,
	// proving Guest.CaptureSource was pinned to reg.SourceFor(1) (not mutable reg).
	c1Claims := x.claims(wel1, time.Minute)
	c1Claims.JTI, _ = grant.NewJTI()
	_, _, openErr := x.open(wel1.GetSessionId(), conduitv1.StreamKind_STREAM_KIND_DESKTOP_WATCH, grant.DesktopWatchParams(), x.mint(c1Claims))
	if openErr == nil {
		t.Fatal("gen-1 runner opened stream against successor gen-2")
	}
	if code, reason := closeCode(openErr); code != conduit.CloseForbidden || reason != ReasonCaptureUnavail {
		t.Fatalf("close = %d %q, want 4403 %s", code, reason, ReasonCaptureUnavail)
	}
	if dials := gen2Dials.Load(); dials != 0 {
		t.Fatalf("gen-2 dialed %d times from gen-1 runner, want 0", dials)
	}

	// Reusing the already-bound g1 for a successor runner must fail closed with
	// ErrGuestAlreadyBound and 0 dials to gen-2.
	cred3, err := NewCredentialCoordinatorWithClock(
		WorkloadCredential{Token: []byte("tok-gen-3"), Expiry: now.Add(10 * time.Minute)},
		x.clk,
		func(_ context.Context, _ []byte) (WorkloadCredential, error) {
			return WorkloadCredential{Token: []byte("tok-gen-3b"), Expiry: now.Add(20 * time.Minute)}, nil
		},
	)
	if err != nil {
		t.Fatalf("NewCredentialCoordinator(3): %v", err)
	}
	if _, err := NewSessionRunner(SessionRunnerConfig{
		GenerationID: 2,
		Incarnation:  testInc,
		Registry:     reg,
		Guest:        g1,
		Dial:         dialRelayNode(x.node, "guest"),
		Credentials:  cred3,
		Clock:        x.clk,
	}); !errors.Is(err, ErrGuestAlreadyBound) {
		t.Fatalf("reusing bound g1 = %v, want ErrGuestAlreadyBound", err)
	}
	if dials := gen2Dials.Load(); dials != 0 {
		t.Fatalf("gen-2 dialed %d times after rejected g1 reuse, want 0", dials)
	}

	// Wrong-generation runner (gen-3 while gen-2 is active) also fails closed
	// with 0 dials to gen-2.
	g3 := &Guest{
		AllocationID:     testAlloc,
		ProjectID:        testProject,
		Keys:             x.keys,
		Replay:           x.replay,
		Issuer:           testIssuer,
		Clock:            x.clk,
		CaptureSource:    reg.SourceFor(2), // pre-populated wrong source must be overwritten
		CredentialExpiry: func() time.Time { return now.Add(10 * time.Minute) },
	}
	wel3Ch := make(chan *conduitv1.Welcome, 2)
	runner3, err := NewSessionRunner(SessionRunnerConfig{
		GenerationID: 3,
		Incarnation:  testInc,
		Registry:     reg,
		Guest:        g3,
		Dial:         dialRelayNode(x.node, "guest"),
		Credentials:  cred3,
		Clock:        x.clk,
		Backoff:      zeroJitterBackoff(),
		OnSession: func(_ context.Context, _ conduit.LocalSession, w *conduitv1.Welcome) {
			wel3Ch <- w
		},
	})
	if err != nil {
		t.Fatalf("NewSessionRunner(gen 3): %v", err)
	}
	if err := runner3.Start(context.Background()); err != nil {
		t.Fatalf("runner3.Start: %v", err)
	}
	defer func() { _ = runner3.Stop(stopCtx) }()
	wel3 := relaytest.Wait(t, wel3Ch, "gen-3 welcome")

	c3Claims := x.claims(wel3, time.Minute)
	c3Claims.JTI, _ = grant.NewJTI()
	_, _, openErr3 := x.open(wel3.GetSessionId(), conduitv1.StreamKind_STREAM_KIND_DESKTOP_WATCH, grant.DesktopWatchParams(), x.mint(c3Claims))
	if openErr3 == nil {
		t.Fatal("gen-3 runner opened stream against active gen-2")
	}
	if code, reason := closeCode(openErr3); code != conduit.CloseForbidden || reason != ReasonCaptureUnavail {
		t.Fatalf("gen-3 close = %d %q, want 4403 %s", code, reason, ReasonCaptureUnavail)
	}
	if dials := gen2Dials.Load(); dials != 0 {
		t.Fatalf("gen-2 dialed %d times from gen-3 runner, want 0", dials)
	}
}
