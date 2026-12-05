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
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	entharnessconfig "github.com/GoogleCloudPlatform/scion/pkg/ent/harnessconfig"
	enttemplate "github.com/GoogleCloudPlatform/scion/pkg/ent/template"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestTemplateStore(t *testing.T) *TemplateStore {
	t.Helper()
	client := enttest.NewClient(t)
	return NewTemplateStore(client)
}

// =============================================================================
// Template tests
// =============================================================================

func TestCreateAndGetTemplate(t *testing.T) {
	ts := newTestTemplateStore(t)
	ctx := context.Background()

	tmpl := &store.Template{
		ID:          uuid.New().String(),
		Name:        "claude",
		Slug:        "claude",
		Harness:     "claude",
		Scope:       store.TemplateScopeGlobal,
		ContentHash: "abc123",
		Files:       []store.TemplateFile{{Path: "home/.bashrc", Size: 10, Hash: "h"}},
	}
	require.NoError(t, ts.CreateTemplate(ctx, tmpl))
	assert.Equal(t, store.TemplateStatusActive, tmpl.Status, "empty status defaults to active")
	assert.False(t, tmpl.Created.IsZero())

	got, err := ts.GetTemplate(ctx, tmpl.ID)
	require.NoError(t, err)
	assert.Equal(t, "claude", got.Name)
	assert.Equal(t, "abc123", got.ContentHash)
	require.Len(t, got.Files, 1)
	assert.Equal(t, "home/.bashrc", got.Files[0].Path)
}

func TestTemplateSourceCommit_RoundTripAndMetadataPreservation(t *testing.T) {
	ts := newTestTemplateStore(t)
	ctx := context.Background()

	const commit1 = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const commit2 = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

	tmpl := &store.Template{
		ID:           uuid.New().String(),
		Name:         "from-gh",
		Slug:         "from-gh",
		Harness:      "claude",
		Scope:        store.TemplateScopeGlobal,
		ContentHash:  "sha256:h1",
		SourceURL:    "https://github.com/acme/repo/tree/main/.scion/templates/from-gh",
		SourceCommit: commit1,
	}
	require.NoError(t, ts.CreateTemplate(ctx, tmpl))

	got, err := ts.GetTemplate(ctx, tmpl.ID)
	require.NoError(t, err)
	assert.Equal(t, commit1, got.SourceCommit)

	// Metadata update (UpdateTemplate) must not touch source_commit even if the
	// caller passes a different value.
	got.Description = "updated description"
	got.SourceCommit = ""
	require.NoError(t, ts.UpdateTemplate(ctx, got))

	afterMeta, err := ts.GetTemplate(ctx, tmpl.ID)
	require.NoError(t, err)
	assert.Equal(t, "updated description", afterMeta.Description)
	assert.Equal(t, commit1, afterMeta.SourceCommit)

	// Content update (UpdateTemplateContent) writes source_commit.
	afterMeta.ContentHash = "sha256:h2"
	afterMeta.SourceCommit = commit2
	require.NoError(t, ts.UpdateTemplateContent(ctx, afterMeta, store.TemplateContentPrecondition{
		ContentHash: "sha256:h1",
		Layout:      afterMeta.Layout,
	}))

	afterContent, err := ts.GetTemplate(ctx, tmpl.ID)
	require.NoError(t, err)
	assert.Equal(t, commit2, afterContent.SourceCommit)

	// Clearing source_commit via UpdateTemplateContent persists empty string.
	afterContent.ContentHash = "sha256:h3"
	afterContent.SourceCommit = ""
	require.NoError(t, ts.UpdateTemplateContent(ctx, afterContent, store.TemplateContentPrecondition{
		ContentHash: "sha256:h2",
		Layout:      afterContent.Layout,
	}))

	afterClear, err := ts.GetTemplate(ctx, tmpl.ID)
	require.NoError(t, err)
	assert.Empty(t, afterClear.SourceCommit)
}

func TestGetTemplateNotFound(t *testing.T) {
	ts := newTestTemplateStore(t)
	_, err := ts.GetTemplate(context.Background(), uuid.New().String())
	assert.ErrorIs(t, err, store.ErrNotFound)
}

func TestTemplateAndHarnessConfigListKeysetPagination(t *testing.T) {
	ts := newTestTemplateStore(t)
	ctx := context.Background()
	created := time.Date(2026, 8, 24, 1, 0, 0, 0, time.UTC)

	for _, id := range []string{
		uuid.MustParse("00000000-0000-0000-0000-000000000001").String(),
		uuid.MustParse("00000000-0000-0000-0000-000000000002").String(),
		uuid.MustParse("00000000-0000-0000-0000-000000000003").String(),
	} {
		require.NoError(t, ts.CreateTemplate(ctx, &store.Template{ID: id, Name: "template-" + id, Slug: "template-" + id, Harness: "codex", Scope: store.TemplateScopeGlobal, Created: created}))
		require.NoError(t, ts.CreateHarnessConfig(ctx, &store.HarnessConfig{ID: id, Name: "config-" + id, Slug: "config-" + id, Harness: "codex", Scope: store.HarnessConfigScopeGlobal, Created: created}))
	}

	templates, err := ts.ListTemplates(ctx, store.TemplateFilter{}, store.ListOptions{Limit: 2})
	require.NoError(t, err)
	require.Len(t, templates.Items, 2)
	require.NotEmpty(t, templates.NextCursor)
	moreTemplates, err := ts.ListTemplates(ctx, store.TemplateFilter{}, store.ListOptions{Limit: 2, Cursor: templates.NextCursor})
	require.NoError(t, err)
	require.Len(t, moreTemplates.Items, 1)
	assert.NotEqual(t, templates.Items[0].ID, moreTemplates.Items[0].ID)
	assert.NotEqual(t, templates.Items[1].ID, moreTemplates.Items[0].ID)
	require.NoError(t, ts.DeleteTemplate(ctx, templates.Items[1].ID))
	afterDeletedTemplate, err := ts.ListTemplates(ctx, store.TemplateFilter{}, store.ListOptions{Limit: 2, Cursor: templates.NextCursor})
	require.NoError(t, err)
	assert.Equal(t, moreTemplates.Items[0].ID, afterDeletedTemplate.Items[0].ID, "cursor must survive deletion of its source row")

	configs, err := ts.ListHarnessConfigs(ctx, store.HarnessConfigFilter{}, store.ListOptions{Limit: 2})
	require.NoError(t, err)
	require.Len(t, configs.Items, 2)
	require.NotEmpty(t, configs.NextCursor)
	moreConfigs, err := ts.ListHarnessConfigs(ctx, store.HarnessConfigFilter{}, store.ListOptions{Limit: 2, Cursor: configs.NextCursor})
	require.NoError(t, err)
	require.Len(t, moreConfigs.Items, 1)
	assert.NotEqual(t, configs.Items[0].ID, moreConfigs.Items[0].ID)
	assert.NotEqual(t, configs.Items[1].ID, moreConfigs.Items[0].ID)
	require.NoError(t, ts.DeleteHarnessConfig(ctx, configs.Items[1].ID))
	afterDeletedConfig, err := ts.ListHarnessConfigs(ctx, store.HarnessConfigFilter{}, store.ListOptions{Limit: 2, Cursor: configs.NextCursor})
	require.NoError(t, err)
	assert.Equal(t, moreConfigs.Items[0].ID, afterDeletedConfig.Items[0].ID, "cursor must survive deletion of its source row")

	bound, err := ts.ListTemplates(ctx, store.TemplateFilter{}, store.ListOptions{Limit: 1, CursorBinding: "templates-filter-a"})
	require.NoError(t, err)
	_, err = ts.ListTemplates(ctx, store.TemplateFilter{}, store.ListOptions{Limit: 1, Cursor: bound.NextCursor, CursorBinding: "templates-filter-b"})
	assert.Error(t, err, "a cursor must not be reusable with a different filter binding")

	_, err = ts.ListTemplates(ctx, store.TemplateFilter{}, store.ListOptions{Limit: 1, Cursor: "not-a-cursor"})
	assert.Error(t, err)
	_, err = ts.ListHarnessConfigs(ctx, store.HarnessConfigFilter{}, store.ListOptions{Limit: 1, Cursor: "not-a-cursor"})
	assert.Error(t, err)
}

func TestCreateTemplateDuplicateID(t *testing.T) {
	ts := newTestTemplateStore(t)
	ctx := context.Background()

	id := uuid.New().String()
	require.NoError(t, ts.CreateTemplate(ctx, &store.Template{ID: id, Name: "a", Slug: "a", Harness: "claude", Scope: "global"}))
	err := ts.CreateTemplate(ctx, &store.Template{ID: id, Name: "b", Slug: "b", Harness: "claude", Scope: "global"})
	assert.ErrorIs(t, err, store.ErrAlreadyExists)
}

func TestGetTemplateBySlug(t *testing.T) {
	ts := newTestTemplateStore(t)
	ctx := context.Background()

	projectID := uuid.New().String()
	tmpl := &store.Template{
		ID: uuid.New().String(), Name: "custom", Slug: "custom", Harness: "gemini",
		Scope: store.TemplateScopeProject, ScopeID: projectID,
	}
	require.NoError(t, ts.CreateTemplate(ctx, tmpl))

	got, err := ts.GetTemplateBySlug(ctx, "custom", store.TemplateScopeProject, projectID)
	require.NoError(t, err)
	assert.Equal(t, tmpl.ID, got.ID)

	_, err = ts.GetTemplateBySlug(ctx, "custom", store.TemplateScopeProject, uuid.New().String())
	assert.ErrorIs(t, err, store.ErrNotFound)
}

// TestGetTemplateBySlugLegacyProjectID verifies the backwards-compat path where
// a project-scoped template was stored with project_id rather than scope_id.
func TestGetTemplateBySlugLegacyProjectID(t *testing.T) {
	ts := newTestTemplateStore(t)
	ctx := context.Background()

	projectID := uuid.New().String()
	tmpl := &store.Template{
		ID: uuid.New().String(), Name: "legacy", Slug: "legacy", Harness: "claude",
		Scope: store.TemplateScopeProject, ProjectID: projectID, // scope_id intentionally empty
	}
	require.NoError(t, ts.CreateTemplate(ctx, tmpl))

	got, err := ts.GetTemplateBySlug(ctx, "legacy", store.TemplateScopeProject, projectID)
	require.NoError(t, err)
	assert.Equal(t, tmpl.ID, got.ID)
}

func TestUpdateTemplate(t *testing.T) {
	ts := newTestTemplateStore(t)
	ctx := context.Background()

	tmpl := &store.Template{ID: uuid.New().String(), Name: "old", Slug: "old", Harness: "claude", Scope: "global", Status: store.TemplateStatusActive}
	require.NoError(t, ts.CreateTemplate(ctx, tmpl))

	tmpl.Name = "new"
	tmpl.Status = store.TemplateStatusArchived
	require.NoError(t, ts.UpdateTemplate(ctx, tmpl))

	got, err := ts.GetTemplate(ctx, tmpl.ID)
	require.NoError(t, err)
	assert.Equal(t, "new", got.Name)
	// Status is written by the commit path (UpdateTemplateContent), not by
	// the metadata update (ptone/scion#4967).
	assert.Equal(t, store.TemplateStatusActive, got.Status)
}

// TestTemplateMetadataUpdate_KeepsSourceURLAndStatus: a metadata write from
// a stale read does not revert a concurrent commit's source URL or status
// (ptone/scion#4967).
func TestTemplateMetadataUpdate_KeepsSourceURLAndStatus(t *testing.T) {
	ts := newTestTemplateStore(t)
	ctx := context.Background()

	tmpl := &store.Template{
		ID: uuid.New().String(), Name: "src", Slug: "src", Harness: "claude", Scope: "global",
		Status: store.TemplateStatusPending, SourceURL: "https://example.com/source/v1",
	}
	require.NoError(t, ts.CreateTemplate(ctx, tmpl))
	stale := *tmpl

	content := *tmpl
	content.SourceURL = "https://example.com/source/v2"
	content.Status = store.TemplateStatusActive
	content.ContentHash = "sha256:h1"
	require.NoError(t, ts.UpdateTemplateContent(ctx, &content, store.TemplateContentPrecondition{}))

	stale.Name = "renamed"
	require.NoError(t, ts.UpdateTemplate(ctx, &stale))

	got, err := ts.GetTemplate(ctx, tmpl.ID)
	require.NoError(t, err)
	assert.Equal(t, "renamed", got.Name)
	assert.Equal(t, "https://example.com/source/v2", got.SourceURL, "metadata write must not revert the commit's source URL")
	assert.Equal(t, store.TemplateStatusActive, got.Status, "metadata write must not revert the commit's status")
}

// TestTemplateAgentConfigRoundTrip covers the derived agent_config column
// (ptone/scion#4217): a snapshot survives create, get, update and list, and a
// nil snapshot reads back as nil (not an empty config) and clears the column.
func TestTemplateAgentConfigRoundTrip(t *testing.T) {
	ts := newTestTemplateStore(t)
	ctx := context.Background()

	detached := false
	snap := &api.ScionConfig{
		Harness:              "claude",
		DefaultHarnessConfig: "claude-web",
		Model:                "opus",
		Detached:             &detached,
		Env:                  map[string]string{"FOO": "bar"},
		Skills:               []api.SkillReference{{URI: "hub:review"}},
	}
	tmpl := &store.Template{
		ID: uuid.New().String(), Name: "snap", Slug: "snap", Harness: "claude",
		DefaultHarnessConfig: "claude-web", Scope: store.TemplateScopeGlobal,
		Status: store.TemplateStatusActive, AgentConfig: snap,
	}
	require.NoError(t, ts.CreateTemplate(ctx, tmpl))

	got, err := ts.GetTemplate(ctx, tmpl.ID)
	require.NoError(t, err)
	assert.Equal(t, snap, got.AgentConfig, "create/get round trip")

	got.AgentConfig.Model = "sonnet"
	got.AgentConfig.HarnessConfig = "claude-alt"
	require.NoError(t, ts.UpdateTemplateContent(ctx, got, store.TemplateContentPrecondition{ContentHash: got.ContentHash}))
	again, err := ts.GetTemplateBySlug(ctx, "snap", store.TemplateScopeGlobal, "")
	require.NoError(t, err)
	require.NotNil(t, again.AgentConfig)
	assert.Equal(t, "sonnet", again.AgentConfig.Model)
	assert.Equal(t, "claude-alt", again.AgentConfig.HarnessConfig)

	list, err := ts.ListTemplates(ctx, store.TemplateFilter{Scope: store.TemplateScopeGlobal}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	require.Len(t, list.Items, 1)
	require.NotNil(t, list.Items[0].AgentConfig)
	assert.Equal(t, "sonnet", list.Items[0].AgentConfig.Model)

	again.AgentConfig = nil
	require.NoError(t, ts.UpdateTemplateContent(ctx, again, store.TemplateContentPrecondition{ContentHash: again.ContentHash}))
	cleared, err := ts.GetTemplate(ctx, tmpl.ID)
	require.NoError(t, err)
	assert.Nil(t, cleared.AgentConfig, "nil snapshot clears the column")

	// A row created without a snapshot reads back nil.
	plain := &store.Template{ID: uuid.New().String(), Name: "plain", Slug: "plain", Harness: "claude", Scope: store.TemplateScopeGlobal}
	require.NoError(t, ts.CreateTemplate(ctx, plain))
	gotPlain, err := ts.GetTemplate(ctx, plain.ID)
	require.NoError(t, err)
	assert.Nil(t, gotPlain.AgentConfig)
}

// TestSetTemplateAgentConfig: the snapshot backfill writes only agent_config,
// only while the row has none and still matches the content hash and
// layout, and leaves every other column (Updated, Status) as stored
// (ptone/scion#4222).
func TestSetTemplateAgentConfig(t *testing.T) {
	ts := newTestTemplateStore(t)
	ctx := context.Background()

	tmpl := &store.Template{
		ID: uuid.New().String(), Name: "bf", Slug: "bf", Harness: "claude",
		Scope: store.TemplateScopeGlobal, Status: store.TemplateStatusActive,
		ContentHash: "hash-1", Layout: store.TemplateLayoutBlobs,
	}
	require.NoError(t, ts.CreateTemplate(ctx, tmpl))
	before, err := ts.GetTemplate(ctx, tmpl.ID)
	require.NoError(t, err)
	want := store.TemplateContentPrecondition{ContentHash: "hash-1", Layout: store.TemplateLayoutBlobs}

	ok, err := ts.SetTemplateAgentConfig(ctx, tmpl.ID, &api.ScionConfig{Model: "snap"}, store.TemplateContentPrecondition{ContentHash: "other", Layout: store.TemplateLayoutBlobs})
	require.NoError(t, err)
	assert.False(t, ok, "a content hash mismatch writes nothing")
	ok, err = ts.SetTemplateAgentConfig(ctx, tmpl.ID, &api.ScionConfig{Model: "snap"}, store.TemplateContentPrecondition{ContentHash: "hash-1"})
	require.NoError(t, err)
	assert.False(t, ok, "a layout mismatch writes nothing")
	ok, err = ts.SetTemplateAgentConfig(ctx, tmpl.ID, nil, want)
	require.NoError(t, err)
	assert.False(t, ok, "a nil snapshot writes nothing")

	ok, err = ts.SetTemplateAgentConfig(ctx, tmpl.ID, &api.ScionConfig{Model: "snap"}, want)
	require.NoError(t, err)
	assert.True(t, ok)
	got, err := ts.GetTemplate(ctx, tmpl.ID)
	require.NoError(t, err)
	require.NotNil(t, got.AgentConfig)
	assert.Equal(t, "snap", got.AgentConfig.Model)
	assert.True(t, before.Updated.Equal(got.Updated), "Updated is kept")
	assert.Equal(t, before.Status, got.Status)
	assert.Equal(t, before.ContentHash, got.ContentHash)

	ok, err = ts.SetTemplateAgentConfig(ctx, tmpl.ID, &api.ScionConfig{Model: "second"}, want)
	require.NoError(t, err)
	assert.False(t, ok, "a row that has a snapshot is not overwritten")
	got, err = ts.GetTemplate(ctx, tmpl.ID)
	require.NoError(t, err)
	assert.Equal(t, "snap", got.AgentConfig.Model)

	ok, err = ts.SetTemplateAgentConfig(ctx, uuid.New().String(), &api.ScionConfig{Model: "x"}, want)
	require.NoError(t, err)
	assert.False(t, ok, "a missing row writes nothing")
}

// TestSetTemplateAgentConfigLosesToRacingMetadataEdit: a metadata edit that
// commits after SetTemplateAgentConfig read the row, and before its
// conditional UPDATE runs, wins. The snapshot is not written and the row
// keeps the edit's Updated time instead of the older one the store read
// (ptone/scion#4674). TestSetTemplateAgentConfig and
// TestSetTemplateAgentConfigNonCanonicalUpdatedText cover the other side: an
// unchanged row still matches the Updated precondition.
func TestSetTemplateAgentConfigLosesToRacingMetadataEdit(t *testing.T) {
	ts := newTestTemplateStore(t)
	ctx := context.Background()

	tmpl := &store.Template{
		ID: uuid.New().String(), Name: "race", Slug: "race", Harness: "claude",
		Scope: store.TemplateScopeGlobal, Status: store.TemplateStatusActive,
		ContentHash: "hash-1", Layout: store.TemplateLayoutBlobs,
	}
	require.NoError(t, ts.CreateTemplate(ctx, tmpl))
	before, err := ts.GetTemplate(ctx, tmpl.ID)
	require.NoError(t, err)
	uid, err := uuid.Parse(tmpl.ID)
	require.NoError(t, err)
	// A fixed later time, so the racing value differs from the stored one
	// at any storage precision.
	raced := before.Updated.Add(time.Second)

	// The snapshot write is the only bulk Update in this test; the racing
	// edit (an UpdateOne, as UpdateTemplate issues) runs once, just before
	// it, after SetTemplateAgentConfig has read the row.
	racedOnce := false
	ts.client.Template.Use(func(next ent.Mutator) ent.Mutator {
		return ent.MutateFunc(func(ctx context.Context, m ent.Mutation) (ent.Value, error) {
			if m.Op() == ent.OpUpdate && !racedOnce {
				racedOnce = true
				if err := ts.client.Template.UpdateOneID(uid).
					SetDescription("raced edit").
					SetUpdated(raced).
					Exec(ctx); err != nil {
					return nil, err
				}
			}
			return next.Mutate(ctx, m)
		})
	})

	ok, err := ts.SetTemplateAgentConfig(ctx, tmpl.ID, &api.ScionConfig{Model: "snap"},
		store.TemplateContentPrecondition{ContentHash: "hash-1", Layout: store.TemplateLayoutBlobs})
	require.NoError(t, err)
	require.True(t, racedOnce, "the racing edit ran")
	assert.False(t, ok, "a row whose Updated time changed after the read is not written")

	got, err := ts.GetTemplate(ctx, tmpl.ID)
	require.NoError(t, err)
	assert.True(t, raced.Equal(got.Updated), "the racing edit's Updated time is kept: got %v, want %v", got.Updated, raced)
	assert.Equal(t, "raced edit", got.Description)
	assert.Nil(t, got.AgentConfig, "the snapshot is not written")
}

// TestSetTemplateAgentConfigNonCanonicalUpdatedText: on SQLite, a row whose
// stored updated text is in any of the forms below, including non-canonical
// ones, and names the same instant still matches the Updated precondition:
// the snapshot is written and updated still names that instant
// (ptone/scion#4674). The non-canonical forms are what the raw-text compare
// is for; see rawStoredText.
func TestSetTemplateAgentConfigNonCanonicalUpdatedText(t *testing.T) {
	enttest.SkipOnPostgres(t, "writes non-canonical SQLite TEXT timestamps; Postgres stores timestamptz")
	for name, form := range nonCanonicalUpdatedForms {
		t.Run(name, func(t *testing.T) {
			ts := newTestTemplateStore(t)
			ctx := context.Background()
			tmpl := &store.Template{
				ID: uuid.New().String(), Name: "nc", Slug: "nc", Harness: "claude",
				Scope: store.TemplateScopeGlobal, Status: store.TemplateStatusActive,
				ContentHash: "hash-1", Layout: store.TemplateLayoutBlobs,
			}
			require.NoError(t, ts.CreateTemplate(ctx, tmpl))
			uid, err := uuid.Parse(tmpl.ID)
			require.NoError(t, err)
			before, err := ts.GetTemplate(ctx, tmpl.ID)
			require.NoError(t, err)
			inst := before.Updated
			require.NoError(t, ts.client.Driver().Exec(ctx,
				"UPDATE templates SET updated = ? WHERE id = ?", []any{form(inst), uid}, nil))
			raw, found, err := rawStoredText(ctx, ts.client.Driver(), "templates", "id", "updated", uid)
			require.NoError(t, err)
			require.True(t, found)
			require.Equal(t, form(inst), raw, "the non-canonical text is what is stored")
			reread, err := ts.GetTemplate(ctx, tmpl.ID)
			require.NoError(t, err)
			require.True(t, inst.Equal(reread.Updated), "the driver reads the same instant back")

			ok, err := ts.SetTemplateAgentConfig(ctx, tmpl.ID, &api.ScionConfig{Model: "snap"},
				store.TemplateContentPrecondition{ContentHash: "hash-1", Layout: store.TemplateLayoutBlobs})
			require.NoError(t, err)
			assert.True(t, ok, "an unchanged row with non-canonical updated text is written")

			got, err := ts.GetTemplate(ctx, tmpl.ID)
			require.NoError(t, err)
			require.NotNil(t, got.AgentConfig)
			assert.Equal(t, "snap", got.AgentConfig.Model)
			assert.True(t, inst.Equal(got.Updated), "updated still names the same instant")
		})
	}
}

func TestUpdateTemplateNotFound(t *testing.T) {
	ts := newTestTemplateStore(t)
	tmpl := &store.Template{ID: uuid.New().String(), Name: "ghost", Slug: "ghost", Harness: "claude", Scope: "global", Status: "active"}
	err := ts.UpdateTemplate(context.Background(), tmpl)
	assert.ErrorIs(t, err, store.ErrNotFound)
}

func TestDeleteTemplate(t *testing.T) {
	ts := newTestTemplateStore(t)
	ctx := context.Background()

	tmpl := &store.Template{ID: uuid.New().String(), Name: "del", Slug: "del", Harness: "claude", Scope: "global"}
	require.NoError(t, ts.CreateTemplate(ctx, tmpl))
	require.NoError(t, ts.DeleteTemplate(ctx, tmpl.ID))
	_, err := ts.GetTemplate(ctx, tmpl.ID)
	assert.ErrorIs(t, err, store.ErrNotFound)
	assert.ErrorIs(t, ts.DeleteTemplate(ctx, tmpl.ID), store.ErrNotFound)
}

func TestDeleteTemplatesByScope(t *testing.T) {
	ts := newTestTemplateStore(t)
	ctx := context.Background()

	scopeID := uuid.New().String()
	for i, n := range []string{"a", "b", "c"} {
		require.NoError(t, ts.CreateTemplate(ctx, &store.Template{
			ID: uuid.New().String(), Name: n, Slug: n, Harness: "claude",
			Scope: store.TemplateScopeProject, ScopeID: scopeID, Status: "active",
		}))
		_ = i
	}
	// Different scope survives.
	require.NoError(t, ts.CreateTemplate(ctx, &store.Template{
		ID: uuid.New().String(), Name: "other", Slug: "other", Harness: "claude",
		Scope: store.TemplateScopeProject, ScopeID: uuid.New().String(), Status: "active",
	}))

	n, err := ts.DeleteTemplatesByScope(ctx, store.TemplateScopeProject, scopeID)
	require.NoError(t, err)
	assert.Equal(t, 3, n)
}

func TestListTemplatesPagination(t *testing.T) {
	ts := newTestTemplateStore(t)
	ctx := context.Background()

	for i := 0; i < 5; i++ {
		require.NoError(t, ts.CreateTemplate(ctx, &store.Template{
			ID: uuid.New().String(), Name: uuid.NewString(), Slug: uuid.NewString(), Harness: "claude", Scope: "global", Status: "active",
		}))
	}

	all, err := ts.ListTemplates(ctx, store.TemplateFilter{}, store.ListOptions{})
	require.NoError(t, err)
	assert.Len(t, all.Items, 5)
	assert.Equal(t, 5, all.TotalCount)

	page, err := ts.ListTemplates(ctx, store.TemplateFilter{}, store.ListOptions{Limit: 2})
	require.NoError(t, err)
	assert.Len(t, page.Items, 2)
	assert.Equal(t, 5, page.TotalCount, "TotalCount independent of limit")
}

func TestListTemplatesFilterByHarness(t *testing.T) {
	ts := newTestTemplateStore(t)
	ctx := context.Background()

	require.NoError(t, ts.CreateTemplate(ctx, &store.Template{ID: uuid.New().String(), Name: "c", Slug: "c", Harness: "claude", Scope: "global", Status: "active"}))
	require.NoError(t, ts.CreateTemplate(ctx, &store.Template{ID: uuid.New().String(), Name: "g", Slug: "g", Harness: "gemini", Scope: "global", Status: "active"}))

	res, err := ts.ListTemplates(ctx, store.TemplateFilter{Harness: "gemini"}, store.ListOptions{})
	require.NoError(t, err)
	require.Len(t, res.Items, 1)
	assert.Equal(t, "gemini", res.Items[0].Harness)
}

// TestListTemplatesProjectScopeIncludesGlobal verifies the projectId-without-scope
// filter returns global plus the project's own templates, but not other projects'.
func TestListTemplatesProjectScopeIncludesGlobal(t *testing.T) {
	ts := newTestTemplateStore(t)
	ctx := context.Background()

	projectID := uuid.New().String()
	require.NoError(t, ts.CreateTemplate(ctx, &store.Template{ID: uuid.New().String(), Name: "global1", Slug: "global1", Harness: "claude", Scope: store.TemplateScopeGlobal, Status: "active"}))
	require.NoError(t, ts.CreateTemplate(ctx, &store.Template{ID: uuid.New().String(), Name: "proj1", Slug: "proj1", Harness: "claude", Scope: store.TemplateScopeProject, ScopeID: projectID, Status: "active"}))
	require.NoError(t, ts.CreateTemplate(ctx, &store.Template{ID: uuid.New().String(), Name: "otherproj", Slug: "otherproj", Harness: "claude", Scope: store.TemplateScopeProject, ScopeID: uuid.New().String(), Status: "active"}))

	res, err := ts.ListTemplates(ctx, store.TemplateFilter{ProjectID: projectID}, store.ListOptions{})
	require.NoError(t, err)
	assert.Equal(t, 2, res.TotalCount, "should see global + own project, not other project")
}

func TestListTemplatesSearch(t *testing.T) {
	ts := newTestTemplateStore(t)
	ctx := context.Background()

	require.NoError(t, ts.CreateTemplate(ctx, &store.Template{ID: uuid.New().String(), Name: "Production Web", Slug: "prod-web", Harness: "claude", Scope: "global", Status: "active"}))
	require.NoError(t, ts.CreateTemplate(ctx, &store.Template{ID: uuid.New().String(), Name: "Staging", Slug: "staging", Harness: "claude", Scope: "global", Status: "active", Description: "production-like"}))
	require.NoError(t, ts.CreateTemplate(ctx, &store.Template{ID: uuid.New().String(), Name: "Dev", Slug: "dev", Harness: "claude", Scope: "global", Status: "active"}))

	res, err := ts.ListTemplates(ctx, store.TemplateFilter{Search: "produc"}, store.ListOptions{})
	require.NoError(t, err)
	assert.Equal(t, 2, res.TotalCount, "case-insensitive search matches name and description")
}

// =============================================================================
// HarnessConfig tests
// =============================================================================

func TestCreateAndGetHarnessConfig(t *testing.T) {
	ts := newTestTemplateStore(t)
	ctx := context.Background()

	hc := &store.HarnessConfig{
		ID:          uuid.New().String(),
		Name:        "claude-web",
		Slug:        "claude-web",
		Harness:     "claude",
		Scope:       store.HarnessConfigScopeGlobal,
		ContentHash: "h1",
		Config:      &store.HarnessConfigData{Harness: "claude", Model: "opus", Env: map[string]string{"A": "B"}},
	}
	require.NoError(t, ts.CreateHarnessConfig(ctx, hc))
	assert.Equal(t, store.HarnessConfigStatusActive, hc.Status)
	assert.False(t, hc.Created.IsZero())

	got, err := ts.GetHarnessConfig(ctx, hc.ID)
	require.NoError(t, err)
	assert.Equal(t, "claude-web", got.Name)
	require.NotNil(t, got.Config)
	assert.Equal(t, "opus", got.Config.Model)
	assert.Equal(t, "B", got.Config.Env["A"])
}

func TestGetHarnessConfigBySlug(t *testing.T) {
	ts := newTestTemplateStore(t)
	ctx := context.Background()

	scopeID := uuid.New().String()
	hc := &store.HarnessConfig{ID: uuid.New().String(), Name: "x", Slug: "x", Harness: "claude", Scope: store.HarnessConfigScopeProject, ScopeID: scopeID}
	require.NoError(t, ts.CreateHarnessConfig(ctx, hc))

	got, err := ts.GetHarnessConfigBySlug(ctx, "x", store.HarnessConfigScopeProject, scopeID)
	require.NoError(t, err)
	assert.Equal(t, hc.ID, got.ID)

	_, err = ts.GetHarnessConfigBySlug(ctx, "x", store.HarnessConfigScopeProject, uuid.New().String())
	assert.ErrorIs(t, err, store.ErrNotFound)
}

func TestUpdateHarnessConfig(t *testing.T) {
	ts := newTestTemplateStore(t)
	ctx := context.Background()

	hc := &store.HarnessConfig{ID: uuid.New().String(), Name: "old", Slug: "old", Harness: "claude", Scope: "global", Status: "active"}
	require.NoError(t, ts.CreateHarnessConfig(ctx, hc))

	hc.Name = "new"
	hc.Config = &store.HarnessConfigData{Model: "haiku"}
	require.NoError(t, ts.UpdateHarnessConfig(ctx, hc))

	got, err := ts.GetHarnessConfig(ctx, hc.ID)
	require.NoError(t, err)
	assert.Equal(t, "new", got.Name)
	// Config is a content column: the metadata update leaves it alone
	// (ptone/scion#4219).
	assert.Nil(t, got.Config)
}

func TestUpdateHarnessConfigNotFound(t *testing.T) {
	ts := newTestTemplateStore(t)
	hc := &store.HarnessConfig{ID: uuid.New().String(), Name: "ghost", Slug: "ghost", Harness: "claude", Scope: "global", Status: "active"}
	err := ts.UpdateHarnessConfig(context.Background(), hc)
	assert.ErrorIs(t, err, store.ErrNotFound)
}

func TestDeleteHarnessConfig(t *testing.T) {
	ts := newTestTemplateStore(t)
	ctx := context.Background()

	hc := &store.HarnessConfig{ID: uuid.New().String(), Name: "del", Slug: "del", Harness: "claude", Scope: "global"}
	require.NoError(t, ts.CreateHarnessConfig(ctx, hc))
	require.NoError(t, ts.DeleteHarnessConfig(ctx, hc.ID))
	_, err := ts.GetHarnessConfig(ctx, hc.ID)
	assert.ErrorIs(t, err, store.ErrNotFound)
}

func TestDeleteHarnessConfigsByScope(t *testing.T) {
	ts := newTestTemplateStore(t)
	ctx := context.Background()

	scopeID := uuid.New().String()
	for _, n := range []string{"a", "b"} {
		require.NoError(t, ts.CreateHarnessConfig(ctx, &store.HarnessConfig{ID: uuid.New().String(), Name: n, Slug: n, Harness: "claude", Scope: store.HarnessConfigScopeProject, ScopeID: scopeID, Status: "active"}))
	}
	n, err := ts.DeleteHarnessConfigsByScope(ctx, store.HarnessConfigScopeProject, scopeID)
	require.NoError(t, err)
	assert.Equal(t, 2, n)
}

func TestListHarnessConfigsPaginationAndFilter(t *testing.T) {
	ts := newTestTemplateStore(t)
	ctx := context.Background()

	for i := 0; i < 4; i++ {
		require.NoError(t, ts.CreateHarnessConfig(ctx, &store.HarnessConfig{ID: uuid.New().String(), Name: uuid.NewString(), Slug: uuid.NewString(), Harness: "claude", Scope: "global", Status: "active"}))
	}
	require.NoError(t, ts.CreateHarnessConfig(ctx, &store.HarnessConfig{ID: uuid.New().String(), Name: "g", Slug: "g", Harness: "gemini", Scope: "global", Status: "active"}))

	all, err := ts.ListHarnessConfigs(ctx, store.HarnessConfigFilter{}, store.ListOptions{})
	require.NoError(t, err)
	assert.Equal(t, 5, all.TotalCount)

	page, err := ts.ListHarnessConfigs(ctx, store.HarnessConfigFilter{}, store.ListOptions{Limit: 2})
	require.NoError(t, err)
	assert.Len(t, page.Items, 2)
	assert.Equal(t, 5, page.TotalCount)

	gemini, err := ts.ListHarnessConfigs(ctx, store.HarnessConfigFilter{Harness: "gemini"}, store.ListOptions{})
	require.NoError(t, err)
	require.Len(t, gemini.Items, 1)
	assert.Equal(t, "gemini", gemini.Items[0].Harness)
}

// TestUpdateTemplate_LeavesContentColumns: a metadata update written from a
// stale read cannot revert a concurrent commit's content (ptone/scion#4221).
func TestUpdateTemplate_LeavesContentColumns(t *testing.T) {
	ts := newTestTemplateStore(t)
	ctx := context.Background()

	tmpl := &store.Template{
		ID: uuid.New().String(), Name: "meta", Slug: "meta", Harness: "claude", Scope: store.TemplateScopeGlobal,
		Status: store.TemplateStatusActive, ContentHash: "sha256:h0",
		Files: []store.TemplateFile{{Path: "a.md", Size: 1, Hash: "sha256:a"}},
	}
	require.NoError(t, ts.CreateTemplate(ctx, tmpl))
	stale, err := ts.GetTemplate(ctx, tmpl.ID)
	require.NoError(t, err)

	committed, err := ts.GetTemplate(ctx, tmpl.ID)
	require.NoError(t, err)
	committed.Files = []store.TemplateFile{{Path: "a.md", Size: 1, Hash: "sha256:a"}, {Path: "b.md", Size: 1, Hash: "sha256:b"}}
	committed.ContentHash = "sha256:h1"
	committed.Harness = "gemini"
	committed.DefaultHarnessConfig = "gemini-web"
	committed.AgentConfig = &api.ScionConfig{Model: "opus"}
	require.NoError(t, ts.UpdateTemplateContent(ctx, committed, store.TemplateContentPrecondition{ContentHash: "sha256:h0"}))

	stale.Name = "meta-renamed"
	stale.Harness = "stale-harness"
	require.NoError(t, ts.UpdateTemplate(ctx, stale))

	got, err := ts.GetTemplate(ctx, tmpl.ID)
	require.NoError(t, err)
	assert.Equal(t, "meta-renamed", got.Name, "metadata is written")
	assert.Equal(t, committed.Files, got.Files)
	assert.Equal(t, "sha256:h1", got.ContentHash)
	assert.Equal(t, "gemini", got.Harness)
	assert.Equal(t, "gemini-web", got.DefaultHarnessConfig)
	require.NotNil(t, got.AgentConfig)
	assert.Equal(t, "opus", got.AgentConfig.Model)
}

// TestUpdateTemplateContent_CompareAndSwap covers the commit CAS: a matching
// precondition writes every column, a stale one returns ErrTemplateConflict
// and writes nothing, an empty one matches a never-committed row, and a
// missing row is ErrNotFound.
func TestUpdateTemplateContent_CompareAndSwap(t *testing.T) {
	ts := newTestTemplateStore(t)
	ctx := context.Background()

	tmpl := &store.Template{ID: uuid.New().String(), Name: "cas", Slug: "cas", Harness: "claude", Scope: store.TemplateScopeGlobal, Status: store.TemplateStatusPending}
	require.NoError(t, ts.CreateTemplate(ctx, tmpl))

	// Empty precondition matches a row that was never committed.
	first := *tmpl
	first.Files = []store.TemplateFile{{Path: "a.md", Size: 1, Hash: "sha256:a"}}
	first.ContentHash = "sha256:h1"
	first.Status = store.TemplateStatusActive
	require.NoError(t, ts.UpdateTemplateContent(ctx, &first, store.TemplateContentPrecondition{}))

	// A second writer that also read the uncommitted row loses.
	second := *tmpl
	second.Files = []store.TemplateFile{{Path: "b.md", Size: 1, Hash: "sha256:b"}}
	second.ContentHash = "sha256:h2"
	err := ts.UpdateTemplateContent(ctx, &second, store.TemplateContentPrecondition{})
	assert.ErrorIs(t, err, store.ErrTemplateConflict)
	assert.ErrorIs(t, err, store.ErrVersionConflict)

	got, err := ts.GetTemplate(ctx, tmpl.ID)
	require.NoError(t, err)
	assert.Equal(t, "sha256:h1", got.ContentHash, "the losing write changed nothing")
	assert.Equal(t, first.Files, got.Files)
	assert.Equal(t, store.TemplateStatusActive, got.Status)

	// Against the current hash it succeeds.
	second.ContentHash = "sha256:h2"
	require.NoError(t, ts.UpdateTemplateContent(ctx, &second, store.TemplateContentPrecondition{ContentHash: "sha256:h1"}))
	got, err = ts.GetTemplate(ctx, tmpl.ID)
	require.NoError(t, err)
	assert.Equal(t, "sha256:h2", got.ContentHash)
	assert.Equal(t, second.Files, got.Files)

	ghost := store.Template{ID: uuid.New().String(), Name: "ghost", Slug: "ghost", Scope: store.TemplateScopeGlobal, Status: store.TemplateStatusActive}
	assert.ErrorIs(t, ts.UpdateTemplateContent(ctx, &ghost, store.TemplateContentPrecondition{}), store.ErrNotFound)
}

// TestTemplateLayout_RoundTrip: Layout and the storage columns are written by
// CreateTemplate and UpdateTemplateContent and read back, and a metadata
// UpdateTemplate from a stale read leaves them alone (ptone/scion#4221).
func TestTemplateLayout_RoundTrip(t *testing.T) {
	ts := newTestTemplateStore(t)
	ctx := context.Background()

	tmpl := &store.Template{
		ID: uuid.New().String(), Name: "layout", Slug: "layout", Harness: "claude", Scope: store.TemplateScopeGlobal,
		Status: store.TemplateStatusActive, ContentHash: "sha256:h0", StoragePath: "templates/global/layout",
	}
	require.NoError(t, ts.CreateTemplate(ctx, tmpl))
	got, err := ts.GetTemplate(ctx, tmpl.ID)
	require.NoError(t, err)
	assert.Equal(t, "", got.Layout, "a row created without a layout is legacy")

	stale := *got

	migrated := *got
	migrated.Layout = store.TemplateLayoutBlobs
	migrated.StoragePath = "templates/global/layout." + tmpl.ID
	migrated.StorageURI = "gs://b/templates/global/layout." + tmpl.ID + "/"
	require.NoError(t, ts.UpdateTemplateContent(ctx, &migrated, store.TemplateContentPrecondition{ContentHash: "sha256:h0"}))

	got, err = ts.GetTemplate(ctx, tmpl.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TemplateLayoutBlobs, got.Layout)
	assert.Equal(t, migrated.StoragePath, got.StoragePath)

	// A metadata PUT/PATCH written from the pre-migration read keeps the
	// migrated layout and storage path.
	stale.Name = "layout-renamed"
	require.NoError(t, ts.UpdateTemplate(ctx, &stale))
	got, err = ts.GetTemplate(ctx, tmpl.ID)
	require.NoError(t, err)
	assert.Equal(t, "layout-renamed", got.Name)
	assert.Equal(t, store.TemplateLayoutBlobs, got.Layout)
	assert.Equal(t, migrated.StoragePath, got.StoragePath)
	assert.Equal(t, migrated.StorageURI, got.StorageURI)

	blob := &store.Template{
		ID: uuid.New().String(), Name: "born-blob", Slug: "born-blob", Scope: store.TemplateScopeGlobal,
		Status: store.TemplateStatusPending, Layout: store.TemplateLayoutBlobs, StoragePath: "templates/global/born-blob.x",
	}
	require.NoError(t, ts.CreateTemplate(ctx, blob))
	got, err = ts.GetTemplate(ctx, blob.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TemplateLayoutBlobs, got.Layout)

	// The StoragePath filter finds exactly the rows on that path.
	list, err := ts.ListTemplates(ctx, store.TemplateFilter{StoragePath: migrated.StoragePath}, store.ListOptions{})
	require.NoError(t, err)
	require.Len(t, list.Items, 1)
	assert.Equal(t, tmpl.ID, list.Items[0].ID)

	// The StoragePathPrefix filter finds rows nested under a path.
	list, err = ts.ListTemplates(ctx, store.TemplateFilter{StoragePathPrefix: "templates/global/"}, store.ListOptions{})
	require.NoError(t, err)
	assert.Len(t, list.Items, 2)
	list, err = ts.ListTemplates(ctx, store.TemplateFilter{StoragePathPrefix: "templates/global/layout/"}, store.ListOptions{})
	require.NoError(t, err)
	assert.Empty(t, list.Items)
}

// TestUpdateTemplateContent_LayoutInPredicate is acceptance 10 of
// ptone/scion#4221 at the store: a commit that read the legacy row loses to
// a concurrent migration to blobs that kept the same content hash (the ABA
// case across layouts), and a commit that read the migrated row wins.
func TestUpdateTemplateContent_LayoutInPredicate(t *testing.T) {
	ts := newTestTemplateStore(t)
	ctx := context.Background()

	tmpl := &store.Template{
		ID: uuid.New().String(), Name: "aba", Slug: "aba", Scope: store.TemplateScopeGlobal,
		Status: store.TemplateStatusActive, ContentHash: "sha256:h1", StoragePath: "templates/global/aba",
		Files: []store.TemplateFile{{Path: "a.md", Size: 1, Hash: "sha256:a"}},
	}
	require.NoError(t, ts.CreateTemplate(ctx, tmpl))
	legacyRead, err := ts.GetTemplate(ctx, tmpl.ID)
	require.NoError(t, err)

	// A concurrent commit migrates the row without changing its content.
	migrated := *legacyRead
	migrated.Layout = store.TemplateLayoutBlobs
	migrated.StoragePath = "templates/global/aba." + tmpl.ID
	require.NoError(t, ts.UpdateTemplateContent(ctx, &migrated,
		store.TemplateContentPrecondition{ContentHash: "sha256:h1", Layout: ""}))

	// The writer that read the legacy row has the right hash but the wrong
	// layout: it must lose rather than write the legacy layout back.
	stale := *legacyRead
	stale.SourceURL = "stale writer"
	err = ts.UpdateTemplateContent(ctx, &stale, store.TemplateContentPrecondition{ContentHash: "sha256:h1", Layout: ""})
	assert.ErrorIs(t, err, store.ErrTemplateConflict)

	got, err := ts.GetTemplate(ctx, tmpl.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TemplateLayoutBlobs, got.Layout, "the losing write changed nothing")
	assert.Equal(t, migrated.StoragePath, got.StoragePath)
	assert.Empty(t, got.SourceURL)

	// A writer that read the migrated row commits.
	fresh := *got
	fresh.SourceURL = "fresh writer"
	require.NoError(t, ts.UpdateTemplateContent(ctx, &fresh,
		store.TemplateContentPrecondition{ContentHash: "sha256:h1", Layout: store.TemplateLayoutBlobs}))
	got, err = ts.GetTemplate(ctx, tmpl.ID)
	require.NoError(t, err)
	assert.Equal(t, "fresh writer", got.SourceURL)
}

// TestUpdateTemplateContent_LeavesMetadataColumns is the mirror of
// TestUpdateTemplate_LeavesContentColumns: a content commit computed from a
// read taken before a metadata update does not revert that update, because
// the two writers own disjoint columns (ptone/scion#4221).
func TestUpdateTemplateContent_LeavesMetadataColumns(t *testing.T) {
	ts := newTestTemplateStore(t)
	ctx := context.Background()

	ownerID := uuid.New().String()
	tmpl := &store.Template{
		ID: uuid.New().String(), Name: "orig", Slug: "orig", DisplayName: "Orig", Description: "orig desc",
		BaseTemplate: "base-1", OwnerID: ownerID, Harness: "claude",
		Scope: store.TemplateScopeGlobal, Status: store.TemplateStatusActive, ContentHash: "sha256:h0",
	}
	require.NoError(t, ts.CreateTemplate(ctx, tmpl))
	commitRead, err := ts.GetTemplate(ctx, tmpl.ID)
	require.NoError(t, err)

	meta, err := ts.GetTemplate(ctx, tmpl.ID)
	require.NoError(t, err)
	meta.Name, meta.Slug, meta.DisplayName, meta.Description = "renamed", "renamed", "Renamed", "new desc"
	meta.BaseTemplate = "base-2"
	require.NoError(t, ts.UpdateTemplate(ctx, meta))

	commitRead.Files = []store.TemplateFile{{Path: "a.md", Size: 1, Hash: "sha256:a"}}
	commitRead.ContentHash = "sha256:h1"
	commitRead.Harness = "gemini"
	commitRead.SourceURL = "https://example.com/src"
	require.NoError(t, ts.UpdateTemplateContent(ctx, commitRead, store.TemplateContentPrecondition{ContentHash: "sha256:h0"}))

	got, err := ts.GetTemplate(ctx, tmpl.ID)
	require.NoError(t, err)
	assert.Equal(t, "sha256:h1", got.ContentHash, "the commit is written")
	assert.Equal(t, commitRead.Files, got.Files)
	assert.Equal(t, "gemini", got.Harness)
	assert.Equal(t, "https://example.com/src", got.SourceURL)
	assert.Equal(t, "renamed", got.Name, "the metadata update survives")
	assert.Equal(t, "renamed", got.Slug)
	assert.Equal(t, "Renamed", got.DisplayName)
	assert.Equal(t, "new desc", got.Description)
	assert.Equal(t, "base-2", got.BaseTemplate)
	assert.Equal(t, ownerID, got.OwnerID)
}

func TestListTemplates_AccessScope(t *testing.T) {
	ts := newTestTemplateStore(t)
	ctx := context.Background()

	mk := func(name, scope, scopeID, projectID, ownerID string) string {
		t.Helper()
		id := uuid.New().String()
		require.NoError(t, ts.CreateTemplate(ctx, &store.Template{
			ID: id, Name: name, Slug: name, Harness: "claude",
			Scope: scope, ScopeID: scopeID, ProjectID: projectID, OwnerID: ownerID,
			Status: store.TemplateStatusActive,
		}))
		return id
	}

	gID := mk("as-global", store.TemplateScopeGlobal, "", "", "")
	p1ID := mk("as-proj1", store.TemplateScopeProject, "proj-1", "proj-1", "alice")
	p2ID := mk("as-proj2", store.TemplateScopeProject, "proj-2", "proj-2", "bob")
	legacyPID := mk("as-proj1-legacy", store.TemplateScopeProject, "", "proj-1", "alice")
	nullScopePID := mk("as-proj-null-scopeid", store.TemplateScopeProject, "", "proj-1", "alice")
	_, err := ts.client.Template.UpdateOneID(uuid.MustParse(nullScopePID)).ClearScopeID().Save(ctx)
	require.NoError(t, err)
	hasNullScope, err := ts.client.Template.Query().Where(enttemplate.IDEQ(uuid.MustParse(nullScopePID)), enttemplate.ScopeIDIsNil()).Exist(ctx)
	require.NoError(t, err)
	require.True(t, hasNullScope, "legacy row must have SQL NULL scope_id")
	uAliceID := mk("as-user-alice", store.TemplateScopeUser, "alice", "", "alice")
	uAliceMismatchID := mk("as-user-alice-mismatch", store.TemplateScopeUser, "bob", "", "alice")
	uAliceNoOwnerID := mk("as-user-alice-noowner", store.TemplateScopeUser, "alice", "", "")
	uBobID := mk("as-user-bob", store.TemplateScopeUser, "bob", "", "bob")

	idsOf := func(res *store.ListResult[store.Template]) []string {
		out := make([]string, len(res.Items))
		for i, item := range res.Items {
			out[i] = item.ID
		}
		return out
	}

	// nil scope: unrestricted
	res, err := ts.ListTemplates(ctx, store.TemplateFilter{}, store.ListOptions{Limit: 50})
	require.NoError(t, err)
	assert.Equal(t, 9, res.TotalCount)

	// empty non-nil scope: fail-closed (0 rows)
	res, err = ts.ListTemplates(ctx, store.TemplateFilter{AccessScope: &store.CatalogAccessScope{}}, store.ListOptions{Limit: 50})
	require.NoError(t, err)
	assert.Equal(t, 0, res.TotalCount)
	assert.Empty(t, res.Items)

	// global + alice user scope (Predicate B: scope=user AND owner_id=alice) + proj-1
	scope := &store.CatalogAccessScope{
		IncludeHubScope: true,
		CallerID:        "alice",
		ProjectIDs:      []string{"proj-1"},
	}
	res, err = ts.ListTemplates(ctx, store.TemplateFilter{AccessScope: scope}, store.ListOptions{Limit: 50})
	require.NoError(t, err)
	assert.Equal(t, 4, res.TotalCount)
	assert.ElementsMatch(t, []string{gID, p1ID, uAliceID, uAliceMismatchID}, idsOf(res))
	assert.NotContains(t, idsOf(res), p2ID)
	assert.NotContains(t, idsOf(res), legacyPID)
	assert.NotContains(t, idsOf(res), nullScopePID)
	assert.NotContains(t, idsOf(res), uAliceNoOwnerID)
	assert.NotContains(t, idsOf(res), uBobID)

	// AllExceptProjects excludes only proj-2; legacy row with scope=project and
	// SQL NULL scope_id is preserved (matches templateResource, which treats
	// empty ScopeID as parentless and therefore not matched by a project-scoped
	// AccessConstraint).
	allExcept := &store.CatalogAccessScope{
		AllExceptProjects:  true,
		ExcludedProjectIDs: []string{"proj-2"},
	}
	res, err = ts.ListTemplates(ctx, store.TemplateFilter{AccessScope: allExcept}, store.ListOptions{Limit: 50})
	require.NoError(t, err)
	assert.Equal(t, 8, res.TotalCount)
	assert.NotContains(t, idsOf(res), p2ID)
	assert.Contains(t, idsOf(res), nullScopePID)

	// Cursor paging under AccessScope returns exact total and all 4 items across pages of 2
	p1, err := ts.ListTemplates(ctx, store.TemplateFilter{AccessScope: scope}, store.ListOptions{Limit: 2})
	require.NoError(t, err)
	assert.Equal(t, 4, p1.TotalCount)
	require.Len(t, p1.Items, 2)
	require.NotEmpty(t, p1.NextCursor)

	p2, err := ts.ListTemplates(ctx, store.TemplateFilter{AccessScope: scope}, store.ListOptions{Limit: 2, Cursor: p1.NextCursor})
	require.NoError(t, err)
	assert.Equal(t, 4, p2.TotalCount)
	require.Len(t, p2.Items, 2)
	assert.Empty(t, p2.NextCursor)
	assert.ElementsMatch(t, []string{gID, p1ID, uAliceID, uAliceMismatchID}, append(idsOf(p1), idsOf(p2)...))
}

func TestListHarnessConfigs_AccessScope(t *testing.T) {
	ts := newTestTemplateStore(t)
	ctx := context.Background()

	mk := func(name, scope, scopeID, ownerID string) string {
		t.Helper()
		id := uuid.New().String()
		require.NoError(t, ts.CreateHarnessConfig(ctx, &store.HarnessConfig{
			ID: id, Name: name, Slug: name, Harness: "claude",
			Scope: scope, ScopeID: scopeID, OwnerID: ownerID,
			Status: store.HarnessConfigStatusActive,
		}))
		return id
	}

	gID := mk("hc-as-global", store.HarnessConfigScopeGlobal, "", "")
	p1ID := mk("hc-as-proj1", store.HarnessConfigScopeProject, "proj-1", "alice")
	p2ID := mk("hc-as-proj2", store.HarnessConfigScopeProject, "proj-2", "bob")
	nullScopePID := mk("hc-as-proj-null-scopeid", store.HarnessConfigScopeProject, "", "alice")
	_, err := ts.client.HarnessConfig.UpdateOneID(uuid.MustParse(nullScopePID)).ClearScopeID().Save(ctx)
	require.NoError(t, err)
	hasNullScope, err := ts.client.HarnessConfig.Query().Where(entharnessconfig.IDEQ(uuid.MustParse(nullScopePID)), entharnessconfig.ScopeIDIsNil()).Exist(ctx)
	require.NoError(t, err)
	require.True(t, hasNullScope, "legacy row must have SQL NULL scope_id")
	uAliceID := mk("hc-as-user-alice", store.HarnessConfigScopeUser, "alice", "alice")
	uAliceMismatchID := mk("hc-as-user-alice-mismatch", store.HarnessConfigScopeUser, "bob", "alice")
	uAliceNoOwnerID := mk("hc-as-user-alice-noowner", store.HarnessConfigScopeUser, "alice", "")
	uBobID := mk("hc-as-user-bob", store.HarnessConfigScopeUser, "bob", "bob")

	idsOf := func(res *store.ListResult[store.HarnessConfig]) []string {
		out := make([]string, len(res.Items))
		for i, item := range res.Items {
			out[i] = item.ID
		}
		return out
	}

	// nil scope: unrestricted
	res, err := ts.ListHarnessConfigs(ctx, store.HarnessConfigFilter{}, store.ListOptions{Limit: 50})
	require.NoError(t, err)
	assert.Equal(t, 8, res.TotalCount)

	// empty non-nil scope: fail-closed
	res, err = ts.ListHarnessConfigs(ctx, store.HarnessConfigFilter{AccessScope: &store.CatalogAccessScope{}}, store.ListOptions{Limit: 50})
	require.NoError(t, err)
	assert.Equal(t, 0, res.TotalCount)
	assert.Empty(t, res.Items)

	// global + alice user scope + proj-1
	scope := &store.CatalogAccessScope{
		IncludeHubScope: true,
		CallerID:        "alice",
		ProjectIDs:      []string{"proj-1"},
	}
	res, err = ts.ListHarnessConfigs(ctx, store.HarnessConfigFilter{AccessScope: scope}, store.ListOptions{Limit: 50})
	require.NoError(t, err)
	assert.Equal(t, 4, res.TotalCount)
	assert.ElementsMatch(t, []string{gID, p1ID, uAliceID, uAliceMismatchID}, idsOf(res))
	assert.NotContains(t, idsOf(res), p2ID)
	assert.NotContains(t, idsOf(res), nullScopePID)
	assert.NotContains(t, idsOf(res), uAliceNoOwnerID)
	assert.NotContains(t, idsOf(res), uBobID)

	// AllExceptProjects excludes only proj-2; legacy row with scope=project and
	// SQL NULL scope_id is preserved (matches harnessConfigResource).
	allExcept := &store.CatalogAccessScope{
		AllExceptProjects:  true,
		ExcludedProjectIDs: []string{"proj-2"},
	}
	res, err = ts.ListHarnessConfigs(ctx, store.HarnessConfigFilter{AccessScope: allExcept}, store.ListOptions{Limit: 50})
	require.NoError(t, err)
	assert.Equal(t, 7, res.TotalCount)
	assert.NotContains(t, idsOf(res), p2ID)
	assert.Contains(t, idsOf(res), nullScopePID)

	// Cursor paging under AccessScope
	p1, err := ts.ListHarnessConfigs(ctx, store.HarnessConfigFilter{AccessScope: scope}, store.ListOptions{Limit: 2})
	require.NoError(t, err)
	assert.Equal(t, 4, p1.TotalCount)
	require.Len(t, p1.Items, 2)
	require.NotEmpty(t, p1.NextCursor)

	p2, err := ts.ListHarnessConfigs(ctx, store.HarnessConfigFilter{AccessScope: scope}, store.ListOptions{Limit: 2, Cursor: p1.NextCursor})
	require.NoError(t, err)
	assert.Equal(t, 4, p2.TotalCount)
	require.Len(t, p2.Items, 2)
	assert.Empty(t, p2.NextCursor)
	assert.ElementsMatch(t, []string{gID, p1ID, uAliceID, uAliceMismatchID}, append(idsOf(p1), idsOf(p2)...))
}
