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

package entadapter

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"entgo.io/ent/dialect"
	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
)

type queryRecordingDriver struct {
	dialect.Driver
	queries []string
}

func (d *queryRecordingDriver) Query(ctx context.Context, query string, args, v any) error {
	d.queries = append(d.queries, query)
	return d.Driver.Query(ctx, query, args, v)
}

func TestArtifactBuildPackStore_DualScopeLifecycleAndCascade(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	ps := NewProjectStore(client)
	s := NewArtifactBuildPackStore(client)

	proj := &store.Project{
		ID:   uuid.NewString(),
		Name: "Alpha",
		Slug: "alpha-" + uuid.NewString()[:8],
	}
	if err := ps.CreateProject(ctx, proj); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	projScopeKey, err := store.ArtifactBuildPackScopeKey(proj.ID)
	if err != nil {
		t.Fatalf("ArtifactBuildPackScopeKey: %v", err)
	}

	hubPack := &store.ArtifactBuildPackVersion{
		ScopeKey:            store.ArtifactBuildPackScopeHub,
		PackID:              "review-report",
		Version:             "1.0.0",
		Title:               "Hub Review Report",
		Kind:                "review",
		Entry:               "index.html",
		Digest:              strings.Repeat("a", 64),
		CanonicalDescriptor: `{"schemaVersion":1,"id":"review-report","version":"1.0.0","title":"Hub Review Report","kind":"review","entry":"index.html"}`,
		ArchiveBytes:        []byte("hub-archive-bytes"),
		InstalledBy:         "admin-1",
	}

	// 1. Install Hub pack -> created=true
	created, got, err := s.InstallArtifactBuildPack(ctx, hubPack)
	if err != nil || !created {
		t.Fatalf("InstallArtifactBuildPack(hub) = (%v, %v, %v), want created=true", created, got, err)
	}
	if got.ArchiveBytes != nil {
		t.Fatal("install response must not hydrate archive_bytes")
	}

	// 2. Idempotent re-install with same digest -> created=false, no error
	created, got2, err := s.InstallArtifactBuildPack(ctx, hubPack)
	if err != nil || created || got2.Digest != hubPack.Digest {
		t.Fatalf("idempotent re-install = (%v, %v, %v), want created=false, nil", created, got2, err)
	}

	// 3. Conflicting digest on Hub pack -> ErrArtifactBuildPackVersionConflict (proves UNIQUE works with NULL project_id!)
	conflictHub := *hubPack
	conflictHub.Digest = strings.Repeat("b", 64)
	if _, _, err := s.InstallArtifactBuildPack(ctx, &conflictHub); !errors.Is(err, store.ErrArtifactBuildPackVersionConflict) {
		t.Fatalf("expected ErrArtifactBuildPackVersionConflict, got %v", err)
	}

	// 4. Install same (pack_id, version) in project-private scope with distinct digest -> succeeds!
	projPack := &store.ArtifactBuildPackVersion{
		ScopeKey:            projScopeKey,
		ProjectID:           proj.ID,
		PackID:              "review-report",
		Version:             "1.0.0",
		Title:               "Project Review Report",
		Kind:                "review",
		Entry:               "index.html",
		Digest:              strings.Repeat("c", 64),
		CanonicalDescriptor: `{"schemaVersion":1,"id":"review-report","version":"1.0.0","title":"Project Review Report","kind":"review","entry":"index.html"}`,
		ArchiveBytes:        []byte("project-archive-bytes"),
		InstalledBy:         "owner-1",
	}
	created, gotProj, err := s.InstallArtifactBuildPack(ctx, projPack)
	if err != nil || !created || gotProj.Scope != "project" || gotProj.ProjectID != proj.ID {
		t.Fatalf("InstallArtifactBuildPack(project) = (%v, %+v, %v)", created, gotProj, err)
	}

	// 5. ListActiveArtifactBuildPacksForProject returns both without ArchiveBytes.
	active, err := s.ListActiveArtifactBuildPacksForProject(ctx, proj.ID)
	if err != nil || len(active) != 2 {
		t.Fatalf("ListActiveArtifactBuildPacksForProject = (%d, %v), want 2", len(active), err)
	}
	for _, row := range active {
		if row.ArchiveBytes != nil {
			t.Fatalf("list query must not populate archive_bytes for %s", row.ScopeKey)
		}
	}

	// 6. Retire project pack: wrong digest -> 412, right digest -> retired, repeat -> idempotent.
	if _, err := s.RetireArtifactBuildPack(ctx, projScopeKey, "review-report", "1.0.0", strings.Repeat("f", 64)); !errors.Is(err, store.ErrArtifactBuildPackPreconditionFailed) {
		t.Fatalf("expected ErrArtifactBuildPackPreconditionFailed, got %v", err)
	}
	retired, err := s.RetireArtifactBuildPack(ctx, projScopeKey, "review-report", "1.0.0", projPack.Digest)
	if err != nil || retired.RetiredAt == nil {
		t.Fatalf("RetireArtifactBuildPack = (%+v, %v)", retired, err)
	}
	if _, err := s.RetireArtifactBuildPack(ctx, projScopeKey, "review-report", "1.0.0", projPack.Digest); err != nil {
		t.Fatalf("idempotent RetireArtifactBuildPack failed: %v", err)
	}
	// Retired identity remains reserved on re-install.
	if _, _, err := s.InstallArtifactBuildPack(ctx, projPack); !errors.Is(err, store.ErrArtifactBuildPackVersionRetired) {
		t.Fatalf("expected ErrArtifactBuildPackVersionRetired, got %v", err)
	}
	// Active-only download returns ErrNotFound, admin export (activeOnly=false) still returns bytes.
	if _, err := s.GetArtifactBuildPackDownload(ctx, projScopeKey, "review-report", "1.0.0", true); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for activeOnly retired download, got %v", err)
	}
	dl, err := s.GetArtifactBuildPackDownload(ctx, projScopeKey, "review-report", "1.0.0", false)
	if err != nil || string(dl.ArchiveBytes) != "project-archive-bytes" {
		t.Fatalf("admin export of retired pack = (%+v, %v)", dl, err)
	}

	// 7. Install a valid 120-rune multi-byte Unicode title (>256 UTF-8 bytes).
	unicodeTitle := strings.Repeat("日", 120) // 120 runes, 360 UTF-8 bytes
	unicodePack := *hubPack
	unicodePack.Version = "2.0.0"
	unicodePack.Title = unicodeTitle
	unicodePack.Digest = strings.Repeat("e", 64)
	created, gotUnicode, err := s.InstallArtifactBuildPack(ctx, &unicodePack)
	if err != nil || !created || gotUnicode.Title != unicodeTitle {
		t.Fatalf("InstallArtifactBuildPack(120-rune unicode title) = (%v, %+v, %v)", created, gotUnicode, err)
	}

	// 8. Hard project deletion cascades project-private row while Hub row survives!
	if err := ps.DeleteProject(ctx, proj.ID); err != nil {
		t.Fatalf("DeleteProject: %v", err)
	}
	if _, err := s.GetArtifactBuildPackMeta(ctx, projScopeKey, "review-report", "1.0.0"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expected project-private pack to cascade delete, got %v", err)
	}
	hubStill, err := s.GetArtifactBuildPackDownload(ctx, store.ArtifactBuildPackScopeHub, "review-report", "1.0.0", true)
	if err != nil || string(hubStill.ArchiveBytes) != "hub-archive-bytes" {
		t.Fatalf("expected Hub pack to survive project deletion, got (%+v, %v)", hubStill, err)
	}
}

func TestArtifactBuildPackStore_NonBlobSelectProjection(t *testing.T) {
	ctx := context.Background()
	baseClient := enttest.NewClient(t)
	recDrv := &queryRecordingDriver{Driver: baseClient.Driver()}
	client := ent.NewClient(ent.Driver(recDrv))
	s := NewArtifactBuildPackStore(client)

	pack := &store.ArtifactBuildPackVersion{
		ScopeKey:            store.ArtifactBuildPackScopeHub,
		PackID:              "field-notes",
		Version:             "1.0.0",
		Title:               "Field notes",
		Kind:                "html",
		Entry:               "index.html",
		Digest:              strings.Repeat("d", 64),
		CanonicalDescriptor: `{"schemaVersion":1,"id":"field-notes","version":"1.0.0","title":"Field notes","kind":"html","entry":"index.html"}`,
		ArchiveBytes:        []byte("blob-payload"),
	}
	if _, _, err := s.InstallArtifactBuildPack(ctx, pack); err != nil {
		t.Fatalf("InstallArtifactBuildPack: %v", err)
	}

	recDrv.queries = nil
	if _, err := s.ListArtifactBuildPacks(ctx, store.ArtifactBuildPackScopeHub, true); err != nil {
		t.Fatalf("ListArtifactBuildPacks: %v", err)
	}
	if _, err := s.GetArtifactBuildPackMeta(ctx, store.ArtifactBuildPackScopeHub, "field-notes", "1.0.0"); err != nil {
		t.Fatalf("GetArtifactBuildPackMeta: %v", err)
	}
	if len(recDrv.queries) < 2 {
		t.Fatalf("expected at least 2 recorded SELECT queries, got %d", len(recDrv.queries))
	}
	for _, q := range recDrv.queries {
		if strings.Contains(strings.ToLower(q), "archive_bytes") {
			t.Fatalf("metadata/list query must NOT select archive_bytes: %s", q)
		}
	}
}

func TestArtifactBuildPackStore_ConcurrentInstall(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	s := NewArtifactBuildPackStore(client)

	const workers = 6
	sameDigest := strings.Repeat("a", 64)
	var createdCount atomic.Int32
	var idempotentCount atomic.Int32
	var errCount atomic.Int32
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			created, _, err := s.InstallArtifactBuildPack(ctx, &store.ArtifactBuildPackVersion{
				ScopeKey:            store.ArtifactBuildPackScopeHub,
				PackID:              "concurrent-pack",
				Version:             "1.0.0",
				Title:               "Concurrent Pack",
				Kind:                "html",
				Entry:               "index.html",
				Digest:              sameDigest,
				CanonicalDescriptor: `{"schemaVersion":1,"id":"concurrent-pack","version":"1.0.0","title":"Concurrent Pack","kind":"html","entry":"index.html"}`,
				ArchiveBytes:        []byte("concurrent-bytes"),
			})
			if err != nil {
				errCount.Add(1)
				return
			}
			if created {
				createdCount.Add(1)
			} else {
				idempotentCount.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	if errCount.Load() != 0 || createdCount.Load() != 1 || idempotentCount.Load() != workers-1 {
		t.Fatalf("same-digest race: created=%d idempotent=%d err=%d, want 1/%d/0",
			createdCount.Load(), idempotentCount.Load(), errCount.Load(), workers-1)
	}

	// Conflicting-digest concurrent race: exactly 1 created, N-1 ErrArtifactBuildPackVersionConflict.
	var conflictCreated atomic.Int32
	var conflictRejected atomic.Int32
	var conflictOtherErr atomic.Int32
	start2 := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		dig := strings.Repeat(string(rune('a'+i)), 64)
		go func(d string) {
			defer wg.Done()
			<-start2
			created, _, err := s.InstallArtifactBuildPack(ctx, &store.ArtifactBuildPackVersion{
				ScopeKey:            store.ArtifactBuildPackScopeHub,
				PackID:              "conflict-race-pack",
				Version:             "1.0.0",
				Title:               "Conflict Race Pack",
				Kind:                "html",
				Entry:               "index.html",
				Digest:              d,
				CanonicalDescriptor: `{"schemaVersion":1,"id":"conflict-race-pack","version":"1.0.0","title":"Conflict Race Pack","kind":"html","entry":"index.html"}`,
				ArchiveBytes:        []byte("bytes-" + d[:8]),
			})
			if err == nil && created {
				conflictCreated.Add(1)
			} else if errors.Is(err, store.ErrArtifactBuildPackVersionConflict) {
				conflictRejected.Add(1)
			} else {
				conflictOtherErr.Add(1)
			}
		}(dig)
	}
	close(start2)
	wg.Wait()
	if conflictOtherErr.Load() != 0 || conflictCreated.Load() != 1 || conflictRejected.Load() != workers-1 {
		t.Fatalf("conflict race: created=%d conflict=%d otherErr=%d, want 1/%d/0",
			conflictCreated.Load(), conflictRejected.Load(), conflictOtherErr.Load(), workers-1)
	}
}
