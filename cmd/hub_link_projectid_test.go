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
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hubsync"
	"github.com/GoogleCloudPlatform/scion/pkg/scionfs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// runHubLinkQuiet runs 'scion hub link' with its output captured.
func runHubLinkQuiet(t *testing.T) {
	t.Helper()
	var err error
	captureStderr(t, func() {
		captureStdout(t, func() { err = runHubLink(hubLinkCmd, nil) })
	})
	require.NoError(t, err, "hub link")
}

// runHubUnlinkQuiet runs 'scion hub unlink' with its output captured.
func runHubUnlinkQuiet(t *testing.T) {
	t.Helper()
	var err error
	captureStdout(t, func() { err = runHubUnlink(hubUnlinkCmd, nil) })
	require.NoError(t, err, "hub unlink")
}

// TestRunHubLink_RelinkWithLinkedGlobalKeepsProjectHubID runs link ->
// unlink -> link on a split-storage git project while the global settings
// are linked to another hub project. The first link registers the project;
// the re-link finds it already linked. Both must write the project's own
// hub.projectId (even though it equals the local project ID), so the
// merged settings resolve to the project and not to the global one.
func TestRunHubLink_RelinkWithLinkedGlobalKeepsProjectHubID(t *testing.T) {
	const localID = "0b5e6a1c-0000-4000-8000-0000000000b1"
	clearHubEnvForUnlinkTest(t)
	t.Setenv("SCION_HUB_PROJECT_ID", "")
	origProjectPath, origGlobal, origYes, origFormat := projectPath, globalMode, autoConfirm, outputFormat
	origOffer := offerTemplateSyncOnLinkFn
	t.Cleanup(func() {
		projectPath, globalMode, autoConfirm, outputFormat = origProjectPath, origGlobal, origYes, origFormat
		offerTemplateSyncOnLinkFn = origOffer
	})
	offerTemplateSyncOnLinkFn = func(_, _, _ string, _ bool) {}

	home := t.TempDir()
	t.Setenv("HOME", home)
	globalDir := filepath.Join(home, ".scion")
	require.NoError(t, os.MkdirAll(globalDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(globalDir, "settings.yaml"), []byte(
		"schema_version: \"1\"\nhub:\n  enabled: true\n  linked: true\n  project_id: \"global-hub-project-id\"\n"), 0o644))

	repo := filepath.Join(home, "work", "relinkrepo")
	require.NoError(t, os.MkdirAll(repo, 0o755))
	gitRun(t, repo, "init", "-q")
	scionDir := filepath.Join(repo, ".scion")
	require.NoError(t, os.MkdirAll(scionDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(scionDir, "project-id"), []byte(localID+"\n"), 0o644))
	extDir := config.GetProjectConfigDir(scionDir)
	require.NotEqual(t, scionDir, extDir, "split storage puts settings outside the repo")
	t.Chdir(repo)

	server, alreadyLinked := nameKeepingHub(t)
	useHubForTest(t, server.URL)
	t.Setenv("SCION_DEV_TOKEN", "scion_dev_test")
	projectPath, globalMode, outputFormat, autoConfirm = "", false, "json", true

	assertOwnHubID := func(step string) {
		t.Helper()
		ext, err := config.LoadSingleFileVersioned(extDir)
		require.NoError(t, err)
		require.NotNil(t, ext.Hub, "%s: the project's own settings have a hub block", step)
		assert.Equal(t, localID, ext.Hub.ProjectID, "%s: hub.project_id in the project's own settings", step)
		merged, err := config.LoadSettings(scionDir)
		require.NoError(t, err)
		assert.Equal(t, localID, merged.GetHubProjectID(), "%s: merged settings resolve to the project", step)
	}

	runHubLinkQuiet(t)
	assertOwnHubID("first link")

	runHubUnlinkQuiet(t)
	merged, err := config.LoadSettings(scionDir)
	require.NoError(t, err)
	assert.Empty(t, merged.GetHubProjectID(), "after unlink the global hub project ID does not leak in")

	runHubLinkQuiet(t)
	assert.True(t, alreadyLinked.Load(), "the re-link takes the already-linked path")
	assertOwnHubID("re-link")
}

// TestPromptHubRegistration_AlwaysWritesHubProjectID checks the hub
// registration offered by 'scion init': it records hub.projectId in the
// project's own settings (the external directory of a split-storage git
// project) even when the hub ID equals the local project ID, while the global
// settings are linked to another hub project.
func TestPromptHubRegistration_AlwaysWritesHubProjectID(t *testing.T) {
	const localID = "0b5e6a1c-0000-4000-8000-0000000000c1"
	clearHubEnvForUnlinkTest(t)
	t.Setenv("SCION_HUB_PROJECT_ID", "")
	origYes := autoConfirm
	t.Cleanup(func() { autoConfirm = origYes })

	server, _ := nameKeepingHub(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	globalDir := filepath.Join(home, ".scion")
	require.NoError(t, os.MkdirAll(globalDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(globalDir, "settings.yaml"), []byte(
		"schema_version: \"1\"\nhub:\n  enabled: true\n  linked: true\n  endpoint: \""+server.URL+
			"\"\n  project_id: \"global-hub-project-id\"\n"), 0o644))

	repo := filepath.Join(home, "work", "initrepo")
	require.NoError(t, os.MkdirAll(repo, 0o755))
	gitRun(t, repo, "init", "-q")
	scionDir := filepath.Join(repo, ".scion")
	require.NoError(t, os.MkdirAll(scionDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(scionDir, "project-id"), []byte(localID+"\n"), 0o644))
	extDir := config.GetProjectConfigDir(scionDir)
	require.NotEqual(t, scionDir, extDir, "split storage puts settings outside the repo")
	t.Chdir(repo)
	t.Setenv("SCION_DEV_TOKEN", "scion_dev_test")
	autoConfirm = true
	useHubForTest(t, server.URL)

	var err error
	captureStderr(t, func() {
		captureStdout(t, func() { err = promptHubRegistration(false) })
	})
	require.NoError(t, err)

	ext, err := config.LoadSingleFileVersioned(extDir)
	require.NoError(t, err)
	require.NotNil(t, ext.Hub, "the project's own settings have a hub block")
	assert.Equal(t, localID, ext.Hub.ProjectID, "hub.project_id in the project's own settings")
	merged, err := config.LoadSettings(scionDir)
	require.NoError(t, err)
	assert.Equal(t, localID, merged.GetHubProjectID(), "merged settings resolve to the project")
}

// TestRunHubLink_RefusesGlobalFallbackInGitRepo checks 'scion hub link' in
// a git repository with no .scion under HOME, where resolution falls back to
// the global project: it refuses with the 'scion init' pointer, before any
// hub request and without writing settings. With --global it links the
// global project. (A repository with its own .scion links normally; see
// TestRunHubLink_RelinkWithLinkedGlobalKeepsProjectHubID.)
func TestRunHubLink_RefusesGlobalFallbackInGitRepo(t *testing.T) {
	clearHubEnvForUnlinkTest(t)
	origProjectPath, origGlobal, origYes, origFormat := projectPath, globalMode, autoConfirm, outputFormat
	origOffer := offerTemplateSyncOnLinkFn
	t.Cleanup(func() {
		projectPath, globalMode, autoConfirm, outputFormat = origProjectPath, origGlobal, origYes, origFormat
		offerTemplateSyncOnLinkFn = origOffer
	})
	offerTemplateSyncOnLinkFn = func(_, _, _ string, _ bool) {}

	server, requests := roundTripHub(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	globalDir := filepath.Join(home, ".scion")
	require.NoError(t, os.MkdirAll(globalDir, 0o755))
	globalSettings := filepath.Join(globalDir, "settings.yaml")
	require.NoError(t, os.WriteFile(globalSettings, []byte(
		"schema_version: \"1\"\nhub:\n  enabled: true\n  endpoint: \""+server.URL+"\"\n"), 0o644))
	repo := filepath.Join(home, "src", "fresh-clone")
	require.NoError(t, os.MkdirAll(repo, 0o755))
	gitRun(t, repo, "init", "-q")
	t.Chdir(repo)
	t.Setenv("SCION_DEV_TOKEN", "scion_dev_test")
	useHubForTest(t, server.URL)
	projectPath, globalMode, outputFormat, autoConfirm = "", false, "json", true

	before, err := os.ReadFile(globalSettings)
	require.NoError(t, err)
	var linkErr error
	captureStderr(t, func() {
		captureStdout(t, func() { linkErr = runHubLink(hubLinkCmd, nil) })
	})
	require.Error(t, linkErr)
	assert.True(t, errors.Is(linkErr, hubsync.ErrGitRepoNotProject), "error = %v", linkErr)
	assert.Contains(t, linkErr.Error(), "run 'scion init' here first")
	assert.Contains(t, linkErr.Error(), "--global")
	assert.Zero(t, requests.Load(), "the refusal makes no hub request")
	after, err := os.ReadFile(globalSettings)
	require.NoError(t, err)
	assert.Equal(t, string(before), string(after), "the refusal writes no settings")
	_, statErr := os.Stat(filepath.Join(repo, ".scion"))
	assert.True(t, os.IsNotExist(statErr), "no .scion is created in the repository")

	// --global names the global project explicitly: it links.
	globalMode = true
	runHubLinkQuiet(t)
	linked := hubsync.ProjectLinkedSetting(globalDir, true)
	require.NotNil(t, linked)
	assert.True(t, *linked, "--global links the global project")
}

// nameKeepingHub is a local workstation hub that remembers the ID and name
// of the project registered on it and answers lookups of that ID with that
// name, so a second 'scion hub link' takes the already-linked path. The
// returned flag reports that a lookup found the registered project; it is
// set by the handler goroutine, so it is atomic.
func nameKeepingHub(t *testing.T) (*httptest.Server, *atomic.Bool) {
	t.Helper()
	var mu sync.Mutex
	var id, name string
	found := new(atomic.Bool)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/healthz":
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"status": "ok"})
		case r.URL.Path == "/api/v1/projects/register" && r.Method == http.MethodPost:
			var body map[string]interface{}
			_ = json.NewDecoder(r.Body).Decode(&body)
			created := id == ""
			id, _ = body["id"].(string)
			name, _ = body["name"].(string)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"project": map[string]interface{}{"id": id, "name": name, "slug": name},
				"created": created,
			})
		case id != "" && r.URL.Path == "/api/v1/projects/"+id && r.Method == http.MethodGet:
			found.Store(true)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"id": id, "name": name, "slug": name})
		case r.URL.Path == "/api/v1/projects" && r.Method == http.MethodGet:
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"projects": []interface{}{}})
		default:
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"error": map[string]interface{}{"code": "not_found", "message": "not found"},
			})
		}
	}))
	t.Cleanup(server.Close)
	return server, found
}

// TestRunHubLink_SyncsProjectIDFileAndSettings verifies that 'scion hub link'
// and re-link keep the project's settings hub.project_id and .scion/project-id
// in agreement so the two can never disagree (ptone/scion#4861).
func TestRunHubLink_SyncsProjectIDFileAndSettings(t *testing.T) {
	setupRepo := func(t *testing.T, repoName string) (home, repo, scionDir string) {
		t.Helper()
		clearHubEnvForUnlinkTest(t)
		t.Setenv("SCION_HUB_PROJECT_ID", "")
		t.Setenv("SCION_PROJECT_ID", "")
		origProjectPath, origGlobal, origYes, origFormat := projectPath, globalMode, autoConfirm, outputFormat
		origOffer := offerTemplateSyncOnLinkFn
		t.Cleanup(func() {
			projectPath, globalMode, autoConfirm, outputFormat = origProjectPath, origGlobal, origYes, origFormat
			offerTemplateSyncOnLinkFn = origOffer
		})
		offerTemplateSyncOnLinkFn = func(_, _, _ string, _ bool) {}

		home = t.TempDir()
		t.Setenv("HOME", home)
		globalDir := filepath.Join(home, ".scion")
		require.NoError(t, os.MkdirAll(globalDir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(globalDir, "settings.yaml"), []byte(
			"schema_version: \"1\"\n"), 0o644))

		repo = filepath.Join(home, "work", repoName)
		require.NoError(t, os.MkdirAll(repo, 0o755))
		gitRun(t, repo, "init", "-q")
		scionDir = filepath.Join(repo, ".scion")
		require.NoError(t, os.MkdirAll(scionDir, 0o755))
		t.Chdir(repo)
		t.Setenv("SCION_DEV_TOKEN", "scion_dev_test")
		projectPath, globalMode, outputFormat, autoConfirm = "", false, "json", true
		return home, repo, scionDir
	}

	assertSynced := func(t *testing.T, scionDir, wantID string) {
		t.Helper()
		info, err := os.Lstat(filepath.Join(scionDir, "project-id"))
		require.NoError(t, err, ".scion/project-id must exist")
		assert.True(t, info.Mode().IsRegular(), ".scion/project-id must be a regular file, got mode %v", info.Mode())

		fileID, err := config.ReadProjectIDStrict(scionDir)
		require.NoError(t, err, "ReadProjectIDStrict")
		assert.Equal(t, wantID, fileID, ".scion/project-id must match linked hub project ID")

		extDir := config.GetProjectConfigDir(scionDir)
		ext, err := config.LoadSingleFileVersioned(extDir)
		require.NoError(t, err)
		require.NotNil(t, ext.Hub, "project settings must have a hub block")
		assert.Equal(t, wantID, ext.Hub.ProjectID, "settings hub.project_id must match .scion/project-id")
		require.NotNil(t, ext.Hub.Linked)
		assert.True(t, *ext.Hub.Linked, "project settings must record hub.linked=true")

		merged, err := config.LoadSettings(scionDir)
		require.NoError(t, err)
		assert.Equal(t, wantID, merged.ProjectID, "merged settings.ProjectID must agree")
		assert.Equal(t, wantID, merged.GetHubProjectID(), "merged settings.GetHubProjectID must agree")
	}

	t.Run("links to existing hub project with different ID and migrates external config dir", func(t *testing.T) {
		const localID = "11111111-1111-4111-8111-111111111111"
		const hubID = "22222222-2222-4222-8222-222222222222"
		_, _, scionDir := setupRepo(t, "matchrepo")
		require.NoError(t, os.WriteFile(filepath.Join(scionDir, "project-id"), []byte(localID+"\n"), 0o644))
		// Seed existing custom settings and an agent home in the old external config dir.
		oldExtDir := config.GetProjectConfigDir(scionDir)
		require.NotEqual(t, scionDir, oldExtDir)
		require.NoError(t, config.UpdateSetting(scionDir, "default_template", "custom-tpl", false))
		agentStateFile := filepath.Join(oldExtDir, "agents", "agent-a", "home", "state.txt")
		require.NoError(t, os.MkdirAll(filepath.Dir(agentStateFile), 0o755))
		require.NoError(t, os.WriteFile(agentStateFile, []byte("keep-me\n"), 0o644))

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.URL.Path == "/healthz":
				_ = json.NewEncoder(w).Encode(map[string]interface{}{"status": "ok"})
			case r.URL.Path == "/api/v1/projects" && r.Method == http.MethodGet:
				_ = json.NewEncoder(w).Encode(map[string]interface{}{
					"projects": []map[string]interface{}{
						{"id": hubID, "name": "matchrepo", "slug": "matchrepo"},
					},
				})
			case r.URL.Path == "/api/v1/projects/register" && r.Method == http.MethodPost:
				_ = json.NewEncoder(w).Encode(map[string]interface{}{
					"project": map[string]interface{}{"id": hubID, "name": "matchrepo", "slug": "matchrepo"},
					"created": false,
				})
			case r.URL.Path == "/api/v1/projects/"+hubID && r.Method == http.MethodGet:
				_ = json.NewEncoder(w).Encode(map[string]interface{}{"id": hubID, "name": "matchrepo", "slug": "matchrepo"})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(server.Close)
		useHubForTest(t, server.URL)

		runHubLinkQuiet(t)
		assertSynced(t, scionDir, hubID)

		newExtDir := config.GetProjectConfigDir(scionDir)
		require.NotEqual(t, oldExtDir, newExtDir)
		_, oldStatErr := os.Stat(filepath.Dir(oldExtDir))
		assert.True(t, os.IsNotExist(oldStatErr), "old external project directory should be migrated away")

		ext, err := config.LoadSingleFileVersioned(newExtDir)
		require.NoError(t, err)
		assert.Equal(t, "custom-tpl", ext.DefaultTemplate, "existing custom settings must be preserved across migration")

		migratedState, err := os.ReadFile(filepath.Join(newExtDir, "agents", "agent-a", "home", "state.txt"))
		require.NoError(t, err, "existing agent home must be preserved across migration")
		assert.Equal(t, "keep-me\n", string(migratedState))
	})

	t.Run("does not clobber existing target external config dir when project ID changes", func(t *testing.T) {
		const localID = "12121212-1212-4121-8121-121212121212"
		const hubID = "23232323-2323-4232-8232-232323232323"
		_, _, scionDir := setupRepo(t, "targetexistsrepo")

		// Seed the target external config dir first.
		require.NoError(t, os.WriteFile(filepath.Join(scionDir, "project-id"), []byte(hubID+"\n"), 0o644))
		targetExtDir := config.GetProjectConfigDir(scionDir)
		require.NoError(t, config.UpdateSetting(scionDir, "default_template", "target-tpl", false))

		// Switch .scion/project-id to localID and seed the old external config dir.
		require.NoError(t, os.WriteFile(filepath.Join(scionDir, "project-id"), []byte(localID+"\n"), 0o644))
		oldExtDir := config.GetProjectConfigDir(scionDir)
		require.NoError(t, config.UpdateSetting(scionDir, "default_template", "old-tpl", false))

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.URL.Path == "/healthz":
				_ = json.NewEncoder(w).Encode(map[string]interface{}{"status": "ok"})
			case r.URL.Path == "/api/v1/projects" && r.Method == http.MethodGet:
				_ = json.NewEncoder(w).Encode(map[string]interface{}{
					"projects": []map[string]interface{}{
						{"id": hubID, "name": "targetexistsrepo", "slug": "targetexistsrepo"},
					},
				})
			case r.URL.Path == "/api/v1/projects/register" && r.Method == http.MethodPost:
				_ = json.NewEncoder(w).Encode(map[string]interface{}{
					"project": map[string]interface{}{"id": hubID, "name": "targetexistsrepo", "slug": "targetexistsrepo"},
					"created": false,
				})
			case r.URL.Path == "/api/v1/projects/"+hubID && r.Method == http.MethodGet:
				_ = json.NewEncoder(w).Encode(map[string]interface{}{"id": hubID, "name": "targetexistsrepo", "slug": "targetexistsrepo"})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(server.Close)
		useHubForTest(t, server.URL)

		runHubLinkQuiet(t)
		assertSynced(t, scionDir, hubID)

		// Existing target settings must be preserved, and old directory left untouched.
		ext, err := config.LoadSingleFileVersioned(targetExtDir)
		require.NoError(t, err)
		assert.Equal(t, "target-tpl", ext.DefaultTemplate)
		_, oldStatErr := os.Stat(oldExtDir)
		assert.NoError(t, oldStatErr, "old external config dir must remain untouched when target already exists")
	})

	t.Run("hub register returns different ID", func(t *testing.T) {
		const localID = "33333333-3333-4333-8333-333333333333"
		const hubID = "44444444-4444-4444-8444-444444444444"
		_, _, scionDir := setupRepo(t, "regrepo")
		require.NoError(t, os.WriteFile(filepath.Join(scionDir, "project-id"), []byte(localID+"\n"), 0o644))

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.URL.Path == "/healthz":
				_ = json.NewEncoder(w).Encode(map[string]interface{}{"status": "ok"})
			case r.URL.Path == "/api/v1/projects" && r.Method == http.MethodGet:
				_ = json.NewEncoder(w).Encode(map[string]interface{}{"projects": []interface{}{}})
			case r.URL.Path == "/api/v1/projects/register" && r.Method == http.MethodPost:
				_ = json.NewEncoder(w).Encode(map[string]interface{}{
					"project": map[string]interface{}{"id": hubID, "name": "regrepo", "slug": "regrepo"},
					"created": false,
				})
			case r.URL.Path == "/api/v1/projects/"+hubID && r.Method == http.MethodGet:
				_ = json.NewEncoder(w).Encode(map[string]interface{}{"id": hubID, "name": "regrepo", "slug": "regrepo"})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(server.Close)
		useHubForTest(t, server.URL)

		runHubLinkQuiet(t)
		assertSynced(t, scionDir, hubID)
	})

	t.Run("initial link without .scion/project-id creates regular file", func(t *testing.T) {
		const hubID = "55555555-5555-4555-8555-555555555555"
		_, _, scionDir := setupRepo(t, "nomarkerrepo")

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.URL.Path == "/healthz":
				_ = json.NewEncoder(w).Encode(map[string]interface{}{"status": "ok"})
			case r.URL.Path == "/api/v1/projects" && r.Method == http.MethodGet:
				_ = json.NewEncoder(w).Encode(map[string]interface{}{"projects": []interface{}{}})
			case r.URL.Path == "/api/v1/projects/register" && r.Method == http.MethodPost:
				_ = json.NewEncoder(w).Encode(map[string]interface{}{
					"project": map[string]interface{}{"id": hubID, "name": "nomarkerrepo", "slug": "nomarkerrepo"},
					"created": true,
				})
			case r.URL.Path == "/api/v1/projects/"+hubID && r.Method == http.MethodGet:
				_ = json.NewEncoder(w).Encode(map[string]interface{}{"id": hubID, "name": "nomarkerrepo", "slug": "nomarkerrepo"})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(server.Close)
		useHubForTest(t, server.URL)

		runHubLinkQuiet(t)
		assertSynced(t, scionDir, hubID)
	})

	t.Run("already-linked re-link repairs pre-existing mismatch", func(t *testing.T) {
		const staleFileID = "66666666-6666-4666-8666-666666666666"
		const hubID = "77777777-7777-4777-8777-777777777777"
		_, _, scionDir := setupRepo(t, "repairrepo")
		require.NoError(t, os.WriteFile(filepath.Join(scionDir, "project-id"), []byte(staleFileID+"\n"), 0o644))
		// Seed a pre-existing mismatch: settings hub.project_id points to hubID
		// while .scion/project-id holds staleFileID.
		require.NoError(t, config.UpdateSetting(scionDir, "hub.project_id", hubID, false))

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.URL.Path == "/healthz":
				_ = json.NewEncoder(w).Encode(map[string]interface{}{"status": "ok"})
			case r.URL.Path == "/api/v1/projects/"+hubID && r.Method == http.MethodGet:
				_ = json.NewEncoder(w).Encode(map[string]interface{}{"id": hubID, "name": "repairrepo", "slug": "repairrepo"})
			case r.URL.Path == "/api/v1/projects/register" && r.Method == http.MethodPost:
				_ = json.NewEncoder(w).Encode(map[string]interface{}{
					"project": map[string]interface{}{"id": hubID, "name": "repairrepo", "slug": "repairrepo"},
					"created": false,
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(server.Close)
		useHubForTest(t, server.URL)

		runHubLinkQuiet(t)
		assertSynced(t, scionDir, hubID)
	})

	t.Run("stale-link re-link syncs .scion/project-id and settings", func(t *testing.T) {
		const localID = "88888888-8888-4888-8888-888888888888"
		const staleHubID = "99999999-9999-4999-8999-999999999999"
		const newHubID = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
		_, _, scionDir := setupRepo(t, "stalerepo")
		require.NoError(t, os.WriteFile(filepath.Join(scionDir, "project-id"), []byte(localID+"\n"), 0o644))
		require.NoError(t, config.UpdateSetting(scionDir, "hub.project_id", staleHubID, false))

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.URL.Path == "/healthz":
				_ = json.NewEncoder(w).Encode(map[string]interface{}{"status": "ok"})
			case r.URL.Path == "/api/v1/projects/"+staleHubID && r.Method == http.MethodGet:
				// Different name triggers the stale-link re-link branch.
				_ = json.NewEncoder(w).Encode(map[string]interface{}{"id": staleHubID, "name": "other-project", "slug": "other-project"})
			case r.URL.Path == "/api/v1/projects" && r.Method == http.MethodGet:
				_ = json.NewEncoder(w).Encode(map[string]interface{}{"projects": []interface{}{}})
			case r.URL.Path == "/api/v1/projects/register" && r.Method == http.MethodPost:
				_ = json.NewEncoder(w).Encode(map[string]interface{}{
					"project": map[string]interface{}{"id": newHubID, "name": "stalerepo", "slug": "stalerepo"},
					"created": true,
				})
			case r.URL.Path == "/api/v1/projects/"+newHubID && r.Method == http.MethodGet:
				_ = json.NewEncoder(w).Encode(map[string]interface{}{"id": newHubID, "name": "stalerepo", "slug": "stalerepo"})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(server.Close)
		useHubForTest(t, server.URL)

		runHubLinkQuiet(t)
		assertSynced(t, scionDir, newHubID)
	})
}

func TestRunHubLink_RefusesSymlinkedProjectIDFile(t *testing.T) {
	const outsideID = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	clearHubEnvForUnlinkTest(t)
	t.Setenv("SCION_HUB_PROJECT_ID", "")
	t.Setenv("SCION_PROJECT_ID", "")
	origProjectPath, origGlobal, origYes, origFormat := projectPath, globalMode, autoConfirm, outputFormat
	origOffer := offerTemplateSyncOnLinkFn
	t.Cleanup(func() {
		projectPath, globalMode, autoConfirm, outputFormat = origProjectPath, origGlobal, origYes, origFormat
		offerTemplateSyncOnLinkFn = origOffer
	})
	offerTemplateSyncOnLinkFn = func(_, _, _ string, _ bool) {}

	home := t.TempDir()
	t.Setenv("HOME", home)
	globalDir := filepath.Join(home, ".scion")
	require.NoError(t, os.MkdirAll(globalDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(globalDir, "settings.yaml"), []byte("schema_version: \"1\"\n"), 0o644))

	repo := filepath.Join(home, "work", "symlinkrepo")
	require.NoError(t, os.MkdirAll(repo, 0o755))
	gitRun(t, repo, "init", "-q")
	scionDir := filepath.Join(repo, ".scion")
	require.NoError(t, os.MkdirAll(scionDir, 0o755))

	outside := filepath.Join(t.TempDir(), "outside-project-id")
	require.NoError(t, os.WriteFile(outside, []byte(outsideID+"\n"), 0o644))
	if err := os.Symlink(outside, filepath.Join(scionDir, "project-id")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	t.Chdir(repo)

	server, _ := nameKeepingHub(t)
	useHubForTest(t, server.URL)
	t.Setenv("SCION_DEV_TOKEN", "scion_dev_test")
	projectPath, globalMode, outputFormat, autoConfirm = "", false, "json", true

	var linkErr error
	captureStderr(t, func() {
		captureStdout(t, func() { linkErr = runHubLink(hubLinkCmd, nil) })
	})
	require.Error(t, linkErr)
	assert.True(t, errors.Is(linkErr, scionfs.ErrSymlink), "expected scionfs.ErrSymlink, got %v", linkErr)

	// Outside target must remain untouched.
	got, err := os.ReadFile(outside)
	require.NoError(t, err)
	assert.Equal(t, outsideID+"\n", string(got))
}
