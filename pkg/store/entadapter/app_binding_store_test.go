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

func TestAppBindingStore_CASAndDetachAllKinds(t *testing.T) {
	client := enttest.NewClient(t)
	cs := entadapter.NewCompositeStore(client)
	ctx := context.Background()

	proj := &store.Project{
		ID:   uuid.NewString(),
		Name: "p82-detach-proj",
		Slug: "p82-detach-proj",
	}
	if err := cs.CreateProject(ctx, proj); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	b, err := cs.CreateProjectAppBinding(ctx, &store.ProjectAppBinding{
		ProjectID:  proj.ID,
		SourceKind: store.AppSourceKindSCM,
		SourceURL:  "https://github.com/org/app",
		Ref:        "v1.0.0",
		Commit:     "11111111",
		Digest:     "sha256:1111111111111111111111111111111111111111111111111111111111111111",
		Name:       "app",
		Version:    "1.0.0",
		MountName:  "app",
		PathOnPATH: true,
		ApplyState: store.AppApplyStateOK,
		UpdatedBy:  "user-1",
	})
	if err != nil {
		t.Fatalf("CreateProjectAppBinding: %v", err)
	}

	// CAS update with wrong revision must fail with ErrRevisionConflict.
	b.ApplyState = store.AppApplyStateApplying
	if _, err := cs.UpdateProjectAppBindingCAS(ctx, b, b.Revision+99); !errors.Is(err, store.ErrRevisionConflict) {
		t.Fatalf("expected ErrRevisionConflict, got %v", err)
	}

	// CAS update with matching revision increments revision and persists state.
	updated, err := cs.UpdateProjectAppBindingCAS(ctx, b, b.Revision)
	if err != nil {
		t.Fatalf("UpdateProjectAppBindingCAS: %v", err)
	}
	if updated.Revision != 2 || updated.ApplyState != store.AppApplyStateApplying {
		t.Fatalf("unexpected updated binding: %+v", updated)
	}

	// Create app-managed rows for all 6 kinds.
	tmpl := &store.Template{
		ID: uuid.NewString(), Name: "t1", Slug: "t1", Harness: "claude",
		Scope: store.TemplateScopeProject, ScopeID: proj.ID, ProjectID: proj.ID,
		ManagedBy: store.ManagedByApp, AppSlug: "orig-t1",
	}
	if err := cs.CreateTemplate(ctx, tmpl); err != nil {
		t.Fatalf("CreateTemplate: %v", err)
	}
	hc := &store.HarnessConfig{
		ID: uuid.NewString(), Name: "hc1", Slug: "hc1", Harness: "claude",
		Scope: store.HarnessConfigScopeProject, ScopeID: proj.ID,
		ManagedBy: store.ManagedByApp, AppSlug: "orig-hc1",
	}
	if err := cs.CreateHarnessConfig(ctx, hc); err != nil {
		t.Fatalf("CreateHarnessConfig: %v", err)
	}
	sk := &store.Skill{
		ID: uuid.NewString(), Name: "sk1", Slug: "sk1",
		Scope: store.SkillScopeProject, ScopeID: proj.ID,
		ManagedBy: store.ManagedByApp, AppSlug: "orig-sk1",
	}
	if err := cs.CreateSkill(ctx, sk); err != nil {
		t.Fatalf("CreateSkill: %v", err)
	}
	if err := cs.SetSkillInjections(ctx, store.SkillInjectionScopeProject, proj.ID, []store.SkillInjection{
		{SkillURI: "skill://project/" + proj.ID + "/sk1", SortOrder: 1, ManagedBy: store.ManagedByApp},
	}, "user-1"); err != nil {
		t.Fatalf("SetSkillInjections: %v", err)
	}
	hook, err := cs.CreateProjectPreStartHook(ctx, &store.ProjectPreStartHook{
		ID: uuid.NewString(), ProjectID: proj.ID, Name: "h1", Slug: "h1",
		Script: "#!/bin/sh\necho hi\n", ManagedBy: store.ManagedByApp, AppSlug: "orig-h1",
	})
	if err != nil {
		t.Fatalf("CreateProjectPreStartHook: %v", err)
	}
	ev := &store.EnvVar{
		ID: uuid.NewString(), Key: "APP_KEY", Value: "v1",
		Scope: store.ScopeProject, ScopeID: proj.ID,
		ManagedBy: store.ManagedByApp,
	}
	if err := cs.CreateEnvVar(ctx, ev); err != nil {
		t.Fatalf("CreateEnvVar: %v", err)
	}

	// Verify managed_by round-trip on all 5 new kinds.
	if got, err := cs.GetHarnessConfig(ctx, hc.ID); err != nil || got.ManagedBy != store.ManagedByApp || got.AppSlug != "orig-hc1" {
		t.Fatalf("HarnessConfig managed_by/app_slug = %+v, err=%v", got, err)
	}
	if got, err := cs.GetSkill(ctx, sk.ID); err != nil || got.ManagedBy != store.ManagedByApp || got.AppSlug != "orig-sk1" {
		t.Fatalf("Skill managed_by/app_slug = %+v, err=%v", got, err)
	}
	if sis, err := cs.ListSkillInjections(ctx, store.SkillInjectionScopeProject, proj.ID); err != nil || len(sis) != 1 || sis[0].ManagedBy != store.ManagedByApp {
		t.Fatalf("SkillInjections = %+v, err=%v", sis, err)
	}
	if got, err := cs.GetProjectPreStartHook(ctx, hook.ID, proj.ID); err != nil || got.ManagedBy != store.ManagedByApp || got.AppSlug != "orig-h1" {
		t.Fatalf("PreStartHook managed_by/app_slug = %+v, err=%v", got, err)
	}
	if got, err := cs.GetEnvVar(ctx, "APP_KEY", store.ScopeProject, proj.ID); err != nil || got.ManagedBy != store.ManagedByApp {
		t.Fatalf("EnvVar managed_by = %+v, err=%v", got, err)
	}

	// Detach with wrong revision must fail with ErrRevisionConflict and keep rows managed.
	if err := cs.DetachProjectApp(ctx, proj.ID, 1); !errors.Is(err, store.ErrRevisionConflict) {
		t.Fatalf("DetachProjectApp stale rev = %v, want ErrRevisionConflict", err)
	}

	// Detach with current revision deletes binding and clears managed_by/app_slug on all 6 kinds.
	if err := cs.DetachProjectApp(ctx, proj.ID, updated.Revision); err != nil {
		t.Fatalf("DetachProjectApp: %v", err)
	}
	if _, err := cs.GetProjectAppBinding(ctx, proj.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expected ErrNotFound after detach, got %v", err)
	}
	if got, _ := cs.GetTemplate(ctx, tmpl.ID); got.ManagedBy != "" || got.AppSlug != "" {
		t.Errorf("template still managed after detach: %+v", got)
	}
	if got, _ := cs.GetHarnessConfig(ctx, hc.ID); got.ManagedBy != "" || got.AppSlug != "" {
		t.Errorf("harness config still managed after detach: %+v", got)
	}
	if got, _ := cs.GetSkill(ctx, sk.ID); got.ManagedBy != "" || got.AppSlug != "" {
		t.Errorf("skill still managed after detach: %+v", got)
	}
	if sis, _ := cs.ListSkillInjections(ctx, store.SkillInjectionScopeProject, proj.ID); len(sis) != 1 || sis[0].ManagedBy != "" {
		t.Errorf("skill injection still managed after detach: %+v", sis)
	}
	if got, _ := cs.GetProjectPreStartHook(ctx, hook.ID, proj.ID); got.ManagedBy != "" || got.AppSlug != "" {
		t.Errorf("pre-start hook still managed after detach: %+v", got)
	}
	if got, _ := cs.GetEnvVar(ctx, "APP_KEY", store.ScopeProject, proj.ID); got.ManagedBy != "" {
		t.Errorf("env var still managed after detach: %+v", got)
	}
}
