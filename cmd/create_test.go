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
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCreateCmd_HarnessFlagDefaultsToEmpty(t *testing.T) {
	// Regression test: the --harness flag on createCmd must default to ""
	// (not "h"). Previously StringVar was called with "h" as the default
	// value instead of the empty string, causing harnessConfigFlag to be
	// non-empty even when neither --harness nor --harness-config was passed.
	f := createCmd.Flags().Lookup("harness")
	require.NotNil(t, f, "--harness flag must be registered on createCmd")
	assert.Equal(t, "", f.DefValue, "--harness default value must be empty string")
}

// TestCreateOutput_SaysNotStarted checks that every scion create output says
// the agent was provisioned but not started and names the command that
// starts it.
func TestCreateOutput_SaysNotStarted(t *testing.T) {
	const name = "my-agent"
	const startCmd = "scion start my-agent"
	const qualifiedCmd = "scion start my-agent --project my-proj"

	t.Run("hint without project slug", func(t *testing.T) {
		hint := createNotStartedHint(name, "")
		assert.Contains(t, hint, "not started")
		assert.Contains(t, hint, startCmd)
		assert.NotContains(t, hint, "--project")
	})

	t.Run("hint with project slug", func(t *testing.T) {
		hint := createNotStartedHint(name, "my-proj")
		assert.Contains(t, hint, "not started")
		assert.Contains(t, hint, qualifiedCmd)
	})

	t.Run("hub json details", func(t *testing.T) {
		details := map[string]interface{}{"phase": "created"}
		addCreateNotStartedDetails(details, name, "my-proj", true)
		assert.Equal(t, false, details["started"])
		assert.Equal(t, true, details["provisioned"])
		assert.Equal(t, qualifiedCmd, details["startCommand"])
		assert.Equal(t, "created", details["phase"], "existing details are kept")
	})
}

// TestCreateOutput_Hub checks the text and JSON results of a create through a
// Hub, with and without a provisioning failure warning, structured provisioned
// flag (ptone/scion#2876), and project-qualified start hint (ptone/scion#3083).
func TestCreateOutput_Hub(t *testing.T) {
	const name = "my-agent"
	const startCmd = "scion start my-agent"
	const projectSlug = "my-proj"
	const qualifiedCmd = "scion start my-agent --project my-proj"
	agent := &hubclient.Agent{Slug: name, Phase: "created", RuntimeBrokerName: "broker-a"}
	agentWithSlug := &hubclient.Agent{Slug: name, Phase: "created", ProjectSlug: projectSlug, RuntimeBrokerName: "broker-a"}
	provisionWarning := api.ProvisionFailedWarningPrefix + "connection refused"
	boolPtr := func(v bool) *bool { return &v }

	t.Run("text provisioned", func(t *testing.T) {
		var buf bytes.Buffer
		writeHubCreateText(&buf, name, &hubclient.CreateAgentResponse{
			Agent:       agent,
			Provisioned: boolPtr(true),
			Warnings:    []string{"some other warning"},
		}, "/p/agents/my-agent", "")
		out := buf.String()
		assert.Contains(t, out, "Agent 'my-agent' created via Hub on broker broker-a.")
		assert.Contains(t, out, "Agent directory: /p/agents/my-agent")
		lines := strings.Split(strings.TrimSpace(out), "\n")
		require.GreaterOrEqual(t, len(lines), 2)
		assert.Equal(t, "Warning: some other warning", lines[len(lines)-2])
		assert.Equal(t, createNotStartedHint(name, ""), lines[len(lines)-1], "the hint comes last, after the warnings")
	})

	t.Run("text provisioned with project slug from response", func(t *testing.T) {
		var buf bytes.Buffer
		writeHubCreateText(&buf, name, &hubclient.CreateAgentResponse{
			Agent:       agentWithSlug,
			Provisioned: boolPtr(true),
		}, "", "fallback-slug")
		lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
		assert.Equal(t, createNotStartedHint(name, projectSlug), lines[len(lines)-1])
		assert.Contains(t, lines[len(lines)-1], qualifiedCmd)
	})

	t.Run("text provisioned with fallback project slug", func(t *testing.T) {
		var buf bytes.Buffer
		writeHubCreateText(&buf, name, &hubclient.CreateAgentResponse{
			Agent:       agent,
			Provisioned: boolPtr(true),
		}, "", projectSlug)
		lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
		assert.Equal(t, createNotStartedHint(name, projectSlug), lines[len(lines)-1])
	})

	t.Run("text not provisioned via structured flag without prefix warning", func(t *testing.T) {
		var buf bytes.Buffer
		writeHubCreateText(&buf, name, &hubclient.CreateAgentResponse{
			Agent:       agentWithSlug,
			Provisioned: boolPtr(false),
			Warnings:    []string{"broker unreachable"},
		}, "", "")
		out := buf.String()
		assert.NotContains(t, out, "is provisioned")
		assert.NotContains(t, out, "Agent directory:")
		lines := strings.Split(strings.TrimSpace(out), "\n")
		assert.Equal(t, "Warning: broker unreachable", lines[len(lines)-2])
		assert.Equal(t, createNotProvisionedHint(name, projectSlug), lines[len(lines)-1])
		assert.Contains(t, lines[len(lines)-1], qualifiedCmd)
	})

	t.Run("text structured provisioned true takes precedence over warning prefix", func(t *testing.T) {
		var buf bytes.Buffer
		writeHubCreateText(&buf, name, &hubclient.CreateAgentResponse{
			Agent:       agent,
			Provisioned: boolPtr(true),
			Warnings:    []string{provisionWarning},
		}, "", "")
		lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
		assert.Equal(t, createNotStartedHint(name, ""), lines[len(lines)-1])
	})

	t.Run("text not provisioned fallback for older hub omitting provisioned", func(t *testing.T) {
		var buf bytes.Buffer
		writeHubCreateText(&buf, name, &hubclient.CreateAgentResponse{
			Agent:    agent,
			Warnings: []string{provisionWarning},
		}, "", "")
		out := buf.String()
		assert.NotContains(t, out, "is provisioned")
		assert.NotContains(t, out, "Agent directory:")
		lines := strings.Split(strings.TrimSpace(out), "\n")
		assert.Equal(t, "Warning: "+provisionWarning, lines[len(lines)-2])
		assert.Equal(t, createNotProvisionedHint(name, ""), lines[len(lines)-1])
		assert.Contains(t, lines[len(lines)-1], startCmd)
	})

	t.Run("text without agent", func(t *testing.T) {
		var buf bytes.Buffer
		writeHubCreateText(&buf, name, &hubclient.CreateAgentResponse{}, "", "")
		assert.Equal(t, "Agent 'my-agent' created via Hub.\n"+createNotStartedHint(name, "")+"\n", buf.String())
	})

	t.Run("json provisioned with project slug", func(t *testing.T) {
		r := hubCreateResult(name, &hubclient.CreateAgentResponse{Agent: agentWithSlug, Provisioned: boolPtr(true)}, "")
		assert.Contains(t, r.Message, "is provisioned but not started")
		assert.Contains(t, r.Message, qualifiedCmd)
		assert.Equal(t, false, r.Details["started"])
		assert.Equal(t, true, r.Details["provisioned"])
		assert.Equal(t, qualifiedCmd, r.Details["startCommand"])
		assert.Equal(t, name, r.Details["slug"])
		assert.Equal(t, "broker-a", r.Details["runtimeBrokerName"])
	})

	t.Run("json provisioned without project slug", func(t *testing.T) {
		r := hubCreateResult(name, &hubclient.CreateAgentResponse{Agent: agent}, "")
		assert.Contains(t, r.Message, "is provisioned but not started")
		assert.Equal(t, false, r.Details["started"])
		assert.Equal(t, true, r.Details["provisioned"])
		assert.Equal(t, startCmd, r.Details["startCommand"])
	})

	t.Run("json not provisioned via structured flag", func(t *testing.T) {
		r := hubCreateResult(name, &hubclient.CreateAgentResponse{
			Agent:       agentWithSlug,
			Provisioned: boolPtr(false),
			Warnings:    []string{"custom broker warning"},
		}, "")
		assert.NotContains(t, r.Message, "is provisioned")
		assert.Contains(t, r.Message, "not fully provisioned")
		assert.Equal(t, false, r.Details["provisioned"])
		assert.Equal(t, qualifiedCmd, r.Details["startCommand"])
		assert.Equal(t, []string{"custom broker warning"}, r.Warnings)
	})

	t.Run("json not provisioned fallback for older hub", func(t *testing.T) {
		r := hubCreateResult(name, &hubclient.CreateAgentResponse{Agent: agent, Warnings: []string{provisionWarning}}, "")
		assert.NotContains(t, r.Message, "is provisioned")
		assert.Contains(t, r.Message, "not fully provisioned")
		assert.Equal(t, false, r.Details["provisioned"])
		assert.Equal(t, startCmd, r.Details["startCommand"])
		assert.Equal(t, []string{provisionWarning}, r.Warnings)
	})
}

func TestCreateCmd_HelpSaysNotStarted(t *testing.T) {
	assert.Contains(t, createCmd.Short, "without starting")
	assert.Contains(t, createCmd.Long, "scion start <agent-name>")
}

// Regression test for ptone/scion#7823: running 'scion create --project <hub-slug>'
// from an empty working directory outside any project checkout must neither
// create an empty $PWD/.scion directory nor print a bogus "Agent directory:"
// pointing at $PWD/.scion/agents/<name>.
func TestCreateHub_NonCheckoutProjectSkipsWatermarkAndAgentDir(t *testing.T) {
	const (
		projectID   = "proj-remote-7823"
		projectSlug = "hub-remote-slug"
		brokerID    = "broker-local-7823"
		agentName   = "qa-cap-1"
	)

	newTestHub := func(t *testing.T) *httptest.Server {
		t.Helper()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/healthz":
				_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects":
				if r.URL.Query().Get("slug") == projectSlug {
					_ = json.NewEncoder(w).Encode(map[string]interface{}{
						"projects": []map[string]interface{}{
							{"id": projectID, "slug": projectSlug, "name": "Remote Project"},
						},
					})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]interface{}{"projects": []interface{}{}})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects/"+projectID:
				_ = json.NewEncoder(w).Encode(map[string]interface{}{
					"id": projectID, "slug": projectSlug, "name": "Remote Project",
				})
			case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/"+projectID+"/agents":
				_ = json.NewEncoder(w).Encode(&hubclient.CreateAgentResponse{
					Agent: &hubclient.Agent{
						ID:                "agent-7823",
						Slug:              agentName,
						Name:              agentName,
						Phase:             "created",
						ProvisionedOnly:   true,
						RuntimeBrokerID:   brokerID,
						RuntimeBrokerName: "local-broker",
						Created:           time.Now().UTC(),
					},
				})
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(srv.Close)
		return srv
	}

	writeGlobalSettings := func(t *testing.T, home, endpoint string) string {
		t.Helper()
		globalDir := filepath.Join(home, ".scion")
		require.NoError(t, os.MkdirAll(globalDir, 0o755))
		settingsYAML := "hub:\n  endpoint: " + endpoint + "\n  brokerId: " + brokerID + "\n"
		require.NoError(t, os.WriteFile(filepath.Join(globalDir, "settings.yaml"), []byte(settingsYAML), 0o600))
		return globalDir
	}

	t.Run("hub-slug from empty cwd with SCION_HUB_ENDPOINT", func(t *testing.T) {
		resetHubStartGlobals(t)
		srv := newTestHub(t)

		tmpHome := t.TempDir()
		writeGlobalSettings(t, tmpHome, srv.URL)
		t.Setenv("HOME", tmpHome)
		t.Setenv("SCION_HUB_ENDPOINT", srv.URL)
		t.Setenv("SCION_HUB_TOKEN", "test-token")

		emptyDir := t.TempDir()
		t.Chdir(emptyDir)

		origProjectPath := projectPath
		origHubEndpoint := hubEndpoint
		origAutoConfirm := autoConfirm
		t.Cleanup(func() {
			projectPath = origProjectPath
			hubEndpoint = origHubEndpoint
			autoConfirm = origAutoConfirm
		})
		projectPath = projectSlug
		hubEndpoint = ""
		autoConfirm = true
		runtimeBrokerID = brokerID

		hubCtx, err := requireHub(projectPath)
		require.NoError(t, err)

		var runErr error
		_, stderr := captureStdIO(t, func() {
			runErr = createAgentViaHubWithSecrets(hubCtx, agentName, "", nil, nil)
		})
		require.NoError(t, runErr)

		_, statErr := os.Stat(filepath.Join(emptyDir, ".scion"))
		assert.True(t, os.IsNotExist(statErr), "empty working directory must not get a .scion directory (got err=%v)", statErr)
		assert.NotContains(t, stderr, "Agent directory:", "non-checkout hub-slug create must not print Agent directory")
		assert.Contains(t, stderr, "Agent 'qa-cap-1' created via Hub on broker local-broker.")
		assert.Contains(t, stderr, "scion start qa-cap-1 --project "+projectSlug)
	})

	t.Run("hub-slug from empty cwd without SCION_HUB_ENDPOINT", func(t *testing.T) {
		resetHubStartGlobals(t)
		srv := newTestHub(t)

		tmpHome := t.TempDir()
		globalDir := writeGlobalSettings(t, tmpHome, srv.URL)
		t.Setenv("HOME", tmpHome)
		t.Setenv("SCION_HUB_TOKEN", "test-token")

		emptyDir := t.TempDir()
		t.Chdir(emptyDir)

		origProjectPath := projectPath
		origHubEndpoint := hubEndpoint
		origAutoConfirm := autoConfirm
		t.Cleanup(func() {
			projectPath = origProjectPath
			hubEndpoint = origHubEndpoint
			autoConfirm = origAutoConfirm
		})
		projectPath = projectSlug
		hubEndpoint = srv.URL
		autoConfirm = true
		runtimeBrokerID = brokerID

		hubCtx, err := requireHub(projectPath)
		require.NoError(t, err)

		var runErr error
		_, stderr := captureStdIO(t, func() {
			runErr = createAgentViaHubWithSecrets(hubCtx, agentName, "", nil, nil)
		})
		require.NoError(t, runErr)

		_, statErr := os.Stat(filepath.Join(emptyDir, ".scion"))
		assert.True(t, os.IsNotExist(statErr), "empty working directory must not get a .scion directory")
		_, stateErr := os.Stat(filepath.Join(globalDir, "state.yaml"))
		assert.True(t, os.IsNotExist(stateErr), "global state.yaml must not receive watermark for a remote hub-slug project")
		assert.NotContains(t, stderr, "Agent directory:", "non-checkout hub-slug create must not print Agent directory")
	})

	t.Run("local checkout still writes watermark and prints Agent directory", func(t *testing.T) {
		resetHubStartGlobals(t)
		srv := newTestHub(t)

		localRoot := t.TempDir()
		localProjectDir := filepath.Join(localRoot, ".scion")
		require.NoError(t, os.MkdirAll(localProjectDir, 0o755))

		origProjectPath := projectPath
		t.Cleanup(func() { projectPath = origProjectPath })
		projectPath = ""
		runtimeBrokerID = brokerID

		client, err := hubclient.New(srv.URL)
		require.NoError(t, err)
		hubCtx := &HubContext{
			Client:      client,
			Endpoint:    srv.URL,
			ProjectID:   projectID,
			BrokerID:    brokerID,
			ProjectPath: localProjectDir,
		}

		var runErr error
		_, stderr := captureStdIO(t, func() {
			runErr = createAgentViaHubWithSecrets(hubCtx, agentName, "", nil, nil)
		})
		require.NoError(t, runErr)

		_, stateErr := os.Stat(filepath.Join(localProjectDir, "state.yaml"))
		assert.NoError(t, stateErr, "local checkout must write state.yaml watermark")
		assert.Contains(t, stderr, "Agent directory: "+filepath.Join(localProjectDir, "agents", agentName))
	})
}
