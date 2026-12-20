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

package runtimebroker

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
	"github.com/GoogleCloudPlatform/scion/pkg/transfer"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWorkspaceUpload_SignedURLsEndToEnd(t *testing.T) {
	for _, tc := range []struct {
		name          string
		signedHeaders map[string]string
		urlSuffix     string
	}{
		{
			name: "GCS signed PUTs",
			signedHeaders: map[string]string{
				"Content-Type":                "application/octet-stream",
				"x-goog-content-length-range": "exact",
			},
			urlSuffix: "?X-Goog-Signature=gcs-secret-sig",
		},
		{
			name: "S3 signed PUTs",
			signedHeaders: map[string]string{
				"Content-Type": "application/octet-stream",
				"x-amz-acl":    "private",
			},
			urlSuffix: "?X-Amz-Signature=s3-secret-sig",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ws := t.TempDir()
			files := map[string]string{
				"main.go":          "package main\n",
				"sub/notes.txt":    "hello world",
				"ignored.log":      "should be excluded",
				"build/out.bin":    "also excluded",
				".scion/config.md": "identity excluded",
			}
			for rel, content := range files {
				full := filepath.Join(ws, filepath.FromSlash(rel))
				require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
				require.NoError(t, os.WriteFile(full, []byte(content), 0o644))
			}

			var mu sync.Mutex
			uploaded := map[string][]byte{}
			gotHeaders := map[string]http.Header{}
			gotLengths := map[string]int64{}

			objStore := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				require.Equal(t, http.MethodPut, r.Method)
				body, err := io.ReadAll(r.Body)
				require.NoError(t, err)
				rel := strings.TrimPrefix(r.URL.Path, "/obj/")
				mu.Lock()
				uploaded[rel] = body
				gotHeaders[rel] = r.Header.Clone()
				gotLengths[rel] = r.ContentLength
				mu.Unlock()
				w.WriteHeader(http.StatusOK)
			}))
			defer objStore.Close()

			cfg := DefaultServerConfig()
			cfg.StorageBucket = "" // No bucket configured on broker!
			mgr := &mockAgentManager{agents: []api.AgentInfo{{Name: "agent-slug", ContainerID: "cid-1"}}}
			rt := &runtime.MockRuntime{
				NameFunc:             func() string { return "docker" },
				GetWorkspacePathFunc: func(context.Context, string) (string, error) { return ws, nil },
			}
			srv := New(cfg, mgr, rt, config.RuntimeBuildRecord{})
			var gotTarget signedUploadTarget
			srv.signedUpload = signedUploadSettings{
				sleep: noSleep,
				requestBatch: func(_ context.Context, target signedUploadTarget, req *api.WorkspaceUploadRequest) (*api.WorkspaceUploadResponse, error) {
					gotTarget = target
					out := make([]api.WorkspaceUploadFile, 0, len(req.Files))
					for _, f := range req.Files {
						out = append(out, api.WorkspaceUploadFile{
							Path:    f.Path,
							URL:     objStore.URL + "/obj/" + f.Path + tc.urlSuffix,
							Headers: tc.signedHeaders,
						})
					}
					return &api.WorkspaceUploadResponse{
						Files:            out,
						Expires:          time.Now().Add(15 * time.Minute),
						ExpiresInSeconds: 900,
					}, nil
				},
			}

			bodyBytes, _ := json.Marshal(WorkspaceUploadRequest{
				AgentID:         "agent-canonical-id",
				Slug:            "agent-slug",
				ExcludePatterns: []string{"*.log", "build/**"},
			})
			req := httptest.NewRequest(http.MethodPost, "/api/v1/workspace/upload", bytes.NewReader(bodyBytes))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Scion-Hub-Connection", "hub-1")
			rec := httptest.NewRecorder()

			srv.handleWorkspaceUpload(rec, req)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

			var resp WorkspaceUploadResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
			require.NotNil(t, resp.Manifest)
			assert.Equal(t, "agent-canonical-id", gotTarget.AgentID)
			assert.Equal(t, 2, resp.UploadedFiles)
			assert.Equal(t, int64(len("package main\n")+len("hello world")), resp.UploadedBytes)

			// Only filtered manifest files are uploaded; excluded files, .scion, and manifest.json are absent.
			mu.Lock()
			defer mu.Unlock()
			assert.Len(t, uploaded, 2)
			assert.Equal(t, []byte("package main\n"), uploaded["main.go"])
			assert.Equal(t, []byte("hello world"), uploaded["sub/notes.txt"])
			assert.NotContains(t, uploaded, "ignored.log")
			assert.NotContains(t, uploaded, "build/out.bin")
			assert.NotContains(t, uploaded, ".scion/config.md")
			assert.NotContains(t, uploaded, "manifest.json")

			for rel, hdr := range gotHeaders {
				for k, v := range tc.signedHeaders {
					assert.Equal(t, v, hdr.Get(k), "header %s on %s", k, rel)
				}
			}
			assert.Equal(t, int64(len("package main\n")), gotLengths["main.go"])
			assert.Equal(t, int64(len("hello world")), gotLengths["sub/notes.txt"])
		})
	}
}

func TestWorkspaceUpload_BatchesOver500Files(t *testing.T) {
	ws := t.TempDir()
	total := api.WorkspaceUploadBatchSize + 5
	manifestFiles := make([]transfer.FileInfo, 0, total)
	for i := 0; i < total; i++ {
		rel := fmt.Sprintf("f-%04d.txt", i)
		require.NoError(t, os.WriteFile(filepath.Join(ws, rel), []byte("x"), 0o644))
		manifestFiles = append(manifestFiles, transfer.FileInfo{Path: rel, Size: 1})
	}

	var putCount atomic.Int32
	objStore := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		putCount.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer objStore.Close()

	var batchSizes []int
	srv := &Server{
		signedUpload: signedUploadSettings{
			sleep: noSleep,
			requestBatch: func(_ context.Context, _ signedUploadTarget, req *api.WorkspaceUploadRequest) (*api.WorkspaceUploadResponse, error) {
				batchSizes = append(batchSizes, len(req.Files))
				out := make([]api.WorkspaceUploadFile, 0, len(req.Files))
				for _, f := range req.Files {
					out = append(out, api.WorkspaceUploadFile{Path: f.Path, URL: objStore.URL + "/" + f.Path})
				}
				return &api.WorkspaceUploadResponse{Files: out, ExpiresInSeconds: 900}, nil
			},
		},
	}

	err := srv.signedWorkspaceUploadTarget(context.Background(), signedUploadTarget{AgentID: "a-1"}, ws, manifestFiles)
	require.NoError(t, err)
	assert.Equal(t, []int{api.WorkspaceUploadBatchSize, 5}, batchSizes)
	assert.Equal(t, int32(total), putCount.Load())
}

func TestWorkspaceUpload_RefreshOn403AndRetryOn5xx(t *testing.T) {
	t.Run("403 refreshes remaining files only", func(t *testing.T) {
		ws := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(ws, "a.txt"), []byte("aaa"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(ws, "b.txt"), []byte("bbb"), 0o644))

		var bAttempts atomic.Int32
		var aAttempts atomic.Int32
		objStore := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			if strings.HasSuffix(r.URL.Path, "/a.txt") {
				aAttempts.Add(1)
				w.WriteHeader(http.StatusOK)
				return
			}
			if bAttempts.Add(1) == 1 {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			w.WriteHeader(http.StatusOK)
		}))
		defer objStore.Close()

		var batchReqs [][]string
		srv := &Server{
			signedUpload: signedUploadSettings{
				sleep:       noSleep,
				concurrency: 1,
				requestBatch: func(_ context.Context, _ signedUploadTarget, req *api.WorkspaceUploadRequest) (*api.WorkspaceUploadResponse, error) {
					var paths []string
					out := make([]api.WorkspaceUploadFile, 0, len(req.Files))
					for _, f := range req.Files {
						paths = append(paths, f.Path)
						out = append(out, api.WorkspaceUploadFile{Path: f.Path, URL: objStore.URL + "/" + f.Path})
					}
					batchReqs = append(batchReqs, paths)
					return &api.WorkspaceUploadResponse{Files: out, ExpiresInSeconds: 900}, nil
				},
			},
		}

		err := srv.signedWorkspaceUploadTarget(context.Background(), signedUploadTarget{AgentID: "a-1"}, ws, []transfer.FileInfo{
			{Path: "a.txt", Size: 3},
			{Path: "b.txt", Size: 3},
		})
		require.NoError(t, err)
		assert.Equal(t, int32(1), aAttempts.Load(), "a.txt must not be re-uploaded after refresh")
		assert.Equal(t, int32(2), bAttempts.Load())
		assert.Equal(t, [][]string{{"a.txt", "b.txt"}, {"b.txt"}}, batchReqs)
	})

	t.Run("5xx retries and succeeds", func(t *testing.T) {
		ws := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(ws, "a.txt"), []byte("hello"), 0o644))

		var attempts atomic.Int32
		var gotBody []byte
		objStore := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			if attempts.Add(1) < 3 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			gotBody = b
			w.WriteHeader(http.StatusOK)
		}))
		defer objStore.Close()

		srv := &Server{
			signedUpload: signedUploadSettings{
				sleep: noSleep,
				requestBatch: func(_ context.Context, _ signedUploadTarget, req *api.WorkspaceUploadRequest) (*api.WorkspaceUploadResponse, error) {
					return &api.WorkspaceUploadResponse{
						Files:            []api.WorkspaceUploadFile{{Path: "a.txt", URL: objStore.URL + "/a.txt"}},
						ExpiresInSeconds: 900,
					}, nil
				},
			},
		}

		err := srv.signedWorkspaceUploadTarget(context.Background(), signedUploadTarget{AgentID: "a-1"}, ws, []transfer.FileInfo{
			{Path: "a.txt", Size: 5},
		})
		require.NoError(t, err)
		assert.Equal(t, int32(3), attempts.Load())
		assert.Equal(t, []byte("hello"), gotBody)
	})

	t.Run("repeatedly expired batch fails closed with signedClassExpired", func(t *testing.T) {
		ws := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(ws, "a.txt"), []byte("x"), 0o644))

		calls := 0
		srv := &Server{
			signedUpload: signedUploadSettings{
				sleep: noSleep,
				requestBatch: func(_ context.Context, _ signedUploadTarget, _ *api.WorkspaceUploadRequest) (*api.WorkspaceUploadResponse, error) {
					calls++
					return &api.WorkspaceUploadResponse{
						Files:            []api.WorkspaceUploadFile{{Path: "a.txt", URL: "https://example.invalid/a.txt?sig=SECRET"}},
						ExpiresInSeconds: 10, // under 60s refresh margin
					}, nil
				},
			},
		}
		err := srv.signedWorkspaceUploadTarget(context.Background(), signedUploadTarget{AgentID: "a-1"}, ws, []transfer.FileInfo{
			{Path: "a.txt", Size: 1},
		})
		var ue *signedUploadError
		require.ErrorAs(t, err, &ue)
		assert.Equal(t, signedClassExpired, ue.Class)
		assert.Equal(t, 1+signedDownloadMaxIdleRefreshes, calls)
		assert.NotContains(t, err.Error(), "SECRET")
	})
}

func TestWorkspaceUpload_Redaction(t *testing.T) {
	const secretSig = "TOPSECRET-UPLOAD-SIG-99999"
	ws := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(ws, "a.txt"), []byte("data"), 0o644))

	objStore := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("raw-s3-body-" + secretSig))
	}))
	defer objStore.Close()

	cfg := DefaultServerConfig()
	mgr := &mockAgentManager{agents: []api.AgentInfo{{Name: "agent-1", ContainerID: "cid-1"}}}
	rt := &runtime.MockRuntime{
		NameFunc:             func() string { return "docker" },
		GetWorkspacePathFunc: func(context.Context, string) (string, error) { return ws, nil },
	}
	srv := New(cfg, mgr, rt, config.RuntimeBuildRecord{})
	logs := captureLifecycleJSONLog(srv)
	srv.signedUpload = signedUploadSettings{
		sleep: noSleep,
		requestBatch: func(_ context.Context, _ signedUploadTarget, _ *api.WorkspaceUploadRequest) (*api.WorkspaceUploadResponse, error) {
			return &api.WorkspaceUploadResponse{
				Files:            []api.WorkspaceUploadFile{{Path: "a.txt", URL: objStore.URL + "/a.txt?X-Amz-Signature=" + secretSig}},
				ExpiresInSeconds: 900,
			}, nil
		},
	}

	bodyBytes, _ := json.Marshal(WorkspaceUploadRequest{Slug: "agent-1"})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/workspace/upload", bytes.NewReader(bodyBytes))
	rec := httptest.NewRecorder()
	srv.handleWorkspaceUpload(rec, req)

	require.Equal(t, http.StatusInternalServerError, rec.Code)
	assert.NotContains(t, rec.Body.String(), secretSig)
	assert.NotContains(t, rec.Body.String(), objStore.URL)
	assert.NotContains(t, logs.String(), secretSig)
	assert.NotContains(t, logs.String(), objStore.URL)
}

func TestWorkspaceApply_SignedURLsEndToEnd(t *testing.T) {
	ws := t.TempDir()
	// Pre-populate .scion identity (must be preserved) and an extraneous file (must be removed).
	require.NoError(t, os.MkdirAll(filepath.Join(ws, ".scion"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(ws, ".scion", "id"), []byte("keep-me"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(ws, "stale.txt"), []byte("old"), 0o644))

	remoteFiles := map[string]string{
		"run.sh":      "#!/bin/sh\necho hi\n",
		"sub/data.md": "fresh content",
	}
	objStore := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rel := strings.TrimPrefix(r.URL.Path, "/obj/")
		content, ok := remoteFiles[rel]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(content))
	}))
	defer objStore.Close()

	cfg := DefaultServerConfig()
	cfg.StorageBucket = "" // No bucket configured on broker!
	mgr := &mockAgentManager{agents: []api.AgentInfo{{Name: "agent-slug", ContainerID: "cid-1"}}}
	rt := &runtime.MockRuntime{
		NameFunc:             func() string { return "docker" },
		GetWorkspacePathFunc: func(context.Context, string) (string, error) { return ws, nil },
	}
	srv := New(cfg, mgr, rt, config.RuntimeBuildRecord{})
	var gotReq CreateAgentRequest
	srv.signedDownload = signedDownloadSettings{
		sleep: noSleep,
		fetchPage: func(_ context.Context, req CreateAgentRequest, _ string) (*api.WorkspaceDownloadResponse, error) {
			gotReq = req
			return &api.WorkspaceDownloadResponse{
				Files: []api.WorkspaceDownloadFile{
					{Path: "run.sh", URL: objStore.URL + "/obj/run.sh?sig=secret", Size: int64(len(remoteFiles["run.sh"]))},
					{Path: "sub/data.md", URL: objStore.URL + "/obj/sub/data.md?sig=secret", Size: int64(len(remoteFiles["sub/data.md"]))},
				},
				ExpiresInSeconds: 900,
			}, nil
		},
	}

	bodyBytes, _ := json.Marshal(WorkspaceApplyRequest{
		AgentID: "agent-canonical-id",
		Slug:    "agent-slug",
		Manifest: &transfer.Manifest{
			Version: "1.0",
			Files: []transfer.FileInfo{
				{Path: "run.sh", Size: int64(len(remoteFiles["run.sh"])), Mode: "0755"},
				{Path: "sub/data.md", Size: int64(len(remoteFiles["sub/data.md"])), Mode: "0644"},
			},
		},
	})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/workspace/apply", bytes.NewReader(bodyBytes))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Scion-Hub-Connection", "hub-1")
	rec := httptest.NewRecorder()

	srv.handleWorkspaceApply(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var resp WorkspaceApplyResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.True(t, resp.Applied)
	assert.Equal(t, 2, resp.FilesApplied)
	assert.Equal(t, "agent-canonical-id", gotReq.ID)

	// Verify files applied, mode applied, .scion preserved, stale file removed.
	gotRun, err := os.ReadFile(filepath.Join(ws, "run.sh"))
	require.NoError(t, err)
	assert.Equal(t, remoteFiles["run.sh"], string(gotRun))
	fi, err := os.Stat(filepath.Join(ws, "run.sh"))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o755), fi.Mode().Perm())

	gotID, err := os.ReadFile(filepath.Join(ws, ".scion", "id"))
	require.NoError(t, err)
	assert.Equal(t, "keep-me", string(gotID))

	_, err = os.Stat(filepath.Join(ws, "stale.txt"))
	assert.True(t, os.IsNotExist(err), "stale file should have been removed by applyStageInPlace")
}

func TestApplyFilePermissions_ContainmentAndSymlinks(t *testing.T) {
	parent := t.TempDir()
	ws := filepath.Join(parent, "ws")
	outside := filepath.Join(parent, "outside")
	require.NoError(t, os.MkdirAll(ws, 0o755))
	require.NoError(t, os.MkdirAll(outside, 0o755))

	outsideFile := filepath.Join(outside, "victim.txt")
	require.NoError(t, os.WriteFile(outsideFile, []byte("untouched"), 0o600))

	// File symlink pointing outside workspace.
	require.NoError(t, os.Symlink(outsideFile, filepath.Join(ws, "escape-link.txt")))
	// Directory symlink pointing outside workspace.
	require.NoError(t, os.Symlink(outside, filepath.Join(ws, "escape-dir")))
	// Regular file inside workspace (test masking of setuid/setgid/sticky bits).
	insideFile := filepath.Join(ws, "script.sh")
	require.NoError(t, os.WriteFile(insideFile, []byte("#!/bin/sh\n"), 0o644))
	// .scion file inside workspace (must be refused).
	require.NoError(t, os.MkdirAll(filepath.Join(ws, ".scion"), 0o755))
	scionFile := filepath.Join(ws, ".scion", "id")
	require.NoError(t, os.WriteFile(scionFile, []byte("id"), 0o600))

	srv := &Server{}
	err := srv.applyFilePermissions(ws, []transfer.FileInfo{
		{Path: "../outside/victim.txt", Mode: "0777"},
		{Path: outsideFile, Mode: "0777"},
		{Path: "escape-link.txt", Mode: "0777"},
		{Path: "escape-dir/victim.txt", Mode: "0777"},
		{Path: ".scion/id", Mode: "0777"},
		{Path: "script.sh", Mode: "04755"},
	})
	assert.Error(t, err, "invalid/traversal/excluded paths must report an error")

	// Outside file mode must remain 0600 (never chmodded through .., absolute path, or symlinks).
	outInfo, err := os.Stat(outsideFile)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), outInfo.Mode().Perm())

	// .scion/id mode must remain 0600.
	scionInfo, err := os.Stat(scionFile)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), scionInfo.Mode().Perm())

	// Regular inside file gets 0755 with setuid bit masked off.
	inInfo, err := os.Stat(insideFile)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o755), inInfo.Mode()&(os.ModePerm|os.ModeSetuid|os.ModeSetgid|os.ModeSticky))
}
