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
	"bytes"
	"context"
	"io/fs"
	"log/slog"
	"os"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func TestFSResourceSource_Files(t *testing.T) {
	br := testBundledResource(storage.ResourceKindTemplate, "default", map[string]string{
		"scion-agent.yaml": "default_harness_config: claude\n",
		"home/.bashrc":     "# bashrc",
	})
	src := NewFSResourceSource(br)

	files, err := src.Files(context.Background())
	if err != nil {
		t.Fatalf("Files() failed: %v", err)
	}
	if len(files) != 2 {
		t.Fatalf("expected 2 files, got %d", len(files))
	}

	paths := map[string]bool{}
	for _, f := range files {
		paths[f.Path] = true
		if f.Hash == "" {
			t.Errorf("expected non-empty hash for %s", f.Path)
		}
		if f.Size == 0 {
			t.Errorf("expected non-zero size for %s", f.Path)
		}
	}
	if !paths["scion-agent.yaml"] {
		t.Error("missing scion-agent.yaml")
	}
	if !paths["home/.bashrc"] {
		t.Error("missing home/.bashrc")
	}
}

func TestFSResourceSource_Metadata(t *testing.T) {
	br := testBundledResource(storage.ResourceKindHarnessConfig, "claude", map[string]string{
		"config.yaml": "harness: claude\n",
	})
	src := NewFSResourceSource(br)

	meta, err := src.Metadata(context.Background())
	if err != nil {
		t.Fatalf("Metadata() failed: %v", err)
	}
	if meta.Kind != storage.ResourceKindHarnessConfig {
		t.Errorf("expected kind %q, got %q", storage.ResourceKindHarnessConfig, meta.Kind)
	}
	if meta.Name != "claude" {
		t.Errorf("expected name claude, got %q", meta.Name)
	}
	if meta.Scope != "global" {
		t.Errorf("expected scope global, got %q", meta.Scope)
	}
	if !strings.HasPrefix(meta.SourceURL, "builtin://scion/") {
		t.Errorf("expected builtin source URL, got %q", meta.SourceURL)
	}
}

func TestIsBuiltinManaged(t *testing.T) {
	tests := []struct {
		name      string
		sourceURL string
		want      bool
	}{
		// Accepted: internal builtin:// prefix
		{"builtin template", "builtin://scion/dev/template/default", true},
		{"builtin harness-config", "builtin://scion/v1.0.0/harness-config/claude", true},

		// Accepted: canonical official GitHub harnesses URL
		{"canonical claude", "https://github.com/GoogleCloudPlatform/scion/harnesses/claude", true},
		{"canonical antigravity", "https://github.com/GoogleCloudPlatform/scion/harnesses/antigravity", true},
		{"canonical trailing slash", "https://github.com/GoogleCloudPlatform/scion/harnesses/claude/", true},
		{"canonical mixed-case host", "https://GitHub.com/GoogleCloudPlatform/scion/harnesses/claude", true},
		{"legacy git+https canonical", "git+https://github.com/GoogleCloudPlatform/scion/harnesses/claude", true},

		// Accepted: documented /tree/main/harnesses/<name> on official repo
		{"tree/main claude", "https://github.com/GoogleCloudPlatform/scion/tree/main/harnesses/claude", true},
		{"tree/main antigravity", "https://github.com/GoogleCloudPlatform/scion/tree/main/harnesses/antigravity", true},
		{"tree/main trailing slash", "https://github.com/GoogleCloudPlatform/scion/tree/main/harnesses/claude/", true},
		{"legacy git+https tree/main", "git+https://github.com/GoogleCloudPlatform/scion/tree/main/harnesses/claude", true},

		// Rejected: empty / unrelated / missing scheme / insecure scheme
		{"empty", "", false},
		{"other repo", "https://github.com/example/templates", false},
		{"missing scheme", "github.com/GoogleCloudPlatform/scion/harnesses/claude", false},
		{"missing scheme tree/main", "github.com/GoogleCloudPlatform/scion/tree/main/harnesses/claude", false},
		{"http scheme", "http://github.com/GoogleCloudPlatform/scion/harnesses/claude", false},
		{"http tree/main", "http://github.com/GoogleCloudPlatform/scion/tree/main/harnesses/claude", false},
		{"git+http scheme", "git+http://github.com/GoogleCloudPlatform/scion/tree/main/harnesses/claude", false},
		{"double git+ prefix", "git+git+https://github.com/GoogleCloudPlatform/scion/harnesses/claude", false},

		// Rejected: forks, other repos, wrong owner/repo casing, .git suffix
		{"fork repo", "https://github.com/ptone/scion/harnesses/claude", false},
		{"fork tree/main", "https://github.com/ptone/scion/tree/main/harnesses/claude", false},
		{"different repo under org", "https://github.com/GoogleCloudPlatform/scion-fork/tree/main/harnesses/claude", false},
		{"scion.git repo", "https://github.com/GoogleCloudPlatform/scion.git/tree/main/harnesses/claude", false},
		{"wrong owner casing", "https://github.com/googlecloudplatform/scion/tree/main/harnesses/claude", false},
		{"wrong repo casing", "https://github.com/GoogleCloudPlatform/Scion/tree/main/harnesses/claude", false},

		// Rejected: other branches, tags, commit SHAs, non-tree paths
		{"tag ref", "https://github.com/GoogleCloudPlatform/scion/tree/v0.9.0/harnesses/claude", false},
		{"other branch", "https://github.com/GoogleCloudPlatform/scion/tree/develop/harnesses/claude", false},
		{"branch prefix main-dev", "https://github.com/GoogleCloudPlatform/scion/tree/main-dev/harnesses/claude", false},
		{"uppercase branch MAIN", "https://github.com/GoogleCloudPlatform/scion/tree/MAIN/harnesses/claude", false},
		{"commit sha ref", "https://github.com/GoogleCloudPlatform/scion/tree/0123456789abcdef0123456789abcdef01234567/harnesses/claude", false},
		{"blob instead of tree", "https://github.com/GoogleCloudPlatform/scion/blob/main/harnesses/claude", false},

		// Rejected: non-harnesses paths, missing name, extra subpaths
		{"template canonical", "https://github.com/GoogleCloudPlatform/scion/resources/templates/default", false},
		{"template tree/main", "https://github.com/GoogleCloudPlatform/scion/tree/main/resources/templates/default", false},
		{"missing harness name canonical", "https://github.com/GoogleCloudPlatform/scion/harnesses/", false},
		{"missing harness name tree/main", "https://github.com/GoogleCloudPlatform/scion/tree/main/harnesses/", false},
		{"extra subpath canonical", "https://github.com/GoogleCloudPlatform/scion/harnesses/claude/sub", false},
		{"extra subpath tree/main", "https://github.com/GoogleCloudPlatform/scion/tree/main/harnesses/claude/sub", false},

		// Rejected: traversal, double slashes, percent-encoding, backslashes
		{"dotdot harness name", "https://github.com/GoogleCloudPlatform/scion/harnesses/..", false},
		{"dot harness name", "https://github.com/GoogleCloudPlatform/scion/harnesses/.", false},
		{"dotdot tree/main", "https://github.com/GoogleCloudPlatform/scion/tree/main/harnesses/..", false},
		{"dot tree/main", "https://github.com/GoogleCloudPlatform/scion/tree/main/harnesses/.", false},
		{"traversal after harness", "https://github.com/GoogleCloudPlatform/scion/tree/main/harnesses/claude/../../other", false},
		{"traversal into main", "https://github.com/GoogleCloudPlatform/scion/tree/other/../main/harnesses/claude", false},
		{"percent-encoded dotdot", "https://github.com/GoogleCloudPlatform/scion/tree/main/harnesses/%2e%2e", false},
		{"percent-encoded slash", "https://github.com/GoogleCloudPlatform/scion/tree/main/harnesses/claude%2fextra", false},
		{"double slash", "https://github.com/GoogleCloudPlatform/scion/tree/main//harnesses/claude", false},
		{"trailing double slash", "https://github.com/GoogleCloudPlatform/scion/tree/main/harnesses/claude//", false},
		{"backslash", "https://github.com/GoogleCloudPlatform/scion/tree/main/harnesses\\claude", false},

		// Rejected: query, fragment, userinfo, port, spoofed host, whitespace
		{"query param", "https://github.com/GoogleCloudPlatform/scion/tree/main/harnesses/claude?ref=evil", false},
		{"bare query", "https://github.com/GoogleCloudPlatform/scion/tree/main/harnesses/claude?", false},
		{"fragment", "https://github.com/GoogleCloudPlatform/scion/tree/main/harnesses/claude#frag", false},
		{"bare fragment", "https://github.com/GoogleCloudPlatform/scion/tree/main/harnesses/claude#", false},
		{"userinfo", "https://user@github.com/GoogleCloudPlatform/scion/tree/main/harnesses/claude", false},
		{"explicit port", "https://github.com:443/GoogleCloudPlatform/scion/tree/main/harnesses/claude", false},
		{"subdomain host", "https://evil.github.com/GoogleCloudPlatform/scion/tree/main/harnesses/claude", false},
		{"suffix host", "https://github.com.evil.com/GoogleCloudPlatform/scion/tree/main/harnesses/claude", false},
		{"trailing space", "https://github.com/GoogleCloudPlatform/scion/tree/main/harnesses/claude ", false},
		{"leading space", " https://github.com/GoogleCloudPlatform/scion/tree/main/harnesses/claude", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsBuiltinManaged(tt.sourceURL); got != tt.want {
				t.Errorf("IsBuiltinManaged(%q) = %v, want %v", tt.sourceURL, got, tt.want)
			}
		})
	}
}

func TestBootstrapSource_CreateTemplate(t *testing.T) {
	srv, s, _ := testTemplateBootstrapServer(t)
	ctx := context.Background()

	br := testBundledResource(storage.ResourceKindTemplate, "my-template", map[string]string{
		"scion-agent.yaml": "default_harness_config: claude\nimage: test:latest\n",
		"home/.bashrc":     "# bashrc content",
	})
	src := NewFSResourceSource(br)

	rs := srv.templateStore()
	result, err := rs.BootstrapSource(ctx, src, BootstrapOptions{
		OverwritePolicy: OverwriteBuiltinManaged,
	})
	if err != nil {
		t.Fatalf("BootstrapSource failed: %v", err)
	}
	if result.Created != 1 {
		t.Errorf("expected Created=1, got %d", result.Created)
	}

	templates, err := s.ListTemplates(ctx, store.TemplateFilter{}, store.ListOptions{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if templates.TotalCount != 1 {
		t.Fatalf("expected 1 template, got %d", templates.TotalCount)
	}

	tmpl := templates.Items[0]
	if tmpl.Name != "my-template" {
		t.Errorf("expected name 'my-template', got %q", tmpl.Name)
	}
	if tmpl.Status != store.TemplateStatusActive {
		t.Errorf("expected status active, got %q", tmpl.Status)
	}
	if tmpl.ContentHash == "" {
		t.Error("expected non-empty content hash")
	}
	if len(tmpl.Files) != 2 {
		t.Errorf("expected 2 files, got %d", len(tmpl.Files))
	}
	if !IsBuiltinManaged(tmpl.SourceURL) {
		t.Errorf("expected built-in source URL, got %q", tmpl.SourceURL)
	}
}

func TestBootstrapSource_CreateHarnessConfig(t *testing.T) {
	srv, s, _ := testTemplateBootstrapServer(t)
	ctx := context.Background()

	br := testBundledResource(storage.ResourceKindHarnessConfig, "claude", map[string]string{
		"config.yaml":  "harness: claude\nimage: scion-claude:latest\nuser: scion\n",
		"home/.bashrc": "# bashrc",
	})
	src := NewFSResourceSource(br)

	rs := srv.harnessConfigStore("claude")
	result, err := rs.BootstrapSource(ctx, src, BootstrapOptions{
		OverwritePolicy: OverwriteBuiltinManaged,
	})
	if err != nil {
		t.Fatalf("BootstrapSource failed: %v", err)
	}
	if result.Created != 1 {
		t.Errorf("expected Created=1, got %d", result.Created)
	}

	configs, err := s.ListHarnessConfigs(ctx, store.HarnessConfigFilter{}, store.ListOptions{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if configs.TotalCount != 1 {
		t.Fatalf("expected 1 harness config, got %d", configs.TotalCount)
	}

	hc := configs.Items[0]
	if hc.Name != "claude" {
		t.Errorf("expected name 'claude', got %q", hc.Name)
	}
	if hc.Harness != "claude" {
		t.Errorf("expected harness 'claude', got %q", hc.Harness)
	}
	if hc.Status != store.HarnessConfigStatusActive {
		t.Errorf("expected status active, got %q", hc.Status)
	}
	if hc.ContentHash == "" {
		t.Error("expected non-empty content hash")
	}
	if len(hc.Files) != 2 {
		t.Errorf("expected 2 files, got %d", len(hc.Files))
	}
	if !IsBuiltinManaged(hc.SourceURL) {
		t.Errorf("expected built-in source URL, got %q", hc.SourceURL)
	}
}

func TestBootstrapSource_NoOpOnHashMatch(t *testing.T) {
	srv, _, _ := testTemplateBootstrapServer(t)
	ctx := context.Background()

	br := testBundledResource(storage.ResourceKindTemplate, "stable", map[string]string{
		"config.yaml": "version: 1\n",
	})
	src := NewFSResourceSource(br)
	rs := srv.templateStore()

	// First bootstrap: creates the resource
	r1, err := rs.BootstrapSource(ctx, src, BootstrapOptions{
		OverwritePolicy: OverwriteBuiltinManaged,
	})
	if err != nil {
		t.Fatalf("first bootstrap failed: %v", err)
	}
	if r1.Created != 1 {
		t.Fatalf("expected Created=1 on first run, got %d", r1.Created)
	}

	// Second bootstrap with identical content: should skip
	r2, err := rs.BootstrapSource(ctx, src, BootstrapOptions{
		OverwritePolicy: OverwriteBuiltinManaged,
	})
	if err != nil {
		t.Fatalf("second bootstrap failed: %v", err)
	}
	if r2.Skipped != 1 {
		t.Errorf("expected Skipped=1 on second run, got %d", r2.Skipped)
	}
	if r2.Created != 0 {
		t.Errorf("expected Created=0 on second run, got %d", r2.Created)
	}
	if r2.Updated != 0 {
		t.Errorf("expected Updated=0 on second run, got %d", r2.Updated)
	}
}

func TestBootstrapSource_UpdateBuiltinManaged(t *testing.T) {
	srv, s, _ := testTemplateBootstrapServer(t)
	ctx := context.Background()

	// First create with version 1
	br1 := testBundledResource(storage.ResourceKindTemplate, "evolving", map[string]string{
		"config.yaml": "version: 1\n",
	})
	src1 := NewFSResourceSource(br1)
	rs := srv.templateStore()

	r1, err := rs.BootstrapSource(ctx, src1, BootstrapOptions{
		OverwritePolicy: OverwriteBuiltinManaged,
	})
	if err != nil {
		t.Fatalf("first bootstrap failed: %v", err)
	}
	if r1.Created != 1 {
		t.Fatalf("expected Created=1, got %d", r1.Created)
	}

	// Capture original hash
	tmpl, err := s.GetTemplateBySlug(ctx, "evolving", "global", "")
	if err != nil {
		t.Fatal(err)
	}
	origHash := tmpl.ContentHash

	// Now bootstrap with changed content
	br2 := testBundledResource(storage.ResourceKindTemplate, "evolving", map[string]string{
		"config.yaml": "version: 2\nnew-field: true\n",
	})
	src2 := NewFSResourceSource(br2)

	r2, err := rs.BootstrapSource(ctx, src2, BootstrapOptions{
		OverwritePolicy: OverwriteBuiltinManaged,
	})
	if err != nil {
		t.Fatalf("second bootstrap failed: %v", err)
	}
	if r2.Updated != 1 {
		t.Errorf("expected Updated=1, got %d", r2.Updated)
	}

	tmpl2, err := s.GetTemplateBySlug(ctx, "evolving", "global", "")
	if err != nil {
		t.Fatal(err)
	}
	if tmpl2.ContentHash == origHash {
		t.Error("expected content hash to change after update")
	}
	if tmpl2.Status != store.TemplateStatusActive {
		t.Errorf("expected active status after update, got %q", tmpl2.Status)
	}
}

func TestBootstrapSource_SkipNonBuiltinConflict(t *testing.T) {
	srv, s, stor := testTemplateBootstrapServer(t)
	ctx := context.Background()

	// Pre-create a non-built-in template with the same slug
	existing := &store.Template{
		ID:            tid("conflict-template"),
		Name:          "conflict",
		Slug:          "conflict",
		Scope:         "global",
		ScopeID:       "",
		Status:        store.TemplateStatusActive,
		SourceURL:     "https://github.com/user/templates",
		StoragePath:   "templates/global/conflict",
		StorageBucket: stor.Bucket(),
		StorageURI:    "gs://test-bucket/templates/global/conflict",
	}
	if err := s.CreateTemplate(ctx, existing); err != nil {
		t.Fatalf("pre-create failed: %v", err)
	}

	// Now try to bootstrap a built-in with the same name
	br := testBundledResource(storage.ResourceKindTemplate, "conflict", map[string]string{
		"config.yaml": "version: builtin\n",
	})
	src := NewFSResourceSource(br)
	rs := srv.templateStore()

	result, err := rs.BootstrapSource(ctx, src, BootstrapOptions{
		OverwritePolicy: OverwriteBuiltinManaged,
	})
	if err != nil {
		t.Fatalf("BootstrapSource failed: %v", err)
	}
	if result.Skipped != 1 {
		t.Errorf("expected Skipped=1, got %d", result.Skipped)
	}
	if result.Created != 0 {
		t.Errorf("expected Created=0, got %d", result.Created)
	}

	// Verify the existing template was not modified
	tmpl, err := s.GetTemplateBySlug(ctx, "conflict", "global", "")
	if err != nil {
		t.Fatal(err)
	}
	if tmpl.SourceURL != "https://github.com/user/templates" {
		t.Errorf("existing template source URL was modified: %q", tmpl.SourceURL)
	}
}

// TODO: This test exercises the normal update path (GetBySlug finds pre-existing record).
// A proper race test requires a mock persistence where GetBySlug returns nil on first call
// but Create returns ErrAlreadyExists, simulating the HA window between read and write.
// Add this test before or alongside the HA integration tests.
func TestBootstrapSource_DuplicateCreateRace(t *testing.T) {
	srv, s, _ := testTemplateBootstrapServer(t)
	ctx := context.Background()

	// Pre-create a built-in template to simulate a race where another replica
	// created it between our GetBySlug and Create calls.
	existing := &store.Template{
		ID:            tid("raced-template"),
		Name:          "raced",
		Slug:          "raced",
		Scope:         "global",
		ScopeID:       "",
		Status:        store.TemplateStatusActive,
		SourceURL:     "builtin://scion/dev/template/raced",
		ContentHash:   "old-hash",
		StoragePath:   "templates/global/raced",
		StorageBucket: "test-bucket",
		StorageURI:    "gs://test-bucket/templates/global/raced",
	}
	if err := s.CreateTemplate(ctx, existing); err != nil {
		t.Fatalf("pre-create failed: %v", err)
	}

	// Bootstrap with a built-in resource that has the same name.
	// The Create will fail with ErrAlreadyExists, then BootstrapSource should
	// re-read and fall through to the update path.
	br := testBundledResource(storage.ResourceKindTemplate, "raced", map[string]string{
		"config.yaml": "version: raced\n",
	})
	src := NewFSResourceSource(br)
	rs := srv.templateStore()

	result, err := rs.BootstrapSource(ctx, src, BootstrapOptions{
		OverwritePolicy: OverwriteBuiltinManaged,
	})
	if err != nil {
		t.Fatalf("BootstrapSource failed: %v", err)
	}

	// Since the pre-existing record has a different content hash, the race
	// recovery should update it.
	if result.Updated != 1 && result.Skipped != 1 {
		t.Errorf("expected Updated=1 or Skipped=1 after race recovery, got Created=%d Updated=%d Skipped=%d",
			result.Created, result.Updated, result.Skipped)
	}

	// Verify the template still exists and is active
	tmpl, err := s.GetTemplateBySlug(ctx, "raced", "global", "")
	if err != nil {
		t.Fatal(err)
	}
	if tmpl.Status != store.TemplateStatusActive {
		t.Errorf("expected active status, got %q", tmpl.Status)
	}
}

func TestBootstrapSource_OverwriteNever(t *testing.T) {
	srv, s, _ := testTemplateBootstrapServer(t)
	ctx := context.Background()

	// Create an initial resource
	br := testBundledResource(storage.ResourceKindTemplate, "readonly", map[string]string{
		"config.yaml": "version: 1\n",
	})
	src := NewFSResourceSource(br)
	rs := srv.templateStore()

	r1, err := rs.BootstrapSource(ctx, src, BootstrapOptions{
		OverwritePolicy: OverwriteBuiltinManaged,
	})
	if err != nil {
		t.Fatalf("first bootstrap failed: %v", err)
	}
	if r1.Created != 1 {
		t.Fatalf("expected Created=1, got %d", r1.Created)
	}

	origHash, _ := func() (string, error) {
		tmpl, err := s.GetTemplateBySlug(ctx, "readonly", "global", "")
		if err != nil {
			return "", err
		}
		return tmpl.ContentHash, nil
	}()

	// Try to update with OverwriteNever — should skip
	br2 := testBundledResource(storage.ResourceKindTemplate, "readonly", map[string]string{
		"config.yaml": "version: 2\n",
	})
	src2 := NewFSResourceSource(br2)

	r2, err := rs.BootstrapSource(ctx, src2, BootstrapOptions{
		OverwritePolicy: OverwriteNever,
	})
	if err != nil {
		t.Fatalf("second bootstrap failed: %v", err)
	}
	if r2.Skipped != 1 {
		t.Errorf("expected Skipped=1 with OverwriteNever, got %d", r2.Skipped)
	}

	// Verify content was NOT updated
	tmpl, err := s.GetTemplateBySlug(ctx, "readonly", "global", "")
	if err != nil {
		t.Fatal(err)
	}
	if tmpl.ContentHash != origHash {
		t.Error("expected content hash unchanged with OverwriteNever")
	}
}

func TestBootstrapSource_OverwriteAlways(t *testing.T) {
	srv, s, stor := testTemplateBootstrapServer(t)
	ctx := context.Background()

	// Pre-create a non-built-in template
	existing := &store.Template{
		ID:            tid("admin-override-template"),
		Name:          "admin-override",
		Slug:          "admin-override",
		Scope:         "global",
		ScopeID:       "",
		Status:        store.TemplateStatusActive,
		SourceURL:     "https://github.com/user/custom",
		ContentHash:   "custom-hash",
		StoragePath:   "templates/global/admin-override",
		StorageBucket: stor.Bucket(),
		StorageURI:    "gs://test-bucket/templates/global/admin-override",
	}
	if err := s.CreateTemplate(ctx, existing); err != nil {
		t.Fatalf("pre-create failed: %v", err)
	}

	// OverwriteAlways should overwrite even non-built-in resources
	br := testBundledResource(storage.ResourceKindTemplate, "admin-override", map[string]string{
		"config.yaml": "version: forced\n",
	})
	src := NewFSResourceSource(br)
	rs := srv.templateStore()

	result, err := rs.BootstrapSource(ctx, src, BootstrapOptions{
		OverwritePolicy: OverwriteAlways,
	})
	if err != nil {
		t.Fatalf("BootstrapSource failed: %v", err)
	}
	if result.Updated != 1 {
		t.Errorf("expected Updated=1 with OverwriteAlways, got Updated=%d Skipped=%d",
			result.Updated, result.Skipped)
	}

	// Verify the source URL was updated to the built-in one
	tmpl, err := s.GetTemplateBySlug(ctx, "admin-override", "global", "")
	if err != nil {
		t.Fatal(err)
	}
	if !IsBuiltinManaged(tmpl.SourceURL) {
		t.Errorf("expected built-in source URL after OverwriteAlways, got %q", tmpl.SourceURL)
	}
}

func TestStageResourceSource(t *testing.T) {
	br := testBundledResource(storage.ResourceKindTemplate, "stage-test", map[string]string{
		"a.txt":       "hello",
		"sub/b.txt":   "world",
		"sub/c/d.txt": "nested",
	})
	src := NewFSResourceSource(br)

	dir, cleanup, err := stageResourceSource(src)
	if err != nil {
		t.Fatalf("stageResourceSource failed: %v", err)
	}
	defer cleanup()

	if dir == "" {
		t.Fatal("expected non-empty dir")
	}

	// Verify files were staged correctly
	entries := map[string]bool{}
	err = fs.WalkDir(os.DirFS(dir), ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			entries[path] = true
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	expected := []string{"a.txt", "sub/b.txt", "sub/c/d.txt"}
	for _, e := range expected {
		if !entries[e] {
			t.Errorf("missing staged file: %s", e)
		}
	}
}

func TestBootstrapSource_LegacyGlobalDefaultTemplate_MultiRestart(t *testing.T) {
	srv, s, stor := testTemplateBootstrapServer(t)
	ctx := context.Background()

	var logBuf bytes.Buffer
	srv.resourceLog = slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	// Pre-create a legacy global "default" template with empty SourceURL and stale content.
	legacy := &store.Template{
		ID:            tid("legacy-default-template"),
		Name:          "default",
		Slug:          "default",
		Scope:         store.TemplateScopeGlobal,
		ScopeID:       "",
		Status:        store.TemplateStatusActive,
		SourceURL:     "",
		ContentHash:   "sha256:stale-july-2026-hash",
		StoragePath:   "templates/global/default",
		StorageBucket: stor.Bucket(),
		StorageURI:    "gs://test-bucket/templates/global/default",
	}
	if err := s.CreateTemplate(ctx, legacy); err != nil {
		t.Fatalf("pre-create legacy default template failed: %v", err)
	}

	opts := BootstrapOptions{
		RepairStorage:   true,
		OverwritePolicy: OverwriteBuiltinManaged,
	}
	rs := srv.templateStore()

	// Restart 1: legacy global default is adopted and updated in place.
	br1 := testBundledResource(storage.ResourceKindTemplate, "default", map[string]string{
		"scion-agent.yaml": "default_harness_config: claude\n",
		"home/.bashrc":     "# v1 bashrc\n",
	})
	r1, err := rs.BootstrapSource(ctx, NewFSResourceSource(br1), opts)
	if err != nil {
		t.Fatalf("restart 1 BootstrapSource failed: %v", err)
	}
	if r1.Updated != 1 || r1.Skipped != 0 || r1.Repaired != 0 || r1.Failed != 0 {
		t.Fatalf("restart 1: got %+v, want Updated=1 Skipped=0 Repaired=0 Failed=0", r1)
	}
	if strings.Contains(logBuf.String(), "skipping non-built-in conflict") {
		t.Errorf("restart 1 unexpectedly logged non-built-in conflict warning:\n%s", logBuf.String())
	}

	after1, err := s.GetTemplateBySlug(ctx, "default", store.TemplateScopeGlobal, "")
	if err != nil {
		t.Fatalf("get template after restart 1: %v", err)
	}
	if !strings.HasPrefix(after1.SourceURL, "builtin://scion/") {
		t.Errorf("restart 1: expected builtin://scion/ SourceURL, got %q", after1.SourceURL)
	}
	if after1.ContentHash == legacy.ContentHash || after1.ContentHash == "" {
		t.Errorf("restart 1: expected updated ContentHash, got %q", after1.ContentHash)
	}
	if len(after1.Files) != 2 {
		t.Errorf("restart 1: expected 2 files, got %d", len(after1.Files))
	}

	// Restart 2: identical bundle is an idempotent no-op.
	r2, err := rs.BootstrapSource(ctx, NewFSResourceSource(br1), opts)
	if err != nil {
		t.Fatalf("restart 2 BootstrapSource failed: %v", err)
	}
	if r2.Skipped != 1 || r2.Updated != 0 || r2.Repaired != 0 || r2.Failed != 0 {
		t.Fatalf("restart 2: got %+v, want Skipped=1 Updated=0 Repaired=0 Failed=0", r2)
	}

	// Restart 3: updated bundle content updates cleanly via IsBuiltinManaged.
	br2 := testBundledResource(storage.ResourceKindTemplate, "default", map[string]string{
		"scion-agent.yaml": "default_harness_config: gemini\n",
		"home/.bashrc":     "# v2 bashrc\n",
	})
	r3, err := rs.BootstrapSource(ctx, NewFSResourceSource(br2), opts)
	if err != nil {
		t.Fatalf("restart 3 BootstrapSource failed: %v", err)
	}
	if r3.Updated != 1 || r3.Skipped != 0 || r3.Repaired != 0 || r3.Failed != 0 {
		t.Fatalf("restart 3: got %+v, want Updated=1 Skipped=0 Repaired=0 Failed=0", r3)
	}

	after3, err := s.GetTemplateBySlug(ctx, "default", store.TemplateScopeGlobal, "")
	if err != nil {
		t.Fatalf("get template after restart 3: %v", err)
	}
	if after3.ContentHash == after1.ContentHash {
		t.Errorf("restart 3: expected ContentHash to change from %q", after1.ContentHash)
	}
	if !IsBuiltinManaged(after3.SourceURL) {
		t.Errorf("restart 3: expected built-in SourceURL, got %q", after3.SourceURL)
	}
}

func TestBootstrapSource_LegacyGlobalDefaultTemplate_HashMatchRepairStorage(t *testing.T) {
	srv, s, stor := testTemplateBootstrapServer(t)
	ctx := context.Background()

	br := testBundledResource(storage.ResourceKindTemplate, "default", map[string]string{
		"scion-agent.yaml": "default_harness_config: claude\n",
		"home/.bashrc":     "# repairable bashrc\n",
	})
	src := NewFSResourceSource(br)
	rs := srv.templateStore()

	// Seed the template with empty SourceURL so files, hash, and storage match
	// a legacy workstation-bootstrapped global "default" row.
	legacyBr := br
	legacyBr.SourceURL = ""
	if _, err := rs.BootstrapSource(ctx, NewFSResourceSource(legacyBr), BootstrapOptions{
		OverwritePolicy: OverwriteBuiltinManaged,
	}); err != nil {
		t.Fatalf("initial legacy seed failed: %v", err)
	}

	tmpl, err := s.GetTemplateBySlug(ctx, "default", store.TemplateScopeGlobal, "")
	if err != nil {
		t.Fatalf("get seeded template: %v", err)
	}
	if tmpl.SourceURL != "" {
		t.Fatalf("precondition failed: expected empty SourceURL, got %q", tmpl.SourceURL)
	}

	// Delete one blob to simulate missing storage object.
	objectPath := blobObjectPath(tmpl, "# repairable bashrc\n")
	if err := stor.Delete(ctx, objectPath); err != nil {
		t.Fatalf("delete blob: %v", err)
	}

	opts := BootstrapOptions{
		RepairStorage:   true,
		OverwritePolicy: OverwriteBuiltinManaged,
	}

	// Restart 1: RepairStorage re-uploads the missing blob despite empty SourceURL.
	r1, err := rs.BootstrapSource(ctx, src, opts)
	if err != nil {
		t.Fatalf("restart 1 BootstrapSource failed: %v", err)
	}
	if r1.Repaired != 1 || r1.Updated != 0 || r1.Skipped != 0 || r1.Failed != 0 {
		t.Fatalf("restart 1: got %+v, want Repaired=1 Updated=0 Skipped=0 Failed=0", r1)
	}

	// Confirm storage validates cleanly after repair.
	repaired, err := s.GetTemplateBySlug(ctx, "default", store.TemplateScopeGlobal, "")
	if err != nil {
		t.Fatalf("get repaired template: %v", err)
	}
	report, err := rs.ValidateStorage(ctx, templateToRecord(repaired))
	if err != nil {
		t.Fatalf("ValidateStorage after repair: %v", err)
	}
	if len(report.Issues) != 0 {
		t.Errorf("expected 0 storage issues after repair, got %v", report.Issues)
	}

	// Restart 2: storage is now intact -> Skipped=1, Repaired=0.
	r2, err := rs.BootstrapSource(ctx, src, opts)
	if err != nil {
		t.Fatalf("restart 2 BootstrapSource failed: %v", err)
	}
	if r2.Skipped != 1 || r2.Repaired != 0 || r2.Updated != 0 || r2.Failed != 0 {
		t.Fatalf("restart 2: got %+v, want Skipped=1 Repaired=0 Updated=0 Failed=0", r2)
	}
}

func TestBootstrapSource_LegacyGlobalDefaultTemplate_HashMatchIntactThenDiff(t *testing.T) {
	srv, s, _ := testTemplateBootstrapServer(t)
	ctx := context.Background()

	br1 := testBundledResource(storage.ResourceKindTemplate, "default", map[string]string{
		"scion-agent.yaml": "default_harness_config: claude\n",
		"home/.bashrc":     "# intact bashrc\n",
	})
	rs := srv.templateStore()

	// Seed with empty SourceURL to simulate a legacy global "default" with
	// intact storage and matching ContentHash.
	legacyBr1 := br1
	legacyBr1.SourceURL = ""
	if _, err := rs.BootstrapSource(ctx, NewFSResourceSource(legacyBr1), BootstrapOptions{
		OverwritePolicy: OverwriteBuiltinManaged,
	}); err != nil {
		t.Fatalf("initial legacy seed failed: %v", err)
	}
	beforeRestart1, err := s.GetTemplateBySlug(ctx, "default", store.TemplateScopeGlobal, "")
	if err != nil {
		t.Fatalf("get seeded template: %v", err)
	}
	if beforeRestart1.SourceURL != "" {
		t.Fatalf("precondition failed: expected empty SourceURL, got %q", beforeRestart1.SourceURL)
	}

	opts := BootstrapOptions{
		RepairStorage:   true,
		OverwritePolicy: OverwriteBuiltinManaged,
	}

	// Restart 1: hash matches and storage is intact -> skip without DB write or SourceURL backfill.
	r1, err := rs.BootstrapSource(ctx, NewFSResourceSource(br1), opts)
	if err != nil {
		t.Fatalf("restart 1 BootstrapSource failed: %v", err)
	}
	if r1.Skipped != 1 || r1.Updated != 0 || r1.Repaired != 0 || r1.Failed != 0 {
		t.Fatalf("restart 1: got %+v, want Skipped=1 Updated=0 Repaired=0 Failed=0", r1)
	}

	afterRestart1, err := s.GetTemplateBySlug(ctx, "default", store.TemplateScopeGlobal, "")
	if err != nil {
		t.Fatalf("get template after restart 1: %v", err)
	}
	if afterRestart1.SourceURL != "" {
		t.Errorf("restart 1: expected SourceURL to remain empty on hash-match skip, got %q", afterRestart1.SourceURL)
	}
	if !afterRestart1.Updated.Equal(beforeRestart1.Updated) {
		t.Errorf("restart 1: expected no DB write (Updated %v -> %v)", beforeRestart1.Updated, afterRestart1.Updated)
	}

	// Restart 2: bundle content changes -> adopts and updates in place, recording builtin:// SourceURL.
	br2 := testBundledResource(storage.ResourceKindTemplate, "default", map[string]string{
		"scion-agent.yaml": "default_harness_config: claude\n",
		"home/.bashrc":     "# updated bashrc\n",
	})
	r2, err := rs.BootstrapSource(ctx, NewFSResourceSource(br2), opts)
	if err != nil {
		t.Fatalf("restart 2 BootstrapSource failed: %v", err)
	}
	if r2.Updated != 1 || r2.Skipped != 0 || r2.Repaired != 0 || r2.Failed != 0 {
		t.Fatalf("restart 2: got %+v, want Updated=1 Skipped=0 Repaired=0 Failed=0", r2)
	}

	afterRestart2, err := s.GetTemplateBySlug(ctx, "default", store.TemplateScopeGlobal, "")
	if err != nil {
		t.Fatalf("get template after restart 2: %v", err)
	}
	if !strings.HasPrefix(afterRestart2.SourceURL, "builtin://scion/") {
		t.Errorf("restart 2: expected builtin://scion/ SourceURL, got %q", afterRestart2.SourceURL)
	}
	if afterRestart2.ContentHash == beforeRestart1.ContentHash {
		t.Errorf("restart 2: expected ContentHash to update from %q", beforeRestart1.ContentHash)
	}
}

func TestBootstrapSource_LegacyEmptySourceURL_Protections(t *testing.T) {
	opts := BootstrapOptions{
		RepairStorage:   true,
		OverwritePolicy: OverwriteBuiltinManaged,
	}

	t.Run("non_builtin_global_template_skipped", func(t *testing.T) {
		srv, s, stor := testTemplateBootstrapServer(t)
		ctx := context.Background()

		existing := &store.Template{
			ID:            tid("custom-agent-template"),
			Name:          "custom-agent",
			Slug:          "custom-agent",
			Scope:         store.TemplateScopeGlobal,
			ScopeID:       "",
			Status:        store.TemplateStatusActive,
			SourceURL:     "",
			ContentHash:   "sha256:custom-hash",
			StoragePath:   "templates/global/custom-agent",
			StorageBucket: stor.Bucket(),
			StorageURI:    "gs://test-bucket/templates/global/custom-agent",
		}
		if err := s.CreateTemplate(ctx, existing); err != nil {
			t.Fatalf("pre-create failed: %v", err)
		}

		br := testBundledResource(storage.ResourceKindTemplate, "custom-agent", map[string]string{
			"scion-agent.yaml": "default_harness_config: claude\n",
		})
		res, err := srv.templateStore().BootstrapSource(ctx, NewFSResourceSource(br), opts)
		if err != nil {
			t.Fatalf("BootstrapSource failed: %v", err)
		}
		if res.Skipped != 1 || res.Updated != 0 {
			t.Fatalf("got %+v, want Skipped=1 Updated=0", res)
		}

		got, err := s.GetTemplateBySlug(ctx, "custom-agent", store.TemplateScopeGlobal, "")
		if err != nil {
			t.Fatal(err)
		}
		if got.SourceURL != "" || got.ContentHash != "sha256:custom-hash" {
			t.Errorf("custom template was modified: SourceURL=%q ContentHash=%q", got.SourceURL, got.ContentHash)
		}
	})

	t.Run("custom_source_url_global_default_skipped", func(t *testing.T) {
		srv, s, stor := testTemplateBootstrapServer(t)
		ctx := context.Background()

		const customURL = "https://github.com/org/templates/default"
		existing := &store.Template{
			ID:            tid("custom-url-default"),
			Name:          "default",
			Slug:          "default",
			Scope:         store.TemplateScopeGlobal,
			ScopeID:       "",
			Status:        store.TemplateStatusActive,
			SourceURL:     customURL,
			ContentHash:   "sha256:org-default-hash",
			StoragePath:   "templates/global/default",
			StorageBucket: stor.Bucket(),
			StorageURI:    "gs://test-bucket/templates/global/default",
		}
		if err := s.CreateTemplate(ctx, existing); err != nil {
			t.Fatalf("pre-create failed: %v", err)
		}

		br := testBundledResource(storage.ResourceKindTemplate, "default", map[string]string{
			"scion-agent.yaml": "default_harness_config: claude\n",
		})
		res, err := srv.templateStore().BootstrapSource(ctx, NewFSResourceSource(br), opts)
		if err != nil {
			t.Fatalf("BootstrapSource failed: %v", err)
		}
		if res.Skipped != 1 || res.Updated != 0 {
			t.Fatalf("got %+v, want Skipped=1 Updated=0", res)
		}

		got, err := s.GetTemplateBySlug(ctx, "default", store.TemplateScopeGlobal, "")
		if err != nil {
			t.Fatal(err)
		}
		if got.SourceURL != customURL || got.ContentHash != "sha256:org-default-hash" {
			t.Errorf("custom-URL default template was modified: SourceURL=%q ContentHash=%q", got.SourceURL, got.ContentHash)
		}
	})

	t.Run("project_scoped_default_template_skipped", func(t *testing.T) {
		srv, s, stor := testTemplateBootstrapServer(t)
		ctx := context.Background()

		const projID = "proj-1"
		existing := &store.Template{
			ID:            tid("proj-default-template"),
			Name:          "default",
			Slug:          "default",
			Scope:         store.TemplateScopeProject,
			ScopeID:       projID,
			Status:        store.TemplateStatusActive,
			SourceURL:     "",
			ContentHash:   "sha256:proj-default-hash",
			StoragePath:   "templates/projects/proj-1/default",
			StorageBucket: stor.Bucket(),
			StorageURI:    "gs://test-bucket/templates/projects/proj-1/default",
		}
		if err := s.CreateTemplate(ctx, existing); err != nil {
			t.Fatalf("pre-create failed: %v", err)
		}

		br := testBundledResource(storage.ResourceKindTemplate, "default", map[string]string{
			"scion-agent.yaml": "default_harness_config: claude\n",
		})
		br.Scope = store.TemplateScopeProject
		br.ScopeID = projID

		res, err := srv.templateStore().BootstrapSource(ctx, NewFSResourceSource(br), opts)
		if err != nil {
			t.Fatalf("BootstrapSource failed: %v", err)
		}
		if res.Skipped != 1 || res.Updated != 0 {
			t.Fatalf("got %+v, want Skipped=1 Updated=0", res)
		}

		got, err := s.GetTemplateBySlug(ctx, "default", store.TemplateScopeProject, projID)
		if err != nil {
			t.Fatal(err)
		}
		if got.SourceURL != "" || got.ContentHash != "sha256:proj-default-hash" {
			t.Errorf("project-scoped default template was modified: SourceURL=%q ContentHash=%q", got.SourceURL, got.ContentHash)
		}
	})

	t.Run("global_builtin_harness_config_skipped", func(t *testing.T) {
		srv, s, stor := testTemplateBootstrapServer(t)
		ctx := context.Background()

		existing := &store.HarnessConfig{
			ID:            tid("legacy-claude-hc"),
			Name:          "claude",
			Slug:          "claude",
			Harness:       "claude",
			Scope:         store.HarnessConfigScopeGlobal,
			ScopeID:       "",
			Status:        store.HarnessConfigStatusActive,
			SourceURL:     "",
			ContentHash:   "sha256:local-claude-hash",
			StoragePath:   "harness-configs/global/claude",
			StorageBucket: stor.Bucket(),
			StorageURI:    "gs://test-bucket/harness-configs/global/claude",
		}
		if err := s.CreateHarnessConfig(ctx, existing); err != nil {
			t.Fatalf("pre-create failed: %v", err)
		}

		br := testBundledResource(storage.ResourceKindHarnessConfig, "claude", map[string]string{
			"config.yaml": "harness: claude\nimage: scion-claude:latest\nuser: scion\n",
		})
		res, err := srv.harnessConfigStore("claude").BootstrapSource(ctx, NewFSResourceSource(br), opts)
		if err != nil {
			t.Fatalf("BootstrapSource failed: %v", err)
		}
		if res.Skipped != 1 || res.Updated != 0 {
			t.Fatalf("got %+v, want Skipped=1 Updated=0", res)
		}

		got, err := s.GetHarnessConfigBySlug(ctx, "claude", store.HarnessConfigScopeGlobal, "")
		if err != nil {
			t.Fatal(err)
		}
		if got.SourceURL != "" || got.ContentHash != "sha256:local-claude-hash" {
			t.Errorf("global harness-config with empty SourceURL was modified: SourceURL=%q ContentHash=%q", got.SourceURL, got.ContentHash)
		}
	})

	t.Run("app_managed_global_default_refused", func(t *testing.T) {
		srv, s, stor := testTemplateBootstrapServer(t)
		ctx := context.Background()

		existing := &store.Template{
			ID:            tid("app-managed-default"),
			Name:          "default",
			Slug:          "default",
			Scope:         store.TemplateScopeGlobal,
			ScopeID:       "",
			Status:        store.TemplateStatusActive,
			SourceURL:     "",
			ManagedBy:     store.ManagedByApp,
			ContentHash:   "sha256:app-managed-hash",
			StoragePath:   "templates/global/default",
			StorageBucket: stor.Bucket(),
			StorageURI:    "gs://test-bucket/templates/global/default",
		}
		if err := s.CreateTemplate(ctx, existing); err != nil {
			t.Fatalf("pre-create failed: %v", err)
		}

		br := testBundledResource(storage.ResourceKindTemplate, "default", map[string]string{
			"scion-agent.yaml": "default_harness_config: claude\n",
		})
		res, err := srv.templateStore().BootstrapSource(ctx, NewFSResourceSource(br), opts)
		if err == nil {
			t.Fatal("expected error refusing app-managed global default template, got nil")
		}
		if res.Failed != 1 || res.Updated != 0 {
			t.Fatalf("got %+v, want Failed=1 Updated=0", res)
		}

		got, err := s.GetTemplateBySlug(ctx, "default", store.TemplateScopeGlobal, "")
		if err != nil {
			t.Fatal(err)
		}
		if got.SourceURL != "" || got.ContentHash != "sha256:app-managed-hash" || got.ManagedBy != store.ManagedByApp {
			t.Errorf("app-managed default template was modified: SourceURL=%q ContentHash=%q ManagedBy=%q",
				got.SourceURL, got.ContentHash, got.ManagedBy)
		}
	})
}

func TestBootstrapBundledResources_LegacyGlobalDefaultAdopted(t *testing.T) {
	srv, s, stor := testTemplateBootstrapServer(t)
	ctx := context.Background()

	var logBuf bytes.Buffer
	srv.resourceLog = slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	legacy := &store.Template{
		ID:            tid("legacy-bundled-default"),
		Name:          "default",
		Slug:          "default",
		Scope:         store.TemplateScopeGlobal,
		ScopeID:       "",
		Status:        store.TemplateStatusActive,
		SourceURL:     "",
		ContentHash:   "sha256:legacy-stale-hash",
		StoragePath:   "templates/global/default",
		StorageBucket: stor.Bucket(),
		StorageURI:    "gs://test-bucket/templates/global/default",
	}
	if err := s.CreateTemplate(ctx, legacy); err != nil {
		t.Fatalf("pre-create legacy default template failed: %v", err)
	}

	opts := BootstrapOptions{
		RepairStorage:   true,
		OverwritePolicy: OverwriteBuiltinManaged,
	}

	// Restart 1: adopts and updates legacy global default template.
	if err := srv.BootstrapBundledResources(ctx, opts); err != nil {
		t.Fatalf("restart 1 BootstrapBundledResources failed: %v", err)
	}
	if strings.Contains(logBuf.String(), "skipping non-built-in conflict") {
		t.Errorf("restart 1 unexpectedly logged non-built-in conflict warning:\n%s", logBuf.String())
	}

	after1, err := s.GetTemplateBySlug(ctx, "default", store.TemplateScopeGlobal, "")
	if err != nil {
		t.Fatalf("get default template after restart 1: %v", err)
	}
	if !strings.HasPrefix(after1.SourceURL, "builtin://scion/") {
		t.Errorf("restart 1: expected builtin://scion/ SourceURL, got %q", after1.SourceURL)
	}
	if after1.ContentHash == legacy.ContentHash || after1.ContentHash == "" {
		t.Errorf("restart 1: expected updated ContentHash, got %q", after1.ContentHash)
	}
	if len(after1.Files) == 0 {
		t.Error("restart 1: expected bundled template files to be uploaded")
	}

	// Restart 2: idempotent no-op.
	if err := srv.BootstrapBundledResources(ctx, opts); err != nil {
		t.Fatalf("restart 2 BootstrapBundledResources failed: %v", err)
	}
	after2, err := s.GetTemplateBySlug(ctx, "default", store.TemplateScopeGlobal, "")
	if err != nil {
		t.Fatalf("get default template after restart 2: %v", err)
	}
	if after2.ContentHash != after1.ContentHash || !after2.Updated.Equal(after1.Updated) {
		t.Errorf("restart 2: expected idempotent no-op (hash %q->%q, updated %v->%v)",
			after1.ContentHash, after2.ContentHash, after1.Updated, after2.Updated)
	}
}
