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
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/messaging"
	"github.com/GoogleCloudPlatform/scion/pkg/version"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// --- Item (1): scion start never exits silently without creating an agent ---

func TestStartAgentViaHub_503BrokerRestartReturnsError(t *testing.T) {
	origFormat := outputFormat
	origTemplate := templateName
	origLabels := labelFlags
	origRole := agentRoleFlag
	origMsgMode := messageModeFlag
	origNoWait := startNoWait
	origWaitReady := startWaitReady
	origAttach := attach
	t.Cleanup(func() {
		outputFormat = origFormat
		templateName = origTemplate
		labelFlags = origLabels
		agentRoleFlag = origRole
		messageModeFlag = origMsgMode
		startNoWait = origNoWait
		startWaitReady = origWaitReady
		attach = origAttach
	})

	outputFormat = ""
	templateName = ""
	labelFlags = nil
	agentRoleFlag = ""
	messageModeFlag = ""
	startNoWait = false
	startWaitReady = false
	attach = false

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/projects/proj-1"):
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "proj-1", "name": "demo"})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/agents/worker-1"):
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": "not_found", "message": "not found"}})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/projects/proj-1/agents"):
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]any{
					"code":    "unavailable",
					"message": "runtime broker is restarting",
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client, err := hubclient.New(srv.URL)
	require.NoError(t, err)
	hubCtx := &HubContext{Client: client, Endpoint: srv.URL, ProjectID: "proj-1"}

	var runErr error
	_ = captureStdout(t, func() {
		_ = captureStderr(t, func() {
			runErr = startAgentViaHubWithSecrets(nil, hubCtx, "worker-1", "do work", false, nil, nil)
		})
	})
	require.Error(t, runErr, "503 during broker restart must return a non-nil error")
	assert.Contains(t, runErr.Error(), "503")
	assert.Contains(t, runErr.Error(), "runtime broker is restarting")
}

func TestStartAgentViaHub_Empty200ResponseReturnsError(t *testing.T) {
	origFormat := outputFormat
	origTemplate := templateName
	origLabels := labelFlags
	origRole := agentRoleFlag
	origMsgMode := messageModeFlag
	t.Cleanup(func() {
		outputFormat = origFormat
		templateName = origTemplate
		labelFlags = origLabels
		agentRoleFlag = origRole
		messageModeFlag = origMsgMode
	})

	outputFormat = ""
	templateName = ""
	labelFlags = nil
	agentRoleFlag = ""
	messageModeFlag = ""

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/projects/proj-1"):
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "proj-1", "name": "demo"})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/agents/worker-1"):
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": "not_found", "message": "not found"}})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/projects/proj-1/agents"):
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client, err := hubclient.New(srv.URL)
	require.NoError(t, err)
	hubCtx := &HubContext{Client: client, Endpoint: srv.URL, ProjectID: "proj-1"}

	var runErr error
	_ = captureStdout(t, func() {
		_ = captureStderr(t, func() {
			runErr = startAgentViaHubWithSecrets(nil, hubCtx, "worker-1", "do work", false, nil, nil)
		})
	})
	require.Error(t, runErr, "empty 200 response with no agent must return an error")
	assert.Contains(t, runErr.Error(), "no agent created")
}

func TestFinishHubStart_FailsOnMissingOrFailedAgent(t *testing.T) {
	origAttach := attach
	origNoWait := startNoWait
	origWaitReady := startWaitReady
	origFormat := outputFormat
	t.Cleanup(func() {
		attach = origAttach
		startNoWait = origNoWait
		startWaitReady = origWaitReady
		outputFormat = origFormat
	})
	attach = false
	startNoWait = false
	startWaitReady = false
	outputFormat = ""

	hubCtx := &HubContext{Endpoint: "http://localhost:8080", ProjectID: "proj-1"}

	t.Run("nil response", func(t *testing.T) {
		err := finishHubStart(hubCtx, "proj-1", "a1", false, false, nil, nil, false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no agent created")
	})

	t.Run("nil agent", func(t *testing.T) {
		err := finishHubStart(hubCtx, "proj-1", "a1", false, false, &hubclient.CreateAgentResponse{}, nil, false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no agent created")
	})

	t.Run("empty agent ID and slug", func(t *testing.T) {
		err := finishHubStart(hubCtx, "proj-1", "a1", false, false, &hubclient.CreateAgentResponse{
			Agent: &hubclient.Agent{},
		}, nil, false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no agent created")
	})

	t.Run("sync response already in error phase", func(t *testing.T) {
		err := finishHubStart(hubCtx, "proj-1", "a1", false, false, &hubclient.CreateAgentResponse{
			Agent: &hubclient.Agent{
				ID:      "id-1",
				Slug:    "a1",
				Phase:   "error",
				Message: "broker crashed",
			},
		}, nil, false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "a1")
	})

	t.Run("sync response with ended failed launch", func(t *testing.T) {
		err := finishHubStart(hubCtx, "proj-1", "a1", false, false, &hubclient.CreateAgentResponse{
			Agent: &hubclient.Agent{
				ID:    "id-1",
				Slug:  "a1",
				Phase: "provisioning",
				Launch: &hubclient.AgentLaunch{
					ID:        "l1",
					Active:    false,
					State:     "ended",
					Kind:      "create",
					Error:     "dispatch_failed",
					EndReason: "not_launched",
				},
			},
		}, nil, false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "dispatch_failed")
	})
}

// --- Item (2): scion list --format json emits pure JSON on stdout ---

func TestListAgentsViaHub_FormatJSON_PureStdoutWithWarningsOnStderr(t *testing.T) {
	origFormat := outputFormat
	origAll := listAll
	origDeleted := listDeleted
	origRunning := listRunning
	origPhase := filterPhase
	origActivity := filterActivity
	origTemplate := filterTemplate
	origSort := sortField
	origSortByTime := sortByTime
	origLabels := filterLabels
	origCount := listCount
	origOwner := filterOwner
	origBroker := filterBroker
	origHarness := filterHarness
	origDesc := filterDescendants
	origAnc := filterAncestors
	origLin := filterLineage
	t.Cleanup(func() {
		outputFormat = origFormat
		listAll = origAll
		listDeleted = origDeleted
		listRunning = origRunning
		filterPhase = origPhase
		filterActivity = origActivity
		filterTemplate = origTemplate
		sortField = origSort
		sortByTime = origSortByTime
		filterLabels = origLabels
		listCount = origCount
		filterOwner = origOwner
		filterBroker = origBroker
		filterHarness = origHarness
		filterDescendants = origDesc
		filterAncestors = origAnc
		filterLineage = origLin
	})

	outputFormat = "json"
	listAll = false
	listDeleted = false
	listRunning = false
	filterPhase = ""
	filterActivity = ""
	filterTemplate = ""
	sortField = ""
	sortByTime = false
	filterLabels = nil
	listCount = 1
	filterOwner = ""
	filterBroker = ""
	filterHarness = ""
	filterDescendants = ""
	filterAncestors = ""
	filterLineage = ""

	t.Run("truncated results route warning to stderr and pure JSON to stdout", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"agents": []map[string]any{
					{
						"id":              "agent-1",
						"slug":            "alpha",
						"name":            "alpha",
						"phase":           "created",
						"provisionedOnly": true,
					},
				},
				"totalCount": 5,
			})
		}))
		defer srv.Close()

		client, err := hubclient.New(srv.URL)
		require.NoError(t, err)
		hubCtx := &HubContext{Client: client, Endpoint: srv.URL, ProjectID: "proj-1", TargetProfile: "test-prof"}

		var listErr error
		var stdout, stderr string
		stdout = captureStdout(t, func() {
			stderr = captureStderr(t, func() {
				listErr = listAgentsViaHub(hubCtx)
			})
		})
		require.NoError(t, listErr)
		assert.Contains(t, stderr, "Warning: showing 1 of 5 agents")

		var decoded []api.AgentInfo
		require.NoError(t, json.Unmarshal([]byte(stdout), &decoded), "stdout must be pure valid JSON, got: %q", stdout)
		require.Len(t, decoded, 1)
		assert.Equal(t, "alpha", decoded[0].Slug)
	})

	t.Run("empty results emit valid empty JSON array on stdout", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"agents":     []any{},
				"totalCount": 0,
			})
		}))
		defer srv.Close()

		client, err := hubclient.New(srv.URL)
		require.NoError(t, err)
		hubCtx := &HubContext{Client: client, Endpoint: srv.URL, ProjectID: "proj-1", TargetProfile: "test-prof"}

		var listErr error
		var stdout, stderr string
		stdout = captureStdout(t, func() {
			stderr = captureStderr(t, func() {
				listErr = listAgentsViaHub(hubCtx)
			})
		})
		require.NoError(t, listErr)
		assert.Empty(t, stderr)

		var decoded []api.AgentInfo
		require.NoError(t, json.Unmarshal([]byte(stdout), &decoded), "stdout must be pure valid JSON, got: %q", stdout)
		assert.Empty(t, decoded)
	})
}

// --- Item (3): scion message -m / --message ---

// resetMessageCmdFlags restores shared pflag state on messageCmd so tests that
// parse flags via messageCmd.Flags() never leak Changed/Value state to other tests.
func resetMessageCmdFlags(t *testing.T) {
	t.Helper()
	origBody := msgBody
	origBodyFile := msgBodyFile
	t.Cleanup(func() {
		msgBody = origBody
		msgBodyFile = origBodyFile
		for _, name := range []string{"message", "body-file", "to"} {
			if f := messageCmd.Flags().Lookup(name); f != nil {
				_ = f.Value.Set(f.DefValue)
				f.Changed = false
			}
		}
	})
}

func TestMessageCommand_MessageFlagArgs(t *testing.T) {
	newTestCmd := func(t *testing.T) *cobra.Command {
		t.Helper()
		resetMessageCmdFlags(t)
		c := &cobra.Command{Use: "message", Args: messageCmd.Args}
		c.Flags().AddFlagSet(messageCmd.Flags())
		return c
	}

	t.Run("accepts -m with recipient", func(t *testing.T) {
		c := newTestCmd(t)
		require.NoError(t, c.ParseFlags([]string{"@my-agent", "-m", "hello world"}))
		assert.NoError(t, c.Args(c, c.Flags().Args()))
		got, err := c.Flags().GetString("message")
		require.NoError(t, err)
		assert.Equal(t, "hello world", got)
	})

	t.Run("accepts --message with recipient", func(t *testing.T) {
		c := newTestCmd(t)
		require.NoError(t, c.ParseFlags([]string{"@my-agent", "--message", "hello world"}))
		assert.NoError(t, c.Args(c, c.Flags().Args()))
	})

	t.Run("rejects -m without recipient", func(t *testing.T) {
		c := newTestCmd(t)
		require.NoError(t, c.ParseFlags([]string{"-m", "hello world"}))
		err := c.Args(c, c.Flags().Args())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "recipient is required")
	})

	t.Run("rejects -m with positional message", func(t *testing.T) {
		c := newTestCmd(t)
		require.NoError(t, c.ParseFlags([]string{"@my-agent", "-m", "hello", "extra"}))
		err := c.Args(c, c.Flags().Args())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "mutually exclusive")
	})

	t.Run("rejects -m with --body-file", func(t *testing.T) {
		c := newTestCmd(t)
		require.NoError(t, c.ParseFlags([]string{"@my-agent", "-m", "hello", "--body-file", "msg.txt"}))
		err := c.Args(c, c.Flags().Args())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "mutually exclusive")
	})
}

// --- Item (4): scion --version alias ---

func TestRootCommand_VersionFlag(t *testing.T) {
	assert.False(t, rootCmd.Runnable(), "rootCmd must remain non-Runnable")

	origFormat := outputFormat
	t.Cleanup(func() {
		outputFormat = origFormat
		_ = rootCmd.Flags().Set("version", "false")
		rootCmd.SetOut(nil)
		rootCmd.SetErr(nil)
		rootCmd.SetArgs(nil)
	})

	t.Run("agent mode matches scion version", func(t *testing.T) {
		t.Setenv("SCION_CLI_MODE", "agent")
		outputFormat = ""
		var out bytes.Buffer
		rootCmd.SetOut(&out)
		rootCmd.SetErr(io.Discard)
		rootCmd.SetArgs([]string{"--version"})

		err := rootCmd.Execute()
		require.NoError(t, err)
		assert.Equal(t, version.Get()+"\n", out.String())
	})

	t.Run("json format matches scion version --format json", func(t *testing.T) {
		t.Setenv("SCION_CLI_MODE", "agent")
		outputFormat = ""
		var out bytes.Buffer
		rootCmd.SetOut(&out)
		rootCmd.SetErr(io.Discard)
		rootCmd.SetArgs([]string{"--version", "--format", "json"})

		err := rootCmd.Execute()
		require.NoError(t, err)

		var decoded map[string]any
		require.NoError(t, json.Unmarshal(out.Bytes(), &decoded), "expected valid JSON, got: %q", out.String())
		assert.Equal(t, version.Version, decoded["version"])
		assert.Equal(t, version.Short(), decoded["short"])
	})
}

// --- Item (5): scion message --to conv:... targeted hint without full usage ---

func TestMessageCommand_ToFlagGivesShortHintWithoutFullUsage(t *testing.T) {
	resetMessageCmdFlags(t)
	f := messageCmd.Flags().Lookup("to")
	require.NotNil(t, f, "--to flag must be registered as hidden hint flag")
	assert.True(t, f.Hidden, "--to flag must stay hidden from --help")

	c := &cobra.Command{Use: "message", Args: messageCmd.Args}
	c.Flags().AddFlagSet(messageCmd.Flags())
	require.NoError(t, c.ParseFlags([]string{"--to", "conv:11111111-2222-3333-4444-555555555555", "hello"}))

	err := c.Args(c, c.Flags().Args())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "does not take --to")
	assert.Contains(t, err.Error(), "scion message conv:11111111-2222-3333-4444-555555555555 <message>")
	assert.False(t, showUsageForError(messageCmd, err, true), "--to hint must not dump full usage")
}

// --- Item (6): Capitalized agent names in scion message ---

func TestParseRecipientArg_NormalizesCapitalizedAgentNames(t *testing.T) {
	t.Run("@MyAgent normalizes to lowercase slug", func(t *testing.T) {
		parsed, err := parseRecipientArg("@MyAgent")
		require.NoError(t, err)
		require.NotNil(t, parsed.convRef)
		assert.Equal(t, messaging.RefAgent, parsed.convRef.Kind)
		assert.Equal(t, "myagent", parsed.convRef.Value)
		assert.Equal(t, "@myagent", parsed.convRef.Raw)
	})

	t.Run("@My_Cool-Agent normalizes to slug", func(t *testing.T) {
		parsed, err := parseRecipientArg("@My_Cool-Agent")
		require.NoError(t, err)
		require.NotNil(t, parsed.convRef)
		assert.Equal(t, messaging.RefAgent, parsed.convRef.Kind)
		assert.Equal(t, "my-cool-agent", parsed.convRef.Value)
		assert.Equal(t, "@my-cool-agent", parsed.convRef.Raw)
	})

	t.Run("bare and agent: prefixed capitalized names normalize to slug", func(t *testing.T) {
		p1, err := parseRecipientArg("MyAgent")
		require.NoError(t, err)
		assert.Equal(t, "myagent", p1.agentName)

		p2, err := parseRecipientArg("agent:MyAgent")
		require.NoError(t, err)
		assert.Equal(t, "myagent", p2.agentName)
	})

	t.Run("@--- returns clear error", func(t *testing.T) {
		_, err := parseRecipientArg("@---")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid agent reference")
	})

	t.Run("@email is not slugified", func(t *testing.T) {
		parsed, err := parseRecipientArg("@Alice@Example.com")
		require.NoError(t, err)
		require.NotNil(t, parsed.convRef)
		assert.Equal(t, messaging.RefEmail, parsed.convRef.Kind)
		assert.Equal(t, "Alice@Example.com", parsed.convRef.Value)
	})
}
