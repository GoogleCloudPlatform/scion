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

package appbinding

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/appsnapshot"
	"github.com/GoogleCloudPlatform/scion/pkg/projectbundle"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type fakeGCStore struct {
	snapshots map[string]*store.AppSnapshot
	bindings  map[string]*store.ProjectAppBinding
	agents    []store.Agent
}

func newFakeGCStore() *fakeGCStore {
	return &fakeGCStore{
		snapshots: make(map[string]*store.AppSnapshot),
		bindings:  make(map[string]*store.ProjectAppBinding),
	}
}

func (f *fakeGCStore) EnsureAppSnapshot(_ context.Context, snap *store.AppSnapshot) (*store.AppSnapshot, error) {
	if existing, ok := f.snapshots[snap.Digest]; ok {
		return existing, nil
	}
	cp := *snap
	f.snapshots[snap.Digest] = &cp
	return &cp, nil
}

func (f *fakeGCStore) GetAppSnapshot(_ context.Context, digest string) (*store.AppSnapshot, error) {
	s, ok := f.snapshots[digest]
	if !ok {
		return nil, store.ErrNotFound
	}
	return s, nil
}

func (f *fakeGCStore) ListAppSnapshots(_ context.Context) ([]*store.AppSnapshot, error) {
	out := make([]*store.AppSnapshot, 0, len(f.snapshots))
	for _, s := range f.snapshots {
		out = append(out, s)
	}
	return out, nil
}

func (f *fakeGCStore) DeleteAppSnapshot(_ context.Context, digest string) error {
	if _, ok := f.snapshots[digest]; !ok {
		return store.ErrNotFound
	}
	delete(f.snapshots, digest)
	return nil
}

func (f *fakeGCStore) CreateProjectAppBinding(_ context.Context, b *store.ProjectAppBinding) (*store.ProjectAppBinding, error) {
	cp := *b
	f.bindings[b.ProjectID] = &cp
	return &cp, nil
}

func (f *fakeGCStore) GetProjectAppBinding(_ context.Context, projectID string) (*store.ProjectAppBinding, error) {
	b, ok := f.bindings[projectID]
	if !ok {
		return nil, store.ErrNotFound
	}
	return b, nil
}

func (f *fakeGCStore) ListProjectAppBindings(_ context.Context) ([]*store.ProjectAppBinding, error) {
	out := make([]*store.ProjectAppBinding, 0, len(f.bindings))
	for _, b := range f.bindings {
		out = append(out, b)
	}
	return out, nil
}

func (f *fakeGCStore) UpdateProjectAppBindingCAS(_ context.Context, b *store.ProjectAppBinding, expectedRevision int64) (*store.ProjectAppBinding, error) {
	existing, ok := f.bindings[b.ProjectID]
	if !ok {
		return nil, store.ErrNotFound
	}
	if existing.Revision != expectedRevision {
		return nil, store.ErrRevisionConflict
	}
	cp := *b
	cp.Revision = expectedRevision + 1
	f.bindings[b.ProjectID] = &cp
	return &cp, nil
}

func (f *fakeGCStore) SetProjectAppResourceProvenance(_ context.Context, _ string, _ []store.AppResourceProvenance) error {
	return nil
}

func (f *fakeGCStore) DetachProjectApp(_ context.Context, projectID string, expectedRevision int64) error {
	existing, ok := f.bindings[projectID]
	if !ok {
		return store.ErrNotFound
	}
	if expectedRevision > 0 && existing.Revision != expectedRevision {
		return store.ErrRevisionConflict
	}
	delete(f.bindings, projectID)
	return nil
}

func (f *fakeGCStore) DeleteProjectAppBinding(_ context.Context, projectID string) error {
	delete(f.bindings, projectID)
	return nil
}

func (f *fakeGCStore) ListAgents(_ context.Context, _ store.AgentFilter, _ store.ListOptions) (*store.ListResult[store.Agent], error) {
	return &store.ListResult[store.Agent]{Items: f.agents}, nil
}

func buildAndPersistGCApp(
	t *testing.T,
	svc *Service,
	st *fakeGCStore,
	name string,
	content string,
	createdAt time.Time,
) *appsnapshot.BuildResult {
	t.Helper()
	srcDir := t.TempDir()
	mustWrite := func(rel, data string, mode os.FileMode) {
		full := filepath.Join(srcDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(data), mode); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite("scion-project.yaml", "apiVersion: scion.dev/v1alpha2\nkind: ProjectTemplateBundle\nmetadata:\n  name: "+name+"\n  version: 0.1.0\napplication:\n  mountName: "+name+"\n", 0o644)
	mustWrite("bin/run", "#!/bin/sh\necho "+content+"\n", 0o755)
	mustWrite("files/shared.txt", "shared-across-snapshots\n", 0o644)

	bundle, idx, err := projectbundle.ReadSourceDir(srcDir, projectbundle.DefaultSourceLimits())
	if err != nil {
		t.Fatalf("ReadSourceDir: %v", err)
	}
	defer func() { _ = bundle.Close() }()

	res, err := svc.PlanSnapshot(bundle, idx)
	if err != nil {
		t.Fatalf("PlanSnapshot: %v", err)
	}
	if err := svc.PersistSnapshot(context.Background(), bundle, res, "https://github.com/org/"+name, "deadbeef"); err != nil {
		t.Fatalf("PersistSnapshot: %v", err)
	}
	st.snapshots[res.Digest].CreatedAt = createdAt
	return res
}

// TestCollectGarbage_AC11_RootsGraceAndM2Cleanup verifies AC-11:
//   - Snapshots pinned by a running agent's AppliedConfig.AppDigest, by a
//     binding's current Digest, or by a binding's History are NEVER deleted.
//   - Unrooted snapshots younger than 24h are kept.
//   - Unrooted snapshots older than 24h have their DB row, manifest, unique
//     blobs, and M2 shared-root tree deleted, while shared blobs stay intact.
func TestCollectGarbage_AC11_RootsGraceAndM2Cleanup(t *testing.T) {
	ctx := context.Background()
	storRoot := t.TempDir()
	stor, err := storage.NewLocal(storage.Config{LocalPath: storRoot})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	sharedRoot := t.TempDir()
	t.Cleanup(func() { _ = makeTreeWritable(sharedRoot) })

	st := newFakeGCStore()
	svc := NewService(st, stor, "hub-gc").WithSharedRoot(sharedRoot, "projects")

	now := time.Now().UTC()
	oldTime := now.Add(-48 * time.Hour)
	youngTime := now.Add(-2 * time.Hour)

	snapCurrent := buildAndPersistGCApp(t, svc, st, "app-cur", "current", oldTime)
	snapHistory := buildAndPersistGCApp(t, svc, st, "app-hist", "history", oldTime)
	snapPinnedAgent := buildAndPersistGCApp(t, svc, st, "app-agent", "pinned-by-agent", oldTime)
	snapYoung := buildAndPersistGCApp(t, svc, st, "app-young", "young-unrooted", youngTime)
	snapGarbage := buildAndPersistGCApp(t, svc, st, "app-old", "garbage-old", oldTime)

	// Backdate blob file mtimes for snapGarbage so the local storage provider
	// reports them as older than the 24h grace period.
	for _, e := range snapGarbage.Manifest.Entries {
		blobDisk := filepath.Join(storRoot, filepath.FromSlash(appsnapshot.BlobStoragePath("hub-gc", e.SHA256)))
		_ = os.Chtimes(blobDisk, oldTime, oldTime)
	}

	// Root 1 & 2: project binding current digest + history entry.
	_, _ = st.CreateProjectAppBinding(ctx, &store.ProjectAppBinding{
		ProjectID: "proj-1",
		Digest:    snapCurrent.Digest,
		History: []store.AppBindingHistoryEntry{
			{Digest: snapHistory.Digest, Commit: "1111"},
		},
	})

	// Root 3: running non-deleted agent pinned to snapPinnedAgent.
	st.agents = []store.Agent{
		{
			ID: "agent-running-1",
			AppliedConfig: &store.AgentAppliedConfig{
				AppDigest: snapPinnedAgent.Digest,
			},
		},
	}

	// Verify M2 shared tree exists for snapGarbage before GC.
	garbageSubPath, _ := appsnapshot.SharedSubPath("projects", snapGarbage.Digest)
	garbageM2Dir := filepath.Join(sharedRoot, filepath.FromSlash(garbageSubPath))
	if _, err := os.Stat(filepath.Join(garbageM2Dir, "bin", "run")); err != nil {
		t.Fatalf("expected M2 tree materialized before GC: %v", err)
	}

	report, err := CollectGarbage(ctx, st, stor, "hub-gc", sharedRoot, "projects", DefaultSnapshotGCGrace, now)
	if err != nil {
		t.Fatalf("CollectGarbage: %v", err)
	}
	if report.Errors != 0 {
		t.Fatalf("unexpected GC errors: %+v", report)
	}
	if report.RootedSnapshots != 3 || report.KeptYoung != 1 || report.DeletedSnapshots != 1 || report.DeletedSharedTrees != 1 {
		t.Fatalf("unexpected GC report: %+v", report)
	}

	// Kept snapshots must still exist in DB and storage.
	for _, keep := range []string{snapCurrent.Digest, snapHistory.Digest, snapPinnedAgent.Digest, snapYoung.Digest} {
		if _, err := st.GetAppSnapshot(ctx, keep); err != nil {
			t.Fatalf("expected snapshot %s to be kept in DB: %v", keep, err)
		}
		if _, err := appsnapshot.LoadManifest(ctx, stor, "hub-gc", keep); err != nil {
			t.Fatalf("expected manifest %s to be kept in storage: %v", keep, err)
		}
	}

	// Garbage snapshot must be deleted from DB, manifest storage, and M2 shared root.
	if _, err := st.GetAppSnapshot(ctx, snapGarbage.Digest); err != store.ErrNotFound {
		t.Fatalf("expected garbage snapshot deleted from DB, got err=%v", err)
	}
	if exists, _ := stor.Exists(ctx, appsnapshot.ManifestStoragePath("hub-gc", snapGarbage.Digest)); exists {
		t.Fatal("expected garbage manifest deleted from storage")
	}
	if _, err := os.Stat(garbageM2Dir); !os.IsNotExist(err) {
		t.Fatalf("expected garbage M2 shared tree removed, stat err=%v", err)
	}

	// Shared blob ("files/shared.txt") must STILL exist in storage, while
	// snapGarbage's unique "bin/run" blob must be deleted.
	for _, e := range snapGarbage.Manifest.Entries {
		exists, _ := stor.Exists(ctx, appsnapshot.BlobStoragePath("hub-gc", e.SHA256))
		if e.Path == "files/shared.txt" && !exists {
			t.Fatal("shared blob was incorrectly deleted by GC")
		}
		if e.Path == "bin/run" && exists {
			t.Fatal("unreferenced unique blob of garbage snapshot was not deleted by GC")
		}
	}
}
