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
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestConversationCommandRegistered(t *testing.T) {
	// Verify conversation command is registered in rootCmd.
	found := false
	for _, cmd := range rootCmd.Commands() {
		if cmd.Name() == "conversation" {
			found = true
			break
		}
	}
	assert.True(t, found, "conversation command should be registered in rootCmd")
}

func TestConversationAliases(t *testing.T) {
	assert.Contains(t, conversationCmd.Aliases, "conv", "conversation should have 'conv' alias")
}

func TestConversationSubcommands(t *testing.T) {
	subcommands := make(map[string]bool)
	for _, cmd := range conversationCmd.Commands() {
		subcommands[cmd.Name()] = true
	}

	assert.True(t, subcommands["list"], "should have 'list' subcommand")
	assert.True(t, subcommands["messages"], "should have 'messages' subcommand")
	assert.True(t, subcommands["create"], "should have 'create' subcommand")
	assert.True(t, subcommands["get"], "should have 'get' subcommand")
	assert.True(t, subcommands["get-message"], "should have 'get-message' subcommand")
	assert.True(t, subcommands["set-default"], "should have 'set-default' subcommand")
	assert.True(t, subcommands["participants"], "should have 'participants' subcommand")
	assert.True(t, subcommands["join"], "should have 'join' subcommand")
	assert.True(t, subcommands["leave"], "should have 'leave' subcommand")
	assert.True(t, subcommands["catch-up"], "should have 'catch-up' subcommand")
}

func TestConversationListFlags(t *testing.T) {
	flags := conversationListCmd.Flags()

	f := flags.Lookup("kind")
	require.NotNil(t, f, "--kind flag should exist")
	assert.Equal(t, "", f.DefValue)

	f = flags.Lookup("surface")
	require.NotNil(t, f, "--surface flag should exist")
	assert.Equal(t, "", f.DefValue)

	f = flags.Lookup("project")
	require.NotNil(t, f, "--project flag should exist")
	assert.Equal(t, "", f.DefValue)

	f = conversationListCmd.InheritedFlags().Lookup("json")
	require.NotNil(t, f, "--json flag should be inherited from root")
	assert.Equal(t, "false", f.DefValue)

	f = flags.Lookup("limit")
	require.NotNil(t, f, "--limit flag should exist")
	assert.Equal(t, "50", f.DefValue)
}

func TestConversationMessagesFlags(t *testing.T) {
	flags := conversationMessagesCmd.Flags()

	f := flags.Lookup("limit")
	require.NotNil(t, f, "--limit flag should exist")
	assert.Equal(t, "25", f.DefValue)

	f = flags.Lookup("before")
	require.NotNil(t, f, "--before flag should exist")

	f = flags.Lookup("after")
	require.NotNil(t, f, "--after flag should exist")

	f = conversationMessagesCmd.InheritedFlags().Lookup("json")
	require.NotNil(t, f, "--json flag should be inherited from root")
}

func TestConversationCreateFlags(t *testing.T) {
	flags := conversationCreateCmd.Flags()

	f := flags.Lookup("project")
	require.NotNil(t, f, "--project flag should exist")

	f = flags.Lookup("participant")
	require.NotNil(t, f, "--participant flag should exist")
	assert.Equal(t, "stringArray", f.Value.Type(), "--participant should be a repeatable stringArray flag")

	f = conversationCreateCmd.InheritedFlags().Lookup("json")
	require.NotNil(t, f, "--json flag should be inherited from root")
}

// TestConversationCreateHelpStatesAllowedCharacters covers ptone/scion#8455:
// `scion conversation create --help` states the allowed character set and
// 100-character length limit for group conversation names.
func TestConversationCreateHelpStatesAllowedCharacters(t *testing.T) {
	long := conversationCreateCmd.Long
	assert.Contains(t, long, "100", "help must state the 100-character length limit")
	assert.Contains(t, long, "letter", "help must state that letters are allowed")
	assert.Contains(t, long, "digit", "help must state that digits are allowed")
	assert.Contains(t, long, "space", "help must state that spaces are allowed")
	assert.Contains(t, long, "underscore", "help must state that underscores are allowed")
	assert.Contains(t, long, "hyphen", "help must state that hyphens are allowed")
}

func TestConversationGetFlags(t *testing.T) {
	f := conversationGetCmd.InheritedFlags().Lookup("json")
	require.NotNil(t, f, "--json flag should be inherited from root")
}

func TestConversationGetMessageFlags(t *testing.T) {
	flags := conversationGetMessageCmd.Flags()

	f := conversationGetMessageCmd.InheritedFlags().Lookup("json")
	require.NotNil(t, f, "--json flag should be inherited from root")
	assert.Equal(t, "false", f.DefValue)

	f = flags.Lookup("body")
	require.NotNil(t, f, "--body flag should exist")
	assert.Equal(t, "false", f.DefValue)
}

// U6 (ptone/scion#2257): --body must print exactly msg.Msg, with no added
// bytes — no trailing newline, no label — for every body shape a large-DM
// offload stub's fetch command might need to reproduce byte-for-byte.
func TestWriteMessageBody_GoldenBytes(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"crlf", "line one\r\nline two\r\n"},
		{"trailing_newline", "hello world\n"},
		{"no_trailing_newline", "hello world"},
		{"unicode", "héllo wörld 🚀 中文"},
		{"empty", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			msg := &store.Message{Msg: tc.body}
			require.NoError(t, writeMessageBody(&buf, msg))
			assert.Equal(t, tc.body, buf.String(), "must write exactly the persisted body, no additions")
			assert.Equal(t, len(tc.body), buf.Len(), "byte count must match exactly (no added bytes)")
		})
	}
}

func TestConversationMessagesRequiresArgs(t *testing.T) {
	err := conversationMessagesCmd.Args(conversationMessagesCmd, []string{})
	assert.Error(t, err, "messages should require a conversation ref argument")
}

func TestConversationCreateRequiresArgs(t *testing.T) {
	err := conversationCreateCmd.Args(conversationCreateCmd, []string{})
	assert.Error(t, err, "create should require a name argument")
}

func TestConversationSetDefaultRequiresArgs(t *testing.T) {
	err := conversationSetDefaultCmd.Args(conversationSetDefaultCmd, []string{})
	assert.Error(t, err, "set-default should require two arguments")

	err = conversationSetDefaultCmd.Args(conversationSetDefaultCmd, []string{"ref"})
	assert.Error(t, err, "set-default should require two arguments")
}

func TestConversationGetRequiresArgs(t *testing.T) {
	err := conversationGetCmd.Args(conversationGetCmd, []string{})
	assert.Error(t, err, "get should require a conversation ref argument")
}

func TestConversationRejectsPositionalArgs(t *testing.T) {
	require.NotNil(t, conversationCmd.Args, "conversationCmd must set Args to reject unknown subcommands")
	assert.NoError(t, conversationCmd.Args(conversationCmd, []string{}))
	assert.Error(t, conversationCmd.Args(conversationCmd, []string{"view"}))

	require.NotNil(t, conversationListCmd.Args, "conversationListCmd must set Args to reject extra arguments")
	assert.NoError(t, conversationListCmd.Args(conversationListCmd, []string{}))
	assert.Error(t, conversationListCmd.Args(conversationListCmd, []string{"extra"}))
}

// TestConversationBareAndUnknownSubcommand covers ptone/scion#8160 through
// rootCmd.Execute(): bare "scion conversation" still lists conversations,
// while unknown subcommands (e.g. "scion conversation view ...") and extra
// arguments to "scion conversation list" fail fast without hitting the hub.
func TestConversationBareAndUnknownSubcommand(t *testing.T) {
	restoreAllSilenceUsage(t)
	orig := saveConversationListTestState()
	defer orig.restore()

	var sawRequest bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/conversations" && r.Method == http.MethodGet {
			sawRequest = true
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"conversations": []interface{}{}})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	isolateHubEnvForTest(t, server.URL, "")
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	projectPath = setupConversationCreateProject(t, tmpHome, server.URL, "")
	convProject = ""
	outputJSONFlag = false
	outputFormat = ""

	execArgs := func(t *testing.T, args []string) (string, error) {
		t.Helper()
		t.Cleanup(func() {
			resetCommandFlags(t, conversationCmd)
			resetCommandFlags(t, conversationListCmd)
		})
		var buf bytes.Buffer
		rootCmd.SetArgs(args)
		rootCmd.SetOut(&buf)
		rootCmd.SetErr(&buf)
		defer func() {
			rootCmd.SetArgs(nil)
			rootCmd.SetOut(nil)
			rootCmd.SetErr(nil)
		}()
		var execErr error
		stdout := captureStdout(t, func() {
			execErr = rootCmd.Execute()
		})
		return stdout + buf.String(), execErr
	}

	for _, bare := range [][]string{{"conversation"}, {"conv"}} {
		t.Run("bare_"+bare[0], func(t *testing.T) {
			sawRequest = false
			out, err := execArgs(t, bare)
			require.NoError(t, err)
			assert.True(t, sawRequest, "bare %v must call the hub list endpoint", bare)
			assert.Contains(t, out, "No conversations found.")
		})
	}

	for _, tc := range []struct {
		name    string
		args    []string
		wantErr string
	}{
		{
			name:    "unknown_view_subcommand",
			args:    []string{"conversation", "view", "conv:abc"},
			wantErr: `unknown command "view" for "scion conversation"`,
		},
		{
			name:    "unknown_show_subcommand",
			args:    []string{"conversation", "show", "conv:abc"},
			wantErr: `unknown command "show" for "scion conversation"`,
		},
		{
			name:    "conv_alias_unknown_subcommand",
			args:    []string{"conv", "view", "conv:abc"},
			wantErr: `unknown command "view" for "scion conversation"`,
		},
		{
			name:    "list_extra_arg",
			args:    []string{"conversation", "list", "extra"},
			wantErr: `unknown command "extra" for "scion conversation list"`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sawRequest = false
			_, err := execArgs(t, tc.args)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
			assert.False(t, sawRequest, "unknown subcommand/arg must fail fast before calling the hub")
		})
	}
}

func TestConversationGetMessageRequiresTwoArgs(t *testing.T) {
	err := conversationGetMessageCmd.Args(conversationGetMessageCmd, []string{})
	assert.Error(t, err, "get-message should require two arguments")

	err = conversationGetMessageCmd.Args(conversationGetMessageCmd, []string{"conv:conversation-id"})
	assert.Error(t, err, "get-message should require two arguments")

	err = conversationGetMessageCmd.Args(conversationGetMessageCmd, []string{"conv:conversation-id", "message-id"})
	assert.NoError(t, err, "get-message should accept exactly two arguments")
}

func TestConversationParticipantsRequiresArgs(t *testing.T) {
	err := conversationParticipantsCmd.Args(conversationParticipantsCmd, []string{})
	assert.Error(t, err, "participants should require a conversation ref argument")
}

func TestConversationParticipantsFlags(t *testing.T) {
	f := conversationParticipantsCmd.InheritedFlags().Lookup("json")
	require.NotNil(t, f, "--json flag should be inherited from root")
	assert.Equal(t, "false", f.DefValue)
}

func TestConversationJoinRequiresArgs(t *testing.T) {
	err := conversationJoinCmd.Args(conversationJoinCmd, []string{})
	assert.Error(t, err, "join should require three arguments")

	err = conversationJoinCmd.Args(conversationJoinCmd, []string{"ref"})
	assert.Error(t, err, "join should require three arguments")

	err = conversationJoinCmd.Args(conversationJoinCmd, []string{"ref", "agent"})
	assert.Error(t, err, "join should require three arguments")
}

func TestConversationJoinHelpDocumentsResolution(t *testing.T) {
	long := conversationJoinCmd.Long
	assert.Contains(t, long, "email", "help should document email resolution")
	assert.Contains(t, long, "handle", "help should document handle resolution")
	assert.Contains(t, long, "name", "help should document agent name resolution")
}

func TestRunConversationJoin_DisplaysResolvedID(t *testing.T) {
	orig := saveConversationCreateTestState()
	defer orig.restore()

	const (
		convID     = "11111111-2222-3333-4444-555555555555"
		resolvedID = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	)

	var gotKind, gotPrincipal string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/conversations/"+convID+"/participants" && r.Method == http.MethodPost {
			var req hubclient.AddParticipantRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			gotKind = req.PrincipalKind
			gotPrincipal = req.PrincipalID

			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(store.ConversationParticipant{
				ID:             "part-1",
				ConversationID: convID,
				PrincipalKind:  req.PrincipalKind,
				PrincipalID:    resolvedID,
				Role:           "member",
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	home := t.TempDir()
	t.Setenv("HOME", home)
	isolateHubEnvForTest(t, server.URL, "proj-1")
	projectDir := setupConversationCreateProject(t, home, server.URL, "proj-1")
	projectPath = projectDir

	c := &cobra.Command{}
	c.SetContext(context.Background())

	var runErr error
	stdout, _ := captureStdoutStderr(t, func() {
		runErr = runConversationJoin(c, []string{"conv:" + convID, "user", "alice@example.com"})
	})
	require.NoError(t, runErr)
	assert.Equal(t, "user", gotKind)
	assert.Equal(t, "alice@example.com", gotPrincipal)
	assert.Contains(t, stdout, "alice@example.com")
	assert.Contains(t, stdout, resolvedID)
	assert.Contains(t, stdout, convID)
}

func TestConversationLeaveRequiresArgs(t *testing.T) {
	err := conversationLeaveCmd.Args(conversationLeaveCmd, []string{})
	assert.Error(t, err, "leave should require a conversation ref argument")
}

func TestConversationCatchUpRequiresArgs(t *testing.T) {
	err := conversationCatchUpCmd.Args(conversationCatchUpCmd, []string{})
	assert.Error(t, err, "catch-up should require a conversation ref argument")
}

func TestConversationCatchUpFlags(t *testing.T) {
	flags := conversationCatchUpCmd.Flags()

	f := flags.Lookup("since")
	require.NotNil(t, f, "--since flag should exist")
	assert.Equal(t, "1h", f.DefValue)

	f = conversationCatchUpCmd.InheritedFlags().Lookup("json")
	require.NotNil(t, f, "--json flag should be inherited from root")
	assert.Equal(t, "false", f.DefValue)
}

// ---------------------------------------------------------------------------
// runConversationCreate end-to-end tests (review round 1, R2 / AC-11)
//
// TestResolveProjectID (notifications_test.go) only proves resolveProjectID's
// resolution order — it would still pass if the `if convProject == ""` block
// in runConversationCreate were deleted. These tests exercise the actual
// wire request the command sends, mirroring the httptest-hub pattern already
// used by TestSubscriptionCreateEndToEnd / setupSecretProject.
// ---------------------------------------------------------------------------

// conversationCreateTestState snapshots the package-level flag/global state
// runConversationCreate depends on, so tests can restore it afterward.
type conversationCreateTestState struct {
	home                   string
	projectPath            string
	convProject            string
	convCreateGroup        string
	convCreateParticipants []string
	outputJSONFlag         bool
	outputFormat           string
}

func saveConversationCreateTestState() conversationCreateTestState {
	return conversationCreateTestState{
		home:                   os.Getenv("HOME"),
		projectPath:            projectPath,
		convProject:            convProject,
		convCreateGroup:        convCreateGroup,
		convCreateParticipants: append([]string(nil), convCreateParticipants...),
		outputJSONFlag:         outputJSONFlag,
		outputFormat:           outputFormat,
	}
}

func (s conversationCreateTestState) restore() {
	_ = os.Setenv("HOME", s.home)
	projectPath = s.projectPath
	convProject = s.convProject
	convCreateGroup = s.convCreateGroup
	convCreateParticipants = s.convCreateParticipants
	outputJSONFlag = s.outputJSONFlag
	outputFormat = s.outputFormat
}

// isolateHubEnvForTest overrides every SCION_ env var that
// config.LoadSettings's env layer (pkg/config/settings_v1.go) merges over
// project settings — SCION_HUB_ENDPOINT (-> hub.endpoint), SCION_HUB_URL
// (cmd.GetHubEndpoint's secondary fallback), and SCION_PROJECT_ID (-> the
// top-level, last-resort project ID resolveProjectID falls back to). Without
// this, these tests are not hermetic when run inside a live Scion agent
// container, which sets all three to point at the real orchestration hub and
// project — silently defeating the "nothing resolves" case and masking which
// value actually won. t.Setenv restores the originals automatically.
func isolateHubEnvForTest(t *testing.T, hubEndpoint, projectID string) {
	t.Helper()
	t.Setenv("SCION_HUB_ENDPOINT", hubEndpoint)
	t.Setenv("SCION_HUB_URL", hubEndpoint)
	t.Setenv("SCION_PROJECT_ID", projectID)
}

// setupConversationCreateProject creates a project directory with hub
// settings pointing at endpoint, optionally with a hub-linked project ID.
// Mirrors setupSecretProject in hub_secret_test.go.
func setupConversationCreateProject(t *testing.T, home, endpoint, hubProjectID string) string {
	t.Helper()
	projectDir := filepath.Join(home, "project", ".scion")
	require.NoError(t, os.MkdirAll(projectDir, 0755))

	hub := map[string]interface{}{
		"enabled":  true,
		"endpoint": endpoint,
	}
	if hubProjectID != "" {
		hub["projectId"] = hubProjectID
	}
	settings := map[string]interface{}{
		"hub": hub,
	}
	data, err := json.Marshal(settings)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(projectDir, "settings.json"), data, 0644))

	// The CLI does not read hub.endpoint from settings: the hub is the
	// one selected for the invocation.
	useHubForTest(t, endpoint)
	return projectDir
}

// TestRunConversationCreate_DefaultsProjectFromHubContext is the R2 fix:
// AC-11 says "scion conversation create X with no --project sends the
// hub-context project ID." This exercises the actual request
// runConversationCreate sends when convProject is empty and the project
// resolves via the hub-linked project (§3.6).
func TestRunConversationCreate_DefaultsProjectFromHubContext(t *testing.T) {
	orig := saveConversationCreateTestState()
	defer orig.restore()

	var gotProjectID string
	var sawRequest bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/conversations" && r.Method == http.MethodPost {
			var req struct {
				ProjectID string `json:"projectId"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			gotProjectID = req.ProjectID
			sawRequest = true

			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(store.Conversation{
				ID:         "new-conv-id",
				Kind:       "group",
				Surface:    "native",
				DriftState: "active",
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	isolateHubEnvForTest(t, server.URL, "")
	tmpHome := t.TempDir()
	_ = os.Setenv("HOME", tmpHome)
	projectDir := setupConversationCreateProject(t, tmpHome, server.URL, "hub-linked-project-id")
	projectPath = projectDir
	convProject = ""
	outputJSONFlag = true // routes output through outputJSON instead of Printf

	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	err := runConversationCreate(cmd, []string{"hub-context-test"})
	require.NoError(t, err)
	require.True(t, sawRequest, "expected the create request to reach the mock hub")
	assert.Equal(t, "hub-linked-project-id", gotProjectID,
		"AC-11: with no --project, the CLI must send the hub-linked project ID")
}

// TestRunConversationCreate_NoProjectResolvable_SendsEmpty covers the other
// half: when nothing resolves (no --project, no hub-linked project, no local
// project), the CLI must not fabricate a project ID — it sends empty and
// lets the server-side agent-token fallback (or the Phase 2 "projectId is
// required" 400) apply.
func TestRunConversationCreate_NoProjectResolvable_SendsEmpty(t *testing.T) {
	orig := saveConversationCreateTestState()
	defer orig.restore()

	var gotProjectID string
	var sawRequest bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/conversations" && r.Method == http.MethodPost {
			var req struct {
				ProjectID string `json:"projectId"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			gotProjectID = req.ProjectID
			sawRequest = true

			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(store.Conversation{
				ID:         "new-conv-id-2",
				Kind:       "group",
				Surface:    "native",
				DriftState: "active",
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	isolateHubEnvForTest(t, server.URL, "") // no local/hub project ID anywhere
	tmpHome := t.TempDir()
	_ = os.Setenv("HOME", tmpHome)
	projectDir := setupConversationCreateProject(t, tmpHome, server.URL, "") // no hub.projectId, no project_id
	projectPath = projectDir
	convProject = ""
	outputJSONFlag = true

	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	err := runConversationCreate(cmd, []string{"no-project-test"})
	require.NoError(t, err)
	require.True(t, sawRequest, "expected the create request to reach the mock hub")
	assert.Empty(t, gotProjectID, "projectId must be empty, not fabricated, when nothing resolves")
}

// newConversationCreateBadRequestServer returns an httptest server that
// always responds to POST /api/v1/conversations with a 400 carrying the
// given error message, in the same {"error":{"code","message"}} shape
// writeError (pkg/hub/errors.go) produces.
func newConversationCreateBadRequestServer(t *testing.T, message string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/conversations" && r.Method == http.MethodPost {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"error": map[string]string{
					"code":    "invalid_request",
					"message": message,
				},
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
}

// TestRunConversationCreate_ProjectRequiredHint_AppendsResolveHint covers N2
// (review round 2): when the server's 400 is specifically "projectId is
// required" and the CLI itself couldn't resolve a project locally, the
// error is augmented with resolveProjectID's actionable hint.
func TestRunConversationCreate_ProjectRequiredHint_AppendsResolveHint(t *testing.T) {
	orig := saveConversationCreateTestState()
	defer orig.restore()

	server := newConversationCreateBadRequestServer(t, "projectId is required")
	defer server.Close()

	isolateHubEnvForTest(t, server.URL, "") // nothing resolves locally
	tmpHome := t.TempDir()
	_ = os.Setenv("HOME", tmpHome)
	projectDir := setupConversationCreateProject(t, tmpHome, server.URL, "")
	projectPath = projectDir
	convProject = ""
	outputJSONFlag = true

	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	err := runConversationCreate(cmd, []string{"needs-project"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "projectId is required")
	assert.Contains(t, err.Error(), "Use --project flag",
		"N2: the resolve hint must be appended when the server's 400 is exactly projectId-required")
}

// TestRunConversationCreate_UnrelatedBadRequest_NoResolveHint is the other
// half of N2: a 400 for a different reason (e.g. an invalid name) must not
// be misreported as a project-resolution problem, even when the CLI itself
// also couldn't resolve a project locally — e.g. an agent whose local
// settings resolve nothing but whose token project the server used anyway,
// only to reject the name.
func TestRunConversationCreate_UnrelatedBadRequest_NoResolveHint(t *testing.T) {
	orig := saveConversationCreateTestState()
	defer orig.restore()

	server := newConversationCreateBadRequestServer(t, "name contains invalid characters")
	defer server.Close()

	isolateHubEnvForTest(t, server.URL, "") // nothing resolves locally either
	tmpHome := t.TempDir()
	_ = os.Setenv("HOME", tmpHome)
	projectDir := setupConversationCreateProject(t, tmpHome, server.URL, "")
	projectPath = projectDir
	convProject = ""
	outputJSONFlag = true

	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	err := runConversationCreate(cmd, []string{"bad/name"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "name contains invalid characters")
	assert.NotContains(t, err.Error(), "Use --project flag",
		"N2: an unrelated 400 must not be misreported as a project-resolution problem")
}

// conversationListTestState saves/restores the package-level flag variables
// runConversationList reads, mirroring conversationCreateTestState.
type conversationListTestState struct {
	home           string
	projectPath    string
	convProject    string
	outputJSONFlag bool
	convLimit      int
	convAll        bool
	outputFormat   string
}

func saveConversationListTestState() conversationListTestState {
	return conversationListTestState{
		home:           os.Getenv("HOME"),
		projectPath:    projectPath,
		convProject:    convProject,
		outputJSONFlag: outputJSONFlag,
		convLimit:      convLimit,
		convAll:        convAll,
		outputFormat:   outputFormat,
	}
}

func (s conversationListTestState) restore() {
	_ = os.Setenv("HOME", s.home)
	projectPath = s.projectPath
	convProject = s.convProject
	outputJSONFlag = s.outputJSONFlag
	convLimit = s.convLimit
	convAll = s.convAll
	outputFormat = s.outputFormat
}

// newConversationListServer returns an httptest server that records the
// project_id query parameter of GET /api/v1/conversations and responds with
// an empty list.
// newConversationListServer returns an httptest server that records both
// the project_id and include_project_groups query parameters of GET
// /api/v1/conversations. Review round 1 finding #2: these are two distinct,
// non-overlapping parameters — project_id narrows (and must stay opt-in),
// include_project_groups only adds — so tests need to observe both to tell
// which one the CLI actually sent.
func newConversationListServer(gotProjectID, gotIncludeProjectGroups *string, sawRequest *bool) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/conversations" && r.Method == http.MethodGet {
			*gotProjectID = r.URL.Query().Get("project_id")
			*gotIncludeProjectGroups = r.URL.Query().Get("include_project_groups")
			*sawRequest = true
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"conversations": []interface{}{}})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
}

// TestRunConversationList_DefaultsProjectFromHubContext is AC-10's CLI half
// (design doc §3.2/§9): "scion conversation list with no flags sends the
// hub-context project," the same resolution (flag > hub-linked project >
// local project) runConversationCreate already uses (§3.6). Review round 1
// finding #2: the default must go out as the purely additive
// include_project_groups, not project_id — project_id would drop the
// caller's DMs (ProjectID == nil).
func TestRunConversationList_DefaultsProjectFromHubContext(t *testing.T) {
	orig := saveConversationListTestState()
	defer orig.restore()

	var gotProjectID, gotIncludeProjectGroups string
	var sawRequest bool
	server := newConversationListServer(&gotProjectID, &gotIncludeProjectGroups, &sawRequest)
	defer server.Close()

	isolateHubEnvForTest(t, server.URL, "")
	tmpHome := t.TempDir()
	_ = os.Setenv("HOME", tmpHome)
	projectDir := setupConversationCreateProject(t, tmpHome, server.URL, "hub-linked-project-id")
	projectPath = projectDir
	convProject = ""
	outputJSONFlag = true // routes output through outputJSON instead of a tabwriter

	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	err := runConversationList(cmd, nil)
	require.NoError(t, err)
	require.True(t, sawRequest, "expected the list request to reach the mock hub")
	assert.Equal(t, "hub-linked-project-id", gotIncludeProjectGroups,
		"AC-10: with no --project, the CLI must send the hub-linked project ID via include_project_groups")
	assert.Empty(t, gotProjectID, "with no explicit --project, project_id must not be sent (it would drop DMs)")
}

// TestRunConversationList_NoProjectResolvable_SendsEmpty covers the other
// half: when nothing resolves (no --project, no hub-linked project, no local
// project), the CLI sends neither parameter and gets today's behavior — no
// error, unlike runConversationCreate's 400 path.
func TestRunConversationList_NoProjectResolvable_SendsEmpty(t *testing.T) {
	orig := saveConversationListTestState()
	defer orig.restore()

	var gotProjectID, gotIncludeProjectGroups string
	var sawRequest bool
	server := newConversationListServer(&gotProjectID, &gotIncludeProjectGroups, &sawRequest)
	defer server.Close()

	isolateHubEnvForTest(t, server.URL, "") // no local/hub project ID anywhere
	tmpHome := t.TempDir()
	_ = os.Setenv("HOME", tmpHome)
	projectDir := setupConversationCreateProject(t, tmpHome, server.URL, "") // no hub.projectId
	projectPath = projectDir
	convProject = ""
	outputJSONFlag = true

	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	err := runConversationList(cmd, nil)
	require.NoError(t, err, "an unresolved project must not error for list, unlike create")
	require.True(t, sawRequest, "expected the list request to reach the mock hub")
	assert.Empty(t, gotProjectID, "project_id must be empty, not fabricated, when nothing resolves")
	assert.Empty(t, gotIncludeProjectGroups, "include_project_groups must be empty, not fabricated, when nothing resolves")
}

// TestRunConversationList_ExplicitProjectFlag_Wins verifies the flag still
// takes precedence over hub context, matching resolveProjectID's order.
// Review round 1 finding #2: an explicit --project maps to project_id (the
// existing narrowing behavior an API caller would expect from a flag named
// --project), not to include_project_groups.
func TestRunConversationList_ExplicitProjectFlag_Wins(t *testing.T) {
	orig := saveConversationListTestState()
	defer orig.restore()

	var gotProjectID, gotIncludeProjectGroups string
	var sawRequest bool
	server := newConversationListServer(&gotProjectID, &gotIncludeProjectGroups, &sawRequest)
	defer server.Close()

	isolateHubEnvForTest(t, server.URL, "")
	tmpHome := t.TempDir()
	_ = os.Setenv("HOME", tmpHome)
	projectDir := setupConversationCreateProject(t, tmpHome, server.URL, "hub-linked-project-id")
	projectPath = projectDir
	convProject = "explicit-flag-project-id"
	outputJSONFlag = true

	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	err := runConversationList(cmd, nil)
	require.NoError(t, err)
	require.True(t, sawRequest, "expected the list request to reach the mock hub")
	assert.Equal(t, "explicit-flag-project-id", gotProjectID,
		"an explicit --project flag must win over the hub-linked project, and must map to project_id")
	assert.Empty(t, gotIncludeProjectGroups, "an explicit --project must not also send include_project_groups")
}

// setupProjectWithoutHubEnabled creates a project ".scion" directory with no
// settings file at all — in particular, no hub.enabled — mirroring an
// in-container agent, where hub.enabled is never written to project
// settings (see config.IsHubContext's doc comment). Any hub context is
// carried entirely by env vars, as isolateHubEnvForTest sets up.
func setupProjectWithoutHubEnabled(t *testing.T, home string) string {
	t.Helper()
	projectDir := filepath.Join(home, "agent-project", ".scion")
	require.NoError(t, os.MkdirAll(projectDir, 0755))
	return projectDir
}

// TestRunConversationList_AgentHubContext_HubNotEnabledInSettings is a
// regression test for ptone/scion#1909: inside an agent container,
// "scion conversation list" failed with "requires Hub mode" because
// requireHubClient (cmd/notifications.go) gated only on hub.enabled in
// settings, which agent container settings never carry. It lacked the config.IsHubContext()
// in-container fallback that hubsync.EnsureHubReady already has. This
// exercises the actual agent shape: hub context env vars plus an
// agent-scoped SCION_AUTH_TOKEN, with hub.enabled absent from settings.
func TestRunConversationList_AgentHubContext_HubNotEnabledInSettings(t *testing.T) {
	orig := saveConversationListTestState()
	defer orig.restore()

	var sawRequest bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/conversations" && r.Method == http.MethodGet {
			sawRequest = true
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"conversations": []interface{}{}})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	isolateHubEnvForTest(t, server.URL, "agent-project-id")
	t.Setenv("SCION_AUTH_TOKEN", "test-agent-token")
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	projectPath = setupProjectWithoutHubEnabled(t, tmpHome)
	convProject = ""
	outputJSONFlag = true

	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	err := runConversationList(cmd, nil)
	require.NoError(t, err, "agent-context conversation list must not require hub.enabled in settings")
	require.True(t, sawRequest, "expected the list request to reach the mock hub")
}

// TestRunConversationCatchUp_AgentHubContext_HubNotEnabledInSettings is the
// catch-up half of the ptone/scion#1909 regression: reincarnate Phase 2's
// migration message gate (AC-8b) depends on "conversation catch-up" working
// inside an agent container the same way list does.
func TestRunConversationCatchUp_AgentHubContext_HubNotEnabledInSettings(t *testing.T) {
	orig := saveConversationListTestState()
	defer orig.restore()
	origCatchUpJSON, origCatchUpSince := outputJSONFlag, convCatchUpSince
	defer func() {
		outputJSONFlag, convCatchUpSince = origCatchUpJSON, origCatchUpSince
	}()

	const convID = "11111111-1111-1111-1111-111111111111"
	var sawRequest bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/conversations/"+convID+"/messages" && r.Method == http.MethodGet {
			sawRequest = true
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"items": []interface{}{}})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	isolateHubEnvForTest(t, server.URL, "agent-project-id")
	t.Setenv("SCION_AUTH_TOKEN", "test-agent-token")
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	projectPath = setupProjectWithoutHubEnabled(t, tmpHome)
	outputJSONFlag = true
	convCatchUpSince = "1h"

	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	err := runConversationCatchUp(cmd, []string{"conv:" + convID})
	require.NoError(t, err, "agent-context conversation catch-up must not require hub.enabled in settings")
	require.True(t, sawRequest, "expected the catch-up request to reach the mock hub")
}

// TestRunConversationCatchUp_AgentHubContext_ForbiddenForNonParticipant is
// the CLI-level deny counterpart requested alongside the ptone/scion#1909
// fix: an agent that is not a participant of the conversation must see a
// clear error, not the pre-fix "requires Hub mode" message and not a silent
// empty result. Server-side denial for exactly this case (an agent reading
// a conversation it does not participate in) is already covered at the hub
// layer by TestDMAccess_ThirdPrincipalDenied (dm_access_test.go) and
// TestConvListMessages_NotParticipant / TestGetConversation_NotParticipant
// (handlers_conversations_test.go), which catch-up's ListMessages call
// shares; this test pins that the CLI surfaces that denial correctly rather
// than swallowing or misreporting it.
func TestRunConversationCatchUp_AgentHubContext_ForbiddenForNonParticipant(t *testing.T) {
	orig := saveConversationListTestState()
	defer orig.restore()
	origCatchUpJSON, origCatchUpSince := outputJSONFlag, convCatchUpSince
	defer func() {
		outputJSONFlag, convCatchUpSince = origCatchUpJSON, origCatchUpSince
	}()

	const convID = "22222222-2222-2222-2222-222222222222"
	var sawRequest bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/conversations/"+convID+"/messages" && r.Method == http.MethodGet {
			sawRequest = true
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"error": map[string]interface{}{
					"code":    "forbidden",
					"message": "not a participant in this conversation",
				},
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	isolateHubEnvForTest(t, server.URL, "agent-project-id")
	t.Setenv("SCION_AUTH_TOKEN", "test-agent-token")
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	projectPath = setupProjectWithoutHubEnabled(t, tmpHome)
	outputJSONFlag = false
	convCatchUpSince = "1h"

	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	err := runConversationCatchUp(cmd, []string{"conv:" + convID})
	require.True(t, sawRequest, "expected the catch-up request to reach the mock hub")
	require.Error(t, err, "an agent not in the conversation must get an error, not a silent empty result")
	assert.NotContains(t, err.Error(), "requires Hub mode",
		"a permission denial must not be misreported as the F4 hub-mode-detection bug")
	assert.Contains(t, err.Error(), "not a participant in this conversation")
}

// TestRunConversationList_NameColumn covers ptone/scion#3499: native
// conversations carry no display name, so the NAME column must fall back to
// DM:<peer> for direct conversations and the linked thread name for groups,
// and "-" when the hub supplied neither. JSON output must pass the hub's
// dmPeer/threadName fields through unchanged.
func TestRunConversationList_NameColumn(t *testing.T) {
	orig := saveConversationListTestState()
	defer orig.restore()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/conversations" || r.Method != http.MethodGet {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"conversations":[
			{"id":"conv-dm-agent","kind":"direct","surface":"native","driftState":"active",
			 "dmPeer":{"kind":"agent","id":"11111111-1111-1111-1111-111111111111","name":"reviewer"}},
			{"id":"conv-thread","kind":"group","surface":"native","driftState":"active","threadName":"design-chat"},
			{"id":"conv-named","kind":"group","surface":"native","driftState":"active","displayName":"release"},
			{"id":"conv-dm-unknown","kind":"direct","surface":"native","driftState":"active",
			 "dmPeer":{"kind":"agent","id":"22222222-2222-2222-2222-222222222222"}},
			{"id":"conv-both","kind":"group","surface":"native","driftState":"active",
			 "displayName":"named-wins","threadName":"thread-loses"},
			{"id":"conv-grp-dm","kind":"group","surface":"native","driftState":"active","threadName":"group-thread",
			 "dmPeer":{"kind":"agent","id":"33333333-3333-3333-3333-333333333333","name":"not-a-dm"}}
		]}`))
	}))
	defer server.Close()

	isolateHubEnvForTest(t, server.URL, "")
	tmpHome := t.TempDir()
	_ = os.Setenv("HOME", tmpHome)
	projectPath = setupConversationCreateProject(t, tmpHome, server.URL, "")
	convProject = ""

	run := func() string {
		cmd := &cobra.Command{}
		cmd.SetContext(context.Background())
		return captureStdout(t, func() { require.NoError(t, runConversationList(cmd, nil)) })
	}

	outputJSONFlag = false
	outputFormat = ""
	names := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(run()), "\n")[1:] {
		fields := strings.Fields(line)
		require.GreaterOrEqual(t, len(fields), 4, "row: %q", line)
		names[fields[0]] = fields[3]
	}
	assert.Equal(t, map[string]string{
		"conv-dm-agent":   "DM:reviewer",
		"conv-thread":     "design-chat",
		"conv-named":      "release",
		"conv-dm-unknown": "-",
		// The display name takes precedence over the thread name.
		"conv-both": "named-wins",
		// dmPeer only labels direct conversations; a group falls through.
		"conv-grp-dm": "group-thread",
	}, names)

	outputJSONFlag = true
	var got struct {
		Conversations []map[string]any `json:"conversations"`
	}
	require.NoError(t, json.Unmarshal([]byte(run()), &got))
	require.Len(t, got.Conversations, 6)
	assert.Equal(t, "reviewer", got.Conversations[0]["dmPeer"].(map[string]any)["name"])
	assert.Equal(t, "design-chat", got.Conversations[1]["threadName"])
	assert.NotContains(t, got.Conversations[2], "dmPeer")
}

// TestRunConversationList_FullIDsRoundTrip covers ptone/scion#7131: the
// list table prints the full conversation and default-agent UUIDs, so a
// listed ID resolves unchanged when passed back as conv:<id>.
func TestRunConversationList_FullIDsRoundTrip(t *testing.T) {
	orig := saveConversationListTestState()
	defer orig.restore()

	const convID = "0a1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d"
	const agentID = "5f6e7d8c-9b0a-4f1e-8d2c-3b4a5f6e7d8c"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/conversations" || r.Method != http.MethodGet {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"conversations":[{"id":"` + convID + `","kind":"group","surface":"native",
			"driftState":"active","threadName":"design-chat","defaultAgentId":"` + agentID + `"}]}`))
	}))
	defer server.Close()

	isolateHubEnvForTest(t, server.URL, "")
	tmpHome := t.TempDir()
	_ = os.Setenv("HOME", tmpHome)
	projectPath = setupConversationCreateProject(t, tmpHome, server.URL, "")
	convProject = ""
	outputJSONFlag = false
	outputFormat = ""

	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	out := captureStdout(t, func() { require.NoError(t, runConversationList(cmd, nil)) })

	lines := strings.Split(strings.TrimSpace(out), "\n")
	require.Len(t, lines, 2, out)
	fields := strings.Fields(lines[1])
	require.Len(t, fields, 6, "row: %q", lines[1])
	assert.Len(t, fields[0], 36)
	assert.Equal(t, convID, fields[0])
	assert.Equal(t, agentID, fields[4], "DEFAULT AGENT must not be truncated")

	got, err := resolveConversationRef(context.Background(), nil, "", "conv:"+fields[0])
	require.NoError(t, err)
	assert.Equal(t, convID, got)

	// JSON output carries the same full IDs.
	outputJSONFlag = true
	jsonOut := captureStdout(t, func() { require.NoError(t, runConversationList(cmd, nil)) })
	var parsed struct {
		Conversations []map[string]any `json:"conversations"`
	}
	require.NoError(t, json.Unmarshal([]byte(jsonOut), &parsed))
	require.Len(t, parsed.Conversations, 1)
	assert.Equal(t, convID, parsed.Conversations[0]["id"])
	assert.Equal(t, agentID, parsed.Conversations[0]["defaultAgentId"])
}

// TestConversationParticipantTables_FullIDs covers ptone/scion#7131 for
// both participant tables: a UUID principal ID is printed in full.
func TestConversationParticipantTables_FullIDs(t *testing.T) {
	const id = "0a1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d"
	ps := []hubclient.ConversationParticipantDetail{{
		ConversationParticipant: store.ConversationParticipant{
			PrincipalKind: "agent", PrincipalID: id, Role: "member", JoinedAt: time.Now(),
		},
		MessageMode: "project",
	}}

	var get bytes.Buffer
	writeConversationGetParticipants(&get, ps)
	assert.Equal(t, map[string]string{id: "project"}, modeColumnByID(t, get.String(), 1))

	var list bytes.Buffer
	require.NoError(t, writeConversationParticipantsTable(&list, ps))
	assert.Equal(t, map[string]string{id: "project"}, modeColumnByID(t, list.String(), 1))
}

// modeTestParticipants is a participant list with a restricted agent, an
// open agent, an agent the hub reported no mode for, and a user.
func modeTestParticipants() []hubclient.ConversationParticipantDetail {
	mk := func(kind, id, mode string) hubclient.ConversationParticipantDetail {
		return hubclient.ConversationParticipantDetail{
			ConversationParticipant: store.ConversationParticipant{
				PrincipalKind: kind, PrincipalID: id, Role: "member", JoinedAt: time.Now(),
			},
			MessageMode: mode,
		}
	}
	return []hubclient.ConversationParticipantDetail{
		mk("agent", "agent-direct", "direct"),
		mk("agent", "agent-project", "project"),
		mk("agent", "agent-foreign", ""),
		mk("user", "user-1", ""),
	}
}

// modeColumnByID maps the first ID-like field of each table row to its
// MSG MODE cell, located by the header's column position.
func modeColumnByID(t *testing.T, out string, idCol int) map[string]string {
	t.Helper()
	lines := strings.Split(strings.TrimSpace(out), "\n")
	got := map[string]string{}
	for _, l := range lines {
		f := strings.Fields(l)
		if len(f) > idCol+2 && (f[0] == "agent" || f[0] == "user") {
			got[f[idCol]] = f[idCol+2]
		}
	}
	return got
}

func TestWriteConversationGetParticipants_MessageMode(t *testing.T) {
	var buf bytes.Buffer
	writeConversationGetParticipants(&buf, modeTestParticipants())
	out := buf.String()

	assert.Contains(t, out, "MSG MODE")
	got := modeColumnByID(t, out, 1)
	assert.Equal(t, map[string]string{
		"agent-direct":  "direct",
		"agent-project": "project", // IDs are printed in full
		"agent-foreign": "-",
		"user-1":        "-",
	}, got)
	assert.Contains(t, out, conversationModeHint, "a direct agent should trigger the mode hint")
}

func TestWriteConversationGetParticipants_NoHintForOpenModes(t *testing.T) {
	var buf bytes.Buffer
	ps := modeTestParticipants()[1:] // drop the direct agent
	writeConversationGetParticipants(&buf, ps)
	assert.NotContains(t, buf.String(), conversationModeHint)

	buf.Reset()
	writeConversationGetParticipants(&buf, nil)
	assert.Empty(t, buf.String())
}

func TestWriteConversationParticipantsTable_MessageMode(t *testing.T) {
	var buf bytes.Buffer
	require.NoError(t, writeConversationParticipantsTable(&buf, modeTestParticipants()))
	out := buf.String()

	assert.True(t, strings.HasPrefix(out, "KIND"), out)
	assert.Contains(t, strings.SplitN(out, "\n", 2)[0], "MSG MODE")
	got := modeColumnByID(t, out, 1)
	assert.Equal(t, map[string]string{
		"agent-direct":  "direct",
		"agent-project": "project",
		"agent-foreign": "-",
		"user-1":        "-",
	}, got)
}

// TestConversationParticipantDetail_JSON checks that the participant JSON
// carries messageMode for agents and omits it when the hub sent none.
func TestConversationParticipantDetail_JSON(t *testing.T) {
	ps := modeTestParticipants()
	b, err := json.Marshal(ps)
	require.NoError(t, err)
	var raw []map[string]interface{}
	require.NoError(t, json.Unmarshal(b, &raw))
	require.Len(t, raw, 4)
	assert.Equal(t, "direct", raw[0]["messageMode"])
	assert.Equal(t, "agent-direct", raw[0]["principalId"], "embedded participant fields stay flat")
	assert.NotContains(t, raw[2], "messageMode")
	assert.NotContains(t, raw[3], "messageMode")

	// And the hub's wire shape decodes into it.
	var back hubclient.ConversationDetail
	require.NoError(t, json.Unmarshal([]byte(`{"id":"c1","participants":[{"principalKind":"agent","principalId":"a1","messageMode":"owner"}]}`), &back))
	require.Len(t, back.Participants, 1)
	assert.Equal(t, "owner", back.Participants[0].MessageMode)
	assert.Equal(t, "a1", back.Participants[0].PrincipalID)
}

func TestRunConversationList_TruncationNotice_TableAndJSON(t *testing.T) {
	orig := saveConversationListTestState()
	defer orig.restore()

	var respBody string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/conversations" || r.Method != http.MethodGet {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(respBody))
	}))
	defer server.Close()

	isolateHubEnvForTest(t, server.URL, "")
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	projectPath = setupConversationCreateProject(t, tmpHome, server.URL, "")
	convProject = ""
	convLimit = 2
	convAll = false

	truncatedBody := `{"conversations":[
		{"id":"11111111-1111-1111-1111-111111111111","kind":"group","surface":"native","displayName":"alpha","driftState":"active"},
		{"id":"22222222-2222-2222-2222-222222222222","kind":"group","surface":"native","displayName":"beta","driftState":"active"}
	],"total":5,"truncated":true}`
	fullBody := `{"conversations":[
		{"id":"11111111-1111-1111-1111-111111111111","kind":"group","surface":"native","displayName":"alpha","driftState":"active"},
		{"id":"22222222-2222-2222-2222-222222222222","kind":"group","surface":"native","displayName":"beta","driftState":"active"}
	],"total":2,"truncated":false}`

	// Truncated table output: table on stdout, notice on stderr.
	respBody = truncatedBody
	outputJSONFlag = false
	outputFormat = ""
	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	stdout, stderr := captureStdoutStderr(t, func() {
		require.NoError(t, runConversationList(cmd, nil))
	})
	assert.Contains(t, stdout, "11111111-1111-1111-1111-111111111111")
	assert.Contains(t, stdout, "22222222-2222-2222-2222-222222222222")
	assert.Equal(t, "Showing 2 of 5 conversations; use --limit or --all to see more.\n", stderr)

	// Non-truncated table output: table on stdout, empty stderr.
	respBody = fullBody
	stdout, stderr = captureStdoutStderr(t, func() {
		require.NoError(t, runConversationList(cmd, nil))
	})
	assert.Contains(t, stdout, "11111111-1111-1111-1111-111111111111")
	assert.Empty(t, stderr)

	// Truncated JSON output: pure valid JSON with total/truncated on stdout,
	// and truncation notice on stderr.
	respBody = truncatedBody
	outputJSONFlag = true
	outputFormat = ""
	stdout, stderr = captureStdoutStderr(t, func() {
		require.NoError(t, runConversationList(cmd, nil))
	})
	var parsed struct {
		Conversations []map[string]any `json:"conversations"`
		Total         int              `json:"total"`
		Truncated     bool             `json:"truncated"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &parsed), "stdout must be valid JSON: %s", stdout)
	assert.Len(t, parsed.Conversations, 2)
	assert.Equal(t, 5, parsed.Total)
	assert.True(t, parsed.Truncated)
	assert.Equal(t, "Showing 2 of 5 conversations; use --limit or --all to see more.\n", stderr)

	// Non-truncated JSON output: valid JSON with truncated=false, empty stderr.
	respBody = fullBody
	stdout, stderr = captureStdoutStderr(t, func() {
		require.NoError(t, runConversationList(cmd, nil))
	})
	parsed = struct {
		Conversations []map[string]any `json:"conversations"`
		Total         int              `json:"total"`
		Truncated     bool             `json:"truncated"`
	}{}
	require.NoError(t, json.Unmarshal([]byte(stdout), &parsed), "stdout must be valid JSON: %s", stdout)
	assert.Len(t, parsed.Conversations, 2)
	assert.Equal(t, 2, parsed.Total)
	assert.False(t, parsed.Truncated)
	assert.Empty(t, stderr)
}

func TestRunConversationList_AllFlag_OmitsLimit(t *testing.T) {
	orig := saveConversationListTestState()
	defer orig.restore()

	var sawLimit bool
	var gotLimit string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/conversations" || r.Method != http.MethodGet {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		sawLimit = r.URL.Query().Has("limit")
		gotLimit = r.URL.Query().Get("limit")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"conversations":[
			{"id":"11111111-1111-1111-1111-111111111111","kind":"group","surface":"native","displayName":"alpha","driftState":"active"}
		],"total":1,"truncated":false}`))
	}))
	defer server.Close()

	isolateHubEnvForTest(t, server.URL, "")
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	projectPath = setupConversationCreateProject(t, tmpHome, server.URL, "")
	convProject = ""
	outputJSONFlag = true
	outputFormat = ""

	// With --all set (and default --limit untouched), limit query param is omitted.
	convLimit = 50
	convAll = true
	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	stdout, stderr := captureStdoutStderr(t, func() {
		require.NoError(t, runConversationList(cmd, nil))
	})
	assert.False(t, sawLimit, "--all must omit the limit query parameter")
	assert.Empty(t, gotLimit)
	assert.Contains(t, stdout, `"truncated": false`)
	assert.Empty(t, stderr)

	// Without --all, --limit is sent.
	convLimit = 25
	convAll = false
	_, _ = captureStdoutStderr(t, func() {
		require.NoError(t, runConversationList(cmd, nil))
	})
	assert.True(t, sawLimit, "without --all, limit query parameter must be sent")
	assert.Equal(t, "25", gotLimit)
}

func TestRunConversationList_AllFlagRegisteredOnBothCommands(t *testing.T) {
	for _, c := range []*cobra.Command{conversationCmd, conversationListCmd} {
		f := c.Flags().Lookup("all")
		require.NotNil(t, f, "expected --all flag on %q", c.Name())
		assert.Equal(t, "false", f.DefValue)
	}
}

func TestRunConversationList_FlagValidation(t *testing.T) {
	orig := saveConversationListTestState()
	defer orig.restore()

	t.Run("all with explicit limit", func(t *testing.T) {
		convAll = true
		convLimit = 10
		cmd := &cobra.Command{}
		cmd.Flags().IntVar(&convLimit, "limit", 50, "")
		cmd.Flags().BoolVar(&convAll, "all", false, "")
		require.NoError(t, cmd.Flags().Set("limit", "10"))
		require.NoError(t, cmd.Flags().Set("all", "true"))

		err := runConversationList(cmd, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "--all")
		assert.Contains(t, err.Error(), "--limit")
	})

	t.Run("limit zero", func(t *testing.T) {
		convAll = false
		convLimit = 0
		cmd := &cobra.Command{}
		err := runConversationList(cmd, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "--limit")
	})

	t.Run("limit negative", func(t *testing.T) {
		convAll = false
		convLimit = -1
		cmd := &cobra.Command{}
		err := runConversationList(cmd, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "--limit")
	})
}

func TestParseConversationCreateParticipant(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		want    hubclient.AddParticipantRequest
		wantErr string
	}{
		{
			name:  "agent prefix with slug",
			input: "agent:my-agent",
			want:  hubclient.AddParticipantRequest{PrincipalKind: "agent", PrincipalID: "my-agent"},
		},
		{
			name:  "agent prefix with leading @",
			input: "agent:@my-agent",
			want:  hubclient.AddParticipantRequest{PrincipalKind: "agent", PrincipalID: "my-agent"},
		},
		{
			name:  "agent prefix uppercase kind",
			input: "AGENT:0b56e8d0-1111-2222-3333-444444444444",
			want:  hubclient.AddParticipantRequest{PrincipalKind: "agent", PrincipalID: "0b56e8d0-1111-2222-3333-444444444444"},
		},
		{
			name:  "user prefix with email",
			input: "user:alice@example.com",
			want:  hubclient.AddParticipantRequest{PrincipalKind: "user", PrincipalID: "alice@example.com"},
		},
		{
			name:  "user prefix with handle",
			input: "user:alice-smith",
			want:  hubclient.AddParticipantRequest{PrincipalKind: "user", PrincipalID: "alice-smith"},
		},
		{
			name:  "user prefix with display name",
			input: "user:Alice Smith",
			want:  hubclient.AddParticipantRequest{PrincipalKind: "user", PrincipalID: "Alice Smith"},
		},
		{
			name:  "at-agent shorthand",
			input: "@my-agent",
			want:  hubclient.AddParticipantRequest{PrincipalKind: "agent", PrincipalID: "my-agent"},
		},
		{
			name:  "bare email shorthand",
			input: "alice@example.com",
			want:  hubclient.AddParticipantRequest{PrincipalKind: "user", PrincipalID: "alice@example.com"},
		},
		{
			name:  "at-email shorthand",
			input: "@alice@example.com",
			want:  hubclient.AddParticipantRequest{PrincipalKind: "user", PrincipalID: "alice@example.com"},
		},
		{
			name:    "empty string",
			input:   "",
			wantErr: "cannot be empty",
		},
		{
			name:    "whitespace only",
			input:   "   ",
			wantErr: "cannot be empty",
		},
		{
			name:    "bare name without kind",
			input:   "my-agent",
			wantErr: "specify kind as agent:<principal> or user:<principal>",
		},
		{
			name:    "unknown kind",
			input:   "bot:helper",
			wantErr: "principal kind must be 'agent' or 'user'",
		},
		{
			name:    "empty agent principal",
			input:   "agent:",
			wantErr: "principal cannot be empty",
		},
		{
			name:    "empty agent principal after @",
			input:   "agent:@",
			wantErr: "principal cannot be empty",
		},
		{
			name:    "empty user principal",
			input:   "user:   ",
			wantErr: "principal cannot be empty",
		},
		{
			name:    "bare @",
			input:   "@",
			wantErr: "principal cannot be empty",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseConversationCreateParticipant(tc.input)
			if tc.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
				assert.True(t, isUsageError(err), "expected usage error for %q", tc.input)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestRunConversationCreate_WithParticipants(t *testing.T) {
	orig := saveConversationCreateTestState()
	defer orig.restore()

	var gotReq hubclient.CreateConversationRequest
	var sawRequest bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/conversations" && r.Method == http.MethodPost {
			require.NoError(t, json.NewDecoder(r.Body).Decode(&gotReq))
			sawRequest = true

			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(hubclient.ConversationDetail{
				Conversation: store.Conversation{
					ID:          "new-conv-participants",
					DisplayName: gotReq.DisplayName,
					Kind:        "group",
					Surface:     "native",
					DriftState:  "active",
				},
				Participants: []hubclient.ConversationParticipantDetail{
					{ConversationParticipant: store.ConversationParticipant{PrincipalKind: "user", PrincipalID: "creator-id", Role: "member"}},
					{ConversationParticipant: store.ConversationParticipant{PrincipalKind: "agent", PrincipalID: "agent-uuid-1", Role: "member"}},
					{ConversationParticipant: store.ConversationParticipant{PrincipalKind: "user", PrincipalID: "user-uuid-2", Role: "member"}},
				},
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	isolateHubEnvForTest(t, server.URL, "")
	tmpHome := t.TempDir()
	_ = os.Setenv("HOME", tmpHome)
	projectDir := setupConversationCreateProject(t, tmpHome, server.URL, "proj-123")
	projectPath = projectDir
	convProject = ""
	convCreateGroup = ""
	convCreateParticipants = []string{"agent:worker-1", "@worker-2", "user:alice-smith", "bob@example.com"}
	outputJSONFlag = true

	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	err := runConversationCreate(cmd, []string{"team-sync"})
	require.NoError(t, err)
	require.True(t, sawRequest, "expected POST /api/v1/conversations")
	assert.Equal(t, "team-sync", gotReq.DisplayName)
	assert.Equal(t, "proj-123", gotReq.ProjectID)
	assert.Equal(t, []hubclient.AddParticipantRequest{
		{PrincipalKind: "agent", PrincipalID: "worker-1"},
		{PrincipalKind: "agent", PrincipalID: "worker-2"},
		{PrincipalKind: "user", PrincipalID: "alice-smith"},
		{PrincipalKind: "user", PrincipalID: "bob@example.com"},
	}, gotReq.Participants)
}

func TestRunConversationCreate_InvalidParticipantFlag_NoHubCall(t *testing.T) {
	orig := saveConversationCreateTestState()
	defer orig.restore()

	var sawRequest bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawRequest = true
		w.WriteHeader(http.StatusCreated)
	}))
	defer server.Close()

	isolateHubEnvForTest(t, server.URL, "proj-123")
	convProject = "proj-123"
	convCreateGroup = ""
	convCreateParticipants = []string{"agent:valid", "ambiguous-bare-name"}
	outputJSONFlag = true

	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	err := runConversationCreate(cmd, []string{"should-not-create"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "specify kind as agent:<principal> or user:<principal>")
	assert.False(t, sawRequest, "invalid --participant must fail before calling the Hub")
}

func TestRunConversationCreate_HubRejectsUnknownParticipant(t *testing.T) {
	orig := saveConversationCreateTestState()
	defer orig.restore()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/conversations" && r.Method == http.MethodPost {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":"not_found","message":"agent not found"}}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	isolateHubEnvForTest(t, server.URL, "")
	tmpHome := t.TempDir()
	_ = os.Setenv("HOME", tmpHome)
	projectDir := setupConversationCreateProject(t, tmpHome, server.URL, "proj-123")
	projectPath = projectDir
	convProject = ""
	convCreateGroup = ""
	convCreateParticipants = []string{"agent:does-not-exist"}
	outputJSONFlag = true

	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	err := runConversationCreate(cmd, []string{"unknown-member-test"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to create conversation")
	assert.Contains(t, err.Error(), "agent not found")
}

func TestWriteConversationMessages_ParticipantActivitySystemEntry(t *testing.T) {
	items := []store.Message{
		{
			ID:            "msg-part-add",
			Sender:        "system",
			Recipient:     "participant:added:agent:worker-1",
			RecipientID:   "agent-uuid-1",
			Msg:           "Alice added Worker One to the conversation",
			Type:          "system",
			DispatchState: store.MessageDispatchNoRecipient,
			CreatedAt:     time.Date(2026, 12, 20, 15, 4, 0, 0, time.UTC),
		},
		{
			ID:            "msg-part-rem",
			Sender:        "system",
			Recipient:     "participant:removed:agent:worker-1",
			RecipientID:   "agent-uuid-1",
			Msg:           "Alice removed Worker One from the conversation",
			Type:          "system",
			DispatchState: store.MessageDispatchNoRecipient,
			CreatedAt:     time.Date(2026, 12, 20, 15, 5, 0, 0, time.UTC),
		},
	}

	var tableBuf bytes.Buffer
	require.NoError(t, writeConversationMessagesTable(&tableBuf, items, nil, false))
	tableOut := tableBuf.String()
	assert.Contains(t, tableOut, "system")
	assert.Contains(t, tableOut, "Alice added Worker One to the conversation")
	assert.Contains(t, tableOut, "Alice removed Worker One from the conversation")
	assert.NotContains(t, tableOut, "pending delivery")

	var fullBuf bytes.Buffer
	require.NoError(t, writeConversationMessagesFull(&fullBuf, items, nil))
	fullOut := fullBuf.String()
	assert.Contains(t, fullOut, "system (id: msg-part-add)")
	assert.Contains(t, fullOut, "Alice added Worker One to the conversation")
	assert.Contains(t, fullOut, "system (id: msg-part-rem)")
	assert.Contains(t, fullOut, "Alice removed Worker One from the conversation")
	assert.NotContains(t, fullOut, "pending delivery")
}

func TestWriteConversationGet_CreatedByAndSanitization(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)

	t.Run("agent creator formatted with kind prefix", func(t *testing.T) {
		var buf bytes.Buffer
		writeConversationGet(&buf, &hubclient.ConversationDetail{
			Conversation: store.Conversation{
				ID:             "conv-1",
				Kind:           "group",
				Surface:        "native",
				DisplayName:    "design",
				CreatedAt:      now,
				LastActivityAt: now,
			},
			CreatedBy:     "agent-uuid-1",
			CreatedByKind: "agent",
		})
		assert.Contains(t, buf.String(), "Created By:     agent:agent-uuid-1\n")
	})

	t.Run("user creator formatted with kind prefix", func(t *testing.T) {
		var buf bytes.Buffer
		writeConversationGet(&buf, &hubclient.ConversationDetail{
			Conversation: store.Conversation{
				ID:             "conv-2",
				Kind:           "group",
				Surface:        "native",
				DisplayName:    "general",
				CreatedAt:      now,
				LastActivityAt: now,
			},
			CreatedBy:     "user-uuid-1",
			CreatedByKind: "user",
		})
		assert.Contains(t, buf.String(), "Created By:     user:user-uuid-1\n")
	})

	t.Run("creator without kind omits prefix", func(t *testing.T) {
		var buf bytes.Buffer
		writeConversationGet(&buf, &hubclient.ConversationDetail{
			Conversation: store.Conversation{
				ID:             "conv-3",
				Kind:           "group",
				Surface:        "native",
				DisplayName:    "legacy",
				CreatedAt:      now,
				LastActivityAt: now,
			},
			CreatedBy: "legacy-id",
		})
		assert.Contains(t, buf.String(), "Created By:     legacy-id\n")
	})

	t.Run("empty creator omits Created By line", func(t *testing.T) {
		var buf bytes.Buffer
		writeConversationGet(&buf, &hubclient.ConversationDetail{
			Conversation: store.Conversation{
				ID:             "conv-dm",
				Kind:           "direct",
				Surface:        "native",
				CreatedAt:      now,
				LastActivityAt: now,
			},
		})
		assert.NotContains(t, buf.String(), "Created By:")
	})

	t.Run("control and ANSI bytes in CreatedBy and CreatedByKind are sanitized", func(t *testing.T) {
		var buf bytes.Buffer
		writeConversationGet(&buf, &hubclient.ConversationDetail{
			Conversation: store.Conversation{
				ID:             "conv-ctrl",
				Kind:           "group",
				Surface:        "native",
				DisplayName:    "thread",
				CreatedAt:      now,
				LastActivityAt: now,
			},
			CreatedBy:     "bad\x1b[31m-id\r\nFAKE: line",
			CreatedByKind: "agent\x07",
		})
		out := buf.String()
		assert.NotContains(t, out, "\x1b")
		assert.NotContains(t, out, "\x07")
		assert.NotContains(t, out, "\r\nFAKE:")
		assert.Contains(t, out, "Created By:     agent\uFFFD:bad\uFFFD[31m-id\uFFFD\uFFFDFAKE: line\n")
	})
}

func TestRunConversationGet_JSONIncludesCreatorFields(t *testing.T) {
	orig := saveConversationCreateTestState()
	defer orig.restore()

	const convID = "11111111-2222-3333-4444-555555555555"
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/conversations/"+convID && r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(hubclient.ConversationDetail{
				Conversation: store.Conversation{
					ID:             convID,
					Kind:           "group",
					Surface:        "native",
					DisplayName:    "agent-thread",
					CreatedAt:      now,
					LastActivityAt: now,
				},
				CreatedBy:     "agent-uuid-99",
				CreatedByKind: "agent",
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	isolateHubEnvForTest(t, server.URL, "proj-123")
	outputJSONFlag = true

	// Capture stdout from outputJSON.
	origStdout := os.Stdout
	rPipe, wPipe, err := os.Pipe()
	require.NoError(t, err)
	os.Stdout = wPipe
	defer func() { os.Stdout = origStdout }()

	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	runErr := runConversationGet(cmd, []string{"conv:" + convID})
	require.NoError(t, wPipe.Close())
	os.Stdout = origStdout
	require.NoError(t, runErr)

	var out bytes.Buffer
	_, err = out.ReadFrom(rPipe)
	require.NoError(t, err)
	require.NoError(t, rPipe.Close())

	var decoded map[string]any
	require.NoError(t, json.Unmarshal(out.Bytes(), &decoded))
	assert.Equal(t, "agent-uuid-99", decoded["createdBy"])
	assert.Equal(t, "agent", decoded["createdByKind"])
}
