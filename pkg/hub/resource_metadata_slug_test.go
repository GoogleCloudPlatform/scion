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
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// TestTemplateUpdateAndPatch_NormalizesSlug verifies that PUT and PATCH on
// /api/v1/templates/{id} normalize provided slugs via api.Slugify (matching
// create), preserve an echoed non-canonical stored slug without silently
// renaming it, and reject slugs that normalize to empty (ptone/scion#5074).
func TestTemplateUpdateAndPatch_NormalizesSlug(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	seedTemplate := func(id, name, slug string) *store.Template {
		t.Helper()
		tmpl := &store.Template{
			ID:      tid(id),
			Name:    name,
			Slug:    slug,
			Harness: "claude",
			Scope:   store.TemplateScopeGlobal,
			Status:  store.TemplateStatusActive,
			Created: time.Now(),
			Updated: time.Now(),
		}
		require.NoError(t, s.CreateTemplate(ctx, tmpl))
		return tmpl
	}

	t.Run("PUT normalizes explicit slug", func(t *testing.T) {
		tmpl := seedTemplate("tmpl-put-norm", "Original", "original")
		rec := doRequest(t, srv, http.MethodPut, "/api/v1/templates/"+tmpl.ID, map[string]string{
			"name": "Original",
			"slug": "My Custom_Slug!",
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		var resp store.Template
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Equal(t, "my-custom-slug", resp.Slug)

		stored, err := s.GetTemplate(ctx, tmpl.ID)
		require.NoError(t, err)
		assert.Equal(t, "my-custom-slug", stored.Slug)
	})

	t.Run("PUT derives slug from name when empty", func(t *testing.T) {
		tmpl := seedTemplate("tmpl-put-empty", "Original", "original")
		rec := doRequest(t, srv, http.MethodPut, "/api/v1/templates/"+tmpl.ID, map[string]string{
			"name": "Derived Name",
			"slug": "",
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		stored, err := s.GetTemplate(ctx, tmpl.ID)
		require.NoError(t, err)
		assert.Equal(t, "derived-name", stored.Slug)
	})

	t.Run("PUT preserves echoed non-canonical stored slug", func(t *testing.T) {
		tmpl := seedTemplate("tmpl-put-legacy", "Legacy", "Legacy_Slug")
		rec := doRequest(t, srv, http.MethodPut, "/api/v1/templates/"+tmpl.ID, map[string]string{
			"name":        "Legacy",
			"slug":        "Legacy_Slug",
			"description": "updated",
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		stored, err := s.GetTemplate(ctx, tmpl.ID)
		require.NoError(t, err)
		assert.Equal(t, "Legacy_Slug", stored.Slug)
		assert.Equal(t, "updated", stored.Description)
	})

	t.Run("PUT rejects slug normalizing to empty", func(t *testing.T) {
		tmpl := seedTemplate("tmpl-put-invalid", "Valid", "valid")
		rec := doRequest(t, srv, http.MethodPut, "/api/v1/templates/"+tmpl.ID, map[string]string{
			"name": "Valid",
			"slug": "!!!",
		})
		assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())

		stored, err := s.GetTemplate(ctx, tmpl.ID)
		require.NoError(t, err)
		assert.Equal(t, "valid", stored.Slug)
	})

	t.Run("PATCH normalizes explicit slug", func(t *testing.T) {
		tmpl := seedTemplate("tmpl-patch-norm", "Patch Orig", "patch-orig")
		rec := doRequest(t, srv, http.MethodPatch, "/api/v1/templates/"+tmpl.ID, map[string]string{
			"slug": "Patched_Slug!",
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		var resp store.Template
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Equal(t, "patched-slug", resp.Slug)

		stored, err := s.GetTemplate(ctx, tmpl.ID)
		require.NoError(t, err)
		assert.Equal(t, "patched-slug", stored.Slug)
	})

	t.Run("PATCH preserves echoed non-canonical stored slug", func(t *testing.T) {
		tmpl := seedTemplate("tmpl-patch-legacy", "Patch Legacy", "Legacy_Patch_Slug")
		rec := doRequest(t, srv, http.MethodPatch, "/api/v1/templates/"+tmpl.ID, map[string]string{
			"slug":        "Legacy_Patch_Slug",
			"description": "patched desc",
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		stored, err := s.GetTemplate(ctx, tmpl.ID)
		require.NoError(t, err)
		assert.Equal(t, "Legacy_Patch_Slug", stored.Slug)
		assert.Equal(t, "patched desc", stored.Description)
	})

	t.Run("PATCH preserves non-canonical stored slug when name is unchanged and slug omitted", func(t *testing.T) {
		tmpl := seedTemplate("tmpl-patch-same-name", "Patch Legacy Same", "Legacy_Same_Name_Slug")
		rec := doRequest(t, srv, http.MethodPatch, "/api/v1/templates/"+tmpl.ID, map[string]string{
			"name":        "Patch Legacy Same",
			"description": "same name desc",
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		stored, err := s.GetTemplate(ctx, tmpl.ID)
		require.NoError(t, err)
		assert.Equal(t, "Legacy_Same_Name_Slug", stored.Slug)
		assert.Equal(t, "same name desc", stored.Description)
	})

	t.Run("PATCH rejects slug normalizing to empty", func(t *testing.T) {
		tmpl := seedTemplate("tmpl-patch-invalid", "Patch Valid", "patch-valid")
		rec := doRequest(t, srv, http.MethodPatch, "/api/v1/templates/"+tmpl.ID, map[string]string{
			"slug": "!!!",
		})
		assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())

		stored, err := s.GetTemplate(ctx, tmpl.ID)
		require.NoError(t, err)
		assert.Equal(t, "patch-valid", stored.Slug)
	})
}

// TestUserTemplateUpdate_NormalizesSlug verifies that PUT on
// /api/v1/users/me/templates/{id} uses the same slug normalization and
// non-canonical preservation semantics as PUT /api/v1/templates/{id}.
func TestUserTemplateUpdate_NormalizesSlug(t *testing.T) {
	srv, s, alice, _ := setupUserTemplateTest(t)
	ctx := context.Background()

	legacy := &store.Template{
		ID:      tid("user-tmpl-legacy"),
		Name:    "User Legacy",
		Slug:    "User_Legacy_Slug",
		Harness: "claude",
		Scope:   store.TemplateScopeUser,
		ScopeID: alice.ID,
		OwnerID: alice.ID,
		Status:  store.TemplateStatusActive,
		Created: time.Now(),
		Updated: time.Now(),
	}
	require.NoError(t, s.CreateTemplate(ctx, legacy))

	// Echoing the non-canonical stored slug preserves it.
	rec := doRequestAsUser(t, srv, alice, http.MethodPut, "/api/v1/users/me/templates/"+legacy.ID, map[string]string{
		"name":        "User Legacy",
		"slug":        "User_Legacy_Slug",
		"description": "kept",
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	stored, err := s.GetTemplate(ctx, legacy.ID)
	require.NoError(t, err)
	assert.Equal(t, "User_Legacy_Slug", stored.Slug)

	// Providing a new non-canonical slug normalizes it.
	rec = doRequestAsUser(t, srv, alice, http.MethodPut, "/api/v1/users/me/templates/"+legacy.ID, map[string]string{
		"name": "User Legacy",
		"slug": "User New_Slug!",
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	stored, err = s.GetTemplate(ctx, legacy.ID)
	require.NoError(t, err)
	assert.Equal(t, "user-new-slug", stored.Slug)

	// Providing a slug that normalizes to empty is rejected.
	rec = doRequestAsUser(t, srv, alice, http.MethodPut, "/api/v1/users/me/templates/"+legacy.ID, map[string]string{
		"name": "User Legacy",
		"slug": "!!!",
	})
	assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
}

// TestHarnessConfigUpdateAndPatch_NormalizesSlug verifies that PUT and PATCH
// on /api/v1/harness-configs/{id} normalize provided slugs via api.Slugify
// (matching create), preserve an echoed non-canonical stored slug without
// silently renaming it, and reject slugs that normalize to empty
// (ptone/scion#5074).
func TestHarnessConfigUpdateAndPatch_NormalizesSlug(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	seedHC := func(id, name, slug string) *store.HarnessConfig {
		t.Helper()
		hc := &store.HarnessConfig{
			ID:      tid(id),
			Name:    name,
			Slug:    slug,
			Harness: "claude",
			Scope:   store.HarnessConfigScopeGlobal,
			Status:  store.HarnessConfigStatusActive,
			Created: time.Now(),
			Updated: time.Now(),
		}
		require.NoError(t, s.CreateHarnessConfig(ctx, hc))
		return hc
	}

	t.Run("PUT normalizes explicit slug", func(t *testing.T) {
		hc := seedHC("hc-put-norm", "Original HC", "original-hc")
		rec := doRequest(t, srv, http.MethodPut, "/api/v1/harness-configs/"+hc.ID, map[string]string{
			"name": "Original HC",
			"slug": "My Harness_Slug!",
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		var resp store.HarnessConfig
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Equal(t, "my-harness-slug", resp.Slug)

		stored, err := s.GetHarnessConfig(ctx, hc.ID)
		require.NoError(t, err)
		assert.Equal(t, "my-harness-slug", stored.Slug)
	})

	t.Run("PUT derives slug from name when empty", func(t *testing.T) {
		hc := seedHC("hc-put-empty", "Original HC", "original-hc")
		rec := doRequest(t, srv, http.MethodPut, "/api/v1/harness-configs/"+hc.ID, map[string]string{
			"name": "Derived HC Name",
			"slug": "",
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		stored, err := s.GetHarnessConfig(ctx, hc.ID)
		require.NoError(t, err)
		assert.Equal(t, "derived-hc-name", stored.Slug)
	})

	t.Run("PUT preserves echoed non-canonical stored slug", func(t *testing.T) {
		hc := seedHC("hc-put-legacy", "Legacy HC", "Legacy_HC_Slug")
		rec := doRequest(t, srv, http.MethodPut, "/api/v1/harness-configs/"+hc.ID, map[string]string{
			"name":        "Legacy HC",
			"slug":        "Legacy_HC_Slug",
			"description": "updated",
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		stored, err := s.GetHarnessConfig(ctx, hc.ID)
		require.NoError(t, err)
		assert.Equal(t, "Legacy_HC_Slug", stored.Slug)
		assert.Equal(t, "updated", stored.Description)
	})

	t.Run("PUT rejects slug normalizing to empty", func(t *testing.T) {
		hc := seedHC("hc-put-invalid", "Valid HC", "valid-hc")
		rec := doRequest(t, srv, http.MethodPut, "/api/v1/harness-configs/"+hc.ID, map[string]string{
			"name": "Valid HC",
			"slug": "!!!",
		})
		assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())

		stored, err := s.GetHarnessConfig(ctx, hc.ID)
		require.NoError(t, err)
		assert.Equal(t, "valid-hc", stored.Slug)
	})

	t.Run("PATCH normalizes explicit slug", func(t *testing.T) {
		hc := seedHC("hc-patch-norm", "Patch Orig HC", "patch-orig-hc")
		rec := doRequest(t, srv, http.MethodPatch, "/api/v1/harness-configs/"+hc.ID, map[string]string{
			"slug": "Patched_HC_Slug!",
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		var resp store.HarnessConfig
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Equal(t, "patched-hc-slug", resp.Slug)

		stored, err := s.GetHarnessConfig(ctx, hc.ID)
		require.NoError(t, err)
		assert.Equal(t, "patched-hc-slug", stored.Slug)
	})

	t.Run("PATCH preserves echoed non-canonical stored slug", func(t *testing.T) {
		hc := seedHC("hc-patch-legacy", "Patch Legacy HC", "Legacy_HC_Patch_Slug")
		rec := doRequest(t, srv, http.MethodPatch, "/api/v1/harness-configs/"+hc.ID, map[string]string{
			"slug":        "Legacy_HC_Patch_Slug",
			"description": "patched desc",
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		stored, err := s.GetHarnessConfig(ctx, hc.ID)
		require.NoError(t, err)
		assert.Equal(t, "Legacy_HC_Patch_Slug", stored.Slug)
		assert.Equal(t, "patched desc", stored.Description)
	})

	t.Run("PATCH preserves non-canonical stored slug when name is unchanged and slug omitted", func(t *testing.T) {
		hc := seedHC("hc-patch-same-name", "Patch Legacy HC Same", "Legacy_HC_Same_Name_Slug")
		rec := doRequest(t, srv, http.MethodPatch, "/api/v1/harness-configs/"+hc.ID, map[string]string{
			"name":        "Patch Legacy HC Same",
			"description": "same name desc",
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		stored, err := s.GetHarnessConfig(ctx, hc.ID)
		require.NoError(t, err)
		assert.Equal(t, "Legacy_HC_Same_Name_Slug", stored.Slug)
		assert.Equal(t, "same name desc", stored.Description)
	})

	t.Run("PATCH rejects slug normalizing to empty", func(t *testing.T) {
		hc := seedHC("hc-patch-invalid", "Patch Valid HC", "patch-valid-hc")
		rec := doRequest(t, srv, http.MethodPatch, "/api/v1/harness-configs/"+hc.ID, map[string]string{
			"slug": "!!!",
		})
		assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())

		stored, err := s.GetHarnessConfig(ctx, hc.ID)
		require.NoError(t, err)
		assert.Equal(t, "patch-valid-hc", stored.Slug)
	})
}
