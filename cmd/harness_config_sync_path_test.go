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
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func writeTestHarnessConfigFile(t *testing.T, dir, relPath, content string) {
	t.Helper()
	full := filepath.Join(dir, relPath)
	require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
	require.NoError(t, os.WriteFile(full, []byte(content), 0o644))
}

// TestHarnessConfigSyncPathSource: a path argument names a harness-config
// directory (validated by config.LoadHarnessConfigDir); a bare name keeps the
// local harness-config lookup.
func TestHarnessConfigSyncPathSource(t *testing.T) {
	root := t.TempDir()
	hcDirPath := filepath.Join(root, "repo", "harness-configs", "my-claude")
	writeTestHarnessConfigFile(t, hcDirPath, "config.yaml", "harness: claude\nimage: scion-claude:latest\n")

	parentWithConfig := filepath.Join(root, "repo", "harness-configs")
	writeTestHarnessConfigFile(t, parentWithConfig, "config.yaml", "harness: claude\nimage: scion-claude:latest\n")

	namedDirPath := filepath.Join(root, "repo", "harness-configs", "dir-name")
	writeTestHarnessConfigFile(t, namedDirPath, "config.yaml", "name: custom-name\nharness: claude\nimage: scion-claude:latest\n")

	notDir := filepath.Join(root, "file.txt")
	require.NoError(t, os.WriteFile(notDir, []byte("x"), 0o644))

	emptyDir := filepath.Join(root, "empty-dir")
	require.NoError(t, os.MkdirAll(emptyDir, 0o755))

	invalidDir := filepath.Join(root, "invalid-dir")
	writeTestHarnessConfigFile(t, invalidDir, "config.yaml", "unknown_field: true\n")

	t.Run("bare name is not a path", func(t *testing.T) {
		for _, name := range []string{"claude", "custom-claude", "my_team.v2"} {
			hcDir, isPath, err := harnessConfigSyncPathSource(name)
			assert.False(t, isPath, name)
			assert.NoError(t, err, name)
			assert.Nil(t, hcDir, name)
		}
	})

	t.Run("absolute directory", func(t *testing.T) {
		hcDir, isPath, err := harnessConfigSyncPathSource(hcDirPath)
		require.NoError(t, err)
		assert.True(t, isPath)
		assert.Equal(t, hcDirPath, hcDir.Path)
		assert.Equal(t, "my-claude", hcDir.Name)
		assert.Equal(t, "claude", hcDir.Config.Harness)
	})

	t.Run("relative forms", func(t *testing.T) {
		t.Chdir(filepath.Join(root, "repo"))
		for _, arg := range []string{"./harness-configs/my-claude", "harness-configs/my-claude"} {
			hcDir, isPath, err := harnessConfigSyncPathSource(arg)
			require.NoError(t, err, arg)
			assert.True(t, isPath, arg)
			assert.Equal(t, hcDirPath, hcDir.Path, arg)
			assert.Equal(t, "my-claude", hcDir.Name, arg)
		}

		t.Chdir(hcDirPath)
		hcDir, isPath, err := harnessConfigSyncPathSource("../my-claude")
		require.NoError(t, err)
		assert.True(t, isPath)
		assert.Equal(t, hcDirPath, hcDir.Path)

		hcDir, isPath, err = harnessConfigSyncPathSource(".")
		require.NoError(t, err)
		assert.True(t, isPath)
		assert.Equal(t, hcDirPath, hcDir.Path)
		assert.Equal(t, "my-claude", hcDir.Name)

		hcDir, isPath, err = harnessConfigSyncPathSource("..")
		require.NoError(t, err)
		assert.True(t, isPath)
		assert.Equal(t, parentWithConfig, hcDir.Path)
		assert.Equal(t, "harness-configs", hcDir.Name)
	})

	t.Run("config.yaml name field is respected", func(t *testing.T) {
		hcDir, isPath, err := harnessConfigSyncPathSource(namedDirPath)
		require.NoError(t, err)
		assert.True(t, isPath)
		assert.Equal(t, "custom-name", hcDir.Name)
	})

	t.Run("missing directory", func(t *testing.T) {
		_, isPath, err := harnessConfigSyncPathSource(filepath.Join(root, "missing"))
		assert.True(t, isPath)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not found")
	})

	t.Run("file is not a directory", func(t *testing.T) {
		_, isPath, err := harnessConfigSyncPathSource(notDir)
		assert.True(t, isPath)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not a directory")
	})

	t.Run("directory missing config.yaml", func(t *testing.T) {
		_, isPath, err := harnessConfigSyncPathSource(emptyDir)
		assert.True(t, isPath)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "config.yaml")
	})

	t.Run("directory with invalid config.yaml", func(t *testing.T) {
		_, isPath, err := harnessConfigSyncPathSource(invalidDir)
		assert.True(t, isPath)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid config.yaml")
	})
}

func TestCheckDerivedHarnessConfigName(t *testing.T) {
	assert.NoError(t, checkDerivedHarnessConfigName(&config.HarnessConfigDir{Name: "my-claude", Path: "/x/my-claude"}))
	for _, name := range []string{"", "___", "/"} {
		err := checkDerivedHarnessConfigName(&config.HarnessConfigDir{Name: name, Path: "/x/" + name})
		require.Error(t, err, name)
		assert.Contains(t, err.Error(), "--name", name)
	}
}

// hcPathSyncCalls records what a harness-config sync/push sent to the mock Hub.
type hcPathSyncCalls struct {
	mu        sync.Mutex
	created   []string
	uploaded  []string
	finalized []string
}

func newMockHubServerForHCPathSync(t *testing.T, projectID string, calls *hcPathSyncCalls) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		calls.mu.Lock()
		defer calls.mu.Unlock()

		switch {
		case r.URL.Path == "/healthz" && r.Method == http.MethodGet:
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"status": "ok"})

		case strings.HasPrefix(r.URL.Path, "/api/v1/projects/") && r.Method == http.MethodGet:
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"id": projectID, "name": "test-project"})

		case r.URL.Path == "/api/v1/harness-configs" && r.Method == http.MethodGet:
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"harnessConfigs": []interface{}{}})

		case r.URL.Path == "/api/v1/harness-configs" && r.Method == http.MethodPost:
			var req hubclient.CreateHarnessConfigRequest
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			calls.created = append(calls.created, req.Name)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"harnessConfig": map[string]interface{}{"id": "new-hc-id", "name": req.Name, "harness": req.Harness},
			})

		case strings.HasSuffix(r.URL.Path, "/upload") && r.Method == http.MethodPost:
			var req struct {
				Files []hubclient.FileUploadRequest `json:"files"`
			}
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			for _, f := range req.Files {
				calls.uploaded = append(calls.uploaded, f.Path)
			}
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"uploadUrls": []interface{}{}})

		case strings.HasSuffix(r.URL.Path, "/finalize") && r.Method == http.MethodPost:
			var req struct {
				Manifest *hubclient.HarnessConfigManifest `json:"manifest"`
			}
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			if req.Manifest != nil {
				for _, f := range req.Manifest.Files {
					calls.finalized = append(calls.finalized, f.Path)
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"id": "new-hc-id", "name": "my-claude", "status": "active", "contentHash": "sha256:abc123",
			})

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
}

func newTestHarnessConfigSyncCmd(nameFlag, scopeFlag string) *cobra.Command {
	c := &cobra.Command{}
	c.Flags().String("name", nameFlag, "")
	c.Flags().String("scope", scopeFlag, "")
	return c
}

// TestHarnessConfigSync_PathArgument: 'harness-config sync ./dir' and 'push ./dir'
// upload that directory rather than a same-named config in the global/project
// harness-configs directories; Hub name defaults to the derived name and --name
// overrides it. Plain bare names keep their existing lookup behavior.
func TestHarnessConfigSync_PathArgument(t *testing.T) {
	for _, tc := range []struct {
		name      string
		usePush   bool
		dirName   string
		inDir     bool
		arg       string
		flagName  string
		wantName  string
		wantFiles []string
	}{
		{
			name:      "sync hub name defaults to directory base name",
			dirName:   "my-claude",
			arg:       "./harness-configs/my-claude",
			wantName:  "my-claude",
			wantFiles: []string{"config.yaml", "home/.claude.json"},
		},
		{
			name:      "sync --name overrides derived name",
			dirName:   "my-claude",
			arg:       "./harness-configs/my-claude",
			flagName:  "team-claude",
			wantName:  "team-claude",
			wantFiles: []string{"config.yaml", "home/.claude.json"},
		},
		{
			name:      "sync dot from inside harness-config directory",
			dirName:   "my-claude",
			inDir:     true,
			arg:       ".",
			wantName:  "my-claude",
			wantFiles: []string{"config.yaml", "home/.claude.json"},
		},
		{
			name:      "sync non-slugifiable directory with --name",
			dirName:   "___",
			arg:       "./harness-configs/___",
			flagName:  "named-claude",
			wantName:  "named-claude",
			wantFiles: []string{"config.yaml", "home/.claude.json"},
		},
		{
			name:      "push accepts directory path and --name",
			usePush:   true,
			dirName:   "my-claude",
			arg:       "./harness-configs/my-claude",
			flagName:  "pushed-claude",
			wantName:  "pushed-claude",
			wantFiles: []string{"config.yaml", "home/.claude.json"},
		},
		{
			name:      "plain bare name still resolves from global harness-configs",
			dirName:   "my-claude",
			arg:       "my-claude",
			wantName:  "my-claude",
			wantFiles: []string{"config.yaml"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			orig := saveTemplateTestState()
			defer orig.restore()

			tmpHome := t.TempDir()
			t.Setenv("HOME", tmpHome)
			t.Setenv("SCION_HUB_ENDPOINT", "")
			require.NoError(t, os.Unsetenv("SCION_HUB_ENDPOINT"))
			globalMode = true
			autoConfirm = true

			// A same-named harness-config in ~/.scion/harness-configs/ holds
			// only config.yaml, distinguishing it from the checkout directory.
			globalHCDir := filepath.Join(tmpHome, ".scion", "harness-configs", "my-claude")
			writeTestHarnessConfigFile(t, globalHCDir, "config.yaml", "harness: claude\nimage: scion-claude:latest\n")

			// The checkout directory has an extra file under home/.
			checkout := filepath.Join(tmpHome, "checkout")
			hcDir := filepath.Join(checkout, "harness-configs", tc.dirName)
			writeTestHarnessConfigFile(t, hcDir, "config.yaml", "harness: claude\nimage: scion-claude:latest\n")
			writeTestHarnessConfigFile(t, hcDir, "home/.claude.json", `{"custom":true}`)
			// Also place a directory named "my-claude" directly in checkout so
			// the bare-name case proves CWD is NOT preferred over local lookup.
			cwdSameName := filepath.Join(checkout, "my-claude")
			writeTestHarnessConfigFile(t, cwdSameName, "config.yaml", "harness: claude\nimage: scion-claude:latest\n")
			writeTestHarnessConfigFile(t, cwdSameName, "home/cwd-only.txt", "should-not-upload")

			var calls hcPathSyncCalls
			server := newMockHubServerForHCPathSync(t, "project-hc-path-123", &calls)
			defer server.Close()
			projectPath = setupHubProject(t, tmpHome, server.URL, "project-hc-path-123")

			if tc.inDir {
				t.Chdir(hcDir)
			} else {
				t.Chdir(checkout)
			}

			c := newTestHarnessConfigSyncCmd(tc.flagName, "")
			runFn := harnessConfigSyncCmd.RunE
			if tc.usePush {
				runFn = harnessConfigPushCmd.RunE
			}

			captureStdout(t, func() {
				require.NoError(t, runFn(c, []string{tc.arg}))
			})

			calls.mu.Lock()
			defer calls.mu.Unlock()
			assert.Equal(t, []string{tc.wantName}, calls.created)
			assert.ElementsMatch(t, tc.wantFiles, calls.uploaded)
			assert.ElementsMatch(t, tc.wantFiles, calls.finalized)
		})
	}
}

// TestHarnessConfigSync_PathArgumentRefusedBeforeHub: a missing, non-directory,
// invalid, or un-derivable-name path is refused before any Hub request is made.
func TestHarnessConfigSync_PathArgumentRefusedBeforeHub(t *testing.T) {
	orig := saveTemplateTestState()
	defer orig.restore()

	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	t.Setenv("SCION_HUB_ENDPOINT", "")
	require.NoError(t, os.Unsetenv("SCION_HUB_ENDPOINT"))
	globalMode = true
	autoConfirm = true

	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()
	projectPath = setupHubProject(t, tmpHome, server.URL, "project-hc-refused-123")

	notDir := filepath.Join(tmpHome, "not-a-dir.txt")
	require.NoError(t, os.WriteFile(notDir, []byte("x"), 0o644))

	emptyDir := filepath.Join(tmpHome, "empty")
	require.NoError(t, os.MkdirAll(emptyDir, 0o755))

	invalidDir := filepath.Join(tmpHome, "invalid")
	writeTestHarnessConfigFile(t, invalidDir, "config.yaml", "unknown_field: true\n")

	unslugifiableDir := filepath.Join(tmpHome, "___")
	writeTestHarnessConfigFile(t, unslugifiableDir, "config.yaml", "harness: claude\nimage: scion-claude:latest\n")

	c := newTestHarnessConfigSyncCmd("", "")

	for _, tc := range []struct {
		name    string
		arg     string
		wantErr string
	}{
		{name: "missing dir", arg: filepath.Join(tmpHome, "missing"), wantErr: "not found"},
		{name: "file not dir", arg: notDir, wantErr: "not a directory"},
		{name: "missing config.yaml", arg: emptyDir, wantErr: "config.yaml"},
		{name: "invalid config.yaml", arg: invalidDir, wantErr: "invalid config.yaml"},
		{name: "un-derivable name without --name", arg: unslugifiableDir, wantErr: "set one with --name"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := harnessConfigSyncCmd.RunE(c, []string{tc.arg})
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}

	assert.Zero(t, requests.Load(), "a refused path must not reach the Hub")
}
