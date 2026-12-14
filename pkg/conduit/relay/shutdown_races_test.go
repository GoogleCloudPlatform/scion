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

package relay_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/conduit"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/registry"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/relay"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/relay/relaytest"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/transport"
)

type failWriteConn struct{ transport.Conn }

func (failWriteConn) Transport() string { return registry.TransportWS }
func (failWriteConn) WriteFrame([]byte) error {
	return errors.New("simulated write failure")
}

// TestSetAdmittingTrueRaceWithShutdown verifies that a SetAdmitting(true)
// racing with ShutdownWith cannot overwrite draining=true with draining=false
// after shutdown, and that Shutdown does not return nil while SetAdmitting is
// still writing to the store.
func TestSetAdmittingTrueRaceWithShutdown(t *testing.T) {
	w := relaytest.NewWorld(t)
	n := w.StartNode("relay-a", nil)
	n.Relay.SetAdmitting(false)
	if !relayRow(t, w, "relay-a").Draining {
		t.Fatal("relay row not marked draining after SetAdmitting(false)")
	}

	admitEntered := make(chan struct{})
	releaseAdmit := make(chan struct{})
	drainEntered := make(chan struct{})
	var drainingCalls atomic.Int32
	var drainOnce sync.Once
	var shutdownDone atomic.Bool
	var lateStoreWrite atomic.Bool

	w.SetFault(func(op string) error {
		if shutdownDone.Load() {
			lateStoreWrite.Store(true)
		}
		switch op {
		case registry.OpSetRelayDraining:
			if drainingCalls.Add(1) == 1 {
				close(admitEntered)
				<-releaseAdmit
				if shutdownDone.Load() {
					lateStoreWrite.Store(true)
				}
			}
		case registry.OpSetRelaySessionsDraining:
			drainOnce.Do(func() { close(drainEntered) })
		}
		return nil
	})

	admitDone := make(chan struct{})
	go func() {
		defer close(admitDone)
		n.Relay.SetAdmitting(true)
	}()

	relaytest.WaitClosed(t, admitEntered, "SetAdmitting(true) entered SetRelayDraining")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	shutdownErr := make(chan error, 1)
	go func() {
		err := n.Relay.Shutdown(ctx)
		shutdownDone.Store(true)
		shutdownErr <- err
	}()

	relaytest.WaitClosed(t, drainEntered, "Shutdown entered drain")

	// Shutdown must not return nil while SetAdmitting(true) is still in flight.
	var gotShutdownErr error
	var shutdownReturnedEarly bool
	select {
	case gotShutdownErr = <-shutdownErr:
		shutdownReturnedEarly = true
	case <-time.After(50 * time.Millisecond):
	}

	close(releaseAdmit)
	relaytest.WaitClosed(t, admitDone, "SetAdmitting(true) returned")
	if !shutdownReturnedEarly {
		gotShutdownErr = <-shutdownErr
	}
	w.SetFault(nil)

	if shutdownReturnedEarly {
		t.Errorf("Shutdown returned (%v) while SetAdmitting(true) was still in flight", gotShutdownErr)
	}
	if gotShutdownErr != nil {
		t.Fatalf("Shutdown: %v", gotShutdownErr)
	}
	if lateStoreWrite.Load() {
		t.Error("store write occurred after Shutdown returned nil")
	}
	if !relayRow(t, w, "relay-a").Draining {
		t.Error("stopped relay row has draining=false; SetAdmitting(true) re-marked it eligible")
	}
	eligible, err := w.Registry.EligibleRelays(ctx, "", w.Now())
	if err != nil {
		t.Fatalf("EligibleRelays: %v", err)
	}
	for _, ri := range eligible {
		if ri.InstanceID == "relay-a" {
			t.Errorf("stopped relay %s appears in EligibleRelays", ri.InstanceID)
		}
	}
}

// TestSetAdmittingRefusedAfterShutdown verifies that SetAdmitting is a no-op
// after Shutdown and performs no store writes.
func TestSetAdmittingRefusedAfterShutdown(t *testing.T) {
	w := relaytest.NewWorld(t)
	n := w.StartNode("relay-a", nil)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := n.Relay.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	var writes atomic.Int32
	w.SetFault(func(op string) error {
		if op == registry.OpSetRelayDraining {
			writes.Add(1)
		}
		return nil
	})
	n.Relay.SetAdmitting(true)
	n.Relay.SetAdmitting(false)
	w.SetFault(nil)

	if writes.Load() != 0 {
		t.Errorf("SetAdmitting after Shutdown made %d SetRelayDraining calls, want 0", writes.Load())
	}
	if !relayRow(t, w, "relay-a").Draining {
		t.Error("stopped relay row is not draining")
	}
}

// TestShutdownWaitsForHeartbeat verifies that Shutdown does not return nil
// while an in-flight heartbeat goroutine is still using the store.
func TestShutdownWaitsForHeartbeat(t *testing.T) {
	w := relaytest.NewWorld(t)
	n := w.StartNode("relay-a", nil)

	hbEntered := make(chan struct{})
	releaseHB := make(chan struct{})
	var hbOnce sync.Once
	var shutdownDone atomic.Bool
	var lateStoreWrite atomic.Bool

	w.SetFault(func(op string) error {
		if shutdownDone.Load() {
			lateStoreWrite.Store(true)
		}
		if op == registry.OpHeartbeatRelay {
			hbOnce.Do(func() {
				close(hbEntered)
				<-releaseHB
				if shutdownDone.Load() {
					lateStoreWrite.Store(true)
				}
			})
		}
		return nil
	})

	advDone := make(chan struct{})
	go func() {
		defer close(advDone)
		n.Clock.Advance(relay.DefaultHeartbeatInterval)
	}()
	relaytest.WaitClosed(t, hbEntered, "heartbeat entered HeartbeatRelay")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	shutdownErr := make(chan error, 1)
	go func() {
		err := n.Relay.Shutdown(ctx)
		shutdownDone.Store(true)
		shutdownErr <- err
	}()

	var gotErr error
	var early bool
	select {
	case gotErr = <-shutdownErr:
		early = true
	case <-time.After(50 * time.Millisecond):
	}

	close(releaseHB)
	relaytest.WaitClosed(t, advDone, "Advance finished")
	if !early {
		gotErr = <-shutdownErr
	}
	w.SetFault(nil)

	if early {
		t.Errorf("Shutdown returned (%v) while HeartbeatRelay was still in flight", gotErr)
	}
	if gotErr != nil {
		t.Fatalf("Shutdown: %v", gotErr)
	}
	if lateStoreWrite.Load() {
		t.Error("HeartbeatRelay outlived Shutdown(nil)")
	}
}

// TestShutdownWaitsForLifetimeGoAway verifies that Shutdown does not return nil
// while an in-flight lifetimeGoAway timer callback is still calling
// SetSessionDraining on the store.
func TestShutdownWaitsForLifetimeGoAway(t *testing.T) {
	w := relaytest.NewWorld(t)
	n := w.StartNode("relay-a", func(c *relay.Config) {
		c.LifetimeCap = 2 * relay.LifetimeGoAwayLead
	})
	w.SetPrincipal("a", relay.Principal{Kind: registry.PrincipalAgent, ID: agentID, ProjectID: "p1", Agent: relay.AgentIncarnationFacts{LaunchID: "L1"}})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	sess, wel, err := n.Dial(ctx, "a", relaytest.AgentHello(agentID, "L1", "", "pty"), echoConfig())
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	if _, _, ok := n.Relay.Local(ctx, wel.GetSessionId()); !ok {
		t.Fatal("session not registered on relay-a")
	}

	lgEntered := make(chan struct{})
	releaseLG := make(chan struct{})
	var lgOnce sync.Once
	var shutdownDone atomic.Bool
	var lateStoreWrite atomic.Bool

	w.SetFault(func(op string) error {
		if shutdownDone.Load() {
			lateStoreWrite.Store(true)
		}
		if op == registry.OpSetSessionDraining {
			lgOnce.Do(func() {
				close(lgEntered)
				<-releaseLG
				if shutdownDone.Load() {
					lateStoreWrite.Store(true)
				}
			})
		}
		return nil
	})

	// Fire the lifetime GoAway timer.
	advDone := make(chan struct{})
	go func() {
		defer close(advDone)
		n.Clock.Advance(relay.LifetimeGoAwayLead)
	}()
	relaytest.WaitClosed(t, lgEntered, "lifetimeGoAway entered SetSessionDraining")

	// Close the target session so Shutdown's session-close wait finishes
	// promptly and would return nil immediately if lifetimeGoAway were untracked.
	_ = sess.Close()

	shutdownErr := make(chan error, 1)
	go func() {
		err := n.Relay.Shutdown(ctx)
		shutdownDone.Store(true)
		shutdownErr <- err
	}()

	var gotErr error
	var early bool
	select {
	case gotErr = <-shutdownErr:
		early = true
	case <-time.After(50 * time.Millisecond):
	}

	close(releaseLG)
	relaytest.WaitClosed(t, advDone, "Advance finished")
	if !early {
		gotErr = <-shutdownErr
	}
	w.SetFault(nil)

	if early {
		t.Errorf("Shutdown returned (%v) while lifetimeGoAway SetSessionDraining was still in flight", gotErr)
	}
	if gotErr != nil {
		t.Fatalf("Shutdown: %v", gotErr)
	}
	if lateStoreWrite.Load() {
		t.Error("lifetimeGoAway SetSessionDraining outlived Shutdown(nil)")
	}
}

// TestShutdownWaitsForAbandonAdmission verifies that Shutdown does not return
// nil while an abandoned admission's DeleteSessionCAS is still in flight.
func TestShutdownWaitsForAbandonAdmission(t *testing.T) {
	w := relaytest.NewWorld(t)
	n := w.StartNode("relay-a", nil)

	delEntered := make(chan struct{})
	releaseDel := make(chan struct{})
	var delOnce sync.Once
	var shutdownDone atomic.Bool
	var lateStoreWrite atomic.Bool

	w.SetFault(func(op string) error {
		if shutdownDone.Load() {
			lateStoreWrite.Store(true)
		}
		if op == registry.OpDeleteSessionCAS {
			delOnce.Do(func() {
				close(delEntered)
				<-releaseDel
				if shutdownDone.Load() {
					lateStoreWrite.Store(true)
				}
			})
		}
		return nil
	})

	clientConn, serverConn := transport.Pipe(transport.MemoryOptions{Buffer: 4})
	defer func() { _ = clientConn.Close() }()

	// failWriteConn lets Accept read Hello and run Admit (inserting the row),
	// then fails writing Welcome so Accept calls abandonAdmission and returns.
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- n.Relay.Serve(context.Background(), failWriteConn{serverConn}, relay.Principal{
			Kind:      registry.PrincipalAgent,
			ID:        agentID,
			ProjectID: "p1",
			Agent:     relay.AgentIncarnationFacts{LaunchID: "L1"},
		})
	}()

	dialDone := make(chan error, 1)
	go func() {
		dialer := transport.DialerFunc(func(context.Context) (transport.Conn, error) {
			return clientConn, nil
		})
		_, _, err := conduit.Dial(context.Background(), dialer, echoConfig(), relaytest.AgentHello(agentID, "L1", "", "pty"))
		dialDone <- err
	}()

	select {
	case err := <-serveDone:
		if err == nil {
			t.Fatal("expected Serve error after Welcome write failure")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return after Welcome write failure")
	}

	relaytest.WaitClosed(t, delEntered, "AbandonAdmission entered DeleteSessionCAS")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	shutdownErr := make(chan error, 1)
	go func() {
		err := n.Relay.Shutdown(ctx)
		shutdownDone.Store(true)
		shutdownErr <- err
	}()

	var gotErr error
	var early bool
	select {
	case gotErr = <-shutdownErr:
		early = true
	case <-time.After(50 * time.Millisecond):
	}

	close(releaseDel)
	if !early {
		gotErr = <-shutdownErr
	}
	w.SetFault(nil)
	if err := <-dialDone; err == nil {
		t.Fatal("expected Dial error after Welcome write failure")
	}

	if early {
		t.Errorf("Shutdown returned (%v) while AbandonAdmission DeleteSessionCAS was still in flight", gotErr)
	}
	if gotErr != nil {
		t.Fatalf("Shutdown: %v", gotErr)
	}
	if lateStoreWrite.Load() {
		t.Error("AbandonAdmission DeleteSessionCAS outlived Shutdown(nil)")
	}
}

// TestShutdownWaitsForSetAdmittingFalseGoAway verifies that Shutdown does not
// return nil while SetAdmitting(false)'s trailing goAway SetSessionDraining is
// still in flight.
func TestShutdownWaitsForSetAdmittingFalseGoAway(t *testing.T) {
	w := relaytest.NewWorld(t)
	n := w.StartNode("relay-a", nil)
	w.SetPrincipal("a", relay.Principal{Kind: registry.PrincipalAgent, ID: agentID, ProjectID: "p1", Agent: relay.AgentIncarnationFacts{LaunchID: "L1"}})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	sess, wel, err := n.Dial(ctx, "a", relaytest.AgentHello(agentID, "L1", "", "pty"), echoConfig())
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	if _, _, ok := n.Relay.Local(ctx, wel.GetSessionId()); !ok {
		t.Fatal("session not registered on relay-a")
	}

	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	var shutdownDone atomic.Bool
	var lateStoreWrite atomic.Bool

	w.SetFault(func(op string) error {
		if shutdownDone.Load() {
			lateStoreWrite.Store(true)
		}
		if op == registry.OpSetSessionDraining {
			once.Do(func() {
				close(entered)
				<-release
				if shutdownDone.Load() {
					lateStoreWrite.Store(true)
				}
			})
		}
		return nil
	})

	admitDone := make(chan struct{})
	go func() {
		defer close(admitDone)
		n.Relay.SetAdmitting(false)
	}()

	relaytest.WaitClosed(t, entered, "SetAdmitting(false) entered SetSessionDraining")
	_ = sess.Close()

	shutdownErr := make(chan error, 1)
	go func() {
		err := n.Relay.Shutdown(ctx)
		shutdownDone.Store(true)
		shutdownErr <- err
	}()

	var gotErr error
	var early bool
	select {
	case gotErr = <-shutdownErr:
		early = true
	case <-time.After(50 * time.Millisecond):
	}

	close(release)
	relaytest.WaitClosed(t, admitDone, "SetAdmitting(false) returned")
	if !early {
		gotErr = <-shutdownErr
	}
	w.SetFault(nil)

	if early {
		t.Errorf("Shutdown returned (%v) while SetAdmitting(false) SetSessionDraining was still in flight", gotErr)
	}
	if gotErr != nil {
		t.Fatalf("Shutdown: %v", gotErr)
	}
	if lateStoreWrite.Load() {
		t.Error("SetAdmitting(false) SetSessionDraining outlived Shutdown(nil)")
	}
}

// TestShutdownWaitsForRelayGoAway verifies that Shutdown does not return nil
// while an in-flight Relay.GoAway call is still calling SetSessionDraining.
func TestShutdownWaitsForRelayGoAway(t *testing.T) {
	w := relaytest.NewWorld(t)
	n := w.StartNode("relay-a", nil)
	w.SetPrincipal("a", relay.Principal{Kind: registry.PrincipalAgent, ID: agentID, ProjectID: "p1", Agent: relay.AgentIncarnationFacts{LaunchID: "L1"}})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	sess, wel, err := n.Dial(ctx, "a", relaytest.AgentHello(agentID, "L1", "", "pty"), echoConfig())
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	if _, _, ok := n.Relay.Local(ctx, wel.GetSessionId()); !ok {
		t.Fatal("session not registered on relay-a")
	}

	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	var shutdownDone atomic.Bool
	var lateStoreWrite atomic.Bool

	w.SetFault(func(op string) error {
		if shutdownDone.Load() {
			lateStoreWrite.Store(true)
		}
		if op == registry.OpSetSessionDraining {
			once.Do(func() {
				close(entered)
				<-release
				if shutdownDone.Load() {
					lateStoreWrite.Store(true)
				}
			})
		}
		return nil
	})

	goAwayErr := make(chan error, 1)
	go func() {
		goAwayErr <- n.Relay.GoAway(ctx, wel.GetSessionId(), conduit.GoAwayOptions{Reason: "test"})
	}()

	relaytest.WaitClosed(t, entered, "Relay.GoAway entered SetSessionDraining")
	_ = sess.Close()

	shutdownErr := make(chan error, 1)
	go func() {
		err := n.Relay.Shutdown(ctx)
		shutdownDone.Store(true)
		shutdownErr <- err
	}()

	var gotErr error
	var early bool
	select {
	case gotErr = <-shutdownErr:
		early = true
	case <-time.After(50 * time.Millisecond):
	}

	close(release)
	if err := <-goAwayErr; err != nil {
		t.Fatalf("Relay.GoAway: %v", err)
	}
	if !early {
		gotErr = <-shutdownErr
	}
	w.SetFault(nil)

	if early {
		t.Errorf("Shutdown returned (%v) while Relay.GoAway SetSessionDraining was still in flight", gotErr)
	}
	if gotErr != nil {
		t.Fatalf("Shutdown: %v", gotErr)
	}
	if lateStoreWrite.Load() {
		t.Error("Relay.GoAway SetSessionDraining outlived Shutdown(nil)")
	}
}
