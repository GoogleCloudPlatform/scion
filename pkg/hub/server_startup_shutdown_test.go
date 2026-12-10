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

package hub

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func newStartupShutdownTestServer(t *testing.T, shared bool, st store.Store) *Server {
	t.Helper()
	cfg := DefaultServerConfig()
	if shared {
		mountRoot := t.TempDir()
		if err := os.MkdirAll(filepath.Join(mountRoot, "share1"), 0o755); err != nil {
			t.Fatalf("MkdirAll share1 failed: %v", err)
		}
		cfg.ProjectStorageConfig = &config.V1ProjectStorageConfig{
			Backend: config.WorkspaceStorageBackendNFS,
			NFS: &config.V1NFSConfig{
				MountRoot: mountRoot,
				Shares: []config.V1NFSShare{
					{ID: "share1", Server: "10.0.0.1", Export: "/export"},
				},
			},
		}
	}
	srvCtx, srvCancel := context.WithCancel(context.Background())
	srv := &Server{
		config:    cfg,
		store:     st,
		ctx:       srvCtx,
		ctxCancel: srvCancel,
	}
	t.Cleanup(func() {
		_ = srv.Shutdown(context.Background())
	})
	return srv
}

// assertShutdownWaitsAndCancels starts Shutdown in the background after the
// startup goroutine has signalled entered, verifies that Shutdown cancels the
// goroutine's context and does not return until release is closed, and then
// verifies Shutdown finishes cleanly once release is closed.
func assertShutdownWaitsAndCancels(
	t *testing.T,
	srv *Server,
	entered <-chan struct{},
	ctxCancelled <-chan struct{},
	release chan struct{},
) {
	t.Helper()

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for startup goroutine to enter")
	}

	shutdownDone := make(chan error, 1)
	go func() {
		shutdownDone <- srv.Shutdown(context.Background())
	}()

	select {
	case <-ctxCancelled:
	case err := <-shutdownDone:
		close(release)
		t.Fatalf("Shutdown returned early (err=%v) without cancelling or joining the startup goroutine", err)
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("timed out waiting for Shutdown to cancel startup goroutine context")
	}

	select {
	case err := <-shutdownDone:
		close(release)
		t.Fatalf("Shutdown returned (err=%v) while startup goroutine was still blocked", err)
	case <-time.After(40 * time.Millisecond):
	}

	close(release)

	select {
	case err := <-shutdownDone:
		if err != nil {
			t.Fatalf("Shutdown returned error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Shutdown to return after releasing startup goroutine")
	}
}

func TestServer_Shutdown_JoinsStartupStorageGoroutines(t *testing.T) {
	t.Run("startLegacyProvisionPromotion", func(t *testing.T) {
		st := &hubstorefakes.HookStore{}
		srv := newStartupShutdownTestServer(t, true, st)

		entered := make(chan struct{})
		ctxCancelled := make(chan struct{})
		release := make(chan struct{})

		srv.legacyProvisionPromoteFn = func(ctx context.Context) legacyPromotionCounts {
			close(entered)
			select {
			case <-ctx.Done():
				close(ctxCancelled)
			case <-release:
			}
			<-release
			return legacyPromotionCounts{}
		}

		srv.startLegacyProvisionPromotion(context.Background())
		assertShutdownWaitsAndCancels(t, srv, entered, ctxCancelled, release)
	})

	t.Run("startProjectConfigIdentityEnsure", func(t *testing.T) {
		entered := make(chan struct{})
		ctxCancelled := make(chan struct{})
		release := make(chan struct{})

		st := &hubstorefakes.HookStore{
			OnListProjects: func(ctx context.Context, _ store.ProjectFilter, _ store.ListOptions) (*store.ListResult[store.Project], error) {
				close(entered)
				select {
				case <-ctx.Done():
					close(ctxCancelled)
				case <-release:
				}
				<-release
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				return &store.ListResult[store.Project]{}, nil
			},
		}
		srv := newStartupShutdownTestServer(t, true, st)

		srv.startProjectConfigIdentityEnsure(context.Background())
		assertShutdownWaitsAndCancels(t, srv, entered, ctxCancelled, release)
	})

	t.Run("startClonedProjectIdentityAlignment", func(t *testing.T) {
		entered := make(chan struct{})
		ctxCancelled := make(chan struct{})
		release := make(chan struct{})

		st := &hubstorefakes.HookStore{
			OnListProjects: func(ctx context.Context, _ store.ProjectFilter, _ store.ListOptions) (*store.ListResult[store.Project], error) {
				close(entered)
				select {
				case <-ctx.Done():
					close(ctxCancelled)
				case <-release:
				}
				<-release
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				return &store.ListResult[store.Project]{}, nil
			},
		}
		srv := newStartupShutdownTestServer(t, false, st)

		srv.startClonedProjectIdentityAlignment(context.Background())
		assertShutdownWaitsAndCancels(t, srv, entered, ctxCancelled, release)
	})

	t.Run("startStorageMigrationNoticePlan", func(t *testing.T) {
		entered := make(chan struct{})
		ctxCancelled := make(chan struct{})
		release := make(chan struct{})

		st := &hubstorefakes.HookStore{
			OnGetMaintenanceOperation: func(ctx context.Context, _ string) (*store.MaintenanceOperation, error) {
				close(entered)
				select {
				case <-ctx.Done():
					close(ctxCancelled)
				case <-release:
				}
				<-release
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				return &store.MaintenanceOperation{Status: store.MaintenanceStatusCompleted}, nil
			},
		}
		srv := newStartupShutdownTestServer(t, true, st)

		srv.startStorageMigrationNoticePlan(context.Background())
		assertShutdownWaitsAndCancels(t, srv, entered, ctxCancelled, release)
	})
}

func TestServer_Shutdown_CancelsAndJoinsComputeStorageMigrationPlan(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("planStorageMigration is unix-only")
	}

	t.Run("via startStorageMigrationNoticePlan", func(t *testing.T) {
		entered := make(chan struct{})
		ctxCancelled := make(chan struct{})
		release := make(chan struct{})

		st := &hubstorefakes.HookStore{
			OnGetMaintenanceOperation: func(context.Context, string) (*store.MaintenanceOperation, error) {
				return nil, store.ErrNotFound
			},
			OnListProjects: func(ctx context.Context, _ store.ProjectFilter, _ store.ListOptions) (*store.ListResult[store.Project], error) {
				close(entered)
				select {
				case <-ctx.Done():
					close(ctxCancelled)
				case <-release:
				}
				<-release
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				return &store.ListResult[store.Project]{}, nil
			},
		}
		srv := newStartupShutdownTestServer(t, true, st)

		srv.startStorageMigrationNoticePlan(context.Background())
		assertShutdownWaitsAndCancels(t, srv, entered, ctxCancelled, release)

		srv.storageMigrationNotice.mu.Lock()
		running := srv.storageMigrationNotice.running
		srv.storageMigrationNotice.mu.Unlock()
		if running {
			t.Fatal("expected storageMigrationNotice.running to be false after Shutdown")
		}
	})

	t.Run("via lazy storageMigrationPending", func(t *testing.T) {
		entered := make(chan struct{})
		ctxCancelled := make(chan struct{})
		release := make(chan struct{})
		var listCalls atomic.Int32

		st := &hubstorefakes.HookStore{
			OnListProjects: func(ctx context.Context, _ store.ProjectFilter, _ store.ListOptions) (*store.ListResult[store.Project], error) {
				if listCalls.Add(1) > 1 {
					return nil, context.Canceled
				}
				close(entered)
				select {
				case <-ctx.Done():
					close(ctxCancelled)
				case <-release:
				}
				<-release
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				return &store.ListResult[store.Project]{}, nil
			},
		}
		srv := newStartupShutdownTestServer(t, true, st)

		key, err := srv.storageMigrationLayoutKey()
		if err != nil {
			t.Fatalf("storageMigrationLayoutKey() failed: %v", err)
		}
		srv.storageMigrationPending(key, "proj-1")
		assertShutdownWaitsAndCancels(t, srv, entered, ctxCancelled, release)

		// Clear the retry backoff recorded by the cancelled plan so the
		// post-shutdown call reaches startupStorageWork.goTracked instead of
		// short-circuiting on c.failedAt.
		srv.storageMigrationNotice.invalidate()

		// After shutdown, storageMigrationPending must not admit a new plan or
		// leave running stuck true.
		srv.storageMigrationPending("other-key", "proj-1")
		srv.storageMigrationNotice.mu.Lock()
		running := srv.storageMigrationNotice.running
		srv.storageMigrationNotice.mu.Unlock()
		if running {
			t.Fatal("expected storageMigrationNotice.running to stay false after post-shutdown storageMigrationPending")
		}
		// Join any erroneously admitted goroutine before checking call count so
		// a missing post-stop admission guard cannot slip past a race.
		if err := srv.Shutdown(context.Background()); err != nil {
			t.Fatalf("second Shutdown returned error: %v", err)
		}
		if got := listCalls.Load(); got != 1 {
			t.Fatalf("expected no second OnListProjects call after Shutdown, got %d", got)
		}
	})
}

func TestServer_Shutdown_StartupGoroutines_EdgeCases_NoDeadlock(t *testing.T) {
	t.Run("Shutdown before StartBackgroundServices", func(t *testing.T) {
		st := &hubstorefakes.HookStore{}
		srv := newStartupShutdownTestServer(t, true, st)

		done := make(chan error, 1)
		go func() {
			done <- srv.Shutdown(context.Background())
		}()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("Shutdown returned error: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Shutdown deadlocked when StartBackgroundServices was never called")
		}
	})

	t.Run("Shutdown twice after startup goroutines already finished", func(t *testing.T) {
		promoted := make(chan struct{})
		st := &hubstorefakes.HookStore{
			OnListProjects: func(context.Context, store.ProjectFilter, store.ListOptions) (*store.ListResult[store.Project], error) {
				return &store.ListResult[store.Project]{}, nil
			},
			OnGetMaintenanceOperation: func(context.Context, string) (*store.MaintenanceOperation, error) {
				return &store.MaintenanceOperation{Status: store.MaintenanceStatusCompleted}, nil
			},
		}
		srv := newStartupShutdownTestServer(t, true, st)
		srv.legacyProvisionPromoteFn = func(context.Context) legacyPromotionCounts {
			close(promoted)
			return legacyPromotionCounts{}
		}

		srv.startClonedProjectIdentityAlignment(context.Background())
		srv.startProjectConfigIdentityEnsure(context.Background())
		srv.startLegacyProvisionPromotion(context.Background())
		srv.startStorageMigrationNoticePlan(context.Background())

		select {
		case <-promoted:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for legacy provision promotion to finish")
		}
		finished := make(chan struct{})
		go func() {
			srv.startupStorageWork.wg.Wait()
			close(finished)
		}()
		select {
		case <-finished:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for startup passes to finish")
		}

		for i := 1; i <= 2; i++ {
			done := make(chan error, 1)
			go func() {
				done <- srv.Shutdown(context.Background())
			}()
			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("Shutdown call %d returned error: %v", i, err)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("Shutdown call %d deadlocked", i)
			}
		}
	})
}
