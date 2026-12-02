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

package hub

import (
	"context"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/eventbus"
)

// newShutdownTestServer builds a Server backed by a fresh in-memory store,
// mirroring the New()-only (never Start()ed) construction path exercised by
// callers such as a fast startup-abort, or combined-mode embeddings that
// mount the Hub API without running its own listener (see ptone/scion#2433).
func newShutdownTestServer(t *testing.T) *Server {
	t.Helper()

	st, err := newTestStore(t, ":memory:")
	if err != nil {
		t.Fatalf("failed to create test store: %v", err)
	}

	srv, err := newTestHubServer(t, DefaultServerConfig(), st)
	if err != nil {
		t.Fatalf("New() failed: %v", err)
	}
	return srv
}

// TestServer_Shutdown_WithoutStart_ClosesPreviewService proves that
// Shutdown() tears down background services even when the Server was never
// Start()ed (so s.httpServer is nil). Before the fix, Shutdown() returned
// nil immediately in this case without running any cleanup, leaking the
// PreviewService's cleanupNonces goroutine (ptone/scion#2433, gap 1 and
// gap 2).
func TestServer_Shutdown_WithoutStart_ClosesPreviewService(t *testing.T) {
	srv := newShutdownTestServer(t)

	if srv.previewService == nil {
		t.Fatal("expected New() to initialize previewService")
	}

	if err := srv.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown() returned error: %v", err)
	}

	// PreviewService.Close() closes stopCleanup exactly once; a receive on
	// it succeeds immediately once closed. If Shutdown() still no-ops for a
	// Server that never started an HTTP listener, this will still be open
	// and the receive will fall through to default.
	select {
	case <-srv.previewService.StopCleanupChan():
	default:
		t.Fatal("Shutdown() did not close previewService (cleanupNonces goroutine still running)")
	}
}

// TestServer_ShutdownTwice_NoPanic proves that calling Shutdown() twice on
// the same Server does not panic. Before the fix, a Server that had
// Start()ed (so the first Shutdown() call ran its full body, including
// PresenceManager.Stop(), which closes a channel with no guard against a
// second close) would panic on the second Shutdown() call, because nothing
// prevented the background-service teardown from running more than once.
func TestServer_ShutdownTwice_NoPanic(t *testing.T) {
	srv := newShutdownTestServer(t)
	srv.InitPresenceManager()

	// Simulate a Server that completed Start() far enough to have a non-nil
	// httpServer, without binding a real listener: Shutdown()'s nil check on
	// s.httpServer is what historically gated whether background-service
	// teardown ran at all.
	srv.mu.Lock()
	srv.httpServer = &http.Server{}
	srv.mu.Unlock()

	if err := srv.Shutdown(context.Background()); err != nil {
		t.Fatalf("first Shutdown() returned error: %v", err)
	}

	// Confirm the first Shutdown() actually drove teardown through
	// CleanupResources() (closing previewService among other things), rather
	// than just exercising the started-path's pre-existing no-panic
	// behavior. Before the fix, a started server's Shutdown() never closed
	// previewService.
	select {
	case <-srv.previewService.StopCleanupChan():
	default:
		t.Fatal("Shutdown() did not close previewService (cleanupNonces goroutine still running)")
	}

	if err := srv.Shutdown(context.Background()); err != nil {
		t.Fatalf("second Shutdown() returned error: %v", err)
	}
}

// TestServer_ShutdownThenCleanupResources_NoPanic proves that calling
// Shutdown() followed by CleanupResources() on the same Server does not
// panic. Before the fix, Shutdown() and CleanupResources() each ran their
// own independent background-service teardown (including
// PresenceManager.Stop(), unguarded against a second close), so calling
// both on a started Server panicked on the second teardown.
func TestServer_ShutdownThenCleanupResources_NoPanic(t *testing.T) {
	srv := newShutdownTestServer(t)
	srv.InitPresenceManager()

	srv.mu.Lock()
	srv.httpServer = &http.Server{}
	srv.mu.Unlock()

	if err := srv.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown() returned error: %v", err)
	}

	// Confirm Shutdown() drove teardown through CleanupResources() (closing
	// previewService among other things). Before the fix, a started
	// server's Shutdown() never closed previewService.
	select {
	case <-srv.previewService.StopCleanupChan():
	default:
		t.Fatal("Shutdown() did not close previewService (cleanupNonces goroutine still running)")
	}

	if err := srv.CleanupResources(context.Background()); err != nil {
		t.Fatalf("CleanupResources() returned error: %v", err)
	}
}

type noopTestCommandBus struct{}

func (*noopTestCommandBus) NotifyBrokerCmd(context.Context, pgExecutor, string) error { return nil }
func (*noopTestCommandBus) SignalBrokerCmd(context.Context, string) error             { return nil }
func (*noopTestCommandBus) Close()                                                    {}

// TestServer_BrokerClient_ConcurrentCreateAndImageCheck reproduces
// ptone/scion#3995: CreateAuthenticatedDispatcher writes s.brokerClient while
// harness image handlers (such as localImagePresent, called by
// RecheckAllImageStatuses during startup) read it concurrently.
func TestServer_BrokerClient_ConcurrentCreateAndImageCheck(t *testing.T) {
	srv := newShutdownTestServer(t)
	t.Cleanup(func() {
		_ = srv.CleanupResources(context.Background())
	})

	var done atomic.Bool
	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		defer done.Store(true)
		<-start
		_ = srv.CreateAuthenticatedDispatcher()
	}()

	go func() {
		defer wg.Done()
		<-start
		for !done.Load() {
			_ = srv.localImagePresent(context.Background(), "nonexistent:latest", "")
		}
	}()

	close(start)
	wg.Wait()
}

// TestServer_CleanupBackgroundResources_BlocksLateServiceSetters reproduces
// ptone/scion#3996: once CleanupBackgroundResources takes its snapshot, late
// calls to startup setters must not install or start new services that would
// never be stopped.
func TestServer_CleanupBackgroundResources_BlocksLateServiceSetters(t *testing.T) {
	srv := newShutdownTestServer(t)

	initialEvents := NewChannelEventPublisher()
	srv.SetEventPublisher(initialEvents)

	if err := srv.CleanupBackgroundResources(context.Background()); err != nil {
		t.Fatalf("CleanupBackgroundResources() returned error: %v", err)
	}

	// Ensure any accidentally started services are stopped on failure so the
	// test exits cleanly.
	t.Cleanup(func() {
		srv.mu.RLock()
		mbp := srv.messageBrokerProxy
		nd := srv.notificationDispatcher
		lhe := srv.lifecycleHookEvaluator
		pm := srv.presenceManager
		sched := srv.scheduler
		stopSampler := srv.stopPoolSampler
		srv.mu.RUnlock()
		if mbp != nil {
			mbp.Stop()
		}
		if nd != nil {
			nd.Stop()
		}
		if lhe != nil {
			lhe.Stop()
		}
		if pm != nil {
			pm.Stop()
		}
		if sched != nil {
			sched.Stop()
		}
		if stopSampler != nil {
			stopSampler()
		}
	})

	srv.StartMessageBroker(eventbus.NewInProcessEventBus(slog.Default()))
	srv.StartNotificationDispatcher()
	srv.StartLifecycleHookEvaluator()
	srv.InitPresenceManager()
	srv.StartBackgroundServices(context.Background())

	lateProxy := NewMessageBrokerProxy(
		eventbus.NewInProcessEventBus(slog.Default()),
		srv.store,
		initialEvents,
		srv.GetDispatcher,
		slog.Default(),
	)
	srv.SetMessageBrokerProxy(lateProxy)

	lateEvents := NewChannelEventPublisher()
	defer lateEvents.Close()
	srv.SetEventPublisher(lateEvents)

	srv.SetCommandBus(&noopTestCommandBus{})

	srv.mu.RLock()
	defer srv.mu.RUnlock()

	if srv.messageBrokerProxy != nil {
		t.Error("expected messageBrokerProxy to remain nil after cleanup started")
	}
	if srv.notificationDispatcher != nil {
		t.Error("expected notificationDispatcher to remain nil after cleanup started")
	}
	if srv.lifecycleHookEvaluator != nil {
		t.Error("expected lifecycleHookEvaluator to remain nil after cleanup started")
	}
	if srv.presenceManager != nil {
		t.Error("expected presenceManager to remain nil after cleanup started")
	}
	if srv.scheduler != nil {
		t.Error("expected scheduler to remain nil after cleanup started")
	}
	if srv.stopPoolSampler != nil {
		t.Error("expected stopPoolSampler to remain nil after cleanup started")
	}
	if srv.events != initialEvents {
		t.Error("expected events not to be replaced after cleanup started")
	}
	if srv.commandBus != nil {
		t.Error("expected commandBus to remain nil after cleanup started")
	}
}

// TestServer_CleanupBackgroundResources_ConcurrentWithLateSetters exercises
// concurrent shutdown cleanup against late startup setters under -race.
func TestServer_CleanupBackgroundResources_ConcurrentWithLateSetters(t *testing.T) {
	srv := newShutdownTestServer(t)
	srv.SetEventPublisher(NewChannelEventPublisher())

	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(4)

	go func() {
		defer wg.Done()
		<-start
		_ = srv.CleanupBackgroundResources(context.Background())
	}()
	go func() {
		defer wg.Done()
		<-start
		srv.StartMessageBroker(eventbus.NewInProcessEventBus(slog.Default()))
	}()
	go func() {
		defer wg.Done()
		<-start
		srv.StartNotificationDispatcher()
	}()
	go func() {
		defer wg.Done()
		<-start
		srv.InitPresenceManager()
	}()

	close(start)
	wg.Wait()
}
