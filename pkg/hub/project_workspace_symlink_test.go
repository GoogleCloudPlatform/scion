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

// Symlink confinement for the project file browser.
//
// The two directory trees these handlers serve — a project workspace and a
// project shared directory — hold content the hub does not control. A
// workspace is a git checkout, so a symlink can be committed to the repo; a
// shared directory is mounted read-write into every agent in the project, so
// an agent can create one. A link stored in either of them is therefore an
// expected condition, not an anomaly.
//
// Every test below plants links inside the served directory and drives the
// real HTTP handlers against them. The whole matrix runs twice, once per base,
// because the two dispatch through different resolution paths into the same
// handlers and a fix that reached only one of them would be invisible here
// otherwise.
//
// Two things are asserted about the tree outside the base, on every case:
//
//   - nothing out there was created, modified or removed. assertOutsideIntact
//     compares a full content snapshot taken before the request.
//   - nothing out there was read. A handler that followed a link would put the
//     bytes in its response, so each case checks the response body for the
//     secret's contents rather than trusting the status code alone.
//
// A status-code assertion on its own would not be worth much: a handler can
// return 400 and still have already written the file.

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// symlinkBase is one of the two trees the browser serves.
type symlinkBase struct {
	name string
	// setup creates a project, plants the link matrix in the served directory,
	// and returns that directory plus the endpoints that address it.
	setup func(t *testing.T, srv *Server, outside *outsideTree) (baseDir, filesURL, archiveURL string)
}

func symlinkBases() []symlinkBase {
	return []symlinkBase{
		{
			name: "workspace",
			setup: func(t *testing.T, srv *Server, outside *outsideTree) (string, string, string) {
				project, workspacePath := createTestHubManagedProject(t, srv, "Symlink WS")
				plantSymlinks(t, workspacePath, outside)
				return workspacePath,
					fmt.Sprintf("/api/v1/projects/%s/workspace/files", project.ID),
					fmt.Sprintf("/api/v1/projects/%s/workspace/archive", project.ID)
			},
		},
		{
			name: "shareddir",
			setup: func(t *testing.T, srv *Server, outside *outsideTree) (string, string, string) {
				project, _ := createTestHubManagedProject(t, srv, "Symlink SD")
				addSharedDirToProject(t, srv, project.ID, "scratch")
				sharedDirPath := resolveTestSharedDirPath(t, project, "scratch")
				// The handlers no longer create this directory on a read, so
				// the test creates it the way agent provisioning would.
				require.NoError(t, os.MkdirAll(sharedDirPath, 0755))
				plantSymlinks(t, sharedDirPath, outside)
				return sharedDirPath,
					fmt.Sprintf("/api/v1/projects/%s/shared-dirs/scratch/files", project.ID),
					fmt.Sprintf("/api/v1/projects/%s/shared-dirs/scratch/archive", project.ID)
			},
		},
	}
}

// runMatrix runs fn against both bases.
func runMatrix(t *testing.T, fn func(t *testing.T, srv *Server, outside *outsideTree, baseDir, filesURL, archiveURL string)) {
	t.Helper()
	for _, base := range symlinkBases() {
		t.Run(base.name, func(t *testing.T) {
			srv, _ := testServer(t)
			outside := newOutsideTree(t)
			baseDir, filesURL, archiveURL := base.setup(t, srv, outside)
			fn(t, srv, outside, baseDir, filesURL, archiveURL)
		})
	}
}

// ============================================================================
// GET — download a single file
// ============================================================================

func TestSymlink_Download(t *testing.T) {
	runMatrix(t, func(t *testing.T, srv *Server, outside *outsideTree, baseDir, filesURL, _ string) {
		cases := []struct {
			name     string
			path     string
			wantCode int
			wantBody string // exact body expected on success
		}{
			{"escaping leaf", "esc_leaf", http.StatusBadRequest, ""},
			{"escaping intermediate dir", "esc_dir/secret.txt", http.StatusBadRequest, ""},
			// A symlink as the target is refused, even inside.
			{"inside leaf link", "in_link", http.StatusBadRequest, ""},
			{"inside dir link is followed", "in_dir/inside.txt", http.StatusOK, "inside content"},
			{"dangling absolute", "dangling", http.StatusBadRequest, ""},
			{"dangling relative", "dangling_rel", http.StatusBadRequest, ""},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				before := outside.snapshot(t)
				rec := doRequest(t, srv, http.MethodGet, filesURL+"/"+tc.path, nil)

				assert.Equal(t, tc.wantCode, rec.Code, "body: %s", rec.Body.String())
				assertNotLeaked(t, rec)
				outside.assertIntact(t, before)
				if tc.wantBody != "" {
					assert.Equal(t, tc.wantBody, rec.Body.String())
				}
			})
		}
	})
}

// The JSON editor view reads the file through a second code path (ReadFile
// rather than Open), so it gets its own case.
func TestSymlink_DownloadFormatJSON(t *testing.T) {
	runMatrix(t, func(t *testing.T, srv *Server, outside *outsideTree, baseDir, filesURL, _ string) {
		for _, path := range []string{"esc_leaf", "esc_dir/secret.txt"} {
			t.Run(path, func(t *testing.T) {
				before := outside.snapshot(t)
				rec := doRequest(t, srv, http.MethodGet, filesURL+"/"+path+"?format=json", nil)

				assert.Equal(t, http.StatusBadRequest, rec.Code, "body: %s", rec.Body.String())
				assertNotLeaked(t, rec)
				outside.assertIntact(t, before)
			})
		}
	})
}

// ============================================================================
// GET — list
// ============================================================================

func TestSymlink_List(t *testing.T) {
	runMatrix(t, func(t *testing.T, srv *Server, outside *outsideTree, baseDir, filesURL, _ string) {
		before := outside.snapshot(t)
		rec := doRequest(t, srv, http.MethodGet, filesURL, nil)
		require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
		assertNotLeaked(t, rec)
		outside.assertIntact(t, before)

		var resp ProjectWorkspaceListResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))

		listed := map[string]bool{}
		for _, f := range resp.Files {
			listed[f.Path] = true
		}

		// The listing walks past a symlinked directory instead of descending
		// into it, so nothing beyond one shows up.
		for path := range listed {
			assert.False(t, strings.HasPrefix(path, "esc_dir/"),
				"listing descended through a symlinked directory: %s", path)
			assert.False(t, strings.HasPrefix(path, "in_dir/"),
				"listing descended through a symlinked directory: %s", path)
		}

		// The real file behind the in-base directory link is still reachable
		// by its real name.
		assert.True(t, listed[filepath.Join("real", "inside.txt")],
			"the genuine file went missing from the listing: %v", listed)

		// Links themselves remain visible — the browser should show what is
		// there, it just must not read through it. Their reported mode is the
		// link's own, from an lstat, not the target's.
		assert.True(t, listed["esc_leaf"], "the symlink itself should still be listed: %v", listed)
		for _, f := range resp.Files {
			if f.Path == "esc_leaf" {
				assert.True(t, strings.HasPrefix(f.Mode, "L"),
					"esc_leaf should be reported as a symlink, got mode %q", f.Mode)
			}
		}
	})
}

// ============================================================================
// GET — archive
// ============================================================================

func TestSymlink_Archive(t *testing.T) {
	runMatrix(t, func(t *testing.T, srv *Server, outside *outsideTree, baseDir, _, archiveURL string) {
		before := outside.snapshot(t)
		rec := doRequest(t, srv, http.MethodGet, archiveURL, nil)
		require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
		outside.assertIntact(t, before)

		// The zip is binary, so check the decoded entries rather than the raw
		// body — deflate would hide the secret from a substring search.
		zr, err := zip.NewReader(bytes.NewReader(rec.Body.Bytes()), int64(rec.Body.Len()))
		require.NoError(t, err)

		names := map[string]string{}
		for _, f := range zr.File {
			rc, err := f.Open()
			require.NoError(t, err)
			content, err := io.ReadAll(rc)
			require.NoError(t, rc.Close())
			require.NoError(t, err)
			names[f.Name] = string(content)
		}

		for name, content := range names {
			assert.NotContains(t, content, outsideSecret,
				"archive entry %q carries content from outside the served directory", name)
			assert.False(t, strings.HasPrefix(name, "esc_dir/"),
				"archive descended through a symlinked directory: %s", name)
		}

		// Links are left out of the archive entirely rather than followed.
		assert.NotContains(t, names, "esc_leaf")
		assert.NotContains(t, names, "in_link")
		assert.NotContains(t, names, "dangling")
		assert.NotContains(t, names, "dangling_rel")

		// The real content is still archived.
		assert.Equal(t, "inside content", names[filepath.Join("real", "inside.txt")])
	})
}

// ============================================================================
// POST — upload
// ============================================================================

func TestSymlink_Upload(t *testing.T) {
	runMatrix(t, func(t *testing.T, srv *Server, outside *outsideTree, baseDir, filesURL, _ string) {
		cases := []struct {
			name     string
			path     string
			wantCode int
		}{
			// Writing through a link to a file outside would overwrite it.
			{"escaping leaf", "esc_leaf", http.StatusBadRequest},
			// Writing beneath a link to a directory outside would create there.
			{"escaping intermediate dir", "esc_dir/landing/pwned.txt", http.StatusBadRequest},
			// The implicit parent-directory creation is its own sink: there is
			// no explicit mkdir verb, so this is the only way the handlers
			// create directories.
			{"escaping dir, implicit mkdir", "esc_dir/landing/new/deep.txt", http.StatusBadRequest},
			// A dangling absolute link would otherwise be created on write.
			{"dangling absolute", "dangling", http.StatusBadRequest},
			// The API never creates a symlink, so a link as the target is
			// refused even when it stays inside.
			{"inside leaf link", "in_link", http.StatusBadRequest},
			{"dangling relative", "dangling_rel", http.StatusBadRequest},
			// A directory link that stays inside must keep working.
			{"inside dir link", "in_dir/uploaded.txt", http.StatusOK},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				before := outside.snapshot(t)
				rec := doMultipartRequest(t, srv, http.MethodPost, filesURL,
					map[string][]byte{tc.path: []byte("written by the test")})

				assert.Equal(t, tc.wantCode, rec.Code, "body: %s", rec.Body.String())
				assertNotLeaked(t, rec)
				outside.assertIntact(t, before)
			})
		}

		// The permitted write landed inside the base, where it belongs.
		got, err := os.ReadFile(filepath.Join(baseDir, "real", "uploaded.txt"))
		require.NoError(t, err, "a write through an in-base directory link should have landed in the real directory")
		assert.Equal(t, "written by the test", string(got))

		assertSymlinkTargetsUntouched(t, baseDir)
	})
}

// ============================================================================
// PUT — write
// ============================================================================

func TestSymlink_Write(t *testing.T) {
	runMatrix(t, func(t *testing.T, srv *Server, outside *outsideTree, baseDir, filesURL, _ string) {
		cases := []struct {
			name     string
			path     string
			wantCode int
		}{
			{"escaping leaf", "esc_leaf", http.StatusBadRequest},
			{"escaping intermediate dir", "esc_dir/landing/pwned.txt", http.StatusBadRequest},
			{"escaping dir, implicit mkdir", "esc_dir/landing/new/deep.txt", http.StatusBadRequest},
			{"dangling absolute", "dangling", http.StatusBadRequest},
			{"inside dir link", "in_dir/written.txt", http.StatusOK},
			{"inside leaf link", "in_link", http.StatusBadRequest},
			{"dangling relative", "dangling_rel", http.StatusBadRequest},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				before := outside.snapshot(t)
				rec := doRequest(t, srv, http.MethodPut, filesURL+"/"+tc.path,
					ProjectWorkspaceWriteRequest{Content: "written by the test"})

				assert.Equal(t, tc.wantCode, rec.Code, "body: %s", rec.Body.String())
				assertNotLeaked(t, rec)
				outside.assertIntact(t, before)
			})
		}

		// The write through the in-base directory link landed in the real
		// directory.
		got, err := os.ReadFile(filepath.Join(baseDir, "real", "written.txt"))
		require.NoError(t, err)
		assert.Equal(t, "written by the test", string(got))

		assertSymlinkTargetsUntouched(t, baseDir)
	})
}

// ============================================================================
// DELETE
// ============================================================================

func TestSymlink_Delete(t *testing.T) {
	runMatrix(t, func(t *testing.T, srv *Server, outside *outsideTree, baseDir, filesURL, _ string) {
		// Deleting beneath a link to a directory outside must be refused
		// outright — that is someone else's file.
		t.Run("escaping intermediate dir", func(t *testing.T) {
			before := outside.snapshot(t)
			rec := doRequest(t, srv, http.MethodDelete, filesURL+"/esc_dir/victim.txt", nil)
			assert.Equal(t, http.StatusBadRequest, rec.Code, "body: %s", rec.Body.String())
			outside.assertIntact(t, before)
		})

		// Deleting the link itself is allowed and unlinks only the link. It is
		// visible in the listing, so refusing would strand it there with no
		// way to remove it.
		t.Run("escaping leaf removes the link, not the target", func(t *testing.T) {
			before := outside.snapshot(t)
			rec := doRequest(t, srv, http.MethodDelete, filesURL+"/esc_leaf", nil)
			assert.Equal(t, http.StatusNoContent, rec.Code, "body: %s", rec.Body.String())

			_, err := os.Lstat(filepath.Join(baseDir, "esc_leaf"))
			assert.True(t, os.IsNotExist(err), "the link should be gone from the base")
			outside.assertIntact(t, before)
		})

		t.Run("inside link removes the link, not the target", func(t *testing.T) {
			rec := doRequest(t, srv, http.MethodDelete, filesURL+"/in_link", nil)
			assert.Equal(t, http.StatusNoContent, rec.Code, "body: %s", rec.Body.String())

			_, err := os.Lstat(filepath.Join(baseDir, "in_link"))
			assert.True(t, os.IsNotExist(err), "the link should be gone")
			_, err = os.Stat(filepath.Join(baseDir, "real", "inside.txt"))
			assert.NoError(t, err, "deleting a link must not delete what it points at")
		})

		t.Run("dangling absolute", func(t *testing.T) {
			before := outside.snapshot(t)
			rec := doRequest(t, srv, http.MethodDelete, filesURL+"/dangling", nil)
			assert.Equal(t, http.StatusNoContent, rec.Code, "body: %s", rec.Body.String())

			_, err := os.Lstat(filepath.Join(baseDir, "dangling"))
			assert.True(t, os.IsNotExist(err), "the dangling link should be gone")
			outside.assertIntact(t, before)
		})

		t.Run("dangling relative", func(t *testing.T) {
			rec := doRequest(t, srv, http.MethodDelete, filesURL+"/dangling_rel", nil)
			assert.Equal(t, http.StatusNoContent, rec.Code, "body: %s", rec.Body.String())
			_, err := os.Lstat(filepath.Join(baseDir, "dangling_rel"))
			assert.True(t, os.IsNotExist(err), "the dangling link should be gone")
		})
	})
}

// ============================================================================
// The base directory itself
// ============================================================================

// A Root opened on a base that is itself a symlink confines nothing: os.OpenRoot
// follows the link and every operation below it is then confined to wherever
// the link pointed. The shared-dir leaf is the reachable case — its name is the
// last path component the resolver appends — so the guard is checked there.
func TestSymlink_SharedDirBaseIsSymlink(t *testing.T) {
	srv, _ := testServer(t)
	outside := newOutsideTree(t)

	project, _ := createTestHubManagedProject(t, srv, "Symlink SD Base")
	addSharedDirToProject(t, srv, project.ID, "scratch")
	sharedDirPath := resolveTestSharedDirPath(t, project, "scratch")

	// Stand the whole shared directory up as a link to somewhere else.
	require.NoError(t, os.MkdirAll(filepath.Dir(sharedDirPath), 0755))
	require.NoError(t, os.RemoveAll(sharedDirPath))
	require.NoError(t, os.Symlink(outside.dir, sharedDirPath))

	filesURL := fmt.Sprintf("/api/v1/projects/%s/shared-dirs/scratch/files", project.ID)
	before := outside.snapshot(t)

	// Reading the listing must not enumerate the link's target.
	rec := doRequest(t, srv, http.MethodGet, filesURL, nil)
	assert.Equal(t, http.StatusInternalServerError, rec.Code, "body: %s", rec.Body.String())
	assertNotLeaked(t, rec)

	// Nor may a single file be read out of it.
	rec = doRequest(t, srv, http.MethodGet, filesURL+"/secret.txt", nil)
	assertNotLeaked(t, rec)
	assert.NotEqual(t, http.StatusOK, rec.Code)

	// Nor written into, nor deleted from.
	rec = doRequest(t, srv, http.MethodPut, filesURL+"/planted.txt",
		ProjectWorkspaceWriteRequest{Content: "should never land"})
	assert.NotEqual(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

	rec = doRequest(t, srv, http.MethodDelete, filesURL+"/victim.txt", nil)
	assert.NotEqual(t, http.StatusNoContent, rec.Code, "body: %s", rec.Body.String())

	outside.assertIntact(t, before)
}

// The workspace base gets the same guard. Uploads and writes create the
// workspace when it is absent, so that a first write materializes it; that
// must not extend to adopting a symlink left in its place, because opening a
// root on a link follows it and everything below would then be confined to
// the link's target. Every verb of the file API and the archive is driven
// against a workspace that is itself a link, and each must refuse.
func TestSymlink_WorkspaceBaseIsSymlink(t *testing.T) {
	srv, _ := testServer(t)
	outside := newOutsideTree(t)
	project, workspacePath := createTestHubManagedProject(t, srv, "Symlink WS Base")

	// Stand the whole workspace up as a link to somewhere else.
	require.NoError(t, os.MkdirAll(filepath.Dir(workspacePath), 0755))
	require.NoError(t, os.RemoveAll(workspacePath))
	require.NoError(t, os.Symlink(outside.dir, workspacePath))

	filesURL := fmt.Sprintf("/api/v1/projects/%s/workspace/files", project.ID)
	archiveURL := fmt.Sprintf("/api/v1/projects/%s/workspace/archive", project.ID)
	before := outside.snapshot(t)

	// Reading the listing must not enumerate the link's target.
	rec := doRequest(t, srv, http.MethodGet, filesURL, nil)
	assert.Equal(t, http.StatusInternalServerError, rec.Code, "list: %s", rec.Body.String())
	assertNotLeaked(t, rec)
	assert.NotContains(t, rec.Body.String(), "victim.txt", "the listing enumerated the link target")

	// Nor may a single file be read out of it.
	rec = doRequest(t, srv, http.MethodGet, filesURL+"/secret.txt", nil)
	assert.Equal(t, http.StatusInternalServerError, rec.Code, "download: %s", rec.Body.String())
	assertNotLeaked(t, rec)

	// Nor archived: zip entry names are stored uncompressed, so a followed
	// link would show its file names in the body.
	rec = doRequest(t, srv, http.MethodGet, archiveURL, nil)
	assert.Equal(t, http.StatusInternalServerError, rec.Code, "archive: %d bytes", rec.Body.Len())
	assert.False(t, bytes.Contains(rec.Body.Bytes(), []byte(outsideSecret)),
		"archive response (%d bytes) leaked content from outside the served directory", rec.Body.Len())
	assert.False(t, bytes.Contains(rec.Body.Bytes(), []byte("victim.txt")),
		"the archive (%d bytes) enumerated the link target", rec.Body.Len())

	// Nor written into. PUT and POST are the verbs that may create the
	// workspace, so they are the ones that would adopt the link.
	rec = doRequest(t, srv, http.MethodPut, filesURL+"/planted.txt",
		ProjectWorkspaceWriteRequest{Content: "should never land"})
	assert.Equal(t, http.StatusInternalServerError, rec.Code, "write: %s", rec.Body.String())

	rec = doMultipartRequest(t, srv, http.MethodPost, filesURL,
		map[string][]byte{"uploaded.txt": []byte("should never land")})
	assert.Equal(t, http.StatusInternalServerError, rec.Code, "upload: %s", rec.Body.String())

	// Nor deleted from.
	rec = doRequest(t, srv, http.MethodDelete, filesURL+"/victim.txt", nil)
	assert.Equal(t, http.StatusInternalServerError, rec.Code, "delete: %s", rec.Body.String())

	outside.assertIntact(t, before)
	fi, err := os.Lstat(workspacePath)
	require.NoError(t, err)
	assert.NotZero(t, fi.Mode()&os.ModeSymlink, "the workspace link should be left as it was")
}

// Reading a shared directory that does not exist yet must not bring it into
// being. Browsing is not a provisioning operation, and creating the directory
// meant the hub reached along a path it had not established was safe.
func TestSymlink_ReadDoesNotCreateSharedDir(t *testing.T) {
	srv, _ := testServer(t)
	project, _ := createTestHubManagedProject(t, srv, "SD No Create On Read")
	addSharedDirToProject(t, srv, project.ID, "scratch")
	sharedDirPath := resolveTestSharedDirPath(t, project, "scratch")
	require.NoError(t, os.RemoveAll(sharedDirPath))

	filesURL := fmt.Sprintf("/api/v1/projects/%s/shared-dirs/scratch/files", project.ID)

	// A list of a directory that is not there is an empty list.
	rec := doRequest(t, srv, http.MethodGet, filesURL, nil)
	assert.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
	_, err := os.Lstat(sharedDirPath)
	assert.True(t, os.IsNotExist(err), "listing created the shared directory")

	// A read inside it is a 404.
	rec = doRequest(t, srv, http.MethodGet, filesURL+"/anything.txt", nil)
	assert.Equal(t, http.StatusNotFound, rec.Code, "body: %s", rec.Body.String())
	_, err = os.Lstat(sharedDirPath)
	assert.True(t, os.IsNotExist(err), "a read created the shared directory")

	// A write still creates it on first use, which is the case that needed it.
	rec = doRequest(t, srv, http.MethodPut, filesURL+"/first.txt",
		ProjectWorkspaceWriteRequest{Content: "hello"})
	assert.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
	got, err := os.ReadFile(filepath.Join(sharedDirPath, "first.txt"))
	require.NoError(t, err)
	assert.Equal(t, "hello", string(got))
}

// A workspace that does not exist behaves the same way.
func TestSymlink_ReadDoesNotCreateWorkspace(t *testing.T) {
	srv, _ := testServer(t)
	project, workspacePath := createTestHubManagedProject(t, srv, "WS No Create On Read")
	require.NoError(t, os.RemoveAll(workspacePath))

	filesURL := fmt.Sprintf("/api/v1/projects/%s/workspace/files", project.ID)

	rec := doRequest(t, srv, http.MethodGet, filesURL, nil)
	assert.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
	_, err := os.Lstat(workspacePath)
	assert.True(t, os.IsNotExist(err), "listing created the workspace")

	rec = doRequest(t, srv, http.MethodGet, filesURL+"/anything.txt", nil)
	assert.Equal(t, http.StatusNotFound, rec.Code, "body: %s", rec.Body.String())

	rec = doRequest(t, srv, http.MethodDelete, filesURL+"/anything.txt", nil)
	assert.Equal(t, http.StatusNotFound, rec.Code, "body: %s", rec.Body.String())
	_, err = os.Lstat(workspacePath)
	assert.True(t, os.IsNotExist(err), "a delete created the workspace")
}

// assertSymlinkTargetsUntouched checks that the refused writes to the inside
// leaf links changed neither the links nor what they point to.
func assertSymlinkTargetsUntouched(t *testing.T, baseDir string) {
	t.Helper()
	for _, link := range []string{"in_link", "dangling_rel"} {
		fi, err := os.Lstat(filepath.Join(baseDir, link))
		require.NoError(t, err)
		assert.NotZero(t, fi.Mode()&os.ModeSymlink, "%s should still be a symlink", link)
	}
	got, err := os.ReadFile(filepath.Join(baseDir, "real", "inside.txt"))
	require.NoError(t, err)
	assert.Equal(t, "inside content", string(got), "the in_link target was changed")
	_, err = os.Lstat(filepath.Join(baseDir, "no-such-file"))
	assert.True(t, os.IsNotExist(err), "the dangling_rel target was created (err %v)", err)
}
