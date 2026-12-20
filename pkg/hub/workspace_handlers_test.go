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
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/transfer"
)

// testWorkspaceDevToken is the development token used for workspace testing.
const testWorkspaceDevToken = "scion_dev_workspace_test_token_1234567890"

// testWorkspaceServer creates a test server for workspace handler tests.
func testWorkspaceServer(t *testing.T) (*Server, store.Store) {
	t.Helper()
	s, err := newTestStore(t, ":memory:")
	if err != nil {
		t.Fatalf("failed to create test store: %v", err)
	}

	cfg := DefaultServerConfig()
	cfg.DevAuthToken = testWorkspaceDevToken
	srv, err := newTestHubServer(t, cfg, s)
	if err != nil {
		t.Fatalf("New() failed: %v", err)
	}
	return srv, s
}

func TestWorkspaceRoutesParsing(t *testing.T) {
	tests := []struct {
		name           string
		url            string
		expectedID     string
		expectedAction string
	}{
		{
			name:           "workspace status",
			url:            fmt.Sprintf("/api/v1/agents/%s/workspace", "agent-123"),
			expectedID:     "agent-123",
			expectedAction: "workspace",
		},
		{
			name:           "workspace sync-from",
			url:            fmt.Sprintf("/api/v1/agents/%s/workspace/sync-from", "agent-123"),
			expectedID:     "agent-123",
			expectedAction: "workspace/sync-from",
		},
		{
			name:           "workspace sync-to",
			url:            fmt.Sprintf("/api/v1/agents/%s/workspace/sync-to", "agent-123"),
			expectedID:     "agent-123",
			expectedAction: "workspace/sync-to",
		},
		{
			name:           "workspace sync-to finalize",
			url:            fmt.Sprintf("/api/v1/agents/%s/workspace/sync-to/finalize", "agent-123"),
			expectedID:     "agent-123",
			expectedAction: "workspace/sync-to/finalize",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest("GET", tt.url, nil)
			id, action := extractAction(req, "/api/v1/agents")

			if id != tt.expectedID {
				t.Errorf("extractAction() id = %q, want %q", id, tt.expectedID)
			}
			if action != tt.expectedAction {
				t.Errorf("extractAction() action = %q, want %q", action, tt.expectedAction)
			}
		})
	}
}

func TestWorkspaceStatusHandler(t *testing.T) {
	srv, s := testWorkspaceServer(t)
	ctx := context.Background()

	now := time.Now()

	// Create the project first (foreign key dependency)
	createTestProject(t, s, tid("project_test_1"))

	// Create a test agent
	agent := &store.Agent{
		ID:           tid("agent_workspace_test_1"),
		Slug:         "workspace-test-agent",
		Name:         "test-agent",
		ProjectID:    tid("project_test_1"),
		Phase:        string(state.PhaseRunning),
		StateVersion: 1,
		Created:      now,
		Updated:      now,
	}
	if err := s.CreateAgent(ctx, agent); err != nil {
		t.Fatalf("failed to create agent: %v", err)
	}

	// Test workspace status endpoint
	req := httptest.NewRequest("GET", fmt.Sprintf("/api/v1/agents/%s/workspace", tid("agent_workspace_test_1")), nil)
	req.Header.Set("Authorization", "Bearer "+testWorkspaceDevToken)
	rec := httptest.NewRecorder()

	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Errorf("workspace status returned status %d, want %d; body: %s", rec.Code, http.StatusOK, rec.Body.String())
	}

	var resp WorkspaceStatusResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}

	if resp.Slug != tid("agent_workspace_test_1") {
		t.Errorf("response AgentID = %q, want %q", resp.Slug, tid("agent_workspace_test_1"))
	}
	if resp.ProjectID != tid("project_test_1") {
		t.Errorf("response ProjectID = %q, want %q", resp.ProjectID, tid("project_test_1"))
	}
}

func TestWorkspaceStatusHandler_AgentNotFound(t *testing.T) {
	srv, _ := testWorkspaceServer(t)

	req := httptest.NewRequest("GET", "/api/v1/agents/nonexistent/workspace", nil)
	req.Header.Set("Authorization", "Bearer "+testWorkspaceDevToken)
	rec := httptest.NewRecorder()

	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Errorf("workspace status for nonexistent agent returned status %d, want %d", rec.Code, http.StatusNotFound)
	}
}

func TestWorkspaceSyncFromHandler_AgentNotRunning(t *testing.T) {
	srv, s := testWorkspaceServer(t)
	ctx := context.Background()
	now := time.Now()

	// Create the project first
	createTestProject(t, s, tid("project_test"))

	// Create a stopped agent
	agent := &store.Agent{
		ID:           tid("agent_stopped_1"),
		Slug:         "stopped-agent",
		Name:         "stopped-agent",
		ProjectID:    tid("project_test"),
		Phase:        string(state.PhaseStopped),
		StateVersion: 1,
		Created:      now,
		Updated:      now,
	}
	if err := s.CreateAgent(ctx, agent); err != nil {
		t.Fatalf("failed to create agent: %v", err)
	}

	req := httptest.NewRequest("POST", fmt.Sprintf("/api/v1/agents/%s/workspace/sync-from", tid("agent_stopped_1")), nil)
	req.Header.Set("Authorization", "Bearer "+testWorkspaceDevToken)
	rec := httptest.NewRecorder()

	srv.Handler().ServeHTTP(rec, req)

	// Should return 409 Conflict because agent is not running
	if rec.Code != http.StatusConflict {
		t.Errorf("sync-from for stopped agent returned status %d, want %d; body: %s", rec.Code, http.StatusConflict, rec.Body.String())
	}
}

func TestWorkspaceSyncToHandler_EmptyFiles(t *testing.T) {
	srv, s := testWorkspaceServer(t)
	ctx := context.Background()
	now := time.Now()

	// Create the project first
	createTestProject(t, s, tid("project_syncto"))

	agent := &store.Agent{
		ID:           tid("agent_syncto_test"),
		Slug:         "sync-to-test-agent",
		Name:         "test-agent",
		ProjectID:    tid("project_syncto"),
		Phase:        string(state.PhaseRunning),
		StateVersion: 1,
		Created:      now,
		Updated:      now,
	}
	if err := s.CreateAgent(ctx, agent); err != nil {
		t.Fatalf("failed to create agent: %v", err)
	}

	// Send request with empty files list
	body := `{"files": []}`
	req := httptest.NewRequest("POST", fmt.Sprintf("/api/v1/agents/%s/workspace/sync-to", tid("agent_syncto_test")), strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+testWorkspaceDevToken)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	srv.Handler().ServeHTTP(rec, req)

	// Should return 400 Bad Request because files list is required
	if rec.Code != http.StatusBadRequest {
		t.Errorf("sync-to with empty files returned status %d, want %d", rec.Code, http.StatusBadRequest)
	}
}

func TestWorkspaceSyncToFinalizeHandler_MissingManifest(t *testing.T) {
	srv, s := testWorkspaceServer(t)
	ctx := context.Background()
	now := time.Now()

	// Create the project first
	createTestProject(t, s, tid("project_finalize"))

	agent := &store.Agent{
		ID:           tid("agent_finalize_test"),
		Slug:         "finalize-test-agent",
		Name:         "test-agent",
		ProjectID:    tid("project_finalize"),
		Phase:        string(state.PhaseRunning),
		StateVersion: 1,
		Created:      now,
		Updated:      now,
	}
	if err := s.CreateAgent(ctx, agent); err != nil {
		t.Fatalf("failed to create agent: %v", err)
	}

	// Send request without manifest
	body := `{}`
	req := httptest.NewRequest("POST", fmt.Sprintf("/api/v1/agents/%s/workspace/sync-to/finalize", tid("agent_finalize_test")), strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+testWorkspaceDevToken)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	srv.Handler().ServeHTTP(rec, req)

	// Should return 400 Bad Request because manifest is required
	if rec.Code != http.StatusBadRequest {
		t.Errorf("finalize without manifest returned status %d, want %d", rec.Code, http.StatusBadRequest)
	}
}

func TestWorkspaceRoutesRequireAuth(t *testing.T) {
	srv, s := testWorkspaceServer(t)
	ctx := context.Background()
	now := time.Now()

	// Create the project first
	createTestProject(t, s, tid("project_auth"))

	agent := &store.Agent{
		ID:           tid("agent_auth_test"),
		Slug:         "auth-test-agent",
		Name:         "test-agent",
		ProjectID:    tid("project_auth"),
		Phase:        string(state.PhaseRunning),
		StateVersion: 1,
		Created:      now,
		Updated:      now,
	}
	if err := s.CreateAgent(ctx, agent); err != nil {
		t.Fatalf("failed to create agent: %v", err)
	}

	tests := []struct {
		name   string
		method string
		url    string
	}{
		{"workspace status", "GET", fmt.Sprintf("/api/v1/agents/%s/workspace", tid("agent_auth_test"))},
		{"sync-from", "POST", fmt.Sprintf("/api/v1/agents/%s/workspace/sync-from", tid("agent_auth_test"))},
		{"sync-to", "POST", fmt.Sprintf("/api/v1/agents/%s/workspace/sync-to", tid("agent_auth_test"))},
		{"sync-to finalize", "POST", fmt.Sprintf("/api/v1/agents/%s/workspace/sync-to/finalize", tid("agent_auth_test"))},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(tt.method, tt.url, nil)
			// No authorization header
			rec := httptest.NewRecorder()

			srv.Handler().ServeHTTP(rec, req)

			// Should return 401 Unauthorized (no auth token provided)
			if rec.Code != http.StatusUnauthorized {
				t.Errorf("%s without auth returned status %d, want %d", tt.name, rec.Code, http.StatusUnauthorized)
			}
		})
	}
}

func TestSyncFromResponse_JSONSerialization(t *testing.T) {
	resp := SyncFromResponse{
		Manifest: &transfer.Manifest{
			Version:     "1.0",
			ContentHash: "sha256:abc123",
			Files: []transfer.FileInfo{
				{Path: "src/main.go", Size: 1024, Hash: "sha256:def456"},
			},
		},
		DownloadURLs: []transfer.DownloadURLInfo{
			{Path: "src/main.go", URL: "https://storage.example.com/file", Size: 1024, Hash: "sha256:def456"},
		},
		Expires: time.Date(2026, 2, 3, 10, 45, 0, 0, time.UTC),
	}

	data, err := json.Marshal(resp)
	if err != nil {
		t.Fatalf("failed to marshal SyncFromResponse: %v", err)
	}

	var parsed SyncFromResponse
	if err := json.Unmarshal(data, &parsed); err != nil {
		t.Fatalf("failed to unmarshal SyncFromResponse: %v", err)
	}

	if parsed.Manifest.Version != "1.0" {
		t.Errorf("manifest version = %q, want %q", parsed.Manifest.Version, "1.0")
	}
	if len(parsed.DownloadURLs) != 1 {
		t.Errorf("download URLs count = %d, want 1", len(parsed.DownloadURLs))
	}
}

func TestSyncToResponse_JSONSerialization(t *testing.T) {
	resp := SyncToResponse{
		UploadURLs: []transfer.UploadURLInfo{
			{
				Path:   "src/main.go",
				URL:    "https://storage.example.com/upload",
				Method: "PUT",
				Headers: map[string]string{
					"Content-Type": "application/octet-stream",
				},
			},
		},
		ExistingFiles: []string{"README.md"},
		Expires:       time.Date(2026, 2, 3, 10, 45, 0, 0, time.UTC),
	}

	data, err := json.Marshal(resp)
	if err != nil {
		t.Fatalf("failed to marshal SyncToResponse: %v", err)
	}

	var parsed SyncToResponse
	if err := json.Unmarshal(data, &parsed); err != nil {
		t.Fatalf("failed to unmarshal SyncToResponse: %v", err)
	}

	if len(parsed.UploadURLs) != 1 {
		t.Errorf("upload URLs count = %d, want 1", len(parsed.UploadURLs))
	}
	if len(parsed.ExistingFiles) != 1 || parsed.ExistingFiles[0] != "README.md" {
		t.Errorf("existing files = %v, want [README.md]", parsed.ExistingFiles)
	}
}

func TestWorkspaceSyncFromHandler_StorageNotConfigured(t *testing.T) {
	srv, s := testWorkspaceServer(t)
	ctx := context.Background()
	now := time.Now()

	// Use unique IDs for this test
	projectID := tid("project_nostor_syncfrom")
	agentID := tid("agent_nostor_syncfrom")

	// Create the project first
	createTestProject(t, s, projectID)

	// Create a running agent (no RuntimeBrokerID to avoid FK constraint)
	agent := &store.Agent{
		ID:           agentID,
		Slug:         "no-storage-agent",
		Name:         "test-agent",
		ProjectID:    projectID,
		Phase:        string(state.PhaseRunning),
		StateVersion: 1,
		Created:      now,
		Updated:      now,
	}
	if err := s.CreateAgent(ctx, agent); err != nil {
		t.Fatalf("failed to create agent: %v", err)
	}

	// Server has no storage configured - test should return runtime error (502 Bad Gateway)
	req := httptest.NewRequest("POST", "/api/v1/agents/"+agentID+"/workspace/sync-from", nil)
	req.Header.Set("Authorization", "Bearer "+testWorkspaceDevToken)
	rec := httptest.NewRecorder()

	srv.Handler().ServeHTTP(rec, req)

	// Should return 502 Bad Gateway because storage is not configured (RuntimeError)
	if rec.Code != http.StatusBadGateway {
		t.Errorf("sync-from without storage returned status %d, want %d; body: %s", rec.Code, http.StatusBadGateway, rec.Body.String())
	}

	// Verify error message mentions storage
	body := rec.Body.String()
	if !strings.Contains(body, "Storage not configured") {
		t.Errorf("error message should mention storage not configured, got: %s", body)
	}
}

func TestWorkspaceSyncToHandler_StorageNotConfigured(t *testing.T) {
	srv, s := testWorkspaceServer(t)
	ctx := context.Background()
	now := time.Now()

	// Create the project first
	createTestProject(t, s, tid("project_syncto_no_storage"))

	agent := &store.Agent{
		ID:           tid("agent_syncto_no_storage"),
		Slug:         "sync-to-no-storage-agent",
		Name:         "test-agent",
		ProjectID:    tid("project_syncto_no_storage"),
		Phase:        string(state.PhaseRunning),
		StateVersion: 1,
		Created:      now,
		Updated:      now,
	}
	if err := s.CreateAgent(ctx, agent); err != nil {
		t.Fatalf("failed to create agent: %v", err)
	}

	// Send request with files but no storage configured
	body := `{"files": [{"path": "test.txt", "size": 100, "hash": "sha256:abc123"}]}`
	req := httptest.NewRequest("POST", fmt.Sprintf("/api/v1/agents/%s/workspace/sync-to", tid("agent_syncto_no_storage")), strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+testWorkspaceDevToken)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	srv.Handler().ServeHTTP(rec, req)

	// Should return 502 Bad Gateway because storage is not configured (RuntimeError)
	if rec.Code != http.StatusBadGateway {
		t.Errorf("sync-to without storage returned status %d, want %d; body: %s", rec.Code, http.StatusBadGateway, rec.Body.String())
	}
}

func TestWorkspaceSyncToFinalizeHandler_StorageNotConfigured(t *testing.T) {
	srv, s := testWorkspaceServer(t)
	ctx := context.Background()
	now := time.Now()

	// Create the project first
	createTestProject(t, s, tid("project_finalize_no_storage"))

	agent := &store.Agent{
		ID:           tid("agent_finalize_no_storage"),
		Slug:         "finalize-no-storage-agent",
		Name:         "test-agent",
		ProjectID:    tid("project_finalize_no_storage"),
		Phase:        string(state.PhaseRunning),
		StateVersion: 1,
		Created:      now,
		Updated:      now,
	}
	if err := s.CreateAgent(ctx, agent); err != nil {
		t.Fatalf("failed to create agent: %v", err)
	}

	// Send request with manifest but no storage configured
	body := `{"manifest": {"version": "1.0", "files": [{"path": "test.txt", "size": 100, "hash": "sha256:abc123"}]}}`
	req := httptest.NewRequest("POST", fmt.Sprintf("/api/v1/agents/%s/workspace/sync-to/finalize", tid("agent_finalize_no_storage")), strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+testWorkspaceDevToken)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	srv.Handler().ServeHTTP(rec, req)

	// Should return 502 Bad Gateway because storage is not configured (RuntimeError)
	if rec.Code != http.StatusBadGateway {
		t.Errorf("finalize without storage returned status %d, want %d; body: %s", rec.Code, http.StatusBadGateway, rec.Body.String())
	}
}

func TestWorkspaceSyncToFinalizeHandler_AgentNotRunning(t *testing.T) {
	srv, s := testWorkspaceServer(t)
	ctx := context.Background()
	now := time.Now()

	// Create the project first
	createTestProject(t, s, tid("project_finalize_stopped"))

	// Create a stopped agent
	agent := &store.Agent{
		ID:           tid("agent_finalize_stopped"),
		Slug:         "finalize-stopped-agent",
		Name:         "stopped-agent",
		ProjectID:    tid("project_finalize_stopped"),
		Phase:        string(state.PhaseStopped),
		StateVersion: 1,
		Created:      now,
		Updated:      now,
	}
	if err := s.CreateAgent(ctx, agent); err != nil {
		t.Fatalf("failed to create agent: %v", err)
	}

	body := `{"manifest": {"version": "1.0", "files": [{"path": "test.txt", "size": 100, "hash": "sha256:abc123"}]}}`
	req := httptest.NewRequest("POST", fmt.Sprintf("/api/v1/agents/%s/workspace/sync-to/finalize", tid("agent_finalize_stopped")), strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+testWorkspaceDevToken)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	srv.Handler().ServeHTTP(rec, req)

	// Should return 409 Conflict because agent is not running
	if rec.Code != http.StatusConflict {
		t.Errorf("finalize for stopped agent returned status %d, want %d; body: %s", rec.Code, http.StatusConflict, rec.Body.String())
	}
}

func TestWorkspaceMethodNotAllowed(t *testing.T) {
	srv, s := testWorkspaceServer(t)
	ctx := context.Background()
	now := time.Now()

	// Create the project first
	createTestProject(t, s, tid("project_method"))

	agent := &store.Agent{
		ID:           tid("agent_method_test"),
		Slug:         "method-test-agent",
		Name:         "test-agent",
		ProjectID:    tid("project_method"),
		Phase:        string(state.PhaseRunning),
		StateVersion: 1,
		Created:      now,
		Updated:      now,
	}
	if err := s.CreateAgent(ctx, agent); err != nil {
		t.Fatalf("failed to create agent: %v", err)
	}

	tests := []struct {
		name           string
		method         string
		url            string
		expectedStatus int
	}{
		// workspace status - GET only
		{"workspace status with POST", "POST", fmt.Sprintf("/api/v1/agents/%s/workspace", tid("agent_method_test")), http.StatusMethodNotAllowed},
		{"workspace status with PUT", "PUT", fmt.Sprintf("/api/v1/agents/%s/workspace", tid("agent_method_test")), http.StatusMethodNotAllowed},
		{"workspace status with DELETE", "DELETE", fmt.Sprintf("/api/v1/agents/%s/workspace", tid("agent_method_test")), http.StatusMethodNotAllowed},

		// sync-from - POST only
		{"sync-from with GET", "GET", fmt.Sprintf("/api/v1/agents/%s/workspace/sync-from", tid("agent_method_test")), http.StatusMethodNotAllowed},
		{"sync-from with PUT", "PUT", fmt.Sprintf("/api/v1/agents/%s/workspace/sync-from", tid("agent_method_test")), http.StatusMethodNotAllowed},
		{"sync-from with DELETE", "DELETE", fmt.Sprintf("/api/v1/agents/%s/workspace/sync-from", tid("agent_method_test")), http.StatusMethodNotAllowed},

		// sync-to - POST only
		{"sync-to with GET", "GET", fmt.Sprintf("/api/v1/agents/%s/workspace/sync-to", tid("agent_method_test")), http.StatusMethodNotAllowed},
		{"sync-to with PUT", "PUT", fmt.Sprintf("/api/v1/agents/%s/workspace/sync-to", tid("agent_method_test")), http.StatusMethodNotAllowed},
		{"sync-to with DELETE", "DELETE", fmt.Sprintf("/api/v1/agents/%s/workspace/sync-to", tid("agent_method_test")), http.StatusMethodNotAllowed},

		// sync-to/finalize - POST only
		{"finalize with GET", "GET", fmt.Sprintf("/api/v1/agents/%s/workspace/sync-to/finalize", tid("agent_method_test")), http.StatusMethodNotAllowed},
		{"finalize with PUT", "PUT", fmt.Sprintf("/api/v1/agents/%s/workspace/sync-to/finalize", tid("agent_method_test")), http.StatusMethodNotAllowed},
		{"finalize with DELETE", "DELETE", fmt.Sprintf("/api/v1/agents/%s/workspace/sync-to/finalize", tid("agent_method_test")), http.StatusMethodNotAllowed},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(tt.method, tt.url, nil)
			req.Header.Set("Authorization", "Bearer "+testWorkspaceDevToken)
			rec := httptest.NewRecorder()

			srv.Handler().ServeHTTP(rec, req)

			if rec.Code != tt.expectedStatus {
				t.Errorf("%s returned status %d, want %d", tt.name, rec.Code, tt.expectedStatus)
			}
		})
	}
}

func TestWorkspaceSyncToHandler_InvalidJSON(t *testing.T) {
	srv, s := testWorkspaceServer(t)
	ctx := context.Background()
	now := time.Now()

	// Create the project first
	createTestProject(t, s, tid("project_invalid_json"))

	agent := &store.Agent{
		ID:           tid("agent_invalid_json"),
		Slug:         "invalid-json-agent",
		Name:         "test-agent",
		ProjectID:    tid("project_invalid_json"),
		Phase:        string(state.PhaseRunning),
		StateVersion: 1,
		Created:      now,
		Updated:      now,
	}
	if err := s.CreateAgent(ctx, agent); err != nil {
		t.Fatalf("failed to create agent: %v", err)
	}

	// Send invalid JSON
	body := `{invalid json`
	req := httptest.NewRequest("POST", fmt.Sprintf("/api/v1/agents/%s/workspace/sync-to", tid("agent_invalid_json")), strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+testWorkspaceDevToken)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	srv.Handler().ServeHTTP(rec, req)

	// Should return 400 Bad Request
	if rec.Code != http.StatusBadRequest {
		t.Errorf("sync-to with invalid JSON returned status %d, want %d", rec.Code, http.StatusBadRequest)
	}
}

func TestWorkspaceSyncToFinalizeHandler_InvalidJSON(t *testing.T) {
	srv, s := testWorkspaceServer(t)
	ctx := context.Background()
	now := time.Now()

	// Create the project first
	createTestProject(t, s, tid("project_finalize_invalid"))

	agent := &store.Agent{
		ID:           tid("agent_finalize_invalid"),
		Slug:         "finalize-invalid-agent",
		Name:         "test-agent",
		ProjectID:    tid("project_finalize_invalid"),
		Phase:        string(state.PhaseRunning),
		StateVersion: 1,
		Created:      now,
		Updated:      now,
	}
	if err := s.CreateAgent(ctx, agent); err != nil {
		t.Fatalf("failed to create agent: %v", err)
	}

	// Send invalid JSON
	body := `{not valid`
	req := httptest.NewRequest("POST", fmt.Sprintf("/api/v1/agents/%s/workspace/sync-to/finalize", tid("agent_finalize_invalid")), strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+testWorkspaceDevToken)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	srv.Handler().ServeHTTP(rec, req)

	// Should return 400 Bad Request
	if rec.Code != http.StatusBadRequest {
		t.Errorf("finalize with invalid JSON returned status %d, want %d", rec.Code, http.StatusBadRequest)
	}
}

func TestSyncToFinalizeResponse_JSONSerialization(t *testing.T) {
	resp := SyncToFinalizeResponse{
		Applied:          true,
		ContentHash:      "sha256:abc123",
		FilesApplied:     5,
		BytesTransferred: 10240,
	}

	data, err := json.Marshal(resp)
	if err != nil {
		t.Fatalf("failed to marshal SyncToFinalizeResponse: %v", err)
	}

	var parsed SyncToFinalizeResponse
	if err := json.Unmarshal(data, &parsed); err != nil {
		t.Fatalf("failed to unmarshal SyncToFinalizeResponse: %v", err)
	}

	if !parsed.Applied {
		t.Error("expected applied=true")
	}
	if parsed.ContentHash != "sha256:abc123" {
		t.Errorf("content hash = %q, want %q", parsed.ContentHash, "sha256:abc123")
	}
	if parsed.FilesApplied != 5 {
		t.Errorf("files applied = %d, want 5", parsed.FilesApplied)
	}
	if parsed.BytesTransferred != 10240 {
		t.Errorf("bytes transferred = %d, want 10240", parsed.BytesTransferred)
	}
}

func TestWorkspaceStatusResponse_JSONSerialization(t *testing.T) {
	now := time.Now()
	resp := WorkspaceStatusResponse{
		Slug:       "agent-123",
		ProjectID:  "project-456",
		StorageURI: "gs://bucket/workspaces/project-456/agent-123/",
		LastSync: &WorkspaceSyncInfo{
			Direction:   "from",
			Timestamp:   now,
			ContentHash: "sha256:xyz789",
			FileCount:   10,
			TotalSize:   102400,
		},
	}

	data, err := json.Marshal(resp)
	if err != nil {
		t.Fatalf("failed to marshal WorkspaceStatusResponse: %v", err)
	}

	var parsed WorkspaceStatusResponse
	if err := json.Unmarshal(data, &parsed); err != nil {
		t.Fatalf("failed to unmarshal WorkspaceStatusResponse: %v", err)
	}

	if parsed.Slug != "agent-123" {
		t.Errorf("agent ID = %q, want %q", parsed.Slug, "agent-123")
	}
	if parsed.ProjectID != "project-456" {
		t.Errorf("project ID = %q, want %q", parsed.ProjectID, "project-456")
	}
	if parsed.StorageURI != "gs://bucket/workspaces/project-456/agent-123/" {
		t.Errorf("storage URI = %q, want %q", parsed.StorageURI, "gs://bucket/workspaces/project-456/agent-123/")
	}
	if parsed.LastSync == nil {
		t.Fatal("expected non-nil LastSync")
	}
	if parsed.LastSync.Direction != "from" {
		t.Errorf("direction = %q, want %q", parsed.LastSync.Direction, "from")
	}
	if parsed.LastSync.FileCount != 10 {
		t.Errorf("file count = %d, want 10", parsed.LastSync.FileCount)
	}
}

func TestWorkspaceUnknownAction(t *testing.T) {
	srv, s := testWorkspaceServer(t)
	ctx := context.Background()
	now := time.Now()

	// Create the project first
	createTestProject(t, s, tid("project_unknown"))

	agent := &store.Agent{
		ID:           tid("agent_unknown_action"),
		Slug:         "unknown-action-agent",
		Name:         "test-agent",
		ProjectID:    tid("project_unknown"),
		Phase:        string(state.PhaseRunning),
		StateVersion: 1,
		Created:      now,
		Updated:      now,
	}
	if err := s.CreateAgent(ctx, agent); err != nil {
		t.Fatalf("failed to create agent: %v", err)
	}

	// Request with unknown workspace action
	req := httptest.NewRequest("POST", fmt.Sprintf("/api/v1/agents/%s/workspace/unknown-action", tid("agent_unknown_action")), nil)
	req.Header.Set("Authorization", "Bearer "+testWorkspaceDevToken)
	rec := httptest.NewRecorder()

	srv.Handler().ServeHTTP(rec, req)

	// Should return 404 Not Found
	if rec.Code != http.StatusNotFound {
		t.Errorf("unknown workspace action returned status %d, want %d", rec.Code, http.StatusNotFound)
	}
}

func TestBrokerError_Error(t *testing.T) {
	tests := []struct {
		name     string
		err      *brokerError
		expected string
	}{
		{
			name:     "with brokerID",
			err:      &brokerError{brokerID: "host-123", msg: "connection failed"},
			expected: "broker host-123: connection failed",
		},
		{
			name:     "without brokerID",
			err:      &brokerError{msg: "internal error"},
			expected: "internal error",
		},
		{
			name:     "empty error",
			err:      &brokerError{},
			expected: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := tt.err.Error()
			if result != tt.expected {
				t.Errorf("brokerError.Error() = %q, want %q", result, tt.expected)
			}
		})
	}
}

func TestErrBrokerNotConnected(t *testing.T) {
	err := errBrokerNotConnected("host-abc")
	if err == nil {
		t.Fatal("expected non-nil error")
	}

	expected := "broker host-abc: broker not connected via control channel"
	if err.Error() != expected {
		t.Errorf("error message = %q, want %q", err.Error(), expected)
	}
}

func TestWorkspaceSync_RejectsInvalidFilePaths(t *testing.T) {
	srv, s := testWorkspaceServer(t)
	ctx := context.Background()

	stor := newMockStorage("test-bucket")
	stor.provider = storage.ProviderGCS
	srv.SetStorage(stor)

	project := &store.Project{
		ID:      tid("proj_path_val"),
		Name:    "Path Val Project",
		Slug:    "path-val-project",
		Created: time.Now(),
		Updated: time.Now(),
	}
	if err := s.CreateProject(ctx, project); err != nil {
		t.Fatalf("failed to create project: %v", err)
	}
	agent := &store.Agent{
		ID:        tid("agent_path_val"),
		Slug:      "agent-path-val",
		Name:      "Agent Path Val",
		ProjectID: project.ID,
		Phase:     string(state.PhaseRunning),
		Created:   time.Now(),
		Updated:   time.Now(),
	}
	if err := s.CreateAgent(ctx, agent); err != nil {
		t.Fatalf("failed to create agent: %v", err)
	}

	badPaths := []string{
		"../etc/passwd",
		"a/../../b",
		"/etc/passwd",
		"a\x00b.txt",
		`a\b.txt`,
		".scion",
		".scion/config.yaml",
		".SCION/id",
	}

	for _, bad := range badPaths {
		t.Run("sync-to/"+bad, func(t *testing.T) {
			raw, _ := json.Marshal(SyncToRequest{
				Files: []transfer.FileInfo{{Path: bad, Size: 1, Hash: "sha256:abc"}},
			})
			req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+agent.ID+"/workspace/sync-to", strings.NewReader(string(raw)))
			req.Header.Set("Authorization", "Bearer "+testWorkspaceDevToken)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)
			if rec.Code != http.StatusBadRequest {
				t.Errorf("sync-to path %q: got status %d, want 400 (body=%s)", bad, rec.Code, rec.Body.String())
			}
		})

		t.Run("sync-to-finalize/"+bad, func(t *testing.T) {
			raw, _ := json.Marshal(SyncToFinalizeRequest{
				Manifest: &transfer.Manifest{
					Version: "1.0",
					Files:   []transfer.FileInfo{{Path: bad, Size: 1, Hash: "sha256:abc"}},
				},
			})
			req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+agent.ID+"/workspace/sync-to/finalize", strings.NewReader(string(raw)))
			req.Header.Set("Authorization", "Bearer "+testWorkspaceDevToken)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)
			if rec.Code != http.StatusBadRequest {
				t.Errorf("sync-to/finalize path %q: got status %d, want 400 (body=%s)", bad, rec.Code, rec.Body.String())
			}
		})
	}
}

func TestWorkspaceSync_LocalStorageFailsClosed409(t *testing.T) {
	srv, s := testWorkspaceServer(t)
	ctx := context.Background()

	// Local storage (SupportsRemoteSignedURLs == false)
	srv.SetStorage(newMockStorage("local-bucket"))

	project := &store.Project{
		ID:      tid("proj_local_409"),
		Name:    "Local 409 Project",
		Slug:    "local-409-project",
		Created: time.Now(),
		Updated: time.Now(),
	}
	if err := s.CreateProject(ctx, project); err != nil {
		t.Fatalf("failed to create project: %v", err)
	}
	agent := &store.Agent{
		ID:        tid("agent_local_409"),
		Slug:      "agent-local-409",
		Name:      "Agent Local 409",
		ProjectID: project.ID,
		Phase:     string(state.PhaseRunning),
		Created:   time.Now(),
		Updated:   time.Now(),
	}
	if err := s.CreateAgent(ctx, agent); err != nil {
		t.Fatalf("failed to create agent: %v", err)
	}

	assertConflict409 := func(t *testing.T, rec *httptest.ResponseRecorder) {
		t.Helper()
		if rec.Code != http.StatusConflict {
			t.Fatalf("got status %d, want 409 (body=%s)", rec.Code, rec.Body.String())
		}
		var errResp ErrorResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &errResp); err != nil {
			t.Fatalf("decode error response: %v", err)
		}
		if errResp.Error.Code != ErrCodeWorkspaceDownloadUnsupported {
			t.Errorf("got error code %q, want %q", errResp.Error.Code, ErrCodeWorkspaceDownloadUnsupported)
		}
	}

	t.Run("sync-from", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+agent.ID+"/workspace/sync-from", nil)
		req.Header.Set("Authorization", "Bearer "+testWorkspaceDevToken)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		assertConflict409(t, rec)
	})

	t.Run("sync-to", func(t *testing.T) {
		raw, _ := json.Marshal(SyncToRequest{
			Files: []transfer.FileInfo{{Path: "main.go", Size: 10, Hash: "sha256:abc"}},
		})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+agent.ID+"/workspace/sync-to", strings.NewReader(string(raw)))
		req.Header.Set("Authorization", "Bearer "+testWorkspaceDevToken)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		assertConflict409(t, rec)
	})

	t.Run("sync-to/finalize", func(t *testing.T) {
		raw, _ := json.Marshal(SyncToFinalizeRequest{
			Manifest: &transfer.Manifest{
				Version: "1.0",
				Files:   []transfer.FileInfo{{Path: "main.go", Size: 10, Hash: "sha256:abc"}},
			},
		})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+agent.ID+"/workspace/sync-to/finalize", strings.NewReader(string(raw)))
		req.Header.Set("Authorization", "Bearer "+testWorkspaceDevToken)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		assertConflict409(t, rec)
	})
}
