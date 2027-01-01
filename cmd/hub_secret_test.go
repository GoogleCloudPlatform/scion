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
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/clitime"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// secretTestState captures and restores package-level vars for test isolation.
type secretTestState struct {
	home               string
	projectPath        string
	secretProjectScope string
	secretBrokerScope  string
	secretAgentScope   string
	secretScope        string
	outputJSONFlag     bool
	secretType         string
	secretTarget       string
	secretAllowProgeny bool
}

func saveSecretTestState() secretTestState {
	return secretTestState{
		home:               os.Getenv("HOME"),
		projectPath:        projectPath,
		secretProjectScope: secretProjectScope,
		secretBrokerScope:  secretBrokerScope,
		secretAgentScope:   secretAgentScope,
		secretScope:        secretScope,
		outputJSONFlag:     outputJSONFlag,
		secretType:         secretType,
		secretTarget:       secretTarget,
		secretAllowProgeny: secretAllowProgeny,
	}
}

func (s secretTestState) restore() {
	_ = os.Setenv("HOME", s.home)
	projectPath = s.projectPath
	secretProjectScope = s.secretProjectScope
	secretBrokerScope = s.secretBrokerScope
	secretAgentScope = s.secretAgentScope
	secretScope = s.secretScope
	outputJSONFlag = s.outputJSONFlag
	secretType = s.secretType
	secretTarget = s.secretTarget
	secretAllowProgeny = s.secretAllowProgeny
}

// setupSecretProject creates a project directory with settings pointing to the given hub endpoint.
func setupSecretProject(t *testing.T, home, endpoint string) string {
	t.Helper()
	projectDir := filepath.Join(home, "project", ".scion")
	require.NoError(t, os.MkdirAll(projectDir, 0755))

	settings := map[string]interface{}{
		"project_id": "test-project",
		"hub": map[string]interface{}{
			"enabled":  true,
			"endpoint": endpoint,
		},
	}
	data, err := json.Marshal(settings)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(projectDir, "settings.json"), data, 0644))

	// The CLI does not read hub.endpoint from settings: the hub is the
	// one selected for the invocation.
	useHubForTest(t, endpoint)
	return projectDir
}

// newSecretListMockServer creates a mock Hub server that handles secret list requests.
func newSecretListMockServer(t *testing.T, secrets []map[string]interface{}) *httptest.Server {
	t.Helper()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch {
		case r.URL.Path == "/healthz" && r.Method == http.MethodGet:
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"status": "ok"})

		case r.URL.Path == "/api/v1/secrets" && r.Method == http.MethodGet:
			scope := r.URL.Query().Get("scope")
			if scope == "" {
				scope = "user"
			}
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"secrets": secrets,
				"scope":   scope,
			})

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))

	return server
}

func TestHubSecretListCmd_Exists(t *testing.T) {
	// Verify the list subcommand is registered under hub secret.
	found := false
	for _, sub := range hubSecretCmd.Commands() {
		if sub.Use == "list" {
			found = true
			break
		}
	}
	assert.True(t, found, "hubSecretCmd should have a 'list' subcommand")
}

func TestHubSecretListCmd_Flags(t *testing.T) {
	// Verify required flags are present on the list command.
	assert.NotNil(t, hubSecretListCmd.Flags().Lookup("project"), "list command should have --project flag")
	assert.NotNil(t, hubSecretListCmd.Flags().Lookup("broker"), "list command should have --broker flag")
	assert.NotNil(t, hubSecretListCmd.InheritedFlags().Lookup("json"), "list command should inherit --json flag")
}

func TestHubSecretListCmd_NoArgs(t *testing.T) {
	// Verify the command accepts no arguments.
	assert.Equal(t, "list", hubSecretListCmd.Use)
}

func TestRunSecretList_WithResults(t *testing.T) {
	orig := saveSecretTestState()
	defer orig.restore()

	secrets := []map[string]interface{}{
		{"key": "API_KEY", "type": "environment", "scope": "user", "version": 1, "created": "2026-01-01T00:00:00Z", "updated": "2026-01-01T00:00:00Z"},
		{"key": "DB_PASSWORD", "type": "environment", "scope": "user", "version": 2, "created": "2026-01-01T00:00:00Z", "updated": "2026-01-02T00:00:00Z"},
	}

	server := newSecretListMockServer(t, secrets)
	defer server.Close()

	tmpHome := t.TempDir()
	_ = os.Setenv("HOME", tmpHome)
	t.Setenv("SCION_HUB_ENDPOINT", server.URL)

	projectDir := setupSecretProject(t, tmpHome, server.URL)
	projectPath = projectDir

	outputJSONFlag = false
	secretProjectScope = ""
	secretBrokerScope = ""

	err := runSecretList(hubSecretListCmd, nil)
	assert.NoError(t, err)
}

func TestRunSecretList_Empty(t *testing.T) {
	tests := []struct {
		name     string
		format   string
		jsonFlag bool
	}{
		{name: "table", format: ""},
		{name: "format json", format: "json"},
		{name: "json flag", jsonFlag: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			orig := saveSecretTestState()
			origFormat := outputFormat
			t.Cleanup(func() {
				orig.restore()
				outputFormat = origFormat
			})

			server := newSecretListMockServer(t, []map[string]interface{}{})
			t.Cleanup(server.Close)

			tmpHome := t.TempDir()
			t.Setenv("HOME", tmpHome)
			t.Setenv("SCION_HUB_ENDPOINT", server.URL)
			projectPath = setupSecretProject(t, tmpHome, server.URL)

			outputFormat = tt.format
			outputJSONFlag = tt.jsonFlag
			secretProjectScope = ""
			secretBrokerScope = ""
			secretScope = ""

			out := captureStdout(t, func() {
				require.NoError(t, runSecretList(hubSecretListCmd, nil))
			})

			if tt.format == "" && !tt.jsonFlag {
				assert.Equal(t, "No secrets found (scope: user)\n", out)
				return
			}

			var got map[string]json.RawMessage
			require.NoError(t, json.Unmarshal([]byte(out), &got), "output must be valid JSON: %q", out)
			assert.JSONEq(t, `"user"`, string(got["scope"]))
			assert.Equal(t, "[]", string(got["secrets"]), "empty list must encode as [], not null")
		})
	}
}

func TestResolveSecretScope_ScopeHub(t *testing.T) {
	orig := saveSecretTestState()
	defer orig.restore()

	testCmd := &cobra.Command{Use: "test"}
	testCmd.Flags().StringVar(&secretScope, "scope", "", "")
	testCmd.Flags().StringVar(&secretProjectScope, "project", "", "")
	testCmd.Flags().Lookup("project").NoOptDefVal = scopeInferSentinel
	testCmd.Flags().StringVar(&secretBrokerScope, "broker", "", "")
	testCmd.Flags().Lookup("broker").NoOptDefVal = scopeInferSentinel

	// Set --scope hub
	_ = testCmd.Flags().Set("scope", "hub")

	tmpHome := t.TempDir()
	_ = os.Setenv("HOME", tmpHome)
	projectDir := setupSecretProject(t, tmpHome, "http://localhost:9999")
	projectPath = projectDir

	settings, err := config.LoadSettings(projectDir)
	require.NoError(t, err)

	target, err := resolveSecretScope(testCmd, settings)
	assert.NoError(t, err)
	assert.Equal(t, "hub", target.scope)
	assert.Equal(t, "", target.id, "hub scope should return empty scopeID (server resolves it)")
}

func TestResolveSecretScope_UnlinkedProjectIDIsNotUsed(t *testing.T) {
	// A bare --project in a directory project that is not linked to a hub
	// is an error: its own project_id is not a hub project.
	orig := saveSecretTestState()
	defer orig.restore()

	testCmd := &cobra.Command{Use: "test"}
	testCmd.Flags().StringVar(&secretScope, "scope", "", "")
	testCmd.Flags().StringVar(&secretProjectScope, "project", "", "")
	testCmd.Flags().Lookup("project").NoOptDefVal = scopeInferSentinel
	testCmd.Flags().StringVar(&secretBrokerScope, "broker", "", "")
	testCmd.Flags().Lookup("broker").NoOptDefVal = scopeInferSentinel

	// Set --project without a value (triggers inference)
	_ = testCmd.Flags().Set("project", scopeInferSentinel)

	tmpHome := t.TempDir()
	_ = os.Setenv("HOME", tmpHome)
	// setupSecretProject sets project_id but NOT hub.projectId
	t.Setenv("SCION_HUB_PROJECT_ID", "")
	t.Setenv("SCION_PROJECT_ID", "")
	t.Setenv("SCION_HUB_ENDPOINT", "")
	t.Setenv("SCION_HUB_URL", "")
	projectDir := setupSecretProject(t, tmpHome, "http://localhost:9999")
	projectPath = ""
	t.Chdir(filepath.Dir(projectDir))

	settings, err := config.LoadSettings(projectDir)
	require.NoError(t, err)
	// Verify precondition: Hub.ProjectID is empty but ProjectID is set
	assert.Empty(t, settings.GetHubProjectID(), "hub project ID should be empty for this test")
	assert.NotEmpty(t, settings.ProjectID, "top-level project ID should be set")

	target, err := resolveSecretScope(testCmd, settings)
	require.Error(t, err, "a local project_id is never used for a project that is not linked to a hub")
	assert.Equal(t, hubScopeTarget{}, target)
	assert.Contains(t, err.Error(), "directory project project is not linked to a hub")
}

func TestResolveSecretScope_ScopeConflictsWithProject(t *testing.T) {
	orig := saveSecretTestState()
	defer orig.restore()

	testCmd := &cobra.Command{Use: "test"}
	testCmd.Flags().StringVar(&secretScope, "scope", "", "")
	testCmd.Flags().StringVar(&secretProjectScope, "project", "", "")
	testCmd.Flags().Lookup("project").NoOptDefVal = scopeInferSentinel
	testCmd.Flags().StringVar(&secretBrokerScope, "broker", "", "")
	testCmd.Flags().Lookup("broker").NoOptDefVal = scopeInferSentinel

	// Set both --scope and --project
	_ = testCmd.Flags().Set("scope", "hub")
	_ = testCmd.Flags().Set("project", "some-project")

	tmpHome := t.TempDir()
	_ = os.Setenv("HOME", tmpHome)
	projectDir := setupSecretProject(t, tmpHome, "http://localhost:9999")
	projectPath = projectDir

	settings, err := config.LoadSettings(projectDir)
	require.NoError(t, err)

	_, err = resolveSecretScope(testCmd, settings)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "cannot specify more than one")
}

func TestResolveSecretScope_ScopeConflictsWithBroker(t *testing.T) {
	orig := saveSecretTestState()
	defer orig.restore()

	testCmd := &cobra.Command{Use: "test"}
	testCmd.Flags().StringVar(&secretScope, "scope", "", "")
	testCmd.Flags().StringVar(&secretProjectScope, "project", "", "")
	testCmd.Flags().Lookup("project").NoOptDefVal = scopeInferSentinel
	testCmd.Flags().StringVar(&secretBrokerScope, "broker", "", "")
	testCmd.Flags().Lookup("broker").NoOptDefVal = scopeInferSentinel

	// Set both --scope and --broker
	_ = testCmd.Flags().Set("scope", "hub")
	_ = testCmd.Flags().Set("broker", "some-broker")

	tmpHome := t.TempDir()
	_ = os.Setenv("HOME", tmpHome)
	projectDir := setupSecretProject(t, tmpHome, "http://localhost:9999")
	projectPath = projectDir

	settings, err := config.LoadSettings(projectDir)
	require.NoError(t, err)

	_, err = resolveSecretScope(testCmd, settings)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "cannot specify more than one")
}

// newSecretSetMockServer creates a mock Hub server that captures secret set request bodies.
func newSecretSetMockServer(t *testing.T, captured *map[string]interface{}) *httptest.Server {
	t.Helper()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch {
		case r.URL.Path == "/healthz" && r.Method == http.MethodGet:
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"status": "ok"})

		case r.Method == http.MethodPut && len(r.URL.Path) > len("/api/v1/secrets/"):
			// Capture the request body
			var body map[string]interface{}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("failed to decode request body: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			*captured = body

			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"secret":  map[string]interface{}{"key": "TEST_KEY", "scope": "user", "type": "environment", "version": 1, "created": "2026-01-01T00:00:00Z", "updated": "2026-01-01T00:00:00Z"},
				"created": true,
			})

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))

	return server
}

func TestRunSecretSet_PlaintextSendsEncodingRaw(t *testing.T) {
	orig := saveSecretTestState()
	defer orig.restore()

	var captured map[string]interface{}
	server := newSecretSetMockServer(t, &captured)
	defer server.Close()

	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	t.Setenv("SCION_HUB_ENDPOINT", server.URL)

	projectDir := setupSecretProject(t, tmpHome, server.URL)
	projectPath = projectDir

	secretProjectScope = ""
	secretBrokerScope = ""
	secretScope = ""
	secretType = ""
	secretTarget = ""
	secretAllowProgeny = false

	err := runSecretSet(hubSecretSetCmd, []string{"API_KEY", "sk-abc123"})
	require.NoError(t, err)

	// Plaintext value must include encoding: "raw"
	assert.Equal(t, "raw", captured["encoding"], "plaintext values should send encoding=raw")
	assert.Equal(t, "sk-abc123", captured["value"], "value should be the plaintext input")
}

func TestRunSecretSet_FileSendsNoEncoding(t *testing.T) {
	orig := saveSecretTestState()
	defer orig.restore()

	var captured map[string]interface{}
	server := newSecretSetMockServer(t, &captured)
	defer server.Close()

	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	t.Setenv("SCION_HUB_ENDPOINT", server.URL)

	projectDir := setupSecretProject(t, tmpHome, server.URL)
	projectPath = projectDir

	secretProjectScope = ""
	secretBrokerScope = ""
	secretScope = ""
	secretType = ""
	secretTarget = ""
	secretAllowProgeny = false

	// Create a temp file to read via @file syntax
	tmpFile := filepath.Join(tmpHome, "secret.txt")
	require.NoError(t, os.WriteFile(tmpFile, []byte("file-contents"), 0644))

	err := runSecretSet(hubSecretSetCmd, []string{"TLS_CERT", "@" + tmpFile})
	require.NoError(t, err)

	// @file values are base64-encoded by the CLI; encoding field should be absent
	_, hasEncoding := captured["encoding"]
	assert.False(t, hasEncoding, "@file values should not send encoding field")

	// Verify the value is the base64-encoded form of "file-contents"
	assert.Equal(t, "ZmlsZS1jb250ZW50cw==", captured["value"], "@file value should be base64-encoded")
}

func TestHubSecretListCmd_ScopeFlag(t *testing.T) {
	// Verify the --scope flag is registered on all secret subcommands.
	for _, cmd := range []*cobra.Command{hubSecretSetCmd, hubSecretGetCmd, hubSecretListCmd, hubSecretClearCmd} {
		f := cmd.Flags().Lookup("scope")
		assert.NotNil(t, f, "%s command should have --scope flag", cmd.Use)
	}
}

// secretListFixture includes a "value" field to confirm the CLI never
// echoes it, even if a Hub response were to carry one.
func secretListFixture() []map[string]interface{} {
	return []map[string]interface{}{
		{"id": "id-1", "key": "API_KEY", "type": "environment", "scope": "user", "scopeId": "u1", "description": "desc", "createdBy": "alice", "value": "do-not-print", "allowProgeny": true, "version": 3, "created": "2026-01-01T00:00:00Z", "updated": "2026-01-02T03:04:05Z"},
		{"key": "CONFIG", "type": "", "scope": "user", "version": 1, "created": "2026-01-01T00:00:00Z", "updated": "2026-01-01T00:00:00Z"},
	}
}

func setupSecretListTest(t *testing.T) {
	t.Helper()
	orig := saveSecretTestState()
	origFormat := outputFormat
	t.Cleanup(func() {
		orig.restore()
		outputFormat = origFormat
	})

	server := newSecretListMockServer(t, secretListFixture())
	t.Cleanup(server.Close)

	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	t.Setenv("SCION_HUB_ENDPOINT", server.URL)
	projectPath = setupSecretProject(t, tmpHome, server.URL)

	outputJSONFlag = false
	secretProjectScope = ""
	secretBrokerScope = ""
	secretScope = ""
}

func assertSecretListJSON(t *testing.T, out string) {
	t.Helper()
	assert.NotContains(t, out, "do-not-print")
	assert.NotContains(t, out, "Secrets (scope:", "JSON output must not include the table")

	var got map[string]interface{}
	require.NoError(t, json.Unmarshal([]byte(out), &got), "output must be valid JSON: %q", out)
	assert.Equal(t, "user", got["scope"])

	items, ok := got["secrets"].([]interface{})
	require.True(t, ok, "secrets must be an array")
	require.Len(t, items, 2)

	first := items[0].(map[string]interface{})
	assert.ElementsMatch(t, []string{"key", "state", "type", "allowProgeny", "version", "updated"}, mapKeys(first))
	assert.Equal(t, "approved", first["state"])
	assert.Equal(t, "API_KEY", first["key"])
	assert.Equal(t, "environment", first["type"])
	assert.Equal(t, true, first["allowProgeny"])
	assert.Equal(t, float64(3), first["version"])
	assert.Equal(t, "2026-01-02T03:04:05Z", first["updated"])

	second := items[1].(map[string]interface{})
	assert.Equal(t, "environment", second["type"], "empty type defaults to environment, as in the table")
	assert.Equal(t, false, second["allowProgeny"])
}

func mapKeys(m map[string]interface{}) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}

func TestRunSecretList_FormatJSON(t *testing.T) {
	setupSecretListTest(t)
	outputFormat = "json"

	out := captureStdout(t, func() {
		require.NoError(t, runSecretList(hubSecretListCmd, nil))
	})
	assertSecretListJSON(t, out)
}

func TestRunSecretList_JSONFlagMetadataOnly(t *testing.T) {
	setupSecretListTest(t)
	outputJSONFlag = true

	out := captureStdout(t, func() {
		require.NoError(t, runSecretList(hubSecretListCmd, nil))
	})
	assertSecretListJSON(t, out)
}

// TestRunSecretList_TableOutput: the user-scope table has a STATE column;
// a Hub that answers without the merged list shows every secret approved.
func TestRunSecretList_TableOutput(t *testing.T) {
	setupSecretListTest(t)
	outputFormat = ""

	out := captureStdout(t, func() {
		require.NoError(t, runSecretList(hubSecretListCmd, nil))
	})

	updated1 := clitime.Format(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), clitime.Full)
	updated2 := clitime.Format(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), clitime.Full)
	want := "Secrets (scope: user):\n" +
		fmt.Sprintf("%-30s  %-8s  %-12s  %-8s  %-8s  %s\n", "KEY", "STATE", "TYPE", "PROGENY", "VERSION", "UPDATED") +
		fmt.Sprintf("%-30s  %-8s  %-12s  %-8s  %-8s  %s\n", "------------------------------", "--------", "------------", "--------", "--------", "-----------------------") +
		fmt.Sprintf("%-30s  %-8s  %-12s  %-8s  %-8s  %s\n", "API_KEY", "approved", "environment", "✓", "v3", updated1) +
		fmt.Sprintf("%-30s  %-8s  %-12s  %-8s  %-8s  %s\n", "CONFIG", "approved", "environment", "-", "v1", updated2)
	assert.Equal(t, want, out)
	assert.NotContains(t, out, "do-not-print")
}

func newHubSecretSetTestCmd() *cobra.Command {
	c := &cobra.Command{Use: "set"}
	c.Flags().StringVar(&secretScope, "scope", "", "")
	c.Flags().StringVar(&secretProjectScope, "project", "", "")
	c.Flags().Lookup("project").NoOptDefVal = scopeInferSentinel
	c.Flags().StringVar(&secretBrokerScope, "broker", "", "")
	c.Flags().Lookup("broker").NoOptDefVal = scopeInferSentinel
	c.Flags().StringVar(&secretAgentScope, "agent", "", "")
	c.Flags().StringVar(&secretType, "type", "", "")
	c.Flags().StringVar(&secretTarget, "target", "", "")
	c.Flags().BoolVar(&secretAllowProgeny, "allow-progeny", false, "")
	return c
}

func newHubSecretUpdateTestCmd() *cobra.Command {
	c := &cobra.Command{Use: "update"}
	c.Flags().StringVar(&secretScope, "scope", "", "")
	c.Flags().StringVar(&secretProjectScope, "project", "", "")
	c.Flags().Lookup("project").NoOptDefVal = scopeInferSentinel
	c.Flags().StringVar(&secretBrokerScope, "broker", "", "")
	c.Flags().Lookup("broker").NoOptDefVal = scopeInferSentinel
	c.Flags().StringVar(&secretAgentScope, "agent", "", "")
	c.Flags().StringP("description", "d", "", "")
	c.Flags().String("injection-mode", "", "")
	c.Flags().String("type", "", "")
	c.Flags().String("target", "", "")
	c.Flags().Bool("allow-progeny", false, "")
	c.Flags().Bool("allow-auth-refresh", false, "")
	return c
}

func TestHubSecretSet_TypeAndOnDemandValidation(t *testing.T) {
	tests := []struct {
		name    string
		flags   map[string]string
		wantErr string
	}{
		{
			name:    "variable type rejected naming on_demand",
			flags:   map[string]string{"type": "variable"},
			wantErr: "on_demand",
		},
		{
			name:    "unknown type rejected",
			flags:   map[string]string{"type": "bogus"},
			wantErr: "environment, file, on_demand",
		},
		{
			name:    "on_demand rejected at hub scope",
			flags:   map[string]string{"type": "on_demand", "scope": "hub"},
			wantErr: "only supported at project and agent scope",
		},
		{
			name:    "on_demand rejected at user scope",
			flags:   map[string]string{"type": "on_demand", "scope": "user"},
			wantErr: "only supported at project and agent scope",
		},
		{
			name:    "on_demand rejected at default user scope",
			flags:   map[string]string{"type": "on_demand"},
			wantErr: "only supported at project and agent scope",
		},
		{
			name:    "on_demand rejected at broker scope",
			flags:   map[string]string{"type": "on_demand", "broker": "b1"},
			wantErr: "only supported at project and agent scope",
		},
		{
			name:    "on_demand rejected with target",
			flags:   map[string]string{"type": "on_demand", "project": "p1", "target": "OTHER"},
			wantErr: "--target cannot be used with --type on_demand",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			orig := saveSecretTestState()
			defer orig.restore()
			secretScope = ""
			secretProjectScope = ""
			secretBrokerScope = ""
			secretAgentScope = ""
			secretType = ""
			secretTarget = ""
			secretAllowProgeny = false

			c := newHubSecretSetTestCmd()
			for k, v := range tt.flags {
				require.NoError(t, c.Flags().Set(k, v))
			}

			err := runSecretSet(c, []string{"MY_KEY", "my-val"})
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}

	t.Run("on_demand accepted at project scope", func(t *testing.T) {
		orig := saveSecretTestState()
		defer orig.restore()

		var captured map[string]interface{}
		projectID := "11111111-1111-1111-1111-111111111111"
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.URL.Path == "/healthz" && r.Method == http.MethodGet:
				_ = json.NewEncoder(w).Encode(map[string]interface{}{"status": "ok"})
			case r.URL.Path == "/api/v1/projects/"+projectID && r.Method == http.MethodGet:
				_ = json.NewEncoder(w).Encode(map[string]interface{}{"id": projectID, "name": "test-project"})
			case r.Method == http.MethodPut && len(r.URL.Path) > len("/api/v1/secrets/"):
				var body map[string]interface{}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Errorf("failed to decode request body: %v", err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				captured = body
				_ = json.NewEncoder(w).Encode(map[string]interface{}{
					"secret":  map[string]interface{}{"key": "MY_KEY", "scope": "project", "type": "on_demand", "version": 1, "created": "2026-01-01T00:00:00Z", "updated": "2026-01-01T00:00:00Z"},
					"created": true,
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer server.Close()

		tmpHome := t.TempDir()
		t.Setenv("HOME", tmpHome)
		t.Setenv("SCION_HUB_ENDPOINT", server.URL)
		projectPath = setupSecretProject(t, tmpHome, server.URL)

		secretScope = ""
		secretProjectScope = ""
		secretBrokerScope = ""
		secretAgentScope = ""
		secretType = ""
		secretTarget = ""
		secretAllowProgeny = false

		c := newHubSecretSetTestCmd()
		require.NoError(t, c.Flags().Set("type", "on_demand"))
		require.NoError(t, c.Flags().Set("project", projectID))

		err := runSecretSet(c, []string{"MY_KEY", "my-val"})
		require.NoError(t, err)
		assert.Equal(t, "on_demand", captured["type"])
		assert.Equal(t, "project", captured["scope"])
		assert.Empty(t, captured["target"])
	})
}

func TestHubSecretUpdateArgs_TypeAndOnDemandValidation(t *testing.T) {
	tests := []struct {
		name    string
		flags   map[string]string
		wantErr string
	}{
		{
			name:    "variable type rejected naming on_demand",
			flags:   map[string]string{"type": "variable", "project": "p1"},
			wantErr: "on_demand",
		},
		{
			name:    "unknown type rejected",
			flags:   map[string]string{"type": "bogus", "project": "p1"},
			wantErr: "environment, file, on_demand",
		},
		{
			name:    "on_demand rejected with injection-mode always",
			flags:   map[string]string{"type": "on_demand", "project": "p1", "injection-mode": "always"},
			wantErr: "--injection-mode cannot be used with --type on_demand",
		},
		{
			name:    "on_demand rejected with injection-mode as_needed",
			flags:   map[string]string{"type": "on_demand", "project": "p1", "injection-mode": "as_needed"},
			wantErr: "--injection-mode cannot be used with --type on_demand",
		},
		{
			name:    "on_demand rejected with target",
			flags:   map[string]string{"type": "on_demand", "project": "p1", "target": "OTHER"},
			wantErr: "--target cannot be used with --type on_demand",
		},
		{
			name:    "on_demand rejected at hub scope",
			flags:   map[string]string{"type": "on_demand", "scope": "hub"},
			wantErr: "only supported at project and agent scope",
		},
		{
			name:    "on_demand rejected at user scope",
			flags:   map[string]string{"type": "on_demand", "scope": "user"},
			wantErr: "only supported at project and agent scope",
		},
		{
			name:    "on_demand rejected at default user scope",
			flags:   map[string]string{"type": "on_demand"},
			wantErr: "only supported at project and agent scope",
		},
		{
			name:    "on_demand rejected at broker scope",
			flags:   map[string]string{"type": "on_demand", "broker": "b1"},
			wantErr: "only supported at project and agent scope",
		},
		{
			name:  "on_demand accepted at project scope",
			flags: map[string]string{"type": "on_demand", "project": "p1"},
		},
		{
			name:  "on_demand accepted at agent scope",
			flags: map[string]string{"type": "on_demand", "agent": "my-agent"},
		},
		{
			name:  "environment accepted",
			flags: map[string]string{"type": "environment"},
		},
		{
			name:  "file accepted",
			flags: map[string]string{"type": "file"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			orig := saveSecretTestState()
			defer orig.restore()
			secretScope = ""
			secretProjectScope = ""
			secretBrokerScope = ""
			secretAgentScope = ""

			c := newHubSecretUpdateTestCmd()
			for k, v := range tt.flags {
				require.NoError(t, c.Flags().Set(k, v))
			}

			err := secretUpdateArgs(c, []string{"MY_KEY"})
			if tt.wantErr == "" {
				assert.NoError(t, err)
			} else {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
			}
		})
	}
}

func TestHubSecretCmds_FlagUsagesClean(t *testing.T) {
	for _, cmd := range []*cobra.Command{hubSecretSetCmd, hubSecretGetCmd, hubSecretListCmd, hubSecretClearCmd, hubSecretUpdateCmd} {
		t.Run(cmd.Name(), func(t *testing.T) {
			usages := cmd.Flags().FlagUsages()
			assert.NotContains(t, usages, "\x00", "FlagUsages must not contain NUL bytes")
			assert.Contains(t, usages, `--project string[="<inferred>"]`)
			assert.Contains(t, usages, `--broker string[="<inferred>"]`)
			assert.Contains(t, usages, `--scope string`)
		})
	}
}

func TestHubSecretFlagParsing_BareAndExplicit(t *testing.T) {
	settings := &config.Settings{
		Hub: &config.HubClientConfig{
			ProjectID: "proj-inferred-id",
			BrokerID:  "broker-inferred-id",
		},
	}

	makeCmd := func(args ...string) (*cobra.Command, error) {
		secretScope = ""
		secretProjectScope = ""
		secretBrokerScope = ""
		secretAgentScope = ""
		c := newHubSecretSetTestCmd()
		return c, c.ParseFlags(args)
	}

	t.Run("omitted defaults to user scope", func(t *testing.T) {
		orig := saveSecretTestState()
		defer orig.restore()
		c, err := makeCmd()
		require.NoError(t, err)
		target, err := resolveSecretScope(c, settings)
		require.NoError(t, err)
		assert.Equal(t, "user", target.scope)
		assert.Empty(t, target.id)
	})

	t.Run("bare --project infers project from settings", func(t *testing.T) {
		orig := saveSecretTestState()
		defer orig.restore()
		t.Chdir(t.TempDir())
		projectPath = ""
		c, err := makeCmd("--project")
		require.NoError(t, err)
		target, err := resolveSecretScope(c, settings)
		require.NoError(t, err)
		assert.Equal(t, "project", target.scope)
		assert.Equal(t, "proj-inferred-id", target.id)
	})

	t.Run("explicit --project=value uses provided value", func(t *testing.T) {
		orig := saveSecretTestState()
		defer orig.restore()
		c, err := makeCmd("--project=my-project")
		require.NoError(t, err)
		target, err := resolveSecretScope(c, settings)
		require.NoError(t, err)
		assert.Equal(t, "project", target.scope)
		assert.Equal(t, "my-project", target.id)
	})

	t.Run("bare --broker infers broker from settings", func(t *testing.T) {
		orig := saveSecretTestState()
		defer orig.restore()
		c, err := makeCmd("--broker")
		require.NoError(t, err)
		target, err := resolveSecretScope(c, settings)
		require.NoError(t, err)
		assert.Equal(t, "runtime_broker", target.scope)
		assert.Equal(t, "broker-inferred-id", target.id)
	})

	t.Run("explicit --broker=value uses provided value", func(t *testing.T) {
		orig := saveSecretTestState()
		defer orig.restore()
		c, err := makeCmd("--broker=my-broker")
		require.NoError(t, err)
		target, err := resolveSecretScope(c, settings)
		require.NoError(t, err)
		assert.Equal(t, "runtime_broker", target.scope)
		assert.Equal(t, "my-broker", target.id)
	})
}
