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
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testWorkspaceBodyLimit lowers workspaceBodyLimit so the oversized-body
// tests stay small.
const testWorkspaceBodyLimit = 4096

// assertNoEntry fails when rel exists under rootPath.
func assertNoEntry(t *testing.T, rootPath, rel string) {
	t.Helper()
	_, err := os.Lstat(filepath.Join(rootPath, filepath.FromSlash(rel)))
	assert.True(t, os.IsNotExist(err), "%s exists (err %v)", rel, err)
}

type workspaceWriteGuardTarget struct {
	name     string
	baseURL  string
	rootPath string
}

func workspaceWriteGuardTargets(t *testing.T, srv *Server, projectName string) []workspaceWriteGuardTarget {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	project, workspacePath := createTestHubManagedProject(t, srv, projectName)
	const sharedDirName = "shared"
	addSharedDirToProject(t, srv, project.ID, sharedDirName)
	sharedDirPath := resolveTestSharedDirPath(t, project, sharedDirName)
	return []workspaceWriteGuardTarget{
		{
			name:     "workspace",
			baseURL:  fmt.Sprintf("/api/v1/projects/%s/workspace/files", project.ID),
			rootPath: workspacePath,
		},
		{
			name:     "shared-dir",
			baseURL:  fmt.Sprintf("/api/v1/projects/%s/shared-dirs/%s/files", project.ID, sharedDirName),
			rootPath: sharedDirPath,
		},
	}
}

func TestProjectWorkspaceWrite_DotGitPathRefused(t *testing.T) {
	srv, _ := testServer(t)
	targets := workspaceWriteGuardTargets(t, srv, "WS Write DotGit")

	for _, target := range targets {
		t.Run(target.name, func(t *testing.T) {
			for name, p := range map[string]string{
				"top":       ".git/config",
				"uppercase": ".GIT/config",
				"nested":    "a/.git/b",
			} {
				t.Run(name, func(t *testing.T) {
					body := ProjectWorkspaceWriteRequest{Content: "[core]\n"}
					rec := doRequest(t, srv, http.MethodPut, target.baseURL+"/"+p, body)
					assert.Equal(t, http.StatusBadRequest, rec.Code, "body: %s", rec.Body.String())
					assert.Contains(t, rec.Body.String(), ".git component")
					assertNoEntry(t, target.rootPath, p)
					// Nothing is created on the way either.
					assertNoEntry(t, target.rootPath, strings.SplitN(p, "/", 2)[0])
				})
			}
		})
	}
}

func TestProjectWorkspaceUpload_DotGitPathRefused(t *testing.T) {
	srv, _ := testServer(t)
	targets := workspaceWriteGuardTargets(t, srv, "WS Upload DotGit")

	// A refused name refuses the whole upload: no allowed file in the same
	// request is written either. The handler walks the form's file map, whose
	// order is random, so a handler that validated inside its write loop
	// would pass only when the refused name came first. With 16 allowed
	// names that happens with probability 1/17 per request, and each request
	// builds a fresh map, so uploadRounds requests miss it with probability
	// 17^-3, below 2^-12.
	const allowedFiles = 16
	const uploadRounds = 3
	files := map[string][]byte{".Git/hooks/pre-commit": []byte("#!/bin/sh\n")}
	for i := range allowedFiles {
		files[fmt.Sprintf("ok-%02d.txt", i)] = []byte("fine")
	}
	for _, target := range targets {
		t.Run(target.name, func(t *testing.T) {
			for round := range uploadRounds {
				rec := doMultipartRequest(t, srv, http.MethodPost, target.baseURL, files)
				assert.Equal(t, http.StatusBadRequest, rec.Code, "round %d body: %s", round, rec.Body.String())
				assert.Contains(t, rec.Body.String(), ".git component")
				for name := range files {
					assertNoEntry(t, target.rootPath, name)
				}
				assertNoEntry(t, target.rootPath, ".Git")
			}
		})
	}
}

func TestProjectWorkspaceDelete_DotGitPathRefused(t *testing.T) {
	srv, _ := testServer(t)
	targets := workspaceWriteGuardTargets(t, srv, "WS Delete DotGit")

	for _, target := range targets {
		t.Run(target.name, func(t *testing.T) {
			cfg := filepath.Join(target.rootPath, ".git", "config")
			require.NoError(t, os.MkdirAll(filepath.Dir(cfg), 0o755))
			require.NoError(t, os.WriteFile(cfg, []byte("[core]\n"), 0o644))

			rec := doRequest(t, srv, http.MethodDelete, target.baseURL+"/.git/config", nil)
			assert.Equal(t, http.StatusBadRequest, rec.Code, "body: %s", rec.Body.String())
			_, err := os.Stat(cfg)
			assert.NoError(t, err, ".git/config was removed")
		})
	}
}

func TestProjectWorkspaceWrite_OversizedBodyRefused(t *testing.T) {
	srv, _ := testServer(t)
	srv.workspaceBodyLimitForTest = testWorkspaceBodyLimit
	targets := workspaceWriteGuardTargets(t, srv, "WS Write Oversized")

	for _, target := range targets {
		t.Run(target.name, func(t *testing.T) {
			body := ProjectWorkspaceWriteRequest{Content: strings.Repeat("a", 2*testWorkspaceBodyLimit)}
			rec := doRequest(t, srv, http.MethodPut, target.baseURL+"/big.txt", body)
			assert.Equal(t, http.StatusRequestEntityTooLarge, rec.Code, "body: %s", rec.Body.String())
			assert.Contains(t, rec.Body.String(), "payload_too_large")
			assert.Contains(t, rec.Body.String(), formatByteSize(testWorkspaceBodyLimit))
			assertNoEntry(t, target.rootPath, "big.txt")

			// A body under the limit is still written.
			small := ProjectWorkspaceWriteRequest{Content: "small"}
			rec = doRequest(t, srv, http.MethodPut, target.baseURL+"/docs/small.txt", small)
			require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
			content, err := os.ReadFile(filepath.Join(target.rootPath, "docs", "small.txt"))
			require.NoError(t, err)
			assert.Equal(t, "small", string(content))
		})
	}
}

func TestProjectWorkspaceUpload_OversizedBodyRefused(t *testing.T) {
	srv, _ := testServer(t)
	srv.workspaceBodyLimitForTest = testWorkspaceBodyLimit
	targets := workspaceWriteGuardTargets(t, srv, "WS Upload Oversized")

	for _, target := range targets {
		t.Run(target.name, func(t *testing.T) {
			files := map[string][]byte{
				"big.bin": []byte(strings.Repeat("b", 2*testWorkspaceBodyLimit)),
			}
			rec := doMultipartRequest(t, srv, http.MethodPost, target.baseURL, files)
			assert.Equal(t, http.StatusRequestEntityTooLarge, rec.Code, "body: %s", rec.Body.String())
			assert.Contains(t, rec.Body.String(), "payload_too_large")
			assert.Contains(t, rec.Body.String(), formatByteSize(testWorkspaceBodyLimit))
			assertNoEntry(t, target.rootPath, "big.bin")

			// An upload under the limit is still written.
			rec = doMultipartRequest(t, srv, http.MethodPost, target.baseURL,
				map[string][]byte{"small.txt": []byte("small")})
			require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
			content, err := os.ReadFile(filepath.Join(target.rootPath, "small.txt"))
			require.NoError(t, err)
			assert.Equal(t, "small", string(content))
		})
	}
}

func TestProjectWorkspaceUpload_ConfigurablePerFileLimit(t *testing.T) {
	srv, _ := testServer(t)
	srv.config.Uploads.MaxWorkspaceFileSize = 1024
	project, workspacePath := createTestHubManagedProject(t, srv, "WS Upload Limit")

	// A file above the configured per-file limit gets 413 payload_too_large
	// naming the real limit and leaves nothing written.
	rec := doMultipartRequest(t, srv, http.MethodPost, fmt.Sprintf("/api/v1/projects/%s/workspace/files", project.ID),
		map[string][]byte{"too-big.bin": []byte(strings.Repeat("x", 1025))})
	assert.Equal(t, http.StatusRequestEntityTooLarge, rec.Code, "body: %s", rec.Body.String())
	assert.Contains(t, rec.Body.String(), "payload_too_large")
	assert.Contains(t, rec.Body.String(), "1024")
	assertNoEntry(t, workspacePath, "too-big.bin")

	// A file at the configured per-file limit succeeds.
	rec = doMultipartRequest(t, srv, http.MethodPost, fmt.Sprintf("/api/v1/projects/%s/workspace/files", project.ID),
		map[string][]byte{"ok.bin": []byte(strings.Repeat("y", 1024))})
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
	content, err := os.ReadFile(filepath.Join(workspacePath, "ok.bin"))
	require.NoError(t, err)
	assert.Len(t, content, 1024)
}

func TestValidateWorkspaceWritePath(t *testing.T) {
	refused := []string{".git", ".git/config", ".GIT/config", "a/.git/b", "a/.Git", ".git./x", `a\.git\config`, "../x", ""}
	for _, p := range refused {
		assert.Error(t, validateWorkspaceWritePath(p), "path %q", p)
	}
	allowed := []string{"README.md", ".gitignore", ".github/workflows/ci.yml", "a/git/b", "a/x.git/b", "docs/.gitkeep"}
	for _, p := range allowed {
		assert.NoError(t, validateWorkspaceWritePath(p), "path %q", p)
	}
}
