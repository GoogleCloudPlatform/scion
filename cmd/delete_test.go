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
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/agent"
	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// deleteTestState captures and restores package-level vars for test isolation.
type deleteTestState struct {
	home           string
	projectPath    string
	preserveBranch bool
	autoConfirm    bool
	deleteStopped  bool
	deleteForce    bool
	deleteSelf     bool
	cleanupOnly    bool
}

func saveDeleteTestState() deleteTestState {
	return deleteTestState{
		home:           os.Getenv("HOME"),
		projectPath:    projectPath,
		preserveBranch: preserveBranch,
		autoConfirm:    autoConfirm,
		deleteStopped:  deleteStopped,
		deleteForce:    deleteForce,
		deleteSelf:     deleteSelf,
		cleanupOnly:    deleteCleanupOnly,
	}
}

func (s deleteTestState) restore() {
	_ = os.Setenv("HOME", s.home)
	projectPath = s.projectPath
	preserveBranch = s.preserveBranch
	autoConfirm = s.autoConfirm
	deleteStopped = s.deleteStopped
	deleteForce = s.deleteForce
	deleteSelf = s.deleteSelf
	deleteCleanupOnly = s.cleanupOnly
}

// createAgentDir creates a minimal agent directory at <projectDir>/agents/<name>
// to simulate a locally provisioned agent.
func createAgentDir(t *testing.T, projectDir, name string) string {
	t.Helper()
	agentDir := filepath.Join(projectDir, "agents", name)
	require.NoError(t, os.MkdirAll(agentDir, 0755))
	// Write a marker file so the directory isn't empty
	require.NoError(t, os.WriteFile(
		filepath.Join(agentDir, "scion-agent.json"),
		[]byte(`{"harness":"claude"}`),
		0644,
	))
	return agentDir
}

// newDeleteMockHubServer creates a mock Hub server that handles project-scoped
// agent DELETE requests. Returns the server and a pointer to a slice that
// records which agent names were deleted.
func newDeleteMockHubServer(t *testing.T, projectID string) (*httptest.Server, *[]string) {
	t.Helper()
	var deletedAgents []string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch {
		case r.URL.Path == "/healthz" && r.Method == http.MethodGet:
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"status": "ok"})

		case r.Method == http.MethodDelete:
			// Extract agent name from path: /api/v1/projects/<projectID>/agents/<agentName>
			prefix := "/api/v1/projects/" + projectID + "/agents/"
			agentName := r.URL.Path[len(prefix):]
			deletedAgents = append(deletedAgents, agentName)
			w.WriteHeader(http.StatusNoContent)

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))

	return server, &deletedAgents
}

func TestDeleteAgentsViaHub_CleansUpLocalFiles(t *testing.T) {
	orig := saveDeleteTestState()
	defer orig.restore()

	tmpHome := t.TempDir()
	_ = os.Setenv("HOME", tmpHome)
	preserveBranch = true // skip branch operations since there's no real git repo

	projectID := "project-del-123"
	server, deletedAgents := newDeleteMockHubServer(t, projectID)
	defer server.Close()

	// Set up project directory with an agent
	projectDir := filepath.Join(tmpHome, "project", ".scion")
	require.NoError(t, os.MkdirAll(projectDir, 0755))
	projectPath = projectDir

	agentDir := createAgentDir(t, projectDir, "test-agent")

	// Verify agent dir exists before deletion
	_, err := os.Stat(agentDir)
	require.NoError(t, err, "agent directory should exist before deletion")

	// Create hub client and context
	client, err := hubclient.New(server.URL)
	require.NoError(t, err)

	hubCtx := &HubContext{
		Client:    client,
		Endpoint:  server.URL,
		ProjectID: projectID,
	}

	// Run the function under test
	err = deleteAgentsViaHub(hubCtx, []string{"test-agent"})
	require.NoError(t, err)

	// Verify Hub API was called
	require.Len(t, *deletedAgents, 1)
	assert.Equal(t, "test-agent", (*deletedAgents)[0])

	// Verify local agent directory was cleaned up
	_, err = os.Stat(agentDir)
	assert.True(t, os.IsNotExist(err), "agent directory should be deleted after Hub deletion")
}

// TestDeleteAgentsViaHub_NoLocalCheckout covers ptone/scion#5083: after a
// confirmed hub delete in a project with no local checkout here (for
// example a hub-native project named with --project from another
// directory), the local cleanup is skipped quietly. There is no
// local-cleanup warning, no retry advice, and nothing is created at the
// missing project path.
func TestDeleteAgentsViaHub_NoLocalCheckout(t *testing.T) {
	orig := saveDeleteTestState()
	defer orig.restore()

	tmpHome := t.TempDir()
	_ = os.Setenv("HOME", tmpHome)
	preserveBranch = true

	projectID := "project-native-123"
	server, deletedAgents := newDeleteMockHubServer(t, projectID)
	defer server.Close()

	missing := filepath.Join(tmpHome, "no-checkout", ".scion")
	projectPath = missing
	// As with --global, the hub context's project is the global directory,
	// which exists; only the agent's local project is missing.
	globalDir := filepath.Join(tmpHome, ".scion")
	require.NoError(t, os.MkdirAll(globalDir, 0o755))

	client, err := hubclient.New(server.URL)
	require.NoError(t, err)
	hubCtx := &HubContext{
		Client:      client,
		Endpoint:    server.URL,
		ProjectID:   projectID,
		ProjectPath: globalDir,
	}

	stdout, stderr := captureStdIO(t, func() { err = deleteAgentsViaHub(hubCtx, []string{"remote-agent"}) })
	require.NoError(t, err)
	require.Equal(t, []string{"remote-agent"}, *deletedAgents)

	out := stdout + stderr
	assert.Contains(t, out, "Agent 'remote-agent' deleted via Hub.")
	assert.NotContains(t, out, "local cleanup failed")
	assert.NotContains(t, out, "--cleanup-only")
	assert.NotContains(t, out, "--no-hub")
	assert.NotContains(t, out, "scion clean")
	_, statErr := os.Stat(filepath.Dir(missing))
	assert.True(t, os.IsNotExist(statErr), "no files are created for a project with no local checkout")

	// The post-delete helper reports no error; the shared helper returns
	// ErrAgentProjectUnresolved for --cleanup-only to report.
	branchDeleted, err := cleanupAfterConfirmedHubDelete(hubCtx, "remote-agent", true)
	assert.NoError(t, err)
	assert.False(t, branchDeleted)
	_, err = cleanupAfterHubDelete(hubCtx, "remote-agent", true)
	assert.ErrorIs(t, err, agent.ErrAgentProjectUnresolved)
}

func TestDeleteAgentsViaHub_MultipleAgents(t *testing.T) {
	orig := saveDeleteTestState()
	defer orig.restore()

	tmpHome := t.TempDir()
	_ = os.Setenv("HOME", tmpHome)
	preserveBranch = true

	projectID := "project-multi-456"
	server, deletedAgents := newDeleteMockHubServer(t, projectID)
	defer server.Close()

	projectDir := filepath.Join(tmpHome, "project", ".scion")
	require.NoError(t, os.MkdirAll(projectDir, 0755))
	projectPath = projectDir

	agent1Dir := createAgentDir(t, projectDir, "agent-one")
	agent2Dir := createAgentDir(t, projectDir, "agent-two")

	client, err := hubclient.New(server.URL)
	require.NoError(t, err)

	hubCtx := &HubContext{
		Client:    client,
		Endpoint:  server.URL,
		ProjectID: projectID,
	}

	err = deleteAgentsViaHub(hubCtx, []string{"agent-one", "agent-two"})
	require.NoError(t, err)

	// Both agents should be deleted on Hub
	require.Len(t, *deletedAgents, 2)

	// Both local directories should be cleaned up
	_, err = os.Stat(agent1Dir)
	assert.True(t, os.IsNotExist(err), "agent-one directory should be deleted")
	_, err = os.Stat(agent2Dir)
	assert.True(t, os.IsNotExist(err), "agent-two directory should be deleted")
}

func TestDeleteAgentsViaHub_HubFailsSkipsLocalCleanup(t *testing.T) {
	orig := saveDeleteTestState()
	defer orig.restore()

	tmpHome := t.TempDir()
	_ = os.Setenv("HOME", tmpHome)
	preserveBranch = true

	projectID := "project-fail-789"

	// Server that returns 404 for all agent deletes
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/healthz" {
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"status": "ok"})
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"error": map[string]interface{}{
				"code":    "not_found",
				"message": "Resource not found",
			},
		})
	}))
	defer server.Close()

	projectDir := filepath.Join(tmpHome, "project", ".scion")
	require.NoError(t, os.MkdirAll(projectDir, 0755))
	projectPath = projectDir

	agentDir := createAgentDir(t, projectDir, "missing-agent")

	client, err := hubclient.New(server.URL)
	require.NoError(t, err)

	hubCtx := &HubContext{
		Client:    client,
		Endpoint:  server.URL,
		ProjectID: projectID,
	}

	err = deleteAgentsViaHub(hubCtx, []string{"missing-agent"})
	require.Error(t, err, "should return error when Hub delete fails")

	// Local files should NOT be cleaned up when Hub delete fails
	_, err = os.Stat(agentDir)
	assert.NoError(t, err, "agent directory should still exist when Hub deletion fails")
}

func TestDeleteAgentsViaHub_NoLocalFiles(t *testing.T) {
	orig := saveDeleteTestState()
	defer orig.restore()

	tmpHome := t.TempDir()
	_ = os.Setenv("HOME", tmpHome)
	preserveBranch = true

	projectID := "project-nolocal-101"
	server, deletedAgents := newDeleteMockHubServer(t, projectID)
	defer server.Close()

	projectDir := filepath.Join(tmpHome, "project", ".scion")
	require.NoError(t, os.MkdirAll(filepath.Join(projectDir, "agents"), 0755))
	projectPath = projectDir

	// Don't create any agent directory - simulates agent existing only on Hub

	client, err := hubclient.New(server.URL)
	require.NoError(t, err)

	hubCtx := &HubContext{
		Client:    client,
		Endpoint:  server.URL,
		ProjectID: projectID,
	}

	// Should succeed without error even when no local files exist
	err = deleteAgentsViaHub(hubCtx, []string{"hub-only-agent"})
	require.NoError(t, err)

	require.Len(t, *deletedAgents, 1)
	assert.Equal(t, "hub-only-agent", (*deletedAgents)[0])
}

func TestDeleteStopped_AcceptsGlobalFlag(t *testing.T) {
	orig := saveDeleteTestState()
	defer orig.restore()

	tmpHome := t.TempDir()
	_ = os.Setenv("HOME", tmpHome)

	// Create global .scion directory
	globalDir := filepath.Join(tmpHome, ".scion")
	require.NoError(t, os.MkdirAll(filepath.Join(globalDir, "agents"), 0755))

	// Set CWD to a directory without .scion
	tmpDir := t.TempDir()
	oldWd, _ := os.Getwd()
	defer func() { _ = os.Chdir(oldWd) }()
	_ = os.Chdir(tmpDir)

	// Verify that RequireProjectPath("global") resolves correctly even outside a project.
	// The full command flow requires Docker for runtime.List, so we test the project
	// resolution layer directly rather than the entire RunE.
	resolvedProject, isGlobal, err := config.RequireProjectPath("global")
	require.NoError(t, err)
	assert.True(t, isGlobal, "should resolve as global project")
	assert.Equal(t, globalDir, resolvedProject)
}

// newDeleteQueryRecordingHubServer creates a mock Hub server that records the
// raw query string of every agent DELETE request, keyed by agent name. It also
// serves the stopped-agent list used by delete --stopped.
func newDeleteQueryRecordingHubServer(t *testing.T, projectID string, stopped []string) (*httptest.Server, map[string]url.Values) {
	t.Helper()
	queries := map[string]url.Values{}
	prefix := "/api/v1/projects/" + projectID + "/agents"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/healthz" && r.Method == http.MethodGet:
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"status": "ok"})
		case r.Method == http.MethodGet && r.URL.Path == prefix:
			agents := make([]map[string]interface{}, 0, len(stopped))
			for _, name := range stopped {
				agents = append(agents, map[string]interface{}{"id": name, "name": name, "phase": "stopped"})
			}
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"agents":     agents,
				"totalCount": len(agents),
			})
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, prefix+"/"):
			queries[strings.TrimPrefix(r.URL.Path, prefix+"/")] = r.URL.Query()
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	return server, queries
}

func newDeleteForceHubContext(t *testing.T, serverURL, projectID string) *HubContext {
	t.Helper()
	client, err := hubclient.New(serverURL)
	require.NoError(t, err)
	return &HubContext{Client: client, Endpoint: serverURL, ProjectID: projectID}
}

func TestDeleteCmd_ForceFlagRegistered(t *testing.T) {
	f := deleteCmd.Flags().Lookup("force")
	require.NotNil(t, f, "delete should expose --force")
	assert.Equal(t, "f", f.Shorthand)
	assert.Equal(t, "false", f.DefValue)
	assert.Contains(t, f.Usage, "broker")
}

func TestDeleteAgentsViaHub_ForceSendsForceQuery(t *testing.T) {
	orig := saveDeleteTestState()
	defer orig.restore()

	tmpHome := t.TempDir()
	_ = os.Setenv("HOME", tmpHome)
	preserveBranch = true
	deleteForce = true

	projectDir := filepath.Join(tmpHome, "project", ".scion")
	require.NoError(t, os.MkdirAll(filepath.Join(projectDir, "agents"), 0755))
	projectPath = projectDir

	projectID := "project-force-1"
	server, queries := newDeleteQueryRecordingHubServer(t, projectID, nil)
	defer server.Close()

	err := deleteAgentsViaHub(newDeleteForceHubContext(t, server.URL, projectID), []string{"agent-a", "agent-b"})
	require.NoError(t, err)

	require.Len(t, queries, 2, "every named agent should be deleted")
	for _, name := range []string{"agent-a", "agent-b"} {
		require.Contains(t, queries, name)
		assert.Equal(t, "true", queries[name].Get("force"), "force=true should be sent for %s", name)
	}
}

func TestDeleteAgentsViaHub_NoForceOmitsForceQuery(t *testing.T) {
	orig := saveDeleteTestState()
	defer orig.restore()

	tmpHome := t.TempDir()
	_ = os.Setenv("HOME", tmpHome)
	preserveBranch = true
	deleteForce = false

	projectDir := filepath.Join(tmpHome, "project", ".scion")
	require.NoError(t, os.MkdirAll(filepath.Join(projectDir, "agents"), 0755))
	projectPath = projectDir

	projectID := "project-force-2"
	server, queries := newDeleteQueryRecordingHubServer(t, projectID, nil)
	defer server.Close()

	err := deleteAgentsViaHub(newDeleteForceHubContext(t, server.URL, projectID), []string{"agent-a"})
	require.NoError(t, err)

	require.Contains(t, queries, "agent-a")
	_, present := queries["agent-a"]["force"]
	assert.False(t, present, "force must be absent when --force is not set")
}

// TestDeleteCmd_ForceWithStoppedRejected runs the real command tree so that
// cobra's Args validation is exercised before any hub work. --force with
// --stopped would be a bulk, permanent delete, so it must be rejected and no
// delete request may reach the hub.
func TestDeleteCmd_ForceWithStoppedRejected(t *testing.T) {
	restoreAllSilenceUsage(t)
	orig := saveDeleteTestState()
	defer orig.restore()

	tmpHome := t.TempDir()
	_ = os.Setenv("HOME", tmpHome)
	preserveBranch = true

	projectDir := filepath.Join(tmpHome, "project", ".scion")
	require.NoError(t, os.MkdirAll(filepath.Join(projectDir, "agents"), 0755))
	projectPath = projectDir

	projectID := "project-force-3"
	server, queries := newDeleteQueryRecordingHubServer(t, projectID, []string{"stopped-one", "stopped-two"})
	defer server.Close()
	t.Setenv("SCION_HUB_ENDPOINT", server.URL)
	t.Setenv("SCION_PROJECT_ID", projectID)
	// Clear SCION_HOST_UID so the root agent-container check does not intercept
	// the command; otherwise the zero-DELETE assertion is vacuous in containers.
	t.Setenv("SCION_HOST_UID", "")

	rootCmd.SetArgs([]string{"delete", "--stopped", "--force"})
	defer func() {
		rootCmd.SetArgs(nil)
		for _, name := range []string{"stopped", "force"} {
			if f := deleteCmd.Flags().Lookup(name); f != nil {
				f.Changed = false
			}
		}
	}()

	var err error
	_ = captureStderr(t, func() {
		err = rootCmd.Execute()
	})
	// Check the zero-DELETE invariant first so it is evaluated even when the
	// error assertion below fails.
	assert.Empty(t, queries, "no delete request may reach the hub")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--force cannot be combined with --stopped")
}

func TestDeleteStoppedViaHub_NoForceOmitsForceQuery(t *testing.T) {
	orig := saveDeleteTestState()
	defer orig.restore()

	tmpHome := t.TempDir()
	_ = os.Setenv("HOME", tmpHome)
	preserveBranch = true
	deleteForce = false

	projectDir := filepath.Join(tmpHome, "project", ".scion")
	require.NoError(t, os.MkdirAll(filepath.Join(projectDir, "agents"), 0755))
	projectPath = projectDir

	projectID := "project-force-4"
	server, queries := newDeleteQueryRecordingHubServer(t, projectID, []string{"stopped-one", "stopped-two"})
	defer server.Close()

	err := deleteStoppedViaHub(newDeleteForceHubContext(t, server.URL, projectID))
	require.NoError(t, err)

	require.Len(t, queries, 2, "every stopped agent should be deleted")
	for name, q := range queries {
		_, present := q["force"]
		assert.False(t, present, "force must be absent for stopped agent %s", name)
	}
}

// TestDeleteCmd_ForceViaHubDoesNotWarnLocalMode drives RunE down the Hub path
// (hub-connected env) and checks that --force is sent and that the local-mode
// warning is not printed.
func TestDeleteCmd_ForceViaHubDoesNotWarnLocalMode(t *testing.T) {
	orig := saveDeleteTestState()
	defer orig.restore()

	tmpHome := t.TempDir()
	_ = os.Setenv("HOME", tmpHome)
	preserveBranch = true
	deleteStopped = false
	deleteForce = true

	projectDir := filepath.Join(tmpHome, "project", ".scion")
	require.NoError(t, os.MkdirAll(filepath.Join(projectDir, "agents"), 0755))
	projectPath = projectDir

	projectID := "project-force-5"
	// projectPath stands in for an explicit --project flag, whose own
	// project ID wins over SCION_PROJECT_ID (ptone/scion#3123).
	require.NoError(t, os.WriteFile(filepath.Join(projectDir, "project-id"), []byte(projectID+"\n"), 0644))
	server, queries := newDeleteQueryRecordingHubServer(t, projectID, nil)
	defer server.Close()
	t.Setenv("SCION_HUB_ENDPOINT", server.URL)
	t.Setenv("SCION_PROJECT_ID", projectID)

	var runErr error
	stderr := captureStderr(t, func() {
		runErr = deleteCmd.RunE(deleteCmd, []string{"hub-agent"})
	})
	require.NoError(t, runErr)
	assert.Contains(t, stderr, "Using hub:", "delete should take the Hub path")
	assert.NotContains(t, stderr, "--force has no effect without a Hub")
	require.Contains(t, queries, "hub-agent")
	assert.Equal(t, "true", queries["hub-agent"].Get("force"))
}

// Synchronous 409 placement refusals on `scion delete` preserve local files
// and never suggest retrying with `--force` (ptone/scion#4844).
func TestDeleteAgentsViaHub_SynchronousPlacementRefusalDoesNotSuggestForce(t *testing.T) {
	for _, apiCode := range []string{
		"runtime_target_pin_stale",
		"runtime_target_mismatch",
		"runtime_broker_missing",
	} {
		t.Run(apiCode, func(t *testing.T) {
			orig := saveDeleteTestState()
			defer orig.restore()

			tmpHome := t.TempDir()
			_ = os.Setenv("HOME", tmpHome)
			preserveBranch = true

			projectDir := filepath.Join(tmpHome, "project", ".scion")
			require.NoError(t, os.MkdirAll(projectDir, 0755))
			projectPath = projectDir
			agentDir := createAgentDir(t, projectDir, "pinned-agent")

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == "/healthz" {
					_ = json.NewEncoder(w).Encode(map[string]interface{}{"status": "ok"})
					return
				}
				w.WriteHeader(http.StatusConflict)
				_ = json.NewEncoder(w).Encode(map[string]interface{}{
					"error": map[string]interface{}{
						"code":    apiCode,
						"message": "agent a-1 is pinned to Runtime Broker \"b-1\" (target \"t-1\") but its saved placement is inconsistent; Scion will not operate on it through another Runtime Broker.",
						"details": map[string]interface{}{
							"agentId":      "a-1",
							"deletionCode": "placement_conflict",
						},
					},
				})
			}))
			defer server.Close()

			hubCtx := newDeleteForceHubContext(t, server.URL, "project-placement")
			hubCtx.ProjectPath = projectDir
			err := deleteAgentsViaHub(hubCtx, []string{"pinned-agent"})
			require.Error(t, err)
			assert.Contains(t, err.Error(), "saved placement is inconsistent")
			assert.NotContains(t, err.Error(), "--force")
			assert.NotContains(t, err.Error(), "force delete")
			_, statErr := os.Stat(agentDir)
			assert.NoError(t, statErr, "local agent directory must stay intact on placement refusal")
		})
	}
}

func TestDeleteAgentsViaHub_LiveDescendantsRefusalListsAffectedAndSuggestsForce(t *testing.T) {
	orig := saveDeleteTestState()
	defer orig.restore()

	tmpHome := t.TempDir()
	_ = os.Setenv("HOME", tmpHome)
	preserveBranch = true
	deleteForce = false

	projectDir := filepath.Join(tmpHome, "project", ".scion")
	require.NoError(t, os.MkdirAll(projectDir, 0755))
	projectPath = projectDir
	leadDir := createAgentDir(t, projectDir, "lead-1")
	leafDir := createAgentDir(t, projectDir, "leaf-1")

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/healthz" {
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"status": "ok"})
			return
		}
		if r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, "/agents/lead-1") && r.URL.Query().Get("force") != "true" {
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"error": map[string]interface{}{
					"code":    "agent_has_live_descendants",
					"message": "Deleting agent \"lead-1\" would break the authority chain of 2 live descendant agents (worker-a, worker-b); pass force=true to delete anyway",
					"details": map[string]interface{}{
						"agentId": "lead-id",
						"descendants": []map[string]interface{}{
							{"id": "w1", "name": "worker-a", "slug": "worker-a", "phase": "running"},
							{"id": "w2", "name": "worker-b", "slug": "worker-b", "phase": "stopped"},
						},
						"descendantCount": 2,
						"truncated":       false,
					},
				},
			})
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	hubCtx := newDeleteForceHubContext(t, server.URL, "project-descendants")
	hubCtx.ProjectPath = projectDir

	// Bulk delete: lead-1 is refused with descendants listed; leaf-1 succeeds.
	err := deleteAgentsViaHub(hubCtx, []string{"lead-1", "leaf-1"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "worker-a (running)")
	assert.Contains(t, err.Error(), "worker-b (stopped)")
	assert.Contains(t, err.Error(), "scion delete --force lead-1")
	assert.DirExists(t, leadDir, "local files for refused agent must be preserved")
	assert.NoDirExists(t, leafDir, "local files for deleted leaf agent should be removed")

	// With --force, lead-1 delete succeeds and local files are cleaned up.
	deleteForce = true
	err = deleteAgentsViaHub(hubCtx, []string{"lead-1"})
	require.NoError(t, err)
	assert.NoDirExists(t, leadDir, "local files should be removed after forced delete")
}

func TestDeleteAgentsViaHub_LiveDescendantsRefusalJSONAndTruncated(t *testing.T) {
	orig := saveDeleteTestState()
	defer orig.restore()
	origFormat := outputFormat
	defer func() { outputFormat = origFormat }()

	tmpHome := t.TempDir()
	_ = os.Setenv("HOME", tmpHome)
	preserveBranch = true
	deleteForce = false
	outputFormat = "json"

	projectDir := filepath.Join(tmpHome, "project", ".scion")
	require.NoError(t, os.MkdirAll(projectDir, 0755))
	projectPath = projectDir

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/healthz" {
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"status": "ok"})
			return
		}
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"error": map[string]interface{}{
				"code":    "agent_has_live_descendants",
				"message": "Deleting agent \"lead-1\" would break the authority chain of at least 1 live descendant agents; pass force=true to delete anyway",
				"details": map[string]interface{}{
					"agentId": "lead-id",
					"descendants": []map[string]interface{}{
						{"id": "w1", "name": "worker-a", "slug": "worker-a", "phase": "running"},
					},
					"descendantCount": 1,
					"truncated":       true,
				},
			},
		})
	}))
	defer server.Close()

	hubCtx := newDeleteForceHubContext(t, server.URL, "project-descendants-json")
	hubCtx.ProjectPath = projectDir

	var runErr error
	stdout := captureStdout(t, func() {
		runErr = deleteAgentsViaHub(hubCtx, []string{"lead-1"})
	})
	require.Error(t, runErr)

	var payload struct {
		Status  string `json:"status"`
		Command string `json:"command"`
		Results []struct {
			Agent       string                   `json:"agent"`
			Status      string                   `json:"status"`
			Error       string                   `json:"error"`
			Code        string                   `json:"code"`
			Truncated   bool                     `json:"truncated"`
			Descendants []map[string]interface{} `json:"descendants"`
		} `json:"results"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &payload), "stdout: %s", stdout)
	assert.Equal(t, "partial", payload.Status)
	require.Len(t, payload.Results, 1)
	assert.Equal(t, "agent_has_live_descendants", payload.Results[0].Code)
	assert.True(t, payload.Results[0].Truncated)
	assert.Contains(t, payload.Results[0].Error, "additional live descendants")
	assert.Contains(t, payload.Results[0].Error, "scion delete --force lead-1")
	require.Len(t, payload.Results[0].Descendants, 1)
	assert.Equal(t, "worker-a", payload.Results[0].Descendants[0]["slug"])
}

func TestFormatLiveDescendantsDeleteError_EscapesControlChars(t *testing.T) {
	apiErr := &apiclient.APIError{
		StatusCode: http.StatusConflict,
		Code:       apiclient.ErrCodeAgentHasLiveDescendants,
		Message:    "bad\x1b[31mmsg",
		Details: map[string]interface{}{
			"descendants": []interface{}{
				map[string]interface{}{
					"slug":  "worker\x1b[31m-evil",
					"phase": "running\r\ninjected",
				},
			},
		},
	}
	msg, _, ok := formatLiveDescendantsDeleteError("lead-1", apiErr)
	require.True(t, ok)
	assert.NotContains(t, msg, "\x1b")
	assert.NotContains(t, msg, "\r")
	assert.Contains(t, msg, "worker")
}
