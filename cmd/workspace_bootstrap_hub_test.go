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

package cmd

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/projectkeys"
	"github.com/GoogleCloudPlatform/scion/pkg/transfer"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// bootstrapHubStub is an httptest hub for a start with a non-git workspace
// bootstrap: create returns WorkspaceUploadRequired: true (unless skipUpload is
// set), sync-to returns upload URLs on the stub, uploads are stored, and
// finalize is served only on the by-ID route for the created agent's ID.
type bootstrapHubStub struct {
	server    *httptest.Server
	projectID string
	agentName string
	agentID   string

	existingPhase  string // "" → the existing-agent GET returns 404
	existingStatus int    // non-zero → the existing-agent GET fails with this status
	existingDrop   bool   // the existing-agent GET fails at transport level (connection closed)
	existingID     string // ID of the existing agent ("" → agentID)
	createNoID     bool   // the create answer carries no agent ID
	skipUpload     bool   // create answers WorkspaceUploadRequired: false (broker has direct access)
	syncToStatus   int    // non-zero → sync-to fails with this status
	uploadStatus   int    // non-zero → uploads fail with this status
	finalizeStatus int    // non-zero → finalize fails with this status
	deleteStatus   int    // non-zero → DELETE fails with this status

	mu                    sync.Mutex
	createdWithCapable    bool              // WorkspaceBootstrapCapable sent on create
	createdWorkspaceFiles []string          // workspace file paths sent on create (should stay empty)
	syncToFor             []string          // workspace file paths sent to sync-to
	uploaded              map[string]string // path → uploaded content
	finalized             []string          // agent identifiers finalize was called with
	deleted               []string          // paths of DELETE requests
	unexpected            []string          // requests the stub did not serve
	// pendingLookups counts the start hint's pending secret lookups; the
	// stub answers that the user has none.
	pendingLookups int
}

func newBootstrapHubStub(t *testing.T, projectID, agentName, agentID string) *bootstrapHubStub {
	t.Helper()
	stub := &bootstrapHubStub{projectID: projectID, agentName: agentName, agentID: agentID, uploaded: map[string]string{}}
	stub.server = httptest.NewServer(http.HandlerFunc(stub.serve))
	t.Cleanup(stub.server.Close)
	return stub
}

func writeStubError(w http.ResponseWriter, status int, code, msg string) {
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"error": map[string]interface{}{"code": code, "message": msg},
	})
}

func (s *bootstrapHubStub) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	projectPath := "/api/v1/projects/" + s.projectID
	agentPrefix := "/api/v1/agents/"
	syncToSuffix := "/workspace/sync-to"
	finalizeSuffix := "/workspace/sync-to/finalize"
	switch {
	case r.Method == http.MethodGet && r.URL.Path == projectPath:
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"id": s.projectID, "name": "p"})
	case r.Method == http.MethodGet && r.URL.Path == projectPath+"/agents/"+s.agentName:
		if s.existingDrop {
			if hj, ok := w.(http.Hijacker); ok {
				if conn, _, err := hj.Hijack(); err == nil {
					_ = conn.Close()
					return
				}
			}
			http.Error(w, "hijack unsupported", http.StatusInternalServerError)
			return
		}
		if s.existingStatus != 0 {
			writeStubError(w, s.existingStatus, "internal_error", "lookup failed")
			return
		}
		if s.existingPhase == "" {
			writeStubError(w, http.StatusNotFound, "not_found", "agent not found")
			return
		}
		existingID := s.existingID
		if existingID == "" {
			existingID = s.agentID
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"id": existingID, "slug": s.agentName, "name": s.agentName,
			"phase": s.existingPhase, "status": s.existingPhase,
		})
	case r.Method == http.MethodPost && r.URL.Path == projectPath+"/agents":
		var req hubclient.CreateAgentRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		s.createdWithCapable = req.WorkspaceBootstrapCapable
		for _, f := range req.WorkspaceFiles {
			s.createdWorkspaceFiles = append(s.createdWorkspaceFiles, f.Path)
		}
		createdID := s.agentID
		if s.createNoID {
			createdID = ""
		}
		phase := "provisioning"
		uploadRequired := req.WorkspaceBootstrapCapable && !s.skipUpload
		if !uploadRequired {
			phase = "running"
		}
		_ = json.NewEncoder(w).Encode(&hubclient.CreateAgentResponse{
			Agent: &hubclient.Agent{
				ID: createdID, Slug: s.agentName, Name: s.agentName,
				Status: phase, Phase: phase, Created: time.Now().UTC(),
			},
			WorkspaceUploadRequired: uploadRequired,
		})
	case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, agentPrefix) && strings.HasSuffix(r.URL.Path, syncToSuffix):
		ref := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, agentPrefix), syncToSuffix)
		if ref != s.agentID {
			writeStubError(w, http.StatusNotFound, "not_found", "agent not found")
			return
		}
		if s.syncToStatus != 0 {
			writeStubError(w, s.syncToStatus, "internal_error", "sync-to failed")
			return
		}
		var req struct {
			Files []transfer.FileInfo `json:"files"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		urls := make([]transfer.UploadURLInfo, 0, len(req.Files))
		for _, f := range req.Files {
			s.syncToFor = append(s.syncToFor, f.Path)
			urls = append(urls, transfer.UploadURLInfo{Path: f.Path, URL: s.server.URL + "/upload/" + f.Path, Method: http.MethodPut})
		}
		_ = json.NewEncoder(w).Encode(&hubclient.SyncToResponse{
			UploadURLs: urls,
			Expires:    time.Now().Add(time.Minute),
		})
	case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/upload/"):
		if s.uploadStatus != 0 {
			w.WriteHeader(s.uploadStatus)
			return
		}
		body, _ := io.ReadAll(r.Body)
		s.uploaded[strings.TrimPrefix(r.URL.Path, "/upload/")] = string(body)
	case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, agentPrefix) && strings.HasSuffix(r.URL.Path, finalizeSuffix):
		ref := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, agentPrefix), finalizeSuffix)
		s.finalized = append(s.finalized, ref)
		if ref != s.agentID {
			writeStubError(w, http.StatusNotFound, "not_found", "agent not found")
			return
		}
		if s.finalizeStatus != 0 {
			writeStubError(w, s.finalizeStatus, "internal_error", "finalize failed")
			return
		}
		_ = json.NewEncoder(w).Encode(&hubclient.SyncToFinalizeResponse{FilesApplied: len(s.uploaded)})
	case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, projectPath+"/agents/"):
		s.deleted = append(s.deleted, r.URL.Path)
		if s.deleteStatus != 0 {
			writeStubError(w, s.deleteStatus, "internal_error", "delete failed")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/pending-secrets":
		s.pendingLookups++
		_, _ = w.Write([]byte(`{"pendingSecrets":[]}`))
	default:
		s.unexpected = append(s.unexpected, r.Method+" "+r.URL.Path)
		writeStubError(w, http.StatusNotFound, "not_found", "not served by stub")
	}
}

// startMarkerLayoutAgent runs startAgentViaHub for a marker-layout project
// against stub without waiting for the launch. It runs from the workspace
// root, or, with fromElsewhere, from another directory with the workspace
// given as the explicit project path. It returns the start's stderr and
// error.
func startMarkerLayoutAgent(t *testing.T, stub *bootstrapHubStub, fromElsewhere bool) (stderr string, err error) {
	t.Helper()
	resetHubStartGlobals(t)
	origNoWait, origProjectPath := startNoWait, projectPath
	t.Cleanup(func() { startNoWait, projectPath = origNoWait, origProjectPath })
	startNoWait, projectPath = true, ""
	t.Setenv("SCION_HUB_ENDPOINT", "")
	t.Setenv("SCION_HUB_URL", "")
	t.Setenv(projectkeys.EnvProjectID, "")

	workspace, resolved := setupDirectoryLayoutProject(t)
	if fromElsewhere {
		t.Chdir(t.TempDir())
		projectPath = workspace
	} else {
		t.Chdir(workspace)
	}
	client, cerr := hubclient.New(stub.server.URL)
	require.NoError(t, cerr)
	hubCtx := &HubContext{Client: client, Endpoint: stub.server.URL, ProjectID: stub.projectID, ProjectPath: resolved}
	stderr = captureStderr(t, func() {
		_ = captureStdout(t, func() { err = startAgentViaHub(nil, hubCtx, stub.agentName, "do work", false, nil) })
	})
	return stderr, err
}

// A marker-layout start uses two-phase bootstrap: sends WorkspaceBootstrapCapable
// (not WorkspaceFiles) on create, walks and calls sync-to when Hub returns
// WorkspaceUploadRequired, uploads the workspace-root files, and finalizes the
// agent create returned, by its ID.
func TestStartAgentViaHub_MarkerLayoutBootstrapFinalizesCreatedAgent(t *testing.T) {
	for _, tc := range []struct {
		name          string
		fromElsewhere bool
	}{{"from the workspace", false}, {"project path given from another directory", true}} {
		t.Run(tc.name, func(t *testing.T) {
			stub := newBootstrapHubStub(t, "proj-ws", "ws-agent", "0a1b2c3d-0000-4000-8000-00000000a001")
			_, err := startMarkerLayoutAgent(t, stub, tc.fromElsewhere)
			require.NoError(t, err)

			assert.True(t, stub.createdWithCapable, "WorkspaceBootstrapCapable sent with create")
			assert.Empty(t, stub.createdWorkspaceFiles, "no WorkspaceFiles sent on create")
			synced := slices.Clone(stub.syncToFor)
			slices.Sort(synced)
			assert.Equal(t, []string{"main.go", "sub/notes.txt"}, synced, "workspace files sent to sync-to")
			assert.Equal(t, map[string]string{"main.go": "main.go", "sub/notes.txt": "sub/notes.txt"}, stub.uploaded, "uploaded workspace files")
			assert.Equal(t, []string{stub.agentID}, stub.finalized, "finalize identifiers")
			assert.Empty(t, stub.deleted, "no agent deleted")
			assert.Empty(t, stub.unexpected, "unexpected requests")
			// The start hint looks up pending secrets once for a user (none
			// inside an agent, where the test may run).
			assert.LessOrEqual(t, stub.pendingLookups, 1, "the start hint looks up pending secrets at most once")
		})
	}
}

func TestStartAgentViaHub_TwoPhaseZeroWalkPaths(t *testing.T) {
	t.Run("hub skips upload when broker has direct access", func(t *testing.T) {
		stub := newBootstrapHubStub(t, "proj-ws", "ws-agent", "0a1b2c3d-0000-4000-8000-00000000a010")
		stub.skipUpload = true
		_, err := startMarkerLayoutAgent(t, stub, false)
		require.NoError(t, err)
		assert.True(t, stub.createdWithCapable, "hint sent on create")
		assert.Empty(t, stub.createdWorkspaceFiles, "no workspace walk on create")
		assert.Empty(t, stub.syncToFor, "no sync-to when Hub does not require upload")
		assert.Empty(t, stub.uploaded, "no files uploaded")
		assert.Empty(t, stub.finalized, "no finalize")
	})

	for _, tc := range []struct {
		name         string
		task         string
		resume       bool
		managedAgent bool
		isGlobal     bool
		isGit        bool
		isHubContext bool
	}{
		{name: "resume", task: "do work", resume: true},
		{name: "managed-agent", task: "do work", managedAgent: true},
		{name: "empty task", task: ""},
		{name: "global project", task: "do work", isGlobal: true},
		{name: "git repository", task: "do work", isGit: true},
		{name: "hub context container", task: "do work", isHubContext: true},
	} {
		t.Run("never sets WorkspaceBootstrapCapable for "+tc.name, func(t *testing.T) {
			resetHubStartGlobals(t)
			origNoWait, origProjectPath, origManaged := startNoWait, projectPath, managedAgentFlag
			t.Cleanup(func() {
				startNoWait, projectPath, managedAgentFlag = origNoWait, origProjectPath, origManaged
			})
			startNoWait, projectPath, managedAgentFlag = true, "", tc.managedAgent
			t.Setenv("SCION_HUB_ENDPOINT", "")
			t.Setenv("SCION_HUB_URL", "")
			t.Setenv(projectkeys.EnvProjectID, "")
			t.Setenv("SCION_AGENT_ID", "")
			if tc.isHubContext {
				t.Setenv("SCION_AGENT_ID", "agent-in-container")
				t.Setenv("SCION_HUB_ENDPOINT", "http://hub.internal")
			}

			workspace, resolved := setupDirectoryLayoutProject(t)
			if tc.isGit {
				out, gitErr := exec.Command("git", "init", workspace).CombinedOutput()
				require.NoError(t, gitErr, "git init: %s", out)
			}
			t.Chdir(workspace)

			stub := newBootstrapHubStub(t, "proj-ws", "ws-agent", "0a1b2c3d-0000-4000-8000-00000000a011")
			client, cerr := hubclient.New(stub.server.URL)
			require.NoError(t, cerr)
			hubCtx := &HubContext{
				Client:      client,
				Endpoint:    stub.server.URL,
				ProjectID:   stub.projectID,
				ProjectPath: resolved,
				IsGlobal:    tc.isGlobal,
			}
			var err error
			_ = captureStderr(t, func() {
				_ = captureStdout(t, func() { err = startAgentViaHub(nil, hubCtx, stub.agentName, tc.task, tc.resume, nil) })
			})
			require.NoError(t, err)
			assert.False(t, stub.createdWithCapable, "WorkspaceBootstrapCapable must be false for %s", tc.name)
			assert.Empty(t, stub.createdWorkspaceFiles, "WorkspaceFiles must be empty")
			assert.Empty(t, stub.syncToFor, "sync-to must not be called")
		})
	}
}

func TestStartAgentViaHub_BootstrapWithoutAgentID(t *testing.T) {
	stub := newBootstrapHubStub(t, "proj-ws", "ws-agent", "0a1b2c3d-0000-4000-8000-00000000a003")
	stub.createNoID = true
	_, err := startMarkerLayoutAgent(t, stub, false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "the hub returned no agent ID for 'ws-agent'")
	assert.Empty(t, stub.uploaded, "nothing uploaded")
	assert.Empty(t, stub.finalized, "no finalize")
}

func TestStartAgentViaHub_FailedBootstrapLeavesNoProvisioningAgent(t *testing.T) {
	const projectID, agentName, agentID = "proj-ws", "ws-agent", "0a1b2c3d-0000-4000-8000-00000000a002"
	deletePath := "/api/v1/projects/" + projectID + "/agents/" + agentID

	t.Run("finalize fails", func(t *testing.T) {
		stub := newBootstrapHubStub(t, projectID, agentName, agentID)
		stub.finalizeStatus = http.StatusInternalServerError
		_, err := startMarkerLayoutAgent(t, stub, false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to finalize workspace bootstrap")
		assert.Equal(t, []string{deletePath}, stub.deleted, "the created agent is removed")
	})

	t.Run("sync-to fails", func(t *testing.T) {
		stub := newBootstrapHubStub(t, projectID, agentName, agentID)
		stub.syncToStatus = http.StatusInternalServerError
		_, err := startMarkerLayoutAgent(t, stub, false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to initiate workspace bootstrap upload")
		assert.Empty(t, stub.uploaded, "no upload after failed sync-to")
		assert.Empty(t, stub.finalized, "no finalize after failed sync-to")
		assert.Equal(t, []string{deletePath}, stub.deleted, "the created agent is removed")
	})

	t.Run("walk hits early client cap and cleans up provisioning agent", func(t *testing.T) {
		origMaxFiles := bootstrapMaxWorkspaceFiles
		t.Cleanup(func() { bootstrapMaxWorkspaceFiles = origMaxFiles })
		bootstrapMaxWorkspaceFiles = 1 // fixture has 2 files: main.go and sub/notes.txt

		stub := newBootstrapHubStub(t, projectID, agentName, agentID)
		_, err := startMarkerLayoutAgent(t, stub, false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to collect workspace files")
		assert.Contains(t, err.Error(), "maximum file count")
		assert.Empty(t, stub.syncToFor, "sync-to not called when walk aborts on cap")
		assert.Empty(t, stub.finalized, "finalize not called when walk aborts on cap")
		assert.Equal(t, []string{deletePath}, stub.deleted, "the created agent is removed")
	})

	t.Run("upload fails", func(t *testing.T) {
		stub := newBootstrapHubStub(t, projectID, agentName, agentID)
		stub.uploadStatus = http.StatusForbidden
		_, err := startMarkerLayoutAgent(t, stub, false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to upload workspace files")
		assert.Empty(t, stub.finalized, "no finalize after a failed upload")
		assert.Equal(t, []string{deletePath}, stub.deleted, "the created agent is removed")
	})

	t.Run("existing agent is kept", func(t *testing.T) {
		stub := newBootstrapHubStub(t, projectID, agentName, agentID)
		stub.existingPhase = "stopped"
		stub.finalizeStatus = http.StatusInternalServerError
		_, err := startMarkerLayoutAgent(t, stub, false)
		require.Error(t, err)
		assert.Empty(t, stub.deleted, "an agent that existed before the start is not deleted")
	})

	t.Run("existing provisioning agent replaced by the create", func(t *testing.T) {
		stub := newBootstrapHubStub(t, projectID, agentName, agentID)
		stub.existingPhase = "provisioning"
		stub.existingID = "0a1b2c3d-0000-4000-8000-0000000000ff"
		stub.finalizeStatus = http.StatusInternalServerError
		_, err := startMarkerLayoutAgent(t, stub, false)
		require.Error(t, err)
		assert.Equal(t, []string{deletePath}, stub.deleted, "the agent the create returned is removed")
	})

	const unknownWarning = "Warning: provisioning agent 'ws-agent' was not removed after the failed workspace bootstrap: could not check whether it existed before this start; if it is not wanted, remove it with 'scion delete ws-agent'"
	for _, tc := range []struct {
		name    string
		mut     func(*bootstrapHubStub)
		wantErr string
	}{
		{"existence check failed", func(s *bootstrapHubStub) {
			s.existingStatus = http.StatusInternalServerError
			s.finalizeStatus = http.StatusInternalServerError
		}, "failed to finalize workspace bootstrap"},
		{"existence check failed at transport level", func(s *bootstrapHubStub) {
			s.existingDrop = true
			s.finalizeStatus = http.StatusInternalServerError
		}, "failed to finalize workspace bootstrap"},
		{"existence check failed and upload fails", func(s *bootstrapHubStub) {
			s.existingStatus = http.StatusInternalServerError
			s.uploadStatus = http.StatusForbidden
		}, "failed to upload workspace files"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := newBootstrapHubStub(t, projectID, agentName, agentID)
			tc.mut(stub)
			stderr, err := startMarkerLayoutAgent(t, stub, false)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
			assert.Empty(t, stub.deleted, "no agent deleted when its existence before the start is unknown")
			assert.Contains(t, stderr, unknownWarning)
		})
	}

	t.Run("cleanup failure is reported", func(t *testing.T) {
		stub := newBootstrapHubStub(t, projectID, agentName, agentID)
		stub.finalizeStatus = http.StatusInternalServerError
		stub.deleteStatus = http.StatusInternalServerError
		stderr, err := startMarkerLayoutAgent(t, stub, false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to finalize workspace bootstrap")
		assert.Equal(t, []string{deletePath}, stub.deleted, "the delete was attempted")
		assert.Contains(t, stderr, "Warning: failed to clean up provisioning agent 'ws-agent'")
	})
}
