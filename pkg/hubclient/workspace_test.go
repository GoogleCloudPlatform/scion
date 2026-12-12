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

package hubclient

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/transfer"
)

func TestWorkspaceSyncFrom(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("expected POST, got %s", r.Method)
		}
		if r.URL.Path != "/api/v1/agents/agent-123/workspace/sync-from" {
			t.Errorf("expected path /api/v1/agents/agent-123/workspace/sync-from, got %s", r.URL.Path)
		}

		// Check request body if provided
		if r.ContentLength > 0 {
			var req struct {
				ExcludePatterns []string `json:"excludePatterns"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("failed to decode request: %v", err)
			}
			if len(req.ExcludePatterns) != 1 || req.ExcludePatterns[0] != ".git/**" {
				t.Errorf("expected excludePatterns ['.git/**'], got %v", req.ExcludePatterns)
			}
		}

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"manifest": {
				"version": "1.0",
				"contentHash": "sha256:abc123",
				"files": [
					{"path":"src/main.go","size":1024,"hash":"sha256:def456"},
					{"path":"README.md","size":256,"hash":"sha256:789abc"}
				]
			},
			"downloadUrls": [
				{"path":"src/main.go","url":"https://storage.example.com/main.go?token=abc","size":1024,"hash":"sha256:def456"},
				{"path":"README.md","url":"https://storage.example.com/readme.md","size":256,"hash":"sha256:789abc"}
			],
			"expires": "2030-01-02T03:04:05Z"
		}`))
	}))
	defer server.Close()

	client, _ := New(server.URL)
	resp, err := client.Workspace().SyncFrom(context.Background(), "agent-123", &SyncFromOptions{
		ExcludePatterns: []string{".git/**"},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resp.Manifest == nil {
		t.Fatal("expected non-nil manifest")
	}
	if len(resp.Manifest.Files) != 2 {
		t.Errorf("expected 2 files in manifest, got %d", len(resp.Manifest.Files))
	}
	if len(resp.DownloadURLs) != 2 {
		t.Fatalf("expected 2 download URLs, got %d", len(resp.DownloadURLs))
	}
	want := transfer.DownloadURLInfo{
		Path: "src/main.go",
		URL:  "https://storage.example.com/main.go?token=abc",
		Size: 1024,
		Hash: "sha256:def456",
	}
	if got := resp.DownloadURLs[0]; got != want {
		t.Errorf("first download = %+v, want %+v", got, want)
	}
}

func TestWorkspaceSyncTo(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("expected POST, got %s", r.Method)
		}
		if r.URL.Path != "/api/v1/agents/agent-456/workspace/sync-to" {
			t.Errorf("expected path /api/v1/agents/agent-456/workspace/sync-to, got %s", r.URL.Path)
		}

		var req struct {
			Files []transfer.FileInfo `json:"files"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("failed to decode request: %v", err)
		}
		if len(req.Files) != 3 {
			t.Errorf("expected 3 files, got %d", len(req.Files))
		}

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"uploadUrls": [
				{
					"path": "src/main.go",
					"url": "https://storage.example.com/upload/main.go?token=xyz",
					"method": "PUT",
					"headers": {"Content-Type": "application/octet-stream"},
					"expires": "2030-01-02T03:04:05Z"
				},
				{"path":"src/lib.go","url":"https://storage.example.com/upload/lib.go","method":"PUT"}
			],
			"existingFiles": ["README.md"],
			"expires": "2030-01-02T03:04:05Z"
		}`))
	}))
	defer server.Close()

	client, _ := New(server.URL)
	files := []transfer.FileInfo{
		{Path: "src/main.go", Size: 1024, Hash: "sha256:new123"},
		{Path: "src/lib.go", Size: 512, Hash: "sha256:new456"},
		{Path: "README.md", Size: 256, Hash: "sha256:existing"},
	}

	resp, err := client.Workspace().SyncTo(context.Background(), "agent-456", files)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(resp.UploadURLs) != 2 {
		t.Fatalf("expected 2 upload URLs, got %d", len(resp.UploadURLs))
	}
	upload := resp.UploadURLs[0]
	if upload.Path != "src/main.go" || upload.URL != "https://storage.example.com/upload/main.go?token=xyz" {
		t.Errorf("unexpected first upload path or URL: %+v", upload)
	}
	if upload.Method != http.MethodPut || upload.Headers["Content-Type"] != "application/octet-stream" {
		t.Errorf("expected PUT with application/octet-stream, got %q with %v", upload.Method, upload.Headers)
	}
	if upload.Expires.IsZero() || !upload.Expires.Equal(resp.Expires) {
		t.Errorf("first upload expires at %v, want response expiry %v", upload.Expires, resp.Expires)
	}
	if len(resp.ExistingFiles) != 1 {
		t.Fatalf("expected 1 existing file, got %d", len(resp.ExistingFiles))
	}
	if resp.ExistingFiles[0] != "README.md" {
		t.Errorf("expected existing file 'README.md', got %q", resp.ExistingFiles[0])
	}
}

func TestWorkspaceSyncToFinalize(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("expected POST, got %s", r.Method)
		}
		if r.URL.Path != "/api/v1/agents/agent-789/workspace/sync-to/finalize" {
			t.Errorf("expected path /api/v1/agents/agent-789/workspace/sync-to/finalize, got %s", r.URL.Path)
		}

		var req struct {
			Manifest *transfer.Manifest `json:"manifest"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("failed to decode request: %v", err)
		}
		if req.Manifest == nil {
			t.Error("expected non-nil manifest in request")
		} else if len(req.Manifest.Files) != 2 {
			t.Errorf("expected 2 files in manifest, got %d", len(req.Manifest.Files))
		}

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"applied": true,
			"contentHash": "sha256:finalhash",
			"filesApplied": 2,
			"bytesTransferred": 1536
		}`))
	}))
	defer server.Close()

	client, _ := New(server.URL)
	manifest := &transfer.Manifest{
		Version: "1.0",
		Files: []transfer.FileInfo{
			{Path: "src/main.go", Size: 1024, Hash: "sha256:abc"},
			{Path: "src/lib.go", Size: 512, Hash: "sha256:def"},
		},
	}

	resp, err := client.Workspace().FinalizeSyncTo(context.Background(), "agent-789", manifest)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !resp.Applied {
		t.Error("expected applied=true")
	}
	if resp.FilesApplied != 2 {
		t.Errorf("expected 2 files applied, got %d", resp.FilesApplied)
	}
	if resp.BytesTransferred != 1536 {
		t.Errorf("expected 1536 bytes transferred, got %d", resp.BytesTransferred)
	}
	if resp.ContentHash != "sha256:finalhash" {
		t.Errorf("expected content hash 'sha256:finalhash', got %q", resp.ContentHash)
	}
}

func TestWorkspaceGetStatus(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("expected GET, got %s", r.Method)
		}
		if r.URL.Path != "/api/v1/agents/agent-status/workspace" {
			t.Errorf("expected path /api/v1/agents/agent-status/workspace, got %s", r.URL.Path)
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(WorkspaceStatusResponse{
			Slug:       "agent-status",
			ProjectID:  "project-xyz",
			StorageURI: "gs://bucket/workspaces/project-xyz/agent-status/",
			LastSync: &WorkspaceSyncInfo{
				Direction:   "from",
				Timestamp:   time.Now().Add(-1 * time.Hour),
				ContentHash: "sha256:lastsync",
				FileCount:   15,
				TotalSize:   102400,
			},
		})
	}))
	defer server.Close()

	client, _ := New(server.URL)
	resp, err := client.Workspace().GetStatus(context.Background(), "agent-status")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resp.Slug != "agent-status" {
		t.Errorf("expected agent ID 'agent-status', got %q", resp.Slug)
	}
	if resp.ProjectID != "project-xyz" {
		t.Errorf("expected project ID 'project-xyz', got %q", resp.ProjectID)
	}
	if resp.StorageURI == "" {
		t.Error("expected non-empty storage URI")
	}
	if resp.LastSync == nil {
		t.Fatal("expected non-nil LastSync")
	}
	if resp.LastSync.Direction != "from" {
		t.Errorf("expected direction 'from', got %q", resp.LastSync.Direction)
	}
	if resp.LastSync.FileCount != 15 {
		t.Errorf("expected 15 files, got %d", resp.LastSync.FileCount)
	}
}

func TestWorkspaceSyncFromNilOptions(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// With nil options, request body should be nil or empty
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(SyncFromResponse{
			Manifest: &transfer.Manifest{
				Version: "1.0",
				Files:   []transfer.FileInfo{},
			},
			DownloadURLs: []transfer.DownloadURLInfo{},
			Expires:      time.Now().Add(15 * time.Minute),
		})
	}))
	defer server.Close()

	client, _ := New(server.URL)
	resp, err := client.Workspace().SyncFrom(context.Background(), "agent-empty", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resp.Manifest == nil {
		t.Fatal("expected non-nil manifest")
	}
	if len(resp.Manifest.Files) != 0 {
		t.Errorf("expected 0 files, got %d", len(resp.Manifest.Files))
	}
}

func TestWorkspaceServiceAvailable(t *testing.T) {
	client, err := New("https://hub.example.com")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if client.Workspace() == nil {
		t.Error("expected non-nil workspace service")
	}
}

// Error handling tests

func TestWorkspaceSyncFrom_NotFound(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"error": map[string]string{
				"code":    "not_found",
				"message": "Agent not found",
			},
		})
	}))
	defer server.Close()

	client, _ := New(server.URL)
	_, err := client.Workspace().SyncFrom(context.Background(), "nonexistent", nil)
	if err == nil {
		t.Fatal("expected error for 404 response")
	}
}

func TestWorkspaceSyncFrom_Conflict(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"error": map[string]string{
				"code":    "conflict",
				"message": "Agent is not running",
			},
		})
	}))
	defer server.Close()

	client, _ := New(server.URL)
	_, err := client.Workspace().SyncFrom(context.Background(), "stopped-agent", nil)
	if err == nil {
		t.Fatal("expected error for 409 response")
	}
}

func TestWorkspaceSyncTo_BadRequest(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"error": map[string]string{
				"code":    "validation_error",
				"message": "files list is required",
			},
		})
	}))
	defer server.Close()

	client, _ := New(server.URL)
	_, err := client.Workspace().SyncTo(context.Background(), "agent-123", []transfer.FileInfo{})
	if err == nil {
		t.Fatal("expected error for 400 response")
	}
}

// TestWorkspaceSyncToFinalize_Warnings checks that hub warnings on the
// finalize response (e.g. workspace files ignored for empty-per-agent) are
// decoded from the raw wire JSON.
func TestWorkspaceSyncToFinalize_Warnings(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"applied":true,"filesApplied":0,"warnings":["files ignored","other"]}`))
	}))
	defer server.Close()

	client, _ := New(server.URL)
	resp, err := client.Workspace().FinalizeSyncTo(context.Background(), "agent-1", &transfer.Manifest{Version: "1.0"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(resp.Warnings) != 2 || resp.Warnings[0] != "files ignored" || resp.Warnings[1] != "other" {
		t.Errorf("warnings = %q, want [files ignored other]", resp.Warnings)
	}
}

func TestWorkspaceSyncToFinalize_Unauthorized(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"error": map[string]string{
				"code":    "unauthorized",
				"message": "Invalid or missing authorization token",
			},
		})
	}))
	defer server.Close()

	client, _ := New(server.URL)
	manifest := &transfer.Manifest{Version: "1.0", Files: []transfer.FileInfo{}}
	_, err := client.Workspace().FinalizeSyncTo(context.Background(), "agent-123", manifest)
	if err == nil {
		t.Fatal("expected error for 401 response")
	}
}

func TestWorkspaceGetStatus_InternalServerError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"error": map[string]string{
				"code":    "internal_error",
				"message": "Database error",
			},
		})
	}))
	defer server.Close()

	client, _ := New(server.URL)
	_, err := client.Workspace().GetStatus(context.Background(), "agent-123")
	if err == nil {
		t.Fatal("expected error for 500 response")
	}
}

func TestWorkspaceSyncFrom_InvalidJSON(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{invalid json`))
	}))
	defer server.Close()

	client, _ := New(server.URL)
	_, err := client.Workspace().SyncFrom(context.Background(), "agent-123", nil)
	if err == nil {
		t.Fatal("expected error for invalid JSON response")
	}
}

func TestWorkspaceSyncTo_InvalidJSON(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`not json at all`))
	}))
	defer server.Close()

	client, _ := New(server.URL)
	files := []transfer.FileInfo{{Path: "test.txt", Size: 100, Hash: "sha256:abc"}}
	_, err := client.Workspace().SyncTo(context.Background(), "agent-123", files)
	if err == nil {
		t.Fatal("expected error for invalid JSON response")
	}
}

func TestWorkspaceGetStatus_GatewayTimeout(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusGatewayTimeout)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"error": map[string]string{
				"code":    "gateway_timeout",
				"message": "Runtime Broker unreachable",
			},
		})
	}))
	defer server.Close()

	client, _ := New(server.URL)
	_, err := client.Workspace().GetStatus(context.Background(), "agent-123")
	if err == nil {
		t.Fatal("expected error for 504 response")
	}
}

func TestWorkspaceSyncFrom_ContextCancelled(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Delay response to allow context cancellation
		time.Sleep(100 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	client, _ := New(server.URL)
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // Cancel immediately

	_, err := client.Workspace().SyncFrom(ctx, "agent-123", nil)
	if err == nil {
		t.Fatal("expected error for cancelled context")
	}
}

func TestWorkspaceSyncTo_Forbidden(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"error": map[string]string{
				"code":    "forbidden",
				"message": "Access denied to agent",
			},
		})
	}))
	defer server.Close()

	client, _ := New(server.URL)
	files := []transfer.FileInfo{{Path: "test.txt", Size: 100, Hash: "sha256:abc"}}
	_, err := client.Workspace().SyncTo(context.Background(), "agent-123", files)
	if err == nil {
		t.Fatal("expected error for 403 response")
	}
}

func TestWorkspaceSyncToFinalize_BadGateway(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"error": map[string]string{
				"code":    "runtime_error",
				"message": "Failed to apply workspace",
			},
		})
	}))
	defer server.Close()

	client, _ := New(server.URL)
	manifest := &transfer.Manifest{
		Version: "1.0",
		Files:   []transfer.FileInfo{{Path: "test.txt", Size: 100, Hash: "sha256:abc"}},
	}
	_, err := client.Workspace().FinalizeSyncTo(context.Background(), "agent-123", manifest)
	if err == nil {
		t.Fatal("expected error for 502 response")
	}
}

func TestWorkspaceGetStatus_NoLastSync(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(WorkspaceStatusResponse{
			Slug:       "agent-new",
			ProjectID:  "project-1",
			StorageURI: "gs://bucket/workspaces/project-1/agent-new/",
			LastSync:   nil, // No sync yet
		})
	}))
	defer server.Close()

	client, _ := New(server.URL)
	resp, err := client.Workspace().GetStatus(context.Background(), "agent-new")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resp.LastSync != nil {
		t.Error("expected nil LastSync for new agent")
	}
	if resp.Slug != "agent-new" {
		t.Errorf("agent ID = %q, want %q", resp.Slug, "agent-new")
	}
}

func TestWorkspaceSyncFrom_EmptyManifest(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(SyncFromResponse{
			Manifest: &transfer.Manifest{
				Version:     "1.0",
				ContentHash: "",
				Files:       []transfer.FileInfo{}, // Empty workspace
			},
			DownloadURLs: []transfer.DownloadURLInfo{},
			Expires:      time.Now().Add(15 * time.Minute),
		})
	}))
	defer server.Close()

	client, _ := New(server.URL)
	resp, err := client.Workspace().SyncFrom(context.Background(), "empty-agent", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resp.Manifest == nil {
		t.Fatal("expected non-nil manifest")
	}
	if len(resp.Manifest.Files) != 0 {
		t.Errorf("expected empty files list, got %d", len(resp.Manifest.Files))
	}
	if len(resp.DownloadURLs) != 0 {
		t.Errorf("expected empty download URLs, got %d", len(resp.DownloadURLs))
	}
}
