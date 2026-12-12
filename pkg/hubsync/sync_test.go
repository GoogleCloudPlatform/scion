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

package hubsync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/credentials"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
)

// setOrUnsetEnv sets key to val for the duration of the test, unless val is
// empty, in which case it removes key from the environment entirely rather
// than setting it to an empty string. This matters for SCION_ config vars:
// koanf's settings loader treats an empty-valued env var as present and lets
// it override a real value loaded from a settings file, whereas a genuinely
// absent env var does not. Always going through t.Setenv first (even when
// unsetting) keeps its guard against use alongside t.Parallel.
func setOrUnsetEnv(t *testing.T, key, val string) {
	t.Helper()
	t.Setenv(key, val)
	if val == "" {
		_ = os.Unsetenv(key)
	}
}

func TestEnsureHubReady_GlobalFallbackWithHubEnabled(t *testing.T) {
	// Unset Hub context to avoid synthetic project root detection
	for _, e := range []string{"SCION_HUB_ENDPOINT", "SCION_HUB_URL", "SCION_PROJECT_ID"} {
		if val, ok := os.LookupEnv(e); ok {
			_ = os.Unsetenv(e)
			defer func() { _ = os.Setenv(e, val) }()
		}
	}
	// When projectPath="" and the resolution falls back to global, EnsureHubReady
	// should still attempt hub integration if hub is enabled in global settings.
	// This was previously broken: the function returned (nil, nil) immediately
	// when falling back to global, regardless of whether hub was enabled.

	projectID := "test-global-project-id"

	// Set up a mock hub server
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/healthz":
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
		case r.URL.Path == "/api/v1/projects/"+projectID:
			// Project is already registered
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"id":   projectID,
				"name": "Global",
			})
		case strings.Contains(r.URL.Path, "/agents"):
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"agents":     []interface{}{},
				"serverTime": time.Now().UTC().Format(time.RFC3339Nano),
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	// Create a temp HOME with global .scion directory and hub-enabled settings
	tmpHome := t.TempDir()
	globalDir := filepath.Join(tmpHome, ".scion")
	if err := os.MkdirAll(globalDir, 0755); err != nil {
		t.Fatalf("Failed to create global dir: %v", err)
	}

	// Write settings with hub enabled and endpoint pointing to our test server
	// project_id is a top-level setting, not nested under hub
	settingsContent := fmt.Sprintf(`project_id: %s
hub:
  enabled: true
  endpoint: %s
`, projectID, server.URL)
	if err := os.WriteFile(filepath.Join(globalDir, "settings.yaml"), []byte(settingsContent), 0644); err != nil {
		t.Fatalf("Failed to write settings: %v", err)
	}

	// Override HOME so ResolveProjectPath("") falls back to our temp global dir
	t.Setenv("HOME", tmpHome)
	// Override hub endpoint via env var to ensure it points to our test server
	t.Setenv("SCION_HUB_ENDPOINT", server.URL)
	// Use dev token for auth
	t.Setenv("SCION_DEV_TOKEN", "test-dev-token")
	t.Setenv("SCION_AUTH_TOKEN", "")

	// Change to tmpHome so FindProjectRoot() doesn't find the real project
	origDir, _ := os.Getwd()
	if err := os.Chdir(tmpHome); err != nil {
		t.Fatalf("Failed to chdir: %v", err)
	}
	defer func() { _ = os.Chdir(origDir) }()

	hubCtx, err := EnsureHubReady("", EnsureHubReadyOptions{
		AutoConfirm: true,
	})
	if err != nil {
		t.Fatalf("EnsureHubReady returned error: %v", err)
	}
	if hubCtx == nil {
		t.Fatal("EnsureHubReady returned nil; expected hub context when hub is enabled globally")
	}
	if !hubCtx.IsGlobal {
		t.Error("Expected IsGlobal=true for global project fallback")
	}
	if hubCtx.ProjectID != projectID {
		t.Errorf("ProjectID = %q, want %q", hubCtx.ProjectID, projectID)
	}
}

func TestEnsureHubReady_EndpointOverrideBeatsSettings(t *testing.T) {
	projectID := "test-override-project-id"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/healthz":
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
		case r.URL.Path == "/api/v1/projects/"+projectID:
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"id":   projectID,
				"name": "Override",
			})
		case strings.Contains(r.URL.Path, "/agents"):
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"agents":     []interface{}{},
				"serverTime": time.Now().UTC().Format(time.RFC3339Nano),
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	tmpHome := t.TempDir()
	globalDir := filepath.Join(tmpHome, ".scion")
	if err := os.MkdirAll(globalDir, 0755); err != nil {
		t.Fatalf("Failed to create global dir: %v", err)
	}

	settingsContent := fmt.Sprintf(`project_id: %s
hub:
  enabled: true
  endpoint: http://localhost:8080
`, projectID)
	if err := os.WriteFile(filepath.Join(globalDir, "settings.yaml"), []byte(settingsContent), 0644); err != nil {
		t.Fatalf("Failed to write settings: %v", err)
	}

	t.Setenv("HOME", tmpHome)
	t.Setenv("SCION_DEV_TOKEN", "test-dev-token")
	t.Setenv("SCION_AUTH_TOKEN", "")
	t.Setenv("SCION_HUB_ENDPOINT", "")

	origDir, _ := os.Getwd()
	if err := os.Chdir(tmpHome); err != nil {
		t.Fatalf("Failed to chdir: %v", err)
	}
	defer func() { _ = os.Chdir(origDir) }()

	hubCtx, err := EnsureHubReady("", EnsureHubReadyOptions{
		AutoConfirm:      true,
		EndpointOverride: server.URL,
	})
	if err != nil {
		t.Fatalf("EnsureHubReady returned error: %v", err)
	}
	if hubCtx == nil {
		t.Fatal("EnsureHubReady returned nil; expected hub context when override is set")
	}
	if hubCtx.Endpoint != server.URL {
		t.Fatalf("Endpoint = %q, want %q", hubCtx.Endpoint, server.URL)
	}
}

func TestEnsureHubReady_GlobalFallbackWithoutEndpoint(t *testing.T) {
	// Unset Hub context to avoid synthetic project root detection
	for _, e := range []string{"SCION_HUB_ENDPOINT", "SCION_HUB_URL", "SCION_PROJECT_ID"} {
		if val, ok := os.LookupEnv(e); ok {
			_ = os.Unsetenv(e)
			defer func() { _ = os.Setenv(e, val) }()
		}
	}
	// When projectPath="" falls back to global and no endpoint is
	// configured, EnsureHubReady returns the not-configured error. A stale
	// hub.enabled=false changes nothing: there is no local-only mode.

	tmpHome := t.TempDir()
	globalDir := filepath.Join(tmpHome, ".scion")
	if err := os.MkdirAll(globalDir, 0755); err != nil {
		t.Fatalf("Failed to create global dir: %v", err)
	}

	// Write settings with hub NOT enabled
	settingsContent := `hub:
  enabled: false
`
	if err := os.WriteFile(filepath.Join(globalDir, "settings.yaml"), []byte(settingsContent), 0644); err != nil {
		t.Fatalf("Failed to write settings: %v", err)
	}

	t.Setenv("HOME", tmpHome)

	// Change to tmpHome so FindProjectRoot() doesn't find the real project
	origDir, _ := os.Getwd()
	if err := os.Chdir(tmpHome); err != nil {
		t.Fatalf("Failed to chdir: %v", err)
	}
	defer func() { _ = os.Chdir(origDir) }()

	hubCtx, err := EnsureHubReady("", EnsureHubReadyOptions{
		AutoConfirm: true,
	})
	if !errors.Is(err, ErrHubNotConfigured) {
		t.Fatalf("EnsureHubReady error = %v, want ErrHubNotConfigured", err)
	}
	if hubCtx != nil {
		t.Error("EnsureHubReady returned a hub context with an error")
	}
}

func TestEnsureHubReady_HubContextEnvVars(t *testing.T) {
	// When hub.enabled is NOT set in settings but SCION_HUB_ENDPOINT env var
	// is present (inside a hub-connected container), EnsureHubReady should
	// return a valid hub context via the env var detection path.

	projectID := "container-project-id"

	// Set up a mock hub server
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/healthz":
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	// Create a temp HOME with global .scion directory but NO hub.enabled
	tmpHome := t.TempDir()
	globalDir := filepath.Join(tmpHome, ".scion")
	if err := os.MkdirAll(globalDir, 0755); err != nil {
		t.Fatalf("Failed to create global dir: %v", err)
	}

	// Write minimal settings — hub.enabled is intentionally NOT set
	settingsContent := `runtime: docker
`
	if err := os.WriteFile(filepath.Join(globalDir, "settings.yaml"), []byte(settingsContent), 0644); err != nil {
		t.Fatalf("Failed to write settings: %v", err)
	}

	t.Setenv("HOME", tmpHome)
	// Simulate container env vars
	t.Setenv("SCION_HUB_ENDPOINT", server.URL)
	t.Setenv("SCION_HUB_URL", "")
	t.Setenv("SCION_PROJECT_ID", projectID)
	t.Setenv("SCION_AUTH_TOKEN", "test-agent-token")
	t.Setenv("SCION_DEV_TOKEN", "")

	// Change to tmpHome so FindProjectRoot() falls back to global
	origDir, _ := os.Getwd()
	if err := os.Chdir(tmpHome); err != nil {
		t.Fatalf("Failed to chdir: %v", err)
	}
	defer func() { _ = os.Chdir(origDir) }()

	hubCtx, err := EnsureHubReady("", EnsureHubReadyOptions{
		AutoConfirm: true,
	})
	if err != nil {
		t.Fatalf("EnsureHubReady returned error: %v", err)
	}
	if hubCtx == nil {
		t.Fatal("EnsureHubReady returned nil; expected hub context when SCION_HUB_ENDPOINT is set")
	}
	if hubCtx.Endpoint != server.URL {
		t.Errorf("Endpoint = %q, want %q", hubCtx.Endpoint, server.URL)
	}
	if hubCtx.ProjectID != projectID {
		t.Errorf("ProjectID = %q, want %q", hubCtx.ProjectID, projectID)
	}
}

func TestEnsureHubReady_HubContextSkipsSyncAndRegistration(t *testing.T) {
	// When running in hub context (container), EnsureHubReady should skip
	// project registration and sync checks. Verify that no registration or
	// sync API calls are made.

	projectID := "container-project-id-2"
	registrationCalled := false
	syncCalled := false

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/healthz":
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
		case r.URL.Path == "/api/v1/projects/"+projectID:
			// Project lookup — should not reach here in container context
			registrationCalled = true
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"id":   projectID,
				"name": "test-project",
			})
		case strings.Contains(r.URL.Path, "/agents"):
			syncCalled = true
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"agents":     []interface{}{},
				"serverTime": time.Now().UTC().Format(time.RFC3339Nano),
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	tmpHome := t.TempDir()
	globalDir := filepath.Join(tmpHome, ".scion")
	if err := os.MkdirAll(globalDir, 0755); err != nil {
		t.Fatalf("Failed to create global dir: %v", err)
	}

	// No hub.enabled in settings
	if err := os.WriteFile(filepath.Join(globalDir, "settings.yaml"), []byte("runtime: docker\n"), 0644); err != nil {
		t.Fatalf("Failed to write settings: %v", err)
	}

	t.Setenv("HOME", tmpHome)
	t.Setenv("SCION_HUB_ENDPOINT", server.URL)
	t.Setenv("SCION_HUB_URL", "")
	t.Setenv("SCION_PROJECT_ID", projectID)
	t.Setenv("SCION_AUTH_TOKEN", "test-agent-token")
	t.Setenv("SCION_DEV_TOKEN", "")

	origDir, _ := os.Getwd()
	if err := os.Chdir(tmpHome); err != nil {
		t.Fatalf("Failed to chdir: %v", err)
	}
	defer func() { _ = os.Chdir(origDir) }()

	hubCtx, err := EnsureHubReady("", EnsureHubReadyOptions{
		AutoConfirm: true,
	})
	if err != nil {
		t.Fatalf("EnsureHubReady returned error: %v", err)
	}
	if hubCtx == nil {
		t.Fatal("EnsureHubReady returned nil")
	}

	if registrationCalled {
		t.Error("Project registration API was called; should be skipped in hub context")
	}
	if syncCalled {
		t.Error("Sync API was called; should be skipped in hub context")
	}
}

func TestEnsureHubReady_HubContextProjectIDEnvPriority(t *testing.T) {
	// When a project id env var and settings.project_id both exist in hub
	// context, the env var should take priority. This is important for
	// template-sync agents that clone an external repo whose .scion/settings
	// contains the source repo's project_id.

	settingsProjectID := "settings-project-id-source"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/healthz":
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	tests := []struct {
		name      string
		projectID string
		want      string
	}{
		{name: "env set, wins over settings", projectID: "env-project-id-target", want: "env-project-id-target"},
		{name: "env unset, falls back to settings", projectID: "", want: settingsProjectID},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpHome := t.TempDir()
			// Create a project directory with .scion that has a project_id in settings
			projectDir := filepath.Join(tmpHome, "project")
			scionDir := filepath.Join(projectDir, ".scion")
			if err := os.MkdirAll(scionDir, 0755); err != nil {
				t.Fatalf("Failed to create scion dir: %v", err)
			}

			settingsContent := fmt.Sprintf("project_id: %s\nruntime: docker\n", settingsProjectID)
			if err := os.WriteFile(filepath.Join(scionDir, "settings.yaml"), []byte(settingsContent), 0644); err != nil {
				t.Fatalf("Failed to write settings: %v", err)
			}
			// Also write .scion/project-id: the loader applies this file after
			// the env provider, so it survives env overrides. Without it,
			// settings.ProjectID equals the env value and the ordering below
			// is untestable.
			if err := os.WriteFile(filepath.Join(scionDir, "project-id"), []byte(settingsProjectID), 0644); err != nil {
				t.Fatalf("Failed to write project-id: %v", err)
			}

			t.Setenv("HOME", tmpHome)
			t.Setenv("SCION_HUB_ENDPOINT", server.URL)
			t.Setenv("SCION_HUB_URL", "")
			// Unset (rather than set-to-empty) the var this test isn't
			// exercising, for hygiene: the .scion/project-id fixture above is
			// what actually makes settings.ProjectID resist the env var, so
			// this isn't load-bearing for the precedence check itself, but
			// leaving a var truly absent is clearer than leaving it empty.
			setOrUnsetEnv(t, "SCION_PROJECT_ID", tt.projectID)
			t.Setenv("SCION_AUTH_TOKEN", "test-agent-token")
			t.Setenv("SCION_DEV_TOKEN", "")

			origDir, _ := os.Getwd()
			if err := os.Chdir(projectDir); err != nil {
				t.Fatalf("Failed to chdir: %v", err)
			}
			defer func() { _ = os.Chdir(origDir) }()

			hubCtx, err := EnsureHubReady("", EnsureHubReadyOptions{
				AutoConfirm: true,
			})
			if err != nil {
				t.Fatalf("EnsureHubReady returned error: %v", err)
			}
			if hubCtx == nil {
				t.Fatal("EnsureHubReady returned nil")
			}
			if hubCtx.ProjectID != tt.want {
				t.Errorf("ProjectID = %q, want %q", hubCtx.ProjectID, tt.want)
			}
		})
	}
}

func TestProjectChoice_Constants(t *testing.T) {
	// Verify that the choice constants have expected values
	if ProjectChoiceCancel != 0 {
		t.Errorf("ProjectChoiceCancel should be 0, got %d", ProjectChoiceCancel)
	}
	if ProjectChoiceLink != 1 {
		t.Errorf("ProjectChoiceLink should be 1, got %d", ProjectChoiceLink)
	}
	if ProjectChoiceRegisterNew != 2 {
		t.Errorf("ProjectChoiceRegisterNew should be 2, got %d", ProjectChoiceRegisterNew)
	}
}

func TestCreateHubClient_UsesAgentTokenFromEnv(t *testing.T) {
	// Create a test server that checks for X-Scion-Agent-Token header
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		agentToken := r.Header.Get("X-Scion-Agent-Token")
		if agentToken != "test-agent-jwt" {
			t.Errorf("expected X-Scion-Agent-Token 'test-agent-jwt', got %q", agentToken)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		// Verify it does NOT use Bearer auth
		if auth := r.Header.Get("Authorization"); auth != "" {
			t.Errorf("expected no Authorization header when using agent token, got %q", auth)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
	}))
	defer server.Close()

	// Use a clean HOME so no token file interferes
	t.Setenv("HOME", t.TempDir())
	// Set SCION_AUTH_TOKEN env var
	t.Setenv("SCION_AUTH_TOKEN", "test-agent-jwt")
	// Clear any dev auth token so it doesn't interfere
	t.Setenv("SCION_DEV_TOKEN", "")

	settings := &config.Settings{}
	client, kind, err := createHubClient(settings, server.URL)
	if err != nil {
		t.Fatalf("createHubClient failed: %v", err)
	}
	if kind != CredentialKindAgentToken {
		t.Errorf("expected CredentialKindAgentToken, got %q", kind)
	}

	// Make a request to verify the agent token is used
	_, err = client.Health(context.Background())
	if err != nil {
		t.Fatalf("Health check failed: %v", err)
	}
}

func TestCreateHubClient_PrefersTokenFileOverEnv(t *testing.T) {
	// When a scion-token file exists, it should take precedence over SCION_AUTH_TOKEN env var.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		agentToken := r.Header.Get("X-Scion-Agent-Token")
		if agentToken != "file-token-value" {
			t.Errorf("expected X-Scion-Agent-Token 'file-token-value', got %q", agentToken)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
	}))
	defer server.Close()

	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	// Write a token file
	scionDir := filepath.Join(tmpHome, ".scion")
	_ = os.MkdirAll(scionDir, 0700)
	_ = os.WriteFile(filepath.Join(scionDir, "scion-token"), []byte("file-token-value"), 0600)
	// Set a different value in env
	t.Setenv("SCION_AUTH_TOKEN", "env-token-value")
	t.Setenv("SCION_DEV_TOKEN", "")

	settings := &config.Settings{}
	client, kind, err := createHubClient(settings, server.URL)
	if err != nil {
		t.Fatalf("createHubClient failed: %v", err)
	}
	if kind != CredentialKindAgentToken {
		t.Errorf("expected CredentialKindAgentToken, got %q", kind)
	}

	_, err = client.Health(context.Background())
	if err != nil {
		t.Fatalf("Health check failed: %v", err)
	}
}

// TestCreateHubClient_HubManagedAgentUsesRealTokenOnLocalhost is the
// createHubClient counterpart to
// cmd.TestGetAuthInfo_HubManagedAgentUsesRealTokenOnLocalhost: a hub-managed
// agent (SCION_AGENT_ID set) talking to a localhost Hub must authenticate
// with its own scion-token, not get silently swapped onto dev auth, even
// when a dev-token file is also present.
func TestCreateHubClient_HubManagedAgentUsesRealTokenOnLocalhost(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		agentToken := r.Header.Get("X-Scion-Agent-Token")
		if agentToken != "fresh-agent-jwt" {
			t.Errorf("expected X-Scion-Agent-Token 'fresh-agent-jwt', got %q", agentToken)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if auth := r.Header.Get("Authorization"); auth != "" {
			t.Errorf("expected no Authorization bearer header when the real agent token is used, got %q", auth)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
	}))
	defer server.Close()

	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	t.Setenv("SCION_AGENT_ID", "agent-uuid-123") // Hub-managed agent context.
	t.Setenv("SCION_AUTH_TOKEN", "")

	scionDir := filepath.Join(tmpHome, ".scion")
	_ = os.MkdirAll(scionDir, 0700)
	// Real per-agent token, freshly issued by the broker for this Hub.
	_ = os.WriteFile(filepath.Join(scionDir, "scion-token"), []byte("fresh-agent-jwt"), 0600)
	// A dev token also present — must not be preferred in this context.
	t.Setenv("SCION_DEV_TOKEN", "scion_dev_abc123")

	settings := &config.Settings{}
	client, kind, err := createHubClient(settings, server.URL)
	if err != nil {
		t.Fatalf("createHubClient failed: %v", err)
	}
	if kind != CredentialKindAgentToken {
		t.Errorf("expected CredentialKindAgentToken (the real per-agent token must win over the dev token present here), got %q", kind)
	}

	_, err = client.Health(context.Background())
	if err != nil {
		t.Fatalf("Health check failed: %v", err)
	}
}

// TestCreateHubClient_PrefersOAuthOverAgentToken sets BOTH an OAuth
// credential and an agent token and proves OAuth wins.
// credentials.GetAccessToken reads its store from a file under HOME, so a
// clean, test-local HOME plus credentials.Store makes OAuth directly
// testable here.
func TestCreateHubClient_PrefersOAuthOverAgentToken(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if auth := r.Header.Get("Authorization"); auth != "Bearer oauth-access-token" {
			t.Errorf("expected Authorization 'Bearer oauth-access-token', got %q", auth)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
	}))
	defer server.Close()

	// Clean HOME so no token file interferes, then store OAuth credentials
	// for this exact server URL (GetAccessToken is keyed by hub URL).
	t.Setenv("HOME", t.TempDir())
	if err := credentials.Store(server.URL, &credentials.TokenResponse{
		AccessToken: "oauth-access-token",
		ExpiresIn:   time.Hour,
	}); err != nil {
		t.Fatalf("credentials.Store failed: %v", err)
	}
	// Also set an agent token, to prove OAuth is preferred over it.
	t.Setenv("SCION_AUTH_TOKEN", "should-not-be-used")
	t.Setenv("SCION_DEV_TOKEN", "")

	settings := &config.Settings{}
	client, kind, err := createHubClient(settings, server.URL)
	if err != nil {
		t.Fatalf("createHubClient failed: %v", err)
	}
	if kind != CredentialKindOAuth {
		t.Errorf("expected CredentialKindOAuth, got %q", kind)
	}

	_, err = client.Health(context.Background())
	if err != nil {
		t.Fatalf("Health check failed: %v", err)
	}
}

func TestCreateHubClient_FallsBackToDevAuth(t *testing.T) {
	// When neither OAuth nor SCION_AUTH_TOKEN is set, should fall back to dev auth
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
	}))
	defer server.Close()

	// Use a clean HOME so no token file interferes
	t.Setenv("HOME", t.TempDir())
	// Clear both tokens
	t.Setenv("SCION_AUTH_TOKEN", "")
	t.Setenv("SCION_DEV_TOKEN", "dev-token-123")

	settings := &config.Settings{}
	client, kind, err := createHubClient(settings, server.URL)
	if err != nil {
		t.Fatalf("createHubClient failed: %v", err)
	}
	if kind != CredentialKindDevAuto {
		t.Errorf("expected CredentialKindDevAuto, got %q", kind)
	}

	// Verify client was created (dev auth resolves the token)
	if client == nil {
		t.Fatal("expected non-nil client")
	}
}

// TestCreateHubClient_UsesHubTokenFromEnv covers the SCION_HUB_TOKEN legacy
// bearer-token branch — no prior test in this file exercised it at all.
func TestCreateHubClient_UsesHubTokenFromEnv(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if auth := r.Header.Get("Authorization"); auth != "Bearer legacy-hub-token" {
			t.Errorf("expected Authorization 'Bearer legacy-hub-token', got %q", auth)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
	}))
	defer server.Close()

	// Clean HOME so no token file or OAuth store interferes; no agent token
	// either, so only the SCION_HUB_TOKEN branch can fire.
	t.Setenv("HOME", t.TempDir())
	t.Setenv("SCION_AUTH_TOKEN", "")
	t.Setenv("SCION_DEV_TOKEN", "")
	t.Setenv("SCION_HUB_TOKEN", "legacy-hub-token")

	settings := &config.Settings{}
	client, kind, err := createHubClient(settings, server.URL)
	if err != nil {
		t.Fatalf("createHubClient failed: %v", err)
	}
	if kind != CredentialKindHubToken {
		t.Errorf("expected CredentialKindHubToken, got %q", kind)
	}

	_, err = client.Health(context.Background())
	if err != nil {
		t.Fatalf("Health check failed: %v", err)
	}
}

func TestIsProjectRegistered_Found(t *testing.T) {
	projectID := "test-project-uuid-1234"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/projects/"+projectID {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{"id": projectID, "name": "my-project"})
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()

	client, err := createTestHubClient(server.URL)
	if err != nil {
		t.Fatalf("createTestHubClient failed: %v", err)
	}

	hubCtx := &HubContext{Client: client, ProjectID: projectID}
	registered, err := isProjectRegistered(context.Background(), hubCtx)
	if err != nil {
		t.Fatalf("isProjectRegistered returned error: %v", err)
	}
	if !registered {
		t.Error("expected project to be registered")
	}
}

func TestIsProjectRegistered_NotFound(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"error": map[string]string{
				"code":    "not_found",
				"message": "Project not found",
			},
		})
	}))
	defer server.Close()

	client, err := createTestHubClient(server.URL)
	if err != nil {
		t.Fatalf("createTestHubClient failed: %v", err)
	}

	hubCtx := &HubContext{Client: client, ProjectID: "nonexistent-id"}
	registered, err := isProjectRegistered(context.Background(), hubCtx)
	if err != nil {
		t.Fatalf("isProjectRegistered should not return error for 404, got: %v", err)
	}
	if registered {
		t.Error("expected project to NOT be registered")
	}
}

func TestIsProjectRegistered_NonNotFoundError(t *testing.T) {
	// A 500 error whose body happens to contain "not found" text should NOT
	// be treated as a 404. This tests the fix from string-based to type-based
	// error checking.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"error": map[string]string{
				"code":    "internal_error",
				"message": "database connection not found",
			},
		})
	}))
	defer server.Close()

	client, err := createTestHubClient(server.URL)
	if err != nil {
		t.Fatalf("createTestHubClient failed: %v", err)
	}

	hubCtx := &HubContext{Client: client, ProjectID: "some-id"}
	_, err = isProjectRegistered(context.Background(), hubCtx)
	if err == nil {
		t.Fatal("expected error for 500 response, got nil")
	}
}

func TestFindMatchingProjects_PromptFields(t *testing.T) {
	// A case-insensitive match can have a numbered slug assigned by the Hub.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/projects" || r.URL.Query().Get("name") != "test project" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"projects":[{"id":"test-id","name":"Test Project","slug":"test-project-2","gitRemote":"github.com/test/repo"}]}`))
	}))
	defer server.Close()

	client, err := createTestHubClient(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	matches, err := findMatchingProjects(t.Context(), &HubContext{Client: client}, "test project")
	if err != nil {
		t.Fatal(err)
	}
	want := ProjectMatch{ID: "test-id", Name: "Test Project", Slug: "test-project-2", GitRemote: "github.com/test/repo"}
	if len(matches) != 1 || matches[0] != want {
		t.Errorf("got %+v, want only %+v", matches, want)
	}
}

func TestFindProjectByID_Found(t *testing.T) {
	projectID := "exact-match-uuid-5678"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/projects/"+projectID {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{
				"id":   projectID,
				"name": "original-project-name",
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"error": map[string]string{"code": "not_found", "message": "not found"},
		})
	}))
	defer server.Close()

	client, err := createTestHubClient(server.URL)
	if err != nil {
		t.Fatalf("createTestHubClient failed: %v", err)
	}

	hubCtx := &HubContext{Client: client, ProjectID: projectID}
	project := findProjectByID(context.Background(), hubCtx)
	if project == nil {
		t.Fatal("expected to find project by ID, got nil")
	}
	if project.ID != projectID {
		t.Errorf("expected project ID %s, got %s", projectID, project.ID)
	}
	if project.Name != "original-project-name" {
		t.Errorf("expected project name 'original-project-name', got %s", project.Name)
	}
}

func TestFindProjectByID_NotFound(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"error": map[string]string{"code": "not_found", "message": "not found"},
		})
	}))
	defer server.Close()

	client, err := createTestHubClient(server.URL)
	if err != nil {
		t.Fatalf("createTestHubClient failed: %v", err)
	}

	hubCtx := &HubContext{Client: client, ProjectID: "nonexistent-uuid"}
	project := findProjectByID(context.Background(), hubCtx)
	if project != nil {
		t.Errorf("expected nil for non-existent project, got %+v", project)
	}
}

func createTestHubClient(baseURL string) (hubclient.Client, error) {
	return hubclient.New(baseURL)
}

func TestRFC3339Nano_BackwardCompatible(t *testing.T) {
	// Verify that RFC3339Nano can parse both old (RFC3339) and new (RFC3339Nano) formats
	tests := []struct {
		name  string
		input string
	}{
		{"RFC3339 format", "2025-06-15T10:30:00Z"},
		{"RFC3339Nano format", "2025-06-15T10:30:00.123456789Z"},
		{"RFC3339 with offset", "2025-06-15T10:30:00+00:00"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := time.Parse(time.RFC3339Nano, tt.input)
			if err != nil {
				t.Errorf("RFC3339Nano failed to parse %q: %v", tt.input, err)
			}
		})
	}
}

func TestWrapHubError_SuppressesHubCheckHintForAgents(t *testing.T) {
	baseErr := errors.New("hub connection refused")

	t.Run("standalone CLI includes the hub-check hint", func(t *testing.T) {
		clearHubCredentialEnv(t)
		got := wrapHubError("https://hub.example.com", baseErr)
		if got.Error() != "hub connection refused\n\nCheck the hub with 'scion hub status'." {
			t.Errorf("unexpected message for standalone CLI: %q", got)
		}
		if strings.Contains(got.Error(), "--no-hub") || strings.Contains(got.Error(), "local-only") {
			t.Errorf("hint must not suggest local-only mode, got: %s", got)
		}
	})

	t.Run("hub-managed agent omits the hint", func(t *testing.T) {
		clearHubCredentialEnv(t)
		t.Setenv("SCION_AGENT_ID", "agent-uuid-123")
		got := wrapHubError("https://hub.example.com", baseErr)
		if got.Error() != baseErr.Error() {
			t.Errorf("expected the bare error for a hub-managed agent, got: %s", got)
		}
		// The original error should still be present.
		if !errors.Is(got, baseErr) {
			t.Errorf("expected wrapped error to contain base error")
		}
	})
}

func TestHubCheckHint(t *testing.T) {
	const localHint = "Is the local server running? Check with 'scion server status'; start it with 'scion server start'."
	const remoteHint = "Check the hub with 'scion hub status'."
	tests := []struct {
		name     string
		endpoint string
		devToken string
		want     string
	}{
		{name: "local workstation endpoint", endpoint: "http://127.0.0.1:8080", devToken: "scion_dev_abc", want: localHint},
		{name: "loopback without dev token", endpoint: "http://127.0.0.1:8080", want: remoteHint},
		{name: "remote endpoint", endpoint: "https://hub.example.com", devToken: "scion_dev_abc", want: remoteHint},
		{name: "no endpoint", endpoint: "", devToken: "scion_dev_abc", want: remoteHint},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			clearHubCredentialEnv(t)
			t.Setenv("SCION_DEV_TOKEN", tc.devToken)
			if got := HubCheckHint(tc.endpoint); got != tc.want {
				t.Errorf("HubCheckHint(%q) = %q, want %q", tc.endpoint, got, tc.want)
			}
			want := "boom\n\n" + tc.want
			if tc.endpoint == "" {
				want = "boom" // no endpoint: no hint
			}
			got := wrapHubError(tc.endpoint, errors.New("boom"))
			if got.Error() != want {
				t.Errorf("wrapHubError(%q) = %q, want %q", tc.endpoint, got, want)
			}
		})
	}
}

// setupGlobalHubProject points HOME at a temporary global project with the
// given project ID, clears the hub and credential environment, and changes
// into HOME. The settings name the endpoint too, which EnsureHubReady does
// not read: callers pass it as EndpointOverride.
func setupGlobalHubProject(t *testing.T, projectID, endpoint string) {
	t.Helper()
	for _, e := range []string{"SCION_HUB_ENDPOINT", "SCION_HUB_URL", "SCION_PROJECT_ID", "SCION_AUTH_TOKEN", "SCION_HUB_TOKEN", "SCION_DEV_TOKEN", "SCION_DEV_TOKEN_FILE"} {
		setOrUnsetEnv(t, e, "")
	}
	tmpHome := t.TempDir()
	globalDir := filepath.Join(tmpHome, ".scion")
	if err := os.MkdirAll(globalDir, 0755); err != nil {
		t.Fatal(err)
	}
	settingsContent := fmt.Sprintf("project_id: %s\nhub:\n  enabled: true\n  endpoint: %s\n", projectID, endpoint)
	if err := os.WriteFile(filepath.Join(globalDir, "settings.yaml"), []byte(settingsContent), 0644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", tmpHome)
	t.Chdir(tmpHome)
}

// TestEnsureHubReady_ScopedTokenWithoutProjectRead covers a user access token
// that lacks project:read: the hub answers the project lookup with 404. The
// CLI must report the likely missing scope and must not list, link or
// register projects (ptone/scion#3319).
func TestEnsureHubReady_ScopedTokenWithoutProjectRead(t *testing.T) {
	projectID := "11111111-2222-3333-4444-555555555555"
	var projectGets, otherProjectCalls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/healthz":
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects/"+projectID:
			projectGets++
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"error": map[string]string{"code": "not_found", "message": "project not found"},
			})
		case strings.HasPrefix(r.URL.Path, "/api/v1/projects"):
			// List (name matching) or register: neither may happen.
			otherProjectCalls++
			w.WriteHeader(http.StatusForbidden)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	setupGlobalHubProject(t, projectID, server.URL)
	t.Setenv("SCION_HUB_TOKEN", "scion_pat_testtoken")

	// Auto-confirm on, as under --yes: the registration path would proceed
	// without asking, so only the scoped-token check can stop it.
	_, err := EnsureHubReady("", EnsureHubReadyOptions{AutoConfirm: true, EndpointOverride: server.URL})
	if !errors.Is(err, ErrScopedTokenProjectNotFound) {
		t.Fatalf("error = %v, want ErrScopedTokenProjectNotFound", err)
	}
	if !strings.Contains(err.Error(), "project:read") {
		t.Errorf("error should name the project:read scope, got: %v", err)
	}
	if projectGets == 0 {
		t.Error("expected the project lookup to reach the hub")
	}
	if otherProjectCalls != 0 {
		t.Errorf("expected no list or register calls after the 404, got %d", otherProjectCalls)
	}
}

// emptyProjectListHub serves a hub whose project list is always empty, as
// the hub answers a user access token without project:list. It counts
// project list calls.
func emptyProjectListHub(t *testing.T, lists *int) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/healthz":
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects":
			*lists++
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"projects": []interface{}{}, "totalCount": 0})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

// projectRefsMatchingNothing are the reference forms that resolve through
// the project list: a slug or name, and a git URL.
var projectRefsMatchingNothing = []struct{ name, ref, plain string }{
	{"slug", "wo-c-git", "project 'wo-c-git' not found on hub"},
	{"git URL", "https://github.com/x/y.git", "no project found for git URL 'https://github.com/x/y.git'"},
}

// TestEnsureHubReady_ScopedTokenProjectRefMatchesNothing covers a project
// reference (a slug or a git URL) that the hub's project list does not
// match under a user access token (ptone/scion#7068): the CLI names the
// likely missing project:read and project:list scopes instead of only
// reporting that the project was not found. The hub answers the same way
// whether or not the project exists, and so does the message.
func TestEnsureHubReady_ScopedTokenProjectRefMatchesNothing(t *testing.T) {
	for _, tc := range projectRefsMatchingNothing {
		t.Run(tc.name, func(t *testing.T) {
			var lists int
			server := emptyProjectListHub(t, &lists)
			setupGlobalHubProject(t, "11111111-2222-3333-4444-555555555555", server.URL)
			t.Setenv("SCION_HUB_TOKEN", "scion_pat_testtoken")

			_, err := EnsureHubReady(tc.ref, EnsureHubReadyOptions{EndpointOverride: server.URL})
			if !errors.Is(err, ErrScopedTokenProjectNotFound) {
				t.Fatalf("error = %v, want ErrScopedTokenProjectNotFound", err)
			}
			for _, want := range []string{"'" + tc.ref + "'", "project:read", "project:list", "project:manage does not include them"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error should contain %q, got: %v", want, err)
				}
			}
			if lists == 0 {
				t.Error("expected the project list lookup to reach the hub")
			}
		})
	}
}

// TestEnsureHubReady_SessionProjectRefMatchesNothing pins that a caller
// without a user access token keeps the plain not-found error, for each
// reference form.
func TestEnsureHubReady_SessionProjectRefMatchesNothing(t *testing.T) {
	for _, tc := range projectRefsMatchingNothing {
		t.Run(tc.name, func(t *testing.T) {
			var lists int
			server := emptyProjectListHub(t, &lists)
			setupGlobalHubProject(t, "11111111-2222-3333-4444-555555555555", server.URL)
			t.Setenv("SCION_HUB_TOKEN", "")
			t.Setenv("SCION_DEV_TOKEN", "test-dev-token")

			_, err := EnsureHubReady(tc.ref, EnsureHubReadyOptions{EndpointOverride: server.URL})
			var notFound *ProjectNotFoundError
			if !errors.As(err, &notFound) {
				t.Fatalf("error = %v, want *ProjectNotFoundError", err)
			}
			if err.Error() != tc.plain {
				t.Errorf("error = %q, want %q", err.Error(), tc.plain)
			}
			if errors.Is(err, ErrScopedTokenProjectNotFound) || strings.Contains(err.Error(), "project:list") {
				t.Errorf("a session caller must not get the scoped-token hint, got: %v", err)
			}
		})
	}
}

// TestEnsureHubReady_NonInteractiveAmbiguousProject covers the path commands
// such as list and start take: an unregistered project with several
// same-name matches on the Hub must error under --non-interactive instead
// of linking the first, and must not register anything (ptone/scion#3320).
func TestEnsureHubReady_NonInteractiveAmbiguousProject(t *testing.T) {
	projectID := "11111111-2222-3333-4444-555555555555"
	var registers int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/healthz":
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects":
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"projects": []interface{}{
					map[string]interface{}{"id": "hub-id-1", "name": "global", "slug": "global"},
					map[string]interface{}{"id": "hub-id-2", "name": "global", "slug": "global-2"},
				},
			})
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/api/v1/projects"):
			registers++
			w.WriteHeader(http.StatusForbidden)
		default:
			// Includes GET /api/v1/projects/<id>: not registered.
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"error": map[string]string{"code": "not_found", "message": "not found"},
			})
		}
	}))
	defer server.Close()

	setupGlobalHubProject(t, projectID, server.URL)
	t.Setenv("SCION_DEV_TOKEN", "test-dev-token")

	// --non-interactive implies --yes, so AutoConfirm is set as well.
	_, err := EnsureHubReady("", EnsureHubReadyOptions{AutoConfirm: true, NonInteractive: true, EndpointOverride: server.URL})
	if !errors.Is(err, ErrAmbiguousProject) {
		t.Fatalf("error = %v, want ErrAmbiguousProject", err)
	}
	if registers != 0 {
		t.Errorf("expected no register call, got %d", registers)
	}
}

// TestWrapHubError_Nil checks that a nil error stays nil, for every kind of
// endpoint and inside a hub-managed agent.
func TestWrapHubError_Nil(t *testing.T) {
	clearHubCredentialEnv(t)
	for _, ep := range []string{"", "https://hub.example.com", "http://127.0.0.1:8080"} {
		if got := wrapHubError(ep, nil); got != nil {
			t.Errorf("wrapHubError(%q, nil) = %v, want nil", ep, got)
		}
	}
	t.Setenv("SCION_AGENT_ID", "agent-uuid-123")
	if got := wrapHubError("https://hub.example.com", nil); got != nil {
		t.Errorf("wrapHubError in a hub-managed agent = %v, want nil", got)
	}
}
