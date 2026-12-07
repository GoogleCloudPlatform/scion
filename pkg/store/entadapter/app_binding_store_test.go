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

package entadapter_test

import (
	"context"
	"errors"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/google/uuid"
)

func TestAppSnapshotAndBindingStore(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := entadapter.NewCompositeStore(client)

	digest := "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	snap, err := cs.EnsureAppSnapshot(ctx, &store.AppSnapshot{
		Digest:       digest,
		Name:         "hello-app",
		Version:      "1.0.0",
		MountName:    "hello-app",
		TotalBytes:   1234,
		FileCount:    3,
		HasBinaries:  true,
		SourceURL:    "https://github.com/org/hello-app",
		SourceCommit: "abcdef1234567890",
	})
	if err != nil {
		t.Fatalf("EnsureAppSnapshot: %v", err)
	}
	if snap.Digest != digest || !snap.HasBinaries {
		t.Fatalf("unexpected snapshot: %+v", snap)
	}
	// Idempotent insert returns existing row.
	snap2, err := cs.EnsureAppSnapshot(ctx, &store.AppSnapshot{
		Digest:    digest,
		Name:      "different-ignored",
		MountName: "hello-app",
	})
	if err != nil {
		t.Fatalf("second EnsureAppSnapshot: %v", err)
	}
	if snap2.Name != "hello-app" {
		t.Fatalf("expected existing row preserved, got %q", snap2.Name)
	}

	proj := &store.Project{
		ID:   uuid.NewString(),
		Name: "app-proj",
		Slug: "app-proj",
	}
	if err := cs.CreateProject(ctx, proj); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	binding, err := cs.CreateProjectAppBinding(ctx, &store.ProjectAppBinding{
		ProjectID:  proj.ID,
		SourceKind: store.AppSourceKindSCM,
		SourceURL:  "https://github.com/org/hello-app",
		Ref:        "v1.0.0",
		Commit:     "abcdef1234567890",
		Digest:     digest,
		Name:       "hello-app",
		Version:    "1.0.0",
		MountName:  "hello-app",
		PathOnPATH: true,
		ApplyState: store.AppApplyStateOK,
		UpdatedBy:  "user-1",
	})
	if err != nil {
		t.Fatalf("CreateProjectAppBinding: %v", err)
	}
	if binding.Revision != 1 || !binding.PathOnPATH {
		t.Fatalf("unexpected binding: %+v", binding)
	}

	// Duplicate binding for same project must fail with ErrAlreadyExists.
	_, err = cs.CreateProjectAppBinding(ctx, &store.ProjectAppBinding{
		ProjectID: proj.ID,
		Digest:    digest,
		Name:      "hello-app",
		MountName: "hello-app",
	})
	if !errors.Is(err, store.ErrAlreadyExists) {
		t.Fatalf("expected ErrAlreadyExists on duplicate binding, got %v", err)
	}

	// ListAppSnapshots and ListProjectAppBindings return the inserted rows (used by GC).
	snaps, err := cs.ListAppSnapshots(ctx)
	if err != nil || len(snaps) != 1 || snaps[0].Digest != digest {
		t.Fatalf("ListAppSnapshots = %+v, err=%v", snaps, err)
	}
	bindings, err := cs.ListProjectAppBindings(ctx)
	if err != nil || len(bindings) != 1 || bindings[0].ProjectID != proj.ID {
		t.Fatalf("ListProjectAppBindings = %+v, err=%v", bindings, err)
	}

	// Template managed_by / app_slug round-trip.
	tmpl := &store.Template{
		ID:        uuid.NewString(),
		Name:      "worker",
		Slug:      "worker",
		Harness:   "claude",
		Scope:     store.TemplateScopeProject,
		ScopeID:   proj.ID,
		ProjectID: proj.ID,
		ManagedBy: store.ManagedByApp,
		AppSlug:   "worker-orig",
	}
	if err := cs.CreateTemplate(ctx, tmpl); err != nil {
		t.Fatalf("CreateTemplate: %v", err)
	}
	gotTmpl, err := cs.GetTemplate(ctx, tmpl.ID)
	if err != nil {
		t.Fatalf("GetTemplate: %v", err)
	}
	if gotTmpl.ManagedBy != store.ManagedByApp || gotTmpl.AppSlug != "worker-orig" {
		t.Fatalf("template managed_by/app_slug = %q/%q, want app/worker-orig", gotTmpl.ManagedBy, gotTmpl.AppSlug)
	}

	// Deleting the project cascades the binding.
	if err := cs.DeleteProject(ctx, proj.ID); err != nil {
		t.Fatalf("DeleteProject: %v", err)
	}
	if _, err := cs.GetProjectAppBinding(ctx, proj.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expected ErrNotFound after project delete cascade, got %v", err)
	}
}
