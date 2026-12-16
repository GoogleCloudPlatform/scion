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

//go:build unix

package workspacemigrate

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func setupFixture(t *testing.T, localBackend bool) (*memMigrationStore, *store.Project, Paths) {
	t.Helper()
	ms := newMemStore()
	root := t.TempDir()
	proj := &store.Project{
		ID:   uuid.New().String(),
		Name: "Reconcile Test Project",
		Slug: "reconcile-test",
		Labels: map[string]string{
			store.LabelProjectOrigin: store.ProjectOriginHub,
		},
	}
	ms.projects[proj.ID] = proj

	var paths Paths
	if localBackend {
		paths = Paths{
			Source:           filepath.Join(root, "projects", proj.Slug),
			Dest:             filepath.Join(root, "project-configs", proj.Slug+"__1234", "shared-dirs", DefaultPreserveAs),
			SharedDirsParent: filepath.Join(root, "project-configs", proj.Slug+"__1234", "shared-dirs"),
			LocalBackend:     true,
		}
		if err := os.MkdirAll(filepath.Join(paths.Source, ".scion"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(paths.Source, ".scion", "settings.yaml"), []byte("version: 1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	} else {
		paths = Paths{
			Source:           filepath.Join(root, "projects", proj.ID, "workspace"),
			Dest:             filepath.Join(root, "projects", proj.ID, "shared-dirs", DefaultPreserveAs),
			SharedDirsParent: filepath.Join(root, "projects", proj.ID, "shared-dirs"),
			LocalBackend:     false,
		}
		if err := os.MkdirAll(paths.Source, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(paths.Source, "hello.txt"), []byte("hello world"), 0o644); err != nil {
		t.Fatal(err)
	}
	return ms, proj, paths
}

func newTestService(ms *memMigrationStore, paths Paths, mover Mover) *Service {
	return NewService(Deps{
		Projects:   ms,
		Agents:     ms,
		Migrations: ms,
		ResolvePaths: func(_ context.Context, _ *store.Project, _ string) (Paths, error) {
			return paths, nil
		},
		Mover:         mover,
		SyncExecution: true,
	})
}

func TestInspectMoveState_SharedAndLocalBackends(t *testing.T) {
	ctx := context.Background()
	mover := OSMover{}

	t.Run("shared backend", func(t *testing.T) {
		root := t.TempDir()
		paths := Paths{
			Source:           filepath.Join(root, "workspace"),
			Dest:             filepath.Join(root, "shared-dirs", "orig-workspace"),
			SharedDirsParent: filepath.Join(root, "shared-dirs"),
			LocalBackend:     false,
		}

		// Both absent -> ambiguous.
		st, err := mover.InspectMoveState(ctx, paths)
		if err != nil || st != MoveStateAmbiguous {
			t.Fatalf("both absent: got (%q, %v), want (%q, nil)", st, err, MoveStateAmbiguous)
		}

		// Source present, dest absent -> not_started.
		if err := os.MkdirAll(paths.Source, 0o755); err != nil {
			t.Fatal(err)
		}
		st, err = mover.InspectMoveState(ctx, paths)
		if err != nil || st != MoveStateNotStarted {
			t.Fatalf("src only: got (%q, %v), want (%q, nil)", st, err, MoveStateNotStarted)
		}

		// Both present -> ambiguous on shared backend.
		if err := os.MkdirAll(paths.Dest, 0o755); err != nil {
			t.Fatal(err)
		}
		st, err = mover.InspectMoveState(ctx, paths)
		if err != nil || st != MoveStateAmbiguous {
			t.Fatalf("both present: got (%q, %v), want (%q, nil)", st, err, MoveStateAmbiguous)
		}

		// Source absent, dest present -> completed.
		if err := os.RemoveAll(paths.Source); err != nil {
			t.Fatal(err)
		}
		st, err = mover.InspectMoveState(ctx, paths)
		if err != nil || st != MoveStateCompleted {
			t.Fatalf("dest only: got (%q, %v), want (%q, nil)", st, err, MoveStateCompleted)
		}
	})

	t.Run("local backend", func(t *testing.T) {
		root := t.TempDir()
		paths := Paths{
			Source:           filepath.Join(root, "projects", "my-proj"),
			Dest:             filepath.Join(root, "project-configs", "my-proj__1234", "shared-dirs", "orig-workspace"),
			SharedDirsParent: filepath.Join(root, "project-configs", "my-proj__1234", "shared-dirs"),
			LocalBackend:     true,
		}

		// Source with user file + .scion, dest absent -> not_started.
		if err := os.MkdirAll(filepath.Join(paths.Source, ".scion"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(paths.Source, "hello.txt"), []byte("hi"), 0o644); err != nil {
			t.Fatal(err)
		}
		st, err := mover.InspectMoveState(ctx, paths)
		if err != nil || st != MoveStateNotStarted {
			t.Fatalf("local not started: got (%q, %v), want (%q, nil)", st, err, MoveStateNotStarted)
		}

		// After full Move (Source recreated with only .scion, Dest holds user files) -> completed.
		moved, err := mover.Move(ctx, paths)
		if err != nil || !moved {
			t.Fatalf("local Move: moved=%v err=%v", moved, err)
		}
		st, err = mover.InspectMoveState(ctx, paths)
		if err != nil || st != MoveStateCompleted {
			t.Fatalf("local after full Move: got (%q, %v), want (%q, nil)", st, err, MoveStateCompleted)
		}

		// Crash during local finalization with finalize marker + orphaned copy temp -> completed.
		if err := os.WriteFile(filepath.Join(paths.Source, localFinalizeMarker), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(paths.Source, ".scion"+copyTempSuffix), []byte("partial"), 0o644); err != nil {
			t.Fatal(err)
		}
		st, err = mover.InspectMoveState(ctx, paths)
		if err != nil || st != MoveStateCompleted {
			t.Fatalf("local with finalize marker + copy temp: got (%q, %v), want (%q, nil)", st, err, MoveStateCompleted)
		}
		if err := os.Remove(filepath.Join(paths.Source, localFinalizeMarker)); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(paths.Source, ".scion"+copyTempSuffix)); err != nil {
			t.Fatal(err)
		}

		// Crash right after MkdirAll(Source) before .scion rename (empty Source + Dest) -> completed.
		if err := os.RemoveAll(filepath.Join(paths.Source, ".scion")); err != nil {
			t.Fatal(err)
		}
		st, err = mover.InspectMoveState(ctx, paths)
		if err != nil || st != MoveStateCompleted {
			t.Fatalf("local empty source + dest: got (%q, %v), want (%q, nil)", st, err, MoveStateCompleted)
		}

		// Crash right after os.Rename (Source absent, Dest present) -> completed.
		if err := os.Remove(paths.Source); err != nil {
			t.Fatal(err)
		}
		st, err = mover.InspectMoveState(ctx, paths)
		if err != nil || st != MoveStateCompleted {
			t.Fatalf("local source absent + dest: got (%q, %v), want (%q, nil)", st, err, MoveStateCompleted)
		}

		// Extra user file inside Source while Dest exists -> ambiguous.
		if err := os.MkdirAll(paths.Source, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(paths.Source, "extra.txt"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		st, err = mover.InspectMoveState(ctx, paths)
		if err != nil || st != MoveStateAmbiguous {
			t.Fatalf("local source with extra file + dest: got (%q, %v), want (%q, nil)", st, err, MoveStateAmbiguous)
		}
	})
}

func TestReconcile_CrashAtEachStep_SharedAndLocal(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)
	expiredAt := now.Add(-time.Minute)

	seedExpired := func(t *testing.T, ms *memMigrationStore, proj *store.Project, st string) *store.ProjectWorkspaceMigration {
		t.Helper()
		mig := &store.ProjectWorkspaceMigration{
			ID:             uuid.New().String(),
			ProjectID:      proj.ID,
			FromMode:       string(store.SharingModeSharedPlain),
			ToMode:         string(store.SharingModeClonePerAgent),
			GitRemote:      "https://github.com/org/repo",
			DefaultBranch:  "main",
			PreserveAs:     DefaultPreserveAs,
			State:          st,
			Step:           st,
			LeaseOwner:     "crashed-hub",
			LeaseExpiresAt: &expiredAt,
		}
		if err := ms.CreateProjectWorkspaceMigration(ctx, mig); err != nil {
			t.Fatalf("seed migration (%s): %v", st, err)
		}
		return mig
	}

	t.Run("crash in claimed rolls back to failed with no side effects", func(t *testing.T) {
		ms, proj, paths := setupFixture(t, false)
		mig := seedExpired(t, ms, proj, store.WorkspaceMigrationStateClaimed)
		svc := newTestService(ms, paths, nil)

		n, err := svc.Reconcile(ctx)
		if err != nil || n != 1 {
			t.Fatalf("Reconcile = (%d, %v), want (1, nil)", n, err)
		}
		got, _ := ms.GetProjectWorkspaceMigration(ctx, mig.ID)
		if got.State != store.WorkspaceMigrationStateFailed || got.LeaseOwner != "" || got.LeaseExpiresAt != nil {
			t.Fatalf("unexpected row after claimed crash: %+v", got)
		}
		if _, err := os.Stat(filepath.Join(paths.Source, "hello.txt")); err != nil {
			t.Fatalf("source should be untouched: %v", err)
		}
	})

	t.Run("crash in moving before rename rolls back to failed", func(t *testing.T) {
		ms, proj, paths := setupFixture(t, false)
		mig := seedExpired(t, ms, proj, store.WorkspaceMigrationStateMoving)
		svc := newTestService(ms, paths, nil)

		n, err := svc.Reconcile(ctx)
		if err != nil || n != 1 {
			t.Fatalf("Reconcile = (%d, %v), want (1, nil)", n, err)
		}
		got, _ := ms.GetProjectWorkspaceMigration(ctx, mig.ID)
		if got.State != store.WorkspaceMigrationStateFailed {
			t.Fatalf("state = %q, want failed", got.State)
		}
		if _, err := os.Stat(filepath.Join(paths.Source, "hello.txt")); err != nil {
			t.Fatalf("source should remain intact: %v", err)
		}
	})

	t.Run("crash in moving after rename on shared backend rolls forward to completed", func(t *testing.T) {
		ms, proj, paths := setupFixture(t, false)
		if err := os.MkdirAll(paths.SharedDirsParent, 0o755); err != nil {
			t.Fatal(err)
		}
		// Simulate crash right after os.Rename (before leaf contract or committing).
		if err := os.Rename(paths.Source, paths.Dest); err != nil {
			t.Fatal(err)
		}
		mig := seedExpired(t, ms, proj, store.WorkspaceMigrationStateMoving)
		published := false
		svc := newTestService(ms, paths, nil)
		svc.deps.PublishProjectUpdated = func(_ context.Context, _ *store.Project) { published = true }

		n, err := svc.Reconcile(ctx)
		if err != nil || n != 1 {
			t.Fatalf("Reconcile = (%d, %v), want (1, nil)", n, err)
		}
		got, _ := ms.GetProjectWorkspaceMigration(ctx, mig.ID)
		if got.State != store.WorkspaceMigrationStateCompleted || got.LeaseOwner != "" || got.LeaseExpiresAt != nil {
			t.Fatalf("unexpected row after moving roll-forward: %+v", got)
		}
		if !published {
			t.Fatal("expected PublishProjectUpdated to be called on roll-forward")
		}
		updatedProj, _ := ms.GetProject(ctx, proj.ID)
		if updatedProj.SharingMode() != store.SharingModeClonePerAgent {
			t.Fatalf("project mode = %q, want clone-per-agent", updatedProj.SharingMode())
		}
		// Verify finalizeMovedDest applied the top-level 02775 setgid leaf contract.
		info, statErr := os.Stat(paths.Dest)
		if statErr != nil {
			t.Fatalf("stat Dest: %v", statErr)
		}
		wantMode := os.ModeSetgid | 0o775
		if gotMode := info.Mode() & (os.ModeSetgid | 0o777); gotMode != wantMode {
			t.Fatalf("Dest mode after shared roll-forward = %#o, want %#o", gotMode, wantMode)
		}
	})

	t.Run("crash in moving after rename on local backend restores dot-scion and rolls forward", func(t *testing.T) {
		ms, proj, paths := setupFixture(t, true)
		if err := os.MkdirAll(paths.SharedDirsParent, 0o755); err != nil {
			t.Fatal(err)
		}
		// Crash right after os.Rename, BEFORE .scion was moved back to Source.
		if err := os.Rename(paths.Source, paths.Dest); err != nil {
			t.Fatal(err)
		}
		mig := seedExpired(t, ms, proj, store.WorkspaceMigrationStateMoving)
		svc := newTestService(ms, paths, nil)

		n, err := svc.Reconcile(ctx)
		if err != nil || n != 1 {
			t.Fatalf("Reconcile = (%d, %v), want (1, nil)", n, err)
		}
		got, _ := ms.GetProjectWorkspaceMigration(ctx, mig.ID)
		if got.State != store.WorkspaceMigrationStateCompleted {
			t.Fatalf("state = %q, want completed", got.State)
		}
		// Under the local copy-and-leave contract, .scion is copied back to
		// Source/.scion while Dest/.scion remains in place for running container
		// mounts, and localFinalizeMarker is removed.
		if _, err := os.Stat(filepath.Join(paths.Source, ".scion", "settings.yaml")); err != nil {
			t.Fatalf(".scion not restored on local roll-forward: %v", err)
		}
		if _, err := os.Stat(filepath.Join(paths.Dest, ".scion", "settings.yaml")); err != nil {
			t.Fatalf(".scion should remain in Dest on local copy-and-leave: %v", err)
		}
		if _, err := os.Stat(filepath.Join(paths.Source, localFinalizeMarker)); !os.IsNotExist(err) {
			t.Fatalf("localFinalizeMarker should be removed after roll-forward, err=%v", err)
		}
	})

	t.Run("crash in committing on local backend after dot-scion restore rolls forward", func(t *testing.T) {
		ms, proj, paths := setupFixture(t, true)
		if _, err := (OSMover{}).Move(ctx, paths); err != nil {
			t.Fatalf("Move: %v", err)
		}
		mig := seedExpired(t, ms, proj, store.WorkspaceMigrationStateCommitting)
		svc := newTestService(ms, paths, nil)

		n, err := svc.Reconcile(ctx)
		if err != nil || n != 1 {
			t.Fatalf("Reconcile = (%d, %v), want (1, nil)", n, err)
		}
		got, _ := ms.GetProjectWorkspaceMigration(ctx, mig.ID)
		if got.State != store.WorkspaceMigrationStateCompleted {
			t.Fatalf("state = %q, want completed (err=%s)", got.State, got.ErrorDetail)
		}
	})

	t.Run("crash in rolling_back completes rollback to failed", func(t *testing.T) {
		ms, proj, paths := setupFixture(t, false)
		if _, err := (OSMover{}).Move(ctx, paths); err != nil {
			t.Fatalf("Move: %v", err)
		}
		mig := seedExpired(t, ms, proj, store.WorkspaceMigrationStateRollingBack)
		mig.ErrorCode = "commit_failed"
		mig.ErrorDetail = "db down"
		_ = ms.UpdateProjectWorkspaceMigration(ctx, mig)
		svc := newTestService(ms, paths, nil)

		n, err := svc.Reconcile(ctx)
		if err != nil || n != 1 {
			t.Fatalf("Reconcile = (%d, %v), want (1, nil)", n, err)
		}
		got, _ := ms.GetProjectWorkspaceMigration(ctx, mig.ID)
		if got.State != store.WorkspaceMigrationStateFailed {
			t.Fatalf("state = %q, want failed", got.State)
		}
		if _, err := os.Stat(filepath.Join(paths.Source, "hello.txt")); err != nil {
			t.Fatalf("source not restored: %v", err)
		}
		if _, err := os.Stat(paths.Dest); !os.IsNotExist(err) {
			t.Fatalf("dest should be removed after rollback, err=%v", err)
		}
	})

	t.Run("crash in rolling_back after disk already restored marks failed", func(t *testing.T) {
		ms, proj, paths := setupFixture(t, false)
		mig := seedExpired(t, ms, proj, store.WorkspaceMigrationStateRollingBack)
		svc := newTestService(ms, paths, nil)

		n, err := svc.Reconcile(ctx)
		if err != nil || n != 1 {
			t.Fatalf("Reconcile = (%d, %v), want (1, nil)", n, err)
		}
		got, _ := ms.GetProjectWorkspaceMigration(ctx, mig.ID)
		if got.State != store.WorkspaceMigrationStateFailed {
			t.Fatalf("state = %q, want failed", got.State)
		}
	})

	t.Run("ambiguous disk state escalates to needs_attention with both paths", func(t *testing.T) {
		ms, proj, paths := setupFixture(t, false)
		if err := os.MkdirAll(paths.Dest, 0o755); err != nil {
			t.Fatal(err)
		}
		mig := seedExpired(t, ms, proj, store.WorkspaceMigrationStateMoving)
		svc := newTestService(ms, paths, nil)

		n, err := svc.Reconcile(ctx)
		if err != nil || n != 1 {
			t.Fatalf("Reconcile = (%d, %v), want (1, nil)", n, err)
		}
		got, _ := ms.GetProjectWorkspaceMigration(ctx, mig.ID)
		if got.State != store.WorkspaceMigrationStateNeedsAttention {
			t.Fatalf("state = %q, want needs_attention", got.State)
		}
		if !strings.Contains(got.ErrorDetail, paths.Source) || !strings.Contains(got.ErrorDetail, paths.Dest) {
			t.Fatalf("error detail %q missing source/dest paths", got.ErrorDetail)
		}
	})
}

func TestReconcile_MultiReplicaLiveLeasePreventsTakeover(t *testing.T) {
	ctx := context.Background()
	ms, proj, paths := setupFixture(t, false)
	if _, err := (OSMover{}).Move(ctx, paths); err != nil {
		t.Fatalf("Move: %v", err)
	}

	now := time.Now().UTC().Truncate(time.Microsecond)
	liveExp := now.Add(30 * time.Second)
	mig := &store.ProjectWorkspaceMigration{
		ID:             uuid.New().String(),
		ProjectID:      proj.ID,
		FromMode:       string(store.SharingModeSharedPlain),
		ToMode:         string(store.SharingModeClonePerAgent),
		GitRemote:      "https://github.com/org/repo",
		DefaultBranch:  "main",
		PreserveAs:     DefaultPreserveAs,
		State:          store.WorkspaceMigrationStateCommitting,
		Step:           store.WorkspaceMigrationStateCommitting,
		LeaseOwner:     "replica-a",
		LeaseExpiresAt: &liveExp,
	}
	if err := ms.CreateProjectWorkspaceMigration(ctx, mig); err != nil {
		t.Fatalf("seed: %v", err)
	}

	clock := now
	svcB := newTestService(ms, paths, nil)
	svcB.leaseOwner = "replica-b"
	svcB.deps.Now = func() time.Time { return clock }

	// While replica-a's lease is live, replica-b must NOT touch it.
	n, err := svcB.Reconcile(ctx)
	if err != nil || n != 0 {
		t.Fatalf("Reconcile with live lease = (%d, %v), want (0, nil)", n, err)
	}
	got, _ := ms.GetProjectWorkspaceMigration(ctx, mig.ID)
	if got.State != store.WorkspaceMigrationStateCommitting || got.LeaseOwner != "replica-a" {
		t.Fatalf("live-lease row was modified: %+v", got)
	}

	// Once the lease expires, replica-b acquires it and rolls forward to completed.
	clock = liveExp.Add(time.Second)
	n, err = svcB.Reconcile(ctx)
	if err != nil || n != 1 {
		t.Fatalf("Reconcile after expiry = (%d, %v), want (1, nil)", n, err)
	}
	got, _ = ms.GetProjectWorkspaceMigration(ctx, mig.ID)
	if got.State != store.WorkspaceMigrationStateCompleted {
		t.Fatalf("state after takeover = %q, want completed", got.State)
	}
}

type slowMover struct {
	OSMover
	delay   time.Duration
	started chan struct{}
	once    sync.Once
}

func (m *slowMover) Move(ctx context.Context, paths Paths) (bool, error) {
	m.once.Do(func() { close(m.started) })
	time.Sleep(m.delay)
	return m.OSMover.Move(ctx, paths)
}

func TestWorker_LeaseRenewalAndShutdownTracking(t *testing.T) {
	ctx := context.Background()
	ms, proj, paths := setupFixture(t, false)
	sm := &slowMover{delay: 70 * time.Millisecond, started: make(chan struct{})}

	svc := NewService(Deps{
		Projects:   ms,
		Agents:     ms,
		Migrations: ms,
		ResolvePaths: func(_ context.Context, _ *store.Project, _ string) (Paths, error) {
			return paths, nil
		},
		Mover:              sm,
		LeaseOwner:         "hub-replica-1",
		LeaseTTL:           45 * time.Millisecond,
		LeaseRenewInterval: 10 * time.Millisecond,
		SyncExecution:      false,
	})

	res, err := svc.Start(ctx, proj, "user-1", Request{
		TargetMode: string(store.SharingModeClonePerAgent),
		GitRemote:  "https://github.com/org/repo",
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if !strings.HasPrefix(res.Migration.LeaseOwner, "hub-replica-1:") || res.Migration.LeaseExpiresAt == nil {
		t.Fatalf("expected per-execution lease token with prefix hub-replica-1: and expiry on claimed row, got %+v", res.Migration)
	}

	// Wait until worker enters Move, then call Shutdown and confirm it waits for completion.
	<-sm.started
	shutCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := svc.Shutdown(shutCtx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	ms.mu.Lock()
	renews := ms.renewCalls
	ms.mu.Unlock()
	if renews < 1 {
		t.Fatalf("expected >= 1 lease renewal during slow move, got %d", renews)
	}

	final, err := ms.GetProjectWorkspaceMigration(ctx, res.Migration.ID)
	if err != nil || final.State != store.WorkspaceMigrationStateCompleted {
		t.Fatalf("expected completed migration after Shutdown drain, got (%+v, %v)", final, err)
	}
}

func TestResolve_RetryAndAbandon(t *testing.T) {
	ctx := context.Background()

	t.Run("retry fails while obstruction remains then succeeds once fixed", func(t *testing.T) {
		ms, proj, paths := setupFixture(t, false)
		// Simulate commit failure + rollback failure -> needs_attention.
		fm := &faultMover{rollbackErr: errors.New("permission denied")}
		ms.commitErr = errors.New("db outage")
		svc := newTestService(ms, paths, fm)

		res, err := svc.Start(ctx, proj, "user-1", Request{
			TargetMode: string(store.SharingModeClonePerAgent),
			GitRemote:  "https://github.com/org/repo",
		})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		if res.Migration.State != store.WorkspaceMigrationStateNeedsAttention {
			t.Fatalf("state = %q, want needs_attention", res.Migration.State)
		}

		// Invalid action -> ErrInvalidRequest.
		if _, err := svc.Resolve(ctx, proj, res.Migration.ID, ResolveRequest{Action: "bogus"}); !errors.Is(err, ErrInvalidRequest) {
			t.Fatalf("invalid action err = %v, want ErrInvalidRequest", err)
		}

		// Retry while rollback still fails -> remains in needs_attention with both paths.
		retried, err := svc.Resolve(ctx, proj, res.Migration.ID, ResolveRequest{Action: ResolveActionRetry})
		if err != nil {
			t.Fatalf("Resolve(retry failing): %v", err)
		}
		if retried.State != store.WorkspaceMigrationStateNeedsAttention {
			t.Fatalf("state = %q, want needs_attention", retried.State)
		}
		if !strings.Contains(retried.ErrorDetail, paths.Source) || !strings.Contains(retried.ErrorDetail, paths.Dest) {
			t.Fatalf("error detail %q missing both paths", retried.ErrorDetail)
		}

		// A second failed retry must NOT nest "original error" / "rollback failed"
		// and must keep the original cause plus the latest rollback error and both paths.
		fm.rollbackErr = errors.New("still permission denied")
		retried2, err := svc.Resolve(ctx, proj, res.Migration.ID, ResolveRequest{Action: ResolveActionRetry})
		if err != nil {
			t.Fatalf("Resolve(second retry failing): %v", err)
		}
		if retried2.State != store.WorkspaceMigrationStateNeedsAttention {
			t.Fatalf("state = %q, want needs_attention", retried2.State)
		}
		if strings.Count(retried2.ErrorDetail, "original error (") != 1 || strings.Count(retried2.ErrorDetail, "; rollback failed (") != 1 {
			t.Fatalf("repeated failed retry nested ErrorDetail: %q", retried2.ErrorDetail)
		}
		if !strings.Contains(retried2.ErrorDetail, "db outage") || !strings.Contains(retried2.ErrorDetail, "still permission denied") ||
			!strings.Contains(retried2.ErrorDetail, paths.Source) || !strings.Contains(retried2.ErrorDetail, paths.Dest) {
			t.Fatalf("repeated failed retry ErrorDetail missing cause/latest error/paths: %q", retried2.ErrorDetail)
		}

		// Clear fault and retry -> restores workspace, marks failed, releases claim.
		fm.rollbackErr = nil
		retried, err = svc.Resolve(ctx, proj, res.Migration.ID, ResolveRequest{Action: ResolveActionRetry})
		if err != nil {
			t.Fatalf("Resolve(retry ok): %v", err)
		}
		if retried.State != store.WorkspaceMigrationStateFailed {
			t.Fatalf("state = %q, want failed", retried.State)
		}
		if _, err := os.Stat(filepath.Join(paths.Source, "hello.txt")); err != nil {
			t.Fatalf("workspace not restored on retry: %v", err)
		}
		if _, err := ms.GetActiveProjectWorkspaceMigration(ctx, proj.ID); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("claim not released after retry: %v", err)
		}

		// Resolve outside needs_attention -> ErrInvalidState.
		if _, err := svc.Resolve(ctx, proj, res.Migration.ID, ResolveRequest{Action: ResolveActionAbandon}); !errors.Is(err, ErrInvalidState) {
			t.Fatalf("resolve outside needs_attention err = %v, want ErrInvalidState", err)
		}
	})

	t.Run("abandon transitions needs_attention to failed and releases claim", func(t *testing.T) {
		ms, proj, paths := setupFixture(t, false)
		fm := &faultMover{rollbackErr: errors.New("ebusy")}
		ms.commitErr = errors.New("db outage")
		svc := newTestService(ms, paths, fm)

		res, err := svc.Start(ctx, proj, "user-1", Request{
			TargetMode: string(store.SharingModeClonePerAgent),
			GitRemote:  "https://github.com/org/repo",
		})
		if err != nil || res.Migration.State != store.WorkspaceMigrationStateNeedsAttention {
			t.Fatalf("Start: res=%+v err=%v", res, err)
		}

		abandoned, err := svc.Resolve(ctx, proj, res.Migration.ID, ResolveRequest{Action: ResolveActionAbandon})
		if err != nil {
			t.Fatalf("Resolve(abandon): %v", err)
		}
		if abandoned.State != store.WorkspaceMigrationStateFailed || abandoned.ErrorCode != "abandoned_by_admin" || abandoned.CompletedAt == nil {
			t.Fatalf("unexpected abandoned row: %+v", abandoned)
		}
		if strings.Contains(abandoned.ErrorDetail, paths.Source) || strings.Contains(abandoned.ErrorDetail, paths.Dest) {
			t.Fatalf("abandoned ErrorDetail leaked host paths: %q", abandoned.ErrorDetail)
		}
		if _, err := ms.GetActiveProjectWorkspaceMigration(ctx, proj.ID); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("claim not released after abandon: %v", err)
		}
	})
}

type hookMoveMover struct {
	OSMover
	onMove     func(ctx context.Context, paths Paths) (bool, error)
	onRollback func(ctx context.Context, paths Paths) error
}

func (m *hookMoveMover) Move(ctx context.Context, paths Paths) (bool, error) {
	if m.onMove != nil {
		return m.onMove(ctx, paths)
	}
	return m.OSMover.Move(ctx, paths)
}

func (m *hookMoveMover) Rollback(ctx context.Context, paths Paths) error {
	if m.onRollback != nil {
		return m.onRollback(ctx, paths)
	}
	return m.OSMover.Rollback(ctx, paths)
}

// TestLeaseFencing_RenewalNotRewoundOnTransition verifies that when a worker's
// Move exceeds LeaseTTL (kept alive by renewal), transitioning moving ->
// committing preserves the renewed LeaseExpiresAt rather than rewinding it to
// the initial Start() expiry.
func TestLeaseFencing_RenewalNotRewoundOnTransition(t *testing.T) {
	ctx := context.Background()
	ms, proj, paths := setupFixture(t, false)

	var expiryAtMoveEnd time.Time
	var expiryAfterCommitting time.Time
	var migID string
	var mu sync.Mutex

	hm := &hookMoveMover{
		onMove: func(mctx context.Context, p Paths) (bool, error) {
			// Sleep past LeaseTTL (40ms) so renewal (every 10ms) extends the lease.
			time.Sleep(65 * time.Millisecond)
			moved, err := (OSMover{}).Move(mctx, p)
			ms.mu.Lock()
			for id, row := range ms.migrations {
				migID = id
				if row.LeaseExpiresAt != nil {
					expiryAtMoveEnd = *row.LeaseExpiresAt
				}
			}
			ms.mu.Unlock()
			return moved, err
		},
	}

	// Capture LeaseExpiresAt right after moving -> committing (inside Commit).
	origStore := ms
	var observedBeforeCommit time.Time
	svc := NewService(Deps{
		Projects: origStore,
		Agents:   origStore,
		Migrations: &inspectCommitStore{memMigrationStore: origStore, onCommit: func(id string) {
			origStore.mu.Lock()
			if row := origStore.migrations[id]; row != nil && row.LeaseExpiresAt != nil {
				mu.Lock()
				observedBeforeCommit = *row.LeaseExpiresAt
				expiryAfterCommitting = *row.LeaseExpiresAt
				mu.Unlock()
			}
			origStore.mu.Unlock()
		}},
		ResolvePaths: func(_ context.Context, _ *store.Project, _ string) (Paths, error) {
			return paths, nil
		},
		Mover:              hm,
		LeaseOwner:         "replica-a",
		LeaseTTL:           40 * time.Millisecond,
		LeaseRenewInterval: 10 * time.Millisecond,
		SyncExecution:      true,
	})

	res, err := svc.Start(ctx, proj, "user-1", Request{
		TargetMode: string(store.SharingModeClonePerAgent),
		GitRemote:  "https://github.com/org/repo",
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if res.Migration.State != store.WorkspaceMigrationStateCompleted {
		t.Fatalf("state = %q, want completed", res.Migration.State)
	}
	if migID == "" || expiryAtMoveEnd.IsZero() || observedBeforeCommit.IsZero() {
		t.Fatalf("failed to capture lease expiries: end=%v commit=%v", expiryAtMoveEnd, observedBeforeCommit)
	}
	if expiryAfterCommitting.Before(expiryAtMoveEnd) {
		t.Fatalf("moving->committing rewound LeaseExpiresAt: before=%v after=%v", expiryAtMoveEnd, expiryAfterCommitting)
	}
}

type inspectCommitStore struct {
	*memMigrationStore
	onCommit func(id string)
}

func (s *inspectCommitStore) CommitProjectWorkspaceMigration(ctx context.Context, in store.WorkspaceMigrationCommitInput) (*store.Project, *store.ProjectWorkspaceMigration, error) {
	if s.onCommit != nil {
		s.onCommit(in.MigrationID)
	}
	return s.memMigrationStore.CommitProjectWorkspaceMigration(ctx, in)
}

// TestLeaseFencing_StaleWorkerRejectedAndDoesNotRollback verifies that when
// Replica A loses its lease to Replica B (which completes or fails the
// migration), Replica A's subsequent state updates and Rollback calls are
// rejected and never clobber DB state or disk.
func TestLeaseFencing_StaleWorkerRejectedAndDoesNotRollback(t *testing.T) {
	ctx := context.Background()

	t.Run("stale worker after Replica B takeover neither overwrites DB nor rolls back disk", func(t *testing.T) {
		ms, proj, paths := setupFixture(t, false)
		rollbackCalls := 0
		moveStarted := make(chan struct{})
		releaseMove := make(chan struct{})

		hmA := &hookMoveMover{
			onMove: func(mctx context.Context, p Paths) (bool, error) {
				// Perform rename on disk, then stall while Replica B takes over.
				moved, err := (OSMover{}).Move(mctx, p)
				close(moveStarted)
				<-releaseMove
				return moved, err
			},
			onRollback: func(rctx context.Context, p Paths) error {
				rollbackCalls++
				return (OSMover{}).Rollback(rctx, p)
			},
		}

		// Use a long renewal interval on Replica A so it does NOT renew while paused.
		svcA := NewService(Deps{
			Projects:   ms,
			Agents:     ms,
			Migrations: ms,
			ResolvePaths: func(_ context.Context, _ *store.Project, _ string) (Paths, error) {
				return paths, nil
			},
			Mover:              hmA,
			LeaseOwner:         "replica-a",
			LeaseTTL:           50 * time.Millisecond,
			LeaseRenewInterval: 10 * time.Second,
			SyncExecution:      false,
		})

		res, err := svcA.Start(ctx, proj, "user-1", Request{
			TargetMode: string(store.SharingModeClonePerAgent),
			GitRemote:  "https://github.com/org/repo",
		})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}

		// Wait until Replica A has renamed on disk and is stalled.
		<-moveStarted

		// Replica B sweeps after Replica A's lease expires and rolls forward to completed.
		svcB := newTestService(ms, paths, nil)
		svcB.leaseOwner = "replica-b"
		svcB.deps.Now = func() time.Time { return time.Now().UTC().Add(time.Minute) }
		n, err := svcB.Reconcile(ctx)
		if err != nil || n != 1 {
			t.Fatalf("Replica B Reconcile = (%d, %v), want (1, nil)", n, err)
		}
		afterB, _ := ms.GetProjectWorkspaceMigration(ctx, res.Migration.ID)
		if afterB.State != store.WorkspaceMigrationStateCompleted {
			t.Fatalf("after Replica B state = %q, want completed", afterB.State)
		}

		// Release Replica A and wait for its worker to finish via Shutdown.
		close(releaseMove)
		shutCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if err := svcA.Shutdown(shutCtx); err != nil {
			t.Fatalf("svcA.Shutdown: %v", err)
		}

		// Replica A must NOT have rolled back disk or overwritten DB state.
		if rollbackCalls != 0 {
			t.Fatalf("stale Replica A called Rollback %d times, want 0", rollbackCalls)
		}
		final, _ := ms.GetProjectWorkspaceMigration(ctx, res.Migration.ID)
		if final.State != store.WorkspaceMigrationStateCompleted {
			t.Fatalf("stale Replica A clobbered state to %q, want completed", final.State)
		}
		if _, err := os.Stat(filepath.Join(paths.Dest, "hello.txt")); err != nil {
			t.Fatalf("stale Replica A disturbed Dest on disk: %v", err)
		}
	})

	t.Run("stale worker hitting ErrVersionConflict after Replica B cleared LeaseOwner does not rollback", func(t *testing.T) {
		ms, proj, paths := setupFixture(t, false)
		if _, err := (OSMover{}).Move(ctx, paths); err != nil {
			t.Fatal(err)
		}
		rollbackCalls := 0
		hm := &hookMoveMover{
			onRollback: func(rctx context.Context, p Paths) error {
				rollbackCalls++
				return (OSMover{}).Rollback(rctx, p)
			},
		}
		svcA := newTestService(ms, paths, hm)
		svcA.leaseOwner = "replica-a"

		// Seed a row that Replica B already finished (state=failed, LeaseOwner="").
		now := time.Now().UTC()
		row := &store.ProjectWorkspaceMigration{
			ID:            uuid.New().String(),
			ProjectID:     proj.ID,
			FromMode:      string(store.SharingModeSharedPlain),
			ToMode:        string(store.SharingModeClonePerAgent),
			GitRemote:     "https://github.com/org/repo",
			DefaultBranch: "main",
			PreserveAs:    DefaultPreserveAs,
			State:         store.WorkspaceMigrationStateFailed,
			Step:          store.WorkspaceMigrationStateFailed,
			LeaseOwner:    "",
			CompletedAt:   &now,
		}
		if err := ms.CreateProjectWorkspaceMigration(ctx, row); err != nil {
			t.Fatal(err)
		}

		// Replica A still thinks it owns the lease and tries commitAndPublish.
		staleCopy := cloneMigration(row)
		staleCopy.State = store.WorkspaceMigrationStateCommitting
		staleCopy.LeaseOwner = "replica-a"
		svcA.commitAndPublish(ctx, proj, staleCopy, paths, staleCopy.GitRemote)

		if rollbackCalls != 0 {
			t.Fatalf("stale Replica A called Rollback %d times, want 0", rollbackCalls)
		}
		if _, err := os.Stat(filepath.Join(paths.Dest, "hello.txt")); err != nil {
			t.Fatalf("Dest disturbed by stale worker: %v", err)
		}
	})
}

func TestResolve_NilResolvePathsAndDetachedContext(t *testing.T) {
	ctx := context.Background()
	ms, proj, paths := setupFixture(t, false)
	if _, err := (OSMover{}).Move(ctx, paths); err != nil {
		t.Fatal(err)
	}
	attn := &store.ProjectWorkspaceMigration{
		ID:            uuid.New().String(),
		ProjectID:     proj.ID,
		FromMode:      string(store.SharingModeSharedPlain),
		ToMode:        string(store.SharingModeClonePerAgent),
		GitRemote:     "https://github.com/org/repo",
		DefaultBranch: "main",
		PreserveAs:    DefaultPreserveAs,
		State:         store.WorkspaceMigrationStateNeedsAttention,
		Step:          store.WorkspaceMigrationStateNeedsAttention,
		ErrorCode:     "rollback_failed",
		ErrorDetail:   "stuck",
	}
	if err := ms.CreateProjectWorkspaceMigration(ctx, attn); err != nil {
		t.Fatal(err)
	}

	// Nil ResolvePaths must return an error, not panic.
	svcNoPaths := NewService(Deps{Projects: ms, Agents: ms, Migrations: ms})
	if _, err := svcNoPaths.Resolve(ctx, proj, attn.ID, ResolveRequest{Action: ResolveActionRetry}); err == nil {
		t.Fatal("expected error when ResolvePaths is nil")
	}

	// Post-CAS retry rollback is decoupled from HTTP request cancellation.
	reqCtx, cancelReq := context.WithCancel(ctx)
	svc := NewService(Deps{
		Projects:   ms,
		Agents:     ms,
		Migrations: ms,
		ResolvePaths: func(_ context.Context, _ *store.Project, _ string) (Paths, error) {
			cancelReq() // simulate client disconnect immediately after CAS
			return paths, nil
		},
		SyncExecution: true,
	})
	resolved, err := svc.Resolve(reqCtx, proj, attn.ID, ResolveRequest{Action: ResolveActionRetry})
	if err != nil {
		t.Fatalf("Resolve(retry) with cancelled reqCtx: %v", err)
	}
	if resolved.State != store.WorkspaceMigrationStateFailed {
		t.Fatalf("state = %q, want failed", resolved.State)
	}
	if _, err := os.Stat(filepath.Join(paths.Source, "hello.txt")); err != nil {
		t.Fatalf("workspace not restored: %v", err)
	}
}

// TestLeaseFencing_SameReplicaTakeoverFencesStalledWorker verifies that when a
// worker stalls past LeaseTTL and the SAME hub replica's reconciler sweeps
// and takes over the row, the per-execution lease token fences the stalled
// worker's Renew, UpdateOwned, Commit, and Rollback calls.
func TestLeaseFencing_SameReplicaTakeoverFencesStalledWorker(t *testing.T) {
	ctx := context.Background()
	ms, proj, paths := setupFixture(t, false)

	var mu sync.Mutex
	rollbackCalls := 0
	moveStarted := make(chan struct{})
	releaseMove := make(chan struct{})
	var firstMove atomic.Bool
	var workerAToken string
	var commitCheckRan bool
	var renewOK, updateOK bool
	var commitErr error

	hm := &hookMoveMover{
		onMove: func(mctx context.Context, p Paths) (bool, error) {
			moved, err := (OSMover{}).Move(mctx, p)
			if firstMove.CompareAndSwap(false, true) {
				close(moveStarted)
				<-releaseMove
			}
			return moved, err
		},
		onRollback: func(rctx context.Context, p Paths) error {
			mu.Lock()
			rollbackCalls++
			mu.Unlock()
			return (OSMover{}).Rollback(rctx, p)
		},
	}

	var clockMu sync.Mutex
	now := time.Now().UTC().Truncate(time.Microsecond)
	getNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}

	// Single Service instance ("replica-a") used for BOTH Start and Reconcile.
	var svc *Service
	wrappedStore := &inspectCommitStore{
		memMigrationStore: ms,
		onCommit: func(id string) {
			// Called while same-replica Reconcile holds the new per-execution
			// token in state=committing, before Commit clears LeaseOwner.
			// Worker A's old token must be rejected on Renew, UpdateOwned, and Commit.
			mu.Lock()
			oldTok := workerAToken
			alreadyRan := commitCheckRan
			commitCheckRan = true
			mu.Unlock()
			if alreadyRan || oldTok == "" {
				return
			}
			rOK, _ := ms.RenewProjectWorkspaceMigrationLease(ctx, id, oldTok, getNow().Add(time.Minute))
			uOK, _ := ms.UpdateOwnedProjectWorkspaceMigration(ctx, id, oldTok, store.WorkspaceMigrationStateUpdate{
				State: store.WorkspaceMigrationStateRollingBack,
				Step:  store.WorkspaceMigrationStateRollingBack,
			})
			_, _, cErr := ms.CommitProjectWorkspaceMigration(ctx, store.WorkspaceMigrationCommitInput{
				MigrationID: id,
				ProjectID:   proj.ID,
				GitRemote:   "https://github.com/org/repo",
				LeaseOwner:  oldTok,
			})
			mu.Lock()
			renewOK = rOK
			updateOK = uOK
			commitErr = cErr
			mu.Unlock()
		},
	}

	svc = NewService(Deps{
		Projects:   ms,
		Agents:     ms,
		Migrations: wrappedStore,
		ResolvePaths: func(_ context.Context, _ *store.Project, _ string) (Paths, error) {
			return paths, nil
		},
		Mover:              hm,
		LeaseOwner:         "replica-a",
		LeaseTTL:           50 * time.Millisecond,
		LeaseRenewInterval: 10 * time.Second, // disable renewal while stalled
		Now:                getNow,
		SyncExecution:      false,
	})

	res, err := svc.Start(ctx, proj, "user-1", Request{
		TargetMode: string(store.SharingModeClonePerAgent),
		GitRemote:  "https://github.com/org/repo",
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	mu.Lock()
	workerAToken = res.Migration.LeaseOwner
	mu.Unlock()

	<-moveStarted

	// Advance clock past TTL and run Reconcile on the SAME Service ("replica-a").
	clockMu.Lock()
	now = now.Add(time.Minute)
	clockMu.Unlock()

	n, err := svc.Reconcile(ctx)
	if err != nil || n != 1 {
		t.Fatalf("same-replica Reconcile = (%d, %v), want (1, nil)", n, err)
	}

	// Release stalled Worker A and drain via Shutdown.
	close(releaseMove)
	shutCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := svc.Shutdown(shutCtx); err != nil {
		t.Fatalf("svc.Shutdown: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if !commitCheckRan {
		t.Fatal("expected onCommit hook to run during same-replica takeover")
	}
	if renewOK {
		t.Fatal("stalled Worker A's Renew succeeded during same-replica takeover; expected false")
	}
	if updateOK {
		t.Fatal("stalled Worker A's UpdateOwned succeeded during same-replica takeover; expected false")
	}
	if !errors.Is(commitErr, store.ErrVersionConflict) {
		t.Fatalf("stalled Worker A's Commit err = %v, want ErrVersionConflict", commitErr)
	}
	if rollbackCalls != 0 {
		t.Fatalf("stalled Worker A called Rollback %d times, want 0", rollbackCalls)
	}
	final, _ := ms.GetProjectWorkspaceMigration(ctx, res.Migration.ID)
	if final.State != store.WorkspaceMigrationStateCompleted {
		t.Fatalf("final state = %q, want completed", final.State)
	}
	if _, err := os.Stat(filepath.Join(paths.Dest, "hello.txt")); err != nil {
		t.Fatalf("Dest disturbed by stalled same-replica worker: %v", err)
	}
}

// TestCommitAndPublish_GitSharedProjectRemoteAndBranchPreserved verifies that
// slice 2's rawRemote/SSH clone-URL and defaultBranch handling survive both
// Start -> execute -> commitAndPublish and crash-resume Reconcile -> resume ->
// commitAndPublish.
func TestCommitAndPublish_GitSharedProjectRemoteAndBranchPreserved(t *testing.T) {
	ctx := context.Background()
	sshRaw := "git@github.com:org/repo.git"
	normRemote := "github.com/org/repo"
	branch := "develop"

	deriveSSH := func(raw, br string) (string, map[string]string, *api.GitCloneConfig) {
		cloneURL := "https://" + normRemote + ".git"
		if strings.HasPrefix(raw, "git@") || strings.HasPrefix(raw, "ssh://") {
			cloneURL = raw
		}
		depth := 1
		return normRemote, map[string]string{
			store.LabelWorkspaceMode: store.WorkspaceModePerAgent,
			store.LabelCloneURL:      cloneURL,
			store.LabelDefaultBranch: br,
		}, &api.GitCloneConfig{URL: cloneURL, Branch: br, Depth: &depth}
	}

	t.Run("Start execute preserves SSH rawRemote and branch through commitAndPublish", func(t *testing.T) {
		ms, proj, paths := setupFixture(t, false)
		proj.GitRemote = normRemote
		proj.Labels[store.LabelWorkspaceMode] = store.WorkspaceModeShared
		proj.Labels[store.LabelCloneURL] = sshRaw
		proj.Labels[store.LabelDefaultBranch] = branch

		svc := newTestService(ms, paths, nil)
		svc.deps.DeriveGitConfig = deriveSSH

		res, err := svc.Start(ctx, proj, "user-1", Request{
			TargetMode:    string(store.SharingModeClonePerAgent),
			GitRemote:     sshRaw,
			DefaultBranch: branch,
		})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		if res.Migration.State != store.WorkspaceMigrationStateCompleted {
			t.Fatalf("state = %q, want completed (err=%s)", res.Migration.State, res.Migration.ErrorDetail)
		}
		gotProj, _ := ms.GetProject(ctx, proj.ID)
		if gotProj.GitRemote != normRemote {
			t.Fatalf("GitRemote = %q, want %q", gotProj.GitRemote, normRemote)
		}
		if gotProj.Labels[store.LabelCloneURL] != sshRaw {
			t.Fatalf("LabelCloneURL = %q, want %q", gotProj.Labels[store.LabelCloneURL], sshRaw)
		}
		if gotProj.Labels[store.LabelDefaultBranch] != branch {
			t.Fatalf("LabelDefaultBranch = %q, want %q", gotProj.Labels[store.LabelDefaultBranch], branch)
		}
	})

	t.Run("Reconcile resume preserves SSH clone URL and branch for git shared project", func(t *testing.T) {
		ms, proj, paths := setupFixture(t, false)
		proj.GitRemote = normRemote
		proj.Labels[store.LabelWorkspaceMode] = store.WorkspaceModeShared
		proj.Labels[store.LabelCloneURL] = sshRaw
		proj.Labels[store.LabelDefaultBranch] = branch
		if _, err := (OSMover{}).Move(ctx, paths); err != nil {
			t.Fatalf("Move: %v", err)
		}

		expiredAt := time.Now().UTC().Add(-time.Minute).Truncate(time.Microsecond)
		mig := &store.ProjectWorkspaceMigration{
			ID:             uuid.New().String(),
			ProjectID:      proj.ID,
			FromMode:       string(store.SharingModeSharedPlain),
			ToMode:         string(store.SharingModeClonePerAgent),
			GitRemote:      normRemote,
			DefaultBranch:  branch,
			PreserveAs:     DefaultPreserveAs,
			State:          store.WorkspaceMigrationStateCommitting,
			Step:           store.WorkspaceMigrationStateCommitting,
			LeaseOwner:     "dead-replica:1",
			LeaseExpiresAt: &expiredAt,
		}
		if err := ms.CreateProjectWorkspaceMigration(ctx, mig); err != nil {
			t.Fatal(err)
		}

		svc := newTestService(ms, paths, nil)
		svc.deps.DeriveGitConfig = deriveSSH

		n, err := svc.Reconcile(ctx)
		if err != nil || n != 1 {
			t.Fatalf("Reconcile = (%d, %v), want (1, nil)", n, err)
		}
		gotProj, _ := ms.GetProject(ctx, proj.ID)
		if gotProj.GitRemote != normRemote {
			t.Fatalf("GitRemote = %q, want %q", gotProj.GitRemote, normRemote)
		}
		if gotProj.Labels[store.LabelCloneURL] != sshRaw {
			t.Fatalf("LabelCloneURL = %q, want %q", gotProj.Labels[store.LabelCloneURL], sshRaw)
		}
		if gotProj.Labels[store.LabelDefaultBranch] != branch {
			t.Fatalf("LabelDefaultBranch = %q, want %q", gotProj.Labels[store.LabelDefaultBranch], branch)
		}
	})
}

// TestCrashResume_PreservesSSHRemoteParityWithStraightThrough verifies that
// crashing after os.Rename and resuming via Reconcile commits the exact same
// project.GitRemote, clone-url label, and agent GitClone.URL as a
// straight-through Start for:
//  1. non-git shared-plain projects started with git@ or ssh:// remotes;
//  2. git shared-plain projects with absent or https clone-url labels started
//     with an explicit git@ or ssh:// remote.
//
// It also verifies that embedded URL credentials are never persisted in
// mig.GitRemote.
func TestCrashResume_PreservesSSHRemoteParityWithStraightThrough(t *testing.T) {
	ctx := context.Background()
	normRemote := "github.com/org/repo"
	branch := "main"

	deriveSSH := func(raw, br string) (string, map[string]string, *api.GitCloneConfig) {
		stripped := strings.TrimSpace(raw)
		cloneURL := "https://" + normRemote + ".git"
		if strings.HasPrefix(stripped, "git@") || strings.HasPrefix(stripped, "ssh://") {
			cloneURL = stripped
		}
		depth := 1
		return normRemote, map[string]string{
			store.LabelWorkspaceMode: store.WorkspaceModePerAgent,
			store.LabelCloneURL:      cloneURL,
			store.LabelDefaultBranch: br,
		}, &api.GitCloneConfig{URL: cloneURL, Branch: br, Depth: &depth}
	}

	type scenario struct {
		name           string
		projGitRemote  string
		projCloneLabel string
		reqRemote      string
		wantCloneURL   string
	}
	scenarios := []scenario{
		{
			name:         "non-git project with scp git@ remote",
			reqRemote:    "git@github.com:org/repo.git",
			wantCloneURL: "git@github.com:org/repo.git",
		},
		{
			name:         "non-git project with ssh:// remote",
			reqRemote:    "ssh://git@github.com/org/repo.git",
			wantCloneURL: "ssh://git@github.com/org/repo.git",
		},
		{
			name:          "git project without clone-url label and explicit scp git@ remote",
			projGitRemote: normRemote,
			reqRemote:     "git@github.com:org/repo.git",
			wantCloneURL:  "git@github.com:org/repo.git",
		},
		{
			name:           "git project with https clone-url label and explicit ssh:// remote",
			projGitRemote:  normRemote,
			projCloneLabel: "https://github.com/org/repo.git",
			reqRemote:      "ssh://git@github.com/org/repo.git",
			wantCloneURL:   "ssh://git@github.com/org/repo.git",
		},
	}

	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			// 1. Straight-through Start baseline.
			msBase, projBase, pathsBase := setupFixture(t, false)
			if sc.projGitRemote != "" {
				projBase.GitRemote = sc.projGitRemote
				projBase.Labels[store.LabelWorkspaceMode] = store.WorkspaceModeShared
			}
			if sc.projCloneLabel != "" {
				projBase.Labels[store.LabelCloneURL] = sc.projCloneLabel
			}
			agBase := &store.Agent{
				ID:            uuid.New().String(),
				ProjectID:     projBase.ID,
				Slug:          "ag-1",
				Name:          "ag-1",
				AppliedConfig: &store.AgentAppliedConfig{Workspace: pathsBase.Source},
			}
			msBase.agents[agBase.ID] = agBase
			svcBase := newTestService(msBase, pathsBase, nil)
			svcBase.deps.DeriveGitConfig = deriveSSH
			resBase, err := svcBase.Start(ctx, projBase, "user-1", Request{
				TargetMode:    string(store.SharingModeClonePerAgent),
				GitRemote:     sc.reqRemote,
				DefaultBranch: branch,
			})
			if err != nil || resBase.Migration.State != store.WorkspaceMigrationStateCompleted {
				t.Fatalf("straight-through Start: res=%+v err=%v", resBase, err)
			}
			gotBaseProj, _ := msBase.GetProject(ctx, projBase.ID)

			// 2. Crash-resume path: Start persists the migration row, rename
			// finishes on disk, and the worker dies before commit (simulated by
			// failing commit after cancelling/expiring lease and leaving row in
			// moving/committing).
			msCrash, projCrash, pathsCrash := setupFixture(t, false)
			if sc.projGitRemote != "" {
				projCrash.GitRemote = sc.projGitRemote
				projCrash.Labels[store.LabelWorkspaceMode] = store.WorkspaceModeShared
			}
			if sc.projCloneLabel != "" {
				projCrash.Labels[store.LabelCloneURL] = sc.projCloneLabel
			}
			agCrash := &store.Agent{
				ID:            uuid.New().String(),
				ProjectID:     projCrash.ID,
				Slug:          "ag-1",
				Name:          "ag-1",
				AppliedConfig: &store.AgentAppliedConfig{Workspace: pathsCrash.Source},
			}
			msCrash.agents[agCrash.ID] = agCrash

			// Start with an async service whose Shutdown cancels immediately
			// after Move completes (before commit), simulating a hub crash
			// post-rename while preserving the exact row Start persisted.
			movedCh := make(chan struct{})
			crashCtx, cancelCrash := context.WithCancel(ctx)
			hm := &hookMoveMover{
				onMove: func(mctx context.Context, p Paths) (bool, error) {
					moved, err := (OSMover{}).Move(mctx, p)
					cancelCrash()
					close(movedCh)
					return moved, err
				},
			}
			svcStart := NewService(Deps{
				Projects:   msCrash,
				Agents:     msCrash,
				Migrations: msCrash,
				ResolvePaths: func(_ context.Context, _ *store.Project, _ string) (Paths, error) {
					return pathsCrash, nil
				},
				DeriveGitConfig: deriveSSH,
				Mover:           hm,
				SyncExecution:   true,
			})
			startRes, err := svcStart.Start(crashCtx, projCrash, "user-1", Request{
				TargetMode:    string(store.SharingModeClonePerAgent),
				GitRemote:     sc.reqRemote,
				DefaultBranch: branch,
			})
			if err != nil {
				t.Fatalf("crash Start: %v", err)
			}
			<-movedCh
			if startRes.Migration.State != store.WorkspaceMigrationStateMoving {
				t.Fatalf("expected row stranded in moving after simulated crash, got %q", startRes.Migration.State)
			}

			// Reconcile on a fresh Service after lease expiry.
			svcResume := newTestService(msCrash, pathsCrash, nil)
			svcResume.deps.DeriveGitConfig = deriveSSH
			svcResume.deps.Now = func() time.Time { return time.Now().UTC().Add(time.Minute) }
			n, err := svcResume.Reconcile(ctx)
			if err != nil || n != 1 {
				t.Fatalf("Reconcile = (%d, %v), want (1, nil)", n, err)
			}
			gotCrashProj, _ := msCrash.GetProject(ctx, projCrash.ID)

			// Assert exact parity with straight-through Start.
			if gotCrashProj.GitRemote != gotBaseProj.GitRemote || gotCrashProj.GitRemote != normRemote {
				t.Fatalf("GitRemote mismatch: resume=%q straight=%q want=%q", gotCrashProj.GitRemote, gotBaseProj.GitRemote, normRemote)
			}
			if gotCrashProj.Labels[store.LabelCloneURL] != gotBaseProj.Labels[store.LabelCloneURL] || gotCrashProj.Labels[store.LabelCloneURL] != sc.wantCloneURL {
				t.Fatalf("clone-url mismatch: resume=%q straight=%q want=%q", gotCrashProj.Labels[store.LabelCloneURL], gotBaseProj.Labels[store.LabelCloneURL], sc.wantCloneURL)
			}
			if agCrash.AppliedConfig.GitClone == nil || agBase.AppliedConfig.GitClone == nil ||
				agCrash.AppliedConfig.GitClone.URL != agBase.AppliedConfig.GitClone.URL || agCrash.AppliedConfig.GitClone.URL != sc.wantCloneURL {
				t.Fatalf("agent GitClone.URL mismatch: resume=%+v straight=%+v want=%q", agCrash.AppliedConfig.GitClone, agBase.AppliedConfig.GitClone, sc.wantCloneURL)
			}
		})
	}

	t.Run("credentials are stripped before persisting mig.GitRemote", func(t *testing.T) {
		ms, proj, paths := setupFixture(t, false)
		svc := newTestService(ms, paths, nil)
		svc.deps.DeriveGitConfig = deriveSSH
		res, err := svc.Start(ctx, proj, "user-1", Request{
			TargetMode:    string(store.SharingModeClonePerAgent),
			GitRemote:     "https://user:tok@github.com/org/repo.git",
			DefaultBranch: branch,
		})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		if strings.Contains(res.Migration.GitRemote, "user") || strings.Contains(res.Migration.GitRemote, "tok") || strings.Contains(res.Migration.GitRemote, "@") {
			t.Fatalf("persisted mig.GitRemote leaked credentials: %q", res.Migration.GitRemote)
		}
		if res.Migration.GitRemote != "https://github.com/org/repo.git" {
			t.Fatalf("persisted mig.GitRemote = %q, want %q", res.Migration.GitRemote, "https://github.com/org/repo.git")
		}
	})
}

// TestReconcile_MovingRollbackBeforeLockEntryDoesNotFreshRename verifies that
// if disk is rolled back (Dest -> Source) between resume's outer
// InspectMoveState and acquiring WithProvisionLock, resume fails closed
// without performing a fresh os.Rename(Source, Dest).
func TestReconcile_MovingRollbackBeforeLockEntryDoesNotFreshRename(t *testing.T) {
	ctx := context.Background()
	ms, proj, paths := setupFixture(t, false)
	if err := os.MkdirAll(paths.SharedDirsParent, 0o755); err != nil {
		t.Fatal(err)
	}
	// Start with Dest present and Source absent (MoveStateCompleted).
	if err := os.Rename(paths.Source, paths.Dest); err != nil {
		t.Fatal(err)
	}

	expiredAt := time.Now().UTC().Add(-time.Minute).Truncate(time.Microsecond)
	mig := &store.ProjectWorkspaceMigration{
		ID:             uuid.New().String(),
		ProjectID:      proj.ID,
		FromMode:       string(store.SharingModeSharedPlain),
		ToMode:         string(store.SharingModeClonePerAgent),
		GitRemote:      "https://github.com/org/repo",
		DefaultBranch:  "main",
		PreserveAs:     DefaultPreserveAs,
		State:          store.WorkspaceMigrationStateMoving,
		Step:           store.WorkspaceMigrationStateMoving,
		LeaseOwner:     "crashed-hub:1",
		LeaseExpiresAt: &expiredAt,
	}
	if err := ms.CreateProjectWorkspaceMigration(ctx, mig); err != nil {
		t.Fatal(err)
	}

	svc := newTestService(ms, paths, nil)
	svc.deps.WithProvisionLock = func(lockCtx context.Context, _ *store.Project, fn func(context.Context) error) error {
		// Simulate another replica rolling back Dest -> Source while this
		// reconciler was waiting for the provision lock.
		if err := (OSMover{}).Rollback(lockCtx, paths); err != nil {
			t.Fatalf("simulated concurrent rollback: %v", err)
		}
		return fn(lockCtx)
	}

	if _, err := svc.Reconcile(ctx); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	// Source must NOT have been freshly renamed to Dest.
	if _, err := os.Stat(filepath.Join(paths.Source, "hello.txt")); err != nil {
		t.Fatalf("Source was unexpectedly renamed after concurrent rollback: %v", err)
	}
	if _, err := os.Stat(paths.Dest); !os.IsNotExist(err) {
		t.Fatalf("Dest should not exist after aborting resume, stat err=%v", err)
	}
	gotMig, _ := ms.GetProjectWorkspaceMigration(ctx, mig.ID)
	if gotMig.State == store.WorkspaceMigrationStateCompleted {
		t.Fatalf("migration must not commit after concurrent rollback; state=%q", gotMig.State)
	}
}

func TestReconcile_Slice8LocalCopyAndLeaveCrashPoints(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)
	expiredAt := now.Add(-time.Minute)

	seedExpired := func(t *testing.T, ms *memMigrationStore, proj *store.Project, st string) *store.ProjectWorkspaceMigration {
		t.Helper()
		mig := &store.ProjectWorkspaceMigration{
			ID:             uuid.New().String(),
			ProjectID:      proj.ID,
			FromMode:       string(store.SharingModeSharedPlain),
			ToMode:         string(store.SharingModeClonePerAgent),
			State:          st,
			Step:           st,
			GitRemote:      "https://github.com/org/repo.git",
			DefaultBranch:  "main",
			PreserveAs:     "orig-workspace",
			InitiatorID:    "user-1",
			LeaseOwner:     "crashed-hub:1",
			LeaseExpiresAt: &expiredAt,
		}
		if err := ms.CreateProjectWorkspaceMigration(ctx, mig); err != nil {
			t.Fatalf("seed migration: %v", err)
		}
		return mig
	}

	t.Run("crash in moving AFTER finalizeMovedDest removed localFinalizeMarker rolls forward preserving dest inodes", func(t *testing.T) {
		ms, proj, paths := setupFixture(t, true)
		if err := os.MkdirAll(filepath.Join(paths.Source, ".scion", "agents", "agent-1", "home"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(paths.Source, ".scion", "agents", "agent-1", "home", "note.txt"), []byte("agent-state"), 0o644); err != nil {
			t.Fatal(err)
		}

		// Complete the full Move (including finalizeMovedDest removing localFinalizeMarker).
		if moved, err := (OSMover{}).Move(ctx, paths); err != nil || !moved {
			t.Fatalf("Move: moved=%v err=%v", moved, err)
		}
		if _, err := os.Lstat(filepath.Join(paths.Source, localFinalizeMarker)); !os.IsNotExist(err) {
			t.Fatalf("expected localFinalizeMarker removed after Move, err=%v", err)
		}

		destScionIno := inodeOf(t, filepath.Join(paths.Dest, ".scion"))
		destAgentsIno := inodeOf(t, filepath.Join(paths.Dest, ".scion", "agents"))

		// Crash right between Move returning and updateOwned(committing): DB row is still moving.
		mig := seedExpired(t, ms, proj, store.WorkspaceMigrationStateMoving)
		svc := newTestService(ms, paths, nil)

		n, err := svc.Reconcile(ctx)
		if err != nil || n != 1 {
			t.Fatalf("Reconcile = (%d, %v), want (1, nil)", n, err)
		}
		got, _ := ms.GetProjectWorkspaceMigration(ctx, mig.ID)
		if got.State != store.WorkspaceMigrationStateCompleted {
			t.Fatalf("state = %q (err=%s: %s), want completed", got.State, got.ErrorCode, got.ErrorDetail)
		}
		// Source has copied metadata + moved agent dir, no finalize marker.
		if _, err := os.Stat(filepath.Join(paths.Source, ".scion", "settings.yaml")); err != nil {
			t.Fatalf("Source/.scion/settings.yaml missing: %v", err)
		}
		if data, err := os.ReadFile(filepath.Join(paths.Source, ".scion", "agents", "agent-1", "home", "note.txt")); err != nil || string(data) != "agent-state" {
			t.Fatalf("Source/.scion/agents/agent-1 state = (%q, %v), want (agent-state, nil)", data, err)
		}
		if _, err := os.Lstat(filepath.Join(paths.Source, localFinalizeMarker)); !os.IsNotExist(err) {
			t.Fatalf("localFinalizeMarker left behind after resume, err=%v", err)
		}
		// Dest/.scion and Dest/.scion/agents must remain untouched (same inodes) and agents empty.
		if gotIno := inodeOf(t, filepath.Join(paths.Dest, ".scion")); gotIno != destScionIno {
			t.Fatalf("Dest/.scion inode changed (%d -> %d); running container mount would detach", destScionIno, gotIno)
		}
		if gotIno := inodeOf(t, filepath.Join(paths.Dest, ".scion", "agents")); gotIno != destAgentsIno {
			t.Fatalf("Dest/.scion/agents inode changed (%d -> %d); running container mount would detach", destAgentsIno, gotIno)
		}
		entries, err := os.ReadDir(filepath.Join(paths.Dest, ".scion", "agents"))
		if err != nil || len(entries) != 0 {
			t.Fatalf("Dest/.scion/agents should be empty, got entries=%d err=%v", len(entries), err)
		}
	})

	t.Run("crash in moving mid-finalization with partial agents move and stale copy temp rolls forward", func(t *testing.T) {
		ms, proj, paths := setupFixture(t, true)
		for _, ag := range []string{"agent-1", "agent-2"} {
			if err := os.MkdirAll(filepath.Join(paths.Source, ".scion", "agents", ag), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(paths.Source, ".scion", "agents", ag, "state"), []byte(ag), 0o644); err != nil {
				t.Fatal(err)
			}
		}

		// Simulate rename + partial finalization crash:
		// Source has localFinalizeMarker, stale copy temp, and only agent-1 moved; agent-2 still in Dest.
		if err := os.MkdirAll(paths.SharedDirsParent, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(paths.Source, paths.Dest); err != nil {
			t.Fatal(err)
		}
		if err := ensureLocalSourceWithMarker(paths.Source); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(paths.Source, ".scion", "agents"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(paths.Source, ".scion", "settings.yaml"+copyTempSuffix), []byte("partial"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(
			filepath.Join(paths.Dest, ".scion", "agents", "agent-1"),
			filepath.Join(paths.Source, ".scion", "agents", "agent-1"),
		); err != nil {
			t.Fatal(err)
		}

		destScionIno := inodeOf(t, filepath.Join(paths.Dest, ".scion"))
		destAgentsIno := inodeOf(t, filepath.Join(paths.Dest, ".scion", "agents"))

		mig := seedExpired(t, ms, proj, store.WorkspaceMigrationStateMoving)
		svc := newTestService(ms, paths, nil)

		n, err := svc.Reconcile(ctx)
		if err != nil || n != 1 {
			t.Fatalf("Reconcile = (%d, %v), want (1, nil)", n, err)
		}
		got, _ := ms.GetProjectWorkspaceMigration(ctx, mig.ID)
		if got.State != store.WorkspaceMigrationStateCompleted {
			t.Fatalf("state = %q (err=%s: %s), want completed", got.State, got.ErrorCode, got.ErrorDetail)
		}
		for _, ag := range []string{"agent-1", "agent-2"} {
			if data, err := os.ReadFile(filepath.Join(paths.Source, ".scion", "agents", ag, "state")); err != nil || string(data) != ag {
				t.Fatalf("Source/.scion/agents/%s = (%q, %v), want (%q, nil)", ag, data, err, ag)
			}
		}
		if _, err := os.Lstat(filepath.Join(paths.Source, ".scion", "settings.yaml"+copyTempSuffix)); !os.IsNotExist(err) {
			t.Fatalf("stale copy temp should be cleaned, err=%v", err)
		}
		if _, err := os.Lstat(filepath.Join(paths.Source, localFinalizeMarker)); !os.IsNotExist(err) {
			t.Fatalf("localFinalizeMarker should be removed, err=%v", err)
		}
		if gotIno := inodeOf(t, filepath.Join(paths.Dest, ".scion")); gotIno != destScionIno {
			t.Fatalf("Dest/.scion inode changed (%d -> %d)", destScionIno, gotIno)
		}
		if gotIno := inodeOf(t, filepath.Join(paths.Dest, ".scion", "agents")); gotIno != destAgentsIno {
			t.Fatalf("Dest/.scion/agents inode changed (%d -> %d)", destAgentsIno, gotIno)
		}
		entries, err := os.ReadDir(filepath.Join(paths.Dest, ".scion", "agents"))
		if err != nil || len(entries) != 0 {
			t.Fatalf("Dest/.scion/agents should be empty, got entries=%d err=%v", len(entries), err)
		}
	})

	t.Run("crash in moving with regular .scion marker file and orphaned marker temp rolls forward", func(t *testing.T) {
		ms, proj, paths := setupFixture(t, true)
		// Replace .scion directory with a regular .scion marker file.
		if err := os.RemoveAll(filepath.Join(paths.Source, ".scion")); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(paths.Source, ".scion"), []byte("project: demo\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(paths.SharedDirsParent, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(paths.Source, paths.Dest); err != nil {
			t.Fatal(err)
		}
		if err := ensureLocalSourceWithMarker(paths.Source); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(paths.Source, ".scion"+copyTempSuffix), []byte("half"), 0o644); err != nil {
			t.Fatal(err)
		}

		mig := seedExpired(t, ms, proj, store.WorkspaceMigrationStateMoving)
		svc := newTestService(ms, paths, nil)

		n, err := svc.Reconcile(ctx)
		if err != nil || n != 1 {
			t.Fatalf("Reconcile = (%d, %v), want (1, nil)", n, err)
		}
		got, _ := ms.GetProjectWorkspaceMigration(ctx, mig.ID)
		if got.State != store.WorkspaceMigrationStateCompleted {
			t.Fatalf("state = %q (err=%s: %s), want completed", got.State, got.ErrorCode, got.ErrorDetail)
		}
		for _, p := range []string{filepath.Join(paths.Source, ".scion"), filepath.Join(paths.Dest, ".scion")} {
			data, err := os.ReadFile(p)
			if err != nil || string(data) != "project: demo\n" {
				t.Fatalf("%s = (%q, %v), want (project: demo\\n, nil)", p, data, err)
			}
		}
		if _, err := os.Lstat(filepath.Join(paths.Source, ".scion"+copyTempSuffix)); !os.IsNotExist(err) {
			t.Fatalf("orphaned marker temp should be removed, err=%v", err)
		}
		if _, err := os.Lstat(filepath.Join(paths.Source, localFinalizeMarker)); !os.IsNotExist(err) {
			t.Fatalf("localFinalizeMarker should be removed, err=%v", err)
		}
	})

	t.Run("crash in rolling_back partway through restoring agents children completes rollback", func(t *testing.T) {
		ms, proj, paths := setupFixture(t, true)
		for _, ag := range []string{"agent-1", "agent-2"} {
			if err := os.MkdirAll(filepath.Join(paths.Source, ".scion", "agents", ag), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(paths.Source, ".scion", "agents", ag, "state"), []byte(ag), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := (OSMover{}).Move(ctx, paths); err != nil {
			t.Fatalf("Move: %v", err)
		}
		// Simulate partial rollback: agent-1 moved back to Dest, agent-2 still in Source.
		if err := os.Rename(
			filepath.Join(paths.Source, ".scion", "agents", "agent-1"),
			filepath.Join(paths.Dest, ".scion", "agents", "agent-1"),
		); err != nil {
			t.Fatal(err)
		}

		mig := seedExpired(t, ms, proj, store.WorkspaceMigrationStateRollingBack)
		svc := newTestService(ms, paths, nil)

		n, err := svc.Reconcile(ctx)
		if err != nil || n != 1 {
			t.Fatalf("Reconcile = (%d, %v), want (1, nil)", n, err)
		}
		got, _ := ms.GetProjectWorkspaceMigration(ctx, mig.ID)
		if got.State != store.WorkspaceMigrationStateFailed {
			t.Fatalf("state = %q (err=%s: %s), want failed", got.State, got.ErrorCode, got.ErrorDetail)
		}
		if _, err := os.Stat(paths.Dest); !os.IsNotExist(err) {
			t.Fatalf("Dest should be gone after rollback, err=%v", err)
		}
		if _, err := os.Stat(filepath.Join(paths.Source, "hello.txt")); err != nil {
			t.Fatalf("Source/hello.txt missing after rollback: %v", err)
		}
		for _, ag := range []string{"agent-1", "agent-2"} {
			if data, err := os.ReadFile(filepath.Join(paths.Source, ".scion", "agents", ag, "state")); err != nil || string(data) != ag {
				t.Fatalf("restored Source/.scion/agents/%s = (%q, %v), want (%q, nil)", ag, data, err, ag)
			}
		}
	})

	t.Run("crash in rolling_back after RemoveAll(source/.scion) before Remove(source) completes rollback", func(t *testing.T) {
		ms, proj, paths := setupFixture(t, true)
		if _, err := (OSMover{}).Move(ctx, paths); err != nil {
			t.Fatalf("Move: %v", err)
		}
		if err := os.RemoveAll(filepath.Join(paths.Source, ".scion")); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(paths.Source, localFinalizeMarker), nil, 0o600); err != nil {
			t.Fatal(err)
		}

		mig := seedExpired(t, ms, proj, store.WorkspaceMigrationStateRollingBack)
		svc := newTestService(ms, paths, nil)

		n, err := svc.Reconcile(ctx)
		if err != nil || n != 1 {
			t.Fatalf("Reconcile = (%d, %v), want (1, nil)", n, err)
		}
		got, _ := ms.GetProjectWorkspaceMigration(ctx, mig.ID)
		if got.State != store.WorkspaceMigrationStateFailed {
			t.Fatalf("state = %q (err=%s: %s), want failed", got.State, got.ErrorCode, got.ErrorDetail)
		}
		if _, err := os.Stat(paths.Dest); !os.IsNotExist(err) {
			t.Fatalf("Dest should be gone after rollback, err=%v", err)
		}
		if _, err := os.Stat(filepath.Join(paths.Source, "hello.txt")); err != nil {
			t.Fatalf("Source/hello.txt missing after rollback: %v", err)
		}
		if _, err := os.Stat(filepath.Join(paths.Source, ".scion", "settings.yaml")); err != nil {
			t.Fatalf("Source/.scion/settings.yaml missing after rollback: %v", err)
		}
		if _, err := os.Lstat(filepath.Join(paths.Source, localFinalizeMarker)); !os.IsNotExist(err) {
			t.Fatalf("localFinalizeMarker should not exist after rollback, err=%v", err)
		}
	})

	t.Run("FinalizeMove fails closed when Dest is missing or Source has unexpected entries", func(t *testing.T) {
		_, _, paths := setupFixture(t, true)
		// Not started: Dest missing -> FinalizeMove must fail and NOT rename Source.
		if err := (OSMover{}).FinalizeMove(ctx, paths); err == nil {
			t.Fatal("expected FinalizeMove error when Dest is missing")
		}
		if _, err := os.Stat(filepath.Join(paths.Source, "hello.txt")); err != nil {
			t.Fatalf("Source was mutated when Dest was missing: %v", err)
		}
		if _, err := os.Stat(paths.Dest); !os.IsNotExist(err) {
			t.Fatalf("Dest should not have been created by FinalizeMove, err=%v", err)
		}

		// Both exist and Source has user file -> FinalizeMove must fail closed.
		if err := os.MkdirAll(paths.Dest, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := (OSMover{}).FinalizeMove(ctx, paths); err == nil {
			t.Fatal("expected FinalizeMove error when Source has unexpected entries")
		}
	})
}

// renewInterceptStore wraps memMigrationStore to inject custom behavior on
// RenewProjectWorkspaceMigrationLease.
type renewInterceptStore struct {
	*memMigrationStore
	renewFn func(ctx context.Context, id, leaseOwner string, expiresAt time.Time) (bool, error)
}

func (r *renewInterceptStore) RenewProjectWorkspaceMigrationLease(ctx context.Context, id, leaseOwner string, expiresAt time.Time) (bool, error) {
	if r.renewFn != nil {
		return r.renewFn(ctx, id, leaseOwner, expiresAt)
	}
	return r.memMigrationStore.RenewProjectWorkspaceMigrationLease(ctx, id, leaseOwner, expiresAt)
}

// countingMover wraps a Mover and counts Move, FinalizeMove, and Rollback calls.
type countingMover struct {
	Mover
	moveCalls     atomic.Int32
	finalizeCalls atomic.Int32
	rollbackCalls atomic.Int32
}

func (c *countingMover) Move(ctx context.Context, paths Paths) (bool, error) {
	c.moveCalls.Add(1)
	return c.Mover.Move(ctx, paths)
}

func (c *countingMover) FinalizeMove(ctx context.Context, paths Paths) error {
	c.finalizeCalls.Add(1)
	return c.Mover.FinalizeMove(ctx, paths)
}

func (c *countingMover) Rollback(ctx context.Context, paths Paths) error {
	c.rollbackCalls.Add(1)
	return c.Mover.Rollback(ctx, paths)
}

type slowReincarnator struct {
	delay time.Duration
	calls atomic.Int32
}

func (r *slowReincarnator) ReincarnateAgent(ctx context.Context, ag store.Agent, _ string) ReincarnateResult {
	r.calls.Add(1)
	select {
	case <-time.After(r.delay):
		return ReincarnateResult{
			ReincarnationID: "reinc-" + ag.ID,
			Outcome:         store.WorkspaceMigrationReincarnationOutcomeCompleted,
		}
	case <-ctx.Done():
		return ReincarnateResult{
			Outcome: store.WorkspaceMigrationReincarnationOutcomeFailed,
			Detail:  ctx.Err().Error(),
		}
	}
}

func TestWithLeaseRenewal_LocalDeadlineCancellation(t *testing.T) {
	t.Run("cancels workCtx when local deadline elapses during continuous renewal errors", func(t *testing.T) {
		ms := newMemStore()
		var renewCalls atomic.Int32
		wrapped := &renewInterceptStore{
			memMigrationStore: ms,
			renewFn: func(_ context.Context, _, _ string, _ time.Time) (bool, error) {
				renewCalls.Add(1)
				return false, errors.New("db unavailable")
			},
		}
		svc := NewService(Deps{
			Migrations:         wrapped,
			LeaseTTL:           90 * time.Millisecond,
			LeaseRenewInterval: 25 * time.Millisecond,
		})
		exp := time.Now().UTC().Add(90 * time.Millisecond)
		workCtx, stop := svc.withLeaseRenewal(context.Background(), "mig-1", "owner-1", &exp)
		defer stop()

		select {
		case <-workCtx.Done():
		case <-time.After(2 * time.Second):
			t.Fatal("workCtx was not cancelled after local lease deadline elapsed during renewal errors")
		}
		if renewCalls.Load() == 0 {
			t.Fatal("expected at least one renewal attempt before deadline expiry")
		}
	})

	t.Run("multi-tick successful renewals extend local deadline before subsequent errors cancel", func(t *testing.T) {
		ms := newMemStore()
		var calls atomic.Int32
		wrapped := &renewInterceptStore{
			memMigrationStore: ms,
			renewFn: func(_ context.Context, _, _ string, _ time.Time) (bool, error) {
				n := calls.Add(1)
				if n <= 3 {
					return true, nil
				}
				return false, errors.New("db partition")
			},
		}
		svc := NewService(Deps{
			Migrations:         wrapped,
			LeaseTTL:           120 * time.Millisecond,
			LeaseRenewInterval: 30 * time.Millisecond,
		})
		start := time.Now().UTC()
		exp := start.Add(120 * time.Millisecond)
		workCtx, stop := svc.withLeaseRenewal(context.Background(), "mig-2", "owner-2", &exp)
		defer stop()

		select {
		case <-workCtx.Done():
		case <-time.After(3 * time.Second):
			t.Fatal("workCtx was not cancelled after renewals began failing")
		}
		elapsed := time.Since(start)
		if calls.Load() < 4 {
			t.Fatalf("expected >= 4 renewal ticks (3 successes + error), got %d", calls.Load())
		}
		// 3 successful renewals at ~30ms intervals push the deadline well past
		// the initial 120ms TTL.
		if elapsed < 150*time.Millisecond {
			t.Fatalf("workCtx cancelled too early (%v); successful renewals should have extended deadline", elapsed)
		}
	})

	t.Run("cancels workCtx when a renewal call hangs past remaining local deadline", func(t *testing.T) {
		ms := newMemStore()
		wrapped := &renewInterceptStore{
			memMigrationStore: ms,
			renewFn: func(ctx context.Context, _, _ string, _ time.Time) (bool, error) {
				<-ctx.Done()
				return false, ctx.Err()
			},
		}
		svc := NewService(Deps{
			Migrations:         wrapped,
			LeaseTTL:           90 * time.Millisecond,
			LeaseRenewInterval: 20 * time.Millisecond,
		})
		exp := time.Now().UTC().Add(90 * time.Millisecond)
		workCtx, stop := svc.withLeaseRenewal(context.Background(), "mig-3", "owner-3", &exp)
		defer stop()

		select {
		case <-workCtx.Done():
		case <-time.After(2 * time.Second):
			t.Fatal("workCtx was not cancelled when renewal hung past local deadline")
		}
	})

	t.Run("already-expired initialExpiry cancels workCtx immediately", func(t *testing.T) {
		ms := newMemStore()
		svc := NewService(Deps{Migrations: ms})
		past := time.Now().UTC().Add(-time.Second)
		workCtx, stop := svc.withLeaseRenewal(context.Background(), "mig-4", "owner-4", &past)
		defer stop()
		if workCtx.Err() == nil {
			t.Fatal("expected workCtx to be immediately cancelled for expired initialExpiry")
		}
	})
}

func TestLeaseReverifyInsideProvisionLock_BlocksStaleDiskMutations(t *testing.T) {
	ctx := context.Background()

	t.Run("execute moveFn aborts before Move when lease is lost before lock entry", func(t *testing.T) {
		ms, proj, paths := setupFixture(t, false)
		cm := &countingMover{Mover: OSMover{}}
		svc := NewService(Deps{
			Projects:   ms,
			Agents:     ms,
			Migrations: ms,
			ResolvePaths: func(_ context.Context, _ *store.Project, _ string) (Paths, error) {
				return paths, nil
			},
			WithProvisionLock: func(lockCtx context.Context, _ *store.Project, fn func(context.Context) error) error {
				// Simulate another replica taking over the lease while waiting
				// for the provision lock.
				ms.mu.Lock()
				for _, m := range ms.migrations {
					m.LeaseOwner = "other-replica"
				}
				ms.mu.Unlock()
				return fn(lockCtx)
			},
			Mover:         cm,
			SyncExecution: true,
		})

		res, err := svc.Start(ctx, proj, "user-1", Request{
			TargetMode:    string(store.SharingModeClonePerAgent),
			GitRemote:     "https://github.com/org/repo",
			DefaultBranch: "main",
			PreserveAs:    DefaultPreserveAs,
		})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		if cm.moveCalls.Load() != 0 {
			t.Fatalf("expected 0 Move calls after lease loss, got %d", cm.moveCalls.Load())
		}
		if _, err := os.Stat(filepath.Join(paths.Source, "hello.txt")); err != nil {
			t.Fatalf("source workspace should be untouched: %v", err)
		}
		if _, err := os.Stat(paths.Dest); !os.IsNotExist(err) {
			t.Fatalf("dest should not exist: err=%v", err)
		}
		got, _ := ms.GetProjectWorkspaceMigration(ctx, res.Migration.ID)
		if got.LeaseOwner != "other-replica" || got.State != store.WorkspaceMigrationStateMoving {
			t.Fatalf("stale worker clobbered migration row: state=%q owner=%q", got.State, got.LeaseOwner)
		}
	})

	t.Run("rollback rbFn aborts before Rollback when lease is lost before lock entry", func(t *testing.T) {
		ms, proj, paths := setupFixture(t, false)
		if _, err := (OSMover{}).Move(ctx, paths); err != nil {
			t.Fatalf("Move: %v", err)
		}
		now := time.Now().UTC().Truncate(time.Microsecond)
		liveExp := now.Add(time.Minute)
		mig := &store.ProjectWorkspaceMigration{
			ID:             uuid.New().String(),
			ProjectID:      proj.ID,
			FromMode:       string(store.SharingModeSharedPlain),
			ToMode:         string(store.SharingModeClonePerAgent),
			GitRemote:      "https://github.com/org/repo",
			DefaultBranch:  "main",
			PreserveAs:     DefaultPreserveAs,
			State:          store.WorkspaceMigrationStateCommitting,
			Step:           store.WorkspaceMigrationStateCommitting,
			LeaseOwner:     "worker-a",
			LeaseExpiresAt: &liveExp,
		}
		if err := ms.CreateProjectWorkspaceMigration(ctx, mig); err != nil {
			t.Fatalf("CreateProjectWorkspaceMigration: %v", err)
		}
		cm := &countingMover{Mover: OSMover{}}
		svc := NewService(Deps{
			Projects:   ms,
			Agents:     ms,
			Migrations: ms,
			ResolvePaths: func(_ context.Context, _ *store.Project, _ string) (Paths, error) {
				return paths, nil
			},
			WithProvisionLock: func(lockCtx context.Context, _ *store.Project, fn func(context.Context) error) error {
				ms.mu.Lock()
				ms.migrations[mig.ID].LeaseOwner = "other-replica"
				ms.mu.Unlock()
				return fn(lockCtx)
			},
			Mover:         cm,
			SyncExecution: true,
		})

		svc.rollback(ctx, proj, mig, paths, "commit_failed", errors.New("boom"))
		if cm.rollbackCalls.Load() != 0 {
			t.Fatalf("expected 0 Rollback calls after lease loss, got %d", cm.rollbackCalls.Load())
		}
		if _, err := os.Stat(filepath.Join(paths.Dest, "hello.txt")); err != nil {
			t.Fatalf("dest should remain untouched after aborted rollback: %v", err)
		}
		got, _ := ms.GetProjectWorkspaceMigration(ctx, mig.ID)
		if got.State != store.WorkspaceMigrationStateRollingBack || got.LeaseOwner != "other-replica" {
			t.Fatalf("stale rollback clobbered row: state=%q owner=%q", got.State, got.LeaseOwner)
		}
	})

	t.Run("resume finalizeFn aborts before FinalizeMove when lease is lost before lock entry", func(t *testing.T) {
		ms, proj, paths := setupFixture(t, true)
		if _, err := (OSMover{}).Move(ctx, paths); err != nil {
			t.Fatalf("Move: %v", err)
		}
		now := time.Now().UTC().Truncate(time.Microsecond)
		expiredAt := now.Add(-time.Minute)
		mig := &store.ProjectWorkspaceMigration{
			ID:             uuid.New().String(),
			ProjectID:      proj.ID,
			FromMode:       string(store.SharingModeSharedPlain),
			ToMode:         string(store.SharingModeClonePerAgent),
			GitRemote:      "https://github.com/org/repo",
			DefaultBranch:  "main",
			PreserveAs:     DefaultPreserveAs,
			State:          store.WorkspaceMigrationStateMoving,
			Step:           store.WorkspaceMigrationStateMoving,
			LeaseOwner:     "crashed-hub",
			LeaseExpiresAt: &expiredAt,
		}
		if err := ms.CreateProjectWorkspaceMigration(ctx, mig); err != nil {
			t.Fatalf("CreateProjectWorkspaceMigration: %v", err)
		}
		cm := &countingMover{Mover: OSMover{}}
		svc := NewService(Deps{
			Projects:   ms,
			Agents:     ms,
			Migrations: ms,
			ResolvePaths: func(_ context.Context, _ *store.Project, _ string) (Paths, error) {
				return paths, nil
			},
			WithProvisionLock: func(lockCtx context.Context, _ *store.Project, fn func(context.Context) error) error {
				ms.mu.Lock()
				ms.migrations[mig.ID].LeaseOwner = "other-replica"
				ms.mu.Unlock()
				return fn(lockCtx)
			},
			Mover:         cm,
			SyncExecution: true,
		})

		if _, err := svc.Reconcile(ctx); err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
		if cm.finalizeCalls.Load() != 0 {
			t.Fatalf("expected 0 FinalizeMove calls after lease loss, got %d", cm.finalizeCalls.Load())
		}
		if cm.rollbackCalls.Load() != 0 {
			t.Fatalf("expected 0 Rollback calls after lease loss, got %d", cm.rollbackCalls.Load())
		}
		got, _ := ms.GetProjectWorkspaceMigration(ctx, mig.ID)
		if got.State != store.WorkspaceMigrationStateMoving || got.LeaseOwner != "other-replica" {
			t.Fatalf("stale resume clobbered row: state=%q owner=%q", got.State, got.LeaseOwner)
		}
	})
}

func TestReconcile_PerRowTimeoutPreventsHeadOfLineBlocking(t *testing.T) {
	ctx := context.Background()
	ms, proj1, paths1 := setupFixture(t, false)
	// Move proj1 on disk so resume enters WithProvisionLock (moving + MoveStateCompleted).
	if _, err := (OSMover{}).Move(ctx, paths1); err != nil {
		t.Fatalf("Move proj1: %v", err)
	}

	root2 := t.TempDir()
	proj2 := &store.Project{
		ID:     uuid.New().String(),
		Name:   "Second Project",
		Slug:   "second-proj",
		Labels: map[string]string{store.LabelProjectOrigin: store.ProjectOriginHub},
	}
	ms.projects[proj2.ID] = proj2
	paths2 := Paths{
		Source:           filepath.Join(root2, "workspace"),
		Dest:             filepath.Join(root2, "shared-dirs", DefaultPreserveAs),
		SharedDirsParent: filepath.Join(root2, "shared-dirs"),
	}
	if err := os.MkdirAll(paths2.Source, 0o755); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC().Truncate(time.Microsecond)
	expiredAt := now.Add(-time.Minute)
	mig1 := &store.ProjectWorkspaceMigration{
		ID:             uuid.New().String(),
		ProjectID:      proj1.ID,
		FromMode:       string(store.SharingModeSharedPlain),
		ToMode:         string(store.SharingModeClonePerAgent),
		GitRemote:      "https://github.com/org/repo1",
		DefaultBranch:  "main",
		PreserveAs:     DefaultPreserveAs,
		State:          store.WorkspaceMigrationStateMoving,
		Step:           store.WorkspaceMigrationStateMoving,
		LeaseOwner:     "crashed-1",
		LeaseExpiresAt: &expiredAt,
	}
	mig2 := &store.ProjectWorkspaceMigration{
		ID:             uuid.New().String(),
		ProjectID:      proj2.ID,
		FromMode:       string(store.SharingModeSharedPlain),
		ToMode:         string(store.SharingModeClonePerAgent),
		GitRemote:      "https://github.com/org/repo2",
		DefaultBranch:  "main",
		PreserveAs:     DefaultPreserveAs,
		State:          store.WorkspaceMigrationStateClaimed,
		Step:           store.WorkspaceMigrationStateClaimed,
		LeaseOwner:     "crashed-2",
		LeaseExpiresAt: &expiredAt,
	}
	if err := ms.CreateProjectWorkspaceMigration(ctx, mig1); err != nil {
		t.Fatal(err)
	}
	if err := ms.CreateProjectWorkspaceMigration(ctx, mig2); err != nil {
		t.Fatal(err)
	}

	svc := NewService(Deps{
		Projects:   ms,
		Agents:     ms,
		Migrations: ms,
		ResolvePaths: func(_ context.Context, p *store.Project, _ string) (Paths, error) {
			if p.ID == proj1.ID {
				return paths1, nil
			}
			return paths2, nil
		},
		WithProvisionLock: func(lockCtx context.Context, p *store.Project, fn func(context.Context) error) error {
			if p.ID == proj1.ID {
				// Stall row 1 until its per-row context times out.
				<-lockCtx.Done()
				return lockCtx.Err()
			}
			return fn(lockCtx)
		},
		ReconcileRowTimeout: 80 * time.Millisecond,
	})

	processed, err := svc.Reconcile(ctx)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if processed != 2 {
		t.Fatalf("processed = %d, want 2", processed)
	}
	got2, _ := ms.GetProjectWorkspaceMigration(ctx, mig2.ID)
	if got2.State != store.WorkspaceMigrationStateFailed || got2.ErrorCode != "lease_expired" {
		t.Fatalf("row 2 was starved by stalled row 1: state=%q code=%q", got2.State, got2.ErrorCode)
	}
}

func TestReconcile_RespectsBatchLimit(t *testing.T) {
	ctx := context.Background()
	ms := newMemStore()
	now := time.Now().UTC().Truncate(time.Microsecond)
	expiredAt := now.Add(-time.Minute)

	for i := range 3 {
		proj := &store.Project{
			ID:     uuid.New().String(),
			Name:   "Batch Proj",
			Slug:   uuid.New().String(),
			Labels: map[string]string{store.LabelProjectOrigin: store.ProjectOriginHub},
		}
		ms.projects[proj.ID] = proj
		mig := &store.ProjectWorkspaceMigration{
			ID:             uuid.New().String(),
			ProjectID:      proj.ID,
			FromMode:       string(store.SharingModeSharedPlain),
			ToMode:         string(store.SharingModeClonePerAgent),
			GitRemote:      "https://github.com/org/repo",
			DefaultBranch:  "main",
			PreserveAs:     DefaultPreserveAs,
			State:          store.WorkspaceMigrationStateClaimed,
			Step:           store.WorkspaceMigrationStateClaimed,
			LeaseOwner:     "crashed",
			LeaseExpiresAt: &expiredAt,
			CreatedAt:      now.Add(time.Duration(i) * time.Second),
		}
		if err := ms.CreateProjectWorkspaceMigration(ctx, mig); err != nil {
			t.Fatal(err)
		}
	}

	svc := NewService(Deps{
		Projects:            ms,
		Agents:              ms,
		Migrations:          ms,
		ReconcileBatchLimit: 2,
	})

	n1, err := svc.Reconcile(ctx)
	if err != nil || n1 != 2 {
		t.Fatalf("first Reconcile = (%d, %v), want (2, nil)", n1, err)
	}
	n2, err := svc.Reconcile(ctx)
	if err != nil || n2 != 1 {
		t.Fatalf("second Reconcile = (%d, %v), want (1, nil)", n2, err)
	}
}

func TestExecute_PreCommitTimeoutBoundsMoveWithoutCancellingReincarnation(t *testing.T) {
	ctx := context.Background()

	t.Run("stalled pre-commit phase is cancelled by ExecutePreCommitTimeout", func(t *testing.T) {
		ms, proj, paths := setupFixture(t, false)
		lockEntered := make(chan struct{})
		svc := NewService(Deps{
			Projects:   ms,
			Agents:     ms,
			Migrations: ms,
			ResolvePaths: func(_ context.Context, _ *store.Project, _ string) (Paths, error) {
				return paths, nil
			},
			WithProvisionLock: func(lockCtx context.Context, _ *store.Project, _ func(context.Context) error) error {
				close(lockEntered)
				<-lockCtx.Done()
				return lockCtx.Err()
			},
			ExecutePreCommitTimeout: 80 * time.Millisecond,
			SyncExecution:           false,
		})

		if _, err := svc.Start(ctx, proj, "user-1", Request{
			TargetMode:    string(store.SharingModeClonePerAgent),
			GitRemote:     "https://github.com/org/repo",
			DefaultBranch: "main",
			PreserveAs:    DefaultPreserveAs,
		}); err != nil {
			t.Fatalf("Start: %v", err)
		}

		select {
		case <-lockEntered:
		case <-time.After(2 * time.Second):
			t.Fatal("worker did not enter WithProvisionLock")
		}

		// Shutdown must complete promptly once ExecutePreCommitTimeout cancels
		// the stalled pre-commit worker.
		shutCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		if err := svc.Shutdown(shutCtx); err != nil {
			t.Fatalf("Shutdown timed out — pre-commit worker was not bounded by ExecutePreCommitTimeout: %v", err)
		}
	})

	t.Run("post-commit batch reincarnation is not cancelled by ExecutePreCommitTimeout", func(t *testing.T) {
		ms, proj, paths := setupFixture(t, false)
		ag := store.Agent{
			ID:        uuid.New().String(),
			Slug:      "agent-slow",
			ProjectID: proj.ID,
			Phase:     "running",
			Runtime:   "kubernetes",
			StartedAt: time.Now().UTC().Add(-time.Hour),
		}
		ms.agents[ag.ID] = &ag
		reinc := &slowReincarnator{delay: 180 * time.Millisecond}

		svc := NewService(Deps{
			Projects:   ms,
			Agents:     ms,
			Migrations: ms,
			ResolvePaths: func(_ context.Context, _ *store.Project, _ string) (Paths, error) {
				return paths, nil
			},
			Reincarnator:             reinc,
			SupportedRunningRuntimes: map[string]bool{"kubernetes": true},
			ExecutePreCommitTimeout:  80 * time.Millisecond,
			SyncExecution:            true,
		})

		res, err := svc.Start(ctx, proj, "user-1", Request{
			TargetMode:    string(store.SharingModeClonePerAgent),
			GitRemote:     "https://github.com/org/repo",
			DefaultBranch: "main",
			PreserveAs:    DefaultPreserveAs,
			Reincarnate:   ReincarnateScopeRunning,
		})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		if reinc.calls.Load() != 1 {
			t.Fatalf("reincarnator calls = %d, want 1", reinc.calls.Load())
		}
		if res.Migration.State != store.WorkspaceMigrationStateCompleted {
			t.Fatalf("state = %q (err=%s: %s), want completed (reincarnation should outlive ExecutePreCommitTimeout)",
				res.Migration.State, res.Migration.ErrorCode, res.Migration.ErrorDetail)
		}
	})

	t.Run("stalled post-commit batch reincarnation is bounded by ReincarnateBatchTimeout", func(t *testing.T) {
		ms, proj, paths := setupFixture(t, false)
		ag := store.Agent{
			ID:        uuid.New().String(),
			Slug:      "agent-stuck",
			ProjectID: proj.ID,
			Phase:     "running",
			Runtime:   "kubernetes",
			StartedAt: time.Now().UTC().Add(-time.Hour),
		}
		ms.agents[ag.ID] = &ag
		reinc := &slowReincarnator{delay: 5 * time.Second}

		svc := NewService(Deps{
			Projects:   ms,
			Agents:     ms,
			Migrations: ms,
			ResolvePaths: func(_ context.Context, _ *store.Project, _ string) (Paths, error) {
				return paths, nil
			},
			Reincarnator:             reinc,
			SupportedRunningRuntimes: map[string]bool{"kubernetes": true},
			ExecutePreCommitTimeout:  5 * time.Second,
			ReincarnateBatchTimeout:  80 * time.Millisecond,
			SyncExecution:            false,
		})

		if _, err := svc.Start(ctx, proj, "user-1", Request{
			TargetMode:    string(store.SharingModeClonePerAgent),
			GitRemote:     "https://github.com/org/repo",
			DefaultBranch: "main",
			PreserveAs:    DefaultPreserveAs,
			Reincarnate:   ReincarnateScopeRunning,
		}); err != nil {
			t.Fatalf("Start: %v", err)
		}

		shutCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		if err := svc.Shutdown(shutCtx); err != nil {
			t.Fatalf("Shutdown timed out — post-commit batch reincarnation was not bounded by ReincarnateBatchTimeout: %v", err)
		}
		if reinc.calls.Load() != 1 {
			t.Fatalf("reincarnator calls = %d, want 1", reinc.calls.Load())
		}
	})
}
