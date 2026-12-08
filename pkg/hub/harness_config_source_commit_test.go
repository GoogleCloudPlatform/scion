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
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func buildHCArchiveWithCommit(t *testing.T, commit string, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if commit != "" {
		require.NoError(t, tw.WriteHeader(&tar.Header{
			Name:     "pax_global_header",
			Typeflag: tar.TypeXGlobalHeader,
			PAXRecords: map[string]string{
				"comment": commit,
			},
		}))
	}
	for name, body := range files {
		require.NoError(t, tw.WriteHeader(&tar.Header{
			Name:     name,
			Mode:     0o644,
			Size:     int64(len(body)),
			Typeflag: tar.TypeReg,
		}))
		_, err := tw.Write([]byte(body))
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	require.NoError(t, gz.Close())
	return buf.Bytes()
}

func newHCSourceCommitAdmin(t *testing.T, s store.Store) *store.User {
	t.Helper()
	ctx := context.Background()
	u := &store.User{
		ID:          uuid.New().String(),
		Email:       "hc-commit-admin-" + uuid.New().String()[:8] + "@example.com",
		DisplayName: "HC Commit Admin",
		Role:        store.UserRoleAdmin,
		Status:      "active",
	}
	require.NoError(t, s.CreateUser(ctx, u))
	ensureHubMembership(ctx, s, u.ID)
	ensureAdminRoleBinding(t, s, u.ID)
	return u
}

func stageHCSourceCommitObjects(t *testing.T, srv *Server, hc *store.HarnessConfig, files map[string]string) {
	t.Helper()
	stor := srv.GetStorage()
	require.NotNil(t, stor)
	base := srv.harnessConfigContentBase(hc)
	for rel, body := range files {
		objPath := templateStagedObjectPath(base, "test-upload", rel)
		_, err := stor.Upload(context.Background(), objPath, strings.NewReader(body), storage.UploadOptions{})
		require.NoError(t, err)
	}
}

func TestHarnessConfigSourceCommit_InitialRemoteImportAndAPISerialization(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	srv, s, _ := testTemplateBootstrapServer(t)
	admin := newHCSourceCommitAdmin(t, s)
	ctx := context.Background()

	const wantCommit = "3333333333333333333333333333333333333333"
	archive := buildHCArchiveWithCommit(t, wantCommit, map[string]string{
		"repo-main/harness-configs/alpha/config.yaml": "harness: claude\nimage: scion-claude:latest\n",
		"repo-main/harness-configs/beta/config.yaml":  "harness: gemini\nimage: scion-gemini:latest\n",
	})

	srv.templateGitHubClient = newFakeReimportGitHubClient(t, &fakeReimportGitHub{body: archive})

	names, err := srv.importFromRemote(
		ctx, "", "https://github.com/acme/repo/tree/main/harness-configs",
		store.HarnessConfigScopeGlobal, srv.harnessConfigImportKind(), nil, nil,
	)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"alpha", "beta"}, names)

	for _, slug := range []string{"alpha", "beta"} {
		hc, err := s.GetHarnessConfigBySlug(ctx, slug, store.HarnessConfigScopeGlobal, "")
		require.NoError(t, err)
		assert.Equal(t, wantCommit, hc.SourceCommit, "harness config %s must record archive commit", slug)

		// GET API serializes sourceCommit.
		rec := doRequestAsUser(t, srv, admin, http.MethodGet, "/api/v1/harness-configs/"+hc.ID, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var got map[string]any
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
		assert.Equal(t, wantCommit, got["sourceCommit"])
	}

	// LIST API serializes sourceCommit.
	listRec := doRequestAsUser(t, srv, admin, http.MethodGet, "/api/v1/harness-configs", nil)
	require.Equal(t, http.StatusOK, listRec.Code, listRec.Body.String())
	var listResp ListHarnessConfigsResponse
	require.NoError(t, json.Unmarshal(listRec.Body.Bytes(), &listResp))
	found := 0
	for _, item := range listResp.HarnessConfigs {
		if item.Slug == "alpha" || item.Slug == "beta" {
			assert.Equal(t, wantCommit, item.SourceCommit)
			found++
		}
	}
	assert.Equal(t, 2, found)
}

func TestHarnessConfigSourceCommit_ReimportAdvancesCommit(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	srv, s, _ := testTemplateBootstrapServer(t)
	admin := newHCSourceCommitAdmin(t, s)
	ctx := context.Background()

	const commit1 = "1111111111111111111111111111111111111111"
	const commit2 = "2222222222222222222222222222222222222222"
	const sourceURL = "https://github.com/acme/repo/tree/main/harness-configs/alpha"

	archive1 := buildHCArchiveWithCommit(t, commit1, map[string]string{
		"repo-main/harness-configs/alpha/config.yaml": "harness: claude\nimage: scion-claude:v1\n",
	})
	srv.templateGitHubClient = newFakeReimportGitHubClient(t, &fakeReimportGitHub{body: archive1})

	_, err := srv.importFromRemote(
		ctx, "", sourceURL,
		store.HarnessConfigScopeGlobal, srv.harnessConfigImportKind(), nil, nil,
	)
	require.NoError(t, err)

	hc, err := s.GetHarnessConfigBySlug(ctx, "alpha", store.HarnessConfigScopeGlobal, "")
	require.NoError(t, err)
	require.Equal(t, commit1, hc.SourceCommit)

	archive2 := buildHCArchiveWithCommit(t, commit2, map[string]string{
		"repo-main/harness-configs/alpha/config.yaml": "harness: claude\nimage: scion-claude:v2\n",
	})
	srv.templateGitHubClient = newFakeReimportGitHubClient(t, &fakeReimportGitHub{body: archive2})

	rec := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/harness-configs/"+hc.ID+"/reimport", map[string]string{})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	got, err := s.GetHarnessConfig(ctx, hc.ID)
	require.NoError(t, err)
	assert.Equal(t, commit2, got.SourceCommit)
}

func TestHarnessConfigSourceCommit_WriterMatrix(t *testing.T) {
	ctx := context.Background()
	const commit1 = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const commit2 = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	const sourceURL = "https://github.com/acme/repo/tree/main/harness-configs/hc"

	seedFromGitHub := func(t *testing.T, srv *Server, s store.Store, name string) (*store.HarnessConfig, string) {
		t.Helper()
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("harness: claude\nimage: scion-claude:latest\n"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("v1"), 0o644))

		rs := srv.harnessConfigStore("claude")
		rs.setSourceCommit(commit1)
		_, _, err := rs.Bootstrap(ctx, name, dir, store.HarnessConfigScopeGlobal, "", sourceURL, false)
		require.NoError(t, err)

		hc, err := s.GetHarnessConfigBySlug(ctx, name, store.HarnessConfigScopeGlobal, "")
		require.NoError(t, err)
		require.Equal(t, commit1, hc.SourceCommit)
		require.Equal(t, sourceURL, hc.SourceURL)
		return hc, dir
	}

	t.Run("OnHashMatch advances source_commit when content unchanged", func(t *testing.T) {
		srv, s, _ := testTemplateBootstrapServer(t)
		hc, dir := seedFromGitHub(t, srv, s, "hc-hashmatch-advance")

		rs := srv.harnessConfigStore("claude")
		rs.setSourceCommit(commit2)
		changed, _, err := rs.Bootstrap(ctx, hc.Name, dir, store.HarnessConfigScopeGlobal, "", sourceURL, false)
		require.NoError(t, err)
		assert.True(t, changed)

		got, err := s.GetHarnessConfig(ctx, hc.ID)
		require.NoError(t, err)
		assert.Equal(t, hc.ContentHash, got.ContentHash)
		assert.Equal(t, commit2, got.SourceCommit)
	})

	t.Run("OnHashMatch CAS conflict with changed content does not resurrect old commit", func(t *testing.T) {
		srv, s, _ := testTemplateBootstrapServer(t)
		injected := false
		_, fault := installStoreFault(t, srv, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
			return &hubstorefakes.HookStore{
				Store: inner,
				Fault: f,
				OnUpdateHarnessConfigContent: func(ctx context.Context, row *store.HarnessConfig, expected store.HarnessConfigContentPrecondition) error {
					if !injected {
						injected = true
						cur, err := inner.GetHarnessConfig(ctx, row.ID)
						if err != nil {
							return err
						}
						cur.ContentHash = "sha256:concurrent-new-content"
						cur.SourceCommit = ""
						if err := inner.UpdateHarnessConfigContent(ctx, cur, expected); err != nil {
							return err
						}
						return store.ErrHarnessConfigConflict
					}
					return inner.UpdateHarnessConfigContent(ctx, row, expected)
				},
			}
		})
		hc, dir := seedFromGitHub(t, srv, s, "hc-hashmatch-cas")

		fault.Arm()
		rs := srv.harnessConfigStore("claude")
		rs.setSourceCommit(commit2)
		_, _, err := rs.Bootstrap(ctx, hc.Name, dir, store.HarnessConfigScopeGlobal, "", sourceURL, false)
		require.NoError(t, err)

		got, err := s.GetHarnessConfig(ctx, hc.ID)
		require.NoError(t, err)
		assert.Equal(t, "sha256:concurrent-new-content", got.ContentHash)
		assert.Empty(t, got.SourceCommit, "stale OnHashMatch must not resurrect a commit over newer content")
	})

	t.Run("finalize with changed files clears source_commit and keeps source_url", func(t *testing.T) {
		srv, s, _ := testTemplateBootstrapServer(t)
		admin := newHCSourceCommitAdmin(t, s)
		hc, _ := seedFromGitHub(t, srv, s, "hc-finalize-changed")

		next := map[string]string{
			"config.yaml": "harness: claude\nimage: scion-claude:latest\n",
			"README.md":   "locally edited",
		}
		stageHCSourceCommitObjects(t, srv, hc, next)
		rec := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/harness-configs/"+hc.ID+"/finalize", map[string]any{
			"manifest": &HarnessConfigManifest{Version: "1.0", Files: commitManifest(next)},
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		got, err := s.GetHarnessConfig(ctx, hc.ID)
		require.NoError(t, err)
		assert.Empty(t, got.SourceCommit)
		assert.Equal(t, sourceURL, got.SourceURL)
	})

	t.Run("finalize with identical files keeps source_commit", func(t *testing.T) {
		srv, s, _ := testTemplateBootstrapServer(t)
		admin := newHCSourceCommitAdmin(t, s)
		hc, _ := seedFromGitHub(t, srv, s, "hc-finalize-same")

		same := map[string]string{
			"config.yaml": "harness: claude\nimage: scion-claude:latest\n",
			"README.md":   "v1",
		}
		rec := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/harness-configs/"+hc.ID+"/finalize", map[string]any{
			"manifest": &HarnessConfigManifest{Version: "1.0", Files: commitManifest(same)},
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		got, err := s.GetHarnessConfig(ctx, hc.ID)
		require.NoError(t, err)
		assert.Equal(t, commit1, got.SourceCommit)
		assert.Equal(t, sourceURL, got.SourceURL)
	})

	t.Run("file API write clears source_commit and keeps source_url", func(t *testing.T) {
		srv, s, _ := testTemplateBootstrapServer(t)
		admin := newHCSourceCommitAdmin(t, s)
		hc, _ := seedFromGitHub(t, srv, s, "hc-file-edit")

		rec := doRequestAsUser(t, srv, admin, http.MethodPut, "/api/v1/harness-configs/"+hc.ID+"/files/README.md", map[string]string{
			"content": "edited in web ui",
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		got, err := s.GetHarnessConfig(ctx, hc.ID)
		require.NoError(t, err)
		assert.Empty(t, got.SourceCommit)
		assert.Equal(t, sourceURL, got.SourceURL)
	})

	t.Run("harness config clone has empty source_commit", func(t *testing.T) {
		srv, s, _ := testTemplateBootstrapServer(t)
		admin := newHCSourceCommitAdmin(t, s)
		hc, _ := seedFromGitHub(t, srv, s, "hc-clone-src")

		rec := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/harness-configs/"+hc.ID+"/clone", map[string]string{
			"name":  "hc-clone-dst",
			"scope": store.HarnessConfigScopeGlobal,
		})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

		var clonedResp store.HarnessConfig
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &clonedResp))
		cloned, err := s.GetHarnessConfigBySlug(ctx, "hc-clone-dst", store.HarnessConfigScopeGlobal, "")
		require.NoError(t, err)
		assert.Empty(t, cloned.SourceCommit)
		assert.Empty(t, cloned.SourceURL)
		assert.Empty(t, clonedResp.SourceCommit)
	})

	t.Run("metadata update preserves source_commit", func(t *testing.T) {
		srv, s, _ := testTemplateBootstrapServer(t)
		admin := newHCSourceCommitAdmin(t, s)
		hc, _ := seedFromGitHub(t, srv, s, "hc-meta")

		rec := doRequestAsUser(t, srv, admin, http.MethodPut, "/api/v1/harness-configs/"+hc.ID, map[string]string{
			"name":        hc.Name,
			"description": "new description",
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		got, err := s.GetHarnessConfig(ctx, hc.ID)
		require.NoError(t, err)
		assert.Equal(t, "new description", got.Description)
		assert.Equal(t, commit1, got.SourceCommit)
	})

	t.Run("non-GitHub bootstrap with empty commit clears source_commit", func(t *testing.T) {
		srv, s, _ := testTemplateBootstrapServer(t)
		hc, dir := seedFromGitHub(t, srv, s, "hc-non-gh")

		_, _, err := srv.harnessConfigStore("claude").Bootstrap(ctx, hc.Name, dir, store.HarnessConfigScopeGlobal, "", "", true)
		require.NoError(t, err)

		got, err := s.GetHarnessConfig(ctx, hc.ID)
		require.NoError(t, err)
		assert.Empty(t, got.SourceCommit)
	})
}
