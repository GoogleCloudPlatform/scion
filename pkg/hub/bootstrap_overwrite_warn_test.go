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
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func overwriteWarnRecords(h *levelCapturingHandler) []slog.Record {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []slog.Record
	for _, r := range h.records {
		if strings.Contains(r.Message, "hub record replaced from local disk copy") {
			out = append(out, r)
		}
	}
	return out
}

// ptone/scion#611 & ptone/scion#3131: workstation bootstrap must stay quiet on
// first import, unchanged re-runs, and local-only disk changes, and WARN with
// oldHash/newHash/lastImportHash only when the hub record was edited since the
// last import.
func TestBootstrapHarnessConfigsFromDir_OverwriteWarnsWithHashes(t *testing.T) {
	srv, s, _ := testTemplateBootstrapServer(t)
	ctx := context.Background()
	h := &levelCapturingHandler{}
	srv.resourceLog = slog.New(h)

	dir := makeHarnessConfigDir(t, "ws-claude", map[string]string{
		"config.yaml": "harness: claude\n",
	})
	// First bootstrap: no warning, marker persisted.
	require.NoError(t, srv.BootstrapHarnessConfigsFromDir(ctx, dir))
	assert.Empty(t, overwriteWarnRecords(h), "first bootstrap must not warn")

	v1, err := s.GetHarnessConfigBySlug(ctx, "ws-claude", store.HarnessConfigScopeGlobal, "")
	require.NoError(t, err)
	markers, err := srv.loadBootstrapImportHashes(ctx)
	require.NoError(t, err)
	gotMarker, ok := markers.Get(storage.ResourceKindHarnessConfig, "ws-claude")
	require.True(t, ok)
	assert.Equal(t, v1.ContentHash, gotMarker)

	// Unchanged disk copy: no overwrite, no warning.
	require.NoError(t, srv.BootstrapHarnessConfigsFromDir(ctx, dir))
	assert.Empty(t, overwriteWarnRecords(h), "an unchanged re-import must not warn")

	// Local-only change: hub record still matches last import, so no warning.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "ws-claude", "config.yaml"),
		[]byte("harness: claude\nimage: local-v2:latest\n"), 0644))
	require.NoError(t, srv.BootstrapHarnessConfigsFromDir(ctx, dir))
	assert.Empty(t, overwriteWarnRecords(h), "a local-only change must not warn")

	v2, err := s.GetHarnessConfigBySlug(ctx, "ws-claude", store.HarnessConfigScopeGlobal, "")
	require.NoError(t, err)
	require.NotEqual(t, v1.ContentHash, v2.ContentHash)
	v2Hash := v2.ContentHash

	// Simulate a hub-side edit (e.g. web UI or API content commit).
	hubEditedHash := "sha256:hub-edited-harness-config"
	precond := harnessConfigCommitPrecondition(v2)
	v2.ContentHash = hubEditedHash
	require.NoError(t, s.UpdateHarnessConfigContent(ctx, v2, precond))
	edited, err := s.GetHarnessConfigBySlug(ctx, "ws-claude", store.HarnessConfigScopeGlobal, "")
	require.NoError(t, err)
	require.Equal(t, hubEditedHash, edited.ContentHash)

	// Next bootstrap overwrites the hub-side edit from disk -> must WARN.
	require.NoError(t, srv.BootstrapHarnessConfigsFromDir(ctx, dir))

	after, err := s.GetHarnessConfigBySlug(ctx, "ws-claude", store.HarnessConfigScopeGlobal, "")
	require.NoError(t, err)
	require.NotEqual(t, hubEditedHash, after.ContentHash)

	found := overwriteWarnRecords(h)
	require.Len(t, found, 1)
	assert.Equal(t, slog.LevelWarn, found[0].Level)
	oldHash, ok := recordAttr(found[0], "oldHash")
	require.True(t, ok)
	assert.Equal(t, hubEditedHash, oldHash.String())
	newHash, ok := recordAttr(found[0], "newHash")
	require.True(t, ok)
	assert.Equal(t, after.ContentHash, newHash.String())
	lastImport, ok := recordAttr(found[0], "lastImportHash")
	require.True(t, ok)
	assert.Equal(t, v2Hash, lastImport.String(), "lastImportHash should reflect the hash imported before the hub edit")
	kind, ok := recordAttr(found[0], "kind")
	require.True(t, ok)
	assert.Equal(t, "harness-config", kind.String())

	// Subsequent local-only change after the warning must stay quiet because
	// the marker was updated to after.ContentHash.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "ws-claude", "config.yaml"),
		[]byte("harness: claude\nimage: local-v3:latest\n"), 0644))
	require.NoError(t, srv.BootstrapHarnessConfigsFromDir(ctx, dir))
	assert.Len(t, overwriteWarnRecords(h), 1, "subsequent local-only change must not warn again")
}

// Same for templates: hub-side template edits warn; local-only changes do not.
func TestBootstrapTemplatesFromDir_OverwriteWarnsWithHashes(t *testing.T) {
	srv, s, _ := testTemplateBootstrapServer(t)
	ctx := context.Background()
	h := &levelCapturingHandler{}
	srv.templateLog = slog.New(h)

	dir := makeTemplateDir(t, "ws-tmpl", map[string]string{
		"scion-agent.yaml": "default_harness_config: claude\n",
	})
	// First bootstrap: no warning, marker persisted.
	require.NoError(t, srv.BootstrapTemplatesFromDir(ctx, dir))
	assert.Empty(t, overwriteWarnRecords(h), "first bootstrap must not warn")

	v1, err := s.GetTemplateBySlug(ctx, "ws-tmpl", string(store.TemplateScopeGlobal), "")
	require.NoError(t, err)
	markers, err := srv.loadBootstrapImportHashes(ctx)
	require.NoError(t, err)
	gotMarker, ok := markers.Get(storage.ResourceKindTemplate, "ws-tmpl")
	require.True(t, ok)
	assert.Equal(t, v1.ContentHash, gotMarker)

	// Unchanged disk copy: no overwrite, no warning.
	require.NoError(t, srv.BootstrapTemplatesFromDir(ctx, dir))
	assert.Empty(t, overwriteWarnRecords(h), "an unchanged re-import must not warn")

	// Local-only change: hub record still matches last import, so no warning.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "ws-tmpl", "scion-agent.yaml"),
		[]byte("default_harness_config: claude\nmodel: local-v2\n"), 0644))
	require.NoError(t, srv.BootstrapTemplatesFromDir(ctx, dir))
	assert.Empty(t, overwriteWarnRecords(h), "a local-only change must not warn")

	v2, err := s.GetTemplateBySlug(ctx, "ws-tmpl", string(store.TemplateScopeGlobal), "")
	require.NoError(t, err)
	require.NotEqual(t, v1.ContentHash, v2.ContentHash)
	v2Hash := v2.ContentHash

	// Simulate a hub-side edit (e.g. web UI or API content commit).
	hubEditedHash := "sha256:hub-edited-template"
	precond := store.TemplateContentPrecondition{ContentHash: v2Hash, Layout: v2.Layout}
	v2.ContentHash = hubEditedHash
	require.NoError(t, s.UpdateTemplateContent(ctx, v2, precond))
	edited, err := s.GetTemplateBySlug(ctx, "ws-tmpl", string(store.TemplateScopeGlobal), "")
	require.NoError(t, err)
	require.Equal(t, hubEditedHash, edited.ContentHash)

	// Next bootstrap overwrites the hub-side edit from disk -> must WARN.
	require.NoError(t, srv.BootstrapTemplatesFromDir(ctx, dir))

	after, err := s.GetTemplateBySlug(ctx, "ws-tmpl", string(store.TemplateScopeGlobal), "")
	require.NoError(t, err)
	require.NotEqual(t, hubEditedHash, after.ContentHash)

	found := overwriteWarnRecords(h)
	require.Len(t, found, 1)
	assert.Equal(t, slog.LevelWarn, found[0].Level)
	oldHash, ok := recordAttr(found[0], "oldHash")
	require.True(t, ok)
	assert.Equal(t, hubEditedHash, oldHash.String())
	newHash, ok := recordAttr(found[0], "newHash")
	require.True(t, ok)
	assert.Equal(t, after.ContentHash, newHash.String())
	lastImport, ok := recordAttr(found[0], "lastImportHash")
	require.True(t, ok)
	assert.Equal(t, v2Hash, lastImport.String())
	kind, ok := recordAttr(found[0], "kind")
	require.True(t, ok)
	assert.Equal(t, "template", kind.String())

	// Subsequent local-only change after the warning must stay quiet.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "ws-tmpl", "scion-agent.yaml"),
		[]byte("default_harness_config: claude\nmodel: local-v3\n"), 0644))
	require.NoError(t, srv.BootstrapTemplatesFromDir(ctx, dir))
	assert.Len(t, overwriteWarnRecords(h), 1, "subsequent local-only change must not warn again")
}

// Existing installs that predate the last-import hash marker must behave
// conservatively: warn if the first run after upgrade overwrites a differing
// hub row, and backfill the marker without warning if disk and hub already
// match.
func TestBootstrapHarnessConfigsFromDir_PreExistingNoMarker(t *testing.T) {
	t.Run("differs_warns_conservatively_then_tracks", func(t *testing.T) {
		srv, s, _ := testTemplateBootstrapServer(t)
		ctx := context.Background()
		h := &levelCapturingHandler{}
		srv.resourceLog = slog.New(h)

		dir := makeHarnessConfigDir(t, "ws-legacy-hc", map[string]string{
			"config.yaml": "harness: claude\n",
		})
		require.NoError(t, srv.BootstrapHarnessConfigsFromDir(ctx, dir))
		// Remove marker row to simulate an existing install before this feature.
		require.NoError(t, s.DeleteHubSetting(ctx, bootstrapImportHashesSection))

		require.NoError(t, os.WriteFile(filepath.Join(dir, "ws-legacy-hc", "config.yaml"),
			[]byte("harness: claude\nimage: changed:v2\n"), 0644))
		require.NoError(t, srv.BootstrapHarnessConfigsFromDir(ctx, dir))

		found := overwriteWarnRecords(h)
		require.Len(t, found, 1, "missing marker must warn conservatively on overwrite")
		lastImport, ok := recordAttr(found[0], "lastImportHash")
		require.True(t, ok)
		assert.Empty(t, lastImport.String())

		// Next local-only change now has a marker and must stay quiet.
		require.NoError(t, os.WriteFile(filepath.Join(dir, "ws-legacy-hc", "config.yaml"),
			[]byte("harness: claude\nimage: changed:v3\n"), 0644))
		require.NoError(t, srv.BootstrapHarnessConfigsFromDir(ctx, dir))
		assert.Len(t, overwriteWarnRecords(h), 1)
	})

	t.Run("matches_backfills_marker_without_warning", func(t *testing.T) {
		srv, s, _ := testTemplateBootstrapServer(t)
		ctx := context.Background()
		h := &levelCapturingHandler{}
		srv.resourceLog = slog.New(h)

		dir := makeHarnessConfigDir(t, "ws-backfill-hc", map[string]string{
			"config.yaml": "harness: claude\n",
		})
		require.NoError(t, srv.BootstrapHarnessConfigsFromDir(ctx, dir))
		require.NoError(t, s.DeleteHubSetting(ctx, bootstrapImportHashesSection))

		// Unchanged run backfills the marker quietly.
		require.NoError(t, srv.BootstrapHarnessConfigsFromDir(ctx, dir))
		assert.Empty(t, overwriteWarnRecords(h))

		// Subsequent local-only change must not warn.
		require.NoError(t, os.WriteFile(filepath.Join(dir, "ws-backfill-hc", "config.yaml"),
			[]byte("harness: claude\nimage: changed:v2\n"), 0644))
		require.NoError(t, srv.BootstrapHarnessConfigsFromDir(ctx, dir))
		assert.Empty(t, overwriteWarnRecords(h))
	})
}

func TestBootstrapTemplatesFromDir_PreExistingNoMarker(t *testing.T) {
	t.Run("differs_warns_conservatively_then_tracks", func(t *testing.T) {
		srv, s, _ := testTemplateBootstrapServer(t)
		ctx := context.Background()
		h := &levelCapturingHandler{}
		srv.templateLog = slog.New(h)

		dir := makeTemplateDir(t, "ws-legacy-tmpl", map[string]string{
			"scion-agent.yaml": "default_harness_config: claude\n",
		})
		require.NoError(t, srv.BootstrapTemplatesFromDir(ctx, dir))
		require.NoError(t, s.DeleteHubSetting(ctx, bootstrapImportHashesSection))

		require.NoError(t, os.WriteFile(filepath.Join(dir, "ws-legacy-tmpl", "scion-agent.yaml"),
			[]byte("default_harness_config: claude\nmodel: v2\n"), 0644))
		require.NoError(t, srv.BootstrapTemplatesFromDir(ctx, dir))

		found := overwriteWarnRecords(h)
		require.Len(t, found, 1, "missing marker must warn conservatively on overwrite")
		lastImport, ok := recordAttr(found[0], "lastImportHash")
		require.True(t, ok)
		assert.Empty(t, lastImport.String())

		// Next local-only change now has a marker and must stay quiet.
		require.NoError(t, os.WriteFile(filepath.Join(dir, "ws-legacy-tmpl", "scion-agent.yaml"),
			[]byte("default_harness_config: claude\nmodel: v3\n"), 0644))
		require.NoError(t, srv.BootstrapTemplatesFromDir(ctx, dir))
		assert.Len(t, overwriteWarnRecords(h), 1)
	})

	t.Run("matches_backfills_marker_without_warning", func(t *testing.T) {
		srv, s, _ := testTemplateBootstrapServer(t)
		ctx := context.Background()
		h := &levelCapturingHandler{}
		srv.templateLog = slog.New(h)

		dir := makeTemplateDir(t, "ws-backfill-tmpl", map[string]string{
			"scion-agent.yaml": "default_harness_config: claude\n",
		})
		require.NoError(t, srv.BootstrapTemplatesFromDir(ctx, dir))
		require.NoError(t, s.DeleteHubSetting(ctx, bootstrapImportHashesSection))

		require.NoError(t, srv.BootstrapTemplatesFromDir(ctx, dir))
		assert.Empty(t, overwriteWarnRecords(h))

		require.NoError(t, os.WriteFile(filepath.Join(dir, "ws-backfill-tmpl", "scion-agent.yaml"),
			[]byte("default_harness_config: claude\nmodel: v2\n"), 0644))
		require.NoError(t, srv.BootstrapTemplatesFromDir(ctx, dir))
		assert.Empty(t, overwriteWarnRecords(h))
	})
}

func TestBootstrapImportHashes_CorruptRowFailsClosed(t *testing.T) {
	srv, s, _ := testTemplateBootstrapServer(t)
	ctx := context.Background()
	h := &levelCapturingHandler{}
	srv.resourceLog = slog.New(h)

	dir := makeHarnessConfigDir(t, "ws-corrupt-hc", map[string]string{
		"config.yaml": "harness: claude\n",
	})
	require.NoError(t, srv.BootstrapHarnessConfigsFromDir(ctx, dir))

	// Corrupt the stored marker row.
	_, err := s.UpsertHubSetting(ctx, bootstrapImportHashesSection, json.RawMessage(`"not-an-object"`), "test", -1, "seeded")
	require.NoError(t, err)
	beforeRow, err := s.GetHubSetting(ctx, bootstrapImportHashesSection)
	require.NoError(t, err)

	require.NoError(t, os.WriteFile(filepath.Join(dir, "ws-corrupt-hc", "config.yaml"),
		[]byte("harness: claude\nimage: changed:v2\n"), 0644))
	require.NoError(t, srv.BootstrapHarnessConfigsFromDir(ctx, dir))

	// Conservative warning fires, and the corrupt row is left untouched.
	assert.Len(t, overwriteWarnRecords(h), 1)
	afterRow, err := s.GetHubSetting(ctx, bootstrapImportHashesSection)
	require.NoError(t, err)
	assert.Equal(t, beforeRow.Revision, afterRow.Revision)
	assert.Equal(t, beforeRow.Value, afterRow.Value)
}

func TestResourceStoreBootstrap_ReturnsContentHash(t *testing.T) {
	srv, s, _ := testTemplateBootstrapServer(t)
	ctx := context.Background()

	hcRoot := makeHarnessConfigDir(t, "ret-hc", map[string]string{
		"config.yaml": "harness: claude\n",
	})
	hcDir := filepath.Join(hcRoot, "ret-hc")
	rs := srv.harnessConfigStore("claude")

	changed, hash1, err := rs.Bootstrap(ctx, "ret-hc", hcDir, store.HarnessConfigScopeGlobal, "", "", false)
	require.NoError(t, err)
	assert.True(t, changed)
	require.NotEmpty(t, hash1)
	row, err := s.GetHarnessConfigBySlug(ctx, "ret-hc", store.HarnessConfigScopeGlobal, "")
	require.NoError(t, err)
	assert.Equal(t, row.ContentHash, hash1)

	// Unchanged re-run returns changed=false and the same content hash.
	changed, hashSame, err := rs.Bootstrap(ctx, "ret-hc", hcDir, store.HarnessConfigScopeGlobal, "", "", false)
	require.NoError(t, err)
	assert.False(t, changed)
	assert.Equal(t, hash1, hashSame)

	// Updated content returns changed=true and the new content hash.
	require.NoError(t, os.WriteFile(filepath.Join(hcDir, "config.yaml"),
		[]byte("harness: claude\nimage: v2:latest\n"), 0644))
	changed, hash2, err := rs.Bootstrap(ctx, "ret-hc", hcDir, store.HarnessConfigScopeGlobal, "", "", false)
	require.NoError(t, err)
	assert.True(t, changed)
	require.NotEmpty(t, hash2)
	assert.NotEqual(t, hash1, hash2)
	row2, err := s.GetHarnessConfigBySlug(ctx, "ret-hc", store.HarnessConfigScopeGlobal, "")
	require.NoError(t, err)
	assert.Equal(t, row2.ContentHash, hash2)

	// Same for templates.
	tmplRoot := makeTemplateDir(t, "ret-tmpl", map[string]string{
		"scion-agent.yaml": "default_harness_config: claude\n",
	})
	tmplDir := filepath.Join(tmplRoot, "ret-tmpl")
	trs := srv.templateStore()

	tChanged, tHash1, err := trs.Bootstrap(ctx, "ret-tmpl", tmplDir, store.TemplateScopeGlobal, "", "", false)
	require.NoError(t, err)
	assert.True(t, tChanged)
	require.NotEmpty(t, tHash1)
	tRow, err := s.GetTemplateBySlug(ctx, "ret-tmpl", string(store.TemplateScopeGlobal), "")
	require.NoError(t, err)
	assert.Equal(t, tRow.ContentHash, tHash1)

	tChanged, tHashSame, err := trs.Bootstrap(ctx, "ret-tmpl", tmplDir, store.TemplateScopeGlobal, "", "", false)
	require.NoError(t, err)
	assert.False(t, tChanged)
	assert.Equal(t, tHash1, tHashSame)

	require.NoError(t, os.WriteFile(filepath.Join(tmplDir, "scion-agent.yaml"),
		[]byte("default_harness_config: claude\nmodel: v2\n"), 0644))
	tChanged, tHash2, err := trs.Bootstrap(ctx, "ret-tmpl", tmplDir, store.TemplateScopeGlobal, "", "", false)
	require.NoError(t, err)
	assert.True(t, tChanged)
	require.NotEmpty(t, tHash2)
	assert.NotEqual(t, tHash1, tHash2)
	tRow2, err := s.GetTemplateBySlug(ctx, "ret-tmpl", string(store.TemplateScopeGlobal), "")
	require.NoError(t, err)
	assert.Equal(t, tRow2.ContentHash, tHash2)
}

func TestSaveBootstrapImportHashes_RevisionConflictMergeRetry(t *testing.T) {
	t.Run("merges_concurrent_writer_and_succeeds", func(t *testing.T) {
		srv, s, _ := testTemplateBootstrapServer(t)
		ctx := context.Background()

		var attempts atomic.Int32
		_, fault := installStoreFault(t, srv, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
			return &hubstorefakes.HookStore{
				Store: inner,
				Fault: f,
				OnUpsertHubSetting: func(ctx context.Context, section string, value json.RawMessage, updatedBy string, expectedRevision int64, origin string) (*store.HubSetting, error) {
					if section == bootstrapImportHashesSection && attempts.Add(1) == 1 {
						// Simulate a concurrent writer advancing the revision
						// with its own template hash before our write lands.
						concurrentDoc, err := json.Marshal(bootstrapImportHashesDoc{
							SchemaVersion: bootstrapImportHashesSchemaVersion,
							Templates: map[string]string{
								"existing-tmpl": "sha256:initial",
								"tmpl-b":        "sha256:tmpl-b-v1",
							},
						})
						if err != nil {
							return nil, err
						}
						if _, err := inner.UpsertHubSetting(ctx, section, concurrentDoc, "concurrent-writer", expectedRevision, "seeded"); err != nil {
							return nil, err
						}
					}
					return inner.UpsertHubSetting(ctx, section, value, updatedBy, expectedRevision, origin)
				},
			}
		})

		// Seed an initial marker row while the fault is disarmed.
		seedDoc, err := json.Marshal(bootstrapImportHashesDoc{
			SchemaVersion: bootstrapImportHashesSchemaVersion,
			Templates: map[string]string{
				"existing-tmpl": "sha256:initial",
			},
		})
		require.NoError(t, err)
		_, err = s.UpsertHubSetting(ctx, bootstrapImportHashesSection, seedDoc, "test", 0, "seeded")
		require.NoError(t, err)

		h, err := srv.loadBootstrapImportHashes(ctx)
		require.NoError(t, err)
		h.Set(storage.ResourceKindHarnessConfig, "hc-a", "sha256:hc-a-v1")

		fault.Arm()
		require.NoError(t, srv.saveBootstrapImportHashes(ctx, h))

		assert.Equal(t, int32(2), attempts.Load(), "expected one revision conflict followed by a merged retry")
		assert.False(t, h.dirty)

		// Both the concurrent writer's update and our update must survive in
		// the stored row and in the updated in-memory view.
		reloaded, err := srv.loadBootstrapImportHashes(ctx)
		require.NoError(t, err)

		gotExisting, ok := reloaded.Get(storage.ResourceKindTemplate, "existing-tmpl")
		require.True(t, ok)
		assert.Equal(t, "sha256:initial", gotExisting)

		gotConcurrent, ok := reloaded.Get(storage.ResourceKindTemplate, "tmpl-b")
		require.True(t, ok)
		assert.Equal(t, "sha256:tmpl-b-v1", gotConcurrent)

		gotOurs, ok := reloaded.Get(storage.ResourceKindHarnessConfig, "hc-a")
		require.True(t, ok)
		assert.Equal(t, "sha256:hc-a-v1", gotOurs)

		memConcurrent, ok := h.Get(storage.ResourceKindTemplate, "tmpl-b")
		require.True(t, ok)
		assert.Equal(t, "sha256:tmpl-b-v1", memConcurrent)
	})

	t.Run("terminates_after_max_attempts", func(t *testing.T) {
		srv, _, _ := testTemplateBootstrapServer(t)
		ctx := context.Background()

		var attempts atomic.Int32
		_, fault := installStoreFault(t, srv, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
			return &hubstorefakes.HookStore{
				Store: inner,
				Fault: f,
				OnUpsertHubSetting: func(ctx context.Context, section string, value json.RawMessage, updatedBy string, expectedRevision int64, origin string) (*store.HubSetting, error) {
					if section == bootstrapImportHashesSection {
						attempts.Add(1)
						return nil, store.ErrRevisionConflict
					}
					return inner.UpsertHubSetting(ctx, section, value, updatedBy, expectedRevision, origin)
				},
			}
		})

		h := newBootstrapImportHashes()
		h.Set(storage.ResourceKindHarnessConfig, "hc-loop", "sha256:v1")

		fault.Arm()
		err := srv.saveBootstrapImportHashes(ctx, h)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "too many revision conflicts")
		assert.Equal(t, int32(bootstrapImportHashesMaxAttempts), attempts.Load())
		assert.True(t, h.dirty)
	})
}

func TestBootstrap_FailedSyncDoesNotUpdateMarker(t *testing.T) {
	t.Run("harness_config", func(t *testing.T) {
		srv, s, stor := testTemplateBootstrapServer(t)
		ctx := context.Background()
		h := &levelCapturingHandler{}
		srv.resourceLog = slog.New(h)

		dir := makeHarnessConfigDir(t, "ws-fail-hc", map[string]string{
			"config.yaml": "harness: claude\n",
		})
		require.NoError(t, srv.BootstrapHarnessConfigsFromDir(ctx, dir))

		v1, err := s.GetHarnessConfigBySlug(ctx, "ws-fail-hc", store.HarnessConfigScopeGlobal, "")
		require.NoError(t, err)
		v1Hash := v1.ContentHash

		// Edit local file, then fail storage uploads during sync.
		require.NoError(t, os.WriteFile(filepath.Join(dir, "ws-fail-hc", "config.yaml"),
			[]byte("harness: claude\nimage: fail-v2:latest\n"), 0644))
		srv.SetStorage(&failingUploadStorage{mockStorage: stor})
		require.NoError(t, srv.BootstrapHarnessConfigsFromDir(ctx, dir))

		assert.Empty(t, overwriteWarnRecords(h), "failed sync must not emit overwrite warning")
		afterFail, err := s.GetHarnessConfigBySlug(ctx, "ws-fail-hc", store.HarnessConfigScopeGlobal, "")
		require.NoError(t, err)
		assert.Equal(t, v1Hash, afterFail.ContentHash)

		markers, err := srv.loadBootstrapImportHashes(ctx)
		require.NoError(t, err)
		gotMarker, ok := markers.Get(storage.ResourceKindHarnessConfig, "ws-fail-hc")
		require.True(t, ok)
		assert.Equal(t, v1Hash, gotMarker, "failed sync must leave last-import marker unchanged")

		// Restoring storage lets the retry succeed quietly as a local-only change.
		srv.SetStorage(stor)
		require.NoError(t, srv.BootstrapHarnessConfigsFromDir(ctx, dir))
		assert.Empty(t, overwriteWarnRecords(h), "retry after failed sync must not warn")

		v2, err := s.GetHarnessConfigBySlug(ctx, "ws-fail-hc", store.HarnessConfigScopeGlobal, "")
		require.NoError(t, err)
		require.NotEqual(t, v1Hash, v2.ContentHash)
		markers, err = srv.loadBootstrapImportHashes(ctx)
		require.NoError(t, err)
		gotMarker, ok = markers.Get(storage.ResourceKindHarnessConfig, "ws-fail-hc")
		require.True(t, ok)
		assert.Equal(t, v2.ContentHash, gotMarker)
	})

	t.Run("template", func(t *testing.T) {
		srv, s, stor := testTemplateBootstrapServer(t)
		ctx := context.Background()
		h := &levelCapturingHandler{}
		srv.templateLog = slog.New(h)

		dir := makeTemplateDir(t, "ws-fail-tmpl", map[string]string{
			"scion-agent.yaml": "default_harness_config: claude\n",
		})
		require.NoError(t, srv.BootstrapTemplatesFromDir(ctx, dir))

		v1, err := s.GetTemplateBySlug(ctx, "ws-fail-tmpl", string(store.TemplateScopeGlobal), "")
		require.NoError(t, err)
		v1Hash := v1.ContentHash

		// Edit local file, then fail storage uploads during sync.
		require.NoError(t, os.WriteFile(filepath.Join(dir, "ws-fail-tmpl", "scion-agent.yaml"),
			[]byte("default_harness_config: claude\nmodel: fail-v2\n"), 0644))
		srv.SetStorage(&failingUploadStorage{mockStorage: stor})
		require.NoError(t, srv.BootstrapTemplatesFromDir(ctx, dir))

		assert.Empty(t, overwriteWarnRecords(h), "failed sync must not emit overwrite warning")
		afterFail, err := s.GetTemplateBySlug(ctx, "ws-fail-tmpl", string(store.TemplateScopeGlobal), "")
		require.NoError(t, err)
		assert.Equal(t, v1Hash, afterFail.ContentHash)

		markers, err := srv.loadBootstrapImportHashes(ctx)
		require.NoError(t, err)
		gotMarker, ok := markers.Get(storage.ResourceKindTemplate, "ws-fail-tmpl")
		require.True(t, ok)
		assert.Equal(t, v1Hash, gotMarker, "failed sync must leave last-import marker unchanged")

		// Restoring storage lets the retry succeed quietly as a local-only change.
		srv.SetStorage(stor)
		require.NoError(t, srv.BootstrapTemplatesFromDir(ctx, dir))
		assert.Empty(t, overwriteWarnRecords(h), "retry after failed sync must not warn")

		v2, err := s.GetTemplateBySlug(ctx, "ws-fail-tmpl", string(store.TemplateScopeGlobal), "")
		require.NoError(t, err)
		require.NotEqual(t, v1Hash, v2.ContentHash)
		markers, err = srv.loadBootstrapImportHashes(ctx)
		require.NoError(t, err)
		gotMarker, ok = markers.Get(storage.ResourceKindTemplate, "ws-fail-tmpl")
		require.True(t, ok)
		assert.Equal(t, v2.ContentHash, gotMarker)
	})
}

func TestBootstrap_BothHubAndLocalEditedWarns(t *testing.T) {
	t.Run("harness_config", func(t *testing.T) {
		srv, s, _ := testTemplateBootstrapServer(t)
		ctx := context.Background()
		h := &levelCapturingHandler{}
		srv.resourceLog = slog.New(h)

		dir := makeHarnessConfigDir(t, "ws-both-hc", map[string]string{
			"config.yaml": "harness: claude\n",
		})
		require.NoError(t, srv.BootstrapHarnessConfigsFromDir(ctx, dir))

		v1, err := s.GetHarnessConfigBySlug(ctx, "ws-both-hc", store.HarnessConfigScopeGlobal, "")
		require.NoError(t, err)
		v1Hash := v1.ContentHash

		// Edit on the hub side AND edit on local disk to a distinct third version.
		hubEditedHash := "sha256:hub-edited-both-hc"
		precond := harnessConfigCommitPrecondition(v1)
		v1.ContentHash = hubEditedHash
		require.NoError(t, s.UpdateHarnessConfigContent(ctx, v1, precond))

		require.NoError(t, os.WriteFile(filepath.Join(dir, "ws-both-hc", "config.yaml"),
			[]byte("harness: claude\nimage: local-diverged:v2\n"), 0644))

		require.NoError(t, srv.BootstrapHarnessConfigsFromDir(ctx, dir))

		after, err := s.GetHarnessConfigBySlug(ctx, "ws-both-hc", store.HarnessConfigScopeGlobal, "")
		require.NoError(t, err)
		require.NotEqual(t, v1Hash, after.ContentHash)
		require.NotEqual(t, hubEditedHash, after.ContentHash)

		found := overwriteWarnRecords(h)
		require.Len(t, found, 1, "editing both hub and local disk must warn")
		oldHash, ok := recordAttr(found[0], "oldHash")
		require.True(t, ok)
		assert.Equal(t, hubEditedHash, oldHash.String())
		newHash, ok := recordAttr(found[0], "newHash")
		require.True(t, ok)
		assert.Equal(t, after.ContentHash, newHash.String())
		lastImport, ok := recordAttr(found[0], "lastImportHash")
		require.True(t, ok)
		assert.Equal(t, v1Hash, lastImport.String())

		// Subsequent local-only edit stays quiet now that the marker tracks v2.
		require.NoError(t, os.WriteFile(filepath.Join(dir, "ws-both-hc", "config.yaml"),
			[]byte("harness: claude\nimage: local-diverged:v3\n"), 0644))
		require.NoError(t, srv.BootstrapHarnessConfigsFromDir(ctx, dir))
		assert.Len(t, overwriteWarnRecords(h), 1)
	})

	t.Run("template", func(t *testing.T) {
		srv, s, _ := testTemplateBootstrapServer(t)
		ctx := context.Background()
		h := &levelCapturingHandler{}
		srv.templateLog = slog.New(h)

		dir := makeTemplateDir(t, "ws-both-tmpl", map[string]string{
			"scion-agent.yaml": "default_harness_config: claude\n",
		})
		require.NoError(t, srv.BootstrapTemplatesFromDir(ctx, dir))

		v1, err := s.GetTemplateBySlug(ctx, "ws-both-tmpl", string(store.TemplateScopeGlobal), "")
		require.NoError(t, err)
		v1Hash := v1.ContentHash

		// Edit on the hub side AND edit on local disk to a distinct third version.
		hubEditedHash := "sha256:hub-edited-both-tmpl"
		precond := store.TemplateContentPrecondition{ContentHash: v1Hash, Layout: v1.Layout}
		v1.ContentHash = hubEditedHash
		require.NoError(t, s.UpdateTemplateContent(ctx, v1, precond))

		require.NoError(t, os.WriteFile(filepath.Join(dir, "ws-both-tmpl", "scion-agent.yaml"),
			[]byte("default_harness_config: claude\nmodel: local-diverged-v2\n"), 0644))

		require.NoError(t, srv.BootstrapTemplatesFromDir(ctx, dir))

		after, err := s.GetTemplateBySlug(ctx, "ws-both-tmpl", string(store.TemplateScopeGlobal), "")
		require.NoError(t, err)
		require.NotEqual(t, v1Hash, after.ContentHash)
		require.NotEqual(t, hubEditedHash, after.ContentHash)

		found := overwriteWarnRecords(h)
		require.Len(t, found, 1, "editing both hub and local disk must warn")
		oldHash, ok := recordAttr(found[0], "oldHash")
		require.True(t, ok)
		assert.Equal(t, hubEditedHash, oldHash.String())
		newHash, ok := recordAttr(found[0], "newHash")
		require.True(t, ok)
		assert.Equal(t, after.ContentHash, newHash.String())
		lastImport, ok := recordAttr(found[0], "lastImportHash")
		require.True(t, ok)
		assert.Equal(t, v1Hash, lastImport.String())

		// Subsequent local-only edit stays quiet now that the marker tracks v2.
		require.NoError(t, os.WriteFile(filepath.Join(dir, "ws-both-tmpl", "scion-agent.yaml"),
			[]byte("default_harness_config: claude\nmodel: local-diverged-v3\n"), 0644))
		require.NoError(t, srv.BootstrapTemplatesFromDir(ctx, dir))
		assert.Len(t, overwriteWarnRecords(h), 1)
	})
}
